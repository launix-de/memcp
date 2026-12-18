#!/usr/bin/env python3
#
# Copyright (C) 2023-2026  Carl-Philip Hänsch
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
"""
MemCP SQL Test Runner (Optimized)

Runs structured SQL/SPARQL tests from YAML files.
- Declarative tests
- Unified execution path
- Compact success logging, verbose failure logging

Requirements (pip): requests, PyYAML
If missing, create a venv and install, e.g.:
  python3 -m venv .venv && . .venv/bin/activate && pip install -U requests PyYAML
"""

import itertools
import sys
import os
import threading
import fcntl
from concurrent.futures import ThreadPoolExecutor, as_completed

# Dependency checks with clear install hints
try:
    import yaml  # PyYAML
except Exception as e:
    print("Missing dependency: PyYAML (module 'yaml').")
    print("Install with: pip install -U PyYAML")
    sys.exit(2)

try:
    import requests
except Exception as e:
    print("Missing dependency: requests.")
    print("Install with: pip install -U requests")
    sys.exit(2)

from collections import Counter
import json
import hashlib
import math
import platform
import socket
import statistics
import subprocess
import time
import multiprocessing
import re
import random
import shutil
import tempfile
from contextlib import ExitStack, contextmanager
import ctypes
import select
import signal
import struct
from pathlib import Path
from base64 import b64encode
from typing import Dict, List, Any, Optional, Tuple
from urllib.parse import quote, urlsplit

# CPU measurement helpers
NUM_CPUS = multiprocessing.cpu_count()

def get_process_cpu_times(pid: int) -> Optional[Tuple[float, float]]:
    """Get user and system CPU times for a process from /proc/[pid]/stat.
    Returns (utime + cutime, stime + cstime) in seconds, or None if unavailable."""
    try:
        with open(f'/proc/{pid}/stat', 'r') as f:
            parts = f.read().split()
            # Fields: utime(14), stime(15), cutime(16), cstime(17) - 1-indexed in docs, 0-indexed here
            utime = int(parts[13])  # user time
            stime = int(parts[14])  # system time
            cutime = int(parts[15])  # children user time
            cstime = int(parts[16])  # children system time
            # Convert from clock ticks to seconds (typically 100 Hz = 100 ticks/sec)
            hz = os.sysconf(os.sysconf_names['SC_CLK_TCK'])
            total_time = (utime + stime + cutime + cstime) / hz
            return total_time
    except:
        return None

def find_memcp_pid(base_url: str) -> Optional[int]:
    """Find the MemCP instance owned by this runner's HTTP endpoint."""
    try:
        port = int(base_url.rsplit(':', 1)[1])
        result = subprocess.run(
            ['pgrep', '-f', f'memcp.*--api-port={port}'],
            capture_output=True, text=True, timeout=2,
        )
        for pid_str in result.stdout.splitlines():
            if pid_str.strip():
                return int(pid_str.strip())
    except Exception:
        pass
    return None

def wait_for_performance_setup_quiescence(
    base_url: str, timeout: Optional[float] = None,
    sample_interval: float = 0.25, quiet_period: float = 1.0,
) -> bool:
    """Wait until asynchronous fixture rebuild work stops consuming CPU."""
    if timeout is None:
        timeout = PERF_SETUP_MAX_TIME_SEC
    pid = find_memcp_pid(base_url)
    if pid is None:
        return False
    started = time.monotonic()
    previous_at = started
    previous_cpu = get_process_cpu_times(pid)
    quiet_since = None
    while previous_cpu is not None and time.monotonic() - started < timeout:
        if ram_pressure_abort.wait(sample_interval):
            return False
        now = time.monotonic()
        current_cpu = get_process_cpu_times(pid)
        if current_cpu is None:
            return False
        cpu_fraction = max(0.0, current_cpu - previous_cpu) / max(0.001, now - previous_at)
        if cpu_fraction <= 0.05:
            quiet_since = quiet_since or now
            if now - quiet_since >= quiet_period:
                return True
        else:
            quiet_since = None
        previous_at, previous_cpu = now, current_cpu
    return False

def measure_cpu_load(pid: int, start_cpu: float, end_cpu: float, elapsed_sec: float) -> Optional[float]:
    """Calculate CPU load as percentage of total CPU capacity.
    Returns percentage where 100% = one core fully utilized, NUM_CPUS*100% = all cores."""
    if start_cpu is None or end_cpu is None or elapsed_sec <= 0:
        return None
    cpu_used = end_cpu - start_cpu
    # CPU load as percentage of wall time (100% = 1 core, 200% = 2 cores, etc.)
    return (cpu_used / elapsed_sec) * 100

# Global flag for connect-only mode
is_connect_only_mode = False


def observe_atomic_json(path: Path, duration_seconds: float) -> Tuple[int, Optional[str]]:
    """Read a live JSON file repeatedly and reject missing or partial generations."""
    deadline = time.monotonic() + duration_seconds
    reads = 0
    inotify_fd = -1
    libc = None
    try:
        libc = ctypes.CDLL(None, use_errno=True)
        libc.inotify_init1.argtypes = [ctypes.c_int]
        libc.inotify_init1.restype = ctypes.c_int
        libc.inotify_add_watch.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_uint32]
        libc.inotify_add_watch.restype = ctypes.c_int
        inotify_fd = libc.inotify_init1(os.O_NONBLOCK | os.O_CLOEXEC)
        if inotify_fd >= 0:
            watch_mask = 0x00000100 | 0x00000200 | 0x00000040 | 0x00000080
            if libc.inotify_add_watch(inotify_fd, os.fsencode(path.parent), watch_mask) < 0:
                os.close(inotify_fd)
                inotify_fd = -1

        while time.monotonic() < deadline:
            try:
                payload = path.read_bytes()
            except FileNotFoundError:
                if reads == 0:
                    time.sleep(0.001)
                    continue
                return reads, "file disappeared after a complete generation was observed"
            if not payload:
                return reads, "observed an empty generation"
            try:
                json.loads(payload)
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                return reads, f"observed a partial generation ({len(payload)} bytes): {exc}"
            reads += 1

            if inotify_fd >= 0 and select.select([inotify_fd], [], [], 0)[0]:
                events = os.read(inotify_fd, 64 * 1024)
                offset = 0
                while offset + 16 <= len(events):
                    _, mask, _, name_len = struct.unpack_from("iIII", events, offset)
                    offset += 16
                    name = events[offset:offset + name_len].split(b"\0", 1)[0]
                    offset += name_len
                    if name == os.fsencode(path.name) and mask & (0x00000100 | 0x00000200 | 0x00000040):
                        return reads, f"schema target was removed before replacement (inotify mask 0x{mask:x})"
    finally:
        if inotify_fd >= 0:
            os.close(inotify_fd)
    if reads == 0:
        return 0, "no schema generation was observed"
    return reads, None

# Performance test configuration
PERF_AB_MODE = os.environ.get("PERF_AB_MODE", "").strip().lower()
if PERF_AB_MODE not in ("", "record", "compare"):
    raise ValueError("PERF_AB_MODE must be 'record' or 'compare'")
PERF_TEST_ENABLED = os.environ.get("PERF_TEST", "0") == "1" or bool(PERF_AB_MODE)
PERF_CALIBRATE = os.environ.get("PERF_CALIBRATE", "0") == "1"  # reset baselines to current times
PERF_NORECALIBRATE = os.environ.get("PERF_NORECALIBRATE", "0") == "1"  # freeze row counts for bisecting
PERF_EXPLAIN = os.environ.get("PERF_EXPLAIN", "0") == "1"  # show query plans
PERF_BASELINE_FILE = os.environ.get("PERF_BASELINE_FILE", ".perf_baseline.json")
PERF_BASELINE_SEED = os.environ.get("PERF_BASELINE_SEED", "")
PERF_DEFAULT_REGRESSION_PCT = 20.0
PERF_TARGET_MIN_MS = 10000  # target minimum query time (10s)
PERF_TARGET_MAX_MS = 20000  # target maximum query time (20s)
PERF_SCALE_FACTOR = 1.3  # scale up/down by 30%
PERF_DEFAULT_ROWS = 10000  # default starting row count
PERF_MAX_RAM_FRACTION = 0.30  # abort when MemAvailable drops below (1 - fraction) of MemTotal
PERF_REPEAT = int(os.environ.get("PERF_REPEAT", "5"))
PERF_MIN_MEASURE_MS = float(os.environ.get("PERF_MIN_MEASURE_MS", "250"))
PERF_AB_JITTER_MS = float(os.environ.get("PERF_AB_JITTER_MS", "0"))
PERF_SETUP_MAX_TIME_SEC = float(os.environ.get("PERF_SETUP_MAX_TIME_SEC", "120"))
PERF_GATE_FILE = os.environ.get("PERF_GATE_FILE", ".perf_runner_gate.lock")
_perf_gate_context = threading.local()
# Wall-clock budgets are expressed for a reference CPU.  A fixed SHA-256
# workload, measured before MemCP starts in the full test hook, maps that budget
# to the current machine.  The workload is deliberately independent of MemCP:
# a query-engine regression must not make its own allowance larger.
PERFORMANCE_REFERENCE_NS_PER_MIB = 450_000
PERFORMANCE_CALIBRATION_SAMPLES = 5
PERFORMANCE_SCALE_MIN = 1.0
PERFORMANCE_SCALE_MAX = 16.0
PLANNER_TIME_TOLERANCE_FACTOR = 1.2
# Repeat full, uncached EXPLAIN COMPILE passes on the same fixture. Timing
# budgets apply to their mean; structural limits apply to every pass.
COMPILE_TIMING_SAMPLES = 11
PERFORMANCE_CALIBRATION_ROUNDS = {
    "x86_64": 32,
    "aarch64": 16,
    "armv7l": 8,
    "other": 16,
}
PERFORMANCE_SCALE_ENV = "MEMCP_TEST_PERFORMANCE_SCALE"
PERFORMANCE_ARCH_ENV = "MEMCP_TEST_PERFORMANCE_ARCH"
PERFORMANCE_MEASURED_NS_ENV = "MEMCP_TEST_PERFORMANCE_MEASURED_NS"
PERFORMANCE_REFERENCE_NS_ENV = "MEMCP_TEST_PERFORMANCE_REFERENCE_NS"
# Hard wall-clock limit per query — a GENEROUS backstop, not a precise gate.
# Wall-clock is hardware-dependent (a Raspberry Pi is ~10x slower), so this is
# only meant to catch gross runaways. The default gives a fast query (<100ms
# here, <1s on a Pi) ample room while still tripping on multi-second runaways.
# Per-case `max_time` / suite `metadata.max_time` override it.
DEFAULT_MAX_TIME_SEC = 5.0
# Hard limit on the serialized query-plan size (characters of the EXPLAIN
# output). THIS is the hardware-independent detector for compile-time
# blow-ups: a cubic/exponential planner regression produces a cubic/exponential
# plan-node count regardless of CPU speed. A correct plan for a nested query is
# a few KB; the observed nested-correlated-subselect blow-up was 342 KB / 1578
# helper nodes. Per-case `max_plan_size` / suite `metadata.max_plan_size`
# override it. Limits must stay positive so individual suites cannot disable
# the regression gate.
DEFAULT_MAX_PLAN_SIZE = 200000
MEMCP_START_TIMEOUT = int(os.environ.get("MEMCP_START_TIMEOUT", "180"))
RUNNER_CONFIG_LOCK_FILE = f"{PERF_BASELINE_FILE}.lock"
RUNNER_META_KEY = "_runner"
FAILURE_MAP_KEY = "failures"
CI_WORKLOAD_KEY = "_ci_workload"


class PerformanceGate:
    """Let fixture requests overlap, but give timed queries an exclusive window."""

    def __init__(self, exclusive: bool = False):
        self.exclusive = exclusive
        self.gate = None

    def __enter__(self):
        if not PERF_TEST_ENABLED or getattr(_perf_gate_context, "exclusive", False):
            return self
        self.gate = open(PERF_GATE_FILE, "a", encoding="utf-8")
        fcntl.flock(
            self.gate.fileno(), fcntl.LOCK_EX if self.exclusive else fcntl.LOCK_SH
        )
        _perf_gate_context.exclusive = self.exclusive
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        if self.gate is not None:
            _perf_gate_context.exclusive = False
            fcntl.flock(self.gate.fileno(), fcntl.LOCK_UN)
            self.gate.close()


def performance_server_gate(exclusive: bool = False) -> PerformanceGate:
    return PerformanceGate(exclusive)


def performance_architecture(machine: Optional[str] = None) -> str:
    """Return the stable calibration profile for the execution architecture."""
    value = (machine or platform.machine()).strip().lower()
    aliases = {"amd64": "x86_64", "arm64": "aarch64", "armv6l": "armv7l"}
    value = aliases.get(value, value)
    return value if value in PERFORMANCE_CALIBRATION_ROUNDS else "other"


def performance_scale_from_samples(architecture: str, samples_ns: List[int]) -> Dict[str, Any]:
    """Build a bounded machine scale from fixed-work calibration samples."""
    profile = performance_architecture(architecture)
    if not samples_ns or any(sample <= 0 for sample in samples_ns):
        raise ValueError("performance calibration requires positive samples")
    measured_ns = int(statistics.median(samples_ns))
    reference_ns = PERFORMANCE_REFERENCE_NS_PER_MIB * PERFORMANCE_CALIBRATION_ROUNDS[profile]
    raw_scale = measured_ns / reference_ns
    if raw_scale > PERFORMANCE_SCALE_MAX:
        raise ValueError(
            f"performance calibration {raw_scale:.2f}x exceeds supported maximum "
            f"{PERFORMANCE_SCALE_MAX:.0f}x"
        )
    return {
        "architecture": profile,
        "scale": max(PERFORMANCE_SCALE_MIN, raw_scale),
        "measured_ns": measured_ns,
        "reference_ns": reference_ns,
    }


def calibrate_performance_scale(machine: Optional[str] = None) -> Dict[str, Any]:
    """Measure fixed CPU work without executing any MemCP or test code."""
    profile = performance_architecture(machine)
    rounds = PERFORMANCE_CALIBRATION_ROUNDS[profile]
    payload = bytes(range(256)) * 4096  # exactly one MiB

    # Warm caches and crypto dispatch before collecting the robust median.
    hashlib.sha256(payload).digest()
    samples_ns = []
    for _sample in range(PERFORMANCE_CALIBRATION_SAMPLES):
        started_ns = time.perf_counter_ns()
        for _round in range(rounds):
            hashlib.sha256(payload).digest()
        samples_ns.append(time.perf_counter_ns() - started_ns)
    return performance_scale_from_samples(profile, samples_ns)


def load_performance_scale() -> Dict[str, Any]:
    """Load the hook's pre-server calibration or measure one for direct runs."""
    serialized = os.environ.get(PERFORMANCE_SCALE_ENV)
    if serialized is None:
        return calibrate_performance_scale()

    profile = performance_architecture(os.environ.get(PERFORMANCE_ARCH_ENV, ""))
    if profile != performance_architecture():
        raise ValueError("performance calibration architecture does not match this machine")
    scale = float(serialized)
    measured_ns = int(os.environ[PERFORMANCE_MEASURED_NS_ENV])
    reference_ns = int(os.environ[PERFORMANCE_REFERENCE_NS_ENV])
    expected_reference = PERFORMANCE_REFERENCE_NS_PER_MIB * PERFORMANCE_CALIBRATION_ROUNDS[profile]
    if reference_ns != expected_reference:
        raise ValueError("performance calibration reference does not match the protected constant")
    expected_scale = max(PERFORMANCE_SCALE_MIN, measured_ns / reference_ns)
    if not (PERFORMANCE_SCALE_MIN <= scale <= PERFORMANCE_SCALE_MAX):
        raise ValueError("performance calibration scale is outside protected bounds")
    if not math.isclose(scale, expected_scale, rel_tol=1e-9, abs_tol=1e-12):
        raise ValueError("performance calibration scale does not match its measurements")
    return {
        "architecture": profile,
        "scale": scale,
        "measured_ns": measured_ns,
        "reference_ns": reference_ns,
    }


def publish_performance_scale(calibration: Dict[str, Any]) -> None:
    """Pass one pre-server calibration unchanged to suite subprocesses."""
    os.environ[PERFORMANCE_ARCH_ENV] = calibration["architecture"]
    os.environ[PERFORMANCE_SCALE_ENV] = format(calibration["scale"], ".17g")
    os.environ[PERFORMANCE_MEASURED_NS_ENV] = str(calibration["measured_ns"])
    os.environ[PERFORMANCE_REFERENCE_NS_ENV] = str(calibration["reference_ns"])


def scaled_wall_clock_limit_ms(seconds: float, calibration: Dict[str, Any]) -> float:
    """Translate a reference-machine wall-clock budget to this machine."""
    return seconds * 1000.0 * calibration["scale"]


def scaled_compile_time_limit_ms(reference_ms: float, calibration: Dict[str, Any]) -> float:
    """Translate a reference-machine compile budget to this machine."""
    return reference_ms * calibration["scale"]


def resolve_timing_samples(test_case: Dict[str, Any], is_perf_test: bool) -> int:
    """Return the number of measured repetitions for one test case."""
    if "repetitions" in test_case and "timing_samples" in test_case:
        raise ValueError("use either repetitions or timing_samples, not both")
    default = PERF_REPEAT if is_perf_test else 1
    raw = test_case.get("repetitions", test_case.get("timing_samples", default))
    if isinstance(raw, bool) or not isinstance(raw, int) or raw < 1:
        raise ValueError("repetitions must be a positive integer")
    return raw


def resolve_warmup_runs(test_case: Dict[str, Any], is_perf_test: bool) -> int:
    if not is_perf_test:
        return 0
    raw = test_case.get("warmup", 2)
    if raw is True:
        return 2
    if raw is False:
        return 0
    if isinstance(raw, bool) or not isinstance(raw, int) or raw < 0:
        raise ValueError("warmup must be a non-negative integer or boolean")
    return raw


def resolve_timing_aggregation(test_case: Dict[str, Any]) -> str:
    """A total measures a fixed cold-plus-warm workload, without discarded runs."""
    mode = test_case.get("timing_aggregation", "median")
    if mode not in ("median", "total"):
        raise ValueError("timing_aggregation must be median or total")
    group = test_case.get("timing_group")
    if group is not None and (not isinstance(group, str) or not group.strip() or mode != "total"):
        raise ValueError("timing_group requires a non-empty name and total aggregation")
    if mode == "total":
        if not any(key in test_case for key in ("repetitions", "timing_samples")):
            raise ValueError("total aggregation requires a fixed repetition count")
        resolve_timing_samples(test_case, True)
        if resolve_warmup_runs(test_case, True) != 0:
            raise ValueError("total aggregation requires warmup: 0; every execution is measured")
    return mode


def performance_measurement_ns(samples_ns: List[int], aggregation: str) -> float:
    if aggregation == "total":
        if not samples_ns:
            raise ValueError("performance measurement requires at least one sample")
        return float(sum(samples_ns))
    return performance_sample_ns(samples_ns)


def performance_case_key(spec_file: str, name: str) -> str:
    normalized = Path(spec_file).as_posix()
    marker = "tests/"
    position = normalized.rfind(marker)
    if position >= 0:
        normalized = normalized[position:]
    return f"{normalized}::{name}"


def performance_uses_row_template(test_case: Dict[str, Any]) -> bool:
    """Only executable case/setup templates can scale the measured fixture."""
    return any(
        isinstance(operation, dict)
        and isinstance(operation.get(language), str)
        and "{rows}" in operation[language]
        for operation, languages in (
            (test_case, ("sql", "scm", "sparql")),
            *((step, ("sql", "scm")) for step in test_case.get("setup", [])),
        )
        for language in languages
    )


# A commit that knowingly trades performance for something else (a correctness
# fix, a necessary architectural change) can say so explicitly instead of
# forcing a maintainer to bypass CI by hand. One line per accepted case, using
# the exact key `performance_case_key` already prints in a "Too slow" failure:
#
#   Perf-Regression-Accepted: tests/performance/foo.yaml::Some case name | why
#
# The key must match exactly -- no prefixes, no globs -- so a waiver can only
# ever cover the specific case it names. Waivers only ever come from the
# commit messages of the PR under review (see PERF_REGRESSION_WAIVERS_FILE
# below); there is no way to waive a case outside of that review, and the
# waiver's reason is permanently in `git log` for whoever reads it next.
PERF_REGRESSION_ACCEPTED_RE = re.compile(r"^Perf-Regression-Accepted:\s*(.+)$", re.MULTILINE)


def parse_perf_regression_waivers(commit_messages: str) -> Dict[str, str]:
    waivers: Dict[str, str] = {}
    for match in PERF_REGRESSION_ACCEPTED_RE.finditer(commit_messages or ""):
        rest = match.group(1).strip()
        if "|" in rest:
            key, reason = rest.split("|", 1)
            key, reason = key.strip(), reason.strip()
        else:
            key, reason = rest, ""
        if key:
            waivers[key] = reason
    return waivers


def load_perf_regression_waivers() -> Dict[str, str]:
    """Load accepted-regression waivers for this run, if any.

    Source: PERF_REGRESSION_WAIVERS_FILE, a file the CI workflow populates
    with `git log <base>..<head> --format=%B` for the PR under review.
    Unset (the default, including every local/manual run): no waivers, every
    regression fails exactly as before.
    """
    path = os.environ.get("PERF_REGRESSION_WAIVERS_FILE")
    if not path:
        return {}
    try:
        commit_messages = Path(path).read_text(encoding="utf-8", errors="replace")
    except OSError:
        return {}
    return parse_perf_regression_waivers(commit_messages)


def performance_case_fingerprint(
    test_case: Dict[str, Any], suite_setup: Any = None, suite_syntax: Any = None
) -> str:
    """Protect the measured workload while allowing timing-policy changes."""
    protected = {
        key: value for key, value in test_case.items()
        if (test_case.get("timing_aggregation") == "total"
            or key not in {"repetitions", "timing_samples", "warmup"})
    }
    payload = json.dumps(
        {"suite_setup": suite_setup or [], "suite_syntax": suite_syntax, "test": protected},
        sort_keys=True, separators=(",", ":"),
    )
    return hashlib.sha256(payload.encode("utf-8")).hexdigest()


def revision_specific_scm(test_case: Dict[str, Any], spec_file: str) -> str:
    """Resolve an ABI-bound SCM probe from the worktree under measurement."""
    scm_code = test_case.get("scm")
    if PERF_AB_MODE != "record" or not test_case.get("revision_specific_scm"):
        return scm_code
    worktree = os.environ.get("MEMCP_TEST_WORKTREE")
    if not worktree:
        raise ValueError("revision_specific_scm requires MEMCP_TEST_WORKTREE in A/B record mode")
    normalized = Path(spec_file).as_posix()
    marker = "tests/"
    position = normalized.rfind(marker)
    relative = normalized[position:] if position >= 0 else normalized
    revision_spec = Path(worktree) / relative
    with revision_spec.open("r", encoding="utf-8") as handle:
        suite = yaml.safe_load(handle) or {}
    matches = [
        case.get("scm") for case in suite.get("test_cases", [])
        if isinstance(case, dict) and case.get("name") == test_case.get("name")
    ]
    if len(matches) != 1 or not isinstance(matches[0], str):
        raise ValueError(
            f"revision_specific_scm could not resolve one SCM case named {test_case.get('name')!r}"
        )
    return matches[0]


def scm_abi_fixture_sources(spec_file: str, spec: Dict[str, Any]) -> Dict[str, str]:
    """Use old SCM fixture source only when its exact call ABI is equivalent.

    A/B still uses the candidate's SQL, assertions, workload and timing policy.
    The old binary executes its own source, without a wrapper in measured code.
    Only neutral table flags/context, a literal cache domain with nil transaction,
    and empty runtime input arguments may differ. All other source tokens must
    match the historical fixture, including its SQL and measured work.
    """
    if PERF_AB_MODE != "record" or os.environ.get("PERF_FIXTURE_ROLE") != "A":
        return {}
    worktree = os.environ.get("MEMCP_TEST_WORKTREE")
    if not worktree:
        raise ValueError("baseline fixtures require MEMCP_TEST_WORKTREE")
    relative = performance_case_key(spec_file, "").split("::", 1)[0]
    revision_spec = Path(worktree) / relative
    if not revision_spec.is_file():
        return {}
    old_spec = yaml.safe_load(revision_spec.read_text()) or {}

    def sources(value):
        if isinstance(value, dict):
            for key, item in value.items():
                if key == "scm" and isinstance(item, str):
                    yield item
                else:
                    yield from sources(item)
        elif isinstance(value, list):
            for item in value:
                yield from sources(item)

    def tokens(source, table_flags=False, table_context=False,
               cache_domain=False, cache_context=False, runtime_inputs=False):
        # Strings/comments are indivisible. A migration never rewrites data.
        matches = list(re.finditer(
            r'"(?:\\.|[^"\\])*"|;[^\n]*|/\*.*?\*/|[()\']|[^\s()\'";]+',
            source, re.DOTALL,
        ))
        cursor = 0
        for match in matches:
            if source[cursor:match.start()].strip():
                return ("invalid SCM", source)
            cursor = match.end()
        if source[cursor:].strip():
            return ("invalid SCM", source)
        parts = [match.group() for match in matches
                 if not match.group().startswith((";", "/*"))]
        if not any((table_flags, table_context, cache_domain, cache_context, runtime_inputs)):
            return tuple(parts)
        ends, stack, quoted = {}, [], set()
        for i, part in enumerate(parts):
            if part == "(":
                literal = bool(stack and stack[-1][1]) or (i > 0 and parts[i - 1] == "'")
                literal = literal or parts[i:i+2] == ["(", "quote"]
                stack.append((i, literal))
                if literal:
                    quoted.add(i)
            elif part == ")":
                if not stack:
                    return tuple(parts)
                start, _ = stack.pop()
                ends[start] = i + 1
        if stack:
            return tuple(parts)

        def argument_end(i):
            while i < len(parts) and parts[i] == "'":
                i += 1
            return ends.get(i, i + 1)

        # A local binding, quoted reference or alias is not this API contract.
        # In particular, the first lambda formal can look like a call head.
        formals = set()
        for i in ends:
            if parts[i:i+3] == ["(", "lambda", "("]:
                formals.update(range(i + 2, ends[i + 2]))
        # Recognize the same table head in direct and constructed calls.
        # Quoting the entire expression still makes it data.
        table_calls, table_heads = {}, set()
        for i in ends:
            if i in quoted:
                continue
            for prefix in (["(", "table"], ["(", "list", "'", "table"],
                           ["(", "list", "(", "quote", "table", ")"]):
                if parts[i:i+len(prefix)] == prefix:
                    table_calls[i] = len(prefix)
                    table_heads.add(i + prefix.index("table"))
                    break
        apis = {"cached_parse", "sql_execute_formula", "table"}
        unshadowed = {api: all(
            i not in formals and (
                (i > 0 and parts[i - 1] == "(" and i - 1 not in quoted)
                or (api == "table" and i in table_heads)
            ) for i, part in enumerate(parts) if part == api
        ) for api in apis}
        markers = set()
        for i, end in ends.items():
            if i in quoted:
                continue
            arguments, cursor = [], i + 2
            while cursor < end - 1:
                arguments.append(cursor)
                cursor = argument_end(cursor)
            if cursor != end - 1:
                continue
            head = parts[i + 1] if i + 1 < end - 1 else ""
            if ((cache_domain or cache_context) and head == "cached_parse"
                    and unshadowed[head] and len(arguments) in (9, 10)):
                domain, tx = arguments[1], arguments[-1]
                # A domain names a cache owner, independently of the parser.
                # Only omit known literal namespaces without a transaction.
                # The entire parser expression must still match the old file.
                domains = {'"sql"', '"psql"', '"tsql"', '"sparql"', '"parameter-plan-runtime"'}
                implicit = len(arguments) == 9
                if parts[domain] in domains and (implicit or parts[tx:end-1] == ["nil"]):
                    if cache_domain:
                        markers.add(domain)
                    if cache_context and not implicit:
                        markers.add(tx)
            if (runtime_inputs and head == "sql_execute_formula"
                    and unshadowed[head] and len(arguments) == 6):
                inputs = arguments[-1]
                if parts[inputs:end-1] in (["'", "(", ")"], ["(", "quote", "(", ")", ")"]):
                    markers.update(range(inputs, end - 1))
            if not (table_flags or table_context) or not unshadowed["table"]:
                continue
            prefix = table_calls.get(i)
            if prefix:
                arguments, cursor = [], i + prefix
                while cursor < end - 1:
                    arguments.append(cursor)
                    cursor = argument_end(cursor)
                if cursor != end - 1 or len(arguments) not in (4, 5):
                    continue
                if len(arguments) == 5:
                    context = arguments[-1]
                    if not table_context or parts[context:end-1] != ["nil"]:
                        continue
                    markers.add(context)
                if table_flags and all(parts[arguments[j]:arguments[j]+1] == ["false"] for j in (1, 3)):
                    markers.update((arguments[1], arguments[3]))
        return tuple(part for i, part in enumerate(parts) if i not in markers)

    old_sources = {tokens(source): source for source in sources(old_spec)}
    result = {}
    for source in sources(spec):
        before = tokens(source)
        for migrations in itertools.product((False, True), repeat=5):
            after = tokens(source, *migrations)
            if before != after and after in old_sources:
                result[source] = old_sources[after]
                break
    return result


def performance_regression_pct(test_case: Dict[str, Any], metadata: Dict[str, Any]) -> float:
    value = test_case.get(
        "max_regression_pct",
        metadata.get("max_regression_pct", PERF_DEFAULT_REGRESSION_PCT),
    )
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not 10 <= float(value) <= 30:
        raise ValueError("max_regression_pct must be from 10 through 30")
    return float(value)


def performance_ab_threshold_ms(
    baseline_time_per_repetition_ms: float,
    max_regression_pct: float,
    baseline_warmup: int,
    candidate_warmup: int,
    candidate_repetitions: int = 1,
    jitter_budget_ms: float = 0,
) -> float:
    warmup_bonus_pct = 100.0 if baseline_warmup > 0 and candidate_warmup == 0 else 0.0
    return baseline_time_per_repetition_ms * (
        1.0 + (max_regression_pct + warmup_bonus_pct) / 100.0
    ) + jitter_budget_ms / candidate_repetitions


def adaptive_measurement_complete(samples_ns: List[int]) -> bool:
    return (
        len(samples_ns) >= 5
        and performance_sample_ns(samples_ns) * len(samples_ns)
        >= PERF_MIN_MEASURE_MS * 1_000_000
    )


def performance_sample_ns(samples_ns: List[int]) -> float:
    """Return a robust per-repetition latency for a timed sample block."""
    if not samples_ns:
        raise ValueError("performance measurement requires at least one sample")
    return float(statistics.median(samples_ns))


def planner_time_limit_with_tolerance_ms(
    reference_budget_ms: float, calibration: Dict[str, Any]
) -> float:
    """Allow bounded cold-compile jitter without hiding complexity regressions."""
    return (
        scaled_compile_time_limit_ms(reference_budget_ms, calibration)
        * PLANNER_TIME_TOLERANCE_FACTOR
    )


def is_error_response(response: Optional[requests.Response]) -> bool:
    """Return whether the server returned an explicit SQL/SCM error."""
    # JSON row names and values may contain arbitrary error text. A legacy
    # HTTP-200 error is an unquoted protocol line, including one emitted after
    # already-streamed rows; it is never a substring of a successful JSON value.
    return response is not None and (
        response.status_code != 200
        or re.search(
            r"(?m)^[ \t]*(?:(?:(?:SQL|SCM) )?Error(?:[: \t\r]|$)|500 Internal Server Error:)",
            response.text,
        ) is not None
    )


def sql_request_is_retry_safe(query: str) -> bool:
    """Return whether replay after an unknown request outcome is harmless."""
    sql = re.sub(r"\A(?:\s|--[^\n]*(?:\n|\Z)|/\*.*?\*/)*", "", query, flags=re.DOTALL)
    match = re.match(r"([A-Za-z]+)", sql)
    if match is None:
        return False
    return match.group(1).upper() in {
        "SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN",
    }


def _load_runner_config() -> Dict[str, Any]:
    try:
        with open(PERF_BASELINE_FILE, 'r', encoding='utf-8') as f:
            data = json.load(f)
            return data if isinstance(data, dict) else {}
    except (FileNotFoundError, json.JSONDecodeError):
        return {}

def _write_runner_config(config: Dict[str, Any]) -> None:
    tmp_file = f"{PERF_BASELINE_FILE}.tmp"
    with open(tmp_file, 'w', encoding='utf-8') as f:
        json.dump(config, f, indent=2)
        f.write("\n")
    os.replace(tmp_file, PERF_BASELINE_FILE)


def initialize_performance_recording() -> None:
    config: Dict[str, Any] = {"schema_version": 1}
    if PERF_BASELINE_SEED:
        with open(PERF_BASELINE_SEED, 'r', encoding='utf-8') as handle:
            seed = json.load(handle)
        if seed.get("schema_version") != 1:
            raise ValueError("performance baseline seed has an unsupported schema")
        default_rows = seed.get("default_rows", PERF_DEFAULT_ROWS)
        if isinstance(default_rows, bool) or not isinstance(default_rows, int) or default_rows < 1:
            raise ValueError("performance baseline seed default_rows must be positive")
        config[CI_WORKLOAD_KEY] = {"default_rows": default_rows}
        for key, rows in seed.get("rows", {}).items():
            if (not isinstance(key, str) or isinstance(rows, bool)
                    or not isinstance(rows, int) or rows < 1):
                raise ValueError("performance baseline seed rows must map names to positive integers")
            config[key] = {"rows": rows}
    _write_runner_config(config)

def _update_runner_config(mutator) -> Dict[str, Any]:
    Path(RUNNER_CONFIG_LOCK_FILE).touch(exist_ok=True)
    with open(RUNNER_CONFIG_LOCK_FILE, 'r+', encoding='utf-8') as lockf:
        fcntl.flock(lockf, fcntl.LOCK_EX)
        config = _load_runner_config()
        mutator(config)
        _write_runner_config(config)
        fcntl.flock(lockf, fcntl.LOCK_UN)
        return config

def _failure_counts(config: Dict[str, Any]) -> Dict[str, int]:
    runner_meta = config.get(RUNNER_META_KEY)
    if not isinstance(runner_meta, dict):
        return {}
    failures = runner_meta.get(FAILURE_MAP_KEY)
    return failures if isinstance(failures, dict) else {}

def _suite_failure_key(spec_file: str) -> str:
    return spec_file

def _case_failure_key(spec_file: str, test_name: str) -> str:
    return f"{spec_file}::{test_name}"

def prioritize_spec_files(spec_files: List[str]) -> List[str]:
    failures = _failure_counts(_load_runner_config())
    return sorted(
        spec_files,
        key=lambda spec_file: (-int(failures.get(_suite_failure_key(spec_file), 0) or 0), spec_file),
    )

def read_meminfo_mb(key: str) -> int:
    """Read a /proc/meminfo value (in MB). Returns 0 if unreadable."""
    try:
        with open('/proc/meminfo', 'r') as f:
            for line in f:
                if line.startswith(key + ':'):
                    return int(line.split()[1]) // 1024
    except:
        pass
    return 0

def mem_total_mb() -> int:
    v = read_meminfo_mb('MemTotal')
    return v if v > 0 else 4 * 1024  # fallback 4GB

def mem_available_mb() -> int:
    return read_meminfo_mb('MemAvailable')

mem_total = mem_total_mb()
mem_avail_at_start = mem_available_mb()
mem_budget = int(mem_total * PERF_MAX_RAM_FRACTION)  # MB — max RAM the perf tests may consume
# Absolute floor: never let MemAvailable drop below 10% of total.
mem_abort_floor = max(mem_avail_at_start - mem_budget, int(mem_total * 0.10))

def check_ram_pressure() -> bool:
    """True when MemAvailable has fallen below the safety floor."""
    return mem_available_mb() < mem_abort_floor

def max_rows_for_ram(bytes_per_row: int = 1024) -> int:
    """Estimate a safe row cap based on currently available RAM headroom above the abort floor."""
    headroom_mb = mem_available_mb() - mem_abort_floor
    if headroom_mb <= 0:
        return 1000
    return max(1000, (headroom_mb * 1024 * 1024) // bytes_per_row)

# Global RAM pressure flag — set by monitor thread OR inline checks, read everywhere.
ram_pressure_abort = threading.Event()
_ram_monitor_lock = threading.Lock()
_ram_monitor_started = False
_owned_memcp_process = None

def trip_ram_abort(reason: str):
    """Record RAM abort, kill memcp so it releases RAM immediately, set the flag."""
    if ram_pressure_abort.is_set():
        return
    avail = mem_available_mb()
    print(f"\n🛑 RAM PRESSURE: MemAvailable={avail}MB < floor={mem_abort_floor}MB ({reason}) — aborting tests", flush=True)
    ram_pressure_abort.set()
    proc = _owned_memcp_process
    if proc is not None:
        try:
            proc.kill()
            print(f"   SIGKILL sent to runner-owned memcp pid={proc.pid}", flush=True)
        except Exception as e:
            print(f"   SIGKILL failed: {e}", flush=True)

def ram_monitor_loop(interval: float = 0.5):
    """Background thread: poll MemAvailable every `interval` seconds.
    Shorter interval than insert latency for single large inserts."""
    while not ram_pressure_abort.is_set():
        if check_ram_pressure():
            trip_ram_abort("monitor thread")
            return
        ram_pressure_abort.wait(interval)

def start_ram_monitor():
    """Start the background RAM monitor thread (daemon — dies with main process)."""
    global _ram_monitor_started
    with _ram_monitor_lock:
        if _ram_monitor_started:
            return None
        _ram_monitor_started = True
        t = threading.Thread(target=ram_monitor_loop, daemon=True)
        t.start()
        return t

class SQLTestRunner:
    def __init__(self, base_url="http://localhost:4321", username="root", password="admin", default_database="memcp-tests", log_times=False, fail_fast=False, performance_calibration=None, cluster_mode=False):
        self.cluster_mode = cluster_mode
        self.base_url = base_url
        self.username = username
        self.password = password
        self.default_database = default_database
        self.auth_header = self._create_auth_header()
        self.test_count = 0
        self.test_passed = 0
        self.failed_tests = []  # list of (name, is_noncritical)
        self.failed_critical = 0
        self.failed_noncritical = 0
        self.noncritical_count = 0
        self.noncritical_passed = 0
        self.setup_operations = []
        self.current_database = None
        self._ensured_dbs = set()
        self.suite_metadata = {}
        self._restart_handler = None  # callable to restart memcp between tests
        self.suite_syntax = None
        self._test_context = threading.local()
        self.perf_baselines = {}  # test_name -> {"time_ms": float, "rows": int}
        self.perf_results = {}  # test_name -> {"time_ms": float, "rows": int}
        self.fixed_perf_row_cases = set()
        self.perf_seen = set()
        self.perf_regression_waivers: Dict[str, str] = load_perf_regression_waivers()  # case_key -> reason
        self.waived_regressions = []  # [(name, case_key, reason, elapsed_ms, threshold_ms)]
        self.log_times = log_times  # emit QUERY_TIME ns=... lines for A/B benchmarking
        self.fail_fast = fail_fast
        self.current_spec_file = None
        self._scm_abi_sources = {}
        self._config_loaded = False
        self.performance_calibration = performance_calibration or load_performance_scale()
        self._perf_round_setup_barrier = None
        self._perf_round_done_barrier = None
        self._perf_round_failed = None
        self._perf_round_count = 0
        self._perf_setup_semaphore = None

    def set_restart_handler(self, fn):
        """Install a restart handler callable that restarts MemCP (returns True on success)."""
        self._restart_handler = fn

    def abort_performance_round(self) -> None:
        """Release every suite promptly when one parallel fixture setup fails."""
        if self._perf_round_failed is not None:
            self._perf_round_failed.set()
        for barrier in (self._perf_round_setup_barrier, self._perf_round_done_barrier):
            if barrier is not None:
                try:
                    barrier.abort()
                except threading.BrokenBarrierError:
                    pass

    def restart_server_after_setup(self, database: str) -> bool:
        """Gracefully persist all prepared fixtures, then restart the managed server."""
        if self._restart_handler is None:
            print("❌ restart_after_setup requires a runner-managed MemCP process")
            return False
        response = self.execute_sql(
            database, "SHUTDOWN", retry_on_connection_failure=False,
        )
        if response is not None and response.status_code >= 500:
            print(f"❌ SHUTDOWN after setup failed: HTTP {response.status_code}")
            return False
        return self._restart_handler()

    def load_perf_baselines(self):
        """Load runner config from disk, including perf baselines and failure stats."""
        self.perf_baselines = _load_runner_config()
        self._config_loaded = True

    def ensure_runner_config_loaded(self):
        if not self._config_loaded:
            self.load_perf_baselines()

    def _bump_failure_counter(self, key: str):
        if not key or PERF_AB_MODE:
            return

        def mutate(config: Dict[str, Any]) -> None:
            runner_meta = config.get(RUNNER_META_KEY)
            if not isinstance(runner_meta, dict):
                runner_meta = {}
                config[RUNNER_META_KEY] = runner_meta
            failures = runner_meta.get(FAILURE_MAP_KEY)
            if not isinstance(failures, dict):
                failures = {}
                runner_meta[FAILURE_MAP_KEY] = failures
            failures[key] = int(failures.get(key, 0) or 0) + 1

        self.perf_baselines = _update_runner_config(mutate)
        self._config_loaded = True

    def save_perf_baselines(self):
        """Save updated performance baselines to config file.

        Calibrate only fixtures whose executable templates use {rows}.
        """
        if not self.perf_results:
            return

        self.ensure_runner_config_loaded()
        max_rows = max_rows_for_ram()

        def mutate(config: Dict[str, Any]) -> None:
            if PERF_AB_MODE == "record":
                for key, result in self.perf_results.items():
                    config[key] = result
                return
            if PERF_NORECALIBRATE:
                # Just update times, keep existing rows
                for name, result in self.perf_results.items():
                    current_rows = result["rows"]
                    entry = config.get(name)
                    if not isinstance(entry, dict):
                        entry = {"time_ms": entry} if isinstance(entry, (int, float)) else {}
                    entry["time_ms"] = round(result["time_ms"], 1)
                    if name in self.fixed_perf_row_cases:
                        entry["rows"] = current_rows
                    else:
                        entry.setdefault("rows", current_rows)
                    config[name] = entry
                return

            # Scale each test independently to target 10-20s
            for name, result in self.perf_results.items():
                current_rows = result["rows"]
                test_time = result["time_ms"]
                target_ms = (PERF_TARGET_MIN_MS + PERF_TARGET_MAX_MS) / 2  # aim for middle of range

                if name in self.fixed_perf_row_cases:
                    new_rows = current_rows
                elif test_time < 1:
                    # Too fast to measure — double rows
                    new_rows = current_rows * 2
                elif test_time < PERF_TARGET_MIN_MS:
                    # Proportional scale capped at 3× per iteration
                    scale = min(target_ms / test_time, 3.0)
                    new_rows = int(current_rows * scale)
                elif test_time > PERF_TARGET_MAX_MS:
                    scale = max(target_ms / test_time, 0.3)
                    new_rows = max(1000, int(current_rows * scale))
                else:
                    new_rows = current_rows

                # Apply RAM limit
                if name not in self.fixed_perf_row_cases:
                    new_rows = min(new_rows, max_rows)

                entry = config.get(name)
                if not isinstance(entry, dict):
                    entry = {"time_ms": entry} if isinstance(entry, (int, float)) else {}
                entry["time_ms"] = round(test_time, 1)
                entry["rows"] = new_rows
                config[name] = entry

        self.perf_baselines = _update_runner_config(mutate)
        self._config_loaded = True
        print(f"📏 Updated performance baselines in {PERF_BASELINE_FILE}")

    # ----------------------
    # SQL identifier quoting
    # ----------------------
    def _quote_ident(self, name: str) -> str:
        if name is None:
            return "``"
        # Escape backticks by doubling them
        return f"`{str(name).replace('`', '``')}`"

    # ----------------------
    # Helpers
    # ----------------------
    def _create_auth_header(self):
        credentials = f"{self.username}:{self.password}"
        encoded = b64encode(credentials.encode()).decode()
        return {"Authorization": f"Basic {encoded}"}

    def _record_success(self, name: str, is_noncritical: bool = False, elapsed_ms: float = None, threshold_ms: float = None, rows: int = None, heap_mb: float = None, cpu_pct: float = None):
        self.test_passed += 1
        if elapsed_ms is not None and threshold_ms is not None:
            rows_info = f", {rows:,} rows" if rows else ""
            # Calculate time per row in microseconds
            if rows and rows > 0:
                us_per_row = (elapsed_ms * 1000) / rows
                rate_info = f", {us_per_row:.2f}µs/row"
            else:
                rate_info = ""
            # Show heap memory if available
            mem_info = f", {heap_mb:.1f}MB heap" if heap_mb else ""
            # Show CPU load as percentage of total capacity (100%/Ncores = one core)
            cpu_info = f", {cpu_pct:.0f}%/{NUM_CPUS*100}% CPU" if cpu_pct is not None else ""
            print(f"✅ {name} ({elapsed_ms:.1f}ms / {threshold_ms:.0f}ms{rows_info}{rate_info}{mem_info}{cpu_info})")
        elif elapsed_ms is not None:
            print(f"✅ {name} ({elapsed_ms:.1f}ms)")
        else:
            print(f"✅ {name}")
        if is_noncritical:
            self.noncritical_passed += 1
            print(f"   ⚠️  Passed but flagged noncritical — enable soon")

    def _record_fail(self, name: str, reason: str, query: str, response: Optional[requests.Response], expect, is_noncritical: bool = False, elapsed_ms: float = None, threshold_ms: float = None, on_fail_diag: str = None):
        self.failed_tests.append((name, is_noncritical))
        if self.current_spec_file:
            self._bump_failure_counter(_case_failure_key(self.current_spec_file, name))
        if is_noncritical:
            self.failed_noncritical += 1
        else:
            self.failed_critical += 1
        time_info = f" ({elapsed_ms:.1f}ms / {threshold_ms:.0f}ms)" if elapsed_ms is not None else ""
        print(f"{'⚠️' if is_noncritical else '❌'} {name}{' (noncritical)' if is_noncritical else ''}{time_info}")
        print(f"    Reason: {reason}")
        if reason.startswith("Too slow"):
            print("    Failure class: timing budget; result assertions passed")
        elif reason == "Expectation mismatch":
            print("    Failure class: result correctness")
        elif reason.startswith("Planner too slow"):
            print("    Failure class: planner timing budget; result not yet checked")
        elif reason.startswith("Query plan too large"):
            print("    Failure class: plan size; result not yet checked")
        fail_comment = getattr(self._test_context, "fail_comment", None)
        if fail_comment:
            print(f"    Comment: {fail_comment}")
        if query:
            print(f"    Query: {query[:200]}{'...' if len(query) > 200 else ''}")
        if response is not None:
            print(f"    HTTP {response.status_code}: {response.text[:500]}{'...' if len(response.text) > 500 else ''}")
        if expect is not None:
            print(f"    Expected: {expect}")
        if on_fail_diag:
            print(f"    🔍 Diagnostic: {on_fail_diag}\n")

    def _expect_interrupted_ok(self, expect) -> bool:
        return bool(expect and expect.get("interrupted_ok"))

    def _run_on_fail(self, test_case: Dict, database: str) -> Optional[str]:
        """Execute on_fail diagnostic queries and return combined output."""
        on_fail = test_case.get("on_fail")
        if not on_fail:
            return None
        if isinstance(on_fail, str):
            on_fail = [{"sql": on_fail}]
        elif isinstance(on_fail, dict):
            on_fail = [on_fail]
        active_syntax = self._operation_syntax(test_case, self.suite_syntax)
        parts = []
        for step in on_fail:
            try:
                if "sql" in step:
                    resp = self.execute_sql(database, step["sql"],
                                            syntax=self._operation_syntax(step, active_syntax), timeout=5)
                    if resp and resp.status_code == 200:
                        parts.append(f"[SQL] {step['sql'][:80]}\n       → {resp.text.strip()[:500]}")
                elif "scm" in step:
                    resp = requests.post(f"{self.base_url}/scm", data=self._scm_abi_sources.get(step["scm"], step["scm"]).encode("utf-8"), headers=self.auth_header, timeout=5)
                    if resp and resp.status_code == 200:
                        parts.append(f"[SCM] {step['scm'][:80]}\n       → {resp.text.strip()[:500]}")
                elif "psql" in step:
                    resp = self.execute_sql(database, step["psql"], syntax="psql", timeout=5)
                    if resp and resp.status_code == 200:
                        parts.append(f"[PSQL] {step['psql'][:80]}\n       → {resp.text.strip()[:500]}")
            except Exception as e:
                parts.append(f"[DIAG ERROR] {e}")
        return "\n    ".join(parts) if parts else None

    def execute_mysql_probe(self, database: str, probe: Dict[str, Any]) -> Tuple[bool, str]:
        mysql_port = int(probe.get("port") or self.suite_metadata.get("mysql_port") or (int(self.base_url.rsplit(":", 1)[1]) + 1000))
        payload = {
            "host": probe.get("host", "127.0.0.1"),
            "port": mysql_port,
            "database": probe.get("database", database),
            "username": probe.get("username", self.username),
            "password": probe.get("password", self.password),
            "statements": probe.get("statements", []),
        }
        with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as f:
            json.dump(payload, f)
            path = f.name
        try:
            proc = subprocess.run(
                ["go", "run", "./tools/mysql_probe.go", path],
                cwd=os.path.dirname(os.path.abspath(__file__)),
                capture_output=True,
                text=True,
                timeout=int(probe.get("timeout", 30)),
            )
        except (OSError, subprocess.TimeoutExpired) as exc:
            return False, f"MySQL probe process failed ({type(exc).__name__}): {exc}"
        finally:
            try:
                os.unlink(path)
            except OSError:
                pass
        output = proc.stdout
        if proc.stderr:
            output = f"{output}{proc.stderr}"
        return proc.returncode == 0, output.strip()

    def execute_tds_probe(self, database: str, probe: Dict[str, Any]) -> Tuple[bool, str]:
        payload = dict(probe)
        payload.setdefault("host", "127.0.0.1")
        payload.setdefault("port", int(self.base_url.rsplit(":", 1)[1]) + 2000)
        payload.setdefault("database", database)
        payload.setdefault("username", self.username)
        payload.setdefault("password", self.password)
        with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as f:
            json.dump(payload, f)
            path = f.name
        try:
            proc = subprocess.run(
                ["go", "run", "./tools/tdsprobe", path],
                cwd=os.path.dirname(os.path.abspath(__file__)),
                capture_output=True, text=True,
                timeout=int(probe.get("timeout", 120)),
            )
            return proc.returncode == 0, (proc.stdout + proc.stderr).strip()
        except (OSError, subprocess.TimeoutExpired) as exc:
            return False, f"TDS probe process failed ({type(exc).__name__}): {exc}"
        finally:
            os.unlink(path)

    # ----------------------
    # Core execution
    # ----------------------
    def ensure_database(self, database: str) -> None:
        if not database or database == "system" or database in self._ensured_dbs:
            return
        try:
            url = f"{self.base_url}/sql/system"
            create_db_sql = f"CREATE DATABASE IF NOT EXISTS {self._quote_ident(database)}"
            requests.post(url, data=create_db_sql, headers=self.auth_header, timeout=10)
            # verify availability with a lightweight call
            check_url = f"{self.base_url}/sql/{quote(database, safe='')}"
            for _ in range(3):
                resp = requests.post(check_url, data="SHOW TABLES", headers=self.auth_header, timeout=10)
                if resp is not None and "database" not in resp.text.lower():
                    self._ensured_dbs.add(database)
                    break
                time.sleep(0.1)
        except Exception:
            pass

    def _report_request_exception(self, operation: str, exc: Exception, headers: Optional[Dict[str, str]]) -> None:
        # Failure-only diagnostics: never poll processes or format exception
        # details on the successful measured path. Do not log request bodies.
        detail = str(exc)
        request_headers = getattr(getattr(exc, "request", None), "headers", {}) or {}
        secrets = [self.password] + [value for source in (headers or {}, request_headers)
                                    for key, value in source.items()
                                    if str(key).lower() in ("authorization", "proxy-authorization", "cookie")]
        for secret in secrets:
            if secret:
                detail = detail.replace(str(secret), "[redacted]")
        detail = re.sub(r"(https?://)[^/\s]*@", r"\1[redacted]@", detail)
        detail = re.sub(r"\?[^\s'\"<>)]*", "?[redacted]", detail)
        child_status = "server_child=not-owned"
        child = _owned_memcp_process
        try:
            target = urlsplit(self.base_url)
            owned = (child is not None and target.hostname in ("localhost", "127.0.0.1", "::1")
                     and target.port == get_memcp_api_port(child))
        except ValueError:
            owned = False
        if owned:
            try:
                returncode = child.poll()
                state = "running" if returncode is None else "exited"
                child_status = f"pid={child.pid} state={state} returncode={returncode}"
            except Exception as status_error:
                child_status = f"pid={child.pid} child_status=unavailable ({type(status_error).__name__})"
        print(f"    {operation} transport failure: {type(exc).__name__} "
              f"response=absent timeout={str(isinstance(exc, requests.Timeout)).lower()} "
              f"{child_status} detail={json.dumps(detail[:2000])}", flush=True)

    def execute_sql(self, database: str, query: str, auth_header: Optional[Dict[str, str]] = None, syntax: Optional[str] = None, session_id: Optional[str] = None, timeout: int = 10, params: Optional[list] = None, retry_on_connection_failure: Optional[bool] = None) -> Optional[requests.Response]:
        self._test_context.request_timed_out = False
        # proactively ensure database exists (works for connect-only too)
        self.ensure_database(database)
        encoded_db = quote(database, safe='')
        normalized = self._normalize_syntax(syntax)
        route = "tsql" if normalized == "tsql" else ("psql" if normalized == "postgresql" else "sql")
        url = f"{self.base_url}/{route}/{encoded_db}"
        # Append positional params as v1=, v2=, ... query string
        if params:
            param_qs = "&".join(f"v{i+1}={quote(str(v), safe='')}" for i, v in enumerate(params))
            url = f"{url}?{param_qs}"
        headers = dict(auth_header if auth_header is not None else self.auth_header)
        headers.setdefault("Content-Type", "text/plain; charset=utf-8")
        body = query.encode("utf-8") if isinstance(query, str) else query
        if session_id:
            headers["X-Session-Id"] = session_id
        # A lost response does not tell us whether a mutation committed.  Only
        # statements whose repetition cannot change database state may be
        # replayed after a connection failure or client-side timeout.
        if retry_on_connection_failure is None:
            retry_on_connection_failure = sql_request_is_retry_safe(query)
        attempts = 5 if retry_on_connection_failure else 1
        for attempt in range(attempts):
            try:
                return requests.post(url, data=body, headers=headers, timeout=timeout)
            except Exception as exc:
                self._test_context.request_timed_out = isinstance(exc, requests.Timeout)
                self._report_request_exception("SQL", exc, headers)
                if not retry_on_connection_failure:
                    return None
                # parse port from base_url
                try:
                    port = int(self.base_url.rsplit(':', 1)[1])
                except Exception:
                    port = 4321
                wait_for_memcp(port, timeout=5)
        return None

    def _normalize_syntax(self, syntax: Optional[str]) -> Optional[str]:
        if not syntax:
            return None
        syntax_lower = str(syntax).strip().lower()
        if syntax_lower in ["mysql", "default"]:
            return None
        if syntax_lower in ["postgres", "postgresql", "psql"]:
            return "postgresql"
        return syntax_lower

    @staticmethod
    def _operation_syntax(operation: Dict, inherited: Optional[str]) -> Optional[str]:
        selected = operation.get("syntax")
        return inherited if selected is None else selected

    def execute_sparql(self, database: str, query: str, auth_header: Optional[Dict[str, str]] = None, timeout: int = 10) -> Optional[requests.Response]:
        self._test_context.request_timed_out = False
        try:
            encoded_db = quote(database, safe='')
            url = f"{self.base_url}/rdf/{encoded_db}"
            headers = auth_header if auth_header is not None else self.auth_header
            if isinstance(headers, dict):
                headers = dict(headers)
                headers.setdefault("Content-Type", "text/plain; charset=utf-8")
            body = query.encode("utf-8") if isinstance(query, str) else query
            return requests.post(url, data=body, headers=headers, timeout=timeout)
        except Exception as e:
            self._test_context.request_timed_out = isinstance(e, requests.Timeout)
            self._report_request_exception("SPARQL", e, auth_header or self.auth_header)
            return None

    def load_ttl(self, database: str, ttl_data: str) -> bool:
        try:
            self.ensure_database(database)
            url = f"{self.base_url}/rdf/{quote(database, safe='')}/load_ttl"
            response = requests.post(url, data=ttl_data, headers=self.auth_header, timeout=10)
            return response is not None and response.status_code == 200
        except Exception as e:
            print(f"Error loading TTL data: {e}")
            return False

    def parse_jsonl_response(self, response: requests.Response) -> Optional[List[Dict]]:
        if response is None:
            return None
        text = response.text.strip()
        if not text:
            return []
        response_headers = getattr(response, "headers", None) or {}
        if "application/sparql-results+json" in response_headers.get("Content-Type", ""):
            try:
                document = response.json()
                bindings = document.get("results", {}).get("bindings")
                if isinstance(bindings, list):
                    return bindings
                return [document]
            except (TypeError, ValueError):
                return None
        results = []
        for line in text.splitlines():
            try:
                results.append(json.loads(line))
            except:
                continue
        return results

    # ----------------------
    # Test execution
    # ----------------------
    def run_test_case(self, test_case: Dict, database: str) -> bool:
        # The execution body arms cleanup only after skip decisions. Use the
        # thread-local case context because parallel groups share this runner.
        self._test_context.cleanup_steps = None
        result = False
        cleanup_ok = True
        try:
            result = self._execute_test_case(test_case, database)
            self.after_case_operation(test_case, database)
        finally:
            cleanup_steps = self._test_context.cleanup_steps
            self._test_context.cleanup_steps = None
            if cleanup_steps:
                cleanup_ok = self.run_cleanup(
                    cleanup_steps, database, session_id=test_case.get("session_id"),
                )
        return bool(result) and cleanup_ok

    def before_case_operation(self, test_case: Dict, database: str) -> None:
        """Environment observers run after setup, outside query timing."""

    def after_case_operation(self, test_case: Dict, database: str) -> None:
        """Finish environment observations before per-case cleanup."""

    def _execute_test_case(self, test_case: Dict, database: str) -> bool:
        name = test_case.get("name", f"Test {self.test_count + 1}")
        self._test_context.fail_comment = test_case.get("fail_comment")
        if test_case.get("disabled"):
            print(f"⏭️  Skipped (disabled): {name}")
            return True
        # Abort immediately if RAM monitor flagged pressure
        if ram_pressure_abort.is_set():
            print(f"⏭️  {name} (skipped — RAM pressure abort)")
            return False
        self.test_count += 1
        fixture_trial = bool(os.environ.get("PERF_FIXTURE_TRIAL"))
        # Measurement trials never run arbitrary case hooks. Only a separate
        # post-failure diagnostic replay opts in after its own failed request.
        fixture_failure_diagnostics = fixture_trial and os.environ.get("PERF_FAILURE_DIAGNOSTICS") == "1"
        is_noncritical = bool(test_case.get("noncritical")) and not fixture_trial
        if is_noncritical:
            self.noncritical_count += 1

        # One case has one measured/asserted operation. Multiple query fields
        # otherwise silently select the first dispatch branch and skip the rest.
        operations = [key for key in ("sql", "scm", "sparql") if key in test_case]
        if len(operations) > 1:
            return self._record_fail(
                name, "Use setup or steps instead of multiple query fields: " + ", ".join(operations),
                None, None, None, is_noncritical,
            )

        start_delay_ms = int(test_case.get("start_delay_ms", 0))
        if start_delay_ms > 0:
            time.sleep(start_delay_ms / 1000.0)

        # Special action test cases (restart, etc.)
        action = test_case.get("action")
        if action == "restart":
            if self._restart_handler is not None:
                print("🔄 Restarting server after crash...")
                ok = self._restart_handler()
                if ok:
                    self._record_success(name, is_noncritical)
                else:
                    self._record_fail(name, "Server restart failed after crash", None, None, None, is_noncritical)
            else:
                # connect-only mode: wait for server to come back
                try:
                    port = int(self.base_url.rsplit(':', 1)[1])
                except Exception:
                    port = 4321
                if wait_for_memcp(port, timeout=30):
                    self._record_success(name, is_noncritical)
                else:
                    self._record_fail(name, "Server not reachable after crash", None, None, None, is_noncritical)
            return True
        if action == "observe_atomic_schema":
            try:
                port = int(self.base_url.rsplit(':', 1)[1])
            except (ValueError, IndexError):
                port = 4321
            data_dir = Path(os.environ.get("MEMCP_TEST_DATA_DIR", str(Path(tempfile.gettempdir()) / f"memcp-sql-tests-{port}")))
            duration = float(test_case.get("duration", 1.0))
            reads, error = observe_atomic_json(data_dir / database / "schema.json", duration)
            if error is None:
                self._record_success(name, is_noncritical)
            else:
                self._record_fail(name, f"Atomic schema observation failed after {reads} reads: {error}",
                                  None, None, None, is_noncritical)
            return error is None

        # Keep raw text available for configuration errors before substitution.
        query = test_case.get("scm") or test_case.get("sql") or test_case.get("sparql")

        # Performance test handling
        yaml_threshold_ms = test_case.get("threshold_ms")
        is_perf_test = yaml_threshold_ms is not None

        # Hard wall-clock limit (seconds). Resolution: test_case > suite metadata
        # > DEFAULT_MAX_TIME_SEC. Perf tests use their own calibrated threshold_ms
        # and are exempt from the hard limit.
        if "max_time" in test_case:
            hard_limit_sec = float(test_case["max_time"])
        elif "max_time" in self.suite_metadata:
            hard_limit_sec = float(self.suite_metadata["max_time"])
        else:
            hard_limit_sec = DEFAULT_MAX_TIME_SEC

        # Hard plan-size limit (characters of EXPLAIN output). Same resolution
        # order. This is the hardware-independent compile-time-blowup detector.
        # 0 disables the check.
        if "max_plan_size" in test_case:
            plan_size_limit = int(test_case["max_plan_size"])
        elif "max_plan_size" in self.suite_metadata:
            plan_size_limit = int(self.suite_metadata["max_plan_size"])
        else:
            plan_size_limit = DEFAULT_MAX_PLAN_SIZE
        planner_time_budget_ms = float(test_case.get("max_planner_time_ms", 0))
        planner_time_limit_ms = planner_time_limit_with_tolerance_ms(
            planner_time_budget_ms, self.performance_calibration
        )
        compile_phase_limits_ms = test_case.get("max_compile_phase_ms", {})
        if not isinstance(compile_phase_limits_ms, dict):
            return self._record_fail(name, "max_compile_phase_ms must be a mapping",
                                     query, None, None, is_noncritical)
        compile_metric_limits = test_case.get("max_compile_metrics", {})
        if not isinstance(compile_metric_limits, dict):
            return self._record_fail(name, "max_compile_metrics must be a mapping",
                                     query, None, None, is_noncritical)
        perf_rows = PERF_DEFAULT_ROWS  # default row count
        perf_key = None
        baseline = {}
        warmup_runs = 0
        repeat = 1
        timing_aggregation = "median"
        max_regression_pct = PERF_DEFAULT_REGRESSION_PCT
        if is_perf_test:
            perf_key = performance_case_key(self.current_spec_file or "?", name)
            self.perf_seen.add(perf_key)
            workload_config = self.perf_baselines.get(CI_WORKLOAD_KEY, {})
            ci_default_rows = (
                workload_config.get("default_rows", PERF_DEFAULT_ROWS)
                if isinstance(workload_config, dict) else PERF_DEFAULT_ROWS
            )
            declared_rows = test_case.get("performance_rows", self.suite_metadata.get("performance_rows", ci_default_rows))
            fixed_rows = not PERF_AB_MODE and not performance_uses_row_template(test_case)
            self.fixed_perf_row_cases.discard(name)
            if fixed_rows:
                self.fixed_perf_row_cases.add(name)
            baseline = self.perf_baselines.get(
                perf_key, self.perf_baselines.get(name, {})
            )
            if isinstance(baseline, dict):
                baseline_time = baseline.get(
                    "time_ms", baseline.get("time_per_repetition_ms")
                )
                baseline_rows = baseline.get(
                    "rows", declared_rows
                )
            else:
                # Legacy format: just a number
                baseline_time = baseline
                baseline_rows = declared_rows

            if fixed_rows:
                # A legacy calibrated baseline cannot change a fixed fixture.
                baseline_rows = declared_rows

            try:
                if (isinstance(baseline_rows, bool)
                        or not isinstance(baseline_rows, int) or baseline_rows < 1):
                    raise ValueError("performance_rows must be a positive integer")
                timing_aggregation = resolve_timing_aggregation(test_case)
                if test_case.get("timing_group") and PERF_AB_MODE == "compare":
                    raise ValueError("timing groups require --perf-ab to compare complete fixtures")
                repeat = resolve_timing_samples(test_case, True)
                warmup_runs = resolve_warmup_runs(test_case, True)
                max_regression_pct = performance_regression_pct(
                    test_case, self.suite_metadata
                )
                if timing_aggregation == "total" and max_regression_pct > 20:
                    raise ValueError("total workloads permit at most 20 percent regression")
            except ValueError as exc:
                return self._record_fail(name, str(exc), query, None, None, is_noncritical)

            fingerprint = performance_case_fingerprint(
                test_case,
                getattr(self, "current_suite_setup", []),
                self.suite_metadata.get("syntax"),
            )
            if (PERF_AB_MODE == "compare" and baseline_time
                    and baseline.get("workload_sha256") != fingerprint):
                return self._record_fail(
                    name,
                    "Measured workload differs from trusted base; only repetitions/timing_samples and warmup may change",
                    query, None, None, is_noncritical,
                )

            threshold_ms = yaml_threshold_ms
            if PERF_AB_MODE == "compare" and baseline_time:
                max_regression_pct = float(
                    baseline.get("max_regression_pct", PERF_DEFAULT_REGRESSION_PCT)
                )
                if not 10 <= max_regression_pct <= 30:
                    return self._record_fail(
                        name, "Baseline max_regression_pct must be from 10 through 30",
                        query, None, None, is_noncritical,
                    )
                threshold_ms = performance_ab_threshold_ms(
                    float(baseline_time), max_regression_pct,
                    int(baseline.get("warmup", 2)), warmup_runs,
                )

            # A/B workloads must be identical. The RAM guard aborts instead of
            # silently shrinking only the candidate side.
            perf_rows = (
                int(baseline_rows)
                if fixed_rows or (PERF_AB_MODE == "compare" and baseline_time)
                else min(int(baseline_rows), max_rows_for_ram())
            )

            if not PERF_TEST_ENABLED:
                print(f"⏭️  {name} (skipped - set PERF_TEST=1 to run)")
                self.test_count -= 1  # don't count skipped perf tests
                return True

        # session_id must be resolved before setup steps so setup runs in the same session
        session_id = test_case.get("session_id")
        active_syntax = self._operation_syntax(test_case, self.suite_syntax)

        # A fixture can create a view in one dialect and query it in another.
        # Setup and cleanup inherit the suite dialect unless the step selects one.
        # Supports {rows} and {database} template placeholders for perf tests
        test_setup_steps = test_case.get("setup")
        self._test_context.cleanup_steps = [
            {key: (value.replace("{rows}", str(perf_rows)).replace("{database}", database)
                   if is_perf_test and key in ("sql", "scm") else value)
             for key, value in step.items()}
            for step in test_case.get("cleanup", [])
        ]
        heap_bytes = 0

        def fail_setup(reason, statement=None, response=None, expected=None):
            self.abort_performance_round()
            return self._record_fail(
                name, reason, statement, response, expected, is_noncritical,
            )

        if test_setup_steps and isinstance(test_setup_steps, list):
            setup_started = time.monotonic()
            for step in test_setup_steps:
                # Inline RAM guard between every setup step — catches large
                # inserts before the next one starts (monitor thread alone is
                # too slow for single-shot allocations).
                if check_ram_pressure():
                    trip_ram_abort(f"setup step of {name}")
                if ram_pressure_abort.is_set():
                    return fail_setup("Aborted: RAM pressure during setup")
                setup_remaining = PERF_SETUP_MAX_TIME_SEC - (time.monotonic() - setup_started)
                if PERF_TEST_ENABLED and setup_remaining <= 0:
                    return fail_setup(f"Setup exceeded {PERF_SETUP_MAX_TIME_SEC:g}s limit")
                if "sql" in step:
                    sql_code = step["sql"]
                    if is_perf_test:
                        sql_code = sql_code.replace("{rows}", str(perf_rows)).replace("{database}", database)
                    if self._perf_setup_semaphore is not None:
                        if not self._perf_setup_semaphore.acquire(timeout=max(0, setup_remaining)):
                            return fail_setup(f"Setup exceeded {PERF_SETUP_MAX_TIME_SEC:g}s limit")
                        setup_remaining = PERF_SETUP_MAX_TIME_SEC - (time.monotonic() - setup_started)
                    try:
                        with performance_server_gate():
                            resp = self.execute_sql(
                                database, sql_code, syntax=self._operation_syntax(step, self.suite_syntax),
                                session_id=session_id,
                                timeout=(
                                    max(1, min(int(step.get("timeout", 600)), math.ceil(setup_remaining)))
                                    if PERF_TEST_ENABLED else int(step.get("timeout", 600))
                                ),
                            )
                    finally:
                        if self._perf_setup_semaphore is not None:
                            self._perf_setup_semaphore.release()
                    expect_error = self._step_expects_error(step)
                    if resp is None:
                        return fail_setup("Setup SQL failed: no response", sql_code)
                    if expect_error:
                        if not is_error_response(resp):
                            return fail_setup(
                                "Setup SQL expected error but succeeded",
                                sql_code, resp, {"error": True},
                            )
                    else:
                        if is_error_response(resp):
                            return fail_setup("Setup SQL failed", sql_code, resp)
                elif "scm" in step:
                    scm = self._scm_abi_sources.get(step["scm"], step["scm"])
                    if is_perf_test:
                        scm = scm.replace("{rows}", str(perf_rows)).replace("{database}", database)
                    url = f"{self.base_url}/scm"
                    try:
                        if self._perf_setup_semaphore is not None:
                            if not self._perf_setup_semaphore.acquire(timeout=max(0, setup_remaining)):
                                return fail_setup(f"Setup exceeded {PERF_SETUP_MAX_TIME_SEC:g}s limit")
                            setup_remaining = PERF_SETUP_MAX_TIME_SEC - (time.monotonic() - setup_started)
                        try:
                            with performance_server_gate():
                                resp = requests.post(
                                    url, data=scm.encode("utf-8"), headers=self.auth_header,
                                    timeout=(max(1, min(600, math.ceil(setup_remaining)))
                                             if PERF_TEST_ENABLED else 600),
                                )
                        finally:
                            if self._perf_setup_semaphore is not None:
                                self._perf_setup_semaphore.release()
                    except Exception as e:
                        return fail_setup(f"Setup SCM error: {e}", scm)
                    if resp is None:
                        return fail_setup("Setup SCM failed", scm, resp)
                    if self._step_expects_error(step):
                        if not is_error_response(resp):
                            return fail_setup("Setup SCM expected error but succeeded", scm, resp, {"error": True})
                    elif is_error_response(resp):
                        return fail_setup("Setup SCM failed", scm, resp)
                    # Extract heap stats from response if available
                    try:
                        result = json.loads(resp.text.strip())
                        if isinstance(result, list) and len(result) >= 2:
                            heap_bytes = result[1]
                    except:
                        pass

        # A/B suites advance in lockstep: every YAML prepares its next timed
        # case in parallel, then all asynchronous rebuild work must settle
        # before any runner can enter an exclusive measurement window.
        if is_perf_test and self._perf_round_setup_barrier is not None:
            try:
                self._perf_round_setup_barrier.wait(
                    timeout=PERF_SETUP_MAX_TIME_SEC * 2 + 10,
                )
            except threading.BrokenBarrierError:
                if self._perf_round_failed is not None:
                    self._perf_round_failed.set()
            if self._perf_round_failed is not None and self._perf_round_failed.is_set():
                return self._record_fail(
                    name,
                    f"Fixture preparation did not quiesce within {PERF_SETUP_MAX_TIME_SEC:g}s",
                    None, None, None, is_noncritical,
                )

        # auth: allow per-test overrides, fallback to suite metadata, then runner defaults
        tc_user = test_case.get("username") or self.suite_metadata.get("username") or self.username
        tc_pass = test_case.get("password") or self.suite_metadata.get("password") or self.password
        creds = f"{tc_user}:{tc_pass}".encode()
        auth_header = {"Authorization": f"Basic {b64encode(creds).decode()}"}
        if isinstance(test_case.get("headers"), dict):
            auth_header.update({str(k): str(v) for k, v in test_case["headers"].items()})
        if session_id:
            auth_header["X-Session-Id"] = str(session_id)

        # Scheme code execution via /scm endpoint
        try:
            scm_code = revision_specific_scm(
                test_case, self.current_spec_file or "",
            )
            scm_code = self._scm_abi_sources.get(scm_code, scm_code)
            if scm_code:
                scm_code = scm_code.replace("{database}", database)
        except (OSError, ValueError, yaml.YAMLError) as exc:
            return self._record_fail(
                name, str(exc), None, None, None, is_noncritical,
            )
        # SCM performance cases must use the same measured repetitions and A/B
        # gate as SQL. The correctness-only shortcut below has no timing gate.
        if scm_code and not is_perf_test:
            self.before_case_operation(test_case, database)
            expect = test_case.get("expect", {})
            expect_error = expect.get("error", False)
            scm_timeout = int(test_case.get(
                "timeout",
                2 if expect_error or self._expect_interrupted_ok(expect) else 600,
            ))
            try:
                url = f"{self.base_url}/scm"
                resp = requests.post(url, data=scm_code.encode("utf-8"), headers=auth_header, timeout=scm_timeout)
            except Exception as e:
                if self._expect_interrupted_ok(expect):
                    self._record_success(name, is_noncritical)
                    return True
                return self._record_fail(name, f"SCM exception: {e}", scm_code, None, None, is_noncritical)
            if resp is None:
                if self._expect_interrupted_ok(expect):
                    self._record_success(name, is_noncritical)
                    return True
                return self._record_fail(name, "No response from /scm", scm_code, None, None, is_noncritical)
            if self._expect_interrupted_ok(expect):
                self._record_success(name, is_noncritical)
                return True
            if expect_error:
                if resp.status_code != 200:
                    if not self.validate_expectation(test_case, resp, None):
                        return self._record_fail(name, "SCM error expectation mismatch", scm_code,
                                                 resp, expect, is_noncritical)
                    self._record_success(name, is_noncritical)
                    return True
                return self._record_fail(name, f"Expected error but got 200: {resp.text[:200]}", scm_code, None, None, is_noncritical)
            if resp.status_code != 200:
                return self._record_fail(name, f"SCM error ({resp.status_code}): {resp.text[:200]}", scm_code, None, None, is_noncritical)
            # SCM correctness cases must validate their declared results too.
            # HTTP 200 only proves execution succeeded; accepting it alone hides
            # a false predicate and silently weakens cache correctness tests.
            results = self.parse_jsonl_response(resp)
            if not self.validate_expectation(test_case, resp, results):
                return self._record_fail(name, "SCM expectation mismatch", scm_code,
                                         resp, expect, is_noncritical)
            self._record_success(name, is_noncritical)
            return True

        mysql_probe = test_case.get("mysql")
        if mysql_probe:
            self.before_case_operation(test_case, database)
            ok, output = self.execute_mysql_probe(database, mysql_probe)
            if ok:
                self._record_success(name, is_noncritical)
                return True
            return self._record_fail(name, "MySQL probe failed", json.dumps(mysql_probe), None, test_case.get("expect"), is_noncritical, on_fail_diag=output)

        tds_probe = test_case.get("tds")
        if tds_probe:
            self.before_case_operation(test_case, database)
            ok, output = self.execute_tds_probe(database, tds_probe)
            if ok:
                self._record_success(name, is_noncritical)
                return True
            return self._record_fail(name, "TDS probe failed", json.dumps(tds_probe), None,
                                     test_case.get("expect"), is_noncritical, on_fail_diag=output)

        # Multi-step test case: steps list with per-step session_id + optional background
        steps = test_case.get("steps")
        if steps:
            self.before_case_operation(test_case, database)
            bg_results: list = []  # [(step_dict, response_or_exception)]
            bg_threads: list = []

            def run_step_request(step):
                """Execute a single step (sql or scm) and return the response."""
                step_timeout = int(step.get("timeout", 30))
                step_session_id = step.get("session_id")
                if step_session_id is None:
                    step_session_id = session_id
                if "scm" in step:
                    url = f"{self.base_url}/scm"
                    headers = self.auth_header
                    if step_session_id:
                        headers = {**headers, "X-Session-Id": step_session_id}
                    return requests.post(url, data=self._scm_abi_sources.get(step["scm"], step["scm"]).encode("utf-8"), headers=headers, timeout=step_timeout)
                else:
                    syntax = self._operation_syntax(step, active_syntax)
                    return self.execute_sql(database, step["sql"], syntax=syntax,
                                            session_id=step_session_id,
                                            timeout=step_timeout)

            def validate_step_response(step, resp):
                # Step assertions have the same contract as ordinary cases,
                # including exact values, DML completions and error messages.
                expect = step.get("expect", {})
                if self._expect_interrupted_ok(expect):
                    return True
                query = step.get("sql") or step.get("scm", "")
                label = "Background step" if step.get("background") else "Step"
                if isinstance(resp, Exception):
                    return self._record_fail(name, f"{label} '{query[:60]}' raised: {resp}",
                                             query, None, expect, is_noncritical)
                rows = self.parse_jsonl_response(resp) if resp is not None else None
                valid = resp is not None and self.validate_expectation(step, resp, rows)
                # Preserve the step-specific row-text assertions. Error text
                # assertions are handled by the common validator above.
                if valid and not expect.get("error") and ("contains" in expect or "not_contains" in expect):
                    flat = " ".join(str(row) for row in rows)
                    for key, required in (("contains", True), ("not_contains", False)):
                        if key in expect:
                            needles = expect[key] if isinstance(expect[key], list) else [expect[key]]
                            if any((str(needle) in flat) != required for needle in needles):
                                valid = False
                if not valid:
                    return self._record_fail(name, f"{label} '{query[:60]}' failed expectation",
                                             query, resp, expect, is_noncritical)
                return True

            def run_bg_step(step, out: list):
                try:
                    r = run_step_request(step)
                    out.append((step, r))
                except Exception as exc:
                    out.append((step, exc))

            for step in steps:
                step_timeout = int(step.get("timeout", 30))
                if step.get("wait_for_background"):
                    for thread in bg_threads:
                        thread.join(timeout=step_timeout)
                    if any(thread.is_alive() for thread in bg_threads):
                        return self._record_fail(
                            name,
                            "Background step did not finish before synchronization timeout",
                            "wait_for_background",
                            None,
                            None,
                            is_noncritical,
                        )
                    continue
                if step.get("background"):
                    t = threading.Thread(target=run_bg_step, args=(step, bg_results), daemon=True)
                    t.start()
                    bg_threads.append(t)
                else:
                    try:
                        resp = run_step_request(step)
                    except Exception as exc:
                        resp = exc
                    if not validate_step_response(step, resp):
                        return False

            # A missing background response cannot establish that its
            # assertions passed, even without an explicit synchronization step.
            for t in bg_threads:
                t.join(timeout=60)
            if any(t.is_alive() for t in bg_threads):
                return self._record_fail(
                    name, "Background step did not finish before completion timeout",
                    "steps", None, None, is_noncritical,
                )
            for step, resp in bg_results:
                if not validate_step_response(step, resp):
                    return False
            self._record_success(name, is_noncritical)
            return True

        query = scm_code or test_case.get("sql") or test_case.get("sparql")
        if query is None:
            return self._record_fail(
                name, "No executable operation: native TDS probes are not supported by this runner"
                if "tds" in test_case else "No executable test operation",
                None, None, test_case.get("expect"), is_noncritical,
            )
        if query and is_perf_test:
            query = query.replace("{rows}", str(perf_rows)).replace("{database}", database)
        is_sparql = "sparql" in test_case
        sql_timeout = int(test_case.get("timeout", 10))
        sql_params = test_case.get("params")

        def execute_sample():
            self._test_context.request_timed_out = False
            if scm_code:
                try:
                    return requests.post(f"{self.base_url}/scm", data=query.encode("utf-8"),
                                         headers=auth_header, timeout=sql_timeout)
                except requests.RequestException as exc:
                    self._test_context.request_timed_out = isinstance(exc, requests.Timeout)
                    self._report_request_exception("SCM", exc, auth_header)
                    return None
            if is_sparql:
                return self.execute_sparql(database, query, auth_header, timeout=sql_timeout)
            return self.execute_sql(
                database, query, auth_header, active_syntax,
                session_id=session_id, timeout=sql_timeout, params=sql_params,
                # Preserve execute_sql's request-safety decision. A case is
                # not permission to replay a possibly committed mutation.
                retry_on_connection_failure=(
                    False if fixture_trial or self._expect_interrupted_ok(test_case.get("expect"))
                    else None
                ),
            )

        def record_baseline_query_failure(response, phase):
            # Only the orchestrator's baseline role may lack an executable query.
            # Setup, transport failures, wrong results and candidate errors still fail.
            if not (fixture_trial and is_perf_test and PERF_AB_MODE == "record"
                    and os.environ.get("PERF_FIXTURE_ROLE") == "A"):
                return False
            timed_out = getattr(self._test_context, "request_timed_out", False)
            query_error = (response is not None and response.status_code in (200, 500)
                           and is_error_response(response))
            if not timed_out and not query_error:
                return False
            self.perf_results[perf_key] = {
                "baseline_failure": {"kind": "timeout" if timed_out else "query_error",
                                     "phase": phase, "timeout_seconds": sql_timeout,
                                     "detail": response.text[:2000] if response is not None else "Request timed out"},
                "timing_aggregation": timing_aggregation,
                "timing_group": test_case.get("timing_group"),
                "repetitions": repeat, "warmup": warmup_runs, "rows": perf_rows,
                "max_regression_pct": max_regression_pct, "workload_sha256": fingerprint,
            }
            print(f"PERF_BASELINE_UNAVAILABLE {name}: {phase} "
                  f"{self.perf_results[perf_key]['baseline_failure']['kind']}")
            if response is not None:
                print(response.text)
            print_memcp_log(tail=100)
            return True

        # TTL preload if SPARQL
        if is_sparql and "ttl_data" in test_case:
            if not self.load_ttl(database, test_case["ttl_data"]):
                return self._record_fail(name, "TTL load failed", query, None, None, is_noncritical)

        # Special handling: SHUTDOWN command triggers graceful restart flow
        response: Optional[requests.Response]
        cpu_pct = None  # CPU load percentage, measured during query execution
        if query and query.strip().upper() == "SHUTDOWN":
            self.before_case_operation(test_case, database)
            supervisor_generation = shared_supervisor_generation()
            # Issue shutdown
            # A graceful shutdown may close this request before a response reaches
            # the client. Do not wait for that same process to become ready again;
            # the managed restart handler below owns process replacement.
            start_ns = time.monotonic_ns()
            resp = self.execute_sql(
                database, query, auth_header, active_syntax,
                retry_on_connection_failure=False,
            )
            if resp is not None and resp.status_code >= 500:
                response = resp
                # A denied shutdown returns an ordinary expected error; it
                # still needs a duration for successful result diagnostics.
                elapsed_ms = (time.monotonic_ns() - start_ns) / 1_000_000
            else:
                # Treat SHUTDOWN as successful regardless of response body, even if the connection closed.
                if self._restart_handler is not None:
                    if not self._restart_handler():
                        return self._record_fail(name, "Restart failed after SHUTDOWN", query, None, None, is_noncritical)
                else:
                    # In connect-only mode the shared test supervisor owns the
                    # process. Its generation barrier prevents the old process,
                    # which may still answer briefly while shutting down, from
                    # being mistaken for the replacement process.
                    restart_timeout = int(test_case.get("restart_timeout", 120))
                    grace_timeout = min(10, restart_timeout)
                    if supervisor_generation is None:
                        ready = wait_for_sql_ready(
                            self.base_url, tc_user, tc_pass, database,
                            timeout=restart_timeout,
                        )
                    else:
                        replaced = wait_for_shared_supervisor_generation(
                            supervisor_generation, grace_timeout,
                        )
                        if not replaced and request_shared_supervisor_restart():
                            replaced = wait_for_shared_supervisor_generation(
                                supervisor_generation,
                                max(1, restart_timeout - grace_timeout),
                            )
                        ready = replaced and wait_for_sql_ready(
                            self.base_url, tc_user, tc_pass, database,
                            timeout=restart_timeout,
                        )
                    if not ready:
                        return self._record_fail(name, "Restart timeout: SQL not ready after SHUTDOWN", query, None, None, is_noncritical)
                self._record_success(name, is_noncritical)
                return True

            response = resp
        else:
            # Show query plan if PERF_EXPLAIN is enabled
            if is_perf_test and PERF_EXPLAIN and not is_sparql and not scm_code:
                explain_resp = self.execute_sql(database, f"DESCRIBE {query}", auth_header, active_syntax)
                if explain_resp and explain_resp.status_code == 200:
                    print(f"    📋 Query plan for {name}:")
                    for line in explain_resp.text.strip().split('\n')[:10]:
                        print(f"       {line[:120]}")

            # Explicit cold planner budget. Unlike max_time, this reads the
            # compile-only phase metric before EXPLAIN warms the plan cache.
            if ((planner_time_limit_ms > 0 or compile_phase_limits_ms or compile_metric_limits)
                    and not is_perf_test and not is_sparql
                    and not test_case.get("expect", {}).get("error")):
                qhead = query.lstrip().upper()
                if qhead.startswith("SELECT") or qhead.startswith("WITH"):
                    compile_sample_count = COMPILE_TIMING_SAMPLES if (
                        planner_time_limit_ms > 0 or compile_phase_limits_ms
                    ) else 1
                    compile_samples = []
                    for _ in range(compile_sample_count):
                        try:
                            compile_resp = self.execute_sql(database, "EXPLAIN COMPILE " + query, auth_header,
                                                            active_syntax, session_id=session_id, timeout=sql_timeout)
                        except Exception:
                            compile_resp = None
                        if compile_resp is None or is_error_response(compile_resp):
                            return self._record_fail(name, "EXPLAIN COMPILE failed", query, compile_resp,
                                                     test_case.get("expect"), is_noncritical)
                        compile_rows = self.parse_jsonl_response(compile_resp)
                        metrics = compile_rows[0] if compile_rows else {}
                        compile_samples.append(metrics)
                    if self.log_times:
                        print(f"COMPILE_TIME samples={json.dumps(compile_samples, separators=(',', ':'))} name={name}")
                    planner_time_ms = statistics.mean(
                        float(metrics.get("planner_total_ns", 0)) for metrics in compile_samples
                    ) / 1_000_000.0
                    if planner_time_limit_ms > 0 and planner_time_ms > planner_time_limit_ms:
                        diag = self._run_on_fail(test_case, database)
                        return self._record_fail(
                            name,
                            f"Planner too slow: {planner_time_ms:.1f}ms > {planner_time_limit_ms:.0f}ms "
                            f"({planner_time_budget_ms:.0f}ms budget + "
                            f"{(PLANNER_TIME_TOLERANCE_FACTOR - 1) * 100:.0f}% tolerance; "
                            f"mean of {compile_sample_count} full compilations)",
                            query, compile_resp, test_case.get("expect"), is_noncritical,
                            planner_time_ms, planner_time_limit_ms, diag,
                        )
                    for phase, limit_ms_value in compile_phase_limits_ms.items():
                        if any(phase not in metrics for metrics in compile_samples):
                            return self._record_fail(
                                name, f"EXPLAIN COMPILE did not report phase {phase}",
                                query, compile_resp, test_case.get("expect"), is_noncritical,
                            )
                        limit_ms = scaled_compile_time_limit_ms(
                            float(limit_ms_value), self.performance_calibration
                        )
                        phase_time_ms = statistics.mean(
                            float(metrics[phase]) for metrics in compile_samples
                        ) / 1_000_000.0
                        if phase_time_ms > limit_ms:
                            diag = self._run_on_fail(test_case, database)
                            return self._record_fail(
                                name,
                                f"Compile phase {phase} too slow: "
                                f"{phase_time_ms:.1f}ms > {limit_ms:.0f}ms "
                                f"(mean of {compile_sample_count} full compilations)",
                                query, compile_resp, test_case.get("expect"), is_noncritical,
                                phase_time_ms, limit_ms, diag,
                            )
                    for metric, limit_value in compile_metric_limits.items():
                        if any(metric not in metrics for metrics in compile_samples):
                            return self._record_fail(
                                name, f"EXPLAIN COMPILE did not report metric {metric}",
                                query, compile_resp, test_case.get("expect"), is_noncritical,
                            )
                        metric_value = max(float(metrics[metric]) for metrics in compile_samples)
                        metric_limit = float(limit_value)
                        if metric_value > metric_limit:
                            diag = self._run_on_fail(test_case, database)
                            return self._record_fail(
                                name,
                                f"Compile metric {metric} too large: "
                                f"{metric_value:g} > {metric_limit:g}",
                                query, compile_resp, test_case.get("expect"), is_noncritical,
                                metric_value, metric_limit, diag,
                            )

            # Hard plan-size limit — the hardware-independent compile-time-blowup
            # detector. Runs BEFORE the timed query so it is not preempted by
            # the (hardware-dependent) wall-clock check. EXPLAIN the query and
            # measure the serialized plan length: a cubic/exponential planner
            # regression produces a cubic/exponential plan regardless of CPU
            # speed, so this trips identically on a fast x86 box and a slow
            # Raspberry Pi. The EXPLAIN also warms the plan cache for the
            # subsequent timed run.
            if (plan_size_limit > 0 and not is_perf_test and not is_sparql
                    and not test_case.get("expect", {}).get("error")):
                qhead = query.lstrip().upper()
                if (qhead.startswith("SELECT") or qhead.startswith("WITH")) and not qhead.startswith("EXPLAIN"):
                    try:
                        explain_resp = self.execute_sql(database, "EXPLAIN " + query, auth_header,
                                                        active_syntax, session_id=session_id, timeout=sql_timeout)
                    except Exception:
                        explain_resp = None
                    if explain_resp is not None and not is_error_response(explain_resp):
                        plan_size = len(explain_resp.text)
                        if plan_size > plan_size_limit:
                            diag = self._run_on_fail(test_case, database)
                            return self._record_fail(name,
                                                     f"Query plan too large (compile-time blowup): {plan_size} chars > {plan_size_limit}",
                                                     query, explain_resp, test_case.get("expect"), is_noncritical, on_fail_diag=diag)

            if not is_perf_test:
                try:
                    repeat = resolve_timing_samples(test_case, False)
                except ValueError as exc:
                    return self._record_fail(name, str(exc), query, None, None, is_noncritical)
            repeatable_query = bool(scm_code) or query.lstrip().upper().startswith("SELECT")
            if ("timing_samples" in test_case or "repetitions" in test_case) and not repeatable_query:
                return self._record_fail(
                    name, "timing_samples/repetitions is only supported for SELECT queries",
                    query, None, None, is_noncritical,
                )
            gate = performance_server_gate(exclusive=True) if is_perf_test else PerformanceGate()
            self.before_case_operation(test_case, database)
            with gate:
                for _ in range(warmup_runs):
                    warm_response = execute_sample()
                    if (is_error_response(warm_response) or warm_response is None
                            or (repeatable_query and not self.validate_expectation(
                                test_case, warm_response, self.parse_jsonl_response(warm_response)))):
                        if record_baseline_query_failure(warm_response, "warmup"):
                            return True
                        diag = self._run_on_fail(test_case, database) if fixture_failure_diagnostics else None
                        return self._record_fail(name, "Warmup failed", query, warm_response,
                                                 test_case.get("expect"), is_noncritical, on_fail_diag=diag)

                # Scans publish telemetry asynchronously after returning the
                # query result. Let warmup-triggered writes, group-cache hooks,
                # and rebuild work settle before the measured request starts.
                # Otherwise their cost is charged nondeterministically to the
                # first sample, which is especially visible for one-shot DML.
                if is_perf_test and warmup_runs > 0:
                    if not wait_for_performance_setup_quiescence(self.base_url):
                        return self._record_fail(
                            name,
                            "Warmup work did not quiesce before measurement",
                            query, None, test_case.get("expect"), is_noncritical,
                        )

                memcp_pid = find_memcp_pid(self.base_url) if is_perf_test else None
                start_cpu = get_process_cpu_times(memcp_pid) if memcp_pid else None
                samples_ns: list = []
                # Only the existing profiled diagnostic process collects spans.
                # Primary measurements perform no extra log reads or requests.
                profile_samples = [] if os.environ.get("MEMCP_CPU_PROFILE_FILE") else None
                response = None
                adaptive_repetitions = (
                    is_perf_test
                    and repeatable_query
                    and "repetitions" not in test_case
                    and "timing_samples" not in test_case
                )
                if not repeatable_query:
                    repeat = 1
                # Validate between timed requests, never inside their measured
                # interval. A later good response cannot hide an earlier error.
                validate_each_sample = fixture_trial or (repeatable_query and (repeat > 1 or adaptive_repetitions))
                measured_total_ns = 0
                for sample_index in range(repeat):
                    log_start = profile_native_log_offset() if profile_samples is not None else None
                    start_ns = time.monotonic_ns()
                    response = execute_sample()
                    end_ns = time.monotonic_ns()
                    sample_ns = end_ns - start_ns
                    samples_ns.append(sample_ns)
                    measured_total_ns += sample_ns
                    if profile_samples is not None:
                        profile_samples.append({
                            "sample_index": sample_index,
                            "start_monotonic_ns": start_ns,
                            "end_monotonic_ns": end_ns,
                            "native_log_pid": memcp_pid,
                            "native_log_start_bytes": log_start,
                            "native_log_end_bytes": profile_native_log_offset(),
                        })
                    if validate_each_sample and ((fixture_trial and response is None)
                            or (response is not None and not self.validate_expectation(
                                test_case, response, self.parse_jsonl_response(response)))):
                        if record_baseline_query_failure(response, "measurement"):
                            return True
                        print(f"    Invalid measured sample: {sample_index + 1}")
                        reason = "Measured sample failed" if fixture_trial else "Expectation mismatch"
                        diag = (None if fixture_trial and not fixture_failure_diagnostics
                                else self._run_on_fail(test_case, database))
                        return self._record_fail(name, reason, query, response,
                                                 test_case.get("expect"), is_noncritical,
                                                 on_fail_diag=diag)
                    if response is None or response.status_code != 200:
                        break  # don't hammer a broken endpoint
                    if adaptive_repetitions and adaptive_measurement_complete(samples_ns):
                        break

                total_ns = measured_total_ns
                # Ordinary latency tests use a median. Cold/warm trade-offs
                # retain every request, then compare complete workload totals
                # across independent fixtures.
                elapsed_ns = performance_measurement_ns(samples_ns, timing_aggregation)
                elapsed_ms = elapsed_ns / 1_000_000
                elapsed_sec = elapsed_ms / 1000

                if self.log_times:
                    print(
                        f"QUERY_TIME total_ns={total_ns} n={len(samples_ns)} "
                        f"measurement_ns={elapsed_ns:.0f} aggregation={timing_aggregation} "
                        f"time_per_repetition_ns={total_ns / len(samples_ns) if timing_aggregation == 'total' else elapsed_ns:.0f} "
                        f"warmup={warmup_runs} name={name}"
                    )

                end_cpu = get_process_cpu_times(memcp_pid) if memcp_pid else None
                cpu_pct = measure_cpu_load(memcp_pid, start_cpu, end_cpu, elapsed_sec) if memcp_pid else None

        if response is None:
            expect = test_case.get("expect", {})
            if self._expect_interrupted_ok(expect):
                self._record_success(name, is_noncritical)
                return True
            # A regression severe enough to be killed by the server's own
            # long-running-query guard never reaches the elapsed_ms > threshold_ms
            # check below -- it arrives here instead, response=None, with no
            # HTTP status to read. A commit trailer that accepted this exact case
            # still applies: the time was measured (the killed sample's wall
            # clock, folded into elapsed_ms same as any other sample) even though
            # the query itself produced no result.
            if is_perf_test and perf_key in self.perf_regression_waivers:
                waiver_reason = self.perf_regression_waivers[perf_key]
                self.waived_regressions.append((name, perf_key, waiver_reason, elapsed_ms, threshold_ms))
                print(f"⚠️  Accepted perf regression: {name} (killed, no response, {elapsed_ms:.1f}ms measured) — {waiver_reason}")
                self._record_success(name, is_noncritical, elapsed_ms, threshold_ms, perf_rows)
                return True
            return self._record_fail(name, "No response", query, None, None, is_noncritical)

        results = self.parse_jsonl_response(response)

        # Correctness is independent of timing. A slow wrong result must be
        # reported as a mismatch, not hidden behind an exceeded time budget.
        expectation_matches = self.validate_expectation(test_case, response, results)
        if not expectation_matches:
            diag = self._run_on_fail(test_case, database)
            return self._record_fail(name, "Expectation mismatch", query, response,
                                     test_case.get("expect"), is_noncritical,
                                     on_fail_diag=diag)

        # Check performance threshold
        if is_perf_test and PERF_AB_MODE == "compare" and baseline_time:
            # Shared runners have a small fixed scheduling/HTTP noise floor.
            # Amortize it over the complete measurement block instead of
            # weakening the percentage gate for every individual query run.
            threshold_ms = performance_ab_threshold_ms(
                float(baseline_time), max_regression_pct,
                int(baseline.get("warmup", 2)), warmup_runs,
                len(samples_ns), 0 if timing_aggregation == "total" else PERF_AB_JITTER_MS,
            )
            change_pct = (elapsed_ms / float(baseline_time) - 1.0) * 100.0
            print(
                f"PERF_AB {name}: {float(baseline_time):.3f}ms -> "
                f"{elapsed_ms:.3f}ms per repetition ({change_pct:+.1f}%)"
            )
        if is_perf_test and PERF_AB_MODE != "record" and elapsed_ms > threshold_ms:
            waiver_reason = self.perf_regression_waivers.get(perf_key)
            if waiver_reason is None:
                diag = self._run_on_fail(test_case, database)
                print(f"    Hint: if this regression is known and accepted, add to a commit message:")
                print(f"      Perf-Regression-Accepted: {perf_key} | <reason>")
                return self._record_fail(name, f"Too slow: {elapsed_ms:.1f}ms > {threshold_ms:.0f}ms", query, response,
                                         test_case.get("expect"), is_noncritical, elapsed_ms, threshold_ms, diag)
            # A commit trailer named this exact case: report the regression
            # loudly but let the case through to the normal success path
            # below (which still validates expect: and records the real
            # numbers) instead of failing the build.
            self.waived_regressions.append((name, perf_key, waiver_reason, elapsed_ms, threshold_ms))
            print(f"⚠️  Accepted perf regression: {name} ({elapsed_ms:.1f}ms > {threshold_ms:.0f}ms) — {waiver_reason}")

        # Hard wall-clock limit — applies to every non-perf test case. A query
        # without an explicit `max_time` annotation must finish within
        # DEFAULT_MAX_TIME_SEC; slower queries must declare a higher limit so the
        # time budget stays explicit and visible in the test spec.
        hard_limit_ms = None
        if (not is_perf_test and response.status_code == 200
                and not self._expect_interrupted_ok(test_case.get("expect"))):
            # max_time is a reference-machine budget.  Only its wall-clock
            # enforcement is machine-scaled; correctness, plan size, planner
            # metrics, data volume, and test criticality remain unchanged.
            hard_limit_ms = scaled_wall_clock_limit_ms(
                hard_limit_sec, self.performance_calibration
            )
            if elapsed_ms > hard_limit_ms:
                diag = self._run_on_fail(test_case, database)
                return self._record_fail(name, f"Too slow (hard limit): {elapsed_ms:.1f}ms > {hard_limit_ms:.0f}ms", query, response,
                                         test_case.get("expect"), is_noncritical, elapsed_ms, hard_limit_ms, diag)

        if is_perf_test:
            heap_mb = heap_bytes / (1024 * 1024) if heap_bytes else None
            self._record_success(name, is_noncritical, elapsed_ms, threshold_ms, perf_rows, heap_mb, cpu_pct)
            result = {
                "time_ms": elapsed_ms,
                "time_per_repetition_ms": elapsed_ms / len(samples_ns) if timing_aggregation == "total" else elapsed_ms,
                "timing_aggregation": timing_aggregation,
                "timing_group": test_case.get("timing_group"),
                "total_ms": total_ns / 1_000_000,
                "repetitions": len(samples_ns),
                "warmup": warmup_runs,
                "rows": perf_rows,
                "max_regression_pct": max_regression_pct,
                "workload_sha256": fingerprint,
            }
            if os.environ.get("PERF_FIXTURE_TRIAL"):
                result["samples_ns"] = samples_ns
            if profile_samples is not None:
                result["profile_samples"] = profile_samples
            self.perf_results[perf_key if PERF_AB_MODE else name] = result
        else:
            self._record_success(name, is_noncritical, elapsed_ms, hard_limit_ms)
        return True

    def validate_expectation(self, test_case: Dict, response: requests.Response, results: Optional[List[Dict]]) -> bool:
        expect = test_case.get("expect", {})

        if self._expect_interrupted_ok(expect):
            return True

        if expect.get("error"):
            if not is_error_response(response):
                return False
            if "contains" in expect:
                needles = expect["contains"] if isinstance(expect["contains"], list) else [expect["contains"]]
                for needle in needles:
                    if str(needle) not in response.text:
                        return False
            if "not_contains" in expect:
                needles = expect["not_contains"] if isinstance(expect["not_contains"], list) else [expect["not_contains"]]
                for needle in needles:
                    if str(needle) in response.text:
                        return False
            return True

        if is_error_response(response):
            return False

        if "content_type" in expect:
            if expect["content_type"] not in response.headers.get("Content-Type", ""):
                return False

        if "result_contains" in expect or "result_not_contains" in expect or "result_occurrences" in expect:
            result_text = response.text
            if results is not None:
                result_text += "\n" + json.dumps(results, sort_keys=True, ensure_ascii=False)
                # /scm may return a JSON string containing an EXPLAIN form.
                # Match its decoded text, as with text inside SQL result rows.
                result_text += "\n" + "\n".join(value for value in results if isinstance(value, str))
            if "result_contains" in expect:
                needles = expect["result_contains"] if isinstance(expect["result_contains"], list) else [expect["result_contains"]]
                for needle in needles:
                    if str(needle) not in result_text:
                        return False
            if "result_not_contains" in expect:
                needles = expect["result_not_contains"] if isinstance(expect["result_not_contains"], list) else [expect["result_not_contains"]]
                for needle in needles:
                    if str(needle) in result_text:
                        return False
            if "result_occurrences" in expect:
                for item in expect["result_occurrences"]:
                    needle = str(item["text"])
                    if response.text.count(needle) != item["count"]:
                        return False

        if "affected_rows" in expect:
            expected = expect["affected_rows"]
            if type(expected) is not int or expected < 0:
                return False
            # Older HTTP SQL versions returned a genuinely empty body for zero
            # DML. Normalize only that protocol version to the explicit scalar
            # completion; never infer success from the permissive JSONL parser
            # discarding malformed text, unrelated rows or missing count fields.
            text = response.text.strip()
            if not text:
                if expected != 0:
                    return False
                completion = {"affected_rows": 0}
            else:
                def completion_object(fields):
                    if len(fields) != 1:
                        raise ValueError("DML completion requires one count field")
                    return dict(fields)
                try:
                    completion = json.loads(text, object_pairs_hook=completion_object)
                except (TypeError, ValueError):
                    return False
            if (not isinstance(completion, dict)
                    or set(completion) != {"affected_rows"}
                    or type(completion["affected_rows"]) is not int
                    or completion["affected_rows"] != expected):
                return False
            # Keep cardinality and data assertions effective for both protocol
            # versions instead of returning early after the count comparison.
            results = [completion]

        if results is None:
            return False

        if "result" in expect:
            if (len(results) != 1 or type(results[0]) is not type(expect["result"])
                    or results[0] != expect["result"]):
                return False

        if expect.get("rows") is not None:
            if len(results) != expect["rows"]:
                return False

        if "unordered" in expect:
            # This is an explicit complete multiset contract, never an inferred
            # SQL ordering rule or a fallback after an ordered comparison fails.
            if expect["unordered"] is not True or not isinstance(expect.get("data"), list):
                return False
            canonical_row = lambda row: json.dumps(row, sort_keys=True, ensure_ascii=False)
            if Counter(map(canonical_row, expect["data"])) != Counter(map(canonical_row, results)):
                return False
        elif expect.get("data"):
            for i, row in enumerate(expect["data"]):
                if i >= len(results):
                    return False
                # /scm returns JSON values, not necessarily SQL row objects.
                # Keep these cases in the measured A/B path and validate the
                # value instead of bypassing assertions or calling .items().
                if not isinstance(row, dict):
                    if type(row) is not type(results[i]) or row != results[i]:
                        return False
                    continue
                if not isinstance(results[i], dict):
                    return False
                for k, v in row.items():
                    if k not in results[i]:
                        return False
                    if isinstance(v, float) and isinstance(results[i].get(k), (int, float)):
                        if abs(results[i][k] - v) > 0.01:
                            return False
                    elif results[i].get(k) != v:
                        return False
        return True

    # ----------------------
    # Setup & Cleanup
    # ----------------------
    def run_setup(self, setup_steps: List[Dict], database: str) -> bool:
        self.setup_operations = []
        self.current_database = database
        setup_started = time.monotonic()
        for idx, step in enumerate(setup_steps, start=1):
            step_started = time.monotonic()
            self.setup_operations.append(step)
            if check_ram_pressure():
                trip_ram_abort(f"suite setup step {idx}")
            if ram_pressure_abort.is_set():
                print("❌ Setup aborted due to RAM pressure")
                return False
            setup_remaining = PERF_SETUP_MAX_TIME_SEC - (time.monotonic() - setup_started)
            if PERF_TEST_ENABLED and setup_remaining <= 0:
                print(f"❌ Setup exceeded {PERF_SETUP_MAX_TIME_SEC:g}s limit")
                return False
            expect_error = self._step_expects_error(step)
            if "sql" in step:
                with performance_server_gate():
                    resp = self.execute_sql(
                        database, step['sql'], syntax=self._operation_syntax(step, self.suite_syntax),
                        timeout=(
                            max(1, min(int(step.get("timeout", 600)), math.ceil(setup_remaining)))
                            if PERF_TEST_ENABLED else int(step.get("timeout", 600))
                        ),
                    )
                if resp is None:
                    print(f"❌ Setup step {idx} failed: no response")
                    print(f"    SQL: {step.get('sql','')[:300]}")
                    return False
                if expect_error:
                    if not is_error_response(resp):
                        print(f"❌ Setup step {idx} failed: expected error but succeeded")
                        print(f"    SQL: {step.get('sql','')[:300]}")
                        print(f"    HTTP {resp.status_code}: {resp.text[:500]}")
                        return False
                elif is_error_response(resp):
                    print(f"❌ Setup step {idx} failed")
                    print(f"    SQL: {step.get('sql','')[:300]}")
                    print(f"    HTTP {resp.status_code}: {resp.text[:500]}")
                    return False
            elif "scm" in step:
                scm_code = self._scm_abi_sources.get(step["scm"], step["scm"])
                try:
                    url = f"{self.base_url}/scm"
                    with performance_server_gate():
                        resp = requests.post(
                            url, data=scm_code.encode("utf-8"), headers=self.auth_header,
                            timeout=(
                                max(1, min(int(step.get("timeout", 600)), math.ceil(setup_remaining)))
                                if PERF_TEST_ENABLED else int(step.get("timeout", 600))
                            ),
                        )
                except Exception as e:
                    print(f"❌ Setup step {idx} failed: SCM exception: {e}")
                    print(f"    SCM: {scm_code[:300]}")
                    return False
                if resp is None:
                    print(f"❌ Setup step {idx} failed: no SCM response")
                    print(f"    SCM: {scm_code[:300]}")
                    return False
                if expect_error:
                    if not is_error_response(resp):
                        print(f"❌ Setup step {idx} failed: expected SCM error but succeeded")
                        print(f"    SCM: {scm_code[:300]}")
                        print(f"    HTTP {resp.status_code}: {resp.text[:500]}")
                        return False
                elif is_error_response(resp):
                    print(f"❌ Setup step {idx} failed")
                    print(f"    SCM: {scm_code[:300]}")
                    print(f"    HTTP {resp.status_code}: {resp.text[:500]}")
                    return False
            else:
                print(f"❌ Setup step {idx} failed: unknown step type (expected sql or scm)")
                return False
            if os.environ.get("PERF_FIXTURE_TRIAL"):
                print(f"PERF_SETUP_STEP index={idx} elapsed_ms={(time.monotonic() - step_started) * 1000:.3f}", flush=True)
        return True

    def run_cleanup(self, cleanup_steps: List[Dict], database: str,
                    session_id: Optional[str] = None) -> bool:
        success = True
        for index, step in enumerate(cleanup_steps, start=1):
            step_session_id = step.get("session_id", session_id)
            statement = step.get("sql", step.get("scm"))
            response = None
            reason = "Cleanup failed"
            try:
                with performance_server_gate():
                    if "sql" in step:
                        response = self.execute_sql(
                            database, statement, syntax=self._operation_syntax(step, self.suite_syntax),
                            session_id=step_session_id, timeout=int(step.get("timeout", 30)),
                        )
                    elif "scm" in step:
                        statement = self._scm_abi_sources.get(statement, statement)
                        headers = dict(self.auth_header)
                        if step_session_id:
                            headers["X-Session-Id"] = step_session_id
                        response = requests.post(
                            f"{self.base_url}/scm", data=statement.encode("utf-8"), headers=headers,
                            timeout=int(step.get("timeout", 30)),
                        )
                    else:
                        raise ValueError("expected sql or scm cleanup step")
                if response is not None and not is_error_response(response):
                    continue
            except Exception as exc:
                reason = f"Cleanup failed: {exc}"
            # Cleanup failure is independently critical: leaked fixtures or
            # global settings invalidate subsequent tests, even after a pass.
            self.test_count += 1
            self._record_fail(f"Cleanup step {index}", reason, statement, response, None)
            success = False
        return success

    def _step_expects_error(self, step: Any) -> bool:
        if not isinstance(step, dict):
            return False
        if step.get("error_expected") is True:
            return True
        expect = step.get("expect")
        if isinstance(expect, dict) and expect.get("error") is True:
            return True
        return False

    # ----------------------
    # Parallel test groups
    # ----------------------
    def _run_parallel_group(self, tests: List[Dict], database: str) -> None:
        """Run a list of test cases concurrently using threads."""
        results = [None] * len(tests)  # True/False per test
        lock = threading.Lock()

        def run_one(idx, tc):
            ok = self.run_test_case(tc, database)
            with lock:
                results[idx] = ok

        threads = []
        for idx, tc in enumerate(tests):
            t = threading.Thread(target=run_one, args=(idx, tc), daemon=True)
            threads.append(t)
            t.start()
        for t in threads:
            t.join(timeout=120)

    def _format_duration(self, seconds: float) -> str:
        total_ms = int(seconds * 1000)
        mins, rem_ms = divmod(total_ms, 60_000)
        secs, ms = divmod(rem_ms, 1000)
        if mins > 0:
            return f"{mins}m {secs}s {ms}ms"
        return f"{secs}s {ms}ms"

    # ----------------------
    # Spec Runner
    # ----------------------
    def prepare_test_spec(self, spec_file: str) -> bool:
        """Run a suite's top-level setup without starting any test case."""
        with open(spec_file, 'r') as f:
            spec = yaml.safe_load(f) or {}
        metadata = spec.get('metadata', {}) or {}
        if suite_requires_cluster(metadata) and not self.cluster_mode:
            print(f"⏭️  Cluster suite: {spec_file} (use tools/replication_cluster_stress.py)")
            return True
        self.current_spec_file = spec_file
        self._scm_abi_sources = scm_abi_fixture_sources(spec_file, spec)
        self.suite_metadata = metadata
        self.suite_syntax = self._normalize_syntax(metadata.get("syntax"))
        self.current_suite_setup = spec.get('setup') or []
        self.ensure_runner_config_loaded()
        self.ensure_database(self.default_database)
        setup = spec.get('setup')
        return not setup or self.run_setup(setup, self.default_database)

    def run_test_spec(self, spec_file: str, setup_done: bool = False) -> bool:
        with open(spec_file, 'r') as f:
            spec = yaml.safe_load(f)
        with suite_filesystem_fixture(spec.get("metadata", {}) or {}):
            return self._run_test_spec(spec_file, spec, setup_done)

    def _run_test_spec(self, spec_file: str, spec: Dict, setup_done: bool) -> bool:
        self.current_spec_file = spec_file
        self._scm_abi_sources = scm_abi_fixture_sources(spec_file, spec)
        metadata = spec.get('metadata', {})
        if suite_requires_cluster(metadata) and not self.cluster_mode:
            print(f"⏭️  Cluster suite: {spec_file} (use tools/replication_cluster_stress.py)")
            return True
        self.suite_metadata = metadata or {}
        self.suite_syntax = self._normalize_syntax(self.suite_metadata.get("syntax"))
        self.current_suite_setup = spec.get('setup') or []
        database = self.default_database

        if metadata.get('disabled'):
            print(f"⏭️  Suite disabled: {metadata.get('description', spec_file)}")
            return True

        suite_start = time.perf_counter()
        waived_before_suite = len(self.waived_regressions)
        self.ensure_runner_config_loaded()

        # Load performance baselines for this machine
        if PERF_TEST_ENABLED:
            start_ram_monitor()
            if PERF_CALIBRATE:
                self.perf_baselines = {}  # reset rows to PERF_DEFAULT_ROWS
                print("🔧 Calibration mode: resetting baselines to current times")

        print(f"🎯 Running suite: {metadata.get('description', spec_file)}")
        print(f"💾 Database: {database}")
        calibration = self.performance_calibration
        print(
            "⚖️  Wall-clock scale: "
            f"{calibration['scale']:.2f}x ({calibration['architecture']}, "
            f"reference {calibration['measured_ns'] / 1_000_000:.1f}/"
            f"{calibration['reference_ns'] / 1_000_000:.1f}ms)"
        )

        self.ensure_database(database)

        raw_cases = spec.get('test_cases', [])
        total_declared_cases = sum(int(tc.get('repeat', 1)) * len(tc.get('tests', [])) if isinstance(tc, dict) and 'repeat' in tc else 1 for tc in raw_cases)

        if not setup_done and spec.get('setup') and not self.run_setup(spec['setup'], database):
            print("❌ Setup failed")
            self._bump_failure_counter(_suite_failure_key(spec_file))
            if self.fail_fast and total_declared_cases > 0:
                print(f"⏭️  Fail-fast skipped {total_declared_cases} tests after setup failure")
            print(f"⏱️  Suite duration: {self._format_duration(time.perf_counter() - suite_start)}")
            return False

        if (PERF_TEST_ENABLED and not setup_done and metadata.get('restart_after_setup')
                and not self.restart_server_after_setup(database)):
            print("❌ Restart after setup failed")
            return False

        # Expand repeat blocks into flat test_cases list, then run.
        # A repeat block looks like: { repeat: N, delay_ms: 50, tests: [...] }
        # The inner tests are duplicated N times with iteration-suffixed names
        # and parallel group keys to avoid collisions between iterations.
        # Optional delay_ms inserts a sleep between iterations to hit different
        # timing windows in race-condition tests.
        test_cases = []
        for tc in raw_cases:
            if 'repeat' in tc:
                n = int(tc['repeat'])
                delay_ms = int(tc.get('delay_ms', 0))
                inner = tc.get('tests', [])
                for iteration in range(n):
                    if iteration > 0 and delay_ms > 0:
                        test_cases.append({'_delay_ms': delay_ms})
                    for inner_tc in inner:
                        expanded = dict(inner_tc)
                        expanded['name'] = f"{inner_tc.get('name', '?')} (iter {iteration+1}/{n})"
                        if 'parallel' in expanded:
                            expanded['parallel'] = f"{expanded['parallel']}_{iteration}"
                        test_cases.append(expanded)
            else:
                test_cases.append(tc)

        if PERF_AB_MODE:
            test_cases = [
                test_case for test_case in test_cases
                if "threshold_ms" in test_case
            ]

        if PERF_AB_MODE and self._perf_round_count:
            # Each suite contributes at most one case to a round. Empty suites
            # still join both barriers so shorter YAMLs cannot let another
            # suite begin its next fill while measurements are in progress.
            for round_index in range(self._perf_round_count):
                if round_index < len(test_cases):
                    self.run_test_case(test_cases[round_index], database)
                    if self.failed_critical > 0:
                        self.abort_performance_round()
                else:
                    try:
                        self._perf_round_setup_barrier.wait(
                            timeout=PERF_SETUP_MAX_TIME_SEC * 2 + 10,
                        )
                    except threading.BrokenBarrierError:
                        if self._perf_round_failed is not None:
                            self._perf_round_failed.set()
                try:
                    self._perf_round_done_barrier.wait(
                        timeout=PERF_SETUP_MAX_TIME_SEC * 2 + 10,
                    )
                except threading.BrokenBarrierError:
                    if self._perf_round_failed is not None:
                        self._perf_round_failed.set()
                    break
        else:
            # Preserve declared concurrency in every mode. Fail-fast stops only
            # after the complete parallel group containing the first failure.
            i = 0
            while i < len(test_cases):
                tc = test_cases[i]
                if '_delay_ms' in tc:
                    time.sleep(tc['_delay_ms'] / 1000.0)
                    i += 1
                    continue
                group = tc.get('parallel')
                if group:
                    group_tests = [tc]
                    j = i + 1
                    while j < len(test_cases) and test_cases[j].get('parallel') == group:
                        group_tests.append(test_cases[j])
                        j += 1
                    print(f"⚡ Running {len(group_tests)} tests in parallel group '{group}'")
                    self._run_parallel_group(group_tests, database)
                    i = j
                else:
                    self.run_test_case(tc, database)
                    i += 1
                if self.fail_fast and self.failed_critical > 0:
                    remaining_tests = sum(1 for pending in test_cases[i:] if '_delay_ms' not in pending)
                    if remaining_tests > 0:
                        print(f"⏭️  Fail-fast skipped {remaining_tests} tests after the first failure")
                    break

        if spec.get('cleanup'):
            self.run_cleanup(spec['cleanup'], database)

        print("="*60)
        total = self.test_count
        passed = self.test_passed
        failed_total = len(self.failed_tests)
        failed_noncrit = self.failed_noncritical
        failed_crit = self.failed_critical
        print(f"📊 Results: {passed}/{total} passed | Failures: {failed_total} | Noncritical failures: {failed_noncrit}")
        if self.failed_tests:
            print("❌ Failed:")
            for name, is_noncrit in self.failed_tests:
                suffix = " (noncritical)" if is_noncrit else ""
                print(f"   {'⚠️' if is_noncrit else '❌'} {name}{suffix}")
        else:
            print("🎉 All tests passed!")
        suite_waivers = self.waived_regressions[waived_before_suite:]
        if suite_waivers:
            print(f"⚠️  Accepted regressions: {len(suite_waivers)}")
            for waived_name, waived_key, waived_reason, waived_ms, waived_threshold_ms in suite_waivers:
                print(f"   ⚠️  {waived_name} ({waived_ms:.1f}ms > {waived_threshold_ms:.0f}ms) — {waived_reason}")
        print(f"⏱️  Suite duration: {self._format_duration(time.perf_counter() - suite_start)}")
        print("="*60)

        # Update performance baselines on success (or in calibration mode)
        if (PERF_TEST_ENABLED and PERF_AB_MODE != "compare" and self.perf_results
                and (failed_crit == 0 or PERF_CALIBRATE)):
            self.save_perf_baselines()

        if PERF_AB_MODE == "compare":
            prefix = performance_case_key(spec_file, "").removesuffix("::") + "::"
            expected = {
                key for key in self.perf_baselines
                if isinstance(key, str) and key.startswith(prefix)
            }
            missing = sorted(expected - self.perf_seen)
            for key in missing:
                self._record_fail(
                    key, "Performance case from baseline is missing in candidate",
                    None, None, None,
                )
            failed_crit = self.failed_critical

        # Print memcp log on critical failures to aid debugging
        if failed_crit > 0:
            self._bump_failure_counter(_suite_failure_key(spec_file))
            print_memcp_log(tail=100)

        # Suite success is determined solely by critical tests
        return failed_crit == 0

@contextmanager
def suite_filesystem_fixture(metadata: Dict):
    """Own a bounded filesystem fixture across a suite, including server restarts."""
    fixture = metadata.get("filesystem_fixture")
    if fixture is None or metadata.get("disabled"):
        yield
        return
    if fixture != "root_ancestors" or metadata.get("isolated") is not True:
        raise ValueError("filesystem_fixture requires the root_ancestors preset and isolated: true")
    configured = os.environ.get("MEMCP_TEST_DATA_DIR")
    if not configured:
        raise ValueError("filesystem_fixture requires a managed MEMCP_TEST_DATA_DIR")
    data = Path(configured).resolve(strict=True)
    if not data.is_dir():
        raise ValueError("filesystem_fixture data path is not a directory")
    # Names and targets are owned by this preset; YAML cannot select arbitrary
    # files, shell commands, link destinations or preexisting directories.
    link = data / "filesystem_ancestry_link"
    info = data / "filesystem_ancestry_fixture.txt"
    if link.exists() or link.is_symlink() or info.exists() or info.is_symlink():
        raise ValueError("filesystem_fixture refuses to replace an existing fixture path")
    linked = described = False
    with tempfile.TemporaryDirectory(prefix="memcp-root-ancestors-") as temporary:
        outside = Path(temporary)
        (outside / "existing").mkdir()
        try:
            link.symlink_to(outside, target_is_directory=True)
            linked = True
            with info.open("x", encoding="utf-8") as output:
                described = True
                json.dump({"outside": str(outside)}, output)
            yield
        finally:
            if described:
                info.unlink(missing_ok=True)
            if linked:
                link.unlink(missing_ok=True)


def wait_for_sql_ready(base_url: str, username: str = "root", password: str = "admin", database: str = "memcp-tests", timeout: int = 30) -> bool:
    auth = b64encode(f"{username}:{password}".encode()).decode()
    headers = {
        "Authorization": f"Basic {auth}",
        "Content-Type": "text/plain; charset=utf-8",
    }
    sql_url = f"{base_url}/sql/{quote(database, safe='')}"
    for _ in range(timeout):
        try:
            resp = requests.post(sql_url, data="SELECT 1".encode("utf-8"), headers=headers, timeout=2)
            if resp is not None and resp.status_code == 200:
                return True
        except Exception:
            pass
        time.sleep(1)
    return False


def wait_for_memcp(port=4321, timeout=30) -> bool:
    return wait_for_sql_ready(f"http://localhost:{port}", timeout=timeout)


def request_shared_supervisor_restart() -> bool:
    """Request replacement of the shared test process, if one owns this run."""
    value = os.environ.get("MEMCP_TEST_SUPERVISOR_PID", "")
    try:
        supervisor_pid = int(value)
    except ValueError:
        return False
    if supervisor_pid <= 1:
        return False
    try:
        os.kill(supervisor_pid, signal.SIGUSR1)
        return True
    except OSError:
        return False


def shared_supervisor_generation() -> Optional[str]:
    """Return the current shared-server generation, if the supervisor exposes it."""
    path = os.environ.get("MEMCP_TEST_SUPERVISOR_GENERATION_FILE", "")
    if not path:
        return None
    try:
        return Path(path).read_text(encoding="utf-8").strip() or None
    except OSError:
        return None


def wait_for_shared_supervisor_generation(previous: str, timeout: int) -> bool:
    """Wait until the supervisor has started a different MemCP process."""
    deadline = time.monotonic() + max(0, timeout)
    while time.monotonic() < deadline:
        current = shared_supervisor_generation()
        if current is not None and current != previous:
            return True
        time.sleep(0.05)
    return False

_memcp_log_file: str = ""

def prepare_memcp_data_dir(port: int) -> Tuple[str, Optional[Path]]:
    """Return the runner data directory and the path it owns, if any."""
    configured = os.environ.get("MEMCP_TEST_DATA_DIR")
    if configured:
        return configured, None
    owned = Path(tempfile.mkdtemp(prefix=f"memcp-sql-tests-{port}-"))
    return str(owned), owned


def cleanup_memcp_artifacts(owned_data_dir: Optional[Path]) -> None:
    """Remove only temporary files and directories created by this runner."""
    # An A/B verdict is computed after successful fixture processes exit.
    # Retain their engine logs too, not only logs from query-level failures.
    artifact = os.environ.get("MEMCP_SERVER_LOG_ARTIFACT")
    if artifact and _memcp_log_file:
        shutil.copyfile(_memcp_log_file, artifact)
    if owned_data_dir is not None:
        shutil.rmtree(owned_data_dir, ignore_errors=True)
    if _memcp_log_file:
        try:
            Path(_memcp_log_file).unlink()
        except FileNotFoundError:
            pass


def profile_native_log_offset() -> Optional[int]:
    """Diagnostic-only byte position in this managed process's existing log."""
    if not _memcp_log_file:
        return None
    try:
        return os.stat(_memcp_log_file).st_size
    except OSError:
        return None


def start_memcp_process(
    port: int, enable_mysql: bool = False, data_dir: Optional[str] = None,
    enable_tds: bool = False,
) -> subprocess.Popen | None:
    global _memcp_log_file, _owned_memcp_process
    proc = None
    logfile = None
    try:
        # Test-runner contract: every managed runner owns one data directory for
        # all suites in this process, so restart/shutdown scenarios keep state
        # without depending on a developer's persistent ./data credentials.
        datadir = data_dir or os.environ.get(
            "MEMCP_TEST_DATA_DIR", str(Path(tempfile.gettempdir()) / f"memcp-sql-tests-{port}")
        )
        _memcp_log_file = str(Path(tempfile.gettempdir()) / f"memcp-test-{port}.log")
        env = os.environ.copy()
        memcp_bin = os.environ.get("MEMCP_BINARY", "./memcp")
        logfile = open(_memcp_log_file, 'w')
        cmd = [
            memcp_bin, "-data", datadir,
            f"--api-port={port}", f"--mysql-port={port+1000}", "--mysql-socket=",
        ]
        if not enable_mysql:
            cmd.append("--disable-mysql")
        if enable_tds:
            cmd.extend([f"--tds-port={port+2000}", "--tds-database=memcp-tests"])
        if profile := env.get("MEMCP_CPU_PROFILE_FILE"):
            cmd.extend(["-profile", profile])
        cmd.append("lib/main.scm")
        worktree = os.environ.get(
            "MEMCP_TEST_WORKTREE", os.path.dirname(os.path.abspath(__file__))
        )
        proc = subprocess.Popen(cmd, cwd=worktree,
           env=env, stdin=subprocess.PIPE, stdout=logfile, stderr=logfile, text=True)
        _owned_memcp_process = proc
        if not wait_for_memcp(port, timeout=MEMCP_START_TIMEOUT):
            print_memcp_log(tail=50)
            stop_memcp_process(proc)
            return None
        return proc
    except Exception:
        if proc is not None:
            stop_memcp_process(proc)
        return None
    finally:
        if logfile is not None:
            logfile.close()

def print_memcp_log(tail: int = 100) -> None:
    if not _memcp_log_file:
        return
    try:
        # A Go crash dump can be much longer than the console tail. Preserve
        # its beginning (panic and faulting goroutine) before runner cleanup.
        artifact = os.environ.get("MEMCP_FAILURE_LOG_ARTIFACT")
        if artifact:
            shutil.copyfile(_memcp_log_file, artifact)
        with open(_memcp_log_file, 'r') as f:
            lines = f.readlines()
        if not lines:
            return
        snippet = lines[-tail:]
        print(f"\n--- memcp log (last {len(snippet)} lines from {_memcp_log_file}) ---")
        print("".join(snippet), end="")
        print("--- end memcp log ---\n")
    except Exception:
        pass

def get_memcp_api_port(proc: subprocess.Popen) -> Optional[int]:
    try:
        args = proc.args if isinstance(proc.args, list) else [proc.args]
        for arg in args:
            if isinstance(arg, str) and arg.startswith("--api-port="):
                return int(arg.split("=", 1)[1])
    except Exception:
        pass
    return None

def stop_memcp_process(proc: subprocess.Popen) -> None:
    global _owned_memcp_process
    if _owned_memcp_process is proc:
        _owned_memcp_process = None
    port = get_memcp_api_port(proc)
    try:
        if proc.stdin is not None and not proc.stdin.closed:
            proc.stdin.close()
    except Exception:
        pass
    try:
        proc.wait(timeout=10)
        return
    except Exception:
        pass
    if port is not None:
        kill_memcp_by_port(port)
    try:
        proc.kill()
    except Exception:
        pass
    try:
        proc.wait(timeout=10)
    except Exception:
        try:
            if port is not None:
                kill_memcp_by_port(port)
        except Exception:
            pass

def kill_memcp_by_port(port: int) -> None:
    pattern = f"memcp.*--api-port={port}"
    try:
        subprocess.run(["pkill", "-f", pattern], check=False)
    except Exception:
        pass

def find_free_port(start: int = 20000, end: int = 60000) -> int:
    """Find a free TCP port in the given range, trying random candidates first."""
    # A probe socket is closed before startup. Do not choose listener ports
    # that outgoing HTTP connections may claim during that gap (or a restart).
    # Reserve the runner's API/MySQL/TDS offsets outside Linux's ephemeral range.
    try:
        ephemeral_start, ephemeral_end = map(
            int, Path("/proc/sys/net/ipv4/ip_local_port_range").read_text().split(),
        )
    except (OSError, ValueError):
        ephemeral_start, ephemeral_end = 49152, 65535
    available = [
        port for port in range(start, end)
        if all(not ephemeral_start <= port + offset <= ephemeral_end
               for offset in (0, 1000, 2000))
    ]
    candidates = random.sample(available, min(200, len(available)))
    for port in candidates:
        try:
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                # Reuse-enabled bind can accept a port already claimed by
                # another bound socket. Managed listener probes need exclusive
                # ownership, including before the other socket starts listening.
                s.bind(('', port))
                return port
        except OSError:
            continue
    raise RuntimeError("No free port found in range %d-%d" % (start, end))


def load_suite_spec(spec_file: str) -> Dict[str, Any]:
    with open(spec_file, 'r') as f:
        spec = yaml.safe_load(f)
    return spec if isinstance(spec, dict) else {}


def suite_metadata(spec: Dict[str, Any]) -> Dict[str, Any]:
    metadata = spec.get('metadata', {})
    return metadata if isinstance(metadata, dict) else {}


def suite_requires_cluster(metadata: Dict[str, Any]) -> bool:
    """Only the execution environment differs; cases keep the ordinary schema."""
    value = metadata.get("cluster")
    if value is None or value is False:
        return False
    if value is True or isinstance(value, dict):
        return True
    raise ValueError("metadata.cluster must be a boolean or mapping")


def ordinary_suite_inputs(spec_files: List[str]) -> Tuple[List[str], bool, bool]:
    """Collect ports only for suites assigned to the ordinary server."""
    ordinary_specs = []
    enable_mysql = enable_tds = False
    for path in spec_files:
        metadata = suite_metadata(load_suite_spec(path))
        if suite_requires_cluster(metadata):
            print(f"⏭️  Cluster suite: {path} (use tools/replication_cluster_stress.py)")
        else:
            ordinary_specs.append(path)
            enable_mysql = enable_mysql or bool(metadata.get("requires_mysql"))
            enable_tds = enable_tds or bool(metadata.get("requires_tds"))
    return ordinary_specs, enable_mysql, enable_tds


def suite_scan_debugging(spec_file: str) -> bool:
    return _suite_scan_debugging(spec_file, load_suite_spec(spec_file))


def _suite_scan_debugging(spec_file: str, spec: Dict[str, Any]) -> bool:
    """Declare scan diagnostics without changing a shared flag in test cases."""
    metadata = suite_metadata(spec)
    value = metadata.get("scan_debugging", False)
    if not isinstance(value, bool):
        raise ValueError(f"{spec_file}: metadata.scan_debugging must be boolean")
    if value:
        writes = set(re.findall(r'\(\s*settings\s+"([^"\n]+)"\s+[^)\s]',
                                Path(spec_file).read_text()))
        if "ScanDebugging" in writes:
            raise ValueError(f"{spec_file}: the runner owns ScanDebugging; remove case-level toggles")
        if writes and not metadata.get("isolated"):
            raise ValueError(f"{spec_file}: global setting changes require isolated: true")
        if (re.search(r'\bTRUNCATE\s+(?:TABLE\s+)?`?system_statistic`?\s*\.\s*`?scans`?\b',
                      Path(spec_file).read_text(), re.IGNORECASE)
                and not metadata.get("isolated")):
            raise ValueError(f"{spec_file}: global scan-log resets require isolated: true")
        if suite_restart_weight(spec):
            raise ValueError(f"{spec_file}: scan-diagnostics clusters cannot restart the server")
    return value


def change_scan_debugging(base_url: str, enabled: bool) -> bool:
    runner = SQLTestRunner(base_url)
    response = requests.post(f"{base_url}/scm", data='(settings "ScanDebugging")'.encode("utf-8"),
                             headers=runner.auth_header, timeout=10)
    response.raise_for_status()
    value = response.text.strip().lower()
    if value not in ("true", "false"):
        raise ValueError(f"Cannot read ScanDebugging: {response.text[:200]}")
    previous = value == "true"
    if previous != enabled:
        response = requests.post(
            f"{base_url}/scm",
            data=f'(settings "ScanDebugging" {str(enabled).lower()})'.encode("utf-8"),
            headers=runner.auth_header, timeout=10,
        )
        response.raise_for_status()
        if response.text.strip().lower() != "true":
            raise ValueError(f"Cannot change ScanDebugging: {response.text[:200]}")
    return previous


@contextmanager
def scan_debugging_cluster(base_url: str):
    # Enter/leave only after every worker of the preceding phase has finished.
    # Children inherit ownership; they must never toggle the shared flag.
    previous = change_scan_debugging(base_url, True)
    owned = os.environ.get("MEMCP_TEST_SCAN_DEBUGGING_MANAGED")
    os.environ["MEMCP_TEST_SCAN_DEBUGGING_MANAGED"] = "1"
    try:
        yield
    finally:
        if owned is None:
            os.environ.pop("MEMCP_TEST_SCAN_DEBUGGING_MANAGED", None)
        else:
            os.environ["MEMCP_TEST_SCAN_DEBUGGING_MANAGED"] = owned
        change_scan_debugging(base_url, previous)


def suite_restart_weight(spec: Dict[str, Any]) -> int:
    """Count restart boundaries without splitting a suite or changing its order."""
    weight = 0
    for case in spec.get("test_cases", []):
        if not isinstance(case, dict):
            continue
        sql = case.get("sql")
        if (case.get("action") in ("restart", "observe_atomic_schema")
                or (isinstance(sql, str) and sql.strip().upper() == "SHUTDOWN")):
            weight += 1
    return weight


SQL_ORDINARY_GROUPS = ("ordinary-1", "ordinary-2")
SQL_RESTART_GROUPS = ("restart-1", "restart-2", "restart-3")


def select_sql_group(weights: Dict[str, int], group: str) -> List[str]:
    """Assign whole suites to CI jobs, retaining discovery order in each job."""
    if not group:
        return list(weights)
    if group == "ordinary":
        return [path for path, weight in weights.items() if not weight]
    if group in SQL_ORDINARY_GROUPS:
        # Interleave whole files across topics. Keep execution in discovery order.
        ordinary = sorted(path for path, weight in weights.items() if not weight)
        selected = set(ordinary[SQL_ORDINARY_GROUPS.index(group)::len(SQL_ORDINARY_GROUPS)])
        return [path for path in weights if path in selected]
    if group not in SQL_RESTART_GROUPS:
        raise ValueError(f"Unknown SQL test group {group!r}")
    # Distribute the longest restart sequences first. Stable ties ensure every
    # job independently derives exactly the same partition from its checkout.
    loads = dict.fromkeys(SQL_RESTART_GROUPS, 0)
    selected = set()
    for path in sorted(weights, key=lambda p: (-weights[p], p)):
        if weights[path] == 0:
            break
        owner = min(loads, key=loads.get)
        loads[owner] += weights[path]
        if owner == group:
            selected.add(path)
    return [path for path in weights if path in selected]


def suite_execution_mode(spec_file: str) -> str:
    return suite_execution_mode_for_spec(load_suite_spec(spec_file))


def suite_execution_mode_for_spec(spec: Dict[str, Any]) -> str:
    """Choose concurrent or exclusive scheduling on the shared server.

    Isolation is a scheduling barrier, not a storage-lifecycle boundary.  A
    restart suite must run alone, but it must come back on the same data
    directory so persistence and cross-feature interaction remain observable.
    """
    metadata = suite_metadata(spec)
    if (suite_restart_weight(spec)
            or metadata.get("isolated")
            or metadata.get("requires_mysql") or metadata.get("requires_tds")):
        return "exclusive"
    return "parallel"


def suite_schedule(spec_file: str) -> Tuple[str, bool]:
    """Classify a single file snapshot, without retaining it across selections."""
    spec = load_suite_spec(spec_file)
    return suite_execution_mode_for_spec(spec), _suite_scan_debugging(spec_file, spec)


def normalize_jobs(jobs: Optional[int]) -> int:
    if jobs is None:
        try:
            jobs = int(os.environ.get("MEMCP_TEST_JOBS", "4"))
        except ValueError:
            jobs = 4
    if jobs < 1:
        jobs = 1
    if jobs > 16:
        jobs = 16
    return jobs


def discover_performance_ci_suites(root: Path = Path("tests/performance")) -> List[str]:
    suites = []
    for path in sorted(root.rglob("*.yaml")):
        with path.open('r', encoding='utf-8') as handle:
            spec = yaml.safe_load(handle) or {}
        metadata = spec.get("metadata", {}) or {}
        # SQL correctness CI and performance CI have independent opt-ins.
        # Large fixtures may intentionally skip the former without silently
        # losing their regression measurements in the latter.
        if metadata.get("ci", True) is False and not metadata.get("perf_ci", False):
            continue
        cases = spec.get("test_cases", [])
        has_measurement = any(
            "threshold_ms" in inner
            for case in cases if isinstance(case, dict)
            for inner in (case.get("tests", []) if "repeat" in case else [case])
            if isinstance(inner, dict)
        )
        if has_measurement:
            suites.append(path.as_posix())
    if not suites:
        raise ValueError("no CI performance suites with threshold_ms found")
    return suites


def performance_measurement_count(spec_file: str) -> int:
    """Count the timed cases that participate in A/B measurement rounds."""
    with open(spec_file, 'r') as handle:
        spec = yaml.safe_load(handle) or {}
    count = 0
    for case in spec.get("test_cases", []):
        if not isinstance(case, dict):
            continue
        inner_cases = case.get("tests", []) if "repeat" in case else [case]
        multiplier = int(case.get("repeat", 1)) if "repeat" in case else 1
        count += multiplier * sum(
            1 for inner in inner_cases
            if isinstance(inner, dict) and "threshold_ms" in inner
        )
    return count


def run_spec_subprocess(spec_file: str, port: Optional[int], log_times: bool, connect_only: bool, fail_fast: bool) -> Tuple[bool, str]:
    cmd = [sys.executable, os.path.abspath(__file__), spec_file]
    if connect_only and port is not None:
        cmd.extend([str(port), "--connect-only"])
    if log_times:
        cmd.append("--log-times")
    if fail_fast:
        cmd.append("--fail-fast")
    proc = subprocess.run(cmd, capture_output=True, text=True)
    output = proc.stdout
    if proc.stderr:
        output = f"{output}{proc.stderr}"
    return proc.returncode == 0, output


def run_test_specs(spec_files: List[str], base_url: str, port: int, log_times: bool, jobs: Optional[int],
                   restart_handler=None, connect_only: bool = False, fail_fast: bool = False) -> bool:
    if os.environ.get("MEMCP_TEST_SCAN_DEBUGGING_MANAGED") != "1":
        debug_specs = [path for path in spec_files
                       if Path(path).is_file() and suite_scan_debugging(path)]
        if debug_specs:
            ordinary_specs = [path for path in spec_files if path not in debug_specs]
            ordinary_ok = not ordinary_specs or run_test_specs(
                ordinary_specs, base_url, port, log_times, jobs,
                restart_handler, connect_only, fail_fast,
            )
            if fail_fast and not ordinary_ok:
                return False
            print(f"🔎 ScanDebugging cluster: {len(debug_specs)} suites, "
                  "shared server and stable diagnostics")
            with scan_debugging_cluster(base_url):
                debug_ok = run_test_specs(
                    debug_specs, base_url, port, log_times, jobs,
                    restart_handler, connect_only, fail_fast,
                )
            return bool(ordinary_ok and debug_ok)

    if len(spec_files) == 1 and not PERF_TEST_ENABLED:
        runner = SQLTestRunner(base_url, log_times=log_times, fail_fast=fail_fast)
        if restart_handler is not None:
            runner.set_restart_handler(restart_handler)
        return runner.run_test_spec(spec_files[0])

    if PERF_TEST_ENABLED and len(spec_files) > 1:
        exclusive_specs = [
            spec_file for spec_file in spec_files
            if Path(spec_file).is_file() and suite_execution_mode(spec_file) == "exclusive"
        ]
        if exclusive_specs:
            shared_specs = [
                spec_file for spec_file in spec_files
                if spec_file not in exclusive_specs
            ]
            all_ok = True
            for spec_file in exclusive_specs:
                all_ok = run_test_specs(
                    [spec_file], base_url, port, log_times, jobs,
                    restart_handler=restart_handler,
                    connect_only=connect_only,
                    fail_fast=fail_fast,
                ) and all_ok
            if shared_specs:
                all_ok = run_test_specs(
                    shared_specs, base_url, port, log_times, jobs,
                    restart_handler=restart_handler,
                    connect_only=connect_only,
                    fail_fast=fail_fast,
                ) and all_ok
            return all_ok

    if PERF_TEST_ENABLED:
        max_jobs = normalize_jobs(jobs)
        print(
            f"🧪 Preparing {len(spec_files)} performance suites in parallel "
            f"(jobs={max_jobs})"
        )
        runners = {
            spec_file: SQLTestRunner(base_url, log_times=log_times)
            for spec_file in spec_files
        }
        if restart_handler is not None:
            for runner in runners.values():
                runner.set_restart_handler(restart_handler)
        with ThreadPoolExecutor(max_workers=max_jobs) as executor:
            futures = {
                executor.submit(runners[spec_file].prepare_test_spec, spec_file): spec_file
                for spec_file in spec_files
            }
            prepared = {future: future.result() for future in as_completed(futures)}
        failed_setup = [futures[future] for future, ok in prepared.items() if not ok]
        if failed_setup:
            print("❌ Performance setup failed; no measurements were started:")
            for spec_file in failed_setup:
                print(f"   ❌ {spec_file}")
            return False


        restart_suites = [
            spec_file for spec_file, runner in runners.items()
            if runner.suite_metadata.get("restart_after_setup")
        ]
        if restart_suites:
            print(
                "🔄 Persisting prepared fixtures and restarting MemCP once before "
                f"measurement ({len(restart_suites)} suite(s) requested it)"
            )
            if not next(iter(runners.values())).restart_server_after_setup(
                    next(iter(runners.values())).default_database):
                print("❌ Shared restart after performance setup failed")
                return False

        round_count = max(performance_measurement_count(spec_file) for spec_file in spec_files)
        round_failed = threading.Event()

        def settle_fixture_work():
            if not wait_for_performance_setup_quiescence(base_url):
                round_failed.set()

        setup_barrier = threading.Barrier(len(spec_files), action=settle_fixture_work)
        done_barrier = threading.Barrier(len(spec_files))
        setup_semaphore = threading.Semaphore(max_jobs)
        for runner in runners.values():
            runner._perf_round_setup_barrier = setup_barrier
            runner._perf_round_done_barrier = done_barrier
            runner._perf_round_failed = round_failed
            runner._perf_round_count = round_count
            runner._perf_setup_semaphore = setup_semaphore

        print(
            f"⏱️  All suite setups complete; running {round_count} fill/measure "
            "round(s) with parallel fixture work and serial timed queries"
        )
        with ThreadPoolExecutor(max_workers=len(spec_files)) as executor:
            futures = {
                executor.submit(
                    runners[spec_file].run_test_spec, spec_file, True
                ): spec_file
                for spec_file in spec_files
            }
            measured = {future: future.result() for future in as_completed(futures)}
        failed_files = [futures[future] for future, ok in measured.items() if not ok]
        if failed_files:
            print("❌ Performance suites failed:")
            for spec_file in failed_files:
                print(f"   ❌ {spec_file}")
            return False
        print("🎉 All performance suites passed!")
        return True

    if fail_fast:
        ordered_specs = prioritize_spec_files(spec_files)
        print(f"🧪 Running {len(ordered_specs)} suites (fail-fast)")
        for idx, spec_file in enumerate(ordered_specs):
            runner = SQLTestRunner(base_url, log_times=log_times, fail_fast=True)
            if restart_handler is not None:
                runner.set_restart_handler(restart_handler)
            ok = runner.run_test_spec(spec_file)

            if not ok:
                remaining_specs = len(ordered_specs) - idx - 1
                if remaining_specs > 0:
                    print(f"⏭️  Fail-fast skipped {remaining_specs} suite files after the first failure")
                print("")
                print("❌ Some test files failed:")
                print(f"   ❌ {spec_file}")
                return False

        print("")
        print("🎉 All test files passed!")
        return True

    max_jobs = normalize_jobs(jobs)
    print(f"🧪 Running {len(spec_files)} suites (parallel where safe, jobs={max_jobs})")

    suite_status: Dict[str, bool] = {}
    parallel_specs: List[str] = []
    exclusive_specs: List[str] = []
    for spec_file in spec_files:
        # Scheduling contract:
        # - isolated, MySQL, and restart/SHUTDOWN suites run exclusively.
        # - all suites retain the shared server and data directory.
        # - only non-isolated, non-restart suites may use the parallel
        #   connect-only worker pool.
        mode = suite_execution_mode(spec_file)
        if mode == "parallel":
            parallel_specs.append(spec_file)
        else:
            exclusive_specs.append(spec_file)

    def record_result(spec_file: str, ok: bool, output: str) -> None:
        suite_status[spec_file] = ok
        if output:
            print(output, end="" if output.endswith("\n") else "\n")

    with ThreadPoolExecutor(max_workers=max_jobs) as executor:
        futures = {
            executor.submit(run_spec_subprocess, spec_file, port, log_times, True, False): spec_file
            for spec_file in parallel_specs
        }
        for future in as_completed(futures):
            spec_file = futures[future]
            ok, output = future.result()
            record_result(spec_file, ok, output)

    for spec_file in exclusive_specs:
        runner = SQLTestRunner(base_url, log_times=log_times)
        if restart_handler is not None:
            runner.set_restart_handler(restart_handler)
        suite_status[spec_file] = runner.run_test_spec(spec_file)

    failed_files = [spec_file for spec_file in spec_files if not suite_status.get(spec_file, False)]
    if failed_files:
        print("")
        print("❌ Some test files failed:")
        for spec_file in failed_files:
            print(f"   ❌ {spec_file}")
        return False

    print("")
    print("🎉 All test files passed!")
    return True


def performance_fixture_cases(spec_file: str) -> Dict[str, Dict[str, Any]]:
    """Expand the same names as the suite runner, without changing its workload."""
    spec = yaml.safe_load(Path(spec_file).read_text())
    cases = {}
    for case in spec.get("test_cases", []):
        expanded = [case]
        if "repeat" in case:
            count = case["repeat"]
            if isinstance(count, bool) or not isinstance(count, int) or count < 1:
                raise ValueError("repeat must be a positive integer")
            expanded = [dict(inner, name=f"{inner.get('name', '?')} (iter {i+1}/{count})")
                        for i in range(count) for inner in case.get("tests", [])]
        for item in expanded:
            if "threshold_ms" not in item:
                continue
            key = performance_case_key(spec_file, item["name"])
            if key in cases:
                raise ValueError(f"duplicate performance case: {key}")
            cases[key] = item
    if not cases:
        raise ValueError(f"no performance cases in {spec_file}")
    return cases


def validate_performance_fixture(config: Dict[str, Any], spec_file: str, *, allow_baseline_failure: bool = False) -> Dict[str, Any]:
    """A successful subprocess must have measured every declared case exactly once."""
    if config.get("schema_version") != 1:
        raise ValueError("fixture result has an unsupported schema")
    spec = yaml.safe_load(Path(spec_file).read_text())
    cases = performance_fixture_cases(spec_file)
    measured = {key: value for key, value in config.items()
                if isinstance(value, dict) and ("time_per_repetition_ms" in value or "baseline_failure" in value)}
    if measured.keys() != cases.keys():
        raise ValueError("fixture result has missing or unexpected performance cases")
    for key, value in measured.items():
        case = cases[key]
        for field in ("rows", "repetitions"):
            if type(value.get(field)) is not int or value[field] < 1:
                raise ValueError(f"invalid fixture {field}: {key}")
        aggregation = resolve_timing_aggregation(case)
        if value.get("timing_aggregation", "median") != aggregation or value.get("timing_group") != case.get("timing_group"):
            raise ValueError(f"fixture timing policy differs: {key}")
        failure = value.get("baseline_failure")
        if failure is not None:
            if (not allow_baseline_failure or not isinstance(failure, dict)
                    or failure.get("kind") not in ("timeout", "query_error")
                    or failure.get("phase") not in ("warmup", "measurement")
                    or failure.get("timeout_seconds") != int(case.get("timeout", 10))
                    or not isinstance(failure.get("detail"), str)
                    or any(field in value for field in ("time_ms", "time_per_repetition_ms", "samples_ns"))):
                raise ValueError(f"invalid baseline failure: {key}")
            repeatable = bool(case.get("scm")) or (case.get("sql") or case.get("sparql") or "").lstrip().upper().startswith("SELECT")
            if value["repetitions"] != (resolve_timing_samples(case, True) if repeatable else 1):
                raise ValueError(f"baseline failure repetition policy differs: {key}")
            expected_hash = performance_case_fingerprint(case, spec.get("setup"), spec.get("metadata", {}).get("syntax"))
            if (value.get("workload_sha256") != expected_hash
                    or value.get("warmup") != resolve_warmup_runs(case, True)
                    or value.get("max_regression_pct") != performance_regression_pct(case, spec.get("metadata", {}))):
                raise ValueError(f"baseline failure workload differs: {key}")
            continue
        duration = value.get("time_ms", value["time_per_repetition_ms"] if aggregation == "median" else None)
        if (isinstance(duration, bool) or not isinstance(duration, (int, float))
                or not math.isfinite(duration) or duration <= 0):
            raise ValueError(f"invalid fixture duration: {key}")
        samples = value.get("samples_ns")
        if (not isinstance(samples, list) or len(samples) != value["repetitions"]
                or any(type(sample) is not int or sample <= 0 for sample in samples)
                or performance_measurement_ns(samples, aggregation) / 1_000_000 != duration):
            raise ValueError(f"fixture raw samples differ: {key}")
        if aggregation == "total" and value["time_per_repetition_ms"] != duration / len(samples):
            raise ValueError(f"fixture average differs from total: {key}")
        expected_hash = performance_case_fingerprint(case, spec.get("setup"), spec.get("metadata", {}).get("syntax"))
        if value.get("workload_sha256") != expected_hash:
            raise ValueError(f"fixture workload fingerprint differs: {key}")
        if type(value.get("warmup")) is not int or value["warmup"] != resolve_warmup_runs(case, True):
            raise ValueError(f"fixture warmup differs: {key}")
        repeatable = bool(case.get("scm")) or (case.get("sql") or case.get("sparql") or "").lstrip().upper().startswith("SELECT")
        fixed = "timing_samples" in case or "repetitions" in case
        expected_n = resolve_timing_samples(case, True) if repeatable else 1
        if (fixed or not repeatable) and value["repetitions"] != expected_n:
            raise ValueError(f"fixture repetitions differ: {key}")
        if repeatable and not fixed and (
                value["repetitions"] > expected_n or
                (value["repetitions"] < expected_n and not adaptive_measurement_complete(samples))):
            raise ValueError(f"fixture repetitions violate adaptive policy: {key}")
        if value.get("max_regression_pct") != performance_regression_pct(case, spec.get("metadata", {})):
            raise ValueError(f"fixture regression policy differs: {key}")
    return measured


def grouped_performance_measurements(measured: Dict[str, Any]) -> Dict[str, Any]:
    result: Dict[str, Any] = {}
    for key, value in measured.items():
        group = value.get("timing_group")
        if not group:
            result[key] = value
            continue
        group_key = key.split("::", 1)[0] + "::timing group: " + group
        if value.get("timing_aggregation") != "total" or value["warmup"] != 0:
            raise ValueError("timing groups require totals without discarded warmup")
        if group_key in measured:
            raise ValueError("timing group collides with an individual case name")
        if group_key not in result:
            result[group_key] = dict(value, time_ms=0, repetitions=0, group_members={})
        combined = result[group_key]
        if value["max_regression_pct"] != combined["max_regression_pct"]:
            raise ValueError("timing group regression limits differ")
        if "baseline_failure" in value:
            combined["baseline_failure"] = value["baseline_failure"]
        combined["time_ms"] += value.get("time_ms", 0)
        combined["repetitions"] += value["repetitions"]
        combined["group_members"][key] = value.get("time_ms")
        combined["time_per_repetition_ms"] = combined["time_ms"] / combined["repetitions"]
    return result


def summarize_performance_fixtures(trials: List[Dict[str, Any]], count: int) -> Dict[str, Any]:
    if type(count) is not int or count not in (1, 7):
        raise ValueError("fixture count must be the initial pair or all seven trials")
    roles = {role: [trial["results"] for trial in trials if trial["role"] == role]
             for role in ("A", "B")}
    if any(len(values) != count for values in roles.values()):
        raise ValueError("incomplete fixture trials")
    first = roles["A"][0]
    summary = {}
    for values in roles.values():
        for measured in values:
            if measured.keys() != first.keys():
                raise ValueError("fixture performance case set differs")
            for key, value in measured.items():
                for field in ("rows", "warmup", "workload_sha256", "max_regression_pct"):
                    if value[field] != first[key][field]:
                        raise ValueError(f"fixture {field} differs: {key}")
                for field in ("timing_aggregation", "timing_group"):
                    if value.get(field) != first[key].get(field):
                        raise ValueError(f"fixture {field} differs: {key}")
                if (value.get("timing_aggregation") == "total"
                        and "baseline_failure" not in value and "baseline_failure" not in first[key]
                        and value["repetitions"] != first[key]["repetitions"]):
                    raise ValueError(f"fixture total repetition count differs: {key}")
    roles = {role: [grouped_performance_measurements(value) for value in values]
             for role, values in roles.items()}
    first = roles["A"][0]
    waivers = load_perf_regression_waivers()
    for key, reference in first.items():
        if any("baseline_failure" in value[key] for value in roles["B"]):
            raise ValueError(f"candidate failure cannot be accepted: {key}")
        failures = [value[key]["baseline_failure"] for value in roles["A"] if "baseline_failure" in value[key]]
        a = [value[key]["time_ms"] for value in roles["A"] if "baseline_failure" not in value[key]]
        b = [value[key]["time_ms"] for value in roles["B"]]
        if not a:
            summary[key] = dict(roles["B"][0][key], time_ms=None,
                                time_per_repetition_ms=None, candidate_ms=statistics.median(b),
                                fixture_trials=count, a_samples_ms=[], b_samples_ms=b,
                                baseline_failures=failures, status="newly_supported",
                                threshold_ms=None, waiver_reason=None, passed=count == 7)
            summary[key].pop("samples_ns", None)
            summary[key].pop("total_ms", None)
            summary[key].pop("profile_samples", None)
            continue
        baseline, candidate = statistics.median(a), statistics.median(b)
        repetitions = sum(value[key]["repetitions"] for value in roles["B"])
        threshold = performance_ab_threshold_ms(baseline, reference["max_regression_pct"],
                                               reference["warmup"], reference["warmup"],
                                               repetitions, 0 if reference.get("timing_aggregation") == "total" else PERF_AB_JITTER_MS)
        waived = candidate > threshold and key in waivers
        summary[key] = dict(reference, baseline_failures=failures, status="compared", time_ms=baseline,
                            time_per_repetition_ms=baseline / reference["repetitions"] if reference.get("timing_aggregation") == "total" else baseline,
                            candidate_ms=candidate, fixture_trials=count, a_samples_ms=a,
                            candidate_total_repetitions=repetitions,
                            b_samples_ms=b, threshold_ms=threshold,
                            waiver_reason=waivers[key] if waived else None,
                            passed=candidate <= threshold or waived)
        # Individual repetition samples and totals belong to their trial JSON;
        # they must not be mislabeled as samples of the cross-fixture median.
        summary[key].pop("baseline_failure", None)
        summary[key].pop("samples_ns", None)
        summary[key].pop("total_ms", None)
        summary[key].pop("profile_samples", None)
    return summary


def performance_library_digest(tree: Path) -> str:
    """Include dynamically loaded runtime code as well as the executable hash."""
    digest = hashlib.sha256()
    directory = tree / "lib"
    for path in sorted(directory.rglob("*")):
        if path.is_file():
            name = str(path.relative_to(directory)).encode()
            payload = path.read_bytes()
            digest.update(len(name).to_bytes(8, "little"))
            digest.update(name)
            digest.update(len(payload).to_bytes(8, "little"))
            digest.update(payload)
    return digest.hexdigest()


def performance_shard_paths(paths: List[Path]) -> List[Path]:
    """Balance whole suites; keep every case and verification pair on one runner."""
    index = int(os.environ.get("PERF_SHARD_INDEX", "0"))
    count = int(os.environ.get("PERF_SHARD_COUNT", "1"))
    if count < 1 or not 0 <= index < count:
        raise ValueError("invalid performance shard index/count")
    weighted = []
    for path in paths:
        spec = yaml.safe_load(path.read_text()) if path.is_file() else {}
        weight = ((spec or {}).get("metadata") or {}).get("performance_shard_weight", 1)
        if type(weight) is not int or weight < 1:
            raise ValueError(f"invalid performance shard weight: {path}")
        weighted.append((weight, path))
    shards = [[] for _ in range(count)]
    loads = [0] * count
    for weight, path in sorted(weighted, key=lambda value: (-value[0], value[1])):
        target = min(range(count), key=lambda shard: (loads[shard], shard))
        shards[target].append(path)
        loads[target] += weight
    return sorted(shards[index])


def run_performance_process(command, **kwargs):
    """Own one disposable fixture's whole process group until it has stopped.

    Workflow cancellation must reach this owner directly. Signals during Popen
    are deferred until its process has been assigned, so even that spawn window
    cannot leak a child. Normal completion also retires stray descendants before
    another fixture or diagnostic may start. This owns no caller's server.
    """
    process = None
    pending_signal = None
    cleaning_up = False

    def interrupted(signum, _frame):
        nonlocal pending_signal
        pending_signal = signum
        if process is not None and not cleaning_up:
            raise SystemExit(128 + signum)

    signals = (signal.SIGINT, signal.SIGTERM)
    previous = {signum: signal.getsignal(signum) for signum in signals}
    try:
        for signum in signals:
            signal.signal(signum, interrupted)
        process = subprocess.Popen(command, start_new_session=True, **kwargs)
        if pending_signal is not None:
            raise SystemExit(128 + pending_signal)
        # Observe exit without reaping: the leader must retain its PID/group
        # identity until killpg retires the whole private group, even if this
        # owner is paused for an arbitrary time between observation and cleanup.
        os.waitid(os.P_PID, process.pid, os.WEXITED | os.WNOWAIT)
    finally:
        # Cleanup itself must finish even if cancellation escalates. These are
        # private temporary A/B stores, so abort never needs to publish a store.
        cleaning_up = True
        try:
            if process is not None:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                process.wait(timeout=5)
        finally:
            for signum, handler in previous.items():
                signal.signal(signum, handler)
    if pending_signal is not None:
        raise SystemExit(128 + pending_signal)
    return subprocess.CompletedProcess(command, process.returncode)


def validate_reusable_fixture(spec: Dict[str, Any]) -> None:
    metadata = spec.get("metadata", {})
    if metadata.get("reuse_fixture") is not True or metadata.get("restart_after_setup") is not True:
        raise ValueError("reuse_fixture requires restart_after_setup: true")
    for step in spec.get("setup", []):
        if not isinstance(step, dict):
            raise ValueError("reusable fixture setup must contain SQL/SCM mappings")
        if re.search(r"ENGINE\s*=\s*memory\b", step.get("sql", ""), re.IGNORECASE):
            raise ValueError("reusable fixtures must persist their tables, not ENGINE=memory")


def run_performance_ab(base: Path, candidate: Path, spec_files: List[str]) -> bool:
    """Measure old then new on independent stores, reusing prepared snapshots."""
    base, candidate = base.resolve(), candidate.resolve()
    output = Path(PERF_BASELINE_FILE).resolve()
    artifacts = output.with_suffix(".trials")
    artifacts.mkdir(parents=True, exist_ok=False)
    runner = Path(__file__).resolve()
    seed = Path(PERF_BASELINE_SEED).resolve()
    if not PERF_BASELINE_SEED:
        raise ValueError("--perf-ab requires PERF_BASELINE_SEED")
    all_suites = not spec_files
    if all_suites:
        spec_files = discover_performance_ci_suites(candidate / "tests/performance")
    suite_paths = [Path(path).resolve() for path in spec_files]
    if any(not path.is_relative_to(candidate) for path in suite_paths):
        raise ValueError("performance fixtures must come from the candidate worktree")
    workload_seed = json.loads(seed.read_text())
    if workload_seed.get("schema_version") != 1:
        raise ValueError("performance baseline seed has an unsupported schema")
    default_rows = workload_seed.get("default_rows", PERF_DEFAULT_ROWS)
    if type(default_rows) is not int or default_rows < 1:
        raise ValueError("performance baseline seed default_rows must be positive")
    seed_rows = workload_seed.get("rows", {})
    if not isinstance(seed_rows, dict) or any(
            not isinstance(key, str) or type(rows) is not int or rows < 1
            for key, rows in seed_rows.items()):
        raise ValueError("performance baseline seed rows must map names to positive integers")
    declared = {key for path in suite_paths for key in performance_fixture_cases(str(path))}
    # The workflow supplies every discovered suite. Explicit local needle runs
    # retain coverage checks for every trusted case belonging to those suites.
    prefixes = {performance_case_key(str(path), "") for path in suite_paths}
    expected_seed = {key for key in seed_rows if all_suites or any(key.startswith(prefix) for prefix in prefixes)}
    # Candidate discovery must not silently remove a case from both roles.
    # New cases remain allowed, but existing base cases must still be measured.
    base_directory = base / "tests/performance"
    if base_directory.is_dir():
        base_specs = (discover_performance_ci_suites(base_directory) if all_suites else
                      [str(base / path.relative_to(candidate)) for path in suite_paths
                       if (base / path.relative_to(candidate)).is_file()])
        base_keys = {key for path in base_specs for key in performance_fixture_cases(path)}
        if base_keys - declared:
            raise ValueError("base performance cases are missing from both roles")
    if expected_seed - declared:
        raise ValueError("trusted performance seed cases are missing from both roles")
    all_suite_paths = suite_paths
    suite_paths = performance_shard_paths(suite_paths)
    manifest = {"schema_version": 1, "completed": False, "runner_sha256": hashlib.sha256(runner.read_bytes()).hexdigest(),
                "seed_sha256": hashlib.sha256(seed.read_bytes()).hexdigest(),
                "binaries": {role: {"path": str(tree / "memcp"),
                    "sha256": hashlib.sha256((tree / "memcp").read_bytes()).hexdigest(),
                    "library_sha256": performance_library_digest(tree)}
                    for role, tree in (("A", base), ("B", candidate))},
                "suites": {str(path): {"sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
                    "verification_order": "AB" * 6}
                    for path in suite_paths}}
    (artifacts / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
    identical_execution = all(manifest["binaries"]["A"][field] == manifest["binaries"]["B"][field]
                              for field in ("sha256", "library_sha256"))
    manifest["identical_execution"] = identical_execution
    complete = {"schema_version": 1}
    pending = []
    manifest["fixture_events"] = []
    manifest["shard"] = {"index": int(os.environ.get("PERF_SHARD_INDEX", "0")),
                         "count": int(os.environ.get("PERF_SHARD_COUNT", "1")),
                         "all_suites": [str(path) for path in sorted(all_suite_paths)]}
    # All snapshots are private to this experiment, never CI-cached or committed.
    snapshots = ExitStack()
    prepared = {}

    def save_event(event):
        manifest["fixture_events"].append(event)
        (artifacts / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")

    def snapshot_for(suite_index, suite):
        spec = yaml.safe_load(suite.read_text())
        if not spec.get("metadata", {}).get("reuse_fixture"):
            return None
        validate_reusable_fixture(spec)
        # Only preparation inputs identify the snapshot. Different query suites
        # with exactly the same setup share its import without sharing mutations.
        metadata = dict(spec.get("metadata", {}))
        metadata.pop("description", None)
        metadata.pop("performance_shard_weight", None)
        identity = json.dumps({"setup": spec.get("setup", []), "metadata": metadata,
                               "seed": workload_seed}, sort_keys=True)
        key = hashlib.sha256(identity.encode()).hexdigest()
        if key in prepared:
            return prepared[key]
        data = Path(snapshots.enter_context(tempfile.TemporaryDirectory(prefix="memcp-perf-prepared-")))
        name = f"{suite_index:03d}-{suite.stem}-prepare-A"
        env = fixture_environment(base, "A", data, artifacts / (name + ".json"),
                                  artifacts / (name + ".memcp.log"))
        env["PERF_FIXTURE_STAGE"] = "prepare"
        started = time.monotonic()
        log_path = artifacts / (name + ".log")
        with log_path.open("w") as log:
            result = run_performance_process([sys.executable, "-u", str(runner), str(suite),
                                     "--log-times", "--fail-fast"],
                                    cwd=candidate, env=env, stdout=log, stderr=subprocess.STDOUT)
        print(log_path.read_text(), end="", flush=True)
        if result.returncode or not (data / ".memcp-perf-prepared.json").is_file():
            raise RuntimeError(f"fixture preparation failed: {name}; see {log_path}")
        prepared[key] = data
        save_event({"stage": "prepare", "suite": str(suite), "writer": "A", "key": key,
                    "elapsed_ms": (time.monotonic() - started) * 1000,
                    "bytes": sum(path.stat().st_size for path in data.rglob("*") if path.is_file())})
        return data

    def fixture_environment(tree, role, data, result_path, server_log):
        env = os.environ.copy()
        for variable in ("PERF_REGRESSION_WAIVERS_FILE", "PERF_CALIBRATE",
                         "MEMCP_TEST_SUPERVISOR_PID", "MEMCP_TEST_SUPERVISOR_GENERATION_FILE",
                         "PERF_FIXTURE_STAGE"):
            env.pop(variable, None)
        env.update(PERF_AB_MODE="record", PERF_FIXTURE_TRIAL="1", PERF_FIXTURE_ROLE=role,
                   PERF_BASELINE_FILE=str(result_path), PERF_BASELINE_SEED=str(seed),
                   MEMCP_TEST_WORKTREE=str(tree), MEMCP_BINARY=str(tree / "memcp"),
                   MEMCP_FAILURE_LOG_ARTIFACT=str(server_log),
                   MEMCP_SERVER_LOG_ARTIFACT=str(server_log), MEMCP_TEST_DATA_DIR=str(data),
                   PERF_FIXTURE_TIMINGS_FILE=str(server_log.with_suffix(".timings.json")))
        env.pop("MEMCP_CPU_PROFILE_FILE", None)
        if env.get("MEMCP_CPU_PROFILE") == "1":
            env["MEMCP_CPU_PROFILE_FILE"] = str(server_log.with_suffix(".pprof"))
        return env

    def measure(suite_index, suite, role, trials):
        tree = base if role == "A" else candidate
        name = f"{suite_index:03d}-{suite.stem}-{len(trials)+1:02d}-{role}"
        result_path = artifacts / (name + ".json")
        log_path = artifacts / (name + ".log")
        with tempfile.TemporaryDirectory(prefix="memcp-perf-fixture-") as data:
            snapshot = snapshot_for(suite_index, suite)
            clone_started = time.monotonic()
            if snapshot is not None:
                # Real copies, never hard links: either binary may mutate files.
                shutil.copytree(snapshot, data, dirs_exist_ok=True)
            env = fixture_environment(tree, role, data, result_path, artifacts / (name + ".memcp.log"))
            if snapshot is not None:
                env["PERF_FIXTURE_STAGE"] = "measure"
            save_event({"stage": "clone", "suite": str(suite), "role": role,
                        "reused": snapshot is not None,
                        "elapsed_ms": (time.monotonic() - clone_started) * 1000})
            command = [sys.executable, "-u", str(runner), str(suite), "--log-times", "--fail-fast"]
            print(f"PERF_FIXTURE {name}: {tree}", flush=True)
            measured_started = time.monotonic()
            with log_path.open("w") as log:
                result = run_performance_process(command, cwd=candidate, env=env, stdout=log, stderr=subprocess.STDOUT)
            save_event({"stage": "process", "suite": str(suite), "role": role,
                        "elapsed_ms": (time.monotonic() - measured_started) * 1000})
            print(log_path.read_text(), end="", flush=True)
            if result.returncode:
                raise RuntimeError(f"fixture failed: {name}; see {log_path}")
        measured = validate_performance_fixture(json.loads(result_path.read_text()), str(suite),
                                                allow_baseline_failure=role == "A")
        suite_spec = yaml.safe_load(suite.read_text())
        for key, case in performance_fixture_cases(str(suite)).items():
            rows = seed_rows.get(key, case.get("performance_rows", suite_spec.get("metadata", {}).get("performance_rows", default_rows)))
            if measured[key]["rows"] != rows:
                raise ValueError(f"fixture rows differ from trusted workload: {key}")
        if trials:
            for key, value in measured.items():
                for field in ("rows", "warmup", "workload_sha256", "max_regression_pct"):
                    if value[field] != trials[0]["results"][key][field]:
                        raise ValueError(f"fixture {field} differs: {key}")
        trials.append({"role": role, "results": measured, "log": str(log_path)})

    def enforce_recovered_query_budgets(suite, trials, summary):
        cases = performance_fixture_cases(str(suite))
        failed_keys = {key for trial in trials if trial["role"] == "A"
                       for key, value in trial["results"].items() if "baseline_failure" in value}
        for key in failed_keys:
            case = cases[key]
            group = case.get("timing_group")
            report_key = key.split("::", 1)[0] + "::timing group: " + group if group else key
            # Keep grouped cold/warm workloads intact for the absolute budget,
            # too: a slower phase may be paid for by another phase in the group.
            members = [member for member, member_case in cases.items()
                       if group and member_case.get("timing_group") == group] if group else [key]
            budget = sum(cases[member]["threshold_ms"] for member in members)
            if any(sum(trial["results"][member]["time_ms"] for member in members) > budget
                   for trial in trials if trial["role"] == "B"):
                summary[report_key]["passed"] = False
                summary[report_key]["recovery_budget_exceeded"] = True
            summary[report_key]["recovery_budget_ms"] = budget

    def classify_identical_execution(summary):
        if not identical_execution:
            return
        for value in summary.values():
            if value.get("baseline_failures"):
                # Same code cannot introduce support for a query. A/A query
                # errors expose nondeterminism and must never become a waiver.
                value.update(status="identical_execution_failure", passed=False)
                continue
            # threshold_ms is a reference performance target, not an extra
            # unscaled absolute gate in A/B record mode. Preserve the existing
            # request/setup deadlines and correctness checks, which already
            # fail the child; identical code cannot introduce a patch slowdown.
            value.update(status="identical_execution", passed=True)

    def report(summary, verification_pending=False):
        for key, value in summary.items():
            value["verification_pending"] = verification_pending
            status = "PASS" if value["passed"] else "VERIFICATION PENDING" if verification_pending else "FAIL"
            if value.get("baseline_failures"):
                print(f"PERF_AB BASELINE_UNAVAILABLE {key}: {json.dumps(value['baseline_failures'])}", flush=True)
            if value.get("status") == "identical_execution_failure":
                print(f"PERF_AB {status} IDENTICAL_EXECUTION_QUERY_FAILURE {key}: "
                      "same executable/libraries produced inconsistent query outcomes", flush=True)
                continue
            if value["time_ms"] is None:
                print(f"PERF_AB {status} NEWLY_SUPPORTED {key}: baseline unavailable -> "
                      f"{value['candidate_ms']:.3f}ms; no speedup claimed; "
                      f"{value['fixture_trials']} fresh fixtures", flush=True)
                continue
            change = (value["candidate_ms"] / value["time_ms"] - 1) * 100
            if value.get("status") == "identical_execution":
                print(f"PERF_AB {status} IDENTICAL_EXECUTION {key}: executable and runtime libraries match; "
                      f"A/A variation {change:+.1f}%; existing query/setup deadlines remain active", flush=True)
            print(f"PERF_AB {status} {key}: {value['time_ms']:.3f}ms -> {value['candidate_ms']:.3f}ms "
                  f"({change:+.1f}%, limit {value['threshold_ms']:.3f}ms, "
                  f"{value['fixture_trials']} fresh fixtures)", flush=True)
            if value["waiver_reason"] is not None:
                print(f"⚠️  Accepted perf regression: {key} — {value['waiver_reason']}", flush=True)
        complete.update(summary)
        output.write_text(json.dumps(complete, indent=2) + "\n")

    with snapshots:
        # Finish the entire initial pass before checking suspect timings again.
        # Query-only baseline failures also receive the complete fixed verification.
        # Setup, transport, assertion and candidate failures abort immediately.
        for suite_index, suite in enumerate(suite_paths):
            trials = []
            for role in "AB":
                measure(suite_index, suite, role, trials)
            summary = summarize_performance_fixtures(trials, 1)
            enforce_recovered_query_budgets(suite, trials, summary)
            classify_identical_execution(summary)
            suspect = any(not value["passed"] or value.get("baseline_failures") for value in summary.values())
            report(summary, verification_pending=suspect)
            if suspect:
                pending.append((suite_index, suite, trials))

        for suite_index, suite, trials in pending:
            print(f"PERF_VERIFY {suite}: six additional fresh trials per role; original pair retained", flush=True)
            for role in "AB" * 6:
                measure(suite_index, suite, role, trials)
            # Recheck every case in the suite, including initially successful ones.
            # There is no further retry, filtering, or early stop on a lucky sample.
            summary = summarize_performance_fixtures(trials, 7)
            enforce_recovered_query_budgets(suite, trials, summary)
            classify_identical_execution(summary)
            report(summary)
        # Publish completion only after every owned fixture has stopped.
        manifest["completed"] = True
        (artifacts / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
        return all(value["passed"] for key, value in complete.items() if key != "schema_version")


def print_usage() -> None:
    print("Usage: python3 run_sql_tests.py <test_spec.yaml> [<test_spec2.yaml> ...] [port] [--perf-ci] [--port N] [--connect-only] [--jobs N] [--fail-fast] | --perf-ab BASE_WORKTREE CANDIDATE_WORKTREE [suite.yaml ...]")


def parse_cli_args(argv: List[str]) -> Tuple[List[str], Optional[int], bool, bool, Optional[int], bool, bool]:
    spec_files: List[str] = []
    port: Optional[int] = None
    connect_only = False
    log_times = False
    jobs: Optional[int] = None
    fail_fast = False
    perf_ci = False

    i = 0
    while i < len(argv):
        arg = argv[i]
        if arg == "--connect-only":
            connect_only = True
        elif arg == "--perf-ci":
            perf_ci = True
        elif arg == "--fail-fast":
            fail_fast = True
        elif arg == "--log-times":
            log_times = True
        elif arg in ("--jobs", "--port"):
            i += 1
            if i >= len(argv):
                print_usage()
                sys.exit(1)
            try:
                value = int(argv[i])
            except ValueError:
                print_usage()
                sys.exit(1)
            if arg == "--jobs":
                jobs = value
            else:
                port = value
        elif arg.startswith("--jobs="):
            try:
                jobs = int(arg.split("=", 1)[1])
            except ValueError:
                print_usage()
                sys.exit(1)
        elif arg.startswith("--port="):
            try:
                port = int(arg.split("=", 1)[1])
            except ValueError:
                print_usage()
                sys.exit(1)
        elif arg.startswith("--"):
            print_usage()
            sys.exit(1)
        elif arg.isdigit() and port is None:
            port = int(arg)
        else:
            spec_files.append(arg)
        i += 1

    return spec_files, port, connect_only, log_times, jobs, fail_fast, perf_ci


def main():
    if len(sys.argv) < 2:
        print_usage()
        sys.exit(1)

    if sys.argv[1] == "--perf-ab":
        if len(sys.argv) < 4:
            raise ValueError("--perf-ab requires base and candidate worktrees")
        sys.exit(0 if run_performance_ab(Path(sys.argv[2]), Path(sys.argv[3]), sys.argv[4:]) else 1)

    spec_files, port, connect_only, log_times, jobs, fail_fast, perf_ci = parse_cli_args(sys.argv[1:])

    if perf_ci:
        if spec_files:
            raise ValueError("--perf-ci discovers its suites; do not pass YAML paths")
        spec_files = discover_performance_ci_suites()
        if PERF_AB_MODE == "compare":
            baseline_suites = {
                key.split("::", 1)[0]
                for key in _load_runner_config()
                if isinstance(key, str) and key.startswith("tests/") and "::" in key
            }
            missing_suites = sorted(path for path in baseline_suites if not Path(path).is_file())
            if missing_suites:
                raise ValueError(
                    "candidate deleted baseline performance suites: "
                    + ", ".join(missing_suites)
                )
            spec_files = sorted(set(spec_files) | baseline_suites)

    if not spec_files:
        print_usage()
        sys.exit(1)

    spec_files, enable_mysql, enable_tds = ordinary_suite_inputs(spec_files)
    if not spec_files:
        return

    # Cluster-only selections finish before calibration or server allocation.
    performance_calibration = load_performance_scale()
    publish_performance_scale(performance_calibration)

    if PERF_AB_MODE == "record" and not connect_only:
        initialize_performance_recording()
    elif PERF_AB_MODE == "compare":
        baseline = _load_runner_config()
        if baseline.get("schema_version") != 1:
            raise ValueError("performance A/B baseline is missing or has an unsupported schema")

    if port is None:
        if connect_only:
            port = 4321  # fallback for --connect-only without explicit port
        else:
            port = find_free_port()

    base_url = f"http://localhost:{port}"
    global is_connect_only_mode
    is_connect_only_mode = connect_only

    lifecycle = {}
    startup_started = time.monotonic()
    memcp_process = None
    data_dir = None
    owned_data_dir = None
    if not connect_only:
        data_dir, owned_data_dir = prepare_memcp_data_dir(port)
        # Restart helpers and filesystem-observation test steps resolve the
        # active store through the same environment contract as child workers.
        os.environ["MEMCP_TEST_DATA_DIR"] = data_dir
    try:
        if connect_only:
            if not wait_for_sql_ready(base_url, timeout=10):
                print(f"❌ Cannot connect to MemCP on port {port}")
                sys.exit(1)
        else:
            try:
                requests.get(base_url, timeout=2)
            except Exception:
                memcp_process = start_memcp_process(
                    port, enable_mysql=enable_mysql, data_dir=data_dir, enable_tds=enable_tds,
                )
                if not memcp_process:
                    print("❌ Failed to start MemCP")
                    sys.exit(1)

        lifecycle["startup_ms"] = (time.monotonic() - startup_started) * 1000
        runner = SQLTestRunner(
            base_url,
            log_times=log_times,
            fail_fast=fail_fast,
            performance_calibration=performance_calibration,
        )
        if not connect_only:
            def restart_handler() -> bool:
                nonlocal memcp_process
                if memcp_process:
                    stop_memcp_process(memcp_process)
                    memcp_process = None
                memcp_process = start_memcp_process(
                    port, enable_mysql=enable_mysql, data_dir=data_dir, enable_tds=enable_tds,
                )
                return memcp_process is not None
            runner.set_restart_handler(restart_handler)
        execution_started = time.monotonic()
        stage = os.environ.get("PERF_FIXTURE_STAGE", "")
        if stage:
            if (stage not in ("prepare", "measure") or connect_only or len(spec_files) != 1
                    or PERF_AB_MODE != "record" or not os.environ.get("PERF_FIXTURE_TRIAL")):
                raise ValueError("fixture stages require a managed single-suite A/B child")
            validate_reusable_fixture(yaml.safe_load(Path(spec_files[0]).read_text()))
            marker = Path(data_dir) / ".memcp-perf-prepared.json"
            if stage == "prepare":
                success = runner.prepare_test_spec(spec_files[0])
                if success:
                    # Persist before publishing the snapshot. A kill/timeout may
                    # not publish a partially written sloppy store as reusable.
                    runner.execute_sql(runner.default_database, "SHUTDOWN",
                                       retry_on_connection_failure=False)
                    success = memcp_process.wait(timeout=30) == 0
                if success:
                    marker.write_text(json.dumps({"schema_version": 1, "writer": "A"}) + "\n")
            else:
                if json.loads(marker.read_text()) != {"schema_version": 1, "writer": "A"}:
                    raise ValueError("invalid prepared fixture marker")
                success = runner.run_test_spec(spec_files[0], setup_done=True)
        else:
            success = run_test_specs(spec_files, base_url, port, log_times, jobs, restart_handler if not connect_only else None, connect_only, fail_fast)
    finally:
        if "execution_started" in locals():
            lifecycle["execution_ms"] = (time.monotonic() - execution_started) * 1000
        shutdown_started = time.monotonic()
        if not connect_only and memcp_process:
            stop_memcp_process(memcp_process)
        if not connect_only:
            cleanup_memcp_artifacts(owned_data_dir)
        lifecycle["shutdown_cleanup_ms"] = (time.monotonic() - shutdown_started) * 1000
        timings_file = os.environ.get("PERF_FIXTURE_TIMINGS_FILE")
        if timings_file:
            Path(timings_file).write_text(json.dumps(lifecycle, indent=2) + "\n")

    sys.exit(0 if success else 1)

if __name__ == "__main__":
    main()
