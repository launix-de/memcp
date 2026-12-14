/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify it under
terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
This program is distributed WITHOUT ANY WARRANTY; without even the implied
warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See
<https://www.gnu.org/licenses/> for a copy of the GNU General Public License.
*/
package scm

import "fmt"
import "math"
import "time"
import "weak"
import "sync"
import "bytes"
import "context"
import "strings"
import "testing"
import "runtime"
import "encoding/json"

func TestLambdaRebindCaptureFreeCode(t *testing.T) {
	old := Eval(Read(t.Name(), `(lambda (x) (+ x 7))`, false), &Globalenv)
	left, right := LambdaRebind(old), LambdaRebind(old)
	if left.Proc() != right.Proc() {
		t.Fatal("allocated a redundant capture-free header")
	}
	if left.Proc().Body != right.Proc().Body {
		t.Fatal("copied code per binding")
	}
	if jitEnabled && (left.Proc().nativeCode() == 0 || left.Proc().nativeCode() != right.Proc().nativeCode()) {
		t.Fatal("compiled different code")
	}
	if Apply(left, NewInt(4)).Int() != 11 || Apply(right, NewInt(8)).Int() != 15 {
		t.Fatal("context-free result changed")
	}
}
func TestLambdaRebindNativeCapturesPrivate(t *testing.T) {
	syntax := Read(t.Name(), `(lambda (x) (list (callback x) ((lambda (y) (callback y)) (+ x 1)) '("literal" 7)))`, false)
	original := Eval(syntax, &Env{Vars: Vars{Symbol("callback"): NewFunc(func(args ...Scmer) Scmer { return args[0] })}, Outer: &Globalenv})
	var callbacks []Scmer
	for i := 0; i < 64; i++ {
		offset := int64(i * 100)
		callback := NewFunc(func(args ...Scmer) Scmer { return NewInt(offset + args[0].Int()) })
		callbacks = append(callbacks, LambdaRebind(original, callback))
	}
	var calls sync.WaitGroup
	for index, callback := range callbacks {
		expected := NewSlice([]Scmer{NewInt(int64(index*100 + 3)), NewInt(int64(index*100 + 4)), NewSlice([]Scmer{NewString("literal"), NewInt(7)})})
		calls.Add(1)
		go func() {
			defer calls.Done()
			if result := Apply(callback, NewInt(3)); !Equal(result, expected) {
				t.Errorf("context %d: %s, want %s", index, String(result), String(expected))
			}
		}()
	}
	calls.Wait()
}

func TestCollationRelationReconstructsLocally(t *testing.T) {
	for _, name := range []string{"bin", "unicode-string", "unicode-simple-fold", "utf8mb4_unicode_ci"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprint(name, "/", reverse), func(t *testing.T) {
				value := Collate(NewString(name), NewBool(reverse))
				object, ok := ClusterObjectOf(value)
				if !ok {
					t.Fatal("collation has no object-owned serialization contract")
				}
				if _, remote := object.(ClusterRequestHandler); remote {
					t.Fatal("collation exposed a remote comparison endpoint")
				}
				bindings := new(SerializationContext).WithExport(func(*SerializationContext, ClusterObject, Scmer) (ClusterReference, error) {
					return ClusterReference{}, fmt.Errorf("collation attempted owner registration")
				}).WithHandleExport(func(Handle) (Scmer, error) {
					return NewNil(), fmt.Errorf("collation attempted remote invocation")
				})
				expression, err := object.Serialize(bindings)
				if err != nil || !Equal(expression, NewSlice([]Scmer{NewSymbol("collate"), NewString(name), NewBool(reverse)})) {
					t.Fatal("collation did not emit its local constructor", expression, err)
				}
				for _, source := range []Scmer{value, NewFunc(value.Func())} {
					data, err := MarshalProcedure(source, bindings)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(data), "serialized_value") || strings.Contains(string(data), "cluster_handle") || strings.Contains(string(data), "remote_closure") {
						t.Fatal("collation was not reconstructed before invocation", string(data))
					}
					restored, err := UnmarshalProcedure(data)
					if err != nil {
						t.Fatal(err)
					}
					for _, pair := range [][2]Scmer{
						{NewNil(), NewString("a")}, {NewString("a"), NewString("b")},
						{NewString("key"), NewString("Key")}, {NewString("a9"), NewString("a10")},
					} {
						if expected, actual := Apply(value, pair[:]...), Apply(restored, pair[:]...); !Equal(actual, expected) {
							t.Fatal("reconstructed Less changed ordering", pair, actual, expected)
						}
					}
				}
			})
		}
	}
}

func TestClusterCallbackOwnerCancellationAndInvocationBinding(t *testing.T) {
	ownerContext, cancelOwner := context.WithCancel(context.Background())
	calls := 0
	value := NewClusterCallback(ownerContext, func(args ...Scmer) Scmer {
		calls++
		return args[0]
	}, nil)
	object, ok := ClusterObjectOf(value)
	if !ok || Apply(value, NewInt(7)).Int() != 7 {
		t.Fatal("callback lost its native callable ABI")
	}
	if _, err := ClusterObjectValue(object, context.Background(), ClusterRequest{Method: "invalid"}); err == nil {
		t.Fatal("invalid callback method accepted")
	}
	cancelOwner()
	if _, err := ClusterObjectValue(object, context.Background(), ClusterRequest{Method: "call", Arguments: []Scmer{NewInt(9)}}); err != context.Canceled || calls != 1 {
		t.Fatalf("expired owner admitted callback: err=%v calls=%d", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss := &SessionState{}
	seq := ss.BeginQuery("Cluster", "callback binding")
	ss.SetQueryContext(seq, ctx)
	defer ss.FinishQueryExecution(seq)
	remote := (&clusterCallback{endpoint: &testContextHandle{call: func(got context.Context, payload Scmer) {
		if got != ctx {
			t.Error("callback did not inherit its invocation context")
		}
		ClosureHandle(got, func(...Scmer) Scmer { return NewInt(11) }).Handle(payload)
	}}, ctx: context.Background()}).value()
	bound, err := BindClusterInvocation(remote, NewAny(&mutexTestTransaction{ss: ss, seq: seq}))
	if err != nil || Apply(bound, NewInt(1)).Int() != 11 {
		t.Fatal("bound callback failed", err)
	}
	cancel()
	func() {
		defer func() {
			if failure := recover(); failure != context.Canceled {
				t.Errorf("cancelled callback returned: %v", failure)
			}
		}()
		Apply(bound, NewInt(1))
	}()
}

func TestProcedureWireSnapshotsCapturesAndRunsWithoutSourceEnvironment(t *testing.T) {
	for _, optimize := range []bool{false, true} {
		for _, source := range []string{
			`(lambda (row) (+ row captured))`,
			`(lambda (row) (+ row (outer 1 captured)))`,
			`(lambda (row) (lambda (other) (+ row other)))`,
		} {
			env := &Env{Vars: Vars{Symbol("captured"): NewInt(7)}, Outer: &Globalenv}
			value := Read(t.Name(), source, true)
			if optimize {
				value = Optimize(value, env, nil)
			}
			original := Eval(value, env)
			data, err := MarshalProcedure(original)
			if err != nil {
				t.Fatalf("optimize=%v source=%s: %v", optimize, source, err)
			}
			// Mutation of the sender's frame after encoding must have no effect.
			env.Vars[Symbol("captured")] = NewInt(900)
			restored, err := UnmarshalProcedure(data)
			if err != nil {
				t.Fatal(err)
			}
			if restored.Proc().En != &Globalenv {
				t.Fatal("receiver retained source environment")
			}
			got := Apply(restored, NewInt(3))
			if got.IsProc() {
				got = Apply(got, NewInt(7))
			}
			if got.Int() != 10 {
				t.Fatalf("optimize=%v source=%s: got %v, wire=%s", optimize, source, got, data)
			}
		}
	}
}

func TestProcedureWirePreservesNativeDateCaptures(t *testing.T) {
	for _, captured := range []Scmer{NewDate(1729987200), NewDateWithZone(-12345, 2047)} {
		env := &Env{Vars: Vars{Symbol("captured"): captured}, Outer: &Globalenv}
		original := Eval(Read(t.Name(), `(lambda () captured)`, true), env)
		data, err := MarshalProcedure(original)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := UnmarshalProcedure(data)
		if err != nil {
			t.Fatal(err)
		}
		got := Apply(restored)
		if got.GetTag() != tagDate || got.aux != captured.aux {
			t.Fatalf("native date changed: got %#v, want %#v", got, captured)
		}
	}
}

func TestProcedureWirePreservesFloatingCaptures(t *testing.T) {
	for _, number := range []float64{1, -1, 0, math.Copysign(0, -1), 6.87951631854206e14, 1e-20, math.Inf(1), math.Inf(-1), math.NaN()} {
		env := &Env{Vars: Vars{Symbol("captured"): NewFloat(number)}, Outer: &Globalenv}
		original := Eval(Read(t.Name(), `(lambda () (list captured 37))`, true), env)
		data, err := MarshalProcedure(original)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := UnmarshalProcedure(data)
		if err != nil {
			t.Fatal(err)
		}
		values := Apply(restored).Slice()
		if len(values) != 2 || values[1].Int() != 37 || values[0].GetTag() != tagFloat {
			t.Fatalf("floating capture changed tuple structure: %v, wire=%s", values, data)
		}
		got := values[0].Float()
		if !math.IsNaN(number) && math.Float64bits(got) != math.Float64bits(number) || math.IsNaN(number) && !math.IsNaN(got) {
			t.Fatalf("floating capture changed: got %v, want %v, wire=%s", got, number, data)
		}
	}
}

func TestProcedureWireRejectsRuntimeCapturesAndSnapshotsNestedBindings(t *testing.T) {
	for name, captured := range map[string]Scmer{
		"native closure": NewFunc(func(args ...Scmer) Scmer { return args[0] }),
		"session":        NewSession(),
		"Go pointer":     NewAny(new(int)),
	} {
		t.Run(name, func(t *testing.T) {
			env := &Env{Vars: Vars{Symbol("captured"): captured}, Outer: &Globalenv}
			value := Eval(Read(t.Name(), `(lambda () captured)`, true), env)
			if _, err := MarshalProcedure(value); err == nil {
				t.Fatal("process-local capture was accepted")
			}
		})
	}
	// Nested named captures now snapshot the source just like numbered ones.
	env := &Env{Vars: Vars{Symbol("wire_nested_capture"): NewInt(7)}, Outer: &Globalenv}
	value := Eval(Read(t.Name(), `(lambda (row) (lambda () (+ row wire_nested_capture)))`, true), env)
	data, err := MarshalProcedure(value)
	if err != nil {
		t.Fatal(err)
	}
	env.Vars[Symbol("wire_nested_capture")] = NewInt(900)
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(Apply(restored, NewInt(3))); got.Int() != 10 {
		t.Fatalf("nested capture changed: %s", String(got))
	}
}

func TestProcedureWireRejectsInvalidEnvelopesAndBounds(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{"version":2,"code":null}`), []byte(`{"version":1,"code":17}`),
		[]byte(`{"version":1`), bytes.Repeat([]byte(" "), maxProcedureWireBytes+1),
		append([]byte{procedureWireVersion}, []byte(`(lambda_rebind)`)...),
		append([]byte{procedureWireVersion}, []byte(`(lambda_rebind (+ 1 2))`)...),
		append([]byte{procedureWireVersion}, []byte(`(lambda_rebind (cluster_value 17))`)...),
	} {
		if _, err := UnmarshalProcedure(data); err == nil {
			t.Fatal("invalid envelope accepted")
		}
	}
	env := &Env{Vars: Vars{Symbol("large"): NewString(strings.Repeat("x", maxProcedureWireBytes))}, Outer: &Globalenv}
	if _, err := MarshalProcedure(Eval(Read(t.Name(), `(lambda () large)`, true), env)); err == nil {
		t.Fatal("oversized captured payload accepted")
	}
}

// Wire reconstruction preserves the sender's code and numbered locals
// without running optimization again.
func TestProcedureWirePreservesSenderPlan(t *testing.T) {
	for _, optimized := range []bool{false, true} {
		expression := Read(t.Name(), `(lambda (x) (if (> x 0) (+ x 1) (- x 1)))`, false)
		if optimized {
			expression = Optimize(expression, &Globalenv, nil)
		}
		wire, err := MarshalProcedure(Eval(expression, &Globalenv))
		if err != nil {
			t.Fatal(err)
		}
		body := Read(t.Name(), string(wire[1:]), false).Slice()[2]
		body, err = ResolveSerializedObjects(body, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := UnmarshalProcedure(wire)
		if err != nil {
			t.Fatal(err)
		}
		if !Equal(restored.Proc().Body, body) {
			t.Fatalf("optimized=%v: receiver rewrote sender plan", optimized)
		}
		if optimized && !restored.Proc().NumberedOnly {
			t.Fatal("wire transport changed numbered parameter slots back to named bindings")
		}
		if Apply(restored, NewInt(6)).Int() != 7 || Apply(restored, NewInt(-2)).Int() != -3 {
			t.Fatalf("optimized=%v: reconstructed plan returned wrong results", optimized)
		}
		if jitEnabled && restored.Proc().nativeCode() == 0 {
			t.Fatal("receiver did not compile the sender plan")
		}
	}
}

func TestProcedureWireVariadicSymbolicParameter(t *testing.T) {
	proc := Eval(Read(t.Name(), `(lambda args (count args))`, false), &Globalenv)
	wire, err := MarshalProcedure(proc)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(wire)
	if err != nil {
		t.Fatal(err)
	}
	for count := 0; count < 5; count++ {
		args := make([]Scmer, count)
		for i := range args {
			args[i] = NewInt(int64(i + 1))
		}
		if got := Apply(restored, args...); got.Int() != int64(count) {
			t.Fatalf("variadic binding lost arguments: got %v, want %d", got, count)
		}
	}
	if jitEnabled && restored.Proc().nativeCode() == 0 {
		t.Fatal("receiver did not compile symbolic variadic parameter")
	}
}

func TestProcedureWireJITCaptures(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (captured) (lambda (row) (+ row captured)))`)
	bound := Apply(compiled, NewInt(7))
	data, err := MarshalProcedure(bound)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored, NewInt(3)); got.Int() != 10 {
		t.Fatalf("JIT capture roundtrip returned %v", got)
	}
	if jitEnabled && restored.Proc().nativeCode() == 0 {
		t.Fatal("receiver did not compile the transferred lambda")
	}
}

func TestProcedureWireCapturedData(t *testing.T) {
	for _, captured := range []Scmer{
		NewNil(), NewSymbol("literal_symbol"), NewString("a\x00b"),
		NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), NewInt(7)}),
		NewSlice([]Scmer{NewSymbol("var"), NewInt(9)}),
		NewSlice([]Scmer{NewString("key"), NewSlice([]Scmer{NewInt(17)})}),
	} {
		env := &Env{Vars: Vars{Symbol("captured"): captured}, Outer: &Globalenv}
		data, err := MarshalProcedure(Eval(Read(t.Name(), `(lambda () captured)`, true), env))
		if err != nil {
			t.Fatal(err)
		}
		value, err := UnmarshalProcedure(data)
		if err != nil {
			t.Fatal(err)
		}
		if got := Apply(value); !Equal(got, captured) {
			t.Fatalf("captured data changed: %v != %v", got, captured)
		}
	}
	Globalenv.Vars[Symbol("wire_test_global")] = NewInt(7)
	defer delete(Globalenv.Vars, Symbol("wire_test_global"))
	if _, err := MarshalProcedure(Eval(Read(t.Name(), `(lambda () wire_test_global)`, true), &Globalenv)); err == nil {
		t.Fatal("mutable global was implicitly rebound at the receiver")
	}
}

func TestProcedureWireUsesSchemeSerializeAndDoesNotEvaluateBody(t *testing.T) {
	original := Eval(Read(t.Name(), `(lambda (row) (+ row 7))`, true), &Globalenv)
	data, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte{procedureWireVersion}) || !bytes.Contains(data, []byte(`(lambda `)) || bytes.Contains(data, []byte(`"code"`)) {
		t.Fatalf("wire is not Scheme Serialize source: %s", data)
	}
	if _, err := UnmarshalProcedure(append([]byte{procedureWireVersion}, `(lambda () (error "not during decoding"))`...)); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{
		`(begin (error "not a lambda") (lambda () 1))`,
		`(lambda () 1) (error "trailing program")`,
		`(lambda () 1 (error "frame is code"))`,
	} {
		data := append([]byte{procedureWireVersion}, source...)
		if _, err := UnmarshalProcedure(data); err == nil {
			t.Fatalf("accepted executable envelope: %s", source)
		}
	}
}

func TestProcedureWireStatementSessionBindingsAreFrozen(t *testing.T) {
	session := NewSession()
	session.Func()(NewString("a"), NewInt(7))
	session.Func()(NewString("b"), NewInt(8))
	env := &Env{Vars: Vars{Symbol("session"): session}, Outer: &Globalenv}
	export := func(envelope *SerializationContext, object ClusterObject, view Scmer) (ClusterReference, error) {
		data, _ := json.Marshal(view)
		return ClusterReference{URI: "http://owner/cluster/test", Owner: "owner", Incarnation: "boot", Token: "handle", Type: object.ClusterObjectType(), View: data}, nil
	}
	bindings := &SerializationContext{Export: export}
	run := func(key string, bindings *SerializationContext) Scmer {
		proc := Eval(Read(t.Name(), `(lambda (x) (+ x (session "`+key+`")))`, true), env)
		data, err := MarshalProcedure(proc, bindings)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := UnmarshalProcedure(data, ProcedureDecode{Resolve: func(ref ClusterReference) (Scmer, error) {
			var view Scmer
			_ = json.Unmarshal(ref.View, &view)
			return ReconstructClusterObject(ClusterHandle{Reference: ref, View: view})
		}})
		if err != nil {
			t.Fatal(err)
		}
		return Apply(restored, NewInt(1))
	}
	if got := run("a", bindings); got.Int() != 8 {
		t.Fatal(got)
	}
	session.Func()(NewString("b"), NewInt(99))
	if got := run("b", bindings); got.Int() != 9 {
		t.Fatal("one statement observed two session revisions", got)
	}
	if got := run("b", &SerializationContext{Export: export}); got.Int() != 100 {
		t.Fatal("new statement retained the old session revision", got)
	}
}

func TestProcedureWireRuntimeReferencesInsideQuotedCapturesKeepIdentity(t *testing.T) {
	session := NewSession()
	Apply(session, NewString("x"), NewInt(3))
	object, _ := ClusterObjectOf(session)
	bindings := &SerializationContext{Export: func(envelope *SerializationContext, object ClusterObject, view Scmer) (ClusterReference, error) {
		data, _ := json.Marshal(view)
		return ClusterReference{URI: "http://owner/cluster/session", Token: "one", Type: object.ClusterObjectType(), View: data}, nil
	}}
	env := &Env{Vars: Vars{Symbol("captured"): NewSlice([]Scmer{NewSymbol("label"), session, session})}, Outer: &Globalenv}
	data, err := MarshalProcedure(Eval(Read(t.Name(), `(lambda () captured)`, true), env), bindings)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data, ProcedureDecode{Resolve: func(ref ClusterReference) (Scmer, error) {
		var view Scmer
		if err := json.Unmarshal(ref.View, &view); err != nil {
			return NewNil(), err
		}
		return ReconstructClusterObject(ClusterHandle{Reference: ref, View: view, Call: func(ctx context.Context, r ClusterRequest) (Scmer, error) { return ClusterObjectValue(object, ctx, r) }})
	}})
	if err != nil {
		t.Fatal(err)
	}
	values := Apply(restored).Slice()
	if !values[0].IsSymbol() || values[0].String() != "label" || values[1] != values[2] {
		t.Fatal("quoted runtime captures lost data or object identity")
	}
	Apply(values[1], NewString("x"), NewInt(41))
	if Apply(values[2], NewString("x")).Int() != 41 || Apply(session, NewString("x")).Int() != 41 {
		t.Fatal("shared accessor did not route mutation to its owner")
	}
}

// A standalone embedding can serialize its own value without a storage import,
// registered URI resolver, export callback or cluster listener.
type standaloneSerializableValue struct {
	calls int
	fail  bool
}

func (*standaloneSerializableValue) ClusterObjectType() string { return "standalone-test-value" }
func (v *standaloneSerializableValue) Serialize(*SerializationContext) (Scmer, error) {
	v.calls++
	if v.fail {
		return NewNil(), fmt.Errorf("standalone serialization rejected")
	}
	return NewSlice([]Scmer{NewSymbol("quote"), NewSlice([]Scmer{NewString("portable"), NewInt(42)})}), nil
}

func TestProcedureWireStandaloneObjectOwnsSerialization(t *testing.T) {
	object := &standaloneSerializableValue{}
	var source bytes.Buffer
	Serialize(&source, NewAny(object), &Globalenv)
	value := Eval(Read(t.Name(), source.String(), true), &Globalenv)
	if !Equal(value, NewSlice([]Scmer{NewString("portable"), NewInt(42)})) || object.calls != 1 {
		t.Fatal("standalone serializer did not dispatch to its object's representation", source.String(), object.calls)
	}
	proc := Eval(NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), NewAny(object)}), &Globalenv)
	data, err := MarshalProcedure(proc)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored); !Equal(got, NewSlice([]Scmer{NewString("portable"), NewInt(42)})) {
		t.Fatal("procedure did not use object-owned reconstruction", got)
	}
	object.fail = true
	if _, err := MarshalProcedure(proc); err == nil || !strings.Contains(err.Error(), "standalone serialization rejected") {
		t.Fatal("object's serialization error was bypassed", err)
	}
}

func TestProcedureWireEmbeddingPreparesBeforeCompilation(t *testing.T) {
	proc := Eval(Read(t.Name(), `(lambda (x) (+ x 1))`, true), &Globalenv)
	data, err := MarshalProcedure(proc)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	restored, err := UnmarshalProcedure(data, ProcedureDecode{Prepare: func(expression Scmer) (Scmer, error) {
		calls++
		items := append([]Scmer(nil), expression.WithoutSourceInfo().Slice()...)
		items[2] = NewSlice([]Scmer{NewSymbol("list"), items[2], NewInt(9)})
		return NewSlice(items), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := Apply(restored, NewInt(6))
	if calls != 1 || !Equal(got, NewSlice([]Scmer{NewInt(7), NewInt(9)})) {
		t.Fatal("embedding preparation was not applied before compilation", calls, got)
	}
	if _, err := UnmarshalProcedure(data, ProcedureDecode{Prepare: func(Scmer) (Scmer, error) { return NewNil(), fmt.Errorf("embedding refused") }}); err == nil {
		t.Fatal("embedding preparation error was ignored")
	}
}

type eagerWireTestValue struct{}

func (*eagerWireTestValue) ClusterObjectType() string { return "eager-test-value" }
func (*eagerWireTestValue) Serialize(*SerializationContext) (Scmer, error) {
	return NewSlice([]Scmer{NewSymbol("wire_test_construct_capture_once")}), nil
}
func TestProcedureWireMaterializesCapturesBeforeAnyInvocation(t *testing.T) {
	constructions := 0
	Declare(&Globalenv, &Declaration{Name: "wire_test_construct_capture_once", Fn: func(...Scmer) Scmer {
		constructions++
		return NewSession()
	}, Type: &TypeDescriptor{Kind: "func", HasSideEffects: true, Return: &TypeDescriptor{Kind: "any"}}})
	object := NewAny(&eagerWireTestValue{})
	body := NewSlice([]Scmer{NewSymbol("if"), NewSymbol("take"), object, NewNil()})
	proc := Eval(NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("take")}), body}), &Globalenv)
	data, err := MarshalProcedure(proc)
	if err != nil {
		t.Fatal(err)
	}
	if constructions != 0 {
		t.Fatal("constructor executed on sending node")
	}
	received, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	// This is the empty-shard case: the callback has not run even once.
	if constructions != 1 {
		t.Fatal("capture was not materialized on import", constructions)
	}
	for range 10 {
		Apply(received, NewBool(false))
	}
	first := Apply(received, NewBool(true))
	if first != Apply(received, NewBool(true)) || constructions != 1 {
		t.Fatal("row execution constructed another peer object", constructions)
	}
}

func TestProcedureWireLocalSessionTextDoesNotRequireNetworkExport(t *testing.T) {
	session := NewSession()
	var source bytes.Buffer
	Serialize(&source, session, &Globalenv)
	if strings.Contains(source.String(), "serialized_value") || strings.Contains(source.String(), "cluster_object") {
		t.Fatal("network markers changed local callable identity", source.String())
	}
	proc := Eval(NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), session}), &Globalenv)
	if _, err := MarshalProcedure(proc); err == nil || !strings.Contains(err.Error(), "export context") {
		t.Fatal("local text printing silently permitted an unbound network session", err)
	}
}

func TestProcedureWireDictionaryConstructorMaterializesBeforeInvocation(t *testing.T) {
	dict := NewFastDictValue(128)
	for i := 0; i < 128; i++ {
		dict.Set(NewInt(int64(i)), NewInt(int64(i+1)), nil)
	}
	env := &Env{Vars: Vars{Symbol("captured"): NewFastDict(dict)}, Outer: &Globalenv}
	original := Eval(Read(t.Name(), `(lambda () captured)`, true), env)
	data, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	first := Apply(restored)
	second := Apply(restored)
	if !first.IsFastDict() || first.FastDict() != second.FastDict() {
		t.Fatal("dictionary reconstructed by callback execution")
	}
	if strings.Contains(SerializeToString(restored.Proc().Body, &Globalenv), "serialized_value") {
		t.Fatal("unmaterialized capture retained")
	}
}

func TestHandleClosureReturnsRawValuesAndReceiverReleasesOnce(t *testing.T) {
	receiver := NewResultReceiver()
	released := 0
	receiver.RetainHandleRelease(func() { released++ })
	value := NewSlice([]Scmer{NewString("raw"), NewInt(17)})
	handle := ClosureHandle(context.Background(), func(args ...Scmer) Scmer {
		if len(args) != 1 || args[0].Int() != 3 {
			t.Fatal("closure lost parameters")
		}
		return value
	})
	handle.Handle(NewSlice([]Scmer{NewSlice([]Scmer{NewInt(3)}), NewAny(receiver)}))
	if got := receiver.Wait(); !Equal(got, value) {
		t.Fatal("return channel wrapped its result", got)
	}
	receiver.Handle(NewInt(999))
	receiver.Close()
	if released != 1 || !Equal(receiver.Wait(), value) {
		t.Fatal("receiver reused its slot or result", released)
	}
}

func TestHandleClosureFireAndForgetAndFailure(t *testing.T) {
	calls := 0
	handle := ClosureHandle(context.Background(), func(args ...Scmer) Scmer { calls++; return NewInt(7) })
	handle.Handle(NewSlice([]Scmer{NewSlice(nil), NewNil()}))
	if calls != 1 {
		t.Fatal("fire-and-forget closure did not execute")
	}
	receiver := NewResultReceiver()
	ClosureHandle(context.Background(), func(...Scmer) Scmer { panic("closure failed") }).Handle(NewSlice([]Scmer{NewSlice(nil), NewAny(receiver)}))
	defer func() {
		if failure := recover(); fmt.Sprint(failure) != "closure failed" {
			t.Fatal("lost closure failure", failure)
		}
	}()
	receiver.Wait()
}

func TestResultReceiverCancellationReleasesSlot(t *testing.T) {
	receiver := NewResultReceiver()
	released := false
	receiver.RetainHandleRelease(func() { released = true })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer func() {
		if failure := recover(); failure != context.Canceled || !released {
			t.Fatal("cancelled receiver retained its slot", failure, released)
		}
	}()
	receiver.WaitContext(ctx)
}

// Context binding remains local; it adds no fields to handle messages.
type testContextHandle struct {
	ctx  context.Context
	call func(context.Context, Scmer)
}

func (handle *testContextHandle) Handle(value Scmer) { handle.call(handle.ctx, value) }
func (handle *testContextHandle) WithInvocation(_ Scmer, ctx context.Context) Handle {
	bound := *handle
	bound.ctx = ctx
	return &bound
}

//go:noinline
func capturedHandleTestFunction(value int64) func(...Scmer) Scmer {
	return func(...Scmer) Scmer { return NewInt(value) }
}
func TestNativeClosureDoesNotAliasBuiltinWithSameCode(t *testing.T) {
	Declare(&Globalenv, &Declaration{Name: "test_handle_same_code", Fn: capturedHandleTestFunction(7), Type: &TypeDescriptor{Kind: "func", Return: &TypeDescriptor{Kind: "int"}}})
	env := &Env{Vars: Vars{Symbol("captured"): NewFunc(capturedHandleTestFunction(19))}, Outer: &Globalenv}
	proc := Eval(Read(t.Name(), `(lambda () (captured))`, true), env)
	var exported Handle
	bindings := (&SerializationContext{}).WithHandleExport(func(handle Handle) (Scmer, error) {
		exported = handle
		return NewSlice([]Scmer{NewSymbol("cluster_handle"), NewInt(1)}), nil
	})
	data, err := MarshalProcedure(proc, bindings)
	if err != nil {
		t.Fatal(err)
	}
	if exported == nil {
		t.Fatal("captured closure was mistaken for the builtin")
	}
	restored, err := UnmarshalProcedure(data, ProcedureDecode{ResolveHandle: func(uint64) (Handle, error) { return exported, nil }})
	if err != nil || Apply(restored).Int() != 19 {
		t.Fatal("closure context was lost", err)
	}
}

func TestProcedureWireRegexpOperators(t *testing.T) {
	for _, test := range []struct{ source, want string }{
		{`(lambda (s) (regexp_replace s "([a-z]+)" "[$1]"))`, "[abc] 12"},
		{`(lambda (s) (regexp_replace s "[a-z]+" (lambda (word) (toUpper word))))`, "ABC 12"},
		{`(lambda (s) (regexp_test s "^[a-z]+"))`, "true"},
		{`(lambda (s) (match s (regex "([a-z]+)" _ word) word _ ""))`, "abc"},
		{`(lambda (s) (regexp_matches s "[a-z]+"))`, "(abc)"},
	} {
		for _, optimize := range []bool{false, true} {
			expression := Read(t.Name(), test.source, true)
			if optimize {
				expression = Optimize(expression, &Globalenv, nil)
			}
			original := Eval(expression, &Globalenv)
			data, err := MarshalProcedure(original)
			if err != nil {
				t.Fatalf("%s optimize=%v: %v", test.source, optimize, err)
			}
			if strings.Contains(string(data), "compiled_regex") || strings.Contains(string(data), "jit-constant-regexp") {
				t.Fatalf("optimized implementation leaked onto wire: %s", data)
			}
			restored, err := UnmarshalProcedure(data)
			if err != nil {
				t.Fatal(err)
			}
			got := Apply(restored, NewString("abc 12"))
			if String(got) != test.want {
				t.Fatalf("%s: got %s, want %s", test.source, String(got), test.want)
			}
			if !strings.Contains(test.source, "(match ") && !strings.Contains(test.source, "regexp_matches") && !Apply(restored, NewNil()).IsNil() {
				t.Fatal("regex operator lost NULL propagation")
			}
		}
	}
}

func TestProcedureWireMatchBranchBindings(t *testing.T) {
	for _, optimize := range []bool{false, true} {
		env := &Env{Vars: Vars{Symbol("head"): NewInt(99), Symbol("bonus"): NewInt(4)}, Outer: &Globalenv}
		expression := Read(t.Name(), `(lambda (row) (match row (cons head tail) (+ head (count tail) bonus) _ bonus))`, true)
		if optimize {
			expression = Optimize(expression, env, nil)
		}
		data, err := MarshalProcedure(Eval(expression, env))
		if err != nil {
			t.Fatalf("optimize=%v: %v", optimize, err)
		}
		restored, err := UnmarshalProcedure(data)
		if err != nil {
			t.Fatal(err)
		}
		if got := Apply(restored, NewSlice([]Scmer{NewInt(7), NewInt(1)})); got.Int() != 12 {
			t.Fatalf("branch capture shadowing: %v", got)
		}
		if got := Apply(restored, NewNil()); got.Int() != 4 {
			t.Fatalf("fallback: %v", got)
		}
	}
	for _, source := range []string{
		`(lambda (row) (match row (cons head tail) head _ missing_wire_binding))`,
		`(lambda (row) (match row (eval missing_wire_binding) true _ false))`,
		`(lambda (row) (begin (match row (cons head tail) head _ 0) tail))`,
	} {
		if _, err := MarshalProcedure(Eval(Read(t.Name(), source, true), &Globalenv)); err == nil {
			t.Fatalf("accepted unbound lexical read: %s", source)
		}
	}
}

func TestProcedureWireClosesCaptureUsedByNestedLambda(t *testing.T) {
	source := `(lambda (key) (lambda (acc row)
		((lambda (a b) (list a b)) acc
			((lambda (nested) (+ key row nested)) 3))))`
	factory := Eval(Optimize(Read(t.Name(), source, true), &Globalenv, nil), &Globalenv)
	callback := Apply(factory, NewInt(7))
	want := NewSlice([]Scmer{NewNil(), NewInt(12)})
	if got := Apply(callback, NewNil(), NewInt(2)); !Equal(got, want) {
		t.Fatalf("source: %s", String(got))
	}
	data, err := MarshalProcedure(callback)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored, NewNil(), NewInt(2)); !Equal(got, want) {
		t.Fatalf("restored: %s, wire=%s", String(got), data)
	}
}

func TestProcedureWireKeepsInvocationScopesWhileClosingNestedCaptures(t *testing.T) {
	for _, test := range []struct {
		name, source string
		want         int64
	}{
		{"begin", `(lambda (external) (lambda (row) (begin (set local 2) (lambda (other) (+ external row local other)))))`, 14},
		{"match", `(lambda (external) (lambda (row) (match (list row) (cons item _) (lambda (other) (+ external item other)) nil)))`, 12},
		{"pattern-eval", `(lambda (external) (lambda (row) (lambda (other) (match external (eval external) (+ external row other) _ 0))))`, 12},
		{"shadow", `(lambda (external) (lambda (row) (lambda (external) (+ row external))))`, 5},
	} {
		for _, optimized := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/optimized=%v", test.name, optimized), func(t *testing.T) {
				expression := Read(t.Name(), test.source, true)
				if optimized {
					expression = Optimize(expression, &Globalenv, nil)
				}
				callback := Apply(Eval(expression, &Globalenv), NewInt(7))
				if got := Apply(Apply(callback, NewInt(3)), NewInt(2)); got.Int() != test.want {
					t.Fatalf("source: %s", String(got))
				}
				data, err := MarshalProcedure(callback)
				if err != nil {
					t.Fatal(err)
				}
				restored, err := UnmarshalProcedure(data)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range []int64{3, 9} {
					if got := Apply(Apply(restored, NewInt(row)), NewInt(2)); got.Int() != test.want+row-3 {
						t.Fatalf("row %d: got %s, wire=%s", row, String(got), data)
					}
				}
			})
		}
	}
}

func TestClosedProcedurePreservesNestedLambdaBindingProofs(t *testing.T) {
	source := `(lambda (external) (lambda (row)
		(list ((lambda (value) (+ value row)) external)
			(lambda (other) (+ other external)))))`
	factory := Eval(Optimize(Read(t.Name(), source, true), &Globalenv, nil), &Globalenv)
	closed := CloseProcedure(Apply(factory, NewInt(7)))
	checked := 0
	var visit func(Scmer)
	visit = func(value Scmer) {
		value = value.WithoutSourceInfo()
		if !value.IsSlice() {
			return
		}
		items := value.Slice()
		if len(items) == 0 || items[0].SymbolEquals("quote") {
			return
		}
		if items[0].SymbolEquals("lambda") && len(items) >= 4 && ToInt(items[3]) > 0 {
			if len(items) != 5 {
				t.Fatalf("closed lambda lost prepared binding proof: %s", String(value))
			}
			proof, ok := items[4].Any().(lambdaBindingProof)
			if !ok || proof.body != items[2] || proof.params != items[1].WithoutSourceInfo() {
				t.Fatal("closed lambda retained a stale binding proof")
			}
			checked++
		}
		for _, item := range items {
			visit(item)
		}
	}
	visit(closed.Proc().Body)
	if checked < 2 {
		t.Fatalf("checked %d nested lambda proofs, want both unchanged and closed captures", checked)
	}
	result := Apply(closed, NewInt(3)).Slice()
	if result[0].Int() != 10 || Apply(result[1], NewInt(2)).Int() != 9 {
		t.Fatal("closed lambda values changed")
	}
}

func TestClosedProcedureKeepsUnchangedMatchBody(t *testing.T) {
	for _, optimized := range []bool{false, true} {
		t.Run(fmt.Sprintf("optimized=%v", optimized), func(t *testing.T) {
			env := &Env{Vars: make(Vars), Outer: &Globalenv}
			expression := Read(t.Name(), `(lambda (row) (match row (cons head tail) head _ 0))`, true)
			if optimized {
				expression = Optimize(expression, env, nil)
			}
			original := Eval(expression, env)
			closed := CloseProcedure(original)
			if closed.Proc().Body != original.Proc().Body {
				t.Fatal("closing an unchanged match discarded AST identity and binding proofs")
			}
			if got := Apply(closed, NewSlice([]Scmer{NewInt(7)})); got.Int() != 7 {
				t.Fatalf("closed match returned %s", String(got))
			}
		})
	}
}

type outputPipelineOwner struct{ finish func() }

func (owner *outputPipelineOwner) RetainQueryWork(finish func()) bool {
	owner.finish = finish
	return true
}

func TestOutputHandlesPipelineBeforeAcknowledgement(t *testing.T) {
	owner := &outputPipelineOwner{}
	deliveries := make(chan Scmer, 4)
	result := NewBool(true)
	callback := &clusterCallback{batchResult: &result, endpoint: HandleFunc(func(value Scmer) { deliveries <- value })}
	output, err := callback.bindOutput(context.Background(), owner)
	if err != nil {
		t.Fatal(err)
	}
	producer := make(chan struct{})
	go func() {
		defer close(producer)
		for i := 0; i < 256; i++ {
			Apply(output, NewInt(int64(i)))
		}
	}()
	var replies []Handle
	for i := 0; i < 4; i++ {
		select {
		case value := <-deliveries:
			if len(value.Slice()[0].Slice()[0].Slice()) != 64 {
				t.Fatal("incomplete batch")
			}
			replies = append(replies, value.Slice()[1].Any().(Handle))
		case <-time.After(time.Second):
			t.Fatal("sender waited for a previous callback")
		}
	}
	select {
	case <-producer:
	case <-time.After(time.Second):
		t.Fatal("four admitted batches blocked producer")
	}
	joined := make(chan struct{})
	go func() { defer close(joined); owner.finish() }()
	select {
	case <-joined:
		t.Fatal("cleanup omitted pending callbacks")
	case <-time.After(10 * time.Millisecond):
	}
	for _, reply := range replies {
		reply.Handle(NewNil())
	}
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("return handles did not wake cleanup")
	}
}

func TestForwardedClosurePublishesAndJoinsOneShotReply(t *testing.T) {
	owner := &outputPipelineOwner{}
	upstream := make(chan Scmer, 1)
	callback := &clusterCallback{ctx: context.Background(), endpoint: HandleFunc(func(value Scmer) { upstream <- value })}
	handle, err := callback.forwardClosure(&SerializationContext{Invocation: NewAny(owner)})
	if err != nil {
		t.Fatal(err)
	}
	reply := NewResultReceiver()
	published := make(chan struct{})
	go func() {
		defer close(published)
		handle.Handle(NewSlice([]Scmer{NewSlice([]Scmer{NewInt(3)}), NewAny(reply)}))
	}()
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("forwarder waited for upstream callback")
	}
	value := <-upstream
	if value.Slice()[1].Any() == reply {
		t.Fatal("forwarder re-exported the consumer receiver")
	}
	joined := make(chan struct{})
	go func() { defer close(joined); owner.finish() }()
	select {
	case <-joined:
		t.Fatal("forwarder released owner before upstream reply")
	case <-time.After(10 * time.Millisecond):
	}
	value.Slice()[1].Any().(Handle).Handle(NewInt(7))
	if reply.Wait().Int() != 7 {
		t.Fatal("forwarder changed raw result")
	}
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("forwarder did not join completed reply")
	}
}

type procedureFactoryMarker struct {
	value   int
	padding [128]byte
}

//go:noinline
func collectableLambdaContext(t *testing.T, literal bool) (*lambdaPlan, weak.Pointer[procedureFactoryMarker]) {
	marker := &procedureFactoryMarker{value: 17}
	var source Scmer
	if literal {
		source = NewProcStruct(Proc{Params: NewSlice(nil), Body: NewAny(marker), En: &Globalenv})
	} else {
		source = Eval(Read(t.Name(), `(lambda () marker)`, false), &Env{Vars: Vars{Symbol("marker"): NewAny(marker)}, Outer: &Globalenv})
	}
	plan := procedureLambdaPlan(source.Proc())
	bound := LambdaRebind(source, NewAny(marker))
	if Apply(bound).Any().(*procedureFactoryMarker).value != 17 {
		t.Fatal("context changed")
	}
	return plan, weak.Make(marker)
}
func TestLambdaPlanDoesNotRetainInvocation(t *testing.T) {
	for _, literal := range []bool{false, true} {
		t.Run(fmt.Sprint(literal), func(t *testing.T) {
			plan, marker := collectableLambdaContext(t, literal)
			deadline := time.Now().Add(3 * time.Second)
			for marker.Value() != nil && time.Now().Before(deadline) {
				runtime.GC()
				time.Sleep(time.Millisecond)
			}
			if marker.Value() != nil {
				t.Fatal("code plan retained an invocation capture")
			}
			runtime.KeepAlive(plan)
		})
	}
}

func TestOutputAndForwardedRepliesSurviveGCWhileWorkIsPending(t *testing.T) {
	for _, forwarded := range []bool{false, true} {
		t.Run(fmt.Sprint(forwarded), func(t *testing.T) {
			owner := &outputPipelineOwner{}
			var pending weak.Pointer[ResultReceiver]
			result := NewBool(true)
			callback := &clusterCallback{ctx: context.Background(), batchResult: &result, endpoint: HandleFunc(func(value Scmer) {
				pending = weak.Make(value.Slice()[1].Any().(*ResultReceiver))
			})}
			if forwarded {
				handle, err := callback.forwardClosure(&SerializationContext{Invocation: NewAny(owner)})
				if err != nil {
					t.Fatal(err)
				}
				handle.Handle(NewSlice([]Scmer{NewSlice(nil), NewNil()}))
			} else {
				output, err := callback.bindOutput(context.Background(), owner)
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 64; i++ {
					Apply(output, NewInt(int64(i)))
				}
			}
			runtime.GC()
			receiver := pending.Value()
			if receiver == nil {
				t.Fatal("GC retired a return channel still needed by its invocation")
			}
			receiver.Handle(NewNil())
			owner.finish()
			runtime.KeepAlive(owner)
		})
	}
}

func TestClusterRequestBinaryFixedFields(t *testing.T) {
	payload, err := EncodeClusterRequest(ClusterRequest{Method: "ack", Arguments: []Scmer{NewInt(64), NewInt(128)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) != 17 || payload[0] != 6 || payload[8] != 64 || payload[16] != 128 {
		t.Fatalf("ACK contains more than its operation and two binary integers: %x", payload)
	}
	decoded, err := DecodeClusterRequest(payload, ProcedureDecode{})
	if err != nil || decoded.Method != "ack" || decoded.Arguments[0].Int() != 64 || decoded.Arguments[1].Int() != 128 {
		t.Fatal(decoded, err)
	}
	for _, malformed := range [][]byte{nil, {0}, {255}, payload[:16], append(append([]byte{}, payload...), 0), {8}, {8, 0, 4, 'x'}} {
		if _, err := DecodeClusterRequest(malformed, ProcedureDecode{}); err == nil {
			t.Fatalf("accepted malformed payload %x", malformed)
		}
	}
	if _, err := DecodeClusterRequest(append([]byte{2}, []byte("'(1) '(2)")...), ProcedureDecode{}); err == nil {
		t.Fatal("accepted multiple dynamic tail values")
	}
	request := ClusterRequest{Method: "rollback-savepoint", Arguments: []Scmer{NewString("private-capability"), NewSlice([]Scmer{NewInt(42), NewString("dynamic")})}}
	payload, err = EncodeClusterRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload[3:3+len("private-capability")], []byte("private-capability")) {
		t.Fatal("capability was serialized as Scheme")
	}
	decoded, err = DecodeClusterRequest(payload, ProcedureDecode{})
	if err != nil || !Equal(NewSlice(decoded.Arguments), NewSlice(request.Arguments)) {
		t.Fatal(decoded, err)
	}
}

func TestClusterRequestJITsProcedureArgument(t *testing.T) {
	procedure := Eval(Optimize(Read(t.Name(), "(lambda (x) (+ x 1))", false), &Globalenv, nil), &Globalenv)
	payload, err := EncodeClusterRequest(ClusterRequest{Method: "call", Arguments: []Scmer{procedure}})
	if err != nil {
		t.Fatal(err)
	}
	request, err := DecodeClusterRequest(payload, ProcedureDecode{})
	if err != nil || len(request.Arguments) != 1 {
		t.Fatal(request, err)
	}
	fn := request.Arguments[0]

	if jitEnabled {
		entry := fn.Proc().compiled()
		if entry == nil || entry.CodePtr == nil {
			t.Fatal("decoded procedure argument was not JITted")
		}
	}
	if got := Apply(fn, NewInt(41)); got.Int() != 42 {
		t.Fatalf("result=%v tag=%d payload=%s source=%s", got, fn.GetTag(), payload, String(procedure))
	}
}

// Native read inputs need local lazy code, not an owner callback for every row.
// This role is explicit; ordinary native output callback transport is unchanged.
func TestLocalComputationAcceptsSchemeAndDeclaredNativeRecipe(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			env := &Env{Vars: Vars{Symbol("offset"): NewInt(7)}, Outer: &Globalenv}
			source := `(lambda (value) (+ value offset))`
			if native {
				env.Vars[Symbol("add")] = Globalenv.Vars[Symbol("+")]
				source = `(lambda (value) (add value offset))`
			}
			input := Eval(Read(t.Name(), source, true), env)
			encoded, err := MarshalProcedure(input, new(SerializationContext).LocalComputation())
			if err != nil || bytes.Contains(encoded, []byte("remote_closure")) {
				t.Fatal("local recipe introduced an owner callback", string(encoded), err)
			}
			output, err := UnmarshalProcedure(encoded)
			if err != nil || Apply(output, NewInt(4)).Int() != 11 {
				t.Fatal("local recipe changed its captured value", err)
			}
		})
	}
	input := Collate(NewString("utf8mb4"), NewBool(false))
	encoded, err := MarshalProcedure(input, new(SerializationContext).LocalComputation())
	if err != nil || bytes.Contains(encoded, []byte("remote_closure")) {
		t.Fatal("native relation lost its local constructor", string(encoded), err)
	}
	output, err := UnmarshalProcedure(encoded)
	if err != nil || !ToBool(Apply(output, NewString("a"), NewString("b"))) {
		t.Fatal("native relation changed its ordering", err)
	}
}

func TestLocalComputationRejectsOpaqueCaptureWithoutPublishingOrCallingIt(t *testing.T) {
	calls, grants := 0, 0
	opaque := NewFunc(func(values ...Scmer) Scmer { calls++; return values[0] })
	bindings := &SerializationContext{ExportHandle: func(Handle) (Scmer, error) {
		grants++
		return NewSlice([]Scmer{NewSymbol("quote"), NewString("test-only-handle")}), nil
	}}
	for _, source := range []string{
		`(lambda (value) (opaque value))`,
		`(lambda () (list opaque))`,
		`(lambda () (quote (literal)))`,
	} {
		env := &Env{Vars: Vars{Symbol("opaque"): opaque}, Outer: &Globalenv}
		input := Eval(Read(t.Name(), source, true), env)
		// The independent quoted literal is portable and must remain data.
		_, err := MarshalProcedure(input, bindings.LocalComputation())
		if strings.Contains(source, "opaque") != (err != nil) {
			t.Fatal("local computation conflated literal data and opaque code", source, err)
		}
	}
	if calls != 0 || grants != 0 {
		t.Fatal("admission executed or published an opaque callable", calls, grants)
	}
	// The same ordinary envelope keeps its established owner callback. The
	// strict read-input role must not change unrelated distributed sinks.
	input := Eval(Read(t.Name(), `(lambda (value) (opaque value))`, true),
		&Env{Vars: Vars{Symbol("opaque"): opaque}, Outer: &Globalenv})
	encoded, err := MarshalProcedure(input, bindings)
	if err != nil || !bytes.Contains(encoded, []byte("remote_closure")) || calls != 0 || grants == 0 {
		t.Fatal("ordinary callback serialization changed", string(encoded), err, calls, grants)
	}
}

func TestLocalComputationDoesNotReuseAnOwnerCallbackFromPeerCode(t *testing.T) {
	grants := 0
	sender, _, _ := valuePeerPair(t)
	bindings := (&SerializationContext{ExportHandle: func(Handle) (Scmer, error) {
		grants++
		return NewSlice([]Scmer{NewSymbol("quote"), NewString("test-only-handle")}), nil
	}}).WithPeer(sender)
	defer bindings.Queued()
	input := Eval(Read(t.Name(), `(lambda (value) (opaque value))`, true),
		&Env{Vars: Vars{Symbol("opaque"): NewFunc(func(values ...Scmer) Scmer { return values[0] })}, Outer: &Globalenv})
	if _, err := MarshalProcedure(input, bindings); err != nil {
		t.Fatal("ordinary peer recipe setup failed", err)
	}
	before := grants
	if _, err := MarshalProcedure(input, bindings.LocalComputation()); err == nil || !strings.Contains(err.Error(), "local callable recipe") {
		t.Fatal("an ordinary peer callback bypassed actual local recipe admission", err)
	}
	if grants != before {
		t.Fatal("rejected local recipe published another callback")
	}
}

func TestLocalComputationRoleSurvivesEveryContextDerivation(t *testing.T) {
	invocation := NewString("original-native-invocation")
	var grants int
	export := func(Handle) (Scmer, error) { grants++; return NewNil(), nil }
	root := &SerializationContext{Invocation: invocation, ExportHandle: export}
	base := root.LocalComputation()
	peer, _, _ := valuePeerPair(t)
	objectExport := func(*SerializationContext, ClusterObject, Scmer) (ClusterReference, error) {
		t.Fatal("opaque admission published an object")
		return ClusterReference{}, nil
	}
	contexts := []*SerializationContext{
		base,
		base.WithExport(objectExport),
		base.WithHandleExport(export),
		base.WithPeer(peer),
		base.WithPeer(peer).WithHandleExport(export).WithExport(objectExport),
		base.WithExport(objectExport).WithHandleExport(export).WithPeer(peer),
	}
	input := Eval(Read(t.Name(), `(lambda (value) (opaque value))`, true),
		&Env{Vars: Vars{Symbol("opaque"): NewFunc(func(values ...Scmer) Scmer { return values[0] })}, Outer: &Globalenv})
	for _, bindings := range contexts {
		if !bindings.localComputation || bindings.InvocationScope() != invocation {
			t.Fatal("context derivation lost the native admission role or original scope")
		}
		if _, err := MarshalProcedure(input, bindings); err == nil || !strings.Contains(err.Error(), "local callable recipe") {
			t.Fatal("derived context bypassed actual local recipe admission", err)
		}
		bindings.Queued()
	}
	if grants != 0 || root.localComputation {
		t.Fatal("strict derivation published a callback or changed its ordinary parent")
	}
}

type testLocalRecipeWithCapture struct{ capture Scmer }

func (*testLocalRecipeWithCapture) ClusterObjectType() string { return "test-local-recipe" }
func (*testLocalRecipeWithCapture) LocalCallableRecipe() bool { return true }
func (recipe *testLocalRecipeWithCapture) Serialize(*SerializationContext) (Scmer, error) {
	return NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("value")}),
		NewSlice([]Scmer{recipe.capture, NewSymbol("value")})}), nil
}

func TestLocalComputationChecksNestedNativeConstructorCaptures(t *testing.T) {
	kind := RegisterCallableType(&TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{{Kind: "any"}}, Return: &TypeDescriptor{Kind: "any"}})
	for _, opaque := range []bool{false, true} {
		capture := Globalenv.Vars[Symbol("+")]
		if opaque {
			capture = NewFunc(func(values ...Scmer) Scmer { return values[0] })
		}
		recipe := &testLocalRecipeWithCapture{capture: capture}
		value := NewClusterFunc(func(values ...Scmer) Scmer { return Apply(capture, values...) }, recipe, kind)
		grants := 0
		bindings := (&SerializationContext{}).WithHandleExport(func(Handle) (Scmer, error) {
			grants++
			return NewNil(), nil
		}).LocalComputation()
		encoded, err := MarshalProcedure(value, bindings)
		if opaque {
			if err == nil || grants != 0 {
				t.Fatal("outer native marker admitted its opaque nested capture", err, grants)
			}
		} else {
			decoded, err := UnmarshalProcedure(encoded)
			if err != nil || Apply(decoded, NewInt(9)).Int() != 9 || grants != 0 {
				t.Fatal("native constructor changed its local nested recipe", err, grants)
			}
		}
	}
}

type testLocalInputObjectView struct{ value Scmer }

func (*testLocalInputObjectView) ClusterObjectType() string { return "test-local-input-view" }
func (object *testLocalInputObjectView) Serialize(bindings *SerializationContext) (Scmer, error) {
	return bindings.ReferenceExpression(object)
}
func (object *testLocalInputObjectView) ClusterView(context.Context) (Scmer, error) {
	return object.value, nil
}

func TestLocalComputationPassesItsActualEnvelopeToNestedViewExporter(t *testing.T) {
	grants, ordinary, local := 0, 0, 0
	object := &testLocalInputObjectView{value: NewFunc(func(values ...Scmer) Scmer { return values[0] })}
	root := &SerializationContext{ExportHandle: func(Handle) (Scmer, error) {
		grants++
		return NewSlice([]Scmer{NewSymbol("quote"), NewString("test-only-handle")}), nil
	}}
	// The exporter receives the envelope explicitly. Capturing root here would
	// otherwise let a warmed normal view bypass the strict child role.
	bindings := root.WithExport(func(envelope *SerializationContext, input ClusterObject, view Scmer) (ClusterReference, error) {
		if envelope.localComputation {
			local++
		} else {
			ordinary++
		}
		var encoded bytes.Buffer
		Serialize(&encoded, view, &Globalenv, envelope)
		return ClusterReference{URI: "http://owner/input", Owner: "owner", Incarnation: "boot", Token: "one", Type: input.ClusterObjectType(), View: encoded.Bytes()}, nil
	})
	var normal bytes.Buffer
	Serialize(&normal, NewAny(object), &Globalenv, bindings)
	if ordinary != 1 || grants != 1 || !bytes.Contains(normal.Bytes(), []byte("remote_closure")) {
		// View bytes are quoted inside the reference expression, but the marker
		// still has to be present in this explicit, uncompressed test envelope.
		t.Fatal("ordinary nested view setup did not publish its callback", ordinary, grants)
	}
	before := grants
	var failure any
	func() {
		defer func() { failure = recover() }()
		var encoded bytes.Buffer
		Serialize(&encoded, NewAny(object), &Globalenv, bindings.LocalComputation())
	}()
	if failure == nil || local != 1 || grants != before {
		t.Fatal("a warmed normal root view bypassed local admission", failure, local, grants)
	}
}

// Body literals are lifted into actual lambda_rebind contexts by the existing
// capture owner too. A warm ordinary factory must not hide either spelling.
func TestLocalComputationChecksWarmedBodyLiteralCaptures(t *testing.T) {
	for _, quoted := range []bool{false, true} {
		t.Run(fmt.Sprint("quoted=", quoted), func(t *testing.T) {
			calls, grants := 0, 0
			opaque := NewFunc(func(values ...Scmer) Scmer { calls++; return NewNil() })
			body := NewSlice([]Scmer{opaque, NewSymbol("value")})
			if quoted {
				literal := make([]Scmer, 129)
				for i := 0; i < len(literal)-1; i++ {
					literal[i] = NewInt(int64(i))
				}
				literal[len(literal)-1] = opaque
				body = NewSlice([]Scmer{NewSymbol("quote"), NewSlice(literal)})
			}
			input := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("value")}), Body: body, En: &Globalenv})
			sender, _, _ := valuePeerPair(t)
			bindings := (&SerializationContext{ExportHandle: func(Handle) (Scmer, error) {
				grants++
				return NewSlice([]Scmer{NewSymbol("quote"), NewString("test-only-body-handle")}), nil
			}}).WithPeer(sender)
			defer bindings.Queued()
			if _, err := MarshalProcedure(input, bindings); err != nil || grants == 0 || calls != 0 {
				t.Fatal("ordinary body literal did not retain callback semantics", err, grants, calls)
			}
			before := grants
			for attempt := 0; attempt < 2; attempt++ {
				if _, err := MarshalProcedure(input, bindings.LocalComputation()); err == nil || !strings.Contains(err.Error(), "local callable recipe") {
					t.Fatal("warmed body literal bypassed actual capture admission", err)
				}
			}
			if grants != before || calls != 0 {
				t.Fatal("strict body literal published or evaluated opaque code", grants, before, calls)
			}
		})
	}
}

func TestLocalNativeListKeepsCanonicalPlanText(t *testing.T) {
	expression := NewSlice([]Scmer{NewFunc(List)})
	if got := SerializeToString(expression, &Globalenv); got != "'()" {
		t.Fatalf("actual native empty list changed canonical local text: %s", got)
	}
}

func TestProcedureWireNativeListIgnoresFormalNamesake(t *testing.T) {
	native := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("list")}),
		Body: NewSlice([]Scmer{NewFunc(List), NewInt(1), NewInt(2)}), En: &Globalenv})
	data, err := MarshalProcedure(native)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	var observed Scmer
	actual := NewFunc(func(args ...Scmer) Scmer {
		calls++
		observed = NewSlice(append([]Scmer(nil), args...))
		return NewSlice([]Scmer{NewString("callback")})
	})
	want := NewSlice([]Scmer{NewInt(1), NewInt(2)})
	first := Apply(restored, actual)
	_ = Apply(restored, NewBool(false))
	if !Equal(first, want) || calls != 0 {
		t.Fatalf("native list used user namesake: %s calls=%d", String(first), calls)
	}
	// An actual source/formal call still invokes the value supplied by its caller.
	dynamic := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("list")}),
		Body: NewSlice([]Scmer{NewSymbol("list"), NewInt(1), NewInt(2)}), En: &Globalenv})
	data, err = MarshalProcedure(dynamic)
	if err != nil {
		t.Fatal(err)
	}
	restored, err = UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored, actual); !Equal(got, NewSlice([]Scmer{NewString("callback")})) || calls != 1 || !Equal(observed, want) {
		t.Fatalf("source list stopped using actual formal: %s calls=%d", String(got), calls)
	}
}

func TestProcedureWireQuoteDataImportsBeforeNamesakeFormals(t *testing.T) {
	// Fake constructor and error spellings are inert payload, not decoder work.
	payload := NewSlice([]Scmer{NewSymbol("serialized_value"), NewInt(7),
		NewSlice([]Scmer{NewSymbol("error"), NewString("must remain inert")})})
	params := NewSlice([]Scmer{NewSymbol("list"), NewSymbol("quote"), NewSymbol("serialized_value")})
	original := NewProcStruct(Proc{Params: params,
		Body: NewSlice([]Scmer{compilerSpecialForm("quote"), payload}), En: &Globalenv})
	data, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	first := Apply(restored, NewBool(false), NewBool(false), NewBool(false))
	second := Apply(restored, NewInt(1), NewInt(2), NewInt(3))
	if !Equal(first, payload) || first != second {
		t.Fatalf("quoted data changed or was reconstructed per row: %s / %s", String(first), String(second))
	}
}

func TestProcedureWireNativeOuterKeepsCapturedFrame(t *testing.T) {
	// Native outer addresses the outer lambda's slot0; it is not its formal callable.
	inner := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice([]Scmer{NewSymbol("item")}),
		NewSlice([]Scmer{NewFunc(List), NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(0)}), NewNthLocalVar(0)}), NewInt(1)})
	original := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("outer")}), Body: inner, NumVars: 1, En: &Globalenv})
	data, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(data)
	if err != nil {
		t.Fatal(err)
	}
	captured := Apply(restored, NewBool(false))
	got := Apply(captured, NewInt(5))
	if !Equal(got, NewSlice([]Scmer{NewBool(false), NewInt(5)})) {
		t.Fatalf("native outer read namesake instead of captured frame: %s", String(got))
	}
}

func TestProcedureWireNativeLambdaIgnoresFormalNamesake(t *testing.T) {
	params := NewSlice([]Scmer{NewSymbol("value")})
	body := NewSlice([]Scmer{NewFunc(List), NewNthLocalVar(0), NewInt(7)})
	for name, nested := range map[string]Scmer{
		"native-lambda-AST":      NewSlice([]Scmer{compilerSpecialForm("lambda"), params, body, NewInt(1)}),
		"actual-procedure-value": NewProcStruct(Proc{Params: params, Body: body, NumVars: 1, En: &Globalenv}),
	} {
		t.Run(name, func(t *testing.T) {
			original := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("lambda")}), Body: nested, En: &Globalenv})
			encoded, err := MarshalProcedure(original)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := UnmarshalProcedure(encoded)
			if err != nil {
				t.Fatal(err)
			}
			callable := Apply(restored, NewBool(false))
			if got := Apply(callable, NewInt(5)); !Equal(got, NewSlice([]Scmer{NewInt(5), NewInt(7)})) {
				t.Fatal("native lambda/procedure constructor used formal namesake", got)
			}
			second := Apply(restored, NewBool(true))
			if name == "actual-procedure-value" && callable != second {
				t.Fatal("actual procedure capture was reconstructed per invocation")
			}
			if got := Apply(second, NewInt(6)); !Equal(got, NewSlice([]Scmer{NewInt(6), NewInt(7)})) {
				t.Fatal("second invocation changed native lambda/procedure result", got)
			}
		})
	}
}

func TestProcedureWireSourceLambdaStillCallsFormal(t *testing.T) {
	original := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("lambda")}),
		Body: NewSlice([]Scmer{NewSymbol("lambda"), NewInt(1), NewInt(2)}), En: &Globalenv})
	encoded, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(encoded)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	var observed Scmer
	callback := NewFunc(func(args ...Scmer) Scmer {
		calls++
		observed = NewSlice(append([]Scmer(nil), args...))
		return NewInt(9)
	})
	if got := Apply(restored, callback); !Equal(got, NewInt(9)) || calls != 1 || !Equal(observed, NewSlice([]Scmer{NewInt(1), NewInt(2)})) {
		t.Fatal("source lambda stopped calling its actual formal value", got, calls, observed)
	}
}

func TestProcedureWireNativeIfIgnoresFormalNamesake(t *testing.T) {
	original := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("if")}), Body: NewSlice([]Scmer{
		compilerSpecialForm("if"), NewBool(false),
		NewSlice([]Scmer{NewSymbol("error"), NewString("unselected branch must stay lazy")}),
		NewSlice([]Scmer{NewFunc(List), NewInt(3), NewInt(4)}),
	}), En: &Globalenv})
	encoded, err := MarshalProcedure(original)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := UnmarshalProcedure(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored, NewBool(false)); !Equal(got, NewSlice([]Scmer{NewInt(3), NewInt(4)})) {
		t.Fatal("native if used formal namesake or evaluated the unselected error", got)
	}
}

func TestProcedureWirePreparesRootAndSharesNestedCallable(t *testing.T) {
	nested := Eval(Read(t.Name(), "(lambda (x) (+ x 1))", false), &Globalenv)
	root := NewProcStruct(Proc{
		Params: NewSlice(nil),
		Body:   NewSlice([]Scmer{NewFunc(List), nested, nested}),
		En:     &Globalenv,
	})
	wire, err := MarshalProcedure(root)
	if err != nil {
		t.Fatal(err)
	}
	prepared := 0
	restored, err := UnmarshalProcedure(wire, ProcedureDecode{Prepare: func(expr Scmer) (Scmer, error) {
		prepared++
		items, ok := scmerSlice(expr)
		if !ok || len(items) != 3 || !scmerIsSymbol(items[0], "lambda") {
			return NewNil(), fmt.Errorf("expected a standalone lambda for preparation")
		}
		return expr, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	values, ok := scmerSlice(Apply(restored))
	if prepared != 1 || !ok || len(values) != 2 || !values[0].IsProc() || !values[1].IsProc() ||
		values[0].Proc() != values[1].Proc() {
		t.Fatalf("prepared %d times, expected one shared nested procedure", prepared)
	}
	if got := Apply(values[1], NewInt(6)); !got.IsInt() || got.Int() != 7 {
		t.Fatalf("nested invocation returned %v", got)
	}
}

func TestProcedureWireValidatesCapturedSyntaxBeforeImport(t *testing.T) {
	wire := func(body string) []byte {
		return append([]byte{procedureWireVersion}, "(lambda (lambda) "+body+")"...)
	}
	// The second lambda uses the same native syntax as the first, even
	// when there is a formal with that name in the receiving frame.
	body := "(list ((serialized_value 1 lambda) (x) x) ((serialized_value 1 nil) (y) y))"
	decoded, err := UnmarshalProcedure(wire(body))
	if err != nil {
		t.Fatal(err)
	}
	values := Apply(decoded, NewBool(false)).Slice()
	if len(values) != 2 || Apply(values[0], NewInt(8)).Int() != 8 || Apply(values[1], NewInt(11)).Int() != 11 {
		t.Fatal("nested syntax did not bind each invocation independently")
	}

	for _, invalid := range []string{
		"(lambda unbound_wire_value 9)",
		"((serialized_value 1 lambda) (quote) (quote unbound_wire_value))",
		"((serialized_value 1 lambda) (x) (+ x unbound_wire_value))",
		"(list ((serialized_value 1 lambda) (x) x) ((serialized_value 1 nil) (y) x))",
		"((serialized_value 1 match) nil (cons first rest) first _ rest)",
		"((serialized_value 1 match) nil (eval missing_wire_read) true _ false)",
		"(list ((serialized_value 1 nil) (forward_param) forward_param) (serialized_value 1 lambda))",
		"(serialized_value 1 (serialized_value 1 nil))",
		"(list (cluster_handle 2) ((serialized_value 1 lambda) (x) missing_wire_read))",
	} {
		called := false
		_, err := UnmarshalProcedure(wire(invalid), ProcedureDecode{
			Prepare: func(expr Scmer) (Scmer, error) {
				called = true
				return expr, nil
			},
		})
		if err == nil || called {
			t.Fatalf("invalid binding reached preparation: %s (%v)", invalid, err)
		}
	}
}

func TestProcedureWireConstructorCannotReadReceiverFormal(t *testing.T) {
	// A genuine nested procedure is reconstructed before the outer
	// procedure can receive this argument. Its own formal is in scope.
	for _, body := range []string{
		"(serialized_value 1 (lambda (x) (+ x receiver_only)))",
		"(serialized_value 1 (list receiver_only))",
	} {
		data := append([]byte{procedureWireVersion}, "(lambda (receiver_only) "+body+")"...)
		prepared := false
		_, err := UnmarshalProcedure(data, ProcedureDecode{
			Prepare: func(expr Scmer) (Scmer, error) {
				prepared = true
				return expr, nil
			},
		})
		if prepared || err == nil || !strings.Contains(err.Error(), "receiver_only") {
			t.Fatalf("constructor borrowed the receiving frame: %s (%v)", body, err)
		}
	}
}
