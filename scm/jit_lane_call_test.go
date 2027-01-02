//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import (
	"runtime"
	"testing"
	"unsafe"
)

//go:noinline
func laneDivide(x, y, extra int64) int64 {
	runtime.GC()
	return x/y + extra
}

func TestJITLaneCall(t *testing.T) {
	width := uint8(jitVectorLanes())
	if width == 0 {
		t.Skip("no supported SIMD extension")
	}
	addr := GoFuncAddr(laneDivide)
	emit := func(ctx *JITContext) {
		ctx.beginVectorLeaf()
		arch := jitNativeVector{}
		x := JITValueDesc{Type: tagInt, Loc: LocReg, Reg: RegRAX}
		ctx.EmitMovRegMem(GoABIIntRegs[4], RegRCX, 0)
		v := ctx.vectorValue(tagInt, width)
		arch.load(ctx, uint8(v.Reg-RegX0))
		mask := ctx.EmitIntValue(JITIntGreater, v, JITIntImmediate(0))
		extra := ctx.emitIntLaneCall(addr, []JITValueDesc{x, JITIntImmediate(7), JITIntImmediate(5)}, JITValueDesc{})
		if extra.Loc != LocReg || extra.Lanes != 0 {
			t.Fatal("uniform call widened its result")
		}
		q := ctx.emitIntLaneCall(addr, []JITValueDesc{x, v, extra}, mask)
		// Both the original vector and the input register must survive the group.
		out := ctx.EmitIntValue(JITIntAdd, q, v)
		out = ctx.EmitIntValue(JITIntSub, out, x)
		arch.store(ctx, uint8(out.Reg-RegX0))
		arch.end(ctx)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorLoopABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		t.Fatal("no masked kernel")
	}
	fn := jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0]))
	for _, words := range [][]uint64{{0, 3, 7, 0}, {9, 0, 0, 11}, {0, 0, 0, 0}, {1, 2, 3, 4}} {
		col := words
		var got [4]uint64
		fn(42, 0, unsafe.Pointer(&col), &got[0])
		for i, v := range got[:width] {
			want := words[i] - 42
			if words[i] != 0 {
				want += 42/words[i] + 11
			}
			if v != want {
				t.Fatalf("lane %d in %v: got %d want %d", i, words, v, want)
			}
		}
	}
}

func TestJITLaneCallAdmission(t *testing.T) {
	for _, tc := range []struct {
		rhs     string
		allowed bool
	}{{"7", true}, {"-7", true}, {"0", false}, {"y", false}} {
		fn := Eval(Optimize(Read(t.Name(), "(lambda (x y) (> (mod x "+tc.rhs+") 0))", true), &Globalenv, nil), &Globalenv)
		body := fn.Proc().Body
		cost, ok := JITVectorExpressionCost(body)
		if ok != tc.allowed || cost != JITExpressionCost(body) {
			t.Errorf("rhs %s: eligibility %v cost %d", tc.rhs, ok, cost)
		}
	}
}

// A zero divisor in an inactive lane must skip the entire call chain.
// laneDivide forces a GC at both call sites while the frame and mask live.
func TestJITLaneCallRegion(t *testing.T) {
	width := uint8(jitVectorLanes())
	if width == 0 {
		t.Skip("no supported SIMD extension")
	}
	address := GoFuncAddr(laneDivide)
	proc := &Proc{Params: NewSlice([]Scmer{NewSymbol("x")})}
	call := []Scmer{NewSymbol("region"), NewNthLocalVar(0)}
	decl := Declaration{Type: &TypeDescriptor{jitUnboxed: true, JITEmit: func(c *JITContext, _ []Scmer, args []JITValueDesc, _ JITValueDesc) JITValueDesc {
		if args[0].Loc != LocReg || args[0].Lanes != 0 {
			t.Fatal("region input is not scalar")
		}
		a := c.emitIntLaneCall(address, []JITValueDesc{JITIntImmediate(42), args[0], JITIntImmediate(3)}, c.activeLaneMask())
		a = c.EmitIntValue(JITIntAdd, a, JITIntImmediate(1))
		return c.emitIntLaneCall(address, []JITValueDesc{a, JITIntImmediate(2), args[0]}, c.activeLaneMask())
	}}}
	emit := func(c *JITContext) {
		c.beginVectorLeaf()
		arch := jitNativeVector{}
		c.EmitMovRegMem(GoABIIntRegs[4], RegRCX, 0)
		x := c.vectorValue(tagInt, width)
		arch.load(c, uint8(x.Reg-RegX0))
		c.vectorMask = c.EmitIntValue(JITIntGreater, x, JITIntImmediate(0)).Reg
		v := c.emitLaneRegion(proc, call, []JITValueDesc{x}, &decl)
		if v.Loc != LocVectorStack || v.Lanes != width {
			t.Fatal("missing lane results")
		}
		out := c.EmitIntValue(JITIntAdd, v, x)
		arch.store(c, uint8(out.Reg-RegX0))
		arch.end(c)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorLoopABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		t.Fatal("missing counted loop")
	}
	fn := jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0]))
	for _, words := range [][]uint64{{0, 3, 7, 0}, {9, 0, 0, 11}, {0, 0, 0, 0}, {1, 2, 3, 4}} {
		var got [4]uint64
		fn(0, 0, unsafe.Pointer(&words), &got[0])
		for i, x := range words[:width] {
			want := uint64(0)
			if x != 0 {
				want = (42/x+4)/2 + 2*x
			}
			if got[i] != want {
				t.Fatalf("lane %d in %v: got %d want %d", i, words, got[i], want)
			}
		}
	}
}
