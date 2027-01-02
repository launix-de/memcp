// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"go/parser"
	"strings"
	"testing"
)

func TestUnboxedRenderer(t *testing.T) {
	const input = `package sample
 type Scmer struct { x int64 }
 const tagInt = 4
 func (x Scmer) GetTag() uint8
 func (x Scmer) IsInt() bool
 func (x Scmer) IsNil() bool
 func (x Scmer) Int() int64
 func NewInt(x int64) Scmer
 func NewBool(x bool) Scmer
 func stop() Scmer
 func helper(a,b Scmer) bool { if a.GetTag()!=tagInt || !b.IsInt(){ panic("unexpected representation") }; return b.Int()<a.Int() }
 func inline(a ...Scmer) Scmer { if a[0].IsNil() { return stop() }; return NewBool(helper(a[0],a[1])) }
 func fold(a ...Scmer) Scmer { var n int64; for i:=0;i<len(a);i++{n+=a[i].Int()};return NewInt(n) }
 func divergent(a ...Scmer) Scmer { if a[0].Int()<0 {return NewInt(a[0].Int()+1)};return NewInt(a[0].Int()-1) }
 func quotient(a ...Scmer) Scmer {return NewInt(a[0].Int()/a[1].Int())}
 func NewNil() Scmer
 func remainder(a ...Scmer) Scmer {b:=a[1].Int();if b==0{return NewNil()};return NewInt(a[0].Int()%b)}
 //jitgen:noinline
 func mix(x,y int64) int64 {return x^y}
 func helperCall(a ...Scmer) Scmer {return NewInt(mix(a[0].Int(),a[1].Int()))}
 func chain(a ...Scmer) Scmer {return NewInt(mix(mix(a[0].Int(),3)+1,a[1].Int()))}
 func unsupported(a ...Scmer) Scmer {return NewInt(a[0].Int()&^a[1].Int())}
 func external(a ...Scmer) Scmer {return NewInt(stop().Int()+a[0].Int())}
 func effect(a ...Scmer) Scmer {a[0]=a[1];return NewInt(a[0].Int()+a[1].Int())}
 func endless(a ...Scmer) Scmer {for { }}
 `
	for _, tc := range []struct{ name, op string }{
		{"quotient", "GoFuncAddr(JITIntDiv)"}, {"remainder", "GoFuncAddr(JITIntRem)"}, {"helperCall", "GoFuncAddr(mix)"}, {"chain", "GoFuncAddr(mix)"}, {"inline", "JITIntGreater,args[0],args[1]"}, {"fold", "JITIntAdd"},
		{"divergent", ""}, {"unsupported", ""}, {"external", ""}, {"effect", ""}, {"endless", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, policy := (&codeGen{}).unboxedSpecialization(buildTestSSAFunction(t, input, tc.name))
			if policy.enabled != (tc.op != "") || ((tc.name == "remainder" || tc.name == "quotient") != (policy.nonzero == 2)) {
				t.Fatalf("bad policy %+v", policy)
			}
			if tc.name == "chain" && policy.laneRegions != 0xee || tc.name == "helperCall" && policy.laneRegions != 0x0e || tc.name == "fold" && policy.laneRegions != 0 {
				t.Fatalf("bad lane region policy %+v", policy)
			}
			if _, err := parser.ParseExpr("func(){" + code + "}"); err != nil {
				t.Fatalf("invalid emitter %s: %v", code, err)
			}
			if tc.op == "" {
				if code != "" {
					t.Fatalf("expected rejection, got %s", code)
				}
			} else if !strings.Contains(code, tc.op) || strings.Contains(code, "GetTag") || strings.Contains(code, "IsNil") {
				t.Fatalf("unexpected vector specialization %s", code)
			}
		})
	}
}

func TestUnboxedRendererStorage(t *testing.T) {
	const input = "package sample\ntype Scmer struct{}\n" +
		"type Arbitrary struct { Fixed Scmer `jit:\"immutable-after-finish\"`; Ready bool `jit:\"immutable-after-finish\"`; Mutable Scmer }\n" +
		`func get(s *Arbitrary,i uint32) Scmer {if s.Ready{return s.Fixed};return s.Mutable}
 func opaque(s *Arbitrary,i uint32) Scmer {if i!=0{return s.Fixed};return s.Mutable}`
	for _, name := range []string{"get", "opaque"} {
		code := storageVectorEmitter(buildTestSSAFunction(t, input, name), "Arbitrary")
		if _, err := parser.ParseExpr("func(){" + code + "}"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(code, "s.Mutable") || !strings.Contains(code, "EmitGetterLanes") || strings.Contains(code, "s.Fixed") != (name == "get") || strings.Contains(code, "s.Ready") != (name == "get") {
			t.Fatalf("%s: %s", name, code)
		}
	}
}

func TestUnboxedRendererStringLength(t *testing.T) {
	const input = `package sample
 type Scmer struct{}
 func String(x Scmer) string
 func NewInt(x int64) Scmer
 func measure(a ...Scmer) Scmer { return NewInt(int64(len(String(a[0])))) }`
	code, p := (&codeGen{}).unboxedSpecialization(buildTestSSAFunction(t, input, "measure"))
	if !p.enabled || !strings.Contains(code, "jitRequireRawStrings(args)") || !strings.Contains(code, "ctx.emitStringLength(args[0])") {
		t.Fatalf("missing typed length: %s", code)
	}
}

func TestUnboxedRendererBatchLoop(t *testing.T) {
	const input = "package sample\nimport \"sync/atomic\"\ntype Scmer struct{}\n" +
		"type Reader struct { Count uint32 `jit:\"immutable-after-finish\" jitrows:\"true\"`; Hint atomic.Int64 `jit:\"atomic-hint\"`; Fixed Scmer `jit:\"immutable-after-finish\"` }\n" +
		`func get(s *Reader,i uint32) Scmer {
 if s.Count>1 {
 n:=uint32(s.Hint.Load())
 for {
 if n==i {break}
 if i<n {n--} else {n++}
 }
 s.Hint.Store(int64(n))
 }
 return s.Fixed
 }`
	code := storageVectorEmitter(buildTestSSAFunction(t, input, "get"), "Reader")
	for _, op := range []string{"if s.Count>1", "ctx.ReserveVectorLoop(", "batch.LoadHint(", "batch.StoreHint(", "batch.Merge(", "batch.Any(", "scm.JITIntGreater", "scm.JITIntEqual", "4294967295"} {
		if !strings.Contains(code, op) {
			t.Fatalf("missing %s in %s", op, code)
		}
	}
	if _, err := parser.ParseExpr("func(){" + code + "}"); err != nil {
		t.Fatal(err)
	}
}

func TestUnboxedRendererSharesBatchLeaf(t *testing.T) {
	const input = "package sample\ntype Scmer struct{}\n" +
		"type Reader struct { Count uint32 `jit:\"immutable-after-finish\" jitrows:\"true\"`; Fixed Scmer `jit:\"immutable-after-finish\"` }\n" +
		`func mix(x,y uint32) uint32 {return (x*y+x)^(y*x-y)}
func get(s *Reader,i uint32) Scmer {
 n:=uint32(0)
 for {if mix(n,i)==mix(i,n) {break}; n++}
 return s.Fixed
}`
	code := storageVectorEmitter(buildTestSSAFunction(t, input, "get"), "Reader")
	if strings.Count(code, "batch.BeginFunc(") != 1 || strings.Count(code, "batch.Call(") != 2 || strings.Count(code, "batch.EndFunc(") != 1 {
		t.Fatalf("expected one vector leaf with two calls in %s", code)
	}
	if _, err := parser.ParseExpr("func(){" + code + "}"); err != nil {
		t.Fatal(err)
	}
}
