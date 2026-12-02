// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import (
	"fmt"
	"math"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Date fractions may have distinct heap backing after a real decode. Native
// date identity is exactly seconds, nanoseconds and zone; pointer reuse is not
// part of the persisted value contract. All other scalar checks stay exact.
func mixedTextScalarReaderValueEqual(got, want scm.Scmer) bool {
	if got.IsDate() && want.IsDate() {
		return got.Int() == want.Int() && got.DateNanosecond() == want.DateNanosecond() && got.DateZone() == want.DateZone()
	}
	return storageValueEqual(got, want)
}

func TestMixedScalarReaderDateOracle(t *testing.T) {
	want := scm.NewDateNanoWithZone(-1, 999999999, 2047)
	if !mixedTextScalarReaderValueEqual(scm.NewDateNanoWithZone(-1, 999999999, 2047), want) {
		t.Fatal("an independently decoded date with identical complete parts was rejected")
	}
	for _, changed := range []scm.Scmer{
		scm.NewDateNanoWithZone(0, 999999999, 2047),
		scm.NewDateNanoWithZone(-1, 999999998, 2047),
		scm.NewDateNanoWithZone(-1, 999999999, 2046),
		scm.NewInt(-1), scm.NewFloat(-0.000000001), scm.NewNil(),
	} {
		if mixedTextScalarReaderValueEqual(changed, want) || mixedTextScalarReaderValueEqual(want, changed) {
			t.Fatal("date oracle accepted changed seconds/nanos/zone or scalar tag")
		}
	}
}

func assertMixedTextScalarReaders(t *testing.T, column ColumnStorage, values []scm.Scmer) {
	t.Helper()
	check := func(got, want scm.Scmer, location string) {
		if !mixedTextScalarReaderValueEqual(got, want) {
			t.Fatalf("%T %s changed native scalar %v (tag%d) to %v (tag%d)", column, location, want, want.GetTag(), got, got.GetTag())
		}
	}
	for i, want := range values {
		check(column.GetValue(uint32(i)), want, fmt.Sprintf("direct row%d", i))
	}
	reader := column.GetCachedReader(ReadCompressed)
	defer ReleaseColumnReader(reader)
	for i, want := range values {
		check(reader.GetValue(uint32(i)), want, fmt.Sprintf("reader row%d", i))
	}
	sentinel := scm.NewString("untouched-stride")
	contiguous := make([]scm.Scmer, 2*len(values))
	for i := range contiguous {
		contiguous[i] = sentinel
	}
	reader.GetValueRange(0, uint32(len(values)), contiguous, 2)
	for i, want := range values {
		check(contiguous[2*i], want, fmt.Sprintf("range row%d", i))
		check(contiguous[2*i+1], sentinel, "range stride padding")
	}
	ids := []uint32{uint32(len(values) - 1), 0, uint32(len(values) / 2), 0}
	gathered := make([]scm.Scmer, 3*len(ids))
	for i := range gathered {
		gathered[i] = sentinel
	}
	reader.GetValueMulti(ids, gathered, 3)
	for i, id := range ids {
		check(gathered[3*i], values[id], fmt.Sprintf("gather row%d", id))
		check(gathered[3*i+1], sentinel, "gather first padding")
		check(gathered[3*i+2], sentinel, "gather second padding")
	}
}

func TestCompressionPreservesMixedTextScalarValues(t *testing.T) {
	dense := []scm.Scmer{scm.NewString("03"), scm.NewInt(3), scm.NewFloat(3.25), scm.NewString("3.25"),
		scm.NewBool(true), scm.NewBool(false), scm.NewNil(), scm.NewString("K"), scm.NewString("false"), scm.NewString(""),
		scm.NewInt((1 << 53) + 1), scm.NewFloat(math.Copysign(0, -1)), scm.NewFloat(math.Float64frombits(0x7ff8000000000001))}
	sparse := make([]scm.Scmer, 32)
	sparse[0], sparse[31] = scm.NewString("3"), scm.NewInt((1<<53)+1)
	skewed := make([]scm.Scmer, 128)
	for i := range skewed {
		skewed[i] = scm.NewBool(true)
	}
	skewed[125], skewed[126], skewed[127] = scm.NewString("true"), scm.NewFloat(1), scm.NewInt(1)
	for name, values := range map[string][]scm.Scmer{"dense": dense, "sparse": sparse, "skewed": skewed} {
		t.Run(name, func(t *testing.T) {
			for _, reversed := range []bool{false, true} {
				current := append([]scm.Scmer(nil), values...)
				if reversed {
					for left, right := 0, len(current)-1; left < right; left, right = left+1, right-1 {
						current[left], current[right] = current[right], current[left]
					}
				}
				column := buildViaCompression(len(current), func(i int) scm.Scmer { return current[i] })
				assertMixedTextScalarReaders(t, column, current)
				restored := serializeDeserialize(column)
				if restored == nil {
					t.Fatal("mixed native column did not serialize through an existing reader")
				}
				assertMixedTextScalarReaders(t, restored, current)
			}
		})
	}
}

func TestCompressionAnalysisReuseRetainsPureTextEncoding(t *testing.T) {
	column := new(StorageSCMER)
	column.prepare()
	column.scan(0, scm.NewString("3"))
	column.scan(1, scm.NewInt(3))
	column.prepare()
	for i := 0; i < 16; i++ {
		column.scan(uint32(i), scm.NewString(fmt.Sprintf("text-%d", i)))
	}
	if _, ok := column.proposeCompression(16).(*StorageString); !ok {
		t.Fatal("a previous analysis disabled the existing pure-text codec")
	}
}
