<!-- Copyright (C) 2026 Carl-Philip Hänsch -->
# Upgrade compatibility contract

## Joint owned namespace and nullable append decisions

Ordinary nullable prefix appends may join unrelated private CREATE operations
in the existing V22 decision and unrelated whole-table retirements in an already
recognized V23 owned/name decision. Native table names and UUIDs must be disjoint
between append and retirement endpoints. The actual surviving constructor list
and canonical projected name/key program supply the existing format proof.
Bare DROP plus append without that proof remains unsupported; realized/generated
append profiles retain their earlier boundaries.

Admission validates a prospective immutable declaration history before effects.
A later DROP cannot erase its sole supporting name action. Constructor discard
validates the candidate surviving directory before retiring storage; a real
savepoint removes dependent append history with that constructor. The drained
decision repeats validation. No reader domain or encoding changes: recovery
installs accepted private tables, applies append headers to exact existing
physical generations, replays ordered native actions, then retires old tables
before publishing the one namespace cut.

`joint-owned-nullable-append.yaml` covers copied replacements, checked typed
rows, unrelated progress, observers, rollback, savepoints, supported V22/V23
compositions, refusal of unsupported compositions and accepted/unaccepted
crash recovery. Native controls also exercise prospective name loss and the
actual partial constructor-discard rejection without changing selected inputs.

## Nullable historical prefixes and checked writes

New ordinary nullable appends capture their actual main/delta generation extents
through the existing `catalog-v19/` historical-prefix owner. Their historical
value is genuine NULL; no future DEFAULT is invented, and no row scan or backfill
is performed. The existing checked INSERT/UPDATE producer consumes the complete
immutable input in the original transaction. Its normal row WAL records explicit
later values, including those written before the append decision commits.

Fresh-endpoint admission, retained raw-callback exclusion and the original
savepoint/statement Undo owners remain in effect. Earlier V16 records retain
their original read-only pending profile; no legacy record is upgraded by
inference. Required V19 fields and all old journal format gates are unchanged.
`nullable-column-checked-writes.yaml` covers nested transaction depth, correlated
updates, NULL/missing scalar inputs, metadata without defaults, rollback,
savepoints, failed statements, future inserts and accepted/unaccepted recovery.

## Historical generated-ID column appends

The required `catalog-v10/v31/` domain composes a generated-ID append with the
same original transaction's realized row journals, selected allocator epoch and
existing ordered declaration actions, including V30 CHECK replacement. The
append records the new column's configured positive origin. It does not replace
the table allocator's authentic Start or Issued provenance. The new operation
requires a proven unused native allocator and no existing identity column;
unknown and previously issued predecessors are rejected before publication.

A native scan reserves one typed range for the visible historical rows. Finite
per-shard offsets assign distinct values through the existing realized column
initializer. The header and private allocator branch share one amendment and
savepoint history. Recovery replays stored values and the accepted epoch; it
never reruns a generator or reserves a second range.

All earlier journal domains reject the new `generated_ids` field, including an
explicit null spelling. Checkpoints use version 2 of the required column-name
binding with the configured origin, so an older reader also fails closed after
journal retirement. Ordinary and renamed legacy columns keep their previous
encodings. `identity-column-append.yaml` covers historical rows, tombstones,
original row work, rollback, savepoints, overflow, signed exhaustion, mixed CHECK
replacement, checkpoint recovery and inherited seed reflection. These source
controls require matching-native runtime qualification before a release claim.

## Pending foreign-key enforcement state

The `catalog-v10/v29/` domain records the final enabled and trusted state of
foreign keys added by the same original transaction. A disabled foreign key
retains its declaration, endpoint dependencies and metadata; it installs no
enforcement programs. Disabling clears historical trust. Reenabling without
validation preserves the untrusted state. CHECK declarations retain their
existing requirement to be enabled and validated at commit.

V29 composes the existing ordered declaration, column-retirement and allocator
actions in one native decision. Earlier journal domains reject the enforcement
field, including an explicit false spelling. The retained required journal
envelope survives checkpoint compaction and storage moves. A disabled schema
descriptor also encodes its mandatory update-mode field as the closed
`disabled-v1/0`, `disabled-v1/1` or `disabled-v1/2` discriminator. Historical
numeric readers therefore reject standalone schema imports as well. Enabled
legacy descriptors keep their existing encoding.

`unchecked-foreign-after-rows.yaml`, `disabled-foreign-after-rows.yaml` and
`pending-foreign-state.yaml` cover original transaction row work, prospective
enforcement, independent trust and enabled state, rollback, savepoints,
dependency retention, crash recovery and checkpoint metadata. The native
compatibility tests cover malformed descriptors and strict journal domains.
Changing the state of an already committed foreign key remains outside the
pending-declaration API's admitted profile.

## Candidate row-initialized column appends

The proposed `catalog-v21/` domain carries ordinary column appends whose
historical values were realized by the original transaction's native row WAL.
The recipe retains inert future default data and optional exclusive property
claims. It never retains or re-executes the initializer callback. Versions
1–20 reject the new fields, including explicit null spellings; their existing
constant initialization and declaration domains remain unchanged.

One existing native statement undo boundary spans the complete ADD batch.
The final private declaration follows completion of the existing parallel scan
workers. Rollback and savepoints restore the same transaction's row and catalog
suffix. Unaccepted wider WAL rows are handled by the existing hidden-row replay
and original transaction decision, without requiring publication of their
unfinished column declaration.

`column-row-initialization.yaml` supplies positive original-transaction,
exact-value, generator-failure, highwater, SAFE/LOGGED crash and restart controls.
Unordered property-removal composition remains a positive noncritical feature
case; it is rejected before effects in both orders. This proposal requires
independent source review and runtime qualification before publication.

The current source composition retains physical WAL pins and predecessor
retirement dependencies from the native transaction owner. Initializer row
replacements copy existing identity values explicitly and do not reserve new
identities; only later ordinary INSERT preparation advances the allocator.
The focused controls include unchanged identity observations, restart and a
pending original row carried through two rebuild generations before ADD.
These controls remain unexecuted until matching-native qualification.

The SQL slice binds closed UUID generators in SCM; statement-clock and
identity generators are separate declaration contracts. Actual-Tx nested
mutation/declaration calls retain ordinary exclusion. Arbitrary administrative
SCM initializers which deliberately invoke nil-Tx temporary-column DDL are
not qualified: that existing path can wait on the retained DDL lease and has
no original-call parentage. This proposal adds no ambient ownership inference.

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
  windows with opposing order directions, and native calendar values with
  constant/varying whole seconds, NULLs, duplicate grouping, comparisons,
  indexed gathers and ordered pages.

The same SQL workload runs on the predecessor, after a predecessor restart,
after opening the data with the candidate, after cold and warm source-table
updates, and after a candidate restart. Each execution must return the declared
result and the candidate's unchanged executions must equal the predecessor's
saved query oracle. The updates are restored before the full data snapshot is
compared.

Calendar snapshots use public `DATE_FORMAT` expressions for DATE, DATETIME and
TIMESTAMP rather than a predecessor's integer or text wire carrier. The same
canonical expressions run on both writers and readers. These fixtures contain
whole seconds understood by every pin; they do not assert fractional precision
that an old writer could never produce.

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


## Table allocator provenance

The native table allocator now persists a version 1 `allocator` schema member
and checksummed `allocator-v1` database-authority WAL records. The state binds
the table UUID, actual configured start, known/unknown issued state, highwater
as monotone UUID-bound facts. No second counter infers issue order.
SAFE reservations are flushed before acknowledgement;
LOGGED retains process-crash durability. Unused accepted intervals survive row
rollback and savepoint rewind. MEMORY and SLOPPY keep their existing durability
contracts. Checkpoint and storage MOVE preserve the same authority records.

Historical `Auto_increment` fields remain readable. They prove only a
highwater, not the original start or whether that start has been issued. The
reader does not assign a guessed seed. Native `table_id_state` exposes unknown
facts explicitly; TSQL `IDENT_CURRENT` reports unsupported provenance rather
than confusing it with SQL NULL for a missing or inaccessible object. A later
real reservation can establish its actual current value without claiming the
unknown historical start. New constructors persist their real start.

This is a new writer format; older binaries are not supported writers of data
containing the new allocator authority. The UUID-bound cluster allocator uses
the distinct `cluster.table_ids` operation with explicit request/reply version
2. The previous `cluster.reserve_ids` operation is no longer registered, so an
older unversioned request cannot be mistaken for a version marker. Within the
new protocol, an empty identity is accepted only for an actual UUID-less,
provenance-free predecessor table and only for reservation. Its response has
an explicitly empty provenance payload and preserves the old highwater-only
allocation contract; it cannot reserve against a UUID-backed replacement or
support the new current-value observation. The historical row/WAL readers
remain unchanged. Independent noncluster replication writers retain
their existing highwater merge; this does not establish a global current-value
owner, so the new observation API rejects that scope explicitly.
`table-id-allocator.yaml` supplies current-writer value, rollback, crash, checkpoint and name-reuse controls; predecessor-writer
provenance coverage remains a separate qualification obligation.

### Realized ADD with original creation and bound names

The current candidate writes realized historical initializers in the strict
`catalog-v10/v24/` envelope. Its explicit submagic makes the qualified V23
predecessor reject a new uncheckpointed decision in both authority-first load
and participant-first enrollment verification; it cannot treat that decision
as an unrelated transaction identifier. The earlier standalone V21 envelope
remains readable with its original tables-free profile. V1–V20 and V22/V23
retain their existing domains, including rejection of the new initializer
fields even when explicitly null.

V24 requires a realized-row append and reuses the sole original decision,
ordered declarations, actual created-generation proof and participant recovery
owner. Created tables and stable name bindings are optional; table retirement
and unordered FK/property streams are excluded. The new compound full-value
controls create a real second table and primary key before initializing a
nonempty existing table, retain exact captured UUIDs through original own-row
versions, commit/rollback/savepoint and real restarts, and verify fresh physical
binding when a retired visible column spelling is reused. A real third-row
factory exception must unwind the whole ADD batch while preserving an earlier
private created generation and committable row prefix. No qualifier here
substitutes a plan or journal-shape oracle for public values.

Qualification of old-reader refusal before checkpoint and interrupted accepted
compound decisions remains the matching-binary runner's responsibility; this
source candidate does not claim execution or crash evidence until recorded.


## SQL declaration identity predecessor

Before publishing the new normal SQL declaration writer, pin the already public
`0b7f4bfd4794241faebc377c1ca51b57b4205e15` writer with the immutable annotated
`upgrade-release-before-sql-permission-declarations-2026-12-01` checkpoint. Never
move or reuse this pin. The ordinary universal predecessor matrix remains
mandatory and unchanged. An additional pinned SQL-source profile is required
because its table/cache fixture does not create persisted source.Parameters
or system.views declarations. It cannot be substituted by a same-version
restart or a candidate-generated imitation of the OLD bytes.

The language-owned module envelope is the strict eight-field
`(__tsql_object_declaration "2" "definition_id" UUID "display_reference"
(allocatorTableUUID originalSlotDatabase exactKeyString) "parameters" inner)`
contract. All genuine older bare procedure parameters, numeric procedure-v1
envelopes and FN/TF/IF signatures retain their permanent reader domains. The
ordinary SAFE view relation adds definition_id, display_allocator,
display_database and display_key; genuine old five-field rows remain readable
without read-side identity minting. Unknown or partial new envelopes refuse;
no legacy source or row shape is used to infer authority.

The additional profile records all ten OLD numeric IDs and full typed results,
restarts OLD, opens the same data with the candidate before any mutation, then
uses the actual original-transaction production adopters. ALTER and a candidate
restart must retain each adopted UUID, original display reference and OLD ID
while returning all changed full values. This source proposal has not run; its
CI job must actually qualify the transition before reader/writer readiness is
claimed. Older-reader refusal and interrupted/distributed recovery retain their
separate qualification obligations.

## Quote-safe helper identity predecessor

The immutable `upgrade-release-before-quote-safe-cache-identities-2026-12-01`
pin retains public writer `b14b59dfe993c582ab114777929f9a22d54556ca`
before flat semantic-alias collection and quote-data preservation change the
normal form for aggregate, group/range carrier and ordered-column names.
The new name roots separate older warm helpers; no old helper or permanent
native format reader is deleted. The existing public grouping, correlated
range and opposing-window workload must still run on untouched predecessor
data before candidate mutation and restart. The focused old-reference cache
coexistence control is additional result evidence, not an old-binary upgrade.
