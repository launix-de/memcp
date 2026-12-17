/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "time"
import "errors"
import "context"
import "testing"

func TestDefinitionReaderCancellationRetainsWriter(t *testing.T) {
	var mutex definitionMutex
	if !mutex.TryLock() {
		t.Fatal("fresh definition writer was not admitted")
	}
	defer mutex.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := &localSchemaMaintenanceWaitContext{Context: ctx, waits: make(chan struct{}, 8)}
	result := make(chan error, 1)
	go func() { result <- mutex.RLockContext(waiting) }()
	awaitLocalSchemaMaintenanceWait(t, waiting.waits)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled reader returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled definition reader still waits for the writer")
	}
	mutex.mu.Lock()
	defer mutex.mu.Unlock()
	if !mutex.writer || mutex.readers != 0 {
		t.Fatalf("cancelled reader changed ownership: writer=%v readers=%d", mutex.writer, mutex.readers)
	}
}

func TestCancelledDefinitionReaderCannotAcquireFreeLock(t *testing.T) {
	var mutex definitionMutex
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mutex.RLockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled reader returned %v", err)
	}
	if !mutex.TryLock() {
		t.Fatal("cancelled reader retained a definition lease")
	}
	mutex.Unlock()
	mutex.RLock()
	mutex.RUnlock()
	if !mutex.TryLock() {
		t.Fatal("ordinary reader did not release its definition lease")
	}
	mutex.Unlock()
}

// Exercise the real readSchema owner and its deferred cleanup as well as the
// mutex itself. Cancellation must not depend on the independent writer ending.
func TestOriginalSchemaReaderCancellationDoesNotRetireWriter(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "definition-reader-canceled-owner", false)
	db := target.schema
	writer := NewTxContext(TxACID)
	defer writer.Rollback()
	writer.writeSchema(db)
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	reader := NewTxContext(TxACID)
	base, cancel := context.WithCancel(context.Background())
	waiting := &localSchemaMaintenanceWaitContext{Context: base, waits: make(chan struct{}, 8)}
	reader.invocationContext = waiting
	done := make(chan any, 1)
	joined := false
	defer func() {
		cancel()
		if !joined {
			writer.Rollback()
			awaitDeclarationResult(t, done)
		}
		reader.Rollback()
	}()
	go func() {
		done <- schemaSourceCaught(func() { reader.readSchema(db, schemaReadDefinitions, nil, nil) })
	}()
	awaitLocalSchemaMaintenanceWait(t, waiting.waits)
	cancel()
	failure := awaitDeclarationResult(t, done)
	joined = true
	if failure != context.Canceled || reader.schemaLease(db) != nil || writer.readySchemaLease(db) == nil ||
		db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatalf("cancellation changed the original native schema owners: %v", failure)
	}
	if !reader.schemas.mu.TryLock() {
		t.Fatal("cancelled reader retained its schema mutex")
	}
	reader.schemas.mu.Unlock()
	writer.Rollback()
	fresh := NewTxContext(TxACID)
	defer fresh.Rollback()
	fresh.readSchema(db, schemaReadDefinitions, nil, nil)
	if fresh.schemaLease(db) == nil || !fresh.schemaLease(db).readLocked.Load() {
		t.Fatal("cancelled waiter prevented a later real definition reader")
	}
}

func TestCancelledDefinitionWriterCannotAcquireFreeLock(t *testing.T) {
	var mutex definitionMutex
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, versioned := range []bool{false, true} {
		if err := mutex.writeContext(ctx, versioned, false); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled writer (versioned=%t) returned %v", versioned, err)
		}
		if !mutex.TryLock() {
			t.Fatal("cancelled writer retained a definition lease")
		}
		mutex.Unlock()
	}
}

// Exercise the same wait notification as the definition tests without
// timing the race between a catalog SELECT and an independent declaration.
func TestCatalogStatementReadAdmission(t *testing.T) {
	for _, outcome := range []string{"release", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			db := &database{}
			m := &db.definitionMu
			if !m.tryWrite(false, true) {
				t.Fatal("fresh statement writer was not admitted")
			}
			reader := NewTxContext(TxCursorStability)
			defer reader.Rollback()
			reader.autoCommit = true
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			waiting := &localSchemaMaintenanceWaitContext{Context: base, waits: make(chan struct{}, 1)}
			reader.invocationContext = waiting
			done := make(chan any, 1)
			go func() {
				reader.schemas.mu.Lock()
				defer reader.schemas.mu.Unlock()
				done <- schemaSourceCaught(func() { m.acquireCatalogRead(reader, db) })
			}()
			awaitLocalSchemaMaintenanceWait(t, waiting.waits)
			if outcome == "cancel" {
				cancel()
				if failure := awaitDeclarationResult(t, done); failure != context.Canceled {
					t.Fatalf("cancelled catalog wait returned %v", failure)
				}
				if m.TryRLock() {
					t.Fatal("cancellation retired the writer")
				}
				m.Unlock()
			} else {
				m.Unlock()
				if failure := awaitDeclarationResult(t, done); failure != nil {
					t.Fatalf("catalog reader failed after release: %v", failure)
				}
				if m.TryLock() {
					t.Fatal("unversioned writer crossed the retained catalog read")
				}
				m.releaseCatalogRead()
			}
			if !m.TryLock() {
				t.Fatal("catalog wait leaked a reader")
			}
			m.Unlock()
		})
	}
}
