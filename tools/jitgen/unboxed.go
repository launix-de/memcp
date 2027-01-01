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
	uniform   *ssa.Const
	expr      string
	directory bool
	address   bool
	boxed     bool
	boolean   bool
}

type unboxedUnsupported struct{}

type unboxedRenderer struct {
	*codeGen
	body   strings.Builder
	arity  int
	budget int
	temp   int
	pkg    *types.Package
}

func unboxedReject() { panic(unboxedUnsupported{}) }

// Render a straight-line specialization inside the ordinary declaration
// emitter. Operand descriptors decide the width independently at every op.
func (cg *codeGen) unboxedSpecialization(fn *ssa.Function) string {
	if !fn.Signature.Variadic() || len(fn.Params) != 1 || fn.Signature.Results().Len() != 1 || fn.Pkg == nil {
		return ""
	}
	pkg := fn.Pkg.Pkg
	scmer := pkg.Scope().Lookup("Scmer")
	if scmer == nil || !types.Identical(fn.Signature.Results().At(0).Type(), scmer.Type()) ||
		!types.Identical(fn.Params[0].Type(), types.NewSlice(scmer.Type())) {
		return ""
	}
	var b strings.Builder
	var variants []string
	cases := map[string][]string{}
	// Bound virtual argument unrolling just like scalar helper inlining.
	for arity := 1; arity <= 4; arity++ {
		g := unboxedRenderer{codeGen: cg, arity: arity, budget: 256, pkg: pkg}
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
		return ""
	}
	return "if jitUnboxedOperands(args,result) {\n switch len(args) {\n" + b.String() + "}\n panic(jitVectorUnsupported{})\n}\n"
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
	c := f.read(v.Cond).uniform
	// Divergent branches need an active-lane mask. Never execute both arms.
	if c == nil || c.Value == nil || c.Value.Kind() != constant.Bool {
		unboxedReject()
	}
	if !constant.BoolVal(c.Value) {
		f.successor = 1
	}
}

func (f *unboxedFrame) EmitIndexAddr(v *ssa.IndexAddr) {
	index := f.read(v.Index).uniform
	if !f.read(v.X).directory || index == nil || index.Value == nil {
		unboxedReject()
	}
	n, ok := constant.Int64Val(index.Value)
	if !ok || n < 0 || n >= int64(f.arity) {
		unboxedReject()
	}
	f.values[v] = unboxedValue{expr: fmt.Sprintf("args[%d]", n), address: true}
}

func (f *unboxedFrame) EmitUnOp(v *ssa.UnOp) {
	a := f.read(v.X)
	if v.Op == token.MUL && a.address {
		a.address = false
		a.boxed = true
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
	fn := v.Call.StaticCallee()
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg != g.pkg || fn.Signature.Results().Len() != 1 {
		unboxedReject()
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
	return g.call(fn, args)
}

func (g *unboxedRenderer) emitBinOp(v *ssa.BinOp, a, b unboxedValue) unboxedValue {
	if a.uniform != nil && b.uniform != nil {
		c := foldSSAConstant(v.Type(), v.Op, a.uniform, b.uniform).value
		if c == nil {
			unboxedReject()
		}
		return unboxedValue{uniform: c}
	}
	if !types.Identical(v.X.Type(), types.Typ[types.Int64]) || !types.Identical(v.Y.Type(), types.Typ[types.Int64]) {
		unboxedReject()
	}
	operand := func(x unboxedValue) string {
		if x.expr != "" && !x.boxed && !x.address {
			return x.expr
		}
		if x.uniform != nil && x.uniform.Value != nil {
			if n, ok := constant.Int64Val(x.uniform.Value); ok {
				return fmt.Sprintf("jitIntImmediate(%d)", n)
			}
		}
		unboxedReject()
		return ""
	}
	op := v.Op
	switch op {
	case token.LSS:
		op = token.GTR
		a, b = b, a
	case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.GTR, token.EQL:
	default:
		unboxedReject()
	}
	g.temp++
	name := fmt.Sprintf("v%d", g.temp)
	fmt.Fprintf(&g.body, "%s := ctx.emitIntValue(%s,%s,%s)\n", name, g.intAluEnum(op), operand(a), operand(b))
	return unboxedValue{expr: name}
}
