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
func (jitNativeVector) broadcast(c *JITContext, r uint8) {
	emitRISCV64(c, 0x5e074057|uint32(r)<<7)
}
func (jitNativeVector) binary(c *JITContext, op JITIntOp, d, a, b uint8) {
	if op == JITUintShr || op == JITUintShl {
		opcode := uint32(0xa2000057)
		if op == JITUintShl {
			opcode = 0x96000057
		}
		emitRISCV64(c, opcode|uint32(a)<<20|uint32(b)<<15|uint32(d)<<7)
		// RVV masks counts modulo 64. Go yields zero for a shift of 64 or more.
		emitRISCV64(c, 0xa2033057|uint32(b)<<20)
		emitRISCV64(c, 0x66003057)
		emitRISCV64(c, 0x5c003057|uint32(d)<<20|uint32(d)<<7)
		return
	}
	opcode := [...]uint32{JITIntMul: 0x96002057, JITIntAdd: 0x02000057, JITIntSub: 0x0a000057, JITIntAnd: 0x26000057, JITIntOr: 0x2a000057, JITIntXor: 0x2e000057, JITIntGreater: 0x6e000057, JITIntEqual: 0x62000057}
	if op == JITIntGreater {
		a, b = b, a
	}
	ins := opcode[op] | uint32(a)<<20 | uint32(b)<<15
	dest := uint32(d) << 7
	if op == JITIntGreater || op == JITIntEqual {
		emitRISCV64(c, ins)
		emitRISCV64(c, 0x5e003057|dest)               // vmv.v.i vd,0
		emitRISCV64(c, 0x5c0fb057|uint32(d)<<20|dest) // vmerge.vim vd,vd,-1,v0
		return
	}
	emitRISCV64(c, ins|dest)
}

func (jitNativeVector) storeTemp(c *JITContext, r uint8) { emitRISCV64(c, 0x02077027|uint32(r)<<7) }
func (jitNativeVector) gather(c *JITContext, d, index uint8) {
	emitRISCV64(c, 0x9601b057|uint32(index)<<20) // vsll.vi v0,index,3
	emitRISCV64(c, 0x06077007|uint32(d)<<7)      // vluxei64.v vd,(a4),v0
}

// Use the alternate link register t0, leaving the kernel's ra untouched.
func (jitNativeVector) callLocal(c *JITContext, entry int) {
	disp := int64(entry - c.Offset())
	high := (disp + 0x800) >> 12
	emitRISCV64(c, uint32(high)<<12|0x297)                        // AUIPC t0,high
	emitRISCV64(c, riscvI(0x67, 0, 5, 5, int32(disp-(high<<12)))) // JALR t0,t0,low
}
func (jitNativeVector) returnLocal(c *JITContext) { emitRISCV64(c, 0x00028067) } // JR t0
