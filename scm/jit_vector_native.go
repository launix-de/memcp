//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import (
	"math/bits"
	"reflect"
	"unsafe"
)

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

// The address embedded in a kernel must stay valid for its entire life.
// All supported widths read a prefix of this immutable lane index vector.
var jitLaneIndices = [...]uint64{0, 1, 2, 3}

// Materialize (row + lane) * step + base directly in vector registers.
// The loop cursor is a byte offset. Only its conversion is uniform.
func (ctx *JITContext) emitSeries(x JITValueDesc) Reg {
	arch := jitNativeVector{}
	free := ctx.FreeFPRegs
	dst := ctx.vectorValue(tagInt, x.Lanes)
	r := uint8(dst.Reg - RegX0)
	tmp := GoABIIntRegs[4]
	ctx.EmitMovRegReg(tmp, x.Reg)
	ctx.EmitShrRegImm8(tmp, 3)
	arch.broadcast(ctx, r)
	ctx.EmitMovRegImm64(tmp, uint64(uintptr(unsafe.Pointer(&jitLaneIndices[0]))))
	arch.load(ctx, 0)
	arch.binary(ctx, JITIntAdd, r, r, 0)
	if step := uint64(x.Imm.Int()); step != 1 {
		op := JITIntMul
		if bits.OnesCount64(step) == 1 {
			op = JITUintShl
			step = uint64(bits.TrailingZeros64(step))
		}
		dst = ctx.emitVectorBinary(op, tagInt, dst, JITIntImmediate(int64(step)))
		r = uint8(dst.Reg - RegX0)
	}
	if x.MemPtr != 0 {
		ctx.EmitMovRegImm64(tmp, uint64(x.MemPtr))
		arch.broadcast(ctx, 0)
		arch.binary(ctx, JITIntAdd, r, r, 0)
	}
	ctx.FreeFPRegs = free &^ (1 << dst.Reg)
	return dst.Reg
}

func (ctx *JITContext) broadcastInt(x JITValueDesc, lanes uint8) Reg {
	if x.Loc == LocSeries && x.Lanes == lanes {
		return ctx.emitSeries(x)
	}
	if x.Loc == LocVectorStack && x.Lanes == lanes {
		ctx.EmitLeaRegMem(GoABIIntRegs[4], RegRSP, x.StackOff)
		d := ctx.vectorValue(x.Type, lanes)
		jitNativeVector{}.load(ctx, uint8(d.Reg-RegX0))
		return d.Reg
	}
	if x.Loc == LocVectorMem && x.Lanes == lanes {
		tmp := GoABIIntRegs[4]
		ctx.EmitMovRegImm64(tmp, uint64(x.MemPtr))
		ctx.EmitAddInt64(tmp, x.Reg)
		d := ctx.vectorValue(x.Type, lanes)
		jitNativeVector{}.load(ctx, uint8(d.Reg-RegX0))
		return d.Reg
	}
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
	free := ctx.FreeFPRegs
	x, y := ctx.broadcastInt(a, lanes), ctx.broadcastInt(b, lanes)
	// A freshly loaded left operand has no other owner. Multiplication
	// needs a separate destination for its cross-products.
	var dst JITValueDesc
	if a.Loc != LocVector && op != JITIntMul {
		dst = JITValueDesc{Loc: LocVector, Lanes: lanes, Type: typ, Reg: x, RegClass: JITRegisterClassFP, NoHeapPointer: true}
	} else {
		dst = ctx.vectorValue(typ, lanes)
	}
	jitNativeVector{}.binary(ctx, op, uint8(dst.Reg-RegX0), uint8(x-RegX0), uint8(y-RegX0))
	ctx.FreeFPRegs = free &^ (1 << dst.Reg)
	return dst
}

// Resolve arguments and emit each nested builtin while walking the expression
// once. Captures, lazy forms and non-uniform types stay on the scalar path.
func (c *JITContext) emitUnboxedExpression(proc *Proc, x Scmer, inputs []JITValueDesc, predicate bool, region *jitLaneRegion) JITValueDesc {
	x = serialProcBody(x)
	if i, ok := serialProcArgumentIndex(proc, x); ok && i < len(inputs) {
		if inputs[i].Loc == LocNone {
			panic(jitVectorUnsupported{})
		}
		if region != nil {
			return region.input(c, inputs[i])
		}
		return inputs[i]
	}
	if x.IsInt() {
		return JITIntImmediate(x.Int())
	}
	if x.IsString() || x.IsBool() {
		return JITValueDesc{Loc: LocImm, Type: x.GetTag(), Imm: x}
	}
	if !x.IsSlice() || len(x.Slice()) < 2 {
		panic(jitVectorUnsupported{})
	}
	call := x.Slice()
	if _, shadowed := serialProcArgumentIndex(proc, call[0]); shadowed {
		panic(jitVectorUnsupported{})
	}
	if call[0].GetTag() == tagSpecialForm {
		if region != nil {
			return JITVectorUnsupported()
		}
		d := DeclarationForValue(call[0])
		if d == nil || d.Type == nil || !d.Type.jitUnboxed || !d.Type.Const || d.Type.HasSideEffects || len(call) > maxVectorInputs+1 {
			return JITVectorUnsupported()
		}
		var args [maxVectorInputs]JITValueDesc
		free, regs := c.FreeFPRegs, c.FreeRegs
		b := JITBatch{ctx: c, width: uint8(jitVectorLanes())}
		c.vectorLazy++
		for i, arg := range call[1:] {
			v := c.emitUnboxedExpression(proc, arg, inputs, false, nil)
			if v.Loc == LocVector {
				saved := b.save(v)
				saved.Type = v.Type
				v = saved
			}
			if v.Loc != LocVectorStack && v.Loc != LocImm {
				return JITVectorUnsupported()
			}
			args[i] = v
			c.FreeFPRegs, c.FreeRegs = free, regs
		}
		c.vectorLazy--
		return d.Type.emitUnboxed(c, call[1:], args[:len(call)-1])
	}
	native, ok := serialProcResolveNative(proc, call[0])
	if !ok {
		panic(jitVectorUnsupported{})
	}
	decl := DeclarationForValue(native)
	if decl == nil || decl.Type == nil || !decl.Type.Const || decl.Type.HasSideEffects || decl.IsSpecialForm {
		panic(jitVectorUnsupported{})
	}
	if region == nil && decl.Type.wantsLaneLoop(call[1:]) {
		return c.emitLaneRegion(proc, call, inputs, decl)
	}
	return c.emitVectorBuiltin(proc, call, inputs, decl, predicate, region)
}

func (c *JITContext) emitVectorBuiltin(proc *Proc, call []Scmer, inputs []JITValueDesc, decl *Declaration, predicate bool, region *jitLaneRegion) JITValueDesc {
	free := c.FreeRegs
	var args [5]JITValueDesc
	if len(call)-1 > len(args) {
		panic(jitVectorUnsupported{})
	}
	for i, arg := range call[1:] {
		args[i] = c.emitUnboxedExpression(proc, arg, inputs, false, region)
	}
	if predicate && jitLanePredicate(decl) {
		if args[0].Loc != LocLanePairs {
			return JITVectorUnsupported()
		}
		return decl.Type.JITEmit(c, call[1:], args[:len(call)-1], JITValueDesc{Loc: LocUnboxed, Type: tagBool})
	}
	v := decl.Type.emitUnboxed(c, call[1:], args[:len(call)-1])
	if region != nil {
		// Only the subtree result crosses this boundary. Siblings and the
		// loop cursor remain live, inputs are borrowed from the spill frame.
		c.FreeRegs = free
		if region.started {
			c.FreeRegs &= region.loopFree
		}
		if v.Loc == LocReg {
			c.FreeRegs &^= 1 << v.Reg
		} else if v.Loc != LocImm {
			return JITVectorUnsupported()
		}
	}
	return v
}

func (ctx *JITContext) activeLaneMask() JITValueDesc {
	if ctx.vectorMask == 0 {
		return JITValueDesc{}
	}
	return JITValueDesc{Loc: LocVector, Reg: ctx.vectorMask, Type: tagBool, Lanes: uint8(jitVectorLanes())}
}

// The recurrence must consume the accumulator exactly once, at its root.
// The map receives no descriptor for argument zero, so a second reference
// fails during ordinary expression emission without a second tree traversal.
type jitVectorMap struct {
	proc *Proc
	body Scmer
	fold JITVectorFold
}

func CompileJITVectorReducer(budget int, filter *Proc, predicates []JITVectorColumn, fn Scmer, proc *Proc, values []JITVectorColumn, acc Scmer) *JITVectorReducer {
	var m jitVectorMap
	if fn.GetTag() == tagFunc && len(values) == 0 {
		if decl := DeclarationForValue(fn); decl != nil && decl.VectorFold == JITFoldCount {
			m.fold = JITFoldCount
		}
	}
	if m.fold == JITFoldNone {
		if proc == nil || !proc.Params.IsSlice() || len(proc.Params.Slice()) != 1+len(values) {
			return nil
		}
		body := serialProcBody(proc.Body)
		if !body.IsSlice() || len(body.Slice()) != 3 {
			return nil
		}
		call := body.Slice()
		if _, shadowed := serialProcArgumentIndex(proc, call[0]); shadowed {
			return nil
		}
		native, ok := serialProcResolveNative(proc, call[0])
		if !ok {
			return nil
		}
		decl := DeclarationForValue(native)
		if decl == nil || (decl.VectorFold != JITFoldAdd && decl.VectorFold != JITFoldSum) {
			return nil
		}
		// Both declared folds are commutative for integer operands.
		if i, ok := serialProcArgumentIndex(proc, call[1]); ok && i == 0 {
			m = jitVectorMap{proc, call[2], decl.VectorFold}
		} else if i, ok := serialProcArgumentIndex(proc, call[2]); ok && i == 0 {
			m = jitVectorMap{proc, call[1], decl.VectorFold}
		} else {
			return nil
		}
	}
	if !acc.IsInt() && !(acc.IsNil() && m.fold == JITFoldSum) {
		return nil
	}
	loop := compileVectorLoop(budget, filter, predicates, values, m)
	if loop == nil {
		return nil
	}
	return &JITVectorReducer{loop: loop, fold: m.fold, filtered: filter != nil}
}

func CompileJITVectorFilter(budget int, proc *Proc, columns []JITVectorColumn) *JITVectorFilter {
	if proc == nil {
		return nil
	}
	return (*JITVectorFilter)(compileVectorLoop(budget, proc, columns, nil, jitVectorMap{}))
}

// All three modes use the same four ABI words. Loads of the same bound
// column in the predicate and map share a register, including its decode.
const maxVectorInputs = 16

func compileVectorLoop(budget int, filter *Proc, predicates, values []JITVectorColumn, m jitVectorMap) *jitVectorLoop {
	lanes := jitVectorLanes()
	if lanes == 0 || len(predicates) > maxVectorInputs || len(values) > 7 || (filter == nil) != (len(predicates) == 0) {
		return nil
	}
	if filter != nil && (!filter.Params.IsSlice() || len(filter.Params.Slice()) != len(predicates)) {
		return nil
	}
	columns := make([]JITVectorColumn, 0, len(predicates)+len(values))
	var slots [2 * maxVectorInputs]int
	for group, cols := range [][]JITVectorColumn{predicates, values} {
		for i, col := range cols {
			if col == nil || !reflect.ValueOf(col).Comparable() {
				return nil
			}
			j := 0
			for j < len(columns) && columns[j] != col {
				j++
			}
			if j == len(columns) {
				columns = append(columns, col)
			}
			slots[group*maxVectorInputs+i] = j
		}
	}
	if len(columns) == 0 || len(columns) > maxVectorInputs {
		return nil
	}
	rows := int(^uint32(0))
	emit := func(ctx *JITContext) {
		arch := jitNativeVector{}
		ctx.beginVectorLeaf()
		width := uint8(lanes)
		reduce := m.fold != JITFoldNone
		var sum, count Reg
		if reduce {
			if m.fold != JITFoldCount {
				sum = ctx.broadcastInt(JITIntImmediate(0), width)
			}
			if filter != nil {
				count = ctx.broadcastInt(JITIntImmediate(0), width)
			}
		}
		loop := ctx.ReserveLabel()
		ctx.MarkLabel(loop)
		ctx.vectorLoopBudget = budget
		ctx.vectorLimit = rows
		loaded := ctx.loadVectorColumns(columns, width)
		rows = ctx.vectorLimit
		if filter != nil {
			ctx.emitVectorPredicate(filter, &loaded, slots[:len(predicates)], count, width)
		}
		if sum != 0 {
			ctx.emitVectorSum(m, &loaded, slots[maxVectorInputs:maxVectorInputs+len(values)], sum, width)
		}
		ctx.EmitAddRegImm32(RegRAX, int32(8*lanes))
		ctx.EmitCmpInt64(RegRAX, RegRBX)
		ctx.EmitJcc(CondSignedLess, loop)
		if sum != 0 {
			arch.store(ctx, uint8(sum-RegX0))
		}
		if count != 0 {
			ctx.EmitAddRegImm32(GoABIIntRegs[3], int32(8*lanes))
			arch.store(ctx, uint8(count-RegX0))
		}
		arch.end(ctx)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorLoopABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		return nil
	}
	return &jitVectorLoop{kernel: jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0])), columns: columns, rows: rows, lanes: lanes}
}

func (ctx *JITContext) loadVectorColumns(columns []JITVectorColumn, width uint8) [maxVectorInputs]JITValueDesc {
	ctx.vectorIndex = [2]jitIndexValue{}
	var loaded [maxVectorInputs]JITValueDesc
	index := JITValueDesc{Loc: LocSeries, Reg: RegRAX, Type: tagInt, Imm: NewInt(1), Lanes: width}
	for i, source := range columns {
		free := ctx.FreeFPRegs
		v := source.JITEmit(ctx, index, JITValueDesc{Loc: LocUnboxed})
		if !JITVectorInputType(v.Type) {
			panic(jitVectorUnsupported{})
		}
		if v.Loc == LocVectorMem {
			v.Reg = ctx.broadcastInt(v, width)
			v.Loc = LocVector
			v.RegClass = JITRegisterClassFP
			v.NoHeapPointer = true
			v.MemPtr = 0
		}
		if v.Loc == LocVector && v.Lanes == width {
			if len(columns) > 3 {
				// Keep enough registers for the expression even on a wide input.
				b := JITBatch{ctx: ctx, width: width}
				v = b.save(v)
			} else {
				free &^= 1 << v.Reg
			}
		} else if v.Loc != LocImm && !(v.Loc == LocLanePairs && v.Lanes == width) {
			panic(jitVectorUnsupported{})
		}
		ctx.FreeFPRegs = free
		loaded[i] = v
	}
	return loaded
}

func (ctx *JITContext) emitVectorPredicate(filter *Proc, loaded *[maxVectorInputs]JITValueDesc, slots []int, count Reg, width uint8) {
	arch := jitNativeVector{}
	var args [maxVectorInputs + 1]JITValueDesc

	for i := range slots {
		args[i] = loaded[slots[i]]
	}
	free := ctx.FreeFPRegs
	mask := ctx.emitUnboxedExpression(filter, filter.Body, args[:len(slots)], true, nil)
	if mask.Type == tagBool && mask.Loc == LocVectorStack {
		mask.Reg = ctx.broadcastInt(mask, width)
		mask.Loc = LocVector
	}
	if mask.Type != tagBool || mask.Loc != LocVector || mask.Lanes != width {
		panic(jitVectorUnsupported{})
	}
	ctx.FreeFPRegs = free &^ (1 << mask.Reg)
	if count != 0 {
		ctx.vectorMask = mask.Reg
		// True is all ones, so subtracting the mask counts hits.
		arch.binary(ctx, JITIntSub, uint8(count-RegX0), uint8(count-RegX0), uint8(mask.Reg-RegX0))
	} else {
		arch.store(ctx, uint8(mask.Reg-RegX0))
		ctx.EmitAddRegImm32(GoABIIntRegs[3], int32(8*width))
	}
}

func (ctx *JITContext) emitVectorSum(m jitVectorMap, loaded *[maxVectorInputs]JITValueDesc, slots []int, sum Reg, width uint8) {
	arch := jitNativeVector{}
	var args [maxVectorInputs + 1]JITValueDesc

	for i := range slots {
		args[i+1] = loaded[slots[i]]
	}
	value := ctx.emitUnboxedExpression(m.proc, m.body, args[:1+len(slots)], false, nil)
	if value.Type != tagInt {
		panic(jitVectorUnsupported{})
	}
	v := uint8(ctx.broadcastInt(value, width) - RegX0)
	if ctx.vectorMask != 0 {
		mask := uint8(ctx.vectorMask - RegX0)
		arch.binary(ctx, JITIntAnd, mask, mask, v)
		v = mask
	}
	arch.binary(ctx, JITIntAdd, uint8(sum-RegX0), uint8(sum-RegX0), v)
}
