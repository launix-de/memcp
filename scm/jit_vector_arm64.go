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
func (jitNativeVector) broadcast(c *JITContext, r uint8) {
	emitARM64(c, 0x4e080c80|uint32(r)) // DUP Vd.2D,X4
}
func (jitNativeVector) binary(c *JITContext, op JITIntOp, d, a, b uint8) {
	if op == JITUintShr || op == JITUintShl {
		// USHL consults only the low byte. Clear lanes whose full count is >=64.
		emitARM64(c, 0x6f7a0410|uint32(b)<<5)
		emitARM64(c, 0x4ee09a10)
		if op == JITUintShr {
			emitARM64(c, 0x6ee0b800|uint32(b)<<5)
			b = 0
		}
		emitARM64(c, 0x6ee04400|uint32(b)<<16|uint32(a)<<5|uint32(d))
		emitARM64(c, 0x4e301c00|uint32(d)<<5|uint32(d))
		return
	}

	if op == JITIntMul {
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
	opcode := [...]uint32{JITIntAdd: 0x4ee08400, JITIntSub: 0x6ee08400, JITIntAnd: 0x4e201c00, JITIntOr: 0x4ea01c00, JITIntXor: 0x6e201c00, JITIntGreater: 0x4ee03400, JITIntEqual: 0x6ee08c00}
	emitARM64(c, opcode[op]|uint32(b)<<16|uint32(a)<<5|uint32(d))
}

func (jitNativeVector) storeTemp(c *JITContext, r uint8) { emitARM64(c, 0x3d800080|uint32(r)) }
func (jitNativeVector) gather(c *JITContext, d, index uint8) {
	// NEON has no gather. X16 and X17 are intra-procedure scratch registers.
	emitARM64(c, 0x4e083c10|uint32(index)<<5)
	emitARM64(c, 0x4e183c11|uint32(index)<<5)
	emitARM64(c, 0xf8707890)
	emitARM64(c, 0xf8717891)
	emitARM64(c, 0x4e081e00|uint32(d))
	emitARM64(c, 0x4e181e20|uint32(d))
}

// Preserve the kernel's LR. X15 is private to the local leaf.
func (jitNativeVector) callLocal(c *JITContext, entry int) {
	emitARM64(c, 0x1000004f) // ADR X15, .+8
	c.EmitJmpToPos(int32(entry))
}
func (jitNativeVector) returnLocal(c *JITContext) { emitARM64(c, 0xd65f01e0) } // RET X15
