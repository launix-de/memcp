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
#
"""Protect SQL correctness and planner regression gates from being weakened."""

from __future__ import annotations

import argparse
import ast
import hashlib
import json
import math
import re
import subprocess
import sys
from collections import Counter
from functools import lru_cache
from pathlib import Path
from typing import Any

import yaml


EXPECTED_DEFAULT_MAX_TIME_SEC = 5.0
EXPECTED_DEFAULT_MAX_PLAN_SIZE = 200_000
EXPECTED_PERFORMANCE_REFERENCE_NS_PER_MIB = 450_000
EXPECTED_PERFORMANCE_CALIBRATION_SAMPLES = 5
EXPECTED_PERFORMANCE_SCALE_MIN = 1.0
EXPECTED_PERFORMANCE_SCALE_MAX = 16.0
EXPECTED_PERFORMANCE_CALIBRATION_ROUNDS = {
    "x86_64": 32,
    "aarch64": 16,
    "armv7l": 8,
    "other": 16,
}
EXPECTED_CALIBRATION_AST_SHA256 = "75b8cf16269b75974504e1fed684517dc42f4bc21c5f3ed4fa12d94bac6916ed"
MAPPING_BUDGETS = ("max_compile_phase_ms", "max_compile_metrics")
PROTECTED_POLICY_PATHS = (
    ".github/workflows/sql-regression-policy.yml",
    "tools/check_sql_time_limit.py",
    "tools/sql_implementation_gap_migrations.json",
)
PROTECTED_EXPECTATIONS = (
    "rows",
    "data",
    "contains",
    "not_contains",
    "result_contains",
    "result_not_contains",
    "error",
)


class GuardFailure(RuntimeError):
    pass


def fail(message: str) -> None:
    print(f"SQL regression guard failed: {message}", file=sys.stderr)
    sys.exit(1)


def numeric_constant(node: ast.AST) -> float | None:
    if (
        isinstance(node, ast.Constant)
        and isinstance(node.value, (int, float))
        and not isinstance(node.value, bool)
    ):
        return float(node.value)
    return None


def assigned_numeric_constant(tree: ast.AST, name: str) -> float:
    values: list[ast.AST] = []
    for node in ast.walk(tree):
        if not isinstance(node, ast.Assign):
            continue
        for target in node.targets:
            if isinstance(target, ast.Name) and target.id == name:
                values.append(node.value)
    if len(values) != 1:
        raise GuardFailure(f"run_sql_tests.py must define {name} exactly once")
    value = numeric_constant(values[0])
    if value is None:
        raise GuardFailure(f"{name} must be a numeric literal")
    return value


def assigned_literal(tree: ast.AST, name: str) -> Any:
    values: list[ast.AST] = []
    for node in ast.walk(tree):
        if not isinstance(node, ast.Assign):
            continue
        for target in node.targets:
            if isinstance(target, ast.Name) and target.id == name:
                values.append(node.value)
    if len(values) != 1:
        raise GuardFailure(f"run_sql_tests.py must define {name} exactly once")
    try:
        return ast.literal_eval(values[0])
    except (ValueError, TypeError) as exc:
        raise GuardFailure(f"{name} must be a literal") from exc


def check_runner(root: Path) -> None:
    runner = root / "run_sql_tests.py"
    required_paths = (
        runner,
        root / "git-pre-commit",
        root / ".github/workflows/test.yml",
    )
    if any(path.is_symlink() for path in required_paths):
        raise GuardFailure("runner, test hook, and required workflow must be regular files")
    source = runner.read_text(encoding="utf-8")
    for environment_override in ("MEMCP_MAX_TIME", "MEMCP_MAX_PLAN_SIZE"):
        if environment_override in source:
            raise GuardFailure(
                f"run_sql_tests.py must not allow {environment_override} to override a fixed regression limit"
            )
    tree = ast.parse(source, filename=str(runner))
    actual_time = assigned_numeric_constant(tree, "DEFAULT_MAX_TIME_SEC")
    if actual_time != EXPECTED_DEFAULT_MAX_TIME_SEC:
        raise GuardFailure(
            f"DEFAULT_MAX_TIME_SEC must remain the literal {EXPECTED_DEFAULT_MAX_TIME_SEC}; "
            "optimize slow queries before tightening it, and do not raise it"
        )
    actual_plan_size = assigned_numeric_constant(tree, "DEFAULT_MAX_PLAN_SIZE")
    if actual_plan_size != EXPECTED_DEFAULT_MAX_PLAN_SIZE:
        raise GuardFailure(
            f"DEFAULT_MAX_PLAN_SIZE must remain the literal {EXPECTED_DEFAULT_MAX_PLAN_SIZE}"
        )
    protected_constants = {
        "PERFORMANCE_REFERENCE_NS_PER_MIB": EXPECTED_PERFORMANCE_REFERENCE_NS_PER_MIB,
        "PERFORMANCE_CALIBRATION_SAMPLES": EXPECTED_PERFORMANCE_CALIBRATION_SAMPLES,
        "PERFORMANCE_SCALE_MIN": EXPECTED_PERFORMANCE_SCALE_MIN,
        "PERFORMANCE_SCALE_MAX": EXPECTED_PERFORMANCE_SCALE_MAX,
    }
    for name, expected in protected_constants.items():
        actual = assigned_numeric_constant(tree, name)
        if actual != expected:
            raise GuardFailure(
                f"{name} must remain the protected literal {expected}; "
                "do not weaken regression budgets through calibration"
            )
    actual_rounds = assigned_literal(tree, "PERFORMANCE_CALIBRATION_ROUNDS")
    if actual_rounds != EXPECTED_PERFORMANCE_CALIBRATION_ROUNDS:
        raise GuardFailure(
            "PERFORMANCE_CALIBRATION_ROUNDS must remain the protected architecture mapping"
        )

    calibration_names = {
        "performance_architecture",
        "performance_scale_from_samples",
        "calibrate_performance_scale",
        "load_performance_scale",
        "publish_performance_scale",
        "scaled_wall_clock_limit_ms",
        "scaled_compile_time_limit_ms",
        "planner_time_limit_with_tolerance_ms",
    }
    calibration_nodes = [
        node
        for node in tree.body
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))
        and node.name in calibration_names
    ]
    if {node.name for node in calibration_nodes} != calibration_names:
        raise GuardFailure("run_sql_tests.py is missing protected calibration functions")
    calibration_ast = "\n".join(
        ast.dump(node, annotate_fields=True, include_attributes=False)
        for node in calibration_nodes
    )
    calibration_digest = hashlib.sha256(calibration_ast.encode("utf-8")).hexdigest()
    if calibration_digest != EXPECTED_CALIBRATION_AST_SHA256:
        raise GuardFailure(
            "performance calibration implementation changed; do not make a regression enlarge its own budget"
        )

    scale_calls = [
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.Call)
        and isinstance(node.func, ast.Name)
        and node.func.id == "scaled_wall_clock_limit_ms"
    ]
    scaled_assignments = [
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.Assign)
        and any(
            isinstance(target, ast.Name) and target.id == "hard_limit_ms"
            for target in node.targets
        )
        and isinstance(node.value, ast.Call)
        and isinstance(node.value.func, ast.Name)
        and node.value.func.id == "scaled_wall_clock_limit_ms"
    ]
    if len(scale_calls) != 1 or len(scaled_assignments) != 1:
        raise GuardFailure(
            "wall-clock machine scaling must apply exactly once to the max_time gate"
        )

    compile_scale_calls = [
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.Call)
        and isinstance(node.func, ast.Name)
        and node.func.id == "scaled_compile_time_limit_ms"
    ]
    planner_limit_assignments = [
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.Assign)
        and any(
            isinstance(target, ast.Name) and target.id == "planner_time_limit_ms"
            for target in node.targets
        )
        and isinstance(node.value, ast.Call)
        and isinstance(node.value.func, ast.Name)
        and node.value.func.id == "planner_time_limit_with_tolerance_ms"
    ]
    phase_limit_assignments = [
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.Assign)
        and any(
            isinstance(target, ast.Name) and target.id == "limit_ms"
            for target in node.targets
        )
        and isinstance(node.value, ast.Call)
        and isinstance(node.value.func, ast.Name)
        and node.value.func.id == "scaled_compile_time_limit_ms"
    ]
    if (
        len(compile_scale_calls) != 2
        or len(planner_limit_assignments) != 1
        or len(phase_limit_assignments) != 1
    ):
        raise GuardFailure(
            "machine scaling must cover planner-total and compile-phase time gates exactly once"
        )
    for unscaled_gate in (
        "plan_size_limit",
        "compile_metric_limits",
    ):
        if re.search(rf"{unscaled_gate}[^\n]*performance_calibration", source):
            raise GuardFailure(
                f"{unscaled_gate} must remain independent of machine wall-clock calibration"
            )

    hook = (root / "git-pre-commit").read_text(encoding="utf-8")
    export_line = 'export MEMCP_TEST_PERFORMANCE_SCALE="$performance_scale"'
    if hook.count(export_line) != 1:
        raise GuardFailure(
            "git-pre-commit must publish exactly one pre-server performance calibration"
        )
    for variable in (
        "MEMCP_TEST_PERFORMANCE_ARCH",
        "MEMCP_TEST_PERFORMANCE_SCALE",
        "MEMCP_TEST_PERFORMANCE_MEASURED_NS",
        "MEMCP_TEST_PERFORMANCE_REFERENCE_NS",
    ):
        if hook.count(variable) != 1:
            raise GuardFailure(
                f"git-pre-commit must set {variable} exactly once from the protected calibration"
            )
    calibration_pos = hook.find("calibrate_performance_scale")
    server_pos = hook.find("start_supervisor")
    if calibration_pos < 0 or server_pos < 0 or calibration_pos > server_pos:
        raise GuardFailure(
            "git-pre-commit must calibrate before MemCP starts so regressions cannot enlarge their own allowance"
        )

    workflow_path = root / ".github/workflows/test.yml"
    workflow = load_suite(workflow_path.read_text(encoding="utf-8"), str(workflow_path))
    jobs = workflow.get("jobs", {})
    test_job = jobs.get("test", {}) if isinstance(jobs, dict) else {}
    steps = test_job.get("steps", []) if isinstance(test_job, dict) else []
    hook_steps = [
        step
        for step in steps
        if isinstance(step, dict) and step.get("run") == "bash git-pre-commit"
    ]
    if len(hook_steps) != 1 or hook_steps[0].get("continue-on-error") is True:
        raise GuardFailure("the required test workflow must execute git-pre-commit")


def load_suite(text: str, label: str) -> dict[str, Any]:
    try:
        value = yaml.safe_load(text) or {}
    except yaml.YAMLError as exc:
        raise GuardFailure(f"{label} is not valid YAML: {exc}") from exc
    if not isinstance(value, dict):
        raise GuardFailure(f"{label} must contain a YAML mapping")
    metadata = value.get("metadata", {})
    if metadata is None:
        metadata = {}
    if not isinstance(metadata, dict):
        raise GuardFailure(f"{label}: metadata must be a mapping")
    test_cases = value.get("test_cases", [])
    if test_cases is None:
        test_cases = []
    if not isinstance(test_cases, list) or any(
        not isinstance(case, dict) for case in test_cases
    ):
        raise GuardFailure(f"{label}: test_cases must be a list of mappings")
    value["metadata"] = metadata
    value["test_cases"] = test_cases
    return value


def finite_number(value: Any, label: str) -> float:
    if isinstance(value, bool):
        raise GuardFailure(f"{label} must be numeric, not boolean")
    try:
        result = float(value)
    except (TypeError, ValueError) as exc:
        raise GuardFailure(f"{label} must be numeric") from exc
    if not math.isfinite(result):
        raise GuardFailure(f"{label} must be finite")
    return result


def validate_budget_mapping(value: Any, label: str) -> None:
    if not isinstance(value, dict):
        raise GuardFailure(f"{label} must be a mapping")
    for key, limit in value.items():
        if finite_number(limit, f"{label}.{key}") <= 0:
            raise GuardFailure(
                f"{label}.{key} must be greater than zero; zero disables the regression gate"
            )


def validate_budget_container(container: dict[str, Any], label: str) -> None:
    if "max_time" in container:
        limit = finite_number(container["max_time"], f"{label}.max_time")
        if limit <= 0 or limit > EXPECTED_DEFAULT_MAX_TIME_SEC:
            raise GuardFailure(
                f"{label}.max_time must be greater than zero and at most {EXPECTED_DEFAULT_MAX_TIME_SEC}"
            )
    for key in ("max_plan_size", "max_planner_time_ms", "threshold_ms"):
        if key in container and finite_number(container[key], f"{label}.{key}") <= 0:
            raise GuardFailure(
                f"{label}.{key} must be greater than zero; zero disables the regression gate"
            )
    for key in MAPPING_BUDGETS:
        if key in container:
            validate_budget_mapping(container[key], f"{label}.{key}")


def validate_suite(suite: dict[str, Any], path: str) -> None:
    metadata = suite["metadata"]
    validate_budget_container(metadata, f"{path}:metadata")
    if metadata.get("disabled") is True:
        raise GuardFailure(
            f"{path}: metadata.disabled=true would skip the complete suite"
        )
    if metadata.get("ci") is False and not path.startswith("tests/performance/"):
        raise GuardFailure(
            f"{path}: metadata.ci=false is reserved for manual performance benchmarks"
        )
    for index, case in enumerate(suite["test_cases"]):
        name = case.get("name", f"case #{index + 1}")
        label = f"{path}:{name}"
        validate_budget_container(case, label)
        if case.get("disabled") is True:
            raise GuardFailure(
                f"{label} uses disabled=true; remove the test or make its failure visible"
            )


def read_head_suites(root: Path) -> dict[str, dict[str, Any]]:
    result: dict[str, dict[str, Any]] = {}
    for path in sorted((root / "tests").rglob("*.yaml")):
        relative = path.relative_to(root).as_posix()
        suite = load_suite(path.read_text(encoding="utf-8"), relative)
        validate_suite(suite, relative)
        result[relative] = suite
    return result


def git(root: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", *args],
        cwd=root,
        check=check,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )


def changed_test_paths(
    root: Path, base_ref: str
) -> list[tuple[str, str | None, str | None]]:
    output = git(
        root, "diff", "--name-status", "-M", f"{base_ref}...HEAD", "--", "tests"
    ).stdout
    changes: list[tuple[str, str | None, str | None]] = []
    for line in output.splitlines():
        parts = line.split("\t")
        status = parts[0]
        if status.startswith("R") and len(parts) == 3:
            changes.append(("R", parts[1], parts[2]))
        elif status == "A" and len(parts) == 2:
            changes.append(("A", None, parts[1]))
        elif status == "D" and len(parts) == 2:
            changes.append(("D", parts[1], None))
        elif len(parts) == 2:
            changes.append((status, parts[1], parts[1]))
    return changes


def load_base_suite(root: Path, base_ref: str, path: str) -> dict[str, Any]:
    result = git(root, "show", f"{base_ref}:{path}", check=False)
    if result.returncode != 0:
        raise GuardFailure(f"cannot read {path} from base commit {base_ref}")
    return load_suite(result.stdout, f"{base_ref}:{path}")


def numbered_cases(suite: dict[str, Any]) -> dict[tuple[Any, int], dict[str, Any]]:
    seen: Counter[Any] = Counter()
    result: dict[tuple[Any, int], dict[str, Any]] = {}
    for index, case in enumerate(suite["test_cases"]):
        name = case.get("name", f"case #{index + 1}")
        seen[name] += 1
        result[(name, seen[name])] = case
    return result


def effective_limit(case: dict[str, Any], metadata: dict[str, Any], key: str) -> float:
    if key in case:
        return finite_number(case[key], key)
    if key in metadata:
        return finite_number(metadata[key], key)
    if key == "max_time":
        return EXPECTED_DEFAULT_MAX_TIME_SEC
    if key == "max_plan_size":
        return float(EXPECTED_DEFAULT_MAX_PLAN_SIZE)
    return 0.0


def assert_not_relaxed(old: float, new: float, label: str) -> None:
    if old > 0 and (new <= 0 or new > old):
        new_text = "disabled" if new <= 0 else str(new)
        raise GuardFailure(
            f"{label} was relaxed from {old} to {new_text}; fix the regression instead of weakening its gate"
        )


def compare_mapping_budget(old: Any, new: Any, label: str) -> None:
    if not isinstance(old, dict):
        return
    new_mapping = new if isinstance(new, dict) else {}
    for key, old_value in old.items():
        old_limit = finite_number(old_value, f"{label}.{key}")
        new_limit = (
            finite_number(new_mapping[key], f"{label}.{key}")
            if key in new_mapping
            else 0.0
        )
        assert_not_relaxed(old_limit, new_limit, f"{label}.{key}")


def policy_digest(value: Any) -> str:
    """Hash typed JSON data; unlike Python equality, True is not the number 1."""
    encoded = json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True)
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


def implementation_gap_case_contract(case: dict[str, Any]) -> dict[str, Any]:
    # Oracle/NC are this migration's explicit changes. Existing independent
    # budget checks remain authoritative, including allowing tighter limits.
    independent = {"expect", "noncritical", "max_time", "max_plan_size",
                   "max_planner_time_ms", "threshold_ms", *MAPPING_BUDGETS}
    return {key: value for key, value in case.items() if key not in independent}


def implementation_gap_context(suite: dict[str, Any], index: int) -> str:
    metadata = {key: value for key, value in suite.get("metadata", {}).items()
                if key not in ("max_time", "max_plan_size")}
    return policy_digest({
        "metadata": metadata,
        "setup": suite.get("setup", []),
        "prefix": [implementation_gap_case_contract(case)
                   for case in suite["test_cases"][:index]],
    })


def exact_sql_rows(expect: Any) -> bool:
    return (isinstance(expect, dict) and set(expect) == {"rows", "data"}
            and type(expect["rows"]) is int and expect["rows"] > 0
            and isinstance(expect["data"], list) and len(expect["data"]) == expect["rows"]
            and all(isinstance(row, dict) and row for row in expect["data"]))


@lru_cache(maxsize=1)
def load_implementation_gap_migrations() -> dict[tuple[str, str, int], dict[str, Any]]:
    # Always load beside THIS trusted checker, never from --root/candidate.
    path = Path(__file__).with_name("sql_implementation_gap_migrations.json")
    try:
        document = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise GuardFailure(f"cannot read trusted implementation-gap migrations: {exc}") from exc
    if (not isinstance(document, dict) or type(document.get("version")) is not int
            or document["version"] != 1 or not isinstance(document.get("migrations"), list)):
        raise GuardFailure("invalid implementation-gap migration format")
    migrations = {}
    for record in document["migrations"]:
        if not isinstance(record, dict):
            raise GuardFailure("implementation-gap migration must be a mapping")
        identity = (record.get("path"), record.get("name"), record.get("occurrence"))
        path, name, occurrence = identity
        if (not isinstance(path, str) or not path.startswith("tests/")
                or not path.endswith(".yaml") or ".." in Path(path).parts
                or not isinstance(name, str) or not name
                or type(occurrence) is not int or occurrence < 1 or identity in migrations):
            raise GuardFailure("invalid or duplicate implementation-gap migration identity")
        if record.get("kind") == "tds-suite":
            # A mixed transport sequence cannot use the ordinary one-statement
            # migration. Its separately reviewed split locks the ENTIRE old/new
            # suite, including child oracles, fixtures, sessions and critical cases.
            for key in ("old_suite_sha256", "new_suite_sha256", "old_case_sha256", "new_case_sha256"):
                if not isinstance(record.get(key), str) or not re.fullmatch(r"[0-9a-f]{64}", record[key]):
                    raise GuardFailure(f"{identity} has an invalid {key}")
            review = record.get("review_patch")
            if (record.get("syntax") != "tsql" or not isinstance(review, str)
                    or not review.startswith("tests/") or not review.endswith(".patch")
                    or ".." in Path(review).parts
                    or not all(isinstance(record.get(key), str) and record[key]
                               for key in ("reason", "reference"))):
                raise GuardFailure(f"{identity} lacks its exact transport-suite review")
            migrations[identity] = record
            continue
        kind = record.get("kind", "sql")
        if kind not in ("sql", "scm", "sql-following-state"):
            raise GuardFailure(f"{identity} has an unknown migration kind")
        if type(record.get("critical_required", False)) is not bool:
            raise GuardFailure(f"{identity} has an invalid critical_required flag")
        old, positive = record.get("old_expect"), record.get("new_expect")
        if kind == "sql-following-state":
            parent = record.get("parent")
            if (record.get("critical_required") is not True
                    or not exact_sql_rows(old) or not exact_sql_rows(positive)
                    or not isinstance(parent, dict) or set(parent) != {"name", "occurrence", "record_sha256"}
                    or not isinstance(parent["name"], str) or not parent["name"]
                    or type(parent["occurrence"]) is not int or parent["occurrence"] < 1
                    or not isinstance(parent["record_sha256"], str)
                    or not re.fullmatch(r"[0-9a-f]{64}", parent["record_sha256"])):
                raise GuardFailure(f"{identity} needs its exact critical following-state parent")
            old_fields = set(old["data"][0])
            new_fields = set(positive["data"][0])
            if (not old_fields <= new_fields
                    or any(set(row) != old_fields for row in old["data"])
                    or any(set(row) != new_fields for row in positive["data"])
                    or any(record.get(prefix + "_expect_sha256") != policy_digest(record[prefix + "_expect"])
                           for prefix in ("old", "new"))):
                raise GuardFailure(f"{identity} changed its complete typed following-state projection")
        elif (not isinstance(old, dict) or old.get("error") is not True
                or set(old) - {"error", "contains"}):
            raise GuardFailure(f"{identity} does not describe a plain missing-feature error")
        if kind == "scm":
            # This is an exact reviewed binder observation, never a transport
            # or generic unsupported-feature exception. Require its complete
            # typed result and mandatory critical status.
            if (record.get("critical_required") is not True
                    or not isinstance(positive, dict) or set(positive) != {"result"}
                    or not isinstance(positive["result"], list) or not positive["result"]):
                raise GuardFailure(f"{identity} needs an exact critical SCM result")
            if any(record.get(prefix + "_expect_sha256") != policy_digest(record[prefix + "_expect"])
                   for prefix in ("old", "new")):
                raise GuardFailure(f"{identity} has an invalid typed SCM expectation hash")
            source_key = "scm"
        else:
            source_key = "sql"
        rows = positive.get("rows") if isinstance(positive, dict) else None
        data = positive.get("data") if isinstance(positive, dict) else None
        if kind == "sql" and (not isinstance(positive, dict) or positive.get("error", False) is not False
                or set(positive) - {"error", "rows", "data"}
                or type(rows) is not int or rows < 0 or not isinstance(data, list)
                or len(data) != rows or any(not isinstance(row, dict) or not row for row in data)):
            raise GuardFailure(f"{identity} needs an exact reviewed rows/data oracle")
        for key in ("old_" + source_key + "_sha256", "new_" + source_key + "_sha256", "old_context_sha256", "new_context_sha256",
                    "old_case_sha256", "new_case_sha256"):
            if not isinstance(record.get(key), str) or not re.fullmatch(r"[0-9a-f]{64}", record[key]):
                raise GuardFailure(f"{identity} has an invalid {key}")
        if not all(isinstance(record.get(key), str) and record[key]
                   for key in ("syntax", "reason", "reference")):
            raise GuardFailure(f"{identity} lacks its reviewed dialect/derivation/reference")
        migrations[identity] = record
    for identity, record in migrations.items():
        if "following_state" in record:
            child = record["following_state"]
            if (record.get("kind", "sql") != "sql" or record.get("critical_required") is not True
                    or not isinstance(child, dict) or set(child) != {"name", "occurrence"}
                    or not isinstance(child["name"], str) or not child["name"]
                    or type(child["occurrence"]) is not int or child["occurrence"] < 1):
                raise GuardFailure(f"{identity} has an invalid following-state authorization")
            observer = migrations.get((identity[0], child["name"], child["occurrence"]))
            if (observer is None or observer.get("kind") != "sql-following-state"
                    or observer["parent"] != {"name": identity[1], "occurrence": identity[2],
                                               "record_sha256": policy_digest(record)}):
                raise GuardFailure(f"{identity} lost its exact following-state authorization")
        if record.get("kind") == "sql-following-state":
            parent = record["parent"]
            producer = migrations.get((identity[0], parent["name"], parent["occurrence"]))
            if (producer is None or producer.get("following_state") != {"name": identity[1], "occurrence": identity[2]}
                    or policy_digest(producer) != parent["record_sha256"]):
                raise GuardFailure(f"{identity} lost its reviewed parent migration")
    return migrations


def reviewed_following_state_pair(record: dict[str, Any], path: str,
                                  old_suite: dict[str, Any], new_suite: dict[str, Any],
                                  old_index: int, new_index: int) -> bool:
    """Only an exact adjacent SQL error migration can change this positive state."""
    migrations = load_implementation_gap_migrations()
    observer_call = record.get("kind") == "sql-following-state"
    parent = (migrations.get((path, record["parent"]["name"], record["parent"]["occurrence"]))
              if observer_call else record)
    if parent is None or parent.get("kind", "sql") != "sql" or parent.get("critical_required") is not True:
        return False
    child = parent.get("following_state")
    if not isinstance(child, dict):
        return False
    observer = migrations.get((path, child.get("name"), child.get("occurrence")))
    if (observer is None or observer.get("kind") != "sql-following-state"
            or observer.get("critical_required") is not True
            or observer.get("parent") != {"name": parent["name"], "occurrence": parent["occurrence"],
                                          "record_sha256": policy_digest(parent)}):
        return False
    for suite, index, prefix in ((old_suite, old_index, "old"), (new_suite, new_index, "new")):
        parent_index = index - 1 if observer_call else index
        if parent_index < 0 or parent_index + 1 >= len(suite["test_cases"]):
            return False
        identities = list(numbered_cases(suite))
        for offset, item in ((0, parent), (1, observer)):
            position = parent_index + offset
            case = suite["test_cases"][position]
            if (identities[position] != (item["name"], item["occurrence"])
                    or type(case.get("noncritical", False)) is not bool or case.get("noncritical", False)
                    or any(key in case for key in ("scm", "steps", "tds_probe", "tds"))
                    or not isinstance(case.get("sql"), str)
                    or policy_digest(case["sql"]) != item[prefix + "_sql_sha256"]
                    or policy_digest(case.get("expect")) != policy_digest(item[prefix + "_expect"])
                    or policy_digest(implementation_gap_case_contract(case)) != item[prefix + "_case_sha256"]
                    or case.get("syntax", suite.get("metadata", {}).get("syntax", "mysql")) != item["syntax"]
                    or implementation_gap_context(suite, position) != item[prefix + "_context_sha256"]):
                return False
    return True


def reviewed_implementation_gap(
    old_case: dict[str, Any], new_case: dict[str, Any], path: str, occurrence: int,
    old_suite: dict[str, Any], new_suite: dict[str, Any], old_index: int, new_index: int,
) -> bool:
    record = load_implementation_gap_migrations().get((path, old_case.get("name"), occurrence))
    if record is None:
        return False
    if record.get("kind") == "sql-following-state" or "following_state" in record:
        return reviewed_following_state_pair(record, path, old_suite, new_suite, old_index, new_index)
    if record.get("kind") == "tds-suite":
        # No statement-level transport exemption: only these complete reviewed
        # before/after execution trees can change the historical mixed case.
        if any(not isinstance(case.get("tds"), dict) or "sql" in case
               for case in (old_case, new_case)):
            return False
        return all(policy_digest(value) == record[key] for key, value in (
            ("old_suite_sha256", old_suite), ("new_suite_sha256", new_suite),
            ("old_case_sha256", old_case), ("new_case_sha256", new_case)))
    source_key = "scm" if record.get("kind") == "scm" else "sql"
    excluded = ("sql", "steps", "tds_probe", "tds") if source_key == "scm" else ("scm", "steps", "tds_probe")
    if any(key in case for case in (old_case, new_case) for key in excluded):
        return False
    if type(new_case.get("noncritical", False)) is not bool:
        return False
    if record.get("critical_required", False) and new_case.get("noncritical", False):
        return False
    for case, suite, prefix, index in ((old_case, old_suite, "old", old_index),
                                       (new_case, new_suite, "new", new_index)):
        if (not isinstance(case.get(source_key), str)
                or policy_digest(case[source_key]) != record[prefix + "_" + source_key + "_sha256"]
                or policy_digest(case.get("expect")) != policy_digest(record[prefix + "_expect"])
                or policy_digest(implementation_gap_case_contract(case)) != record[prefix + "_case_sha256"]
                or case.get("syntax", suite.get("metadata", {}).get("syntax", "mysql")) != record["syntax"]
                or implementation_gap_context(suite, index) != record[prefix + "_context_sha256"]):
            return False
    return True


def compare_expectations(
    old_case: dict[str, Any], new_case: dict[str, Any], label: str,
    implementation_gap: bool = False,
) -> None:
    old_expect = old_case.get("expect")
    new_expect = new_case.get("expect")
    if not isinstance(old_expect, dict):
        return
    if not isinstance(new_expect, dict):
        raise GuardFailure(f"{label} removed its expectation mapping")
    if old_expect.get("error") is True and new_expect.get("error") is not True and not implementation_gap:
        raise GuardFailure(f"{label} changed an error contract without an exact reviewed implementation-gap migration")
    if not old_expect.get("error") and new_expect.get("error") and old_expect:
        raise GuardFailure(f"{label} would bypass positive assertions by expecting an error")
    for key in PROTECTED_EXPECTATIONS:
        if key in old_expect and key not in new_expect:
            if implementation_gap and key in ("error", "contains"):
                continue
            raise GuardFailure(
                f"{label} removed expect.{key}; retain an equally strong correctness assertion"
            )


def compare_suites(old: dict[str, Any], new: dict[str, Any], label: str) -> None:
    old_metadata = old["metadata"]
    new_metadata = new["metadata"]
    if old_metadata.get("ci", True) is not False and new_metadata.get("ci") is False:
        raise GuardFailure(
            f"{label} changed metadata.ci to false and would disappear from CI"
        )
    if (
        old_metadata.get("disabled") is not True
        and new_metadata.get("disabled") is True
    ):
        raise GuardFailure(f"{label} disabled an existing suite")
    for key in ("max_time", "max_plan_size"):
        old_limit = effective_limit({}, old_metadata, key)
        new_limit = effective_limit({}, new_metadata, key)
        assert_not_relaxed(old_limit, new_limit, f"{label}:metadata.{key}")

    old_cases = numbered_cases(old)
    new_cases = numbered_cases(new)
    old_positions = {identity: index for index, identity in enumerate(old_cases)}
    new_positions = {identity: index for index, identity in enumerate(new_cases)}
    for identity, old_case in old_cases.items():
        name, occurrence = identity
        case_label = f"{label}:{name}" + (
            f" occurrence {occurrence}" if occurrence > 1 else ""
        )
        if identity not in new_cases:
            raise GuardFailure(
                f"{case_label} was deleted; preserve the regression or move it unchanged"
            )
        new_case = new_cases[identity]
        implementation_gap = reviewed_implementation_gap(
            old_case, new_case, label, occurrence, old, new,
            old_positions[identity], new_positions[identity],
        )
        record = load_implementation_gap_migrations().get((label, name, occurrence))
        if (record is not None and record.get("kind") == "sql-following-state"
                and policy_digest(old_case.get("expect")) != policy_digest(new_case.get("expect"))
                and not implementation_gap):
            raise GuardFailure(f"{case_label} changed its positive state without its exact reviewed adjacent parent")
        if (
            old_case.get("noncritical") is not True
            and new_case.get("noncritical") is True
            and not implementation_gap
        ):
            raise GuardFailure(f"{case_label} was changed from critical to noncritical")
        if old_case.get("disabled") is not True and new_case.get("disabled") is True:
            raise GuardFailure(f"{case_label} was disabled")
        for key in ("max_time", "max_plan_size", "max_planner_time_ms"):
            old_limit = effective_limit(old_case, old_metadata, key)
            new_limit = effective_limit(new_case, new_metadata, key)
            assert_not_relaxed(old_limit, new_limit, f"{case_label}.{key}")
        old_threshold = effective_limit(old_case, old_metadata, "threshold_ms")
        new_threshold = effective_limit(new_case, new_metadata, "threshold_ms")
        if old_threshold <= 0 < new_threshold:
            raise GuardFailure(
                f"{case_label} added threshold_ms and would become exempt from hard time and plan-size gates"
            )
        assert_not_relaxed(old_threshold, new_threshold, f"{case_label}.threshold_ms")
        for key in MAPPING_BUDGETS:
            compare_mapping_budget(
                old_case.get(key), new_case.get(key), f"{case_label}.{key}"
            )
        compare_expectations(old_case, new_case, case_label, implementation_gap)


def added_planner_lines(root: Path, base_ref: str) -> list[tuple[int | None, str]]:
    output = git(
        root,
        "diff",
        "--unified=0",
        f"{base_ref}...HEAD",
        "--",
        "lib/queryplan.scm",
    ).stdout
    line_number: int | None = None
    result: list[tuple[int | None, str]] = []
    for line in output.splitlines():
        match = re.match(r"@@ -[^ ]+ \+(\d+)", line)
        if match:
            line_number = int(match.group(1))
            continue
        if line.startswith("+") and not line.startswith("+++"):
            result.append((line_number, line[1:]))
            if line_number is not None:
                line_number += 1
        elif line_number is not None and not line.startswith("-"):
            line_number += 1
    return result


def check_added_planner_lines(lines: list[tuple[int | None, str]]) -> None:
    mutating_emission = re.compile(
        r"(?:\(quote\s+|\(symbol\s+|['(])([A-Za-z0-9_-]+_mut)\b"
    )
    for line_number, line in lines:
        location = f"lib/queryplan.scm:{line_number or '?'}"
        if "scan_order_point" in line:
            raise GuardFailure(
                f"{location} reintroduces retired scan_order_point; optimize the existing scan_order implementation"
            )
        match = mutating_emission.search(line)
        if match:
            raise GuardFailure(
                f"{location} emits mutable operator {match.group(1)}; emit the functional API and let the optimizer choose mutation"
            )


def check_base_regressions(
    root: Path, base_ref: str, head_suites: dict[str, dict[str, Any]]
) -> None:
    git(root, "rev-parse", "--verify", f"{base_ref}^{{commit}}")
    for status, old_path, new_path in changed_test_paths(root, base_ref):
        # The runner discovers *.yaml suites. PHP fixtures and documentation
        # under tests/ are not SQL suites. Check the OLD suffix so renaming a
        # protected YAML suite to another extension still fails as a deletion.
        if old_path is None or not old_path.endswith(".yaml"):
            continue
        old_suite = load_base_suite(root, base_ref, old_path)
        if new_path is None or new_path not in head_suites:
            raise GuardFailure(
                f"{old_path} was deleted; CI regression suites must not disappear"
            )
        compare_suites(old_suite, head_suites[new_path], new_path)
    check_added_planner_lines(added_planner_lines(root, base_ref))

    # The pull_request_target policy runs this checker from the trusted base
    # revision.  Once bootstrapped, a PR cannot rewrite either that workflow or
    # the checker that defines the policy it is being judged by.
    policy_path = PROTECTED_POLICY_PATHS[0]
    policy_exists = subprocess.run(
        ["git", "cat-file", "-e", f"{base_ref}:{policy_path}"],
        cwd=root,
        capture_output=True,
        check=False,
    ).returncode == 0
    if policy_exists:
        for path in PROTECTED_POLICY_PATHS:
            if (root / path).is_symlink():
                raise GuardFailure(f"{path} must be a regular protected policy file")
            base_content = git(root, "show", f"{base_ref}:{path}").stdout
            head_content = (root / path).read_text(encoding="utf-8")
            if head_content != base_content:
                raise GuardFailure(
                    f"{path} is protected policy code; obtain explicit maintainer approval "
                    "and use the administrative policy-update procedure"
                )


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--base-ref", help="compare regression gates with this PR base commit"
    )
    parser.add_argument(
        "--root", type=Path, default=Path(__file__).resolve().parents[1]
    )
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    root = args.root.resolve()
    try:
        check_runner(root)
        head_suites = read_head_suites(root)
        if args.base_ref:
            check_base_regressions(root, args.base_ref, head_suites)
    except (GuardFailure, subprocess.CalledProcessError) as exc:
        fail(str(exc))
    comparison = (
        f" and no gates were weakened from {args.base_ref}" if args.base_ref else ""
    )
    print(
        f"SQL regression guard passed: defaults are fixed, YAML gates are active{comparison}"
    )


if __name__ == "__main__":
    main()
