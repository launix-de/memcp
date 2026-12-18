/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func foreignTableRetirementRecord() catalogDecisionRecord {
	const child = "11111111-1111-4111-8111-111111111111"
	const parent = "22222222-2222-4222-8222-222222222222"
	d := catalogForeignDeclaration{ChildIdentity: child, ParentIdentity: parent, Foreign: foreignKey{Id: "FK_retired", Tbl1: "retired_child", Cols1: []string{"parent_id"}, Tbl2: "surviving_parent", Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: CASCADE}}
	return catalogDecisionRecord{Format: 34, Kind: "prepare", Database: "foreign_retirement", Incarnation: child, Transaction: child + "/1", Decision: child, Installation: child, Boot: child, Version: 1, Distributed: true, TableDrops: []catalogTableDropDeclaration{{"retired_child", child}}, NativeDeclarations: []catalogNativeDeclaration{{Operation: "foreign_drop", Foreign: &d}}}
}

func TestForeignTableRetirementRequiredDomainAndOldFences(t *testing.T) {
	record := foreignTableRetirementRecord()
	encoded := encodeCatalogDecision(&record)
	decoded, err := decodeCatalogDecision(encoded)
	if err != nil || decoded == nil || !strings.HasPrefix(encoded, catalogForeignTableRetirementJournalPrefix) || len(decoded.NativeDeclarations) != 1 || len(decoded.TableDrops) != 1 {
		t.Fatalf("V34 joint program failed: %v", err)
	}
	// This exact trusted/enabled payload has no old version's selecting fact.
	// Do not change any old reader to grant it table-cut authority.
	for version := 1; version <= 33; version++ {
		legacy := record
		legacy.Format = version
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&legacy)); err == nil {
			t.Fatalf("V%d silently accepted the new standalone authority", version)
		}
	}
	wrong := strings.Replace(encoded, catalogForeignTableRetirementJournalPrefix, catalogColumnComparisonJournalPrefix, 1)
	if _, err := decodeCatalogDecision(wrong); err == nil {
		t.Fatal("V34 was accepted under an old required prefix")
	}
	// The unchanged pre-cut foreign-only prefix retains its established V15 owner.
	record.TableDrops = nil
	record.Format = 15
	if _, err := decodeCatalogDecision(encodeCatalogDecision(&record)); err != nil {
		t.Fatalf("foreign-only rewind prefix no longer fits V15: %v", err)
	}
}

func TestForeignTableRetirementRejectsUnownedSidecarsAndPrograms(t *testing.T) {
	base := foreignTableRetirementRecord()
	for _, mutate := range []func(*catalogDecisionRecord){
		func(r *catalogDecisionRecord) { r.TableDrops = nil },
		func(r *catalogDecisionRecord) { r.NativeDeclarations = nil },
		func(r *catalogDecisionRecord) { r.NativeDeclarations[0].Operation = "foreign_add" },
		func(r *catalogDecisionRecord) { r.TableDrops[0].Identity = "33333333-3333-4333-8333-333333333333" },
		func(r *catalogDecisionRecord) { r.TableDrops[0].Name = "another_child" },
		func(r *catalogDecisionRecord) {
			r.TableDrops = append(r.TableDrops, catalogTableDropDeclaration{"surviving_parent", r.NativeDeclarations[0].Foreign.ParentIdentity})
		},
		func(r *catalogDecisionRecord) { r.Namespace = r.Decision },
	} {
		// Decode a separate copy so mutation cannot alter the next trial.
		raw, _ := json.Marshal(base)
		var trial catalogDecisionRecord
		if err := json.Unmarshal(raw, &trial); err != nil {
			t.Fatal(err)
		}
		mutate(&trial)
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&trial)); err == nil {
			t.Fatal("unowned joint program was accepted")
		}
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"unknown_authority", "column_defaults", "column_appends", "allocator_resets", "foreign_drops", "column_property_removals"} {
		payload := append([]byte(`{"`+field+`":null,`), raw[1:]...)
		if _, err := decodeCatalogDecision(catalogForeignTableRetirementJournalPrefix + base64.RawURLEncoding.EncodeToString(payload)); err == nil {
			t.Fatalf("unowned explicit field %s was ignored", field)
		}
	}
}

func TestForeignTableRetirementKeepsSourceAndOriginalParticipants(t *testing.T) {
	record := foreignTableRetirementRecord()
	record.Sources = []catalogSourceDeclaration{{Name: "retirement_source", Definition: &ProcedureDescription{Name: "retirement_source", Language: "tsql", Source: "CREATE PROCEDURE retirement_source AS SELECT 7 AS value"}}}
	record.Participants = []catalogParticipantIdentity{{record.Database, record.Incarnation}, {"foreign_retirement_rows", "33333333-3333-4333-8333-333333333333"}}
	record.AuthorityStorage = "filesystem:retirement-test"
	decoded, err := decodeCatalogDecision(encodeCatalogDecision(&record))
	if err != nil || decoded == nil || !decoded.hasRowParticipants() || len(decoded.Sources) != 1 || decoded.Sources[0].Definition.Source != record.Sources[0].Definition.Source {
		t.Fatalf("existing source/row participant owner was lost: %v", err)
	}
	for _, disabled := range []bool{false, true} {
		trial := foreignTableRetirementRecord()
		trial.NativeDeclarations[0].Foreign.Foreign.Untrusted = true
		trial.NativeDeclarations[0].Foreign.Foreign.Disabled = disabled
		decoded, err := decodeCatalogDecision(encodeCatalogDecision(&trial))
		if err != nil || decoded.NativeDeclarations[0].Foreign.Foreign.Disabled != disabled || !decoded.NativeDeclarations[0].Foreign.Foreign.Untrusted {
			t.Fatalf("exact committed FK trust/enforcement state changed: %v", err)
		}
	}
}

func foreignTableRetirementAuthorityFixture() (*TxContext, *publicCatalogChanges, *table, *table, []catalogDeclarationAmendment) {
	db := newDatabase()
	db.Name = "foreign_retirement_authority"
	child := &table{schema: db, Name: "retired_child", RuntimeIdentity: "11111111-1111-4111-8111-111111111111"}
	parent := &table{schema: db, Name: "surviving_parent", RuntimeIdentity: "22222222-2222-4222-8222-222222222222"}
	db.tables.Set(child.Name, child)
	db.tables.Set(parent.Name, parent)
	tx := &TxContext{transactionState: &transactionState{State: TxActive}}
	changes := &publicCatalogChanges{db: db, owner: tx.transactionState, leases: make(map[*table]*tableWriteLease)}
	for _, endpoint := range []*table{child, parent} {
		changes.leases[endpoint] = &tableWriteLease{owner: &endpoint.writeAdmission, transaction: tx.transactionState, declaration: true}
	}
	d := *foreignTableRetirementRecord().NativeDeclarations[0].Foreign
	programs := foreignDropPrograms(child, parent, d.Foreign)
	amendment := &catalogForeignDropAmendment{declaration: d, endpoints: [2]*table{child, parent}, programs: programs, reservations: append([]foreignKeyTrigger(nil), programs...)}
	return tx, changes, child, parent, []catalogDeclarationAmendment{{foreignDrop: amendment}}
}

func TestForeignTableRetirementRequiresExactOriginalEndpointResources(t *testing.T) {
	tx, changes, child, parent, history := foreignTableRetirementAuthorityFixture()
	if !changes.retiresForeignChildLocked(tx, child, history) {
		t.Fatal("complete committed predecessor was not admitted")
	}
	other := &TxContext{transactionState: &transactionState{State: TxActive}}
	if changes.retiresForeignChildLocked(other, child, history) || changes.retiresForeignChildLocked(tx, parent, history) {
		t.Fatal("another original T or retiring parent borrowed the child profile")
	}
	lease := changes.leases[parent]
	delete(changes.leases, parent)
	if changes.retiresForeignChildLocked(tx, child, history) {
		t.Fatal("surviving parent lease was not required")
	}
	changes.leases[parent] = lease
	copy := *history[0].foreignDrop
	copy.reservations = copy.reservations[:3]
	if changes.retiresForeignChildLocked(tx, child, []catalogDeclarationAmendment{{foreignDrop: &copy}}) {
		t.Fatal("partial four-header reservation borrowed the joint profile")
	}
	copy = *history[0].foreignDrop
	copy.addition = &catalogForeignAmendment{}
	if changes.retiresForeignChildLocked(tx, child, []catalogDeclarationAmendment{{foreignDrop: &copy}}) {
		t.Fatal("pending ADD/drop acquired committed retirement authority")
	}
	parent.RuntimeIdentity = "33333333-3333-4333-8333-333333333333"
	if changes.retiresForeignChildLocked(tx, child, history) {
		t.Fatal("replaced parent generation acquired old header authority")
	}
}

func TestForeignTableRetirementHistoryKeepsBothRewindPrefixes(t *testing.T) {
	tx, changes, child, _, prefix := foreignTableRetirementAuthorityFixture()
	cut := catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{table: child, declaration: catalogTableDropDeclaration{child.Name, child.RuntimeIdentity}}}
	history := append(append([]catalogDeclarationAmendment(nil), prefix...), cut)
	if !changes.retiresForeignChildLocked(tx, child, history) {
		t.Fatal("same original history lost its final child cut")
	}
	if actions := tx.publicNativeDeclarations(history); len(actions) != 1 || actions[0].Operation != "foreign_drop" {
		t.Fatal("surviving parent effect was pruned at the child cut")
	}
	if actions := tx.publicNativeDeclarations(history[:1]); len(actions) != 1 || actions[0].Operation != "foreign_drop" {
		t.Fatal("pre-cut savepoint lost the earlier foreign removal")
	}
	if actions := tx.publicNativeDeclarations(history[:0]); len(actions) != 0 {
		t.Fatal("pre-FK savepoint retained a foreign effect")
	}
}

func TestForeignTableRetirementDisabledPredecessorOwnsNoHeaders(t *testing.T) {
	tx, changes, child, _, history := foreignTableRetirementAuthorityFixture()
	drop := history[0].foreignDrop
	drop.declaration.Foreign.Disabled = true
	drop.declaration.Foreign.Untrusted = true
	drop.programs, drop.reservations = nil, nil
	if !changes.retiresForeignChildLocked(tx, child, history) {
		t.Fatal("disabled committed predecessor acquired fictitious four-header requirements")
	}
}
