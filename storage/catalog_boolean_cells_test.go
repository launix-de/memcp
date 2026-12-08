/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func catalogBooleanReaderFixture(t *testing.T) (*table, [][]scm.Scmer, int) {
	t.Helper()
	// Keep each top-level contract in its own real namespace/backend. Only
	// the fixture's table declarations share one original transaction.
	databaseName := "catalog-bool-reader-" + t.Name()
	dir, err := os.MkdirTemp("", "memcp-durability-regression-*")
	if err != nil {
		t.Fatal(err)
	}
	oldBasepath := Basepath
	Basepath = dir
	t.Cleanup(func() {
		databases.Remove(databaseName)
		Basepath = oldBasepath
		os.RemoveAll(dir)
	})

	Init(scm.Globalenv)
	LoadDatabases()
	CreateDatabase(databaseName, false)
	tx := NewTxContext(TxACID)
	defer func() {
		if tx.State == TxActive && !tx.decisionStarted {
			tx.Rollback()
		}
	}()
	target, _ := CreateTable(tx, databaseName, "items", Safe, false)
	target.CreateColumn(tx, "id", "INT", nil, nil)
	target.CreateColumn(tx, "payload", "TEXT", nil, nil)
	target.CreateColumn(tx, "required_id", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
	target.CreateColumn(tx, "required_text", "TEXT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Retain the original empty-table initialization on the accepted table,
	// after the fixture's complete schema transaction has released its writer.
	target.Insert([]string{"id", "payload", "required_id", "required_text"}, make([][]scm.Scmer, 0), nil, scm.NewNil(), false, nil)
	rows := catalogRowsFromTable(target)[catalogColumns]
	if len(rows) != 4 {
		t.Fatalf("expected four actual declarations, got %d", len(rows))
	}
	position := -1
	for i, field := range catalogRelations[catalogColumns].columns() {
		if field.column == "allow_null" {
			position = i
		}
	}
	if position < 0 {
		t.Fatal("actual catalog layout lacks allow_null")
	}
	seen := [2]int{}
	for _, row := range rows {
		if !row[position].IsBool() {
			t.Fatal("declaration did not produce native BOOL")
		}
		if row[position].Bool() {
			seen[1]++
		} else {
			seen[0]++
		}
	}
	if seen != [2]int{2, 2} {
		t.Fatalf("fixture is not balanced mixed nullable declarations: %v", seen)
	}
	return target, rows, position
}

func catalogBooleanReaderRequireRows(t *testing.T, schema string, got, want [][]scm.Scmer) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("row count changed: %d != %d", len(got), len(want))
	}
	fields := catalogRelations[catalogColumns].columns()
	for i := range want {
		if len(got[i]) != len(fields) {
			t.Fatal("catalog row width changed")
		}
		for j, field := range fields {
			if field.kind == catalogBool && !got[i][j].IsNil() && !got[i][j].IsBool() {
				t.Fatalf("row %d field %s retained a physical numeric tag", i, field.column)
			}
			if !bytes.Equal(catalogRaw(field.kind, got[i][j]), catalogRaw(field.kind, want[i][j])) {
				t.Fatalf("row %d field %s changed its full semantic value", i, field.column)
			}
		}
	}
	if err := validateReplicaCatalogRows(schema, catalogColumns, got); err != nil {
		t.Fatalf("genuine compressed declaration failed strict untrusted admission: %v", err)
	}
}

// Produce the historical numeric BOOL frame explicitly. The current adaptive
// writer must preserve native Bool values, so it is no longer a producer for
// this permanent-reader fixture. Construct privately before cache publication.
func catalogBooleanLegacyFloatFixture(t *testing.T, db *database, rows [][]scm.Scmer) *storageShard {
	t.Helper()
	shard := newCatalogShard(db, catalogColumns, rows)
	shard.catalogHome = catalogBackendDatabase()
	shard.catalogDurable = true
	complete := false
	defer func() {
		if !complete {
			discardUnpublishedShard(shard)
		}
	}()
	for position, name := range catalogRelationColumns(catalogColumns) {
		var column ColumnStorage
		if name == "allow_null" {
			legacy := new(StorageFloat)
			legacy.prepare()
			legacy.init(uint32(len(rows)))
			for i, row := range rows {
				if !row[position].IsBool() {
					t.Fatal("historical writer fixture requires actual Boolean declarations")
				}
				legacy.build(uint32(i), scm.NewFloat(row[position].Float()))
			}
			legacy.finish()
			column = legacy
		} else {
			column = buildColumnStorage(shard.main_count, shard.home(), true, func(emit func(uint32, scm.Scmer)) {
				for i, row := range rows {
					emit(uint32(i), row[position])
				}
			})
		}
		shard.columns[name] = column
		writer := shard.home().persistence.WriteColumn(shard.uuid.String(), name)
		column.Serialize(writer)
		finishColumnWrite(writer, true)
	}
	writeBlobManifest(shard)
	shard.catalogDurable = false
	shard.registerCachedStorage()
	complete = true
	return shard
}

func TestCatalogMixedBooleanCompressionReloadAndRawRebuild(t *testing.T) {
	target, want, _ := catalogBooleanReaderFixture(t)
	db := target.schema
	source := catalogBooleanLegacyFloatFixture(t, db, want)
	if _, ok := source.columns["allow_null"].(*StorageFloat); !ok {
		t.Fatalf("fixture did not produce the historical mixed-BOOL numeric frame: %T", source.columns["allow_null"])
	}
	for generation := 0; generation < 3; generation++ {
		_, got := catalogShardRecords(nil, source, catalogRelationColumns(catalogColumns), nil)
		catalogBooleanReaderRequireRows(t, db.Name, got, want)
		// Use the ordinary completed-copy decoder and actual producer codec fact;
		// do not manufacture a catalog version or relabel an unknown generation.
		reloaded := loadDiskShard(db, source.home(), catalogColumns, source.uuid, source.catalogVersion, true)
		_, restored := catalogShardRecords(nil, reloaded, catalogRelationColumns(catalogColumns), nil)
		catalogBooleanReaderRequireRows(t, db.Name, restored, want)
		if generation < 2 {
			before := source
			source = source.rebuild(true)
			if source == before || source.uuid == before.uuid || source.catalogVersion != before.catalogVersion {
				t.Fatal("ordinary raw rebuild did not preserve source encoding in a new generation")
			}
			if _, ok := source.columns["allow_null"].(*StorageInt); !ok {
				t.Fatalf("raw numeric BOOL successor did not exercise integer re-encoding: %T", source.columns["allow_null"])
			}
		}
	}
}

func TestCatalogCompressedBooleanCellGrammarRemainsStrict(t *testing.T) {
	target, original, position := catalogBooleanReaderFixture(t)
	cases := []struct {
		name  string
		value scm.Scmer
		valid bool
		want  bool
	}{
		{"false", scm.NewBool(false), true, false}, {"true", scm.NewBool(true), true, true},
		{"integer-zero", scm.NewInt(0), true, false}, {"integer-one", scm.NewInt(1), true, true},
		{"float-zero", scm.NewFloat(0), true, false}, {"float-one", scm.NewFloat(1), true, true},
		{"negative-integer", scm.NewInt(-1), false, false}, {"integer-two", scm.NewInt(2), false, false},
		{"negative-float", scm.NewFloat(-1), false, false}, {"float-two", scm.NewFloat(2), false, false},
		{"fraction", scm.NewFloat(0.5), false, false}, {"nan", scm.NewFloat(math.NaN()), false, false},
		{"positive-infinity", scm.NewFloat(math.Inf(1)), false, false}, {"negative-infinity", scm.NewFloat(math.Inf(-1)), false, false},
		{"string-zero", scm.NewString("0"), false, false}, {"string-one", scm.NewString("1"), false, false},
		{"string-false", scm.NewString("false"), false, false}, {"symbol-true", scm.NewSymbol("true"), false, false},
		{"list", scm.NewSlice([]scm.Scmer{scm.NewInt(1)}), false, false},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			rows := make([][]scm.Scmer, len(original))
			for i, row := range original {
				rows[i] = append([]scm.Scmer(nil), row...)
				rows[i][position] = item.value
			}
			// Normal private catalog construction and the SAME compression protocol as
			// buildDiskShard. No serialized NaN trick: native NaN stays an invalid tag,
			// while the existing StorageFloat on-disk NULL sentinel remains unchanged.
			shard := newCatalogShard(target.schema, catalogColumns, rows)
			physical := buildColumnStorage(uint32(len(rows)), shard.home(), true, func(emit func(uint32, scm.Scmer)) {
				for i, row := range rows {
					emit(uint32(i), row[position])
				}
			})
			shard.columns["allow_null"] = physical
			_, got := catalogShardRecords(nil, shard, catalogRelationColumns(catalogColumns), nil)
			if len(got) != len(rows) {
				t.Fatal("typed read lost rows")
			}
			for _, row := range got {
				value := row[position]
				if item.valid {
					if !value.IsBool() || value.Bool() != item.want {
						t.Fatalf("valid binary cell did not reconstruct exactly: %v", value)
					}
				} else if value.IsBool() || value.IsNil() {
					t.Fatalf("invalid cell was truth-coerced or made NULL: %s", item.name)
				}
			}
			err := validateReplicaCatalogRows(target.schema.Name, catalogColumns, got)
			if item.valid && err != nil {
				t.Fatalf("valid physical binary rejected: %v", err)
			}
			if !item.valid && (err == nil || !strings.Contains(err.Error(), "invalid replicated catalog cell columns.allow_null")) {
				t.Fatalf("strict BOOL admission did not reject invalid cell at its original owner: %v", err)
			}
		})
	}
	// NULL keeps its existing nullable-cell meaning, rather than becoming false.
	rows := make([][]scm.Scmer, len(original))
	for i, row := range original {
		rows[i] = append([]scm.Scmer(nil), row...)
		rows[i][position] = scm.NewNil()
	}
	shard := buildDiskShard(target.schema, catalogColumns, rows, true)
	_, got := catalogShardRecords(nil, shard, catalogRelationColumns(catalogColumns), nil)
	for _, row := range got {
		if !row[position].IsNil() {
			t.Fatal("native NULL became a boolean")
		}
	}
	if err := validateReplicaCatalogRows(target.schema.Name, catalogColumns, got); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogBooleanMainAndRawReplicaDeltaUseDistinctDomains(t *testing.T) {
	target, original, position := catalogBooleanReaderFixture(t)
	for _, value := range []scm.Scmer{scm.NewInt(0), scm.NewInt(1), scm.NewFloat(0), scm.NewFloat(1)} {
		for _, profile := range []string{"raw-main", "raw-delta", "compressed-main-raw-delta"} {
			t.Run(fmt.Sprintf("%v-%s", value, profile), func(t *testing.T) {
				rows := make([][]scm.Scmer, len(original))
				for i, row := range original {
					rows[i] = append([]scm.Scmer(nil), row...)
					rows[i][position] = value
				}
				var shard *storageShard
				if profile != "raw-main" {
					if profile == "compressed-main-raw-delta" {
						shard = buildDiskShard(target.schema, catalogColumns, original, true)
					} else {
						shard = newCatalogShard(target.schema, catalogColumns, nil)
					}
					shard.insertReplica(catalogRelationColumns(catalogColumns), rows, false, nil)
					if len(shard.deltaRows()) != len(rows) {
						t.Fatal("fixture did not use actual replica delta publication")
					}
				} else {
					shard = newCatalogShard(target.schema, catalogColumns, rows)
					if _, raw := shard.columns["allow_null"].(*StorageSCMER); !raw {
						t.Fatal("fixture is not a raw native main carrier")
					}
				}
				_, got := catalogShardRecords(nil, shard, catalogRelationColumns(catalogColumns), nil)
				first := 0
				if profile == "compressed-main-raw-delta" {
					first = len(original)
					if int(shard.main_count) != first {
						t.Fatal("fixture lost its actual compressed main extent")
					}
					catalogBooleanReaderRequireRows(t, target.schema.Name, got[:first], original)
				}
				if len(got) != len(rows)+first {
					t.Fatal("raw reader lost rows")
				}
				for _, row := range got[first:] {
					if profile == "raw-main" {
						if !row[position].IsBool() || row[position].Bool() != (value.Float() == 1) {
							t.Fatal("stored raw-main binary lost its actual native BOOL domain")
						}
					} else if row[position].IsBool() || row[position].GetTag() != value.GetTag() {
						t.Fatal("raw delta numeric cell gained BOOL interpretation")
					}
				}
				err := validateReplicaCatalogRows(target.schema.Name, catalogColumns, got)
				if profile == "raw-main" {
					if err != nil {
						t.Fatalf("stored binary main cell failed typed admission: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "invalid replicated catalog cell columns.allow_null") {
					t.Fatalf("raw delta numeric cell bypassed strict admission: %v", err)
				}
			})
		}
	}
}

func TestCatalogBooleanDomainRequiresActualNativeRelation(t *testing.T) {
	target, _, _ := catalogBooleanReaderFixture(t)
	native := systemSchemaTables[catalogColumns]
	if !catalogBooleanMainColumn(native, "allow_null") {
		t.Fatal("actual native BOOL field lost its stored scalar domain")
	}
	if catalogBooleanMainColumn(&table{Name: native.Name}, "allow_null") ||
		catalogBooleanMainColumn(target, "allow_null") ||
		catalogBooleanMainColumn(native, "typ") {
		t.Fatal("name or wrong field manufactured a native BOOL domain")
	}
}

// This real producer schedule discriminates against a compression-class gate:
// an exact raw main carrier can inherit legitimate erased BOOL tags.
func TestCatalogRawBooleanAncestryRetainsTypedNativeMeaning(t *testing.T) {
	target, before, _ := catalogBooleanReaderFixture(t)
	db := target.schema
	first := catalogBooleanLegacyFloatFixture(t, db, before)
	integer := first.rebuild(true)
	if _, ok := integer.columns["allow_null"].(*StorageInt); !ok {
		t.Fatalf("fixture did not reach actual integer BOOL successor: %T", integer.columns["allow_null"])
	}
	added, _ := CreateTable(nil, db.Name, "added_items", Safe, false)
	added.CreateColumn(nil, "id", "INT", nil, nil)
	added.CreateColumn(nil, "payload", "TEXT", nil, nil)
	added.CreateColumn(nil, "required_id", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
	added.CreateColumn(nil, "required_text", "TEXT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
	appended := catalogRowsFromTable(added)[catalogColumns]
	integer.insertReplica(catalogRelationColumns(catalogColumns), appended, false, nil)
	if len(integer.deltaRows()) != len(appended) {
		t.Fatal("actual replica append did not retain the new typed declarations")
	}
	raw := integer.rebuild(true)
	if _, ok := raw.columns["allow_null"].(*StorageSCMER); !ok {
		t.Fatalf("fixture did not reach the legitimate mixed Int/Bool exact carrier: %T", raw.columns["allow_null"])
	}
	_, got := catalogShardRecords(nil, raw, catalogRelationColumns(catalogColumns), nil)
	want := append(append([][]scm.Scmer(nil), before...), appended...)
	catalogBooleanReaderRequireRows(t, db.Name, got, want)
}
