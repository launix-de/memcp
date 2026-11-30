<!-- Copyright (C) 2026 Carl-Philip Hänsch -->

# Reviewed valid-SQL implementation gaps

An expected SQL error means the statement is invalid or must be denied. It must
not stand in for a missing implementation of valid SQL. The cases below instead
assert their complete projected result with `rows` and `data`, and remain
`noncritical: true` while implementation is missing. Once the result is supported
and proved, remove `noncritical`; keep the positive oracle and historical name.
This change includes no engine, frontend or runner implementation.

The protected [migration manifest](../tools/sql_implementation_gap_migrations.json)
authorizes only these exact cases, SQL, dialects, previous errors, new result
oracles and complete case/fixture/execution prefixes (including session and
authentication-related fields). Hashes include typed JSON values, so
Boolean `true` cannot substitute for integer `1`. The manifest does not infer SQL
semantics or projection coverage: each listed oracle is reviewed against all
selected columns and fixture values. A record is not a license to remove other
assertions or reclassify another error.

This draft contains 27 derived statement migrations, four exact SCM temporal-binder
observations, and one exact transport-suite split. The wider scan found 85 explicitly
labelled candidates among 1409 top-level error assertions. That wording is only
an inventory lead: unknown catalogs, invalid arithmetic/type combinations,
malformed syntax and safety/admission failures remain negative. Binary encoding
and stateful DDL candidates need separate semantic and fixture review before any
entry can be added; they are not authorized by this list. No text-based automatic
conversion of all `unsupported` or `error: true` assertions exists.

Only deterministic presentation ordering or an explicit result alias is added
where needed. The original expressions, joins, groups, predicates, limits and
result multiplicities are retained. The quoted-identifier and WHILE controls
retain their original statement and add an observable result/restore. The nested
JOIN keeps the original twelve-row bag, now ordered only by its visible `id`.

| Fixture | Historical case identity | Expected result |
| --- | --- | --- |
| integration/query-shapes/tsql-document-workflows.yaml | A right nested outer join boundary is rejected until represented logically | 12 rows; Complete original join bag: six10, two11, and12/14/15/16; ORDER only makes visible id deterministic. |
| integration/query-shapes/tsql-document-workflows.yaml | TOP rejects a count subquery until relational bound lowering exists | 10 rows; MAX(line id)=1600 exceeds all ten fixture documents; tenant2 preserves duplicate id10. |
| planner/aggregates/composed-scalar-aggregate-shapes.yaml | conditional_sum_presence_offset_remains_explicitly_unsupported | 5 rows; Ungrouped aggregate returns one row; OFFSET1 removes it; scalar NULL coalesces toTRUE for every parent. |
| planner/set-operations/union-all.yaml | Derived UNION DISTINCT rejects unsupported computed output order | 2 rows; DISTINCT removes duplicate2 before projection n+1 and final order. |
| planner/subqueries/in-subquery.yaml | Grouped NOT IN remains explicitly unsupported | 3 rows; Grouped RHS is {1,2}; fixture source IDs are1..5. |
| planner/subqueries/in-subquery.yaml | Projected grouped IN remains explicitly unsupported | 5 rows; Grouped RHS is {1,2}, without NULL; all five source IDs checked. |
| sql/compatibility/psql-parser.yaml | Ordered aggregate window fails until default frames are supported | 4 rows; Fixture values10,30,50,20; unique id default frames yield running sums10,40,90,110. |
| sql/compatibility/psql-parser.yaml | Unsupported LEAD default fails explicitly | 4 rows; Two-row lead yields50,20,-1,-1; complete sorted multiset retained. |
| sql/compatibility/psql-parser.yaml | Unsupported window frame fails explicitly | 4 rows; Fixture values10,30,50,20; two-row windows10,40,80,70, sorted by visible result. |
| sql/compatibility/tsql-apply.yaml | Partitioned TOP in APPLY is explicitly unsupported | 5 rows; Lookup keys7,7,NULL,9,12; earliest matching child IDs10,10,NULL,12,NULL. |
| sql/compatibility/tsql-apply.yaml | Chained APPLY does not make an ordinary nested relation lateral | 5 rows; The admitted q ancestor remains visible inside the nested derived source; complete integer values2,3,4,5,6. This implemented specification must stay critical. |
| sql/compatibility/tsql-identifiers.yaml | Four part column references fail instead of selecting another table | 3 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-identifiers.yaml | Three part column references fail instead of silently truncating the source | 3 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-native-frontend.yaml | Unsupported double quoted string mode is rejected | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-parser.yaml | CTE rejects recursion explicitly until supported | 3 rows; Anchor1 and recursive n+1 while n<3 produce exactly1,2,3. |
| sql/compatibility/tsql-parser.yaml | IF rejects an internal semicolon before ELSE | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-parser.yaml | IF rejects relational EXISTS until logical support exists | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-parser.yaml | IF rejects scalar subqueries | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-parser.yaml | Ordered aggregate window is explicitly unsupported | 4 rows; Fixture values10,30,50,20; no earlier mutation of source rows. |
| sql/compatibility/tsql-scripts.yaml | REST rejects a relational scalar fallback in IF | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-scripts.yaml | WHILE rejects relational scalar fallback | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | Fractional temporal conversions fail rather than silently lose precision | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | Fractional time conversions fail rather than silently lose precision | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | TRY clock-only TIME refuses unsupported fractional carriers | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | TRY clock-only datetime refuses unsupported fractional carriers | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | TRY_CAST refuses unsupported fractional temporal carriers | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-temporal.yaml | TRY_CONVERT refuses unsupported fractional temporal carriers | 1 rows; Valid T-SQL behavior; complete projected values are specified. Historical negative identity retained. |
| sql/compatibility/tsql-scalar-character-loops.yaml | Unsupported loop control and relational bodies fail before publication | Exact five-way split: RETURN, finite CONTINUE and finite relational WHILE become independent positive noncritical cases; BREAK and an independent publication check remain critical. Existing invalid declarations, division errors and detailed BREAK result checks stay unchanged. |

## Exact scalar-loop transport migration

The [review patch](implementation-gap-migrations/tsql-scalar-character-loops.patch)
targets a suite introduced in the feature branch, absent from this infrastructure
branch's base. It is intentionally a review artifact rather than an active copy
of tests whose scalar-loop implementation is absent here. Apply this exact patch
only after the separately approved infrastructure update reaches the trusted base.

The frozen source is feature commit `6f8c15794`: its 13 cases become 17 cases.
Every existing case except the one historical mixed sequence remains byte-for-byte
equivalent after YAML parsing. In particular all four proved BREAK/RETURN cases
retain their critical status and complete result expectations.

The mixed historical TDS case reused `invalid_loop` after each assumed failure.
Once BREAK succeeds, later declarations collide with that published function.
Independent function names and explicit cleanup remove that accidental coupling.
The historical case identity remains on the RETURN specification. The two existing
positive BREAK cases and both early-RETURN cases remain critical with their complete
result oracles intact. The migrated historical RETURN specification can initially
remain noncritical; proving that exact new specification permits promotion to critical.
Duplicate variable declarations and division by zero remain expected failures.

CONTINUE's old unconditional loop could not terminate with a positive counter.
Its positive specification decrements the counter before CONTINUE and observes
which subsequent assignments are skipped. The old relational WHILE referenced a
missing table and had no terminating row predicate. Its positive specification
uses a declared two-row fixture and `id=@count`, so each updated binding changes
the next condition. Calls cover active, absent, zero and NULL inputs. No missing
catalog or invalid-SQL rule becomes an implementation-gap exception.

This one transport migration is authorized by hashes of the **complete** old and
new suite and historical case, using typed JSON. That includes all statements,
child expectations, metadata, fixtures, session/authentication options and critical
sibling tests. There is no generic transport error-to-success exception. Changing
any element requires another exact administrative review. The added Python guard
cases cover altered child SQL/oracles, Boolean-versus-integer substitutions,
fixtures, sessions, authentication, removed children and weakened critical siblings.

## Chained APPLY ancestor scope migration

The historical name `Chained APPLY does not make an ordinary nested relation lateral`
is retained as a regression identity. Its former error expectation described an
implementation gap. In the second APPLY, `q` belongs to the left table source and
is admitted into the right query. The nested derived source reads that enclosing
binding; it does not gain access to an unadmitted same-level sibling.

This conclusion follows from Microsoft's [APPLY evaluation contract](https://learn.microsoft.com/en-us/sql/t-sql/queries/from-transact-sql#use-apply)
and [outer-query column scope rules](https://learn.microsoft.com/en-us/sql/relational-databases/performance/subqueries#qualify-column-names-in-subqueries).
It is a derivation from those rules, not a claim that Microsoft publishes this
exact example. The unchanged fixture has outer IDs1 through5. Each first APPLY
produces exactly one `id+1` value; both nested SELECTs retain exactly that one row.
The only SQL addition is `ORDER BY p.id`, making all five projected values
`2,3,4,5,6` deterministic. No predicate, join, limit or multiplicity changes.
Existing invalid sibling-scope assertions remain negative.

The [case review patch](implementation-gap-migrations/tsql-apply-ancestor-scope.patch)
is documentary and is not applied to this infrastructure branch's SQL suite.
The [complete context packet](implementation-gap-migrations/tsql-apply-ancestor-scope-context.json)
records the exact trusted-master prefix through historical case37 and the
feature prefix through case39, including the two added preceding controls.
The manifest binds both complete execution prefixes, fixture, metadata,
SQL, historical case identity and full typed result. Changes to any binding
need another exact review; the record does not authorize other error conversions.

This implemented result stays critical. Its optional manifest flag
`critical_required: true` refuses a noncritical replacement; the loader rejects
non-Boolean flag values. Existing records that omit the flag retain their
previous implementation-gap behavior. Timing, plan-size, compiler, CI and
negative-assertion checks are unchanged. Focused guard tests cover the exact
positive case and altered SQL, scope identity, dialect, values/JSON types,
fixtures, execution/session/authentication context, budgets, CI and criticality.

## Exact temporal binder observations

These four entries are `kind: scm`, not TDS transport suites or SQL statements.
Their [complete prefix packet](implementation-gap-migrations/tsql-temporal-wire-context.json)
is pinned to master `793951d63677aab07b674eeb4a8e66728fc791bb` and feature
`9c71e885d445d4d00e6acc4db8d724067c1919fa`, with explicit stronger observations
shown in the [review patch](implementation-gap-migrations/tsql-temporal-wire.patch).
The administrative branch does not apply that patch to its active SQL fixtures.
The original declarations, descriptors and integer input fields remain intact.

| Historical identity | Complete typed result |
| --- | --- |
| RPC temporal wire inputs remain explicit unsupported types | Native `[Unix seconds, nanoseconds, zone]` is `[0,100,0]`. |
| Datetime2 RPC refuses subsecond truncation | Native `[0,100,0]`, including the epoch and zone instead of only fractional nanoseconds. |
| Legacy datetime RPC refuses subsecond truncation | Native `[0,3333333,0]`; the nearest integer-nanosecond representation of one legacy tick. |
| Time RPC refuses subsecond truncation | Declared clock formatting `00:00:00.0000001` and complete re-encoded wire tuple `[days,0,ticks,1,offset,0]`. No invented TIME calendar epoch. |

The primary [MS-TDS date/time encoding specification](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-tds/786f5b8a-f87d-4980-9070-b9b7274c681d)
defines legacy datetime ticks as 1/300 second, time(7) ticks as 100 nanoseconds,
and datetime2 as clock plus calendar date. The original datetime2 day719162
and legacy datetime day25567 both denote 1970-01-01. These arithmetic results
are independently derived from those origins; native seconds/zone are an engine
representation, not claimed SQL Server wire fields.

In the pinned feature source, `tds_parameter_source_type` and the declared
parameter own the SQL type. `tds_temporal_parameter_value` validates units and
bounds, produces the subsecond value; the declared assignment owns its internal carrier.
`tds_bind_parameters` installs only fully validated values.
`date_parts` exposes complete seconds/nanoseconds/zone. `tds_temporal_result_value`
provides the independent TIME wire-edge observer; it must return the original
clock tick without dropping precision. Unsupported offsets, invalid widths,
scales and payload bounds remain independent negative cases.

Every new SCM record requires `critical_required: true`, strict Boolean typing,
an exact nonempty list-valued `expect.result`, and hashes for both code strings,
case contracts, complete fixture/execution prefixes and typed expectations.
Scalar-only, substring-only, empty and noncritical substitutes are refused.
Whole-prefix guard tests pass for both suites; mutation controls cover code,
dialect, transport, request ownership, old errors, epochs, values/types,
criticality, budgets, CI and disabled cases. Source review authorizes an exact
specification; the four stronger observations still require feature-runtime
qualification before any test-readiness claim.

## Character unary plus and compound BIT reference resolution

The numeric-only unary-plus and non-BIT compound restrictions on Microsoft's
syntax pages conflict with actual SQL Server 2022 CU26 behavior. The
[unary reference](https://dbfiddle.uk/DLSkEqAN) preserves declared NVARCHAR and
temporal operands; the [ANSI reference](https://dbfiddle.uk/giBimWpF) preserves
VARCHAR data, NULL and described width. The independently executed
[exact BIT reference](https://dbfiddle.uk/lODVJZ9r) reports build16.0.4265.3:
BIT1 `&=0` returns false, NULL BIT `^=1` stays NULL, and a two-row BIT column
UPDATE preserves the NULL row. Its complete final rows are
`(1,false,false),(2,NULL,NULL)`, with INT/BIT/BIT result types.

The [review patch](implementation-gap-migrations/tsql-unary-bit.patch) retains
the five historical identities. The [complete context packet](implementation-gap-migrations/tsql-unary-bit-context.json)
binds trusted base793951 and exact feature7d6ce056. That feature's focused
39/39 run passed, including real restart and the stronger full-state observations;
this is not a claim that all CI checks passed. Four exact critical SQL records
replace historical missing-feature errors. The BIT UPDATE record requires the
actual UPDATE followed by a complete SELECT, rather than an affected-count-only
expectation.

The fifth record is a `sql-following-state` transition, usable only with that
specific preceding UPDATE migration. The old fixture had one row and a rejected
UPDATE, so its full positive observer expected the original value and mask.
The new fixture deliberately has two rows, including NULL, and the successful
UPDATE changes its full state. Both the UPDATE case and the following observer
now assert all two `id/value/masked` tuples. This is an explicit strengthened
fixture/cardinality change, not a claim that the old and new row counts match.

Parent and observer authorize each other by exact identity and parent-record
digest, must be adjacent in both execution prefixes, remain critical, and retain
SQL-only source, complete typed rows, context and declaration metadata. Every
old projected field remains in the new observation. Typed hashes distinguish
false from0 and1 from1.0. Missing/moved/changed parents, independently changed
state rows, transport substitutions, noncritical flags, and budget/CI relaxations
are rejected. The [bounded review](implementation-gap-migrations/tsql-unary-bit-review.md)
explains this policy extension; it is not a generic positive-row waiver.

These records are proposed administrative policy data. The authorization and
separate trusted-base update procedure below still applies, including its
self-policy refusal. No administrative merge or approval has occurred here.

## Administrative policy-update procedure

### Review context representation

The three APPLY, temporal and unary/BIT context packets store each historical
suite once as `old_suite`. `new_suite_delta` records the changed suite fields
and ordered case edits; every `start` and `delete` refers to zero-based positions
in the historical case list. Apply edits from last to first. Unchanged cases
are inherited, including their complete SQL/SCM, expectations and execution
metadata. This representation requires neither Git history nor network access.

The test helper reconstructs an independent `new_suite`, verifies typed SHA-256
digests of both complete suites, and passes those suites to the existing guard
tests. It rejects invalid, overlapping or unordered edits. A Boolean and an
integer remain distinct in those digests. The production guard continues to
read its existing migration manifest; it does not interpret review packets.
All original contexts and migration hashes remain unchanged after expansion.

### Protected policy approval

1. Prepare a separate infrastructure PR from current `master`, containing the
   exact inventory, positive oracles, policy data/code, focused Python guard tests
   and this documentation. Do not mix engine fixes into it.
2. Review every SQL and result tuple, regular-error exclusion, hash/context bound
   and protected-file diff. Run `python3 tools/test_sql_time_limit_guard.py` and
   the candidate checker without changing budgets or CI execution.
3. Obtain explicit maintainer authorization for the concrete PR and its exact
   commit before any administrative merge. Permission to prepare/review this PR
   is not permission to merge or bypass protection.
4. The current trusted-base workflow intentionally rejects changes to its own
   protected policy, including this PR. There is no self-approval label, environment
   variable or checker option. Only an authorized repository administrator may
   apply the reviewed policy update through the repository's controlled
   administrative merge procedure, if its branch rules permit. If no such
   procedure is available, stop and ask the maintainer; do not rewrite the workflow
   or disguise the protected change to make the feature PR green.
5. After that independently authorized update reaches the trusted base, rebase
   feature PRs and rerun the unchanged guards. They use the base checker and base
   manifest, never candidate policy code. Further manifest changes require the
   same separate review; implementing a listed case only requires promotion back
   to critical.

Time/plan/compile budgets, CI participation, disabled-case protection,
`not_contains` and existing positive assertions remain protected. Unlisted
error-to-success transitions and critical-to-noncritical changes are rejected.
No administrative action has been performed as part of preparing this proposal.
