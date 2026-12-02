/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func requireExactNumericValue(t *testing.T, got, want scm.Scmer) {
	t.Helper()
	switch {
	case want.IsNil():
		if !got.IsNil() {
			t.Fatal("numeric compression changed NULL")
		}
	case want.IsInt():
		if !got.IsInt() || got.Int() != want.Int() {
			t.Fatalf("native int64 changed: got %v, want %v", got, want)
		}
	case want.IsFloat():
		if got.IsNil() || (!got.IsFloat() && !got.IsInt()) || math.Float64bits(got.Float()) != math.Float64bits(want.Float()) {
			t.Fatalf("float64 bits changed: got %v, want %v", got, want)
		}
	default:
		t.Fatal("unsupported public numeric fixture")
	}
}

// Exercise the actual rescan protocol, including rejected-final-scale fallback.
// Each pass receives ORIGINAL values, never values decoded from a candidate.
func buildExactNumericFrom(t *testing.T, initial ColumnStorage, values []scm.Scmer) ColumnStorage {
	t.Helper()
	column := initial
	for pass := 0; pass < 4; pass++ {
		column.prepare()
		for i, value := range values {
			column.scan(uint32(i), value)
		}
		next := column.proposeCompression(uint32(len(values)))
		if next == nil {
			column.init(uint32(len(values)))
			for i, value := range values {
				column.build(uint32(i), value)
			}
			column.finish()
			for i, value := range values {
				requireExactNumericValue(t, column.GetValue(uint32(i)), value)
			}
			return column
		}
		column = next
	}
	t.Fatal("numeric codec selection did not terminate")
	return nil
}

func TestNumericCompressionPublicRebuildRegressions(t *testing.T) {
	profiles := []struct {
		name   string
		values []float64
	}{
		{"decimal-literals", []float64{0.29, 0.57, 0.58, 1.13, 1.16, 1.23, 2.26, 4.52, 12.57, 3.14}},
		{"negative-decimal-literals", []float64{-0.29, -0.57, -0.58, -1.13, -1.16, -1.23, -2.26, -4.52, -12.57, -3.14}},
		{"near-integer-and-large", []float64{1.0000000001, 2.0000000002, 3.0000000003, 4.0000000004, 5.0000000005, -1.0000000001, -2.0000000002, -3.0000000003, 1e20, -1e20, 9e20, -9e20}},
		{"signed-zero-and-tiny", []float64{math.Copysign(0, -1), 0, math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, 1e-100, -1e-100, 0.125, -0.125, 0.29, -0.29}},
		{"int64-edge-floats", []float64{0x1p63, -0x1p63, math.Nextafter(0x1p63, 0), math.Nextafter(-0x1p63, math.Inf(-1)), math.MaxFloat64, -math.MaxFloat64, 0.29, 0.57, 1e20, -1e20}},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			values := make([]scm.Scmer, 0, len(profile.values)+1)
			for _, value := range profile.values {
				values = append(values, scm.NewFloat(value))
			}
			values = append(values, scm.NewNil())
			column := buildExactNumericFrom(t, new(StorageSCMER), values)
			// Existing format dispatch, actual persisted codec reload, then
			// recompression must preserve the original values each time.
			for generation := 0; generation < 3; generation++ {
				column = serializeDeserialize(column)
				if column == nil {
					t.Fatal("existing codec format could not reload")
				}
				decoded := make([]scm.Scmer, len(values))
				for i, want := range values {
					decoded[i] = column.GetValue(uint32(i))
					requireExactNumericValue(t, decoded[i], want)
				}
				column = buildExactNumericFrom(t, new(StorageSCMER), decoded)
			}
		})
	}
}

func TestDecimalFinalScaleRevalidatesOriginalValues(t *testing.T) {
	// The explicit proposed scale represents the COLUMN minimum selected by a
	// prior scan. No correctness claim may come from per-value scale discovery.
	values := []scm.Scmer{
		scm.NewFloat(0.29), scm.NewFloat(0.57), scm.NewFloat(0.58),
		scm.NewFloat(1.13), scm.NewFloat(1.16), scm.NewFloat(1.23),
		scm.NewFloat(2.26), scm.NewFloat(4.52), scm.NewFloat(12.57), scm.NewFloat(3.14),
	}
	proposed := &StorageDecimal{scaleExp: -2}
	proposed.prepare()
	for i, value := range values {
		proposed.scan(uint32(i), value)
	}
	if _, ok := proposed.proposeCompression(uint32(len(values))).(*StorageFloat); !ok {
		t.Fatal("inexact all-float final scale did not select existing float storage")
	}
	for _, exponent := range []int8{-15, -7, -3, -2, -1, 0, 1, 2, 18} {
		buildExactNumericFrom(t, &StorageDecimal{scaleExp: exponent}, values)
	}
}

func TestDecimalSafeIntegerMultiplesAndMixedNativeIntegers(t *testing.T) {
	for _, exponent := range []int8{1, 2, 18} {
		factor := pow10i[exponent]
		values := []scm.Scmer{scm.NewInt(-9 * factor), scm.NewInt(-factor), scm.NewInt(0), scm.NewInt(factor), scm.NewInt(9 * factor), scm.NewNil()}
		column := buildExactNumericFrom(t, &StorageDecimal{scaleExp: exponent}, values)
		decoded := serializeDeserialize(column)
		for i, value := range values {
			requireExactNumericValue(t, decoded.GetValue(uint32(i)), value)
		}
	}
	values := []scm.Scmer{
		scm.NewInt(math.MinInt64), scm.NewInt(math.MaxInt64),
		scm.NewInt(1<<53 + 1), scm.NewInt(-1<<53 - 1),
		scm.NewFloat(0.29), scm.NewFloat(0.57), scm.NewFloat(-0.58),
		scm.NewFloat(1e20), scm.NewFloat(-9e20), scm.NewFloat(math.Copysign(0, -1)),
		scm.NewFloat(math.SmallestNonzeroFloat64), scm.NewNil(),
	}
	for _, initial := range []ColumnStorage{new(StorageSCMER), &StorageDecimal{scaleExp: -2}, &StorageDecimal{scaleExp: 18}} {
		column := buildExactNumericFrom(t, initial, values)
		if _, narrowed := column.(*StorageFloat); narrowed {
			t.Fatal("native int64 fallback narrowed the column to float64")
		}
		column = serializeDeserialize(column)
		for i, value := range values {
			requireExactNumericValue(t, column.GetValue(uint32(i)), value)
		}
	}
}

func TestExactIntegralFloatFastPathRemainsAvailable(t *testing.T) {
	values := make([]scm.Scmer, 32)
	for i := range values {
		values[i] = scm.NewFloat(float64(i - 16))
	}
	column := buildExactNumericFrom(t, new(StorageSCMER), values)
	switch column.(type) {
	case *StorageInt, *StorageSeq:
	default:
		t.Fatalf("exact safe integral floats lost the integer fast path: %T", column)
	}
}

func TestNumericCodecDoesNotTurnNaNIntoNull(t *testing.T) {
	values := []scm.Scmer{
		scm.NewFloat(math.Float64frombits(0x7ff8000000000001)), scm.NewNil(),
		scm.NewFloat(0.29), scm.NewFloat(0.57), scm.NewFloat(0.58),
		scm.NewFloat(1.13), scm.NewFloat(1.16), scm.NewFloat(1.23),
		scm.NewFloat(2.26), scm.NewFloat(4.52), scm.NewFloat(12.57), scm.NewFloat(3.14),
	}
	// Unversioned persistent JSON has not acquired a nonfinite-number codec.
	// The new column frame must not silently broaden this older API contract.
	if _, err := scm.MarshalPersistentJSON(values[0]); err == nil {
		t.Fatal("historical persistent JSON unexpectedly accepted NaN")
	}
	for _, initial := range []ColumnStorage{new(StorageSCMER), &StorageDecimal{scaleExp: -2}} {
		column := buildExactNumericFrom(t, initial, values)
		if _, sentinel := column.(*StorageFloat); sentinel {
			t.Fatal("native NaN selected the NULL-sentinel float codec")
		}
		if column.GetValue(0).IsNil() || !column.GetValue(1).IsNil() {
			t.Fatal("NaN and NULL were conflated")
		}
		// Version4 has an explicit Float-bits record; a current scalar column
		// now preserves the exact payload instead of using historical JSON.
		restored := serializeDeserialize(column)
		for index, expected := range values {
			requireExactNumericValue(t, restored.GetValue(uint32(index)), expected)
		}
	}
}

func TestFiniteAndInfiniteFloatFallbackRoundtrip(t *testing.T) {
	values := []scm.Scmer{
		scm.NewFloat(math.Inf(1)), scm.NewFloat(math.Inf(-1)),
		scm.NewFloat(0.29), scm.NewFloat(0.57), scm.NewFloat(0.58),
		scm.NewFloat(1.13), scm.NewFloat(1.16), scm.NewFloat(1.23),
		scm.NewFloat(2.26), scm.NewFloat(4.52), scm.NewFloat(12.57), scm.NewFloat(3.14),
	}
	column := buildExactNumericFrom(t, new(StorageSCMER), values)
	column = serializeDeserialize(column)
	for i, value := range values {
		requireExactNumericValue(t, column.GetValue(uint32(i)), value)
	}
}

func TestDecimalBuildRejectsAnUnprovedValue(t *testing.T) {
	column := &StorageDecimal{scaleExp: 1}
	column.prepare()
	column.scan(0, scm.NewInt(10))
	if column.proposeCompression(1) != nil {
		t.Fatal("exact multiple was refused")
	}
	column.init(1)
	// Existing builders replay a fixed source. A broken direct caller must
	// still fail closed if it builds a different, unsafe value after scan.
	requirePanic(t, func() { column.build(0, scm.NewFloat(0x1p63)) })
}

// Older scalar versions still refuse non-JSON NaN tokens. Only the explicit
// v4 Float record can supply a native nonfinite value; no old decoder guesses.
func TestHistoricalScalarJSONRejectsNonfiniteTokens(t *testing.T) {
	for _, version := range []byte{1, 2, 3} {
		var frame bytes.Buffer
		frame.WriteByte(version)
		if version != 1 {
			frame.WriteByte(1)
		}
		binary.Write(&frame, binary.LittleEndian, uint64(1))
		binary.Write(&frame, binary.LittleEndian, uint64(3))
		frame.WriteString("NaN")
		requirePanic(t, func() { new(storageSCMERExact).Deserialize(&frame) })
	}
}
