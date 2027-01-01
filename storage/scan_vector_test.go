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
	vector := scm.CompileJITVectorFilter(proc.Proc(), vectorColumns(cols, readers))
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
	if scm.CompileJITVectorFilter(proc.Proc(), vectorColumns(cols, []ColumnReader{readers[1], readers[0]})) != nil {
		t.Fatal("bypassed bound readers")
	}
	for _, input := range [][]scm.Scmer{{scm.NewInt(0), scm.NewInt(1)}, {a[0], a[1], scm.NewNil()}} {
		other := buildStorageInt(input)
		if k := scm.CompileJITVectorFilter(proc.Proc(), vectorColumns([]ColumnStorage{other, right}, []ColumnReader{other, readers[1]})); k != nil {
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

func TestVectorScanShardMapReducer(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires JIT")
	}
	Init(scm.Globalenv)
	const rows = defaultScanBufferSize * 2
	data := make([]scm.Scmer, rows)
	ids := make([]uint32, rows)
	for i := range data {
		data[i] = scm.NewInt([]int64{-6000000000000000000, 6000000000000000000}[i%2] + int64(i))
		ids[i] = uint32(i)
	}
	col := buildStorageInt(data)
	reader := col.GetCachedReader(ReadAuto)
	defer ReleaseColumnReader(reader)
	cols, readers := []ColumnStorage{col}, []ColumnReader{reader}
	inputs := vectorColumns(cols, readers)
	pred := optimizedScanProc(t, "(lambda (x) (> x 0))").Proc()
	if scm.CompileJITVectorFilter(pred, inputs) == nil {
		t.Skip("no supported SIMD backend")
	}
	count := ShardMapReducer{directRead: true, mainCount: rows, mapReduceScmer: scm.Globalenv.Vars["scan_count"]}
	if !count.prepareVectorReducer(pred, inputs, scm.NewInt(0), rows) {
		t.Fatal("missing count fusion")
	}
	for _, suffix := range []uint32{4, 6, 9, rows} {
		batch := append(slices.Clone(ids[:8]), suffix)
		got, n, hits := count.reduceVisiblePrefix(scm.NewInt(7), batch)
		if got.Int() != 11 || n != 8 || hits != 4 {
			t.Fatalf("suffix %d got %v, %d consumed, %d hits", suffix, got, n, hits)
		}
	}
	fn := optimizedScanProc(t, "(lambda (acc x) (+ (bit_and x 255) acc))")
	m := ShardMapReducer{directRead: true, mainCount: rows, mainCols: cols, mainBulkReaders: readers, mapReduceScmer: fn, mapReduceProgram: scm.PrepareSerialProc(fn), vectorProc: fn.Proc(), vectorMinRows: rows}
	if _, n := m.reduceDensePrefix(scm.NewInt(0), ids[:rows/2]); n != 0 || m.vectorReducer != nil {
		t.Fatal("compiled below scan horizon")
	}
	m.bufferRemainingRows = rows
	got := m.Stream(scm.NewInt(3), ids, nil)
	if m.vectorReducer == nil || got.Int() != 3+rows/2*255 {
		t.Fatalf("dense reduction got %v, kernel %v", got, m.vectorReducer != nil)
	}
	if _, n := m.reduceDensePrefix(scm.NewFloat(2), ids); n != 0 {
		t.Fatal("accepted changed accumulator type")
	}
	if !m.prepareVectorReducer(pred, inputs, scm.NewInt(0), rows) {
		t.Fatal("missing masked map")
	}
	got, n, hits := m.reduceVisiblePrefix(scm.NewInt(0), ids)
	if n != rows || hits != rows/2 || got.Int() != rows/2*128 {
		t.Fatalf("filtered map got %v %d %d", got, n, hits)
	}
}

func TestVectorScanText(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires JIT")
	}
	var data []scm.Scmer
	for i := range 33 {
		data = append(data, scm.NewString([]string{"alpha", "NiEdLe", "needle", "nÉédle", "⚙needle!", "", "needle_"}[i%7]))
	}
	col := buildStorageString(data)
	reader := col.GetCachedReader(ReadAuto)
	defer ReleaseColumnReader(reader)
	for _, src := range []string{`(lambda (x) (> (strlen x) 6))`, `(lambda (x) (strlike x "%needle%" "utf8mb4_general_ci" "\\"))`, `(lambda (x) (strlike_cs x "needle%"))`} {
		p := optimizedScanProc(t, src)
		k := scm.CompileJITVectorFilter(p.Proc(), vectorColumns([]ColumnStorage{col}, []ColumnReader{reader}))
		if k == nil {
			t.Fatalf("missing kernel for %s tag %d", src, col.JITValueType())
		}
		mask := make([]uint64, 32)
		for range 4 {
			if k.Filter(1, mask) != 32 {
				t.Fatal("lost batch")
			}
			for i, v := range mask {
				want := scm.Apply(p, data[i+1]).Bool()
				if (v != 0) != want {
					t.Fatalf("%s row %d mask %x want %v", src, i+1, v, want)
				}
			}
		}
	}
}
