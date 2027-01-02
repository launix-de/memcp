/*
Copyright (C) 2023-2027  Carl-Philip Hänsch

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

import "io"
import "fmt"
import "math"
import "unsafe"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"

// main type for storage: can store any value, is inefficient but does type analysis how to optimize
type StorageFloat struct {
	storageJITFunctions
	values []float64 `jit:"immutable-after-finish"`
	// hasNull is collected while the storage is built (or reconstructed while
	// it is loaded) and is immutable after finish. Keeping the proof beside the
	// payload lets query code specialize the main column in O(1).
	hasNull bool
}

func (s *StorageFloat) ComputeSize() uint {
	return uint(unsafe.Sizeof(*s)) + 8*uint(cap(s.values))
}

func (s *StorageFloat) String() string {
	return "float64"
}

// storageFloatVersion is the current binary format version for StorageFloat.
// Increment this constant and add a new deserializeFloatV* helper whenever the
// layout after the magic byte changes.  Never delete old helpers.
const storageFloatVersion = 0

// StorageFloat binary layout (magic byte 12 consumed by shard loader):
//
//	[version uint8]      ← first byte read by Deserialize
//	[pad 6 bytes]        ← alignment padding to reach 8-byte boundary before count
//	[count uint64]
//	[values: count × 8 bytes float64, NaN = NULL]
//
// Version history:
//
//	0 (current): layout as above; the version byte was previously the first byte
//	             of a 7-byte ASCII dummy "1234567" (byte value '1'=49).
//	             Legacy detection: if version byte == '1' (49), treat as v0 legacy.

func (s *StorageFloat) JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {
	if idx.Lanes != 0 {
		return ctx.EmitGetterLanes(jitGoABI_da60b76024017875, unsafe.Pointer(s), idx, s.JITValueType())
	}
	var d0 scm.JITValueDesc
	_ = d0
	var d1 scm.JITValueDesc
	_ = d1
	var d2 scm.JITValueDesc
	_ = d2
	var d4 scm.JITValueDesc
	_ = d4
	var d10 scm.JITValueDesc
	_ = d10
	var d11 scm.JITValueDesc
	_ = d11
	var d12 scm.JITValueDesc
	_ = d12
	/* DO NEVER MANUALLY EDIT THIS SECTION. RUN make jitgen TO UPDATE */
	ctx.TrackPointer(unsafe.Pointer(s))
	thisptr := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(s)))), NoHeapPointer: true}
	standaloneFrame := ctx.BeginStandaloneFrame()
	var idxInt scm.JITValueDesc
	if idx.Loc == scm.LocImm {
		idxInt = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(idx.Imm.Int())}
	} else if idx.Loc == scm.LocRegPair {
		ctx.FreeReg(idx.Reg)
		idxInt = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: idx.Reg2}
		ctx.BindReg(idx.Reg2, &idxInt)
	} else {
		idxInt = idx
	}
	var bbs [3]scm.BBDescriptor
	var storageIdxIntHome scm.JITValueDesc
	storageInputsProtected := ctx.StorageInputsInRegisters
	storageIdxIntHome = idxInt
	if storageInputsProtected {
		ctx.ProtectDescRegisters(&storageIdxIntHome)
	} else {
		ctx.StabilizeDescForControlFlow(&storageIdxIntHome)
	}
	if result.Loc == scm.LocAny {
		result = scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
		ctx.BindReg(result.Reg, &result)
		ctx.BindReg(result.Reg2, &result)
	}
	resultRegsProtected := result.Loc == scm.LocRegPair
	if resultRegsProtected {
		ctx.ProtectReg(result.Reg)
		ctx.ProtectReg(result.Reg2)
	}
	lbl0 := ctx.ReserveLabel()
	bbpos_0_0 := int32(-1)
	_ = bbpos_0_0
	lbl1 := ctx.ReserveLabel()
	_ = lbl1
	bbpos_0_1 := int32(-1)
	_ = bbpos_0_1
	lbl2 := ctx.ReserveLabel()
	_ = lbl2
	bbpos_0_2 := int32(-1)
	_ = bbpos_0_2
	lbl3 := ctx.ReserveLabel()
	_ = lbl3
	bbs[0].Render = func() scm.JITValueDesc {
		if bbs[0].Rendered {
			ctx.EmitJmp(lbl1)
			return result
		}
		bbs[0].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl1)
		ctx.ResolveFixups()
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageFloat)(nil).values)
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d0 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r0 := ctx.AllocReg()
			r1 := ctx.AllocRegExcept(r0)
			r2 := ctx.AllocRegExcept(r0, r1)
			off := int32(unsafe.Offsetof((*StorageFloat)(nil).values))
			ctx.EmitMovRegMem(r0, thisptr.Reg, off)
			ctx.EmitMovRegMem(r1, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r2, thisptr.Reg, off+16)
			d0 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r0, Reg2: r1, Reg3: r2}
			ctx.BindReg(r0, &d0)
			ctx.BindReg(r1, &d0)
			ctx.BindReg(r2, &d0)
			ctx.BindReg(r0, &d0)
			ctx.BindReg(r1, &d0)
			ctx.BindReg(r2, &d0)
		}
		ctx.EnsureDesc(&idxInt)
		d1 = ctx.EmitLoadScalarSliceElement(&d0, &idxInt, 8, scm.TagFloat)
		ctx.FreeDesc(&idxInt)
		ctx.EnsureDesc(&d1)
		if d1.Loc == scm.LocImm {
			d2 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(d1.Imm.Float() != d1.Imm.Float())}
		} else {
			ctx.EnsureDesc(&d1)
			nanSource3 := d1.Reg
			if d1.Loc == scm.LocRegPair {
				nanSource3 = d1.Reg2
			}
			r3 := ctx.AllocRegExcept(nanSource3)
			ctx.EmitCmpFloat64(nanSource3, nanSource3)
			d2 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r3, Condition: scm.CondParity}
			ctx.BindReg(r3, &d2)
		}
		d4 = d2
		ctx.SyncDesc(&d4)
		if d4.Loc != scm.LocImm && d4.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d4.Loc == scm.LocImm {
			if d4.Imm.Bool() {
				return bbs[1].Render()
			}
			return bbs[2].Render()
		}
		ctx.EmitJump(d4.Condition, lbl2)
		if bbs[2].Rendered {
			ctx.EmitJmp(lbl3)
		}
		ctx.FreeDesc(&d2)
		ctx.FlushRegisterMoves()
		if !bbs[2].Rendered {
			snap5 := d0
			snap6 := d1
			snap7 := d2
			snap8 := d4
			alloc9 := ctx.SnapshotAllocState()
			bbs[2].Render()
			ctx.RestoreAllocState(alloc9)
			d0 = snap5
			d1 = snap6
			d2 = snap7
			d4 = snap8
		}
		if !bbs[1].Rendered {
			return bbs[1].Render()
		}
		return result
		return result
	}
	bbs[1].Render = func() scm.JITValueDesc {
		if bbs[1].Rendered {
			ctx.EmitJmp(lbl2)
			return result
		}
		bbs[1].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_1 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl2)
		ctx.ResolveFixups()
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		d10 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagNil, Imm: scm.NewNil()}
		d11 = result
		ctx.EnsureDesc(&d10)
		if d10.Loc == scm.LocRegPair {
			ctx.EmitMovPairToResult(&d10, &d11)
		} else {
			switch d10.Type {
			case scm.TagBool:
				ctx.EmitMakeBool(d11, d10)
			case scm.TagInt:
				ctx.EmitMakeInt(d11, d10)
			case scm.TagFloat:
				ctx.EmitMakeFloat(d11, d10)
			case scm.TagNil:
				ctx.EmitMakeNil(d11)
			default:
				ctx.EmitMovPairToResult(&d10, &d11)
			}
		}
		ctx.EmitJmp(lbl0)
		return result
	}
	bbs[2].Render = func() scm.JITValueDesc {
		if bbs[2].Rendered {
			ctx.EmitJmp(lbl3)
			return result
		}
		bbs[2].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_2 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl3)
		ctx.ResolveFixups()
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d1)
		d12 = result
		ctx.EnsureDesc(&d1)
		ctx.EmitMakeFloat(d12, d1)
		if d1.Loc == scm.LocReg {
			ctx.FreeReg(d1.Reg)
		}
		ctx.EmitJmp(lbl0)
		return result
	}
	_ = bbs[0].Render()
	ctx.MarkLabel(lbl0)
	ctx.ResolveFixups()
	if resultRegsProtected {
		ctx.UnprotectReg(result.Reg2)
		ctx.UnprotectReg(result.Reg)
	}
	if storageInputsProtected {
		ctx.UnprotectDescRegisters(&storageIdxIntHome)
	}
	ctx.EndStandaloneFrame(standaloneFrame)
	return result
}

func (s *StorageFloat) Serialize(f io.Writer) {
	binary.Write(f, binary.LittleEndian, uint8(12))                  // 12 = StorageFloat
	binary.Write(f, binary.LittleEndian, uint8(storageFloatVersion)) // version byte (was '1' in legacy)
	var pad [6]byte
	f.Write(pad[:]) // remaining alignment padding (was "234567")
	binary.Write(f, binary.LittleEndian, uint64(len(s.values)))
	// now at offset 16 begin data
	rawdata := unsafe.Slice((*byte)(unsafe.Pointer(&s.values[0])), 8*len(s.values))
	f.Write(rawdata)
	// free allocated memory and mmap
	/* TODO: runtime.SetFinalizer(s, func(s *StorageSCMER) {f.Close()})
	newrawdata = mmap.Map(f, RDWR, 0)
	s.values = unsafe.Slice((*float64)&newrawdata[16], len(s.values))
	*/
}
func (s *StorageFloat) Deserialize(f io.Reader) uint {
	var version uint8
	binary.Read(f, binary.LittleEndian, &version)
	var pad [6]byte
	readStorageBytes(f, pad[:])
	switch version {
	case 0, '1': // '1'=49: legacy pre-versioning dummy byte; treat as v0
		return s.deserializeFloatV0(f)
	default:
		panic(fmt.Sprintf("StorageFloat: unknown version %d", version))
	}
}

func (s *StorageFloat) deserializeFloatV0(f io.Reader) uint {
	var l uint64
	binary.Read(f, binary.LittleEndian, &l)
	/* TODO: runtime.SetFinalizer(s, func(s *StorageSCMER) { f.Close() })
	rawdata := mmap.Map(f, RDWR, 0)
	*/
	rawdata := make([]byte, 8*l)
	readStorageBytes(f, rawdata)
	s.values = unsafe.Slice((*float64)(unsafe.Pointer(&rawdata[0])), l)
	s.hasNull = false
	for _, value := range s.values {
		if math.IsNaN(value) {
			s.hasNull = true
			break
		}
	}
	return uint(l)
}

func (s *StorageFloat) GetCachedReader(hints ColumnReadHints) ColumnReader {
	return s.storageJITFunctions.reader(s)
}

func (s *StorageFloat) GetValue(i uint32) scm.Scmer {
	// NULL is encoded as NaN in SQL
	v := s.values[i]
	if math.IsNaN(v) {
		return scm.NewNil()
	}
	return scm.NewFloat(v)
}

//jitgen:control-flow-stable recid count target/1 stride
func (s *StorageFloat) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	idx := 0
	for k := uint32(0); k < count; k++ {
		v := s.values[recid+k]
		if math.IsNaN(v) {
			target[idx] = scm.NewNil()
		} else {
			target[idx] = scm.NewFloat(v)
		}
		idx += stride
	}
}

//jitgen:control-flow-stable recids/2 target/1 stride
func (s *StorageFloat) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	idx := 0
	for k := 0; k < len(recids); k++ {
		v := s.values[recids[k]]
		if math.IsNaN(v) {
			target[idx] = scm.NewNil()
		} else {
			target[idx] = scm.NewFloat(v)
		}
		idx += stride
	}
}

func (s *StorageFloat) scan(i uint32, value scm.Scmer) {
	if value.IsNil() {
		s.hasNull = true
	}
}
func (s *StorageFloat) prepare() {
	s.hasNull = false
}
func (s *StorageFloat) init(i uint32) {
	// allocate
	s.values = make([]float64, i)
}
func (s *StorageFloat) build(i uint32, value scm.Scmer) {
	// store
	if value.IsNil() {
		s.hasNull = true
		s.values[i] = math.NaN()
	} else {
		s.values[i] = value.Float()
	}
}
func (s *StorageFloat) finish() {
	s.storageJITFunctions.finish(s)
}

func (s *StorageFloat) proposeCompression(i uint32) ColumnStorage {
	// dont't propose another pass
	return nil
}

func (s *StorageFloat) DistinctCount() uint { return uint(len(s.values)) }

// BEGIN jitgen prepared Go ABI entries
var jitGoABI_da60b76024017875 uint64

func init() {
	jitGoABI_da60b76024017875 = scm.GoFuncAddr((*StorageFloat).GetValue)
}
