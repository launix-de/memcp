// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import "testing"

func TestOptimizedNamedCallUsesItsLexicalCallable(t *testing.T) {
	for _, name := range []string{"+", "list"} {
		t.Run(name, func(t *testing.T) {
			// eval requires the parameter to keep its source name. Its call
			// must not borrow a same-spelled global's fold or return contract.
			source := "(lambda (" + name + ") (begin (eval 'true) (" + name + " 1 2)))"
			value := Eval(Optimize(Read(t.Name(), source, true), &Globalenv, nil), &Globalenv)
			calls := 0
			callback := NewFunc(func(args ...Scmer) Scmer {
				calls++
				if len(args) != 2 || !Equal(args[0], NewInt(1)) || !Equal(args[1], NewInt(2)) {
					t.Fatalf("lexical arguments changed: %s", String(NewSlice(args)))
				}
				return NewString("lexical-result")
			})
			if got := Apply(value, callback); got.String() != "lexical-result" || calls != 1 {
				t.Fatalf("native declaration replaced the local callable: %s, calls=%d", String(got), calls)
			}
		})
	}
}

func TestOptimizedClosedCallDoesNotUseGlobalDeclaration(t *testing.T) {
	calls := 0
	callback := NewFunc(func(args ...Scmer) Scmer {
		calls++
		return NewString("closed-result")
	})
	environment := &Env{Vars: Vars{Symbol("+"): callback}, Outer: &Globalenv}
	value := Eval(Optimize(Read(t.Name(), `(lambda () (+ 1 2))`, true), environment, nil), environment)
	if got := Apply(value); got.String() != "closed-result" || calls != 1 {
		t.Fatalf("global fold replaced a closed local callable: %s, calls=%d", String(got), calls)
	}
}

func TestOptimizedUnshadowedNativeCallRetainsResult(t *testing.T) {
	value := Eval(Optimize(Read(t.Name(), `(lambda () (+ 1 2))`, true), &Globalenv, nil), &Globalenv)
	if got := Apply(value); !Equal(got, NewInt(3)) {
		t.Fatalf("unshadowed native result changed: %s", String(got))
	}
}

func TestCallbackReturnFlowUsesAllConsumerBindings(t *testing.T) {
	producer := Read(t.Name(), `(lambda () (list 1 2))`, true)
	for _, test := range []struct {
		name, consumer string
		parameter      int
		noEscape       bool
	}{
		{"local-quote", `(lambda (quote value) (quote value))`, 1, false},
		{"local-lambda", `(lambda (lambda value) (lambda value))`, 1, false},
		{"local-if", `(lambda (if value) (if value 1 2))`, 1, false},
		{"local-begin", `(lambda (begin value) (begin value 1))`, 1, false},
		{"locally-called-quote-binds-count", `(lambda (quote value retainer) (begin (quote (define count retainer)) (count value)))`, 1, false},
		{"locally-called-parser-binds-count", `(lambda (parser value retainer) (begin (parser (define count retainer)) (count value)))`, 1, false},
		{"runtime-retainer", `(lambda (count value) (count value))`, 1, false},
		{"global-count", `(lambda (value) (count value))`, 0, true},
		{"defined-retainer", `(lambda (retainer value) (begin (define count retainer) (count value)))`, 1, false},
		{"conditional-definition", `(lambda (retainer value) (begin (if true (define count retainer) true) (count value)))`, 1, false},
		{"reserve-binds-parent", `(lambda (value retainer) (begin (list (begin_mut (!begin (define count retainer) 0) 7)) (count value)))`, 0, false},
		{"reserve-body-is-local", `(lambda (value retainer) (begin (list (begin_mut 0 (define count retainer) 7)) (count value)))`, 0, true},
		{"child-scope-does-not-shadow-global", `(lambda (value) (begin (begin (define count 99) true) (count value)))`, 0, true},
		{"quoted-definition-is-data", `(lambda (value) (begin '(define count unknown) (count value)))`, 0, true},
		{"match-definition-targets-parent", `(lambda (retainer value) (begin (match 0 _ (define count retainer)) (count value)))`, 1, false},
		{"match-pattern-binds-callable", `(lambda (retainer value) (begin (match retainer count (count value)) true))`, 1, false},
		{"match-pattern-does-not-shadow-parent", `(lambda (value) (begin (match 0 count true) (count value)))`, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			consumer := Read(t.Name(), test.consumer, true)
			flow := CallbackReturnFlow(producer, consumer, test.parameter)
			if flow == nil || flow.NoEscape != test.noEscape {
				t.Fatalf("consumer callable ownership changed: flow=%+v, want NoEscape=%v", flow, test.noEscape)
			}
		})
	}
	// An actual native function value is already resolved, even when a formal
	// has the same spelling. Its real NoEscape contract remains available.
	consumer := NewSlice([]Scmer{NewSymbol("lambda"),
		NewSlice([]Scmer{NewSymbol("count"), NewSymbol("value")}),
		NewSlice([]Scmer{Globalenv.Vars[Symbol("count")], NewSymbol("value")})})
	if flow := CallbackReturnFlow(producer, consumer, 1); flow == nil || !flow.NoEscape {
		t.Fatalf("literal native count lost its actual contract: %+v", flow)
	}
}

func TestNativeQuoteRemainsDataUnderLocalShadow(t *testing.T) {
	producer := Read(t.Name(), `(lambda () (list 1 2))`, true)
	consumer := NewSlice([]Scmer{compilerSpecialForm("lambda"),
		NewSlice([]Scmer{NewSymbol("quote"), NewSymbol("value")}),
		NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol("value")})})
	if flow := CallbackReturnFlow(producer, consumer, 1); flow == nil || !flow.NoEscape {
		t.Fatalf("native quote evaluated its operand under a local shadow: %+v", flow)
	}
}

func TestClosedQuoteCountsNumberedOperands(t *testing.T) {
	local := &Env{Vars: Vars{"quote": NewFunc(func(args ...Scmer) Scmer { return args[0] })}, Outer: &Globalenv}
	body := NewSlice([]Scmer{NewSymbol("quote"), NewNthLocalVar(0)})
	scope := optimizerLexicalScope(body, local, nil, nil)
	uses, captured, consumed := procParameterOwnershipUses(body, 1, local, scope)
	if uses[0] != 1 || captured[0] || consumed[0] {
		t.Fatalf("runtime argument was mistaken for quoted data: %v %v %v", uses, captured, consumed)
	}
}

func TestCallbackReturnFlowRejectsAnActualRuntimeRetainer(t *testing.T) {
	producerCode := Read(t.Name(), `(lambda () (list "owned" 17))`, true)
	consumerCode := Read(t.Name(), `(lambda (count value) (count value))`, true)
	flow := CallbackReturnFlow(producerCode, consumerCode, 1)
	if flow == nil || flow.NoEscape {
		t.Fatal("unknown local count borrowed global count's NoEscape")
	}
	value := Apply(Eval(producerCode, &Globalenv))
	var retained Scmer
	retainer := NewFunc(func(args ...Scmer) Scmer {
		retained = args[0]
		return NewString("kept")
	})
	if got := Apply(Eval(consumerCode, &Globalenv), retainer, value); got.String() != "kept" || !Equal(retained, value) {
		t.Fatalf("runtime retention/result changed: got=%s retained=%s", String(got), String(retained))
	}
}

func TestCallbackReturnFlowResolvesProjectionCallables(t *testing.T) {
	producer := Read(t.Name(), `(lambda () (list (list 1 2) 3))`, true)
	for _, test := range []struct {
		name, consumer string
		parameter      int
		noEscape       bool
	}{
		{"local-projection-can-retain-root", `(lambda (car value) (begin (car value) true))`, 1, false},
		{"global-projection-discarded", `(lambda (value) (begin (car value) true))`, 0, true},
		{"defined-projection-can-retain-root", `(lambda (retainer value) (begin (define car retainer) (car value) true))`, 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			flow := CallbackReturnFlow(producer, Read(t.Name(), test.consumer, true), test.parameter)
			if flow == nil || flow.NoEscape != test.noEscape {
				t.Fatalf("projection borrowed another callable's contract: %+v, want NoEscape=%v", flow, test.noEscape)
			}
		})
	}
	flow := CallbackReturnFlow(producer, Read(t.Name(), `(lambda (value) (car value))`, true), 0)
	if flow == nil || !flow.NoEscape || flow.Keys["0"] == nil || flow.Keys["0"].NoEscape {
		t.Fatalf("resolved projection must retain only its returned child: %+v", flow)
	}
}

func TestCallbackReturnFlowResolvesProducerConstructors(t *testing.T) {
	consumer := Read(t.Name(), `(lambda (value) (count value))`, true)
	for _, test := range []struct {
		name, producer string
		kind           string
		transfer       bool
	}{
		{"global-list-is-a-constructor", `(lambda () (list 1 2))`, "list", true},
		{"local-list-is-unknown", `(lambda (list) (list 1 2))`, "any", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			flow := CallbackReturnFlow(Read(t.Name(), test.producer, true), consumer, 0)
			if flow == nil || flow.Kind != test.kind || flow.Transfer != test.transfer {
				t.Fatalf("constructor ownership changed: %+v, want kind=%s transfer=%v", flow, test.kind, test.transfer)
			}
		})
	}
	producer := NewSlice([]Scmer{NewSymbol("lambda"),
		NewSlice([]Scmer{NewSymbol("list")}),
		NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], NewInt(1), NewInt(2)})})
	if flow := CallbackReturnFlow(producer, consumer, 0); flow == nil || flow.Kind != "list" || !flow.Transfer {
		t.Fatalf("literal native list lost its actual constructor contract: %+v", flow)
	}
}

func TestLexicalCallMetadataDoesNotProjectAnotherCallable(t *testing.T) {
	child := &TypeDescriptor{Kind: "string", Transfer: true, Length: UnknownLength}
	expression := NewSlice([]Scmer{NewSymbol("car"), NewSymbol("value")})
	for _, test := range []struct {
		name     string
		local    bool
		callable Scmer
	}{
		{"global-car", false, NewSymbol("car")},
		{"local-car", true, NewSymbol("car")},
		{"literal-car-under-shadow", true, Globalenv.Vars[Symbol("car")]},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := newOptimizerMetainfo()
			meta.variableTypes[Symbol("value")] = &TypeDescriptor{Kind: "list", Keys: map[string]*TypeDescriptor{"0": child}}
			if test.local {
				meta.variableReplacement[Symbol("car")] = optimizerReplacement{value: NewSymbol("car")}
			}
			call := expression.Slice()
			call = append([]Scmer(nil), call...)
			call[0] = test.callable
			got := optimizerExpressionDescriptor(NewSlice(call), &Globalenv, &meta)
			wantChild := !test.local || !test.callable.IsSymbol()
			if (got == child) != wantChild || (!wantChild && got != nil) {
				t.Fatalf("projection contract came from a different callable: got=%+v wantChild=%v", got, wantChild)
			}
		})
	}
}

func TestProcOwnershipUsesItsActualCallableBinding(t *testing.T) {
	body := NewSlice([]Scmer{NewSymbol("begin"),
		NewSlice([]Scmer{NewSymbol("append"), NewNthLocalVar(0), NewInt(1)}), NewBool(true)})
	local := &Env{Vars: Vars{Symbol("append"): NewFunc(func(args ...Scmer) Scmer { return NewBool(true) })}, Outer: &Globalenv}
	for _, test := range []struct {
		name     string
		env      *Env
		params   []Scmer
		consumes bool
	}{
		{"global-append", &Globalenv, nil, true},
		{"closed-append", local, nil, false},
		{"named-runtime-append", &Globalenv, []Scmer{NewSymbol("append")}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope := optimizerLexicalScope(body, test.env, nil, test.params)
			uses, captured, consumed := procParameterOwnershipUses(body, 1, test.env, scope)
			if uses[0] != 1 || captured[0] || consumed[0] != test.consumes {
				t.Fatalf("ownership contract came from a different callable: uses=%v captured=%v consumed=%v", uses, captured, consumed)
			}
		})
	}
}

func TestListShapeMetadataUsesActualConstructorBindings(t *testing.T) {
	meta := newOptimizerMetainfo()
	emptyCall := Read(t.Name(), `(list)`, true)
	closed := &Env{Vars: Vars{Symbol("list"): NewFunc(func(args ...Scmer) Scmer {
		return NewSlice([]Scmer{NewString("not-empty")})
	})}, Outer: &Globalenv}
	if !optimizerEmptyListLiteral(emptyCall, &Globalenv, &meta) {
		t.Fatal("global list constructor lost its empty neutral contract")
	}
	if optimizerEmptyListLiteral(emptyCall, closed, &meta) {
		t.Fatal("closed callable named list was mistaken for an empty neutral")
	}
	if !optimizerEmptyListLiteral(Read(t.Name(), `(quote ())`, true), closed, &meta) {
		t.Fatal("a quoted empty list must not depend on callable bindings")
	}
	// The reader expands apostrophe-parenthesis into an executable list call.
	// It must keep the actual lexical constructor rather than borrow quote's
	// inert-data contract merely because the source spelling looks quoted.
	if optimizerEmptyListLiteral(Read(t.Name(), `'()`, true), closed, &meta) {
		t.Fatal("apostrophe list syntax lost its actual lexical constructor")
	}
	typed := newOptimizerMetainfo()
	typed.variableTypes[Symbol("list")] = &TypeDescriptor{Kind: "func", Length: UnknownLength}
	if optimizerEmptyListLiteral(emptyCall, &Globalenv, optimizerLexicalScope(NewNil(), &Globalenv, &typed, nil)) {
		t.Fatal("a known typed lexical binding was lost while entering a nested descriptor walk")
	}
	reducer := Read(t.Name(), `(lambda (acc pair) (set_assoc acc (car pair) (cadr pair)))`, true)
	for _, test := range []struct {
		name, mapper string
		eligible     bool
	}{
		{"global-pair-constructor", `(lambda (index value) (list index value))`, true},
		{"runtime-pair-callable", `(lambda (index list) (list index list))`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, eligible := optimizeIndexedAssocFold(Read(t.Name(), test.mapper, true), reducer, emptyCall, &Globalenv, &meta)
			if eligible != test.eligible {
				t.Fatalf("mapper constructor ownership changed: eligible=%v want=%v", eligible, test.eligible)
			}
		})
	}
}

func TestNoEscapeReturnRewriteUsesTheActualConstructor(t *testing.T) {
	consumerCode := Read(t.Name(), `(lambda (value) (count value))`, true)
	for _, name := range []string{"auto-local-list", "explicit-local-list", "global-list", "literal-native-list"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			callback := NewFunc(func(args ...Scmer) Scmer {
				calls++
				if len(args) != 2 || !Equal(args[0], NewInt(1)) || !Equal(args[1], NewInt(2)) {
					t.Fatalf("local constructor arguments changed: %s", String(NewSlice(args)))
				}
				return NewSlice([]Scmer{NewInt(7), NewInt(8), NewInt(9)})
			})
			producerCode := Read(t.Name(), `(lambda (list) (list 1 2))`, true)
			argument := callback
			want := NewSlice([]Scmer{NewInt(7), NewInt(8), NewInt(9)})
			wantCalls := 1
			switch name {
			case "explicit-local-list":
				producerCode = Read(t.Name(), `(lambda (list) (list 1 2) 1)`, true)
			case "global-list":
				producerCode = Read(t.Name(), `(lambda (value) (list value 2))`, true)
				argument = NewInt(11)
				want = NewSlice([]Scmer{NewInt(11), NewInt(2)})
				wantCalls = 0
			case "literal-native-list":
				producerCode = NewSlice([]Scmer{NewSymbol("lambda"),
					NewSlice([]Scmer{NewSymbol("list")}),
					NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], NewInt(1), NewInt(2)})})
				want = NewSlice([]Scmer{NewInt(1), NewInt(2)})
				wantCalls = 0
			}
			flow := CallbackReturnFlow(producerCode, consumerCode, 0)
			if flow == nil || !flow.NoEscape {
				t.Fatalf("global count lost its actual no-escape consumer contract: %+v", flow)
			}
			meta := newOptimizerMetainfo()
			meta.pendingCallbackReturn = flow
			optimized, _ := OptimizeEx(producerCode, &Globalenv, &meta, true)
			actual := Apply(Eval(optimized, &Globalenv), argument)
			if !Equal(actual, want) || calls != wantCalls {
				t.Fatalf("pre-body rewrite replaced the actual constructor: got=%s calls=%d want=%s calls=%d", String(actual), calls, String(want), wantCalls)
			}
			count := Apply(Eval(consumerCode, &Globalenv), actual)
			if !Equal(count, NewInt(int64(len(want.Slice())))) {
				t.Fatalf("actual consumer observed the wrong constructor result: %s", String(count))
			}
		})
	}
}

func TestCallableDeclarationsKeepResolvedSpecialFormIdentity(t *testing.T) {
	literal := Globalenv.Vars[Symbol("quote")]
	native := DeclarationForValue(literal)
	if literal.GetTag() != tagSpecialForm || native == nil || !native.IsSpecialForm {
		t.Fatal("quote must be an actual registered native special form")
	}
	for _, test := range []struct {
		name   string
		value  Scmer
		shadow bool
		want   *Declaration
	}{
		{"literal-under-shadow", literal, true, native},
		{"wrapped-literal-under-shadow", NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 1, value: literal}), true, native},
		{"unshadowed-source", NewSymbol("quote"), false, native},
		{"runtime-source", NewSymbol("quote"), true, nil},
		{"legacy-runtime-source", NewAny(Symbol("quote")), true, nil},
		{"ordinary-runtime-source", NewSymbol("+"), true, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := newOptimizerMetainfo()
			context := &JITContext{}
			if test.shadow {
				for _, name := range []Symbol{"quote", "+"} {
					meta.variableReplacement[name] = optimizerReplacement{value: NewSymbol(string(name))}
				}
				context.Env = &JITEnv{Vars: map[Symbol]JITValueDesc{
					"quote": {Loc: LocInputPair, Type: JITTypeUnknown, StackOff: 0},
					"+":     {Loc: LocInputPair, Type: JITTypeUnknown, StackOff: 1},
				}}
			}
			if got := optimizerCallDeclaration(test.value, &Globalenv, &meta); got != test.want {
				t.Fatalf("optimizer declaration changed actual callable identity: got=%p want=%p", got, test.want)
			}
			if got := jitCallDeclaration(context, test.value, context.Env); got != test.want {
				t.Fatalf("JIT declaration changed actual callable identity: got=%p want=%p", got, test.want)
			}
		})
	}
	if _, named := callableReferenceSymbol(literal); named {
		t.Fatal("a literal special form must not select a same-spelled recursive source binding")
	}
}

func TestOptimizedLiteralSpecialFormIgnoresSameNamedParameter(t *testing.T) {
	quoted := NewSlice([]Scmer{NewSymbol("error"), NewString("quoted operand must not execute")})
	code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("quote")}),
		NewSlice([]Scmer{Globalenv.Vars[Symbol("quote")], quoted})})
	calls := 0
	callback := NewFunc(func(args ...Scmer) Scmer {
		calls++
		return NewInt(99)
	})
	value := Eval(Optimize(code, &Globalenv, nil), &Globalenv)
	if got := Apply(value, callback); !Equal(got, quoted) || calls != 0 {
		t.Fatalf("literal quote used the formal or evaluated its operand: got=%s calls=%d", String(got), calls)
	}
	if got := Eval(Optimize(Read(t.Name(), `(quote 37)`, true), &Globalenv, nil), &Globalenv); !Equal(got, NewInt(37)) {
		t.Fatalf("unshadowed source quote changed: %s", String(got))
	}
}

func TestCallableDeclarationsResolveActualEnvironmentBindings(t *testing.T) {
	native := Globalenv.Vars[Symbol("+")]
	for _, test := range []struct {
		name  string
		value Scmer
		want  *Declaration
	}{
		{"native-alias", native, nil},
		{"runtime-callback", NewFunc(func(args ...Scmer) Scmer { return NewInt(91) }), nil},
		{"native-spelling-is-data", NewString("+"), nil},
		{"false-is-not-a-callable", NewBool(false), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			environment := &Env{Vars: Vars{Symbol("produce"): test.value}, Outer: &Globalenv}
			meta := newOptimizerMetainfo()
			context := &JITContext{RuntimeEnv: NewAny(environment)}
			if got := optimizerCallDeclaration(NewSymbol("produce"), environment, &meta); got != test.want {
				t.Fatalf("optimizer ignored actual environment binding: got=%p want=%p", got, test.want)
			}
			if got := jitCallDeclaration(context, NewSymbol("produce"), context.Env); got != test.want {
				t.Fatalf("JIT ignored actual environment binding: got=%p want=%p", got, test.want)
			}
		})
	}
}

func TestCallableDeclarationsRetainResolvedNativeReplacementAcrossScopes(t *testing.T) {
	native := Globalenv.Vars[Symbol("+")]
	declaration := DeclarationForValue(native)
	for _, depth := range []int{0, 1, 3} {
		meta := newOptimizerMetainfo()
		meta.variableReplacement[Symbol("produce")] = optimizerReplacement{value: native, outerDepth: depth}
		if got := optimizerCallDeclaration(NewSymbol("produce"), &Globalenv, &meta); got != declaration {
			t.Fatalf("resolved native identity lost across depth %d: got=%p want=%p", depth, got, declaration)
		}
		meta.variableReplacement[Symbol("produce")] = optimizerReplacement{value: NewNthLocalVar(0), outerDepth: depth}
		if got := optimizerCallDeclaration(NewSymbol("produce"), &Globalenv, &meta); got != nil {
			t.Fatalf("numbered runtime callable borrowed global declaration at depth %d", depth)
		}
	}
}

func TestOptimizerSharedCallNodeKeepsEachLexicalOccurrence(t *testing.T) {
	for _, name := range []string{"callable-head", "native-argument"} {
		t.Run(name, func(t *testing.T) {
			var shared Scmer
			parameter := NewSymbol("callback")
			argument := NewFunc(func(args ...Scmer) Scmer { return NewString("outer-value") })
			want := NewString("outer-value")
			if name == "callable-head" {
				shared = NewSlice([]Scmer{parameter, NewInt(7)})
			} else {
				parameter, argument, want = NewSymbol("value"), NewInt(7), NewInt(8)
				shared = NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], parameter, NewInt(1)})
			}
			inner := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("unrelated")}), shared})
			code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{parameter}),
				NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], shared, inner})})
			// The exact same shared call is deliberately visited first in the
			// outer frame, then inside a different lambda. Do not clone the fixture.
			result := Apply(Eval(Optimize(code, &Globalenv, nil), &Globalenv), argument)
			if !result.IsSlice() || len(result.Slice()) != 2 || !Equal(result.Slice()[0], want) {
				t.Fatalf("outer occurrence changed: %s", String(result))
			}
			if got := Apply(result.Slice()[1], NewBool(false)); !Equal(got, want) {
				t.Fatalf("nested occurrence lost its actual outer binding: got=%s want=%s", String(got), String(want))
			}
		})
	}
}

func TestOptimizerSharedSourceWrapperKeepsLexicalOccurrenceAndCoverage(t *testing.T) {
	previous := SettingsTrackSourceCoverage
	SettingsTrackSourceCoverage = true
	defer func() { SettingsTrackSourceCoverage = previous }()
	source := t.Name()
	shared := NewSourceInfo(SourceInfo{source: source, line: 1, col: 1,
		value: NewSlice([]Scmer{NewSymbol("callback"), NewInt(7)})})
	inner := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("unrelated")}), shared})
	code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("callback")}),
		NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], shared, inner})})
	optimized := Optimize(code, &Globalenv, nil)
	if covered, total := sourceCoverageCounts(source); covered != 0 || total != 1 {
		t.Fatalf("optimization changed source execution coverage: %d/%d", covered, total)
	}
	want := NewString("outer-value")
	callback := NewFunc(func(args ...Scmer) Scmer { return want })
	result := Apply(Eval(optimized, &Globalenv), callback)
	if !result.IsSlice() || len(result.Slice()) != 2 || !Equal(result.Slice()[0], want) {
		t.Fatalf("source-wrapped outer occurrence changed: %s", String(result))
	}
	if got := Apply(result.Slice()[1], NewBool(false)); !Equal(got, want) {
		t.Fatalf("source wrapper lost the nested outer binding: %s", String(got))
	}
	if covered, total := sourceCoverageCounts(source); covered != 1 || total != 1 {
		t.Fatalf("actual execution lost source-position coverage: %d/%d", covered, total)
	}
}

func TestDeclaredNativeMetadataBelongsToTheActualEnvironmentOwner(t *testing.T) {
	savedTitles := append([]string(nil), declaration_titles...)
	t.Cleanup(func() { declaration_titles = savedTitles })
	environment := &Env{Vars: make(Vars), Outer: &Globalenv}
	fn := func(args ...Scmer) Scmer { return NewInt(42) }
	name := t.Name()
	definition := &Declaration{Name: name, Fn: fn, Type: &TypeDescriptor{Kind: "func", Const: true, Return: &TypeDescriptor{Kind: "int"}}}
	Declare(environment, definition)
	t.Cleanup(func() { delete(declarations, name); delete(declarationsByFunction, FunctionIdentity(fn)) })
	symbol := Symbol(name)
	meta := newOptimizerMetainfo()
	if got := optimizerCallDeclaration(NewSymbol(name), environment, &meta); got != definition {
		t.Fatal("Go declaration lost its actual owner metadata")
	}
	value := environment.Vars[symbol]
	shadow := &Env{Vars: Vars{symbol: value}, Outer: environment}
	if got := optimizerCallDeclaration(NewSymbol(name), shadow, &meta); got != nil {
		t.Fatal("ordinary capture inherited its outer declaration record")
	}
	if got := jitCallDeclaration(&JITContext{RuntimeEnv: NewAny(environment)}, NewSymbol(name), nil); got != nil {
		t.Fatal("mutable non-global runtime binding was treated as immutable")
	}
	context := &JITContext{Env: &JITEnv{Vars: map[Symbol]JITValueDesc{symbol: {Loc: LocImm, Imm: value, Type: tagFunc}}}}
	if got := jitCallDeclaration(context, NewSymbol(name), context.Env); got != definition {
		t.Fatal("actual compiler-owned LocImm lost native metadata")
	}
	replacement := NewFunc(func(args ...Scmer) Scmer { return NewInt(91) })
	environment.Vars[symbol] = replacement
	if got := optimizerCallDeclaration(NewSymbol(name), environment, &meta); got != nil {
		t.Fatal("changed native value retained stale declaration metadata")
	}
	environment.Vars[symbol] = value
	// An ordinary assignment revokes provenance even when the value is equal.
	Eval(NewSlice([]Scmer{Globalenv.Vars[Symbol("define")], NewSymbol(name), value}), environment)
	if got := optimizerCallDeclaration(NewSymbol(name), environment, &meta); got != nil {
		t.Fatal("ordinary define retained Go declaration provenance")
	}
	DeclareInSection("General", environment, definition)
	if got := optimizerCallDeclaration(NewSymbol(name), environment, &meta); got != definition {
		t.Fatal("DeclareInSection did not restore explicit native registration")
	}
	specialName := name + "_special"
	special := &Declaration{Name: specialName, Type: &TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{{Kind: "any", Variadic: true}}, Return: &TypeDescriptor{Kind: "any"}}}
	DeclareSpecialForm(environment, special, specialQuote, jitEmitSpecialQuote)
	specialValue := environment.Vars[Symbol(specialName)]
	t.Cleanup(func() { delete(declarations, specialName); delete(specialFormNames, specialValue.ptr) })
	if optimizerCallDeclaration(NewSymbol(specialName), environment, &meta) != special {
		t.Fatal("Go special-form declaration did not register its actual value")
	}
	other := *definition
	declarations[name] = &other
	if got := optimizerCallDeclaration(NewSymbol(name), environment, &meta); got != nil {
		t.Fatal("replaced Declaration inherited stale registration identity")
	}
}

func TestOptimizerMutableSameSpellingNativeAliasRebinds(t *testing.T) {
	environment := &Env{Vars: Vars{Symbol("+"): Globalenv.Vars[Symbol("+")]}, Outer: &Globalenv}
	procedure := Eval(Optimize(Read(t.Name(), `(lambda () (+ 1 2))`, true), environment, nil), environment)
	if got := Apply(procedure); !Equal(got, NewInt(3)) {
		t.Fatalf("initial actual native alias changed: %s", String(got))
	}
	calls := 0
	environment.Vars[Symbol("+")] = NewFunc(func(args ...Scmer) Scmer { calls++; return NewString("rebound") })
	if got := Apply(procedure); got.String() != "rebound" || calls != 1 {
		t.Fatalf("mutable alias was folded from its former value: %s calls=%d", String(got), calls)
	}
}

func TestWithSessionPreservesOnlyUnchangedDeclaredNativeBindings(t *testing.T) {
	savedTitles := append([]string(nil), declaration_titles...)
	t.Cleanup(func() { declaration_titles = savedTitles })
	outer := &Env{Vars: make(Vars), Outer: &Globalenv}
	name := t.Name()
	fn := func(args ...Scmer) Scmer { return NewInt(17) }
	definition := &Declaration{Name: name, Fn: fn, Type: &TypeDescriptor{Kind: "func", Return: &TypeDescriptor{Kind: "int"}}}
	Declare(outer, definition)
	t.Cleanup(func() { delete(declarations, name); delete(declarationsByFunction, FunctionIdentity(fn)) })
	outer.Vars[Symbol("ordinary_alias")] = Globalenv.Vars[Symbol("+")]
	outer.Vars[Symbol("session")] = NewString("old-session")
	inspector := NewFuncEnv(func(env *Env, args ...Scmer) Scmer { return NewAny(env.FindRead(Symbol(name))) })
	procedure := NewProcStruct(Proc{Params: NewSlice(nil), Body: NewSlice([]Scmer{inspector}), En: outer})
	result := WithSession(NewString("fresh-session"), procedure)
	cloned, ok := result.Any().(*Env)
	if !ok || cloned == outer || cloned.Vars[Symbol("session")].String() != "fresh-session" || outer.Vars[Symbol("session")].String() != "old-session" {
		t.Fatal("session clone changed invocation or caller bindings")
	}
	meta := newOptimizerMetainfo()
	if optimizerCallDeclaration(NewSymbol(name), cloned, &meta) != definition {
		t.Fatal("trusted session clone lost unchanged declaration provenance")
	}
	if optimizerCallDeclaration(NewSymbol("ordinary_alias"), cloned, &meta) != nil {
		t.Fatal("session clone promoted an ordinary alias to a declaration")
	}
	delete(cloned.nativeDeclarations, Symbol(name))
	if optimizerCallDeclaration(NewSymbol(name), outer, &meta) != definition {
		t.Fatal("session clone shared its mutable metadata map with the caller")
	}
}

func TestOptimizerDoesNotRelocateMutableNativeAliasAcrossRebind(t *testing.T) {
	environment := &Env{Vars: Vars{Symbol("+"): Globalenv.Vars[Symbol("+")]}, Outer: &Globalenv}
	calls := 0
	environment.Vars[Symbol("rebind_alias")] = NewFunc(func(args ...Scmer) Scmer {
		environment.Vars[Symbol("+")] = NewFunc(func(args ...Scmer) Scmer { calls++; return NewInt(91) })
		return NewBool(true)
	})
	code := Read(t.Name(), `(lambda () (begin (define saved (+ 1 2)) (rebind_alias) saved))`, true)
	procedure := Eval(Optimize(code, environment, nil), environment)
	if got := Apply(procedure); !Equal(got, NewInt(3)) || calls != 0 {
		t.Fatalf("native alias evaluation moved across its rebind: result=%s calls=%d", String(got), calls)
	}
}

func TestConstantSchemeLeafInliningPreservesEffects(t *testing.T) {
	environment := newOptimizerTestEnv()
	calls := 0
	var observed Scmer
	environment.Vars[Symbol("lexical_constant_leaf_effect")] = NewFunc(func(args ...Scmer) Scmer {
		calls++
		observed = NewSlice(append([]Scmer(nil), args...))
		return args[0]
	})
	EvalAll(t.Name(), `(define lexical_constant_leaf_pair (lambda (a b) (list (lexical_constant_leaf_effect a) b)))`, environment)
	expression := Optimize(Read(t.Name(), `(count (lexical_constant_leaf_pair 1 2))`, true), environment, nil)
	got := Eval(expression, environment)
	if !Equal(got, NewInt(2)) || calls != 1 || !Equal(observed, NewSlice([]Scmer{NewInt(1)})) {
		t.Fatalf("constant leaf lost its actual effect/result: %s, calls=%d, observed=%s", String(got), calls, String(observed))
	}
}

func TestConstantSchemeLeafUsesRetainedFormalBinding(t *testing.T) {
	environment := newOptimizerTestEnv()
	EvalAll(t.Name(), `(define lexical_constant_leaf_name (lambda (a b) (list a b)))`, environment)
	expression := Optimize(Read(t.Name(), `(lambda (lexical_constant_leaf_name) (begin (eval (quote true)) (count (lexical_constant_leaf_name 1 2))))`, true), environment, nil)
	callback := Eval(expression, environment)
	calls := 0
	actual := NewFunc(func(args ...Scmer) Scmer {
		calls++
		if !Equal(NewSlice(args), NewSlice([]Scmer{NewInt(1), NewInt(2)})) {
			t.Fatalf("retained formal arguments changed: %s", String(NewSlice(args)))
		}
		return NewSlice([]Scmer{NewString("only")})
	})
	if got := Apply(callback, actual); !Equal(got, NewInt(1)) || calls != 1 {
		t.Fatalf("retained formal borrowed an environment helper: %s, calls=%d", String(got), calls)
	}
}

func TestCompilerCaptureSyntaxIgnoresUserNamesakes(t *testing.T) {
	parent := &Env{Vars: Vars{Symbol("captured"): NewInt(42)}, VarsNumbered: []Scmer{NewInt(41)}, Outer: &Globalenv}
	quoteCalls := 0
	frame := &Env{Vars: Vars{Symbol("outer"): NewBool(false), Symbol("quote"): NewFunc(func(...Scmer) Scmer {
		quoteCalls++
		return NewString("wrong quote")
	})}, Outer: parent}
	inert := NewSlice([]Scmer{NewSymbol("error"), NewString("must remain data")})
	got := NewSlice([]Scmer{
		Eval(jitLambdaCaptureReference(0, 1), frame),
		Eval(jitLambdaNamedCaptureReference(Symbol("captured"), 1), frame),
		Eval(NewSlice([]Scmer{compilerSpecialForm("quote"), inert}), frame),
	})
	want := NewSlice([]Scmer{NewInt(41), NewInt(42), inert})
	if !Equal(got, want) || quoteCalls != 0 {
		t.Fatalf("compiler capture syntax used a user binding: %s, quote calls=%d", String(got), quoteCalls)
	}
}

func TestCompilerConstantDataIgnoresQuoteFormal(t *testing.T) {
	procedure := Eval(Optimize(Read(t.Name(), `(lambda (quote) (produceN 40))`, true), &Globalenv, nil), &Globalenv)
	calls := 0
	shadow := NewFunc(func(...Scmer) Scmer { calls++; return NewString("wrong quote") })
	want := make([]Scmer, 40)
	for i := range want {
		want[i] = NewInt(int64(i))
	}
	if got := Apply(procedure, shadow); !Equal(got, NewSlice(want)) || calls != 0 {
		t.Fatalf("compiler constant data used quote formal: %s, calls=%d", String(got), calls)
	}
}

func TestCompilerConstantDataIgnoresListFormal(t *testing.T) {
	procedure := Eval(Optimize(Read(t.Name(), `(lambda (list) (produceN 2))`, true), &Globalenv, nil), &Globalenv)
	calls := 0
	shadow := NewFunc(func(...Scmer) Scmer { calls++; return NewString("wrong list") })
	want := NewSlice([]Scmer{NewInt(0), NewInt(1)})
	if got := Apply(procedure, shadow); !Equal(got, want) || calls != 0 {
		t.Fatalf("compiler constant data used list formal: %s, calls=%d", String(got), calls)
	}
}

func TestOwnershipSeesOuterReadUnderChildSyntaxShadow(t *testing.T) {
	call := func(items ...Scmer) Scmer { return NewSlice(items) }
	slot := NewNthLocalVar(0)
	read := call(compilerSpecialForm("outer"), NewInt(1), slot)
	for _, test := range []struct {
		name         string
		params, head Scmer
		captures     bool
	}{
		{"formal", call(NewSymbol("quote")), NewSymbol("quote"), true},
		{"local-lambda", call(NewSymbol("lambda")), NewSymbol("lambda"), true},
		{"real-quote", call(NewSymbol("quote")), compilerSpecialForm("quote"), false},
		{"unshadowed-quote", call(), NewSymbol("quote"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			child := call(compilerSpecialForm("lambda"), test.params, call(test.head, read))
			body := call(compilerSpecialForm("begin"), call(NewSymbol("append"), slot, NewInt(7)), child)
			scope := optimizerLexicalScope(body, &Globalenv, nil, nil)
			uses, captured, consumed := procParameterOwnershipUses(body, 1, &Globalenv, scope)
			wantUses := 1
			if test.captures {
				wantUses++
			}
			if uses[0] != wantUses || captured[0] != test.captures || !consumed[0] {
				t.Fatalf("unexpected parent ownership: uses=%v captured=%v consumed=%v", uses, captured, consumed)
			}
		})
	}
}

func TestOwnershipResolvesEachPatternArm(t *testing.T) {
	call := func(items ...Scmer) Scmer { return NewSlice(items) }
	slot := NewNthLocalVar(0)
	quote := NewSymbol("quote")
	invoke := call(quote, slot)
	for _, role := range []string{"match", "match_mut"} {
		for _, tt := range []struct {
			name string
			arms []Scmer
			want int
		}{
			{"local", []Scmer{quote, invoke}, 2},
			{"native", []Scmer{quote, call(compilerSpecialForm("quote"), slot)}, 1},
			{"other-arm-and-default", []Scmer{quote, invoke, NewSymbol("_"), invoke, invoke}, 2},
			{"both-arms", []Scmer{quote, invoke, quote, invoke}, 3},
			{"nested-eval", []Scmer{call(NewSymbol("list"), quote, call(NewSymbol("eval"), invoke)), NewInt(1)}, 2},
			{"pattern-literal", []Scmer{call(quote, slot), NewInt(1)}, 1},
		} {
			t.Run(role+"/"+tt.name, func(t *testing.T) {
				match := call(append([]Scmer{compilerSpecialForm(role), NewSymbol("callback")}, tt.arms...)...)
				body := call(compilerSpecialForm("begin"), call(NewSymbol("append"), slot, NewInt(7)), match)
				scope := optimizerLexicalScope(body, &Globalenv, nil, nil)
				uses, captured, consumed := procParameterOwnershipUses(body, 1, &Globalenv, scope)
				if uses[0] != tt.want || captured[0] || !consumed[0] {
					t.Fatalf("uses=%v want %d, captured=%v consumed=%v", uses, tt.want, captured, consumed)
				}
			})
		}
	}
}
