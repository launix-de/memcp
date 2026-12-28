/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

// catalogPartitionMethod partitions system_schema relations by database.
// Pivots hold every attached database name ordered by (case fold, name);
// partition i belongs to database Pivots[i], with files on the system backend.
const catalogPartitionMethod = "database-v1"

func catalogPivotLess(a, b string) bool {
	foldedA, foldedB := scm.CaseFoldKey(a), scm.CaseFoldKey(b)
	if foldedA != foldedB {
		return foldedA < foldedB
	}
	return a < b
}

// catalogPartitionInterval returns the partitions whose database name equals
// value under case folding. An unknown name yields an empty interval.
func catalogPartitionInterval(d shardDimension, value scm.Scmer) (int, int) {
	key := scm.CaseFoldKey(scm.String(value))
	lo := sort.Search(len(d.Pivots), func(i int) bool { return scm.CaseFoldKey(scm.String(d.Pivots[i])) >= key })
	hi := lo
	for hi < len(d.Pivots) && scm.CaseFoldKey(scm.String(d.Pivots[hi])) == key {
		hi++
	}
	return lo, hi - 1
}

func catalogPartitionIndex(d shardDimension, value scm.Scmer) int {
	lo, hi := catalogPartitionInterval(d, value)
	for i := lo; i <= hi; i++ {
		if scm.String(d.Pivots[i]) == scm.String(value) {
			return i
		}
	}
	panic("database " + scm.String(value) + " has no system_schema partition")
}

// catalogRoot is the "catalog" member of schema.json: the database's own
// catalog shards. Readers that predate it ignore the member.
type catalogRoot struct {
	// A source-only checkpoint may retire the last WAL evidence of a change.
	// Carry the dependent generation and column in that same atomic decision.
	LookupRepairs map[uuid.UUID][]string `json:"lookup_repairs,omitempty"`
	Version       int                    `json:"version"`
	Revision      string                 `json:"revision,omitempty"`
	Shards        map[string]string      `json:"shards"`
	Forwards      map[string]string      `json:"forwards,omitempty"`
}

// databaseCatalog owns authoritative definition shards and their last durable
// checkpoint. Go tables/columns are local runtime projections of these rows.
type databaseCatalog struct {
	// Physical checkpoint hints only. Writers never take a catalog or shard
	// lock while holding this mutex. Retired UUIDs cannot match a new shard.
	lookupMu      sync.Mutex
	lookupRepairs map[uuid.UUID][]string
	rootReady     atomic.Bool
	revision      atomic.Pointer[string]
	// Guarded by database.catalogMu: the shards named by the newest root
	// handed to the schema.json commit queue, and files awaiting removal.
	committed   [catalogRelationCount]*storageShard
	committedFP [catalogRelationCount][32]byte
	generation  uint64
	retired     []retiredCatalogShard
	forwards    map[string]string

	// Guarded by database.schemalock: the queryable partition. It changes
	// by DML, so triggers of planner caches over system_schema observe it.
	live   [catalogRelationCount]*storageShard
	liveFP [catalogRelationCount][32]byte
	// Remote MOSI publication advances this too, independently of schemalock.
	liveVersion atomic.Uint64
}

type retiredCatalogShard struct {
	shard        *storageShard
	generation   uint64
	drained      <-chan struct{}
	dependencies []<-chan struct{}
}

var systemSchemaOnce sync.Once
var systemSchemaDB *database

// Collection validates an epoch after enumerating candidates and collecting
// roots. Publications create fresh UUIDs, so a later publication cannot adopt
// an unowned candidate. Backend I/O never holds a global publication lock.
var catalogPublicationEpoch atomic.Uint64
var catalogPublications atomic.Int64

// Retiring generations remain GC roots until native topology readers drain.
var retiringCatalogGenerations sync.Map // UUID -> *storageShard

// systemSchemaTables are the native catalog relations. Each database contributes
// one isolated partition to each relation; checkpoints use these same tables.
var systemSchemaTables [catalogRelationCount]*table

// systemSchema is resolvable by name but absent from the database directory:
// it is never persisted, listed, rebuilt, cleaned or replicated as a database.
func systemSchema() *database {
	systemSchemaOnce.Do(func() {
		db := newDatabase()
		db.Name = systemSchemaName
		db.srState = SHARED
		db.loadOnce.Do(func() {})
		db.transactionOnce.Do(func() {})
		newRelation := func(relation *catalogRelation) *table {
			t := new(table)
			t.DroppedColumns = make(map[string]bool)
			t.schema = db
			t.Name = relation.name
			t.PersistencyMode = Safe
			for _, field := range relation.columns() {
				// The schema and relation identity precede the record fields.
				// They are mandatory on every row, including historical shards
				// and replicated input (validateCatalogRowCells).
				c := &column{Name: field.column, Typ: field.kind.sqlType(), AllowNull: field.key != ""}
				c.UpdateSanitizer()
				t.Columns = append(t.Columns, c)
			}
			t.ShardMode = ShardModePartition
			t.PShards = []*storageShard{}
			t.PDimensions = []shardDimension{{Method: catalogPartitionMethod, Column: "schema_name", Pivots: []scm.Scmer{}}}
			t.publishTopologyLocked()
			t.publishShowColumnsSnapshot(true)
			return t
		}
		for i := range catalogRelations {
			relation := &catalogRelations[i]
			systemSchemaTables[i] = newRelation(relation)
			db.tables.Set(relation.name, systemSchemaTables[i])
		}
		db.publishTableNamesLocked()
		systemSchemaDB = db
	})
	return systemSchemaDB
}

func isSystemSchemaName(name string, ignoreCase bool) bool {
	if ignoreCase {
		return scm.CaseFoldKey(name) == scm.CaseFoldKey(systemSchemaName)
	}
	return name == systemSchemaName
}

func catalogRelationColumns(relation catalogRelationID) []string {
	fields := catalogRelations[relation].columns()
	names := make([]string, len(fields))
	for i, field := range fields {
		names[i] = field.column
	}
	return names
}

// publishCatalogShards replaces (or with nil removes) one database's live
// partition of the relations whose entry is set.
func publishCatalogShards(name string, shards *[catalogRelationCount]*storageShard) {
	for i, t := range systemSchemaTables {
		if shards != nil && shards[i] == nil {
			continue
		}
		var shard *storageShard
		if shards != nil {
			shard = shards[i]
		}
		t.mu.Lock()
		publishCatalogPartitionLocked(t, name, shard)
		t.mu.Unlock()
	}
}

// Same native topology leaf; caller owns this fixed relation's table mutex.
// A nil shard removes a partition. Ordinary callers retain their old wrapper.
func publishCatalogPartitionLocked(t *table, name string, shard *storageShard) {
	dimension := t.PDimensions[0]
	pivots := append([]scm.Scmer(nil), dimension.Pivots...)
	current := append([]*storageShard(nil), t.PShards...)
	position := sort.Search(len(pivots), func(j int) bool { return !catalogPivotLess(scm.String(pivots[j]), name) })
	exists := position < len(pivots) && scm.String(pivots[position]) == name
	switch {
	case shard == nil && !exists:
		return
	case shard == nil:
		pivots = append(pivots[:position], pivots[position+1:]...)
		current = append(current[:position], current[position+1:]...)
	case exists:
		current[position] = shard
	default:
		pivots = append(pivots[:position], append([]scm.Scmer{scm.NewString(name)}, pivots[position:]...)...)
		current = append(current[:position], append([]*storageShard{shard}, current[position:]...)...)
	}
	dimension.Pivots = pivots
	dimension.NumPartitions = len(pivots)
	t.PDimensions = []shardDimension{dimension}
	t.PShards = current
	t.publishTopologyLocked()
}

// buildDiskShard writes rows as a new relation shard on the system backend.
func buildDiskShard(db *database, relation catalogRelationID, rows [][]scm.Scmer, durable bool) *storageShard {
	shard := newCatalogShard(db, relation, rows)
	shard.catalogHome = catalogBackendDatabase()
	shard.catalogDurable = durable
	complete := false
	defer func() {
		if !complete {
			discardUnpublishedShard(shard)
		}
	}()
	// The source already is a dense private snapshot: it needs neither row-ID
	// translation nor a live rebuild's forwarding/transaction handover.
	for _, name := range catalogRelationColumns(relation) {
		values := shard.columns[name].(*StorageSCMER).values
		column := buildColumnStorage(shard.main_count, shard.home(), true, func(emit func(uint32, scm.Scmer)) {
			for i, value := range values {
				emit(uint32(i), value)
			}
		})
		shard.columns[name] = column
		writer := shard.home().persistence.WriteColumn(shard.uuid.String(), name)
		column.Serialize(writer)
		finishColumnWrite(writer, durable)
	}
	writeBlobManifest(shard)
	shard.catalogDurable = false
	shard.registerCachedStorage()
	complete = true
	return shard
}

// loadDiskShard opens a persisted catalog shard of db.
func loadDiskShard(owner, db *database, relation catalogRelationID, id uuid.UUID, version int, snapshot bool) *storageShard {
	// Opening a historical root must not publish a stale stub over an already
	// installed native successor. Bootstrap resolves identity only; GetRead
	// below still acquires the existing MOSI permission before reading payload.
	r := replication.Load()
	if sharedClusterDatabase(owner.Name) {
		r = nil
		if cluster := activeNodeCluster(); cluster != nil {
			r = cluster.manager
		}
	}
	if r != nil && validReplicaDatabase(owner.Name) {
		resource := mosiResource{Database: owner.Name, Table: catalogResourcePrefix + catalogRelations[relation].name, Shard: id.String()}
		if cell := r.lookupCell(resource); cell != nil {
			if current := cell.publishedShard(); current != nil && current.catalogOwner == owner.Name {
				if !snapshot {
					return current
				}
				// Backup admission reads a private descriptor for the completed
				// content, including an admitted rebuild alias, never its live rights.
				if current.uuid.String() == r.canonicalResource(resource).Shard {
					id = current.uuid
				}
			}
		}
	}
	shard := &storageShard{t: systemSchemaTables[relation], uuid: id, catalogHome: db, catalogOwner: owner.Name, catalogVersion: version}
	shard.catalogPrivate.Store(snapshot)
	shard.columns = make(map[string]ColumnStorage)
	shard.deltaColumns = make(map[string]int)
	shard.deletions.Reset()
	shard.setState(COLD)
	return shard
}

// catalogLegacyFieldSource describes ONLY fields introduced by layout6. A
// present but unreadable predecessor file never receives this compatibility
// value, and an absent field in a layout6 shard is corruption, not NULL.
func catalogLegacyFieldSource(relation, name string, version int) (string, bool) {
	if version < 1 || version >= 6 {
		return "", false
	}
	switch relation {
	case "tables", "columns":
		if name == "storage_name" || name == "visible_name" {
			return "name", true
		}
	}
	switch relation {
	case "databases":
		return "", name == "legacy_catalog_version"
	case "tables":
		switch name {
		case "creator_incarnation", "creator_namespace", "catalog_decision", "creator_tx", "catalog_version", "ephemeral", "scoped_schema", "allocator":
			return "", true
		}
	case "columns":
		return "", name == "computor_definition" || name == "default_deferred" || name == "declaration_properties" || name == "scmer_value_version"
	case "foreign_keys":
		return "", name == "untrusted" || name == "disabled"
	case "triggers":
		return "", name == "statement_events" || name == "disabled"
	}
	return "", false
}

// catalogShardRecords reads the visible rows of a catalog shard with their
// record ids, in recid order.
func catalogShardRecords(tx *TxContext, shard *storageShard, columns []string, tableOwners []string) (recids []uint32, rows [][]scm.Scmer) {
	diagnosticRequested := shard
	access := shard.GetRead(tx, false)
	defer access.Release()
	shard = access.shard
	columnInput := shard.t.bindColumnInput(tx)
	if tableOwners != nil {
		ownerColumn := "table_name"
		if shard.t.Name == catalogRelations[catalogTables].name {
			ownerColumn = "storage_name"
			if shard.catalogVersion < 6 {
				ownerColumn = "name"
			}
		}
		selected := make(map[uint32]bool)
		for _, owner := range tableOwners {
			value := scm.NewString(owner)
			bounds := runtimeScanAccess(analyzedBoundaries{{col: ownerColumn, matcher: EqualMatcher, lower: value, upper: value, lowerInclusive: true, upperInclusive: true}})
			bounds.columnInput = columnInput
			part := shard.collectRecSet(bounds, []string{ownerColumn}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				return scm.NewBool(values[0].String() == owner)
			}), tx, SessionStateFromTx(tx))
			part.forEachRange(func(base, count uint32) bool {
				for id := base; id < base+count; id++ {
					selected[id] = true
				}
				return true
			})
		}
		for id := range selected {
			recids = append(recids, id)
		}
		sort.Slice(recids, func(i, j int) bool { return recids[i] < recids[j] })
	} else {
		total := shard.main_count + uint32(len(shard.deltaRows()))
		for id := uint32(0); id < total; id++ {
			visible := !shard.deletions.Get(uint(id))
			if tx != nil {
				visible = tx.IsVisible(shard, id)
			}
			if visible {
				recids = append(recids, id)
			}
		}
	}
	return recids, catalogShardRecordValues(tx, diagnosticRequested, shard, columns, recids, columnInput)
}

// Shared DATA decoding over explicit physical IDs. The caller owns its actual
// input/access; this helper does not choose visibility or acquire native rights.
func catalogShardRecordValues(tx *TxContext, diagnosticRequested, shard *storageShard, columns []string, recids []uint32, columnInput nativeTableInput) (rows [][]scm.Scmer) {
	if len(recids) == 0 {
		return nil
	}
	mainRows := shard.main_count
	delta := shard.deltaRows()
	width := len(columns)
	values := make([]scm.Scmer, len(recids)*width)
	mainEnd := sort.Search(len(recids), func(i int) bool { return recids[i] >= mainRows })
	readers := make([]ColumnReader, width)
	defer releaseColumnReaders(readers)
	deltaPositions := make([]int, width)
	shard.mu.RLock()
	for i, name := range columns {
		position, present := shard.deltaColumns[name]
		deltaPositions[i] = -1
		if present {
			deltaPositions[i] = position
		}
	}
	shard.mu.RUnlock()
	for i, name := range columns {
		if mainEnd != 0 {
			storage := shard.getColumnStorageInput(name, false, shard.initializedColumnInput(columnInput), tx)
			restoreBoolean := catalogBooleanMainColumn(shard.t, name)
			readers[i] = newCachedColumnReaderTx(storage, tx, false, ReadCompressed, shard.t, columnInput)
			readers[i].GetValueMulti(recids[:mainEnd], values[i:], width)
			if restoreBoolean {
				for j := 0; j < mainEnd; j++ {
					position := j*width + i
					values[position] = catalogStoredBoolean(values[position])
				}
			}
		}
		if position := deltaPositions[i]; position >= 0 {
			for j := mainEnd; j < len(recids); j++ {
				row := delta[recids[j]-mainRows].Slice()
				if position < len(row) {
					values[j*width+i] = row[position]
				}
			}
		}
	}
	diagnosticNameReported := false
	for i := range recids {
		row := values[i*width : (i+1)*width]
		if shard.catalogVersion < catalogFormatVersion {
			for j, name := range columns {
				diagnosticNonNil := !row[j].IsNil()
				diagnosticWasString := row[j].IsString()
				row[j] = canonicalCatalogStoredCell(shard.catalogVersion, shard.t.Name, name, row[j])
				if !diagnosticNameReported && diagnosticNonNil && name == "name" && shard.t == systemSchemaTables[catalogTables] {
					diagnosticNameReported = diagnosticCatalogNameConversion(&row[0], diagnosticRequested, shard, diagnosticWasString, row[j], columns, row)
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// catalogRowKey identifies a row by its kind-normalized encoding, so rows
// read back from compressed storage compare equal to declaration edits.
func catalogRowKey(fields []catalogField, row []scm.Scmer) string {
	return string(appendCatalogRowKey(nil, fields, row))
}

func appendCatalogRowKey(dst []byte, fields []catalogField, row []scm.Scmer) []byte {
	for i, field := range fields {
		cell := row[i]
		if cell.IsNil() {
			dst = append(dst, 0)
			continue
		}
		dst = append(dst, 1)
		if field.kind == catalogBool {
			if scm.ToBool(cell) {
				dst = append(dst, 1)
			} else {
				dst = append(dst, 0)
			}
			continue
		}
		length := len(dst)
		dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
		switch field.kind {
		case catalogText, catalogJSON:
			// The length prefix guarantees a non-nil destination. Decode
			// fragmented text directly into the key, without an intermediate string.
			if cell.IsBufferString() {
				_, dst = cell.AppendString(dst)
			} else {
				dst = append(dst, cell.String()...)
			}
		case catalogInt:
			dst = strconv.AppendInt(dst, cell.Int(), 10)
		case catalogFloat:
			dst = strconv.AppendFloat(dst, cell.Float(), 'g', -1, 64)
		case catalogList:
			dst = appendCatalogList(dst, cell.Slice())
		}
		binary.LittleEndian.PutUint64(dst[length:], uint64(len(dst)-length-8))
	}
	return dst
}

func catalogFingerprint(relation catalogRelationID, rows [][]scm.Scmer) [32]byte {
	fields := catalogRelations[relation].columns()
	hash := sha256.New()
	var length [8]byte
	var key []byte
	for _, row := range rows {
		key = appendCatalogRowKey(key[:0], fields, row)
		binary.LittleEndian.PutUint64(length[:], uint64(len(key)))
		hash.Write(length[:])
		hash.Write(key)
	}
	var result [32]byte
	hash.Sum(result[:0])
	return result
}

// This is a derived declaration epoch, computed only while loading/exporting
// an entire catalog. Ordinary getters read its published scalar. Physical
// generations and advisory statistics do not change SQL definitions; row order
// is immaterial across compaction and peer transfers. Allocator observations
// advance with row writes/reservations; their durable state is not a declaration.
func catalogDefinitionRevision(rows *catalogRows) string {
	hash := sha256.New()
	var length [8]byte
	for relation, records := range rows {
		fields := catalogRelations[relation].columns()
		var selected []catalogField
		var positions []int
		for i, field := range fields {
			switch field.key {
			case "Shards", "PShards", "PDimensions", "ShardMode", "shard_forwards", "Auto_increment", "allocator",
				"planner_row_estimate", "key_frequencies", "filter_feedback", "PartitioningScore":
				continue
			}
			selected = append(selected, field)
			positions = append(positions, i)
		}
		values := make([]scm.Scmer, len(positions))
		keys := make([][sha256.Size]byte, 0, len(records))
		var key []byte
		for _, row := range records {
			for i, position := range positions {
				values[i] = row[position]
				// Early format-5 legacy imports encoded an absent incarnation as
				// "". Retain those readable cells, but give absence one semantic
				// epoch so unchanged replica definitions need no exclusive lease.
				if relation == int(catalogDatabases) && selected[i].key == "incarnation" && values[i].IsString() && values[i].String() == "" {
					values[i] = scm.NewNil()
				}
			}
			key = appendCatalogRowKey(key[:0], selected, values)
			keys = append(keys, sha256.Sum256(key))
		}
		slices.SortFunc(keys, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
		binary.LittleEndian.PutUint64(length[:], uint64(len(keys)))
		hash.Write(length[:])
		for _, key := range keys {
			hash.Write(key[:])
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (state *databaseCatalog) markLookup(id uuid.UUID, name string) {
	state.lookupMu.Lock()
	defer state.lookupMu.Unlock()
	if state.lookupRepairs == nil {
		state.lookupRepairs = make(map[uuid.UUID][]string)
	}
	names := state.lookupRepairs[id]
	if !slices.Contains(names, name) {
		state.lookupRepairs[id] = append(names, name)
	}
}

func (state *databaseCatalog) forgetLookups(id uuid.UUID) {
	state.lookupMu.Lock()
	delete(state.lookupRepairs, id)
	state.lookupMu.Unlock()
}

func (state *databaseCatalog) lookupSnapshot() map[uuid.UUID][]string {
	state.lookupMu.Lock()
	defer state.lookupMu.Unlock()
	if len(state.lookupRepairs) == 0 {
		return nil
	}
	snapshot := make(map[uuid.UUID][]string, len(state.lookupRepairs))
	for id, names := range state.lookupRepairs {
		snapshot[id] = slices.Clone(names)
		slices.Sort(snapshot[id])
	}
	return snapshot
}

// readCatalogRoot extracts the catalog root of a schema.json, if any.
func readCatalogRoot(data []byte) *catalogRoot {
	if len(data) == 0 {
		return nil
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		panic(fmt.Errorf("invalid schema document: %w", err))
	}
	raw, present := document["catalog"]
	if !present {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		panic("recognized catalog root is null")
	}
	var root catalogRoot
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&root); err != nil {
		panic(fmt.Errorf("invalid required catalog root: %w", err))
	}
	if root.Version < 1 || root.Version > catalogFormatVersion {
		panic(fmt.Errorf("unsupported required catalog version %d", root.Version))
	}
	if root.Version == catalogFormatVersion && len(root.Shards) != int(catalogRelationCount) {
		panic("required catalog root has unknown or missing relation owners")
	}
	seen := make(map[uuid.UUID]bool)
	for i, relation := range catalogRelations {
		if root.Version < 6 && i >= int(catalogChecks) {
			continue
		}
		id, err := uuid.Parse(root.Shards[relation.name])
		if err != nil || id == uuid.Nil {
			panic(fmt.Errorf("required catalog relation %s has no valid shard", relation.name))
		}
		if root.Version == catalogFormatVersion && seen[id] {
			panic("required catalog root aliases distinct relation owners")
		}
		seen[id] = true
	}
	return &root
}

// stripCatalogRoot selects the legacy declaration envelope for legacy admission.
// Native transfers retain their roots and acquire the referenced shards.
func stripCatalogRoot(data []byte) []byte {
	if readCatalogRootMember(data) == nil {
		return data
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return data
	}
	delete(document, "catalog")
	stripped, err := json.Marshal(document)
	if err != nil {
		panic(err)
	}
	return stripped
}

func readCatalogRootMember(data []byte) json.RawMessage {
	var probe struct {
		Catalog json.RawMessage `json:"catalog"`
	}
	if len(data) == 0 || json.Unmarshal(data, &probe) != nil {
		return nil
	}
	return probe.Catalog
}

// loadCatalogDocument reads db's catalog shards named by root and returns
// the equivalent schema document. They become the committed generation.
func (db *database) loadCatalogDocument(root *catalogRoot, snapshot bool, publication catalogNamespacePublication) (document []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	systemSchema()
	revision := root.Revision
	db.catalog.revision.Store(&revision)
	if publication == catalogNamespaceCurrent {
		db.restoreCatalogRoutes(root)
	}
	var rows catalogRows
	var live, committed [catalogRelationCount]*storageShard
	var fingerprints, committedFP [catalogRelationCount][32]byte
	for i := range catalogRelations {
		relation := catalogRelationID(i)
		if root.Version < 6 && relation >= catalogChecks {
			// This relation does not exist in the accepted predecessor root.
			// Its constructor-private RAM rows are not a committed file owner.
			live[i] = newCatalogShard(db, relation, nil)
			fingerprints[i] = catalogFingerprint(relation, nil)
			continue
		}
		id, err := uuid.Parse(root.Shards[catalogRelations[i].name])
		if err != nil {
			return nil, fmt.Errorf("catalog relation %s: %v", catalogRelations[i].name, err)
		}
		home := db
		if root.Version >= 2 {
			home = catalogBackendDatabase()
		}
		committed[i] = db.catalog.live[i]
		if snapshot || committed[i] == nil || committed[i].uuid != id || committed[i].home() != home {
			committed[i] = loadDiskShard(db, home, relation, id, root.Version, snapshot)
		}
		_, rows[i] = catalogShardRecords(nil, committed[i], catalogRelationColumns(relation), nil)
		if cell := committed[i].coherence.Load(); cell != nil {
			committed[i] = cell.resolved().publishedShard()
		}
		for _, row := range rows[i] {
			if scm.String(row[0]) != db.Name {
				return nil, fmt.Errorf("catalog relation %s holds rows of database %s", catalogRelations[i].name, scm.String(row[0]))
			}
		}
		live[i] = committed[i]
		fingerprints[i] = catalogFingerprint(relation, rows[i])
		committedFP[i] = fingerprints[i]
	}
	if len(rows[catalogDatabases]) != 1 {
		return nil, fmt.Errorf("catalog of %s lacks its database declaration", db.Name)
	}
	for _, row := range rows[catalogChecks] {
		for i, field := range catalogRelations[catalogChecks].columns() {
			if (field.column == "disabled" || field.column == "not_trusted") && (!row[i].IsBool() || row[i].Bool()) {
				return nil, fmt.Errorf("accepted catalog CHECK requires enabled trusted state")
			}
		}
	}
	acceptedRevision := catalogDefinitionRevision(&rows)
	db.catalog.revision.Store(&acceptedRevision)
	document = catalogDocumentFromRows(db.Name, &rows)
	if snapshot {
		for _, shard := range committed {
			if shard != nil {
				shard.catalogPrivate.Store(false) // persisted reads still require native MOSI rights
			}
		}
	}
	db.catalogMu.Lock()
	db.catalog.committed = committed
	db.catalog.committedFP = committedFP
	db.catalog.live = live
	db.catalog.liveFP = fingerprints
	db.catalog.forwards = root.Forwards
	db.catalog.rootReady.Store(true)
	db.catalogMu.Unlock()
	return document, nil
}

// commitCatalog writes every relation whose rows differ from the committed
// generation and returns the root naming the new generation. The caller holds
// db.catalogMu and keeps it until the root has its place in the commit queue,
// so roots reach disk in generation order.
func (db *database) commitCatalog(rows *catalogRows, live [catalogRelationCount]*storageShard, durable, journaled bool) (*catalogRoot, uint64) {
	state := &db.catalog
	state.generation++
	root := &catalogRoot{LookupRepairs: state.lookupSnapshot(), Version: catalogFormatVersion, Shards: make(map[string]string, catalogRelationCount), Forwards: make(map[string]string)}
	if revision := db.catalog.revision.Load(); revision != nil {
		root.Revision = *revision
	}
	for from, to := range state.forwards {
		root.Forwards[from] = to
	}
	createdFiles := false
	for i := range catalogRelations {
		relation := catalogRelationID(i)
		var manager *replicationManager
		if live[i] != nil {
			manager = live[i].replicationManager()
		}
		distributed := manager != nil
		fingerprint := catalogFingerprint(relation, rows[i])
		// Equal rows can still belong to a newer native generation, for example
		// after a remote handover. A retained checkpoint's UUID is immutable
		// history, not an available successor identity. Reusing it for active
		// publication would disagree with its already-forwarded MOSI resource.
		historical := distributed && state.committed[i] != nil && manager.canonicalResource(state.committed[i].replicationResource()) != state.committed[i].replicationResource()
		upgrade := state.committed[i] != nil && state.committed[i].catalogVersion < catalogFormatVersion
		// An accepted native transaction already made its catalog WAL durable.
		// Keep that ordinary base+WAL generation instead of recompressing every
		// column after one metadata cell changes. Amortize compaction over a
		// quarter of the base, with a small-table floor to avoid UUID churn.
		keepJournal := false
		dirtyBase := len(live[i].deltaRows()) != 0 || int(live[i].main_count) != len(rows[i])
		if journaled && live[i] == state.committed[i] && !historical && !upgrade && live[i].home() == catalogBackendDatabase() {
			shard := live[i]
			delta := len(shard.deltaRows())
			dead := int(shard.main_count) + delta - len(rows[i])
			keepJournal = delta+dead < max(64, int(shard.main_count)/4)
		}
		// A standalone physical checkpoint also seals outstanding WAL content
		// before its caller may compact the tenant's transaction decision log.
		if state.committed[i] == nil || state.committed[i].home() != catalogBackendDatabase() || !keepJournal && fingerprint != state.committedFP[i] || !journaled && dirtyBase || historical || upgrade {
			shard := buildDiskShard(db, relation, rows[i], durable)
			createdFiles = true
			if previous := state.committed[i]; previous != nil {
				if distributed {
					root.Forwards[previous.uuid.String()] = shard.uuid.String()
				}
				for from, to := range root.Forwards {
					if to == previous.uuid.String() {
						root.Forwards[from] = shard.uuid.String()
					}
				}
				drained := closedCatalogGeneration
				var dependencies []<-chan struct{}
				if topology := previous.generation.Load(); topology != nil {
					drained = topology.drained
					dependencies = append([]<-chan struct{}(nil), topology.retirementDependencies...)
				}
				state.retired = append(state.retired, retiredCatalogShard{shard: previous, generation: state.generation, drained: drained, dependencies: dependencies})
			}
			state.committed[i] = shard
			state.committedFP[i] = fingerprint
		}
		if keepJournal {
			state.committedFP[i] = fingerprint
		}
		root.Shards[catalogRelations[i].name] = state.committed[i].uuid.String()
		if previous := live[i]; distributed && previous.uuid != state.committed[i].uuid {
			root.Forwards[previous.uuid.String()] = state.committed[i].uuid.String()
		}
	}
	state.forwards = root.Forwards
	if durable && createdFiles {
		// These files belong to the system backend; syncing the tenant's
		// schema.json directory cannot make their new entries durable.
		catalogBackendDatabase().persistence.SyncNamespace()
	}
	return root, state.generation
}

// catalogCommitted removes the files of catalog generations that no root
// at or after generation names. Call after that root's commit.
func (db *database) catalogCommitted(generation uint64) {
	db.catalogMu.Lock()
	var removable []replacedShardGeneration
	kept := db.catalog.retired[:0]
	for _, retired := range db.catalog.retired {
		if retired.generation <= generation {
			retiringCatalogGenerations.Store(retired.shard.uuid.String(), retired.shard)
			removable = append(removable, replacedShardGeneration{shard: retired.shard, drained: retired.drained, dependencies: retired.dependencies})
		} else {
			kept = append(kept, retired)
		}
	}
	db.catalog.retired = kept
	db.catalogMu.Unlock()
	retireCatalogGenerations(removable)
}

// catalogRowsLocked reads the authoritative catalog partition. The schema owner
// serializes definition edits; ordinary scans keep their immutable shard generation.
func (db *database) catalogRowsLocked(tx *TxContext) (rows catalogRows) {
	for i, shard := range db.catalog.live {
		if shard != nil {
			_, rows[i] = catalogShardRecords(tx, shard, catalogRelationColumns(catalogRelationID(i)), nil)
		}
	}
	return
}

// Materialize a newly received declaration on demand. Native partitions can
// introduce tables without transferring the enclosing database namespace.
// Read/compile the private descriptor before entering the publication lock.
func (db *database) loadCatalogTable(name string) *table {
	if t := db.tables.Get(name); t != nil {
		return t
	}
	var rows catalogRows
	for _, i := range catalogTableRelations {
		topology := systemSchemaTables[i].activeTopology()
		position := catalogPartitionIndex(topology.dimensions[0], scm.NewString(db.Name))
		_, rows[i] = catalogShardRecords(nil, topology.shards[position], catalogRelationColumns(i), []string{name})
		if i == catalogTables && len(rows[i]) == 0 {
			return nil
		}
	}
	private := newDatabase()
	if err := json.Unmarshal(catalogDocumentFromRows(db.Name, &rows), private); err != nil {
		panic(err)
	}
	t := private.tables.Get(name)
	db.initializeTableAfterLoad(t)
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	if existing := db.tables.Get(name); existing != nil {
		return existing
	}
	db.tables.Set(name, t)
	if name == ".blobs" {
		db.blobRefState().table.Store(t)
	}
	db.publishTableNamesLocked()
	return t
}

// newCatalogShard constructs an unpublished generation without executing user
// DML, WAL or cache callbacks. Only the catalog editor can call this constructor.
func newCatalogShard(db *database, relation catalogRelationID, rows [][]scm.Scmer) *storageShard {
	shard := NewShard(systemSchemaTables[relation])
	shard.catalogHome = catalogBackendDatabase()
	shard.catalogOwner = db.Name
	shard.catalogVersion = catalogFormatVersion
	shard.catalogPrivate.Store(true)
	for i, name := range catalogRelationColumns(relation) {
		values := make([]scm.Scmer, len(rows))
		for j, row := range rows {
			values[j] = row[i]
		}
		shard.columns[name] = &StorageSCMER{values: values}
	}
	shard.main_count = uint32(len(rows))
	shard.plannerMainRows.Store(shard.main_count)
	return shard
}

// catalogNamespacePublication describes only publication of a loaded namespace.
// It never selects persisted-row read authority (catalogSnapshot owns that).
type catalogNamespacePublication uint8

const (
	catalogNamespacePrivate catalogNamespacePublication = iota
	catalogNamespaceCurrent
)

// composeLegacyCatalogSnapshot is used only after the exclusive loader has
// decoded and recovered a rootless accepted document. It owns no published
// generation and does not turn the new RAM rows into a durable checkpoint.
func (db *database) composeLegacyCatalogSnapshot(rows *catalogRows) {
	if db.catalog.rootReady.Load() {
		panic("legacy catalog composition already has an admitted root")
	}
	var live [catalogRelationCount]*storageShard
	var fingerprints [catalogRelationCount][32]byte
	for i := range catalogRelations {
		if db.catalog.live[i] != nil || db.catalog.committed[i] != nil {
			panic("legacy catalog composition already has a native generation")
		}
		for _, row := range rows[i] {
			if len(row) != len(catalogRelations[i].columns()) || !row[0].IsString() || row[0].String() != db.Name {
				panic("legacy catalog composition lost its admitted tenant rows")
			}
		}
		live[i] = newCatalogShard(db, catalogRelationID(i), rows[i])
		fingerprints[i] = catalogFingerprint(catalogRelationID(i), rows[i])
	}
	if len(rows[catalogDatabases]) != 1 {
		panic("legacy catalog composition lacks its database declaration")
	}
	db.catalog.live, db.catalog.liveFP = live, fingerprints
	revision := catalogDefinitionRevision(rows)
	db.catalog.revision.Store(&revision)
	db.catalog.liveVersion.Add(1)
}

// Only the actual accepted namespace owner may expose a completed load.
// Persisted native descriptors keep their existing MOSI/read authority; only
// new constructor-private RAM generations require their first declaration.
func (db *database) publishInitializedCatalog(root *catalogRoot, adopted []*table) func() {
	if GetDatabase(db.Name) != db {
		panic("catalog publication lost its actual tenant namespace")
	}
	for i, shard := range db.catalog.live {
		if shard == nil || shard.catalogOwner != db.Name || shard.t != systemSchemaTables[i] || shard.catalogHome == nil {
			panic("catalog publication lost its initialized native generation")
		}
	}
	if root != nil {
		db.restoreCatalogRoutes(root)
	}
	for i, shard := range db.catalog.live {
		if db.catalog.committed[i] == nil {
			// Absence in the accepted checkpoint identifies RAM constructor
			// state, not a durable UUID inferred from flags or forwarding.
			if shard.catalogPrivate.Load() {
				if shard.coherence.Load() != nil {
					panic("catalog publication lost its uncommitted constructor")
				}
				declareCatalogShard(shard)
			} else {
				// Re-publication may retain the same already admitted RAM cut.
				// Attest its actual published pointer instead of minting rights.
				topology := systemSchemaTables[i].activeTopology()
				position := catalogPartitionIndex(topology.dimensions[0], scm.NewString(db.Name))
				if topology.shards[position] != shard {
					panic("catalog publication lost its admitted RAM generation")
				}
			}
		}
	}
	publishCatalogShards(db.Name, &db.catalog.live)
	return db.adoptedCacheRegistration(adopted)
}

func (db *database) adoptedCacheRegistration(adopted []*table) func() {
	// Registration may run cache eviction. The accepted caller invokes this
	// completion only after releasing schema ownership, never for a private
	// replacement or for a retained table's discarded replacement clone.
	return func() {
		if GetDatabase(db.Name) != db {
			return
		}
		seen := make(map[*table]bool, len(adopted))
		for _, table := range adopted {
			if table == nil || seen[table] {
				continue
			}
			seen[table] = true
			if table.schema == db && db.tables.Get(table.Name) == table && table.isEphemeralQueryTable() {
				registerCreatedTable(table)
			}
		}
	}
}

// A checkpoint only refreshes physical fields of existing declarations.
// DELETE followed by INSERT would transiently remove an unchanged group
// key and run nested cache DML under a rebuilding shard's lock or after
// commit preparation has closed producer admission. Emit one native UPDATE
// per changed row, preserving actual OLD and NEW for every dependency.
func refreshCatalogTables(tx *TxContext, shard *storageShard, columns []string, recids []uint32, existing, proposed [][]scm.Scmer) bool {
	if len(existing) != len(proposed) {
		panic("catalog checkpoint lost its table declarations")
	}
	byName := make(map[string][]scm.Scmer, len(proposed))
	for _, row := range proposed {
		byName[catalogTableName(row)] = row
	}
	changed := false
	for j, row := range existing {
		name := catalogTableName(row)
		next := byName[name]
		if next == nil {
			panic("catalog checkpoint changed table identity")
		}
		delete(byName, name)
		var changes []scm.Scmer
		for k, column := range columns {
			if !sameUpdateValue(row[k], next[k]) {
				changes = append(changes, scm.NewString(column), next[k])
			}
		}
		if len(changes) == 0 {
			continue
		}
		update := shard.updateFunctionBatch(recids[j], true, false, nil, nil, tx, nil, nil, shard.t.columnDeclarations(), nil, nil, false, nil, false, 0, true, scm.NewNil())
		if !update(scm.NewSlice(changes)).Bool() {
			panic("catalog checkpoint failed to update its table declaration")
		}
		changed = true
	}
	return changed
}

type catalogEditMode uint8

const (
	catalogReplace catalogEditMode = iota
	catalogRefresh
)

// editCatalogLocked atomically applies definition edits through the native
// transaction owner. It never rebuilds definitions from the runtime directory.
// The caller owns schemalock.
func (db *database) editCatalogLocked(tx *TxContext, rows *catalogRows, relations uint16, tableOwners []string, mode catalogEditMode) bool {
	if mode == catalogRefresh && relations != 1<<catalogTables {
		panic("catalog refresh requires the table relation")
	}
	// A stale/private descriptor must not create or publish tenant partitions.
	if GetDatabase(db.Name) != db {
		panic("catalog edit lost its actual tenant relation generation")
	}
	owned := tx == nil
	if owned {
		tx = NewTxContext(TxACID)
	} else if tx.State != TxActive || tx.decisionStarted {
		panic("catalog edits require an active original transaction")
	} else if !db.catalog.rootReady.Load() {
		panic("transactional catalog edits require an admitted base root")
	}
	var writes []WriteAccess
	defer func() {
		defer func() {
			for i := len(writes) - 1; i >= 0; i-- {
				writes[i].Release()
			}
		}()
		if owned && tx.State == TxActive {
			tx.Rollback()
		}
	}()
	fingerprints := db.catalog.liveFP
	changed := false
	var created [catalogRelationCount]*storageShard
	for i := range catalogRelations {
		if db.catalog.live[i] == nil {
			created[i] = newCatalogShard(db, catalogRelationID(i), nil)
			declareCatalogShard(created[i])
			db.catalog.live[i] = created[i]
		}
	}
	publishCatalogShards(db.Name, &created)
	for i := range catalogRelations {
		if relations&(1<<i) == 0 {
			continue
		}
		relation := catalogRelationID(i)
		var fp [32]byte
		if tableOwners == nil {
			fp = catalogFingerprint(relation, rows[i])
			current := db.catalog.live[i]
			unchangedGeneration := true
			if cell := current.coherence.Load(); cell != nil {
				unchangedGeneration = cell.resolved().publishedShard() == current
			}
			if owned && unchangedGeneration && fp == db.catalog.liveFP[i] {
				continue
			}
		}
		relationChanged := false
		source := db.catalog.live[i]
		access := source.GetWrite(tx)
		writes = append(writes, access)
		shard := access.shard
		if shard == nil || shard.catalogOwner != db.Name || shard.t != systemSchemaTables[i] ||
			shard.catalogHome == nil || GetDatabase(db.Name) != db {
			panic("catalog edit lost its actual tenant relation generation")
		}
		if shard != source {
			cell := source.coherence.Load()
			if cell == nil || cell.resolved().publishedShard() != shard {
				panic("catalog edit lost its admitted native generation")
			}
		}
		if !owned && tx.readySchemaLease(db) == nil {
			panic("catalog edit requires its original tenant schema writer")
		}
		db.catalog.live[i] = shard
		fields := catalogRelations[i].columns()
		columns := catalogRelationColumns(relation)
		recids, existing := catalogShardRecords(tx, shard, columns, tableOwners)
		if mode == catalogRefresh {
			relationChanged = refreshCatalogTables(tx, shard, columns, recids, existing, rows[i])
		} else {
			wanted := make(map[string]int, len(rows[i]))
			for _, row := range rows[i] {
				wanted[catalogRowKey(fields, row)]++
			}
			for j, row := range existing {
				key := catalogRowKey(fields, row)
				if wanted[key] > 0 {
					wanted[key]--
					continue
				}
				shard.updateFunctionBatch(recids[j], true, false, nil, nil, tx, nil, nil, shard.t.columnDeclarations(), nil, nil, false, nil, false, 0, true, scm.NewNil())()
				relationChanged = true
			}
			var inserts [][]scm.Scmer
			for _, row := range rows[i] {
				key := catalogRowKey(fields, row)
				if wanted[key] == 0 {
					continue
				}
				wanted[key]--
				inserts = append(inserts, row)
			}
			if len(inserts) > 0 {
				shard.insertValues(columns, inserts, false, nil, nil, false, tx, nil, true)
				relationChanged = true
			}
		}
		// This batch invokes native update functions directly, without a scan
		// reducer's Close. Deletion-only edits must join the same WAL barrier
		// as inserts before the original transaction can accept its decision.
		if relationChanged {
			tx.RegisterTouchedShard(shard)
		}
		if !owned {
			// A staged edit cannot publish a committed-definition fingerprint.
			// The next checkpoint/edit must compare its accepted row view.
			fingerprints[i] = [32]byte{}
		} else if relationChanged || tableOwners == nil {
			fingerprints[i] = fp
		}
		changed = changed || relationChanged
	}
	if !changed {
		db.catalog.liveFP = fingerprints
		return false
	}
	if owned {
		if err := tx.Commit(); err != nil {
			panic(err)
		}
	}
	db.catalog.liveFP = fingerprints
	db.catalog.liveVersion.Add(1)
	return true
}

// proposeCatalogTablesLocked admits explicit DDL proposals for named tables.
// Runtime objects are builders here, never an input to a save or catalog read.
// Only the named declarations are replaced; unrelated catalog rows are retained.
func (db *database) proposeCatalogTablesLocked(tx *TxContext, tables ...*table) {
	if db == systemSchemaDB {
		return
	}
	var rows catalogRows
	var owners []string
	seen := make(map[string]bool)
	for _, t := range tables {
		if t == nil || t.schema != db || t.RuntimeOnly || seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		owners = append(owners, t.Name)
		proposal := catalogRowsFromTable(t, tx)
		proposal = db.catalogDefinitionProposal(&proposal)
		for _, i := range catalogTableRelations {
			rows[i] = append(rows[i], proposal[i]...)
		}
	}
	if len(owners) == 0 {
		return
	}
	// A new compiled callback can share an unchanged persisted declaration.
	// Keep that runtime state without decoding the same canonical rows again.
	if !db.editCatalogLocked(tx, &rows, catalogAllRelations&^(1<<catalogDatabases|1<<catalogProcedures), owners, catalogReplace) {
		return
	}
	for _, t := range tables {
		if t != nil && t.schema == db {
			for _, row := range rows[catalogTables] {
				if catalogTableName(row) == t.Name {
					db.materializeCatalogTableLocked(t, &rows, scm.NewNil())
					break
				}
			}
		}
	}
}

// Planner workspaces are physical runtime objects, not logical declarations.
// Keep them local in standalone execution too: a cold query must not durably
// rewrite schema partitions to install its reconstructible cache program.
func (db *database) catalogDefinitionProposal(rows *catalogRows) catalogRows {
	r := replication.Load()
	if r == nil || sharedClusterDatabase(db.Name) || !validReplicaDatabase(db.Name) {
		return *rows
	}
	restricted := !r.master
	declarations, err := replicaSchemaDeclarations(catalogDocumentFromRows(db.Name, rows), restricted)
	if err != nil {
		panic(err)
	}
	return catalogRowsFromDocument(declarations)
}

func (db *database) prepareReplicaCatalog() {
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	rows := db.catalogRowsLocked(nil)
	rows = db.catalogDefinitionProposal(&rows)
	if !db.editCatalogLocked(nil, &rows, catalogAllRelations, nil, catalogReplace) {
		return
	}
	for _, t := range db.tables.GetAll() {
		if !t.isEphemeralQueryTable() {
			db.materializeCatalogTableLocked(t, &rows, scm.NewNil())
		}
	}
	document := catalogRecordsFromRows(db.Name, &rows)
	for _, raw := range document.Procedures {
		var definition ProcedureDescription
		if err := json.Unmarshal(raw, &definition); err != nil {
			panic(err)
		}
		db.procedures.Set(definition.Name, &definition)
	}
}

func catalogTableName(row []scm.Scmer) string {
	var encoded scm.Scmer
	for i, field := range catalogRelations[catalogTables].columns() {
		if field.key == "storage_name" && !row[i].IsNil() {
			return row[i].String()
		}
		if field.key == "Name" {
			encoded = row[i]
		}
	}
	if !encoded.IsNil() {
		storage, _ := catalogNativeNameParts(json.RawMessage(encoded.String()))
		return storage
	}
	panic("catalog tables lacks its physical name")
}

func (db *database) dropCatalogTableLocked(tx *TxContext, name string) {
	rows := db.catalogRowsLocked(tx)
	for _, i := range catalogTableRelations {
		kept := make([][]scm.Scmer, 0, len(rows[i]))
		for _, row := range rows[i] {
			owner := row[1].String()
			if i == catalogTables {
				owner = catalogTableName(row)
			}
			if owner != name {
				kept = append(kept, row)
			}
		}
		rows[i] = kept
	}
	db.editCatalogLocked(tx, &rows, catalogAllRelations, nil, catalogReplace)
}

// Rename all owned definitions in one native decision. A reader's snapshot
// sees either complete name, including its columns, keys and triggers.
func (db *database) renameCatalogTableLocked(tx *TxContext, oldname, newname string) {
	rows := db.catalogRowsLocked(tx)
	for _, i := range catalogTableRelations {
		owner := 1
		if i == catalogTables {
			for j, field := range catalogRelations[i].columns() {
				if field.key == "Name" {
					owner = j
					break
				}
			}
		}
		for _, row := range rows[i] {
			if row[owner].String() == oldname {
				row[owner] = scm.NewString(newname)
			}
			if i == catalogForeignKeys {
				for index, field := range catalogRelations[i].columns() {
					if (field.key == "Tbl1" || field.key == "Tbl2") && row[index].String() == oldname {
						row[index] = scm.NewString(newname)
					}
				}
			}
		}
	}
	db.editCatalogLocked(tx, &rows, catalogAllRelations, nil, catalogReplace)
}

func (db *database) editCatalogProcedureLocked(tx *TxContext, name string, proposal *ProcedureDescription) *ProcedureDescription {
	rows := db.catalogRowsLocked(tx)
	definitions := make([]map[string]json.RawMessage, 0, len(rows[catalogProcedures])+1)
	for _, row := range rows[catalogProcedures] {
		encoder := catalogJSONEncoder{strings: make(map[string]json.RawMessage)}
		record := encoder.record(catalogProcedures, row)
		var existing string
		if err := json.Unmarshal(record["name"], &existing); err != nil {
			panic(err)
		}
		if existing != name {
			definitions = append(definitions, record)
		}
	}
	if proposal != nil {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(marshalCatalogValue(proposal), &record); err != nil {
			panic(err)
		}
		definitions = append(definitions, record)
	}
	sort.Slice(definitions, func(i, j int) bool { return string(definitions[i]["name"]) < string(definitions[j]["name"]) })
	rows[catalogProcedures] = nil
	for i, definition := range definitions {
		rows.add(catalogProcedures, db.Name, []scm.Scmer{scm.NewInt(int64(i))}, definition)
	}
	rows = db.catalogDefinitionProposal(&rows)
	db.editCatalogLocked(tx, &rows, catalogAllRelations, nil, catalogReplace)
	if proposal == nil {
		return nil
	}
	// Materialize the definition from the admitted row, retaining validated
	// process-local compiled code on this equivalent immutable declaration.
	for _, row := range rows[catalogProcedures] {
		var definition ProcedureDescription
		encoder := catalogJSONEncoder{strings: make(map[string]json.RawMessage)}
		if err := json.Unmarshal(encoder.appendRow(catalogProcedures, row), &definition); err != nil {
			panic(err)
		}
		if definition.Name == name {
			if !bytes.Equal(marshalCatalogValue(&definition), marshalCatalogValue(proposal)) {
				panic("admitted source declaration changed during native projection")
			}
			return proposal
		}
	}
	panic("admitted procedure is missing")
}

// checkpointCatalogLocked updates only physical generations, advisory statistics
// and the ID allocator. User declarations always come from the catalog tables.
func (db *database) checkpointCatalogLocked(tx *TxContext, tables ...*table) {
	var owners []string
	if len(tables) != 0 {
		for _, t := range tables {
			if t != nil && t.schema == db && !t.RuntimeOnly {
				owners = append(owners, t.Name)
			}
		}
		if len(owners) == 0 {
			return
		}
	}
	var rows catalogRows
	if shard := db.catalog.live[catalogTables]; shard != nil {
		_, rows[catalogTables] = catalogShardRecords(tx, shard, catalogRelationColumns(catalogTables), owners)
	}
	for _, row := range rows[catalogTables] {
		t := db.tables.Get(catalogTableName(row))
		if t == nil {
			continue
		}
		if len(tables) != 0 && !slices.Contains(tables, t) {
			continue
		}
		topology := t.schemaTopology.Load()
		if topology == nil {
			continue
		}
		for i, field := range catalogRelations[catalogTables].columns() {
			var value any
			switch field.key {
			case "Shards":
				if topology.mode == ShardModeFree {
					value = topology.shards
				}
			case "PShards":
				if topology.mode == ShardModePartition {
					value = topology.shards
				}
			case "PDimensions":
				value = topology.dimensions
			case "ShardMode":
				mode := topology.mode
				value = &mode
			case "shard_forwards":
				value = topology.forwards
			case "Auto_increment":
				value = atomic.LoadUint64(&t.Auto_increment)
				if branch := t.transactionAllocator(tx); branch != nil {
					value = branch.state.Load().High
				} else if state := t.allocatorSnapshot(); state != nil {
					value = state.High
				}
			case "allocator":
				if branch := t.transactionAllocator(tx); branch != nil {
					value = branch.state.Load()
				} else {
					value = t.allocatorSnapshot()
				}
			case "planner_row_estimate":
				value = t.PlannerRowEstimate.value.Load()
			case "key_frequencies":
				value = t.persistKeyFrequencies()
			case "filter_feedback":
				value = t.persistFilterFeedback()
			default:
				continue
			}
			row[i] = catalogCell(field.kind, marshalCatalogValue(value))
		}
	}
	db.editCatalogLocked(tx, &rows, 1<<catalogTables, owners, catalogRefresh)
}

// materializeCatalogTableLocked publishes a local runtime projection of the
// admitted rows. Matching column and trigger objects retain their compiled code
// and cache lifetimes. Definition values themselves are decoded from the catalog.
// declarations is nil for every ordinary proposal/recovery materialization.
// Only the import owner may supply the DATA token of its reattested same cut.
func (db *database) materializeCatalogTableLocked(t *table, rows *catalogRows, declarations scm.Scmer) {
	var selected catalogRows
	initializer := t.OnInit.Load()
	retainInitializer := false
	for _, i := range catalogTableRelations {
		for _, row := range rows[i] {
			owner := row[1].String()
			if i == catalogTables {
				owner = catalogTableName(row)
			}
			if owner == t.Name {
				if i == catalogTables && initializer != nil {
					for index, field := range catalogRelations[catalogTables].columns() {
						if field.key == "oninit" && row[index].IsString() && row[index].String() == string(marshalCatalogValue(initializer)) {
							// The compiled initializer already represents this admitted
							// cell exactly. Retain its runtime bindings without decoding
							// the same Scheme tree only to discard it afterwards.
							retainInitializer = true
							row = append([]scm.Scmer(nil), row...)
							row[index] = scm.NewNil()
							break
						}
					}
				}
				selected[i] = append(selected[i], row)
			}
		}
	}
	document := catalogRecordsFromRows(db.Name, &selected)
	var definition table
	if err := json.Unmarshal(document.Tables[t.Name], &definition); err != nil {
		panic(err)
	}
	t.projectCatalogCheckHeaders(&definition, &selected)
	for i, c := range definition.Columns {
		reused := false
		for _, candidate := range t.Columns {
			if candidate.Name != c.Name {
				continue
			}
			// Encoding compares declaration data only, never atomics, pointers,
			// runtime computors or compiled code ownership.
			if catalogColumnDefinitionEqual(candidate, c) {
				definition.Columns[i] = candidate
				reused = true
			}
			break
		}
		if !reused {
			definition.Columns[i].UpdateSanitizer()
		}
	}
	for _, candidate := range t.Columns {
		if !candidate.IsTemp {
			continue
		}
		found := false
		for _, declared := range definition.Columns {
			found = found || declared.Name == candidate.Name
		}
		if !found {
			// These are retained physical compute objects of this node, not
			// declarations supplied by the replicated catalog generation.
			definition.Columns = append(definition.Columns, candidate)
		}
	}
	t.Columns = definition.Columns
	t.RuntimeIdentity = definition.RuntimeIdentity
	// A constraint-only publication decodes every key even when its
	// declaration is unchanged. Keep those immutable headers shared with
	// the original transaction's undo and SHOW data.
	if (t.Unique == nil) != (definition.Unique == nil) || !sameUniqueKeys(t.Unique, definition.Unique) {
		t.Unique = definition.Unique
	}
	t.Foreign = restoreScopedForeignDeclarations(definition.Foreign, t.Foreign)
	t.LogicalIndexes, t.Checks = definition.LogicalIndexes, definition.Checks
	// Decoding reconstructs the name even for a constraint-only edit.
	// Keep the immutable string shared with the namespace when its exact
	// spelling is unchanged. Case-only renames must still publish.
	if t.rawVisibleName() != definition.rawVisibleName() {
		t.publishedName.Store(definition.publishedName.Load())
	}
	t.Allocator = definition.Allocator
	// Ordinary declaration projection never rewinds a nontransactional
	// reservation cursor. Explicit epoch selection owns that atomic state.
	t.DroppedColumns = definition.DroppedColumns
	if t.PersistencyMode != definition.PersistencyMode {
		t.PersistencyMode = definition.PersistencyMode
	}
	t.Collation, t.Charset, t.Comment = definition.Collation, definition.Charset, definition.Comment
	if !retainInitializer {
		t.OnInit.Store(definition.OnInit.Load())
	}
	t.mu.Lock()
	for i, declaration := range definition.Triggers {
		if declaration.checkDefinition != nil {
			// CHECK semantics depend on current dependency declarations. Builders
			// may already have changed them before projection, so current column
			// equality cannot attest an old compiled predicate's input context.
			// Keep canonical lazy headers; GetTriggers recompiles outside locks.
			continue
		}
		for _, candidate := range t.Triggers {
			if candidate.Name == declaration.Name && catalogTriggerDefinitionEqual(candidate, declaration) {
				definition.Triggers[i] = candidate
				break
			}
		}
	}
	for _, candidate := range t.Triggers {
		if candidate.scopedForeignLifetime == nil && candidate.cacheTarget == nil && candidate.Acquire == nil && !restoredTriggerRequiresRuntimeTarget(candidate.Name) {
			continue
		}
		found := false
		for _, declared := range definition.Triggers {
			if declared.Name == candidate.Name {
				found = true
				break
			}
		}
		if !found {
			definition.Triggers = append(definition.Triggers, candidate)
		}
	}
	t.replaceSchemaTriggersLocked(definition.Triggers)
	t.mu.Unlock()
	t.refreshForeignMemoryLocked()
	t.refreshCheckMemoryLocked()
	t.publishShowColumnsSnapshotData(true, declarations)
}

// commitSchemaLocked exports the legacy document FROM the catalog tables and
// persists the same definitions in shard form. It never snapshots Go definitions.
// Scoped physical saves retain the already durable native catalog WAL. A full
// checkpoint seals it before database-wide decision-log compaction can retire
// the commit authority required to replay those rows.
func (db *database) commitSchemaLocked(tx *TxContext, durable, sealCatalog bool, release func()) {
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	if db.schemaRecoveryRequired.Load() {
		panic(fmt.Errorf("schema checkpoint requires recovery of the uncertain original transaction"))
	}
	// A checkpoint can compact a generation received since the last local
	// save. Claim its native authority before publishing successor UUIDs;
	// namespace ownership alone never grants rights on these partitions.
	for i, shard := range db.catalog.live {
		if r := shard.replicationManager(); r != nil {
			cell := r.obtain(shard.replicationResource(), mosi.M, "", tx)
			if current := cell.publishedShard(); current != nil && current != shard {
				db.catalog.live[i] = current
				db.catalog.liveFP[i] = [32]byte{}
			}
		}
	}
	readTx := tx
	if tx != nil && tx.State == TxCommitted {
		readTx = nil // export accepted rows; the original decision is complete
	}
	rows := db.catalogRowsLocked(readTx)
	if tx == nil || tx.State == TxCommitted {
		revision := catalogDefinitionRevision(&rows)
		db.catalog.revision.Store(&revision)
	}
	version := db.catalog.liveVersion.Load()
	live := db.catalog.live
	jsonbytes := catalogDocumentFromRows(db.Name, &rows)
	catalogPublications.Add(1)
	catalogPublicationEpoch.Add(1)
	defer func() {
		catalogPublicationEpoch.Add(1)
		catalogPublications.Add(-1)
	}()
	db.catalogMu.Lock()
	released = true
	release()
	var root *catalogRoot
	var generation uint64
	var committed [catalogRelationCount]*storageShard
	func() {
		defer func() {
			if r := recover(); r != nil {
				db.catalogMu.Unlock()
				panic(r)
			}
		}()
		// Materializing accepted catalog rows must not overtake an earlier
		// uncertain tenant decision barrier. Its data and catalog WALs already
		// share this authority; make that authority durable before replacing
		// their replayable catalog generation with an unconditional snapshot.
		if tx == nil || tx.State != TxCommitted {
			func() {
				db.transactionMu.RLock()
				defer db.transactionMu.RUnlock()
				if db.transactionLog != nil {
					db.transactionLog.Flush(durable)
				}
			}()
		}
		root, generation = db.commitCatalog(&rows, live, durable, !sealCatalog && (tx == nil || tx.State == TxCommitted))
		committed = db.catalog.committed
		jsonbytes = attachCatalogRoot(jsonbytes, root)
	}()
	db.commitSchemaSnapshot(jsonbytes, durable, db.catalogMu.Unlock)
	db.catalog.rootReady.Store(true)
	db.schemaExportPending.Store(false)
	db.schemalock.Lock()
	func() {
		defer db.schemalock.Unlock()
		// Use native writer admission for this short publication, so every
		// handover adapter drains it before binding payload and UUID routes.
		// Compression and I/O never retain these writer capabilities.
		var publications []*mosi.Writer
		defer func() {
			for _, writer := range publications {
				writer.Release()
			}
		}()
		publish := db.catalog.liveVersion.Load() == version
		if publish {
			for _, shard := range db.catalog.live {
				if cell := shard.coherence.Load(); cell != nil {
					cell = cell.resolved()
					writer, _ := cell.ownstate.TryWrite(nil, false, nil)
					if writer == nil {
						publish = false
						break
					}
					publications = append(publications, writer)
				}
			}
		}
		publish = publish && db.catalog.liveVersion.Load() == version
		if publish {
			db.catalog.liveFP = db.catalog.committedFP
			for i, shard := range committed {
				if previous := db.catalog.live[i]; previous != shard {
					if r := previous.replicationManager(); r != nil {
						if err := r.replaceCatalogShard(previous.replicationResource(), previous, shard); err != nil {
							panic(err)
						}
						shard.coherence.Load().resolved().current.Store(shard)
					} else {
						declareCatalogShard(shard)
					}
				}
			}
			db.restoreCatalogRoutes(root)
			db.catalog.live = committed
			publishCatalogShards(db.Name, &committed)
			db.schemaDirty.Store(false)
		} else {
			// A later local edit is still the live authority. The durable snapshot
			// is a historical UUID, so route it to that live cell until the newer
			// checkpoint publishes its own successor. Do not mint another owner.
			for i, snapshot := range committed {
				if live := db.catalog.live[i]; live != snapshot {
					if r := live.replicationManager(); r != nil {
						r.forwardResource(snapshot.replicationResource(), r.canonicalResource(live.replicationResource()))
					}
				}
			}
		}
	}()
	db.catalogCommitted(generation)
}

// attachCatalogRoot appends the catalog root to a schema.json document.
func attachCatalogRoot(document []byte, root *catalogRoot) []byte {
	if root == nil {
		return document
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		panic(err)
	}
	trimmed := bytes.TrimRight(document, " \t\r\n")
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '}' {
		panic("schema document is not a JSON object")
	}
	body := bytes.TrimRight(trimmed[:len(trimmed)-1], " \t\r\n")
	result := make([]byte, 0, len(document)+len(encoded)+16)
	result = append(result, body...)
	if body[len(body)-1] != '{' {
		result = append(result, ',')
	}
	result = append(result, "\n  \"catalog\": "...)
	result = append(result, encoded...)
	return append(result, "\n}"...)
}

// detachCatalog removes db's live partition when the database is dropped.
// Its rows leave by DML first, so caches over system_schema observe them.
func (db *database) detachCatalog() {
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	var retired []replacedShardGeneration
	db.catalogMu.Lock()
	seen := make(map[*storageShard]bool)
	for _, shard := range db.catalog.committed {
		if shard == nil || seen[shard] {
			continue
		}
		seen[shard] = true
		drained := closedCatalogGeneration
		if topology := shard.generation.Load(); topology != nil {
			drained = topology.drained
		}
		retiringCatalogGenerations.Store(shard.uuid.String(), shard)
		var dependencies []<-chan struct{}
		if topology := shard.generation.Load(); topology != nil {
			dependencies = append([]<-chan struct{}(nil), topology.retirementDependencies...)
		}
		retired = append(retired, replacedShardGeneration{shard: shard, drained: drained, dependencies: dependencies})
	}
	db.catalogMu.Unlock()
	db.catalog.live = [catalogRelationCount]*storageShard{}
	publishCatalogShards(db.Name, nil)
	retireCatalogGenerations(retired)
}

// catalogShardIDs lists the catalog shard files GC must keep for db: the
// committed generation and every retired one whose removal is pending.
func (db *database) catalogShardIDs() []string {
	var ids []string
	// A peer can publish a received native partition before its schema root is
	// materialized locally. The native topology also owns those physical files.
	for _, relation := range systemSchemaTables {
		if relation != nil {
			for _, shard := range relation.activeTopology().shards {
				if shard != nil && shard.home() == db {
					ids = append(ids, shard.uuid.String())
				}
			}
		}
	}
	owners := []*database{db}
	if db.Name == "system" {
		owners = databases.GetAll()
	}
	for _, owner := range owners {
		// Durable anchors own their files independently of runtime loading.
		// A private snapshot can have completed catalogBootstrap before its
		// descriptors are published; an empty projection is no deletion proof.
		if owner.persistence != nil {
			if root := readCatalogRoot(owner.persistence.ReadSchema()); root != nil && (root.Version >= 2 && db.Name == "system" || root.Version == 1 && owner == db) {
				for _, id := range root.Shards {
					ids = append(ids, id)
				}
			}
		}
		owner.catalogMu.Lock()
		for _, shard := range owner.catalog.committed {
			if shard != nil && shard.home() == db {
				ids = append(ids, shard.uuid.String())
			}
		}
		for _, retired := range owner.catalog.retired {
			if retired.shard.home() == db {
				ids = append(ids, retired.shard.uuid.String())
			}
		}
		owner.catalogMu.Unlock()
	}
	retiringCatalogGenerations.Range(func(key, value any) bool {
		if value.(*storageShard).home() == db {
			ids = append(ids, key.(string))
		}
		return true
	})
	return ids
}

// initializeEmptyCatalog creates only this database's empty definitions. It is
// also used by CREATE DATABASE before any runtime table can exist.
func (db *database) initializeEmptyCatalog() {
	systemSchema()
	var rows catalogRows
	rows.add(catalogDatabases, db.Name, nil, map[string]json.RawMessage{"incarnation": marshalCatalogValue(db.incarnationID()), "catalog_version": marshalCatalogValue(db.catalogVersion)})
	db.editCatalogLocked(nil, &rows, catalogAllRelations, nil, catalogReplace)
}

func foreignCatalogTables(t *table) []*table {
	var result []*table
	for _, fk := range t.Foreign {
		if parent := t.schema.tables.Get(fk.Tbl2); parent != nil && parent != t {
			result = append(result, parent)
		}
	}
	return result
}

func requireCatalogDML(t *table) {
	if nativeCatalogRelation(t) {
		panic("schema catalog tables are read-only; use native DDL")
	}
}

// bootstrapCatalog attaches persisted shard stubs without loading runtime table
// definitions or user-data columns. A legacy document is imported once.
func (db *database) bootstrapCatalog(tx *TxContext, document []byte) *catalogRootRead {
	if read, ready := db.prepareRootedCatalogRead(tx, document); ready {
		transferred := false
		defer func() {
			if !transferred {
				read.Close()
			}
		}()
		// A finite refusal must never consume the general bootstrap Once.
		// The actual publication/catalog owners serialize attachment; an
		// eventual general callback keeps its existing already-attached guard.
		if read.install(true) {
			transferred = true
			return read
		}
		read.Close()
	}
	// Profile misses use the SAME actual general load/recovery owner. This is
	// outside Once: it may itself enter the private bootstrap while loading.
	// It remains the known general behavior, not an all-metadata-cold claim.
	db.bootstrapCatalogRuntime(document)
	return nil
}

func (db *database) bootstrapCatalogRuntime(document []byte) {
	if !db.schemaInitializing.Load() && db.srState == COLD {
		// Public metadata reads must join the original private load/recovery
		// owner before lazy bootstrap could import a stale legacy checkpoint.
		db.ensureLoaded()
		if db.catalog.live[0] != nil {
			return
		}
	}
	db.catalogBootstrap.Do(func() {
		if db.catalog.live[0] != nil {
			return
		}
		systemSchema()
		var data []byte
		if document != nil {
			data = document
		} else {
			data = db.persistence.ReadSchema()
		}
		if root := readCatalogRoot(data); root != nil {
			revision := root.Revision
			db.catalog.revision.Store(&revision)
			db.catalog.rootReady.Store(true)
			db.catalog.forwards = root.Forwards
			db.restoreCatalogRoutes(root)
			for i, relation := range catalogRelations {
				if root.Version < 6 && i >= int(catalogChecks) {
					shard := newCatalogShard(db, catalogRelationID(i), nil)
					db.catalog.live[i], db.catalog.committed[i] = shard, nil // no predecessor root/file owns this optional relation
					continue
				}
				id, err := uuid.Parse(root.Shards[relation.name])
				if err != nil {
					panic(err)
				}
				home := db
				if root.Version >= 2 {
					home = catalogBackendDatabase()
				}
				shard := loadDiskShard(db, home, catalogRelationID(i), id, root.Version, false)
				db.catalog.live[i], db.catalog.committed[i] = shard, shard
			}
			// Only root-backed stubs exist before the complete loader accepts
			// new optional RAM relations at its publication boundary.
			publishCatalogShards(db.Name, &db.catalog.committed)
			return
		}
		if len(data) == 0 {
			db.initializeEmptyCatalog()
			return
		}
		rows := catalogRowsFromDocument(data)
		db.editCatalogLocked(nil, &rows, catalogAllRelations, nil, catalogReplace)
	})
}

func nativeCatalogRelation(t *table) bool {
	if t.schema != systemSchemaDB {
		return false
	}
	for _, relation := range systemSchemaTables {
		if t == relation {
			return true
		}
	}
	return false
}

// Catalog generations live in the unchanged backend of the system database.
// A tenant's schema.json remains its anchor and contains both legacy definitions
// and its own catalog UUIDs. Version 1 roots keep their original tenant backend.
func catalogBackendDatabase() *database {
	if db := databases.Get("system"); db != nil {
		return db
	}
	CreateDatabase("system", true)
	return databases.Get("system")
}

var closedCatalogGeneration <-chan struct{} = func() <-chan struct{} {
	closed := make(chan struct{})
	close(closed)
	return closed
}()

func retireCatalogGenerations(generations []replacedShardGeneration) {
	for _, generation := range generations {
		retiringCatalogGenerations.Store(generation.shard.uuid.String(), generation.shard)
		cleanup := func() {
			if failure := cleanupReplacedShardGeneration(generation, "schema catalog"); failure == nil {
				retiringCatalogGenerations.Delete(generation.shard.uuid.String())
			} else {
				fmt.Println(failure)
			}
		}
		if generation.ready() {
			cleanup()
		} else {
			go cleanup()
		}
	}
}

// publishCatalogDatabaseName reserves a keyed routing slot without reading a
// tenant's schema.json. Nil slots are resolved at the native scan boundary.
func publishCatalogDatabaseName(name string) {
	systemSchema()
	for _, t := range systemSchemaTables {
		t.mu.Lock()
		dimension := t.PDimensions[0]
		position := sort.Search(len(dimension.Pivots), func(j int) bool { return !catalogPivotLess(scm.String(dimension.Pivots[j]), name) })
		if position == len(dimension.Pivots) || scm.String(dimension.Pivots[position]) != name {
			pivots := append([]scm.Scmer(nil), dimension.Pivots...)
			pivots = append(pivots, scm.NewNil())
			copy(pivots[position+1:], pivots[position:])
			pivots[position] = scm.NewString(name)
			shards := append([]*storageShard(nil), t.PShards...)
			shards = append(shards, nil)
			copy(shards[position+1:], shards[position:])
			shards[position] = nil
			dimension.Pivots, dimension.NumPartitions = pivots, len(pivots)
			t.PDimensions, t.PShards = []shardDimension{dimension}, shards
			// Unknown cold cardinality is an estimate, never proof of emptiness.
			t.PlannerRowEstimate.value.Store(max(t.PlannerRowEstimate.value.Load(), uint64(256*len(pivots))))
			t.publishTopologyLocked()
		}
		t.mu.Unlock()
	}
}

// A descriptive lease pins the selected local namespace. Transactional
// catalog rows additionally require versioned writes until the decision.
// Neither admission permits reading arbitrary live definition objects.
func (tx *TxContext) admitCatalogRows(db *database) {
	tx.admitSchemaDescription(db)
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	lease := tx.schemaLease(db)
	if lease == nil {
		panic("catalog input lost its native schema admission")
	}
	if !lease.write && !lease.readLocked.Load() && !lease.catalogRead {
		db.definitionMu.acquireCatalogRead(tx, db)
		lease.catalogRead = true
	}
	// A writer may have released its lease with an uncertain decision
	// since namespace admission. The transaction now owns cleanup.
	if db.schemaRecoveryRequired.Load() {
		panic("schema checkpoint requires recovery of the uncertain original transaction")
	}
}

// scanTopology resolves only the selected database keys before pinning native
// shard generations. All scan variants retain their existing access schema.
func (t *table) scanTopology(tx *TxContext, access scanAccess) *tableShardTopology {
	if !nativeCatalogRelation(t) {
		return t.activeTopology()
	}
	for {
		topology := t.activeTopology()
		dimension := topology.dimensions[0]
		minimum, maximum := 0, len(dimension.Pivots)-1
		for i := 0; i < access.len(); i++ {
			if access.boundaryColumn(i) != "schema_name" {
				continue
			}
			if lo, hi, usable := partitionAccessInterval(dimension, access, i); usable {
				minimum, maximum = lo, hi
				break
			}
		}
		for i := minimum; i <= maximum; i++ {
			// The operator reads transactional system_schema rows. Only the
			// installed tenant namespace is needed for an initialized local
			// partition. Original shard input and row visibility stay with
			// this scan. Definition consumers retain their own admission.
			db := databases.Get(dimension.Pivots[i].String())
			if topology.shards[i] != nil && tx != nil && tx.transactionState != nil && tx.State == TxActive && tx.canDescribeLocally(db) {
				tx.admitCatalogRows(db)
			} else {
				tx.readSchema(db, schemaReadDefinitions, nil, nil)
			}
			if topology.shards[i] == nil && db != nil {
				// A cold legacy import can need its own identity-maintenance
				// admission. Finish that private load before taking the same
				// serializable mode pin, still BEFORE input/row admission.
				read := db.bootstrapCatalog(tx, nil)
				defer read.Close()
			}
			if db != nil {
				tx.requireSerializableLocal(db)
			}
		}
		if t.activeTopology() == topology {
			return topology
		}
		// Bootstrap or a routing publication can replace the topology. Never
		// return selected partitions whose actual tenant owners were not visited.
	}
}

// Partition traffic is advisory runtime state. Equal declaration projections
// retain their native computed-column lifetimes and compiled value recipes.
var catalogColumnFields = catalogRecordFields(reflect.TypeOf(column{}), nil, "PartitioningScore")

func catalogColumnDefinitionEqual(a, b *column) bool {
	if !bytes.Equal(marshalCatalogValue(a.persistedName()), marshalCatalogValue(b.persistedName())) {
		return false
	}
	left, right := make([]scm.Scmer, len(catalogColumnFields)), make([]scm.Scmer, len(catalogColumnFields))
	for i, field := range catalogColumnFields {
		left[i] = catalogFieldValue(field, reflect.ValueOf(a))
		right[i] = catalogFieldValue(field, reflect.ValueOf(b))
	}
	return catalogRowKey(catalogColumnFields, left) == catalogRowKey(catalogColumnFields, right)
}

// requires_target describes a process-local pin, not the trigger body. The
// legacy loader installs an unavailable pin for cache families, even while a
// new live trigger is still waiting for SetTriggerTarget. Keep its compiled
// callback and current lifecycle state when the admitted declaration matches.
func catalogTriggerDefinitionEqual(a, b TriggerDescription) bool {
	var left, right map[string]json.RawMessage
	if err := json.Unmarshal(marshalCatalogValue(a), &left); err != nil {
		panic(err)
	}
	if err := json.Unmarshal(marshalCatalogValue(b), &right); err != nil {
		panic(err)
	}
	delete(left, "requires_target")
	delete(right, "requires_target")
	return bytes.Equal(marshalCatalogValue(left), marshalCatalogValue(right))
}
