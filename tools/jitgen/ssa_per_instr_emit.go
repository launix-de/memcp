/*
Copyright (C) 2026-2027  Carl-Philip Hänsch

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
package main

import "golang.org/x/tools/go/ssa"

// emitInstr routes each SSA instruction to a dedicated emitter method.
// Scalar and vector rendering share the typed dispatch below.
func (g *codeGen) emitInstr(instr ssa.Instruction) {
	if value, ok := instr.(ssa.Value); ok && g.reachability != nil {
		if replacement := g.reachability.replacement(value); replacement != value {
			g.vals[value.Name()] = g.resolveValue(replacement)
			if _, constant := replacement.(*ssa.Const); !constant {
				g.ssaAliases[value.Name()] = replacement.Name()
			}
			return
		}
	}
	previous := g.currentInstr
	g.currentInstr = instr
	defer func() { g.currentInstr = previous }()
	em := perSSAInstrEmitter{g: g}
	emitSSAInstruction(em, instr)
	if value, ok := instr.(ssa.Value); ok {
		g.emitDirectPhiStore(value)
	}
}

type perSSAInstrEmitter struct {
	g *codeGen
}

// Only operations with both scalar and vector lowering belong in the shared
// dispatch. Each renderer owns its handling of the remaining instructions.
type ssaInstructionEmitter interface {
	EmitFieldAddr(*ssa.FieldAddr)
	EmitConvert(*ssa.Convert)
	EmitIndexAddr(*ssa.IndexAddr)
	EmitUnOp(*ssa.UnOp)
	EmitCall(*ssa.Call)
	EmitBinOp(*ssa.BinOp)
	EmitReturn(*ssa.Return)
	EmitPhi(*ssa.Phi)
	EmitIf(*ssa.If)
	EmitJump(*ssa.Jump)
	emitOther(ssa.Instruction)
}

func emitSSAInstruction(e ssaInstructionEmitter, instr ssa.Instruction) {
	switch v := instr.(type) {
	case *ssa.FieldAddr:
		e.EmitFieldAddr(v)
	case *ssa.Convert:
		e.EmitConvert(v)
	case *ssa.IndexAddr:
		e.EmitIndexAddr(v)
	case *ssa.UnOp:
		e.EmitUnOp(v)
	case *ssa.Call:
		e.EmitCall(v)
	case *ssa.BinOp:
		e.EmitBinOp(v)
	case *ssa.Return:
		e.EmitReturn(v)
	case *ssa.Phi:
		e.EmitPhi(v)
	case *ssa.If:
		e.EmitIf(v)
	case *ssa.Jump:
		e.EmitJump(v)
	default:
		e.emitOther(instr)
	}
}

func (e perSSAInstrEmitter) emitOther(instr ssa.Instruction) {
	switch v := instr.(type) {
	case *ssa.Extract:
		e.EmitExtract(v)
	case *ssa.Lookup:
		e.EmitLookup(v)
	case *ssa.Index:
		e.EmitIndex(v)
	case *ssa.ChangeType:
		e.EmitChangeType(v)
	case *ssa.Alloc:
		e.EmitAlloc(v)
	case *ssa.Store:
		e.EmitStore(v)
	case *ssa.MakeClosure:
		e.EmitMakeClosure(v)
	case *ssa.MakeInterface:
		e.EmitMakeInterface(v)
	case *ssa.TypeAssert:
		e.EmitTypeAssert(v)
	case *ssa.ChangeInterface:
		e.EmitChangeInterface(v)
	case *ssa.MakeMap:
		e.EmitMakeMap(v)
	case *ssa.MapUpdate:
		e.EmitMapUpdate(v)
	case *ssa.Panic:
		e.EmitPanic(v)
	case *ssa.Slice:
		e.EmitSlice(v)
	case *ssa.MakeSlice:
		e.EmitMakeSlice(v)
	default:
		panic(instrDesc(instr))
	}
}

func (e perSSAInstrEmitter) EmitExtract(v *ssa.Extract)             { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitLookup(v *ssa.Lookup)               { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitIndex(v *ssa.Index)                 { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitIndexAddr(v *ssa.IndexAddr)         { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitFieldAddr(v *ssa.FieldAddr)         { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitUnOp(v *ssa.UnOp)                   { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitCall(v *ssa.Call)                   { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitBinOp(v *ssa.BinOp)                 { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitReturn(v *ssa.Return)               { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitPhi(v *ssa.Phi)                     { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitIf(v *ssa.If)                       { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitJump(v *ssa.Jump)                   { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitConvert(v *ssa.Convert)             { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitChangeType(v *ssa.ChangeType)       { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitAlloc(v *ssa.Alloc)                 { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitStore(v *ssa.Store)                 { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitMakeClosure(v *ssa.MakeClosure)     { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitMakeInterface(v *ssa.MakeInterface) { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitTypeAssert(v *ssa.TypeAssert)       { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitChangeInterface(v *ssa.ChangeInterface) {
	e.g.emitInstrLegacy(v)
}
func (e perSSAInstrEmitter) EmitMakeMap(v *ssa.MakeMap)     { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitMapUpdate(v *ssa.MapUpdate) { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitPanic(v *ssa.Panic)         { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitSlice(v *ssa.Slice)         { e.g.emitInstrLegacy(v) }
func (e perSSAInstrEmitter) EmitMakeSlice(v *ssa.MakeSlice) { e.g.emitInstrLegacy(v) }
