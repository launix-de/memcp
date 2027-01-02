// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "unsafe"

type jitVectorUnsupported struct{}

// Borrow inputs for the duration of an unboxed expression. LocUnboxed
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
	return true
}
func jitRequireRawStrings(args []JITValueDesc) {
	for _, a := range args {
		if a.Type != tagString || (a.Loc != LocImm && a.Loc != LocLanePairs) {
			panic(jitVectorUnsupported{})
		}
	}
}
func jitRequireInts(args []JITValueDesc) {
	for i := range args {
		a := &args[i]
		if a.Type != tagInt || (a.Loc != LocImm && a.Loc != LocReg && a.Loc != LocVector && a.Loc != LocVectorStack) || (a.Loc == LocVector || a.Loc == LocVectorStack) != (a.Lanes != 0) {
			panic(jitVectorUnsupported{})
		}
	}
}

func JITIntImmediate(n int64) JITValueDesc {
	return JITValueDesc{Type: tagInt, Loc: LocImm, Imm: NewInt(n)}
}

// Width is local to this operation. Constants are folded before the first
// broadcast and a scalar register is read without consuming its owner.
func (ctx *JITContext) EmitIntValue(op JITIntOp, a, b JITValueDesc) JITValueDesc {
	if a.Type != tagInt || b.Type != tagInt {
		panic(jitVectorUnsupported{})
	}
	if a.Loc == LocSeries || b.Loc == LocSeries {
		return seriesOp(op, a, b)
	}
	if op == JITUintShl || op == JITUintShr {
		if b.Loc != LocImm {
			panic(jitVectorUnsupported{})
		}
		n := uint64(b.Imm.Int())
		if n == 0 {
			return a
		}
		if n >= 64 {
			return JITIntImmediate(0)
		}
		if a.Loc != LocImm {
			panic(jitVectorUnsupported{})
		}
		if op == JITUintShl {
			return JITIntImmediate(a.Imm.Int() << n)
		}
		return JITIntImmediate(int64(uint64(a.Imm.Int()) >> n))
	}
	if op == JITUintQuo || op == JITUintRem {
		if a.Loc != LocImm || b.Loc != LocImm || b.Imm.Int() == 0 {
			panic(jitVectorUnsupported{})
		}
		x, y := uint64(a.Imm.Int()), uint64(b.Imm.Int())
		if op == JITUintQuo {
			return JITIntImmediate(int64(x / y))
		}
		return JITIntImmediate(int64(x % y))
	}
	if op == JITIntOr && b.Loc == LocImm && b.Imm.Int() == 0 {
		return a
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
			return JITIntImmediate(x + y)
		case JITIntSub:
			return JITIntImmediate(x - y)
		case JITIntMul:
			return JITIntImmediate(x * y)
		case JITIntAnd:
			return JITIntImmediate(x & y)
		case JITIntOr:
			return JITIntImmediate(x | y)
		case JITIntXor:
			return JITIntImmediate(x ^ y)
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

// A bound source owns the data referenced by its generated loads. The same
// JITEmit receives scalar record IDs or a series of adjacent IDs.
type JITVectorColumn interface {
	JITEmit(*JITContext, JITValueDesc, JITValueDesc) JITValueDesc
}

// Unsupported vector emission is caught only at the whole-loop boundary.
func JITVectorUnsupported() JITValueDesc { panic(jitVectorUnsupported{}) }

// Delay the load until its value is consumed. In particular Go shifts can
// discard a word without materializing it. The owner retains the slice.
func (ctx *JITContext) VectorLoadUint64(data []uint64, index JITValueDesc) JITValueDesc {
	if index.Loc != LocSeries || index.Imm.Int() != 1 || index.MemPtr >= uintptr(len(data)) {
		panic(jitVectorUnsupported{})
	}
	data = data[index.MemPtr:]
	ctx.vectorLimit = min(ctx.vectorLimit, len(data))
	if len(data) < int(index.Lanes) {
		panic(jitVectorUnsupported{})
	}
	return JITValueDesc{Loc: LocVectorMem, Type: tagInt, Reg: index.Reg, Lanes: index.Lanes, MemPtr: uintptr(unsafe.Pointer(&data[0]))}
}

// Fold integer index operations while the descriptors still prove an affine
// series. Bounds on both coefficients exclude wrap for all uint32 row IDs.
func seriesOp(op JITIntOp, x, y JITValueDesc) JITValueDesc {
	const max = uint64(1<<32 - 1)
	if x.Loc == LocImm && (op == JITIntMul || op == JITIntAdd) {
		x, y = y, x
	}
	if x.Loc != LocSeries || y.Loc != LocImm || uint64(y.Imm.Int()) > max {
		panic(jitVectorUnsupported{})
	}
	step, base, k := uint64(x.Imm.Int()), uint64(x.MemPtr), uint64(y.Imm.Int())
	switch op {
	case JITIntAdd:
		base += k
	case JITIntMul:
		step *= k
		base *= k
	case JITUintQuo, JITUintRem:
		if k == 0 || step%k != 0 {
			panic(jitVectorUnsupported{})
		}
		if op == JITUintRem {
			return JITIntImmediate(int64(base % k))
		}
		step /= k
		base /= k
	default:
		panic(jitVectorUnsupported{})
	}
	if step > max || base > max {
		panic(jitVectorUnsupported{})
	}
	if step == 0 {
		return JITIntImmediate(int64(base))
	}
	x.Imm = NewInt(int64(step))
	x.MemPtr = uintptr(base)
	return x
}

type jitVectorKernel func(start, end uintptr, columns unsafe.Pointer, output *uint64)
type JITVectorFilter jitVectorLoop

type jitVectorLoop struct {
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
	f.kernel(uintptr(start)*8, (uintptr(start)+uintptr(n))*8, unsafe.Pointer(&f.columns[0]), &mask[0])
	return n
}

// JITVectorFold describes the integer recurrence promised by a declaration.
// Only SUM admits a nil accumulator. COUNT consumes a row without an operand.
type JITVectorFold uint8

const (
	JITFoldNone JITVectorFold = iota
	JITFoldAdd
	JITFoldSum
	JITFoldCount
)

// JITVectorReducer belongs to one shard cursor. Its output comprises at most
// two vectors, the partial sums and the accepted counts. Neither is per row.
type JITVectorReducer struct {
	loop     *jitVectorLoop
	fold     JITVectorFold
	filtered bool
	output   [8]uint64
}

func (r *JITVectorReducer) Reduce(acc Scmer, start uint32, rows int) (Scmer, int, int) {
	if !acc.IsInt() && !(acc.IsNil() && r.fold == JITFoldSum) {
		return acc, 0, 0
	}
	f := r.loop
	n := rows / f.lanes * f.lanes
	if n == 0 || int(start) > f.rows-n {
		return acc, 0, 0
	}
	f.kernel(uintptr(start)*8, (uintptr(start)+uintptr(n))*8, unsafe.Pointer(&f.columns[0]), &r.output[0])
	accepted := n
	if r.filtered {
		accepted = 0
		for _, c := range r.output[f.lanes : 2*f.lanes] {
			accepted += int(c)
		}
	}
	if accepted == 0 {
		return acc, n, 0
	}
	var total int64
	if acc.IsInt() {
		total = acc.Int()
	}
	if r.fold == JITFoldCount {
		total += int64(accepted)
	} else {
		for _, v := range r.output[:f.lanes] {
			total += int64(v)
		}
	}
	return NewInt(total), n, accepted
}

// JITVectorInputType requires a proven uniform, non-null representation.
func JITVectorInputType(tag uint8) bool {
	return tag == tagInt || tag == tagString || tag == tagCString || tag == tagBString || tag == tagConcat
}

// The predicate result is consumed directly as a filter mask. Nullable
// booleans cannot be collapsed this way in nested value expressions.
func jitLanePredicate(d *Declaration) bool {
	t := d.Type
	return t.Const && !t.HasSideEffects && !d.IsSpecialForm && !d.RetainsCallArgs && d.Fn != nil &&
		t.JITEmit != nil && t.Return != nil && t.Return.Kind == "bool" && len(t.Params) > 0 && t.Params[0] != nil && t.Params[0].Kind == "string"
}
