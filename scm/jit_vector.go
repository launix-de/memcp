// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

type jitVectorUnsupported struct{}

// Borrow the inputs for the duration of a call-free expression. LocUnboxed
// allows a scalar subtree to stay scalar even when its parent consumes SIMD.
func (t *TypeDescriptor) emitUnboxed(ctx *JITContext, source []Scmer, args []JITValueDesc) JITValueDesc {
	if t == nil || !t.jitUnboxed || t.JITEmit == nil {
		panic(jitVectorUnsupported{})
	}
	return t.JITEmit(ctx, source, args, JITValueDesc{Loc: LocUnboxed})
}

// A vector argument implies an unboxed result. The caller can also request
// this representation for an entirely scalar subtree of a larger expression.
func jitUnboxedOperands(args []JITValueDesc, result JITValueDesc) bool {
	unboxed := result.Loc == LocUnboxed
	var lanes uint8
	for i := range args {
		if w := args[i].Lanes; w != 0 {
			if lanes != 0 && lanes != w {
				panic(jitVectorUnsupported{})
			}
			lanes = w
			unboxed = true
		}
	}
	if !unboxed {
		return false
	}
	if result.Loc != LocUnboxed && result.Loc != LocAny {
		panic(jitVectorUnsupported{})
	}
	for i := range args {
		a := &args[i]
		if a.Type != tagInt || (a.Loc != LocImm && a.Loc != LocReg && a.Loc != LocVector) || (a.Loc == LocVector) != (a.Lanes != 0) {
			panic(jitVectorUnsupported{})
		}
	}
	return true
}

func jitIntImmediate(n int64) JITValueDesc {
	return JITValueDesc{Type: tagInt, Loc: LocImm, Imm: NewInt(n)}
}

// Width is local to this operation. Constants are folded before the first
// broadcast and a scalar register is read without consuming its owner.
func (ctx *JITContext) emitIntValue(op JITIntOp, a, b JITValueDesc) JITValueDesc {
	if a.Type != tagInt || b.Type != tagInt {
		panic(jitVectorUnsupported{})
	}
	if op == JITIntAdd || op == JITIntMul {
		identity := int64(0)
		if op == JITIntMul {
			identity = 1
		}
		if a.Loc == LocImm && a.Imm.Int() == identity {
			return b
		}
		if b.Loc == LocImm && b.Imm.Int() == identity {
			return a
		}
	}
	if a.Loc == LocImm && b.Loc == LocImm {
		x, y := a.Imm.Int(), b.Imm.Int()
		switch op {
		case JITIntAdd:
			return jitIntImmediate(x + y)
		case JITIntSub:
			return jitIntImmediate(x - y)
		case JITIntMul:
			return jitIntImmediate(x * y)
		case JITIntAnd:
			return jitIntImmediate(x & y)
		case JITIntOr:
			return jitIntImmediate(x | y)
		case JITIntXor:
			return jitIntImmediate(x ^ y)
		case JITIntGreater:
			return JITValueDesc{Type: tagBool, Loc: LocImm, Imm: NewBool(x > y)}
		case JITIntEqual:
			return JITValueDesc{Type: tagBool, Loc: LocImm, Imm: NewBool(x == y)}
		default:
			panic(jitVectorUnsupported{})
		}
	}
	typ := uint8(tagInt)
	if op == JITIntGreater || op == JITIntEqual {
		typ = tagBool
	}
	if a.Lanes != 0 || b.Lanes != 0 {
		return ctx.emitVectorBinary(op, typ, a, b)
	}
	if ctx.FreeRegs&^ctx.ProtectedRegs == 0 {
		panic(jitVectorUnsupported{})
	}
	r := ctx.AllocReg()
	if a.Loc == LocImm {
		ctx.EmitMovRegImm64(r, uint64(a.Imm.Int()))
	} else {
		ctx.EmitMovRegReg(r, a.Reg)
	}
	if typ == tagBool {
		right := b.Reg
		if b.Loc == LocImm {
			right = ctx.ScratchReg
			ctx.EmitMovRegImm64(right, uint64(b.Imm.Int()))
		}
		ctx.EmitCmpInt64(r, right)
		cc := CondEqual
		if op == JITIntGreater {
			cc = CondSignedGreater
		}
		ctx.EmitSetcc(r, cc)
	} else {
		ctx.EmitIntBinary(op, 64, r, &b)
	}
	return JITValueDesc{Loc: LocReg, Type: typ, Reg: r, NoHeapPointer: true}
}

// JITVectorColumn describes consecutive integer payloads with a uniform
// physical offset. Owners must retain immutable words for the scan's lifetime.
type JITVectorColumn struct {
	Words  []uint64
	Offset int64
}
type jitVectorKernel func(start, end uintptr, columns *JITVectorColumn, mask *uint64)
type JITVectorFilter struct {
	kernel  jitVectorKernel
	columns []JITVectorColumn
	rows    int
	lanes   int
}

// Filter fills exactly the complete vector prefix. The caller handles the tail.
func (f *JITVectorFilter) Filter(start uint32, mask []uint64) int {
	n := len(mask) / f.lanes * f.lanes
	if n == 0 {
		return 0
	}
	if int(start) > f.rows-n {
		panic("vector read outside column")
	}
	f.kernel(uintptr(start)*8, (uintptr(start)+uintptr(n))*8, &f.columns[0], &mask[0])
	return n
}
