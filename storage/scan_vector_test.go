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
	vector := scm.CompileJITVectorFilter(0, proc.Proc(), vectorColumns(cols, readers))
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
	if scm.CompileJITVectorFilter(0, proc.Proc(), vectorColumns(cols, []ColumnReader{readers[1], readers[0]})) != nil {
		t.Fatal("bypassed bound readers")
	}
	for _, input := range [][]scm.Scmer{{scm.NewInt(0)}, {a[0], a[1], scm.NewNil(), a[0], a[1]}} {
		other := buildStorageInt(input)
		if k := scm.CompileJITVectorFilter(0, proc.Proc(), vectorColumns([]ColumnStorage{other, right}, []ColumnReader{other, readers[1]})); k != nil {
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
	if scm.CompileJITVectorFilter(0, pred, inputs) == nil {
		t.Skip("no supported SIMD backend")
	}
	count := ShardMapReducer{directRead: true, mainCount: rows, mapReduceScmer: scm.Globalenv.Vars["scan_count"]}
	if !count.prepareVectorReducer(0, pred, inputs, scm.NewInt(0), rows) {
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
	if !m.prepareVectorReducer(0, pred, inputs, scm.NewInt(0), rows) {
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
		k := scm.CompileJITVectorFilter(0, p.Proc(), vectorColumns([]ColumnStorage{col}, []ColumnReader{reader}))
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

func TestVectorScanPackedAndSequence(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires JIT")
	}
	const n = 257
	vals := make([]scm.Scmer, n)
	seq := make([]scm.Scmer, n)
	for i := range seq {
		seq[i] = scm.NewInt(int64((i%7)*(-11) + (i/7)*97 - 1500))
	}
	p := optimizedScanProc(t, "(lambda (x y) (> x y))")
	check := func(a, b ColumnStorage) {
		t.Helper()
		k := scm.CompileJITVectorFilter(1024, p.Proc(), []scm.JITVectorColumn{a, b})
		if k == nil {
			t.Fatalf("missing kernel for %T and %T", a, b)
		}
		var mask [32]uint64
		for _, start := range []uint32{0, 1, 7, 225, 182, 32, 12, 100, 2} {
			if k.Filter(start, mask[:]) != 32 {
				t.Fatal("short kernel")
			}
			for i, m := range mask {
				id := start + uint32(i)
				x, y := a.GetValue(id).Int(), b.GetValue(id).Int()
				if (m != 0) != (x > y) {
					t.Fatalf("%T %T at %d: %d > %d mask %x", a, b, id, x, y, m)
				}
			}
		}
	}
	for _, w := range []uint{1, 2, 3, 7, 8, 11, 16, 17, 31, 32, 33, 48, 57, 63, 64} {
		mask := uint64(1)<<w - 1
		for i := range vals {
			vals[i] = scm.NewInt(int64(uint64(i)*0x9e3779b97f4a7c15&mask) - int64(mask>>1))
		}
		vals[0] = scm.NewInt(-int64(mask >> 1))
		vals[1] = scm.NewInt(int64(mask) - int64(mask>>1))
		a := buildStorageInt(vals)
		if uint(a.bitsize) != w {
			t.Fatalf("got %d want %d", a.bitsize, w)
		}
		check(a, buildStorageInt(append(append([]scm.Scmer{}, vals[1:]...), vals[0])))
	}
	a := buildStorageSeq(seq)
	for i := range vals {
		vals[i] = scm.NewInt(int64(i*15 - 1700))
	}
	packed := buildStorageInt(vals)
	if k := scm.CompileJITVectorFilter(0, p.Proc(), []scm.JITVectorColumn{a, packed}); k != nil {
		t.Fatal("masked getter ignored zero budget")
	}
	check(a, packed)
	check(buildStorageSeq(vals), a)
}

func TestVectorScanConditionalAndWide(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires JIT")
	}
	var cols []scm.JITVectorColumn
	const n = 96
	for j := 0; j < 16; j++ {
		data := make([]scm.Scmer, n)
		for i := range data {
			x := i*641 + j
			if i%10 == j/2 && j%2 == 1 {
				x -= 2
			}
			data[i] = scm.NewInt(int64(x))
		}
		cols = append(cols, buildStorageInt(data))
	}
	p := optimizedScanProc(t, "(lambda (a b c d e f g h i j k l m n o p) (and (< a b) (< c d) (< e f) (< g h) (< i j) (< k l) (< m n) (< o p)))")
	m := optimizedScanProc(t, "(lambda (acc a b c) (sql_sum_reduce acc (+ a (* b c))))")
	k := scm.CompileJITVectorReducer(0, p.Proc(), cols, m, m.Proc(), cols[:3], scm.NewNil())
	if k == nil {
		t.Fatalf("missing wide kernel: %s", scm.String(p.Proc().Body))
	}
	var want int64
	for i := 0; i < n; i++ {
		if i%10 >= 8 {
			x := int64(i * 641)
			want += x + (x+1)*(x+2)
		}
	}
	v, consumed, hits := k.Reduce(scm.NewNil(), 0, n)
	if v.Int() != want || consumed != n || hits != 18 {
		t.Fatalf("wide result %v %d %d want %d", v, consumed, hits, want)
	}
	seq := make([]scm.Scmer, n)
	for i := range seq {
		seq[i] = scm.NewInt(int64(i))
	}
	m = optimizedScanProc(t, "(lambda (acc a b c) (sql_sum_reduce acc (if (< a 37) b c)))")
	k = scm.CompileJITVectorReducer(0, nil, nil, m, m.Proc(), []scm.JITVectorColumn{buildStorageSeq(seq), &StorageConst{value: scm.NewInt(2)}, &StorageConst{value: scm.NewInt(3)}}, scm.NewNil())
	if k == nil {
		t.Fatalf("missing CASE kernel: %s", scm.String(m.Proc().Body))
	}
	v, consumed, _ = k.Reduce(scm.NewNil(), 0, n)
	if v.Int() != n*3-37 || consumed != n {
		t.Fatalf("CASE = %v consumed %d", v, consumed)
	}
}
