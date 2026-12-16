/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

func compatibilityAddress(version, incarnation, identity, hint string) scm.Scmer {
	return scm.NewSlice([]scm.Scmer{scm.NewString(version), scm.NewString(incarnation), scm.NewString(identity), scm.NewString(hint)})
}

func compatibilityResolve(t *testing.T, schema string, address scm.Scmer, tx *TxContext) *table {
	t.Helper()
	return TableFromScmer(callBuiltin(t, "table", scm.NewString(schema), scm.NewBool(false), address, scm.NewBool(false), txContextScmer(tx)))
}

// A v1 hint may name a different installed table after an old writer's rename.
// UUID selection must not follow that spelling, and v2 must keep binding its key.
func TestNativeAddressVersionsKeepDistinctGenerationAndPhysicalContracts(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "address-version-contracts", 2)
	db := target.schema
	other, _ := CreateTable(nil, db.Name, "old_name", Safe, false)
	other.CreateColumn(nil, "id", "INT", nil, nil)
	other.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}}, nil, scm.NewNil(), false, nil)
	legacy := compatibilityAddress("native-table-v1", db.incarnationID(), target.RuntimeIdentity, other.Name)
	physical := compatibilityAddress("native-table-v2", db.incarnationID(), target.RuntimeIdentity, target.Name)
	wrongKey := compatibilityAddress("native-table-v2", db.incarnationID(), target.RuntimeIdentity, other.Name)
	for _, address := range []scm.Scmer{legacy, physical} {
		if compatibilityResolve(t, db.Name, address, nil) != target || !nativeTableAddressVisible(db.Name, address, nil) {
			t.Fatal("address did not resolve its installed generation")
		}
		assertSchemaCompositionRows(t, compatibilityResolve(t, db.Name, address, nil), nil, []string{"id", "payload"}, [][]scm.Scmer{
			{scm.NewInt(1), scm.NewString("row-00000001")}, {scm.NewInt(2), scm.NewString("row-00000002")},
		})
	}
	if nativeTableAddressVisible(db.Name, wrongKey, nil) {
		t.Fatal("physical-key mismatch was applicable")
	}
	requirePanic(t, func() { compatibilityResolve(t, db.Name, wrongKey, nil) })
	for _, version := range []string{"native-table-v1", "native-table-v2"} {
		wrongDatabase := compatibilityAddress(version, uuid.NewString(), target.RuntimeIdentity, target.Name)
		if nativeTableAddressVisible(db.Name, wrongDatabase, nil) {
			t.Fatal("database incarnation mismatch was applicable")
		}
		requirePanic(t, func() { compatibilityResolve(t, db.Name, wrongDatabase, nil) })
	}
	DropTable(nil, db.Name, target.Name, false)
	replacement, _ := CreateTable(nil, db.Name, target.Name, Safe, false)
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	replacement.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(77)}}, nil, scm.NewNil(), false, nil)
	for _, address := range []scm.Scmer{legacy, physical} {
		if nativeTableAddressVisible(db.Name, address, nil) {
			t.Fatal("same-name successor accepted a retired UUID")
		}
		requirePanic(t, func() { compatibilityResolve(t, db.Name, address, nil) })
	}
	assertSchemaCompositionRows(t, other, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}})
	assertSchemaCompositionRows(t, replacement, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(77)}})
}

func TestLegacyAddressKeepsOriginalVisibilityAcrossDropAndRewind(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "address-original-visibility", 1)
	db := target.schema
	for _, version := range []string{"native-table-v1", "native-table-v2"} {
		t.Run(version, func(t *testing.T) {
			tx := schemaRetirementOriginal(t, TxACID)
			point := tx.CreateSavepoint()
			DropTable(tx, db.Name, target.Name, false)
			address := compatibilityAddress(version, db.incarnationID(), target.RuntimeIdentity, target.Name)
			if nativeTableAddressVisible(db.Name, address, tx) {
				t.Fatal("retired generation became applicable to its dropping original")
			}
			requirePanic(t, func() { compatibilityResolve(t, db.Name, address, tx) })
			if db.tables.Get(target.Name) != nil || !tx.ownsSchemaRetirement(target, target.Name, nil) {
				t.Fatal("refused lookup resurrected an original-owned retirement")
			}
			tx.RollbackToSavepoint(point)
			if compatibilityResolve(t, db.Name, address, tx) != target || !nativeTableAddressVisible(db.Name, address, tx) {
				t.Fatal("rewind did not restore the actual generation")
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			tx.Rollback()
		})
	}
	owner := schemaRetirementOriginal(t, TxACID)
	private, _ := CreateTable(owner, db.Name, "private", Safe, false)
	private.CreateColumn(owner, "id", "INT", nil, nil)
	private.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(3)}}, nil, scm.NewNil(), false, nil, owner)
	for _, version := range []string{"native-table-v1", "native-table-v2"} {
		address := compatibilityAddress(version, db.incarnationID(), private.RuntimeIdentity, private.Name)
		if !nativeTableAddressVisible(db.Name, address, owner) || nativeTableAddressVisible(db.Name, address, nil) {
			t.Fatal("versioned address changed actual private ownership visibility")
		}
		if compatibilityResolve(t, db.Name, address, owner) != private {
			t.Fatal("actual original could not resolve its private generation")
		}
	}
	owner.Rollback()
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestLegacyAddressStaticDependenciesAndNativeSelfRecipeKeepGeneration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "address-static-legacy", 1)
	db := target.schema
	legacy := compatibilityAddress("native-table-v1", db.incarnationID(), target.RuntimeIdentity, "before_rename")
	proc := &scm.Proc{En: &scm.Globalenv}
	quoted := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), legacy})
	call := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(db.Name), scm.NewBool(false), quoted, scm.NewBool(false), scm.NewSymbol("tx")})
	ref, ok := (computeSources{}).scanTableReference(call)
	if !ok || ref.resolve(nil) != target {
		t.Fatal("static v1 dependency followed its obsolete name hint")
	}
	info := scanJoinInfo{schema: ref.schema, table: ref.table, incarnation: ref.incarnation, identity: ref.identity, addressVersion: ref.addressVersion}
	if info.sourceRef().resolve(nil) != target || !target.readNativeGeneratedSelfTarget(call, proc) {
		t.Fatal("restored native recipe lost the original UUID generation")
	}
	// Historical missing coordinates are native recipe DATA, never an address
	// accepted by the table constructor or applicability reader.
	empty := compatibilityAddress("native-table-v1", "", "", target.Name)
	emptyCall := append([]scm.Scmer(nil), call.Slice()...)
	emptyCall[3] = scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), empty})
	if !target.readNativeGeneratedSelfTarget(scm.NewSlice(emptyCall), proc) {
		t.Fatal("the attested legacy self recipe was not readable")
	}
	requirePanic(t, func() { nativeTableAddressVisible(db.Name, empty, nil) })
	for _, invalid := range []scm.Scmer{
		compatibilityAddress("native-table-v1", db.incarnationID(), uuid.NewString(), target.Name),
		compatibilityAddress("native-table-v1", uuid.NewString(), target.RuntimeIdentity, target.Name),
		compatibilityAddress("native-table-v2", db.incarnationID(), target.RuntimeIdentity, "before_rename"),
		compatibilityAddress("native-table-v2", "", "", target.Name),
	} {
		bad := append([]scm.Scmer(nil), call.Slice()...)
		bad[3] = scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), invalid})
		if target.readNativeGeneratedSelfTarget(scm.NewSlice(bad), proc) {
			t.Fatal("foreign or incomplete new address was recognized as native self")
		}
	}
}

func TestLegacyAddressCacheSelectionStillRequiresItsActualRegisteredOwner(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "address-cache-selection", 1)
	db := public.schema
	cache, made := CreateTable(nil, db.Name, ".versioned-cache", Cache, true)
	if !made {
		t.Fatal("actual cache constructor did not create its independent owner")
	}
	// Hidden runtime construction does not publish the UUID directory. Use an
	// actual ordinary namespace publication, just as the old v1 reader required.
	CreateTable(nil, db.Name, "directory_publication", Safe, false)
	legacy := compatibilityAddress("native-table-v1", db.incarnationID(), cache.RuntimeIdentity, public.Name)
	current := compatibilityAddress("native-table-v2", db.incarnationID(), cache.RuntimeIdentity, cache.Name)
	if db.sharedRuntimeCache(legacy, nil) != cache || db.sharedRuntimeCache(current, nil) != cache {
		t.Fatal("address version changed the registered cache generation")
	}
	for _, version := range []string{"native-table-v1", "native-table-v2"} {
		address := compatibilityAddress(version, db.incarnationID(), public.RuntimeIdentity, cache.Name)
		if db.sharedRuntimeCache(address, nil) != nil {
			t.Fatal("a user generation borrowed cache authority from a name hint")
		}
	}
	assertSchemaCompositionRows(t, public, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestNativeAddressSerializationRestoresBothVersionsWithoutRetargeting(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "address-serialization", 1)
	legacy := compatibilityAddress("native-table-v1", target.schema.incarnationID(), target.RuntimeIdentity, "before_rename")
	for _, expression := range []scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(target.schema.Name), scm.NewBool(false), scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), legacy}), scm.NewBool(false)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(target.schema.Name), scm.NewBool(false), target.nativeAddressExpression(), scm.NewBool(false)}),
	} {
		upgraded := upgradePersistedTableCalls(expression)
		if TableFromScmer(scm.Eval(upgraded, &scm.Globalenv)) != target {
			t.Fatal("persisted constructor restoration changed its generation")
		}
	}
	encoded, err := target.Serialize(nil)
	if err != nil || TableFromScmer(scm.Eval(encoded, &scm.Globalenv)) != target ||
		TableFromScmer(scm.Eval(scm.Read(t.Name(), target.String(), true), &scm.Globalenv)) != target {
		t.Fatal("current native serializer did not restore its generation", err)
	}
	address := target.nativeAddress(nil)
	if address.Slice()[0].String() != "native-table-v2" {
		t.Fatal("new native address did not identify its physical-key format")
	}
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

// The normal suite proves the reader against a persisted real generation. The
// optional fixture below additionally consumes bytes produced by exact old code.
func TestLegacyNativeAddressSurvivesActualCatalogReload(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "address-legacy-reload", 2)
	db := target.schema
	legacy := compatibilityAddress("native-table-v1", db.incarnationID(), target.RuntimeIdentity, "before_rename")
	db.save(nil, nil)
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	loaded := compatibilityResolve(t, db.Name, legacy, nil)
	if loaded.RuntimeIdentity != target.RuntimeIdentity || loaded.Name != target.Name {
		t.Fatal("catalog reload lost the v1 generation")
	}
	assertSchemaCompositionRows(t, loaded, nil, []string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001")}, {scm.NewInt(2), scm.NewString("row-00000002")},
	})
}

func TestNativeAddressReadsActualPredecessorRenameFixture(t *testing.T) {
	root := os.Getenv("MEMCP_NATIVE_ADDRESS_FIXTURE")
	if root == "" {
		t.Skip("requires the separately executed exact-predecessor writer protocol")
	}
	var fixture struct {
		Schema  string   `json:"schema"`
		Address []string `json:"address"`
	}
	encoded, err := os.ReadFile(root + "/native-address-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Address) != 4 || fixture.Address[0] != "native-table-v1" || fixture.Address[3] != "before_rename" {
		t.Fatal("not a predecessor rename-before-upgrade fixture")
	}
	oldBasepath := Basepath
	Basepath = root
	defer func() { Basepath = oldBasepath; databases.Remove(fixture.Schema) }()
	Init(scm.Globalenv)
	LoadDatabases()
	parts := make([]scm.Scmer, len(fixture.Address))
	for i, value := range fixture.Address {
		parts[i] = scm.NewString(value)
	}
	address := scm.NewSlice(parts)
	loaded := compatibilityResolve(t, fixture.Schema, address, nil)
	defer loaded.schema.closeTransactionLog()
	if loaded.Name != "after_rename" || loaded.RuntimeIdentity != fixture.Address[2] || loaded.schema.incarnationID() != fixture.Address[1] {
		t.Fatal("old writer's renamed generation was not preserved")
	}
	assertSchemaCompositionRows(t, loaded, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("old-first")}, {scm.NewInt(2), scm.NewNil()}})
	other, _ := CreateTable(nil, fixture.Schema, "before_rename", Safe, false)
	other.CreateColumn(nil, "id", "INT", nil, nil)
	other.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}}, nil, scm.NewNil(), false, nil)
	if compatibilityResolve(t, fixture.Schema, address, nil) != loaded {
		t.Fatal("v1 hint retargeted the old writer's table")
	}
	DropTable(nil, fixture.Schema, loaded.Name, false)
	replacement, _ := CreateTable(nil, fixture.Schema, loaded.Name, Safe, false)
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	replacement.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(77)}}, nil, scm.NewNil(), false, nil)
	requirePanic(t, func() { compatibilityResolve(t, fixture.Schema, address, nil) })
	assertSchemaCompositionRows(t, other, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}})
	assertSchemaCompositionRows(t, replacement, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(77)}})
}
