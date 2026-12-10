<!-- Copyright (C) 2026 Carl-Philip Hänsch -->
# Upgrade compatibility contract

The Upgrade Compatibility workflow proves that the candidate can open data
written by every supported predecessor. It always tests the pull request's
base commit (the previous `master`) and every Git tag matching
`upgrade-release-*`. A manual run may add temporary predecessor refs; these do
not replace the mandatory revisions.

## Quote-safe helper recipe checkpoint

`upgrade-release-before-quote-safe-helper-recipes-master-2026-12-10` pins
`932fcbd85c0338424885e99bf25c08804d10eba3`, the published master immediately
before quote-safe canonical group, range, aggregate and window helper recipes.
Its catalog format is5. The older feature-branch quote checkpoint has catalog
format6 and is not a substitute for this published predecessor.

The unchanged upgrade workload warms grouped and range aggregates, correlated
ordered lookups and opposing windows, restarts the old writer, then opens that
same untouched data with the candidate. Full results, candidate alias variants,
source mutations and another restart remain mandatory. The new helper names
separate incompatible cached computations; historical helpers are neither
rewritten nor removed by the harness. The planner regression topic additionally
checks quoted query-shaped values and real nested transaction contexts directly.

## Pinning a release

Pin a released data format with an immutable annotated tag on the release
commit:

```sh
git tag -a upgrade-release-0.2 RELEASE_COMMIT -m "Upgrade fixture for 0.2"
git push origin upgrade-release-0.2
```

Every matching tag is discovered from Git. Every checkpoint in the base
master history is mandatory, as are non-ancestor checkpoints whose declared
catalog format is already supported by that base (including commits from
branches merged by squash). A pin from an unmerged feature branch with a
required catalog format newer than both the base and candidate is announced
as unpublished and deferred. It joins the matrix when master or the candidate
adds its reader. The base fixes the minimum coverage; a candidate can add
formats but cannot remove a predecessor by lowering its own reader version.
Explicitly requested refs are always tested. This is producer
discovery from source revisions before any fixture data exists; every selected
predecessor still runs the unchanged, full black-box comparison.

Do not move or reuse one of these tags: once its writer format is published on
master, it is a permanent promise that later MemCP can open its data.
`workflow_dispatch`'s
`base_refs` input accepts a JSON list such as `["topic/old-format"]` for
additional one-off checks.

The `upgrade-release-before-lz4-dictionaries-2026-10-14` pin identifies
`44d6af4d331fda2a9901375c0895a54f1a41260e`, immediately before the LZ4 dictionary
persistence change (#1107) and the subsequent APPLY planner change (#1110).
It preserves a predecessor from before both changes in the mandatory matrix.

The `upgrade-release-before-group-source-recipes-2026-09-29` pin identifies
`a9cc5da0f69b566d59db757461f90ff8ee6ee467`, before the point/range group-cache
carrier identity changes (#1010). Its binary warms and persists the older
helper structures before the candidate opens the same data directory. The test
harness must not remove or rewrite those structures to prepare the upgrade;
the engine owns compatibility with historical optimization state.

The `upgrade-release-before-concat-buffers-2026-11-14` pin identifies
`bdaa313a6`, before version 6 replaces runtime LZ4 dictionaries with immutable
concat pools. `up_concat_text` exercises repeated SQL-shaped fragments,
unique parameters, Unicode, empty values and NULL through legacy loading,
candidate writes and restarts.

The `upgrade-release-before-packed-native-dates-2026-11-26` pin identifies
`2b25a811a38bc3a080965f13f55438952c1d4676`, before exact scalar version 2
adds compact native date storage. The permanent version-1 reader is covered by
literal historical scalar/proxy frames; the candidate additionally writes,
rebuilds and reopens fractional date rows after all predecessor comparisons.

The `upgrade-release-before-date-zone-packing-2026-11-26` pin retains the
version-2 writer at `ed13673dc07ad7eff33c5603131478cfa14e81bf`. Version 3
adds bounded integer components with upper zone bits, biased seconds and an
exact fractional scale. Version-1 JSON and version-2 component readers remain.
Fresh MEMORY-engine rebuilds also verify compact resident storage before any
serialization, so a correct cold reader cannot hide an uncompressed writer.

The `upgrade-release-before-scalar-record-v4-2026-12-06` pin retains
`88badf8b3962417d92c8a5fe5e8d3637bf7ccde4`, the previous generic scalar
version-3 writer. Version 4 adds bounded records with explicit IEEE-754 Float
payloads; packed native dates retain their independent version-3 encoding.
All historical generic scalar and date readers remain permanent.

The upgrade fixture includes a mixed native scalar column which historical
writers retain without text conversion. Complete values and native type
predicates are recorded before its first rebuild and checked after the old
restart and before candidate writes. The existing public SQL/schema snapshot
also includes this table. Candidate-only fixtures separately check mixed values,
large integers, integral Floats, signed zero and decimal-scale exactness through
rebuild and restart. Their specified mutations are reversed only after full
post-restart assertions, before the original final snapshot comparison. These
public checks complement the literal historical binary frames and native
bit-level tests; JSON alone does not prove every Float payload.

## What each matrix job proves

The `upgrade-release-before-catalog-identities-2026-11-23` pin identifies
`cece8f501cfb407b371358a9d37a5b87238df241`, the published version 2 native
catalog writer. Version 3 adds logical table identities and the transactional
definition revision. Readers retain support for versions 1 and 2; saving
rewrites their missing introduced columns before publishing a current root.
The existing legacy declarations remain in `schema.json` for older readers.

The `upgrade-release-before-catalog-digest-epochs-2026-11-24` pin identifies
`7291cafe259ade45e0b8052043940e4ca895298e`, the published version 3 writer.
Version 4 derives the declaration epoch from authoritative catalog rows, ignoring
physical topology and advisory statistics. The root carries a cached epoch;
loading recomputes it after catalog WAL replay. Frontend declarations stored in
ordinary relations, such as SQL views, retain their transactional catalog epoch.
This avoids a second catalog WAL solely for invalidation on ordinary native DDL.
Versions 1–3 remain readable; older readers can use the complete legacy export.

Small accepted catalog changes retain their ordinary SAFE base plus WAL.
Physical checkpoints seal outstanding catalog WALs before compacting the
tenant's transaction decision log. Native regression cases check cold loading
before and after that compaction, together with unchanged user row values.

The predecessor binary creates the complete fixture and supplies two oracles:

- an exact snapshot of every public table's stable schema metadata and every
  stored value;
- results from a public SQL workload, including repeated grouping, aggregate
  ordering, expression group keys, correlated equality/range lookups and
  windows with opposing order directions.

The same SQL workload runs on the predecessor, after a predecessor restart,
after opening the data with the candidate, after cold and warm source-table
updates, and after a candidate restart. Each execution must return the declared
result and the candidate's unchanged executions must equal the predecessor's
saved query oracle. The updates are restored before the full data snapshot is
compared.

Queries which can create adaptive caches run repeatedly. This is deliberate:
the workload must cross normal admission thresholds through public SQL rather
than constructing, naming or asserting an internal helper. Tests must not
inspect hidden schemas, column names, cache families or `EXPLAIN` operator
names. Coverage comes from realistic query breadth and lifecycle depth; an
implementation remains free to migrate, discard, rename or stop producing a
cache as long as public results remain correct.

The candidate additionally executes equivalent derived-table alias variants
against those same query results, including repeated aliases across grouping
barriers and grouped window totals. These extra checks run before candidate
DML, after cold/warm mutations, and after restart. A predecessor may itself
contain the alias-shadowing regression; its unchanged, distinctly aliased SQL
still supplies the oracle. The original old/new query comparisons remain
mandatory alongside the candidate's equivalent variants.

Engine format versions, cache names and cache layouts are a black box to this
test. It never edits the implementation to synthesize a layout change or checks
for a particular version string. The candidate first executes the public queries
on the predecessor's untouched persisted data, before any candidate DML. A
separate cold process then tests mutations before the first query.

After the predecessor's data and specified DML have passed their complete
oracles, a candidate-only date fixture checks the current writer. Complete rows
include adjacent nanoseconds, NULL and a negative epoch. The candidate rebuilds
that table, restarts and checks every value before dropping only that fixture.
The original post-DML snapshot comparison still runs unchanged afterwards.

A crash, query error or result mismatch fails the upgrade. Successful migration
or reconstruction is judged by the same public results and complete public-data
snapshot, not by the implementation mechanism. Coverage is limited to the
workloads exercised here; add result-sensitive queries for new cache shapes.

When a new persisted or partly persistent optimization is introduced, extend
the public fixture and query workload with a result-sensitive shape that can
exercise it naturally. The SQL must run on every pinned predecessor as well as
the candidate. If syntax itself cannot be understood by a supported pin, add a
versioned public workload format rather than weakening an existing pin.

For local validation, create a disposable workspace containing built `base/`
and `candidate/` trees, then run:

```sh
GITHUB_WORKSPACE="$PWD" bash candidate/tests/storage/persistence/upgrade-run.sh
```

Optional `UPGRADE_API_PORT` and `UPGRADE_MYSQL_PORT` values select isolated
ports. Full-suite validation remains a CI responsibility.
