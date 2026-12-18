/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Exercise the real startup ABI twice. Its existing-column existence check is
// after recordSchema; neither invocation changes a declaration or sets dirty.
func TestSchemaDescriptionConsecutiveNativeAutocommitNoopsDrainOriginal(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-native-noop-completion", 1)
	db := target.schema
	parent := db.catalogView()
	show := target.showColumnsSnapshot.Load()
	accepted := parent.descriptions.Load().tables[target]
	revision := db.catalog.revision.Load()
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	for attempt := 0; attempt < 2; attempt++ {
		result := nativeCreateColumn(NewTableScmer(target), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil))
		if !result.IsBool() || result.Bool() {
			t.Fatalf("existing-column native invocation %d did not return false: %v", attempt, result)
		}
		if target.schemaDescription.Load() != nil || db.catalogView() != parent || target.showColumnsSnapshot.Load() != show || parent.descriptions.Load().tables[target] != accepted || db.catalog.revision.Load() != revision {
			t.Fatal("successful unchanged ABI left an original receipt or changed its native namespace/header/revision")
		}
		if db.schemaRecoveryRequired.Load() || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
			t.Fatal("unchanged native completion lost recovery/pin/memory ownership")
		}
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

// Keep the first real no-op receipt across a nested savepoint, then complete
// the same original transaction. Read-only leases never enter this selection.
func TestSchemaDescriptionUnchangedOriginalWriteCommitAndRollback(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, outcome := range []string{"commit", "rollback"} {
			t.Run(fmt.Sprintf("%d/%s", mode, outcome), func(t *testing.T) {
				target, _ := createDurabilityTestTable(t, fmt.Sprintf("description-noop-original-%d-%s", mode, outcome), 1)
				db := target.schema
				parent := db.catalogView()
				show := target.showColumnsSnapshot.Load()
				accepted := parent.descriptions.Load().tables[target]
				revision := db.catalog.revision.Load()
				pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
				owner := NewTxContext(mode)
				defer owner.Rollback()
				if target.CreateColumn(owner, "id", "INT", nil, nil) {
					t.Fatal("real unchanged declaration unexpectedly created a column")
				}
				publication := target.schemaDescription.Load()
				lease := owner.schemaLease(db)
				if publication == nil || publication.owner.Load() != owner.transactionState || lease == nil || !lease.write || lease.dirty || len(owner.schemaWriters(true)) != 0 || len(owner.schemaWriters(false)) != 1 {
					t.Fatal("actual unchanged original write was not distinct from dirty writers")
				}
				point := owner.CreateSavepoint()
				if target.CreateColumn(owner, "payload", "TEXT", nil, nil) {
					t.Fatal("second existing declaration unexpectedly changed")
				}
				owner.RollbackToSavepoint(point)
				if target.schemaDescription.Load() != publication || publication.owner.Load() != owner.transactionState || lease.dirty {
					t.Fatal("nested no-op undo lost the first original receipt")
				}
				if outcome == "commit" {
					if err := owner.Commit(); err != nil {
						t.Fatal(err)
					}
					if owner.State != TxCommitted || publication.owner.Load() != nil {
						t.Fatal("unchanged original did not commit and release its receipt owner")
					}
				} else {
					owner.Rollback()
					if owner.State != TxAborted {
						t.Fatal("unchanged original did not roll back")
					}
				}
				if target.schemaDescription.Load() != nil || owner.schemas.leases.Load() != nil || len(owner.schemas.undo) != 0 {
					t.Fatal("terminal original retained a description, definition lease or journal")
				}
				if db.catalogView().exact[target.Name] != target || db.catalogView().descriptions.Load().tables[target] != accepted || target.showColumnsSnapshot.Load().metadata.description != show.metadata.description || db.catalog.revision.Load() != revision {
					t.Fatal("unchanged original replaced the accepted native namespace/header/revision")
				}
				if db.schemaRecoveryRequired.Load() || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
					t.Fatal("terminal original lost recovery/pin/memory baseline")
				}
				if !target.maintenanceMu.TryLock() {
					t.Fatal("terminal original retained table maintenance")
				}
				target.maintenanceMu.Unlock()
				if !db.definitionMu.TryLock() {
					t.Fatal("terminal original retained definition authority")
				}
				db.definitionMu.Unlock()
				acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			})
		}
	}
}
