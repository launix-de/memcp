/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "fmt"
import "maps"
import "math"
import "sort"
import "sync"
import "time"
import "errors"
import "slices"
import "unsafe"
import "context"
import "strconv"
import "strings"
import "math/bits"
import "sync/atomic"
import "math/rand/v2"
import "unicode/utf8"
import "encoding/json"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"
import "github.com/launix-de/go-mysqlstack/sqldb"

// TagTable is the custom Scmer tag for *table pointers.
const TagTable = 101

// NewTableScmer wraps a *table into a Scmer with TagTable.
func NewTableScmer(t *table) scm.Scmer {
	return scm.NewCustom(TagTable, unsafe.Pointer(t))
}

// TableFromScmer extracts a *table from a TagTable Scmer.
func TableFromScmer(s scm.Scmer) *table {
	if !s.IsCustom(TagTable) {
		if source, ok := s.Any().(*remoteShardObject); ok && source.source != nil {
			return source.source
		}
	}
	if s.IsNil() {
		panic("table does not exist")
	}
	return (*table)(s.Custom(TagTable))
}

type dataset []scm.Scmer

// columnPlannerStatistics is an immutable rebuild-generation snapshot. The
// pointer is published atomically so query compilation never needs shard locks.
type columnPlannerStatistics struct {
	KeyFrequency      *keyFrequencyStatistics
	Confidence        float64
	Source            string
	NullCount         uint64
	NullFraction      float64
	AverageValueBytes float64
	MinEstimate       scm.Scmer
	MaxEstimate       scm.Scmer
}

// atomicPlannerRowEstimate persists the last rebuild estimate while retaining
// lock-free access. Its JSON methods use atomic operations too, so concurrent
// schema persistence cannot race query compilation.
type atomicPlannerRowEstimate struct {
	value   atomic.Uint64
	present atomic.Bool
}

func (estimate *atomicPlannerRowEstimate) MarshalJSON() ([]byte, error) {
	return json.Marshal(estimate.value.Load())
}

func (estimate *atomicPlannerRowEstimate) UnmarshalJSON(data []byte) error {
	var value uint64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	estimate.value.Store(value)
	estimate.present.Store(true)
	return nil
}

type column struct {
	Name string
	// Name is the immutable physical key used by rows, WAL, indexes and files.
	// A logical rename changes only this immutable declaration projection.
	visibleName string
	Typ         string
	// EnumValues is immutable declaration metadata; existing JSON schemas omit it.
	EnumValues         []string                  `json:",omitempty"`
	Typdimensions      []int                     // type dimensions for DECIMAL(10,3) and VARCHAR(5)
	ComputorDefinition *computedColumnDefinition `json:"computor_definition,omitempty"`
	Computor           scm.Scmer                 `json:"-"`          // TODO: marshaljson -> serialize
	ComputorInputCols  []string                  `json:",omitempty"` // input cols for computor (persisted in schema)
	// Ordinary computed-column identity consists of its value recipe and source
	// dependencies. Preparation filters are invocation-local, not that identity.
	// Preparation hints are not stored. Ordered columns retain their separate OrcFilter.
	// ComputorDependencies contains logical schema/table pairs, never topology IDs.
	ComputorDependencies     []string           `json:",omitempty"`
	storedLookup             atomic.Bool        // runtime evidence of a registered same-database source dependency
	lookupRecovery           map[uuid.UUID]bool // immutable, allocated only for dependencies with committed WAL
	partitioningRangeTraffic atomic.Int64       // advisory ordered/range demand, sampled once per operator setup
	partitioningTraffic      atomic.Int64       // runtime query/UNIQUE routing hints; never persisted
	PartitioningScore        int                // count this up to increase the chance of partitioning for this column
	AutoIncrement            bool
	generatedIDs             *columnIDGeneration
	Default                  scm.Scmer
	DefaultExpression        string
	// Deferred declarations require the owning frontend to supply invocation data.
	// Storage retains only the opaque source; it never executes frontend syntax.
	DefaultDeferred bool `json:",omitempty"`
	// Optional declaration label; owned and published with the existing default.
	DefaultName           string                         `json:"default_name,omitempty"`
	InitialValue          scm.Scmer                      `json:"initial_value,omitempty"`
	InitialValues         map[string]columnInitialExtent `json:"initial_values,omitempty"`
	OnUpdate              scm.Scmer
	AllowNull             bool
	IsTemp                bool // cache-owned storage; computed recipes remain table metadata
	cacheOwner            *table
	cachePayloadEmpty     atomic.Bool
	Collation             string
	Comment               string
	DeclarationProperties columnDeclarationProperties `json:"declaration_properties,omitempty"`
	sanitizer             func(scm.Scmer) scm.Scmer
	recoverPersisted      func(scm.Scmer) scm.Scmer
	lastAccessed          int64 // atomic; UnixNano timestamp for CacheManager LRU (lock-free via sync/atomic)
	cacheUsers            int64 // atomic; -1 while/after CacheManager eviction, otherwise active trigger users
	RuntimeOnly           bool  `json:"-"` // physical workspace definition, not persistent schema

	// Statistics — updated at rebuild time, O(1) access for query planning.
	// DistinctEstimate is the sum of per-shard DistinctCount() (upper bound).
	// RowEstimate is the table-wide CountEstimate() at last rebuild.
	DistinctEstimate uint64                                  `json:"-"`
	RowEstimate      uint64                                  `json:"-"`
	PlannerStats     atomic.Pointer[columnPlannerStatistics] `json:"-"`

	// ORC fields — non-empty OrcSortCols signals this is an ordered-reduce computed column.
	// The column value is produced by a scan_order pass rather than per-row computation.
	OrcSortCols       []string  `json:",omitempty"` // ORDER BY column names (partition cols first, then order cols)
	OrcSortDirs       []bool    `json:",omitempty"` // false=ASC, true=DESC, one per OrcSortCol
	OrcPartitionCount int       `json:",omitempty"` // number of leading OrcSortCols that form the window partition
	OrcFilterCols     []string  `json:",omitempty"` // rows admitted to the ordered reduction before window evaluation
	OrcFilterFn       scm.Scmer // predicate over OrcFilterCols; nil means every row
	OrcMapCols        []string  `json:",omitempty"` // additional input columns passed to OrcMapReduceFn
	OrcMapReduceFn    scm.Scmer // (lambda (acc $set mapcols...) ...) — accumulates and writes via $set
	OrcReduceInit     scm.Scmer // initial accumulator value (neutral element)
}

// Only the generations admitted during recovery may contain stale values.
// A later rebuild creates new UUIDs and must retain the repaired values.
func (c *column) markLookupRecovery(shards []*storageShard) {
	for _, shard := range shards {
		if shard != nil {
			c.markLookupGeneration(shard)
		}
	}
}

func (c *column) markLookupGeneration(shard *storageShard) {
	if c.lookupRecovery == nil {
		c.lookupRecovery = make(map[uuid.UUID]bool)
	}
	c.lookupRecovery[shard.uuid] = true
	shard.home().catalog.markLookup(shard.uuid, c.Name)
}

func (c *column) hasDefault() bool {
	return !c.Default.IsNil() || c.DefaultExpression != ""
}

// Named defaults share the existing declaration namespace, not a second catalog.
// Callers own schemalock; this is DDL admission only, never an execution check.
func (t *table) hasColumnCheckDeclarationName(name string, excluded *column, excludedChecks ...*checkDeclaration) bool {
	for _, c := range t.Columns {
		if c != excluded && c.DefaultName != "" && strings.EqualFold(c.DefaultName, name) {
			return true
		}
	}
	for _, check := range t.Checks {
		if check != nil && slices.Contains(excludedChecks, check) {
			continue
		}
		if strings.EqualFold(check.Id, name) {
			return true
		}
	}
	return false
}

func (t *table) hasNonForeignDeclarationName(name string, excluded *column, includeKeyIDs bool, excludedChecks ...*checkDeclaration) bool {
	if t.hasColumnCheckDeclarationName(name, excluded, excludedChecks...) {
		return true
	}
	for _, key := range t.Unique {
		if (includeKeyIDs && strings.EqualFold(key.Id, name)) || (key.ConstraintName != "" && strings.EqualFold(key.ConstraintName, name)) {
			return true
		}
	}
	return false
}

func (t *table) hasDeclarationName(name string, excluded *column, includeKeyIDs bool, excludedChecks ...*checkDeclaration) bool {
	if t.hasNonForeignDeclarationName(name, excluded, includeKeyIDs, excludedChecks...) {
		return true
	}
	for _, key := range t.Foreign {
		if key.Tbl1 == t.Name && strings.EqualFold(key.Id, name) {
			return true
		}
	}
	return false
}

func (db *database) hasDeclarationNameLocked(name string, excluded *column, views *publicCatalogViews, excludedChecks ...*checkDeclaration) bool {
	for _, t := range db.tables.GetAll() {
		if views != nil {
			if _, dropped := views.dropped[t]; dropped {
				continue
			}
			if snapshot := views.tables[t]; snapshot != nil {
				// Only this original owner's immutable amendment cut replaces a
				// registered header. Other pending constructors still reserve
				// their names, even though SQL cannot see their generations.
				for _, c := range snapshot.metadata.columnNames.declarations {
					if c != excluded && c.DefaultName != "" && strings.EqualFold(c.DefaultName, name) {
						return true
					}
				}
				constraints := snapshot.nativeConstraints().Slice()
				for i := 0; i+1 < len(constraints); i += 2 {
					for _, declaration := range constraints[i+1].Slice() {
						var declared string
						switch constraints[i].String() {
						case "Unique":
							// Native index IDs remain table-local.
							declared = foreignMetadataValue(declaration, "constraint_name").String()
						case "Checks":
							declared = foreignMetadataValue(declaration, "Id").String()
						case "ForeignKeys":
							if foreignMetadataValue(declaration, "Role").String() == "referencing" {
								declared = foreignMetadataValue(declaration, "Id").String()
							}
						}
						if declared != "" && strings.EqualFold(declared, name) {
							return true
						}
					}
				}
				continue
			}
		}
		if t.hasDeclarationName(name, excluded, false, excludedChecks...) {
			return true
		}
	}
	return false
}

func (c *column) defaultValue() scm.Scmer {
	if c.DefaultDeferred {
		panic("deferred default requires an explicit frontend value: " + c.Name)
	}
	if strings.EqualFold(c.DefaultExpression, "CURRENT_TIMESTAMP") {
		return scm.NewDate(time.Now().Unix())
	}
	expression := strings.ToUpper(c.DefaultExpression)
	binary, swap := false, false
	if parameters, ok := strings.CutPrefix(expression, "UUID_TO_BIN("); ok {
		parameters, closed := strings.CutSuffix(parameters, ")")
		generator, flag, separated := strings.Cut(parameters, "(),")
		if !closed || !separated || flag != "0" && flag != "1" {
			panic("unsupported default expression: " + c.DefaultExpression)
		}
		expression, binary, swap = generator, true, flag == "1"
	}
	version := 0
	switch expression {
	case "UUID", "UUID_V1":
		version = 1
	case "UUID_V4", "UUIDV4", "GEN_RANDOM_UUID", "UUID_GENERATE_V4", "NEWID":
		version = 4
	case "UUID_V7", "UUIDV7":
		version = 7
	}
	if version != 0 {
		value := scm.GenerateUUID(version)
		if binary {
			return scm.UUIDToBinary(value, swap)
		}
		return value
	}
	if c.DefaultExpression != "" {
		panic("unsupported default expression: " + c.DefaultExpression)
	}
	return c.Default
}

// OrcFirstSortCol returns the first sort column name.
func (c *column) OrcFirstSortCol() string {
	return c.OrcSortCols[0]
}

// OrcFirstSortDesc returns true if the first sort direction is DESC.
func (c *column) OrcFirstSortDesc() bool {
	return len(c.OrcSortDirs) > 0 && c.OrcSortDirs[0]
}

// PersistencyMode controls the durability and persistence behaviour of a table.
//
// DATA SAFETY CONTRACT — each mode's guarantees and risks:
//
//	Safe (default):
//	  Full durability including power-outage protection. Every committed write
//	  is recorded in a WAL and the log is fsync'd to disk at transaction end.
//	  On the next startup the WAL is replayed; no committed write is ever lost,
//	  even if power is cut mid-write.
//	  Use for all production tables that must survive crashes AND power outages.
//
//	Logged:
//	  Process-crash durability. The WAL is written but NOT fsync'd — the OS
//	  page cache may buffer the write. Data is safe against a process crash or
//	  clean shutdown, but a sudden power loss before the OS flushes the buffer
//	  can lose the last uncommitted WAL tail.
//	  Use when crash safety matters but the extra fsync latency of Safe is
//	  unacceptable and hardware power protection (UPS, battery-backed RAID) is
//	  provided externally.
//
//	Sloppy:
//	  Data is stored on disk as compressed columnar files, but there is NO
//	  write-ahead log. In-memory deltas (inserts/deletes since the last
//	  rebuild/flush) are LOST on unclean shutdown. Only the data that has
//	  been flushed via rebuild() to the main columnar storage is durable.
//	  Use only for data that can be reconstructed or where some loss is
//	  acceptable (e.g. caches, staging tables).
//
//	Memory:
//	  Non-persistent. ALL data is held in RAM only and is LOST on any
//	  shutdown or restart. The schema is persisted synchronously. A closed
//	  oninit callback is part of that schema and repopulates the empty data on
//	  the first idempotent createtable guard after restart.
//	  ⚠️  ALTER TABLE … ENGINE=memory on a persisted table PERMANENTLY
//	  DELETES all on-disk files with no possibility of recovery.
//	  Never use for production data that must survive a restart.
//
//	Cache:
//	  Reconstructible RAM-only data managed by the global cache manager. Hidden
//	  query-helper tables use buffered schema creation: creation returns without
//	  schema I/O, and the table definition plus its closed oninit callback joins
//	  the next complete schema save or rebuild. On restart, the first idempotent
//	  createtable guard runs that callback before exposing the empty generation.
//
// ENGINE TRANSITION DATA SAFETY:
//   - persisted (Safe/Logged/Sloppy) → Memory:  IRREVERSIBLE disk deletion.
//     All column files and logs are removed immediately. Ensure data is
//     backed up or no longer needed before issuing ALTER TABLE ENGINE=memory.
//   - Safe/Logged → Sloppy:  WAL is closed and deleted. Future writes lose
//     crash/power-outage safety going forward.
//   - Memory → persisted:  Safe — current in-RAM data is serialised to disk.
//   - Sloppy → Safe:  WAL opened with fsync; future writes are fully durable.
//   - Sloppy → Logged:  WAL opened without fsync; future writes survive crashes.
//
// CLEANUP RULES (must not be violated):
//   - shardCleanup() (LRU eviction) MUST NEVER delete persistent data.
//     It only releases in-memory representations; disk files remain intact.
//   - RemoveFromDisk() is ONLY called from DropTable (explicit user DDL) or
//     from transitionShardEngine when moving to Memory (explicit ALTER TABLE).
//   - Trigger callbacks registered via AfterDropTable MUST NOT delete data
//     in unrelated tables, except through explicitly declared CASCADE foreign
//     key policies.
type PersistencyMode uint8

const (
	Safe   PersistencyMode = 0
	Logged                 = 1
	Sloppy                 = 3
	Memory                 = 2
	Cache  PersistencyMode = 4
)

// parsePersistencyMode converts an engine name string to a PersistencyMode.
func parsePersistencyMode(engine string) PersistencyMode {
	switch engine {
	case "memory":
		return Memory
	case "cache":
		return Cache
	case "sloppy":
		return Sloppy
	case "logged":
		return Logged
	case "safe":
		return Safe
	default:
		panic("unknown engine: " + engine)
	}
}

type ShardMode int

const (
	ShardModeFree      ShardMode = 0 // use Shards (unpartitioned)
	ShardModePartition ShardMode = 1 // use PShards (partitioned)
)

// tableShardTopology is immutable after publication. Readers load one pointer
// and can inspect the complete authoritative topology without taking t.mu.
type tablePartitionRouting struct{ _ byte }

type tableShardTopology struct {
	dropped    bool // terminal logical table; never a rebuild successor
	routing    *tablePartitionRouting
	mode       ShardMode
	shards     []*storageShard
	dimensions []shardDimension

	// Operations and transactions drain independently. A rebuild request may be
	// running inside the transaction that touched the retiring generation, so it
	// can wait for operations but must defer physical cleanup until transactions
	// finish after the request returns.
	operations         atomic.Int64
	transactions       atomic.Int64
	retired            atomic.Bool
	operationsDrained  chan struct{}
	drained            chan struct{}
	previousDrained    <-chan struct{}
	operationDrainOnce sync.Once
	drainOnce          sync.Once
	// Flat completion proofs, never references to earlier payload directories.
	retirementDependencies []<-chan struct{}
}

// tableSchemaTopology is the immutable storage generation written to
// schema.json. It is separate from tableShardTopology because a durable
// rebuild must publish the successor UUIDs to disk before making that
// generation authoritative for live readers and writers.
type tableSchemaTopology struct {
	forwards   map[string]string // immutable UUID successor topology; no permissions
	mode       ShardMode
	shards     []*storageShard
	dimensions []shardDimension
}

func (topology *tableShardTopology) acquireOperation() bool {
	topology.operations.Add(1)
	if topology.retired.Load() {
		topology.releaseOperation()
		return false
	}
	return true
}

func (topology *tableShardTopology) pinTransaction() {
	topology.transactions.Add(1)
}

func (topology *tableShardTopology) releaseOperation() {
	if topology.operations.Add(-1) == 0 && topology.retired.Load() {
		topology.closeDrains()
	}
}

func (topology *tableShardTopology) releaseTransaction() {
	if topology.transactions.Add(-1) == 0 && topology.retired.Load() {
		topology.closeDrains()
	}
}

func (topology *tableShardTopology) closeDrains() {
	if topology.operations.Load() == 0 {
		topology.operationDrainOnce.Do(func() { close(topology.operationsDrained) })
		if topology.transactions.Load() == 0 {
			topology.drainOnce.Do(func() {
				// A publication can retain shards from older generations. Its
				// retirement proof includes those readers, even after a retained
				// shard's generation pointer advances to this newer publication.
				if previous := topology.previousDrained; previous != nil {
					select {
					case <-previous:
					default:
						go func() { <-previous; close(topology.drained) }()
						return
					}
				}
				close(topology.drained)
			})
		}
	}
}

// A terminal table retains only operations admitted through a published
// predecessor. A closed operation drain can never be reopened by a stale input.
func (terminal *tableShardTopology) retainsScan(pin *tableShardTopology) bool {
	if terminal == nil || !terminal.dropped || pin == nil || pin.drained == nil {
		return false
	}
	select {
	case <-pin.operationsDrained:
		return false
	default:
		return terminal.previousDrained == pin.drained || slices.Contains(terminal.retirementDependencies, (<-chan struct{})(pin.drained))
	}
}

func (topology *tableShardTopology) retire() <-chan struct{} {
	topology.retired.Store(true)
	topology.closeDrains()
	return topology.drained
}

type repartitionSourceSet struct {
	shards []*storageShard
	set    map[*storageShard]struct{}
}

type translatedRecid struct {
	pshardIdx int
	newRecid  uint32
	inDelta   bool
}

type pendingSourceDelete struct {
	oldShard *storageShard
	oldRecid uint32
}

type tableStatisticsSnapshot struct {
	rowCount  int64
	sizeBytes int64
}

func (m *ShardMode) MarshalJSON() ([]byte, error) {
	if *m == ShardModePartition {
		return []byte("\"partition\""), nil
	}
	return []byte("\"freeshard\""), nil
}

func (m *ShardMode) UnmarshalJSON(data []byte) error {
	var str string
	err := json.Unmarshal(data, &str)
	if err != nil {
		return err
	}
	if str == "partition" {
		*m = ShardModePartition
		return nil
	}
	if str == "freeshard" {
		*m = ShardModeFree
		return nil
	}
	return errors.New("unknown shard mode: " + str)
}

type uniqueKey struct {
	Id               string
	Cols             []string
	ConstraintName   string `json:"constraint_name,omitempty"`
	NullsNotDistinct bool   `json:"nulls_not_distinct,omitempty"`
}

// matchesName resolves a declaration name without changing the native key ID.
func (key uniqueKey) matchesName(name string) bool {
	return strings.EqualFold(key.Id, name) || (key.ConstraintName != "" && strings.EqualFold(key.ConstraintName, name))
}

// validateUniqueConstraintNames rejects ambiguous public aliases before DDL
// publication. Unnamed legacy keys retain their existing ID behavior.
func validateUniqueConstraintNames(keys []uniqueKey) {
	for i, key := range keys {
		if key.ConstraintName == "" {
			continue
		}
		for j, other := range keys {
			if i != j && other.matchesName(key.ConstraintName) {
				panic("duplicate key declaration name: " + key.ConstraintName)
			}
		}
	}
}

type uniqueValidationRow struct {
	shard *storageShard
	recid uint32
	key   []scm.Scmer
}
type foreignKeyMode uint8

const (
	RESTRICT foreignKeyMode = 0
	CASCADE                 = 1
	SETNULL                 = 2
)

type foreignKey struct {
	scopedLifetime          *scopedForeignLifetime
	Id                      string
	Tbl1                    string
	Cols1                   []string
	Tbl2                    string
	Cols2                   []string
	Updatemode              foreignKeyMode
	Deletemode              foreignKeyMode
	Untrusted               bool `json:"Untrusted,omitempty"` // historical integrity has not been proven
	Disabled                bool `json:"Disabled,omitempty"`  // declaration/dependencies remain; generated enforcement is absent
	enforcementStatePresent bool // decoded field presence fences historical journal domains
	validationStatePresent  bool // decoded field presence fences historical journal domains
	payloadFootprint        uint // native allocation ownership only; never part of semantic equality or JSON
}

// hasDuplicateUniqueValues validates a proposed UNIQUE key against the current
// visible table snapshot. CREATE KEY calls this while holding an exclusive
// table lock, so collecting keys and probing the existing adaptive indexes are
// one atomic DDL observation. The key option determines whether NULL-containing
// tuples participate, matching the insert-time uniqueness contract.
func (t *table) hasDuplicateUniqueValues(cols []string, nullsNotDistinct bool, currentTx *TxContext) bool {
	columnInput := t.bindColumnInput(currentTx)
	shards := t.ActiveShards()
	accessSchema := newExactScanAccessSchema(cols)
	rows := make([]uniqueValidationRow, 0, t.CountEstimate())
	var readAccessBuffer [8]ReadAccess
	readAccesses := readAccessBuffer[:]
	if len(shards) > len(readAccesses) {
		readAccesses = make([]ReadAccess, len(shards))
	}
	readAccesses = readAccesses[:len(shards)]
	defer func() {
		for _, access := range readAccesses {
			access.Release()
		}
	}()

	for i, shard := range shards {
		if shard == nil {
			continue
		}
		// The later key-probe loop consumes the same prepared generations.
		readAccesses[i] = shard.GetRead(currentTx, false)
		shard = readAccesses[i].shard
		shards[i] = shard
		initializedColumns := shard.initializedColumnInput(columnInput)
		func() {
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			limit := shard.main_count + uint32(len(shard.deltaRows()))
			for recid := uint32(0); recid < limit; recid++ {
				visible := !shard.deletions.Get(uint(recid))
				if currentTx != nil && currentTx.Mode == TxACID {
					visible = currentTx.IsVisible(shard, recid)
				}
				if !visible {
					continue
				}
				key := make([]scm.Scmer, len(cols))
				hasNull := false
				for i, col := range cols {
					key[i] = shard.rowValueByRecidLocked(recid, col, currentTx, initializedColumns)
					if key[i].IsNil() {
						hasNull = true
					}
				}
				if !hasNull || nullsNotDistinct {
					rows = append(rows, uniqueValidationRow{shard: shard, recid: recid, key: key})
				}
			}
		}()
	}

	for _, row := range rows {
		for _, shard := range shards {
			if shard == nil {
				continue
			}
			access := exactScanAccess(accessSchema, row.key)
			access.columnInput = columnInput
			recid, present := shard.GetRecordidForUnique(access, currentTx, false, nil)
			if present && (shard != row.shard || recid != row.recid) {
				return true
			}
		}
	}
	return false
}

/*
unique keys:

	insert: check all columns of all unique keys (--> index scan!), if it is unique, deny insert
	update: check all columns of all unique keys (--> index scan!), if it is unique, deny deletion, deny insert
	delete: -

foreign keys:

	insert: I am tbl1 -> check all cols1 : do the values exist in tbl2.cols2? if not, deny insert
	update: I am tbl1 -> check all cols1 (new values): do the values exist in tbl2.cols2? if not, deny insert
	update: I am tbl2 -> check all cols2 (old values): do the values exist in tbl1.cols1? if so -> CASCADE an update in tbl1, SET NULL in tbl1 or RESTRICT
	delete: I am tbl2 -> check all cols2 (old values): do the values exist in tbl1.cols1? if so -> CASCADE a delete in tbl1, SET NULL in tbl1 or RESTRICT
*/
// atomicTableInitializer publishes one immutable closed callback. JSON loading
// initializes it before table publication; schema-owned legacy-cache repair may
// replace a nil definition while ordinary createtable guards read it.
type atomicTableInitializer struct {
	atomic.Pointer[scm.Scmer]
}

func (initializer *atomicTableInitializer) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		initializer.Store(nil)
		return nil
	}
	var value scm.Scmer
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	initializer.Store(&value)
	return nil
}

type table struct {
	forwardingDeletes     sync.Map // *recMapTarget, only while mirroring a delete to a ready successor
	retired               atomic.Bool
	scopedForeignLifetime atomic.Pointer[scopedForeignLifetime]
	// Published only when this table crosses its share of the node's shard RAM.
	shardRAMFull atomic.Bool
	// Query-local contribution reuse checks these atomics outside row loops.
	// Writers bracket complete DML/visibility/topology batches. Identity is
	// assigned once; revision and active-writer count need no catalog locks.
	contributionIdentity atomic.Uint64
	contributionRevision atomic.Uint64
	cacheDataRevision    atomic.Uint64 // logical mutation batches only; topology publication does not advance it
	contributionWriters  atomic.Int64
	// Native mutation overlays include retained/rebuilt generations. A cold
	// cache must not miss a decision whose DML predates its maintenance edges.
	pendingCacheMutations atomic.Int32

	// Immutable, bounded filter observations, published after complete scans.
	filterFeedback                 atomic.Pointer[tableFilterFeedback]
	schema                         *database
	Name                           string
	Columns                        []*column
	LogicalIndexes                 []logicalIndexDeclaration `json:"-"`
	Unique                         []uniqueKey               // unique keys
	Foreign                        []foreignKey              // foreign keys
	Checks                         []*checkDeclaration       `json:",omitempty"`
	Triggers                       []TriggerDescription      // triggers on this table
	triggerMemoryBytes             atomic.Uint64             // producer-owned container + optional finite FK program estimates
	statementTriggerEvents         atomic.Uint32             // event mask derived by the trigger declaration owner
	hasNonStatementTriggers        atomic.Bool
	synchronousRowMutationEvents   atomic.Uint32
	cascadingForeignMutationEvents atomic.Uint32
	checkMemoryBytes               atomic.Uint64
	hasCheckConstraints            atomic.Bool
	foreignMemoryBytes             atomic.Uint64                    // native Foreign container + producer-owned payload facts
	CreatorIncarnation             string                           `json:"creator_incarnation,omitempty"`
	CreatorNamespace               string                           `json:"creator_namespace,omitempty"`
	CatalogDecisionID              string                           `json:"catalog_decision,omitempty"`
	CreatorTxID                    string                           `json:"creator_tx,omitempty"`
	dropVersion                    atomic.Uint64                    // authoritative only at the shared catalog cut
	CatalogVersion                 catalogVersion                   `json:"catalog_version,omitempty"`
	creator                        atomic.Pointer[transactionState] `json:"-"`
	catalogDataEntered             atomic.Bool                      `json:"-"`
	RuntimeIdentity                string                           `json:"runtime_identity,omitempty"`
	transitionRelation             *nativeTransitionRelation        // runtime-owned result lifetime, never schema authority
	dataOwner                      *relationScope                   // explicitly independent private MEMORY data; native lifetime only
	relationLifetime               *relationScope                   // actual lexical MEMORY identity owner, including caller-owned query scratch
	mutationReadOnly               bool                             // immutable native result relation; only its owning scope may retire it
	ScopedSchema                   bool                             `json:"scoped_schema,omitempty"`
	Ephemeral                      bool                             `json:"ephemeral,omitempty"`
	PersistencyMode                PersistencyMode                  /* 0 = safe (default), 1 = sloppy, 2 = memory */
	relationInput                  bool                             // fresh caller-owned physical input, never a public schema generation
	OnInit                         atomicTableInitializer           `json:"oninit,omitempty"` // immutable closed callback, atomically published
	cacheUsers                     int64                            // atomic; -1 while/after CacheManager eviction, otherwise active trigger users
	// Immutable reverse dependency list, published by registration with CAS.
	// Eviction visits only these sources; it never scans the whole catalog.
	cacheTriggerSources atomic.Pointer[cacheTriggerSource]
	// Existing t.mu owns this runtime-only declaration admission count.
	triggerDeclarationReaders uint64
	triggerDeclarationWriter  *triggerDeclarationWriterLease
	RuntimeOnly               bool `json:"-"` // physical workspace definition, not persistent schema
	// Only a native global-cache constructor mints this immutable owner at
	// directory publication. Private inputs and restored legacy declarations
	// cannot acquire the cache exception from names or runtime_only options.
	runtimeCacheDatabase    *database
	runtimeCacheIncarnation string
	cacheTracksSourceRows   atomic.Bool
	cacheRowsInvalidated    atomic.Bool
	cacheRetirementPending  atomic.Bool
	// LOCK ORDER CONTRACT:
	//   1. db.schemalock
	//   2. t.ddlMu
	//   3. t.mu
	//   4. s.mu
	// Never upgrade while already holding a read lock, and never take a table
	// lock from inside a shard lock. Heavy rebuild/repartition work must
	// snapshot under the narrowest lock and then release it before scanning.
	//
	// t.mu protects table-local storage topology and long-lived maintenance
	// state: ShardMode, Shards/PShards, maintenanceKind and the dual-write
	// flags that coordinate table-level rebuild/repartition.
	mu               sync.Mutex
	insertRoute      atomic.Uint64 // rotating free-shard writer selection; runtime-only
	tableLockWriters atomic.Int64  // table-lock publication drains admitted UNIQUE batches
	// LOCK TABLES: variable-based lock that is cheap for scans to check but
	// expensive to acquire (drains shard readers first via waitTableLock).
	// Software contract:
	//   - tableLockOwner describes the WRITE owner; tableLockState and
	//     tableLockReadOwners describe concurrently granted READ locks.
	//   - tableLockNext/tableLockServe serialize LOCK TABLES acquisition FIFO per table,
	//     so many concurrent waiters (e.g. cron workers) do not stampede on unlock.
	//   - Regular scans/writes only consult waitTableLock; they never participate in
	//     the FIFO queue and are released together once the owner unlocks.
	//   - Mutations wait for tableLockState before taking a shard lock and recheck
	//     after taking it. They never wait for a table lock while holding a shard
	//     lock; cache snapshots hold their table READ lock while entering shards.
	//   - A UNIQUE batch admitted before publication finishes first. The lock
	//     owner drains tableLockWriters before executing its protected work.
	// tableLockState is read from every shard goroutine on
	// every scan; isolate them on their own cache line to prevent false sharing
	// with Auto_increment (written on every INSERT).
	tableLockMu         sync.Mutex                       // guards cond waits + acquisition
	tableLockOnce       sync.Once                        // lazy-inits tableLockCond
	tableLockCond       *sync.Cond                       // broadcast on unlock
	tableLockNext       uint64                           // next FIFO ticket for LOCK TABLES acquisition
	tableLockServe      uint64                           // currently served FIFO ticket
	tableLockOwner      atomic.Pointer[scm.SessionState] // non-nil for a WRITE lock
	tableLockState      atomic.Int64                     // 0 = unlocked, -1 = WRITE, positive = READ count
	tableLockReadOwners map[*scm.SessionState]uint32     // guarded by tableLockMu
	_                   [32]byte                         // separate table locks from insert traffic
	Allocator           *tableAllocatorState             `json:"allocator,omitempty"` // immutable imported header, never a guessed legacy seed
	allocator           atomic.Pointer[tableAllocatorState]
	allocatorRecovery   atomic.Bool
	Auto_increment      uint64 // atomic runtime accesses; next generated ID is this value plus one
	Collation           string
	Charset             string
	Comment             string

	// index column frequency: used to sort equality columns by frequency
	// so that the most-queried columns come first, maximizing prefix overlap.
	colFreq   map[string]int64
	colFreqMu sync.Mutex
	// mutationMu serializes concurrent mutation scan statements (e.g. UPDATE with
	// $update callbacks) on this table. Ownership is tracked per goroutine to
	// allow reentrant scans within the same call stack.
	mutationMu     sync.Mutex
	mutationOwnMu  sync.Mutex
	mutationOwners map[uint64]uint32

	// orcMu serializes ORC recomputes: only one full scan_order pass at a time per table.
	orcMu          sync.Mutex
	orcRecomputing int32 // atomic: >0 means an ORC recompute is in progress (skip re-entry in GetValue)
	// hasOrderedColumns is a monotonic runtime hint for the scan fast path.
	// False proves that no ORC preflight is necessary; stale true is harmless
	// after temporary-column eviction because the shard-level check remains
	// authoritative.
	hasOrderedColumns atomic.Bool
	lastAccessed      uint64 // atomic; UnixNano timestamp for CacheManager LRU of TempKeytable

	// creationMu is held while a newly published table runs its synchronous
	// oninit hook. Concurrent if-not-exists calls wait on the same barrier.
	creationMu     sync.Mutex
	creationPanic  any
	onInitComplete atomic.Bool // completion published under creationMu; deliberately resets after restart

	// cacheInitMu guards the one-time initializer for canonical planner caches.
	// The table object is removed on cache eviction, so initialization state has
	// exactly the same lifetime as the cached relation itself.
	cacheInitMu         sync.Mutex
	cacheInitialized    bool
	cacheInitializerRun *cacheInitializerRun

	// cachePreparationMu serializes domain recipes. cachePreparations is atomically
	// published for lock-free resident diagnostics; its entries use CacheManager
	// accounting and contain no source pointers or query callbacks.
	cachePreparationMu sync.Mutex
	cachePreparations  atomic.Pointer[cacheMap]

	// ddlMu is the table-local schema contract:
	//   - Lock(): column/trigger/ORC metadata on this table may change
	//   - RLock(): rebuild/repartition may assume table-local schema stability
	// This keeps long maintenance work local to one table instead of blocking
	// unrelated tables behind the database-global schemalock.
	ddlMu sync.RWMutex

	// showColumnsSnapshot is immutable after publication. SHOW/compiler reads
	// load it without locking; metadata writers replace the complete snapshot.
	showColumnsSnapshot atomic.Pointer[tableShowColumnsSnapshot]
	schemaDescription   atomic.Pointer[schemaDescriptionPublication]
	// DroppedColumns records only names retired by explicit DDL. Schema/DDL
	// ownership protects it; it is never read by queries or INSERT. A nil map
	// means a restored older schema has no complete history and ADD retains the
	// conservative recovery path. New tables persist an empty, tracked map.
	DroppedColumns map[string]bool `json:"dropped_columns"`
	// The name is initialized before table publication and replaced by RENAME
	// under schema ownership. Metadata reads never race the mutable Name field.
	publishedName       atomic.Pointer[string]
	columnNamesSnapshot atomic.Pointer[tableColumnNamesSnapshot]
	plannerStatsToken   atomic.Uint64 // process-unique dependency token for cached cost plans
	// cacheGeneration changes whenever a reconstructible Cache-engine shard is
	// emptied. Range-cache preparation markers include it so an evicted domain
	// partition can never be mistaken for a still-populated one.
	cacheGeneration atomic.Uint64
	// Committed visibility and remote revocation advance this at publication.
	// Computed readers consume it during preparation, never per row.
	visibilityCacheEpoch atomic.Uint64
	// plannerRowEstimate is deliberately approximate. Rebuild/statistics
	// publication replaces it atomically; query compilation must never load a
	// cold shard or take a shard read lock merely to obtain a row estimate.
	PlannerRowEstimate atomicPlannerRowEstimate `json:"planner_row_estimate"`

	// storage: ShardMode controls which shard set is the read/write target
	ShardMode   ShardMode
	Shards      []*storageShard // unordered shards (used when ShardMode == ShardModeFree)
	PShards     []*storageShard // partitioned shards according to PDimensions (used when ShardMode == ShardModePartition)
	PDimensions []shardDimension
	topology    atomic.Pointer[tableShardTopology]
	// schemaTopology is the sole topology source for JSON persistence. Writers
	// replace the complete immutable value; schema serialization never reads the
	// mutable compatibility fields above.
	schemaTopology atomic.Pointer[tableSchemaTopology]

	// maintenanceMu prevents concurrent rebuild and repartition on this table.
	// Holders: db.rebuild() claims it for rebuild (maintenanceKind=1) and may
	// transition to repartition (maintenanceKind=2) while still holding it.
	// beginManualRepartition() also claims it for direct repartition requests.
	maintenanceMu              sync.Mutex
	maintenanceKind            int          // 0=idle, 1=rebuilding, 2=repartitioning
	overflowRebuilds           atomic.Int32 // background workers; observed without joining the write path
	repartitionDualWriteActive atomic.Bool  // true after Phase B snapshot; dual-write only when true
	repartitionSources         atomic.Pointer[repartitionSourceSet]
	// transactionDrainMu/transactionDrain coordinate the rare repartition
	// publication wait. Transaction start/end stays lock-free unless a waiter is
	// present; transactionDrainWaiters is atomic and the condition is guarded by
	// transactionDrainMu.
	transactionDrainMu      sync.Mutex
	transactionDrain        *sync.Cond
	transactionDrainOnce    sync.Once
	transactionDrainWaiters atomic.Int32

	// repartitionTranslation maps old-shard rows to their new PShard locations.
	// Snapshot rows are published after Phase B. Post-snapshot dual-written rows
	// extend the same map during Phase C so DELETE forwarding stays O(1).
	// Key: pointer to old shard. Value: map from old recid to new location.
	repartitionTranslationMu sync.RWMutex
	repartitionTranslation   map[*storageShard]map[uint32]translatedRecid

	// repartitionPendingDels collects main-storage deletion recids that arrive
	// via DELETE dual-write before Phase D installs main_count. Phase D applies
	// them after shifting delta. Protected by repartitionPendingMu.
	repartitionPendingMu         sync.Mutex
	repartitionPendingDels       []translatedRecid
	repartitionPendingSourceDels []pendingSourceDelete

	// Cold decode state, consumed before publication; keep out of hot field groups.
	RestoredKeyFrequencies *persistedKeyFrequencies `json:"key_frequencies,omitempty"`
	RestoredFilterFeedback *persistedFilterFeedback `json:"filter_feedback,omitempty"`
	// Native declaration/write lifetime, separate from physical row readers.
	writeAdmission tableWriteAdmission

	RestoredShardForwards map[string]string `json:"shard_forwards,omitempty"`
	replicaRoutes         sync.Once         // cold restoration of persisted UUID edges, never granted reads
}

var nextPlannerStatsToken atomic.Uint64

func (t *table) publishPlannerStatsToken() {
	t.plannerStatsToken.Store(nextPlannerStatsToken.Add(1))
}

// PlannerStatsToken can scope dependencies to structural statistics only.
// Callers excluding feedback must separately guard every consumed filter rate.
func (t *table) PlannerStatsToken(includeFeedback bool) uint64 {
	token := t.plannerStatsToken.Load()
	if includeFeedback {
		return plannerFingerprintMix(token, t.filterFeedbackFingerprint())
	}
	return token
}

func (t *table) signalTransactionDrain() {
	if t.transactionDrainWaiters.Load() == 0 {
		return
	}
	t.transactionDrainMu.Lock()
	if t.transactionDrain != nil {
		t.transactionDrain.Broadcast()
	}
	t.transactionDrainMu.Unlock()
}

func (t *table) waitForTransactions(ctx context.Context, shards []*storageShard) error {
	hasActive := func() bool {
		for _, shard := range shards {
			if shard != nil && shard.activeTransactions.Load() != 0 {
				return true
			}
		}
		return false
	}
	return t.waitForShardDrain(ctx, hasActive)
}

// Physical journal and read owners share the existing cold drain condition.
func (t *table) waitForShardDrain(ctx context.Context, hasActive func() bool) error {
	if !hasActive() {
		return ctx.Err()
	}
	t.transactionDrainOnce.Do(func() {
		t.transactionDrainMu.Lock()
		t.transactionDrain = sync.NewCond(&t.transactionDrainMu)
		t.transactionDrainMu.Unlock()
	})
	t.transactionDrainMu.Lock()
	stop := context.AfterFunc(ctx, func() {
		t.transactionDrainMu.Lock()
		t.transactionDrain.Broadcast()
		t.transactionDrainMu.Unlock()
	})
	defer stop()
	t.transactionDrainWaiters.Add(1)
	for hasActive() && ctx.Err() == nil {
		t.transactionDrain.Wait()
	}
	t.transactionDrainWaiters.Add(-1)
	t.transactionDrainMu.Unlock()
	return ctx.Err()
}

// awaitCreationInitialization is the idempotent createtable barrier for an
// already-published table. Persisted MEMORY/CACHE schemas deliberately reload
// without data, so their closed oninit callback runs again on the first
// createtable guard after every restart.
func (t *table) awaitCreationInitialization(tx scm.Scmer) {
	if t.cacheRowsInvalidated.Load() {
		panic(cachePreparationDeferred{})
	}
	if !t.creationMu.TryLock() {
		t.creationMu.Lock()
	}
	defer t.creationMu.Unlock()
	if t.creationPanic != nil {
		panic(t.creationPanic)
	}
	if t.onInitComplete.Load() {
		return
	}
	if t.PersistencyMode != Memory && t.PersistencyMode != Cache {
		t.onInitComplete.Store(true)
		return
	}
	initializer := t.OnInit.Load()
	if initializer == nil {
		t.onInitComplete.Store(true)
		return
	}
	var thisCallPanic any
	func() {
		defer func() {
			thisCallPanic = recover()
			// A transient per-query cancellation ("query killed") is not a
			// genuine initialization failure: caching it as creationPanic
			// would permanently break this table for every future caller,
			// even though a fresh attempt would very likely succeed. Only
			// deterministic OnInit failures are cached and replayed to
			// later callers; "query killed" always gets a fresh retry.
			if thisCallPanic != nil && thisCallPanic != "query killed" && !deferredCachePreparation(thisCallPanic) {
				t.creationPanic = thisCallPanic
			}
		}()
		scm.Apply(*initializer, tx)
		t.onInitComplete.Store(true)
	}()
	if thisCallPanic != nil {
		panic(thisCallPanic)
	}
}

// bumpColFreq increments the query frequency counter for a column.
func (t *table) bumpColFreq(col string) {
	t.colFreqMu.Lock()
	if t.colFreq == nil {
		t.colFreq = make(map[string]int64)
	}
	t.colFreq[col]++
	t.colFreqMu.Unlock()
}

// getColFreq returns the query frequency counter for a column.
func (t *table) getColFreq(col string) int64 {
	t.colFreqMu.Lock()
	defer t.colFreqMu.Unlock()
	if t.colFreq == nil {
		return 0
	}
	return t.colFreq[col]
}

// publishTopologyLocked publishes an immutable authoritative topology. The
// caller holds t.mu or otherwise has exclusive ownership before publication.
func (t *table) publishTopologyLocked() *tableShardTopology {
	// Physical row references change, logical range-domain preparations do not.
	t.contributionWriters.Add(1)
	t.contributionRevision.Add(1)
	defer func() {
		t.contributionRevision.Add(1)
		t.contributionWriters.Add(-1)
	}()
	mode := t.ShardMode
	shards := t.Shards
	if mode == ShardModePartition {
		shards = t.PShards
	}
	topology := &tableShardTopology{
		mode:              mode,
		shards:            append([]*storageShard(nil), shards...),
		dimensions:        append([]shardDimension(nil), t.PDimensions...),
		operationsDrained: make(chan struct{}),
		drained:           make(chan struct{}),
	}
	// Reusing a physical UUID does not invalidate operation/transaction pins
	// acquired through an earlier topology. Carry only their drain channels;
	// retaining topology pointers would keep old payload chains alive.
	if previous := t.topology.Load(); previous != nil {
		old := make(map[*storageShard]bool, len(previous.shards))
		for _, shard := range previous.shards {
			old[shard] = true
		}
		for _, shard := range topology.shards {
			if shard == nil || !old[shard] {
				continue
			}
			// Include the current predecessor before Swap/retire: checking its
			// counters now would race a reader still acquiring that input.
			topology.retirementDependencies = append(topology.retirementDependencies, previous.drained)
			for _, dependency := range previous.retirementDependencies {
				select {
				case <-dependency:
				default:
					topology.retirementDependencies = append(topology.retirementDependencies, dependency)
				}
			}
			break
		}
	}
	for _, shard := range topology.shards {
		if shard != nil {
			shard.generation.Store(topology)
		}
	}
	topology.routing = new(tablePartitionRouting)
	if old := t.topology.Load(); old != nil && old.mode == topology.mode && len(old.shards) == len(topology.shards) && slices.EqualFunc(old.dimensions, topology.dimensions, func(a, b shardDimension) bool {
		return a.Column == b.Column && a.Method == b.Method && a.NumPartitions == b.NumPartitions && slices.Equal(a.Pivots, b.Pivots)
	}) {
		same := true
		for i, shard := range topology.shards {
			if shard == old.shards[i] {
				continue
			}
			if shard == nil || old.shards[i] == nil {
				same = false
				break
			}
			a, b := shard.coherence.Load(), old.shards[i].coherence.Load()
			if a == nil || b == nil || a.resolved() != b.resolved() {
				same = false
				break
			}
		}
		if same {
			topology.routing = old.routing
		}
	}
	t.publishSchemaTopology(topology.mode, topology.shards, topology.dimensions)
	previous := t.topology.Swap(topology)
	// The native swap selects the new input. Only then may the coherence
	// payload hint advance; accessors retain their published input during this
	// handoff rather than use a shard from an unpublished/retired topology.
	for _, shard := range topology.shards {
		if shard != nil {
			if cell := shard.coherence.Load(); cell != nil {
				cell = cell.resolved()
				if source := cell.current.Load(); source != shard {
					cell.current.CompareAndSwap(source, shard)
				}
			}
		}
	}
	if previous != nil {
		previous.retire()
	}
	return topology
}

func (t *table) publishSchemaTopology(mode ShardMode, shards []*storageShard, dimensions []shardDimension) *tableSchemaTopology {
	var forwards map[string]string
	if previous := t.schemaTopology.Load(); previous != nil {
		forwards = maps.Clone(previous.forwards)
	} else {
		forwards = maps.Clone(t.RestoredShardForwards)
		t.RestoredShardForwards = nil
	}
	var manager *replicationManager
	if t.schema != nil && validReplicaDatabase(t.schema.Name) && !t.isEphemeralQueryTable() {
		manager = activeReplication(t.schema)
	}
	add := func(from, to string) {
		if from != to {
			if forwards == nil {
				forwards = make(map[string]string)
			}
			// A durable schema can expose this UUID before active topology
			// publication. Bind its native authority first, including the
			// source's in-flight coordination, without advancing its payload.
			if manager != nil {
				manager.forwardResource(mosiResource{Database: t.schema.Name, Table: t.Name, Shard: from}, mosiResource{Database: t.schema.Name, Table: t.Name, Shard: to})
			}
			forwards[from] = to
		}
	}
	// Persist the exact native edge before publishing distributed topology.
	// Ordinary local tables need no routing history; retained distributed
	// metadata remains valid if the database is later opened without networking.
	if previous := t.topology.Load(); previous != nil && (manager != nil || len(forwards) != 0) {
		targets := make(map[*storageShard]bool, len(shards))
		for _, shard := range shards {
			targets[shard] = true
		}
		for _, source := range previous.shards {
			for current := source; current != nil && !targets[current]; {
				next := current.loadNext()
				if next == nil || !current.nextReady.Load() {
					break
				}
				if next.uuid != uuid.Nil {
					if manager != nil {
						manager.shardCell(current).retainShard(current)
					}
					add(current.uuid.String(), next.uuid.String())
				}
				current = next
			}
		}
	}
	if manager != nil {
		for _, route := range manager.shardRoutes(mosiResource{Database: t.schema.Name}) {
			if route.To.Table == t.Name {
				add(route.From.Shard, route.To.Shard)
			}
		}
	}
	next := &tableSchemaTopology{
		forwards:   forwards,
		mode:       mode,
		shards:     append([]*storageShard(nil), shards...),
		dimensions: append([]shardDimension(nil), dimensions...),
	}
	return t.schemaTopology.Swap(next)
}

// persistedColumn and persistedTable are the declaration records of the
// legacy schema.json format. The system_schema catalog derives its columns
// from exactly these records, so every persisted field has a catalog cell.
type persistedColumn struct {
	*column
	StorageName       string `json:"storage_name"`
	VisibleName       string `json:"visible_name"`
	Name              any
	PartitioningScore int
	Default           json.RawMessage
	ScmerValueVersion int                            `json:"scmer_value_version,omitempty"`
	InitialValue      json.RawMessage                `json:"initial_value,omitempty"`
	InitialValues     map[string]columnInitialExtent `json:"initial_values,omitempty"`
}

type persistedTable struct {
	StorageName        string            `json:"storage_name"`
	VisibleName        string            `json:"visible_name"`
	ShardForwards      map[string]string `json:"shard_forwards,omitempty"`
	Name               any
	Columns            []persistedColumn
	DroppedColumns     map[string]bool `json:"dropped_columns"`
	Unique             []uniqueKey
	Foreign            []foreignKey
	Checks             []*checkDeclaration `json:",omitempty"`
	Triggers           []TriggerDescription
	CreatorIncarnation string `json:"creator_incarnation,omitempty"`
	CreatorNamespace   string `json:"creator_namespace,omitempty"`
	CatalogDecisionID  string `json:"catalog_decision,omitempty"`
	CreatorTxID        string `json:"creator_tx,omitempty"`
	CatalogVersion     uint64 `json:"catalog_version,omitempty"`
	RuntimeIdentity    string `json:"runtime_identity,omitempty"`
	Ephemeral          bool   `json:"ephemeral,omitempty"`
	ScopedSchema       bool   `json:"scoped_schema,omitempty"`
	PersistencyMode    PersistencyMode
	OnInit             *scm.Scmer           `json:"oninit,omitempty"`
	AutoIncrement      uint64               `json:"Auto_increment"`
	Allocator          *tableAllocatorState `json:"allocator,omitempty"`
	Collation          string
	Charset            string
	Comment            string
	PlannerRowEstimate uint64                   `json:"planner_row_estimate"`
	KeyFrequencies     *persistedKeyFrequencies `json:"key_frequencies,omitempty"`
	FilterFeedback     *persistedFilterFeedback `json:"filter_feedback,omitempty"`
	ShardMode          ShardMode
	Shards             []*storageShard
	PShards            []*storageShard
	PDimensions        []shardDimension
}

// MarshalJSON reads topology only from an immutable, atomically published
// generation. Database schema locking keeps the remaining DDL fields stable.
func (t *table) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.persistedDeclaration())
}

func (t *table) persistedDeclaration() *persistedTable {
	// Reservations publish once per batch; snapshot the same counter without
	// acquiring the topology mutex during schema persistence.
	autoIncrement := atomic.LoadUint64(&t.Auto_increment)
	allocator := t.allocatorSnapshot()
	if allocator != nil {
		if !allocator.IssuedKnown && autoIncrement > allocator.High {
			// Legacy recovery can raise the historical highwater without
			// inventing seed/issued provenance. Preserve that exact highwater
			// when a checkpoint later retires its row WAL.
			recovered := *allocator
			recovered.High = autoIncrement
			allocator = &recovered
		}
		autoIncrement = allocator.High
	}
	topology := t.schemaTopology.Load()
	if topology == nil {
		active := t.activeTopology()
		topology = t.schemaTopology.Load()
		if topology == nil {
			topology = &tableSchemaTopology{
				mode:       active.mode,
				shards:     active.shards,
				dimensions: active.dimensions,
			}
		}
	}
	var shards []*storageShard
	var partitionedShards []*storageShard
	if topology.mode == ShardModePartition {
		partitionedShards = topology.shards
	} else {
		shards = topology.shards
	}
	// ADD recovery extents belong only to UUIDs present in this exact durable
	// topology. A rebuilt generation has materialized its column values before
	// publication. Filter only the serialized view: failed schema publication
	// can restore its previous topology without losing the original extents.
	columns := make([]persistedColumn, len(t.Columns))
	for i, c := range t.Columns {
		columns[i].column = c
		columns[i].ScmerValueVersion = 1
		var err error
		columns[i].Default, err = scm.MarshalPersistentJSON(c.Default)
		if err != nil {
			panic(err)
		}
		columns[i].Name = c.persistedName()
		columns[i].StorageName, columns[i].VisibleName = c.Name, c.displayName()
		columns[i].PartitioningScore = c.PartitioningScore + int(c.partitioningTraffic.Load())
		if len(c.InitialValues) == 0 {
			continue
		}
		for _, shard := range topology.shards {
			if shard == nil {
				continue
			}
			id := shard.uuid.String()
			if extent, exists := c.InitialValues[id]; exists {
				if columns[i].InitialValues == nil {
					columns[i].InitialValues = make(map[string]columnInitialExtent)
					var err error
					columns[i].InitialValue, err = scm.MarshalPersistentJSON(c.InitialValue)
					if err != nil {
						panic(err)
					}
				}
				columns[i].InitialValues[id] = extent
			}
		}
	}
	// Lazy compilation updates runtime trigger fields under t.mu, independently
	// of schema ownership. Copy the declarations before encoding outside the lock.
	t.mu.Lock()
	triggers := t.visibleTriggerDescriptionsLocked(nil)
	t.mu.Unlock()
	if t.schema != nil && sharedClusterDatabase(t.schema.Name) {
		// Generated computation edges bind a node's private cache objects. The
		// declarative columns/queries reconstruct them locally; another node must
		// never replace its source table because these runtime edges differ.
		snapshot := triggers
		triggers = nil
		for _, trigger := range snapshot {
			if trigger.cacheTarget == nil && trigger.Acquire == nil && !trigger.needsRegeneration {
				triggers = append(triggers, trigger)
			}
		}
	}
	foreign := durableForeignDeclarations(t.Foreign)
	triggers = durableScopedForeignTriggers(triggers)
	return &persistedTable{
		ShardForwards: topology.forwards,
		Name:          t.persistedCatalogName(),
		StorageName:   t.Name, VisibleName: t.rawVisibleName(),
		Columns:            columns,
		DroppedColumns:     t.DroppedColumns,
		Unique:             t.Unique,
		Foreign:            foreign,
		Checks:             t.Checks,
		Triggers:           triggers,
		CreatorIncarnation: t.CreatorIncarnation, CreatorNamespace: t.CreatorNamespace,
		CatalogDecisionID:  t.CatalogDecisionID,
		CreatorTxID:        t.CreatorTxID,
		CatalogVersion:     t.CatalogVersion.Load(),
		RuntimeIdentity:    t.RuntimeIdentity,
		Ephemeral:          t.Ephemeral,
		ScopedSchema:       t.ScopedSchema,
		PersistencyMode:    t.PersistencyMode,
		OnInit:             t.OnInit.Load(),
		AutoIncrement:      autoIncrement,
		Allocator:          allocator,
		Collation:          t.Collation,
		Charset:            t.Charset,
		Comment:            t.Comment,
		PlannerRowEstimate: t.PlannerRowEstimate.value.Load(),
		KeyFrequencies:     t.persistKeyFrequencies(),
		FilterFeedback:     t.persistFilterFeedback(),
		ShardMode:          topology.mode,
		Shards:             shards,
		PShards:            partitionedShards,
		PDimensions:        topology.dimensions,
	}
}

// contributionTableID distinguishes replacement tables with the same SQL name.
var contributionTableID atomic.Uint64

// beginContributionMutation brackets a whole mutation batch, never a row loop.
// Overlapping writers keep read stamps unavailable until the last writer exits.
func (t *table) beginContributionMutation() {
	t.contributionWriters.Add(1)
	t.cacheDataRevision.Add(1)
	t.contributionRevision.Add(1)
}

func (t *table) endContributionMutation() {
	t.cacheDataRevision.Add(1)
	t.contributionRevision.Add(1)
	t.contributionWriters.Add(-1)
}

func (t *table) contributionReadVersion() scm.Scmer {
	if t.contributionWriters.Load() != 0 {
		return scm.NewNil()
	}
	identity := t.contributionIdentity.Load()
	if identity == 0 {
		t.contributionIdentity.CompareAndSwap(0, contributionTableID.Add(1))
		identity = t.contributionIdentity.Load()
	}
	revision := t.contributionRevision.Load()
	schema := t.PlannerStatsToken(false)
	if t.contributionWriters.Load() != 0 || revision != t.contributionRevision.Load() {
		return scm.NewNil()
	}
	return scm.NewSlice([]scm.Scmer{scm.NewInt(int64(identity)), scm.NewInt(int64(revision)), scm.NewInt(int64(schema))})
}

func contributionMutationColumns(columns []string) bool {
	for _, column := range columns {
		if column == "$update" || strings.HasPrefix(column, "$increment:") {
			return true
		}
	}
	return false
}

func (t *table) pinActiveTopology() *tableShardTopology {
	for {
		topology := t.activeTopology()
		if topology.acquireOperation() {
			if t.topology.Load() == topology {
				return topology
			}
			topology.releaseOperation()
		}
	}
}

func (t *table) activeTopology() *tableShardTopology {
	if transition := t.transitionRelation; transition != nil && transition.retired.Load() {
		panic("native transition relation is outside its completion scope")
	}
	if topology := t.topology.Load(); topology != nil {
		if topology.dropped {
			panic("table is outside its native catalog lifetime: " + t.Name)
		}
		return topology
	}
	// Tables are unpublished while constructors populate their initial shard.
	// Lazily publishing here also supports zero-value tables in storage tests.
	return t.publishTopologyLocked()
}

// ActiveShards returns an immutable snapshot of the shard set that is currently
// authoritative for reads and writes.
func (t *table) ActiveShards() []*storageShard {
	return t.activeTopology().shards
}

// collectStatistics gathers approximate table statistics without coupling
// shard mutations to table-wide counters. It is intended for maintenance jobs.
func (t *table) collectStatistics() {
	t.mu.Lock()
	shards := append([]*storageShard(nil), t.ActiveShards()...)
	t.mu.Unlock()
	t.collectStatisticsFromShards(shards)
}

func (t *table) collectStatisticsFromShards(shards []*storageShard) {
	stats := &tableStatisticsSnapshot{}
	for _, shard := range shards {
		if shard == nil {
			continue
		}
		shardStats := shard.statsSnapshot()
		stats.rowCount += shardStats.rowCount()
		stats.sizeBytes += int64(shardStats.size)
	}
	t.PlannerRowEstimate.value.Store(uint64(stats.rowCount))
	for {
		current := t.showColumnsSnapshot.Load()
		if current == nil {
			replacement := t.buildShowColumnsSnapshot(uint(stats.rowCount), nil)
			replacement.metadata.statistics = stats
			if t.showColumnsSnapshot.CompareAndSwap(nil, replacement) {
				t.columnNamesSnapshot.CompareAndSwap(nil, replacement.metadata.columnNames)
				t.publishPlannerStatsToken()
				t.publishSchemaMetadata()
				return
			}
			continue
		}
		replacement := t.buildShowColumnsSnapshot(uint(stats.rowCount), current.metadata.columnNames)
		replacement.metadata.statistics = stats
		replacement.metadata.description = current.metadata.description
		if t.showColumnsSnapshot.CompareAndSwap(current, replacement) {
			// Statistics retain the existing immutable directory. DDL may already
			// have published its successor before its full SHOW snapshot; never
			// replace that newer INSERT/name contract with this older generation.
			t.publishPlannerStatsToken()
			t.publishSchemaMetadata()
			return
		}
	}
}

// collectRebuiltColumnPlannerStatistics reads freshly rebuilt shard generations.
// GetRead retains each immutable main generation. Copy its column pointer under
// the shard lock, then prepare and collect outside mutation locks. Only scalar
// extrema escape the reader; they must not retain a decoded dictionary arena.
func collectRebuiltColumnPlannerStatistics(shards []*storageShard, columnName string) *columnPlannerStatistics {
	stats := &columnPlannerStatistics{
		Confidence:  1,
		Source:      "rebuild",
		MinEstimate: scm.NewNil(),
		MaxEstimate: scm.NewNil(),
	}
	var frequencies keyFrequencyCollector
	var rowCount uint64
	var valueBytes uint64
	var hasValue bool
	var buf []scm.Scmer
	var currentScratch, minScratch, maxScratch *scm.TextScratch
	less := func(a, b scm.Scmer, left, right *scm.TextScratch) bool {
		if a.IsString() && b.IsString() {
			if a == b {
				return false
			}
			return scm.CompareTextCursors(a, b, false, left, right) < 0
		}
		return scm.Less(a, b)
	}
	for _, shard := range shards {
		if shard == nil {
			continue
		}
		func() {
			done := shard.GetRead(nil, false)
			shard = done.shard
			defer done.Release()
			shard.mu.RLock()
			columnStorage, rows := shard.columns[columnName], shard.main_count
			shard.mu.RUnlock()
			if columnStorage == nil {
				return
			}
			if cap(buf) < int(rows) {
				buf = make([]scm.Scmer, rows)
			}
			buf = buf[:rows]
			// Keep values compressed. Reuse bounded cursor scratch for the
			// current value and both extrema, never a whole decoded dictionary.
			reader := columnStorage.GetCachedReader(ReadCompressed)
			defer ReleaseColumnReader(reader)
			reader.GetValueRange(0, rows, buf, 1)
			for _, value := range buf {
				frequencies.observe(value)
				rowCount++
				if value.IsNil() {
					stats.NullCount++
					continue
				}
				if value.IsBufferString() {
					valueBytes += uint64(scm.BufferStringLength(value))
					if currentScratch == nil && scm.BufferStringRequiresScratch(value) {
						currentScratch, minScratch, maxScratch = new(scm.TextScratch), new(scm.TextScratch), new(scm.TextScratch)
					}
				} else if value.IsString() {
					valueBytes += uint64(len(value.String()))
				}
				if !hasValue {
					stats.MinEstimate = value
					stats.MaxEstimate = value
					hasValue = true
					continue
				}
				if less(value, stats.MinEstimate, currentScratch, minScratch) {
					stats.MinEstimate = value
				}
				if less(stats.MaxEstimate, value, maxScratch, currentScratch) {
					stats.MaxEstimate = value
				}
			}
			if stats.MinEstimate.IsString() {
				stats.MinEstimate = scm.NewString(strings.Clone(stats.MinEstimate.String()))
			}
			if stats.MaxEstimate.IsString() {
				stats.MaxEstimate = scm.NewString(strings.Clone(stats.MaxEstimate.String()))
			}
		}()
	}
	if rowCount > 0 {
		stats.NullFraction = float64(stats.NullCount) / float64(rowCount)
		stats.AverageValueBytes = float64(valueBytes) / float64(rowCount)
	}
	if rowCount >= keyFrequencyMinimumRows {
		stats.KeyFrequency = frequencies.finish()
	}
	return stats
}

func (t *table) statistics() tableStatisticsSnapshot {
	if snapshot := t.showColumnsSnapshot.Load(); snapshot != nil {
		if snapshot.metadata.statistics != nil {
			return *snapshot.metadata.statistics
		}
		return tableStatisticsSnapshot{rowCount: int64(snapshot.rowEstimate)}
	}
	return tableStatisticsSnapshot{}
}

// maintenanceShards returns every shard set that must observe derived-column
// maintenance immediately:
//   - the currently authoritative shard set
//   - any staging shard set of an in-progress repartition
//   - per-shard rebuild successors reachable via shard.next
//
// Contract:
// mutations may dual-write rows into these shadow shards before they become
// authoritative. Invalidation of ORC/computed proxies must therefore touch the
// same maintenance set, otherwise a later publish can surface stale caches.
func (t *table) maintenanceShards() []*storageShard {
	active := t.ActiveShards()
	seen := make(map[*storageShard]struct{}, len(active)*2)
	result := make([]*storageShard, 0, len(active)*2)
	appendShard := func(s *storageShard) {
		if s == nil {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		result = append(result, s)
	}
	for _, s := range active {
		appendShard(s)
		appendShard(s.loadNext())
	}
	if t.maintenanceKind == 2 {
		if t.ShardMode == ShardModePartition {
			for _, s := range t.Shards {
				appendShard(s)
			}
		} else {
			for _, s := range t.PShards {
				appendShard(s)
			}
		}
	}
	return result
}

func (t *table) setRepartitionTranslationMap(m map[*storageShard]map[uint32]translatedRecid) {
	t.repartitionTranslationMu.Lock()
	t.repartitionTranslation = m
	t.repartitionTranslationMu.Unlock()
}

func (t *table) mergeRepartitionTranslations(m map[*storageShard]map[uint32]translatedRecid) {
	if len(m) == 0 {
		return
	}
	t.repartitionTranslationMu.Lock()
	if t.repartitionTranslation == nil {
		t.repartitionTranslation = make(map[*storageShard]map[uint32]translatedRecid, len(m))
	}
	for shard, entries := range m {
		if len(entries) == 0 {
			continue
		}
		dst := t.repartitionTranslation[shard]
		if dst == nil {
			dst = make(map[uint32]translatedRecid, len(entries))
			t.repartitionTranslation[shard] = dst
		}
		for oldRecid, tr := range entries {
			dst[oldRecid] = tr
		}
	}
	t.repartitionTranslationMu.Unlock()
}

func (t *table) recordRepartitionTranslation(oldShard *storageShard, oldRecid uint32, tr translatedRecid) {
	t.repartitionTranslationMu.Lock()
	if t.repartitionTranslation == nil {
		t.repartitionTranslation = make(map[*storageShard]map[uint32]translatedRecid)
	}
	if t.repartitionTranslation[oldShard] == nil {
		t.repartitionTranslation[oldShard] = make(map[uint32]translatedRecid)
	}
	t.repartitionTranslation[oldShard][oldRecid] = tr
	t.repartitionTranslationMu.Unlock()
}

func (t *table) lookupRepartitionTranslation(oldShard *storageShard, oldRecid uint32) (translatedRecid, bool) {
	t.repartitionTranslationMu.RLock()
	defer t.repartitionTranslationMu.RUnlock()
	if t.repartitionTranslation == nil {
		return translatedRecid{}, false
	}
	shardMap := t.repartitionTranslation[oldShard]
	if shardMap == nil {
		return translatedRecid{}, false
	}
	tr, ok := shardMap[oldRecid]
	return tr, ok
}

func (t *table) shiftDeltaRepartitionTranslations(mainCounts []uint32) {
	t.repartitionTranslationMu.Lock()
	for _, shardMap := range t.repartitionTranslation {
		for oldRecid, tr := range shardMap {
			if !tr.inDelta {
				continue
			}
			if tr.pshardIdx >= 0 && tr.pshardIdx < len(mainCounts) {
				tr.newRecid += mainCounts[tr.pshardIdx]
			}
			tr.inDelta = false
			shardMap[oldRecid] = tr
		}
	}
	t.repartitionTranslationMu.Unlock()
}

func (t *table) clearRepartitionTranslation() {
	t.repartitionTranslationMu.Lock()
	t.repartitionTranslation = nil
	t.repartitionTranslationMu.Unlock()
}

func (t *table) appendPendingRepartitionDelete(tr translatedRecid) {
	t.repartitionPendingMu.Lock()
	t.repartitionPendingDels = append(t.repartitionPendingDels, tr)
	t.repartitionPendingMu.Unlock()
}

func (t *table) appendPendingRepartitionSourceDelete(oldShard *storageShard, oldRecid uint32) {
	t.repartitionPendingMu.Lock()
	t.repartitionPendingSourceDels = append(t.repartitionPendingSourceDels, pendingSourceDelete{oldShard: oldShard, oldRecid: oldRecid})
	t.repartitionPendingMu.Unlock()
}

func (t *table) resolvePendingRepartitionSourceDeletes() {
	t.repartitionPendingMu.Lock()
	pending := t.repartitionPendingSourceDels
	t.repartitionPendingSourceDels = nil
	t.repartitionPendingMu.Unlock()
	if len(pending) == 0 {
		return
	}

	unresolved := pending[:0]
	translated := make([]translatedRecid, 0, len(pending))
	for _, src := range pending {
		if tr, ok := t.lookupRepartitionTranslation(src.oldShard, src.oldRecid); ok {
			translated = append(translated, tr)
		} else {
			unresolved = append(unresolved, src)
		}
	}

	t.repartitionPendingMu.Lock()
	if len(translated) > 0 {
		t.repartitionPendingDels = append(t.repartitionPendingDels, translated...)
	}
	if len(unresolved) > 0 {
		t.repartitionPendingSourceDels = append(t.repartitionPendingSourceDels, unresolved...)
	}
	t.repartitionPendingMu.Unlock()
}

// beginManualRepartition serializes direct partitiontable-triggered repartitions.
// Contract:
//   - blocks until any already-running rebuild/repartition on this table finishes
//   - if the table became partitioned while waiting, no new immediate repartition starts
//   - otherwise maintenanceKind is set to 2 under maintenanceMu before returning
func (t *table) beginManualRepartition() bool {
	if scope := t.callerRelationScope(); scope != nil && scope.schemaClosed.Load() {
		return false
	}
	t.maintenanceMu.Lock()
	if scope := t.callerRelationScope(); scope != nil && scope.schemaClosed.Load() {
		t.maintenanceMu.Unlock()
		return false
	}
	t.mu.Lock()
	if t.ShardMode != ShardModeFree {
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		return false
	}
	t.maintenanceKind = 2
	t.mu.Unlock()
	// maintenanceMu stays locked — released by repartition Phase G
	return true
}

// isEphemeralQueryTable identifies planner-owned query scratch tables
// (keytables, prejoins, scalar helper tables, etc.). These relations are
// dot-prefixed cache-engine tables: durable internal tables such as ".blobs"
// use persisted engines and must not be treated as ephemeral helpers.
func (t *table) isEphemeralQueryTable() bool {
	return strings.HasPrefix(t.Name, ".") && t.PersistencyMode == Cache
}

// schemaSaveMode selects the persistence guarantee for table DDL. Planner-owned
// cache tables remain immediately usable in memory, while their reconstructible
// catalog changes are coalesced into the next schema save or rebuild.
func (t *table) schemaSaveMode() schemaSaveMode {
	if t.isEphemeralQueryTable() {
		return schemaSaveBuffered
	}
	return schemaSaveModeForDurability(t.PersistencyMode == Safe)
}

func (t *table) finishSchemaMutationLocked(tx *TxContext, mode schemaSaveMode, definitionChanged bool) {
	if definitionChanged && !t.RuntimeOnly {
		t.schema.saveLockedAndUnlock(tx, mode, t)
	} else {
		// A physical program does not dirty logical schema metadata. A later
		// user checkpoint still retains any independently buffered declarations.
		t.schema.schemalock.Unlock()
	}
}

// isHiddenFromShowTables implements the SQL metadata contract for internal
// helper tables. Dot-prefixed tables are planner/storage internals and must not
// leak through SHOW TABLES / INFORMATION_SCHEMA.TABLES listings, otherwise a
// metadata query ends up materializing live keytables/prejoins/materialized
// helper relations from unrelated requests.
func (t *table) isHiddenFromShowTables() bool {
	return strings.HasPrefix(t.Name, ".")
}

func (t *table) getTableLockCond() *sync.Cond {
	t.tableLockOnce.Do(func() {
		t.tableLockCond = sync.NewCond(&t.tableLockMu)
	})
	return t.tableLockCond
}

// tableLockQueryContext resolves the exact statement generation rather than
// the session's latest query. Autocommit workers carry that generation in the
// transaction, which keeps overlapping persistent HTTP requests independent.
func tableLockQueryContext(ss *scm.SessionState, querySeq uint64) context.Context {
	if ss == nil {
		return nil
	}
	return ss.QueryContext(querySeq)
}

// waitTableLock blocks until the table lock is compatible with the caller's intent.
// isWrite=true means the caller wants to write (blocked by ANY lock from another session).
// isWrite=false means the caller wants to read (blocked only by WRITE lock from another session).
// SHOW PROCESSLIST derives its waiting state from the active lock-wait count.
// Panics if the owning session tries to write while holding a READ lock (MySQL semantics).
func (t *table) waitTableLock(ss *scm.SessionState, querySeq uint64, isWrite bool) {
	cond := t.getTableLockCond()
	ctx := tableLockQueryContext(ss, querySeq)
	if ctx != nil {
		stopWake := context.AfterFunc(ctx, func() {
			t.tableLockMu.Lock()
			cond.Broadcast()
			t.tableLockMu.Unlock()
		})
		defer stopWake()
	}
	if ss != nil {
		ss.BeginLockWait()
		defer ss.EndLockWait()
	}
	var errMsg string
	t.tableLockMu.Lock()
	for {
		if ctx != nil && ctx.Err() != nil {
			errMsg = "query killed"
			break
		}
		owner := t.tableLockOwner.Load()
		state := t.tableLockState.Load()
		if !isWrite {
			if state >= 0 || owner == ss {
				break
			}
		} else if owner != nil && owner == ss {
			break
		} else if t.tableLockReadOwners[ss] != 0 {
			errMsg = "Can't write to table '" + t.Name + "' while it has a READ lock"
			break
		} else if state == 0 {
			break
		}
		cond.Wait()
	}
	t.tableLockMu.Unlock()
	if errMsg != "" {
		panic(errMsg)
	}
}

func (t *table) hasTableLock() bool {
	return t.tableLockState.Load() != 0
}

// unlockTableWrite releases the exclusive table lock and wakes all waiters.
func (t *table) unlockTableWrite() {
	t.tableLockOwner.Store(nil)
	t.tableLockState.Store(0)
	cond := t.getTableLockCond()
	t.tableLockMu.Lock()
	t.tableLockServe++
	cond.Broadcast()
	t.tableLockMu.Unlock()
}

func (t *table) Count() (result uint) {
	for _, s := range t.ActiveShards() {
		result += uint(s.Count())
	}
	return
}

// CountEstimate returns the last atomically published table-wide estimate.
// It is O(1), non-blocking, and never acquires concurrency rights or causes a
// lazy shard load. Statistics are refreshed by rebuild/collection; staleness is
// preferable to adding locks or storage I/O to the query compiler hot path.
func (t *table) CountEstimate() uint {
	rows := t.PlannerRowEstimate.value.Load()
	if rows != 0 {
		return uint(rows)
	}
	topology := t.topology.Load()
	if topology == nil {
		return 0
	}
	// Each published catalog partition represents one database, even
	// before a cold shard is loaded. Apply the same prior to fresh slots.
	// Using this generation's slot count keeps replacements neutral and
	// removes the prior for a dropped database without touching its data.
	if len(topology.dimensions) == 1 && topology.dimensions[0].Method == catalogPartitionMethod {
		return 256 * uint(len(topology.shards))
	}
	// A newly created table can be populated entirely through its one shard's
	// delta before the first REBUILD publishes full statistics. Keep this common
	// schema/import path useful to the planner even if a lower-level loader did
	// not advance the table-wide estimate. The topology and both counters are
	// atomically published; never inspect inserts or acquire a shard lock here.
	if len(topology.shards) != 1 || topology.shards[0] == nil {
		return 0
	}
	shard := topology.shards[0]
	if shard.plannerMainRows.Load() != 0 {
		return 0
	}
	return uint(shard.plannerDeltaRows.Load())
}

// initializeLegacyPlannerRowEstimate migrates schemas written before the
// planner_row_estimate field existed. It runs once while the database is still
// loading, touches one persisted column per shard to recover the authoritative
// row count, and keeps every subsequent compiler lookup O(1).
func (t *table) initializeLegacyPlannerRowEstimate() {
	// Replicated schema publication must leave all data shards on I. Missing
	// advisory statistics never authorize a data fetch while decoding schema.
	if t.schema != nil && (sharedClusterDatabase(t.schema.Name) || replication.Load() != nil && validReplicaDatabase(t.schema.Name)) {
		return
	}
	if t.PlannerRowEstimate.present.Load() && t.PlannerRowEstimate.value.Load() > 0 {
		return
	}
	var rows int64
	for _, shard := range t.ActiveShards() {
		if shard == nil {
			continue
		}
		func() {
			release := shard.GetRead(nil, false)
			shard = release.shard
			defer release.Release()
			rows += shard.statsSnapshot().rowCount()
		}()
	}
	if rows < 0 {
		rows = 0
	}
	t.PlannerRowEstimate.value.Store(uint64(rows))
	t.PlannerRowEstimate.present.Store(true)
}

// adjustPlannerRows advances the approximate cardinality after one DML batch.
// Only the two-entry snapshot root is replaced; the immutable hashed column
// catalog is reused. This keeps maintenance O(1) per batch and avoids forcing
// the next compiler through shard state.
func (t *table) adjustPlannerRows(delta int64) {
	if delta == 0 {
		return
	}
	var rowEstimate uint64
	for {
		oldEstimate := t.PlannerRowEstimate.value.Load()
		if delta > 0 {
			rowEstimate = oldEstimate + uint64(delta)
		} else if decrement := uint64(-delta); decrement < oldEstimate {
			rowEstimate = oldEstimate - decrement
		} else {
			rowEstimate = 0
		}
		if t.PlannerRowEstimate.value.CompareAndSwap(oldEstimate, rowEstimate) {
			break
		}
	}
	for {
		current := t.showColumnsSnapshot.Load()
		if current == nil || current.plannerValue.IsNil() {
			t.publishPlannerStatsToken()
			return
		}
		columns, ok := current.plannerValue.FastDict().Get(scm.NewString("columns"))
		if !ok {
			t.publishPlannerStatsToken()
			return
		}
		plannerRoot := scm.NewFastDictValue(3)
		plannerRoot.Set(scm.NewString("row_count"), scm.NewInt(int64(rowEstimate)), nil)
		plannerRoot.Set(scm.NewString("columns"), columns, nil)
		readProgram, _ := current.plannerValue.FastDict().Get(scm.NewString("has_read_program"))
		plannerRoot.Set(scm.NewString("has_read_program"), readProgram, nil)
		replacement := *current
		replacement.plannerValue = scm.NewFastDict(plannerRoot)
		replacement.plannerFingerprint = plannerStatisticsFingerprint(
			rowEstimate, replacement.metadata.plannerColumnsFingerprint)
		replacement.rowEstimate = uint(rowEstimate)
		if t.showColumnsSnapshot.CompareAndSwap(current, &replacement) {
			t.publishPlannerStatsToken()
			return
		}
	}
}

// CountExact returns the current visible row count. It may load shards and is
// reserved for correctness-sensitive execution paths, never query planning.
func (t *table) CountExact() (result uint) {
	for _, shard := range t.ActiveShards() {
		if shard == nil {
			continue
		}
		func() {
			unlock := shard.GetRead(nil, false)
			shard = unlock.shard
			defer unlock.Release()
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			result += uint(shard.Count())
		}()
	}
	return result
}

func (t *table) ComputeSize() uint {
	return t.residentMemory().total()
}

// Registrations charge only exclusive allocations. ComputeSize is inclusive;
// its separately registered descendants must not inflate the global ledger.
func (t *table) exclusiveSize() uint {
	size := t.metadataMemory()
	for _, shard := range t.ActiveShards() {
		if shard != nil {
			size += shard.exclusiveSize()
		}
	}
	return size
}

func (t *table) evictionOffer(currentSize int64) evictionOffer {
	if !t.isEphemeralQueryTable() {
		return evictionOffer{}
	}
	full := currentSize
	for _, shard := range t.ActiveShards() {
		if shard != nil {
			full += shard.evictionOffer(0).fullBytes
		}
	}
	return evictionOffer{fullBytes: full}
}

func (t *table) evict(mode evictionMode, currentSize int64, freedByType *[numEvictableTypes]int64) evictionResult {
	if mode != evictFull || !t.isEphemeralQueryTable() {
		return evictionResult{}
	}
	ok := keytableCleanup(t, freedByType)
	return evictionResult{success: ok, fullyEvicted: ok, freedBytes: currentSize}
}

// Schema metadata belongs to the table, never to every referencing shard.
func (t *table) metadataMemory() uint {
	size := uint(unsafe.Sizeof(*t)) + uint(len(t.Name))
	var descriptions, borrowedDescriptions schemaMemoryGraph
	if snapshot := t.showColumnsSnapshot.Load(); snapshot != nil && snapshot.metadata != nil {
		var currentOwned, currentBorrowed schemaMemoryGraph
		description := snapshot.metadata.description
		currentOwned.metadataHeader(snapshot.metadata.header)
		if previous := snapshot.metadata.catalogPrevious; previous != nil && previous.metadata != nil {
			currentOwned.metadataHeader(previous.metadata.header)
		}
		currentBorrowed.projection(schemaProjection{name: t.Name, collation: t.Collation, charset: t.Charset, comment: t.Comment, unique: t.Unique, foreign: t.Foreign}, true)
		currentOwned.description(description)
		if description != nil {
			// These shallow data arrays/header copies own their containers;
			// scalar children remain with the existing column/declaration owner.
			for _, column := range description.columns {
				currentBorrowed.text(column.physical)
				currentBorrowed.text(column.visible)
				for _, value := range column.value.Slice() {
					currentBorrowed.value(value)
				}
			}
		}
		size += currentOwned.extra(&currentBorrowed)
		// Everything in the current SHOW graph has its existing table owner
		// (including the additional cold header above). Shared accepted/composed
		// roots below must not charge that same current graph a second time.
		borrowedDescriptions.show(snapshot)
		if previous := snapshot.metadata.catalogPrevious; previous != nil && previous.metadata != nil && previous.metadata.columns != nil && previous.metadata.columns != snapshot.metadata.columns {
			columns := previous.metadata.columns
			descriptions.object(unsafe.Pointer(columns), schemaMemoryDefinition, uint(unsafe.Sizeof(columns.rawDistinctEstimates)))
			schemaMemoryVectorOf(&descriptions, columns.rawDistinctEstimates)
		}
	}
	if t.schema != nil {
		if view := t.schema.legacyCatalog.Load(); view != nil {
			if directory := view.descriptions.Load(); directory != nil {
				descriptions.description(directory.tables[t])
			}
		}
	}
	if publication := t.schemaDescription.Load(); publication != nil {
		if publication.owner.Load() == nil {
			descriptions.object(unsafe.Pointer(publication), schemaMemoryDefinition, uint(unsafe.Sizeof(*publication)))
			descriptions.description(publication.base)
			descriptions.value(publication.baseConstraints)
			descriptions.acceptedMetadata(publication.accepted.Load())
			descriptions.show(publication.metadata.Load())
		} else {
			// Its actual original journal already charges the frozen base.
			borrowedDescriptions.description(publication.base)
			borrowedDescriptions.acceptedMetadata(publication.accepted.Load())
			// Independent statistics/runtime publishers replace this child without
			// changing the original undo; its additional containers are table-owned.
			descriptions.show(publication.metadata.Load())
		}
	}
	size += descriptions.extra(&borrowedDescriptions)
	if topology := t.topology.Load(); topology != nil {
		size += uint(cap(topology.retirementDependencies)) * uint(unsafe.Sizeof((<-chan struct{})(nil)))
	}
	if initial := t.Allocator; initial != nil {
		size += uint(unsafe.Sizeof(*initial)) + uint(len(initial.Table)+len(initial.Epoch))
	}
	if current := t.allocator.Load(); current != nil && current != t.Allocator {
		size += uint(unsafe.Sizeof(*current)) + uint(len(current.Table)+len(current.Epoch))
	}
	size += t.writeAdmission.metadataMemory()
	size += uint(t.triggerMemoryBytes.Load())
	size += uint(t.foreignMemoryBytes.Load())
	size += uint(t.checkMemoryBytes.Load())
	if t.publishedName.Load() != nil {
		// The published descriptor shares Name's string payload.
		size += uint(unsafe.Sizeof(""))
	}
	for name := range t.DroppedColumns {
		size += 64 + uint(len(name))
	}
	for edge := t.cacheTriggerSources.Load(); edge != nil; edge = edge.next {
		size += uint(unsafe.Sizeof(*edge))
	}
	size += uint(cap(t.LogicalIndexes)) * uint(unsafe.Sizeof(logicalIndexDeclaration{}))
	for _, index := range t.LogicalIndexes {
		size += index.memory()
	}
	size += uint(cap(t.Unique)) * uint(unsafe.Sizeof(uniqueKey{}))
	for _, key := range t.Unique {
		size += uint(cap(key.Cols)) * uint(unsafe.Sizeof(""))
	}
	size += uint(cap(t.Columns)) * uint(unsafe.Sizeof((*column)(nil)))
	var declarationPayloads map[scm.Scmer]struct{}
	for _, c := range t.Columns {
		if c.generatedIDs != nil {
			size += uint(unsafe.Sizeof(*c.generatedIDs))
		}
		size += uint(unsafe.Sizeof(*c)) + uint(len(c.Name)+len(c.visibleName)+len(c.Typ)+len(c.Collation)+len(c.Comment)+len(c.DefaultExpression)+len(c.DefaultName))
		size += uint(cap(c.Typdimensions)) * uint(unsafe.Sizeof(int(0)))
		size += uint(cap(c.EnumValues)) * uint(unsafe.Sizeof(""))
		for _, label := range c.EnumValues {
			size += uint(len(label))
		}
		for key, value := range c.DeclarationProperties {
			size += 64 + uint(len(key)) + scm.ComputeSize(value)
		}
		// As with shard bookkeeping, map entry/bucket overhead is an estimate.
		size += 64 * uint(len(c.InitialValues))
		for uuid := range c.InitialValues {
			size += uint(len(uuid))
		}
		// SHOW borrows these declaration payloads. Charge their retained data
		// once at the column owner, including a shared frozen ADD/default value.
		for _, value := range []scm.Scmer{c.Default, c.OnUpdate, c.InitialValue} {
			bytes := scm.ComputeSize(value)
			if bytes <= uint(unsafe.Sizeof(value)) {
				continue
			}
			if declarationPayloads == nil {
				declarationPayloads = make(map[scm.Scmer]struct{})
			}
			if _, charged := declarationPayloads[value]; !charged {
				declarationPayloads[value] = struct{}{}
				size += bytes - uint(unsafe.Sizeof(value))
			}
		}

		if stats := c.PlannerStats.Load(); stats != nil && stats.KeyFrequency != nil {
			frequency := stats.KeyFrequency
			size += uint(unsafe.Sizeof(*frequency)) + uint(cap(frequency.top))*uint(unsafe.Sizeof(keyFrequencyEntry{}))
		}
	}
	if names := t.columnNamesSnapshot.Load(); names != nil {
		size += uint(cap(names.declarations)) * uint(unsafe.Sizeof((*column)(nil)))
		// Ordinals extend the existing name-directory entries. Names still
		// borrow column strings; there is no second column lookup directory.
		size += names.initialBytes
		size += uint(len(names.exact)+len(names.folded)) * uint(unsafe.Sizeof(int(0)))
	}
	if snapshot := t.showColumnsSnapshot.Load(); snapshot != nil && snapshot.metadata != nil {
		size += uint(unsafe.Sizeof(*snapshot))
		if previous := snapshot.metadata.catalogPrevious; previous != nil {
			// A pending constraint delta shares column data, UNIQUE rows and old
			// constraint row payloads. Only these immutable descriptor/wrapper roots
			// remain additional owners until the database version is published.
			size += uint(unsafe.Sizeof(*previous)) + uint(unsafe.Sizeof(*previous.metadata))
			size += uint(len(previous.metadata.declarations.Slice())+len(previous.metadata.constraints.Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
			size += uint(len(previous.metadata.constraints.Slice()[3].Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
			if len(previous.metadata.constraints.Slice()) == 6 {
				size += uint(len(previous.metadata.constraints.Slice()[5].Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
			}
		}
		if directory := snapshot.metadata.foreignByID; directory != nil {
			size += directory.metadataMemory()
		}
		if previous := snapshot.metadata.catalogPrevious; previous != nil && previous.metadata.foreignByID != snapshot.metadata.foreignByID && previous.metadata.foreignByID != nil {
			size += previous.metadata.foreignByID.metadataMemory()
		}
		size += uint(unsafe.Sizeof(*snapshot.metadata))
		if snapshot.metadata.columns != nil {
			// Names borrow the column strings; charge only the new pointer array.
			size += uint(cap(snapshot.metadata.columns.names)) * uint(unsafe.Sizeof(""))
			size += uint(unsafe.Sizeof(snapshot.metadata.columns.rawDistinctEstimates)) + uint(cap(snapshot.metadata.columns.rawDistinctEstimates))*uint(unsafe.Sizeof(uint64(0)))
		}
		// Descriptive data survives statistics renders. Count each owned wrapper
		// or formatted type once even while current SHOW and the schema-owned
		// descriptor share it, and retain the charge after those renders diverge.
		renderPayloads := make(map[scm.Scmer]struct{})
		chargeRows := func(rows scm.Scmer) {
			if rows.IsNil() {
				return
			}
			size += uint(len(rows.Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
			for _, row := range rows.Slice() {
				fields := row.Slice()
				size += uint(len(fields)) * uint(unsafe.Sizeof(scm.Scmer{}))
				for field := 0; field < len(fields); field += 2 {
					switch fields[field].String() {
					case "Dimensions", "EnumValues", "Properties":
						value := fields[field+1]
						if _, charged := renderPayloads[value]; !charged {
							renderPayloads[value] = struct{}{}
							size += uint(len(value.Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
						}
					}
				}
				// The native description owns formatted Type text only for dimensions.
				if len(fields[9].Slice()) != 0 {
					if _, charged := renderPayloads[fields[3]]; !charged {
						renderPayloads[fields[3]] = struct{}{}
						size += uint(len(fields[3].String()))
					}
				}
			}
		}
		chargeRows(snapshot.metadata.columnRows)
		if declaration := snapshot.metadata.declarations; !declaration.IsNil() {
			fields := declaration.Slice()
			size += uint(len(fields)) * uint(unsafe.Sizeof(scm.Scmer{}))
			chargeRows(fields[1])
		}

		if rows := snapshot.metadata.indexRows; rows.IsSlice() {
			size += scm.ComputeSize(rows)
		}
		if snapshot.metadata.constraints != emptyTableConstraints {
			// The field is already included in the wrapper; only its retained
			// payload belongs here. Empty metadata is one shared package value.
			if bytes := scm.ComputeSize(snapshot.metadata.constraints); bytes > uint(unsafe.Sizeof(scm.Scmer{})) {
				size += bytes - uint(unsafe.Sizeof(scm.Scmer{}))
			}
		}
	}
	return size
}

// increases PartitioningScore for a set of columns
func (t *table) AddPartitioningScore(cols []string, rangeAccess bool) {
	for _, c := range t.columnDeclarations() {
		for _, col := range cols {
			if col == c.Name {
				c.partitioningTraffic.Add(1)
				if rangeAccess {
					c.partitioningRangeTraffic.Add(1)
				}
			}
		}
	}
}

func (m *PersistencyMode) MarshalJSON() ([]byte, error) {
	if *m == Memory {
		return []byte("\"memory\""), nil
	}
	if *m == Sloppy {
		return []byte("\"sloppy\""), nil
	}
	if *m == Logged {
		return []byte("\"logged\""), nil
	}
	if *m == Safe {
		return []byte("\"safe\""), nil
	}
	if *m == Cache {
		return []byte("\"cache\""), nil
	}
	return nil, errors.New("unknown persistency mode")
}

func (m *PersistencyMode) UnmarshalJSON(data []byte) error {
	var str string
	err := json.Unmarshal(data, &str)
	if err != nil {
		return err
	}
	if str == "memory" {
		*m = Memory
		return nil
	}
	if str == "sloppy" {
		*m = Sloppy
		return nil
	}
	if str == "logged" {
		*m = Logged
		return nil
	}
	if str == "safe" {
		*m = Safe
		return nil
	}
	if str == "cache" {
		*m = Cache
		return nil
	}
	return errors.New("unknown persistency mode: " + str)
}

func getForeignKeyMode(val scm.Scmer) foreignKeyMode {
	if val.IsNil() {
		return RESTRICT
	}
	switch scm.String(val) {
	case "restrict":
		return RESTRICT
	case "cascade":
		return CASCADE
	case "set null":
		return SETNULL
	default:
		panic("unknown update mode: " + scm.String(val))
	}
}

type tableShowColumnsSnapshot struct {
	value              scm.Scmer
	plannerValue       scm.Scmer
	plannerFingerprint uint64
	filterSchema       uint64 // stable column semantics, independent of row statistics
	rowEstimate        uint
	metadata           *tableShowColumnsSnapshotMetadata
}

type tableShowColumnsSnapshotMetadata struct {
	header                    *schemaMetadataHeader
	description               *schemaTableDescription
	logicalIndexes            []logicalIndexDeclaration
	indexRows                 scm.Scmer
	catalogVersion            uint64
	catalogPrevious           *tableShowColumnsSnapshot
	plannerColumnsFingerprint uint64
	columns                   *tableShowColumnsMetadata
	columnNames               *tableColumnNamesSnapshot
	statistics                *tableStatisticsSnapshot
	foreignByID               *tableForeignMetadata
	storageConstraints        scm.Scmer // native physical dependency vectors
	constraints               scm.Scmer // immutable declarations, replaced only by schema-owned DDL
	columnRows                scm.Scmer // same full SHOW payload, retained during rendered-value invalidation
	declarations              scm.Scmer // one schema-owned column/constraint publication, independent of statistics
}

func plannerFingerprintMix(fingerprint, value uint64) uint64 {
	fingerprint ^= value + 0x9e3779b97f4a7c15 + (fingerprint << 6) + (fingerprint >> 2)
	return fingerprint
}

func plannerFingerprintString(fingerprint uint64, value string) uint64 {
	for i := 0; i < len(value); i++ {
		fingerprint = plannerFingerprintMix(fingerprint, uint64(value[i]))
	}
	return plannerFingerprintMix(fingerprint, uint64(len(value)))
}

// plannerMagnitudeBucket groups positive estimates by powers of two. Cost
// choices should survive ordinary rebuild noise while still being reconsidered
// when a table, distinct domain, or value width changes order of magnitude.
func plannerMagnitudeBucket(value uint64) uint64 {
	return uint64(bits.Len64(value))
}

func plannerFractionBucket(value float64) uint64 {
	if math.IsNaN(value) {
		return 0
	}
	if value <= 0 {
		return 1
	}
	if value >= 1 {
		return 10
	}
	return 2 + uint64(value*8)
}

func plannerWidthBucket(value float64) uint64 {
	if math.IsNaN(value) || value <= 0 {
		return 0
	}
	if math.IsInf(value, 1) {
		return ^uint64(0)
	}
	_, exponent := math.Frexp(value)
	return uint64(int64(exponent) + 1<<31)
}

func plannerColumnFingerprint(fingerprint uint64, c *column, distinctEstimate uint64, stats *columnPlannerStatistics) uint64 {
	fingerprint = plannerFingerprintString(fingerprint, c.Name)
	fingerprint = plannerFingerprintString(fingerprint, c.Typ)
	fingerprint = plannerFingerprintMix(fingerprint, plannerMagnitudeBucket(distinctEstimate))
	if stats == nil {
		return plannerFingerprintMix(fingerprint, 0)
	}
	fingerprint = plannerFingerprintMix(fingerprint, 1)
	fingerprint = plannerFingerprintString(fingerprint, stats.Source)
	fingerprint = plannerFingerprintMix(fingerprint, plannerFractionBucket(stats.Confidence))
	fingerprint = plannerFingerprintMix(fingerprint, plannerFractionBucket(stats.NullFraction))
	return plannerFingerprintMix(fingerprint, plannerWidthBucket(stats.AverageValueBytes))
}

func plannerStatisticsFingerprint(rowEstimate, columnsFingerprint uint64) uint64 {
	return plannerFingerprintMix(columnsFingerprint, plannerMagnitudeBucket(rowEstimate))
}

type tableShowColumnsMetadata struct {
	names                []string
	distinctEstimates    []uint64
	rawDistinctEstimates []uint64 // full SHOW's original marginal estimator, before display/domain normalization
	plannerStatistics    []*columnPlannerStatistics
}

type tableColumnNamesSnapshot struct {
	declarations            []*column // immutable directory; column fields retain existing ownership
	hasDeclaredComputations bool
	initialByShard          map[uuid.UUID]*nativeColumnInitialInput
	appendedInitialInput    *nativeColumnInitialInput
	initialBytes            uint
	exact                   map[string]tableColumnName
	visible                 map[string]tableColumnName
	folded                  map[string]tableColumnName
}

// Name and ordinal are frozen together at declaration publication. The ordinal
// addresses the matching full SHOW payload, never mutable column fields.
type tableColumnName struct {
	name        string
	ordinal     int
	computed    bool
	computation scm.Scmer // immutable declared input names and closed pure procedure
}

func (t *table) buildShowColumnsSnapshot(rowEstimate uint, columnNames *tableColumnNamesSnapshot) *tableShowColumnsSnapshot {
	if columnNames == nil {
		columnNames = t.buildColumnNamesSnapshot(t.Columns, nil) // unpublished constructor or schema mutation owner
	}
	columns := columnNames.declarations
	// Costing may price native rows without inspecting or invoking opaque
	// callbacks. Publish their declaration presence with the same snapshot.
	hasReadProgram := t.hasReadProgram(columns)
	result := make([]scm.Scmer, len(columns))
	plannerColumns := scm.NewFastDictValue(len(columns))
	plannerColumnsFingerprint := uint64(0x6a09e667f3bcc909)
	names := make([]string, len(columns))
	distinctEstimates := make([]uint64, len(columns))
	rawDistinctEstimates := make([]uint64, len(columns))
	plannerStatistics := make([]*columnPlannerStatistics, len(columns))
	filterSchema := storedColumnFilterSchema(t.Collation, columns)
	for i, c := range columns {
		names[i] = c.displayName()
		keyType := ""
		for _, uk := range t.Unique {
			for _, col := range uk.Cols {
				if col == c.Name {
					if uk.Id == "PRIMARY" {
						keyType = "PRI"
					} else if keyType == "" {
						keyType = "UNI"
					}
				}
			}
		}
		distinctEstimate := atomic.LoadUint64(&c.DistinctEstimate)
		rawDistinctEstimates[i] = distinctEstimate
		if distinctEstimate == 0 {
			distinctEstimate = uint64(rowEstimate)
		}
		plannerStatistics[i] = c.PlannerStats.Load()
		distinctEstimate = integerDomainDistinctEstimate(distinctEstimate, c.Typ, plannerStatistics[i])
		distinctEstimates[i] = distinctEstimate
		plannerColumnsFingerprint = plannerColumnFingerprint(
			plannerColumnsFingerprint, c, distinctEstimate, plannerStatistics[i])
		result[i] = c.show(keyType, distinctEstimate, rowEstimate, plannerStatistics[i])
		plannerStatsValue := plannerColumnStatisticsValue(distinctEstimate, plannerStatistics[i], c.Typ)
		plannerColumns.Set(scm.NewString(c.Name), plannerStatsValue, nil)
		if folded := scm.CaseFoldKey(c.Name); folded != c.Name {
			plannerColumns.Set(scm.NewString(folded), plannerStatsValue, nil)
		}
	}
	plannerColumnsValue := scm.NewFastDict(plannerColumns)
	plannerRoot := scm.NewFastDictValue(3)
	plannerRoot.Set(scm.NewString("row_count"), scm.NewInt(int64(rowEstimate)), nil)
	plannerRoot.Set(scm.NewString("columns"), plannerColumnsValue, nil)
	plannerRoot.Set(scm.NewString("has_read_program"), scm.NewBool(hasReadProgram), nil)
	plannerValue := scm.NewFastDict(plannerRoot)
	snapshot := &tableShowColumnsSnapshot{
		value:              scm.NewSlice(result),
		plannerValue:       plannerValue,
		plannerFingerprint: plannerStatisticsFingerprint(uint64(rowEstimate), plannerColumnsFingerprint),
		filterSchema:       filterSchema,
		rowEstimate:        rowEstimate,
		metadata: &tableShowColumnsSnapshotMetadata{
			plannerColumnsFingerprint: plannerColumnsFingerprint,
			columns: &tableShowColumnsMetadata{
				names:                names,
				distinctEstimates:    distinctEstimates,
				rawDistinctEstimates: rawDistinctEstimates,
				plannerStatistics:    plannerStatistics,
			},
			columnNames: columnNames,
			columnRows:  scm.NewSlice(result),
			constraints: emptyTableConstraints,
		},
	}
	snapshot.metadata.description = buildSchemaTableDescription(columns, snapshot.metadata.columnRows)
	if current := t.showColumnsSnapshot.Load(); current != nil {
		snapshot.metadata.header = current.metadata.header
		snapshot.metadata.catalogVersion = current.metadata.catalogVersion
		snapshot.metadata.catalogPrevious = current.metadata.catalogPrevious
		snapshot.metadata.statistics = current.metadata.statistics
		snapshot.metadata.logicalIndexes = current.metadata.logicalIndexes
		snapshot.metadata.indexRows = current.metadata.indexRows
		snapshot.metadata.constraints = current.metadata.constraints
		snapshot.metadata.storageConstraints = current.metadata.storageConstraints
		snapshot.metadata.foreignByID = current.metadata.foreignByID
		snapshot.metadata.declarations = current.metadata.declarations
	} else {
		snapshot.metadata.header = t.schemaMetadataHeader()
		snapshot.metadata.declarations = buildTableDeclarations(snapshot.metadata.columnRows, snapshot.metadata.constraints)
	}
	return snapshot
}

func (t *table) hasReadProgram(columns []*column) bool {
	if t.OnInit.Load() != nil {
		return true
	}
	for _, c := range columns {
		if isRuntimeComputedColumn(c) || !c.OrcMapReduceFn.IsNil() {
			return true
		}
	}
	return false
}

// Program constructors own declaration mutation here, before invoking callbacks.
// A fresh callback identity can change its recipe without changing this fact.
// Retain the complete immutable snapshot when the published fact is unchanged;
// transitions still use the existing full publication and statistics CAS owner.
func (t *table) publishReadProgramSnapshot() {
	hasReadProgram := t.hasReadProgram(t.Columns)
	if current := t.showColumnsSnapshot.Load(); current != nil && !current.plannerValue.IsNil() {
		published, exists := current.plannerValue.FastDict().Get(scm.NewString("has_read_program"))
		if exists && published.IsBool() && published.Bool() == hasReadProgram {
			return
		}
	}
	t.publishShowColumnsSnapshot(false)
}

// buildTableDeclarations copies only the descriptive fields of an immutable
// SHOW render. Value payloads belong to that render or the native declarations;
// no statistics, data traversal, SQL rules or catalog capabilities are added.
// Schema mutation owners call it before publishing columns and constraints.
func buildTableDeclarations(rows, constraints scm.Scmer) scm.Scmer {
	columns := make([]scm.Scmer, len(rows.Slice()))
	for index, row := range rows.Slice() {
		fields := row.Slice()
		length := 0
		for field := 0; field < len(fields); field += 2 {
			if !columnDescriptionStatistic(fields[field].String()) {
				length += 2
			}
		}
		declaration := make([]scm.Scmer, 0, length)
		for field := 0; field < len(fields); field += 2 {
			if !columnDescriptionStatistic(fields[field].String()) {
				declaration = append(declaration, fields[field], fields[field+1])
			}
		}
		columns[index] = scm.NewSlice(declaration)
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("columns"), scm.NewSlice(columns),
		scm.NewString("constraints"), constraints,
	})
}

func columnDescriptionStatistic(name string) bool {
	switch name {
	case "DistinctEstimate", "RowEstimate", "StatisticsKnown", "StatisticsConfidence", "StatisticsSource", "DistinctEstimateSource", "NullFraction", "MinEstimate", "MaxEstimate", "AverageValueBytes":
		return true
	default:
		return false
	}
}

// Private declaration producers supply their actual committed predecessor.
// Public constructor/load/publication owners pass nil; no private sparse input
// is registered in public storage or reconstructed by a row reader.
func (t *table) buildColumnNamesSnapshot(columns []*column, public *tableColumnNamesSnapshot) *tableColumnNamesSnapshot {
	if t.publishedName.Load() == nil {
		// The first column-directory publication belongs to the unpublished
		// constructor/load. Later publications retain RENAME's immutable name.
		name := t.Name
		t.publishedName.CompareAndSwap(nil, &name)
	}
	exact := make(map[string]tableColumnName, len(columns))
	renamed := false
	folded := make(map[string]tableColumnName, len(columns))
	hasDeclaredComputations := false
	var initialByShard map[uuid.UUID]*nativeColumnInitialInput
	var appendedInput *nativeColumnInitialInput
	var initialBytes uint
	for i, c := range columns {
		if !isRuntimeComputedColumn(c) && c.ComputorDefinition == nil {
			// Private appends have no public main storage. Their rows may already
			// be realized original-T replacements, so this input provides only the
			// sparse main side, never a default for those delta payloads. The
			// actual constant extents below remain authoritative where present.
			if public != nil {
				if _, exists := public.exact[c.Name]; !exists {
					if appendedInput == nil {
						appendedInput = &nativeColumnInitialInput{fields: make(map[string]nativeColumnInitialValue)}
						initialBytes += uint(unsafe.Sizeof(*appendedInput)) + 64
					}
					appendedInput.fields[c.Name] = nativeColumnInitialValue{main: new(StorageSparse)}
					initialBytes += 128 + uint(unsafe.Sizeof(StorageSparse{}))
				}
			}
			value := c.InitialValue
			if c.recoverPersisted != nil && !value.IsNil() {
				value = c.recoverPersisted(value)
			}
			for id, extent := range c.InitialValues {
				identity, err := uuid.Parse(id)
				if err != nil {
					panic("invalid native column initialization identity")
				}
				if initialByShard == nil {
					initialByShard = make(map[uuid.UUID]*nativeColumnInitialInput)
					initialBytes += 64
				}
				input := initialByShard[identity]
				if input == nil {
					input = &nativeColumnInitialInput{fields: make(map[string]nativeColumnInitialValue)}
					initialByShard[identity] = input
					initialBytes += 128 + uint(unsafe.Sizeof(*input)) + 64
				}
				input.fields[c.Name] = nativeColumnInitialValue{columnRecoveryValue: columnRecoveryValue{Value: value, columnInitialExtent: extent}, main: &StorageConst{value: value, count: uint64(extent.MainRows)}}
				initialBytes += 128 + uint(unsafe.Sizeof(StorageConst{})) + scm.ComputeSize(value) - uint(unsafe.Sizeof(scm.Scmer{}))
			}
		}
		computed := c.ComputorDefinition != nil
		hasDeclaredComputations = hasDeclaredComputations || computed
		entry := tableColumnName{name: c.Name, ordinal: i, computed: computed}
		if computed {
			entry.computation = scm.NewSlice([]scm.Scmer{showStringSlice(c.ComputorInputCols), c.Computor})
		}
		exact[c.Name] = entry
		renamed = renamed || c.displayName() != c.Name
		foldedName := scm.CaseFoldKey(c.displayName())
		if _, exists := folded[foldedName]; !exists {
			folded[foldedName] = entry
		}
	}
	if appendedInput != nil {
		for _, input := range initialByShard {
			for name, value := range appendedInput.fields {
				if _, exists := input.fields[name]; !exists {
					input.fields[name] = value
					initialBytes += 128
				}
			}
		}
	}
	visible := exact
	if renamed {
		visible = make(map[string]tableColumnName, len(columns))
		for _, c := range columns {
			visible[c.displayName()] = exact[c.Name]
		}
		initialBytes += 64 + uint(len(visible))*uint(unsafe.Sizeof(tableColumnName{}))
	}
	return &tableColumnNamesSnapshot{declarations: append([]*column(nil), columns...), exact: exact, visible: visible, folded: folded, hasDeclaredComputations: hasDeclaredComputations, initialByShard: initialByShard, appendedInitialInput: appendedInput, initialBytes: initialBytes}
}

func (t *table) publishColumnNamesSnapshot() *tableColumnNamesSnapshot {

	snapshot := t.buildColumnNamesSnapshot(t.Columns, nil)
	t.columnNamesSnapshot.Store(snapshot)
	return snapshot
}

// Constraint descriptions are declaration metadata, not access-index catalogs.
// The complete value owns all its column-name slices. It is built only by an
// unpublished constructor/load or the database schema mutation owner.
var emptyTableConstraints = scm.NewSlice([]scm.Scmer{
	scm.NewString("Unique"), scm.NewSlice(nil),
	scm.NewString("ForeignKeys"), scm.NewSlice(nil),
})

func uniqueConstraintMetadata(definitions []uniqueKey) []scm.Scmer {
	keys := make([]scm.Scmer, len(definitions))
	for i, key := range definitions {
		keys[i] = scm.NewSlice([]scm.Scmer{
			scm.NewString("Id"), scm.NewString(key.Id),
			scm.NewString("Cols"), showStringSlice(key.Cols),
			scm.NewString("constraint_name"), scm.NewString(key.ConstraintName),
			scm.NewString("nulls_not_distinct"), scm.NewBool(key.NullsNotDistinct),
		})
	}
	return keys
}

func (t *table) buildConstraintMetadata(foreignDeclarations []foreignKey) scm.Scmer {
	if len(t.Unique) == 0 && len(foreignDeclarations) == 0 && len(t.Checks) == 0 {
		return emptyTableConstraints
	}
	keys := uniqueConstraintMetadata(t.Unique)
	for i, key := range t.Unique {
		if indexOwnsKey(t.LogicalIndexes, key.Id) {
			keys[i] = scm.NewSlice(append(keys[i].Slice(), scm.NewString("standalone_index"), scm.NewBool(true)))
		}
	}
	constraints := []scm.Scmer{
		scm.NewString("Unique"), scm.NewSlice(keys),
		scm.NewString("ForeignKeys"), t.buildForeignConstraintMetadata(foreignDeclarations),
	}
	if len(t.Checks) != 0 {
		constraints = append(constraints, scm.NewString("Checks"), checkConstraintMetadata(t.Checks, false))
	}
	return scm.NewSlice(constraints)
}

// Foreign descriptions consume only explicit declarations and this admitted
// endpoint's stable name. Public amendments can build them outside schema locks
// without reading or rebuilding unrelated UNIQUE metadata.
func (t *table) buildForeignConstraintMetadata(foreignDeclarations []foreignKey) scm.Scmer {
	foreign := make([]scm.Scmer, 0, len(foreignDeclarations))
	// Self references can occur twice in the existing native endpoint directory.
	// List each declaration once, without changing that enforcement directory.
	seen := make(map[[3]string]bool, len(foreignDeclarations))
	for _, key := range foreignDeclarations {
		identity := [3]string{key.Id, key.Tbl1, key.Tbl2}
		if seen[identity] {
			continue
		}
		seen[identity] = true
		role, other := "referenced", key.Tbl1
		local, remote := key.Cols2, key.Cols1
		if key.Tbl1 == t.Name {
			role, other = "referencing", key.Tbl2
			local, remote = key.Cols1, key.Cols2
		}
		fields := []scm.Scmer{
			scm.NewString("Id"), scm.NewString(key.Id),
			scm.NewString("Role"), scm.NewString(role),
			scm.NewString("LocalColumns"), showStringSlice(local),
			scm.NewString("OtherTable"), scm.NewString(other),
			scm.NewString("OtherColumns"), showStringSlice(remote),
			scm.NewString("UpdateMode"), scm.NewString(showForeignKeyMode(key.Updatemode)),
			scm.NewString("DeleteMode"), scm.NewString(showForeignKeyMode(key.Deletemode)),
		}
		if key.Untrusted || key.Disabled {
			fields = append(fields, scm.NewString("Enabled"), scm.NewBool(!key.Disabled), scm.NewString("Trusted"), scm.NewBool(!key.Untrusted && !key.Disabled))
		}
		foreign = append(foreign, scm.NewSlice(fields))
	}
	return scm.NewSlice(foreign)
}

// Constraints borrows one immutable catalog publication. It never acquires a
// schema/table/shard lock, visits storage, rebuilds metadata, or updates counters.
func (t *table) Constraints() scm.Scmer {
	if t != nil {
		if snapshot := t.acceptedSchemaMetadata(nil, t.catalogVisibleMetadata); snapshot != nil && !snapshot.metadata.constraints.IsNil() {
			return snapshot.metadata.constraints
		}
	}
	return emptyTableConstraints
}

// publishShowColumnsSnapshot constructs declarations only when its caller owns
// database schema mutation (or an unpublished constructor/load). Maintenance and
// lazy refresh carry forward immutable constraint metadata; they never inspect
// mutable Foreign slices or acquire a catalog lock.
func (t *table) publishShowColumnsSnapshot(constraintsChanged bool) scm.Scmer {
	return t.publishShowColumnsSnapshotData(constraintsChanged, scm.NewNil())
}

// Imported unchanged logical cuts may retain ONLY their admitted descriptive
// DATA token. Every physical/name/reader/statistics wrapper is still built and
// published by this same owner. Normal declaration publishers always pass nil.
func (t *table) publishShowColumnsSnapshotData(constraintsChanged bool, declarations scm.Scmer) scm.Scmer {
	if constraintsChanged {
		t.refreshForeignMemoryLocked()
		t.refreshCheckMemoryLocked()
	}
	for {
		current := t.showColumnsSnapshot.Load()
		snapshot := t.buildShowColumnsSnapshot(t.CountEstimate(), nil)
		snapshot.metadata.header = t.schemaMetadataHeader()
		if constraintsChanged {
			snapshot.metadata.logicalIndexes = t.LogicalIndexes
			snapshot.metadata.indexRows = logicalIndexRows(t.LogicalIndexes, snapshot.metadata.columnNames)
			snapshot.metadata.constraints = t.buildConstraintMetadata(t.Foreign)
			snapshot.metadata.storageConstraints = snapshot.metadata.constraints
			snapshot.metadata.foreignByID = buildForeignMetadataDirectory(snapshot.metadata.constraints)
			// Registered declaration publishers own schema/endpoint admission.
			// A referenced endpoint's name change must acquire this table too;
			// its immutable name/column packets therefore remain stable here.
			// Unregistered constructors get their selected projection at their
			// actual namespace publication; load also performs one final pass.
			if t.schema != nil && t.schema.tables != nil && t.schema.tables.Get(t.Name) == t {
				snapshot, _ = t.projectConstraintNames(snapshot, nil, nil)
			}
		}
		if declarations.IsNil() {
			snapshot.metadata.declarations = buildTableDeclarations(snapshot.metadata.columnRows, snapshot.metadata.constraints)
		} else {
			snapshot.metadata.declarations = declarations
		}
		if constraintsChanged {
			t.columnNamesSnapshot.Store(snapshot.metadata.columnNames)
			t.showColumnsSnapshot.Store(snapshot)
		} else {
			// A column-only schema publication must not overwrite a newer owner.
			if !t.showColumnsSnapshot.CompareAndSwap(current, snapshot) {
				continue
			}
			var oldNames *tableColumnNamesSnapshot
			if current != nil {
				oldNames = current.metadata.columnNames
			}
			// DDL can already have published its new name directory while building
			// its full snapshot. Never replace that directory with an older render.
			t.columnNamesSnapshot.CompareAndSwap(oldNames, snapshot.metadata.columnNames)
		}
		t.publishSchemaDescription(snapshot)
		t.publishPlannerStatsToken()
		return snapshot.value
	}
}

// A rollback can reuse its actual semantic predecessor only when every
// restored physical column still has the captured immutable header/ordinal and
// public name. Independent runtime additions/removals instead need a composed
// successor; equal field values alone never authorize reuse of a publication.
func restoredColumnSourcesMatch(columns []*column, previous *tableColumnNamesSnapshot) bool {
	if previous == nil || len(columns) != len(previous.declarations) {
		return false
	}
	for i, c := range columns {
		// The original immutable profile is attested by the journal. A header
		// which NOW acquired a mutable runtime role cannot retain that proof.
		if c.IsTemp || c.RuntimeOnly || isRuntimeComputedColumn(c) {
			return false
		}
		if c != previous.declarations[i] {
			return false
		}
		physical, exact := previous.exact[c.Name]
		visible, named := previous.visible[c.displayName()]
		if !exact || !named || physical.name != c.Name || physical.ordinal != i || visible.ordinal != i || physical.computed != (c.ComputorDefinition != nil) {
			return false
		}
	}
	return true
}

// Only the original schema journal's restoration owner calls this publisher
// after restoring logical fields under schemalock. Reuse its semantic packet,
// never its old SHOW/statistics wrapper. Runtime columns and programs retain
// their ordinary independent owner and current generation.
func (t *table) publishRestoredShowColumnsSnapshot(names *tableColumnNamesSnapshot, before *tableShowColumnsSnapshot, mutableColumnSources bool) {
	if before == nil || before.metadata == nil || names != before.metadata.columnNames {
		panic("schema metadata restoration lost its captured column publication")
	}
	t.refreshForeignMemoryLocked()
	t.refreshCheckMemoryLocked()
	reuse := !mutableColumnSources && restoredColumnSourcesMatch(t.Columns, names)
	if !reuse {
		names = nil
	}
	for {
		current := t.showColumnsSnapshot.Load()
		rows := t.CountEstimate()
		if current != nil {
			rows = current.rowEstimate
		}
		snapshot := t.buildShowColumnsSnapshot(rows, names)
		// The original schema undo owns logical constraints. Independent runtime
		// trigger programs do not replace this column/constraint description.
		snapshot.metadata.header = before.metadata.header
		snapshot.metadata.logicalIndexes = before.metadata.logicalIndexes
		snapshot.metadata.indexRows = before.metadata.indexRows
		snapshot.metadata.constraints = before.metadata.constraints
		snapshot.metadata.storageConstraints = before.metadata.storageConstraints
		snapshot.metadata.foreignByID = before.metadata.foreignByID
		if reuse {
			snapshot.metadata.declarations = before.metadata.declarations
		} else {
			snapshot.metadata.declarations = buildTableDeclarations(snapshot.metadata.columnRows, snapshot.metadata.constraints)
		}
		if !t.showColumnsSnapshot.CompareAndSwap(current, snapshot) {
			continue
		}
		// The schema lock excludes column publishers. Statistics may replace
		// the wrapper but carry this same directory and declaration root.
		t.columnNamesSnapshot.Store(snapshot.metadata.columnNames)
		t.publishSchemaDescription(snapshot)
		t.publishPlannerStatsToken()
		return
	}
}

// refreshShowColumnsStatistics publishes estimates while retaining the exact
// schema-owned description. Maintenance never reconstructs declaration facts
// from mutable columns or combines them with a different constraint revision.
func (t *table) refreshShowColumnsStatistics() scm.Scmer {
	for {
		current := t.showColumnsSnapshot.Load()
		var names *tableColumnNamesSnapshot
		if current != nil {
			names = current.metadata.columnNames
		}
		snapshot := t.buildShowColumnsSnapshot(t.CountEstimate(), names)
		if current != nil {
			snapshot.metadata.constraints = current.metadata.constraints
			snapshot.metadata.storageConstraints = current.metadata.storageConstraints
			snapshot.metadata.foreignByID = current.metadata.foreignByID
			snapshot.metadata.declarations = current.metadata.declarations
			snapshot.metadata.description = current.metadata.description
		}
		if t.showColumnsSnapshot.CompareAndSwap(current, snapshot) {
			t.columnNamesSnapshot.CompareAndSwap(names, snapshot.metadata.columnNames)
			t.publishPlannerStatsToken()
			t.publishSchemaMetadata()
			visible := t.catalogVisibleMetadata()
			if visible.value.IsNil() {
				return visible.metadata.columnRows
			}
			return visible.value
		}
	}
}

// Declarations borrows one immutable endpoint publication and adds its existing
// semantic input lifetime/visibility facts. No native owner capability, lazy
// schema construction or row/storage access enters the descriptive packet.
func (t *table) Declarations(tx *TxContext) scm.Scmer {
	if t == nil {
		return scm.NewNil()
	}
	snapshot := t.descriptiveMetadataForTx(tx)
	if snapshot == nil || snapshot.metadata == nil {
		return scm.NewNil()
	}
	// These pure input facts describe this actual native generation,
	// never its owner capability. A caller-owned source still needs
	// its invocation after COMMIT; an unpublished public source needs
	// its original transaction. The common logical lifetime owner
	// excludes both from stateless maintained computations.
	committed := t.committedAt(t.schema.catalogView().version)
	callerInput := t.callerRelationScope() != nil
	if committed && !callerInput {
		return snapshot.metadata.declarations
	}
	declarations := snapshot.metadata.declarations.Slice()
	extra := 0
	if !committed {
		extra += 2
	}
	if callerInput {
		extra += 2
	}
	result := make([]scm.Scmer, len(declarations), len(declarations)+extra)
	copy(result, declarations)
	if !committed {
		result = append(result, scm.NewString("visibility"), scm.NewString("transaction"))
	}
	if callerInput {
		result = append(result, scm.NewString("lifetime"), scm.NewString("invocation"))
	}
	return scm.NewSlice(result)
}

func (t *table) invalidateShowColumnsSnapshot() {
	names := t.publishColumnNamesSnapshot()
	// Invalidation already constructs complete declarations for point reads.
	// Publish that complete render too: lazy readers must never reconstruct
	// mutable declarations without their DDL owner or pay a second render.
	for {
		current := t.showColumnsSnapshot.Load()
		snapshot := t.buildShowColumnsSnapshot(t.CountEstimate(), names)
		snapshot.metadata.header = t.schemaMetadataHeader()
		snapshot.metadata.declarations = buildTableDeclarations(snapshot.metadata.columnRows, snapshot.metadata.constraints)
		if t.showColumnsSnapshot.CompareAndSwap(current, snapshot) {
			t.publishSchemaDescription(snapshot)
			break
		}
	}
	t.publishPlannerStatsToken()
}

// ShowColumn borrows one immutable SHOW row from the same publication as its
// name directory. Lookup is O(1) in column count, with no locks, shard access,
// counters or lazy rendering. Constructors and DDL publish descriptions before
// exposing the table; an unpublished/missing declaration returns nil.
func (t *table) ShowColumn(name string, ignoreCase bool, tx *TxContext) scm.Scmer {
	if t == nil {
		return scm.NewNil()
	}
	snapshot := t.descriptiveMetadataForTx(tx)
	if snapshot == nil || snapshot.metadata == nil || snapshot.metadata.columnNames == nil {
		return scm.NewNil()
	}
	names := snapshot.metadata.columnNames
	resolved, ok := names.visible[name]
	if !ok && ignoreCase {
		resolved, ok = names.folded[scm.CaseFoldKey(name)]
	}
	if ok {
		if rows := snapshot.metadata.columnRows; !rows.IsNil() && resolved.ordinal < len(rows.Slice()) {
			return rows.Slice()[resolved.ordinal]
		}
	}
	return scm.NewNil()
}

// ShowComputation borrows a declared computation from the same immutable
// directory as ShowColumn. Runtime caches have no declaration and return nil.
// The closed pure function retains no invocation, session or transaction.
func (t *table) ShowComputation(name string, ignoreCase bool, tx *TxContext) scm.Scmer {
	if t == nil {
		return scm.NewNil()
	}
	snapshot := t.descriptiveMetadataForTx(tx)
	if snapshot == nil || snapshot.metadata == nil || snapshot.metadata.columnNames == nil {
		return scm.NewNil()
	}
	names := snapshot.metadata.columnNames
	resolved, ok := names.exact[name]
	if !ok && ignoreCase {
		resolved, ok = names.folded[scm.CaseFoldKey(name)]
	}
	if !ok || !resolved.computed {
		return scm.NewNil()
	}
	return resolved.computation
}

// ResolveColumnName reads immutable DDL metadata without scanning SHOW rows.
func (t *table) ResolveColumnName(name string, ignoreCase bool) (string, bool) {
	if t == nil {
		return "", false
	}
	snapshot := t.columnNamesSnapshot.Load()
	if snapshot == nil {
		snapshot = t.publishColumnNamesSnapshot()
	}
	if resolved, ok := snapshot.visible[name]; ok {
		return resolved.name, true
	}
	if ignoreCase {
		resolved, ok := snapshot.folded[scm.CaseFoldKey(name)]
		return resolved.name, ok
	}
	return "", false
}

func (t *table) ShowColumns(tx *TxContext) scm.Scmer {
	if t == nil {
		return scm.NewNil()
	}
	snapshot := t.descriptiveMetadataForTx(tx)
	if snapshot != nil && !snapshot.value.IsNil() {
		return snapshot.value
	}
	if snapshot != nil && snapshot.metadata != nil && !snapshot.metadata.columnRows.IsNil() {
		return snapshot.metadata.columnRows
	}
	// Only an unpublished native constructor/test table can lack a declaration
	// publication. Published and transactional metadata readers never render it.
	return t.refreshShowColumnsStatistics()
}

// PlannerStatistics returns one immutable, atomically published catalog value.
// The compiler can retain this value for its complete planning scope and use
// hashed column lookup without revisiting SHOW metadata.
func (t *table) PlannerStatistics() scm.Scmer {
	if t == nil {
		return scm.NewNil()
	}
	for {
		snapshot := t.showColumnsSnapshot.Load()
		if snapshot != nil && !snapshot.plannerValue.IsNil() {
			return snapshot.plannerValue
		}
		t.refreshShowColumnsStatistics()
	}
}

// PlannerStatisticsFingerprint identifies the coarse cost class of immutable
// statistics independently of its rebuild generation. It is computed once
// while publishing the snapshot, so cache revalidation remains O(1).
func (t *table) PlannerStatisticsFingerprint(includeFeedback bool) uint64 {
	if t == nil {
		return 0
	}
	for {
		snapshot := t.showColumnsSnapshot.Load()
		if snapshot != nil && !snapshot.plannerValue.IsNil() {
			if includeFeedback {
				return plannerFingerprintMix(snapshot.plannerFingerprint, t.filterFeedbackFingerprint())
			}
			return snapshot.plannerFingerprint
		}
		t.refreshShowColumnsStatistics()
	}
}

func plannerColumnStatisticsValue(distinctEstimate uint64, stats *columnPlannerStatistics, rawType string) scm.Scmer {
	known := stats != nil
	confidence := float64(0)
	source := "unknown"
	distinctSource := "fallback_row_count"
	nullFraction := scm.NewNil()
	minEstimate := scm.NewNil()
	maxEstimate := scm.NewNil()
	averageValueBytes := scm.NewNil()
	if stats != nil {
		confidence = stats.Confidence
		source = stats.Source
		distinctSource = "rebuild"
		nullFraction = scm.NewFloat(stats.NullFraction)
		minEstimate = stats.MinEstimate
		maxEstimate = stats.MaxEstimate
		averageValueBytes = scm.NewFloat(stats.AverageValueBytes)
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("known"), scm.NewBool(known)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("confidence"), scm.NewFloat(confidence)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("source"), scm.NewSymbol(source)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("distinct"), scm.NewInt(int64(distinctEstimate))}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("distinct_confidence"), scm.NewFloat(confidence)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("distinct_source"), scm.NewSymbol(distinctSource)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("null_fraction"), nullFraction}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("min"), minEstimate}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("max"), maxEstimate}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("raw_type"), scm.NewString(rawType)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("average_value_bytes"), averageValueBytes}),
	})
}

func (c *column) Show(keyType string, t *table) scm.Scmer {
	return c.show(keyType, uint64(c.distinctEstimateFor(t)), t.CountEstimate(), c.PlannerStats.Load())
}

func (c *column) show(keyType string, distinctEstimate uint64, rowEstimate uint, plannerStats *columnPlannerStatistics) scm.Scmer {
	dims := make([]scm.Scmer, len(c.Typdimensions))
	for i, v := range c.Typdimensions {
		dims[i] = scm.NewInt(int64(v))
	}
	typ := c.Typ
	if len(c.Typdimensions) > 0 {
		var b strings.Builder
		b.WriteString(c.Typ)
		b.WriteByte('(')
		for i, v := range c.Typdimensions {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(v))
		}
		b.WriteByte(')')
		typ = b.String()
	}
	if strings.EqualFold(c.Typ, "ENUM") && len(c.EnumValues) != 0 {
		labels := make([]string, len(c.EnumValues))
		for i, label := range c.EnumValues {
			labels[i] = "'" + strings.ReplaceAll(strings.ReplaceAll(label, "\\", "\\\\"), "'", "''") + "'"
		}
		typ = c.Typ + "(" + strings.Join(labels, ",") + ")"
	}
	extra := ""
	if c.AutoIncrement {
		extra = "auto_increment"
	}
	statisticsKnown := plannerStats != nil
	statisticsConfidence := 0.0
	statisticsSource := "unknown"
	nullFraction := scm.NewNil()
	minEstimate := scm.NewNil()
	maxEstimate := scm.NewNil()
	averageValueBytes := scm.NewNil()
	if statisticsKnown {
		statisticsConfidence = plannerStats.Confidence
		statisticsSource = plannerStats.Source
		nullFraction = scm.NewFloat(plannerStats.NullFraction)
		minEstimate = plannerStats.MinEstimate
		maxEstimate = plannerStats.MaxEstimate
		averageValueBytes = scm.NewFloat(plannerStats.AverageValueBytes)
	}
	fields := []scm.Scmer{
		scm.NewString("Field"), scm.NewString(c.displayName()),
		scm.NewString("Type"), scm.NewString(typ),
		scm.NewString("Collation"), scm.NewString(c.Collation),
		scm.NewString("RawType"), scm.NewString(c.Typ),
		scm.NewString("Dimensions"), scm.NewSlice(dims),
		scm.NewString("Null"), scm.NewBool(c.AllowNull),
		scm.NewString("Key"), scm.NewString(keyType),
		scm.NewString("Default"), c.Default,
		scm.NewString("DefaultExpression"), scm.NewString(c.DefaultExpression),
		scm.NewString("DefaultDeferred"), scm.NewBool(c.DefaultDeferred),
		scm.NewString("DefaultName"), scm.NewString(c.DefaultName),
		scm.NewString("Extra"), scm.NewString(extra),
		scm.NewString("GenerationStart"), func() scm.Scmer {
			if c.generatedIDs != nil {
				return scm.NewString(strconv.FormatInt(c.generatedIDs.Start, 10))
			}
			return scm.NewNil()
		}(),
		scm.NewString("Computed"), scm.NewBool(isRuntimeComputedColumn(c)),
		scm.NewString("Privileges"), scm.NewString("select,insert,update,references"),
		scm.NewString("Comment"), scm.NewString(c.Comment),
		scm.NewString("Properties"), c.DeclarationProperties.description(),
		scm.NewString("DistinctEstimate"), scm.NewInt(int64(distinctEstimate)),
		scm.NewString("RowEstimate"), scm.NewInt(int64(rowEstimate)),
		scm.NewString("StatisticsKnown"), scm.NewBool(statisticsKnown),
		scm.NewString("StatisticsConfidence"), scm.NewFloat(statisticsConfidence),
		scm.NewString("StatisticsSource"), scm.NewString(statisticsSource),
		scm.NewString("DistinctEstimateSource"), scm.NewString(func() string {
			if statisticsKnown {
				return "rebuild"
			}
			return "fallback_row_count"
		}()),
		scm.NewString("NullFraction"), nullFraction,
		scm.NewString("MinEstimate"), minEstimate,
		scm.NewString("MaxEstimate"), maxEstimate,
		scm.NewString("AverageValueBytes"), averageValueBytes,
		scm.NewString("EnumValues"), showStringSlice(c.EnumValues),
	}
	if c.displayName() != c.Name {
		fields = append(fields, scm.NewString("StorageField"), scm.NewString(c.Name))
	}
	return scm.NewSlice(fields)
}

// distinctEstimateFor returns the DistinctEstimate for this column.
// Uses cached value from rebuild if available. Falls back to CountEstimate
// (conservative upper bound) when no rebuild statistics exist yet.
// Never acquires shard locks — safe to call during query compilation.
func (c *column) distinctEstimateFor(t *table) uint {
	cached := atomic.LoadUint64(&c.DistinctEstimate)
	if cached > 0 {
		return uint(integerDomainDistinctEstimate(cached, c.Typ, c.PlannerStats.Load()))
	}
	// No rebuild statistics yet — use row count as conservative upper bound.
	// This ensures join_reorder can still compare table sizes even before
	// the first rebuild runs.
	return uint(t.CountEstimate())
}

// Integer compression reports per-shard row counts as an NDV upper bound.
// The immutable rebuild statistics already contain the table-wide domain;
// bound that estimate without reading shards or adding a statistics traversal.
// This is a planner estimate, never a visibility or index-pruning constraint.
func integerDomainDistinctEstimate(estimate uint64, rawType string, stats *columnPlannerStatistics) uint64 {
	if stats == nil || !stats.MinEstimate.IsInt() || !stats.MaxEstimate.IsInt() {
		return estimate
	}
	switch strings.ToUpper(rawType) {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "MEDIUMINT", "TINYINT":
	default:
		return estimate
	}
	minimum, maximum := stats.MinEstimate.Int(), stats.MaxEstimate.Int()
	if maximum < minimum {
		return estimate
	}
	span := uint64(maximum) - uint64(minimum)
	if span == ^uint64(0) {
		return estimate // the inclusive full signed range cannot fit in uint64
	}
	domain := span + 1
	if stats.NullCount > 0 {
		if domain == ^uint64(0) {
			return estimate
		}
		domain++
	}
	if domain < estimate {
		return domain
	}
	return estimate
}

// truncateStringCharacters applies SQL character limits to UTF-8 characters,
// not to their encoded byte length.
func truncateStringCharacters(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	characters := 0
	for byteOffset := range value {
		if characters == limit {
			return value[:byteOffset]
		}
		characters++
	}
	return value
}

func (c *column) UpdateSanitizer() {
	c.recoverPersisted = nil
	typ := strings.ToUpper(c.Typ)
	allowNull := c.AllowNull
	name := c.Name
	var inner func(scm.Scmer) scm.Scmer
	switch typ {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "MEDIUMINT", "TINYINT":
		inner = func(v scm.Scmer) scm.Scmer {
			tag := v.GetTag()
			if tag == scm.TagString || tag == scm.TagSymbol || v.IsBufferString() {
				s := v.String()
				// MySQL-compatible: parse leading integer part of string (e.g. "2026-03-11" -> 2026)
				i := 0
				if i < len(s) && (s[i] == '-' || s[i] == '+') {
					i++
				}
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
				if i == 0 || (i == 1 && (s[0] == '-' || s[0] == '+')) {
					return scm.NewInt(0)
				}
				if n, err := strconv.ParseInt(s[:i], 10, 64); err == nil {
					return scm.NewInt(n)
				}
				return scm.NewInt(0)
			}
			return scm.NewInt(int64(scm.ToInt(v)))
		}
	case "FLOAT", "DOUBLE", "REAL":
		inner = func(v scm.Scmer) scm.Scmer {
			tag := v.GetTag()
			if tag == scm.TagString || tag == scm.TagSymbol || v.IsBufferString() {
				if _, err := strconv.ParseFloat(v.String(), 64); err != nil {
					panic("cannot convert string to FLOAT for column " + name + ": " + v.String())
				}
			}
			return scm.NewFloat(v.Float())
		}
	case "DECIMAL", "NUMERIC":
		dims := c.Typdimensions
		scaleZero := len(dims) >= 2 && dims[1] == 0
		inner = func(v scm.Scmer) scm.Scmer {
			// The declaration selects integer storage. Already normalized
			// int64 values must never make a lossy round trip through binary64.
			if scaleZero && v.IsInt() {
				return v
			}
			tag := v.GetTag()
			if tag == scm.TagString || tag == scm.TagSymbol || v.IsBufferString() {
				if _, err := strconv.ParseFloat(v.String(), 64); err != nil {
					panic("cannot convert string to DECIMAL for column " + name + ": " + v.String())
				}
			}
			// A scale-zero integer is already normalized. Passing it through
			// float64 would discard low bits before either storage or WAL sees it.
			if len(dims) >= 2 && dims[1] == 0 && v.IsInt() {
				return v
			}
			f := v.Float()
			if scaleZero {
				// DECIMAL(n,0) → round to integer
				if f >= 0 {
					return scm.NewInt(int64(f + 0.5))
				}
				return scm.NewInt(int64(f - 0.5))
			}
			if len(dims) >= 2 && dims[1] > 0 {
				// DECIMAL(n,s) → round to s decimal places
				mult := math.Pow(10, float64(dims[1]))
				return scm.NewFloat(math.Round(f*mult) / mult)
			}
			return scm.NewFloat(f)
		}
	case "UUID", "UNIQUEIDENTIFIER":
		if c.AutoIncrement {
			panic("UUID auto-generation requires a UUID DEFAULT, not integer AUTO_INCREMENT")
		}
		inner = scm.ParseUUID
	case "JSON", "JSONB":
		inner = func(v scm.Scmer) scm.Scmer {
			result, err := scm.NewBSONFromScmer(v)
			if err != nil {
				panic("cannot convert value to JSON for column " + name + ": " + err.Error())
			}
			return result
		}
	case "DATE", "DATETIME", "TIMESTAMP":
		inner = func(v scm.Scmer) scm.Scmer {
			if v.GetTag() == scm.TagDate {
				return v
			}
			if v.IsInt() {
				return scm.NewDate(v.Int())
			}
			if v.IsFloat() {
				return scm.NewDate(int64(v.Float()))
			}
			if v.IsString() {
				if ts, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
					return scm.NewDate(ts)
				}
				if value, ok := scm.ParseDateValue(v.String()); ok {
					return value
				}
				panic("cannot parse date string for column " + name + ": " + v.String())
			}
			return scm.NewDate(v.Int())
		}
		// Historical calendar WAL used public JSON text. Restore only its
		// native scalar representation; recovery never reruns defaults,
		// identities, triggers, string limits or other assignment policies.
		c.recoverPersisted = inner
	case "ENUM":
		if len(c.EnumValues) == 0 || len(c.EnumValues) > 65535 {
			panic("ENUM requires between 1 and 65535 labels for column " + name)
		}
		labels := append([]string(nil), c.EnumValues...)
		ci := strings.Contains(c.Collation, "_ci")
		canonical := func(value string) string {
			value = strings.TrimRight(value, " ")
			if ci {
				return scm.CaseFoldKey(value)
			}
			return value
		}
		members := make(map[string]string, len(labels))
		for _, label := range labels {
			key := canonical(label)
			if _, exists := members[key]; exists {
				panic("duplicate ENUM label for column " + name + ": " + label)
			}
			members[key] = label
		}
		inner = func(v scm.Scmer) scm.Scmer {
			if v.IsString() || v.IsSymbol() || v.IsBufferString() {
				if label, exists := members[canonical(scm.String(v))]; exists {
					return scm.NewString(label)
				}
				if index, err := strconv.ParseInt(scm.String(v), 10, 64); err == nil && index > 0 && index <= int64(len(labels)) {
					return scm.NewString(labels[index-1])
				}
			} else if v.IsInt() || v.IsFloat() {
				index := v.Float()
				if index >= 1 && index <= float64(len(labels)) && math.Trunc(index) == index {
					return scm.NewString(labels[int(index)-1])
				}
			}
			panic("invalid ENUM value for column " + name + ": " + scm.String(v))
		}
	case "VARCHAR", "CHAR":
		dims := c.Typdimensions
		if len(dims) >= 1 && dims[0] > 0 {
			maxLen := dims[0]
			inner = func(v scm.Scmer) scm.Scmer {
				s := truncateStringCharacters(scm.String(v), maxLen)
				if typ == "CHAR" {
					// Keep CHAR compact while preserving its blank-padded SQL value:
					// trailing pad spaces are not observable when read back.
					s = strings.TrimRight(s, " ")
				}
				return scm.NewString(s)
			}
		}
	}
	// wrap with NOT NULL check
	if !allowNull && inner != nil {
		base := inner
		c.sanitizer = func(v scm.Scmer) scm.Scmer {
			if v.IsNil() {
				panic("column " + name + " cannot be NULL")
			}
			return base(v)
		}
	} else if !allowNull {
		c.sanitizer = func(v scm.Scmer) scm.Scmer {
			if v.IsNil() {
				panic("column " + name + " cannot be NULL")
			}
			return v
		}
	} else if inner != nil {
		c.sanitizer = func(v scm.Scmer) scm.Scmer {
			if v.IsNil() {
				return v
			}
			return inner(v)
		}
	} else {
		// A declaration replacement may change a formerly coerced type to an
		// opaque/binary one. Do not retain the previous type's conversion.
		c.sanitizer = nil
	}
}

func (c *column) Alter(key string, val scm.Scmer) scm.Scmer {
	switch key {
	case "type":
		c.Typ = scm.String(val)
		c.UpdateSanitizer()
		return scm.NewString(c.Typ)
	case "dimensions":
		// expect val to be a list of numbers
		if val.IsNil() {
			c.Typdimensions = nil
			return scm.NewNil()
		}
		if l, ok := scmerSlice(val); ok {
			dims := make([]int, len(l))
			for i, v := range l {
				dims[i] = scm.ToInt(v)
			}
			c.Typdimensions = dims
			c.UpdateSanitizer()
			return scm.NewSlice(l)
		}
		panic("invalid dimensions value for alter column")
	case "default":
		c.Default = val
		c.DefaultExpression = ""
		c.DefaultDeferred = false
		c.DefaultName = ""
		return c.Default
	case "default_expression":
		c.Default = scm.NewNil()
		c.DefaultExpression = scm.String(val)
		c.DefaultDeferred = false
		c.DefaultName = ""
		return scm.NewString(c.DefaultExpression)
	case "add_default", "default_declaration":
		if key == "add_default" && (c.hasDefault() || c.DefaultName != "") {
			panic("column already has a default")
		}
		parts := mustScmerSlice(val, "default declaration")
		if (len(parts) != 3 && len(parts) != 4) || !parts[1].IsString() || !parts[2].IsString() || len(parts) == 4 && !parts[3].IsBool() {
			panic("default declaration requires value, expression, name and optional deferred flag")
		}
		deferred := len(parts) == 4 && parts[3].Bool()
		if deferred && (!parts[0].IsNil() || parts[1].String() == "") {
			panic("deferred default requires an opaque source and no constant value")
		}
		c.Default, c.DefaultExpression, c.DefaultName, c.DefaultDeferred = parts[0], parts[1].String(), parts[2].String(), deferred
		return c.Default
	case "drop_default":
		c.Default, c.DefaultExpression, c.DefaultName, c.DefaultDeferred = scm.NewNil(), "", "", false
		return scm.NewBool(true)
	case "null":
		c.AllowNull = scm.ToBool(val)
		c.UpdateSanitizer()
		return scm.NewBool(c.AllowNull)
	case "temp":
		c.IsTemp = scm.ToBool(val)
		return scm.NewBool(c.IsTemp)
	case "collation":
		c.Collation = scm.String(val)
		c.UpdateSanitizer()
		return scm.NewString(c.Collation)
	case "properties":
		c.DeclarationProperties = columnPropertiesFromValue(val)
		return scm.NewBool(true)
	case "drop_property":
		if !val.IsString() || val.String() == "" {
			panic("column property removal requires a nonempty key")
		}
		if _, found := c.DeclarationProperties[val.String()]; !found {
			return scm.NewBool(false)
		}
		properties := maps.Clone(c.DeclarationProperties)
		delete(properties, val.String())
		c.DeclarationProperties = properties
		return scm.NewBool(true)
	case "comment":
		c.Comment = scm.String(val)
		return scm.NewString(c.Comment)
	default:
		panic("unimplemented alter column operation: " + key)
	}
}

func (d dataset) Get(key string) (scm.Scmer, bool) {
	for i := 0; i < len(d); i += 2 {
		if scm.String(d[i]) == key {
			return d[i+1], true
		}
	}
	return scm.NewNil(), false
}

func (d dataset) GetI(key string) (scm.Scmer, bool) { // case insensitive
	for i := 0; i < len(d); i += 2 {
		if strings.EqualFold(scm.String(d[i]), key) {
			return d[i+1], true
		}
	}
	return scm.NewNil(), false
}

// columnInitialExtent describes only the rows present when this column was
// added to one persisted shard generation. The optional persisted extents
// are constructed under caller-owned DDL, maintenance and schema ownership;
// the map and its values are immutable afterwards. Rebuilt generations have
// different UUIDs and persist their actual column values instead.
type columnInitialExtent struct {
	MainRows  uint32 `json:"main_rows"`
	DeltaRows uint32 `json:"delta_rows"`
}

func (t *table) columnDeclarations() []*column {
	if snapshot := t.columnNamesSnapshot.Load(); snapshot != nil {
		return snapshot.declarations
	}
	// Only private constructors and unpublished test tables lack a snapshot.
	return t.Columns
}

// validateInsertColumns is the existing omitted-column constraint check. The
// table calls it once when binding; shard batches reuse that proof while the
// published declaration is unchanged. BEFORE triggers retain all input column
// names, so adding trigger output cannot invalidate that proof. DDL still
// requires revalidation against the prepared output. INSERT IGNORE cannot skip it.
func validateInsertColumns(columns []string, declarations []*column) {
	for _, c := range declarations {
		if c.ComputorDefinition != nil || c.AllowNull || c.AutoIncrement || c.hasDefault() {
			continue
		}
		found := false
		for _, name := range columns {
			if name == c.Name {
				found = true
				break
			}
		}
		if !found {
			panic("column " + c.Name + " cannot be NULL")
		}
	}
}

// initializeColumnRowsLocked runs at the explicit ADD boundary. The caller
// owns ddlMu, maintenanceMu and schemalock. It acquires shard rights and ordered
// shard locks, retained until the caller attaches the complete declaration,
// so an overlapping INSERT cannot publish an uninitialized new-column slot.
// No ordinary reader or INSERT needs to inspect these initialization records.
func (t *table) initializeColumnRowsLocked(tx *TxContext, c *column, fillExisting, unique, nullsNotDistinct, prefixOnly bool) (release func()) {
	value := scm.NewNil()
	if c.hasDefault() {
		if c.DefaultDeferred {
			panic("deferred default requires explicit historical column initialization")
		}
		declared := c.defaultValue()
		if c.sanitizer != nil {
			declared = c.sanitizer(declared)
		}
		if c.DefaultExpression == "" {
			c.Default = declared
		}
		if fillExisting {
			value = declared
		}
	}
	t.mu.Lock()
	shards := make([]*storageShard, 0, len(t.Shards)+len(t.PShards))
	seen := make(map[*storageShard]bool)
	for _, group := range [][]*storageShard{t.Shards, t.PShards} {
		for _, shard := range group {
			if shard != nil && !seen[shard] {
				seen[shard] = true
				shards = append(shards, shard)
			}
		}
	}
	// The caller owns schemalock, ddlMu and maintenanceMu: shard append and maintenance
	// publication cannot replace this directory. Release the topology mutex
	// before taking shard locks; ID allocation takes it from a shard batch.
	t.mu.Unlock()
	sort.Slice(shards, func(i, j int) bool { return shards[i].uuid.String() < shards[j].uuid.String() })
	locked := 0
	releases := make([]func(), 0, len(shards))
	release = func() {
		for i := locked - 1; i >= 0; i-- {
			shards[i].mu.Unlock()
		}
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	complete := false
	defer func() {
		if !complete {
			release()
		}
	}()
	var visibleRows uint64
	authoritative := make(map[*storageShard]bool)
	for _, shard := range t.ActiveShards() {
		authoritative[shard] = true
	}
	for i, shard := range shards {
		access := shard.GetWrite(tx)
		shard, shards[i] = access.shard, access.shard
		releases = append(releases, access.Release)
		shard.ensureMainCount(false, tx)
	}
	for _, shard := range shards {
		shard.mu.Lock()
		locked++
		rows := uint64(shard.main_count) + uint64(len(shard.deltaRows()))
		visible := rows - uint64(shard.deletions.Count())
		if tx != nil && tx.Mode == TxACID {
			if overlay := tx.getShardTx(shard); overlay != nil {
				visible += uint64(overlay.UndeleteMask.Count())
				visible -= uint64(overlay.DeleteMask.Count())
			}
		}
		if authoritative[shard] {
			visibleRows += visible
		}
		if value.IsNil() && !c.AllowNull && visible != 0 {
			panic("column " + c.Name + " cannot be NULL for existing rows")
		}
	}
	if unique && (!value.IsNil() || nullsNotDistinct) && visibleRows > 1 {
		panic("new unique column has duplicate values in existing rows")
	}
	// Allocate complete delta replacements before changing any shared state.
	positions := make([]int, len(shards))
	rows := make([][]scm.Scmer, len(shards))
	initial := make(map[string]columnInitialExtent, len(shards))
	for i, shard := range shards {
		if prefixOnly {
			// The immutable prefix supplies old values without overwriting an
			// existing row or allocating a packed slot that undo could reuse.
			initial[shard.uuid.String()] = columnInitialExtent{shard.main_count, uint32(len(shard.deltaRows()))}
			continue
		}
		if shard.main_count == 0 && len(shard.deltaRows()) == 0 {
			positions[i] = -1
			continue
		}
		position, exists := shard.deltaColumns[c.Name]
		if !exists {
			position = len(shard.deltaColumns)
		}
		positions[i] = position
		rows[i] = make([]scm.Scmer, len(shard.deltaRows()))
		for j, entry := range shard.deltaRows() {
			old := entry.Slice()
			width := len(old)
			if width <= position {
				width = position + 1
			}
			row := make([]scm.Scmer, width)
			copy(row, old)
			row[position] = value
			rows[i][j] = scm.NewSlice(row)
		}
		initial[shard.uuid.String()] = columnInitialExtent{shard.main_count, uint32(len(shard.deltaRows()))}
	}
	if len(initial) != 0 {
		c.InitialValue = value
		c.InitialValues = initial
	}
	for i, shard := range shards {
		if prefixOnly {
			shard.columns[c.Name] = &StorageConst{value: value, count: uint64(shard.main_count)}
			continue
		}
		if positions[i] == -1 {
			shard.columns[c.Name] = new(StorageSparse)
			continue
		}
		shard.columns[c.Name] = &StorageConst{value: value, count: uint64(shard.main_count)}
		shard.deltaColumns[c.Name] = positions[i]
		shard.publishDeltaRows(rows[i])
	}
	complete = true
	return release
}

// This is a native declaration effect, independent of SQL syntax. No
// callback, generated value, enforcement program or old physical name is
// admitted by the weaker implicit append profile.
func (definition decodedColumnDefinition) scalarAppend() bool {
	c := definition.column
	return c != nil && !c.IsTemp && !c.RuntimeOnly && !c.AutoIncrement && len(definition.unique) == 0 &&
		!c.DefaultDeferred && c.DefaultExpression == "" && c.OnUpdate.IsNil() && len(c.DeclarationProperties) == 0 &&
		validateColumnInitialScalar(c.Default) == nil
}

func nativeLocalStoredTarget(t *table) bool {
	return t != nil && t.schema != nil && !t.RuntimeOnly && !t.Ephemeral && !t.ScopedSchema &&
		t.dataOwner == nil && t.callerRelationScope() == nil && t.PersistencyMode != Cache && !nativeCatalogRelation(t) &&
		!t.retired.Load() && GetDatabase(t.schema.Name) == t.schema && t.schema.tables.Get(t.Name) == t &&
		activeReplication(t.schema) == nil && !sharedClusterDatabase(t.schema.Name)
}

type decodedColumnDefinition struct {
	column           *column
	unique           []uniqueKey
	fillExisting     bool
	hasDefault       bool
	nullsNotDistinct bool
}

// Decode declaration data before either immediate or original-T publication.
// This owner performs no table, shard, catalog or row mutation.
func decodeColumnDefinition(name, typ string, typdimensions []int, extrainfo []scm.Scmer) decodedColumnDefinition {
	if len(extrainfo)%2 != 0 {
		panic("column attributes must be key/value pairs")
	}
	c := new(column)
	var uniqueKeys []uniqueKey
	constraintName := ""
	nullsNotDistinct := false
	fillExisting := true
	hasDefault := false
	c.Name = name
	c.Typ = typ
	c.Typdimensions = typdimensions
	c.Collation = "utf8mb4"
	c.AllowNull = true
	for i := 0; i < len(extrainfo); i += 2 {
		key := scm.String(extrainfo[i])
		switch key {
		case "primary":
			// append unique key
			uniqueKeys = append(uniqueKeys, uniqueKey{Id: "PRIMARY", Cols: []string{name}})
		case "unique":
			// append unique key
			uniqueKeys = append(uniqueKeys, uniqueKey{Id: name, Cols: []string{name}})
		case "constraint_name":
			constraintName = scm.String(extrainfo[i+1])
		case "nulls_not_distinct":
			nullsNotDistinct = scm.ToBool(extrainfo[i+1])
		case "fill_existing":
			fillExisting = scm.ToBool(extrainfo[i+1])
		case "name_ignorecase":
			// Consumed by namespace admission above, never a row property.
		case "auto_increment":
			c.AutoIncrement = scm.ToBool(extrainfo[i+1])
		case "null":
			c.AllowNull = scm.ToBool(extrainfo[i+1])
		case "default":
			hasDefault = true
			c.Default = extrainfo[i+1]
		case "default_expression":
			c.DefaultExpression = scm.String(extrainfo[i+1])
		case "default_deferred":
			if !extrainfo[i+1].IsBool() {
				panic("deferred default flag must be Boolean")
			}
			c.DefaultDeferred = extrainfo[i+1].Bool()
		case "default_name":
			c.DefaultName = scm.String(extrainfo[i+1])
		case "update":
			c.OnUpdate = extrainfo[i+1]
		case "enum_values":
			c.EnumValues = scmerSliceToStrings(mustScmerSlice(extrainfo[i+1], "enum_values"))
			for i, label := range c.EnumValues {
				c.EnumValues[i] = strings.TrimRight(label, " ")
			}
		case "properties":
			c.DeclarationProperties = columnPropertiesFromValue(extrainfo[i+1])
		case "comment":
			c.Comment = scm.String(extrainfo[i+1])
		case "collate":
			c.Collation = scm.String(extrainfo[i+1])
		case "temp":
			c.IsTemp = scm.ToBool(extrainfo[i+1])
		case "runtime_only":
			c.RuntimeOnly = scm.ToBool(extrainfo[i+1])
		case "filtercols", "filter", "dependencies":
			// handled by createcolumn builtin, not a column property
		case "sortcols", "sortdirs", "partitioncount", "mapcols", "mapreducefn", "reduceinit":
			// ORC params handled by createcolumn builtin after CreateColumn
		default:
			panic("unknown column attribute: " + key)
		}
	}
	if c.RuntimeOnly && !c.IsTemp {
		panic("runtime-only columns must be temporary")
	}
	for i := range uniqueKeys {
		uniqueKeys[i].NullsNotDistinct = nullsNotDistinct
		uniqueKeys[i].ConstraintName = constraintName
	}
	if strings.EqualFold(c.Typ, "ENUM") && !c.AllowNull && !hasDefault && len(c.EnumValues) > 0 {
		c.Default = scm.NewString(c.EnumValues[0])
	}
	if c.DefaultDeferred && (!c.Default.IsNil() || c.DefaultExpression == "") {
		panic("deferred default requires an opaque source and no constant value")
	}
	c.UpdateSanitizer()
	return decodedColumnDefinition{c, uniqueKeys, fillExisting, hasDefault, nullsNotDistinct}
}

// createColumnLocked mutates table metadata while the database schemalock is
// held. It does not persist schema.json yet; callers must follow up with a
// single saveLockedAndUnlock once the whole DDL mutation is complete.
func (t *table) createColumnLocked(name string, typ string, typdimensions []int, extrainfo []scm.Scmer, initializeExisting bool, tx *TxContext) (*column, bool) {
	ignoreCase := false
	for i := 0; i+1 < len(extrainfo); i += 2 {
		if scm.String(extrainfo[i]) == "name_ignorecase" {
			ignoreCase = scm.ToBool(extrainfo[i+1])
		}
	}
	for _, c := range t.Columns {
		if c.displayName() == name || (ignoreCase && strings.EqualFold(c.displayName(), name)) {
			return nil, false // column already exists
		}
	}

	definition := decodeColumnDefinition(name, typ, typdimensions, extrainfo)
	c, uniqueKeys, fillExisting := definition.column, definition.unique, definition.fillExisting
	t.allocateColumnStorage(c, t.Columns)
	for i := range uniqueKeys {
		uniqueKeys[i].Cols = []string{c.Name}
	}
	nullsNotDistinct := definition.nullsNotDistinct
	if len(uniqueKeys) != 0 {
		validateUniqueConstraintNames(append(append([]uniqueKey(nil), t.Unique...), uniqueKeys...))
	}
	if c.DefaultName != "" {
		conflict := t.hasDeclarationName(c.DefaultName, nil, true)
		for _, key := range uniqueKeys {
			conflict = conflict || key.matchesName(c.DefaultName)
		}
		// An unpublished CREATE definition is checked against other tables at
		// its atomic namespace publication. ADD already owns schema membership.
		if t.schema.tables.Get(t.Name) == t {
			conflict = conflict || t.schema.hasDeclarationNameLocked(c.DefaultName, nil, nil)
		}
		if conflict {
			panic("declaration name already exists: " + c.DefaultName)
		}
	}
	if !initializeExisting && !c.IsTemp && c.hasDefault() && !c.DefaultDeferred {
		declared := c.defaultValue()
		if c.sanitizer != nil {
			declared = c.sanitizer(declared)
		}
		if c.DefaultExpression == "" {
			c.Default = declared
		}
	}
	cp := c
	if initializeExisting && !c.IsTemp && !c.AutoIncrement {
		release := t.initializeColumnRowsLocked(tx, cp, fillExisting, len(uniqueKeys) != 0, nullsNotDistinct, definition.scalarAppend())
		defer release()
		if len(uniqueKeys) != 0 {
			t.Unique = append(t.Unique, uniqueKeys...)
		}
		t.Columns = append(t.Columns, cp)
		// Publish the directory before releasing the initialized shards.
		t.publishShowColumnsSnapshot(len(uniqueKeys) != 0)
		return cp, true
	}
	if len(uniqueKeys) != 0 {
		t.Unique = append(t.Unique, uniqueKeys...)
	}
	t.Columns = append(t.Columns, cp)
	for _, s := range t.Shards {
		if s == nil {
			continue
		}
		// mutate shard column map under shard lock to avoid races with readers
		s.mu.Lock()
		s.columns[c.Name] = new(StorageSparse)
		s.mu.Unlock()
	}
	for _, s := range t.PShards {
		if s == nil {
			continue
		}
		// mutate shard column map under shard lock to avoid races with readers
		s.mu.Lock()
		s.columns[c.Name] = new(StorageSparse)
		s.mu.Unlock()
	}
	return cp, true
}

func (t *table) registerTempColumn(cp *column) {
	// Only payload is cache-owned for computed columns. The recipe belongs to
	// the table until DROP; pressure must not change its logical schema.
	cp.cacheOwner = t
	GlobalCache.AddItem(cp, 0, TypeTempColumn, nil, tempColumnLastUsed, nil)
}

func (col *column) evictionOffer(currentSize int64) evictionOffer {
	if col.cachePayloadEmpty.Load() {
		return evictionOffer{}
	}
	return evictionOffer{partialBytes: currentSize, fullBytes: currentSize}
}
func (col *column) evict(_ evictionMode, currentSize int64, freedByType *[numEvictableTypes]int64) evictionResult {
	if col.cachePayloadEmpty.Load() {
		return evictionResult{}
	}
	tbl := col.cacheOwner
	if !tbl.schema.schemalock.TryLock() {
		return evictionResult{}
	}
	defer tbl.schema.schemalock.Unlock()
	for i, current := range tbl.Columns {
		if current != col {
			continue
		}
		if !col.beginCacheEviction() {
			return evictionResult{}
		}
		computed := isRuntimeComputedColumn(col) || !col.OrcMapReduceFn.IsNil()
		retained := int64(0)
		for _, shard := range tbl.ActiveShards() {
			if !shard.mu.TryLock() {
				atomic.StoreInt64(&col.cacheUsers, 0)
				return evictionResult{}
			}
			storage := shard.columns[col.Name]
			ok := evictColumnCaches(storage, freedByType)
			if ok && computed && storage != nil {
				// Detach the cached value object. Existing readers retain their
				// proxy and its payload through ordinary Go references.
				proxy := &StorageComputeProxy{delta: make(map[uint32]scm.Scmer),
					computor: col.Computor, inputCols: col.ComputorInputCols,
					shard: shard, colName: col.Name, count: shard.main_count,
					isOrdered: !col.OrcMapReduceFn.IsNil() || len(col.OrcSortCols) > 0}
				shard.columns[col.Name] = proxy
				bytes := int64(ownedColumnMemory(proxy))
				if shard.tempColumnBytes != nil {
					shard.tempColumnBytes[col] = bytes
				}
				retained += bytes
			}
			shard.mu.Unlock()
			if !ok {
				atomic.StoreInt64(&col.cacheUsers, 0)
				return evictionResult{}
			}
		}
		if computed {
			atomic.StoreInt64(&col.cacheUsers, 0)
			col.cachePayloadEmpty.Store(true)
			return evictionResult{freedBytes: max(int64(0), currentSize-retained), success: true}
		}
		// Non-computed temporary columns have no recipe and retain their
		// existing whole-column lifecycle.
		tbl.removeComputeTriggers(col.Name)
		tbl.removeORCDependencyTriggers(col.Name)
		tbl.Columns = append(tbl.Columns[:i], tbl.Columns[i+1:]...)
		for _, shard := range tbl.ActiveShards() {
			shard.mu.Lock()
			delete(shard.columns, col.Name)
			delete(shard.tempColumnBytes, col)
			shard.mu.Unlock()
		}
		tbl.invalidateShowColumnsSnapshot()
		return evictionResult{freedBytes: currentSize, fullyEvicted: true, success: true}
	}
	return evictionResult{freedBytes: currentSize, fullyEvicted: true, success: true}
}

func (t *table) createColumnDDLLocked(name string, typ string, typdimensions []int, extrainfo []scm.Scmer, isTemp bool, queryTx *TxContext) bool {
	t.requireCatalogDataVisibility(queryTx)
	// Ordinary DDL retains its existing fast path. Statement preparation must
	// find and pin the current definition atomically with cache eviction.
	checkGeneration := isTemp && !t.RuntimeOnly && !t.Ephemeral && !t.ScopedSchema && t.dataOwner == nil
	if queryTx == nil && (!checkGeneration || t.schema.tables.Get(t.Name) == t) {
		for _, c := range t.columnDeclarations() {
			if c.displayName() == name {
				return false
			}
		}
	}
	// A fresh nullable declaration whose old value is NULL needs only sparse
	// storage unless its equal-NULL unique key must validate existing rows.
	// Retired names and untracked restored schemas retain recovery extents so
	// old files/WAL cannot resurrect an incarnation.
	allowNull, fillExisting := true, true
	valueDefault, expressionDefault := false, false
	unique, nullsNotDistinct := false, false
	for i := 0; i+1 < len(extrainfo); i += 2 {
		switch scm.String(extrainfo[i]) {
		case "null":
			allowNull = scm.ToBool(extrainfo[i+1])
		case "fill_existing":
			fillExisting = scm.ToBool(extrainfo[i+1])
		case "primary", "unique":
			unique = true
		case "nulls_not_distinct":
			nullsNotDistinct = scm.ToBool(extrainfo[i+1])
		case "default":
			valueDefault = !extrainfo[i+1].IsNil()
		case "default_expression":
			expressionDefault = scm.String(extrainfo[i+1]) != ""
		}
	}
	initializeExisting := !isTemp && (!allowNull || unique && nullsNotDistinct || fillExisting && (valueDefault || expressionDefault) || t.DroppedColumns == nil || t.DroppedColumns[name])

	if initializeExisting {
		// Overflow append also owns maintenanceMu before schema publication.
		// Repartition may own it while waiting for ddlMu: relinquish only our
		// local DDL ownership while waiting, then recheck below after reacquiring.
		if !queryTx.ownsSchemaMaintenance(t) {
			for !t.maintenanceMu.TryLock() {
				t.ddlMu.Unlock()
				t.maintenanceMu.Lock()
				t.maintenanceMu.Unlock()
				t.ddlMu.Lock()
			}
			defer t.maintenanceMu.Unlock()
		}
		for _, shard := range t.ActiveShards() {
			if shard != nil {
				func() {
					release := shard.GetWrite(queryTx).Release
					defer release()
					shard.ensureMainCount(false, queryTx)
				}()
			}
		}
	}
	t.schema.schemalock.Lock()
	metadataLocked := true
	defer func() {
		if metadataLocked {
			t.schema.schemalock.Unlock()
		}
	}()
	// Temporary preparation does not take a definition writer. A transactional
	// DROP detaches the public generation under this same lock before commit
	// marks it retired. Do not bind a new or existing column to that old handle.
	// Pinned runtime caches retain their independent eviction lifetime.
	if checkGeneration && t.schema.tables.Get(t.Name) != t {
		panic("table is outside its native catalog lifetime: " + t.Name)
	}
	for _, c := range t.Columns {
		if c.displayName() == name {
			if c.IsTemp {
				if !queryTx.retainQueryColumn(t, c) {
					metadataLocked = false
					t.schema.schemalock.Unlock()
					panic("cannot prepare a column while its cache is being evicted")
				}
			}
			metadataLocked = false
			t.schema.schemalock.Unlock()
			return false
		}
	}
	cp, ok := t.createColumnLocked(name, typ, typdimensions, extrainfo, initializeExisting, queryTx)
	if !ok {
		metadataLocked = false
		t.schema.schemalock.Unlock()
		return false
	}
	if cp.IsTemp {
		if !queryTx.retainQueryColumn(t, cp) {
			metadataLocked = false
			t.schema.schemalock.Unlock()
			panic("cannot prepare a column while its cache is being evicted")
		}
		t.invalidateShowColumnsSnapshot()
	} else {
		t.publishShowColumnsSnapshot(true)
	}
	mode := t.schemaSaveMode()
	if cp.IsTemp {
		mode = schemaSaveBuffered
	}
	metadataLocked = false // finishSchemaMutationLocked always releases ownership.
	t.finishSchemaMutationLocked(queryTx, mode, !cp.RuntimeOnly)
	if cp.IsTemp {
		t.registerTempColumn(cp)
	}
	return true
}

func (t *table) CreateColumn(tx *TxContext, name string, typ string, typdimensions []int, extrainfo []scm.Scmer) bool {
	temporary := false
	for i := 0; i+1 < len(extrainfo); i += 2 {
		if scm.String(extrainfo[i]) == "temp" {
			temporary = scm.ToBool(extrainfo[i+1])
		}
	}
	effect := schemaMutationDefinitions
	original := t
	body := func(tx *TxContext) bool {
		var access WriteAccess
		if !temporary {
			t, access = t.schemaWrite(tx)
			defer access.Release()
		}
		if effect == schemaMutationScalarAppend && (t != original || !nativeLocalStoredTarget(t) || t.DroppedColumns[name] ||
			!decodeColumnDefinition(name, typ, typdimensions, extrainfo).scalarAppend()) {
			panic("scalar append lost its original native declaration input")
		}
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		return t.createColumnDDLLocked(name, typ, typdimensions, extrainfo, temporary, tx)
	}
	if temporary || t.RuntimeOnly {
		return body(tx)
	}
	if tx == nil {
		var result bool
		schemaAutocommit(func(current *TxContext) {
			result = withSchemaStatement(current, []*database{t.schema}, schemaMutationDefinitions, func(binding *TxContext) bool {
				// Decide the native effect only after the original schema owner
				// protects the actual header and physical retirement directory.
				if nativeLocalStoredTarget(t) && !t.DroppedColumns[name] &&
					decodeColumnDefinition(name, typ, typdimensions, extrainfo).scalarAppend() {
					effect = schemaMutationScalarAppend
				}
				return schemaMutation(binding, []*table{t}, effect, body)
			})
		})
		return result
	}
	return schemaMutation(tx, []*table{t}, effect, body)
}

// cloneStoredColumnDeclaration preserves immutable persistence/default data.
// Mutable cache/computation authority is excluded by its callers. Statistics and
// traffic remain advisory snapshots, never moved authority or synchronization.
func cloneStoredColumnDeclaration(current *column) *column {
	replacement := &column{
		Name: current.Name, visibleName: current.visibleName, Typ: current.Typ, Typdimensions: append([]int(nil), current.Typdimensions...),
		EnumValues:        append([]string(nil), current.EnumValues...),
		PartitioningScore: current.PartitioningScore,
		AutoIncrement:     current.AutoIncrement, generatedIDs: current.generatedIDs, Default: current.Default,
		DefaultExpression: current.DefaultExpression, DefaultDeferred: current.DefaultDeferred,
		DefaultName:  current.DefaultName,
		InitialValue: current.InitialValue, InitialValues: current.InitialValues,
		OnUpdate: current.OnUpdate, AllowNull: current.AllowNull,
		Collation: current.Collation, Comment: current.Comment,
		DeclarationProperties: maps.Clone(current.DeclarationProperties),
		sanitizer:             current.sanitizer,
		recoverPersisted:      current.recoverPersisted,
	}
	replacement.partitioningTraffic.Store(current.partitioningTraffic.Load())
	replacement.partitioningRangeTraffic.Store(current.partitioningRangeTraffic.Load())
	atomic.StoreUint64(&replacement.DistinctEstimate, atomic.LoadUint64(&current.DistinctEstimate))
	atomic.StoreUint64(&replacement.RowEstimate, atomic.LoadUint64(&current.RowEstimate))
	replacement.PlannerStats.Store(current.PlannerStats.Load())
	return replacement
}

// AlterColumn keeps the existing single-property API while using the same
// schema owner and immutable stored-column publication as complete declarations.
// Cache/computed columns retain their existing descriptor/lifecycle identity.
func (t *table) AlterColumn(tx *TxContext, name, operation string, value scm.Scmer) scm.Scmer {
	if operation == "auto_increment" && scm.ToInt(value) > 1 {
		t.prepareAllocatorRecovery()
	}
	if operation == "drop" {
		return scm.NewBool(t.DropColumn(tx, name, scm.NewNil(), nil))
	}
	if operation == "drop_default" {
		requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
		t.schema.GetRead(tx).Release()
		if !t.mayHaveDefaultDeclaration(name, tx) {
			return scm.NewBool(false)
		}
	}
	effect := schemaMutationDefinitions
	if tx == nil && rawCompatibleColumnHeader(t, name, operation, value) {
		effect = schemaMutationCompatibleHeader
	}
	original := t
	return schemaMutation(tx, []*table{t}, effect, func(tx *TxContext) scm.Scmer {
		t, schemaAccess := t.schemaWrite(tx)
		defer schemaAccess.Release()
		if effect == schemaMutationCompatibleHeader && (t != original || !rawCompatibleColumnHeader(t, name, operation, value)) {
			panic("compatible column header lost its original declaration")
		}
		requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
		if t.RuntimeOnly {
			defer t.admitNativeMaintenance()()
		}
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		t.schema.schemalock.Lock()
		metadataLocked := true
		defer func() {
			if metadataLocked {
				t.schema.schemalock.Unlock()
			}
		}()
		for index, current := range t.Columns {
			if (operation != "drop_default" && current.Name != name) ||
				(operation == "drop_default" && (current.DefaultName == "" || !strings.EqualFold(current.DefaultName, name))) {
				continue
			}
			result := scm.NewBool(true)
			t.requireDeclaredColumnAlter(current, operation, value)
			if operation == "auto_increment" && scm.ToInt(value) > 1 {
				// The actual schema access, maintenance admission and ddlMu retain
				// this generation and declaration. Reservation may checkpoint the
				// shared schema owner, which takes schemalock.RLock itself.
				metadataLocked = false
				t.schema.schemalock.Unlock()
				func() {
					defer func() {
						t.schema.schemalock.Lock()
						metadataLocked = true
					}()
					t.reserveAutoIncrement(tableIDExplicit{High: uint64(scm.ToInt(value)), Advance: true}, 0, tx)
				}()
			} else {
				replacement := current
				if !current.IsTemp && !isRuntimeComputedColumn(current) {
					if atomic.LoadInt64(&current.cacheUsers) != 0 {
						panic("column declaration has an active cache lifecycle owner")
					}
					replacement = cloneStoredColumnDeclaration(current)
				}
				if operation == "claim_property" {
					replacement = t.claimColumnProperty(t.Columns, index, decodeColumnPropertyClaim(value))
				} else if operation == "auto_increment" {
					replacement.AutoIncrement = scm.ToBool(value)
				} else {
					if replacement != current && (operation == "type" || operation == "dimensions" || operation == "null") {
						replacement.sanitizer = nil
					}
					result = scm.NewBool(scm.ToBool(replacement.Alter(operation, value)))
					if replacement.DefaultName != "" && replacement.DefaultName != current.DefaultName &&
						t.schema.hasDeclarationNameLocked(replacement.DefaultName, current, nil) {
						panic("declaration name already exists: " + replacement.DefaultName)
					}
					if operation == "add_default" || operation == "default_declaration" {
						result = scm.NewBool(true)
					}
					if replacement != current && (operation == "type" || operation == "dimensions" || operation == "null") {
						replacement.UpdateSanitizer()
					}
				}
				if replacement != current {
					columns := append([]*column(nil), t.Columns...)
					columns[index] = replacement
					t.Columns = columns
				}
			}
			t.publishShowColumnsSnapshot(true)
			metadataLocked = false
			t.finishSchemaMutationLocked(tx, t.schemaSaveMode(), !current.RuntimeOnly)
			return result
		}
		if operation == "drop_default" {
			return scm.NewBool(false)
		}
		panic("column " + t.schema.Name + "." + t.Name + "." + name + " does not exist")
	})
}

// AlterColumnDeclaration replaces an ordinary stored column's complete
// declaration. The frontend proves value-domain compatibility; storage compares
// its expected declaration under existing DDL/schema ownership, so concurrent
// ALTER cannot invalidate that proof. Existing batches retain their old immutable
// descriptor. Physical storages, native keys and the table ID allocator are not
// replaced. Runtime statistics and partitioning traffic are advisory snapshots;
// late observations on the old descriptor may be discarded.
func (t *table) AlterColumnDeclaration(tx *TxContext, name string, declaration, expected scm.Scmer) bool {
	return scm.ToBool(tx.alterPublicStoredColumn(t, name, "declaration", scm.NewSlice([]scm.Scmer{declaration, expected})))
}

// Startup migrations use the same current schema authority, expected declaration
// and publication kernel. Public ALTER keeps its separate maintenance policy.
func (t *table) migrateColumnDeclaration(name string, declaration, expected scm.Scmer) bool {
	t, schemaAccess := t.schemaWrite(nil)
	defer schemaAccess.Release()
	if !t.committedAt(t.schema.catalogView().version) {
		panic("column migration requires a published table")
	}
	return t.alterColumnDeclarationOwned(nil, name, declaration, expected)
}

// The caller owns the resolved table's schema write capability throughout.
func (t *table) alterColumnDeclarationOwned(tx *TxContext, name string, declaration, expected scm.Scmer) bool {
	declared, predecessor := decodeStoredColumnType(declaration), decodeStoredColumnType(expected)
	typ, dimensions, nullable, collation := declared.Type, declared.Dimensions, declared.Nullable, declared.Collation
	previousType, previousDimensions, previousNullable, previousCollation := predecessor.Type, predecessor.Dimensions, predecessor.Nullable, predecessor.Collation
	defer t.admitNativeMaintenance()()
	if previousNullable && !nullable {
		validateColumnNotNull(nil, t, name)
	}
	t.ddlMu.Lock()
	defer t.ddlMu.Unlock()
	t.schema.schemalock.Lock()
	metadataLocked := true
	defer func() {
		if metadataLocked {
			t.schema.schemalock.Unlock()
		}
	}()
	for index, current := range t.Columns {
		if current.Name != name {
			continue
		}
		if current.IsTemp || isRuntimeComputedColumn(current) {
			panic("computed or temporary column declarations require their native lifecycle")
		}
		// A replay of an already applied declaration is idempotent, even when
		// its cached proof describes the predecessor. It changes no authority.
		if current.Typ == typ && current.AllowNull == nullable && current.Collation == collation && slices.Equal(current.Typdimensions, dimensions) {
			return true
		}
		t.requireNoConstraintColumnChange(name)
		t.requireNoDeclaredComputationInput(name)
		if current.Typ != previousType || current.AllowNull != previousNullable || current.Collation != previousCollation || !slices.Equal(current.Typdimensions, previousDimensions) {
			panic("column declaration changed before ALTER publication")
		}
		t.requireColumnCollationChange(current, collation)
		if nullable {
			for _, key := range t.Unique {
				if key.Id == "PRIMARY" && slices.Contains(key.Cols, name) {
					panic("primary key column cannot allow NULL")
				}
			}
		}
		// Cache lifecycle authority belongs only to computed/TEMP declarations,
		// excluded above. Never clone a live pin or move its release obligation.
		if atomic.LoadInt64(&current.cacheUsers) != 0 {
			panic("column declaration has an active cache lifecycle owner")
		}
		replacement := cloneStoredColumnDeclaration(current)
		replacement.Typ = typ
		replacement.Typdimensions = dimensions
		replacement.AllowNull = nullable
		replacement.Collation = collation
		replacement.sanitizer = nil
		replacement.UpdateSanitizer()
		columns := append([]*column(nil), t.Columns...)
		columns[index] = replacement
		t.Columns = columns
		t.publishShowColumnsSnapshot(true)
		metadataLocked = false // finishSchemaMutationLocked releases schema ownership.
		t.finishSchemaMutationLocked(tx, t.schemaSaveMode(), !replacement.RuntimeOnly)
		return true
	}
	panic("column " + t.schema.Name + "." + t.Name + "." + name + " does not exist")
}

func (t *table) dropColumnDDLLocked(tx *TxContext, name string, expectedInput scm.Scmer, ifExists bool, comparison *bool) bool {
	if comparison != nil {
		ordinal := columnDropOrdinal(t.Columns, name, comparison)
		if ordinal < 0 {
			if ifExists {
				return false
			}
			panic("drop column does not exist: " + t.Name + "." + name)
		}
		name = t.Columns[ordinal].Name
	}
	t.requireNoDeclaredComputationInput(name)
	t.schema.schemalock.Lock()
	if dependency := t.checkColumnDependency(name); dependency != nil {
		t.schema.schemalock.Unlock()
		panic("column declaration is required by check constraint " + dependency.Id + ": " + name)
	}
	if dependency := t.foreignColumnDependency(name); dependency != nil {
		t.schema.schemalock.Unlock()
		panic("column declaration is required by foreign key " + dependency.Id + ": " + name)
	}
	var removedCol *column
	for i, c := range t.Columns {
		if c.Name == name {
			if !expectedInput.IsNil() {
				func() {
					defer func() {
						if failure := recover(); failure != nil {
							t.schema.schemalock.Unlock()
							panic(failure)
						}
					}()
					requireExpectedStoredColumnInput(c, expectedInput)
				}()
			}
			removedCol = c
			if t.DroppedColumns != nil && !c.IsTemp {
				t.DroppedColumns[name] = true
			}
			// found the column
			t.Columns = append(t.Columns[:i], t.Columns[i+1:]...) // remove from slice
			for _, s := range t.Shards {
				s.mu.Lock()
				delete(s.columns, name)
				s.mu.Unlock()
			}
			for _, s := range t.PShards {
				s.mu.Lock()
				delete(s.columns, name)
				s.mu.Unlock()
			}
			// remove cache invalidation triggers from source tables
			t.removeComputeTriggers(name)

			if c.IsTemp {
				t.invalidateShowColumnsSnapshot()
			} else {
				t.publishShowColumnsSnapshot(true)
			}
			t.finishSchemaMutationLocked(tx, t.schemaSaveMode(), !c.RuntimeOnly)
			// deregister temp column AFTER releasing schemalock
			if removedCol.IsTemp {
				GlobalCache.Remove(removedCol)
			}
			return true
		}
	}
	t.schema.schemalock.Unlock()
	if ifExists {
		return false
	}
	panic("drop column does not exist: " + t.Name + "." + name)
}

func (t *table) DropColumn(tx *TxContext, name string, expectedInput scm.Scmer, comparison *bool) bool {
	if comparison != nil && t.ScopedSchema {
		return tx.alterScopedColumn(t, name, "drop", false, expectedInput, comparison)
	}
	requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
	if !t.RuntimeOnly && !t.ScopedSchema {
		return tx.dropPublicColumn(t, name, false, expectedInput, comparison)
	}
	defer t.admitNativeMaintenance()()
	return t.dropColumnForMigration(tx, name, expectedInput, false, comparison)
}

func (t *table) dropColumnForMigration(tx *TxContext, name string, expectedInput scm.Scmer, ifExists bool, comparison *bool) bool {
	if tx == nil && !t.RuntimeOnly {
		var result bool
		schemaAutocommit(func(current *TxContext) {
			result = t.dropColumnForMigration(current, name, expectedInput, ifExists, comparison)
		})
		return result
	}
	if tx != nil && !t.RuntimeOnly && !tx.hasStatementUndo() {
		return withSchemaStatement(tx, []*database{t.schema}, schemaMutationDefinitions, func(binding *TxContext) bool {
			return t.dropColumnForMigration(binding, name, expectedInput, ifExists, comparison)
		})
	}
	if tx != nil && !t.RuntimeOnly {
		tx.recordSchema(t, false, nil)
	}
	dropped := func() bool {
		var schemaAccess WriteAccess
		t, schemaAccess = t.schemaWrite(tx)
		defer schemaAccess.Release()
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		return t.dropColumnDDLLocked(tx, name, expectedInput, ifExists, comparison)
	}()
	// Dependency callbacks can retire other columns on this same table.
	// Publication and persistence finish first; callbacks own neither schema
	// nor table DDL rights, so their existing native DDL cannot self-deadlock.
	if dropped {
		t.ExecuteTableLifecycleTriggers(AfterDropColumn, tx, nil)
	}
	return dropped
}

func (t *table) ChangeEngine(tx *TxContext, mode PersistencyMode) bool {
	if t.RuntimeOnly {
		panic("physical query workspace cannot change its engine")
	}
	return schemaMutation(tx, []*table{t}, schemaMutationDefinitions, func(tx *TxContext) bool {
		requireTableMaintenance(t.schema.Name, t.Name, maintenanceChangeEngine)
		var access WriteAccess
		t, access = t.schemaWrite(tx)
		defer access.Release()
		tx.claimSchemaMaintenance(t)
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		previous := t.PersistencyMode
		if mode == previous {
			return true
		}
		tx.recordEngineChange(t)
		t.schema.persistenceLifecycle.RLock()
		defer t.schema.persistenceLifecycle.RUnlock()
		columnInput := t.bindColumnInput(tx)
		shards := append([]*storageShard(nil), t.ActiveShards()...)
		// Load under the predecessor engine. A later MEMORY definition must
		// never reinterpret an unloaded persistent column as an empty column.
		for _, shard := range shards {
			shard.ensureLoaded()
			tx.mu.Lock()
			tx.getOrCreateShardTxLocked(shard)
			tx.mu.Unlock()
			for _, col := range columnInput.names.declarations {
				shard.getColumnStorageInput(col.Name, false, shard.initializedColumnInput(columnInput), tx)
			}
		}
		t.PersistencyMode = mode
		if mode == Safe || mode == Logged {
			for _, shard := range shards {
				shard.mu.Lock()
				func() {
					defer shard.mu.Unlock()
					if shard.logfile == nil {
						shard.logfile = shard.home().persistence.OpenLog(shard.uuid.String())
					}
					shard.logfile.Flush(mode == Safe)
				}()
			}
			t.schema.persistence.SyncNamespace()
		}
		t.publishShowColumnsSnapshot(true)
		t.schema.schemalock.Lock()
		t.schema.saveLockedAndUnlock(tx, schemaSaveFsync, t)
		return true
	})
}

func (t *table) DropColumnIfExists(tx *TxContext, name string, expectedInput scm.Scmer, comparison *bool) bool {
	if comparison != nil {
		if t.ScopedSchema {
			return tx.alterScopedColumn(t, name, "drop", true, expectedInput, comparison)
		}
		requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
		if !t.RuntimeOnly && !t.ScopedSchema {
			return tx.dropPublicColumn(t, name, true, expectedInput, comparison)
		}
		defer t.admitNativeMaintenance()()
		return t.dropColumnForMigration(tx, name, expectedInput, true, comparison)
	}
	tx.readSchema(t.schema, schemaReadDefinitions, nil, nil)
	access := t.schema.GetRead(tx)
	defer access.Release()
	t.schema.schemalock.Lock()
	for _, c := range t.Columns {
		if c.Name == name {
			t.schema.schemalock.Unlock()
			return t.DropColumn(tx, name, expectedInput, nil)
		}
	}
	t.schema.schemalock.Unlock()
	return false
}

func (t *table) appendFreeShardDurably(currentTx *TxContext, topology *tableShardTopology, source *storageShard, incoming uint, balance bool) (*tableShardTopology, *storageShard) {
	if currentTx.hasSchemaWriter(t.schema) {
		// Pending DDL owns this table's maintenance boundary. The existing
		// overflow route can keep rows in its live generation until acceptance.
		return t.topology.Load(), nil
	}
	// Acquire before maintenanceMu or shard locks. The background rebuild
	// inherits this capability, so DDL cannot overtake its final checkpoint.
	t.schema.definitionMu.RLock()
	definitionHeld := true
	defer func() {
		if definitionHeld {
			t.schema.definitionMu.RUnlock()
		}
	}()
	if r := activeReplication(t.schema); r != nil && validReplicaDatabase(t.schema.Name) && !t.isEphemeralQueryTable() {
		if r.cluster != nil && r.resourceCell(mosiResource{Database: t.schema.Name}).ownstate.Phase() != mosi.M {
			// Existing lanes remain valid while another statement retains the
			// declarations. A physical split may wait for a later insertion.
			return t.topology.Load(), nil
		}
		// Adding a lane changes the database's shard directory. Invalidate
		// shared schema copies before publication, without affecting ordinary
		// INSERTs which can use an existing lane.
		_, release, acquired := r.writeResource(mosiResource{Database: t.schema.Name}, currentTx, false, currentTx.schemaWriterReadProof(t.schema))
		if !acquired {
			// A peer may start recalling M after the opportunistic preflight.
			// Never join that flight while this insertion retains its S proof.
			return t.topology.Load(), nil
		}
		defer release()
		if t.schema.tables.Get(t.Name) != t {
			panic("replication schema changed; retry statement")
		}
		publication := r.resourceCell(mosiResource{Database: t.schema.Name})
		publication.importPublication.Lock()
		defer publication.importPublication.Unlock()
	}
	if !t.maintenanceMu.TryLock() {
		return t.topology.Load(), nil
	}
	sourceCount := uint(source.plannerMainRows.Load()) + uint(source.plannerDeltaRows.Load()) + uint(source.pendingInsertRows.Load())
	t.mu.Lock()
	active := t.activeTopology()
	if active != topology || active.mode != ShardModeFree || len(active.shards) == 0 || active.shards[len(active.shards)-1] != source {
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		return active, nil
	}
	if !balance && sourceCount+incoming <= Settings.ShardSize {
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		return active, source
	}

	newShard := NewShard(t)
	t.maintenanceKind = 1
	t.Shards = append(t.Shards, newShard)
	previousSchemaTopology := t.publishSchemaTopology(ShardModeFree, t.Shards, t.PDimensions)
	newIndex := len(t.Shards) - 1
	sourceIndex := newIndex - 1
	t.mu.Unlock()

	// A private native catalog generation has no durable directory yet. Keep
	// every appended lane in the same transaction-owned topology; its complete
	// declaration and WAL identities are published by the catalog decision.
	// Rebuilding here would prematurely externalize uncommitted blobs and rows.
	if !t.committedAt(t.schema.catalogView().version) {
		t.mu.Lock()
		published := t.publishTopologyLocked()
		t.maintenanceKind = 0
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		return published, newShard
	}

	var savePanic any
	func() {
		defer func() { savePanic = recover() }()
		t.schema.save(currentTx, nil, t)
	}()
	if savePanic != nil {
		t.mu.Lock()
		if newIndex < len(t.Shards) && t.Shards[newIndex] == newShard {
			t.Shards = t.Shards[:newIndex]
		}
		t.schemaTopology.Store(previousSchemaTopology)
		t.maintenanceKind = 0
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		discardUnpublishedShard(newShard)
		panic(savePanic)
	}

	// Register the empty generation before writers can reach it, so their
	// incremental size updates cannot race its initial ledger admission.
	if t.PersistencyMode == Cache && !strings.HasPrefix(t.Name, ".") {
		GlobalCache.AddItem(newShard, int64(newShard.exclusiveSize()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
	} else if t.PersistencyMode != Memory && !t.isEphemeralQueryTable() {
		GlobalCache.AddItem(newShard, int64(newShard.exclusiveSize()), TypeShard, shardCleanup, shardLastUsed, nil)
	}
	t.mu.Lock()
	published := t.publishTopologyLocked()
	t.mu.Unlock()
	fmt.Println("started new shard for table", t.Name)
	if balance {
		t.mu.Lock()
		t.maintenanceKind = 0
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		return published, newShard
	}
	t.overflowRebuilds.Add(1)
	definitionHeld = false
	go func() {
		defer t.schema.definitionMu.RUnlock()
		t.finishOverflowRebuild(sourceIndex, source)
	}()
	return published, newShard
}

// finishOverflowRebuild owns maintenanceMu, which appendFreeShardDurably
// acquired before publishing the appended shard. The replacement UUID becomes
// authoritative only after schema.json durably names it.
//
// This background rebuild writes new blob files and only later publishes the
// rebuilt generation into the table's active shard list. Retain a
// persistenceLifecycle read capability across that whole build->publish
// window, the same guarantee every other rebuild entry point (db.rebuild,
// RebuildTable, rebuildDatabaseAndCompact) already gives: otherwise a
// concurrent CleanDatabase cannot see the new blob as owned by any active
// shard yet, and deletes it out from under this rebuild.
func (t *table) finishOverflowRebuild(index int, source *storageShard) {
	t.schema.persistenceLifecycle.RLock()
	defer func() {
		t.schema.persistenceLifecycle.RUnlock()
		t.mu.Lock()
		if t.maintenanceKind == 1 {
			t.maintenanceKind = 0
		}
		t.mu.Unlock()
		t.maintenanceMu.Unlock()
		t.overflowRebuilds.Add(-1)
		if r := recover(); r != nil {
			fmt.Println("error: shard rebuild failed for", t.schema.Name+".", t.Name, "shard", index, ":", r)
		}
	}()

	rebuilt := source.rebuild(false)
	source.flushRebuildSuccessor(rebuilt)
	source.mu.Lock()
	t.mu.Lock()
	if t.ShardMode != ShardModeFree || index >= len(t.Shards) || t.Shards[index] != source {
		t.mu.Unlock()
		source.mu.Unlock()
		return
	}
	t.Shards[index] = rebuilt
	previousSchemaTopology := t.publishSchemaTopology(ShardModeFree, t.Shards, t.PDimensions)
	t.mu.Unlock()

	var savePanic any
	func() {
		defer func() { savePanic = recover() }()
		t.schema.save(nil, nil, t)
	}()
	if savePanic != nil {
		t.mu.Lock()
		if index < len(t.Shards) && t.Shards[index] == rebuilt {
			t.Shards[index] = source
		}
		t.schemaTopology.Store(previousSchemaTopology)
		t.mu.Unlock()
		source.mu.Unlock()
		panic(savePanic)
	}

	t.mu.Lock()
	previous := t.topology.Load()
	t.publishTopologyLocked()
	t.mu.Unlock()
	source.mu.Unlock()

	// Overflow publication bypasses the normal database rebuild retirement
	// queue. A scan pinned before the swap can still register an index.
	// Retire only RAM registrations here. File retention is unchanged.
	if rebuilt != source && previous != nil {
		retired := replacedShardGeneration{source, previous.drained, previous.retirementDependencies}
		if retired.ready() {
			source.deregisterRetiredIndexes()
		} else {
			go func() {
				retired.wait()
				source.deregisterRetiredIndexes()
			}()
		}
	}
	t.collectStatistics()
}

// Reserve one generated-ID range per batch without taking the topology mutex
// from inside a shard writer. Explicit IDs advance the same monotonic counter.
func (t *table) reserveAutoIncrement(input tableIDExplicit, generated uint64, tx *TxContext) tableIDReservation {
	if branch := t.transactionAllocator(tx); branch != nil {
		return branch.reserve(input, generated)
	}
	if sharedClusterSource(t) {
		// ALTER already holds the database's exclusive MOSI grant and
		// checkpoints the table in that same schema decision. Sending a
		// counter-only advance back through the INSERT service would take
		// definitionMu.RLock under our own writer. No range is handed out.
		if input.Advance && !input.Observed && generated == 0 && tx.readySchemaLease(t.schema) != nil {
			if t.schema.tables.Get(t.Name) != t {
				panic("ID reservation table generation disappeared")
			}
			return t.reserveLocalAutoIncrement(input, 0)
		}
		return activeNodeCluster().reserveInsertIDs(t, input, generated)
	}
	return t.reserveLocalAutoIncrement(input, generated)
}

// Insert chooses the native execution site before evaluating defaults, allocating
// IDs or taking UNIQUE guards. A delegated command is never replayed after send.
func (t *table) Insert(columns []string, values [][]scm.Scmer, onCollisionCols []string, onCollision scm.Scmer, mergeNull bool, onFirstInsertId func(int64), currentTxArgs ...*TxContext) int {
	if snapshot := t.columnNamesSnapshot.Load(); snapshot != nil && snapshot.hasDeclaredComputations {
		for _, name := range columns {
			if snapshot.exact[name].computed {
				panic("cannot write declared computed column: " + name)
			}
		}
	}
	var tx *TxContext
	if len(currentTxArgs) != 0 {
		tx = currentTxArgs[0]
	}
	if !t.RuntimeOnly {
		tx.readSchema(t.schema, schemaReadDefinitions, nil, nil)
	}
	if t.retired.Load() {
		panic("table handle belongs to a rolled-back or dropped definition")
	}
	requireCatalogDML(t)
	tx, finishData := t.insertDataContext(tx)
	defer finishData()

	if tx != nil && tx.mutationOperation != nil {
		release := tx.mutationOperation.borrowMutation(tx)
		defer func() {
			failure := recover()
			release(failure)
			if failure != nil {
				panic(failure)
			}
		}()
	}
	input := tx.mutationInputFor(t)
	if input != nil {
		if input.event != nativeMutationInsert || !onCollision.IsNil() {
			panic("private declaration input requires its checked INSERT producer without collision callbacks")
		}
	}
	t.requireStatementTriggerMutation(tx, nativeMutationInsert)
	t.admitCheckMutation(tx, "INSERT")
	if tx != nil {
		tx.admitCatalogMutation(t)
		tx.noteNativeRowAccess(t)
	}
	var releaseAdmission func()
	if !onCollision.IsNil() && collisionMutates(onCollisionCols) {
		releaseAdmission = t.admitNativeMutationCallbacks(tx)
	} else {
		releaseAdmission = t.admitNativeWrite(tx, tableRowWriteAdmission)
	}
	defer releaseAdmission()
	// Whole-statement undo also protects ordinary synchronous row callbacks.
	// Collision support depends on this admitted target's declarations, not
	// on whether an enclosing producer owns that same undo boundary.
	if tx.hasStatementUndo() && !onCollision.IsNil() &&
		(t.hasCheckConstraints.Load() || t.statementTriggerEvents.Load() != 0) {
		panic("checked statement does not support INSERT collision handlers")
	}
	replicationCheckWriteTable(t, tx)
	// Without a placement boundary this invocation already owns admission
	// through the end of Insert. A cluster handoff or a replication writer
	// still revalidates locally after placement, just as a receiving peer does.
	if !sharedClusterSource(t) && activeReplication(t.schema) == nil {
		return t.insertAdmitted(columns, values, onCollisionCols, onCollision, mergeNull, onFirstInsertId, tx, input)
	}
	if count, handled := t.placeInsert(columns, values, onCollisionCols, onCollision, mergeNull, onFirstInsertId, tx); handled {
		return count
	}
	return t.insertLocal(columns, values, onCollisionCols, onCollision, mergeNull, onFirstInsertId, tx)
}

func (t *table) insertLocal(columns []string, values [][]scm.Scmer, onCollisionCols []string, onCollision scm.Scmer, mergeNull bool, onFirstInsertId func(int64), currentTxArgs ...*TxContext) int {
	var currentTx *TxContext
	if len(currentTxArgs) > 0 {
		currentTx = currentTxArgs[0]
	}
	input := currentTx.mutationInputFor(t)
	if input != nil && (input.event != nativeMutationInsert || !onCollision.IsNil()) {
		panic("private declaration input requires its checked INSERT producer without collision callbacks")
	}
	// Insert has already resolved and borrowed its exact writer invocation.
	// Remote callers supply their public invocation; private data views are
	// nonserializable. Resolving again here adds a lease to every streaming row.
	t.admitCheckMutation(currentTx, "INSERT")
	if currentTx != nil {
		currentTx.admitCatalogMutation(t)
		currentTx.noteNativeRowAccess(t)
	}
	var releaseAdmission func()
	if !onCollision.IsNil() && collisionMutates(onCollisionCols) {
		releaseAdmission = t.admitNativeMutationCallbacks(currentTx)
	} else {
		releaseAdmission = t.admitNativeWrite(currentTx, tableRowWriteAdmission)
	}
	defer releaseAdmission()
	replicationCheckWriteTable(t, currentTx)
	return t.insertAdmitted(columns, values, onCollisionCols, onCollision, mergeNull, onFirstInsertId, currentTx, input)
}

func (t *table) insertAdmitted(columns []string, values [][]scm.Scmer, onCollisionCols []string, onCollision scm.Scmer, mergeNull bool, onFirstInsertId func(int64), currentTx *TxContext, input *nativeMutationInput) int {
	keys := mutationUniqueKeys(t, input)
	// A blocked request must not retain UNIQUE guards or routing reservations
	// needed by the SQL LOCK TABLES owner. Shard mutation still rechecks races.
	if t.hasTableLock() {
		t.waitTableLock(SessionStateFromTx(currentTx), querySeqFromTx(currentTx), true)
	}
	result := 0
	inserted := 0
	isIgnore := !onCollision.IsNil() // INSERT IGNORE or ON DUPLICATE KEY UPDATE
	// FK checks are enforced via auto-generated system triggers (see createforeignkey)

	// Bind validation once to the existing declaration publication. A shard
	// rechecks only if DDL replaces it while this INSERT is in flight.
	var validatedSchema *tableColumnNamesSnapshot
	if currentTx == nil {
		validatedSchema = t.rawInsertColumnNames()
	} else {
		validatedSchema = t.columnNamesForTx(currentTx)
	}
	if validatedSchema == nil {
		validatedSchema = t.buildColumnNamesSnapshot(t.Columns, nil)
	}

	t.beginContributionMutation()
	defer t.endContributionMutation()

	columns, values = t.prepareInsertDefaults(columns, values, validatedSchema.declarations)
	earlyTriggers, finalValidators := splitBeforeInsertTriggers(t.mutationTriggers(BeforeInsert, input, currentTx))
	columns, values = t.ExecuteBeforeInsertTriggers(columns, values, earlyTriggers, isIgnore, currentTx, validatedSchema.declarations)
	validateInsertColumns(columns, validatedSchema.declarations)
	// sanitize values (per-row recovery for INSERT IGNORE)
	values = t.sanitizeInsertRows(columns, values, isIgnore, validatedSchema.declarations)
	if len(values) == 0 {
		return 0
	}

	var idsPrepared bool
	columns, values, idsPrepared = t.prepareInsertIDs(columns, values, onFirstInsertId, validatedSchema.declarations, currentTx)
	if idsPrepared {
		onFirstInsertId = nil
	}
	values = t.validateFinalInsertRows(columns, values, finalValidators, isIgnore, currentTx)
	if len(values) == 0 {
		return 0
	}

	topology := t.pinActiveTopology()
	defer func() { topology.releaseOperation() }()
	switchTopology := func(next *tableShardTopology) {
		topology.releaseOperation()
		if next != nil && next.acquireOperation() {
			if t.topology.Load() == next {
				topology = next
				return
			}
			next.releaseOperation()
		}
		topology = t.pinActiveTopology()
	}
	if topology.mode == ShardModeFree { // unpartitioned sharding
		// Helper to get or create a shard with capacity for n rows
		getShardWithCapacity := func(n int64) (*storageShard, func()) {
			for {
				shard, release, next := t.routeFreeInsert(currentTx, topology, n)
				if next == nil {
					continue // reservation contention; keep the existing topology pin
				}
				if next != topology {
					switchTopology(next)
					if topology.mode != ShardModeFree {
						return nil, nil
					}
					continue
				}
				return shard, release
			}
		}

		// For bulk inserts larger than ShardSize, split into chunks
		chunkSize := int(Settings.ShardSize)
		if chunkSize <= 0 {
			panic("ShardSize must be greater than zero for INSERT")
		}
		repartitioned := false
		for start := 0; start < len(values); start += chunkSize {
			end := start + chunkSize
			if end > len(values) {
				end = len(values)
			}
			chunk := values[start:end]

			shard, releaseReservation := getShardWithCapacity(int64(len(chunk)))
			if shard == nil {
				// Repartition completed after this Insert loaded its starting
				// generation. Reload the published partition topology before routing
				// the remaining rows; the old free generation may already have
				// finished its forwarding drain.
				switchTopology(nil)
				values = values[start:]
				repartitioned = true
				break
			}
			func() {
				defer releaseReservation()
				insertRows := func(rows [][]scm.Scmer, validate *uniqueWriteGuard) {
					if validate != nil && validate.reservations != nil {
						if !validate.validReads() {
							panic(uniqueReadRetry{})
						}
						validate.reservations.insert(shard, columns, rows, onFirstInsertId)
						result += len(rows)
						inserted += len(rows)
						return
					}
					writeAccess := shard.GetWrite(currentTx)
					defer writeAccess.Release()
					if validate != nil && !validate.validReads() {
						panic(uniqueReadRetry{})
					}
					writeAccess.shard.Insert(columns, rows, false, validatedSchema, onFirstInsertId, isIgnore, currentTx, validate)
					result += len(rows)
					inserted += len(rows)
				}

				// check unique constraints in a thread safe manner
				if len(keys) > 0 {
					t.ProcessUniqueCollision(columns, chunk, mergeNull, func(chunk [][]scm.Scmer, validate *uniqueWriteGuard) {
						insertRows(chunk, validate)
					}, onCollisionCols, func(errmsg string, data []scm.Scmer) {
						if !onCollision.IsNil() {
							// Evaluate onCollision and add to affected rows per MySQL semantics
							// - inserted rows already counted above
							// - on duplicate: count 2 if changed, 1 if no-op
							ret := scm.Apply(onCollision, data...)
							switch {
							case ret.IsBool():
								if ret.Bool() {
									result += 2
								} else {
									result++
								}
							case ret.IsInt():
								result += int(ret.Int())
							case ret.IsFloat():
								result += int(ret.Float())
							default:
								// Fallback: consider as one affected row
								result++
							}
						} else {
							panic(sqldb.NewSQLError1(1062, "23000", "Duplicate entry in table %s: %s", t.Name, errmsg))
						}
					}, 0, currentTx, nil, []*storageShard{shard}, input, nil)
				} else {
					// physically insert (no unique constraints)
					insertRows(chunk, nil)
				}
			}()
		}
		if !repartitioned {
			goto insertDone
		}
		// fall through to partition path with remaining values
	}
	{
		// partitions
		// TODO: check which shards are involved; a sharding dimension column must be present in ALL unique keys, otherwise we cannot prune
		dims := topology.dimensions
		// Free routing may have switched to a newly published hash topology.
		// Bind generated routing values to that retained publication as well.
		if !idsPrepared {
			columns, values, idsPrepared = t.prepareInsertIDs(columns, values, onFirstInsertId, validatedSchema.declarations, currentTx)
			if idsPrepared {
				onFirstInsertId = nil
			}
		}
		partitionShards := topology.shards
		translatable := make([]int, len(dims))
		omittedPartitions := make([]int, len(dims))
		for i, cd := range dims {
			translatable[i] = -1
			for j, col := range columns {
				if cd.Column == col {
					translatable[i] = j
					break
				}
			}
			if translatable[i] >= 0 {
				continue
			}
			defaultValue := scm.NewNil()
			for _, col := range validatedSchema.declarations {
				if cd.Column == col.Name {
					defaultValue = col.defaultValue()
					if col.AutoIncrement {
						// Generated AUTO_INCREMENT values are monotonically above the
						// values from which the immutable range pivots were derived.
						omittedPartitions[i] = cd.NumPartitions - 1
						break
					}
					omittedPartitions[i] = computeShardDimensionIndex(cd, defaultValue)
					break
				}
			}
		}

		partitionForRow := func(row []scm.Scmer) int {
			shardnum := 0
			for j, dim := range dims {
				partition := omittedPartitions[j]
				if colidx := translatable[j]; colidx >= 0 && colidx < len(row) {
					partition = computeShardDimensionIndex(dim, row[colidx])
				}
				shardnum = shardnum*dim.NumPartitions + partition
			}
			return shardnum
		}
		if sharedClusterSource(t) {
			// Native transactions retain modified generations until commit.
			// Group rows by partition. The batch admission below releases partial
			// writer sets before any wait, including on remote decisions.
			values = append([][]scm.Scmer(nil), values...)
			slices.SortStableFunc(values, func(a, b []scm.Scmer) int { return partitionForRow(a) - partitionForRow(b) })
		}

		if sharedClusterSource(t) {
			// Check every logical key before taking a data writer. A constraint
			// may span all buckets even when the primary key routes to one.
			// After checking, obtain the actual targets in partition order and
			// validate the retained read generations before publishing any row.
			needed := make([]bool, len(partitionShards))
			for _, row := range values {
				needed[partitionForRow(row)] = true
			}
			var targets []*storageShard
			for bucket, selected := range needed {
				if selected {
					targets = append(targets, partitionShards[bucket])
				}
			}
			var writes []WriteAccess
			releaseWrites := func() {
				for i := len(writes) - 1; i >= 0; i-- {
					writes[i].Release()
				}
				writes = nil
			}
			defer releaseWrites()
			insertRows := func(rows [][]scm.Scmer, validate *uniqueWriteGuard) {
				if validate != nil && validate.reservations != nil {
					if !validate.validReads() {
						panic(uniqueReadRetry{})
					}
					for start := 0; start < len(rows); {
						bucket := partitionForRow(rows[start])
						end := start + 1
						for end < len(rows) && partitionForRow(rows[end]) == bucket {
							end++
						}
						validate.reservations.insert(partitionShards[bucket], columns, rows[start:end], onFirstInsertId)
						result += end - start
						inserted += end - start
						start = end
					}
					return
				}
				if writes == nil {
					targets := make([]*storageShard, 0, min(len(rows), len(partitionShards)))
					for i, need := range needed {
						if need {
							targets = append(targets, partitionShards[i])
						}
					}
					acquired := getShardWrites(targets, currentTx)
					writes = make([]WriteAccess, len(partitionShards))
					for i, need := range needed {
						if need {
							writes[i], acquired = acquired[0], acquired[1:]
						}
					}
				}
				if validate != nil && !validate.validReads() {
					releaseWrites()
					panic(uniqueReadRetry{})
				}
				for start := 0; start < len(rows); {
					bucket := partitionForRow(rows[start])
					end := start + 1
					for end < len(rows) && partitionForRow(rows[end]) == bucket {
						end++
					}
					writes[bucket].shard.Insert(columns, rows[start:end], false, validatedSchema, onFirstInsertId, isIgnore, currentTx, validate)
					result += end - start
					inserted += end - start
					start = end
				}
			}
			if len(keys) > 0 {
				t.ProcessUniqueCollision(columns, values, mergeNull, insertRows, onCollisionCols, func(errmsg string, data []scm.Scmer) {
					if onCollision.IsNil() {
						panic(sqldb.NewSQLError1(1062, "23000", "Duplicate entry in table %s: %s", t.Name, errmsg))
					}
					ret := scm.Apply(onCollision, data...)
					switch {
					case ret.IsBool():
						if ret.Bool() {
							result += 2
						} else {
							result++
						}
					case ret.IsInt():
						result += int(ret.Int())
					case ret.IsFloat():
						result += int(ret.Float())
					default:
						result++
					}
				}, 0, currentTx, nil, targets, input, nil)
			} else {
				insertRows(values, nil)
			}
			goto insertDone
		}

		checkUniqueForShard := func(s *storageShard, values [][]scm.Scmer) {
			// ensure shard is loaded and writable for inserts
			writeAccess := s.GetWrite(currentTx)
			rel := writeAccess.Release
			s = writeAccess.shard
			defer rel()
			// check unique constraints in a thread safe manner
			if len(keys) > 0 {
				// this function will do the locking for us
				t.ProcessUniqueCollision(columns, values, mergeNull, func(values [][]scm.Scmer, validate *uniqueWriteGuard) {
					if !validate.validReads() {
						panic(uniqueReadRetry{})
					}
					// physically insert
					s.Insert(columns, values, false, validatedSchema, onFirstInsertId, isIgnore, currentTx, validate)
					result += len(values)
					inserted += len(values)
				}, onCollisionCols, func(errmsg string, data []scm.Scmer) {
					if !onCollision.IsNil() {
						// Evaluate onCollision and add to affected rows per MySQL semantics
						ret := scm.Apply(onCollision, data...)
						switch {
						case ret.IsBool():
							if ret.Bool() {
								result += 2
							} else {
								result++
							}
						case ret.IsInt():
							result += int(ret.Int())
						case ret.IsFloat():
							result += int(ret.Float())
						default:
							result++
						}
					} else {
						panic(sqldb.NewSQLError1(1062, "23000", "Duplicate entry in table %s: %s", t.Name, errmsg))
					}
				}, 0, currentTx, nil, []*storageShard{s}, input, nil)
			} else {
				// physically insert (parallel)
				s.Insert(columns, values, false, validatedSchema, onFirstInsertId, isIgnore, currentTx, nil)
				result += len(values)
				inserted += len(values)
			}
		}

		last_i := 0
		var last_shard *storageShard = nil
		for i := 0; i < len(values); i++ {
			shardnum := partitionForRow(values[i])
			shard := partitionShards[shardnum]
			if i > 0 && shard != last_shard {
				checkUniqueForShard(last_shard, values[last_i:i]) // shard has changed: bulk insert all items that belong to this shard
				last_i = i
			}
			last_shard = shard
		}
		if last_i < len(values) { // bulk insert the rest
			checkUniqueForShard(last_shard, values[last_i:])
		}
	}

insertDone:
	t.adjustPlannerRows(int64(inserted))
	return result
}

func (t *table) sanitizeInsertRows(columns []string, values [][]scm.Scmer, isIgnore bool, schemaColumns []*column) [][]scm.Scmer {
	type sanitizerAt struct {
		index         int
		autoIncrement bool
		apply         func(scm.Scmer) scm.Scmer
	}
	sanitizers := make([]sanitizerAt, 0, len(columns))
	for i, col := range columns {
		for _, colDesc := range schemaColumns {
			if col == colDesc.Name && colDesc.sanitizer != nil {
				sanitizers = append(sanitizers, sanitizerAt{
					index: i, autoIncrement: colDesc.AutoIncrement, apply: colDesc.sanitizer,
				})
				break
			}
		}
	}
	if len(sanitizers) == 0 {
		return values
	}

	// Insert accepts caller-owned rows. Sanitization must not rewrite those
	// slices: callers may reuse a prepared row in concurrent inserts.
	sanitize := func(input []scm.Scmer) []scm.Scmer {
		row := append([]scm.Scmer(nil), input...)
		for _, sanitizer := range sanitizers {
			if sanitizer.index >= len(row) || sanitizer.autoIncrement && row[sanitizer.index].IsNil() {
				continue
			}
			row[sanitizer.index] = sanitizer.apply(row[sanitizer.index])
		}
		return row
	}
	if isIgnore {
		filtered := make([][]scm.Scmer, 0, len(values))
		for _, input := range values {
			ok := true
			var row []scm.Scmer
			func() {
				defer func() {
					if r := recover(); r != nil {
						ok = false
					}
				}()
				row = sanitize(input)
			}()
			if ok {
				filtered = append(filtered, row)
			}
		}
		return filtered
	}

	sanitized := make([][]scm.Scmer, len(values))
	for i, row := range values {
		sanitized[i] = sanitize(row)
	}
	return sanitized
}

func (t *table) isRepartitionSource(shard *storageShard) bool {
	sources := t.repartitionSources.Load()
	if sources == nil {
		return false
	}
	_, ok := sources.set[shard]
	return ok
}

func (t *table) dualWriteInsertFromOld(oldShard *storageShard, firstOldRecid uint32, columns []string, values [][]scm.Scmer, currentTx *TxContext) {
	if t.PShards == nil || len(values) == 0 {
		return
	}
	dims := t.PDimensions
	shardcols := make([]scm.Scmer, len(dims))
	translatable := make([]int, len(dims))
	for i, cd := range dims {
		translatable[i] = -1
		for j, col := range columns {
			if cd.Column == col {
				translatable[i] = j
				break
			}
		}
	}

	lastI := 0
	lastPSI := -1
	var lastShard *storageShard
	flush := func(end int) {
		if lastShard == nil || end <= lastI {
			return
		}
		firstNewRecid := func() uint32 {
			access := lastShard.GetWrite(currentTx)
			defer access.Release()
			return access.shard.insertReplica(columns, values[lastI:end], false, currentTx)
		}()
		for i := lastI; i < end; i++ {
			t.recordRepartitionTranslation(oldShard, firstOldRecid+uint32(i), translatedRecid{
				pshardIdx: lastPSI,
				newRecid:  firstNewRecid + uint32(i-lastI),
				inDelta:   true,
			})
		}
	}

	for i := 0; i < len(values); i++ {
		for j, colidx := range translatable {
			if colidx >= 0 && colidx < len(values[i]) {
				shardcols[j] = values[i][colidx]
			} else {
				shardcols[j] = scm.NewNil()
			}
		}
		psi := computeShardIndex(dims, shardcols)
		shard := t.PShards[psi]
		if i > 0 && shard != lastShard {
			flush(i)
			lastI = i
		}
		lastPSI = psi
		lastShard = shard
	}
	flush(len(values))
}

// dualWriteDelete forwards a DELETE to PShards during repartition.
// For rows in the Phase B snapshot (present in repartitionTranslation),
// it uses the translation map to find the exact PShard recid. Post-snapshot
// dual-written rows extend the same translation map as they are inserted.
func (t *table) dualWriteDelete(oldShard *storageShard, oldRecid uint32, currentTx *TxContext) {
	if currentTx != nil {
		currentTx.addRepartitionDelete(t, oldShard, oldRecid)
		return
	}
	if tr, ok := t.lookupRepartitionTranslation(oldShard, oldRecid); ok {
		t.appendPendingRepartitionDelete(tr)
		return
	}
	t.appendPendingRepartitionSourceDelete(oldShard, oldRecid)
}

/*
checks a number of datasets for unique collisions.
For each block of datasets that pass, success is called.
For each single unique collision that fails, failure is called.
*/
func (t *table) nextUniqueConstraint(columns []string, idx int, input *nativeMutationInput) int {
	keys := mutationUniqueKeys(t, input)
	for ; idx < len(keys); idx++ {
		autoAssigned := false
		for _, keyCol := range keys[idx].Cols {
			provided := false
			for _, col := range columns {
				if col == keyCol {
					provided = true
					break
				}
			}
			if provided {
				continue
			}
			var declarations []*column
			if input != nil {
				declarations = input.columns
			} else {
				declarations = t.columnDeclarations()
			}
			for _, col := range declarations {
				if col.Name == keyCol && (col.AutoIncrement || col.hasDefault()) {
					autoAssigned = true
					break
				}
			}
			if autoAssigned {
				break
			}
		}
		if !autoAssigned {
			break
		}
	}
	return idx
}

// uniquePendingKeys tracks only the not-yet-written prefix of one constraint.
// Hashing narrows candidate comparisons; Equal remains the membership proof.
// Mixed coercing columns omit their hash component because Equal's cross-type
// conversions do not define a general hash equivalence (e.g. numeric-prefix
// strings). The other columns can still narrow candidate comparisons.
type uniquePendingKeys struct {
	table     *table
	columns   []string
	rows      [][]scm.Scmer
	positions []int
	heads     map[uint64]int
	next      []int
	families  []uint8
}

func newUniquePendingKeys(t *table, columns []string, rows [][]scm.Scmer, positions []int, compareNulls bool) uniquePendingKeys {
	pending := uniquePendingKeys{table: t, columns: columns, rows: rows, positions: positions}
	if len(rows) < 2 {
		return pending
	}
	pending.heads = make(map[uint64]int, len(rows))
	pending.next = make([]int, len(rows))
	pending.families = make([]uint8, len(positions))
	for i, position := range positions {
		if position < 0 {
			continue
		}
		family := uint8(0)
		hasNull := false
		for _, row := range rows {
			value := row[position]
			kind := uint8(0)
			switch {
			case value.IsNil():
				hasNull = true
				continue
			case value.IsInt(), value.IsFloat():
				kind = 1
			case value.IsString():
				kind = 2
			case value.IsSymbol():
				kind = 3
			case value.IsBool():
				kind = 4
			case value.IsDate():
				kind = 5
			}
			if kind == 0 || (family != 0 && family != kind) {
				family = 0
				break
			}
			family = kind
		}
		if hasNull && compareNulls {
			switch family {
			case 2:
				// Equal compares nil with text through Bool. Keep every falsy
				// spelling in nil's bucket without collapsing text equality.
				family = 6
			case 3, 5:
				family = 0
			}
		}
		pending.families[i] = family
	}
	return pending
}

func (p *uniquePendingKeys) remember(rowIndex int, key []scm.Scmer) bool {
	if p.heads == nil {
		return false
	}
	hash := uint64(0)
	for i, value := range key {
		switch p.families[i] {
		case 0:
			continue
		case 1:
			if value.IsNil() {
				value = scm.NewInt(0)
			}
		case 2, 6:
			text := ""
			if !value.IsNil() && (p.families[i] != 6 || value.Bool()) {
				text = scm.String(value)
			}
			value = scm.NewString(text)
		case 4:
			if value.IsNil() {
				value = scm.NewBool(false)
			}
		}
		part := scm.HashKey(value)
		if p.families[i] == 2 || p.families[i] == 6 {
			part, _ = p.table.uniqueColumnHash(p.columns[i], value)
		}
		hash = (hash ^ part) * 1099511628211
	}
	for previous := p.heads[hash] - 1; previous >= 0; previous = p.next[previous] {
		matched := true
		for i, position := range p.positions {
			value := scm.NewNil()
			if position >= 0 {
				value = p.rows[previous][position]
			}
			if !p.table.uniqueColumnEqual(p.columns[i])(value, key[i]) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	p.next[rowIndex] = p.heads[hash] - 1
	p.heads[hash] = rowIndex + 1
	return false
}

// Ephemeral helpers and system configuration are local even while a node is
// replicating user databases. Match the native shard GetWrite boundary.
func (t *table) uniqueUsesMOSI() bool {
	return activeReplication(t.schema) != nil && validReplicaDatabase(t.schema.Name) && !t.isEphemeralQueryTable()
}

func (t *table) ProcessUniqueCollision(columns []string, values [][]scm.Scmer, mergeNull bool, success func([][]scm.Scmer, *uniqueWriteGuard), onCollisionCols []string, failure func(string, []scm.Scmer), idx int, currentTx *TxContext, borrowed *uniqueWriteGuard, targets []*storageShard, input *nativeMutationInput, exclude *recMapTarget) {
	guard := t.guardUniqueWrites(columns, values, mergeNull, idx, currentTx, input)
	if exclude != nil {
		// Only the existing UPDATE callback may supply this local source. Its
		// retained native writer and original guard own the lifetime; the row
		// coordinate itself grants no mutation or declaration authority.
		sameOwner := borrowed != nil && (borrowed.tx == nil && currentTx == nil || borrowed.tx != nil && currentTx != nil && borrowed.tx.transactionState == currentTx.transactionState)
		if exclude.shard == nil || exclude.shard.t != t || borrowed == nil || borrowed.table != t || borrowed.input != input || !sameOwner || len(values) != 1 {
			panic("UNIQUE exclusion requires its original native UPDATE source")
		}
	}
	if borrowed != nil {
		if borrowed.input != input {
			panic("UNIQUE check lost its actual declaration input")
		}
		if t.uniqueUsesMOSI() && borrowed.ownedShard != nil && borrowed.reservations == nil {
			t.processReservedUniqueCollision(columns, values, mergeNull, success, onCollisionCols, failure, idx, currentTx, borrowed, append(targets, borrowed.ownedShard), exclude)
			return
		}
		borrowed.extend(guard.mask)
		t.processUniqueCollision(columns, values, mergeNull, success, onCollisionCols, failure, idx, currentTx, borrowed, exclude)
		return
	}
	defer guard.release()
	if t.uniqueUsesMOSI() {
		if len(onCollisionCols) == 0 {
			values = t.uniqueReadOnlyPrefix(columns, values, mergeNull, currentTx, failure)
			if len(values) == 0 {
				return
			}
		}
		t.processReservedUniqueCollision(columns, values, mergeNull, success, onCollisionCols, failure, idx, currentTx, &guard, targets, exclude)
		return
	}
	guard.lock()
	t.processUniqueCollision(columns, values, mergeNull, success, onCollisionCols, failure, idx, currentTx, &guard, exclude)
}

// Replicated and shared-cluster batches acquire their native MOSI participants
// before taking key stripes. Ordinary standalone batches retain the direct path.
func (t *table) processReservedUniqueCollision(columns []string, values [][]scm.Scmer, mergeNull bool, success func([][]scm.Scmer, *uniqueWriteGuard), onCollisionCols []string, failure func(string, []scm.Scmer), idx int, currentTx *TxContext, guard *uniqueWriteGuard, targets []*storageShard, exclude *recMapTarget) {
	var retries uint
	for {
		retry := false
		var busy *uniqueReservationBusy
		func() {
			defer func() {
				if value := recover(); value != nil {
					if contention, ok := value.(uniqueReservationBusy); ok {
						if guard.ownedShard != nil {
							panic(sqldb.NewSQLError1(1213, "40001", "Concurrent UNIQUE update reservation; retry transaction"))
						}
						busy = &contention
						retry = true
						return
					}
					if _, invalid := value.(uniqueReadRetry); invalid {
						// Earlier statements/chunks remain applied exactly once. Only
						// effects from this invocation forbid replaying its preflight.
						if guard.wrote {
							panic(sqldb.NewSQLError1(1213, "40001", "UNIQUE read generation changed after a batch write"))
						}
						retry = true
						return
					}
					panic(value)
				}
			}()
			guard.reservations = t.reserveUniqueDomain(columns, values, mergeNull, currentTx, targets, guard)
			complete := false
			defer func() {
				if !complete || guard.ownedShard == nil {
					guard.reservations.close(complete)
				}
			}()
			t.processUniqueCollision(columns, values, mergeNull, func(rows [][]scm.Scmer, validate *uniqueWriteGuard) {
				success(rows, validate)
				guard.wrote = guard.wrote || len(rows) != 0
			}, onCollisionCols, failure, idx, currentTx, guard, exclude)
			complete = true
		}()
		if !retry {
			return
		}
		if busy != nil {
			t.admitUnique(*busy, currentTx)
		}
		ctx := scanQueryContext(currentTx, context.Background())
		// Only unmodified preflight work is retried. Jitter prevents peers
		// upgrading the same key from repeatedly invalidating each other's
		// read proof in lockstep. No normal batch or reader waits here.
		limit := min(time.Millisecond, (10*time.Microsecond)<<min(retries, 7))
		retries++
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(limit))) + time.Microsecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			panic(ctx.Err())
		case <-timer.C:
		}
	}
}

func (t *table) processUniqueCollision(columns []string, values [][]scm.Scmer, mergeNull bool, success func([][]scm.Scmer, *uniqueWriteGuard), onCollisionCols []string, failure func(string, []scm.Scmer), idx int, currentTx *TxContext, guard *uniqueWriteGuard, exclude *recMapTarget) {
	columnInput := t.bindColumnInput(currentTx)
	keys := mutationUniqueKeys(t, guard.input)
	// An omitted generated key skips only its own constraint. Keep the outer
	// invocation's lock ownership when the first checked key is a later UNIQUE.
	checkedVersion := guard.version
	idx = t.nextUniqueConstraint(columns, idx, guard.input)
	// check for duplicates
	if idx >= len(keys) {
		success(values, guard) // we finally made it, these values have passed all unique checks
		return
	}
	uniq := keys[idx]
	compareNulls := mergeNull || uniq.NullsNotDistinct
	accessSchema := newExactScanAccessSchema(uniq.Cols)
	t.AddPartitioningScore(uniq.Cols, false) // increases partitioning score, so partitioning is improved
	{
		key := make([]scm.Scmer, len(uniq.Cols))
		keyIdx := make([]int, len(uniq.Cols))
		for i, col := range uniq.Cols {
			keyIdx[i] = -1 // omitted nullable columns contribute NULL, not row[0]
			for j, col2 := range columns {
				if col == col2 {
					keyIdx[i] = j
				}
			}
		}

		probeAccess := exactScanAccess(accessSchema, key)
		probeAccess.columnInput = columnInput

		topology := t.pinActiveTopology()
		defer topology.releaseOperation()
		shardlist := topology.shards
		// Source visibility remains authoritative throughout the repartition drain.
		// Read immutable publications, never mutable Shards/PDimensions here.
		sources := t.repartitionSources.Load()
		repartitioning := t.repartitionDualWriteActive.Load() && sources != nil
		if repartitioning {
			shardlist = sources.shards
		}

		// Compute the existing probe domain before loading any shard. NULLs
		// skipped by this key need no read access, and partition-local keys
		// retain only the shards reached by this batch.
		prepareKey := func(row []scm.Scmer) bool {
			needsProbe := true
			for i, colidx := range keyIdx {
				if colidx < 0 {
					key[i] = scm.NewNil()
				} else {
					key[i] = row[colidx]
				}
				if !compareNulls && key[i].IsNil() {
					needsProbe = false
				}
			}
			return needsProbe
		}
		var neededBuffer [8]bool
		needed := neededBuffer[:]
		if len(shardlist) > len(needed) {
			needed = make([]bool, len(shardlist))
		}
		needed = needed[:len(shardlist)]
		neededShards := make(map[*storageShard]bool)
		for _, row := range values {
			if prepareKey(row) {
				for _, shard := range t.uniqueProbeShards(topology, uniq.Cols, key) {
					neededShards[shard] = true
				}
			}
		}
		for i, shard := range shardlist {
			needed[i] = neededShards[shard]
		}

		// Retain each generation once for this unique-check batch, outside the
		// row/key probe loops. Collision callbacks may panic or recursively scan;
		// neither path may leak a lease or let eviction detach prepared columns.
		var readAccessBuffer [8]ReadAccess
		readAccesses := readAccessBuffer[:]
		if len(shardlist) > len(readAccesses) {
			readAccesses = make([]ReadAccess, len(shardlist))
		}
		readAccesses = readAccesses[:len(shardlist)]
		defer func() {
			for _, access := range readAccesses {
				access.Release()
			}
		}()
		resolvedShards := make(map[*storageShard]*storageShard)
		for i, shard := range shardlist {
			if needed[i] && !sharedClusterSource(t) {
				readAccesses[i] = shard.acquireReadForScan(currentTx, nil, nil)
				if current := readAccesses[i].shard; current != nil && current != shard {
					// Acquisition may install a native successor while this check
					// retains the preceding topology. Probe the generation actually
					// acquired, rather than an old source missing newer keys.
					resolvedShards[shard] = current
				}
			}
		}

		pending := newUniquePendingKeys(t, uniq.Cols, values, keyIdx, compareNulls)
		last_j := 0
		for j, row := range values {
			shardlist2 := shardlist
			skipUniqueCheck := !prepareKey(row)
			if skipUniqueCheck {
				goto nextrow
			}
			shardlist2 = t.uniqueProbeShards(topology, uniq.Cols, key)
			if len(resolvedShards) != 0 {
				shardlist2 = append([]*storageShard(nil), shardlist2...)
				for i, shard := range shardlist2 {
					if current := resolvedShards[shard]; current != nil {
						shardlist2[i] = current
					}
				}
			}
			if pending.remember(j, key) {
				// Publish the unwritten prefix through every remaining constraint
				// before probing this key again. A later constraint may reject it.
				nextConstraint := idx + 1
				if checkedVersion != guard.version {
					nextConstraint = 0 // a callback admitted other writers; recheck keys
				}
				t.processUniqueCollision(columns, values[last_j:j], mergeNull, success, onCollisionCols, failure, nextConstraint, currentTx, guard, exclude)
				last_j = j
				clear(pending.heads)
				pending.remember(j, key)
			}
			for _, s := range shardlist2 {
				var uid uint32
				var present bool
				var reservedValues []scm.Scmer
				if guard.reservations != nil {
					uid, present, reservedValues = guard.reservations.probe(s, uniq.Cols, key, onCollisionCols, exclude)
				} else if sharedClusterSource(t) {
					present = s.probeUnique(probeAccess, currentTx, exclude)
				} else {
					uid, present = s.GetRecordidForUnique(probeAccess, currentTx, true, exclude)
				}
				if present {
					// found a unique collision
					if j != last_j {
						nextConstraint := idx + 1
						if checkedVersion != guard.version {
							nextConstraint = 0 // callback allowed another writer; recheck earlier keys
						}
						t.processUniqueCollision(columns, values[last_j:j], mergeNull, success, onCollisionCols, failure, nextConstraint, currentTx, guard, exclude) // flush
					}
					last_j = j + 1
					clear(pending.heads)
					if guard.reservations != nil {
						for i, column := range onCollisionCols {
							if column == "$update" {
								reservedValues[i] = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
									changes := scm.NewNil()
									if len(args) > 0 {
										changes = args[0]
									}
									return guard.reservations.update(s, uid, changes)
								})
							} else if strings.HasPrefix(column, "$set:") {
								reservedValues[i] = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
									if len(args) == 0 {
										return scm.NewBool(true)
									}
									return guard.reservations.setValue(s, uid, column[5:], args[0])
								})
							} else if strings.HasPrefix(column, "NEW.") {
								for j, name := range columns {
									if column[4:] == name {
										reservedValues[i] = row[j]
									}
								}
							}
						}
						guard.wrote = true
						failure(uniq.Id, reservedValues)
						goto nextrow
					}
					func() {
						mutating := collisionMutates(onCollisionCols)
						if !mutating {
							guard.unlock()
							defer guard.lock()
						}
						callbackGuard := guard
						if sharedClusterSource(t) && !mutating && len(onCollisionCols) != 0 {
							// Only a callback that consumes stored values needs the
							// collision shard here. IGNORE needs no local payload.
							access := s.getRead(currentTx, shardReadOptions{mutation: true})
							defer access.Release()
							if access.shard != s {
								panic(uniqueReadRetry{})
							}
							uid, present = s.GetRecordidForUnique(probeAccess, currentTx, true, exclude)
							if !present {
								panic(uniqueReadRetry{})
							}
						}
						if mutating {
							if activeReplication(t.schema) == nil && len(t.Triggers) != 0 && len(t.mutationTriggers(BeforeUpdate, guard.input, currentTx)) != 0 {
								batchMask := guard.mask
								// Never wait for a native writer while retaining a stripe.
								guard.releaseKeys()
								mutation := s.mutationGuard(currentTx)
								defer mutation.release()
								defer func() {
									guard.unlock()
									guard.mask.include(batchMask)
									guard.lock()
								}()
								uid, present = s.GetRecordidForUnique(probeAccess, currentTx, true, exclude)
								if !present {
									guard.mask.include(batchMask)
									guard.lock()
									// Recheck only this untouched row. Earlier collision
									// callbacks in this batch must never be replayed.
									t.processUniqueCollision(columns, values[j:j+1], mergeNull, success, onCollisionCols, failure, 0, currentTx, guard, exclude)
									return
								}
							}
							// MOSI admission already serializes the native shard writer.
							// Drop local key ownership before network acquisition and
							// keep it dropped until that writer has been released.
							if activeReplication(t.schema) != nil {
								guard.unlock()
								defer guard.lock()
								callbackGuard = nil
							}
							access := s.GetWrite(currentTx)
							defer access.Release()
							if access.shard != s || !guard.validReads() {
								panic(uniqueReadRetry{})
							}
							if callbackGuard == nil {
								var present bool
								uid, present = s.GetRecordidForUnique(probeAccess, currentTx, true, exclude)
								if !present {
									panic(uniqueReadRetry{})
								}
							}
							if callbackGuard != nil && len(keys) > 1 && (len(t.Triggers) == 0 || len(t.mutationTriggers(BeforeUpdate, guard.input, currentTx)) == 0) {
								// Different constraints can collide with the same stored
								// row. Include that row's canonical keys before reading
								// callback values, not just this INSERT's proposed keys.
								for {
									var cols []string
									for _, constraint := range keys {
										for _, name := range constraint.Cols {
											if !slices.Contains(cols, name) {
												cols = append(cols, name)
											}
										}
									}
									row := make([]scm.Scmer, len(cols))
									for i, name := range cols {
										reader := s.ColumnReaderTx(currentTx, name, false, ReadAuto, columnInput)
										row[i] = reader.GetValue(uid)
										ReleaseColumnReader(reader)
									}
									needed := t.guardUniqueWrites(cols, [][]scm.Scmer{row}, mergeNull, 0, currentTx, guard.input)
									if guard.mask.contains(needed.mask) {
										break
									}
									// No callback has run: release before waiting for the
									// complete ordered stripe set, then re-probe the key.
									guard.unlock()
									guard.mask.include(needed.mask)
									guard.lock()
									var present bool
									uid, present = s.GetRecordidForUnique(probeAccess, currentTx, true, exclude)
									if !present {
										t.processUniqueCollision(columns, values[j:j+1], mergeNull, success, onCollisionCols, failure, 0, currentTx, guard, exclude)
										return
									}
								}
							}

						}
						params := make([]scm.Scmer, len(onCollisionCols))
						for i, p := range onCollisionCols {
							if p == "$update" {
								params[i] = scm.NewFunc(s.UpdateFunction(uid, true, false, currentTx, callbackGuard))
							} else if len(p) > 5 && p[:5] == "$set:" {
								cacheColName := p[5:]
								params[i] = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
									if len(args) > 0 {
										return s.setCollisionValue(uid, cacheColName, args[0], currentTx, callbackGuard)
									}
									return scm.NewBool(true)
								})
							} else if len(p) >= 4 && p[:4] == "NEW." {
								for j, c := range columns {
									if p[4:] == c {
										params[i] = row[j]
									}
								}
							} else {
								params[i] = s.ColumnReaderTx(currentTx, p, false, ReadAuto, columnInput).GetValue(uid)
							}
						}
						guard.wrote = true       // a collision callback may publish effects; never replay it
						failure(uniq.Id, params) // mutating callbacks retain their logical key ownership
					}()
					goto nextrow
				}
			}

		nextrow:
		}
		if len(values) != last_j {
			nextConstraint := idx + 1
			if checkedVersion != guard.version {
				nextConstraint = 0
			}
			t.processUniqueCollision(columns, values[last_j:], mergeNull, success, onCollisionCols, failure, nextConstraint, currentTx, guard, exclude) // flush the rest
		}
	}
}

func tempColumnLastUsed(ptr any) time.Time {
	c := ptr.(*column)
	ts := atomic.LoadInt64(&c.lastAccessed)
	if ts == 0 {
		return time.Time{} // never accessed
	}
	return time.Unix(0, ts)
}
