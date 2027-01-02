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
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
	"math/bits"
	"os"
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
	bid        uint16
	tableCount uint32
	tableOff   int
}

type irEmitter struct {
	f                *zT1Fn
	ir               *irFunc
	wrapperABI       bool
	fastTier         bool
	shrinkWrapCalls  bool
	inPrefixFast     bool
	prefixBlockMask  []bool
	wrapperResPtrOff int32
	wrapperArgBase   int32
	wrapperResOff    int32
	spillBase        int32
	callSaveBase     int32
	coldSaveBase     int32
	frameSize        int32
	useCount         []uint16
	fused            []bool
	flagsOnly        []bool
	skipped          []bool
	branchPatches    []irBranchPatch
	coldStubs        []irColdEdgeStub
	truncStubs       []irTruncStub
	refBarrierStubs  []irRefBarrierStub
	structAllocStubs []irStructAllocStub
	arrayAllocStubs  []irArrayAllocStub
	hdrStubs         []irHdrStub
	x16DecodeVal     uint16 // ValueID whose Decode(val) is currently cached in X16 (railIRNoVal if none)
	x16Mem64Val      uint16 // ValueID whose linMemReg + rA is currently cached in X16 for MemAddr64
	checked64        [8]struct {
		addr   uint16
		maxEnd uint64
	} // ValueIDs proven in-bounds up to maxEnd in current straight-line run
	checked64Len       uint8
	mem64MinBytes      uint64
	curEmitBlk         *irBlock
	curEmitIdx         int
	jumpTables         []irJumpTable
	tablePatches       []irTablePatch
	gpMoves0           []irParMove
	fpMoves0           []irParMove
	gpMoves1           []irParMove
	fpMoves1           []irParMove
	modGlobals         []moduleGlobalPin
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

func (e *irEmitter) modGlobalRegOf(g uint32) (Reg, bool) {
	for _, mg := range e.modGlobals {
		if mg.global == g {
			return mg.reg, true
		}
	}
	return regNone, false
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
	if op.IsCompare() {
		return true
	}
	switch op {
	case irSelect, irCopy, irNop, irHostBase, irHostConstBase,
		irConstI32, irConstI64, irConstF32, irConstF64,
		irI32Add, irI32Sub, irI32Mul, irI32Umulh, irI32Smulh,
		irI32And, irI32Or, irI32Xor, irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
		irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irI64Bswap,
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
	e.x16Mem64Val = railIRNoVal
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
	if e.ir.HasV128 && slot >= int16(e.ir.NumSpillGP) {
		fpBase := int32(align16(int(e.spillBase) + 8*e.ir.NumSpillGP))
		return fpBase + int32(slot-int16(e.ir.NumSpillGP))*16
	}
	return e.spillBase + int32(slot)*8
}

func (e *irEmitter) valLoc(v uint16) irMoveLoc {
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return irMoveLoc{kind: irLocReg, reg: Reg(nd.PhysReg), typ: machineType(nd.Typ)}
	}
	if nd.Op == irConstV128 && nd.Remat {
		return irMoveLoc{kind: irLocConst, imm64: uint64(nd.Imm32), typ: mtV128}
	}
	if nd.Op.IsConst() {
		return irMoveLoc{kind: irLocConst, imm64: nd.Imm64, typ: machineType(nd.Typ)}
	}
	if nd.Remat {
		var baseReg Reg = regNone
		if nd.Arg0 != railIRNoVal && int(nd.Arg0) < len(e.ir.Nodes) {
			baseReg = Reg(e.ir.Nodes[nd.Arg0].PhysReg)
		}
		return irMoveLoc{kind: irLocRemat, reg: baseReg, imm64: uint64(v), typ: machineType(nd.Typ)}
	}
	if ah := e.ir.AltHomeOf(v); ah.Kind != irAltNone {
		switch ah.Kind {
		case irAltHi32:
			return irMoveLoc{kind: irLocHi32, reg: Reg(ah.Reg), typ: machineType(nd.Typ)}
		case irAltFPScalar:
			return irMoveLoc{kind: irLocFPScalar, reg: Reg(ah.Reg), typ: machineType(nd.Typ)}
		case irAltFPLane32:
			return irMoveLoc{kind: irLocFPLane32, reg: Reg(ah.Reg), lane: ah.Lane, typ: machineType(nd.Typ)}
		case irAltFPLane64:
			return irMoveLoc{kind: irLocFPLane64, reg: Reg(ah.Reg), lane: ah.Lane, typ: machineType(nd.Typ)}
		}
	}
	return irMoveLoc{kind: irLocSlot, slot: nd.HomeSlot, typ: machineType(nd.Typ)}
}

func (e *irEmitter) valDstLoc(v uint16, pos int32) irMoveLoc {
	loc := e.valLoc(v)
	if loc.kind == irLocReg && !irIsFPBank(t2.MachineType(loc.typ)) && e.ir.IsLo32Protected(t2.Reg(loc.reg), pos) {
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
	if mr, ok := e.modGlobalRegOf(nd.Imm32); ok {
		if dst != mr {
			if nd.Typ == t2.MtI64 {
				e.f.a.MovReg64(dst, mr)
			} else {
				e.f.a.MovReg32(dst, mr)
			}
		}
		return
	}
	if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
		if e.x16GlobalsValid && dst != X16 {
			if nd.Typ == t2.MtI64 {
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
		if nd.Typ == t2.MtI64 {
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
	e.f.ld64(dst, dst, int32(nd.Imm32)*8)
	if nd.Typ == t2.MtI64 {
		e.f.ld64(dst, dst, 0)
	} else {
		e.f.ld32(dst, dst, 0)
	}
}

func (e *irEmitter) emitRematAddGP(dst Reg, nd *irNode) {
	if nd.Op == irGlobalGet {
		e.emitRematGlobalGetGP(dst, nd)
		return
	}
	if nd.Op == irLoad {
		ea := int32(uint64(uint32(e.ir.Nodes[nd.Arg0].Imm64)) + uint64(nd.Imm32))
		if nd.Sub == irMemI64 {
			e.f.ld64(dst, linMemReg, ea)
		} else {
			e.f.ld32(dst, linMemReg, ea)
		}
		return
	}
	e.emitRematAddGPWithBase(dst, Reg(e.ir.Nodes[nd.Arg0].PhysReg), nd)
}

func (e *irEmitter) emitRematAddGPWithBase(dst, baseReg Reg, nd *irNode) {
	a := e.f.a
	imm := e.ir.Nodes[nd.Arg1].Imm64
	if nd.Op == irI32Add || nd.Op == irI32Sub {
		delta := int32(imm)
		if nd.Op == irI32Sub {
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
	if nd.Op == irI64Sub {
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
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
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
		if nd.Op.IsConst() && e.scratchGPVal[slot] != railIRNoVal {
			prev := &e.ir.Nodes[e.scratchGPVal[slot]]
			if prev.Op == nd.Op && prev.Imm64 == nd.Imm64 {
				e.scratchGPVal[slot] = v
				return scratch
			}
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
	if nd.Op.IsConst() {
		if scratch == X16 {
			e.clobberX16()
		}
		e.loadImmGP(scratch, nd.Imm64, nd.Typ == t2.MtI64)
		if scratch == X1 {
			e.scratchGPVal[0] = v
		} else if scratch == X17 {
			e.scratchGPVal[1] = v
		}
		return scratch
	}
	if nd.Remat {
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
	if ah := e.ir.AltHomeOf(v); ah.Kind != irAltNone {
		switch ah.Kind {
		case irAltHi32:
			e.f.a.LsrImm(scratch, Reg(ah.Reg), 32, false)
		case irAltFPScalar:
			e.f.a.FmovToGpr(scratch, Reg(ah.Reg), nd.Typ == t2.MtI64)
		case irAltFPLane32:
			e.f.a.NeonUmovS(scratch, Reg(ah.Reg), ah.Lane)
		case irAltFPLane64:
			e.f.a.NeonUmovD(scratch, Reg(ah.Reg), ah.Lane)
		}
	} else {
		e.f.a.Load64(scratch, SP, uint32(e.spillOff(nd.HomeSlot)))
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
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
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
		if nd.Op.IsConst() && e.scratchFPVal[slot] != railIRNoVal {
			prev := &e.ir.Nodes[e.scratchFPVal[slot]]
			if prev.Op == nd.Op && prev.Imm64 == nd.Imm64 && (nd.Op != irConstV128 || prev.Imm32 == nd.Imm32) {
				e.scratchFPVal[slot] = v
				return scratch
			}
		}
		if e.scratchFPVal[otherSlot] == v {
			if nd.Typ == t2.MtV128 {
				e.f.a.NeonMov16b(scratch, otherReg)
			} else {
				e.f.a.FmovReg(scratch, otherReg, true)
			}
			e.scratchFPVal[slot] = v
			return scratch
		}
	}
	if nd.Op == irConstV128 && nd.Remat {
		c := e.ir.V128Consts[nd.Imm32]
		coldEmitV128BitsHook(e, scratch, c[0], c[1])
		if scratch == 1 {
			e.scratchFPVal[0] = v
		} else if scratch == 15 {
			e.scratchFPVal[1] = v
		}
		return scratch
	}
	if nd.Op.IsConst() {
		e.loadImmFP(scratch, nd.Imm64, nd.Typ == t2.MtF64)
		if scratch == 1 {
			e.scratchFPVal[0] = v
		} else if scratch == 15 {
			e.scratchFPVal[1] = v
		}
		return scratch
	}
	if nd.Typ == t2.MtV128 {
		e.f.a.LdrQ(scratch, SP, e.spillOff(nd.HomeSlot))
	} else {
		e.f.a.FLoadDisp(scratch, SP, e.spillOff(nd.HomeSlot), true)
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
	if arg1 != railIRNoVal && e.ir.Nodes[arg1].PhysReg == t2.RegNone &&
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
	if nd.PhysReg != t2.RegNone {
		if e.ir.IsLo32Protected(nd.PhysReg, nd.Pos) {
			// Route Tier-2 lo32 host writes through a scratch register so commitGP
			// inserts the result via BFI #0, #32 without zeroing bits 32..63.
			if scratch == Reg(nd.PhysReg) {
				scratch = X1
				if Reg(nd.PhysReg) == X1 {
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
		return Reg(nd.PhysReg)
	}
	if scratch == X1 {
		e.scratchGPVal[0] = railIRNoVal
	} else if scratch == X17 {
		e.scratchGPVal[1] = railIRNoVal
	}
	return scratch
}

func (e *irEmitter) commitGP(nd *irNode, r Reg) {
	if nd.PhysReg != t2.RegNone {
		if e.ir.IsLo32Protected(nd.PhysReg, nd.Pos) {
			e.f.a.Bfi64(Reg(nd.PhysReg), r, 0, 32)
			e.clobberGP(Reg(nd.PhysReg))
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
		if ah := e.ir.AltHomeOf(e.curEmitNode); ah.Kind != irAltNone {
			switch ah.Kind {
			case irAltHi32:
				e.f.a.Bfi64(Reg(ah.Reg), r, 32, 32)
				e.clobberGP(Reg(ah.Reg))
			case irAltFPScalar:
				e.f.a.FmovFromGpr(Reg(ah.Reg), r, nd.Typ == t2.MtI64)
			case irAltFPLane32:
				e.f.a.NeonInsS(Reg(ah.Reg), r, ah.Lane)
			case irAltFPLane64:
				e.f.a.NeonInsD(Reg(ah.Reg), r, ah.Lane)
			}
			if r == X1 {
				e.scratchGPVal[0] = e.curEmitNode
			} else if r == X17 {
				e.scratchGPVal[1] = e.curEmitNode
			}
			return
		}
	}
	if nd.HomeSlot >= 0 {
		e.f.a.Store64(r, SP, uint32(e.spillOff(nd.HomeSlot)))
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
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	if scratch == 1 {
		e.scratchFPVal[0] = railIRNoVal
	} else if scratch == 15 {
		e.scratchFPVal[1] = railIRNoVal
	}
	return scratch
}

func (e *irEmitter) commitFP(nd *irNode, r Reg) {
	if nd.PhysReg == t2.RegNone && nd.HomeSlot >= 0 {
		if e.skipSpillStoreFP && r == 1 && e.curEmitNode != railIRNoVal && nd.Typ != t2.MtV128 {
			e.scratchFPVal[0] = e.curEmitNode
			return
		}
		if nd.Typ == t2.MtV128 {
			e.f.a.StrQ(SP, e.spillOff(nd.HomeSlot), r)
		} else {
			e.f.a.FStoreDisp(SP, e.spillOff(nd.HomeSlot), r, true)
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
		if isV128 {
			c := e.ir.V128Consts[uint32(src.imm64)]
			coldEmitV128BitsHook(e, dst.reg, c[0], c[1])
		} else {
			e.loadImmFP(dst.reg, src.imm64, src.typ == mtF64)
		}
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
		if isV128 {
			c := e.ir.V128Consts[uint32(src.imm64)]
			coldEmitV128BitsHook(e, 31, c[0], c[1])
			e.f.a.StrQ(SP, e.spillOff(dst.slot), 31)
		} else {
			e.loadImmFP(31, src.imm64, src.typ == mtF64)
			e.f.a.FStoreDisp(SP, e.spillOff(dst.slot), 31, true)
		}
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
	pmMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(pmMark)
	pending := irArenaCap[irParMove](e.ir.TmpSlab, len(moves))
	consts := irArenaCap[irParMove](e.ir.TmpSlab, len(moves))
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
			if e.ir.HasV128 {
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
	nd := &e.ir.Nodes[v]
	switch nd.Op {
	case irHostConstBase:
		off := uint64(nd.Imm32)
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
		ea := int32(uint64(uint32(e.ir.Nodes[nd.Arg0].Imm64)) + uint64(nd.Imm32))
		if nd.Sub == irMemI64 {
			e.f.ld64(dst, linMemReg, ea)
		} else {
			e.f.ld32(dst, linMemReg, ea)
		}
	default:
		e.emitRematAddGPWithBase(dst, baseReg, nd)
	}
}

func (e *irEmitter) collectEdgeMovesInto(pred, succ uint16, gpMoves, fpMoves []irParMove) ([]irParMove, []irParMove) {
	sb := &e.ir.Blocks[succ]
	for _, phiNID := range sb.Phis {
		nd := &e.ir.Nodes[phiNID]
		if nd.Dead {
			continue
		}
		p := &e.ir.Phis[nd.Arg0]
		var srcVal uint16 = railIRNoVal
		for i := uint16(0); i < p.InCount; i++ {
			inp := e.ir.PhiInputs[p.InStart+uint32(i)]
			if inp.Pred == pred {
				srcVal = inp.Val
				break
			}
		}
		if srcVal == railIRNoVal || srcVal == phiNID {
			continue
		}
		dstLoc := e.valLoc(phiNID)
		if dstLoc.kind == irLocReg && !irIsFPBank(nd.Typ) &&
			(e.ir.IsLo32Protected(t2.Reg(dstLoc.reg), e.ir.Blocks[pred].EndPos) || e.ir.IsLo32Protected(t2.Reg(dstLoc.reg), e.ir.Blocks[succ].StartPos)) {
			dstLoc.kind = irLocLo32
		}
		srcLoc := e.valLoc(srcVal)
		if dstLoc.equal(srcLoc) {
			continue
		}
		if irIsFPBank(nd.Typ) {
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
	pmMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(pmMark)
	pending := irArenaCap[combMove](e.ir.TmpSlab, len(gpMoves)+len(fpMoves))
	consts := irArenaCap[combMove](e.ir.TmpSlab, len(gpMoves)+len(fpMoves))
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
			if e.ir.HasV128 || hasFPLane {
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
			if e.ir.HasV128 || hasFPLane {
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
	n := len(e.ir.Nodes)
	if len(e.ir.RAUseCount) < n {
		if cap(e.ir.RAUseCount) < n {
			grow := t2.SlabMake[uint16](e.ir.TmpSlab, n)
			copy(grow, e.ir.RAUseCount)
			e.ir.RAUseCount = grow
		} else {
			oldLen := len(e.ir.RAUseCount)
			e.ir.RAUseCount = e.ir.RAUseCount[:n]
			clear(e.ir.RAUseCount[oldLen:])
		}
	}
	if len(e.ir.Fused) < n {
		if cap(e.ir.Fused) < n {
			grow := t2.SlabMake[bool](e.ir.TmpSlab, n)
			copy(grow, e.ir.Fused)
			e.ir.Fused = grow
		} else {
			oldLen := len(e.ir.Fused)
			e.ir.Fused = e.ir.Fused[:n]
			clear(e.ir.Fused[oldLen:])
		}
	}
	e.useCount = e.ir.RAUseCount
	e.fused = e.ir.Fused
	if e.fastTier && !e.ir.HasAnyLoop {
		return
	}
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
		vn := &e.ir.Nodes[v]
		if vn.Op == irCall || vn.Op == irCallIndirect {
			return false
		}
		return (vn.Arg0 != railIRNoVal && int(vn.Arg0) < n && e.fused[vn.Arg0]) ||
			(vn.Arg1 != railIRNoVal && int(vn.Arg1) < n && e.fused[vn.Arg1])
	}
	isConstShift := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || e.useCount[v] != 1 || hasFusedInput(v) {
			return false
		}
		sn := &e.ir.Nodes[v]
		if !is64 {
			return (sn.Op == irI32Shl || sn.Op == irI32ShrU || sn.Op == irI32ShrS) && e.ir.Nodes[sn.Arg1].Op == irConstI32
		}
		return (sn.Op == irI64Shl || sn.Op == irI64ShrU || sn.Op == irI64ShrS) && e.ir.Nodes[sn.Arg1].Op == irConstI64
	}
	isIntCmpOp := func(op irOp) bool {
		return op == irI32Eqz || op == irI64Eqz || (op >= irI32Eq && op <= irI32GeU) || (op >= irI64Eq && op <= irI64GeU)
	}
	for _, bid := range e.ir.RPO {
		b := &e.ir.Blocks[bid]
		prevEmit := railIRNoVal
		prevPrevEmit := railIRNoVal
		for bi, nid := range b.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || nd.Remat || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop || e.fused[nid] {
				continue
			}
			hasFusedArg := nd.Op != irCall && nd.Op != irCallIndirect &&
				((nd.Arg0 != railIRNoVal && int(nd.Arg0) < n && e.fused[nd.Arg0]) ||
					(nd.Arg1 != railIRNoVal && int(nd.Arg1) < n && e.fused[nd.Arg1]))
			if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg {
				switch nd.Op {
				case irSelect:
					if prevEmit == nd.Arg2 && e.useCount[prevEmit] == 1 {
						pn := &e.ir.Nodes[prevEmit]
						if pn.Op.IsCompare() || irIsV128CondOp(pn) ||
							(pn.Op == irI32And &&
								!(pn.Arg0 != railIRNoVal && int(pn.Arg0) < n && e.fused[pn.Arg0]) &&
								!(pn.Arg1 != railIRNoVal && int(pn.Arg1) < n && e.fused[pn.Arg1])) {
							e.fused[prevEmit] = true
						}
					}
				case irGCV6StructSet:
					if prevEmit == nd.Arg0 && nd.Imm32 == 0 && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irGCV6ElemAddr {
						pn := &e.ir.Nodes[prevEmit]
						sub := nd.Sub &^ irMemFlagMask
						nSpill := 0
						if e.ir.Nodes[pn.Arg0].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[pn.Arg1].PhysReg == t2.RegNone {
							nSpill++
						}
						if sub != irMemF32 && sub != irMemF64 && e.ir.Nodes[nd.Arg1].PhysReg == t2.RegNone && !(e.ir.Nodes[nd.Arg1].Op.IsConst() && e.ir.Nodes[nd.Arg1].Imm64 == 0) {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irF32Neg, irF64Neg:
					wantMul := irF32Mul
					if nd.Op == irF64Neg {
						wantMul = irF64Mul
					}
					if prevEmit == nd.Arg0 && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == wantMul {
						mn := &e.ir.Nodes[prevEmit]
						if (mn.Arg0 == railIRNoVal || !e.fused[mn.Arg0]) && (mn.Arg1 == railIRNoVal || !e.fused[mn.Arg1]) {
							e.fused[prevEmit] = true
						}
					}
				case irF32Mul, irF64Mul:
					wantNeg := irF32Neg
					if nd.Op == irF64Mul {
						wantNeg = irF64Neg
					}
					if (prevEmit == nd.Arg0 || prevEmit == nd.Arg1) && e.useCount[prevEmit] == 1 &&
						e.ir.Nodes[prevEmit].Op == wantNeg && e.ir.Nodes[prevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevEmit].Arg0] {
						e.fused[prevEmit] = true
					}
				case irI32Add, irI32And, irI32Or, irI32Xor:
					if nd.Op == irI32Add && nd.NeedOF() {
						break
					}
					if (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && isConstShift(prevEmit, false) {
						e.fused[prevEmit] = true
					} else if nd.Op == irI32And && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) &&
						e.ir.Nodes[prevEmit].Op == irI64ShrU && isConstShift(prevEmit, true) {
						other := nd.Arg0
						if prevEmit == nd.Arg0 {
							other = nd.Arg1
						}
						if other != railIRNoVal && int(other) < n && e.ir.Nodes[other].Op == irConstI32 {
							mask := uint64(uint32(e.ir.Nodes[other].Imm64))
							if mask != 0 && (mask&(mask+1)) == 0 {
								amt := uint8(e.ir.Nodes[e.ir.Nodes[prevEmit].Arg1].Imm64 & 63)
								width := uint8(bits.OnesCount64(mask))
								if amt+width <= 64 {
									e.fused[prevEmit] = true
								}
							}
						}
					} else if nd.Op == irI32And && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) &&
						e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI32WrapI64 {
						e.fused[prevEmit] = true
						other := nd.Arg0
						if prevEmit == nd.Arg0 {
							other = nd.Arg1
						}
						if other != railIRNoVal && int(other) < n && e.ir.Nodes[other].Op == irConstI32 {
							mask := uint64(uint32(e.ir.Nodes[other].Imm64))
							if mask != 0 && (mask&(mask+1)) == 0 {
								wsrc := e.ir.Nodes[prevEmit].Arg0
								if wsrc == prevPrevEmit && wsrc != railIRNoVal && !e.fused[wsrc] &&
									e.useCount[wsrc] == 1 && e.ir.Nodes[wsrc].Op == irI64ShrU && isConstShift(wsrc, true) {
									amt := uint8(e.ir.Nodes[e.ir.Nodes[wsrc].Arg1].Imm64 & 63)
									width := uint8(bits.OnesCount64(mask))
									if amt+width <= 64 {
										e.fused[wsrc] = true
									}
								}
							}
						}
					} else if (nd.Op == irI32Or || nd.Op == irI32And) &&
						nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && nd.Arg0 != nd.Arg1 &&
						!e.fused[nd.Arg0] && !e.fused[nd.Arg1] &&
						e.useCount[nd.Arg0] == 1 && e.useCount[nd.Arg1] == 1 &&
						e.ir.Nodes[nd.Arg0].Block == bid && e.ir.Nodes[nd.Arg1].Block == bid &&
						isIntCmpOp(e.ir.Nodes[nd.Arg0].Op) && isIntCmpOp(e.ir.Nodes[nd.Arg1].Op) &&
						(e.ir.Nodes[nd.Arg0].Arg0 == railIRNoVal || !e.fused[e.ir.Nodes[nd.Arg0].Arg0]) &&
						(e.ir.Nodes[nd.Arg0].Arg1 == railIRNoVal || !e.fused[e.ir.Nodes[nd.Arg0].Arg1]) &&
						(e.ir.Nodes[nd.Arg1].Arg0 == railIRNoVal || !e.fused[e.ir.Nodes[nd.Arg1].Arg0]) &&
						(e.ir.Nodes[nd.Arg1].Arg1 == railIRNoVal || !e.fused[e.ir.Nodes[nd.Arg1].Arg1]) {
						canFusePair := prevPrevEmit != railIRNoVal &&
							((nd.Arg0 == prevPrevEmit && nd.Arg1 == prevEmit) || (nd.Arg0 == prevEmit && nd.Arg1 == prevPrevEmit))
						if !canFusePair {
							// Allow up to 8 intervening pure ALU instructions between the two
							// compares as long as none overwrite the operands of either compare.
							cmpSafe := func(cmpID, otherCmp uint16) bool {
								cn := &e.ir.Nodes[cmpID]
								var wantGP t2.RegMask
								for _, arg := range [2]uint16{cn.Arg0, cn.Arg1} {
									if arg == railIRNoVal || e.ir.Nodes[arg].Op.IsConst() {
										continue
									}
									an := &e.ir.Nodes[arg]
									if an.PhysReg == t2.RegNone || an.Typ.IsFPBank() {
										return false
									}
									wantGP = wantGP.Add(an.PhysReg)
								}
								found := false
								liveSeen := 0
								for back := 1; bi-back >= 0 && liveSeen < 8; back++ {
									midID := b.Nodes[bi-back]
									if midID == cmpID {
										found = true
										break
									}
									if midID == otherCmp {
										continue
									}
									mn := &e.ir.Nodes[midID]
									if mn.Dead || e.fused[midID] || mn.Op.IsConst() || mn.Remat || mn.Op == irNop {
										continue
									}
									liveSeen++
									if mn.Op == irCall || mn.Op == irCallIndirect || mn.Op == irTailCall ||
										mn.Op == irMemCopy || mn.Op == irMemFill || mn.Op == irMemGrow ||
										mn.Op == irGCV6StructAlloc || mn.Op == irGCV6ArrayAlloc {
										return false
									}
									if mn.PhysReg != t2.RegNone && !mn.Typ.IsFPBank() && wantGP.Has(mn.PhysReg) {
										return false
									}
								}
								return found
							}
							canFusePair = cmpSafe(nd.Arg0, nd.Arg1) && cmpSafe(nd.Arg1, nd.Arg0)
						}
						if canFusePair {
							e.fused[nd.Arg0] = true
							e.fused[nd.Arg1] = true
						}
					} else if nd.Op == irI32Add && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI32Mul {
						pn := &e.ir.Nodes[prevEmit]
						// Keep x*7 un-fused so irI32Mul emits 2-cycle (x<<3)-x instead of 4-cycle MADD.
						// Multipliers of the form (3|5|9)<<k ARE fused because tryEmitFusedALU
						// lowers add(base, x*((3|5|9)<<k)) into 2-cycle shifted-ADD+ADD!
						smallConstMul := false
						if pn.Arg1 != railIRNoVal && e.ir.Nodes[pn.Arg1].Op == irConstI32 && uint32(e.ir.Nodes[pn.Arg1].Imm64) == 7 {
							smallConstMul = true
						}
						if !smallConstMul {
							other := nd.Arg0
							if prevEmit == nd.Arg0 {
								other = nd.Arg1
							}
							nSpill := 0
							if e.ir.Nodes[pn.Arg0].PhysReg == t2.RegNone {
								nSpill++
							}
							if e.ir.Nodes[pn.Arg1].PhysReg == t2.RegNone {
								nSpill++
							}
							if e.ir.Nodes[other].PhysReg == t2.RegNone {
								nSpill++
							}
							if nSpill <= 2 {
								e.fused[prevEmit] = true
							}
						}
					}
				case irI64Eq, irI64Ne, irI64LtS, irI64LeS, irI64GtS, irI64GeS, irI64LtU, irI64LeU, irI64GtU, irI64GeU:
					if prevEmit == nd.Arg1 && int(prevEmit) < len(e.fused) && int(prevEmit) < len(e.useCount) &&
						e.useCount[prevEmit] == 1 && (e.ir.Nodes[prevEmit].Op == irI64ExtendI32S || e.ir.Nodes[prevEmit].Op == irI64ExtendI32U) &&
						e.ir.Nodes[prevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevEmit].Arg0] {
						e.fused[prevEmit] = true
					}
				case irI64Add, irI64And, irI64Or, irI64Xor:
					if nd.Op == irI64Add && nd.NeedOF() {
						break
					}
					if (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && isConstShift(prevEmit, true) {
						e.fused[prevEmit] = true
					} else if nd.Op == irI64Add && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI64ExtendI32U &&
						prevPrevEmit != railIRNoVal && e.ir.Nodes[prevEmit].Arg0 == prevPrevEmit && !e.fused[prevPrevEmit] && e.useCount[prevPrevEmit] == 1 &&
						e.ir.Nodes[prevPrevEmit].Op.IsCompare() && (!e.ir.Nodes[prevPrevEmit].Op.IsFloatCompare() || e.ir.Nodes[prevPrevEmit].Op.IsOrderedFloatCompare()) &&
						(e.ir.Nodes[prevPrevEmit].Arg0 == railIRNoVal || !e.fused[e.ir.Nodes[prevPrevEmit].Arg0]) &&
						(e.ir.Nodes[prevPrevEmit].Arg1 == railIRNoVal || !e.fused[e.ir.Nodes[prevPrevEmit].Arg1]) {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					} else if nd.Op == irI64Add && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && e.useCount[prevEmit] == 1 &&
						(e.ir.Nodes[prevEmit].Op == irI64ExtendI32U || e.ir.Nodes[prevEmit].Op == irI64ExtendI32S) &&
						e.ir.Nodes[prevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevEmit].Arg0] {
						e.fused[prevEmit] = true
					} else if nd.Op == irI64Add && (prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI64Mul {
						pn := &e.ir.Nodes[prevEmit]
						m0, m1 := pn.Arg0, pn.Arg1
						if e.fused[m0] {
							m0 = e.ir.Nodes[m0].Arg0
						}
						if e.fused[m1] {
							m1 = e.ir.Nodes[m1].Arg0
						}
						other := nd.Arg0
						if prevEmit == nd.Arg0 {
							other = nd.Arg1
						}
						nSpill := 0
						if e.ir.Nodes[m0].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[m1].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[other].PhysReg == t2.RegNone {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irI32Sub:
					if nd.NeedOF() {
						break
					}
					if prevEmit == nd.Arg1 && isConstShift(prevEmit, false) {
						e.fused[prevEmit] = true
					} else if prevEmit == nd.Arg0 && prevPrevEmit == nd.Arg1 &&
						!e.fused[prevEmit] && !e.fused[prevPrevEmit] &&
						e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 &&
						e.ir.Nodes[prevEmit].Op == irI32Xor && e.ir.Nodes[prevPrevEmit].Op == irI32ShrS &&
						e.ir.Nodes[prevPrevEmit].Arg1 != railIRNoVal && e.ir.Nodes[e.ir.Nodes[prevPrevEmit].Arg1].Op == irConstI32 &&
						(e.ir.Nodes[e.ir.Nodes[prevPrevEmit].Arg1].Imm64&31) == 31 &&
						((e.ir.Nodes[prevEmit].Arg0 == e.ir.Nodes[prevPrevEmit].Arg0 && e.ir.Nodes[prevEmit].Arg1 == prevPrevEmit) ||
							(e.ir.Nodes[prevEmit].Arg1 == e.ir.Nodes[prevPrevEmit].Arg0 && e.ir.Nodes[prevEmit].Arg0 == prevPrevEmit)) &&
						e.ir.Nodes[prevPrevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevPrevEmit].Arg0] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					} else if prevEmit == nd.Arg1 && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI32Mul {
						pn := &e.ir.Nodes[prevEmit]
						nSpill := 0
						if e.ir.Nodes[pn.Arg0].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[pn.Arg1].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[nd.Arg0].PhysReg == t2.RegNone {
							nSpill++
						}
						if nSpill <= 2 {
							e.fused[prevEmit] = true
						}
					}
				case irI64Sub:
					if nd.NeedOF() {
						break
					}
					if prevEmit == nd.Arg1 && isConstShift(prevEmit, true) {
						e.fused[prevEmit] = true
					} else if prevEmit == nd.Arg1 && e.useCount[prevEmit] == 1 &&
						(e.ir.Nodes[prevEmit].Op == irI64ExtendI32U || e.ir.Nodes[prevEmit].Op == irI64ExtendI32S) &&
						e.ir.Nodes[prevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevEmit].Arg0] {
						e.fused[prevEmit] = true
					} else if prevEmit == nd.Arg0 && prevPrevEmit == nd.Arg1 &&
						!e.fused[prevEmit] && !e.fused[prevPrevEmit] &&
						e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 &&
						e.ir.Nodes[prevEmit].Op == irI64Xor && e.ir.Nodes[prevPrevEmit].Op == irI64ShrS &&
						e.ir.Nodes[prevPrevEmit].Arg1 != railIRNoVal && e.ir.Nodes[e.ir.Nodes[prevPrevEmit].Arg1].Op == irConstI64 &&
						(e.ir.Nodes[e.ir.Nodes[prevPrevEmit].Arg1].Imm64&63) == 63 &&
						((e.ir.Nodes[prevEmit].Arg0 == e.ir.Nodes[prevPrevEmit].Arg0 && e.ir.Nodes[prevEmit].Arg1 == prevPrevEmit) ||
							(e.ir.Nodes[prevEmit].Arg1 == e.ir.Nodes[prevPrevEmit].Arg0 && e.ir.Nodes[prevEmit].Arg0 == prevPrevEmit)) &&
						e.ir.Nodes[prevPrevEmit].Arg0 != railIRNoVal && !e.fused[e.ir.Nodes[prevPrevEmit].Arg0] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					} else if prevEmit == nd.Arg1 && e.useCount[prevEmit] == 1 && e.ir.Nodes[prevEmit].Op == irI64Mul &&
						!e.fused[e.ir.Nodes[prevEmit].Arg0] && !e.fused[e.ir.Nodes[prevEmit].Arg1] {
						pn := &e.ir.Nodes[prevEmit]
						nSpill := 0
						if e.ir.Nodes[pn.Arg0].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[pn.Arg1].PhysReg == t2.RegNone {
							nSpill++
						}
						if e.ir.Nodes[nd.Arg0].PhysReg == t2.RegNone {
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
		if b.Term == irTermBranch && b.TermCond != railIRNoVal && !e.fused[b.TermCond] {
			cnd := &e.ir.Nodes[b.TermCond]
			if (cnd.Op == irI32Or || cnd.Op == irI32And) && cnd.Block == bid && e.useCount[b.TermCond] == 1 &&
				prevEmit == b.TermCond && cnd.Arg0 != railIRNoVal && cnd.Arg1 != railIRNoVal &&
				e.fused[cnd.Arg0] && e.fused[cnd.Arg1] &&
				isIntCmpOp(e.ir.Nodes[cnd.Arg0].Op) && isIntCmpOp(e.ir.Nodes[cnd.Arg1].Op) {
				e.fused[b.TermCond] = true
			} else if (cnd.Op.IsCompare() || cnd.Op == irI32And || irIsV128CondOp(cnd)) && cnd.Block == bid && e.useCount[b.TermCond] == 1 {
				arg1FusedSXTW := cnd.Op >= irI64Eq && cnd.Op <= irI64GeU &&
					cnd.Arg1 != railIRNoVal && int(cnd.Arg1) < len(e.fused) && e.fused[cnd.Arg1] &&
					e.ir.Nodes[cnd.Arg1].Op == irI64ExtendI32S
				hasFusedOp := (cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0]) ||
					(cnd.Arg1 != railIRNoVal && int(cnd.Arg1) < len(e.fused) && e.fused[cnd.Arg1] && !arg1FusedSXTW)
				if !hasFusedOp {
					if prevEmit == b.TermCond {
						e.fused[b.TermCond] = true
					} else {
						// Non-adjacent compare->branch fusion: safe if no intervening op
						// calls or overwrites cnd.arg0/cnd.arg1's physical reg or spill slot.
						cndIdx := -1
						for idx := len(b.Nodes) - 1; idx >= 0; idx-- {
							if b.Nodes[idx] == b.TermCond {
								cndIdx = idx
								break
							}
						}
						if cndIdx >= 0 {
							clobbersArg := func(mid uint16, m *irNode, av uint16) bool {
								if av == railIRNoVal || e.ir.Nodes[av].Op.IsConst() {
									return false
								}
								an := &e.ir.Nodes[av]
								if m.Op == irCall || m.Op == irCallIndirect || m.Op == irGCV6StructAlloc || m.Op == irGCV6ArrayAlloc {
									return true
								}
								if !m.Op.HasResult() {
									return false
								}
								if an.PhysReg != t2.RegNone {
									return m.PhysReg == an.PhysReg && irIsFPBank(m.Typ) == irIsFPBank(an.Typ)
								}
								ahA := e.ir.AltHomeOf(av)
								if ahA.Kind != irAltNone {
									if m.PhysReg != t2.RegNone && m.PhysReg == ahA.Reg {
										return true
									}
									return m.PhysReg == t2.RegNone && e.ir.AltHomeOf(mid) == ahA
								}
								return an.HomeSlot >= 0 && m.HomeSlot == an.HomeSlot && irIsFPBank(m.Typ) == irIsFPBank(an.Typ)
							}
							safe := true
							for idx := cndIdx + 1; idx < len(b.Nodes); idx++ {
								mid := b.Nodes[idx]
								mn := &e.ir.Nodes[mid]
								if mn.Dead || (mn.Op.IsConst() && mn.Remat) || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[mid] {
									continue
								}
								if clobbersArg(mid, mn, cnd.Arg0) || (cnd.Op != irI32Eqz && cnd.Op != irI64Eqz && !irIsV128CondOp(cnd) && clobbersArg(mid, mn, cnd.Arg1)) {
									safe = false
									break
								}
							}
							if safe {
								e.fused[b.TermCond] = true
							}
						}
					}
					// Fuse single-use bit-test masks into fused branch -> single TBZ/TBNZ:
					//   irI32Eqz(irI32And(x, 1<<k))
					//   irI64Eqz(irI64And(x, 1<<k))
					//   irI32Eqz(irI32WrapI64(irI64And(x, 1<<k)))  (k < 32)
					// Keep conservative node cap (<800) so 14-bit ±32KB TBZ/TBNZ never overflows into errRailIRFallback.
					if e.fused[b.TermCond] && (cnd.Op == irI32Eqz || cnd.Op == irI64Eqz) && len(e.ir.Nodes) < 800 &&
						cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < n && !e.fused[cnd.Arg0] && e.useCount[cnd.Arg0] == 1 {
						checkSrcLive := func(srcID, andID uint16) bool {
							andIdx := -1
							for idx := len(b.Nodes) - 1; idx >= 0; idx-- {
								if b.Nodes[idx] == andID {
									andIdx = idx
									break
								}
							}
							if andIdx < 0 {
								return false
							}
							srcN := &e.ir.Nodes[srcID]
							if srcN.PhysReg == t2.RegNone || srcN.Remat || irIsFPBank(srcN.Typ) {
								return false
							}
							for idx := andIdx + 1; idx < len(b.Nodes); idx++ {
								mid := b.Nodes[idx]
								mn := &e.ir.Nodes[mid]
								if mn.Dead || (mn.Op.IsConst() && mn.Remat) || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[mid] {
									continue
								}
								if mn.Op == irCall || mn.Op == irCallIndirect || mn.Op == irGCV6StructAlloc || mn.Op == irGCV6ArrayAlloc {
									return false
								}
								if mn.Op.HasResult() && mn.PhysReg == srcN.PhysReg && !irIsFPBank(mn.Typ) {
									return false
								}
							}
							return true
						}
						candID := cnd.Arg0
						candN := &e.ir.Nodes[candID]
						if cnd.Op == irI32Eqz && !candN.Dead && candN.Op == irI32And && candN.Block == bid &&
							(candN.Arg0 == railIRNoVal || !e.fused[candN.Arg0]) &&
							(candN.Arg1 == railIRNoVal || !e.fused[candN.Arg1]) {
							var srcID uint16
							var mask uint32
							if e.ir.Nodes[candN.Arg1].Op == irConstI32 && !e.ir.Nodes[candN.Arg0].Op.IsConst() {
								srcID, mask = candN.Arg0, uint32(e.ir.Nodes[candN.Arg1].Imm64)
							} else if e.ir.Nodes[candN.Arg0].Op == irConstI32 && !e.ir.Nodes[candN.Arg1].Op.IsConst() {
								srcID, mask = candN.Arg1, uint32(e.ir.Nodes[candN.Arg0].Imm64)
							}
							if mask != 0 && (mask&(mask-1)) == 0 && checkSrcLive(srcID, candID) {
								e.fused[candID] = true
							}
						} else if cnd.Op == irI64Eqz && !candN.Dead && candN.Op == irI64And && candN.Block == bid &&
							(candN.Arg0 == railIRNoVal || !e.fused[candN.Arg0]) &&
							(candN.Arg1 == railIRNoVal || !e.fused[candN.Arg1]) {
							var srcID uint16
							var mask uint64
							if e.ir.Nodes[candN.Arg1].Op == irConstI64 && !e.ir.Nodes[candN.Arg0].Op.IsConst() {
								srcID, mask = candN.Arg0, e.ir.Nodes[candN.Arg1].Imm64
							} else if e.ir.Nodes[candN.Arg0].Op == irConstI64 && !e.ir.Nodes[candN.Arg1].Op.IsConst() {
								srcID, mask = candN.Arg1, e.ir.Nodes[candN.Arg0].Imm64
							}
							if mask != 0 && (mask&(mask-1)) == 0 && checkSrcLive(srcID, candID) {
								e.fused[candID] = true
							}
						} else if cnd.Op == irI32Eqz && !candN.Dead && candN.Op == irI32WrapI64 && candN.Block == bid &&
							candN.Arg0 != railIRNoVal && int(candN.Arg0) < n && !e.fused[candN.Arg0] && e.useCount[candN.Arg0] == 1 {
							andID := candN.Arg0
							andN := &e.ir.Nodes[andID]
							if !andN.Dead && andN.Op == irI64And && andN.Block == bid &&
								(andN.Arg0 == railIRNoVal || !e.fused[andN.Arg0]) &&
								(andN.Arg1 == railIRNoVal || !e.fused[andN.Arg1]) {
								var srcID uint16
								var mask uint64
								if e.ir.Nodes[andN.Arg1].Op == irConstI64 && !e.ir.Nodes[andN.Arg0].Op.IsConst() {
									srcID, mask = andN.Arg0, e.ir.Nodes[andN.Arg1].Imm64
								} else if e.ir.Nodes[andN.Arg0].Op == irConstI64 && !e.ir.Nodes[andN.Arg1].Op.IsConst() {
									srcID, mask = andN.Arg1, e.ir.Nodes[andN.Arg0].Imm64
								}
								if mask != 0 && mask <= 0xFFFFFFFF && (mask&(mask-1)) == 0 && checkSrcLive(srcID, andID) {
									e.fused[candID] = true
									e.fused[andID] = true
								}
							}
						}
					}
				}
			} else if cnd.Op == irI32WrapI64 && cnd.Block == bid && e.useCount[b.TermCond] == 1 &&
				len(e.ir.Nodes) < 800 && cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < n &&
				!e.fused[cnd.Arg0] && e.useCount[cnd.Arg0] == 1 {
				// Fuse irI32WrapI64(irI64And(x, 1<<k)) (k < 32) directly into branch -> single TBZ/TBNZ.
				andID := cnd.Arg0
				andN := &e.ir.Nodes[andID]
				if !andN.Dead && andN.Op == irI64And && andN.Block == bid &&
					(andN.Arg0 == railIRNoVal || !e.fused[andN.Arg0]) &&
					(andN.Arg1 == railIRNoVal || !e.fused[andN.Arg1]) {
					var srcID uint16
					var mask uint64
					if e.ir.Nodes[andN.Arg1].Op == irConstI64 && !e.ir.Nodes[andN.Arg0].Op.IsConst() {
						srcID, mask = andN.Arg0, e.ir.Nodes[andN.Arg1].Imm64
					} else if e.ir.Nodes[andN.Arg0].Op == irConstI64 && !e.ir.Nodes[andN.Arg1].Op.IsConst() {
						srcID, mask = andN.Arg1, e.ir.Nodes[andN.Arg0].Imm64
					}
					if mask != 0 && mask <= 0xFFFFFFFF && (mask&(mask-1)) == 0 {
						andIdx := -1
						for idx := len(b.Nodes) - 1; idx >= 0; idx-- {
							if b.Nodes[idx] == andID {
								andIdx = idx
								break
							}
						}
						if andIdx >= 0 {
							srcN := &e.ir.Nodes[srcID]
							okSrc := srcN.PhysReg != t2.RegNone && !srcN.Remat && !irIsFPBank(srcN.Typ)
							for idx := andIdx + 1; okSrc && idx < len(b.Nodes); idx++ {
								mid := b.Nodes[idx]
								mn := &e.ir.Nodes[mid]
								if mn.Dead || (mn.Op.IsConst() && mn.Remat) || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[mid] {
									continue
								}
								if mn.Op == irCall || mn.Op == irCallIndirect || mn.Op == irGCV6StructAlloc || mn.Op == irGCV6ArrayAlloc {
									okSrc = false
									break
								}
								if mn.Op.HasResult() && mn.PhysReg == srcN.PhysReg && !irIsFPBank(mn.Typ) {
									okSrc = false
									break
								}
							}
							if okSrc {
								e.fused[b.TermCond] = true
								e.fused[andID] = true
							}
						}
					}
				}
			}
		}
		if b.Term == irTermBranch && b.TermCond != railIRNoVal &&
			int(b.TermCond) < len(e.fused) && e.fused[b.TermCond] {
			cnd := &e.ir.Nodes[b.TermCond]
			if cnd.Op >= irI64Eq && cnd.Op <= irI64GeU && cnd.Arg1 != railIRNoVal &&
				int(cnd.Arg1) < len(e.fused) && int(cnd.Arg1) < len(e.useCount) &&
				!e.fused[cnd.Arg1] && e.useCount[cnd.Arg1] == 1 && prevEmit == cnd.Arg1 &&
				e.ir.Nodes[cnd.Arg1].Op == irI64ExtendI32S && e.ir.Nodes[cnd.Arg1].Arg0 != railIRNoVal {
				e.fused[cnd.Arg1] = true
			}
		}
		// Flag-only compare elision: if a non-fused compare in this block is used
		// exclusively as the condition (arg2) of one or more irSelects in the same
		// block, and all intervening emitted nodes preserve NZCV flags without
		// starting a new compare/select condition, skip materializing CSET.
		for idx, nid := range b.Nodes {
			nd := &e.ir.Nodes[nid]
			isAnd := nd.Op == irI32And &&
				!(nd.Arg0 != railIRNoVal && int(nd.Arg0) < n && e.fused[nd.Arg0]) &&
				!(nd.Arg1 != railIRNoVal && int(nd.Arg1) < n && e.fused[nd.Arg1])
			if nd.Dead || e.fused[nid] || (!nd.Op.IsCompare() && !isAnd) || e.useCount[nid] == 0 {
				continue
			}
			usesFound := 0
			ok := true
			firstNext := true
			for j := idx + 1; j < len(b.Nodes); j++ {
				mid := b.Nodes[j]
				mn := &e.ir.Nodes[mid]
				if mn.Dead || (mn.Op.IsConst() && mn.Remat) || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[mid] {
					continue
				}
				if firstNext && nd.Op.IsCompare() && mn.Op == irI32Eqz && mn.Arg0 == nid {
					usesFound++
					if usesFound != int(e.useCount[nid]) {
						ok = false
					}
					break
				}
				firstNext = false
				if mn.Op == irSelect {
					if (mn.Arg2 == nid || (mn.Arg2 != railIRNoVal && int(mn.Arg2) < n && e.fused[mn.Arg2] &&
						e.ir.Nodes[mn.Arg2].Op == irI32Eqz && e.ir.Nodes[mn.Arg2].Arg0 == nid)) &&
						mn.Arg0 != nid && mn.Arg1 != nid {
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
					op := e.ir.Nodes[v].Op
					return op.IsCompare() || op == irI32And || op == irI32Or || op == irI32Eqz || op == irI64Eqz
				}
				fusedCmp := mn.Op != irSelect && (fusedCmpArg(mn.Arg0) || fusedCmpArg(mn.Arg1) || fusedCmpArg(mn.Arg2) ||
					((mn.Op == irI32Sub || mn.Op == irI64Sub) &&
						mn.Arg0 != railIRNoVal && mn.Arg1 != railIRNoVal &&
						int(mn.Arg0) < n && int(mn.Arg1) < n &&
						e.fused[mn.Arg0] && e.fused[mn.Arg1]))
				aluSetsFlags := (mn.Op == irI32Add || mn.Op == irI64Add || mn.Op == irI32Sub || mn.Op == irI64Sub) && mn.NeedOF()
				if mn.Op.IsCompare() || fusedCmp || aluSetsFlags || !irOpPreservesFlags(mn.Op, e.f.guardMode) ||
					(mn.Op == irGCV6StructSet && mn.Sub&irMemRefBarrierFlag != 0) {
					ok = false
					break
				}
			}
			if ok && usesFound < int(e.useCount[nid]) && b.Term == irTermBranch && b.TermCond != railIRNoVal {
				tc := b.TermCond
				if tc == nid {
					usesFound++
				} else if int(tc) < len(e.fused) && e.fused[tc] {
					if e.ir.Nodes[tc].Op == irI32Eqz {
						if e.ir.Nodes[tc].Arg0 == nid {
							usesFound++
						} else if e.ir.Nodes[tc].Arg0 != railIRNoVal && int(e.ir.Nodes[tc].Arg0) < len(e.fused) && e.fused[e.ir.Nodes[tc].Arg0] {
							tc = e.ir.Nodes[tc].Arg0
						}
					}
					if sn := &e.ir.Nodes[tc]; sn.Op == irSelect && sn.Arg2 == nid && sn.Arg0 != nid && sn.Arg1 != nid &&
						!(sn.Arg0 != railIRNoVal && int(sn.Arg0) < len(e.fused) && e.fused[sn.Arg0]) {
						usesFound++
					} else if (sn.Op == irI32And || sn.Op == irI32Or) &&
						sn.Arg0 != railIRNoVal && sn.Arg1 != railIRNoVal &&
						int(sn.Arg0) < len(e.fused) && int(sn.Arg1) < len(e.fused) &&
						e.fused[sn.Arg0] && e.fused[sn.Arg1] {
						isZeroTestOfNid := func(argID uint16) bool {
							an := &e.ir.Nodes[argID]
							if an.Op == irI32Eqz && an.Arg0 == nid {
								return true
							}
							if (an.Op == irI32Eq || an.Op == irI32Ne) && an.Arg0 == nid &&
								an.Arg1 != railIRNoVal && e.ir.Nodes[an.Arg1].Op == irConstI32 && e.ir.Nodes[an.Arg1].Imm64 == 0 {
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
							an := &e.ir.Nodes[argID]
							return an.Arg0 != nid && an.Arg1 != nid && an.Arg2 != nid
						}
						if isZeroTestOfNid(sn.Arg0) && otherNotUsesNid(sn.Arg1) {
							usesFound++
						} else if isZeroTestOfNid(sn.Arg1) && otherNotUsesNid(sn.Arg0) {
							a0n := &e.ir.Nodes[sn.Arg0]
							a0HasFused := (a0n.Arg0 != railIRNoVal && int(a0n.Arg0) < len(e.fused) && e.fused[a0n.Arg0]) ||
								(a0n.Arg1 != railIRNoVal && int(a0n.Arg1) < len(e.fused) && e.fused[a0n.Arg1])
							if !a0HasFused && a0n.Op != irI32And && a0n.Op != irI32Or {
								usesFound++
							}
						}
					}
				}
			}
			if ok && usesFound == int(e.useCount[nid]) {
				if e.flagsOnly == nil {
					e.flagsOnly = irArenaMake[bool](e.ir.TmpSlab, n)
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
	switch sn.Op {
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
	if !e.flagsBoolValid || e.curEmitNode == railIRNoVal || (nd.Op != irI32Add && nd.Op != irI64Add) {
		return false
	}
	is64 := nd.Op == irI64Add
	addID := e.curEmitNode
	b := &e.ir.Blocks[nd.Block]
	if b.Term != irTermBranch || b.TermCond == railIRNoVal || !e.fused[b.TermCond] {
		return false
	}
	tc := &e.ir.Nodes[b.TermCond]
	if tc.Dead {
		return false
	}
	// Require addID to be the last emitted non-fused node in b.nodes so nothing
	// clobbers NZCV flags between ADD and emitBlockTerminator.
	for i := len(b.Nodes) - 1; i >= 0; i-- {
		nid := b.Nodes[i]
		if nid == addID {
			break
		}
		mn := &e.ir.Nodes[nid]
		if mn.Dead || (mn.Op.IsConst() && mn.Remat) || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[nid] {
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
	if tc.Op == irI32Eqz && tc.Arg0 != railIRNoVal && int(tc.Arg0) < len(e.fused) && e.fused[tc.Arg0] && e.ir.Nodes[tc.Arg0].Op == irSelect {
		selNode = &e.ir.Nodes[tc.Arg0]
		inverted = true
	}
	if !is64 && selNode.Op == irSelect && selNode.Arg0 == addID && selNode.Arg1 != railIRNoVal && e.ir.Nodes[selNode.Arg1].Op == irConstI32 && selNode.Arg2 == e.flagsBoolNode {
		c2ID = selNode.Arg2
		targetC = 0
		nzcv = 0
		if e.ir.Nodes[selNode.Arg1].Imm64 == 0 {
			nzcv = 4
		}
		resCC = a64.CondNE
		if inverted {
			resCC = a64.CondEQ
		}
	} else if tc.Op == irI32And && tc.Arg0 != railIRNoVal && tc.Arg1 != railIRNoVal {
		var cmpNewID uint16
		if tc.Arg0 == e.flagsBoolNode {
			c2ID, cmpNewID = tc.Arg0, tc.Arg1
		} else if tc.Arg1 == e.flagsBoolNode {
			c2ID, cmpNewID = tc.Arg1, tc.Arg0
		} else {
			return false
		}
		if !e.fused[cmpNewID] {
			return false
		}
		cn := &e.ir.Nodes[cmpNewID]
		if !is64 {
			if cn.Op == irI32Eqz && cn.Arg0 == addID {
				targetC = 0
			} else if cn.Op == irI32Eq {
				if cn.Arg0 == addID && cn.Arg1 != railIRNoVal && e.ir.Nodes[cn.Arg1].Op == irConstI32 {
					targetC = uint64(uint32(e.ir.Nodes[cn.Arg1].Imm64))
				} else if cn.Arg1 == addID && cn.Arg0 != railIRNoVal && e.ir.Nodes[cn.Arg0].Op == irConstI32 {
					targetC = uint64(uint32(e.ir.Nodes[cn.Arg0].Imm64))
				} else {
					return false
				}
			} else {
				return false
			}
		} else {
			if cn.Op == irI64Eqz && cn.Arg0 == addID {
				targetC = 0
			} else if cn.Op == irI64Eq {
				if cn.Arg0 == addID && cn.Arg1 != railIRNoVal && e.ir.Nodes[cn.Arg1].Op == irConstI64 {
					targetC = e.ir.Nodes[cn.Arg1].Imm64
				} else if cn.Arg1 == addID && cn.Arg0 != railIRNoVal && e.ir.Nodes[cn.Arg0].Op == irConstI64 {
					targetC = e.ir.Nodes[cn.Arg0].Imm64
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
		if deltaID == railIRNoVal || xOldID == railIRNoVal || e.ir.Nodes[xOldID].Op.IsConst() {
			return 0, false
		}
		dn := &e.ir.Nodes[deltaID]
		if dn.Dead || dn.Op != irSelect || machineType(dn.Typ) != wantTyp || dn.Arg2 != c2ID {
			return 0, false
		}
		if dn.Arg0 != railIRNoVal && e.ir.Nodes[dn.Arg0].Op == wantConstOp {
			if is64 {
				return e.ir.Nodes[dn.Arg0].Imm64, true
			}
			return uint64(uint32(e.ir.Nodes[dn.Arg0].Imm64)), true
		}
		return 0, false
	}
	var xOldID, deltaID uint16
	var k uint64
	if kv, ok := matchDelta(nd.Arg1, nd.Arg0); ok {
		xOldID, deltaID, k = nd.Arg0, nd.Arg1, kv
	} else if kv, ok := matchDelta(nd.Arg0, nd.Arg1); ok {
		xOldID, deltaID, k = nd.Arg1, nd.Arg0, kv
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
	e.flagsBoolNode = b.TermCond
	e.flagsBoolCond = resCC
	return true
}

func (e *irEmitter) tryEmitFusedALU(nd *irNode) bool {
	a := e.f.a
	is64 := nd.Typ == t2.MtI64
	w32 := !is64
	comm := nd.Op != irI32Sub && nd.Op != irI64Sub

	if (nd.Op == irI32Or || nd.Op == irI32And) && e.fused[nd.Arg0] && e.fused[nd.Arg1] &&
		e.ir.Nodes[nd.Arg0].Op.IsCompare() && e.ir.Nodes[nd.Arg1].Op.IsCompare() {
		a0, a1 := nd.Arg0, nd.Arg1
		if e.preferSwapCmpForCCMP(a0, a1) {
			a0, a1 = a1, a0
		}
		cc1 := e.emitCompareToFlags(a0)
		var cc a64.Cond
		if nd.Op == irI32Or {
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

	if (nd.Op == irI32Or || nd.Op == irI64Or) && e.fused[nd.Arg0] && e.fused[nd.Arg1] {
		s0, s1 := &e.ir.Nodes[nd.Arg0], &e.ir.Nodes[nd.Arg1]
		var hiID, loID uint16
		var shRight uint8
		if !is64 {
			if s0.Op == irI32Shl && s1.Op == irI32ShrU {
				hiID, loID = s0.Arg0, s1.Arg0
				shRight = uint8(e.ir.Nodes[s1.Arg1].Imm64) & 31
			} else if s1.Op == irI32Shl && s0.Op == irI32ShrU {
				hiID, loID = s1.Arg0, s0.Arg0
				shRight = uint8(e.ir.Nodes[s0.Arg1].Imm64) & 31
			}
		} else {
			if s0.Op == irI64Shl && s1.Op == irI64ShrU {
				hiID, loID = s0.Arg0, s1.Arg0
				shRight = uint8(e.ir.Nodes[s1.Arg1].Imm64) & 63
			} else if s1.Op == irI64Shl && s0.Op == irI64ShrU {
				hiID, loID = s1.Arg0, s0.Arg0
				shRight = uint8(e.ir.Nodes[s0.Arg1].Imm64) & 63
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
	if e.fused[nd.Arg1] {
		shID, otherID = nd.Arg1, nd.Arg0
	} else if comm && e.fused[nd.Arg0] {
		shID, otherID = nd.Arg0, nd.Arg1
	}
	if shID == railIRNoVal {
		return false
	}
	pn := &e.ir.Nodes[shID]
	if pn.Op == irI32Mul || pn.Op == irI64Mul {
		// Load X1 and X17 before X16 so large-delta remat materialization into X17
		// (which uses X16 as scratch) can never clobber an already-loaded operand.
		scratch := [3]Reg{X1, X17, X16}
		si := 0
		loadSafe := func(v uint16) Reg {
			if e.ir.Nodes[v].PhysReg != t2.RegNone {
				return Reg(e.ir.Nodes[v].PhysReg)
			}
			r := scratch[si]
			si++
			if r == X16 {
				e.clobberX16()
			}
			return e.loadGP(v, r)
		}
		m0, m1 := pn.Arg0, pn.Arg1
		f0 := is64 && m0 != railIRNoVal && int(m0) < len(e.fused) && e.fused[m0]
		f1 := is64 && m1 != railIRNoVal && int(m1) < len(e.fused) && e.fused[m1]
		isS32Mul := f0 && e.ir.Nodes[m0].Op == irI64ExtendI32S
		if f0 {
			m0 = e.ir.Nodes[m0].Arg0
		}
		if f1 {
			m1 = e.ir.Nodes[m1].Arg0
		}
		if !f0 && !f1 {
			// Strength-reduce add/sub(other, mul(x, (3|5|9) << k)) into 2-cycle
			// shifted-ADD + shifted-ADD/SUB (no immediate load, no 4-cycle MADD!).
			var xID uint16 = railIRNoVal
			var cVal uint64
			if is64 {
				if e.ir.Nodes[m1].Op == irConstI64 {
					xID, cVal = m0, e.ir.Nodes[m1].Imm64
				} else if e.ir.Nodes[m0].Op == irConstI64 {
					xID, cVal = m1, e.ir.Nodes[m0].Imm64
				}
			} else {
				if e.ir.Nodes[m1].Op == irConstI32 {
					xID, cVal = m0, uint64(uint32(e.ir.Nodes[m1].Imm64))
				} else if e.ir.Nodes[m0].Op == irConstI32 {
					xID, cVal = m1, uint64(uint32(e.ir.Nodes[m0].Imm64))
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
					if nd.Op == irI32Sub || nd.Op == irI64Sub {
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
		if nd.Op == irI32Sub || nd.Op == irI64Sub {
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
	if (pn.Op == irI32Xor || pn.Op == irI64Xor) &&
		(nd.Op == irI32And || nd.Op == irI32Or || nd.Op == irI32Xor ||
			nd.Op == irI64And || nd.Op == irI64Or || nd.Op == irI64Xor) {
		var xID uint16
		if e.ir.Nodes[pn.Arg1].Op.IsConst() {
			xID = pn.Arg0
		} else {
			xID = pn.Arg1
		}
		rOther := e.loadGP(otherID, X1)
		rNotSrc := e.loadGP(xID, X17)
		d := e.destGP(nd, X16)
		if d == X16 {
			e.clobberX16()
		}
		switch nd.Op {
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
	if nd.Op == irI32Add && pn.Op.IsCompare() {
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
	if nd.Op == irI64Add && pn.Op == irI64ExtendI32U && pn.Arg0 != railIRNoVal && e.fused[pn.Arg0] && e.ir.Nodes[pn.Arg0].Op.IsCompare() {
		cc := e.emitCompareToFlags(pn.Arg0)
		rOther := e.loadGP(otherID, X16)
		if rOther == X16 {
			e.clobberX16()
		}
		d := e.destGP(nd, X1)
		a.Csinc(d, rOther, rOther, cc^1, false)
		e.commitGP(nd, d)
		return true
	}
	if (nd.Op == irI64Add || nd.Op == irI64Sub) && (pn.Op == irI64ExtendI32U || pn.Op == irI64ExtendI32S) && pn.Arg0 != railIRNoVal && !e.fused[pn.Arg0] {
		rOther := e.loadGP(otherID, X16)
		if rOther == X16 {
			e.clobberX16()
		}
		rExt := e.loadGP(pn.Arg0, X17)
		if rExt == X17 {
			e.clobberGP(X17)
		}
		d := e.destGP(nd, X1)
		if nd.Op == irI64Add {
			if pn.Op == irI64ExtendI32U {
				a.AddExtUXTW(d, rOther, rExt)
			} else {
				a.AddExtSXTW(d, rOther, rExt)
			}
		} else {
			if pn.Op == irI64ExtendI32U {
				a.SubExtUXTW(d, rOther, rExt)
			} else {
				a.SubExtSXTW(d, rOther, rExt)
			}
		}
		e.commitGP(nd, d)
		return true
	}
	// UBFX bitfield extract or zero-cost wrap elimination through i32.wrap_i64:
	//   ((x64 >> #amt) as i32) & ((1<<w)-1) -> single 64-bit UBFX!
	//   (x64 as i32) & y -> single 32-bit AND (no `mov w, w`).
	if nd.Op == irI32And && pn.Op == irI32WrapI64 {
		oNd := &e.ir.Nodes[otherID]
		if pn.Arg0 != railIRNoVal && int(pn.Arg0) < len(e.fused) && e.fused[pn.Arg0] {
			shNd := &e.ir.Nodes[pn.Arg0]
			if shNd.Op == irI64ShrU && oNd.Op == irConstI32 {
				mask := uint64(uint32(oNd.Imm64))
				if mask != 0 && (mask&(mask+1)) == 0 {
					amt := uint8(e.ir.Nodes[shNd.Arg1].Imm64 & 63)
					width := uint8(bits.OnesCount64(mask))
					if amt+width <= 64 {
						rShiftBase := e.loadGP(shNd.Arg0, X17)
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
		rSrc := e.loadGP(pn.Arg0, X16)
		if rSrc == X16 {
			e.clobberX16()
		}
		d := e.destGP(nd, X16)
		if d == X16 {
			e.clobberX16()
		}
		if oNd.Op == irConstI32 {
			imm := uint32(oNd.Imm64)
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
	if (nd.Op == irI32And || nd.Op == irI64And) && (pn.Op == irI32ShrU || pn.Op == irI64ShrU) {
		oNd := &e.ir.Nodes[otherID]
		if (nd.Op == irI32And && oNd.Op == irConstI32) || (nd.Op == irI64And && oNd.Op == irConstI64) {
			mask := oNd.Imm64
			useW32 := w32 && pn.Op == irI32ShrU
			maxBits := uint8(64)
			if useW32 {
				mask = uint64(uint32(mask))
				maxBits = 32
			} else if w32 {
				mask = uint64(uint32(mask))
			}
			if mask != 0 && (mask&(mask+1)) == 0 {
				_, amt := irShiftKindAndAmt(pn, e.ir.Nodes[pn.Arg1].Imm64, !useW32)
				width := uint8(bits.OnesCount64(mask))
				if amt+width <= maxBits {
					rShiftBase := e.loadGP(pn.Arg0, X17)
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
	rShiftBase := e.loadGP(pn.Arg0, X17)
	kind, amt := irShiftKindAndAmt(pn, e.ir.Nodes[pn.Arg1].Imm64, is64)
	d := e.destGP(nd, X16)
	if d == X16 {
		e.clobberX16()
	}
	switch nd.Op {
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
	nd := &e.ir.Nodes[v]
	var cc a64.Cond
	w32 := true
	switch nd.Op {
	case irI32Eqz:
		cc = a64.CondEQ
		r0 := e.loadGP(nd.Arg0, X1)
		e.f.a.CcmpImm(r0, 0, nzcvForCond(cc, wantTrueIfSkipped), gateCC, true)
		return cc
	case irI64Eqz:
		cc = a64.CondEQ
		r0 := e.loadGP(nd.Arg0, X1)
		e.f.a.CcmpImm(r0, 0, nzcvForCond(cc, wantTrueIfSkipped), gateCC, false)
		return cc
	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge:
		cc = irFloatCond(nd.Op)
		r0 := e.loadFP(nd.Arg0, 1)
		r1 := e.loadFP(nd.Arg1, 15)
		e.f.a.Fccmp(r0, r1, nzcvForCond(cc, wantTrueIfSkipped), gateCC, false)
		return cc
	case irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		cc = irFloatCond(nd.Op)
		r0 := e.loadFP(nd.Arg0, 1)
		r1 := e.loadFP(nd.Arg1, 15)
		e.f.a.Fccmp(r0, r1, nzcvForCond(cc, wantTrueIfSkipped), gateCC, true)
		return cc
	case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		w32 = false
		cc = irIntCond(nd.Op)
	default:
		cc = irIntCond(nd.Op)
	}
	nzcv := nzcvForCond(cc, wantTrueIfSkipped)
	r0 := e.loadGP(nd.Arg0, X1)
	bNd := &e.ir.Nodes[nd.Arg1]
	if bNd.Op.IsConst() {
		if w32 {
			imm := uint32(bNd.Imm64)
			if imm <= 31 {
				e.f.a.CcmpImm(r0, uint8(imm), nzcv, gateCC, true)
				return cc
			}
			// Transform <u 32 -> <=u 31 and >=u 32 -> >u 31 to fit CCMP's 5-bit immediate.
			if imm == 32 && (nd.Op == irI32LtU || nd.Op == irI32GeU) {
				cc2 := a64.CondLS
				if nd.Op == irI32GeU {
					cc2 = a64.CondHI
				}
				e.f.a.CcmpImm(r0, 31, nzcvForCond(cc2, wantTrueIfSkipped), gateCC, true)
				return cc2
			}
		} else if bNd.Imm64 <= 31 {
			e.f.a.CcmpImm(r0, uint8(bNd.Imm64), nzcv, gateCC, false)
			return cc
		}
	}
	if !w32 && int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg1] && (bNd.Op == irI64ExtendI32S || bNd.Op == irI64ExtendI32U) {
		rSrc := e.loadGP2(bNd.Arg0, r0)
		e.clobberGP(X17)
		if bNd.Op == irI64ExtendI32S {
			e.f.a.Sxtw(X17, rSrc)
		} else {
			e.f.a.MovReg32(X17, rSrc)
		}
		e.f.a.CcmpReg(r0, X17, nzcv, gateCC, false)
		return cc
	}
	r1 := e.loadGP2(nd.Arg1, r0)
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
	a, b := &e.ir.Nodes[aID], &e.ir.Nodes[bID]
	extractLower := func(n *irNode) (uint16, uint32, bool) {
		if n.Arg1 == railIRNoVal || e.ir.Nodes[n.Arg1].Op != irConstI32 {
			return 0, 0, false
		}
		c := uint32(e.ir.Nodes[n.Arg1].Imm64)
		if !isOr {
			switch n.Op {
			case irI32GeU:
				return n.Arg0, c, true
			case irI32GtU:
				if c == 0xFFFFFFFF {
					return 0, 0, false
				}
				return n.Arg0, c + 1, true
			}
		} else {
			switch n.Op {
			case irI32LtU:
				return n.Arg0, c, true
			case irI32LeU:
				if c == 0xFFFFFFFF {
					return 0, 0, false
				}
				return n.Arg0, c + 1, true
			}
		}
		return 0, 0, false
	}
	extractUpper := func(n *irNode) (uint16, uint32, bool) {
		if n.Arg1 == railIRNoVal || e.ir.Nodes[n.Arg1].Op != irConstI32 {
			return 0, 0, false
		}
		c := uint32(e.ir.Nodes[n.Arg1].Imm64)
		if !isOr {
			switch n.Op {
			case irI32LeU:
				return n.Arg0, c, true
			case irI32LtU:
				if c == 0 {
					return 0, 0, false
				}
				return n.Arg0, c - 1, true
			}
		} else {
			switch n.Op {
			case irI32GtU:
				return n.Arg0, c, true
			case irI32GeU:
				if c == 0 {
					return 0, 0, false
				}
				return n.Arg0, c - 1, true
			}
		}
		return 0, 0, false
	}
	// Single-bit power-of-2 dual-compare (32-bit and 64-bit, commutative):
	//   (x == C1) || (x == C2)  <=>  (x & ^diff) == (C1 & ^diff)  when diff = C1^C2 is a power of 2
	//   (x != C1) && (x != C2)  <=>  (x & ^diff) != (C1 & ^diff)
	// Avoids materializing a >31 immediate for CCMP inside hot character/token loops.
	extractEqConst := func(n *irNode) (x uint16, c uint64, is64, ok bool) {
		if n.Arg0 == railIRNoVal || n.Arg1 == railIRNoVal {
			return 0, 0, false, false
		}
		if (isOr && n.Op == irI32Eq) || (!isOr && n.Op == irI32Ne) {
			if e.ir.Nodes[n.Arg1].Op == irConstI32 && !e.ir.Nodes[n.Arg0].Op.IsConst() {
				return n.Arg0, uint64(uint32(e.ir.Nodes[n.Arg1].Imm64)), false, true
			}
			if e.ir.Nodes[n.Arg0].Op == irConstI32 && !e.ir.Nodes[n.Arg1].Op.IsConst() {
				return n.Arg1, uint64(uint32(e.ir.Nodes[n.Arg0].Imm64)), false, true
			}
		} else if (isOr && n.Op == irI64Eq) || (!isOr && n.Op == irI64Ne) {
			if e.ir.Nodes[n.Arg1].Op == irConstI64 && !e.ir.Nodes[n.Arg0].Op.IsConst() {
				return n.Arg0, e.ir.Nodes[n.Arg1].Imm64, true, true
			}
			if e.ir.Nodes[n.Arg0].Op == irConstI64 && !e.ir.Nodes[n.Arg1].Op.IsConst() {
				return n.Arg1, e.ir.Nodes[n.Arg0].Imm64, true, true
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
	a, b := &e.ir.Nodes[aID], &e.ir.Nodes[bID]
	// Normalize signed compare (x op c) or (c op x) -> (x, normOp, c, is64, ok).
	normSignedCmp := func(n *irNode) (x uint16, op irOp, c int64, is64, ok bool) {
		if n.Arg0 == railIRNoVal || n.Arg1 == railIRNoVal {
			return 0, 0, 0, false, false
		}
		switch n.Op {
		case irI32LtS, irI32GtS, irI32LeS, irI32GeS:
			if e.ir.Nodes[n.Arg1].Op == irConstI32 && !e.ir.Nodes[n.Arg0].Op.IsConst() {
				return n.Arg0, n.Op, int64(int32(e.ir.Nodes[n.Arg1].Imm64)), false, true
			}
			if e.ir.Nodes[n.Arg0].Op == irConstI32 && !e.ir.Nodes[n.Arg1].Op.IsConst() {
				return n.Arg1, swapIntCmpOp(n.Op), int64(int32(e.ir.Nodes[n.Arg0].Imm64)), false, true
			}
		case irI64LtS, irI64GtS, irI64LeS, irI64GeS:
			if e.ir.Nodes[n.Arg1].Op == irConstI64 && !e.ir.Nodes[n.Arg0].Op.IsConst() {
				return n.Arg0, n.Op, int64(e.ir.Nodes[n.Arg1].Imm64), true, true
			}
			if e.ir.Nodes[n.Arg0].Op == irConstI64 && !e.ir.Nodes[n.Arg1].Op.IsConst() {
				return n.Arg1, swapIntCmpOp(n.Op), int64(e.ir.Nodes[n.Arg0].Imm64), true, true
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
	if depth <= 0 || v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
		return 0
	}
	nd := &e.ir.Nodes[v]
	switch nd.Op {
	case irConstI32:
		return ^uint32(nd.Imm64)
	case irSelect:
		return e.irKnownZeroBits32Depth(nd.Arg0, depth-1) & e.irKnownZeroBits32Depth(nd.Arg1, depth-1)
	case irCopy:
		return e.irKnownZeroBits32Depth(nd.Arg0, depth-1)
	case irLoad:
		switch nd.Sub &^ irMemFlagMask {
		case irMemI8U:
			return 0xFFFFFF00
		case irMemI16U:
			return 0xFFFF0000
		}
	case irV128Binary:
		switch nd.Imm32 {
		case 100: // i8x16.bitmask (16 bits)
			return 0xFFFF0000
		case 132: // i16x8.bitmask (8 bits)
			return 0xFFFFFF00
		case 164: // i32x4.bitmask (4 bits)
			return 0xFFFFFFF0
		}
	case irV128Unary:
		switch nd.Imm32 {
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
		kz := e.irKnownZeroBits32Depth(nd.Arg0, depth-1) | e.irKnownZeroBits32Depth(nd.Arg1, depth-1)
		return kz
	case irI32Or, irI32Xor:
		return e.irKnownZeroBits32Depth(nd.Arg0, depth-1) & e.irKnownZeroBits32Depth(nd.Arg1, depth-1)
	case irI32Clz, irI32Ctz, irI32Popcnt:
		return 0xFFFFFFC0
	case irI32Bswap:
		return bits.ReverseBytes32(e.irKnownZeroBits32Depth(nd.Arg0, depth-1))
	case irI32ShrU:
		if nd.Arg1 != railIRNoVal && int(nd.Arg1) < len(e.ir.Nodes) && e.ir.Nodes[nd.Arg1].Op == irConstI32 {
			sh := uint32(e.ir.Nodes[nd.Arg1].Imm64) & 31
			if sh > 0 {
				return ^uint32(0) << (32 - sh)
			}
		}
	default:
		if nd.Op.IsCompare() {
			return 0xFFFFFFFE
		}
	}
	return 0
}

// preferSwapCmpForCCMP returns true when swapping leaf compares (a0, a1) in a fused
// CMP+CCMP pair lets a 12-bit constant (> 31, <= 4095) use CMP while a 5-bit constant
// (<= 31) uses CCMP #imm5, eliminating a constant materialization MOV.
func (e *irEmitter) preferSwapCmpForCCMP(a0, a1 uint16) bool {
	if a0 == railIRNoVal || a1 == railIRNoVal || int(a0) >= len(e.ir.Nodes) || int(a1) >= len(e.ir.Nodes) {
		return false
	}
	n0, n1 := &e.ir.Nodes[a0], &e.ir.Nodes[a1]
	// Never swap a compare with a fused child (e.g. irI32Eqz(fused irI32And) -> TST)
	// into the second (CCMP) position, which cannot emit TST.
	if (n0.Arg0 != railIRNoVal && int(n0.Arg0) < len(e.fused) && e.fused[n0.Arg0]) ||
		(n0.Arg1 != railIRNoVal && int(n0.Arg1) < len(e.fused) && e.fused[n0.Arg1]) {
		return false
	}
	if (n1.Arg0 != railIRNoVal && int(n1.Arg0) < len(e.fused) && e.fused[n1.Arg0]) ||
		(n1.Arg1 != railIRNoVal && int(n1.Arg1) < len(e.fused) && e.fused[n1.Arg1]) {
		return true
	}
	// For float compares, prefer a comparison against +/-0.0 first so it uses
	// FCMP #0.0 instead of materializing 0.0 for FCCMP.
	isFloatZeroCmp := func(n *irNode) bool {
		if n.Arg1 == railIRNoVal || int(n.Arg1) >= len(e.ir.Nodes) {
			return false
		}
		bn := &e.ir.Nodes[n.Arg1]
		if n.Op >= irF32Eq && n.Op <= irF32Ge && bn.Op == irConstF32 && (bn.Imm64&0x7FFFFFFF) == 0 {
			return true
		}
		if n.Op >= irF64Eq && n.Op <= irF64Ge && bn.Op == irConstF64 && (bn.Imm64&0x7FFFFFFFFFFFFFFF) == 0 {
			return true
		}
		return false
	}
	if n0.Op >= irF32Eq && n0.Op <= irF64Ge && n1.Op >= irF32Eq && n1.Op <= irF64Ge {
		return isFloatZeroCmp(n1) && !isFloatZeroCmp(n0)
	}
	isSimpleI32Cmp := func(n *irNode) bool {
		return n.Op >= irI32Eq && n.Op <= irI32GeU && n.Arg1 != railIRNoVal && int(n.Arg1) < len(e.ir.Nodes) && e.ir.Nodes[n.Arg1].Op == irConstI32
	}
	if !isSimpleI32Cmp(n0) || !isSimpleI32Cmp(n1) {
		return false
	}
	fitsCCMP := func(n *irNode) bool {
		c := int32(e.ir.Nodes[n.Arg1].Imm64)
		if c >= 0 && c <= 31 {
			return true
		}
		return c == 32 && (n.Op == irI32LtU || n.Op == irI32GeU)
	}
	fitsCMP12 := func(n *irNode) bool {
		c := int32(e.ir.Nodes[n.Arg1].Imm64)
		return c >= -4095 && c <= 4095
	}
	return fitsCCMP(n0) && !fitsCCMP(n1) && fitsCMP12(n1)
}

func (e *irEmitter) emitCompareToFlags(v uint16) a64.Cond {
	prevBoolValid, prevBoolNode, prevBoolCond := e.flagsBoolValid, e.flagsBoolNode, e.flagsBoolCond
	e.flagsBoolValid = false
	nd := &e.ir.Nodes[v]
	matchesPrevBool := func(argID uint16) bool {
		if !prevBoolValid || argID == railIRNoVal {
			return false
		}
		if argID == prevBoolNode {
			return true
		}
		an := &e.ir.Nodes[argID]
		if an.Op == irI32Eqz && an.Arg0 == prevBoolNode {
			return true
		}
		if (an.Op == irI32Eq || an.Op == irI32Ne) && an.Arg0 == prevBoolNode &&
			an.Arg1 != railIRNoVal && e.ir.Nodes[an.Arg1].Op == irConstI32 && e.ir.Nodes[an.Arg1].Imm64 == 0 {
			return true
		}
		return false
	}
	switch nd.Op {
	case irI32Or:
		if int(nd.Arg0) < len(e.fused) && int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg0] && e.fused[nd.Arg1] {
			if cc, ok := e.tryEmitUnsignedRangeCheck(nd.Arg0, nd.Arg1, true); ok {
				return cc
			}
			if cc, ok := e.tryEmitSignedRangeCheck(nd.Arg0, nd.Arg1, true); ok {
				return cc
			}
		}
		a0, a1 := nd.Arg0, nd.Arg1
		a0HasFused := (e.ir.Nodes[a0].Arg0 != railIRNoVal && int(e.ir.Nodes[a0].Arg0) < len(e.fused) && e.fused[e.ir.Nodes[a0].Arg0]) ||
			(e.ir.Nodes[a0].Arg1 != railIRNoVal && int(e.ir.Nodes[a0].Arg1) < len(e.fused) && e.fused[e.ir.Nodes[a0].Arg1])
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
		if int(nd.Arg0) < len(e.fused) && int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg0] && e.fused[nd.Arg1] {
			if cc, ok := e.tryEmitUnsignedRangeCheck(nd.Arg0, nd.Arg1, false); ok {
				return cc
			}
			if cc, ok := e.tryEmitSignedRangeCheck(nd.Arg0, nd.Arg1, false); ok {
				return cc
			}
			a0, a1 := nd.Arg0, nd.Arg1
			a0HasFused := (e.ir.Nodes[a0].Arg0 != railIRNoVal && int(e.ir.Nodes[a0].Arg0) < len(e.fused) && e.fused[e.ir.Nodes[a0].Arg0]) ||
				(e.ir.Nodes[a0].Arg1 != railIRNoVal && int(e.ir.Nodes[a0].Arg1) < len(e.fused) && e.fused[e.ir.Nodes[a0].Arg1])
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
		a0, a1 := nd.Arg0, nd.Arg1
		if e.ir.Nodes[a0].Op == irConstI32 && e.ir.Nodes[a1].Op != irConstI32 {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, X1)
		bNd := &e.ir.Nodes[a1]
		e.clobberFlags()
		if bNd.Op == irConstI32 && e.f.a.TstImm32(r0, uint32(bNd.Imm64)) {
			return a64.CondNE
		}
		r1 := e.loadGP2(a1, r0)
		e.f.a.TstReg(r0, r1, true)
		return a64.CondNE
	case irI32Eqz:
		if prevBoolValid && prevBoolNode == nd.Arg0 {
			e.flagsBoolValid = true
			return prevBoolCond ^ 1
		}
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irSelect {
			e.flagsBoolValid = prevBoolValid
			return e.emitCompareToFlags(nd.Arg0) ^ 1
		}
		r := e.loadGP(nd.Arg0, X1)
		e.emitCmpImmCached(r, 0, false, false)
		return a64.CondEQ
	case irI64Eqz:
		r := e.loadGP(nd.Arg0, X1)
		e.emitCmpImmCached(r, 0, true, false)
		return a64.CondEQ
	case irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU:
		if prevBoolValid && prevBoolNode == nd.Arg0 && (nd.Op == irI32Eq || nd.Op == irI32Ne) &&
			e.ir.Nodes[nd.Arg1].Op == irConstI32 && e.ir.Nodes[nd.Arg1].Imm64 == 0 {
			if nd.Op == irI32Eq {
				return prevBoolCond ^ 1
			}
			return prevBoolCond
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		cc := irIntCond(nd.Op)
		if bNd.Op == irConstI32 {
			imm := int32(bNd.Imm64)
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
			r1 := e.loadGP2(nd.Arg1, r0)
			return e.emitCmpRegCached(r0, r1, false, cc)
		}
		r1 := e.loadGP2(nd.Arg1, r0)
		return e.emitCmpRegCached(r0, r1, false, cc)
	case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		cc := irIntCond(nd.Op)
		if int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg1] && (bNd.Op == irI64ExtendI32S || bNd.Op == irI64ExtendI32U) {
			src := bNd.Arg0
			var r1 Reg
			if sn := &e.ir.Nodes[src]; sn.Op == irI32WrapI64 && sn.Arg0 == nd.Arg0 {
				r1 = r0
			} else {
				r1 = e.loadGP2(src, r0)
			}
			e.clobberFlags()
			if bNd.Op == irI64ExtendI32S {
				e.f.a.CmpExtSXTW(r0, r1)
			} else {
				e.f.a.CmpExtUXTW(r0, r1)
			}
			return cc
		}
		if bNd.Op == irConstI64 {
			imm := int64(bNd.Imm64)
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
			r1 := e.loadGP2(nd.Arg1, r0)
			return e.emitCmpRegCached(r0, r1, true, cc)
		}
		r1 := e.loadGP2(nd.Arg1, r0)
		return e.emitCmpRegCached(r0, r1, true, cc)
	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge:
		e.clobberFlags()
		r0 := e.loadFP(nd.Arg0, 1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstF32 && (bNd.Imm64&0x7FFFFFFF) == 0 {
			e.f.a.FcmpZero(r0, false)
		} else {
			r1 := e.loadFP(nd.Arg1, 15)
			e.f.a.Fcmp(r0, r1, false)
		}
		return irFloatCond(nd.Op)
	case irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		e.clobberFlags()
		r0 := e.loadFP(nd.Arg0, 1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstF64 && (bNd.Imm64&0x7FFFFFFFFFFFFFFF) == 0 {
			e.f.a.FcmpZero(r0, true)
		} else {
			r1 := e.loadFP(nd.Arg1, 15)
			e.f.a.Fcmp(r0, r1, true)
		}
		return irFloatCond(nd.Op)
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
		if e.ir.Nodes[nd.Arg1].Op == irConstI32 {
			if e.ir.Nodes[nd.Arg1].Imm64 == 0 && int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] {
				ccT := e.emitCompareToFlags(nd.Arg0)
				rC := e.loadGP(nd.Arg2, X17)
				e.clobberFlags()
				e.f.a.CcmpImm(rC, 0, 4, ccT, true)
				return a64.CondNE
			}
			cc := evalCond(nd.Arg2)
			rT := e.loadGP(nd.Arg0, X17)
			e.clobberFlags()
			nzcv := uint8(0) // Z=0 -> CondNE is TRUE when skipped (vF != 0)
			if e.ir.Nodes[nd.Arg1].Imm64 == 0 {
				nzcv = 4 // Z=1 -> CondNE is FALSE when skipped (vF == 0)
			}
			e.f.a.CcmpImm(rT, 0, nzcv, cc, true)
			return a64.CondNE
		}
		if e.ir.Nodes[nd.Arg0].Op == irConstI32 {
			cc := evalCond(nd.Arg2)
			rF := e.loadGP(nd.Arg1, X17)
			e.clobberFlags()
			nzcv := uint8(0) // Z=0 -> CondNE is TRUE when skipped (vT != 0)
			if e.ir.Nodes[nd.Arg0].Imm64 == 0 {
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
			return coldEmitV128CondHook(e, v)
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
	nd := &e.ir.Nodes[nid]
	if nd.Dead || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop || e.fused[nid] {
		return
	}
	if nd.Op.IsConst() {
		if nd.Remat || nd.PhysReg == t2.RegNone {
			return
		}
		if nd.Typ.IsFloat() {
			e.loadImmFP(Reg(nd.PhysReg), nd.Imm64, nd.Typ == t2.MtF64)
		} else {
			d := e.destGP(nd, X1)
			e.clobberGP(Reg(nd.PhysReg))
			e.loadImmGP(d, nd.Imm64, nd.Typ == t2.MtI64)
			e.commitGP(nd, d)
		}
		return
	}
	if nd.Op.HasResult() && !irIsFPBank(nd.Typ) && nd.PhysReg != t2.RegNone {
		defer e.clobberGP(Reg(nd.PhysReg))
	}
	a := e.f.a
	switch nd.Op {
	case irCopy:
		dstLoc := e.valDstLoc(nid, nd.Pos)
		srcLoc := e.valLoc(nd.Arg0)
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.Typ))
		return

	case irSpillGap:
		slot := int16(e.ir.NumSpillGP+e.ir.NumSpillFP) + int16(nd.Imm32)
		dstLoc := irMoveLoc{kind: irLocSlot, slot: slot, typ: machineType(nd.Typ)}
		srcLoc := e.valLoc(nd.Arg0)
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.Typ))
		return

	case irReloadGap:
		slot := int16(e.ir.NumSpillGP+e.ir.NumSpillFP) + int16(nd.Imm32)
		dstLoc := e.valDstLoc(nid, nd.Pos)
		srcLoc := irMoveLoc{kind: irLocSlot, slot: slot, typ: machineType(nd.Typ)}
		e.emitSingleMove(dstLoc, srcLoc, irIsFPBank(nd.Typ))
		return

	case irConstV128:
		if nd.Remat {
			return
		}
		coldEmitV128OpHook(e, 0, nid, nd)
		return

	case irV128Unary:
		coldEmitV128OpHook(e, 1, nid, nd)
		return

	case irV128Binary:
		coldEmitV128OpHook(e, 2, nid, nd)
		return

	case irV128Ternary:
		coldEmitV128OpHook(e, 3, nid, nd)
		return

	case irHostBase:
		rA := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if e.ir.MemAddr64 {
			a.Add64(d, linMemReg, rA)
		} else {
			a.AddExtUXTW(d, linMemReg, rA)
		}
		e.commitGP(nd, d)
		return

	case irHostConstBase:
		d := e.destGP(nd, X1)
		off := uint64(nd.Imm32)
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
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Rev(d, r0, true)
		e.commitGP(nd, d)
	case irI64Bswap:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Rev(d, r0, false)
		e.commitGP(nd, d)
	case irI32Clz:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Clz(d, r0, true)
		e.commitGP(nd, d)
	case irI64Clz:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Clz(d, r0, false)
		e.commitGP(nd, d)
	case irI32Ctz:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Rbit(d, r0, true)
		a.Clz(d, d, true)
		e.commitGP(nd, d)
	case irI64Ctz:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Rbit(d, r0, false)
		a.Clz(d, d, false)
		e.commitGP(nd, d)
	case irI32Popcnt:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		// FMOV S31, Wn automatically zeroes bits 32..127 of V31 on ARM64.
		a.FmovFromGpr(31, r0, false)
		a.Cnt8b(31, 31)
		a.Addv8b(31, 31)
		a.FmovToGpr(d, 31, false)
		e.commitGP(nd, d)
	case irI64Popcnt:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.FmovFromGpr(31, r0, true)
		a.Cnt8b(31, 31)
		a.Addv8b(31, 31)
		a.FmovToGpr(d, 31, true)
		e.commitGP(nd, d)
	case irPrefixXor:
		is64 := nd.Typ == t2.MtI64
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		e.clobberScratchFP()
		a.NeonMoviB(15, 0xFF)
		a.FmovFromGpr(31, r0, is64)
		a.NeonPmull1Q(31, 31, 15)
		e.f.usedARM64Features |= shared.ARM64PMULL
		a.FmovToGpr(d, 31, is64)
		e.commitGP(nd, d)

	case irI32Add:
		if nd.NeedOF() {
			r0 := e.loadGP(nd.Arg0, X1)
			var d Reg
			bNd := &e.ir.Nodes[nd.Arg1]
			if bNd.Op == irConstI32 {
				imm := int32(bNd.Imm64)
				if imm >= 0 && imm <= 4095 {
					d = e.destGP(nd, X1)
					a.AddsImm32(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					d = e.destGP(nd, X1)
					a.SubsImm32(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.Arg1, X17)
					d = e.destGP(nd, X1)
					a.Adds32(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.Arg1, X17)
				d = e.destGP(nd, X1)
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
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI32 {
			imm := int32(bNd.Imm64)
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
		} else if aNd := &e.ir.Nodes[nd.Arg0]; aNd.Op == irConstI32 {
			imm := int32(aNd.Imm64)
			if (imm >= -4095 && imm <= 4095) ||
				(imm > 0 && imm <= 0xFFF000 && (imm&0xFFF) == 0) ||
				(imm < 0 && imm >= -0xFFF000 && ((-imm)&0xFFF) == 0) {
				r1 := e.loadGP(nd.Arg1, X1)
				d := e.destGP(nd, X1)
				if imm >= 0 && imm <= 4095 {
					a.AddImm32(d, r1, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					a.SubImm32(d, r1, uint32(-imm))
				} else if imm > 0 {
					a.AddImm32LSL12(d, r1, uint32(imm))
				} else {
					a.SubImm32LSL12(d, r1, uint32(-imm))
				}
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Add32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Add:
		if nd.NeedOF() {
			r0 := e.loadGP(nd.Arg0, X1)
			var d Reg
			bNd := &e.ir.Nodes[nd.Arg1]
			if bNd.Op == irConstI64 {
				imm := int64(bNd.Imm64)
				if imm >= 0 && imm <= 4095 {
					d = e.destGP(nd, X1)
					a.AddsImm64(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					d = e.destGP(nd, X1)
					a.SubsImm64(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.Arg1, X17)
					d = e.destGP(nd, X1)
					a.Adds64(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.Arg1, X17)
				d = e.destGP(nd, X1)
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
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI64 {
			imm := int64(bNd.Imm64)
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
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Add64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Sub:
		if nd.NeedOF() {
			r0 := e.loadGP(nd.Arg0, X1)
			var d Reg
			bNd := &e.ir.Nodes[nd.Arg1]
			if bNd.Op == irConstI32 {
				imm := int32(bNd.Imm64)
				if imm >= 0 && imm <= 4095 {
					d = e.destGP(nd, X1)
					a.SubsImm32(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					d = e.destGP(nd, X1)
					a.AddsImm32(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.Arg1, X17)
					d = e.destGP(nd, X1)
					a.Subs32(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.Arg1, X17)
				d = e.destGP(nd, X1)
				a.Subs32(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.fused[nd.Arg0] && e.fused[nd.Arg1] {
			if e.ir.Nodes[nd.Arg0].Op == irI32Xor && e.ir.Nodes[nd.Arg1].Op == irI32ShrS {
				srcX := e.ir.Nodes[nd.Arg1].Arg0
				rX := e.loadGP(srcX, X1)
				d := e.destGP(nd, X1)
				e.emitCmpImmCached(rX, 0, false, false)
				a.Csneg(d, rX, rX, a64.CondPL, false)
				e.commitGP(nd, d)
				return
			}
			cc0 := e.emitCompareToFlags(nd.Arg0)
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
		if aNd := &e.ir.Nodes[nd.Arg0]; aNd.Op == irConstI32 && uint32(aNd.Imm64) == 0 {
			r1 := e.loadGP(nd.Arg1, X17)
			d := e.destGP(nd, X1)
			a.Sub32(d, a64.XZR, r1)
			e.commitGP(nd, d)
			return
		} else if aNd.Op == irConstI32 && uint32(aNd.Imm64) == 0xFFFFFFFF {
			r1 := e.loadGP(nd.Arg1, X17)
			d := e.destGP(nd, X1)
			a.OrnReg(d, a64.XZR, r1, true)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI32 {
			imm := int32(bNd.Imm64)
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
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Sub32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Sub:
		if nd.NeedOF() {
			r0 := e.loadGP(nd.Arg0, X1)
			var d Reg
			bNd := &e.ir.Nodes[nd.Arg1]
			if bNd.Op == irConstI64 {
				imm := int64(bNd.Imm64)
				if imm >= 0 && imm <= 4095 {
					d = e.destGP(nd, X1)
					a.SubsImm64(d, r0, uint32(imm))
				} else if imm < 0 && imm >= -4095 {
					d = e.destGP(nd, X1)
					a.AddsImm64(d, r0, uint32(-imm))
				} else {
					r1 := e.loadGP(nd.Arg1, X17)
					d = e.destGP(nd, X1)
					a.Subs64(d, r0, r1)
				}
			} else {
				r1 := e.loadGP(nd.Arg1, X17)
				d = e.destGP(nd, X1)
				a.Subs64(d, r0, r1)
			}
			e.clobberFlags()
			e.commitGP(nd, d)
			return
		}
		if e.fused[nd.Arg0] && e.fused[nd.Arg1] && e.ir.Nodes[nd.Arg0].Op == irI64Xor && e.ir.Nodes[nd.Arg1].Op == irI64ShrS {
			srcX := e.ir.Nodes[nd.Arg1].Arg0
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
		if aNd := &e.ir.Nodes[nd.Arg0]; aNd.Op == irConstI64 && aNd.Imm64 == 0 {
			r1 := e.loadGP(nd.Arg1, X17)
			d := e.destGP(nd, X1)
			a.Sub64(d, a64.XZR, r1)
			e.commitGP(nd, d)
			return
		} else if aNd.Op == irConstI64 && aNd.Imm64 == ^uint64(0) {
			r1 := e.loadGP(nd.Arg1, X17)
			d := e.destGP(nd, X1)
			a.OrnReg(d, a64.XZR, r1, false)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI64 {
			imm := int64(bNd.Imm64)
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
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Sub64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Mul:
		r0 := e.loadGP(nd.Arg0, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			c := uint32(bNd.Imm64)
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
				if c > 1 && (c&(c-1)) != 0 {
					tz := uint8(bits.TrailingZeros32(c))
					odd := c >> tz
					if odd > 2 && ((odd-1)&(odd-2)) == 0 {
						// odd == 2^k + 1 -> ADD d, r0, r0, LSL #k (1 single instruction!)
						sh := uint8(bits.TrailingZeros32(odd - 1))
						d := e.destGP(nd, X1)
						a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, sh, true)
						if tz > 0 {
							a.LslImm(d, d, tz, true)
						}
						e.commitGP(nd, d)
						return
					}
					if odd > 3 && ((odd+1)&odd) == 0 && r0 != X17 {
						// odd == 2^k - 1 -> LSL X17, r0, #k; SUB d, X17, r0 (+ LSL #tz if tz > 0)
						sh := uint8(bits.TrailingZeros32(odd + 1))
						if sh <= 31 {
							e.clobberGP(X17)
							d := e.destGP(nd, X1)
							a.LslImm(X17, r0, sh, true)
							a.Sub32(d, X17, r0)
							if tz > 0 {
								a.LslImm(d, d, tz, true)
							}
							e.commitGP(nd, d)
							return
						}
					}
				}
			}
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Mul32(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Umulh:
		r0 := e.loadGP(nd.Arg0, X1)
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Umull(d, r0, r1)
		a.LsrImm(d, d, 32+nd.Sub, false)
		e.commitGP(nd, d)

	case irI32Smulh:
		r0 := e.loadGP(nd.Arg0, X1)
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Smull(d, r0, r1)
		a.AsrImm(d, d, 32+nd.Sub, false)
		e.commitGP(nd, d)

	case irI64Umulh:
		r0 := e.loadGP(nd.Arg0, X1)
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Umulh(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Smulh:
		r0 := e.loadGP(nd.Arg0, X1)
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Smulh(d, r0, r1)
		if nd.Sub > 0 {
			a.AsrImm(d, d, nd.Sub, false)
		}
		e.commitGP(nd, d)

	case irI64Mul:
		f0 := int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0]
		f1 := int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg1]
		if f0 || f1 {
			m0, m1 := nd.Arg0, nd.Arg1
			isSigned := f0 && e.ir.Nodes[m0].Op == irI64ExtendI32S
			if f0 {
				m0 = e.ir.Nodes[m0].Arg0
			}
			if f1 {
				m1 = e.ir.Nodes[m1].Arg0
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
		r0 := e.loadGP(nd.Arg0, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			c := bNd.Imm64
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
				if c > 2 {
					tz := uint8(bits.TrailingZeros64(c))
					odd := c >> tz
					if odd > 2 && ((odd-1)&(odd-2)) == 0 {
						sh := uint8(bits.TrailingZeros64(odd - 1))
						if sh <= 63 {
							d := e.destGP(nd, X1)
							a.AddShiftedReg(d, r0, r0, a64.RegShiftLSL, sh, false)
							if tz > 0 {
								a.LslImm(d, d, tz, false)
							}
							e.commitGP(nd, d)
							return
						}
					}
					if odd > 3 && ((odd+1)&odd) == 0 && r0 != X17 {
						sh := uint8(bits.TrailingZeros64(odd + 1))
						if sh <= 63 {
							e.clobberGP(X17)
							d := e.destGP(nd, X1)
							a.LslImm(X17, r0, sh, false)
							a.Sub64(d, X17, r0)
							if tz > 0 {
								a.LslImm(d, d, tz, false)
							}
							e.commitGP(nd, d)
							return
						}
					}
				}
			}
		}
		r1 := e.loadGP(nd.Arg1, X17)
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
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI32 {
			imm := uint32(bNd.Imm64)
			d := e.destGP(nd, X1)
			if a.AndImm32(d, r0, imm) {
				e.commitGP(nd, d)
				return
			}
			// If upper bits of arg0 are guaranteed zero (e.g. ldrb/ldrh/bitmask),
			// setting those don't-care bits in the mask can make it a 1-insn ARM64 logical immediate.
			if kz := e.irKnownZeroBits32(nd.Arg0); kz != 0 && a.AndImm32(d, r0, imm|kz) {
				e.commitGP(nd, d)
				return
			}
			r1 := e.loadGP(nd.Arg1, X17)
			a.And32(d, r0, r1)
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.And32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64And:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI64 {
			d := e.destGP(nd, X1)
			if !a.AndImm64(d, r0, bNd.Imm64) {
				r1 := e.loadGP(nd.Arg1, X17)
				a.And64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.And64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Or:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI32 {
			d := e.destGP(nd, X1)
			if !a.OrrImm32(d, r0, uint32(bNd.Imm64)) {
				r1 := e.loadGP(nd.Arg1, X17)
				a.Orr32(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Orr32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Or:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI64 {
			d := e.destGP(nd, X1)
			if !a.OrrImm64(d, r0, bNd.Imm64) {
				r1 := e.loadGP(nd.Arg1, X17)
				a.Orr64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Orr64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Xor:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI32 {
			d := e.destGP(nd, X1)
			if uint32(bNd.Imm64) == 0xFFFFFFFF {
				a.OrnReg(d, a64.XZR, r0, true)
			} else if !a.EorImm32(d, r0, uint32(bNd.Imm64)) {
				r1 := e.loadGP(nd.Arg1, X17)
				a.Eor32(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Eor32(d, r0, r1)
		e.commitGP(nd, d)

	case irI64Xor:
		if e.tryEmitFusedALU(nd) {
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		bNd := &e.ir.Nodes[nd.Arg1]
		if bNd.Op == irConstI64 {
			d := e.destGP(nd, X1)
			if bNd.Imm64 == ^uint64(0) {
				a.OrnReg(d, a64.XZR, r0, false)
			} else if !a.EorImm64(d, r0, bNd.Imm64) {
				r1 := e.loadGP(nd.Arg1, X17)
				a.Eor64(d, r0, r1)
			}
			e.commitGP(nd, d)
			return
		}
		r1 := e.loadGP(nd.Arg1, X17)
		d := e.destGP(nd, X1)
		a.Eor64(d, r0, r1)
		e.commitGP(nd, d)

	case irI32Shl:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			sh := uint8(bNd.Imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.LslImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Lslv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64Shl:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			sh := uint8(bNd.Imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.LslImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Lslv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32ShrS:
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI32Shl {
			s0 := &e.ir.Nodes[nd.Arg0]
			r0 := e.loadGP(s0.Arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.Nodes[s0.Arg1].Imm64) & 31
			sh2 := uint8(e.ir.Nodes[nd.Arg1].Imm64) & 31
			a.Sbfx(d, r0, sh2-sh1, 32-sh2, true)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			sh := uint8(bNd.Imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.AsrImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Asrv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64ShrS:
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI64Shl {
			s0 := &e.ir.Nodes[nd.Arg0]
			r0 := e.loadGP(s0.Arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.Nodes[s0.Arg1].Imm64) & 63
			sh2 := uint8(e.ir.Nodes[nd.Arg1].Imm64) & 63
			a.Sbfx(d, r0, sh2-sh1, 64-sh2, false)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			sh := uint8(bNd.Imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.AsrImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Asrv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32ShrU:
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI32Shl {
			s0 := &e.ir.Nodes[nd.Arg0]
			r0 := e.loadGP(s0.Arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.Nodes[s0.Arg1].Imm64) & 31
			sh2 := uint8(e.ir.Nodes[nd.Arg1].Imm64) & 31
			a.Ubfx(d, r0, sh2-sh1, 32-sh2, true)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			sh := uint8(bNd.Imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.LsrImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Lsrv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64ShrU:
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI64Shl {
			s0 := &e.ir.Nodes[nd.Arg0]
			r0 := e.loadGP(s0.Arg0, X1)
			d := e.destGP(nd, X1)
			sh1 := uint8(e.ir.Nodes[s0.Arg1].Imm64) & 63
			sh2 := uint8(e.ir.Nodes[nd.Arg1].Imm64) & 63
			a.Ubfx(d, r0, sh2-sh1, 64-sh2, false)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			sh := uint8(bNd.Imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.LsrImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Lsrv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32Rotr:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			sh := uint8(bNd.Imm64 & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.RorImm(d, r0, sh, true)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Rorv32(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI64Rotr:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			sh := uint8(bNd.Imm64 & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.RorImm(d, r0, sh, false)
			}
		} else {
			r1 := e.loadGP(nd.Arg1, X17)
			a.Rorv64(d, r0, r1)
		}
		e.commitGP(nd, d)

	case irI32Rotl:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 {
			sh := uint8((-bNd.Imm64) & 31)
			if sh == 0 {
				a.MovReg32(d, r0)
			} else {
				a.RorImm(d, r0, sh, true)
			}
		} else {
			e.clobberX16()
			r1 := e.loadGP(nd.Arg1, X17)
			a.Sub32(X16, a64.XZR, r1)
			a.Rorv32(d, r0, X16)
		}
		e.commitGP(nd, d)

	case irI64Rotl:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI64 {
			sh := uint8((-bNd.Imm64) & 63)
			if sh == 0 {
				a.MovReg64(d, r0)
			} else {
				a.RorImm(d, r0, sh, false)
			}
		} else {
			e.clobberX16()
			r1 := e.loadGP(nd.Arg1, X17)
			a.Sub64(X16, a64.XZR, r1)
			a.Rorv64(d, r0, X16)
		}
		e.commitGP(nd, d)

	// Float unary
	case irF32Abs, irF64Abs:
		f64 := nd.Op == irF64Abs
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonFabs(d, r0, f64)
		e.commitFP(nd, d)
	case irF32Neg, irF64Neg:
		f64 := nd.Op == irF64Neg
		if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] {
			mn := &e.ir.Nodes[nd.Arg0]
			r0, r1 := e.loadFPPair(mn.Arg0, mn.Arg1)
			d := e.destFP(nd, 1)
			a.Fnmul(d, r0, r1, f64)
			e.commitFP(nd, d)
			break
		}
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonFneg(d, r0, f64)
		e.commitFP(nd, d)
	case irF32Ceil, irF64Ceil:
		f64 := nd.Op == irF64Ceil
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'p')
		e.commitFP(nd, d)
	case irF32Floor, irF64Floor:
		f64 := nd.Op == irF64Floor
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'm')
		e.commitFP(nd, d)
	case irF32Trunc, irF64Trunc:
		f64 := nd.Op == irF64Trunc
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'z')
		e.commitFP(nd, d)
	case irF32Nearest, irF64Nearest:
		f64 := nd.Op == irF64Nearest
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.Frint(d, r0, f64, 'n')
		e.commitFP(nd, d)
	case irF32Sqrt, irF64Sqrt:
		f64 := nd.Op == irF64Sqrt
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.Fsqrt(d, r0, f64)
		e.commitFP(nd, d)

	// Float binary
	case irF32Add, irF64Add:
		f64 := nd.Op == irF64Add
		r0, r1 := e.loadFPPair(nd.Arg0, nd.Arg1)
		d := e.destFP(nd, 1)
		a.Fadd(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Sub, irF64Sub:
		f64 := nd.Op == irF64Sub
		r0, r1 := e.loadFPPair(nd.Arg0, nd.Arg1)
		d := e.destFP(nd, 1)
		a.Fsub(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Mul, irF64Mul:
		f64 := nd.Op == irF64Mul
		if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] {
			r0, r1 := e.loadFPPair(e.ir.Nodes[nd.Arg0].Arg0, nd.Arg1)
			d := e.destFP(nd, 1)
			a.Fnmul(d, r0, r1, f64)
			e.commitFP(nd, d)
			break
		}
		if nd.Arg1 != railIRNoVal && e.fused[nd.Arg1] {
			r0, r1 := e.loadFPPair(nd.Arg0, e.ir.Nodes[nd.Arg1].Arg0)
			d := e.destFP(nd, 1)
			a.Fnmul(d, r0, r1, f64)
			e.commitFP(nd, d)
			break
		}
		r0, r1 := e.loadFPPair(nd.Arg0, nd.Arg1)
		d := e.destFP(nd, 1)
		a.Fmul(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Div, irF64Div:
		f64 := nd.Op == irF64Div
		r0, r1 := e.loadFPPair(nd.Arg0, nd.Arg1)
		d := e.destFP(nd, 1)
		a.Fdiv(d, r0, r1, f64)
		e.commitFP(nd, d)
	case irF32Min, irF32Max, irF64Min, irF64Max:
		f64 := nd.Op == irF64Min || nd.Op == irF64Max
		isMax := nd.Op == irF32Max || nd.Op == irF64Max
		r0 := e.loadFP(nd.Arg0, 1)
		r1 := e.loadFP(nd.Arg1, 15)
		d := e.destFP(nd, 1)
		if nd.Sub != 0 {
			if isMax {
				a.Fmaxnm(d, r0, r1, f64)
			} else {
				a.Fminnm(d, r0, r1, f64)
			}
		} else if isMax {
			a.Fmax(d, r0, r1, f64)
		} else {
			a.Fmin(d, r0, r1, f64)
		}
		e.commitFP(nd, d)
	case irF32Copysign, irF64Copysign:
		f64 := nd.Op == irF64Copysign
		r0 := e.loadFP(nd.Arg0, 1)
		r1 := e.loadFP(nd.Arg1, 15)
		d := e.destFP(nd, 1)
		maskReg := Reg(31)
		if d != r0 && d != r1 {
			maskReg = d
		}
		if f64 {
			e.loadImmFP(maskReg, fSignMask64, true)
		} else {
			e.loadImmFP(maskReg, uint64(fSignMask32), false)
		}
		a.NeonBsl16b(maskReg, r1, r0)
		if d != maskReg {
			a.FmovReg(d, maskReg, f64)
		}
		e.commitFP(nd, d)

	// Conversions
	case irI32WrapI64:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		skipMov := false
		if d == r0 && nd.Arg0 != railIRNoVal {
			aNd := &e.ir.Nodes[nd.Arg0]
			if aNd.PhysReg != t2.RegNone && aNd.Op == irI64Umulh && aNd.Arg0 != railIRNoVal && e.ir.Nodes[aNd.Arg0].Op == irI64ExtendI32U {
				skipMov = true
			}
		}
		if !skipMov {
			a.MovReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI64ExtendI32S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtw(d, r0)
		e.commitGP(nd, d)
	case irI64ExtendI32U:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		skipZext := false
		if d == r0 && nd.Arg0 != railIRNoVal {
			aNd := &e.ir.Nodes[nd.Arg0]
			if aNd.PhysReg != t2.RegNone {
				switch aNd.Op {
				case irI32Add, irI32Sub, irI32Mul, irI32DivS, irI32DivU, irI32RemS, irI32RemU,
					irI32And, irI32Or, irI32Xor, irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
					irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irI64Bswap, irI32Umulh, irI32Smulh,
					irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
					irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
					irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
					irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge,
					irI32WrapI64, irI32Extend8S, irI32Extend16S, irLoad:
					if aNd.Op != irLoad || (aNd.Sub&^irMemFlagMask) == irMemI32 || (aNd.Sub&^irMemFlagMask) == irMemI8U || (aNd.Sub&^irMemFlagMask) == irMemI16U {
						skipZext = true
					}
				}
			}
		}
		if !skipZext {
			a.MovReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI32Extend8S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtb(d, r0, true)
		e.commitGP(nd, d)
	case irI32Extend16S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxth(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend8S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtb(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend16S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxth(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend32S:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destGP(nd, X1)
		a.Sxtw(d, r0)
		e.commitGP(nd, d)

	case irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
		e.clobberFlags()
		dstWide := nd.Op >= irI64TruncF32S
		srcF64 := nd.Op == irI32TruncF64S || nd.Op == irI32TruncF64U || nd.Op == irI64TruncF64S || nd.Op == irI64TruncF64U
		signed := nd.Op == irI32TruncF32S || nd.Op == irI32TruncF64S || nd.Op == irI64TruncF32S || nd.Op == irI64TruncF64S
		x := e.loadFP(nd.Arg0, 1)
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
		dstWide := nd.Op >= irI64TruncSatF32S
		srcF64 := nd.Op == irI32TruncSatF64S || nd.Op == irI32TruncSatF64U || nd.Op == irI64TruncSatF64S || nd.Op == irI64TruncSatF64U
		signed := nd.Op == irI32TruncSatF32S || nd.Op == irI32TruncSatF64S || nd.Op == irI64TruncSatF32S || nd.Op == irI64TruncSatF64S
		x := e.loadFP(nd.Arg0, 1)
		d := e.destGP(nd, X1)
		if signed {
			a.Fcvtzs(d, x, srcF64, dstWide)
		} else {
			a.Fcvtzu(d, x, srcF64, dstWide)
		}
		e.commitGP(nd, d)

	case irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U:
		dstF64 := nd.Op >= irF64ConvertI32S
		srcWide := nd.Op == irF32ConvertI64S || nd.Op == irF32ConvertI64U || nd.Op == irF64ConvertI64S || nd.Op == irF64ConvertI64U
		signed := nd.Op == irF32ConvertI32S || nd.Op == irF32ConvertI64S || nd.Op == irF64ConvertI32S || nd.Op == irF64ConvertI64S
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destFP(nd, 1)
		if signed {
			a.Scvtf(d, r0, dstF64, srcWide)
		} else {
			a.Ucvtf(d, r0, dstF64, srcWide)
		}
		e.commitFP(nd, d)

	case irF32DemoteF64:
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.FcvtD2S(d, r0)
		e.commitFP(nd, d)
	case irF64PromoteF32:
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.FcvtS2D(d, r0)
		e.commitFP(nd, d)
	case irI32ReinterpretF32:
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, r0, false)
		e.commitGP(nd, d)
	case irI64ReinterpretF64:
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, r0, true)
		e.commitGP(nd, d)
	case irF32ReinterpretI32:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destFP(nd, 1)
		a.FmovFromGpr(d, r0, false)
		e.commitFP(nd, d)
	case irF64ReinterpretI64:
		r0 := e.loadGP(nd.Arg0, X1)
		d := e.destFP(nd, 1)
		a.FmovFromGpr(d, r0, true)
		e.commitFP(nd, d)

	case irSelect:
		cc := a64.CondNE
		if e.fused[nd.Arg2] {
			cc = e.emitCompareToFlags(nd.Arg2)
		} else if e.flagsBoolValid && e.flagsBoolNode == nd.Arg2 {
			cc = e.flagsBoolCond
		} else {
			rC := e.loadGP(nd.Arg2, X16)
			if rC == X16 {
				e.clobberX16()
			}
			e.emitCmpImmCached(rC, 0, false, false)
		}
		if nd.Typ == t2.MtV128 {
			rT := e.loadFP(nd.Arg0, 1)
			rF := e.loadFP(nd.Arg1, 15)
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
		} else if nd.Typ.IsFloat() {
			rT := e.loadFP(nd.Arg0, 1)
			rF := e.loadFP(nd.Arg1, 15)
			d := e.destFP(nd, 1)
			a.Fcsel(d, rT, rF, cc, nd.Typ == t2.MtF64)
			e.commitFP(nd, d)
		} else {
			tNd := &e.ir.Nodes[nd.Arg0]
			fNd := &e.ir.Nodes[nd.Arg1]
			if tNd.Op.IsConst() && fNd.Op.IsConst() &&
				((tNd.Imm64 == 1 && fNd.Imm64 == 0) || (tNd.Imm64 == 0 && fNd.Imm64 == 1)) {
				csetCC := cc
				if tNd.Imm64 == 0 {
					csetCC = cc ^ 1
				}
				d := e.destGP(nd, X1)
				if nd.Typ == t2.MtI64 {
					a.Cset64(d, csetCC)
				} else {
					a.Cset32(d, csetCC)
				}
				e.commitGP(nd, d)
				return
			}
			if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] {
				if tNd.Op == irI32Xor || tNd.Op == irI64Xor {
					yID := tNd.Arg0
					if e.ir.Nodes[yID].Op.IsConst() {
						yID = tNd.Arg1
					}
					rY := e.loadGP(yID, X1)
					rF := e.loadGP(nd.Arg1, X17)
					d := e.destGP(nd, X1)
					a.Csinv(d, rF, rY, cc^1, nd.Typ == t2.MtI64)
					e.commitGP(nd, d)
					return
				}
				if tNd.Op == irI32Sub || tNd.Op == irI64Sub {
					rY := e.loadGP(tNd.Arg1, X1)
					rF := e.loadGP(nd.Arg1, X17)
					d := e.destGP(nd, X1)
					a.Csneg(d, rF, rY, cc^1, nd.Typ == t2.MtI64)
					e.commitGP(nd, d)
					return
				}
				rX := e.loadGP(nd.Arg1, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rX, rX, cc^1, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			if int(nd.Arg1) < len(e.fused) && e.fused[nd.Arg1] {
				if fNd.Op == irI32Xor || fNd.Op == irI64Xor {
					yID := fNd.Arg0
					if e.ir.Nodes[yID].Op.IsConst() {
						yID = fNd.Arg1
					}
					rT := e.loadGP(nd.Arg0, X1)
					rY := e.loadGP(yID, X17)
					d := e.destGP(nd, X1)
					a.Csinv(d, rT, rY, cc, nd.Typ == t2.MtI64)
					e.commitGP(nd, d)
					return
				}
				if fNd.Op == irI32Sub || fNd.Op == irI64Sub {
					rT := e.loadGP(nd.Arg0, X1)
					rY := e.loadGP(fNd.Arg1, X17)
					d := e.destGP(nd, X1)
					a.Csneg(d, rT, rY, cc, nd.Typ == t2.MtI64)
					e.commitGP(nd, d)
					return
				}
				rX := e.loadGP(nd.Arg0, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rX, rX, cc, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			isAllOnes := func(n *irNode) bool {
				if !n.Op.IsConst() {
					return false
				}
				if nd.Typ == t2.MtI64 {
					return n.Imm64 == ^uint64(0)
				}
				return uint32(n.Imm64) == ^uint32(0)
			}
			if isAllOnes(tNd) && (!fNd.Op.IsConst() || fNd.Imm64 == 0) {
				rF := a64.XZR
				if !fNd.Op.IsConst() {
					rF = e.loadGP(nd.Arg1, X1)
				}
				d := e.destGP(nd, X1)
				a.Csinv(d, rF, a64.XZR, cc^1, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			if isAllOnes(fNd) && (!tNd.Op.IsConst() || tNd.Imm64 == 0) {
				rT := a64.XZR
				if !tNd.Op.IsConst() {
					rT = e.loadGP(nd.Arg0, X1)
				}
				d := e.destGP(nd, X1)
				a.Csinv(d, rT, a64.XZR, cc, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			isConstOne := func(n *irNode) bool {
				if !n.Op.IsConst() {
					return false
				}
				if nd.Typ == t2.MtI64 {
					return n.Imm64 == 1
				}
				return uint32(n.Imm64) == 1
			}
			if isConstOne(tNd) && !fNd.Op.IsConst() {
				rF := e.loadGP(nd.Arg1, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rF, a64.XZR, cc^1, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			if isConstOne(fNd) && !tNd.Op.IsConst() {
				rT := e.loadGP(nd.Arg0, X1)
				d := e.destGP(nd, X1)
				a.Csinc(d, rT, a64.XZR, cc, nd.Typ == t2.MtI64)
				e.commitGP(nd, d)
				return
			}
			loadSelGP := func(valID uint16, scratch Reg) Reg {
				vn := &e.ir.Nodes[valID]
				if vn.Op.IsConst() && vn.Imm64 == 0 {
					return a64.XZR
				}
				return e.loadGP(valID, scratch)
			}
			rT := loadSelGP(nd.Arg0, X1)
			rF := loadSelGP(nd.Arg1, X17)
			d := e.destGP(nd, X1)
			if nd.Typ == t2.MtI64 {
				a.Csel64(d, rT, rF, cc)
			} else {
				a.Csel32(d, rT, rF, cc)
			}
			e.commitGP(nd, d)
		}

	case irGlobalGet:
		if mr, ok := e.modGlobalRegOf(nd.Imm32); ok {
			if nd.Typ.IsFloat() {
				d := e.destFP(nd, 1)
				a.FmovFromGpr(d, mr, nd.Typ == t2.MtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X1)
				if d != mr {
					if nd.Typ == t2.MtI64 {
						a.MovReg64(d, mr)
					} else {
						a.MovReg32(d, mr)
					}
				}
				e.commitGP(nd, d)
			}
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
			if !e.x16GlobalsValid {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.x16GlobalsValid = true
			}
			if nd.Typ.IsFloat() {
				d := e.destFP(nd, 1)
				a.FLoadDisp(d, X16, directOff, nd.Typ == t2.MtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X1)
				if nd.Typ == t2.MtI64 {
					e.f.ld64(d, X16, directOff)
				} else {
					e.f.ld32(d, X16, directOff)
				}
				e.commitGP(nd, d)
			}
			return
		}
		if !e.x16GlobalValid || e.x16GlobalIdx != nd.Imm32 {
			e.clobberX16()
			e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
			e.f.ld64(X16, X16, int32(nd.Imm32*8))
			e.x16GlobalValid = true
			e.x16GlobalIdx = nd.Imm32
		}
		if nd.Typ.IsFloat() {
			d := e.destFP(nd, 1)
			a.FLoadDisp(d, X16, 0, nd.Typ == t2.MtF64)
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, X1)
			if nd.Typ == t2.MtI64 {
				e.f.ld64(d, X16, 0)
			} else {
				e.f.ld32(d, X16, 0)
			}
			e.commitGP(nd, d)
		}

	case irGlobalSet:
		if nd.Sub == 2 {
			// v6 GC reference global write with SATB/dirty-global write barrier.
			e.clobberX16()
			e.clobberScratchGP()
			e.clobberFlags()
			e.f.ld64(X1, linMemReg, -int32(abi.GlobalsPtrOffset))
			if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
				if directOff != 0 {
					e.f.addImm64Any(X1, X1, uint32(directOff))
				}
			} else {
				e.f.ld64(X1, X1, int32(nd.Imm32*8))
			}
			e.f.emitV6GlobalSetBarrier(X1)
			vNd := &e.ir.Nodes[nd.Arg0]
			var r Reg
			if vNd.Op.IsConst() && vNd.Imm64 == 0 {
				r = a64.XZR
			} else {
				r = e.loadGP(nd.Arg0, X16)
			}
			e.f.st64(X1, 0, r)
			return
		}
		if mr, ok := e.modGlobalRegOf(nd.Imm32); ok {
			vNd := &e.ir.Nodes[nd.Arg0]
			if vNd.Typ.IsFloat() {
				r := e.loadFP(nd.Arg0, 1)
				a.FmovToGpr(mr, r, vNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(nd.Arg0, X1)
				if vNd.Typ == t2.MtI64 {
					a.MovReg64(mr, r)
				} else {
					a.MovReg32(mr, r)
				}
			}
			return
		}
		vNd := &e.ir.Nodes[nd.Arg0]
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
			if vNd.Typ.IsFloat() {
				if !e.x16GlobalsValid {
					e.clobberX16()
					e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
					e.x16GlobalsValid = true
				}
				if vNd.Op.IsConst() && vNd.Imm64 == 0 {
					if vNd.Typ == t2.MtF64 {
						e.f.st64(X16, directOff, a64.XZR)
					} else {
						e.f.st32(X16, directOff, a64.XZR)
					}
				} else {
					r := e.loadFP(nd.Arg0, 1)
					a.FStoreDisp(X16, directOff, r, vNd.Typ == t2.MtF64)
				}
			} else {
				var r Reg
				if vNd.Op.IsConst() && vNd.Imm64 == 0 {
					r = a64.XZR
				} else {
					r = e.loadGP(nd.Arg0, X1)
				}
				if !e.x16GlobalsValid {
					e.clobberX16()
					e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
					e.x16GlobalsValid = true
				}
				if vNd.Typ == t2.MtI64 {
					e.f.st64(X16, directOff, r)
				} else {
					e.f.st32(X16, directOff, r)
				}
			}
			return
		}
		if vNd.Typ.IsFloat() {
			if !e.x16GlobalValid || e.x16GlobalIdx != nd.Imm32 {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.f.ld64(X16, X16, int32(nd.Imm32*8))
				e.x16GlobalValid = true
				e.x16GlobalIdx = nd.Imm32
			}
			if vNd.Op.IsConst() && vNd.Imm64 == 0 {
				if vNd.Typ == t2.MtF64 {
					e.f.st64(X16, 0, a64.XZR)
				} else {
					e.f.st32(X16, 0, a64.XZR)
				}
			} else {
				r := e.loadFP(nd.Arg0, 1)
				a.FStoreDisp(X16, 0, r, vNd.Typ == t2.MtF64)
			}
		} else {
			var r Reg
			if vNd.Op.IsConst() && vNd.Imm64 == 0 {
				r = a64.XZR
			} else {
				r = e.loadGP(nd.Arg0, X1)
			}
			if !e.x16GlobalValid || e.x16GlobalIdx != nd.Imm32 {
				e.clobberX16()
				e.f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
				e.f.ld64(X16, X16, int32(nd.Imm32*8))
				e.x16GlobalValid = true
				e.x16GlobalIdx = nd.Imm32
			}
			if vNd.Typ == t2.MtI64 {
				e.f.st64(X16, 0, r)
			} else {
				e.f.st32(X16, 0, r)
			}
		}

	case irMemSize:
		d := e.destGP(nd, X1)
		e.f.ld32(d, linMemReg, -int32(bdCurPages))
		e.commitGP(nd, d)

	case irLoad:
		e.emitLoad(nd)

	case irStore:
		e.emitStore(nd)

	case irCall:
		e.emitCall(nid, nd)

	case irCallIndirect:
		e.emitCallIndirect(nid, nd)

	case irTailCall:
		e.emitTailCall(nd)

	case irResult:
		// Multi-value call projection: materialized atomically inside emitCall.

	case irReturn:
		e.emitMultiReturn(nd)

	case irUnreachable:
		e.f.trapAlways(trapUnreachable)

	case irTableGet, irTableSet, irMemGrow, irMemCopy, irMemFill, irThrow,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6BoundsCheck,
		irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ElemAddr,
		irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6RefFunc, irGCV6TypeHeader,
		irGCV6RefTest, irGCV6RefCast:
		coldEmitNodeHook(e, nid, nd)
	}
}

func (e *irEmitter) emitMulDivCheck(nd *irNode) {
	e.clobberX16()
	defer e.clobberX16()
	e.clobberFlags()
	e.clobberGP(X17)
	a := e.f.a
	w := nd.Op == irI64MulDivCheck
	inv := nd.Sub&1 != 0
	nonZero := nd.Sub&2 != 0

	rA := e.loadGP(nd.Arg0, X1)
	rB := e.loadGP(nd.Arg1, X16)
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
	w := nd.Typ == t2.MtI64
	signed := nd.Op == irI32DivS || nd.Op == irI32RemS || nd.Op == irI64DivS || nd.Op == irI64RemS
	wantRem := nd.Op == irI32RemS || nd.Op == irI32RemU || nd.Op == irI64RemS || nd.Op == irI64RemU

	// Strength-reduce division/remainder by non-zero constant using MagicU / MagicS!
	if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 && !w {
		c32 := uint32(bNd.Imm64)
		sc32 := int32(c32)
		if !signed && c32 >= 2 && (c32&(c32-1)) != 0 {
			dividend := e.loadGP(nd.Arg0, X1)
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
			dividend := e.loadGP(nd.Arg0, X1)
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
	} else if bNd.Op == irConstI64 && w && signed {
		sc64 := int64(bNd.Imm64)
		if sc64 >= 2 || (sc64 <= -2 && sc64 != -1<<63) {
			dividend := e.loadGP(nd.Arg0, X1)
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
	} else if bNd.Op == irConstI64 && w && !signed && bNd.Imm64 >= 2 && (bNd.Imm64&(bNd.Imm64-1)) != 0 {
		magic, shift, add := railcore.MagicU(bNd.Imm64, 64)
		if shift < 64 {
			dividend := e.loadGP(nd.Arg0, X1)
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
				a.MovImm64(X17, bNd.Imm64)
				a.Msub64(d, X16, X17, dividend)
			} else {
				a.MovReg64(d, X16)
			}
			e.commitGP(nd, d)
			return
		}
	}

	dividend := e.loadGP(nd.Arg0, X1)
	divisor := e.loadGP(nd.Arg1, X16)
	d := e.destGP(nd, X1)
	e.clobberGP(X17)
	// ARM64 SDIV/UDIV/MSUB read all sources before writing dst, so writing
	// directly to d is safe even when d == dividend || d == divisor.
	out := d

	if nd.Sub&1 == 0 {
		e.f.trapIfZero(divisor, w, true, trapDivZero)
	}
	switch {
	case signed && !wantRem:
		if nd.Sub == 0 {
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
		if nd.Sub == 0 {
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
	aNd := &e.ir.Nodes[addrVal]
	if e.ir.MemAddr64 {
		endOff := uint64(offset) + uint64(size)
		if aNd.Op == irConstI64 {
			endAddr, carry := bits.Add64(aNd.Imm64, endOff, 0)
			if carry != 0 {
				e.clobberX16()
				e.clobberFlags()
				e.f.trapAlways(trapMemOOB)
				return linMemReg, 0, false, regNone
			}
			if endAddr > e.mem64MinBytes {
				e.clobberX16()
				e.clobberFlags()
				e.clobberGP(X17)
				a.MovImm64(X17, endAddr)
				if e.f.memSizeReg != regNone {
					a.CmpReg64(X17, e.f.memSizeReg)
				} else {
					e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
					a.CmpReg64(X17, X16)
				}
				e.f.trapIf(a64.CondHI, trapMemOOB)
			}
			ea := aNd.Imm64 + uint64(offset)
			if ea <= 0xFFFF_FFFF && irArm64OffEncodable(sub, uint32(ea)) {
				return linMemReg, int32(ea), false, regNone
			}
			e.clobberX16()
			a.MovImm64(X16, ea)
			a.Add64(X16, linMemReg, X16)
			return X16, 0, false, regNone
		}
		rA := e.loadGP(addrVal, X1)
		alreadyChecked := false
		if e.mem64MinBytes > 0 {
			if maxAddr, ok := e.ir.KnownMaxU64(addrVal, 6); ok {
				if maxEnd, carry := bits.Add64(maxAddr, endOff, 0); carry == 0 && maxEnd <= e.mem64MinBytes {
					alreadyChecked = true
				}
			}
		}
		for ci := uint8(0); !alreadyChecked && ci < e.checked64Len; ci++ {
			if e.checked64[ci].addr == addrVal && endOff <= e.checked64[ci].maxEnd {
				alreadyChecked = true
				break
			}
		}
		if !alreadyChecked && aNd.Op == irI64Add && aNd.Arg0 != railIRNoVal && aNd.Arg1 != railIRNoVal {
			var baseID uint16 = railIRNoVal
			var addC uint64
			if e.ir.Nodes[aNd.Arg1].Op == irConstI64 {
				baseID, addC = aNd.Arg0, e.ir.Nodes[aNd.Arg1].Imm64
			} else if e.ir.Nodes[aNd.Arg0].Op == irConstI64 {
				baseID, addC = aNd.Arg1, e.ir.Nodes[aNd.Arg0].Imm64
			}
			if baseID != railIRNoVal {
				if effEnd, carry := bits.Add64(addC, endOff, 0); carry == 0 {
					for ci := uint8(0); ci < e.checked64Len; ci++ {
						if e.checked64[ci].addr == baseID && effEnd <= e.checked64[ci].maxEnd {
							alreadyChecked = true
							if e.x16Mem64Val == baseID {
								if totOff, c2 := bits.Add64(addC, uint64(offset), 0); c2 == 0 && totOff <= 0xFFFF_FFFF && irArm64OffEncodable(sub, uint32(totOff)) {
									return X16, int32(totOff), false, regNone
								}
							}
							break
						}
					}
				}
			}
		}
		encodable := offset == 0 || irArm64OffEncodable(sub, offset)
		if alreadyChecked && e.x16Mem64Val == addrVal && encodable {
			return X16, int32(offset), false, regNone
		}
		if !alreadyChecked {
			checkEnd := endOff
			// Forward maxEnd pre-check for Memory64 loads: if subsequent
			// side-effect-free loads in this same basic block read from the
			// same addrVal (or addrVal + const) at higher offsets, check the
			// maximum end offset once upfront so all of them share a single
			// bounds check. This is 100% spec-exact because no store/call/trap
			// intervenes before the higher-offset load would unconditionally trap.
			if e.curEmitBlk != nil && e.curEmitIdx >= 0 && e.curEmitIdx < len(e.curEmitBlk.Nodes) &&
				e.ir.Nodes[e.curEmitBlk.Nodes[e.curEmitIdx]].Op == irLoad {
				nodes := e.curEmitBlk.Nodes
				for j := e.curEmitIdx + 1; j < len(nodes); j++ {
					mn := &e.ir.Nodes[nodes[j]]
					if mn.Dead || mn.Op == irNop || mn.Op == irParam || mn.Op == irPhi || mn.Op.IsConst() || mn.Op == irCopy || mn.Op == irGlobalGet {
						continue
					}
					if mn.Op == irLoad {
						if mn.Sub&irMemFlagMask == 0 {
							if mn.Arg0 == addrVal {
								ne := uint64(mn.Imm32) + uint64(irMemSizeBytes(mn.Sub&^irMemFlagMask))
								if ne > checkEnd {
									checkEnd = ne
								}
							} else if mn.Arg0 != railIRNoVal {
								an := &e.ir.Nodes[mn.Arg0]
								if an.Op == irI64Add && an.Arg0 != railIRNoVal && an.Arg1 != railIRNoVal {
									var addC uint64
									matched := false
									if an.Arg0 == addrVal && e.ir.Nodes[an.Arg1].Op == irConstI64 {
										addC, matched = e.ir.Nodes[an.Arg1].Imm64, true
									} else if an.Arg1 == addrVal && e.ir.Nodes[an.Arg0].Op == irConstI64 {
										addC, matched = e.ir.Nodes[an.Arg0].Imm64, true
									}
									if matched {
										if ne, carry := bits.Add64(addC, uint64(mn.Imm32)+uint64(irMemSizeBytes(mn.Sub&^irMemFlagMask)), 0); carry == 0 && ne <= 4096 && ne > checkEnd {
											checkEnd = ne
										}
									}
								}
							}
						}
						continue
					}
					if !mn.Op.IsPure() {
						break
					}
				}
			}
			e.clobberFlags()
			e.clobberGP(X17)
			if checkEnd <= e.mem64MinBytes && checkEnd <= 4095 && e.f.memSizeReg != regNone {
				a.SubImm64(X17, e.f.memSizeReg, uint32(checkEnd))
				a.CmpReg64(rA, X17)
				e.f.trapIf(a64.CondHI, trapMemOOB)
			} else {
				if checkEnd <= 4095 {
					a.AddsImm64(X17, rA, uint32(checkEnd))
				} else {
					a.MovImm64(X17, checkEnd)
					a.Adds64(X17, rA, X17)
				}
				if e.f.memSizeReg != regNone {
					a.CcmpReg(X17, e.f.memSizeReg, 2, a64.CondCC, false)
				} else {
					e.clobberX16()
					e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
					a.CcmpReg(X17, X16, 2, a64.CondCC, false)
				}
				e.f.trapIf(a64.CondHI, trapMemOOB)
			}
			foundC := false
			for ci := uint8(0); ci < e.checked64Len; ci++ {
				if e.checked64[ci].addr == addrVal {
					if checkEnd > e.checked64[ci].maxEnd {
						e.checked64[ci].maxEnd = checkEnd
					}
					foundC = true
					break
				}
			}
			if !foundC {
				idx := e.checked64Len
				if int(idx) < len(e.checked64) {
					e.checked64Len++
				} else {
					// Evict oldest slot (shift left) so recent pointers stay hot.
					copy(e.checked64[:len(e.checked64)-1], e.checked64[1:])
					idx = uint8(len(e.checked64) - 1)
				}
				e.checked64[idx].addr = addrVal
				e.checked64[idx].maxEnd = checkEnd
			}
		}
		if e.x16Mem64Val != addrVal {
			e.clobberX16()
			a.Add64(X16, linMemReg, rA)
			if encodable {
				e.x16Mem64Val = addrVal
			}
		}
		if encodable {
			return X16, int32(offset), false, regNone
		}
		e.clobberX16()
		if offset <= 4095 {
			a.AddImm64(X16, X16, offset)
		} else {
			e.clobberGP(X17)
			a.MovImm64(X17, uint64(offset))
			a.Add64(X16, X16, X17)
		}
		return X16, 0, false, regNone
	}
	if !e.f.guardMode {
		e.clobberX16()
		e.clobberFlags()
		// Explicit 64-bit bounds check: (uint64(uint32(addr)) + offset + size) > memSizeReg
		if aNd.Op == irConstI32 {
			ea := uint64(uint32(aNd.Imm64)) + uint64(offset)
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
	if aNd.Op == irConstI32 {
		ea := uint64(uint32(aNd.Imm64)) + uint64(offset)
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
		if irArm64OffEncodable(sub, rem) || (rem == 0 && aNd.PhysReg == t2.RegNone) {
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
	n1 := &e.ir.Nodes[nid1]
	n2 := &e.ir.Nodes[nid2]
	isGCGet := n1.Op == irGCV6StructGet
	isGCSet := n1.Op == irGCV6StructSet
	if !e.f.guardMode && !isGCGet && !isGCSet {
		if (n1.Op != irLoad && n1.Op != irStore) || (n1.Sub&irMemFlagMask) != irMemHostBaseFlag {
			return false
		}
	}
	if n1.Dead || n2.Dead || e.fused[nid1] || e.fused[nid2] || n1.Op != n2.Op {
		return false
	}
	if n1.Op != irLoad && n1.Op != irStore && !isGCGet && !isGCSet {
		return false
	}
	if n1.Arg0 != n2.Arg0 {
		return false
	}
	isLoad := n1.Op == irLoad || isGCGet
	var flags uint8
	if isGCGet || isGCSet {
		if isGCSet && (n1.Sub&irMemRefBarrierFlag != 0 || n2.Sub&irMemRefBarrierFlag != 0) {
			return false
		}
		if (n1.Sub &^ irMemFlagMask) != (n2.Sub &^ irMemFlagMask) {
			return false
		}
		flags = irMemHostBaseFlag
	} else {
		if n1.Sub != n2.Sub {
			return false
		}
		flags = n1.Sub & irMemFlagMask
		if flags != 0 && flags != irMemHostBaseFlag && flags != irMemConstBaseFlag {
			return false
		}
		if flags == irMemConstBaseFlag && n1.Arg2 != n2.Arg2 {
			return false
		}
		if flags == 0 && e.ir.Nodes[n1.Arg0].Op.IsConst() {
			return false
		}
	}
	sub := n1.Sub &^ irMemFlagMask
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
	if n1.Imm32 == n2.Imm32+sz {
		n1, n2 = n2, n1
	} else if n2.Imm32 != n1.Imm32+sz {
		return false
	}
	if n1.Imm32%sz != 0 || n1.Imm32 > 63*sz {
		return false
	}
	a := e.f.a
	if isLoad {
		if n1.PhysReg == t2.RegNone || n2.PhysReg == t2.RegNone || n1.PhysReg == n2.PhysReg {
			return false
		}
		if n1.HomeSlot >= 0 || n2.HomeSlot >= 0 || e.ir.AltHomeOf(nid1).Kind != irAltNone || e.ir.AltHomeOf(nid2).Kind != irAltNone {
			return false
		}
		if (sub == irMemI32 || sub == irMemI32U) && (e.ir.IsLo32Protected(n1.PhysReg, n1.Pos) || e.ir.IsLo32Protected(n2.PhysReg, n2.Pos)) {
			return false
		}
		var base Reg
		if flags == irMemHostBaseFlag {
			base = e.loadGP(n1.Arg0, X16)
		} else if flags == irMemConstBaseFlag {
			rBase := e.loadGP(n1.Arg2, X16)
			rIdx := e.loadGP(n1.Arg0, X1)
			e.clobberX16()
			a.AddExtUXTW(X16, rBase, rIdx)
			base = X16
		} else {
			if e.x16BaseVal != n1.Arg0 || e.x16BasePage != 0 {
				rA := e.loadGP(n1.Arg0, X1)
				e.clobberX16()
				a.AddExtUXTW(X16, linMemReg, rA)
				e.x16BaseVal = n1.Arg0
				e.x16BaseReg = rA
			}
			base = X16
		}
		d1, d2 := n1.PhysReg, n2.PhysReg
		switch sub {
		case irMemI32, irMemI32U:
			a.LdpOffset32(Reg(d1), Reg(d2), base, int32(n1.Imm32))
			e.clobberGP(Reg(d1))
			e.clobberGP(Reg(d2))
		case irMemI64:
			a.LdpOffset(Reg(d1), Reg(d2), base, int32(n1.Imm32))
			e.clobberGP(Reg(d1))
			e.clobberGP(Reg(d2))
		case irMemF32:
			a.LdpS(Reg(d1), Reg(d2), base, int32(n1.Imm32))
		case irMemF64:
			a.LdpD(Reg(d1), Reg(d2), base, int32(n1.Imm32))
		case irMemV128:
			a.LdpQ(Reg(d1), Reg(d2), base, int32(n1.Imm32))
		}
		return true
	}
	// irStore / irGCV6StructSet pair.
	var base Reg
	if flags == irMemHostBaseFlag {
		base = e.loadGP(n1.Arg0, X16)
	} else if flags == irMemConstBaseFlag {
		rBase := e.loadGP(n1.Arg2, X16)
		rIdx := e.loadGP(n1.Arg0, X1)
		e.clobberX16()
		a.AddExtUXTW(X16, rBase, rIdx)
		base = X16
	} else {
		if e.x16BaseVal != n1.Arg0 || e.x16BasePage != 0 {
			rA := e.loadGP(n1.Arg0, X1)
			e.clobberX16()
			a.AddExtUXTW(X16, linMemReg, rA)
			e.x16BaseVal = n1.Arg0
			e.x16BaseReg = rA
		}
		base = X16
	}
	loadStoreGP := func(valID uint16, scratch Reg) Reg {
		vn := &e.ir.Nodes[valID]
		if vn.Op.IsConst() && vn.Imm64 == 0 {
			return a64.XZR
		}
		return e.loadGP(valID, scratch)
	}
	switch sub {
	case irMemI32, irMemI32U:
		v1 := loadStoreGP(n1.Arg1, X1)
		v2 := v1
		if n2.Arg1 != n1.Arg1 {
			v2 = loadStoreGP(n2.Arg1, X17)
		}
		a.StpOffset32(v1, v2, base, int32(n1.Imm32))
	case irMemI64:
		v1 := loadStoreGP(n1.Arg1, X1)
		v2 := v1
		if n2.Arg1 != n1.Arg1 {
			v2 = loadStoreGP(n2.Arg1, X17)
		}
		a.StpOffset(v1, v2, base, int32(n1.Imm32))
	case irMemF32:
		v1 := e.loadFP(n1.Arg1, 1)
		v2 := v1
		if n2.Arg1 != n1.Arg1 {
			v2 = e.loadFP(n2.Arg1, 15)
		}
		a.StpS(v1, v2, base, int32(n1.Imm32))
	case irMemF64:
		v1 := e.loadFP(n1.Arg1, 1)
		v2 := v1
		if n2.Arg1 != n1.Arg1 {
			v2 = e.loadFP(n2.Arg1, 15)
		}
		a.StpD(v1, v2, base, int32(n1.Imm32))
	case irMemV128:
		v1 := e.loadFP(n1.Arg1, 1)
		v2 := v1
		if n2.Arg1 != n1.Arg1 {
			v2 = e.loadFP(n2.Arg1, 15)
		}
		a.StpQ(v1, v2, base, int32(n1.Imm32))
	}
	return true
}

func (e *irEmitter) isSkipped(id uint16) bool {
	return int(id) < len(e.skipped) && e.skipped[id]
}

func (e *irEmitter) markSkipped(id uint16) {
	if len(e.skipped) == 0 {
		e.skipped = irArenaMake[bool](e.ir.TmpSlab, len(e.ir.Nodes))
	}
	e.skipped[id] = true
}

func (e *irEmitter) tryEmitPostIndexLoadStore(b *irBlock, ni int, nid uint16) bool {
	nd := &e.ir.Nodes[nid]
	if nd.Dead || e.fused[nid] || e.isSkipped(nid) || (nd.Op != irLoad && nd.Op != irStore) {
		return false
	}
	if nd.Sub&irMemFlagMask != irMemHostBaseFlag || nd.Imm32 != 0 || nd.Arg0 == railIRNoVal {
		return false
	}
	baseID := nd.Arg0
	baseNode := &e.ir.Nodes[baseID]
	pReg := baseNode.PhysReg
	if Reg(pReg) == regNone || baseNode.Remat || Reg(pReg) == X1 || Reg(pReg) == X16 || Reg(pReg) == X17 {
		return false
	}
	sub := nd.Sub &^ irMemFlagMask
	if sub >= irMemV128 {
		return false
	}
	isFloat := sub == irMemF32 || sub == irMemF64
	size := irMemSizeBytes(sub)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	if nd.Op == irLoad && !isFloat && nd.PhysReg == pReg {
		return false
	}
	if nd.Op == irStore && !isFloat && e.ir.Nodes[nd.Arg1].PhysReg == pReg {
		return false
	}
	usesBase := func(id uint16) bool {
		if id == railIRNoVal {
			return false
		}
		if id == baseID {
			return true
		}
		un := &e.ir.Nodes[id]
		if un.PhysReg == pReg {
			return true
		}
		if un.Remat {
			if un.Arg0 == baseID || un.Arg1 == baseID || un.Arg2 == baseID {
				return true
			}
			if un.Arg0 != railIRNoVal && e.ir.Nodes[un.Arg0].PhysReg == pReg {
				return true
			}
			if un.Arg1 != railIRNoVal && e.ir.Nodes[un.Arg1].PhysReg == pReg {
				return true
			}
			if un.Arg2 != railIRNoVal && e.ir.Nodes[un.Arg2].PhysReg == pReg {
				return true
			}
		}
		return false
	}
	knid := railIRNoVal
	var delta int64
	limit := ni + 13
	if limit > len(b.Nodes) {
		limit = len(b.Nodes)
	}
	for ki := ni + 1; ki < limit; ki++ {
		cid := b.Nodes[ki]
		cn := &e.ir.Nodes[cid]
		if cn.Dead || cn.Op == irNop || cn.Op == irParam || cn.Op == irPhi {
			continue
		}
		if !cn.Remat && !e.fused[cid] && !e.isSkipped(cid) && cn.PhysReg == pReg && cn.HomeSlot < 0 {
			if cn.Op == irI64Add {
				if cn.Arg0 == baseID && cn.Arg1 != railIRNoVal && e.ir.Nodes[cn.Arg1].Op == irConstI64 {
					d := int64(e.ir.Nodes[cn.Arg1].Imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				} else if cn.Arg1 == baseID && cn.Arg0 != railIRNoVal && e.ir.Nodes[cn.Arg0].Op == irConstI64 {
					d := int64(e.ir.Nodes[cn.Arg0].Imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				}
			} else if cn.Op == irI64Sub {
				if cn.Arg0 == baseID && cn.Arg1 != railIRNoVal && e.ir.Nodes[cn.Arg1].Op == irConstI64 {
					d := -int64(e.ir.Nodes[cn.Arg1].Imm64)
					if d >= -256 && d <= 255 && d != 0 {
						knid = cid
						delta = d
						break
					}
				}
			}
		}
		switch cn.Op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow,
			irGlobalSet, irSpillGap, irReloadGap, irCopy, irUnreachable:
			return false
		}
		if usesBase(cn.Arg0) || usesBase(cn.Arg1) || usesBase(cn.Arg2) {
			return false
		}
		if !cn.Remat && cn.PhysReg == pReg {
			return false
		}
	}
	if knid == railIRNoVal {
		return false
	}
	a := e.f.a
	e.curEmitNode = nid
	if nd.Op == irLoad {
		if isFloat {
			d := e.destFP(nd, 1)
			a.FLdrPost(d, Reg(pReg), int32(delta), sub == irMemF64)
			e.clobberGP(Reg(pReg))
			e.commitFP(nd, d)
		} else {
			signed, wide := irMemSignedWide(sub)
			if nd.Typ == t2.MtI64 && (sub == irMemI8S || sub == irMemI16S) {
				wide = true
			}
			d := e.destGP(nd, X1)
			a.LdrPost(d, Reg(pReg), int32(delta), size, signed, wide)
			e.clobberGP(Reg(pReg))
			e.clobberGP(d)
			e.commitGP(nd, d)
		}
	} else {
		vn := &e.ir.Nodes[nd.Arg1]
		if vn.Op.IsConst() && vn.Imm64 == 0 {
			a.StrPost(Reg(pReg), int32(delta), a64.XZR, size)
		} else if isFloat {
			v := e.loadFP(nd.Arg1, 1)
			a.FStrPost(Reg(pReg), int32(delta), v, sub == irMemF64)
		} else {
			v := e.loadGP(nd.Arg1, X1)
			a.StrPost(Reg(pReg), int32(delta), v, size)
		}
		e.clobberGP(Reg(pReg))
	}
	e.markSkipped(knid)
	return true
}

// tryEmitLoadPairLookahead pairs an irLoad at b.nodes[ni] with a same-base
// adjacent-offset irLoad up to 4 pure ALU nodes later into a single ARM64 LDP.
func (e *irEmitter) tryEmitLoadPairLookahead(b *irBlock, ni int, nid uint16) bool {
	n1 := &e.ir.Nodes[nid]
	if !e.f.guardMode && (n1.Op != irLoad || (n1.Sub&irMemFlagMask) != irMemHostBaseFlag) {
		return false
	}
	if n1.Dead || e.fused[nid] || e.isSkipped(nid) || (n1.Op != irLoad && n1.Op != irGCV6StructGet) || n1.PhysReg == t2.RegNone {
		return false
	}
	if n1.Op == irLoad {
		flags := n1.Sub & irMemFlagMask
		if flags != 0 && flags != irMemHostBaseFlag && flags != irMemConstBaseFlag {
			return false
		}
	}
	baseReg := e.ir.Nodes[n1.Arg0].PhysReg
	arg2Reg := t2.RegNone
	if n1.Op == irLoad && n1.Sub&irMemConstBaseFlag != 0 && n1.Arg2 != railIRNoVal {
		arg2Reg = e.ir.Nodes[n1.Arg2].PhysReg
	}
	var interGP, interFP regMask
	markNodeReg := func(id uint16) {
		if id == railIRNoVal || int(id) >= len(e.ir.Nodes) {
			return
		}
		un := &e.ir.Nodes[id]
		if un.PhysReg != t2.RegNone {
			if irIsFPBank(un.Typ) {
				interFP = interFP.add(Reg(un.PhysReg))
			} else {
				interGP = interGP.add(Reg(un.PhysReg))
			}
		} else if un.Remat && !un.Op.IsConst() {
			if un.Arg0 != railIRNoVal && int(un.Arg0) < len(e.ir.Nodes) {
				if br := e.ir.Nodes[un.Arg0].PhysReg; Reg(br) != regNone {
					interGP = interGP.add(Reg(br))
				}
			}
		} else if ah := e.ir.AltHomeOf(id); ah.Kind != irAltNone {
			if ah.Kind == irAltHi32 {
				interGP = interGP.add(Reg(ah.Reg))
			} else {
				interFP = interFP.add(Reg(ah.Reg))
			}
		}
	}
	seenLive := 0
	for nk := ni + 1; nk < len(b.Nodes) && seenLive < 16; nk++ {
		cid := b.Nodes[nk]
		cn := &e.ir.Nodes[cid]
		if cn.Dead || cn.Op == irParam || cn.Op == irPhi || cn.Op == irNop {
			continue
		}
		if cn.Op == n1.Op && !e.fused[cid] && !e.isSkipped(cid) && !cn.Remat && cn.Arg0 == n1.Arg0 && cn.PhysReg != t2.RegNone && cn.PhysReg != n1.PhysReg {
			busy := false
			if irIsFPBank(cn.Typ) {
				busy = interFP.has(Reg(cn.PhysReg))
			} else {
				busy = interGP.has(Reg(cn.PhysReg)) || e.ir.IsLo32Protected(cn.PhysReg, n1.Pos)
			}
			// On Apple Silicon / ARM64, fusing two scalar loads into LDP inside a loop
			// when the same loop stores to either slot with an unpaired STR triggers a
			// severe ~15-cycle store-to-load forwarding stall on every iteration.
			if !busy && b.LoopDepth > 0 && n1.Op == irLoad {
				hasUnpairedStore := func(blk *irBlock) bool {
					for _, snid := range blk.Nodes {
						sn := &e.ir.Nodes[snid]
						if !sn.Dead && sn.Op == irStore && sn.Arg0 == n1.Arg0 && (sn.Imm32 == n1.Imm32 || sn.Imm32 == cn.Imm32) {
							return true
						}
					}
					return false
				}
				if hasUnpairedStore(b) {
					busy = true
				} else {
					for _, pid := range b.Preds {
						if int(pid) < len(e.ir.Blocks) && e.ir.Blocks[pid].LoopDepth >= b.LoopDepth && hasUnpairedStore(&e.ir.Blocks[pid]) {
							busy = true
							break
						}
					}
				}
			}
			if !busy && e.tryEmitLoadStorePair(nid, cid) {
				e.markSkipped(cid)
				return true
			}
		}
		if e.isSkipped(cid) {
			continue
		}
		if !cn.Op.IsPure() && !(cn.Op == irLoad && n1.Op == irLoad) && !(cn.Op == irGCV6StructGet && n1.Op == irGCV6StructGet && cn.Arg0 == n1.Arg0) {
			return false
		}
		if !cn.Remat && !irIsFPBank(cn.Typ) {
			if Reg(baseReg) != regNone && cn.PhysReg == baseReg {
				return false
			}
			if Reg(arg2Reg) != regNone && cn.PhysReg == arg2Reg {
				return false
			}
		}
		markNodeReg(cid)
		markNodeReg(cn.Arg0)
		markNodeReg(cn.Arg1)
		markNodeReg(cn.Arg2)
		if !cn.Remat && !e.fused[cid] {
			seenLive++
		}
	}
	return false
}

// tryEmitStorePairLookahead pairs an irStore or irGCV6StructSet at b.nodes[ni]
// with a later store on the same base and adjacent displacement separated only
// by pure ALU ops whose outputs are not needed by the second store.
func (e *irEmitter) tryEmitStorePairLookahead(b *irBlock, ni int, nid uint16) bool {
	n1 := &e.ir.Nodes[nid]
	if !e.f.guardMode && (n1.Op != irStore || (n1.Sub&irMemFlagMask) != irMemHostBaseFlag) {
		return false
	}
	if n1.Dead || e.fused[nid] || e.isSkipped(nid) || (n1.Op != irStore && n1.Op != irGCV6StructSet) {
		return false
	}
	if n1.Op == irStore {
		flags := n1.Sub & irMemFlagMask
		if flags != 0 && flags != irMemHostBaseFlag && flags != irMemConstBaseFlag {
			return false
		}
	} else if n1.Sub&irMemRefBarrierFlag != 0 {
		return false
	}
	var interDefs [12]uint16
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
	var skippedStores [8]struct{ off, end uint32 }
	nSkippedStores := 0
	n1Flags := n1.Sub & irMemFlagMask
	n1W := uint32(irMemSizeBytes(n1.Sub &^ irMemFlagMask))
	for nk := ni + 1; nk < len(b.Nodes) && seenLive < 10; nk++ {
		cid := b.Nodes[nk]
		cn := &e.ir.Nodes[cid]
		if cn.Dead || cn.Op == irParam || cn.Op == irPhi || cn.Op == irNop || e.isSkipped(cid) {
			continue
		}
		if cn.Op == n1.Op && !e.fused[cid] && cn.Arg0 == n1.Arg0 {
			cFlags := cn.Sub & irMemFlagMask
			cW := uint32(irMemSizeBytes(cn.Sub &^ irMemFlagMask))
			cOverlap := false
			for si := 0; si < nSkippedStores; si++ {
				if cn.Imm32 < skippedStores[si].end && skippedStores[si].off < cn.Imm32+cW {
					cOverlap = true
					break
				}
			}
			if !cOverlap && !isInterDef(cn.Arg1) && e.tryEmitLoadStorePair(nid, cid) {
				e.markSkipped(cid)
				return true
			}
			if n1.Op == irStore && (n1Flags == 0 || n1Flags == irMemHostBaseFlag) && cFlags == n1Flags &&
				nSkippedStores < len(skippedStores) &&
				(cn.Imm32 >= n1.Imm32+n1W || n1.Imm32 >= cn.Imm32+cW) {
				skippedStores[nSkippedStores] = struct{ off, end uint32 }{cn.Imm32, cn.Imm32 + cW}
				nSkippedStores++
				continue
			}
			return false
		}
		if !cn.Op.IsPure() {
			return false
		}
		if nDefs >= len(interDefs) {
			return false
		}
		interDefs[nDefs] = cid
		nDefs++
		if !cn.Remat && !e.fused[cid] {
			seenLive++
		}
	}
	return false
}

func (e *irEmitter) emitLoad(nd *irNode) {
	a := e.f.a
	sub := nd.Sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	var base Reg
	var disp int32
	var useIdx bool
	var idxReg Reg
	if nd.Sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.Arg0, X16)
		disp = int32(nd.Imm32)
	} else if nd.Sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.Arg2, X16)
		idxReg = e.loadGP(nd.Arg0, X1)
		useIdx = true
	} else {
		base, disp, useIdx, idxReg = e.emitMemBase(nd.Arg0, nd.Imm32, size, sub)
	}
	if sub >= irMemV128 {
		coldEmitV128LoadHook(e, nd, sub, base, disp, useIdx, idxReg)
		return
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		if useIdx {
			if nd.Sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, f64)
			}
		} else {
			if !irArm64OffEncodable(sub, uint32(disp)) {
				e.clobberX16()
			}
			a.FLoadDisp(d, base, disp, f64)
		}
		e.commitFP(nd, d)
		return
	}
	signed, wide := irMemSignedWide(sub)
	if nd.Typ == t2.MtI64 && (sub == irMemI8S || sub == irMemI16S) {
		wide = true
	}
	d := e.destGP(nd, X1)
	if useIdx {
		if nd.Sub&irMemScaledIdxFlag != 0 {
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
	sub := nd.Sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	var base Reg
	var disp int32
	var useIdx bool
	var idxReg Reg
	if nd.Sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.Arg0, X16)
		disp = int32(nd.Imm32)
	} else if nd.Sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.Arg2, X16)
		idxReg = e.loadGP(nd.Arg0, X1)
		useIdx = true
	} else {
		base, disp, useIdx, idxReg = e.emitMemBase(nd.Arg0, nd.Imm32, size, sub)
	}
	if sub == irMemV128 {
		coldEmitV128StHook(e, nd, base, disp, useIdx, idxReg)
		return
	}
	if sub == irMemF32 || sub == irMemF64 || sub == irMemV128Store64 {
		if vn := &e.ir.Nodes[nd.Arg1]; sub == irMemV128Store64 || !(vn.Op.IsConst() && vn.Imm64 == 0) {
			f64 := sub != irMemF32
			v := e.loadFP(nd.Arg1, 15)
			if useIdx {
				if nd.Sub&irMemScaledIdxFlag != 0 {
					a.FStrIdxUXTWScaled(v, base, idxReg, f64)
				} else {
					a.FStrIdxUXTW(v, base, idxReg, f64)
				}
			} else {
				if !irArm64OffEncodable(sub, uint32(disp)) {
					e.clobberX16()
				}
				a.FStoreDisp(base, disp, v, f64)
			}
			return
		}
	}
	var v Reg
	if vn := &e.ir.Nodes[nd.Arg1]; vn.Op.IsConst() && vn.Imm64 == 0 {
		v = a64.XZR
	} else {
		scratch := X1
		if base == X1 || (useIdx && idxReg == X1) {
			scratch = X17
		}
		v = e.loadGP(nd.Arg1, scratch)
	}
	if useIdx {
		if nd.Sub&irMemScaledIdxFlag != 0 {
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
	if e.ir.HasCrossCallV128 && nf > 0 {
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
	if e.ir.HasCrossCallV128 && nf > 0 {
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

func (e *irEmitter) emitTailCall(nd *irNode) {
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()
	a := e.f.a
	if nd.Sub == 2 || nd.Sub == 3 {
		// Wrapper-ABI tail call (Sub == 2: direct offset-0 wrapper, Sub == 3: return_call_ref).
		nArgs := nd.Arg1
		if nd.Sub == 3 {
			nArgs--
		}
		a.MovReg64(X17, linMemReg)
		e.f.leaDisp(X17, X17, -int32(abi.TailArgsOffset), true)
		for i := uint16(0); i < nArgs; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := int32(i) * 8
			if aNd.Typ.IsFloat() {
				r := e.loadFP(argV, 1)
				a.FStoreDisp(X17, off, r, aNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(argV, X16)
				e.f.st64(X17, off, r)
			}
		}
		if nd.Sub == 3 {
			refV := e.ir.ExtraArgs[nd.Arg0+nArgs]
			rRef := e.loadGP(refV, X16)
			if rRef != X16 {
				a.MovReg64(X16, rRef)
			}
			e.f.trapIfZero(X16, true, true, trapIndirectOOB)
			// All arguments are now staged in [linMem-TailArgsOffset]; X0..X15 are free.
			a.Load64(X17, X16, runtime.TableEntryCodePtrOffset)
			e.f.trapIfZero(X17, true, true, trapIndirectOOB)
			a.Load64(X10, X16, runtime.TableEntryHomeLinMemOffset)
			a.LsrImm(X13, X10, abi.FuncRefEntryTagShift, false)
			e.f.cmpImm(X13, uint32(abi.FuncRefInternalTagValue), true)
			notInternal := a.Bcond(condNE)
			e.f.ld32(X16, X17, -4)
			a.Sub64(X17, X17, X16)
			e.f.patchBranch19(notInternal, a.Len())
		}
		e.f.storeModuleGlobals(X16)
		a.MovReg64(X0, linMemReg)
		e.f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
		a.MovReg64(X1, linMemReg)
		e.f.ld64(X2, linMemReg, -int32(abi.TrapCellPtrOffset))
		e.f.ld64(X3, SP, e.wrapperResPtrOff)
		e.f.emitCalleeRestoreEpilogue()
		if e.frameSize > 0 {
			if e.frameSize <= 4095 {
				a.AddImm64(SP, SP, uint32(e.frameSize))
			} else {
				a.MovImm64(X16, uint64(e.frameSize))
				a.AddSPReg(X16)
			}
		}
		if e.f.makesCalls && !e.shrinkWrapCalls {
			a.LdpPost(FP, LR, SP, 16)
		}
		if nd.Sub == 3 {
			a.Br(X17)
			return
		}
		brOff := a.Branch()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(brOff),
			target:   nd.Imm32,
			internal: false,
		})
		return
	}
	callMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(callMark)
	nArgs := nd.Arg1
	if nd.Sub == 1 {
		nArgs--
	}
	gpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nd.Arg1))
	fpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nArgs))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nArgs; i++ {
		argV := e.ir.ExtraArgs[nd.Arg0+i]
		aNd := &e.ir.Nodes[argV]
		src := e.valLoc(argV)
		if aNd.Typ.IsFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: machineType(aNd.Typ)}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: machineType(aNd.Typ)}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	if nd.Sub == 1 {
		refV := e.ir.ExtraArgs[nd.Arg0+nArgs]
		gpMoves = append(gpMoves, irParMove{
			dst: irMoveLoc{kind: irLocReg, reg: X9, typ: mtI64},
			src: e.valLoc(refV),
		})
	}
	e.emitParallelMoves(gpMoves, false)
	e.emitParallelMoves(fpMoves, true)
	if nd.Sub == 1 {
		e.f.trapIfZero(X9, true, true, trapIndirectOOB)
		a.Load64(X17, X9, runtime.TableEntryCodePtrOffset)
		e.f.trapIfZero(X17, true, true, trapIndirectOOB)
	}
	e.f.emitCalleeRestoreEpilogue()
	if e.frameSize > 0 {
		if e.frameSize <= 4095 {
			a.AddImm64(SP, SP, uint32(e.frameSize))
		} else {
			a.MovImm64(X16, uint64(e.frameSize))
			a.AddSPReg(X16)
		}
	}
	if e.f.makesCalls && !e.shrinkWrapCalls {
		a.LdpPost(FP, LR, SP, 16)
	}
	if nd.Sub == 1 {
		a.Br(X17)
		return
	}
	brOff := a.Branch()
	e.f.relocs = append(e.f.relocs, callReloc{
		at:       uint32(brOff),
		target:   nd.Imm32,
		internal: true,
	})
}

func (e *irEmitter) emitMultiReturn(nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	a := e.f.a
	if e.wrapperABI {
		for i := uint16(0); i < nd.Arg1; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := int32(i) * 8
			if aNd.Typ.IsFloat() {
				r := e.loadFP(argV, 1)
				e.f.ld64(X16, SP, e.wrapperResPtrOff)
				a.FStoreDisp(X16, off, r, aNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(argV, X1)
				e.f.ld64(X16, SP, e.wrapperResPtrOff)
				e.f.st64(X16, off, r)
			}
		}
		return
	}
	retMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(retMark)
	gpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nd.Arg1))
	fpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nd.Arg1))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nd.Arg1; i++ {
		argV := e.ir.ExtraArgs[nd.Arg0+i]
		aNd := &e.ir.Nodes[argV]
		src := e.valLoc(argV)
		if aNd.Typ.IsFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: machineType(aNd.Typ)}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: machineType(aNd.Typ)}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	e.emitParallelMoves(gpMoves, false)
	e.emitParallelMoves(fpMoves, true)
}

func (e *irEmitter) collectCallResults(nid uint16, nd *irNode) ([4]uint16, int) {
	var res [4]uint16
	res[0] = nid
	res[1], res[2], res[3] = railIRNoVal, railIRNoVal, railIRNoVal
	calleeFT, ok := e.f.m.LocalFuncType(int(nd.Imm32))
	if !ok || len(calleeFT.Results) <= 1 {
		if nd.Typ != t2.MtNone {
			return res, 1
		}
		return res, 0
	}
	rN := len(calleeFT.Results)
	b := &e.ir.Blocks[nd.Block]
	for _, bidNode := range b.Nodes {
		rn := &e.ir.Nodes[bidNode]
		if rn.Op == irResult && rn.Arg0 == nid && int(rn.Sub) < rN {
			res[rn.Sub] = bidNode
		}
	}
	return res, rN
}

func (e *irEmitter) emitCall(nid uint16, nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	var saveGP, saveFP regMask
	if ci, ok := e.ir.CallSiteByNode(nid); ok {
		saveGP = regMask(e.ir.CallSites[ci].SaveGP)
		saveFP = regMask(e.ir.CallSites[ci].SaveFP)
	}
	e.emitCallerSave(saveGP, saveFP)

	if nd.Sub == 1 {
		// Wrapper-ABI direct call (callee has > 8 GP or > 8 FP params):
		// stage args in [SP + wrapperArgBase], sync module globals, call offset 0,
		// reload module globals, and load result from [SP + wrapperResOff].
		a := e.f.a
		for i := uint16(0); i < nd.Arg1; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := e.wrapperArgBase + int32(i)*8
			if aNd.Typ.IsFloat() {
				r := e.loadFP(argV, 1)
				a.FStoreDisp(SP, off, r, aNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(argV, X1)
				e.f.st64(SP, off, r)
			}
		}
		if len(e.modGlobals) > 0 {
			e.f.storeModuleGlobals(X9)
		}
		a.LeaSP(X0, e.wrapperArgBase)
		a.LeaSP(X3, e.wrapperResOff)
		a.MovReg64(X1, linMemReg)
		e.f.ld64(X2, linMemReg, -int32(abi.TrapCellPtrOffset))
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberX16()
		blOff := a.Bl()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(blOff),
			target:   nd.Imm32,
			internal: false,
		})
		if e.f.gcFrameRoots != nil {
			coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
		}
		if e.f.gcDisableLegacyHandleCast {
			e.f.emitLoadV6GCRegs()
		}
		if len(e.modGlobals) > 0 {
			e.f.deriveModuleGlobals()
		}
		e.emitCallerRestore(saveGP, saveFP)
		resIDs, rN := e.collectCallResults(nid, nd)
		for k := 0; k < rN; k++ {
			rID := resIDs[k]
			if rID == railIRNoVal {
				continue
			}
			rNd := &e.ir.Nodes[rID]
			if rNd.Typ == t2.MtNone || rNd.Dead {
				continue
			}
			off := e.wrapperResOff + int32(k)*8
			if rNd.Typ.IsFloat() {
				d := e.destFP(rNd, 1)
				a.FLoadDisp(d, SP, off, rNd.Typ == t2.MtF64)
				e.commitFP(rNd, d)
			} else {
				d := e.destGP(rNd, X16)
				e.f.ld64(d, SP, off)
				e.commitGP(rNd, d)
			}
		}
		return
	}

	callMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(callMark)
	gpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nd.Arg1))
	fpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nd.Arg1))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nd.Arg1; i++ {
		argV := e.ir.ExtraArgs[nd.Arg0+i]
		aNd := &e.ir.Nodes[argV]
		src := e.valLoc(argV)
		if aNd.Typ.IsFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: machineType(aNd.Typ)}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: machineType(aNd.Typ)}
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
		target:   nd.Imm32,
		internal: true,
	})
	if e.f.gcFrameRoots != nil {
		coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
	}
	if e.shrinkWrapCalls {
		e.f.a.LdpPost(FP, LR, SP, 16)
	}

	resIDs, rN := e.collectCallResults(nid, nd)
	if rN == 1 {
		if nd.Typ != t2.MtNone && !nd.Dead {
			if nd.Typ.IsFloat() {
				d := e.destFP(nd, 0)
				if d != 0 {
					e.f.a.FmovReg(d, 0, nd.Typ == t2.MtF64)
				}
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, X0)
				if d != X0 {
					if nd.Typ == t2.MtI64 {
						e.f.a.MovReg64(d, X0)
					} else {
						e.f.a.MovReg32(d, X0)
					}
				}
				e.commitGP(nd, d)
			}
		}
	} else if rN > 1 {
		calleeFT, _ := e.f.m.LocalFuncType(int(nd.Imm32))
		var gpRetBuf [4]irParMove
		var fpRetBuf [4]irParMove
		gpRet := gpRetBuf[:0]
		fpRet := fpRetBuf[:0]
		gpIdx, fpIdx := 0, 0
		for k := 0; k < rN; k++ {
			mt := t2.MachineTypeOf(calleeFT.Results[k])
			isF := mt.IsFloat()
			var retReg Reg
			if isF {
				retReg = fpArgRegs[fpIdx]
				fpIdx++
			} else {
				retReg = intArgRegs[gpIdx]
				gpIdx++
			}
			rID := resIDs[k]
			if rID == railIRNoVal {
				continue
			}
			rNd := &e.ir.Nodes[rID]
			if rNd.Dead {
				continue
			}
			if rNd.PhysReg == t2.RegNone {
				if isF {
					e.commitFP(rNd, retReg)
				} else {
					e.commitGP(rNd, retReg)
				}
			} else {
				src := irMoveLoc{kind: irLocReg, reg: retReg, typ: machineType(mt)}
				dst := irMoveLoc{kind: irLocReg, reg: Reg(rNd.PhysReg), typ: machineType(mt)}
				if isF {
					fpRet = append(fpRet, irParMove{dst: dst, src: src})
				} else {
					gpRet = append(gpRet, irParMove{dst: dst, src: src})
				}
			}
		}
		e.emitParallelMoves(gpRet, false)
		e.emitParallelMoves(fpRet, true)
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) emitCallIndirect(nid uint16, nd *irNode) {
	e.clobberX16()
	defer e.clobberX16()
	e.clobberFlags()
	var saveGP, saveFP regMask
	if ci, ok := e.ir.CallSiteByNode(nid); ok {
		saveGP = regMask(e.ir.CallSites[ci].SaveGP)
		saveFP = regMask(e.ir.CallSites[ci].SaveFP)
	}
	e.emitCallerSave(saveGP, saveFP)
	a := e.f.a
	typeIdx := nd.Imm32
	canon, _ := e.ir.CachedTypeKey(e.f.m, typeIdx)
	nArgs := nd.Arg1 - 1
	idxVal := e.ir.ExtraArgs[nd.Arg0+nArgs]

	if nd.Sub == 1 || nd.Sub == 2 || nd.Sub == 3 {
		if nd.Sub == 3 {
			// Wrapper-ABI local table 0 call_indirect: bounds, null, sig, then step back
			// from regABI internal entry to offset-0 wrapper if tagged internal.
			// Load index into X17 BEFORE loading the table descriptor into X16,
			// because rematerialized indices may use X16 as scratch.
			idxNd := &e.ir.Nodes[idxVal]
			isTbl64 := idxNd.Typ == t2.MtI64
			if idxNd.PhysReg != t2.RegNone {
				if isTbl64 {
					a.MovReg64(X17, Reg(idxNd.PhysReg))
				} else {
					a.MovReg32(X17, Reg(idxNd.PhysReg))
				}
			} else if idxNd.Op.IsConst() {
				if isTbl64 {
					e.loadImmGP(X17, idxNd.Imm64, true)
				} else {
					a.MovImm32(X17, int32(idxNd.Imm64))
				}
			} else if idxNd.Remat {
				e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
			} else if ah := e.ir.AltHomeOf(idxVal); ah.Kind != irAltNone {
				e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
			} else if isTbl64 {
				a.Load64(X17, SP, uint32(e.spillOff(idxNd.HomeSlot)))
			} else {
				a.Load32(X17, SP, uint32(e.spillOff(idxNd.HomeSlot)))
			}
			e.f.loadTableDescriptor(X16, 0)
			a.Load32(LR, X16, 0)
			if isTbl64 {
				a.CmpReg64(X17, LR)
			} else {
				a.CmpReg32(X17, LR)
			}
			e.f.trapIf(condAE, trapIndirectOOB)
			a.AddShifted(X16, X16, X17, 5, false)
			a.Load64(X17, X16, 8)
			e.f.trapIfZero(X17, true, true, trapIndirectOOB)
			skipSig := e.f.immutableTableTyped && e.f.immutableTableType == canon
			if !skipSig {
				a.Load64(LR, X16, 8+runtime.TableEntrySigKeyOffset)
				e.loadImmGP(X17, canon, true)
				a.CmpReg64(LR, X17)
				e.f.trapIf(condNE, trapIndirectSig)
			}
			a.Load64(LR, X16, 8)
			a.Load64(X17, X16, 24)
			a.LsrImm(X17, X17, abi.FuncRefEntryTagShift, false)
			e.f.cmpImm(X17, uint32(abi.FuncRefInternalTagValue), true)
			notInternal := a.Bcond(condNE)
			e.f.ld32(X16, LR, -4)
			a.Sub64(LR, LR, X16)
			e.f.patchBranch19(notInternal, a.Len())
		} else {
			// call_ref (v6 strictly internal funcref): idxVal holds the TableEntry* (0 = null).
			rRef := e.loadGP(idxVal, X16)
			if e.ir.Nodes[idxVal].RefKind != 2 && e.ir.Nodes[idxVal].RefKind != 3 {
				e.f.trapIfZero(rRef, true, true, trapIndirectOOB)
			}
			e.f.ld64(LR, rRef, runtime.TableEntryCodePtrOffset)
			if nd.Sub == 2 {
				e.f.trapIfZero(LR, true, true, trapIndirectOOB)
				// If the descriptor points to a regABI internal entry, step back to its offset-0 adapter.
				a.Load64(X17, rRef, runtime.TableEntryHomeLinMemOffset)
				a.LsrImm(X17, X17, abi.FuncRefEntryTagShift, false)
				e.f.cmpImm(X17, uint32(abi.FuncRefInternalTagValue), true)
				notInternal := a.Bcond(condNE)
				e.f.ld32(X16, LR, -4)
				a.Sub64(LR, LR, X16)
				e.f.patchBranch19(notInternal, a.Len())
			}
		}
		if nd.Sub == 2 || nd.Sub == 3 {
			// Wrapper-ABI indirect/call_ref: stage args in e.wrapperArgBase, call Entry(X0=&args, X1=linMem, X2=trap, X3=&res).
			for i := uint16(0); i < nArgs; i++ {
				argV := e.ir.ExtraArgs[nd.Arg0+i]
				aNd := &e.ir.Nodes[argV]
				off := e.wrapperArgBase + int32(i)*8
				if aNd.Typ.IsFloat() {
					r := e.loadFP(argV, 1)
					a.FStoreDisp(SP, off, r, aNd.Typ == t2.MtF64)
				} else {
					r := e.loadGP(argV, X1)
					e.f.st64(SP, off, r)
				}
			}
			if len(e.modGlobals) > 0 {
				e.f.storeModuleGlobals(X9)
			}
			a.LeaSP(X0, e.wrapperArgBase)
			a.LeaSP(X3, e.wrapperResOff)
			a.MovReg64(X1, linMemReg)
			e.f.ld64(X2, linMemReg, -int32(abi.TrapCellPtrOffset))
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberX16()
			a.MovReg64(X17, LR)
			a.Blr(X17)
			if e.f.gcFrameRoots != nil {
				coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
			}
			if e.f.gcDisableLegacyHandleCast {
				e.f.emitLoadV6GCRegs()
			}
			if len(e.modGlobals) > 0 {
				e.f.deriveModuleGlobals()
			}
			e.emitCallerRestore(saveGP, saveFP)
			if nd.Typ != t2.MtNone && !nd.Dead {
				if nd.Typ.IsFloat() {
					d := e.destFP(nd, 1)
					a.FLoadDisp(d, SP, e.wrapperResOff, nd.Typ == t2.MtF64)
					e.commitFP(nd, d)
				} else {
					d := e.destGP(nd, X16)
					e.f.ld64(d, SP, e.wrapperResOff)
					e.commitGP(nd, d)
				}
			}
			return
		}
	} else {
		// 1. Load index into X17 BEFORE loading the table descriptor into X16,
		// because rematerialized indices may use X16 as scratch.
		idxNd := &e.ir.Nodes[idxVal]
		isTbl64 := idxNd.Typ == t2.MtI64
		if idxNd.PhysReg != t2.RegNone {
			if isTbl64 {
				a.MovReg64(X17, Reg(idxNd.PhysReg))
			} else {
				a.MovReg32(X17, Reg(idxNd.PhysReg))
			}
		} else if idxNd.Op.IsConst() {
			if isTbl64 {
				e.loadImmGP(X17, idxNd.Imm64, true)
			} else {
				a.MovImm32(X17, int32(idxNd.Imm64))
			}
		} else if idxNd.Remat {
			e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
		} else if ah := e.ir.AltHomeOf(idxVal); ah.Kind != irAltNone {
			e.loadMoveSrcToGP(X17, e.valLoc(idxVal))
		} else if isTbl64 {
			a.Load64(X17, SP, uint32(e.spillOff(idxNd.HomeSlot)))
		} else {
			a.Load32(X17, SP, uint32(e.spillOff(idxNd.HomeSlot)))
		}
		e.f.loadTableDescriptor(X16, 0)

		// 2. Table bounds check (LR is saved in prologue and clobbered by BLR anyway).
		a.Load32(LR, X16, 0)
		if isTbl64 {
			a.CmpReg64(X17, LR)
		} else {
			a.CmpReg32(X17, LR)
		}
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
			} else if e.f.immutableTableTypeKeyBits(nd.Imm32, canon) == 8 {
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
	ciMark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(ciMark)
	gpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nArgs))
	fpMoves := irArenaCap[irParMove](e.ir.TmpSlab, int(nArgs))
	gpIdx, fpIdx := 0, 0
	for i := uint16(0); i < nArgs; i++ {
		argV := e.ir.ExtraArgs[nd.Arg0+i]
		aNd := &e.ir.Nodes[argV]
		src := e.valLoc(argV)
		if aNd.Typ.IsFloat() {
			dst := irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: machineType(aNd.Typ)}
			fpMoves = append(fpMoves, irParMove{dst: dst, src: src})
			fpIdx++
		} else {
			dst := irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: machineType(aNd.Typ)}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	e.emitParallelMoves(gpMoves, false)
	e.emitParallelMoves(fpMoves, true)
	e.clobberScratchGP()
	e.clobberScratchFP()

	monoLocal := int(int64(nd.Imm64))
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
	if e.f.gcFrameRoots != nil {
		coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
	}

	if nd.Typ != t2.MtNone && !nd.Dead {
		if nd.Typ.IsFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				a.FmovReg(d, 0, nd.Typ == t2.MtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, X0)
			if d != X0 {
				if nd.Typ == t2.MtI64 {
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
	e.coldStubs = t2.SlabAppendOne(e.ir.TmpSlab, e.coldStubs, irColdEdgeStub{pred: pred, succ: succ})
	return idx
}

func (e *irEmitter) canTailDupBrTable(bid, dstID uint16) bool {
	if e.inPrefixFast || dstID == bid || dstID == railIRNoBlock || dstID == e.scalarLoopHdr || len(e.ir.Nodes) > 3000 || e.ir.HasGCAlloc || e.f.moduleEH {
		return false
	}
	dst := &e.ir.Blocks[dstID]
	if dst.Term != irTermBrTable || dst.TermCond == railIRNoVal || dst.TableCount < 8 || dst.TableCount > 256 {
		return false
	}
	if len(dst.Preds) < 4 || len(dst.Preds) > 64 {
		return false
	}
	live := 0
	for _, nid := range dst.Nodes {
		nd := &e.ir.Nodes[nid]
		if nd.Dead || nd.Remat || e.fused[nid] || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop {
			continue
		}
		switch nd.Op {
		case irCall, irCallIndirect, irTailCall, irMemGrow, irMemCopy, irMemFill, irThrow,
			irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6StructSet, irSpillGap, irReloadGap, irReturn:
			return false
		}
		live++
		if live > 12 {
			return false
		}
	}
	return true
}

func (e *irEmitter) emitBlockTerminator(ri int, bid uint16) {
	e.lastFallthroughBlk = railIRNoBlock
	a := e.f.a
	b := &e.ir.Blocks[bid]
	nextBlk := railIRNoBlock
	if ri+1 < len(e.ir.RPO) {
		nextBlk = e.ir.RPO[ri+1]
		if e.inPrefixFast && int(nextBlk) < len(e.prefixBlockMask) && !e.prefixBlockMask[nextBlk] {
			nextBlk = railIRNoBlock
		}
	}

	switch b.Term {
	case irTermJump:
		e.emitEdgeMoves(bid, b.Succ0)
		if b.Succ0 != nextBlk {
			if e.canTailDupBrTable(bid, b.Succ0) {
				dst := &e.ir.Blocks[b.Succ0]
				e.clobberX16()
				e.clobberScratchGP()
				e.clobberScratchFP()
				e.clobberFlags()
				e.checked64Len = 0
				e.emitBlockNodes(dst)
				e.curEmitNode = railIRNoVal
				e.curEmitBlk = nil
				e.curEmitIdx = -1
				e.emitBlockTerminator(len(e.ir.RPO), b.Succ0)
				return
			}
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), target: b.Succ0, isB19: false, stubIdx: -1,
			})
		} else {
			e.lastFallthroughBlk = nextBlk
		}

	case irTermBranch:
		e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, b.Succ0, e.gpMoves0[:0], e.fpMoves0[:0])
		e.gpMoves1, e.fpMoves1 = e.collectEdgeMovesInto(bid, b.Succ1, e.gpMoves1[:0], e.fpMoves1[:0])
		tGP, tFP := e.gpMoves0, e.fpMoves0
		fGP, fFP := e.gpMoves1, e.fpMoves1
		hasTakenMoves := len(tGP)+len(tFP) > 0
		hasFallMoves := len(fGP)+len(fFP) > 0

		// Hoist dead-on-exit loop backedge Phi moves before the branch so hot loop
		// latches emit a single conditional branch (`cmp; b.cond hdr`) instead of
		// `b.inv exit; mov; b hdr`.
		canHoistBackedgeMoves := func(exitBlk uint16, gpM, fpM []irParMove) bool {
			if b.TermOvf || !e.ir.Blocks[exitBlk].HasExitLiveIn {
				return false
			}
			// Collect physical registers read by TermCond (including fused compare inputs).
			var condGP, condFP t2.RegMask
			var collectCond func(v uint16, depth int)
			collectCond = func(v uint16, depth int) {
				if v == railIRNoVal || int(v) >= len(e.ir.Nodes) || depth > 4 {
					return
				}
				cn := &e.ir.Nodes[v]
				if cn.PhysReg != t2.RegNone {
					if cn.Typ.IsFPBank() {
						condFP = condFP.Add(cn.PhysReg)
					} else {
						condGP = condGP.Add(cn.PhysReg)
					}
				}
				if int(v) < len(e.fused) && e.fused[v] {
					collectCond(cn.Arg0, depth+1)
					collectCond(cn.Arg1, depth+1)
					collectCond(cn.Arg2, depth+1)
				}
			}
			collectCond(b.TermCond, 0)
			exitGP := e.ir.Blocks[exitBlk].ExitLiveInGP
			exitFP := e.ir.Blocks[exitBlk].ExitLiveInFP
			for _, m := range gpM {
				if m.dst.kind != irLocReg && m.dst.kind != irLocLo32 {
					return false
				}
				r := t2.Reg(m.dst.reg)
				if exitGP.Has(r) || condGP.Has(r) {
					return false
				}
			}
			for _, m := range fpM {
				if m.dst.kind != irLocFPScalar {
					return false
				}
				r := t2.Reg(m.dst.reg)
				if exitFP.Has(r) || condFP.Has(r) {
					return false
				}
			}
			return true
		}
		if e.ir.Blocks[b.Succ0].IsLoopHdr && !e.ir.Blocks[b.Succ1].IsLoopHdr && hasTakenMoves && !hasFallMoves {
			if canHoistBackedgeMoves(b.Succ1, tGP, tFP) {
				e.emitEdgeMovePair(tGP, tFP)
				tGP, tFP, hasTakenMoves = nil, nil, false
			}
		} else if e.ir.Blocks[b.Succ1].IsLoopHdr && !e.ir.Blocks[b.Succ0].IsLoopHdr && hasFallMoves && !hasTakenMoves {
			if canHoistBackedgeMoves(b.Succ0, fGP, fFP) {
				e.emitEdgeMovePair(fGP, fFP)
				fGP, fFP, hasFallMoves = nil, nil, false
			}
		}

		// Helper for single-instruction TBZ/TBNZ (14-bit displacement, ±32KB).
		canB14 := len(e.ir.Nodes) < 800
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
			// Handle fused bit-test chains -> single TBZ/TBNZ:
			//   irI32Eqz(irI32And(x, 1<<k))
			//   irI64Eqz(irI64And(x, 1<<k))
			//   irI32Eqz(irI32WrapI64(irI64And(x, 1<<k)))
			//   irI32WrapI64(irI64And(x, 1<<k))
			if cnd.Op == irI32Eqz && cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0] {
				subN := &e.ir.Nodes[cnd.Arg0]
				if subN.Op == irI32And {
					var srcID uint16
					var mask uint32
					if e.ir.Nodes[subN.Arg1].Op == irConstI32 {
						srcID, mask = subN.Arg0, uint32(e.ir.Nodes[subN.Arg1].Imm64)
					} else if e.ir.Nodes[subN.Arg0].Op == irConstI32 {
						srcID, mask = subN.Arg1, uint32(e.ir.Nodes[subN.Arg0].Imm64)
					}
					if mask != 0 && (mask&(mask-1)) == 0 {
						return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros32(mask)), invert)
					}
				} else if subN.Op == irI32WrapI64 && subN.Arg0 != railIRNoVal && int(subN.Arg0) < len(e.fused) && e.fused[subN.Arg0] {
					andN := &e.ir.Nodes[subN.Arg0]
					if andN.Op == irI64And {
						var srcID uint16
						var mask uint64
						if e.ir.Nodes[andN.Arg1].Op == irConstI64 {
							srcID, mask = andN.Arg0, e.ir.Nodes[andN.Arg1].Imm64
						} else if e.ir.Nodes[andN.Arg0].Op == irConstI64 {
							srcID, mask = andN.Arg1, e.ir.Nodes[andN.Arg0].Imm64
						}
						if mask != 0 && mask <= 0xFFFFFFFF && (mask&(mask-1)) == 0 {
							return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros64(mask)), invert)
						}
					}
				}
				return 0, false
			}
			if cnd.Op == irI64Eqz && cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0] {
				andN := &e.ir.Nodes[cnd.Arg0]
				if andN.Op == irI64And {
					var srcID uint16
					var mask uint64
					if e.ir.Nodes[andN.Arg1].Op == irConstI64 {
						srcID, mask = andN.Arg0, e.ir.Nodes[andN.Arg1].Imm64
					} else if e.ir.Nodes[andN.Arg0].Op == irConstI64 {
						srcID, mask = andN.Arg1, e.ir.Nodes[andN.Arg0].Imm64
					}
					if mask != 0 && (mask&(mask-1)) == 0 {
						return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros64(mask)), invert)
					}
				}
				return 0, false
			}
			if cnd.Op == irI32WrapI64 && cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0] {
				andN := &e.ir.Nodes[cnd.Arg0]
				if andN.Op == irI64And {
					var srcID uint16
					var mask uint64
					if e.ir.Nodes[andN.Arg1].Op == irConstI64 {
						srcID, mask = andN.Arg0, e.ir.Nodes[andN.Arg1].Imm64
					} else if e.ir.Nodes[andN.Arg0].Op == irConstI64 {
						srcID, mask = andN.Arg1, e.ir.Nodes[andN.Arg0].Imm64
					}
					if mask != 0 && mask <= 0xFFFFFFFF && (mask&(mask-1)) == 0 {
						return emitTbz(e.loadGP(srcID, X1), uint8(bits.TrailingZeros64(mask)), !invert)
					}
				}
				return 0, false
			}
			if (cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0]) ||
				(cnd.Arg1 != railIRNoVal && int(cnd.Arg1) < len(e.fused) && e.fused[cnd.Arg1]) {
				return 0, false
			}
			switch cnd.Op {
			case irI32LtS:
				if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
					return emitTbz(e.loadGP(cnd.Arg0, X1), 31, !invert)
				}
			case irI32GeS:
				if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
					return emitTbz(e.loadGP(cnd.Arg0, X1), 31, invert)
				}
			case irI64LtS:
				if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
					return emitTbz(e.loadGP(cnd.Arg0, X1), 63, !invert)
				}
			case irI64GeS:
				if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
					return emitTbz(e.loadGP(cnd.Arg0, X1), 63, invert)
				}
			case irI32And:
				var srcID uint16
				var mask uint32
				if e.ir.Nodes[cnd.Arg1].Op == irConstI32 {
					srcID, mask = cnd.Arg0, uint32(e.ir.Nodes[cnd.Arg1].Imm64)
				} else if e.ir.Nodes[cnd.Arg0].Op == irConstI32 {
					srcID, mask = cnd.Arg1, uint32(e.ir.Nodes[cnd.Arg0].Imm64)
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
		if (b.Succ0 == nextBlk && (!hasFallMoves || e.ir.Blocks[b.Succ1].LoopDepth < b.LoopDepth)) ||
			(e.ir.Blocks[b.Succ0].IsLoopHdr && hasTakenMoves && (!hasFallMoves || !e.ir.Blocks[b.Succ1].IsLoopHdr)) ||
			(e.ir.Blocks[b.Succ1].IsLoopHdr && !hasFallMoves && !e.ir.Blocks[b.Succ0].IsLoopHdr) {
			var at int
			isB14 := false
			if b.TermOvf {
				at = a.Bcond(a64.CondVC)
			} else if e.flagsBoolValid && e.flagsBoolNode == b.TermCond {
				at = a.Bcond(e.flagsBoolCond ^ 1)
			} else if e.fused[b.TermCond] {
				cnd := &e.ir.Nodes[b.TermCond]
				if b14At, ok := tryEmitBitTestBranch(cnd, true); ok {
					at = b14At
					isB14 = true
				} else {
					switch cnd.Op {
					case irI32Eqz:
						if e.flagsBoolValid && e.flagsBoolNode == cnd.Arg0 {
							at = a.Bcond(e.flagsBoolCond)
						} else if int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0] && e.ir.Nodes[cnd.Arg0].Op == irSelect {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						} else {
							at = a.Cbnz32(e.loadGP(cnd.Arg0, X1))
						}
					case irI64Eqz:
						at = a.Cbnz64(e.loadGP(cnd.Arg0, X1))
					case irI32Eq:
						if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
							at = a.Cbnz32(e.loadGP(cnd.Arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI32Ne:
						if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
							at = a.Cbz32(e.loadGP(cnd.Arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI64Eq:
						if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
							at = a.Cbnz64(e.loadGP(cnd.Arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						}
					case irI64Ne:
						if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
							at = a.Cbz64(e.loadGP(cnd.Arg0, X1))
						} else {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						}
					case irV128Unary:
						if cnd.Imm32 == 83 {
							r := e.loadFP(cnd.Arg0, 1)
							e.clobberScratchFP()
							e.clobberGP(X17)
							a.NeonUmaxpS(15, r, r)
							a.FmovToGpr(X17, 15, true)
							at = a.Cbz64(X17)
						} else {
							cc := e.emitCompareToFlags(b.TermCond) ^ 1
							at = a.Bcond(cc)
						}
					default:
						cc := e.emitCompareToFlags(b.TermCond) ^ 1
						at = a.Bcond(cc)
					}
				}
			} else {
				rC := e.loadGP(b.TermCond, X1)
				at = a.Cbz32(rC)
			}
			fallStub := -1
			if hasFallMoves {
				fallStub = e.addColdStub(bid, b.Succ1)
			}
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: at, target: b.Succ1, isB19: !isB14, isB14: isB14, stubIdx: fallStub,
			})
			e.emitEdgeMovePair(tGP, tFP)
			if b.Succ0 != nextBlk {
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: a.Branch(), target: b.Succ0, isB19: false, stubIdx: -1,
				})
			} else {
				e.lastFallthroughBlk = nextBlk
			}
			return
		}

		stubIdx := -1
		if hasTakenMoves {
			stubIdx = e.addColdStub(bid, b.Succ0)
		}
		var at int
		isB14 := false
		if b.TermOvf {
			at = a.Bcond(a64.CondVS)
		} else if e.flagsBoolValid && e.flagsBoolNode == b.TermCond {
			at = a.Bcond(e.flagsBoolCond)
		} else if e.fused[b.TermCond] {
			cnd := &e.ir.Nodes[b.TermCond]
			if b14At, ok := tryEmitBitTestBranch(cnd, false); ok {
				at = b14At
				isB14 = true
			} else {
				switch cnd.Op {
				case irI32Eqz:
					if e.flagsBoolValid && e.flagsBoolNode == cnd.Arg0 {
						at = a.Bcond(e.flagsBoolCond ^ 1)
					} else if int(cnd.Arg0) < len(e.fused) && e.fused[cnd.Arg0] && e.ir.Nodes[cnd.Arg0].Op == irSelect {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					} else {
						at = a.Cbz32(e.loadGP(cnd.Arg0, X1))
					}
				case irI64Eqz:
					at = a.Cbz64(e.loadGP(cnd.Arg0, X1))
				case irI32Eq:
					if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
						at = a.Cbz32(e.loadGP(cnd.Arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					}
				case irI32Ne:
					if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
						at = a.Cbnz32(e.loadGP(cnd.Arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					}
				case irI64Eq:
					if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
						at = a.Cbz64(e.loadGP(cnd.Arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					}
				case irI64Ne:
					if e.ir.Nodes[cnd.Arg1].Op == irConstI64 && e.ir.Nodes[cnd.Arg1].Imm64 == 0 {
						at = a.Cbnz64(e.loadGP(cnd.Arg0, X1))
					} else {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					}
				case irV128Unary:
					if cnd.Imm32 == 83 {
						r := e.loadFP(cnd.Arg0, 1)
						e.clobberScratchFP()
						e.clobberGP(X17)
						a.NeonUmaxpS(15, r, r)
						a.FmovToGpr(X17, 15, true)
						at = a.Cbnz64(X17)
					} else {
						cc := e.emitCompareToFlags(b.TermCond)
						at = a.Bcond(cc)
					}
				default:
					cc := e.emitCompareToFlags(b.TermCond)
					at = a.Bcond(cc)
				}
			}
		} else {
			rC := e.loadGP(b.TermCond, X1)
			at = a.Cbnz32(rC)
		}
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: at, target: b.Succ0, isB19: !isB14, isB14: isB14, stubIdx: stubIdx,
		})
		e.emitEdgeMovePair(fGP, fFP)
		if b.Succ1 != nextBlk {
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), target: b.Succ1, isB19: false, stubIdx: -1,
			})
		} else {
			e.lastFallthroughBlk = nextBlk
		}

	case irTermBrTable:
		e.clobberFlags()
		rIdx := e.loadGP(b.TermCond, X1)
		e.gpMoves0, e.fpMoves0 = e.collectEdgeMovesInto(bid, b.Succ0, e.gpMoves0[:0], e.fpMoves0[:0])
		defGP, defFP := e.gpMoves0, e.fpMoves0
		defStub := -1
		if len(defGP)+len(defFP) > 0 {
			defStub = e.addColdStub(bid, b.Succ0)
		}
		if b.TableCount <= 3 {
			for i := uint32(0); i < b.TableCount; i++ {
				tgt := e.ir.TableTargets[b.TableStart+i]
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
			if b.Succ0 != nextBlk || defStub >= 0 {
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: a.Branch(), target: b.Succ0, isB19: false, stubIdx: defStub,
				})
			}
			break
		}
		if b.TableCount <= 4095 {
			a.CmpImm32(rIdx, b.TableCount)
		} else {
			a.MovImm32(X16, int32(b.TableCount))
			a.CmpReg32(rIdx, X16)
		}
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: a.Bcond(a64.CondCS), target: b.Succ0, isB19: true, stubIdx: defStub,
		})
		adrAt := a.Adr(X16)
		a.LdrswIdxUXTWShift2(X17, X16, rIdx)
		a.Add64(X17, X16, X17)
		a.Br(X17)
		shared := false
		for j := range e.jumpTables {
			if e.jumpTables[j].bid == bid && e.jumpTables[j].tableCount > 0 {
				shared = true
				break
			}
		}
		if shared {
			e.jumpTables = append(e.jumpTables, irJumpTable{
				adrAt:      adrAt,
				bid:        bid,
				tableCount: 0,
			})
			break
		}
		jtIdx := len(e.jumpTables)
		e.jumpTables = append(e.jumpTables, irJumpTable{
			adrAt:      adrAt,
			bid:        bid,
			tableCount: b.TableCount,
		})
		for i := uint32(0); i < b.TableCount; i++ {
			tgt := e.ir.TableTargets[b.TableStart+i]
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
		if b.TermCond != railIRNoVal {
			rNd := &e.ir.Nodes[b.TermCond]
			if rNd.Typ.IsFloat() {
				r := e.loadFP(b.TermCond, 0)
				if r != 0 {
					a.FmovReg(0, r, rNd.Typ == t2.MtF64)
				}
			} else {
				r := e.loadGP(b.TermCond, X0)
				if r != X0 {
					if rNd.Typ == t2.MtI64 {
						a.MovReg64(X0, r)
					} else {
						a.MovReg32(X0, r)
					}
				}
			}
		}
		if e.inPrefixFast {
			a.Ret()
			return
		}
		if nextBlk != railIRNoBlock {
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at: a.Branch(), toEpil: true, stubIdx: -1,
			})
		}

	case irTermTrap:
		tc := uint32(trapUnreachable)
		switch b.TermTrapCode {
		case t2.TrapCastFailure:
			tc = trapCastFailure
		case t2.TrapNullRef:
			tc = trapNullReference
		case t2.TrapDivZero:
			tc = trapDivZero
		}
		e.f.trapAlways(tc)

	case irTermTailCall:
		// OpTailCall already emitted arg setup, frame teardown, and direct branch.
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
		if f.sc != nil && !f.sharedTailAdapterReturn {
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
	if ir.HasAnyCall || ir.HasGCAlloc || f.gcDisableLegacyHandleCast {
		for _, bid := range ir.RPO {
			for _, nid := range ir.Blocks[bid].Nodes {
				nd := &ir.Nodes[nid]
				if !nd.Dead && nd.Op == irGCV6StructSet && nd.Sub&irMemRefBarrierFlag != 0 {
					hasRefBarrier = true
				}
				if !nd.Dead && ((nd.Op == irCall && nd.Sub == 1) || (nd.Op == irCallIndirect && (nd.Sub == 2 || nd.Sub == 3))) {
					hasWrapperCall = true
					nA := int(nd.Arg1)
					if nd.Op == irCallIndirect {
						nA--
					}
					if nA > maxWrapperArgs {
						maxWrapperArgs = nA
					}
				}
			}
		}
	}
	f.makesCalls = len(ir.CallSites) > 0 || ir.HasGCAlloc || hasRefBarrier
	f.compactFrameHeader = true
	f.calleeSaveGP = regMask(ir.UsedCSGP)
	f.calleeSaveFP = regMask(ir.UsedCSFP)
	if totalCS := ir.UsedCSGP.Count() + ir.UsedCSFP.Count(); totalCS > 0 {
		f.calleeSaveBytes = align16(8 * totalCS)
	}
	e.spillBase = int32(f.calleeSaveBytes)
	if ir.HasV128 {
		e.callSaveBase = int32(align16(int(e.spillBase)+8*ir.NumSpillGP) + 16*(ir.NumSpillFP+ir.NumGapSlots))
	} else {
		e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.NumSpillGP+ir.NumSpillFP+ir.NumGapSlots)))
	}
	nextOff := int(e.callSaveBase) + 8*ir.CallSaveSlots
	if e.wrapperABI {
		e.wrapperResPtrOff = int32(nextOff)
		nextOff += 8
	}
	if hasWrapperCall {
		e.wrapperArgBase = int32(align16(nextOff))
		e.wrapperResOff = e.wrapperArgBase + int32(maxWrapperArgs)*8
		nextOff = int(e.wrapperResOff) + 32
	}
	if ir.HasGCAlloc {
		e.coldSaveBase = int32(align16(nextOff))
		if e.coldSaveUsesFullQ() {
			nextOff = int(e.coldSaveBase) + 704
		} else {
			nextOff = int(e.coldSaveBase) + 368
		}
	}
	if f.gcFrameRoots != nil && ir.HasGCAlloc {
		if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > nextOff {
			nextOff = minLocalBytes
		}
	}
	e.frameSize = int32(align16(nextOff))
	if e.frameSize > 16368 {
		return 0, errRailIRFallback
	}
	if f.gcFrameRoots != nil && ir.HasGCAlloc {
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
	if f.makesCalls && !e.wrapperABI && e.frameSize == 0 && !ir.HasAnyLoop && !ir.HasGCAlloc && !hasRefBarrier && f.gcFrameRoots == nil && len(ir.RPO) > 1 {
		entryBlk := ir.RPO[0]
		okSW := true
		hasCall := false
		for _, bid := range ir.RPO {
			for _, nid := range ir.Blocks[bid].Nodes {
				nd := &ir.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case irCall:
					if bid == entryBlk || nd.Sub == 1 {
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
	emitRegParamMoves := func() {
		// 3. Move incoming register-ABI parameters into their allocated locations.
		var pGPBuf, pFPBuf [16]irParMove
		pGP, pFP := pGPBuf[:0], pFPBuf[:0]
		gpIdx, fpIdx := 0, 0
		for i := 0; i < np; i++ {
			mt := mtOf(f.ft.Params[i])
			nid := uint16(i)
			if int(nid) < len(ir.Nodes) && ir.Nodes[nid].Op == irParam && int(ir.Nodes[nid].Imm32) == i && !ir.Nodes[nid].Dead {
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

	emitStandardEntry := func() {
		emitStandardPrologue()
		f.entryTrapEnd = a.Len()
		if e.wrapperABI {
			if len(e.modGlobals) > 0 {
				f.deriveModuleGlobals()
			}
			if f.gcDisableLegacyHandleCast {
				f.emitLoadV6GCRegs()
			}
			// Load incoming wrapper-ABI parameters from [X0 + 8*i] via X16 so loading
			// a param into X0 never clobbers the serArgs pointer.
			a.MovReg64(X16, X0)
			for i := 0; i < np; i++ {
				nid := uint16(i)
				if int(nid) >= len(ir.Nodes) || ir.Nodes[nid].Op != irParam || int(ir.Nodes[nid].Imm32) != i || ir.Nodes[nid].Dead {
					continue
				}
				nd := &ir.Nodes[nid]
				mt := mtOf(f.ft.Params[i])
				off := int32(8 * i)
				if mt.isFloat() {
					if nd.PhysReg != t2.RegNone {
						a.FLoadDisp(Reg(nd.PhysReg), X16, off, mt == mtF64)
					} else if nd.HomeSlot != railIRNoSlot {
						a.FLoadDisp(1, X16, off, mt == mtF64)
						a.FStoreDisp(SP, e.spillOff(nd.HomeSlot), 1, mt == mtF64)
					}
				} else {
					if nd.PhysReg != t2.RegNone {
						d := e.destGP(nd, X1)
						f.ld64(d, X16, off)
						e.commitGP(nd, d)
					} else if e.ir.HasNodeHome(nid) {
						e.curEmitNode = nid
						f.ld64(X1, X16, off)
						e.commitGP(nd, X1)
						e.curEmitNode = railIRNoVal
						e.curEmitBlk = nil
						e.curEmitIdx = -1
						e.clobberScratchGP()
					}
				}
			}
			e.clobberScratchGP()
		} else {
			emitRegParamMoves()
		}
	}

	// 4. Thread empty jump-only blocks (e.g., implicit empty elseBlk of `if` without `else`)
	// when the target has no Phis, eliminating unnecessary extra unconditional branches!
	resolveEmpty := func(tgt uint16) uint16 {
		for steps := 0; steps < 4; steps++ {
			tb := &ir.Blocks[tgt]
			if tb.Term != irTermJump || tb.Succ0 == tgt || len(tb.Phis) != 0 {
				break
			}
			hasLiveNode := false
			for _, nid := range tb.Nodes {
				nd := &ir.Nodes[nid]
				if !nd.Dead && !(nd.Op.IsConst() && nd.Remat) && nd.Op != irParam && nd.Op != irPhi && nd.Op != irNop {
					hasLiveNode = true
					break
				}
			}
			if hasLiveNode || len(ir.Blocks[tb.Succ0].Phis) != 0 {
				break
			}
			tgt = tb.Succ0
		}
		return tgt
	}
	for _, bid := range ir.RPO {
		b := &ir.Blocks[bid]
		switch b.Term {
		case irTermJump:
			if len(ir.Blocks[b.Succ0].Phis) == 0 {
				b.Succ0 = resolveEmpty(b.Succ0)
			}
		case irTermBranch:
			if len(ir.Blocks[b.Succ0].Phis) == 0 {
				b.Succ0 = resolveEmpty(b.Succ0)
			}
			if len(ir.Blocks[b.Succ1].Phis) == 0 {
				b.Succ1 = resolveEmpty(b.Succ1)
			}
		case irTermBrTable:
			if len(ir.Blocks[b.Succ0].Phis) == 0 {
				b.Succ0 = resolveEmpty(b.Succ0)
			}
			for i := uint32(0); i < b.TableCount; i++ {
				t := ir.TableTargets[b.TableStart+i]
				if len(ir.Blocks[t].Phis) == 0 {
					ir.TableTargets[b.TableStart+i] = resolveEmpty(t)
				}
			}
		}
	}
	// Thread single-predecessor empty jump blocks even when the target has Phis
	// (e.g. Wasm `(br_if $exit) (br $hdr)` empty latch trampolines), renaming the
	// target's Phi predecessor from the empty block to its unique predecessor so
	// hot loop backedges emit a single conditional branch instead of `b.cond +8; b hdr`.
	{
		inDegMark := ir.TmpSlab.Mark()
		inDeg := irArenaMake[int](ir.TmpSlab, len(ir.Blocks))
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			switch b.Term {
			case irTermJump:
				if b.Succ0 != railIRNoBlock {
					inDeg[b.Succ0]++
				}
			case irTermBranch:
				if b.Succ0 != railIRNoBlock {
					inDeg[b.Succ0]++
				}
				if b.Succ1 != railIRNoBlock {
					inDeg[b.Succ1]++
				}
			case irTermBrTable:
				if b.Succ0 != railIRNoBlock {
					inDeg[b.Succ0]++
				}
				for i := uint32(0); i < b.TableCount; i++ {
					inDeg[ir.TableTargets[b.TableStart+i]]++
				}
			}
		}
		isEmptyJumpBlk := func(bid uint16) bool {
			if bid == railIRNoBlock || bid == ir.RPO[0] || inDeg[bid] != 1 {
				return false
			}
			tb := &ir.Blocks[bid]
			if tb.IsLoopHdr || tb.Term != irTermJump || tb.Succ0 == railIRNoBlock || tb.Succ0 == bid || len(tb.Phis) != 0 {
				return false
			}
			for _, nid := range tb.Nodes {
				nd := &ir.Nodes[nid]
				if !nd.Dead && !(nd.Op.IsConst() && nd.Remat) && nd.Op != irParam && nd.Op != irPhi && nd.Op != irNop {
					return false
				}
			}
			return true
		}
		hasPredBlk := func(dst, pred uint16) bool {
			for _, p := range ir.Blocks[dst].Preds {
				if p == pred {
					return true
				}
			}
			for _, pnid := range ir.Blocks[dst].Phis {
				if ir.Nodes[pnid].Dead {
					continue
				}
				pd := &ir.Phis[ir.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if ir.PhiInputs[pd.InStart+uint32(k)].Pred == pred {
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
			bb := &ir.Blocks[bID]
			hID := bb.Succ0
			if hID == aID || hasPredBlk(hID, aID) {
				return bID, false
			}
			hb := &ir.Blocks[hID]
			for i, p := range hb.Preds {
				if p == bID {
					hb.Preds[i] = aID
				}
			}
			for _, pnid := range hb.Phis {
				if ir.Nodes[pnid].Dead {
					continue
				}
				pd := &ir.Phis[ir.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if ir.PhiInputs[pd.InStart+uint32(k)].Pred == bID {
						ir.PhiInputs[pd.InStart+uint32(k)].Pred = aID
					}
				}
			}
			inDeg[bID] = 0
			bb.Preds = nil
			return hID, true
		}
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			if inDeg[bid] == 0 && bid != ir.RPO[0] {
				continue
			}
			switch b.Term {
			case irTermJump:
				if hID, ok := tryThreadSinglePred(bid, b.Succ0); ok {
					b.Succ0 = hID
				}
			case irTermBranch:
				if b.Succ0 != b.Succ1 {
					if hID, ok := tryThreadSinglePred(bid, b.Succ0); ok {
						b.Succ0 = hID
					}
					if hID, ok := tryThreadSinglePred(bid, b.Succ1); ok {
						b.Succ1 = hID
					}
				}
			}
		}
		ir.TmpSlab.Rewind(inDegMark)
	}
	// Drop blocks made unreachable by empty-block jump threading from ir.RPO so
	// fallthrough detection sees the actual next emitted block (eliminating dead `b +4`).
	if len(ir.RPO) > 1 {
		tMark := ir.TmpSlab.Mark()
		targeted := irArenaMake[bool](ir.TmpSlab, len(ir.Blocks))
		defer ir.TmpSlab.Rewind(tMark)
		targeted[ir.RPO[0]] = true
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			switch b.Term {
			case irTermJump:
				if b.Succ0 != railIRNoBlock {
					targeted[b.Succ0] = true
				}
			case irTermBranch:
				if b.Succ0 != railIRNoBlock {
					targeted[b.Succ0] = true
				}
				if b.Succ1 != railIRNoBlock {
					targeted[b.Succ1] = true
				}
			case irTermBrTable:
				if b.Succ0 != railIRNoBlock {
					targeted[b.Succ0] = true
				}
				for i := uint32(0); i < b.TableCount; i++ {
					targeted[ir.TableTargets[b.TableStart+i]] = true
				}
			}
		}
		keptRPO := ir.RPO[:0]
		for _, bid := range ir.RPO {
			if targeted[bid] {
				keptRPO = append(keptRPO, bid)
			}
		}
		ir.RPO = keptRPO
	}

	// 5. Emit prologue (or fast-path shrink-wrapped prefix) and RPO basic blocks.
	e.computeUsesAndFusions()
	// Strip callee-saved registers that were only held by nodes eliminated via
	// post-regalloc fusion or pruned unreachable blocks, then recompute frame offsets.
	if ir.UsedCSGP != 0 || ir.UsedCSFP != 0 {
		var realCSGP, realCSFP regMask
		markCS := func(nid uint16) {
			nd := &ir.Nodes[nid]
			if nd.Dead || nd.Remat || (int(nid) < len(e.fused) && e.fused[nid]) {
				return
			}
			if nd.PhysReg != t2.RegNone {
				if nd.Typ.IsFloat() || nd.Typ == t2.MtV128 {
					if ir.UsedCSFP.Has(nd.PhysReg) {
						realCSFP = realCSFP.add(Reg(nd.PhysReg))
					}
				} else if ir.UsedCSGP.Has(nd.PhysReg) {
					realCSGP = realCSGP.add(Reg(nd.PhysReg))
				}
			}
			if int(nid) < len(ir.AltHomes) {
				if ah := ir.AltHomes[nid]; ah.Kind != irAltNone {
					if ah.Kind == irAltHi32 {
						if ir.UsedCSGP.Has(ah.Reg) {
							realCSGP = realCSGP.add(Reg(ah.Reg))
						}
					} else if ir.UsedCSFP.Has(ah.Reg) {
						realCSFP = realCSFP.add(Reg(ah.Reg))
					}
				}
			}
		}
		for i := 0; i < np && i < len(ir.Nodes); i++ {
			if ir.Nodes[i].Op == irParam {
				markCS(uint16(i))
			}
		}
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			for _, pnid := range b.Phis {
				markCS(pnid)
			}
			for _, nid := range b.Nodes {
				markCS(nid)
			}
		}
		if realCSGP != regMask(ir.UsedCSGP) || realCSFP != regMask(ir.UsedCSFP) {
			ir.UsedCSGP = t2.RegMask(realCSGP)
			ir.UsedCSFP = t2.RegMask(realCSFP)
			f.calleeSaveGP = realCSGP
			f.calleeSaveFP = realCSFP
			f.calleeSaveBytes = 0
			if totalCS := realCSGP.count() + realCSFP.count(); totalCS > 0 {
				f.calleeSaveBytes = align16(8 * totalCS)
			}
			e.spillBase = int32(f.calleeSaveBytes)
			if ir.HasV128 {
				e.callSaveBase = int32(align16(int(e.spillBase)+8*ir.NumSpillGP) + 16*(ir.NumSpillFP+ir.NumGapSlots))
			} else {
				e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.NumSpillGP+ir.NumSpillFP+ir.NumGapSlots)))
			}
			nextOff := int(e.callSaveBase) + 8*ir.CallSaveSlots
			if e.wrapperABI {
				e.wrapperResPtrOff = int32(nextOff)
				nextOff += 8
			}
			if hasWrapperCall {
				e.wrapperArgBase = int32(align16(nextOff))
				e.wrapperResOff = e.wrapperArgBase + int32(maxWrapperArgs)*8
				nextOff = int(e.wrapperResOff) + 32
			}
			if ir.HasGCAlloc {
				e.coldSaveBase = int32(align16(nextOff))
				nextOff = int(e.coldSaveBase) + 368
			}
			if f.gcFrameRoots != nil && ir.HasGCAlloc {
				if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > nextOff {
					nextOff = minLocalBytes
				}
			}
			e.frameSize = int32(align16(nextOff))
			if e.frameSize > 16368 {
				return 0, errRailIRFallback
			}
			if f.gcFrameRoots != nil && ir.HasGCAlloc {
				if e.frameSize < 8 {
					e.frameSize = 16
				}
				f.gcFrameRoots.FrameBytes = uint32(e.frameSize)
			}
		}
	}
	// Prefix shrink-wrapping: when a framed/calling function has a clean
	// caller-saved, spill-free, call-free entry prefix that reaches at least one
	// direct fast-path TermReturn, emit the prefix before the standard prologue
	// and sink the prologue into <= 4 slow-entry stubs.
	usePrefixSW := false
	nPrefix := 0
	var slowEntries [4]uint16
	nSlowEntries := 0
	if (e.frameSize > 0 || f.makesCalls) && !e.shrinkWrapCalls && !e.wrapperABI && !ir.HasGCAlloc && !ir.HasTailCall && !ir.HasV128 && f.gcFrameRoots == nil && !f.moduleEH && len(ir.RPO) >= 3 {
		csGP := f.calleeSaveGP
		csFP := f.calleeSaveFP
		nodeCleanForPrefix := func(nid uint16) bool {
			nd := &ir.Nodes[nid]
			if nd.Dead {
				return true
			}
			switch nd.Op {
			case irCall, irCallIndirect, irTailCall, irMemGrow, irMemCopy, irMemFill,
				irGCV6StructAlloc, irGCV6ArrayAlloc, irSpillGap, irReloadGap, irReturn, irThrow:
				return false
			}
			if nd.Op.HasResult() && !nd.Remat && (int(nid) >= len(e.fused) || !e.fused[nid]) {
				if nd.PhysReg == t2.RegNone || (int(nid) < len(ir.AltHomes) && ir.AltHomes[nid].Kind != irAltNone) {
					return false
				}
				if nd.Typ.IsFloat() || nd.Typ == t2.MtV128 {
					if csFP.has(Reg(nd.PhysReg)) {
						return false
					}
				} else if csGP.has(Reg(nd.PhysReg)) {
					return false
				}
			}
			return true
		}
		paramsOK := true
		for i := 0; i < np && i < len(ir.Nodes); i++ {
			if ir.Nodes[i].Op == irParam && !ir.Nodes[i].Dead && !nodeCleanForPrefix(uint16(i)) {
				paramsOK = false
				break
			}
		}
		if paramsOK {
			inPrefix := make([]bool, len(ir.Blocks))
			hasFastRet := false
			hasSlow := false
			for ri, bid := range ir.RPO {
				b := &ir.Blocks[bid]
				if b.IsLoopHdr || b.Term == irTermTrap || b.Term == irTermTailCall || b.Term == irTermBrTable {
					hasSlow = true
					continue
				}
				if ri > 0 {
					if len(b.Preds) == 0 {
						hasSlow = true
						continue
					}
					allP := true
					for _, p := range b.Preds {
						if !inPrefix[p] {
							allP = false
							break
						}
					}
					if !allP {
						hasSlow = true
						continue
					}
				} else if len(b.Phis) > 0 {
					break
				}
				clean := true
				for _, pnid := range b.Phis {
					if !nodeCleanForPrefix(pnid) {
						clean = false
						break
					}
				}
				if clean {
					for _, nid := range b.Nodes {
						if !nodeCleanForPrefix(nid) {
							clean = false
							break
						}
					}
				}
				if !clean {
					hasSlow = true
					continue
				}
				inPrefix[bid] = true
				nPrefix++
				if b.Term == irTermReturn {
					hasFastRet = true
				}
			}
			if inPrefix[ir.RPO[0]] && hasFastRet && hasSlow {
				slowOK := true
				addSlow := func(dst uint16) {
					if dst == railIRNoBlock || inPrefix[dst] {
						return
					}
					if len(ir.Blocks[dst].Phis) > 0 {
						slowOK = false
						return
					}
					for k := 0; k < nSlowEntries; k++ {
						if slowEntries[k] == dst {
							return
						}
					}
					if nSlowEntries >= len(slowEntries) {
						slowOK = false
						return
					}
					slowEntries[nSlowEntries] = dst
					nSlowEntries++
				}
				for _, bid := range ir.RPO {
					if !inPrefix[bid] {
						continue
					}
					b := &ir.Blocks[bid]
					switch b.Term {
					case irTermJump:
						addSlow(b.Succ0)
					case irTermBranch:
						addSlow(b.Succ0)
						addSlow(b.Succ1)
					}
				}
				if slowOK && nSlowEntries > 0 {
					reordered := make([]uint16, 0, len(ir.RPO))
					for _, bid := range ir.RPO {
						if inPrefix[bid] {
							reordered = append(reordered, bid)
						}
					}
					for _, bid := range ir.RPO {
						if !inPrefix[bid] {
							reordered = append(reordered, bid)
						}
					}
					copy(ir.RPO, reordered)
					e.prefixBlockMask = inPrefix
					usePrefixSW = true
				}
			}
		}
	}
	// Machine block placement: sink cold trap, memory.grow, and in-loop side-call
	// blocks out of hot loops so hot paths fall straight through with zero taken
	// branches and compact I-cache footprint.
	if len(ir.RPO) >= 4 && len(ir.Nodes) <= 8192 {
		startRI := 1
		if usePrefixSW {
			startRI = nPrefix
		}
		if startRI < len(ir.RPO)-1 {
			nBlks := len(ir.Blocks)
			coldSink := make([]bool, nBlks)
			hasCold := false
			// 1. Seed trap-only and OpMemGrow blocks.
			for _, bid := range ir.RPO[startRI:] {
				b := &ir.Blocks[bid]
				if b.IsLoopHdr {
					continue
				}
				if b.Term == irTermTrap {
					coldSink[bid] = true
					hasCold = true
					continue
				}
				for _, nid := range b.Nodes {
					nd := &ir.Nodes[nid]
					if !nd.Dead && nd.Op == t2.OpMemGrow {
						coldSink[bid] = true
						hasCold = true
						break
					}
				}
			}
			// 2. Seed single-pred call-containing side arms inside loops when the sibling
			// arm is call-free (e.g. slow realloc/flush/escape/panic paths in hot loops).
			if ir.HasAnyLoop && ir.HasAnyCall {
				blkCall := make([]bool, nBlks)
				for _, bid := range ir.RPO[startRI:] {
					b := &ir.Blocks[bid]
					if b.LoopDepth == 0 {
						continue
					}
					for _, nid := range b.Nodes {
						nd := &ir.Nodes[nid]
						if !nd.Dead && (nd.Op == irCall || nd.Op == irCallIndirect || nd.Op == t2.OpMemGrow) {
							blkCall[bid] = true
							break
						}
					}
				}
				for _, bid := range ir.RPO[startRI:] {
					b := &ir.Blocks[bid]
					if b.LoopDepth == 0 || b.Term != irTermBranch || b.Succ0 == railIRNoBlock || b.Succ1 == railIRNoBlock {
						continue
					}
					s0, s1 := b.Succ0, b.Succ1
					c0 := !ir.Blocks[s0].IsLoopHdr && len(ir.Blocks[s0].Preds) == 1 && (blkCall[s0] || coldSink[s0])
					c1 := !ir.Blocks[s1].IsLoopHdr && len(ir.Blocks[s1].Preds) == 1 && (blkCall[s1] || coldSink[s1])
					if c0 && !c1 {
						coldSink[s0] = true
						hasCold = true
					} else if c1 && !c0 {
						coldSink[s1] = true
						hasCold = true
					}
				}
			}
			if hasCold {
				// Propagate coldSink backwards (blocks that unconditionally lead to coldSink)
				// and forwards across single-pred continuations of coldSink.
				for changed := true; changed; {
					changed = false
					for _, bid := range ir.RPO[startRI:] {
						b := &ir.Blocks[bid]
						if coldSink[bid] || b.IsLoopHdr {
							continue
						}
						switch b.Term {
						case irTermJump:
							if b.Succ0 != railIRNoBlock && coldSink[b.Succ0] {
								coldSink[bid] = true
								changed = true
							}
						case irTermBranch:
							if b.Succ0 != railIRNoBlock && b.Succ1 != railIRNoBlock && coldSink[b.Succ0] && coldSink[b.Succ1] {
								coldSink[bid] = true
								changed = true
							}
						}
						if !coldSink[bid] && len(b.Preds) == 1 && coldSink[b.Preds[0]] {
							coldSink[bid] = true
							changed = true
						}
					}
				}
				// Reorder ir.RPO[startRI:] with all hot blocks first, then sunk cold blocks.
				hotCount := 0
				for _, bid := range ir.RPO[startRI:] {
					if !coldSink[bid] {
						hotCount++
					}
				}
				if hotCount > 0 && hotCount < len(ir.RPO)-startRI {
					reordered := make([]uint16, 0, len(ir.RPO)-startRI)
					for _, bid := range ir.RPO[startRI:] {
						if !coldSink[bid] {
							reordered = append(reordered, bid)
						}
					}
					for _, bid := range ir.RPO[startRI:] {
						if coldSink[bid] {
							reordered = append(reordered, bid)
						}
					}
					copy(ir.RPO[startRI:], reordered)
				}
			}
		}
	}
	if usePrefixSW {
		f.entryTrapEnd = a.Len()
		emitRegParamMoves()
		e.inPrefixFast = true
	} else {
		emitStandardEntry()
	}
	e.scalarLoopHdr = railIRNoBlock
	e.scalarLoopBody = railIRNoBlock
	e.scalarLoopOff = -1
	for ri, bid := range ir.RPO {
		if usePrefixSW && ri == nPrefix {
			e.inPrefixFast = false
			prefixPatchEnd := len(e.branchPatches)
			var slowStubOff [4]int
			for si := 0; si < nSlowEntries; si++ {
				slowStubOff[si] = a.Len()
				emitStandardPrologue()
				if slowEntries[si] != bid || si+1 < nSlowEntries {
					e.branchPatches = append(e.branchPatches, irBranchPatch{
						at: a.Branch(), target: slowEntries[si], isB19: false, stubIdx: -1,
					})
				}
			}
			kept := e.branchPatches[:0]
			for pi, bp := range e.branchPatches {
				if pi < prefixPatchEnd && bp.stubIdx < 0 && !bp.toEpil {
					matched := -1
					for si := 0; si < nSlowEntries; si++ {
						if bp.target == slowEntries[si] {
							matched = si
							break
						}
					}
					if matched >= 0 {
						tgtOff := slowStubOff[matched]
						ok := false
						if bp.isB14 {
							delta := (tgtOff - bp.at) >> 2
							if delta >= -8192 && delta <= 8191 {
								a.PatchBranch14(bp.at, tgtOff)
								ok = true
							}
						} else if bp.isB19 {
							ok = a.PatchBranch19(bp.at, tgtOff)
						} else {
							ok = a.PatchBranch26(bp.at, tgtOff)
						}
						if !ok {
							return 0, errRailIRFallback
						}
						continue
					}
				}
				kept = append(kept, bp)
			}
			e.branchPatches = kept
			e.clobberX16()
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberFlags()
			e.checked64Len = 0
		}
		b := &ir.Blocks[bid]
		if b.IsLoopHdr {
			f.alignCode(4)
		}
		b.CodeOff = a.Len()
		fallthroughOnly := false
		if ri > 0 && !(usePrefixSW && ri == nPrefix) && len(b.Preds) == 1 && b.Preds[0] == ir.RPO[ri-1] {
			pb := &ir.Blocks[ir.RPO[ri-1]]
			if (pb.Term == irTermJump && pb.Succ0 == bid) ||
				(pb.Term == irTermBranch && pb.Succ0 != pb.Succ1 && (pb.Succ0 == bid || pb.Succ1 == bid)) {
				fallthroughOnly = true
			}
		}
		if !fallthroughOnly {
			e.clobberX16()
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberFlags()
			e.checked64Len = 0
		} else if e.lastFallthroughBlk != bid {
			e.clobberFlags()
			e.checked64Len = 0
		}
		scalarLoopOff := -1
		if !b.IsLoopHdr || ir.OpFlags&irFlagMem == 0 || (e.fastTier && b.VecMatchState != 2) {
			e.emitBlockNodes(b)
		} else {
			if hasLoad, hasStore := ir.LoopVecEligible(bid); hasLoad || hasStore {
				scalarLoopOff = dispatchColdVecPreLoop(e, bid, hasLoad, hasStore)
			}
			e.emitBlockNodes(b)
		}
		e.curEmitNode = railIRNoVal
		e.curEmitBlk = nil
		e.curEmitIdx = -1
		bpStart := len(e.branchPatches)
		e.emitBlockTerminator(ri, bid)
		patchLoopHdr, patchLoopOff := uint16(railIRNoBlock), -1
		if scalarLoopOff >= 0 {
			patchLoopHdr, patchLoopOff = bid, scalarLoopOff
			// Retain for multi-block loops whose latch block is emitted later.
			e.scalarLoopHdr = bid
			e.scalarLoopBody = railIRNoBlock
			e.scalarLoopOff = scalarLoopOff
		} else if e.scalarLoopHdr != railIRNoBlock && e.scalarLoopOff >= 0 {
			patchLoopHdr, patchLoopOff = e.scalarLoopHdr, e.scalarLoopOff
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
		if len(e.modGlobals) > 0 {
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

	// 6b2/6b3. Out-of-line GC write-barrier and slow-alloc stubs.
	if len(e.refBarrierStubs) > 0 || len(e.structAllocStubs) > 0 || len(e.arrayAllocStubs) > 0 {
		if err := coldEmitV6StubsHook(e); err != nil {
			return 0, err
		}
	}
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && ir.HasGCAlloc {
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
	// Deduplicate by block ID so tail-duplicated threaded-dispatch sites share one table.
	var emittedTableOff map[uint16]int
	for i := range e.jumpTables {
		jt := &e.jumpTables[i]
		if jt.tableCount == 0 {
			jt.tableOff = emittedTableOff[jt.bid]
			if !a.PatchAdr(jt.adrAt, jt.tableOff) {
				return 0, errRailIRFallback
			}
			continue
		}
		jt.tableOff = a.Len()
		if len(e.jumpTables) > 1 {
			if emittedTableOff == nil {
				emittedTableOff = make(map[uint16]int, 4)
			}
			emittedTableOff[jt.bid] = jt.tableOff
		}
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
			tgtOff = ir.Blocks[bp.target].CodeOff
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
		if !a.PatchBranch26(st.branch, ir.Blocks[st.succ].CodeOff) {
			return 0, errRailIRFallback
		}
	}
	for _, tp := range e.tablePatches {
		tableOff := e.jumpTables[tp.jtIdx].tableOff
		tgtOff := ir.Blocks[tp.target].CodeOff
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

// emitBlockNodes emits all live SSA nodes for one basic block. Called ahead of
// NEON pre-loop dispatch in emitFunction so hot emitter code stays contiguous
// in binary layout ahead of cold NEON vectorizers.
//
//go:noinline
func (e *irEmitter) emitBlockNodes(b *irBlock) {
	ir := e.ir
	for ni := 0; ni < len(b.Nodes); ni++ {
		nid := b.Nodes[ni]
		nd := &ir.Nodes[nid]
		if nd.Dead || nd.Remat || e.fused[nid] || e.isSkipped(nid) || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop {
			continue
		}
		if nd.Op == irLoad || nd.Op == irStore || nd.Op == irGCV6StructGet || nd.Op == irGCV6StructSet {
			nj := ni + 1
			for nj < len(b.Nodes) {
				nn := &ir.Nodes[b.Nodes[nj]]
				if nn.Dead || nn.Remat || e.fused[b.Nodes[nj]] || e.isSkipped(b.Nodes[nj]) || nn.Op == irParam || nn.Op == irPhi || nn.Op == irNop {
					nj++
					continue
				}
				break
			}
			e.curEmitNode = railIRNoVal
			e.curEmitBlk = nil
			e.curEmitIdx = -1
			if nj < len(b.Nodes) && e.tryEmitLoadStorePair(nid, b.Nodes[nj]) {
				ni = nj
				continue
			}
			if (nd.Op == irLoad || nd.Op == irGCV6StructGet) && e.tryEmitLoadPairLookahead(b, ni, nid) {
				continue
			}
			if (nd.Op == irStore || nd.Op == irGCV6StructSet) && e.tryEmitStorePairLookahead(b, ni, nid) {
				continue
			}
			if (nd.Op == irLoad || nd.Op == irStore) && e.tryEmitPostIndexLoadStore(b, ni, nid) {
				continue
			}
		}
		e.curEmitNode = nid
		e.skipSpillStoreGP = false
		e.skipSpillStoreFP = false
		if nd.PhysReg == t2.RegNone && (nd.HomeSlot >= 0 || ir.AltHomeOf(nid).Kind != irAltNone) && (nd.Typ == t2.MtI32 || nd.Typ == t2.MtI64) && e.useCount[nid] == 1 {
			switch nd.Op {
			case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
				irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor,
				irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
				irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32Bswap, irI64Bswap, irLoad, irGlobalGet, irSelect:
				for nj := ni + 1; nj < len(b.Nodes); nj++ {
					nxID := b.Nodes[nj]
					nx := &ir.Nodes[nxID]
					if nx.Dead || nx.Remat || e.fused[nxID] || e.isSkipped(nxID) || nx.Op == irParam || nx.Op == irPhi || nx.Op == irNop {
						continue
					}
					noFused := (nx.Arg0 == railIRNoVal || !e.fused[nx.Arg0]) && (nx.Arg1 == railIRNoVal || !e.fused[nx.Arg1])
					switch nx.Op {
					case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
						irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
						if noFused && nx.Sub == 0 && (e.flagsOnly == nil || !e.flagsOnly[nxID]) &&
							(nx.Arg0 == nid || (nx.Arg1 == nid && nx.Arg0 != railIRNoVal && ir.Nodes[nx.Arg0].PhysReg != t2.RegNone)) {
							e.skipSpillStoreGP = true
						}
					case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
						irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
						if noFused && nx.Arg0 == nid && nx.Arg1 != railIRNoVal && ir.Nodes[nx.Arg1].Op.IsConst() {
							e.skipSpillStoreGP = true
						}
					case irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
						irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
						irI32Bswap, irI64Bswap:
						if nx.Arg0 == nid {
							e.skipSpillStoreGP = true
						}
					case irStore:
						if noFused && nx.Arg1 == nid && nx.Arg0 != railIRNoVal && nx.Arg0 != nid &&
							ir.Nodes[nx.Arg0].PhysReg != t2.RegNone &&
							(nx.Sub&irMemFlagMask == 0 || nx.Sub&irMemFlagMask == irMemHostBaseFlag) {
							e.skipSpillStoreGP = true
						}
					}
					break
				}
			}
		}
		if nd.PhysReg == t2.RegNone && nd.HomeSlot >= 0 && (nd.Typ == t2.MtF32 || nd.Typ == t2.MtF64) && e.useCount[nid] == 1 {
			switch nd.Op {
			case irLoad, irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div,
				irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt,
				irF32DemoteF64, irF64PromoteF32:
				for nj := ni + 1; nj < len(b.Nodes); nj++ {
					nxID := b.Nodes[nj]
					nx := &ir.Nodes[nxID]
					if nx.Dead || nx.Remat || e.fused[nxID] || e.isSkipped(nxID) || nx.Op == irParam || nx.Op == irPhi || nx.Op == irNop {
						continue
					}
					switch nx.Op {
					case irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div:
						if nx.Arg0 == nid || (nx.Arg1 == nid && nx.Arg0 != railIRNoVal && ir.Nodes[nx.Arg0].PhysReg != t2.RegNone) {
							e.skipSpillStoreFP = true
						}
					case irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt, irF32DemoteF64, irF64PromoteF32:
						if nx.Arg0 == nid {
							e.skipSpillStoreFP = true
						}
					case irStore:
						stSub := nx.Sub &^ irMemFlagMask
						if nx.Arg1 == nid && (stSub == irMemF32 || stSub == irMemF64) {
							e.skipSpillStoreFP = true
						}
					}
					break
				}
			}
		}
		e.curEmitBlk = b
		e.curEmitIdx = ni
		e.emitNode(nid)
		e.skipSpillStoreGP = false
		e.skipSpillStoreFP = false
		if e.flagsBoolValid && !irOpPreservesFlags(nd.Op, e.f.guardMode) {
			e.flagsBoolValid = false
		}
	}
}

// tryCompileRailIR attempts to compile a hot loop function through Switchyard
// Level 2 (RailIR SSA + GVN + LICM + Linear-Scan Regalloc + Packed Spill Slots).
// Returns errRailIRFallback before mutating any emitted code if the function is
// ineligible or hits any unsupported op / capacity bound.
func scV6NoExternRef(sc *scratch, m *wasm.Module, v6GCMode bool) int8 {
	if !v6GCMode || sc == nil {
		return 0
	}
	if sc.v6NoExternRef == 0 {
		if t2.ModuleHasNoExternRef(m) {
			sc.v6NoExternRef = 2
		} else {
			sc.v6NoExternRef = 1
		}
	}
	return sc.v6NoExternRef
}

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
	calleeHints []funcHints,
	immutableTable immutableTableHint,
	policy CodegenPolicy,
	sc *scratch,
) ([]byte, []callReloc, int, error) {
	if !railIREnabled || os.Getenv("WAGO_RAILIR_DISABLE") == "1" || profileEnabled || interruptible || policy.CompactNative || len(customInstructions) != 0 || hints.flags.has(hintPreservesCallerPins) {
		return nil, nil, 0, errRailIRFallback
	}
	if !hints.flags.has(hintHasLoop|hintTouchesMemory|hintHasCall|hintHasNonDirectCall|hintUsesBulkMem|hintMutatesTable|hintModuleEH|hintModuleSIMD) &&
		len(body) <= 96 && nLocals <= 8 && len(modGlobals) == 0 && len(gcTypeLayouts) == 0 {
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
	if v6GCMode && !runtime.GCGuardPageSupported {
		return nil, nil, 0, errRailIRFallback
	}
	v6NoGC := v6GCMode && sc.v6FuncNoGC != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncNoGC) && sc.v6FuncNoGC[funcIdx]
	v6ReadOnly := v6NoGC && sc.v6FuncReadOnly != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncReadOnly) && sc.v6FuncReadOnly[funcIdx]
	v6NoRefRegABI := sc != nil && sc.v6NoRefRegABI
	v6AllocMode := v6GCMode && !v6NoGC && !hints.hasFuncEHOps() && !hints.flags.has(hintCallsImport) && (hints.flags.has(hintHasLoop) || hints.flags.has(hintHasCall) || hints.hasTailTransfer())
	if gcFrameRoots != nil && !v6NoGC && !v6AllocMode {
		return nil, nil, 0, errRailIRFallback
	}
	if (gcStructHelpers || gcArrayHelpers) && !v6GCMode {
		return nil, nil, 0, errRailIRFallback
	}
	if v6GCMode {
		if hints.hasFuncEHOps() || hints.flags.has(hintCallsImport) {
			return nil, nil, 0, errRailIRFallback
		}
		if !hints.flags.has(hintHasLoop) && (!v6NoGC && !v6AllocMode || (!hints.flags.has(hintHasCall) && len(body) < 64)) {
			return nil, nil, 0, errRailIRFallback
		}
		if !v6NoGC && !v6AllocMode && hints.flags.has(hintHasCall|hintHasNonDirectCall) {
			return nil, nil, 0, errRailIRFallback
		}
	}
	regABI := policy.EnabledOption(optRegABI) && (sigFitsRegABI(ft) || (v6GCMode && !v6NoRefRegABI && sigFitsV6RefRegABI(ft)))
	wrapperOK := sigFitsRailIRWrapperABI(ft) || (v6GCMode && t2.SigFitsV6WrapperABI(ft))
	if len(ft.Results) > 4 || (!regABI && !wrapperOK) {
		return nil, nil, 0, errRailIRFallback
	}
	memAddr64 := false
	if mt0, ok := m.MemoryType(0); ok {
		if mt0.Shared {
			return nil, nil, 0, errRailIRFallback
		}
		memAddr64 = mt0.Limits.Addr64
	}
	effGuardMode := guardMode && !memAddr64
	optLevel := shared.OptAuto
	if sc != nil {
		optLevel = sc.optLevel
	}
	if optLevel == shared.OptNone || optLevel == shared.OptFastCompile {
		return nil, nil, 0, errRailIRFallback
	}
	forceT2 := os.Getenv("WAGO_RAILIR_FORCE_T2") == "1" || optLevel == shared.OptBalanced
	forceAll := os.Getenv("WAGO_RAILIR_FORCE_ALL") == "1" || optLevel == shared.OptMaxSpeed || forceT2
	lazyCompile := sc != nil && sc.lazyCompile
	tierUpHot := sc != nil && sc.tierUpHot
	routedTier := t2.TierT3
	if forceT2 {
		routedTier = t2.TierT2
	}
	smallMod := tierUpHot
	hasRoute := !lazyCompile && sc != nil && sc.tierPlan != nil && funcIdx >= 0 && funcIdx < len(sc.tierPlan.Tiers)
	if hasRoute {
		routedTier = sc.tierPlan.Tiers[funcIdx]
		smallMod = sc.tierPlan.SmallModule || (routedTier == t2.TierT3 && sc.tierPlan.IsExportRoot(funcIdx))
	}
	if !forceAll && !v6GCMode {
		if hasRoute {
			if routedTier == t2.TierT1 {
				return nil, nil, 0, errRailIRFallback
			}
		} else {
			hasLoop := hints.flags.has(hintHasLoop)
			if hints.hasFuncEHOps() ||
				(!lazyCompile && hints.flags.has(hintCallsImport) && len(m.Code) >= 32) ||
				len(body) > 98304 || nLocals > railIRMaxLocals {
				return nil, nil, 0, errRailIRFallback
			}
			// Keep tiny leaf non-loop functions and (in eager compilation) cold
			// single-shot acyclic helpers in large multi-function modules on Level 1
			// (hot tiny leaves are still inlined directly into RailIR loop callers).
			if !hasLoop && !tierUpHot {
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
		}
	} else if v6GCMode {
		if (!smallMod && len(body) < 48) || len(body) > 98304 || nLocals > railIRMaxLocals {
			return nil, nil, 0, errRailIRFallback
		}
		if !forceAll && !smallMod && len(m.Code) >= 256 && !hints.flags.has(hintHasLoop) && !hints.hasTailTransfer() && !hints.flags.has(hintHasInlineLoopCall) {
			return nil, nil, 0, errRailIRFallback
		}
	} else if hints.hasFuncEHOps() || len(body) > 65536 || nLocals > railIRMaxLocals {
		return nil, nil, 0, errRailIRFallback
	}

	// Build localTypes slice from params + declared locals in m.Code[funcIdx],
	// reusing scratch backing storage to avoid per-function heap escapes.
	c := &m.Code[funcIdx]
	var localTypes []machineType
	if sc != nil {
		if cap(sc.railLocalTypes) < nLocals {
			sc.railLocalTypes = make([]machineType, 0, max(nLocals, 64))
		}
		localTypes = sc.railLocalTypes[:0]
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
	if sc != nil {
		sc.railLocalTypes = localTypes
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
	inHotCaller := tierUpHot || hints.flags.has(hintHasInlineLoopCall) || (len(body) <= 8192 && ((lazyCompile || smallMod || len(m.Code) <= 32) && hints.directCallRefs > 0 || hints.directCallRefs >= 2 && len(body) <= 2048))
	var indirectCallHints map[uint32]uint32
	if sc != nil {
		indirectCallHints = sc.indirectCallHints
	}
	var t2Locals []t2.MachineType
	if sc != nil {
		if cap(sc.railT2Locals) < len(localTypes) {
			sc.railT2Locals = make([]t2.MachineType, len(localTypes), max(len(localTypes), 64))
		} else {
			sc.railT2Locals = sc.railT2Locals[:len(localTypes)]
		}
		t2Locals = sc.railT2Locals
	} else {
		t2Locals = make([]t2.MachineType, len(localTypes))
	}
	for i, mt := range localTypes {
		t2Locals[i] = t2.MachineType(mt)
	}
	ir, err := t2.Build(&t2.BuildConfig{
		Target:               &t2.TargetARM64,
		Module:               m,
		FuncIdx:              funcIdx,
		FuncType:             ft,
		LocalTypes:           t2Locals,
		Body:                 body,
		AllowInline:          policy.EnabledOption(optInline) && !(hasRoute && routedTier == t2.TierT2 && !hints.flags.has(hintHasLoop)),
		FastTier:             forceT2 || (hasRoute && routedTier == t2.TierT2),
		RegABIEnabled:        policy.EnabledOption(optRegABI),
		InHotCaller:          inHotCaller,
		CalleeClobbers:       calleeClobbers,
		GlobalInitOnlyWriter: globalInitOnlyWriter,
		StartGlobalConsts:    startGlobalConsts,
		StartReachable:       startReachable,
		StartFuncIdx:         startFuncIdx,
		ImmutableTable: t2.ImmutableTableHint{
			Local:             immutableTable.local,
			PreparedLocal:     immutableTable.preparedLocal,
			InternalEntries:   immutableTable.internalEntries,
			PreparedTargets:   immutableTable.preparedTargets,
			TypeKey:           immutableTable.typeKey,
			Typed:             immutableTable.typed,
			MonomorphicTarget: immutableTable.monomorphicTarget,
		},
		GCTypeLayouts:     gcTypeLayouts,
		V6GCMode:          v6GCMode,
		V6AllocMode:       v6AllocMode,
		V6NoRefRegABI:     v6NoRefRegABI,
		ModuleNoExternRef: scV6NoExternRef(sc, m, v6GCMode),
		HasTailCall:       hints.hasTailTransfer(),
		LazyCompile:       lazyCompile,
		SmallModule:       smallMod,
		IndirectCallHints: indirectCallHints,
		Reuse:             reuseIR,
	})
	if err != nil {
		return nil, nil, 0, err
	}
	ir.LazyCompile = lazyCompile
	ir.VecLoopMatcher = arm64VecLoopMatcher
	if v6AllocMode && ir.HasAnyCall {
		if moduleFuncCallsCanGCAlloc(m, ir) {
			ir.HasGCAlloc = true
			ir.HasAllocCall = true
		}
	}
	if reuseIR == nil {
		defer releaseIRFunc(ir)
	}

	rpoCap := 2048
	if smallMod && ir.HasAnyLoop {
		rpoCap = 4096
	}
	if (len(m.Code) < 32 || lazyCompile || hasRoute) && ir.HasAnyLoop && len(ir.TableTargets) >= 32 {
		rpoCap = railIRMaxBlocks
	}
	if !lazyCompile && !hasRoute && len(m.Code) >= 32 && !(ir.HasAnyLoop && len(ir.TableTargets) >= 32) {
		if len(m.Code) >= 256 && ir.HasAnyCall && (!ir.HasAnyLoop || len(body) > 4096) {
			rpoCap = 256
		} else if !ir.HasAnyLoop || len(body) > 8192 {
			rpoCap = 384
		}
	}
	if !forceAll && !v6GCMode && len(ir.RPO) > rpoCap {
		return nil, nil, 0, errRailIRFallback
	}
	fastRPOCap := 192
	if len(m.Code) < 32 {
		fastRPOCap = 256
	}
	routeFastRPO := 2048
	if smallMod && ir.HasAnyLoop {
		routeFastRPO = 4096
	}
	fastTier := forceT2 || (!forceAll && !(tierUpHot && len(ir.RPO) <= 2048 && len(ir.Nodes) <= 24576) && (routedTier == t2.TierT2 ||
		(v6GCMode && !smallMod && len(m.Code) >= 256 && !ir.HasAnyLoop && len(ir.Nodes) > 128) ||
		((lazyCompile || hasRoute) && (len(ir.RPO) > routeFastRPO || len(ir.Nodes) > 32768)) ||
		(!lazyCompile && !hasRoute && (len(ir.RPO) > fastRPOCap || len(ir.Nodes) > 4096 ||
			(len(m.Code) >= 32 && len(ir.Nodes) > 1536 && len(ir.RPO) > 96) ||
			(ir.HasAnyCall && len(m.Code) >= 32 && (len(ir.RPO) > 64 || len(ir.Nodes) > 1024))))))

	// Defer small pure call-free struct-allocating loops (<= 260B, no arrays)
	// to Level 1 where v6AllocLoopDepth register-hoists AllocPtr/AllocLimit.
	if !forceAll && v6AllocMode && ir.HasAnyLoop && !ir.HasAnyCall && len(body) <= 260 {
		hasLoopStructAlloc, hasArray := false, false
		for i := range ir.Nodes {
			switch ir.Nodes[i].Op {
			case irGCV6StructAlloc:
				if ir.Blocks[ir.Nodes[i].Block].LoopDepth > 0 {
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

	var excludeGP regMask
	if !effGuardMode {
		excludeGP = excludeGP.add(X27)
	}
	if hints.flags.has(hintModuleEH) {
		// Preserve X22 (ehReg) across non-EH functions inside EH modules.
		excludeGP = excludeGP.add(ehReg)
	}
	if v6GCMode {
		excludeGP = excludeGP.add(X19).add(X20).add(X27)
		if !guardMode && len(m.Memories) > 0 {
			excludeGP = excludeGP.add(X24)
		}
	}
	var roModGlobBuf [16]t2.ModuleGlobalPin
	roModGlobals := roModGlobBuf[:0]
	if len(modGlobals) > 0 {
		var funcWrittenGlobals uint64
		funcWritesHigh := false
		for _, bid := range ir.RPO {
			for _, nid := range ir.Blocks[bid].Nodes {
				nd := &ir.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case irGlobalSet:
					if nd.Imm32 < 64 {
						funcWrittenGlobals |= 1 << nd.Imm32
					} else {
						funcWritesHigh = true
					}
				case irCall:
					tgt := int(nd.Imm32)
					if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].GlobalsValid {
						funcWrittenGlobals |= calleeClobbers[tgt].WrittenGlobals
						if calleeClobbers[tgt].WritesHighGlobal {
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
			isRO := false
			if gt, ok := m.GlobalTypeByIndex(mg.global); ok && !gt.Mutable {
				isRO = true
			} else if mg.global < 64 {
				isRO = (funcWrittenGlobals & (1 << mg.global)) == 0
			} else {
				isRO = !funcWritesHigh
			}
			if isRO && len(roModGlobals) < len(roModGlobBuf) {
				roModGlobals = append(roModGlobals, t2.ModuleGlobalPin{Global: mg.global, Reg: t2.Reg(mg.reg)})
			}
		}
	}
	var csGP, csFP regMask
	var csABI bool
	var privOwner []int32
	allowPMULL := shared.ARM64SupportsPMULL()
	if sc != nil {
		csGP = sc.calleeSavedGP
		csFP = sc.calleeSavedFP
		csABI = csGP != 0 || csFP != 0
		privOwner = sc.privateGlobalOwner
		allowPMULL = sc.arm64Features.Has(shared.ARM64PMULL)
	}
	var t2ModGlobBuf [16]t2.ModuleGlobalPin
	var retFacts []analysis.ReturnFact
	memNoGrowKnown, memNoGrow := false, false
	if sc != nil {
		retFacts = sc.calleeReturnFacts
		if sc.memNoGrowMod != m {
			sc.memNoGrowMod = m
			sc.memNoGrow = !t2.ModuleHasMemGrow(m)
		}
		memNoGrowKnown = true
		memNoGrow = sc.memNoGrow
	}
	if err := ir.Optimize(&t2.OptimizeConfig{
		Module:               m,
		FuncIdx:              funcIdx,
		BodyLen:              len(body),
		GuardMode:            effGuardMode,
		FastTier:             fastTier,
		ForceAll:             (forceAll && !forceT2) || (tierUpHot && !forceT2 && len(ir.RPO) <= 2048 && len(ir.Nodes) <= 32768),
		LazyCompile:          lazyCompile,
		SmallModule:          smallMod,
		MemNoGrowKnown:       memNoGrowKnown,
		MemNoGrow:            memNoGrow,
		AllowPMULL:           allowPMULL,
		AllowFullSIMD:        true,
		V6GCMode:             v6GCMode,
		V6ReadOnly:           v6ReadOnly,
		CalleeClobbers:       calleeClobbers,
		CalleeReturnFacts:    retFacts,
		PrivateGlobalOwner:   privOwner,
		GlobalInitOnlyWriter: globalInitOnlyWriter,
		ModGlobals:           toT2ModGlobalsInto(t2ModGlobBuf[:0], modGlobals),
		ROModGlobals:         roModGlobals,
		CalleeSavedGP:        t2.RegMask(csGP),
		CalleeSavedFP:        t2.RegMask(csFP),
		ExcludeGP:            t2.RegMask(excludeGP),
		CalleeSavedABI:       csABI,
	}); err != nil {
		return nil, nil, 0, err
	}
	if sc != nil {
		sc.lastReturnFact = ir.ExtractReturnFact()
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
	var prevLocalSlot []uint32
	var prevLocals []localDef
	var prevGlobalReg []Reg
	var prevRelocs []callReloc
	var f *zT1Fn
	if sc != nil {
		prevGCHelperUses = sc.fnState.gcHelperUses
		prevUsedARM64Features = sc.fnState.usedARM64Features
		prevLocalSlot = sc.fnState.localSlot[:0]
		prevLocals = sc.fnState.locals[:0]
		prevRelocs = sc.relocs[:0]
		for _, g := range sc.fnState.globalPinIndices[:sc.fnState.nGlobalPins] {
			if int(g) < len(sc.fnState.globalReg) {
				sc.fnState.globalReg[g] = regNone
			}
		}
		prevGlobalReg = sc.fnState.globalReg[:0]
		f = &sc.fnState
	} else {
		f = &zT1Fn{}
	}
	*f = zT1Fn{
		m:                         m,
		ft:                        ft,
		a:                         sc.asm,
		sc:                        sc,
		localType:                 localTypes,
		localSlot:                 prevLocalSlot,
		locals:                    prevLocals,
		globalReg:                 prevGlobalReg,
		relocs:                    prevRelocs,
		guardMode:                 effGuardMode,
		policy:                    policy,
		moduleEH:                  hints.flags.has(hintModuleEH),
		memSizeReg:                X27,
		globalCellReg:             regNone,
		memLimitReg:               regNone,
		trapCellReg:               regNone,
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
		sharedTailAdapterReturn:   sc != nil && sc.sharedTailAdapterReturn,
		sharedTailAdapterShape:    -1,
		gcFrameRoots:              gcFrameRoots,
		calleeHints:               calleeHints,
	}
	if !ir.HasGCAlloc {
		if !(v6AllocMode && !ir.HasAnyCall && !ir.HasAllocCall && !ir.HasTailCall && !ir.HasThrow && !hints.flags.has(hintHasNonDirectCall) && !hints.hasTailTransfer()) && gcFrameRoots != nil && gcFrameRoots.Candidate && (!v6NoGC || gcFrameRoots.AllocationMaskCount() > 0) {
			if sc != nil {
				sc.fnState.gcHelperUses = prevGCHelperUses
				sc.fnState.usedARM64Features = prevUsedARM64Features
			}
			return nil, nil, 0, errRailIRFallback
		}
		f.gcFrameRoots = nil
	} else {
		ir.EnsureIdomForGC()
	}
	if effGuardMode || len(m.Memories) == 0 || gcStructHelpers || gcArrayHelpers {
		// Match Level 1: explicit GC paths read linear memory bounds from basedata
		// and never reserve X24/X27 as a cross-call memSizeReg.
		f.memSizeReg = regNone
	}
	f.installModuleGlobals(modGlobals)
	emMark := ir.TmpSlab.Mark()
	defer ir.TmpSlab.Rewind(emMark)
	var mem64MinBytes uint64
	if ir.MemAddr64 && m != nil {
		if mt, ok := m.MemoryType(0); ok && !mt.Shared && mt.Limits.Addr64 {
			if shift := mt.EffectivePageSizeLog2(); shift < 64 && mt.Limits.Min <= (^uint64(0)>>shift) {
				mem64MinBytes = mt.Limits.Min << shift
			}
		}
	}
	em := irEmitter{
		f:             f,
		ir:            ir,
		wrapperABI:    !regABI,
		fastTier:      fastTier,
		mem64MinBytes: mem64MinBytes,
		modGlobals:    modGlobals,
		x16DecodeVal:  railIRNoVal,
		x16Mem64Val:   railIRNoVal,
		branchPatches: irArenaCap[irBranchPatch](ir.TmpSlab, max(64, len(ir.RPO)*2)),
		tablePatches:  irArenaCap[irTablePatch](ir.TmpSlab, max(64, len(ir.TableTargets))),
		coldStubs:     irArenaCap[irColdEdgeStub](ir.TmpSlab, max(32, len(ir.RPO))),
		jumpTables:    irArenaCap[irJumpTable](ir.TmpSlab, 8),
		gpMoves0:      irArenaCap[irParMove](ir.TmpSlab, 16),
		fpMoves0:      irArenaCap[irParMove](ir.TmpSlab, 16),
		gpMoves1:      irArenaCap[irParMove](ir.TmpSlab, 16),
		fpMoves1:      irArenaCap[irParMove](ir.TmpSlab, 16),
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
		sc.relocs = f.relocs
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
	return t2.FuncCallsCanGCAlloc(m, ir)
}
