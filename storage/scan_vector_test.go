// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package storage

import (
	"slices"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestVectorScanVisibleIDs(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires JIT")
	}
	const rows = 27
	var a, b []scm.Scmer
	for i := range rows {
		a = append(a, scm.NewInt([]int64{-6000000000000000000, 6000000000000000000}[i%2]))
		b = append(b, scm.NewInt([]int64{-6100000000000000000, 6100000000000000000}[i%2]))
	}
	left, right := buildStorageInt(a), buildStorageInt(b)
	cols := []ColumnStorage{left, right}
	readers := []ColumnReader{left.GetCachedReader(ReadAuto), right.GetCachedReader(ReadAuto)}
	defer ReleaseColumnReader(readers[0])
	defer ReleaseColumnReader(readers[1])
	proc := optimizedScanProc(t, "(lambda (a b) (> a b))")
	program := scm.PrepareSerialProc(proc)
	vector := compileVectorFilter(proc.Proc(), cols, readers)
	if vector == nil {
		t.Skip("no supported SIMD backend")
	}
	shard := &storageShard{main_count: rows}
	filter := typedScanFilter{vector: vector, mainCount: rows, shard: shard, mask: make([]uint64, 16)}
	ids := []uint32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 14, 16, 15, 12, 22, 25}
	count := filter.filterBatch(ids, rows, []string{"a", "b"}, cols, readers, make([]mapArgGetter, 2), make([]scm.Scmer, 2), &program)
	if !slices.Equal(ids[:count], []uint32{2, 4, 6, 8, 10, 14, 16, 12, 22}) {
		t.Fatalf("selected %v", ids[:count])
	}
	if compileVectorFilter(proc.Proc(), cols, []ColumnReader{readers[1], readers[0]}) != nil {
		t.Fatal("bypassed bound readers")
	}
	for _, input := range [][]scm.Scmer{{scm.NewInt(0), scm.NewInt(1)}, {a[0], a[1], scm.NewNil()}} {
		other := buildStorageInt(input)
		if _, ok := other.vectorColumn(other); ok {
			t.Fatal("unrepresentable input admitted")
		}
	}
}

func TestVectorScanVisibilityPolicy(t *testing.T) {
	shard := &storageShard{main_count: 6}
	shard.deletions.Set(2, true)
	for _, tc := range []struct {
		tx       *TxContext
		mutation bool
		want     []uint32
	}{
		{nil, false, []uint32{4, 1, 1, 0}},
		{nil, true, []uint32{4, 1, 0}},
		{NewTxContext(TxACID), true, []uint32{4, 1, 1, 0}},
	} {
		ids := []uint32{4, 2, 1, 1, 5, 0}
		n := shard.filterVisibleScanBatch(ids, 5, tc.mutation, tc.tx, map[uint32]struct{}{})
		if !slices.Equal(ids[:n], tc.want) {
			t.Fatalf("got %v, want %v", ids[:n], tc.want)
		}
	}
}
