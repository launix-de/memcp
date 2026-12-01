/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

func nativeHeaderReadFixture(t *testing.T, name string) *table {
	t.Helper()
	target, _ := createDurabilityTestTable(t, name, 1)
	target.AddTrigger(TriggerDescription{Name: "native_header_user", Timing: AfterUpdate, Func: buildFKProc(scm.NewSymbol("NEW"))})
	return target
}
func assertNativeHeaderRows(t *testing.T, rows scm.Scmer) {
	t.Helper()
	if !rows.IsSlice() || len(rows.Slice()) != 1 {
		t.Fatal("native header lease lost its complete user row")
	}
	row := rows.Slice()[0]
	if !row.IsSlice() || len(row.Slice()) != 8 {
		t.Fatal("native user header fields changed")
	}
	if name := scm.Apply(row, scm.NewString("name")); !name.IsString() || name.String() != "native_header_user" {
		t.Fatal("native user header name changed")
	}
	if timing := scm.Apply(row, scm.NewString("timing")); !timing.IsString() || timing.String() != "after_update" {
		t.Fatal("native user header timing changed")
	}
	if events := scm.Apply(row, scm.NewString("events")); !events.IsSlice() || len(events.Slice()) != 0 {
		t.Fatal("native user header event set changed")
	}
	if hidden := scm.Apply(row, scm.NewString("hidden")); !hidden.IsBool() || hidden.Bool() {
		t.Fatal("native user header Boolean changed")
	}
}
func nativeHeaderFailure(action func()) (failure any) {
	defer func() { failure = recover() }()
	action()
	return nil
}
func nativeHeaderReaderCount(target *table) uint64 {
	target.mu.Lock()
	defer target.mu.Unlock()
	return target.triggerDeclarationReaders
}

func TestNativeHeaderReadUsesActualReceiptThenOrdinaryScanUpgrades(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target := nativeHeaderReadFixture(t, fmt.Sprintf("header-native-upgrade-%d", mode))
			db := target.schema
			owner := NewTxContext(mode)
			defer owner.Rollback()
			state, id, epoch := owner.transactionState, owner.ID, owner.SnapshotEpoch
			rows := target.retainTriggerDeclarations(owner)
			assertNativeHeaderRows(t, rows)
			lease := owner.schemaLease(db)
			if lease == nil || lease.write || lease.readLocked.Load() || nativeHeaderReaderCount(target) != 1 {
				t.Fatal("counted metadata borrower acquired a whole-database definition reader")
			}
			// This is the actual ordinary data operator and its complete typed result,
			// not an explicit readSchema call or a raw catalog/storage projection.
			retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001"})
			if owner.schemaLease(db) != lease || !lease.readLocked.Load() || lease.write {
				t.Fatal("ordinary scan did not upgrade the same real schema lease")
			}
			if owner.transactionState != state || owner.ID != id || owner.SnapshotEpoch != epoch || owner.Mode != mode {
				t.Fatal("metadata admission changed the original row/decision owner")
			}
			assertNativeHeaderRows(t, rows)
			owner.Rollback()
			if nativeHeaderReaderCount(target) != 0 || owner.schemaLease(db) != nil || lease.readLocked.Load() {
				t.Fatal("terminal cleanup did not release its actual header/definition owners")
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestNativeHeaderReadPreservesExistingStrongAndSerializableOwners(t *testing.T) {
	for _, serializable := range []bool{false, true} {
		t.Run(fmt.Sprint(serializable), func(t *testing.T) {
			target := nativeHeaderReadFixture(t, fmt.Sprintf("header-existing-strong-%t", serializable))
			owner := NewTxContext(TxACID)
			defer owner.Rollback()
			if serializable {
				if !scm.Apply(scm.Globalenv.Vars["tx_serializable"], scm.NewAny(owner)).Bool() {
					t.Fatal("actual serializable activation failed")
				}
			} else {
				retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001"})
			}
			rows := target.retainTriggerDeclarations(owner)
			assertNativeHeaderRows(t, rows)
			lease := owner.schemaLease(target.schema)
			if lease == nil || !lease.readLocked.Load() || lease.write {
				t.Fatal("header snapshot weakened an existing/serializable definition owner")
			}
			if serializable && owner.serializable.Load() == nil {
				t.Fatal("header snapshot replaced serializable isolation with a guessed mode")
			}
			owner.Rollback()
			if nativeHeaderReaderCount(target) != 0 || lease.readLocked.Load() {
				t.Fatal("strong header cleanup retained a reader")
			}
		})
	}
}

func TestNativeHeaderReadUpgradeRefusesActualForeignDefinitionWriter(t *testing.T) {
	for _, write := range []bool{false, true} {
		t.Run(fmt.Sprint(write), func(t *testing.T) {
			target := nativeHeaderReadFixture(t, fmt.Sprintf("header-foreign-upgrade-%t", write))
			db := target.schema
			owner := NewTxContext(TxACID)
			defer owner.Rollback()
			rows := target.retainTriggerDeclarations(owner)
			lease := owner.schemaLease(db)
			writer := NewTxContext(TxACID)
			defer writer.Rollback()
			writer.writeSchema(db)
			if !writer.hasSchemaWriter(db) {
				t.Fatal("fixture did not acquire the real foreign writer")
			}
			await, finish := nativeIdentityProbe(t, func() scm.Scmer {
				if write {
					owner.writeSchema(db)
				} else {
					retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001"})
				}
				return scm.NewBool(true)
			}, writer.Rollback)
			defer finish()
			result := await()
			if nativeFailureOriginalValue(result.failure) != "schema access conflicts with another schema transaction; retry transaction" {
				t.Fatal("metadata upgrade did not refuse before waiting/effects", result.failure)
			}
			if owner.schemaLease(db) != lease || lease.write || lease.readLocked.Load() || nativeHeaderReaderCount(target) != 1 {
				t.Fatal("refused ordinary upgrade changed the metadata ownership cut")
			}
			assertNativeHeaderRows(t, rows)
			writer.Rollback()
			retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001"})
			if !lease.readLocked.Load() {
				t.Fatal("actual ordinary retry did not acquire definitions")
			}
		})
	}
}

func TestNativeHeaderReadRequiresCountedLocalOriginalReceiptAndDrainsRefusal(t *testing.T) {
	target := nativeHeaderReadFixture(t, "header-receipt-admission")
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	foreign := NewTxContext(TxACID)
	defer foreign.Rollback()
	receipt := target.borrowTriggerDeclarations(owner)
	defer receipt.Close()
	assertNativeHeaderRows(t, receipt.rows)
	for _, action := range []func(){
		func() { target.NativeIdentity(foreign, schemaReadNativeHeaders, receipt) },
		func() { target.NativeIdentity(owner, schemaReadNativeHeaders, nil) },
		func() { target.NativeIdentity(owner, schemaReadDefinitions, receipt) },
		func() { owner.readSchema(target.schema, schemaReadPurpose(255), nil, nil) },
	} {
		if nativeHeaderFailure(action) == nil {
			t.Fatal("an inconsistent requested purpose granted native header admission")
		}
	}
	if foreign.schemaLease(target.schema) != nil || nativeHeaderReaderCount(target) != 1 {
		t.Fatal("failed purpose/receipt admission changed another original owner")
	}
	if err := receipt.Close(); err != nil {
		t.Fatal(err)
	}
	if nativeHeaderFailure(func() { target.NativeIdentity(owner, schemaReadNativeHeaders, receipt) }) == nil {
		t.Fatal("closed counted receipt remained admissible")
	}
	if nativeHeaderReaderCount(target) != 0 {
		t.Fatal("receipt close did not drain the actual reader count")
	}
	canceled := NewTxContext(TxCursorStability)
	defer canceled.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	canceled.invocationContext = ctx
	cancel()
	if nativeHeaderFailure(func() { target.borrowTriggerDeclarations(canceled) }) == nil {
		t.Fatal("canceled setup admitted a native header lease")
	}
	if canceled.schemaLease(target.schema) != nil || nativeHeaderReaderCount(target) != 0 {
		t.Fatal("canceled metadata setup retained namespace/reader ownership")
	}
	// A remote invocation marker cannot borrow a local counted header admission.
	// It carries no transport, data authority or alternate native transaction.
	foreign.remoteInvocation = true
	if nativeHeaderFailure(func() { target.borrowTriggerDeclarations(foreign) }) == nil {
		t.Fatal("remote invocation received local metadata-only schema admission")
	}
	foreign.remoteInvocation = false
	if nativeHeaderReaderCount(target) != 0 || foreign.schemaLease(target.schema) != nil {
		t.Fatal("remote refusal did not release its counted setup")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeHeaderReadWriterUpgradeKeepsUndoMemoryAndOriginalRows(t *testing.T) {
	target := nativeHeaderReadFixture(t, "header-writer-memory")
	db := target.schema
	other, _ := CreateTable(nil, db.Name, "other", Safe, false)
	other.CreateColumn(nil, "id", "INT", nil, nil)
	other.CreateColumn(nil, "payload", "TEXT", nil, nil)
	other.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("stable")}}, nil, scm.NewNil(), false, nil)
	payload := strings.Repeat("header-undo-owned/", 16384)
	other.AlterColumn(nil, "payload", "default", scm.NewString(payload))
	baseline := db.metadataMemoryBytes.Load()
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	rows := target.retainTriggerDeclarations(owner)
	old := owner.schemaLease(db)
	if old == nil || old.readLocked.Load() {
		t.Fatal("fixture did not start from metadata-only admission")
	}
	// The unrelated real declaration uses the original transaction and the normal
	// schema writer/undo owner; the source's immutable user headers remain leased.
	other.AlterColumn(owner, "payload", "default", scm.NewString("small"))
	if !owner.hasSchemaWriter(db) || old.readLocked.Load() {
		t.Fatal("metadata-to-writer upgrade lost its actual writer/read release")
	}
	if retained := db.metadataMemoryBytes.Load() - baseline; retained < uint64(len(payload)) {
		t.Fatal("schema upgrade stopped charging its retained undo payload")
	}
	assertNativeHeaderRows(t, rows)
	retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, other, owner, map[int64]string{7: "stable"})
	owner.Rollback()
	if db.metadataMemoryBytes.Load() != baseline || nativeHeaderReaderCount(target) != 0 || owner.schemaLease(db) != nil {
		t.Fatal("terminal writer/header cleanup did not release its original graph charge and leases")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, other, nil, map[int64]string{7: "stable"})
}

// The same actual local namespace pin coexists with ordinary endpoint DDL;
// database maintenance and mode publication instead reject before effects.
func TestNativeHeaderReadPinsNamespaceWithoutBlockingChildDeclaration(t *testing.T) {
	target := nativeHeaderReadFixture(t, "header-namespace-lifetime")
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	owner := NewTxContext(TxCursorStability)
	defer owner.Rollback()
	rows := target.retainTriggerDeclarations(owner)
	assertNativeHeaderRows(t, rows)
	if db.localCatalogPins.Load() != pins+1 || db.metadataMemoryBytes.Load() <= memory {
		t.Fatal("header resource did not retain its actual namespace and owned memory")
	}
	child, created := CreateTable(nil, db.Name, "child", Safe, false)
	if !created || child == nil {
		t.Fatal("metadata-only parent admission blocked an ordinary child declaration")
	}
	child.CreateColumn(nil, "id", "INT", nil, nil)
	child.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil)
	DropTable(nil, db.Name, child.Name, false)
	if db.tables.Get("child") != nil || db.tables.Get(target.Name) != target {
		t.Fatal("child retirement changed the retained parent descriptor")
	}
	assertNativeHeaderRows(t, rows)
	charged := db.metadataMemoryBytes.Load()
	if nativeHeaderFailure(func() {
		lease := db.admitLocalCatalog(true)
		defer lease.Close()
	}) == nil {
		t.Fatal("database maintenance passed an actual header namespace pin")
	}
	databases.namespaceMu.Lock()
	release, err := acquireModePublicationLocked(map[string]bool{db.Name: true})
	if release != nil {
		release()
	}
	databases.namespaceMu.Unlock()
	if err == nil || db.localCatalogPins.Load() != pins+1 || db.metadataMemoryBytes.Load() != charged {
		t.Fatal("mode refusal changed its actual namespace/header owners")
	}
	// Access the actual existing resource; this checks the inclusive payload
	// charge without traversing table/database/transaction ownership graphs.
	owner.resources.mu.Lock()
	resource := owner.resources.entries[fmt.Sprintf("native-trigger-declarations:%p", target)]
	owner.resources.mu.Unlock()
	if resource == nil {
		t.Fatal("actual header resource was not published")
	}
	receipt := resource.value.Any().(*triggerDeclarationLease)
	target.mu.Lock()
	bytes := receipt.memoryBytes
	want := uint(unsafe.Sizeof(*receipt)) + uint(unsafe.Sizeof(*receipt.namespace)) +
		scm.ComputeSize(receipt.rows) - uint(unsafe.Sizeof(receipt.rows))
	target.mu.Unlock()
	if bytes != want || uint64(bytes) > charged-memory {
		t.Fatal("header resource payload accounting changed its inclusive owner")
	}
	beforeClose := db.metadataMemoryBytes.Load()
	owner.Rollback()
	if db.localCatalogPins.Load() != pins || nativeHeaderReaderCount(target) != 0 ||
		db.metadataMemoryBytes.Load() != beforeClose-uint64(bytes) {
		t.Fatal("terminal header cleanup did not release its exact pin and numeric charge")
	}
	// Idempotent close must neither subtract memory twice nor drain another pin.
	_ = receipt.Close()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != beforeClose-uint64(bytes) {
		t.Fatal("repeated header close changed another owner's accounting")
	}
	maintenance := db.admitLocalCatalog(true)
	retry := NewTxContext(TxCursorStability)
	defer retry.Rollback()
	baseline := db.metadataMemoryBytes.Load()
	if nativeHeaderFailure(func() { target.retainTriggerDeclarations(retry) }) == nil {
		_ = maintenance.Close()
		t.Fatal("metadata setup passed an actual existing maintenance owner")
	}
	if db.localCatalogPins.Load() != pins || nativeHeaderReaderCount(target) != 0 || db.metadataMemoryBytes.Load() != baseline {
		_ = maintenance.Close()
		t.Fatal("failed namespace admission leaked its counted constructor")
	}
	_ = maintenance.Close()
	assertNativeHeaderRows(t, target.retainTriggerDeclarations(retry))
	retry.Rollback()
	if db.localCatalogPins.Load() != pins || nativeHeaderReaderCount(target) != 0 || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("constructor retry did not drain the same actual resource owner")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeHeaderReadCanceledDescriptorCaptureDrainsConstructor(t *testing.T) {
	target := nativeHeaderReadFixture(t, "header-canceled-capture")
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	owner := NewTxContext(TxCursorStability)
	defer owner.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner.invocationContext = ctx
	deadline := time.Now().Add(2 * time.Second)
	for !db.persistenceLifecycle.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("descriptor capture barrier remained busy")
		}
		runtime.Gosched()
	}
	locked := true
	done := make(chan any, 1)
	joined := false
	defer func() {
		if locked {
			db.persistenceLifecycle.Unlock()
		}
		if !joined {
			awaitDeclarationResult(t, done)
		}
	}()
	go func() { done <- nativeHeaderFailure(func() { target.retainTriggerDeclarations(owner) }) }()
	if !awaitDeclarationSetup(func() bool {
		return nativeHeaderReaderCount(target) == 1 && db.localCatalogPins.Load() == pins+1 && owner.schemaLease(db) != nil
	}) {
		t.Fatal("borrower did not retain its actual pins before descriptor capture")
	}
	cancel()
	db.persistenceLifecycle.Unlock()
	locked = false
	failure := awaitDeclarationResult(t, done)
	joined = true
	if failure != context.Canceled {
		t.Fatal("canceled descriptor setup did not refuse its original context")
	}
	if nativeHeaderReaderCount(target) != 0 || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("failed resource constructor leaked its count, namespace pin or charge")
	}
	owner.resources.mu.Lock()
	remaining := len(owner.resources.entries)
	owner.resources.mu.Unlock()
	if remaining != 0 {
		t.Fatal("failed descriptor constructor remained published as a resource")
	}
	owner.Rollback()
	if owner.schemaLease(db) != nil || db.localCatalogPins.Load() != pins {
		t.Fatal("terminal cleanup retained a failed constructor's schema authority")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

// systemSchema is the established fixed native directory, not an unregistered
// tenant clone. It has no backend or namespace mode to pin or mint.
func TestNativeHeaderReadPreservesFixedSystemSchemaAuthority(t *testing.T) {
	db := systemSchema()
	target := systemSchemaTables[catalogColumns]
	if databases.ReadMap.Get(db.Name) != nil || GetDatabase(db.Name) != db || db.tables.Get(target.Name) != target {
		t.Fatal("fixture did not use the actual fixed native catalog owner")
	}
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		owner := NewTxContext(mode)
		defer owner.Rollback()
		pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
		rows := target.retainTriggerDeclarations(owner)
		if !rows.IsSlice() || len(rows.Slice()) != 0 || owner.schemaLease(db) != nil || db.localCatalogPins.Load() != pins {
			t.Fatal("fixed catalog metadata lost its complete empty user headers or minted tenant authority")
		}
		if !target.NativeIdentity(owner, schemaReadDefinitions, nil).IsNil() {
			t.Fatal("fixed synthetic catalog identity getter minted a tenant incarnation")
		}
		if nativeHeaderReaderCount(target) != 1 || db.metadataMemoryBytes.Load() <= memory {
			t.Fatal("fixed catalog metadata lost its actual counted payload lifetime")
		}
		owner.Rollback()
		if nativeHeaderReaderCount(target) != 0 || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
			t.Fatal("fixed catalog header cleanup leaked count, memory or invented tenant pins")
		}
	}
	// Exact singleton identity is mandatory: its reserved name alone grants no
	// registration, fixed namespace role or native schema-read authority.
	clone := newDatabase()
	clone.Name = db.Name
	private := &table{schema: clone, Name: target.Name}
	clone.tables.Set(private.Name, private)
	owner := NewTxContext(TxCursorStability)
	defer owner.Rollback()
	if nativeHeaderFailure(func() { private.borrowTriggerDeclarations(owner) }) == nil || nativeHeaderReaderCount(private) != 0 || owner.schemaLease(clone) != nil || clone.localCatalogPins.Load() != 0 {
		t.Fatal("unregistered same-name clone borrowed the fixed catalog's authority")
	}
}
