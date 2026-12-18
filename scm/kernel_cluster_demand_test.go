/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "fmt"
import "bytes"
import "context"
import "testing"

func TestKernelClusterAssocDemandsPreserveArityAndUnknownReads(t *testing.T) {
	view := NewSlice([]Scmer{NewString("selected"), NewInt(7), NewString("unrelated"), NewInt(99)})
	cases := []struct {
		demands []ClusterCallDemand
		want    Scmer
	}{
		{[]ClusterCallDemand{{Arity: 1, Key: NewString("selected")}}, NewSlice([]Scmer{NewString("selected"), NewInt(7)})},
		{[]ClusterCallDemand{{Arity: 2, Key: NewString("written")}}, NewSlice(nil)},
		{[]ClusterCallDemand{{Arity: 3}, {Arity: 1, Key: NewString("absent")}}, NewSlice([]Scmer{NewString("absent"), NewNil()})},
		{[]ClusterCallDemand{{Arity: -1}}, view},
		{[]ClusterCallDemand{{Arity: 0}}, view},
		{[]ClusterCallDemand{{Arity: 1}}, view},
	}
	for _, c := range cases {
		got, err := ProjectClusterAssoc(view, c.demands)
		if err != nil || !astStructuralEqual(got, c.want) {
			t.Fatalf("projected view = %v, want %v (%v)", got, c.want, err)
		}
	}
}

// The code peer does not export native objects. This embedding-owned fixture
// supplies the same explicit export/resolve contract as the existing session
// wire tests, bound solely to the actual session selected by this test.
func kernelSessionPublication(t *testing.T, peer *SerializationPeer, state Scmer) (*SerializationContext, ProcedureDecode) {
	t.Helper()
	owner, ok := ClusterObjectOf(state)
	if !ok {
		t.Fatal("selected session has no native serialization owner")
	}
	ctx := (&SerializationContext{Export: func(envelope *SerializationContext, object ClusterObject, view Scmer) (ClusterReference, error) {
		if object != owner {
			return ClusterReference{}, fmt.Errorf("unexpected native export owner")
		}
		// Use the runtime serializer for the view. Unknown native payloads must
		// retain their refusal; diagnostic JSON would stringify those payloads.
		var data bytes.Buffer
		Serialize(&data, NewSlice([]Scmer{NewSymbol("quote"), view}), &Globalenv, envelope)
		return ClusterReference{URI: "http://owner/cluster/kernel-session", Owner: "owner", Incarnation: "test", Token: "selected-session", Type: owner.ClusterObjectType(), View: data.Bytes()}, nil
	}}).WithPeer(peer)
	decode := ProcedureDecode{Resolve: func(ref ClusterReference) (Scmer, error) {
		if ref.URI != "http://owner/cluster/kernel-session" || ref.Owner != "owner" || ref.Incarnation != "test" || ref.Token != "selected-session" || ref.Type != owner.ClusterObjectType() {
			return NewNil(), fmt.Errorf("unexpected native import owner")
		}
		view := Eval(Read(t.Name(), string(ref.View), false), &Globalenv)
		return ReconstructClusterObject(ClusterHandle{Reference: ref, View: view, Call: func(ctx context.Context, request ClusterRequest) (Scmer, error) {
			return ClusterObjectValue(owner, ctx, request)
		}})
	}}
	return ctx, decode
}

func TestKernelClusterCallableWritesDoNotCaptureUnrelatedReadPayload(t *testing.T) {
	for _, source := range []string{`(lambda () (state "written" 7))`, `(lambda () (begin (state "written" 7) (state "written")))`} {
		t.Run(source, func(t *testing.T) {
			sender, _, _ := valuePeerPair(t)
			state := NewSession()
			opaque := NewAny(make(chan int))
			Apply(state, NewString("unrelated"), opaque)
			original := Eval(Read(t.Name(), source, false), &Env{Vars: Vars{Symbol("state"): state}, Outer: &Globalenv})
			ctx, decode := kernelSessionPublication(t, sender, state)
			defer ctx.Queued()
			encoded, err := MarshalProcedure(original, ctx)
			if err != nil {
				t.Fatal("write-only demand attempted to serialize unrelated runtime data", err)
			}
			restored, err := UnmarshalProcedure(encoded, decode)
			if err != nil {
				t.Fatal(err)
			}
			ctx.Queued()
			if got := Apply(restored); got.Int() != 7 || Apply(state, NewString("written")).Int() != 7 || Apply(state, NewString("unrelated")) != opaque {
				t.Fatal("transport changed owner write, following read or unrelated payload")
			}
		})
	}
}

func TestKernelClusterEscapedOrDynamicReadRetainsCompleteView(t *testing.T) {
	for _, source := range []string{`(lambda () state)`, `(lambda (key) (state key))`, `(lambda () (list state))`} {
		t.Run(source, func(t *testing.T) {
			sender, _, _ := valuePeerPair(t)
			state := NewSession()
			Apply(state, NewString("unrelated"), NewAny(make(chan int)))
			original := Eval(Read(t.Name(), source, false), &Env{Vars: Vars{Symbol("state"): state}, Outer: &Globalenv})
			ctx, _ := kernelSessionPublication(t, sender, state)
			defer ctx.Queued()
			if _, err := MarshalProcedure(original, ctx); err == nil {
				t.Fatal("unknown read silently discarded an untransportable part of the actual view")
			}
			ctx.Queued()
		})
	}
}
