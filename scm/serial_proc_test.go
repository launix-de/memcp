/*
Copyright (C) 2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package scm

import "runtime"
import "testing"

// serialTestCallable is a test-only adapter for assertions which store Go
// callbacks. Production consumers use SerialProc.Call and own their frames.
func serialTestCallable(value Scmer) func(...Scmer) Scmer {
	program := PrepareSerialProc(value)
	return func(args ...Scmer) Scmer { return program.Call(args) }
}

func preparedTestProc(t testing.TB, source string) Scmer {
	t.Helper()
	return Eval(Optimize(Read("serial proc test", source, true), &Globalenv, nil), &Globalenv)
}

func TestPrepareSerialProcShapes(t *testing.T) {
	tests := []struct {
		name     string
		source   string
		kind     SerialProcKind
		argument int
		want     int64
	}{
		{name: "constant", source: "(lambda (value) 7)", kind: SerialProcConstant, argument: -1, want: 7},
		{name: "constant true", source: "(lambda () true)", kind: SerialProcConstant, argument: -1, want: 1},
		{name: "identity", source: "(lambda (value) value)", kind: SerialProcArgument, argument: 0, want: 11},
		{name: "second argument", source: "(lambda (acc value) value)", kind: SerialProcArgument, argument: 1, want: 13},
		{name: "native forwarding", source: "(lambda (acc value) (+ acc value))", kind: SerialProcNative, argument: -1, want: 24},
		{name: "native forwarding preserves argument order", source: "(lambda (left right) (- left right))", kind: SerialProcNative, argument: -1, want: -2},
		{name: "native argument constant", source: "(lambda (value) (equal?? value 11))", kind: SerialProcNativeArgConstant, argument: 0, want: 1},
		{name: "native constant argument", source: "(lambda (value) (< 10 value))", kind: SerialProcNativeArgConstant, argument: 0, want: 1},
		{name: "native arithmetic argument constant", source: "(lambda (value) (+ value 1))", kind: SerialProcNativeArgConstant, argument: 0, want: 12},
		{name: "general", source: "(lambda (value) (+ (* value 2) 1))", kind: SerialProcGeneral, argument: -1, want: 23},
	}
	args := []Scmer{NewInt(11), NewInt(13)}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := preparedTestProc(t, test.source)
			prepared := PrepareSerialProc(source)
			if prepared.Kind != test.kind || int(prepared.Argument) != test.argument {
				t.Fatalf("shape = (%d, %d), want (%d, %d); source=%s body=%s", prepared.Kind, prepared.Argument, test.kind, test.argument, source.String(), source.Proc().Body.String())
			}
			if got := int64(ToInt(prepared.Call(args))); got != test.want {
				t.Fatalf("result = %d, want %d", got, test.want)
			}
		})
	}
}

func TestPrepareSerialProcRecognizesDirectNative(t *testing.T) {
	prepared := PrepareSerialProc(Globalenv.Vars[Symbol("+")])
	if !prepared.IsNative(Symbol("+")) {
		t.Fatal("direct + callback was not recognized")
	}
	if got := prepared.Call([]Scmer{NewInt(3), NewInt(4)}).Int(); got != 7 {
		t.Fatalf("direct native result = %d, want 7", got)
	}
}

func TestSerialVariadicResultOwnsTheCompleteArgumentList(t *testing.T) {
	for _, singleUse := range []bool{false, true} {
		source := preparedTestProc(t, "(lambda args args)")
		prepared := PrepareSerialProc(source)
		if prepared.Kind == SerialProcArgument {
			t.Fatal("variadic argument list was classified as one argument")
		}
		call := prepared.Call
		if singleUse {
			call = func(args []Scmer) Scmer { return ApplyOnce(source, args) }
		}
		frame := []Scmer{NewNil(), NewInt(7)}
		first := call(frame)
		frame[0], frame[1] = NewInt(9), NewInt(11)
		second := call(frame)
		if !Equal(first, NewSlice([]Scmer{NewNil(), NewInt(7)})) ||
			!Equal(second, NewSlice([]Scmer{NewInt(9), NewInt(11)})) {
			t.Fatalf("singleUse=%t: variadic results lost arguments or retained a borrowed frame: %s / %s", singleUse, String(first), String(second))
		}
	}
}

func TestPrepareSerialProcKeepsCompiledEntryPointAuthoritative(t *testing.T) {
	source := preparedTestProc(t, "(lambda () 7)")
	source.Proc().Compiled = &JITEntryPoint{Native: func(...Scmer) Scmer { return NewInt(99) }}
	prepared := PrepareSerialProc(source)
	if !jitEnabled {
		if prepared.Kind != SerialProcGeneral {
			t.Fatalf("compiled procedure shape = %d, want general without JIT runtime", prepared.Kind)
		}
		return
	}
	if prepared.Kind != SerialProcJIT {
		t.Fatalf("compiled procedure shape = %d, want direct JIT dispatch", prepared.Kind)
	}
	if got := prepared.Call(nil); !Equal(got, NewInt(99)) {
		t.Fatalf("direct JIT result = %s, want 99", String(got))
	}
}

func TestPrepareSerialProcUsesCompiledJITDirectly(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	source := preparedTestProc(t, "(lambda (acc value) (+ acc value))")
	compiled := jitCompile(source)
	if compiled.Proc() == nil || compiled.Proc().Compiled == nil {
		t.Fatal("map-reducer did not compile")
	}
	prepared := PrepareSerialProc(compiled)
	if prepared.Kind != SerialProcJIT {
		t.Fatalf("compiled map-reducer shape = %d, want direct JIT dispatch", prepared.Kind)
	}
	if got := prepared.Call([]Scmer{NewInt(40), NewInt(2)}); !Equal(got, NewInt(42)) {
		t.Fatalf("direct JIT map-reducer result = %s, want 42", String(got))
	}
}

func TestPrepareSerialProcKeepsJITCapturesOutsideCallFrame(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := compileJITExpressionTestProc(t,
		`(lambda (captured) (lambda (acc value) (+ captured acc value)))`)
	source := Apply(outer, NewInt(40))
	prepared := PrepareSerialProc(source)
	if prepared.Kind != SerialProcJIT {
		t.Fatalf("bound procedure shape = %d, want direct JIT", prepared.Kind)
	}
	frame := prepared.PrepareCallFrame([]Scmer{NewInt(1), NewInt(1)})
	if len(frame) != 2 {
		t.Fatalf("prepared frame length = %d, want public arity 2", len(frame))
	}
	if got := prepared.Function(frame...); !Equal(got, NewInt(42)) {
		t.Fatalf("bound direct JIT result = %s, want 42", String(got))
	}
	if got := prepared.CallPrepared(frame); !Equal(got, NewInt(42)) {
		t.Fatalf("bound prepared JIT result = %s, want 42", String(got))
	}
}

func BenchmarkSerialProcJITMapReducerDispatch(b *testing.B) {
	if !jitEnabled {
		b.Skip("requires GOEXPERIMENT=jit")
	}
	source := preparedTestProc(b, "(lambda (acc value) (+ acc value))")
	compiled := jitCompile(source)
	if compiled.Proc() == nil || compiled.Proc().Compiled == nil {
		b.Fatal("map-reducer did not compile")
	}
	direct := PrepareSerialProc(compiled)
	adapter := SerialProc{
		Kind:     SerialProcGeneral,
		borrowed: prepareSerialInterpreter(compiled),
	}
	b.Run("general_adapter", func(b *testing.B) {
		args := []Scmer{NewInt(1), NewInt(1)}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			args[0] = adapter.Call(args)
		}
	})
	b.Run("old_go_frame_bridge", func(b *testing.B) {
		args := []Scmer{NewInt(1), NewInt(1)}
		jitFn := direct.Function
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			args[0] = benchmarkJITGoFrameBridge(jitFn, args)
		}
		runtime.KeepAlive(&direct)
	})
	b.Run("direct_jit_entry", func(b *testing.B) {
		args := []Scmer{NewInt(1), NewInt(1)}
		jitFn := direct.Function
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			args[0] = jitFn(args...)
		}
		runtime.KeepAlive(&direct)
	})
}

//go:noinline
func benchmarkJITGoFrameBridge(native func(...Scmer) Scmer, args []Scmer) Scmer {
	result := native(args...)
	runtime.KeepAlive(native)
	return result
}

func TestPrepareSerialProcNativeForwardMatchesInterpreterAdapter(t *testing.T) {
	source := preparedTestProc(t, "(lambda (acc row) (append acc row))")
	empty := Eval(Read("serial proc test", "'()", true), &Globalenv)
	row := NewSlice([]Scmer{NewInt(1)})
	baseline := Apply(source, empty, row)
	prepared := PrepareSerialProc(source)
	got := prepared.Call([]Scmer{empty, row})
	if !Equal(got, baseline) {
		t.Fatalf("native forwarding result = %s, adapter = %s; body=%s", got.String(), baseline.String(), source.Proc().Body.String())
	}
}

func TestPrepareSerialProcDoesNotReuseRetainedCallArguments(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (list value))")
	prepared := PrepareSerialProc(source)
	if prepared.Kind != SerialProcGeneral {
		t.Fatalf("retaining native shape = %d, want general adapter", prepared.Kind)
	}
	args := []Scmer{NewInt(1)}
	first := prepared.Call(args)
	args[0] = NewInt(2)
	second := prepared.Call(args)
	if got := first.Slice()[0].Int(); got != 1 {
		t.Fatalf("first retained result changed to %d", got)
	}
	if got := second.Slice()[0].Int(); got != 2 {
		t.Fatalf("second retained result = %d, want 2", got)
	}
}

func TestPrepareSerialProcReusesNonCapturingBeginScope(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (begin (define doubled (+ value value)) (+ doubled 1)))")
	prepared := PrepareSerialProc(source)
	args := []Scmer{NewInt(11)}
	if got := prepared.Call(args).Int(); got != 23 {
		t.Fatalf("first begin result = %d, want 23", got)
	}
	args[0] = NewInt(4)
	if got := prepared.Call(args).Int(); got != 9 {
		t.Fatalf("reused begin result = %d, want 9", got)
	}
	if allocations := testing.AllocsPerRun(100, func() {
		prepared.Call(args)
	}); allocations > 6 {
		t.Fatalf("non-capturing begin allocated %.2f objects per call; body=%s", allocations, source.Proc().Body.String())
	}
}

func TestSerialExprDetectsCapturedBeginScope(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (begin (define captured value) (lambda () captured)))")
	if !serialExprMayCaptureEnv(source.Proc().Body) {
		t.Fatalf("capturing begin was classified as reusable: %s", source.Proc().Body.String())
	}
	dynamic := preparedTestProc(t, "(lambda (value) (begin (define captured value) (eval '(lambda () captured))))")
	if !serialExprMayCaptureEnv(dynamic.Proc().Body) {
		t.Fatalf("eval-created closure was classified as reusable: %s", dynamic.Proc().Body.String())
	}
}

func TestPrepareSerialProcTraversesExplicitOuterScope(t *testing.T) {
	factory := preparedTestProc(t, "(lambda (captured) (lambda (value) (+ value captured)))")
	callback := Apply(factory, NewInt(7))
	prepared := PrepareSerialProc(callback)
	if got := prepared.Call([]Scmer{NewInt(5)}).Int(); got != 12 {
		t.Fatalf("prepared outer-scope result = %d, want 12; body=%s", got, callback.Proc().Body.String())
	}
}

func TestEqualProceduresUsesIdentity(t *testing.T) {
	first := Eval(Read("procedure equality test", "(lambda (x) x)", true), &Globalenv)
	second := Eval(Read("procedure equality test", "(lambda (x) (+ x 1))", true), &Globalenv)
	if !Equal(first, first) {
		t.Fatal("a procedure must equal itself")
	}
	if Equal(first, second) {
		t.Fatal("distinct procedures must not compare equal through their printed representation")
	}
}

func TestEmptyListOperatorsDoNotPrepareUnusedCallbacks(t *testing.T) {
	callback := preparedTestProc(t, `(lambda (value item)
		(begin (define scaled (* value 2)) (+ scaled item)))`)
	callback.Proc().Compiled = nil
	callback.Proc().JITCode = 0
	for _, name := range []string{"map", "reduce"} {
		t.Run(name, func(t *testing.T) {
			fn := declarations[name].Fn
			args := []Scmer{NewSlice(nil), callback}
			if name == "reduce" {
				args = append(args, NewInt(10))
			}
			allocations := testing.AllocsPerRun(100, func() { fn(args...) })
			if allocations > 3 {
				t.Fatalf("empty %s prepared its unused callback: %.1f allocations", name, allocations)
			}
		})
	}
}

func TestSingletonListOperatorsPreserveCallbackSemantics(t *testing.T) {
	mapper := preparedTestProc(t, `(lambda (value) (+ (* value 2) 1))`)
	mapper.Proc().Compiled = nil
	mapper.Proc().JITCode = 0
	mapped := declarations["map"].Fn(NewSlice([]Scmer{NewInt(3)}), mapper)
	if !mapped.IsSlice() || len(mapped.Slice()) != 1 || mapped.Slice()[0].Int() != 7 {
		t.Fatalf("singleton map = %s, want (7)", mapped.String())
	}
	reducer := preparedTestProc(t, `(lambda (acc value) (- acc value))`)
	reducer.Proc().Compiled = nil
	reducer.Proc().JITCode = 0
	if got := declarations["reduce"].Fn(NewSlice([]Scmer{NewInt(3)}), reducer, NewInt(10)); got.Int() != 7 {
		t.Fatalf("singleton reduce = %s, want 7", got.String())
	}
	if got := declarations["reduce"].Fn(NewSlice([]Scmer{NewInt(3)}), reducer); got.Int() != 3 {
		t.Fatalf("singleton reduce without neutral = %s, want 3", got.String())
	}
	if got := declarations["reduce"].Fn(NewSlice(nil), reducer); !got.IsNil() {
		t.Fatalf("empty reduce without neutral = %s, want nil", got.String())
	}
	constant := declarations["map"].Fn(NewSlice([]Scmer{NewInt(3)}), NewBool(false))
	if !constant.Slice()[0].IsBool() || constant.Slice()[0].Bool() {
		t.Fatalf("constant mapper = %s, want (false)", constant.String())
	}
}

func TestSingletonMapRetainsCallbackCapturesAndArguments(t *testing.T) {
	mapper := preparedTestProc(t, `(lambda (value) (lambda () (+ value 1)))`)
	mapper.Proc().Compiled = nil
	mapper.Proc().JITCode = 0
	first := declarations["map"].Fn(NewSlice([]Scmer{NewInt(3)}), mapper).Slice()[0]
	second := declarations["map"].Fn(NewSlice([]Scmer{NewInt(8)}), mapper).Slice()[0]
	if Apply(first).Int() != 4 || Apply(second).Int() != 9 || Apply(first).Int() != 4 {
		t.Fatal("singleton map reused a captured invocation frame")
	}
	retaining := Globalenv.Vars[Symbol("list")]
	firstArgs := declarations["map"].Fn(NewSlice([]Scmer{NewInt(3)}), retaining).Slice()[0]
	declarations["map"].Fn(NewSlice([]Scmer{NewInt(8)}), retaining)
	if len(firstArgs.Slice()) != 1 || firstArgs.Slice()[0].Int() != 3 {
		t.Fatal("singleton map overwrote a native callback's retained arguments")
	}
}

func TestSingletonListOperatorsKeepCompiledEntryAuthoritative(t *testing.T) {
	if !jitEnabled {
		t.Skip("compiled entry dispatch requires JIT")
	}
	callback := preparedTestProc(t, `(lambda (value item) 7)`)
	callback.Proc().Compiled = &JITEntryPoint{Native: func(...Scmer) Scmer { return NewInt(99) }}
	if got := declarations["map"].Fn(NewSlice([]Scmer{NewInt(3)}), callback).Slice()[0]; got.Int() != 99 {
		t.Fatalf("singleton map used diagnostic body: %s", got.String())
	}
	if got := declarations["reduce"].Fn(NewSlice([]Scmer{NewInt(3)}), callback, NewInt(10)); got.Int() != 99 {
		t.Fatalf("singleton reduce used diagnostic body: %s", got.String())
	}
}

var singletonListBenchmarkSink Scmer

func BenchmarkSingletonListOperators(b *testing.B) {
	for _, shape := range []struct{ name, source string }{
		{"constant", `(lambda (value) 7)`},
		{"identity", `(lambda (value) value)`},
		{"native", `(lambda (value) (+ value 1))`},
		{"general", `(lambda (value) (+ (* value 2) 1))`},
	} {
		callback := preparedTestProc(b, shape.source)
		callback.Proc().Compiled = nil
		callback.Proc().JITCode = 0
		for _, size := range []int{0, 1, 2, 8} {
			input := make([]Scmer, size)
			for i := range input {
				input[i] = NewInt(int64(i + 1))
			}
			args := []Scmer{NewSlice(input), callback}
			b.Run(shape.name+"/"+string(rune('0'+size)), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					singletonListBenchmarkSink = declarations["map"].Fn(args...)
				}
			})
		}
	}
}

func TestSingletonMapDoesNotMutateAnnotatedInput(t *testing.T) {
	value := NewSourceInfo(SourceInfo{value: NewInt(3)})
	input := []Scmer{value}
	mapper := preparedTestProc(t, `(lambda (value) (+ value))`)
	mapper.Proc().Compiled = nil
	mapper.Proc().JITCode = 0
	result := declarations["map"].Fn(NewSlice(input), mapper)
	if !input[0].IsSourceInfo() || input[0] != value {
		t.Fatal("singleton native-forward mapper mutated the caller's input")
	}
	if result.Slice()[0].Int() != 3 {
		t.Fatalf("singleton native-forward result = %s, want 3", result.String())
	}
}

func TestPreparedCapturingCallbacksOwnEveryInvocation(t *testing.T) {
	for _, text := range []string{
		"(lambda (value) (begin (define doubled (+ value value)) (lambda () (+ doubled 1))))",
		"(lambda (value) (list (+ value 1) (lambda () value)))",
		"(lambda (value) (begin (define captured value) (eval '(lambda () captured))))",
	} {
		source := preparedTestProc(t, text)
		source.Proc().Compiled = nil
		source.Proc().JITCode = 0
		if text != "(lambda (value) (begin (define captured value) (eval '(lambda () captured))))" && !source.Proc().NumberedOnly {
			t.Fatal("fixture did not exercise prepared numbered capture body")
		}
		prepared := PrepareSerialProc(source)
		first := prepared.Call([]Scmer{NewInt(11)})
		second := prepared.Call([]Scmer{NewInt(4)})
		if first.IsSlice() {
			if first.Slice()[0].Int() != 12 || second.Slice()[0].Int() != 5 {
				t.Fatal("retained projection changed")
			}
			if Apply(first.Slice()[1]).Int() != 11 || Apply(second.Slice()[1]).Int() != 4 {
				t.Fatal("list closure captured another call")
			}
		} else {
			wantFirst, wantSecond := int64(23), int64(9)
			if text == "(lambda (value) (begin (define captured value) (eval '(lambda () captured))))" {
				wantFirst, wantSecond = 11, 4
			}
			if Apply(first).Int() != wantFirst || Apply(second).Int() != wantSecond || Apply(first).Int() != wantFirst {
				t.Fatal("closure captured another invocation")
			}
		}
	}
}

func TestPreparedRetainingNativeOwnsNestedResults(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (list (list (+ value 1)) (list value)))")
	source.Proc().Compiled = nil
	source.Proc().JITCode = 0
	if !source.Proc().NumberedOnly {
		t.Fatal("fixture must use numbered parameters")
	}
	prepared := PrepareSerialProc(source)
	args := []Scmer{NewInt(11)}
	first := prepared.Call(args)
	args[0] = NewInt(4)
	second := prepared.Call(args)
	wantFirst := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(12)}), NewSlice([]Scmer{NewInt(11)})})
	wantSecond := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(5)}), NewSlice([]Scmer{NewInt(4)})})
	if !Equal(first, wantFirst) || !Equal(second, wantSecond) {
		t.Fatal("prepared list results alias a reused native call frame")
	}
}

func TestPreparedCapturingBeginsKeepSeparateScopes(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (list (begin (define local (+ value 1)) (lambda () local)) (begin (define local (+ value 2)) (lambda () local))))")
	source.Proc().Compiled = nil
	source.Proc().JITCode = 0
	prepared := PrepareSerialProc(source)
	first := prepared.Call([]Scmer{NewInt(11)})
	second := prepared.Call([]Scmer{NewInt(4)})
	for i := 0; i < 2; i++ {
		if Apply(first.Slice()[i]).Int() != int64(12+i) || Apply(second.Slice()[i]).Int() != int64(5+i) {
			t.Fatal("begin closure captured another lexical scope")
		}
	}
}

func TestPreparedCapturingUnknownCallStillFails(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (begin (define closure (lambda () value)) (missing_callback closure)))")
	source.Proc().Compiled = nil
	source.Proc().JITCode = 0
	prepared := PrepareSerialProc(source)
	defer func() {
		if recover() == nil {
			t.Fatal("prepared capturing callback accepted an unknown function")
		}
	}()
	prepared.Call([]Scmer{NewInt(11)})
}

// Variadic syntax can reuse a borrowed frame with args..., exactly like a
// slice parameter. Passing individual values instead creates a new frame;
// whether it escapes depends on the callback dispatch, not on the spelling.
func BenchmarkSerialProcArgumentFrames(b *testing.B) {
	prepared := PrepareSerialProc(Globalenv.Vars["+"])
	variadic := serialTestCallable(Globalenv.Vars["+"])
	b.Run("slice_reused", func(b *testing.B) {
		args := []Scmer{NewInt(1), NewInt(2)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			singletonListBenchmarkSink = prepared.Call(args)
		}
	})
	b.Run("variadic_reused", func(b *testing.B) {
		args := []Scmer{NewInt(1), NewInt(2)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			singletonListBenchmarkSink = variadic(args...)
		}
	})
	b.Run("variadic_values", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			singletonListBenchmarkSink = variadic(NewInt(1), NewInt(2))
		}
	})
}

func TestPrepareSerialProcCallBoundPreservesCaptures(t *testing.T) {
	source := preparedTestProc(t, "(lambda (value) (lambda () value))")
	for _, bound := range []int{1, 8} {
		prepared := PrepareSerialProc(source, bound)
		args := []Scmer{NewInt(1)}
		first := prepared.Call(args)
		args[0] = NewInt(2)
		second := prepared.Call(args)
		if Apply(first).Int() != 1 || Apply(second).Int() != 2 {
			t.Fatalf("call bound %d changed invocation capture ownership", bound)
		}
	}
}

func TestPrepareSerialProcSingleUseSetupCost(t *testing.T) {
	source := preparedTestProc(t, "(lambda (old new) (+ (* old 2) (* new 3) (* old new) (if (< old new) old new)))")
	args := []Scmer{NewInt(2), NewInt(3)}
	measure := func(bound int) float64 {
		return testing.AllocsPerRun(100, func() {
			prepared := PrepareSerialProc(source, bound)
			singletonListBenchmarkSink = prepared.Call(args)
		})
	}
	one, repeated := measure(1), measure(8)
	if one >= repeated {
		t.Fatalf("single-use setup allocates %.1f objects, reusable setup %.1f", one, repeated)
	}
}

// The initializer slot has one contract across public/fused reducers: values
// are borrowed, procedures are factories, invoked even for an empty input.
func TestReducerInitializerFactories(t *testing.T) {
	input := NewSlice([]Scmer{NewInt(1), NewInt(2)})
	identity := NewFunc(func(a ...Scmer) Scmer { return a[0] })
	predicate := NewFunc(func(a ...Scmer) Scmer { return NewBool(true) })
	reducer := NewFunc(func(a ...Scmer) Scmer {
		return setAssocPairs(a[0], []Scmer{NewString("total"), NewInt(1)}, []Scmer{Globalenv.Vars["+"]}, true)
	})
	for _, name := range []string{"reduce", "reduce_assoc", "reduce_segments", "reduce_range", "reduce_map", "reduce_filter", "reduce_merge2", "reduce_map_filter", "reduce_filter_map"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			factory := NewFunc(func(a ...Scmer) Scmer {
				calls++
				return NewSlice([]Scmer{NewString("total"), NewInt(0)})
			})
			args := []Scmer{input, reducer, factory}
			switch name {
			case "reduce_assoc":
				args[0] = NewSlice([]Scmer{NewString("first"), NewInt(1), NewString("second"), NewInt(2)})
			case "reduce_segments":
				args[0] = NewSlice([]Scmer{input})
			case "reduce_range":
				args[0] = NewInt(2)
			case "reduce_map":
				args = []Scmer{input, identity, reducer, factory}
			case "reduce_filter":
				args = []Scmer{input, predicate, reducer, factory}
			case "reduce_merge2":
				args = []Scmer{input, NewSlice(nil), reducer, factory}
			case "reduce_map_filter":
				args = []Scmer{input, identity, predicate, reducer, factory}
			case "reduce_filter_map":
				args = []Scmer{input, predicate, identity, reducer, factory}
			}
			var first Scmer
			for iteration := 0; iteration < 2; iteration++ {
				got := declarations[name].Fn(args...)
				if total := Apply(got, NewString("total")); total.Int() != 2 {
					t.Fatalf("result = %s", String(got))
				}
				if iteration == 0 {
					first = got
				}
			}
			if calls != 2 || Apply(first, NewString("total")).Int() != 2 {
				t.Fatalf("initializer calls = %d; retained first = %s", calls, String(first))
			}
		})
	}
}

func TestGroupAssocInitializerFactoryOwnsEachBucket(t *testing.T) {
	calls := 0
	factory := NewFunc(func(a ...Scmer) Scmer {
		calls++
		return NewSlice([]Scmer{NewString("count"), NewInt(0)})
	})
	key := NewFunc(func(a ...Scmer) Scmer { return a[0] })
	reducer := NewFunc(func(a ...Scmer) Scmer {
		return setAssocPairs(a[0], []Scmer{NewString("count"), NewInt(1)}, []Scmer{Globalenv.Vars["+"]}, true)
	})
	input := NewSlice([]Scmer{NewInt(1), NewInt(2), NewInt(1)})
	got := declarations["group_assoc"].Fn(input, key, reducer, factory)
	if calls != 2 || Apply(Apply(got, NewInt(1)), NewString("count")).Int() != 2 || Apply(Apply(got, NewInt(2)), NewString("count")).Int() != 1 {
		t.Fatalf("calls=%d result=%s", calls, String(got))
	}
}

func TestReducerInitializerOptimizedAndJIT(t *testing.T) {
	for _, test := range []struct {
		source      string
		want, empty int64
	}{
		{`(lambda (items seed) (reduce items (lambda (acc item) (set_assoc acc "total" item +)) (lambda () (list "total" seed))))`, 13, 10},
		{`(lambda (items seed) (reduce (map items (lambda (item) (+ item 1))) (lambda (acc item) (set_assoc acc "total" item +)) (lambda () (list "total" seed))))`, 15, 10},
		{`(lambda (items seed) (reduce items (lambda (acc item) (set_assoc acc "total" item +)) (lambda () (list "total" 0))))`, 3, 0},
	} {
		proc := preparedTestProc(t, test.source)
		if jitEnabled {
			proc = jitCompile(proc)
			if proc.Proc().compiled() == nil {
				t.Fatal("factory reducer did not compile")
			}
		}
		input := NewSlice([]Scmer{NewInt(1), NewInt(2)})
		first := Apply(proc, input, NewInt(10))
		want := test.want
		for i := 0; i < 3; i++ {
			got := Apply(proc, input, NewInt(10))
			if Apply(got, NewString("total")).Int() != want || Apply(first, NewString("total")).Int() != want {
				t.Fatalf("reducer reused factory state: first=%s next=%s", String(first), String(got))
			}
		}
		empty := Apply(proc, NewSlice(nil), NewInt(10))
		if Apply(empty, NewString("total")).Int() != test.empty {
			t.Fatalf("unexpected accumulator %s; first=%s", String(empty), String(first))
		}
	}
}

func TestNamedLookupPreservesPresenceAndShadowing(t *testing.T) {
	outer := &Env{Vars: Vars{"shadow": NewInt(1), "nil_value": NewInt(2), "outer_only": NewInt(3)}}
	inner := &Env{Vars: Vars{"shadow": NewInt(4), "nil_value": NewNil(), "false_value": NewBool(false)}, Outer: outer}
	for _, tc := range []struct {
		name  Symbol
		value Scmer
		found bool
	}{
		{"shadow", NewInt(4), true}, {"nil_value", NewNil(), true},
		{"false_value", NewBool(false), true}, {"outer_only", NewInt(3), true},
		{"missing", NewNil(), false},
	} {
		value, found := inner.Lookup(tc.name)
		if found != tc.found || !Equal(value, tc.value) {
			t.Fatalf("lookup %q = %v, %t; want %v, %t", tc.name, value, found, tc.value, tc.found)
		}
		if result := Eval(NewSymbol(string(tc.name)), inner); !Equal(result, tc.value) {
			t.Fatalf("eval %q = %v; want %v", tc.name, result, tc.value)
		}
	}
	if inner.FindRead("shadow") != inner || inner.FindRead("outer_only") != outer || inner.FindRead("missing") != outer {
		t.Fatal("owning-frame lookup changed its existing scope semantics")
	}
}

func TestReducerInitialValueRetainsPlainValues(t *testing.T) {
	for _, value := range []Scmer{NewNil(), NewBool(false), NewBool(true), NewInt(3), NewFloat(3.25), NewString("03"), NewSlice([]Scmer{NewString("quote"), NewInt(7)})} {
		got := reducerInitialValue(value)
		if got.GetTag() != value.GetTag() || !Equal(got, value) {
			t.Fatalf("initial value changed representation: %s -> %s", String(value), String(got))
		}
	}
}

func TestReducerInitialValueCallsEachFactoryOnce(t *testing.T) {
	calls := int64(0)
	factory := NewFunc(func(args ...Scmer) Scmer {
		if len(args) != 0 {
			t.Fatal("initializer received arguments", args)
		}
		calls++
		return NewInt(calls)
	})
	first, second := reducerInitialValue(factory), reducerInitialValue(factory)
	if calls != 2 || !Equal(first, NewInt(1)) || !Equal(second, NewInt(2)) {
		t.Fatalf("factory calls=%d, values=%s/%s", calls, String(first), String(second))
	}
}

func TestReducerInitialValueRetainsFreshEscapingState(t *testing.T) {
	factory := preparedTestProc(t, "(lambda () (newsession))")
	first, second := reducerInitialValue(factory), reducerInitialValue(factory)
	Apply(first, NewString("value"), NewInt(17))
	if !Apply(second, NewString("value")).IsNil() || !Equal(Apply(first, NewString("value")), NewInt(17)) {
		t.Fatal("independent reducer factories shared their mutable state")
	}
}

func TestReduceColumnMatchesScalarCalls(t *testing.T) {
	program := PrepareSerialProc(Globalenv.Vars["sql_sum_reduce"])
	values := []Scmer{
		NewNil(), NewInt(3), NewInt(-2), NewNil(),
		NewInt(1<<63 - 1), NewInt(1), NewInt(2), NewFloat(0.25), NewInt(5),
	}
	for _, initial := range []Scmer{NewNil(), NewInt(4), NewFloat(-0.5)} {
		want := initial
		for n := 0; n <= len(values); n++ {
			if n > 0 {
				want = program.Function(want, values[n-1])
			}
			got := program.ReduceColumn(initial, make([]Scmer, 2), values[:n], program.NativeColumnReducer())
			if got.GetTag() != want.GetTag() || !Equal(got, want) {
				t.Fatalf("prefix %d from %s: got %s, want %s", n, String(initial), String(got), String(want))
			}
		}
	}
}

func TestReduceColumnRespectsPreparedFunctionAndFrame(t *testing.T) {
	program := PrepareSerialProc(Globalenv.Vars["sql_sum_reduce"])
	program.Function = func(args ...Scmer) Scmer {
		return NewInt(args[0].Int() - args[1].Int())
	}
	values := []Scmer{NewInt(1), NewInt(2)}
	if got := program.ReduceColumn(NewInt(4), make([]Scmer, 2), values, program.NativeColumnReducer()); !Equal(got, NewInt(1)) {
		t.Fatalf("used declaration instead of prepared function: %s", String(got))
	}
	program.Function = func(args ...Scmer) Scmer {
		return NewInt(args[0].Int() + args[1].Int()*args[2].Int())
	}
	frame := []Scmer{NewNil(), NewNil(), NewInt(3)}
	if got := program.ReduceColumn(NewInt(4), frame, values, program.NativeColumnReducer()); !Equal(got, NewInt(13)) {
		t.Fatalf("lost trailing argument: %s", String(got))
	}
}
