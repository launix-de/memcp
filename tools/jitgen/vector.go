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
// space. Only lane-dependent instructions produce code in the JIT emitter.
// This runs in jitgen, never in the query compiler.
type vectorValue struct {
	uniform   *ssa.Const
	expr      string
	directory bool
	address   bool
	boxed     bool
	boolean   bool
}

type vectorUnsupported struct{}

type vectorRenderer struct {
	body   strings.Builder
	arity  int
	budget int
	temp   int
	pkg    *types.Package
}

func vectorReject() { panic(vectorUnsupported{}) }

// An unavailable specialization is still callable. All unsupported shapes
// share the same panic emitter instead of duplicating its body per builtin.
func generateVectorClosure(fn *ssa.Function) string {
	if !fn.Signature.Variadic() || len(fn.Params) != 1 || fn.Signature.Results().Len() != 1 || fn.Pkg == nil {
		return "jitUnsupportedVector"
	}
	pkg := fn.Pkg.Pkg
	scmer := pkg.Scope().Lookup("Scmer")
	if scmer == nil || !types.Identical(fn.Signature.Results().At(0).Type(), scmer.Type()) ||
		!types.Identical(fn.Params[0].Type(), types.NewSlice(scmer.Type())) {
		return "jitUnsupportedVector"
	}
	var b strings.Builder
	var variants []string
	cases := map[string][]string{}
	// Bound virtual argument unrolling just like scalar helper inlining.
	for arity := 1; arity <= 4; arity++ {
		g := vectorRenderer{arity: arity, budget: 256, pkg: pkg}
		code := g.render(fn)
		if code == "" {
			continue
		}
		if _, exists := cases[code]; !exists {
			variants = append(variants, code)
		}
		cases[code] = append(cases[code], fmt.Sprint(arity))
	}
	for _, code := range variants {
		fmt.Fprintf(&b, "case %s:\n%s\n", strings.Join(cases[code], ","), code)
	}
	if b.Len() == 0 {
		return "jitUnsupportedVector"
	}
	return "func(ctx *jitVectorContext, args []jitVectorValue) jitVectorValue {\n" + generatedBanner + "\nswitch len(args) {\n" + b.String() + "}\nreturn jitUnsupportedVector(ctx,args)\n}"
}

func (g *vectorRenderer) render(fn *ssa.Function) (result string) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(vectorUnsupported); !ok {
				panic(r)
			}
			result = ""
		}
	}()
	out := g.call(fn, []vectorValue{{directory: true}})
	if !out.boxed || out.expr == "" || g.temp == 0 {
		vectorReject()
	}
	fmt.Fprintf(&g.body, "return %s", out.expr)
	return g.body.String()
}

type vectorFrame struct {
	*vectorRenderer
	values    map[ssa.Value]vectorValue
	successor int
	result    vectorValue
	returned  bool
}

func (f *vectorFrame) read(v ssa.Value) vectorValue {
	if c, ok := v.(*ssa.Const); ok {
		return vectorValue{uniform: c}
	}
	val, ok := f.values[v]
	if !ok {
		vectorReject()
	}
	return val
}

func (g *vectorRenderer) call(fn *ssa.Function, args []vectorValue) vectorValue {
	if functionHasJITGenAnnotation(fn, "jitgen:noinline") || len(fn.Blocks) == 0 || len(args) != len(fn.Params) || len(fn.FreeVars) != 0 {
		vectorReject()
	}
	values := map[ssa.Value]vectorValue{}
	for i, arg := range args {
		values[fn.Params[i]] = arg
	}
	frame := vectorFrame{vectorRenderer: g, values: values}
	var prev *ssa.BasicBlock
	block := fn.Blocks[0]
	for {
		// Read every loop-carried operand before replacing any phi result.
		var incoming []vectorValue
		for _, ins := range block.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}
			pred := slices.Index(block.Preds, prev)
			if pred < 0 {
				vectorReject()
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
				vectorReject()
			}
			emitSSAInstruction(&frame, ins)
		}
		if frame.returned {
			return frame.result
		}
		if frame.successor >= len(block.Succs) {
			vectorReject()
		}
		prev, block = block, block.Succs[frame.successor]
	}
}

func (*vectorFrame) emitOther(ssa.Instruction)  { vectorReject() }
func (*vectorFrame) EmitPhi(*ssa.Phi)           {} // resolved in parallel on block entry
func (*vectorFrame) EmitJump(*ssa.Jump)         {}
func (f *vectorFrame) EmitReturn(v *ssa.Return) { f.result = f.read(v.Results[0]); f.returned = true }

func (f *vectorFrame) EmitIf(v *ssa.If) {
	c := f.read(v.Cond).uniform
	// Divergent branches need an active-lane mask. Never execute both arms.
	if c == nil || c.Value == nil || c.Value.Kind() != constant.Bool {
		vectorReject()
	}
	if !constant.BoolVal(c.Value) {
		f.successor = 1
	}
}

func (f *vectorFrame) EmitIndexAddr(v *ssa.IndexAddr) {
	index := f.read(v.Index).uniform
	if !f.read(v.X).directory || index == nil || index.Value == nil {
		vectorReject()
	}
	n, ok := constant.Int64Val(index.Value)
	if !ok || n < 0 || n >= int64(f.arity) {
		vectorReject()
	}
	f.values[v] = vectorValue{expr: fmt.Sprintf("args[%d]", n), address: true}
}

func (f *vectorFrame) EmitUnOp(v *ssa.UnOp) {
	a := f.read(v.X)
	if v.Op == token.MUL && a.address {
		a.address = false
		a.boxed = true
		f.values[v] = a
	} else if a.uniform != nil && v.Op == token.NOT {
		f.values[v] = vectorValue{uniform: foldSSAConstant(v.Type(), v.Op, a.uniform, nil).value}
	} else {
		vectorReject()
	}
}

func (f *vectorFrame) EmitCall(v *ssa.Call) {
	operands := make([]vectorValue, len(v.Call.Args))
	for i, a := range v.Call.Args {
		operands[i] = f.read(a)
	}
	f.values[v] = f.emitCall(v, operands)
}

func (f *vectorFrame) EmitBinOp(v *ssa.BinOp) {
	f.values[v] = f.emitBinOp(v, f.read(v.X), f.read(v.Y))
}

func (g *vectorRenderer) emitCall(v *ssa.Call, args []vectorValue) vectorValue {
	scalar := func(c constant.Value) vectorValue { return vectorValue{uniform: ssa.NewConst(c, v.Type())} }
	if builtin, ok := v.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "len" && args[0].directory {
		return scalar(constant.MakeInt64(int64(g.arity)))
	}
	fn := v.Call.StaticCallee()
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg != g.pkg || fn.Signature.Results().Len() != 1 {
		vectorReject()
	}
	if len(args) == 1 {
		a := args[0]
		if a.boxed && fn.Signature.Recv() != nil && types.Identical(fn.Signature.Recv().Type(), g.pkg.Scope().Lookup("Scmer").Type()) {
			switch fn.Name() {
			case "IsNil", "IsFloat":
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
					vectorReject()
				}
				return scalar(info.Val())
			case "Int":
				if a.boolean {
					vectorReject()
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
	return g.call(fn, args)
}

func (g *vectorRenderer) emitBinOp(v *ssa.BinOp, a, b vectorValue) vectorValue {
	if a.uniform != nil && b.uniform != nil {
		c := foldSSAConstant(v.Type(), v.Op, a.uniform, b.uniform).value
		if c == nil {
			vectorReject()
		}
		return vectorValue{uniform: c}
	}
	if !types.Identical(v.X.Type(), types.Typ[types.Int64]) || !types.Identical(v.Y.Type(), types.Typ[types.Int64]) {
		vectorReject()
	}
	operand := func(x vectorValue) string {
		if x.expr != "" && !x.boxed && !x.address {
			return x.expr
		}
		if x.uniform != nil && x.uniform.Value != nil {
			if n, ok := constant.Int64Val(x.uniform.Value); ok {
				return fmt.Sprintf("ctx.integer(%d)", n)
			}
		}
		vectorReject()
		return ""
	}
	op := ""
	switch v.Op {
	case token.MUL:
		op = "Mul"
	case token.ADD:
		op = "Add"
	case token.SUB:
		op = "Sub"
	case token.AND:
		op = "And"
	case token.OR:
		op = "Or"
	case token.XOR:
		op = "Xor"
	case token.LSS:
		op = "Greater"
		a, b = b, a
	case token.GTR:
		op = "Greater"
	case token.EQL:
		op = "Equal"
	default:
		vectorReject()
	}
	g.temp++
	name := fmt.Sprintf("v%d", g.temp)
	fmt.Fprintf(&g.body, "%s := ctx.binary(jitVector%s,%s,%s)\n", name, op, operand(a), operand(b))
	return vectorValue{expr: name}
}
