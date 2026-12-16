/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: AGPL-3.0-or-later */

package storage

import "fmt"
import "context"
import "time"
import "unsafe"
import "strings"
import "testing"
import "encoding/json"
import "github.com/launix-de/memcp/scm"

func assertInitializedColumn(t *testing.T, tbl *table, column string, value scm.Scmer, rows int) {
	t.Helper()
	// Test cases name the visible declaration; native readers use storage keys.
	storageColumn, exists := tbl.ResolveColumnName(column, false)
	if !exists {
		t.Fatalf("initialized column declaration does not exist: %s", column)
	}
	count := 0
	for _, shard := range tbl.ActiveShards() {
		release := shard.GetRead(nil, false)
		read := shard.ColumnReaderTx(nil, storageColumn, false, ReadAuto, shard.t.bindColumnInput(nil)).GetValue
		shard.mu.RLock()
		for i := uint32(0); i < shard.main_count+uint32(len(shard.deltaRows())); i++ {
			if !shard.deletions.Get(uint(i)) {
				if actual := read(i); !scm.Equal(actual, value) {
					shard.mu.RUnlock()
					release.Release()
					t.Fatalf("row %d column %s = %v, want %v", i, column, actual, value)
				}
				count++
			}
		}
		shard.mu.RUnlock()
		release.Release()
	}
	if count != rows {
		t.Fatalf("initialized visible rows = %d, want %d", count, rows)
	}
}

func TestAddedDefaultOverlappingInsertAndRebuild(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultconcurrent", 50)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	started := make(chan struct{})
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		close(started)
		for i := int64(51); i <= 100; i++ {
			tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(i), scm.NewString("concurrent")}}, nil, scm.NewNil(), false, nil)
		}
	}()
	<-started
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false), scm.NewString("default"), scm.NewInt(7)})
	if failure := <-done; failure != nil {
		t.Fatalf("overlapping INSERT failed: %v", failure)
	}
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(7), 100)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddeddefaultconcurrent", persistence), "flag", scm.NewInt(7), 100)
}

func TestAddedDefaultOverlappingGeneratedIDInsert(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddeddefaultid", 0)
	tbl.Columns[0].AutoIncrement = true
	tbl.publishShowColumnsSnapshot(false)
	started := make(chan struct{})
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		close(started)
		for i := 0; i < 100; i++ {
			tbl.Insert([]string{"payload"}, [][]scm.Scmer{{scm.NewString("generated")}}, nil, scm.NewNil(), false, nil)
		}
	}()
	<-started
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(2)})
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatalf("generated-ID INSERT failed: %v", failure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ADD deadlocked with generated-ID batch reservation")
	}
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(2), 100)
}

func TestAddedDefaultOverlappingOverflowAppend(t *testing.T) {
	oldSize := Settings.ShardSize
	Settings.ShardSize = 2
	t.Cleanup(func() { Settings.ShardSize = oldSize })
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultoverflow", 2)
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		for i := int64(3); i <= 20; i++ {
			tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(i), scm.NewString("overflow")}}, nil, scm.NewNil(), false, nil)
		}
	}()
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(9)})
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatalf("overflow INSERT failed: %v", failure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ADD deadlocked with overflow publication")
	}
	deadline := time.Now().Add(5 * time.Second)
	for tbl.overflowRebuilds.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("overflow rebuild did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(9), 20)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddeddefaultoverflow", persistence), "flag", scm.NewInt(9), 20)
}

func TestAddedRequiredColumnRechecksInFlightInsert(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddedrequiredinflight", 0)
	entered, resume := make(chan struct{}), make(chan struct{})
	tbl.AddTrigger(TriggerDescription{Name: "hold_insert", Timing: BeforeInsert,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			close(entered)
			<-resume
			return args[1]
		})})
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("old-schema")}}, nil, scm.NewNil(), false, nil)
	}()
	<-entered
	tbl.CreateColumn(nil, "required", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
	close(resume)
	select {
	case failure := <-done:
		if failure == nil {
			t.Fatal("old-schema INSERT stored an omitted NOT NULL column")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight INSERT did not finish")
	}
	tbl.RemoveTrigger("hold_insert")
	if got := tbl.Count(); got != 0 {
		t.Fatalf("rejected INSERT published %d rows", got)
	}
	tbl.Insert([]string{"id", "payload", "required"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("new-schema"), scm.NewInt(4)}}, nil, scm.NewNil(), false, nil)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddedrequiredinflight", persistence), "required", scm.NewInt(4), 1)
}

func TestAddedDefaultPreservesTransactionCommitAndRollback(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprintf("commit=%t", commit), func(t *testing.T) {
			tbl, persistence := createDurabilityTestTable(t, "taddeddefaulttx", 1)
			tx := NewTxContext(TxACID)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
			tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("pending")}}, nil, scm.NewNil(), false, nil, tx)
			tbl.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false), scm.NewString("default"), scm.NewInt(3)})
			want := 1
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				want++
			} else {
				tx.Rollback()
			}
			for _, current := range []*table{tbl, reloadTableFromPersistence(t, "taddeddefaulttx", persistence)} {
				if current.Count() != uint(want) {
					t.Fatalf("visible rows = %d, want %d", current.Count(), want)
				}
				if commit {
					assertInitializedColumn(t, current, "flag", scm.NewInt(3), want)
				} else {
					for _, c := range current.Columns {
						if c.Name == "flag" {
							t.Fatal("rollback retained the added column")
						}
					}
				}
			}
		})
	}
}

func TestAddedDefaultNullableAdapterPolicy(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultpolicy", 1)
	tbl.CreateColumn(nil, "optional", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(4), scm.NewString("fill_existing"), scm.NewBool(false)})
	assertInitializedColumn(t, tbl, "optional", scm.NewNil(), 1)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("new")}}, nil, scm.NewNil(), false, nil)
	reloaded := reloadTableFromPersistence(t, "taddeddefaultpolicy", persistence)
	shard := reloaded.ActiveShards()[0]
	read := shard.ColumnReaderTx(nil, "optional", false, ReadAuto, shard.t.bindColumnInput(nil)).GetValue
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if !read(0).IsNil() || read(1).Int() != 4 {
		t.Fatal("nullable ADD policy changed old NULL or future INSERT default")
	}
}

func TestAddedDefaultExcludesExistingRebuildPublication(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultrebuild", 50)
	blocking := &blockingColumnWritePersistence{
		PersistenceEngine: persistence,
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	tbl.schema.persistence = blocking
	rebuilt := make(chan tableRebuildResult, 1)
	go func() { rebuilt <- RebuildTable(tbl, true, false, nil) }()
	<-blocking.entered
	added := make(chan any, 1)
	go func() {
		defer func() { added <- recover() }()
		tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(8)})
	}()
	retry := false
	select {
	case failure := <-added:
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "schema change conflicts with table maintenance; retry transaction") {
			close(blocking.release)
			<-rebuilt
			t.Fatalf("ADD bypassed in-progress rebuild publication: %v", failure)
		}
		retry = true
		for _, col := range tbl.Columns {
			if col.Name == "flag" {
				t.Error("rejected ADD published a column during rebuild")
			}
		}
	case <-time.After(20 * time.Millisecond):
	}
	close(blocking.release)
	if result := <-rebuilt; result.err != nil {
		t.Fatal(result)
	}
	if retry {
		go func() {
			defer func() { added <- recover() }()
			tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(8)})
		}()
	}
	deadline := time.After(5 * time.Second)
addedAfterRebuild:
	for {
		select {
		case failure := <-added:
			if failure == nil {
				break addedAfterRebuild
			}
			// The first attempt may refuse maintenance before publication but
			// deliver that reply after the 20ms observation window. It retains
			// the same single retry; a retry's failure is never accepted.
			if retry || !strings.Contains(fmt.Sprint(failure), "schema change conflicts with table maintenance; retry transaction") {
				t.Fatalf("ADD failed after rebuild: %v", failure)
			}
			for _, col := range tbl.Columns {
				if col.Name == "flag" {
					t.Fatal("rejected ADD published a column during rebuild")
				}
			}
			retry = true
			go func() {
				defer func() { added <- recover() }()
				tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(8)})
			}()
		case <-deadline:
			t.Fatal("ADD did not resume after rebuild publication")
		}
	}
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(8), 50)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddeddefaultrebuild", persistence), "flag", scm.NewInt(8), 50)
}

func TestSchemaQueueRetainsCaptureOwnershipAndPublishesNewerDDL(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "tschemaqueueorder", 50)
	db := tbl.schema
	blocking := &blockingSchemaWritePersistence{
		PersistenceEngine: persistence, entered: make(chan struct{}), release: make(chan struct{}),
	}
	db.persistence = blocking
	db.schemalock.RLock()
	schemaSnapshot, err := db.marshalSchemaSnapshot()
	if err != nil {
		db.schemalock.RUnlock()
		t.Fatal(err)
	}
	db.saveMu.Lock()
	queueLocked, backendReleased := true, false
	published := make(chan any, 1)
	added := make(chan any, 1)
	started := make(chan struct{})
	released := make(chan struct{})
	defer func() {
		if queueLocked {
			db.saveMu.Unlock()
		}
		if !backendReleased {
			close(blocking.release)
		}
	}()
	go func() {
		defer func() { published <- recover() }()
		close(started)
		db.commitSchemaSnapshot(schemaSnapshot, true, func() {
			db.schemalock.RUnlock()
			close(released)
		})
	}()
	<-started
	select {
	case <-released:
		t.Error("captured schema was released before its queue registration")
	case <-time.After(20 * time.Millisecond):
	}
	db.saveMu.Unlock()
	queueLocked = false
	<-blocking.entered
	go func() {
		defer func() { added <- recover() }()
		tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(8)})
	}()
	// The newer DDL must register and release schema ownership while the
	// older backend write is blocked. Its publication still waits for I/O.
	deadline := time.Now().Add(5 * time.Second)
	for {
		found := false
		for _, col := range tbl.columnDeclarations() {
			found = found || col.Name == "flag"
		}
		if found && db.schemalock.TryRLock() {
			db.schemalock.RUnlock()
			break
		}
		if time.Now().After(deadline) {
			t.Error("newer DDL could not register during blocked persistence")
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case failure := <-added:
		t.Errorf("DDL returned before its schema became durable: %v", failure)
		added <- failure
	default:
	}
	close(blocking.release)
	backendReleased = true
	olderFailure, newerFailure := <-published, <-added
	if olderFailure != nil || newerFailure != nil {
		t.Fatalf("publication failed: older=%v newer=%v", olderFailure, newerFailure)
	}
	assertInitializedColumn(t, reloadTableFromPersistence(t, "tschemaqueueorder", persistence), "flag", scm.NewInt(8), 50)
}

func TestRejectedAddedDefaultLeavesSchemaAndRowsUnchanged(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultreject", 2)
	for _, options := range [][]scm.Scmer{
		{scm.NewString("null"), scm.NewBool(false)},
		{scm.NewString("unique"), scm.NewBool(true), scm.NewString("default"), scm.NewInt(1)},
		{scm.NewString("default_expression"), scm.NewString("RANDOM")},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("invalid ADD succeeded")
				}
			}()
			tbl.CreateColumn(nil, "rejected", "INT", nil, options)
		}()
		if len(tbl.Columns) != 2 || len(tbl.Unique) != 0 {
			t.Fatal("rejected ADD changed columns or constraints")
		}
	}
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(2)})
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddeddefaultreject", persistence), "flag", scm.NewInt(2), 2)
}

func TestAddedDefaultMetadataAccountsSharedPayloadAndDirectory(t *testing.T) {
	value := scm.NewString(strings.Repeat("payload", 10000))
	c := &column{Name: "captured", InitialValue: value, InitialValues: map[string]columnInitialExtent{"first-generation": {}}}
	tbl := &table{Columns: []*column{c}}
	tbl.columnNamesSnapshot.Store(&tableColumnNamesSnapshot{declarations: []*column{c}})
	one := tbl.metadataMemory()
	for i := 0; i < 20; i++ {
		c.InitialValues[fmt.Sprintf("generation-%d", i)] = columnInitialExtent{}
	}
	shared := tbl.metadataMemory()
	if shared <= one || shared-one >= uint(len(value.String())) {
		t.Fatal("generation extents must be counted without duplicating their shared scalar payload")
	}
	independent := scm.NewString(strings.Clone(value.String()))
	tbl.Columns = append(tbl.Columns, &column{Name: "independent", InitialValue: independent,
		InitialValues: map[string]columnInitialExtent{"independent-generation": {}}})
	if got := tbl.metadataMemory(); got-shared < uint(len(value.String())) {
		t.Fatal("an independent retained scalar allocation was omitted")
	}
	beforeDirectory := tbl.metadataMemory()
	directory := make([]*column, 1, 1024)
	directory[0] = c
	tbl.columnNamesSnapshot.Store(&tableColumnNamesSnapshot{declarations: directory})
	if got := tbl.metadataMemory(); got-beforeDirectory < 1023*uint(unsafe.Sizeof((*column)(nil))) {
		t.Fatal("the published declaration pointer array was omitted")
	}
}

func TestAddedDefaultSchemaDropsRetiredRecoveryExtents(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddeddefaultmetadata", 2)
	second := NewShard(tbl)
	func() {
		release := second.GetWrite(nil).Release
		defer release()
		second.Insert([]string{"id", "payload"}, [][]scm.Scmer{
			{scm.NewInt(3), scm.NewString("third")},
			{scm.NewInt(4), scm.NewString("fourth")},
		}, false, nil, nil, false, nil, nil)
	}()
	tbl.mu.Lock()
	tbl.Shards = append(tbl.Shards, second)
	tbl.publishTopologyLocked()
	tbl.mu.Unlock()
	tbl.schema.save(nil, nil)
	value := strings.Repeat("captured-default-payload", 100)
	tbl.CreateColumn(nil, "captured", "VARCHAR", nil, []scm.Scmer{scm.NewString("default"), scm.NewString(value)})
	encoded, err := json.Marshal(tbl)
	if err != nil {
		t.Fatal(err)
	}
	// One current INSERT default and one captured ADD value, regardless of
	// shard count; generation records contain only row extents.
	if count := strings.Count(string(encoded), value); count != 2 {
		t.Fatalf("serialized payload count = %d, want 2", count)
	}
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	encoded, err = json.Marshal(tbl)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "initial_values") || strings.Contains(string(encoded), "initial_value") {
		t.Fatal("checkpoint retains recovery metadata for retired shard generations")
	}
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddeddefaultmetadata", persistence), "captured", scm.NewString(value), 4)
}

func TestAddedNullableFreshColumnKeepsSparseColdShard(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddednullablecold", 2)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	db := newDatabase()
	db.Name = "taddednullablecold"
	db.persistence = persistence
	db.srState = COLD
	previous := databases.Set(db.Name, db)
	defer func() {
		databases.Set(db.Name, previous)
		if previous != nil {
			publishCatalogShards(db.Name, &previous.catalog.live)
		}
		db.closeTransactionLog()
	}()
	if previous != tbl.schema {
		t.Fatal("cold reload did not replace its exact original registered owner")
	}
	db.ensureLoaded()
	reloaded := db.GetTable("items")
	shard := reloaded.ActiveShards()[0]
	if shard.state() != COLD {
		t.Fatal("fixture is not cold")
	}
	reloaded.CreateColumn(nil, "fresh", "INT", nil, nil)
	if shard.state() != COLD || shard.plannerMainRows.Load() != 0 || shard.plannerDeltaRows.Load() != 0 {
		t.Fatal("fresh nullable ADD loaded old rows")
	}
	if _, sparse := shard.getColumnStorageInput("fresh", false, shard.initializedColumnInput(shard.t.bindColumnInput(nil)), nil).(*StorageSparse); !sparse {
		t.Fatal("fresh nullable ADD did not use existing sparse storage")
	}
	assertInitializedColumn(t, reloaded, "fresh", scm.NewNil(), 2)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddednullablecold", persistence), "fresh", scm.NewNil(), 2)
}

func TestAddedNullableFreshColumnKeepsExistingDeltaRows(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddednullabledelta", 2)
	shard := tbl.ActiveShards()[0]
	row := func() *scm.Scmer {
		release := shard.GetRead(nil, false)
		defer release.Release()
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		return &shard.deltaRows()[0].Slice()[0]
	}()
	tbl.CreateColumn(nil, "fresh", "INT", nil, nil)
	func() {
		release := shard.GetRead(nil, false)
		defer release.Release()
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		if &shard.deltaRows()[0].Slice()[0] != row {
			t.Fatal("fresh nullable ADD copied existing delta rows")
		}
		if _, exists := shard.deltaColumns["fresh"]; exists {
			t.Fatal("fresh nullable ADD widened existing delta rows")
		}
	}()
	assertInitializedColumn(t, tbl, "fresh", scm.NewNil(), 2)
}

func TestAddedNullableRetiredNameDoesNotRestoreOldValues(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddednullablereused", 2)
	tbl.CreateColumn(nil, "reused", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(8)})
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	tbl.DropColumn(nil, "reused", scm.NewNil(), nil)
	// This reload is about to perform real DDL. Use its actual registered
	// native owner, rather than the read-only private reload helper.
	db := newDatabase()
	db.Name, db.persistence, db.srState = "taddednullablereused", persistence, COLD
	previous := databases.Set(db.Name, db)
	defer func() {
		databases.Set(db.Name, previous)
		if previous != nil {
			publishCatalogShards(db.Name, &previous.catalog.live)
		}
		db.closeTransactionLog()
	}()
	if previous != tbl.schema {
		t.Fatal("retired-name reload did not replace its exact original registered owner")
	}
	db.ensureLoaded()
	reloaded := db.GetTable("items")
	if reloaded == nil {
		t.Fatal("retired-name reload lost the original items table")
	}
	// Preserve the original reload helper's explicit physical reads.
	for _, shard := range reloaded.ActiveShards() {
		release := shard.GetRead(nil, false)
		release.Release()
	}
	reloaded.CreateColumn(nil, "reused", "INT", nil, nil)
	assertInitializedColumn(t, reloaded, "reused", scm.NewNil(), 2)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddednullablereused", persistence), "reused", scm.NewNil(), 2)
}

func TestAddedNullableUntrackedSchemaKeepsRecoveryExtents(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddednullableuntracked", 2)
	// Older schema files contain no complete dropped-name history.
	tbl.DroppedColumns = nil
	tbl.CreateColumn(nil, "fresh", "INT", nil, nil)
	if len(tbl.Columns[len(tbl.Columns)-1].InitialValues) == 0 {
		t.Fatal("untracked schema skipped conservative ADD recovery")
	}
}

func TestAddedDefaultExpressionSurvivesNilConstantOption(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddeddefaultmixedoptions", 2)
	tbl.CreateColumn(nil, "created", "DATETIME", nil, []scm.Scmer{
		scm.NewString("default_expression"), scm.NewString("CURRENT_TIMESTAMP"),
		scm.NewString("default"), scm.NewNil(),
	})
	shard := tbl.ActiveShards()[0]
	release := shard.GetRead(nil, false)
	defer release.Release()
	read := shard.ColumnReaderTx(nil, "created", false, ReadAuto, shard.t.bindColumnInput(nil)).GetValue
	value := func() scm.Scmer {
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		return read(0)
	}()
	if value.IsNil() {
		t.Fatal("nil constant option hid the existing expression default")
	}
	assertInitializedColumn(t, tbl, "created", value, 2)
}

func TestNamedDefaultUsesPublishedColumnDeclaration(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "tnameddefault", 0)
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{
		scm.NewString("default"), scm.NewInt(7),
		scm.NewString("default_name"), scm.NewString("DF_flag"),
	})
	before := tbl.showColumnsSnapshot.Load()
	if tbl.Columns[2].DefaultName != "DF_flag" {
		t.Fatal("CREATE did not retain the native default name")
	}
	if !scm.ToBool(tbl.AlterColumn(nil, "df_FLAG", "drop_default", scm.NewNil())) {
		t.Fatal("DROP did not resolve the named default")
	}
	if scm.ToBool(tbl.AlterColumn(nil, "DF_flag", "drop_default", scm.NewNil())) {
		t.Fatal("DROP reported a removed default as present")
	}
	if tbl.Columns[2].hasDefault() || tbl.Columns[2].DefaultName != "" {
		t.Fatal("DROP left a competing default declaration")
	}
	if before == tbl.showColumnsSnapshot.Load() {
		t.Fatal("DROP did not publish a new metadata snapshot")
	}
	if name := showColumnProperty(before.value.Slice()[2], "DefaultName"); scm.String(name) != "DF_flag" {
		t.Fatal("DROP mutated a retained default snapshot")
	}
	declaration := scm.NewSlice([]scm.Scmer{scm.NewInt(0), scm.NewString(""), scm.NewString("DF_zero")})
	tbl.AlterColumn(nil, "flag", "add_default", declaration)
	requirePanic(t, func() { tbl.AlterColumn(nil, "flag", "add_default", declaration) })
	requirePanic(t, func() {
		tbl.CreateColumn(nil, "duplicate", "INT", nil, []scm.Scmer{
			scm.NewString("default"), scm.NewInt(4),
			scm.NewString("default_name"), scm.NewString("DF_zero"),
		})
	})
	// No rows exist: rejection must be a declaration conflict, not a data duplicate.
	requirePanic(t, func() {
		createTableKey(tbl, uniqueKey{Id: "different_id", ConstraintName: "df_ZERO", Cols: []string{"id"}}, nil)
	})
	requirePanic(t, func() {
		createTableKey(tbl, uniqueKey{Id: "DF_zero", Cols: []string{"id"}}, nil)
	})
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("omitted")}}, nil, scm.NewNil(), false, nil)
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(0), 1)
	restored := reloadTableFromPersistence(t, "tnameddefault", persistence)
	if restored.Columns[2].DefaultName != "DF_zero" {
		t.Fatal("default name did not survive schema recovery")
	}
	assertInitializedColumn(t, restored, "flag", scm.NewInt(0), 1)
}

// ENUM labels are schema data and must survive JSON schema persistence and cloning.
func TestEnumColumnSchemaRoundtrip(t *testing.T) {
	original := &column{Name: "kind", Typ: "ENUM", EnumValues: []string{"z", "a", "m"}, AllowNull: true, Collation: "utf8mb4_bin"}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var restored column
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*column{original, &restored, cloneStoredColumnDeclaration(&restored)} {
		c.UpdateSanitizer()
		if got := c.sanitizer(scm.NewInt(2)); got.String() != "a" {
			t.Fatalf("numeric enum index = %s", got.String())
		}
		if got := c.sanitizer(scm.NewString("m")); got.String() != "m" {
			t.Fatalf("enum label = %s", got.String())
		}
		if !c.sanitizer(scm.NewNil()).IsNil() {
			t.Fatal("nullable enum lost NULL")
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("invalid enum label accepted")
				}
			}()
			c.sanitizer(scm.NewString("invalid"))
		}()
	}
}

func TestEnumCollationRebuildsSanitizer(t *testing.T) {
	c := &column{Name: "kind", Typ: "ENUM", EnumValues: []string{"z", "a"}, AllowNull: true, Collation: "utf8mb4_bin"}
	c.UpdateSanitizer()
	c.Alter("collation", scm.NewString("utf8mb4_general_ci"))
	if got := c.sanitizer(scm.NewString("Z")); got.String() != "z" {
		t.Fatalf("case-insensitive enum = %s", got.String())
	}
}

// A native scalar ADD must retain the immutable delta publication already
// borrowed by a reader. Its historical values belong to the new declaration.
func TestAddedScalarDefaultPreservesBorrowedDeltaRows(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddedprefixdelta", 1)
	shard := tbl.ActiveShards()[0]
	before := shard.deltaRows()
	if len(before) != 1 || len(before[0].Slice()) != 2 {
		t.Fatal("fixture did not publish one complete original delta row")
	}
	tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
	if len(before[0].Slice()) != 2 || before[0].Slice()[0].Int() != 1 || before[0].Slice()[1].String() != "row-00000001" {
		t.Fatal("ADD overwrote an already-published native delta input")
	}
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(7), 1)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddedprefixdelta", persistence), "flag", scm.NewInt(7), 1)
}

func TestAddedScalarDefaultCompletesWithAdmittedInsert(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "taddedprefixinflight", 0)
	entered, resume := make(chan struct{}), make(chan struct{})
	tbl.AddTrigger(TriggerDescription{Name: "hold_scalar_insert", Timing: BeforeInsert,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			close(entered)
			<-resume
			return args[1]
		})})
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("admitted")}}, nil, scm.NewNil(), false, nil)
	}()
	<-entered
	// ADD must finish before the admitted callback is released. Blocking all
	// native writers here would deadlock rather than solve the API regression.
	var failure any
	func() {
		defer func() { failure = recover() }()
		tbl.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
	}()
	close(resume)
	if failure != nil {
		<-done
		t.Fatalf("pure ADD refused its admitted INSERT: %v", failure)
	}
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatalf("admitted INSERT did not revalidate the new header: %v", failure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admitted INSERT did not drain after scalar ADD")
	}
	tbl.RemoveTrigger("hold_scalar_insert")
	assertInitializedColumn(t, tbl, "flag", scm.NewInt(7), 1)
	assertInitializedColumn(t, reloadTableFromPersistence(t, "taddedprefixinflight", persistence), "flag", scm.NewInt(7), 1)
}

func TestRolledBackScalarAppendCannotSupplyAnotherColumn(t *testing.T) {
	for _, name := range []string{"flag", "different"} {
		t.Run(name, func(t *testing.T) {
			databaseName := "taddedprefixrollback" + name
			tbl, persistence := createDurabilityTestTable(t, databaseName, 1)
			tx := NewTxContext(TxACID)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
			tbl.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
			tx.Rollback()
			tbl.CreateColumn(nil, name, "INT", nil, nil)
			storageColumn, exists := tbl.ResolveColumnName(name, false)
			if !exists {
				t.Fatal("fresh nullable declaration is absent before INSERT")
			}
			tbl.Insert([]string{"id", "payload", storageColumn}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("new"), scm.NewInt(42)}}, nil, scm.NewNil(), false, nil)
			check := func(current *table) {
				t.Helper()
				storageColumn, exists := current.ResolveColumnName(name, false)
				if !exists {
					t.Fatal("fresh nullable declaration is absent")
				}
				seen := make(map[int64]bool)
				for _, shard := range current.ActiveShards() {
					access := shard.GetRead(nil, false)
					shard = access.shard
					input := current.bindColumnInput(nil)
					id := shard.ColumnReaderTx(nil, "id", false, ReadAuto, input).GetValue
					payload := shard.ColumnReaderTx(nil, "payload", false, ReadAuto, input).GetValue
					value := shard.ColumnReaderTx(nil, storageColumn, false, ReadAuto, input).GetValue
					shard.mu.RLock()
					for i := uint32(0); i < shard.main_count+uint32(len(shard.deltaRows())); i++ {
						if shard.deletions.Get(uint(i)) {
							continue
						}
						key := id(i).Int()
						valid := !seen[key] && (key == 1 && payload(i).String() == "row-00000001" && value(i).IsNil() ||
							key == 2 && payload(i).String() == "new" && value(i).IsInt() && value(i).Int() == 42)
						if !valid {
							shard.mu.RUnlock()
							access.Release()
							t.Fatal("fresh column read an aborted default or changed a complete row")
						}
						seen[key] = true
					}
					shard.mu.RUnlock()
					access.Release()
				}
				if len(seen) != 2 {
					t.Fatalf("complete rows = %d, want 2", len(seen))
				}
			}
			check(tbl)
			if result := RebuildTable(tbl, true, false, nil); result.err != nil {
				t.Fatal(result.err)
			}
			check(tbl)
			check(reloadTableFromPersistence(t, databaseName, persistence))
		})
	}
}

func TestScalarAppendLeaseCannotAuthorizeStrongNativeInput(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddedprefixrights", 0)
	lease, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	schemaMutation(nil, []*table{tbl}, schemaMutationScalarAppend, func(tx *TxContext) bool {
		if tx.ownsSchemaNativeInput(tbl) || tx.publicColumnMutationAllowed(tbl) {
			t.Fatal("header-only append manufactured checked row rights")
		}
		var failure any
		func() {
			defer func() { failure = recover() }()
			tx.claimSchemaNativeInput(tbl)
		}()
		if failure == nil {
			t.Fatal("strong native input reused the weaker append resource")
		}
		if tx.ownsSchemaNativeInput(tbl) {
			t.Fatal("refused strong admission published a native input")
		}
		return true
	})
}

func TestScalarAppendRejectsAResourceWithoutItsNativeLease(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "taddedprefixresource", 0)
	schemaAutocommit(func(tx *TxContext) {
		withSchemaStatement(tx, []*database{tbl.schema}, schemaMutationDefinitions, func(binding *TxContext) bool {
			key := fmt.Sprintf("schema-append-input/%p", tbl)
			binding.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				return scm.NewAny(struct{}{})
			}))
			var failure any
			func() {
				defer func() { failure = recover() }()
				binding.claimSchemaHeaderInput(tbl, tableScalarAppendAdmission)
			}()
			if failure == nil || binding.ownsSchemaNativeInput(tbl) {
				t.Fatal("cached resource key manufactured append authority")
			}
			return true
		})
	})
}
