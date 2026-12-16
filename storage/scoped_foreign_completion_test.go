/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Acquire/reporting is deliberately used: lifecycle callback body failures are
// best-effort-caught by the existing dispatcher, but this real event setup
// failure propagates through scope.close after physical disposal has completed.
func TestScopedForeignCompletedDisposalReleasesPinOnLifecycleReportingFailure(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_terminal_report")
	scope := scopedCheckpointScope(t)
	baseline := anchor.schema.localCatalogPins.Load()
	scopedForeignCreate(anchor.schema, scope, ".terminal_report", nil, scm.NewNil())
	child := anchor.schema.tables.Get(".terminal_report")
	lifetime := child.scopedForeignLifetime.Load()
	if lifetime == nil || anchor.schema.localCatalogPins.Load() != baseline+1 {
		t.Fatal("actual returned child did not retain its native lifetime pin")
	}
	child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("before-retirement")}}, nil, scm.NewNil(), false, nil)
	assertScopedCheckpointRows(t, child, []scopedCheckpointRow{{1, "before-retirement"}})
	beforeSchema := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	beforeWrites := observed.calls.Load()
	reports, bodies := 0, 0
	callbackSawPin, callbackSawRetirement, callbackSawDrainedRights := false, false, false
	const reportFailure = "actual completed scoped disposal reporting failure"
	child.AddTrigger(TriggerDescription{Name: "native-scoped-terminal-report", Timing: AfterDropTable, IsSystem: true,
		Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { bodies++; return scm.NewNil() }),
		Acquire: func(*TxContext) bool {
			reports++
			callbackSawPin = child.scopedForeignLifetime.Load() == lifetime && anchor.schema.localCatalogPins.Load() == baseline+1
			callbackSawRetirement = anchor.schema.tables.Get(child.Name) == nil && len(child.Foreign) == 0 && len(anchor.Foreign) == 0
			for _, endpoint := range []*table{anchor, child} {
				for _, trigger := range endpoint.Triggers {
					if trigger.scopedForeignLifetime == lifetime {
						callbackSawRetirement = false
					}
				}
			}
			definition := anchor.schema.definitionMu.TryLock()
			if definition {
				anchor.schema.definitionMu.Unlock()
			}
			publication := anchor.schema.schemalock.TryLock()
			if publication {
				anchor.schema.schemalock.Unlock()
			}
			persistence := anchor.schema.persistenceLifecycle.TryLock()
			if persistence {
				anchor.schema.persistenceLifecycle.Unlock()
			}
			maintenance := child.maintenanceMu.TryLock()
			if maintenance {
				child.maintenanceMu.Unlock()
			}
			parentDDL := anchor.ddlMu.TryLock()
			if parentDDL {
				anchor.ddlMu.Unlock()
			}
			childDDL := child.ddlMu.TryLock()
			if childDDL {
				child.ddlMu.Unlock()
			}
			callbackSawDrainedRights = definition && publication && persistence && maintenance && parentDDL && childDDL
			panic(reportFailure)
		}})

	failure := schemaSourceCaught(scope.close)
	if nativeFailureOriginalValue(failure) != reportFailure || reports != 1 || bodies != 0 || !callbackSawPin || !callbackSawRetirement || !callbackSawDrainedRights {
		t.Fatalf("control did not reach actual post-disposal reporting: failure=%v reports=%d bodies=%d pin=%t retired=%t drained=%t", failure, reports, bodies, callbackSawPin, callbackSawRetirement, callbackSawDrainedRights)
	}
	if anchor.schema.localCatalogPins.Load() != baseline || child.scopedForeignLifetime.Load() != nil {
		t.Fatal("actual completed generation leaked its pin across lifecycle reporting failure")
	}
	if !scope.owns(child) {
		t.Fatal("failed reporting did not preserve the real scope entry for its ordinary retry")
	}
	if observed.calls.Load() != beforeWrites || !bytes.Equal(beforeSchema, anchor.schema.persistence.ReadSchema()) {
		t.Fatal("runtime retirement/reporting failure changed durable parent declarations")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})

	// The existing retry clears the already-absent exact generation. It does
	// not assert any general callback replay guarantee or rerun native disposal.
	scope.close()
	if scope.owns(child) || len(scope.tables) != 0 || reports != 1 || bodies != 0 || len(anchor.Foreign) != 0 || len(child.Foreign) != 0 || anchor.schema.tables.Get(child.Name) != nil {
		t.Fatal("same-scope retry retained the retired identity or replayed its reporting")
	}
	for _, endpoint := range []*table{anchor, child} {
		for _, trigger := range endpoint.Triggers {
			if trigger.scopedForeignLifetime == lifetime {
				t.Fatal("retirement retained an actual scoped FK program")
			}
		}
	}
	databases.namespaceMu.Lock()
	release, modeFailure := acquireModePublicationLocked(map[string]bool{anchor.schema.Name: true})
	if release != nil {
		release()
	}
	databases.namespaceMu.Unlock()
	if modeFailure != nil || anchor.schema.localCatalogPins.Load() != baseline {
		t.Fatalf("completed reporting failure still blocks the actual mode owner: %v", modeFailure)
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}
