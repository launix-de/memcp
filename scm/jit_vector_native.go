//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "unsafe"

func (ctx *JITContext) beginVectorLeaf() {
	// Reserve v0 for masks / multiply and ABI word 4 for loads and broadcasts.
	ctx.AllFPRegs = uint64(0xfe) << RegX0
	ctx.FreeFPRegs = ctx.AllFPRegs
	ctx.FreeRegs &^= 1 << GoABIIntRegs[4]

	jitNativeVector{}.begin(ctx)
}

// A leaf owns its register set until return. Use the normal allocator but
// decline spills because scalar spill slots cannot hold a whole vector.
func (ctx *JITContext) vectorValue(typ, lanes uint8) JITValueDesc {
	if ctx.FreeFPRegs&^ctx.ProtectedRegs == 0 {
		panic(jitVectorUnsupported{})
	}
	return JITValueDesc{Type: typ, Loc: LocVector, Lanes: lanes, Reg: ctx.AllocFPReg(), RegClass: JITRegisterClassFP, NoHeapPointer: true}
}

func (ctx *JITContext) broadcastInt(x JITValueDesc, lanes uint8) Reg {
	if x.Lanes != 0 {
		if x.Lanes != lanes || x.Loc != LocVector {
			panic(jitVectorUnsupported{})
		}
		return x.Reg
	}
	dst := ctx.vectorValue(tagInt, lanes)
	tmp := GoABIIntRegs[4]
	switch x.Loc {
	case LocImm:
		ctx.EmitMovRegImm64(tmp, uint64(x.Imm.Int()))
	case LocReg:
		ctx.EmitMovRegReg(tmp, x.Reg)
		ctx.FlushRegisterMoves() // The native broadcast reads tmp directly.
	default:
		panic(jitVectorUnsupported{})
	}
	jitNativeVector{}.broadcast(ctx, uint8(dst.Reg-RegX0))
	return dst.Reg
}

func (ctx *JITContext) emitVectorBinary(op JITIntOp, typ uint8, a, b JITValueDesc) JITValueDesc {
	lanes := max(a.Lanes, b.Lanes)
	if int(lanes) != jitVectorLanes() {
		panic(jitVectorUnsupported{})
	}
	x, y := ctx.broadcastInt(a, lanes), ctx.broadcastInt(b, lanes)
	dst := ctx.vectorValue(typ, lanes)
	jitNativeVector{}.binary(ctx, op, uint8(dst.Reg-RegX0), uint8(x-RegX0), uint8(y-RegX0))
	return dst
}

// Resolve arguments and emit each nested builtin while walking the expression
// once. Captures, lazy forms and non-uniform types stay on the scalar path.
func (c *JITContext) emitUnboxedExpression(proc *Proc, x Scmer, inputs []JITValueDesc) JITValueDesc {
	x = serialProcBody(x)
	if i, ok := serialProcArgumentIndex(proc, x); ok && i < len(inputs) {
		return inputs[i]
	}
	if x.IsInt() {
		return jitIntImmediate(x.Int())
	}
	if !x.IsSlice() || len(x.Slice()) < 2 {
		panic(jitVectorUnsupported{})
	}
	call := x.Slice()
	if _, shadowed := serialProcArgumentIndex(proc, call[0]); shadowed {
		panic(jitVectorUnsupported{})
	}
	native, ok := serialProcResolveNative(proc, call[0])
	if !ok {
		panic(jitVectorUnsupported{})
	}
	decl := DeclarationForValue(native)
	if decl == nil || decl.Type == nil || !decl.Type.Const || decl.Type.HasSideEffects || decl.IsSpecialForm {
		panic(jitVectorUnsupported{})
	}
	var args [4]JITValueDesc
	if len(call)-1 > len(args) {
		panic(jitVectorUnsupported{})
	}
	for i, arg := range call[1:] {
		args[i] = c.emitUnboxedExpression(proc, arg, inputs)
	}
	return decl.Type.emitUnboxed(c, call[1:], args[:len(call)-1])
}

// CompileJITVectorFilter emits a leaf over contiguous main rows. Byte offsets
// in the first two ABI words are shared by all columns. The third word points
// to their directory and the fourth to the next output lane.
func CompileJITVectorFilter(proc *Proc, columns []JITVectorColumn) *JITVectorFilter {
	lanes := jitVectorLanes()
	if lanes == 0 || proc == nil || len(columns) == 0 || len(columns) > 7 || !proc.Params.IsSlice() || len(proc.Params.Slice()) != len(columns) {
		return nil
	}
	rows := len(columns[0].Words)
	for _, col := range columns {
		rows = min(rows, len(col.Words))
	}
	if rows < lanes {
		return nil
	}
	emit := func(ctx *JITContext) {
		arch := jitNativeVector{}
		ctx.beginVectorLeaf()
		width := uint8(lanes)
		// Offsets are constant across all batches. Broadcast once per call,
		// then decode each input in place before emitting the predicate.
		var offsets [7]Reg
		for i, col := range columns {
			if col.Offset != 0 {
				offsets[i] = ctx.broadcastInt(jitIntImmediate(col.Offset), width)
			}
		}
		loop := ctx.ReserveLabel()
		ctx.MarkLabel(loop)
		var inputs [7]JITValueDesc
		for i, col := range columns {
			tmp := GoABIIntRegs[4]
			ctx.EmitMovRegMem(tmp, RegRCX, int32(uintptr(i)*unsafe.Sizeof(col)+unsafe.Offsetof(col.Words)))
			ctx.EmitAddInt64(tmp, RegRAX)
			inputs[i] = ctx.vectorValue(tagInt, width)
			r := uint8(inputs[i].Reg - RegX0)
			arch.load(ctx, r)
			if offsets[i] != 0 {
				arch.binary(ctx, JITIntAdd, r, r, uint8(offsets[i]-RegX0))
			}
		}
		out := ctx.emitUnboxedExpression(proc, proc.Body, inputs[:len(columns)])
		if out.Type != tagBool || out.Loc != LocVector || out.Lanes != width {
			panic(jitVectorUnsupported{})
		}
		arch.store(ctx, uint8(out.Reg-RegX0))
		ctx.EmitAddRegImm32(GoABIIntRegs[3], int32(8*lanes))
		ctx.EmitAddRegImm32(RegRAX, int32(8*lanes))
		ctx.EmitCmpInt64(RegRAX, RegRBX)
		ctx.EmitJcc(CondSignedLess, loop)
		arch.end(ctx)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorFilterABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		return nil
	}
	return &JITVectorFilter{kernel: jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0])), columns: append([]JITVectorColumn(nil), columns...), rows: rows, lanes: lanes}
}
