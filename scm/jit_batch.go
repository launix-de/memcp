// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import (
	"math/bits"
	"unsafe"
)

// Reserve the generated work for a masked getter before allocating slots
// or emitting the loop. All columns in one kernel share the same budget.
func (ctx *JITContext) ReserveVectorLoop(units int) {
	if units > ctx.vectorLoopBudget {
		panic(jitVectorUnsupported{})
	}
	ctx.vectorLoopBudget -= units
}

// Shared across straight-line getters in one loop body. A cached result
// occupies its own frame slot below all per-getter temporaries.
type jitIndexValue struct {
	step, divisor int64
	slot          int32
}

// JITBatch emits a getter directly into the surrounding vector loop. Branch
// joins have stable frame homes. Temporaries live only until the getter
// returns and never allocate storage proportional to the number of rows.
type JITBatch struct {
	ctx    *JITContext
	width  uint8
	start  int32
	active JITValueDesc
}

func (ctx *JITContext) BeginBatch(idx JITValueDesc, rows uint64) JITBatch {
	if idx.Loc != LocSeries || idx.Lanes == 0 || rows < uint64(idx.Lanes) {
		panic(jitVectorUnsupported{})
	}
	if rows < uint64(ctx.vectorLimit) {
		ctx.vectorLimit = int(rows)
	}
	return JITBatch{ctx: ctx, width: idx.Lanes, start: ctx.BPOffset, active: JITIntImmediate(-1)}
}

func (b *JITBatch) finish(v JITValueDesc) JITValueDesc {
	if v.Loc == LocVectorStack || v.Loc == LocSeries {
		v.Reg = b.ctx.broadcastInt(v, b.width)
		v.Loc = LocVector
		v.RegClass = JITRegisterClassFP
	}
	b.ctx.FreeStack(b.ctx.BPOffset - b.start)
	return v
}
func (b *JITBatch) Result(v JITValueDesc) JITValueDesc { return b.finish(v) }
func (b *JITBatch) home() JITValueDesc {
	return JITValueDesc{Loc: LocVectorStack, StackOff: b.ctx.AllocStack(int32(b.width) * 8), Type: tagInt, Lanes: b.width, NoHeapPointer: true}
}

func (b *JITBatch) write(dst JITValueDesc, r Reg) {
	b.ctx.EmitLeaRegMem(GoABIIntRegs[4], RegRSP, dst.StackOff)
	jitNativeVector{}.storeTemp(b.ctx, uint8(r-RegX0))
}

func (b *JITBatch) save(v JITValueDesc) JITValueDesc {
	if v.Loc != LocVector {
		return v
	}
	slot := b.home()
	b.write(slot, v.Reg)
	return slot
}

// Op uses unsigned zero-extended lanes for uint32 operations. Narrowing
// after arithmetic preserves Go wraparound, including underflow before a phi.
func (b *JITBatch) Op(op JITIntOp, x, y JITValueDesc) JITValueDesc {
	if op == JITIntSub && y.Loc == LocImm && y.Imm.Int() == 0 {
		return x
	}
	if x.Loc == LocSeries || y.Loc == LocSeries {
		if x.Loc == LocImm && (op == JITIntMul || op == JITIntAdd) {
			x, y = y, x
		}
		if x.Loc == LocSeries && y.Loc == LocImm && uint64(y.Imm.Int()) <= 1<<32-1 {
			if op == JITIntMul || op == JITIntAdd || ((op == JITUintQuo || op == JITUintRem) && y.Imm.Int() > 0 && x.Imm.Int()%y.Imm.Int() == 0) {
				return seriesOp(op, x, y)
			}
		}
		if x.Loc == LocSeries && x.MemPtr == 0 && y.Loc == LocImm && (op == JITUintQuo || op == JITUintRem) && b.active.Loc == LocImm && b.active.Imm.Int() == -1 {
			entry := &b.ctx.vectorIndex[0]
			if op == JITUintRem {
				entry = &b.ctx.vectorIndex[1]
			}
			if entry.divisor != 0 && entry.step == x.Imm.Int() && entry.divisor == y.Imm.Int() {
				return JITValueDesc{Loc: LocVectorStack, StackOff: entry.slot, Type: tagInt, Lanes: b.width, NoHeapPointer: true}
			}
			if entry.divisor == 0 && b.start == b.ctx.BPOffset {
				dst := b.home()
				b.start = b.ctx.BPOffset
				b.assign(dst, b.Op(op, b.materialize(x), y))
				*entry = jitIndexValue{x.Imm.Int(), y.Imm.Int(), dst.StackOff}
				b.ctx.FreeStack(b.ctx.BPOffset - b.start)
				return dst
			}
		}
		x = b.materialize(x)
		y = b.materialize(y)
	}
	if x.Loc == LocImm && y.Loc == LocImm {
		v := b.ctx.EmitIntValue(op, x, y)
		if v.Type == tagBool {
			if v.Imm.Bool() {
				return JITIntImmediate(-1)
			}
			return JITIntImmediate(0)
		}
		return v
	}
	if op == JITUintQuo || op == JITUintRem {
		k := uint64(y.Imm.Int())
		if y.Loc != LocImm || bits.OnesCount64(k) != 1 {
			panic(jitVectorUnsupported{})
		}
		if op == JITUintQuo {
			op = JITUintShr
			y = JITIntImmediate(int64(bits.TrailingZeros64(k)))
		} else {
			op = JITIntAnd
			y = JITIntImmediate(int64(k - 1))
		}
	}
	if y.Loc == LocImm {
		n := y.Imm.Int()
		switch op {
		case JITUintShl, JITUintShr:
			if n == 0 {
				return x
			}
			if uint64(n) >= 64 {
				return JITIntImmediate(0)
			}
		case JITIntOr, JITIntAdd, JITIntSub, JITIntXor:
			if n == 0 {
				return x
			}
		case JITIntMul:
			if n == 1 {
				return x
			}
			if n == 0 {
				return y
			}
		case JITIntAnd:
			if n == -1 {
				return x
			}
			if n == 0 {
				return y
			}
		}
	}
	if x.Loc == LocImm && (op == JITIntAnd || op == JITIntOr || op == JITIntAdd || op == JITIntMul) {
		return b.Op(op, y, x)
	}
	free := b.ctx.FreeFPRegs
	v := b.ctx.emitVectorBinary(op, tagInt, x, y)
	result := b.save(v)
	b.ctx.FreeFPRegs = free
	return result
}
func (b *JITBatch) materialize(x JITValueDesc) JITValueDesc {
	if x.Loc != LocSeries {
		return x
	}
	free := b.ctx.FreeFPRegs
	r := b.ctx.broadcastInt(x, b.width)
	dst := b.home()
	b.write(dst, r)
	b.ctx.FreeFPRegs = free
	return dst
}

// Load reads an immutable Go slice. Inactive lanes always address element
// zero. They must never dereference a speculative pivot or a discarded word.
func (b *JITBatch) Load(data []uint64, index JITValueDesc) JITValueDesc {
	if index.Loc == LocSeries && index.Imm.Int() == 1 && b.active.Loc == LocImm && b.active.Imm.Int() == -1 {
		return b.ctx.VectorLoadUint64(data, index)
	}
	if len(data) == 0 {
		panic(jitVectorUnsupported{})
	}
	index = b.Op(JITIntAnd, index, b.active)
	if index.Loc == LocImm {
		i := uint64(index.Imm.Int())
		if i >= uint64(len(data)) {
			panic(jitVectorUnsupported{})
		}
		return JITIntImmediate(int64(data[i]))
	}
	return b.gather(index, uintptr(unsafe.Pointer(&data[0])), 0)
}

// LoadArg applies the same speculative lane protection to a borrowed slice.
func (b *JITBatch) LoadArg(slot int32, index JITValueDesc) JITValueDesc {
	return b.gather(b.Op(JITIntAnd, index, b.active), 0, slot)
}
func (b *JITBatch) gather(index JITValueDesc, base uintptr, slot int32) JITValueDesc {
	c := b.ctx
	free := c.FreeFPRegs
	src := c.broadcastInt(index, b.width)
	dst := c.vectorValue(tagInt, b.width)
	if base != 0 {
		c.EmitMovRegImm64(GoABIIntRegs[4], uint64(base))
	} else {
		c.EmitMovRegMem(GoABIIntRegs[4], RegRSP, slot)
	}
	jitNativeVector{}.gather(c, uint8(dst.Reg-RegX0), uint8(src-RegX0))
	v := b.save(dst)
	c.FreeFPRegs = free
	return v
}

// Slot is a loop-carried value or the accumulated mask of a join.
func (b *JITBatch) Slot(init JITValueDesc) JITValueDesc {
	dst := b.home()
	b.assign(dst, init)
	return dst
}
func (b *JITBatch) assign(dst, src JITValueDesc) {
	free := b.ctx.FreeFPRegs
	b.write(dst, b.ctx.broadcastInt(src, b.width))
	b.ctx.FreeFPRegs = free
}

func (b *JITBatch) Active(mask JITValueDesc) { b.active = mask }
func (b *JITBatch) Select(mask, x, y JITValueDesc) JITValueDesc {
	if mask.Loc == LocImm {
		if mask.Imm.Int() != 0 {
			return x
		}
		return y
	}
	return b.Op(JITIntXor, y, b.Op(JITIntAnd, mask, b.Op(JITIntXor, x, y)))
}

// Merge updates only the lanes taking an incoming edge. All phi inputs on
// the edge are captured by the generator before any destination changes.
func (b *JITBatch) Merge(dst, src, mask JITValueDesc) {
	b.assign(dst, b.Select(mask, src, dst))
}
func (b *JITBatch) Join(dst, mask JITValueDesc) { b.assign(dst, b.Op(JITIntOr, dst, mask)) }
func (b *JITBatch) Clear(dst JITValueDesc)      { b.assign(dst, JITIntImmediate(0)) }
func (b *JITBatch) Any(mask JITValueDesc, label JITLabel) {
	if mask.Loc == LocImm {
		if mask.Imm.Int() != 0 {
			b.ctx.EmitJmp(label)
		}
		return
	}
	tmp := GoABIIntRegs[4]
	for i := int32(0); i < int32(b.width); i++ {
		b.ctx.EmitMovRegMem(tmp, RegRSP, mask.StackOff+8*i)
		b.ctx.EmitCmpRegImm32(tmp, 0)
		b.ctx.EmitJcc(CondNotEqual, label)
	}
}

// Only cache hints explicitly declared independent of the returned value
// may share a load. An atomic store publishes the last contributing lane.
func (b *JITBatch) LoadHint(p unsafe.Pointer) JITValueDesc {
	c := b.ctx
	c.EmitMovRegImm64(GoABIIntRegs[4], uint64(uintptr(p)))
	c.EmitAtomicLoad64(RegR11, GoABIIntRegs[4], 0)
	slot := b.home()
	for i := int32(0); i < int32(b.width); i++ {
		c.EmitStoreRegMem(RegR11, RegRSP, slot.StackOff+i*8)
	}
	return slot
}
func (b *JITBatch) StoreHint(p unsafe.Pointer, x JITValueDesc) {
	c := b.ctx
	if x.Loc != LocVectorStack {
		x = b.Slot(x)
	}
	done := c.ReserveLabel()
	for i := int32(b.width) - 1; i >= 0; i-- {
		skip := c.ReserveLabel()
		if b.active.Loc == LocVectorStack {
			c.EmitMovRegMem(RegR11, RegRSP, b.active.StackOff+i*8)
			c.EmitCmpRegImm32(RegR11, 0)
			c.EmitJcc(CondEqual, skip)
		} else if b.active.Imm.Int() == 0 {
			break
		}
		c.EmitMovRegMem(RegR11, RegRSP, x.StackOff+i*8)
		c.EmitMovRegImm64(GoABIIntRegs[4], uint64(uintptr(p)))
		c.EmitAtomicStore64(RegR11, GoABIIntRegs[4], 0)
		c.EmitJmp(done)
		c.MarkLabel(skip)
	}
	c.MarkLabel(done)
}

// Conditional syntax may merge only proven non-null primitive lanes.
// The payload of true is an all-ones mask, including uniform booleans.
func batchPayload(v JITValueDesc) JITValueDesc {
	if v.Type != tagBool && v.Type != tagInt {
		return JITVectorUnsupported()
	}
	if v.Type == tagBool && v.Loc == LocImm {
		if v.Imm.Bool() {
			return JITIntImmediate(-1)
		}
		return JITIntImmediate(0)
	}
	v.Type = tagInt
	return v
}
func batchTyped(v JITValueDesc, t uint8) JITValueDesc {
	if t == tagBool && v.Loc == LocImm {
		v.Imm = NewBool(v.Imm.Int() != 0)
	}
	v.Type = t
	return v
}

// JITBatchFunc is a leaf inside one kernel. The caller and callee share
// the kernel frame. Its arguments, mask and result have stable vector homes.
// Slice addresses are borrowed from the bound columns for this kernel.
type JITBatchFunc struct {
	entry        int
	skip         JITLabel
	base, stride int32
	args, slices int
	previous     JITValueDesc
}

func (f *JITBatchFunc) Arg(i int) JITValueDesc {
	return JITValueDesc{Loc: LocVectorStack, StackOff: f.base + int32(i)*f.stride, Type: tagInt, Lanes: uint8(f.stride / 8), NoHeapPointer: true}
}
func (f *JITBatchFunc) Slice(i int) int32 {
	return f.base + int32(f.args+2)*f.stride + int32(i)*8
}

func (b *JITBatch) BeginFunc(args, slices int) JITBatchFunc {
	c := b.ctx
	stride := int32(b.width) * 8
	f := JITBatchFunc{args: args, slices: slices, stride: stride, base: c.AllocStack(int32(args+2)*stride + int32(slices)*8), skip: c.ReserveLabel(), previous: b.active}
	c.EmitJmp(f.skip)
	f.entry = c.Offset()
	b.active = f.Arg(args)
	return f
}
func (b *JITBatch) EndFunc(f *JITBatchFunc, result JITValueDesc) {
	b.assign(f.Arg(f.args+1), result)
	b.ctx.FlushRegisterMoves()
	jitNativeVector{}.returnLocal(b.ctx)
	b.ctx.MarkLabel(f.skip)
	b.active = f.previous
	// The leaf cannot call another leaf or hold pointers in scratch slots.
	// Its temporaries must not overlap any live argument of a later call.
}

func (b *JITBatch) Call(f *JITBatchFunc, args []JITValueDesc, data [][]uint64) JITValueDesc {
	if len(args) != f.args || len(data) != f.slices {
		panic(jitVectorUnsupported{})
	}
	c := b.ctx
	for i, v := range args {
		b.assign(f.Arg(i), v)
	}
	b.assign(f.Arg(f.args), b.active)
	for i, d := range data {
		if len(d) == 0 {
			panic(jitVectorUnsupported{})
		}
		c.EmitMovRegImm64(GoABIIntRegs[4], uint64(uintptr(unsafe.Pointer(&d[0]))))
		c.EmitStoreRegMem(GoABIIntRegs[4], RegRSP, f.Slice(i))
	}
	c.FlushRegisterMoves()
	jitNativeVector{}.callLocal(c, f.entry)
	return b.Slot(f.Arg(f.args + 1))
}
