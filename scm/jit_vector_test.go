//go:build goexperiment.jit && (amd64 || arm64 || riscv64)

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "testing"

func TestJITVectorFilter(t *testing.T) {
	if jitVectorLanes() == 0 {
		t.Skip("no supported SIMD extension")
	}
	columns := []JITVectorColumn{
		{Words: []uint64{3, 0, 9, 10, 1, 1 << 63, 1<<63 - 1, 2, 11, 101}, Offset: -1},
		{Words: []uint64{1, 0, 8, 7, 0, 1<<63 - 1, 1 << 63, 1, 1, 0}},
	}
	for _, expr := range []string{"(> x y)", "(> (* x y) y)", "(> (* y 7) x)", "(> (+ x y) 5)", "(> (sql_sum_reduce x y) 1)", "(> (bit_not x) y)", "(< y x)", "(> (+ y 3) x)", "(> (- x y) 5)", "(< (bit_and x y) 2)", "(> (bit_xor x y) 0)", "(< (bit_or x y) 3)"} {
		t.Run(expr, func(t *testing.T) {
			fn := Eval(Optimize(Read(t.Name(), "(lambda (x y) "+expr+")", true), &Globalenv, nil), &Globalenv)
			k := CompileJITVectorFilter(fn.Proc(), columns)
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
				if ToBool(Apply(fn, NewInt(int64(columns[0].Words[i+1])-1), NewInt(int64(columns[1].Words[i+1])))) {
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
	for _, name := range []string{"mod", ">"} {
		t.Run(name, func(t *testing.T) {
			desc := declarations[name].Type
			defer func() {
				if r := recover(); r != (jitVectorUnsupported{}) {
					t.Fatalf("expected vector rejection, got %v", r)
				}
			}()
			desc.JITEmitVector(&jitVectorContext{}, []jitVectorValue{{tag: tagInt}, {tag: tagFloat}})
		})
	}
	if jitVectorLanes() == 0 {
		return
	}
	// An unsupported child after both loads must discard the entire kernel.
	fn := Eval(Optimize(Read(t.Name(), "(lambda (a b) (> (mod a b) 3))", true), &Globalenv, nil), &Globalenv)
	if _, ok := JITFilterExpressionCost(fn.Proc().Body); ok {
		t.Fatal("scalar opcode passed admission")
	}
	col := JITVectorColumn{Words: make([]uint64, 8)}
	if k := CompileJITVectorFilter(fn.Proc(), []JITVectorColumn{col, col}); k != nil {
		t.Fatal("incomplete kernel was published")
	}
}

func TestJITVectorBounds(t *testing.T) {
	if jitVectorLanes() == 0 {
		return
	}
	fn := Eval(Optimize(Read(t.Name(), "(lambda (a b) (> a b))", true), &Globalenv, nil), &Globalenv)
	short := JITVectorColumn{Words: make([]uint64, 8)}
	long := JITVectorColumn{Words: make([]uint64, 12)}
	k := CompileJITVectorFilter(fn.Proc(), []JITVectorColumn{long, short})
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
	compileJITStorageBatch([]jitStorageCompileRequest{{abi: jitVectorFilterABI, emit: func(*JITContext) { panic(bug) }}})
}
