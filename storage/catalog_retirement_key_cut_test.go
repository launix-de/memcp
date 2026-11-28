/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"strings"
	"testing"
)

func retirementKeyCutFixture() (*TxContext, *table, catalogDeclarationAmendment, catalogDeclarationAmendment) {
	const id = "11111111-1111-4111-8111-111111111111"
	target := &table{Name: "retired_rows", RuntimeIdentity: id}
	key := uniqueKey{Id: "PRIMARY", Cols: []string{"id"}}
	removal := catalogDeclarationAmendment{publicKey: &catalogPublicKeyAmendment{operation: "drop", table: target, declaration: catalogKeyDeclaration{target.Name, id, key}}}
	cut := catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{table: target, declaration: catalogTableDropDeclaration{target.Name, id}}}
	return &TxContext{transactionState: &transactionState{}}, target, removal, cut
}

func TestRetirementOnlyKeyCutUsesSuppliedHistoryAndKeepsPrefix(t *testing.T) {
	tx, target, removal, cut := retirementKeyCutFixture()
	if !removal.retiresKeyWithTable(target) {
		t.Fatal("exact predecessor DROP was not recognized")
	}
	history := []catalogDeclarationAmendment{removal, cut}
	if actions := tx.publicNativeDeclarations(history); len(actions) != 0 {
		t.Fatal("dead key DROP entered final publication/replay")
	}
	actions := tx.publicNativeDeclarations(history[:1])
	if len(actions) != 1 || actions[0].Operation != "key_drop" || actions[0].Key.Identity != target.RuntimeIdentity {
		t.Fatal("savepoint prefix did not revive original key retirement")
	}
	if history[0].publicKey != removal.publicKey || history[1].tableDrop != cut.tableDrop {
		t.Fatal("liveness cut mutated original undo history")
	}
}

func TestRetirementKeyCutKeepsMixedDropAddNamespaceProgram(t *testing.T) {
	tx, target, removal, cut := retirementKeyCutFixture()
	addition := *removal.publicKey
	addition.operation = "add"
	actions := tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal, {publicKey: &addition}, cut})
	if len(actions) != 2 || actions[0].Operation != "key_drop" || actions[1].Operation != "key_add" {
		t.Fatal("partial cut broke an existing ordered replacement")
	}
	other := &table{Name: target.Name, RuntimeIdentity: target.RuntimeIdentity}
	if removal.retiresKeyWithTable(other) {
		t.Fatal("copied-identity replacement borrowed retirement authority")
	}
}

func TestRetirementKeyCutRetainsSurvivingEndpointActions(t *testing.T) {
	tx, target, removal, cut := retirementKeyCutFixture()
	other := &table{Name: "surviving_rows", RuntimeIdentity: "22222222-2222-4222-8222-222222222222"}
	drop := catalogDeclarationAmendment{publicKey: &catalogPublicKeyAmendment{operation: "drop", table: other, declaration: catalogKeyDeclaration{other.Name, other.RuntimeIdentity, uniqueKey{Id: "PK_other", Cols: []string{"id"}}}}}
	actions := tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal, drop, cut})
	if len(actions) != 1 || actions[0].Operation != "key_drop" || actions[0].Key.Table != other.Name || actions[0].Key.Identity == target.RuntimeIdentity {
		t.Fatal("table cut erased a surviving endpoint's ordered action")
	}
}

func TestRetirementOnlyIndexCutRetainsOriginalIndexPrefix(t *testing.T) {
	tx, target, removal, cut := retirementKeyCutFixture()
	index := catalogIndexDeclaration{target.Name, target.RuntimeIdentity, logicalIndexDeclaration{Name: "IX_id", Columns: []string{"id"}}}
	removal.publicKey.index = &index
	removal.publicKey.declaration.Key.Id = "IX_id"
	if actions := tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal, cut}); len(actions) != 0 {
		t.Fatal("dead index DROP forced a new final domain")
	}
	if actions := tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal}); len(actions) != 1 || actions[0].Operation != "index_drop" {
		t.Fatal("index prefix lost its typed action")
	}
}

func TestRetirementOnlyKeyProfileRejectsOtherAuthority(t *testing.T) {
	_, target, removal, _ := retirementKeyCutFixture()
	for _, trial := range []catalogDeclarationAmendment{
		{publicKey: &catalogPublicKeyAmendment{operation: "add", table: target, declaration: removal.publicKey.declaration}},
		{publicKey: &catalogPublicKeyAmendment{operation: "drop", table: &table{Name: target.Name, RuntimeIdentity: target.RuntimeIdentity}, declaration: removal.publicKey.declaration}},
		{publicKey: &catalogPublicKeyAmendment{operation: "drop", table: target, declaration: catalogKeyDeclaration{target.Name, "22222222-2222-4222-8222-222222222222", removal.publicKey.declaration.Key}}},
		{publicKey: removal.publicKey, foreignDrop: &catalogForeignDropAmendment{}},
		{publicKey: removal.publicKey, checkDrop: &catalogCheckDropAmendment{}},
		{publicKey: removal.publicKey, statementTrigger: &catalogStatementTriggerAmendment{}},
		{publicKey: removal.publicKey, column: &catalogStoredColumnAmendment{}},
	} {
		if trial.retiresKeyWithTable(target) {
			t.Fatal("retirement-only profile admitted other endpoint/effect authority")
		}
	}
}

func TestRetirementKeyCutFitsUnchangedV9AndDoesNotWidenLegacyReaders(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	tx, target, removal, cut := retirementKeyCutFixture()
	record := catalogDecisionRecord{Format: 9, Kind: "prepare", Database: "retirement_state", Incarnation: id, Transaction: id + "/1", Decision: id, Installation: id, Boot: id, Version: 1, Distributed: true,
		TableDrops: []catalogTableDropDeclaration{{target.Name, target.RuntimeIdentity}}, NativeDeclarations: tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal, cut})}
	wire := encodeCatalogDecision(&record)
	if decoded, err := decodeCatalogDecision(wire); err != nil || decoded == nil || !strings.HasPrefix(wire, catalogTableDropJournalPrefix) || len(decoded.NativeDeclarations) != 0 || len(decoded.TableDrops) != 1 {
		t.Fatalf("existing V9 retirement domain rejected canonical payload: %v", err)
	}
	raw := tx.publicNativeDeclarations([]catalogDeclarationAmendment{removal})
	for _, version := range []int{9, 15, 23} {
		trial := record
		trial.Format = version
		trial.NativeDeclarations = raw
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&trial)); err == nil {
			t.Fatalf("legacy V%d silently acquired unowned mixed retirement authority", version)
		}
	}
	// Rewinding the table cut restores the ordinary already-supported V15 program.
	record.Format = 15
	record.TableDrops = nil
	record.NativeDeclarations = raw
	if _, err := decodeCatalogDecision(encodeCatalogDecision(&record)); err != nil {
		t.Fatalf("existing key-only domain changed: %v", err)
	}
}
