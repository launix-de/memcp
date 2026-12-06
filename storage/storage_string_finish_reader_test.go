/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func storageStringFinishValues(count int, uuid bool) []scm.Scmer {
	values := make([]scm.Scmer, count)
	for i := range values {
		if uuid {
			values[i] = scm.NewString(fmt.Sprintf("%08x-1234-4abc-8def-123456789abc", i+1))
		} else {
			values[i] = scm.NewString(fmt.Sprintf("漢字/%03d☃", i))
		}
	}
	if count > 110 {
		// The first101 actual values force the ordinary nodict transition.
		values[111] = scm.NewNil()
		values[112] = scm.NewString("")
		values[113] = values[0]
	} else {
		values[12] = scm.NewNil()
		if !uuid {
			values[13] = scm.NewString("")
		}
		values[14], values[15] = values[0], values[1]
	}
	return values
}

func storageStringFinishBuild(t *testing.T, values []scm.Scmer) *StorageString {
	t.Helper()
	// Use the actual chooser/replay/scan/init/build/finish owner. Neither codec
	// nor format, textBuffer, NULL flags or JIT state is assigned by the test.
	column := buildColumnStorage(uint32(len(values)), nil, true, func(emit func(uint32, scm.Scmer)) {
		for i, value := range values {
			emit(uint32(i), value)
		}
	})
	result, ok := column.(*StorageString)
	if !ok {
		t.Fatalf("real string fixture chose %T", column)
	}
	return result
}

func storageStringFinishEqual(t *testing.T, got, want scm.Scmer) {
	t.Helper()
	if want.IsNil() {
		if !got.IsNil() {
			t.Fatal("NULL string changed")
		}
		return
	}
	if !want.IsString() || !got.IsString() || got.String() != want.String() {
		t.Fatal("typed string value changed")
	}
}

func storageStringFinishReadModes(t *testing.T, column *StorageString, values []scm.Scmer) {
	t.Helper()
	cached := column.GetCachedReader(ReadCompressed)
	modes := []struct {
		name   string
		scalar func(uint32) scm.Scmer
		ranged func(uint32, uint32, []scm.Scmer, int)
		multi  func([]uint32, []scm.Scmer, int)
	}{
		{"go", column.GetValue, column.GetValueRange, column.GetValueMulti},
		{"cached", cached.GetValue, cached.GetValueRange, cached.GetValueMulti},
	}
	if scm.JITEnabled() && column.GetJITGetValue() != nil {
		if column.GetJITGetValueRange() == nil || column.GetJITGetValueMulti() == nil {
			t.Fatal("finished parent lost a native reader family")
		}
		modes = append(modes, struct {
			name   string
			scalar func(uint32) scm.Scmer
			ranged func(uint32, uint32, []scm.Scmer, int)
			multi  func([]uint32, []scm.Scmer, int)
		}{"native", column.GetJITGetValue(), column.GetJITGetValueRange(), column.GetJITGetValueMulti()})
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for i, want := range values {
				storageStringFinishEqual(t, mode.scalar(uint32(i)), want)
			}
			for _, extent := range [][2]uint32{{0, 0}, {0, uint32(len(values))}, {1, uint32(len(values) - 2)}, {uint32(len(values) - 1), 1}} {
				const stride = 3
				got := make([]scm.Scmer, int(extent[1])*stride+1)
				for i := range got {
					got[i] = scm.NewString("padding")
				}
				mode.ranged(extent[0], extent[1], got, stride)
				for i, value := range got {
					if i < int(extent[1])*stride && i%stride == 0 {
						storageStringFinishEqual(t, value, values[int(extent[0])+i/stride])
					} else {
						storageStringFinishEqual(t, value, scm.NewString("padding"))
					}
				}
			}
			for _, ids := range [][]uint32{nil, {0}, {uint32(len(values) - 1), 0, uint32(len(values) / 2), 0, 1}} {
				const stride = 2
				got := make([]scm.Scmer, len(ids)*stride+1)
				for i := range got {
					got[i] = scm.NewString("padding")
				}
				mode.multi(ids, got, stride)
				for i, value := range got {
					if i < len(ids)*stride && i%stride == 0 {
						storageStringFinishEqual(t, value, values[ids[i/stride]])
					} else {
						storageStringFinishEqual(t, value, scm.NewString("padding"))
					}
				}
			}
		})
	}
}

func TestStorageStringFinishKeepsRealLayoutsAndAllReadFamilies(t *testing.T) {
	for _, fixture := range []struct {
		name   string
		count  int
		uuid   bool
		nodict bool
	}{
		{"raw-dictionary-unicode-null", 16, false, false},
		{"raw-nodict-unicode-null", 160, false, true},
		{"uuid-existing-child-path", 16, true, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			values := storageStringFinishValues(fixture.count, fixture.uuid)
			column := storageStringFinishBuild(t, values)
			if column.nodict != fixture.nodict {
				t.Fatal("real constructor did not reach the intended dictionary owner")
			}
			if fixture.uuid {
				if column.format != FormatUUIDLower || column.textBuffer != nil {
					t.Fatal("real UUID constructor did not retain the non-Raw path")
				}
			} else if column.format != FormatRaw || column.textBuffer == nil || !column.bufferHandles || column.dictionary != "" || len(column.lens.chunk) != 0 || column.lens.count != 0 {
				t.Fatal("real Raw constructor lost its completed concat graph")
			}
			if scm.JITEnabled() {
				if column.GetJITGetValue() == nil || column.GetJITGetValueRange() == nil || column.GetJITGetValueMulti() == nil {
					t.Fatal("surviving parent native readers are required")
				}
				if !fixture.nodict && (column.values.GetJITGetValue() == nil || column.values.GetJITGetValueRange() == nil || column.values.GetJITGetValueMulti() == nil) {
					t.Fatal("surviving values child readers changed")
				}
				if fixture.uuid && (column.starts.GetJITGetValue() == nil || column.starts.GetJITGetValueRange() == nil || column.starts.GetJITGetValueMulti() == nil || column.lens.GetJITGetValue() == nil || column.lens.GetJITGetValueRange() == nil || column.lens.GetJITGetValueMulti() == nil) {
					t.Fatal("non-Raw starts/lens reader families changed")
				}
			}
			var before, after bytes.Buffer
			column.Serialize(&before)
			storageStringFinishReadModes(t, column, values)
			column.Serialize(&after)
			if !bytes.Equal(before.Bytes(), after.Bytes()) {
				t.Fatal("reading changed the actual persisted payload")
			}
			reader := bytes.NewReader(before.Bytes())
			magic, err := reader.ReadByte()
			if err != nil || magic != 20 {
				t.Fatal("actual string writer changed its storage magic")
			}
			restored := new(StorageString)
			if restored.Deserialize(reader) != uint(len(values)) || reader.Len() != 0 {
				t.Fatal("actual current reader did not consume the complete payload")
			}
			storageStringFinishReadModes(t, restored, values)
			var again bytes.Buffer
			restored.Serialize(&again)
			if !bytes.Equal(before.Bytes(), again.Bytes()) {
				t.Fatal("current-layout reload changed the actual wire bytes")
			}
			if !fixture.uuid {
				// A genuine Deserialize supplies an existing textBuffer. Refinish
				// only this still-private object: the selector must NOT skip its
				// starts/lens path merely because the logical format is Raw.
				if restored.textBuffer == nil {
					t.Fatal("real reload did not preserve its concat owner")
				}
				restored.finish()
				if scm.JITEnabled() && (restored.starts.GetJITGetValue() == nil || restored.starts.GetJITGetValueRange() == nil || restored.starts.GetJITGetValueMulti() == nil || restored.lens.GetJITGetValue() == nil || restored.lens.GetJITGetValueRange() == nil || restored.lens.GetJITGetValueMulti() == nil) {
					t.Fatal("existing-textBuffer child finish path was skipped")
				}
				storageStringFinishReadModes(t, restored, values)
				var refinished bytes.Buffer
				restored.Serialize(&refinished)
				if !bytes.Equal(before.Bytes(), refinished.Bytes()) {
					t.Fatal("private existing-textBuffer finish changed persisted values")
				}
			}
		})
	}
}

func storageStringFinishNativeFunctions(t *testing.T, values []scm.Scmer) (scm.JITStorageGetValueFunc, scm.JITStorageGetValueRangeFunc, scm.JITStorageGetValueMultiFunc) {
	t.Helper()
	column := storageStringFinishBuild(t, values)
	return column.GetJITGetValue(), column.GetJITGetValueRange(), column.GetJITGetValueMulti()
}

func TestStorageStringSurvivingNativeReadersRetainConcatOwner(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires the native JIT reader backend")
	}
	values := storageStringFinishValues(16, false)
	scalar, ranged, multi := storageStringFinishNativeFunctions(t, values)
	if scalar == nil || ranged == nil || multi == nil {
		t.Fatal("finished parent reader family did not compile")
	}
	// The returned native funcvals, not a retained StorageString test pointer,
	// must keep the actual parent/payload roots alive.
	runtime.GC()
	for i, want := range values {
		storageStringFinishEqual(t, scalar(uint32(i)), want)
	}
	got := make([]scm.Scmer, len(values))
	ranged(0, uint32(len(values)), got, 1)
	for i, value := range got {
		storageStringFinishEqual(t, value, values[i])
	}
	ids := []uint32{15, 0, 12, 14, 1}
	got = make([]scm.Scmer, len(ids))
	multi(ids, got, 1)
	for i, value := range got {
		storageStringFinishEqual(t, value, values[ids[i]])
	}
}
