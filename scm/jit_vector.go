// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

type jitVectorOp uint8

const (
	jitVectorAdd jitVectorOp = iota
	jitVectorMul
	jitVectorSub
	jitVectorAnd
	jitVectorOr
	jitVectorXor
	jitVectorGreater
	jitVectorEqual
)

type jitVectorEmitter func(*jitVectorContext, []jitVectorValue) jitVectorValue
type jitVectorUnsupported struct{}

func jitUnsupportedVector(*jitVectorContext, []jitVectorValue) jitVectorValue {
	panic(jitVectorUnsupported{})
}

// All declarations expose the same emission contract, including those for
// which jitgen could not lower a particular control flow or operation.
func (t *TypeDescriptor) JITEmitVector(c *jitVectorContext, args []jitVectorValue) jitVectorValue {
	if t == nil || t.jitEmitVector == nil {
		return jitUnsupportedVector(c, args)
	}
	for _, arg := range args {
		if arg.tag != tagInt {
			panic(jitVectorUnsupported{})
		}
	}
	return t.jitEmitVector(c, args)
}

// A uniform tag is compiler metadata. A uniform payload stays scalar until a
// lane operation requires a broadcast.
type jitVectorValue struct {
	tag     uint8
	reg     uint8
	uniform bool
	value   int64
}

// The backend owns register encodings and lane width. No SIMD value can
// survive a call into Go. A rejected specialization discards the whole leaf.
type jitVectorBackend interface {
	broadcast(*JITContext, uint8, int64)
	binary(*JITContext, jitVectorOp, uint8, uint8, uint8)
}
type jitVectorContext struct {
	*JITContext
	backend jitVectorBackend
	next    uint8
}

func (c *jitVectorContext) alloc() uint8 {
	// Reserve v0 for masks and keep live values in the caller-saved low bank.
	if c.next >= 7 {
		panic(jitVectorUnsupported{})
	}
	c.next++
	return c.next
}
func (c *jitVectorContext) integer(n int64) jitVectorValue {
	return jitVectorValue{tag: tagInt, uniform: true, value: n}
}
func (c *jitVectorContext) register(x jitVectorValue) uint8 {
	if !x.uniform {
		return x.reg
	}
	r := c.alloc()
	c.backend.broadcast(c.JITContext, r, x.value)
	return r
}
func (c *jitVectorContext) binary(op jitVectorOp, a, b jitVectorValue) jitVectorValue {
	if a.tag != tagInt || b.tag != tagInt {
		panic(jitVectorUnsupported{})
	}
	if op == jitVectorAdd || op == jitVectorMul {
		identity := int64(0)
		if op == jitVectorMul {
			identity = 1
		}
		if a.uniform && a.value == identity {
			return b
		}
		if b.uniform && b.value == identity {
			return a
		}
	}
	dst := jitVectorValue{tag: tagInt, reg: c.alloc()}
	if op == jitVectorGreater || op == jitVectorEqual {
		dst.tag = tagBool
	}
	c.backend.binary(c.JITContext, op, dst.reg, c.register(a), c.register(b))
	return dst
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
