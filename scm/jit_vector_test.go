//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import (
	"testing"
	"unsafe"
)

type testVectorSource struct {
	Words  []uint64
	Offset int64
}

func (s *testVectorSource) JITEmit(ctx *JITContext, idx, result JITValueDesc) JITValueDesc {
	return ctx.EmitIntValue(JITIntAdd, ctx.VectorLoadUint64(s.Words, idx), JITIntImmediate(s.Offset))
}
func TestJITVectorFilter(t *testing.T) {
	if jitVectorLanes() == 0 {
		t.Skip("no supported SIMD extension")
	}
	columns := []JITVectorColumn{
		&testVectorSource{Words: []uint64{3, 0, 9, 10, 1, 1 << 63, 1<<63 - 1, 2, 11, 101}, Offset: -1},
		&testVectorSource{Words: []uint64{1, 0, 8, 7, 0, 1<<63 - 1, 1 << 63, 1, 1, 0}},
	}
	for _, expr := range []string{
		"(> (mod (+ (mod x 11) 3) 7) y)", "(> (mod (+ (mod x 13) (mod y 11)) 7) 2)",
		"(> x y)", "(> (mod x 7) y)", "(< (mod x -3) 0)", "(> 5 x)", "(> (- 9 x) y)",
		"(< (- x 9) y)", "(> (* 7 y) x)", "(> (- (+ 3 7) x) y)",
		"(> (* x y) y)", "(> (* y 7) x)", "(> (+ x y) 5)",
		"(> (sql_sum_reduce x y) 1)", "(> (bit_not x) y)", "(< y x)",
		"(> (+ y 3) x)", "(> (- x y) 5)", "(< (bit_and x y) 2)",
		"(> (bit_xor x y) 0)", "(< (bit_or x y) 3)",
	} {
		t.Run(expr, func(t *testing.T) {
			fn := Eval(Optimize(Read(t.Name(), "(lambda (x y) "+expr+")", true), &Globalenv, nil), &Globalenv)
			k := CompileJITVectorFilter(0, fn.Proc(), columns)
			if k == nil {
				t.Fatalf("did not emit %s (%s)", expr, String(fn.Proc().Body))
			}
			mask := make([]uint64, 9)
			mask[8] = 42
			if n := k.Filter(1, mask); n != 8 || mask[8] != 42 {
				t.Fatalf("tail n=%d %x", n, mask)
			}
			for i, got := range mask[:8] {
				want := uint64(0)
				if ToBool(Apply(fn, NewInt(int64(columns[0].(*testVectorSource).Words[i+1])-1), NewInt(int64(columns[1].(*testVectorSource).Words[i+1])))) {
					want = ^uint64(0)
				}
				if got != want {
					t.Fatalf("lane %d got %x want %x", i, got, want)
				}
			}
		})
	}
}

func TestJITVectorUnsupported(t *testing.T) {
	wrongWidth := JITValueDesc{Loc: LocVector, Lanes: 4, Type: tagInt, Reg: RegX1, RegClass: JITRegisterClassFP}
	narrow := wrongWidth
	narrow.Lanes = 2
	for _, tc := range []struct {
		reason, op string
		args       []JITValueDesc
	}{
		{"no specialization", "bit_shift_left", []JITValueDesc{JITIntImmediate(2), JITIntImmediate(1)}},
		{"uniform float", ">", []JITValueDesc{JITIntImmediate(2), {Type: tagFloat, Loc: LocImm}}},
		{"zero divisor", "mod", []JITValueDesc{JITIntImmediate(2), JITIntImmediate(0)}},
		{"inconsistent lanes", "-", []JITValueDesc{wrongWidth, narrow}},
		{"unsupported arity", ">", []JITValueDesc{JITIntImmediate(2)}},
		{"no register available", "+", []JITValueDesc{wrongWidth, wrongWidth}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			defer func() {
				if r := recover(); r != (jitVectorUnsupported{}) {
					t.Fatalf("expected vector rejection, got %v", r)
				}
			}()
			declarations[tc.op].Type.emitUnboxed(&JITContext{}, nil, tc.args)
		})
	}
	if jitVectorLanes() == 0 {
		return
	}
	// An unsupported child after both loads must discard the entire kernel.
	fn := Eval(Optimize(Read(t.Name(), "(lambda (a b) (> (bit_shift_left a b) 3))", true), &Globalenv, nil), &Globalenv)
	if _, ok := JITVectorExpressionCost(fn.Proc().Body); ok {
		t.Fatal("scalar opcode passed admission")
	}
	col := &testVectorSource{Words: make([]uint64, 8)}
	if k := CompileJITVectorFilter(0, fn.Proc(), []JITVectorColumn{col, col}); k != nil {
		t.Fatal("incomplete kernel was published")
	}
}

func TestJITVectorBounds(t *testing.T) {
	if jitVectorLanes() == 0 {
		return
	}
	fn := Eval(Optimize(Read(t.Name(), "(lambda (a b) (> a b))", true), &Globalenv, nil), &Globalenv)
	short := &testVectorSource{Words: make([]uint64, 8)}
	long := &testVectorSource{Words: make([]uint64, 12)}
	k := CompileJITVectorFilter(0, fn.Proc(), []JITVectorColumn{long, short})
	if k == nil {
		t.Fatal("no vector kernel")
	}
	if k.Filter(8, make([]uint64, 1)) != 0 {
		t.Fatal("read scalar tail")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("short input accepted")
		}
	}()
	k.Filter(1, make([]uint64, 8))
}

func TestJITVectorUnexpectedPanic(t *testing.T) {
	const bug = "unexpected emitter failure"
	defer func() {
		if r := recover(); r != bug {
			t.Fatalf("unexpected recovery %v", r)
		}
	}()
	compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorLoopABI, emit: func(*JITContext) { panic(bug) }}})
}

// Exercise the same generated subtraction with two scalars, either mixed
// order and two vectors. Both scalars enter through the leaf ABI at runtime.
func TestJITVectorOperandWidths(t *testing.T) {
	width := uint8(jitVectorLanes())
	if width == 0 {
		t.Skip("no supported SIMD extension")
	}
	sub := declarations["-"].Type
	folded := sub.emitUnboxed(&JITContext{}, nil, []JITValueDesc{JITIntImmediate(3), JITIntImmediate(7)})
	if folded.Loc != LocImm || folded.Lanes != 0 || folded.Imm.Int() != -4 {
		t.Fatalf("bad scalar fold %+v", folded)
	}
	emit := func(ctx *JITContext) {
		ctx.beginVectorLeaf()
		arch := jitNativeVector{}
		x := JITValueDesc{Type: tagInt, Loc: LocReg, Reg: RegRAX}
		y := JITValueDesc{Type: tagInt, Loc: LocReg, Reg: RegRBX}
		scalar := sub.emitUnboxed(ctx, nil, []JITValueDesc{x, y})
		if scalar.Loc != LocReg || scalar.Lanes != 0 {
			t.Fatal("scalar widened early")
		}
		ctx.EmitMovRegMem(GoABIIntRegs[4], RegRCX, 0)
		v := ctx.vectorValue(tagInt, width)
		arch.load(ctx, uint8(v.Reg-RegX0))
		diff := func(a, b JITValueDesc) JITValueDesc {
			out := sub.JITEmit(ctx, nil, []JITValueDesc{a, b}, JITValueDesc{Loc: LocAny})
			if out.Loc != LocVector || out.Lanes != width || out.Type != tagInt {
				t.Fatal("invalid mixed result")
			}
			return out
		}
		out := diff(diff(scalar, v), diff(v, scalar))
		arch.store(ctx, uint8(out.Reg-RegX0))
		arch.end(ctx)
	}
	entries, holders := compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorLoopABI, emit: emit}})
	if entries[0] == nil || holders[0] == nil {
		t.Fatal("no mixed kernel")
	}
	fn := jitRuntimeFunction[jitVectorKernel](unsafe.Pointer(holders[0]))
	col := &testVectorSource{Words: []uint64{3, 1<<63 + 7, 49, 1<<63 - 1}}
	var got [4]uint64
	for _, n := range []uintptr{2, 11, 101} {
		fn(n, 7, unsafe.Pointer(col), &got[0])
		for i, v := range got[:width] {
			if want := 2 * (uint64(n) - 7 - col.Words[i]); v != want {
				t.Fatalf("n=%d lane %d: got %d want %d", n, i, v, want)
			}
		}
	}
}

func TestJITVectorMapReduce(t *testing.T) {
	if jitVectorLanes() == 0 {
		t.Skip("no supported SIMD extension")
	}
	input := []JITVectorColumn{&testVectorSource{Words: []uint64{3, 0, 9, 10, 1, 1 << 63, 1<<63 - 1, 2, 11, 101}, Offset: -1}, &testVectorSource{Words: []uint64{1, 0, 8, 7, 0, 1<<63 - 1, 1 << 63, 1, 1, 0}, Offset: 3}}
	lambda := func(source string) Scmer {
		return Eval(Optimize(Read(t.Name(), source, true), &Globalenv, nil), &Globalenv)
	}
	for _, predicate := range []string{"", "(> x y)", "(< x x)", "(> (mod x 7) y)"} {
		var p *Proc
		var cols []JITVectorColumn
		var f Scmer
		if predicate != "" {
			f = lambda("(lambda (x y) " + predicate + ")")
			p = f.Proc()
			cols = input
		}
		for _, body := range []string{"(+ acc (* x y))", "(sql_sum_reduce acc x)", "(+ acc (mod x 7))", "(sql_sum_reduce acc (+ (mod (+ (mod x 11) 3) 7) y))", "(+ acc 1)", "(+ acc (bit_and y 255))", "(+ acc (if (> x y) x y))"} {
			fn := lambda("(lambda (acc x y) " + body + ")")
			start := NewInt(13)
			if body == "(sql_sum_reduce acc x)" {
				start = NewNil()
			}
			r := CompileJITVectorReducer(0, p, cols, fn, fn.Proc(), input, start)
			if r == nil {
				t.Fatalf("no kernel for %s / %s (%s)", predicate, body, String(fn.Proc().Body))
			}
			expected := start
			hits := 0
			for i := 1; i < 9; i++ {
				x, y := NewInt(int64(input[0].(*testVectorSource).Words[i])-1), NewInt(int64(input[1].(*testVectorSource).Words[i])+3)
				if p == nil || ToBool(Apply(f, x, y)) {
					expected = Apply(fn, expected, x, y)
					hits++
				}
			}
			for range 2 {
				got, n, k := r.Reduce(start, 1, 9)
				if n != 8 || k != hits || got.GetTag() != expected.GetTag() || !Equal(got, expected) {
					t.Fatalf("%s / %s got %s %d/%d want %s %d/8", predicate, body, String(got), k, n, String(expected), hits)
				}
			}
		}
	}
	for _, body := range []string{"(- acc x)", "(+ acc (+ acc x))", "(+ x y)", "(+ acc (mod x y))", "(+ acc (mod (+ (mod x 11) 3) y))", "(+ acc (if (> x y) (mod x y) y))"} {
		fn := lambda("(lambda (acc x y) " + body + ")")
		if CompileJITVectorReducer(0, nil, nil, fn, fn.Proc(), input, NewInt(0)) != nil {
			t.Fatal(body)
		}
	}
}
