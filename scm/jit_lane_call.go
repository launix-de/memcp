//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "unsafe"

// emitIntLaneCall is the scalar boundary of the vector storage ABI. The
// generator supplies a pure, statically bound int64 helper. Each enabled
// lane calls the ordinary Go ABI in row order, with zero for disabled lanes.
func (ctx *JITContext) emitIntLaneCall(address uint64, args []JITValueDesc, mask JITValueDesc) JITValueDesc {
	width := uint8(jitVectorLanes())
	if ctx.vectorLazy != 0 || width == 0 || len(args) == 0 || len(args) > len(GoABIIntRegs) || ctx.ProtectedRegs != 0 || ctx.DynamicSP != 0 {
		panic(jitVectorUnsupported{})
	}
	if ctx.scalarRegion {
		// The enclosing loop owns the mask and the vector spill frame.
		var words [16]goCallArgWord
		var results [16]Reg
		for _, a := range args {
			if a.Type != tagInt || (a.Loc != LocImm && a.Loc != LocReg) {
				return JITVectorUnsupported()
			}
		}
		if ctx.FreeRegs == 0 {
			return JITVectorUnsupported()
		}
		regs := ctx.EmitGoCall(address, ctx.flattenArgs(args, &words), 1, &results, nil)
		return JITValueDesc{Loc: LocReg, Reg: regs[0], Type: tagInt, NoHeapPointer: true}
	}
	if mask.Loc != LocNone && (mask.Type != tagBool || mask.Loc != LocVector || mask.Lanes != width) {
		panic(jitVectorUnsupported{})
	}
	varying := mask.Loc != LocNone
	for _, a := range args {
		varying = varying || a.Loc == LocVector
		if a.Type != tagInt || (a.Loc != LocVector && a.Loc != LocReg && a.Loc != LocImm) || (a.Loc == LocVector && a.Lanes != width) {
			panic(jitVectorUnsupported{})
		}
	}
	frame := ctx.spillLaneFrame(width)
	// Uniform subexpressions remain scalar, including their return values.
	resultBytes := int32(width) * 8
	if !varying {
		resultBytes = 8
	}
	base := ctx.AllocStack(resultBytes)
	var words [16]goCallArgWord
	for lane := int32(0); lane < resultBytes; lane += 8 {
		var skip JITLabel
		if mask.Loc != LocNone {
			if frame.homes[mask.Reg] < 0 {
				panic(jitVectorUnsupported{})
			}
			skip = ctx.ReserveLabel()
			ctx.EmitMovRegImm64(RegR11, 0)
			ctx.EmitStoreRegMem(RegR11, RegRSP, base+lane)
			ctx.EmitMovRegMem(RegR11, RegRSP, frame.homes[mask.Reg]+lane)
			ctx.EmitCmpRegImm32(RegR11, 0)
			ctx.EmitJcc(CondEqual, skip)
		}
		for i := range args {
			words[i] = frame.operand(&args[i], lane)
		}
		ctx.EmitGoCallToStack(address, words[:len(args)], []int32{base + lane})
		if mask.Loc != LocNone {
			ctx.MarkLabel(skip)
		}
	}
	frame.restore(ctx)
	if !varying {
		if ctx.FreeRegs == 0 {
			panic(jitVectorUnsupported{})
		}
		r := ctx.AllocReg()
		ctx.EmitMovRegMem(r, RegRSP, base)
		return JITValueDesc{Loc: LocReg, Type: tagInt, Reg: r, NoHeapPointer: true}
	}
	dst := ctx.vectorValue(tagInt, width)
	ctx.EmitLeaRegMem(GoABIIntRegs[4], RegRSP, base)
	jitNativeVector{}.load(ctx, uint8(dst.Reg-RegX0))
	return dst
}

// A frame covers the whole group. Only the column directory and the mask
// output are Go pointers. The call operands are all unboxed integers.
type jitLaneFrame struct {
	gp, fp       [16]Reg
	nGP, nFP     int
	homes        [64]int32
	free, freeFP uint64
	inputs       bool
}

func (ctx *JITContext) spillLaneFrame(width uint8) jitLaneFrame {
	ctx.FlushRegisterMoves()
	// Save once around the entire group. The two pointer arguments may point
	// into a Go stack that moves during any of the calls.
	var frame jitLaneFrame
	live := ctx.collectLiveRegsForCall(&frame.gp)
	vectors := ctx.collectLiveFPRegsForCall(&frame.fp)
	frame.nGP, frame.nFP = len(live), len(vectors)
	homes := &frame.homes
	for i := range homes {
		homes[i] = -1
	}
	for _, r := range live {
		if ctx.RegOwners[r] != nil {
			panic(jitVectorUnsupported{})
		}
		if r == GoABIIntRegs[4] { // temporary for loads and broadcasts
			continue
		}
		off := ctx.AllocStack(8)
		homes[r] = off
		ctx.EmitStoreRegMem(r, RegRSP, off)
		if r == RegRCX || r == GoABIIntRegs[3] {
			ctx.setStackPointer(jitStackRootFrameSP, off, true)
		}
	}
	if homes[RegRCX] < 0 || homes[GoABIIntRegs[3]] < 0 {
		panic(jitVectorUnsupported{})
	}
	arch := jitNativeVector{}
	size := int32(width) * 8
	for _, r := range vectors {
		off := ctx.AllocStack(size)
		homes[r] = off
		ctx.EmitLeaRegMem(GoABIIntRegs[3], RegRSP, off)
		arch.store(ctx, uint8(r-RegX0))
	}
	arch.end(ctx)
	// The next calls have stable frame inputs and no live registers. In
	// particular the scalar FP spill protocol would truncate a SIMD register.
	frame.free, frame.freeFP, frame.inputs = ctx.FreeRegs, ctx.FreeFPRegs, ctx.StorageInputsInRegisters
	ctx.FreeRegs, ctx.FreeFPRegs, ctx.StorageInputsInRegisters = ctx.AllRegs, ctx.AllFPRegs, false
	return frame
}
func (frame *jitLaneFrame) restore(ctx *JITContext) {
	ctx.FreeRegs, ctx.FreeFPRegs, ctx.StorageInputsInRegisters = frame.free, frame.freeFP, frame.inputs
	// RVV's VL and VTYPE are caller-saved too.
	arch := jitNativeVector{}
	arch.begin(ctx)
	for _, r := range frame.fp[:frame.nFP] {
		ctx.EmitLeaRegMem(GoABIIntRegs[4], RegRSP, frame.homes[r])
		arch.load(ctx, uint8(r-RegX0))
	}
	for _, r := range frame.gp[:frame.nGP] {
		if frame.homes[r] >= 0 {
			ctx.EmitMovRegMem(r, RegRSP, frame.homes[r])
		}
	}

}
func (frame *jitLaneFrame) operand(arg *JITValueDesc, lane int32) goCallArgWord {
	if arg.Loc == LocImm {
		return goCallArgWord{loc: LocImm, imm: uint64(arg.Imm.Int()), groupWords: 1}
	}
	off := frame.homes[arg.Reg]
	if off < 0 {
		panic(jitVectorUnsupported{})
	}
	if arg.Loc == LocVector {
		off += lane
	}
	return goCallArgWord{loc: LocStack, stackOff: off, groupWords: 1}
}

// EmitGetterLanes preserves opaque boxed values across the group's calls.
// Each completed Scmer becomes a stack root before the next safepoint.
func (ctx *JITContext) EmitGetterLanes(address uint64, receiver unsafe.Pointer, index JITValueDesc, tag uint8) JITValueDesc {
	width := index.Lanes
	if !JITVectorInputType(tag) || tag == tagInt || int(width) != jitVectorLanes() || index.Loc != LocSeries || index.Imm.Int() != 1 || index.MemPtr != 0 {
		return JITVectorUnsupported()
	}
	ctx.TrackPointer(receiver)
	frame := ctx.spillLaneFrame(width)
	if frame.homes[index.Reg] < 0 {
		return JITVectorUnsupported()
	}
	base := ctx.AllocStack(16 * int32(width))
	row := ctx.AllocStack(8)
	words := [2]goCallArgWord{{loc: LocImm, imm: uint64(uintptr(receiver)), groupWords: 1}, {loc: LocStack, stackOff: row, groupWords: 1}}
	for i := int32(0); i < int32(width); i++ {
		ctx.EmitMovRegMem(RegR11, RegRSP, frame.homes[index.Reg])
		ctx.EmitShrRegImm8(RegR11, 3)
		ctx.EmitAddRegImm32(RegR11, i)
		ctx.EmitStoreRegMem(RegR11, RegRSP, row)
		off := base + i*16
		ctx.EmitGoCallToStack(address, words[:], []int32{off, off + 8})
		ctx.setStackPointer(jitStackRootFrameSP, off, true)
	}
	frame.restore(ctx)
	return JITValueDesc{Loc: LocLanePairs, Type: tag, Lanes: width, StackOff: base, Rooted: true}
}

// Keep string formats, collations, escape handling and NULL semantics in
// the declared function. Only an exact true makes it into the filter mask.
func (ctx *JITContext) emitPredicateLanes(d *Declaration, args []JITValueDesc) JITValueDesc {
	width := uint8(jitVectorLanes())
	varying := false
	for _, a := range args {
		if a.Loc == LocLanePairs && a.Lanes == width {
			varying = true
		} else if a.Loc == LocImm {
			ctx.TrackPointer(unsafe.Pointer(a.Imm.ptr))
		} else {
			return JITVectorUnsupported()
		}
	}
	if !varying {
		return JITVectorUnsupported()
	}
	frame := ctx.spillLaneFrame(width)
	base := ctx.AllocStack(8 * int32(width))
	result := JITValueDesc{Loc: LocStackPair, StackOff: ctx.AllocStack(16), Rooted: true}
	var operands [5]JITValueDesc
	for i := int32(0); i < int32(width); i++ {
		for j, a := range args {
			if a.Loc == LocLanePairs {
				a.Loc = LocStackPair
				a.StackOff += 16 * i
				a.Lanes = 0
			}
			operands[j] = a
		}
		jitEmitGoVariadicCallFromDescs(ctx, d.Fn, operands[:len(args)], result)
		ctx.EmitMovRegMem(RegR11, RegRSP, result.StackOff+8)
		ctx.EmitStoreRegMem(RegR11, RegRSP, base+i*8)
	}
	frame.restore(ctx)
	raw := ctx.vectorValue(tagInt, width)
	ctx.EmitLeaRegMem(GoABIIntRegs[4], RegRSP, base)
	jitNativeVector{}.load(ctx, uint8(raw.Reg-RegX0))
	return ctx.EmitIntValue(JITIntEqual, raw, JITIntImmediate(int64(NewBool(true).aux)))
}

// len(String(x)) for a proven plain string reads the existing Scmer
// length without materializing the string or calling a Go helper.
func (ctx *JITContext) emitStringLength(x JITValueDesc) JITValueDesc {
	if x.Type != tagString {
		return JITVectorUnsupported()
	}
	if x.Loc == LocImm {
		return JITIntImmediate(int64(auxVal(x.Imm.aux)))
	}
	if x.Loc != LocLanePairs || int(x.Lanes) != jitVectorLanes() {
		return JITVectorUnsupported()
	}
	base := ctx.AllocStack(8 * int32(x.Lanes))
	tmp := GoABIIntRegs[4]
	for i := int32(0); i < int32(x.Lanes); i++ {
		ctx.EmitMovRegMem(tmp, RegRSP, x.StackOff+16*i+8)
		ctx.EmitShrRegImm8(tmp, 8)
		ctx.EmitStoreRegMem(tmp, RegRSP, base+8*i)
	}
	dst := ctx.vectorValue(tagInt, x.Lanes)
	ctx.EmitLeaRegMem(tmp, RegRSP, base)
	jitNativeVector{}.load(ctx, uint8(dst.Reg-RegX0))
	return dst
}

// jitgen marks arities whose integer SSA includes scalar-only calls.
// A compound input can share one scalar loop across builtin boundaries.
// Small standalone calls retain the straight-line spread.
func (t *TypeDescriptor) wantsLaneLoop(args []Scmer) bool {
	if len(args) == 0 || len(args) > 4 {
		return false
	}
	bit := uint8(1) << (len(args) - 1)
	if t.jitLaneRegions&bit == 0 {
		return false
	}
	if t.jitLaneRegions&(bit<<4) != 0 {
		return true
	}
	for _, a := range args {
		if serialProcBody(a).IsSlice() {
			return true
		}
	}
	return false
}

// A region emits one counted machine loop. Inputs are addressed by byte
// offset within the surrounding vector frame. No scalarized tree is built.
type jitLaneRegion struct {
	frame           jitLaneFrame
	width           uint8
	cursor          Reg
	loopFree        uint64
	loop, skip      JITLabel
	output          int32
	started, masked bool
}

func (r *jitLaneRegion) start(c *JITContext) {
	r.started = true
	r.output = c.AllocStack(int32(r.width) * 8)
	r.cursor = c.AllocReg()
	// Registers holding uniform subtrees emitted before this point must
	// remain live across the backedge, even after their first use.
	r.loopFree = c.FreeRegs
	c.EmitMovRegImm64(r.cursor, 0)
	r.loop = c.ReserveLabel()
	c.MarkLabel(r.loop)
	if c.vectorMask != 0 {
		r.masked = true
		r.skip = c.ReserveLabel()
		off := r.frame.homes[c.vectorMask]
		if off < 0 {
			panic(jitVectorUnsupported{})
		}
		c.EmitLeaRegMem(RegR11, RegRSP, off)
		c.EmitAddInt64(RegR11, r.cursor)
		c.EmitMovRegMem(RegR11, RegR11, 0)
		c.EmitCmpRegImm32(RegR11, 0)
		c.EmitJcc(CondEqual, r.skip)
	}
}

func (r *jitLaneRegion) input(c *JITContext, x JITValueDesc) JITValueDesc {
	if x.Loc == LocImm {
		return x
	}
	if x.Type != tagInt || x.Lanes != r.width {
		return JITVectorUnsupported()
	}
	off := x.StackOff
	if x.Loc == LocVector {
		off = r.frame.homes[x.Reg]
	} else if x.Loc != LocVectorStack {
		return JITVectorUnsupported()
	}
	if off < 0 || c.FreeRegs == 0 {
		return JITVectorUnsupported()
	}
	if !r.started {
		r.start(c)
	}
	if c.FreeRegs == 0 {
		return JITVectorUnsupported()
	}
	reg := c.AllocReg()
	c.EmitLeaRegMem(reg, RegRSP, off)
	c.EmitAddInt64(reg, r.cursor)
	c.EmitMovRegMem(reg, reg, 0)
	return JITValueDesc{Loc: LocReg, Reg: reg, Type: tagInt, NoHeapPointer: true}
}

func (c *JITContext) emitLaneRegion(proc *Proc, call []Scmer, inputs []JITValueDesc, decl *Declaration) JITValueDesc {
	if c.vectorLazy != 0 || c.DynamicSP != 0 || c.ProtectedRegs != 0 {
		return JITVectorUnsupported()
	}
	width := uint8(jitVectorLanes())
	r := jitLaneRegion{width: width, frame: c.spillLaneFrame(width)}
	c.scalarRegion = true
	if c.vectorMask != 0 {
		r.start(c)
	}
	v := c.emitVectorBuiltin(proc, call, inputs, decl, false, &r)
	c.scalarRegion = false
	if !r.started {
		if v.Loc == LocImm {
			r.frame.restore(c)
			return v
		}
		off := c.AllocStack(8)
		c.EmitStoreRegMem(v.Reg, RegRSP, off)
		r.frame.restore(c)
		if c.FreeRegs == 0 {
			return JITVectorUnsupported()
		}
		v.Reg = c.AllocReg()
		c.EmitMovRegMem(v.Reg, RegRSP, off)
		return v
	}
	if v.Loc != LocReg || (v.Type != tagInt && v.Type != tagBool) {
		return JITVectorUnsupported()
	}
	if v.Type == tagBool {
		// Scalar comparisons yield 0/1. SIMD masks require 0/-1.
		c.EmitIntBinaryImm(JITIntMul, 64, v.Reg, -1)
	}
	if r.masked {
		store := c.ReserveLabel()
		c.EmitJmp(store)
		c.MarkLabel(r.skip)
		c.EmitMovRegImm64(v.Reg, 0)
		c.MarkLabel(store)
	}
	c.EmitLeaRegMem(RegR11, RegRSP, r.output)
	c.EmitAddInt64(RegR11, r.cursor)
	c.EmitStoreRegMem(v.Reg, RegR11, 0)
	c.EmitAddRegImm32(r.cursor, 8)
	c.EmitCmpRegImm32(r.cursor, int32(width)*8)
	c.EmitJcc(CondSignedLess, r.loop)
	r.frame.restore(c)
	return JITValueDesc{Loc: LocVectorStack, StackOff: r.output, Type: v.Type, Lanes: width, NoHeapPointer: true}
}
