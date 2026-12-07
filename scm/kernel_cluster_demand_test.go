/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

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

func TestKernelClusterCallableWritesDoNotCaptureUnrelatedReadPayload(t *testing.T) {
	for _, source := range []string{`(lambda () (state "written" 7))`, `(lambda () (begin (state "written" 7) (state "written")))`} {
		t.Run(source, func(t *testing.T) {
			sender, _, _ := valuePeerPair(t)
			state := NewSession()
			opaque := NewAny(make(chan int))
			Apply(state, NewString("unrelated"), opaque)
			original := Eval(Read(t.Name(), source, false), &Env{Vars: Vars{Symbol("state"): state}, Outer: &Globalenv})
			ctx := (&SerializationContext{}).WithPeer(sender)
			encoded, err := MarshalProcedure(original, ctx)
			if err != nil {
				t.Fatal("write-only demand attempted to serialize unrelated runtime data", err)
			}
			restored, err := UnmarshalProcedure(encoded)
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
			ctx := (&SerializationContext{}).WithPeer(sender)
			if _, err := MarshalProcedure(original, ctx); err == nil {
				t.Fatal("unknown read silently discarded an untransportable part of the actual view")
			}
			ctx.Queued()
		})
	}
}
