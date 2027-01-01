//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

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

import (
	"fmt"
	"reflect"
	"runtime"
	"runtime/jit"
	"unsafe"
)

type jitStorageABI uint8

const (
	jitStorageGetValueABI jitStorageABI = iota
	jitStorageGetValueRangeABI
	jitStorageGetValueMultiABI
	jitMapReduceBufferABI
	jitFilterBufferABI
	jitVectorFilterABI
	jitStorageABICount
)

type jitStorageFuncValue struct {
	code  jitFunctionHeader
	owner *jitStorageCodeBatch
}

// jitStorageCodeBatch owns the scalar and bulk readers compiled for one
// finished storage. Keeping their entry metadata behind one funcval context
// gives all three functions one lifetime and, more importantly, lets the
// compiler place their machine code consecutively in a single reservation.
type jitStorageCodeBatch struct {
	entries []*JITEntryPoint
}

type jitStorageEmitBody func(*JITContext)

type jitStorageCompileRequest struct {
	abi  jitStorageABI
	emit jitStorageEmitBody
}

// JITEnabled reports whether this binary contains the native JIT backend.
//
//jitgen:noinline
func JITEnabled() bool { return true }

// CompileJITStorageGetValue compiles a generated scalar storage emitter into
// the exact func(uint32) Scmer Go ABI used by column consumers.
func CompileJITStorageGetValue(emit JITStorageGetValueEmitter) JITStorageGetValueFunc {
	getValue, _, _ := CompileJITStorageReaders(emit, nil, nil)
	return getValue
}

// CompileJITStorageReaders compiles the three readers of one immutable storage
// into one densely packed code reservation. A storage owns these functions as
// a unit, so separate 16-KiB reservations and cleanup leases only waste arena
// and instruction-TLB capacity without providing useful lifetime granularity.
// Readers, including fused shard loops, intentionally contain no cooperative
// Preempt/Yield or budget checks: they complete their shard before returning to
// the operator boundary. See the scheduling policy in jit.go.
func CompileJITStorageReaders(getValue JITStorageGetValueEmitter, getValueRange JITStorageGetValueRangeEmitter, getValueMulti JITStorageGetValueMultiEmitter) (JITStorageGetValueFunc, JITStorageGetValueRangeFunc, JITStorageGetValueMultiFunc) {
	requests := make([]jitStorageCompileRequest, 0, 3)
	if getValue != nil {
		requests = append(requests, jitStorageCompileRequest{jitStorageGetValueABI, func(ctx *JITContext) {
			idx := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: RegRAX, NoHeapPointer: true}
			result := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: RegRAX, Reg2: RegRBX}
			// RAX initially belongs to the input while RBX already belongs to the
			// eventual result. Explicit ownership keeps either ABI word from becoming
			// anonymous scratch, but still lets the input release RAX at its last use.
			ctx.BindReg(RegRAX, &idx)
			ctx.BindReg(RegRBX, &result)
			out := getValue(ctx, idx, result)
			ctx.EmitMovPairToResult(&out, &result)
		}})
	}
	if getValueRange != nil {
		requests = append(requests, jitStorageCompileRequest{jitStorageGetValueRangeABI, func(ctx *JITContext) {
			recid := jitStorageScalarArg(ctx, RegRAX)
			count := jitStorageScalarArg(ctx, RegRBX)
			target := jitStorageSliceArg(ctx, RegRCX, GoABIIntRegs[3], GoABIIntRegs[4])
			stride := jitStorageScalarArg(ctx, GoABIIntRegs[5])
			result := JITValueDesc{Loc: LocStackPair, Type: tagNil, StackOff: ctx.AllocStack(16), Rooted: true}
			_ = getValueRange(ctx, recid, count, target, stride, result)
		}})
	}
	if getValueMulti != nil {
		requests = append(requests, jitStorageCompileRequest{jitStorageGetValueMultiABI, func(ctx *JITContext) {
			recids := jitStorageSliceArg(ctx, RegRAX, RegRBX, RegRCX)
			target := jitStorageSliceArg(ctx, GoABIIntRegs[3], GoABIIntRegs[4], GoABIIntRegs[5])
			stride := jitStorageScalarArg(ctx, GoABIIntRegs[6])
			result := JITValueDesc{Loc: LocStackPair, Type: tagNil, StackOff: ctx.AllocStack(16), Rooted: true}
			_ = getValueMulti(ctx, recids, target, stride, result)
		}})
	}

	entries, holders := compileJITStorageBatch(requests)
	if len(entries) != len(requests) {
		return nil, nil, nil
	}
	var scalar JITStorageGetValueFunc
	var ranged JITStorageGetValueRangeFunc
	var multi JITStorageGetValueMultiFunc
	for index, request := range requests {
		valuePointer := unsafe.Pointer(holders[index])
		switch request.abi {
		case jitStorageGetValueABI:
			scalar = jitRuntimeFunction[JITStorageGetValueFunc](valuePointer)
		case jitStorageGetValueRangeABI:
			ranged = jitRuntimeFunction[JITStorageGetValueRangeFunc](valuePointer)
		case jitStorageGetValueMultiABI:
			multi = jitRuntimeFunction[JITStorageGetValueMultiFunc](valuePointer)
		}
	}
	return scalar, ranged, multi
}

// CompileJITStorageGetValueRange compiles a generated consecutive-range
// emitter. Stride remains a runtime argument in R8.
func CompileJITStorageGetValueRange(emit JITStorageGetValueRangeEmitter) JITStorageGetValueRangeFunc {
	_, getValueRange, _ := CompileJITStorageReaders(nil, emit, nil)
	return getValueRange
}

// CompileJITStorageGetValueMulti compiles a generated arbitrary-record
// emitter. Stride remains a runtime argument in R9.
func CompileJITStorageGetValueMulti(emit JITStorageGetValueMultiEmitter) JITStorageGetValueMultiFunc {
	_, _, getValueMulti := CompileJITStorageReaders(nil, nil, emit)
	return getValueMulti
}

// CompileJITMapReduceBuffer compiles one reducer loop over an already gathered
// row-major Scmer buffer. Exact physical column types flow into the inlined
// callback even though the buffer retains the general Scmer representation.
func CompileJITMapReduceBuffer(proc *Proc, valueTypes []uint8) JITMapReduceBufferFunc {
	if proc == nil {
		return nil
	}
	types := append([]uint8(nil), valueTypes...)
	requests := []jitStorageCompileRequest{{abi: jitMapReduceBufferABI, emit: func(ctx *JITContext) {
		emitJITMapReduceBuffer(ctx, proc, types)
	}}}
	entries, holders := compileJITStorageBatch(requests)
	if len(entries) != 1 || entries[0] == nil || holders[0] == nil {
		return nil
	}
	valuePointer := unsafe.Pointer(holders[0])
	return jitRuntimeFunction[JITMapReduceBufferFunc](valuePointer)
}

// CompileJITFilterBuffer emits one predicate body around the complete batch
// loop. Exact physical tags let arithmetic and comparisons skip runtime type
// dispatch even though values retain their general Scmer representation.
func CompileJITFilterBuffer(proc *Proc, valueTypes []uint8) JITFilterBufferFunc {
	if proc == nil {
		return nil
	}
	types := append([]uint8(nil), valueTypes...)
	requests := []jitStorageCompileRequest{{abi: jitFilterBufferABI, emit: func(ctx *JITContext) {
		emitJITFilterBuffer(ctx, proc, types, nil)
	}}}
	entries, holders := compileJITStorageBatch(requests)
	if len(entries) != 1 || entries[0] == nil || holders[0] == nil {
		return nil
	}
	valuePointer := unsafe.Pointer(holders[0])
	return jitRuntimeFunction[JITFilterBufferFunc](valuePointer)
}

// CompileJITFilterStorage compiles main-storage reads directly into a filter
// loop. The returned function uses the record-ID slice; its value slice is unused.
func CompileJITFilterStorage(proc *Proc, valueTypes []uint8, readers []JITStorageGetValueEmitter) JITFilterBufferFunc {
	if proc == nil || len(valueTypes) != len(readers) {
		return nil
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitFilterBufferABI, emit: func(ctx *JITContext) {
		emitJITFilterBuffer(ctx, proc, valueTypes, readers)
	}}})
	if len(entries) != 1 || entries[0] == nil || holders[0] == nil {
		return nil
	}
	valuePointer := unsafe.Pointer(holders[0])
	return jitRuntimeFunction[JITFilterBufferFunc](valuePointer)
}

func emitJITFilterBuffer(ctx *JITContext, proc *Proc, valueTypes []uint8, readers []JITStorageGetValueEmitter) {
	recids := jitStorageSliceArg(ctx, RegRAX, RegRBX, RegRCX)
	values := jitStorageSliceArg(ctx, GoABIIntRegs[3], GoABIIntRegs[4], GoABIIntRegs[5])
	ctx.StabilizeDescForControlFlow(&recids)
	ctx.StabilizeDescForControlFlow(&values)
	rowOff := ctx.AllocStack(8)
	outOff := ctx.AllocStack(8)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0)}, rowOff)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0)}, outOff)

	loop := ctx.ReserveLabel()
	accepted := ctx.ReserveLabel()
	next := ctx.ReserveLabel()
	done := ctx.ReserveLabel()
	ctx.MarkLabel(loop)
	rowReg := ctx.AllocReg()
	limitReg := ctx.AllocRegExcept(rowReg)
	ctx.EmitLoadFromStack(rowReg, rowOff)
	ctx.EmitLoadFromStack(limitReg, recids.StackOff+8)
	ctx.EmitCmpInt64(rowReg, limitReg)
	ctx.FreeReg(limitReg)
	ctx.FreeReg(rowReg)
	ctx.EmitJcc(CondSignedGreaterOrEqual, done)

	args := make([]JITValueDesc, len(valueTypes))
	if readers != nil {
		for column, reader := range readers {
			reg := ctx.AllocReg()
			ctx.EmitLoadFromStack(reg, rowOff)
			index := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: reg, NoHeapPointer: true}
			ctx.BindReg(reg, &index)
			address := ctx.EmitSliceElementAddress(&recids, &index, 4)
			ctx.EnsureDesc(&address)
			ctx.FreeDesc(&index)
			idReg := ctx.AllocRegExcept(address.Reg)
			ctx.EmitMovRegMemL(idReg, address.Reg, 0)
			ctx.FreeDesc(&address)
			id := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: idReg, NoHeapPointer: true}
			ctx.BindReg(idReg, &id)
			args[column] = reader(ctx, id, JITValueDesc{Loc: LocAny})
			args[column].Type = valueTypes[column]
			ctx.StabilizeDescForControlFlow(&args[column])
		}
	} else if len(valueTypes) != 0 {
		elementReg := ctx.AllocReg()
		ctx.EmitLoadFromStack(elementReg, rowOff)
		if len(valueTypes) != 1 {
			ctx.EmitImulRegImm32(elementReg, int32(len(valueTypes)))
		}
		index := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: elementReg, NoHeapPointer: true}
		ctx.BindReg(elementReg, &index)
		address := ctx.EmitSliceElementAddress(&values, &index, 16)
		ctx.FreeDesc(&index)
		ctx.EnsureDesc(&address)
		for column, valueType := range valueTypes {
			ctx.EnsureDesc(&address)
			value := JITValueDesc{Loc: LocRegPair, Type: valueType, Reg: ctx.AllocRegExcept(address.Reg)}
			value.Reg2 = ctx.AllocRegExcept(address.Reg, value.Reg)
			ctx.EmitMovRegMem(value.Reg, address.Reg, int32(column*16))
			ctx.EmitMovRegMem(value.Reg2, address.Reg, int32(column*16+8))
			args[column] = value
			ctx.BindReg(value.Reg, &args[column])
			ctx.BindReg(value.Reg2, &args[column])
			ctx.StabilizeDescForControlFlow(&args[column])
		}
		ctx.FreeDesc(&address)
	}
	jitEmitStorageProc(ctx, proc, args, &jitConditionTargets{accepted, next})

	ctx.MarkLabel(accepted)
	rowReg = ctx.AllocReg()
	ctx.EmitLoadFromStack(rowReg, rowOff)
	row := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: rowReg, NoHeapPointer: true}
	ctx.BindReg(rowReg, &row)
	readAddress := ctx.EmitSliceElementAddress(&recids, &row, 4)
	ctx.EnsureDesc(&readAddress)
	ctx.FreeDesc(&row)
	recidReg := ctx.AllocRegExcept(readAddress.Reg)
	ctx.EmitMovRegMemL(recidReg, readAddress.Reg, 0)
	ctx.FreeDesc(&readAddress)
	recid := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: recidReg, NoHeapPointer: true}
	ctx.BindReg(recidReg, &recid)
	ctx.ProtectReg(recidReg)
	outReg := ctx.AllocRegExcept(recidReg)
	ctx.EmitLoadFromStack(outReg, outOff)
	outIndex := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: outReg, NoHeapPointer: true}
	ctx.BindReg(outReg, &outIndex)
	writeAddress := ctx.EmitSliceElementAddress(&recids, &outIndex, 4)
	ctx.EnsureDesc(&writeAddress)
	ctx.FreeDesc(&outIndex)
	ctx.EmitStoreRegMemL(recidReg, writeAddress.Reg, 0)
	ctx.UnprotectReg(recidReg)
	ctx.FreeDesc(&recid)
	ctx.FreeDesc(&writeAddress)
	outReg = ctx.AllocReg()
	ctx.EmitLoadFromStack(outReg, outOff)
	ctx.EmitAddRegImm32(outReg, 1)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocReg, Type: tagInt, Reg: outReg}, outOff)
	ctx.FreeReg(outReg)

	ctx.MarkLabel(next)
	rowReg = ctx.AllocReg()
	ctx.EmitLoadFromStack(rowReg, rowOff)
	ctx.EmitAddRegImm32(rowReg, 1)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocReg, Type: tagInt, Reg: rowReg}, rowOff)
	ctx.FreeReg(rowReg)
	ctx.EmitJmp(loop)
	ctx.MarkLabel(done)
	ctx.EmitLoadFromStack(RegRAX, outOff)
}

// jitEmitStorageProc binds the concrete callback, not the storage emitter's
// lexical frame. Compiled closures keep captured numbered locals in their
// ProcJIT tail; treating those slots as fresh nil locals changes SQL filters.
func jitEmitStorageProc(ctx *JITContext, proc *Proc, args []JITValueDesc, condition *jitConditionTargets) JITValueDesc {
	runtimeEnv := proc.En
	if runtimeEnv == nil {
		runtimeEnv = &Globalenv
	}
	ctx.RuntimeEnv = NewAny(runtimeEnv)
	ctx.TrackImm(ctx.RuntimeEnv)
	if condition != nil {
		oldEnv := ctx.Env
		ctx.Env = jitProcInlineEnv(ctx, proc, jitCapturedEnv(proc.En, 0, jitProcRuntimeFrameTemplate(proc)), args)
		defer func() { ctx.Env = oldEnv }()
		if jitEmitSpecialCondition(ctx, proc.Body, condition.yes, condition.no) {
			return JITValueDesc{}
		}
		predicate := jitCompileExpr(ctx, proc.Body, ctx.SliceBase, JITValueDesc{Loc: LocAny})
		if !ctx.emitBooleanFlagsJump(&predicate, condition.yes, condition.no) {
			boolean := ctx.EmitBoolDesc(&predicate, JITValueDesc{Loc: LocAny})
			ctx.FreeDesc(&predicate)
			if boolean.Loc == LocImm {
				if boolean.Imm.Bool() {
					ctx.EmitJmp(condition.yes)
				} else {
					ctx.EmitJmp(condition.no)
				}
			} else {
				ctx.EmitCmpRegImm32(boolean.Reg, 0)
				ctx.FreeDesc(&boolean)
				ctx.EmitJcc(CondNotEqual, condition.yes)
				ctx.EmitJmp(condition.no)
			}
		}
		return JITValueDesc{}
	}
	return JITEmitProcInlineWithOuter(ctx, proc, jitCapturedEnv(proc.En, 0, jitProcRuntimeFrameTemplate(proc)), args, ctx.SliceBase, JITValueDesc{Loc: LocAny})
}

func emitJITMapReduceBuffer(ctx *JITContext, proc *Proc, valueTypes []uint8) {
	// The accumulator is the loop-carried phi. Its canonical home is a rooted
	// stack pair so calls, type changes and stack growth remain safe. Physical
	// storage inputs retain their exact types across the same backedge.
	accumulator := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: RegRAX, Reg2: RegRBX}
	values := jitStorageSliceArg(ctx, RegRCX, GoABIIntRegs[3], GoABIIntRegs[4])
	rows := jitStorageScalarArg(ctx, GoABIIntRegs[5])
	result := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: RegRAX, Reg2: RegRBX}
	ctx.BindReg(RegRAX, &accumulator)
	ctx.BindReg(RegRBX, &accumulator)
	ctx.StabilizeDescForControlFlow(&accumulator)
	ctx.StabilizeDescForControlFlow(&values)
	ctx.StabilizeDescForControlFlow(&rows)

	rowOff := ctx.AllocStack(8)
	elementOff := ctx.AllocStack(8)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0)}, rowOff)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0)}, elementOff)
	loop := ctx.ReserveLabel()
	done := ctx.ReserveLabel()
	ctx.MarkLabel(loop)
	rowReg := ctx.AllocReg()
	rowLimitReg := ctx.AllocRegExcept(rowReg)
	ctx.EmitLoadFromStack(rowReg, rowOff)
	ctx.EmitLoadFromStack(rowLimitReg, rows.StackOff)
	ctx.EmitCmpInt64(rowReg, rowLimitReg)
	ctx.FreeReg(rowLimitReg)
	ctx.FreeReg(rowReg)
	ctx.EmitJcc(CondSignedGreaterOrEqual, done)

	args := make([]JITValueDesc, len(valueTypes)+1)
	args[0] = accumulator
	if len(valueTypes) != 0 {
		elementReg := ctx.AllocReg()
		ctx.EmitLoadFromStack(elementReg, elementOff)
		index := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: elementReg, NoHeapPointer: true}
		ctx.BindReg(elementReg, &index)
		address := ctx.EmitSliceElementAddress(&values, &index, 16)
		ctx.FreeDesc(&index)
		ctx.EnsureDesc(&address)
		for column, valueType := range valueTypes {
			value := JITValueDesc{Loc: LocRegPair, Type: valueType, Reg: ctx.AllocRegExcept(address.Reg)}
			value.Reg2 = ctx.AllocRegExcept(address.Reg, value.Reg)
			ctx.EmitMovRegMem(value.Reg, address.Reg, int32(column*16))
			ctx.EmitMovRegMem(value.Reg2, address.Reg, int32(column*16+8))
			ctx.BindReg(value.Reg, &value)
			ctx.BindReg(value.Reg2, &value)
			args[column+1] = value
		}
		ctx.FreeDesc(&address)
	}
	newAccumulator := jitEmitStorageProc(ctx, proc, args, nil)
	ctx.EmitStoreScmerToStack(newAccumulator, accumulator.StackOff)
	ctx.FreeDesc(&newAccumulator)

	rowReg = ctx.AllocReg()
	ctx.EmitLoadFromStack(rowReg, rowOff)
	ctx.EmitAddRegImm32(rowReg, 1)
	ctx.EmitStoreToStack(JITValueDesc{Loc: LocReg, Type: tagInt, Reg: rowReg}, rowOff)
	if len(valueTypes) != 0 {
		elementReg := ctx.AllocReg()
		ctx.EmitLoadFromStack(elementReg, elementOff)
		ctx.EmitAddRegImm32(elementReg, int32(len(valueTypes)))
		ctx.EmitStoreToStack(JITValueDesc{Loc: LocReg, Type: tagInt, Reg: elementReg}, elementOff)
		ctx.FreeReg(elementReg)
	}
	ctx.FreeReg(rowReg)
	ctx.EmitJmp(loop)

	ctx.MarkLabel(done)
	out := accumulator
	ctx.EmitMovPairToResult(&out, &result)
}

func jitStorageScalarArg(ctx *JITContext, reg Reg) JITValueDesc {
	desc := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: reg, NoHeapPointer: true}
	ctx.BindReg(reg, &desc)
	return desc
}

func jitStorageSliceArg(ctx *JITContext, data, length, capacity Reg) JITValueDesc {
	desc := JITValueDesc{Loc: LocRegTriple, Type: tagSlice, Reg: data, Reg2: length, Reg3: capacity}
	ctx.BindReg(data, &desc)
	ctx.BindReg(length, &desc)
	ctx.BindReg(capacity, &desc)
	return desc
}

func compileJITStorageBatch(requests []jitStorageCompileRequest) ([]*JITEntryPoint, []*jitStorageFuncValue) {
	entries := make([]*JITEntryPoint, len(requests))
	holders := make([]*jitStorageFuncValue, len(requests))
	if len(requests) == 0 {
		return entries, holders
	}
	for _, registerInputs := range [...]bool{true, false} {
		for _, codeCap := range [...]int{16 * 1024, 64 * 1024, 256 * 1024, 1024 * 1024} {
			ptr, arena, reservation := globalJITPool.Alloc(codeCap * len(requests))
			type compiled struct {
				index        int
				ptr          unsafe.Pointer
				codeLen      int
				frameSize    int32
				roots        []unsafe.Pointer
				maps         []jitStackMap
				dependencies []*JITEntryPoint
			}
			compiledReaders := make([]compiled, 0, len(requests))
			cursor := 0
			retryLarger := false
			retryStable := false
			for index, request := range requests {
				functionPtr := unsafe.Add(ptr, cursor)
				// emitJITStorageFunction expresses stack-map PCs relative to the
				// reservation offset. Each packed function therefore gets a tiny
				// metadata view with its real arena offset; only the outer reservation
				// participates in publication and lifetime accounting.
				functionReservation := &jitCodeReservation{offset: reservation.offset + cursor}
				buf := &execBuf{ptr: functionPtr, n: codeCap, arena: arena, reservation: functionReservation}
				codeLen, roots, overflow, needsStableInputs, unexpected := emitJITStorageFunction(buf, request.abi, request.emit, registerInputs)
				if unexpected != nil {
					arena.complete(reservation, nil, nil)
					globalJITPool.Free(arena)
					panic(unexpected)
				}
				if needsStableInputs && registerInputs {
					retryStable = true
					break
				}
				if overflow {
					retryLarger = true
					break
				}
				if codeLen == 0 {
					continue
				}
				compiledReaders = append(compiledReaders, compiled{
					index: index, ptr: functionPtr, codeLen: codeLen,
					frameSize: buf.stackFrameSize, roots: roots, maps: buf.stackMaps, dependencies: buf.dependencies,
				})
				cursor = (cursor + codeLen + 15) &^ 15
			}
			if retryLarger || retryStable {
				arena.complete(reservation, nil, nil)
				globalJITPool.Free(arena)
				if retryStable {
					break
				}
				continue
			}
			if len(compiledReaders) == 0 {
				arena.complete(reservation, nil, nil)
				globalJITPool.Free(arena)
				return entries, holders
			}

			allMaps := make([]jitStackMap, 0)
			var dependencies []*JITEntryPoint
			batch := &jitStorageCodeBatch{}
			for _, function := range compiledReaders {
				entry := &JITEntryPoint{
					DebugName:      jitStorageABIName(requests[function.index].abi),
					StackFrameSize: function.frameSize,
					CodePtr:        function.ptr,
					CodeLen:        function.codeLen,
					Arena:          arena,
					ConstRoots:     function.roots,
					Dependencies:   function.dependencies,
					reservation:    reservation,
				}
				entries[function.index] = entry
				batch.entries = append(batch.entries, entry)
				allMaps = append(allMaps, function.maps...)
				dependencies = append(dependencies, function.dependencies...)
			}
			for index, entry := range entries {
				if entry != nil {
					holders[index] = &jitStorageFuncValue{code: jitHeaderForEntry(uintptr(entry.CodePtr)), owner: batch}
				}
			}
			globalJITPool.Trim(arena, reservation, cursor)
			runtime.AddCleanup(batch, releaseJITEntryPoint, jitCodeLease{
				pool:  &globalJITPool,
				arena: arena,
				code:  uintptr(ptr),
			})
			arena.complete(reservation, allMaps, dependencies)
			for _, entry := range entries {
				if entry == nil {
					continue
				}
				maybeDumpJITCode(entry.CodePtr, (*[1 << 30]byte)(entry.CodePtr)[:entry.CodeLen:entry.CodeLen])
				maybeLogJITCodeName(entry)
			}
			return entries, holders
		}
	}
	return entries, holders
}

func jitStorageABIName(abi jitStorageABI) string {
	switch abi {
	case jitStorageGetValueABI:
		return "storage.GetValue"
	case jitStorageGetValueRangeABI:
		return "storage.GetValueRange"
	case jitStorageGetValueMultiABI:
		return "storage.GetValueMulti"
	case jitMapReduceBufferABI:
		return "storage.MapReduceBuffer"
	case jitVectorFilterABI:
		return "storage.VectorFilter"
	case jitFilterBufferABI:
		return "storage.FilterBuffer"
	default:
		return "storage.unknown"
	}
}

func emitJITStorageFunction(buf *execBuf, abi jitStorageABI, emit jitStorageEmitBody, registerInputs bool) (codeLen int, roots []unsafe.Pointer, overflow bool, needsStableInputs bool, unexpected any) {
	defer func() {
		if recovered := recover(); recovered != nil {
			overflow = jitIsCodeOverflow(recovered)
			needsStableInputs = recovered == jitStorageNeedsStableInputs
			// An unsupported vector operation is a normal compile-time refusal. Do
			// not publish partial code or hide unrelated failures behind fallback.
			if abi == jitVectorFilterABI && !overflow && !needsStableInputs {
				if _, ok := recovered.(jitVectorUnsupported); !ok {
					unexpected = recovered
				}
			}
			if JITLog {
				fmt.Println("storage JIT panic", recovered)
			}
			codeLen = 0
			roots = nil
		}
	}()

	allRegs := jitDefaultFreeGPRegs() | 1<<uint(RegRAX) | 1<<uint(RegRBX) | jitStorageABIInputRegisters(abi)
	occupied := jitStorageABIInputRegisters(abi)
	if abi == jitStorageGetValueABI {
		occupied |= 1<<uint(RegRAX) | 1<<uint(RegRBX)
	}
	registerBank := jitNativeRegisterBank
	if registerInputs {
		// Four temporaries cover the deepest current getter expression while
		// leaving the remaining registers available to preplanned loop homes.
		registerBank.TemporaryReserve = 4
	}
	ctx := &JITContext{
		Ptr:                      buf.ptr,
		Start:                    buf.ptr,
		End:                      unsafe.Add(buf.ptr, buf.n),
		FreeRegs:                 allRegs &^ occupied,
		AllRegs:                  allRegs,
		RegisterBank:             registerBank,
		StorageInputsInRegisters: registerInputs,
		// Native storage arguments have explicit register or stack homes, not
		// a Scheme argument slice. Use the stack base rather than exposing an
		// uninitialized incoming register as a pointer root across Go calls.
		SliceBase:          RegRSP,
		SliceBaseTracksRSP: true,
		StackReg:           RegRSP,
		FrameReg:           RegRBP,
		ScratchReg:         RegR11,
		ResultPtrReg:       RegRAX,
		ResultAuxReg:       RegRBX,
		LastIntReg:         jitLastGPReg,
		HasFrame:           true,
		FrameRoots:         make(map[jitStackRoot]struct{}),
		Arena:              buf.arena,
	}
	ctx.W = ctx
	stackRetry := ctx.ReserveLabel()
	stackGrow := ctx.ReserveLabel()
	ctx.MarkLabel(stackRetry)
	stackCheckFixup := jitEmitRuntimeStackCheck(ctx)
	frameFixup := jitEmitRuntimeFrame(ctx)
	frameInit := ctx.ReserveLabel()
	frameBody := ctx.ReserveLabel()
	ctx.EmitJmp(frameInit)
	ctx.MarkLabel(frameBody)

	closureOff := ctx.AllocStack(8)
	ctx.EmitStoreRegMem(RegRDX, RegRSP, closureOff)
	ctx.setStackPointer(jitStackRootFrameSP, closureOff, true)
	leafBody := ctx.Ptr
	leafFrameLimit := ctx.MaxBPOffset
	emit(ctx)
	buf.dependencies = ctx.EntryRoots
	// A storage emitter without calls or storage beyond the precautionary
	// closure root is a true leaf. No GC safepoint can observe its frame, and
	// the calling Go funcval remains the owner of the code lease. Compact the
	// already-emitted body to the entry instead of charging every scalar read
	// for an unused stack probe, frame and root initialization.
	leaf := ctx.MaxBPOffset == leafFrameLimit && ctx.MaxSpillOffset == 0 &&
		ctx.MaxDynamicSP == 0 && len(ctx.Safepoints) == 0 && !jitPortableBackend
	if leaf {
		ctx.emitByte(0xC3)
		// Discard the two unresolved prologue-to-morestack fixups. A proven leaf
		// enters after the prologue and cannot reach either edge; all body-local
		// labels still resolve normally before relocation.
		bodyOffset := int32(uintptr(leafBody) - uintptr(ctx.Start))
		kept := ctx.Fixups[:0]
		for _, fixup := range ctx.Fixups {
			if fixup.CodePos >= bodyOffset {
				kept = append(kept, fixup)
			}
		}
		ctx.Fixups = kept
		ctx.ResolveFixupsFinal()
		bodyLength := int(uintptr(ctx.Ptr) - uintptr(leafBody))
		destination := unsafe.Slice((*byte)(buf.ptr), bodyLength)
		source := unsafe.Slice((*byte)(leafBody), bodyLength)
		copy(destination, source)
		buf.stackFrameSize = 0
		buf.stackMaps = nil
		return bodyLength, ctx.ConstRoots, false, false, nil
	}

	frameSize := (ctx.MaxBPOffset + ctx.MaxSpillOffset + 15) &^ 15
	buf.stackFrameSize = frameSize
	jitPatchRuntimeFrame(ctx, frameFixup, frameSize)
	jitEmitRuntimeReturn(ctx)

	ctx.MarkLabel(frameInit)
	if frameRoots := jitSortedFrameRoots(ctx.FrameRoots); len(frameRoots) != 0 {
		ctx.emitXorReg(RegR11)
		for _, root := range frameRoots {
			base := RegRSP
			if root.base == jitStackRootFrameBP {
				base = RegRBP
			}
			ctx.EmitStoreRegMem(RegR11, base, root.offset)
		}
	}
	ctx.EmitJmp(frameBody)

	ctx.MarkLabel(stackGrow)
	recordBytes := int32(8)
	if jitPortableBackend {
		recordBytes = 16
	}
	jitPatchRuntimeStackCheck(ctx, stackCheckFixup, frameSize+ctx.MaxDynamicSP+recordBytes, stackGrow)
	jitEmitRuntimeStackGrow(ctx, jitStorageSignature(abi), stackRetry)

	arenaOffset := 0
	if buf.reservation != nil {
		arenaOffset = buf.reservation.offset
	}
	buf.stackMaps = ctx.finalizeStackMaps(frameSize, arenaOffset)
	ctx.ResolveFixupsFinal()
	codeLen = int(uintptr(ctx.Ptr) - uintptr(ctx.Start))
	jitFlushInstructionCache(uintptr(ctx.Start), uintptr(ctx.Ptr))
	return codeLen, ctx.ConstRoots, false, false, nil
}

// Prepare the entry conventions at initialization, including the type
// cache used by stack-growth emission. Compilation only reads register masks;
// repeated scalar/range/multi readers must not rebuild allocating ABI layouts.
var jitStorageInputRegisters = func() [jitStorageABICount]uint64 {
	var masks [jitStorageABICount]uint64
	for abi := jitStorageGetValueABI; abi < jitStorageABICount; abi++ {
		c := jitConventionForType(jitStorageSignature(abi))
		for _, input := range c.Inputs {
			for _, part := range input.Parts {
				if part.Location.Kind != jit.InRegister || part.Location.Register.Class != jit.IntegerRegister {
					panic("jit: unsupported storage entry location")
				}
				masks[abi] |= 1 << part.Location.Register.Number
			}
		}
	}
	return masks
}()

func jitStorageABIInputRegisters(abi jitStorageABI) uint64 {
	return jitStorageInputRegisters[abi]
}

func (ctx *JITContext) emitStoreRegMem32(src, base Reg, disp int32) {
	if jitPortableBackend {
		jitArchEmitStore32(ctx, src, base, disp)
		return
	}
	rex := byte(0x40)
	needRex := false
	if src >= 8 {
		rex |= 0x04
		needRex = true
	}
	if base >= 8 {
		rex |= 0x01
		needRex = true
	}
	baseEnc := byte(base & 7)
	srcEnc := byte(src & 7)
	emitPrefix := func() {
		if needRex {
			ctx.emitByte(rex)
		}
	}
	if disp == 0 && baseEnc != 5 {
		emitPrefix()
		ctx.emitBytes(0x89, srcEnc<<3|baseEnc)
		if baseEnc == 4 {
			ctx.emitByte(0x24)
		}
	} else if disp >= -128 && disp <= 127 {
		emitPrefix()
		ctx.emitBytes(0x89, 0x40|srcEnc<<3|baseEnc)
		if baseEnc == 4 {
			ctx.emitByte(0x24)
		}
		ctx.emitByte(byte(int8(disp)))
	} else {
		emitPrefix()
		ctx.emitBytes(0x89, 0x80|srcEnc<<3|baseEnc)
		if baseEnc == 4 {
			ctx.emitByte(0x24)
		}
		ctx.emitU32(uint32(disp))
	}
}

func (ctx *JITContext) emitMovRegMem32(dst, base Reg, disp int32) {
	ctx.emitRegMemOp32(0x8B, dst, base, disp)
}

func jitStorageSignature(abi jitStorageABI) reflect.Type {
	switch abi {
	case jitStorageGetValueABI:
		return jitRuntimeSignature[JITStorageGetValueFunc]()
	case jitStorageGetValueRangeABI:
		return jitRuntimeSignature[JITStorageGetValueRangeFunc]()
	case jitStorageGetValueMultiABI:
		return jitRuntimeSignature[JITStorageGetValueMultiFunc]()
	case jitMapReduceBufferABI:
		return jitRuntimeSignature[JITMapReduceBufferFunc]()
	case jitVectorFilterABI:
		return jitRuntimeSignature[jitVectorKernel]()
	case jitFilterBufferABI:
		return jitRuntimeSignature[JITFilterBufferFunc]()
	default:
		panic("jit: unknown storage ABI")
	}
}
