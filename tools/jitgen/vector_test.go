// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"go/parser"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVectorRenderer(t *testing.T) {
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
 func unsupported(a ...Scmer) Scmer {return NewInt(a[0].Int()/a[1].Int())}
 func external(a ...Scmer) Scmer {return NewInt(stop().Int()+a[0].Int())}
 func effect(a ...Scmer) Scmer {a[0]=a[1];return NewInt(a[0].Int()+a[1].Int())}
 func endless(a ...Scmer) Scmer {for { }}
 `
	for _, tc := range []struct{ name, op string }{
		{"inline", "jitVectorGreater,args[0],args[1]"}, {"fold", "jitVectorAdd"},
		{"divergent", ""}, {"unsupported", ""}, {"external", ""}, {"effect", ""}, {"endless", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := generateVectorClosure(buildTestSSAFunction(t, input, tc.name))
			if _, err := parser.ParseExpr(code); err != nil {
				t.Fatalf("invalid emitter %s: %v", code, err)
			}
			if tc.op == "" {
				if code != "jitUnsupportedVector" {
					t.Fatalf("expected rejection, got %s", code)
				}
			} else if !strings.Contains(code, tc.op) || strings.Contains(code, "GetTag") || strings.Contains(code, "IsNil") {
				t.Fatalf("unexpected vector specialization %s", code)
			}
		})
	}
}

func TestVectorRendererOverlay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "example.go")
	const src = "package sample\nvar x = T{jitEmitVector: func(){ staleInstruction() }, Other: 42}"
	if err := os.WriteFile(path, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	overlay, ends, err := generatedEmitterOverlay(dir)
	if err != nil {
		t.Fatal(err)
	}
	code := string(overlay[path])
	start := strings.Index(code, "jitUnsupportedVector")
	if start != strings.Index(src, "func()") || ends[path][start] != strings.Index(src, ", Other") || strings.Index(code, "Other") != strings.Index(src, "Other") || strings.Contains(code, "staleInstruction") {
		t.Fatalf("invalid vector overlay %q, offsets %v", code, ends)
	}
}
