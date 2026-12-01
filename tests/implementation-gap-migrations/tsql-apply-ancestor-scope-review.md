<!-- Copyright (C) 2026 Carl-Philip Hänsch -->
<!-- SPDX-License-Identifier: GPL-3.0-or-later -->

# Exact chained APPLY contract migration

This independent policy proposal adds one entry to the existing registry. It
corrects one historical unsupported-error oracle to a critical complete-result
oracle. It changes no engine input, active SQL fixture, timing/plan/compile budget,
workflow, checker implementation or existing registry entry. The nine other
contract changes recorded by the earlier documentation-only #1285 remain unlisted.

The current trusted-base self-protection must reject this policy change. This
proposal does not authorize an administrative merge. The maintainer must approve
the concrete PR and exact commit under the [administrative procedure](../implementation-gaps.md#administrative-policy-update-procedure)
before that step; preparing or reviewing this document grants no exception.

## SQL and result

Original SQL, unchanged for the unordered observation:

```sql
SELECT r.value FROM tsql_apply_outer p CROSS APPLY (SELECT p.id+1 AS value) q CROSS APPLY (SELECT x.value FROM (SELECT q.value AS value) x) r
```

Deterministic presentation proposed by the feature branch:

```sql
SELECT r.value FROM tsql_apply_outer p CROSS APPLY (SELECT p.id+1 AS value) q CROSS APPLY (SELECT x.value FROM (SELECT q.value AS value) x) r ORDER BY p.id
```

Both must return exactly five complete rows with `value` equal to `2`, `3`, `4`,
`5`, and `6` once each. The new critical YAML oracle includes every row and value.
ORDER BY changes presentation, not predicates, joins, bounds or multiplicity.

The second APPLY admits `q` as an enclosing binding of its right operand. The
nested derived source reads that ancestor; it does not gain access to an ordinary
same-level peer or a later export. This interpretation is inferred from Microsoft's
[APPLY evaluation rules](https://learn.microsoft.com/en-us/sql/t-sql/queries/from-transact-sql#use-apply)
and [outer-query column scope](https://learn.microsoft.com/en-us/sql/relational-databases/performance/subqueries#qualify-column-names-in-subqueries).
The exact query was **not run against a reference Microsoft SQL Server**.

## Exact boundary

The existing [case patch](tsql-apply-ancestor-scope.patch) records the SQL/oracle
change. The existing [complete context packet](tsql-apply-ancestor-scope-context.json)
contains the old suite and a typed, lossless delta to the proposed context; the
reconstruction method and hashes are described in [the review inventory](../implementation-gaps.md#self-contained-context-representation).
Registry entry `tests/sql/compatibility/tsql-apply.yaml`, case
`Chained APPLY does not make an ordinary nested relation lateral`, occurrence 1,
syntax `tsql`, locks the old/new SQL, full case, fixture and execution-prefix hashes.
No alias, query, row, type, transport, fixture or context substitution is admitted.

The d303 feature suite has 56 additional cases after the packet's last case. The
entire packet prefix, target case and execution-context digest still match that
feature exactly. Those later cases are not altered or exempted by this entry.

## Focused observations on the feature

Qualified source: `d303b850cff0f507c6848528ef9f8002c637f32b`.
Normal native input: `4d74cb2ce335a9614b53d4b05b0006d5d446b0abf3b25e2293ecbc6a0d9328c9`.
Two independent normal-engine runs used the original and proposed fixture contexts.
Each ran the exact unordered SQL, ordered SQL and all four existing negative
lexical-scope controls: **6/6 PASS in each context**. Every complete captured HTTP
result bag was independently checked for exactly the five numeric values above,
with no extra fields, duplicate JSON keys, booleans or omitted rows. The four
negative controls were:

- Ordinary derived tables retain their nonlateral scope
- Chained APPLY cannot capture a later exported projection
- Ordinary derived metadata cannot acquire a lateral computed binding
- An ordinary JOIN derived operand cannot capture its same-level APPLY peer

All source/native/index/settings/reader-floor pins held, both owned processes
retired, and their ports closed. This is feature qualification, not evidence that
the master engine implements the query or that all #1260 CI checks pass.

| Context | Six-case runtime | Receipt SHA-256 |
| --- | --- | --- |
| original | 6/6 PASS | `fb70d1aac55510afa81d5f7e46dd196cc96e6023f04679082f7b5169d42aa787` |
| current | 6/6 PASS | `da5e592e7a31500f351d0650c42e884f81bf2d9bfbb9b0146932f2e0bb7ff8fe` |

## Guard verification

The added focused Python tests reconstruct the exact packet and check the actual
registry entry, then prove that changed values/cardinality/SQL/dialect, fixture or
prefix changes, a different session, an unrelated scope-error transition, a
regular access-denied error, disabled tests, relaxed budgets and disabled CI remain
rejected. They execute no SQL and require no Go compilation.

Run `python3 tools/test_sql_time_limit_guard.py` and the candidate checker without
`--base-ref` to validate the candidate's tests and budgets. Comparing this policy
PR with the current master must still fail on protected-policy changes. No bypass
flag, CI exemption, self-approval path or silent rewrite is provided.

### Local interpreter limitation

The four new exact-contract Python tests pass directly. The complete 37-test
command and candidate checker are not green locally: the unchanged baseline
calibration-AST hash differs with the installed Python 3.14 `ast.dump` empty-field
serialization (also incompatible with the installed 3.10). Both checker and
runner are byte-identical to current master. No protected hash, calibration
function or interpreter setting was altered. Hosted validation in the CI Python
environment remains required; the focused four passes do not replace it.
