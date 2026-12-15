/*
Copyright (C) 2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import (
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Match the existing storage owner for inline slots and allocation overhead.
// Do not use the packing or sizing helpers to compute these oracles.
func packedTestBacking(cells int) uint {
	return scm.ComputeSize(scm.NewSlice(make([]scm.Scmer, cells))) - scm.ComputeSize(scm.NewNil())
}

func packedTestShard(columns []string) *storageShard {
	s := &storageShard{t: &table{}, deltaColumns: make(map[string]int)}
	s.publishDeltaRows(make([]scm.Scmer, 0, 96))
	rows := make([][]scm.Scmer, 64)
	for i := range rows {
		rows[i] = []scm.Scmer{scm.NewInt(int64(i))}
	}
	s.insertDatasetFromLog(columns, rows)
	return s
}

func TestPackedDeltaStrandedPageAndSnapshot(t *testing.T) {
	columns := []string{"id", "a", "b", "c", "d", "e", "f", "g", "h"}
	s := packedTestShard(columns)
	before := s.insertRows.Load()
	s.insertDatasetFromLog(columns, [][]scm.Scmer{
		{scm.NewInt(64), scm.NewBool(true), scm.NewFloat(2.5)},
		{scm.NewInt(65)}, {scm.NewInt(66)}, {scm.NewInt(67)}, {scm.NewInt(68)}, {scm.NewInt(69)},
	})
	old := s.insertRows.Load()
	want := 64*packedTestBacking(9) + packedTestBacking(63)
	if old.payloadBytes != want || len(old.spare) != 9 || old.size()-before.size() != packedTestBacking(63) {
		t.Fatalf("six packed rows including unused tail charged %d, want %d, spare %d", old.payloadBytes, want, len(old.spare))
	}
	if len(before.rows) != 64 || len(old.rows) != 70 || old.rows[64].Slice()[1] != scm.NewBool(true) || old.rows[64].Slice()[2] != scm.NewFloat(2.5) || !old.rows[65].Slice()[1].IsNil() {
		t.Fatal("scratch values leaked between rows or snapshot extent changed")
	}
	borrowed := indexPair{itemid: 64, data: old.rows[64].Slice()}
	if len(borrowed.data) != 9 || cap(borrowed.data) != 9 {
		t.Fatal("borrowed row can grow into a neighbor")
	}
	// Nine free cells cannot hold the next ten-cell row. The original page
	// must stay fully charged, including the abandoned nine cells.
	columns = append(columns, "extra")
	s.insertDatasetFromLog(columns, [][]scm.Scmer{{scm.NewInt(70), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewNil(), scm.NewInt(101)}})
	grown := s.insertRows.Load()
	want += packedTestBacking(60)
	if grown.payloadBytes != want || grown.size()-old.size() != packedTestBacking(60) || len(grown.spare) != 50 {
		t.Fatalf("width change charged %d, want %d, spare %d", grown.payloadBytes, want, len(grown.spare))
	}
	if !s.getDelta(69, "extra").IsNil() || s.getDelta(70, "extra") != scm.NewInt(101) || len(grown.rows[70].Slice()) != 10 {
		t.Fatal("different physical widths lost their column mapping")
	}
	for i := 71; i < 1100; i++ {
		s.insertDatasetFromLog(columns, [][]scm.Scmer{{scm.NewInt(int64(i))}})
	}
	last := s.insertRows.Load()
	if len(old.rows) != 70 || len(last.rows) != 1100 || &old.rows[0] == &last.rows[0] || &borrowed.data[0] != &last.rows[64].Slice()[0] || borrowed.data[0] != scm.NewInt(64) {
		t.Fatal("directory relocation detached or modified retained index payload")
	}
	for i, entry := range last.rows {
		row := entry.Slice()
		if cap(row) != len(row) || row[0] != scm.NewInt(int64(i)) {
			t.Fatalf("row %d overwritten or not isolated", i)
		}
	}
}

func TestPackedDeltaDefaultPanicDiscardsBothTails(t *testing.T) {
	columns := []string{"id", "payload"}
	s := packedTestShard(columns)
	s.insertDatasetFromLog(columns, [][]scm.Scmer{{scm.NewInt(64), scm.NewInt(9)}})
	before := s.insertRows.Load()
	if len(before.spare) != 62 || cap(before.rows) < 67 {
		t.Fatal("fixture requires both borrowed tails")
	}
	s.t.Columns = []*column{{Name: "id", AutoIncrement: true}, {Name: "payload", DefaultExpression: "INVALID_FOR_TEST"}}
	s.t.Auto_increment = 64
	var failure any
	callbacks := 0
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() { failure = recover() }()
		s.insertDataset(columns, [][]scm.Scmer{
			{scm.NewNil(), scm.NewInt(111)}, // consumes one slot on the old page
			{scm.NewNil()},                  // exercises the native default error before publication
		}, func(first int64) {
			callbacks++
			if first != 65 || s.insertRows.Load() != before || len(s.deltaRows()) != 65 || !before.spare[0].IsNil() {
				t.Fatal("ID callback observed an unfinished row")
			}
		}, nil, 0)
	}()
	if failure != "unsupported default expression: INVALID_FOR_TEST" || callbacks != 1 || s.insertRows.Load() != before {
		t.Fatalf("wrong failure, callback count or publication: %v, %d", failure, callbacks)
	}
	for _, cell := range before.spare {
		if !cell.IsNil() {
			t.Fatal("failed batch retained an unpublished payload")
		}
	}
	for _, entry := range before.rows[len(before.rows):cap(before.rows)] {
		if !entry.IsNil() {
			t.Fatal("failed batch retained a row descriptor")
		}
	}
	s.insertDatasetFromLog(columns, [][]scm.Scmer{{scm.NewInt(77)}})
	after := s.insertRows.Load()
	if after.payloadBytes != before.payloadBytes || s.getDelta(64, "payload") != scm.NewInt(9) || s.getDelta(65, "id") != scm.NewInt(77) || !s.getDelta(65, "payload").IsNil() {
		t.Fatal("failed batch corrupted the next append")
	}
}

func TestPackedDeltaStandaloneAndNestedValues(t *testing.T) {
	s := packedTestShard([]string{"id", "payload"})
	s.insertDatasetFromLog([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(64)}})
	old := s.insertRows.Load()
	nested := scm.NewSlice([]scm.Scmer{scm.NewString("independent retained storage")})
	row := []scm.Scmer{scm.NewInt(65), nested}
	cost := scm.ComputeSize(scm.NewSlice(row)) - scm.ComputeSize(scm.NewNil())
	s.insertDatasetFromLog([]string{"id", "payload"}, [][]scm.Scmer{row, {scm.NewInt(66)}})
	row[1] = scm.NewNil()
	next := s.insertRows.Load()
	if next.payloadBytes != old.payloadBytes+cost || len(next.spare) != 60 || next.rows[65].Slice()[1] != nested || &next.rows[66].Slice()[0] != &old.spare[0] {
		t.Fatal("nested value occupied a shared page, aliased scratch or lost its independent cost")
	}
	for _, width := range []int{0, 33} {
		d := next.reserve(1)
		input := make([]scm.Scmer, width)
		d.appendRow(input, 0)
		if len(d.spare) != len(next.spare) || d.payloadBytes != next.payloadBytes+packedTestBacking(width) || len(d.rows[len(next.rows)].Slice()) != width {
			t.Fatalf("standalone width %d changed the spare page or charged incorrectly", width)
		}
		s.publishDeltaStorage(next, d)
		next = d
	}
}

func TestPackedDeltaRetainsIdentityAcrossACIDRollback(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tpackedrollback", 64)
	s := tbl.ActiveShards()[0]
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
	columns := []string{"id", "payload"}
	values := [][]scm.Scmer{{scm.NewInt(65), scm.NewNil()}}
	tbl.Insert(columns, values, nil, scm.NewNil(), false, nil, tx)
	staged := s.insertRows.Load()
	tx.Rollback()
	if tbl.Count() != 64 || len(staged.rows) != 65 || len(staged.spare) != 62 || s.insertRows.Load() != staged {
		t.Fatal("ACID rollback did not preserve the hidden packed payload")
	}
	retained := indexPair{itemid: 64, data: staged.rows[64].Slice()}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.insertDataset(columns, values, nil, nil, 1)
	repeated := s.insertRows.Load()
	if len(repeated.rows) != 66 || repeated.payloadBytes != staged.payloadBytes || len(repeated.spare) != 62 || &repeated.rows[65].Slice()[0] != &retained.data[0] {
		t.Fatal("repeat after rollback allocated another payload or lost the prior backing")
	}
	if !s.deletions.Get(64) || s.rollbackProtected.Get(64) || s.deletions.Get(65) || s.rollbackProtected.Get(65) {
		t.Fatal("repeat inherited transaction visibility or a rollback reservation")
	}
	s.insertDataset(columns, [][]scm.Scmer{{scm.NewFloat(65), scm.NewNil()}}, nil, nil, 1)
	changed := s.insertRows.Load()
	if len(changed.spare) != 60 || changed.payloadBytes != staged.payloadBytes || &changed.rows[66].Slice()[0] == &retained.data[0] || retained.data[0] != scm.NewInt(65) || changed.rows[66].Slice()[0] != scm.NewFloat(65) {
		t.Fatal("changed physical tag reused or corrupted the retained payload")
	}
}
