//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

// emitIntLaneCall is the scalar boundary of the vector storage ABI. The
// generator supplies a pure, statically bound int64 helper. Each enabled
// lane calls the ordinary Go ABI in row order, with zero for disabled lanes.
func (ctx *JITContext) emitIntLaneCall(address uint64, args []JITValueDesc, mask JITValueDesc) JITValueDesc {
	width := uint8(jitVectorLanes())
	if width == 0 || len(args) == 0 || len(args) > len(GoABIIntRegs) || ctx.ProtectedRegs != 0 || ctx.DynamicSP != 0 {
		panic(jitVectorUnsupported{})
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
