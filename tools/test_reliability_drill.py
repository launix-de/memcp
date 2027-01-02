#!/usr/bin/env python3
# Copyright (C) 2026 Carl-Philip Haensch
#
# This program is free software: you can redistribute it and/or modify
# it under the terms of the GNU General Public License as published by
# the Free Software Foundation, either version 3 of the License, or
# (at your option) any later version.

"""Fast unit tests for reliability-drill safety and result handling."""

from __future__ import annotations

import importlib.util
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest import mock

import replication_cluster_stress as replication


MODULE_PATH = Path(__file__).with_name("reliability_drill.py")
SPEC = importlib.util.spec_from_file_location("reliability_drill", MODULE_PATH)
assert SPEC is not None and SPEC.loader is not None
drill = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(drill)


class ReliabilityDrillTests(unittest.TestCase):
	def test_replication_cleanup_dumps_only_the_failed_owned_process(self):
		node = object.__new__(replication.Node)
		node.name = "owned-node"
		node.generation = 3
		directory = tempfile.TemporaryDirectory()
		self.addCleanup(directory.cleanup)
		node.artifact_dir = Path(directory.name)
		node.snapshot = mock.Mock(return_value={"records": []})
		node.process = mock.Mock()
		node.process.poll.return_value = None
		with mock.patch.object(replication.OwnedServer, "cleanup") as cleanup:
			replication.Node.cleanup(node)
			node.process.send_signal.assert_not_called()
			node.snapshot.assert_not_called()
			try:
				raise RuntimeError("scenario failed")
			except RuntimeError:
				replication.Node.cleanup(node)
			node.process.send_signal.assert_called_once_with(replication.signal.SIGABRT)
			node.process.wait.assert_called_once_with(timeout=2)
			self.assertEqual(cleanup.call_count, 2)
			node.snapshot.assert_called_once_with(timeout=2)
			self.assertEqual(json.loads((node.artifact_dir / "authority-generation-3.json").read_text()), {"records": []})

	def test_partial_sql_stream_preserves_the_server_error(self) -> None:
		client = drill.HttpClient(4321, 20)
		with mock.patch.object(client, "request", return_value=' {"id": 1}\nSQL Error: Cluster network error\n'):
			with self.assertRaisesRegex(drill.DrillFailure, "SELECT id.*\\nSQL Error: Cluster network error"):
				client.sql("SELECT id FROM items")

	def test_ports_remain_distinct_before_nodes_start_listening(self) -> None:
		with mock.patch.object(drill, "_allocated_ports", set()), mock.patch.object(drill.socket, "socket") as factory:
			probe = factory.return_value.__enter__.return_value
			probe.getsockname.side_effect = [("127.0.0.1", 44603), ("127.0.0.1", 44603), ("127.0.0.1", 60783)]
			self.assertEqual(drill.free_port(), 44603)
			self.assertEqual(drill.free_port(), 60783)
			self.assertEqual(probe.bind.call_count, 3)

	def test_remote_database_options_are_emitted_as_sql_literals(self) -> None:
		class RecordingClient:
			def __init__(self) -> None:
				self.calls = []

			def sql(self, statement: str, database: str) -> None:
				self.calls.append((statement, database))

		client = RecordingClient()
		drill.create_database(client, {
			"backend": "s3", "force_path_style": True,
			"prefix": "ci's-prefix",
		})
		self.assertEqual(client.calls, [(
			"CREATE DATABASE IF NOT EXISTS reliability_drill SET "
			"backend='s3',force_path_style='true',prefix='ci''s-prefix'",
			"system",
		)])
		with self.assertRaises(drill.DrillFailure):
			drill.create_database(client, {"backend; DROP DATABASE system": "s3"})

	def test_artifact_directory_must_not_exist(self) -> None:
		with tempfile.TemporaryDirectory() as temp:
			with self.assertRaises(drill.DrillFailure):
				drill.make_artifact_dir(Path(temp))

	def test_artifact_directory_is_created_without_reusing_parent(self) -> None:
		with tempfile.TemporaryDirectory() as temp:
			path = Path(temp) / "new-run"
			self.assertEqual(drill.make_artifact_dir(path), path.resolve())
			self.assertTrue(path.is_dir())

	def test_expect_rejects_inexact_recovery(self) -> None:
		with self.assertRaises(drill.DrillFailure):
			drill.expect({"count": 2}, {"count": 3}, "recovery")

	def test_io_fault_environment_is_reproducible_and_scoped(self) -> None:
		environment = drill.io_fault_environment("log.write", "partial", 42)
		self.assertEqual(environment["MEMCP_IO_FAULT_PROBABILITY"], "1")
		self.assertEqual(environment["MEMCP_IO_FAULT_SEED"], "42")
		self.assertEqual(environment["MEMCP_IO_FAULT_OPERATIONS"], "log.write")
		self.assertEqual(environment["MEMCP_IO_FAULT_PHASE"], "partial")
		self.assertEqual(environment["MEMCP_IO_FAULT_LIMIT"], "1")
		self.assertEqual(environment["MEMCP_IO_FAULT_DATABASE"], drill.DATABASE)

	def test_atomicity_oracle_accepts_only_complete_generations(self) -> None:
		self.assertEqual(drill.classify_atomic_signature({
			"row_count": 100, "min_x": 4, "max_x": 4, "x_sum": 400,
		}, 100, 4), 4)
		self.assertEqual(drill.classify_atomic_signature({
			"row_count": 100, "min_x": 5, "max_x": 5, "x_sum": 500,
		}, 100, 4), 5)
		with self.assertRaises(drill.DrillFailure):
			drill.classify_atomic_signature({
				"row_count": 73, "min_x": 5, "max_x": 5, "x_sum": 365,
			}, 100, 4)

	def test_schema_race_mode_enables_fail_fast_race_reporting(self) -> None:
		self.assertEqual(
			drill.race_detector_environment(),
			{"GORACE": "halt_on_error=1 exitcode=66"},
		)
		with mock.patch("sys.argv", ["reliability_drill.py", "--mode", "schema-race"]):
			args = drill.parse_args()
		self.assertEqual(args.mode, "schema-race")
		self.assertGreater(args.schema_race_rows, 0)
		self.assertGreater(args.schema_race_rounds, 0)


class ReplicationOracleTests(unittest.TestCase):
	def setUp(self) -> None:
		directory = tempfile.TemporaryDirectory()
		self.addCleanup(directory.cleanup)
		self.oracle = replication.Oracle(Path(directory.name) / "writes.jsonl")
		self.addCleanup(self.oracle.events.close)

	def check_rows(self, rows) -> None:
		client = mock.Mock()
		client.sql.return_value = [{"id": 0, "value": 0}] + rows
		self.oracle.verify(client)

	def test_acknowledged_insert_cannot_disappear(self) -> None:
		self.oracle.attempt(1, 10)
		self.oracle.acknowledge(1, 10)
		self.check_rows([{"id": 1, "value": 10}])
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([])

	def test_unanswered_insert_allows_only_absence_or_complete_row(self) -> None:
		self.oracle.attempt(1, 10)
		self.oracle.uncertain(1, 10)
		self.check_rows([])
		self.check_rows([{"id": 1, "value": 10}])
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 1, "value": 999}])

	def test_unanswered_update_cannot_erase_acknowledged_insert(self) -> None:
		self.oracle.attempt(1, 10)
		self.oracle.acknowledge(1, 10)
		self.oracle.attempt(1, 11)
		self.oracle.uncertain(1, 11)
		for value in (10, 11):
			self.check_rows([{"id": 1, "value": value}])
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([])
		self.oracle.acknowledge(1, 11)
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 1, "value": 10}])

	def test_acknowledged_delete_cannot_reappear(self) -> None:
		self.oracle.attempt(1, 10)
		self.oracle.acknowledge(1, 10)
		self.oracle.attempt(1, None)
		self.oracle.acknowledge(1, None)
		self.check_rows([])
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 1, "value": 10}])

	def test_extra_or_duplicate_rows_fail(self) -> None:
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 999, "value": 9990}])
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 0, "value": 0}])

	def pair(self, left, right):
		clients = [mock.Mock(database="replica_test") for _ in range(2)]
		for client, rows in zip(clients, (left, right)):
			client.sql.return_value = [{"id": 0, "value": 0}] + rows
		return clients

	def test_plausible_stale_master_value_fails(self) -> None:
		self.oracle.acknowledge(1, 11)
		with self.assertRaises(replication.DrillFailure):
			self.oracle.verify_pair(*self.pair([{"id": 1, "value": 10}], [{"id": 1, "value": 11}]))

	def test_nodes_cannot_disagree_on_unanswered_write(self) -> None:
		self.oracle.acknowledge(1, 10)
		self.oracle.attempt(1, 11)
		self.oracle.uncertain(1, 11)
		with self.assertRaises(replication.DrillFailure):
			self.oracle.verify_pair(*self.pair([{"id": 1, "value": 10}], [{"id": 1, "value": 11}]))

	def test_recovered_ambiguous_outcome_cannot_change_later(self) -> None:
		self.oracle.attempt(1, 10)
		self.oracle.uncertain(1, 10)
		self.oracle.verify_pair(*self.pair([], []))
		with self.assertRaises(replication.DrillFailure):
			self.check_rows([{"id": 1, "value": 10}])


class ReplicationCatalogTests(unittest.TestCase):
	def fixture(self):
		schema = {"tables": {
			"empty": {"PersistencyMode": "safe", "ShardMode": "free", "Shards": [{"uuid": "empty-shard", "mosi": "ignored-legacy-id"}]},
			"partitioned": {"PersistencyMode": "safe", "ShardMode": "partition", "PShards": [None, "part-a", "part-b"]},
			".blobs": {"PersistencyMode": "safe", "ShardMode": "free", "Shards": ["blobs"]},
			".temporary": {"PersistencyMode": "cache", "ShardMode": "free", "Shards": ["excluded"]},
		}}
		records = {"db": {"resource": {"database": "db"}}}
		for table, shards in (("empty", ["empty-shard"]), ("partitioned", ["part-a", "part-b"]), (".blobs", ["blobs"])):
			for shard in shards:
				records[f"db/{shard}"] = {"resource": {"database": "db", "table": table, "shard": shard}}
		records["db/retired"] = {"resource": {"database": "db", "table": "empty", "shard": "retired"}}
		return schema, {"records": records}

	def test_reclaim_checks_schema_empty_partitioned_and_internal_shards(self):
		schema, journal = self.fixture()
		self.assertEqual(set(replication.database_records("db", schema, journal)),
			{"db", "db/empty-shard", "db/part-a", "db/part-b", "db/blobs"})

	def test_missing_empty_shard_cannot_be_declared_offline_ready(self):
		schema, journal = self.fixture()
		del journal["records"]["db/empty-shard"]
		with self.assertRaises(replication.DrillFailure):
			replication.database_records("db", schema, journal)

	def test_wrong_table_identity_cannot_satisfy_reclaim(self):
		schema, journal = self.fixture()
		journal["records"]["db/part-a"]["resource"]["table"] = "wrong"
		with self.assertRaises(replication.DrillFailure):
			replication.database_records("db", schema, journal)

	def test_reclaim_resolves_catalog_predecessor_through_live_authority(self):
		schema, snapshot = self.fixture()
		previous = snapshot["records"].pop("db/empty-shard")
		current = {**previous["resource"], "shard": "rebuilt"}
		snapshot["records"]["db/rebuilt"] = {"resource": current}
		snapshot["authority"] = {"db/empty-shard": {"resource": current}}
		self.assertEqual(set(replication.database_records("db", schema, snapshot)),
			{"db", "db/rebuilt", "db/part-a", "db/part-b", "db/blobs"})

	def test_forwarded_reclaim_still_requires_exact_current_resource(self):
		for invalid in ["missing-record", "wrong-table", "wrong-database"]:
			with self.subTest(invalid=invalid):
				schema, snapshot = self.fixture()
				del snapshot["records"]["db/empty-shard"]
				current = {"database": "db", "table": "empty", "shard": "rebuilt"}
				if invalid == "wrong-table":
					current["table"] = "partitioned"
				elif invalid == "wrong-database":
					current["database"] = "another"
				snapshot["authority"] = {"db/empty-shard": {"resource": current}}
				with self.assertRaises(replication.DrillFailure):
					replication.database_records("db", schema, snapshot)

	def test_two_active_catalog_slots_cannot_share_one_forwarded_resource(self):
		schema, snapshot = self.fixture()
		current = snapshot["records"]["db/part-a"]["resource"]
		snapshot["authority"] = {"db/part-b": {"resource": current}}
		with self.assertRaises(replication.DrillFailure):
			replication.database_records("db", schema, snapshot)

	def test_named_table_records_use_canonical_authority(self):
		schema, snapshot = self.fixture()
		record = snapshot["records"].pop("db/empty-shard")
		current = {**record["resource"], "shard": "rebuilt"}
		snapshot["records"]["db/rebuilt"] = {"resource": current}
		snapshot["authority"] = {"db/empty-shard": {"resource": current}}
		with tempfile.TemporaryDirectory() as directory:
			node = mock.Mock(spec=replication.Node)
			node.data_dir, node.database, node.name = Path(directory), "db", "named"
			node.snapshot.return_value = snapshot
			path = node.data_dir / "db"
			path.mkdir()
			node.database_directory.return_value = path
			(path / "schema.json").write_text(replication.json.dumps(schema))
			self.assertEqual(replication.Node.records(node, "empty"), [{"resource": current}])

class ClusterSQLContextRunnerTests(unittest.TestCase):
	def test_sql_failures_are_collected_instead_of_short_circuiting_or_xfail(self):
		client = mock.Mock()
		client.sql.side_effect = replication.DrillFailure("SQL contract failed")
		client.scm.return_value = "50"
		node = mock.Mock(name="standalone")
		node.name, node.client = "standalone", client
		reference = {"v0_sum": 10, "rows": 1, "partition_rows": 1, "first_value": 10,
			"first_partition_sum": 10, "first_two_partition_sum": 10, "nonlinear_sum": 53}
		journal = []
		with tempfile.TemporaryDirectory() as directory:
			report = Path(directory) / "contexts.json"
			with mock.patch("builtins.print"):
				cases = replication.run_cluster_sql_contexts([node], reference, journal, report)
			self.assertEqual(len(cases), 14)
			self.assertEqual(journal, cases)
			self.assertTrue(all(case["status"] == "failed" for case in cases))
			self.assertIn('"status": "failed"', report.read_text())
			self.assertTrue(all(step["sql"].split()[0] in {"SELECT", "SET", "START", "ROLLBACK"}
				for case in cases for step in case["steps"]))

	def test_correct_local_result_cannot_pass_a_forced_remote_contract(self):
		client = mock.Mock()
		client.sql.return_value = [{"total": 51}]
		client.scm.return_value = "50"
		node = mock.Mock()
		node.name, node.client = "coordinator", client
		reference = {"v0_sum": 10, "rows": 1, "partition_rows": 1, "first_value": 10,
			"first_partition_sum": 10, "first_two_partition_sum": 10, "nonlinear_sum": 53}
		with tempfile.TemporaryDirectory() as directory:
			with mock.patch("builtins.print"):
				cases = replication.run_cluster_sql_contexts([node], reference, [],
					Path(directory) / "contexts.json", lambda _: {"state": {"delegated": 0}})
		self.assertEqual(cases[0]["name"], "literal-capture")
		self.assertEqual(cases[0]["status"], "failed")
		self.assertIn("without executing a remote shard", cases[0]["error"])


class AnalyticsBuilderTests(unittest.TestCase):
	rows = [[0, 4294967295, 1], [1, 0, 2147483648]]

	def test_operator_fixture_keeps_integer_values_and_column_order(self):
		source = mock.Mock()
		source.scm.return_value = "2"
		replication.load_analytics_batch(source, self.rows, operators_only=True)
		source.scm.assert_called_once_with(
			f'(insert (table "{replication.DATABASE}" false "big_items" false nil) '
			'(list "id" "v0" "v1") (list (list 0 4294967295 1) (list 1 0 2147483648)))',
			timeout=120)
		source.sql.assert_not_called()

	def test_partial_fixture_is_rejected(self):
		source = mock.Mock()
		source.scm.return_value = "1"
		with self.assertRaisesRegex(replication.DrillFailure, "fixture insert count"):
			replication.load_analytics_batch(source, self.rows, operators_only=True)

	def test_placement_drill_still_exercises_sql_insert(self):
		source = mock.Mock()
		replication.load_analytics_batch(source, self.rows, operators_only=False)
		source.sql.assert_called_once_with(
			"INSERT INTO big_items VALUES(0,4294967295,1),(1,0,2147483648)", timeout=120)
		source.scm.assert_not_called()


class ClusterSuiteSelectionTests(unittest.TestCase):
	def fixture(self, root):
		paths = []
		for name in ("z-last", "a-first", "nested/c-middle", "nested/b-next", "d-more"):
			path = root / "tests" / (name + ".yaml")
			path.parent.mkdir(parents=True, exist_ok=True)
			path.write_text("metadata: {cluster: true}\ntest_cases: [{name: complete, sql: SELECT 1}]\n")
			paths.append(path)
		(root / "tests" / "ordinary.yaml").write_text("metadata: {cluster: false}\n")
		return sorted(paths)

	def test_discovery_and_default_selection_retain_every_complete_suite(self):
		with tempfile.TemporaryDirectory() as temp:
			root = Path(temp)
			paths = self.fixture(root)
			contents = {path: path.read_bytes() for path in paths}
			discovered = replication.discover_cluster_suites(root / "tests")
			self.assertEqual(discovered, paths)
			self.assertEqual(replication.select_cluster_suite_shard(discovered), paths)
			self.assertEqual({path: path.read_bytes() for path in paths}, contents)

	def test_partitions_cover_each_suite_once_independently_of_input_order(self):
		paths = [Path(f"suite-{i}.yaml") for i in range(7)]
		for count in range(1, len(paths) + 1):
			parts = [replication.select_cluster_suite_shard(reversed(paths), index, count)
				for index in range(count)]
			self.assertEqual(sorted(path for part in parts for path in part), paths)
			self.assertEqual(sum(map(len, parts)), len(paths))
			for index, part in enumerate(parts):
				self.assertEqual(part, replication.select_cluster_suite_shard(paths, index, count))

	def test_invalid_or_empty_partitions_cannot_fall_back_to_process_scenarios(self):
		for index, count in ((0, 0), (-1, 2), (2, 2), (1, 3)):
			with self.subTest(index=index, count=count), self.assertRaises(replication.DrillFailure):
				replication.select_cluster_suite_shard([Path("one.yaml")], index, count)
		for options in (("--suite-shard-count", "0"), ("--suite-shard-index", "-1"),
			("--suite-shard-count", "2"), ("--suite-shard-index", "1")):
			with mock.patch.object(sys, "argv", ["runner", *options]), \
					mock.patch.object(replication, "make_artifact_dir") as artifacts, \
					mock.patch.object(replication, "run_remote_scans") as legacy, \
					mock.patch("sys.stderr", new=io.StringIO()), self.assertRaises(SystemExit) as error:
				replication.main()
			self.assertEqual(error.exception.code, 2)
			artifacts.assert_not_called()
			legacy.assert_not_called()
		with mock.patch.object(sys, "argv", ["runner", "--cluster-suites", "--suite-shard-count", "2",
				"--suite-shard-index", "1"]), \
				mock.patch.object(replication, "discover_cluster_suites", return_value=[Path("one.yaml")]), \
				mock.patch.object(replication, "make_artifact_dir") as artifacts, \
				mock.patch.object(replication, "run_remote_scans") as legacy, \
				mock.patch("sys.stderr", new=io.StringIO()), self.assertRaises(SystemExit) as error:
			replication.main()
		self.assertEqual(error.exception.code, 2)
		artifacts.assert_not_called()
		legacy.assert_not_called()

	def test_cli_runs_only_selected_suites_and_retains_full_coverage_manifest(self):
		with tempfile.TemporaryDirectory() as temp:
			root = Path(temp)
			paths = self.fixture(root)
			for index in (0, 1):
				artifacts = root / f"artifacts-{index}"
				argv = ["runner", "--cluster-suites", "--suite-shard-index", str(index),
					"--suite-shard-count", "2", "--seed", "20261028", "--binary", sys.executable,
					"--artifacts", str(artifacts)]
				def observe_selection(args, suite, directory, journal):
					manifest = json.loads((directory / "manifest.json").read_text())
					self.assertEqual(manifest["status"], "running")
				with mock.patch.object(sys, "argv", argv), mock.patch.object(replication, "ROOT", root), \
						mock.patch.object(replication.shutil, "which", return_value=None), \
						mock.patch.object(replication, "run_cluster_suite", side_effect=observe_selection) as run, \
						mock.patch.object(replication, "run_remote_scans") as legacy, mock.patch("builtins.print"):
					self.assertEqual(replication.main(), 0)
				self.assertEqual([call.args[1] for call in run.call_args_list], paths[index::2])
				legacy.assert_not_called()
				manifest = json.loads((artifacts / "manifest.json").read_text())
				self.assertEqual(manifest["status"], "passed")
				self.assertEqual(manifest["scenarios"][0]["suite_selection"], {
					"index": index, "count": 2,
					"discovered": [str(path.relative_to(root)) for path in paths],
					"selected": [str(path.relative_to(root)) for path in paths[index::2]],
				})

	def test_ci_matrix_covers_current_suites_in_both_instrumentations(self):
		workflow = replication.yaml.safe_load((replication.ROOT / ".github/workflows/replication-cluster-stress.yml").read_text())
		gate = workflow["jobs"]["cluster-operators"]
		job = workflow["jobs"]["cluster-operator-mode"]
		self.assertEqual(gate["name"], "Cluster SQL operator contracts")
		self.assertIn("cluster-operator-mode", gate["needs"])
		self.assertIn("always()", gate["if"])
		self.assertEqual(job["strategy"]["matrix"]["mode"], ["normal", "race"])
		for relevant in ("true", "false", ""):
			for mode in ("success", "failure", "cancelled", "skipped", ""):
				for normal, race in (("success", "success"), ("success", ""),
					("", "success"), ("", "")):
					values = {"CHANGE_RESULT": "success", "RELEVANT": relevant,
						"MODE_RESULT": mode, "NORMAL_RESULT": normal, "RACE_RESULT": race}
					check = replication.subprocess.run(["sh", "-c", gate["steps"][0]["run"]],
						env={**replication.os.environ, **values}, capture_output=True)
					expected = (relevant == "true" and mode == "success" and
						normal == "success" and race == "success") or (relevant == "false" and
						mode == "skipped" and normal == "" and race == "")
					self.assertEqual(check.returncode == 0, expected, values)
		for result in ("failure", "cancelled", "skipped", ""):
			check = replication.subprocess.run(["sh", "-c", gate["steps"][0]["run"]],
				env={**replication.os.environ, "CHANGE_RESULT": result, "RELEVANT": "true",
					"MODE_RESULT": "success", "NORMAL_RESULT": "success", "RACE_RESULT": "success"},
				capture_output=True)
			self.assertNotEqual(check.returncode, 0)
		self.assertEqual(job["timeout-minutes"], 15)
		self.assertFalse(job["strategy"]["fail-fast"])
		shards = job["strategy"]["matrix"]["shard"]
		self.assertEqual(shards, [0, 1])
		discovered = replication.discover_cluster_suites(replication.ROOT / "tests")
		parts = [replication.select_cluster_suite_shard(discovered, index, len(shards)) for index in shards]
		self.assertEqual(sorted(path for part in parts for path in part), discovered)
		runs = [step for step in job["steps"] if "--cluster-suites" in step.get("run", "")]
		self.assertEqual(len(runs), 2)
		for step in runs:
			self.assertIn("--suite-shard-index ${{ matrix.shard }} --suite-shard-count 2", step["run"])
			self.assertIn("--seed 20261028", step["run"])
		self.assertEqual(runs[1]["env"]["GORACE"], "halt_on_error=1 exitcode=66")
		self.assertIn('--binary "$RUNNER_TEMP/memcp-cluster-operators"', runs[0]["run"])
		self.assertIn('--binary "$RUNNER_TEMP/memcp-cluster-operators-race"', runs[1]["run"])
		self.assertIn('--fixture-binary "$RUNNER_TEMP/memcp-cluster-operators"', runs[1]["run"])
		self.assertIn("matrix.shard", next(step for step in job["steps"] if "with" in step and "name" in step["with"])["with"]["name"])


class ClusterSuiteTests(unittest.TestCase):
	def test_replication_drill_still_requires_mysql_before_startup(self):
		with mock.patch.object(sys, "argv", ["runner", "--binary", sys.executable]), \
				mock.patch.object(replication.shutil, "which", return_value=None), \
				mock.patch.object(replication, "make_artifact_dir") as create, \
				mock.patch.object(sys, "stderr", new_callable=io.StringIO) as errors:
			with self.assertRaises(SystemExit) as failure:
				replication.main()
			self.assertEqual(failure.exception.code, 2)
			self.assertIn("mysql client required", errors.getvalue())
			create.assert_not_called()

	def test_http_cluster_modes_dispatch_without_an_external_sql_client(self):
		for mode, scenario, count in (
			("--cluster-only", "run_cluster_placement", 1),
			("--cluster-context-only", "run_cluster_placement", 1),
			("--cluster-inserts-only", "run_cluster_inserts", 2),
			("--cluster-suites", "run_cluster_suite", 1),
		):
			with self.subTest(mode=mode), tempfile.TemporaryDirectory() as temp:
				root = Path(temp)
				(root / "tests").mkdir()
				(root / "tests/operator.yaml").write_text("metadata: {cluster: true}\n")
				argv = ["runner", mode, "--binary", sys.executable, "--artifacts", str(root / "out")]
				with mock.patch.object(sys, "argv", argv), mock.patch.object(replication, "ROOT", root), \
						mock.patch.object(replication.shutil, "which", return_value=None), \
						mock.patch.object(replication, scenario) as dispatch, \
						mock.patch.object(sys, "stderr", new_callable=io.StringIO), mock.patch("builtins.print"):
					self.assertEqual(replication.main(), 0)
					self.assertEqual(dispatch.call_count, count)

	def snapshot(self, index, received=0, delegated=0, ram=100):
		return {"state": {"self": {"id": f"node-{index}"}, "received": received,
			"delegated": delegated}, "budget": {"MemoryBudget": ram}}

	def test_execution_counters_follow_the_selected_ingress(self):
		before = [self.snapshot(i) for i in range(3)]
		after = [self.snapshot(0, received=4), self.snapshot(1, delegated=4), self.snapshot(2)]
		proof = replication.cluster_evidence(before, after, 1000, ingress_index=1)
		self.assertEqual(proof["remote_shards"], 4)
		self.assertEqual(proof["remote_node_ids"], ["node-0"])
		replication.assert_cluster_evidence({"min_remote_shards": 4, "min_remote_nodes": 1}, proof)
		with self.assertRaises(replication.DrillFailure):
			replication.cluster_evidence(before, after, 1000, ingress_index=3)

	def test_case_ingress_is_local_to_the_case_and_not_the_runner(self):
		from types import SimpleNamespace
		nodes = [SimpleNamespace(port=4100+i,password="admin",database="memcp-tests") for i in range(2)]
		seen = []
		def execute(runner,case,database):
			seen.append(runner.base_url)
			return True
		with tempfile.TemporaryDirectory() as temp:
			runner = replication.ClusterSQLTestRunner(nodes[0],nodes,Path(temp),[],Path(temp)/"report.json",lambda _:None)
			with mock.patch.object(replication.SQLTestRunner,"run_test_case",new=execute), mock.patch("builtins.print"):
				self.assertTrue(runner.run_test_case({"name":"peer input","cluster_node":1},"memcp-tests"))
				self.assertTrue(runner.run_test_case({"name":"normal input"},"memcp-tests"))
				self.assertFalse(runner.run_test_case({"name":"invalid input","cluster_node":2},"memcp-tests"))
			self.assertEqual(seen,["http://127.0.0.1:4101","http://127.0.0.1:4100"])
			self.assertEqual(runner.base_url,"http://127.0.0.1:4100")

	def test_membership_and_correct_rows_are_not_execution_proof(self):
		snapshots = [self.snapshot(i) for i in range(4)]
		proof = replication.cluster_evidence(snapshots, snapshots, 1000)
		with self.assertRaisesRegex(replication.DrillFailure, "remote_shards=0"):
			replication.assert_cluster_evidence({"min_remote_shards": 1}, proof)

	def test_one_worker_cannot_satisfy_a_two_worker_assertion(self):
		before = [self.snapshot(i) for i in range(4)]
		after = [self.snapshot(0, delegated=10), self.snapshot(1, received=10),
			self.snapshot(2), self.snapshot(3)]
		proof = replication.cluster_evidence(before, after, 1000)
		with self.assertRaisesRegex(replication.DrillFailure, "remote_nodes=1"):
			replication.assert_cluster_evidence({"min_remote_nodes": 2}, proof)
		after[2] = self.snapshot(2, received=1)
		proof = replication.cluster_evidence(before, after, 1000)
		replication.assert_cluster_evidence({"min_remote_shards": 10, "min_remote_nodes": 2,
			"data_exceeds_node_ram": True}, proof)

	def test_ram_proof_uses_largest_actual_node_budget(self):
		before = [self.snapshot(0), self.snapshot(1, ram=2000)]
		after = [self.snapshot(0, delegated=1), self.snapshot(1, received=1, ram=2000)]
		proof = replication.cluster_evidence(before, after, 1000)
		with self.assertRaisesRegex(replication.DrillFailure, "does not exceed"):
			replication.assert_cluster_evidence({"data_exceeds_node_ram": True}, proof)
		with self.assertRaises(replication.DrillFailure):
			replication.assert_cluster_evidence({"min_remtoe_shards": 1}, proof)

	def test_payload_measurement_excludes_logs_and_retired_generations(self):
		import json
		import uuid
		with tempfile.TemporaryDirectory() as temp:
			shared = Path(temp)
			active, retired = str(uuid.uuid4()), str(uuid.uuid4())
			(shared / "schema.json").write_text(json.dumps({"tables": {
				"items": {"Shards": [{"uuid": active}]}}}))
			(shared / (active + "-id")).write_bytes(b"abcd")
			(shared / (retired + "-id")).write_bytes(b"x" * 1000)
			(shared / ".transactions.log").write_bytes(b"x" * 1000)
			self.assertEqual(replication.cluster_data_bytes(shared), 4)

	def test_config_only_extends_the_ordinary_suite_schema(self):
		with tempfile.TemporaryDirectory() as temp:
			path = Path(temp) / "suite.yaml"
			path.write_text("metadata:\n  description: conversion\n  cluster: true\n"
				"setup:\n  - sql: CREATE TABLE items(id INT)\n"
				"test_cases:\n  - name: normal\n    sql: SELECT 1\n    expect: {rows: 1}\n")
			self.assertEqual(replication.cluster_suite_config(path)["nodes"], 4)
			path.write_text("metadata:\n  cluster:\n    nodes: 1\n")
			with self.assertRaisesRegex(replication.DrillFailure, "2–10"):
				replication.cluster_suite_config(path)

	def test_io_profiles_default_to_fullspeed_and_cli_zero_overrides_yaml(self):
		from types import SimpleNamespace
		with tempfile.TemporaryDirectory() as temp:
			path = Path(temp) / "suite.yaml"
			path.write_text("metadata: {cluster: true}\n")
			config = replication.effective_cluster_config(SimpleNamespace(), path)
			self.assertEqual(config["cluster_bandwidth_mbps"], 0)
			self.assertEqual(config["cluster_latency_ms"], 0)
			self.assertEqual(config["storage_backend"], "filesystem")
			path.write_text("metadata:\n  cluster:\n    cluster_bandwidth_mbps: 1000\n    cluster_latency_ms: 0.1\n    storage_backend: FakeRemote\n    storage_latency_ms: 5\n")
			config = replication.effective_cluster_config(SimpleNamespace(cluster_bandwidth_mbps=0, cluster_latency_ms=0), path)
			self.assertEqual(config["cluster_bandwidth_mbps"], 0)
			self.assertEqual(config["cluster_latency_ms"], 0)
			self.assertEqual(config["storage_backend"], "FakeRemote")
			for value in (-1, float("nan"), float("inf"), True):
				with self.assertRaises(replication.DrillFailure):
					replication.effective_cluster_config(SimpleNamespace(cluster_latency_ms=value), path)

	def test_io_profile_configures_only_the_native_cluster_transport_and_backend(self):
		import json
		from types import SimpleNamespace
		with tempfile.TemporaryDirectory() as temp:
			shared = Path(temp) / "shared"
			shared.mkdir()
			node = SimpleNamespace(node_args=[], data_dir=Path(temp), database="memcp-tests")
			replication.configure_cluster_io(node, dict(cluster_bandwidth_mbps=1000, cluster_latency_ms=0.1,
				storage_backend="FakeRemote", storage_bandwidth_mbps=1000, storage_latency_ms=5), shared)
			self.assertEqual(node.node_args, ["--cluster-bandwidth-mbps=1000", "--cluster-latency-ms=0.1"])
			config = json.loads((node.data_dir / "memcp-tests.json").read_text())
			self.assertEqual(config["prefix"], str(shared.resolve()))
			self.assertEqual(config["backend"], "FakeRemote")
			self.assertEqual(config["latency_ms"], 5)

	def test_io_diagnostics_keep_per_case_counter_differences(self):
		before = {"cluster_receive": {"operations": 2, "bytes": 100, "wait_ns": 500}}
		current = {"cluster_receive": {"operations": 4, "bytes": 300, "wait_ns": 800}}
		self.assertEqual(replication.io_difference(before, current),
			{"cluster_receive": {"operations": 2, "bytes": 200, "wait_ns": 300}})

	def test_capacity_rejection_retains_both_snapshots_without_crediting_remote_work(self):
		from types import SimpleNamespace
		with tempfile.TemporaryDirectory() as temp:
			nodes = [SimpleNamespace(index=i, port=1, password="admin", database="memcp-tests")
				for i in range(2)]
			resource = {"database": "db", "table": "items", "shard": "s1"}
			for node in nodes:
				node.client = mock.Mock()
			nodes[0].client.scm.return_value = json.dumps(json.dumps({
				"state": {"self": {"id": "node-0"}, "exhausted_scans": 3},
				"last_exhausted_scan": resource}))
			calls = []
			def status(node):
				count = calls.count(node.index)
				calls.append(node.index)
				value = self.snapshot(node.index)
				value["budget"].update(ShardMemory=45 + count, ShardBudget=45)
				value["state"].update(capacity=7 + count, connected=1,
					exhausted_scans=2 + (count if node.index == 0 else 0))
				return value
			runner = replication.ClusterSQLTestRunner(nodes[0], nodes, Path(temp), [],
				Path(temp) / "report.json", status)
			case = {"name": "cold scan", "sql": "SELECT id FROM items",
				"expect": {"rows": 0, "data": [], "cluster": {"min_remote_shards": 1}}}
			response = SimpleNamespace(status_code=500,
				text="SQL Error: cluster has insufficient shard RAM capacity", headers={})
			with (mock.patch.object(replication, "io_stats", return_value={}),
					mock.patch.object(runner, "ensure_database"),
					mock.patch.object(runner, "execute_sql", return_value=response) as execute,
					mock.patch("builtins.print")):
				self.assertFalse(runner.run_test_case(case, "memcp-tests"))
			self.assertEqual(sum(call.args[1] == case["sql"] for call in execute.call_args_list), 1)
			self.assertEqual(calls, [0, 1, 0, 1])
			row = json.loads((Path(temp) / "report.json").read_text())[-1]
			self.assertEqual(row["status"], "failed")
			self.assertEqual(row["cluster"]["remote_shards"], 0)
			self.assertEqual(row["cluster"]["shard_admission"]["node-1"], [
				{"bytes": 45, "budget": 45, "capacity": 7, "connected": 1},
				{"bytes": 46, "budget": 45, "capacity": 8, "connected": 1}])
			self.assertEqual(row["cluster"]["last_exhausted_scan"], {"node-0": resource})
			nodes[0].client.scm.assert_called_once_with("(cluster_status true)")
			nodes[1].client.scm.assert_not_called()

	def test_exhausted_scan_never_reports_a_newer_sample_or_masks_the_failure(self):
		node = mock.Mock()
		node.client.scm.return_value = json.dumps({
			"state": {"self": {"id": "node-0"}, "exhausted_scans": 4},
			"last_exhausted_scan": {"table": "later"}})
		self.assertEqual(replication.exhausted_scan_resource(node, "node-0", 3),
			{"unavailable": "sample changed"})
		node.client.scm.side_effect = TimeoutError()
		self.assertEqual(replication.exhausted_scan_resource(node, "node-0", 3),
			{"unavailable": "TimeoutError"})

	def test_correct_sql_cannot_borrow_setup_explain_or_cleanup_remote_work(self):
		from types import SimpleNamespace
		for remote_body in (False, True):
			with self.subTest(remote_body=remote_body), tempfile.TemporaryDirectory() as temp:
				nodes = [SimpleNamespace(index=i, port=1, password="admin", database="memcp-tests")
					for i in range(2)]
				counter = [0]
				calls = []
				def status(node):
					return self.snapshot(node.index, received=counter[0] if node.index else 0,
						delegated=counter[0] if node.index == 0 else 0)
				runner = replication.ClusterSQLTestRunner(nodes[0], nodes, Path(temp), [],
					Path(temp) / "report.json", status)
				def execute(database, sql, *args, **kwargs):
					calls.append(sql)
					if sql != "SELECT 1 AS n" or remote_body:
						counter[0] += 1
					return SimpleNamespace(status_code=200, text='{"n":1}', headers={})
				case = {"name": "same correct result", "setup": [{"sql": "fixture"}],
					"sql": "SELECT 1 AS n", "cleanup": [{"sql": "cleanup"}],
					"expect": {"rows": 1, "data": [{"n": 1}], "cluster": {"min_remote_shards": 1}}}
				with mock.patch.object(replication, "io_stats", return_value={"cluster_receive": {"operations": 0, "bytes": 0, "wait_ns": 0}, "fake_remote": {"operations": 0, "bytes": 0, "wait_ns": 0}}), \
						mock.patch.object(runner, "ensure_database"), \
						mock.patch.object(runner, "execute_sql", side_effect=execute), \
						mock.patch("builtins.print"):
					self.assertEqual(runner.run_test_case(case, "memcp-tests"), remote_body, calls)
				self.assertEqual(runner.results[-1]["cluster"]["remote_shards"], int(remote_body), calls)
				self.assertEqual(counter[0], 3 + int(remote_body))

	def test_reference_comparison_can_preserve_bags_without_requiring_order(self):
		import json
		from types import SimpleNamespace
		for option, actual, passed in (
			(None, [{"n": 2}, {"n": 1}, {"n": 1}], False),
			(False, [{"n": 2}, {"n": 1}, {"n": 1}], True),
			(False, [{"n": 2}, {"n": 2}, {"n": 1}], False),
			("false", [{"n": 2}, {"n": 1}, {"n": 1}], False),
		):
			with self.subTest(option=option, actual=actual), tempfile.TemporaryDirectory() as temp:
				node = SimpleNamespace(port=1, password="admin", database="memcp-tests")
				case = {"name": "bag", "sql": "SELECT n FROM items", "expect": {"rows": 3}}
				if option is not None:
					case["compare_reference_order"] = option
				reference = [{"name": "bag", "sql": case["sql"], "scm": None,
					"status": "passed", "rows": [{"n": 1}, {"n": 1}, {"n": 2}]}]
				runner = replication.ClusterSQLTestRunner(node, [node], Path(temp), [],
					Path(temp) / "report.json", reference=reference)
				response = SimpleNamespace(status_code=200,
					text="\n".join(json.dumps(row) for row in actual), headers={})
				with mock.patch.object(replication, "io_stats", return_value={}), \
						mock.patch.object(runner, "ensure_database"), \
						mock.patch.object(runner, "execute_sql", return_value=response), \
						mock.patch("builtins.print"):
					self.assertEqual(runner.run_test_case(case, "memcp-tests"), passed)


class ClusterFailurePlanTests(unittest.TestCase):
	def runner(self, directory, status=True):
		from types import SimpleNamespace
		nodes = [SimpleNamespace(index=i, port=i+1, password="admin", database="memcp-tests")
			for i in range(2)]
		snapshot = lambda node: {"state": {"self": {"id": f"node-{node.index}"}, "received": 0, "delegated": 0},
			"budget": {"MemoryBudget": 100}}
		return replication.ClusterSQLTestRunner(nodes[0], nodes, directory, [],
			directory / "report.json", snapshot if status else None)

	def test_missing_cluster_response_captures_only_live_profiled_children_once(self):
		with tempfile.TemporaryDirectory() as temp:
			runner = self.runner(Path(temp))
			def child(profile=True, wrapper=False, exited=False):
				node = mock.Mock(spec=replication.Node)
				node.node_args = ["-heap-profile", "failure.pprof"] if profile else []
				node.executor = ["wrapper"] if wrapper else []
				node.process = mock.Mock()
				node.process.poll.return_value = 0 if exited else None
				return node
			live, exited, wrapper, unarmed = child(), child(exited=True), child(wrapper=True), child(False)
			scheme_flag = child()
			scheme_flag.node_args = ["--heap-profile=failure.pprof"]
			runner.nodes = [live, exited, wrapper, unarmed, scheme_flag]
			with mock.patch.object(replication.SQLTestRunner, "run_test_case", return_value=False), mock.patch("builtins.print"):
				for name in ("timeout", "cascade"):
					self.assertFalse(runner.run_test_case({"name": name, "scm": "(+ 1 1)"}, "memcp-tests"))
			self.assertEqual([r["status"] for r in runner.results], ["failed", "failed"])
			live.process.send_signal.assert_called_once_with(replication.signal.SIGUSR1)
			for other in (exited, wrapper, unarmed, scheme_flag):
				other.process.send_signal.assert_not_called()

	def test_only_failed_cluster_cases_capture_bounded_same_context_plans(self):
		from types import SimpleNamespace
		for syntax in (None, "mysql", "psql"):
			for passed, cluster in ((True, True), (False, True), (False, False)):
				with self.subTest(syntax=syntax, passed=passed, cluster=cluster), tempfile.TemporaryDirectory() as temp:
					runner = self.runner(Path(temp), cluster)
					runner.suite_syntax = "tsql"
					calls = []
					def execute(database, query, *args, **kwargs):
						calls.append((query, args, kwargs))
						if query.startswith("EXPLAIN"):
							return SimpleNamespace(status_code=200, text='{"code":"retained"}', headers={})
						return SimpleNamespace(status_code=200, text='{"n":1}' if passed else '{"n":0}', headers={})
					case = {"name": "original result", "syntax": syntax, "username": "member",
						"password": "fixture-only", "headers": {"X-Probe": "retained"},
						"session_id": "same-session", "params": [7], "sql": "SELECT 1 AS n",
						"capture_failure_plans": True, "expect": {"data": [{"n": 1}]}}
					with mock.patch.object(replication, "io_stats", return_value={}), \
							mock.patch.object(runner, "ensure_database"), \
							mock.patch.object(runner, "execute_sql", side_effect=execute), mock.patch("builtins.print"):
						self.assertEqual(runner.run_test_case(case, "memcp-tests"), passed)
					result = json.loads((Path(temp) / "report.json").read_text())[-1]
					self.assertEqual(result["status"], "passed" if passed else "failed")
					self.assertEqual(result["phase"], "cluster" if cluster else "standalone")
					self.assertEqual(result["rows"], [{"n": int(passed)}])
					diagnostics = [call for call in calls if call[0].startswith(("EXPLAIN IR ", "EXPLAIN PHYSICAL "))]
					self.assertEqual(len(diagnostics), 0 if passed else 2)
					if diagnostics:
						self.assertEqual([item["phase"] for item in result["failure_plans"]], ["IR", "PHYSICAL"])
						self.assertTrue(all(item["body"] == '{"code":"retained"}' for item in result["failure_plans"]))
						for _query, args, kwargs in diagnostics:
							self.assertEqual(args[0]["X-Probe"], "retained")
							self.assertEqual(args[0]["Authorization"], "Basic bWVtYmVyOmZpeHR1cmUtb25seQ==")
							self.assertEqual(kwargs, {"syntax": syntax or "tsql", "session_id": "same-session",
								"params": [7], "timeout": 5, "retry_on_connection_failure": False})
					else:
						self.assertNotIn("failure_plans", result)


	def test_diagnostic_remote_activity_cannot_satisfy_the_original_case(self):
		from types import SimpleNamespace
		with tempfile.TemporaryDirectory() as temp:
			runner = self.runner(Path(temp))
			counter = [0]
			runner.status = lambda node: {"state": {"self": {"id": f"node-{node.index}"},
				"received": counter[0] if node.index else 0,
				"delegated": counter[0] if node.index == 0 else 0}, "budget": {"MemoryBudget": 100}}
			def execute(_database, query, *args, **kwargs):
				if query.startswith(("EXPLAIN IR ", "EXPLAIN PHYSICAL ")):
					counter[0] += 1
				return SimpleNamespace(status_code=200,
					text='{"code":"retained"}' if query.startswith("EXPLAIN") else '{"n":1}', headers={})
			case = {"name": "correct local rows are insufficient", "sql": "SELECT 1 AS n",
				"capture_failure_plans": True,
				"expect": {"data": [{"n": 1}], "cluster": {"min_remote_shards": 1}}}
			with mock.patch.object(replication, "io_stats", return_value={}), \
					mock.patch.object(runner, "ensure_database"), \
					mock.patch.object(runner, "execute_sql", side_effect=execute), mock.patch("builtins.print"):
				self.assertFalse(runner.run_test_case(case, "memcp-tests"))
			self.assertEqual(counter[0], 2)
			self.assertEqual(runner.results[-1]["cluster"]["remote_shards"], 0)
			self.assertEqual(runner.results[-1]["rows"], [{"n": 1}])
			self.assertEqual(runner.results[-1]["status"], "failed")

	def test_large_or_failed_diagnostics_do_not_publish_unbounded_or_secret_details(self):
		from types import SimpleNamespace
		with tempfile.TemporaryDirectory() as temp:
			runner = self.runner(Path(temp))
			response = SimpleNamespace(status_code=200, text="é" * (1024 * 1024))
			with mock.patch.object(runner, "execute_sql", return_value=response):
				plans = runner.capture_failure_plans({"sql": "SELECT 1"}, "memcp-tests")
			self.assertTrue(all(item["omitted"] == "diagnostic response budget" for item in plans))
			self.assertTrue(all("body" not in item for item in plans))
			self.assertLess(len(json.dumps(plans).encode()), 4096)
			with mock.patch.object(runner, "execute_sql", side_effect=RuntimeError("fixture-secret")):
				plans = runner.capture_failure_plans({"sql": "SELECT 1"}, "memcp-tests")
			self.assertEqual([item["error"] for item in plans], ["RuntimeError", "RuntimeError"])
			self.assertNotIn("fixture-secret", json.dumps(plans))

	def test_nonselect_and_explicit_batch_inputs_are_declined(self):
		with tempfile.TemporaryDirectory() as temp:
			runner = self.runner(Path(temp))
			for query in ("SELECT 1; DELETE FROM items", "UPDATE items SET n=1", "-- comment\nSELECT 1", None):
				with self.subTest(query=query), mock.patch.object(runner, "execute_sql") as execute:
					result = runner.capture_failure_plans({"sql": query}, "memcp-tests")
					execute.assert_not_called()
					self.assertIn("omitted", result[0])


class SharedFilesystemFixtureTests(unittest.TestCase):
	def fixture(self, directory):
		from types import SimpleNamespace
		root = Path(directory)
		private = root / "private"
		private.mkdir()
		shared = root / "shared" / "db"
		shared.mkdir(parents=True)
		node = object.__new__(replication.Node)
		node.data_dir, node.database, node.node_args = private, "db", []
		config = {"storage_backend": "filesystem", "cluster_bandwidth_mbps": 0,
			"cluster_latency_ms": 0, "storage_latency_ms": 0, "storage_bandwidth_mbps": 0}
		return node, config, shared

	def test_filesystem_root_keeps_payload_outside_private_node_directory(self):
		with tempfile.TemporaryDirectory() as directory:
			node, config, shared = self.fixture(directory)
			replication.configure_cluster_io(node, config, shared)
			backend = json.loads((node.data_dir / "db.json").read_text())
			self.assertEqual(backend, {"backend": "filesystem", "root": str(shared.parent.resolve())})
			self.assertEqual(node.database_directory(), shared.resolve())
			self.assertFalse((node.data_dir / "db").exists())
			self.assertFalse((node.data_dir / "db").is_symlink())

	def test_fake_remote_retains_direct_prefix_and_io_limits(self):
		with tempfile.TemporaryDirectory() as directory:
			node, config, shared = self.fixture(directory)
			config.update(storage_backend="FakeRemote", storage_latency_ms=7,
				storage_bandwidth_mbps=23, cluster_latency_ms=11, cluster_bandwidth_mbps=29)
			replication.configure_cluster_io(node, config, shared)
			self.assertEqual(json.loads((node.data_dir / "db.json").read_text()),
				{"backend": "FakeRemote", "prefix": str(shared.resolve()),
				 "latency_ms": 7, "bandwidth_mbps": 23})
			self.assertEqual(node.database_directory(), shared.resolve())
			self.assertEqual(node.node_args, ["--cluster-bandwidth-mbps=29", "--cluster-latency-ms=11"])

	def test_filesystem_child_must_match_native_database_component(self):
		with tempfile.TemporaryDirectory() as directory:
			node, config, shared = self.fixture(directory)
			with self.assertRaisesRegex(replication.DrillFailure, "native database name"):
				replication.configure_cluster_io(node, config, shared.parent / "different")
			self.assertFalse((node.data_dir / "db.json").exists())
			self.assertEqual(node.database_directory(), node.data_dir / "db")


if __name__ == "__main__":
	unittest.main()
