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

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestJITParserDiscardedRuleValuesSurviveGC(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	const collectName = "jit_test_parser_collect"
	Globalenv.Vars[Symbol(collectName)] = NewFunc(func(...Scmer) Scmer {
		runtime.GC()
		return NewBool(true)
	})
	defer delete(Globalenv.Vars, Symbol(collectName))
	compiled := compileJITExpressionTestProc(t, `(lambda (input) (begin
		(define item (parser '("!" "@" "#" "%" "&")))
		(define discard (parser '(item) true))
		(define collect (parser empty (jit_test_parser_collect)))
		((parser '((+ '(discard collect) "") $) true "") input)))`)
	for round := 0; round < 10; round++ {
		got := Apply(compiled, NewString(strings.Repeat("!@#%&", 20)))
		if !got.Bool() {
			t.Fatal("parser did not accept repeated items")
		}
	}
}

func TestJITParserProgramResultSurvivesGC(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	const valueName = "jit_test_parser_fast_dict"
	Globalenv.Vars[Symbol(valueName)] = NewFunc(func(...Scmer) Scmer {
		dict := NewFastDictValue(1)
		dict.Set(NewString("key"), NewString("value"), nil)
		return NewFastDict(dict)
	})
	defer delete(Globalenv.Vars, Symbol(valueName))
	collect := NewFunc(func(...Scmer) Scmer {
		runtime.GC()
		return NewNil()
	})
	compiled := compileJITExpressionTestProc(t, `(lambda (input collect) (begin
		(define value ((parser '("x" $) (jit_test_parser_fast_dict) "") input))
		(collect)
		(get_assoc value "key")))`)
	for round := 0; round < 100; round++ {
		if got := Apply(compiled, NewString("x"), collect); got.String() != "value" {
			t.Fatalf("parser result changed after GC: %s", String(got))
		}
	}
}

func TestJITParserMemoEntryStaysCacheCompact(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 && unsafe.Sizeof(jitParserMemoEntry{}) != 32 {
		t.Fatalf("parser memo entry grew to %d bytes, want 32", unsafe.Sizeof(jitParserMemoEntry{}))
	}
}

func TestJITParserMemoSeparatesRulesAndPositions(t *testing.T) {
	program := &jitParserProgram{rules: make([]jitParserRule, 10)}
	for index := range program.rules {
		program.rules[index].lexicalParent = -1
		// A self reference makes each rule directly left recursive, so
		// analyzeMemoNeed keeps it memoized - this test exercises the memo
		// table indexing, not the necessity analysis.
		program.rules[index].root = &jitParserNode{kind: jitParserRuleRef, rule: index}
	}
	program.prepareMemoLayout()
	state := &jitParserState{
		program:     program,
		memoOffsets: make([]uint32, 4),
	}
	first := jitParserMemoEntry{value: NewString("first"), position: 1, success: true}
	second := jitParserMemoEntry{value: NewString("second"), position: 2, success: true}
	otherPosition := jitParserMemoEntry{value: NewString("other"), position: 3, success: true}

	state.memoSet(jitParserMemoKey{rule: 7, position: 1}, first)
	state.memoSet(jitParserMemoKey{rule: 8, position: 1}, second)
	state.memoSet(jitParserMemoKey{rule: 7, position: 2}, otherPosition)

	for key, want := range map[jitParserMemoKey]jitParserMemoEntry{
		{rule: 7, position: 1}: first,
		{rule: 8, position: 1}: second,
		{rule: 7, position: 2}: otherPosition,
	} {
		got, exists := state.memoGet(key)
		if !exists || got.position != want.position || got.success != want.success || !Equal(got.value, want.value) {
			t.Fatalf("memoGet(%+v) = %+v, %v; want %+v, true", key, got, exists, want)
		}
	}

	updated := jitParserMemoEntry{value: NewString("updated"), position: 4}
	state.memoSet(jitParserMemoKey{rule: 7, position: 1}, updated)
	got, exists := state.memoGet(jitParserMemoKey{rule: 7, position: 1})
	if !exists || len(state.memoEntries) != 3 || !Equal(got.value, updated.value) || got.position != updated.position {
		t.Fatalf("memo update = %+v, %v with %d entries; want %+v, true with 3 entries", got, exists, len(state.memoEntries), updated)
	}
	if _, exists := state.memoGet(jitParserMemoKey{rule: 9, position: 1}); exists {
		t.Fatal("missing memo rule unexpectedly exists")
	}
}

func TestJITParserReleaseDropsOversizedMemoStorage(t *testing.T) {
	program := &jitParserProgram{}
	program.pool.New = func() any { return new(jitParserState) }
	state := &jitParserState{
		memoOffsets:        []uint32{1},
		memoRules:          []uint32{1},
		memoEntries:        make([]jitParserMemoEntry, 1, jitParserRetainedMemoEntryCapacity+1),
		memoBlockPositions: []int{0},
	}
	state.memoEntries[0].value = NewString("captured")

	program.releaseState(state)
	if state.memoOffsets != nil || state.memoRules != nil || state.memoEntries != nil || state.memoBlockPositions != nil {
		t.Fatalf("oversized parser memo retained: offsets=%v rules=%v entry-capacity=%d", state.memoOffsets != nil, state.memoRules != nil, cap(state.memoEntries))
	}
}

func TestJITParserMemoCompactionInvalidatesDiscardedBlocks(t *testing.T) {
	program := &jitParserProgram{
		rules: make([]jitParserRule, 2), memoRuleIndex: []int32{0, 1}, memoRuleCount: 2,
	}
	state := &jitParserState{
		program: program, memoOffsets: make([]uint32, 16), heads: make([]*jitParserLeftRecursionHead, 16),
	}
	retained := jitParserMemoKey{rule: 0, position: 4}
	value := jitParserMemoEntry{value: NewString("retained"), success: true}
	state.memoSet(retained, value)
	jitParserMemoFencePushNative(state)
	// Include an existing block, backtracking before the fence, the committed
	// endpoint, and lookahead beyond it. Input position is not allocation order.
	discarded := []jitParserMemoKey{
		{rule: 1, position: 4}, {rule: 0, position: 2},
		{rule: 0, position: 7}, {rule: 0, position: 11},
	}
	for _, key := range discarded {
		state.memoSet(key, jitParserMemoEntry{value: NewString("discarded"), success: true})
	}
	state.heads[11] = &jitParserLeftRecursionHead{}
	jitParserMemoCompactNative(state)
	if got, ok := state.memoGet(retained); !ok || !Equal(got.value, value.value) {
		t.Fatal("compaction lost a memo block allocated before the fence")
	}
	for _, key := range discarded {
		if _, ok := state.memoGet(key); ok {
			t.Fatalf("discarded memo entry survived at %+v", key)
		}
		state.memoSet(key, value)
		if got, ok := state.memoGet(key); !ok || !Equal(got.value, value.value) {
			t.Fatalf("memo block could not be reused at %+v", key)
		}
	}
	if state.heads[11] != nil {
		t.Fatal("lookahead retained a discarded left-recursion head")
	}
	jitParserMemoCompactNative(state)
	jitParserMemoFencePopNative(state)
}

func TestJITParserMemoCompactionNestedFences(t *testing.T) {
	program := &jitParserProgram{
		rules: make([]jitParserRule, 2), memoRuleIndex: []int32{0, 1}, memoRuleCount: 2,
	}
	state := &jitParserState{
		program: program, memoOffsets: make([]uint32, 16), heads: make([]*jitParserLeftRecursionHead, 16),
	}
	value := jitParserMemoEntry{value: NewString("value"), success: true}
	state.memoSet(jitParserMemoKey{rule: 0, position: 0}, value)
	jitParserMemoFencePushNative(state)
	state.memoSet(jitParserMemoKey{rule: 0, position: 2}, value)
	jitParserMemoFencePushNative(state)
	state.memoSet(jitParserMemoKey{rule: 0, position: 9}, value)
	jitParserMemoCompactNative(state)
	if _, ok := state.memoGet(jitParserMemoKey{rule: 0, position: 2}); !ok {
		t.Fatal("inner fence discarded outer allocation")
	}
	// Popping a nested fence transfers any remaining allocations and writes
	// into older blocks to the parent fence's cleanup responsibility.
	state.memoSet(jitParserMemoKey{rule: 0, position: 10}, value)
	state.memoSet(jitParserMemoKey{rule: 1, position: 0}, value)
	jitParserMemoFencePopNative(state)
	jitParserMemoCompactNative(state)
	for _, key := range []jitParserMemoKey{
		{rule: 0, position: 2}, {rule: 0, position: 9},
		{rule: 0, position: 10}, {rule: 1, position: 0},
	} {
		if _, ok := state.memoGet(key); ok {
			t.Fatalf("nested fence retained discarded key %+v", key)
		}
	}
	if _, ok := state.memoGet(jitParserMemoKey{rule: 0, position: 0}); !ok {
		t.Fatal("outer fence discarded pre-existing entry")
	}
	jitParserMemoFencePopNative(state)
}

func TestJITParserMemoCapacityHintIsBounded(t *testing.T) {
	if got := jitParserMemoEntryCapacity(8 << 10); got != 0 {
		t.Fatalf("short input capacity hint = %d, want 0", got)
	}
	if got := jitParserMemoEntryCapacity(32 << 10); got != (32<<10)*jitParserMemoEntriesPerByteHint {
		t.Fatalf("complex input capacity hint = %d, want %d", got, (32<<10)*jitParserMemoEntriesPerByteHint)
	}
	if got := jitParserMemoEntryCapacity(jitParserLargeInputBytes); got != 0 {
		t.Fatalf("small input capacity hint = %d, want 0", got)
	}
	if got := jitParserMemoEntryCapacity(jitParserLargeInputBytes + 1); got <= 0 || got > jitParserMemoPreallocateLimit {
		t.Fatalf("large input capacity hint = %d, want 1..%d", got, jitParserMemoPreallocateLimit)
	}
	if got := jitParserMemoEntryCapacity(int(^uint(0) >> 1)); got != jitParserMemoPreallocateLimit {
		t.Fatalf("maximum input capacity hint = %d, want %d", got, jitParserMemoPreallocateLimit)
	}
}

func TestJITParserGrammarMatchesPackrat(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	parserValue := Eval(Read("jit parser grammar", `(parser '(
		(atom "SELECT" true)
		(define values (+ (regex "[a-z]+" false true) ","))
		$
	) values)`, true), environment)
	environment.Vars[Symbol("test_parser")] = parserValue
	parser := parserValue.Parser()
	want := parser.Execute(" select alpha,beta,gamma ", environment)

	jitCompileEnvironmentParsers(environment)
	if parser.Compiled == nil {
		t.Fatal("parser grammar was not compiled")
	}
	if parser.JITProgram == nil || !parser.JITProgram.inlineActions {
		t.Fatal("parser grammar did not inline generator actions")
	}
	if action := parser.JITProgram.rules[parser.JITRule].action; !action.IsNil() {
		t.Fatalf("compiled parser retained an Apply action: %s", String(action))
	}
	got := parser.Execute(" select alpha,beta,gamma ", environment)
	if !Equal(got, want) {
		t.Fatalf("compiled parser returned %s, want %s", String(got), String(want))
	}
}

func TestJITParserEnvironmentRootsKeepWhitespace(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	cases := []struct {
		name, grammar, input string
	}{
		{"default", `(parser '("alpha" "beta" $) "accepted")`, "alpha beta"},
		{"hash", `(parser '("alpha" "beta" $) "accepted" "^(?:#[^\\r\\n]*[\\r\\n]|[\\r\\n\\t ]+)+")`, "alpha # hash comment\nbeta"},
		{"dash", `(parser '("alpha" "beta" $) "accepted" "^(?:--[^\\r\\n]*[\\r\\n]|[\\r\\n\\t ]+)+")`, "alpha -- dash comment\nbeta"},
	}
	for _, test := range cases {
		value := Eval(Read(test.name+" root grammar", test.grammar, true), environment)
		environment.Vars[Symbol(test.name)] = value
		if got := value.Parser().Execute(test.input, environment); got.String() != "accepted" {
			t.Fatalf("interpreted %s root returned %s", test.name, String(got))
		}
	}
	jitCompileEnvironmentParsers(environment)
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			parser := environment.Vars[Symbol(test.name)].Parser()
			if parser.Compiled == nil || parser.JITProgram == nil {
				t.Fatal("root grammar did not compile")
			}
			defer func() {
				if failure := recover(); failure != nil {
					t.Fatalf("compiled root rejected its own whitespace: %v", failure)
				}
			}()
			if got := parser.Execute(test.input, environment); got.String() != "accepted" {
				t.Fatalf("compiled root returned %s", String(got))
			}
		})
	}
}

func TestJITParserNestedRuleKeepsStandaloneWhitespace(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	leafEnvironment := &Env{Vars: make(Vars), Outer: &Globalenv}
	leaf := Eval(Read("standalone leaf grammar", `(parser '("alpha" "beta") "accepted")`, true), leafEnvironment)
	leafEnvironment.Vars[Symbol("leaf")] = leaf
	rootEnvironment := &Env{Vars: make(Vars), Outer: leafEnvironment}
	root := Eval(Read("comment root grammar", `(parser '((define result leaf) $) result "^(?:#[^\\r\\n]*[\\r\\n]|[\\r\\n\\t ]+)+")`, true), rootEnvironment)
	rootEnvironment.Vars[Symbol("root")] = root
	const input = "alpha # inherited comment\nbeta"
	if got := root.Parser().Execute(input, rootEnvironment); got.String() != "accepted" {
		t.Fatalf("interpreted nested parser returned %s", String(got))
	}
	jitCompileEnvironmentParsers(rootEnvironment)
	if root.Parser().Compiled == nil || root.Parser().JITProgram == nil {
		t.Fatal("calling root grammar did not compile")
	}
	if got := root.Parser().Execute(input, rootEnvironment); got.String() != "accepted" {
		t.Fatalf("compiled nested parser returned %s", String(got))
	}
	// A referenced rule inherits the caller's scanner during that invocation.
	// Its independent public entry must still use its own default whitespace.
	jitCompileEnvironmentParsers(leafEnvironment)
	if leaf.Parser().Compiled == nil || leaf.Parser().JITProgram == nil {
		t.Fatal("standalone leaf grammar did not compile")
	}
	if got := leaf.Parser().Execute("alpha beta", leafEnvironment); got.String() != "accepted" {
		t.Fatalf("compiled standalone parser returned %s", String(got))
	}
	rejected := false
	func() {
		defer func() { rejected = recover() != nil }()
		leaf.Parser().Execute(input, leafEnvironment)
	}()
	if !rejected {
		t.Fatal("standalone parser borrowed its caller's comment whitespace")
	}
	if got := root.Parser().Execute(input, rootEnvironment); got.String() != "accepted" {
		t.Fatalf("standalone compilation changed the calling root: %s", String(got))
	}
}

func TestJITParserGrammarSpillsWideGeneratorCaptures(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	parserValue := Eval(Read("wide jit parser grammar", `(parser '(
		(define a (regex "[a-z]+" false false)) ","
		(define b (regex "[a-z]+" false false)) ","
		(define c (regex "[a-z]+" false false)) ","
		(define d (regex "[a-z]+" false false)) ","
		(define e (regex "[a-z]+" false false)) ","
		(define f (regex "[a-z]+" false false)) ","
		(define g (regex "[a-z]+" false false)) ","
		(define h (regex "[a-z]+" false false)) $)
		(list a b c d e f g h) "")`, true), environment)
	environment.Vars[Symbol("wide_parser")] = parserValue
	parser := parserValue.Parser()
	want := parser.Execute("a,b,c,d,e,f,g,h", environment)

	jitCompileEnvironmentParsers(environment)
	if parser.Compiled == nil {
		t.Fatal("wide parser grammar was not compiled")
	}
	got := parser.Execute("a,b,c,d,e,f,g,h", environment)
	if !Equal(got, want) {
		t.Fatalf("compiled wide parser returned %s, want %s", String(got), String(want))
	}
}

func TestJITParserTemplatesFuseNamedCaptures(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (input) (begin
		(define word (parser (regex "[a-z]+" false false)))
		((parser '((define first word) "," (define second word) $)
			(list first second) "") input)))`)
	requireNoDynamicJITCalls(t, compiled)
	got := compiled.Proc().Compiled.Call(NewString("alpha,beta"))
	want := NewSlice([]Scmer{NewString("alpha"), NewString("beta")})
	if got.GetTag() != tagSlice || !Equal(got, want) {
		t.Fatalf("fused parser returned tag=%d aux=%x, want %s; body=%s", got.GetTag(), got.aux, String(want), SerializeToString(compiled.Proc().Body, &Globalenv))
	}
}

func TestJITParserRuleActionKeepsCursorForTrailingComments(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (scope input) (begin
		(define word (parser (regex "[a-z]+" false true)))
		((parser '((? (define qualifier word) ".") (define name word))
			(list (if (or (nil? qualifier) (equal?? qualifier "local")) scope qualifier) name)) input)))`)
	for _, tc := range []struct{ scope, input, owner, name string }{
		{"west", "local.alpha", "west", "alpha"},
		{"east", "beta /* end */", "east", "beta"},
		{"north", "other.gamma/* end */ ", "other", "gamma"},
		{"south", "local /* gap */ . delta /* tail */", "south", "delta"},
	} {
		got := Apply(compiled, NewString(tc.scope), NewString(tc.input))
		want := NewSlice([]Scmer{NewString(tc.owner), NewString(tc.name)})
		if !Equal(got, want) {
			t.Fatalf("parse %q: got %s, want %s", tc.input, String(got), String(want))
		}
	}
}

func TestJITParserGeneratorKeepsNestedCaptureListsDistinct(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (input) (begin
		(define word (parser (regex "[a-z]+" false false)))
		((parser '(
			(define column word) ":" (define kind word)
			(define dimensions (parser empty '((quote list))))
			(define typeparams (parser empty (list)))
			$)
			'((quote list) "column" column kind dimensions (cons (quote list) typeparams)) "") input)))`)
	requireNoDynamicJITCalls(t, compiled)
	got := compiled.Proc().Compiled.Call(NewString("username:text"))
	want := NewSlice([]Scmer{
		NewSymbol("list"), NewString("column"), NewString("username"), NewString("text"),
		NewSlice([]Scmer{NewSymbol("list")}), NewSlice([]Scmer{NewSymbol("list")}),
	})
	if !Equal(got, want) {
		t.Fatalf("fused parser returned %s, want %s", String(got), String(want))
	}
}

func TestJITParserGeneratorReadsAncestorAndOuterScopes(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (input prefix) (begin
		(define word (parser (regex "[a-z]+" false false)))
		((parser '(
			(define left word) ":"
			(define nested (parser '((define right word))
				(list prefix left right) ""))
			$)
			nested "") input)))`)
	requireNoDynamicJITCalls(t, compiled)
	got := compiled.Proc().Compiled.Call(NewString("alpha:beta"), NewString("scope"))
	want := NewSlice([]Scmer{NewString("scope"), NewString("alpha"), NewString("beta")})
	if !Equal(got, want) {
		t.Fatalf("nested generator returned %s, want %s", String(got), String(want))
	}
}

func TestJITParserRecursiveRightBranchKeepsOptionalBindings(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (input) (begin
		(define word (parser (regex "[A-Z]" false true)))
		(define combine (lambda (left right) (list left right)))
		(define core (parser '(
			(define value word)
			(? (atom "WHERE" true) (define condition word))
			(? (atom "ORDER" true) (define order word))
			(? (atom "LIMIT" true) (define limit word)))
			(list value condition order limit)))
		(define select (parser (or
			(parser '((define left core) (atom "UNION" true) (define right select))
				(combine left right))
			core)))
		((parser (define command select) command) input)))`)
	requireNoDynamicJITCalls(t, compiled)
	got := compiled.Proc().Compiled.Call(NewString("A UNION B WHERE C ORDER D LIMIT E"))
	want := NewSlice([]Scmer{
		NewSlice([]Scmer{NewString("A"), NewNil(), NewNil(), NewNil()}),
		NewSlice([]Scmer{NewString("B"), NewString("C"), NewString("D"), NewString("E")}),
	})
	if !Equal(got, want) {
		t.Fatalf("recursive parser returned %s, want %s", String(got), String(want))
	}
}

func TestJITParserUnicodeClass(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	parserValue := Eval(Read(t.Name(), `(parser (regex "[\\p{L}]+" false false))`, true), environment)
	environment.Vars[Symbol("unicode_parser")] = parserValue
	jitCompileEnvironmentParsers(environment)
	if got := parserValue.Parser().Execute("Grüße", environment); got.String() != "Grüße" {
		t.Fatalf("Unicode terminal: %v", got)
	}
}

func TestJITParserManyUnicodeTerminalsReleaseInput(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	for i := 1; i <= 32; i++ {
		source := fmt.Sprintf(`(parser (regex "[\\p{L}]{%d}" false false))`, i)
		environment.Vars[Symbol(fmt.Sprintf("unicode_%d", i))] = Eval(Read(t.Name(), source, true), environment)
	}
	jitCompileEnvironmentParsers(environment)
	for i := 1; i <= 32; i++ {
		value := strings.Repeat("é", i)
		parser := environment.Vars[Symbol(fmt.Sprintf("unicode_%d", i))].Parser()
		if got := parser.Execute(value, environment); got.String() != value {
			t.Fatalf("Unicode terminal %d: %v", i, got)
		}
	}
}

func TestJITParserInputRepresentations(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	const parserName = "jit_test_parser_input_entry"
	parser := Eval(Read(t.Name(), `(parser '((define text (regex "(?s).*" false false)) $) text "")`, true), &Globalenv)
	Globalenv.Vars[Symbol(parserName)] = parser
	defer delete(Globalenv.Vars, Symbol(parserName))
	static := compileJITExpressionTestProc(t, `(lambda (input) (jit_test_parser_input_entry input))`)
	template := compileJITExpressionTestProc(t, `(lambda (input marker)
		((parser '((define text (regex "(?s).*" false false)) $) (list text marker) "") input))`)
	raw := "alpha"
	packed := []byte{0x12, 0x34}
	buffer, offsets := BuildStringConcatBuffer([]string{"shared-first", "shared-second"})
	inputs := []struct {
		name  string
		value Scmer
	}{
		{"plain", NewString(raw)},
		{"empty", NewString("")},
		{"cstring-raw", NewCString(unsafe.StringData(raw), 0, 0, len(raw))},
		{"cstring-packed", NewCString(&packed[0], 11, 0, 4)},
		{"bstring-standard", NewBString(unsafe.StringData(raw), len(raw), false, false)},
		{"bstring-url-unpadded", NewBString(&packed[0], len(packed), true, true)},
		{"concat-first", NewBufferString(buffer, offsets[0])},
		{"concat-second", NewBufferString(buffer, offsets[1])},
		{"symbol", NewSymbol("alpha")},
		{"nil", NewNil()},
		{"boolean", NewBool(true)},
		{"integer", NewInt(1234)},
		{"integer-low-byte-one", NewInt(1)},
		{"integer-wide-low-byte-one", NewInt(257)},
		{"float", NewFloat(12.5)},
		{"list", NewSlice([]Scmer{NewString("alpha"), NewInt(2)})},
	}
	marker := NewString("kept")
	for _, input := range inputs {
		t.Run(input.name, func(t *testing.T) {
			// The public parser receiver converts with String too, including the
			// storage-installed CString decoder when that package owns the codec.
			want := parser.Parser().Execute(String(input.value), &Globalenv)
			if got := Apply(static, input.value); !Equal(got, want) {
				t.Fatalf("static parser = %s, interpreted receiver = %s", String(got), String(want))
			}
			wantTemplate := NewSlice([]Scmer{want, marker})
			if got := Apply(template, input.value, marker); !Equal(got, wantTemplate) {
				t.Fatalf("template parser = %s, want %s", String(got), String(wantTemplate))
			}
		})
	}
	// The compiled public receiver enters the third shared parser emitter.
	jitCompileParserRoots(&Globalenv, []*ScmParser{parser.Parser()})
	if parser.Parser().Compiled == nil {
		t.Fatal("public parser entry was not compiled")
	}
	for _, input := range inputs {
		if got := parser.Parser().Execute(String(input.value), &Globalenv); got.String() != String(input.value) {
			t.Fatalf("compiled public receiver changed %s input: %s", input.name, String(got))
		}
	}
}

func TestJITParserNormalizedInputSurvivesActionsAndResultGC(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	compiled := compileJITExpressionTestProc(t, `(lambda (produce collect marker)
		((parser '((parser empty (collect)) (define text (regex "(?s).*" false false)) $)
			(list text marker) "") (produce)))`)
	for round := 0; round < 8; round++ {
		for _, representation := range []string{"plain", "cstring", "bstring", "concat"} {
			t.Run(fmt.Sprintf("%s/%d", representation, round), func(t *testing.T) {
				var want string
				produced, collected := 0, 0
				produce := NewFunc(func(...Scmer) Scmer {
					text := strings.Repeat(fmt.Sprintf("input-%d-", round), 1024)
					produced++
					var input Scmer
					switch representation {
					case "plain":
						input = NewString(text)
					case "cstring":
						input = NewCString(unsafe.StringData(text), 0, 0, len(text))
					case "bstring":
						input = NewBString(unsafe.StringData(text), len(text), false, false)
					case "concat":
						buffer, offsets := BuildStringConcatBuffer([]string{text + "first", text + "second"})
						input = NewBufferString(buffer, offsets[1])
					}
					want = strings.Clone(String(input))
					return input
				})
				collect := NewFunc(func(...Scmer) Scmer {
					collected++
					runtime.GC()
					_ = growJITCallbackTestStack(64)
					return NewBool(true)
				})
				marker := NewString(fmt.Sprintf("result-%d", round))
				got := Apply(compiled, produce, collect, marker)
				runtime.GC()
				values := got.Slice()
				if produced != 1 || collected != 1 || len(values) != 2 || values[0].String() != want || !Equal(values[1], marker) {
					t.Fatalf("input/result lifetime changed: produced=%d collected=%d got=%s", produced, collected, String(got))
				}
			})
		}
	}
}
