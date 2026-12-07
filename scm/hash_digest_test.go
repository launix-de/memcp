/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import (
	"encoding/hex"
	"strings"
	"testing"
)

func hashDigestTestHex(value Scmer) string {
	return hex.EncodeToString([]byte(value.String()))
}

func TestHashDigestKnownAnswers(t *testing.T) {
	// Literal known answers, including binary input that is not valid UTF-8.
	cases := []struct{ algorithm, input, want string }{
		{"md4", "", "31d6cfe0d16ae931b73c59d7e0c089c0"},
		{"md4", "abc", "a448017aaf21d8525fc10ae87aa6729d"},
		{"md5", "", "d41d8cd98f00b204e9800998ecf8427e"},
		{"md5", "abc", "900150983cd24fb0d6963f7d28e17f72"},
		{"md5", "\x00\xffA", "d396e6af3f0989f28c5be42adadb290f"},
		{"md5", "é", "66ddcd97cfdeabb2f6fb8a999b4bc76f"},
		{"sha1", "", "da39a3ee5e6b4b0d3255bfef95601890afd80709"},
		{"sha1", "abc", "a9993e364706816aba3e25717850c26c9cd0d89d"},
		{"sha1", "\x00\xffA", "a87f14577408f4ebfb6806abdcfa66ba6f73442e"},
		{"sha256", "", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"sha256", "abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
		{"sha256", "\x00\xffA", "a90a10503fbfc95789ff38a1bb5039cb71869ab9c0eb1cb51c4a9099f2933c6b"},
		{"sha512", "", "cf83e1357eefb8bdf1542850d66d8007d620e4050b5715dc83f4a921d36ce9ce47d0d13c5d85f2b0ff8318d2877eec2f63b931bd47417a81a538327af927da3e"},
		{"sha512", "abc", "ddaf35a193617abacc417349ae20413112e6fa4e89a97ea20a9eeee64b55d39a2192992a274fc1a836ba3c23a3feebbd454d4423643ce80e2a9ac94fa54ca49f"},
		{"sha512", "\x00\xffA", "39d80ef88ab6b367b447126491ad979ff39344c6a6cbf11f5703cd9ce66073b6e2ad842a2ea7b45cfff42a89ae7f37cc4342e40fce0c03fe3a5e9b754b7c8c0b"},
	}
	fn := Globalenv.Vars[Symbol("hash_digest")]
	for _, c := range cases {
		got := Apply(fn, NewString(c.input), NewString(c.algorithm))
		if !got.IsString() || hashDigestTestHex(got) != c.want {
			t.Errorf("%s(%q) raw bytes = %s, want %s", c.algorithm, c.input, hashDigestTestHex(got), c.want)
		}
	}
}

func TestHashDigestPreservesBufferStringBytes(t *testing.T) {
	texts := []string{"abc", "\x00\xffA", "é"}
	wants := []string{"900150983cd24fb0d6963f7d28e17f72", "d396e6af3f0989f28c5be42adadb290f", "66ddcd97cfdeabb2f6fb8a999b4bc76f"}
	buffer, offsets := BuildStringConcatBuffer(texts)
	fn := Globalenv.Vars[Symbol("hash_digest")]
	for i := range texts {
		if got := Apply(fn, NewBufferString(buffer, offsets[i]), NewString("md5")); hashDigestTestHex(got) != wants[i] {
			t.Errorf("buffer input %d changed raw byte digest: %s", i, hashDigestTestHex(got))
		}
	}
}

func TestHashDigestNilAndUnsupportedAlgorithm(t *testing.T) {
	fn := Globalenv.Vars[Symbol("hash_digest")]
	for _, args := range [][]Scmer{
		{NewNil(), NewString("md5")}, {NewString("abc"), NewNil()},
		{NewNil(), NewNil()}, {NewNil(), NewString("unsupported")},
	} {
		if !Apply(fn, args...).IsNil() {
			t.Error("nil operand must retain the existing nil result")
		}
	}
	for _, algorithm := range []string{"", "MD5", "sha2_256", "unsupported"} {
		t.Run(algorithm, func(t *testing.T) {
			defer func() {
				r := recover()
				message, ok := r.(string)
				if !ok || message != "unsupported hash algorithm: "+algorithm {
					t.Fatalf("unsupported algorithm panic = %v", r)
				}
			}()
			Apply(fn, NewString("abc"), NewString(algorithm))
		})
	}
}

func TestHashDigestDeclarationContract(t *testing.T) {
	d := declarations["hash_digest"]
	if d == nil || d.MinParams() != 2 || d.MaxParams() != 2 || d.Type == nil || d.Type.Kind != "func" || !d.Type.Const || d.Type.HasSideEffects {
		t.Fatal("digest must use the existing pure two-argument declaration contract")
	}
	if len(d.Type.Params) != 2 || d.Type.Params[0].Kind != "string" || d.Type.Params[1].Kind != "string" || d.Type.Return.Kind != "string" {
		t.Fatal("digest metadata must describe raw byte strings and an explicit algorithm")
	}
	if d.Type.JITEmit == nil || DeclarationForValue(Globalenv.Vars[Symbol("hash_digest")]) != d || d.RetainsCallArgs {
		t.Fatal("digest alias/codegen metadata must remain owned by the registered declaration")
	}
}

func TestHashDigestOptimizedRuntimeInputs(t *testing.T) {
	proc := Eval(Optimize(Read(t.Name(), `(lambda (bytes algorithm) (hash_digest bytes algorithm))`, true), &Globalenv, nil), &Globalenv)
	for _, c := range []struct{ input, algorithm, want string }{
		{"abc", "md5", "900150983cd24fb0d6963f7d28e17f72"},
		{"abc", "sha1", "a9993e364706816aba3e25717850c26c9cd0d89d"},
		{"\x00\xffA", "sha256", "a90a10503fbfc95789ff38a1bb5039cb71869ab9c0eb1cb51c4a9099f2933c6b"},
	} {
		if got := Apply(proc, NewString(c.input), NewString(c.algorithm)); hashDigestTestHex(got) != c.want {
			t.Errorf("optimized runtime operands changed digest: %s", hashDigestTestHex(got))
		}
	}
	if !Apply(proc, NewNil(), NewString("md5")).IsNil() {
		t.Fatal("optimized digest lost nil")
	}
}

func TestJITHashDigestRuntimeInputsAndLiveValues(t *testing.T) {
	proc := compileJITExpressionTestProc(t, `(lambda (bytes algorithm left right)
		(list left (hash_digest bytes algorithm) right bytes))`)
	for _, algorithm := range []string{"md4", "md5", "sha1", "sha256", "sha512"} {
		input := NewString("\x00\xffA" + strings.Repeat("é", 128))
		wantDigest := Apply(Globalenv.Vars[Symbol("hash_digest")], input, NewString(algorithm))
		want := NewSlice([]Scmer{NewInt(9007199254740993), wantDigest, NewString("kept"), input})
		got := Apply(proc, input, NewString(algorithm), NewInt(9007199254740993), NewString("kept"))
		if !Equal(got, want) {
			t.Errorf("native boundary corrupted digest/live values for %s", algorithm)
		}
	}
}
