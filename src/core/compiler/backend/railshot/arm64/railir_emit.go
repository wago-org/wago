// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"math/bits"
	"os"

	v6gc "github.com/wago-org/wago/internal/gc"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type irMoveLocKind uint8

const (
	irLocReg      irMoveLocKind = iota
	irLocLo32                   // GP reg write that must preserve bits 32..63 via BFI #0, #32
	irLocHi32                   // bits 32..63 of GP reg (LSR #32 / BFI #32, #32)
	irLocFPScalar               // scalar FP reg D/S (FMOV)
	irLocFPLane32               // NEON V[reg].S[lane] (INS/UMOV)
	irLocFPLane64               // NEON V[reg].D[lane] (INS/UMOV)
	irLocSlot
	irLocConst
	irLocRemat
)

type irMoveLoc struct {
	kind  irMoveLocKind
	reg   Reg
	lane  uint8
	slot  int16
	imm64 uint64
	typ   machineType
}

func (a irMoveLoc) equal(b irMoveLoc) bool {
	if a.kind != b.kind {
		if (a.kind == irLocReg && b.kind == irLocLo32) || (a.kind == irLocLo32 && b.kind == irLocReg) {
			return a.reg == b.reg
		}
		return false
	}
	switch a.kind {
	case irLocReg, irLocLo32, irLocHi32, irLocFPScalar:
		return a.reg == b.reg
	case irLocFPLane32, irLocFPLane64:
		return a.reg == b.reg && a.lane == b.lane
	case irLocSlot:
		return a.slot == b.slot
	default:
		return a.imm64 == b.imm64 && a.typ == b.typ
	}
}

type irParMove struct {
	dst irMoveLoc
	src irMoveLoc
}

type irBranchPatch struct {
	at      int
	target  uint16
	isB19   bool // true = B.cond/CBZ/CBNZ (19-bit), false = B (26-bit)
	isB14   bool // true = TBZ/TBNZ (14-bit)
	toEpil  bool // true = jump to epilogueOff
	stubIdx int  // >= 0: jump to coldEdgeStubs[stubIdx].off
}

type irColdEdgeStub struct {
	pred   uint16
	succ   uint16
	off    int
	branch int
}

type irHdrStub struct {
	cbzOff    int
	retOff    int
	dst       Reg
	typeIndex uint32
}

type irTruncStub struct {
	br1       int
	br2       int // -1 if unused
	resumeOff int
	xReg      Reg
	srcF64    bool
	checkMax  bool
	minBits   uint64
	maxBits   uint64
}

type irRefBarrierStub struct {
	branchAt  int
	resumeOff int
	baseID    uint16
	idxID     uint16 // railIRNoVal unless fused array.set
	valID     uint16
	disp      int32
}

type irStructAllocStub struct {
	brLimit    int
	brHdr      int
	resumeOff  int
	typeIdx    uint32
	pos        int32
	blk        uint16
	dstReg     Reg
	dstSlot    int16
	zeroFields bool
}

type irArrayAllocStub struct {
	brDirect    int // >= 0 for unconditional B (dynamic/large len); -1 for conditional fast path
	brLen       int // >= 0 for dynamic len > 16 fast-path check; -1 if unused
	brLimit     int // -1 if brDirect >= 0
	brHdr       int // -1 if brDirect >= 0
	resumeOff   int
	typeIdx     uint32
	pos         int32
	blk         uint16
	dstReg      Reg
	dstSlot     int16
	lenIsConst  bool
	lenConst    uint32
	lenReg      Reg
	lenSlot     int16
	hasInit     bool
	initIsConst bool
	initIsFloat bool
	initConst   uint64
	initReg     Reg
	initSlot    int16
}

type irTablePatch struct {
	jtIdx    int
	entryIdx int
	target   uint16
	stubIdx  int
}

type irJumpTable struct {
	adrAt      int
	tableCount uint32
	tableOff   int
}

type irEmitter struct {
	f                  *fn
	ir                 *irFunc
	wrapperABI         bool
	shrinkWrapCalls    bool
	wrapperResPtrOff   int32
	wrapperArgBase     int32
	wrapperResOff      int32
	spillBase          int32
	callSaveBase       int32
	coldSaveBase       int32
	frameSize          int32
	useCount           []uint16
	fused              []bool
	flagsOnly          []bool
	skipped            []bool
	branchPatches      []irBranchPatch
	coldStubs          []irColdEdgeStub
	truncStubs         []irTruncStub
	refBarrierStubs    []irRefBarrierStub
	structAllocStubs   []irStructAllocStub
	arrayAllocStubs    []irArrayAllocStub
	hdrStubs           []irHdrStub
	x16DecodeVal       uint16 // ValueID whose Decode(val) is currently cached in X16 (railIRNoVal if none)
	jumpTables         []irJumpTable
	tablePatches       []irTablePatch
	gpMoves0           []irParMove
	fpMoves0           []irParMove
	gpMoves1           []irParMove
	fpMoves1           []irParMove
	modGlobalReg       map[uint32]Reg
	x16BaseVal         uint16 // ValueID whose X26+UXTW(val)+x16BasePage is currently cached in X16
	x16BaseReg         Reg    // physical reg holding x16BaseVal
	x16BasePage        uint32 // 4 KiB-aligned page offset added to X16 (0 if none)
	x16HostBaseVal     uint16 // ValueID of spilled/remat irHostBase/irHostConstBase cached in X16
	x16PageValid       bool   // X16 holds X26 + x16Page (4 KiB aligned)
	x16Page            uint64
	x16GlobalValid     bool // X16 holds &globals[x16GlobalIdx]
	x16GlobalIdx       uint32
	x16GlobalsValid    bool // X16 holds GlobalsPtr ([x26, #-GlobalsPtrOffset])
	scalarLoopHdr      uint16
	scalarLoopBody     uint16
	scalarLoopOff      int
	scratchGPVal       [2]uint16
	scratchFPVal       [2]uint16
	skipSpillStoreGP   bool
	skipSpillStoreFP   bool
	flagsValid         bool
	flagsIs64          bool
	flagsIsImm         bool
	flagsLHS           Reg
	flagsRHS           Reg
	flagsImm           uint32
	flagsBoolValid     bool
	flagsBoolNode      uint16
	flagsBoolCond      a64.Cond
	lastFallthroughBlk uint16
	curEmitNode        uint16
}

func (e *irEmitter) clobberFlags() {
	e.flagsValid = false
	e.flagsBoolValid = false
}

// irOpPreservesFlags reports whether emitting op leaves ARM64 NZCV flags untouched.
// Note: compare ops overwrite flags before setting flagsBoolValid themselves, and
// irSelect only modifies flags when it evaluates a fresh condition (which clears
// flagsBoolValid via emitCompareToFlags / emitCmpImmCached).
func irOpPreservesFlags(op irOp, guardMode bool) bool {
	if op.isCompare() {
		return true
	}
	switch op {
	case irSelect, irCopy, irNop, irHostBase, irHostConstBase,
		irConstI32, irConstI64, irConstF32, irConstF64,
		irI32Add, irI32Sub, irI32Mul, irI32Umulh, irI32Smulh,
		irI32And, irI32Or, irI32Xor, irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
		irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap,
		irI64Add, irI64Sub, irI64Mul, irI64Umulh, irI64Smulh,
		irI64And, irI64Or, irI64Xor, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
		irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irF32Add, irF32Sub, irF32Mul, irF32Div, irF32Neg, irF32Abs, irF32Sqrt,
		irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Copysign,
		irF64Add, irF64Sub, irF64Mul, irF64Div, irF64Neg, irF64Abs, irF64Sqrt,
		irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Copysign,
		irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
		irF32DemoteF64, irF64PromoteF32,
		irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64,
		irGlobalGet, irGlobalSet, irSpillGap, irReloadGap:
		return true
	case irLoad, irStore:
		return guardMode
	case irGCV6Decode, irGCV6ArrayLen, irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ElemAddr:
		return true
	default:
		return false
	}
}

func isCacheableFlagReg(r Reg) bool {
	return r != regNone && r != X1 && r != X16 && r != X17 && r != a64.XZR && r != SP
}

func swapIntCond(cc a64.Cond) a64.Cond {
	switch cc {
	case a64.CondEQ:
		return a64.CondEQ
	case a64.CondNE:
		return a64.CondNE
	case a64.CondLT:
		return a64.CondGT
	case a64.CondGT:
		return a64.CondLT
	case a64.CondLE:
		return a64.CondGE
	case a64.CondGE:
		return a64.CondLE
	case a64.CondCC:
		return a64.CondHI
	case a64.CondHI:
		return a64.CondCC
	case a64.CondLS:
		return a64.CondCS
	case a64.CondCS:
		return a64.CondLS
	default:
		return cc
	}
}

func (e *irEmitter) clobberScratchGP() {
	e.scratchGPVal[0] = railIRNoVal
	e.scratchGPVal[1] = railIRNoVal
}

func (e *irEmitter) clobberScratchFP() {
	e.scratchFPVal[0] = railIRNoVal
	e.scratchFPVal[1] = railIRNoVal
}

func (e *irEmitter) clobberX16() {
	e.x16BaseVal = railIRNoVal
	e.x16BaseReg = regNone
	e.x16BasePage = 0
	e.x16HostBaseVal = railIRNoVal
	e.x16PageValid = false
	e.x16GlobalValid = false
	e.x16GlobalsValid = false
	e.x16DecodeVal = railIRNoVal
}

func (e *irEmitter) clobberGP(r Reg) {
	if r == X16 {
		e.clobberX16()
	} else if r == e.x16BaseReg && r != regNone {
		e.x16BaseVal = railIRNoVal
		e.x16BaseReg = regNone
	}
	if r == X1 {
		e.scratchGPVal[0] = railIRNoVal
	} else if r == X17 {
		e.scratchGPVal[1] = railIRNoVal
	}
	if e.flagsValid && (r == e.flagsLHS || (!e.flagsIsImm && r == e.flagsRHS)) {
		e.flagsValid = false
	}
}

func (e *irEmitter) spillOff(slot int16) int32 {
	if e.ir.hasV128 && slot >= int16(e.ir.numSpillGP) {
		fpBase := int32(align16(int(e.spillBase) + 8*e.ir.numSpillGP))
		return fpBase + int32(slot-int16(e.ir.numSpillGP))*16
	}
	return e.spillBase + int32(slot)*8
}

func (e *irEmitter) valLoc(v uint16) irMoveLoc {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return irMoveLoc{kind: irLocReg, reg: nd.physReg, typ: nd.typ}
	}
	if nd.op.isConst() {
		return irMoveLoc{kind: irLocConst, imm64: nd.imm64, typ: nd.typ}
	}
	if nd.remat {
		var baseReg Reg = regNone
		if nd.arg0 != railIRNoVal && int(nd.arg0) < len(e.ir.nodes) {
			baseReg = e.ir.nodes[nd.arg0].physReg
		}
		return irMoveLoc{kind: irLocRemat, reg: baseReg, imm64: uint64(v), typ: nd.typ}
	}
	if ah := e.ir.altHomeOf(v); ah.kind != irAltNone {
		switch ah.kind {
		case irAltHi32:
			return irMoveLoc{kind: irLocHi32, reg: ah.reg, typ: nd.typ}
		case irAltFPScalar:
			return irMoveLoc{kind: irLocFPScalar, reg: ah.reg, typ: nd.typ}
		case irAltFPLane32:
			return irMoveLoc{kind: irLocFPLane32, reg: ah.reg, lane: ah.lane, typ: nd.typ}
		case irAltFPLane64:
			return irMoveLoc{kind: irLocFPLane64, reg: ah.reg, lane: ah.lane, typ: nd.typ}
		}
	}
	return irMoveLoc{kind: irLocSlot, slot: nd.homeSlot, typ: nd.typ}
}

func (e *irEmitter) valDstLoc(v uint16, pos int32) irMoveLoc {
	loc := e.valLoc(v)
	if loc.kind == irLocReg && !irIsFPBank(loc.typ) && e.ir.isLo32Protected(loc.reg, pos) {
		loc.kind = irLocLo32
	}
	return loc
}

func imm64NeedsLiteral(imm uint64) bool {
	nz, nf := 0, 0
	for s := uint(0); s < 64; s += 16 {
		h := (imm >> s) & 0xFFFF
		if h != 0 {
			nz++
		}
		if h != 0xFFFF {
			nf++
		}
	}
	return nz >= 3 && nf >= 3
}

func (e *irEmitter) loadImmGP(dst Reg, imm uint64, is64 bool) {
	if dst == X1 {
		e.scratchGPVal[0] = railIRNoVal
	} else if dst == X17 {
		e.scratchGPVal[1] = railIRNoVal
	} else if dst == X16 {
		e.clobberX16()
	}
	if is64 {
		if imm > 0xFFFF && ^imm > 0xFFFF && e.f.a.OrrImm64(dst, a64.XZR, imm) {
			return
		}
		if imm64NeedsLiteral(imm) {
			e.f.recordFloatLiteral(imm, true, e.f.a.LdrLiteral64(dst))
			return
		}
		e.f.a.MovImm64(dst, imm)
	} else {
		v := uint32(imm)
		if v > 0xFFFF && ^v > 0xFFFF && e.f.a.OrrImm32(dst, a64.XZR, v) {
			return
		}
		e.f.a.MovImm32(dst, int32(v))
	}
}

func (e *irEmitter) loadImmFP(dst Reg, bits uint64, f64 bool) {
	if dst == 1 {
		e.scratchFPVal[0] = railIRNoVal
	} else if dst == 15 {
		e.scratchFPVal[1] = railIRNoVal
	}
	if bits == 0 {
		e.f.a.FmovFromGpr(dst, a64.XZR, f64)
		return
	}
	if imm8, ok := encodeFPImmediate(bits, f64); ok {
		e.f.a.FmovImm(dst, imm8, f64)
		return
	}
	e.f.recordFloatLiteral(bits, f64, e.f.a.LdrLiteralF(dst, f64))
}

func (e *irEmitter) emitRematGlobalGetGP(dst Reg, nd *irNode) {
	if mr, ok := e.modGlobalReg[nd.imm32]; ok {
		if dst != mr {
			if nd.typ == mtI64 {
				e.f.a.MovReg64(dst, mr)
			} else {
				e.f.a.MovReg32(dst, mr)
			}
		}
		return
	}
	if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
		if e.x16GlobalsValid && dst != X16 {
			if nd.typ == mtI64 {
				e.f.ld64(dst, X16, directOff)
			} else {
				e.f.ld32(dst, X16, directOff)
			}
			return
		}
		if dst == X16 {
			e.clobberX16()
		}
		e.f.ld64(dst, linMemReg, -int32(abi.GlobalsPtrOffset))
		if nd.typ == mtI64 {
			e.f.ld64(dst, dst, directOff)
		} else {
			e.f.ld32(dst, dst, directOff)
		}
		return
	}
	if dst == X16 {
		e.clobberX16()
	}
	e.f.ld64(dst, linMemReg, -int32(abi.GlobalsPtrOffset))
	e.f.ld64(dst, dst, int32(nd.imm32)*8)
	if nd.typ == mtI64 {
		e.f.ld64(dst, dst, 0)
	} else {
		e.f.ld32(dst, dst, 0)
	}
}

func (e *irEmitter) emitRematAddGP(dst Reg, nd *irNode) {
	if nd.op == irGlobalGet {
		e.emitRematGlobalGetGP(dst, nd)
		return
	}
	if nd.op == irLoad {
		ea := int32(uint64(uint32(e.ir.nodes[nd.arg0].imm64)) + uint64(nd.imm32))
		if nd.sub == irMemI64 {
			e.f.ld64(dst, linMemReg, ea)
		} else {
			e.f.ld32(dst, linMemReg, ea)
		}
		return
	}
	e.emitRematAddGPWithBase(dst, e.ir.nodes[nd.arg0].physReg, nd)
}

func (e *irEmitter) emitRematAddGPWithBase(dst, baseReg Reg, nd *irNode) {
	a := e.f.a
	imm := e.ir.nodes[nd.arg1].imm64
	if nd.op == irI32Add || nd.op == irI32Sub {
		delta := int32(imm)
		if nd.op == irI32Sub {
			delta = -delta
		}
		if delta >= 0 && delta <= 4095 {
			a.AddImm32(dst, baseReg, uint32(delta))
		} else if delta >= -4095 && delta < 0 {
			a.SubImm32(dst, baseReg, uint32(-delta))
		} else if delta > 0 && delta <= 0xFFFFFF {
			a.AddImm32LSL12(dst, baseReg, uint32(delta)&0xFFF000)
			if lo := uint32(delta) & 0xFFF; lo != 0 {
				a.AddImm32(dst, dst, lo)
			}
		} else if delta < 0 && -delta <= 0xFFFFFF {
			u := uint32(-delta)
			a.SubImm32LSL12(dst, baseReg, u&0xFFF000)
			if lo := u & 0xFFF; lo != 0 {
				a.SubImm32(dst, dst, lo)
			}
		} else {
			tmp := X17
			if dst == X17 {
				tmp = X16
				e.clobberX16()
			}
			a.MovImm32(tmp, delta)
			a.Add32(dst, baseReg, tmp)
		}
		return
	}
	delta := int64(imm)
	if nd.op == irI64Sub {
		delta = -delta
	}
	if delta >= 0 && delta <= 4095 {
		a.AddImm64(dst, baseReg, uint32(delta))
	} else if delta >= -4095 && delta < 0 {
		a.SubImm64(dst, baseReg, uint32(-delta))
	} else if delta > 0 && delta <= 0xFFFFFF {
		a.AddImm64LSL12(dst, baseReg, uint32(delta)&0xFFF000)
		if lo := uint32(delta) & 0xFFF; lo != 0 {
			a.AddImm64(dst, dst, lo)
		}
	} else if delta < 0 && -delta <= 0xFFFFFF {
		u := uint32(-delta)
		a.SubImm64LSL12(dst, baseReg, u&0xFFF000)
		if lo := u & 0xFFF; lo != 0 {
			a.SubImm64(dst, dst, lo)
		}
	} else {
		tmp := X17
		if dst == X17 {
			tmp = X16
			e.clobberX16()
		}
		e.loadImmGP(tmp, uint64(delta), true)
		a.Add64(dst, baseReg, tmp)
	}
}

func (e *irEmitter) loadGP2(v uint16, busy Reg) Reg {
	if busy != X1 {
		return e.loadGP(v, X1)
	}
	return e.loadGP(v, X17)
}

func (e *irEmitter) loadGP(v uint16, scratch Reg) Reg {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return nd.physReg
	}
	if scratch == X1 || scratch == X17 {
		slot := 0
		otherSlot := 1
		otherReg := X17
		if scratch == X17 {
			slot = 1
			otherSlot = 0
			otherReg = X1
		}
		if e.scratchGPVal[slot] == v {
			return scratch
		}
		if e.scratchGPVal[otherSlot] == v {
			e.f.a.MovReg64(scratch, otherReg)
			e.scratchGPVal[slot] = v
			return scratch
		}
	} else if scratch == X16 {
		if e.x16HostBaseVal == v {
			return X16
		}
		if e.scratchGPVal[0] == v {
			e.clobberX16()
			e.f.a.MovReg64(X16, X1)
			e.x16HostBaseVal = v
			return X16
		}
		if e.scratchGPVal[1] == v {
			e.clobberX16()
			e.f.a.MovReg64(X16, X17)
			e.x16HostBaseVal = v
			return X16
		}
	}
	if nd.op.isConst() {
		if scratch == X16 {
			e.clobberX16()
		}
		e.loadImmGP(scratch, nd.imm64, nd.typ == mtI64)
		if scratch == X1 {
			e.scratchGPVal[0] = v
		} else if scratch == X17 {
			e.scratchGPVal[1] = v
		}
		return scratch
	}
	if nd.remat {
		if scratch == X16 {
			e.clobberX16()
		}
		e.emitRematAddGP(scratch, nd)
		if scratch == X1 {
			e.scratchGPVal[0] = v
		} else if scratch == X17 {
			e.scratchGPVal[1] = v
		} else if scratch == X16 {
			e.x16HostBaseVal = v
		}
		return scratch
	}
	if scratch == X16 {
		e.clobberX16()
	}
	if ah := e.ir.altHomeOf(v); ah.kind != irAltNone {
		switch ah.kind {
		case irAltHi32:
			e.f.a.LsrImm(scratch, ah.reg, 32, false)
		case irAltFPScalar:
			e.f.a.FmovToGpr(scratch, ah.reg, nd.typ == mtI64)
		case irAltFPLane32:
			e.f.a.NeonUmovS(scratch, ah.reg, ah.lane)
		case irAltFPLane64:
			e.f.a.NeonUmovD(scratch, ah.reg, ah.lane)
		}
	} else {
		e.f.a.Load64(scratch, SP, uint32(e.spillOff(nd.homeSlot)))
	}
	if scratch == X1 {
		e.scratchGPVal[0] = v
	} else if scratch == X17 {
		e.scratchGPVal[1] = v
	} else if scratch == X16 {
		e.x16HostBaseVal = v
	}
	return scratch
}

func (e *irEmitter) loadFP(v uint16, scratch Reg) Reg {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return nd.physReg
	}
	if scratch == 1 || scratch == 15 {
		slot := 0
		otherSlot := 1
		otherReg := Reg(15)
		if scratch == 15 {
			slot = 1
			otherSlot = 0
			otherReg = 1
		}
		if e.scratchFPVal[slot] == v {
			return scratch
		}
		if e.scratchFPVal[otherSlot] == v {
			if nd.typ == mtV128 {
				e.f.a.NeonMov16b(scratch, otherReg)
			} else {
				e.f.a.FmovReg(scratch, otherReg, true)
			}
			e.scratchFPVal[slot] = v
			return scratch
		}
	}
	if nd.op.isConst() {
		e.loadImmFP(scratch, nd.imm64, nd.typ == mtF64)
		if scratch == 1 {
			e.scratchFPVal[0] = v
		} else if scratch == 15 {
			e.scratchFPVal[1] = v
		}
		return scratch
	}
	if nd.typ == mtV128 {
		e.f.a.LdrQ(scratch, SP, e.spillOff(nd.homeSlot))
	} else {
		e.f.a.FLoadDisp(scratch, SP, e.spillOff(nd.homeSlot), true)
	}
	if scratch == 1 {
		e.scratchFPVal[0] = v
	} else if scratch == 15 {
		e.scratchFPVal[1] = v
	}
	return scratch
}

func (e *irEmitter) loadFPPair(arg0, arg1 uint16) (Reg, Reg) {
	if arg0 == arg1 {
		r0 := e.loadFP(arg0, 1)
		return r0, r0
	}
	if arg1 != railIRNoVal && e.ir.nodes[arg1].physReg == regNone &&
		e.scratchFPVal[0] == arg1 && arg0 != arg1 {
		r1 := e.loadFP(arg1, 1)
		r0 := e.loadFP(arg0, 15)
		return r0, r1
	}
	r0 := e.loadFP(arg0, 1)
	r1 := e.loadFP(arg1, 15)
	return r0, r1
}

func (e *irEmitter) destGP(nd *irNode, scratch Reg) Reg {
	if nd.physReg != regNone {
		if e.ir.isLo32Protected(nd.physReg, nd.pos) {
			// Route Tier-2 lo32 host writes through a scratch register so commitGP
			// inserts the result via BFI #0, #32 without zeroing bits 32..63.
			if scratch == nd.physReg {
				scratch = X1
				if nd.physReg == X1 {
					scratch = X17
				}
			}
			if scratch == X1 {
				e.scratchGPVal[0] = railIRNoVal
			} else if scratch == X17 {
				e.scratchGPVal[1] = railIRNoVal
			}
			return scratch
		}
		return nd.physReg
	}
	if scratch == X1 {
		e.scratchGPVal[0] = railIRNoVal
	} else if scratch == X17 {
		e.scratchGPVal[1] = railIRNoVal
	}
	return scratch
}

func (e *irEmitter) commitGP(nd *irNode, r Reg) {
	if nd.physReg != regNone {
		if e.ir.isLo32Protected(nd.physReg, nd.pos) {
			e.f.a.Bfi64(nd.physReg, r, 0, 32)
			e.clobberGP(nd.physReg)
		}
		return
	}
	if e.skipSpillStoreGP && e.curEmitNode != railIRNoVal {
		if r != X1 {
			e.f.a.MovReg64(X1, r)
		}
		e.scratchGPVal[0] = e.curEmitNode
		return
	}
	if e.curEmitNode != railIRNoVal {
		if ah := e.ir.altHomeOf(e.curEmitNode); ah.kind != irAltNone {
			switch ah.kind {
			case irAltHi32:
				e.f.a.Bfi64(ah.reg, r, 32, 32)
				e.clobberGP(ah.reg)
			case irAltFPScalar:
				e.f.a.FmovFromGpr(ah.reg, r, nd.typ == mtI64)
			case irAltFPLane32:
				e.f.a.NeonInsS(ah.reg, r, ah.lane)
			case irAltFPLane64:
				e.f.a.NeonInsD(ah.reg, r, ah.lane)
			}
			if r == X1 {
				e.scratchGPVal[0] = e.curEmitNode
			} else if r == X17 {
				e.scratchGPVal[1] = e.curEmitNode
			}
			return
		}
	}
	if nd.homeSlot >= 0 {
		e.f.a.Store64(r, SP, uint32(e.spillOff(nd.homeSlot)))
		if e.curEmitNode != railIRNoVal {
			if r == X1 {
				e.scratchGPVal[0] = e.curEmitNode
			} else if r == X17 {
				e.scratchGPVal[1] = e.curEmitNode
			}
		}
	}
}

func (e *irEmitter) destFP(nd *irNode, scratch Reg) Reg {
	if nd.physReg != regNone {
		return nd.physReg
	}
	if scratch == 1 {
		e.scratchFPVal[0] = railIRNoVal
	} else if scratch == 15 {
		e.scratchFPVal[1] = railIRNoVal
	}
	return scratch
}

func (e *irEmitter) commitFP(nd *irNode, r Reg) {
	if nd.physReg == regNone && nd.homeSlot >= 0 {
		if e.skipSpillStoreFP && r == 1 && e.curEmitNode != railIRNoVal && nd.typ != mtV128 {
			e.scratchFPVal[0] = e.curEmitNode
			return
		}
		if nd.typ == mtV128 {
			e.f.a.StrQ(SP, e.spillOff(nd.homeSlot), r)
		} else {
			e.f.a.FStoreDisp(SP, e.spillOff(nd.homeSlot), r, true)
		}
		if e.curEmitNode != railIRNoVal {
			if r == 1 {
				e.scratchFPVal[0] = e.curEmitNode
			} else if r == 15 {
				e.scratchFPVal[1] = e.curEmitNode
			}
		}
	}
}

func (e *irEmitter) loadMoveSrcToGP(dst Reg, src irMoveLoc) {
	switch src.kind {
	case irLocReg, irLocLo32:
		if dst != src.reg {
			if src.typ == mtI64 {
				e.f.a.MovReg64(dst, src.reg)
			} else {
				e.f.a.MovReg32(dst, src.reg)
			}
		}
	case irLocHi32:
		e.f.a.LsrImm(dst, src.reg, 32, false)
	case irLocFPScalar:
		e.f.a.FmovToGpr(dst, src.reg, src.typ == mtI64)
	case irLocFPLane32:
		e.f.a.NeonUmovS(dst, src.reg, src.lane)
	case irLocFPLane64:
		e.f.a.NeonUmovD(dst, src.reg, src.lane)
	case irLocSlot:
		e.f.a.Load64(dst, SP, uint32(e.spillOff(src.slot)))
	case irLocConst:
		e.loadImmGP(dst, src.imm64, src.typ == mtI64)
	case irLocRemat:
		e.emitRematMove(dst, src.reg, uint16(src.imm64))
	}
}

func (e *irEmitter) storeGPToMoveDst(dst irMoveLoc, src Reg) {
	switch dst.kind {
	case irLocReg:
		if dst.reg != src {
			if dst.typ == mtI64 {
				e.f.a.MovReg64(dst.reg, src)
			} else {
				e.f.a.MovReg32(dst.reg, src)
			}
		}
	case irLocLo32:
		e.f.a.Bfi64(dst.reg, src, 0, 32)
	case irLocHi32:
		e.f.a.Bfi64(dst.reg, src, 32, 32)
	case irLocFPScalar:
		e.f.a.FmovFromGpr(dst.reg, src, dst.typ == mtI64)
	case irLocFPLane32:
		e.f.a.NeonInsS(dst.reg, src, dst.lane)
	case irLocFPLane64:
		e.f.a.NeonInsD(dst.reg, src, dst.lane)
	case irLocSlot:
		e.f.a.Store64(src, SP, uint32(e.spillOff(dst.slot)))
	}
}

func (e *irEmitter) emitSingleMove(dst, src irMoveLoc, isFloat bool) {
	if dst.equal(src) {
		return
	}
	if !isFloat {
		// Direct 1-instruction fast paths requiring no scratch register.
		if dst.kind == irLocReg {
			e.clobberGP(dst.reg)
			if src.kind == irLocReg || src.kind == irLocLo32 {
				if dst.typ == mtI64 || src.typ == mtI64 {
					e.f.a.MovReg64(dst.reg, src.reg)
				} else {
					e.f.a.MovReg32(dst.reg, src.reg)
				}
				return
			}
			e.loadMoveSrcToGP(dst.reg, src)
			return
		}
		if src.kind == irLocReg || src.kind == irLocLo32 {
			if dst.kind == irLocLo32 || dst.kind == irLocHi32 {
				e.clobberGP(dst.reg)
			}
			e.storeGPToMoveDst(dst, src.reg)
			return
		}
		if dst.kind == irLocFPScalar && src.kind == irLocFPScalar {
			e.f.a.FmovReg(dst.reg, src.reg, dst.typ == mtI64 || src.typ == mtI64)
			return
		}
		if src.kind == irLocConst && src.imm64 == 0 {
			if dst.kind == irLocLo32 || dst.kind == irLocHi32 {
				e.clobberGP(dst.reg)
			}
			e.storeGPToMoveDst(dst, a64.XZR)
			return
		}
		// General alt-home/slot/const/remat -> alt-home/slot via X16.
		e.clobberX16()
		if dst.kind == irLocLo32 || dst.kind == irLocHi32 {
			e.clobberGP(dst.reg)
		}
		e.loadMoveSrcToGP(X16, src)
		e.storeGPToMoveDst(dst, X16)
		return
	}
	isV128 := dst.typ == mtV128 || src.typ == mtV128
	switch {
	case dst.kind == irLocReg && src.kind == irLocReg:
		if isV128 {
			e.f.a.NeonMov16b(dst.reg, src.reg)
		} else {
			e.f.a.FmovReg(dst.reg, src.reg, true)
		}
	case dst.kind == irLocReg && src.kind == irLocSlot:
		if isV128 {
			e.f.a.LdrQ(dst.reg, SP, e.spillOff(src.slot))
		} else {
			e.f.a.FLoadDisp(dst.reg, SP, e.spillOff(src.slot), true)
		}
	case dst.kind == irLocReg && src.kind == irLocConst:
		e.loadImmFP(dst.reg, src.imm64, src.typ == mtF64)
	case dst.kind == irLocSlot && src.kind == irLocReg:
		if isV128 {
			e.f.a.StrQ(SP, e.spillOff(dst.slot), src.reg)
		} else {
			e.f.a.FStoreDisp(SP, e.spillOff(dst.slot), src.reg, true)
		}
	case dst.kind == irLocSlot && src.kind == irLocSlot:
		if isV128 {
			e.f.a.LdrQ(31, SP, e.spillOff(src.slot))
			e.f.a.StrQ(SP, e.spillOff(dst.slot), 31)
		} else {
			e.f.a.FLoadDisp(31, SP, e.spillOff(src.slot), true)
			e.f.a.FStoreDisp(SP, e.spillOff(dst.slot), 31, true)
		}
	case dst.kind == irLocSlot && src.kind == irLocConst:
		e.loadImmFP(31, src.imm64, src.typ == mtF64)
		e.f.a.FStoreDisp(SP, e.spillOff(dst.slot), 31, true)
	}
}

// emitParallelMoves executes a set of simultaneous moves safely in linear time,
// breaking any reg-to-reg or slot-to-slot cycles with cycleTmp (X17 for GP, V15 for FP).
func (e *irEmitter) emitParallelMoves(moves []irParMove, isFloat bool) {
	if len(moves) == 0 {
		return
	}
	if !isFloat {
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberFlags()
	} else {
		e.clobberScratchFP()
	}
	pmMark := e.ir.tmpArena.Mark()
	defer e.ir.tmpArena.Rewind(pmMark)
	pending := irArenaCap[irParMove](e.ir.tmpArena, len(moves))
	consts := irArenaCap[irParMove](e.ir.tmpArena, len(moves))
	var hi32DstRegs regMask
	if !isFloat {
		for _, m := range moves {
			if !m.dst.equal(m.src) && m.dst.kind == irLocHi32 {
				hi32DstRegs = hi32DstRegs.add(m.dst.reg)
			}
		}
	}
	for _, m := range moves {
		if m.dst.equal(m.src) {
			continue
		}
		if m.src.kind == irLocConst {
			// If another move writes R.hi32, a plain irLocReg(R) const move
			// (MOV Wr, #c) would zero bits 32..63 after BFI populated them.
			// Demote to irLocLo32 so BFI #0, #32 preserves R.hi32.
			if !isFloat && m.dst.kind == irLocReg && hi32DstRegs.has(m.dst.reg) {
				m.dst.kind = irLocLo32
			}
			consts = append(consts, m)
		} else {
			pending = append(pending, m)
		}
	}
	tmpReg := X17
	if isFloat {
		tmpReg = 15 // V15
	}
	moveClobbers := func(dst, src irMoveLoc) bool {
		if dst.equal(src) {
			return true
		}
		if (dst.kind == irLocReg || dst.kind == irLocLo32) && src.kind == irLocRemat && src.reg == dst.reg {
			return true
		}
		// Writing plain irLocReg (without BFI) zeroes bits 32..63, clobbering irLocHi32 on the same reg.
		if dst.kind == irLocReg && src.kind == irLocHi32 && dst.reg == src.reg {
			return true
		}
		// Writing irLocHi32 (BFI Xr, ..., #32, #32) clobbers upper 32 bits of an i64/remat read on Xr.
		if dst.kind == irLocHi32 && (src.kind == irLocReg || src.kind == irLocLo32 || src.kind == irLocRemat) && dst.reg == src.reg {
			return true
		}
		return false
	}
	for len(pending) > 0 {
		ready := -1
		for i := range pending {
			clobbers := false
			for j := range pending {
				if i == j {
					continue
				}
				if moveClobbers(pending[i].dst, pending[j].src) {
					clobbers = true
					break
				}
				// Ensure a plain irLocReg(R) write always runs BEFORE irLocHi32(R) so the
				// 32-bit write to R does not zero bits 32..63 after BFI populated them.
				if pending[i].dst.kind == irLocHi32 && pending[j].dst.kind == irLocReg && pending[i].dst.reg == pending[j].dst.reg {
					clobbers = true
					break
				}
			}
			if !clobbers {
				ready = i
				break
			}
		}
		if ready >= 0 {
			m := pending[ready]
			e.emitSingleMove(m.dst, m.src, isFloat)
			pending[ready] = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			continue
		}
		// Pure cycle: save pending[pick].dst to tmpReg using full 64-bit width so an
		// i64/f64 value currently held in pending[pick].dst is never truncated when
		// pending[pick].dst is overwritten by an i32/f32/hi32 destination.
		// Prefer breaking on a non-irLocHi32 destination so we never emit
		// irLocHi32(R) before a pending irLocReg(R) write.
		pick := 0
		if !isFloat {
			for i := range pending {
				if pending[i].dst.kind != irLocHi32 {
					pick = i
					break
				}
			}
		}
		m := pending[pick]
		tmpTyp := mtI64
		if isFloat {
			if e.ir.hasV128 {
				tmpTyp = mtV128
			} else {
				tmpTyp = mtF64
			}
		}
		tmpLoc := irMoveLoc{kind: irLocReg, reg: tmpReg, typ: tmpTyp}
		saveSrc := m.dst
		if !isFloat && m.dst.kind == irLocHi32 {
			// Save full 64-bit host register so any pending 64-bit/remat/hi32
			// reads of m.dst.reg remain intact after BFI overwrites bits 32..63.
			saveSrc = irMoveLoc{kind: irLocReg, reg: m.dst.reg, typ: mtI64}
		}
		e.emitSingleMove(tmpLoc, saveSrc, isFloat)
		e.emitSingleMove(m.dst, m.src, isFloat)
		oldDst := m.dst
		pending[pick] = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for j := range pending {
			if !isFloat && oldDst.kind == irLocHi32 {
				if (pending[j].src.kind == irLocHi32 || pending[j].src.kind == irLocReg ||
					pending[j].src.kind == irLocLo32 || pending[j].src.kind == irLocRemat) &&
					pending[j].src.reg == oldDst.reg {
					pending[j].src.reg = tmpReg
				}
			} else if pending[j].src.equal(oldDst) {
				// Preserve pending[j].src.typ so an mtI32 move from a saved
				// 64-bit lo32+hi32 register emits MOV W (zero-extending) rather
				// than leaking hi32 bits via MOV X.
				pending[j].src = irMoveLoc{kind: irLocReg, reg: tmpReg, typ: pending[j].src.typ}
			} else if oldDst.kind == irLocReg && pending[j].src.kind == irLocHi32 && pending[j].src.reg == oldDst.reg {
				pending[j].src.reg = tmpReg
			} else if (oldDst.kind == irLocReg || oldDst.kind == irLocLo32) && pending[j].src.kind == irLocRemat && pending[j].src.reg == oldDst.reg {
				pending[j].src.reg = tmpReg
			}
		}
	}
	for i, m := range consts {
		reused := false
		if m.dst.kind == irLocReg && m.src.imm64 != 0 {
			for j := 0; j < i; j++ {
				prev := consts[j]
				if prev.dst.kind == irLocReg && prev.src.imm64 == m.src.imm64 && prev.src.typ == m.src.typ {
					if isFloat {
						e.f.a.FmovReg(m.dst.reg, prev.dst.reg, m.src.typ == mtF64)
					} else if m.src.typ == mtI64 {
						e.f.a.MovReg64(m.dst.reg, prev.dst.reg)
					} else {
						e.f.a.MovReg32(m.dst.reg, prev.dst.reg)
					}
					reused = true
					break
				}
			}
		}
		if !reused {
			e.emitSingleMove(m.dst, m.src, isFloat)
		}
	}
}

func (e *irEmitter) emitRematMove(dst, baseReg Reg, v uint16) {
	nd := &e.ir.nodes[v]
	switch nd.op {
	case irHostConstBase:
		off := uint64(nd.imm32)
		if off <= 4095 {
			e.f.a.AddImm64(dst, linMemReg, uint32(off))
		} else if off < (1 << 24) {
			e.f.a.AddImm64LSL12(dst, linMemReg, uint32(off)&0xFFF000)
			if lo := uint32(off) & 0xFFF; lo != 0 {
				e.f.a.AddImm64(dst, dst, lo)
			}
		} else {
			e.f.a.MovImm64(dst, off)
			e.f.a.Add64(dst, linMemReg, dst)
		}
	case irHostBase:
		e.f.a.AddExtUXTW(dst, linMemReg, baseReg)
	case irGlobalGet:
		e.emitRematGlobalGetGP(dst, nd)
	case irLoad:
		ea := int32(uint64(uint32(e.ir.nodes[nd.arg0].imm64)) + uint64(nd.imm32))
		if nd.sub == irMemI64 {
			e.f.ld64(dst, linMemReg, ea)
		} else {
			e.f.ld32(dst, linMemReg, ea)
		}
	default:
		e.emitRematAddGPWithBase(dst, baseReg, nd)
	}
}

func (e *irEmitter) collectEdgeMovesInto(pred, succ uint16, gpMoves, fpMoves []irParMove) ([]irParMove, []irParMove) {
	sb := &e.ir.blocks[succ]
	for _, phiNID := range sb.phis {
		nd := &e.ir.nodes[phiNID]
		if nd.dead {
			continue
		}
		p := &e.ir.phis[nd.arg0]
		var srcVal uint16 = railIRNoVal
		for i := uint16(0); i < p.inCount; i++ {
			inp := e.ir.phiInputs[p.inStart+uint32(i)]
			if inp.pred == pred {
				srcVal = inp.val
				break
			}
		}
		if srcVal == railIRNoVal || srcVal == phiNID {
			continue
		}
		dstLoc := e.valLoc(phiNID)
		if dstLoc.kind == irLocReg && !irIsFPBank(nd.typ) &&
			(e.ir.isLo32Protected(dstLoc.reg, e.ir.blocks[pred].endPos) || e.ir.isLo32Protected(dstLoc.reg, e.ir.blocks[succ].startPos)) {
			dstLoc.kind = irLocLo32
		}
		srcLoc := e.valLoc(srcVal)
		if dstLoc.equal(srcLoc) {
			continue
		}
		if irIsFPBank(nd.typ) {
			fpMoves = append(fpMoves, irParMove{dst: dstLoc, src: srcLoc})
		} else {
			gpMoves = append(gpMoves, irParMove{dst: dstLoc, src: srcLoc})
		}
	}
	return gpMoves, fpMoves
}

func (e *irEmitter) collectEdgeMoves(pred, succ uint16) ([]irParMove, []irParMove) {
	e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(pred, succ, e.gpMoves0[:0], e.fpMoves0[:0])
	return e.gpMoves0, e.fpMoves0
}

func isFPAltLocKind(k irMoveLocKind) bool {
	return k == irLocFPScalar || k == irLocFPLane32 || k == irLocFPLane64
}

// emitEdgeMovePair emits simultaneous GP and FP edge moves while handling
// cross-bank NEON register dependencies (when GP Phis use FP alt-homes).
func (e *irEmitter) emitEdgeMovePair(gpMoves, fpMoves []irParMove) {
	if len(gpMoves) == 0 {
		e.emitParallelMoves(fpMoves, true)
		return
	}
	if len(fpMoves) == 0 {
		e.emitParallelMoves(gpMoves, false)
		return
	}
	var gpWritesFP, gpReadsFP, fpWritesFP, fpReadsFP regMask
	for _, m := range gpMoves {
		if m.dst.equal(m.src) {
			continue
		}
		if isFPAltLocKind(m.dst.kind) {
			gpWritesFP = gpWritesFP.add(m.dst.reg)
		}
		if isFPAltLocKind(m.src.kind) {
			gpReadsFP = gpReadsFP.add(m.src.reg)
		}
	}
	for _, m := range fpMoves {
		if m.dst.equal(m.src) {
			continue
		}
		if m.dst.kind == irLocReg {
			fpWritesFP = fpWritesFP.add(m.dst.reg)
		}
		if m.src.kind == irLocReg {
			fpReadsFP = fpReadsFP.add(m.src.reg)
		}
	}
	if gpWritesFP&fpReadsFP == 0 {
		e.emitParallelMoves(gpMoves, false)
		e.emitParallelMoves(fpMoves, true)
		return
	}
	if gpReadsFP&fpWritesFP == 0 {
		e.emitParallelMoves(fpMoves, true)
		e.emitParallelMoves(gpMoves, false)
		return
	}
	// Rare bidirectional cross-bank conflict: solve GP and FP moves jointly.
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()
	type combMove struct {
		dst     irMoveLoc
		src     irMoveLoc
		isFloat bool
	}
	pmMark := e.ir.tmpArena.Mark()
	defer e.ir.tmpArena.Rewind(pmMark)
	pending := irArenaCap[combMove](e.ir.tmpArena, len(gpMoves)+len(fpMoves))
	consts := irArenaCap[combMove](e.ir.tmpArena, len(gpMoves)+len(fpMoves))
	var hi32DstRegs regMask
	hasFPLane := false
	for _, m := range gpMoves {
		if m.dst.equal(m.src) {
			continue
		}
		if m.dst.kind == irLocHi32 {
			hi32DstRegs = hi32DstRegs.add(m.dst.reg)
		}
		if m.dst.kind == irLocFPLane32 || m.dst.kind == irLocFPLane64 ||
			m.src.kind == irLocFPLane32 || m.src.kind == irLocFPLane64 {
			hasFPLane = true
		}
	}
	for _, m := range gpMoves {
		if m.dst.equal(m.src) {
			continue
		}
		if m.src.kind == irLocConst {
			if m.dst.kind == irLocReg && hi32DstRegs.has(m.dst.reg) {
				m.dst.kind = irLocLo32
			}
			consts = append(consts, combMove{dst: m.dst, src: m.src, isFloat: false})
		} else {
			pending = append(pending, combMove{dst: m.dst, src: m.src, isFloat: false})
		}
	}
	for _, m := range fpMoves {
		if m.dst.equal(m.src) {
			continue
		}
		if m.src.kind == irLocConst {
			consts = append(consts, combMove{dst: m.dst, src: m.src, isFloat: true})
		} else {
			pending = append(pending, combMove{dst: m.dst, src: m.src, isFloat: true})
		}
	}
	fpRegOf := func(loc irMoveLoc, isFloat bool) (Reg, bool) {
		if isFloat {
			if loc.kind == irLocReg {
				return loc.reg, true
			}
			return 0, false
		}
		if isFPAltLocKind(loc.kind) {
			return loc.reg, true
		}
		return 0, false
	}
	combClobbers := func(a, b combMove) bool {
		// Cross-bank or same-bank FP register conflict.
		if aReg, aFP := fpRegOf(a.dst, a.isFloat); aFP {
			if bReg, bFP := fpRegOf(b.src, b.isFloat); bFP && aReg == bReg {
				if !a.isFloat && !b.isFloat &&
					(a.dst.kind == irLocFPLane32 || a.dst.kind == irLocFPLane64) &&
					(b.src.kind == irLocFPLane32 || b.src.kind == irLocFPLane64) {
					return a.dst.lane == b.src.lane
				}
				return true
			}
		}
		if a.isFloat != b.isFloat {
			return false
		}
		if a.isFloat {
			return a.dst.equal(b.src)
		}
		if a.dst.equal(b.src) {
			return true
		}
		if (a.dst.kind == irLocReg || a.dst.kind == irLocLo32) && b.src.kind == irLocRemat && b.src.reg == a.dst.reg {
			return true
		}
		if a.dst.kind == irLocReg && b.src.kind == irLocHi32 && a.dst.reg == b.src.reg {
			return true
		}
		if a.dst.kind == irLocHi32 && (b.src.kind == irLocReg || b.src.kind == irLocLo32 || b.src.kind == irLocRemat) && a.dst.reg == b.src.reg {
			return true
		}
		return false
	}
	for len(pending) > 0 {
		ready := -1
		for i := range pending {
			clobbers := false
			for j := range pending {
				if i == j {
					continue
				}
				if combClobbers(pending[i], pending[j]) {
					clobbers = true
					break
				}
				if !pending[i].isFloat && !pending[j].isFloat &&
					pending[i].dst.kind == irLocHi32 && pending[j].dst.kind == irLocReg &&
					pending[i].dst.reg == pending[j].dst.reg {
					clobbers = true
					break
				}
			}
			if !clobbers {
				ready = i
				break
			}
		}
		if ready >= 0 {
			m := pending[ready]
			e.emitSingleMove(m.dst, m.src, m.isFloat)
			pending[ready] = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			continue
		}
		pick := 0
		for i := range pending {
			if pending[i].isFloat || pending[i].dst.kind != irLocHi32 {
				pick = i
				break
			}
		}
		m := pending[pick]
		oldDst := m.dst
		pending[pick] = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if fpReg, writesFP := fpRegOf(oldDst, m.isFloat); writesFP {
			fpTmpTyp := mtF64
			if e.ir.hasV128 || hasFPLane {
				fpTmpTyp = mtV128
			}
			tmpLoc := irMoveLoc{kind: irLocReg, reg: 15, typ: fpTmpTyp}
			saveSrc := irMoveLoc{kind: irLocReg, reg: fpReg, typ: fpTmpTyp}
			e.emitSingleMove(tmpLoc, saveSrc, true)
			e.emitSingleMove(oldDst, m.src, m.isFloat)
			for j := range pending {
				if bReg, bFP := fpRegOf(pending[j].src, pending[j].isFloat); bFP && bReg == fpReg {
					pending[j].src.reg = 15
				}
			}
		} else if m.isFloat {
			fpTmpTyp := mtF64
			if e.ir.hasV128 || hasFPLane {
				fpTmpTyp = mtV128
			}
			tmpLoc := irMoveLoc{kind: irLocReg, reg: 15, typ: fpTmpTyp}
			e.emitSingleMove(tmpLoc, oldDst, true)
			e.emitSingleMove(oldDst, m.src, true)
			for j := range pending {
				if pending[j].isFloat && pending[j].src.equal(oldDst) {
					pending[j].src = irMoveLoc{kind: irLocReg, reg: 15, typ: pending[j].src.typ}
				}
			}
		} else {
			tmpLoc := irMoveLoc{kind: irLocReg, reg: X17, typ: mtI64}
			saveSrc := oldDst
			if oldDst.kind == irLocHi32 {
				saveSrc = irMoveLoc{kind: irLocReg, reg: oldDst.reg, typ: mtI64}
			}
			e.emitSingleMove(tmpLoc, saveSrc, false)
			e.emitSingleMove(oldDst, m.src, false)
			for j := range pending {
				if pending[j].isFloat {
					continue
				}
				if oldDst.kind == irLocHi32 {
					if (pending[j].src.kind == irLocHi32 || pending[j].src.kind == irLocReg ||
						pending[j].src.kind == irLocLo32 || pending[j].src.kind == irLocRemat) &&
						pending[j].src.reg == oldDst.reg {
						pending[j].src.reg = X17
					}
				} else if pending[j].src.equal(oldDst) {
					pending[j].src = irMoveLoc{kind: irLocReg, reg: X17, typ: pending[j].src.typ}
				} else if oldDst.kind == irLocReg && pending[j].src.kind == irLocHi32 && pending[j].src.reg == oldDst.reg {
					pending[j].src.reg = X17
				} else if (oldDst.kind == irLocReg || oldDst.kind == irLocLo32) && pending[j].src.kind == irLocRemat && pending[j].src.reg == oldDst.reg {
					pending[j].src.reg = X17
				}
			}
		}
	}
	for _, m := range consts {
		e.emitSingleMove(m.dst, m.src, m.isFloat)
	}
}

func (e *irEmitter) emitEdgeMoves(pred, succ uint16) {
	e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(pred, succ, e.gpMoves0[:0], e.fpMoves0[:0])
	e.emitEdgeMovePair(e.gpMoves0, e.fpMoves0)
}

func (e *irEmitter) computeUsesAndFusions() {
	n := len(e.ir.nodes)
	if len(e.ir.raUseCount) < n {
		if cap(e.ir.raUseCount) < n {
			grow := make([]uint16, n)
			copy(grow, e.ir.raUseCount)
			e.ir.raUseCount = grow
		} else {
			oldLen := len(e.ir.raUseCount)
			e.ir.raUseCount = e.ir.raUseCount[:n]
			clear(e.ir.raUseCount[oldLen:])
		}
	}
	e.useCount = e.ir.raUseCount
	e.fused = e.ir.fused
	// Mark immediately-preceding single-use producers fused into their consumers:
	// 1) compare -> irTermBranch (CMP+B.cond / CBZ / CBNZ)
	// 2) compare -> irSelect (CMP+CSEL / FCMP+FCSEL)
	// 3) const-shift -> Add/Sub/And/Or/Xor (ARM64 shifted-register ALU)
	// 4) mul -> Add/Sub (ARM64 MADD / MSUB)
	// Because producer is the immediately preceding emitted node in the same block,
	// its operands are guaranteed live and untouched at the consumer.
	hasFusedInput := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= n {
			return false
		}
		vn := &e.ir.nodes[v]
		if vn.op == irCall || vn.op == irCallIndirect {
			return false
		}
		return (vn.arg0 != railIRNoVal && int(vn.arg0) < n && e.fused[vn.arg0]) ||
			(vn.arg1 != railIRNoVal && int(vn.arg1) < n && e.fused[vn.arg1])
	}
	isConstShift := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || e.useCount[v] != 1 || hasFusedInput(v) {
			return false
		}
		sn := &e.ir.nodes[v]
		if !is64 {
			return (sn.op == irI32Shl || sn.op == irI32ShrU || sn.op == irI32ShrS) && e.ir.nodes[sn.arg1].op == irConstI32
		}
		return (sn.op == irI64Shl || sn.op == irI64ShrU || sn.op == irI64ShrS) && e.ir.nodes[sn.arg1].op == irConstI64
	}
	isIntCmpOp := func(op irOp) bool {
		return op == irI32Eqz || op == irI64Eqz || (op >= irI32Eq && op <= irI32GeU) || (op >= irI64Eq && op <= irI64GeU)
	}
	for _, bid := range e.ir.rpo {
		b := &e.ir.blocks[bid]
		prevEmit := railIRNoVal
		prevPrevEmit := railIRNoVal
		for _, nid := range b.nodes {
			nd := &e.ir.nodes[nid]
			if nd.dead || nd.remat || nd.op == irParam || nd.op == irPhi || nd.op == irNop || e.fused[nid] {
				continue
			}
			hasFusedArg := nd.op != irCall && nd.op != irCallIndirect &&
				((nd.arg0 != railIRNoVal && int(nd.arg0) < n && e.fused[nd.arg0]) ||
					(nd.arg1 != railIRNoVal && int(nd.arg1) < n && e.fused[nd.arg1]))
			if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg {
				switch nd.op {
				case irSelect:
					if prevEmit == nd.arg2 && e.useCount[prevEmit] == 1 {
						pn := &e.ir.nodes[prevEmit]
						if pn.op.isCompare() || irIsV128CondOp(pn) ||
							(pn.op == irI32And &&
								!(pn.arg0 != railIRNoVal && int(pn.arg0) < n && e.fused[pn.arg0]) &&
								!(pn.arg1 != railIRNoVal && int(pn.arg1) < n && e.fused[pn.arg1])) {
							e.fused[prevEmit] = true
						}
					}
				case irGCV6StructSet:
					if prevEmit == nd.arg0 && nd.imm32 == 0 && e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irGCV6ElemAddr {
						pn := &e.ir.nodes[prevEmit]
						sub := nd.sub &^ irMemFlagMask
						nSpill := 0
						if e.ir.nodes[pn.arg0].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[pn.arg1].physReg == regNone {
							nSpill++
						}
						if sub != irMemF32 && sub != irMemF64 && e.ir.nodes[nd.arg1].physReg == regNone && !(e.ir.nodes[nd.arg1].op.isConst() && e.ir.nodes[nd.arg1].imm64 == 0) {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irI32Add, irI32And, irI32Or, irI32Xor:
					if (prevEmit == nd.arg1 || prevEmit == nd.arg0) && isConstShift(prevEmit, false) {
						e.fused[prevEmit] = true
					} else if nd.op == irI32And && (prevEmit == nd.arg1 || prevEmit == nd.arg0) &&
						e.ir.nodes[prevEmit].op == irI64ShrU && isConstShift(prevEmit, true) {
						other := nd.arg0
						if prevEmit == nd.arg0 {
							other = nd.arg1
						}
						if other != railIRNoVal && int(other) < n && e.ir.nodes[other].op == irConstI32 {
							mask := uint64(uint32(e.ir.nodes[other].imm64))
							if mask != 0 && (mask&(mask+1)) == 0 {
								amt := uint8(e.ir.nodes[e.ir.nodes[prevEmit].arg1].imm64 & 63)
								width := uint8(bits.OnesCount64(mask))
								if amt+width <= 64 {
									e.fused[prevEmit] = true
								}
							}
						}
					} else if nd.op == irI32And && (prevEmit == nd.arg1 || prevEmit == nd.arg0) &&
						e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI32WrapI64 {
						e.fused[prevEmit] = true
						other := nd.arg0
						if prevEmit == nd.arg0 {
							other = nd.arg1
						}
						if other != railIRNoVal && int(other) < n && e.ir.nodes[other].op == irConstI32 {
							mask := uint64(uint32(e.ir.nodes[other].imm64))
							if mask != 0 && (mask&(mask+1)) == 0 {
								wsrc := e.ir.nodes[prevEmit].arg0
								if wsrc == prevPrevEmit && wsrc != railIRNoVal && !e.fused[wsrc] &&
									e.useCount[wsrc] == 1 && e.ir.nodes[wsrc].op == irI64ShrU && isConstShift(wsrc, true) {
									amt := uint8(e.ir.nodes[e.ir.nodes[wsrc].arg1].imm64 & 63)
									width := uint8(bits.OnesCount64(mask))
									if amt+width <= 64 {
										e.fused[wsrc] = true
									}
								}
							}
						}
					} else if (nd.op == irI32Or || nd.op == irI32And) && prevPrevEmit != railIRNoVal &&
						((nd.arg0 == prevPrevEmit && nd.arg1 == prevEmit) || (nd.arg0 == prevEmit && nd.arg1 == prevPrevEmit)) &&
						!e.fused[nd.arg0] && !e.fused[nd.arg1] &&
						e.useCount[nd.arg0] == 1 && e.useCount[nd.arg1] == 1 &&
						isIntCmpOp(e.ir.nodes[nd.arg0].op) && isIntCmpOp(e.ir.nodes[nd.arg1].op) &&
						(e.ir.nodes[nd.arg0].arg0 == railIRNoVal || !e.fused[e.ir.nodes[nd.arg0].arg0]) &&
						(e.ir.nodes[nd.arg0].arg1 == railIRNoVal || !e.fused[e.ir.nodes[nd.arg0].arg1]) &&
						(e.ir.nodes[nd.arg1].arg0 == railIRNoVal || !e.fused[e.ir.nodes[nd.arg1].arg0]) &&
						(e.ir.nodes[nd.arg1].arg1 == railIRNoVal || !e.fused[e.ir.nodes[nd.arg1].arg1]) {
						e.fused[nd.arg0] = true
						e.fused[nd.arg1] = true
					} else if nd.op == irI32Add && (prevEmit == nd.arg1 || prevEmit == nd.arg0) && e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI32Mul {
						pn := &e.ir.nodes[prevEmit]
						// Keep x*7 un-fused so irI32Mul emits 2-cycle (x<<3)-x instead of 4-cycle MADD.
						// Multipliers of the form (3|5|9)<<k ARE fused because tryEmitFusedALU
						// lowers add(base, x*((3|5|9)<<k)) into 2-cycle shifted-ADD+ADD!
						smallConstMul := false
						if pn.arg1 != railIRNoVal && e.ir.nodes[pn.arg1].op == irConstI32 && uint32(e.ir.nodes[pn.arg1].imm64) == 7 {
							smallConstMul = true
						}
						if !smallConstMul {
							other := nd.arg0
							if prevEmit == nd.arg0 {
								other = nd.arg1
							}
							nSpill := 0
							if e.ir.nodes[pn.arg0].physReg == regNone {
								nSpill++
							}
							if e.ir.nodes[pn.arg1].physReg == regNone {
								nSpill++
							}
							if e.ir.nodes[other].physReg == regNone {
								nSpill++
							}
							if nSpill <= 2 {
								e.fused[prevEmit] = true
							}
						}
					}
				case irI64Eq, irI64Ne, irI64LtS, irI64LeS, irI64GtS, irI64GeS, irI64LtU, irI64LeU, irI64GtU, irI64GeU:
					if prevEmit == nd.arg1 && int(prevEmit) < len(e.fused) && int(prevEmit) < len(e.useCount) &&
						e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI64ExtendI32S &&
						e.ir.nodes[prevEmit].arg0 != railIRNoVal {
						e.fused[prevEmit] = true
					}
				case irI64Add, irI64And, irI64Or, irI64Xor:
					if (prevEmit == nd.arg1 || prevEmit == nd.arg0) && isConstShift(prevEmit, true) {
						e.fused[prevEmit] = true
					} else if nd.op == irI64Add && (prevEmit == nd.arg1 || prevEmit == nd.arg0) && e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI64Mul {
						pn := &e.ir.nodes[prevEmit]
						m0, m1 := pn.arg0, pn.arg1
						if e.fused[m0] {
							m0 = e.ir.nodes[m0].arg0
						}
						if e.fused[m1] {
							m1 = e.ir.nodes[m1].arg0
						}
						other := nd.arg0
						if prevEmit == nd.arg0 {
							other = nd.arg1
						}
						nSpill := 0
						if e.ir.nodes[m0].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[m1].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[other].physReg == regNone {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irI32Sub:
					if prevEmit == nd.arg1 && isConstShift(prevEmit, false) {
						e.fused[prevEmit] = true
					} else if prevEmit == nd.arg0 && prevPrevEmit == nd.arg1 &&
						!e.fused[prevEmit] && !e.fused[prevPrevEmit] &&
						e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 &&
						e.ir.nodes[prevEmit].op == irI32Xor && e.ir.nodes[prevPrevEmit].op == irI32ShrS &&
						e.ir.nodes[prevPrevEmit].arg1 != railIRNoVal && e.ir.nodes[e.ir.nodes[prevPrevEmit].arg1].op == irConstI32 &&
						(e.ir.nodes[e.ir.nodes[prevPrevEmit].arg1].imm64&31) == 31 &&
						((e.ir.nodes[prevEmit].arg0 == e.ir.nodes[prevPrevEmit].arg0 && e.ir.nodes[prevEmit].arg1 == prevPrevEmit) ||
							(e.ir.nodes[prevEmit].arg1 == e.ir.nodes[prevPrevEmit].arg0 && e.ir.nodes[prevEmit].arg0 == prevPrevEmit)) &&
						e.ir.nodes[prevPrevEmit].arg0 != railIRNoVal && !e.fused[e.ir.nodes[prevPrevEmit].arg0] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					} else if prevEmit == nd.arg1 && e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI32Mul {
						pn := &e.ir.nodes[prevEmit]
						nSpill := 0
						if e.ir.nodes[pn.arg0].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[pn.arg1].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[nd.arg0].physReg == regNone {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irI64Sub:
					if prevEmit == nd.arg1 && isConstShift(prevEmit, true) {
						e.fused[prevEmit] = true
					} else if prevEmit == nd.arg0 && prevPrevEmit == nd.arg1 &&
						!e.fused[prevEmit] && !e.fused[prevPrevEmit] &&
						e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 &&
						e.ir.nodes[prevEmit].op == irI64Xor && e.ir.nodes[prevPrevEmit].op == irI64ShrS &&
						e.ir.nodes[prevPrevEmit].arg1 != railIRNoVal && e.ir.nodes[e.ir.nodes[prevPrevEmit].arg1].op == irConstI64 &&
						(e.ir.nodes[e.ir.nodes[prevPrevEmit].arg1].imm64&63) == 63 &&
						((e.ir.nodes[prevEmit].arg0 == e.ir.nodes[prevPrevEmit].arg0 && e.ir.nodes[prevEmit].arg1 == prevPrevEmit) ||
							(e.ir.nodes[prevEmit].arg1 == e.ir.nodes[prevPrevEmit].arg0 && e.ir.nodes[prevEmit].arg0 == prevPrevEmit)) &&
						e.ir.nodes[prevPrevEmit].arg0 != railIRNoVal && !e.fused[e.ir.nodes[prevPrevEmit].arg0] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					} else if prevEmit == nd.arg1 && e.useCount[prevEmit] == 1 && e.ir.nodes[prevEmit].op == irI64Mul &&
						!e.fused[e.ir.nodes[prevEmit].arg0] && !e.fused[e.ir.nodes[prevEmit].arg1] {
						pn := &e.ir.nodes[prevEmit]
						nSpill := 0
						if e.ir.nodes[pn.arg0].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[pn.arg1].physReg == regNone {
							nSpill++
						}
						if e.ir.nodes[nd.arg0].physReg == regNone {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				}
			}
			prevPrevEmit = prevEmit
			prevEmit = nid
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && !e.fused[b.termCond] {
			cnd := &e.ir.nodes[b.termCond]
			if (cnd.op == irI32Or || cnd.op == irI32And) && cnd.block == bid && e.useCount[b.termCond] == 1 &&
				prevEmit == b.termCond && cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal &&
				e.fused[cnd.arg0] && e.fused[cnd.arg1] &&
				isIntCmpOp(e.ir.nodes[cnd.arg0].op) && isIntCmpOp(e.ir.nodes[cnd.arg1].op) {
				e.fused[b.termCond] = true
			} else if (cnd.op.isCompare() || cnd.op == irI32And || irIsV128CondOp(cnd)) && cnd.block == bid && e.useCount[b.termCond] == 1 {
				arg1FusedSXTW := cnd.op >= irI64Eq && cnd.op <= irI64GeU &&
					cnd.arg1 != railIRNoVal && int(cnd.arg1) < len(e.fused) && e.fused[cnd.arg1] &&
					e.ir.nodes[cnd.arg1].op == irI64ExtendI32S
				hasFusedOp := (cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0]) ||
					(cnd.arg1 != railIRNoVal && int(cnd.arg1) < len(e.fused) && e.fused[cnd.arg1] && !arg1FusedSXTW)
				if !hasFusedOp {
					if prevEmit == b.termCond {
						e.fused[b.termCond] = true
					} else {
						// Non-adjacent compare->branch fusion: safe if no intervening op
						// calls or overwrites cnd.arg0/cnd.arg1's physical reg or spill slot.
						cndIdx := -1
						for idx := len(b.nodes) - 1; idx >= 0; idx-- {
							if b.nodes[idx] == b.termCond {
								cndIdx = idx
								break
							}
						}
						if cndIdx >= 0 {
							clobbersArg := func(mid uint16, m *irNode, av uint16) bool {
								if av == railIRNoVal || e.ir.nodes[av].op.isConst() {
									return false
								}
								an := &e.ir.nodes[av]
								if m.op == irCall || m.op == irCallIndirect || m.op == irGCV6StructAlloc || m.op == irGCV6ArrayAlloc {
									return true
								}
								if !m.op.hasResult() {
									return false
								}
								if an.physReg != regNone {
									return m.physReg == an.physReg && irIsFPBank(m.typ) == irIsFPBank(an.typ)
								}
								ahA := e.ir.altHomeOf(av)
								if ahA.kind != irAltNone {
									if m.physReg != regNone && m.physReg == ahA.reg {
										return true
									}
									return m.physReg == regNone && e.ir.altHomeOf(mid) == ahA
								}
								return an.homeSlot >= 0 && m.homeSlot == an.homeSlot && irIsFPBank(m.typ) == irIsFPBank(an.typ)
							}
							safe := true
							for idx := cndIdx + 1; idx < len(b.nodes); idx++ {
								mid := b.nodes[idx]
								mn := &e.ir.nodes[mid]
								if mn.dead || (mn.op.isConst() && mn.remat) || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[mid] {
									continue
								}
								if clobbersArg(mid, mn, cnd.arg0) || (cnd.op != irI32Eqz && cnd.op != irI64Eqz && !irIsV128CondOp(cnd) && clobbersArg(mid, mn, cnd.arg1)) {
									safe = false
									break
								}
							}
							if safe {
								e.fused[b.termCond] = true
							}
						}
					}
					// Fuse single-use irI32And(x, 1<<k) into fused irI32Eqz branch -> single TBZ/TBNZ.
					// Keep conservative node cap (<800) so 14-bit ±32KB TBZ/TBNZ never overflows into errRailIRFallback.
					if e.fused[b.termCond] && cnd.op == irI32Eqz && len(e.ir.nodes) < 800 &&
						cnd.arg0 != railIRNoVal && int(cnd.arg0) < n && !e.fused[cnd.arg0] && e.useCount[cnd.arg0] == 1 {
						andN := &e.ir.nodes[cnd.arg0]
						if !andN.dead && andN.op == irI32And && andN.block == bid &&
							(andN.arg0 == railIRNoVal || !e.fused[andN.arg0]) &&
							(andN.arg1 == railIRNoVal || !e.fused[andN.arg1]) {
							var srcID uint16
							var mask uint32
							if e.ir.nodes[andN.arg1].op == irConstI32 && !e.ir.nodes[andN.arg0].op.isConst() {
								srcID, mask = andN.arg0, uint32(e.ir.nodes[andN.arg1].imm64)
							} else if e.ir.nodes[andN.arg0].op == irConstI32 && !e.ir.nodes[andN.arg1].op.isConst() {
								srcID, mask = andN.arg1, uint32(e.ir.nodes[andN.arg0].imm64)
							}
							if mask != 0 && (mask&(mask-1)) == 0 {
								// Verify srcID is in a dedicated GP physReg and not clobbered between andN and block end.
								andIdx := -1
								for idx := len(b.nodes) - 1; idx >= 0; idx-- {
									if b.nodes[idx] == cnd.arg0 {
										andIdx = idx
										break
									}
								}
								if andIdx >= 0 {
									srcN := &e.ir.nodes[srcID]
									okSrc := srcN.physReg != regNone && !srcN.remat && !irIsFPBank(srcN.typ)
									for idx := andIdx + 1; okSrc && idx < len(b.nodes); idx++ {
										mid := b.nodes[idx]
										mn := &e.ir.nodes[mid]
										if mn.dead || (mn.op.isConst() && mn.remat) || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[mid] {
											continue
										}
										if mn.op == irCall || mn.op == irCallIndirect || mn.op == irGCV6StructAlloc || mn.op == irGCV6ArrayAlloc {
											okSrc = false
											break
										}
										if mn.op.hasResult() && mn.physReg == srcN.physReg && !irIsFPBank(mn.typ) {
											okSrc = false
											break
										}
									}
									if okSrc {
										e.fused[cnd.arg0] = true
									}
								}
							}
						}
					}
				}
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal &&
			int(b.termCond) < len(e.fused) && e.fused[b.termCond] {
			cnd := &e.ir.nodes[b.termCond]
			if cnd.op >= irI64Eq && cnd.op <= irI64GeU && cnd.arg1 != railIRNoVal &&
				int(cnd.arg1) < len(e.fused) && int(cnd.arg1) < len(e.useCount) &&
				!e.fused[cnd.arg1] && e.useCount[cnd.arg1] == 1 && prevEmit == cnd.arg1 &&
				e.ir.nodes[cnd.arg1].op == irI64ExtendI32S && e.ir.nodes[cnd.arg1].arg0 != railIRNoVal {
				e.fused[cnd.arg1] = true
			}
		}
		// Flag-only compare elision: if a non-fused compare in this block is used
		// exclusively as the condition (arg2) of one or more irSelects in the same
		// block, and all intervening emitted nodes preserve NZCV flags without
		// starting a new compare/select condition, skip materializing CSET.
		for idx, nid := range b.nodes {
			nd := &e.ir.nodes[nid]
			isAnd := nd.op == irI32And &&
				!(nd.arg0 != railIRNoVal && int(nd.arg0) < n && e.fused[nd.arg0]) &&
				!(nd.arg1 != railIRNoVal && int(nd.arg1) < n && e.fused[nd.arg1])
			if nd.dead || e.fused[nid] || (!nd.op.isCompare() && !isAnd) || e.useCount[nid] == 0 {
				continue
			}
			usesFound := 0
			ok := true
			firstNext := true
			for j := idx + 1; j < len(b.nodes); j++ {
				mid := b.nodes[j]
				mn := &e.ir.nodes[mid]
				if mn.dead || (mn.op.isConst() && mn.remat) || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[mid] {
					continue
				}
				if firstNext && nd.op.isCompare() && mn.op == irI32Eqz && mn.arg0 == nid {
					usesFound++
					if usesFound != int(e.useCount[nid]) {
						ok = false
					}
					break
				}
				firstNext = false
				if mn.op == irSelect {
					if (mn.arg2 == nid || (mn.arg2 != railIRNoVal && int(mn.arg2) < n && e.fused[mn.arg2] &&
						e.ir.nodes[mn.arg2].op == irI32Eqz && e.ir.nodes[mn.arg2].arg0 == nid)) &&
						mn.arg0 != nid && mn.arg1 != nid {
						usesFound++
						if usesFound == int(e.useCount[nid]) {
							break
						}
						continue
					}
					ok = false
					break
				}
				// A fused compare chain re-emits CMP/CCMP at this node and
				// clobbers the flags expected by the select.
				fusedCmpArg := func(v uint16) bool {
					if v == railIRNoVal || int(v) >= len(e.fused) || !e.fused[v] {
						return false
					}
					op := e.ir.nodes[v].op
					return op.isCompare() || op == irI32And || op == irI32Or || op == irI32Eqz || op == irI64Eqz
				}
				fusedCmp := mn.op != irSelect && (fusedCmpArg(mn.arg0) || fusedCmpArg(mn.arg1) || fusedCmpArg(mn.arg2) ||
					((mn.op == irI32Sub || mn.op == irI64Sub) &&
						mn.arg0 != railIRNoVal && mn.arg1 != railIRNoVal &&
						int(mn.arg0) < n && int(mn.arg1) < n &&
						e.fused[mn.arg0] && e.fused[mn.arg1]))
				aluSetsFlags := (mn.op == irI32Add || mn.op == irI64Add || mn.op == irI32Sub || mn.op == irI64Sub) && mn.sub&irAluNeedOF != 0
				if mn.op.isCompare() || fusedCmp || aluSetsFlags || !irOpPreservesFlags(mn.op, e.f.guardMode) ||
					(mn.op == irGCV6StructSet && mn.sub&irMemRefBarrierFlag != 0) {
					ok = false
					break
				}
			}
			if ok && usesFound < int(e.useCount[nid]) && b.term == irTermBranch && b.termCond != railIRNoVal {
				tc := b.termCond
				if tc == nid {
					usesFound++
				} else if int(tc) < len(e.fused) && e.fused[tc] {
					if e.ir.nodes[tc].op == irI32Eqz {
						if e.ir.nodes[tc].arg0 == nid {
							usesFound++
						} else if e.ir.nodes[tc].arg0 != railIRNoVal && int(e.ir.nodes[tc].arg0) < len(e.fused) && e.fused[e.ir.nodes[tc].arg0] {
							tc = e.ir.nodes[tc].arg0
						}
					}
					if sn := &e.ir.nodes[tc]; sn.op == irSelect && sn.arg2 == nid && sn.arg0 != nid && sn.arg1 != nid &&
						!(sn.arg0 != railIRNoVal && int(sn.arg0) < len(e.fused) && e.fused[sn.arg0]) {
						usesFound++
					} else if (sn.op == irI32And || sn.op == irI32Or) &&
						sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal &&
						int(sn.arg0) < len(e.fused) && int(sn.arg1) < len(e.fused) &&
						e.fused[sn.arg0] && e.fused[sn.arg1] {
						isZeroTestOfNid := func(argID uint16) bool {
							an := &e.ir.nodes[argID]
							if an.op == irI32Eqz && an.arg0 == nid {
								return true
							}
							if (an.op == irI32Eq || an.op == irI32Ne) && an.arg0 == nid &&
								an.arg1 != railIRNoVal && e.ir.nodes[an.arg1].op == irConstI32 && e.ir.nodes[an.arg1].imm64 == 0 {
								return true
							}
							return false
						}
						// Must not be consumed by tryEmitUnsignedRangeCheck / tryEmitSignedRangeCheck
						// (those only match compares of a value against non-zero bounds or both bounds,
						// never irI32Eqz, and for irI32Eq/Ne against 0 they return false).
						otherNotUsesNid := func(argID uint16) bool {
							if argID == nid {
								return false
							}
							an := &e.ir.nodes[argID]
							return an.arg0 != nid && an.arg1 != nid && an.arg2 != nid
						}
						if isZeroTestOfNid(sn.arg0) && otherNotUsesNid(sn.arg1) {
							usesFound++
						} else if isZeroTestOfNid(sn.arg1) && otherNotUsesNid(sn.arg0) {
							a0n := &e.ir.nodes[sn.arg0]
							a0HasFused := (a0n.arg0 != railIRNoVal && int(a0n.arg0) < len(e.fused) && e.fused[a0n.arg0]) ||
								(a0n.arg1 != railIRNoVal && int(a0n.arg1) < len(e.fused) && e.fused[a0n.arg1])
							if !a0HasFused && a0n.op != irI32And && a0n.op != irI32Or {
								usesFound++
							}
						}
					}
				}
			}
			if ok && usesFound == int(e.useCount[nid]) {
				if e.flagsOnly == nil {
					e.flagsOnly = irArenaMake[bool](e.ir.tmpArena, n)
				}
				e.flagsOnly[nid] = true
			}
		}
	}
}

func irShiftKindAndAmt(sn *irNode, imm uint64, is64 bool) (a64.RegShift, uint8) {
	var sh uint8
	if is64 {
		sh = uint8(imm & 63)
	} else {
		sh = uint8(imm & 31)
	}
	switch sn.op {
	case irI32Shl, irI64Shl:
		return a64.RegShiftLSL, sh
	case irI32ShrU, irI64ShrU:
		return a64.RegShiftLSR, sh
	case irI32Rotr, irI64Rotr:
		return a64.RegShiftROR, sh
	case irI32Rotl:
		return a64.RegShiftROR, (32 - sh) & 31
	case irI64Rotl:
		return a64.RegShiftROR, (64 - sh) & 63
	default:
		return a64.RegShiftASR, sh
	}
}

// tryEmitFusedALU emits ARM64 shifted-register ALU or MADD/MSUB if either operand
// is a fused shift or multiply node.
// tryEmitEarlyCcmpBeforeAdd breaks the serial dependency between a conditional
// recurrence update `x_new = x_old + select(K, other, c2)` and a fused branch
// exit `c2 && (x_new == C)` (for both i32 and i64) when CPU flags already hold
// `c2`. Because `c2 => (x_old + K == C <=> x_old == C - K)` is bit-exact in
// modular arithmetic, emitting `CCMP x_old, #(C-K), nzcv, c2CC` immediately
// BEFORE `ADD x_new, x_old, delta` lets CCMP execute in parallel with CSINV/CSEL
// while ADD preserves NZCV flags for the immediately following B.cond!
func (e *irEmitter) tryEmitEarlyCcmpBeforeAdd(nd *irNode) bool {
	if !e.flagsBoolValid || e.curEmitNode == railIRNoVal || (nd.op != irI32Add && nd.op != irI64Add) {
		return false
	}
	is64 := nd.op == irI64Add
	addID := e.curEmitNode
	b := &e.ir.blocks[nd.block]
	if b.term != irTermBranch || b.termCond == railIRNoVal || !e.fused[b.termCond] {
		return false
	}
	tc := &e.ir.nodes[b.termCond]
	if tc.dead {
		return false
	}
	// Require addID to be the last emitted non-fused node in b.nodes so nothing
	// clobbers NZCV flags between ADD and emitBlockTerminator.
	for i := len(b.nodes) - 1; i >= 0; i-- {
		nid := b.nodes[i]
		if nid == addID {
			break
		}
		mn := &e.ir.nodes[nid]
		if mn.dead || (mn.op.isConst() && mn.remat) || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[nid] {
			continue
		}
		return false
	}
	// Match fused terminator condition testing `c2` and `addID == targetC`:
	// 1) irSelect(addID, constF, c2ID) (i32, or irI32Eqz wrapping it) -> CcmpImm(rXOld, -k, nzcv, c2CC)
	// 2) irI32And(c2ID, eqz/eq(addID, targetC))
	var c2ID uint16
	var targetC uint64
	var nzcv uint8
	var resCC a64.Cond
	selNode := tc
	inverted := false
	if tc.op == irI32Eqz && tc.arg0 != railIRNoVal && int(tc.arg0) < len(e.fused) && e.fused[tc.arg0] && e.ir.nodes[tc.arg0].op == irSelect {
		selNode = &e.ir.nodes[tc.arg0]
		inverted = true
	}
	if !is64 && selNode.op == irSelect && selNode.arg0 == addID && selNode.arg1 != railIRNoVal && e.ir.nodes[selNode.arg1].op == irConstI32 && selNode.arg2 == e.flagsBoolNode {
		c2ID = selNode.arg2
		targetC = 0
		nzcv = 0
		if e.ir.nodes[selNode.arg1].imm64 == 0 {
			nzcv = 4
		}
		resCC = a64.CondNE
		if inverted {
			resCC = a64.CondEQ
		}
	} else if tc.op == irI32And && tc.arg0 != railIRNoVal && tc.arg1 != railIRNoVal {
		var cmpNewID uint16
		if tc.arg0 == e.flagsBoolNode {
			c2ID, cmpNewID = tc.arg0, tc.arg1
		} else if tc.arg1 == e.flagsBoolNode {
			c2ID, cmpNewID = tc.arg1, tc.arg0
		} else {
			return false
		}
		if !e.fused[cmpNewID] {
			return false
		}
		cn := &e.ir.nodes[cmpNewID]
		if !is64 {
			if cn.op == irI32Eqz && cn.arg0 == addID {
				targetC = 0
			} else if cn.op == irI32Eq {
				if cn.arg0 == addID && cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irConstI32 {
					targetC = uint64(uint32(e.ir.nodes[cn.arg1].imm64))
				} else if cn.arg1 == addID && cn.arg0 != railIRNoVal && e.ir.nodes[cn.arg0].op == irConstI32 {
					targetC = uint64(uint32(e.ir.nodes[cn.arg0].imm64))
				} else {
					return false
				}
			} else {
				return false
			}
		} else {
			if cn.op == irI64Eqz && cn.arg0 == addID {
				targetC = 0
			} else if cn.op == irI64Eq {
				if cn.arg0 == addID && cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irConstI64 {
					targetC = e.ir.nodes[cn.arg1].imm64
				} else if cn.arg1 == addID && cn.arg0 != railIRNoVal && e.ir.nodes[cn.arg0].op == irConstI64 {
					targetC = e.ir.nodes[cn.arg0].imm64
				} else {
					return false
				}
			} else {
				return false
			}
		}
		nzcv = 0
		resCC = a64.CondEQ
	} else {
		return false
	}
	// Check whether one operand of add is a select(K, other, c2ID) with constant K.
	wantTyp := mtI32
	wantConstOp := irConstI32
	if is64 {
		wantTyp = mtI64
		wantConstOp = irConstI64
	}
	matchDelta := func(deltaID, xOldID uint16) (uint64, bool) {
		if deltaID == railIRNoVal || xOldID == railIRNoVal || e.ir.nodes[xOldID].op.isConst() {
			return 0, false
		}
		dn := &e.ir.nodes[deltaID]
		if dn.dead || dn.op != irSelect || dn.typ != wantTyp || dn.arg2 != c2ID {
			return 0, false
		}
		if dn.arg0 != railIRNoVal && e.ir.nodes[dn.arg0].op == wantConstOp {
			if is64 {
				return e.ir.nodes[dn.arg0].imm64, true
			}
			return uint64(uint32(e.ir.nodes[dn.arg0].imm64)), true
		}
		return 0, false
	}
	var xOldID, deltaID uint16
	var k uint64
	if kv, ok := matchDelta(nd.arg1, nd.arg0); ok {
		xOldID, deltaID, k = nd.arg0, nd.arg1, kv
	} else if kv, ok := matchDelta(nd.arg0, nd.arg1); ok {
		xOldID, deltaID, k = nd.arg1, nd.arg0, kv
	} else {
		return false
	}
	var wantImm uint64
	if is64 {
		wantImm = targetC - k
	} else {
		wantImm = uint64(uint32(targetC) - uint32(k))
	}
	if wantImm > 31 {
		return false
	}
	c2CC := e.flagsBoolCond
	rXOld := e.loadGP(xOldID, X1)
	rDelta := e.loadGP(deltaID, X17)
	d := e.destGP(nd, X1)
	e.f.a.CcmpImm(rXOld, uint8(wantImm), nzcv, c2CC, !is64)
	if is64 {
		e.f.a.Add64(d, rXOld, rDelta)
	} else {
		e.f.a.Add32(d, rXOld, rDelta)
	}
	e.commitGP(nd, d)
	e.flagsBoolValid = true
	e.flagsBoolNode = b.termCond
	e.flagsBoolCond = resCC
	return true
}

func (e *irEmitter) tryEmitFusedALU(nd *irNode) bool {
	a := e.f.a
	is64 := nd.typ == mtI64
	w32 := !is64
	comm := nd.op != irI32Sub && nd.op != irI64Sub

	if (nd.op == irI32Or || nd.op == irI32And) && e.fused[nd.arg0] && e.fused[nd.arg1] &&
		e.ir.nodes[nd.arg0].op.isCompare() && e.ir.nodes[nd.arg1].op.isCompare() {
		a0, a1 := nd.arg0, nd.arg1
		if e.preferSwapCmpForCCMP(a0, a1) {
			a0, a1 = a1, a0
		}
		cc1 := e.emitCompareToFlags(a0)
		var cc a64.Cond
		if nd.op == irI32Or {
			cc = e.emitCondCompareToFlags(a1, cc1^1, true)
		} else {
			cc = e.emitCondCompareToFlags(a1, cc1, false)
		}
		if e.flagsOnly == nil || !e.flagsOnly[e.curEmitNode] {
			d := e.destGP(nd, X1)
			a.Cset32(d, cc)
			e.commitGP(nd, d)
		}
		if e.curEmitNode != railIRNoVal {
			e.flagsBoolValid = true
			e.flagsBoolNode = e.curEmitNode
			e.flagsBoolCond = cc
		}
		return true
	}

	if (nd.op == irI32Or || nd.op == irI64Or) && e.fused[nd.arg0] && e.fused[nd.arg1] {
		s0, s1 := &e.ir.nodes[nd.arg0], &e.ir.nodes[nd.arg1]
		var hiID, loID uint16
		var shRight uint8
		if !is64 {
			if s0.op == irI32Shl && s1.op == irI32ShrU {
				hiID, loID = s0.arg0, s1.arg0
				shRight = uint8(e.ir.nodes[s1.arg1].imm64) & 31
			} else if s1.op == irI32Shl && s0.op == irI32ShrU {
				hiID, loID = s1.arg0, s0.arg0
				shRight = uint8(e.ir.nodes[s0.arg1].imm64) & 31
			}
		} else {
			if s0.op == irI64Shl && s1.op == irI64ShrU {
				hiID, loID = s0.arg0, s1.arg0
				shRight = uint8(e.ir.nodes[s1.arg1].imm64) & 63
			} else if s1.op == irI64Shl && s0.op == irI64ShrU {
				hiID, loID = s1.arg0, s0.arg0
				shRight = uint8(e.ir.nodes[s0.arg1].imm64) & 63
			}
		}
		if shRight != 0 {
			rHi := e.loadGP(hiID, X1)
			rLo := e.loadGP2(loID, rHi)
			d := e.destGP(nd, X1)
			a.Extr(d, rHi, rLo, shRight, w32)
			e.commitGP(nd, d)
			return true
		}
	}

	shID := railIRNoVal
	otherID := railIRNoVal
	if e.fused[nd.arg1] {
		shID, otherID = nd.arg1, nd.arg0
	} else if comm && e.fused[nd.arg0] {
		shID, otherID = nd.arg0, nd.arg1
	}
	if shID == railIRNoVal {
		return false
	}
	pn := &e.ir.nodes[shID]
	if pn.op == irI32Mul || pn.op == irI64Mul {
		// Load X1 and X17 before X16 so large-delta remat materialization into X17
		// (which uses X16 as scratch) can never clobber an already-loaded operand.
		scratch := [3]Reg{X1, X17, X16}
		si := 0
		loadSafe := func(v uint16) Reg {
			if e.ir.nodes[v].physReg != regNone {
				return e.ir.nodes[v].physReg
			}
			r := scratch[si]
			si++
			if r == X16 {
				e.clobberX16()
			}
			return e.loadGP(v, r)
		}
		m0, m1 := pn.arg0, pn.arg1
		f0 := is64 && m0 != railIRNoVal && int(m0) < len(e.fused) && e.fused[m0]
		f1 := is64 && m1 != railIRNoVal && int(m1) < len(e.fused) && e.fused[m1]
		isS32Mul := f0 && e.ir.nodes[m0].op == irI64ExtendI32S
		if f0 {
			m0 = e.ir.nodes[m0].arg0
		}
		if f1 {
			m1 = e.ir.nodes[m1].arg0
		}
		if !f0 && !f1 {
			// Strength-reduce add/sub(other, mul(x, (3|5|9) << k)) into 2-cycle
			// shifted-ADD + shifted-ADD/SUB (no immediate load, no 4-cycle MADD!).
			var xID uint16 = railIRNoVal
			var cVal uint64
			if is64 {
				if e.ir.nodes[m1].op == irConstI64 {
					xID, cVal = m0, e.ir.nodes[m1].imm64
				} else if e.ir.nodes[m0].op == irConstI64 {
					xID, cVal = m1, e.ir.nodes[m0].imm64
				}
			} else {
				if e.ir.nodes[m1].op == irConstI32 {
					xID, cVal = m0, uint64(uint32(e.ir.nodes[m1].imm64))
				} else if e.ir.nodes[m0].op == irConstI32 {
					xID, cVal = m1, uint64(uint32(e.ir.nodes[m0].imm64))
				}
			}
			if xID != railIRNoVal && cVal > 0 {
				tz := uint8(bits.TrailingZeros64(cVal))
				odd := cVal >> tz
				maxTz := uint8(31)
				if is64 {
					maxTz = 63
				}
				if tz <= maxTz && (odd == 3 || odd == 5 || odd == 9) {
					sh := uint8(1)
					if odd == 5 {
						sh = 2
					} else if odd == 9 {
						sh = 3
					}
					rX := loadSafe(xID)
					rA := loadSafe(otherID)
					e.clobberX16()
					a.AddShiftedReg(X16, rX, rX, a64.RegShiftLSL, sh, w32)
					d := e.destGP(nd, X1)
					if nd.op == irI32Sub || nd.op == irI64Sub {
						a.SubShiftedReg(d, rA, X16, a64.RegShiftLSL, tz, w32)
					} else {
						a.AddShiftedReg(d, rA, X16, a64.RegShiftLSL, tz, w32)
					}
					e.commitGP(nd, d)
					return true
				}
			}
		}
		rN := loadSafe(m0)
		rM := loadSafe(m1)
		rA := loadSafe(otherID)
		d := e.destGP(nd, X16)
		if d == X16 {
			e.clobberX16()
		}
		if nd.op == irI32Sub || nd.op == irI64Sub {
			if is64 {
				a.Msub64(d, rN, rM, rA)
			} else {
				a.Msub32(d, rN, rM, rA)
			}
		} else {
			if is64 {
				if f0 || f1 {
					if isS32Mul {
						a.Smaddl(d, rN, rM, rA)
					} else {
						a.Umaddl(d, rN, rM, rA)
					}
				} else {
					a.Madd64(d, rN, rM, rA)
				}
			} else {
				a.Madd32(d, rN, rM, rA)
			}
		}
		e.commitGP(nd, d)
		return true
	}
	// Bitwise-not fusion: d = other &/~|/^ (~x) -> BIC / ORN / EON!
	if (pn.op == irI32Xor || pn.op == irI64Xor) &&
		(nd.op == irI32And || nd.op == irI32Or || nd.op == irI32Xor ||
			nd.op == irI64And || nd.op == irI64Or || nd.op == irI64Xor) {
		var xID uint16
		if e.ir.nodes[pn.arg1].op.isConst() {
			xID = pn.arg0
		} else {
			xID = pn.arg1
		}
		rOther := e.loadGP(otherID, X1)
		rNotSrc := e.loadGP(xID, X17)
		d := e.destGP(nd, X16)
		if d == X16 {
			e.clobberX16()
		}
		switch nd.op {
		case irI32And, irI64And:
			a.BicReg(d, rOther, rNotSrc, w32)
		case irI32Or, irI64Or:
			a.OrnReg(d, rOther, rNotSrc, w32)
		case irI32Xor, irI64Xor:
			a.EonReg(d, rOther, rNotSrc, w32)
		}
		e.commitGP(nd, d)
		return true
	}
	// CSINC fusion: add(other, cmp(a, b)) -> cmp a, b; cinc d, other, cc.
	if nd.op == irI32Add && pn.op.isCompare() {
		cc := e.emitCompareToFlags(shID)
		rOther := e.loadGP(otherID, X16)
		if rOther == X16 {
			e.clobberX16()
		}
		d := e.destGP(nd, X1)
		a.Csinc32(d, rOther, rOther, cc^1)
		e.commitGP(nd, d)
		return true
	}
	// UBFX bitfield extract or zero-cost wrap elimination through i32.wrap_i64:
	//   ((x64 >> #amt) as i32) & ((1<<w)-1) -> single 64-bit UBFX!
	//   (x64 as i32) & y -> single 32-bit AND (no `mov w, w`).
	if nd.op == irI32And && pn.op == irI32WrapI64 {
		oNd := &e.ir.nodes[otherID]
		if pn.arg0 != railIRNoVal && int(pn.arg0) < len(e.fused) && e.fused[pn.arg0] {
			shNd := &e.ir.nodes[pn.arg0]
			if shNd.op == irI64ShrU && oNd.op == irConstI32 {
				mask := uint64(uint32(oNd.imm64))
				if mask != 0 && (mask&(mask+1)) == 0 {
					amt := uint8(e.ir.nodes[shNd.arg1].imm64 & 63)
					width := uint8(bits.OnesCount64(mask))
					if amt+width <= 64 {
						rShiftBase := e.loadGP(shNd.arg0, X17)
						d := e.destGP(nd, X16)
						if d == X16 {
							e.clobberX16()
						}
						a.Ubfx(d, rShiftBase, amt, width, false)
						e.commitGP(nd, d)
						return true
					}
				}
			}
		}
		rSrc := e.loadGP(pn.arg0, X16)
		if rSrc == X16 {
			e.clobberX16()
		}
		d := e.destGP(nd, X16)
		if d == X16 {
			e.clobberX16()
		}
		if oNd.op == irConstI32 {
			imm := uint32(oNd.imm64)
			if a.AndImm32(d, rSrc, imm) {
				e.commitGP(nd, d)
				return true
			}
		}
		rOther := e.loadGP(otherID, X17)
		a.And32(d, rSrc, rOther)
		e.commitGP(nd, d)
		return true
	}
	// UBFX bitfield extract: ((x >> #amt) & ((1<<w)-1)) -> single UBFX instruction!
	if (nd.op == irI32And || nd.op == irI64And) && (pn.op == irI32ShrU || pn.op == irI64ShrU) {
		oNd := &e.ir.nodes[otherID]
		if (nd.op == irI32And && oNd.op == irConstI32) || (nd.op == irI64And && oNd.op == irConstI64) {
			mask := oNd.imm64
			useW32 := w32 && pn.op == irI32ShrU
			maxBits := uint8(64)
			if useW32 {
				mask = uint64(uint32(mask))
				maxBits = 32
			} else if w32 {
				mask = uint64(uint32(mask))
			}
			if mask != 0 && (mask&(mask+1)) == 0 {
				_, amt := irShiftKindAndAmt(pn, e.ir.nodes[pn.arg1].imm64, !useW32)
				width := uint8(bits.OnesCount64(mask))
				if amt+width <= maxBits {
					rShiftBase := e.loadGP(pn.arg0, X17)
					d := e.destGP(nd, X16)
					if d == X16 {
						e.clobberX16()
					}
					a.Ubfx(d, rShiftBase, amt, width, useW32)
					e.commitGP(nd, d)
					return true
				}
			}
		}
	}
	// Shifted-register ALU: d = other op (shiftBase SHIFT #k)
	// Load rOther into X1 so large-delta remat into X17 (which may scratch X16) cannot clobber rOther.
	rOther := e.loadGP(otherID, X1)
	rShiftBase := e.loadGP(pn.arg0, X17)
	kind, amt := irShiftKindAndAmt(pn, e.ir.nodes[pn.arg1].imm64, is64)
	d := e.destGP(nd, X16)
	if d == X16 {
		e.clobberX16()
	}
	switch nd.op {
	case irI32Add, irI64Add:
		a.AddShiftedReg(d, rOther, rShiftBase, kind, amt, w32)
	case irI32Sub, irI64Sub:
		a.SubShiftedReg(d, rOther, rShiftBase, kind, amt, w32)
	case irI32And, irI64And:
		a.AndShiftedReg(d, rOther, rShiftBase, kind, amt, w32)
	case irI32Or, irI64Or:
		a.OrrShiftedReg(d, rOther, rShiftBase, kind, amt, w32)
	case irI32Xor, irI64Xor:
		a.EorShiftedReg(d, rOther, rShiftBase, kind, amt, w32)
	default:
		return false
	}
	e.commitGP(nd, d)
	return true
}

func nzcvForCond(cc a64.Cond, wantTrue bool) uint8 {
	if !wantTrue {
		cc ^= 1
	}
	switch cc {
	case a64.CondEQ:
		return 4 // Z=1
	case a64.CondNE:
		return 0 // Z=0
	case a64.CondMI:
		return 8 // N=1
	case a64.CondPL:
		return 0 // N=0
	case a64.CondLT:
		return 8 // N=1,V=0
	case a64.CondGE:
		return 0 // N=0,V=0
	case a64.CondLE:
		return 4 // Z=1
	case a64.CondGT:
		return 0 // Z=0,N=0,V=0
	case a64.CondCC:
		return 0 // C=0
	case a64.CondCS:
		return 2 // C=1
	case a64.CondLS:
		return 4 // Z=1
	case a64.CondHI:
		return 2 // C=1,Z=0
	default:
		return 0
	}
}

func (e *irEmitter) emitCondCompareToFlags(v uint16, gateCC a64.Cond, wantTrueIfSkipped bool) a64.Cond {
	e.clobberFlags()
	nd := &e.ir.nodes[v]
	var cc a64.Cond
	w32 := true
	switch nd.op {
	case irI32Eqz:
		cc = a64.CondEQ
		r0 := e.loadGP(nd.arg0, X1)
		e.f.a.CcmpImm(r0, 0, nzcvForCond(cc, wantTrueIfSkipped), gateCC, true)
		return cc
	case irI64Eqz:
		cc = a64.CondEQ
		r0 := e.loadGP(nd.arg0, X1)
		e.f.a.CcmpImm(r0, 0, nzcvForCond(cc, wantTrueIfSkipped), gateCC, false)
		return cc
	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge:
		cc = irFloatCond(nd.op)
		r0 := e.loadFP(nd.arg0, 1)
		r1 := e.loadFP(nd.arg1, 15)
		e.f.a.Fccmp(r0, r1, nzcvForCond(cc, wantTrueIfSkipped), gateCC, false)
		return cc
	case irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		cc = irFloatCond(nd.op)
		r0 := e.loadFP(nd.arg0, 1)
		r1 := e.loadFP(nd.arg1, 15)
		e.f.a.Fccmp(r0, r1, nzcvForCond(cc, wantTrueIfSkipped), gateCC, true)
		return cc
	case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		w32 = false
		cc = irIntCond(nd.op)
	default:
		cc = irIntCond(nd.op)
	}
	nzcv := nzcvForCond(cc, wantTrueIfSkipped)
	r0 := e.loadGP(nd.arg0, X1)
	bNd := &e.ir.nodes[nd.arg1]
	if bNd.op.isConst() {
		if w32 {
			imm := uint32(bNd.imm64)
			if imm <= 31 {
				e.f.a.CcmpImm(r0, uint8(imm), nzcv, gateCC, true)
				return cc
			}
			// Transform <u 32 -> <=u 31 and >=u 32 -> >u 31 to fit CCMP's 5-bit immediate.
			if imm == 32 && (nd.op == irI32LtU || nd.op == irI32GeU) {
				cc2 := a64.CondLS
				if nd.op == irI32GeU {
					cc2 = a64.CondHI
				}
				e.f.a.CcmpImm(r0, 31, nzcvForCond(cc2, wantTrueIfSkipped), gateCC, true)
				return cc2
			}
		} else if bNd.imm64 <= 31 {
			e.f.a.CcmpImm(r0, uint8(bNd.imm64), nzcv, gateCC, false)
			return cc
		}
	}
	if !w32 && int(nd.arg1) < len(e.fused) && e.fused[nd.arg1] && bNd.op == irI64ExtendI32S {
		rSrc := e.loadGP2(bNd.arg0, r0)
		e.clobberGP(X17)
		e.f.a.Sxtw(X17, rSrc)
		e.f.a.CcmpReg(r0, X17, nzcv, gateCC, false)
		return cc
	}
	r1 := e.loadGP2(nd.arg1, r0)
	e.f.a.CcmpReg(r0, r1, nzcv, gateCC, w32)
	return cc
}

func (e *irEmitter) emitCmpRegCached(r0, r1 Reg, is64 bool, cc a64.Cond) a64.Cond {
	if e.flagsValid && e.flagsIs64 == is64 && !e.flagsIsImm {
		if e.flagsLHS == r0 && e.flagsRHS == r1 {
			return cc
		}
		if e.flagsLHS == r1 && e.flagsRHS == r0 {
			return swapIntCond(cc)
		}
	}
	if is64 {
		e.f.a.CmpReg64(r0, r1)
	} else {
		e.f.a.CmpReg32(r0, r1)
	}
	e.flagsBoolValid = false
	if isCacheableFlagReg(r0) && isCacheableFlagReg(r1) {
		e.flagsValid = true
		e.flagsIs64 = is64
		e.flagsIsImm = false
		e.flagsLHS = r0
		e.flagsRHS = r1
		e.flagsImm = 0
	} else {
		e.flagsValid = false
	}
	return cc
}

func (e *irEmitter) emitCmpImmCached(r0 Reg, imm uint32, is64, lsl12 bool) {
	if e.flagsValid && e.flagsIs64 == is64 && e.flagsIsImm && e.flagsLHS == r0 && e.flagsImm == imm {
		return
	}
	if is64 {
		if lsl12 {
			e.f.a.CmpImm64LSL12(r0, imm)
		} else {
			e.f.a.CmpImm64(r0, imm)
		}
	} else {
		if lsl12 {
			e.f.a.CmpImm32LSL12(r0, imm)
		} else {
			e.f.a.CmpImm32(r0, imm)
		}
	}
	e.flagsBoolValid = false
	if isCacheableFlagReg(r0) {
		e.flagsValid = true
		e.flagsIs64 = is64
		e.flagsIsImm = true
		e.flagsLHS = r0
		e.flagsRHS = regNone
		e.flagsImm = imm
	} else {
		e.flagsValid = false
	}
}

// tryEmitUnsignedRangeCheck strength-reduces:
//   - isOr=false: (x >= lo) && (x <= hi)
//   - isOr=true:  (x < lo)  || (x > hi)   (De Morgan dual)
//
// into either:
//   - (x >> shift) ==/!= (lo >> shift) for aligned power-of-2 ranges (e.g. 0xd800..0xdfff), or
//   - uint32(x - lo) <=/> (hi - lo) when lo and (hi - lo) fit ARM64 immediates.
func (e *irEmitter) tryEmitUnsignedRangeCheck(aID, bID uint16, isOr bool) (a64.Cond, bool) {
	a, b := &e.ir.nodes[aID], &e.ir.nodes[bID]
	extractLower := func(n *irNode) (uint16, uint32, bool) {
		if n.arg1 == railIRNoVal || e.ir.nodes[n.arg1].op != irConstI32 {
			return 0, 0, false
		}
		c := uint32(e.ir.nodes[n.arg1].imm64)
		if !isOr {
			switch n.op {
			case irI32GeU:
				return n.arg0, c, true
			case irI32GtU:
				if c == 0xFFFFFFFF {
					return 0, 0, false
				}
				return n.arg0, c + 1, true
			}
		} else {
			switch n.op {
			case irI32LtU:
				return n.arg0, c, true
			case irI32LeU:
				if c == 0xFFFFFFFF {
					return 0, 0, false
				}
				return n.arg0, c + 1, true
			}
		}
		return 0, 0, false
	}
	extractUpper := func(n *irNode) (uint16, uint32, bool) {
		if n.arg1 == railIRNoVal || e.ir.nodes[n.arg1].op != irConstI32 {
			return 0, 0, false
		}
		c := uint32(e.ir.nodes[n.arg1].imm64)
		if !isOr {
			switch n.op {
			case irI32LeU:
				return n.arg0, c, true
			case irI32LtU:
				if c == 0 {
					return 0, 0, false
				}
				return n.arg0, c - 1, true
			}
		} else {
			switch n.op {
			case irI32GtU:
				return n.arg0, c, true
			case irI32GeU:
				if c == 0 {
					return 0, 0, false
				}
				return n.arg0, c - 1, true
			}
		}
		return 0, 0, false
	}
	// Single-bit power-of-2 dual-compare (32-bit and 64-bit, commutative):
	//   (x == C1) || (x == C2)  <=>  (x & ^diff) == (C1 & ^diff)  when diff = C1^C2 is a power of 2
	//   (x != C1) && (x != C2)  <=>  (x & ^diff) != (C1 & ^diff)
	// Avoids materializing a >31 immediate for CCMP inside hot character/token loops.
	extractEqConst := func(n *irNode) (x uint16, c uint64, is64, ok bool) {
		if n.arg0 == railIRNoVal || n.arg1 == railIRNoVal {
			return 0, 0, false, false
		}
		if (isOr && n.op == irI32Eq) || (!isOr && n.op == irI32Ne) {
			if e.ir.nodes[n.arg1].op == irConstI32 && !e.ir.nodes[n.arg0].op.isConst() {
				return n.arg0, uint64(uint32(e.ir.nodes[n.arg1].imm64)), false, true
			}
			if e.ir.nodes[n.arg0].op == irConstI32 && !e.ir.nodes[n.arg1].op.isConst() {
				return n.arg1, uint64(uint32(e.ir.nodes[n.arg0].imm64)), false, true
			}
		} else if (isOr && n.op == irI64Eq) || (!isOr && n.op == irI64Ne) {
			if e.ir.nodes[n.arg1].op == irConstI64 && !e.ir.nodes[n.arg0].op.isConst() {
				return n.arg0, e.ir.nodes[n.arg1].imm64, true, true
			}
			if e.ir.nodes[n.arg0].op == irConstI64 && !e.ir.nodes[n.arg1].op.isConst() {
				return n.arg1, e.ir.nodes[n.arg0].imm64, true, true
			}
		}
		return 0, 0, false, false
	}
	if x0, c1, is64A, ok0 := extractEqConst(a); ok0 {
		if x1, c2, is64B, ok1 := extractEqConst(b); ok1 && x0 == x1 && is64A == is64B {
			diff := c1 ^ c2
			if diff != 0 && (diff&(diff-1)) == 0 {
				lo := c1 &^ diff
				if lo <= 4095 {
					r0 := e.loadGP(x0, X1)
					e.clobberFlags()
					e.clobberGP(X17)
					var okAnd bool
					if is64A {
						okAnd = e.f.a.AndImm64(X17, r0, ^diff)
					} else {
						okAnd = e.f.a.AndImm32(X17, r0, ^uint32(diff))
					}
					if okAnd {
						if is64A {
							e.f.a.CmpImm64(X17, uint32(lo))
						} else {
							e.f.a.CmpImm32(X17, uint32(lo))
						}
						if isOr {
							return a64.CondEQ, true
						}
						return a64.CondNE, true
					}
				}
			}
		}
	}
	var xID uint16
	var lo, hi uint32
	found := false
	if x0, l, ok0 := extractLower(a); ok0 {
		if x1, h, ok1 := extractUpper(b); ok1 && x0 == x1 {
			xID, lo, hi, found = x0, l, h, true
		}
	}
	if !found {
		if x0, l, ok0 := extractLower(b); ok0 {
			if x1, h, ok1 := extractUpper(a); ok1 && x0 == x1 {
				xID, lo, hi, found = x0, l, h, true
			}
		}
	}
	if !found || hi < lo {
		return a64.CondEQ, false
	}
	span := hi - lo
	width := uint64(span) + 1
	// Power-of-2 aligned range: [q*2^s, (q+1)*2^s - 1] <=> (x >> s) == q.
	if width >= 2 && (width&(width-1)) == 0 && (uint64(lo)&(width-1)) == 0 {
		shift := uint8(bits.TrailingZeros64(width))
		q := lo >> shift
		if q <= 4095 {
			r0 := e.loadGP(xID, X1)
			e.clobberFlags()
			e.clobberGP(X17)
			e.f.a.LsrImm(X17, r0, shift, true)
			e.f.a.CmpImm32(X17, q)
			if isOr {
				return a64.CondNE, true
			}
			return a64.CondEQ, true
		}
	}
	// General unsigned range: (x - lo) <= span when both fit 12-bit immediates.
	if span <= 4095 && lo > 0 && lo <= 4095 {
		r0 := e.loadGP(xID, X1)
		e.clobberFlags()
		e.clobberGP(X17)
		e.f.a.SubImm32(X17, r0, lo)
		e.f.a.CmpImm32(X17, span)
		if isOr {
			return a64.CondHI, true
		}
		return a64.CondLS, true
	}
	return a64.CondEQ, false
}

// tryEmitSignedRangeCheck strength-reduces signed 32-bit and 64-bit range tests:
//   - isOr=false: (x >=s lo) && (x <=s hi)
//   - isOr=true:  (x <s lo)  || (x >s hi)
//
// into unsigned (x - lo) <=/> (hi - lo), saving constant materialization
// and CCMP instructions whenever lo and span fit ARM64 12-bit immediates.
func (e *irEmitter) tryEmitSignedRangeCheck(aID, bID uint16, isOr bool) (a64.Cond, bool) {
	a, b := &e.ir.nodes[aID], &e.ir.nodes[bID]
	// Normalize signed compare (x op c) or (c op x) -> (x, normOp, c, is64, ok).
	normSignedCmp := func(n *irNode) (x uint16, op irOp, c int64, is64, ok bool) {
		if n.arg0 == railIRNoVal || n.arg1 == railIRNoVal {
			return 0, 0, 0, false, false
		}
		switch n.op {
		case irI32LtS, irI32GtS, irI32LeS, irI32GeS:
			if e.ir.nodes[n.arg1].op == irConstI32 && !e.ir.nodes[n.arg0].op.isConst() {
				return n.arg0, n.op, int64(int32(e.ir.nodes[n.arg1].imm64)), false, true
			}
			if e.ir.nodes[n.arg0].op == irConstI32 && !e.ir.nodes[n.arg1].op.isConst() {
				return n.arg1, swapIntCmpOp(n.op), int64(int32(e.ir.nodes[n.arg0].imm64)), false, true
			}
		case irI64LtS, irI64GtS, irI64LeS, irI64GeS:
			if e.ir.nodes[n.arg1].op == irConstI64 && !e.ir.nodes[n.arg0].op.isConst() {
				return n.arg0, n.op, int64(e.ir.nodes[n.arg1].imm64), true, true
			}
			if e.ir.nodes[n.arg0].op == irConstI64 && !e.ir.nodes[n.arg1].op.isConst() {
				return n.arg1, swapIntCmpOp(n.op), int64(e.ir.nodes[n.arg0].imm64), true, true
			}
		}
		return 0, 0, 0, false, false
	}
	extractLowerS := func(n *irNode) (uint16, int64, bool, bool) {
		x, op, c, is64, ok := normSignedCmp(n)
		if !ok {
			return 0, 0, false, false
		}
		maxVal := int64(0x7FFFFFFF)
		if is64 {
			maxVal = 0x7FFFFFFFFFFFFFFF
		}
		if !isOr {
			switch op {
			case irI32GeS, irI64GeS:
				return x, c, is64, true
			case irI32GtS, irI64GtS:
				if c == maxVal {
					return 0, 0, false, false
				}
				return x, c + 1, is64, true
			}
		} else {
			switch op {
			case irI32LtS, irI64LtS:
				return x, c, is64, true
			case irI32LeS, irI64LeS:
				if c == maxVal {
					return 0, 0, false, false
				}
				return x, c + 1, is64, true
			}
		}
		return 0, 0, false, false
	}
	extractUpperS := func(n *irNode) (uint16, int64, bool, bool) {
		x, op, c, is64, ok := normSignedCmp(n)
		if !ok {
			return 0, 0, false, false
		}
		minVal := int64(-0x80000000)
		if is64 {
			minVal = -1 << 63
		}
		if !isOr {
			switch op {
			case irI32LeS, irI64LeS:
				return x, c, is64, true
			case irI32LtS, irI64LtS:
				if c == minVal {
					return 0, 0, false, false
				}
				return x, c - 1, is64, true
			}
		} else {
			switch op {
			case irI32GtS, irI64GtS:
				return x, c, is64, true
			case irI32GeS, irI64GeS:
				if c == minVal {
					return 0, 0, false, false
				}
				return x, c - 1, is64, true
			}
		}
		return 0, 0, false, false
	}
	var xID uint16
	var lo, hi int64
	var is64 bool
	found := false
	if x0, l, w0, ok0 := extractLowerS(a); ok0 {
		if x1, h, w1, ok1 := extractUpperS(b); ok1 && x0 == x1 && w0 == w1 {
			xID, lo, hi, is64, found = x0, l, h, w0, true
		}
	}
	if !found {
		if x0, l, w0, ok0 := extractLowerS(b); ok0 {
			if x1, h, w1, ok1 := extractUpperS(a); ok1 && x0 == x1 && w0 == w1 {
				xID, lo, hi, is64, found = x0, l, h, w0, true
			}
		}
	}
	if !found || hi < lo {
		return a64.CondEQ, false
	}
	if lo < -4095 || lo > 4095 {
		return a64.CondEQ, false
	}
	span := uint64(hi) - uint64(lo)
	if span > 4095 {
		return a64.CondEQ, false
	}
	r0 := e.loadGP(xID, X1)
	e.clobberFlags()
	if lo == 0 {
		if is64 {
			e.f.a.CmpImm64(r0, uint32(span))
		} else {
			e.f.a.CmpImm32(r0, uint32(span))
		}
	} else if lo > 0 {
		e.clobberGP(X17)
		if is64 {
			e.f.a.SubImm64(X17, r0, uint32(lo))
			e.f.a.CmpImm64(X17, uint32(span))
		} else {
			e.f.a.SubImm32(X17, r0, uint32(lo))
			e.f.a.CmpImm32(X17, uint32(span))
		}
	} else {
		e.clobberGP(X17)
		if is64 {
			e.f.a.AddImm64(X17, r0, uint32(-lo))
			e.f.a.CmpImm64(X17, uint32(span))
		} else {
			e.f.a.AddImm32(X17, r0, uint32(-lo))
			e.f.a.CmpImm32(X17, uint32(span))
		}
	}
	if isOr {
		return a64.CondHI, true
	}
	return a64.CondLS, true
}

// irKnownZeroBits32 returns a conservative bitmask of bits guaranteed to be 0 in v.
func (e *irEmitter) irKnownZeroBits32(v uint16) uint32 {
	return e.irKnownZeroBits32Depth(v, 3)
}

func (e *irEmitter) irKnownZeroBits32Depth(v uint16, depth int) uint32 {
	if depth <= 0 || v == railIRNoVal || int(v) >= len(e.ir.nodes) {
		return 0
	}
	nd := &e.ir.nodes[v]
	switch nd.op {
	case irConstI32:
		return ^uint32(nd.imm64)
	case irSelect:
		return e.irKnownZeroBits32Depth(nd.arg0, depth-1) & e.irKnownZeroBits32Depth(nd.arg1, depth-1)
	case irCopy:
		return e.irKnownZeroBits32Depth(nd.arg0, depth-1)
	case irLoad:
		switch nd.sub &^ irMemFlagMask {
		case irMemI8U:
			return 0xFFFFFF00
		case irMemI16U:
			return 0xFFFF0000
		}
	case irV128Binary:
		switch nd.imm32 {
		case 100: // i8x16.bitmask (16 bits)
			return 0xFFFF0000
		case 132: // i16x8.bitmask (8 bits)
			return 0xFFFFFF00
		case 164: // i32x4.bitmask (4 bits)
			return 0xFFFFFFF0
		}
	case irV128Unary:
		switch nd.imm32 {
		case 22: // i8x16.extract_lane_u
			return 0xFFFFFF00
		case 25: // i16x8.extract_lane_u
			return 0xFFFF0000
		case 83, 99, 131, 163, 195: // any_true / all_true
			return 0xFFFFFFFE
		case 196: // i64x2.bitmask (2 bits)
			return 0xFFFFFFFC
		}
	case irI32And:
		kz := e.irKnownZeroBits32Depth(nd.arg0, depth-1) | e.irKnownZeroBits32Depth(nd.arg1, depth-1)
		return kz
	case irI32Or, irI32Xor:
		return e.irKnownZeroBits32Depth(nd.arg0, depth-1) & e.irKnownZeroBits32Depth(nd.arg1, depth-1)
	case irI32Clz, irI32Ctz, irI32Popcnt:
		return 0xFFFFFFC0
	case irI32Bswap:
		return bits.ReverseBytes32(e.irKnownZeroBits32Depth(nd.arg0, depth-1))
	case irI32ShrU:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(e.ir.nodes) && e.ir.nodes[nd.arg1].op == irConstI32 {
			sh := uint32(e.ir.nodes[nd.arg1].imm64) & 31
			if sh > 0 {
				return ^uint32(0) << (32 - sh)
			}
		}
	default:
		if nd.op.isCompare() {
			return 0xFFFFFFFE
		}
	}
	return 0
}

// preferSwapCmpForCCMP returns true when swapping leaf compares (a0, a1) in a fused
// CMP+CCMP pair lets a 12-bit constant (> 31, <= 4095) use CMP while a 5-bit constant
// (<= 31) uses CCMP #imm5, eliminating a constant materialization MOV.
func (e *irEmitter) preferSwapCmpForCCMP(a0, a1 uint16) bool {
	if a0 == railIRNoVal || a1 == railIRNoVal || int(a0) >= len(e.ir.nodes) || int(a1) >= len(e.ir.nodes) {
		return false
	}
	n0, n1 := &e.ir.nodes[a0], &e.ir.nodes[a1]
	// Never swap a compare with a fused child (e.g. irI32Eqz(fused irI32And) -> TST)
	// into the second (CCMP) position, which cannot emit TST.
	if (n0.arg0 != railIRNoVal && int(n0.arg0) < len(e.fused) && e.fused[n0.arg0]) ||
		(n0.arg1 != railIRNoVal && int(n0.arg1) < len(e.fused) && e.fused[n0.arg1]) {
		return false
	}
	if (n1.arg0 != railIRNoVal && int(n1.arg0) < len(e.fused) && e.fused[n1.arg0]) ||
		(n1.arg1 != railIRNoVal && int(n1.arg1) < len(e.fused) && e.fused[n1.arg1]) {
		return true
	}
	// For float compares, prefer a comparison against +/-0.0 first so it uses
	// FCMP #0.0 instead of materializing 0.0 for FCCMP.
	isFloatZeroCmp := func(n *irNode) bool {
		if n.arg1 == railIRNoVal || int(n.arg1) >= len(e.ir.nodes) {
			return false
		}
		bn := &e.ir.nodes[n.arg1]
		if n.op >= irF32Eq && n.op <= irF32Ge && bn.op == irConstF32 && (bn.imm64&0x7FFFFFFF) == 0 {
			return true
		}
		if n.op >= irF64Eq && n.op <= irF64Ge && bn.op == irConstF64 && (bn.imm64&0x7FFFFFFFFFFFFFFF) == 0 {
			return true
		}
		return false
	}
	if n0.op >= irF32Eq && n0.op <= irF64Ge && n1.op >= irF32Eq && n1.op <= irF64Ge {
		return isFloatZeroCmp(n1) && !isFloatZeroCmp(n0)
	}
	isSimpleI32Cmp := func(n *irNode) bool {
		return n.op >= irI32Eq && n.op <= irI32GeU && n.arg1 != railIRNoVal && int(n.arg1) < len(e.ir.nodes) && e.ir.nodes[n.arg1].op == irConstI32
	}
	if !isSimpleI32Cmp(n0) || !isSimpleI32Cmp(n1) {
		return false
	}
	fitsCCMP := func(n *irNode) bool {
		c := int32(e.ir.nodes[n.arg1].imm64)
		if c >= 0 && c <= 31 {
			return true
		}
		return c == 32 && (n.op == irI32LtU || n.op == irI32GeU)
	}
	fitsCMP12 := func(n *irNode) bool {
		c := int32(e.ir.nodes[n.arg1].imm64)
		return c >= -4095 && c <= 4095
	}
	return fitsCCMP(n0) && !fitsCCMP(n1) && fitsCMP12(n1)
}

func (e *irEmitter) emitCompareToFlags(v uint16) a64.Cond {
	prevBoolValid, prevBoolNode, prevBoolCond := e.flagsBoolValid, e.flagsBoolNode, e.flagsBoolCond
	e.flagsBoolValid = false
	nd := &e.ir.nodes[v]
	matchesPrevBool := func(argID uint16) bool {
		if !prevBoolValid || argID == railIRNoVal {
			return false
		}
		if argID == prevBoolNode {
			return true
		}
		an := &e.ir.nodes[argID]
		if an.op == irI32Eqz && an.arg0 == prevBoolNode {
			return true
		}
		if (an.op == irI32Eq || an.op == irI32Ne) && an.arg0 == prevBoolNode &&
			an.arg1 != railIRNoVal && e.ir.nodes[an.arg1].op == irConstI32 && e.ir.nodes[an.arg1].imm64 == 0 {
			return true
		}
		return false
	}
	switch nd.op {
	case irI32Or:
		if int(nd.arg0) < len(e.fused) && int(nd.arg1) < len(e.fused) && e.fused[nd.arg0] && e.fused[nd.arg1] {
			if cc, ok := e.tryEmitUnsignedRangeCheck(nd.arg0, nd.arg1, true); ok {
				return cc
			}
			if cc, ok := e.tryEmitSignedRangeCheck(nd.arg0, nd.arg1, true); ok {
				return cc
			}
		}
		a0, a1 := nd.arg0, nd.arg1
		a0HasFused := (e.ir.nodes[a0].arg0 != railIRNoVal && int(e.ir.nodes[a0].arg0) < len(e.fused) && e.fused[e.ir.nodes[a0].arg0]) ||
			(e.ir.nodes[a0].arg1 != railIRNoVal && int(e.ir.nodes[a0].arg1) < len(e.fused) && e.fused[e.ir.nodes[a0].arg1])
		if matchesPrevBool(a0) {
			e.flagsBoolValid = prevBoolValid
		} else if !a0HasFused && matchesPrevBool(a1) {
			a0, a1 = a1, a0
			e.flagsBoolValid = prevBoolValid
		} else if e.preferSwapCmpForCCMP(a0, a1) {
			a0, a1 = a1, a0
		}
		cc1 := e.emitCompareToFlags(a0)
		return e.emitCondCompareToFlags(a1, cc1^1, true)
	case irI32And:
		if int(nd.arg0) < len(e.fused) && int(nd.arg1) < len(e.fused) && e.fused[nd.arg0] && e.fused[nd.arg1] {
			if cc, ok := e.tryEmitUnsignedRangeCheck(nd.arg0, nd.arg1, false); ok {
				return cc
			}
			if cc, ok := e.tryEmitSignedRangeCheck(nd.arg0, nd.arg1, false); ok {
				return cc
			}
			a0, a1 := nd.arg0, nd.arg1
			a0HasFused := (e.ir.nodes[a0].arg0 != railIRNoVal && int(e.ir.nodes[a0].arg0) < len(e.fused) && e.fused[e.ir.nodes[a0].arg0]) ||
				(e.ir.nodes[a0].arg1 != railIRNoVal && int(e.ir.nodes[a0].arg1) < len(e.fused) && e.fused[e.ir.nodes[a0].arg1])
			if matchesPrevBool(a0) {
				e.flagsBoolValid = prevBoolValid
			} else if !a0HasFused && matchesPrevBool(a1) {
				a0, a1 = a1, a0
				e.flagsBoolValid = prevBoolValid
			} else if e.preferSwapCmpForCCMP(a0, a1) {
				a0, a1 = a1, a0
			}
			cc1 := e.emitCompareToFlags(a0)
			return e.emitCondCompareToFlags(a1, cc1, false)
		}
		a0, a1 := nd.arg0, nd.arg1
		if e.ir.nodes[a0].op == irConstI32 && e.ir.nodes[a1].op != irConstI32 {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, X1)
		bNd := &e.ir.nodes[a1]
		e.clobberFlags()
		if bNd.op == irConstI32 && e.f.a.TstImm32(r0, uint32(bNd.imm64)) {
			return a64.CondNE
		}
		r1 := e.loadGP2(a1, r0)
		e.f.a.TstReg(r0, r1, true)
		return a64.CondNE
	case irI32Eqz:
		if prevBoolValid && prevBoolNode == nd.arg0 {
			e.flagsBoolValid = true
			return prevBoolCond ^ 1
		}
		if int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irSelect {
			e.flagsBoolValid = prevBoolValid
			return e.emitCompareToFlags(nd.arg0) ^ 1
		}
		r := e.loadGP(nd.arg0, X1)
		e.emitCmpImmCached(r, 0, false, false)
		return a64.CondEQ
	case irI64Eqz:
		r := e.loadGP(nd.arg0, X1)
		e.emitCmpImmCached(r, 0, true, false)
		return a64.CondEQ
	case irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU:
		if prevBoolValid && prevBoolNode == nd.arg0 && (nd.op == irI32Eq || nd.op == irI32Ne) &&
			e.ir.nodes[nd.arg1].op == irConstI32 && e.ir.nodes[nd.arg1].imm64 == 0 {
			if nd.op == irI32Eq {
				return prevBoolCond ^ 1
			}
			return prevBoolCond
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		cc := irIntCond(nd.op)
		if bNd.op == irConstI32 {
			imm := int32(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				e.emitCmpImmCached(r0, uint32(imm), false, false)
				return cc
			} else if imm < 0 && imm >= -4095 {
				e.clobberFlags()
				e.f.a.CmnImm32(r0, uint32(-imm))
				return cc
			} else if imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0 {
				e.emitCmpImmCached(r0, uint32(imm), false, true)
				return cc
			} else if imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0 {
				e.clobberFlags()
				e.f.a.CmnImm32LSL12(r0, uint32(-imm))
				return cc
			}
			r1 := e.loadGP2(nd.arg1, r0)
			return e.emitCmpRegCached(r0, r1, false, cc)
		}
		r1 := e.loadGP2(nd.arg1, r0)
		return e.emitCmpRegCached(r0, r1, false, cc)
	case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		cc := irIntCond(nd.op)
		if int(nd.arg1) < len(e.fused) && e.fused[nd.arg1] && bNd.op == irI64ExtendI32S {
			src := bNd.arg0
			var r1 Reg
			if sn := &e.ir.nodes[src]; sn.op == irI32WrapI64 && sn.arg0 == nd.arg0 {
				r1 = r0
			} else {
				r1 = e.loadGP2(src, r0)
			}
			e.clobberFlags()
			e.f.a.CmpExtSXTW(r0, r1)
			return cc
		}
		if bNd.op == irConstI64 {
			imm := int64(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				e.emitCmpImmCached(r0, uint32(imm), true, false)
				return cc
			} else if imm < 0 && imm >= -4095 {
				e.clobberFlags()
				e.f.a.CmnImm64(r0, uint32(-imm))
				return cc
			} else if imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0 {
				e.emitCmpImmCached(r0, uint32(imm), true, true)
				return cc
			} else if imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0 {
				e.clobberFlags()
				e.f.a.CmnImm64LSL12(r0, uint32(-imm))
				return cc
			}
			r1 := e.loadGP2(nd.arg1, r0)
			return e.emitCmpRegCached(r0, r1, true, cc)
		}
		r1 := e.loadGP2(nd.arg1, r0)
		return e.emitCmpRegCached(r0, r1, true, cc)
	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge:
		e.clobberFlags()
		r0 := e.loadFP(nd.arg0, 1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstF32 && (bNd.imm64&0x7FFFFFFF) == 0 {
			e.f.a.FcmpZero(r0, false)
		} else {
			r1 := e.loadFP(nd.arg1, 15)
			e.f.a.Fcmp(r0, r1, false)
		}
		return irFloatCond(nd.op)
	case irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		e.clobberFlags()
		r0 := e.loadFP(nd.arg0, 1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstF64 && (bNd.imm64&0x7FFFFFFFFFFFFFFF) == 0 {
			e.f.a.FcmpZero(r0, true)
		} else {
			r1 := e.loadFP(nd.arg1, 15)
			e.f.a.Fcmp(r0, r1, true)
		}
		return irFloatCond(nd.op)
	case irSelect:
		// Fused select(vT, const, cond) or select(const, vF, cond) -> CMP + CCMP #0.
		// Only re-emit cond's compare when cond is fused into this select; otherwise
		// reuse cached flags or compare the already-materialized cond register against 0
		// so we never read operands of a non-fused compare whose register was reused.
		evalCond := func(condV uint16) a64.Cond {
			if int(condV) < len(e.fused) && e.fused[condV] {
				return e.emitCompareToFlags(condV)
			}
			if prevBoolValid && prevBoolNode == condV {
				return prevBoolCond
			}
			rC := e.loadGP(condV, X1)
			e.emitCmpImmCached(rC, 0, false, false)
			return a64.CondNE
		}
		if e.ir.nodes[nd.arg1].op == irConstI32 {
			if e.ir.nodes[nd.arg1].imm64 == 0 && int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] {
				ccT := e.emitCompareToFlags(nd.arg0)
				rC := e.loadGP(nd.arg2, X17)
				e.clobberFlags()
				e.f.a.CcmpImm(rC, 0, 4, ccT, true)
				return a64.CondNE
			}
			cc := evalCond(nd.arg2)
			rT := e.loadGP(nd.arg0, X17)
			e.clobberFlags()
			nzcv := uint8(0) // Z=0 -> CondNE is TRUE when skipped (vF != 0)
			if e.ir.nodes[nd.arg1].imm64 == 0 {
				nzcv = 4 // Z=1 -> CondNE is FALSE when skipped (vF == 0)
			}
			e.f.a.CcmpImm(rT, 0, nzcv, cc, true)
			return a64.CondNE
		}
		if e.ir.nodes[nd.arg0].op == irConstI32 {
			cc := evalCond(nd.arg2)
			rF := e.loadGP(nd.arg1, X17)
			e.clobberFlags()
			nzcv := uint8(0) // Z=0 -> CondNE is TRUE when skipped (vT != 0)
			if e.ir.nodes[nd.arg0].imm64 == 0 {
				nzcv = 4 // Z=1 -> CondNE is FALSE when skipped (vT == 0)
			}
			e.f.a.CcmpImm(rF, 0, nzcv, cc^1, true)
			return a64.CondNE
		}
		r := e.loadGP(v, X1)
		e.emitCmpImmCached(r, 0, false, false)
		return a64.CondNE
	case irV128Unary:
		if irIsV128CondOp(nd) {
			return e.emitV128CondToFlags(v)
		}
		r := e.loadGP(v, X1)
		e.emitCmpImmCached(r, 0, false, false)
		return a64.CondNE
	default:
		r := e.loadGP(v, X1)
		e.emitCmpImmCached(r, 0, false, false)
		return a64.CondNE
	}
}

func irIntCond(op irOp) a64.Cond {
	switch op {
	case irI32Eq, irI64Eq:
		return a64.CondEQ
	case irI32Ne, irI64Ne:
		return a64.CondNE
	case irI32LtS, irI64LtS:
		return a64.CondLT
	case irI32LtU, irI64LtU:
		return a64.CondCC
	case irI32GtS, irI64GtS:
		return a64.CondGT
	case irI32GtU, irI64GtU:
		return a64.CondHI
	case irI32LeS, irI64LeS:
		return a64.CondLE
	case irI32LeU, irI64LeU:
		return a64.CondLS
	case irI32GeS, irI64GeS:
		return a64.CondGE
	case irI32GeU, irI64GeU:
		return a64.CondCS
	default:
		return a64.CondNE
	}
}

func irFloatCond(op irOp) a64.Cond {
	switch op {
	case irF32Eq, irF64Eq:
		return a64.CondEQ
	case irF32Ne, irF64Ne:
		return a64.CondNE
	case irF32Lt, irF64Lt:
		return a64.CondMI
	case irF32Gt, irF64Gt:
		return a64.CondGT
	case irF32Le, irF64Le:
		return a64.CondLS
	case irF32Ge, irF64Ge:
		return a64.CondGE
	default:
		return a64.CondNE
	}
}

func (e *irEmitter) emitNode(nid uint16) {
	nd := &e.ir.nodes[nid]
	if nd.dead || nd.op == irParam || nd.op == irPhi || nd.op == irNop || e.fused[nid] {
		return
	}
	if nd.op.isConst() {
		if nd.remat || nd.physReg == regNone {
			return
		}
		if nd.typ.isFloat() {
			e.loadImmFP(nd.physReg, nd.imm64, nd.typ == mtF64)
		} else {
			d := e.destGP(nd, X1)
			e.clobberGP(nd.physReg)
			e.loadImmGP(d, nd.imm64, nd.typ == mtI64)
			e.commitGP(nd, d)
		}
		return
	}
	if nd.op.hasResult() && !irIsFPBank(nd.typ) && nd.physReg != regNone {
		defer e.clobberGP(nd.physReg)
	}
	a := e.f.a
	switch nd.op {
	case irCopy:
		dstLoc := e.valDstLoc(nid, nd.pos)
		srcLoc := e.valLoc(nd.arg0)
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.typ))
		return

	case irSpillGap:
		slot := int16(e.ir.numSpillGP+e.ir.numSpillFP) + int16(nd.imm32)
		dstLoc := irMoveLoc{kind: irLocSlot, slot: slot, typ: nd.typ}
		srcLoc := e.valLoc(nd.arg0)
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.typ))
		return

	case irReloadGap:
		slot := int16(e.ir.numSpillGP+e.ir.numSpillFP) + int16(nd.imm32)
		dstLoc := e.valDstLoc(nid, nd.pos)
		srcLoc := irMoveLoc{kind: irLocSlot, slot: slot, typ: nd.typ}
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.typ))
		return

	case irConstV128:
		e.emitConstV128(nd)
		return

	case irV128Unary:
		e.emitV128Unary(nid, nd)
		return

	case irV128Binary:
		e.emitV128Binary(nd)
		return

	case irV128Ternary:
		e.emitV128Ternary(nd)
		return

	case irHostBase:
		rA := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.AddExtUXTW(d, linMemReg, rA)
		e.commitGP(nd, d)
		return

	case irHostConstBase:
		d := e.destGP(nd, X1)
		off := uint64(nd.imm32)
		if off <= 4095 {
			a.AddImm64(d, linMemReg, uint32(off))
		} else {
			e.clobberGP(X17)
			a.MovImm64(X17, off)
			a.Add64(d, linMemReg, X17)
		}
		e.commitGP(nd, d)
		return

	case irI32Eqz, irI64Eqz,
		irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
		irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
		irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
		irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		cc := e.emitCompareToFlags(nid)
		if e.flagsOnly == nil || !e.flagsOnly[nid] {
			d := e.destGP(nd, X1)
			a.Cset32(d, cc)
			e.commitGP(nd, d)
		}
		e.flagsBoolValid = true
		e.flagsBoolNode = nid
		e.flagsBoolCond = cc

	case irI32Bswap:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Rev(d, r0, true)
		e.commitGP(nd, d)
	case irI32Clz:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Clz(d, r0, true)
		e.commitGP(nd, d)
	case irI64Clz:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Clz(d, r0, false)
		e.commitGP(nd, d)
	case irI32Ctz:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Rbit(d, r0, true)
		a.Clz(d, d, true)
		e.commitGP(nd, d)
	case irI64Ctz:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Rbit(d, r0, false)
		a.Clz(d, d, false)
		e.commitGP(nd, d)
	case irI32Popcnt:
		e.clobberX16()
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.MovReg32(X16, r0) // zero upper 32 bits
		a.FmovFromGpr(31, X16, true)
		a.Cnt8b(31, 31)
		a.Addv8b(31, 31)
		a.FmovToGpr(d, 31, false)
		e.commitGP(nd, d)
	case irI64Popcnt:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.FmovFromGpr(31, r0, true)
		a.Cnt8b(31, 31)
		a.Addv8b(31, 31)
		a.FmovToGpr(d, 31, true)
		e.commitGP(nd, d)
	case irPrefixXor:
		is64 := nd.typ == mtI64
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		e.clobberScratchFP()
		a.NeonMoviB(15, 0xFF)
		a.FmovFromGpr(31, r0, is64)
		a.NeonPmull1Q(31, 31, 15)
		e.f.usedARM64Features |= shared.ARM64PMULL
		a.FmovToGpr(d, 31, is64)
		e.commitGP(nd, d)

	case irI32Add:
		if nd.sub&irAluNeedOF != 0 {
			r0 := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			bNd := &e.ir.nodes[nd.arg1]
			if bNd.op == irConstI32 {
				imm := int32(bNd.imm64)
				if imm >= 0 && imm <= 4095 {
					a.AddsImm32(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					a.SubsImm32(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.arg1, X17)
					a.Adds32(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.arg1, X17)
				a.Adds32(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.tryEmitFusedALU(nd) {
			return
		}
		if e.tryEmitEarlyCcmpBeforeAdd(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI32 {
			imm := int32(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				d := e.destGP(nd, X1)
				a.AddImm32(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -4095 {
				d := e.destGP(nd, X1)
				a.SubImm32(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			} else if imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.AddImm32LSL12(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.SubImm32LSL12(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Add32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Add:
		if nd.sub&irAluNeedOF != 0 {
			r0 := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			bNd := &e.ir.nodes[nd.arg1]
			if bNd.op == irConstI64 {
				imm := int64(bNd.imm64)
				if imm >= 0 && imm <= 4095 {
					a.AddsImm64(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					a.SubsImm64(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.arg1, X17)
					a.Adds64(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.arg1, X17)
				a.Adds64(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.tryEmitFusedALU(nd) {
			return
		}
		if e.tryEmitEarlyCcmpBeforeAdd(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI64 {
			imm := int64(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				d := e.destGP(nd, X1)
				a.AddImm64(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -4095 {
				d := e.destGP(nd, X1)
				a.SubImm64(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			} else if imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.AddImm64LSL12(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.SubImm64LSL12(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Add64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Sub:
		if nd.sub&irAluNeedOF != 0 {
			r0 := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			bNd := &e.ir.nodes[nd.arg1]
			if bNd.op == irConstI32 {
				imm := int32(bNd.imm64)
				if imm >= 0 && imm <= 4095 {
					a.SubsImm32(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					a.AddsImm32(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.arg1, X17)
					a.Subs32(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.arg1, X17)
				a.Subs32(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.fused[nd.arg0] && e.fused[nd.arg1] {
			if e.ir.nodes[nd.arg0].op == irI32Xor && e.ir.nodes[nd.arg1].op == irI32ShrS {
				srcX := e.ir.nodes[nd.arg1].arg0
				rX := e.loadGP(srcX, X1)
				d := e.destGP(nd, X1)
				e.emitCmpImmCached(rX, 0, false, false)
				a.Csneg(d, rX, rX, a64.CondPL, false)
				e.commitGP(nd, d)
				return
			}
			cc0 := e.emitCompareToFlags(nd.arg0)
			d := e.destGP(nd, X1)
			switch cc0 {
			case a64.CondGT:
				a.Csinv(d, a64.XZR, a64.XZR, a64.CondGE, false)
				a.Csinc(d, d, a64.XZR, a64.CondLE, false)
			case a64.CondLT:
				a.Csinv(d, a64.XZR, a64.XZR, a64.CondLE, false)
				a.Csinc(d, d, a64.XZR, a64.CondGE, false)
			case a64.CondHI:
				a.Csinv(d, a64.XZR, a64.XZR, a64.CondCS, false)
				a.Csinc(d, d, a64.XZR, a64.CondLS, false)
			case a64.CondCC:
				a.Csinv(d, a64.XZR, a64.XZR, a64.CondLS, false)
				a.Csinc(d, d, a64.XZR, a64.CondCS, false)
			}
			e.commitGP(nd, d)
			return
		}
		if e.tryEmitFusedALU(nd) {
			return
		}
		if aNd := &e.ir.nodes[nd.arg0]; aNd.op == irConstI32 && uint32(aNd.imm64) == 0 {
			r1 := e.loadGP(nd.arg1, X17)
			d := e.destGP(nd, X1)
			a.Sub32(d, a64.XZR, r1)
			e.commitGP(nd, d)
			return
		} else if aNd.op == irConstI32 && uint32(aNd.imm64) == 0xFFFFFFFF {
			r1 := e.loadGP(nd.arg1, X17)
			d := e.destGP(nd, X1)
			a.OrnReg(d, a64.XZR, r1, true)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI32 {
			imm := int32(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				d := e.destGP(nd, X1)
				a.SubImm32(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -4095 {
				d := e.destGP(nd, X1)
				a.AddImm32(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			} else if imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.SubImm32LSL12(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0 {
				d := e.destGP(nd, X1)
				a.AddImm32LSL12(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Sub32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Sub:
		if nd.sub&irAluNeedOF != 0 {
			r0 := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			bNd := &e.ir.nodes[nd.arg1]
			if bNd.op == irConstI64 {
				imm := int64(bNd.imm64)
				if imm >= 0 && imm <= 4095 {
					a.SubsImm64(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					a.AddsImm64(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.arg1, X17)
					a.Subs64(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.arg1, X17)
				a.Subs64(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.fused[nd.arg0] && e.fused[nd.arg1] && e.ir.nodes[nd.arg0].op == irI64Xor && e.ir.nodes[nd.arg1].op == irI64ShrS {
			srcX := e.ir.nodes[nd.arg1].arg0
			rX := e.loadGP(srcX, X1)
			d := e.destGP(nd, X1)
			e.emitCmpImmCached(rX, 0, true, false)
			a.Csneg(d, rX, rX, a64.CondPL, true)
			e.commitGP(nd, d)
			return
		}
		if e.tryEmitFusedALU(nd) {
			return
		}
		if aNd := &e.ir.nodes[nd.arg0]; aNd.op == irConstI64 && aNd.imm64 == 0 {
			r1 := e.loadGP(nd.arg1, X17)
			d := e.destGP(nd, X1)
			a.Sub64(d, a64.XZR, r1)
			e.commitGP(nd, d)
			return
		} else if aNd.op == irConstI64 && aNd.imm64 == ^uint64(0) {
			r1 := e.loadGP(nd.arg1, X17)
			d := e.destGP(nd, X1)
			a.OrnReg(d, a64.XZR, r1, false)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI64 {
			imm := int64(bNd.imm64)
			if imm >= 0 && imm <= 4095 {
				d := e.destGP(nd, X1)
				a.SubImm64(d, r0, uint32(imm))
				e.commitGP(nd, d)
				return
			} else if imm < 0 && imm >= -4095 {
				d := e.destGP(nd, X1)
				a.AddImm64(d, r0, uint32(-imm))
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Sub64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Mul:
		r0 := e.loadGP(nd.arg0, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			c := uint32(bNd.imm64)
			switch c {
			case 3:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, true)
				e.commitGP(nd, d)
				return
			case 5:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, true)
				e.commitGP(nd, d)
				return
			case 7:
				e.clobberGP(X17)
				d := e.destGP(nd, X1)
				a.LslImm(X17, r0, 3, true)
				a.Sub32(d, X17, r0)
				e.commitGP(nd, d)
				return
			case 9:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 3, true)
				e.commitGP(nd, d)
				return
			case 15:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, true)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 2, true)
				e.commitGP(nd, d)
				return
			case 25:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, true)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 2, true)
				e.commitGP(nd, d)
				return
			case 27:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, true)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, true)
				e.commitGP(nd, d)
				return
			case 45:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, true)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, true)
				e.commitGP(nd, d)
				return
			case 81:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 3, true)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, true)
				e.commitGP(nd, d)
				return
			default:
				if c > 0 && (c&1) == 0 {
					tz := uint8(bits.TrailingZeros32(c))
					odd := c >> tz
					if odd == 3 || odd == 5 || odd == 9 {
						sh := uint8(1)
						if odd == 5 {
							sh = 2
						} else if odd == 9 {
							sh = 3
						}
						d := e.destGP(nd, X1)
						a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, sh, true)
						a.LslImm(d, d, tz, true)
						e.commitGP(nd, d)
						return
					}
				}
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Mul32(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Umulh:
		r0 := e.loadGP(nd.arg0, X1)
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Umull(d, r0, r1)
		a.LsrImm(d, d, 32+nd.sub, false)
		e.commitGP(nd, d)

	case irI32Smulh:
		r0 := e.loadGP(nd.arg0, X1)
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Smull(d, r0, r1)
		a.AsrImm(d, d, 32+nd.sub, false)
		e.commitGP(nd, d)

	case irI64Umulh:
		r0 := e.loadGP(nd.arg0, X1)
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Umulh(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Smulh:
		r0 := e.loadGP(nd.arg0, X1)
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Smulh(d, r0, r1)
		if nd.sub > 0 {
			a.AsrImm(d, d, nd.sub, false)
		}
		e.commitGP(nd, d)

	case irI64Mul:
		f0 := int(nd.arg0) < len(e.fused) && e.fused[nd.arg0]
		f1 := int(nd.arg1) < len(e.fused) && e.fused[nd.arg1]
		if f0 || f1 {
			m0, m1 := nd.arg0, nd.arg1
			isSigned := f0 && e.ir.nodes[m0].op == irI64ExtendI32S
			if f0 {
				m0 = e.ir.nodes[m0].arg0
			}
			if f1 {
				m1 = e.ir.nodes[m1].arg0
			}
			r0 := e.loadGP(m0, X1)
			r1 := e.loadGP(m1, X17)
			d := e.destGP(nd, X1)
			if isSigned {
				a.Smull(d, r0, r1)
			} else {
				a.Umull(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			c := bNd.imm64
			switch c {
			case 3:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, false)
				e.commitGP(nd, d)
				return
			case 5:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, false)
				e.commitGP(nd, d)
				return
			case 9:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 3, false)
				e.commitGP(nd, d)
				return
			case 15:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, false)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 2, false)
				e.commitGP(nd, d)
				return
			case 25:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, false)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 2, false)
				e.commitGP(nd, d)
				return
			case 27:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 1, false)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, false)
				e.commitGP(nd, d)
				return
			case 45:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 2, false)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, false)
				e.commitGP(nd, d)
				return
			case 81:
				d := e.destGP(nd, X1)
				a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, 3, false)
				a.AddShiftedReg(d, d, d, a64.RegShiftLSL, 3, false)
				e.commitGP(nd, d)
				return
			default:
				if c > 0 && (c&1) == 0 {
					tz := uint8(bits.TrailingZeros64(c))
					odd := c >> tz
					if odd == 3 || odd == 5 || odd == 9 {
						sh := uint8(1)
						if odd == 5 {
							sh = 2
						} else if odd == 9 {
							sh = 3
						}
						d := e.destGP(nd, X1)
						a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, sh, false)
						a.LslImm(d, d, tz, false)
						e.commitGP(nd, d)
						return
					}
				}
			}
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Mul64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32DivS, irI32DivU, irI32RemS, irI32RemU,
		irI64DivS, irI64DivU, irI64RemS, irI64RemU:
		e.emitDivRem(nd)

	case irI32MulDivCheck, irI64MulDivCheck:
		e.emitMulDivCheck(nd)

	case irI32And:
		if e.flagsOnly != nil && e.flagsOnly[nid] {
			cc := e.emitCompareToFlags(nid)
			e.flagsBoolValid = true
			e.flagsBoolNode = nid
			e.flagsBoolCond = cc
			return
		}
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI32 {
			imm := uint32(bNd.imm64)
			d := e.destGP(nd, X1)
			if a.AndImm32(d, r0, imm) {
				e.commitGP(nd, d)
				return
			}
			// If upper bits of arg0 are guaranteed zero (e.g. ldrb/ldrh/bitmask),
			// setting those don't-care bits in the mask can make it a 1-insn ARM64 logical immediate.
			if kz := e.irKnownZeroBits32(nd.arg0); kz != 0 && a.AndImm32(d, r0, imm|kz) {
				e.commitGP(nd, d)
				return
			}
			r1 := e.loadGP(nd.arg1, X17)
			a.And32(d, r0, r1)
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.And32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64And:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI64 {
			d := e.destGP(nd, X1)
			if !a.AndImm64(d, r0, bNd.imm64) {
				r1 := e.loadGP(nd.arg1, X17)
				a.And64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.And64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Or:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI32 {
			d := e.destGP(nd, X1)
			if !a.OrrImm32(d, r0, uint32(bNd.imm64)) {
				r1 := e.loadGP(nd.arg1, X17)
				a.Orr32(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Orr32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Or:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI64 {
			d := e.destGP(nd, X1)
			if !a.OrrImm64(d, r0, bNd.imm64) {
				r1 := e.loadGP(nd.arg1, X17)
				a.Orr64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Orr64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Xor:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI32 {
			d := e.destGP(nd, X1)
			if uint32(bNd.imm64) == 0xFFFFFFFF {
				a.OrnReg(d, a64.XZR, r0, true)
			} else if !a.EorImm32(d, r0, uint32(bNd.imm64)) {
				r1 := e.loadGP(nd.arg1, X17)
				a.Eor32(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Eor32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Xor:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		bNd := &e.ir.nodes[nd.arg1]
		if bNd.op == irConstI64 {
			d := e.destGP(nd, X1)
			if bNd.imm64 == ^uint64(0) {
				a.OrnReg(d, a64.XZR, r0, false)
			} else if !a.EorImm64(d, r0, bNd.imm64) {
				r1 := e.loadGP(nd.arg1, X17)
				a.Eor64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.arg1, X17)
		d := e.destGP(nd, X1)
		a.Eor64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Shl:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			sh := uint8(bNd.imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.LslImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Lslv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64Shl:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			sh := uint8(bNd.imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.LslImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Lslv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32ShrS:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			sh := uint8(bNd.imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.AsrImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Asrv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64ShrS:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			sh := uint8(bNd.imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.AsrImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Asrv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32ShrU:
		if int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irI32Shl {
			s0 := &e.ir.nodes[nd.arg0]
			r0 := e.loadGP(s0.arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.nodes[s0.arg1].imm64) & 31
			sh2 := uint8(e.ir.nodes[nd.arg1].imm64) & 31
			a.Ubfx(d, r0, sh2-sh1, 32-sh2, true)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			sh := uint8(bNd.imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.LsrImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Lsrv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64ShrU:
		if int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irI64Shl {
			s0 := &e.ir.nodes[nd.arg0]
			r0 := e.loadGP(s0.arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.nodes[s0.arg1].imm64) & 63
			sh2 := uint8(e.ir.nodes[nd.arg1].imm64) & 63
			a.Ubfx(d, r0, sh2-sh1, 64-sh2, false)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			sh := uint8(bNd.imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.LsrImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Lsrv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32Rotr:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			sh := uint8(bNd.imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.RorImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Rorv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64Rotr:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			sh := uint8(bNd.imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.RorImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.arg1, X17)
			a.Rorv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32Rotl:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 {
			sh := uint8((-bNd.imm64) & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.RorImm(d, r0, sh, true)
			}
		} else {
			e.clobberX16()
			r1 := e.loadGP(nd.arg1, X17)
			a.Sub32(X16, a64.XZR, r1)
			a.Rorv32(d, r0, X16)
		}
		e.commitGP(nd, d)

	case irI64Rotl:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI64 {
			sh := uint8((-bNd.imm64) & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.RorImm(d, r0, sh, false)
			}
		} else {
			e.clobberX16()
			r1 := e.loadGP(nd.arg1, X17)
			a.Sub64(X16, a64.XZR, r1)
			a.Rorv64(d, r0, X16)
		}
		e.commitGP(nd, d)

	// Float unary
	case irF32Abs, irF64Abs:
		f64 := nd.op == irF64Abs
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonFabs(d, r0, f64)
		e.commitFP(nd, d)
	case irF32Neg, irF64Neg:
		f64 := nd.op == irF64Neg
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonFneg(d, r0, f64)
		e.commitFP(nd, d)
	case irF32Ceil, irF64Ceil:
		f64 := nd.op == irF64Ceil
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'p')
		e.commitFP(nd, d)
	case irF32Floor, irF64Floor:
		f64 := nd.op == irF64Floor
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'm')
		e.commitFP(nd, d)
	case irF32Trunc, irF64Trunc:
		f64 := nd.op == irF64Trunc
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'z')
		e.commitFP(nd, d)
	case irF32Nearest, irF64Nearest:
		f64 := nd.op == irF64Nearest
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'n')
		e.commitFP(nd, d)
	case irF32Sqrt, irF64Sqrt:
		f64 := nd.op == irF64Sqrt
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.Fsqrt(d, r0, f64)
		e.commitFP(nd, d)

	// Float binary
	case irF32Add, irF64Add:
		f64 := nd.op == irF64Add
		r0, r1 := e.loadFPPair(nd.arg0, nd.arg1)
		d := e.destFP(nd, 1)
		a.Fadd(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Sub, irF64Sub:
		f64 := nd.op == irF64Sub
		r0, r1 := e.loadFPPair(nd.arg0, nd.arg1)
		d := e.destFP(nd, 1)
		a.Fsub(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Mul, irF64Mul:
		f64 := nd.op == irF64Mul
		r0, r1 := e.loadFPPair(nd.arg0, nd.arg1)
		d := e.destFP(nd, 1)
		a.Fmul(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Div, irF64Div:
		f64 := nd.op == irF64Div
		r0, r1 := e.loadFPPair(nd.arg0, nd.arg1)
		d := e.destFP(nd, 1)
		a.Fdiv(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Min, irF32Max, irF64Min, irF64Max:
		f64 := nd.op == irF64Min || nd.op == irF64Max
		isMax := nd.op == irF32Max || nd.op == irF64Max
		r0 := e.loadFP(nd.arg0, 1)
		r1 := e.loadFP(nd.arg1, 15)
		d := e.destFP(nd, 1)
		if isMax {
			a.Fmax(d, r0, r1, f64)
		} else {
			a.Fmin(d, r0, r1, f64)
		}
		e.commitFP(nd, d)
	case irF32Copysign, irF64Copysign:
		f64 := nd.op == irF64Copysign
		r0 := e.loadFP(nd.arg0, 1)
		r1 := e.loadFP(nd.arg1, 15)
		d := e.destFP(nd, 1)
		if f64 {
			e.loadImmFP(31, fSignMask64, true)
		} else {
			e.loadImmFP(31, uint64(fSignMask32), false)
		}
		a.NeonBsl16b(31, r1, r0)
		if d != 31 {
			a.FmovReg(d, 31, f64)
		}
		e.commitFP(nd, d)

	// Conversions
	case irI32WrapI64:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.MovReg32(d, r0)
		e.commitGP(nd, d)
	case irI64ExtendI32S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtw(d, r0)
		e.commitGP(nd, d)
	case irI64ExtendI32U:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.MovReg32(d, r0)
		e.commitGP(nd, d)
	case irI32Extend8S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtb(d, r0, true)
		e.commitGP(nd, d)
	case irI32Extend16S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxth(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend8S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtb(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend16S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxth(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend32S:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtw(d, r0)
		e.commitGP(nd, d)

	case irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
		e.clobberFlags()
		dstWide := nd.op >= irI64TruncF32S
		srcF64 := nd.op == irI32TruncF64S || nd.op == irI32TruncF64U || nd.op == irI64TruncF64S || nd.op == irI64TruncF64U
		signed := nd.op == irI32TruncF32S || nd.op == irI32TruncF64S || nd.op == irI64TruncF32S || nd.op == irI64TruncF64S
		x := e.loadFP(nd.arg0, 1)
		minBits, maxBits := truncLimitBits(signed, srcF64, dstWide)
		if signed {
			// Fast path: FCVTZS first, then 2 flag checks (CMN #1 + TST #0x7F..FF).
			// Eliminates 2 FP constant loads, 2 FMOVs, and 2 FCMPs on the hot path!
			d := e.destGP(nd, X1)
			a.Fcvtzs(d, x, srcF64, dstWide)
			if dstWide {
				a.CmnImm64(d, 1)
			} else {
				a.CmnImm32(d, 1)
			}
			checkMax := srcF64 && !dstWide // 0x7FFFFFFF is representable in f64
			brMax := -1
			if checkMax {
				brMax = a.Bcond(a64.CondVS)
			} else {
				e.f.trapIf(a64.CondVS, trapTruncOverflow)
			}
			if dstWide {
				a.TstImm64(d, 0x7FFFFFFFFFFFFFFF)
			} else {
				a.TstImm32(d, 0x7FFFFFFF)
			}
			brZeroOrMin := a.Bcond(a64.CondEQ)
			resumeOff := a.Len()
			e.truncStubs = append(e.truncStubs, irTruncStub{
				br1: brZeroOrMin, br2: brMax, resumeOff: resumeOff,
				xReg: x, srcF64: srcF64, checkMax: checkMax,
				minBits: minBits, maxBits: maxBits,
			})
			e.commitGP(nd, d)
			return
		}
		e.loadImmFP(31, minBits, srcF64)
		a.Fcmp(x, 31, srcF64)
		e.f.trapIf(a64.CondLE, trapTruncOverflow)
		e.loadImmFP(31, maxBits, srcF64)
		a.Fcmp(x, 31, srcF64)
		e.f.trapIf(a64.CondGE, trapTruncOverflow)
		d := e.destGP(nd, X1)
		a.Fcvtzu(d, x, srcF64, dstWide)
		e.commitGP(nd, d)

	case irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U:
		dstWide := nd.op >= irI64TruncSatF32S
		srcF64 := nd.op == irI32TruncSatF64S || nd.op == irI32TruncSatF64U || nd.op == irI64TruncSatF64S || nd.op == irI64TruncSatF64U
		signed := nd.op == irI32TruncSatF32S || nd.op == irI32TruncSatF64S || nd.op == irI64TruncSatF32S || nd.op == irI64TruncSatF64S
		x := e.loadFP(nd.arg0, 1)
		d := e.destGP(nd, X1)
		if signed {
			a.Fcvtzs(d, x, srcF64, dstWide)
		} else {
			a.Fcvtzu(d, x, srcF64, dstWide)
		}
		e.commitGP(nd, d)

	case irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U:
		dstF64 := nd.op >= irF64ConvertI32S
		srcWide := nd.op == irF32ConvertI64S || nd.op == irF32ConvertI64U || nd.op == irF64ConvertI64S || nd.op == irF64ConvertI64U
		signed := nd.op == irF32ConvertI32S || nd.op == irF32ConvertI64S || nd.op == irF64ConvertI32S || nd.op == irF64ConvertI64S
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destFP(nd, 1)
		if signed {
			a.Scvtf(d, r0, dstF64, srcWide)
		} else {
			a.Ucvtf(d, r0, dstF64, srcWide)
		}
		e.commitFP(nd, d)

	case irF32DemoteF64:
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.FcvtD2S(d, r0)
		e.commitFP(nd, d)
	case irF64PromoteF32:
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.FcvtS2D(d, r0)
		e.commitFP(nd, d)
	case irI32ReinterpretF32:
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, r0, false)
		e.commitGP(nd, d)
	case irI64ReinterpretF64:
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, r0, true)
		e.commitGP(nd, d)
	case irF32ReinterpretI32:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destFP(nd, 1)
		a.FmovFromGpr(d, r0, false)
		e.commitFP(nd, d)
	case irF64ReinterpretI64:
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destFP(nd, 1)
		a.FmovFromGpr(d, r0, true)
		e.commitFP(nd, d)

	case irSelect:
		cc := a64.CondNE
		if e.fused[nd.arg2] {
			cc = e.emitCompareToFlags(nd.arg2)
		} else if e.flagsBoolValid && e.flagsBoolNode == nd.arg2 {
			cc = e.flagsBoolCond
		} else {
			rC := e.loadGP(nd.arg2, X16)
			if rC == X16 {
				e.clobberX16()
			}
			e.emitCmpImmCached(rC, 0, false, false)
		}
		if nd.typ == mtV128 {
			rT := e.loadFP(nd.arg0, 1)
			rF := e.loadFP(nd.arg1, 15)
			d := e.destFP(nd, 1)
			e.clobberGP(X17)
			a.Cset64(X17, cc)
			a.Sub64(X17, a64.XZR, X17)
			if d != rT && d != rF {
				a.NeonDupGprD(d, X17)
				a.NeonBsl16b(d, rT, rF)
			} else {
				a.NeonDupGprD(31, X17)
				a.NeonBsl16b(31, rT, rF)
				a.NeonMov16b(d, 31)
			}
			e.commitFP(nd, d)
		} else if nd.typ.isFloat() {
			rT := e.loadFP(nd.arg0, 1)
			rF := e.loadFP(nd.arg1, 15)
			d := e.destFP(nd, 1)
			a.Fcsel(d, rT, rF, cc, nd.typ == mtF64)
			e.commitFP(nd, d)
		} else {
			tNd := &e.ir.nodes[nd.arg0]
			fNd := &e.ir.nodes[nd.arg1]
			if tNd.op.isConst() && fNd.op.isConst() &&
				((tNd.imm64 == 1 && fNd.imm64 == 0) || (tNd.imm64 == 0 && fNd.imm64 == 1)) {
				csetCC := cc
				if tNd.imm64 == 0 {
					csetCC = cc ^ 1
				}
				d := e.destGP(nd, X1)
				if nd.typ == mtI64 {
					a.Cset64(d, csetCC)
				} else {
					a.Cset32(d, csetCC)
				}
				e.commitGP(nd, d)
				return
			}
			if int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] {
				if tNd.op == irI32Xor || tNd.op == irI64Xor {
					yID := tNd.arg0
					if e.ir.nodes[yID].op.isConst() {
						yID = tNd.arg1
					}
					rY := e.loadGP(yID, X1)
					rF := e.loadGP(nd.arg1, X17)
					d := e.destGP(nd, X1)
					a.Csinv(d, rF, rY, cc^1, nd.typ == mtI64)
					e.commitGP(nd, d)
					return
				}
				if tNd.op == irI32Sub || tNd.op == irI64Sub {
					rY := e.loadGP(tNd.arg1, X1)
					rF := e.loadGP(nd.arg1, X17)
					d := e.destGP(nd, X1)
					a.Csneg(d, rF, rY, cc^1, nd.typ == mtI64)
					e.commitGP(nd, d)
					return
				}
				rX := e.loadGP(nd.arg1, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rX, rX, cc^1, nd.typ == mtI64)
				e.commitGP(nd, d)
				return
			}
			if int(nd.arg1) < len(e.fused) && e.fused[nd.arg1] {
				if fNd.op == irI32Xor || fNd.op == irI64Xor {
					yID := fNd.arg0
					if e.ir.nodes[yID].op.isConst() {
						yID = fNd.arg1
					}
					rT := e.loadGP(nd.arg0, X1)
					rY := e.loadGP(yID, X17)
					d := e.destGP(nd, X1)
					a.Csinv(d, rT, rY, cc, nd.typ == mtI64)
					e.commitGP(nd, d)
					return
				}
				if fNd.op == irI32Sub || fNd.op == irI64Sub {
					rT := e.loadGP(nd.arg0, X1)
					rY := e.loadGP(fNd.arg1, X17)
					d := e.destGP(nd, X1)
					a.Csneg(d, rT, rY, cc, nd.typ == mtI64)
					e.commitGP(nd, d)
					return
				}
				rX := e.loadGP(nd.arg0, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rX, rX, cc, nd.typ == mtI64)
				e.commitGP(nd, d)
				return
			}
			isAllOnes := func(n *irNode) bool {
				if !n.op.isConst() {
					return false
				}
				if nd.typ == mtI64 {
					return n.imm64 == ^uint64(0)
				}
				return uint32(n.imm64) == ^uint32(0)
			}
			if isAllOnes(tNd) && (!fNd.op.isConst() || fNd.imm64 == 0) {
				rF := a64.XZR
				if !fNd.op.isConst() {
					rF = e.loadGP(nd.arg1, X1)
				}
				d := e.destGP(nd, X1)
				a.Csinv(d, rF, a64.XZR, cc^1, nd.typ == mtI64)
				e.commitGP(nd, d)
				return
			}
			if isAllOnes(fNd) && (!tNd.op.isConst() || tNd.imm64 == 0) {
				rT := a64.XZR
				if !tNd.op.isConst() {
					rT = e.loadGP(nd.arg0, X1)
				}
				d := e.destGP(nd, X1)
				a.Csinv(d, rT, a64.XZR, cc, nd.typ == mtI64)
				e.commitGP(nd, d)
				return
			}
			loadSelGP := func(valID uint16, scratch Reg) Reg {
				vn := &e.ir.nodes[valID]
				if vn.op.isConst() && vn.imm64 == 0 {
					return a64.XZR
				}
				return e.loadGP(valID, scratch)
			}
			rT := loadSelGP(nd.arg0, X1)
			rF := loadSelGP(nd.arg1, X17)
			d := e.destGP(nd, X1)
			if nd.typ == mtI64 {
				a.Csel64(d, rT, rF, cc)
			} else {
				a.Csel32(d, rT, rF, cc)
			}
			e.commitGP(nd, d)
		}

	case irGlobalGet:
		if mr, ok := e.modGlobalReg[nd.imm32]; ok {
			if nd.typ.isFloat() {
				d := e.destFP(nd, 1)
				a.FmovFromGpr(d, mr, nd.typ == mtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X1)
				if d != mr {
					if nd.typ == mtI64 {
						a.MovReg64(d, mr)
					} else {
						a.MovReg32(d, mr)
					}
				}
				e.commitGP(nd, d)
			}
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
			if !e.x16GlobalsValid {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.x16GlobalsValid = true
			}
			if nd.typ.isFloat() {
				d := e.destFP(nd, 1)
				a.FLoadDisp(d, X16, directOff, nd.typ == mtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X1)
				if nd.typ == mtI64 {
					e.f.ld64(d, X16, directOff)
				} else {
					e.f.ld32(d, X16, directOff)
				}
				e.commitGP(nd, d)
			}
			return
		}
		if !e.x16GlobalValid || e.x16GlobalIdx != nd.imm32 {
			e.clobberX16()
			e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
			e.f.ld64(X16, X16, int32(nd.imm32*8))
			e.x16GlobalValid = true
			e.x16GlobalIdx = nd.imm32
		}
		if nd.typ.isFloat() {
			d := e.destFP(nd, 1)
			a.FLoadDisp(d, X16, 0, nd.typ == mtF64)
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, X1)
			if nd.typ == mtI64 {
				e.f.ld64(d, X16, 0)
			} else {
				e.f.ld32(d, X16, 0)
			}
			e.commitGP(nd, d)
		}

	case irGlobalSet:
		if mr, ok := e.modGlobalReg[nd.imm32]; ok {
			vNd := &e.ir.nodes[nd.arg0]
			if vNd.typ.isFloat() {
				r := e.loadFP(nd.arg0, 1)
				a.FmovToGpr(mr, r, vNd.typ == mtF64)
			} else {
				r := e.loadGP(nd.arg0, X1)
				if vNd.typ == mtI64 {
					a.MovReg64(mr, r)
				} else {
					a.MovReg32(mr, r)
				}
			}
			return
		}
		vNd := &e.ir.nodes[nd.arg0]
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
			if vNd.typ.isFloat() {
				if !e.x16GlobalsValid {
					e.clobberX16()
					e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
					e.x16GlobalsValid = true
				}
				if vNd.op.isConst() && vNd.imm64 == 0 {
					if vNd.typ == mtF64 {
						e.f.st64(X16, directOff, a64.XZR)
					} else {
						e.f.st32(X16, directOff, a64.XZR)
					}
				} else {
					r := e.loadFP(nd.arg0, 1)
					a.FStoreDisp(X16, directOff, r, vNd.typ == mtF64)
				}
			} else {
				var r Reg
				if vNd.op.isConst() && vNd.imm64 == 0 {
					r = a64.XZR
				} else {
					r = e.loadGP(nd.arg0, X1)
				}
				if !e.x16GlobalsValid {
					e.clobberX16()
					e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
					e.x16GlobalsValid = true
				}
				if vNd.typ == mtI64 {
					e.f.st64(X16, directOff, r)
				} else {
					e.f.st32(X16, directOff, r)
				}
			}
			return
		}
		if vNd.typ.isFloat() {
			if !e.x16GlobalValid || e.x16GlobalIdx != nd.imm32 {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.f.ld64(X16, X16, int32(nd.imm32*8))
				e.x16GlobalValid = true
				e.x16GlobalIdx = nd.imm32
			}
			if vNd.op.isConst() && vNd.imm64 == 0 {
				if vNd.typ == mtF64 {
					e.f.st64(X16, 0, a64.XZR)
				} else {
					e.f.st32(X16, 0, a64.XZR)
				}
			} else {
				r := e.loadFP(nd.arg0, 1)
				a.FStoreDisp(X16, 0, r, vNd.typ == mtF64)
			}
		} else {
			var r Reg
			if vNd.op.isConst() && vNd.imm64 == 0 {
				r = a64.XZR
			} else {
				r = e.loadGP(nd.arg0, X1)
			}
			if !e.x16GlobalValid || e.x16GlobalIdx != nd.imm32 {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.f.ld64(X16, X16, int32(nd.imm32*8))
				e.x16GlobalValid = true
				e.x16GlobalIdx = nd.imm32
			}
			if vNd.typ == mtI64 {
				e.f.st64(X16, 0, r)
			} else {
				e.f.st32(X16, 0, r)
			}
		}

	case irMemSize:
		d := e.destGP(nd, X1)
		e.f.ld32(d, linMemReg, -int32(bdCurPages))
		e.commitGP(nd, d)

	case irMemGrow:
		e.clobberX16()
		e.clobberFlags()
		rDelta := e.loadGP(nd.arg0, X0)
		e.clobberScratchGP()
		e.f.ld32(X1, linMemReg, -int32(bdCurPages))
		zeroDelta := a.Cbz32(rDelta)
		a.Adds32(X16, X1, rDelta)
		failOverflow := a.Bcond(a64.CondCS)
		e.f.ld32(X17, linMemReg, -int32(bdMaxPages))
		a.CmpReg32(X16, X17)
		failMax := a.Bcond(a64.CondHI)
		e.f.ld64(X17, linMemReg, -int32(offMemoryDirPtr))
		noPolicyDir := a.Cbz64(X17)
		e.f.ld32(X17, X17, abi.MemoryDirPolicyMaxPagesOffset)
		noPolicy := a.Cbz32(X17)
		a.CmpReg32(X16, X17)
		failPolicy := a.Bcond(a64.CondHI)
		policyDone := a.Len()
		e.f.patchBranch19(noPolicyDir, policyDone)
		e.f.patchBranch19(noPolicy, policyDone)
		e.f.st32(linMemReg, -int32(bdCurPages), X16)
		if pageLog := e.f.memoryPageSizeLog2(0); pageLog != 0 {
			a.LslImm64(X16, X16, pageLog)
		}
		a.SubImm64(X17, linMemReg, uint32(bdCurBytes))
		a.Store64(X16, X17, 0)
		e.f.st32(linMemReg, -8, X16)
		if e.f.memSizeReg != regNone {
			a.MovReg64(e.f.memSizeReg, X16)
		}
		done := a.Branch()
		failOff := a.Len()
		e.f.patchBranch19(failOverflow, failOff)
		e.f.patchBranch19(failMax, failOff)
		e.f.patchBranch19(failPolicy, failOff)
		a.MovImm32(X1, -1)
		endOff := a.Len()
		e.f.patchBranch19(zeroDelta, endOff)
		e.f.patchBranch26(done, endOff)
		d := e.destGP(nd, X1)
		if d != X1 {
			a.MovReg32(d, X1)
		}
		e.commitGP(nd, d)

	case irLoad:
		e.emitLoad(nd)

	case irStore:
		e.emitStore(nd)

	case irMemCopy:
		e.emitMemCopy(nd)

	case irMemFill:
		e.emitMemFill(nd)

	case irCall:
		e.emitCall(nid, nd)

	case irCallIndirect:
		e.emitCallIndirect(nid, nd)

	case irUnreachable:
		e.f.trapAlways(trapUnreachable)

	case irGCV6Decode:
		d := e.destGP(nd, X1)
		if e.x16DecodeVal != railIRNoVal && e.x16DecodeVal == nd.arg0 {
			a.MovReg64(d, X16)
		} else {
			rRef := e.loadGP(nd.arg0, X16)
			a.AddShifted(d, gcCageBaseReg, rRef, 2, false)
		}
		e.commitGP(nd, d)

	case irGCV6AsNonNull:
		rRef := e.loadGP(nd.arg0, X16)
		if nd.sub == 0 {
			e.f.trapIfZero(rRef, true, true, trapNullReference)
		}
		d := e.destGP(nd, X1)
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		e.commitGP(nd, d)

	case irGCV6ArrayLen:
		rAddr := e.loadGP(nd.arg0, X16)
		d := e.destGP(nd, X1)
		e.f.ld32(d, rAddr, 4)
		e.commitGP(nd, d)

	case irGCV6BoundsCheck:
		e.clobberFlags()
		rIdx := e.loadGP(nd.arg0, X16)
		rLen := e.loadGP(nd.arg1, X17)
		e.f.cmpRR(rIdx, rLen, false)
		e.f.trapIf(condAE, trapCastFailure)

	case irGCV6StructGet:
		e.emitGCV6StructGet(nd)

	case irGCV6StructSet:
		e.emitGCV6StructSet(nd)

	case irGCV6ArrayLoad:
		e.emitGCV6ArrayLoad(nd)

	case irGCV6ElemAddr:
		e.emitGCV6ElemAddr(nd)

	case irGCV6StructAlloc:
		e.emitGCV6StructAlloc(nid, nd)

	case irGCV6ArrayAlloc:
		e.emitGCV6ArrayAlloc(nid, nd)

	case irGCV6RefFunc:
		d := e.destGP(nd, X1)
		e.f.ld64(d, linMemReg, -int32(offFuncRefDescPtr))
		e.f.trapIfZero(d, true, true, trapIndirectOOB)
		off := int32((nd.imm32 + 1) * runtime.FuncRefDescBytes)
		if off > 4095 || off < 0 {
			e.clobberX16()
		}
		e.f.leaDisp(d, d, off, true)
		e.commitGP(nd, d)

	case irGCV6TypeHeader:
		e.clobberFlags()
		d := e.destGP(nd, X1)
		e.emitV6LoadExpectedHeaderInline(d, nd.imm32)
		e.commitGP(nd, d)

	case irGCV6RefTest:
		e.clobberFlags()
		rRef := e.loadGP(nd.arg0, X16)
		d := e.destGP(nd, X1)
		e.clobberX16()
		e.clobberScratchGP()
		nullable := nd.sub&1 != 0
		nonFinal := nd.sub&2 != 0
		depth := int32((nd.sub >> 2) & 15)
		skipTagChecks := nd.sub&64 != 0
		skipNullCheck := nd.sub&128 != 0
		typeIdx := nd.imm32
		if d == rRef {
			a.MovReg64(X16, rRef)
			rRef = X16
		}
		isNull := -1
		if !skipNullCheck {
			isNull = a.Cbz64(rRef)
		}
		failI31, failExt := -1, -1
		if !skipTagChecks {
			a.TstImm32(rRef, 1)
			failI31 = a.Bcond(a64.CondNE)
			a.LsrImm(X17, rRef, 28, false)
			a.CmpImm64(X17, 15)
			failExt = a.Bcond(condAE)
		}
		a.AddShifted(X16, gcCageBaseReg, rRef, 2, false)
		e.f.ld32(X16, X16, 0)
		e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
		e.f.cmpRR(X16, X17, false)
		var done int
		if !nonFinal {
			a.Cset32(d, a64.CondEQ)
			if isNull < 0 && failI31 < 0 {
				e.commitGP(nd, d)
				break
			}
			done = a.Branch()
		} else {
			exactHit := a.Bcond(a64.CondEQ)
			a.LsrImm(X16, X16, 8, false)
			e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
			e.f.ld64(X17, X17, 0)
			e.f.ld32(d, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
			e.f.cmpRR(X16, d, false)
			failOOB := a.Bcond(condAE)
			e.f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
			a.AddShifted(X17, X17, X16, 6, false)
			e.f.ld32(X16, X17, depth*4)
			e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
			a.LsrImm(X17, X17, 8, false)
			e.f.cmpRR(X16, X17, false)
			a.Cset32(d, a64.CondEQ)
			doneSub := a.Branch()
			a.PatchBranch19(exactHit, a.Len())
			a.MovImm32(d, 1)
			done = a.Branch()
			a.PatchBranch19(failOOB, a.Len())
			a.MovImm32(d, 0)
			doneOOB := a.Branch()
			doneFail := -1
			if failI31 >= 0 || (isNull >= 0 && !nullable) {
				failLbl := a.Len()
				if failI31 >= 0 {
					a.PatchBranch19(failI31, failLbl)
					a.PatchBranch19(failExt, failLbl)
				}
				if isNull >= 0 && !nullable {
					a.PatchBranch19(isNull, failLbl)
				}
				a.MovImm32(d, 0)
				if isNull >= 0 && nullable {
					doneFail = a.Branch()
				}
			}
			if isNull >= 0 && nullable {
				a.PatchBranch19(isNull, a.Len())
				a.MovImm32(d, 1)
			}
			end := a.Len()
			a.PatchBranch26(done, end)
			a.PatchBranch26(doneSub, end)
			a.PatchBranch26(doneOOB, end)
			if doneFail >= 0 {
				a.PatchBranch26(doneFail, end)
			}
			e.commitGP(nd, d)
			break
		}

		doneFail := -1
		if failI31 >= 0 || (isNull >= 0 && !nullable) {
			failLbl := a.Len()
			if failI31 >= 0 {
				a.PatchBranch19(failI31, failLbl)
				a.PatchBranch19(failExt, failLbl)
			}
			if isNull >= 0 && !nullable {
				a.PatchBranch19(isNull, failLbl)
			}
			a.MovImm32(d, 0)
			if isNull >= 0 && nullable {
				doneFail = a.Branch()
			}
		}
		if isNull >= 0 && nullable {
			a.PatchBranch19(isNull, a.Len())
			a.MovImm32(d, 1)
		}
		end := a.Len()
		a.PatchBranch26(done, end)
		if doneFail >= 0 {
			a.PatchBranch26(doneFail, end)
		}
		e.commitGP(nd, d)

	case irGCV6RefCast:
		e.clobberFlags()
		rRef := e.loadGP(nd.arg0, X16)
		d := e.destGP(nd, X1)
		e.clobberX16()
		e.clobberScratchGP()
		nullable := nd.sub&1 != 0
		nonFinal := nd.sub&2 != 0
		depth := int32((nd.sub >> 2) & 15)
		skipTagChecks := nd.sub&64 != 0
		skipNullCheck := nd.sub&128 != 0
		typeIdx := nd.imm32
		var rExp Reg = regNone
		if !nonFinal && nd.arg1 != railIRNoVal {
			rExp = e.loadGP(nd.arg1, X17)
			if rExp == d && d != rRef {
				a.MovReg32(X17, rExp)
				rExp = X17
			}
		}
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		passNull := -1
		if !skipNullCheck {
			if nullable {
				passNull = a.Cbz64(d)
			} else {
				e.f.trapIfZero(d, true, true, trapCastFailure)
			}
		}
		skipI31Check := skipTagChecks || (!nonFinal && nd.sub&4 != 0)
		skipExternCheck := skipTagChecks || (!nonFinal && nd.sub&8 != 0)
		if !skipI31Check {
			a.TstImm32(d, 1)
			e.f.trapIf(a64.CondNE, trapCastFailure)
		}
		if !skipExternCheck {
			a.LsrImm(X16, d, 28, false)
			a.CmpImm64(X16, 15)
			e.f.trapIf(condAE, trapCastFailure)
		}
		a.AddShifted(X16, gcCageBaseReg, d, 2, false)
		if !nonFinal && rExp != regNone && rExp != X16 && rExp != X17 {
			e.f.ld32(X17, X16, 0)
			e.f.cmpRR(X17, rExp, false)
			e.f.trapIf(a64.CondNE, trapCastFailure)
			if passNull < 0 {
				e.x16DecodeVal = nid
			}
		} else {
			e.f.ld32(X16, X16, 0)
			if rExp != regNone {
				e.f.cmpRR(X16, rExp, false)
			} else {
				e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
				e.f.cmpRR(X16, X17, false)
			}
			if !nonFinal {
				e.f.trapIf(a64.CondNE, trapCastFailure)
			} else {
				exactHit := a.Bcond(a64.CondEQ)
				a.LsrImm(X16, X16, 8, false)
				e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
				e.f.ld64(X17, X17, 0)
				e.f.ld32(X17, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
				e.f.cmpRR(X16, X17, false)
				e.f.trapIf(condAE, trapCastFailure)
				e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
				e.f.ld64(X17, X17, 0)
				e.f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
				a.AddShifted(X17, X17, X16, 6, false)
				e.f.ld32(X16, X17, depth*4)
				e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
				a.LsrImm(X17, X17, 8, false)
				e.f.cmpRR(X16, X17, false)
				e.f.trapIf(a64.CondNE, trapCastFailure)
				a.PatchBranch19(exactHit, a.Len())
			}
		}
		if passNull >= 0 {
			a.PatchBranch19(passNull, a.Len())
		}
		e.commitGP(nd, d)
	}
}

func (e *irEmitter) emitV6LoadExpectedHeaderInline(dst Reg, typeIndex uint32) {
	if typeIndex < v6gc.CtxInlineHeaderCount {
		e.f.ld32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		cbzOff := e.f.a.Cbz32(dst)
		e.hdrStubs = append(e.hdrStubs, irHdrStub{
			cbzOff:    cbzOff,
			retOff:    e.f.a.Len(),
			dst:       dst,
			typeIndex: typeIndex,
		})
		return
	}
	e.f.a.SubImm64(dst, linMemReg, uint32(abi.GCNativeViewPtrOffset))
	e.f.ld64(dst, dst, 0)
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		e.f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		e.f.ld64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
		off := uint64(typeIndex) * 4
		for off > 16380 {
			chunk := off &^ uint64(0xFFF)
			if chunk > 0xFFF000 {
				chunk = 0xFFF000
			}
			e.f.a.AddImm64LSL12(dst, dst, uint32(chunk))
			off -= chunk
		}
		e.f.ld32(dst, dst, int32(off))
	}
}

func (e *irEmitter) emitGCV6StructGet(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	disp := int32(nd.imm32)
	base := e.loadGP(nd.arg0, X16)
	signed, wide := irMemSignedWide(sub)
	needsUnscaled := size > 1 && disp%int32(size) != 0
	canUseUnscaled := !signed && (size == 4 || size == 8) && sub != irMemF32 && sub != irMemF64 && disp >= -256 && disp <= 255
	if disp < 0 || disp > 4095*int32(size) || (needsUnscaled && !canUseUnscaled) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(nd.imm32))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		a.FLoadDisp(d, base, disp, f64)
		e.commitFP(nd, d)
		return
	}
	d := e.destGP(nd, X1)
	if signed {
		switch size {
		case 1:
			a.LdrsbImm(d, base, uint32(disp), wide)
		case 2:
			a.LdrshImm(d, base, uint32(disp), wide)
		default:
			a.LdrswImm(d, base, uint32(disp))
		}
	} else {
		switch size {
		case 1:
			a.Ldrb(d, base, uint32(disp))
		case 2:
			a.Ldrh(d, base, uint32(disp))
		case 4:
			if disp%4 != 0 {
				a.Ldur32(d, base, disp)
			} else {
				a.Load32(d, base, uint32(disp))
			}
		default:
			if disp%8 != 0 {
				a.Ldur64(d, base, disp)
			} else {
				a.Load64(d, base, uint32(disp))
			}
		}
	}
	e.commitGP(nd, d)
}

func (e *irEmitter) emitGCV6StructSet(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	needsBarrier := nd.sub&irMemRefBarrierFlag != 0
	if needsBarrier {
		e.clobberFlags()
		e.clobberX16()
		isNullStore := e.ir.nodes[nd.arg1].op.isConst() && e.ir.nodes[nd.arg1].imm64 == 0
		if isNullStore {
			// Storing ref.null can never create an old->young or candidate edge;
			// only MarkActive (SATB oldVal logging) requires the cold barrier stub.
			e.f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
		} else {
			e.f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffBarrierFlags)
		}
		brAt := a.Cbnz32(X16)
		fusedIdx := nd.imm32 == 0 && int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irGCV6ElemAddr
		var stubBase, stubIdx uint16 = nd.arg0, railIRNoVal
		if fusedIdx {
			pn := &e.ir.nodes[nd.arg0]
			stubBase, stubIdx = pn.arg0, pn.arg1
			e.emitGCV6RefStoreIndexed(pn.arg0, pn.arg1, nd.arg1)
		} else {
			e.emitGCV6RefStoreDisp(nd.arg0, int32(nd.imm32), nd.arg1)
		}
		e.refBarrierStubs = append(e.refBarrierStubs, irRefBarrierStub{
			branchAt:  brAt,
			resumeOff: a.Len(),
			baseID:    stubBase,
			idxID:     stubIdx,
			valID:     nd.arg1,
			disp:      int32(nd.imm32),
		})
		// Cold barrier stub clobbers X16/X17 before branching back to resumeOff.
		e.clobberX16()
		e.clobberScratchGP()
		return
	}
	if nd.imm32 == 0 && int(nd.arg0) < len(e.fused) && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irGCV6ElemAddr {
		pn := &e.ir.nodes[nd.arg0]
		if sub == irMemF32 || sub == irMemF64 {
			base := e.loadGP(pn.arg0, X16)
			idxReg := e.loadGP(pn.arg1, X17)
			v := e.loadFP(nd.arg1, 15)
			a.FStrIdxUXTWScaled(v, base, idxReg, sub == irMemF64)
			return
		}
		scratchCount := 0
		allocScratch := func() Reg {
			scratchCount++
			if scratchCount == 1 {
				return X16
			}
			return X17
		}
		loadReg := func(id uint16) Reg {
			if r := e.ir.nodes[id].physReg; r != regNone {
				return r
			}
			return e.loadGP(id, allocScratch())
		}
		base := loadReg(pn.arg0)
		idxReg := loadReg(pn.arg1)
		if vn := &e.ir.nodes[nd.arg1]; vn.op.isConst() && vn.imm64 == 0 {
			a.StrIdxUXTWScaled(a64.XZR, base, idxReg, size)
		} else if vn.physReg != regNone || scratchCount < 2 {
			v := loadReg(nd.arg1)
			a.StrIdxUXTWScaled(v, base, idxReg, size)
		} else {
			// All 3 operands are spilled/const and both X16/X17 are occupied:
			// fold base + uxtw(idxReg)<<shift into X16 to free X17 for val.
			a.AddExtUXTWShift(X16, base, idxReg, pn.sub)
			e.clobberX16()
			e.clobberScratchGP()
			v := e.loadGP(nd.arg1, X17)
			switch size {
			case 1:
				a.Strb(v, X16, 0)
			case 2:
				a.Strh(v, X16, 0)
			case 4:
				a.Store32(v, X16, 0)
			default:
				a.Store64(v, X16, 0)
			}
		}
		return
	}
	disp := int32(nd.imm32)
	base := e.loadGP(nd.arg0, X16)
	needsUnscaled := size > 1 && disp%int32(size) != 0
	canUseUnscaled := (size == 4 || size == 8) && sub != irMemF32 && sub != irMemF64 && disp >= -256 && disp <= 255
	if disp < 0 || disp > 4095*int32(size) || (needsUnscaled && !canUseUnscaled) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(nd.imm32))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		v := e.loadFP(nd.arg1, 15)
		a.FStoreDisp(base, disp, v, f64)
		return
	}
	var v Reg
	if vn := &e.ir.nodes[nd.arg1]; vn.op.isConst() && vn.imm64 == 0 {
		v = a64.XZR
	} else {
		v = e.loadGP(nd.arg1, X17)
	}
	switch size {
	case 1:
		a.Strb(v, base, uint32(disp))
	case 2:
		a.Strh(v, base, uint32(disp))
	case 4:
		if disp%4 != 0 {
			a.Stur32(v, base, disp)
		} else {
			a.Store32(v, base, uint32(disp))
		}
	default:
		if disp%8 != 0 {
			a.Stur64(v, base, disp)
		} else {
			a.Store64(v, base, uint32(disp))
		}
	}
}

func (e *irEmitter) emitGCV6RefStoreIndexed(baseID, idxID, valID uint16) {
	a := e.f.a
	scratchCount := 0
	allocScratch := func() Reg {
		scratchCount++
		if scratchCount == 1 {
			return X16
		}
		return X17
	}
	loadReg := func(id uint16) Reg {
		if r := e.ir.nodes[id].physReg; r != regNone {
			return r
		}
		return e.loadGP(id, allocScratch())
	}
	base := loadReg(baseID)
	idxReg := loadReg(idxID)
	if vn := &e.ir.nodes[valID]; vn.op.isConst() && vn.imm64 == 0 {
		a.StrIdxUXTWScaled(a64.XZR, base, idxReg, 4)
	} else if vn.physReg != regNone || scratchCount < 2 {
		v := loadReg(valID)
		a.StrIdxUXTWScaled(v, base, idxReg, 4)
	} else {
		// All 3 operands need scratch regs: fold base + uxtw(idxReg)<<2 into X16 to free X17.
		a.AddExtUXTWShift(X16, base, idxReg, 2)
		e.clobberX16()
		e.clobberScratchGP()
		v := e.loadGP(valID, X17)
		a.Store32(v, X16, 0)
	}
}

func (e *irEmitter) emitGCV6RefStoreDisp(baseID uint16, disp int32, valID uint16) {
	a := e.f.a
	base := e.loadGP(baseID, X16)
	if disp < 0 || disp > 4095*4 || (disp%4 != 0 && (disp < -256 || disp > 255)) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(disp))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	var v Reg
	if vn := &e.ir.nodes[valID]; vn.op.isConst() && vn.imm64 == 0 {
		v = a64.XZR
	} else {
		v = e.loadGP(valID, X17)
	}
	if disp%4 != 0 {
		a.Stur32(v, base, disp)
	} else {
		a.Store32(v, base, uint32(disp))
	}
}

func coldGPRegOff(r Reg) int32 {
	if r <= X15 {
		return int32(r) * 8
	}
	if r >= X21 && r <= X25 {
		return 128 + int32(r-X21)*8
	}
	return -1
}

func (e *irEmitter) emitV6LoadAllocHeader(dst Reg, typeIndex uint32) {
	if typeIndex < v6gc.CtxInlineHeaderCount {
		e.f.ld32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		return
	}
	// Do NOT use e.f.ld64(dst, linMemReg, -280): negative offsets < -256 clobber X16!
	e.f.a.SubImm64(dst, linMemReg, uint32(abi.GCNativeViewPtrOffset))
	e.f.ld64(dst, dst, 0)
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		e.f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		return
	}
	e.f.ld64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
	off := uint64(typeIndex) * 4
	for off > 16380 {
		chunk := off &^ uint64(0xFFF)
		if chunk > 0xFFF000 {
			chunk = 0xFFF000
		}
		e.f.a.AddImm64LSL12(dst, dst, uint32(chunk))
		off -= chunk
	}
	e.f.ld32(dst, dst, int32(off))
}

func (e *irEmitter) emitGCV6StructAlloc(nid uint16, nd *irNode) {
	a := e.f.a
	e.clobberFlags()
	e.clobberX16()
	e.clobberScratchGP()
	typeIdx := nd.imm32
	objSize := uint32(nd.imm64)
	zeroFields := nd.sub&1 != 0
	ptrFree := nd.sub&2 != 0
	allocPtrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	// Use two separate 8-byte LDRs instead of a 16-byte LDP so a tight
	// allocation loop's 8-byte STR to AllocPtr forwards in 1 cycle on Apple
	// Silicon without a partial-overlap LDP store-forwarding stall.
	e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
	e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
	var brLimit, brHdr int
	d := e.destGP(nd, X1)
	if nd.physReg != regNone {
		// Compute newPtr in d (dead before this def), keeping objAddr in X16.
		a.AddImm64(d, X16, objSize)
		e.f.cmpRR(d, X17, true)
		brLimit = a.Bcond(condA)
		e.emitV6LoadAllocHeader(X17, typeIdx)
		brHdr = a.Cbz32(X17)
		e.f.st64(gcMutatorCtxReg, allocPtrOff, d)
		e.f.st32(X16, 0, X17)
	} else {
		a.AddImm64(X16, X16, objSize)
		e.f.cmpRR(X16, X17, true)
		brLimit = a.Bcond(condA)
		e.emitV6LoadAllocHeader(X17, typeIdx)
		brHdr = a.Cbz32(X17)
		e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
		a.SubImm64(X16, X16, objSize)
		e.f.st32(X16, 0, X17)
	}
	if zeroFields && objSize > 4 {
		e.f.st32(X16, 4, a64.XZR)
		for zoff := uint32(8); zoff < objSize; zoff += 8 {
			if zoff+8 < objSize && zoff <= 504 {
				a.StpOffset(a64.XZR, a64.XZR, X16, int32(zoff))
				zoff += 8
			} else {
				e.f.st64(X16, int32(zoff), a64.XZR)
			}
		}
	}
	a.Sub64(d, X16, gcCageBaseReg)
	a.LsrImm(d, d, 2, false)
	e.commitGP(nd, d)
	// Cold alloc stub writes spilled results to homeSlot without populating X1/X17.
	e.clobberScratchGP()
	e.x16DecodeVal = nid
	e.structAllocStubs = append(e.structAllocStubs, irStructAllocStub{
		brLimit:    brLimit,
		brHdr:      brHdr,
		resumeOff:  a.Len(),
		typeIdx:    typeIdx,
		pos:        nd.pos,
		blk:        nd.block,
		dstReg:     nd.physReg,
		dstSlot:    nd.homeSlot,
		zeroFields: zeroFields,
	})
}

func (e *irEmitter) emitGCV6ArrayAlloc(nid uint16, nd *irNode) {
	a := e.f.a
	e.clobberFlags()
	e.clobberX16()
	e.clobberScratchGP()
	typeIdx := nd.imm32
	elemSize := uint32(nd.imm64)
	zeroElems := nd.sub&1 != 0
	ptrFree := nd.sub&2 != 0
	hasInit := nd.sub&4 != 0
	lenNd := &e.ir.nodes[nd.arg0]
	var initNd *irNode
	if hasInit {
		initNd = &e.ir.nodes[nd.arg1]
	}
	if lenNd.op.isConst() && (!hasInit || !initNd.typ.isFloat()) {
		initIsZero := zeroElems || (hasInit && initNd.op.isConst() && initNd.imm64 == 0)
		nElems := uint32(lenNd.imm64)
		objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
		if objSize <= 256 {
			allocPtrOff := int32(v6gc.CtxOffAllocPtr)
			if ptrFree {
				allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
			}
			e.clobberScratchGP()
			e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
			e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
			var brLimit, brHdr int
			d := e.destGP(nd, X1)
			// Only use d as a scratch for newPtr when d does not alias initNd.physReg.
			canUseD := nd.physReg != regNone && (!hasInit || initIsZero || initNd.op.isConst() || initNd.physReg != nd.physReg)
			if canUseD {
				a.AddImm64(d, X16, uint32(objSize))
				e.f.cmpRR(d, X17, true)
				brLimit = a.Bcond(condA)
				e.emitV6LoadAllocHeader(X17, typeIdx)
				brHdr = a.Cbz32(X17)
				e.f.st64(gcMutatorCtxReg, allocPtrOff, d)
				e.f.st32(X16, 0, X17)
			} else {
				a.AddImm64(X16, X16, uint32(objSize))
				e.f.cmpRR(X16, X17, true)
				brLimit = a.Bcond(condA)
				e.emitV6LoadAllocHeader(X17, typeIdx)
				brHdr = a.Cbz32(X17)
				e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
				a.SubImm64(X16, X16, uint32(objSize))
				e.f.st32(X16, 0, X17)
			}
			if nElems == 0 {
				e.f.st32(X16, 4, a64.XZR)
			} else {
				a.MovImm64(X17, uint64(nElems))
				e.f.st32(X16, 4, X17)
			}
			if initIsZero && objSize > 8 {
				for zoff := uint32(8); zoff < uint32(objSize); zoff += 8 {
					if zoff+8 < uint32(objSize) && zoff <= 504 {
						a.StpOffset(a64.XZR, a64.XZR, X16, int32(zoff))
						zoff += 8
					} else {
						e.f.st64(X16, int32(zoff), a64.XZR)
					}
				}
			} else if hasInit && nElems > 0 {
				var valR Reg
				if initNd.op.isConst() {
					a.MovImm64(X17, initNd.imm64)
					valR = X17
				} else {
					valR = e.loadGP(nd.arg1, X17)
				}
				if elemSize == 4 && nElems >= 2 {
					// Replicate 32-bit value into both halves of X17 and store 2/4 elems per store.
					e.clobberScratchGP()
					a.MovReg32(X17, valR)
					a.OrrShiftedReg(X17, X17, X17, a64.RegShiftLSL, 32, false)
					ei := uint32(0)
					for ; ei+4 <= nElems; ei += 4 {
						a.StpOffset(X17, X17, X16, int32(8+ei*4))
					}
					for ; ei+2 <= nElems; ei += 2 {
						e.f.st64(X16, int32(8+ei*4), X17)
					}
					if ei < nElems {
						a.Store32(X17, X16, 8+ei*4)
					}
				} else if elemSize == 8 && nElems >= 2 {
					ei := uint32(0)
					for ; ei+2 <= nElems; ei += 2 {
						a.StpOffset(valR, valR, X16, int32(8+ei*8))
					}
					if ei < nElems {
						a.Store64(valR, X16, 8+ei*8)
					}
				} else {
					for ei := uint32(0); ei < nElems; ei++ {
						off := 8 + ei*elemSize
						switch elemSize {
						case 1:
							a.Strb(valR, X16, off)
						case 2:
							a.Strh(valR, X16, off)
						case 4:
							a.Store32(valR, X16, off)
						case 8:
							a.Store64(valR, X16, off)
						}
					}
				}
			}
			a.Sub64(d, X16, gcCageBaseReg)
			a.LsrImm(d, d, 2, false)
			e.commitGP(nd, d)
			e.clobberScratchGP()
			e.x16DecodeVal = nid
			st := irArrayAllocStub{
				brDirect:   -1,
				brLen:      -1,
				brLimit:    brLimit,
				brHdr:      brHdr,
				resumeOff:  a.Len(),
				typeIdx:    typeIdx,
				pos:        nd.pos,
				blk:        nd.block,
				dstReg:     nd.physReg,
				dstSlot:    nd.homeSlot,
				lenIsConst: true,
				lenConst:   nElems,
				hasInit:    hasInit,
			}
			if hasInit {
				st.initIsConst = initNd.op.isConst()
				st.initIsFloat = initNd.typ.isFloat()
				st.initConst = initNd.imm64
				st.initReg = initNd.physReg
				st.initSlot = initNd.homeSlot
			}
			e.arrayAllocStubs = append(e.arrayAllocStubs, st)
			return
		}
	}
	// Dynamic small-array (len <= 16) inline nursery bump-alloc fast path
	// (works even when lenNd.physReg == nd.physReg!).
	if nd.physReg != regNone && lenNd.physReg != regNone &&
		(!hasInit || (!initNd.typ.isFloat() && initNd.physReg != nd.physReg &&
			(initNd.physReg != regNone || (initNd.op.isConst() && initNd.imm64 == 0)))) {
		d := nd.physReg
		lenR := lenNd.physReg
		allocPtrOff := int32(v6gc.CtxOffAllocPtr)
		if ptrFree {
			allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
		}
		var shift uint8
		switch elemSize {
		case 2:
			shift = 1
		case 4:
			shift = 2
		case 8:
			shift = 3
		}
		a.CmpImm32(lenR, 16)
		brLen := a.Bcond(condA)
		e.clobberScratchGP()
		e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
		e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
		a.Sub64(X17, X17, X16) // remaining = AllocLimit - AllocPtr
		if shift == 0 {
			a.MovReg32(X16, lenR)
		} else {
			a.LslImm(X16, lenR, shift, false)
		}
		a.AddImm64(X16, X16, 15)
		a.AndImm64(X16, X16, ^uint64(7)) // X16 = objSize (8..136)
		e.f.cmpRR(X16, X17, true)
		brLimit := a.Bcond(condA)
		e.emitV6LoadAllocHeader(X17, typeIdx)
		brHdr := a.Cbz32(X17)
		// Allocation is now guaranteed to succeed; safe to overwrite lenR (even if lenR == d).
		e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff) // X17 = objAddr
		a.Add64(X16, X17, X16)                      // X16 = newPtr
		e.f.st32(X17, 4, lenR)                      // obj.len = len (lenR now dead!)
		e.emitV6LoadAllocHeader(d, typeIdx)
		e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
		e.f.st32(X17, 0, d) // obj.header = hdr
		if zeroElems || hasInit {
			a.AddImm64(d, X17, 8) // d = cur = objAddr + 8
			e.f.cmpRR(d, X16, true)
			brDone := a.Bcond(condAE)
			loopTop := a.Len()
			if zeroElems || (hasInit && initNd.op.isConst() && initNd.imm64 == 0) {
				e.f.st64(d, 0, a64.XZR)
				a.AddImm64(d, d, 8)
			} else {
				valR := initNd.physReg
				switch elemSize {
				case 1:
					a.Strb(valR, d, 0)
				case 2:
					a.Strh(valR, d, 0)
				case 4:
					a.Store32(valR, d, 0)
				case 8:
					a.Store64(valR, d, 0)
				}
				a.AddImm64(d, d, elemSize)
			}
			e.f.cmpRR(d, X16, true)
			brLoop := a.Bcond(condB)
			a.PatchBranch19(brLoop, loopTop)
			a.PatchBranch19(brDone, a.Len())
		}
		a.MovReg64(X16, X17) // X16 = objAddr for x16DecodeVal
		a.Sub64(d, X16, gcCageBaseReg)
		a.LsrImm(d, d, 2, false)
		e.commitGP(nd, d)
		e.clobberScratchGP()
		e.x16DecodeVal = nid
		st := irArrayAllocStub{
			brDirect:  -1,
			brLen:     brLen,
			brLimit:   brLimit,
			brHdr:     brHdr,
			resumeOff: a.Len(),
			typeIdx:   typeIdx,
			pos:       nd.pos,
			blk:       nd.block,
			dstReg:    nd.physReg,
			dstSlot:   nd.homeSlot,
			lenReg:    lenNd.physReg,
			lenSlot:   lenNd.homeSlot,
			hasInit:   hasInit,
		}
		if hasInit {
			st.initIsConst = initNd.op.isConst()
			st.initIsFloat = initNd.typ.isFloat()
			st.initConst = initNd.imm64
			st.initReg = initNd.physReg
			st.initSlot = initNd.homeSlot
		}
		e.arrayAllocStubs = append(e.arrayAllocStubs, st)
		return
	}
	// Dynamic, uniform non-zero, or large (> 256B) array allocation: branch directly to cold stub.
	brDirect := a.Branch()
	st := irArrayAllocStub{
		brDirect:   brDirect,
		brLen:      -1,
		brLimit:    -1,
		brHdr:      -1,
		resumeOff:  a.Len(),
		typeIdx:    typeIdx,
		pos:        nd.pos,
		blk:        nd.block,
		dstReg:     nd.physReg,
		dstSlot:    nd.homeSlot,
		lenIsConst: lenNd.op.isConst(),
		lenConst:   uint32(lenNd.imm64),
		lenReg:     lenNd.physReg,
		lenSlot:    lenNd.homeSlot,
		hasInit:    hasInit,
	}
	if hasInit {
		st.initIsConst = initNd.op.isConst()
		st.initIsFloat = initNd.typ.isFloat()
		st.initConst = initNd.imm64
		st.initReg = initNd.physReg
		st.initSlot = initNd.homeSlot
	}
	e.arrayAllocStubs = append(e.arrayAllocStubs, st)
}

func (f *irFunc) ensureIdomForGC() {
	nBlocks := len(f.blocks)
	if nBlocks == 0 || len(f.rpo) == 0 {
		return
	}
	if cap(f.raRPOIdx) < nBlocks {
		f.raRPOIdx = irArenaMake[int](f.arena, nBlocks)
	} else {
		f.raRPOIdx = f.raRPOIdx[:nBlocks]
	}
	rpoIdx := f.raRPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	if cap(f.raIdom) < nBlocks {
		f.raIdom = irArenaMake[int](f.arena, nBlocks)
	} else {
		f.raIdom = f.raIdom[:nBlocks]
	}
	idom := f.raIdom
	for i := range idom {
		idom[i] = -1
	}
	idom[f.rpo[0]] = 0
	intersect := func(b1, b2 int) int {
		for b1 != b2 {
			for b1 > b2 {
				b1 = idom[f.rpo[b1]]
			}
			for b2 > b1 {
				b2 = idom[f.rpo[b2]]
			}
		}
		return b1
	}
	changed := true
	for changed {
		changed = false
		for _, bid := range f.rpo[1:] {
			newIdom := -1
			for _, p := range f.blocks[bid].preds {
				pi := rpoIdx[p]
				if pi >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = pi
					} else {
						newIdom = intersect(pi, newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}
	// Convert RPO indices to block IDs for O(depth) dominatesBlock checks.
	idom[f.rpo[0]] = int(f.rpo[0])
	for _, bid := range f.rpo[1:] {
		if pRPO := idom[bid]; pRPO >= 0 {
			idom[bid] = int(f.rpo[pRPO])
		}
	}
}

func (f *irFunc) dominatesBlock(dom, blk uint16) bool {
	if dom == blk {
		return true
	}
	if int(blk) >= len(f.raIdom) {
		return false
	}
	cur := int(blk)
	for cur >= 0 {
		if cur == int(dom) {
			return true
		}
		next := f.raIdom[cur]
		if next == cur || next < 0 {
			return false
		}
		cur = next
	}
	return false
}

func (e *irEmitter) collectGCRootsAtPos(blk uint16, pos int32, regToOff *[32]int32) []uint32 {
	f := e.ir
	nNodes := len(f.nodes)
	crossWords := (len(f.raCrossToVal) + 63) / 64
	if crossWords == 0 {
		crossWords = 1
	}
	bo := int(blk) * crossWords
	hasLiveSets := bo+crossWords <= len(f.raLiveIn) && bo+crossWords <= len(f.raLiveOut) && len(f.raValToCross) > 0

	isLiveOut := func(v uint16) bool {
		if !hasLiveSets || int(v) >= len(f.raValToCross) {
			return false
		}
		c := f.raValToCross[v]
		if c == railIRNoVal {
			return false
		}
		return f.raLiveOut[bo+int(c>>6)]&(uint64(1)<<(c&63)) != 0
	}

	isFused := func(v uint16) bool {
		return (int(v) < len(f.fused) && f.fused[v]) || (int(v) < len(e.fused) && e.fused[v])
	}

	var nodeUsesVal func(v, target uint16) bool
	nodeUsesVal = func(v, target uint16) bool {
		if v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		if v == target {
			return true
		}
		if isFused(v) {
			fn := &f.nodes[v]
			if nodeUsesVal(fn.arg0, target) {
				return true
			}
			if fn.arg1 != railIRNoVal && fn.op != irI32Eqz && fn.op != irI64Eqz && nodeUsesVal(fn.arg1, target) {
				return true
			}
			if fn.arg2 != railIRNoVal && (fn.op == irSelect || fn.op == irMemCopy || fn.op == irMemFill || fn.op == irV128Ternary || ((fn.op == irLoad || fn.op == irStore) && fn.sub&irMemConstBaseFlag != 0)) && nodeUsesVal(fn.arg2, target) {
				return true
			}
		}
		return false
	}

	b := &f.blocks[blk]
	usedAfterInBlock := func(target uint16) bool {
		if b.termCond != railIRNoVal && nodeUsesVal(b.termCond, target) {
			return true
		}
		for j := len(b.nodes) - 1; j >= 0; j-- {
			nid := b.nodes[j]
			nd := &f.nodes[nid]
			if nd.pos < pos {
				break
			}
			if nd.pos == pos {
				if nd.op == irGCV6ArrayAlloc && nd.arg1 != railIRNoVal && nodeUsesVal(nd.arg1, target) {
					return true
				}
				if nd.op == irGCV6StructAlloc && ((nd.arg0 != railIRNoVal && nodeUsesVal(nd.arg0, target)) || (nd.arg1 != railIRNoVal && nodeUsesVal(nd.arg1, target))) {
					return true
				}
				continue
			}
			if nd.dead || nd.op.isConst() || isFused(nid) {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					if nodeUsesVal(f.extraArgs[nd.arg0+k], target) {
						return true
					}
				}
			case irSelect, irMemCopy, irMemFill, irV128Ternary:
				if nodeUsesVal(nd.arg0, target) || nodeUsesVal(nd.arg1, target) || nodeUsesVal(nd.arg2, target) {
					return true
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irGCV6RefFunc:
			case irGCV6StructAlloc:
				if (nd.arg0 != railIRNoVal && nodeUsesVal(nd.arg0, target)) || (nd.arg1 != railIRNoVal && nodeUsesVal(nd.arg1, target)) {
					return true
				}
			case irLoad:
				if nodeUsesVal(nd.arg0, target) || (nd.sub&irMemConstBaseFlag != 0 && nodeUsesVal(nd.arg2, target)) {
					return true
				}
			case irStore:
				if nodeUsesVal(nd.arg0, target) || nodeUsesVal(nd.arg1, target) || (nd.sub&irMemConstBaseFlag != 0 && nodeUsesVal(nd.arg2, target)) {
					return true
				}
			case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap,
				irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64,
				irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6StructGet, irGCV6RefTest, irV128Unary:
				if nodeUsesVal(nd.arg0, target) {
					return true
				}
			default:
				if nodeUsesVal(nd.arg0, target) {
					return true
				}
				if nd.arg1 != railIRNoVal && nodeUsesVal(nd.arg1, target) {
					return true
				}
			}
		}
		return false
	}

	var offs []uint32
	consider := func(v uint16) {
		if int(v) >= nNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.isGCRef || vn.remat || vn.dead {
			return
		}
		if !isLiveOut(v) && !usedAfterInBlock(v) {
			return
		}
		var off int32 = -1
		if vn.physReg != regNone {
			off = regToOff[vn.physReg]
		} else if vn.homeSlot != railIRNoSlot {
			off = e.spillOff(vn.homeSlot)
		}
		if off >= 0 {
			for _, ex := range offs {
				if ex == uint32(off) {
					return
				}
			}
			offs = append(offs, uint32(off))
		}
	}

	// Exact set of values available before pos in blk:
	// 1) cross-block values live into blk,
	// 2) Phis defined at blk entry,
	// 3) block-local nodes defined strictly before pos in blk.
	if hasLiveSets {
		for w := 0; w < crossWords; w++ {
			for m := f.raLiveIn[bo+w]; m != 0; m &= m - 1 {
				c := w*64 + bits.TrailingZeros64(m)
				if c < len(f.raCrossToVal) {
					consider(f.raCrossToVal[c])
				}
			}
		}
	}
	for _, pnid := range b.phis {
		consider(pnid)
	}
	for _, nid := range b.nodes {
		if f.nodes[nid].pos >= pos {
			break
		}
		consider(nid)
	}

	// Sort ascending for RecordCallsite.
	for i := 1; i < len(offs); i++ {
		k := offs[i]
		j := i - 1
		for j >= 0 && offs[j] > k {
			offs[j+1] = offs[j]
			j--
		}
		offs[j+1] = k
	}
	return offs
}

func (e *irEmitter) recordGCCallsite(blk uint16, pos int32, saveGP regMask) {
	if !e.ir.hasGCAlloc || e.f.gcFrameRoots == nil || !e.f.gcFrameRoots.Candidate {
		return
	}
	var callRegMap [32]int32
	for i := range callRegMap {
		callRegMap[i] = -1
	}
	k := int32(0)
	for m := saveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		callRegMap[r] = e.callSaveBase + k*8
		k++
	}
	roots := e.collectGCRootsAtPos(blk, pos, &callRegMap)
	e.f.gcFrameRoots.RecordCallsite(uint32(e.f.a.Len()), 0, roots)
}

func (e *irEmitter) coldSaveUsesFullQ() bool {
	if e.ir.hasV128 {
		return true
	}
	for _, ah := range e.ir.altHomes {
		if ah.kind == irAltFPLane32 || ah.kind == irAltFPLane64 {
			return true
		}
	}
	return false
}

func (e *irEmitter) emitV6StructAllocStubs() error {
	if len(e.structAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()
	var coldRegMap [32]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for r := X0; r <= X15; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for r := X21; r <= X25; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for i := range e.structAllocStubs {
		st := &e.structAllocStubs[i]
		stubStart := a.Len()
		if !a.PatchBranch19(st.brLimit, stubStart) || !a.PatchBranch19(st.brHdr, stubStart) {
			return errRailIRFallback
		}
		// Save all live GP (X0..X15, X21..X25) and FP/SIMD regs into coldSaveBase.
		for r := X0; r <= X15; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		for r := X21; r <= X25; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.StrQ(SP, e.coldSaveBase+176+int32(vr)*16, vr)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+168+int32(vr)*8, vr, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+232+int32(vr-16)*8, vr, true)
			}
		}
		// Call gcStructAllocDefault (struct.new_default) or gcStructReserveDead
		// (struct.new, which skips defaultability checks and initializes all
		// fields immediately on return) via the synchronous host bridge.
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.collectGCRootsAtPos(st.blk, st.pos, &coldRegMap)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := gcStructReserveDead
		if st.zeroFields {
			helper = gcStructAllocDefault
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		a.MovImm64(X16, uint64(st.typeIdx))
		e.f.st64(X11, hcArgs, X16)
		a.MovImm64(X16, uint64(gcStructDispatchBit|payload))
		e.f.st32(X11, hcImportIdx, X16)
		a.MovImm64(X16, uint64(1|(1<<16)))
		e.f.st32(X11, hcNArgs, X16)
		e.f.ld64(X16, X11, hcTrampoline)
		a.Blr(X16)
		// Load allocated WasmRef result into destination slot/register save slot.
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.ld64(X0, X11, hcResults)
		if st.dstReg != regNone {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(st.dstReg), X0)
		} else if st.dstSlot != railIRNoSlot {
			e.f.st64(SP, e.spillOff(st.dstSlot), X0)
		}
		// Reload all FP and GP regs (getting relocated WasmRefs if GC ran!),
		// and populate X16 with Decode(newRef) so an immediately following
		// irGCV6Decode can reuse X16 on both fast and cold paths.
		a.AddShifted(X16, gcCageBaseReg, X0, 2, false)
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.LdrQ(vr, SP, e.coldSaveBase+176+int32(vr)*16)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+168+int32(vr)*8, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+232+int32(vr-16)*8, true)
			}
		}
		for r := X21; r <= X25; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		for r := X0; r <= X15; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

func (e *irEmitter) emitV6ArrayAllocStubs() error {
	if len(e.arrayAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()
	var coldRegMap [32]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for r := X0; r <= X15; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for r := X21; r <= X25; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for i := range e.arrayAllocStubs {
		st := &e.arrayAllocStubs[i]
		stubStart := a.Len()
		if st.brDirect >= 0 {
			if !a.PatchBranch26(st.brDirect, stubStart) {
				return errRailIRFallback
			}
		} else {
			if st.brLen >= 0 && !a.PatchBranch19(st.brLen, stubStart) {
				return errRailIRFallback
			}
			if !a.PatchBranch19(st.brLimit, stubStart) || !a.PatchBranch19(st.brHdr, stubStart) {
				return errRailIRFallback
			}
		}
		for r := X0; r <= X15; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		for r := X21; r <= X25; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.StrQ(SP, e.coldSaveBase+176+int32(vr)*16, vr)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+168+int32(vr)*8, vr, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+232+int32(vr-16)*8, vr, true)
			}
		}
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.collectGCRootsAtPos(st.blk, st.pos, &coldRegMap)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := gcArrayAllocDefault
		if st.hasInit {
			helper = gcArrayAllocUniform
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		argOff := int32(hcArgs)
		if st.hasInit {
			if st.initIsConst {
				a.MovImm64(X16, st.initConst)
			} else if st.initIsFloat {
				if st.initReg != regNone {
					if fullQ {
						e.f.ld64(X16, SP, e.coldSaveBase+176+int32(st.initReg)*16)
					} else {
						if st.initReg >= 8 {
							return errRailIRFallback
						}
						e.f.ld64(X16, SP, e.coldSaveBase+168+int32(st.initReg)*8)
					}
				} else if st.initSlot != railIRNoSlot {
					e.f.ld64(X16, SP, e.spillOff(st.initSlot))
				} else {
					return errRailIRFallback
				}
			} else if st.initReg != regNone {
				e.f.ld64(X16, SP, e.coldSaveBase+coldGPRegOff(st.initReg))
			} else if st.initSlot != railIRNoSlot {
				e.f.ld64(X16, SP, e.spillOff(st.initSlot))
			} else {
				return errRailIRFallback
			}
			e.f.st64(X11, argOff, X16)
			argOff += 8
		}
		if st.lenIsConst {
			a.MovImm64(X16, uint64(st.lenConst))
		} else if st.lenReg != regNone {
			e.f.ld32(X16, SP, e.coldSaveBase+coldGPRegOff(st.lenReg))
		} else if st.lenSlot != railIRNoSlot {
			e.f.ld32(X16, SP, e.spillOff(st.lenSlot))
		} else {
			return errRailIRFallback
		}
		e.f.st64(X11, argOff, X16)
		argOff += 8
		a.MovImm64(X16, uint64(st.typeIdx))
		e.f.st64(X11, argOff, X16)
		a.MovImm64(X16, uint64(gcStructDispatchBit|payload))
		e.f.st32(X11, hcImportIdx, X16)
		nArgs := uint64(2)
		if st.hasInit {
			nArgs = 3
		}
		a.MovImm64(X16, nArgs|(1<<16))
		e.f.st32(X11, hcNArgs, X16)
		e.f.ld64(X16, X11, hcTrampoline)
		a.Blr(X16)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.ld64(X0, X11, hcResults)
		if st.dstReg != regNone {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(st.dstReg), X0)
		} else if st.dstSlot != railIRNoSlot {
			e.f.st64(SP, e.spillOff(st.dstSlot), X0)
		}
		a.AddShifted(X16, gcCageBaseReg, X0, 2, false)
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.LdrQ(vr, SP, e.coldSaveBase+176+int32(vr)*16)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+168+int32(vr)*8, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+232+int32(vr-16)*8, true)
			}
		}
		for r := X21; r <= X25; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		for r := X0; r <= X15; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

// emitV6RefBarrierStubs emits out-of-line Yuasa SATB + dual-bit card-mark
// write-barrier stubs for traced-ref irGCV6StructSet nodes, plus a single
// shared satbFlushStub calling gcSATBFlush when the local SATB buffer is full.
func (e *irEmitter) emitV6RefBarrierStubs() error {
	if len(e.refBarrierStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()

	// Emit shared satbFlushStub first so every cold stub can BL to it.
	// Preserves all live RailIR GP (X0..X15, X29, X30) and FP/SIMD regs;
	// hcTrampoline preserves ARM64 callee-saved GP regs (X19..X28).
	flushStubOff := a.Len()
	flushFrame := uint32(336)
	if fullQ {
		flushFrame = 656 // 144 + 32*16
	}
	a.SubImm64(SP, SP, flushFrame)
	a.StpOffset(X0, X1, SP, 0)
	a.StpOffset(X2, X3, SP, 16)
	a.StpOffset(X4, X5, SP, 32)
	a.StpOffset(X6, X7, SP, 48)
	a.StpOffset(X8, X9, SP, 64)
	a.StpOffset(X10, X11, SP, 80)
	a.StpOffset(X12, X13, SP, 96)
	a.StpOffset(X14, X15, SP, 112)
	a.StpOffset(a64.FP, a64.LR, SP, 128)
	if fullQ {
		for vr := Reg(0); vr < 32; vr++ {
			a.StrQ(SP, 144+int32(vr)*16, vr)
		}
	} else {
		for vr := Reg(0); vr < 8; vr++ {
			a.FStoreDisp(SP, 144+int32(vr)*8, vr, true)
		}
		for vr := Reg(16); vr < 32; vr++ {
			a.FStoreDisp(SP, 208+int32(vr-16)*8, vr, true)
		}
	}
	e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
	a.MovImm64(X16, uint64(gcStructDispatchBit|gcSATBFlush))
	e.f.st32(X11, hcImportIdx, X16)
	e.f.st32(X11, hcNArgs, a64.XZR)
	e.f.ld64(X16, X11, hcTrampoline)
	a.Blr(X16)
	if fullQ {
		for vr := Reg(0); vr < 32; vr++ {
			a.LdrQ(vr, SP, 144+int32(vr)*16)
		}
	} else {
		for vr := Reg(0); vr < 8; vr++ {
			a.FLoadDisp(vr, SP, 144+int32(vr)*8, true)
		}
		for vr := Reg(16); vr < 32; vr++ {
			a.FLoadDisp(vr, SP, 208+int32(vr-16)*8, true)
		}
	}
	a.LdpOffset(X0, X1, SP, 0)
	a.LdpOffset(X2, X3, SP, 16)
	a.LdpOffset(X4, X5, SP, 32)
	a.LdpOffset(X6, X7, SP, 48)
	a.LdpOffset(X8, X9, SP, 64)
	a.LdpOffset(X10, X11, SP, 80)
	a.LdpOffset(X12, X13, SP, 96)
	a.LdpOffset(X14, X15, SP, 112)
	a.LdpOffset(a64.FP, a64.LR, SP, 128)
	a.AddImm64(SP, SP, flushFrame)
	a.Ret()

	for i := range e.refBarrierStubs {
		st := &e.refBarrierStubs[i]
		e.clobberX16()
		e.clobberScratchGP()
		if !a.PatchBranch19(st.branchAt, a.Len()) {
			return errRailIRFallback
		}
		// X16 holds BarrierFlags (bit 1 = MarkActive) or MarkActive (bit 0 = 1) when isNullStore.
		isNullVal := e.ir.nodes[st.valID].op.isConst() && e.ir.nodes[st.valID].imm64 == 0
		var skipSATB int
		if !isNullVal {
			a.TstImm32(X16, 2)
			skipSATB = a.Bcond(a64.CondEQ)
		} else {
			skipSATB = -1
		}
		a.LdpOffset(X16, X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		e.f.cmpRR(X16, X17, true)
		hasRoom := a.Bcond(condB)
		blSite := a.Bl()
		if !a.PatchBranch26(blSite, flushStubOff) {
			return errRailIRFallback
		}
		a.PatchBranch19(hasRoom, a.Len())
		e.clobberX16()
		e.clobberScratchGP()
		// Load oldVal into X17 (X16 is free as scratch for slotAddr computation).
		if st.idxID != railIRNoVal {
			rBase := e.loadGP(st.baseID, X16)
			rIdx := e.loadGP(st.idxID, X17)
			a.LdrIdxUXTWScaled(X17, rBase, rIdx, 4, false, false)
		} else {
			rBase := e.loadGP(st.baseID, X16)
			disp := st.disp
			if disp < 0 || disp > 4095*4 || (disp%4 != 0 && (disp < -256 || disp > 255)) {
				if disp >= 0 && disp <= 4095 {
					a.AddImm64(X16, rBase, uint32(disp))
				} else {
					a.MovImm64(X17, uint64(disp))
					a.Add64(X16, rBase, X17)
				}
				rBase = X16
				disp = 0
			}
			e.f.ld32(X17, rBase, disp)
		}
		e.f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		e.f.st32(X16, 0, X17)
		a.AddImm64(X16, X16, 4)
		e.f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)

		if skipSATB >= 0 {
			a.PatchBranch19(skipSATB, a.Len())
		}
		// Both paths arrive here with unknown X16/X17 contents.
		e.clobberX16()
		e.clobberScratchGP()
		// Store newVal to slot.
		if st.idxID != railIRNoVal {
			e.emitGCV6RefStoreIndexed(st.baseID, st.idxID, st.valID)
			e.clobberX16()
			e.clobberScratchGP()
			// Compute slotAddr = base + uint32(idx)*4 into X16.
			rBase := e.loadGP(st.baseID, X16)
			rIdx := e.loadGP(st.idxID, X17)
			a.MovReg32(X17, rIdx)
			a.AddShifted(X16, rBase, X17, 2, false)
		} else {
			e.emitGCV6RefStoreDisp(st.baseID, st.disp, st.valID)
			e.clobberX16()
			e.clobberScratchGP()
			rBase := e.loadGP(st.baseID, X16)
			if st.disp == 0 {
				if rBase != X16 {
					a.MovReg64(X16, rBase)
				}
			} else if st.disp >= 0 && st.disp <= 4095 {
				a.AddImm64(X16, rBase, uint32(st.disp))
			} else {
				a.MovImm64(X17, uint64(st.disp))
				a.Add64(X16, rBase, X17)
			}
		}
		// Dual-bit card mark: cardTable[(slotAddr - CAGE_BASE) >> 9] = 0x03.
		a.Sub64(X16, X16, gcCageBaseReg)
		a.LsrImm(X16, X16, 9, false)
		e.f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffCardTableBase))
		a.Add64(X16, X17, X16)
		a.MovImm32(X17, 3)
		a.Strb(X17, X16, 0)
		e.clobberX16()
		e.clobberScratchGP()

		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

func (e *irEmitter) emitGCV6ArrayLoad(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	base := e.loadGP(nd.arg0, X16)
	idxReg := e.loadGP(nd.arg1, X17)
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
		e.commitFP(nd, d)
		return
	}
	signed, wide := irMemSignedWide(sub)
	d := e.destGP(nd, X1)
	a.LdrIdxUXTWScaled(d, base, idxReg, size, signed, wide)
	e.commitGP(nd, d)
}

func (e *irEmitter) emitGCV6ElemAddr(nd *irNode) {
	a := e.f.a
	base := e.loadGP(nd.arg0, X16)
	idxReg := e.loadGP(nd.arg1, X17)
	d := e.destGP(nd, X1)
	e.clobberScratchGP()
	a.MovReg32(X17, idxReg) // zero-extend i32 index to 64-bit
	a.AddShifted(d, base, X17, nd.sub, false)
	e.commitGP(nd, d)
}

func (e *irEmitter) emitMemCopy(nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	defer e.clobberX16()
	defer e.clobberScratchGP()
	defer e.clobberScratchFP()
	a := e.f.a
	rDst := e.loadGP(nd.arg0, X0)
	a.MovReg32(X0, rDst)
	rSrc := e.loadGP(nd.arg1, X1)
	a.MovReg32(X1, rSrc)

	// Fast path: small constant length (<= 64B) unrolled straight-line with
	// load-all-before-store-all overlap safety and zero loop branches.
	if cntNd := &e.ir.nodes[nd.arg2]; cntNd.op == irConstI32 {
		n := uint32(cntNd.imm64)
		if n <= 64 {
			e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
			if n > 0 {
				a.SubsImm64(X17, X17, n)
				e.f.trapIf(condB, trapMemOOB)
			}
			e.f.cmpRR(X0, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			e.f.cmpRR(X1, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			a.Add64(X0, X0, linMemReg)
			a.Add64(X1, X1, linMemReg)
			ni := int32(n)
			switch {
			case n == 1:
				a.Ldrb(X17, X1, 0)
				a.Strb(X17, X0, 0)
			case n == 2:
				a.Ldrh(X17, X1, 0)
				a.Strh(X17, X0, 0)
			case n == 3:
				a.Ldrh(X16, X1, 0)
				a.Ldrb(X17, X1, 2)
				a.Strh(X16, X0, 0)
				a.Strb(X17, X0, 2)
			case n == 4:
				a.Load32(X17, X1, 0)
				a.Store32(X17, X0, 0)
			case n < 8:
				a.Ldur32(X16, X1, 0)
				a.Ldur32(X17, X1, ni-4)
				a.Stur32(X16, X0, 0)
				a.Stur32(X17, X0, ni-4)
			case n == 8:
				a.Load64(X17, X1, 0)
				a.Store64(X17, X0, 0)
			case n < 16:
				a.Ldur64(X16, X1, 0)
				a.Ldur64(X17, X1, ni-8)
				a.Stur64(X16, X0, 0)
				a.Stur64(X17, X0, ni-8)
			case n == 16:
				a.LdrQ(0, X1, 0)
				a.StrQ(X0, 0, 0)
			case n < 32:
				a.LdrQ(0, X1, 0)
				a.LdrQ(1, X1, ni-16)
				a.StrQ(X0, 0, 0)
				a.StrQ(X0, ni-16, 1)
			case n == 32:
				a.LdpQ(0, 1, X1, 0)
				a.StpQ(0, 1, X0, 0)
			case n <= 48:
				a.LdpQ(0, 1, X1, 0)
				a.LdrQ(31, X1, ni-16)
				a.StpQ(0, 1, X0, 0)
				a.StrQ(X0, ni-16, 31)
			default: // 49..64
				a.LdpQ(0, 1, X1, 0)
				a.LdrQ(31, X1, 32)
				a.Ldur64(X16, X1, ni-16)
				a.Ldur64(X17, X1, ni-8)
				a.StpQ(0, 1, X0, 0)
				a.StrQ(X0, 32, 31)
				a.Stur64(X16, X0, ni-16)
				a.Stur64(X17, X0, ni-8)
			}
			return
		}
	}

	rCnt := e.loadGP(nd.arg2, X16)
	a.MovReg32(X16, rCnt)

	// Exact Wasm 3.0 bounds check (including count == 0):
	// memBytes - count >= 0 && dst <= memBytes - count && src <= memBytes - count.
	e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
	a.Subs64(X17, X17, X16)
	e.f.trapIf(condB, trapMemOOB)
	e.f.cmpRR(X0, X17, true)
	e.f.trapIf(condA, trapMemOOB)
	e.f.cmpRR(X1, X17, true)
	e.f.trapIf(condA, trapMemOOB)

	doneZero := a.Cbz64(X16)
	a.Add64(X0, X0, linMemReg)
	a.Add64(X1, X1, linMemReg)

	// Fast path for small/medium copies (<= 64B): load-all-before-store-all
	// overlapping chunks are 100% overlap-safe in both directions with zero loops.
	a.CmpImm64(X16, 64)
	gt64 := a.Bcond(condA)

	a.CmpImm64(X16, 32)
	le32 := a.Bcond(condBE)
	// 33..64B: two 32B Q-pairs overlapping.
	a.LdpQ(0, 1, X1, 0)
	a.Add64(X17, X1, X16)
	a.LdpQ(15, 31, X17, -32)
	a.StpQ(0, 1, X0, 0)
	a.Add64(X17, X0, X16)
	a.StpQ(15, 31, X17, -32)
	done33 := a.Branch()

	e.f.patchBranch19(le32, a.Len())
	a.CmpImm64(X16, 16)
	lt16 := a.Bcond(condB)
	// 16..32B: two 16B Q vectors overlapping.
	a.LdrQ(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.LdrQ(1, X17, -16)
	a.StrQ(X0, 0, 0)
	a.Add64(X17, X0, X16)
	a.StrQ(X17, -16, 1)
	done16 := a.Branch()

	e.f.patchBranch19(lt16, a.Len())
	a.CmpImm64(X16, 8)
	lt8 := a.Bcond(condB)
	// 8..15B: two 8B loads/stores overlapping.
	a.LdrD(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.Ldur64(X17, X17, -8)
	a.StrD(X0, 0, 0)
	a.Add64(X1, X0, X16)
	a.Stur64(X17, X1, -8)
	done8 := a.Branch()

	e.f.patchBranch19(lt8, a.Len())
	a.CmpImm64(X16, 4)
	lt4 := a.Bcond(condB)
	// 4..7B: two 4B loads/stores overlapping.
	a.LdrS(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.Ldur32(X17, X17, -4)
	a.StrS(X0, 0, 0)
	a.Add64(X1, X0, X16)
	a.Stur32(X17, X1, -4)
	done4 := a.Branch()

	e.f.patchBranch19(lt4, a.Len())
	a.CmpImm64(X16, 2)
	lt2 := a.Bcond(condB)
	// 2..3B: halfword + trailing byte, load-all before store-all.
	a.SubImm64(X16, X16, 1)
	a.Ldrh(X17, X1, 0)
	a.Add64(X1, X1, X16)
	a.Ldrb(X1, X1, 0)
	a.Strh(X17, X0, 0)
	a.Add64(X0, X0, X16)
	a.Strb(X1, X0, 0)
	done2 := a.Branch()

	e.f.patchBranch19(lt2, a.Len())
	// 1B.
	a.Ldrb(X17, X1, 0)
	a.Strb(X17, X0, 0)
	done1 := a.Branch()

	// Large copies (> 64B): check dst == src and overlap direction.
	e.f.patchBranch19(gt64, a.Len())
	a.Sub64(X17, X0, X1)
	doneSame := a.Cbz64(X17)
	e.f.cmpRR(X17, X16, true) // (uint64)(dst - src) < count iff src < dst < src+count
	bwdBr := a.Bcond(condB)

	// Forward copy (> 64B): software-pipelined 32B-aligned loop with branchless
	// overlapping 32B tail (matching platform memmove).
	// - Disjoint & >= 16 KiB: LDNP + STNP (streaming, avoids L1/L2 write-allocate).
	// - Disjoint & < 16 KiB:  LDNP + STP  (keeps destination warm without polluting L1 with source).
	// - Forward overlap (dst < src < dst+count): LDP + STP (safe even for src == dst+1 because
	//   q15,q31 and q0,q1 are preloaded ahead of the store, and x1 >= dst+33 > dst+32).
	emitFwdPipelined := func(ntLoad, ntStore bool) int {
		load32 := func(qA, qB Reg, base Reg, off int32) {
			if ntLoad {
				a.LdnpQ(qA, qB, base, off)
			} else {
				a.LdpQ(qA, qB, base, off)
			}
		}
		store32 := func(qA, qB Reg, base Reg, off int32) {
			if ntStore {
				a.StnpQ(qA, qB, base, off)
			} else {
				a.StpQ(qA, qB, base, off)
			}
		}
		load32(15, 31, X1, 0)
		a.AndImm64(X17, X0, 31)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 32) // advance = 32 - (dst & 31) in [1..32]
		a.Add64(X1, X1, X17)
		load32(0, 1, X1, 0)
		a.AddImm64(X1, X1, 32)
		store32(15, 31, X0, 0)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 65 - 32 = 33
		a.SubsImm64(X16, X16, 64)
		skipLoop := a.Bcond(condBE) // R <= 64 -> X16 in [-31..0]
		loopTop := a.Len()
		store32(0, 1, X0, 0)
		a.AddImm64(X0, X0, 32)
		load32(0, 1, X1, 0)
		a.AddImm64(X1, X1, 32)
		a.SubsImm64(X16, X16, 32)
		e.f.patchBranch19(a.Bcond(condA), loopTop)
		e.f.patchBranch19(skipLoop, a.Len())
		a.Add64(X1, X1, X16)
		load32(15, 31, X1, 0)
		store32(0, 1, X0, 0)
		a.Add64(X0, X0, X16)
		store32(15, 31, X0, 32)
		return a.Branch()
	}

	// Forward copy (> 64B):
	// - Disjoint & >= 256 KiB: 128B-aligned software-pipelined LDNP + STNP (streaming DRAM bandwidth).
	// - Disjoint & 320B..<256 KiB: 128B-aligned software-pipelined LDP + STP (full L1/L2 cache bandwidth,
	//   avoiding non-temporal L2 eviction on cache-resident buffers).
	// - Small disjoint (65..319B) or forward overlap (dst < src < dst+count): 32B-aligned cached LDP + STP.
	emitFwd128 := func(nt bool) int {
		load32 := func(qA, qB Reg, base Reg, off int32) {
			if nt {
				a.LdnpQ(qA, qB, base, off)
			} else {
				a.LdpQ(qA, qB, base, off)
			}
		}
		store32 := func(qA, qB Reg, base Reg, off int32) {
			if nt {
				a.StnpQ(qA, qB, base, off)
			} else {
				a.StpQ(qA, qB, base, off)
			}
		}
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		a.AndImm64(X17, X0, 127)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 128) // advance = 128 - (dst & 127) in [1..128]
		a.Add64(X1, X1, X17)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 320 - 128 = 192
		// Preload first 64B chunk into (q0, q1, q15, q31); X1 advances to src_cur + 64.
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		a.AddImm64(X1, X1, 64)
		a.SubsImm64(X16, X16, 192)
		skip128 := a.Bcond(condBE) // R == 192 -> X16 == 0, drain + 128B tail covers all 192B
		loop128 := a.Len()
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		a.AddImm64(X0, X0, 128)
		a.AddImm64(X1, X1, 128)
		a.SubsImm64(X16, X16, 128)
		e.f.patchBranch19(a.Bcond(condA), loop128) // b.hi: R > 192
		e.f.patchBranch19(skip128, a.Len())
		// Drain preloaded 64B and cover remaining 1..128B with an overlapping 128B tail:
		// X1+X16 = src_end - 128, X0+X16+64 = dst_end - 128.
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		a.Add64(X1, X1, X16)
		a.Add64(X0, X0, X16)
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		store32(0, 1, X0, 128)
		store32(15, 31, X0, 160)
		return a.Branch()
	}

	// Streaming 128B-ahead software-pipelined cache-line copy (>= 256 KiB, disjoint):
	// Temporarily save q2..q5 on SP (64B) so we keep 128B preloaded ahead of stores
	// (2x the prefetch distance of the 4-reg tier) while issuing aligned 128B STNP lines.
	emitFwd128NT := func() int {
		a.SubImm64(SP, SP, 64)
		a.StpQ(2, 3, SP, 0)
		a.StpQ(4, 5, SP, 32)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AndImm64(X17, X0, 127)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 128) // advance = 128 - (dst & 127) in [1..128]
		a.Add64(X1, X1, X17)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 256 KiB - 128
		// Preload full 128B ahead into (q0..q3, q4,q5,q15,q31); X1 advances by 128.
		// Main loop is 256B-unrolled (2x 128B aligned STNP cache lines per iter)
		// to halve pointer/branch overhead on multi-megabyte streaming copies.
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.AddImm64(X1, X1, 128)
		a.SubsImm64(X16, X16, 384)
		loop256 := a.Len()
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 128)
		a.StnpQ(2, 3, X0, 160)
		a.LdnpQ(0, 1, X1, 128)
		a.LdnpQ(2, 3, X1, 160)
		a.StnpQ(4, 5, X0, 192)
		a.StnpQ(15, 31, X0, 224)
		a.LdnpQ(4, 5, X1, 192)
		a.LdnpQ(15, 31, X1, 224)
		a.AddImm64(X0, X0, 256)
		a.AddImm64(X1, X1, 256)
		a.SubsImm64(X16, X16, 256)
		e.f.patchBranch19(a.Bcond(condA), loop256)
		// Drain preloaded 128B to [X0..X0+127]; remaining R_tail = X16 + 256 in [1..256].
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AddImm64(X0, X0, 128)
		a.AddImm64(X16, X16, 128)
		a.CmpImm64(X16, 0)
		skipTail128 := a.Bcond(condLE) // signed <= 0 iff R_tail <= 128
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AddImm64(X1, X1, 128)
		a.AddImm64(X0, X0, 128)
		a.SubImm64(X16, X16, 128)
		e.f.patchBranch19(skipTail128, a.Len())
		// Final overlapping 128B tail: X16 in [-127..0] -> X1+X16 = src_end-128, X0+X16 = dst_end-128.
		a.Add64(X1, X1, X16)
		a.Add64(X0, X0, X16)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.LdpQ(2, 3, SP, 0)
		a.LdpQ(4, 5, SP, 32)
		a.AddImm64(SP, SP, 64)
		return a.Branch()
	}

	a.Sub64(X17, X1, X0)
	e.f.cmpRR(X17, X16, true) // unsigned (src - dst) < count iff dst < src < dst+count
	fwdOverlapBr := a.Bcond(condB)

	a.CmpImm64(X16, 320)
	fwdSmallBr := a.Bcond(condB)

	a.CmpImm64LSL12(X16, 0x40000) // 256 KiB
	fwdMedDisjointBr := a.Bcond(condB)

	doneFwdNT := emitFwd128NT()

	e.f.patchBranch19(fwdMedDisjointBr, a.Len())
	doneFwdDisjoint := emitFwd128(false)

	e.f.patchBranch19(fwdSmallBr, a.Len())
	e.f.patchBranch19(fwdOverlapBr, a.Len())
	fwdEnd := emitFwdPipelined(false, false)

	// Backward copy (> 64B, src < dst < src + count): 64B Q-pair loop, bit-tested tail.
	e.f.patchBranch19(bwdBr, a.Len())
	a.Add64(X0, X0, X16)
	a.Add64(X1, X1, X16)
	bwd64 := a.Len()
	a.SubImm64(X1, X1, 64)
	a.SubImm64(X0, X0, 64)
	// Load full 64B before storing any byte so even dst-src == 1 is exact.
	a.LdpQ(0, 1, X1, 0)
	a.LdpQ(15, 31, X1, 32)
	a.StpQ(15, 31, X0, 32)
	a.StpQ(0, 1, X0, 0)
	a.SubImm64(X16, X16, 64)
	a.CmpImm64(X16, 64)
	e.f.patchBranch19(a.Bcond(condAE), bwd64)

	a.TstImm64(X16, 32)
	skipB32 := a.Bcond(condE)
	a.SubImm64(X1, X1, 32)
	a.SubImm64(X0, X0, 32)
	a.LdpQ(0, 1, X1, 0)
	a.StpQ(0, 1, X0, 0)
	e.f.patchBranch19(skipB32, a.Len())

	a.TstImm64(X16, 16)
	skipB16 := a.Bcond(condE)
	a.SubImm64(X1, X1, 16)
	a.SubImm64(X0, X0, 16)
	a.LdrQ(0, X1, 0)
	a.StrQ(X0, 0, 0)
	e.f.patchBranch19(skipB16, a.Len())

	a.TstImm64(X16, 8)
	skipB8 := a.Bcond(condE)
	a.SubImm64(X1, X1, 8)
	a.SubImm64(X0, X0, 8)
	a.Load64(X17, X1, 0)
	a.Store64(X17, X0, 0)
	e.f.patchBranch19(skipB8, a.Len())

	a.TstImm64(X16, 4)
	skipB4 := a.Bcond(condE)
	a.SubImm64(X1, X1, 4)
	a.SubImm64(X0, X0, 4)
	a.Load32(X17, X1, 0)
	a.Store32(X17, X0, 0)
	e.f.patchBranch19(skipB4, a.Len())

	a.TstImm64(X16, 2)
	skipB2 := a.Bcond(condE)
	a.SubImm64(X1, X1, 2)
	a.SubImm64(X0, X0, 2)
	a.Ldrh(X17, X1, 0)
	a.Strh(X17, X0, 0)
	e.f.patchBranch19(skipB2, a.Len())

	a.TstImm64(X16, 1)
	skipB1 := a.Bcond(condE)
	a.SubImm64(X1, X1, 1)
	a.SubImm64(X0, X0, 1)
	a.Ldrb(X17, X1, 0)
	a.Strb(X17, X0, 0)
	e.f.patchBranch19(skipB1, a.Len())

	endPC := a.Len()
	e.f.patchBranch19(doneZero, endPC)
	e.f.patchBranch26(done33, endPC)
	e.f.patchBranch26(done16, endPC)
	e.f.patchBranch26(done8, endPC)
	e.f.patchBranch26(done4, endPC)
	e.f.patchBranch26(done2, endPC)
	e.f.patchBranch26(done1, endPC)
	e.f.patchBranch19(doneSame, endPC)
	e.f.patchBranch26(doneFwdNT, endPC)
	e.f.patchBranch26(doneFwdDisjoint, endPC)
	e.f.patchBranch26(fwdEnd, endPC)
}

func (e *irEmitter) emitMemFill(nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	defer e.clobberX16()
	defer e.clobberScratchGP()
	defer e.clobberScratchFP()
	a := e.f.a
	rDst := e.loadGP(nd.arg0, X0)
	a.MovReg32(X0, rDst)

	valNd := &e.ir.nodes[nd.arg1]
	isConstVal := valNd.op == irConstI32
	var constByte uint8
	if isConstVal {
		constByte = uint8(valNd.imm64)
	}
	prepFillReg := func() Reg {
		if isConstVal {
			if constByte == 0 {
				return a64.XZR
			}
			a.MovImm64(X1, uint64(constByte)*0x0101010101010101)
			return X1
		}
		rVal := e.loadGP(nd.arg1, X1)
		a.AndImm32(X1, rVal, 0xFF)
		a.MovImm64(X17, 0x0101010101010101)
		a.Mul64(X1, X1, X17)
		return X1
	}

	// Fast path: small constant length (<= 64B) unrolled straight-line.
	if cntNd := &e.ir.nodes[nd.arg2]; cntNd.op == irConstI32 {
		n := uint32(cntNd.imm64)
		if n <= 64 {
			e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
			if n > 0 {
				a.SubsImm64(X17, X17, n)
				e.f.trapIf(condB, trapMemOOB)
			}
			e.f.cmpRR(X0, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			fillReg := prepFillReg()
			a.Add64(X0, X0, linMemReg)
			ni := int32(n)
			switch {
			case n == 1:
				a.Strb(fillReg, X0, 0)
			case n == 2:
				a.Strh(fillReg, X0, 0)
			case n == 3:
				a.Strh(fillReg, X0, 0)
				a.Strb(fillReg, X0, 2)
			case n == 4:
				a.Store32(fillReg, X0, 0)
			case n < 8:
				a.Stur32(fillReg, X0, 0)
				a.Stur32(fillReg, X0, ni-4)
			case n == 8:
				a.Store64(fillReg, X0, 0)
			case n < 16:
				a.Stur64(fillReg, X0, 0)
				a.Stur64(fillReg, X0, ni-8)
			default: // 16..64
				off := int32(0)
				for ; off+16 <= ni; off += 16 {
					a.StpOffset(fillReg, fillReg, X0, off)
				}
				rem := ni - off
				if rem > 8 {
					a.Stur64(fillReg, X0, ni-16)
					a.Stur64(fillReg, X0, ni-8)
				} else if rem > 0 {
					a.Stur64(fillReg, X0, ni-8)
				}
			}
			return
		}
	}

	rCnt := e.loadGP(nd.arg2, X16)
	a.MovReg32(X16, rCnt)

	// Exact Wasm 3.0 bounds check (including count == 0).
	e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
	a.Subs64(X17, X17, X16)
	e.f.trapIf(condB, trapMemOOB)
	e.f.cmpRR(X0, X17, true)
	e.f.trapIf(condA, trapMemOOB)

	doneZero := a.Cbz64(X16)
	fillReg := prepFillReg()
	if isConstVal {
		a.NeonMoviB(0, constByte)
	} else {
		a.NeonDupGprB(0, fillReg)
	}
	a.Add64(X0, X0, linMemReg)

	// Small/medium fills (< 64B): branchless overlapping stores.
	a.CmpImm64(X16, 64)
	ge64 := a.Bcond(condAE)

	a.CmpImm64(X16, 32)
	lt32 := a.Bcond(condB)
	a.StpQ(0, 0, X0, 0)
	a.Add64(X17, X0, X16)
	a.StpQ(0, 0, X17, -32)
	doneF32 := a.Branch()

	e.f.patchBranch19(lt32, a.Len())
	a.CmpImm64(X16, 16)
	lt16 := a.Bcond(condB)
	a.StrQ(X0, 0, 0)
	a.Add64(X17, X0, X16)
	a.StrQ(X17, -16, 0)
	doneF16 := a.Branch()

	e.f.patchBranch19(lt16, a.Len())
	a.CmpImm64(X16, 8)
	lt8 := a.Bcond(condB)
	a.Store64(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.Stur64(fillReg, X17, -8)
	doneF8 := a.Branch()

	e.f.patchBranch19(lt8, a.Len())
	a.CmpImm64(X16, 4)
	lt4 := a.Bcond(condB)
	a.Store32(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.Stur32(fillReg, X17, -4)
	doneF4 := a.Branch()

	e.f.patchBranch19(lt4, a.Len())
	a.CmpImm64(X16, 2)
	lt2 := a.Bcond(condB)
	a.Strh(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.SubImm64(X17, X17, 1)
	a.Strb(fillReg, X17, 0)
	doneF2 := a.Branch()

	e.f.patchBranch19(lt2, a.Len())
	a.Strb(fillReg, X0, 0)
	doneF1 := a.Branch()

	// Large fills (>= 64B): DC ZVA for >= 32 KiB zero fills (matching platform bzero,
	// avoiding MRS DCZID_EL0 and cache eviction on < 32 KiB allocations), non-temporal
	// STNP for >= 32 KiB non-zero fills, and 64B-aligned STP loop for 64B..32 KiB.
	e.f.patchBranch19(ge64, a.Len())
	var doneZVA, doneNTFill int
	hasDoneZVA := false
	hasDoneNTFill := false
	if isConstVal && constByte == 0 {
		// X1 is free when fillReg == XZR; use it for DC ZVA block size (64 or 128).
		a.CmpImm64LSL12(X16, 0x8000)
		skipZVA := a.Bcond(condB)
		a.ReadDCZID(X17)
		a.AndImm32(X17, X17, 31)
		a.SubImm32(X17, X17, 4)
		a.CmpImm32(X17, 1)
		unsupZVA := a.Bcond(condA)
		a.MovImm64(X1, 64)
		a.Lslv64(X1, X1, X17)
		// Non-temporal 128B prefix covers up to the next 64B or 128B ZVA block boundary.
		for off := int32(0); off < 128; off += 32 {
			a.StnpQ(0, 0, X0, off)
		}
		a.SubImm64(X17, X1, 1)
		a.And64(X17, X0, X17)
		a.Sub64(X17, X1, X17) // advance in [1..zvaSize]
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17)
		// Bottom-tested 4-instruction DC ZVA loop (1 branch per cache line).
		a.Subs64(X16, X16, X1)
		skipZVALoop := a.Bcond(condB)
		zvaLoop := a.Len()
		a.ZeroCacheLine(X0)
		a.Add64(X0, X0, X1)
		a.Subs64(X16, X16, X1)
		e.f.patchBranch19(a.Bcond(condAE), zvaLoop)
		e.f.patchBranch19(skipZVALoop, a.Len())
		a.Add64(X16, X16, X1)
		// Remaining X16 < zvaSize <= 128; original count >= 32768 >= 128, so an
		// overlapping 128B STNP tail at [end-128, end) finishes branchlessly.
		a.Add64(X0, X0, X16)
		a.StnpQ(0, 0, X0, -128)
		a.StnpQ(0, 0, X0, -96)
		a.StnpQ(0, 0, X0, -64)
		a.StnpQ(0, 0, X0, -32)
		doneZVA = a.Branch()
		hasDoneZVA = true
		e.f.patchBranch19(skipZVA, a.Len())
		e.f.patchBranch19(unsupZVA, a.Len())
	} else {
		// Non-zero fill >= 32 KiB: 64B-aligned non-temporal STNP loop.
		a.CmpImm64LSL12(X16, 0x8000)
		skipNTFill := a.Bcond(condB)
		a.StnpQ(0, 0, X0, 0)
		a.StnpQ(0, 0, X0, 32)
		a.AndImm64(X17, X0, 63)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 64)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17)
		a.SubsImm64(X16, X16, 64)
		skipNTLoop := a.Bcond(condB)
		ntFillLoop := a.Len()
		a.StnpQ(0, 0, X0, 0)
		a.StnpQ(0, 0, X0, 32)
		a.AddImm64(X0, X0, 64)
		a.SubsImm64(X16, X16, 64)
		e.f.patchBranch19(a.Bcond(condAE), ntFillLoop)
		e.f.patchBranch19(skipNTLoop, a.Len())
		a.AddImm64(X16, X16, 64)
		a.Add64(X0, X0, X16)
		a.StnpQ(0, 0, X0, -64)
		a.StnpQ(0, 0, X0, -32)
		doneNTFill = a.Branch()
		hasDoneNTFill = true
		e.f.patchBranch19(skipNTFill, a.Len())
	}

	// Cached fill (64B .. <32 KiB): align dst to 64B, stream 64B per iteration, then
	// cover the tail with a single branchless overlapping 64B store.
	a.StpQ(0, 0, X0, 0)
	a.StpQ(0, 0, X0, 32)
	a.AndImm64(X17, X0, 63)
	a.Sub64(X17, a64.XZR, X17)
	a.AddImm64(X17, X17, 64) // advance = 64 - (dst & 63) in [1..64]
	a.Add64(X0, X0, X17)
	a.Sub64(X16, X16, X17)
	a.SubsImm64(X16, X16, 64)
	skipF64 := a.Bcond(condB)
	fill64 := a.Len()
	a.StpQ(0, 0, X0, 0)
	a.StpQ(0, 0, X0, 32)
	a.AddImm64(X0, X0, 64)
	a.SubsImm64(X16, X16, 64)
	e.f.patchBranch19(a.Bcond(condAE), fill64)
	e.f.patchBranch19(skipF64, a.Len())
	a.AddImm64(X16, X16, 64)

	// Final overlapping 64B store covers [end-64, end) since original count >= 64.
	a.Add64(X0, X0, X16)
	a.StpQ(0, 0, X0, -64)
	a.StpQ(0, 0, X0, -32)

	endPC := a.Len()
	if hasDoneZVA {
		e.f.patchBranch26(doneZVA, endPC)
	}
	if hasDoneNTFill {
		e.f.patchBranch26(doneNTFill, endPC)
	}
	e.f.patchBranch19(doneZero, endPC)
	e.f.patchBranch26(doneF32, endPC)
	e.f.patchBranch26(doneF16, endPC)
	e.f.patchBranch26(doneF8, endPC)
	e.f.patchBranch26(doneF4, endPC)
	e.f.patchBranch26(doneF2, endPC)
	e.f.patchBranch26(doneF1, endPC)
}

func (e *irEmitter) emitMulDivCheck(nd *irNode) {
	e.clobberX16()
	defer e.clobberX16()
	e.clobberFlags()
	e.clobberGP(X17)
	a := e.f.a
	w := nd.op == irI64MulDivCheck
	inv := nd.sub&1 != 0
	nonZero := nd.sub&2 != 0

	rA := e.loadGP(nd.arg0, X1)
	rB := e.loadGP(nd.arg1, X16)
	d := e.destGP(nd, X1)

	if !nonZero {
		e.f.trapIfZero(rA, w, true, trapDivZero)
	}
	if w {
		a.Smulh(X17, rA, rB)
		a.Mul64(X16, rA, rB)
		a.CmpShiftedReg(X17, X16, a64.RegShiftASR, 63, false)
	} else {
		a.Smull(X16, rA, rB)
		a.CmpExtSXTW(X16, X16)
	}
	noOvf := a.Bcond(a64.CondEQ)
	// Cold overflow path: trap iff a == -1 && p == INT_MIN (unique pair a==-1, b==INT_MIN).
	if w {
		a.CmnImm64(rA, 1)
	} else {
		a.CmnImm32(rA, 1)
	}
	notM1 := a.Bcond(a64.CondNE)
	if w {
		a.MovImm64(X17, 0x8000000000000000)
		a.CmpReg64(X16, X17)
	} else {
		a.MovImm32(X17, -0x80000000)
		a.CmpReg32(X16, X17)
	}
	e.f.trapIf(a64.CondEQ, trapDivOverflow)
	e.f.patchBranch19(notM1, a.Len())
	if inv {
		a.MovImm32(d, 1)
	} else {
		a.MovImm32(d, 0)
	}
	done := a.Branch()
	e.f.patchBranch19(noOvf, a.Len())
	if inv {
		a.MovImm32(d, 0)
	} else {
		a.MovImm32(d, 1)
	}
	e.f.patchBranch26(done, a.Len())
	e.commitGP(nd, d)
}

func (e *irEmitter) emitDivRem(nd *irNode) {
	e.clobberX16()
	defer e.clobberX16()
	e.clobberFlags()
	e.clobberGP(X17)
	a := e.f.a
	w := nd.typ == mtI64
	signed := nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI64DivS || nd.op == irI64RemS
	wantRem := nd.op == irI32RemS || nd.op == irI32RemU || nd.op == irI64RemS || nd.op == irI64RemU

	// Strength-reduce division/remainder by non-zero constant using MagicU / MagicS!
	if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 && !w {
		c32 := uint32(bNd.imm64)
		sc32 := int32(c32)
		if !signed && c32 >= 2 && (c32&(c32-1)) != 0 {
			dividend := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			if magic, shift, add := railcore.MagicU(uint64(c32), 32); !add && shift < 32 {
				// Compact 32-bit magic via UMULL + LSR (4 insns instead of 7!).
				a.MovImm32(X17, int32(magic))
				a.Umull(X16, dividend, X17)
				if wantRem {
					a.LsrImm(X16, X16, uint8(32+shift), false)
					a.MovImm32(X17, sc32)
					a.Msub32(d, X16, X17, dividend)
				} else {
					a.LsrImm(d, X16, uint8(32+shift), false)
				}
				e.commitGP(nd, d)
				return
			}
			// Exact 64-bit wide magic fallback when 32-bit magic requires add-overflow handling:
			// UMULH(uint64(n), (^uint64(0)/d)+1) == floor(n / d).
			wideMagic := (^uint64(0) / uint64(c32)) + 1
			a.MovReg32(X16, dividend)
			a.MovImm64(X17, wideMagic)
			a.Umulh(X16, X16, X17)
			if wantRem {
				a.MovImm32(X17, sc32)
				a.Msub32(d, X16, X17, dividend)
			} else {
				a.MovReg32(d, X16)
			}
			e.commitGP(nd, d)
			return
		}
		if signed && (sc32 >= 2 || (sc32 <= -2 && sc32 != -2147483648)) {
			dividend := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			neg := sc32 < 0
			ad := uint64(sc32)
			if neg {
				ad = uint64(-int64(sc32))
			}
			// Fast path for power-of-2 signed div/rem (both +2^k and -2^k, ad != 2^31).
			// MagicS is undefined for powers of 2 and overflows at INT32_MIN for -2^k.
			if ad >= 2 && (ad&(ad-1)) == 0 {
				k := uint8(bits.TrailingZeros32(uint32(ad)))
				if !wantRem {
					if k == 1 {
						a.AddShiftedReg(X16, dividend, dividend, a64.RegShiftLSR, 31, true)
						a.AsrImm(d, X16, 1, true)
					} else {
						mask := uint32(ad - 1)
						if mask <= 4095 {
							a.AddImm32(X16, dividend, mask)
						} else {
							a.MovImm32(X17, int32(mask))
							a.Add32(X16, dividend, X17)
						}
						a.CmpImm32(dividend, 0)
						a.Csel32(X16, X16, dividend, a64.CondLT)
						a.AsrImm(d, X16, k, true)
					}
					if neg {
						a.Sub32(d, a64.XZR, d)
					}
				} else {
					mask := uint32(ad - 1)
					if k == 1 {
						a.AndImm32(X16, dividend, 1)
						a.CmpImm32(dividend, 0)
						a.Csneg(d, X16, X16, a64.CondGE, false)
					} else {
						a.AndImm32(X17, dividend, mask)
						a.Sub32(X16, a64.XZR, dividend)
						a.AndImm32(X16, X16, mask)
						a.CmpImm32(dividend, 0)
						a.Csneg(d, X17, X16, a64.CondGE, false)
					}
				}
				e.commitGP(nd, d)
				return
			}
			magic, shift, addN := railcore.MagicS(ad, 32)
			a.MovImm32(X17, int32(magic))
			a.Smull(X16, dividend, X17)
			a.AsrImm(X16, X16, 32, false)
			if addN {
				a.Add32(X16, X16, dividend)
			}
			if shift > 0 {
				a.AsrImm(X16, X16, uint8(shift), true)
			}
			a.AddShiftedReg(X16, X16, X16, a64.RegShiftLSR, 31, true)
			if neg {
				a.Sub32(X16, a64.XZR, X16)
			}
			if wantRem {
				a.MovImm32(X17, sc32)
				a.Msub32(d, X16, X17, dividend)
			} else {
				a.MovReg32(d, X16)
			}
			e.commitGP(nd, d)
			return
		}
	} else if bNd.op == irConstI64 && w && signed {
		sc64 := int64(bNd.imm64)
		if sc64 >= 2 || (sc64 <= -2 && sc64 != -1<<63) {
			dividend := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			neg := sc64 < 0
			ad := uint64(sc64)
			if neg {
				ad = uint64(-sc64)
			}
			// Fast path for power-of-2 signed 64-bit div/rem (both +2^k and -2^k, ad != 2^63).
			if ad >= 2 && (ad&(ad-1)) == 0 {
				k := uint8(bits.TrailingZeros64(ad))
				if !wantRem {
					if k == 1 {
						a.AddShiftedReg(X16, dividend, dividend, a64.RegShiftLSR, 63, false)
						a.AsrImm(d, X16, 1, false)
					} else {
						mask := ad - 1
						if mask <= 4095 {
							a.AddImm64(X16, dividend, uint32(mask))
						} else {
							a.MovImm64(X17, mask)
							a.Add64(X16, dividend, X17)
						}
						a.CmpImm64(dividend, 0)
						a.Csel64(X16, X16, dividend, a64.CondLT)
						a.AsrImm(d, X16, k, false)
					}
					if neg {
						a.Sub64(d, a64.XZR, d)
					}
				} else {
					mask := ad - 1
					if k == 1 {
						a.AndImm64(X16, dividend, 1)
						a.CmpImm64(dividend, 0)
						a.Csneg(d, X16, X16, a64.CondGE, true)
					} else {
						a.AndImm64(X17, dividend, mask)
						a.Sub64(X16, a64.XZR, dividend)
						a.AndImm64(X16, X16, mask)
						a.CmpImm64(dividend, 0)
						a.Csneg(d, X17, X16, a64.CondGE, true)
					}
				}
				e.commitGP(nd, d)
				return
			}
			magic, shift, addN := railcore.MagicS(ad, 64)
			a.MovImm64(X17, uint64(magic))
			a.Smulh(X16, dividend, X17)
			if addN {
				a.Add64(X16, X16, dividend)
			}
			if shift > 0 {
				a.AsrImm(X16, X16, uint8(shift), false)
			}
			a.AddShiftedReg(X16, X16, X16, a64.RegShiftLSR, 63, false)
			if neg {
				a.Sub64(X16, a64.XZR, X16)
			}
			if wantRem {
				a.MovImm64(X17, uint64(sc64))
				a.Msub64(d, X16, X17, dividend)
			} else {
				a.MovReg64(d, X16)
			}
			e.commitGP(nd, d)
			return
		}
	} else if bNd.op == irConstI64 && w && !signed && bNd.imm64 >= 2 && (bNd.imm64&(bNd.imm64-1)) != 0 {
		magic, shift, add := railcore.MagicU(bNd.imm64, 64)
		if shift < 64 {
			dividend := e.loadGP(nd.arg0, X1)
			d := e.destGP(nd, X1)
			a.MovImm64(X17, magic)
			a.Umulh(X16, dividend, X17)
			if add {
				a.Sub64(X17, dividend, X16)
				a.AddShiftedReg(X16, X16, X17, a64.RegShiftLSR, 1, false)
			}
			if shift > 0 {
				a.LsrImm(X16, X16, uint8(shift), false)
			}
			if wantRem {
				a.MovImm64(X17, bNd.imm64)
				a.Msub64(d, X16, X17, dividend)
			} else {
				a.MovReg64(d, X16)
			}
			e.commitGP(nd, d)
			return
		}
	}

	dividend := e.loadGP(nd.arg0, X1)
	divisor := e.loadGP(nd.arg1, X16)
	d := e.destGP(nd, X1)
	e.clobberGP(X17)
	// ARM64 SDIV/UDIV/MSUB read all sources before writing dst, so writing
	// directly to d is safe even when d == dividend || d == divisor.
	out := d

	if nd.sub&1 == 0 {
		e.f.trapIfZero(divisor, w, true, trapDivZero)
	}
	switch {
	case signed && !wantRem:
		if nd.sub == 0 {
			e.f.cmpImmS(divisor, -1, w)
			noOvf := a.Bcond(a64.CondNE)
			// Use X17 (not X16 via cmpIntMin) because divisor may live in X16
			// when it was materialized from a constant or spill slot!
			if w {
				a.MovImm64(X17, 0x8000000000000000)
				a.CmpReg64(dividend, X17)
			} else {
				a.MovImm64(X17, uint64(uint32(0x80000000)))
				a.CmpReg32(dividend, X17)
			}
			e.f.trapIf(a64.CondEQ, trapDivOverflow)
			e.f.patchBranch19(noOvf, a.Len())
		}
		if w {
			a.Sdiv64(out, dividend, divisor)
		} else {
			a.Sdiv32(out, dividend, divisor)
		}
	case signed:
		if nd.sub == 0 {
			e.f.cmpImmS(divisor, -1, w)
			notM1 := a.Bcond(a64.CondNE)
			a.MovImm64(out, 0)
			done := a.Branch()
			e.f.patchBranch19(notM1, a.Len())
			if w {
				a.Sdiv64(X17, dividend, divisor)
				a.Msub64(out, X17, divisor, dividend)
			} else {
				a.Sdiv32(X17, dividend, divisor)
				a.Msub32(out, X17, divisor, dividend)
			}
			e.f.patchBranch26(done, a.Len())
		} else {
			if w {
				a.Sdiv64(X17, dividend, divisor)
				a.Msub64(out, X17, divisor, dividend)
			} else {
				a.Sdiv32(X17, dividend, divisor)
				a.Msub32(out, X17, divisor, dividend)
			}
		}
	case !wantRem:
		if w {
			a.Udiv64(out, dividend, divisor)
		} else {
			a.Udiv32(out, dividend, divisor)
		}
	default:
		if w {
			a.Udiv64(X17, dividend, divisor)
			a.Msub64(out, X17, divisor, dividend)
		} else {
			a.Udiv32(X17, dividend, divisor)
			a.Msub32(out, X17, divisor, dividend)
		}
	}
	if out != d {
		if w {
			a.MovReg64(d, out)
		} else {
			a.MovReg32(d, out)
		}
	}
	e.commitGP(nd, d)
}

// irLocalGlobalCellOffset returns the compile-time constant byte offset from
// GlobalsPtr ([linMemReg, #-GlobalsPtrOffset]) to the inline storage cell of
// module-local global idx, matching instantiate.go's contiguous slab layout.
func irLocalGlobalCellOffset(m *wasm.Module, idx uint32) (int32, bool) {
	if m == nil {
		return 0, false
	}
	nImp := uint32(m.ImportedGlobalCount())
	if idx < nImp {
		return 0, false
	}
	localIdx := int(idx - nImp)
	if localIdx >= len(m.Globals) {
		return 0, false
	}
	off := 8 * (int(nImp) + len(m.Globals))
	for i := 0; i < localIdx; i++ {
		if mtOf(wasm.GlobalValueType(m.Globals[i].Type)) == mtV128 {
			off += 16
		} else {
			off += 8
		}
	}
	if off > 16380 {
		return 0, false
	}
	return int32(off), true
}

func irMemSizeBytes(sub uint8) int {
	switch sub {
	case irMemI8S, irMemI8U, irMemV128Load8Splat:
		return 1
	case irMemI16S, irMemI16U, irMemV128Load16Splat:
		return 2
	case irMemI32, irMemF32, irMemI32S, irMemI32U, irMemV128Load32Splat, irMemV128Load32Zero:
		return 4
	case irMemV128:
		return 16
	default:
		return 8
	}
}

func irMemSignedWide(sub uint8) (signed, wide bool) {
	switch sub {
	case irMemI8S, irMemI16S:
		return true, false
	case irMemI32S:
		return true, true
	case irMemI64:
		return false, true
	default:
		return false, false
	}
}

// irArm64OffEncodable reports whether offset can be encoded in a single ARM64
// load/store instruction off a host base register (scaled unsigned 12-bit imm,
// or unscaled signed 9-bit LDUR/STUR for unaligned 32/64-bit integer accesses).
func irArm64OffEncodable(sub uint8, off uint32) bool {
	s := sub &^ irMemFlagMask
	sz := uint32(irMemSizeBytes(s))
	if off%sz == 0 && off/sz <= 4095 {
		return true
	}
	if (s == irMemI32 || s == irMemI32U || s == irMemI64 || s == irMemV128) && off <= 255 {
		return true
	}
	return false
}

// emitMemBase computes the host address in X16 (with optional returned disp) and
// emits explicit bounds check when !guardMode.
func (e *irEmitter) emitMemBase(addrVal uint16, offset uint32, size int, sub uint8) (base Reg, disp int32, useIdx bool, idxReg Reg) {
	a := e.f.a
	aNd := &e.ir.nodes[addrVal]
	if !e.f.guardMode {
		e.clobberX16()
		e.clobberFlags()
		// Explicit 64-bit bounds check: (uint64(uint32(addr)) + offset + size) > memSizeReg
		if aNd.op == irConstI32 {
			ea := uint64(uint32(aNd.imm64)) + uint64(offset)
			a.MovImm64(X16, ea)
		} else {
			rA := e.loadGP(addrVal, X1)
			a.MovReg32(X16, rA)
			if offset != 0 {
				if offset <= 4095 {
					a.AddImm64(X16, X16, offset)
				} else {
					e.clobberGP(X17)
					a.MovImm64(X17, uint64(offset))
					a.Add64(X16, X16, X17)
				}
			}
		}
		e.clobberGP(X17)
		a.AddImm64(X17, X16, uint32(size))
		if e.f.memSizeReg != regNone {
			a.CmpReg64(X17, e.f.memSizeReg)
		} else {
			e.clobberGP(X1)
			e.f.ld64(X1, linMemReg, -int32(bdCurBytes))
			a.CmpReg64(X17, X1)
		}
		e.f.trapIf(a64.CondHI, trapMemOOB)
		a.Add64(X16, linMemReg, X16)
		return X16, 0, false, regNone
	}

	// Guard-page mode: zero explicit bounds check!
	if aNd.op == irConstI32 {
		ea := uint64(uint32(aNd.imm64)) + uint64(offset)
		if ea%uint64(size) == 0 && ea/uint64(size) <= 4095 {
			return linMemReg, int32(ea), false, regNone
		}
		if ea < (1 << 24) {
			page := ea &^ 0xFFF
			rem := uint32(ea & 0xFFF)
			if irArm64OffEncodable(sub, rem) {
				if !e.x16PageValid || e.x16Page != page {
					e.clobberX16()
					a.AddImm64LSL12(X16, linMemReg, uint32(page))
					e.x16PageValid = true
					e.x16Page = page
				}
				return X16, int32(rem), false, regNone
			}
		}
		e.clobberX16()
		a.MovImm64(X16, ea)
		a.Add64(X16, linMemReg, X16)
		return X16, 0, false, regNone
	}

	// Fast path: reuse X16 if it already holds X26 + UXTW(addrVal) + x16BasePage
	// from a prior load/store in this block — even if addrVal is spilled!
	if e.x16BaseVal == addrVal && offset >= e.x16BasePage {
		rem := offset - e.x16BasePage
		if irArm64OffEncodable(sub, rem) || (rem == 0 && aNd.physReg == regNone) {
			return X16, int32(rem), false, regNone
		}
	}

	rA := e.loadGP(addrVal, X1)
	if offset == 0 {
		return linMemReg, 0, true, rA
	}
	if irArm64OffEncodable(sub, offset) {
		e.clobberX16()
		a.AddExtUXTW(X16, linMemReg, rA)
		e.x16BaseVal = addrVal
		e.x16BaseReg = regNone
		e.x16BasePage = 0
		return X16, int32(offset), false, regNone
	}
	e.clobberX16()
	a.AddExtUXTW(X16, linMemReg, rA)
	if offset <= 4095 {
		a.AddImm64(X16, X16, offset)
	} else if offset < (1 << 24) {
		page := offset &^ 0xFFF
		rem := offset & 0xFFF
		a.AddImm64LSL12(X16, X16, page)
		if irArm64OffEncodable(sub, rem) {
			e.x16BaseVal = addrVal
			e.x16BaseReg = regNone
			e.x16BasePage = page
			return X16, int32(rem), false, regNone
		}
		if rem != 0 {
			a.AddImm64(X16, X16, rem)
		}
	} else {
		e.clobberGP(X17)
		a.MovImm64(X17, uint64(offset))
		a.Add64(X16, X16, X17)
	}
	return X16, 0, false, regNone
}

func (e *irEmitter) tryEmitLoadStorePair(nid1, nid2 uint16) bool {
	if !e.f.guardMode {
		return false
	}
	n1 := &e.ir.nodes[nid1]
	n2 := &e.ir.nodes[nid2]
	if n1.dead || n2.dead || e.fused[nid1] || e.fused[nid2] || n1.op != n2.op {
		return false
	}
	if n1.op != irLoad && n1.op != irStore {
		return false
	}
	if n1.sub != n2.sub || n1.arg0 != n2.arg0 {
		return false
	}
	flags := n1.sub & irMemFlagMask
	if flags != 0 && flags != irMemHostBaseFlag {
		return false
	}
	if flags == 0 && e.ir.nodes[n1.arg0].op.isConst() {
		return false
	}
	sub := n1.sub &^ irMemFlagMask
	var sz uint32
	switch sub {
	case irMemI32, irMemI32U, irMemF32:
		sz = 4
	case irMemI64, irMemF64:
		sz = 8
	case irMemV128:
		sz = 16
	default:
		return false
	}
	if n1.imm32 == n2.imm32+sz {
		n1, n2 = n2, n1
	} else if n2.imm32 != n1.imm32+sz {
		return false
	}
	if n1.imm32%sz != 0 || n1.imm32 > 63*sz {
		return false
	}
	a := e.f.a
	if n1.op == irLoad {
		if n1.physReg == regNone || n2.physReg == regNone || n1.physReg == n2.physReg {
			return false
		}
		if (sub == irMemI32 || sub == irMemI32U) && (e.ir.isLo32Protected(n1.physReg, n1.pos) || e.ir.isLo32Protected(n2.physReg, n2.pos)) {
			return false
		}
		var base Reg
		if flags == irMemHostBaseFlag {
			base = e.loadGP(n1.arg0, X16)
		} else {
			if e.x16BaseVal != n1.arg0 || e.x16BasePage != 0 {
				rA := e.loadGP(n1.arg0, X1)
				e.clobberX16()
				a.AddExtUXTW(X16, linMemReg, rA)
				e.x16BaseVal = n1.arg0
				e.x16BaseReg = rA
			}
			base = X16
		}
		d1, d2 := n1.physReg, n2.physReg
		switch sub {
		case irMemI32, irMemI32U:
			a.LdpOffset32(d1, d2, base, int32(n1.imm32))
			e.clobberGP(d1)
			e.clobberGP(d2)
		case irMemI64:
			a.LdpOffset(d1, d2, base, int32(n1.imm32))
			e.clobberGP(d1)
			e.clobberGP(d2)
		case irMemF32:
			a.LdpS(d1, d2, base, int32(n1.imm32))
		case irMemF64:
			a.LdpD(d1, d2, base, int32(n1.imm32))
		case irMemV128:
			a.LdpQ(d1, d2, base, int32(n1.imm32))
		}
		return true
	}
	// irStore pair.
	var base Reg
	if flags == irMemHostBaseFlag {
		base = e.loadGP(n1.arg0, X16)
	} else {
		if e.x16BaseVal != n1.arg0 || e.x16BasePage != 0 {
			rA := e.loadGP(n1.arg0, X1)
			e.clobberX16()
			a.AddExtUXTW(X16, linMemReg, rA)
			e.x16BaseVal = n1.arg0
			e.x16BaseReg = rA
		}
		base = X16
	}
	loadStoreGP := func(valID uint16, scratch Reg) Reg {
		vn := &e.ir.nodes[valID]
		if vn.op.isConst() && vn.imm64 == 0 {
			return a64.XZR
		}
		return e.loadGP(valID, scratch)
	}
	switch sub {
	case irMemI32, irMemI32U:
		v1 := loadStoreGP(n1.arg1, X1)
		v2 := v1
		if n2.arg1 != n1.arg1 {
			v2 = loadStoreGP(n2.arg1, X17)
		}
		a.StpOffset32(v1, v2, base, int32(n1.imm32))
	case irMemI64:
		v1 := loadStoreGP(n1.arg1, X1)
		v2 := v1
		if n2.arg1 != n1.arg1 {
			v2 = loadStoreGP(n2.arg1, X17)
		}
		a.StpOffset(v1, v2, base, int32(n1.imm32))
	case irMemF32:
		v1 := e.loadFP(n1.arg1, 1)
		v2 := v1
		if n2.arg1 != n1.arg1 {
			v2 = e.loadFP(n2.arg1, 15)
		}
		a.StpS(v1, v2, base, int32(n1.imm32))
	case irMemF64:
		v1 := e.loadFP(n1.arg1, 1)
		v2 := v1
		if n2.arg1 != n1.arg1 {
			v2 = e.loadFP(n2.arg1, 15)
		}
		a.StpD(v1, v2, base, int32(n1.imm32))
	case irMemV128:
		v1 := e.loadFP(n1.arg1, 1)
		v2 := v1
		if n2.arg1 != n1.arg1 {
			v2 = e.loadFP(n2.arg1, 15)
		}
		a.StpQ(v1, v2, base, int32(n1.imm32))
	}
	return true
}

func (e *irEmitter) isSkipped(id uint16) bool {
	return int(id) < len(e.skipped) && e.skipped[id]
}

func (e *irEmitter) markSkipped(id uint16) {
	if len(e.skipped) == 0 {
		e.skipped = irArenaMake[bool](e.ir.tmpArena, len(e.ir.nodes))
	}
	e.skipped[id] = true
}

func (e *irEmitter) tryEmitPostIndexLoadStore(b *irBlock, ni int, nid uint16) bool {
	if !e.f.guardMode {
		return false
	}
	nd := &e.ir.nodes[nid]
	if nd.dead || e.fused[nid] || e.isSkipped(nid) || (nd.op != irLoad && nd.op != irStore) {
		return false
	}
	if nd.sub&irMemFlagMask != irMemHostBaseFlag || nd.imm32 != 0 || nd.arg0 == railIRNoVal {
		return false
	}
	baseID := nd.arg0
	baseNode := &e.ir.nodes[baseID]
	pReg := baseNode.physReg
	if pReg == regNone || baseNode.remat || pReg == X1 || pReg == X16 || pReg == X17 {
		return false
	}
	sub := nd.sub &^ irMemFlagMask
	if sub >= irMemV128 {
		return false
	}
	isFloat := sub == irMemF32 || sub == irMemF64
	size := irMemSizeBytes(sub)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	if nd.op == irLoad && !isFloat && nd.physReg == pReg {
		return false
	}
	if nd.op == irStore && !isFloat && e.ir.nodes[nd.arg1].physReg == pReg {
		return false
	}
	usesBase := func(id uint16) bool {
		if id == railIRNoVal {
			return false
		}
		if id == baseID {
			return true
		}
		un := &e.ir.nodes[id]
		if un.physReg == pReg {
			return true
		}
		if un.remat {
			if un.arg0 == baseID || un.arg1 == baseID || un.arg2 == baseID {
				return true
			}
			if un.arg0 != railIRNoVal && e.ir.nodes[un.arg0].physReg == pReg {
				return true
			}
			if un.arg1 != railIRNoVal && e.ir.nodes[un.arg1].physReg == pReg {
				return true
			}
			if un.arg2 != railIRNoVal && e.ir.nodes[un.arg2].physReg == pReg {
				return true
			}
		}
		return false
	}
	knid := railIRNoVal
	var delta int64
	limit := ni + 13
	if limit > len(b.nodes) {
		limit = len(b.nodes)
	}
	for ki := ni + 1; ki < limit; ki++ {
		cid := b.nodes[ki]
		cn := &e.ir.nodes[cid]
		if cn.dead || cn.op == irNop || cn.op == irParam || cn.op == irPhi {
			continue
		}
		if !cn.remat && !e.fused[cid] && !e.isSkipped(cid) && cn.physReg == pReg && cn.homeSlot < 0 {
			if cn.op == irI64Add {
				if cn.arg0 == baseID && cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irConstI64 {
					d := int64(e.ir.nodes[cn.arg1].imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				} else if cn.arg1 == baseID && cn.arg0 != railIRNoVal && e.ir.nodes[cn.arg0].op == irConstI64 {
					d := int64(e.ir.nodes[cn.arg0].imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				}
			} else if cn.op == irI64Sub {
				if cn.arg0 == baseID && cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irConstI64 {
					d := -int64(e.ir.nodes[cn.arg1].imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				}
			}
		}
		switch cn.op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow,
			irGlobalSet, irSpillGap, irReloadGap, irCopy, irUnreachable:
			return false
		}
		if usesBase(cn.arg0) || usesBase(cn.arg1) || usesBase(cn.arg2) {
			return false
		}
		if !cn.remat && cn.physReg == pReg {
			return false
		}
	}
	if knid == railIRNoVal {
		return false
	}
	a := e.f.a
	e.curEmitNode = nid
	if nd.op == irLoad {
		if isFloat {
			d := e.destFP(nd, 1)
			a.FLdrPost(d, pReg, int32(delta), sub == irMemF64)
			e.clobberGP(pReg)
			e.commitFP(nd, d)
		} else {
			signed, wide := irMemSignedWide(sub)
			if nd.typ == mtI64 && (sub == irMemI8S || sub == irMemI16S) {
				wide = true
			}
			d := e.destGP(nd, X1)
			a.LdrPost(d, pReg, int32(delta), size, signed, wide)
			e.clobberGP(pReg)
			e.clobberGP(d)
			e.commitGP(nd, d)
		}
	} else {
		vn := &e.ir.nodes[nd.arg1]
		if vn.op.isConst() && vn.imm64 == 0 {
			a.StrPost(pReg, int32(delta), a64.XZR, size)
		} else if isFloat {
			v := e.loadFP(nd.arg1, 1)
			a.FStrPost(pReg, int32(delta), v, sub == irMemF64)
		} else {
			v := e.loadGP(nd.arg1, X1)
			a.StrPost(pReg, int32(delta), v, size)
		}
		e.clobberGP(pReg)
	}
	e.markSkipped(knid)
	return true
}

// tryEmitLoadPairLookahead pairs an irLoad at b.nodes[ni] with a same-base
// adjacent-offset irLoad up to 4 pure ALU nodes later into a single ARM64 LDP.
func (e *irEmitter) tryEmitLoadPairLookahead(b *irBlock, ni int, nid uint16) bool {
	if !e.f.guardMode {
		return false
	}
	n1 := &e.ir.nodes[nid]
	if n1.dead || e.fused[nid] || e.isSkipped(nid) || n1.op != irLoad || n1.physReg == regNone {
		return false
	}
	flags := n1.sub & irMemFlagMask
	if flags != 0 && flags != irMemHostBaseFlag {
		return false
	}
	baseReg := e.ir.nodes[n1.arg0].physReg
	var interGP, interFP regMask
	markNodeReg := func(id uint16) {
		if id == railIRNoVal || int(id) >= len(e.ir.nodes) {
			return
		}
		un := &e.ir.nodes[id]
		if un.physReg != regNone {
			if irIsFPBank(un.typ) {
				interFP = interFP.add(un.physReg)
			} else {
				interGP = interGP.add(un.physReg)
			}
		} else if un.remat && !un.op.isConst() {
			if un.arg0 != railIRNoVal && int(un.arg0) < len(e.ir.nodes) {
				if br := e.ir.nodes[un.arg0].physReg; br != regNone {
					interGP = interGP.add(br)
				}
			}
		} else if ah := e.ir.altHomeOf(id); ah.kind != irAltNone {
			if ah.kind == irAltHi32 {
				interGP = interGP.add(ah.reg)
			} else {
				interFP = interFP.add(ah.reg)
			}
		}
	}
	seenLive := 0
	for nk := ni + 1; nk < len(b.nodes) && seenLive < 5; nk++ {
		cid := b.nodes[nk]
		cn := &e.ir.nodes[cid]
		if cn.dead || cn.op == irParam || cn.op == irPhi || cn.op == irNop {
			continue
		}
		if cn.op == irLoad && !e.fused[cid] && !e.isSkipped(cid) && !cn.remat && cn.sub == n1.sub && cn.arg0 == n1.arg0 && cn.physReg != regNone && cn.physReg != n1.physReg {
			busy := false
			if irIsFPBank(cn.typ) {
				busy = interFP.has(cn.physReg)
			} else {
				busy = interGP.has(cn.physReg)
			}
			if !busy && e.tryEmitLoadStorePair(nid, cid) {
				e.markSkipped(cid)
				return true
			}
			return false
		}
		if e.isSkipped(cid) {
			continue
		}
		if !cn.op.isPure() {
			return false
		}
		if !cn.remat && baseReg != regNone && cn.physReg == baseReg && !irIsFPBank(cn.typ) {
			return false
		}
		markNodeReg(cid)
		markNodeReg(cn.arg0)
		markNodeReg(cn.arg1)
		markNodeReg(cn.arg2)
		if !cn.remat && !e.fused[cid] {
			seenLive++
		}
	}
	return false
}

// tryEmitStorePairLookahead pairs an irStore at b.nodes[ni] with a later irStore
// on the same base and adjacent displacement separated only by pure ALU ops whose
// outputs are not needed by the second store (so hoisting the second store into
// STP at ni is bit-exact and trap-free).
func (e *irEmitter) tryEmitStorePairLookahead(b *irBlock, ni int, nid uint16) bool {
	if !e.f.guardMode {
		return false
	}
	n1 := &e.ir.nodes[nid]
	if n1.dead || e.fused[nid] || e.isSkipped(nid) || n1.op != irStore {
		return false
	}
	flags := n1.sub & irMemFlagMask
	if flags != 0 && flags != irMemHostBaseFlag {
		return false
	}
	// Track nodes defined strictly between ni and nk so we never hoist a store
	// whose value or base depends on an intervening computation.
	var interDefs [8]uint16
	nDefs := 0
	isInterDef := func(v uint16) bool {
		for i := 0; i < nDefs; i++ {
			if interDefs[i] == v {
				return true
			}
		}
		return false
	}
	seenLive := 0
	for nk := ni + 1; nk < len(b.nodes) && seenLive < 6; nk++ {
		cid := b.nodes[nk]
		cn := &e.ir.nodes[cid]
		if cn.dead || cn.op == irParam || cn.op == irPhi || cn.op == irNop || e.isSkipped(cid) {
			continue
		}
		if cn.op == irStore && !e.fused[cid] && cn.sub == n1.sub && cn.arg0 == n1.arg0 {
			if !isInterDef(cn.arg1) && e.tryEmitLoadStorePair(nid, cid) {
				e.markSkipped(cid)
				return true
			}
			return false
		}
		if !cn.op.isPure() {
			return false
		}
		if nDefs >= len(interDefs) {
			return false
		}
		interDefs[nDefs] = cid
		nDefs++
		if !cn.remat && !e.fused[cid] {
			seenLive++
		}
	}
	return false
}

func (e *irEmitter) emitLoad(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	var base Reg
	var disp int32
	var useIdx bool
	var idxReg Reg
	if nd.sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.arg0, X16)
		disp = int32(nd.imm32)
	} else if nd.sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.arg2, X16)
		idxReg = e.loadGP(nd.arg0, X1)
		useIdx = true
	} else {
		base, disp, useIdx, idxReg = e.emitMemBase(nd.arg0, nd.imm32, size, sub)
	}
	if sub >= irMemV128 {
		e.emitV128Load(nd, sub, base, disp, useIdx, idxReg)
		return
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		if useIdx {
			if nd.sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, f64)
			}
		} else {
			a.FLoadDisp(d, base, disp, f64)
		}
		e.commitFP(nd, d)
		return
	}
	signed, wide := irMemSignedWide(sub)
	if nd.typ == mtI64 && (sub == irMemI8S || sub == irMemI16S) {
		wide = true
	}
	d := e.destGP(nd, X1)
	if useIdx {
		if nd.sub&irMemScaledIdxFlag != 0 {
			a.LdrIdxUXTWScaled(d, base, idxReg, size, signed, wide)
		} else {
			a.LdrIdxUXTW(d, base, idxReg, size, signed, wide)
		}
	} else if disp == 0 {
		switch size {
		case 1:
			if signed {
				a.LdrIdx(d, base, a64.XZR, 1, true, wide)
			} else {
				a.Ldrb(d, base, 0)
			}
		case 2:
			if signed {
				a.LdrIdx(d, base, a64.XZR, 2, true, wide)
			} else {
				a.Ldrh(d, base, 0)
			}
		case 4:
			if signed {
				a.LdrIdx(d, base, a64.XZR, 4, true, true)
			} else {
				a.Load32(d, base, 0)
			}
		default:
			a.Load64(d, base, 0)
		}
	} else {
		if signed {
			switch size {
			case 1:
				a.LdrsbImm(d, base, uint32(disp), wide)
			case 2:
				a.LdrshImm(d, base, uint32(disp), wide)
			default:
				a.LdrswImm(d, base, uint32(disp))
			}
		} else {
			switch size {
			case 1:
				a.Ldrb(d, base, uint32(disp))
			case 2:
				a.Ldrh(d, base, uint32(disp))
			case 4:
				if disp%4 != 0 {
					a.Ldur32(d, base, disp)
				} else {
					a.Load32(d, base, uint32(disp))
				}
			default:
				if disp%8 != 0 {
					a.Ldur64(d, base, disp)
				} else {
					a.Load64(d, base, uint32(disp))
				}
			}
		}
	}
	e.commitGP(nd, d)
}

func (e *irEmitter) emitStore(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	var base Reg
	var disp int32
	var useIdx bool
	var idxReg Reg
	if nd.sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.arg0, X16)
		disp = int32(nd.imm32)
	} else if nd.sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.arg2, X16)
		idxReg = e.loadGP(nd.arg0, X1)
		useIdx = true
	} else {
		base, disp, useIdx, idxReg = e.emitMemBase(nd.arg0, nd.imm32, size, sub)
	}
	if sub == irMemV128 {
		e.emitV128Store(nd, base, disp, useIdx, idxReg)
		return
	}
	if sub == irMemF32 || sub == irMemF64 {
		if vn := &e.ir.nodes[nd.arg1]; !(vn.op.isConst() && vn.imm64 == 0) {
			f64 := sub == irMemF64
			v := e.loadFP(nd.arg1, 15)
			if useIdx {
				if nd.sub&irMemScaledIdxFlag != 0 {
					a.FStrIdxUXTWScaled(v, base, idxReg, f64)
				} else {
					a.FStrIdxUXTW(v, base, idxReg, f64)
				}
			} else {
				a.FStoreDisp(base, disp, v, f64)
			}
			return
		}
	}
	var v Reg
	if vn := &e.ir.nodes[nd.arg1]; vn.op.isConst() && vn.imm64 == 0 {
		v = a64.XZR
	} else {
		scratch := X1
		if base == X1 || (useIdx && idxReg == X1) {
			scratch = X17
		}
		v = e.loadGP(nd.arg1, scratch)
	}
	if useIdx {
		if nd.sub&irMemScaledIdxFlag != 0 {
			a.StrIdxUXTWScaled(v, base, idxReg, size)
		} else {
			a.StrIdxUXTW(v, base, idxReg, size)
		}
		return
	}
	switch size {
	case 1:
		a.Strb(v, base, uint32(disp))
	case 2:
		a.Strh(v, base, uint32(disp))
	case 4:
		if disp%4 != 0 {
			a.Stur32(v, base, disp)
		} else {
			a.Store32(v, base, uint32(disp))
		}
	default:
		if disp%8 != 0 {
			a.Stur64(v, base, disp)
		} else {
			a.Store64(v, base, uint32(disp))
		}
	}
}

func (e *irEmitter) emitCallerSave(saveGP, saveFP regMask) {
	if saveGP == 0 && saveFP == 0 {
		return
	}
	a := e.f.a
	off := e.callSaveBase
	var gp [32]Reg
	ng := 0
	for m := saveGP; m != 0; m &= m - 1 {
		gp[ng] = Reg(bits.TrailingZeros32(uint32(m)))
		ng++
	}
	for i := 0; i < ng; {
		if i+1 < ng && off <= 504 {
			a.StpOffset(gp[i], gp[i+1], SP, off)
			off += 16
			i += 2
		} else {
			a.Store64(gp[i], SP, uint32(off))
			off += 8
			i++
		}
	}
	var fp [32]Reg
	nf := 0
	for m := saveFP; m != 0; m &= m - 1 {
		fp[nf] = Reg(bits.TrailingZeros32(uint32(m)))
		nf++
	}
	if e.ir.hasV128 && nf > 0 {
		if off&15 != 0 {
			off += 8
		}
		for i := 0; i < nf; {
			if i+1 < nf && off <= 1008 {
				a.StpQ(fp[i], fp[i+1], SP, off)
				off += 32
				i += 2
			} else {
				a.StrQ(SP, off, fp[i])
				off += 16
				i++
			}
		}
		return
	}
	for i := 0; i < nf; {
		if i+1 < nf && off <= 504 {
			a.StpD(fp[i], fp[i+1], SP, off)
			off += 16
			i += 2
		} else {
			a.FStoreDisp(SP, off, fp[i], true)
			off += 8
			i++
		}
	}
}

func (e *irEmitter) emitCallerRestore(saveGP, saveFP regMask) {
	if saveGP == 0 && saveFP == 0 {
		return
	}
	a := e.f.a
	off := e.callSaveBase
	var gp [32]Reg
	ng := 0
	for m := saveGP; m != 0; m &= m - 1 {
		gp[ng] = Reg(bits.TrailingZeros32(uint32(m)))
		ng++
	}
	for i := 0; i < ng; {
		if i+1 < ng && off <= 504 {
			a.LdpOffset(gp[i], gp[i+1], SP, off)
			off += 16
			i += 2
		} else {
			a.Load64(gp[i], SP, uint32(off))
			off += 8
			i++
		}
	}
	var fp [32]Reg
	nf := 0
	for m := saveFP; m != 0; m &= m - 1 {
		fp[nf] = Reg(bits.TrailingZeros32(uint32(m)))
		nf++
	}
	if e.ir.hasV128 && nf > 0 {
		if off&15 != 0 {
			off += 8
		}
		for i := 0; i < nf; {
			if i+1 < nf && off <= 1008 {
				a.LdpQ(fp[i], fp[i+1], SP, off)
				off += 32
				i += 2
			} else {
				a.LdrQ(fp[i], SP, off)
				off += 16
				i++
			}
		}
		return
	}
	for i := 0; i < nf; {
		if i+1 < nf && off <= 504 {
			a.LdpD(fp[i], fp[i+1], SP, off)
			off += 16
			i += 2
		} else {
			a.FLoadDisp(fp[i], SP, off, true)
			off += 8
			i++
		}
	}
}

func (e *irEmitter) emitCall(nid uint16, nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	var saveGP, saveFP regMask
	if e.ir.callSiteOf != nil {
		if ci, ok := e.ir.callSiteOf[nid]; ok {
			saveGP = e.ir.callSites[ci].saveGP
			saveFP = e.ir.callSites[ci].saveFP
		}
	}
	e.emitCallerSave(saveGP, saveFP)

	if nd.sub == 1 {
		// Wrapper-ABI direct call (callee has > 8 GP or > 8 FP params):
		// stage args in [SP + wrapperArgBase], sync module globals, call offset 0,
		// reload module globals, and load result from [SP + wrapperResOff].
		a := e.f.a
		for i := uint16(0); i < nd.arg1; i++ {
			argV := e.ir.extraArgs[nd.arg0+i]
			aNd := &e.ir.nodes[argV]
			off := e.wrapperArgBase + int32(i)*8
			if aNd.typ.isFloat() {
				r := e.loadFP(argV, 1)
				a.FStoreDisp(SP, off, r, aNd.typ == mtF64)
			} else {
				r := e.loadGP(argV, X1)
				e.f.st64(SP, off, r)
			}
		}
		if len(e.modGlobalReg) > 0 {
			e.f.storeModuleGlobals(X9)
		}
		a.LeaSP(X0, e.wrapperArgBase)
		a.LeaSP(X3, e.wrapperResOff)
		a.MovReg64(X1, linMemReg)
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberX16()
		blOff := a.Bl()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(blOff),
			target:   nd.imm32,
			internal: false,
		})
		e.recordGCCallsite(nd.block, nd.pos, saveGP)
		if len(e.modGlobalReg) > 0 {
			e.f.deriveModuleGlobals()
		}
		if nd.typ != mtNone && !nd.dead {
			if nd.typ.isFloat() {
				d := e.destFP(nd, 1)
				a.FLoadDisp(d, SP, e.wrapperResOff, nd.typ == mtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X0)
				e.f.ld64(d, SP, e.wrapperResOff)
				e.commitGP(nd, d)
			}
		}
		e.emitCallerRestore(saveGP, saveFP)
		return
	}

	callMark := e.ir.tmpArena.Mark()
	defer e.ir.tmpArena.Rewind(callMark)
	gpMoves := irArenaCap[irParMove](e.ir.tmpArena, int(nd.arg1))
	fpMoves := irArenaCap[irParMove](e.ir.tmpArena, int(nd.arg1))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nd.arg1; i++ {
		argV := e.ir.extraArgs[nd.arg0+i]
		aNd := &e.ir.nodes[argV]
		src := e.valLoc(argV)
		if aNd.typ.isFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: aNd.typ}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: aNd.typ}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	e.emitParallelMoves(gpMoves, false)
	e.emitParallelMoves(fpMoves, true)
	e.clobberScratchGP()
	e.clobberScratchFP()

	if e.shrinkWrapCalls {
		e.f.a.StpPre(FP, LR, SP, -16)
		e.f.a.AddImm64(FP, SP, 0)
		e.f.skipFence = false
		e.f.emitStackFenceCheck(linMemReg, X16)
		e.f.skipFence = true
	}
	blOff := e.f.a.Bl()
	e.f.relocs = append(e.f.relocs, callReloc{
		at:       uint32(blOff),
		target:   nd.imm32,
		internal: true,
	})
	e.recordGCCallsite(nd.block, nd.pos, saveGP)
	if e.shrinkWrapCalls {
		e.f.a.LdpPost(FP, LR, SP, 16)
	}

	if nd.typ != mtNone && !nd.dead {
		if nd.typ.isFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				e.f.a.FmovReg(d, 0, nd.typ == mtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, X0)
			if d != X0 {
				if nd.typ == mtI64 {
					e.f.a.MovReg64(d, X0)
				} else {
					e.f.a.MovReg32(d, X0)
				}
			}
			e.commitGP(nd, d)
		}
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) emitCallIndirect(nid uint16, nd *irNode) {
	e.clobberX16()
	defer e.clobberX16()
	e.clobberFlags()
	var saveGP, saveFP regMask
	if e.ir.callSiteOf != nil {
		if ci, ok := e.ir.callSiteOf[nid]; ok {
			saveGP = e.ir.callSites[ci].saveGP
			saveFP = e.ir.callSites[ci].saveFP
		}
	}
	e.emitCallerSave(saveGP, saveFP)
	a := e.f.a
	typeIdx := nd.imm32
	var canon uint64
	if e.ir.builder != nil && e.ir.builder.m == e.f.m {
		canon, _ = e.ir.builder.cachedTypeKey(typeIdx)
	} else {
		canon, _ = e.f.m.StructuralTypeKeyChecked(typeIdx)
	}
	nArgs := nd.arg1 - 1
	idxVal := e.ir.extraArgs[nd.arg0+nArgs]

	if nd.sub == 1 || nd.sub == 2 {
		// call_ref (v6 strictly internal funcref): idxVal holds the TableEntry* (0 = null).
		rRef := e.loadGP(idxVal, X16)
		if e.ir.nodes[idxVal].refKind != 2 && e.ir.nodes[idxVal].refKind != 3 {
			e.f.trapIfZero(rRef, true, true, trapIndirectOOB)
		}
		e.f.ld64(LR, rRef, runtime.TableEntryCodePtrOffset)
		if nd.sub == 2 {
			e.f.trapIfZero(LR, true, true, trapIndirectOOB)
			// Wrapper-ABI call_ref: stage args in e.wrapperArgBase, call Entry(X0=&args, X1=linMem, X3=&res).
			for i := uint16(0); i < nArgs; i++ {
				argV := e.ir.extraArgs[nd.arg0+i]
				aNd := &e.ir.nodes[argV]
				off := e.wrapperArgBase + int32(i)*8
				if aNd.typ.isFloat() {
					r := e.loadFP(argV, 1)
					a.FStoreDisp(SP, off, r, aNd.typ == mtF64)
				} else {
					r := e.loadGP(argV, X1)
					e.f.st64(SP, off, r)
				}
			}
			if len(e.modGlobalReg) > 0 {
				e.f.storeModuleGlobals(X9)
			}
			a.LeaSP(X0, e.wrapperArgBase)
			a.LeaSP(X3, e.wrapperResOff)
			a.MovReg64(X1, linMemReg)
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberX16()
			a.MovReg64(X17, LR)
			a.Blr(X17)
			e.recordGCCallsite(nd.block, nd.pos, saveGP)
			if len(e.modGlobalReg) > 0 {
				e.f.deriveModuleGlobals()
			}
			if nd.typ != mtNone && !nd.dead {
				if nd.typ.isFloat() {
					d := e.destFP(nd, 1)
					a.FLoadDisp(d, SP, e.wrapperResOff, nd.typ == mtF64)
					e.commitFP(nd, d)
				} else {
					d := e.destGP(nd, X1)
					e.f.ld64(d, SP, e.wrapperResOff)
					e.commitGP(nd, d)
				}
			}
			e.emitCallerRestore(saveGP, saveFP)
			return
		}
	} else {
		// 1. Load zero-extended 32-bit index into X17 BEFORE loading the table
		// descriptor into X16, because rematerialized indices may use X16 as scratch.
		idxNd := &e.ir.nodes[idxVal]
		if idxNd.physReg != regNone {
			a.MovReg32(X17, idxNd.physReg)
		} else if idxNd.op.isConst() {
			a.MovImm32(X17, int32(idxNd.imm64))
		} else if idxNd.remat {
			e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
		} else if ah := e.ir.altHomeOf(idxVal); ah.kind != irAltNone {
			e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
		} else {
			a.Load32(X17, SP, uint32(e.spillOff(idxNd.homeSlot)))
		}
		e.f.loadTableDescriptor(X16, 0)

		// 2. Table bounds check (LR is saved in prologue and clobbered by BLR anyway).
		a.Load32(LR, X16, 0)
		a.CmpReg32(X17, LR)
		e.f.trapIf(condAE, trapIndirectOOB)

		// 3. Entry pointer: X16 = tbl + (idx << 5).
		a.AddShifted(X16, X16, X17, 5, false)

		// 4-7. Null check, structural signature check, home-tag check, and code ptr load.
		skipSig := e.f.immutableTableTyped && e.f.immutableTableType == canon
		skipHome := e.f.immutableInternalEntries && e.f.m.ImportedFuncCount() == 0
		if skipHome {
			if skipSig {
				a.Load64(LR, X16, 8)
				e.f.trapIfZero(LR, true, true, trapIndirectOOB)
			} else if e.f.immutableTableTypeKeyBits(nd.imm32, canon) == 8 {
				a.Load64(LR, X16, 8)
				e.f.trapIfZero(LR, true, true, trapIndirectOOB)
				a.Ldrb(X17, X16, 8+runtime.TableEntrySigKeyOffset)
				a.CmpImm32(X17, uint32(canon&0xff))
				e.f.trapIf(condNE, trapIndirectSig)
			} else {
				// Load entry fnPtr into LR and sigKey into X17 in a single LDP!
				a.LdpOffset(LR, X17, X16, 8)
				e.f.trapIfZero(LR, true, true, trapIndirectOOB)
				e.loadImmGP(X16, canon, true)
				a.CmpReg64(X17, X16)
				e.f.trapIf(condNE, trapIndirectSig)
			}
		} else {
			// Null entry check (must precede signature check per Wasm spec).
			a.Load64(X17, X16, 8)
			e.f.trapIfZero(X17, true, true, trapIndirectOOB)

			// Structural signature check (elided when table 0 is uniformly typed with canon).
			if !skipSig {
				a.Load64(LR, X16, 8+runtime.TableEntrySigKeyOffset)
				e.loadImmGP(X17, canon, true)
				a.CmpReg64(LR, X17)
				e.f.trapIf(condNE, trapIndirectSig)
			}

			// Validate internal same-instance home tag.
			a.Load64(LR, X16, 24)
			if !a.OrrImm64(X17, linMemReg, abi.FuncRefInternalHomeTag) {
				a.MovImm64(X17, abi.FuncRefInternalHomeTag)
				a.Orr64(X17, linMemReg, X17)
			}
			a.CmpReg64(LR, X17)
			e.f.trapIf(condNE, trapTailUnsupported)

			// Load entry code pointer into LR (preserved across emitParallelMoves).
			a.Load64(LR, X16, 8)
		}
	}

	// 8. Stage call arguments into X0..X7 / V0..V7.
	ciMark := e.ir.tmpArena.Mark()
	defer e.ir.tmpArena.Rewind(ciMark)
	gpMoves := irArenaCap[irParMove](e.ir.tmpArena, int(nArgs))
	fpMoves := irArenaCap[irParMove](e.ir.tmpArena, int(nArgs))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nArgs; i++ {
		argV := e.ir.extraArgs[nd.arg0+i]
		aNd := &e.ir.nodes[argV]
		src := e.valLoc(argV)
		if aNd.typ.isFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: aNd.typ}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: aNd.typ}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	e.emitParallelMoves(gpMoves, false)
	e.emitParallelMoves(fpMoves, true)
	e.clobberScratchGP()
	e.clobberScratchFP()

	monoLocal := int(int64(nd.imm64))
	if monoLocal >= 0 {
		blOff := a.Bl()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(blOff),
			target:   uint32(monoLocal),
			internal: true,
		})
	} else {
		// Avoid BLR X30 (LR): reading and overwriting LR in one indirect call
		// stalls/corrupts the return-address predictor on ARM64 / Apple Silicon.
		a.MovReg64(X17, LR)
		a.Blr(X17)
	}
	e.recordGCCallsite(nd.block, nd.pos, saveGP)

	if nd.typ != mtNone && !nd.dead {
		if nd.typ.isFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				a.FmovReg(d, 0, nd.typ == mtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, X0)
			if d != X0 {
				if nd.typ == mtI64 {
					a.MovReg64(d, X0)
				} else {
					a.MovReg32(d, X0)
				}
			}
			e.commitGP(nd, d)
		}
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) addColdStub(pred, succ uint16) int {
	idx := len(e.coldStubs)
	e.coldStubs = append(e.coldStubs, irColdEdgeStub{pred: pred, succ: succ})
	return idx
}

func (e *irEmitter) emitBlockTerminator(ri int, bid uint16) {
	e.lastFallthroughBlk = railIRNoBlock
	a := e.f.a
	b := &e.ir.blocks[bid]
	nextBlk := railIRNoBlock
	if ri+1 < len(e.ir.rpo) {
		nextBlk = e.ir.rpo[ri+1]
	}

	switch b.term {
	case irTermJump:
		e.emitEdgeMoves(bid, b.succ0)
		if b.succ0 != nextBlk {
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), target: b.succ0, isB19: false, stubIdx: -1,
			})
		} else {
			e.lastFallthroughBlk = nextBlk
		}

	case irTermBranch:
		e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, b.succ0, e.gpMoves0[:0], e.fpMoves0[:0])
		e.gpMoves1, e.fpMoves1 = e.collectEdgeMovesInto(bid, b.succ1, e.gpMoves1[:0], e.fpMoves1[:0])
		tGP, tFP := e.gpMoves0, e.fpMoves0
		fGP, fFP := e.gpMoves1, e.fpMoves1
		hasTakenMoves := len(tGP)+len(tFP) > 0
		hasFallMoves := len(fGP)+len(fFP) > 0

		// Helper for single-instruction TBZ/TBNZ (14-bit displacement, ±32KB).
		canB14 := len(e.ir.nodes) < 800
		tryEmitBitTestBranch := func(cnd *irNode, invert bool) (at int, ok bool) {
			if !canB14 {
				return 0, false
			}
			emitTbz := func(r Reg, bit uint8, branchOnOne bool) (int, bool) {
				off := a.Len()
				if branchOnOne {
					a.TbnzTo(r, bit, 0)
				} else {
					a.TbzTo(r, bit, 0)
				}
				return off, true
			}
			// Handle fused irI32Eqz(irI32And(x, 1<<k)) -> TBZ/TBNZ.
			if cnd.op == irI32Eqz && cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0] {
				andN := &e.ir.nodes[cnd.arg0]
				if andN.op == irI32And {
					var srcID uint16
					var mask uint32
					if e.ir.nodes[andN.arg1].op == irConstI32 {
						srcID, mask = andN.arg0, uint32(e.ir.nodes[andN.arg1].imm64)
					} else if e.ir.nodes[andN.arg0].op == irConstI32 {
						srcID, mask = andN.arg1, uint32(e.ir.nodes[andN.arg0].imm64)
					}
					if mask != 0 && (mask&(mask-1)) == 0 {
						// eqz(x & bit) is true when bit==0 -> branchOnOne = invert
						return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros32(mask)), invert)
					}
				}
				return 0, false
			}
			if (cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0]) ||
				(cnd.arg1 != railIRNoVal && int(cnd.arg1) < len(e.fused) && e.fused[cnd.arg1]) {
				return 0, false
			}
			switch cnd.op {
			case irI32LtS:
				if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
					return emitTbz(e.loadGP(cnd.arg0, X1), 31, !invert)
				}
			case irI32GeS:
				if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
					return emitTbz(e.loadGP(cnd.arg0, X1), 31, invert)
				}
			case irI64LtS:
				if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
					return emitTbz(e.loadGP(cnd.arg0, X1), 63, !invert)
				}
			case irI64GeS:
				if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
					return emitTbz(e.loadGP(cnd.arg0, X1), 63, invert)
				}
			case irI32And:
				var srcID uint16
				var mask uint32
				if e.ir.nodes[cnd.arg1].op == irConstI32 {
					srcID, mask = cnd.arg0, uint32(e.ir.nodes[cnd.arg1].imm64)
				} else if e.ir.nodes[cnd.arg0].op == irConstI32 {
					srcID, mask = cnd.arg1, uint32(e.ir.nodes[cnd.arg0].imm64)
				}
				if mask != 0 && (mask&(mask-1)) == 0 {
					return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros32(mask)), !invert)
				}
			}
			return 0, false
		}

		// If succ0 is nextBlk (or a hot loop backedge with taken Phi moves!), invert the
		// branch so succ0 falls through cleanly. If succ1 has edge moves (e.g. a loop exit
		// with Phi moves while succ0 is the in-loop fallthrough), send succ1 to a cold stub
		// so the hot fallthrough has zero taken branch and zero inline moves!
		if (b.succ0 == nextBlk && (!hasFallMoves || e.ir.blocks[b.succ1].loopDepth < b.loopDepth)) ||
			(e.ir.blocks[b.succ0].isLoopHdr && hasTakenMoves && (!hasFallMoves || !e.ir.blocks[b.succ1].isLoopHdr)) {
			var at int
			isB14 := false
			if b.termOvf {
				at = a.Bcond(a64.CondVC)
			} else if e.flagsBoolValid && e.flagsBoolNode == b.termCond {
				at = a.Bcond(e.flagsBoolCond ^ 1)
			} else if e.fused[b.termCond] {
				cnd := &e.ir.nodes[b.termCond]
				if b14At, ok := tryEmitBitTestBranch(cnd, true); ok {
					at = b14At
					isB14 = true
				} else {
					switch cnd.op {
					case irI32Eqz:
						if e.flagsBoolValid && e.flagsBoolNode == cnd.arg0 {
							at = a.Bcond(e.flagsBoolCond)
						} else if int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0] && e.ir.nodes[cnd.arg0].op == irSelect {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						} else {
							at = a.Cbnz32(e.loadGP(cnd.arg0, X1))
						}
					case irI64Eqz:
						at = a.Cbnz64(e.loadGP(cnd.arg0, X1))
					case irI32Eq:
						if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
							at = a.Cbnz32(e.loadGP(cnd.arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI32Ne:
						if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
							at = a.Cbz32(e.loadGP(cnd.arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI64Eq:
						if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
							at = a.Cbnz64(e.loadGP(cnd.arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI64Ne:
						if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
							at = a.Cbz64(e.loadGP(cnd.arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						}
					case irV128Unary:
						if cnd.imm32 == 83 {
							r := e.loadFP(cnd.arg0, 1)
							e.clobberScratchFP()
							e.clobberGP(X17)
							a.NeonUmaxpS(15, r, r)
							a.FmovToGpr(X17, 15, true)
							at = a.Cbz64(X17)
						} else {
							cc := e.emitCompareToFlags(b.termCond) ^ 1
							at = a.Bcond(cc)
						}
					default:
						cc := e.emitCompareToFlags(b.termCond) ^ 1
						at = a.Bcond(cc)
					}
				}
			} else {
				rC := e.loadGP(b.termCond, X1)
				at = a.Cbz32(rC)
			}
			fallStub := -1
			if hasFallMoves {
				fallStub = e.addColdStub(bid, b.succ1)
			}
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: at, target: b.succ1, isB19: !isB14, isB14: isB14, stubIdx: fallStub,
			})
			e.emitEdgeMovePair(tGP, tFP)
			if b.succ0 != nextBlk {
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: a.Branch(), target: b.succ0, isB19: false, stubIdx: -1,
				})
			} else {
				e.lastFallthroughBlk = nextBlk
			}
			return
		}

		stubIdx := -1
		if hasTakenMoves {
			stubIdx = e.addColdStub(bid, b.succ0)
		}
		var at int
		isB14 := false
		if b.termOvf {
			at = a.Bcond(a64.CondVS)
		} else if e.flagsBoolValid && e.flagsBoolNode == b.termCond {
			at = a.Bcond(e.flagsBoolCond)
		} else if e.fused[b.termCond] {
			cnd := &e.ir.nodes[b.termCond]
			if b14At, ok := tryEmitBitTestBranch(cnd, false); ok {
				at = b14At
				isB14 = true
			} else {
				switch cnd.op {
				case irI32Eqz:
					if e.flagsBoolValid && e.flagsBoolNode == cnd.arg0 {
						at = a.Bcond(e.flagsBoolCond ^ 1)
					} else if int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0] && e.ir.nodes[cnd.arg0].op == irSelect {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					} else {
						at = a.Cbz32(e.loadGP(cnd.arg0, X1))
					}
				case irI64Eqz:
					at = a.Cbz64(e.loadGP(cnd.arg0, X1))
				case irI32Eq:
					if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
						at = a.Cbz32(e.loadGP(cnd.arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					}
				case irI32Ne:
					if e.ir.nodes[cnd.arg1].op == irConstI32 && e.ir.nodes[cnd.arg1].imm64 == 0 {
						at = a.Cbnz32(e.loadGP(cnd.arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					}
				case irI64Eq:
					if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
						at = a.Cbz64(e.loadGP(cnd.arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					}
				case irI64Ne:
					if e.ir.nodes[cnd.arg1].op == irConstI64 && e.ir.nodes[cnd.arg1].imm64 == 0 {
						at = a.Cbnz64(e.loadGP(cnd.arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					}
				case irV128Unary:
					if cnd.imm32 == 83 {
						r := e.loadFP(cnd.arg0, 1)
						e.clobberScratchFP()
						e.clobberGP(X17)
						a.NeonUmaxpS(15, r, r)
						a.FmovToGpr(X17, 15, true)
						at = a.Cbnz64(X17)
					} else {
						cc := e.emitCompareToFlags(b.termCond)
						at = a.Bcond(cc)
					}
				default:
					cc := e.emitCompareToFlags(b.termCond)
					at = a.Bcond(cc)
				}
			}
		} else {
			rC := e.loadGP(b.termCond, X1)
			at = a.Cbnz32(rC)
		}
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: at, target: b.succ0, isB19: !isB14, isB14: isB14, stubIdx: stubIdx,
		})
		e.emitEdgeMovePair(fGP, fFP)
		if b.succ1 != nextBlk {
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), target: b.succ1, isB19: false, stubIdx: -1,
			})
		} else {
			e.lastFallthroughBlk = nextBlk
		}

	case irTermBrTable:
		e.clobberFlags()
		rIdx := e.loadGP(b.termCond, X1)
		e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, b.succ0, e.gpMoves0[:0], e.fpMoves0[:0])
		defGP, defFP := e.gpMoves0, e.fpMoves0
		defStub := -1
		if len(defGP)+len(defFP) > 0 {
			defStub = e.addColdStub(bid, b.succ0)
		}
		if b.tableCount <= 3 {
			for i := uint32(0); i < b.tableCount; i++ {
				tgt := e.ir.tableTargets[b.tableStart+i]
				e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, tgt, e.gpMoves0[:0], e.fpMoves0[:0])
				stIdx := -1
				if len(e.gpMoves0)+len(e.fpMoves0) > 0 {
					stIdx = e.addColdStub(bid, tgt)
				}
				var at int
				if i == 0 {
					at = a.Cbz32(rIdx)
				} else {
					a.CmpImm32(rIdx, i)
					at = a.Bcond(a64.CondEQ)
				}
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: at, target: tgt, isB19: true, stubIdx: stIdx,
				})
			}
			if b.succ0 != nextBlk || defStub >= 0 {
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: a.Branch(), target: b.succ0, isB19: false, stubIdx: defStub,
				})
			}
			break
		}
		if b.tableCount <= 4095 {
			a.CmpImm32(rIdx, b.tableCount)
		} else {
			a.MovImm32(X16, int32(b.tableCount))
			a.CmpReg32(rIdx, X16)
		}
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: a.Bcond(a64.CondCS), target: b.succ0, isB19: true, stubIdx: defStub,
		})
		adrAt := a.Adr(X16)
		a.LdrswIdxUXTWShift2(X17, X16, rIdx)
		a.Add64(X17, X16, X17)
		a.Br(X17)
		jtIdx := len(e.jumpTables)
		e.jumpTables = append(e.jumpTables, irJumpTable{
			adrAt:      adrAt,
			tableCount: b.tableCount,
		})
		for i := uint32(0); i < b.tableCount; i++ {
			tgt := e.ir.tableTargets[b.tableStart+i]
			e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, tgt, e.gpMoves0[:0], e.fpMoves0[:0])
			eGP, eFP := e.gpMoves0, e.fpMoves0
			stIdx := -1
			if len(eGP)+len(eFP) > 0 {
				stIdx = e.addColdStub(bid, tgt)
			}
			e.tablePatches = append(e.tablePatches, irTablePatch{
				jtIdx: jtIdx, entryIdx: int(i), target: tgt, stubIdx: stIdx,
			})
		}

	case irTermReturn:
		if b.termCond != railIRNoVal {
			rNd := &e.ir.nodes[b.termCond]
			if rNd.typ.isFloat() {
				r := e.loadFP(b.termCond, 0)
				if r != 0 {
					a.FmovReg(0, r, rNd.typ == mtF64)
				}
			} else {
				r := e.loadGP(b.termCond, X0)
				if r != X0 {
					if rNd.typ == mtI64 {
						a.MovReg64(X0, r)
					} else {
						a.MovReg32(X0, r)
					}
				}
			}
		}
		if nextBlk != railIRNoBlock {
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), toEpil: true, stubIdx: -1,
			})
		}

	case irTermTrap:
		e.f.trapAlways(trapUnreachable)
	}
}

func (e *irEmitter) emitFunction(hostAdapter bool, body []byte) (int, error) {
	f := e.f
	a := f.a
	ir := e.ir
	np := len(f.ft.Params)
	rN := len(f.ft.Results)

	// 1. Host adapter (for register-ABI functions only; wrapper-ABI functions enter at offset 0).
	adapterCall := -1
	cachedAdapter := false
	if hostAdapter && !e.wrapperABI {
		if f.sc != nil {
			if template, returnOff, endOff, ok := f.sc.adapterTemplate.lookup(f.ft, f.memSizeReg); ok {
				a.B = append(a.B, template...)
				adapterCall = returnOff - 4
				cachedAdapter = true
				_ = endOff
			}
		}
		if !cachedAdapter {
			adapterCall = f.emitHostAdapter(np, rN)
		}
		if !cachedAdapter {
			if f.adapterBacklink {
				log2 := f.policy.InternalAlignLog2
				if log2 == 0 {
					log2 = 4
				}
				for range alignmentPadding(a.Len()+4, log2) / 4 {
					a.Nop()
				}
				a.B = binary.LittleEndian.AppendUint32(a.B, uint32(a.Len()+4))
			} else {
				f.alignCode(f.policy.InternalAlignLog2)
			}
		}
	}

	internalOff := a.Len()
	if e.wrapperABI {
		internalOff = 0
	}
	maxWrapperArgs := 0
	hasWrapperCall := false
	hasRefBarrier := false
	if ir.hasAnyCall || ir.hasGCAlloc || f.gcDisableLegacyHandleCast {
		for _, bid := range ir.rpo {
			for _, nid := range ir.blocks[bid].nodes {
				nd := &ir.nodes[nid]
				if !nd.dead && nd.op == irGCV6StructSet && nd.sub&irMemRefBarrierFlag != 0 {
					hasRefBarrier = true
				}
				if !nd.dead && ((nd.op == irCall && nd.sub == 1) || (nd.op == irCallIndirect && nd.sub == 2)) {
					hasWrapperCall = true
					nA := int(nd.arg1)
					if nd.op == irCallIndirect {
						nA--
					}
					if nA > maxWrapperArgs {
						maxWrapperArgs = nA
					}
				}
			}
		}
	}
	f.makesCalls = len(ir.callSites) > 0 || ir.hasGCAlloc || hasRefBarrier
	f.compactFrameHeader = true
	f.calleeSaveGP = ir.usedCSGP
	f.calleeSaveFP = ir.usedCSFP
	if totalCS := ir.usedCSGP.count() + ir.usedCSFP.count(); totalCS > 0 {
		f.calleeSaveBytes = align16(8 * totalCS)
	}
	e.spillBase = int32(f.calleeSaveBytes)
	if ir.hasV128 {
		e.callSaveBase = int32(align16(int(e.spillBase)+8*ir.numSpillGP) + 16*(ir.numSpillFP+ir.numGapSlots))
	} else {
		e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.numSpillGP+ir.numSpillFP+ir.numGapSlots)))
	}
	nextOff := int(e.callSaveBase) + 8*ir.callSaveSlots
	if e.wrapperABI {
		e.wrapperResPtrOff = int32(nextOff)
		nextOff += 8
	}
	if hasWrapperCall {
		e.wrapperArgBase = int32(align16(nextOff))
		e.wrapperResOff = e.wrapperArgBase + int32(maxWrapperArgs)*8
		nextOff = int(e.wrapperResOff) + 8
	}
	if ir.hasGCAlloc {
		e.coldSaveBase = int32(align16(nextOff))
		if e.coldSaveUsesFullQ() {
			nextOff = int(e.coldSaveBase) + 688
		} else {
			nextOff = int(e.coldSaveBase) + 368
		}
	}
	if f.gcFrameRoots != nil && ir.hasGCAlloc {
		if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > nextOff {
			nextOff = minLocalBytes
		}
	}
	e.frameSize = int32(align16(nextOff))
	if e.frameSize > 16368 {
		return 0, errRailIRFallback
	}
	if f.gcFrameRoots != nil && ir.hasGCAlloc {
		if e.frameSize < 8 {
			e.frameSize = 16
		}
		f.gcFrameRoots.FrameBytes = uint32(e.frameSize)
		for i := range f.gcFrameRoots.Locals {
			flags := f.gcFrameRoots.Locals[i].Offset & (shared.GCFrameExternRefRootFlag | shared.GCFrameFuncRefRootFlag)
			f.gcFrameRoots.Locals[i].Offset = flags | uint32(i*8)
		}
		if adapterCall >= 0 && f.adapterReturnOff != 0 {
			f.gcFrameRoots.AdapterReturnOffset = uint32(adapterCall + 4)
		}
	}

	// Shrink-wrap zero-frame acyclic functions whose entry block has no calls
	// (e.g. Grain decRef/incRef/tag-check fast paths): omit FP/LR save and stack
	// fence from the fast-path prologue/epilogue and emit them only around cold calls.
	if f.makesCalls && !e.wrapperABI && e.frameSize == 0 && !ir.hasAnyLoop && !ir.hasGCAlloc && !hasRefBarrier && f.gcFrameRoots == nil && len(ir.rpo) > 1 {
		entryBlk := ir.rpo[0]
		okSW := true
		hasCall := false
		for _, bid := range ir.rpo {
			for _, nid := range ir.blocks[bid].nodes {
				nd := &ir.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall:
					if bid == entryBlk || nd.sub == 1 {
						okSW = false
					}
					hasCall = true
				case irCallIndirect, irMemGrow, irMemCopy, irMemFill, irGCV6StructAlloc, irGCV6ArrayAlloc:
					okSW = false
				}
			}
			if !okSW {
				break
			}
		}
		if okSW && hasCall {
			e.shrinkWrapCalls = true
		}
	}

	emitStandardPrologue := func() {
		if f.makesCalls && !e.shrinkWrapCalls {
			a.StpPre(FP, LR, SP, -16)
			a.AddImm64(FP, SP, 0)
		}
		if e.frameSize > 0 {
			if e.frameSize <= 4095 {
				a.SubImm64(SP, SP, uint32(e.frameSize))
			} else {
				a.MovImm64(X16, uint64(e.frameSize))
				a.SubSPReg(X16)
			}
		}
		if e.wrapperABI {
			a.MovReg64(linMemReg, X1)
			f.st64(SP, e.wrapperResPtrOff, X3)
		}
		f.emitCalleeSavePrologue()
		if e.wrapperABI && f.memSizeReg != regNone {
			f.loadMemoryCache()
		}
		if (!f.makesCalls || e.shrinkWrapCalls) && e.frameSize <= 4096 {
			f.skipFence = true
		}
		f.emitStackFenceCheck(linMemReg, X16)
	}
	emitStandardEntry := func() {
		emitStandardPrologue()
		f.entryTrapEnd = a.Len()
		if e.wrapperABI {
			if len(e.modGlobalReg) > 0 {
				f.deriveModuleGlobals()
			}
			if f.gcDisableLegacyHandleCast && (f.gcStructHelpers || f.gcArrayHelpers) {
				f.emitLoadV6GCRegs()
			}
			// Load incoming wrapper-ABI parameters from [X0 + 8*i] via X16 so loading
			// a param into X0 never clobbers the serArgs pointer.
			a.MovReg64(X16, X0)
			for i := 0; i < np; i++ {
				nid := uint16(i)
				if int(nid) >= len(ir.nodes) || ir.nodes[nid].op != irParam || int(ir.nodes[nid].imm32) != i || ir.nodes[nid].dead {
					continue
				}
				nd := &ir.nodes[nid]
				mt := mtOf(f.ft.Params[i])
				off := int32(8 * i)
				if mt.isFloat() {
					if nd.physReg != regNone {
						a.FLoadDisp(nd.physReg, X16, off, mt == mtF64)
					} else if nd.homeSlot != railIRNoSlot {
						a.FLoadDisp(1, X16, off, mt == mtF64)
						a.FStoreDisp(SP, e.spillOff(nd.homeSlot), 1, mt == mtF64)
					}
				} else {
					if nd.physReg != regNone {
						d := e.destGP(nd, X1)
						f.ld64(d, X16, off)
						e.commitGP(nd, d)
					} else if e.ir.hasNodeHome(nid) {
						e.curEmitNode = nid
						f.ld64(X1, X16, off)
						e.commitGP(nd, X1)
						e.curEmitNode = railIRNoVal
						e.clobberScratchGP()
					}
				}
			}
			e.clobberScratchGP()
		} else {
			// 3. Move incoming register-ABI parameters into their allocated locations.
			var pGP, pFP []irParMove
			gpIdx, fpIdx := 0, 0
			for i := 0; i < np; i++ {
				mt := mtOf(f.ft.Params[i])
				nid := uint16(i)
				if int(nid) < len(ir.nodes) && ir.nodes[nid].op == irParam && int(ir.nodes[nid].imm32) == i && !ir.nodes[nid].dead {
					dst := e.valLoc(nid)
					if mt.isFloat() {
						src := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: mt}
						pFP = append(pFP, irParMove{dst: dst, src: src})
					} else {
						src := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: mt}
						pGP = append(pGP, irParMove{dst: dst, src: src})
					}
				}
				if mt.isFloat() {
					fpIdx++
				} else {
					gpIdx++
				}
			}
			e.emitEdgeMovePair(pGP, pFP)
		}
	}

	// 4. Thread empty jump-only blocks (e.g., implicit empty elseBlk of `if` without `else`)
	// when the target has no Phis, eliminating unnecessary extra unconditional branches!
	resolveEmpty := func(tgt uint16) uint16 {
		for steps := 0; steps < 4; steps++ {
			tb := &ir.blocks[tgt]
			if tb.term != irTermJump || tb.succ0 == tgt || len(tb.phis) != 0 {
				break
			}
			hasLiveNode := false
			for _, nid := range tb.nodes {
				nd := &ir.nodes[nid]
				if !nd.dead && !(nd.op.isConst() && nd.remat) && nd.op != irParam && nd.op != irPhi && nd.op != irNop {
					hasLiveNode = true
					break
				}
			}
			if hasLiveNode || len(ir.blocks[tb.succ0].phis) != 0 {
				break
			}
			tgt = tb.succ0
		}
		return tgt
	}
	for _, bid := range ir.rpo {
		b := &ir.blocks[bid]
		switch b.term {
		case irTermJump:
			if len(ir.blocks[b.succ0].phis) == 0 {
				b.succ0 = resolveEmpty(b.succ0)
			}
		case irTermBranch:
			if len(ir.blocks[b.succ0].phis) == 0 {
				b.succ0 = resolveEmpty(b.succ0)
			}
			if len(ir.blocks[b.succ1].phis) == 0 {
				b.succ1 = resolveEmpty(b.succ1)
			}
		case irTermBrTable:
			if len(ir.blocks[b.succ0].phis) == 0 {
				b.succ0 = resolveEmpty(b.succ0)
			}
			for i := uint32(0); i < b.tableCount; i++ {
				t := ir.tableTargets[b.tableStart+i]
				if len(ir.blocks[t].phis) == 0 {
					ir.tableTargets[b.tableStart+i] = resolveEmpty(t)
				}
			}
		}
	}
	// Thread single-predecessor empty jump blocks even when the target has Phis
	// (e.g. Wasm `(br_if $exit) (br $hdr)` empty latch trampolines), renaming the
	// target's Phi predecessor from the empty block to its unique predecessor so
	// hot loop backedges emit a single conditional branch instead of `b.cond +8; b hdr`.
	{
		inDegMark := ir.tmpArena.Mark()
		inDeg := irArenaMake[int](ir.tmpArena, len(ir.blocks))
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			switch b.term {
			case irTermJump:
				if b.succ0 != railIRNoBlock {
					inDeg[b.succ0]++
				}
			case irTermBranch:
				if b.succ0 != railIRNoBlock {
					inDeg[b.succ0]++
				}
				if b.succ1 != railIRNoBlock {
					inDeg[b.succ1]++
				}
			case irTermBrTable:
				if b.succ0 != railIRNoBlock {
					inDeg[b.succ0]++
				}
				for i := uint32(0); i < b.tableCount; i++ {
					inDeg[ir.tableTargets[b.tableStart+i]]++
				}
			}
		}
		isEmptyJumpBlk := func(bid uint16) bool {
			if bid == railIRNoBlock || bid == ir.rpo[0] || inDeg[bid] != 1 {
				return false
			}
			tb := &ir.blocks[bid]
			if tb.isLoopHdr || tb.term != irTermJump || tb.succ0 == railIRNoBlock || tb.succ0 == bid || len(tb.phis) != 0 {
				return false
			}
			for _, nid := range tb.nodes {
				nd := &ir.nodes[nid]
				if !nd.dead && !(nd.op.isConst() && nd.remat) && nd.op != irParam && nd.op != irPhi && nd.op != irNop {
					return false
				}
			}
			return true
		}
		hasPredBlk := func(dst, pred uint16) bool {
			for _, p := range ir.blocks[dst].preds {
				if p == pred {
					return true
				}
			}
			for _, pnid := range ir.blocks[dst].phis {
				if ir.nodes[pnid].dead {
					continue
				}
				pd := &ir.phis[ir.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if ir.phiInputs[pd.inStart+uint32(k)].pred == pred {
						return true
					}
				}
			}
			return false
		}
		tryThreadSinglePred := func(aID, bID uint16) (uint16, bool) {
			if !isEmptyJumpBlk(bID) || bID == aID {
				return bID, false
			}
			bb := &ir.blocks[bID]
			hID := bb.succ0
			if hID == aID || hasPredBlk(hID, aID) {
				return bID, false
			}
			hb := &ir.blocks[hID]
			for i, p := range hb.preds {
				if p == bID {
					hb.preds[i] = aID
				}
			}
			for _, pnid := range hb.phis {
				if ir.nodes[pnid].dead {
					continue
				}
				pd := &ir.phis[ir.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if ir.phiInputs[pd.inStart+uint32(k)].pred == bID {
						ir.phiInputs[pd.inStart+uint32(k)].pred = aID
					}
				}
			}
			inDeg[bID] = 0
			bb.preds = nil
			return hID, true
		}
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			if inDeg[bid] == 0 && bid != ir.rpo[0] {
				continue
			}
			switch b.term {
			case irTermJump:
				if hID, ok := tryThreadSinglePred(bid, b.succ0); ok {
					b.succ0 = hID
				}
			case irTermBranch:
				if b.succ0 != b.succ1 {
					if hID, ok := tryThreadSinglePred(bid, b.succ0); ok {
						b.succ0 = hID
					}
					if hID, ok := tryThreadSinglePred(bid, b.succ1); ok {
						b.succ1 = hID
					}
				}
			}
		}
		ir.tmpArena.Rewind(inDegMark)
	}
	// Drop blocks made unreachable by empty-block jump threading from ir.rpo so
	// fallthrough detection sees the actual next emitted block (eliminating dead `b +4`).
	if len(ir.rpo) > 1 {
		tMark := ir.tmpArena.Mark()
		targeted := irArenaMake[bool](ir.tmpArena, len(ir.blocks))
		defer ir.tmpArena.Rewind(tMark)
		targeted[ir.rpo[0]] = true
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			switch b.term {
			case irTermJump:
				if b.succ0 != railIRNoBlock {
					targeted[b.succ0] = true
				}
			case irTermBranch:
				if b.succ0 != railIRNoBlock {
					targeted[b.succ0] = true
				}
				if b.succ1 != railIRNoBlock {
					targeted[b.succ1] = true
				}
			case irTermBrTable:
				if b.succ0 != railIRNoBlock {
					targeted[b.succ0] = true
				}
				for i := uint32(0); i < b.tableCount; i++ {
					targeted[ir.tableTargets[b.tableStart+i]] = true
				}
			}
		}
		keptRPO := ir.rpo[:0]
		for _, bid := range ir.rpo {
			if targeted[bid] {
				keptRPO = append(keptRPO, bid)
			}
		}
		ir.rpo = keptRPO
	}

	// 5. Emit prologue (or fast-path shrink-wrapped prefix) and RPO basic blocks.
	e.computeUsesAndFusions()
	// Strip callee-saved registers that were only held by nodes eliminated via
	// post-regalloc fusion or pruned unreachable blocks, then recompute frame offsets.
	if ir.usedCSGP != 0 || ir.usedCSFP != 0 {
		var realCSGP, realCSFP regMask
		markCS := func(nid uint16) {
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || (int(nid) < len(e.fused) && e.fused[nid]) {
				return
			}
			if nd.physReg != regNone {
				if nd.typ.isFloat() || nd.typ == mtV128 {
					if ir.usedCSFP.has(nd.physReg) {
						realCSFP = realCSFP.add(nd.physReg)
					}
				} else if ir.usedCSGP.has(nd.physReg) {
					realCSGP = realCSGP.add(nd.physReg)
				}
			}
			if int(nid) < len(ir.altHomes) {
				if ah := ir.altHomes[nid]; ah.kind != irAltNone {
					if ah.kind == irAltHi32 {
						if ir.usedCSGP.has(ah.reg) {
							realCSGP = realCSGP.add(ah.reg)
						}
					} else if ir.usedCSFP.has(ah.reg) {
						realCSFP = realCSFP.add(ah.reg)
					}
				}
			}
		}
		for i := 0; i < np && i < len(ir.nodes); i++ {
			if ir.nodes[i].op == irParam {
				markCS(uint16(i))
			}
		}
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			for _, pnid := range b.phis {
				markCS(pnid)
			}
			for _, nid := range b.nodes {
				markCS(nid)
			}
		}
		if realCSGP != ir.usedCSGP || realCSFP != ir.usedCSFP {
			ir.usedCSGP = realCSGP
			ir.usedCSFP = realCSFP
			f.calleeSaveGP = realCSGP
			f.calleeSaveFP = realCSFP
			f.calleeSaveBytes = 0
			if totalCS := realCSGP.count() + realCSFP.count(); totalCS > 0 {
				f.calleeSaveBytes = align16(8 * totalCS)
			}
			e.spillBase = int32(f.calleeSaveBytes)
			if ir.hasV128 {
				e.callSaveBase = int32(align16(int(e.spillBase)+8*ir.numSpillGP) + 16*(ir.numSpillFP+ir.numGapSlots))
			} else {
				e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.numSpillGP+ir.numSpillFP+ir.numGapSlots)))
			}
			nextOff := int(e.callSaveBase) + 8*ir.callSaveSlots
			if e.wrapperABI {
				e.wrapperResPtrOff = int32(nextOff)
				nextOff += 8
			}
			if hasWrapperCall {
				e.wrapperArgBase = int32(align16(nextOff))
				e.wrapperResOff = e.wrapperArgBase + int32(maxWrapperArgs)*8
				nextOff = int(e.wrapperResOff) + 8
			}
			if ir.hasGCAlloc {
				e.coldSaveBase = int32(align16(nextOff))
				if e.coldSaveUsesFullQ() {
					nextOff = int(e.coldSaveBase) + 688
				} else {
					nextOff = int(e.coldSaveBase) + 368
				}
			}
			if f.gcFrameRoots != nil && ir.hasGCAlloc {
				if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > nextOff {
					nextOff = minLocalBytes
				}
			}
			e.frameSize = int32(align16(nextOff))
			if e.frameSize > 16368 {
				return 0, errRailIRFallback
			}
			if f.gcFrameRoots != nil && ir.hasGCAlloc {
				if e.frameSize < 8 {
					e.frameSize = 16
				}
				f.gcFrameRoots.FrameBytes = uint32(e.frameSize)
			}
		}
	}
	emitStandardEntry()
	e.scalarLoopHdr = railIRNoBlock
	e.scalarLoopBody = railIRNoBlock
	e.scalarLoopOff = -1
	for ri, bid := range ir.rpo {
		b := &ir.blocks[bid]
		if b.isLoopHdr {
			f.alignCode(4)
		}
		b.codeOff = a.Len()
		fallthroughOnly := false
		if ri > 0 && len(b.preds) == 1 && b.preds[0] == ir.rpo[ri-1] {
			pb := &ir.blocks[ir.rpo[ri-1]]
			if (pb.term == irTermJump && pb.succ0 == bid) ||
				(pb.term == irTermBranch && pb.succ0 != pb.succ1 && (pb.succ0 == bid || pb.succ1 == bid)) {
				fallthroughOnly = true
			}
		}
		if !fallthroughOnly {
			e.clobberX16()
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberFlags()
		} else if e.lastFallthroughBlk != bid {
			e.clobberFlags()
		}
		scalarLoopOff := -1
		if b.isLoopHdr && ir.opFlags&irFlagMem != 0 {
			scalarLoopOff = e.tryEmitNeonPreLoop(bid)
		}
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			if nd.op == irLoad || nd.op == irStore {
				nj := ni + 1
				for nj < len(b.nodes) {
					nn := &ir.nodes[b.nodes[nj]]
					if nn.dead || nn.remat || e.fused[b.nodes[nj]] || e.isSkipped(b.nodes[nj]) || nn.op == irParam || nn.op == irPhi || nn.op == irNop {
						nj++
						continue
					}
					break
				}
				e.curEmitNode = railIRNoVal
				if nj < len(b.nodes) && e.tryEmitLoadStorePair(nid, b.nodes[nj]) {
					ni = nj
					continue
				}
				if nd.op == irLoad && e.tryEmitLoadPairLookahead(b, ni, nid) {
					continue
				}
				if nd.op == irStore && e.tryEmitStorePairLookahead(b, ni, nid) {
					continue
				}
				if e.tryEmitPostIndexLoadStore(b, ni, nid) {
					continue
				}
			}
			e.curEmitNode = nid
			e.skipSpillStoreGP = false
			e.skipSpillStoreFP = false
			if nd.physReg == regNone && (nd.homeSlot >= 0 || ir.altHomeOf(nid).kind != irAltNone) && (nd.typ == mtI32 || nd.typ == mtI64) && e.useCount[nid] == 1 {
				switch nd.op {
				case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
					irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor,
					irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
					irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
					irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
					irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
					irI32Bswap, irLoad, irGlobalGet, irSelect:
					for nj := ni + 1; nj < len(b.nodes); nj++ {
						nxID := b.nodes[nj]
						nx := &ir.nodes[nxID]
						if nx.dead || nx.remat || e.fused[nxID] || e.isSkipped(nxID) || nx.op == irParam || nx.op == irPhi || nx.op == irNop {
							continue
						}
						noFused := (nx.arg0 == railIRNoVal || !e.fused[nx.arg0]) && (nx.arg1 == railIRNoVal || !e.fused[nx.arg1])
						switch nx.op {
						case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
							irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
							if noFused && nx.sub == 0 && (e.flagsOnly == nil || !e.flagsOnly[nxID]) &&
								(nx.arg0 == nid || (nx.arg1 == nid && nx.arg0 != railIRNoVal && ir.nodes[nx.arg0].physReg != regNone)) {
								e.skipSpillStoreGP = true
							}
						case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
							irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
							if noFused && nx.arg0 == nid && nx.arg1 != railIRNoVal && ir.nodes[nx.arg1].op.isConst() {
								e.skipSpillStoreGP = true
							}
						case irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
							irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
							irI32Bswap:
							if nx.arg0 == nid {
								e.skipSpillStoreGP = true
							}
						}
						break
					}
				}
			}
			if nd.physReg == regNone && nd.homeSlot >= 0 && (nd.typ == mtF32 || nd.typ == mtF64) && e.useCount[nid] == 1 {
				switch nd.op {
				case irLoad, irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div,
					irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt,
					irF32DemoteF64, irF64PromoteF32:
					for nj := ni + 1; nj < len(b.nodes); nj++ {
						nxID := b.nodes[nj]
						nx := &ir.nodes[nxID]
						if nx.dead || nx.remat || e.fused[nxID] || nx.op == irParam || nx.op == irPhi || nx.op == irNop {
							continue
						}
						switch nx.op {
						case irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div:
							if nx.arg0 == nid || nx.arg1 == nid {
								e.skipSpillStoreFP = true
							}
						case irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt, irF32DemoteF64, irF64PromoteF32:
							if nx.arg0 == nid {
								e.skipSpillStoreFP = true
							}
						}
						break
					}
				}
			}
			e.emitNode(nid)
			e.skipSpillStoreGP = false
			e.skipSpillStoreFP = false
			if e.flagsBoolValid && !irOpPreservesFlags(nd.op, e.f.guardMode) {
				e.flagsBoolValid = false
			}
		}
		e.curEmitNode = railIRNoVal
		bpStart := len(e.branchPatches)
		e.emitBlockTerminator(ri, bid)
		patchLoopHdr, patchLoopOff := uint16(railIRNoBlock), -1
		if scalarLoopOff >= 0 {
			patchLoopHdr, patchLoopOff = bid, scalarLoopOff
		} else if e.scalarLoopBody == bid && e.scalarLoopOff >= 0 {
			patchLoopHdr, patchLoopOff = e.scalarLoopHdr, e.scalarLoopOff
			e.scalarLoopHdr = railIRNoBlock
			e.scalarLoopBody = railIRNoBlock
			e.scalarLoopOff = -1
		}
		if patchLoopOff >= 0 {
			keptBP := e.branchPatches[:bpStart]
			for _, bp := range e.branchPatches[bpStart:] {
				if bp.target == patchLoopHdr && bp.stubIdx < 0 && !bp.toEpil {
					ok := false
					if bp.isB14 {
						delta := (patchLoopOff - bp.at) >> 2
						if delta >= -8192 && delta <= 8191 {
							a.PatchBranch14(bp.at, patchLoopOff)
							ok = true
						}
					} else if bp.isB19 {
						ok = a.PatchBranch19(bp.at, patchLoopOff)
					} else {
						ok = a.PatchBranch26(bp.at, patchLoopOff)
					}
					if !ok {
						return 0, errRailIRFallback
					}
					continue
				}
				keptBP = append(keptBP, bp)
			}
			e.branchPatches = keptBP
		}
	}

	// 5. Shared epilogue.
	epilogueOff := a.Len()
	if e.wrapperABI {
		if len(e.modGlobalReg) > 0 {
			f.storeModuleGlobals(X2)
		}
		if rN == 1 {
			f.ld64(X1, SP, e.wrapperResPtrOff)
			rt := mtOf(f.ft.Results[0])
			if rt.isFloat() {
				a.FStoreDisp(X1, 0, 0, rt == mtF64)
			} else {
				f.st64(X1, 0, X0)
			}
		}
	}
	f.emitCalleeRestoreEpilogue()
	if e.frameSize > 0 {
		if e.frameSize <= 4095 {
			a.AddImm64(SP, SP, uint32(e.frameSize))
		} else {
			a.MovImm64(X16, uint64(e.frameSize))
			a.AddSPReg(X16)
		}
	}
	if f.makesCalls && !e.shrinkWrapCalls {
		a.LdpPost(FP, LR, SP, 16)
	}
	a.Ret()

	// 6. Cold edge stubs for conditional branches / br_table entries with Phi moves.
	for i := range e.coldStubs {
		st := &e.coldStubs[i]
		st.off = a.Len()
		e.emitEdgeMoves(st.pred, st.succ)
		st.branch = a.Branch()
	}

	// 6b. Cold out-of-line NaN / min-int / max-int checks for signed FCVTZS fast paths.
	for i := range e.hdrStubs {
		hs := &e.hdrStubs[i]
		stubOff := a.Len()
		if !a.PatchBranch19(hs.cbzOff, stubOff) {
			return 0, errRailIRFallback
		}
		e.f.a.SubImm64(hs.dst, linMemReg, uint32(abi.GCNativeViewPtrOffset))
		e.f.ld64(hs.dst, hs.dst, 0)
		e.f.ld32(hs.dst, hs.dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+hs.typeIndex*4))
		br := a.Branch()
		a.PatchBranch26(br, hs.retOff)
	}
	for i := range e.truncStubs {
		ts := &e.truncStubs[i]
		stubOff := a.Len()
		if !a.PatchBranch19(ts.br1, stubOff) {
			return 0, errRailIRFallback
		}
		if ts.br2 >= 0 && !a.PatchBranch19(ts.br2, stubOff) {
			return 0, errRailIRFallback
		}
		e.loadImmFP(31, ts.minBits, ts.srcF64)
		a.Fcmp(ts.xReg, 31, ts.srcF64)
		e.f.trapIf(a64.CondLE, trapTruncOverflow)
		if ts.checkMax {
			e.loadImmFP(31, ts.maxBits, ts.srcF64)
			a.Fcmp(ts.xReg, 31, ts.srcF64)
			e.f.trapIf(a64.CondGE, trapTruncOverflow)
		}
		retBr := a.Branch()
		if !a.PatchBranch26(retBr, ts.resumeOff) {
			return 0, errRailIRFallback
		}
	}

	// 6b2. Out-of-line traced-ref write-barrier stubs (Yuasa SATB + dual-bit card mark).
	if err := e.emitV6RefBarrierStubs(); err != nil {
		return 0, err
	}
	// 6b3. Out-of-line slow-alloc stubs for irGCV6StructAlloc & irGCV6ArrayAlloc (with exact GC stackmaps).
	if err := e.emitV6StructAllocStubs(); err != nil {
		return 0, err
	}
	if err := e.emitV6ArrayAllocStubs(); err != nil {
		return 0, err
	}
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && ir.hasGCAlloc {
		want := f.gcFrameRoots.AllocationMaskCount()
		if f.gcFrameRoots.SafepointCount() > want {
			return 0, errRailIRFallback
		}
		for f.gcFrameRoots.SafepointCount() < want {
			if !f.gcFrameRoots.AppendSafepoint(nil) {
				return 0, errRailIRFallback
			}
		}
	}

	// 6c. Trap stubs first so all executable code precedes trailing non-instruction data.
	f.emitTrapStubs()
	if f.representationLimit != functionRepresentationOK {
		return 0, errRailIRFallback
	}
	codeEnd := a.Len()

	// 6d. Out-of-line br_table jump tables (keeps hot dispatch code contiguous in I-cache).
	for i := range e.jumpTables {
		jt := &e.jumpTables[i]
		jt.tableOff = a.Len()
		if !a.PatchAdr(jt.adrAt, jt.tableOff) {
			return 0, errRailIRFallback
		}
		for k := uint32(0); k < jt.tableCount; k++ {
			a.B = binary.LittleEndian.AppendUint32(a.B, 0)
		}
	}

	// 7. Patch all branches and br_table entries.
	for _, bp := range e.branchPatches {
		var tgtOff int
		switch {
		case bp.toEpil:
			tgtOff = epilogueOff
		case bp.stubIdx >= 0:
			tgtOff = e.coldStubs[bp.stubIdx].off
		default:
			tgtOff = ir.blocks[bp.target].codeOff
		}
		if bp.isB14 {
			delta := (tgtOff - bp.at) >> 2
			if delta < -8192 || delta > 8191 {
				return 0, errRailIRFallback
			}
			a.PatchBranch14(bp.at, tgtOff)
		} else if bp.isB19 {
			if !a.PatchBranch19(bp.at, tgtOff) {
				return 0, errRailIRFallback
			}
		} else {
			if !a.PatchBranch26(bp.at, tgtOff) {
				return 0, errRailIRFallback
			}
		}
	}
	for i := range e.coldStubs {
		st := &e.coldStubs[i]
		if !a.PatchBranch26(st.branch, ir.blocks[st.succ].codeOff) {
			return 0, errRailIRFallback
		}
	}
	for _, tp := range e.tablePatches {
		tableOff := e.jumpTables[tp.jtIdx].tableOff
		tgtOff := ir.blocks[tp.target].codeOff
		if tp.stubIdx >= 0 {
			tgtOff = e.coldStubs[tp.stubIdx].off
		}
		rel := int32(tgtOff - tableOff)
		a.PatchU32(tableOff+tp.entryIdx*4, uint32(rel))
	}

	// 8. Literal pool & host adapter patch.
	if err := f.emitFloatConstPool(); err != nil {
		return 0, errRailIRFallback
	}
	if f.sc != nil {
		f.sc.codeTailDataBytes = a.Len() - codeEnd
	}
	if hostAdapter && !e.wrapperABI && !cachedAdapter {
		if !a.PatchBranch26(adapterCall, internalOff) {
			return 0, errRailIRFallback
		}
		if f.sc != nil && f.adapterReturnOff != 0 {
			f.sc.adapterTemplate.observe(f.ft, f.memSizeReg, a.B[:internalOff], f.adapterReturnOff, f.adapterEndOff)
		}
	}

	return internalOff, nil
}

// tryCompileRailIR attempts to compile a hot loop function through Switchyard
// Level 2 (RailIR SSA + GVN + LICM + Linear-Scan Regalloc + Packed Spill Slots).
// Returns errRailIRFallback before mutating any emitted code if the function is
// ineligible or hits any unsupported op / capacity bound.
func tryCompileRailIR(
	m *wasm.Module,
	gcTypeLayouts []codegen.GCTypeLayout,
	funcIdx int,
	body []byte,
	ft *wasm.CompType,
	nLocals int,
	hostAdapter, guardMode, interruptible bool,
	modGlobals []moduleGlobalPin,
	hints *funcHintView,
	gcFrameRoots *shared.GCFrameRootPlan,
	gcStructHelpers, gcArrayHelpers bool,
	customInstructions map[uint32]railcore.CustomInstruction,
	inlineTargets inlineTargetTable,
	calleeHints []funcHints,
	immutableTable immutableTableHint,
	policy CodegenPolicy,
	sc *scratch,
) ([]byte, []callReloc, int, error) {
	if !railIREnabled || os.Getenv("WAGO_RAILIR_DISABLE") == "1" || profileEnabled || interruptible || policy.CompactNative || len(customInstructions) != 0 || hints.flags.has(hintPreservesCallerPins) {
		return nil, nil, 0, errRailIRFallback
	}
	hasGCType := false
	for i := range gcTypeLayouts {
		if t := gcTypeLayouts[i].Type; t != nil && (t.Comp.Kind == wasm.CompStruct || t.Comp.Kind == wasm.CompArray) {
			hasGCType = true
			break
		}
	}
	v6GCMode := sc != nil && sc.v6GCABI && (gcStructHelpers || gcArrayHelpers) && hasGCType
	if v6GCMode && (!guardMode || !runtime.GCGuardPageSupported) {
		return nil, nil, 0, errRailIRFallback
	}
	v6NoGC := v6GCMode && sc.v6FuncNoGC != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncNoGC) && sc.v6FuncNoGC[funcIdx]
	v6ReadOnly := v6NoGC && sc.v6FuncReadOnly != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncReadOnly) && sc.v6FuncReadOnly[funcIdx]
	v6AllocMode := v6GCMode && !v6NoGC && !hints.flags.has(hintModuleEH|hintCallsImport) && !hints.hasTailTransfer() && (hints.flags.has(hintHasLoop) || hints.flags.has(hintHasCall))
	if gcFrameRoots != nil && !v6NoGC && !v6AllocMode {
		return nil, nil, 0, errRailIRFallback
	}
	if (gcStructHelpers || gcArrayHelpers) && !v6GCMode {
		return nil, nil, 0, errRailIRFallback
	}
	if v6GCMode {
		if hints.flags.has(hintModuleEH|hintCallsImport) || hints.hasTailTransfer() {
			return nil, nil, 0, errRailIRFallback
		}
		if !hints.flags.has(hintHasLoop) && (!v6NoGC && !v6AllocMode || (!hints.flags.has(hintHasCall) && len(body) < 64)) {
			return nil, nil, 0, errRailIRFallback
		}
		if !v6NoGC && !v6AllocMode && hints.flags.has(hintHasCall|hintHasNonDirectCall) {
			return nil, nil, 0, errRailIRFallback
		}
	}
	v6NoRefRegABI := sc != nil && sc.v6NoRefRegABI
	regABI := policy.EnabledOption(optRegABI) && (sigFitsRegABI(ft) || (v6GCMode && !v6NoRefRegABI && sigFitsV6RefRegABI(ft))) && len(ft.Results) <= 1
	if len(ft.Results) > 1 || (!regABI && !sigFitsRailIRWrapperABI(ft)) {
		return nil, nil, 0, errRailIRFallback
	}
	if _, hasMem1 := m.MemoryType(1); hasMem1 {
		return nil, nil, 0, errRailIRFallback
	}
	if mt0, ok := m.MemoryType(0); ok && (mt0.Limits.Addr64 || mt0.Shared) {
		return nil, nil, 0, errRailIRFallback
	}
	forceAll := os.Getenv("WAGO_RAILIR_FORCE_ALL") == "1"
	lazyCompile := sc != nil && sc.lazyCompile
	if !forceAll && !v6GCMode {
		hasLoop := hints.flags.has(hintHasLoop)
		if hints.flags.has(hintModuleEH) || hints.hasTailTransfer() ||
			(!lazyCompile && hints.flags.has(hintCallsImport) && len(m.Code) >= 32) ||
			len(body) > 98304 || nLocals > railIRMaxLocals {
			return nil, nil, 0, errRailIRFallback
		}
		// Keep tiny leaf non-loop functions and (in eager compilation) cold
		// single-shot acyclic helpers in large multi-function modules on Level 1
		// (hot tiny leaves are still inlined directly into RailIR loop callers).
		if !hasLoop {
			hotLeaf := hints.flags.has(hintHasInlineLoopCall) && sc != nil && len(sc.startGlobalConsts) > 0 && hints.flags.has(hintHasControlFlow)
			if !lazyCompile {
				if !hints.flags.has(hintHasCall|hintHasNonDirectCall) && len(body) < 80 && nLocals <= 10 && !hotLeaf {
					return nil, nil, 0, errRailIRFallback
				}
				if len(m.Code) >= 32 && !hints.flags.has(hintCallsSelf) &&
					((!hints.flags.has(hintHasInlineLoopCall) && (!hostAdapter || len(body) < 512)) ||
						(!hints.flags.has(hintHasCall|hintHasNonDirectCall) && !hotLeaf && len(body) < 160 && nLocals < 10) ||
						(len(m.Code) >= 256 && ((len(body) < 160 && nLocals < 10 && !hotLeaf) ||
							(!hints.flags.has(hintHasCall|hintHasNonDirectCall) && !hotLeaf && len(body) < 256 && nLocals < 14)))) {
					return nil, nil, 0, errRailIRFallback
				}
			} else if !hints.flags.has(hintHasCall|hintHasNonDirectCall) && len(body) < 48 && nLocals <= 8 && !hotLeaf {
				return nil, nil, 0, errRailIRFallback
			}
		}
	} else if v6GCMode {
		if len(body) < 48 || len(body) > 98304 || nLocals > railIRMaxLocals {
			return nil, nil, 0, errRailIRFallback
		}
	} else if hints.flags.has(hintModuleEH) || len(body) > 65536 || nLocals > railIRMaxLocals {
		return nil, nil, 0, errRailIRFallback
	}

	// Build localTypes slice from params + declared locals in m.Code[funcIdx].
	c := &m.Code[funcIdx]
	var localTypesBuf [32]machineType
	var localTypes []machineType
	if nLocals <= len(localTypesBuf) {
		localTypes = localTypesBuf[:0]
	} else {
		localTypes = make([]machineType, 0, nLocals)
	}
	for _, pt := range ft.Params {
		localTypes = append(localTypes, mtOf(pt))
	}
	for _, lr := range c.Locals.Runs {
		mt := mtOf(lr.Type)
		for range lr.Count {
			localTypes = append(localTypes, mt)
		}
	}

	var calleeClobbers []calleeClobberSummary
	var globalInitOnlyWriter []int32
	var startGlobalConsts []shared.StartGlobalConst
	var startReachable []bool
	startFuncIdx := -1
	var reuseIR *irFunc
	if sc != nil {
		calleeClobbers = sc.calleeClobbers
		globalInitOnlyWriter = sc.globalInitOnlyWriter
		startGlobalConsts = sc.startGlobalConsts
		startReachable = sc.startReachable
		startFuncIdx = sc.startFuncIdx
		if sc.railIR == nil {
			sc.railIR = acquireIRFunc()
		}
		reuseIR = sc.railIR
	}
	inHotCaller := hints.flags.has(hintHasInlineLoopCall) || ((lazyCompile || len(m.Code) <= 32) && hints.directCallRefs > 0 && len(body) <= 8192)
	ir, err := buildRailIR(m, funcIdx, ft, localTypes, body, inlineTargets, policy.EnabledOption(optInline), policy.EnabledOption(optRegABI), inHotCaller, calleeClobbers, globalInitOnlyWriter, startGlobalConsts, startReachable, startFuncIdx, immutableTable, gcTypeLayouts, v6GCMode, v6AllocMode, v6NoRefRegABI, lazyCompile, reuseIR)
	if err != nil {
		return nil, nil, 0, err
	}
	ir.lazyCompile = lazyCompile
	if v6AllocMode && ir.hasAnyCall {
		if moduleFuncCallsCanGCAlloc(m, ir) {
			ir.hasGCAlloc = true
			ir.hasAllocCall = true
		}
	}
	if reuseIR == nil {
		defer releaseIRFunc(ir)
	}

	ir.computeRPO()
	// Very large non-GC control-flow graphs put RailIR's loop transforms and
	// register allocator beyond their bounded admission range. Use Level 1
	// until those transforms can preserve the full graph's live ranges.
	rpoCap := 2048
	if (len(m.Code) < 32 || lazyCompile) && ir.hasAnyLoop && len(ir.tableTargets) >= 32 {
		rpoCap = railIRMaxBlocks
	}
	if !lazyCompile && len(m.Code) >= 32 && !(ir.hasAnyLoop && len(ir.tableTargets) >= 32) {
		if len(m.Code) >= 256 && ir.hasAnyCall && (!ir.hasAnyLoop || len(body) > 4096) {
			rpoCap = 256
		} else if !ir.hasAnyLoop || len(body) > 8192 {
			rpoCap = 384
		}
	}
	if !forceAll && !v6GCMode && len(ir.rpo) > rpoCap {
		return nil, nil, 0, errRailIRFallback
	}
	fastRPOCap := 192
	if len(m.Code) < 32 {
		fastRPOCap = 256
	}
	isFastTier := func() bool {
		if forceAll {
			return false
		}
		if lazyCompile {
			return len(ir.rpo) > 2048 || len(ir.nodes) > 32768
		}
		return len(ir.rpo) > fastRPOCap || len(ir.nodes) > 4096 ||
			(len(m.Code) >= 32 && len(ir.nodes) > 1536 && len(ir.rpo) > 96) ||
			(ir.hasAnyCall && len(m.Code) >= 32 && (len(ir.rpo) > 64 || len(ir.nodes) > 1024))
	}
	fastTier := isFastTier()
	// Defer small pure call-free struct-allocating loops (<= 260B, no arrays)
	// to Level 1 where v6AllocLoopDepth register-hoists AllocPtr/AllocLimit.
	// Only defer when a struct.new actually occurs inside a loop!
	if !forceAll && v6AllocMode && ir.hasAnyLoop && !ir.hasAnyCall && len(body) <= 260 {
		hasLoopStructAlloc, hasArray := false, false
		for i := range ir.nodes {
			switch ir.nodes[i].op {
			case irGCV6StructAlloc:
				if ir.blocks[ir.nodes[i].block].loopDepth > 0 {
					hasLoopStructAlloc = true
				}
			case irGCV6ArrayAlloc, irGCV6ArrayLen, irGCV6ArrayLoad, irGCV6ElemAddr, irGCV6BoundsCheck:
				hasArray = true
			}
		}
		if hasLoopStructAlloc && !hasArray {
			return nil, nil, 0, errRailIRFallback
		}
	}
	// Note: RailIR now has its own NEON copy/fill/map/reduce vectorizers, so we
	// no longer defer simple memory-loop kernels (<= 3072B) to Level 1.
	// Only tiny call-free functions (< 1024B FP or < 256B integer) defer below.
	if ir.opFlags&irFlagI64Mul != 0 {
		ir.peepholeUmulh()
	}
	if ir.opFlags&irFlagBitwise != 0 {
		ir.peepholeDeMorgan()
		ir.peepholeRangeChecks()
	}
	if ir.opFlags&irFlagShift != 0 {
		ir.peepholeBswap32()
	}
	if ir.opFlags&irFlagBitwise != 0 && ir.opFlags&irFlagShift != 0 {
		allowPMULL := shared.ARM64SupportsPMULL()
		if sc != nil {
			allowPMULL = sc.arm64Features.Has(shared.ARM64PMULL)
		}
		ir.peepholePrefixXor(allowPMULL)
	}
	if ir.hasV128 {
		ir.peepholeSIMDBitmask()
	}
	var memMinBytes uint64
	if mt, ok := m.MemoryType(0); ok && !mt.Shared {
		if shift := mt.EffectivePageSizeLog2(); shift <= 32 {
			if mt.Limits.Min >= (uint64(1) << (32 - shift)) {
				memMinBytes = 1 << 32
			} else {
				memMinBytes = mt.Limits.Min << shift
			}
		}
	}
	ir.memMinBytes = memMinBytes
	if sc != nil && len(sc.globalInitOnlyWriter) > 0 && funcIdx >= 0 && ir.opFlags&irFlagGlobal != 0 {
		giw := sc.globalInitOnlyWriter
		for i := range ir.nodes {
			nd := &ir.nodes[i]
			if !nd.dead && nd.op == irGlobalGet && nd.sub == 0 && int(nd.imm32) < len(giw) {
				w := giw[nd.imm32]
				if w == -1 || (w >= 0 && w != int32(funcIdx)) {
					nd.sub = 1
				}
			}
		}
	}
	ir.runDCE()
	dceDirty := false
	if !fastTier {
		dceDirty = ir.runLocalCSE()
	}
	if !fastTier && ir.opFlags&irFlagMem != 0 {
		ir.forwardDominatedLoads()
		dceDirty = true
	}
	idomValid := false
	if !fastTier {
		ir.foldRangeCheckBranches()
		idomValid = ir.foldDominatedBranches()
		if ir.threadConstBranchEdges(false) {
			idomValid = false
			dceDirty = true
			ir.mergeSinglePredBlocks()
			if ir.opFlags&irFlagMem != 0 {
				ir.forwardDominatedLoads()
			}
		}
	}
	switched := ir.foldSwitchChainsToBrTable()
	if switched {
		ir.opFlags |= irFlagBrTable
		idomValid = false
		ir.runDCE()
		dceDirty = false
	}
	if sc != nil && len(sc.privateGlobalOwner) > 0 && ir.opFlags&irFlagGlobal != 0 {
		ir.promotePrivateGlobals(funcIdx, sc.privateGlobalOwner, modGlobals)
	}
	if ir.opFlags&irFlagGlobal != 0 {
		ir.forwardLocalGlobals(calleeClobbers)
		dceDirty = true
	}
	if ir.mergeSinglePredBlocks() {
		idomValid = false
		if switched && ir.opFlags&irFlagMem != 0 {
			ir.forwardDominatedLoads()
			dceDirty = true
		}
	}
	if fastTier && switched && !isFastTier() {
		fastTier = false
	}
	if !fastTier && ir.peepholeKnownBits() {
		dceDirty = true
		if ir.threadConstBranchEdges(false) {
			idomValid = false
			if ir.mergeSinglePredBlocks() {
				idomValid = false
			}
		}
	}
	if ir.opFlags&irFlagBrTable != 0 && ir.lowerTwoTargetBrTables() {
		idomValid = false
		if ir.mergeSinglePredBlocks() {
			idomValid = false
		}
	}
	allowCondStore := len(m.Memories) == 0 || !m.Memories[0].Shared
	ifConverted := (!fastTier || len(ir.rpo) <= 256) && ir.ifConvertDiamonds(allowCondStore)
	if ifConverted {
		ir.opFlags |= irFlagSelect
		idomValid = false
		dceDirty = true
	}
	if ir.mergeSinglePredBlocks() {
		idomValid = false
		if switched && ir.opFlags&irFlagMem != 0 {
			ir.forwardDominatedLoads()
			dceDirty = true
		}
	}
	if fastTier && ifConverted && !isFastTier() {
		fastTier = false
	}
	if !fastTier {
		if ir.threadConstBranchEdges(true) {
			idomValid = false
			ir.threadConstBranchEdges(true)
			ir.computeRPO()
			ir.rebuildPredsAndPrunePhis()
			ir.mergeSinglePredBlocks()
			ir.foldDominatedBranches()
			ir.mergeSinglePredBlocks()
			ir.foldUnrolledConstants()
			if ir.opFlags&irFlagMem != 0 {
				ir.forwardDominatedLoads()
			}
			if ir.ifConvertDiamonds(allowCondStore) {
				ir.opFlags |= irFlagSelect
				ir.mergeSinglePredBlocks()
			}
			ir.runDCE()
			dceDirty = false
		}
		if ir.opFlags&irFlagSelect != 0 && ir.sinkBitmaskSelectChains() {
			idomValid = false
			dceDirty = true
		}
	}
	if ir.hasAnyLoop && fastTier {
		memBelow4GiB := false
		if mt, ok := m.MemoryType(0); ok && guardMode && mt.MaxByteLimitBelow4GiB() {
			memBelow4GiB = true
		}
		if ir.opFlags&irFlagDivRem != 0 {
			ir.lowerLoopConstDivRem()
			dceDirty = true
		}
		if dceDirty {
			ir.runDCE()
			dceDirty = false
		}
		ir.runLICM(guardMode, memBelow4GiB, memMinBytes, calleeClobbers, idomValid, v6ReadOnly, true)
		if v6GCMode {
			ir.elimGCV6BoundsChecks()
			ir.promoteLoopStructFields()
		}
		if ir.dedupConstants() {
			ir.runDCE()
		}
		ir.scheduleTermCondEarly()
	} else if ir.hasAnyLoop {
		if ir.rotateTopTestedLoops(idomValid) {
			idomValid = false
			if ir.foldConstCmpSelectAndBranches() {
				ir.rebuildPredsAndPrunePhis()
				if ir.mergeSinglePredBlocks() {
					ir.computeRPO()
				}
			}
			ir.runDCE()
			dceDirty = false
		}
		memBelow4GiB := false
		if mt, ok := m.MemoryType(0); ok && guardMode && mt.MaxByteLimitBelow4GiB() {
			memBelow4GiB = true
		}
		if ir.opFlags&irFlagDivRem != 0 {
			ir.lowerLoopConstDivRem()
			dceDirty = true
		}
		if ir.opFlags&irFlagMem != 0 {
			ir.foldKnownBoundOffsets()
			dceDirty = true
		}
		if dceDirty {
			ir.runDCE()
			dceDirty = false
		}
		ir.markConstRemat()
		promotedDiamond, _ := ir.runLICM(guardMode, memBelow4GiB, memMinBytes, calleeClobbers, idomValid, v6ReadOnly, false)
		if promotedDiamond {
			if ir.ifConvertDiamonds(allowCondStore) {
				ir.opFlags |= irFlagSelect
				idomValid = false
				if ir.mergeSinglePredBlocks() {
					idomValid = false
				}
			}
		}
		if promotedDiamond && ir.foldUnrolledConstants() {
			ir.computeRPO()
			ir.rebuildPredsAndPrunePhis()
			ir.mergeSinglePredBlocks()
			if ir.threadConstBranchEdges(true) {
				ir.mergeSinglePredBlocks()
			}
			ir.runDCE()
			ir.runLocalCSE()
		}
		if ir.reassociateLoopAdds() {
			ir.runDCE()
		}
		if ir.opFlags&irFlagMem != 0 && ir.opFlags&irFlagShift != 0 && ir.opFlags&irFlagBitwise != 0 && ir.combineAdjacentByteLoads() {
			ir.runDCE()
		}
		if v6GCMode {
			ir.elimGCV6BoundsChecks()
			ir.promoteLoopStructFields()
		}
		if guardMode && ir.opFlags&irFlagMem != 0 {
			ir.foldSafeLoadOffsets()
			if ir.opFlags&irFlagShift != 0 {
				ir.foldSafeScaledLoads(memBelow4GiB)
			}
		}
		ir.sinkColdExitPureNodes()
		eagerHeavyOK := lazyCompile || len(m.Code) < 32 || len(ir.rpo) <= 64
		if ir.unrollCountedLoops() {
			ir.computeRPO()
			ir.foldUnrolledConstants()
			ir.runLocalCSE()
			ir.runDCE()
			if eagerHeavyOK && ir.unrollCountedLoops() {
				ir.computeRPO()
				ir.foldUnrolledConstants()
				ir.runLocalCSE()
				ir.runDCE()
			}
		}
		if ir.opFlags&irFlagBitwise != 0 {
			ir.unrollPredicatedBitScanLoops([]int{2, 4})
		}
		if eagerHeavyOK {
			ir.unrollSmallInnerLoops(4)
		}
		postDirty := false
		if ir.opFlags&irFlagMem != 0 {
			ir.foldKnownBoundOffsets()
			postDirty = true
		}
		ir.dupTinyLoopLatches()
		if ir.dedupConstants() {
			postDirty = true
		}
		if eagerHeavyOK && ir.splitColdTrapOrBranches() {
			ir.foldDominatedBranches()
			ir.mergeSinglePredBlocks()
			postDirty = true
		}
		if ir.runLocalCSE() {
			postDirty = true
		}
		if ir.runDomGVN() {
			postDirty = true
			if ir.opFlags&irFlagMem != 0 {
				ir.forwardDominatedLoads()
			}
		}
		if postDirty {
			ir.runDCE()
		}
		ir.scheduleTermCondEarly()
		if ir.hasAnyCall {
			ir.splitCallFreeLoopExits()
			ir.splitOuterLoopGaps()
		}
	} else {
		if v6GCMode {
			ir.runV6LoopFreeCSE()
		}
		if ir.opFlags&irFlagMem != 0 {
			ir.foldKnownBoundOffsets()
			ir.promoteBlockHostBases(guardMode)
		}
		ir.dedupConstants()
	}
	ir.elimRedundantZeroExt()
	ir.runDCE()
	if ir.opFlags&irFlagDivRem != 0 {
		ir.markNonTrappingDivs()
	}

	var excludeGP regMask
	if !guardMode {
		excludeGP = excludeGP.add(X27)
	}
	if v6GCMode {
		// Hard Invariant 1 + v6 pinned GC regs: X19=CAGE_BASE, X20=MUTATOR_CTX, X27 (Go g/R27).
		// X24 is only needed for memSizeReg when explicit bounds checking is active.
		excludeGP = excludeGP.add(X19).add(X20).add(X27)
		if !guardMode && len(m.Memories) > 0 {
			excludeGP = excludeGP.add(X24)
		}
	}
	var modGlobMap map[uint32]Reg
	var roModGlobals map[uint32]Reg
	if len(modGlobals) > 0 {
		modGlobMap = make(map[uint32]Reg, len(modGlobals))
		var funcWrittenGlobals uint64
		funcWritesHigh := false
		for _, bid := range ir.rpo {
			for _, nid := range ir.blocks[bid].nodes {
				nd := &ir.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irGlobalSet:
					if nd.imm32 < 64 {
						funcWrittenGlobals |= 1 << nd.imm32
					} else {
						funcWritesHigh = true
					}
				case irCall:
					tgt := int(nd.imm32)
					if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].globalsValid {
						funcWrittenGlobals |= calleeClobbers[tgt].writtenGlobals
						if calleeClobbers[tgt].writesHighGlobal {
							funcWritesHigh = true
						}
					} else {
						funcWrittenGlobals = ^uint64(0)
						funcWritesHigh = true
					}
				case irCallIndirect:
					funcWrittenGlobals = ^uint64(0)
					funcWritesHigh = true
				}
			}
		}
		for _, mg := range modGlobals {
			excludeGP = excludeGP.add(mg.reg)
			modGlobMap[mg.global] = mg.reg
			isRO := false
			if gt, ok := m.GlobalTypeByIndex(mg.global); ok && !gt.Mutable {
				isRO = true
			} else if mg.global < 64 {
				isRO = (funcWrittenGlobals & (1 << mg.global)) == 0
			} else {
				isRO = !funcWritesHigh
			}
			if isRO {
				if roModGlobals == nil {
					roModGlobals = make(map[uint32]Reg, len(modGlobals))
				}
				roModGlobals[mg.global] = mg.reg
			}
		}
	}

	var csGP, csFP regMask
	var csABI bool
	if sc != nil {
		csGP = sc.calleeSavedGP
		csFP = sc.calleeSavedFP
		csABI = csGP != 0 || csFP != 0
	}
	{
		unwrappedEqz := false
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			if b.term == irTermBranch && b.termCond != railIRNoVal {
				for {
					cn := &ir.nodes[b.termCond]
					if cn.dead {
						break
					}
					if cn.op == irI32Eqz && cn.arg0 != railIRNoVal && ir.nodes[cn.arg0].op.isCompare() {
						b.termCond = cn.arg0
						b.succ0, b.succ1 = b.succ1, b.succ0
						unwrappedEqz = true
						continue
					}
					// Unwrap boolean-vs-zero compares on 0/1 compare results:
					// gt_s(b, 0) / gt_u(b, 0) / ne(b, 0) -> b; le_s(b, 0) / le_u(b, 0) / eq(b, 0) -> !b.
					if (cn.op == irI32GtS || cn.op == irI32GtU || cn.op == irI32Ne || cn.op == irI32LeS || cn.op == irI32LeU || cn.op == irI32Eq) &&
						cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal &&
						ir.nodes[cn.arg0].op.isCompare() && ir.nodes[cn.arg1].op == irConstI32 && ir.nodes[cn.arg1].imm64 == 0 {
						b.termCond = cn.arg0
						if cn.op == irI32LeS || cn.op == irI32LeU || cn.op == irI32Eq {
							b.succ0, b.succ1 = b.succ1, b.succ0
						}
						unwrappedEqz = true
						continue
					}
					break
				}
			}
		}
		if unwrappedEqz {
			ir.runDCE()
		}
	}
	ir.markConstRemat()
	ir.markPreRegAllocFusions()
	if err := ir.runRegAlloc(csGP, csFP, excludeGP, calleeClobbers, csABI, roModGlobals, guardMode, fastTier && !(ir.hasAnyLoop && len(m.Code) < 32 && len(ir.rpo) <= 512 && len(ir.nodes) <= 6144)); err != nil {
		return nil, nil, 0, err
	}

	// Build a minimal fn host for a64.Asm, adapter, trap stubs, and relocs.
	sc.reset()
	sc.asm.DenseIdxDisp = true
	sc.asm.ReuseIndexedBase = policy.EnabledOption(optIndexedBaseReuse) && !sc.noIndexedReuse
	sc.asm.DisableLogicalMoveImmediate = !logicalMoveImmediateEnabled ||
		(!policy.CompactNative && !hints.flags.has(hintHasLoop))
	sc.asm.AllowSingleNegativeMove32 = policy.EnabledOption(optSingleNegativeMove32)
	sc.asm.DisableCompactMoveImmediate32 = !compactMoveImmediate32Enabled || !policy.CompactNative
	sc.codeTailDataBytes = 0
	sc.asm.Grow(asmCapForBody(len(body)))
	var prevGCHelperUses uint64
	prevUsedARM64Features := shared.ARM64Features(0)
	var f *fn
	if sc != nil {
		prevGCHelperUses = sc.fnState.gcHelperUses
		prevUsedARM64Features = sc.fnState.usedARM64Features
		f = &sc.fnState
	} else {
		f = &fn{}
	}
	*f = fn{
		m:                         m,
		ft:                        ft,
		a:                         sc.asm,
		sc:                        sc,
		localType:                 localTypes,
		guardMode:                 guardMode,
		policy:                    policy,
		memSizeReg:                X27,
		calleeSavedABI:            csABI,
		calleeSavedGPMask:         csGP,
		calleeSavedFPMask:         csFP,
		adapterBacklink:           sc.moduleNeedsAdapterBacklink(calleeHints),
		traceFuncIdx:              uint32(m.ImportedFuncCount() + funcIdx),
		immutableLocalTable:       immutableTable.local,
		immutablePreparedTable:    immutableTable.preparedLocal,
		immutableInternalEntries:  immutableTable.internalEntries,
		immutablePreparedTargets:  immutableTable.preparedTargets,
		immutablePreparedIndex:    immutableTable.preparedIndex,
		immutableTableType:        immutableTable.typeKey,
		immutableTableTyped:       immutableTable.typed,
		monomorphicTarget:         immutableTable.monomorphicTarget,
		gcStructHelpers:           gcStructHelpers,
		gcArrayHelpers:            gcArrayHelpers,
		gcTypeLayouts:             gcTypeLayouts,
		gcDisableLegacyHandleCast: v6GCMode,
		v6NoRefRegABI:             v6NoRefRegABI,
		gcFrameRoots:              gcFrameRoots,
		calleeHints:               calleeHints,
	}
	if !ir.hasGCAlloc {
		if gcFrameRoots != nil && gcFrameRoots.Candidate && (!v6NoGC || gcFrameRoots.AllocationMaskCount() > 0) {
			if sc != nil {
				sc.fnState.gcHelperUses = prevGCHelperUses
				sc.fnState.usedARM64Features = prevUsedARM64Features
			}
			return nil, nil, 0, errRailIRFallback
		}
		f.gcFrameRoots = nil
	} else {
		ir.ensureIdomForGC()
	}
	if guardMode || len(m.Memories) == 0 {
		f.memSizeReg = regNone
	} else if gcStructHelpers || gcArrayHelpers {
		// Match Level 1: never write X27 (Go's reserved R27 register) when GC helpers are active.
		f.memSizeReg = X24
	}
	f.installModuleGlobals(modGlobals)
	emMark := ir.tmpArena.Mark()
	defer ir.tmpArena.Rewind(emMark)
	em := irEmitter{
		f:             f,
		ir:            ir,
		wrapperABI:    !regABI,
		modGlobalReg:  modGlobMap,
		x16DecodeVal:  railIRNoVal,
		branchPatches: irArenaCap[irBranchPatch](ir.tmpArena, max(32, len(ir.rpo))),
		tablePatches:  irArenaCap[irTablePatch](ir.tmpArena, max(64, len(ir.tableTargets))),
		coldStubs:     irArenaCap[irColdEdgeStub](ir.tmpArena, 16),
		jumpTables:    irArenaCap[irJumpTable](ir.tmpArena, 8),
		gpMoves0:      irArenaCap[irParMove](ir.tmpArena, 16),
		fpMoves0:      irArenaCap[irParMove](ir.tmpArena, 16),
		gpMoves1:      irArenaCap[irParMove](ir.tmpArena, 16),
		fpMoves1:      irArenaCap[irParMove](ir.tmpArena, 16),
	}
	internalOff, err := em.emitFunction(hostAdapter, body)
	if err != nil {
		f.representationLimit = functionRepresentationOK
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.Exact = true
			f.gcFrameRoots.ResetSafepoints()
			f.gcFrameRoots.ResetCallsites()
			f.gcFrameRoots.FrameBytes = 0
			f.gcFrameRoots.AdapterReturnOffset = 0
		}
		if sc != nil {
			sc.fnState.gcHelperUses = prevGCHelperUses
			sc.fnState.usedARM64Features = prevUsedARM64Features
		}
		return nil, nil, 0, err
	}
	if sc != nil {
		f.gcHelperUses |= prevGCHelperUses
		f.usedARM64Features |= prevUsedARM64Features
	}
	return f.a.B, f.relocs, internalOff, nil
}

// moduleFuncCallsCanGCAlloc performs a fast interprocedural fixed-point scan
// over m.Code to determine whether any call or call_ref inside ir can
// transitively trigger a WasmGC allocation. Allocation-free callees (e.g.
// pure AST evaluators or scalar closure kernels) never relocate GC refs, so
// callers can keep GC refs in callee-saved registers and omit GC safepoint frames.
func moduleFuncCallsCanGCAlloc(m *wasm.Module, ir *irFunc) bool {
	if m == nil || len(m.Code) == 0 || len(m.Code) > 256 || m.ImportedFuncCount() > 0 {
		return true
	}
	n := len(m.Code)
	canAlloc := make([]bool, n)
	directCalls := make([][]int, n)
	hasIndirect := make([]bool, n)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	var imm wasm.InstructionImmediate
	for fi := 0; fi < n; fi++ {
		r := wasm.NewReader(m.Code[fi].BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				canAlloc[fi] = true
				break
			}
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				canAlloc[fi] = true
				break
			}
			switch imm.Kind {
			case wasm.InstrCall, wasm.InstrReturnCall:
				if int(imm.Index) >= n {
					canAlloc[fi] = true
				} else {
					directCalls[fi] = append(directCalls[fi], int(imm.Index))
				}
			case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				hasIndirect[fi] = true
			case wasm.InstrThrow, wasm.InstrThrowRef:
				canAlloc[fi] = true
			}
			if op == 0xfb {
				switch imm.Subopcode {
				case 0, 1, 6, 7, 8, 9, 10, 26, 27: // struct.new*, array.new*, any.convert_extern, extern.convert_any
					canAlloc[fi] = true
				}
			}
			if canAlloc[fi] {
				break
			}
		}
	}
	changed := true
	for changed {
		changed = false
		for fi := 0; fi < n; fi++ {
			if canAlloc[fi] && hasIndirect[fi] {
				continue
			}
			for _, dst := range directCalls[fi] {
				if canAlloc[dst] && !canAlloc[fi] {
					canAlloc[fi] = true
					changed = true
				}
				if hasIndirect[dst] && !hasIndirect[fi] {
					hasIndirect[fi] = true
					changed = true
				}
			}
		}
	}
	for i := range ir.nodes {
		nd := &ir.nodes[i]
		if nd.dead {
			continue
		}
		switch nd.op {
		case irCall:
			dst := int(nd.imm32)
			if dst < 0 || dst >= n || canAlloc[dst] || hasIndirect[dst] {
				return true
			}
		case irCallIndirect:
			typeIdx := nd.imm32
			reqRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIdx}), false)
			for fi := 0; fi < n; fi++ {
				if fi >= len(m.FuncTypes) {
					return true
				}
				actRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: m.FuncTypes[fi].Index}), false)
				if m.ReferenceTypeSubtype(actRef, reqRef) && (canAlloc[fi] || hasIndirect[fi]) {
					return true
				}
			}
		}
	}
	return false
}
