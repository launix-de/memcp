//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "unsafe"

// Resolve arguments and emit each nested builtin while walking the expression
// once. Captures, lazy forms and non-uniform types stay on the scalar path.
func (c *jitVectorContext) expression(proc *Proc, x Scmer, inputs []jitVectorValue) jitVectorValue {
	x = serialProcBody(x)
	if i, ok := serialProcArgumentIndex(proc, x); ok && i < len(inputs) {
		return inputs[i]
	}
	if x.IsInt() {
		return c.integer(x.Int())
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
	var args [4]jitVectorValue
	if len(call)-1 > len(args) {
		panic(jitVectorUnsupported{})
	}
	for i, arg := range call[1:] {
		args[i] = c.expression(proc, arg, inputs)
	}
	return decl.Type.JITEmitVector(c, args[:len(call)-1])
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
		c := jitVectorContext{JITContext: ctx, backend: arch}
		arch.begin(ctx)
		// Offsets are constant across all batches. Broadcast once per call,
		// then decode each input in place before emitting the predicate.
		var offsets [7]uint8
		for i, col := range columns {
			if col.Offset != 0 {
				offsets[i] = c.register(c.integer(col.Offset))
			}
		}
		loop := ctx.ReserveLabel()
		ctx.MarkLabel(loop)
		var inputs [7]jitVectorValue
		for i, col := range columns {
			tmp := GoABIIntRegs[4]
			ctx.EmitMovRegMem(tmp, RegRCX, int32(uintptr(i)*unsafe.Sizeof(col)+unsafe.Offsetof(col.Words)))
			ctx.EmitAddInt64(tmp, RegRAX)
			r := c.alloc()
			arch.load(ctx, r)
			if offsets[i] != 0 {
				arch.binary(ctx, jitVectorAdd, r, r, offsets[i])
			}
			inputs[i] = jitVectorValue{tag: tagInt, reg: r}
		}
		out := c.expression(proc, proc.Body, inputs[:len(columns)])
		if out.tag != tagBool || out.uniform {
			panic(jitVectorUnsupported{})
		}
		arch.store(ctx, out.reg)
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
