/*
Copyright (C) 2026-2027  Carl-Philip Hänsch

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

// jitProcStackPointerOffsets mirrors the GC pointer words of Proc. The layout
// test derives the expected words from reflect.Type, so adding or moving a
// pointer-bearing field cannot silently stale JIT stack maps.
var jitProcStackPointerOffsets = [...]int32{
	int32(unsafe.Offsetof(Proc{}.Params)),
	int32(unsafe.Offsetof(Proc{}.Body)),
	int32(unsafe.Offsetof(Proc{}.En)),
	int32(unsafe.Offsetof(Proc{}.Compiled)),
	int32(unsafe.Offsetof(Proc{}.OptimizerMeta)),
	int32(unsafe.Offsetof(Proc{}.lambdaMeta)),
	int32(unsafe.Offsetof(Proc{}.syntaxSize)),
	int32(unsafe.Offsetof(Proc{}.sourceSize)),
}

func jitSpecialFormList(name string, args []Scmer) []Scmer {
	list := make([]Scmer, len(args)+1)
	list[0] = compilerSpecialForm(name)
	copy(list[1:], args)
	return list
}

func jitEmitSpecialOuter(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	depth, validDepth := int64(0), false
	if len(args) == 2 {
		depth, validDepth = outerDepthLiteral(args[0])
	}
	if !validDepth {
		panic("jit: invalid outer reference")
	}
	current := ctx.Env
	ctx.Env = jitOuterEnv(current, depth)
	defer func() { ctx.Env = current }()
	return jitCompileExpr(ctx, args[1], ctx.SliceBase, result)
}

func jitEmitSpecialQuote(ctx *JITContext, args []Scmer, _ []JITValueDesc, _ JITValueDesc) JITValueDesc {
	if len(args) == 0 {
		imm := NewNil()
		ctx.TrackImm(imm)
		return JITValueDesc{Loc: LocImm, Type: tagNil, Imm: imm}
	}
	quoted := args[0]
	if quoted.GetTag() == tagSourceInfo {
		quoted = quoted.SourceInfo().value
	}
	ctx.TrackImm(quoted)
	return JITValueDesc{Loc: LocImm, Type: quoted.GetTag(), Imm: quoted}
}

func jitEmitSpecialEval(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if jitPlanRuntimeCaptures(ctx, ctx.Env, false).dynamic {
		panic("jit: reusable template requires static syntax environment")
	}
	if len(args) == 0 {
		panic("jit: eval expects an expression")
	}
	return jitEmitRuntimeCaptureCall(ctx, jitEvalSpecial, []Scmer{args[0]}, jitPlanRuntimeCaptures(ctx, ctx.Env, true), ctx.SliceBase, result)
}

func jitEmitSpecialTime(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if len(args) == 0 {
		panic("jit: time expects an expression")
	}
	body := jitCompileSpecialThunk(ctx, args[0], ctx.SliceBase, JITValueDesc{Loc: LocAny})
	callArgs := []JITValueDesc{body}
	if len(args) > 1 {
		callArgs = append(callArgs, jitCompileSpecialThunk(ctx, args[1], ctx.SliceBase, JITValueDesc{Loc: LocAny}))
	} else {
		callArgs = append(callArgs, JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()})
	}
	return jitEmitGoVariadicCallFromDescs(ctx, jitTimeSpecial, callArgs, result)
}

func jitEmitSpecialDefine(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if jitPlanRuntimeCaptures(ctx, ctx.Env, false).dynamic {
		panic("jit: reusable template cannot write an external frame")
	}
	if len(args) != 2 {
		panic("jit: malformed define/set")
	}
	binding := args[0]
	for binding.IsSourceInfo() {
		binding = binding.SourceInfo().value
	}
	if !binding.IsSymbol() {
		panic("jit: define/set target is not a symbol")
	}
	previousDefiningSymbol := ctx.DefiningSymbol
	ctx.DefiningSymbol = ""
	if jitIsLambdaForm(args[1]) {
		ctx.DefiningSymbol = binding.Symbol()
	}
	value := jitCompileExpr(ctx, args[1], ctx.SliceBase, JITValueDesc{Loc: LocAny})
	ctx.DefiningSymbol = previousDefiningSymbol
	if value.Loc == LocParserTemplate && value.Parser != nil {
		value.Parser.Name = binding.Symbol()
		if ctx.Env == nil {
			ctx.Env = &JITEnv{Vars: make(map[Symbol]JITValueDesc)}
		}
		if ctx.Env.Vars == nil {
			ctx.Env.Vars = make(map[Symbol]JITValueDesc)
		}
		ctx.Env.Vars[binding.Symbol()] = value
		return value
	}
	ctx.EnsureDesc(&value)
	stored := value
	if stored.Loc != LocRegPair && stored.Loc != LocImm && stored.Loc != LocStackPair && stored.Loc != LocInputPair {
		pair := jitAllocTrackedPair(ctx, stored.Type)
		stored = jitPlaceIntoPair(ctx, &stored, pair)
	}
	off := ctx.AllocStack(16)
	ctx.EmitStoreScmerToStack(stored, off)
	if ctx.Env == nil {
		ctx.Env = &JITEnv{Vars: make(map[Symbol]JITValueDesc)}
	} else if ctx.Env.Vars == nil {
		ctx.Env.Vars = make(map[Symbol]JITValueDesc)
	}
	ctx.Env.Vars[binding.Symbol()] = JITValueDesc{Loc: LocStackPair, Type: stored.Type, StackOff: off, NoHeapPointer: stored.NoHeapPointer, Rooted: true}
	return stored
}

func jitEmitSpecialSetN(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if ctx.Env != nil && ctx.Env.DynamicRuntime {
		panic("jit: reusable template cannot write an external frame")
	}
	if len(args) != 2 {
		panic("jit: malformed setN")
	}
	targetVar := args[0]
	for targetVar.IsSourceInfo() {
		targetVar = targetVar.SourceInfo().value
	}
	if !targetVar.IsNthLocalVar() {
		panic("jit: setN target is not a numbered local")
	}
	idx := int(targetVar.NthLocalVar())
	if idx < 0 || ctx.Env == nil || idx >= len(ctx.Env.Numbered) {
		panic("jit: setN target outside lexical frame")
	}
	value := jitCompileExpr(ctx, args[1], ctx.SliceBase, result)
	if value.Loc == LocParserTemplate && value.Parser != nil {
		ctx.Env.Numbered[idx] = value
		return value
	}
	if value.Loc != LocRegPair && value.Loc != LocImm && value.Loc != LocStackPair && value.Loc != LocInputPair {
		ctx.EnsureDesc(&value)
		pair := jitAllocTrackedPair(ctx, value.Type)
		value = jitPlaceIntoPair(ctx, &value, pair)
	}
	target := ctx.Env.Numbered[idx]
	ctx.EmitCopyScmerToDesc(&target, &value)
	target.Type = value.Type
	target.NoHeapPointer = value.NoHeapPointer
	target.Rooted = true
	ctx.Env.Numbered[idx] = target
	return jitPlaceScmerIntoTarget(ctx, value, result)
}

func jitEmitSpecialParser(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if jitPlanRuntimeCaptures(ctx, ctx.Env, false).dynamic {
		panic("jit: reusable template requires static syntax environment")
	}
	if len(args) == 0 {
		panic("jit: parser expects syntax")
	}
	generator, whitespace := NewNil(), NewNil()
	ignoreResult := false
	if len(args) > 1 {
		generator = args[1]
		ignoreResult = true
	}
	if len(args) > 2 {
		whitespace = args[2]
	}
	var runtimeOuter *Env
	if ctx.RuntimeEnv.GetTag() == tagAny {
		runtimeOuter, _ = ctx.RuntimeEnv.Any().(*Env)
	}
	return JITValueDesc{Loc: LocParserTemplate, Type: tagParser, Parser: &JITParserTemplate{
		Syntax: args[0], Generator: generator, Whitespace: whitespace,
		IgnoreResult: ignoreResult, Outer: ctx.Env, RuntimeOuter: runtimeOuter,
	}}
}

func jitEmitSpecialOptimizerProcReturn(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if len(args) != 2 {
		panic("jit: optimizer_proc_return expects procedure and return metadata")
	}
	value := jitCompileExpr(ctx, args[0], ctx.SliceBase, JITValueDesc{Loc: LocAny})
	metadata := jitCompileSpecialThunk(ctx, args[1], ctx.SliceBase, JITValueDesc{Loc: LocAny})
	return jitEmitGoVariadicCallFromDescs(ctx, jitOptimizerProcReturnSpecial, []JITValueDesc{value, metadata}, result)
}

func jitEmitSpecialBegin(scoped bool, reserve bool) func(*JITContext, []Scmer, []JITValueDesc, JITValueDesc) JITValueDesc {
	return func(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
		if scoped && ctx.Env != nil && ctx.Env.DynamicRuntime {
			panic("jit: reusable template cannot share external frame slots")
		}
		if reserve && len(args) < 2 {
			panic("jit: begin_mut expects a reserve and body")
		}
		if len(args) == 0 {
			imm := NewNil()
			ctx.TrackImm(imm)
			return JITValueDesc{Loc: LocImm, Type: tagNil, Imm: imm}
		}
		body := args
		if reserve {
			reserveExpr := args[0]
			for reserveExpr.IsSourceInfo() {
				reserveExpr = reserveExpr.SourceInfo().value
			}
			if reserveExpr.GetTag() != tagInt && reserveExpr.GetTag() != tagFloat {
				panic("jit: begin_mut reserve must be optimized to a number")
			}
			count := int(ToInt(reserveExpr))
			if count > ctx.LocalSlotCount {
				panic("jit: begin_mut reserve exceeds invocation frame")
			}
			body = args[1:]
		}
		outerEnv := ctx.Env
		if scoped {
			var numbered []JITValueDesc
			if outerEnv != nil {
				numbered = outerEnv.Numbered
			}
			ctx.Env = &JITEnv{Vars: make(map[Symbol]JITValueDesc), Numbered: numbered, Outer: outerEnv}
			defer func() { ctx.Env = outerEnv }()
		}
		for _, form := range body[:len(body)-1] {
			value := jitCompileExpr(ctx, form, ctx.SliceBase, JITValueDesc{Loc: LocAny})
			ctx.FreeDesc(&value)
		}
		return jitCompileExpr(ctx, body[len(body)-1], ctx.SliceBase, result)
	}
}

func jitEmitSpecialStackList(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	return jitCompileStackList(ctx, jitSpecialFormList("!list", args), ctx.SliceBase, result)
}

func jitSameCaptureLocation(left, right JITValueDesc) bool {
	if left.Loc != right.Loc {
		return false
	}
	switch left.Loc {
	case LocInputPair, LocClosurePair, LocStack, LocStackPair, LocStackTriple:
		return left.StackOff == right.StackOff
	case LocReg, LocRegPair, LocRegTriple:
		return left.Reg == right.Reg && left.Reg2 == right.Reg2 && left.Reg3 == right.Reg3
	case LocImm:
		return Equal(left.Imm, right.Imm)
	case LocMem:
		return left.MemPtr == right.MemPtr
	default:
		return false
	}
}

func jitOuterCaptureSymbol(ctx *JITContext, capture jitLambdaOuterCapture) (Symbol, bool) {
	env := ctx.Env
	for depth := 0; depth < capture.depth && env != nil; depth++ {
		env = env.Outer
	}
	index := int(capture.index)
	if env == nil || index < 0 || index >= len(env.Numbered) {
		return "", false
	}
	target := env.Numbered[index]
	var best Symbol
	for symbol, candidate := range env.Vars {
		if !jitSameCaptureLocation(candidate, target) {
			continue
		}
		if symbol == Symbol("session") {
			return symbol, true
		}
		if best == "" || symbol < best {
			best = symbol
		}
	}
	return best, best != ""
}

func jitEmitSpecialReservedList(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if ctx.Env != nil && (ctx.Env.DynamicRuntime || ctx.Env.RuntimeDepth > 0) {
		panic("jit: cannot reserve external runtime frame slots")
	}
	var capacityExpr Scmer
	switch {
	case len(args) == 2 && args[0].IsNthLocalVar():
		start := int(args[0].NthLocalVar())
		capacity := int(ToInt(args[1]))
		if capacity < 0 {
			capacity = 0
		}
		if start < 0 || ctx.Env == nil || start+capacity > len(ctx.Env.Numbered) {
			panic("jit: !!list slots outside invocation frame")
		}
		capacityExpr = NewInt(int64(capacity))
	case len(args) == 1:
		capacityExpr = args[0]
	default:
		panic("jit: malformed !!list")
	}
	capacity := jitCompileExpr(ctx, capacityExpr, ctx.SliceBase, JITValueDesc{Loc: LocAny})
	capacityPair := jitAllocTrackedPair(ctx, tagInt)
	capacity = jitPlaceScmerIntoTarget(ctx, capacity, capacityPair)
	target := jitEnsureResultPair(ctx, result)
	out := ctx.EmitGoCallScalarInto(GoFuncAddr(jitMakeReservedList), []JITValueDesc{capacity}, target)
	ctx.FreeDesc(&capacity)
	out.Type = tagSlice
	out.KnownSliceLen = 0
	if capacityExpr.IsInt() {
		out.KnownSliceCap = int32(ToInt(capacityExpr))
		if out.KnownSliceCap < 0 {
			out.KnownSliceCap = 0
		}
		out.SliceSizeKnown = true
	}
	return out
}

func jitEmitSpecialParallel(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	thunks := make([]JITValueDesc, 0, len(args))
	for _, child := range args {
		thunks = append(thunks, jitCompileSpecialThunk(ctx, child, ctx.SliceBase, JITValueDesc{Loc: LocAny}))
	}
	return jitEmitGoVariadicCallFromDescs(ctx, jitParallelSpecial, thunks, result)
}

func jitEmitSpecialMatch(name string) func(*JITContext, []Scmer, []JITValueDesc, JITValueDesc) JITValueDesc {
	return func(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
		if ctx.Env != nil && ctx.Env.DynamicRuntime {
			panic("jit: reusable template cannot share external match slots")
		}
		return jitCompileMatch(ctx, jitSpecialFormList(name, args), ctx.SliceBase, result)
	}
}

// IF arms have independent temporary ownership. Spill outer values before
// branching, retain only the common result, and restore the same allocator
// state on every sibling edge and at the join.
func jitEmitSpecialIf(ctx *JITContext, args []Scmer, values []JITValueDesc, result JITValueDesc) JITValueDesc {
	if result.Loc == LocUnboxed {
		if len(values) != 3 || values[0].Type != tagBool || values[1].Type != values[2].Type {
			return JITVectorUnsupported()
		}
		b := JITBatch{ctx: ctx, width: values[0].Lanes}
		if b.width == 0 {
			b.width = max(values[1].Lanes, values[2].Lanes)
		}
		v := b.Select(batchPayload(values[0]), batchPayload(values[1]), batchPayload(values[2]))
		return batchTyped(v, values[1].Type)
	}
	if len(args) < 2 {
		return jitPlaceScmerIntoTarget(ctx, JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}, result)
	}
	outerEnv := ctx.Env
	stableEnv := ctx.StabilizeJITEnv(outerEnv, true)
	// Reuse a caller-reserved pair before requesting more registers. Conditions
	// read the preserved input homes; caller stack destinations are written last.
	// Placement is reusable, while proofs about the previous value are not.
	pair := jitEnsureResultPair(ctx, result)
	saved := JITValueDesc{ID: pair.ID, Loc: LocRegPair, Type: JITTypeUnknown, Reg: pair.Reg, Reg2: pair.Reg2}
	ctx.ProtectReg(saved.Reg)
	ctx.ProtectReg(saved.Reg2)
	boundary := ctx.PreserveRegisters(JITRegisterBoundaryOptions{ReleaseHomes: true, ResultRegs: []Reg{saved.Reg, saved.Reg2}})
	ctx.Env = stableEnv
	branchState := ctx.SnapshotAllocState()
	endLabel := ctx.ReserveLabel()
	i := 0
	for i+1 < len(args) {
		thenLabel, nextLabel := ctx.ReserveLabel(), ctx.ReserveLabel()
		jitEmitCondJump(ctx, args[i], ctx.SliceBase, thenLabel, nextLabel)
		ctx.MarkLabel(thenLabel)
		ctx.RestoreAllocState(branchState)
		value := jitCompileExpr(ctx, args[i+1], ctx.SliceBase, saved)
		_ = jitPlaceScmerIntoTarget(ctx, value, saved)
		ctx.EmitJmp(endLabel)
		ctx.MarkLabel(nextLabel)
		ctx.RestoreAllocState(branchState)
		i += 2
	}
	if i < len(args) {
		value := jitCompileExpr(ctx, args[i], ctx.SliceBase, saved)
		_ = jitPlaceScmerIntoTarget(ctx, value, saved)
	} else {
		_ = jitPlaceScmerIntoTarget(ctx, JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}, saved)
	}
	ctx.MarkLabel(endLabel)
	ctx.Env = outerEnv
	boundary.Restore(ctx)
	ctx.UnprotectReg(saved.Reg2)
	ctx.UnprotectReg(saved.Reg)
	saved.Type, saved.NoHeapPointer = JITTypeUnknown, false
	ctx.BindReg(saved.Reg, &saved)
	ctx.BindReg(saved.Reg2, &saved)
	return jitPlaceScmerIntoTarget(ctx, saved, result)
}

func jitEmitSpecialIfCond(ctx *JITContext, args []Scmer, trueLabel, falseLabel JITLabel) {
	outerEnv := ctx.Env
	stableEnv := ctx.StabilizeJITEnv(outerEnv, true)
	boundary := ctx.PreserveRegisters(JITRegisterBoundaryOptions{ReleaseHomes: true})
	ctx.Env = stableEnv
	branchState := ctx.SnapshotAllocState()
	yes, no := ctx.ReserveLabel(), ctx.ReserveLabel()
	i := 0
	for i+1 < len(args) {
		thenLabel, nextLabel := ctx.ReserveLabel(), ctx.ReserveLabel()
		jitEmitCondJump(ctx, args[i], ctx.SliceBase, thenLabel, nextLabel)
		ctx.MarkLabel(thenLabel)
		ctx.RestoreAllocState(branchState)
		jitEmitCondJump(ctx, args[i+1], ctx.SliceBase, yes, no)
		ctx.MarkLabel(nextLabel)
		ctx.RestoreAllocState(branchState)
		i += 2
	}
	if i < len(args) {
		jitEmitCondJump(ctx, args[i], ctx.SliceBase, yes, no)
	} else {
		ctx.EmitJmp(no)
	}
	ctx.Env = outerEnv
	ctx.MarkLabel(yes)
	boundary.Restore(ctx)
	ctx.EmitJmp(trueLabel)
	ctx.MarkLabel(no)
	boundary.Restore(ctx)
	ctx.EmitJmp(falseLabel)
}

type jitConditionTargets struct{ yes, no JITLabel }

func jitEmitSpecialBoolFoldCond(takeWhen bool) JITCondEmitter {
	return func(ctx *JITContext, args []Scmer, trueLabel, falseLabel JITLabel) {
		jitEmitBoolFold(ctx, args, JITValueDesc{Loc: LocAny}, takeWhen, &jitConditionTargets{trueLabel, falseLabel})
	}
}

func jitEmitSpecialBoolFold(takeWhen bool) func(*JITContext, []Scmer, []JITValueDesc, JITValueDesc) JITValueDesc {
	return func(ctx *JITContext, args []Scmer, values []JITValueDesc, result JITValueDesc) JITValueDesc {
		if result.Loc == LocUnboxed {
			b := JITBatch{ctx: ctx}
			op, val := JITIntAnd, JITIntImmediate(-1)
			if takeWhen {
				op, val = JITIntOr, JITIntImmediate(0)
			}
			for _, x := range values {
				if x.Type != tagBool {
					return JITVectorUnsupported()
				}
				b.width = max(b.width, x.Lanes)
				val = b.Op(op, val, batchPayload(x))
			}
			return batchTyped(val, tagBool)
		}
		return jitEmitBoolFold(ctx, args, result, takeWhen, nil)
	}
}

// Value and branch contexts share SQL-3VL evaluation and short-circuit rules.
// Only decisive TRUE/FALSE may skip operands; UNKNOWN must keep evaluating.
// Every short-circuit exit rejoins the same outer allocator state. Operand
// temporaries may have been produced only on the continuing edge, so their
// spill roots cannot escape into a subsequent call's stack map. Keep only the
// pointer-free bool/NULL result across the existing register boundary.
func jitEmitBoolFold(ctx *JITContext, args []Scmer, result JITValueDesc, takeWhen bool, condition *jitConditionTargets) JITValueDesc {
	if len(args) == 0 {
		return jitEmitBoolFoldBody(ctx, args, result, takeWhen, condition)
	}
	outerEnv := ctx.Env
	stableEnv := ctx.StabilizeJITEnv(outerEnv, true)
	boundary := ctx.PreserveRegisters(JITRegisterBoundaryOptions{ReleaseHomes: true})
	ctx.Env = stableEnv
	if condition != nil {
		// Preserve branch lowering: filters need only an outgoing edge, not a
		// boxed boolean written to memory and immediately read back.
		yes, no := ctx.ReserveLabel(), ctx.ReserveLabel()
		jitEmitBoolFoldBody(ctx, args, JITValueDesc{Loc: LocAny}, takeWhen, &jitConditionTargets{yes, no})
		ctx.Env = outerEnv
		ctx.MarkLabel(yes)
		boundary.Restore(ctx)
		ctx.EmitJmp(condition.yes)
		ctx.MarkLabel(no)
		boundary.Restore(ctx)
		ctx.EmitJmp(condition.no)
		return JITValueDesc{}
	}
	saved := JITValueDesc{Loc: LocStackPair, StackOff: ctx.AllocStack(16), NoHeapPointer: true}
	value := jitEmitBoolFoldBody(ctx, args, JITValueDesc{Loc: LocAny}, takeWhen, nil)
	saved.Type = value.Type
	ctx.EmitStoreScmerToStack(value, saved.StackOff)
	ctx.FreeDesc(&value)
	ctx.Env = outerEnv
	boundary.Restore(ctx)
	return jitPlaceScmerIntoTarget(ctx, saved, result)
}

func jitEmitBoolFoldBody(ctx *JITContext, args []Scmer, result JITValueDesc, takeWhen bool, condition *jitConditionTargets) JITValueDesc {
	identity := !takeWhen
	if len(args) == 0 {
		imm := NewBool(identity)
		ctx.TrackImm(imm)
		if condition != nil {
			if identity {
				ctx.EmitJmp(condition.yes)
			} else {
				ctx.EmitJmp(condition.no)
			}
			return JITValueDesc{}
		}
		return JITValueDesc{Loc: LocImm, Type: tagBool, Imm: imm}
	}
	// Create the UNKNOWN home only when an emitted operand can be NULL.
	// Initialization precedes that first operand's branch, so every path which
	// reaches the final UNKNOWN test has passed the initialization.
	unknownOff := int32(-1)
	ensureUnknown := func() {
		if unknownOff < 0 {
			unknownOff = ctx.AllocStack(8)
			ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0), NoHeapPointer: true}, unknownOff)
		}
	}
	decisiveLabel := ctx.ReserveLabel()
	unknownLabel := ctx.ReserveLabel()
	endLabel := ctx.ReserveLabel()
	for _, expression := range args {
		value := jitCompileExpr(ctx, expression, ctx.SliceBase, JITValueDesc{Loc: LocAny})
		nilValue := jitIsNilBorrowed(ctx, &value)
		if nilValue.Loc == LocImm && nilValue.Imm.Bool() {
			ensureUnknown()
			ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(1), NoHeapPointer: true}, unknownOff)
			ctx.FreeDesc(&value)
			continue
		}

		var nilLabel, nextLabel JITLabel
		hasNilBranch := nilValue.Loc != LocImm
		if hasNilBranch {
			ensureUnknown()
			nilLabel = ctx.ReserveLabel()
			nextLabel = ctx.ReserveLabel()
			ctx.EmitCmpRegImm32(nilValue.Reg, 0)
			ctx.EmitJcc(CcNE, nilLabel)
			ctx.FreeDesc(&nilValue)
		}

		if ctx.hasBooleanFlags(value) {
			ctx.lazyFlags = jitBooleanFlags{}
			if takeWhen {
				ctx.EmitJump(value.Condition, decisiveLabel)
			} else {
				ctx.EmitJump(InvertJITCondition(value.Condition), decisiveLabel)
			}
			ctx.FreeDesc(&value)
			ctx.ReclaimUntrackedRegs()
			continue
		}
		boolean := jitCondToBoolBorrowed(ctx, &value)
		ctx.FreeDesc(&value)
		if boolean.Loc == LocImm {
			if boolean.Imm.Bool() == takeWhen {
				ctx.EmitJmp(decisiveLabel)
				break
			}
			if hasNilBranch {
				ctx.EmitJmp(nextLabel)
			}
		} else {
			ctx.EmitCmpRegImm32(boolean.Reg, 0)
			if takeWhen {
				ctx.EmitJcc(CcNE, decisiveLabel)
			} else {
				ctx.EmitJcc(CcE, decisiveLabel)
			}
			ctx.FreeDesc(&boolean)
			if hasNilBranch {
				ctx.EmitJmp(nextLabel)
			}
		}
		ctx.ReclaimUntrackedRegs()
		if hasNilBranch {
			ctx.MarkLabel(nilLabel)
			ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(1), NoHeapPointer: true}, unknownOff)
			ctx.MarkLabel(nextLabel)
		}
	}
	if unknownOff >= 0 {
		unknown := ctx.AllocReg()
		ctx.EmitLoadFromStack(unknown, unknownOff)
		ctx.EmitCmpRegImm32(unknown, 0)
		ctx.EmitJcc(CcNE, unknownLabel)
		ctx.FreeReg(unknown)
	}
	if condition != nil {
		if identity {
			ctx.EmitJmp(condition.yes)
		} else {
			ctx.EmitJmp(condition.no)
		}
		ctx.MarkLabel(decisiveLabel)
		if takeWhen {
			ctx.EmitJmp(condition.yes)
		} else {
			ctx.EmitJmp(condition.no)
		}
		ctx.MarkLabel(unknownLabel)
		ctx.EmitJmp(condition.no)
		return JITValueDesc{}
	}
	target := jitEnsureResultPair(ctx, result)
	identityValue := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(identity)}
	_ = jitPlaceIntoPair(ctx, &identityValue, target)
	ctx.EmitJmp(endLabel)
	ctx.MarkLabel(decisiveLabel)
	decisiveValue := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(takeWhen)}
	_ = jitPlaceIntoPair(ctx, &decisiveValue, target)
	ctx.EmitJmp(endLabel)
	ctx.MarkLabel(unknownLabel)
	if unknownOff >= 0 {
		ctx.EmitMakeNil(target)
	}
	ctx.MarkLabel(endLabel)
	ctx.BindReg(target.Reg, &target)
	ctx.BindReg(target.Reg2, &target)
	if unknownOff < 0 {
		target.Type = tagBool
	} else {
		target.Type = JITTypeUnknown
	}
	return target
}

func jitEmitSpecialCoalesce(nilOnly bool) func(*JITContext, []Scmer, []JITValueDesc, JITValueDesc) JITValueDesc {
	return func(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
		if len(args) == 0 {
			imm := NewNil()
			ctx.TrackImm(imm)
			return JITValueDesc{Loc: LocImm, Type: tagNil, Imm: imm}
		}
		target := JITValueDesc{
			Loc: LocStackPair, Type: JITTypeUnknown,
			StackOff: ctx.AllocStack(16), Rooted: true,
		}
		ctx.PrepareScmerStackTarget(target.StackOff)
		store := func(value *JITValueDesc) {
			ctx.EmitCopyScmerToDesc(&target, value)
			ctx.FreeDesc(value)
		}
		endLabel := ctx.ReserveLabel()
		if nilOnly {
			nilValue := JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}
			store(&nilValue)
		}
		for i, expression := range args {
			value := jitCompileExpr(ctx, expression, ctx.SliceBase, JITValueDesc{Loc: LocAny})
			if !nilOnly && i == len(args)-1 {
				store(&value)
				break
			}
			if value.Loc == LocImm {
				take := !value.Imm.IsNil()
				if !nilOnly {
					take = value.Imm.Bool()
				}
				if take {
					store(&value)
					ctx.EmitJmp(endLabel)
					break
				}
				continue
			}
			predicate := jitIsNilBorrowed(ctx, &value)
			takeOnZero := true
			if !nilOnly {
				predicate = jitCondToBoolBorrowed(ctx, &value)
				takeOnZero = false
			}
			if predicate.Loc == LocImm {
				take := !predicate.Imm.Bool()
				if !takeOnZero {
					take = predicate.Imm.Bool()
				}
				if take {
					store(&value)
					ctx.EmitJmp(endLabel)
				} else {
					ctx.FreeDesc(&value)
				}
				continue
			}
			takeLabel, nextLabel := ctx.ReserveLabel(), ctx.ReserveLabel()
			ctx.EmitCmpRegImm32(predicate.Reg, 0)
			if takeOnZero {
				ctx.EmitJcc(CcE, takeLabel)
			} else {
				ctx.EmitJcc(CcNE, takeLabel)
			}
			ctx.EmitJmp(nextLabel)
			ctx.MarkLabel(takeLabel)
			store(&value)
			ctx.EmitJmp(endLabel)
			ctx.MarkLabel(nextLabel)
			ctx.FreeDesc(&predicate)
		}
		ctx.MarkLabel(endLabel)
		return jitPlaceScmerIntoTarget(ctx, target, result)
	}
}

// A code-buffer retry restarts its parent emitter, but already compiled bound
// templates are still valid. Keep them alive only for that parent's compile.
// Compare the complete body and capture layout: a traversal ordinal alone is
// not a proof that two closures use the same lexical bindings.
func jitCompileBoundLambdaTemplate(ctx *JITContext, template Scmer) Scmer {
	index := ctx.lambdaTemplateIndex
	ctx.lambdaTemplateIndex++
	candidate := template.Proc()
	if ctx.lambdaTemplates != nil && index < len(*ctx.lambdaTemplates) {
		cached := (*ctx.lambdaTemplates)[index]
		old := cached.Proc()
		if old != nil && old.compiled() != nil &&
			(old.compiled().CodePtr != nil || old.compiled().RuntimeFrameTemplate) &&
			old.NumVars == candidate.NumVars &&
			astStructuralEqual(old.Params, candidate.Params) &&
			astStructuralEqual(old.Body, candidate.Body) &&
			old.compiled().RuntimeFrameTemplate == candidate.compiled().RuntimeFrameTemplate &&
			old.compiled().CaptureBase == candidate.compiled().CaptureBase &&
			old.compiled().CaptureCount == candidate.compiled().CaptureCount &&
			astStructuralEqual(NewSlice(old.compiled().CaptureKeys), NewSlice(candidate.compiled().CaptureKeys)) {
			sameSymbols := len(old.compiled().CaptureSymbols) == len(candidate.compiled().CaptureSymbols)
			if sameSymbols {
				for i, symbol := range old.compiled().CaptureSymbols {
					if symbol != candidate.compiled().CaptureSymbols[i] {
						sameSymbols = false
						break
					}
				}
			}
			if sameSymbols {
				return cached
			}
		}
	}
	compiled := jitCompileModeDeferred(true, template, ctx.CompileScope)
	if ctx.lambdaTemplates != nil {
		if index == len(*ctx.lambdaTemplates) {
			*ctx.lambdaTemplates = append(*ctx.lambdaTemplates, compiled)
		} else {
			(*ctx.lambdaTemplates)[index] = compiled
		}
	}
	return compiled
}

// Only anonymous closures use the new opaque-frame sharing policy. Named
// self, parser/eval, external writes and unknown external call heads keep their
// established native construction path when this template does not compile.
// Compilation itself checks admission at the existing expression owners; no
// second syntax walk or first-invocation binding snapshot is involved.
func jitEmitRuntimeLambdaClosure(ctx *JITContext, compile bool, name, params, body Scmer, numVars int, plan jitRuntimeCapturePlan, result JITValueDesc) JITValueDesc {
	if compile && name.IsNil() {
		template := NewProcStruct(Proc{Params: params, Body: body, NumVars: numVars,
			Compiled: &JITEntryPoint{RuntimeFrameTemplate: true}})
		template = jitCompileBoundLambdaTemplate(ctx, template)
		if template.Proc() != nil && template.Proc().nativeCode() != 0 {
			ctx.TrackImm(template)
			return jitEmitRuntimeCaptureCall(ctx, jitBindRuntimeLambdaTemplate, []Scmer{template}, plan, ctx.SliceBase, result)
		}
	}
	runtimeArgs := []Scmer{NewBool(compile), name,
		NewSlice([]Scmer{compilerSpecialForm("quote"), params}),
		NewSlice([]Scmer{compilerSpecialForm("quote"), body}), NewInt(int64(numVars))}
	return jitEmitRuntimeCaptureCall(ctx, jitBuildLambdaClosureWithRuntimeEnv, runtimeArgs, plan, ctx.SliceBase, result)
}

func jitEmitSpecialLambda(ctx *JITContext, args []Scmer, _ []JITValueDesc, result JITValueDesc) JITValueDesc {
	if len(args) < 2 {
		panic("jit: lambda expects params and body")
	}
	params := args[0]
	if params.IsSourceInfo() {
		params = params.SourceInfo().value
	}
	body := args[1]
	numVars := 0
	if len(args) > 2 {
		numVars = int(ToInt(args[2]))
	}
	var ownedSyntax *procSyntaxSize
	if len(args) > 3 && args[3].GetTag() == tagAny {
		if proof, ok := matchingLambdaBindingProof(params, body, numVars, args[3]); ok {
			ownedSyntax = proof.syntaxSize
		}
	}
	// Raw internal ASTs do not carry the optimizer's explicit local-slot count.
	// Public parameters still occupy the leading numbered slots: captures must
	// start after them or the first callback argument aliases the first captured
	// outer value. Optimized lambdas already provide at least this value.
	if params.IsSlice() && numVars < len(params.Slice()) {
		numVars = len(params.Slice())
	} else if params.IsSymbol() && numVars < 1 {
		numVars = 1
	}
	numVars, _ = jitRequiredLocalSlots(body, numVars)
	argExprs := make([]Scmer, 0, 16)
	argExprs = append(argExprs, NewSlice([]Scmer{compilerSpecialForm("quote"), params}))
	argExprs = append(argExprs, NewSlice([]Scmer{compilerSpecialForm("quote"), body}))
	argExprs = append(argExprs, NewInt(int64(numVars)))
	environmentUse := jitExpressionRuntimeEnvUse(body)
	consumesRuntimeEnv := environmentUse != 0
	emitWithFrame := func() JITValueDesc {
		name := NewNil()
		if ctx.DefiningSymbol != "" {
			name = NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol(string(ctx.DefiningSymbol))})
		}
		compile := ctx.RecursiveLambdas && environmentUse&jitRuntimeEnvDynamicSyntax == 0
		return jitEmitRuntimeLambdaClosure(ctx, compile, name, params, body, numVars, jitPlanRuntimeCaptures(ctx, ctx.Env, true), result)
	}
	if environmentUse&jitRuntimeEnvLexicalFrame != 0 {
		// A compound OUTER evaluates in a different lexical frame.
		return emitWithFrame()
	}
	selected := jitPlanRuntimeCaptures(ctx, ctx.Env, false)
	if selected.dynamic {
		if ctx.DefiningSymbol != "" {
			panic("jit: reusable template requires existing named-self construction")
		}
		// Nested closures inside a reusable entry must retain the actual opaque
		// chain too. Never classify globals/capture-free lambdas from its first En.
		return emitWithFrame()
	}
	freeSymbols := jitLambdaFreeSymbols(params, body)
	capturedSymbols := make([]Symbol, 0, len(freeSymbols))
	if consumesRuntimeEnv {
		seen := make(map[Symbol]struct{}, len(freeSymbols))
		for _, symbol := range freeSymbols {
			seen[symbol] = struct{}{}
		}
		for _, symbol := range jitVisibleSymbols(ctx) {
			if _, exists := seen[symbol]; !exists {
				freeSymbols = append(freeSymbols, symbol)
				seen[symbol] = struct{}{}
			}
		}
	}
	for _, symbol := range freeSymbols {
		if symbol == ctx.DefiningSymbol {
			continue
		}
		if ctx.Env != nil {
			if _, ok := ctx.Env.Lookup(symbol); ok {
				capturedSymbols = append(capturedSymbols, symbol)
				argExprs = append(argExprs, NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol(string(symbol))}))
				argExprs = append(argExprs, NewSymbol(string(symbol)))
				continue
			}
		}
		if selected.bindsLocal(symbol) {
			// Capturing just the current value would miss a later Env rebinding.
			return emitWithFrame()
		}
	}
	outerCaptures, namedOuterCaptures := jitLambdaOuterCaptures(body, !consumesRuntimeEnv)
	if consumesRuntimeEnv {
		seen := make(map[jitLambdaOuterCapture]struct{}, len(outerCaptures))
		for _, capture := range outerCaptures {
			seen[capture] = struct{}{}
		}
		for index := 0; index < ctx.LocalSlotCount; index++ {
			capture := jitLambdaOuterCapture{index: NthLocalVar(index)}
			if _, exists := seen[capture]; !exists {
				outerCaptures = append(outerCaptures, capture)
			}
		}
	}
	for _, capture := range outerCaptures {
		key := NewNthLocalVar(capture.index)
		argExprs = append(argExprs, NewSlice([]Scmer{compilerSpecialForm("quote"), key}))
		argExprs = append(argExprs, jitLambdaCaptureReference(capture.index, capture.depth))
	}
	for _, capture := range namedOuterCaptures {
		argExprs = append(argExprs, NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol(string(capture.symbol))}))
		argExprs = append(argExprs, jitLambdaNamedCaptureReference(capture.symbol, capture.depth))
	}
	if ctx.RecursiveLambdas && len(capturedSymbols)+len(outerCaptures)+len(namedOuterCaptures) != 0 &&
		len(argExprs) == 3+2*(len(capturedSymbols)+len(outerCaptures)+len(namedOuterCaptures)) && !consumesRuntimeEnv {
		plainParams := params.WithoutSourceInfo()
		if plainParams.IsSlice() {
			publicParams := plainParams.Slice()
			captureBase := numVars
			symbolBindings := make(map[Symbol]NthLocalVar, len(capturedSymbols))
			for _, symbol := range capturedSymbols {
				symbolBindings[symbol] = NthLocalVar(captureBase + len(symbolBindings))
			}
			outerBindings := make(map[jitLambdaOuterCapture]NthLocalVar, len(outerCaptures))
			for _, capture := range outerCaptures {
				outerBindings[capture] = NthLocalVar(captureBase + len(symbolBindings) + len(outerBindings))
			}
			namedOuterBindings := make(map[jitLambdaNamedOuterCapture]NthLocalVar, len(namedOuterCaptures))
			for _, capture := range namedOuterCaptures {
				namedOuterBindings[capture] = NthLocalVar(captureBase + len(symbolBindings) + len(outerBindings) + len(namedOuterBindings))
			}
			captureCount := len(symbolBindings) + len(outerBindings) + len(namedOuterBindings)
			captureSymbols := append([]Symbol(nil), capturedSymbols...)
			for _, capture := range outerCaptures {
				symbol, _ := jitOuterCaptureSymbol(ctx, capture)
				captureSymbols = append(captureSymbols, symbol)
			}
			for _, capture := range namedOuterCaptures {
				captureSymbols = append(captureSymbols, capture.symbol)
			}
			boundBody := jitBindLambdaCaptures(body, symbolBindings, outerBindings, namedOuterBindings)
			argExprs[1] = NewSlice([]Scmer{compilerSpecialForm("quote"), boundBody})
			if ctx.DefiningSymbol == "" {
				template := jitBuildLambdaClosure(NewSlice(publicParams), boundBody, NewInt(int64(captureBase+captureCount)))
				template.Proc().Compiled = &JITEntryPoint{
					CaptureBase:    captureBase,
					CaptureCount:   captureCount,
					CaptureKeys:    jitLambdaCaptureKeys(argExprs[3:]),
					CaptureSymbols: captureSymbols,
				}
				template = jitCompileBoundLambdaTemplate(ctx, template)
				ctx.TrackImm(template)
				return jitEmitBoundLambdaProc(ctx, template, argExprs[3:], ctx.SliceBase, result, result.StackFunc, false)
			}
			selfParam := NthLocalVar(captureBase + captureCount)
			captureCount++
			boundBody = jitBindLambdaSelfValues(boundBody, ctx.DefiningSymbol, selfParam)
			template := jitBuildNamedLambdaClosure(
				NewSymbol(string(ctx.DefiningSymbol)), NewSlice(publicParams),
				boundBody, NewInt(int64(captureBase+captureCount)),
			)
			captures := append([]Scmer(nil), argExprs[3:]...)
			captures = append(captures,
				NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol("\x00jit-bound-self")}), NewNil())
			template.Proc().Compiled = &JITEntryPoint{
				CaptureBase:    captureBase,
				CaptureCount:   captureCount,
				CaptureKeys:    jitLambdaCaptureKeys(captures),
				CaptureSymbols: append(captureSymbols, ctx.DefiningSymbol),
			}
			template = jitCompileModeDeferred(true, template, ctx.CompileScope)
			ctx.TrackImm(template)
			return jitEmitBoundLambdaProc(ctx, template, captures, ctx.SliceBase, result, result.StackFunc, true)
		}
	}
	if ctx.RecursiveLambdas && ctx.DefiningSymbol != "" && len(argExprs) == 3 {
		closure := jitBuildNamedLambdaClosure(
			NewSymbol(string(ctx.DefiningSymbol)), params, body, NewInt(int64(numVars)),
		)
		closure.Proc().syntaxSize = ownedSyntax
		compiled := jitCompileModeDeferred(true, closure, ctx.CompileScope)
		ctx.TrackImm(compiled)
		return jitPlaceScmerIntoTarget(ctx, JITValueDesc{Loc: LocImm, Type: tagProc, Imm: compiled}, result)
	}
	if ctx.RecursiveLambdas && ctx.DefiningSymbol == "" && len(argExprs) == 3 && !consumesRuntimeEnv {
		closure := jitBuildLambdaClosure(params, body, NewInt(int64(numVars)))
		closure.Proc().syntaxSize = ownedSyntax
		compiled := jitCompileModeDeferred(true, closure, ctx.CompileScope)
		ctx.TrackImm(compiled)
		if result.StackFunc {
			return jitEmitBoundLambdaProc(ctx, compiled, nil, ctx.SliceBase, result, true, false)
		}
		return jitPlaceScmerIntoTarget(ctx, JITValueDesc{Loc: LocImm, Type: tagProc, Imm: compiled}, result)
	}
	builder := jitBuildLambdaClosure
	if ctx.DefiningSymbol != "" {
		argExprs = append([]Scmer{NewSlice([]Scmer{compilerSpecialForm("quote"), NewSymbol(string(ctx.DefiningSymbol))})}, argExprs...)
		builder = jitBuildNamedLambdaClosure
		if ctx.RecursiveLambdas && !consumesRuntimeEnv {
			builder = jitBuildNamedCompiledLambdaClosure
		}
	} else if ctx.RecursiveLambdas && !consumesRuntimeEnv {
		return jitEmitRuntimeLambdaClosure(ctx, true, NewNil(), params, body, numVars, jitPlanRuntimeCaptures(ctx, ctx.Env, true), result)
	}
	return jitEmitGoVariadicCallFromExprs(ctx, builder, argExprs, ctx.SliceBase, result, false)
}

func jitLambdaCaptureKeys(captureArgs []Scmer) []Scmer {
	if len(captureArgs)%2 != 0 {
		panic("jit: invalid lambda captures")
	}
	keys := make([]Scmer, len(captureArgs)/2)
	for index := range keys {
		keyExpr := captureArgs[index*2]
		if !keyExpr.IsSlice() || len(keyExpr.Slice()) != 2 || !keyExpr.Slice()[0].SymbolEquals("quote") {
			panic("jit: lambda capture key is not quoted")
		}
		keys[index] = keyExpr.Slice()[1]
	}
	return keys
}

// jitEmitBoundLambdaProc emits the complete Proc binder. Captures are evaluated
// into rooted frame slots. Escaping closures are initialized by one Go helper
// so pointer stores participate in concurrent GC marking.
func jitEmitBoundLambdaProc(ctx *JITContext, template Scmer, captureArgs []Scmer, sliceBase Reg, result JITValueDesc, stack, bindSelf bool) JITValueDesc {
	proc := template.Proc()
	if proc == nil || proc.compiled() == nil || proc.nativeCode() == 0 {
		panic("jit: lambda template is not compiled")
	}
	if len(captureArgs)%2 != 0 || len(captureArgs)/2 != proc.compiled().CaptureCount {
		panic("jit: invalid lambda captures")
	}
	captureCount := len(captureArgs) / 2

	capturesOff := int32(0)
	if captureCount != 0 {
		capturesOff = ctx.AllocStack(int32(captureCount * 16))
		for index := 0; index < captureCount; index++ {
			if bindSelf && index == captureCount-1 {
				continue
			}
			jitCompileRootedCallValueAt(ctx, captureArgs[index*2+1], sliceBase, capturesOff+int32(index*16))
		}
	}

	contextOffset := int32(unsafe.Offsetof(ProcJIT{}.Context))
	objectBytes := contextOffset + int32(captureCount*16)
	ctx.TrackImm(template)
	var object JITValueDesc
	objectOff := int32(0)
	if stack {
		objectOff = ctx.AllocStack(objectBytes)
		object = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: ctx.AllocReg(), Rooted: true, RelocatablePointer: true}
		ctx.EmitLeaRegMem(object.Reg, ctx.StackReg, objectOff)
		ctx.BindReg(object.Reg, &object)
	} else {
		typ := jitProcContextAllocation(captureCount)
		ctx.TrackPointer(typ)
		capturePointer := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: ctx.AllocReg(), Rooted: true, RelocatablePointer: true}
		ctx.EmitLeaRegMem(capturePointer.Reg, ctx.StackReg, capturesOff)
		ctx.BindReg(capturePointer.Reg, &capturePointer)
		object = ctx.EmitGoCallScalar(GoFuncAddr(jitBindProcContext), []JITValueDesc{
			{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uintptr(typ))), NoHeapPointer: true},
			{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uintptr(unsafe.Pointer(proc)))), NoHeapPointer: true},
			capturePointer,
			{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(captureCount)), NoHeapPointer: true},
			{Loc: LocImm, Type: tagBool, Imm: NewBool(bindSelf), NoHeapPointer: true},
		}, 1)
		ctx.FreeDesc(&capturePointer)
		object.Type = tagInt
		object.Rooted = true
		object.RelocatablePointer = true
		ctx.BindReg(object.Reg, &object)
	}

	ctx.ProtectReg(object.Reg)
	if stack {
		source := ctx.AllocReg()
		ctx.ProtectReg(source)
		ctx.EmitMovRegImm64(source, uint64(uintptr(unsafe.Pointer(proc))))
		for offset := int32(0); offset < int32(unsafe.Sizeof(Proc{})); offset += 8 {
			ctx.EmitMovRegMem(ctx.ScratchReg, source, offset)
			ctx.EmitStoreRegMem(ctx.ScratchReg, object.Reg, offset)
		}
		ctx.UnprotectReg(source)
		ctx.FreeReg(source)
		for _, offset := range jitProcStackPointerOffsets {
			ctx.setStackPointer(jitStackRootFrameSP, objectOff+offset, true)
		}
		for index := 0; index < captureCount; index++ {
			contextAt := contextOffset + int32(index*16)
			if bindSelf && index == captureCount-1 {
				ctx.EmitStoreRegMem(object.Reg, object.Reg, contextAt)
				ctx.EmitMovRegImm64(ctx.ScratchReg, makeAux(tagProc, 0))
				ctx.EmitStoreRegMem(ctx.ScratchReg, object.Reg, contextAt+8)
			} else {
				ctx.EmitMovRegMem(ctx.ScratchReg, ctx.StackReg, capturesOff+int32(index*16))
				ctx.EmitStoreRegMem(ctx.ScratchReg, object.Reg, contextAt)
				ctx.EmitMovRegMem(ctx.ScratchReg, ctx.StackReg, capturesOff+int32(index*16)+8)
				ctx.EmitStoreRegMem(ctx.ScratchReg, object.Reg, contextAt+8)
			}
			ctx.setStackPointer(jitStackRootFrameSP, objectOff+contextAt, true)
		}
	}
	target := jitEnsureResultPair(ctx, result)
	ctx.EmitMovRegReg(target.Reg, object.Reg)
	ctx.EmitMovRegImm64(target.Reg2, makeAux(tagProc, 0))
	target.Type = tagProc
	target.Rooted = true
	ctx.UnprotectReg(object.Reg)
	ctx.FreeDesc(&object)
	ctx.BindReg(target.Reg, &target)
	ctx.BindReg(target.Reg2, &target)
	return target
}
