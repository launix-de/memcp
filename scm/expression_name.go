/*
Copyright (C) 2025-2026  MemCP Contributors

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

import "io"
import "fmt"
import "bytes"
import "strconv"
import "strings"

// These operations expose language metadata, independent of SQL or storage.
func initExpressionMetadata() {
	Declare(&Globalenv, &Declaration{Name: "procedure?", Fn: func(a ...Scmer) Scmer {
		return NewBool(scmerCallable(a[0]))
	}, Type: &TypeDescriptor{Kind: "func", Description: "reports resolved procedure kind (native function, closure, Scheme procedure or JIT entry); checks neither arity nor purity, invokes nothing and performs no symbol lookup; keyed-callable data and promises are not procedures",
		Params: []*TypeDescriptor{{Kind: "any", Label: "value"}}, Return: &TypeDescriptor{Kind: "bool"}, Const: true,
		JITInlineCost: 18,
		JITEmit: func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
			declaration := declarations["procedure?"]
			if !jitGeneratedEmitterInline(ctx, declaration, args) {
				ctx.Coverage.NativeCalls++
				return jitEmitGeneratedCallBoundary(ctx, declaration, sourceArgs, args, result)
			}
			/* DO NEVER MANUALLY EDIT THIS SECTION. RUN make jitgen TO UPDATE */
			for i := range args {
				ctx.StabilizeDescForControlFlow(&args[i])
			}
			d0 := args[0]
			d0.ID = 0
			ctx.EnsureDesc(&d0)
			d1 := d0
			_ = d1
			ctx.StabilizeDescForControlFlow(&d1)
			inlineHome2 := d1
			inlineHome2.ID = 0
			lbl0 := ctx.ReserveLabel()
			bbpos_1_0 := int32(-1)
			_ = bbpos_1_0
			lbl1 := ctx.ReserveLabel()
			_ = lbl1
			bbpos_1_1 := int32(-1)
			_ = bbpos_1_1
			lbl2 := ctx.ReserveLabel()
			_ = lbl2
			bbpos_1_2 := int32(-1)
			_ = bbpos_1_2
			lbl3 := ctx.ReserveLabel()
			_ = lbl3
			bbpos_1_3 := int32(-1)
			_ = bbpos_1_3
			lbl4 := ctx.ReserveLabel()
			_ = lbl4
			bbpos_1_4 := int32(-1)
			_ = bbpos_1_4
			lbl5 := ctx.ReserveLabel()
			_ = lbl5
			bbpos_1_5 := int32(-1)
			_ = bbpos_1_5
			lbl6 := ctx.ReserveLabel()
			_ = lbl6
			bbpos_1_6 := int32(-1)
			_ = bbpos_1_6
			lbl7 := ctx.ReserveLabel()
			_ = lbl7
			bbpos_1_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl1)
			ctx.ResolveFixups()
			d1 = inlineHome2
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			d3 := d1
			d3.ID = 0
			d4 := ctx.EmitGetTagDesc(&d3, JITValueDesc{Loc: LocAny})
			ctx.StabilizeDescForControlFlow(&d4)
			inlineHome5 := d4
			inlineHome5.ID = 0
			ctx.ReclaimUntrackedRegs()
			ctx.EnsureDesc(&d4)
			var d6 JITValueDesc
			if d4.Loc == LocImm {
				d6 = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(d4.Imm.Int()) == uint64(0x8))}
			} else {
				r0 := ctx.AllocRegExcept(d4.Reg)
				ctx.EmitCmpRegImm32(d4.Reg, 8)
				d6 = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: r0, Condition: CondEqual}
				ctx.BindReg(r0, &d6)
			}
			ctx.ReclaimUntrackedRegs()
			d7 := d6
			ctx.SyncDesc(&d7)
			if d7.Loc != LocImm && d7.Loc != LocFlags {
				panic("jit: fused If condition is neither LocImm nor LocFlags")
			}
			lbl8 := ctx.ReserveLabel()
			lbl9 := ctx.ReserveLabel()
			if d7.Loc == LocImm {
				if d7.Imm.Bool() {
					ctx.MarkLabel(lbl8)
					ctx.EmitJmp(lbl2)
				} else {
					ctx.MarkLabel(lbl9)
					ctx.EmitJmp(lbl3)
				}
			} else {
				ctx.EmitJump(d7.Condition, lbl8)
				ctx.EmitJmp(lbl9)
				ctx.FreeDesc(&d6)
				ctx.MarkLabel(lbl8)
				ctx.EmitJmp(lbl2)
				ctx.MarkLabel(lbl9)
				ctx.EmitJmp(lbl3)
			}
			bbpos_1_2 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl3)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			ctx.EnsureDesc(&d4)
			resultTarget8 := false
			_ = resultTarget8
			var d9 JITValueDesc
			if d4.Loc == LocImm {
				d9 = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(d4.Imm.Int()) == uint64(0x9))}
			} else {
				r1 := ctx.AllocRegExcept(d4.Reg)
				ctx.EmitCmpRegImm32(d4.Reg, 9)
				d9 = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: r1, Condition: CondEqual}
				ctx.BindReg(r1, &d9)
			}
			ctx.ReclaimUntrackedRegs()
			d10 := d9
			ctx.SyncDesc(&d10)
			if d10.Loc != LocImm && d10.Loc != LocFlags {
				panic("jit: fused If condition is neither LocImm nor LocFlags")
			}
			lbl10 := ctx.ReserveLabel()
			lbl11 := ctx.ReserveLabel()
			if d10.Loc == LocImm {
				if d10.Imm.Bool() {
					ctx.MarkLabel(lbl10)
					ctx.EmitJmp(lbl2)
				} else {
					ctx.MarkLabel(lbl11)
					ctx.EmitJmp(lbl4)
				}
			} else {
				ctx.EmitJump(d10.Condition, lbl10)
				ctx.EmitJmp(lbl11)
				ctx.FreeDesc(&d9)
				ctx.MarkLabel(lbl10)
				ctx.EmitJmp(lbl2)
				ctx.MarkLabel(lbl11)
				ctx.EmitJmp(lbl4)
			}
			bbpos_1_3 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl4)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			ctx.EnsureDesc(&d4)
			var d11 JITValueDesc
			if d4.Loc == LocImm {
				d11 = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(d4.Imm.Int()) == uint64(0x15))}
			} else {
				r2 := ctx.AllocRegExcept(d4.Reg)
				ctx.EmitCmpRegImm32(d4.Reg, 21)
				d11 = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: r2, Condition: CondEqual}
				ctx.BindReg(r2, &d11)
			}
			ctx.ReclaimUntrackedRegs()
			d12 := d11
			ctx.SyncDesc(&d12)
			if d12.Loc != LocImm && d12.Loc != LocFlags {
				panic("jit: fused If condition is neither LocImm nor LocFlags")
			}
			lbl12 := ctx.ReserveLabel()
			lbl13 := ctx.ReserveLabel()
			if d12.Loc == LocImm {
				if d12.Imm.Bool() {
					ctx.MarkLabel(lbl12)
					ctx.EmitJmp(lbl2)
				} else {
					ctx.MarkLabel(lbl13)
					ctx.EmitJmp(lbl5)
				}
			} else {
				ctx.EmitJump(d12.Condition, lbl12)
				ctx.EmitJmp(lbl13)
				ctx.FreeDesc(&d11)
				ctx.MarkLabel(lbl12)
				ctx.EmitJmp(lbl2)
				ctx.MarkLabel(lbl13)
				ctx.EmitJmp(lbl5)
			}
			bbpos_1_4 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl5)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			ctx.EnsureDesc(&d4)
			var d13 JITValueDesc
			if d4.Loc == LocImm {
				d13 = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(d4.Imm.Int()) == uint64(0xa))}
			} else {
				r3 := ctx.AllocRegExcept(d4.Reg)
				ctx.EmitCmpRegImm32(d4.Reg, 10)
				d13 = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: r3, Condition: CondEqual}
				ctx.BindReg(r3, &d13)
			}
			ctx.ReclaimUntrackedRegs()
			d14 := d13
			ctx.SyncDesc(&d14)
			if d14.Loc != LocImm && d14.Loc != LocFlags {
				panic("jit: fused If condition is neither LocImm nor LocFlags")
			}
			lbl14 := ctx.ReserveLabel()
			lbl15 := ctx.ReserveLabel()
			if d14.Loc == LocImm {
				if d14.Imm.Bool() {
					ctx.MarkLabel(lbl14)
					ctx.EmitJmp(lbl2)
				} else {
					ctx.MarkLabel(lbl15)
					ctx.EmitJmp(lbl6)
				}
			} else {
				ctx.EmitJump(d14.Condition, lbl14)
				ctx.EmitJmp(lbl15)
				ctx.FreeDesc(&d13)
				ctx.MarkLabel(lbl14)
				ctx.EmitJmp(lbl2)
				ctx.MarkLabel(lbl15)
				ctx.EmitJmp(lbl6)
			}
			bbpos_1_5 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl6)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			ctx.EnsureDesc(&d4)
			var d15 JITValueDesc
			if d4.Loc == LocImm {
				d15 = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(d4.Imm.Int()) == uint64(0xb))}
			} else {
				r4 := ctx.AllocRegExcept(d4.Reg)
				ctx.EmitCmpRegImm32(d4.Reg, 11)
				d15 = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: r4, Condition: CondEqual}
				ctx.BindReg(r4, &d15)
			}
			ctx.ReclaimUntrackedRegs()
			d16 := d15
			ctx.SyncDesc(&d16)
			if d16.Loc != LocImm && d16.Loc != LocFlags {
				panic("jit: fused If condition is neither LocImm nor LocFlags")
			}
			lbl16 := ctx.ReserveLabel()
			lbl17 := ctx.ReserveLabel()
			if d16.Loc == LocImm {
				if d16.Imm.Bool() {
					ctx.MarkLabel(lbl16)
					ctx.EmitJmp(lbl2)
				} else {
					ctx.MarkLabel(lbl17)
					ctx.EmitJmp(lbl7)
				}
			} else {
				ctx.EmitJump(d16.Condition, lbl16)
				ctx.EmitJmp(lbl17)
				ctx.FreeDesc(&d15)
				ctx.MarkLabel(lbl16)
				ctx.EmitJmp(lbl2)
				ctx.MarkLabel(lbl17)
				ctx.EmitJmp(lbl7)
			}
			bbpos_1_6 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl7)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			r5 := ctx.AllocReg()
			d17 := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(false)}
			_ = d17
			ctx.EnsureDesc(&d17)
			if d17.Loc == LocRegPair {
				panic("jit: scalar inline return has LocRegPair")
			} else {
				ctx.EmitMovToReg(r5, d17)
			}
			ctx.EmitJmp(lbl0)
			bbpos_1_1 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
			ctx.MarkLabel(lbl2)
			ctx.ResolveFixups()
			d1 = inlineHome2
			d4 = inlineHome5
			ctx.ReclaimUntrackedRegs()
			ctx.ReclaimUntrackedRegs()
			d18 := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(true)}
			_ = d18
			ctx.EnsureDesc(&d18)
			if d18.Loc == LocRegPair {
				panic("jit: scalar inline return has LocRegPair")
			} else {
				ctx.EmitMovToReg(r5, d18)
			}
			ctx.EmitJmp(lbl0)
			ctx.MarkLabel(lbl0)
			d19 := JITValueDesc{Loc: LocReg, Reg: r5}
			ctx.BindReg(r5, &d19)
			ctx.BindReg(r5, &d19)
			ctx.FreeDesc(&d0)
			ctx.SyncDesc(&d19)
			if ctx.hasBooleanFlags(d19) {
				return d19
			}
			if result.Loc == LocAny {
				result = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
				ctx.BindReg(result.Reg, &result)
				ctx.BindReg(result.Reg2, &result)
			}
			if d19.Loc == LocImm {
				ctx.EmitMakeBool(result, d19)
			} else {
				ctx.EmitMakeBool(result, d19)
				ctx.FreeReg(d19.Reg)
			}
			result.Type = tagBool
			return result
			return result
		},
	}})
	Declare(&Globalenv, &Declaration{Name: "expression_syntax", Fn: func(a ...Scmer) Scmer {
		return ExpressionSyntax(a[0])
	}, Type: &TypeDescriptor{Kind: "func", Description: "exposes source-independent AST data with named special forms",
		Params: []*TypeDescriptor{{Kind: "any", Label: "expression"}}, Return: &TypeDescriptor{Kind: "any"}, Const: true,
		JITEmit: jitEmitExpressionMetadataCall("expression_syntax"),
	},
	})
	Declare(&Globalenv, &Declaration{Name: "expression_referenced_bindings", Fn: func(a ...Scmer) Scmer {
		return ExpressionReferencedBindings(a[0], a[1])
	}, Type: &TypeDescriptor{Kind: "func", Description: "filters candidate lexical bindings in order; delayed syntax, explicit outer evaluation, unknown callees or conditional publication conservatively retain all candidates",
		Params: []*TypeDescriptor{{Kind: "any", Label: "expression"}, {Kind: "list", Label: "binding_symbols"}},
		Return: &TypeDescriptor{Kind: "list"}, Const: true,
		JITEmit: jitEmitExpressionMetadataCall("expression_referenced_bindings"),
	},
	})
	Declare(&Globalenv, &Declaration{Name: "expression_equal?", Fn: func(a ...Scmer) Scmer {
		return NewBool(astStructuralEqual(a[0], a[1]))
	}, Type: &TypeDescriptor{Kind: "func", Description: "compares expression data without scalar truth or numeric coercion",
		Params: []*TypeDescriptor{{Kind: "any", Label: "left"}, {Kind: "any", Label: "right"}},
		Return: &TypeDescriptor{Kind: "bool"}, Const: true,
		JITEmit: jitEmitExpressionMetadataCall("expression_equal?"),
	},
	})
	Declare(&Globalenv, &Declaration{Name: "expression_name", Fn: func(a ...Scmer) Scmer {
		names := make([]string, len(a[2].Slice()))
		for i, name := range a[2].Slice() {
			names[i] = name.String()
		}
		return NewString(ExpressionName(a[0], names, a[1].Slice()))
	}, Type: &TypeDescriptor{Kind: "func", Description: "encodes an expression with explicit names for its positional parameters",
		Params:  []*TypeDescriptor{{Kind: "any", Label: "expression"}, {Kind: "list", Label: "parameters"}, {Kind: "list", Label: "names"}},
		Return:  &TypeDescriptor{Kind: "string"},
		JITEmit: jitEmitExpressionMetadataCall("expression_name"),
	},
	})
	Declare(&Globalenv, &Declaration{Name: "expression_foldable?", Fn: func(a ...Scmer) Scmer {
		declaration := DeclarationForValue(a[0])
		return NewBool(declaration != nil && declaration.IsFoldable())
	}, Type: &TypeDescriptor{Kind: "func", Description: "reports whether a callable declares foldable evaluation",
		Params: []*TypeDescriptor{{Kind: "any", Label: "callable"}}, Return: &TypeDescriptor{Kind: "bool"},
		JITEmit: jitEmitExpressionMetadataCall("expression_foldable?"),
	},
	})
	Declare(&Globalenv, &Declaration{Name: "expression_call_depth", Fn: func(a ...Scmer) Scmer {
		limit := ToInt(a[2])
		if limit <= 0 {
			panic("expression_call_depth needs a positive limit")
		}
		return NewInt(int64(expressionCallDepth(a[0], asSlice(a[1], "expression_call_depth"), limit)))
	}, Type: &TypeDescriptor{Kind: "func", Description: "maximum nesting of selected callable heads in expression lists, capped at limit; quoted data and opaque procedures are not traversed",
		Params: []*TypeDescriptor{{Kind: "any", Label: "expression", NoEscape: true}, {Kind: "list", Label: "heads", NoEscape: true}, {Kind: "int", Label: "limit"}},
		Return: &TypeDescriptor{Kind: "int"}, Const: true,
		JITEmit: jitEmitExpressionMetadataCall("expression_call_depth"),
	},
	})
}

// This is a conservative syntactic depth: lambda boundaries may introduce a
// new execution scope, but only quoted data and opaque values are skipped.
// Callers own the selected heads and any stronger scope-specific analysis.
func expressionCallDepth(expr Scmer, heads []Scmer, limit int) int {
	expr = expr.WithoutSourceInfo()
	if !expr.IsSlice() || len(heads) == 0 {
		return 0
	}
	items := expr.Slice()
	if len(items) == 0 {
		return 0
	}
	head := items[0].WithoutSourceInfo()
	matched := 0
	if !head.IsSlice() {
		head = ExpressionSyntax(head)
		if len(items) == 2 && head.IsSymbol() && head.String() == "quote" {
			return 0
		}
		for _, candidate := range heads {
			if Equal(head, candidate.WithoutSourceInfo()) {
				matched = 1
				break
			}
		}
	}
	if matched >= limit {
		return limit
	}
	maximum := 0
	for _, child := range items {
		depth := expressionCallDepth(child, heads, limit-matched)
		if depth > maximum {
			maximum = depth
		}
		if matched+maximum >= limit {
			return limit
		}
	}
	return matched + maximum
}

// ExpressionReferencedBindings reuses the compiler's lexical owners once for
// the candidate list, preserving candidate order and duplicate occurrences.
// Ordinary opaque callables retain their own captures; delayed syntax,
// explicit outer evaluation, unknown callees or conditional publication retain
// the enclosing environment.
func ExpressionReferencedBindings(expression, candidates Scmer) Scmer {
	candidates = candidates.WithoutSourceInfo()
	if !candidates.IsSlice() {
		panic("expression_referenced_bindings requires a list of binding symbols")
	}
	bindings := make([]Scmer, len(candidates.Slice()))
	for i, candidate := range candidates.Slice() {
		candidate = candidate.WithoutSourceInfo()
		if !candidate.IsSymbol() {
			panic("expression_referenced_bindings requires binding symbols")
		}
		bindings[i] = candidate
	}
	if len(bindings) == 0 || jitExpressionConsumesRuntimeEnv(expression) ||
		jitLexicalBindingsNeedRuntime(NewSlice(nil), expression) {
		return NewSlice(bindings)
	}
	free := make(map[Symbol]bool)
	for _, name := range jitLambdaFreeSymbols(NewSlice(nil), expression) {
		free[name] = true
	}
	result := make([]Scmer, 0, len(bindings))
	for _, candidate := range bindings {
		if free[candidate.Symbol()] {
			result = append(result, candidate)
		}
	}
	return NewSlice(result)
}

// Expression metadata traverses arbitrary trees and runtime declarations.
// Keep those operations behind a native call instead of inlining their
// recursive implementation into each compiled consumer.
func jitEmitExpressionMetadataCall(name string) func(*JITContext, []Scmer, []JITValueDesc, JITValueDesc) JITValueDesc {
	return func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
		ctx.Coverage.NativeCalls++
		return jitEmitGeneratedCallBoundary(ctx, declarations[name], sourceArgs, args, result)
	}
}

// ExpressionSyntax normalizes reader-resolved special forms for data-oriented
// language tooling. Ordinary callable values retain their lexical identity.
func ExpressionSyntax(expr Scmer) Scmer {
	expr = expr.WithoutSourceInfo()
	if expr.GetTag() == tagSpecialForm || expr.GetTag() == tagFunc {
		if declaration := DeclarationForValue(expr); declaration != nil && declaration.IsSpecialForm {
			return NewSymbol(declaration.Name)
		}
	}
	if !expr.IsSlice() {
		return expr
	}
	items := expr.Slice()
	var result []Scmer
	for i, item := range items {
		normalized := ExpressionSyntax(item)
		if normalized != item && result == nil {
			result = append([]Scmer(nil), items...)
		}
		if result != nil {
			result[i] = normalized
		}
	}
	if result == nil {
		return expr
	}
	return NewSlice(result)
}

// WriteExpressionName prints a compact textual encoding of a Scheme AST to w.
// Unknowns print as "?".
// - Unknown symbols (not a global function and not one of the provided column names) => "?".
// - Lambdas (Proc) retain their process-local identity.
// - Go builtins (func(...Scmer) Scmer) => function name if found in Globalenv, else "?".
// For filters, pass the condition Proc.Body as v and the filter columns as context.
// For sort expressions, pass the string column name or the Proc.Body with its params as context.
// columnSymbols must be the Proc.Params list when encoding a lambda body. If present:
// - Any symbol equal to a param prints as the corresponding column name by index.
// - Any NthLocalVar(i) prints as columns[i] (when i < len(columns)); otherwise "?".
func WriteExpressionName(v Scmer, w io.Writer, columns []string, columnSymbols []Scmer) {
	cols := make(map[string]bool, len(columns))
	for _, c := range columns {
		cols[strings.ToLower(c)] = true
	}
	// Build symbol->index from Proc.Params to map lambda params to actual columns
	symIndex := make(map[string]int, len(columnSymbols))
	for i, s := range columnSymbols {
		if s.IsSymbol() {
			symIndex[strings.ToLower(s.String())] = i
			continue
		}
		if sym, ok := s.Any().(Symbol); ok {
			symIndex[strings.ToLower(string(sym))] = i
		}
	}

	var enc func(Scmer)
	writeSymbolOrColumn := func(s string) {
		sLower := strings.ToLower(s)
		// Prefer mapping lambda param -> column name
		if idx, ok := symIndex[sLower]; ok {
			if idx >= 0 && idx < len(columns) {
				io.WriteString(w, columns[idx])
				return
			}
			io.WriteString(w, "?")
			return
		}
		// Otherwise, if it looks like a global function/operator, print symbol
		if Globalenv.FindRead(Symbol(s)) != nil {
			io.WriteString(w, s)
			return
		}
		// Unknown
		io.WriteString(w, "?")
	}

	var numBuf [64]byte // stack-allocated buffer for number formatting
	enc = func(node Scmer) {
		switch {
		case node.IsNil():
			io.WriteString(w, "nil")
		case node.IsBool():
			if node.Bool() {
				io.WriteString(w, "true")
			} else {
				io.WriteString(w, "false")
			}
		case node.IsInt():
			b := strconv.AppendInt(numBuf[:0], node.Int(), 10)
			w.Write(b)
		case node.IsFloat():
			b := strconv.AppendFloat(numBuf[:0], node.Float(), 'g', -1, 64)
			w.Write(b)
		case node.IsRegex():
			// Optimized constant-pattern operations carry their immutable regex
			// operand directly. Different patterns must remain different index
			// expressions, including after the operation is serialized/restored.
			io.WriteString(w, "#regex(")
			io.WriteString(w, strconv.Quote(node.Regex().String()))
			io.WriteString(w, ")")
		case node.IsString():
			s, _ := node.AppendString(nil) // zero-alloc for tagString
			io.WriteString(w, "\"")
			io.WriteString(w, s)
			io.WriteString(w, "\"")
		case node.IsSymbol():
			s, _ := node.AppendString(nil) // zero-alloc for tagSymbol
			writeSymbolOrColumn(s)
		case node.IsSlice():
			slice := node.Slice()
			if len(slice) > 0 {
				if slice[0].SymbolEquals("outer") {
					io.WriteString(w, "?")
					return
				}
				// Normalize !list optimizer form back to (list ...) for stable canonical names.
				// (!list NthLocalVar(start) count expr...) encodes (list expr...) but the
				// storage slot (items[1]) varies per call site, so two identical lists would
				// get different canonical names. Strip items[1] and items[2] and use "list".
				if slice[0].SymbolEquals("!list") && len(slice) >= 3 {
					count := int(ToInt(slice[2]))
					if count == len(slice)-3 {
						io.WriteString(w, "(list")
						for _, item := range slice[3:] {
							io.WriteString(w, " ")
							enc(item)
						}
						io.WriteString(w, ")")
						return
					}
				}
			}
			io.WriteString(w, "(")
			for i, item := range slice {
				if i > 0 {
					io.WriteString(w, " ")
				}
				enc(item)
			}
			io.WriteString(w, ")")
		default:
			// Prefer tag-based decoding for special cases.
			if node.IsProc() {
				// Use pointer address to produce a unique stable name per lambda within
				// the session. Prevents YEAR, MONTH, DAY, etc. from colliding on the
				// same canonical index name.
				io.WriteString(w, fmt.Sprintf("%p", node.Proc()))
				return
			}
			if node.IsNthLocalVar() {
				i := int(node.NthLocalVar())
				if i >= 0 && i < len(columns) {
					io.WriteString(w, columns[i])
				} else {
					io.WriteString(w, "?")
				}
				return
			}
			// Native function: try to resolve declaration if present.
			if def := DeclarationForValue(node); def != nil {
				io.WriteString(w, def.Name)
				return
			}
			// Fallback unknown
			io.WriteString(w, "?")
		}
	}

	enc(v)
}

// helper that returns encoded string
func ExpressionName(v Scmer, columns []string, columnSymbols []Scmer) string {
	var b bytes.Buffer
	WriteExpressionName(v, &b, columns, columnSymbols)
	return b.String()
}
