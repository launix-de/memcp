/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"
import "github.com/launix-de/memcp/scm"

func TestConstraintRetirementPreservesTheOriginalIndexDirectory(t *testing.T) {
	for _, named := range []bool{false, true} {
		var indexes []logicalIndexDeclaration
		if named {
			indexes = []logicalIndexDeclaration{{Name: "IX_land", Columns: []string{"land"}, Placement: "nonclustered"}}
		}
		empty := scm.NewSlice([]scm.Scmer{})
		fk := scm.NewSlice([]scm.Scmer{scm.NewString("Id"), scm.NewString("FK_land"), scm.NewString("OtherTable"), scm.NewString("parent")})
		check := scm.NewSlice([]scm.Scmer{scm.NewString("Id"), scm.NewString("CK_land")})
		constraints := scm.NewSlice([]scm.Scmer{scm.NewString("Unique"), empty, scm.NewString("Foreign"), scm.NewSlice([]scm.Scmer{fk}), scm.NewString("Checks"), scm.NewSlice([]scm.Scmer{check})})
		base := &tableShowColumnsSnapshot{metadata: &tableShowColumnsSnapshotMetadata{
			columnNames: &tableColumnNamesSnapshot{}, columnRows: empty,
			logicalIndexes: indexes, indexRows: logicalIndexRows(indexes, nil),
			constraints: constraints, storageConstraints: constraints,
			declarations: scm.NewSlice([]scm.Scmer{scm.NewString("Columns"), empty, scm.NewString("Constraints"), constraints}),
		}}
		child := &table{Name: "child"}
		foreign, _ := removeForeignDropMetadata(child, base, foreignKey{Id: "FK_land", Tbl1: "child", Tbl2: "parent"}, false)
		removed, _ := removeCheckMetadata(foreign, "CK_land", false)
		for _, view := range []*tableShowColumnsSnapshot{foreign, removed} {
			if !sameLogicalIndexes(view.metadata.logicalIndexes, indexes) || view.metadata.indexRows != base.metadata.indexRows {
				t.Fatal("constraint-only removal lost or replaced the immutable standalone index directory")
			}
		}
		if len(foreign.nativeConstraints().Slice()[3].Slice()) != 0 || len(foreign.nativeConstraints().Slice()[5].Slice()) != 1 ||
			len(removed.nativeConstraints().Slice()[5].Slice()) != 0 || len(base.nativeConstraints().Slice()[3].Slice()) != 1 || len(base.nativeConstraints().Slice()[5].Slice()) != 1 {
			t.Fatal("constraint projection changed its predecessor or removed an unrelated declaration")
		}
	}
}
