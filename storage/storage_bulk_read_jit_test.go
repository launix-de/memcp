//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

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
	"fmt"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestAdaptiveBlobJITReadersAndFusion(t *testing.T) {
	shared := blobChoiceText(271, 6000)
	values := make([]scm.Scmer, 512)
	for i := range values {
		values[i] = scm.NewString(fmt.Sprintf("document %04d\n%s", i, shared))
	}
	values[17] = scm.NewNil()
	column := buildViaCompression(len(values), func(i int) scm.Scmer { return values[i] })
	overlay := column.(*OverlayBlob)
	if len(overlay.values) == 0 || !column.GetValue(0).IsBufferString() {
		t.Fatal("fixture must mix concat entries and external blobs")
	}
	reader := directJITStorageReader{column.GetJITGetValue(), column.GetJITGetValueRange(), column.GetJITGetValueMulti()}
	if reader.getValue == nil || reader.getValueRange == nil || reader.getValueMulti == nil {
		t.Fatal("adaptive column missing generated readers")
	}
	for i, want := range values {
		if !scm.Equal(reader.GetValue(uint32(i)), want) {
			t.Fatalf("scalar row %d", i)
		}
	}
	got := make([]scm.Scmer, len(values)*2)
	reader.GetValueRange(0, uint32(len(values)), got, 2)
	for i, want := range values {
		if !scm.Equal(got[i*2], want) {
			t.Fatalf("range row %d", i)
		}
	}
	rows := []uint32{511, 0, 17, 350, 349, 349, 1}
	reader.GetValueMulti(rows, got, 2)
	for i, row := range rows {
		if !scm.Equal(got[i*2], values[row]) {
			t.Fatalf("multi row %d", row)
		}
	}
	source := `(lambda (text) (if (nil? text) false (> (strlen text) 100)))`
	predicate := scm.Eval(scm.Optimize(scm.Read(t.Name(), source, true), &scm.Globalenv, nil), &scm.Globalenv)
	filter := scm.CompileJITFilterStorage(predicate.Proc(), []uint8{scm.JITTypeUnknown}, []scm.JITStorageGetValueEmitter{overlay.JITEmit})
	if filter == nil {
		t.Fatal("adaptive column did not fuse with string predicate")
	}
	ids := make([]uint32, len(values))
	for i := range ids {
		ids[i] = uint32(i)
	}
	count := filter(ids, nil)
	if count != len(values)-1 {
		t.Fatalf("selected %d rows", count)
	}
	for _, row := range ids[:count] {
		if values[row].IsNil() {
			t.Fatal("fused predicate selected NULL")
		}
	}
}

type directJITStorageReader struct {
	getValue      scm.JITStorageGetValueFunc
	getValueRange scm.JITStorageGetValueRangeFunc
	getValueMulti scm.JITStorageGetValueMultiFunc
}

func (reader directJITStorageReader) GetValue(recid uint32) scm.Scmer {
	return reader.getValue(recid)
}

func (reader directJITStorageReader) GetValueRange(recid, count uint32, target []scm.Scmer, stride int) {
	reader.getValueRange(recid, count, target, stride)
}

func (reader directJITStorageReader) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	reader.getValueMulti(recids, target, stride)
}

type exactJITStorage interface {
	prepare()
	scan(uint32, scm.Scmer)
	init(uint32)
	build(uint32, scm.Scmer)
	finish()
	GetValue(uint32) scm.Scmer
	GetJITGetValue() scm.JITStorageGetValueFunc
	GetJITGetValueRange() scm.JITStorageGetValueRangeFunc
	GetJITGetValueMulti() scm.JITStorageGetValueMultiFunc
}

func buildExactStorage(t *testing.T, storage exactJITStorage, values []scm.Scmer) exactJITStorage {
	t.Helper()
	storage.prepare()
	for index, value := range values {
		storage.scan(uint32(index), value)
	}
	// A fixed-codec fixture must still honor the final analysis decision.
	// Rejected decimal input belongs in the full chooser tests, not a build
	// which silently skips its required original-value rescan/fallback.
	if decimal, ok := storage.(*StorageDecimal); ok {
		if next := decimal.proposeCompression(uint32(len(values))); next != nil {
			t.Fatalf("decimal JIT fixture requires fallback to %T", next)
		}
	}
	storage.init(uint32(len(values)))
	for index, value := range values {
		storage.build(uint32(index), value)
	}
	storage.finish()
	return storage
}

func exactJITStorageFixtures() []struct {
	name   string
	create func() exactJITStorage
	value  func(int) scm.Scmer
} {
	return []struct {
		name   string
		create func() exactJITStorage
		value  func(int) scm.Scmer
	}{
		{"StorageSCMER", func() exactJITStorage { return &StorageSCMER{} }, func(index int) scm.Scmer {
			switch index % 4 {
			case 0:
				return scm.NewNil()
			case 1:
				return scm.NewInt(int64(index) - 40)
			case 2:
				return scm.NewFloat(float64(index) / 7)
			default:
				return scm.NewString("mixed_" + scm.String(scm.NewInt(int64(index))))
			}
		}},
		{"StorageInt", func() exactJITStorage { return &StorageInt{} }, func(index int) scm.Scmer {
			if index%11 == 0 {
				return scm.NewNil()
			}
			return scm.NewInt(int64(index*7919%65521) - 32760)
		}},
		{"StorageFloat", func() exactJITStorage { return &StorageFloat{} }, func(index int) scm.Scmer {
			if index%13 == 0 {
				return scm.NewNil()
			}
			return scm.NewFloat(float64(index*index-3000) / 19)
		}},
		{"StorageString", func() exactJITStorage { return &StorageString{} }, func(index int) scm.Scmer {
			if index%17 == 0 {
				return scm.NewNil()
			}
			return scm.NewString("value_" + scm.String(scm.NewInt(int64(index%23))))
		}},
		{"StorageSeq", func() exactJITStorage { return &StorageSeq{} }, func(index int) scm.Scmer {
			if index >= 40 && index < 47 {
				return scm.NewNil()
			}
			return scm.NewInt(int64((index/9)*100 + index%9*3))
		}},
		{"StorageSparse", func() exactJITStorage { return &StorageSparse{} }, func(index int) scm.Scmer {
			if index%19 != 0 {
				return scm.NewNil()
			}
			return scm.NewString("sparse_" + scm.String(scm.NewInt(int64(index))))
		}},
		{"StorageDecimal", func() exactJITStorage { return &StorageDecimal{scaleExp: -2} }, func(index int) scm.Scmer {
			if index%29 == 0 {
				return scm.NewNil()
			}
			return scm.NewFloat(float64(index-50) / 100)
		}},
		// Keep the original hundredths above, including values that a final
		// scale cannot preserve. This additional profile exercises finished
		// decimal readers with exactly representable quarter values.
		{"StorageDecimalFixedScale", func() exactJITStorage { return &StorageDecimal{scaleExp: -2} }, func(index int) scm.Scmer {
			if index%29 == 0 {
				return scm.NewNil()
			}
			return scm.NewFloat(float64(index-50) / 4)
		}},
		{"StorageEnum", func() exactJITStorage { return &StorageEnum{} }, func(index int) scm.Scmer {
			values := [...]scm.Scmer{scm.NewNil(), scm.NewString("a"), scm.NewString("beta"), scm.NewString("gamma")}
			return values[index%len(values)]
		}},
		{"StorageConst", func() exactJITStorage { return &StorageConst{} }, func(int) scm.Scmer { return scm.NewString("constant") }},
		{"OverlayBlob", func() exactJITStorage { return &OverlayBlob{Base: &StorageSCMER{}} }, func(index int) scm.Scmer {
			if index%7 == 0 {
				return scm.NewNil()
			}
			return scm.NewString("blob_" + scm.String(scm.NewInt(int64(index))))
		}},
	}
}

func TestFinishedStorageJITReadersMatchAllThreeReadModes(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires the JIT experiment")
	}
	const count = 127
	for _, fixture := range exactJITStorageFixtures() {
		fixture := fixture
		t.Run(fixture.name, func(t *testing.T) {
			values := make([]scm.Scmer, count)
			for index := range values {
				values[index] = fixture.value(index)
			}
			column := fixture.create()
			if decimal, ok := column.(*StorageDecimal); ok {
				// Decimal analysis can reject its proposed final scale. Use the
				// production rescan protocol and retain every ORIGINAL value;
				// forcing build after rejection would test an invalid producer.
				column = buildExactNumericFrom(t, decimal, values).(exactJITStorage)
				if fixture.name == "StorageDecimalFixedScale" {
					if _, ok := column.(*StorageDecimal); !ok {
						t.Fatal("exact decimal fixture lost its fixed-format reader coverage")
					}
				}
			} else {
				column = buildExactStorage(t, column, values)
			}
			reader := directJITStorageReader{
				getValue:      column.GetJITGetValue(),
				getValueRange: column.GetJITGetValueRange(),
				getValueMulti: column.GetJITGetValueMulti(),
			}
			if reader.getValue == nil || reader.getValueRange == nil || reader.getValueMulti == nil {
				t.Fatalf("finished storage JIT readers: scalar=%t range=%t multi=%t", reader.getValue != nil, reader.getValueRange != nil, reader.getValueMulti != nil)
			}

			t.Run("scalar", func(t *testing.T) {
				for recid := range values {
					want := column.GetValue(uint32(recid))
					if got := reader.GetValue(uint32(recid)); !scm.Equal(got, want) {
						t.Fatalf("GetValue(%d) = %v, want %v", recid, got, want)
					}
				}
			})
			t.Run("range", func(t *testing.T) {
				for _, test := range []struct{ start, length uint32 }{{0, 0}, {0, 1}, {0, count}, {31, 65}, {count - 1, 1}} {
					const stride = 3
					got := make([]scm.Scmer, int(test.length)*stride)
					for index := range got {
						got[index] = scm.NewString("untouched")
					}
					reader.GetValueRange(test.start, test.length, got, stride)
					for index := uint32(0); index < test.length; index++ {
						want := column.GetValue(test.start + index)
						if !scm.Equal(got[int(index)*stride], want) {
							t.Fatalf("GetValueRange(%d,%d)[%d] = %v, want %v", test.start, test.length, index, got[int(index)*stride], want)
						}
					}
				}
			})
			t.Run("multi", func(t *testing.T) {
				for _, recids := range [][]uint32{nil, {0}, {0, 3, 3, 64, 126}, {126, 2, 90, 1, 77, 0}} {
					const stride = 2
					got := make([]scm.Scmer, len(recids)*stride)
					reader.GetValueMulti(recids, got, stride)
					for index, recid := range recids {
						want := column.GetValue(recid)
						if !scm.Equal(got[index*stride], want) {
							t.Fatalf("GetValueMulti[%d](%d) = %v, want %v", index, recid, got[index*stride], want)
						}
					}
				}
			})
		})
	}
}

func TestStorageComputeProxyJITReadersMatchAllThreeReadModes(t *testing.T) {
	if !scm.JITEnabled() {
		t.Skip("requires the JIT experiment")
	}
	const count = 127
	values := make([]scm.Scmer, count)
	for index := range values {
		if index%11 == 0 {
			values[index] = scm.NewNil()
		} else {
			values[index] = scm.NewString("computed_" + scm.String(scm.NewInt(int64(index))))
		}
	}
	main := buildExactStorage(t, &StorageSCMER{}, values)
	proxy := &StorageComputeProxy{
		main:       main.(ColumnStorage),
		delta:      make(map[uint32]scm.Scmer),
		compressed: true,
		count:      count,
	}
	// A compute proxy is never a rebuild target, so its public finish method
	// deliberately panics. Its immutable, already-compressed read state can
	// still install the same three specialized entry points used by consumers.
	proxy.storageJITFunctions.finish(proxy)
	reader := directJITStorageReader{
		getValue:      proxy.GetJITGetValue(),
		getValueRange: proxy.GetJITGetValueRange(),
		getValueMulti: proxy.GetJITGetValueMulti(),
	}
	if reader.getValue == nil || reader.getValueRange == nil || reader.getValueMulti == nil {
		t.Fatalf("compute proxy JIT readers: scalar=%t range=%t multi=%t", reader.getValue != nil, reader.getValueRange != nil, reader.getValueMulti != nil)
	}
	for recid := range values {
		if got, want := reader.GetValue(uint32(recid)), proxy.GetValue(uint32(recid)); !scm.Equal(got, want) {
			t.Fatalf("GetValue(%d) = %v, want %v", recid, got, want)
		}
	}
	gotRange := make([]scm.Scmer, 65*3)
	reader.GetValueRange(31, 65, gotRange, 3)
	for index := 0; index < 65; index++ {
		if got, want := gotRange[index*3], proxy.GetValue(uint32(31+index)); !scm.Equal(got, want) {
			t.Fatalf("GetValueRange[%d] = %v, want %v", index, got, want)
		}
	}
	recids := []uint32{126, 2, 90, 2, 77, 0}
	gotMulti := make([]scm.Scmer, len(recids)*2)
	reader.GetValueMulti(recids, gotMulti, 2)
	for index, recid := range recids {
		if got, want := gotMulti[index*2], proxy.GetValue(recid); !scm.Equal(got, want) {
			t.Fatalf("GetValueMulti[%d](%d) = %v, want %v", index, recid, got, want)
		}
	}
}

func TestStorageIntJITMultiReaderAcrossLargeBatch(t *testing.T) {
	const count = 60000
	values := make([]scm.Scmer, count)
	recids := make([]uint32, count)
	for index := range values {
		values[index] = scm.NewInt(int64(index*7919%1000 + 1))
		recids[index] = uint32(index)
	}
	column := buildExactStorage(t, &StorageInt{}, values)
	rangeValues := make([]scm.Scmer, count)
	column.GetJITGetValueRange()(0, count, rangeValues, 1)
	for index := range values {
		if !scm.Equal(rangeValues[index], values[index]) {
			t.Fatalf("GetValueRange[%d] = %v, want %v", index, rangeValues[index], values[index])
		}
	}
	got := make([]scm.Scmer, count)
	column.GetJITGetValueMulti()(recids, got, 1)
	for index := range values {
		if !scm.Equal(got[index], values[index]) {
			t.Fatalf("GetValueMulti[%d] = %v, want %v", index, got[index], values[index])
		}
	}
}
