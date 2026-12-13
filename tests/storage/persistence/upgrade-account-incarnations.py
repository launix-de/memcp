#!/usr/bin/env python3
# Copyright (C) 2026 Carl-Philip Hänsch
# SPDX-License-Identifier: GPL-3.0-or-later
"""Assert account adoption at the existing OLD/startup/restart upgrade boundary.

OLD alone creates the immutable predecessor oracle. No mode edits schema, copies
data, changes root credentials, retries failed calls or rewrites OLD references.
"""
import base64
import binascii
import json
import pathlib
import subprocess
import sys
import urllib.request
import uuid


USERS = ("root", "up_account_history_a", "up_account_history_b")
PASSWORDS = ("admin", "history-a-pw", "history-b-pw")
WRONG_PASSWORD = "account-incarnation-invalid-password"
MISSING_USER = "up_account_history_missing"

# The same declared-signature adapter as upgrade-run.sh's OLD fixture owner.
# Numeric bounds come from native HELP, never release labels or caught calls.
TABLE_PRELUDE = '''
(define account_table_arity (match (help "table")
  (regex "(?m)^Allowed nø of parameters: ([0-9]+)-([0-9]+)$" _ minimum maximum)
  (begin
    (define arity (simplify maximum))
    (if (and (has? (list 2 4 5) arity) (<= (simplify minimum) arity)) arity
      (error "unsupported declared predecessor table signature")))
  _ (error "missing predecessor table declaration signature")))
(define account_table (lambda (database name) (begin
  (define args (match account_table_arity
    5 (list database false name false nil)
    4 (list database false name false)
    2 (list database name)
    _ (error "unsupported predecessor table interface")))
  (define handle (apply table args))
  (if handle handle (error "missing owned upgrade account relation")))))
'''


# system.user.admin has a declared SQL BOOLEAN contract in every supported
# writer. Capture its logical predicate, including UNKNOWN, before creating
# the immutable OLD reference. Use the same SQL predicate in focused probes.
ACCOUNT_REFERENCE_PRELUDE = '''
(define account_reference_admin (lambda (admin) (sql_not (sql_not admin))))
'''


def scm_string(value):
    # SCM does not decode JSON \\u escapes; keep actual Unicode characters.
    return json.dumps(value, ensure_ascii=False)


def exact(actual, expected, label):
    # Whole JSON values, including scalar kinds and every row field.
    encode = lambda value: json.dumps(value, sort_keys=True, ensure_ascii=False,
                                      allow_nan=False, separators=(",", ":"))
    if encode(actual) != encode(expected):
        # Account hashes are never needed in diagnostic output.
        raise AssertionError(label)


def is_uuid4(value):
    if not isinstance(value, str):
        return False
    try:
        parsed = uuid.UUID(value)
    except ValueError:
        return False
    return parsed.version == 4 and str(parsed) == value


def valid_credential_cell(value):
    # Native SCM strings contain arbitrary bytes. Its JSON encoder preserves
    # invalid UTF-8 exactly as a canonical standard-base64 {"bytes": ...} cell.
    # Validate that envelope, but never decode/normalize the compared row cell.
    if isinstance(value, str):
        return bool(value)
    if not isinstance(value, dict) or set(value) != {"bytes"} or not isinstance(value["bytes"], str):
        return False
    try:
        decoded = base64.b64decode(value["bytes"], validate=True)
    except (binascii.Error, ValueError):
        return False
    return bool(decoded) and base64.b64encode(decoded).decode("ascii") == value["bytes"]


def redacted_account_difference(actual, expected):
    """Diagnostics only: never emit credentials, raw cells or principal values."""
    def kind(value):
        if value is None:
            return "null"
        if type(value) is bool:
            return "bool"
        if type(value) is int:
            return "int"
        if type(value) is float:
            return "float"
        if type(value) is str:
            return "string"
        if type(value) is dict:
            return "bytes-envelope" if set(value) == {"bytes"} else "object"
        return "array" if type(value) is list else "other"

    def same(left, right):
        encode = lambda value: json.dumps(value, sort_keys=True, ensure_ascii=False,
                                          allow_nan=False, separators=(",", ":"))
        return encode(left) == encode(right)

    def admin(value):
        result = {"kind": kind(value)}
        if type(value) is bool or (type(value) in (int, float) and value in (0, 1)):
            result["value"] = value
        return result

    before = {row[0]: row for row in expected["rows"]}
    after = {row[0]: row for row in actual["rows"]}
    rows = []
    # Both snapshots already passed validate_snapshot: only these owned names.
    for name in USERS:
        left, right = before[name], after[name]
        rows.append({
            "username": name,
            "password_changed": not same(left[1], right[1]),
            "password_kind_before": kind(left[1]),
            "password_kind_after": kind(right[1]),
            "admin_changed": not same(left[2], right[2]),
            "admin_before": admin(left[2]),
            "admin_after": admin(right[2]),
            "principal_changed": not same(left[3], right[3]),
            "principal_kind_before": kind(left[3]),
            "principal_kind_after": kind(right[3]),
            "principal_uuid4_before": is_uuid4(left[3]),
            "principal_uuid4_after": is_uuid4(right[3]),
        })
    return {"declared_changed": not same(actual["declared"], expected["declared"]),
            "declared_kind_before": kind(expected["declared"]),
            "declared_kind_after": kind(actual["declared"]), "rows": rows}


class AccountUpgrade:
    def __init__(self, mysql_port, api_port, oracle_dir):
        self.client = ["mysql", "-h", "127.0.0.1", "-P", str(int(mysql_port)),
                       "-u", "root", "-padmin", "-N", "-B", "--raw"]
        self.api = f"http://127.0.0.1:{int(api_port)}/scm"
        self.directory = pathlib.Path(oracle_dir)
        if not self.directory.is_dir():
            raise AssertionError("existing upgrade oracle directory is missing")

    def query(self, source):
        # Fixed public fixture statements only. No shell, credential workaround
        # or recovered failed query can prepare the candidate's account data.
        subprocess.run(self.client + ["-e", source], check=True, timeout=30,
                       stdout=subprocess.PIPE, stderr=None)

    def scm(self, expression):
        source = "(begin\n" + TABLE_PRELUDE + "\n" + expression + "\n)"
        request = urllib.request.Request(
            self.api, data=source.encode("utf-8"), headers={
                "Authorization": "Basic " + base64.b64encode(b"root:admin").decode("ascii")})
        with urllib.request.urlopen(request, timeout=30) as response:
            if response.status != 200:
                raise AssertionError("account upgrade SCM request failed")
            return json.loads(response.read().decode("utf-8"))

    def write(self, name, value):
        # OLD, adopted and specified-DML results have separate immutable files.
        with (self.directory / name).open("x", encoding="utf-8") as output:
            json.dump(value, output, ensure_ascii=False, sort_keys=True,
                      indent=2, allow_nan=False)
            output.write("\n")

    def read(self, name, format_name):
        value = json.loads((self.directory / name).read_text(encoding="utf-8"))
        if not isinstance(value, dict) or set(value) != {"format", "snapshot"}:
            raise AssertionError("invalid account upgrade oracle envelope")
        exact(value["format"], format_name, "wrong account upgrade oracle format")
        self.validate_snapshot(value["snapshot"], USERS)
        return value["snapshot"]

    @staticmethod
    def validate_snapshot(snapshot, names):
        if not isinstance(snapshot, dict) or set(snapshot) != {"declared", "rows"}:
            raise AssertionError("invalid account snapshot shape")
        if type(snapshot["declared"]) is not bool or not isinstance(snapshot["rows"], list):
            raise AssertionError("invalid account declaration/row directory")
        rows = snapshot["rows"]
        if any(not isinstance(row, list) or len(row) != 4 for row in rows):
            raise AssertionError("invalid complete account row")
        exact([row[0] for row in rows], sorted(names), "missing or duplicate owned account row")
        if any(not valid_credential_cell(row[1]) for row in rows):
            raise AssertionError("missing stored account credential")
        # snapshot() projects this declared BOOLEAN field through SQL NOT.
        # Numeric physical carriers must never escape that logical reference.
        if any(row[2] is not None and type(row[2]) is not bool for row in rows):
            raise AssertionError("invalid logical account administrator flag")
        if snapshot["declared"]:
            ids = [row[3] for row in rows]
            if not all(is_uuid4(value) for value in ids) or len(set(ids)) != len(ids):
                raise AssertionError("account incarnations are not distinct UUIDv4 values")
        elif any(row[3] is not None for row in rows):
            raise AssertionError("absent principal declaration has an invented value")

    def snapshot(self, names=USERS):
        choices = " ".join("(equal? username " + scm_string(name) + ")" for name in USERS)
        expression = ACCOUNT_REFERENCE_PRELUDE + '''
(define columns (map (show "system" "user") (lambda (column) (get_assoc column "Field"))))
(if (and (equal? (count (filter columns (lambda (name) (equal? name "username")))) 1)
         (equal? (count (filter columns (lambda (name) (equal? name "password")))) 1)
         (equal? (count (filter columns (lambda (name) (equal? name "admin")))) 1)
         (<= (count (filter columns (lambda (name) (equal? name "sql_principal_id")))) 1))
  true (error "unsupported predecessor account declaration"))
(define declared (has? columns "sql_principal_id"))
(define values (if declared (list "username" "password" "admin" "sql_principal_id")
  (list "username" "password" "admin")))
(define mapper (if declared
  (lambda (rows username hash admin id) (cons (list username hash (account_reference_admin admin) id) rows))
  (lambda (rows username hash admin) (cons (list username hash (account_reference_admin admin) nil) rows))))
(list declared
  (scan nil (account_table "system" "user") (list) (list)
    (list "username") (lambda (username) (or CHOICES)) values mapper (list)
    (lambda (left right) (merge (list left right)))))
'''.replace("CHOICES", choices)
        value = self.scm(expression)
        if not isinstance(value, list) or len(value) != 2 or not isinstance(value[1], list):
            raise AssertionError("invalid native account snapshot response")
        # SQL/scan iteration order is not an account identity contract.
        rows = value[1]
        if any(not isinstance(row, list) or len(row) != 4 or not isinstance(row[0], str)
               for row in rows):
            raise AssertionError("invalid native complete account rows")
        result = {"declared": value[0], "rows": sorted(rows, key=lambda row: row[0])}
        self.validate_snapshot(result, names)
        return result

    @staticmethod
    def identities(snapshot):
        return {row[0]: row[3] for row in snapshot["rows"]}

    def authenticate(self, snapshot, passwords=PASSWORDS):
        ids = self.identities(snapshot)
        checks = ["(list (sql_account_incarnation " + scm_string(name) + ") "
                  "(sql_authenticate_incarnation " + scm_string(name) + " " + scm_string(password) + ") "
                  "(sql_authenticate_incarnation " + scm_string(name) + " " + scm_string(WRONG_PASSWORD) + "))"
                  for name, password in zip(USERS, passwords)]
        checks += ["(sql_account_incarnation " + scm_string(MISSING_USER) + ")",
                   "(sql_authenticate_incarnation " + scm_string(MISSING_USER) + ' "pw")']
        actual = self.scm("(list " + " ".join(checks) + ")")
        expected = [[ids[name], ids[name], None] for name in USERS] + [None, None]
        exact(actual, expected, "account authentication snapshot lost exact identity/credential checks")

    def old_fill(self):
        self.snapshot(("root",))  # Fail on a collision rather than dropping any account.
        for name, password in zip(USERS[1:], PASSWORDS[1:]):
            self.query(f"CREATE USER {name} IDENTIFIED BY '{password}'")
        self.write("account-old.json", {"format": "account-old-v1", "snapshot": self.snapshot()})

    def old_check(self):
        expected = self.read("account-old.json", "account-old-v1")
        actual = self.snapshot()
        try:
            exact(actual, expected, "OLD restart changed its own complete account reference")
        except AssertionError:
            print("ACCOUNT_OLD_RESTART_DIFFERENCE " + json.dumps(
                redacted_account_difference(actual, expected), sort_keys=True,
                ensure_ascii=False, allow_nan=False), file=sys.stderr)
            raise

    def adopted_check(self):
        old = self.read("account-old.json", "account-old-v1")
        current = self.snapshot()
        exact(current["declared"], True, "candidate startup did not declare account incarnations")
        exact([row[:3] for row in current["rows"]], [row[:3] for row in old["rows"]],
              "candidate adoption changed OLD account names, hashes or administrator flags")
        if old["declared"]:
            exact(current, old, "candidate startup replaced an existing predecessor incarnation")
        self.authenticate(current)
        self.write("account-adopted.json", {"format": "account-adopted-v1", "snapshot": current})

    def lifecycle(self):
        adopted = self.read("account-adopted.json", "account-adopted-v1")
        exact(self.snapshot(), adopted, "first candidate restart regenerated an adopted identity")
        exact(self.scm("(sql_initialize_account_incarnations)"), True,
              "incarnation initialization did not complete")
        exact(self.snapshot(), adopted, "repeated initialization replaced an account identity")
        self.authenticate(adopted)
        rotated = "history-a-rotated-pw"
        self.query(f"ALTER USER {USERS[1]} IDENTIFIED BY '{rotated}'")
        changed = self.snapshot()
        exact(self.identities(changed), self.identities(adopted), "password rotation replaced identity")
        self.authenticate(changed, (PASSWORDS[0], rotated, PASSWORDS[2]))
        exact(self.scm('(sql_authenticate_incarnation ' + scm_string(USERS[1]) + " "
                       + scm_string(PASSWORDS[1]) + ")"), None, "rotation retained the superseded password")
        self.query(f"DROP USER {USERS[1]}")
        self.query(f"CREATE USER {USERS[1]} IDENTIFIED BY '{PASSWORDS[1]}'")
        recreated = self.snapshot()
        if self.identities(recreated)[USERS[1]] == self.identities(adopted)[USERS[1]]:
            raise AssertionError("replacement account inherited the dropped incarnation")
        before = {row[0]: row for row in adopted["rows"]}
        after = {row[0]: row for row in recreated["rows"]}
        for name in (USERS[0], USERS[2]):
            exact(after[name], before[name], "account lifecycle changed an unrelated account")
        exact(after[USERS[1]][2], before[USERS[1]][2], "replacement changed administrator authority")
        self.authenticate(recreated)
        exact(self.scm('(sql_authenticate_incarnation ' + scm_string(USERS[1]) + " "
                       + scm_string(rotated) + ")"), None, "replacement retained the rotated credential")
        exact(self.scm("(sql_initialize_account_incarnations)"), True,
              "replacement incarnation initialization did not complete")
        exact(self.snapshot(), recreated, "replacement initialization was not idempotent")
        self.write("account-final.json", {"format": "account-final-v1", "snapshot": recreated})

    def reopened_check(self):
        expected = self.read("account-final.json", "account-final-v1")
        exact(self.snapshot(), expected, "candidate restart changed persisted account identity or credentials")
        self.authenticate(expected)


def main():
    if len(sys.argv) != 5:
        raise ValueError("expected mode mysql-port api-port oracle-directory")
    mode, mysql_port, api_port, directory = sys.argv[1:]
    fixture = AccountUpgrade(mysql_port, api_port, directory)
    actions = {"old-fill": fixture.old_fill, "old-check": fixture.old_check,
               "adopt-check": fixture.adopted_check, "lifecycle": fixture.lifecycle,
               "reopen-check": fixture.reopened_check}
    if mode not in actions:
        raise ValueError("unknown account upgrade mode: " + mode)
    actions[mode]()
    print("ACCOUNT_UPGRADE PASS " + mode)


if __name__ == "__main__":
    main()
