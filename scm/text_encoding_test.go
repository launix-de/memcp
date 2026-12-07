/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import (
	"encoding/hex"
	"strings"
	"testing"
)

func textEncodingTestCall(name string, args ...Scmer) Scmer {
	return Apply(Globalenv.Vars[Symbol(name)], args...)
}

func textEncodingTestPanic(t *testing.T, message string, operation func()) {
	t.Helper()
	defer func() {
		failure := recover()
		actual, ok := failure.(string)
		if !ok || !strings.Contains(actual, message) {
			t.Fatalf("panic = %v, want %q", failure, message)
		}
	}()
	operation()
}

func TestTextEncodingUTF16LE(t *testing.T) {
	for _, c := range []struct{ input, want string }{
		{"", ""}, {"A", "4100"}, {"AéΣ😀", "4100e900a3033dd800de"},
		{"\x00\ufeffA", "0000fffe4100"},
		{"\ud7ff\ue000\uffff\U00010000\U0010ffff", "ffd700e0ffff00d800dcffdbffdf"},
	} {
		got := textEncodingTestCall("utf16le_encode", NewString(c.input))
		if actual := hex.EncodeToString([]byte(got.String())); actual != c.want {
			t.Errorf("UTF16LE(%q) = %s, want %s", c.input, actual, c.want)
		}
	}
	if !textEncodingTestCall("utf16le_encode", NewNil()).IsNil() {
		t.Fatal("UTF16LE lost nil")
	}
	textEncodingTestPanic(t, "requires valid UTF-8", func() {
		textEncodingTestCall("utf16le_encode", NewString("\xff"))
	})
}

func TestTextEncodingUTF8PrefixBoundaries(t *testing.T) {
	text := "AéΣ😀Z"
	wants := []string{"", "A", "A", "Aé", "Aé", "AéΣ", "AéΣ", "AéΣ", "AéΣ", "AéΣ😀", text, text}
	for limit, want := range wants {
		if got := textEncodingTestCall("utf8_prefix", NewString(text), NewInt(int64(limit))).String(); got != want {
			t.Errorf("UTF8 prefix %d = %q, want %q", limit, got, want)
		}
	}
	for _, args := range [][]Scmer{{NewNil(), NewInt(0)}, {NewString(text), NewNil()}} {
		if !textEncodingTestCall("utf8_prefix", args...).IsNil() {
			t.Fatal("UTF8 prefix lost nil")
		}
	}
	textEncodingTestPanic(t, "nonnegative byte limit", func() {
		textEncodingTestCall("utf8_prefix", NewString(text), NewInt(-1))
	})
	textEncodingTestPanic(t, "valid text", func() {
		textEncodingTestCall("utf8_prefix", NewString("\xff"), NewInt(0))
	})
}

func TestTextEncodingSingleByteValuesAndPrefixes(t *testing.T) {
	for _, c := range []struct{ text, encoding, want string }{
		{"Aé€", "windows-1252", "41e980"}, {"Aé€", "CP1252", "41e980"},
		{"Aé\u0080", "latin1", "41e980"}, {"Aé\u0080", "ISO-8859-1", "41e980"},
		{"é", "IBM437", "82"}, {"€", "ISO-8859-15", "a4"},
	} {
		encoded := textEncodingTestCall("single_byte_encode", NewString(c.text), NewString(c.encoding))
		if actual := hex.EncodeToString([]byte(encoded.String())); actual != c.want {
			t.Errorf("%s(%q) = %s, want %s", c.encoding, c.text, actual, c.want)
		}
		decoded := textEncodingTestCall("single_byte_decode", encoded, NewString(c.encoding))
		if decoded.String() != c.text || decoded.IsNil() {
			t.Errorf("%s roundtrip = %q, want %q", c.encoding, decoded.String(), c.text)
		}
	}
	if got := textEncodingTestCall("single_byte_encode", NewString("é€A"), NewString("cp1252"), NewInt(2)).String(); got != "\xe9\x80" {
		t.Fatalf("single-byte limit split encoded coordinates: %x", got)
	}
	if got := textEncodingTestCall("single_byte_encode", NewString("A😀"), NewString("cp1252"), NewInt(1)).String(); got != "A" {
		t.Fatal("limited prefix evaluated an unrepresentable tail")
	}
	if got := textEncodingTestCall("single_byte_encode", NewString("😀"), NewString("cp1252"), NewInt(0)).String(); got != "" {
		t.Fatal("zero prefix did not remain empty")
	}
}

func TestTextEncodingSingleByteRefusalAndNil(t *testing.T) {
	for _, b := range []byte{0x81, 0x8d, 0x8f, 0x90, 0x9d} {
		if !textEncodingTestCall("single_byte_decode", NewString("A"+string([]byte{b})), NewString("cp1252")).IsNil() {
			t.Errorf("undefined byte %x published partial decoded text", b)
		}
	}
	for _, name := range []string{"single_byte_encode", "single_byte_decode"} {
		if !textEncodingTestCall(name, NewNil(), NewString("unsupported")).IsNil() {
			t.Fatal("nil payload did not retain the existing short-circuit")
		}
		for _, encoding := range []string{"unsupported", "utf-8", "Shift_JIS"} {
			textEncodingTestPanic(t, "unsupported single-byte encoding", func() {
				textEncodingTestCall(name, NewString("A"), NewString(encoding))
			})
		}
	}
	textEncodingTestPanic(t, "not representable", func() {
		textEncodingTestCall("single_byte_encode", NewString("漢"), NewString("cp1252"))
	})
	textEncodingTestPanic(t, "not representable", func() {
		textEncodingTestCall("single_byte_encode", NewString("€"), NewString("latin1"))
	})
	textEncodingTestPanic(t, "nonnegative or -1", func() {
		textEncodingTestCall("single_byte_encode", NewString("A"), NewString("cp1252"), NewInt(-2))
	})
	textEncodingTestPanic(t, "requires valid UTF-8", func() {
		textEncodingTestCall("single_byte_encode", NewString("\xff"), NewString("cp1252"), NewInt(0))
	})
}

func TestTextEncodingLatin1RoundTripAllBytes(t *testing.T) {
	bytes := make([]byte, 256)
	runes := make([]rune, 256)
	for i := range bytes {
		bytes[i], runes[i] = byte(i), rune(i)
	}
	decoded := textEncodingTestCall("single_byte_decode", NewString(string(bytes)), NewString("latin1"))
	if decoded.IsNil() || decoded.String() != string(runes) {
		t.Fatal("Latin1 must map every byte to its same-valued Unicode scalar")
	}
	encoded := textEncodingTestCall("single_byte_encode", decoded, NewString("latin1"), NewInt(-1))
	if encoded.String() != string(bytes) {
		t.Fatal("Latin1 roundtrip changed one of the256 raw bytes")
	}
}

func TestTextEncodingByteCoordinatesAndRepresentations(t *testing.T) {
	for i := int64(0); i <= 255; i++ {
		encoded := textEncodingTestCall("byte_char", NewInt(i))
		if encoded.IsNil() || len(encoded.String()) != 1 || encoded.String()[0] != byte(i) {
			t.Fatalf("byte_char(%d) changed its raw byte", i)
		}
		if got := textEncodingTestCall("byte_value", encoded, NewInt(0)); !got.IsInt() || got.Int() != i {
			t.Fatalf("byte_value lost raw byte%d", i)
		}
	}
	for _, input := range []Scmer{NewNil(), NewInt(-1), NewInt(256)} {
		if !textEncodingTestCall("byte_char", input).IsNil() {
			t.Fatal("invalid or missing byte code must remain nil")
		}
	}
	for _, offset := range []Scmer{NewNil(), NewInt(-1), NewInt(2)} {
		if !textEncodingTestCall("byte_value", NewString("é"), offset).IsNil() {
			t.Fatal("byte_value accepted an absent/out-of-range coordinate")
		}
	}
	buffer, offsets := BuildStringConcatBuffer([]string{"é", "\x00\xffA"})
	for i, want := range []string{"é", "\x00\xffA"} {
		for index := range []byte(want) {
			if got := textEncodingTestCall("byte_value", NewBufferString(buffer, offsets[i]), NewInt(int64(index))); got.Int() != int64(want[index]) {
				t.Fatal("buffer-string byte access changed representation semantics")
			}
		}
	}
}

func TestTextEncodingDeclarationContracts(t *testing.T) {
	for _, c := range []struct {
		name     string
		min, max int
		result   string
	}{
		{"utf16le_encode", 1, 1, "string"}, {"utf8_prefix", 2, 2, "string"},
		{"single_byte_encode", 2, 3, "string"}, {"single_byte_decode", 2, 2, "string"},
		{"byte_char", 1, 1, "string"}, {"byte_value", 2, 2, "int"},
	} {
		d := declarations[c.name]
		if d == nil || d.Type == nil || d.Type.Kind != "func" || d.Type.Return == nil || d.Type.Return.Kind != c.result || !d.Type.Const || d.Type.HasSideEffects || d.RetainsCallArgs || d.MinParams() != c.min || d.MaxParams() != c.max {
			t.Fatalf("%s has an untruthful native callable contract", c.name)
		}
		if d.Type.JITEmit == nil || DeclarationForValue(Globalenv.Vars[Symbol(c.name)]) != d {
			t.Fatalf("%s bypassed declaration-owned alias/emitter metadata", c.name)
		}
	}
}

func TestTextEncodingOptimizedAndAliasedOperands(t *testing.T) {
	guarded := Eval(Optimize(Read(t.Name(), `(lambda (enabled)
		(if enabled "kept" (single_byte_encode "漢" "cp1252")))`, true), &Globalenv, nil), &Globalenv)
	if got := Apply(guarded, NewBool(true)).String(); got != "kept" {
		t.Fatal("an unselected encoding error escaped its lazy branch")
	}
	proc := Eval(Optimize(Read(t.Name(), `(lambda (encoder text codec limit) (encoder text codec limit))`, true), &Globalenv, nil), &Globalenv)
	encoder := Globalenv.Vars[Symbol("single_byte_encode")]
	for _, c := range []struct{ text, codec, want string }{{"€", "cp1252", "\x80"}, {"é", "IBM437", "\x82"}, {"€", "ISO-8859-15", "\xa4"}} {
		if got := Apply(proc, encoder, NewString(c.text), NewString(c.codec), NewInt(-1)).String(); got != c.want {
			t.Errorf("optimized alias changed explicit codec%s", c.codec)
		}
	}
}

func TestJITTextEncodingRuntimeInputsAndLiveValues(t *testing.T) {
	proc := compileJITExpressionTestProc(t, `(lambda (unicode narrow codec limit code bytes offset left right)
		(list left (utf16le_encode unicode) (utf8_prefix unicode limit)
		  (single_byte_encode narrow codec limit) (single_byte_decode bytes codec)
		  (byte_char code) (byte_value bytes offset) right))`)
	got := Apply(proc, NewString("é😀A"), NewString("é€A"), NewString("cp1252"), NewInt(2), NewInt(255), NewString("\xe9\x80"), NewInt(1), NewInt(9007199254740993), NewString("kept"))
	want := NewSlice([]Scmer{NewInt(9007199254740993), NewString("\xe9\x00\x3d\xd8\x00\xde\x41\x00"), NewString("é"), NewString("\xe9\x80"), NewString("é€"), NewString("\xff"), NewInt(128), NewString("kept")})
	if !Equal(got, want) {
		t.Fatal("encoding native boundaries changed complete values/live inputs")
	}
}
