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

import "unsafe"

func jitStaticParserForExpr(ctx *JITContext, expr Scmer) (*ScmParser, bool) {
	for expr.IsSourceInfo() {
		expr = expr.SourceInfo().value
	}
	if expr.IsParser() && expr.Parser() != nil {
		return expr.Parser(), true
	}
	var desc JITValueDesc
	var found bool
	if expr.IsNthLocalVar() && ctx.Env != nil && !ctx.Env.DynamicRuntime && ctx.Env.RuntimeDepth == 0 {
		index := int(expr.NthLocalVar())
		if index >= 0 && index < len(ctx.Env.Numbered) {
			desc, found = ctx.Env.Numbered[index], true
		}
	} else if expr.IsSymbol() && ctx.Env != nil {
		desc, found = ctx.Env.Lookup(expr.Symbol())
	}
	if found && desc.Loc == LocImm && desc.Imm.IsParser() && desc.Imm.Parser() != nil {
		return desc.Imm.Parser(), true
	}
	return nil, false
}

func jitParserTemplateForExpr(ctx *JITContext, expr Scmer) (*JITParserTemplate, bool) {
	for expr.IsSourceInfo() {
		expr = expr.SourceInfo().value
	}
	if expr.IsNthLocalVar() && ctx.Env != nil && !ctx.Env.DynamicRuntime && ctx.Env.RuntimeDepth == 0 {
		index := int(expr.NthLocalVar())
		if index >= 0 && index < len(ctx.Env.Numbered) {
			desc := ctx.Env.Numbered[index]
			return desc.Parser, desc.Loc == LocParserTemplate && desc.Parser != nil
		}
	}
	items, ok := scmerSlice(expr)
	if !ok || len(items) == 0 {
		return nil, false
	}
	declaration := jitCallDeclaration(ctx, items[0], ctx.Env)
	if declaration == nil || declaration.SyntaxKind != SyntaxParser {
		return nil, false
	}
	if jitPlanRuntimeCaptures(ctx, ctx.Env, false).dynamic {
		panic("jit: reusable template requires static parser environment")
	}
	generator, whitespace := NewNil(), NewNil()
	if len(items) > 2 {
		generator = items[2]
	}
	if len(items) > 3 {
		whitespace = items[3]
	}
	var runtimeOuter *Env
	if ctx.RuntimeEnv.GetTag() == tagAny {
		runtimeOuter, _ = ctx.RuntimeEnv.Any().(*Env)
	}
	return &JITParserTemplate{
		Syntax: items[1], Generator: generator, Whitespace: whitespace,
		IgnoreResult: len(items) > 2, Outer: ctx.Env, RuntimeOuter: runtimeOuter,
	}, true
}

// jitParserInput establishes a flat, rooted text value once for the complete
// parser invocation. A rooted compressed value keeps its dictionary alive but
// is not a plain string header. In particular, Concat aux is an entry offset,
// CString aux carries its codec, and BString bytes still require Base64 text.
func jitParserInput(ctx *JITContext, input JITValueDesc) JITValueDesc {
	input = jitRootScmer(ctx, ctx.StabilizeForNested(input))
	if input.Loc == LocImm && input.Imm.GetTag() == tagString {
		input.Type = tagString
		return input
	}

	// Keep the incoming value intact and publish either edge into one dedicated
	// root. Inspect its actual Scmer tag: an integer's aux low byte is payload,
	// and a logical string annotation does not describe an encoded byte layout.
	off := ctx.AllocStack(16)
	ctx.PrepareScmerStackTarget(off)
	text := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: off, Rooted: true}
	ctx.EmitCopyScmerToDesc(&text, &input)
	text.Type = JITTypeUnknown
	plain := ctx.EmitTagEqualsBorrowed(&text, tagString, JITValueDesc{Loc: LocAny})
	// Both edges share the initialized text root and this scalar predicate.
	// Restore their allocator/root state after copying the slow result: its
	// result and callsite spills were never initialized on the plain edge.
	branchState := ctx.SnapshotAllocState()
	ctx.EmitCmpRegImm32(plain.Reg, 0)
	ready := ctx.ReserveLabel()
	ctx.EmitJump(CondNotEqual, ready)
	converted := JITEmitGoCallResults(ctx, GoFuncAddr(jitParserInputString), []JITValueDesc{text})[0]
	converted.Type, converted.Rooted = tagString, true
	ctx.EmitCopyScmerToDesc(&text, &converted)
	ctx.RestoreAllocState(branchState)
	ctx.MarkLabel(ready)
	ctx.FreeReg(plain.Reg)
	text.Type = tagString
	return text
}

func jitEmitStaticParser(ctx *JITContext, parser *ScmParser, input JITValueDesc, result JITValueDesc) JITValueDesc {
	program, entryRule := parser.JITProgram, parser.JITRule
	if program == nil {
		program = jitBuildParserProgram(parser)
		entryRule = program.parserRule[parser]
	}
	programValue := NewAny(program)
	ctx.TrackImm(programValue)
	input = jitParserInput(ctx, input)
	resultOff := ctx.AllocSpill(16)
	ctx.setStackPointer(jitStackRootFrameBP, resultOff, true)
	parserResult := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: resultOff, Rooted: true}
	programPair := jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagAny, Imm: programValue})
	state := JITEmitGoCallResults(ctx, GoFuncAddr(jitParserAcquireStateNative), []JITValueDesc{programPair, input})[0]
	state.Type = tagAny
	state.Rooted = true
	ctx.FreeDesc(&programPair)
	outerRegs := ctx.PreserveOuterRegs()
	entry := jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(entryRule)), NoHeapPointer: true})
	jitEmitParserProgramCore(ctx, program, input, state, entry, parserResult, true, entryRule)
	ctx.RestoreOuterRegs(outerRegs)
	programPair = jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagAny, Imm: programValue})
	ctx.EmitGoCallVoid(GoFuncAddr(jitParserReleaseStateNative), []JITValueDesc{programPair, state})
	ctx.FreeDesc(&programPair)
	return jitPlaceScmerIntoTarget(ctx, parserResult, result)
}

func jitEmitParserTemplate(ctx *JITContext, template *JITParserTemplate, input JITValueDesc, result JITValueDesc) JITValueDesc {
	previousStackPhiTargets := ctx.StackPhiTargets
	ctx.StackPhiTargets = true
	defer func() { ctx.StackPhiTargets = previousStackPhiTargets }()
	program, entryRule := jitBuildParserTemplateProgram(template)
	programValue := NewAny(program)
	ctx.TrackImm(programValue)
	input = jitParserInput(ctx, input)
	resultOff := ctx.AllocSpill(16)
	ctx.setStackPointer(jitStackRootFrameBP, resultOff, true)
	parserResult := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: resultOff, Rooted: true}
	programPair := jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagAny, Imm: programValue})
	state := ctx.EmitGoCallScalar(GoFuncAddr(jitParserAcquireStateNative), []JITValueDesc{programPair, input}, 2)
	state.Type = tagAny
	ctx.FreeDesc(&programPair)
	state = jitRootScmer(ctx, state)
	outerRegs := ctx.PreserveOuterRegs()
	entry := jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(entryRule)), NoHeapPointer: true})
	jitEmitParserProgramCore(ctx, program, input, state, entry, parserResult, true, entryRule)
	ctx.RestoreOuterRegs(outerRegs)
	programPair = jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagAny, Imm: programValue})
	ctx.EmitGoCallVoid(GoFuncAddr(jitParserReleaseStateNative), []JITValueDesc{programPair, state})
	ctx.FreeDesc(&programPair)
	ctx.FreeDesc(&state)
	return jitPlaceScmerIntoTarget(ctx, parserResult, result)
}

type jitParserEmitter struct {
	ctx               *JITContext
	program           *jitParserProgram
	input             JITValueDesc
	state             JITValueDesc
	entry             JITValueDesc
	positionOff       int32
	continuationOff   int32
	generatorValueOff int32
	ruleLabels        []JITLabel
	continuations     []JITLabel
	dispatchLabel     JITLabel
	skipLabel         JITLabel
	inlineActions     bool
	skipperRule       int
	// memoCheck{Rule,Accepted,Rejected}Off and memoCheckLabel implement
	// emitMemoCheckedRuleRef as one shared, outlined block instead of
	// inlining it at every rule-reference call site: a call site is a
	// three-word store (rule id, accepted/rejected continuation ids) plus
	// a jmp, and the one shared block does the actual native memo-table
	// read, keeping the per-site cost small regardless of how many
	// thousands of rule references the grammar contains.
	memoCheckRuleOff     int32
	memoCheckAcceptedOff int32
	memoCheckRejectedOff int32
	memoCheckLabel       JITLabel
	// failLabel is jitEmitParserProgramCore's overall parse-failure label,
	// needed by emitMemoCheckBlock's defensive (never actually reachable -
	// node.rule always names a real rule) invalid-jump-table-index arms.
	failLabel JITLabel
	// noMemoDepth counts enclosing repeat nodes whose grammar author marked
	// noMemo (the (* sub sep #t) form). Left-to-right, unbranched repeat
	// bodies revisit no position twice, so rule references emitted while this
	// is >0 skip the memo entry-check via emitLexicalRuleRef: jitParserPushRuleFrame
	// still tags the frame by the target rule's own memoize bit and
	// jitParserCompleteRule still writes its memo entry unconditionally on
	// that bit, so callers elsewhere that do check the memo keep seeing
	// correct, up to date results - only the redundant pre-check here is
	// skipped, matching go-packrat's KleeneParser.NoMemo contract.
	noMemoDepth int
	// currentRule is the rule whose body is currently being emitted (set by the
	// per-rule loop in jitEmitParserProgramCore). currentRuleIsLadderLevel is
	// true when that rule is an interior precedence-ladder level: its own refs
	// to the next level stay on the plain path so the slow (operator) path is
	// exactly the original per-level machinery, with no added speculation.
	currentRule              int
	currentRuleIsLadderLevel bool
	// repeatItemDepth > 0 while emitting the item (children[0]) of a * / +
	// repeat. The ladder speculative descent is only worth its emitted bulk in
	// a value-list position - `(* sql_expression ",")` in INSERT ... VALUES, IN
	// lists, function argument lists - where bare literals dominate; elsewhere
	// (a WHERE predicate, a lone DEFAULT expr) it is neutral at best and only
	// grows parse_sql, shifting the JIT arena layout.
	repeatItemDepth int
}

func (emitter *jitParserEmitter) statePointer() JITValueDesc {
	state := emitter.state
	emitter.ctx.EnsureDesc(&state)
	if state.Loc != LocRegPair {
		panic("jit: parser state has no pointer representation")
	}
	stateReg := emitter.ctx.AllocRegExcept(state.Reg, state.Reg2)
	emitter.ctx.EmitMovRegMem(stateReg, state.Reg, 8)
	emitter.ctx.FreeDesc(&state)
	result := JITValueDesc{Loc: LocReg, Type: JITTypeUnknown, Reg: stateReg, RelocatablePointer: true}
	emitter.ctx.BindReg(result.Reg, &result)
	return result
}

func jitParserScalar(value int64) JITValueDesc {
	return JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(value), NoHeapPointer: true}
}

func jitParserBoolScalar(value bool) JITValueDesc {
	return JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(value), NoHeapPointer: true}
}

func (emitter *jitParserEmitter) loadPosition() JITValueDesc {
	position := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: emitter.ctx.AllocReg(), NoHeapPointer: true}
	emitter.ctx.BindReg(position.Reg, &position)
	emitter.ctx.EmitMovRegMem(position.Reg, emitter.ctx.StackReg, emitter.positionOff)
	return position
}

func (emitter *jitParserEmitter) storePosition(position JITValueDesc) {
	if position.Loc != LocReg {
		panic("jit: parser position must be an unboxed register")
	}
	emitter.ctx.EmitStoreRegMem(position.Reg, emitter.ctx.StackReg, emitter.positionOff)
	emitter.ctx.FreeDesc(&position)
}

func (emitter *jitParserEmitter) immPair(value Scmer) JITValueDesc {
	desc := JITValueDesc{Loc: LocImm, Type: value.GetTag(), Imm: value}
	emitter.ctx.TrackImm(value)
	pair := jitAllocTrackedPair(emitter.ctx, value.GetTag())
	return jitPlaceIntoPair(emitter.ctx, &desc, pair)
}

func (emitter *jitParserEmitter) emitVoid(fn any, args ...JITValueDesc) {
	emitter.ctx.EmitGoCallVoid(GoFuncAddr(fn), args)
}

// emitStateVoid emits a void Go-helper call taking the raw *jitParserState as
// its first argument, materialized fresh from the boxed state and released
// after the call. The parser helpers dropped their boxed-Scmer state parameter
// (which cost an unbox + type assert on every emitted call) for this pointer.
func (emitter *jitParserEmitter) emitStateVoid(fn any, args ...JITValueDesc) {
	sp := emitter.statePointer()
	emitter.emitVoid(fn, append([]JITValueDesc{sp}, args...)...)
	emitter.ctx.FreeDesc(&sp)
}

// emitStateScalar is emitStateVoid for a helper returning result words.
func (emitter *jitParserEmitter) emitStateScalar(fn any, numResultWords int, args ...JITValueDesc) JITValueDesc {
	sp := emitter.statePointer()
	out := emitter.ctx.EmitGoCallScalar(GoFuncAddr(fn), append([]JITValueDesc{sp}, args...), numResultWords)
	emitter.ctx.FreeDesc(&sp)
	return out
}

func (emitter *jitParserEmitter) pushValue(value JITValueDesc) {
	original := value
	if value.Loc != LocRegPair && value.Loc != LocStackPair && value.Loc != LocInputPair {
		value = emitter.immPair(value.Imm)
	}
	sp := emitter.statePointer()
	emitter.emitVoid(jitParserPushValueNative, sp, value)
	emitter.ctx.FreeDesc(&sp)
	if value.Loc == LocRegPair {
		emitter.ctx.FreeDesc(&value)
	}
	if original.Loc == LocRegPair && original.ID != value.ID {
		emitter.ctx.FreeDesc(&original)
	}
}

func (emitter *jitParserEmitter) discardValue() {
	sp := emitter.statePointer()
	emitter.emitVoid(jitParserDiscardValueNative, sp)
	emitter.ctx.FreeDesc(&sp)
}

// pushCheckpoint records a backtrack point. jitParserPushCheckpointNative just
// appends a jitParserCheckpoint (five ints, no pointers) built from the current
// slice lengths, so inline the len<cap fast path - write the struct in place,
// bump the length - and only call the Go helper when the checkpoints slice must
// grow. Same hot-path rationale as commit/restoreCheckpoint.
func (emitter *jitParserEmitter) pushCheckpoint() {
	ctx := emitter.ctx
	position := emitter.loadPosition()
	sp := emitter.statePointer()
	cpOff := int32(unsafe.Offsetof(jitParserState{}.checkpoints))
	mutOff := int32(unsafe.Offsetof(jitParserState{}.mutations))
	valOff := int32(unsafe.Offsetof(jitParserState{}.values))
	markOff := int32(unsafe.Offsetof(jitParserState{}.marks))
	posSliceOff := int32(unsafe.Offsetof(jitParserState{}.positions))
	const cpSize = int32(unsafe.Sizeof(jitParserCheckpoint{}))
	const cpValueLen, cpMutationLen, cpMarkLen, cpPositionLen = 8, 16, 24, 32

	lenReg := ctx.AllocReg()
	elem := ctx.AllocRegExcept(lenReg)
	tmp := ctx.AllocRegExcept(lenReg, elem)

	ctx.EnsureDesc(&sp)
	ctx.EnsureDesc(&position)
	slow, done := ctx.ReserveLabel(), ctx.ReserveLabel()
	ctx.EmitMovRegMem(lenReg, sp.Reg, cpOff+8) // checkpoints.Len
	ctx.EmitMovRegMem(tmp, sp.Reg, cpOff+16)   // checkpoints.Cap
	ctx.EmitCmpInt64(lenReg, tmp)
	ctx.EmitJump(CondUnsignedAboveOrEqual, slow)

	// fast: elem = checkpoints.Data + Len*cpSize ; write the struct ; Len++
	ctx.EmitMovRegReg(elem, lenReg)
	ctx.EmitImulRegImm32(elem, cpSize)
	ctx.EmitMovRegMem(tmp, sp.Reg, cpOff)
	ctx.EmitAddInt64(elem, tmp)
	ctx.EmitStoreRegMem(position.Reg, elem, 0)
	ctx.EmitMovRegMem(tmp, sp.Reg, valOff+8)
	ctx.EmitStoreRegMem(tmp, elem, cpValueLen)
	ctx.EmitMovRegMem(tmp, sp.Reg, mutOff+8)
	ctx.EmitStoreRegMem(tmp, elem, cpMutationLen)
	ctx.EmitMovRegMem(tmp, sp.Reg, markOff+8)
	ctx.EmitStoreRegMem(tmp, elem, cpMarkLen)
	ctx.EmitMovRegMem(tmp, sp.Reg, posSliceOff+8)
	ctx.EmitStoreRegMem(tmp, elem, cpPositionLen)
	ctx.EmitAddRegImm32(lenReg, 1)
	ctx.EmitStoreRegMem(lenReg, sp.Reg, cpOff+8)
	ctx.EmitJmp(done)

	ctx.MarkLabel(slow)
	emitter.emitVoid(jitParserPushCheckpointNative, sp, position)

	ctx.MarkLabel(done)
	ctx.FreeReg(tmp)
	ctx.FreeReg(elem)
	ctx.FreeReg(lenReg)
	ctx.FreeDesc(&sp)
	ctx.FreeDesc(&position)
}

// restoreCheckpoint backtracks to the innermost checkpoint. The common case -
// a failed alternative that bound nothing - is pure slice-length bookkeeping:
// truncate values / marks / positions, restore position, pop the checkpoint. It
// is one of the hottest sites in the whole grammar (every rejected keyword atom
// in a choice cascade), so inline that and only fall back to
// jitParserRestoreCheckpointNative when there are binding mutations to undo.
// emitRecordFailure records a terminal-match failure for the "expected ..."
// diagnostic. jitParserRecordFailureNative only does anything when the failing
// position is at or past the farthest reached so far - the overwhelmingly
// common case in a choice cascade is a keyword failing well before that, where
// the helper is two integer comparisons and a no-op. Inline that guard (one
// load + cmp + branch) and build the `expected` string + call the helper only
// on the rare at-or-past-farthest path. Leaves position loaded for the caller.
func (emitter *jitParserEmitter) emitRecordFailure(desc string) {
	ctx := emitter.ctx
	position := emitter.loadPosition()
	sp := emitter.statePointer()
	farReg := ctx.AllocReg()
	ctx.EmitMovRegMem(farReg, sp.Reg, int32(unsafe.Offsetof(jitParserState{}.farthest)))
	skip := ctx.ReserveLabel()
	ctx.EmitCmpInt64(position.Reg, farReg)
	ctx.EmitJump(CondSignedLess, skip)
	ctx.FreeReg(farReg)
	expected := emitter.immPair(NewString(desc))
	emitter.emitVoid(jitParserRecordFailureNative, sp, position, expected)
	ctx.FreeDesc(&expected)
	ctx.MarkLabel(skip)
	ctx.FreeDesc(&sp)
	ctx.FreeDesc(&position)
}

func (emitter *jitParserEmitter) restoreCheckpoint() {
	ctx := emitter.ctx
	sp := emitter.statePointer()
	cpOff := int32(unsafe.Offsetof(jitParserState{}.checkpoints))
	mutOff := int32(unsafe.Offsetof(jitParserState{}.mutations))
	valOff := int32(unsafe.Offsetof(jitParserState{}.values))
	markOff := int32(unsafe.Offsetof(jitParserState{}.marks))
	posSliceOff := int32(unsafe.Offsetof(jitParserState{}.positions))
	const cpSize = int32(unsafe.Sizeof(jitParserCheckpoint{}))
	const cpValueLen, cpMutationLen, cpMarkLen, cpPositionLen = 8, 16, 24, 32

	lenReg := ctx.AllocReg()
	elem := ctx.AllocRegExcept(lenReg)
	a := ctx.AllocRegExcept(lenReg, elem)
	b := ctx.AllocRegExcept(lenReg, elem, a)

	// elem = &checkpoints.Data[checkpoints.Len-1] (without popping yet)
	ctx.EmitMovRegMem(lenReg, sp.Reg, cpOff+8)
	ctx.EmitMovRegReg(elem, lenReg)
	ctx.EmitSubRegImm32(elem, 1)
	ctx.EmitImulRegImm32(elem, cpSize)
	ctx.EmitMovRegMem(a, sp.Reg, cpOff)
	ctx.EmitAddInt64(elem, a)

	slow, done := ctx.ReserveLabel(), ctx.ReserveLabel()
	ctx.EmitMovRegMem(a, sp.Reg, mutOff+8)    // mutations.Len
	ctx.EmitMovRegMem(b, elem, cpMutationLen) // checkpoint.mutationLen
	ctx.EmitCmpInt64(a, b)
	ctx.EmitJump(CondNotEqual, slow)

	// fast: pop the checkpoint, truncate the three unmutated slices, restore pos
	ctx.EmitSubRegImm32(lenReg, 1)
	ctx.EmitStoreRegMem(lenReg, sp.Reg, cpOff+8)
	ctx.EmitMovRegMem(a, elem, cpValueLen)
	ctx.EmitStoreRegMem(a, sp.Reg, valOff+8)
	ctx.EmitMovRegMem(a, elem, cpMarkLen)
	ctx.EmitStoreRegMem(a, sp.Reg, markOff+8)
	ctx.EmitMovRegMem(a, elem, cpPositionLen)
	ctx.EmitStoreRegMem(a, sp.Reg, posSliceOff+8)
	ctx.EmitMovRegMem(a, elem, 0) // checkpoint.position
	ctx.EmitStoreRegMem(a, ctx.StackReg, emitter.positionOff)
	ctx.EmitJmp(done)

	ctx.MarkLabel(slow)
	pos := ctx.EmitGoCallScalar(GoFuncAddr(jitParserRestoreCheckpointNative), []JITValueDesc{sp}, 1)
	ctx.EmitMovRegReg(a, pos.Reg)
	ctx.FreeDesc(&pos)
	ctx.EmitStoreRegMem(a, ctx.StackReg, emitter.positionOff)

	ctx.MarkLabel(done)
	ctx.FreeReg(b)
	ctx.FreeReg(a)
	ctx.FreeReg(elem)
	ctx.FreeReg(lenReg)
	ctx.FreeDesc(&sp)
}

// commitCheckpoint drops the innermost checkpoint. jitParserCommitCheckpointNative
// does nothing but `state.checkpoints = state.checkpoints[:len-1]`, so inline
// that single length decrement instead of paying the ~30-instruction Go-call
// boundary at ~1600 sites. Push/commit are structurally balanced by the emitter,
// so the underflow guard is a compile-time invariant.
func (emitter *jitParserEmitter) commitCheckpoint() {
	sp := emitter.statePointer()
	lenOff := int32(unsafe.Offsetof(jitParserState{}.checkpoints)) + 8
	tmp := emitter.ctx.AllocReg()
	emitter.ctx.EmitMovRegMem(tmp, sp.Reg, lenOff)
	emitter.ctx.EmitSubRegImm32(tmp, 1)
	emitter.ctx.EmitStoreRegMem(tmp, sp.Reg, lenOff)
	emitter.ctx.FreeReg(tmp)
	emitter.ctx.FreeDesc(&sp)
}

func (emitter *jitParserEmitter) substringAtPosition() JITValueDesc {
	text := emitter.input
	emitter.ctx.EnsureDesc(&text)
	if text.Loc != LocRegPair {
		panic("jit: parser input is not a Scmer pair")
	}
	position := emitter.loadPosition()
	emitter.ctx.EmitAddInt64(text.Reg, position.Reg)
	emitter.ctx.EmitShrRegImm8(text.Reg2, 8)
	emitter.ctx.EmitSubInt64(text.Reg2, position.Reg)
	// The remaining input at EOF is empty; never publish its one-past-end
	// address in the pointer word of a Scmer or a JIT stack map.
	nonempty := emitter.ctx.ReserveLabel()
	emitter.ctx.EmitCmpRegImm32(text.Reg2, 0)
	emitter.ctx.EmitJump(CondNotEqual, nonempty)
	emitter.ctx.EmitMovRegImm64(text.Reg, 0)
	emitter.ctx.MarkLabel(nonempty)
	emitter.ctx.EmitShlRegImm8(text.Reg2, 8)
	emitter.ctx.EmitMovRegImm64(emitter.ctx.ScratchReg, uint64(tagString))
	emitter.ctx.EmitOrInt64(text.Reg2, emitter.ctx.ScratchReg)
	emitter.ctx.FreeDesc(&position)
	text.Type = tagString
	return text
}

func (emitter *jitParserEmitter) advanceBy(match JITValueDesc) {
	if match.Loc != LocStackPair && match.Loc != LocRegPair {
		panic("jit: parser regex match is not a Scmer pair")
	}
	length := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: emitter.ctx.AllocReg(), NoHeapPointer: true}
	emitter.ctx.BindReg(length.Reg, &length)
	if match.Loc == LocStackPair {
		emitter.ctx.EmitMovRegMem(length.Reg, emitter.ctx.StackReg, match.StackOff+8)
	} else {
		emitter.ctx.EmitMovRegReg(length.Reg, match.Reg2)
	}
	emitter.ctx.EmitShrRegImm8(length.Reg, 8)
	position := emitter.loadPosition()
	emitter.ctx.EmitAddInt64(position.Reg, length.Reg)
	emitter.ctx.FreeDesc(&length)
	emitter.storePosition(position)
}

func (emitter *jitParserEmitter) atBreak(fail JITLabel) {
	position := emitter.loadPosition()
	accepted := emitter.ctx.EmitGoCallScalar(GoFuncAddr(jitParserAtBreakNative), []JITValueDesc{emitter.input, position}, 1)
	emitter.ctx.FreeDesc(&position)
	emitter.ctx.EmitCmpRegImm32(accepted.Reg, 0)
	emitter.ctx.FreeDesc(&accepted)
	emitter.ctx.EmitJump(CondEqual, fail)
}

func (emitter *jitParserEmitter) emitSkip(_ int, done JITLabel) {
	emitter.ctx.EmitMovRegImm64(emitter.ctx.ScratchReg, uint64(emitter.continuation(done)))
	emitter.ctx.EmitStoreRegMem(emitter.ctx.ScratchReg, emitter.ctx.StackReg, emitter.continuationOff)
	emitter.ctx.EmitJmp(emitter.skipLabel)
}

func (emitter *jitParserEmitter) emitSkipBody(done JITLabel) {
	program := emitter.program.rules[emitter.skipperRule].skipper
	if program == nil {
		emitter.ctx.EmitJmp(done)
		return
	}
	matched, failed := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	captures := jitRegexCaptureTargets(emitter.ctx, 1)
	input := emitter.substringAtPosition()
	jitEmitNativeRegex(emitter.ctx, program, input, captures, matched, failed, failed, nil, false)
	emitter.ctx.MarkLabel(matched)
	emitter.advanceBy(captures[0])
	emitter.ctx.EmitJmp(done)
	emitter.ctx.MarkLabel(failed)
	emitter.ctx.EmitJmp(done)
	emitter.ctx.FreeStack(16)
}

func (emitter *jitParserEmitter) emitTerminal(node *jitParserNode, rule int, success, failure JITLabel) {
	matchStart := emitter.ctx.ReserveLabel()
	if node.skipWS {
		skipped := emitter.ctx.ReserveLabel()
		emitter.emitSkip(rule, skipped)
		emitter.ctx.MarkLabel(skipped)
		if !node.skipBreakBefore {
			emitter.atBreak(failure)
		}
	}
	emitter.ctx.MarkLabel(matchStart)
	matched := emitter.ctx.ReserveLabel()
	failed := emitter.ctx.ReserveLabel()

	if node.regex == nil {
		// Pattern the native regex emitter could not lower: match it with a Go
		// regexp call. Parser terminals never expose capture groups, so only the
		// whole-match length matters.
		emitter.emitGoRegexTerminal(node, success, failed, failure)
		emitter.ctx.MarkLabel(failed)
		emitter.emitRecordFailure(node.description)
		emitter.ctx.EmitJmp(failure)
		return
	}

	captures := jitRegexCaptureTargets(emitter.ctx, node.regex.captures)
	input := emitter.substringAtPosition()
	jitEmitNativeRegex(emitter.ctx, node.regex, input, captures, matched, failed, failed, nil, false)
	emitter.ctx.MarkLabel(matched)
	emitter.advanceBy(captures[0])
	if node.skipWS && !node.skipBreakAfter {
		emitter.atBreak(failure)
	}
	if !node.ignoreResult {
		if node.kind == jitParserAtom {
			emitter.pushValue(JITValueDesc{Loc: LocImm, Type: node.value.GetTag(), Imm: node.value})
		} else {
			emitter.pushValue(captures[0])
		}
	}
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(failed)
	emitter.emitRecordFailure(node.description)
	emitter.ctx.EmitJmp(failure)
	emitter.ctx.FreeStack(int32(len(captures) * 16))
}

// emitGoRegexTerminal matches node.goRegex (already `^`-anchored) at the current
// position via a Go call, advances past the match on success, and pushes the
// matched text as a slice-view Scmer (jitParserRegex) or node.value
// (jitParserAtom). The caller marks `failed`.
func (emitter *jitParserEmitter) emitGoRegexTerminal(node *jitParserNode, success, failed, failure JITLabel) {
	ctx := emitter.ctx
	reValue := NewRegex(node.goRegex)
	ctx.TrackImm(reValue)
	reArg := jitCopyScmerToPair(ctx, JITValueDesc{Loc: LocImm, Type: tagRegex, Imm: reValue})
	input := emitter.substringAtPosition()
	lenDesc := ctx.EmitGoCallScalar(GoFuncAddr(jitParserGoRegexpMatchLenNative), []JITValueDesc{reArg, input}, 1)
	lenDesc.Type = tagInt
	ctx.FreeDesc(&reArg)
	ctx.FreeDesc(&input)
	lenOff := ctx.AllocStack(8)
	ctx.EmitStoreRegMem(lenDesc.Reg, ctx.StackReg, lenOff)
	ctx.EmitCmpRegImm32(lenDesc.Reg, 0)
	ctx.FreeDesc(&lenDesc)
	ctx.EmitJump(CondSignedLess, failed)

	// Matched substring = a length-adjusted view of the remaining-input pair.
	match := emitter.substringAtPosition()
	ctx.EmitMovRegMem(ctx.ScratchReg, ctx.StackReg, lenOff)
	ctx.EmitShlRegImm8(ctx.ScratchReg, 8)
	ctx.EmitMovRegReg(match.Reg2, ctx.ScratchReg)
	ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(tagString))
	ctx.EmitOrInt64(match.Reg2, ctx.ScratchReg)
	match.Type = tagString
	emitter.advanceBy(match)
	if !node.ignoreResult {
		if node.kind == jitParserAtom {
			emitter.pushValue(JITValueDesc{Loc: LocImm, Type: node.value.GetTag(), Imm: node.value})
		} else {
			emitter.pushValue(match)
		}
	}
	ctx.FreeDesc(&match)
	ctx.FreeStack(8)
	ctx.EmitJmp(success)
}

// jitParserGoRegexpMatchLenNative matches an already-`^`-anchored regexp at the
// start of `remaining` and returns the match length, or -1 on no match.
func jitParserGoRegexpMatchLenNative(re Scmer, remaining Scmer) int64 {
	loc := re.Regex().FindStringIndex(remaining.String())
	if loc == nil {
		return -1
	}
	return int64(loc[1])
}

func (emitter *jitParserEmitter) emitSequence(node *jitParserNode, rule int, success, failure JITLabel) {
	emitter.pushCheckpoint()
	if !node.ignoreResult {
		emitter.emitStateVoid(jitParserPushMarkNative)
	}
	failed := emitter.ctx.ReserveLabel()
	for _, child := range node.children {
		next := emitter.ctx.ReserveLabel()
		emitter.emitNode(child, rule, next, failed)
		emitter.ctx.MarkLabel(next)
	}
	if !node.ignoreResult {
		emitter.emitStateVoid(jitParserMergeMarkNative, jitParserBoolScalar(false))
	}
	emitter.commitCheckpoint()
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(failed)
	emitter.restoreCheckpoint()
	emitter.ctx.EmitJmp(failure)
}

func (emitter *jitParserEmitter) emitChoice(node *jitParserNode, rule int, success, failure JITLabel) {
	if d := emitter.program.choiceDispatchPlan(node); d.useful {
		emitter.emitChoiceDispatch(node, rule, d, success, failure)
		return
	}
	all := make([]int, len(node.children))
	for i := range all {
		all[i] = i
	}
	emitter.emitAltCascade(node, rule, all, success, failure)
}

// emitAltCascade tries the listed alternatives of node in order, each guarded by
// its own checkpoint; on the last failure it jumps to failure. This is the
// classic choice lowering, and the tail of every dispatch bucket.
func (emitter *jitParserEmitter) emitAltCascade(node *jitParserNode, rule int, indices []int, success, failure JITLabel) {
	for _, i := range indices {
		emitter.pushCheckpoint()
		accepted, rejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
		emitter.emitNode(node.children[i], rule, accepted, rejected)
		emitter.ctx.MarkLabel(accepted)
		emitter.commitCheckpoint()
		emitter.ctx.EmitJmp(success)
		emitter.ctx.MarkLabel(rejected)
		emitter.restoreCheckpoint()
	}
	emitter.ctx.EmitJmp(failure)
}

func altListKey(list []int) string {
	b := make([]byte, 0, len(list)*2)
	for _, x := range list {
		b = append(b, byte(x), byte(x>>8))
	}
	return string(b)
}

// jitParserPeekByteNative returns the byte at position, or -1 at end of input.
func jitParserPeekByteNative(input Scmer, position int64) int64 {
	text := input.String()
	if position < 0 || position >= int64(len(text)) {
		return -1
	}
	return int64(text[position])
}

// emitPeekByte returns a register with the byte at the current parse position
// (0..255), or -1 at end of input. No position advance. A Go call keeps this
// off the register-discipline critical path - it runs once per dispatched
// choice, replacing dozens of per-alternative helper calls.
func (emitter *jitParserEmitter) emitPeekByte() JITValueDesc {
	position := emitter.loadPosition()
	peek := emitter.ctx.EmitGoCallScalar(GoFuncAddr(jitParserPeekByteNative), []JITValueDesc{emitter.input, position}, 1)
	peek.Type = tagInt
	emitter.ctx.FreeDesc(&position)
	return peek
}

// jitParserLadderTerminatorNative returns 1 when the next non-whitespace byte at
// position is a value/expression terminator ( "," ")" ";" or end of input ) that
// no sql_expression precedence level can consume as a continuation. The
// precedence-ladder speculative descent commits its bare-primary result only in
// that case; any other following byte (an operator, or an identifier that might
// be a keyword operator such as OR / AND / IN / IS / LIKE / BETWEEN) returns 0
// and the caller re-runs the full per-level ladder.
func jitParserLadderTerminatorNative(input Scmer, position int64) int64 {
	text := input.String()
	n := int64(len(text))
	for position >= 0 && position < n {
		c := text[position]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			position++
			continue
		}
		if c == ',' || c == ')' || c == ';' {
			return 1
		}
		return 0
	}
	return 1 // end of input
}

// jitParserLadderLiteralAheadNative reports what kind of bare literal starts at
// the next non-whitespace byte: 1 = digit (number), 2 = single-quote (string),
// 0 = anything else. Only 1/2 make the precedence-ladder speculative descent
// worthwhile - for a "(" group, an identifier/keyword or a unary "-" the descent
// would do real work only to be discarded when an operator follows, so the
// caller goes straight to the full per-level machinery.
func jitParserLadderLiteralAheadNative(input Scmer, position int64) int64 {
	text := input.String()
	n := int64(len(text))
	for position >= 0 && position < n {
		c := text[position]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			position++
			continue
		}
		if c >= '0' && c <= '9' {
			return 1
		}
		if c == '\'' {
			return 2
		}
		return 0
	}
	return 0
}

// emitLadderFastPath lowers a reference to an interior precedence-ladder level
// (node.rule) as: if a bare literal is ahead, push a checkpoint and match one
// of the primary's direct-return literal leaves (sql_number / sql_string /
// sql_hex_literal - regex + one action call, NO rule frame, NO memo); if it
// matched and nothing an operator level could consume follows, commit and
// return it as this level's result (every rule between the level and the
// primary is identity when no operator follows its first operand). Otherwise
// restore and fall through to the full per-level machinery unchanged.
func (emitter *jitParserEmitter) emitLadderFastPath(node *jitParserNode, target int, success, failure JITLabel) {
	ctx := emitter.ctx
	slow := ctx.ReserveLabel()
	descentOK := ctx.ReserveLabel()
	descentFail := ctx.ReserveLabel()
	bail := ctx.ReserveLabel()

	// Only speculate when a bare literal is actually ahead (1 = digit, 2 =
	// quote) - otherwise the descent parses a "(" group / column reference just
	// to discard it.
	gatePos := emitter.loadPosition()
	lit := ctx.EmitGoCallScalar(GoFuncAddr(jitParserLadderLiteralAheadNative), []JITValueDesc{emitter.input, gatePos}, 1)
	lit.Type = tagInt
	ctx.FreeDesc(&gatePos)
	ctx.EmitCmpRegImm32(lit.Reg, 0)
	ctx.EmitJump(CondEqual, slow)

	emitter.pushCheckpoint()
	numLeaf, strLeaf := emitter.program.ladderPrimaryLeaves[target][0], emitter.program.ladderPrimaryLeaves[target][1]
	viaPrimary := ctx.ReserveLabel()
	// gate class 1 = digit -> number leaf; 2 = quote -> string leaf. A class
	// with no direct-return leaf falls to the memoized primary rule, which
	// carries the non-leaf productions for that literal kind.
	if numLeaf >= 0 {
		afterNum := ctx.ReserveLabel()
		ctx.EmitCmpRegImm32(lit.Reg, 1)
		ctx.EmitJump(CondNotEqual, afterNum)
		emitter.emitDirectReturnLeaf(emitter.program.rules[numLeaf].directReturn, descentOK, descentFail)
		ctx.MarkLabel(afterNum)
	}
	if strLeaf >= 0 {
		ctx.EmitCmpRegImm32(lit.Reg, 2)
		ctx.EmitJump(CondNotEqual, viaPrimary)
		emitter.emitDirectReturnLeaf(emitter.program.rules[strLeaf].directReturn, descentOK, descentFail)
	}
	ctx.MarkLabel(viaPrimary)
	ctx.FreeDesc(&lit)
	emitter.emitRuleRefDirect(&jitParserNode{kind: jitParserRuleRef, rule: target}, descentOK, descentFail)

	ctx.MarkLabel(descentFail)
	emitter.restoreCheckpoint()
	ctx.EmitJmp(slow)

	ctx.MarkLabel(descentOK)
	position := emitter.loadPosition()
	term := ctx.EmitGoCallScalar(GoFuncAddr(jitParserLadderTerminatorNative), []JITValueDesc{emitter.input, position}, 1)
	term.Type = tagInt
	ctx.FreeDesc(&position)
	ctx.EmitCmpRegImm32(term.Reg, 0)
	ctx.FreeDesc(&term)
	ctx.EmitJump(CondEqual, bail)
	emitter.commitCheckpoint()
	ctx.EmitJmp(success)

	ctx.MarkLabel(bail)
	emitter.discardValue()
	emitter.restoreCheckpoint()

	ctx.MarkLabel(slow)
	emitter.emitRuleRefDirect(node, success, failure)
}

// emitChoiceDispatch reads the leading byte once and jumps to the small cascade
// of alternatives that could match it, instead of trying all ~N in turn.
func (emitter *jitParserEmitter) emitChoiceDispatch(node *jitParserNode, rule int, d choiceDispatch, success, failure JITLabel) {
	skipped := emitter.ctx.ReserveLabel()
	emitter.emitSkip(rule, skipped)
	emitter.ctx.MarkLabel(skipped)
	peek := emitter.emitPeekByte()

	fail := emitter.ctx.ReserveLabel()
	wild := fail
	if len(d.wild) > 0 {
		wild = emitter.ctx.ReserveLabel()
	}

	labels := make([]JITLabel, 256)
	type bucket struct {
		label JITLabel
		list  []int
	}
	var order []bucket
	made := map[string]JITLabel{}
	for b := 0; b < 256; b++ {
		list := d.buckets[b]
		if len(list) == 0 {
			labels[b] = wild
			continue
		}
		key := altListKey(list)
		if l, ok := made[key]; ok {
			labels[b] = l
			continue
		}
		l := emitter.ctx.ReserveLabel()
		made[key] = l
		labels[b] = l
		order = append(order, bucket{l, list})
	}

	emitter.ctx.EmitJumpTable(peek.Reg, labels, wild)
	emitter.ctx.FreeDesc(&peek)

	for _, bk := range order {
		emitter.ctx.MarkLabel(bk.label)
		emitter.emitAltCascade(node, rule, bk.list, success, fail)
	}
	if len(d.wild) > 0 {
		emitter.ctx.MarkLabel(wild)
		emitter.emitAltCascade(node, rule, d.wild, success, fail)
	}
	emitter.ctx.MarkLabel(fail)
	emitter.ctx.EmitJmp(failure)
}

func (emitter *jitParserEmitter) emitOptional(node *jitParserNode, rule int, success JITLabel) {
	emitter.pushCheckpoint()
	accepted, rejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	emitter.emitNode(node.children[0], rule, accepted, rejected)
	emitter.ctx.MarkLabel(accepted)
	emitter.commitCheckpoint()
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(rejected)
	emitter.restoreCheckpoint()
	if !node.ignoreResult {
		emitter.pushValue(JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil(), NoHeapPointer: true})
	}
	emitter.ctx.EmitJmp(success)
}

func (emitter *jitParserEmitter) emitBind(node *jitParserNode, rule int, success, failure JITLabel) {
	accepted := emitter.ctx.ReserveLabel()
	emitter.emitNode(node.children[0], rule, accepted, failure)
	emitter.ctx.MarkLabel(accepted)
	emitter.emitStateVoid(jitParserBindValueNative, jitParserScalar(int64(node.binding)))
	if node.ignoreResult {
		emitter.discardValue()
	}
	emitter.ctx.EmitJmp(success)
}

func (emitter *jitParserEmitter) emitCapture(node *jitParserNode, rule int, success, failure JITLabel) {
	emitter.pushCheckpoint()
	skipped := emitter.ctx.ReserveLabel()
	emitter.emitSkip(rule, skipped)
	emitter.ctx.MarkLabel(skipped)
	start := emitter.loadPosition()
	emitter.emitStateVoid(jitParserPushPositionNative, start)
	emitter.ctx.FreeDesc(&start)
	accepted, rejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	emitter.emitNode(node.children[0], rule, accepted, rejected)
	emitter.ctx.MarkLabel(accepted)
	start = emitter.emitStateScalar(jitParserPopPositionNative, 1)
	end := emitter.loadPosition()
	emitter.emitStateVoid(jitParserCaptureValueNative, emitter.input, start, end)
	emitter.ctx.FreeDesc(&start)
	emitter.ctx.FreeDesc(&end)
	emitter.commitCheckpoint()
	if node.ignoreResult {
		emitter.discardValue()
	}
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(rejected)
	emitter.restoreCheckpoint()
	emitter.ctx.EmitJmp(failure)
}

func (emitter *jitParserEmitter) continuation(label JITLabel) int64 {
	index := int64(len(emitter.continuations))
	emitter.continuations = append(emitter.continuations, label)
	return index
}

// emitDirectReturnLeaf is the fast path for a literal-leaf rule
// (analyzeLiteralLeaves): match the regex, run the compiled generator on the
// matched text, push the result. No jitParserPushRuleFrame, no push/bind of the
// capture through state.values/state.bindings, no memo, no
// jitMaterializeVirtualGoSlice, no jitParserCompleteRule. The value left on
// state.values top is identical to what the full path would have produced.
func (emitter *jitParserEmitter) emitDirectReturnLeaf(p *directReturnPlan, success, failure JITLabel) {
	ctx := emitter.ctx
	skipped := ctx.ReserveLabel()
	emitter.emitSkip(0, skipped)
	ctx.MarkLabel(skipped)

	matched, failed := ctx.ReserveLabel(), ctx.ReserveLabel()
	captures := jitRegexCaptureTargets(ctx, p.regex.captures)
	input := emitter.substringAtPosition()
	jitEmitNativeRegex(ctx, p.regex, input, captures, matched, failed, failed, nil, false)

	ctx.MarkLabel(matched)
	emitter.advanceBy(captures[0])
	entryValue := NewAny(p.action)
	ctx.TrackImm(entryValue)
	entry := emitter.immPair(entryValue)
	value := ctx.EmitGoCallScalar(GoFuncAddr(jitParserApplyAction1Native), []JITValueDesc{entry, captures[0]}, 2)
	ctx.FreeDesc(&entry)
	value.Type = JITTypeUnknown
	value.Rooted = true
	emitter.pushValue(value)
	ctx.EmitJmp(success)

	ctx.MarkLabel(failed)
	emitter.emitRecordFailure(p.desc)
	ctx.EmitJmp(failure)

	ctx.FreeStack(int32(len(captures) * 16))
}

func (emitter *jitParserEmitter) emitRuleRef(node *jitParserNode, success, failure JITLabel) {
	if emitter.program.ladderFastPath != nil && !node.ignoreResult &&
		!emitter.currentRuleIsLadderLevel && emitter.repeatItemDepth > 0 {
		if target, ok := emitter.program.ladderFastPath[node.rule]; ok && target != node.rule {
			emitter.emitLadderFastPath(node, target, success, failure)
			return
		}
	}
	emitter.emitRuleRefDirect(node, success, failure)
}

// emitRuleRefDirect is emitRuleRef without the precedence-ladder speculative
// descent - the plain memo-checked / lexical / direct-return dispatch.
func (emitter *jitParserEmitter) emitRuleRefDirect(node *jitParserNode, success, failure JITLabel) {
	if p := emitter.program.rules[node.rule].directReturn; p != nil && !node.ignoreResult {
		emitter.emitDirectReturnLeaf(p, success, failure)
		return
	}
	// A lexical sub-rule (lexicalParent >= 0) is never memoized or left
	// recursive, and a rule referenced from inside a noMemo-marked unbranched
	// repeat body provably cannot have been visited at this position before
	// (see jitParserEmitter.noMemoDepth). Either way jitParserEnterRuleNative's
	// memo/left-recursion-head check can only ever report a miss here, so its
	// full call, 3-word return, and cache-hit branch are dead work; jump
	// straight to jitParserPushRuleFrame and the rule body instead.
	// memoRuleIndex < 0 also covers a non-lexical rule that analyzeMemoNeed
	// proved is entered at most once per position: it never has a stored entry
	// to hit and never writes one, so the check is pure overhead.
	if emitter.program.rules[node.rule].lexicalParent >= 0 || emitter.noMemoDepth > 0 ||
		emitter.program.memoRuleIndex[node.rule] < 0 {
		emitter.emitLexicalRuleRef(node, success, failure)
		return
	}
	emitter.emitMemoCheckedRuleRef(node, success, failure)
}

// sliceElemAddr computes &slice[index] for a Go slice field living
// fieldOffset bytes into the struct pointed to by base, where the slice's
// elements are 1<<elemShift bytes wide. Returns a fresh, caller-owned
// register holding the address. index is only read (via a copy), never
// mutated, so it stays valid for further use by the caller afterwards.
func (emitter *jitParserEmitter) sliceElemAddr(base Reg, fieldOffset int32, index Reg, elemShift uint8) Reg {
	addr := emitter.ctx.AllocReg()
	emitter.ctx.EmitMovRegMem(addr, base, fieldOffset) // slice.Data
	scaled := emitter.ctx.AllocRegExcept(addr, index)
	emitter.ctx.EmitMovRegReg(scaled, index)
	emitter.ctx.EmitShlRegImm8(scaled, elemShift)
	emitter.ctx.EmitAddInt64(addr, scaled)
	emitter.ctx.FreeReg(scaled)
	return addr
}

// loadScratchInt reads a persistent int64 scratch stack slot into a fresh,
// bound register - the same shape as loadPosition, just parameterized by
// offset, for the memo-check block's small set of call-site parameters.
func (emitter *jitParserEmitter) loadScratchInt(offset int32) JITValueDesc {
	value := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: emitter.ctx.AllocReg(), NoHeapPointer: true}
	emitter.ctx.BindReg(value.Reg, &value)
	emitter.ctx.EmitMovRegMem(value.Reg, emitter.ctx.StackReg, offset)
	return value
}

// storeScratchImm writes a compile-time-known int64 into a persistent
// scratch stack slot via the shared scratch register.
func (emitter *jitParserEmitter) storeScratchImm(value int64, offset int32) {
	emitter.ctx.EmitMovRegImm64(emitter.ctx.ScratchReg, uint64(value))
	emitter.ctx.EmitStoreRegMem(emitter.ctx.ScratchReg, emitter.ctx.StackReg, offset)
}

// emitMemoCheckedRuleRef is the general-case rule reference: node.rule is
// neither a lexical sub-rule nor reached from inside a noMemo repeat (see
// emitRuleRef), so a prior visit to this (rule, position) pair may really be
// memoized. The actual native memo-table read lives once, in the shared
// emitMemoCheckBlock (reachable from every such call site in the grammar -
// there can be thousands): a call site only has to hand it its three
// site-specific values (which rule, and where to resume on hit/miss) and
// jump there, instead of inlining the whole read-the-memo-table sequence
// (and, in the rare case, the jitParserEnterRuleNative fallback call) again
// at every single site. That keeps the per-site cost at a handful of
// instructions regardless of grammar size, matching how the interpreter's
// own bytecode would call a shared routine rather than duplicating it.
func (emitter *jitParserEmitter) emitMemoCheckedRuleRef(node *jitParserNode, success, failure JITLabel) {
	if emitter.program.memoRuleIndex[node.rule] < 0 {
		panic("jit: memo-checked rule ref on a non-memoizable rule")
	}
	accepted, rejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	acceptedContinuation := emitter.continuation(accepted)
	rejectedContinuation := emitter.continuation(rejected)

	emitter.storeScratchImm(int64(node.rule), emitter.memoCheckRuleOff)
	emitter.storeScratchImm(acceptedContinuation, emitter.memoCheckAcceptedOff)
	emitter.storeScratchImm(rejectedContinuation, emitter.memoCheckRejectedOff)
	emitter.ctx.EmitJmp(emitter.memoCheckLabel)

	emitter.ctx.MarkLabel(accepted)
	if node.ignoreResult {
		emitter.discardValue()
	}
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(rejected)
	emitter.ctx.EmitJmp(failure)
}

// emitMemoCheckBlock emits the one shared body every emitMemoCheckedRuleRef
// call site jumps into (via emitter.memoCheckLabel), reading its rule id and
// accepted/rejected continuation ids from the fixed scratch slots the call
// site stored them in. Reading the packrat memo table
// (jitParserState.heads/memoOffsets/memoRules/memoEntries) is pure
// scalar/pointer arithmetic over Go's stable slice-header layout, so the two
// cases that make up virtually all rule references - a definite first visit
// (miss) and an already-resolved, non-left-recursive hit - are handled
// entirely natively, with no Go call: jitParserRecordFirstVisitNative for a
// miss (jitParserPushRuleFrame's void call plus the memo-active bookkeeping,
// nothing else), and an inline read of the cached value for a hit. Since
// this block is shared, neither case can jump directly to a call site's own
// accepted/rejected label the way the earlier per-site version did; both
// route through the continuation/dispatchLabel mechanism the miss/fallback
// paths already relied on before this change, and a genuine hit resolves
// via one indirect jump through that same jump table instead of a direct
// one - a small price for turning O(sites) duplicated code into O(1).
// Neither case changes what jitParserCompleteRule eventually writes to the
// memo - that still happens unconditionally, gated only by the target
// rule's own memoize bit set at frame-push time - so this only changes how
// an existing entry is discovered, never what ends up in it. The rare cases
// - a left-recursion head already registered at this position, or a memo
// entry still "active" (mid-evaluation, i.e. real left recursion) - fall
// back verbatim to jitParserEnterRuleNative, the only place implementing
// Warth-et-al iterative left-recursion growth; that fallback, too, exists
// only once here rather than once per call site.
func (emitter *jitParserEmitter) emitMemoCheckBlock() {
	ctx := emitter.ctx
	headsOff := int32(unsafe.Offsetof(jitParserState{}.heads))
	memoOffsetsOff := int32(unsafe.Offsetof(jitParserState{}.memoOffsets))
	memoRulesOff := int32(unsafe.Offsetof(jitParserState{}.memoRules))
	memoEntriesOff := int32(unsafe.Offsetof(jitParserState{}.memoEntries))
	programOff := int32(unsafe.Offsetof(jitParserState{}.program))
	memoRuleIndexOff := int32(unsafe.Offsetof(jitParserProgram{}.memoRuleIndex))
	entryPositionOff := int32(unsafe.Offsetof(jitParserMemoEntry{}.position))
	entrySuccessOff := int32(unsafe.Offsetof(jitParserMemoEntry{}.success))
	entryActiveOff := int32(unsafe.Offsetof(jitParserMemoEntry{}.active))
	entryValueOff := int32(unsafe.Offsetof(jitParserMemoEntry{}.value))
	entryValuePtrOff := entryValueOff + int32(unsafe.Offsetof(Scmer{}.ptr))
	entryValueAuxOff := entryValueOff + int32(unsafe.Offsetof(Scmer{}.aux))

	fallback, miss, hitFailure := ctx.ReserveLabel(), ctx.ReserveLabel(), ctx.ReserveLabel()
	ctx.MarkLabel(emitter.memoCheckLabel)

	// head := state.heads[position]; head != nil -> fallback (left
	// recursion may be in play).
	position := emitter.loadPosition()
	statePointer := emitter.statePointer()
	headAddr := emitter.sliceElemAddr(statePointer.Reg, headsOff, position.Reg, 3)
	ctx.FreeDesc(&statePointer)
	ctx.FreeDesc(&position)
	head := ctx.AllocReg()
	ctx.EmitMovRegMem(head, headAddr, 0)
	ctx.FreeReg(headAddr)
	ctx.EmitCmpRegImm32(head, 0)
	ctx.FreeReg(head)
	ctx.EmitJump(CondNotEqual, fallback)

	// offset := state.memoOffsets[position]; offset == 0 -> miss.
	position = emitter.loadPosition()
	statePointer = emitter.statePointer()
	offsetAddr := emitter.sliceElemAddr(statePointer.Reg, memoOffsetsOff, position.Reg, 2)
	ctx.FreeDesc(&statePointer)
	ctx.FreeDesc(&position)
	offset := ctx.AllocReg()
	ctx.EmitMovRegMemL(offset, offsetAddr, 0)
	ctx.FreeReg(offsetAddr)
	ctx.EmitCmpRegImm32(offset, 0)
	ctx.EmitJump(CondEqual, miss)

	// denseRule := state.program.memoRuleIndex[ruleID]. Unlike a per-site
	// design, ruleID is a runtime value in this shared block, so denseRule
	// costs one extra memory read instead of being a baked-in immediate.
	// Always >= 0 here: emitRuleRef only reaches this block for
	// non-lexical rules, and prepareMemoLayout gives every non-lexical
	// rule a non-negative dense index.
	ruleID := emitter.loadScratchInt(emitter.memoCheckRuleOff)
	statePointer = emitter.statePointer()
	programPtr := ctx.AllocRegExcept(statePointer.Reg, ruleID.Reg)
	ctx.EmitMovRegMem(programPtr, statePointer.Reg, programOff)
	ctx.FreeDesc(&statePointer)
	denseRuleAddr := emitter.sliceElemAddr(programPtr, memoRuleIndexOff, ruleID.Reg, 2)
	ctx.FreeReg(programPtr)
	ctx.FreeDesc(&ruleID)
	denseRule := ctx.AllocReg()
	ctx.EmitMovRegMemL(denseRule, denseRuleAddr, 0)
	ctx.FreeReg(denseRuleAddr)

	// index = offset - 1 + denseRule; state.memoRules[index] == 0 -> miss.
	ctx.EmitAddInt64(offset, denseRule)
	ctx.FreeReg(denseRule)
	ctx.EmitSubRegImm32(offset, 1)
	statePointer = emitter.statePointer()
	rulesAddr := emitter.sliceElemAddr(statePointer.Reg, memoRulesOff, offset, 2)
	ctx.FreeDesc(&statePointer)
	ctx.FreeReg(offset)
	entryIndex := ctx.AllocReg()
	ctx.EmitMovRegMemL(entryIndex, rulesAddr, 0)
	ctx.FreeReg(rulesAddr)
	ctx.EmitCmpRegImm32(entryIndex, 0)
	ctx.EmitJump(CondEqual, miss)

	// Fallthrough: a resolved memo entry exists at this position for this
	// rule and no left-recursion head is registered here - a definite hit.
	ctx.EmitSubRegImm32(entryIndex, 1)
	statePointer = emitter.statePointer()
	entryAddr := emitter.sliceElemAddr(statePointer.Reg, memoEntriesOff, entryIndex, 5)
	ctx.FreeDesc(&statePointer)
	ctx.FreeReg(entryIndex)

	active := ctx.AllocReg()
	ctx.EmitMovRegMemB(active, entryAddr, entryActiveOff)
	ctx.EmitCmpRegImm32(active, 0)
	ctx.FreeReg(active)
	ctx.EmitJump(CondNotEqual, fallback)

	entryPosition := ctx.AllocReg()
	ctx.EmitMovRegMemL(entryPosition, entryAddr, entryPositionOff)
	ctx.EmitStoreRegMem(entryPosition, ctx.StackReg, emitter.positionOff)
	ctx.FreeReg(entryPosition)

	entrySuccess := ctx.AllocReg()
	ctx.EmitMovRegMemB(entrySuccess, entryAddr, entrySuccessOff)
	ctx.EmitCmpRegImm32(entrySuccess, 0)
	ctx.FreeReg(entrySuccess)
	ctx.EmitJump(CondEqual, hitFailure)

	valuePtr := ctx.AllocReg()
	ctx.EmitMovRegMem(valuePtr, entryAddr, entryValuePtrOff)
	valueAux := ctx.AllocRegExcept(valuePtr)
	ctx.EmitMovRegMem(valueAux, entryAddr, entryValueAuxOff)
	ctx.FreeReg(entryAddr)
	cachedValue := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: valuePtr, Reg2: valueAux}
	ctx.BindReg(valuePtr, &cachedValue)
	ctx.BindReg(valueAux, &cachedValue)
	emitter.pushValue(cachedValue)
	acceptedCont := emitter.loadScratchInt(emitter.memoCheckAcceptedOff)
	ctx.EmitStoreRegMem(acceptedCont.Reg, ctx.StackReg, emitter.continuationOff)
	ctx.FreeDesc(&acceptedCont)
	ctx.EmitJmp(emitter.dispatchLabel)

	ctx.MarkLabel(hitFailure)
	rejectedCont := emitter.loadScratchInt(emitter.memoCheckRejectedOff)
	ctx.EmitStoreRegMem(rejectedCont.Reg, ctx.StackReg, emitter.continuationOff)
	ctx.FreeDesc(&rejectedCont)
	ctx.EmitJmp(emitter.dispatchLabel)

	// miss: definite first visit - record it and run the rule body. The
	// target rule is only known at runtime here (shared block), so
	// dispatch through the same jump table jitEmitParserProgramCore's own
	// entry dispatch uses, instead of a compile-time-constant jump.
	ctx.MarkLabel(miss)
	missRuleID := emitter.loadScratchInt(emitter.memoCheckRuleOff)
	missAccepted := emitter.loadScratchInt(emitter.memoCheckAcceptedOff)
	missRejected := emitter.loadScratchInt(emitter.memoCheckRejectedOff)
	missPosition := emitter.loadPosition()
	missState := emitter.statePointer()
	emitter.emitVoid(jitParserRecordFirstVisitNative, missState, missRuleID, missAccepted, missRejected, missPosition)
	ctx.FreeDesc(&missState)
	ctx.FreeDesc(&missPosition)
	ctx.FreeDesc(&missAccepted)
	ctx.FreeDesc(&missRejected)
	invalidMiss := ctx.ReserveLabel()
	ctx.EmitJumpTable(missRuleID.Reg, emitter.ruleLabels, invalidMiss)
	ctx.FreeDesc(&missRuleID)
	ctx.MarkLabel(invalidMiss)
	ctx.EmitJmp(emitter.failLabel)

	// fallback: left recursion may be in play - defer to the full
	// jitParserEnterRuleNative logic, unchanged from before this change.
	ctx.MarkLabel(fallback)
	fallbackRuleID := emitter.loadScratchInt(emitter.memoCheckRuleOff)
	fallbackAccepted := emitter.loadScratchInt(emitter.memoCheckAcceptedOff)
	fallbackRejected := emitter.loadScratchInt(emitter.memoCheckRejectedOff)
	position = emitter.loadPosition()
	statePointer = emitter.statePointer()
	enterArgs := []JITValueDesc{statePointer, fallbackRuleID, fallbackAccepted, fallbackRejected, position}
	var wordsBuf [16]goCallArgWord
	words := ctx.flattenArgs(enterArgs, &wordsBuf)
	var resultsBuf [16]Reg
	results := ctx.EmitGoCall(GoFuncAddr(jitParserEnterRuleNative), words, 3, &resultsBuf, nil)
	ctx.FreeDesc(&statePointer)
	ctx.FreeDesc(&position)
	ctx.FreeDesc(&fallbackAccepted)
	ctx.FreeDesc(&fallbackRejected)
	ctx.EmitCmpRegImm32(results[2], 0)
	for _, reg := range results {
		ctx.FreeReg(reg)
	}
	cacheMiss := ctx.ReserveLabel()
	ctx.EmitJump(CondEqual, cacheMiss)
	ctx.EmitStoreRegMem(results[0], ctx.StackReg, emitter.continuationOff)
	ctx.EmitStoreRegMem(results[1], ctx.StackReg, emitter.positionOff)
	ctx.FreeDesc(&fallbackRuleID)
	ctx.EmitJmp(emitter.dispatchLabel)
	ctx.MarkLabel(cacheMiss)
	invalidFallback := ctx.ReserveLabel()
	ctx.EmitJumpTable(fallbackRuleID.Reg, emitter.ruleLabels, invalidFallback)
	ctx.FreeDesc(&fallbackRuleID)
	ctx.MarkLabel(invalidFallback)
	ctx.EmitJmp(emitter.failLabel)
}

// emitLexicalRuleRef is the entry-check-free fast path carved out of
// emitRuleRef: jitParserPushRuleFrame directly (void, no memo/left-recursion
// bookkeeping applies) and an unconditional jump to the rule body, instead of
// a call whose memo/head lookup can only ever report a miss here.
func (emitter *jitParserEmitter) emitLexicalRuleRef(node *jitParserNode, success, failure JITLabel) {
	accepted, rejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	position := emitter.loadPosition()
	statePointer := emitter.statePointer()
	emitter.emitVoid(jitParserPushRuleFrame, statePointer,
		jitParserScalar(int64(node.rule)),
		jitParserScalar(emitter.continuation(accepted)),
		jitParserScalar(emitter.continuation(rejected)),
		position,
		jitParserBoolScalar(false),
		jitParserBoolScalar(false))
	emitter.ctx.FreeDesc(&statePointer)
	emitter.ctx.FreeDesc(&position)
	emitter.ctx.EmitJmp(emitter.ruleLabels[node.rule])
	emitter.ctx.MarkLabel(accepted)
	if node.ignoreResult {
		emitter.discardValue()
	}
	emitter.ctx.EmitJmp(success)
	emitter.ctx.MarkLabel(rejected)
	emitter.ctx.EmitJmp(failure)
}

// emitMemoFencePush / emitMemoCompact / emitMemoFencePop drive the per-iteration
// memo compaction for a repeat that markFenceableRepeats proved can never roll
// back a committed iteration (node.fenceMemo). The fence records the memo table
// high-water mark at loop entry; every committed iteration's packrat entries are
// dead the moment the iteration commits, so they are truncated back to that mark
// instead of accumulating for the whole input.
func (emitter *jitParserEmitter) emitMemoFencePush() {
	statePtr := emitter.statePointer()
	emitter.emitVoid(jitParserMemoFencePushNative, statePtr)
	emitter.ctx.FreeDesc(&statePtr)
}

func (emitter *jitParserEmitter) emitMemoCompact() {
	statePtr := emitter.statePointer()
	emitter.emitVoid(jitParserMemoCompactNative, statePtr)
	emitter.ctx.FreeDesc(&statePtr)
}

func (emitter *jitParserEmitter) emitMemoFencePop() {
	statePtr := emitter.statePointer()
	emitter.emitVoid(jitParserMemoFencePopNative, statePtr)
	emitter.ctx.FreeDesc(&statePtr)
}

// emitMemoFenceExit compacts the last iteration's growth away and pops the fence
// on every path that leaves the repeat.
func (emitter *jitParserEmitter) emitMemoFenceExit() {
	emitter.emitMemoCompact()
	emitter.emitMemoFencePop()
}

// emitRepeatItem emits a repeat's item production (children[0]) with
// repeatItemDepth raised, so a ladder reference inside it takes the speculative
// descent (value-list position). The separator (children[1]) is emitted plainly.
func (emitter *jitParserEmitter) emitRepeatItem(item *jitParserNode, rule int, success, failure JITLabel) {
	emitter.repeatItemDepth++
	emitter.emitNode(item, rule, success, failure)
	emitter.repeatItemDepth--
}

func (emitter *jitParserEmitter) emitRepeat(node *jitParserNode, rule int, success, failure JITLabel) {
	if node.accumulate {
		emitter.emitRepeatAccumulate(node, rule, success, failure)
		return
	}
	if node.noMemo {
		emitter.noMemoDepth++
		defer func() { emitter.noMemoDepth-- }()
	}
	emitter.pushCheckpoint()
	if !node.ignoreResult {
		emitter.emitStateVoid(jitParserPushMarkNative)
	}
	if node.fenceMemo {
		emitter.emitMemoFencePush()
	}
	firstAccepted, firstRejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	emitter.pushCheckpoint()
	emitter.emitRepeatItem(node.children[0], rule, firstAccepted, firstRejected)
	emitter.ctx.MarkLabel(firstAccepted)
	position := emitter.loadPosition()
	progress := emitter.emitStateScalar(jitParserCommitProgressNative, 1, position)
	emitter.ctx.FreeDesc(&position)
	emitter.ctx.EmitCmpRegImm32(progress.Reg, 0)
	emitter.ctx.FreeDesc(&progress)
	done := emitter.ctx.ReserveLabel()
	emitter.ctx.EmitJump(CondEqual, done)
	loop := emitter.ctx.ReserveLabel()
	emitter.ctx.EmitJmp(loop)
	emitter.ctx.MarkLabel(firstRejected)
	emitter.restoreCheckpoint()
	if node.kind == jitParserOneOrMore {
		emitter.restoreCheckpoint()
		if node.fenceMemo {
			emitter.emitMemoFenceExit()
		}
		emitter.ctx.EmitJmp(failure)
	} else {
		emitter.ctx.EmitJmp(done)
	}
	emitter.ctx.MarkLabel(loop)
	if node.fenceMemo {
		emitter.emitMemoCompact()
	}
	emitter.pushCheckpoint()
	separatorAccepted, iterationAccepted, iterationRejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	emitter.emitNode(node.children[1], rule, separatorAccepted, iterationRejected)
	emitter.ctx.MarkLabel(separatorAccepted)
	emitter.emitRepeatItem(node.children[0], rule, iterationAccepted, iterationRejected)
	emitter.ctx.MarkLabel(iterationAccepted)
	position = emitter.loadPosition()
	progress = emitter.emitStateScalar(jitParserCommitProgressNative, 1, position)
	emitter.ctx.FreeDesc(&position)
	emitter.ctx.EmitCmpRegImm32(progress.Reg, 0)
	emitter.ctx.FreeDesc(&progress)
	emitter.ctx.EmitJump(CondEqual, done)
	emitter.ctx.EmitJmp(loop)
	emitter.ctx.MarkLabel(iterationRejected)
	emitter.restoreCheckpoint()
	emitter.ctx.EmitJmp(done)
	emitter.ctx.MarkLabel(done)
	if node.fenceMemo {
		emitter.emitMemoFenceExit()
	}
	if !node.ignoreResult {
		emitter.emitStateVoid(jitParserMergeMarkNative, jitParserBoolScalar(false))
	}
	emitter.commitCheckpoint()
	emitter.ctx.EmitJmp(success)
}

// emitRepeatAccumulate lowers the accumulation form of * / + : accInit() once
// into a frame slot, acc = accStep(acc, itemvalue) per accepted item (the
// item's generator value is popped off state.values, never collected), and
// accFinish(acc) once as the repeat's single pushed result. No pushMark /
// mergeMark (i.e. no make+copy per repeat). The accumulator is fresh on every
// entry, so an outer backtrack that re-enters this node simply re-inits.
func (emitter *jitParserEmitter) emitRepeatAccumulate(node *jitParserNode, rule int, success, failure JITLabel) {
	ctx := emitter.ctx
	emitter.noMemoDepth++
	defer func() { emitter.noMemoDepth-- }()

	accOff := ctx.AllocStack(16)
	ctx.EmitMovRegImm64(ctx.ScratchReg, 0)
	ctx.EmitStoreRegMem(ctx.ScratchReg, ctx.StackReg, accOff)
	ctx.EmitStoreRegMem(ctx.ScratchReg, ctx.StackReg, accOff+8)
	ctx.setStackPointer(jitStackRootFrameSP, accOff-ctx.DynamicSP, true)
	accTarget := func() JITValueDesc {
		return JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: accOff, Rooted: true}
	}
	clearAcc := func() {
		ctx.EmitMovRegImm64(ctx.ScratchReg, 0)
		ctx.EmitStoreRegMem(ctx.ScratchReg, ctx.StackReg, accOff)
		ctx.EmitStoreRegMem(ctx.ScratchReg, ctx.StackReg, accOff+8)
	}
	callAcc := func(proc *Proc, args []JITValueDesc) {
		ctx.ReclaimUntrackedRegs()
		alloc := ctx.SnapshotAllocState()
		v := JITEmitProcInline(ctx, proc, args, ctx.SliceBase, JITValueDesc{Loc: LocAny})
		ctx.EnsureDesc(&v)
		dst := accTarget()
		ctx.EmitCopyScmerToDesc(&dst, &v)
		ctx.FreeDesc(&v)
		ctx.RestoreAllocState(alloc)
	}
	step := func() {
		val := emitter.emitStateScalar(jitParserPopValueNative, 2)
		val.Type = JITTypeUnknown
		acc := accTarget()
		callAcc(node.accStep, []JITValueDesc{acc, val})
		ctx.FreeDesc(&val)
	}

	callAcc(node.accInit, nil)

	emitter.pushCheckpoint()
	firstAccepted, firstRejected := ctx.ReserveLabel(), ctx.ReserveLabel()
	emitter.pushCheckpoint()
	emitter.emitRepeatItem(node.children[0], rule, firstAccepted, firstRejected)
	ctx.MarkLabel(firstAccepted)
	step()
	position := emitter.loadPosition()
	progress := emitter.emitStateScalar(jitParserCommitProgressNative, 1, position)
	ctx.FreeDesc(&position)
	ctx.EmitCmpRegImm32(progress.Reg, 0)
	ctx.FreeDesc(&progress)
	done := ctx.ReserveLabel()
	ctx.EmitJump(CondEqual, done)
	loop := ctx.ReserveLabel()
	ctx.EmitJmp(loop)

	ctx.MarkLabel(firstRejected)
	emitter.restoreCheckpoint()
	if node.kind == jitParserOneOrMore {
		emitter.restoreCheckpoint()
		clearAcc()
		ctx.EmitJmp(failure)
	} else {
		ctx.EmitJmp(done)
	}

	ctx.MarkLabel(loop)
	emitter.pushCheckpoint()
	separatorAccepted, iterationAccepted, iterationRejected := ctx.ReserveLabel(), ctx.ReserveLabel(), ctx.ReserveLabel()
	emitter.emitNode(node.children[1], rule, separatorAccepted, iterationRejected)
	ctx.MarkLabel(separatorAccepted)
	emitter.emitRepeatItem(node.children[0], rule, iterationAccepted, iterationRejected)
	ctx.MarkLabel(iterationAccepted)
	step()
	position = emitter.loadPosition()
	progress = emitter.emitStateScalar(jitParserCommitProgressNative, 1, position)
	ctx.FreeDesc(&position)
	ctx.EmitCmpRegImm32(progress.Reg, 0)
	ctx.FreeDesc(&progress)
	ctx.EmitJump(CondEqual, done)
	ctx.EmitJmp(loop)
	ctx.MarkLabel(iterationRejected)
	emitter.restoreCheckpoint()
	ctx.EmitJmp(done)

	ctx.MarkLabel(done)
	ctx.ReclaimUntrackedRegs()
	acc := accTarget()
	finishAlloc := ctx.SnapshotAllocState()
	res := JITEmitProcInline(ctx, node.accFinish, []JITValueDesc{acc}, ctx.SliceBase, JITValueDesc{Loc: LocAny})
	ctx.EnsureDesc(&res)
	res = jitPlaceScmerIntoTarget(ctx, res, JITValueDesc{
		Loc: LocStackPair, Type: JITTypeUnknown,
		StackOff: emitter.generatorValueOff, Rooted: true,
	})
	ctx.setStackPointer(jitStackRootFrameBP, emitter.generatorValueOff, true)
	ctx.RestoreAllocState(finishAlloc)
	emitter.pushValue(res)
	ctx.FreeDesc(&res)
	emitter.commitCheckpoint()
	clearAcc()
	ctx.FreeStack(16)
	ctx.EmitJmp(success)
}

func (emitter *jitParserEmitter) emitExclude(node *jitParserNode, rule int, success, failure JITLabel) {
	if len(node.children) == 0 {
		emitter.ctx.EmitJmp(failure)
		return
	}
	emitter.pushCheckpoint()
	mainAccepted, mainRejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
	emitter.emitNode(node.children[0], rule, mainAccepted, mainRejected)
	emitter.ctx.MarkLabel(mainRejected)
	emitter.restoreCheckpoint()
	emitter.ctx.EmitJmp(failure)
	emitter.ctx.MarkLabel(mainAccepted)
	continuation := emitter.loadPosition()
	emitter.emitStateVoid(jitParserPushPositionNative, continuation)
	emitter.ctx.FreeDesc(&continuation)
	for _, excluded := range node.children[1:] {
		start := emitter.emitStateScalar(jitParserCheckpointPositionNative, 1)
		emitter.storePosition(start)
		emitter.pushCheckpoint()
		excludedAccepted, excludedRejected := emitter.ctx.ReserveLabel(), emitter.ctx.ReserveLabel()
		emitter.emitNode(excluded, rule, excludedAccepted, excludedRejected)
		emitter.ctx.MarkLabel(excludedAccepted)
		emitter.restoreCheckpoint()
		discardedPosition := emitter.emitStateScalar(jitParserPopPositionNative, 1)
		emitter.ctx.FreeDesc(&discardedPosition)
		emitter.restoreCheckpoint()
		emitter.ctx.EmitJmp(failure)
		emitter.ctx.MarkLabel(excludedRejected)
		emitter.restoreCheckpoint()
	}
	continuation = emitter.emitStateScalar(jitParserPopPositionNative, 1)
	emitter.storePosition(continuation)
	emitter.commitCheckpoint()
	emitter.ctx.EmitJmp(success)
}

func (emitter *jitParserEmitter) emitNode(node *jitParserNode, rule int, success, failure JITLabel) {
	switch node.kind {
	case jitParserAtom, jitParserRegex:
		emitter.emitTerminal(node, rule, success, failure)
	case jitParserSequence:
		emitter.emitSequence(node, rule, success, failure)
	case jitParserChoice:
		emitter.emitChoice(node, rule, success, failure)
	case jitParserExclude:
		emitter.emitExclude(node, rule, success, failure)
	case jitParserZeroOrMore, jitParserOneOrMore:
		emitter.emitRepeat(node, rule, success, failure)
	case jitParserOptional:
		emitter.emitOptional(node, rule, success)
	case jitParserBind:
		emitter.emitBind(node, rule, success, failure)
	case jitParserCapture:
		emitter.emitCapture(node, rule, success, failure)
	case jitParserRuleRef:
		emitter.emitRuleRef(node, success, failure)
	case jitParserEnd:
		skipped := emitter.ctx.ReserveLabel()
		emitter.emitSkip(rule, skipped)
		emitter.ctx.MarkLabel(skipped)
		position := emitter.loadPosition()
		text := emitter.input
		emitter.ctx.EnsureDesc(&text)
		emitter.ctx.EmitShrRegImm8(text.Reg2, 8)
		emitter.ctx.EmitCmpInt64(position.Reg, text.Reg2)
		emitter.ctx.FreeDesc(&position)
		emitter.ctx.FreeDesc(&text)
		emitter.ctx.EmitJump(CondNotEqual, failure)
		if !node.ignoreResult {
			emitter.pushValue(JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil(), NoHeapPointer: true})
		}
		emitter.ctx.EmitJmp(success)
	case jitParserEmpty:
		if !node.ignoreResult {
			emitter.pushValue(JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil(), NoHeapPointer: true})
		}
		emitter.ctx.EmitJmp(success)
	case jitParserRest:
		if !node.ignoreResult {
			emitter.pushValue(emitter.substringAtPosition())
		}
		text := emitter.input
		emitter.ctx.EnsureDesc(&text)
		emitter.ctx.EmitShrRegImm8(text.Reg2, 8)
		emitter.ctx.EmitStoreRegMem(text.Reg2, emitter.ctx.StackReg, emitter.positionOff)
		emitter.ctx.FreeDesc(&text)
		emitter.ctx.EmitJmp(success)
	default:
		panic("jit: unsupported parser IR node")
	}
}

func jitEmitParserProgram(ctx *JITContext, _ []Scmer, descs []JITValueDesc, result JITValueDesc) JITValueDesc {
	if len(descs) != 4 || descs[0].Loc != LocImm || descs[0].Imm.GetTag() != tagAny {
		panic("jit: parser program expects a constant program, input, state and entry")
	}
	program, ok := descs[0].Imm.Any().(*jitParserProgram)
	if !ok || program == nil || len(program.rules) == 0 {
		panic("jit: invalid parser program")
	}
	return jitEmitParserProgramCore(ctx, program, jitParserInput(ctx, descs[1]), descs[2], descs[3], result, program.inlineActions, 0)
}

func jitEmitParserProgramCore(ctx *JITContext, program *jitParserProgram, input, state, entry JITValueDesc, result JITValueDesc, inlineActions bool, skipperRule int) JITValueDesc {
	emitter := &jitParserEmitter{ctx: ctx, program: program, input: input, state: state, entry: entry, inlineActions: inlineActions, skipperRule: skipperRule}
	if input.Type != tagString {
		panic("jit: parser core requires normalized text")
	}
	emitter.state.Type = tagAny
	emitter.entry.Type = tagInt
	emitter.positionOff = ctx.AllocStack(8)
	emitter.continuationOff = ctx.AllocStack(8)
	emitter.generatorValueOff = ctx.AllocSpill(16)
	ctx.setStackPointer(jitStackRootFrameBP, emitter.generatorValueOff, true)
	// Static parser callers already provide a stable rooted result slot. Reuse
	// it so adding result lifetime protection does not perturb the parser's
	// spill-frame layout. Generic callers need their result slot before rule
	// emission because both success and failure paths can cross safepoints.
	resultSlot := result
	resultInTarget := result.Loc == LocStackPair && result.StackOff < 0 && result.Rooted
	if !resultInTarget {
		resultOff := ctx.AllocSpill(16)
		ctx.setStackPointer(jitStackRootFrameBP, resultOff, true)
		resultSlot = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: resultOff, Rooted: true}
	}
	ctx.EmitMovRegImm64(ctx.ScratchReg, 0)
	ctx.EmitStoreRegMem(ctx.ScratchReg, ctx.StackReg, emitter.positionOff)
	emitter.ruleLabels = make([]JITLabel, len(program.rules))
	for index := range emitter.ruleLabels {
		emitter.ruleLabels[index] = ctx.ReserveLabel()
	}
	emitter.dispatchLabel = ctx.ReserveLabel()
	emitter.skipLabel = ctx.ReserveLabel()
	emitter.memoCheckRuleOff = ctx.AllocStack(8)
	emitter.memoCheckAcceptedOff = ctx.AllocStack(8)
	emitter.memoCheckRejectedOff = ctx.AllocStack(8)
	emitter.memoCheckLabel = ctx.ReserveLabel()
	finished, failed := ctx.ReserveLabel(), ctx.ReserveLabel()
	emitter.failLabel = failed
	finishedID, failedID := emitter.continuation(finished), emitter.continuation(failed)

	entryDesc := emitter.entry
	ctx.EnsureDesc(&entryDesc)
	var entryScalar JITValueDesc
	if entryDesc.Loc == LocRegPair {
		entryScalar = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: entryDesc.Reg2, NoHeapPointer: true}
	} else if entryDesc.Loc == LocReg {
		entryScalar = entryDesc
	} else {
		panic("jit: parser entry has no integer representation")
	}
	position := emitter.loadPosition()
	statePointer := emitter.statePointer()
	enterArgs := []JITValueDesc{statePointer, entryScalar, jitParserScalar(finishedID), jitParserScalar(failedID), position}
	var wordsBuf [16]goCallArgWord
	words := ctx.flattenArgs(enterArgs, &wordsBuf)
	var resultsBuf [16]Reg
	results := ctx.EmitGoCall(GoFuncAddr(jitParserEnterRuleNative), words, 3, &resultsBuf, nil)
	ctx.FreeDesc(&statePointer)
	ctx.FreeDesc(&position)
	ctx.EmitCmpRegImm32(results[2], 0)
	for _, reg := range results {
		ctx.FreeReg(reg)
	}
	entryMiss := ctx.ReserveLabel()
	ctx.EmitJump(CondEqual, entryMiss)
	ctx.EmitStoreRegMem(results[0], ctx.StackReg, emitter.continuationOff)
	ctx.EmitStoreRegMem(results[1], ctx.StackReg, emitter.positionOff)
	ctx.EmitJmp(emitter.dispatchLabel)
	ctx.MarkLabel(entryMiss)
	invalidEntry := ctx.ReserveLabel()
	ctx.EmitJumpTable(entryScalar.Reg, emitter.ruleLabels, invalidEntry)
	ctx.FreeDesc(&entryDesc)
	ctx.MarkLabel(invalidEntry)
	ctx.EmitJmp(failed)

	ruleAlloc := ctx.SnapshotAllocState()
	for ruleID := range program.rules {
		ctx.RestoreAllocState(ruleAlloc)
		ctx.MarkLabel(emitter.ruleLabels[ruleID])
		accepted, rejected := ctx.ReserveLabel(), ctx.ReserveLabel()
		emitter.currentRule = ruleID
		_, emitter.currentRuleIsLadderLevel = program.ladderFastPath[ruleID]
		emitter.emitNode(program.rules[ruleID].root, ruleID, accepted, rejected)
		ctx.MarkLabel(accepted)
		emitter.emitRuleReturn(ruleID, true)
		ctx.MarkLabel(rejected)
		emitter.emitRuleReturn(ruleID, false)
	}
	ctx.RestoreAllocState(ruleAlloc)

	emitter.emitMemoCheckBlock()

	ctx.MarkLabel(finished)
	skipped := ctx.ReserveLabel()
	emitter.emitSkip(skipperRule, skipped)
	ctx.MarkLabel(skipped)
	endPosition := emitter.loadPosition()
	text := emitter.input
	ctx.EnsureDesc(&text)
	ctx.EmitShrRegImm8(text.Reg2, 8)
	ctx.EmitCmpInt64(endPosition.Reg, text.Reg2)
	ctx.FreeDesc(&endPosition)
	ctx.FreeDesc(&text)
	ctx.EmitJump(CondNotEqual, failed)
	// Keep the established outgoing-frame shape for parser action calls. Their
	// stack maps and accumulator slots were emitted against this allocation.
	_ = ctx.AllocStack(16)
	done := ctx.ReserveLabel()
	out := emitter.emitStateScalar(jitParserFinish, 2)
	out.Type = JITTypeUnknown
	ctx.EmitCopyScmerToDesc(&resultSlot, &out)
	ctx.FreeDesc(&out)
	ctx.EmitJmp(done)

	ctx.MarkLabel(emitter.skipLabel)
	emitter.emitSkipBody(emitter.dispatchLabel)

	ctx.MarkLabel(emitter.dispatchLabel)
	continuation := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: ctx.AllocReg(), NoHeapPointer: true}
	ctx.BindReg(continuation.Reg, &continuation)
	ctx.EmitMovRegMem(continuation.Reg, ctx.StackReg, emitter.continuationOff)
	invalidContinuation := ctx.ReserveLabel()
	ctx.EmitJumpTable(continuation.Reg, emitter.continuations, invalidContinuation)
	ctx.FreeDesc(&continuation)
	ctx.MarkLabel(invalidContinuation)
	ctx.EmitJmp(failed)

	ctx.MarkLabel(failed)
	panicResult := emitter.emitStateScalar(jitParserPanic, 2, emitter.input)
	panicResult.Type = JITTypeUnknown
	ctx.EmitCopyScmerToDesc(&resultSlot, &panicResult)
	ctx.FreeDesc(&panicResult)
	ctx.MarkLabel(done)
	if resultInTarget {
		return resultSlot
	}
	return jitPlaceScmerIntoTarget(ctx, resultSlot, result)
}

func (emitter *jitParserEmitter) emitRuleReturn(ruleID int, success bool) {
	// A rule action may itself compile a nested expression and restore its
	// allocator snapshot. The cursor already has a stable parser-frame home.
	// Pass that slot to the return helper instead of keeping a register live
	// across binding lookups, action calls and the allocator restore.
	position := JITValueDesc{Loc: LocStack, Type: tagInt, StackOff: emitter.positionOff, NoHeapPointer: true}
	if success && emitter.inlineActions {
		// Grammar branches leave only descriptor-owned values live. Generator
		// lowering starts a new expression region and may immediately reserve a
		// result pair, so reclaim dead path temporaries before entering it.
		emitter.ctx.ReclaimUntrackedRegs()
		rule := &emitter.program.rules[ruleID]
		var value JITValueDesc
		if rule.generator.IsNil() {
			value = emitter.emitStateScalar(jitParserRuleValueNative, 2)
			value.Type = JITTypeUnknown
		} else {
			generatorAlloc := emitter.ctx.SnapshotAllocState()
			lexicalRules := make([]int, 0, 4)
			for lexicalRule := ruleID; lexicalRule >= 0; lexicalRule = emitter.program.rules[lexicalRule].lexicalParent {
				lexicalRules = append(lexicalRules, lexicalRule)
			}
			bindingEnv := emitter.ctx.StabilizeJITEnv(rule.jitOuter, false)
			allArgs := make([][]JITValueDesc, len(lexicalRules))
			for depth := len(lexicalRules) - 1; depth >= 0; depth-- {
				lexicalRuleID := lexicalRules[depth]
				lexicalRule := &emitter.program.rules[lexicalRuleID]
				args := make([]JITValueDesc, len(lexicalRule.bindings))
				for index := range args {
					sp := emitter.statePointer()
					callArgs := []JITValueDesc{
						sp, jitParserScalar(int64(lexicalRuleID)), jitParserScalar(int64(index)),
					}
					var wordsBuf [16]goCallArgWord
					words := emitter.ctx.flattenArgs(callArgs, &wordsBuf)
					off := emitter.ctx.AllocSpill(16)
					// Restored generator allocators reuse these slots. Discard any
					// old root until the helper has stored its new binding value.
					emitter.ctx.setStackPointer(jitStackRootFrameBP, off, false)
					emitter.ctx.EmitGoCallToFrame(GoFuncAddr(jitParserBindingValueForRuleNative), words, []int32{off, off + 8})
					emitter.ctx.setStackPointer(jitStackRootFrameBP, off, true)
					emitter.ctx.FreeDesc(&sp)
					args[index] = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: off, Rooted: true}
				}
				frameEnv := &JITEnv{Vars: make(map[Symbol]JITValueDesc, len(lexicalRule.bindings)), Numbered: args, Outer: bindingEnv}
				for index, symbol := range lexicalRule.bindings {
					frameEnv.Vars[symbol] = args[index]
				}
				bindingEnv = frameEnv
				allArgs[depth] = args
			}
			valueTarget := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: emitter.generatorValueOff, Rooted: true}
			if action := rule.compiledAction; action != nil {
				actionArgs := append([]JITValueDesc(nil), allArgs[0]...)
				for _, symbol := range rule.actionCaptures {
					capture, exists := bindingEnv.Lookup(symbol)
					if !exists {
						panic("jit: parser action capture " + string(symbol) + " is unavailable")
					}
					actionArgs = append(actionArgs, capture)
				}
				entryValue := NewAny(action)
				emitter.ctx.TrackImm(entryValue)
				entry := emitter.immPair(entryValue)
				args := jitMaterializeVirtualGoSlice(emitter.ctx, actionArgs)
				value = emitter.ctx.EmitGoCallScalar(GoFuncAddr(jitParserCallCompiledAction), []JITValueDesc{entry, args}, 2)
				value.Type = JITTypeUnknown
				value.Rooted = true
				value = jitPlaceScmerIntoTarget(emitter.ctx, value, valueTarget)
				emitter.ctx.FreeDesc(&entry)
				emitter.ctx.FreeDesc(&args)
			} else {
				emitter.ctx.ReclaimUntrackedRegs()
				outerRegs := emitter.ctx.PreserveOuterRegs()
				proc := Proc{Body: rule.generator, NumVars: len(rule.bindings), NumberedOnly: true}
				value = JITEmitProcInlineWithEnv(emitter.ctx, &proc, bindingEnv, emitter.ctx.SliceBase, valueTarget)
				emitter.ctx.RestoreOuterRegs(outerRegs)
			}
			for _, args := range allArgs {
				for index := range args {
					emitter.ctx.FreeDesc(&args[index])
				}
			}
			emitter.ctx.RestoreAllocState(generatorAlloc)
			// This slot is shared by every rule and dispatch can jump to code
			// emitted with an earlier root map. Keep its classification stable
			// across the complete parser program.
			emitter.ctx.setStackPointer(jitStackRootFrameBP, emitter.generatorValueOff, true)
		}
		if value.Loc == LocImm {
			value = jitCopyScmerToPair(emitter.ctx, value)
		}
		// Rule dispatch can jump backwards to code emitted before this rule.
		// A new permanent root here would disappear from those earlier stack
		// maps and later expose a collected value when this rule is revisited.
		// Reuse the return slot registered before emitting any parser rule.
		value = jitPlaceScmerIntoTarget(emitter.ctx, value, JITValueDesc{
			Loc: LocStackPair, Type: JITTypeUnknown,
			StackOff: emitter.generatorValueOff, Rooted: true,
		})
		emitter.ctx.setStackPointer(jitStackRootFrameBP, emitter.generatorValueOff, true)
		sp := emitter.statePointer()
		var argsBuf [16]goCallArgWord
		args := emitter.ctx.flattenArgs([]JITValueDesc{sp, position, value}, &argsBuf)
		var resultsBuf [16]Reg
		results := emitter.ctx.EmitGoCall(GoFuncAddr(jitParserReturnRuleValueNative), args, 3, &resultsBuf, nil)
		emitter.ctx.FreeDesc(&sp)
		emitter.ctx.FreeDesc(&value)
		emitter.ctx.EmitStoreRegMem(results[0], emitter.ctx.StackReg, emitter.continuationOff)
		emitter.ctx.EmitStoreRegMem(results[1], emitter.ctx.StackReg, emitter.positionOff)
		emitter.ctx.EmitCmpRegImm32(results[2], 0)
		for _, reg := range results {
			emitter.ctx.FreeReg(reg)
		}
		emitter.ctx.EmitJump(CondEqual, emitter.dispatchLabel)
		emitter.ctx.EmitJmp(emitter.ruleLabels[ruleID])
		return
	}
	sp := emitter.statePointer()
	var argsBuf [16]goCallArgWord
	args := emitter.ctx.flattenArgs([]JITValueDesc{sp, position, jitParserBoolScalar(success)}, &argsBuf)
	var resultsBuf [16]Reg
	results := emitter.ctx.EmitGoCall(GoFuncAddr(jitParserReturnRuleNative), args, 3, &resultsBuf, nil)
	emitter.ctx.FreeDesc(&sp)
	emitter.ctx.EmitStoreRegMem(results[0], emitter.ctx.StackReg, emitter.continuationOff)
	emitter.ctx.EmitStoreRegMem(results[1], emitter.ctx.StackReg, emitter.positionOff)
	emitter.ctx.EmitCmpRegImm32(results[2], 0)
	for _, reg := range results {
		emitter.ctx.FreeReg(reg)
	}
	emitter.ctx.EmitJump(CondEqual, emitter.dispatchLabel)
	emitter.ctx.EmitJmp(emitter.ruleLabels[ruleID])
}
