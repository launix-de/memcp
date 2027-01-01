//go:build goexperiment.jit

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "golang.org/x/sys/cpu"

type jitNativeVector struct{}

// Advanced SIMD, two signed 64-bit lanes. X3 is output, X4 is scratch.
func jitVectorLanes() int {
	if cpu.ARM64.HasASIMD {
		return 2
	}
	return 0
}
func (jitNativeVector) begin(*JITContext)            {}
func (jitNativeVector) end(*JITContext)              {}
func (jitNativeVector) load(c *JITContext, r uint8)  { emitARM64(c, 0x3dc00080|uint32(r)) }
func (jitNativeVector) store(c *JITContext, r uint8) { emitARM64(c, 0x3d800060|uint32(r)) }
func (jitNativeVector) broadcast(c *JITContext, r uint8, n int64) {
	c.EmitMovRegImm64(GoABIIntRegs[4], uint64(n))
	emitARM64(c, 0x4e080c80|uint32(r)) // DUP Vd.2D,X4
}
func (jitNativeVector) binary(c *JITContext, op jitVectorOp, d, a, b uint8) {

	if op == jitVectorMul {
		// Sum cross products in the upper half, then add low*low.
		x, y, z := uint32(a), uint32(b), uint32(d)
		emitARM64(c, 0x4ea00800|x<<5)         // REV64
		emitARM64(c, 0x4ea09c00|y<<16|z)      // MUL
		emitARM64(c, 0x4ea0bc00|z<<16|z<<5|z) // ADDP
		emitARM64(c, 0x2ea13800|z<<5|z)       // SHLL
		emitARM64(c, 0x4e801800|x<<5|y<<16)   // UZP1
		emitARM64(c, 0x6e004010)              // EXT V16,V0,V0,#8
		emitARM64(c, 0x2eb08000|z)            // UMLAL
		return
	}
	opcode := [...]uint32{jitVectorAdd: 0x4ee08400, jitVectorSub: 0x6ee08400, jitVectorAnd: 0x4e201c00, jitVectorOr: 0x4ea01c00, jitVectorXor: 0x6e201c00, jitVectorGreater: 0x4ee03400, jitVectorEqual: 0x6ee08c00}
	emitARM64(c, opcode[op]|uint32(b)<<16|uint32(a)<<5|uint32(d))
}
