#!/usr/bin/env python3
#
# Copyright (C) 2026  Carl-Philip Haensch
#
# This program is free software: you can redistribute it and/or modify
# it under the terms of the GNU General Public License as published by
# the Free Software Foundation, either version 3 of the License, or
# (at your option) any later version.
#
# This program is distributed in the hope that it will be useful,
# but WITHOUT ANY WARRANTY; without even the implied warranty of
# MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
# GNU General Public License for more details.
#
# You should have received a copy of the GNU General Public License
# along with this program.  If not, see <https://www.gnu.org/licenses/>.

"""Regression tests for SQL runner response classification."""

from pathlib import Path
from types import SimpleNamespace
from unittest import mock
import os
import json
import io
from contextlib import redirect_stdout
import concurrent.futures
from http.server import BaseHTTPRequestHandler, HTTPServer
import itertools
import requests
import re
import shlex
import signal
import subprocess
import socket
import sys
import tempfile
import threading
import time
import unittest


sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from run_sql_tests import (  # noqa: E402
    COMPILE_TIMING_SAMPLES,
    PERFORMANCE_ARCH_ENV,
    PERFORMANCE_CALIBRATION_ROUNDS,
    PERFORMANCE_MEASURED_NS_ENV,
    PERFORMANCE_REFERENCE_NS_ENV,
    PERFORMANCE_REFERENCE_NS_PER_MIB,
    PERFORMANCE_SCALE_ENV,
    PLANNER_TIME_TOLERANCE_FACTOR,
    SQLTestRunner,
    _load_runner_config,
    adaptive_measurement_complete,
    cleanup_memcp_artifacts,
    discover_performance_ci_suites,
    find_free_port,
    is_error_response,
    initialize_performance_recording,
    load_perf_regression_waivers,
    load_performance_scale,
    observe_atomic_json,
    parse_perf_regression_waivers,
    performance_ab_threshold_ms,
    performance_fixture_cases,
    run_performance_ab,
    summarize_performance_fixtures,
    validate_performance_fixture,
    validate_reusable_fixture,
    performance_shard_paths,
    performance_architecture,
    performance_case_fingerprint,
    performance_case_key,
    performance_regression_pct,
    performance_sample_ns,
    performance_measurement_ns,
    performance_uses_row_template,
    prepare_memcp_data_dir,
    print_memcp_log,
    resolve_timing_aggregation,
    performance_scale_from_samples,
    planner_time_limit_with_tolerance_ms,
    publish_performance_scale,
    request_shared_supervisor_restart,
    revision_specific_scm,
    scm_abi_fixture_sources,
    resolve_timing_samples,
    resolve_warmup_runs,
    run_test_specs,
    scaled_compile_time_limit_ms,
    scaled_wall_clock_limit_ms,
    sql_request_is_retry_safe,
    start_memcp_process,
    suite_execution_mode,
    suite_schedule,
    suite_restart_weight,
    select_sql_group,
    SQL_ORDINARY_GROUPS,
    SQL_RESTART_GROUPS,
    ordinary_suite_inputs,
    scan_debugging_cluster,
    suite_scan_debugging,
    wait_for_shared_supervisor_generation,
)
from tools.check_test_table_names import mutable_table_collisions  # noqa: E402


class ManagedDataDirectoryContractTest(unittest.TestCase):
    def test_free_port_probe_rejects_an_already_bound_reuse_socket(self):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as owner:
            owner.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            owner.bind(("", 0))
            port = owner.getsockname()[1]
            with mock.patch("run_sql_tests.random.sample", return_value=[port]):
                with self.assertRaises(RuntimeError):
                    find_free_port()

    def test_free_port_probe_avoids_ephemeral_listener_offsets(self):
        with mock.patch("run_sql_tests.Path.read_text", return_value="24001 24003"), \
                mock.patch("run_sql_tests.random.sample", side_effect=lambda ports, count: ports[:count]) as sample:
            port = find_free_port(24000, 24004)
        self.assertEqual(port, 24000)
        self.assertEqual(sample.call_args.args[0], [24000])

    def test_free_port_probe_avoids_ephemeral_mysql_and_tds_offsets(self):
        with mock.patch("run_sql_tests.Path.read_text", return_value="25000 27000"), \
                mock.patch("run_sql_tests.random.sample", side_effect=lambda ports, count: ports[:count]) as sample:
            with self.assertRaises(RuntimeError):
                find_free_port(24000, 24004)
        self.assertEqual(sample.call_args.args[0], [])

    def test_free_port_probe_returns_a_listenable_port(self):
        port = find_free_port()
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
            listener.bind(("", port))
            listener.listen(1)

    def test_optional_cpu_profile_keeps_the_managed_server_contract(self):
        for profile in ("", "/owned/trial.pprof"):
            with self.subTest(profile=profile), \
                    mock.patch.dict(os.environ, {"MEMCP_CPU_PROFILE_FILE": profile}), \
                    mock.patch("run_sql_tests.open", mock.mock_open()), \
                    mock.patch("run_sql_tests.subprocess.Popen") as start, \
                    mock.patch("run_sql_tests.wait_for_memcp", return_value=True):
                start_memcp_process(4321, data_dir="/owned/test-data")
            command = start.call_args.args[0]
            self.assertEqual(command[-1], "lib/main.scm")
            self.assertEqual(command[1:3], ["-data", "/owned/test-data"])
            self.assertEqual("-profile" in command, bool(profile))
            if profile:
                self.assertEqual(command[command.index("-profile") + 1], profile)

    def test_successful_trial_keeps_server_log_before_cleanup(self):
        with tempfile.TemporaryDirectory() as root:
            log = Path(root) / "server.log"
            artifact = Path(root) / "trial.memcp.log"
            contents = "rebuilding shard\ncompleted measurement\n"
            log.write_text(contents)
            with mock.patch("run_sql_tests._memcp_log_file", str(log)), \
                    mock.patch.dict(os.environ, {"MEMCP_SERVER_LOG_ARTIFACT": str(artifact)}):
                cleanup_memcp_artifacts(None)
            self.assertFalse(log.exists())
            self.assertEqual(artifact.read_text(), contents)

    def test_failure_artifact_keeps_crash_header_after_cleanup(self):
        with tempfile.TemporaryDirectory() as root:
            log = Path(root) / "server.log"
            artifact = Path(root) / "trial.memcp.log"
            contents = "fatal error: crash header\n" + "stack frame\n" * 150
            log.write_text(contents)
            output = io.StringIO()
            with mock.patch("run_sql_tests._memcp_log_file", str(log)), \
                    mock.patch.dict(os.environ, {"MEMCP_FAILURE_LOG_ARTIFACT": str(artifact)}), \
                    redirect_stdout(output):
                print_memcp_log(tail=100)
                cleanup_memcp_artifacts(None)
            self.assertFalse(log.exists())
            self.assertNotIn("crash header", output.getvalue())
            self.assertEqual(artifact.read_text(), contents)

    def test_default_directory_and_log_are_removed(self):
        with tempfile.TemporaryDirectory() as root:
            root_path = Path(root)
            owned = root_path / "memcp-sql-tests-4321-random"

            def make_owned_dir(**_kwargs):
                owned.mkdir()
                return str(owned)

            with mock.patch.dict(os.environ, {}, clear=False), \
                    mock.patch("run_sql_tests.tempfile.mkdtemp", side_effect=make_owned_dir):
                os.environ.pop("MEMCP_TEST_DATA_DIR", None)
                data_dir, owned_data_dir = prepare_memcp_data_dir(4321)

            self.assertEqual(data_dir, str(owned))
            self.assertEqual(owned_data_dir, owned)
            (owned / "schema.json").write_text("{}", encoding="utf-8")
            log = root_path / "memcp-test-4321.log"
            log.write_text("test log", encoding="utf-8")

            with mock.patch("run_sql_tests._memcp_log_file", str(log)):
                cleanup_memcp_artifacts(owned_data_dir)

            self.assertFalse(owned.exists())
            self.assertFalse(log.exists())

    def test_configured_directory_remains_user_owned(self):
        with tempfile.TemporaryDirectory() as root:
            configured = Path(root) / "persistent-test-data"
            configured.mkdir()
            with mock.patch.dict(
                os.environ, {"MEMCP_TEST_DATA_DIR": str(configured)}, clear=False,
            ):
                data_dir, owned_data_dir = prepare_memcp_data_dir(4321)
                cleanup_memcp_artifacts(owned_data_dir)

            self.assertEqual(data_dir, str(configured))
            self.assertIsNone(owned_data_dir)
            self.assertTrue(configured.exists())

    def test_failed_start_stops_process_and_closes_log(self):
        proc = mock.Mock()
        logfile = mock.mock_open()
        with mock.patch("run_sql_tests.open", logfile), \
                mock.patch("run_sql_tests.subprocess.Popen", return_value=proc), \
                mock.patch("run_sql_tests.wait_for_memcp", return_value=False), \
                mock.patch("run_sql_tests.print_memcp_log"), \
                mock.patch("run_sql_tests.stop_memcp_process") as stop:
            started = start_memcp_process(4321, data_dir="/owned/test-data")

        self.assertIsNone(started)
        stop.assert_called_once_with(proc)
        logfile().close.assert_called_once_with()


class UpgradeSnapshotContractTest(unittest.TestCase):
    """Exercise the existing shell runner's inline exporter without a server."""

    def setUp(self):
        script = Path(__file__).resolve().parents[1] / "tests/storage/persistence/upgrade-validate.sh"
        code = script.read_text().split("<<'PYTHON'\n", 1)[1].split("\nPYTHON", 1)[0]
        definitions = code.rsplit("\ntry:\n", 1)[0]
        self.exporter = {}
        with mock.patch.object(sys, "argv", ["-", str(script), "1", "compare", "unused", ""]):
            exec(compile(definitions, str(script), "exec"), self.exporter)

    def fixture(self):
        import base64
        encode = lambda value: base64.b64encode(value).decode("ascii")
        columns = [{"name": "id", "encoding": "integer", "metadata": {"Type": encode(b"INT")}},
                   {"name": "value", "encoding": "bytes-base64", "metadata": {"Type": encode(b"BLOB")}}]
        return {"format": "memcp-upgrade-values-v1", "tables": {
            "up_string_nodict": {"columns": columns, "rows": [
                ["50", encode(b"previously unchecked row")],
                ["51", None], ["52", encode(b"NULL")],
                ["53", encode(b"a\x00b\tc\nd\r\xff")]]},
            "up_blob": {"columns": columns, "rows": [["1", encode(b"a" * 3000)]]},
            "up_json": {"columns": columns, "rows": [["1", encode(b'{"nested":{"v":42}}')]]},
            "up_float": {"columns": [{"name": "v", "encoding": "number", "metadata": {"Type": encode(b"DOUBLE")}}],
                         "rows": [["-0"], ["1.1557281258737144"]]}}}

    def test_every_value_and_inventory_difference_fails(self):
        import base64
        import copy

        def replace_bytes(tables, table, before, after):
            row = tables[table]["rows"][0]
            value = base64.b64decode(row[1]).replace(before, after, 1)
            row[1] = base64.b64encode(value).decode("ascii")

        changes = [
            lambda t: t["up_string_nodict"]["rows"][0].__setitem__(1, "Y29ycnVwdA=="),
            lambda t: replace_bytes(t, "up_blob", b"a" * 3000, b"a" * 1500 + b"b" + b"a" * 1499),
            lambda t: replace_bytes(t, "up_json", b"42", b"43"),
            lambda t: t["up_float"]["rows"][0].__setitem__(0, "0"),
            lambda t: t["up_float"]["rows"][1].__setitem__(0, "1.1557281258737146"),
            lambda t: t["up_string_nodict"]["rows"][1].__setitem__(1, "TlVMTA=="),
            lambda t: t["up_string_nodict"]["rows"].append(t["up_string_nodict"]["rows"][0]),
            lambda t: t["up_float"]["columns"][0].__setitem__("metadata", {"Type": base64.b64encode(b"INT").decode("ascii")}),
            lambda t: t.pop("up_json"),
        ]
        expected = self.fixture()
        for change in changes:
            with self.subTest(change=change):
                actual = copy.deepcopy(expected)
                change(actual["tables"])
                self.exporter["capture"] = lambda: actual
                with self.assertRaises(ValueError):
                    self.exporter["compare"](expected)

    def test_decimal_zero_only_is_canonicalized_without_mutating_oracle(self):
        import base64
        import copy
        for sql_type in ("DECIMAL(10,2)", "NUMERIC(10,2)"):
            with self.subTest(sql_type=sql_type):
                expected = {"format": "memcp-upgrade-values-v1", "tables": {"up_zero": {
                    "columns": [{"name": "v", "encoding": "number", "metadata": {
                        "Type": base64.b64encode(sql_type.encode("ascii")).decode("ascii")}}],
                    "rows": [["-0"], ["0"], ["1.25"], [None]]}}}
                unchanged = copy.deepcopy(expected)
                actual = copy.deepcopy(expected)
                actual["tables"]["up_zero"]["rows"] = [[None], ["1.25"], ["0"], ["0"]]
                self.exporter["capture"] = lambda: actual
                self.exporter["compare"](expected)
                self.assertEqual(expected, unchanged)
                for rows in ([[None], ["1.26"], ["0"], ["0"]],
                             [[None], ["1.25"], [None], ["0"]],
                             [[None], ["1.25"], ["0"]]):
                    actual["tables"]["up_zero"]["rows"] = rows
                    with self.assertRaises(ValueError):
                        self.exporter["compare"](expected)

    def test_malformed_snapshot_width_is_rejected_without_truncation(self):
        import copy
        expected = self.fixture()
        self.exporter["capture"] = lambda: expected
        malformed = copy.deepcopy(expected)
        malformed["tables"]["up_float"]["rows"][0].append("extra")
        with self.assertRaises(ValueError):
            self.exporter["compare"](malformed)

    def test_binary_null_and_record_boundaries_survive_capture(self):
        import base64
        raw = b"nul\x00tab\tline\ncarriage\rslash\\invalid\xff"
        token = base64.b64encode(raw)
        replies = [
            [[b"up_bytes"]],
            [[b"Type", b"Field", b"Collation", b"RawType", b"Dimensions", b"Null",
              b"Key", b"Default", b"DefaultExpression", b"Extra", b"Privileges", b"Comment",
              b"RowEstimate"],
             [b"INT", b"id"] + [b""] * 10 + [b"3"],
             [b"BLOB", b"content"] + [b""] * 10 + [b"3"]],
            [[b"0", b"1", b"0", token], [b"0", b"2", b"1", b"NULL"],
             [b"0", b"3", b"0", base64.b64encode(b"NULL")]],
        ]
        self.exporter["query"] = mock.Mock(side_effect=replies)
        captured = self.exporter["capture"]()["tables"]["up_bytes"]
        self.assertNotIn("RowEstimate", captured["columns"][0]["metadata"])
        self.assertEqual(captured["columns"][0]["name"], "id")
        rows = captured["rows"]
        self.assertEqual(base64.b64decode(rows[0][1]), raw)
        self.assertIsNone(rows[1][1])
        self.assertEqual(base64.b64decode(rows[2][1]), b"NULL")

    def test_sql_failure_is_fatal_even_with_empty_stdout(self):
        import subprocess
        with mock.patch.object(subprocess, "run", side_effect=subprocess.CalledProcessError(1, "mysql", b"", b"SQL failed")):
            with self.assertRaises(subprocess.CalledProcessError):
                self.exporter["capture"]()

    def test_post_dml_oracle_preserves_untouched_values(self):
        def table(names, rows):
            return {"columns": [{"name": n} for n in names], "rows": rows}
        expected = {"tables": {
            "up_float": table(["id", "val"], [["0", "1.25"], ["1", "2.75"]]),
            "up_const": table(["id", "status"], [["0", "YWN0aXZl"]]),
            "up_enum": table(["id", "grade"], [["98", "RA=="], ["99", "RA=="]]),
            "up_compute": table(["id", "val", "doubled"], [["1", "5", "10"], ["2", "7", "14"]]),
            "up_unrelated": table(["id", "bytes"], [["50", "AAkK/w=="]]),
        }}
        actual = self.exporter["changed_oracle"](expected)["tables"]
        self.assertEqual(actual["up_float"]["rows"], [["0", "3.14159"], ["1", "2.75"]])
        self.assertEqual(actual["up_const"]["rows"], [["0", "YWN0aXZl"], ["50", "YWN0aXZl"]])
        self.assertEqual(actual["up_enum"]["rows"], [["98", "RA=="]])
        self.assertEqual(actual["up_compute"]["rows"], [["1", "100", "200"], ["2", "7", "14"]])
        self.assertEqual(actual["up_unrelated"]["rows"], [["50", "AAkK/w=="]])

    def test_oracle_cannot_be_overwritten(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "old.json"
            self.exporter["write_new"](path, self.fixture())
            before = path.read_bytes()
            with self.assertRaises(FileExistsError):
                self.exporter["write_new"](path, {})
            self.assertEqual(path.read_bytes(), before)


class UpgradeWorkflowContractTest(unittest.TestCase):
    def setUp(self):
        import yaml
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/upgrade-compatibility.yml"
        self.jobs = yaml.safe_load(workflow.read_text())["jobs"]

    def test_required_gate_rejects_failed_cancelled_and_skipped_work(self):
        import subprocess
        gate = self.jobs["upgrade-compatibility"]
        self.assertEqual(gate["if"], "always()")
        self.assertCountEqual(gate["needs"], ["changes", "versions", "check-upgrade", "check-source-definitions"])
        code = gate["steps"][0]["run"]
        statuses = ("success", "failure", "cancelled", "skipped")
        for relevant, event, changes, versions, upgrade, source_definitions in itertools.product(
                ("true", "false"), ("pull_request", "workflow_dispatch"), statuses, statuses, statuses, statuses):
            with self.subTest(relevant=relevant, event=event, changes=changes, versions=versions, upgrade=upgrade, source_definitions=source_definitions):
                env = dict(os.environ, CHANGE_RESULT=changes, RELEVANT=relevant,
                           VERSION_RESULT=versions, UPGRADE_RESULT=upgrade,
                           SOURCE_DEFINITION_RESULT=source_definitions, EVENT_NAME=event)
                result = subprocess.run(["bash", "-c", code], env=env, capture_output=True)
                needed = relevant == "true" or event == "workflow_dispatch"
                expected = changes == "success" and (
                    versions == upgrade == source_definitions == ("success" if needed else "skipped"))
                self.assertEqual(result.returncode == 0, expected)

    def select_refs(self, requested, base=""):
        import subprocess
        step = next(step for step in self.jobs["versions"]["steps"]
                    if step.get("id") == "refs")
        # A commit hook exports its own repository/index paths and Git -c
        # settings. The disposable fixture must own all of its Git operations.
        environment = {key: value for key, value in os.environ.items()
                       if not key.startswith("GIT_")}
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            subprocess.run(["git", "init", "-b", "master"], cwd=repo,
                           env=environment, check=True, capture_output=True)
            subprocess.run(["git", "config", "user.email", "upgrade@example.invalid"],
                           cwd=repo, env=environment, check=True)
            subprocess.run(["git", "config", "user.name", "Upgrade Test"], cwd=repo,
                           env=environment, check=True)
            commits = []
            for number in range(3):
                (repo / "revision").write_text(str(number))
                subprocess.run(["git", "add", "revision"], cwd=repo, env=environment, check=True)
                subprocess.run(["git", "commit", "-m", "revision " + str(number)],
                               cwd=repo, env=environment, check=True, capture_output=True)
                commits.append(subprocess.run(
                    ["git", "rev-parse", "HEAD"], cwd=repo, check=True,
                    env=environment, capture_output=True, text=True).stdout.strip())
            subprocess.run(["git", "tag", "upgrade-release-0.1", commits[0]],
                           cwd=repo, env=environment, check=True)
            subprocess.run(["git", "tag", "upgrade-release-0.2", commits[1]],
                           cwd=repo, env=environment, check=True)
            subprocess.run(["git", "tag", "unrelated-release", commits[0]],
                           cwd=repo, env=environment, check=True)
            subprocess.run(["git", "update-ref", "refs/remotes/origin/master", commits[2]],
                           cwd=repo, env=environment, check=True)
            output = Path(tmp) / "output"
            env = dict(environment, REQUESTED_REFS=requested, PR_BASE_REF=base,
                       GITHUB_OUTPUT=str(output))
            result = subprocess.run(["bash", "-c", step["run"]], cwd=repo,
                                    env=env, capture_output=True)
            refs = None
            if output.exists():
                refs = json.loads(output.read_text().removeprefix("predecessors="))
            return result.returncode, refs, commits

    def test_fixture_git_does_not_inherit_hook_repository(self):
        environment = {key: value for key, value in os.environ.items()
                       if not key.startswith("GIT_")}
        with tempfile.TemporaryDirectory() as directory:
            caller = Path(directory)

            def git(*arguments):
                return subprocess.check_output(["git", "-C", str(caller), *arguments],
                                               env=environment, text=True).strip()

            git("init", "-b", "master")
            git("config", "core.hooksPath", "/dev/null")
            git("config", "user.name", "Caller")
            git("config", "user.email", "caller@example.invalid")
            (caller / "sentinel").write_text("caller-owned contents")
            git("add", "sentinel")
            git("commit", "-m", "caller-owned commit")
            before = (git("rev-parse", "HEAD"), git("tag"),
                      (caller / ".git/config").read_bytes(), (caller / ".git/index").read_bytes())
            with mock.patch.dict(os.environ, {
                    "GIT_DIR": str(caller / ".git"), "GIT_COMMON_DIR": str(caller / ".git"),
                    "GIT_WORK_TREE": str(caller), "GIT_INDEX_FILE": str(caller / ".git/index"),
                    "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "user.name",
                    "GIT_CONFIG_VALUE_0": "Inherited hook identity"}):
                status, refs, _commits = self.select_refs("[]")
            self.assertEqual(status, 0)
            self.assertEqual(len(refs), 3)
            after = (git("rev-parse", "HEAD"), git("tag"),
                     (caller / ".git/config").read_bytes(), (caller / ".git/index").read_bytes())
            self.assertEqual(after, before, "fixture Git commands changed their caller's repository")
            self.assertEqual((caller / "sentinel").read_text(), "caller-owned contents")

    def test_previous_master_and_every_release_pin_are_selected(self):
        status, refs, commits = self.select_refs("[]")
        self.assertEqual(status, 0)
        self.assertEqual(refs, [
            {"ref": commits[2], "label": "previous-master"},
            {"ref": commits[0], "label": "upgrade-release-0.1"},
            {"ref": commits[1], "label": "upgrade-release-0.2"},
        ])

    def test_requested_refs_are_additive_and_commits_are_deduplicated(self):
        status, refs, commits = self.select_refs(
            '["upgrade-release-0.1", "master", "upgrade-release-0.1"]', "master")
        self.assertEqual(status, 0)
        self.assertEqual([entry["ref"] for entry in refs],
                         [commits[2], commits[0], commits[1]])
        self.assertEqual(refs[0]["label"], "previous-master")

    def test_predecessor_invalid_input_does_not_publish_matrix(self):
        for value in ("invalid JSON", '"master"', "null", "{}", "[1]", '[""]', '["  "]',
                      json.dumps(["ref" + str(i) for i in range(17)])):
            with self.subTest(value=value):
                status, refs, _commits = self.select_refs(value)
                self.assertNotEqual(status, 0)
                self.assertIsNone(refs)


class HookDiagnosticsContractTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(__file__).resolve().parents[1]
        self.hook = (self.root / "git-pre-commit").read_text()

    def function(self, name):
        start = self.hook.index(name + "() {\n")
        end = self.hook.index("\n}\n", start) + 3
        return self.hook[start:end]

    def test_reaped_shutdown_restarts_without_crash_backoff(self):
        # Exercise the real loop with three short-lived children. Observe
        # waiting decisions without relying on process scheduling or elapsed time.
        with tempfile.TemporaryDirectory() as directory:
            child = Path(directory, "memcp")
            child.write_text("""#!/bin/bash
echo "$*" >> launches
if [[ $(wc -l < launches) == 2 ]]; then exit 7; fi
""")
            child.chmod(0o700)
            script = self.function("run_memcp_forever") + """
test_port=51000
enable_mysql=0
enable_tds=0
test_data_dir=fixture
memcp_log=out
supervisor_generation_file=generation
pkill() { :; }
sleep() { echo "delay $1" >> events; }
wait() {
    builtin wait "$1"
    result=$?
    echo "exit $(cat generation) $result" >> events
    if (( generation >= 3 )); then exit 0; fi
    return "$result"
}
run_memcp_forever
"""
            result = subprocess.run(["bash", "-c", script], cwd=directory,
                                    capture_output=True, text=True, timeout=5, check=True)
            self.assertIn("code=7", result.stdout)
            self.assertEqual(Path(directory, "events").read_text().splitlines(),
                             ["delay 1", "exit 1 0", "exit 2 7", "delay 0.5",
                              "delay 1", "exit 3 0"])
            launches = Path(directory, "launches").read_text().splitlines()
            self.assertEqual(launches, [launches[0]] * 3)
            self.assertIn("-data fixture", launches[0])

    def test_nonresponding_http_readiness_has_overall_deadline(self):
        import socketserver
        import subprocess
        release = threading.Event()
        connected = threading.Event()

        class SilentHandler(socketserver.BaseRequestHandler):
            def handle(self):
                connected.set()
                release.wait(5)

        try:
            server = socketserver.ThreadingTCPServer(("127.0.0.1", 0), SilentHandler)
        except PermissionError as error:
            self.skipTest("local sockets unavailable: " + str(error))
        server.daemon_threads = True
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            code = self.function("wait_for_sql_ready") + "\ntest_port=" + str(server.server_address[1]) + "\nwait_for_sql_ready 1 1\n"
            started = time.monotonic()
            result = subprocess.run(["bash", "-c", code], capture_output=True, timeout=4,
                                    env=dict(os.environ, NO_PROXY="localhost,127.0.0.1"))
            self.assertNotEqual(result.returncode, 0)
            self.assertTrue(connected.is_set(), "probe must reach the silent HTTP listener")
            self.assertLess(time.monotonic() - started, 3)
        finally:
            release.set()
            server.shutdown()
            server.server_close()
            worker.join(timeout=2)

    def test_failed_curl_cannot_pass_with_http_200_output(self):
        import subprocess
        code = self.function("wait_for_sql_ready") + "\ncurl() { printf 200; return 28; }\ntest_port=1\nwait_for_sql_ready 1 1\n"
        result = subprocess.run(["bash", "-c", code], capture_output=True, timeout=4)
        self.assertNotEqual(result.returncode, 0)

    def test_failure_and_signal_keep_partial_suite_and_server_logs(self):
        import subprocess
        traps = self.hook[
            self.hook.index("trap 'cleanup"):
            self.hook.index("\nif ! prepare_test_data_dir;")
        ]
        for action, expected in (("exit 1", 1), ("kill -TERM $$", 143), ("kill -INT $$", 130)):
            with self.subTest(action=action), tempfile.TemporaryDirectory() as tmp:
                logs = Path(tmp) / "logs"
                logs.mkdir()
                (logs / "suite.out").write_bytes(b"partial test output\n")
                server = Path(tmp) / "server.log"
                server.write_bytes(b"server diagnostics\n")
                code = self.function("cleanup") + "\nstop_supervisor() { printf '%s' \"${1:-TERM}\" > \"$tmpdir/stop-signal\"; }\n"
                code += 'did_cleanup=0\nactive_pids=()\n' + traps + "\n" + action
                result = subprocess.run(["bash", "-c", code], capture_output=True, timeout=4,
                                        env=dict(os.environ, tmpdir=str(logs), memcp_log=str(server)))
                self.assertEqual(result.returncode, expected)
                self.assertEqual((logs / "suite.out").read_bytes(), b"partial test output\n")
                self.assertEqual((logs / "memcp.log").read_bytes(), b"server diagnostics\n")
                self.assertEqual((logs / "stop-signal").read_text(), "USR2")

    def test_cleanup_removes_only_hook_owned_data_directory(self):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            owned = root / "owned-data"
            owned.mkdir()
            (owned / "schema.json").write_text("{}", encoding="utf-8")
            logs = root / "logs"
            logs.mkdir()
            code = self.function("cleanup")
            code += "\nstop_supervisor() { :; }\n"
            code += "did_cleanup=0\nactive_pids=()\ncleanup 0\n"
            result = subprocess.run(
                ["bash", "-c", code], capture_output=True, timeout=4,
                env=dict(os.environ, tmpdir=str(logs), memcp_log=str(logs / "memcp.log"),
                         test_data_dir=str(owned), test_data_dir_owned="1"),
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertFalse(owned.exists())

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            configured = root / "configured-data"
            configured.mkdir()
            logs = root / "logs"
            logs.mkdir()
            code = self.function("cleanup")
            code += "\nstop_supervisor() { :; }\n"
            code += "did_cleanup=0\nactive_pids=()\ncleanup 0\n"
            result = subprocess.run(
                ["bash", "-c", code], capture_output=True, timeout=4,
                env=dict(os.environ, tmpdir=str(logs), memcp_log=str(logs / "memcp.log"),
                         test_data_dir=str(configured), test_data_dir_owned="0"),
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue(configured.exists())

    def test_prepared_store_is_exported_to_connect_only_workers(self):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            expected = Path(tmp) / "owned-data"
            code = self.function("prepare_test_data_dir")
            code += '\ntest_port=4321\ntest_data_dir=""\ntest_data_dir_owned=0\n'
            code += f'mktemp() {{ mkdir -p "{expected}"; printf "%s\\n" "{expected}"; }}\n'
            code += 'prepare_test_data_dir\nprintf "%s|%s|%s" "$test_data_dir" '
            code += '"$test_data_dir_owned" "$MEMCP_TEST_DATA_DIR"\n'
            result = subprocess.run(
                ["bash", "-c", code], capture_output=True, text=True, timeout=4,
                env={key: value for key, value in os.environ.items()
                     if key != "MEMCP_TEST_DATA_DIR"},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, f"{expected}|1|{expected}")

    def test_supervisor_dumps_only_owned_child_and_does_not_restart(self):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            child = root / "memcp"
            child.write_text("#!/usr/bin/env python3\nimport signal,sys,time\n"
                             "def quit(sig, frame):\n print('OWNED STACK REQUEST', flush=True)\n sys.exit(0)\n"
                             "signal.signal(signal.SIGQUIT, quit)\nprint('CHILD READY', flush=True)\n"
                             "while True: time.sleep(0.1)\n")
            child.chmod(0o755)
            code = self.function("run_memcp_forever") + "\n" + self.function("stop_supervisor")
            code += '\npkill() { :; }\nenable_mysql=0\ntest_port=12345\ntest_data_dir=unused\n'
            code += 'run_memcp_forever &\nsupervisor_pid=$!\n'
            code += 'for i in {1..40}; do if grep -q "CHILD READY" "$memcp_log" 2>/dev/null; then break; fi; sleep 0.1; done\n'
            code += 'stop_supervisor USR2\n'
            result = subprocess.run(["bash", "-c", code], cwd=root, capture_output=True, timeout=8,
                                    env=dict(os.environ, memcp_log=str(root / "server.log"),
                                             supervisor_generation_file=str(root / "generation")))
            self.assertEqual(result.returncode, 0, result.stderr)
            log = (root / "server.log").read_text()
            self.assertEqual(log.count("CHILD READY"), 1)
            self.assertEqual(log.count("OWNED STACK REQUEST"), 1)

    def test_suite_start_is_visible_before_readiness_and_traps_cover_startup(self):
        code = self.function("run_one")
        self.assertLess(code.index("START suite"), code.index("wait_for_sql_ready"))
        self.assertLess(self.hook.index("trap 'cleanup"), self.hook.index("if ! start_supervisor;"))

    def test_ci_timeout_leaves_time_to_upload_logs_on_any_outcome(self):
        import yaml
        for name, job in (("test.yml", "test"), ("jit-test.yml", "jit-test")):
            with self.subTest(workflow=name):
                spec = yaml.safe_load((self.root / ".github/workflows" / name).read_text())["jobs"][job]
                run = next(step for step in spec["steps"] if "git-pre-commit" in step.get("run", ""))
                artifact = next(step for step in spec["steps"] if step.get("name") == "Upload test diagnostics")
                self.assertEqual(run["timeout-minutes"], 30)
                self.assertGreater(spec["timeout-minutes"], run["timeout-minutes"])
                self.assertEqual(artifact["if"], "always()")
                self.assertEqual(artifact["with"]["path"].rstrip("/"), run["env"]["MEMCP_TEST_LOGDIR"])

    def test_make_test_leaves_default_store_ownership_to_hook(self):
        makefile = (self.root / "Makefile").read_text(encoding="utf-8")
        test_recipe = makefile.split("\ntest:\n", 1)[1].split("\n\n", 1)[0]
        self.assertNotIn("MEMCP_TEST_DATA_DIR=", test_recipe)
        self.assertIn("./git-pre-commit", test_recipe)


class FixtureDialectContractTest(unittest.TestCase):
    @staticmethod
    def response(text='{"value":1}', status=200):
        return SimpleNamespace(status_code=status, text=text, headers={})

    def test_fixture_steps_select_dialects_independently_of_the_consumer(self):
        for suite, case, step, route, body_route in (
            ("tsql", {}, {}, "tsql", "tsql"),
            (None, {"syntax": "tsql"}, {}, "sql", "tsql"),
            ("tsql", {"syntax": "psql"}, {}, "tsql", "psql"),
            ("tsql", {"syntax": "psql"}, {"syntax": "mysql"}, "sql", "psql"),
            ("tsql", {"syntax": "mysql"}, {"syntax": None}, "tsql", "sql"),
            ("psql", {"syntax": None}, {"syntax": None}, "psql", "psql"),
        ):
            with self.subTest(suite=suite, case=case, step=step):
                runner = SQLTestRunner("http://localhost:19991")
                runner.suite_syntax = suite
                with mock.patch.object(runner, "ensure_database"), \
                        mock.patch("run_sql_tests.requests.post", return_value=self.response()) as post, \
                        redirect_stdout(io.StringIO()):
                    self.assertTrue(runner.run_test_case({
                        "sql": "SELECT 1 AS value", "session_id": "fixture-session",
                        "setup": [{"sql": "SELECT 101 AS fixture_prepare", **step}],
                        "cleanup": [{"sql": "SELECT 102 AS fixture_cleanup", **step}],
                        "expect": {"data": [{"value": 1}]}, **case,
                    }, "memcp-tests"))
                phases = set()
                for call in post.call_args_list:
                    payload = call.kwargs["data"]
                    phase = ("prepare" if b"fixture_prepare" in payload else
                             "cleanup" if b"fixture_cleanup" in payload else "body")
                    phases.add(phase)
                    wanted = body_route if phase == "body" else route
                    self.assertEqual(call.args[0], f"http://localhost:19991/{wanted}/memcp-tests")
                    self.assertEqual(call.kwargs["headers"]["X-Session-Id"], "fixture-session")
                self.assertEqual(phases, {"prepare", "body", "cleanup"})

    def test_suite_fixture_steps_can_override_the_suite_dialect(self):
        for suite, step, route in (
            ("tsql", {}, "tsql"),
            ("tsql", {"syntax": "mysql"}, "sql"),
            (None, {"syntax": "tsql"}, "tsql"),
            ("psql", {"syntax": None}, "psql"),
        ):
            with self.subTest(suite=suite, step=step):
                runner = SQLTestRunner("http://localhost:19991")
                runner.suite_syntax = suite
                operation = {"sql": "SELECT 1 AS value", **step}
                with mock.patch.object(runner, "ensure_database"), \
                        mock.patch("run_sql_tests.requests.post", return_value=self.response()) as post, \
                        redirect_stdout(io.StringIO()):
                    self.assertTrue(runner.run_setup([operation], "memcp-tests"))
                    self.assertTrue(runner.run_cleanup([operation], "memcp-tests"))
                self.assertEqual([call.args[0] for call in post.call_args_list],
                                 [f"http://localhost:19991/{route}/memcp-tests"] * 2)

    def test_scm_operation_keeps_its_route_with_sql_fixture_steps(self):
        runner = SQLTestRunner("http://localhost:19991")
        def respond(url, **kwargs):
            return self.response("true" if url.endswith("/scm") else '{"value":1}')
        with mock.patch.object(runner, "ensure_database"), \
                mock.patch("run_sql_tests.requests.post", side_effect=respond) as post, \
                redirect_stdout(io.StringIO()):
            self.assertTrue(runner.run_test_case({
                "scm": "true", "syntax": "tsql", "expect": {"result": True},
                "setup": [{"sql": "SELECT 1 AS value", "syntax": "tsql"}],
                "cleanup": [{"sql": "SELECT 1 AS value", "syntax": "tsql"}],
            }, "memcp-tests"))
        self.assertEqual([call.args[0] for call in post.call_args_list], [
            "http://localhost:19991/tsql/memcp-tests", "http://localhost:19991/scm",
            "http://localhost:19991/tsql/memcp-tests",
        ])


class UnicodeSCMTransportContractTest(unittest.TestCase):
    def test_scm_case_uses_selected_fixture_database(self):
        runner = SQLTestRunner("http://localhost:19991")
        response = SimpleNamespace(status_code=200, text="true", json=lambda: True)
        with mock.patch("run_sql_tests.requests.post", return_value=response) as post, \
                redirect_stdout(io.StringIO()):
            self.assertTrue(runner.run_test_case({
                "scm": '(equal? "{database}" "memcp-tests")',
                "expect": {"result": True},
            }, "memcp-tests"))
        self.assertEqual(post.call_args.kwargs["data"],
                         b'(equal? "memcp-tests" "memcp-tests")')

    def test_all_scm_request_paths_send_complete_utf8_bodies(self):
        code = '(equal? "Grüße 🐘" "Grüße 🐘")'
        wanted = code.encode("utf-8")
        received = []

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                body = self.rfile.read(int(self.headers["Content-Length"]))
                received.append(body)
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"true" if body in (wanted, b"true") else b"false")

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        worker = threading.Thread(target=server.serve_forever)
        worker.start()
        runner = SQLTestRunner(f"http://127.0.0.1:{server.server_port}")
        actions = [
            ("case", lambda: runner.run_test_case({"scm": code, "expect": {"result": True}}, "memcp-tests")),
            ("setup", lambda: runner.run_setup([{"scm": code}], "memcp-tests")),
            ("case setup", lambda: runner.run_test_case({"scm": "true", "setup": [{"scm": code}], "expect": {"result": True}}, "memcp-tests")),
            ("steps", lambda: runner.run_test_case({"steps": [{"scm": code, "expect": {"result": True}}]}, "memcp-tests")),
            ("cleanup", lambda: runner.run_cleanup([{"scm": code}], "memcp-tests")),
            ("diagnostics", lambda: runner._run_on_fail({"on_fail": {"scm": code}}, "memcp-tests")),
            ("timing", lambda: runner.run_test_case({"scm": code, "expect": {"result": True}, "threshold_ms": 10000, "timing_samples": 1, "warmup": 0}, "memcp-tests")),
        ]
        try:
            for name, action in actions:
                with self.subTest(path=name), redirect_stdout(io.StringIO()), \
                        mock.patch("run_sql_tests.PERF_TEST_ENABLED", name == "timing"), \
                        mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                        mock.patch("run_sql_tests.find_memcp_pid", return_value=None):
                    start = len(received)
                    self.assertTrue(action())
                    self.assertIn(wanted, received[start:])
                    self.assertTrue(all(body in (wanted, b"true") for body in received[start:]))
        finally:
            server.shutdown()
            server.server_close()
            worker.join()


class PerformanceScaleContractTest(unittest.TestCase):
    def test_cpu_diagnostics_target_the_measured_http_instance(self):
        base_url = "http://localhost:19991"
        runner = SQLTestRunner(base_url)
        response = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None) as discover, \
                mock.patch("run_sql_tests.requests.post", return_value=response):
            self.assertTrue(runner.run_test_case({
                "name": "owned CPU measurement", "scm": "true", "threshold_ms": 1000,
                "timing_samples": 1, "warmup": 0, "expect": {"result": True},
            }, "memcp-tests"))
        discover.assert_called_once_with(base_url)

    def test_performance_discovery_honors_independent_ci_opt_in(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "enabled.yaml").write_text(
                "metadata: {ci: false, perf_ci: true}\n"
                "test_cases: [{name: measured, sql: SELECT 1, threshold_ms: 10}]\n"
            )
            (root / "manual.yaml").write_text(
                "metadata: {ci: false}\n"
                "test_cases: [{name: manual, sql: SELECT 1, threshold_ms: 10}]\n"
            )
            self.assertEqual(discover_performance_ci_suites(root), [str(root / "enabled.yaml")])

    def test_scm_performance_cannot_bypass_timing_gate(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        response = SimpleNamespace(status_code=200, text="true", headers={})
        clock = itertools.count(0, 1_000_000)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post:
            result = runner.run_test_case({
                "name": "SCM must be measured", "scm": "true", "threshold_ms": 0.01,
                "repetitions": 2, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(post.call_count, 2)

    def test_scm_scalar_data_expectations_are_validated(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        for expected, actual, wanted in [
            ("ok", "ok", True), ("ok", "wrong", False),
            (True, True, True), (True, 1, False),
            (20, 20, True), (20, 19, False),
            (None, None, True), ([1, 2], [1, 2], True),
            ({"n": 1}, "not a row", False),
        ]:
            with self.subTest(expected=expected, actual=actual):
                response = SimpleNamespace(status_code=200, text="value", headers={})
                self.assertEqual(runner.validate_expectation(
                    {"scm": "value", "expect": {"data": [expected]}},
                    response, [actual]), wanted)

    def test_scm_request_uses_case_identity_and_session(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        response = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch("run_sql_tests.requests.post", return_value=response) as post:
            self.assertTrue(runner.run_test_case({
                "name": "SCM session", "scm": "true", "username": "probe", "password": "pw",
                "session_id": "caller", "expect": {"result": True},
            }, "memcp-tests"))
        post.assert_called_once()
        headers = post.call_args.kwargs["headers"]
        self.assertEqual(headers["Authorization"], "Basic cHJvYmU6cHc=")
        self.assertEqual(headers["X-Session-Id"], "caller")
        self.assertNotIn("X-Session-Id", runner.auth_header)

    def test_scm_error_must_match_required_and_forbidden_text(self) -> None:
        for text, wanted in (("bad column", True), ("timeout", False), ("bad column timeout", False)):
            with self.subTest(text=text):
                runner = SQLTestRunner("http://localhost:1")
                response = SimpleNamespace(status_code=500, text=text, headers={})
                with mock.patch("run_sql_tests.requests.post", return_value=response):
                    self.assertEqual(runner.run_test_case({
                        "name": "SCM failure", "scm": '(error "bad column")',
                        "expect": {"error": True, "contains": "bad column", "not_contains": "timeout"},
                    }, "memcp-tests"), wanted)

    def test_scm_correctness_cannot_bypass_expectations(self) -> None:
        for expectation in ({"result": True}, {"data": [True]}):
            for actual, wanted in (("true", True), ("false", False), ("1", False)):
                with self.subTest(expectation=expectation, actual=actual):
                    runner = SQLTestRunner("http://localhost:1")
                    response = SimpleNamespace(status_code=200, text=actual, headers={})
                    with mock.patch("run_sql_tests.requests.post", return_value=response):
                        self.assertEqual(runner.run_test_case({
                            "name": "SCM predicate", "scm": "predicate", "expect": expectation,
                        }, "memcp-tests"), wanted)

    def test_query_fields_cannot_silently_skip_an_operation(self) -> None:
        for fields in (("sql", "scm"), ("scm", "sparql"), ("sql", "sparql")):
            with self.subTest(fields=fields):
                runner = SQLTestRunner("http://localhost:1")
                case = {"name": "ambiguous operation", **{key: "unused" for key in fields}}
                with mock.patch("run_sql_tests.requests.post") as post:
                    self.assertFalse(runner.run_test_case(case, "memcp-tests"))
                    post.assert_not_called()

    def test_unavailable_probe_records_noncritical_failure_without_http(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        with mock.patch("run_sql_tests.requests.post") as post:
            self.assertFalse(runner.run_test_case({
                "name": "unavailable native probe", "noncritical": True,
                "tds": {"statements": [{"sql": "SELECT 1"}]},
            }, "memcp-tests"))
            post.assert_not_called()
        self.assertEqual(runner.failed_critical, 0)
        self.assertEqual(runner.failed_noncritical, 1)

    def test_native_probe_process_failures_remain_case_failures(self) -> None:
        for protocol in ("mysql", "tds"):
            for error in (FileNotFoundError("native probe executable unavailable"),
                          subprocess.TimeoutExpired("native probe", 120)):
                for noncritical in (False, True):
                    with self.subTest(protocol=protocol, error=type(error).__name__,
                                      noncritical=noncritical):
                        runner = SQLTestRunner("http://localhost:1")
                        with mock.patch("run_sql_tests.requests.post") as post, \
                                mock.patch("run_sql_tests.subprocess.run", side_effect=error) as process:
                            self.assertFalse(runner.run_test_case({
                                "name": "native probe process failure", "noncritical": noncritical,
                                protocol: {"statements": [{"sql": "SELECT 1"}]},
                            }, "memcp-tests"))
                            post.assert_not_called()
                            process.assert_called_once()
                            self.assertEqual(process.call_args.kwargs["timeout"],
                                             30 if protocol == "mysql" else 120)
                            self.assertFalse(Path(process.call_args.args[0][-1]).exists())
                        self.assertEqual(runner.failed_critical, 0 if noncritical else 1)
                        self.assertEqual(runner.failed_noncritical, 1 if noncritical else 0)

    def test_ci_workload_seed_initializes_safe_rows(self) -> None:
        seed = Path(__file__).resolve().parents[1] / "tests/performance/ci-workloads.json"
        with tempfile.TemporaryDirectory() as tmp:
            baseline = Path(tmp) / "baseline.json"
            with mock.patch("run_sql_tests.PERF_BASELINE_SEED", str(seed)), \
                    mock.patch("run_sql_tests.PERF_BASELINE_FILE", str(baseline)):
                initialize_performance_recording()
                config = _load_runner_config()
        self.assertEqual(config["_ci_workload"]["default_rows"], 1000)
        self.assertEqual(
            config["tests/performance/baseline.yaml::Perf: MATRIX MULT"]["rows"],
            30,
        )

    def test_repetitions_default_and_explicit_count(self) -> None:
        self.assertEqual(resolve_timing_samples({}, False), 1)
        self.assertEqual(resolve_timing_samples({}, True), 5)
        self.assertEqual(resolve_timing_samples({"timing_samples": 3}, False), 3)
        self.assertEqual(resolve_timing_samples({"repetitions": 100}, True), 100)

    def test_repetitions_reject_ambiguous_or_empty_counts(self) -> None:
        for invalid in (True, 0, 2.5, "3"):
            with self.subTest(invalid=invalid):
                with self.assertRaisesRegex(ValueError, "positive integer"):
                    resolve_timing_samples({"timing_samples": invalid}, False)

    def test_repetitions_and_timing_samples_are_mutually_exclusive(self) -> None:
        with self.assertRaisesRegex(ValueError, "either repetitions or timing_samples"):
            resolve_timing_samples({"repetitions": 5, "timing_samples": 5}, True)

    def test_adaptive_measurement_requires_five_runs_and_time_budget(self) -> None:
        with mock.patch("run_sql_tests.PERF_MIN_MEASURE_MS", 250):
            self.assertFalse(adaptive_measurement_complete([250_000_000] * 4))
            self.assertFalse(adaptive_measurement_complete([2_499_999] * 100))
            self.assertTrue(adaptive_measurement_complete([50_000_000] * 5))

    def test_adaptive_measurement_ignores_outliers_when_selecting_duration(self) -> None:
        with mock.patch("run_sql_tests.PERF_MIN_MEASURE_MS", 1000):
            samples = [60_000_000] * 5 + [700_000_000]
            self.assertFalse(adaptive_measurement_complete(samples))
            self.assertTrue(adaptive_measurement_complete([60_000_000] * 17))

    def test_performance_sample_uses_median_to_ignore_one_scheduling_outlier(self) -> None:
        self.assertEqual(performance_sample_ns([78, 79, 80, 81, 200]), 80)
        self.assertEqual(performance_sample_ns([20, 10]), 15)
        with self.assertRaisesRegex(ValueError, "at least one sample"):
            performance_sample_ns([])

    def test_warmup_accepts_zero_and_counts(self) -> None:
        self.assertEqual(resolve_warmup_runs({}, True), 2)
        self.assertEqual(resolve_warmup_runs({"warmup": False}, True), 0)
        self.assertEqual(resolve_warmup_runs({"warmup": 7}, True), 7)

    def test_ab_metric_is_per_repetition_and_cold_candidate_gets_bonus(self) -> None:
        self.assertEqual(performance_ab_threshold_ms(100, 20, 2, 2), 120)
        self.assertAlmostEqual(performance_ab_threshold_ms(100, 20, 2, 0), 220)

    def test_ab_jitter_budget_is_amortized_over_repetitions(self) -> None:
        self.assertEqual(performance_ab_threshold_ms(100, 20, 2, 2, 1, 50), 170)
        self.assertEqual(performance_ab_threshold_ms(100, 20, 2, 2, 100, 50), 120.5)

    def test_regression_limit_is_bounded_and_case_overrides_suite(self) -> None:
        self.assertEqual(performance_regression_pct({}, {}), 20)
        self.assertEqual(
            performance_regression_pct({"max_regression_pct": 15}, {"max_regression_pct": 25}),
            15,
        )
        with self.assertRaisesRegex(ValueError, "10 through 30"):
            performance_regression_pct({"max_regression_pct": 31}, {})

    def test_performance_identity_is_stable_across_worktrees(self) -> None:
        self.assertEqual(
            performance_case_key("/tmp/base/tests/performance/a.yaml", "query"),
            "tests/performance/a.yaml::query",
        )

    def test_workload_fingerprint_allows_only_repetition_and_warmup_changes(self) -> None:
        base = {
            "name": "query", "sql": "SELECT 1", "threshold_ms": 30000,
            "repetitions": 5, "warmup": 2,
        }
        timing_change = dict(base, repetitions=100, warmup=0)
        query_change = dict(base, sql="SELECT 2")
        self.assertEqual(
            performance_case_fingerprint(base),
            performance_case_fingerprint(timing_change),
        )
        self.assertNotEqual(
            performance_case_fingerprint(base),
            performance_case_fingerprint(query_change),
        )
        self.assertNotEqual(
            performance_case_fingerprint(base, [{"sql": "INSERT INTO t VALUES (1)"}]),
            performance_case_fingerprint(base, [{"sql": "INSERT INTO t VALUES (2)"}]),
        )

    def test_cold_planner_budget_allows_bounded_measurement_jitter(self) -> None:
        self.assertEqual(PLANNER_TIME_TOLERANCE_FACTOR, 1.2)
        calibration = {"scale": 1.0}
        self.assertEqual(planner_time_limit_with_tolerance_ms(500, calibration), 600)

    def test_architecture_aliases_select_stable_profiles(self) -> None:
        self.assertEqual(performance_architecture("AMD64"), "x86_64")
        self.assertEqual(performance_architecture("arm64"), "aarch64")
        self.assertEqual(performance_architecture("mips64"), "other")

    def test_reference_machine_never_tightens_wall_clock_budget(self) -> None:
        reference_ns = (
            PERFORMANCE_REFERENCE_NS_PER_MIB
            * PERFORMANCE_CALIBRATION_ROUNDS["x86_64"]
        )
        calibration = performance_scale_from_samples(
            "x86_64", [reference_ns // 2, reference_ns // 2, reference_ns]
        )
        self.assertEqual(calibration["scale"], 1.0)
        self.assertEqual(scaled_wall_clock_limit_ms(0.02, calibration), 20.0)

    def test_slower_machine_scales_wall_clock_and_compile_budgets(self) -> None:
        reference_ns = (
            PERFORMANCE_REFERENCE_NS_PER_MIB
            * PERFORMANCE_CALIBRATION_ROUNDS["aarch64"]
        )
        calibration = performance_scale_from_samples(
            "aarch64", [reference_ns * 4] * 5
        )
        self.assertEqual(calibration["scale"], 4.0)
        self.assertEqual(scaled_wall_clock_limit_ms(0.02, calibration), 80.0)
        self.assertEqual(scaled_compile_time_limit_ms(300, calibration), 1200.0)
        self.assertEqual(planner_time_limit_with_tolerance_ms(300, calibration), 1440.0)

    def test_unreasonably_slow_calibration_fails_instead_of_disabling_gates(self) -> None:
        reference_ns = (
            PERFORMANCE_REFERENCE_NS_PER_MIB
            * PERFORMANCE_CALIBRATION_ROUNDS["armv7l"]
        )
        with self.assertRaisesRegex(ValueError, "exceeds supported maximum"):
            performance_scale_from_samples("armv7l", [reference_ns * 17])

    def test_inherited_scale_must_match_protected_measurements(self) -> None:
        profile = performance_architecture()
        reference_ns = (
            PERFORMANCE_REFERENCE_NS_PER_MIB
            * PERFORMANCE_CALIBRATION_ROUNDS[profile]
        )
        environment = {
            PERFORMANCE_ARCH_ENV: profile,
            PERFORMANCE_SCALE_ENV: "8",
            PERFORMANCE_MEASURED_NS_ENV: str(reference_ns),
            PERFORMANCE_REFERENCE_NS_ENV: str(reference_ns),
        }
        with mock.patch.dict("os.environ", environment, clear=False):
            with self.assertRaisesRegex(ValueError, "does not match its measurements"):
                load_performance_scale()

    def test_published_calibration_round_trips_without_recalibration(self) -> None:
        profile = performance_architecture()
        reference_ns = (
            PERFORMANCE_REFERENCE_NS_PER_MIB
            * PERFORMANCE_CALIBRATION_ROUNDS[profile]
        )
        calibration = {
            "architecture": profile,
            "scale": 2.0,
            "measured_ns": reference_ns * 2,
            "reference_ns": reference_ns,
        }
        with mock.patch.dict("os.environ", {}, clear=True):
            publish_performance_scale(calibration)
            self.assertEqual(load_performance_scale(), calibration)


class CompileBudgetSamplingTests(unittest.TestCase):
    def measure(self, phases, *, nodes=None, missing=None, error=None,
                phase_budget=28, planner_budget=0, scale=1):
        self.assertEqual(len(phases), COMPILE_TIMING_SAMPLES)
        runner = SQLTestRunner("http://localhost:1", log_times=True,
                               performance_calibration={"scale": scale})
        compile_calls = []

        def execute(database, query, *args, **kwargs):
            if query.startswith("EXPLAIN COMPILE "):
                index = len(compile_calls)
                compile_calls.append(query)
                metrics = {"recipe_emit_ns": phases[index] * 1_000_000,
                           "planner_total_ns": phases[index] * 1_000_000,
                           "plan_nodes": nodes[index] if nodes else 1}
                if index == missing:
                    del metrics["recipe_emit_ns"]
                return SimpleNamespace(status_code=200,
                                       text="Error: failed compilation" if index == error else json.dumps(metrics),
                                       headers={})
            return SimpleNamespace(status_code=200, text='{"n":1}', headers={})

        output = io.StringIO()
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", False), \
                mock.patch.object(runner, "execute_sql", side_effect=execute), \
                redirect_stdout(output):
            passed = runner.run_test_case({
                "name": "full compile measurements", "sql": "SELECT 1 AS n",
                "max_plan_size": 0, "max_planner_time_ms": planner_budget,
                "max_compile_phase_ms": {"recipe_emit_ns": phase_budget},
                "max_compile_metrics": {"plan_nodes": 10},
                "expect": {"rows": 1, "data": [{"n": 1}]},
            }, "memcp-tests")
        return passed, len(compile_calls), output.getvalue()

    def test_single_pause_is_included_in_the_mean(self):
        passed, calls, output = self.measure([70] + [10] * 10)
        self.assertTrue(passed)
        self.assertEqual(calls, 11)
        self.assertIn('"recipe_emit_ns":70000000', output)

    def test_systematic_slowdown_still_fails(self):
        passed, calls, output = self.measure([30] * 11)
        self.assertFalse(passed)
        self.assertEqual(calls, 11)
        self.assertIn("Compile phase recipe_emit_ns too slow", output)

    def test_structural_outlier_is_never_averaged_away(self):
        passed, _, output = self.measure([10] * 11, nodes=[11] + [1] * 10)
        self.assertFalse(passed)
        self.assertIn("Compile metric plan_nodes too large", output)

    def test_missing_phase_in_any_sample_fails(self):
        passed, _, output = self.measure([10] * 11, missing=3)
        self.assertFalse(passed)
        self.assertIn("did not report phase recipe_emit_ns", output)

    def test_failed_sample_stops_without_retry(self):
        passed, calls, output = self.measure([10] * 11, error=3)
        self.assertFalse(passed)
        self.assertEqual(calls, 4)
        self.assertIn("EXPLAIN COMPILE failed", output)

    def test_machine_scaling_still_applies_once(self):
        self.assertTrue(self.measure([40] * 11, scale=2)[0])
        self.assertFalse(self.measure([60] * 11, scale=2)[0])

    def test_planner_total_uses_the_same_complete_samples(self):
        self.assertTrue(self.measure([800] + [10] * 10,
                                     phase_budget=1000, planner_budget=100)[0])
        passed, _, output = self.measure([130] * 11, phase_budget=1000,
                                         planner_budget=100)
        self.assertFalse(passed)
        self.assertIn("Planner too slow", output)


class FailureAttributionContractTest(unittest.TestCase):
    def run_fixture_failure_diagnostics(self, *, enabled, warmup, succeeds=False):
        runner = SQLTestRunner("http://localhost:1", performance_calibration={"scale": 1.0})
        case = {"name": "owned fixture diagnostic", "sql": "SELECT 1 AS n",
                "threshold_ms": 1000, "warmup": warmup, "repetitions": 1,
                "expect": {"rows": 1, "data": [{"n": 1}]},
                "on_fail": [{"scm": '(list "original compiler context")'}]}
        response = SimpleNamespace(status_code=200, text=json.dumps({"n": 1 if succeeds else 2}), headers={})
        output = io.StringIO()
        with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1", "PERF_FIXTURE_ROLE": "B",
                                         "PERF_FAILURE_DIAGNOSTICS": "1" if enabled else "0"}, clear=True), \
                mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.wait_for_performance_setup_quiescence", return_value=True), \
                mock.patch.object(runner, "execute_sql", return_value=response) as execute, \
                mock.patch.object(runner, "_run_on_fail", return_value="original diagnostic") as diagnostic, \
                redirect_stdout(output):
            passed = runner.run_test_case(case, "memcp-tests")
        return passed, output.getvalue(), execute.call_count, diagnostic.call_count, runner

    def test_fixture_hooks_are_opt_in_and_cannot_change_failed_verdicts(self):
        for warmup in (0, 1):
            for enabled in (False, True):
                with self.subTest(warmup=warmup, enabled=enabled):
                    passed, output, requests, hooks, runner = self.run_fixture_failure_diagnostics(
                        enabled=enabled, warmup=warmup)
                    self.assertFalse(passed)
                    self.assertEqual(requests, 1)
                    self.assertEqual(hooks, int(enabled))
                    self.assertEqual(runner.failed_critical, 1)
                    self.assertEqual(runner.perf_results, {})
                    self.assertEqual("original diagnostic" in output, enabled)

    def test_successful_fixture_never_runs_failure_hooks(self):
        for enabled in (False, True):
            with self.subTest(enabled=enabled):
                passed, _, requests, hooks, runner = self.run_fixture_failure_diagnostics(
                    enabled=enabled, warmup=1, succeeds=True)
                self.assertTrue(passed)
                self.assertEqual(requests, 2)
                self.assertEqual(hooks, 0)
                self.assertEqual(runner.failed_critical, 0)

    def run_multiple_responses(self, values, *, performance=False, warmup=0):
        runner = SQLTestRunner("http://localhost:1", performance_calibration={"scale": 1.0})
        responses = [SimpleNamespace(status_code=200, text=json.dumps({"n": value}), headers={})
                     for value in values]
        case = {"name": "all responses must match", "sql": "SELECT 1 AS n",
                "max_plan_size": 0, "timing_samples": len(values) - warmup,
                "expect": {"rows": 1, "data": [{"n": 1}]}}
        if performance:
            case.update(threshold_ms=1000, warmup=warmup)
        output = io.StringIO()
        with mock.patch.dict(os.environ, {}, clear=True), \
                mock.patch("run_sql_tests.PERF_TEST_ENABLED", performance), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.wait_for_performance_setup_quiescence", return_value=True), \
                mock.patch.object(runner, "execute_sql", side_effect=responses) as execute, \
                redirect_stdout(output):
            passed = runner.run_test_case(case, "memcp-tests")
        return passed, output.getvalue(), execute.call_count, runner

    def test_standard_repetitions_reject_an_earlier_wrong_result(self):
        for values, calls in (([2, 1], 1), ([1, 2, 1], 2)):
            with self.subTest(values=values):
                passed, output, actual_calls, runner = self.run_multiple_responses(values)
                self.assertFalse(passed)
                self.assertEqual(actual_calls, calls)
                self.assertIn("Expectation mismatch", output)
                self.assertEqual(runner.failed_critical, 1)

    def test_standalone_performance_rejects_an_earlier_wrong_result(self):
        passed, output, calls, runner = self.run_multiple_responses([2, 1], performance=True)
        self.assertFalse(passed)
        self.assertEqual(calls, 1)
        self.assertIn("Expectation mismatch", output)
        self.assertEqual(runner.perf_results, {})

    def test_standalone_performance_rejects_wrong_warmup(self):
        passed, output, calls, runner = self.run_multiple_responses([2, 1, 1], performance=True, warmup=1)
        self.assertFalse(passed)
        self.assertEqual(calls, 1)
        self.assertIn("Warmup failed", output)
        self.assertEqual(runner.perf_results, {})

    def test_successful_repetitions_still_execute_every_sample(self):
        for performance in (False, True):
            with self.subTest(performance=performance):
                passed, _, calls, runner = self.run_multiple_responses([1, 1, 1], performance=performance)
                self.assertTrue(passed)
                self.assertEqual(calls, 3)
                self.assertEqual(runner.failed_critical, 0)

    def test_denied_shutdown_is_measured_without_restarting(self):
        runner = SQLTestRunner("http://localhost:1", performance_calibration={"scale": 1.0})
        response = SimpleNamespace(status_code=500, text="Error: access denied", headers={})
        case = {"name": "denied shutdown", "sql": "SHUTDOWN", "expect": {"error": True}}
        output = io.StringIO()
        clock = iter((0, 2_000_000))
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", False), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch.object(runner, "execute_sql", return_value=response) as execute, \
                mock.patch.object(runner, "_restart_handler") as restart, \
                redirect_stdout(output):
            self.assertTrue(runner.run_test_case(case, "memcp-tests"))
        execute.assert_called_once()
        restart.assert_not_called()
        self.assertIn("2.0ms", output.getvalue())
        self.assertEqual(runner.failed_critical, 0)

    def run_timed_case(self, returned_value, *, performance=False, waived=False, duration_ns=6_000_000_000):
        runner = SQLTestRunner("http://localhost:1", performance_calibration={"scale": 1.0})
        response = SimpleNamespace(status_code=200, text=json.dumps({"n": returned_value}), headers={})
        case = {"name": "budget attribution", "sql": "SELECT 1 AS n",
                "max_plan_size": 0, "expect": {"rows": 1, "data": [{"n": 1}]}}
        if performance:
            case.update(threshold_ms=1, repetitions=1, warmup=0)
        if waived:
            runner.perf_regression_waivers = {"?::budget attribution": "accepted latency only"}
        output = io.StringIO()
        clock = itertools.count(0, duration_ns)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", performance), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch.object(runner, "execute_sql", return_value=response), \
                redirect_stdout(output):
            passed = runner.run_test_case(case, "memcp-tests")
        return passed, output.getvalue(), runner

    def test_slow_wrong_result_is_a_correctness_failure(self):
        passed, output, runner = self.run_timed_case(2)
        self.assertFalse(passed)
        self.assertIn("Expectation mismatch", output)
        self.assertIn("Failure class: result correctness", output)
        self.assertNotIn("Too slow", output)
        self.assertEqual(runner.failed_critical, 1)

    def test_slow_correct_result_still_fails_unchanged_hard_limit(self):
        passed, output, runner = self.run_timed_case(1)
        self.assertFalse(passed)
        self.assertIn("6000.0ms > 5000ms", output)
        self.assertIn("Failure class: timing budget; result assertions passed", output)
        self.assertEqual(runner.failed_critical, 1)

    def test_performance_waiver_does_not_hide_slow_wrong_result(self):
        passed, output, runner = self.run_timed_case(2, performance=True, waived=True)
        self.assertFalse(passed)
        self.assertIn("Expectation mismatch", output)
        self.assertEqual(runner.waived_regressions, [])

    def test_passing_standard_query_keeps_latency_and_budget_visible(self):
        passed, output, runner = self.run_timed_case(1, duration_ns=1_000_000_000)
        self.assertTrue(passed)
        self.assertIn("1000.0ms / 5000ms", output)
        self.assertEqual(runner.failed_critical, 0)

    def test_unwaived_performance_budget_still_fails(self):
        passed, output, runner = self.run_timed_case(1, performance=True)
        self.assertFalse(passed)
        self.assertIn("Too slow:", output)
        self.assertIn("result assertions passed", output)
        self.assertEqual(runner.failed_critical, 1)


class TransportFailureDiagnosticsContractTest(unittest.TestCase):
    def runner(self, url="http://localhost:23456"):
        runner = SQLTestRunner(url, password="private-password")
        runner.ensure_database = mock.Mock()
        return runner

    def child(self, returncode=None, port=23456):
        return SimpleNamespace(pid=24680, args=["./memcp", f"--api-port={port}"],
                               poll=mock.Mock(return_value=returncode))

    def sql_failure(self, runner, exception, child):
        output = io.StringIO()
        with mock.patch("run_sql_tests._owned_memcp_process", child), \
                mock.patch("run_sql_tests.requests.post", side_effect=exception) as post, \
                mock.patch("run_sql_tests.wait_for_memcp") as wait, redirect_stdout(output):
            response = runner.execute_sql("memcp-tests", "SELECT 1", retry_on_connection_failure=False)
        self.assertIsNone(response)
        post.assert_called_once()
        wait.assert_not_called()
        return output.getvalue()

    def fixture(self, operation, response, child, role="B"):
        runner = self.runner()
        output = io.StringIO()
        with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1", "PERF_FIXTURE_ROLE": role}), \
                mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                mock.patch("run_sql_tests._owned_memcp_process", child), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.requests.post", side_effect=[response]) as post, \
                redirect_stdout(output):
            result = runner.run_test_case(dict(
                {"name": "transport diagnostic", "threshold_ms": 1000,
                 "timing_samples": 1, "warmup": 0, "expect": {"rows": 1}}, **operation), "memcp-tests")
        post.assert_called_once()
        return result, output.getvalue(), runner

    def test_sql_transport_loss_reports_exception_and_owned_signal_exit(self):
        child = self.child(-9)
        output = self.sql_failure(self.runner(), requests.ConnectionError("connection reset"), child)
        self.assertIn("SQL transport failure: ConnectionError", output)
        self.assertIn("connection reset", output)
        self.assertIn("response=absent timeout=false", output)
        self.assertIn("pid=24680 state=exited returncode=-9", output)
        self.assertNotIn("OOM", output)
        child.poll.assert_called_once()

    def test_transport_loss_reports_a_clean_owned_child_exit(self):
        child = self.child(0)
        output = self.sql_failure(self.runner(), requests.ConnectionError("peer closed"), child)
        self.assertIn("state=exited returncode=0", output)
        child.poll.assert_called_once()

    def test_connect_only_timeout_does_not_search_for_a_server_process(self):
        with mock.patch("run_sql_tests.find_memcp_pid") as find:
            output = self.sql_failure(self.runner(), requests.ReadTimeout("read stalled"), None)
        self.assertIn("response=absent timeout=true", output)
        self.assertIn("server_child=not-owned", output)
        find.assert_not_called()

    def test_direct_successful_sql_request_has_no_diagnostic_output(self):
        runner = self.runner()
        child = self.child()
        response = SimpleNamespace(status_code=200, text='[{"value":1}]', headers={})
        output = io.StringIO()
        with mock.patch("run_sql_tests._owned_memcp_process", child), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post, \
                redirect_stdout(output):
            self.assertIs(runner.execute_sql("memcp-tests", "SELECT 1"), response)
        post.assert_called_once()
        child.poll.assert_not_called()
        self.assertEqual(output.getvalue(), "")

    def test_actual_owned_child_exit_code_is_observed_without_another_process(self):
        with subprocess.Popen([sys.executable, "-c", "raise SystemExit(7)", "--api-port=23456"]) as child:
            self.assertEqual(child.wait(timeout=3), 7)
            output = self.sql_failure(self.runner(), requests.ConnectionError("peer closed"), child)
            self.assertIn(f"pid={child.pid} state=exited returncode=7", output)

    def test_sparql_request_uses_the_same_failure_only_diagnostics(self):
        child = self.child()
        runner = self.runner()
        output = io.StringIO()
        with mock.patch("run_sql_tests._owned_memcp_process", child), \
                mock.patch("run_sql_tests.requests.post", side_effect=requests.ConnectionError("peer closed")) as post, \
                redirect_stdout(output):
            self.assertIsNone(runner.execute_sparql("memcp-tests", "SELECT ?s WHERE {?s ?p ?o}"))
        post.assert_called_once()
        child.poll.assert_called_once()
        self.assertIn("SPARQL transport failure: ConnectionError", output.getvalue())

    def test_scm_fixture_transport_failure_stays_critical_without_recovery(self):
        child = self.child(7)
        result, output, runner = self.fixture({"scm": "true"}, requests.ConnectionError("peer closed"), child, "A")
        self.assertFalse(result)
        self.assertEqual(runner.failed_critical, 1)
        self.assertEqual(runner.perf_results, {})
        self.assertIn("SCM transport failure: ConnectionError", output)
        self.assertIn("peer closed", output)
        self.assertIn("state=exited returncode=7", output)
        self.assertIn("Invalid measured sample: 1", output)
        self.assertNotIn("PERF_BASELINE_UNAVAILABLE", output)
        child.poll.assert_called_once()

    def test_baseline_timeout_retains_existing_recovery_classification(self):
        child = self.child()
        result, output, runner = self.fixture({"scm": "true"}, requests.ReadTimeout("read stalled"), child, "A")
        self.assertTrue(result)
        failure = next(iter(runner.perf_results.values()))["baseline_failure"]
        self.assertEqual(failure["kind"], "timeout")
        self.assertIn("SCM transport failure: ReadTimeout", output)
        self.assertIn("response=absent timeout=true", output)
        self.assertIn("pid=24680 state=running returncode=None", output)
        child.poll.assert_called_once()

    def test_actual_sql_error_keeps_http_evidence_without_transport_polling(self):
        child = self.child()
        response = SimpleNamespace(status_code=500, text="Error: invalid expression", headers={})
        result, output, runner = self.fixture({"sql": "SELECT invalid"}, response, child)
        self.assertFalse(result)
        self.assertIn("HTTP 500: Error: invalid expression", output)
        self.assertNotIn("transport failure", output)
        self.assertEqual(runner.failed_critical, 1)
        child.poll.assert_not_called()

    def test_successful_requests_do_not_poll_or_print_transport_diagnostics(self):
        for operation in ({"sql": "SELECT 1"}, {"scm": "true"}):
            with self.subTest(operation=operation):
                child = self.child()
                response = SimpleNamespace(status_code=200, text="true", headers={})
                result, output, _ = self.fixture(operation, response, child)
                self.assertTrue(result)
                self.assertNotIn("transport failure", output)
                child.poll.assert_not_called()

    def test_missing_or_unrelated_owner_never_supplies_a_child_status(self):
        for url, child in (("http://localhost:23456", None),
                           ("http://localhost:23456", self.child(-9, 23457)),
                           ("http://remote.invalid:23456", self.child(-9))):
            with self.subTest(url=url, child=child):
                output = self.sql_failure(self.runner(url), requests.ConnectionError("lost"), child)
                self.assertIn("server_child=not-owned", output)
                self.assertNotIn("pid=24680", output)
                if child:
                    child.poll.assert_not_called()

    def test_child_status_failure_cannot_replace_original_transport_failure(self):
        child = self.child()
        child.poll.side_effect = ChildProcessError("status unavailable")
        output = self.sql_failure(self.runner(), requests.ConnectionError("original loss"), child)
        self.assertIn("original loss", output)
        self.assertIn("child_status=unavailable (ChildProcessError)", output)

    def test_error_detail_redacts_credentials_and_query_values(self):
        runner = self.runner()
        request = requests.Request("POST", "http://user:private-password@localhost:23456/sql/memcp-tests?v1=query-secret",
                                   headers={"Authorization": "Bearer token-secret", "Cookie": "cookie-secret"}).prepare()
        request.headers["Authorization"] = "Bearer token-secret"
        detail = ("connection reset at http://user:private-password@localhost:23456/sql/memcp-tests?v1=query-secret "
                  "with url: /sql/memcp-tests?v1=relative-secret; "
                  "Bearer token-secret cookie-secret")
        output = self.sql_failure(runner, requests.ConnectionError(detail, request=request), None)
        self.assertIn("connection reset", output)
        for secret in ("private-password", "query-secret", "relative-secret", "token-secret", "cookie-secret"):
            self.assertNotIn(secret, output)

    def test_request_construction_failure_also_redacts_known_headers(self):
        runner = self.runner()
        runner.auth_header = {"Authorization": "Bearer token-secret", "Cookie": "cookie-secret"}
        output = self.sql_failure(runner, requests.exceptions.InvalidHeader("invalid Bearer token-secret cookie-secret"), None)
        self.assertIn("InvalidHeader", output)
        self.assertNotIn("token-secret", output)
        self.assertNotIn("cookie-secret", output)

    def test_invalid_header_name_cannot_mask_the_request_exception(self):
        runner = self.runner()
        runner.auth_header = {7: "invalid header"}
        output = self.sql_failure(runner, requests.exceptions.InvalidHeader("Header name must be a string"), None)
        self.assertIn("InvalidHeader", output)
        self.assertIn("Header name must be a string", output)

    def test_diagnostic_detail_is_bounded_and_cannot_insert_log_lines(self):
        output = self.sql_failure(self.runner(), requests.ConnectionError("first\nforged line\x1b[31m" + "x" * 10000), None)
        self.assertIn("first\\nforged line", output)
        self.assertNotIn("\x1b", output)
        self.assertLess(len(output), 3000)

    def test_concurrent_failures_keep_thread_local_timeout_classification(self):
        runner = self.runner()
        barrier = threading.Barrier(2)
        output = []

        def fail(_url, **kwargs):
            barrier.wait(timeout=3)
            if kwargs["data"] == b"SELECT 1":
                raise requests.ReadTimeout("first request")
            raise requests.ConnectionError("second request")

        def execute(query):
            response = runner.execute_sql("memcp-tests", query, retry_on_connection_failure=False)
            return response, runner._test_context.request_timed_out

        with mock.patch("run_sql_tests._owned_memcp_process", None), \
                mock.patch("run_sql_tests.requests.post", side_effect=fail), \
                mock.patch("builtins.print", side_effect=lambda *args, **kwargs: output.append(" ".join(map(str, args)))), \
                concurrent.futures.ThreadPoolExecutor(max_workers=2) as executor:
            first = executor.submit(execute, "SELECT 1")
            second = executor.submit(execute, "SELECT 2")
            self.assertEqual(first.result(timeout=3), (None, True))
            self.assertEqual(second.result(timeout=3), (None, False))
        self.assertTrue(any("ReadTimeout" in line and "timeout=true" in line for line in output))
        self.assertTrue(any("ConnectionError" in line and "timeout=false" in line for line in output))


class SQLResultPresenceContractTest(unittest.TestCase):
    def test_sql_null_requires_the_requested_column(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        response = SimpleNamespace(status_code=200, text="response", headers={})
        case = {"expect": {"rows": 1, "data": [{"value": None}]}}
        for result, wanted in (({}, False), ({"other": None}, False),
                               ({"value": None}, True), ({"value": 0}, False)):
            with self.subTest(result=result):
                self.assertEqual(runner.validate_expectation(case, response, [result]), wanted)


class ResponseExpectationContractTest(unittest.TestCase):
    def matches(self, expect, results) -> bool:
        response = SimpleNamespace(status_code=200,
            text="\n".join(json.dumps(row) for row in results), headers={})
        return SQLTestRunner("http://unused").validate_expectation(
            {"expect": expect}, response, results)

    def test_explicit_unordered_data_requires_the_complete_multiset(self) -> None:
        wanted = [{"bucket": 0, "total": 807}, {"bucket": 1, "total": 20}]
        expect = {"rows": 2, "data": wanted, "unordered": True}
        self.assertTrue(self.matches(expect, list(reversed(wanted))))
        self.assertFalse(self.matches({"rows": 2, "data": wanted}, list(reversed(wanted))))
        for actual in (
            wanted[:1], wanted + wanted[:1], [wanted[0], wanted[0]],
            [{"bucket": 0, "total": 20}, {"bucket": 1, "total": 807}],
            [{"bucket": 0}, wanted[1]],
        ):
            with self.subTest(actual=actual):
                self.assertFalse(self.matches(expect, actual))
        duplicate = {"data": [wanted[0], wanted[0]], "unordered": True}
        self.assertTrue(self.matches(duplicate, [wanted[0], wanted[0]]))
        self.assertFalse(self.matches(duplicate, [wanted[0]]))
        for invalid in ({"unordered": True}, {"data": wanted, "unordered": "true"}):
            self.assertFalse(self.matches(invalid, wanted))
        self.assertFalse(self.matches({"data": [], "unordered": True}, wanted))
        self.assertTrue(self.matches({"data": [], "unordered": True}, []))

    def test_affected_rows_compares_the_declared_count(self) -> None:
        for count in (0, 1, 7):
            with self.subTest(count=count):
                self.assertTrue(self.matches({"affected_rows": count}, [{"affected_rows": count}]))
                self.assertFalse(self.matches({"affected_rows": count + 1}, [{"affected_rows": count}]))

    def test_explicit_dml_completion_rejects_missing_or_mixed_results(self) -> None:
        runner = SQLTestRunner("http://unused")
        case = {"expect": {"affected_rows": 0, "rows": 1,
                           "data": [{"affected_rows": 0}]}}
        for text, wanted in (
                ("", True), (" \n", True), ('{"affected_rows":0}', True),
                ("not JSON", False), ("[]", False), ("null", False),
                ('{"other":0}', False), ('{"affected_rows":1}', False),
                ('{"affected_rows":false}', False), ('{"affected_rows":0.0}', False),
                ('{"affected_rows":0,"other":1}', False),
                ('{"affected_rows":1,"affected_rows":0}', False),
                ('{"affected_rows":0}\n{"affected_rows":0}', False),
                ('{"affected_rows":0}\ninvalid', False),
                ('[{"affected_rows":0}]', False)):
            with self.subTest(text=text):
                response = SimpleNamespace(status_code=200, text=text, headers={})
                self.assertEqual(runner.validate_expectation(
                    case, response, runner.parse_jsonl_response(response)), wanted)
        response = SimpleNamespace(status_code=200, text='{"affected_rows":0}', headers={})
        for expect in ({"affected_rows": 0, "rows": 0},
                       {"affected_rows": 0, "data": [{"affected_rows": 1}]},
                       {"affected_rows": 1}, {"affected_rows": False}):
            self.assertFalse(runner.validate_expectation(
                {"expect": expect}, response, [{"affected_rows": 0}]))
        self.assertFalse(runner.validate_expectation(
            {"expect": {"affected_rows": 1}},
            SimpleNamespace(status_code=200, text="", headers={}), []))

    def test_expected_null_requires_the_named_field(self) -> None:
        self.assertTrue(self.matches({"data": [{"nullable": None}]}, [{"nullable": None}]))
        self.assertFalse(self.matches({"data": [{"nullable": None}]}, [{}]))
        self.assertFalse(self.matches({"data": [{"nullable": None}]}, [{"nullable": 0}]))


class ErrorResponseContractTest(unittest.TestCase):
    def test_missing_response_is_not_a_sql_error(self) -> None:
        self.assertFalse(is_error_response(None))

    def test_success_response_is_not_a_sql_error(self) -> None:
        response = SimpleNamespace(status_code=200, text='{"value": 1}')
        self.assertFalse(is_error_response(response))

    def test_http_error_is_a_sql_error(self) -> None:
        response = SimpleNamespace(status_code=500, text="SQL Error: invalid query")
        self.assertTrue(is_error_response(response))

    def test_error_payload_is_a_sql_error(self) -> None:
        response = SimpleNamespace(status_code=200, text="Error: invalid query")
        self.assertTrue(is_error_response(response))

    def test_successful_json_values_and_column_names_are_not_protocol_errors(self) -> None:
        for value in ("Error: an ordinary value", {"Error": "reported by client"},
                      {"message": "SQL Error: saved text"},
                      {"message": "first line\nSCM Error: saved text"}):
            with self.subTest(value=value):
                response = SimpleNamespace(status_code=200, text=json.dumps(value), headers={})
                self.assertFalse(is_error_response(response))
                runner = SQLTestRunner("http://localhost:1")
                self.assertTrue(runner.validate_expectation(
                    {"expect": {"rows": 1, "data": [value]}}, response, [value]))
                self.assertFalse(runner.validate_expectation(
                    {"expect": {"error": True}}, response, [value]))

    def test_a_protocol_error_after_streamed_rows_cannot_satisfy_a_result(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        for marker in ("Error: failed", "SQL Error: failed", "SCM Error: failed",
                       "500 Internal Server Error: failed"):
            with self.subTest(marker=marker):
                response = SimpleNamespace(
                    status_code=200, text='{"value": 1}\n' + marker, headers={})
                self.assertTrue(is_error_response(response))
                self.assertFalse(runner.validate_expectation(
                    {"expect": {"rows": 1, "data": [{"value": 1}]}}, response, [{"value": 1}]))
                self.assertTrue(runner.validate_expectation(
                    {"expect": {"error": True, "contains": "failed"}}, response, [{"value": 1}]))

    def test_successful_error_text_cannot_satisfy_an_expected_sql_failure(self) -> None:
        result = {"message": "Error: previously recorded"}
        response = SimpleNamespace(status_code=200, text=json.dumps(result), headers={})
        runner = SQLTestRunner("http://localhost:1")
        self.assertFalse(runner.validate_expectation(
            {"expect": {"error": True}}, response, [result]))

    def test_indented_protocol_errors_retain_their_existing_error_contract(self) -> None:
        for body in ("\n  SQL Error: failed", "\tSCM Error: failed", "Error in query evaluation", "Error\r\n"):
            with self.subTest(body=body):
                self.assertTrue(is_error_response(SimpleNamespace(status_code=200, text=body)))

    def test_setup_paths_classify_the_protocol_instead_of_error_looking_data(self) -> None:
        for kind in ("sql", "scm"):
            for inline in (False, True):
                for expected_error in (False, True):
                    for actual_error in (False, True):
                        with self.subTest(kind=kind, inline=inline, expected=expected_error, actual=actual_error):
                            runner = SQLTestRunner("http://localhost:1")
                            payload = "SQL Error: failed" if actual_error else json.dumps({"Error": "saved text"})
                            response = SimpleNamespace(status_code=200, text=payload, headers={})
                            success = SimpleNamespace(status_code=200, text='{"n":1}', headers={})
                            step = {kind: "setup", "expect": {"error": expected_error}}
                            def execute(_database, query, *args, **kwargs):
                                return response if query == "setup" else success
                            with mock.patch.object(runner, "execute_sql", side_effect=execute), \
                                    mock.patch("run_sql_tests.requests.post", return_value=response), \
                                    redirect_stdout(io.StringIO()):
                                if inline:
                                    result = runner.run_test_case({
                                        "sql": "SELECT 1 AS n", "setup": [step],
                                        "max_plan_size": 0, "max_planner_time_ms": 0,
                                        "expect": {"rows": 1, "data": [{"n": 1}]},
                                    }, "memcp-tests")
                                else:
                                    result = runner.run_setup([step], "memcp-tests")
                            self.assertEqual(result, expected_error == actual_error)

    def test_compile_metrics_can_have_an_error_looking_label_without_suppressing_failures(self) -> None:
        for actual_error in (False, True):
            with self.subTest(actual_error=actual_error):
                runner = SQLTestRunner("http://localhost:1")
                metrics = SimpleNamespace(status_code=200, headers={}, text=(
                    "SQL Error: failed" if actual_error else json.dumps({
                        "Error": "saved label", "planner_total_ns": 1000000,
                    })))
                success = SimpleNamespace(status_code=200, text='{"n":1}', headers={})
                def execute(_database, query, *args, **kwargs):
                    return metrics if query.startswith("EXPLAIN COMPILE ") else success
                with mock.patch.object(runner, "execute_sql", side_effect=execute), \
                        redirect_stdout(io.StringIO()):
                    result = runner.run_test_case({
                        "sql": "SELECT 1 AS n", "max_plan_size": 0,
                        "max_planner_time_ms": 1000,
                        "expect": {"rows": 1, "data": [{"n": 1}]},
                    }, "memcp-tests")
                self.assertEqual(result, not actual_error)

    def test_error_looking_plan_data_cannot_bypass_the_plan_size_budget(self) -> None:
        for limit in (10, 1000):
            with self.subTest(limit=limit):
                runner = SQLTestRunner("http://localhost:1")
                plan = SimpleNamespace(status_code=200, text=json.dumps({
                    "Error": "saved label", "plan": "x" * 100,
                }), headers={})
                success = SimpleNamespace(status_code=200, text='{"n":1}', headers={})
                def execute(_database, query, *args, **kwargs):
                    return plan if query.startswith("EXPLAIN ") else success
                with mock.patch.object(runner, "execute_sql", side_effect=execute), \
                        redirect_stdout(io.StringIO()):
                    result = runner.run_test_case({
                        "sql": "SELECT 1 AS n", "max_plan_size": limit,
                        "max_planner_time_ms": 0,
                        "expect": {"rows": 1, "data": [{"n": 1}]},
                    }, "memcp-tests")
                self.assertEqual(result, limit >= len(plan.text))


class InterruptedRequestContractTest(unittest.TestCase):
    def test_only_read_only_sql_is_safe_to_replay(self) -> None:
        for query in (
            "SELECT * FROM items",
            " -- inspect\nSHOW TABLES",
            "/* plan only */ EXPLAIN SELECT * FROM items",
            "DESCRIBE items",
        ):
            with self.subTest(query=query):
                self.assertTrue(sql_request_is_retry_safe(query))
        for query in (
            "INSERT INTO items VALUES (1)",
            "UPDATE items SET value = value + 1",
            "DELETE FROM items",
            "WITH source AS (SELECT 1) INSERT INTO items SELECT * FROM source",
            "SET @counter = 1",
        ):
            with self.subTest(query=query):
                self.assertFalse(sql_request_is_retry_safe(query))

    def test_mutation_is_not_retried_by_default_after_unknown_outcome(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.ensure_database = lambda _database: None
        with mock.patch("run_sql_tests.requests.post", side_effect=TimeoutError) as post, \
                mock.patch("run_sql_tests.wait_for_memcp") as wait_for_memcp:
            response = runner.execute_sql(
                "memcp-tests", "INSERT INTO items VALUES (1)",
            )
        self.assertIsNone(response)
        post.assert_called_once()
        wait_for_memcp.assert_not_called()

    def test_read_only_request_may_retry_after_connection_loss(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.ensure_database = lambda _database: None
        recovered = SimpleNamespace(status_code=200, text='{"value": 1}')
        with mock.patch(
            "run_sql_tests.requests.post", side_effect=[ConnectionError, recovered]
        ) as post, mock.patch("run_sql_tests.wait_for_memcp") as wait_for_memcp:
            response = runner.execute_sql("memcp-tests", "SELECT 1")
        self.assertIs(response, recovered)
        self.assertEqual(post.call_count, 2)
        wait_for_memcp.assert_called_once()

    def test_case_dispatch_does_not_replay_mutations_after_unknown_outcomes(self) -> None:
        # The server may have committed before the response was lost. Exercise
        # the case dispatcher too: testing execute_sql alone misses overrides.
        for query in (
            "INSERT INTO items VALUES (1)",
            "UPDATE items SET value = value + 1",
            "DELETE FROM items",
            "WITH source AS (SELECT 1) INSERT INTO items SELECT * FROM source",
            "EXEC advance_counter",
        ):
            for failure in (requests.ConnectionError, requests.Timeout):
                with self.subTest(query=query, failure=failure.__name__):
                    runner = SQLTestRunner("http://localhost:1")
                    runner.ensure_database = lambda _database: None
                    recovered = SimpleNamespace(status_code=200, text='{"affected_rows": 1}')
                    with mock.patch(
                        "run_sql_tests.requests.post", side_effect=[failure("response lost"), recovered]
                    ) as post, mock.patch("run_sql_tests.wait_for_memcp") as ready:
                        passed = runner.run_test_case({
                            "name": "mutation outcome is unknown",
                            "sql": query,
                            "max_plan_size": 0,
                            "expect": {"affected_rows": 1},
                        }, "memcp-tests")
                    self.assertFalse(passed)
                    post.assert_called_once()
                    ready.assert_not_called()

    def test_case_dispatch_keeps_read_only_recovery(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.ensure_database = lambda _database: None
        recovered = SimpleNamespace(status_code=200, text='{"value": 1}')
        with mock.patch(
            "run_sql_tests.requests.post", side_effect=[requests.ConnectionError("response lost"), recovered]
        ) as post, mock.patch("run_sql_tests.wait_for_memcp") as ready:
            passed = runner.run_test_case({
                "name": "read-only recovery",
                "sql": "SELECT 1 AS value",
                "max_plan_size": 0,
                "expect": {"rows": 1, "data": [{"value": 1}]},
            }, "memcp-tests")
        self.assertTrue(passed)
        self.assertEqual(post.call_count, 2)
        ready.assert_called_once()

    def test_interrupted_mutation_is_not_retried_after_connection_loss(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.ensure_database = lambda _database: None
        with mock.patch("run_sql_tests.requests.post", side_effect=ConnectionError), \
                mock.patch("run_sql_tests.wait_for_memcp") as wait_for_memcp:
            response = runner.execute_sql(
                "memcp-tests", "UPDATE items SET value = value + 1",
                retry_on_connection_failure=False,
            )
        self.assertIsNone(response)
        wait_for_memcp.assert_not_called()

    def test_completed_interrupted_request_is_exempt_from_normal_time_budget(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        response = SimpleNamespace(status_code=200, text='{"affected_rows": 999}')
        runner.ensure_database = lambda _database: None
        runner.execute_sql = mock.Mock(return_value=response)
        with mock.patch("run_sql_tests.time.monotonic_ns", side_effect=[0, 10_000_000_000]):
            passed = runner.run_test_case({
                "name": "mutation racing a crash",
                "sql": "UPDATE items SET value = value + 1",
                "expect": {"interrupted_ok": True},
            }, "memcp-tests")
        self.assertTrue(passed)
        self.assertFalse(runner.execute_sql.call_args.kwargs["retry_on_connection_failure"])

    def test_shutdown_does_not_wait_for_the_process_it_intentionally_stops(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.ensure_database = lambda _database: None
        runner.execute_sql = mock.Mock(return_value=None)
        restart = mock.Mock(return_value=True)
        runner.set_restart_handler(restart)

        self.assertTrue(runner.run_test_case({
            "name": "managed restart",
            "sql": "SHUTDOWN",
        }, "memcp-tests"))
        self.assertFalse(runner.execute_sql.call_args.kwargs["retry_on_connection_failure"])
        restart.assert_called_once_with()

    def test_connect_only_shutdown_waits_for_the_shared_supervisor(self) -> None:
        runner = SQLTestRunner("http://localhost:23456")
        runner.ensure_database = lambda _database: None
        runner.execute_sql = mock.Mock(return_value=None)

        with mock.patch("run_sql_tests.shared_supervisor_generation", return_value="7"), \
                mock.patch("run_sql_tests.wait_for_shared_supervisor_generation", return_value=True) as generation_wait, \
                mock.patch("run_sql_tests.wait_for_sql_ready", return_value=True) as wait:
            self.assertTrue(runner.run_test_case({
                "name": "shared restart",
                "sql": "SHUTDOWN",
            }, "memcp-tests"))

        generation_wait.assert_called_once_with("7", 10)
        wait.assert_called_once_with(
            "http://localhost:23456",
            "root",
            "admin",
            "memcp-tests",
            timeout=120,
        )

    def test_generation_wait_does_not_accept_the_old_server(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            generation = Path(tmp) / "generation"
            generation.write_text("4\n", encoding="utf-8")
            with mock.patch.dict(os.environ, {
                "MEMCP_TEST_SUPERVISOR_GENERATION_FILE": str(generation),
            }):
                self.assertFalse(wait_for_shared_supervisor_generation("4", 0))
                generation.write_text("5\n", encoding="utf-8")
                self.assertTrue(wait_for_shared_supervisor_generation("4", 1))


class AtomicJSONObserverContractTest(unittest.TestCase):
    def test_accepts_complete_atomic_replacements(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "schema.json"
            path.write_text('{"generation": 0}', encoding="utf-8")

            def replace() -> None:
                for generation in range(1, 30):
                    candidate = path.with_suffix(".tmp")
                    candidate.write_text(f'{{"generation": {generation}}}', encoding="utf-8")
                    candidate.replace(path)

            writer = threading.Thread(target=replace)
            writer.start()
            reads, error = observe_atomic_json(path, 0.05)
            writer.join()
            self.assertGreater(reads, 0)
            self.assertIsNone(error)

    def test_rejects_partial_generation(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "schema.json"
            path.write_text('{"generation": 0}', encoding="utf-8")

            def truncate() -> None:
                time.sleep(0.01)
                path.write_text('{"generation":', encoding="utf-8")

            writer = threading.Thread(target=truncate)
            writer.start()
            reads, error = observe_atomic_json(path, 0.1)
            writer.join()
            self.assertGreater(reads, 0)
            self.assertIsNotNone(error)

    def test_rejects_rename_away_before_replacement(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "schema.json"
            backup = Path(tmp) / "schema.json.old"
            path.write_text('{"generation": 0}', encoding="utf-8")

            def replace_nonatomically() -> None:
                time.sleep(0.01)
                path.replace(backup)
                path.write_text('{"generation": 1}', encoding="utf-8")

            writer = threading.Thread(target=replace_nonatomically)
            writer.start()
            reads, error = observe_atomic_json(path, 0.1)
            writer.join()
            self.assertGreater(reads, 0)
            self.assertIsNotNone(error)


class SCMFixtureABIContractTest(unittest.TestCase):
    old_cache = '(cached_parse cache (list parse_sql) db query nil "root" session true nil)'
    new_cache = '(cached_parse cache "sql" (list parse_sql) db query nil "root" session true nil)'
    old_execute = '(sql_execute_formula session tx formula row fields)'
    new_execute = "(sql_execute_formula session tx formula row fields '())"

    def mapping(self, old, new):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "tests/performance/abi.yaml"
            path.parent.mkdir(parents=True)
            path.write_text(json.dumps({"test_cases": [{"scm": old}]}))
            spec = {"test_cases": [{"scm": new, "sql": "SELECT 1", "expect": {"result": 1},
                                    "timing_samples": 11, "warmup": 0, "threshold_ms": 3000}]}
            before = json.dumps(spec, sort_keys=True)
            with mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                    mock.patch.dict(os.environ, {"MEMCP_TEST_WORKTREE": tmp, "PERF_FIXTURE_ROLE": "A"}):
                result = scm_abi_fixture_sources(str(path), spec)
            self.assertEqual(json.dumps(spec, sort_keys=True), before)
            return result

    def test_literal_cache_domain_keeps_actual_old_source(self):
        for domain in ('"sql"', '"psql"', '"parameter-plan-runtime"'):
            with self.subTest(domain=domain):
                new = self.new_cache.replace('"sql"', domain)
                self.assertEqual(self.mapping(self.old_cache, new), {new: self.old_cache})

    def test_nil_cache_transaction_can_remain_implicit(self):
        old = self.old_cache[:-5] + ')'
        self.assertEqual(self.mapping(old, self.new_cache), {self.new_cache: old})
        for tx in ('original', 'false', '(begin nil)'):
            with self.subTest(tx=tx):
                new = self.new_cache[:-5] + ' ' + tx + ')'
                self.assertEqual(self.mapping(old, new), {})

    def test_cache_domain_requires_one_literal_argument(self):
        for domain in ('domain', 'nil', 'false', '(concat "s" "ql")', "'sql"):
            with self.subTest(domain=domain):
                self.assertEqual(self.mapping(self.old_cache, self.new_cache.replace('"sql"', domain)), {})

    def test_only_empty_runtime_input_data_can_be_omitted(self):
        for empty in ("'()", '(quote ())'):
            new = self.new_execute.replace("'()", empty)
            self.assertEqual(self.mapping(self.old_execute, new), {new: self.old_execute})
        for inputs in ('nil', 'false', 'inputs', '(list)', "'(handle)", '(list handle)', '(begin (list))'):
            with self.subTest(inputs=inputs):
                self.assertEqual(self.mapping(self.old_execute, self.new_execute.replace("'()", inputs)), {})

    def test_all_other_arguments_and_executable_work_remain_identical(self):
        for old, new in ((self.old_cache, self.new_cache), (self.old_execute, self.new_execute)):
            for changed in (new.replace('session', 'other'), '(begin ' + new + ' true)',
                            new.replace('formula', '(compile formula)') if 'formula ' in new else new.replace('query', 'other_query')):
                with self.subTest(changed=changed):
                    self.assertEqual(self.mapping(old, changed), {})
            self.assertEqual(self.mapping('(begin ' + old + ' 1)', '(begin ' + new + ' 2)'), {})

    def test_shadowed_and_quoted_api_references_are_not_calls(self):
        for old, new, api in ((self.old_cache, self.new_cache, 'cached_parse'),
                              (self.old_execute, self.new_execute, 'sql_execute_formula')):
            for prefix, suffix in (
                ("'", ''), ('(quote ', ')'), ('(list \'', ')'),
                ('(lambda (' + api + ') ', ')'),
                ('(lambda (x ' + api + ') ', ')'),
                ('(begin (define ' + api + ' other) ', ')'),
                ('(begin (set ' + api + ' other) ', ')'),
                ('(begin (define alias ' + api + ') ', ')'),
                ('(begin (define datum \'(' + api + ')) ', ')'),
            ):
                with self.subTest(api=api, prefix=prefix):
                    self.assertEqual(self.mapping(prefix + old + suffix, prefix + new + suffix), {})

    def test_nested_migrations_compose_without_changing_sql_or_table_identity(self):
        old = '(begin (insert (table db name) cols rows) ' + self.old_execute.replace('tx formula ', 'tx ' + self.old_cache + ' ') + ')'
        new = '(begin (insert (table db false name false nil) cols rows) ' + self.new_execute.replace('tx formula ', 'tx ' + self.new_cache + ' ') + ')'
        self.assertEqual(self.mapping(old, new), {new: old})
        for changed in (new.replace('name false', 'other false'), new.replace('cols rows', 'cols other_rows'),
                        new.replace('name false nil', 'name false original'), new.replace('query nil', 'different_sql nil')):
            self.assertEqual(self.mapping(old, changed), {})

    def test_table_context_and_flags_only_remove_literal_defaults(self):
        old = '(table db name)'
        for new in ('(table db false name false)', '(table db false name false nil)'):
            self.assertEqual(self.mapping(old, new), {new: old})
        current = '(table db false name false)'
        new = '(table db false name false nil)'
        self.assertEqual(self.mapping(current, new), {new: current})
        for changed in ('(table db true name false nil)', '(table db false name true nil)',
                        '(table db false name false tx)', '(table db false name false (begin nil))'):
            self.assertEqual(self.mapping(old, changed), {})

    def test_table_api_cannot_be_shadowed_or_quoted(self):
        old, new = '(table db name)', '(table db false name false nil)'
        for prefix, suffix in (("'", ''), ('(quote ', ')'), ('(lambda (table) ', ')'),
                               ('(begin (define table other) ', ')')):
            self.assertEqual(self.mapping(prefix + old + suffix, prefix + new + suffix), {})

    def test_string_contents_comments_and_malformed_sources_cannot_fake_a_call(self):
        for old, new in ((self.old_cache, self.new_cache), (self.old_execute, self.new_execute)):
            self.assertEqual(self.mapping(json.dumps(old), json.dumps(new)), {})
            self.assertEqual(self.mapping('; ' + new + '\n' + old, '/* ' + old + ' */\n' + new),
                             {'/* ' + old + ' */\n' + new: '; ' + new + '\n' + old})
            for prefix, suffix in (('(', ''), ('', ')'), ('', '"')):
                self.assertEqual(self.mapping(prefix + old + suffix, prefix + new + suffix), {})

    def test_missing_historical_fixture_and_nonbaseline_roles_are_unchanged(self):
        with tempfile.TemporaryDirectory() as tmp:
            for mode, role in (('record', 'A'), ('record', 'B'), ('', 'A')):
                with self.subTest(mode=mode, role=role), \
                        mock.patch('run_sql_tests.PERF_AB_MODE', mode), \
                        mock.patch.dict(os.environ, {'MEMCP_TEST_WORKTREE': tmp, 'PERF_FIXTURE_ROLE': role}):
                    self.assertEqual(scm_abi_fixture_sources('tests/performance/missing.yaml', {'scm': self.new_cache}), {})


class FailFastParallelContractTest(unittest.TestCase):
    def test_ab_record_uses_revision_specific_physical_scm(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spec = root / "tests" / "performance" / "physical.yaml"
            spec.parent.mkdir(parents=True)
            spec.write_text(
                "test_cases:\n"
                "  - name: physical probe\n"
                "    scm: '(old_scan_interface)'\n",
                encoding="utf-8",
            )
            case = {
                "name": "physical probe",
                "scm": "(new_scan_interface)",
                "revision_specific_scm": True,
            }
            with mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                    mock.patch.dict(os.environ, {"MEMCP_TEST_WORKTREE": str(root)}):
                self.assertEqual(
                    revision_specific_scm(case, "tests/performance/physical.yaml"),
                    "(old_scan_interface)",
                )

    def test_baseline_table_abi_uses_only_equivalent_original_source(self) -> None:
        old = '(insert (table "{database}" "fixture") \'("id") (list (list {rows})))'
        new = old.replace('"{database}" "fixture"', '"{database}" false "fixture" false')
        old_plan = "(compile_scan_plan 'scan nil (list 'table (schema db) (concat name suffix)) nil)"
        new_plan = old_plan.replace("(schema db) (concat name suffix)",
                                    "(schema db) false (concat name suffix) false")
        spec = {"setup": [{"scm": new}], "cleanup": [{"scm": new}], "test_cases": [
            {"name": "probe", "scm": new_plan, "threshold_ms": 1,
             "setup": [{"scm": new}], "expect": {"rows": 1}}]}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "tests/performance/abi.yaml"
            path.parent.mkdir(parents=True)
            path.write_text(json.dumps({"setup": [{"scm": old}],
                                        "test_cases": [{"scm": old_plan}]}))
            original = json.dumps(spec, sort_keys=True)
            fingerprint = performance_case_fingerprint(spec["test_cases"][0], spec["setup"])
            with mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                    mock.patch.dict(os.environ, {"MEMCP_TEST_WORKTREE": tmp, "PERF_FIXTURE_ROLE": "A"}):
                mapping = scm_abi_fixture_sources(str(path), spec)
                self.assertEqual(mapping, {new: old, new_plan: old_plan})
                runner = SQLTestRunner("http://localhost:1")
                runner._scm_abi_sources = mapping
                response = SimpleNamespace(status_code=200, text="1")
                with mock.patch("run_sql_tests.requests.post", return_value=response) as post:
                    self.assertTrue(runner.run_setup(spec["setup"], "memcp-tests"))
                self.assertEqual(post.call_args.kwargs["data"], old.encode())
                # Folded lookup, data changes, string contents and unmatched
                # fixture source cannot borrow an older workload.
                for changed in (new.replace('false', 'true', 1), new.replace('{rows}', '1'),
                                json.dumps(new), '(unrelated_call)'):
                    self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": changed}), {})
            self.assertEqual(json.dumps(spec, sort_keys=True), original)
            self.assertEqual(performance_case_fingerprint(spec["test_cases"][0], spec["setup"]), fingerprint)

    def test_table_abi_never_adapts_candidate_or_normal_execution(self) -> None:
        for mode, role in (("record", "B"), ("", "A"), ("", "B")):
            with self.subTest(mode=mode, role=role), \
                    mock.patch("run_sql_tests.PERF_AB_MODE", mode), \
                    mock.patch.dict(os.environ, {"PERF_FIXTURE_ROLE": role}), \
                    mock.patch("run_sql_tests.yaml.safe_load") as load:
                self.assertEqual(scm_abi_fixture_sources("missing.yaml", {}), {})
                load.assert_not_called()

    def test_nil_catalog_context_preserves_baseline_workload_and_authority(self) -> None:
        for old in ('(table "db" "fixture")',
                    '(table "db" false "fixture" false)',
                    '(table "DB" true "FIXTURE" true)',
                    "(list 'table (schema db) false (concat name suffix) false)",
                    '(list (quote table) "db" false "fixture" false)'):
            if old == '(table "db" "fixture")':
                new = '(table "db" false "fixture" false nil)'
            else:
                new = old[:-1] + ' nil)'
            with self.subTest(old=old), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / 'tests/performance/context.yaml'
                path.parent.mkdir(parents=True)
                path.write_text(json.dumps({'setup': [{'scm': old}]}))
                case = {'name': 'context probe', 'scm': new, 'threshold_ms': 1,
                        'expect': {'result': True}}
                original = json.dumps(case, sort_keys=True)
                with mock.patch('run_sql_tests.PERF_AB_MODE', 'record'), \
                        mock.patch.dict(os.environ, {'MEMCP_TEST_WORKTREE': tmp, 'PERF_FIXTURE_ROLE': 'A'}):
                    self.assertEqual(scm_abi_fixture_sources(str(path), {'test_cases': [case]}), {new: old})
                    for altered in (new[:-4] + 'tx)', new[:-4] + '(begin (mutate) nil))',
                                    new.replace('fixture', 'other_fixture'), json.dumps(new)):
                        if altered != new:
                            self.assertEqual(scm_abi_fixture_sources(str(path), {'scm': altered}), {})
                    # Quoted SQL data is not an executable lookup migration.
                    path.write_text(json.dumps({'scm': "'" + old}))
                    self.assertEqual(scm_abi_fixture_sources(str(path), {'scm': "'" + new}), {})
                self.assertEqual(json.dumps(case, sort_keys=True), original)

    def test_cache_domain_abi_preserves_exact_workload_and_parser_family(self) -> None:
        for domain, parser in (("sql", "parse_sql"), ("psql", "parse_psql"),
                               ("tsql", "parse_tsql"), ("sparql", "parse_sparql")):
            old = f'(cached_parse cache (list {parser}) "db" query nil "root" sess true nil)'
            new = old.replace('cache (list', f'cache "{domain}" (list', 1)
            with self.subTest(domain=domain), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "tests/performance/cache.yaml"
                path.parent.mkdir(parents=True)
                path.write_text(json.dumps({"test_cases": [{"scm": old}]}))
                case = {"name": "cache probe", "scm": new, "threshold_ms": 2,
                        "timing_aggregation": "total", "timing_samples": 100,
                        "warmup": 0, "expect": {"result": True}}
                fingerprint = performance_case_fingerprint(case)
                with mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                        mock.patch.dict(os.environ, {"MEMCP_TEST_WORKTREE": tmp, "PERF_FIXTURE_ROLE": "A"}):
                    self.assertEqual(scm_abi_fixture_sources(str(path), {"test_cases": [case]}), {new: old})
                    for changed in (new.replace(f'"{domain}"', '"unknown"', 1),
                                    new.replace(f'"{domain}"', 'domain', 1),
                                    new.replace(f'"{domain}"', '(begin (mutate) "sql")', 1),
                                    new.replace(parser, 'custom_parser'),
                                    new.replace('query', 'other_query'),
                                    new.replace('true nil)', 'false nil)'),
                                    new.replace('sess', 'other_session'), json.dumps(new)):
                        self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": changed}), {})
                    for prefix in ("'", "(quote "):
                        suffix = ")" if prefix.startswith("(") else ""
                        path.write_text(json.dumps({"scm": prefix + old + suffix}))
                        self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": prefix + new + suffix}), {})
                    # The old optional transaction argument may be omitted,
                    # but an actual capability can never be erased.
                    old_without_tx = old[:-5] + ')'
                    path.write_text(json.dumps({"scm": old_without_tx}))
                    self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": new}), {new: old_without_tx})
                    self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": new[:-5] + ')'}),
                                     {new[:-5] + ')': old_without_tx})
                    for changed in (new[:-5] + ' tx)', new[:-5] + ' (begin (mutate) nil))'):
                        self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": changed}), {})
                    # Domain migration composes with only the permitted nil table ABI.
                    old_combined = '(begin (table "db" "t") ' + old + ')'
                    new_combined = '(begin (table "db" false "t" false nil) ' + new + ')'
                    path.write_text(json.dumps({"scm": old_combined}))
                    self.assertEqual(scm_abi_fixture_sources(str(path), {"scm": new_combined}),
                                     {new_combined: old_combined})
                    self.assertEqual(scm_abi_fixture_sources(str(path),
                        {"scm": new_combined.replace('false nil)', 'false tx)', 1)}), {})
                self.assertEqual(performance_case_fingerprint(case), fingerprint)

    def test_normal_run_keeps_current_revision_physical_scm(self) -> None:
        case = {
            "name": "physical probe",
            "scm": "(new_scan_interface)",
            "revision_specific_scm": True,
        }
        with mock.patch("run_sql_tests.PERF_AB_MODE", ""):
            self.assertEqual(
                revision_specific_scm(case, "tests/performance/physical.yaml"),
                "(new_scan_interface)",
            )

    def test_ab_mode_skips_non_measurement_cases_in_performance_suite(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec = Path(tmp) / "performance.yaml"
            spec.write_text(
                "metadata: {description: A/B selection}\n"
                "test_cases:\n"
                "  - {name: correctness helper, sql: SELECT 1}\n"
                "  - {name: measured query, sql: SELECT 1, threshold_ms: 30000}\n",
                encoding="utf-8",
            )
            runner = SQLTestRunner("http://localhost:1")
            runner.ensure_database = lambda _database: None
            observed = []
            runner.run_test_case = lambda case, _database: observed.append(case["name"]) or True
            with mock.patch("run_sql_tests.PERF_AB_MODE", "record"):
                self.assertTrue(runner.run_test_spec(str(spec)))
        self.assertEqual(observed, ["measured query"])

    def test_performance_suite_setups_finish_before_measurement_phase(self) -> None:
        specs = ["tests/performance/a.yaml", "tests/performance/b.yaml"]
        barrier = threading.Barrier(2)
        events = []
        lock = threading.Lock()

        def prepare(_runner, spec_file):
            barrier.wait(timeout=1)
            with lock:
                events.append(("prepare", spec_file))
            return True

        def measure(_runner, spec_file, setup_done=False):
            self.assertTrue(setup_done)
            self.assertEqual(sum(kind == "prepare" for kind, _ in events), 2)
            events.append(("measure", spec_file))
            return True

        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.performance_measurement_count", return_value=1), \
                mock.patch.object(SQLTestRunner, "prepare_test_spec", prepare), \
                mock.patch.object(SQLTestRunner, "run_test_spec", measure):
            self.assertTrue(run_test_specs(specs, "http://localhost:1", 1, True, 2))

        self.assertCountEqual(events[2:], [("measure", specs[0]), ("measure", specs[1])])

    def test_performance_isolated_suites_run_as_separate_phases(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            specs = [Path(tmp) / "first.yaml", Path(tmp) / "second.yaml"]
            for spec in specs:
                spec.write_text(
                    "metadata: {isolated: true}\n"
                    "test_cases:\n"
                    "  - {name: measured, sql: SELECT 1, threshold_ms: 100}\n",
                    encoding="utf-8",
                )
            events = []

            def prepare(_runner, spec_file):
                events.append(("prepare", Path(spec_file).name))
                return True

            def measure(_runner, spec_file, setup_done=False):
                self.assertTrue(setup_done)
                events.append(("measure", Path(spec_file).name))
                return True

            with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                    mock.patch("run_sql_tests.performance_measurement_count", return_value=1), \
                    mock.patch.object(SQLTestRunner, "prepare_test_spec", prepare), \
                    mock.patch.object(SQLTestRunner, "run_test_spec", measure):
                self.assertTrue(run_test_specs(
                    [str(spec) for spec in specs],
                    "http://localhost:1", 1, True, 2,
                ))

        self.assertEqual(events, [
            ("prepare", "first.yaml"),
            ("measure", "first.yaml"),
            ("prepare", "second.yaml"),
            ("measure", "second.yaml"),
        ])

    def test_performance_setup_restart_runs_once_before_measurements(self) -> None:
        specs = ["tests/performance/a.yaml", "tests/performance/b.yaml"]
        events = []

        def prepare(runner, spec_file):
            runner.suite_metadata = {
                "restart_after_setup": spec_file == specs[0],
            }
            events.append(("prepare", spec_file))
            return True

        def restart(_runner, _database):
            self.assertEqual(sum(kind == "prepare" for kind, _ in events), 2)
            events.append(("restart", "shared"))
            return True

        def measure(_runner, spec_file, setup_done=False):
            self.assertTrue(setup_done)
            self.assertEqual(sum(kind == "restart" for kind, _ in events), 1)
            events.append(("measure", spec_file))
            return True

        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.performance_measurement_count", return_value=1), \
                mock.patch.object(SQLTestRunner, "prepare_test_spec", prepare), \
                mock.patch.object(SQLTestRunner, "restart_server_after_setup", restart), \
                mock.patch.object(SQLTestRunner, "run_test_spec", measure):
            self.assertTrue(run_test_specs(specs, "http://localhost:1", 1, True, 2))

        self.assertEqual(sum(kind == "restart" for kind, _ in events), 1)

    def test_performance_rounds_finish_all_fills_before_serial_measurements(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            first = Path(tmp) / "first.yaml"
            second = Path(tmp) / "second.yaml"
            first.write_text(
                "metadata: {description: first}\n"
                "test_cases:\n"
                "  - {name: first-1, sql: SELECT 1, threshold_ms: 100}\n"
                "  - {name: first-2, sql: SELECT 1, threshold_ms: 100}\n",
                encoding="utf-8",
            )
            second.write_text(
                "metadata: {description: second}\n"
                "test_cases:\n"
                "  - {name: second-1, sql: SELECT 1, threshold_ms: 100}\n",
                encoding="utf-8",
            )
            events = []
            lock = threading.Lock()

            def prepare(runner, spec_file):
                runner.suite_metadata = {}
                runner.current_spec_file = spec_file
                return True

            def run_case(runner, test_case, _database):
                name = test_case["name"]
                with lock:
                    events.append(("fill", name))
                runner._perf_round_setup_barrier.wait(timeout=2)
                with lock:
                    events.append(("measure", name))
                return True

            def settled(_base_url):
                with lock:
                    events.append(("settled", "round"))
                return True

            with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                    mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                    mock.patch("run_sql_tests.wait_for_performance_setup_quiescence", settled), \
                    mock.patch.object(SQLTestRunner, "ensure_database"), \
                    mock.patch.object(SQLTestRunner, "prepare_test_spec", prepare), \
                    mock.patch.object(SQLTestRunner, "run_test_case", run_case):
                self.assertTrue(run_test_specs(
                    [str(first), str(second)], "http://localhost:1", 1, True, 2,
                ))

        first_round_done = max(
            events.index(("measure", "first-1")),
            events.index(("measure", "second-1")),
        )
        self.assertLess(events.index(("settled", "round")), first_round_done)
        self.assertGreater(events.index(("fill", "first-2")), first_round_done)
        self.assertEqual(sum(kind == "settled" for kind, _ in events), 2)

    def test_fail_fast_preserves_parallel_groups(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec = Path(tmp) / "parallel.yaml"
            spec.write_text(
                "metadata:\n"
                "  description: parallel contract\n"
                "test_cases:\n"
                "  - name: first\n"
                "    parallel: together\n"
                "  - name: second\n"
                "    parallel: together\n",
                encoding="utf-8",
            )
            runner = SQLTestRunner("http://localhost:1", fail_fast=True)
            runner.ensure_database = lambda _database: None
            barrier = threading.Barrier(2)
            completed = []

            def run_case(test_case, _database):
                barrier.wait(timeout=1)
                completed.append(test_case["name"])
                runner.test_count += 1
                runner.test_passed += 1
                return True

            runner.run_test_case = run_case
            self.assertTrue(runner.run_test_spec(str(spec)))
            self.assertCountEqual(completed, ["first", "second"])


class SuiteIsolationContractTest(unittest.TestCase):
    def test_case_cleanup_runs_after_success_and_failure(self) -> None:
        for status in (200, 500):
            with self.subTest(status=status):
                runner = SQLTestRunner("http://localhost:1")
                response = SimpleNamespace(status_code=status, text="true", headers={})
                cleanup_response = SimpleNamespace(status_code=200, text="true", headers={})
                with mock.patch("run_sql_tests.requests.post", side_effect=[response, cleanup_response]) as post:
                    result = runner.run_test_case({
                        "name": "reset tracing", "scm": "true",
                        "cleanup": [{"scm": '(settings "ScanDebugging" false)'}],
                    }, "memcp-tests")
                self.assertEqual(bool(result), status == 200)
                self.assertEqual(post.call_count, 2)
                self.assertEqual(post.call_args.kwargs["data"], b'(settings "ScanDebugging" false)')

    def test_failed_step_rolls_back_the_case_writer_not_the_step_reader(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        wrong = SimpleNamespace(status_code=200, text='{"total": 0}', headers={})
        ok = SimpleNamespace(status_code=200, text='0', headers={})
        with mock.patch.object(runner, "execute_sql", side_effect=[wrong, ok]) as sql:
            self.assertFalse(runner.run_test_case({
                "name": "failed grouped read", "session_id": "case-writer",
                "steps": [{"sql": "SELECT SUM(amount) AS total FROM rows",
                           "session_id": "step-reader",
                           "expect": {"rows": 1, "data": [{"total": 807}]} }],
                "cleanup": [{"sql": "ROLLBACK"}],
            }, "memcp-tests"))
        self.assertEqual(sql.call_count, 2)
        self.assertEqual(sql.call_args_list[0].kwargs["session_id"], "step-reader")
        self.assertEqual(sql.call_args_list[1].args[1], "ROLLBACK")
        self.assertEqual(sql.call_args_list[1].kwargs["session_id"], "case-writer")

    def test_case_cleanup_runs_after_partial_setup(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        failed = SimpleNamespace(status_code=500, text="SCM Error: setup", headers={})
        ok = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch("run_sql_tests.requests.post", side_effect=[failed, ok]) as post:
            result = runner.run_test_case({
                "name": "failed setup", "setup": [{"scm": '(settings "ScanDebugging" true)'}],
                "scm": "true", "cleanup": [{"scm": '(settings "ScanDebugging" false)'}],
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(post.call_count, 2)

    def test_skipped_cases_do_not_run_cleanup(self) -> None:
        for skip in ({"disabled": True}, {"threshold_ms": 1000}):
            runner = SQLTestRunner("http://localhost:1")
            with mock.patch("run_sql_tests.PERF_TEST_ENABLED", False), \
                    mock.patch("run_sql_tests.requests.post") as post:
                self.assertTrue(runner.run_test_case({
                    "name": "skipped", "scm": "true", **skip,
                    "cleanup": [{"scm": '(settings "ScanDebugging" false)'}],
                }, "memcp-tests"))
            post.assert_not_called()

    def test_cleanup_failure_is_reported_and_remaining_steps_run(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        ok = SimpleNamespace(status_code=200, text="true", headers={})
        failed = SimpleNamespace(status_code=500, text="SCM Error: cleanup", headers={})
        with mock.patch("run_sql_tests.requests.post", side_effect=[ok, failed, ok]) as post:
            result = runner.run_test_case({
                "name": "failed cleanup", "scm": "true",
                "cleanup": [{"scm": "first"}, {"scm": "second"}],
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(runner.failed_critical, 1)
        self.assertEqual(post.call_count, 3)

    def test_cleanup_resolves_each_sql_and_scm_operation_session(self) -> None:
        for declaration, expected in (({}, "case-writer"),
                                      ({"session_id": "other-writer"}, "other-writer"),
                                      ({"session_id": ""}, "")):
            with self.subTest(declaration=declaration):
                runner = SQLTestRunner("http://localhost:1")
                ok = SimpleNamespace(status_code=200, text="true", headers={})
                with mock.patch.object(runner, "execute_sql", return_value=ok) as sql, \
                        mock.patch("run_sql_tests.requests.post", return_value=ok) as scm:
                    self.assertTrue(runner.run_cleanup([
                        {"sql": "ROLLBACK", **declaration},
                        {"scm": '(session "key" nil)', **declaration},
                    ], "memcp-tests", session_id="case-writer"))
                self.assertEqual(sql.call_args.kwargs["session_id"], expected)
                self.assertEqual(scm.call_args.kwargs["headers"].get("X-Session-Id", ""), expected)

    def test_cleanup_session_override_does_not_leak_to_later_steps(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        ok = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch.object(runner, "execute_sql", return_value=ok) as sql, \
                mock.patch("run_sql_tests.requests.post", return_value=ok) as scm:
            self.assertTrue(runner.run_cleanup([
                {"sql": "ROLLBACK", "session_id": "other-writer"},
                {"scm": '(session "key" nil)'},
                {"scm": '(session "key" nil)', "session_id": ""},
                {"sql": "ROLLBACK"},
            ], "memcp-tests", session_id="case-writer"))
        self.assertEqual([call.kwargs["session_id"] for call in sql.call_args_list],
                         ["other-writer", "case-writer"])
        self.assertEqual([call.kwargs["headers"].get("X-Session-Id") for call in scm.call_args_list],
                         ["case-writer", None])

    def test_cleanup_keeps_sql_and_scm_session_bindings(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        ok = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch.object(runner, "execute_sql", return_value=ok) as sql, \
                mock.patch("run_sql_tests.requests.post", return_value=ok) as scm:
            self.assertTrue(runner.run_cleanup([
                {"sql": "ROLLBACK"}, {"scm": '(session "key" nil)'},
            ], "memcp-tests", session_id="cleanup-session"))
        self.assertEqual(sql.call_args.kwargs["session_id"], "cleanup-session")
        self.assertEqual(scm.call_args.kwargs["headers"]["X-Session-Id"], "cleanup-session")

    def test_cleanup_runs_when_execution_raises(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        ok = SimpleNamespace(status_code=200, text="true", headers={})
        with mock.patch.object(runner, "execute_sql", side_effect=RuntimeError("execution failed")), \
                mock.patch("run_sql_tests.requests.post", return_value=ok) as post:
            with self.assertRaisesRegex(RuntimeError, "execution failed"):
                runner.run_test_case({
                    "name": "exception", "sql": "SELECT 1",
                    "cleanup": [{"scm": '(settings "ScanDebugging" false)'}],
                }, "memcp-tests")
        self.assertEqual(post.call_count, 1)

    def test_exclusive_suites_may_share_fixture_names(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ("first", "second"):
                (root / f"{name}.yaml").write_text(
                    "metadata:\n"
                    "  isolated: true\n"
                    "test_cases:\n"
                    "  - name: reset shared diagnostics\n"
                    "    sql: TRUNCATE TABLE shared_diagnostics\n",
                    encoding="utf-8",
                )
            self.assertEqual(mutable_table_collisions(root), {})

    def test_parallel_suites_may_not_share_fixture_names(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ("first", "second"):
                (root / f"{name}.yaml").write_text(
                    "metadata:\n"
                    "  description: parallel fixture contract\n"
                    "test_cases:\n"
                    "  - name: create fixture\n"
                    "    sql: CREATE TABLE duplicate_fixture (id INT)\n",
                    encoding="utf-8",
                )
            self.assertEqual(
                set(mutable_table_collisions(root)),
                {"duplicate_fixture"},
            )

    def test_shared_restart_request_targets_only_the_declared_supervisor(self) -> None:
        with mock.patch.dict(os.environ, {"MEMCP_TEST_SUPERVISOR_PID": "12345"}):
            with mock.patch("run_sql_tests.os.kill") as kill:
                self.assertTrue(request_shared_supervisor_restart())
        kill.assert_called_once_with(12345, signal.SIGUSR1)

    def test_shared_restart_request_is_disabled_without_a_supervisor(self) -> None:
        with mock.patch.dict(os.environ, {}, clear=True):
            with mock.patch("run_sql_tests.os.kill") as kill:
                self.assertFalse(request_shared_supervisor_restart())
        kill.assert_not_called()

    def test_isolated_restart_suite_is_exclusive_on_the_shared_server(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec = Path(tmp) / "restart.yaml"
            spec.write_text(
                "metadata:\n"
                "  isolated: true\n"
                "test_cases:\n"
                "  - name: restart\n"
                "    sql: SHUTDOWN\n",
                encoding="utf-8",
            )
            self.assertEqual(suite_execution_mode(str(spec)), "exclusive")

    def test_restart_suite_is_exclusive_on_the_shared_server(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec = Path(tmp) / "restart.yaml"
            spec.write_text(
                "test_cases:\n"
                "  - name: restart\n"
                "    sql: SHUTDOWN\n",
                encoding="utf-8",
            )
            self.assertEqual(suite_execution_mode(str(spec)), "exclusive")

    def test_plain_isolated_suite_is_exclusive_on_the_shared_server(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec = Path(tmp) / "isolated.yaml"
            spec.write_text(
                "metadata:\n"
                "  isolated: true\n"
                "test_cases:\n"
                "  - name: select\n"
                "    sql: SELECT 1\n",
                encoding="utf-8",
            )
            self.assertEqual(suite_execution_mode(str(spec)), "exclusive")

    def test_precommit_hook_never_allocates_suite_local_data_directories(self) -> None:
        hook = (Path(__file__).resolve().parents[1] / "git-pre-commit").read_text(
            encoding="utf-8",
        )
        self.assertNotIn("managed_subprocess", hook)
        self.assertNotIn("managed_data_dir", hook)
        self.assertIn(
            'python3 -u run_sql_tests.py "$tf" $test_port --connect-only "${runner_args[@]}"',
            hook,
        )

    def test_precommit_hook_runs_safe_suites_in_parallel_by_default(self) -> None:
        hook = (Path(__file__).resolve().parents[1] / "git-pre-commit").read_text(
            encoding="utf-8",
        )
        self.assertIn('fail_fast_mode="${MEMCP_FAIL_FAST:-0}"', hook)

class SuiteArtifactIdentityContractTest(unittest.TestCase):
    @staticmethod
    def hook_text():
        return (Path(__file__).resolve().parents[1] / "git-pre-commit").read_text(encoding="utf-8")

    def run_hook(self, paths, *, failure="", fail_fast=False, parallel=False):
        hook = self.hook_text()
        start = hook.index('if [ "$max_jobs" -gt 16 ]; then max_jobs=16; fi\n')
        start = hook.index("\n", start) + 1
        artifacts = hook[start:hook.index('\nlockfile=', start)]
        start = hook.index('if [ "$fail_fast_mode" -eq 1 ]; then\n  for idx')
        scheduling = hook[start:hook.index('\n  if [ $(( ${#debug_parallel_tests[@]}', start)] + "\nfi\n"
        start = hook.index('\nfor tf in "${test_files_arr[@]}"; do', hook.index('\nstop_supervisor\n'))
        results = hook[start:hook.index('\n# Generate coverage report', start)]
        gate = hook[hook.rindex('\nif [ "$all_passed" = true ]; then'):]
        # Run the actual artifact, scheduler and gate owners with a finite fake
        # suite command. No build, server, readiness or test runner is started.
        script = r'''
tmpdir=$1; failing_path=$2; fail_fast_mode=$3; parallel=$4; shift 4
test_files_arr=("$@")
parallel_tests=(); sequential_tests=("${test_files_arr[@]}")
if [ "$parallel" = true ]; then
  parallel_tests=("${test_files_arr[@]}"); sequential_tests=()
fi
active_pids=(); max_jobs=2; all_passed=true; failed_files=""; test_port=0
run_one() {
  printf 'output:%s\n' "$1" > "$2"
  if [ "$1" = "$failing_path" ]; then echo FAIL > "$3"; else echo OK > "$3"; fi
}
'''
        with tempfile.TemporaryDirectory(prefix="suite-artifact-contract-") as tmp:
            result = subprocess.run(
                ["bash", "-c", script + artifacts + scheduling + results + gate,
                 "suite-artifact-contract", tmp, failure, str(int(fail_fast)),
                 str(parallel).lower(), *paths], capture_output=True, text=True, timeout=5,
            )
            saved = {path.name: path.read_text(encoding="utf-8") for path in Path(tmp).iterdir()}
        return result, saved

    def test_later_same_basename_success_cannot_hide_an_earlier_failure(self):
        paths = ["tests/first dir/shared.yaml", "tests/second dir/shared.yaml"]
        result, saved = self.run_hook(paths, failure=paths[0])
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("Failed test files: " + paths[0], result.stdout)
        self.assertNotIn("output:" + paths[1], result.stdout)
        self.assertEqual(saved["suite-0.status"], "FAIL\n")
        self.assertEqual(saved["suite-1.status"], "OK\n")
        self.assertEqual(saved["suite-0.out"], "output:" + paths[0] + "\n")
        self.assertEqual(saved["suite-1.out"], "output:" + paths[1] + "\n")
        self.assertEqual(saved["suite-index.tsv"], "suite-0\t" + paths[0] + "\nsuite-1\t" + paths[1] + "\n")

    def test_parallel_same_basename_suites_keep_independent_results(self):
        paths = ["tests/one/shared.yaml", "tests/two/shared.yaml"]
        result, saved = self.run_hook(paths, parallel=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(saved["suite-0.out"], "output:" + paths[0] + "\n")
        self.assertEqual(saved["suite-1.out"], "output:" + paths[1] + "\n")
        self.assertEqual(saved["suite-0.status"], "OK\n")
        self.assertEqual(saved["suite-1.status"], "OK\n")

    def test_fail_fast_skip_cannot_replace_the_failed_suite_status(self):
        paths = ["tests/one/shared.yaml", "tests/two/shared.yaml"]
        result, saved = self.run_hook(paths, failure=paths[0], fail_fast=True)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertEqual(saved["suite-0.status"], "FAIL\n")
        self.assertEqual(saved["suite-1.status"], "SKIP\n")
        self.assertNotIn("suite-1.out", saved)

    def test_empty_selection_has_no_suite_artifact(self):
        result, saved = self.run_hook([])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(saved, {"suite-index.tsv": ""})


class ScanDebuggingClusterContractTest(unittest.TestCase):
    def test_parallel_suites_share_one_stable_flag_and_restore_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            specs = [Path(tmp) / f"debug-{i}.yaml" for i in range(2)]
            for spec in specs:
                spec.write_text("metadata: {scan_debugging: true}\ntest_cases: []\n")
            barrier = threading.Barrier(2)
            active = []
            requests_seen = []
            flag = False

            def request(_url, *, data, **_kwargs):
                nonlocal flag
                requests_seen.append(data)
                if data == b'(settings "ScanDebugging")':
                    value = flag
                else:
                    flag = data.endswith(b'true)')
                    value = True
                return SimpleNamespace(text=str(value).lower(), raise_for_status=lambda: None)

            def execute(spec, *_args):
                self.assertTrue(flag)
                self.assertEqual(os.environ.get("MEMCP_TEST_SCAN_DEBUGGING_MANAGED"), "1")
                barrier.wait(timeout=3)
                active.append(spec)
                return True, ""

            with mock.patch.dict(os.environ, {}, clear=True), \
                    mock.patch("run_sql_tests.PERF_TEST_ENABLED", False), \
                    mock.patch("run_sql_tests.requests.post", side_effect=request), \
                    mock.patch("run_sql_tests.run_spec_subprocess", side_effect=execute):
                self.assertTrue(run_test_specs([str(p) for p in specs], "http://localhost:1", 1, False, 2))
                self.assertNotIn("MEMCP_TEST_SCAN_DEBUGGING_MANAGED", os.environ)
            self.assertCountEqual(active, [str(p) for p in specs])
            self.assertFalse(flag)
            self.assertEqual(requests_seen, [
                b'(settings "ScanDebugging")', b'(settings "ScanDebugging" true)',
                b'(settings "ScanDebugging")', b'(settings "ScanDebugging" false)',
            ])

    def test_exception_restores_the_original_setting_and_owner(self):
        replies = iter(["false", "true", "true", "true"])
        with mock.patch.dict(os.environ, {"MEMCP_TEST_SCAN_DEBUGGING_MANAGED": "parent"}), \
                mock.patch("run_sql_tests.requests.post", side_effect=lambda *_a, **_k:
                           SimpleNamespace(text=next(replies), raise_for_status=lambda: None)) as request:
            with self.assertRaisesRegex(RuntimeError, "worker failed"):
                with scan_debugging_cluster("http://localhost:1"):
                    raise RuntimeError("worker failed")
            self.assertEqual(os.environ["MEMCP_TEST_SCAN_DEBUGGING_MANAGED"], "parent")
            self.assertEqual(request.call_args.kwargs["data"], b'(settings "ScanDebugging" false)')

    def test_preexisting_enabled_diagnostics_are_not_disabled(self):
        with mock.patch("run_sql_tests.requests.post", return_value=
                        SimpleNamespace(text="true", raise_for_status=lambda: None)) as request:
            with scan_debugging_cluster("http://localhost:1"):
                pass
        self.assertEqual([call.kwargs["data"] for call in request.call_args_list],
                         [b'(settings "ScanDebugging")'] * 2)

    def test_cluster_metadata_rejects_string_booleans(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "wrong.yaml"
            path.write_text('metadata: {scan_debugging: "true"}\n')
            with self.assertRaisesRegex(ValueError, "must be boolean"):
                suite_scan_debugging(str(path))

    def test_cluster_rejects_worker_toggles_and_unisolated_global_writes(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "unsafe.yaml"
            for key, isolated in (("ScanDebugging", True), ("ShardSize", False)):
                path.write_text(
                    f"metadata: {{scan_debugging: true, isolated: {str(isolated).lower()}}}\n"
                    f"test_cases: [{{scm: '(settings \"{key}\" 32)'}}]\n"
                )
                with self.subTest(key=key), self.assertRaises(ValueError):
                    suite_scan_debugging(str(path))

    def test_all_declared_clusters_are_schedulable_and_restarts_remain_exclusive(self):
        root = Path(__file__).resolve().parents[1]
        declared = []
        for path in (root / "tests").rglob("*.yaml"):
            if "scan_debugging: true" in path.read_text():
                self.assertTrue(suite_scan_debugging(str(path)), str(path))
                declared.append(path)
        self.assertGreaterEqual(len(declared), 2)
        restart = root / "tests/execution/operators/range-scan-coverage.yaml"
        self.assertFalse(suite_scan_debugging(str(restart)))
        self.assertEqual(suite_execution_mode(str(restart)), "exclusive")

    def test_global_scan_log_resets_require_exclusive_scheduling(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "reset.yaml"
            for sql in ("TRUNCATE TABLE `system_statistic`.`scans`",
                        "truncate system_statistic.scans"):
                path.write_text("metadata: {scan_debugging: true}\n"
                                f"test_cases: [{{sql: '{sql}'}}]\n")
                with self.subTest(sql=sql), self.assertRaisesRegex(ValueError, "scan-log resets"):
                    suite_scan_debugging(str(path))
            path.write_text("metadata: {scan_debugging: true, isolated: true}\n"
                            "test_cases: [{sql: 'TRUNCATE TABLE system_statistic.scans'}]\n")
            self.assertTrue(suite_scan_debugging(str(path)))
            self.assertEqual(suite_execution_mode(str(path)), "exclusive")
        acl = Path(__file__).resolve().parents[1] / "tests/planner/subqueries/acl-boolean-membership-scaling.yaml"
        self.assertTrue(suite_scan_debugging(str(acl)))
        self.assertEqual(suite_execution_mode(str(acl)), "exclusive")

    def test_global_shard_setting_still_requires_exclusive_scheduling(self):
        path = Path(__file__).resolve().parents[1] / "tests/planner/aggregates/group-stage-corners.yaml"
        self.assertTrue(suite_scan_debugging(str(path)))
        self.assertEqual(suite_execution_mode(str(path)), "exclusive")




class SQLGroupContractTest(unittest.TestCase):
    def test_ordinary_groups_cover_odd_counts_in_discovery_order(self):
        weights = {"z": 0, "b": 0, "restart": 1, "m": 0, "a": 0, "c": 0}
        groups = [select_sql_group(weights, group) for group in SQL_ORDINARY_GROUPS]
        self.assertEqual(groups, [["z", "a", "c"], ["b", "m"]])
        self.assertCountEqual(sum(groups, []), select_sql_group(weights, "ordinary"))
        for key, paths in zip(SQL_ORDINARY_GROUPS, groups):
            self.assertEqual(select_sql_group(dict(reversed(list(weights.items()))), key), paths[::-1])

    def test_whole_suites_are_selected_once_in_discovery_order(self):
        weights = {"plain": 0, "b": 1, "z": 4, "a": 1, "short": 0, "c": 2, "d": 1}
        self.assertEqual(select_sql_group(weights, ""), list(weights))
        self.assertEqual(select_sql_group(weights, "ordinary"), ["plain", "short"])
        restarts = [select_sql_group(weights, group) for group in SQL_RESTART_GROUPS]
        self.assertCountEqual([path for paths in restarts for path in paths],
                              ["b", "z", "a", "c", "d"])
        self.assertEqual([sum(weights[path] for path in paths) for paths in restarts],
                         [4, 3, 2])
        reversed_weights = dict(reversed(list(weights.items())))
        for group, paths in zip(SQL_RESTART_GROUPS, restarts):
            self.assertEqual(paths, [path for path in weights if path in paths])
            self.assertEqual(select_sql_group(reversed_weights, group), paths[::-1])
        with self.assertRaises(ValueError):
            select_sql_group(weights, "restart-unknown")

    def test_discovery_partitions_only_the_existing_local_selection(self):
        root = Path(__file__).resolve().parents[1]
        hook = (root / "git-pre-commit").read_text()
        discovery = hook.split("if ! test_files=$(python3 - <<'PY'\n", 1)[1].split("\nPY\n", 1)[0]
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp) / "tests" / "storage" / "persistence"
            directory.mkdir(parents=True)
            for name, metadata, cases in (
                    ("plain", {}, [{"sql": "SELECT 2"}]),
                    ("ordinary", {"isolated": True}, [{"sql": "SELECT 1"}]),
                    ("shutdown", {}, [{"sql": "SHUTDOWN"}]),
                    ("sequence", {}, [{"action": "restart"}, {"action": "restart"}]),
                    ("observe", {}, [{"action": "observe_atomic_schema"}]),
                    ("cluster", {"cluster": {}}, [{"action": "restart"}]),
                    ("manual", {"ci": False}, [{"sql": "SHUTDOWN"}])):
                (directory / (name + ".yaml")).write_text(json.dumps({
                    "metadata": {"description": name, **metadata}, "test_cases": cases}))

            def selected(group):
                env = dict(os.environ, MEMCP_SQL_GROUP=group, PYTHONPATH=str(root))
                output = subprocess.check_output([sys.executable, "-c", discovery],
                                                 cwd=tmp, env=env, text=True, stderr=subprocess.PIPE)
                return [Path(path).stem for path in output.splitlines()]

            self.assertEqual(selected(""), ["observe", "ordinary", "plain", "sequence", "shutdown"])
            self.assertEqual(selected("ordinary"), ["ordinary", "plain"])
            self.assertEqual(selected("ordinary-1"), ["ordinary"])
            self.assertEqual(selected("ordinary-2"), ["plain"])
            self.assertCountEqual([path for group in SQL_ORDINARY_GROUPS for path in selected(group)],
                                  ["ordinary", "plain"])
            self.assertCountEqual([path for group in SQL_RESTART_GROUPS for path in selected(group)],
                                  ["observe", "sequence", "shutdown"])
            with self.assertRaises(subprocess.CalledProcessError):
                selected("unknown")

    def test_restart_boundaries_use_the_same_rules_as_exclusive_execution(self):
        self.assertEqual(suite_restart_weight({"test_cases": [
            {"sql": " shutdown "}, {"sql": "SELECT 'SHUTDOWN'"},
            {"action": "observe_atomic_schema"}, {"action": "restart"},
            {"action": "restart", "sql": "SHUTDOWN"}]}), 4)
        self.assertEqual(suite_restart_weight({"metadata": {"isolated": True}}), 0)

    def test_required_jobs_check_every_group_and_reject_missing_results(self):
        import yaml
        root = Path(__file__).resolve().parents[1]
        for file, key, required in (("test", "test", "sql-test"),
                                     ("jit-test", "jit-test", "jit-test")):
            jobs = yaml.safe_load((root / ".github/workflows" / (file + ".yml")).read_text())["jobs"]
            group_job = jobs[key]
            self.assertEqual(group_job["strategy"]["matrix"]["group"],
                             [*SQL_ORDINARY_GROUPS, *SQL_RESTART_GROUPS])
            self.assertFalse(group_job["strategy"]["fail-fast"])
            hook = next(step for step in group_job["steps"] if step.get("run") == "bash git-pre-commit")
            self.assertEqual(hook["env"]["MEMCP_SQL_GROUP"], "${{ matrix.group }}")
            recovery, = [step for step in group_job["steps"]
                         if step.get("name", "").startswith("Verify dump and restore compatibility")]
            self.assertEqual(recovery["if"], "matrix.group == 'ordinary-1'")
            gate = jobs["required-sql"]
            self.assertEqual(gate["name"], required)
            self.assertEqual(gate["needs"], ["changes", key])
            self.assertEqual(gate["if"], "${{ always() }}")
            step, = gate["steps"]
            self.assertEqual(step["env"]["RESULT"], "${{ needs." + key + ".result }}")
            for changes, relevant, result in itertools.product(
                    ("success", "failure"), ("true", "false", ""),
                    ("success", "failure", "cancelled", "skipped", "")):
                env = dict(os.environ, CHANGES=changes, RELEVANT=relevant, RESULT=result)
                rc = subprocess.run(["bash", "-e", "-c", step["run"]], env=env).returncode
                accepted = (changes == "success" and
                            (relevant, result) in (("true", "success"), ("false", "skipped")))
                self.assertEqual(rc == 0, accepted, (file, changes, relevant, result))


class SuiteClassificationBatchContractTest(unittest.TestCase):
    def classify(self, paths: list[Path]) -> subprocess.CompletedProcess:
        root = Path(__file__).resolve().parents[1]
        hook = (root / "git-pre-commit").read_text(encoding="utf-8")
        # Exercise the actual admission block without building or starting MemCP.
        start = hook.index("parallel_tests=()\n")
        end = hook.index('\nmax_jobs="${MEMCP_TEST_JOBS:-4}"', start)
        script = 'test_files_arr=("$@")\n' + hook[start:end] + r'''
printf 'SCHEDULED\0'
for tf in "${parallel_tests[@]}"; do printf 'parallel\0%s\0' "$tf"; done
for tf in "${sequential_tests[@]}"; do printf 'exclusive\0%s\0' "$tf"; done
for tf in "${debug_parallel_tests[@]}"; do printf 'debug_parallel\0%s\0' "$tf"; done
for tf in "${debug_sequential_tests[@]}"; do printf 'debug_exclusive\0%s\0' "$tf"; done
'''
        environment = dict(os.environ)
        with tempfile.TemporaryDirectory(prefix="classification-python-") as python_dir:
            launcher = Path(python_dir) / "python3"
            launcher.write_text("#!/bin/sh\nexec " + shlex.quote(sys.executable) + ' "$@"\n', encoding="utf-8")
            launcher.chmod(0o755)
            environment["PATH"] = python_dir + os.pathsep + environment.get("PATH", "")
            return subprocess.run(
                ["bash", "-c", script, "classification-contract", *map(str, paths)],
                cwd=root, env=environment, capture_output=True, timeout=20,
            )

    def write_suite(self, directory: Path, name: str, metadata: dict,
                    cases: list[dict] | None = None) -> Path:
        path = directory / name
        path.write_text(json.dumps({"metadata": metadata, "test_cases": cases or []}), encoding="utf-8")
        return path

    def test_each_selection_reads_one_current_suite(self):
        import yaml
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            path = self.write_suite(root, "same.yaml", {"scan_debugging": True})
            with mock.patch("run_sql_tests.yaml.safe_load", wraps=yaml.safe_load) as parse:
                self.assertEqual(suite_schedule(str(path)), ("parallel", True))
                self.assertEqual(parse.call_count, 1)
                self.write_suite(root, "same.yaml", {}, [{"action": "restart"}])
                self.assertEqual(suite_schedule(str(path)), ("exclusive", False))
                self.assertEqual(parse.call_count, 2)

    def test_only_selected_suites_request_server_ports(self):
        import yaml
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cluster = str(self.write_suite(root, "cluster.yaml",
                {"cluster": True, "requires_mysql": True, "requires_tds": True}))
            mysql = str(self.write_suite(root, "mysql.yaml", {"requires_mysql": True}))
            tds = str(self.write_suite(root, "tds.yaml", {"requires_tds": True}))
            ordinary = str(self.write_suite(root, "ordinary.yaml", {}))
            with mock.patch("run_sql_tests.yaml.safe_load", wraps=yaml.safe_load) as parse:
                self.assertEqual(ordinary_suite_inputs([ordinary, cluster, tds]),
                                 ([ordinary, tds], False, True))
                self.assertEqual(parse.call_count, 3)
            self.assertEqual(ordinary_suite_inputs([cluster]), ([], False, False))
            self.assertEqual(ordinary_suite_inputs([mysql]), ([mysql], True, False))
            self.assertEqual(ordinary_suite_inputs([tds, mysql]), ([tds, mysql], True, True))

    def test_batch_preserves_order_and_spaced_paths_in_all_four_phases(self):
        with tempfile.TemporaryDirectory(prefix="classification paths ") as tmp:
            root = Path(tmp)
            paths = [
                self.write_suite(root, "z shared.yaml", {}),
                self.write_suite(root, "isolated.yaml", {"isolated": True}),
                self.write_suite(root, "z debug.yaml", {"scan_debugging": True}),
                self.write_suite(root, "a shared.yaml", {}),
                self.write_suite(root, "restart.yaml", {}, [{"name": "restart", "sql": "SHUTDOWN"}]),
                self.write_suite(root, "debug exclusive.yaml", {"isolated": True, "scan_debugging": True}),
                self.write_suite(root, "mysql.yaml", {"requires_mysql": True}),
                self.write_suite(root, "tds.yaml", {"requires_tds": True}),
                self.write_suite(root, "a debug.yaml", {"scan_debugging": True}),
            ]
            result = self.classify(paths)
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            fields = result.stdout.decode().split("\0")
            self.assertEqual(fields[0], "SCHEDULED")
            self.assertEqual(fields[-1], "")
            actual = list(zip(fields[1:-1:2], fields[2:-1:2]))
            self.assertEqual(actual, [
                ("parallel", str(paths[0])), ("parallel", str(paths[3])),
                ("exclusive", str(paths[1])), ("exclusive", str(paths[4])),
                ("exclusive", str(paths[6])), ("exclusive", str(paths[7])),
                ("debug_parallel", str(paths[2])), ("debug_parallel", str(paths[8])),
                ("debug_exclusive", str(paths[5])),
            ])

    def test_invalid_later_metadata_rejects_the_entire_batch_before_scheduling(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            first = self.write_suite(root, "valid first.yaml", {})
            invalid = self.write_suite(root, "invalid later.yaml", {"scan_debugging": "yes"})
            result = self.classify([first, invalid])
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, b"")
            self.assertIn("metadata.scan_debugging must be boolean", result.stderr.decode())

    def test_debug_restart_conflict_keeps_the_existing_validation_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            first = self.write_suite(root, "valid debug.yaml", {"scan_debugging": True})
            invalid = self.write_suite(root, "debug restart.yaml", {"scan_debugging": True},
                                       [{"name": "restart", "action": "restart"}])
            result = self.classify([first, invalid])
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, b"")
            self.assertIn("scan-diagnostics clusters cannot restart the server", result.stderr.decode())

    def test_empty_classification_has_no_phantom_path_or_phase(self):
        result = self.classify([])
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        self.assertEqual(result.stdout, b"SCHEDULED\0")


class PerfRegressionWaiverContractTest(unittest.TestCase):
    def test_parses_one_waiver_with_reason(self) -> None:
        waivers = parse_perf_regression_waivers(
            "Fix the thing\n\n"
            "Perf-Regression-Accepted: tests/performance/foo.yaml::Slow case | "
            "correlated plan is required for correctness here\n"
        )
        self.assertEqual(
            waivers,
            {"tests/performance/foo.yaml::Slow case": "correlated plan is required for correctness here"},
        )

    def test_parses_multiple_waivers_across_commits(self) -> None:
        # git log --format=%B concatenates one PR's commit bodies like this.
        waivers = parse_perf_regression_waivers(
            "commit one\n\nPerf-Regression-Accepted: a.yaml::A | reason a\n\n"
            "commit two\n\nPerf-Regression-Accepted: b.yaml::B | reason b\n"
        )
        self.assertEqual(waivers, {"a.yaml::A": "reason a", "b.yaml::B": "reason b"})

    def test_reason_is_optional(self) -> None:
        waivers = parse_perf_regression_waivers("Perf-Regression-Accepted: a.yaml::A\n")
        self.assertEqual(waivers, {"a.yaml::A": ""})

    def test_ignores_unrelated_commit_text(self) -> None:
        self.assertEqual(parse_perf_regression_waivers("just a normal commit message\n"), {})
        self.assertEqual(parse_perf_regression_waivers(""), {})
        self.assertEqual(parse_perf_regression_waivers(None), {})

    def test_key_matching_is_exact_no_prefix_or_glob(self) -> None:
        waivers = parse_perf_regression_waivers(
            "Perf-Regression-Accepted: a.yaml::Exact case | ok\n"
        )
        self.assertIn("a.yaml::Exact case", waivers)
        self.assertNotIn("a.yaml::Exact case (extended)", waivers)
        self.assertNotIn("a.yaml::Exact", waivers)

    def test_load_from_file_env_var(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            waivers_file = Path(tmp) / "waivers.txt"
            waivers_file.write_text("Perf-Regression-Accepted: a.yaml::A | ok\n")
            with mock.patch.dict(os.environ, {"PERF_REGRESSION_WAIVERS_FILE": str(waivers_file)}):
                self.assertEqual(load_perf_regression_waivers(), {"a.yaml::A": "ok"})

    def test_load_is_empty_without_env_var_or_missing_file(self) -> None:
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("PERF_REGRESSION_WAIVERS_FILE", None)
            self.assertEqual(load_perf_regression_waivers(), {})
        with mock.patch.dict(os.environ, {"PERF_REGRESSION_WAIVERS_FILE": "/nonexistent/path"}):
            self.assertEqual(load_perf_regression_waivers(), {})

    def test_waived_case_passes_through_and_is_recorded(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.perf_regression_waivers = {"?::SCM must be measured": "known, accepted"}
        response = SimpleNamespace(status_code=200, text="true", headers={})
        clock = itertools.count(0, 1_000_000)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post", return_value=response):
            result = runner.run_test_case({
                "name": "SCM must be measured", "scm": "true", "threshold_ms": 0.01,
                "repetitions": 2, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertTrue(result)
        self.assertEqual(len(runner.waived_regressions), 1)
        self.assertEqual(runner.waived_regressions[0][0], "SCM must be measured")
        self.assertEqual(runner.waived_regressions[0][2], "known, accepted")

    def test_unrelated_waiver_does_not_cover_a_different_case(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        runner.perf_regression_waivers = {"?::Some other case": "known, accepted"}
        response = SimpleNamespace(status_code=200, text="true", headers={})
        clock = itertools.count(0, 1_000_000)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post", return_value=response):
            result = runner.run_test_case({
                "name": "SCM must be measured", "scm": "true", "threshold_ms": 0.01,
                "repetitions": 2, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(runner.waived_regressions, [])

    def test_waived_case_covers_a_query_killed_by_the_server(self) -> None:
        # A regression severe enough to trip the server's own long-running-query
        # guard never produces an HTTP response at all -- it never reaches the
        # elapsed_ms > threshold_ms check, it lands on the separate "No response"
        # path. A matching waiver must cover that path too.
        runner = SQLTestRunner("http://localhost:1")
        runner.perf_regression_waivers = {"?::SCM must be measured": "known, accepted"}
        clock = itertools.count(0, 1_000_000)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post",
                           side_effect=requests.RequestException("simulated kill")):
            result = runner.run_test_case({
                "name": "SCM must be measured", "scm": "true", "threshold_ms": 0.01,
                "repetitions": 2, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertTrue(result)
        self.assertEqual(len(runner.waived_regressions), 1)
        self.assertEqual(runner.waived_regressions[0][0], "SCM must be measured")
        self.assertEqual(runner.waived_regressions[0][2], "known, accepted")

    def test_unwaived_no_response_still_fails(self) -> None:
        runner = SQLTestRunner("http://localhost:1")
        clock = itertools.count(0, 1_000_000)
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", ""), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post",
                           side_effect=requests.RequestException("simulated kill")):
            result = runner.run_test_case({
                "name": "SCM must be measured", "scm": "true", "threshold_ms": 0.01,
                "repetitions": 2, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(runner.waived_regressions, [])


class PerformanceFixtureContractTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.base, self.candidate = self.root / "base", self.root / "candidate"
        for tree in (self.base, self.candidate):
            tree.mkdir()
            (tree / "memcp").write_bytes(b"fake binary " + tree.name.encode())
        directory = self.candidate / "tests/performance"
        directory.mkdir(parents=True)
        self.suites = []
        for name in ("cold", "later"):
            path = directory / (name + ".yaml")
            path.write_text(json.dumps({
                "metadata": {"isolated": True, "restart_after_setup": True},
                "setup": ["CREATE TABLE fixture (id int)"],
                "test_cases": [{"name": name, "sql": "SELECT 1", "threshold_ms": 1000,
                                "warmup": 0, "timing_samples": 1, "expect": {"rows": 1}}],
            }))
            self.suites.append(str(path))
        self.seed = self.root / "seed.json"
        self.seed.write_text(json.dumps({"schema_version": 1, "default_rows": 1000, "rows": {}}))
        self.output = self.root / "result.json"
        self.calls = []
        self.durations = lambda suite, role, index: 100
        self.mutate = lambda result, index: None
        self.exit_code = 0
        self.preparations = []
        self.prepare_exit_code = 0

    def subprocess(self, command, *, cwd, env, stdout, stderr):
        suite = command[3]
        role = "A" if Path(env["MEMCP_TEST_WORKTREE"]) == self.base else "B"
        data = Path(env["MEMCP_TEST_DATA_DIR"])
        self.assertTrue(data.is_dir())
        if env.get("PERF_FIXTURE_STAGE") == "prepare":
            self.assertEqual(role, "A")
            self.assertEqual(list(data.iterdir()), [])
            self.preparations.append(str(data))
            (data / "prepared-payload").write_text("original data")
            (data / ".memcp-perf-prepared.json").write_text('{"schema_version": 1, "writer": "A"}')
            return SimpleNamespace(returncode=self.prepare_exit_code)
        if env.get("PERF_FIXTURE_STAGE") == "measure":
            self.assertEqual((data / "prepared-payload").read_text(), "original data")
            self.assertFalse((data / ".grp:previous-trial").exists())
            (data / ".grp:previous-trial").write_text("derived group state")
            # A/B and later repetitions must not observe another trial's writes.
            (data / "prepared-payload").write_text("mutated")
            self.assertTrue((data / ".memcp-perf-prepared.json").is_file())
        else:
            self.assertEqual(list(data.iterdir()), [])
        self.assertNotIn(str(data), [call[2] for call in self.calls])
        (data / "mutated-fixture").write_text("each invocation changes its fixture")
        self.assertEqual(env["PERF_AB_MODE"], "record")
        self.assertEqual(env["PERF_FIXTURE_TRIAL"], "1")
        self.assertIn("--fail-fast", command)
        self.assertNotIn("--connect-only", command)
        spec = json.loads(Path(suite).read_text())
        self.assertTrue(spec["metadata"]["restart_after_setup"])
        self.assertEqual(spec["test_cases"][0]["warmup"], 0)
        self.assertEqual(spec["test_cases"][0]["timing_samples"], 1)
        self.calls.append((Path(suite).stem, role, str(data)))
        result = {"schema_version": 1}
        for key, case in performance_fixture_cases(suite).items():
            duration = self.durations(Path(suite).stem, role, len(self.calls))
            result[key] = {"time_ms": duration, "time_per_repetition_ms": duration,
                           "rows": 1000, "repetitions": 1, "warmup": 0,
                           "max_regression_pct": 20.0, "samples_ns": [int(duration * 1_000_000)],
                           "workload_sha256": performance_case_fingerprint(case, spec["setup"], None)}
        self.mutate(result, len(self.calls))
        Path(env["PERF_BASELINE_FILE"]).write_text(json.dumps(result))
        stdout.write("QUERY_TIME raw preserved\n")
        return SimpleNamespace(returncode=self.exit_code)

    def run_experiment(self):
        with mock.patch("run_sql_tests.PERF_BASELINE_FILE", str(self.output)), \
                mock.patch("run_sql_tests.PERF_BASELINE_SEED", str(self.seed)), \
                mock.patch("run_sql_tests.PERF_AB_JITTER_MS", 50), \
                mock.patch("run_sql_tests.run_performance_process", side_effect=self.subprocess), \
                redirect_stdout(io.StringIO()):
            return run_performance_ab(self.base, self.candidate, self.suites)

    def test_identical_execution_reports_variation_without_false_patch_regression(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        self.durations = lambda suite, role, index: 200 if role == "B" else 100
        self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 4)
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["status"], "identical_execution")
        self.assertNotIn("absolute_budget_ms", result)

    def test_cpu_profiles_have_separate_paths_for_each_fixture(self):
        original = self.subprocess
        profiles = []

        def measure(command, **kwargs):
            profiles.append(kwargs["env"]["MEMCP_CPU_PROFILE_FILE"])
            return original(command, **kwargs)

        self.subprocess = measure
        with mock.patch.dict(os.environ, {"MEMCP_CPU_PROFILE": "1"}):
            self.assertTrue(self.run_experiment())
        self.assertEqual(len(profiles), 4)
        self.assertEqual(len(set(profiles)), 4)
        self.assertTrue(all(Path(path).parent == self.output.with_suffix(".trials") for path in profiles))

    def test_identical_execution_does_not_add_an_unscaled_nominal_target_gate(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        self.durations = lambda suite, role, index: 1001 if role == "B" else 100
        self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 4)

    def test_ci_nominal_one_ms_target_does_not_trigger_identical_execution_reimports(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        path = Path(self.suites[0])
        spec = json.loads(path.read_text())
        spec["test_cases"][0]["threshold_ms"] = 1
        path.write_text(json.dumps(spec))
        self.durations = lambda suite, role, index: 1.271 if role == "B" else 1.270
        self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 4)
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["a_samples_ms"], [1.270])
        self.assertEqual(result["b_samples_ms"], [1.271])

    def test_nominal_target_is_not_an_absolute_gate_for_changed_binaries_either(self):
        self.durations = lambda suite, role, index: 1001
        self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 4)

    def test_identical_execution_does_not_waive_child_failures(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        self.exit_code = 1
        with self.assertRaisesRegex(RuntimeError, "fixture failed"):
            self.run_experiment()
        self.assertEqual(len(self.calls), 1)

    def test_identical_execution_query_error_cannot_claim_new_support(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        self.mutate = self.fail_baseline
        self.assertFalse(self.run_experiment())
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["status"], "identical_execution_failure")
        self.assertEqual(result["fixture_trials"], 7)

    def test_changed_scheme_code_prevents_identical_execution_shortcut(self):
        (self.candidate / "memcp").write_bytes((self.base / "memcp").read_bytes())
        for tree in (self.base, self.candidate):
            (tree / "lib").mkdir()
            (tree / "lib/main.scm").write_text(tree.name)
        self.durations = lambda suite, role, index: 200 if role == "B" else 100
        self.assertFalse(self.run_experiment())
        self.assertEqual(len(self.calls), 28)

    def test_shards_cover_each_suite_once_and_reject_invalid_indices(self):
        paths = [Path(f"suite-{index}") for index in range(13)]
        for count in (4, 6, 7):
            with self.subTest(count=count):
                assigned = []
                for index in range(count):
                    with mock.patch.dict(os.environ, {"PERF_SHARD_INDEX": str(index), "PERF_SHARD_COUNT": str(count)}):
                        assigned.extend(performance_shard_paths(paths))
                self.assertCountEqual(assigned, paths)
        for index, count in (("4", "4"), ("-1", "4"), ("0", "0")):
            with mock.patch.dict(os.environ, {"PERF_SHARD_INDEX": index, "PERF_SHARD_COUNT": count}), self.assertRaises(ValueError):
                performance_shard_paths(paths)

    def enable_reuse(self):
        for suite in self.suites:
            path = Path(suite)
            spec = json.loads(path.read_text())
            spec["metadata"]["reuse_fixture"] = True
            spec["setup"] = [{"sql": "CREATE TABLE fixture (id int) ENGINE=sloppy"}]
            path.write_text(json.dumps(spec))

    def test_heavy_suites_are_isolated_without_losing_any_case_or_runner(self):
        paths = []
        for index in range(14):
            path = self.root / f"weighted-{index:02d}.yaml"
            path.write_text(json.dumps({"metadata": {"performance_shard_weight": 64 if index < 2 else 1}}))
            paths.append(path)
        for count, expected_sizes in ((4, [6, 6]), (6, [3, 3, 3, 3]), (7, [3, 3, 2, 2, 2])):
            with self.subTest(count=count):
                shards = []
                for index in range(count):
                    with mock.patch.dict(os.environ, {"PERF_SHARD_INDEX": str(index), "PERF_SHARD_COUNT": str(count)}):
                        shards.append(performance_shard_paths(paths))
                self.assertCountEqual([path for shard in shards for path in shard], paths)
                self.assertEqual(shards[:2], [[paths[0]], [paths[1]]])
                self.assertEqual([len(shard) for shard in shards[2:]], expected_sizes)
        for bad in (0, -1, True, 1.5, "64"):
            paths[0].write_text(json.dumps({"metadata": {"performance_shard_weight": bad}}))
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                performance_shard_paths(paths)

    def test_reused_snapshot_deduplicates_setup_and_isolates_all_trials(self):
        self.enable_reuse()
        for weight, suite in enumerate(self.suites, 1):
            path = Path(suite)
            spec = json.loads(path.read_text())
            spec["metadata"]["performance_shard_weight"] = weight
            path.write_text(json.dumps(spec))
        self.durations = lambda suite, role, index: 200 if suite == "cold" and role == "B" else 100
        self.assertFalse(self.run_experiment())
        self.assertEqual(len(self.preparations), 1)  # identical setup in both suites
        self.assertEqual(len(self.calls), 16)
        self.assertEqual("".join(r for _, r, _ in self.calls[4:]), "AB" * 6)
        self.assertTrue(all(not Path(data).exists() for data in self.preparations))
        manifest = json.loads(self.output.with_suffix(".trials").joinpath("manifest.json").read_text())
        self.assertEqual(sum(event["stage"] == "prepare" for event in manifest["fixture_events"]), 1)
        self.assertTrue(all(event["reused"] for event in manifest["fixture_events"] if event["stage"] == "clone"))

    def test_failed_preparation_never_starts_measurements_or_leaks_snapshot(self):
        self.enable_reuse()
        self.prepare_exit_code = 1
        with self.assertRaisesRegex(RuntimeError, "preparation failed"):
            self.run_experiment()
        self.assertEqual(self.calls, [])
        self.assertTrue(all(not Path(data).exists() for data in self.preparations))

    def test_reuse_rejects_volatile_tables_and_missing_restart_contract(self):
        for metadata, setup in (({"reuse_fixture": True}, []),
                                ({"reuse_fixture": True, "restart_after_setup": True},
                                 [{"sql": "CREATE TABLE t (id int) ENGINE = memory"}])):
            with self.subTest(metadata=metadata, setup=setup), self.assertRaises(ValueError):
                validate_reusable_fixture({"metadata": metadata, "setup": setup})

    def test_clean_initial_pass_does_not_repeat(self):
        self.assertTrue(self.run_experiment())
        self.assertEqual([(s, r) for s, r, _ in self.calls],
                         [("cold", "A"), ("cold", "B"), ("later", "A"), ("later", "B")])
        self.assertTrue(all(not Path(data).exists() for _, _, data in self.calls))

    def test_verification_is_after_all_suites_and_keeps_original_slow_sample(self):
        self.durations = lambda suite, role, index: 500 if index == 2 else 100
        self.assertTrue(self.run_experiment())
        self.assertEqual([(s, r) for s, r, _ in self.calls[:4]],
                         [("cold", "A"), ("cold", "B"), ("later", "A"), ("later", "B")])
        self.assertEqual("".join(r for _, r, _ in self.calls[4:]), "AB" * 6)
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["fixture_trials"], 7)
        self.assertEqual(result["b_samples_ms"], [500] + [100] * 6)
        self.assertAlmostEqual(result["threshold_ms"], 120 + 50 / 7)
        self.assertFalse(result["verification_pending"])

    def test_real_regression_fails_after_exactly_one_complete_verification(self):
        self.durations = lambda suite, role, index: 200 if suite == "cold" and role == "B" else 100
        self.assertFalse(self.run_experiment())
        self.assertEqual(len(self.calls), 16)

    def test_bad_measured_response_cannot_be_hidden_by_a_later_good_sample(self):
        for bad in (None, SimpleNamespace(status_code=200, text="Error: broken", headers={}),
                    SimpleNamespace(status_code=200, text="true\nfalse", headers={})):
            with self.subTest(bad=bad):
                runner = SQLTestRunner("http://localhost:1")
                good = SimpleNamespace(status_code=200, text="true", headers={})
                with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1"}), \
                        mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                        mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                        mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                        mock.patch("run_sql_tests.requests.post", side_effect=[bad, good]) as post, \
                        redirect_stdout(io.StringIO()):
                    result = runner.run_test_case({
                        "name": "each sample must succeed", "scm": "true", "threshold_ms": 1,
                        "timing_samples": 2, "warmup": 0, "expect": {"rows": 1},
                        "noncritical": True,
                    }, "memcp-tests")
                self.assertFalse(result)
                self.assertEqual(post.call_count, 1)
                self.assertEqual(runner.failed_critical, 1)

    def fail_baseline(self, result, index):
        if self.calls[-1][1] != "A":
            return
        for value in result.values():
            if not isinstance(value, dict):
                continue
            for field in ("time_ms", "time_per_repetition_ms", "samples_ns"):
                value.pop(field)
            value["baseline_failure"] = {"kind": "query_error", "phase": "measurement",
                                         "timeout_seconds": 10, "detail": "unsupported operator"}

    def test_baseline_query_error_requires_all_seven_candidate_fixtures(self):
        self.mutate = self.fail_baseline
        self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 28)
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["status"], "newly_supported")
        self.assertIsNone(result["time_ms"])
        self.assertEqual(len(result["baseline_failures"]), 7)
        self.assertEqual(result["b_samples_ms"], [100] * 7)

    def test_successful_baseline_trials_still_gate_regressions(self):
        self.mutate = lambda result, index: self.fail_baseline(result, index) if index == 1 else None
        self.durations = lambda suite, role, index: 200 if role == "B" else 100
        self.assertFalse(self.run_experiment())
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertEqual(result["a_samples_ms"], [100] * 6)
        self.assertEqual(result["status"], "compared")

    def test_newly_supported_candidate_must_meet_absolute_budget_every_trial(self):
        self.mutate = self.fail_baseline
        self.durations = lambda suite, role, index: 1001 if index == 2 else 100
        self.assertFalse(self.run_experiment())
        result = json.loads(self.output.read_text())[performance_case_key(self.suites[0], "cold")]
        self.assertTrue(result["recovery_budget_exceeded"])

    def test_recovery_preserves_complete_timing_group_budget(self):
        path = Path(self.suites[0])
        spec = json.loads(path.read_text())
        first = spec["test_cases"][0]
        first.update(timing_aggregation="total", timing_group="cold and warm")
        spec["test_cases"].append(dict(first, name="warm"))
        path.write_text(json.dumps(spec))
        def mutate(result, index):
            self.fail_baseline(result, index)
            for key, value in result.items():
                if not isinstance(value, dict) or "cold.yaml" not in key:
                    continue
                value.update(timing_aggregation="total", timing_group="cold and warm")
                if "baseline_failure" not in value:
                    duration = 1500 if key.endswith("::cold") else 100
                    value.update(time_ms=duration, time_per_repetition_ms=duration,
                                 samples_ns=[duration * 1_000_000])
        self.mutate = mutate
        self.assertTrue(self.run_experiment())
        result = json.loads(self.output.read_text())
        group = next(value for key, value in result.items() if "timing group:" in key)
        self.assertEqual(group["candidate_ms"], 1600)
        self.assertEqual(group["recovery_budget_ms"], 2000)

    def test_baseline_failure_artifact_requires_original_workload(self):
        def mutate(result, index):
            self.fail_baseline(result, index)
            if index == 1:
                next(value for value in result.values() if isinstance(value, dict))["workload_sha256"] = "tampered"
        self.mutate = mutate
        with self.assertRaisesRegex(ValueError, "baseline failure workload differs"):
            self.run_experiment()

    def test_baseline_setup_error_is_not_accepted(self):
        runner = SQLTestRunner("http://localhost:1")
        error = SimpleNamespace(status_code=500, text="Error: setup failed", headers={})
        with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1", "PERF_FIXTURE_ROLE": "A"}), \
                mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                mock.patch.object(runner, "execute_sql", return_value=error), \
                redirect_stdout(io.StringIO()):
            result = runner.run_test_case({
                "name": "setup", "sql": "SELECT 1", "threshold_ms": 1000,
                "setup": [{"sql": "SET @actor=7"}], "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(runner.perf_results, {})

    def test_candidate_cannot_report_baseline_failure(self):
        def mutate(result, index):
            if index == 2:
                self.calls[-1] = ("cold", "A", self.calls[-1][2])
                self.fail_baseline(result, index)
        self.mutate = mutate
        with self.assertRaisesRegex(ValueError, "invalid baseline failure"):
            self.run_experiment()

    def test_query_failure_recording_is_baseline_only_and_rejects_wrong_results(self):
        good = SimpleNamespace(status_code=200, text="true", headers={})
        error = SimpleNamespace(status_code=500, text="Error: unsupported", headers={})
        wrong = SimpleNamespace(status_code=200, text="true\nfalse", headers={})
        for role, response, accepted in (("A", error, True), ("B", error, False),
                                         ("A", wrong, False), ("A", None, False),
                                         ("A", requests.Timeout("timeout"), True),
                                         ("B", requests.Timeout("timeout"), False)):
            with self.subTest(role=role, response=response):
                runner = SQLTestRunner("http://localhost:1")
                with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1", "PERF_FIXTURE_ROLE": role}), \
                        mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                        mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                        mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                        mock.patch("run_sql_tests.requests.post", side_effect=[response, good]) as post, \
                        redirect_stdout(io.StringIO()):
                    result = runner.run_test_case({
                        "name": "baseline support", "scm": "true", "threshold_ms": 1000,
                        "timing_samples": 2, "warmup": 0, "expect": {"rows": 1},
                    }, "memcp-tests")
                self.assertEqual(result, accepted)
                self.assertEqual(post.call_count, 1)
                if accepted:
                    entry = next(iter(runner.perf_results.values()))
                    self.assertIn("baseline_failure", entry)
                    self.assertNotIn("time_ms", entry)

    def test_execution_failure_never_enters_verification(self):
        self.exit_code = 1
        with self.assertRaisesRegex(RuntimeError, "fixture failed"):
            self.run_experiment()
        self.assertEqual(len(self.calls), 1)

    def test_missing_trusted_case_from_both_roles_is_rejected_before_execution(self):
        self.seed.write_text(json.dumps({"schema_version": 1, "rows": {
            performance_case_key(self.suites[0], "deleted"): 1000}}))
        with self.assertRaisesRegex(ValueError, "missing from both roles"):
            self.run_experiment()
        self.assertEqual(self.calls, [])

    def test_changed_rows_or_hash_or_sample_count_fail_without_verification(self):
        for field, bad in (("rows", 999), ("workload_sha256", "changed"), ("repetitions", 2)):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as output_dir:
                self.output = Path(output_dir) / "result.json"
                self.calls = []
                def corrupt(result, index):
                    if index == 2:
                        result[performance_case_key(self.suites[0], "cold")][field] = bad
                self.mutate = corrupt
                with self.assertRaises(ValueError):
                    self.run_experiment()
                self.assertEqual(len(self.calls), 2)

    def test_verification_rechecks_initially_successful_sibling_cases(self):
        spec = json.loads(Path(self.suites[0]).read_text())
        spec["test_cases"].append(dict(spec["test_cases"][0], name="sibling"))
        Path(self.suites[0]).write_text(json.dumps(spec))
        self.durations = lambda suite, role, index: 500 if index == 2 else 100
        def regress_sibling(result, index):
            key = performance_case_key(self.suites[0], "sibling")
            if key in result:
                duration = 200 if index > 4 and self.calls[-1][1] == "B" else 100
                result[key].update(time_ms=duration, time_per_repetition_ms=duration,
                                   samples_ns=[duration * 1_000_000])
        self.mutate = regress_sibling
        self.assertFalse(self.run_experiment())
        summary = json.loads(self.output.read_text())
        self.assertTrue(summary[performance_case_key(self.suites[0], "cold")]["passed"])
        self.assertFalse(summary[performance_case_key(self.suites[0], "sibling")]["passed"])
        self.assertEqual(len(self.calls), 16)

    def test_missing_base_case_without_seed_override_is_rejected(self):
        path = self.base / "tests/performance/cold.yaml"
        path.parent.mkdir(parents=True)
        spec = json.loads(Path(self.suites[0]).read_text())
        spec["test_cases"].append(dict(spec["test_cases"][0], name="deleted"))
        path.write_text(json.dumps(spec))
        with self.assertRaisesRegex(ValueError, "base performance cases are missing"):
            self.run_experiment()
        self.assertEqual(self.calls, [])

    def test_sql_select_supports_declared_and_adaptive_sample_counts(self):
        path = Path(self.suites[0])
        spec = json.loads(path.read_text())
        case = spec["test_cases"][0]
        key = performance_case_key(str(path), "cold")
        for fixed, samples in ((True, 2), (False, 5)):
            with self.subTest(fixed=fixed):
                if fixed:
                    case["timing_samples"] = samples
                else:
                    case.pop("timing_samples", None)
                path.write_text(json.dumps(spec))
                result = {"schema_version": 1, key: {
                    "time_per_repetition_ms": 100, "rows": 1000,
                    "warmup": 0, "repetitions": samples, "max_regression_pct": 20,
                    "samples_ns": [100_000_000] * samples,
                    "workload_sha256": performance_case_fingerprint(case, spec["setup"], None),
                }}
                with mock.patch("run_sql_tests.PERF_REPEAT", 10):
                    self.assertEqual(validate_performance_fixture(result, str(path))[key]["repetitions"], samples)
                    for bad_count in (1, 11):
                        result[key]["repetitions"] = bad_count
                        result[key]["samples_ns"] = [100_000_000] * bad_count
                        with self.assertRaises(ValueError):
                            validate_performance_fixture(result, str(path))

    def test_wrong_warmup_result_stops_before_measuring(self):
        runner = SQLTestRunner("http://localhost:1")
        bad = SimpleNamespace(status_code=200, text="true\nfalse", headers={})
        with mock.patch.dict(os.environ, {"PERF_FIXTURE_TRIAL": "1"}), \
                mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                mock.patch("run_sql_tests.requests.post", return_value=bad) as post, \
                redirect_stdout(io.StringIO()):
            result = runner.run_test_case({
                "name": "warmup must be correct", "scm": "true", "threshold_ms": 1,
                "timing_samples": 2, "warmup": 1, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(result)
        self.assertEqual(post.call_count, 1)

    def test_incomplete_or_invalid_fixture_counts_are_rejected(self):
        for count in (True, 0, 2, 6, "7"):
            with self.subTest(count=count), self.assertRaises(ValueError):
                summarize_performance_fixtures([], count)
        with self.assertRaisesRegex(ValueError, "incomplete"):
            summarize_performance_fixtures([], 7)

    def test_existing_explicit_waiver_is_retained(self):
        key = performance_case_key(self.suites[0], "cold")
        self.durations = lambda suite, role, index: 200 if suite == "cold" and role == "B" else 100
        with mock.patch("run_sql_tests.load_perf_regression_waivers", return_value={key: "reviewed tradeoff"}):
            self.assertTrue(self.run_experiment())
        self.assertEqual(len(self.calls), 4)
        self.assertEqual(json.loads(self.output.read_text())[key]["waiver_reason"], "reviewed tradeoff")



    def test_completion_is_published_for_a_complete_regression(self):
        self.durations = lambda suite, role, index: 100 if role == "A" else 200
        self.assertFalse(self.run_experiment())
        manifest = json.loads(self.output.with_suffix(".trials").joinpath("manifest.json").read_text())
        self.assertIs(manifest["completed"], True)

    def test_fixture_error_cannot_publish_completion(self):
        self.exit_code = 1
        with self.assertRaises(RuntimeError):
            self.run_experiment()
        manifest = json.loads(self.output.with_suffix(".trials").joinpath("manifest.json").read_text())
        self.assertIs(manifest["completed"], False)


class ColdWarmTotalContractTests(unittest.TestCase):
    def test_total_keeps_the_cold_request(self):
        self.assertEqual(performance_measurement_ns([100] + [2] * 10, "total"), 120)
        self.assertEqual(performance_measurement_ns([100] + [2] * 10, "median"), 2)

    def test_total_requires_fixed_count_and_no_discarded_runs(self):
        valid = {"timing_aggregation": "total", "timing_samples": 11, "warmup": 0}
        self.assertEqual(resolve_timing_aggregation(valid), "total")
        for bad in ({"timing_aggregation": "total", "warmup": 0},
                    dict(valid, warmup=1), dict(valid, timing_samples=True),
                    dict(valid, timing_aggregation="unknown"),
                    {"timing_group": "count"}):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                resolve_timing_aggregation(bad)
        self.assertNotEqual(performance_case_fingerprint(valid),
                            performance_case_fingerprint(dict(valid, timing_samples=101)))

    @staticmethod
    def trial(role, cold, warm):
        return {"role": role, "results": {
            "tests/performance/a.yaml::" + name: {
                "time_ms": duration, "time_per_repetition_ms": duration / n,
                "timing_aggregation": "total", "timing_group": "count",
                "repetitions": n, "warmup": 0, "rows": 1000,
                "workload_sha256": name, "max_regression_pct": 20,
            } for name, duration, n in (("cold", cold, 1), ("warm", warm, 10))}}

    def test_gate_compares_whole_workload_in_both_tradeoff_directions(self):
        for cold, warm, passed in ((200, 10, True), (10, 310, True),
                                  (350, 10, True), (351, 10, False)):
            with self.subTest(cold=cold, warm=warm), \
                    mock.patch("run_sql_tests.PERF_AB_JITTER_MS", 5000), \
                    mock.patch("run_sql_tests.load_perf_regression_waivers", return_value={}):
                summary = summarize_performance_fixtures(
                    [self.trial("A", 100, 200), self.trial("B", cold, warm)], 1)
                self.assertEqual(len(summary), 1)
                result = next(iter(summary.values()))
                self.assertEqual(result["time_ms"], 300)
                self.assertEqual(result["candidate_ms"], cold + warm)
                self.assertEqual(result["threshold_ms"], 360)
                self.assertEqual(result["passed"], passed)

    def test_long_workload_keeps_one_collection_and_rejects_repeated_slowdown(self):
        # One cold call plus 1000 reuses: a single 20ms collection is retained,
        # but cannot dominate the verdict. A 21% systematic slowdown must fail.
        def workload(role, cold, warm):
            trial = self.trial(role, cold, warm)
            reused = trial["results"]["tests/performance/a.yaml::warm"]
            reused.update(repetitions=1000, time_per_repetition_ms=warm / 1000)
            return trial

        for cold, warm, passed in ((60, 1000, True), (48.4, 1210, False)):
            with self.subTest(cold=cold, warm=warm), \
                    mock.patch("run_sql_tests.load_perf_regression_waivers", return_value={}):
                result = next(iter(summarize_performance_fixtures(
                    [workload("A", 40, 1000), workload("B", cold, warm)], 1).values()))
                self.assertEqual(result["candidate_ms"], cold + warm)
                self.assertEqual(result["threshold_ms"], 1248)
                self.assertEqual(result["passed"], passed)

    def test_total_runner_records_sum_and_average_without_warmup(self):
        runner = SQLTestRunner("http://localhost:1")
        response = SimpleNamespace(status_code=200, text="true", headers={})
        clock = iter([0, 100_000_000, 100_000_000, 101_000_000, 101_000_000, 102_000_000])
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", "record"), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post, \
                redirect_stdout(io.StringIO()):
            passed = runner.run_test_case({
                "name": "cold plus two", "scm": "true", "threshold_ms": 1000,
                "timing_aggregation": "total", "timing_samples": 3,
                "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertTrue(passed)
        self.assertEqual(post.call_count, 3)
        result = next(iter(runner.perf_results.values()))
        self.assertEqual(result["time_ms"], 102)
        self.assertEqual(result["time_per_repetition_ms"], 34)

    def test_legacy_compare_cannot_gate_group_phases_independently(self):
        runner = SQLTestRunner("http://localhost:1")
        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", "compare"), \
                mock.patch("run_sql_tests.requests.post") as post, \
                redirect_stdout(io.StringIO()):
            passed = runner.run_test_case({
                "name": "cold", "scm": "true", "threshold_ms": 1000,
                "timing_group": "workload", "timing_aggregation": "total",
                "timing_samples": 1, "warmup": 0, "expect": {"rows": 1},
            }, "memcp-tests")
        self.assertFalse(passed)
        post.assert_not_called()

    def test_different_execution_counts_cannot_be_compared(self):
        candidate = self.trial("B", 100, 200)
        candidate["results"]["tests/performance/a.yaml::warm"]["repetitions"] = 20
        with self.assertRaisesRegex(ValueError, "repetition count differs"):
            summarize_performance_fixtures([self.trial("A", 100, 200), candidate], 1)

    def test_verification_takes_median_of_totals_not_individual_phases(self):
        trials = [self.trial("A", 100, 200) for _ in range(7)]
        trials += [self.trial("B", 200, 10) for _ in range(6)]
        trials.append(self.trial("B", 10000, 10))
        with mock.patch("run_sql_tests.load_perf_regression_waivers", return_value={}):
            result = next(iter(summarize_performance_fixtures(trials, 7).values()))
        self.assertEqual(result["candidate_ms"], 210)
        self.assertEqual(len(result["b_samples_ms"]), 7)
        self.assertTrue(result["passed"])


class RAMAbortOwnershipContractTest(unittest.TestCase):
    def test_connect_only_abort_never_discovers_or_kills_a_process(self):
        import run_sql_tests as runner
        with mock.patch.object(runner, "_owned_memcp_process", None), \
                mock.patch.object(runner, "ram_pressure_abort", threading.Event()), \
                mock.patch.object(runner, "find_memcp_pid") as discover, \
                mock.patch.object(runner.os, "kill") as kill, redirect_stdout(io.StringIO()):
            runner.trip_ram_abort("test")
            self.assertTrue(runner.ram_pressure_abort.is_set())
            discover.assert_not_called()
            kill.assert_not_called()

    def test_abort_kills_only_the_owned_subprocess_once(self):
        import run_sql_tests as runner
        proc = mock.Mock(pid=12345)
        with mock.patch.object(runner, "_owned_memcp_process", proc), \
                mock.patch.object(runner, "ram_pressure_abort", threading.Event()), \
                mock.patch.object(runner, "find_memcp_pid") as discover, redirect_stdout(io.StringIO()):
            runner.trip_ram_abort("test")
            runner.trip_ram_abort("repeated")
            proc.kill.assert_called_once_with()
            discover.assert_not_called()



@unittest.skipUnless(sys.platform.startswith("linux"), "POSIX process-group ownership")
class PerformanceProcessOwnershipContractTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        self.repository = Path(__file__).resolve().parents[1]

    def wait_ready(self, owner, path):
        deadline = time.monotonic() + 5
        while not path.exists():
            if owner.poll() is not None:
                self.fail("fixture owner exited before ready: " + str(owner.returncode))
            if time.monotonic() >= deadline:
                self.fail("fixture did not become ready")
            time.sleep(0.01)

    def alive(self, pid):
        try:
            # A killed orphan can await PID1 reaping, but cannot run or write.
            return Path(f"/proc/{pid}/stat").read_text().split(") ", 1)[1].split()[0] != "Z"
        except FileNotFoundError:
            return False

    def owned_tree(self, signum=None, during_spawn=False, success=False):
        # All three waiters treat existence as readiness and may immediately
        # terminate the process group. Publish only the complete PID.
        grandchild = """
import os,signal,sys,time
from pathlib import Path
signal.signal(signal.SIGINT,signal.SIG_IGN)
signal.signal(signal.SIGTERM,signal.SIG_IGN)
ready = Path(sys.argv[1])
pending = ready.with_suffix(".tmp")
pending.write_text(str(os.getpid()))
pending.replace(ready)
time.sleep(60)
"""
        fixture = """
import os,signal,subprocess,sys,time
from pathlib import Path
root=Path(sys.argv[1])
signal.signal(signal.SIGINT,signal.SIG_IGN)
signal.signal(signal.SIGTERM,signal.SIG_IGN)
(root/'group').write_text(str(os.getpgrp()))
(root/'parent').write_text(str(os.getpid()))
subprocess.Popen([sys.executable,'-c',sys.argv[2],str(root/'descendant')])
while not (root/'descendant').exists(): time.sleep(.01)
if sys.argv[3]=='success': sys.exit(0)
time.sleep(60)
"""
        owner_code = """
import os,signal,subprocess,sys,time
from pathlib import Path
import run_sql_tests as runner
root=Path(sys.argv[1])
if sys.argv[2]=='spawn':
    original=runner.subprocess.Popen
    def spawning(*args,**kwargs):
        process=original(*args,**kwargs)
        while not (root/'descendant').exists(): time.sleep(.01)
        os.kill(os.getpid(),signal.SIGTERM)
        return process
    runner.subprocess.Popen=spawning
with (root/'output').open('w') as log:
    result=runner.run_performance_process(
        [sys.executable,'-c',sys.argv[3],str(root),sys.argv[4],sys.argv[5]],
        cwd=sys.argv[6],env=os.environ.copy(),stdout=log,stderr=subprocess.STDOUT)
sys.exit(result.returncode)
"""
        owner = subprocess.Popen(
            [sys.executable, "-c", owner_code, str(self.directory),
             "spawn" if during_spawn else "normal", fixture, grandchild,
             "success" if success else "wait", str(self.repository)],
            cwd=self.repository, start_new_session=True, stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            self.wait_ready(owner, self.directory / "descendant")
            if signum is not None:
                owner.send_signal(signum)
            self.assertEqual(owner.wait(timeout=5), 0 if success else 128 + (signum or signal.SIGTERM))
            for name in ("parent", "descendant"):
                pid = int((self.directory / name).read_text())
                deadline = time.monotonic() + 2
                while self.alive(pid) and time.monotonic() < deadline:
                    time.sleep(.01)
                self.assertFalse(self.alive(pid), f"owned {name} still running after owner returned")
        finally:
            groups = [owner.pid]
            if (self.directory / "group").exists():
                groups.append(int((self.directory / "group").read_text()))
            for group in groups:
                try:
                    os.killpg(group, signal.SIGKILL)
                except ProcessLookupError:
                    pass
            owner.wait(timeout=5)

    def test_term_cleans_running_fixture_and_descendant(self):
        self.owned_tree(signal.SIGTERM)

    def test_interrupt_cleans_running_fixture_and_descendant(self):
        self.owned_tree(signal.SIGINT)

    def test_signal_during_spawn_does_not_lose_child_ownership(self):
        self.owned_tree(during_spawn=True)

    def test_successful_fixture_cannot_leave_background_descendant(self):
        self.owned_tree(success=True)

    def test_normal_nonzero_exit_is_preserved(self):
        import run_sql_tests as runner
        result = runner.run_performance_process(
            [sys.executable, "-c", "raise SystemExit(7)"], stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        self.assertEqual(result.returncode, 7)

    def test_group_leader_remains_waitable_until_group_is_retired(self):
        import run_sql_tests as runner
        original_killpg = os.killpg
        leader = []

        def retire(pid, signum):
            leader.append(pid)
            status = os.waitid(os.P_PID, pid, os.WEXITED | os.WNOWAIT | os.WNOHANG)
            self.assertIsNotNone(status, "leader must exit before group retirement")
            self.assertEqual(status.si_pid, pid)
            self.assertEqual(status.si_status, 7)
            self.assertEqual(Path(f"/proc/{pid}/stat").read_text().split(") ", 1)[1].split()[0], "Z")
            original_killpg(pid, signum)

        with mock.patch.object(runner.os, "killpg", side_effect=retire):
            result = runner.run_performance_process(
                [sys.executable, "-c", "raise SystemExit(7)"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            )
        self.assertEqual(result.returncode, 7)
        self.assertEqual(len(leader), 1)
        with self.assertRaises(ChildProcessError):
            os.waitid(os.P_PID, leader[0], os.WEXITED | os.WNOWAIT | os.WNOHANG)

    def test_group_retirement_precedes_the_only_reaping_wait(self):
        import run_sql_tests as runner
        events = []
        process = mock.Mock(pid=12345)

        def reap(**kwargs):
            events.append("reap")
            process.returncode = 7
            return 7

        process.wait.side_effect = reap
        with mock.patch.object(runner.subprocess, "Popen", return_value=process), \
                mock.patch.object(runner.os, "waitid", side_effect=lambda *_: events.append("observe")) as observe, \
                mock.patch.object(runner.os, "killpg", side_effect=lambda *_: events.append("retire")):
            result = runner.run_performance_process(["fixture"])
        self.assertEqual(events, ["observe", "retire", "reap"])
        observe.assert_called_once_with(os.P_PID, process.pid, os.WEXITED | os.WNOWAIT)
        process.wait.assert_called_once_with(timeout=5)
        process.poll.assert_not_called()
        self.assertEqual(result.returncode, 7)

    def test_first_cancellation_during_successful_cleanup_is_preserved(self):
        import run_sql_tests as runner
        process = mock.Mock(pid=12345)
        process.wait.return_value = 0
        previous = {signum: signal.getsignal(signum) for signum in (signal.SIGINT, signal.SIGTERM)}
        with mock.patch.object(runner.subprocess, "Popen", return_value=process), \
                mock.patch.object(runner.os, "waitid"), \
                mock.patch.object(runner.os, "killpg", side_effect=lambda *_: signal.raise_signal(signal.SIGTERM)):
            with self.assertRaises(SystemExit) as caught:
                runner.run_performance_process(["fixture"])
        self.assertEqual(caught.exception.code, 143)
        process.wait.assert_called_once_with(timeout=5)
        for signum, handler in previous.items():
            self.assertIs(signal.getsignal(signum), handler)

    def test_failed_wait_keeps_original_error_and_cleans_group(self):
        import run_sql_tests as runner
        process = mock.Mock(pid=12345)
        process.wait.return_value = 0
        previous = {signum: signal.getsignal(signum) for signum in (signal.SIGINT, signal.SIGTERM)}
        with mock.patch.object(runner.subprocess, "Popen", return_value=process), \
                mock.patch.object(runner.os, "waitid", side_effect=RuntimeError("fixture wait failed")), \
                mock.patch.object(runner.os, "killpg", side_effect=lambda *_: signal.raise_signal(signal.SIGTERM)) as kill:
            with self.assertRaisesRegex(RuntimeError, "fixture wait failed"):
                runner.run_performance_process(["fixture"])
        kill.assert_called_once_with(process.pid, signal.SIGKILL)
        process.wait.assert_called_once_with(timeout=5)
        for signum, handler in previous.items():
            self.assertIs(signal.getsignal(signum), handler)

    def test_workflow_entry_delivers_signals_directly_to_runner(self):
        import yaml
        for filename in ("performance.yml", "jit-performance.yml"):
            workflow = yaml.safe_load((self.repository / ".github/workflows" / filename).read_text())
            steps = [step for job in workflow["jobs"].values() for step in job.get("steps", [])
                     if step.get("name", "").startswith(("Measure ", "Profile failing "))
                     and "--perf-ab" in step.get("run", "")]
            self.assertEqual(len(steps), 2)
            for index, step in enumerate(steps):
                with self.subTest(workflow=filename, step=step["name"]):
                    workspace = self.directory / filename / str(index)
                    (workspace / "candidate").mkdir(parents=True)
                    (workspace / "base/tests/performance").mkdir(parents=True)
                    (workspace / "base/tests/performance/ci-workloads.json").write_text("{}")
                    baseline = "jit-perf-baseline" if filename.startswith("jit-") else "perf-baseline"
                    (workspace / (baseline + ".json")).write_text(json.dumps({
                        "tests/performance/case.yaml::sample": {
                            "passed": False, "verification_pending": False}}))
                    trials = workspace / (baseline + ".trials")
                    trials.mkdir()
                    (trials / "manifest.json").write_text('{"completed": true}')
                    (workspace / "bin").mkdir()
                    marker = workspace / "runner-pid"
                    # The owner reads the PID as soon as the marker exists.
                    stub = workspace / "bin/python3"
                    stub.write_text(f"#!{sys.executable}\nimport os,sys,time\nfrom pathlib import Path\n"
                                    f"if sys.argv[1]=='-': os.execv({sys.executable!r},[{sys.executable!r}]+sys.argv[1:])\n"
                                    f"ready = Path({str(marker)!r})\n"
                                    "pending = ready.with_suffix('.tmp')\n"
                                    "pending.write_text(str(os.getpid()))\n"
                                    "pending.replace(ready)\ntime.sleep(60)\n")
                    stub.chmod(0o700)
                    owner = subprocess.Popen(["bash", "-e", "-c", step["run"]], cwd=workspace,
                        env=dict(os.environ, GITHUB_WORKSPACE=str(workspace), PATH=str(workspace / "bin") + ":" + os.environ["PATH"]),
                        start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    try:
                        self.wait_ready(owner, marker)
                        self.assertEqual(int(marker.read_text()), owner.pid,
                                         "entry shell must hand signal ownership to the runner")
                        owner.terminate()
                        self.assertEqual(owner.wait(timeout=3), -signal.SIGTERM)
                    finally:
                        try:
                            os.killpg(owner.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                        owner.wait(timeout=5)


class PerformanceDiagnosticEligibilityContractTest(unittest.TestCase):
    def test_normal_profile_requires_complete_nonpending_regression(self):
        self.assert_profile_eligibility("performance.yml", "perf-baseline")

    def test_native_profile_requires_complete_nonpending_regression(self):
        self.assert_profile_eligibility("jit-performance.yml", "jit-perf-baseline")

    def assert_profile_eligibility(self, filename, baseline):
        import yaml
        repository = Path(__file__).resolve().parents[1]
        workflow = yaml.safe_load((repository / ".github/workflows" / filename).read_text())
        measurement = next(step for job in workflow["jobs"].values() for step in job.get("steps", [])
                           if step.get("name", "").startswith("Measure ")
                           and "--perf-ab" in step.get("run", ""))
        self.assertEqual(measurement.get("id"), "measure")
        step = next(step for job in workflow["jobs"].values() for step in job.get("steps", [])
                    if step.get("name", "").startswith("Profile failing "))
        self.assertEqual(step.get("if"), "${{ failure() && steps.measure.outcome == 'failure' }}")
        for completed, pending, passed, expected in (
                (False, False, False, False), (True, True, False, False),
                (True, False, False, True), (True, False, True, False)):
            with self.subTest(completed=completed, pending=pending, passed=passed):
                with tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    (root / "candidate").mkdir()
                    (root / "bin").mkdir()
                    trials = root / (baseline + ".trials")
                    trials.mkdir()
                    (trials / "manifest.json").write_text(json.dumps({"completed": completed}))
                    (root / (baseline + ".json")).write_text(json.dumps({
                        "tests/performance/case.yaml::sample": {
                            "passed": passed, "verification_pending": pending}}))
                    marker = root / "profile-started"
                    stub = root / "bin/python3"
                    stub.write_text(f"#!{sys.executable}\nimport os,sys\nfrom pathlib import Path\n"
                                    f"if sys.argv[1]=='-': os.execv({sys.executable!r},[{sys.executable!r}]+sys.argv[1:])\n"
                                    f"Path({str(marker)!r}).write_text('started')\n")
                    stub.chmod(0o700)
                    result = subprocess.run(["bash", "-e", "-c", step["run"]], cwd=root,
                        env=dict(os.environ, GITHUB_WORKSPACE=str(root), PATH=str(root / "bin")+":"+os.environ["PATH"]),
                        capture_output=True, text=True, timeout=5)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(marker.exists(), expected)


class ClusterSuiteSelectionContractTest(unittest.TestCase):
    def test_cluster_suite_skips_before_setup_or_connection(self):
        with tempfile.TemporaryDirectory() as temp:
            suite = Path(temp) / "cluster.yaml"
            suite.write_text("metadata:\n  description: cluster\n  cluster: true\n"
                             "setup:\n  - sql: CREATE TABLE must_not_execute(id INT)\n"
                             "test_cases:\n  - name: probe\n    sql: SELECT 1\n")
            runner = SQLTestRunner("http://localhost:1")
            with mock.patch.object(runner, "ensure_database") as database, \
                    mock.patch.object(runner, "run_setup") as setup:
                self.assertTrue(runner.prepare_test_spec(str(suite)))
                self.assertTrue(runner.run_test_spec(str(suite)))
                database.assert_not_called()
                setup.assert_not_called()

    def test_cluster_only_cli_allocates_no_server_or_calibration(self):
        from run_sql_tests import main
        with tempfile.TemporaryDirectory() as temp:
            suite = Path(temp) / "cluster.yaml"
            suite.write_text("metadata:\n  description: cluster\n  cluster: {}\n")
            with mock.patch.object(sys, "argv", ["run_sql_tests.py", str(suite)]), \
                    mock.patch("run_sql_tests.start_memcp_process") as start, \
                    mock.patch("run_sql_tests.find_free_port") as port, \
                    mock.patch("run_sql_tests.load_performance_scale") as calibration:
                main()
                start.assert_not_called()
                port.assert_not_called()
                calibration.assert_not_called()

    def test_invalid_cluster_marker_cannot_fall_through_to_local_execution(self):
        from run_sql_tests import suite_requires_cluster
        self.assertFalse(suite_requires_cluster({"cluster": False}))
        self.assertTrue(suite_requires_cluster({"cluster": True}))
        self.assertTrue(suite_requires_cluster({"cluster": {"nodes": 3}}))
        with self.assertRaises(ValueError):
            suite_requires_cluster({"cluster": "yes"})





class StepResponseContractTest(unittest.TestCase):
    def run_steps(self, steps, response, **case_options):
        runner = SQLTestRunner("http://localhost:19991")
        runner.suite_syntax = "tsql"
        with mock.patch.object(runner, "ensure_database"), \
                mock.patch.object(runner, "_record_fail", return_value=False), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post, \
                redirect_stdout(io.StringIO()):
            result = runner.run_test_case({"steps": steps, **case_options}, "memcp-tests")
        return result, post

    @staticmethod
    def response(text, status=200):
        return SimpleNamespace(status_code=status, text=text, headers={})

    def test_sql_steps_use_suite_case_and_step_dialect_precedence(self):
        for case_options, step_options, route in (
            ({}, {}, "tsql"),
            ({"syntax": "psql"}, {}, "psql"),
            ({"syntax": "psql"}, {"syntax": "mysql"}, "sql"),
            ({"syntax": "mysql"}, {"syntax": "tsql"}, "tsql"),
            ({"syntax": None}, {"syntax": None}, "tsql"),
        ):
            for background in (False, True):
                with self.subTest(case=case_options, step=step_options, background=background):
                    ok, post = self.run_steps([{
                        "sql": "SELECT 1 AS value", "session_id": "step-session",
                        "background": background, **step_options,
                        "expect": {"rows": 1, "data": [{"value": 1}]},
                    }], self.response('{"value":1}'), **case_options)
                    self.assertTrue(ok)
                    self.assertEqual(post.call_args.args[0], f"http://localhost:19991/{route}/memcp-tests")
                    self.assertEqual(post.call_args.kwargs["headers"]["X-Session-Id"], "step-session")

    def test_steps_inherit_case_session_and_preserve_explicit_override(self):
        for operation, query in (("sql", "SELECT 1 AS value"), ("scm", "true")):
            for background in (False, True):
                for options, wanted in (({}, "case-session"),
                                        ({"session_id": None}, "case-session"),
                                        ({"session_id": "step-session"}, "step-session")):
                    with self.subTest(operation=operation, background=background, options=options):
                        ok, post = self.run_steps([{
                            operation: query, "background": background, **options,
                            "expect": {"rows": 1, "data": [{"value": 1}]},
                        }], self.response('{"value":1}'), session_id="case-session")
                        self.assertTrue(ok)
                        self.assertEqual(post.call_args.kwargs["headers"]["X-Session-Id"], wanted)

    def test_step_assertions_validate_values_and_protocol_completions(self):
        cases = (
            ({"rows": 1, "data": [{"value": 7}]}, '{"value":7}', True),
            ({"rows": 1, "data": [{"value": 7}]}, '{"value":8}', False),
            ({"result": True}, "true", True),
            ({"result": True}, "false", False),
            ({"result": True}, "1", False),
            ({"affected_rows": 2}, '{"affected_rows":2}', True),
            ({"affected_rows": 2}, '{"affected_rows":1}', False),
            ({"result_contains": "wanted"}, '"other"', False),
            ({"contains": ["wanted"], "not_contains": "other"}, '{"value":"wanted"}', True),
            ({"contains": "wanted"}, '{"value":"other"}', False),
            ({"not_contains": "other"}, '{"value":"other"}', False),
        )
        for background in (False, True):
            for expect, text, wanted in cases:
                with self.subTest(background=background, expect=expect, text=text):
                    ok, _ = self.run_steps([{
                        "scm": "true", "background": background, "expect": expect,
                    }], self.response(text))
                    self.assertEqual(ok, wanted)

    def test_unasserted_errors_and_missing_responses_do_not_pass(self):
        for background in (False, True):
            for response in (None, self.response("Error: failed"), self.response("failed", 500)):
                with self.subTest(background=background, response=response):
                    ok, _ = self.run_steps([{"scm": "true", "background": background}], response)
                    self.assertFalse(ok)

    def test_expected_error_checks_message_and_requires_a_response(self):
        expect = {"error": True, "contains": "wanted", "not_contains": "forbidden"}
        for background in (False, True):
            for response, wanted in (
                (self.response("Error: wanted", 500), True),
                (self.response("Error: other", 500), False),
                (self.response("Error: wanted forbidden", 500), False),
                (self.response("true"), False),
                (None, False),
            ):
                with self.subTest(background=background, response=response):
                    ok, _ = self.run_steps([{
                        "scm": "true", "background": background, "expect": expect,
                    }], response)
                    self.assertEqual(ok, wanted)

    def test_explicit_interrupted_step_retains_its_contract(self):
        for background in (False, True):
            with self.subTest(background=background):
                ok, _ = self.run_steps([{
                    "scm": "true", "background": background,
                    "expect": {"interrupted_ok": True},
                }], None)
                self.assertTrue(ok)

    def test_step_transport_exceptions_require_explicit_interruption(self):
        for background in (False, True):
            for interrupted in (False, True):
                with self.subTest(background=background, interrupted=interrupted):
                    runner = SQLTestRunner("http://localhost:19991")
                    with mock.patch("run_sql_tests.requests.post", side_effect=requests.ConnectionError("lost reply")), \
                            mock.patch.object(runner, "_record_fail", return_value=False), \
                            redirect_stdout(io.StringIO()):
                        self.assertEqual(runner.run_test_case({"steps": [{
                            "scm": "true", "background": background,
                            "expect": {"interrupted_ok": interrupted},
                        }]}, "memcp-tests"), interrupted)

    def test_background_worker_must_finish_even_without_explicit_wait(self):
        runner = SQLTestRunner("http://localhost:19991")
        worker = mock.Mock()
        worker.is_alive.return_value = True
        with mock.patch("run_sql_tests.threading.Thread", return_value=worker), \
                mock.patch.object(runner, "_record_fail", return_value=False), \
                redirect_stdout(io.StringIO()):
            self.assertFalse(runner.run_test_case({"steps": [{
                "sql": "SELECT 1", "background": True,
            }]}, "memcp-tests"))
        worker.join.assert_called_once_with(timeout=60)


class HookSuiteArtifactContractTest(unittest.TestCase):
    def setUp(self):
        self.hook = (Path(__file__).resolve().parents[1] / "git-pre-commit").read_text()

    def function(self, name):
        match = re.search(r"^([ \t]*)" + re.escape(name) + r"\(\) \{\n", self.hook, re.M)
        self.assertIsNotNone(match, name)
        end = self.hook.index("\n" + match[1] + "}\n", match.end()) + len(match[1]) + 3
        return self.hook[match.start():end]

    def optional_artifact_setup(self):
        marker = "declare -A suite_artifact_paths=()"
        if marker not in self.hook:
            return ""
        start = self.hook.index(marker)
        return self.hook[start:self.hook.index('lockfile="/tmp/memcp-print.lock"', start)]

    def collection(self):
        marker = "print_scm_coverage_report\nstop_supervisor\n\n"
        start = self.hook.index(marker) + len(marker)
        return self.hook[start:self.hook.index("# Generate coverage report", start)]

    def fail_fast_loop(self):
        marker = 'if [ "$fail_fast_mode" -eq 1 ]; then\n  for idx in'
        start = self.hook.index(marker)
        return self.hook[start:self.hook.index("\nelse\n  run_phase() {", start)] + "\nfi\n"

    def run_owner(self, directory, *, fail_fast, fail_delay, pass_delay):
        failed = "tests/planner/core/shared-name.yaml"
        skipped = "tests/performance/shared-name.yaml"
        setup = "\n".join((
            "tmpdir=" + shlex.quote(str(directory)),
            "test_files_arr=(" + shlex.quote(failed) + " " + shlex.quote(skipped) + ")",
            "fail_suite=" + shlex.quote(failed),
            "pass_suite=" + shlex.quote(skipped),
            "fail_delay=" + shlex.quote(str(fail_delay)),
            "pass_delay=" + shlex.quote(str(pass_delay)),
            "fail_fast_mode=" + ("1" if fail_fast else "0"),
            "active_pids=(); max_jobs=2; test_port=1; supervisor_pid=1",
            'supervisor_generation_file="$tmpdir/generation"; lockfile="$tmpdir/print.lock"',
            'all_passed=true; failed_files=""',
            self.optional_artifact_setup(),
            'wait_for_sql_ready() { return 0; }',
            r'''python3() {
  case "$3" in
    "$fail_suite")
      sleep "$fail_delay"
      printf 'distinct failing worker: %s\n' "$3"
      return 7
      ;;
    "$pass_suite")
      sleep "$pass_delay"
      printf 'distinct skipped performance worker: %s; 0/0 tests\n' "$3"
      return 0
      ;;
    *) return 99 ;;
  esac
}''',
            self.function("run_one"),
            self.function("run_phase"),
        ))
        if fail_fast:
            schedule = self.fail_fast_loop()
        else:
            schedule = 'parallel_tests=("${test_files_arr[@]}"); sequential_tests=()\nrun_phase parallel_tests sequential_tests\n'
        result = subprocess.run(
            ["bash", "-c", setup + "\n" + schedule + self.collection()
             + '\nprintf "FINAL:%s:%s\\n" "$all_passed" "$failed_files"\n'],
            capture_output=True, text=True, timeout=5,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        starts = dict(
            (suite, Path(output)) for suite, output in re.findall(
                r"^▶ START suite: (.+) \(output: (.+)\)$", result.stdout, re.M,
            )
        )
        files = {
            str(path): path.read_text()
            for path in directory.iterdir()
            if path.suffix in (".out", ".status")
        }
        finals = re.findall(r"^FINAL:.*$", result.stdout, re.M)
        observed = {
            "starts": {suite: str(path) for suite, path in starts.items()},
            "files": files, "finals": finals, "stdout": result.stdout,
        }
        return failed, skipped, starts, observed

    def test_same_basename_parallel_workers_keep_outcomes_in_both_completion_orders(self):
        for fail_delay, pass_delay in ((0.08, 0), (0, 0.08)):
            with self.subTest(fail_delay=fail_delay), tempfile.TemporaryDirectory() as name:
                directory = Path(name)
                failed, skipped, starts, observed = self.run_owner(
                    directory, fail_fast=False,
                    fail_delay=fail_delay, pass_delay=pass_delay,
                )
                self.assertEqual(set(starts), {failed, skipped}, observed)
                self.assertEqual(observed["finals"], ["FINAL:false: " + failed], observed)
                self.assertIn("===== " + failed + " =====", observed["stdout"])
                self.assertNotIn("===== " + skipped + " =====", observed["stdout"])
                self.assertNotEqual(starts[failed], starts[skipped], observed)
                self.assertEqual(starts[failed].with_suffix(".status").read_text().strip(),
                                 "FAIL", observed)
                self.assertEqual(starts[skipped].with_suffix(".status").read_text().strip(),
                                 "OK", observed)
                self.assertIn("distinct failing worker: " + failed,
                              starts[failed].read_text(), observed)
                self.assertIn("distinct skipped performance worker: " + skipped,
                              starts[skipped].read_text(), observed)

    def test_fail_fast_skip_does_not_replace_same_basename_failure(self):
        with tempfile.TemporaryDirectory() as name:
            directory = Path(name)
            failed, skipped, starts, observed = self.run_owner(
                directory, fail_fast=True, fail_delay=0, pass_delay=0,
            )
            self.assertEqual(set(starts), {failed}, observed)
            self.assertIn("===== " + failed + " =====", observed["stdout"])
            self.assertNotIn("===== " + skipped + " =====", observed["stdout"])
            self.assertEqual(observed["finals"], ["FINAL:false: " + failed], observed)
            failed_status = starts[failed].with_suffix(".status")
            self.assertEqual(failed_status.read_text().strip(), "FAIL", observed)
            self.assertIn("distinct failing worker: " + failed,
                          starts[failed].read_text(), observed)
            other_statuses = [
                path for path in directory.glob("*.status") if path != failed_status
            ]
            self.assertEqual(len(other_statuses), 1, observed)
            self.assertEqual(other_statuses[0].read_text().strip(), "SKIP", observed)
            self.assertFalse(other_statuses[0].with_suffix(".out").exists(), observed)


class FailureDiagnosticDialectContractTest(unittest.TestCase):
    def test_sql_diagnostics_inherit_case_and_step_frontends(self):
        for suite, case, step, route in (
            ("tsql", {}, {}, "tsql"),
            ("psql", {}, {}, "psql"),
            (None, {"syntax": "tsql"}, {}, "tsql"),
            ("tsql", {"syntax": "mysql"}, {}, "sql"),
            ("tsql", {"syntax": "psql"}, {"syntax": "mysql"}, "sql"),
            ("tsql", {"syntax": "mysql"}, {"syntax": "tsql"}, "tsql"),
            ("tsql", {"syntax": None}, {"syntax": None}, "tsql"),
            ("tsql", {}, {"syntax": "psql"}, "psql"),
        ):
            with self.subTest(suite=suite, case=case, step=step):
                runner = SQLTestRunner("http://localhost:19991")
                runner.suite_syntax = suite
                response = SimpleNamespace(status_code=200, text='{"value":1}', headers={})
                with mock.patch.object(runner, "ensure_database"), \
                        mock.patch("run_sql_tests.requests.post", return_value=response) as post:
                    diagnostic = runner._run_on_fail({
                        **case, "on_fail": [{"sql": "SELECT 1 AS value", **step}],
                    }, "memcp-tests")
                self.assertIn('{"value":1}', diagnostic)
                post.assert_called_once()
                self.assertEqual(post.call_args.args[0], f"http://localhost:19991/{route}/memcp-tests")
                self.assertEqual(post.call_args.kwargs["timeout"], 5)

    def test_explicit_scm_and_psql_hooks_keep_their_frontends(self):
        runner = SQLTestRunner("http://localhost:19991")
        runner.suite_syntax = "tsql"
        response = SimpleNamespace(status_code=200, text='{"value":1}', headers={})
        with mock.patch.object(runner, "ensure_database"), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post:
            diagnostic = runner._run_on_fail({"syntax": "mysql", "on_fail": [
                {"scm": "true", "syntax": "psql"},
                {"psql": "SELECT 1 AS value", "syntax": "mysql"},
            ]}, "memcp-tests")
        self.assertEqual([call.args[0] for call in post.call_args_list],
                         ["http://localhost:19991/scm", "http://localhost:19991/psql/memcp-tests"])
        self.assertIn("[SCM]", diagnostic)
        self.assertIn("[PSQL]", diagnostic)


class PerformanceRowCalibrationContractTests(unittest.TestCase):
    def test_only_executable_row_templates_allow_calibration(self):
        for case in ({"sql": "SELECT {rows}"}, {"scm": "{rows}"},
                     {"sparql": "LIMIT {rows}"},
                     {"sql": "SELECT 1", "setup": [{"scm": "(fixture {rows})"}]}):
            self.assertTrue(performance_uses_row_template(case))
        self.assertFalse(performance_uses_row_template({
            "sql": "SELECT 64", "name": "{rows}",
            "expect": {"result": "{rows}"}, "cleanup": [{"sql": "DELETE {rows}"}],
        }))

    def run_round(self, config, case, mode="", no_recalibrate=False):
        runner = SQLTestRunner("http://localhost:1")
        runner.perf_baselines = config.copy()
        runner._config_loaded = True
        response = SimpleNamespace(status_code=200, text="true", headers={})
        clock = iter([0, 100_000_000, 100_000_000, 101_000_000,
                      101_000_000, 102_000_000])

        def save(mutate):
            mutate(config)
            return config.copy()

        with mock.patch("run_sql_tests.PERF_TEST_ENABLED", True), \
                mock.patch("run_sql_tests.PERF_AB_MODE", mode), \
                mock.patch("run_sql_tests.PERF_NORECALIBRATE", no_recalibrate), \
                mock.patch("run_sql_tests.max_rows_for_ram", return_value=100000), \
                mock.patch("run_sql_tests.find_memcp_pid", return_value=None), \
                mock.patch("run_sql_tests.time.monotonic_ns", side_effect=lambda: next(clock)), \
                mock.patch("run_sql_tests.requests.post", return_value=response) as post, \
                mock.patch("run_sql_tests._update_runner_config", side_effect=save), \
                redirect_stdout(io.StringIO()):
            self.assertTrue(runner.run_test_case(case, "memcp-tests"))
            runner.save_perf_baselines()
        result = next(iter(runner.perf_results.values()))
        self.assertEqual(result["time_ms"], 102)
        self.assertEqual(result["repetitions"], 3)
        return result, post

    @staticmethod
    def case(scm="true"):
        return {"name": "fixed FK fixture", "scm": scm, "performance_rows": 64,
                "threshold_ms": 1000, "timing_aggregation": "total",
                "timing_samples": 3, "warmup": 0, "expect": {"rows": 1}}

    def test_fixed_fixture_repairs_legacy_rows_and_stays_fixed_after_reload(self):
        for frozen in (False, True):
            with self.subTest(no_recalibrate=frozen):
                config = {"fixed FK fixture": {"rows": 576, "time_ms": 100}}
                for _ in range(3):
                    result, _ = self.run_round(config, self.case(), no_recalibrate=frozen)
                    self.assertEqual(result["rows"], 64)
                    self.assertEqual(config["fixed FK fixture"]["rows"], 64)

    def test_parameterized_fixture_keeps_calibrating_actual_requests(self):
        config = {}
        for actual, calibrated in ((64, 192), (192, 576)):
            result, post = self.run_round(config, self.case("(begin {rows} true)"))
            self.assertEqual(result["rows"], actual)
            self.assertEqual(config["fixed FK fixture"]["rows"], calibrated)
            self.assertEqual(post.call_args.kwargs["data"], f"(begin {actual} true)".encode())

    def test_ab_record_keeps_trusted_seed_for_fixed_fixture(self):
        key = performance_case_key("?", "fixed FK fixture")
        config = {key: {"rows": 96, "time_ms": 100}}
        result, _ = self.run_round(config, self.case(), mode="record")
        self.assertEqual(result["rows"], 96)
        self.assertEqual(config[key]["rows"], 96)


class JITFixtureDiagnosticContractTest(unittest.TestCase):
    def fixture_step(self):
        import yaml
        repository = Path(__file__).resolve().parents[1]
        workflow = yaml.safe_load((repository / '.github/workflows/jit-performance.yml').read_text())
        steps = [step for job in workflow['jobs'].values() for step in job.get('steps', [])]
        measurement = next(step for step in steps if step.get('id') == 'measure')
        self.assertNotIn('MEMCP_PERF_MAP', measurement['run'])
        self.assertNotIn('PERF_FAILURE_DIAGNOSTICS', measurement['run'])
        step = next(step for step in steps if step.get('name') == 'Diagnose failed JIT fixture inputs')
        self.assertEqual(step['if'], "${{ failure() && steps.measure.outcome == 'failure' }}")
        return step['run']

    def run_diagnostic(self, manifest, exit_status=0):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'candidate').mkdir()
            (root / 'bin').mkdir()
            (root / 'maps').mkdir()
            source_map = root / 'maps/perf-123.map'
            source_map.write_text('1000 40 actual_import_name\n')
            trials = root / 'jit-perf-baseline.trials'
            trials.mkdir()
            (trials / 'manifest.json').write_text(json.dumps(manifest))
            marker = root / 'diagnostic.json'
            stub = root / 'bin/python3'
            stub.write_text(f'#!{sys.executable}\nimport json,os,sys\nfrom pathlib import Path\n'
                f'if sys.argv[1]=="-": os.execv({sys.executable!r},[{sys.executable!r}]+sys.argv[1:])\n'
                'Path(os.environ["PERF_BASELINE_FILE"]).with_suffix(".trials").mkdir(parents=True, exist_ok=False)\n'
                f'Path({str(marker)!r}).write_text(json.dumps({{"args":sys.argv[1:],"maps":os.environ.get("MEMCP_PERF_MAP"),"hooks":os.environ.get("PERF_FAILURE_DIAGNOSTICS")}}))\n'
                f'sys.exit({exit_status})\n')
            stub.chmod(0o700)
            script = self.fixture_step().replace('/tmp/perf-*.map', str(root / 'maps/perf-*.map'))
            result = subprocess.run(['bash', '-e', '-c', script], cwd=root,
                env=dict(os.environ, GITHUB_WORKSPACE=str(root), PATH=str(root / 'bin') + ':' + os.environ['PATH']),
                capture_output=True, text=True, timeout=5)
            invoked = json.loads(marker.read_text()) if marker.exists() else None
            artifact = root / 'jit-fixture-diagnostic.trials/maps/perf-123.map'
            retained = artifact.read_text() if artifact.exists() else None
            self.assertEqual(source_map.read_text(), '1000 40 actual_import_name\n')
            return result, invoked, retained

    def test_completed_candidate_failure_gets_independent_symbol_diagnostics(self):
        manifest = {'completed': False, 'fixture_events': [
            {'stage': 'process', 'role': 'A', 'suite': 'tests/performance/first.yaml'},
            {'stage': 'process', 'role': 'B', 'suite': 'tests/performance/failing.yaml'}]}
        for status in (0, 7):
            with self.subTest(status=status):
                result, invoked, retained = self.run_diagnostic(manifest, status)
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertEqual(invoked['args'][-1], 'tests/performance/failing.yaml')
                self.assertEqual(invoked['maps'], '1')
                self.assertEqual(invoked['hooks'], '1')
                self.assertEqual(retained, '1000 40 actual_import_name\n')

    def test_incomplete_or_base_only_work_does_not_start_candidate_diagnostics(self):
        for manifest in (
                {'completed': False, 'fixture_events': []},
                {'completed': False, 'fixture_events': [{'stage': 'clone', 'role': 'B', 'suite': 'x.yaml'}]},
                {'completed': False, 'fixture_events': [{'stage': 'process', 'role': 'A', 'suite': 'x.yaml'}]},
                {'completed': True, 'fixture_events': [{'stage': 'process', 'role': 'B', 'suite': 'x.yaml'}]},
                {'fixture_events': [{'stage': 'process', 'role': 'B', 'suite': 'x.yaml'}]}):
            with self.subTest(manifest=manifest):
                result, invoked, retained = self.run_diagnostic(manifest)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIsNone(invoked)
                self.assertIsNone(retained)


if __name__ == "__main__":
    unittest.main()
