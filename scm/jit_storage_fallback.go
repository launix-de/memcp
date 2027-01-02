//go:build !goexperiment.jit || (!amd64 && !arm64 && !riscv64)

/*
Copyright (C) 2026-2027  Carl-Philip Hänsch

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

package scm

import "unsafe"

// JITEnabled reports whether this binary contains the native JIT backend.
//
//jitgen:noinline
func JITEnabled() bool { return false }

func CompileJITStorageGetValue(JITStorageGetValueEmitter) JITStorageGetValueFunc {
	return nil
}

func CompileJITStorageGetValueRange(JITStorageGetValueRangeEmitter) JITStorageGetValueRangeFunc {
	return nil
}

func CompileJITStorageGetValueMulti(JITStorageGetValueMultiEmitter) JITStorageGetValueMultiFunc {
	return nil
}

// CompileJITStorageReaders is unavailable without the patched Go JIT backend.
func CompileJITStorageReaders(JITStorageGetValueEmitter, JITStorageGetValueRangeEmitter, JITStorageGetValueMultiEmitter) (JITStorageGetValueFunc, JITStorageGetValueRangeFunc, JITStorageGetValueMultiFunc) {
	return nil, nil, nil
}

// CompileJITMapReduceBuffer is unavailable without the patched Go JIT backend.
func CompileJITMapReduceBuffer(*Proc, []uint8) JITMapReduceBufferFunc {
	return nil
}

// CompileJITFilterBuffer is unavailable without the patched Go JIT backend.
func CompileJITFilterBuffer(*Proc, []uint8) JITFilterBufferFunc {
	return nil
}

func CompileJITFilterStorage(*Proc, []uint8, []JITStorageGetValueEmitter) JITFilterBufferFunc {
	return nil
}

func CompileJITVectorFilter(int, *Proc, []JITVectorColumn) *JITVectorFilter { return nil }

func (*JITContext) emitVectorBinary(JITIntOp, uint8, JITValueDesc, JITValueDesc) JITValueDesc {
	panic(jitVectorUnsupported{})
}

func (*JITContext) emitIntLaneCall(uint64, []JITValueDesc, JITValueDesc) JITValueDesc {
	panic(jitVectorUnsupported{})
}

func CompileJITVectorReducer(int, *Proc, []JITVectorColumn, Scmer, *Proc, []JITVectorColumn, Scmer) *JITVectorReducer {
	return nil
}
func (*JITContext) activeLaneMask() JITValueDesc { panic(jitVectorUnsupported{}) }

func (*JITContext) EmitGetterLanes(uint64, unsafe.Pointer, JITValueDesc, uint8) JITValueDesc {
	return JITVectorUnsupported()
}
func (*JITContext) emitStringLength(JITValueDesc) JITValueDesc { return JITVectorUnsupported() }
func (*JITContext) emitPredicateLanes(*Declaration, []JITValueDesc) JITValueDesc {
	return JITVectorUnsupported()
}

type jitNativeVector struct{}

func (jitNativeVector) storeTemp(*JITContext, uint8)      { panic(jitVectorUnsupported{}) }
func (jitNativeVector) gather(*JITContext, uint8, uint8)  { panic(jitVectorUnsupported{}) }
func (*JITContext) broadcastInt(JITValueDesc, uint8) Reg  { panic(jitVectorUnsupported{}) }
func (*JITContext) vectorValue(uint8, uint8) JITValueDesc { return JITVectorUnsupported() }

func (jitNativeVector) callLocal(*JITContext, int) { panic(jitVectorUnsupported{}) }
func (jitNativeVector) returnLocal(*JITContext)    { panic(jitVectorUnsupported{}) }
