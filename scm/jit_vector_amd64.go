//go:build goexperiment.jit

// Copyright (C) 2027 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "golang.org/x/sys/cpu"

type jitNativeVector struct{}

// AVX2, four signed 64-bit lanes. Use YMM1..7 for values and YMM0 for scratch.
// The fourth ABI word (DI) is the output and the fifth (SI) is scratch.
func jitVectorLanes() int {
	if cpu.X86.HasAVX2 {
		return 4
	}
	return 0
}
func (jitNativeVector) begin(*JITContext)            {}
func (jitNativeVector) end(c *JITContext)            { c.emitBytes(0xc5, 0xf8, 0x77) } // VZEROUPPER
func (jitNativeVector) load(c *JITContext, r uint8)  { c.emitBytes(0xc5, 0xfe, 0x6f, r<<3|6) }
func (jitNativeVector) store(c *JITContext, r uint8) { c.emitBytes(0xc5, 0xfe, 0x7f, r<<3|7) }
func (jitNativeVector) broadcast(c *JITContext, r uint8) {
	c.emitBytes(0xc4, 0xe1, 0xf9, 0x6e, 0xc6|r<<3)   // VMOVQ
	c.emitBytes(0xc4, 0xe2, 0x7d, 0x59, 0xc0|r<<3|r) // VPBROADCASTQ
}
func (jitNativeVector) binary(c *JITContext, op JITIntOp, d, a, b uint8) {
	if op == JITUintShr || op == JITUintShl {
		opcode := byte(0x45)
		if op == JITUintShl {
			opcode = 0x47
		}
		c.emitBytes(0xc4, 0xe2, 0xfd^(a<<3), opcode, 0xc0|d<<3|b) // VPSRLVQ / VPSLLVQ
		return
	}

	// Low 64 bits = low*low + ((high*low + low*high) << 32).
	if op == JITIntMul {
		c.emitBytes(0xc5, 0xfd^(d<<3), 0x73, 0xd0|a, 32) // VPSRLQ
		c.emitBytes(0xc5, 0xfd, 0x73, 0xd0|b, 32)
		c.emitBytes(0xc5, 0xfd^(d<<3), 0xf4, 0xc0|d<<3|b) // VPMULUDQ
		c.emitBytes(0xc5, 0xfd, 0xf4, 0xc0|a)
		c.emitBytes(0xc5, 0xfd^(d<<3), 0xd4, 0xc0|d<<3) // VPADDQ
		c.emitBytes(0xc5, 0xfd^(a<<3), 0xf4, 0xc0|b)
		c.emitBytes(0xc5, 0xfd^(d<<3), 0x73, 0xf0|d, 32) // VPSLLQ
		c.emitBytes(0xc5, 0xfd^(d<<3), 0xd4, 0xc0|d<<3)
		return
	}
	opcode := [...]byte{JITIntAdd: 0xd4, JITIntSub: 0xfb, JITIntAnd: 0xdb, JITIntOr: 0xeb, JITIntXor: 0xef, JITIntGreater: 0x37, JITIntEqual: 0x29}
	if op == JITIntGreater || op == JITIntEqual {
		c.emitBytes(0xc4, 0xe2, 0x7d^(a<<3))
	} else {
		c.emitBytes(0xc5, 0xfd^(a<<3))
	}
	c.emitBytes(opcode[op], 0xc0|d<<3|b)
}

func (jitNativeVector) storeTemp(c *JITContext, r uint8) { c.emitBytes(0xc5, 0xfe, 0x7f, r<<3|6) }
func (jitNativeVector) gather(c *JITContext, d, index uint8) {
	c.emitBytes(0xc4, 0xe2, 0x7d, 0x29, 0xc0)                  // VPCMPEQQ Y0,Y0,Y0
	c.emitBytes(0xc4, 0xe2, 0xfd, 0x91, 4|d<<3, 0xc6|index<<3) // VPGATHERQQ [SI+index*8]
}

// Keep SP unchanged throughout the Go runtime's single registered frame.
// A local leaf uses R11 as its link register instead of pushing a return PC.
func (jitNativeVector) callLocal(c *JITContext, entry int) {
	c.emitBytes(0x4c, 0x8d, 0x1d, 5, 0, 0, 0) // LEA R11,[RIP+5]
	c.EmitJmpToPos(int32(entry))
}
func (jitNativeVector) returnLocal(c *JITContext) { c.emitBytes(0x41, 0xff, 0xe3) } // JMP R11
