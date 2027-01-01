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
		mask := ctx.emitIntValue(JITIntGreater, v, jitIntImmediate(0))
		extra := ctx.emitIntLaneCall(addr, []JITValueDesc{x, jitIntImmediate(7), jitIntImmediate(5)}, JITValueDesc{})
		if extra.Loc != LocReg || extra.Lanes != 0 {
			t.Fatal("uniform call widened its result")
		}
		q := ctx.emitIntLaneCall(addr, []JITValueDesc{x, v, extra}, mask)
		// Both the original vector and the input register must survive the group.
		out := ctx.emitIntValue(JITIntAdd, q, v)
		out = ctx.emitIntValue(JITIntSub, out, x)
		arch.store(ctx, uint8(out.Reg-RegX0))
		arch.end(ctx)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorFilterABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		t.Fatal("no masked kernel")
	}
	fn := jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0]))
	for _, words := range [][]uint64{{0, 3, 7, 0}, {9, 0, 0, 11}, {0, 0, 0, 0}, {1, 2, 3, 4}} {
		col := JITVectorColumn{Words: words}
		var got [4]uint64
		fn(42, 0, &col, &got[0])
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
		cost, ok := JITFilterExpressionCost(body)
		if ok != tc.allowed || cost != JITExpressionCost(body) {
			t.Errorf("rhs %s: eligibility %v cost %d", tc.rhs, ok, cost)
		}
	}
}
