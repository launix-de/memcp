/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

// A Done observation proves the native predicate subscribed and released its
// mutex. Each new select reports one event; it never replaces the actual context.
type localSchemaMaintenanceWaitContext struct {
	context.Context
	waits chan struct{}
}

func (ctx *localSchemaMaintenanceWaitContext) Done() <-chan struct{} {
	select {
	case ctx.waits <- struct{}{}:
	default:
	}
	return ctx.Context.Done()
}

func awaitLocalSchemaMaintenanceWait(t *testing.T, events <-chan struct{}) {
	t.Helper()
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("fresh original did not enter the actual maintenance predicate wait")
	}
}

func assertLocalSchemaWaitHasNoMOSI(t *testing.T, owner *TxContext, db *database) {
	t.Helper()
	owner.resources.mu.Lock()
	entry := owner.resources.entries[schemaMutationMOSIKey(db)]
	constructing := owner.resources.constructing
	owner.resources.mu.Unlock()
	if entry != nil || constructing != 0 || !owner.schemas.mu.TryLock() {
		t.Fatal("maintenance wait retained a partial MOSI factory or its needed schema mutex")
	}
	owner.schemas.mu.Unlock()
	if lease := owner.schemaLease(db); lease != nil && (lease.write || lease.readLocked.Load() || lease.reader.Load() != nil) {
		t.Fatal("fresh waiter retained actual definition/native rights needed by maintenance")
	}
}

func TestFreshSchemaAutocommitWaitsForReservationBeforePublication(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "fresh-schema-early-maintenance", false)
	db := target.schema
	pins := db.localCatalogPins.Load()
	first, second := db.admitLocalCatalog(true), db.admitLocalCatalog(true)
	ctx := &localSchemaMaintenanceWaitContext{Context: context.Background(), waits: make(chan struct{}, 8)}
	owners := make(chan *TxContext, 1)
	done := make(chan any, 1)
	joined := false
	defer func() {
		first.Close()
		second.Close()
		if !joined {
			awaitDeclarationResult(t, done)
		}
	}()
	go func() {
		done <- schemaSourceCaught(func() {
			schemaAutocommit(func(owner *TxContext) {
				owner.invocationContext = ctx
				owners <- owner
				CreateTable(owner, db.Name, "after_reservation", Memory, false)
			})
		})
	}()
	owner := <-owners
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	assertLocalSchemaWaitHasNoMOSI(t, owner, db)
	if !db.catalogPublicationMu.TryLock() {
		t.Fatal("early-window fixture unexpectedly held publication")
	}
	db.catalogPublicationMu.Unlock()
	explicit := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(explicit)
	// Retain the REAL native read explicitly: the refusal may precede any
	// nested read acquisition, so that acquisition cannot be our wake oracle.
	explicit.readSchema(db, schemaReadDefinitions, nil, nil)
	explicitRead := explicit.schemaLease(db)
	if explicitRead == nil || !explicitRead.readLocked.Load() || explicitRead.write ||
		explicit.schemaMutationMOSI(db) != nil || db.localCatalogPins.Load() != pins {
		t.Fatal("explicit fixture did not retain only its actual native definition read")
	}
	failure := schemaSourceCaught(func() { CreateTable(explicit, db.Name, "explicit_refused", Memory, false) })
	readSurvived := explicit.schemaLease(db) == explicitRead && explicitRead.readLocked.Load()
	explicit.Rollback()
	if !readSurvived || explicitRead.readLocked.Load() || failure == nil || !strings.Contains(fmt.Sprint(failure), "conflicts with active maintenance") || db.tables.Get("explicit_refused") != nil {
		t.Fatal("fresh waiting weakened the checked explicit-original refusal")
	}
	// The explicit reader's release can notify the shared owner. First drain
	// the waiter back into a real subscription under the still-active count.
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	first.Close()
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	assertLocalSchemaWaitHasNoMOSI(t, owner, db)
	db.definitionMu.mu.Lock()
	changed := db.definitionMu.changed
	db.definitionMu.mu.Unlock()
	first.Close() // same lease, no second decrement/notification
	db.definitionMu.mu.Lock()
	unchanged := db.definitionMu.changed == changed
	db.definitionMu.mu.Unlock()
	if !unchanged || changed == nil || db.localCatalogMaintenance.Load() != 1 || db.localCatalogPins.Load() != pins {
		t.Fatal("intermediate/repeated maintenance close lost or duplicated its predicate lifetime")
	}
	second.Close()
	failure = awaitDeclarationResult(t, done)
	joined = true
	created := db.tables.Get("after_reservation")
	if failure != nil || owner.State != TxCommitted || created == nil || db.localCatalogMaintenance.Load() != 0 || db.localCatalogPins.Load() != pins {
		t.Fatalf("fresh native original failed to resume only after final reservation: %v", failure)
	}
	created.CreateColumn(nil, "id", "INT", nil, nil)
	created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil)
	assertDeclarationEventRows(t, created, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}})
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestFreshSchemaAutocommitWaitsThroughFinalMaintenanceDefer(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "fresh-schema-final-maintenance", false)
	db := target.schema
	pins := db.localCatalogPins.Load()
	operation := db.admitLocalCatalog(true)
	native := db.acquireSchemaMOSI(nil, effectiveSchemaReplication(db), nil, true)
	defer native.Close()
	db.definitionMu.RLock()
	definitionHeld := true
	access, unchanged := db.publishSchemaMOSI(nil, native)
	if !unchanged {
		db.definitionMu.RUnlock()
		operation.Close()
		t.Fatal("fixture did not acquire the actual operation publication owner")
	}
	publicationHeld := true
	ctx := &localSchemaMaintenanceWaitContext{Context: context.Background(), waits: make(chan struct{}, 8)}
	owners := make(chan *TxContext, 1)
	done := make(chan any, 1)
	joined := false
	defer func() {
		if publicationHeld {
			access.Release()
		}
		if definitionHeld {
			db.definitionMu.RUnlock()
		}
		operation.Close()
		if !joined {
			awaitDeclarationResult(t, done)
		}
	}()
	go func() {
		done <- schemaSourceCaught(func() {
			schemaAutocommit(func(owner *TxContext) {
				owner.invocationContext = ctx
				owners <- owner
				CreateTable(owner, db.Name, "after_final_defer", Memory, false)
			})
		})
	}()
	owner := <-owners
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	assertLocalSchemaWaitHasNoMOSI(t, owner, db)
	access.Release()
	publicationHeld = false
	db.definitionMu.RUnlock()
	definitionHeld = false
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	assertLocalSchemaWaitHasNoMOSI(t, owner, db)
	select {
	case failure := <-done:
		joined = true
		t.Fatalf("publication-only wake passed an outstanding maintenance reservation: %v", failure)
	default:
	}
	operation.Close()
	failure := awaitDeclarationResult(t, done)
	joined = true
	if failure != nil || owner.State != TxCommitted || db.tables.Get("after_final_defer") == nil || db.localCatalogPins.Load() != pins || db.localCatalogMaintenance.Load() != 0 {
		t.Fatalf("final maintenance decrement did not resume the fresh actual original: %v", failure)
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestFreshSchemaAutocommitMaintenanceWaitCancelsCleanly(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "fresh-schema-canceled-maintenance", false)
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	operation := db.admitLocalCatalog(true)
	baseContext, cancel := context.WithCancel(context.Background())
	ctx := &localSchemaMaintenanceWaitContext{Context: baseContext, waits: make(chan struct{}, 8)}
	owners := make(chan *TxContext, 1)
	done := make(chan any, 1)
	joined := false
	defer func() {
		cancel()
		operation.Close()
		if !joined {
			awaitDeclarationResult(t, done)
		}
	}()
	go func() {
		done <- schemaSourceCaught(func() {
			schemaAutocommit(func(owner *TxContext) {
				owner.invocationContext = ctx
				owners <- owner
				CreateTable(owner, db.Name, "canceled_table", Memory, false)
			})
		})
	}()
	owner := <-owners
	awaitLocalSchemaMaintenanceWait(t, ctx.waits)
	assertLocalSchemaWaitHasNoMOSI(t, owner, db)
	cancel()
	failure := awaitDeclarationResult(t, done)
	joined = true
	if failure != context.Canceled || owner.State != TxAborted || owner.schemaMutationMOSI(db) != nil || owner.schemaLease(db) != nil ||
		db.tables.Get("canceled_table") != nil || db.localCatalogPins.Load() != pins || db.localCatalogMaintenance.Load() != 1 || db.metadataMemoryBytes.Load() != memory {
		t.Fatalf("canceled fresh wait retained authority or crossed reservation: %v", failure)
	}
	operation.Close()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestFreshSchemaAutocommitResamplesDecisionAndReplacementAfterWake(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			target, _ := schemaMOSIFixture(t, fmt.Sprintf("fresh-schema-wake-state-%t", replace), false)
			db := target.schema
			pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
			operation := db.admitLocalCatalog(true)
			resume := make(chan struct{})
			ctx := &localSchemaRetryGateContext{Context: context.Background(), entered: make(chan struct{}), resume: resume}
			owners := make(chan *TxContext, 1)
			done := make(chan any, 1)
			resumed, joined := false, false
			defer func() {
				operation.Close()
				if !resumed {
					close(resume)
				}
				if !joined {
					awaitDeclarationResult(t, done)
				}
			}()
			go func() {
				done <- schemaSourceCaught(func() {
					schemaAutocommit(func(owner *TxContext) {
						owner.invocationContext = ctx
						owners <- owner
						CreateTable(owner, db.Name, "must_not_retarget", Memory, false)
					})
				})
			}()
			owner := <-owners
			select {
			case <-ctx.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("fixture did not enter the actual maintenance wait")
			}
			assertLocalSchemaWaitHasNoMOSI(t, owner, db)
			operation.Close() // wake subscription; the context gate delays retry
			if replace {
				if !DropDatabase(db.Name, false) || !CreateDatabase(db.Name, false) || databases.Get(db.Name) == db {
					t.Fatal("actual database replacement did not create a new generation")
				}
			} else {
				owner.Rollback() // real terminal decision; no state field forged
			}
			close(resume)
			resumed = true
			failure := awaitDeclarationResult(t, done)
			joined = true
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual installed original native owner") || owner.State != TxAborted ||
				owner.schemaMutationMOSI(db) != nil || db.localCatalogPins.Load() != pins || db.localCatalogMaintenance.Load() != 0 {
				t.Fatalf("fresh retry reused stale decision/namespace observation: %v", failure)
			}
			if current := databases.Get(db.Name); current == nil || current.tables.Get("must_not_retarget") != nil {
				t.Fatal("stale original created a table in a replacement database")
			}
			if !replace {
				if db.metadataMemoryBytes.Load() != memory {
					t.Fatal("terminal wake retry retained source/metadata charge")
				}
				retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
			}
		})
	}
}
