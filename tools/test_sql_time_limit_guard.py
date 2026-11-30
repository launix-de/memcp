#!/usr/bin/env python3
#
# Copyright (C) 2026  Carl-Philip Hänsch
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

"""Unit tests for the SQL and planner regression guard."""

from __future__ import annotations

from pathlib import Path
from copy import deepcopy
import shutil
import json
import os
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from check_sql_time_limit import GuardFailure
from check_sql_time_limit import check_base_regressions
from check_sql_time_limit import read_head_suites
from check_sql_time_limit import check_added_planner_lines
from check_sql_time_limit import check_runner
from check_sql_time_limit import compare_suites
from check_sql_time_limit import load_suite
from check_sql_time_limit import implementation_gap_context, implementation_gap_case_contract, policy_digest, load_implementation_gap_migrations
from check_sql_time_limit import validate_suite
from check_sql_time_limit import reviewed_implementation_gap


def expand_context_suites(value):
    """Expand self-contained review data; production policy never reads these packets."""
    if isinstance(value, list):
        return [expand_context_suites(item) for item in value]
    if not isinstance(value, dict):
        return value
    result = {key: expand_context_suites(item) for key, item in value.items()}
    if "new_suite_delta" not in result:
        return result
    old = result["old_suite"]
    delta = result.pop("new_suite_delta")
    if (not isinstance(delta, dict)
            or set(delta) != {"fields", "edits", "old_sha256", "new_sha256"}
            or policy_digest(old) != delta["old_sha256"]
            or not isinstance(delta["fields"], dict)
            or "test_cases" in delta["fields"]
            or not set(delta["fields"]) <= set(old)
            or not isinstance(delta["edits"], list)
            or "new_suite" in result):
        raise ValueError("invalid suite delta or baseline hash")
    new = deepcopy(old)
    new.update(deepcopy(delta["fields"]))
    end = len(old["test_cases"])
    for edit in reversed(delta["edits"]):
        if (not isinstance(edit, dict) or set(edit) != {"start", "delete", "cases"}
                or type(edit["start"]) is not int or type(edit["delete"]) is not int
                or not 0 <= edit["start"] <= edit["start"] + edit["delete"] <= end
                or not isinstance(edit["cases"], list)
                or any(not isinstance(case, dict) for case in edit["cases"])):
            raise ValueError("invalid, overlapping or unordered suite edits")
        start = edit["start"]
        new["test_cases"][start:start + edit["delete"]] = deepcopy(edit["cases"])
        end = start
    if policy_digest(new) != delta["new_sha256"]:
        raise ValueError("reconstructed suite hash mismatch")
    result["new_suite"] = new
    return result


def load_context_packet(name):
    root = Path(__file__).resolve().parents[1]
    path = root / "tests/implementation-gap-migrations" / name
    return expand_context_suites(json.loads(path.read_text(encoding="utf-8")))


def suite(case: dict | None = None, metadata: dict | None = None) -> dict:
    return {
        "metadata": metadata or {},
        "test_cases": [
            case or {"name": "regression", "sql": "SELECT 1", "expect": {"rows": 1}}
        ],
    }


class CurrentTreeValidationTest(unittest.TestCase):
    def runner_fixture(self) -> tuple[tempfile.TemporaryDirectory, Path]:
        temporary = tempfile.TemporaryDirectory()
        root = Path(temporary.name)
        repository = Path(__file__).resolve().parents[1]
        (root / "tools").mkdir()
        (root / ".github" / "workflows").mkdir(parents=True)
        for relative in (
            "run_sql_tests.py",
            "git-pre-commit",
            ".github/workflows/test.yml",
        ):
            target = root / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(repository / relative, target)
        return temporary, root

    def test_current_runner_keeps_calibration_contract(self) -> None:
        check_runner(Path(__file__).resolve().parents[1])

    def test_runner_rejects_a_relaxed_machine_scale_cap(self) -> None:
        temporary, root = self.runner_fixture()
        with temporary:
            runner = root / "run_sql_tests.py"
            runner.write_text(
                runner.read_text(encoding="utf-8").replace(
                    "PERFORMANCE_SCALE_MAX = 16.0", "PERFORMANCE_SCALE_MAX = 160.0"
                ),
                encoding="utf-8",
            )
            with self.assertRaisesRegex(GuardFailure, "protected literal"):
                check_runner(root)

    def test_runner_rejects_calibration_work_that_can_be_tampered_with(self) -> None:
        temporary, root = self.runner_fixture()
        with temporary:
            runner = root / "run_sql_tests.py"
            runner.write_text(
                runner.read_text(encoding="utf-8").replace(
                    "hashlib.sha256(payload).digest()",
                    "time.sleep(0.1)",
                    1,
                ),
                encoding="utf-8",
            )
            with self.assertRaisesRegex(GuardFailure, "implementation changed"):
                check_runner(root)

    def test_runner_rejects_scaling_any_gate_other_than_max_time(self) -> None:
        temporary, root = self.runner_fixture()
        with temporary:
            runner = root / "run_sql_tests.py"
            runner.write_text(
                runner.read_text(encoding="utf-8").replace(
                    "plan_size_limit = int(test_case[\"max_plan_size\"])",
                    "plan_size_limit = scaled_wall_clock_limit_ms(1, self.performance_calibration)",
                    1,
                ),
                encoding="utf-8",
            )
            with self.assertRaisesRegex(GuardFailure, "exactly once"):
                check_runner(root)

    def test_structured_yaml_rejects_quoted_time_bypass(self) -> None:
        value = load_suite(
            "metadata: {}\ntest_cases:\n  - name: bypass\n    max_time: '6e0'\n    sql: SELECT 1\n",
            "tests/planner/bypass.yaml",
        )
        with self.assertRaisesRegex(GuardFailure, "at most 5.0"):
            validate_suite(value, "tests/planner/bypass.yaml")

    def test_zero_plan_size_cannot_disable_gate(self) -> None:
        with self.assertRaisesRegex(GuardFailure, "zero disables"):
            validate_suite(
                suite({"name": "bypass", "max_plan_size": 0}),
                "tests/planner/bypass.yaml",
            )

    def test_ci_opt_out_is_limited_to_manual_benchmarks(self) -> None:
        with self.assertRaisesRegex(
            GuardFailure, "reserved for manual performance benchmarks"
        ):
            validate_suite(
                suite(metadata={"ci": False}),
                "tests/planner/bypass.yaml",
            )

    def test_disabled_case_is_rejected(self) -> None:
        with self.assertRaisesRegex(GuardFailure, "disabled=true"):
            validate_suite(
                suite({"name": "bypass", "disabled": True}),
                "tests/planner/bypass.yaml",
            )


class BaseComparisonTest(unittest.TestCase):
    def test_time_limit_cannot_be_raised(self) -> None:
        old = suite({"name": "regression", "max_time": 1, "expect": {"rows": 1}})
        new = suite({"name": "regression", "max_time": 2, "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "fix the regression"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_removing_specific_plan_limit_is_a_relaxation(self) -> None:
        old = suite(
            {"name": "regression", "max_plan_size": 30_000, "expect": {"rows": 1}}
        )
        new = suite({"name": "regression", "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "max_plan_size was relaxed"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_existing_case_cannot_become_noncritical(self) -> None:
        old = suite()
        new = suite({"name": "regression", "noncritical": True, "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "critical to noncritical"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_threshold_cannot_exempt_existing_correctness_test(self) -> None:
        old = suite()
        new = suite(
            {"name": "regression", "threshold_ms": 30_000, "expect": {"rows": 1}}
        )
        with self.assertRaisesRegex(
            GuardFailure, "exempt from hard time and plan-size"
        ):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_compile_metric_cannot_be_removed(self) -> None:
        old = suite(
            {
                "name": "regression",
                "max_compile_metrics": {"logical_nodes": 1000},
                "expect": {"rows": 1},
            }
        )
        new = suite({"name": "regression", "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "logical_nodes was relaxed"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_expectation_dimension_cannot_be_removed(self) -> None:
        old = suite(
            {"name": "regression", "expect": {"rows": 1, "data": [{"value": 1}]}}
        )
        new = suite({"name": "regression", "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "removed expect.data"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_unlisted_must_fail_cannot_become_a_correctness_test(self) -> None:
        old = suite({"name": "regression", "expect": {"error": True}})
        new = suite(
            {"name": "regression", "expect": {"rows": 1, "data": [{"value": 1}]}}
        )
        with self.assertRaisesRegex(GuardFailure, "reviewed implementation-gap"):
            compare_suites(old, new, "tests/planner/regression.yaml")

    def test_tighter_budget_and_updated_expected_value_are_allowed(self) -> None:
        old = suite(
            {
                "name": "regression",
                "max_time": 2,
                "expect": {"rows": 1, "data": [{"value": 1}]},
            }
        )
        new = suite(
            {
                "name": "regression",
                "max_time": 1,
                "expect": {"rows": 1, "data": [{"value": 2}]},
            }
        )
        compare_suites(old, new, "tests/planner/regression.yaml")


class NonYamlFixtureDiffTest(unittest.TestCase):
    def check_diff(self, before: dict[str, str], after: dict[str, str]) -> None:
        # Git hooks export repository paths. Temporary fixture repositories
        # must not inherit those paths and mutate the calling worktree.
        environment = {key: value for key, value in os.environ.items()
                       if not key.startswith("GIT_")}
        with patch.dict(os.environ, environment, clear=True):
            self.check_diff_isolated(before, after)

    def check_diff_isolated(self, before: dict[str, str], after: dict[str, str]) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*args: str) -> str:
                return subprocess.check_output(
                    ["git", "-c", "user.name=Guard test", "-c",
                     "user.email=guard@example.invalid", "-c",
                     "core.hooksPath=/dev/null", *args],
                    cwd=root, text=True, stderr=subprocess.DEVNULL,
                ).strip()

            def write(files: dict[str, str]) -> None:
                for name, content in files.items():
                    path = root / name
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_text(content, encoding="utf-8")

            git("init", "-q")
            write(before)
            git("add", ".")
            git("commit", "-qm", "baseline")
            base = git("rev-parse", "HEAD")
            for name in before:
                (root / name).unlink()
            write(after)
            git("add", "-A")
            git("commit", "-qm", "candidate")
            check_base_regressions(root, base, read_head_suites(root))

    def test_non_yaml_fixture_changes_do_not_parse_as_sql_suites(self) -> None:
        source = "<?php\n// SPDX-License-Identifier: GPL-3.0-or-later\necho 'fixture';\n"
        before = {"tests/php/integration.php": source}
        for after in [
            {"tests/php/integration.php": source + "echo 'updated';\n"},
            {},
            {"tests/php/renamed.php": source},
        ]:
            with self.subTest(paths=list(after)):
                self.check_diff(before, after)

    def test_yaml_suite_cannot_be_hidden_by_a_non_yaml_extension(self) -> None:
        source = json.dumps(suite())
        with self.assertRaisesRegex(GuardFailure, "must not disappear"):
            self.check_diff(
                {"tests/regression.yaml": source},
                {"tests/regression.php": source},
            )

    def test_yaml_limits_remain_protected_alongside_php_changes(self) -> None:
        old = suite({"name": "regression", "sql": "SELECT 1", "max_time": 1,
                     "expect": {"rows": 1}})
        new = suite({"name": "regression", "sql": "SELECT 1", "max_time": 2,
                     "expect": {"rows": 1}})
        with self.assertRaisesRegex(GuardFailure, "max_time"):
            self.check_diff(
                {"tests/regression.yaml": json.dumps(old), "tests/fixture.php": "<?php"},
                {"tests/regression.yaml": json.dumps(new), "tests/fixture.php": "<?php echo 1;"},
            )


class ApplyAncestorScopeMigrationTest(unittest.TestCase):
    path = "tests/sql/compatibility/tsql-apply.yaml"
    name = "Chained APPLY does not make an ordinary nested relation lateral"

    def fixtures(self):
        packet = load_context_packet("tsql-apply-ancestor-scope-context.json")
        return packet["old_suite"], packet["new_suite"]

    def compare(self, old, new, path=None):
        compare_suites(old, new, path or self.path)

    def test_exact_complete_prefix_and_critical_five_row_oracle(self):
        old, new = self.fixtures()
        before, after = old["test_cases"][-1], new["test_cases"][-1]
        self.assertEqual(before["name"], self.name)
        self.assertEqual(after["name"], self.name)
        self.assertEqual(after["sql"], before["sql"] + " ORDER BY p.id")
        self.assertEqual(after["expect"], {"rows": 5, "data": [{"value": i + 1} for i in range(1, 6)]})
        self.assertIs(after.get("noncritical", False), False)
        self.compare(old, new)

    def test_exact_case_query_dialect_and_path_remain_bound(self):
        for key, value in (("name", "renamed"), ("sql", "SELECT 1"), ("syntax", "mysql")):
            old, new = self.fixtures()
            new["test_cases"][-1][key] = value
            with self.subTest(key=key), self.assertRaises(GuardFailure):
                self.compare(old, new)
        old, new = self.fixtures()
        with self.assertRaises(GuardFailure):
            self.compare(old, new, "tests/sql/compatibility/other.yaml")

    def test_full_rows_values_and_json_types_cannot_change(self):
        invalid = [{"rows": 5}, {"rows": True, "data": [{"value": 2}]},
                   {"rows": 0, "data": []}, {"rows": 5, "data": [{"value": i} for i in range(1, 6)]},
                   {"rows": 5, "data": [{"value": 2.0}] + [{"value": i} for i in range(3, 7)]},
                   {"rows": 5, "data": [{"value": True}] + [{"value": i} for i in range(3, 7)]}]
        self.assertNotEqual(policy_digest(2), policy_digest(2.0))
        self.assertNotEqual(policy_digest(1), policy_digest(True))
        for expect in invalid:
            old, new = self.fixtures()
            new["test_cases"][-1]["expect"] = expect
            with self.subTest(expect=expect), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_reviewed_case_cannot_become_noncritical(self):
        old, new = self.fixtures()
        new["test_cases"][-1]["noncritical"] = True
        with self.assertRaises(GuardFailure):
            self.compare(old, new)

    def test_fixture_and_execution_prefix_cannot_change(self):
        for change in ("setup", "prefix_sql", "prefix_session", "metadata", "session", "auth", "transport"):
            old, new = self.fixtures()
            if change == "setup":
                new["setup"][-1]["sql"] += " "
            elif change == "prefix_sql":
                new["test_cases"][0]["sql"] += " "
            elif change == "prefix_session":
                new["test_cases"][0]["session_id"] = "different-owner"
            elif change == "metadata":
                new["metadata"]["database"] = "different-context"
            elif change == "transport":
                new["test_cases"][-1]["scm"] = "true"
            else:
                new["test_cases"][-1][change] = "different-owner"
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_regular_error_and_existing_negative_sibling_stay_protected(self):
        old, new = self.fixtures()
        old["test_cases"][-1]["expect"]["contains"] = "access denied"
        with self.assertRaises(GuardFailure):
            self.compare(old, new)
        old, new = self.fixtures()
        sibling = next(case for case in new["test_cases"][:-1] if case.get("expect", {}).get("error") is True)
        sibling["expect"] = {"rows": 1, "data": [{"value": 1}]}
        with self.assertRaises(GuardFailure):
            self.compare(old, new)

    def test_budgets_disable_and_ci_are_not_exempt(self):
        for change in ("max_time", "max_plan_size", "disabled", "ci"):
            old, new = self.fixtures()
            if change == "ci":
                new["metadata"]["ci"] = False
            elif change == "disabled":
                new["test_cases"][-1]["disabled"] = True
            else:
                new["test_cases"][-1][change] = 10_000_000
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_critical_required_flag_is_strictly_boolean(self):
        document = json.loads((Path(__file__).with_name("sql_implementation_gap_migrations.json")).read_text())
        record = next(item for item in document["migrations"] if item["name"] == self.name)
        self.assertIs(record["critical_required"], True)
        for value in (1, "true", None, []):
            invalid = json.loads(json.dumps(document))
            next(item for item in invalid["migrations"] if item["name"] == self.name)["critical_required"] = value
            load_implementation_gap_migrations.cache_clear()
            with self.subTest(value=value), patch("pathlib.Path.read_text", return_value=json.dumps(invalid)):
                with self.assertRaisesRegex(GuardFailure, "critical_required"):
                    load_implementation_gap_migrations()
        load_implementation_gap_migrations.cache_clear()


class ImplementationGapMigrationTest(unittest.TestCase):
    path = "tests/planner/regression.yaml"

    def fixtures(self):
        old = suite({"name": "regression", "sql": "SELECT id FROM source",
                     "expect": {"error": True, "contains": "not implemented"}})
        new = suite({"name": "regression", "sql": "SELECT id FROM source", "noncritical": True,
                     "expect": {"rows": 1, "data": [{"id": 1}]}})
        record = {"old_sql_sha256": policy_digest(old["test_cases"][0]["sql"]),
                  "new_sql_sha256": policy_digest(new["test_cases"][0]["sql"]),
                  "old_expect": old["test_cases"][0]["expect"],
                  "new_expect": new["test_cases"][0]["expect"], "syntax": "mysql",
                  "old_case_sha256": policy_digest(implementation_gap_case_contract(old["test_cases"][0])),
                  "new_case_sha256": policy_digest(implementation_gap_case_contract(new["test_cases"][0])),
                  "old_context_sha256": implementation_gap_context(old, 0),
                  "new_context_sha256": implementation_gap_context(new, 0)}
        return old, new, {(self.path, "regression", 1): record}

    def compare(self, old, new, records, path=None):
        with patch("check_sql_time_limit.load_implementation_gap_migrations", return_value=records):
            compare_suites(old, new, path or self.path)

    def test_exact_reviewed_gap_allows_positive_noncritical(self):
        old, new, records = self.fixtures()
        self.compare(old, new, records)

    def test_implementation_can_become_critical_without_weakening_its_oracle(self):
        old, new, records = self.fixtures()
        critical = json.loads(json.dumps(new))
        critical["test_cases"][0].pop("noncritical")
        self.compare(old, critical, records)
        self.compare(new, critical, records)

    def test_case_identity_query_and_dialect_are_exact(self):
        for change in ("name", "sql", "syntax", "path", "occurrence"):
            old, new, records = self.fixtures()
            if change == "path":
                target = "tests/planner/other.yaml"
            else:
                target = self.path
                if change == "occurrence":
                    records = {(self.path, "regression", 2): next(iter(records.values()))}
                else:
                    new["test_cases"][0][change] = {"name": "renamed", "sql": "SELECT 1", "syntax": "tsql"}[change]
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.compare(old, new, records, target)

    def test_oracle_cannot_lose_values_rows_types_or_exact_cardinality(self):
        invalid = [{"rows": 1}, {"data": [{"id": 1}]}, {"rows": 0, "data": []},
                   {"rows": True, "data": [{"id": 1}]}, {"rows": 1.0, "data": [{"id": 1}]},
                   {"rows": 1, "data": [{}]}, {"rows": 1, "data": [{"id": True}]},
                   {"rows": 1, "data": [{"id": 2}]}, {"rows": 2, "data": [{"id": 1}]},
                   {"error": True, "rows": 1, "data": [{"id": 1}]}]
        for oracle in invalid:
            old, new, records = self.fixtures()
            new["test_cases"][0]["expect"] = oracle
            with self.subTest(oracle=oracle), self.assertRaises(GuardFailure):
                self.compare(old, new, records)

    def test_regular_errors_and_not_contains_remain_protected(self):
        for extra in ({"contains": "access denied"}, {"not_contains": "panic"}):
            old, new, records = self.fixtures()
            old["test_cases"][0]["expect"].update(extra)
            # The registry owns the original reviewed data, not the edited test.
            records = json.loads(json.dumps(list(records.values())))
            records[0]["old_expect"] = {"error": True, "contains": "not implemented"}
            registry = {(self.path, "regression", 1): records[0]}
            with self.subTest(extra=extra), self.assertRaises(GuardFailure):
                self.compare(old, new, registry)
        old, new, records = self.fixtures()
        with self.assertRaises(GuardFailure):
            self.compare(old, new, {})

    def test_positive_oracles_cannot_be_hidden_by_switching_back_to_error(self):
        _, positive, records = self.fixtures()
        invalid = json.loads(json.dumps(positive))
        invalid["test_cases"][0]["expect"]["error"] = True
        with self.assertRaisesRegex(GuardFailure, "bypass positive"):
            self.compare(positive, invalid, records)

    def test_budgets_disable_and_ci_controls_cannot_be_relaxed(self):
        for option in ({"max_time": 2}, {"max_plan_size": 200_000},
                       {"max_planner_time_ms": 2}, {"threshold_ms": 1}, {"disabled": True}):
            old, new, records = self.fixtures()
            old["test_cases"][0].update(max_time=1, max_plan_size=100_000, max_planner_time_ms=1)
            new["test_cases"][0].update(max_time=1, max_plan_size=100_000, max_planner_time_ms=1)
            new["test_cases"][0].update(option)
            with self.subTest(option=option), self.assertRaises(GuardFailure):
                self.compare(old, new, records)
        old, new, records = self.fixtures()
        new["metadata"]["ci"] = False
        with self.assertRaisesRegex(GuardFailure, "metadata.ci"):
            self.compare(old, new, records)

    def test_fixture_prefix_and_transport_cannot_be_substituted(self):
        for change in ("setup", "prefix", "scm", "steps", "tds_probe", "session_id", "metadata", "prefix_session"):
            old, new, records = self.fixtures()
            if change == "setup":
                new["setup"] = [{"sql": "DELETE FROM source"}]
            elif change == "prefix":
                new["test_cases"].insert(0, {"name": "changed fixture", "sql": "DELETE FROM source", "expect": {}})
            elif change == "metadata":
                new["metadata"]["database"] = "different-context"
            elif change == "prefix_session":
                earlier = {"name": "earlier", "sql": "SELECT 1", "expect": {}}
                old["test_cases"].insert(0, earlier)
                new["test_cases"].insert(0, {**earlier, "session_id": "other-owner"})
                record = next(iter(records.values()))
                record["old_context_sha256"] = implementation_gap_context(old, 1)
                record["new_context_sha256"] = implementation_gap_context(old, 1)
            else:
                new["test_cases"][0][change] = "different execution path"
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.compare(old, new, records)

    def test_trusted_registry_has_only_well_formed_unique_exact_oracles(self):
        records = load_implementation_gap_migrations()
        self.assertGreater(len(records), 0)
        for record in records.values():
            if record.get("kind") == "tds-suite":
                self.assertTrue(record["review_patch"].endswith(".patch"))
                self.assertEqual(len(record["old_suite_sha256"]), 64)
                self.assertEqual(len(record["new_suite_sha256"]), 64)
                continue
            if record.get("kind") == "scm":
                self.assertIs(record["critical_required"], True)
                self.assertEqual(set(record["new_expect"]), {"result"})
                self.assertIsInstance(record["new_expect"]["result"], list)
                continue
            self.assertEqual(record["new_expect"]["rows"], len(record["new_expect"]["data"]))
            self.assertNotIn("not_contains", record["old_expect"])
            self.assertNotIn("affected_rows", record["new_expect"])
        valid = {"version": 1, "migrations": [next(iter(records.values()))]}
        invalid = [[], {"version": True, "migrations": []}, {"version": 2, "migrations": []}]
        duplicate = json.loads(json.dumps(valid))
        duplicate["migrations"] *= 2
        invalid.append(duplicate)
        for oracle in ({"rows": True, "data": [{"id": 1}]}, {"rows": 1, "data": [{}]},
                       {"rows": 1, "data": []}, {"rows": 1, "data": [{"id": 1}], "affected_rows": 0}):
            document = json.loads(json.dumps(valid))
            document["migrations"][0]["new_expect"] = oracle
            invalid.append(document)
        try:
            for document in invalid:
                load_implementation_gap_migrations.cache_clear()
                with self.subTest(document=document), patch("check_sql_time_limit.Path.read_text", return_value=json.dumps(document)):
                    with self.assertRaises(GuardFailure):
                        load_implementation_gap_migrations()
        finally:
            load_implementation_gap_migrations.cache_clear()


class TemporalScmMigrationTest(unittest.TestCase):
    def packets(self):
        packet = load_context_packet("tsql-temporal-wire-context.json")
        return packet["suites"]

    def targets(self):
        for packet in self.packets():
            for oi, ni in packet["case_indices"]:
                yield packet, oi, ni

    def compare_target(self, packet, oi, ni):
        old, new = packet["old_suite"], packet["new_suite"]
        a, b = old["test_cases"][oi], new["test_cases"][ni]
        return reviewed_implementation_gap(a, b, packet["path"], 1, old, new, oi, ni)

    def test_four_complete_critical_results_and_contexts_are_exact(self):
        count = 0
        for packet, oi, ni in self.targets():
            self.assertTrue(self.compare_target(packet, oi, ni))
            case = packet["new_suite"]["test_cases"][ni]
            self.assertIs(case.get("noncritical", False), False)
            self.assertEqual(set(case["expect"]), {"result"})
            self.assertIsInstance(case["expect"]["result"], list)
            self.assertTrue(case["expect"]["result"])
            count += 1
        self.assertEqual(count, 4)
        for packet in self.packets():
            compare_suites(packet["old_suite"], packet["new_suite"], packet["path"])

    def test_source_identity_dialect_transport_and_typed_results_are_exact(self):
        for change in ("source", "name", "path", "dialect", "transport", "value", "type", "projection", "critical"):
            for packet, oi, ni in self.targets():
                new = packet["new_suite"]; case = new["test_cases"][ni]
                if change == "source": case["scm"] += " "
                elif change == "name": case["name"] += " renamed"
                elif change == "path": packet["path"] = "tests/sql/other.yaml"
                elif change == "dialect": case["syntax"] = "mysql"
                elif change == "transport": case["sql"] = "SELECT 1"
                elif change == "value": case["expect"]["result"][0] = "wrong"
                elif change == "type": case["expect"]["result"][0] = False
                elif change == "projection": case["expect"] = {"contains": "100"}
                elif change == "critical": case["noncritical"] = True
                with self.subTest(change=change, name=case["name"]):
                    self.assertFalse(self.compare_target(packet, oi, ni))

    def test_prefix_fixture_request_owner_and_old_error_are_bound(self):
        for change in ("prefix", "fixture", "session", "auth", "metadata", "old_error"):
            for packet, oi, ni in self.targets():
                old, new = packet["old_suite"], packet["new_suite"]
                if change == "prefix": new["test_cases"][0]["name"] += " changed"
                elif change == "fixture": new["setup"].append({"sql": "SELECT 1"})
                elif change in ("session", "auth"): new["test_cases"][ni][change] = "other-owner"
                elif change == "metadata": new["metadata"]["database"] = "other-db"
                elif change == "old_error": old["test_cases"][oi]["expect"]["contains"] = "access denied"
                with self.subTest(change=change):
                    self.assertFalse(self.compare_target(packet, oi, ni))

    def test_non_reviewed_unsupported_scm_stays_an_error(self):
        old = suite({"name": "ordinary invalid parameter", "scm": "(error \"access denied\")", "expect": {"error": True}})
        new = json.loads(json.dumps(old)); new["test_cases"][0]["expect"] = {"result": [0, 100, 0]}
        with self.assertRaises(GuardFailure): compare_suites(old, new, "tests/sql/ordinary.yaml")

    def test_budget_disabled_and_ci_checks_are_never_exempt(self):
        for change in ("max_time", "max_plan_size", "disabled", "ci"):
            for packet, oi, ni in self.targets():
                new = packet["new_suite"]
                if change == "ci": new["metadata"]["ci"] = False
                elif change == "disabled": new["test_cases"][ni]["disabled"] = True
                else: new["test_cases"][ni][change] = 10000000
                with self.subTest(change=change), self.assertRaises(GuardFailure):
                    compare_suites(packet["old_suite"], new, packet["path"])

    def test_scm_registry_refuses_scalar_substring_empty_and_noncritical_oracles(self):
        document = json.loads(Path(__file__).with_name("sql_implementation_gap_migrations.json").read_text())
        index = next(i for i, r in enumerate(document["migrations"]) if r.get("kind") == "scm")
        for field, value in (("new_expect", {"contains": "100"}), ("new_expect", {"result": 100}),
                             ("new_expect", {"result": []}), ("new_expect", {"result": [0, 100, 0], "error": False}),
                             ("critical_required", False), ("critical_required", 1),
                             ("old_scm_sha256", "bad")):
            invalid = json.loads(json.dumps(document)); invalid["migrations"][index][field] = value
            load_implementation_gap_migrations.cache_clear()
            with self.subTest(field=field, value=value), patch("pathlib.Path.read_text", return_value=json.dumps(invalid)):
                with self.assertRaises(GuardFailure): load_implementation_gap_migrations()
        load_implementation_gap_migrations.cache_clear()


class TransportImplementationGapMigrationTest(unittest.TestCase):
    path = "tests/sql/compatibility/reviewed-loop.yaml"

    def fixtures(self):
        old = suite({"name": "mixed loop sequence", "tds": {"statements": [
            {"sql": "CREATE FUNCTION original_loop() RETURNS INT AS BEGIN RETURN 1; END",
             "expect": {"error": True, "contains": "not implemented"}}]}},
            {"syntax": "tsql", "requires_tds": True})
        new = suite({"name": "mixed loop sequence", "noncritical": True,
                     "tds": {"statements": [
                         {"sql": "CREATE FUNCTION original_loop() RETURNS INT AS BEGIN RETURN 1; END"},
                         {"sql": "SELECT original_loop() AS value",
                          "expect": {"rows": 1, "data": [{"value": 1}]}}]}},
                    {"syntax": "tsql", "requires_tds": True})
        critical = {"name": "invalid division remains critical", "tds": {"statements": [
            {"sql": "SELECT 1/0", "expect": {"error": True, "contains": "division by zero"}}]}}
        old["test_cases"].append(json.loads(json.dumps(critical)))
        new["test_cases"].append(json.loads(json.dumps(critical)))
        record = {"kind": "tds-suite", "syntax": "tsql",
                  "old_suite_sha256": policy_digest(old), "new_suite_sha256": policy_digest(new),
                  "old_case_sha256": policy_digest(old["test_cases"][0]),
                  "new_case_sha256": policy_digest(new["test_cases"][0])}
        return old, new, {(self.path, "mixed loop sequence", 1): record}

    def test_only_complete_reviewed_transport_trees_migrate(self):
        old, new, records = self.fixtures()
        with patch("check_sql_time_limit.load_implementation_gap_migrations", return_value=records):
            compare_suites(old, new, self.path)

    def test_child_oracle_fixture_session_and_critical_siblings_are_exact(self):
        for change in ("sql", "value", "row_count", "fixture", "session", "authentication",
                       "remove_child", "critical_sibling", "metadata", "unlisted"):
            old, new, records = self.fixtures()
            target = new["test_cases"][0]["tds"]
            if change == "sql":
                target["statements"][0]["sql"] += " -- changed"
            elif change == "value":
                target["statements"][1]["expect"]["data"][0]["value"] = True
            elif change == "row_count":
                target["statements"][1]["expect"]["rows"] = 2
            elif change == "fixture":
                new["setup"] = [{"sql": "DELETE FROM fixture"}]
            elif change in ("session", "authentication"):
                target[change] = "different owner"
            elif change == "remove_child":
                target["statements"].pop()
            elif change == "critical_sibling":
                new["test_cases"][1]["tds"]["statements"][0].pop("expect")
            elif change == "metadata":
                new["metadata"]["requires_tds"] = False
            elif change == "unlisted":
                records = {}
            with self.subTest(change=change), patch(
                    "check_sql_time_limit.load_implementation_gap_migrations", return_value=records):
                with self.assertRaises(GuardFailure):
                    compare_suites(old, new, self.path)


class PlannerSourceDiffTest(unittest.TestCase):
    def test_retired_point_operator_cannot_return(self) -> None:
        with self.assertRaisesRegex(GuardFailure, "retired scan_order_point"):
            check_added_planner_lines(
                [(42, "(list (quote scan_order_point) table key)")]
            )

    def test_planner_cannot_emit_mutating_operator(self) -> None:
        with self.assertRaisesRegex(GuardFailure, "emit the functional API"):
            check_added_planner_lines(
                [(42, "(list (quote set_assoc_mut) acc key value)")]
            )

    def test_functional_operator_is_allowed(self) -> None:
        check_added_planner_lines([(42, "(list (quote set_assoc) acc key value)")])


class UnaryBitDependentMigrationTest(unittest.TestCase):
    path = "tests/sql/compatibility/tsql-write-forms.yaml"
    parent = "Bitmask BIT column compound assignment rejects its declared target"
    observer = "Bitmask rejected BIT column compound assignment leaves its value intact"

    def fixtures(self):
        return load_context_packet("tsql-unary-bit-context.json")

    def pair(self):
        data = self.fixtures()["suites"][self.path]
        return data["old_suite"], data["new_suite"]

    def case(self, suite, name):
        return next(case for case in suite["test_cases"] if case["name"] == name)

    def compare(self, old, new):
        compare_suites(old, new, self.path)

    def document(self):
        return json.loads(Path(__file__).with_name("sql_implementation_gap_migrations.json").read_text())

    def load_document(self, document):
        load_implementation_gap_migrations.cache_clear()
        try:
            with patch("pathlib.Path.read_text", return_value=json.dumps(document, ensure_ascii=True)):
                return load_implementation_gap_migrations()
        finally:
            load_implementation_gap_migrations.cache_clear()

    def test_complete_real_prefixes_match_all_five_critical_migrations(self):
        packet = self.fixtures()
        self.assertEqual(len(packet["cases"]), 5)
        for path, data in packet["suites"].items():
            compare_suites(data["old_suite"], data["new_suite"], path)
        old, new = self.pair()
        expected = {"rows": 2, "data": [{"id": 1, "value": False, "masked": False},
                                         {"id": 2, "value": None, "masked": None}]}
        self.assertEqual(policy_digest(self.case(new, self.parent)["expect"]), policy_digest(expected))
        self.assertEqual(policy_digest(self.case(new, self.observer)["expect"]), policy_digest(expected))
        self.assertEqual(self.case(old, self.observer)["expect"]["rows"], 1)
        self.compare(new, new)

    def test_following_state_values_types_rows_and_projection_are_exact(self):
        invalid = [{"rows": 2}, {"rows": 1, "data": [{"id": 1, "value": False, "masked": False}]},
                   {"rows": True, "data": [{"id": 1, "value": False, "masked": False}]},
                   {"rows": 2, "data": [{"id": 1, "value": 0, "masked": False}, {"id": 2, "value": None, "masked": None}]},
                   {"rows": 2, "data": [{"id": 1, "value": False, "masked": 0}, {"id": 2, "value": None, "masked": None}]},
                   {"rows": 2, "data": [{"id": 1, "value": True, "masked": True}, {"id": 2, "value": None, "masked": None}]},
                   {"rows": 2, "data": [{"id": 1, "value": False}, {"id": 2, "value": None}]},
                   {"rows": 2, "data": [{"id": 1, "value": False, "masked": False}, {"id": 2, "value": False, "masked": False}]}]
        for expect in invalid:
            old, new = self.pair()
            self.case(new, self.observer)["expect"] = expect
            with self.subTest(expect=expect), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_old_positive_observer_cannot_be_forged(self):
        for field, value in (("value", 1), ("masked", True), ("masked", 0)):
            old, new = self.pair()
            self.case(old, self.observer)["expect"]["data"][0][field] = value
            with self.subTest(field=field, value=value), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_parent_requires_complete_exact_rows_not_affected_count(self):
        for expect in ({"affected_rows": 2}, {"rows": 2},
                       {"rows": 2, "data": [{"id": 1, "value": False, "masked": False}]}):
            old, new = self.pair()
            self.case(new, self.parent)["expect"] = expect
            with self.subTest(expect=expect), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_both_pair_members_must_remain_critical_in_both_cuts(self):
        for cut in ("old", "new"):
            for name in (self.parent, self.observer):
                for value in (True, 1, "false"):
                    old, new = self.pair()
                    self.case(old if cut == "old" else new, name)["noncritical"] = value
                    with self.subTest(cut=cut, name=name, value=value), self.assertRaises(GuardFailure):
                        self.compare(old, new)

    def test_parent_adjacency_cannot_change_in_either_cut(self):
        for cut in ("old", "new"):
            old, new = self.pair()
            target = old if cut == "old" else new
            index = target["test_cases"].index(self.case(target, self.observer))
            target["test_cases"].insert(index, {"name": "intervening", "sql": "SELECT 1 AS value",
                                               "expect": {"rows": 1, "data": [{"value": 1}]}})
            with self.subTest(cut=cut), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_missing_or_renamed_actual_parent_and_observer_reject(self):
        for cut in ("old", "new"):
            for name in (self.parent, self.observer):
                for operation in ("remove", "rename"):
                    old, new = self.pair()
                    target = old if cut == "old" else new
                    case = self.case(target, name)
                    if operation == "remove":
                        target["test_cases"].remove(case)
                    else:
                        case["name"] += " changed"
                    with self.subTest(cut=cut, name=name, operation=operation), self.assertRaises(GuardFailure):
                        self.compare(old, new)

    def test_missing_registry_member_cannot_authorize_either_half(self):
        for missing in (self.parent, self.observer):
            records = dict(load_implementation_gap_migrations())
            del records[(self.path, missing, 1)]
            old, new = self.pair()
            with self.subTest(missing=missing), patch("check_sql_time_limit.load_implementation_gap_migrations", return_value=records):
                with self.assertRaises(GuardFailure):
                    self.compare(old, new)

    def test_parent_source_fixture_identity_and_observer_source_are_bound(self):
        for cut in ("old", "new"):
            for name in (self.parent, self.observer):
                for key, value in (("sql", "SELECT 1 AS value"), ("session_id", "other"),
                                   ("auth", "other"), ("syntax", "mysql")):
                    old, new = self.pair()
                    self.case(old if cut == "old" else new, name)[key] = value
                    with self.subTest(cut=cut, name=name, key=key), self.assertRaises(GuardFailure):
                        self.compare(old, new)
        old, new = self.pair()
        self.case(new, self.parent)["setup"][1]["sql"] += " "
        with self.assertRaises(GuardFailure):
            self.compare(old, new)

    def test_global_context_metadata_and_execution_prefix_are_bound(self):
        for change in ("setup", "metadata", "prefix_sql", "prefix_session"):
            old, new = self.pair()
            if change == "setup":
                new.setdefault("setup", []).append({"sql": "SELECT 1"})
            elif change == "metadata":
                new["metadata"]["database"] = "other"
            elif change == "prefix_sql":
                new["test_cases"][0]["sql"] += " "
            else:
                new["test_cases"][0]["session_id"] = "other"
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_no_transport_disguise_or_standalone_observer(self):
        old, new = self.pair()
        self.case(new, self.observer)["tds"] = {"statements": []}
        with self.assertRaises(GuardFailure):
            self.compare(old, new)
        old, new = self.pair()
        old["test_cases"] = [self.case(old, self.observer)]
        new["test_cases"] = [self.case(new, self.observer)]
        with self.assertRaises(GuardFailure):
            self.compare(old, new)

    def test_pair_admission_never_relaxes_budgets_disable_or_ci(self):
        for name in (self.parent, self.observer):
            for key, value in (("max_time", 2), ("max_plan_size", 200),
                               ("max_planner_time_ms", 2), ("threshold_ms", 2),
                               ("max_compile_phase_ms", {"bind": 2}),
                               ("max_compile_metrics", {"nodes": 2})):
                old, new = self.pair()
                before, after = self.case(old, name), self.case(new, name)
                baseline = {next(iter(value)): 1} if isinstance(value, dict) else 1
                before[key] = baseline
                after[key] = value
                with self.subTest(name=name, key=key), self.assertRaises(GuardFailure):
                    self.compare(old, new)
        for key in ("disabled", "ci"):
            old, new = self.pair()
            if key == "disabled":
                self.case(new, self.observer)[key] = True
            else:
                new["metadata"][key] = False
            with self.subTest(key=key), self.assertRaises(GuardFailure):
                self.compare(old, new)

    def test_loader_rejects_missing_mismatched_or_untyped_parent_authority(self):
        for change in ("missing", "digest", "identity", "critical", "occurrence", "unlink"):
            document = self.document()
            observer = next(r for r in document["migrations"] if r["name"] == self.observer)
            parent = next(r for r in document["migrations"] if r["name"] == self.parent)
            if change == "missing":
                document["migrations"].remove(parent)
            elif change == "digest":
                observer["parent"]["record_sha256"] = "0" * 64
            elif change == "identity":
                observer["parent"]["name"] = "other"
            elif change == "critical":
                observer["critical_required"] = 1
            elif change == "occurrence":
                parent["following_state"]["occurrence"] = True
            else:
                parent.pop("following_state")
            with self.subTest(change=change), self.assertRaises(GuardFailure):
                self.load_document(document)

    def test_loader_rejects_projection_loss_even_with_rehashed_expectation(self):
        document = self.document()
        observer = next(r for r in document["migrations"] if r["name"] == self.observer)
        for row in observer["new_expect"]["data"]:
            del row["masked"]
        observer["new_expect_sha256"] = policy_digest(observer["new_expect"])
        with self.assertRaises(GuardFailure):
            self.load_document(document)

    def test_loader_typed_hashes_reject_bool_integer_substitution(self):
        for prefix, field, value in (("old", "value", 1), ("new", "masked", 0)):
            document = self.document()
            observer = next(r for r in document["migrations"] if r["name"] == self.observer)
            observer[prefix + "_expect"]["data"][0][field] = value
            with self.subTest(prefix=prefix), self.assertRaises(GuardFailure):
                self.load_document(document)

    def test_policy_digest_handles_surrogates_and_distinguishes_scalar_types(self):
        self.assertEqual(len(policy_digest({"sql": "\ud800"})), 64)
        self.assertNotEqual(policy_digest(False), policy_digest(0))
        self.assertNotEqual(policy_digest(1), policy_digest(1.0))


if __name__ == "__main__":
    unittest.main()
