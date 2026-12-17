// Copyright (C) 2026 MemCP Contributors
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import (
	"reflect"
	"sort"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// These fixtures deliberately request the new producer contract. Legacy native
// analyzed ranges remain legacy; only the comparison fixtures opt in to proof.
func readerAComparisonRangeAccess(boundaries analyzedBoundaries) scanAccess {
	legacy := runtimeScanAccess(boundaries)
	schema := append([]scm.Scmer(nil), legacy.schema...)
	for i := 0; i < legacy.len(); i++ {
		boundary := legacy.compiledBoundary(i)
		if boundary.analyzer == RangeMatcher &&
			(boundary.lowerSlot != -1 || boundary.upperSlot != -1) {
			schema[scanAccessSchemaHeaderSize+i] = readerAExplicitRole(newScanBoundarySpec(boundary.column,
				boundary.analyzer, boundary.lowerSlot, boundary.upperSlot,
				boundary.lowerInclusive, boundary.upperInclusive, boundary.collation,
				boundary.nullSafe, boundary.mapperSlot, boundary.mapColumns, boundary.order,
				boundary.orderMetadata, boundary.mandatory), true)
		}
	}
	access, ok := scanAccessFromScheme(scm.NewSlice(schema), legacy.values, nil)
	if !ok {
		panic("invalid explicit comparison fixture")
	}
	return access
}

func TestReaderARangeBoundsRejectNullSourceAndKeepOrderingKeys(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"key"}}
	for _, tc := range []struct {
		name                           string
		lower, upper                   scm.Scmer
		lowerInclusive, upperInclusive bool
		want                           []int64
	}{
		{"less", scm.NewNil(), scm.NewInt(0), false, false, []int64{-1}},
		{"less equal", scm.NewNil(), scm.NewInt(0), false, true, []int64{-1, 0}},
		{"greater", scm.NewInt(0), scm.NewNil(), false, false, []int64{1}},
		{"greater equal", scm.NewInt(0), scm.NewNil(), true, false, []int64{0, 1}},
		{"closed interval", scm.NewInt(-1), scm.NewInt(1), true, true, []int64{-1, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access := readerAComparisonRangeAccess(analyzedBoundaries{{col: "key", matcher: RangeMatcher,
				lower: tc.lower, upper: tc.upper, lowerInclusive: tc.lowerInclusive, upperInclusive: tc.upperInclusive}})
			indexBounds := newScanIndexBounds(access)
			_, last, sorted, unbounded := idx.boundKernel(access, 1)
			var got []int64
			for _, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(-1), scm.NewInt(0), scm.NewInt(1)} {
				inRange, _ := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded,
					tc.lowerInclusive, tc.upperInclusive, func(int) scm.Scmer { return value })
				if inRange {
					if value.IsNil() {
						t.Fatal("NULL source matched a strict range")
					}
					got = append(got, value.Int())
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("range values %v, want %v", got, tc.want)
			}
		})
	}
	// A range with no comparison bounds is an ORDER driver, not a predicate.
	access := readerAComparisonRangeAccess(analyzedBoundaries{{col: "key", matcher: RangeMatcher,
		lowerInclusive: true, upperInclusive: true}})
	indexBounds := newScanIndexBounds(access)
	_, last, sorted, unbounded := idx.boundKernel(access, 1)
	inRange, beyond := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded,
		true, true, func(int) scm.Scmer { return scm.NewNil() })
	if !inRange || beyond {
		t.Fatal("unbounded ORDER excluded its NULL key")
	}
	point := readerAComparisonRangeAccess(analyzedBoundaries{{col: "key", matcher: EqualMatcher,
		nullSafe: true, lowerInclusive: true, upperInclusive: true}})
	pointBounds := newScanIndexBounds(point)
	_, last, sorted, unbounded = idx.boundKernel(point, 1)
	if ok, _ := idx.rowWithinBounds(point, &pointBounds, 1, last, sorted, unbounded,
		true, true, func(int) scm.Scmer { return scm.NewNil() }); !ok {
		t.Fatal("NULL-safe equality point lost its NULL key")
	}
}

func readerARangeNullTable(t *testing.T, name string) *table {
	t.Helper()
	// Existing fixture owns Basepath, startup initialization and cleanup.
	// Its table already has the same INT id column.
	tbl := setupScanParallelTestTable(t, name)
	for _, column := range []string{"tenant", "key"} {
		tbl.CreateColumn(nil, column, "INT", nil, nil)
	}
	rows := [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(1), scm.NewNil()},
		{scm.NewInt(2), scm.NewInt(1), scm.NewInt(-1)},
		{scm.NewInt(3), scm.NewInt(1), scm.NewInt(0)},
		{scm.NewInt(4), scm.NewInt(1), scm.NewInt(1)},
		{scm.NewInt(5), scm.NewInt(2), scm.NewNil()},
		{scm.NewInt(6), scm.NewInt(2), scm.NewInt(0)},
	}
	tbl.Insert([]string{"id", "tenant", "key"}, rows, nil, scm.NewNil(), false, nil)
	return tbl
}

func readerACollectRangeNullIDs(t *testing.T, shard *storageShard, composite, force, nullLast, strict bool) []int64 {
	t.Helper()
	lease := shard.GetRead(nil, false)
	defer lease.Release()
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	var boundaries analyzedBoundaries
	if composite {
		boundaries = append(boundaries, analyzedBoundary{col: "tenant", matcher: EqualMatcher,
			lower: scm.NewInt(1), upper: scm.NewInt(1), lowerInclusive: true, upperInclusive: true})
	}
	boundaries = append(boundaries, analyzedBoundary{col: "key", matcher: RangeMatcher,
		upper: scm.NewInt(0), upperInclusive: true})
	if nullLast {
		boundary := &boundaries[len(boundaries)-1]
		boundary.order = readerARangeNullLastOrder
		boundary.orderMeta = orderRelationMeta(readerARangeNullLastOrder)
	}
	access := runtimeScanAccess(boundaries)
	if strict {
		access = readerAComparisonRangeAccess(boundaries)
	}
	// Existing generation-owned getters also resolve delta slots. Read logical
	// IDs so a rebuild's physical row permutation cannot become the oracle.
	projection := &StorageIndex{t: shard, Cols: []string{"id"}}
	access.columnInput = shard.t.bindColumnInput(nil)
	getters := projection.buildGetters(nil, nil, access.columnInput)
	defer releaseIndexGetters(getters)
	var got []int64
	var buffer [2]uint32
	accept := func(ids []uint32) bool {
		for _, id := range ids {
			value := scm.NewNil()
			if id < shard.main_count {
				value = getters[0].get(id)
			} else {
				value = getters[0].deltaValue(id, shard.deltaRows()[id-shard.main_count].Slice())
			}
			got = append(got, value.Int())
		}
		return true
	}
	if force {
		shard.iterateIndexForce(nil, access, nil, len(shard.deltaRows()), buffer[:], false, accept)
	} else {
		shard.iterateIndex(nil, access, nil, len(shard.deltaRows()), buffer[:], 0, nil, accept)
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	return got
}

func readerARangeNullLastOrder(values ...scm.Scmer) scm.Scmer {
	left, right := values[0], values[1]
	if left.IsNil() || right.IsNil() {
		return scm.NewBool(!left.IsNil() && right.IsNil())
	}
	return scm.NewBool(scm.Less(left, right))
}

func TestReaderARangeNullSourceColdHotMainDeltaAndMixed(t *testing.T) {
	for _, nullLast := range []bool{false, true} {
		for _, composite := range []bool{false, true} {
			name := map[bool]string{false: "single", true: "equality-prefix"}[composite]
			if nullLast {
				name += "-custom-NULL-last"
			}
			t.Run(name, func(t *testing.T) {
				tbl := readerARangeNullTable(t, "test_reader_a_native_range_null")
				want := []int64{2, 3, 6}
				if composite {
					want = []int64{2, 3}
				}
				for _, phase := range []string{"delta", "main", "mixed"} {
					if phase == "main" {
						RebuildTable(tbl, true, false, nil)
					}
					if phase == "mixed" {
						tbl.Insert([]string{"id", "tenant", "key"}, [][]scm.Scmer{
							{scm.NewInt(7), scm.NewInt(1), scm.NewNil()},
							{scm.NewInt(8), scm.NewInt(1), scm.NewInt(0)},
						}, nil, scm.NewNil(), false, nil)
						want = append(want, 8)
					}
					for _, force := range []bool{false, true, true} {
						got := readerACollectRangeNullIDs(t, tbl.ActiveShards()[0], composite, force, nullLast, true)
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("%s force=%v IDs %v, want %v", phase, force, got, want)
						}
					}
				}
			})
		}
	}
}

func TestReaderARangeNullSourceOrderedRecSetMainAndDelta(t *testing.T) {
	for _, nullLast := range []bool{false, true} {
		name := "canonical"
		if nullLast {
			name = "custom_null_last"
		}
		t.Run(name, func(t *testing.T) {
			tbl := setupScanParallelTestTable(t, "test_reader_a_range_null_recset_"+name)
			tbl.CreateColumn(nil, "rank", "INT", nil, nil)
			rows := make([][]scm.Scmer, 4096)
			for i := range rows {
				key := scm.NewInt(int64(i))
				if i%16 == 0 {
					key = scm.NewNil()
				}
				rows[i] = []scm.Scmer{scm.NewInt(int64(i)), key}
			}
			tbl.Insert([]string{"id", "rank"}, rows, nil, scm.NewNil(), false, nil)
			RebuildTable(tbl, true, false, nil)
			for _, phase := range []string{"main", "mixed"} {
				members := map[int64]bool{0: true, 1: true, 16: true, 17: true}
				want := []int64{1, 17}
				if phase == "mixed" {
					tbl.Insert([]string{"id", "rank"}, [][]scm.Scmer{
						{scm.NewInt(4096), scm.NewNil()}, {scm.NewInt(4097), scm.NewInt(4097)},
					}, nil, scm.NewNil(), false, nil)
					members[4096], members[4097] = true, true
					want = append(want, 4097)
				}
				source := recSetForIDs(tbl, members)
				boundary := analyzedBoundary{col: "rank", matcher: RangeMatcher,
					upper: scm.NewInt(5000), upperInclusive: true}
				order := scm.Collate(scm.NewString("bin"), scm.NewBool(false)).Func()
				if nullLast {
					order = readerARangeNullLastOrder
					boundary.order, boundary.orderMeta = order, orderRelationMeta(order)
				}
				access := readerAComparisonRangeAccess(analyzedBoundaries{boundary})
				for range 3 {
					var got []int64
					source.scan_order(nil, scm.NewSlice(access.schema), access.values, nil,
						scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
						[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order},
						0, 0, -1, []string{"id"}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
							got = append(got, values[1].Int())
							return values[0]
						}), scm.NewNil(), false, scm.NewNil(), nil, scm.NewNil(), nil)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s ordered RecSet IDs %v, want %v", phase, got, want)
					}
				}
			}
		})
	}
}

func TestReaderALegacyWidenedRangeKeepsNullArmAndOperandDomain(t *testing.T) {
	nullPoint := analyzedBoundary{col: "key", matcher: EqualMatcher,
		lowerInclusive: true, upperInclusive: true}
	nonNullPoint := analyzedBoundary{col: "key", matcher: EqualMatcher,
		lower: scm.NewInt(0), upper: scm.NewInt(0), lowerInclusive: true, upperInclusive: true}
	for _, reversed := range []bool{false, true} {
		left, right := nullPoint, nonNullPoint
		if reversed {
			left, right = right, left
		}
		// This is the actual general OR producer. Its candidate interval must
		// contain the NULL arm even though a strict <= source would reject it.
		access := runtimeScanAccess(widenBounds(analyzedBoundaries{left}, analyzedBoundaries{right}))
		idx := &StorageIndex{Cols: []string{"key"}}
		indexBounds := newScanIndexBounds(access)
		_, last, sorted, unbounded := idx.boundKernel(access, 1)
		var got []scm.Scmer
		for _, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(-1), scm.NewInt(0), scm.NewInt(1)} {
			if ok, _ := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded,
				access.boundaryLowerInclusive(0), access.boundaryUpperInclusive(0), func(int) scm.Scmer { return value }); ok {
				got = append(got, value)
			}
		}
		if want := []scm.Scmer{scm.NewNil(), scm.NewInt(-1), scm.NewInt(0)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("OR reversed=%v candidates %v, want %v", reversed, got, want)
		}
	}
	for _, batched := range []bool{false, true} {
		for _, permissive := range []bool{false, true} {
			upper := 0
			if batched {
				upper = -2
			}
			schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1),
				newScanBoundarySpec("key", RangeMatcher, -1, upper, false, true,
					"", permissive, -1, nil, nil, "", false)})
			access, ok := scanAccessFromScheme(schema, []scm.Scmer{scm.NewNil()}, nil)
			if !ok {
				t.Fatal("runtime NULL boundary rejected before admission")
			}
			impossible := access.impossible()
			if batched {
				impossible = access.impossibleBatch(1, []scm.Scmer{scm.NewNil()}, 0)
			}
			// The legacy range operand domain is intentionally unchanged:
			// old range admission ignored its equality-only nullSafe flag.
			if !impossible {
				t.Fatalf("legacy batch=%v nullSafe=%v lost its NULL operand rejection", batched, permissive)
			}
		}
	}
}

func TestReaderARangeNullAdmissionKeepsOriginalTransactionVisibility(t *testing.T) {
	tbl := readerARangeNullTable(t, "test_reader_a_range_null_original_tx")
	access := readerAComparisonRangeAccess(analyzedBoundaries{
		{col: "tenant", matcher: EqualMatcher, lower: scm.NewInt(1), upper: scm.NewInt(1),
			lowerInclusive: true, upperInclusive: true},
		{col: "key", matcher: RangeMatcher, upper: scm.NewInt(0), upperInclusive: true},
	})
	read := func(tx *TxContext) []int64 {
		result := tbl.scan(tx, scm.NewSlice(access.schema), access.values, nil,
			scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id"},
			scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				return scm.NewSlice(append(values[0].Slice(), values[1]))
			}), scm.NewSlice(nil), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				return scm.NewSlice(append(values[0].Slice(), values[1].Slice()...))
			}), false)
		var ids []int64
		for _, value := range result.Slice() {
			ids = append(ids, value.Int())
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids
	}
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	observer := NewTxContext(TxACID)
	defer observer.Rollback()
	if got := read(tx); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Fatalf("initial original-T rows %v", got)
	}
	tbl.Insert([]string{"id", "tenant", "key"}, [][]scm.Scmer{
		{scm.NewInt(10), scm.NewInt(1), scm.NewNil()},
		{scm.NewInt(11), scm.NewInt(1), scm.NewInt(0)},
	}, nil, scm.NewNil(), false, nil, tx)
	if got := read(tx); !reflect.DeepEqual(got, []int64{2, 3, 11}) {
		t.Fatalf("original-T fresh private range rows %v", got)
	}
	if got := read(observer); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Fatalf("private rows leaked to observer: %v", got)
	}
	// The initial fixture is delta-only and its third insertion is logical ID3.
	// Reuse the native deletion-mask owner; no index or candidate row is deleted.
	shard := tbl.ActiveShards()[0]
	tx.AddToDeleteMask(shard, 2)
	if got := read(tx); !reflect.DeepEqual(got, []int64{2, 11}) {
		t.Fatalf("original-T own deletion lost: %v", got)
	}
	tx.Rollback()
	if got := read(observer); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Fatalf("rollback did not restore range rows: %v", got)
	}
}

func TestReaderAPhysicalOrderCandidateRangeRetainsNullCoordinates(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"key"}}
	access := runtimeScanAccess(analyzedBoundaries{{col: "key", matcher: RangeMatcher,
		nullSafe: true, upper: scm.NewInt(0), upperInclusive: true}})
	indexBounds := newScanIndexBounds(access)
	_, last, sorted, unbounded := idx.boundKernel(access, 1)
	var accepted []int
	for id, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(-1), scm.NewInt(0), scm.NewInt(1)} {
		if ok, _ := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded,
			false, true, func(int) scm.Scmer { return value }); ok {
			accepted = append(accepted, id)
		}
	}
	if want := []int{0, 1, 2}; !reflect.DeepEqual(accepted, want) {
		t.Fatalf("physical DESC invalidation candidate IDs %v, want %v", accepted, want)
	}
}

func TestReaderALegacyRangeDomainColdHotMainDeltaAndMixed(t *testing.T) {
	tbl := readerARangeNullTable(t, "test_reader_a_legacy_range_domain")
	want := []int64{1, 2, 3, 5, 6}
	for _, phase := range []string{"delta", "main", "mixed"} {
		if phase == "main" {
			RebuildTable(tbl, true, false, nil)
		}
		if phase == "mixed" {
			tbl.Insert([]string{"id", "tenant", "key"}, [][]scm.Scmer{
				{scm.NewInt(7), scm.NewInt(1), scm.NewNil()},
				{scm.NewInt(8), scm.NewInt(1), scm.NewInt(0)},
			}, nil, scm.NewNil(), false, nil)
			want = append(want, 7, 8)
		}
		for _, force := range []bool{false, true, true} {
			got := readerACollectRangeNullIDs(t, tbl.ActiveShards()[0], false, force, false, false)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("legacy %s force=%v candidate IDs %v, want %v", phase, force, got, want)
			}
		}
	}
}

func TestReaderALegacyAndStrictAccessReuseNativeIndexWithoutMixingDomains(t *testing.T) {
	tbl := readerARangeNullTable(t, "test_reader_a_reused_range_proof")
	RebuildTable(tbl, true, false, nil)
	for _, strict := range []bool{false, true, false, true} {
		want := []int64{1, 2, 3, 5, 6}
		if strict {
			want = []int64{2, 3, 6}
		}
		got := readerACollectRangeNullIDs(t, tbl.ActiveShards()[0], false, true, false, strict)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("reused index strict=%v candidate IDs %v, want %v", strict, got, want)
		}
	}
}

func TestNativeOrderNullCursorRequiresInclusiveAscendingRelation(t *testing.T) {
	asc := scm.Collate(scm.NewString("bin"), scm.NewBool(false)).Func()
	desc := scm.Collate(scm.NewString("bin"), scm.NewBool(true)).Func()
	start := scanBoundaryBox{analyzer: RangeMatcher, lowerSlot: 0, upperSlot: -1,
		lowerInclusive: true, nullSafe: true, collation: "bin", order: asc, orderMetadata: "bin:asc"}
	if start.rejectsNullOperand() {
		t.Fatal("inclusive ascending cursor rejected its initial key")
	}
	for name, change := range map[string]func(*scanBoundaryBox){
		"strict":     func(b *scanBoundaryBox) { b.strictComparison = true },
		"ordinary":   func(b *scanBoundaryBox) { b.nullSafe = false },
		"exclusive":  func(b *scanBoundaryBox) { b.lowerInclusive = false },
		"bounded":    func(b *scanBoundaryBox) { b.upperSlot = 1 },
		"missing":    func(b *scanBoundaryBox) { b.order = nil },
		"descending": func(b *scanBoundaryBox) { b.order = desc },
		"collation":  func(b *scanBoundaryBox) { b.collation = "unicode-string" },
		"metadata":   func(b *scanBoundaryBox) { b.orderMetadata = "bin:desc" },
	} {
		b := start
		change(&b)
		if !b.rejectsNullOperand() {
			t.Errorf("%s range accepted a NULL operand", name)
		}
	}
}
