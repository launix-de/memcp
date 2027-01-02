// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// Uniform values (type tags, arities, argument indices) stay in Go constant
// space. Only payload operations survive in the generated emitter.
// This runs in jitgen, never in the query compiler.
type unboxedValue struct {
	text      bool
	hint      bool
	field     string // immutable receiver path, evaluated at specialization
	argBit    uint8  // direct argument provenance for admission guards
	uniform   *ssa.Const
	expr      string
	directory bool
	address   bool
	boxed     bool
	boolean   bool
}

type unboxedUnsupported struct{}

// Generated only for repeated straight-line methods inside masked paths.
// All bookkeeping here belongs to jitgen, never the running query compiler.
type batchLeaf struct {
	name            string
	scalars, slices []string
	inputs          int
	cost            int
}
type unboxedRenderer struct {
	laneCalls int
	leaves    map[*ssa.Function]*batchLeaf
	local     *batchLeaf
	leafDefs  strings.Builder
	leafWork  int

	stringInputs, usedLength bool
	choices                  []bool
	branch                   int
	nonzero                  uint8
	*codeGen
	body   strings.Builder
	arity  int
	budget int
	temp   int
	pkg    *types.Package
}

func unboxedReject() { panic(unboxedUnsupported{}) }

type unboxedPolicy struct {
	laneRegions uint8
	enabled     bool
	nonzero     uint8
}

// Render a straight-line specialization inside the ordinary declaration
// emitter. Operand descriptors decide the width independently at every op.
func (cg *codeGen) unboxedSpecialization(fn *ssa.Function) (string, unboxedPolicy) {
	if !fn.Signature.Variadic() || len(fn.Params) != 1 || fn.Signature.Results().Len() != 1 || fn.Pkg == nil {
		return "", unboxedPolicy{}
	}
	pkg := fn.Pkg.Pkg
	scmer := pkg.Scope().Lookup("Scmer")
	if scmer == nil || !types.Identical(fn.Signature.Results().At(0).Type(), scmer.Type()) ||
		!types.Identical(fn.Params[0].Type(), types.NewSlice(scmer.Type())) {
		return "", unboxedPolicy{}
	}
	var b strings.Builder
	var variants []string
	policy := unboxedPolicy{nonzero: 0xff}
	cases := map[string][]string{}
	// Bound virtual argument unrolling just like scalar helper inlining.
	for arity := 1; arity <= 4; arity++ {
		g := unboxedRenderer{codeGen: cg, arity: arity, budget: 256, pkg: pkg}
		code := g.render(fn)
		if code == "" {
			g = unboxedRenderer{codeGen: cg, arity: arity, budget: 256, pkg: pkg, stringInputs: true}
			if candidate := g.render(fn); candidate != "" && g.usedLength {
				code = "jitRequireRawStrings(args)\n" + candidate
			}
		}
		if code == "" {
			continue
		}
		if !g.stringInputs {
			code = "jitRequireInts(args)\n" + code
		}
		// Only advertise facts required by every supported arity.
		policy.enabled = true
		// One bit per argument count for a scalar boundary, and a second
		// bit for a body large enough to loop even with leaf arguments.
		if g.laneCalls > 0 && !g.stringInputs {
			policy.laneRegions |= 1 << (arity - 1)
			if g.laneCalls > 1 || g.temp > 2 {
				policy.laneRegions |= 1 << (arity + 3)
			}
		}
		policy.nonzero &= g.nonzero
		if _, exists := cases[code]; !exists {
			variants = append(variants, code)
		}

		cases[code] = append(cases[code], fmt.Sprint(arity))
	}
	for _, code := range variants {
		fmt.Fprintf(&b, "case %s:\n%s\n", strings.Join(cases[code], ","), code)
	}
	if b.Len() == 0 {
		return "", unboxedPolicy{}
	}
	return "if jitUnboxedOperands(args,result) {\n switch len(args) {\n" + b.String() + "}\n panic(jitVectorUnsupported{})\n}\n", policy
}

func (g *unboxedRenderer) render(fn *ssa.Function) (result string) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(unboxedUnsupported); !ok {
				panic(r)
			}
			result = ""
		}
	}()
	out := g.call(fn, []unboxedValue{{directory: true}})
	if !out.boxed || out.expr == "" || g.temp == 0 {
		unboxedReject()
	}
	fmt.Fprintf(&g.body, "return %s", out.expr)
	return g.body.String()
}

type unboxedFrame struct {
	*unboxedRenderer
	values    map[ssa.Value]unboxedValue
	masked    bool
	condition string
	successor int
	result    unboxedValue
	returned  bool
}

func (f *unboxedFrame) read(v ssa.Value) unboxedValue {
	if c, ok := v.(*ssa.Const); ok {
		return unboxedValue{uniform: c}
	}
	val, ok := f.values[v]
	if !ok {
		unboxedReject()
	}
	return val
}

func (g *unboxedRenderer) call(fn *ssa.Function, args []unboxedValue) unboxedValue {
	if functionHasJITGenAnnotation(fn, "jitgen:noinline") || len(fn.Blocks) == 0 || len(args) != len(fn.Params) || len(fn.FreeVars) != 0 {
		unboxedReject()
	}
	values := map[ssa.Value]unboxedValue{}
	for i, arg := range args {
		values[fn.Params[i]] = arg
	}
	frame := unboxedFrame{unboxedRenderer: g, values: values}
	var prev *ssa.BasicBlock
	block := fn.Blocks[0]
	for {
		if g.storageMode && isLoopHeader(block) {
			unboxedReject()
		}
		// Read every loop-carried operand before replacing any phi result.
		var incoming []unboxedValue
		for _, ins := range block.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}
			pred := slices.Index(block.Preds, prev)
			if pred < 0 {
				unboxedReject()
			}
			incoming = append(incoming, frame.read(phi.Edges[pred]))
		}
		for i, val := range incoming {
			values[block.Instrs[i].(*ssa.Phi)] = val
		}
		frame.successor = 0
		for _, ins := range block.Instrs {
			g.budget--
			if g.budget < 0 {
				unboxedReject()
			}
			emitSSAInstruction(&frame, ins)
		}
		if frame.returned {
			return frame.result
		}
		if frame.successor >= len(block.Succs) {
			unboxedReject()
		}
		prev, block = block, block.Succs[frame.successor]
	}
}

func (*unboxedFrame) emitOther(ssa.Instruction)  { unboxedReject() }
func (*unboxedFrame) EmitPhi(*ssa.Phi)           {} // resolved in parallel on block entry
func (*unboxedFrame) EmitJump(*ssa.Jump)         {}
func (f *unboxedFrame) EmitReturn(v *ssa.Return) { f.result = f.read(v.Results[0]); f.returned = true }

func (f *unboxedFrame) EmitIf(v *ssa.If) {
	cond := f.read(v.Cond)
	if f.storageMode && cond.field != "" {
		if f.branch == len(f.choices) {
			panic(vectorBranch(cond.field))
		}
		if !f.choices[f.branch] {
			f.successor = 1
		}
		f.branch++
		return
	}
	if f.masked && cond.expr != "" {
		f.condition = cond.expr
		return
	}
	c := cond.uniform
	if c == nil {
		// A nullable guard may fold only once actual operand descriptors are
		// known. Continue down the non-null edge solely for a proven constant.
		if cond.expr == "" || cond.boxed || !f.returnsNil(v.Block().Succs[0]) {
			unboxedReject()
		}
		fmt.Fprintf(&f.body, "if %s.Loc != LocImm || %s.Imm.Bool() {panic(jitVectorUnsupported{})}\n", cond.expr, cond.expr)
		f.successor = 1
		return
	}
	if c.Value == nil || c.Value.Kind() != constant.Bool {
		unboxedReject()
	}
	if !constant.BoolVal(c.Value) {
		f.successor = 1
	}
}

func (f *unboxedFrame) returnsNil(block *ssa.BasicBlock) bool {
	if len(block.Instrs) != 2 {
		return false
	}
	call, ok := block.Instrs[0].(*ssa.Call)
	if !ok {
		return false
	}
	fn := call.Call.StaticCallee()
	ret, ok := block.Instrs[1].(*ssa.Return)
	return ok && len(ret.Results) == 1 && ret.Results[0] == call && fn != nil && fn.Pkg != nil && fn.Pkg.Pkg == f.pkg && fn.Signature.Recv() == nil && fn.Name() == "NewNil"
}

func (f *unboxedFrame) EmitIndexAddr(v *ssa.IndexAddr) {
	if f.storageMode {
		base := f.read(v.X)
		if base.field == "" {
			unboxedReject()
		}
		slice, ok := v.X.Type().Underlying().(*types.Slice)
		if !ok || !types.Identical(slice.Elem(), types.Typ[types.Uint64]) {
			unboxedReject()
		}
		index := f.read(v.Index)
		load := "batch.Load(" + base.field
		if l := f.local; l != nil {
			i := slices.Index(l.slices, base.field)
			if i < 0 {
				i = len(l.slices)
				l.slices = append(l.slices, base.field)
			}
			load = fmt.Sprintf("batch.LoadArg(%s.Slice(%d)", l.name, i)
		}
		f.values[v] = unboxedValue{expr: f.tempExpr(load + "," + storageOperand(index) + ")"), address: true}
		return
	}
	index := f.read(v.Index).uniform
	if !f.read(v.X).directory || index == nil || index.Value == nil {
		unboxedReject()
	}
	n, ok := constant.Int64Val(index.Value)
	if !ok || n < 0 || n >= int64(f.arity) {
		unboxedReject()
	}
	f.values[v] = unboxedValue{expr: fmt.Sprintf("args[%d]", n), address: true, argBit: 1 << n}
}

func (f *unboxedFrame) EmitUnOp(v *ssa.UnOp) {
	a := f.read(v.X)
	if f.storageMode && v.Op == token.MUL && a.field != "" {
		if l := f.local; l != nil && integerType(v.Type()) {
			i := slices.Index(l.scalars, a.field)
			if i < 0 {
				i = len(l.scalars)
				l.scalars = append(l.scalars, a.field)
			}
			a = unboxedValue{expr: fmt.Sprintf("%s.Arg(%d)", l.name, i+l.inputs)}
		} else if isScmerType(v.Type()) {
			a.boxed = true
			a.expr = "scm.JITValueDesc{Loc:scm.LocImm,Type:" + a.field + ".GetTag(),Imm:" + a.field + "}"
		}
		f.values[v] = a
	} else if v.Op == token.MUL && a.address {
		a.address = false
		a.boxed = !f.storageMode
		a.text = f.stringInputs
		f.values[v] = a
	} else if a.uniform != nil && v.Op == token.NOT {
		f.values[v] = unboxedValue{uniform: foldSSAConstant(v.Type(), v.Op, a.uniform, nil).value}
	} else {
		unboxedReject()
	}
}

func (f *unboxedFrame) EmitCall(v *ssa.Call) {
	operands := make([]unboxedValue, len(v.Call.Args))
	for i, a := range v.Call.Args {
		operands[i] = f.read(a)
	}
	f.values[v] = f.emitCall(v, operands)
}

func (f *unboxedFrame) EmitBinOp(v *ssa.BinOp) {
	f.values[v] = f.emitBinOp(v, f.read(v.X), f.read(v.Y))
}

func (g *unboxedRenderer) emitCall(v *ssa.Call, args []unboxedValue) unboxedValue {
	scalar := func(c constant.Value) unboxedValue { return unboxedValue{uniform: ssa.NewConst(c, v.Type())} }
	if builtin, ok := v.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "len" && args[0].directory {
		return scalar(constant.MakeInt64(int64(g.arity)))
	}
	if builtin, ok := v.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "len" && len(args) == 1 && args[0].text && !args[0].boxed && types.Identical(v.Call.Args[0].Type(), types.Typ[types.String]) {
		g.usedLength = true
		return unboxedValue{expr: g.tempExpr("ctx.emitStringLength(" + args[0].expr + ")")}
	}
	fn := v.Call.StaticCallee()
	if g.storageMode && fn != nil && fn.Pkg != nil && fn.Pkg.Pkg.Path() == "sync/atomic" && len(args) > 0 && args[0].hint {
		ptr := "unsafe.Pointer(&" + args[0].field + ")"
		switch fn.Name() {
		case "Load":
			return unboxedValue{expr: g.tempExpr("batch.LoadHint(" + ptr + ")")}
		case "Store":
			fmt.Fprintf(&g.body, "batch.StoreHint(%s,%s)\n", ptr, storageOperand(args[1]))
			return unboxedValue{}
		}
	}
	if g.storageMode && fn != nil && fn.Pkg != nil && fn.Pkg.Pkg.Path() == "github.com/launix-de/memcp/scm" && fn.Name() == "NewInt" && len(args) == 1 {
		return unboxedValue{expr: storageOperand(args[0]), boxed: true}
	}
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg != g.pkg || fn.Signature.Results().Len() != 1 {
		unboxedReject()
	}
	if len(args) == 1 {
		a := args[0]
		if a.boxed && a.text {
			if fn.Name() == "String" && types.Identical(v.Type(), types.Typ[types.String]) {
				a.boxed = false
				return a
			}
			if fn.Signature.Recv() == nil {
				unboxedReject()
			}
			switch fn.Name() {
			case "IsBufferString", "IsCString", "IsBString", "IsNil", "IsSourceInfo":
				return scalar(constant.MakeBool(false))
			case "IsString":
				return scalar(constant.MakeBool(true))
			}
			unboxedReject()
		}
		if a.boxed && fn.Signature.Recv() != nil && types.Identical(fn.Signature.Recv().Type(), g.pkg.Scope().Lookup("Scmer").Type()) {
			switch fn.Name() {
			case "IsNil", "IsFloat", "IsSourceInfo", "IsString":
				return scalar(constant.MakeBool(false))
			case "IsInt":
				return scalar(constant.MakeBool(!a.boolean))
			case "GetTag":
				tag := "tagInt"
				if a.boolean {
					tag = "tagBool"
				}
				info, ok := g.pkg.Scope().Lookup(tag).(*types.Const)
				if !ok {
					unboxedReject()
				}
				return scalar(info.Val())
			case "Int":
				if a.boolean {
					unboxedReject()
				}
				a.boxed = false
				return a
			}
		}
		if fn.Signature.Recv() == nil && (fn.Name() == "NewInt" || fn.Name() == "NewBool") && a.expr != "" {
			a.boxed = true
			a.boolean = fn.Name() == "NewBool"
			return a
		}
	}
	// Only static, non-capturing scalar helpers of a pure declaration.
	if functionHasJITGenAnnotation(fn, "jitgen:noinline") && fn.Signature.Recv() == nil && fn.Parent() == nil && len(args) > 0 && types.Identical(fn.Signature.Results().At(0).Type(), types.Typ[types.Int64]) {
		for _, param := range fn.Params {
			if !types.Identical(param.Type(), types.Typ[types.Int64]) {
				unboxedReject()
			}
		}
		return g.intCall(fn.Name(), args)
	}
	if leaf := g.leaves[fn]; leaf != nil && (fn.Signature.Recv() == nil || args[0].field != "") {
		return g.batchCall(fn, leaf, args)
	}
	return g.call(fn, args)
}

// Share the native body, including across different receiver instances.
// Immutable field values and slice addresses become explicit arguments.
func (g *unboxedRenderer) batchCall(fn *ssa.Function, l *batchLeaf, args []unboxedValue) unboxedValue {
	first := 0
	if fn.Signature.Recv() != nil {
		first = 1
	}
	if l.name == "" {
		l.name = fmt.Sprintf("leaf%d", g.temp+1)
		sub := unboxedRenderer{codeGen: g.codeGen, pkg: g.pkg, budget: g.budget, local: l}
		params := make([]unboxedValue, len(args))
		if first == 1 {
			params[0].field = "receiver"
		}
		l.inputs = len(args) - first
		for i := range l.inputs {
			params[i+first].expr = fmt.Sprintf("%s.Arg(%d)", l.name, i)
		}
		out := sub.call(fn, params)
		if out.boxed || out.expr == "" || sub.branch != 0 {
			unboxedReject()
		}
		g.budget = sub.budget
		l.cost = sub.temp
		fmt.Fprintf(&g.leafDefs, "%s:=batch.BeginFunc(%d,%d)\n{\n%sbatch.EndFunc(&%s,%s)\n}\n", l.name, l.inputs+len(l.scalars), len(l.slices), sub.body.String(), l.name, out.expr)
	}
	g.leafWork += l.cost
	var values []string
	for _, a := range args[first:] {
		values = append(values, storageOperand(a))
	}
	var data []string
	for _, field := range l.scalars {
		values = append(values, storageOperand(unboxedValue{field: args[0].field + strings.TrimPrefix(field, "receiver")}))
	}
	for _, field := range l.slices {
		data = append(data, args[0].field+strings.TrimPrefix(field, "receiver"))
	}
	return unboxedValue{expr: g.tempExpr(fmt.Sprintf("batch.Call(&%s,[]scm.JITValueDesc{%s},[][]uint64{%s})", l.name, strings.Join(values, ","), strings.Join(data, ",")))}
}

func repeatedBatchLeaves(fn *ssa.Function) map[*ssa.Function]*batchLeaf {
	leaves := map[*ssa.Function]*batchLeaf{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			callee := call.Call.StaticCallee()
			if callee == nil || callee.Pkg != fn.Pkg || !integerType(call.Type()) || len(callee.Blocks) != 1 || len(callee.FreeVars) != 0 {
				continue
			}
			if _, seen := leaves[callee]; !seen {
				leaves[callee] = nil
				continue
			}
			if batchLeafEligible(callee) {
				leaves[callee] = &batchLeaf{}
			}
		}
	}
	return leaves
}

// No nested calls, control flow, mutable memory or safepoints. Count
// arithmetic and indexed loads against argument, mask and result transfers.
func batchLeafEligible(fn *ssa.Function) bool {
	params := fn.Params
	if fn.Signature.Recv() != nil {
		params = params[1:]
	}
	if len(params) == 0 {
		return false
	}
	for _, p := range params {
		if !integerType(p.Type()) {
			return false
		}
	}
	ops := 0
	for _, op := range fn.Blocks[0].Instrs {
		switch op.(type) {
		case *ssa.BinOp, *ssa.IndexAddr:
			ops++
		case *ssa.FieldAddr, *ssa.UnOp, *ssa.Convert, *ssa.Return:
		default:
			return false
		}
	}
	return ops > len(fn.Params)+2
}

func unboxedOperand(x unboxedValue) string {
	if x.expr != "" && !x.boxed && !x.address {
		return x.expr
	}
	if x.uniform != nil && x.uniform.Value != nil {
		if n, ok := constant.Int64Val(x.uniform.Value); ok {
			return fmt.Sprintf("JITIntImmediate(%d)", n)
		}
	}
	unboxedReject()
	return ""
}

// Lane calls use the same registered scalar ABI targets as boxed lowering.
func (g *unboxedRenderer) intCall(target string, args []unboxedValue) unboxedValue {
	g.laneCalls++
	var operands []string
	for _, a := range args {
		operands = append(operands, unboxedOperand(a))
	}
	g.temp++
	name := fmt.Sprintf("v%d", g.temp)
	fmt.Fprintf(&g.body, "%s := ctx.emitIntLaneCall(GoFuncAddr(%s),[]JITValueDesc{%s},ctx.activeLaneMask())\n", name, target, strings.Join(operands, ","))
	return unboxedValue{expr: name}
}

func (g *unboxedRenderer) emitBinOp(v *ssa.BinOp, a, b unboxedValue) unboxedValue {
	if a.uniform != nil && b.uniform != nil {
		c := foldSSAConstant(v.Type(), v.Op, a.uniform, b.uniform).value
		if c == nil {
			unboxedReject()
		}
		return unboxedValue{uniform: c}
	}
	if g.storageMode {
		return g.storageBinary(v, a, b)
	}
	if !types.Identical(v.X.Type(), types.Typ[types.Int64]) || !types.Identical(v.Y.Type(), types.Typ[types.Int64]) {
		unboxedReject()
	}
	op := v.Op
	switch op {
	case token.QUO, token.REM:
		// Integer division can panic. Only issue a group of calls when the
		// divisor is known to be nonzero for every row.
		g.nonzero |= b.argBit
		rhs := unboxedOperand(b)
		fmt.Fprintf(&g.body, "if %s.Loc!=LocImm || %s.Imm.Int()==0 {panic(jitVectorUnsupported{})}\n", rhs, rhs)
		target := "JITIntRem"
		if op == token.QUO {
			target = "JITIntDiv"
		}
		return g.intCall(target, []unboxedValue{a, b})
	case token.LSS:
		op = token.GTR
		a, b = b, a
	case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.GTR, token.EQL:
	default:
		unboxedReject()
	}
	g.temp++
	name := fmt.Sprintf("v%d", g.temp)
	fmt.Fprintf(&g.body, "%s := ctx.EmitIntValue(%s,%s,%s)\n", name, g.intAluEnum(op), unboxedOperand(a), unboxedOperand(b))
	return unboxedValue{expr: name}
}

// A receiver-dependent branch runs in the generated emitter, never in the
// row loop. Explore only bounded, immutable choices at generator build time.
type vectorBranch string

func storageVectorEmitter(fn *ssa.Function, receiver string) string {
	reject := "return ctx.EmitGetterLanes(scm.GoFuncAddr((*" + receiver + ").GetValue),unsafe.Pointer(s),idx,s.JITValueType())\n"
	var render func([]bool) string
	render = func(path []bool) (code string) {
		defer func() {
			switch r := recover().(type) {
			case nil:
			case unboxedUnsupported:
				code = reject
			case vectorBranch:
				if len(path) >= 4 {
					code = reject
					return
				}
				yes, no := render(append(path, true)), render(append(path, false))
				if yes == no {
					code = yes
					return
				}
				code = fmt.Sprintf("if %s {\n%s}\n%s", r, yes, no)
			default:
				panic(r)
			}
		}()
		if len(fn.Params) != 2 || fn.Pkg == nil {
			return reject
		}
		g := unboxedRenderer{codeGen: &codeGen{storageMode: true}, budget: 256, pkg: fn.Pkg.Pkg, choices: path}
		rowField := batchRowField(fn)
		// A uniform branch can bypass a loop completely. Only schedule masks
		// when the chosen path actually reaches the loop.
		out := func() (value unboxedValue) {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(unboxedUnsupported); !ok || rowField == "" || !slices.ContainsFunc(fn.Blocks, isLoopHeader) {
						panic(r)
					}
					g = unboxedRenderer{codeGen: &codeGen{storageMode: true}, budget: 256, pkg: fn.Pkg.Pkg, choices: path}
					value = g.maskedCall(fn)
				}
			}()
			return g.call(fn, []unboxedValue{{field: "s"}, {expr: "idx"}})
		}()
		if !out.boxed || out.expr == "" {
			return reject
		}
		if rowField != "" {
			return "batch:=ctx.BeginBatch(idx,uint64(" + rowField + "))\n" + g.body.String() + "return batch.Result(" + out.expr + ")\n"
		}
		if g.temp != 0 {
			return reject
		}
		return g.body.String() + "return " + out.expr + "\n"
	}
	return "if idx.Lanes!=0 {\n" + render(nil) + "}\n"
}

func (f *unboxedFrame) EmitFieldAddr(v *ssa.FieldAddr) {
	base := f.read(v.X)
	if !f.storageMode || base.field == "" {
		unboxedReject()
	}
	st, ok := v.X.Type().Underlying().(*types.Pointer)
	if !ok {
		unboxedReject()
	}
	t, ok := st.Elem().Underlying().(*types.Struct)
	if ok && strings.Contains(t.Tag(v.Field), `jit:"atomic-hint"`) && t.Field(v.Field).Type().String() == "sync/atomic.Int64" {
		f.values[v] = unboxedValue{field: base.field + "." + t.Field(v.Field).Name(), hint: true}
		return
	}
	if !ok || !strings.Contains(t.Tag(v.Field), `jit:"immutable-after-finish"`) {
		unboxedReject()
	}
	f.values[v] = unboxedValue{field: base.field + "." + t.Field(v.Field).Name()}
}

func (f *unboxedFrame) EmitConvert(v *ssa.Convert) {
	if f.stringInputs && types.Identical(v.X.Type(), types.Typ[types.Int]) && types.Identical(v.Type(), types.Typ[types.Int64]) && targetSizes.Sizeof(v.X.Type()) == 8 {
		f.values[v] = f.read(v.X)
		return
	}
	if f.storageMode && integerType(v.X.Type()) && types.Identical(v.Type(), types.Typ[types.Uint32]) {
		f.values[v] = f.narrow32(f.read(v.X))
		return
	}
	if !f.storageMode || !integerType(v.X.Type()) || !integerType(v.Type()) || targetSizes.Sizeof(v.Type()) != 8 {
		unboxedReject()
	}
	f.values[v] = f.read(v.X)
}

func (g *unboxedRenderer) narrow32(a unboxedValue) unboxedValue {
	return unboxedValue{expr: g.tempExpr("batch.Op(scm.JITIntAnd," + storageOperand(a) + ",scm.JITIntImmediate(4294967295))")}
}
func integerType(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func (g *unboxedRenderer) tempExpr(expr string) string {
	g.temp++
	name := fmt.Sprintf("v%d", g.temp)
	fmt.Fprintf(&g.body, "%s := %s\n", name, expr)
	return name
}
func storageOperand(v unboxedValue) string {
	if v.field != "" && !v.boxed {
		return "scm.JITIntImmediate(int64(" + v.field + "))"
	}
	if v.uniform != nil {
		return "scm." + unboxedOperand(v)
	}
	return unboxedOperand(v)
}
func (g *unboxedRenderer) storageBinary(v *ssa.BinOp, a, b unboxedValue) unboxedValue {
	u32 := types.Identical(v.X.Type(), types.Typ[types.Uint32])
	if !integerType(v.X.Type()) || !integerType(v.Y.Type()) || (!u32 && targetSizes.Sizeof(v.X.Type()) != 8) {
		unboxedReject()
	}
	var op string
	switch v.Op {
	case token.GTR, token.LSS:
		if u32 && a.field != "" && b.uniform != nil && b.uniform.Value != nil {
			return unboxedValue{field: a.field + v.Op.String() + b.uniform.Value.ExactString()}
		}
		if !u32 && v.X.Type().Underlying().(*types.Basic).Info()&types.IsUnsigned != 0 {
			unboxedReject()
		}
		if v.Op == token.LSS {
			a, b = b, a
		}
		op = "scm.JITIntGreater"
	case token.ADD, token.SUB, token.MUL, token.OR, token.AND, token.XOR, token.EQL:
		op = g.intAluEnum(v.Op)
	case token.QUO, token.REM, token.SHL, token.SHR:
		if v.X.Type().Underlying().(*types.Basic).Info()&types.IsUnsigned == 0 {
			unboxedReject()
		}
		op = map[token.Token]string{token.QUO: "scm.JITUintQuo", token.REM: "scm.JITUintRem", token.SHL: "scm.JITUintShl", token.SHR: "scm.JITUintShr"}[v.Op]
	default:
		unboxedReject()
	}
	val := unboxedValue{expr: g.tempExpr(fmt.Sprintf("batch.Op(%s,%s,%s)", op, storageOperand(a), storageOperand(b)))}
	if u32 && types.Identical(v.Type(), types.Typ[types.Uint32]) {
		return g.narrow32(val)
	}
	return val
}

// A row domain is required before replacing Go bounds-checked indexing
// with native gathers. Only finished immutable receivers may provide one.
func batchRowField(fn *ssa.Function) string {
	p, ok := fn.Params[0].Type().Underlying().(*types.Pointer)
	if !ok {
		return ""
	}
	t, ok := p.Elem().Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	for i := 0; i < t.NumFields(); i++ {
		if strings.Contains(t.Tag(i), `jitrows:"true"`) && strings.Contains(t.Tag(i), `jit:"immutable-after-finish"`) && integerType(t.Field(i).Type()) {
			return "s." + t.Field(i).Name()
		}
	}
	return ""
}

func isLoopHeader(b *ssa.BasicBlock) bool {
	for _, p := range b.Preds {
		if b.Dominates(p) {
			return true
		}
	}
	return false
}

// The SSA graph already contains the loop and all join operands. Schedule
// the acyclic edges in reverse postorder at generator time. Backedges to the same
// header carry lanes that did not exit, while exit phis accumulate
// completed lanes. No graph, worklist or per-row dispatch at query time.
func (g *unboxedRenderer) maskedCall(fn *ssa.Function) unboxedValue {
	if len(fn.Blocks) > 32 || len(fn.FreeVars) != 0 || functionHasJITGenAnnotation(fn, "jitgen:noinline") {
		unboxedReject()
	}
	g.leaves = repeatedBatchLeaves(fn)
	f := unboxedFrame{unboxedRenderer: g, masked: true, values: map[ssa.Value]unboxedValue{fn.Params[0]: {field: "s"}, fn.Params[1]: {expr: "idx"}}}
	var order []*ssa.BasicBlock
	seen := map[*ssa.BasicBlock]bool{}
	var header, latch *ssa.BasicBlock
	latches := map[*ssa.BasicBlock]bool{}
	var visit func(*ssa.BasicBlock)
	visit = func(b *ssa.BasicBlock) {
		if seen[b] {
			return
		}
		seen[b] = true
		for _, s := range b.Succs {
			if s.Dominates(b) {
				if (header != nil && header != s) || len(b.Succs) != 1 {
					unboxedReject()
				}
				header = s
				latches[b] = true
				continue
			}
			visit(s)
		}
		order = append(order, b)
	}
	visit(fn.Blocks[0])
	slices.Reverse(order)
	if header == nil || header == fn.Blocks[0] {
		unboxedReject()
	}
	positions := map[*ssa.BasicBlock]int{}
	for i, b := range order {
		positions[b] = i
		if latches[b] {
			latch = b
		}
	}
	for _, b := range order {
		for _, s := range b.Succs {
			if !latches[b] && positions[s] <= positions[b] {
				unboxedReject()
			}
		}
		// A path that already exited must not be re-executed on a backedge.
		if positions[b] >= positions[header] && positions[b] <= positions[latch] && !b.Dominates(latch) && !header.Dominates(b) {
			unboxedReject()
		}
	}
	var result unboxedValue
	masks := map[*ssa.BasicBlock]string{fn.Blocks[0]: "scm.JITIntImmediate(-1)"}
	emit := func(format string, args ...any) { fmt.Fprintf(&g.body, format+"\n", args...) }
	var init strings.Builder
	slotForJoin := func() string {
		g.temp++
		name := fmt.Sprintf("v%d", g.temp)
		fmt.Fprintf(&init, "%s:=batch.Slot(scm.JITIntImmediate(0))\n", name)
		return name
	}
	emit("loop:=ctx.ReserveLabel()")
	for _, b := range order {
		mask := masks[b]
		if mask == "" {
			continue
		}
		if b == header {
			emit("ctx.MarkLabel(loop)")
		}
		if b == header || (positions[b] > positions[header] && positions[b] <= positions[latch]) {
			// Snapshot and consume the current iteration's incoming mask.
			slot := mask
			mask = g.tempExpr("batch.Slot(" + slot + ")")
			emit("batch.Clear(%s)", slot)
		}
		emit("batch.Active(%s)", mask)
		f.successor = 0
		f.condition = ""
		f.returned = false
		for _, ins := range b.Instrs {
			g.budget--
			if g.budget < 0 {
				unboxedReject()
			}
			emitSSAInstruction(&f, ins)
		}
		if f.returned {
			if result.boxed || positions[b] <= positions[latch] {
				unboxedReject()
			}
			result = f.result
			continue
		}
		for i, s := range b.Succs {
			edge := mask
			if f.condition != "" {
				cond := f.condition
				if i == 1 {
					cond = g.tempExpr("batch.Op(scm.JITIntXor," + cond + ",scm.JITIntImmediate(-1))")
				}
				edge = g.tempExpr("batch.Op(scm.JITIntAnd," + mask + "," + cond + ")")
			} else if i != f.successor {
				continue
			}
			if masks[s] == "" {
				masks[s] = slotForJoin()
			}
			if latches[b] && s != header {
				unboxedReject()
			}
			emit("batch.Join(%s,%s)", masks[s], edge)
			pred := slices.Index(s.Preds, b)
			var stores []string
			for _, ins := range s.Instrs {
				phi, ok := ins.(*ssa.Phi)
				if !ok {
					break
				}
				if !integerType(phi.Type()) {
					unboxedReject()
				}
				if _, ok := f.values[phi]; !ok {
					f.values[phi] = unboxedValue{expr: slotForJoin()}
				}
				v := phi.Edges[pred]
				src := storageOperand(f.read(v))
				if p, ok := v.(*ssa.Phi); ok && p.Block() == s {
					src = g.tempExpr("batch.Slot(" + src + ")")
				}
				stores = append(stores, fmt.Sprintf("batch.Merge(%s,%s,%s)", f.values[phi].expr, src, edge))
			}
			for _, line := range stores {
				emit("%s", line)
			}
			if b == latch {
				emit("batch.Any(%s,loop)", masks[header])
			}
		}
	}
	code := g.body.String()
	g.body.Reset()
	// Each generated temporary represents a value operation or a join
	// slot. Charge one traversal, including the surrounding setup and exit.
	fmt.Fprintf(&g.body, "ctx.ReserveVectorLoop(%d)\n", g.temp+g.leafWork)
	g.body.WriteString(g.leafDefs.String())
	g.body.WriteString(init.String())
	g.body.WriteString(code)
	return result
}
