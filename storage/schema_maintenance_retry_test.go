/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Stop the ACTUAL native wait after schemas.mu is released but before select
// resumes on its sibling. No production hook, artificial transaction state or
// native permission is installed. Other context observers never join this gate.
type localSchemaRetryGateContext struct {
	context.Context
	first   atomic.Bool
	entered chan struct{}
	resume  <-chan struct{}
}

func (ctx *localSchemaRetryGateContext) Done() <-chan struct{} {
	if ctx.first.CompareAndSwap(false, true) {
		close(ctx.entered)
		<-ctx.resume
	}
	return ctx.Context.Done()
}

func TestLocalSchemaRetryRevalidatesCompletedOriginalAfterSibling(t *testing.T) {
	for _, retainedDefinition := range []bool{false, true} {
		t.Run(fmt.Sprint(retainedDefinition), func(t *testing.T) {
			target, _ := schemaMOSIFixture(t, fmt.Sprintf("local-schema-terminal-retry-%t", retainedDefinition), false)
			db := target.schema
			pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
			owner := NewTxContext(TxACID)
			if retainedDefinition {
				owner.readSchema(db, schemaReadDefinitions, nil, nil)
				if owner.schemaLease(db) == nil || !owner.schemaLease(db).readLocked.Load() {
					t.Fatal("fixture did not retain the actual original definition read")
				}
			}
			resume := make(chan struct{})
			ctx := &localSchemaRetryGateContext{Context: context.Background(), entered: make(chan struct{}), resume: resume}
			owner.invocationContext = ctx
			standaloneDone, schemaDone := make(chan any, 1), make(chan any, 1)
			standaloneStarted, schemaStarted, standaloneJoined, schemaJoined := false, false, false, false
			locked, resumed := false, false
			defer func() {
				if locked {
					databases.namespaceMu.Unlock()
				}
				if !resumed {
					close(resume)
				}
				if standaloneStarted && !standaloneJoined {
					awaitDeclarationResult(t, standaloneDone)
				}
				if schemaStarted && !schemaJoined {
					awaitDeclarationResult(t, schemaDone)
				}
				owner.invocationContext = nil
				rollbackStatementAdmissionTransaction(owner)
			}()
			databases.namespaceMu.Lock()
			locked = true
			standaloneStarted = true
			go func() { standaloneDone <- schemaSourceCaught(func() { owner.admitStandaloneMutation(db) }) }()
			if !awaitDeclarationSetup(func() bool {
				owner.resources.mu.Lock()
				entry := owner.resources.entries["native-standalone-mutation/"+db.Name]
				owner.resources.mu.Unlock()
				if entry == nil {
					return false
				}
				select {
				case <-entry.done:
					return false
				default:
					return true
				}
			}) {
				t.Fatal("fixture did not prepare a real pending standalone resource")
			}
			schemaStarted = true
			go func() { schemaDone <- schemaSourceCaught(func() { owner.retainSchemaMutationMOSI(db) }) }()
			select {
			case <-ctx.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("schema owner did not enter its actual sibling wait")
			}
			if !owner.schemas.mu.TryLock() {
				t.Fatal("sibling resolution held the schema mutex")
			}
			owner.schemas.mu.Unlock()
			// The sibling's original schema->namespace admission does not need
			// definitionMu: it must complete even while that real R is retained.
			databases.namespaceMu.Unlock()
			locked = false
			first := awaitDeclarationResult(t, standaloneDone)
			standaloneJoined = true
			if first != nil {
				t.Fatalf("resolvable original standalone factory failed: %v", first)
			}
			if retainedDefinition && !owner.schemaLease(db).readLocked.Load() {
				t.Fatal("wait path discarded the actual original definition proof")
			}
			owner.resources.mu.Lock()
			constructing := owner.resources.constructing
			owner.resources.mu.Unlock()
			if constructing != 0 {
				t.Fatal("completed sibling retained an artificial constructor reservation")
			}
			// This is an actual terminal decision after sibling completion and
			// before the native wait resumes. No Tx state field is forged.
			owner.Rollback()
			if owner.State != TxAborted || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
				t.Fatal("actual original rollback failed to retire the completed sibling")
			}
			close(resume)
			resumed = true
			failure := awaitDeclarationResult(t, schemaDone)
			schemaJoined = true
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual installed original native owner") ||
				owner.schemaMutationMOSI(db) != nil || owner.schemaLease(db) != nil || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
				t.Fatalf("native retry reused completed original authority or leaked a prefix: %v", failure)
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}
