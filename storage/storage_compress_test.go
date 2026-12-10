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
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestAdaptiveBlobChoice(t *testing.T) {
	shared := blobChoiceText(17, 6000)
	for _, tc := range []struct {
		name string
		text func(int) string
		want int
	}{
		{"shared paragraphs", func(i int) string { return fmt.Sprintf("document %04d\n%s", i, shared) }, blobSampleValueLimit},
		{"shifted common paragraphs", func(i int) string { return strings.Repeat(" ", i%11) + fmt.Sprintf("document %04d\n%s", i, shared) }, blobSampleValueLimit},
		{"unrelated", func(i int) string { return blobChoiceText(uint64(i+1), 6000) }, maxInlineBlobBytes},
		{"only within-document repetition", func(i int) string { return strings.Repeat(blobChoiceText(uint64(i+1), 512), 12) }, maxInlineBlobBytes},
		{"identical blobs already deduplicate", func(int) string { return shared }, maxInlineBlobBytes},
		{"too large", func(int) string { return strings.Repeat(shared, 8) }, maxInlineBlobBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sample longTextSample
			for i := 0; i < 256; i++ {
				sample.offer(tc.text(i))
			}
			if got := sample.inlineLimit(); got != tc.want {
				t.Fatalf("inline limit %d, want %d", got, tc.want)
			}
			if sample.copied > blobSampleCopyLimit {
				t.Fatal("sample exceeded copy budget")
			}
		})
	}
}

func TestAdaptiveBlobSampleBudget(t *testing.T) {
	var sample longTextSample
	text := blobChoiceText(101, blobSampleValueLimit)
	for i := 0; i < 100000; i++ {
		sample.offer(text)
	}
	retained := 0
	for _, text := range sample.values {
		retained += len(text)
	}
	if retained > blobSampleSlots*blobSampleValueLimit || sample.copied > blobSampleCopyLimit {
		t.Fatal("reservoir exceeded its retained/copy budget")
	}
	if sample.seen != 100000 {
		t.Fatal("bounded copying stopped population accounting")
	}
}

func TestAdaptiveBlobAnalysisReleasedForMixedBSON(t *testing.T) {
	object, err := scm.NewBSONFromJSON(`{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	gen := func(i int) scm.Scmer {
		if i == 128 {
			return object
		}
		return scm.NewString(fmt.Sprintf("document %04d %s", i, strings.Repeat("shared paragraph ", 200)))
	}
	column := buildViaCompression(129, gen)
	storage, ok := column.(*StorageSCMER)
	if !ok {
		t.Fatalf("mixed BSON changed storage type: %T", column)
	}
	if storage.longSample != nil {
		t.Fatal("published mixed column retained sampling text")
	}
	verifyStorage(t, column, 129, gen)
}

func TestAdaptiveBlobSparseRoundtrip(t *testing.T) {
	shared := blobChoiceText(39, 6000)
	gen := func(i int) scm.Scmer {
		if i%3 != 0 {
			return scm.NewNil()
		}
		return scm.NewString(fmt.Sprintf("!sparse document %04d\n%s", i, shared))
	}
	column := buildViaCompression(300, gen)
	verifyStorage(t, column, 300, gen)
	verifyStorage(t, serializeDeserialize(column), 300, gen)
}

func TestAdaptiveBlobPipelineAndRoundtrip(t *testing.T) {
	shared := blobChoiceText(31, 6000)
	values := make([]scm.Scmer, 256)
	for i := range values {
		values[i] = scm.NewString(fmt.Sprintf("!document %04d\n%s", i, shared))
	}
	values[17] = scm.NewNil()
	column := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
	overlay, ok := column.(*OverlayBlob)
	if !ok {
		t.Fatalf("got %T", column)
	}
	if len(overlay.values) != 0 {
		t.Fatalf("shared documents still externalized: %d", len(overlay.values))
	}
	if overlay.extraInline != nil || overlay.inlineLimit != 0 {
		t.Fatal("published column retained analysis decisions")
	}
	for _, stored := range []ColumnStorage{column, serializeDeserialize(column)} {
		verifyStorage(t, stored, len(values), func(i int) scm.Scmer { return values[i] })
	}
}

func TestAdaptiveBlobInlineBudget(t *testing.T) {
	column := &OverlayBlob{Base: new(StorageString), inlineLimit: blobSampleValueLimit}
	values := make([]scm.Scmer, 300)
	shared := blobChoiceText(71, 16000)
	column.prepare()
	for i := range values {
		values[i] = scm.NewString(fmt.Sprintf("document %04d\n%s", i, shared))
		column.scan(uint32(i), values[i])
	}
	if column.extraInlineBytes > blobExtraInlineBudget {
		t.Fatal("additional inline bytes exceeded budget")
	}
	column.init(uint32(len(values)))
	for i, value := range values {
		column.build(uint32(i), value)
	}
	column.finish()
	if len(column.values) == 0 {
		t.Fatal("values beyond inline budget were not externalized")
	}
	verifyStorage(t, serializeDeserialize(column), len(values), func(i int) scm.Scmer { return values[i] })
}

// buildViaCompression runs the full compression pipeline:
// StorageSCMER.prepare → scan → proposeCompression → (new type).prepare → scan → init → build → finish
func buildViaCompression(n int, gen func(int) scm.Scmer) ColumnStorage {
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < n; i++ {
		s.scan(uint32(i), gen(i))
	}
	col := s.proposeCompression(uint32(n))
	if col == nil {
		// no compression proposed, use StorageSCMER directly
		s.init(uint32(n))
		for i := 0; i < n; i++ {
			s.build(uint32(i), gen(i))
		}
		s.finish()
		return s
	}
	// run proposed compression through its pipeline
	for {
		col.prepare()
		for i := 0; i < n; i++ {
			col.scan(uint32(i), gen(i))
		}
		col2 := col.proposeCompression(uint32(n))
		if col2 == nil {
			break
		}
		col = col2
	}
	col.init(uint32(n))
	for i := 0; i < n; i++ {
		col.build(uint32(i), gen(i))
	}
	col.finish()
	return col
}

// serializeDeserialize round-trips a storage through Serialize/Deserialize.
func serializeDeserialize(col ColumnStorage) ColumnStorage {
	var buf bytes.Buffer
	col.Serialize(&buf)
	data := buf.Bytes()
	if len(data) == 0 {
		return nil
	}
	magic := data[0]
	reader := bytes.NewReader(data[1:]) // first byte already consumed by dispatch
	t, ok := storages[magic]
	if !ok {
		return nil
	}
	newCol := reflect.New(t).Interface().(ColumnStorage)
	newCol.Deserialize(reader)
	return newCol
}

// verifyStorage checks that every value in the storage matches the generator.
func verifyStorage(t *testing.T, col ColumnStorage, n int, gen func(int) scm.Scmer) {
	t.Helper()
	for i := 0; i < n; i++ {
		got := col.GetValue(uint32(i))
		want := gen(i)
		if !scm.Equal(got, want) {
			t.Fatalf("GetValue(%d) = %v, want %v (storage type %T)", i, got, want, col)
		}
	}
}

// --- StorageInt tests ---

func TestCompressionDoesNotCollapseBooleanText(t *testing.T) {
	values := []scm.Scmer{scm.NewBool(true), scm.NewString("yes"), scm.NewString("3"), scm.NewString("view")}
	col := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
	for i, want := range values {
		got := col.GetValue(uint32(i))
		if scm.String(got) != scm.String(want) {
			t.Fatalf("row %d: got %v, want %v (%T)", i, got, want, col)
		}
	}
}

func TestStorageValueIdentity(t *testing.T) {
	pairs := [][2]scm.Scmer{
		{scm.NewInt(1 << 53), scm.NewInt((1 << 53) + 1)},
		{scm.NewFloat(0), scm.NewFloat(math.Copysign(0, -1))},
		{scm.NewFloat(math.Float64frombits(0x7ff8000000000001)), scm.NewFloat(math.Float64frombits(0x7ff8000000000002))},
		{scm.NewInt(1), scm.NewFloat(1)},
		{scm.NewBool(true), scm.NewString("true")},
		{scm.NewString("symbol"), scm.NewSymbol("symbol")},
	}
	for _, pair := range pairs {
		if !storageValueEqual(pair[0], pair[0]) || storageValueEqual(pair[0], pair[1]) || storageValueEqual(pair[1], pair[0]) {
			t.Fatalf("storage identity merged distinct scalar representations: %v / %v", pair[0], pair[1])
		}
	}
}

func TestEnumPreservesDistinctScalarValues(t *testing.T) {
	values := []scm.Scmer{scm.NewBool(true), scm.NewString("view"), scm.NewInt(1), scm.NewString("1"), scm.NewBool(false), scm.NewInt(0), scm.NewNil(), scm.NewString("")}
	col := buildEnum(256, func(i int) scm.Scmer { return values[i%len(values)] })
	for _, stored := range []ColumnStorage{col, serializeDeserialize(col)} {
		for i := 0; i < 256; i++ {
			got, want := stored.GetValue(uint32(i)), values[i%len(values)]
			if got.GetTag() != want.GetTag() || scm.String(got) != scm.String(want) {
				t.Fatalf("row %d: got %v (tag %d), want %v (tag %d)", i, got, got.GetTag(), want, want.GetTag())
			}
		}
	}
}

func TestStorageIntPipeline(t *testing.T) {
	// Build StorageInt directly (bypass proposeCompression heuristics)
	n := 200
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i * 3)) }
	col := new(StorageInt)
	col.prepare()
	for i := 0; i < n; i++ {
		col.scan(uint32(i), gen(i))
	}
	col.init(uint32(n))
	for i := 0; i < n; i++ {
		col.build(uint32(i), gen(i))
	}
	col.finish()
	verifyStorage(t, col, n, gen)
}

func TestStorageIntWithNull(t *testing.T) {
	// Build StorageInt directly with NULL values
	n := 100
	gen := func(i int) scm.Scmer {
		if i%10 == 0 {
			return scm.NewNil()
		}
		return scm.NewInt(int64(i))
	}
	col := new(StorageInt)
	col.prepare()
	for i := 0; i < n; i++ {
		col.scan(uint32(i), gen(i))
	}
	col.init(uint32(n))
	for i := 0; i < n; i++ {
		col.build(uint32(i), gen(i))
	}
	col.finish()
	verifyStorage(t, col, n, gen)
}

func TestStorageIntNegative(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i) - 50) }
	col := new(StorageInt)
	col.prepare()
	for i := 0; i < n; i++ {
		col.scan(uint32(i), gen(i))
	}
	col.init(uint32(n))
	for i := 0; i < n; i++ {
		col.build(uint32(i), gen(i))
	}
	col.finish()
	verifyStorage(t, col, n, gen)
}

func TestStorageIntLargeValues(t *testing.T) {
	n := 50
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i)*1000000000 + 999999999) }
	col := buildViaCompression(n, gen)
	verifyStorage(t, col, n, gen)
}

func TestStorageIntSerializeRoundtrip(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer {
		if i == 50 {
			return scm.NewNil()
		}
		return scm.NewInt(int64((i*17 + 5) % 300))
	}
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

// --- StorageFloat tests ---

func TestStorageFloatPipeline(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewFloat(float64(i) * math.Pi) }
	col := new(StorageFloat)
	col.prepare()
	for i := 0; i < n; i++ {
		col.scan(uint32(i), gen(i))
	}
	col.init(uint32(n))
	for i := 0; i < n; i++ {
		col.build(uint32(i), gen(i))
	}
	col.finish()
	verifyStorage(t, col, n, gen)
}

func TestStorageFloatWithNaN(t *testing.T) {
	n := 50
	gen := func(i int) scm.Scmer {
		if i%5 == 0 {
			return scm.NewNil()
		}
		return scm.NewFloat(float64(i) * 1.5)
	}
	col := buildViaCompression(n, gen)
	verifyStorage(t, col, n, gen)
}

func TestStorageFloatSerializeRoundtrip(t *testing.T) {
	n := 50
	gen := func(i int) scm.Scmer {
		if i%7 == 0 {
			return scm.NewNil()
		}
		return scm.NewFloat(float64(i) * 2.718)
	}
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

// --- StorageString tests ---

func TestStorageStringDictPipeline(t *testing.T) {
	vals := []string{"alpha", "beta", "gamma", "delta"}
	n := 200
	gen := func(i int) scm.Scmer { return scm.NewString(vals[i%4]) }
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageString); !ok {
		t.Fatalf("expected *StorageString, got %T", col)
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageStringNodictPipeline(t *testing.T) {
	// Many unique strings → nodict mode
	n := 200
	gen := func(i int) scm.Scmer {
		return scm.NewString(fmt.Sprintf("unique_value_%d", i))
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageString); !ok {
		t.Fatalf("expected *StorageString, got %T", col)
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageStringWithNull(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer {
		if i%5 == 0 {
			return scm.NewNil()
		}
		return scm.NewString(fmt.Sprintf("val_%d", i%10))
	}
	col := buildViaCompression(n, gen)
	verifyStorage(t, col, n, gen)
}

func TestStorageStringSerializeRoundtrip(t *testing.T) {
	vals := []string{"Berlin", "Munich", "Hamburg", "Cologne"}
	n := 100
	gen := func(i int) scm.Scmer {
		if i%10 == 0 {
			return scm.NewNil()
		}
		return scm.NewString(vals[i%4])
	}
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

// --- StorageDecimal tests ---

func TestDecimalHelpers(t *testing.T) {
	// trailingZeroPow10
	cases := []struct {
		v   int64
		exp int8
	}{
		{0, math.MaxInt8},
		{100, 2},
		{1550, 1},
		{7, 0},
		{-100, 2},
		{-7, 0},
		{1000000, 6},
	}
	for _, tc := range cases {
		got := trailingZeroPow10(tc.v)
		if got != tc.exp {
			t.Errorf("trailingZeroPow10(%d) = %d, want %d", tc.v, got, tc.exp)
		}
	}

	// isCloseToInt
	if !isCloseToInt(3.0) {
		t.Error("isCloseToInt(3.0) should be true")
	}
	if isCloseToInt(3.5) {
		t.Error("isCloseToInt(3.5) should be false")
	}
	if !isCloseToInt(1e15) {
		t.Error("isCloseToInt(1e15) should be true")
	}

	// detectFloatScale
	scaleTests := []struct {
		f   float64
		exp int8
	}{
		{0.0, math.MaxInt8},
		{math.Copysign(0, -1), math.MinInt8},
		{100.0, 2},
		{7.0, 0},
		{3.5, -1},
		{12.57, -2},
	}
	for _, tc := range scaleTests {
		got := detectFloatScale(tc.f)
		if got != tc.exp {
			t.Errorf("detectFloatScale(%v) = %d, want %d", tc.f, got, tc.exp)
		}
	}
}

func TestStorageDecimalPipeline(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewFloat(float64(i) * 0.01) }
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageDecimal); !ok {
		t.Fatalf("expected *StorageDecimal, got %T", col)
	}
	// verify with float tolerance
	for i := 0; i < n; i++ {
		got := col.GetValue(uint32(i))
		want := float64(i) * 0.01
		if got.IsNil() {
			t.Fatalf("GetValue(%d) = nil, want %v", i, want)
		}
		diff := math.Abs(got.Float() - want)
		if diff > 1e-9 {
			t.Fatalf("GetValue(%d) = %v, want %v (diff=%e)", i, got.Float(), want, diff)
		}
	}
}

func TestStorageDecimalWithNull(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer {
		if i%10 == 0 {
			return scm.NewNil()
		}
		return scm.NewFloat(float64(i) * 0.1)
	}
	col := buildViaCompression(n, gen)
	for i := 0; i < n; i++ {
		got := col.GetValue(uint32(i))
		if i%10 == 0 {
			if !got.IsNil() {
				t.Fatalf("GetValue(%d) = %v, want nil", i, got)
			}
		} else {
			want := float64(i) * 0.1
			diff := math.Abs(got.Float() - want)
			if diff > 1e-9 {
				t.Fatalf("GetValue(%d) = %v, want %v", i, got.Float(), want)
			}
		}
	}
}

func TestStorageDecimalIntegerMultiples(t *testing.T) {
	// multiples of 100 → scaleExp=2
	n := 50
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i) * 100) }
	col := buildViaCompression(n, gen)
	if dec, ok := col.(*StorageDecimal); ok {
		if dec.scaleExp != 2 {
			t.Errorf("expected scaleExp=2, got %d", dec.scaleExp)
		}
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageDecimalSerializeRoundtrip(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewFloat(float64(i) * 0.01) }
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	for i := 0; i < n; i++ {
		got := col2.GetValue(uint32(i))
		want := float64(i) * 0.01
		diff := math.Abs(got.Float() - want)
		if diff > 1e-9 {
			t.Fatalf("after roundtrip: GetValue(%d) = %v, want %v", i, got.Float(), want)
		}
	}
}

// --- StorageSeq tests ---

func TestStorageSeqPipeline(t *testing.T) {
	// 0, 2, 4, 6, ... → single sequence with stride 2
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i) * 2) }
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageSeq); !ok {
		t.Fatalf("expected *StorageSeq, got %T", col)
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageSeqMultipleSequences(t *testing.T) {
	// Two sequences: 0-49 with stride 1, then 1000-1049 with stride 1
	n := 100
	gen := func(i int) scm.Scmer {
		if i < 50 {
			return scm.NewInt(int64(i))
		}
		return scm.NewInt(int64(i) + 950)
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageSeq); !ok {
		t.Fatalf("expected *StorageSeq, got %T", col)
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageSeqSerializeRoundtrip(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i) * 3) }
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

// --- StorageSparse tests ---

func TestStorageSparsePipeline(t *testing.T) {
	// >13% NULL → triggers sparse
	n := 100
	gen := func(i int) scm.Scmer {
		if i%5 != 0 {
			return scm.NewNil()
		}
		return scm.NewInt(int64(i))
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageSparse); !ok {
		t.Fatalf("expected *StorageSparse, got %T", col)
	}
	verifyStorage(t, col, n, gen)
}

func TestStorageSparseEdgeCases(t *testing.T) {
	// First and last elements non-null
	n := 100
	gen := func(i int) scm.Scmer {
		if i == 0 || i == n-1 {
			return scm.NewInt(int64(i))
		}
		return scm.NewNil()
	}
	col := buildViaCompression(n, gen)
	verifyStorage(t, col, n, gen)
}

func TestStorageSparseSerializeRoundtrip(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer {
		if i%7 != 0 {
			return scm.NewNil()
		}
		return scm.NewInt(int64(i) * 10)
	}
	col := buildViaCompression(n, gen)
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

// --- StorageEnum serialization round-trip ---

func TestStorageEnumSerializeRoundtrip(t *testing.T) {
	n := 1000
	gen := func(i int) scm.Scmer {
		if i%100 == 99 {
			return scm.NewInt(1)
		}
		return scm.NewInt(0)
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageEnum); !ok {
		t.Fatalf("expected *StorageEnum, got %T", col)
	}
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	verifyStorage(t, col2, n, gen)
}

func TestStorageEnumStringSymbols(t *testing.T) {
	// 3 string symbols, skewed → should use StorageEnum
	n := 1000
	gen := func(i int) scm.Scmer {
		v := i % 100
		if v < 90 {
			return scm.NewString("common")
		}
		if v < 98 {
			return scm.NewString("rare")
		}
		return scm.NewString("ultra_rare")
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageEnum); !ok {
		t.Fatalf("expected *StorageEnum, got %T", col)
	}
	verifyStorage(t, col, n, gen)
	// also test serialization
	col2 := serializeDeserialize(col)
	verifyStorage(t, col2, n, gen)
}

// --- StorageSCMER proposeCompression decision tests ---

func TestProposeCompressionFloatOrDecimal(t *testing.T) {
	// Floats should produce StorageFloat or StorageDecimal (depending on precision detection)
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		s.scan(uint32(i), scm.NewFloat(float64(i)*math.Pi))
	}
	result := s.proposeCompression(100)
	switch result.(type) {
	case *StorageFloat, *StorageDecimal:
		// both acceptable
	default:
		t.Errorf("floats: expected *StorageFloat or *StorageDecimal, got %T", result)
	}
}

func TestProposeCompressionIntOrSeq(t *testing.T) {
	// Linear integers may produce StorageInt or StorageSeq
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		s.scan(uint32(i), scm.NewInt(int64(i*7+3)))
	}
	result := s.proposeCompression(100)
	switch result.(type) {
	case *StorageInt, *StorageSeq:
		// both acceptable
	default:
		t.Errorf("integers: expected *StorageInt or *StorageSeq, got %T", result)
	}
}

func TestProposeCompressionSeq(t *testing.T) {
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		s.scan(uint32(i), scm.NewInt(int64(i*5)))
	}
	result := s.proposeCompression(100)
	if _, ok := result.(*StorageSeq); !ok {
		t.Errorf("sequential integers: expected *StorageSeq, got %T", result)
	}
}

func TestProposeCompressionSparse(t *testing.T) {
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		if i%4 == 0 {
			s.scan(uint32(i), scm.NewInt(int64(i)))
		} else {
			s.scan(uint32(i), scm.NewNil())
		}
	}
	result := s.proposeCompression(100)
	if _, ok := result.(*StorageSparse); !ok {
		t.Errorf("75%% NULL: expected *StorageSparse, got %T", result)
	}
}

func TestProposeCompressionDecimal(t *testing.T) {
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		s.scan(uint32(i), scm.NewFloat(float64(i)*0.01))
	}
	result := s.proposeCompression(100)
	if _, ok := result.(*StorageDecimal); !ok {
		t.Errorf("two-decimal floats: expected *StorageDecimal, got %T", result)
	}
}

func TestProposeCompressionString(t *testing.T) {
	s := new(StorageSCMER)
	s.prepare()
	for i := 0; i < 100; i++ {
		s.scan(uint32(i), scm.NewString(fmt.Sprintf("item_%d", i)))
	}
	result := s.proposeCompression(100)
	if _, ok := result.(*StorageString); !ok {
		t.Errorf("strings: expected *StorageString, got %T", result)
	}
}

// --- GetCachedReader tests for all types ---

func TestGetCachedReaderReturnsSelf(t *testing.T) {
	types := []struct {
		name string
		col  ColumnStorage
	}{
		{"StorageSCMER", &StorageSCMER{values: []scm.Scmer{scm.NewInt(1)}}},
		{"StorageInt", &StorageInt{}},
		{"StorageFloat", &StorageFloat{}},
		{"StorageString", &StorageString{}},
		{"StorageSeq", &StorageSeq{}},
		{"StorageSparse", &StorageSparse{}},
		{"StorageDecimal", &StorageDecimal{}},
		{"OverlayBlob", &OverlayBlob{}},
	}
	for _, tc := range types {
		reader := tc.col.GetCachedReader(ReadCompressed)
		if reader != ColumnReader(tc.col) {
			t.Errorf("%s.GetCachedReader(ReadCompressed) should return self", tc.name)
		}
	}
}

// --- ComputeSize tests ---

func TestComputeSizeNonZero(t *testing.T) {
	n := 100
	gen := func(i int) scm.Scmer { return scm.NewInt(int64(i)) }
	col := buildViaCompression(n, gen)
	sz := col.ComputeSize()
	if sz == 0 {
		t.Errorf("ComputeSize() returned 0 for %T", col)
	}
}

func TestComputeSizeAllTypes(t *testing.T) {
	tests := []struct {
		name string
		gen  func(int) scm.Scmer
	}{
		{"Int", func(i int) scm.Scmer { return scm.NewInt(int64(i * 7)) }},
		{"Float", func(i int) scm.Scmer { return scm.NewFloat(float64(i) * math.Pi) }},
		{"String", func(i int) scm.Scmer { return scm.NewString(fmt.Sprintf("s%d", i%10)) }},
		{"Decimal", func(i int) scm.Scmer { return scm.NewFloat(float64(i) * 0.01) }},
	}
	for _, tc := range tests {
		col := buildViaCompression(100, tc.gen)
		sz := col.ComputeSize()
		if sz == 0 {
			t.Errorf("%s: ComputeSize() returned 0 for %T", tc.name, col)
		}
	}
}

// --- String() description tests ---

func TestStringDescriptions(t *testing.T) {
	tests := []struct {
		name string
		gen  func(int) scm.Scmer
	}{
		{"Int", func(i int) scm.Scmer { return scm.NewInt(int64(i)) }},
		{"Float", func(i int) scm.Scmer { return scm.NewFloat(float64(i) * math.Pi) }},
		{"String", func(i int) scm.Scmer { return scm.NewString(fmt.Sprintf("s%d", i%10)) }},
	}
	for _, tc := range tests {
		col := buildViaCompression(100, tc.gen)
		s := col.String()
		if s == "" {
			t.Errorf("%s: String() returned empty for %T", tc.name, col)
		}
	}
}

// --- Constish edge case: all-zeros + NULLs ---

func TestConstishZerosAndNulls(t *testing.T) {
	// Reproduces the Constish test case: 27 zeros, 3 NULLs at positions 0, 10, 20
	n := 30
	gen := func(i int) scm.Scmer {
		if i == 0 || i == 10 || i == 20 {
			return scm.NewNil()
		}
		return scm.NewInt(0)
	}
	col := buildViaCompression(n, gen)
	if _, ok := col.(*StorageEnum); !ok {
		t.Fatalf("expected *StorageEnum, got %T", col)
	}
	verifyStorage(t, col, n, gen)

	// Also test serialize roundtrip
	col2 := serializeDeserialize(col)
	if col2 == nil {
		t.Fatal("deserialization returned nil")
	}
	t.Logf("After roundtrip: %T (%s)", col2, col2.String())
	verifyStorage(t, col2, n, gen)
}

func TestStorageSCMERBufferedSerializationKeepsExactFraming(t *testing.T) {
	text := strings.Repeat("<catalog>&\"\nGröße", 1000)
	storage := &StorageSCMER{values: []scm.Scmer{scm.NewString(text), scm.NewInt(42), scm.NewNil()}}
	var serialized bytes.Buffer
	storage.Serialize(&serialized)
	// Current magic/version, little-endian count and exact value lengths. Include
	// a value larger than the buffer to cover both streamed and final writes.
	want := []byte{3, 4, 4, 3, 0, 0, 0, 0, 0, 0, 0}
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range [][]byte{encoded, []byte("42"), []byte("null")} {
		want = append(want, 0) // persistent JSON record; Float uses kind 1
		want = binary.LittleEndian.AppendUint64(want, uint64(len(value)))
		want = append(want, value...)
	}
	if !bytes.Equal(serialized.Bytes(), want) {
		t.Fatal("buffering changed exact SCMER framing or JSON escaping")
	}
}

type scmerFailedWriter struct{}

func (scmerFailedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStorageSCMERBufferedSerializationPropagatesWriteFailure(t *testing.T) {
	defer func() {
		if failure := recover(); failure != io.ErrClosedPipe {
			t.Fatalf("serialization failure = %v, want closed pipe", failure)
		}
	}()
	storage := &StorageSCMER{values: []scm.Scmer{scm.NewString("buffered tail")}}
	storage.Serialize(scmerFailedWriter{})
}

func TestStorageSCMERPreservesBSONTag(t *testing.T) {
	value, err := scm.NewBSONFromJSON(`{"name":"Ada","values":[1,true,null]}`)
	if err != nil {
		t.Fatal(err)
	}
	storage := &StorageSCMER{values: []scm.Scmer{value, scm.NewNil()}}
	var serialized bytes.Buffer
	storage.Serialize(&serialized)
	if magic, err := serialized.ReadByte(); err != nil || magic != 3 {
		t.Fatalf("magic = %d, err=%v; want 3", magic, err)
	}
	if remaining := serialized.Bytes(); len(remaining) == 0 || remaining[0] != storageExactScalarVersion {
		t.Fatalf("missing exact-scalar format current version: %x", remaining)
	}

	var decoded storageSCMERExact
	if count := decoded.Deserialize(&serialized); count != 2 {
		t.Fatalf("decoded count = %d, want 2", count)
	}
	if got := decoded.GetValue(0); !got.IsBSON() || got.String() != value.String() {
		t.Fatalf("BSON value lost its tag during SCMER roundtrip: tag=%d value=%s", got.GetTag(), got.String())
	}
	if !decoded.GetValue(1).IsNil() {
		t.Fatal("SQL NULL did not survive SCMER roundtrip")
	}
}

func TestStorageSCMERKeepsBSONUncompressed(t *testing.T) {
	value, err := scm.NewBSONFromJSON(`{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	storage := new(StorageSCMER)
	storage.prepare()
	storage.scan(0, value)
	storage.scan(1, scm.NewNil())
	if proposed := storage.proposeCompression(2); proposed != nil {
		t.Fatalf("BSON must remain in StorageSCMER, got %T", proposed)
	}
}

// Lists have neither a string nor a numeric encoding. A list column used to
// be proposed as StorageFloat and lost every value.
func TestCompressionKeepsListValues(t *testing.T) {
	list := func(items ...string) scm.Scmer {
		values := make([]scm.Scmer, len(items))
		for i, item := range items {
			values[i] = scm.NewString(item)
		}
		return scm.NewSlice(values)
	}
	for name, values := range map[string][]scm.Scmer{
		"distinct": {list("a"), list("b", "c"), list(), list("d"), list("e"), list("f"), list("g"), list("h"), list("i"), list("j")},
		"mixed":    {list("a"), scm.NewString("text"), scm.NewInt(3), list("b")},
		"sparse":   {list("a"), scm.NewNil(), scm.NewNil(), scm.NewNil()},
	} {
		t.Run(name, func(t *testing.T) {
			col := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
			for _, stored := range []ColumnStorage{col, serializeDeserialize(col)} {
				for i, want := range values {
					if got := stored.GetValue(uint32(i)); !scm.Equal(got, want) || got.IsSlice() != want.IsSlice() {
						t.Fatalf("%T row %d = %s, want %s", stored, i, scm.String(got), scm.String(want))
					}
				}
			}
		})
	}
}

// The upgrade fixture must survive compression and reopening bit for bit,
// including the sign of zero. Numeric equality alone cannot assert this.
func TestCompressionDecimalSignedZeroRoundtrip(t *testing.T) {
	values := []scm.Scmer{}
	for _, f := range []float64{12.5, -12.5, 0.01, -0.01, 99999.99, -99999.99, 0, math.Copysign(0, -1), 100, -100, 1.23, -1.23, 45.67, -45.67, 0.5, -0.5, 10.1, -10.1} {
		values = append(values, scm.NewFloat(f))
	}
	values = append(values, scm.NewNil(), scm.NewNil())
	negativeZero := scm.NewFloat(math.Copysign(0, -1))
	skewed := make([]scm.Scmer, 101)
	for i := range skewed {
		skewed[i] = negativeZero
	}
	skewed[100] = scm.NewFloat(0)
	for name, values := range map[string][]scm.Scmer{
		"decimal_fixture": values,
		"enum":            skewed,
		"constant":        {negativeZero},
		"both_zeros":      {scm.NewFloat(0), negativeZero},
		"integers":        {negativeZero, scm.NewInt(1), scm.NewInt(2), scm.NewInt(3), scm.NewInt(4), scm.NewInt(5), scm.NewInt(6), scm.NewInt(7), scm.NewInt(8)},
		"sparse":          {negativeZero, scm.NewInt(3), scm.NewNil(), scm.NewNil()},
	} {
		t.Run(name, func(t *testing.T) {
			col := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
			for _, stored := range []ColumnStorage{col, serializeDeserialize(col)} {
				for i, want := range values {
					got := stored.GetValue(uint32(i))
					if want.IsNil() {
						if !got.IsNil() {
							t.Errorf("%T row %d: want NULL, got %v", stored, i, got)
						}
						continue
					}
					if math.Float64bits(got.Float()) != math.Float64bits(want.Float()) {
						t.Errorf("%T row %d: got %g (%016x), want %g (%016x)", stored, i, got.Float(), math.Float64bits(got.Float()), want.Float(), math.Float64bits(want.Float()))
					}
				}
			}

		})
	}
}

// This fixture is the historical version1 byte framing, not a round trip
// through today's writer. Rebuilding it must keep values and consume no bytes
// belonging to the enclosing container.
func TestExactScalarV1CatalogCellsRemainReadable(t *testing.T) {
	payloads := []string{
		`{"scmer_date_v1":[1700000000,123456789,17]}`,
		`{"scmer_custom":8,"value":[1,"*"]}`,
		`{"$memcp.scmer":"bson-v1","type":16,"payload":"KgAAAA"}`,
		`null`,
	}
	var frame bytes.Buffer
	frame.WriteByte(1) // magic3 is already consumed by the enclosing reader
	if err := binary.Write(&frame, binary.LittleEndian, uint64(len(payloads))); err != nil {
		t.Fatal(err)
	}
	for _, payload := range payloads {
		if err := binary.Write(&frame, binary.LittleEndian, uint64(len(payload))); err != nil {
			t.Fatal(err)
		}
		frame.WriteString(payload)
	}
	frame.WriteByte(0xb5)
	var legacy storageSCMERExact
	if count := legacy.Deserialize(&frame); count != uint(len(payloads)) {
		t.Fatalf("historical scalar count = %d", count)
	}
	if trailer, err := frame.ReadByte(); err != nil || trailer != 0xb5 || frame.Len() != 0 {
		t.Fatalf("historical reader consumed enclosing trailer: %x (%v)", trailer, err)
	}
	check := func(storage ColumnStorage) {
		t.Helper()
		date := storage.GetValue(0)
		if !date.IsDate() || date.Int() != 1700000000 || date.DateNanosecond() != 123456789 || date.DateZone() != 17 {
			t.Fatal("historical date lost native identity, fraction or zone")
		}
		callable := storage.GetValue(1)
		if !callable.IsNativeFunc() || scm.Apply(callable, scm.NewInt(6), scm.NewInt(7)).Int() != 42 {
			t.Fatal("historical native callable changed its behavior")
		}
		value := storage.GetValue(2)
		if !value.IsBSON() {
			t.Fatal("historical BSON lost its native type")
		}
		typ, raw := value.BSONRaw()
		if typ != 16 || !bytes.Equal(raw, []byte{42, 0, 0, 0}) || !storage.GetValue(3).IsNil() {
			t.Fatal("historical BSON or NULL changed")
		}
	}
	check(&legacy)
	var rebuilt bytes.Buffer
	legacy.Serialize(&rebuilt)
	if magic, err := rebuilt.ReadByte(); err != nil || magic != 3 {
		t.Fatalf("rewritten scalar magic = %d (%v)", magic, err)
	}
	if rebuilt.Bytes()[0] != storageExactScalarVersion {
		t.Fatal("rebuild reused the retired version1 writer")
	}
	var current storageSCMERExact
	current.Deserialize(&rebuilt)
	check(&current)
}

// Balanced native Boolean columns cannot pass through a numeric codec. The
// admission boundary for replicated catalogs requires their original kind.
func TestCompressionPreservesBooleanValues(t *testing.T) {
	skewed := make([]scm.Scmer, 128)
	for i := range skewed {
		skewed[i] = scm.NewBool(i != 127)
	}
	for name, values := range map[string][]scm.Scmer{
		"false_constant": {scm.NewBool(false), scm.NewBool(false)},
		"true_constant":  {scm.NewBool(true), scm.NewBool(true)},
		"balanced":       {scm.NewBool(true), scm.NewBool(false)},
		"skewed":         skewed,
		"nullable":       {scm.NewBool(false), scm.NewNil(), scm.NewBool(true), scm.NewNil()},
		"mixed_float":    {scm.NewBool(true), scm.NewBool(false), scm.NewFloat(3.25), scm.NewFloat(-2.5)},
		"mixed_integer":  {scm.NewBool(false), scm.NewBool(true), scm.NewInt(0), scm.NewInt(1), scm.NewInt(1<<53 + 1)},
	} {
		t.Run(name, func(t *testing.T) {
			column := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
			assertMixedTextScalarReaders(t, column, values)
			restored := serializeDeserialize(column)
			if restored == nil {
				t.Fatal("Boolean column did not serialize through an existing reader")
			}
			assertMixedTextScalarReaders(t, restored, values)
		})
	}
}

// Empty immutable columns have no valid scalar row. Their bulk readers must
// still preserve the caller buffer, including after both writer/read cycles.
func TestBuildEmptyColumnBulkReadersAndReopen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(*testing.T) ColumnStorage
	}{
		{"scalar", func(t *testing.T) ColumnStorage {
			return buildColumnStorage(0, nil, true, func(func(uint32, scm.Scmer)) {})
		}},
		{"packed date", func(t *testing.T) ColumnStorage {
			return buildNativeDateColumn(0, 0, func(uint32) scm.Scmer {
				t.Fatal("empty date storage requested a row value")
				return scm.NewNil()
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			column := tc.build(t)
			for generation := 0; generation < 3; generation++ {
				if column == nil {
					t.Fatal("empty column lost its persisted reader")
				}
				// Production loaders finalize a reconstructed storage before use.
				column.finish()
				if getter, ok := column.(storageJITValueProvider); !ok || getter.GetJITGetValue() != nil {
					t.Fatalf("generation %d compiled a scalar getter for no rows", generation)
				}
				if getter, ok := column.(storageJITRangeProvider); !ok || getter.GetJITGetValueRange() != nil {
					t.Fatalf("generation %d compiled a range getter for no rows", generation)
				}
				if getter, ok := column.(storageJITMultiProvider); !ok || getter.GetJITGetValueMulti() != nil {
					t.Fatalf("generation %d compiled a multi getter for no rows", generation)
				}
				reader := column.GetCachedReader(ReadAuto)
				for _, stride := range []int{-1, 0, 1, 3} {
					want := []scm.Scmer{scm.NewString("untouched"), scm.NewInt(9007199254740993), scm.NewNil()}
					got := append([]scm.Scmer(nil), want...)
					reader.GetValueRange(0, 0, got, stride)
					reader.GetValueMulti(nil, got, stride)
					for i := range want {
						if !storageValueEqual(got[i], want[i]) {
							t.Fatalf("generation %d stride %d overwrote empty output slot %d", generation, stride, i)
						}
					}
				}
				column = serializeDeserialize(column)
			}
		})
	}
}

func TestBuildNonemptyColumnRetainsExactScalarValues(t *testing.T) {
	values := []scm.Scmer{scm.NewInt(9007199254740993), scm.NewFloat(math.Copysign(0, -1)),
		scm.NewBool(true), scm.NewString("Größe\x00🚀"), scm.NewNil()}
	column := buildColumnStorage(uint32(len(values)), nil, true, func(emit func(uint32, scm.Scmer)) {
		for i, value := range values {
			emit(uint32(i), value)
		}
	})
	for generation := 0; generation < 3; generation++ {
		if column == nil {
			t.Fatal("nonempty column lost its persisted reader")
		}
		reader := column.GetCachedReader(ReadAuto)
		for i, want := range values {
			if got := reader.GetValue(uint32(i)); !storageValueEqual(got, want) {
				t.Fatalf("generation %d scalar slot %d changed its exact native value", generation, i)
			}
		}
		got := make([]scm.Scmer, len(values)*2)
		reader.GetValueRange(0, uint32(len(values)), got, 2)
		for i, want := range values {
			if !storageValueEqual(got[i*2], want) || !got[i*2+1].IsNil() {
				t.Fatalf("generation %d strided range slot %d changed value or padding", generation, i)
			}
		}
		positions := []uint32{4, 0, 0, 1, 3, 2}
		got = make([]scm.Scmer, len(positions)*2)
		reader.GetValueMulti(positions, got, 2)
		for i, position := range positions {
			if !storageValueEqual(got[i*2], values[position]) || !got[i*2+1].IsNil() {
				t.Fatalf("generation %d repeated multi slot %d changed value or padding", generation, i)
			}
		}
		column = serializeDeserialize(column)
	}
}
