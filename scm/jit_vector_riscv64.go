//go:build goexperiment.jit

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "golang.org/x/sys/cpu"

type jitNativeVector struct{}

// RVV 1.0 guarantees at least 128 bits. Set VL explicitly even when VLEN
// is larger. Comparisons write v0, then materialize all-ones/zero mask lanes.
func jitVectorLanes() int {
	if cpu.RISCV64.HasV {
		return 2
	}
	return 0
}
func (jitNativeVector) begin(c *JITContext)          { emitRISCV64(c, 0xcd817057) } // vsetivli zero,2,e64,m1,ta,ma
func (jitNativeVector) end(*JITContext)              {}
func (jitNativeVector) load(c *JITContext, r uint8)  { emitRISCV64(c, 0x02077007|uint32(r)<<7) } // vle64.v (a4)
func (jitNativeVector) store(c *JITContext, r uint8) { emitRISCV64(c, 0x0206f027|uint32(r)<<7) } // vse64.v (a3)
func (jitNativeVector) broadcast(c *JITContext, r uint8, n int64) {
	c.EmitMovRegImm64(GoABIIntRegs[4], uint64(n))
	emitRISCV64(c, 0x5e074057|uint32(r)<<7)
}
func (jitNativeVector) binary(c *JITContext, op jitVectorOp, d, a, b uint8) {
	opcode := [...]uint32{jitVectorMul: 0x96002057, jitVectorAdd: 0x02000057, jitVectorSub: 0x0a000057, jitVectorAnd: 0x26000057, jitVectorOr: 0x2a000057, jitVectorXor: 0x2e000057, jitVectorGreater: 0x6e000057, jitVectorEqual: 0x62000057}
	if op == jitVectorGreater {
		a, b = b, a
	}
	ins := opcode[op] | uint32(a)<<20 | uint32(b)<<15
	dest := uint32(d) << 7
	if op == jitVectorGreater || op == jitVectorEqual {
		emitRISCV64(c, ins)
		emitRISCV64(c, 0x5e003057|dest)               // vmv.v.i vd,0
		emitRISCV64(c, 0x5c0fb057|uint32(d)<<20|dest) // vmerge.vim vd,vd,-1,v0
		return
	}
	emitRISCV64(c, ins|dest)
}
