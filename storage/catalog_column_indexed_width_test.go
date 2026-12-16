/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"
import "context"
import "strings"
import "fmt"
import "github.com/launix-de/memcp/scm"

func TestIndexedWidthDeclarationContract(t *testing.T) {
	for _, typ := range []string{"VARCHAR", "NVARCHAR", "VARBINARY"} {
		before := storedColumnType{Type: typ, Dimensions: []int{8}, Nullable: true, Collation: "bin"}
		for _, width := range []int{16, -1} {
			after := before
			after.Dimensions = []int{width}
			if !after.indexedWidthWidening(before) {
				t.Errorf("%s width 8 -> %d did not preserve the key contract", typ, width)
			}
		}
		for _, change := range []struct {
			name string
			edit func(*storedColumnType)
		}{
			{"nullability", func(d *storedColumnType) { d.Nullable = false }},
			{"comparison", func(d *storedColumnType) { d.Collation = "utf8mb4" }},
			{"type", func(d *storedColumnType) { d.Type = "TEXT" }},
			{"shrink", func(d *storedColumnType) { d.Dimensions = []int{4} }},
			{"unchanged", func(d *storedColumnType) { d.Dimensions = []int{8} }},
			{"missing_width", func(d *storedColumnType) { d.Dimensions = nil }},
			{"extra_dimension", func(d *storedColumnType) { d.Dimensions = []int{16, 0} }},
		} {
			t.Run(typ+"/"+change.name, func(t *testing.T) {
				after := before
				after.Dimensions = []int{16}
				change.edit(&after)
				if after.indexedWidthWidening(before) {
					t.Fatal("non-width contract change admitted")
				}
			})
		}
		for _, width := range []int{0, -1, -2} {
			invalid := before
			invalid.Dimensions = []int{width}
			after := before
			after.Dimensions = []int{16}
			if after.indexedWidthWidening(invalid) {
				t.Errorf("unbounded or invalid predecessor width %d admitted", width)
			}
		}
	}
	for _, typ := range []string{"CHAR", "NCHAR", "INT", "DECIMAL"} {
		before := storedColumnType{Type: typ, Dimensions: []int{8}, Collation: "bin"}
		after := before
		after.Dimensions = []int{16}
		if after.indexedWidthWidening(before) {
			t.Errorf("non-variable native width %s admitted", typ)
		}
	}
	before := storedColumnType{Type: "DECIMAL", Dimensions: []int{8, 2}}
	after := storedColumnType{Type: "DECIMAL", Dimensions: []int{16, 2}}
	if after.indexedWidthWidening(before) {
		t.Fatal("numeric precision mistaken for a variable-width key")
	}
}

func TestIndexedWidthRequiresUnchangedNativeKeyValues(t *testing.T) {
	before := &column{Name: "value", Typ: "VARCHAR", Typdimensions: []int{3}, AllowNull: true, Collation: "bin"}
	before.UpdateSanitizer()
	after := (storedColumnType{Type: "VARCHAR", Dimensions: []int{12}, Nullable: true, Collation: "bin"}).replace(before)
	for _, value := range []scm.Scmer{scm.NewNil(), scm.NewString("abc"), scm.NewString("Ä"), scm.NewInt(12)} {
		requireStoredKeyValueIdentity(before, after, value)
	}
	// Historical/native data can exceed its old sanitizer width. Keeping raw
	// rows is insufficient: old and new UNIQUE normalization must also agree.
	defer func() {
		if recover() == nil {
			t.Fatal("a legacy value changing its key normalization was admitted")
		}
	}()
	requireStoredKeyValueIdentity(before, after, scm.NewString("abcdef"))
}

// Only a header with no historical key proof may coexist with a retained raw
// writer. Indexed width validation keeps the strong native input exclusion.
func TestIndexedWidthCannotBorrowCompatibleHeaderAdmission(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tindexedwidthwriter", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
	if !(*TxContext)(nil).createCatalogKey(tbl, uniqueKey{Id: "label_unique", Cols: []string{"label"}}) {
		t.Fatal("native indexed-width fixture key was not created")
	}
	decl := tbl.columnDeclarations()[2]
	before := columnDeclarationTestTuple(tbl.ShowColumn("label", false, nil))
	after := compatibleHeaderDeclaration(decl, 20, true)
	if rawCompatibleColumnHeader(tbl, "label", "declaration", scm.NewSlice([]scm.Scmer{after, before})) {
		t.Fatal("indexed validation acquired header-only admission")
	}
	lease, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	packet := tbl.showColumnsSnapshot.Load()
	var failure any
	func() {
		defer func() { failure = recover() }()
		tbl.AlterColumnDeclaration(nil, "label", after, before)
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "active table writer") {
		t.Fatalf("indexed proof did not retain strong writer exclusion: %v", failure)
	}
	if tbl.showColumnsSnapshot.Load() != packet {
		t.Fatal("rejected indexed proof published a replacement declaration")
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if !tbl.AlterColumnDeclaration(nil, "label", after, before) {
		t.Fatal("indexed proof did not resume after the actual raw writer retired")
	}
}
