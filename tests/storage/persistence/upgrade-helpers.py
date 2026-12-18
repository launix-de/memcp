#!/usr/bin/env python3
# Copyright (C) 2026 Carl-Philip Hänsch
# SPDX-License-Identifier: GPL-3.0-or-later
"""Compare public SQL behaviour across an old-writer/new-reader upgrade.

Every case is executed repeatedly. This both compares cold and warm results and
gives adaptive caches enough observed work to be admitted naturally. The test
never inspects or names planner-owned tables, columns or operators.
"""
import json
import base64
import urllib.request
import os
import pathlib
import subprocess
import sys

mode, port, *args = sys.argv[1:]
check_alias_variants = '--alias-variants' in args
args = [arg for arg in args if arg != '--alias-variants']
client = ['mysql', '-h', '127.0.0.1', '-P', port, '-u', 'root', '-padmin',
          '-N', '-B', '--raw', 'memcp-tests']


def query(sql):
    try:
        return subprocess.run(client + ['-e', sql], capture_output=True,
                              check=True, timeout=30).stdout.decode().strip()
    except subprocess.CalledProcessError as error:
        raise RuntimeError(f'{sql}\n{error.stderr.decode()}') from error


def cases(changed=False):
    unchanged = not changed
    return [
        ('legacy foreign callback rows', 6,
         'SELECT id,parent_id,omitted_value FROM up_fk_abi_child ORDER BY id',
         '1\t7\tNULL'),
        ('catalog definitions and defaults', 3,
         'SELECT p.id, p.code, c.id, c.label FROM up_catalog_parent p '
         'JOIN up_catalog_child c ON c.parent_id=p.id ORDER BY c.id',
         '1\tcatalog\t2\tinherited'),
        ('group aggregate', 12,
         'SELECT bucket, COUNT(*), SUM(value) FROM up_helper GROUP BY bucket ORDER BY bucket',
         '1\t2\t30\n2\t2\t70' if unchanged else '1\t2\t35\n2\t2\t70'),
        ('large group aggregate', 12,
         'SELECT tenant_id, COUNT(*), SUM(amount) FROM up_group_events GROUP BY tenant_id ORDER BY tenant_id',
         '1\t3000\t26992\n2\t3000\t27000' if unchanged else
         '1\t3000\t27092\n2\t3000\t27000'),
        ('grouped window totals', 12,
         'SELECT grouped.* FROM (SELECT tenant_id, COUNT(*) AS n, '
         'SUM(COUNT(*)) OVER () AS total_n, SUM(amount) AS amount, '
         'SUM(SUM(amount)) OVER () AS total '
         'FROM (SELECT tenant_id, amount FROM up_group_events) rows_in GROUP BY tenant_id) grouped '
         'WHERE TRUE ORDER BY grouped.tenant_id LIMIT 72 OFFSET 0',
         '1\t3000\t6000\t26992\t53992\n2\t3000\t6000\t27000\t53992' if unchanged else
         '1\t3000\t6000\t27092\t54092\n2\t3000\t6000\t27000\t54092'),
        ('computed group order', 12,
         'SELECT bucket, SUM(value) FROM up_helper GROUP BY bucket ORDER BY SUM(value) + 1 DESC',
         '2\t70\n1\t30' if unchanged else '2\t70\n1\t35'),
        ('expression group keys', 12,
         'SELECT bucket+10, SUM(value) FROM up_helper GROUP BY bucket+10 ORDER BY bucket+10',
         '11\t30\n12\t70' if unchanged else '11\t35\n12\t70'),
        ('correlated range and order', 12,
         'SELECT w.id, (SELECT e.id FROM up_group_events e '
         'WHERE e.tenant_id=w.tenant_id AND e.happened_at<=w.range_to '
         'ORDER BY e.happened_at DESC LIMIT 1) '
         'FROM up_group_windows w ORDER BY w.id',
         '1\t1000\n2\t1500\n3\t3001\n4\t3001' if unchanged else
         '1\t998\n2\t1500\n3\t3001\n4\t3001'),
        ('correlated range sum', 12,
         'SELECT w.id, (SELECT SUM(e.amount) FROM up_group_events e '
         'WHERE e.tenant_id=w.tenant_id AND e.happened_at<=w.range_to) '
         'FROM up_group_windows w ORDER BY w.id',
         '1\t4493\n2\t6738\n3\t13489\n4\t13489' if unchanged else
         '1\t4479\n2\t6738\n3\t13589\n4\t13589'),
        ('ordered scalar aggregate', 6,
         'SELECT p.id, (SELECT h.value FROM up_helper h WHERE h.bucket=p.id '
         'ORDER BY h.id DESC LIMIT 1) FROM up_helper_parent p ORDER BY p.id',
         '1\t20\n2\t40'),
        ('opposing ordered windows', 6,
         'SELECT id, '
         'ROW_NUMBER() OVER (PARTITION BY bucket ORDER BY id ASC), '
         'ROW_NUMBER() OVER (PARTITION BY bucket ORDER BY id DESC), '
         'LAG(value) OVER (PARTITION BY bucket ORDER BY id ASC), '
         'LAG(value) OVER (PARTITION BY bucket ORDER BY id DESC) '
         'FROM up_helper ORDER BY id',
         ('1\t1\t2\tNULL\t20\n2\t2\t1\t10\tNULL\n'
          '3\t1\t2\tNULL\t40\n4\t2\t1\t30\tNULL') if unchanged else
         ('1\t1\t2\tNULL\t20\n2\t2\t1\t15\tNULL\n'
          '3\t1\t2\tNULL\t40\n4\t2\t1\t30\tNULL')),
        ('partition aggregate', 6,
         'SELECT id, SUM(value) OVER (PARTITION BY bucket) FROM up_helper ORDER BY id',
         '1\t30\n2\t30\n3\t70\n4\t70' if unchanged else
         '1\t35\n2\t35\n3\t70\n4\t70'),
        ('correlated lookup order', 6,
         'SELECT d.id FROM up_helper_driver d ORDER BY '
         '(SELECT f.stamp FROM up_helper_file f WHERE f.id=d.file_id LIMIT 1) DESC, '
         'd.id DESC LIMIT 3',
         '4000\n3999\n3998' if unchanged else '1\n4000\n3999'),
        ('constant calendar and NULL values', 6,
         'SELECT COUNT(*), COUNT(moment), COUNT(optional_moment), COUNT(day), COUNT(stamp), '
         "DATE_FORMAT(MIN(moment), '%Y-%m-%d %H:%i:%s'), "
         "DATE_FORMAT(MAX(moment), '%Y-%m-%d %H:%i:%s') FROM up_calendar_const",
         '5\t5\t3\t4\t4\t2024-02-29 12:34:56\t2024-02-29 12:34:56'),
        ('variable calendar rows', 6,
         "SELECT id, DATE_FORMAT(moment, '%Y-%m-%d %H:%i:%s'), "
         "DATE_FORMAT(day, '%Y-%m-%d'), DATE_FORMAT(stamp, '%Y-%m-%d %H:%i:%s') "
         'FROM up_calendar_variable ORDER BY id',
         '1\t2000-01-01 00:00:00\t2000-01-01\t2000-01-01 00:00:00\n'
         '2\t2024-02-29 12:34:56\t2024-02-29\t2024-02-29 12:34:56\n'
         '3\t2030-12-31 23:59:59\t2030-12-31\t2030-12-31 23:59:59\n'
         '4\t2000-01-01 00:00:00\t2000-01-01\t2000-01-01 00:00:00\n'
         '5\t2024-02-29 00:00:01\t2024-02-29\t2024-02-29 00:00:01\n'
         '6\tNULL\tNULL\tNULL'),
        ('calendar grouping and duplicate values', 6,
         "SELECT DATE_FORMAT(moment, '%Y-%m-%d %H:%i:%s'), COUNT(*) "
         'FROM up_calendar_variable WHERE moment IS NOT NULL GROUP BY moment ORDER BY moment',
         '2000-01-01 00:00:00\t2\n2024-02-29 00:00:01\t1\n'
         '2024-02-29 12:34:56\t1\n2030-12-31 23:59:59\t1'),
        ('calendar comparison and NULL selection', 6,
         "SELECT id FROM up_calendar_variable WHERE moment >= '2024-02-29 00:00:01' "
         "AND moment < '2025-01-01 00:00:00' OR moment IS NULL ORDER BY id",
         '2\n5\n6'),
        ('calendar indexed gather retains seconds and NULLs', 6,
         "SELECT id, DATE_FORMAT(moment, '%Y-%m-%d %H:%i:%s'), "
         "DATE_FORMAT(stamp, '%Y-%m-%d %H:%i:%s') "
         'FROM up_calendar_variable WHERE id IN (2,5,6) ORDER BY id',
         '2\t2024-02-29 12:34:56\t2024-02-29 12:34:56\n'
         '5\t2024-02-29 00:00:01\t2024-02-29 00:00:01\n'
         '6\tNULL\tNULL'),
        ('calendar ordered page retains duplicate seconds', 6,
         "SELECT id, DATE_FORMAT(moment, '%Y-%m-%d %H:%i:%s') "
         'FROM up_calendar_variable WHERE moment IS NOT NULL '
         'ORDER BY moment DESC,id LIMIT 4 OFFSET 1',
         '2\t2024-02-29 12:34:56\n5\t2024-02-29 00:00:01\n'
         '1\t2000-01-01 00:00:00\n4\t2000-01-01 00:00:00'),
    ]


# These alpha-renamings must return exactly the predecessor's public oracle.
# The predecessor can itself contain the alias-shadowing bug, so run the extra
# variants on the candidate, in addition to the unchanged old/new SQL workload.
ALIAS_VARIANTS = {
    'group aggregate':
        'SELECT t.* FROM (SELECT bucket, COUNT(*), SUM(value) '
        'FROM (SELECT bucket, value FROM up_helper) t GROUP BY bucket) t ORDER BY t.bucket',
    'grouped window totals':
        'SELECT t.* FROM (SELECT tenant_id, COUNT(*) AS n, '
        'SUM(COUNT(*)) OVER () AS total_n, SUM(amount) AS amount, '
        'SUM(SUM(amount)) OVER () AS total '
        'FROM (SELECT tenant_id, amount FROM up_group_events) t GROUP BY tenant_id) t '
        'WHERE TRUE ORDER BY t.tenant_id LIMIT 72 OFFSET 0',
}


# Before the NULL-domain fix this exact writer returned one NULL per window.
# Keep the raw result in the writer oracle, including on its second process.
NULL_SUM_WRITER = 'a92801bb01b2d4bd75268d8dc5e148dfd69ce554'
RANGE_SUM = 'correlated range sum'
GROUPED_SUM = 'correlated range sum grouped by tenant'
NULL_ROWS = '1\tNULL\n2\tNULL\n3\tNULL\n4\tNULL'
# The equality fixes the tenant, so there is at most one group. An empty
# group set yields NULL in scalar position, just like SUM on empty input.
GROUPED_SQL = (
    'SELECT w.id, (SELECT SUM(e.amount) FROM up_group_events e '
    'WHERE e.tenant_id=w.tenant_id AND e.happened_at<=w.range_to GROUP BY e.tenant_id) '
    'FROM up_group_windows w ORDER BY w.id'
)


def checked_series(name, repetitions, sql, expected):
    print(f'checking query: {name} ({repetitions} executions)', flush=True)
    outputs = []
    for execution in range(1, repetitions + 1):
        actual = query(sql)
        if actual != expected:
            raise AssertionError(
                f'{name} execution {execution}: expected {expected!r}, got {actual!r}')
        outputs.append(actual)
    return outputs


def run_cases(changed=False, oracle=None):
    writer = mode in ('record', 'old-check')
    pinned = os.environ.get('UPGRADE_BASE_SHA') == NULL_SUM_WRITER
    results = {}
    for name, repetitions, sql, expected in cases(changed):
        historical = writer and pinned and name == RANGE_SUM
        outputs = checked_series(name, repetitions, sql, NULL_ROWS if historical else expected)
        if name == RANGE_SUM and (historical or not writer):
            grouped = checked_series(GROUPED_SUM, repetitions, GROUPED_SQL, expected)
            if not writer and outputs != grouped:
                raise AssertionError('candidate SUM forms disagree')
            if pinned:
                results[GROUPED_SUM] = grouped
        if check_alias_variants and name in ALIAS_VARIANTS:
            print(f'checking alias variant: {name} ({repetitions} executions)', flush=True)
            for execution, reference in enumerate(outputs, 1):
                actual = query(ALIAS_VARIANTS[name])
                if actual != reference:
                    raise AssertionError(
                        f'{name} alias variant execution {execution}: '
                        f'expected {reference!r}, got {actual!r}')
        results[name] = outputs
    if oracle is not None:
        if results.keys() != oracle.keys():
            raise AssertionError('public query set differs from the old-writer oracle')
        for name, actual in results.items():
            reference = name
            if pinned and not writer and name == RANGE_SUM:
                # The raw historical series stays in the oracle. Both new
                # forms must match the writer's verified grouped series.
                if oracle[name] != [NULL_ROWS] * len(actual):
                    raise AssertionError('unexpected historical correlated SUM series')
                reference = GROUPED_SUM
            if actual != oracle[reference]:
                raise AssertionError(f'{name} differs from old-writer {reference}')
    return results


def load_oracle(path):
    value = json.loads(pathlib.Path(path).read_text(encoding='utf-8'))
    if value.get('format') != 'memcp-upgrade-query-results-v1':
        raise ValueError('unknown query oracle format')
    return value['results']


def write_oracle(path, results):
    with pathlib.Path(path).open('x', encoding='utf-8') as output:
        json.dump({'format': 'memcp-upgrade-query-results-v1', 'results': results},
                  output, ensure_ascii=False, sort_keys=True, indent=2)
        output.write('\n')


def check_current_dates():
    expected = ('1\t2023-11-14 22:13:20.000000001\n'
                '2\t2023-11-14 22:13:20.000000002\n'
                '3\tNULL\n'
                '4\t1969-12-31 23:59:59.999999999')
    actual = query('SELECT id, clock FROM up_current_native_dates ORDER BY id')
    if actual != expected:
        raise AssertionError(f'current native date values changed: {actual!r}')



# Scalar storage compatibility is checked through the native public endpoint.
# Keep old values bounded; the BSON array is an existing immutable composite
# that prevents historical mixed-string choosers from destroying scalar types.
SCALAR_TABLE_PRELUDE = r'''(define scalar_fixture_table_try (lambda (arguments)
      (try (lambda () (apply table arguments))
        (lambda (err)
          (if (and (string? err) (or
            (equal? err "table expects 5 arguments: database, database_ignorecase, name, name_ignorecase and native transaction")
            (equal? err "table expects database, database_ignorecase, name, name_ignorecase")))
            nil (error err))))))
    (define scalar_fixture_table (lambda (database name)
      (coalesceNil
        (scalar_fixture_table_try (list database false name false nil))
        (scalar_fixture_table_try (list database false name false))
        (apply table (list database name)))))'''

SCALAR_LEGACY_EXPECTED = [[1, '03', True, False, False, False],
 [2, 3, False, True, True, False],
 [3, 3.25, False, False, True, False],
 [4, True, False, False, False, False],
 [5, False, False, False, False, False],
 [6, None, False, False, False, True],
 [7, ['edge', 5, None], False, False, False, False],
 [8, '', True, False, False, False],
 [9, ['generic', 7, None], False, False, False, False]]

SCALAR_LEGACY_FILL = r'''(begin
  (createtable "memcp-tests" "up_scalar_legacy"
    (list (list "column" "id" "INT" (list) (list))
      (list "column" "cell" "ANY" (list) (list))) (list) false)
  (insert (scalar_fixture_table "memcp-tests" "up_scalar_legacy")
    (list "id" "cell") (list
      (list 1 "03") (list 2 (count (list nil nil nil))) (list 3 3.25)
      (list 4 true) (list 5 false) (list 6 nil)
      (list 7 (list "edge" 5 nil)) (list 8 "")
      (list 9 (json_parse_bson "[\"generic\",7,null]"))))
  true)'''

SCALAR_LEGACY_READ = r'''(sort
  (scan nil (scalar_fixture_table "memcp-tests" "up_scalar_legacy") (list) (list) (list)
    (lambda () true) (list "id" "cell")
    (lambda (rows id cell) (merge rows (list
      (list id cell (string? cell) (int? cell) (number? cell) (nil? cell)))))
    (list) merge)
  (lambda (a b) (< (car a) (car b))))'''

SCALAR_LEGACY_MUTATE = r'''(begin
  (insert (scalar_fixture_table "memcp-tests" "up_scalar_legacy")
    (list "id" "cell") (list (list 10 (list "candidate" 9 nil))))
  (rebuild (scalar_fixture_table "memcp-tests" "up_scalar_legacy") true false)
  true)'''

SCALAR_MUTATION_ROW = [10, ['candidate', 9, None], False, False, False, False]

SCALAR_CURRENT_MIXED_FILL = r'''(begin
  (createtable "memcp-tests" "up_current_scalar_mixed"
    (list (list "column" "id" "INT" (list) (list))
      (list "column" "cell" "ANY" (list) (list))) (list) false)
  (insert (scalar_fixture_table "memcp-tests" "up_current_scalar_mixed")
    (list "id" "cell") (list
      (list 1 "03")
      (list 2 3)
      (list 3 (/ (float 13) (float 4)))
      (list 4 "3.25")
      (list 5 true)
      (list 6 false)
      (list 7 nil)
      (list 8 "")
      (list 9 9007199254740993)
      (list 10 -9007199254740993)
      (list 11 (json_decode "-0.0"))
      (list 12 (float 1))
      (list 13 (/ (float 29) (float 100)))
      (list 14 (/ (float 10000000001) (float 10000000000)))
    ) (list) nil false nil nil)
  true)'''

SCALAR_CURRENT_NUMERIC_FILL = r'''(begin
  (createtable "memcp-tests" "up_current_scalar_numeric"
    (list (list "column" "id" "INT" (list) (list))
      (list "column" "cell" "ANY" (list) (list))) (list) false)
  (insert (scalar_fixture_table "memcp-tests" "up_current_scalar_numeric")
    (list "id" "cell") (list
      (list 1 (/ (float 29) (float 100)))
      (list 2 (/ (float 57) (float 100)))
      (list 3 (/ (float 58) (float 100)))
      (list 4 (/ (float 113) (float 100)))
      (list 5 (/ (float 116) (float 100)))
      (list 6 (/ (float 123) (float 100)))
      (list 7 (/ (float 226) (float 100)))
      (list 8 (/ (float 452) (float 100)))
      (list 9 (/ (float 1257) (float 100)))
      (list 10 (/ (float 314) (float 100)))
      (list 11 nil)
    ) (list) nil false nil nil)
  true)'''

SCALAR_CURRENT_READ = r'''(list
(sort
  (scan nil (scalar_fixture_table "memcp-tests" "up_current_scalar_mixed") (list) (list) (list)
    (lambda () true) (list "id" "cell")
    (lambda (rows id cell) (merge rows (list
      (list id cell (string? cell) (int? cell) (number? cell) (nil? cell) (if (equal? id 11) (string cell) nil)))))
    (list) merge)
  (lambda (a b) (< (car a) (car b))))
(sort
  (scan nil (scalar_fixture_table "memcp-tests" "up_current_scalar_numeric") (list) (list) (list)
    (lambda () true) (list "id" "cell")
    (lambda (rows id cell) (merge rows (list
      (list id cell (string? cell) (int? cell) (number? cell) (nil? cell)))))
    (list) merge)
  (lambda (a b) (< (car a) (car b))))
)'''

SCALAR_CURRENT_REBUILD_READ = r'''(begin
  (rebuild (scalar_fixture_table "memcp-tests" "up_current_scalar_mixed") true false)
  (rebuild (scalar_fixture_table "memcp-tests" "up_current_scalar_numeric") true false)
  (list
(sort
  (scan nil (scalar_fixture_table "memcp-tests" "up_current_scalar_mixed") (list) (list) (list)
    (lambda () true) (list "id" "cell")
    (lambda (rows id cell) (merge rows (list
      (list id cell (string? cell) (int? cell) (number? cell) (nil? cell) (if (equal? id 11) (string cell) nil)))))
    (list) merge)
  (lambda (a b) (< (car a) (car b))))
(sort
  (scan nil (scalar_fixture_table "memcp-tests" "up_current_scalar_numeric") (list) (list) (list)
    (lambda () true) (list "id" "cell")
    (lambda (rows id cell) (merge rows (list
      (list id cell (string? cell) (int? cell) (number? cell) (nil? cell)))))
    (list) merge)
  (lambda (a b) (< (car a) (car b))))
))'''

SCALAR_CURRENT_EXPECTED = [[[1, '03', True, False, False, False, None],
  [2, 3, False, True, True, False, None],
  [3, 3.25, False, False, True, False, None],
  [4, '3.25', True, False, False, False, None],
  [5, True, False, False, False, False, None],
  [6, False, False, False, False, False, None],
  [7, None, False, False, False, True, None],
  [8, '', True, False, False, False, None],
  [9, 9007199254740993, False, True, True, False, None],
  [10, -9007199254740993, False, True, True, False, None],
  [11, -0.0, False, False, True, False, '-0'],
  [12, 1.0, False, False, True, False, None],
  [13, 0.29, False, False, True, False, None],
  [14, 1.0000000001, False, False, True, False, None]],
 [[1, 0.29, False, False, True, False],
  [2, 0.57, False, False, True, False],
  [3, 0.58, False, False, True, False],
  [4, 1.13, False, False, True, False],
  [5, 1.16, False, False, True, False],
  [6, 1.23, False, False, True, False],
  [7, 2.26, False, False, True, False],
  [8, 4.52, False, False, True, False],
  [9, 12.57, False, False, True, False],
  [10, 3.14, False, False, True, False],
  [11, None, False, False, False, True]]]


def scalar_request(api_port, expression):
    # The table adapter is exactly the existing predecessor fixture adapter.
    # No new format/version matching, caught query failures or retries.
    source = '(begin\n' + SCALAR_TABLE_PRELUDE + '\n' + expression + '\n)'
    request = urllib.request.Request(
        f'http://127.0.0.1:{int(api_port)}/scm', data=source.encode('utf-8'),
        headers={'Authorization': 'Basic ' + base64.b64encode(b'root:admin').decode('ascii')})
    with urllib.request.urlopen(request, timeout=60) as response:
        return json.loads(response.read().decode('utf-8'))


def scalar_exact(actual, expected, label):
    # Numeric native tags and negative-zero sign have explicit predicate/text
    # fields: JSON alone can render Float1 as 1 and Float(-0) as -0. Compare
    # exact numeric values without tolerances, preserving bool versus number.
    def equal(left, right):
        if isinstance(left, bool) or isinstance(right, bool):
            return type(left) is bool and type(right) is bool and left == right
        if isinstance(left, (int, float)) and isinstance(right, (int, float)):
            return left == right
        if isinstance(left, list) and isinstance(right, list):
            return len(left) == len(right) and all(equal(a, b) for a, b in zip(left, right))
        return type(left) is type(right) and left == right
    if not equal(actual, expected):
        raise AssertionError(f'{label}: {actual!r} != {expected!r}')


def scalar_reference(path):
    value = json.loads(pathlib.Path(path).read_text(encoding='utf-8'))
    if set(value) != {'format', 'rows'} or value['format'] != 'scalar-storage-upgrade-v1':
        raise ValueError('unknown scalar storage oracle format')
    scalar_exact(value['rows'], SCALAR_LEGACY_EXPECTED, 'immutable old reference')
    return value['rows']


def scalar_legacy_check(api_port, path, mutated=False):
    expected = scalar_reference(path)
    if mutated:
        expected = expected + [SCALAR_MUTATION_ROW]
    scalar_exact(scalar_request(api_port, SCALAR_LEGACY_READ), expected,
                 'complete old-writer scalar rows' + (' plus specified mutation' if mutated else ''))


def scalar_current_check(api_port):
    scalar_exact(scalar_request(api_port, SCALAR_CURRENT_READ), SCALAR_CURRENT_EXPECTED,
                 'complete candidate-only mixed and numeric scalar rows')


def check_lookup(first, second):
    # Rows 1 and 3 share a source. Verify the source and its materialized
    # dependents separately, so a lost source edit cannot mask a stale lookup.
    scalar_exact(query('SELECT id, amount FROM up_rates ORDER BY id'),
                 f'1\t{first}\n2\t{second}', 'stored lookup source')
    scalar_exact(query('SELECT id, rate_id, amount FROM up_charges ORDER BY id'),
                 f'1\t1\t{first}\n2\t2\t{second}\n3\t1\t{first}', 'stored lookup values')


if mode == 'record':
    write_oracle(args[0], run_cases())
elif mode in ('old-check', 'check'):
    run_cases(oracle=load_oracle(args[0]))
elif mode in ('mutate', 'cold-mutate'):
    oracle = load_oracle(args[0])
    # Cold mutation happens before any query on this process; warm mutation
    # happens after the repeated baseline has exercised adaptive caches.
    if mode == 'mutate':
        run_cases(oracle=oracle)
    # Exercise all four regenerated callbacks before comparing original rows.
    try:
        query('INSERT INTO up_fk_abi_child(id,parent_id) VALUES(2,999)')
    except RuntimeError as failure:
        if 'foreign key' not in str(failure).lower():
            raise
    else:
        raise AssertionError('upgraded foreign key admitted an orphan')
    query('INSERT INTO up_fk_abi_child(id,parent_id) VALUES(2,9)')
    query('UPDATE up_fk_abi_child SET parent_id=7 WHERE id=2')
    query('UPDATE up_fk_abi_child SET parent_id=9 WHERE id=2')
    query('UPDATE up_fk_abi_parent SET id=10 WHERE id=9')
    if query('SELECT parent_id FROM up_fk_abi_child WHERE id=2') != '10':
        raise AssertionError('upgraded foreign parent update did not cascade')
    query('DELETE FROM up_fk_abi_parent WHERE id=10')
    if query('SELECT COUNT(*) FROM up_fk_abi_child WHERE id=2') != '0':
        raise AssertionError('upgraded foreign parent delete did not cascade')
    query('INSERT INTO up_fk_abi_parent VALUES(9)')
    query('UPDATE up_helper SET value=15 WHERE id=1')
    query('UPDATE up_helper_file SET stamp=5000 WHERE id=1')
    query('UPDATE up_group_events SET amount=101 WHERE id=1')
    query('UPDATE up_group_events SET happened_at=1001 WHERE id=1000')
    run_cases(changed=True)
    query('UPDATE up_helper SET value=10 WHERE id=1')
    query('UPDATE up_helper_file SET stamp=1 WHERE id=1')
    query('UPDATE up_group_events SET amount=1 WHERE id=1')
    query('UPDATE up_group_events SET happened_at=999 WHERE id=1000')
    run_cases(oracle=oracle)
elif mode == 'current-date-write':
    # Candidate-only data is written after the immutable predecessor oracle
    # comparisons. It exercises the new writer without altering those oracles.
    query('DROP TABLE IF EXISTS up_current_native_dates')
    query('CREATE TABLE up_current_native_dates (id INT PRIMARY KEY, clock DATETIME)')
    query("INSERT INTO up_current_native_dates VALUES "
          "(1,'2023-11-14 22:13:20.000000001'),"
          "(2,'2023-11-14 22:13:20.000000002'),(3,NULL),"
          "(4,'1969-12-31 23:59:59.999999999')")
    check_current_dates()
    request = urllib.request.Request(
        f'http://127.0.0.1:{int(args[0])}/scm',
        data=b'(rebuild (table "memcp-tests" false "up_current_native_dates" false nil) true false)',
        headers={'Authorization': 'Basic ' + base64.b64encode(b'root:admin').decode('ascii')})
    with urllib.request.urlopen(request, timeout=60) as response:
        response.read()
    check_current_dates()
elif mode == 'current-date-check':
    check_current_dates()
    query('DROP TABLE up_current_native_dates')
elif mode == 'scalar-fill-record':
    api_port, oracle_path = args
    scalar_exact(scalar_request(api_port, SCALAR_LEGACY_FILL), True, 'old scalar fill')
    rows = scalar_request(api_port, SCALAR_LEGACY_READ)
    scalar_exact(rows, SCALAR_LEGACY_EXPECTED, 'old scalar values before first rebuild')
    # Exclusive old-only write before the existing global rebuild. Candidate
    # modes can only read this file; never repair or replace an old reference.
    with pathlib.Path(oracle_path).open('x', encoding='utf-8') as output:
        json.dump({'format': 'scalar-storage-upgrade-v1', 'rows': rows}, output,
                  ensure_ascii=False, sort_keys=True, indent=2, allow_nan=False)
        output.write('\n')
elif mode == 'scalar-legacy-check':
    api_port, oracle_path = args
    scalar_legacy_check(api_port, oracle_path)
elif mode == 'lookup-write':
    api_port, = args
    query('CREATE TABLE up_rates (id INT PRIMARY KEY, amount INT)')
    query('CREATE TABLE up_charges (id INT PRIMARY KEY, rate_id INT)')
    query('INSERT INTO up_rates VALUES (1,10),(2,20)')
    query('INSERT INTO up_charges VALUES (1,1),(2,2),(3,1)')
    scalar_exact(scalar_request(api_port, r'''
        (define charges (table "memcp-tests" false "up_charges" false nil))
        (createcolumn charges "amount" "INT" (list) (list) (list "rate_id")
          (lambda (rate_id)
            (scan nil (table "memcp-tests" false "up_rates" false nil)
              (list) (list) (list "id") (lambda (id) (equal? id (outer 1 rate_id)))
              (list "amount") (lambda (acc amount) amount) 0 (lambda (a b) b) false)))
        true'''), True, 'declare stored lookup')
    check_lookup(10, 20)
    # Checkpoint only this new fixture before changing the source alone.
    scalar_exact(scalar_request(api_port, '''
        (rebuild (table "memcp-tests" false "up_charges" false nil) true false)
        true'''), True, 'checkpoint stored lookup')
    query('UPDATE up_rates SET amount=15 WHERE id=1')
    check_lookup(15, 20)
elif mode == 'lookup-reopen':
    check_lookup(15, 20)
    query('UPDATE up_rates SET amount=27 WHERE id=2')
    check_lookup(15, 27)
    query('DROP TABLE up_charges')
    query('DROP TABLE up_rates')
elif mode == 'scalar-candidate-write':
    api_port, oracle_path = args
    scalar_legacy_check(api_port, oracle_path)
    scalar_exact(scalar_request(api_port, SCALAR_LEGACY_MUTATE), True, 'candidate legacy mutation')
    scalar_legacy_check(api_port, oracle_path, mutated=True)
    scalar_exact(scalar_request(api_port, SCALAR_CURRENT_MIXED_FILL), True, 'candidate mixed fill')
    scalar_exact(scalar_request(api_port, SCALAR_CURRENT_NUMERIC_FILL), True, 'candidate numeric fill')
    scalar_current_check(api_port)
    scalar_exact(scalar_request(api_port, SCALAR_CURRENT_REBUILD_READ), SCALAR_CURRENT_EXPECTED,
                 'candidate-only rows after rebuild')
elif mode == 'scalar-candidate-check':
    api_port, oracle_path = args
    scalar_legacy_check(api_port, oracle_path, mutated=True)
    scalar_current_check(api_port)
    # Restore only this workload's specified candidate additions after every
    # post-restart full-value assertion, before the existing final snapshot.
    query('DELETE FROM up_scalar_legacy WHERE id=10')
    scalar_legacy_check(api_port, oracle_path)
    query('DROP TABLE up_current_scalar_mixed')
    query('DROP TABLE up_current_scalar_numeric')
else:
    raise ValueError('unknown mode: ' + mode)
