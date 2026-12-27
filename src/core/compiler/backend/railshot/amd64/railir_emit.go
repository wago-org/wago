// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"encoding/binary"
	"math"
	"math/bits"
	"os"
	goruntime "runtime"
	"unsafe"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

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
	if off > 0x7FFF_FFE0 {
		return 0, false
	}
	return int32(off), true
}

func irMemSizeBytes(sub uint8) int {
	switch sub {
	case irMemI8S, irMemI8U:
		return 1
	case irMemI16S, irMemI16U:
		return 2
	case irMemI32, irMemI32S, irMemI32U, irMemF32:
		return 4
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

type irBranchPatch struct {
	at       int
	target   uint16 // target block ID (unused if toEpil or stubIdx >= 0)
	stubIdx  int    // >= 0 if jumping to cold edge stub
	toEpil   bool
	selfBack bool // true if branch is a self-backedge (jump to loopScalarOff when >= 0)
}

type irTablePatch struct {
	tableOff int
	entryIdx int
	target   uint16
	stubIdx  int
}

type irOutTable struct {
	leaPatch   int
	bid        uint16
	tableStart uint32
	tableCount uint32
}

type irColdEdgeStub struct {
	pred   uint16
	succ   uint16
	off    int
	branch int
	isBack bool
}

type irMoveKind uint8

const (
	irLocReg irMoveKind = iota
	irLocSlot
	irLocConst
	irLocAltFP
)

type irMoveLoc struct {
	kind  irMoveKind
	reg   Reg
	slot  int16
	imm64 uint64
	typ   machineType
	alt   irAltHome
}

func (l irMoveLoc) equal(o irMoveLoc) bool {
	if l.kind != o.kind {
		return false
	}
	switch l.kind {
	case irLocReg:
		return l.reg == o.reg
	case irLocSlot:
		return l.slot == o.slot
	case irLocAltFP:
		return l.alt == o.alt
	default:
		return l.imm64 == o.imm64 && l.typ == o.typ
	}
}

type irParMove struct {
	dst irMoveLoc
	src irMoveLoc
}

type irEmitter struct {
	f                 *fn
	ir                *irFunc
	spillBase         int32
	callSaveBase      int32
	frameSize         int32
	wrapperABI        bool
	shrinkWrapCalls   bool
	extraClobberGP    regMask
	extraClobberFP    regMask
	wrapperResPtrOff  int32
	indirectTargetOff int32
	wrapperCallBufOff int32
	simdSaveOff       int32
	modGlobals        []moduleGlobalPin
	branchPatches     []irBranchPatch
	tablePatches      []irTablePatch
	outTables         []irOutTable
	coldStubs         []irColdEdgeStub
	gpMoves0          []irParMove
	fpMoves0          []irParMove
	useCount          []uint16
	fused             []bool
	flagsOnly         []bool
	curEmitNode       uint16
	zfVal             uint16 // SSA node whose value currently defines ZF in EFLAGS (or railIRNoVal)
	zfWidth           bool   // false=32-bit, true=64-bit
	zfSignValid       bool   // true if OF=0 & SF=sign(zfVal) (from TEST/AND/OR/XOR)
	cmpFlagVal        uint16 // SSA compare/cond node whose result currently lives in EFLAGS (or railIRNoVal)
	cmpFlagCC         Cond   // condition code for cmpFlagVal
	rdxGlobalsValid   bool   // RDX currently holds [RBX - offGlobalsPtr]
	raxVal            uint16
	rdxVal            uint16
	xmm0Val           uint16
	xmm1Val           uint16
	xmm1Mask          uint64 // cached f32/f64 abs/neg bitmask currently in XMM1 (0 = unknown)
	skipSpillStore    bool
	skippedSpillGP    uint16 // SSA node whose [RSP+homeSlot] spill store was skipped (lives only in RAX)
}

func (e *irEmitter) modGlobalRegOf(g uint32) (Reg, bool) {
	for _, mg := range e.modGlobals {
		if mg.global == g {
			return mg.reg, true
		}
	}
	return regNone, false
}

func (e *irEmitter) spillOff(slot int16) int32 {
	return e.spillBase + int32(slot)*8
}

func (e *irEmitter) nodeAltHome(nd *irNode) irAltHome {
	if len(e.ir.altHomes) == 0 || len(e.ir.nodes) == 0 {
		return irAltHome{}
	}
	base := uintptr(unsafe.Pointer(&e.ir.nodes[0]))
	ptr := uintptr(unsafe.Pointer(nd))
	if ptr < base {
		return irAltHome{}
	}
	idx := (ptr - base) / unsafe.Sizeof(irNode{})
	if idx >= uintptr(len(e.ir.altHomes)) {
		return irAltHome{}
	}
	return e.ir.altHomes[idx]
}

func (e *irEmitter) emitLoadAltFP(dst Reg, ah irAltHome, is64 bool) {
	a := e.f.a
	switch ah.kind {
	case irAltHi32:
		a.Rorx(dst, ah.reg, 32, true)
		a.MovRegReg32(dst, dst)
	case irAltFPScalar:
		a.MovXmmToGpr(dst, ah.reg, is64)
	case irAltFPLane32:
		a.Pextrd(dst, ah.reg, ah.lane)
	case irAltFPLane64:
		a.Pextrq(dst, ah.reg, ah.lane)
	}
}

func (e *irEmitter) emitStoreAltFP(ah irAltHome, src Reg, is64 bool) {
	a := e.f.a
	switch ah.kind {
	case irAltHi32:
		e.rdxVal = railIRNoVal
		if src != RDX {
			a.MovRegReg32(RDX, src)
		}
		a.ShiftImm(4, RDX, 32, true)     // SHL RDX, 32
		a.MovRegReg32(ah.reg, ah.reg)    // zero old upper 32 bits, preserving low 32 bits
		a.AluRR(0x09, ah.reg, RDX, true) // OR ah.reg, RDX
	case irAltFPScalar:
		a.MovGprToXmm(ah.reg, src, is64)
	case irAltFPLane32:
		a.Pinsrd(ah.reg, src, ah.lane)
	case irAltFPLane64:
		a.Pinsrq(ah.reg, src, ah.lane)
	}
}

func (e *irEmitter) valLoc(v uint16) irMoveLoc {
	nd := &e.ir.nodes[v]
	if nd.op.isConst() && nd.physReg == regNone {
		return irMoveLoc{kind: irLocConst, imm64: nd.imm64, typ: nd.typ}
	}
	if nd.physReg != regNone {
		return irMoveLoc{kind: irLocReg, reg: nd.physReg, typ: nd.typ}
	}
	if int(v) < len(e.ir.altHomes) && e.ir.altHomes[v].kind != irAltNone {
		return irMoveLoc{kind: irLocAltFP, alt: e.ir.altHomes[v], typ: nd.typ}
	}
	return irMoveLoc{kind: irLocSlot, slot: nd.homeSlot, typ: nd.typ}
}

func (e *irEmitter) loadImmGP(dst Reg, imm uint64, is64 bool) {
	a := e.f.a
	if imm == 0 {
		a.XorSelf32(dst)
		return
	}
	if !is64 {
		a.MovImm32(dst, int32(uint32(imm)))
		return
	}
	if imm <= 0x7FFF_FFFF {
		a.MovImm32(dst, int32(imm))
		return
	}
	a.MovImm64(dst, imm)
}

func (e *irEmitter) emitUcomis(x, y Reg, f64 bool) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VUcomis(x, y, f64)
	} else {
		e.f.a.Ucomis(x, y, f64)
	}
}

func (e *irEmitter) emitUcomisImm(x Reg, bits uint64, f64 bool) {
	if e.f.cpuHas(shared.AMD64AVX) && bits != 0 {
		site := e.f.a.VUcomiRipPlaceholder(x, f64)
		e.recordFPConst(bits, f64, site)
		return
	}
	e.loadImmFP(1, bits, f64)
	e.emitUcomis(x, 1, f64)
}

func (e *irEmitter) emitCvtsi2f(d, gpr Reg, f64, wide bool) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VPxor(d, d, d)
		e.f.a.VCvtsi2f(d, d, gpr, f64, wide)
	} else {
		e.f.a.Cvtsi2f(d, gpr, f64, wide)
	}
}

func (e *irEmitter) emitFMov(dst, src Reg, f64 bool) {
	if dst == src {
		return
	}
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VMovaps(dst, src)
	} else {
		e.f.a.FMov(dst, src, f64)
	}
}

func (e *irEmitter) recordFPConst(imm uint64, is64 bool, site int) {
	if is64 {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], imm)
		e.f.recordConst(b[:], site)
	} else {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(imm))
		e.f.recordConst(b[:], site)
	}
}

func (e *irEmitter) loadImmFP(dst Reg, imm uint64, is64 bool) {
	if dst == 1 {
		e.xmm1Mask = 0
	}
	a := e.f.a
	if imm == 0 {
		// XOR self zeroes the XMM register cleanly without GP traffic.
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VPxor(dst, dst, dst)
		} else {
			a.SseRR(0x66, 0xEF, dst, dst, false) // PXOR dst, dst
		}
		return
	}
	var site int
	if e.f.cpuHas(shared.AMD64AVX) {
		site = a.VMovsRipPlaceholder(dst, is64)
	} else {
		site = a.MovsRipPlaceholder(dst, is64)
	}
	e.recordFPConst(imm, is64, site)
}

func (e *irEmitter) emitRematGlobalGetGP(dst Reg, nd *irNode) {
	a := e.f.a
	if reg, ok := e.modGlobalRegOf(nd.imm32); ok {
		if dst != reg {
			if nd.typ == mtI64 {
				a.MovReg64(dst, reg)
			} else {
				a.MovRegReg32(dst, reg)
			}
		}
		return
	}
	if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
		if e.rdxGlobalsValid && dst != RDX {
			if nd.typ == mtI64 {
				a.Load64(dst, RDX, directOff)
			} else {
				a.Load32(dst, RDX, directOff)
			}
			return
		}
		if dst == RDX {
			e.rdxGlobalsValid = false
		}
		a.Load64(dst, RBX, -int32(offGlobalsPtr))
		if nd.typ == mtI64 {
			a.Load64(dst, dst, directOff)
		} else {
			a.Load32(dst, dst, directOff)
		}
		return
	}
	if dst == RDX {
		e.rdxGlobalsValid = false
	}
	a.Load64(dst, RBX, -int32(offGlobalsPtr))
	a.Load64(dst, dst, int32(nd.imm32)*8)
	if nd.typ == mtI64 {
		a.Load64(dst, dst, 0)
	} else {
		a.Load32(dst, dst, 0)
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
			e.f.a.Load64(dst, RBX, ea)
		} else {
			e.f.a.Load32(dst, RBX, ea)
		}
		return
	}
	baseReg := e.ir.nodes[nd.arg0].physReg
	imm := e.ir.nodes[nd.arg1].imm64
	is64 := nd.op == irI64Add || nd.op == irI64Sub
	var delta int32
	if is64 {
		d64 := int64(imm)
		if nd.op == irI64Sub {
			d64 = -d64
		}
		delta = int32(d64)
	} else {
		delta = int32(imm)
		if nd.op == irI32Sub {
			delta = -delta
		}
	}
	e.f.a.LeaDispW(dst, baseReg, delta, is64)
}

func (e *irEmitter) loadGP(v uint16, scratch Reg) Reg {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return nd.physReg
	}
	if nd.op.isConst() {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		e.loadImmGP(scratch, nd.imm64, nd.typ == mtI64)
		return scratch
	}
	if nd.remat {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		e.emitRematAddGP(scratch, nd)
		return scratch
	}
	if v != railIRNoVal {
		if scratch == RAX {
			if v == e.raxVal {
				return RAX
			}
			if v == e.rdxVal {
				e.f.a.MovReg64(RAX, RDX)
				e.raxVal = v
				return RAX
			}
		} else if scratch == RDX {
			if v == e.rdxVal {
				return RDX
			}
			if v == e.raxVal {
				e.f.a.MovReg64(RDX, RAX)
				e.rdxVal = v
				return RDX
			}
		} else {
			if v == e.raxVal {
				e.f.a.MovReg64(scratch, RAX)
				return scratch
			}
			if v == e.rdxVal {
				e.f.a.MovReg64(scratch, RDX)
				return scratch
			}
		}
	}
	if int(v) < len(e.ir.altHomes) && e.ir.altHomes[v].kind != irAltNone {
		e.emitLoadAltFP(scratch, e.ir.altHomes[v], nd.typ == mtI64)
	} else if nd.typ == mtI64 {
		e.f.a.LoadRsp64(scratch, e.spillOff(nd.homeSlot))
	} else {
		e.f.a.LoadRsp32(scratch, e.spillOff(nd.homeSlot))
	}
	if scratch == RAX {
		e.raxVal = v
	} else if scratch == RDX {
		e.rdxVal = v
	}
	return scratch
}

func (e *irEmitter) loadGPNoFlags(v uint16, scratch Reg) Reg {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return nd.physReg
	}
	if nd.op.isConst() {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		if nd.typ == mtI64 && nd.imm64 > 0x7FFF_FFFF {
			e.f.a.MovImm64(scratch, nd.imm64)
		} else {
			e.f.a.MovImm32(scratch, int32(uint32(nd.imm64)))
		}
		return scratch
	}
	if nd.remat {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		e.emitRematAddGP(scratch, nd)
		return scratch
	}
	if v != railIRNoVal {
		if scratch == RAX {
			if v == e.raxVal {
				return RAX
			}
			if v == e.rdxVal {
				e.f.a.MovReg64(RAX, RDX)
				e.raxVal = v
				return RAX
			}
		} else if scratch == RDX {
			if v == e.rdxVal {
				return RDX
			}
			if v == e.raxVal {
				e.f.a.MovReg64(RDX, RAX)
				e.rdxVal = v
				return RDX
			}
		}
	}
	if int(v) < len(e.ir.altHomes) && e.ir.altHomes[v].kind != irAltNone {
		e.emitLoadAltFP(scratch, e.ir.altHomes[v], nd.typ == mtI64)
	} else if nd.typ == mtI64 {
		e.f.a.LoadRsp64(scratch, e.spillOff(nd.homeSlot))
	} else {
		e.f.a.LoadRsp32(scratch, e.spillOff(nd.homeSlot))
	}
	if scratch == RAX {
		e.raxVal = v
	} else if scratch == RDX {
		e.rdxVal = v
	}
	return scratch
}

func (e *irEmitter) loadFP(v uint16, scratch Reg) Reg {
	nd := &e.ir.nodes[v]
	if nd.physReg != regNone {
		return nd.physReg
	}
	if nd.op.isConst() {
		if scratch == 0 {
			e.xmm0Val = railIRNoVal
		} else if scratch == 1 {
			e.xmm1Val = railIRNoVal
			e.xmm1Mask = 0
		}
		e.loadImmFP(scratch, nd.imm64, nd.typ == mtF64)
		return scratch
	}
	if v != railIRNoVal {
		if scratch == 0 && v == e.xmm0Val {
			return 0
		}
		if scratch == 1 && v == e.xmm1Val {
			return 1
		}
	}
	e.f.a.FLoadDisp(scratch, RSP, e.spillOff(nd.homeSlot), nd.typ == mtF64)
	if scratch == 0 {
		e.xmm0Val = v
	} else if scratch == 1 {
		e.xmm1Val = v
		e.xmm1Mask = 0
	}
	return scratch
}

func (e *irEmitter) destGP(nd *irNode, scratch Reg) Reg {
	if nd.physReg != regNone {
		return nd.physReg
	}
	return scratch
}

func (e *irEmitter) commitGP(nd *irNode, r Reg) {
	if nd.physReg == regNone {
		if ah := e.nodeAltHome(nd); ah.kind != irAltNone {
			e.emitStoreAltFP(ah, r, nd.typ == mtI64)
			if r == RAX {
				e.raxVal = e.curEmitNode
			}
			return
		}
		if nd.homeSlot >= 0 {
			if e.skipSpillStore && r == RAX {
				e.raxVal = e.curEmitNode
				e.skippedSpillGP = e.curEmitNode
				return
			}
			e.f.a.StoreRsp64(e.spillOff(nd.homeSlot), r)
			if r == RAX {
				e.raxVal = e.curEmitNode
				e.skippedSpillGP = railIRNoVal
			}
		}
	}
}

func (e *irEmitter) destFP(nd *irNode, scratch Reg) Reg {
	if nd.physReg != regNone {
		return nd.physReg
	}
	return scratch
}

func (e *irEmitter) commitFP(nd *irNode, r Reg) {
	if nd.physReg == regNone && nd.homeSlot >= 0 {
		if e.skipSpillStore && r == 0 {
			e.xmm0Val = e.curEmitNode
			return
		}
		e.f.a.FStoreDisp(RSP, e.spillOff(nd.homeSlot), r, nd.typ == mtF64)
		if r == 0 {
			e.xmm0Val = e.curEmitNode
		}
	}
}

func (e *irEmitter) emitSingleMove(dst, src irMoveLoc, isFloat bool) {
	if isFloat {
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.xmm1Mask = 0
	} else {
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
	}
	if dst.equal(src) {
		return
	}
	a := e.f.a
	if !isFloat {
		switch {
		case dst.kind == irLocReg && src.kind == irLocReg:
			if dst.typ == mtI64 || src.typ == mtI64 {
				a.MovReg64(dst.reg, src.reg)
			} else {
				a.MovRegReg32(dst.reg, src.reg)
			}
		case dst.kind == irLocReg && src.kind == irLocSlot:
			if dst.typ == mtI64 || src.typ == mtI64 {
				a.LoadRsp64(dst.reg, e.spillOff(src.slot))
			} else {
				a.LoadRsp32(dst.reg, e.spillOff(src.slot))
			}
		case dst.kind == irLocReg && src.kind == irLocConst:
			e.loadImmGP(dst.reg, src.imm64, src.typ == mtI64)
		case dst.kind == irLocSlot && src.kind == irLocReg:
			a.StoreRsp64(e.spillOff(dst.slot), src.reg)
		case dst.kind == irLocSlot && src.kind == irLocSlot:
			// Use RDX (not RAX!) so we never clobber emitParallelMoves's tmpReg (RAX)!
			a.LoadRsp64(RDX, e.spillOff(src.slot))
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocSlot && src.kind == irLocConst:
			e.loadImmGP(RDX, src.imm64, src.typ == mtI64)
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocReg && src.kind == irLocAltFP:
			e.emitLoadAltFP(dst.reg, src.alt, dst.typ == mtI64 || src.typ == mtI64)
		case dst.kind == irLocAltFP && src.kind == irLocReg:
			e.emitStoreAltFP(dst.alt, src.reg, dst.typ == mtI64 || src.typ == mtI64)
		case dst.kind == irLocAltFP && src.kind == irLocConst:
			e.loadImmGP(RDX, src.imm64, src.typ == mtI64)
			e.emitStoreAltFP(dst.alt, RDX, src.typ == mtI64)
		case dst.kind == irLocAltFP && src.kind == irLocSlot:
			a.LoadRsp64(RDX, e.spillOff(src.slot))
			e.emitStoreAltFP(dst.alt, RDX, dst.typ == mtI64 || src.typ == mtI64)
		case dst.kind == irLocSlot && src.kind == irLocAltFP:
			e.emitLoadAltFP(RDX, src.alt, dst.typ == mtI64 || src.typ == mtI64)
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocAltFP && src.kind == irLocAltFP:
			e.emitLoadAltFP(RDX, src.alt, dst.typ == mtI64 || src.typ == mtI64)
			e.emitStoreAltFP(dst.alt, RDX, dst.typ == mtI64 || src.typ == mtI64)
		}
		return
	}
	switch {
	case dst.kind == irLocReg && src.kind == irLocReg:
		e.emitFMov(dst.reg, src.reg, true)
	case dst.kind == irLocReg && src.kind == irLocSlot:
		a.FLoadDisp(dst.reg, RSP, e.spillOff(src.slot), src.typ == mtF64)
	case dst.kind == irLocReg && src.kind == irLocConst:
		e.loadImmFP(dst.reg, src.imm64, src.typ == mtF64)
	case dst.kind == irLocSlot && src.kind == irLocReg:
		a.FStoreDisp(RSP, e.spillOff(dst.slot), src.reg, dst.typ == mtF64)
	case dst.kind == irLocSlot && src.kind == irLocSlot:
		// Use XMM1 (not XMM0!) so we never clobber emitParallelMoves's tmpReg (XMM0)!
		f64 := src.typ == mtF64 || dst.typ == mtF64
		a.FLoadDisp(1, RSP, e.spillOff(src.slot), f64)
		a.FStoreDisp(RSP, e.spillOff(dst.slot), 1, f64)
	case dst.kind == irLocSlot && src.kind == irLocConst:
		e.loadImmFP(1, src.imm64, src.typ == mtF64)
		a.FStoreDisp(RSP, e.spillOff(dst.slot), 1, dst.typ == mtF64)
	}
}

// emitParallelMoves executes simultaneous register/slot moves safely using a
// cycle-breaker register (RDX for GP during call staging? Note: caller passes
// cycleTmp — RAX for edge moves, R11/stack if RAX is in moves; for call arg
// staging RAX/RCX/RDX are targets so we use XCHG for 2-cycles or a scratch slot!).
func (e *irEmitter) emitParallelMoves(moves []irParMove, isFloat bool, tmpReg Reg) {
	if isFloat {
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.xmm1Mask = 0
	} else {
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
	}
	if len(moves) == 0 {
		return
	}
	var pendingBuf [8]irParMove
	var constsBuf [8]irParMove
	pending := pendingBuf[:0]
	consts := constsBuf[:0]
	var hi32DstMask regMask
	if !isFloat {
		for _, m := range moves {
			if !m.dst.equal(m.src) && m.dst.kind == irLocAltFP && m.dst.alt.kind == irAltHi32 {
				hi32DstMask = hi32DstMask.add(m.dst.alt.reg)
			}
		}
	}
	for _, m := range moves {
		if m.dst.equal(m.src) {
			continue
		}
		// Keep const -> R in pending whenever another move writes Hi32(R), so the
		// 32/64-bit immediate write runs BEFORE Hi32(R) instead of zeroing it.
		if m.src.kind == irLocConst && (isFloat || m.dst.kind != irLocReg || !hi32DstMask.has(m.dst.reg)) {
			consts = append(consts, m)
		} else {
			pending = append(pending, m)
		}
	}
	var zeroExtMask regMask
	for len(pending) > 0 {
		ready := -1
		for i := range pending {
			clobbers := false
			for j := range pending {
				if i == j {
					continue
				}
				if pending[i].dst.equal(pending[j].src) ||
					(!isFloat && pending[i].dst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.kind == irAltHi32 && pending[i].dst.reg == pending[j].src.alt.reg) ||
					(!isFloat && pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.kind == irAltHi32 && pending[j].src.kind == irLocReg && pending[i].dst.alt.reg == pending[j].src.reg) ||
					(!isFloat && pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.kind == irAltHi32 && pending[j].dst.kind == irLocReg && pending[i].dst.alt.reg == pending[j].dst.reg) {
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
		// Pure cycle: break using XCHG for GP reg/Hi32 cycles (when src reg is also a
		// pending GP reg dst so live-through regs are never clobbered), or scratch tmpReg.
		hasPendingRegDst := func(r Reg) bool {
			for k := range pending {
				if pending[k].dst.kind == irLocReg && pending[k].dst.reg == r {
					return true
				}
			}
			return false
		}
		hasPendingHi32Dst := func(r Reg) bool {
			for k := range pending {
				if pending[k].dst.kind == irLocAltFP && pending[k].dst.alt.kind == irAltHi32 && pending[k].dst.alt.reg == r {
					return true
				}
			}
			return false
		}
		if !isFloat {
			swapIdx := -1
			for i := range pending {
				if pending[i].dst.kind == irLocReg && pending[i].src.kind == irLocReg && hasPendingRegDst(pending[i].src.reg) {
					swapIdx = i
					break
				}
			}
			if swapIdx >= 0 {
				m := pending[swapIdx]
				e.f.a.Xchg64(m.dst.reg, m.src.reg)
				if m.dst.typ == mtI32 && len(e.ir.altHomes) > 0 {
					zeroExtMask = zeroExtMask.add(m.dst.reg)
				}
				oldDst, oldSrc := m.dst, m.src
				pending[swapIdx] = pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				for j := range pending {
					if pending[j].src.equal(oldDst) {
						pending[j].src = oldSrc
					} else if pending[j].src.equal(oldSrc) {
						pending[j].src = oldDst
					} else if pending[j].src.kind == irLocAltFP && pending[j].src.alt.kind == irAltHi32 {
						if pending[j].src.alt.reg == oldDst.reg {
							pending[j].src.alt.reg = oldSrc.reg
						} else if pending[j].src.alt.reg == oldSrc.reg {
							pending[j].src.alt.reg = oldDst.reg
						}
					}
				}
				continue
			}
			// Break GP reg <- Hi32(S) cycles via XCHG64(D, S) without touching tmpReg/RAX
			// (critical for call arg staging where RAX already holds Arg 0!).
			hiSwapIdx := -1
			for i := range pending {
				if pending[i].dst.kind == irLocReg &&
					pending[i].src.kind == irLocAltFP && pending[i].src.alt.kind == irAltHi32 &&
					pending[i].dst.reg != pending[i].src.alt.reg &&
					hasPendingRegDst(pending[i].src.alt.reg) &&
					!hasPendingHi32Dst(pending[i].dst.reg) && !hasPendingHi32Dst(pending[i].src.alt.reg) {
					hiSwapIdx = i
					break
				}
			}
			if hiSwapIdx >= 0 {
				rD := pending[hiSwapIdx].dst.reg
				rS := pending[hiSwapIdx].src.alt.reg
				e.f.a.Xchg64(rD, rS)
				for j := range pending {
					if pending[j].src.kind == irLocReg {
						if pending[j].src.reg == rD {
							pending[j].src.reg = rS
							if pending[j].dst.equal(pending[j].src) && pending[j].dst.typ == mtI32 && len(e.ir.altHomes) > 0 {
								zeroExtMask = zeroExtMask.add(pending[j].dst.reg)
							}
						} else if pending[j].src.reg == rS {
							pending[j].src.reg = rD
							if pending[j].dst.equal(pending[j].src) && pending[j].dst.typ == mtI32 && len(e.ir.altHomes) > 0 {
								zeroExtMask = zeroExtMask.add(pending[j].dst.reg)
							}
						}
					} else if pending[j].src.kind == irLocAltFP && pending[j].src.alt.kind == irAltHi32 {
						if pending[j].src.alt.reg == rD {
							pending[j].src.alt.reg = rS
						} else if pending[j].src.alt.reg == rS {
							pending[j].src.alt.reg = rD
						}
					}
				}
				continue
			}
		}
		pickIdx := 0
		if !isFloat {
			for i := range pending {
				if pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.kind == irAltHi32 {
					hr := pending[i].dst.alt.reg
					blocked := false
					for k := range pending {
						if k != i && ((pending[k].dst.kind == irLocReg && pending[k].dst.reg == hr) ||
							(pending[k].src.kind == irLocReg && pending[k].src.reg == hr)) {
							blocked = true
							break
						}
					}
					if blocked {
						continue
					}
				}
				pickIdx = i
				break
			}
		}
		m := pending[pickIdx]
		if isFloat && m.dst.kind == irLocReg && m.src.kind == irLocReg {
			// Prefer a free scratch XMM register (XMM0/XMM1) to break FP
			// cycles purely in the FP/VEX domain (zero stack traffic, zero
			// GP<->XMM cross-domain stalls). On all CFG edges XMM0 and XMM1
			// are never allocated, so tmpReg (XMM0) is always free.
			tmpUsed := false
			xmm1Used := false
			for k := range moves {
				if moves[k].dst.kind == irLocReg {
					if moves[k].dst.reg == tmpReg {
						tmpUsed = true
					}
					if moves[k].dst.reg == 1 {
						xmm1Used = true
					}
				}
				if moves[k].src.kind == irLocReg {
					if moves[k].src.reg == tmpReg {
						tmpUsed = true
					}
					if moves[k].src.reg == 1 {
						xmm1Used = true
					}
				}
			}
			if !tmpUsed {
				// Fall through to the k-cycle breaker using tmpReg (k+1 moves).
				goto breakWithTmp
			}
			if !xmm1Used {
				e.emitFMov(1, m.dst.reg, true)
				e.emitFMov(m.dst.reg, m.src.reg, true)
				e.emitFMov(m.src.reg, 1, true)
			} else {
				// Preserve RAX around FP cycle swaps so live incoming GP params
				// (intArgRegs[0] == RAX) or live GP values are never clobbered.
				e.f.a.Push(RAX)
				e.f.a.MovXmmToGpr(RAX, m.dst.reg, true)
				e.emitFMov(m.dst.reg, m.src.reg, true)
				e.f.a.MovGprToXmm(m.src.reg, RAX, true)
				e.f.a.Pop(RAX)
			}
			oldDst, oldSrc := m.dst, m.src
			pending[pickIdx] = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for j := range pending {
				if pending[j].src.equal(oldDst) {
					pending[j].src = oldSrc
				} else if pending[j].src.equal(oldSrc) {
					pending[j].src = oldDst
				}
			}
			continue
		}
	breakWithTmp:
		useTmp := tmpReg
		if !isFloat {
			regUsedInMoves := func(r Reg) bool {
				for k := range moves {
					if moves[k].dst.kind == irLocReg && moves[k].dst.reg == r {
						return true
					}
					if moves[k].src.kind == irLocReg && moves[k].src.reg == r {
						return true
					}
					if moves[k].dst.kind == irLocAltFP && moves[k].dst.alt.kind == irAltHi32 && moves[k].dst.alt.reg == r {
						return true
					}
					if moves[k].src.kind == irLocAltFP && moves[k].src.alt.kind == irAltHi32 && moves[k].src.alt.reg == r {
						return true
					}
				}
				return false
			}
			if regUsedInMoves(useTmp) {
				for _, cand := range [...]Reg{RCX, RAX, RDX} {
					if cand == RDX {
						rdxBusy := false
						for k := range pending {
							if pending[k].dst.kind == irLocSlot || pending[k].dst.kind == irLocAltFP {
								rdxBusy = true
								break
							}
						}
						if rdxBusy {
							continue
						}
					}
					if !regUsedInMoves(cand) {
						useTmp = cand
						break
					}
				}
			}
		}
		tmpTyp := mtI64
		if isFloat {
			tmpTyp = mtF64
		}
		tmpLoc := irMoveLoc{kind: irLocReg, reg: useTmp, typ: tmpTyp}
		e.emitSingleMove(tmpLoc, m.dst, isFloat)
		e.emitSingleMove(m.dst, m.src, isFloat)
		oldDst := m.dst
		pending[pickIdx] = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for j := range pending {
			if pending[j].src.equal(oldDst) {
				pending[j].src = irMoveLoc{kind: irLocReg, reg: useTmp, typ: pending[j].src.typ}
			} else if !isFloat && oldDst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.kind == irAltHi32 && pending[j].src.alt.reg == oldDst.reg {
				pending[j].src.alt.reg = useTmp
			}
		}
	}
	if !isFloat {
		for z := zeroExtMask &^ hi32DstMask; z != 0; z &= z - 1 {
			r := Reg(bits.TrailingZeros64(uint64(z)))
			e.f.a.MovRegReg32(r, r)
		}
	}
	for _, m := range consts {
		e.emitSingleMove(m.dst, m.src, isFloat)
	}
}

func (e *irEmitter) collectEdgeMoves(pred, succ uint16) (gpMoves, fpMoves []irParMove) {
	gpMoves = e.gpMoves0[:0]
	fpMoves = e.fpMoves0[:0]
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
		srcLoc := e.valLoc(srcVal)
		if dstLoc.equal(srcLoc) {
			continue
		}
		if nd.typ.isFloat() {
			fpMoves = append(fpMoves, irParMove{dst: dstLoc, src: srcLoc})
		} else {
			gpMoves = append(gpMoves, irParMove{dst: dstLoc, src: srcLoc})
		}
	}
	e.gpMoves0 = gpMoves
	e.fpMoves0 = fpMoves
	return
}

func (e *irEmitter) hasEdgeMoves(pred, succ uint16) bool {
	gp, fp := e.collectEdgeMoves(pred, succ)
	return len(gp) > 0 || len(fp) > 0
}

func (e *irEmitter) emitEdgeMoves(pred, succ uint16) {
	gp, fp := e.collectEdgeMoves(pred, succ)
	if len(gp) > 0 && len(fp) > 0 {
		var gpXmmWrite, gpXmmRead, fpXmmWrite, fpXmmRead regMask
		for _, m := range gp {
			if m.dst.kind == irLocAltFP && m.dst.alt.kind != irAltNone && m.dst.alt.kind != irAltHi32 {
				gpXmmWrite = gpXmmWrite.add(m.dst.alt.reg)
			}
			if m.src.kind == irLocAltFP && m.src.alt.kind != irAltNone && m.src.alt.kind != irAltHi32 {
				gpXmmRead = gpXmmRead.add(m.src.alt.reg)
			}
		}
		if gpXmmWrite != 0 || gpXmmRead != 0 {
			for _, m := range fp {
				if m.dst.kind == irLocReg {
					fpXmmWrite = fpXmmWrite.add(m.dst.reg)
				}
				if m.src.kind == irLocReg {
					fpXmmRead = fpXmmRead.add(m.src.reg)
				}
			}
			if (gpXmmWrite & (fpXmmRead | fpXmmWrite)) != 0 {
				if (gpXmmRead & fpXmmWrite) == 0 {
					e.emitParallelMoves(fp, true, 0)
					e.emitParallelMoves(gp, false, RAX)
					return
				}
				e.emitMixedEdgeMoves(gp, fp)
				return
			}
		}
	}
	e.emitParallelMoves(gp, false, RAX)
	e.emitParallelMoves(fp, true, 0)
}

func (e *irEmitter) emitMixedEdgeMoves(gp, fp []irParMove) {
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.xmm1Mask = 0
	type mixedMove struct {
		dst     irMoveLoc
		src     irMoveLoc
		isFloat bool
	}
	xmmAltReg := func(loc irMoveLoc) (Reg, bool) {
		if loc.kind == irLocAltFP && loc.alt.kind != irAltNone && loc.alt.kind != irAltHi32 {
			return loc.alt.reg, true
		}
		return regNone, false
	}
	var hi32DstMask, fpXmmDstMask regMask
	for _, m := range gp {
		if !m.dst.equal(m.src) && m.dst.kind == irLocAltFP && m.dst.alt.kind == irAltHi32 {
			hi32DstMask = hi32DstMask.add(m.dst.alt.reg)
		}
	}
	for _, m := range fp {
		if !m.dst.equal(m.src) && m.dst.kind == irLocReg {
			fpXmmDstMask = fpXmmDstMask.add(m.dst.reg)
		}
	}
	pending := make([]mixedMove, 0, len(gp)+len(fp))
	consts := make([]mixedMove, 0, 4)
	for _, m := range gp {
		if m.dst.equal(m.src) {
			continue
		}
		mm := mixedMove{dst: m.dst, src: m.src, isFloat: false}
		if m.src.kind == irLocConst && (m.dst.kind != irLocReg || !hi32DstMask.has(m.dst.reg)) {
			consts = append(consts, mm)
		} else {
			pending = append(pending, mm)
		}
	}
	for _, m := range fp {
		if m.dst.equal(m.src) {
			continue
		}
		mm := mixedMove{dst: m.dst, src: m.src, isFloat: true}
		if m.src.kind == irLocConst && (m.dst.kind != irLocReg || !fpXmmDstMask.has(m.dst.reg)) {
			consts = append(consts, mm)
		} else {
			pending = append(pending, mm)
		}
	}
	clobbersMove := func(a, b mixedMove) bool {
		if a.isFloat == b.isFloat {
			if a.dst.equal(b.src) {
				return true
			}
			if !a.isFloat {
				if a.dst.kind == irLocReg && b.src.kind == irLocAltFP && b.src.alt.kind == irAltHi32 && a.dst.reg == b.src.alt.reg {
					return true
				}
				if a.dst.kind == irLocAltFP && a.dst.alt.kind == irAltHi32 && b.src.kind == irLocReg && a.dst.alt.reg == b.src.reg {
					return true
				}
				if a.dst.kind == irLocAltFP && a.dst.alt.kind == irAltHi32 && b.dst.kind == irLocReg && a.dst.alt.reg == b.dst.reg {
					return true
				}
				// Scalar XMM write zeroes upper lanes; ensure it runs after any lane read on the same XMM.
				if a.dst.kind == irLocAltFP && a.dst.alt.kind == irAltFPScalar {
					if r, ok := xmmAltReg(b.src); ok && r == a.dst.alt.reg {
						return true
					}
				}
			}
			return false
		}
		if !a.isFloat && b.isFloat {
			if r, ok := xmmAltReg(a.dst); ok {
				if (b.src.kind == irLocReg && b.src.reg == r) || (b.dst.kind == irLocReg && b.dst.reg == r) {
					return true
				}
			}
			return false
		}
		// a.isFloat && !b.isFloat
		if a.dst.kind == irLocReg {
			if r, ok := xmmAltReg(b.src); ok && a.dst.reg == r {
				return true
			}
		}
		return false
	}
	for len(pending) > 0 {
		ready := -1
		for i := range pending {
			clob := false
			for j := range pending {
				if i != j && clobbersMove(pending[i], pending[j]) {
					clob = true
					break
				}
			}
			if !clob {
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
		// Cycle breaker using CFG-edge-free scratch RAX (GP) and XMM0 (full 128-bit FP).
		pickIdx := -1
		for i := range pending {
			if pending[i].isFloat && pending[i].dst.kind == irLocReg {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			for i := range pending {
				if !pending[i].isFloat {
					if r, ok := xmmAltReg(pending[i].dst); ok {
						usedByFP := false
						for k := range pending {
							if k != i && pending[k].isFloat && ((pending[k].src.kind == irLocReg && pending[k].src.reg == r) || (pending[k].dst.kind == irLocReg && pending[k].dst.reg == r)) {
								usedByFP = true
								break
							}
						}
						if usedByFP {
							continue
						}
					}
					if pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.kind == irAltHi32 {
						hr := pending[i].dst.alt.reg
						blocked := false
						for k := range pending {
							if k != i && !pending[k].isFloat && ((pending[k].dst.kind == irLocReg && pending[k].dst.reg == hr) || (pending[k].src.kind == irLocReg && pending[k].src.reg == hr)) {
								blocked = true
								break
							}
						}
						if blocked {
							continue
						}
					}
				}
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			pickIdx = 0
		}
		m := pending[pickIdx]
		if m.isFloat {
			if m.dst.kind == irLocReg {
				if e.f.cpuHas(shared.AMD64AVX) {
					e.f.a.VMovaps(0, m.dst.reg)
				} else {
					e.f.a.SseRR(0x66, 0x6F, 0, m.dst.reg, false) // MOVDQA XMM0, dst
				}
			} else {
				e.emitSingleMove(irMoveLoc{kind: irLocReg, reg: 0, typ: mtF64}, m.dst, true)
			}
			e.emitSingleMove(m.dst, m.src, true)
			oldDst := m.dst
			pending[pickIdx] = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for j := range pending {
				if pending[j].isFloat {
					if pending[j].src.equal(oldDst) {
						pending[j].src = irMoveLoc{kind: irLocReg, reg: 0, typ: pending[j].src.typ}
					}
				} else if oldDst.kind == irLocReg {
					if r, ok := xmmAltReg(pending[j].src); ok && r == oldDst.reg {
						pending[j].src.alt.reg = 0
					}
				}
			}
		} else {
			e.emitSingleMove(irMoveLoc{kind: irLocReg, reg: RAX, typ: mtI64}, m.dst, false)
			e.emitSingleMove(m.dst, m.src, false)
			oldDst := m.dst
			pending[pickIdx] = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for j := range pending {
				if !pending[j].isFloat {
					if pending[j].src.equal(oldDst) {
						pending[j].src = irMoveLoc{kind: irLocReg, reg: RAX, typ: pending[j].src.typ}
					} else if oldDst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.kind == irAltHi32 && pending[j].src.alt.reg == oldDst.reg {
						pending[j].src.alt.reg = RAX
					}
				}
			}
		}
	}
	for _, m := range consts {
		e.emitSingleMove(m.dst, m.src, m.isFloat)
	}
}

func (e *irEmitter) computeUsesAndFusions() {
	n := len(e.ir.nodes)
	if len(e.ir.raUseCount) < n {
		e.ir.raUseCount = append(e.ir.raUseCount, make([]uint16, n-len(e.ir.raUseCount))...)
	}
	if len(e.ir.fused) < n {
		e.ir.fused = append(e.ir.fused, make([]bool, n-len(e.ir.fused))...)
	}
	e.useCount = e.ir.raUseCount
	e.fused = e.ir.fused

	var clobbersArg func(m *irNode, av uint16) bool
	clobbersArg = func(m *irNode, av uint16) bool {
		if av == railIRNoVal || e.ir.nodes[av].op.isConst() {
			return false
		}
		an := &e.ir.nodes[av]
		if m.op == irCall || m.op == irCallIndirect {
			return true
		}
		if !m.op.hasResult() {
			return false
		}
		if an.remat {
			if an.op == irLoad {
				return m.op == irStore || m.op == irMemCopy || m.op == irMemFill || m.op == irMemGrow
			}
			return an.arg0 != railIRNoVal && clobbersArg(m, an.arg0)
		}
		if an.physReg != regNone {
			if !an.typ.isFloat() && an.physReg == RCX {
				// Variable shifts/rotates use CL (RCX).
				switch m.op {
				case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
					irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
					if m.arg1 != railIRNoVal && !e.ir.nodes[m.arg1].op.isConst() {
						return true
					}
				}
			}
			return m.physReg == an.physReg && m.typ.isFloat() == an.typ.isFloat()
		}
		if int(av) < len(e.ir.altHomes) && e.ir.altHomes[av].kind != irAltNone {
			ah := e.ir.altHomes[av]
			if ah.kind == irAltHi32 {
				if !m.typ.isFloat() && m.physReg == ah.reg {
					return true
				}
				if mh := e.nodeAltHome(m); mh.kind == irAltHi32 && mh.reg == ah.reg {
					return true
				}
				return false
			}
			if m.typ.isFloat() && m.physReg == ah.reg {
				return true
			}
			if mh := e.nodeAltHome(m); mh.kind != irAltNone && mh.kind != irAltHi32 && mh.reg == ah.reg {
				return true
			}
			return false
		}
		return an.homeSlot >= 0 && m.homeSlot == an.homeSlot && m.typ.isFloat() == an.typ.isFloat()
	}

	canSinkLoadPast := func(m *irNode) bool {
		return m.op.isPure() || m.op == irLoad || m.op == irGlobalGet || m.op == irMemSize
	}

	tryFuseLoad := func(b *irBlock, bid uint16, useIdx int, cand uint16, wantSub uint8, allowConstAddr bool) bool {
		if cand == railIRNoVal || int(cand) >= n || e.fused[cand] || e.useCount[cand] != 1 {
			return false
		}
		cn := &e.ir.nodes[cand]
		if cn.dead || cn.block != bid || cn.op != irLoad || cn.imm32 > 0x7FFF_FFFF {
			return false
		}
		fl := cn.sub & irMemFlagMask
		isCB := (fl &^ irMemScaleMask) == irMemConstBaseFlag
		if (cn.sub&^irMemFlagMask) != wantSub || (fl != 0 && !isCB) {
			return false
		}
		if e.ir.nodes[cn.arg0].op.isConst() {
			if !allowConstAddr || fl != 0 {
				return false
			}
			if uint64(uint32(e.ir.nodes[cn.arg0].imm64))+uint64(cn.imm32) > 0x7FFF_FFFF {
				return false
			}
		}
		if isCB {
			if cn.arg2 == railIRNoVal || int(cn.arg2) >= n {
				return false
			}
			br := e.ir.nodes[cn.arg2].physReg
			if br == regNone || br == RAX || br == RDX {
				return false
			}
			if useIdx < len(b.nodes) {
				useNd := &e.ir.nodes[b.nodes[useIdx]]
				if !useNd.typ.isFloat() && br == useNd.physReg {
					return false
				}
			}
		}
		minK := useIdx - 24
		if minK < 0 {
			minK = 0
		}
		for k := useIdx - 1; k >= minK; k-- {
			knid := b.nodes[k]
			if knid == cand {
				e.fused[cand] = true
				return true
			}
			mn := &e.ir.nodes[knid]
			if mn.dead || mn.remat || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[knid] {
				continue
			}
			if !canSinkLoadPast(mn) || clobbersArg(mn, cn.arg0) || (isCB && clobbersArg(mn, cn.arg2)) {
				return false
			}
		}
		return false
	}

	isIntCmpForSelect := func(c uint16, bid uint16) bool {
		if c == railIRNoVal || int(c) >= n || e.fused[c] || e.useCount[c] != 1 {
			return false
		}
		cn := &e.ir.nodes[c]
		if cn.dead || cn.block != bid {
			return false
		}
		if !(cn.op == irI32Eqz || cn.op == irI64Eqz ||
			(cn.op >= irI32Eq && cn.op <= irI32GeU) ||
			(cn.op >= irI64Eq && cn.op <= irI64GeU)) {
			return false
		}
		// Allow fused irLoad operands on binary compares (already fused when visiting c),
		// reject other fused operands (e.g. fused irI32And).
		if cn.arg0 != railIRNoVal && int(cn.arg0) < n && e.fused[cn.arg0] && e.ir.nodes[cn.arg0].op != irLoad {
			return false
		}
		if cn.arg1 != railIRNoVal && int(cn.arg1) < n && e.fused[cn.arg1] && e.ir.nodes[cn.arg1].op != irLoad {
			return false
		}
		return true
	}

	canSinkCmpTo := func(b *irBlock, useIdx int, cand uint16) bool {
		cn := &e.ir.nodes[cand]
		var ldArg0, ldArg2 uint16 = railIRNoVal, railIRNoVal
		hasFusedLoad := false
		if cn.arg0 != railIRNoVal && int(cn.arg0) < n && e.fused[cn.arg0] && e.ir.nodes[cn.arg0].op == irLoad {
			ln := &e.ir.nodes[cn.arg0]
			hasFusedLoad = true
			ldArg0 = ln.arg0
			if (ln.sub & irMemConstBaseFlag) != 0 {
				ldArg2 = ln.arg2
			}
		} else if cn.arg1 != railIRNoVal && int(cn.arg1) < n && e.fused[cn.arg1] && e.ir.nodes[cn.arg1].op == irLoad {
			ln := &e.ir.nodes[cn.arg1]
			hasFusedLoad = true
			ldArg0 = ln.arg0
			if (ln.sub & irMemConstBaseFlag) != 0 {
				ldArg2 = ln.arg2
			}
		}
		minK := useIdx - 24
		if minK < 0 {
			minK = 0
		}
		for k := useIdx - 1; k >= minK; k-- {
			knid := b.nodes[k]
			if knid == cand {
				return true
			}
			mn := &e.ir.nodes[knid]
			if mn.dead || mn.remat || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[knid] {
				continue
			}
			if hasFusedLoad && !canSinkLoadPast(mn) {
				return false
			}
			if (!e.fused[cn.arg0] && clobbersArg(mn, cn.arg0)) ||
				(cn.arg1 != railIRNoVal && !e.fused[cn.arg1] && clobbersArg(mn, cn.arg1)) ||
				(ldArg0 != railIRNoVal && clobbersArg(mn, ldArg0)) ||
				(ldArg2 != railIRNoVal && clobbersArg(mn, ldArg2)) {
				return false
			}
		}
		return false
	}

	valUsesReg := func(v uint16, r Reg) bool {
		var checkArg func(u uint16, depth int) bool
		checkArg = func(u uint16, depth int) bool {
			if depth > 4 || u == railIRNoVal || int(u) >= n {
				return false
			}
			un := &e.ir.nodes[u]
			if un.physReg == r {
				return true
			}
			if un.physReg == regNone && int(u) < len(e.ir.altHomes) && e.ir.altHomes[u].kind == irAltHi32 && e.ir.altHomes[u].reg == r {
				return true
			}
			if un.remat {
				if un.op == irGlobalGet {
					if reg, ok := e.modGlobalRegOf(un.imm32); ok && reg == r {
						return true
					}
					return false
				}
				if un.op != irLoad && un.arg0 != railIRNoVal {
					return checkArg(un.arg0, depth+1)
				}
				return false
			}
			if e.fused[u] && un.op == irLoad {
				if checkArg(un.arg0, depth+1) {
					return true
				}
				if (un.sub&irMemConstBaseFlag) != 0 && checkArg(un.arg2, depth+1) {
					return true
				}
				return false
			}
			if e.fused[u] && (un.op == irI32And || un.op == irI64And) {
				return checkArg(un.arg0, depth+1) || checkArg(un.arg1, depth+1)
			}
			return false
		}
		return checkArg(v, 0)
	}
	cmpUsesReg := func(c uint16, r Reg) bool {
		cn := &e.ir.nodes[c]
		return valUsesReg(cn.arg0, r) || valUsesReg(cn.arg1, r)
	}

	cmpMayClobberRDX := func(c uint16) bool {
		cn := &e.ir.nodes[c]
		if cn.op == irI32Eqz || cn.op == irI64Eqz {
			if cn.arg0 != railIRNoVal && int(cn.arg0) < n && e.fused[cn.arg0] {
				ln := &e.ir.nodes[cn.arg0]
				return ln.op != irLoad || !e.ir.nodes[ln.arg0].op.isConst()
			}
			return false
		}
		if cn.arg0 != railIRNoVal && int(cn.arg0) < n && e.fused[cn.arg0] {
			ln := &e.ir.nodes[cn.arg0]
			return ln.op != irLoad || !e.ir.nodes[ln.arg0].op.isConst()
		}
		if cn.arg1 != railIRNoVal && int(cn.arg1) < n && e.fused[cn.arg1] {
			ln := &e.ir.nodes[cn.arg1]
			return ln.op != irLoad || !e.ir.nodes[ln.arg0].op.isConst()
		}
		w := cn.op >= irI64Eq && cn.op <= irI64GeU
		aNd := &e.ir.nodes[cn.arg0]
		bNd := &e.ir.nodes[cn.arg1]
		isImm32 := func(x *irNode) bool {
			return (!w && x.op == irConstI32) || (w && x.op == irConstI64 && int64(x.imm64) >= -0x8000_0000 && int64(x.imm64) <= 0x7FFF_FFFF)
		}
		if isImm32(aNd) && !bNd.op.isConst() {
			return false
		}
		if isImm32(bNd) {
			return false
		}
		if bNd.physReg != regNone {
			return false
		}
		if !bNd.op.isConst() && !bNd.remat && bNd.homeSlot >= 0 && e.nodeAltHome(bNd).kind == irAltNone {
			return false
		}
		return true
	}

	tryFuseLoadForCmp := func(b *irBlock, bid uint16, useIdx int, cnd *irNode) {
		switch cnd.op {
		case irI32Eqz:
			if cnd.arg0 != railIRNoVal && int(cnd.arg0) < n && !e.fused[cnd.arg0] {
				if !tryFuseLoad(b, bid, useIdx, cnd.arg0, irMemI8U, true) &&
					!tryFuseLoad(b, bid, useIdx, cnd.arg0, irMemI8S, true) {
					tryFuseLoad(b, bid, useIdx, cnd.arg0, irMemI32, true)
				}
			}
		case irI64Eqz:
			if cnd.arg0 != railIRNoVal && int(cnd.arg0) < n && !e.fused[cnd.arg0] {
				tryFuseLoad(b, bid, useIdx, cnd.arg0, irMemI64, true)
			}
		default:
			if cnd.arg0 == cnd.arg1 || e.fused[cnd.arg0] || e.fused[cnd.arg1] {
				return
			}
			wantSub := irMemI32
			if cnd.op >= irI64Eq {
				wantSub = irMemI64
			}
			if tryFuseLoad(b, bid, useIdx, cnd.arg1, wantSub, true) || tryFuseLoad(b, bid, useIdx, cnd.arg0, wantSub, true) {
				return
			}
			if cnd.op >= irI32Eq && cnd.op <= irI32GeU {
				// Fuse 8-bit load compared against an in-range immediate into CMP byte [mem], imm8.
				var ldCand, constCand uint16 = railIRNoVal, railIRNoVal
				if e.ir.nodes[cnd.arg1].op == irConstI32 && !e.ir.nodes[cnd.arg0].op.isConst() {
					ldCand, constCand = cnd.arg0, cnd.arg1
				} else if e.ir.nodes[cnd.arg0].op == irConstI32 && !e.ir.nodes[cnd.arg1].op.isConst() {
					ldCand, constCand = cnd.arg1, cnd.arg0
				}
				if ldCand != railIRNoVal {
					imm := uint32(e.ir.nodes[constCand].imm64)
					isEqNe := cnd.op == irI32Eq || cnd.op == irI32Ne
					isUns := cnd.op == irI32LtU || cnd.op == irI32LeU || cnd.op == irI32GtU || cnd.op == irI32GeU
					isSgn := cnd.op == irI32LtS || cnd.op == irI32LeS || cnd.op == irI32GtS || cnd.op == irI32GeS
					if (isEqNe || isUns) && imm <= 255 {
						if tryFuseLoad(b, bid, useIdx, ldCand, irMemI8U, true) {
							return
						}
					}
					if (isEqNe || isSgn) && int32(imm) >= -128 && int32(imm) <= 127 {
						tryFuseLoad(b, bid, useIdx, ldCand, irMemI8S, true)
					}
				}
			}
		}
	}

	// Fuse single-use compare -> branch/select, shl -> add, and load -> ALU/FP-ALU/compare.
	for _, bid := range e.ir.rpo {
		b := &e.ir.blocks[bid]
		prevEmit := railIRNoVal
		prevPrevEmit := railIRNoVal
		for ni, nid := range b.nodes {
			nd := &e.ir.nodes[nid]
			if nd.dead || nd.remat || nd.op == irParam || nd.op == irPhi || nd.op == irNop || e.fused[nid] {
				continue
			}
			hasFusedArg := nd.op != irCall && nd.op != irCallIndirect &&
				((nd.arg0 != railIRNoVal && int(nd.arg0) < n && e.fused[nd.arg0]) ||
					(nd.arg1 != railIRNoVal && int(nd.arg1) < n && e.fused[nd.arg1]))
			if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.op == irSelect && prevEmit == nd.arg2 && e.useCount[prevEmit] == 1 {
				pn := &e.ir.nodes[prevEmit]
				if (pn.op.isCompare() && (!pn.op.isFloatCompare() || isSingleFlagFloatCompare(pn))) ||
					(pn.op == irI32And &&
						!(pn.arg0 != railIRNoVal && int(pn.arg0) < n && e.fused[pn.arg0]) &&
						!(pn.arg1 != railIRNoVal && int(pn.arg1) < n && e.fused[pn.arg1])) {
					e.fused[prevEmit] = true
				}
			} else if prevEmit != railIRNoVal && prevPrevEmit != railIRNoVal && !e.fused[prevEmit] && !e.fused[prevPrevEmit] && !hasFusedArg &&
				(nd.op == irI32Sub || nd.op == irI64Sub) &&
				prevEmit == nd.arg0 && prevPrevEmit == nd.arg1 &&
				e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 {
				wantXor, wantShr, wantConst, wantMask, wantShift := irI32Xor, irI32ShrS, irConstI32, uint64(31), uint64(31)
				if nd.op == irI64Sub {
					wantXor, wantShr, wantConst, wantMask, wantShift = irI64Xor, irI64ShrS, irConstI64, 63, 63
				}
				xn, sn := &e.ir.nodes[prevEmit], &e.ir.nodes[prevPrevEmit]
				if xn.op == wantXor && sn.op == wantShr &&
					sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal &&
					e.ir.nodes[sn.arg1].op == wantConst && (e.ir.nodes[sn.arg1].imm64&wantMask) == wantShift &&
					((xn.arg0 == sn.arg0 && xn.arg1 == prevPrevEmit) || (xn.arg1 == sn.arg0 && xn.arg0 == prevPrevEmit)) &&
					!e.fused[sn.arg0] {
					e.fused[prevEmit] = true
					e.fused[prevPrevEmit] = true
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.op == irI32Add && (prevEmit == nd.arg0 || prevEmit == nd.arg1) && e.useCount[prevEmit] == 1 {
				pn := &e.ir.nodes[prevEmit]
				if pn.op == irSelect && pn.typ == mtI32 && pn.arg0 != railIRNoVal && pn.arg1 != railIRNoVal &&
					e.ir.nodes[pn.arg0].op == irConstI32 && e.ir.nodes[pn.arg1].op == irConstI32 {
					cT := int32(e.ir.nodes[pn.arg0].imm64)
					cF := int32(e.ir.nodes[pn.arg1].imm64)
					isCompoundCond := false
					if pn.arg2 != railIRNoVal && int(pn.arg2) < n && e.fused[pn.arg2] {
						cn := &e.ir.nodes[pn.arg2]
						if cn.op == irI32Or || (cn.op == irI32And &&
							((cn.arg0 != railIRNoVal && int(cn.arg0) < n && e.fused[cn.arg0]) ||
								(cn.arg1 != railIRNoVal && int(cn.arg1) < n && e.fused[cn.arg1]))) {
							isCompoundCond = true
						}
					}
					if !isCompoundCond && (cT == 0) != (cF == 0) {
						e.fused[prevEmit] = true
					}
				} else if pn.op == irI32Shl && pn.arg1 != railIRNoVal {
					if cn := &e.ir.nodes[pn.arg1]; cn.op.isConst() {
						amt := cn.imm64 & 31
						if amt >= 1 && amt <= 3 {
							e.fused[prevEmit] = true
						}
					}
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.op == irI64Add && (prevEmit == nd.arg0 || prevEmit == nd.arg1) && e.useCount[prevEmit] == 1 {
				pn := &e.ir.nodes[prevEmit]
				if pn.op == irI64Shl && pn.arg1 != railIRNoVal {
					if cn := &e.ir.nodes[pn.arg1]; cn.op.isConst() {
						amt := cn.imm64 & 63
						if amt >= 1 && amt <= 3 {
							e.fused[prevEmit] = true
						}
					}
				}
			}
			// If irSelect consumes a fused integer compare, try fusing a single-use load into that compare!
			if e.f.guardMode && nd.op == irSelect && nd.arg2 != railIRNoVal && int(nd.arg2) < n && e.fused[nd.arg2] {
				cnd := &e.ir.nodes[nd.arg2]
				if cnd.op == irI32Eqz || cnd.op == irI64Eqz ||
					(cnd.op >= irI32Eq && cnd.op <= irI32GeU) || (cnd.op >= irI64Eq && cnd.op <= irI64GeU) {
					tryFuseLoadForCmp(b, bid, ni, cnd)
				}
			}
			// Fuse compound integer select(T, F, and/or(c0, c1)) into two branchless CMOVs
			// (handles both pre-fused irI32And from markPreRegAllocFusions and non-fused irI32And/irI32Or).
			if !nd.typ.isFloat() && nd.op == irSelect && nd.arg2 != railIRNoVal && int(nd.arg2) < n &&
				nd.physReg != regNone && nd.physReg != RAX && nd.physReg != RDX && e.useCount[nd.arg2] == 1 {
				pn := &e.ir.nodes[nd.arg2]
				if (pn.op == irI32And || pn.op == irI32Or) && pn.block == bid && pn.arg0 != pn.arg1 &&
					isIntCmpForSelect(pn.arg0, bid) && isIntCmpForSelect(pn.arg1, bid) &&
					canSinkCmpTo(b, ni, pn.arg0) && canSinkCmpTo(b, ni, pn.arg1) {
					d := nd.physReg
					needRDXSafe := (pn.op == irI32And && d == e.ir.nodes[nd.arg1].physReg) ||
						(pn.op == irI32Or && d == e.ir.nodes[nd.arg0].physReg)
					otherVal := nd.arg1
					if pn.op == irI32Or {
						otherVal = nd.arg0
					}
					okCompound := false
					if needRDXSafe {
						if !cmpMayClobberRDX(pn.arg1) {
							okCompound = true
						} else if !cmpMayClobberRDX(pn.arg0) {
							pn.arg0, pn.arg1 = pn.arg1, pn.arg0
							okCompound = true
						}
					} else if !valUsesReg(otherVal, d) {
						if !cmpUsesReg(pn.arg1, d) {
							okCompound = true
						} else if !cmpUsesReg(pn.arg0, d) {
							pn.arg0, pn.arg1 = pn.arg1, pn.arg0
							okCompound = true
						}
					}
					if okCompound {
						e.fused[nd.arg2] = true
						e.fused[pn.arg0] = true
						e.fused[pn.arg1] = true
						if e.f.guardMode {
							for ci, cid := range [2]uint16{pn.arg0, pn.arg1} {
								cn := &e.ir.nodes[cid]
								if ((cn.op >= irI32Eq && cn.op <= irI32GeU) || (cn.op >= irI64Eq && cn.op <= irI64GeU)) &&
									cn.arg0 != cn.arg1 && !e.fused[cn.arg0] && !e.fused[cn.arg1] {
									wantSub := irMemI32
									if cn.op >= irI64Eq {
										wantSub = irMemI64
									}
									if ci == 0 {
										if !tryFuseLoad(b, bid, ni, cn.arg1, wantSub, true) {
											tryFuseLoad(b, bid, ni, cn.arg0, wantSub, true)
										}
									} else {
										if cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irLoad && e.ir.nodes[e.ir.nodes[cn.arg1].arg0].op.isConst() {
											tryFuseLoad(b, bid, ni, cn.arg1, wantSub, true)
										} else if cn.arg0 != railIRNoVal && e.ir.nodes[cn.arg0].op == irLoad && e.ir.nodes[e.ir.nodes[cn.arg0].arg0].op.isConst() {
											tryFuseLoad(b, bid, ni, cn.arg0, wantSub, true)
										}
									}
								}
							}
						}
					}
				}
			}
			// Re-check hasFusedArg after shl/select fusion; try load -> ALU/FP-ALU/CMP fusion
			// (either immediately preceding or across pure non-clobbering intervening ops).
			hasFusedArg = nd.op != irCall && nd.op != irCallIndirect &&
				((nd.arg0 != railIRNoVal && int(nd.arg0) < n && e.fused[nd.arg0]) ||
					(nd.arg1 != railIRNoVal && int(nd.arg1) < n && e.fused[nd.arg1]))
			if !hasFusedArg && e.f.guardMode {
				switch nd.op {
				case irI32Add, irI64Add, irI32Sub, irI64Sub,
					irI32Mul, irI64Mul,
					irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
					wantSub := irMemI32
					if nd.typ == mtI64 {
						wantSub = irMemI64
					}
					comm := nd.op != irI32Sub && nd.op != irI64Sub
					isMul := nd.op == irI32Mul || nd.op == irI64Mul
					if !(isMul && nd.arg0 != railIRNoVal && e.ir.nodes[nd.arg0].op.isConst()) {
						if tryFuseLoad(b, bid, ni, nd.arg1, wantSub, false) {
							hasFusedArg = true
						}
					}
					if !hasFusedArg && comm && !(isMul && nd.arg1 != railIRNoVal && e.ir.nodes[nd.arg1].op.isConst()) {
						tryFuseLoad(b, bid, ni, nd.arg0, wantSub, false)
					}
				case irF32Add, irF64Add, irF32Sub, irF64Sub,
					irF32Mul, irF64Mul, irF32Div, irF64Div:
					if e.f.cpuHas(shared.AMD64AVX) {
						wantSub := irMemF32
						if nd.typ == mtF64 {
							wantSub = irMemF64
						}
						comm := nd.op == irF32Add || nd.op == irF64Add || nd.op == irF32Mul || nd.op == irF64Mul
						if !tryFuseLoad(b, bid, ni, nd.arg1, wantSub, false) && comm {
							tryFuseLoad(b, bid, ni, nd.arg0, wantSub, false)
						}
					}
				case irI32Eqz, irI64Eqz,
					irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
					irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
					tryFuseLoadForCmp(b, bid, ni, nd)
				case irStore:
					// Fuse memory read-modify-write: store(addr, alu(load(addr), rhs)) -> single RMW op!
					stSub := nd.sub &^ irMemFlagMask
					stFl := nd.sub & irMemFlagMask
					isCB := (stFl &^ irMemScaleMask) == irMemConstBaseFlag
					if (stSub == irMemI32 || stSub == irMemI64) && ((stFl&irMemConstBaseFlag) == 0 || (isCB && nd.arg2 != railIRNoVal && int(nd.arg2) < n)) && nd.imm32 <= 0x7FFF_FFFF &&
						nd.arg1 != railIRNoVal && int(nd.arg1) < n && !e.fused[nd.arg1] && e.useCount[nd.arg1] == 1 {
						aluID := nd.arg1
						an := &e.ir.nodes[aluID]
						w64 := stSub == irMemI64
						okOp := false
						comm := true
						if !w64 {
							switch an.op {
							case irI32Add, irI32And, irI32Or, irI32Xor:
								okOp = true
							case irI32Sub:
								okOp, comm = true, false
							}
						} else {
							switch an.op {
							case irI64Add, irI64And, irI64Or, irI64Xor:
								okOp = true
							case irI64Sub:
								okOp, comm = true, false
							}
						}
						if okOp && !an.dead && an.block == bid {
							ldID := uint16(railIRNoVal)
							rhsID := uint16(railIRNoVal)
							isMatchingLoad := func(v uint16) bool {
								if v == railIRNoVal || int(v) >= n || e.useCount[v] != 1 {
									return false
								}
								ln := &e.ir.nodes[v]
								return !ln.dead && ln.block == bid && ln.op == irLoad &&
									ln.sub == nd.sub && ln.arg0 == nd.arg0 && ln.imm32 == nd.imm32 && (!isCB || ln.arg2 == nd.arg2)
							}
							if isMatchingLoad(an.arg0) {
								ldID, rhsID = an.arg0, an.arg1
							} else if comm && isMatchingLoad(an.arg1) {
								ldID, rhsID = an.arg1, an.arg0
							}
							if ldID != railIRNoVal && rhsID != railIRNoVal && !e.fused[rhsID] {
								// Verify rhsID is either an encodable const or in a GP reg/slot (and not clobbered between aluID and ni).
								// Verify no intervening store/call/trap or clobber of nd.arg0 or rhsID between ldID/aluID and ni.
								minK := ni - 16
								if minK < 0 {
									minK = 0
								}
								foundAlu := false
								foundLd := e.fused[ldID]
								safe := true
								for k := ni - 1; k >= minK; k-- {
									knid := b.nodes[k]
									if knid == aluID {
										foundAlu = true
										if foundLd {
											break
										}
										continue
									}
									if knid == ldID {
										foundLd = true
										if foundAlu {
											break
										}
										continue
									}
									mn := &e.ir.nodes[knid]
									if mn.dead || mn.remat || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[knid] {
										continue
									}
									if !canSinkLoadPast(mn) || clobbersArg(mn, nd.arg0) || (isCB && clobbersArg(mn, nd.arg2)) || (!foundAlu && clobbersArg(mn, rhsID)) {
										safe = false
										break
									}
								}
								if safe && foundAlu && foundLd {
									e.fused[ldID] = true
									e.fused[aluID] = true
								}
							}
						}
					}
				}
			}
			prevPrevEmit = prevEmit
			prevEmit = nid
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && e.fused[b.termCond] && e.f.guardMode {
			cnd := &e.ir.nodes[b.termCond]
			if cnd.op == irI32Eqz || cnd.op == irI64Eqz ||
				(cnd.op >= irI32Eq && cnd.op <= irI32GeU) || (cnd.op >= irI64Eq && cnd.op <= irI64GeU) {
				tryFuseLoadForCmp(b, bid, len(b.nodes), cnd)
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && !e.fused[b.termCond] {
			cnd := &e.ir.nodes[b.termCond]
			if e.f.guardMode && cnd.op == irLoad && cnd.block == bid && e.useCount[b.termCond] == 1 {
				sub := cnd.sub &^ irMemFlagMask
				if sub == irMemI8U || sub == irMemI8S || sub == irMemI32 {
					tryFuseLoad(b, bid, len(b.nodes), b.termCond, sub, true)
				}
			}
			if !e.fused[b.termCond] && cnd.op.isCompare() && (!cnd.op.isFloatCompare() || isSingleFlagFloatCompare(cnd)) && cnd.block == bid && e.useCount[b.termCond] == 1 {
				if prevEmit == b.termCond {
					e.fused[b.termCond] = true
				} else {
					cndIdx := -1
					for idx := len(b.nodes) - 1; idx >= 0; idx-- {
						if b.nodes[idx] == b.termCond {
							cndIdx = idx
							break
						}
					}
					if cndIdx >= 0 {
						fusedLd := uint16(railIRNoVal)
						if cnd.arg0 != railIRNoVal && int(cnd.arg0) < n && e.fused[cnd.arg0] {
							fusedLd = cnd.arg0
						} else if cnd.arg1 != railIRNoVal && int(cnd.arg1) < n && e.fused[cnd.arg1] {
							fusedLd = cnd.arg1
						}
						safe := true
						for idx := cndIdx + 1; idx < len(b.nodes); idx++ {
							mn := &e.ir.nodes[b.nodes[idx]]
							if mn.dead || mn.remat || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[b.nodes[idx]] {
								continue
							}
							if fusedLd != railIRNoVal {
								if !canSinkLoadPast(mn) || clobbersArg(mn, e.ir.nodes[fusedLd].arg0) {
									safe = false
									break
								}
							}
							if clobbersArg(mn, cnd.arg0) || (cnd.op != irI32Eqz && cnd.op != irI64Eqz && clobbersArg(mn, cnd.arg1)) {
								safe = false
								break
							}
						}
						if safe {
							e.fused[b.termCond] = true
						}
					}
				}
			}
		}
		// Flag-only compare elision: if a non-fused integer compare in this block is used
		// exclusively as the condition (arg2) of one or more integer irSelects (and/or
		// b.termCond) in the same block, and all intervening emitted nodes preserve EFLAGS,
		// skip materializing SetccReg (emitting only CMP and reusing EFLAGS across selects).
		for idx, nid := range b.nodes {
			nd := &e.ir.nodes[nid]
			if nd.dead || e.fused[nid] || !nd.op.isCompare() || (nd.op.isFloatCompare() && !isSingleFlagFloatCompare(nd)) || e.useCount[nid] == 0 {
				continue
			}
			usesFound := 0
			ok := true
			for j := idx + 1; j < len(b.nodes); j++ {
				mid := b.nodes[j]
				mn := &e.ir.nodes[mid]
				if mn.dead || mn.remat || mn.op == irParam || mn.op == irPhi || mn.op == irNop || e.fused[mid] {
					continue
				}
				if mn.op == irSelect {
					if mn.arg2 == nid && mn.arg0 != nid && mn.arg1 != nid {
						usesFound++
						if usesFound == int(e.useCount[nid]) {
							break
						}
						continue
					}
					ok = false
					break
				}
				if mn.op.isCompare() || !e.nodePreservesFlags(mid) {
					ok = false
					break
				}
			}
			if ok && usesFound < int(e.useCount[nid]) && b.term == irTermBranch && b.termCond == nid {
				usesFound++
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

func (e *irEmitter) nodePreservesFlags(nid uint16) bool {
	mn := &e.ir.nodes[nid]
	switch mn.op {
	case irCopy, irSpillGap, irReloadGap:
		return mn.arg0 != railIRNoVal && !e.ir.nodes[mn.arg0].op.isConst()
	case irLoad:
		return e.f.guardMode &&
			mn.sub&irMemHostBaseFlag == 0 &&
			mn.arg0 != railIRNoVal && !e.ir.nodes[mn.arg0].op.isConst() &&
			(mn.sub&irMemConstBaseFlag == 0 || (mn.arg2 != railIRNoVal && !e.ir.nodes[mn.arg2].op.isConst())) &&
			mn.imm32 <= 0x7FFF_FFFF
	case irI32Add, irI64Add:
		if mn.sub&irAluNeedOF != 0 {
			return false
		}
		if (mn.arg0 != railIRNoVal && e.fused[mn.arg0]) || (mn.arg1 != railIRNoVal && e.fused[mn.arg1]) {
			return false
		}
		w := mn.op == irI64Add
		aNd := &e.ir.nodes[mn.arg0]
		bNd := &e.ir.nodes[mn.arg1]
		isImm := (!w && bNd.op == irConstI32) || (w && bNd.op == irConstI64 && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF)
		return isImm && bNd.imm64 != 0 && !aNd.op.isConst() && mn.physReg != regNone && aNd.physReg != regNone && mn.physReg != aNd.physReg
	}
	return false
}

// tryEmitSpillRMW emits a single in-place `[RSP + slot] <op>= imm/reg`
// instruction when a spilled ALU result shares the exact same stack slot as its
// spilled operand (e.g. spilled loop counters/accumulators).
func (e *irEmitter) tryEmitSpillRMW(nd *irNode, digit, mrOp byte, comm, w bool) bool {
	if nd.physReg != regNone || nd.homeSlot < 0 || e.nodeAltHome(nd).kind != irAltNone {
		return false
	}
	lhsID, rhsID := nd.arg0, nd.arg1
	matchSlot := func(id uint16) bool {
		if id == railIRNoVal || int(id) >= len(e.ir.nodes) || id == e.skippedSpillGP {
			return false
		}
		ln := &e.ir.nodes[id]
		return ln.physReg == regNone && !ln.op.isConst() && ln.homeSlot == nd.homeSlot && e.nodeAltHome(ln).kind == irAltNone
	}
	if !matchSlot(lhsID) {
		if !comm || !matchSlot(rhsID) {
			return false
		}
		lhsID, rhsID = rhsID, lhsID
	}
	if rhsID == railIRNoVal || int(rhsID) >= len(e.ir.nodes) {
		return false
	}
	rNd := &e.ir.nodes[rhsID]
	a := e.f.a
	off := e.spillOff(nd.homeSlot)
	if (!w && rNd.op == irConstI32) || (w && rNd.op == irConstI64 && int64(rNd.imm64) >= -0x8000_0000 && int64(rNd.imm64) <= 0x7FFF_FFFF) {
		a.AluMI(digit, RSP, off, int32(rNd.imm64), w)
	} else if rNd.physReg != regNone {
		a.AluMR(mrOp, RSP, off, rNd.physReg, w)
	} else {
		return false
	}
	if e.raxVal == lhsID {
		e.raxVal = railIRNoVal
	}
	if e.rdxVal == lhsID {
		e.rdxVal = railIRNoVal
	}
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal
	return true
}

func (op irOp) isFloatCompare() bool {
	return op >= irF32Eq && op <= irF64Ge
}

// isOrderedFloatCompare reports whether op is an ordered FP compare (<, <=, >, >=)
// that maps to a single UCOMISS/UCOMISD + JA/JAE (with swapped operands for < and <=),
// remaining bit-exact for NaN under both Jcc and invertCond(Jcc).
func (op irOp) isOrderedFloatCompare() bool {
	switch op {
	case irF32Lt, irF32Le, irF32Gt, irF32Ge,
		irF64Lt, irF64Le, irF64Gt, irF64Ge:
		return true
	}
	return false
}

// isSingleFlagFloatCompare reports whether nd maps to a single UCOMIS + Jcc/CMOVcc
// (ordered <, <=, >, >=, or self-compare x == x / x != x using PF via condNP/condP).
func isSingleFlagFloatCompare(nd *irNode) bool {
	if nd.op.isOrderedFloatCompare() {
		return true
	}
	switch nd.op {
	case irF32Eq, irF32Ne, irF64Eq, irF64Ne:
		return nd.arg0 == nd.arg1
	}
	return false
}

func (e *irEmitter) emitTestAnd(andID uint16, w bool) {
	a := e.f.a
	an := &e.ir.nodes[andID]
	a0, a1 := an.arg0, an.arg1
	bNd := &e.ir.nodes[a1]
	aNd := &e.ir.nodes[a0]
	if (!w && aNd.op == irConstI32 && bNd.op != irConstI32) ||
		(w && aNd.op == irConstI64 && bNd.op != irConstI64 && int64(int32(aNd.imm64)) == int64(aNd.imm64)) {
		a0, a1 = a1, a0
		bNd = aNd
	}
	r0 := e.loadGP(a0, RAX)
	if !w && bNd.op == irConstI32 {
		imm := uint32(bNd.imm64)
		if imm <= 0xFF {
			a.TestImm8(r0, byte(imm))
		} else {
			a.TestImm(r0, imm, false)
		}
	} else if w && bNd.op == irConstI64 && int64(int32(bNd.imm64)) == int64(bNd.imm64) {
		imm := uint64(bNd.imm64)
		if imm <= 0xFF {
			a.TestImm8(r0, byte(imm))
		} else {
			a.TestImm(r0, uint32(imm), true)
		}
	} else {
		r1 := e.loadGP(a1, RDX)
		a.TestReg(r0, r1, w)
	}
	e.zfVal, e.zfSignValid = railIRNoVal, false
}

func (e *irEmitter) emitFusedLoadCmpImm(fNd *irNode, imm int32, w bool, isByte bool) {
	a := e.f.a
	if e.ir.nodes[fNd.arg0].op.isConst() {
		disp := int32(uint32(e.ir.nodes[fNd.arg0].imm64) + fNd.imm32)
		if isByte {
			a.CmpMemImm8(RBX, disp, byte(imm))
		} else {
			a.AluMI(7, RBX, disp, imm, w)
		}
		return
	}
	rAddr := e.loadGP(fNd.arg0, RDX)
	rBase := RBX
	if fNd.sub&irMemConstBaseFlag != 0 {
		rBase = e.ir.nodes[fNd.arg2].physReg
	}
	scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
	if isByte {
		a.CmpIdxScaledImm8(rBase, rAddr, scale, int32(fNd.imm32), byte(imm))
	} else {
		a.AluMIIdxScaled(7, rBase, rAddr, scale, int32(fNd.imm32), imm, w)
	}
}

func (e *irEmitter) emitIntCompareToFlags(v uint16) Cond {
	if e.cmpFlagVal == v {
		return e.cmpFlagCC
	}
	a := e.f.a
	nd := &e.ir.nodes[v]
	var cc Cond
	switch nd.op {
	case irF32Eq, irF32Ne, irF64Eq, irF64Ne:
		// Self-compare (x == x / x != x): PF=0 iff non-NaN (condNP), PF=1 iff NaN (condP).
		f64 := nd.op == irF64Eq || nd.op == irF64Ne
		r0 := e.loadFP(nd.arg0, 0)
		e.emitUcomis(r0, r0, f64)
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.op == irF32Eq || nd.op == irF64Eq {
			cc = condNP
		} else {
			cc = condP
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	case irF32Gt, irF32Ge, irF64Gt, irF64Ge:
		f64 := nd.op == irF64Gt || nd.op == irF64Ge
		r0 := e.loadFP(nd.arg0, 0)
		bNd := &e.ir.nodes[nd.arg1]
		if e.f.cpuHas(shared.AMD64AVX) && bNd.op.isConst() && bNd.physReg == regNone && bNd.imm64 != 0 {
			site := a.VUcomiRipPlaceholder(r0, f64)
			e.recordFPConst(bNd.imm64, f64, site)
		} else {
			r1 := e.loadFP(nd.arg1, 1)
			e.emitUcomis(r0, r1, f64)
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.op == irF32Gt || nd.op == irF64Gt {
			cc = condA
		} else {
			cc = condAE
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	case irF32Lt, irF32Le, irF64Lt, irF64Le:
		f64 := nd.op == irF64Lt || nd.op == irF64Le
		aNd := &e.ir.nodes[nd.arg0]
		if e.f.cpuHas(shared.AMD64AVX) && aNd.op.isConst() && aNd.physReg == regNone && aNd.imm64 != 0 {
			r1 := e.loadFP(nd.arg1, 0)
			site := a.VUcomiRipPlaceholder(r1, f64)
			e.recordFPConst(aNd.imm64, f64, site)
		} else {
			r0 := e.loadFP(nd.arg0, 0)
			r1 := e.loadFP(nd.arg1, 1)
			e.emitUcomis(r1, r0, f64)
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.op == irF32Lt || nd.op == irF64Lt {
			cc = condA
		} else {
			cc = condAE
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	case irI32And:
		e.emitTestAnd(v, false)
		e.cmpFlagVal, e.cmpFlagCC = v, condNE
		return condNE
	case irLoad:
		sub := nd.sub &^ irMemFlagMask
		e.emitFusedLoadCmpImm(nd, 0, sub == irMemI64, sub == irMemI8U || sub == irMemI8S)
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal, e.cmpFlagCC = v, condNE
		return condNE
	case irI32Eqz:
		if nd.arg0 != railIRNoVal && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irI32And {
			e.emitTestAnd(nd.arg0, false)
		} else if nd.arg0 != railIRNoVal && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irLoad {
			fNd := &e.ir.nodes[nd.arg0]
			sub := fNd.sub &^ irMemFlagMask
			e.emitFusedLoadCmpImm(fNd, 0, false, sub == irMemI8U || sub == irMemI8S)
			e.zfVal, e.zfSignValid = railIRNoVal, false
		} else if e.zfVal != nd.arg0 || e.zfWidth {
			aNd := &e.ir.nodes[nd.arg0]
			if aNd.op == irLoad && aNd.remat && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
				ea := int32(uint64(uint32(e.ir.nodes[aNd.arg0].imm64)) + uint64(aNd.imm32))
				a.AluMI(7, RBX, ea, 0, false)
			} else if aNd.physReg == regNone && !aNd.op.isConst() && !aNd.remat && aNd.homeSlot >= 0 && e.nodeAltHome(aNd).kind == irAltNone && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
				a.AluMI(7, RSP, e.spillOff(aNd.homeSlot), 0, false)
			} else {
				r := e.loadGP(nd.arg0, RAX)
				a.TestSelf(r, false)
			}
			e.zfVal, e.zfWidth, e.zfSignValid = nd.arg0, false, true
		}
		e.cmpFlagVal, e.cmpFlagCC = v, condE
		return condE
	case irI64Eqz:
		if nd.arg0 != railIRNoVal && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irI64And {
			e.emitTestAnd(nd.arg0, true)
		} else if nd.arg0 != railIRNoVal && e.fused[nd.arg0] && e.ir.nodes[nd.arg0].op == irLoad {
			fNd := &e.ir.nodes[nd.arg0]
			e.emitFusedLoadCmpImm(fNd, 0, true, false)
			e.zfVal, e.zfSignValid = railIRNoVal, false
		} else if e.zfVal != nd.arg0 || !e.zfWidth {
			aNd := &e.ir.nodes[nd.arg0]
			if aNd.op == irLoad && aNd.remat && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
				ea := int32(uint64(uint32(e.ir.nodes[aNd.arg0].imm64)) + uint64(aNd.imm32))
				a.AluMI(7, RBX, ea, 0, true)
			} else if aNd.physReg == regNone && !aNd.op.isConst() && !aNd.remat && aNd.homeSlot >= 0 && e.nodeAltHome(aNd).kind == irAltNone && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
				a.AluMI(7, RSP, e.spillOff(aNd.homeSlot), 0, true)
			} else {
				r := e.loadGP(nd.arg0, RAX)
				a.TestSelf(r, true)
			}
			e.zfVal, e.zfWidth, e.zfSignValid = nd.arg0, true, true
		}
		e.cmpFlagVal, e.cmpFlagCC = v, condE
		return condE
	}
	w := nd.op >= irI64Eq && nd.op <= irI64GeU
	op := nd.op
	arg0, arg1 := nd.arg0, nd.arg1
	// Fuse (x & mask) == 0 / != 0 / == pow2 / != pow2 directly into TEST.
	if (e.fused[arg0] && (e.ir.nodes[arg0].op == irI32And || e.ir.nodes[arg0].op == irI64And)) ||
		(e.fused[arg1] && (e.ir.nodes[arg1].op == irI32And || e.ir.nodes[arg1].op == irI64And)) {
		andID, constID := arg0, arg1
		if e.fused[arg1] && (e.ir.nodes[arg1].op == irI32And || e.ir.nodes[arg1].op == irI64And) {
			andID, constID = arg1, arg0
		}
		e.emitTestAnd(andID, w)
		c := e.ir.nodes[constID].imm64
		if !w {
			c = uint64(uint32(c))
		}
		isEq := op == irI32Eq || op == irI64Eq
		if c == 0 {
			if isEq {
				cc = condE
			} else {
				cc = condNE
			}
		} else {
			// Single-bit mask: (x & pow2) == pow2 iff (x & pow2) != 0.
			if isEq {
				cc = condNE
			} else {
				cc = condE
			}
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	}
	// Fuse memory load directly into CMP [mem], imm or CMP reg, [mem].
	if e.fused[arg1] || e.fused[arg0] {
		memOnLHS := e.fused[arg0]
		fID, otherID := arg1, arg0
		if memOnLHS {
			fID, otherID = arg0, arg1
		}
		fNd := &e.ir.nodes[fID]
		oNd := &e.ir.nodes[otherID]
		sub := fNd.sub &^ irMemFlagMask
		isByte := sub == irMemI8U || sub == irMemI8S
		otherIsImm32 := (oNd.op == irConstI32 && !w) || (oNd.op == irConstI64 && w && int64(oNd.imm64) >= -0x8000_0000 && int64(oNd.imm64) <= 0x7FFF_FFFF)
		if isByte || otherIsImm32 {
			if !memOnLHS {
				op = swapIntCmpOp(op)
			}
			e.emitFusedLoadCmpImm(fNd, int32(oNd.imm64), w, isByte)
		} else {
			if memOnLHS {
				op = swapIntCmpOp(op)
			}
			r0 := e.loadGP(otherID, RAX)
			if e.ir.nodes[fNd.arg0].op.isConst() {
				disp := int32(uint32(e.ir.nodes[fNd.arg0].imm64) + fNd.imm32)
				a.AluRM(0x3B, r0, RBX, disp, w)
			} else if fNd.sub&irMemConstBaseFlag != 0 {
				rAddr := e.loadGP(fNd.arg0, RDX)
				rBase := e.ir.nodes[fNd.arg2].physReg
				scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
				a.AluIdxScaled(0x3B, r0, rBase, rAddr, scale, int32(fNd.imm32), w)
			} else {
				rAddr := e.loadGP(fNd.arg0, RDX)
				scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
				if scale != 0 {
					a.AluIdxScaled(0x3B, r0, RBX, rAddr, scale, int32(fNd.imm32), w)
				} else {
					a.AluIdx(0x3B, r0, RBX, rAddr, int32(fNd.imm32), w)
				}
			}
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
	} else {
		aNd := &e.ir.nodes[arg0]
		bNd := &e.ir.nodes[arg1]
		// Swap constant LHS into RHS so CMP uses imm32 instead of materializing into RAX.
		if ((aNd.op == irConstI32 && !w) || (aNd.op == irConstI64 && w && int64(aNd.imm64) >= -0x8000_0000 && int64(aNd.imm64) <= 0x7FFF_FFFF)) && !bNd.op.isConst() {
			arg0, arg1 = arg1, arg0
			aNd, bNd = bNd, aNd
			op = swapIntCmpOp(op)
		}
		bIsImm32 := (bNd.op == irConstI32 && !w) || (bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF)
		if bIsImm32 && arg0 != e.raxVal && arg0 != e.rdxVal &&
			((aNd.op == irLoad && aNd.remat) || (aNd.physReg == regNone && !aNd.op.isConst() && !aNd.remat && aNd.homeSlot >= 0 && e.nodeAltHome(aNd).kind == irAltNone)) {
			memBase, memOff := RSP, e.spillOff(aNd.homeSlot)
			if aNd.op == irLoad && aNd.remat {
				memBase = RBX
				memOff = int32(uint64(uint32(e.ir.nodes[aNd.arg0].imm64)) + uint64(aNd.imm32))
			}
			if bNd.imm64 == 0 {
				eqZero := op == irI32Eq || op == irI32Ne || op == irI64Eq || op == irI64Ne
				signZero := op == irI32LtS || op == irI32LeS || op == irI32GtS || op == irI32GeS || op == irI64LtS || op == irI64LeS || op == irI64GtS || op == irI64GeS
				if !((eqZero && e.zfVal == arg0 && e.zfWidth == w) || (signZero && e.zfVal == arg0 && e.zfWidth == w && e.zfSignValid)) {
					a.AluMI(7, memBase, memOff, 0, w)
					e.zfVal, e.zfWidth, e.zfSignValid = arg0, w, true
				}
			} else {
				a.AluMI(7, memBase, memOff, int32(bNd.imm64), w)
				e.zfVal, e.zfSignValid = railIRNoVal, false
			}
		} else {
			r0 := e.loadGP(arg0, RAX)
			if bNd.op == irConstI32 && !w {
				if bNd.imm64 == 0 {
					eqZero := op == irI32Eq || op == irI32Ne
					signZero := op == irI32LtS || op == irI32LeS || op == irI32GtS || op == irI32GeS
					if !((eqZero && e.zfVal == arg0 && !e.zfWidth) || (signZero && e.zfVal == arg0 && !e.zfWidth && e.zfSignValid)) {
						a.TestSelf(r0, false)
						e.zfVal, e.zfWidth, e.zfSignValid = arg0, false, true
					}
				} else {
					a.AluRI(7, r0, int32(bNd.imm64), false)
					e.zfVal, e.zfSignValid = railIRNoVal, false
				}
			} else if bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF {
				if bNd.imm64 == 0 {
					eqZero := op == irI64Eq || op == irI64Ne
					signZero := op == irI64LtS || op == irI64LeS || op == irI64GtS || op == irI64GeS
					if !((eqZero && e.zfVal == arg0 && e.zfWidth) || (signZero && e.zfVal == arg0 && e.zfWidth && e.zfSignValid)) {
						a.TestSelf(r0, true)
						e.zfVal, e.zfWidth, e.zfSignValid = arg0, true, true
					}
				} else {
					a.AluRI(7, r0, int32(bNd.imm64), true)
					e.zfVal, e.zfSignValid = railIRNoVal, false
				}
			} else if bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && arg1 != e.raxVal && arg1 != e.rdxVal {
				a.AluRM(0x3B, r0, RSP, e.spillOff(bNd.homeSlot), w)
				e.zfVal, e.zfSignValid = railIRNoVal, false
			} else {
				r1 := e.loadGP(arg1, RDX)
				if w {
					a.Cmp64(r0, r1)
				} else {
					a.Cmp32(r0, r1)
				}
				e.zfVal, e.zfSignValid = railIRNoVal, false
			}
		}
	}
	switch op {
	case irI32Eq, irI64Eq:
		cc = condE
	case irI32Ne, irI64Ne:
		cc = condNE
	case irI32LtS, irI64LtS:
		cc = condL
	case irI32LtU, irI64LtU:
		cc = condB
	case irI32GtS, irI64GtS:
		cc = condG
	case irI32GtU, irI64GtU:
		cc = condA
	case irI32LeS, irI64LeS:
		cc = condLE
	case irI32LeU, irI64LeU:
		cc = condBE
	case irI32GeS, irI64GeS:
		cc = condGE
	default:
		cc = condAE
	}
	e.cmpFlagVal, e.cmpFlagCC = v, cc
	return cc
}

func (e *irEmitter) emitNode(nid uint16) {
	nd := &e.ir.nodes[nid]
	if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
		return
	}
	if nd.op != irSelect && !e.nodePreservesFlags(nid) {
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
	}
	if nd.op != irGlobalGet && nd.op != irGlobalSet {
		e.rdxGlobalsValid = false
	}
	a := e.f.a
	switch nd.op {
	case irConstI32, irConstI64:
		if nd.remat {
			return
		}
		d := e.destGP(nd, RAX)
		e.loadImmGP(d, nd.imm64, nd.op == irConstI64)
		e.commitGP(nd, d)
	case irConstF32, irConstF64:
		if nd.remat {
			return
		}
		d := e.destFP(nd, 0)
		e.loadImmFP(d, nd.imm64, nd.op == irConstF64)
		e.commitFP(nd, d)
	case irCopy:
		dst := e.valLoc(nid)
		src := e.valLoc(nd.arg0)
		e.emitSingleMove(dst, src, nd.typ.isFloat())
	case irSpillGap:
		slot := int16(e.ir.numSpillGP+e.ir.numSpillFP) + int16(nd.imm32)
		dst := irMoveLoc{kind: irLocSlot, slot: slot, typ: nd.typ}
		src := e.valLoc(nd.arg0)
		e.emitSingleMove(dst, src, nd.typ.isFloat())
	case irReloadGap:
		slot := int16(e.ir.numSpillGP+e.ir.numSpillFP) + int16(nd.imm32)
		dst := e.valLoc(nid)
		src := irMoveLoc{kind: irLocSlot, slot: slot, typ: nd.typ}
		e.emitSingleMove(dst, src, nd.typ.isFloat())
	case irUnreachable:
		e.f.trapAlways(trapUnreachable)
	case irHostBase:
		rA := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.LeaScaled(d, RBX, rA, 0, 0)
		e.commitGP(nd, d)
	case irHostConstBase:
		d := e.destGP(nd, RAX)
		if nd.imm32 <= 0x7FFF_FFFF {
			a.LeaDisp(d, RBX, int32(nd.imm32))
		} else {
			a.MovImm32(d, int32(nd.imm32))
			a.Add64(d, RBX)
		}
		e.commitGP(nd, d)

	case irI32Add, irI64Add:
		w := nd.op == irI64Add
		needOF := nd.sub&irAluNeedOF != 0
		if !needOF && !e.fused[nd.arg1] && !e.fused[nd.arg0] && e.tryEmitSpillRMW(nd, 0, 0x01, true, w) {
			return
		}
		d := e.destGP(nd, RAX)
		// Fuse ADD(x, SHL(y, 1/2/3)) into 1-instruction LEA d, [x + y*scale],
		// or ADD(x, Load([RBX + idx + disp])) into 1-instruction ADD d, [RBX + idx + disp].
		if e.fused[nd.arg1] || e.fused[nd.arg0] {
			fV, otherV := nd.arg1, nd.arg0
			if e.fused[nd.arg0] {
				fV, otherV = nd.arg0, nd.arg1
			}
			fNd := &e.ir.nodes[fV]
			if fNd.op == irSelect {
				var cc Cond
				if e.fused[fNd.arg2] {
					cc = e.emitIntCompareToFlags(fNd.arg2)
				} else if e.cmpFlagVal == fNd.arg2 {
					cc = e.cmpFlagCC
				} else {
					if e.zfVal != fNd.arg2 || e.zfWidth {
						rc := e.loadGP(fNd.arg2, RAX)
						a.TestSelf(rc, false)
						e.zfVal, e.zfWidth, e.zfSignValid = fNd.arg2, false, true
					}
					cc = condNE
					e.cmpFlagVal, e.cmpFlagCC = fNd.arg2, cc
				}
				imm := int32(e.ir.nodes[fNd.arg0].imm64)
				if imm == 0 {
					imm = int32(e.ir.nodes[fNd.arg1].imm64)
					cc = invertCond(cc)
				}
				rx := e.loadGPNoFlags(otherV, RAX)
				if d == rx {
					tmp := RAX
					if rx == RAX {
						tmp = RDX
					}
					if tmp == RAX {
						e.raxVal = railIRNoVal
					} else {
						e.rdxVal = railIRNoVal
					}
					a.LeaDispW(tmp, rx, imm, false)
					a.Cmovcc(cc, d, tmp, false)
				} else {
					a.LeaDispW(d, rx, imm, false)
					a.Cmovcc(invertCond(cc), d, rx, false)
				}
				e.commitGP(nd, d)
				return
			}
			if fNd.op == irLoad {
				otherNd := &e.ir.nodes[otherV]
				if (!w && otherNd.op == irConstI32) || (w && otherNd.op == irConstI64 && int64(otherNd.imm64) >= -0x8000_0000 && int64(otherNd.imm64) <= 0x7FFF_FFFF) {
					rAddr := e.loadGP(fNd.arg0, RDX)
					sz := 4
					if w {
						sz = 8
					}
					if fNd.sub&irMemConstBaseFlag != 0 {
						rBase := e.ir.nodes[fNd.arg2].physReg
						scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
						a.LoadIdxScaled(d, rBase, rAddr, scale, int32(fNd.imm32), sz, false, w)
					} else {
						a.LoadIdx(d, RBX, rAddr, int32(fNd.imm32), sz, false, w)
					}
					imm := int32(otherNd.imm64)
					if imm == 1 {
						a.Inc(d, w)
						e.zfVal, e.zfWidth = nid, w
					} else if imm == -1 {
						a.Dec(d, w)
						e.zfVal, e.zfWidth = nid, w
					} else if imm != 0 {
						a.AluRI(0, d, imm, w)
						e.zfVal, e.zfWidth = nid, w
					}
					e.commitGP(nd, d)
					return
				}
				rOther := e.loadGP(otherV, RAX)
				rAddr := e.loadGP(fNd.arg0, RDX)
				if d != rOther {
					if d == rAddr {
						e.rdxVal = railIRNoVal
						a.MovReg64(RDX, rAddr)
						rAddr = RDX
					}
					if w {
						a.MovReg64(d, rOther)
					} else {
						a.MovRegReg32(d, rOther)
					}
				}
				if fNd.sub&irMemConstBaseFlag != 0 {
					rBase := e.ir.nodes[fNd.arg2].physReg
					scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
					a.AluIdxScaled(0x03, d, rBase, rAddr, scale, int32(fNd.imm32), w)
				} else {
					a.AluIdx(0x03, d, RBX, rAddr, int32(fNd.imm32), w)
				}
				e.zfVal, e.zfWidth = nid, w
				e.commitGP(nd, d)
				return
			}
			mask := uint64(31)
			if w {
				mask = 63
			}
			scale := uint8(e.ir.nodes[fNd.arg1].imm64 & mask)
			otherNd := &e.ir.nodes[otherV]
			if (!w && otherNd.op == irConstI32) || (w && otherNd.op == irConstI64 && int64(otherNd.imm64) >= -0x8000_0000 && int64(otherNd.imm64) <= 0x7FFF_FFFF) {
				rIdx := e.loadGP(fNd.arg0, RDX)
				a.LeaIndexDispW(d, rIdx, scale, int32(otherNd.imm64), w)
				e.commitGP(nd, d)
				return
			}
			rBase := e.loadGP(otherV, RAX)
			rIdx := e.loadGP(fNd.arg0, RDX)
			a.LeaScaledW(d, rBase, rIdx, scale, 0, w)
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.nodes[nd.arg0]
		bNd := &e.ir.nodes[nd.arg1]
		// Use 3-address LEA when adding an encodable int32 immediate or two registers!
		if (bNd.op == irConstI32 && !w) || (bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.arg0, RAX)
			imm := int32(bNd.imm64)
			if r0 == d {
				if imm == 1 {
					a.Inc(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm == -1 {
					a.Dec(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm != 0 {
					a.AluRI(0, d, imm, w)
					e.zfVal, e.zfWidth = nid, w
				}
			} else if imm != 0 {
				if needOF {
					if w {
						a.MovReg64(d, r0)
					} else {
						a.MovRegReg32(d, r0)
					}
					if imm == 1 {
						a.Inc(d, w)
					} else if imm == -1 {
						a.Dec(d, w)
					} else {
						a.AluRI(0, d, imm, w)
					}
					e.zfVal, e.zfWidth = nid, w
				} else {
					a.LeaDispW(d, r0, imm, w)
				}
			} else {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
				if needOF {
					a.AluRI(0, d, 0, w)
				}
			}
			e.commitGP(nd, d)
			return
		}
		// Fold spilled [RSP + off] operand directly into ADD reg, [RSP + off]
		// (unless already cached in RAX/RDX, avoiding a 5-cycle STLF stall).
		if bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && nd.arg1 != e.raxVal && nd.arg1 != e.rdxVal {
			loadDst := d
			if nd.arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(0x03, d, RSP, e.spillOff(bNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.physReg == regNone && !aNd.op.isConst() && aNd.homeSlot >= 0 && bNd.physReg != regNone && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
			if d != bNd.physReg {
				if w {
					a.MovReg64(d, bNd.physReg)
				} else {
					a.MovRegReg32(d, bNd.physReg)
				}
			}
			a.AluRM(0x03, d, RSP, e.spillOff(aNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.arg0, nd.arg1
		if a1 == e.raxVal && a0 != e.raxVal {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, RAX)
		r1 := e.loadGP(a1, RDX)
		if !needOF && d != r0 && d != r1 && e.ir.nodes[a0].physReg != regNone && e.ir.nodes[a1].physReg != regNone {
			a.LeaScaledW(d, r0, r1, 0, 0, w)
		} else if d == r0 {
			a.AluRR(0x01, d, r1, w)
		} else if d == r1 {
			a.AluRR(0x01, d, r0, w)
		} else {
			if w {
				a.MovReg64(d, r0)
			} else {
				a.MovRegReg32(d, r0)
			}
			a.AluRR(0x01, d, r1, w)
		}
		e.commitGP(nd, d)

	case irI32Sub, irI64Sub:
		w := nd.op == irI64Sub
		needOF := nd.sub&irAluNeedOF != 0
		if e.fused[nd.arg0] && e.fused[nd.arg1] {
			srcX := e.ir.nodes[nd.arg1].arg0
			rX := e.loadGP(srcX, RAX)
			d := e.destGP(nd, RAX)
			if d == rX {
				tmp := RDX
				if d == RDX {
					tmp = RAX
					e.raxVal = railIRNoVal
				} else {
					e.rdxVal = railIRNoVal
				}
				if w {
					a.MovReg64(tmp, rX)
				} else {
					a.MovRegReg32(tmp, rX)
				}
				a.Neg(d, w)
				a.Cmovcc(condS, d, tmp, w)
			} else {
				if w {
					a.MovReg64(d, rX)
				} else {
					a.MovRegReg32(d, rX)
				}
				a.Neg(d, w)
				a.Cmovcc(condS, d, rX, w)
			}
			e.zfVal, e.zfSignValid, e.cmpFlagVal = railIRNoVal, false, railIRNoVal
			e.commitGP(nd, d)
			return
		}
		if !needOF && !e.fused[nd.arg1] && e.tryEmitSpillRMW(nd, 5, 0x29, false, w) {
			return
		}
		d := e.destGP(nd, RAX)
		if e.fused[nd.arg1] {
			fNd := &e.ir.nodes[nd.arg1]
			rOther := e.loadGP(nd.arg0, RAX)
			rAddr := e.loadGP(fNd.arg0, RDX)
			if d != rOther {
				if d == rAddr {
					e.rdxVal = railIRNoVal
					a.MovReg64(RDX, rAddr)
					rAddr = RDX
				}
				if w {
					a.MovReg64(d, rOther)
				} else {
					a.MovRegReg32(d, rOther)
				}
			}
			if fNd.sub&irMemConstBaseFlag != 0 {
				rBase := e.ir.nodes[fNd.arg2].physReg
				scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
				a.AluIdxScaled(0x2B, d, rBase, rAddr, scale, int32(fNd.imm32), w)
			} else {
				a.AluIdx(0x2B, d, RBX, rAddr, int32(fNd.imm32), w)
			}
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.nodes[nd.arg0]
		if ((aNd.op == irConstI32 && !w) || (aNd.op == irConstI64 && w)) && aNd.imm64 == 0 {
			r1 := e.loadGP(nd.arg1, RAX)
			if d != r1 {
				if w {
					a.MovReg64(d, r1)
				} else {
					a.MovRegReg32(d, r1)
				}
			}
			a.Neg(d, w)
			e.zfVal, e.zfWidth = nid, w
			e.commitGP(nd, d)
			return
		}
		bNd := &e.ir.nodes[nd.arg1]
		if (bNd.op == irConstI32 && !w) || (bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x7FFF_FFFF && int64(bNd.imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.arg0, RAX)
			imm := int32(bNd.imm64)
			if r0 == d {
				if imm == 1 {
					a.Dec(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm != 0 {
					a.AluRI(5, d, imm, w)
					e.zfVal, e.zfWidth = nid, w
				}
			} else if imm != 0 {
				if needOF {
					if w {
						a.MovReg64(d, r0)
					} else {
						a.MovRegReg32(d, r0)
					}
					if imm == 1 {
						a.Dec(d, w)
					} else {
						a.AluRI(5, d, imm, w)
					}
					e.zfVal, e.zfWidth = nid, w
				} else {
					a.LeaDispW(d, r0, -imm, w)
				}
			} else {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
				if needOF {
					a.AluRI(5, d, 0, w)
				}
			}
			e.commitGP(nd, d)
			return
		}
		if bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && nd.arg1 != e.raxVal && nd.arg1 != e.rdxVal {
			loadDst := d
			if nd.arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(0x2B, d, RSP, e.spillOff(bNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.arg0, RAX)
		r1 := e.loadGP(nd.arg1, RDX)
		if d == r0 {
			a.AluRR(0x29, d, r1, w)
		} else if d == r1 {
			a.Neg(d, w)
			a.AluRR(0x01, d, r0, w)
		} else {
			if w {
				a.MovReg64(d, r0)
			} else {
				a.MovRegReg32(d, r0)
			}
			a.AluRR(0x29, d, r1, w)
		}
		e.commitGP(nd, d)

	case irI32Umulh, irI64Umulh:
		w := nd.op == irI64Umulh
		if !w && nd.arg1 != railIRNoVal {
			if cNd := &e.ir.nodes[nd.arg1]; cNd.op == irConstI32 {
				mag := uint32(cNd.imm64)
				sh := byte(32) + nd.sub
				if mag > 0x7FFF_FFFF && (mag&1) == 0 {
					mag >>= 1
					sh--
				}
				if sh < 64 {
					r0 := e.loadGP(nd.arg0, RAX)
					d := e.destGP(nd, RAX)
					srcOp := e.ir.nodes[nd.arg0].op
					needsZext := srcOp == irParam || srcOp == irPhi || srcOp == irGlobalGet || srcOp == irCall || srcOp == irCallIndirect || srcOp == irI32WrapI64 || srcOp == irCopy || srcOp == irI32Smulh
					if mag <= 0x7FFF_FFFF {
						if needsZext {
							a.MovRegReg32(d, r0)
							a.ImulRRI(d, d, int32(mag), true)
						} else {
							a.ImulRRI(d, r0, int32(mag), true)
						}
						a.ShiftImm(5, d, sh, true)
					} else {
						// 3-insn 2-operand 64-bit IMUL (1 uop, 3c latency, no RAX/RDX MUL serialization!).
						if needsZext {
							a.MovRegReg32(RAX, r0)
							e.raxVal = railIRNoVal
							r0 = RAX
						}
						if d != r0 {
							a.MovImm32(d, int32(mag))
							a.IMul(d, r0, true)
							a.ShiftImm(5, d, sh, true)
						} else {
							e.rdxVal = railIRNoVal
							a.MovImm32(RDX, int32(mag))
							a.IMul(RDX, r0, true)
							a.ShiftImm(5, RDX, sh, true)
							a.MovRegReg32(d, RDX)
						}
					}
					e.commitGP(nd, d)
					return
				}
			}
		}
		r1 := e.loadGP(nd.arg1, RDX)
		if r1 == RAX {
			e.rdxVal = railIRNoVal
			a.MovReg64(RDX, RAX)
			r1 = RDX
		}
		r0 := e.loadGP(nd.arg0, RAX)
		if r0 != RAX {
			if w {
				a.MovReg64(RAX, r0)
			} else {
				a.MovRegReg32(RAX, r0)
			}
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		a.Mul(r1, w)
		if nd.sub > 0 {
			a.ShiftImm(5, RDX, nd.sub, w)
		}
		d := e.destGP(nd, RDX)
		if d != RDX {
			if w {
				a.MovReg64(d, RDX)
			} else {
				a.MovRegReg32(d, RDX)
			}
		}
		e.commitGP(nd, d)

	case irI32Smulh, irI64Smulh:
		w := nd.op == irI64Smulh
		if !w && nd.arg1 != railIRNoVal {
			if cNd := &e.ir.nodes[nd.arg1]; cNd.op == irConstI32 && nd.sub < 32 {
				r0 := e.loadGP(nd.arg0, RAX)
				d := e.destGP(nd, RAX)
				a.Movsxd(d, r0)
				a.ImulRRI(d, d, int32(cNd.imm64), true)
				a.ShiftImm(7, d, byte(32)+nd.sub, true)
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.arg1, RDX)
		if r1 == RAX {
			e.rdxVal = railIRNoVal
			a.MovReg64(RDX, RAX)
			r1 = RDX
		}
		r0 := e.loadGP(nd.arg0, RAX)
		if !w {
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			a.Movsxd(RAX, r0)
			a.Movsxd(RDX, r1)
			a.IMul(RAX, RDX, true)
			a.ShiftImm(7, RAX, byte(32)+nd.sub, true)
			d := e.destGP(nd, RAX)
			if d != RAX {
				a.MovRegReg32(d, RAX)
			}
			e.commitGP(nd, d)
			return
		}
		if r0 != RAX {
			a.MovReg64(RAX, r0)
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		a.IMulHigh(r1, true)
		if nd.sub > 0 {
			a.ShiftImm(7, RDX, nd.sub, true)
		}
		d := e.destGP(nd, RDX)
		if d != RDX {
			a.MovReg64(d, RDX)
		}
		e.commitGP(nd, d)

	case irI32Mul, irI64Mul:
		w := nd.op == irI64Mul
		d := e.destGP(nd, RAX)
		if e.fused[nd.arg1] || e.fused[nd.arg0] {
			fV, otherV := nd.arg1, nd.arg0
			if e.fused[nd.arg0] {
				fV, otherV = nd.arg0, nd.arg1
			}
			fNd := &e.ir.nodes[fV]
			rOther := e.loadGP(otherV, RAX)
			rAddr := e.loadGP(fNd.arg0, RDX)
			if d != rOther {
				if d == rAddr {
					e.rdxVal = railIRNoVal
					a.MovReg64(RDX, rAddr)
					rAddr = RDX
				}
				if w {
					a.MovReg64(d, rOther)
				} else {
					a.MovRegReg32(d, rOther)
				}
			}
			if fNd.sub&irMemConstBaseFlag != 0 {
				rBase := e.ir.nodes[fNd.arg2].physReg
				scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
				a.ImulIdxScaled(d, rBase, rAddr, scale, int32(fNd.imm32), w)
			} else {
				a.ImulIdx(d, RBX, rAddr, int32(fNd.imm32), w)
			}
			e.commitGP(nd, d)
			return
		}
		bNd := &e.ir.nodes[nd.arg1]
		if (bNd.op == irConstI32 && !w) || (bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.arg0, RAX)
			c := int32(bNd.imm64)
			switch c {
			case 3:
				a.LeaScaledW(d, r0, r0, 1, 0, w)
			case 5:
				a.LeaScaledW(d, r0, r0, 2, 0, w)
			case 9:
				a.LeaScaledW(d, r0, r0, 3, 0, w)
			case 15:
				a.LeaScaledW(d, r0, r0, 1, 0, w)
				a.LeaScaledW(d, d, d, 2, 0, w)
			case 25:
				a.LeaScaledW(d, r0, r0, 2, 0, w)
				a.LeaScaledW(d, d, d, 2, 0, w)
			case 27:
				a.LeaScaledW(d, r0, r0, 1, 0, w)
				a.LeaScaledW(d, d, d, 3, 0, w)
			case 45:
				a.LeaScaledW(d, r0, r0, 2, 0, w)
				a.LeaScaledW(d, d, d, 3, 0, w)
			case 81:
				a.LeaScaledW(d, r0, r0, 3, 0, w)
				a.LeaScaledW(d, d, d, 3, 0, w)
			default:
				if c > 0 && (c&1) == 0 {
					tz := bits.TrailingZeros32(uint32(c))
					odd := uint32(c) >> tz
					if odd == 3 || odd == 5 || odd == 9 {
						sc := byte(1)
						if odd == 5 {
							sc = 2
						} else if odd == 9 {
							sc = 3
						}
						a.LeaScaledW(d, r0, r0, sc, 0, w)
						a.ShiftImm(4, d, byte(tz), w)
						break
					}
				}
				a.ImulRRI(d, r0, c, w)
			}
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.nodes[nd.arg0]
		if bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && nd.arg1 != e.raxVal && nd.arg1 != e.rdxVal {
			r0 := e.loadGP(nd.arg0, RAX)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.ImulRM(d, RSP, e.spillOff(bNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.physReg == regNone && !aNd.op.isConst() && aNd.homeSlot >= 0 && bNd.physReg != regNone && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
			if d != bNd.physReg {
				if w {
					a.MovReg64(d, bNd.physReg)
				} else {
					a.MovRegReg32(d, bNd.physReg)
				}
			}
			a.ImulRM(d, RSP, e.spillOff(aNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.arg0, nd.arg1
		if a1 == e.raxVal && a0 != e.raxVal {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, RAX)
		r1 := e.loadGP(a1, RDX)
		if d == r0 {
			a.IMul(d, r1, w)
		} else if d == r1 {
			a.IMul(d, r0, w)
		} else {
			if w {
				a.MovReg64(d, r0)
			} else {
				a.MovRegReg32(d, r0)
			}
			a.IMul(d, r1, w)
		}
		e.commitGP(nd, d)

	case irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
		w := nd.op == irI64And || nd.op == irI64Or || nd.op == irI64Xor
		var rrOp, rmOp, riDigit byte
		switch nd.op {
		case irI32And, irI64And:
			rrOp, rmOp, riDigit = 0x21, 0x23, 4
		case irI32Or, irI64Or:
			rrOp, rmOp, riDigit = 0x09, 0x0B, 1
		default:
			rrOp, rmOp, riDigit = 0x31, 0x33, 6
		}
		if !e.fused[nd.arg1] && !e.fused[nd.arg0] && e.tryEmitSpillRMW(nd, riDigit, rrOp, true, w) {
			return
		}
		d := e.destGP(nd, RAX)
		if e.fused[nd.arg1] || e.fused[nd.arg0] {
			fV, otherV := nd.arg1, nd.arg0
			if e.fused[nd.arg0] {
				fV, otherV = nd.arg0, nd.arg1
			}
			fNd := &e.ir.nodes[fV]
			otherNd := &e.ir.nodes[otherV]
			if (!w && otherNd.op == irConstI32) || (w && otherNd.op == irConstI64 && int64(otherNd.imm64) >= -0x8000_0000 && int64(otherNd.imm64) <= 0x7FFF_FFFF) {
				rAddr := e.loadGP(fNd.arg0, RDX)
				sz := 4
				if w {
					sz = 8
				}
				if fNd.sub&irMemConstBaseFlag != 0 {
					rBase := e.ir.nodes[fNd.arg2].physReg
					scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
					a.LoadIdxScaled(d, rBase, rAddr, scale, int32(fNd.imm32), sz, false, w)
				} else {
					a.LoadIdx(d, RBX, rAddr, int32(fNd.imm32), sz, false, w)
				}
				imm := int32(otherNd.imm64)
				if (nd.op == irI32And || nd.op == irI64And) && uint32(imm) == 0xFF && (!w || otherNd.imm64 == 0xFF) {
					a.Movzx8(d, d, false)
				} else if (nd.op == irI32And || nd.op == irI64And) && uint32(imm) == 0xFFFF && (!w || otherNd.imm64 == 0xFFFF) {
					a.Movzx16(d, d, false)
				} else {
					a.AluRI(riDigit, d, imm, w)
					e.zfVal, e.zfWidth = nid, w
				}
				e.commitGP(nd, d)
				return
			}
			rOther := e.loadGP(otherV, RAX)
			rAddr := e.loadGP(fNd.arg0, RDX)
			if d != rOther {
				if d == rAddr {
					e.rdxVal = railIRNoVal
					a.MovReg64(RDX, rAddr)
					rAddr = RDX
				}
				if w {
					a.MovReg64(d, rOther)
				} else {
					a.MovRegReg32(d, rOther)
				}
			}
			if fNd.sub&irMemConstBaseFlag != 0 {
				rBase := e.ir.nodes[fNd.arg2].physReg
				scale := (fNd.sub & irMemScaleMask) >> irMemScaleShift
				a.AluIdxScaled(rmOp, d, rBase, rAddr, scale, int32(fNd.imm32), w)
			} else {
				a.AluIdx(rmOp, d, RBX, rAddr, int32(fNd.imm32), w)
			}
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.nodes[nd.arg0]
		bNd := &e.ir.nodes[nd.arg1]
		if (nd.op == irI32And || nd.op == irI64And) && (bNd.op == irConstI32 || bNd.op == irConstI64) {
			maskVal := bNd.imm64
			if !w {
				maskVal &= 0xFFFF_FFFF
			}
			if maskVal == 0xFF {
				r0 := e.loadGP(nd.arg0, RAX)
				a.Movzx8(d, r0, false)
				e.commitGP(nd, d)
				return
			}
			if maskVal == 0xFFFF {
				r0 := e.loadGP(nd.arg0, RAX)
				a.Movzx16(d, r0, false)
				e.commitGP(nd, d)
				return
			}
			if w && maskVal == 0xFFFF_FFFF {
				r0 := e.loadGP(nd.arg0, RAX)
				a.MovRegReg32(d, r0)
				e.commitGP(nd, d)
				return
			}
		}
		if (bNd.op == irConstI32 && !w) || (bNd.op == irConstI64 && w && int64(bNd.imm64) >= -0x8000_0000 && int64(bNd.imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.arg0, RAX)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRI(riDigit, d, int32(bNd.imm64), w)
			e.zfVal, e.zfWidth, e.zfSignValid = nid, w, true
			e.commitGP(nd, d)
			return
		}
		if bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && nd.arg1 != e.raxVal && nd.arg1 != e.rdxVal {
			loadDst := d
			if nd.arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(rmOp, d, RSP, e.spillOff(bNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.physReg == regNone && !aNd.op.isConst() && aNd.homeSlot >= 0 && bNd.physReg != regNone && nd.arg0 != e.raxVal && nd.arg0 != e.rdxVal {
			if d != bNd.physReg {
				if w {
					a.MovReg64(d, bNd.physReg)
				} else {
					a.MovRegReg32(d, bNd.physReg)
				}
			}
			a.AluRM(rmOp, d, RSP, e.spillOff(aNd.homeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.arg0, nd.arg1
		if a1 == e.raxVal && a0 != e.raxVal {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, RAX)
		r1 := e.loadGP(a1, RDX)
		if d == r0 {
			a.AluRR(rrOp, d, r1, w)
		} else if d == r1 {
			a.AluRR(rrOp, d, r0, w)
		} else {
			if w {
				a.MovReg64(d, r0)
			} else {
				a.MovRegReg32(d, r0)
			}
			a.AluRR(rrOp, d, r1, w)
		}
		e.commitGP(nd, d)

	case irI32Shl, irI32ShrU, irI32ShrS, irI32Rotl, irI32Rotr,
		irI64Shl, irI64ShrU, irI64ShrS, irI64Rotl, irI64Rotr:
		w := nd.op >= irI64Shl && nd.op <= irI64Rotr
		var digit byte
		switch nd.op {
		case irI32Shl, irI64Shl:
			digit = 4
		case irI32ShrU, irI64ShrU:
			digit = 5
		case irI32ShrS, irI64ShrS:
			digit = 7
		case irI32Rotl, irI64Rotl:
			digit = 0
		default:
			digit = 1
		}
		d := e.destGP(nd, RAX)
		bNd := &e.ir.nodes[nd.arg1]
		hasBMI2 := e.f.cpuHas(shared.AMD64BMI2)
		if bNd.op == irConstI32 || bNd.op == irConstI64 {
			r0 := e.loadGP(nd.arg0, RAX)
			mask := uint64(31)
			if w {
				mask = 63
			}
			amt := byte(bNd.imm64 & mask)
			if amt == 0 {
				if d != r0 {
					if w {
						a.MovReg64(d, r0)
					} else {
						a.MovRegReg32(d, r0)
					}
				}
			} else if hasBMI2 && d != r0 && (digit == 0 || digit == 1) {
				// BMI2 RORX is 3-operand, 1 uop, non-flag-clobbering; when d == r0,
				// legacy 3-byte ROL/ROR saves 3 bytes and avoids Op Cache pressure.
				rotRight := amt
				if digit == 0 { // ROTL by amt == ROTR by (width - amt)
					rotRight = byte((mask + 1) - uint64(amt))
				}
				a.Rorx(d, r0, rotRight, w)
			} else if digit == 4 && amt == 1 && d != r0 {
				a.LeaScaledW(d, r0, r0, 0, 0, w)
			} else {
				if d != r0 {
					if w {
						a.MovReg64(d, r0)
					} else {
						a.MovRegReg32(d, r0)
					}
				}
				a.ShiftImm(digit, d, amt, w)
			}
		} else if hasBMI2 && (digit == 4 || digit == 5 || digit == 7) {
			// BMI2 SHLX/SHRX/SARX: 3-operand, 1 uop, no RCX/EFLAGS clobber.
			r0 := e.loadGP(nd.arg0, RAX)
			r1 := e.loadGP(nd.arg1, RDX)
			switch digit {
			case 4:
				a.Shlx(d, r0, r1, w)
			case 5:
				a.Shrx(d, r0, r1, w)
			default:
				a.Sarx(d, r0, r1, w)
			}
		} else {
			// Load shift amount into RCX BEFORE writing d (d may alias arg1!).
			r1 := e.loadGP(nd.arg1, RCX)
			if r1 != RCX {
				a.MovRegReg32(RCX, r1)
			}
			r0 := e.loadGP(nd.arg0, RAX)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.ShiftCL(digit, d, w)
		}
		e.commitGP(nd, d)

	case irI32DivS, irI32DivU, irI32RemS, irI32RemU,
		irI64DivS, irI64DivU, irI64RemS, irI64RemU:
		e.emitDivRem(nid, nd)

	case irI32MulDivCheck, irI64MulDivCheck:
		e.emitMulDivCheck(nd)

	case irI32Bswap:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		if d != r0 {
			a.MovRegReg32(d, r0)
		}
		a.Bswap32(d)
		e.commitGP(nd, d)

	case irI32Clz, irI64Clz:
		w := nd.op == irI64Clz
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		if a.BitCountState&shared.BitCountLZCNT != 0 {
			a.Lzcnt(d, r0, w)
			a.BitCountState |= shared.BitCountLZCNT << 4
		} else {
			a.Bsr(RDX, r0, w)
			done := a.JccPlaceholder(condNE)
			if w {
				a.MovImm32(d, 64)
			} else {
				a.MovImm32(d, 32)
			}
			end := a.JmpPlaceholder()
			a.PatchRel32(done, a.Len())
			if w {
				a.AluRI(6, RDX, 63, true)
				a.MovReg64(d, RDX)
			} else {
				a.AluRI(6, RDX, 31, false)
				a.MovRegReg32(d, RDX)
			}
			a.PatchRel32(end, a.Len())
		}
		e.commitGP(nd, d)

	case irI32Ctz, irI64Ctz:
		w := nd.op == irI64Ctz
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		if a.BitCountState&shared.BitCountTZCNT != 0 {
			a.Tzcnt(d, r0, w)
			a.BitCountState |= shared.BitCountTZCNT << 4
		} else {
			a.Bsf(RDX, r0, w)
			done := a.JccPlaceholder(condNE)
			if w {
				a.MovImm32(d, 64)
			} else {
				a.MovImm32(d, 32)
			}
			end := a.JmpPlaceholder()
			a.PatchRel32(done, a.Len())
			if w {
				a.MovReg64(d, RDX)
			} else {
				a.MovRegReg32(d, RDX)
			}
			a.PatchRel32(end, a.Len())
		}
		e.commitGP(nd, d)

	case irI32Popcnt, irI64Popcnt:
		w := nd.op == irI64Popcnt
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Popcnt(d, r0, w)
		a.BitCountState |= shared.BitCountPOPCNT << 4
		e.commitGP(nd, d)

	case irI32Eqz, irI64Eqz,
		irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
		irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		cc := e.emitIntCompareToFlags(nid)
		if e.flagsOnly != nil && e.flagsOnly[nid] {
			return
		}
		d := e.destGP(nd, RAX)
		a.SetccReg(cc, d)
		e.commitGP(nd, d)

	case irI32WrapI64:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		skipZeroExt := false
		if d == r0 {
			src := &e.ir.nodes[nd.arg0]
			switch src.op {
			case irI64ExtendI32U:
				skipZeroExt = true
			case irI64ShrU:
				if src.arg1 != railIRNoVal && e.ir.nodes[src.arg1].op == irConstI64 && (e.ir.nodes[src.arg1].imm64&63) >= 32 {
					skipZeroExt = true
				}
			case irI64Umulh:
				if (src.arg0 != railIRNoVal && e.ir.nodes[src.arg0].op == irI64ExtendI32U) ||
					(src.arg1 != railIRNoVal && e.ir.nodes[src.arg1].op == irI64ExtendI32U) {
					skipZeroExt = true
				}
			}
		}
		if !skipZeroExt {
			a.MovRegReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI64ExtendI32S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsxd(d, r0)
		e.commitGP(nd, d)
	case irI64ExtendI32U:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		srcOp := e.ir.nodes[nd.arg0].op
		if d != r0 || srcOp == irParam || srcOp == irPhi || srcOp == irGlobalGet || srcOp == irCall || srcOp == irCallIndirect || srcOp == irCopy || srcOp == irI32Smulh {
			a.MovRegReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI32Extend8S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx8(d, r0, false)
		e.commitGP(nd, d)
	case irI32Extend16S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx16(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend8S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx8(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend16S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx16(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend32S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsxd(d, r0)
		e.commitGP(nd, d)

	case irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div:
		f64 := nd.typ == mtF64
		var sseOp byte
		comm := false
		switch nd.op {
		case irF32Add, irF64Add:
			sseOp, comm = 0x58, true
		case irF32Sub, irF64Sub:
			sseOp = 0x5C
		case irF32Mul, irF64Mul:
			sseOp, comm = 0x59, true
		default:
			sseOp = 0x5E
		}
		aNd := &e.ir.nodes[nd.arg0]
		bNd := &e.ir.nodes[nd.arg1]
		aSpilled := aNd.physReg == regNone && !aNd.op.isConst() && aNd.homeSlot >= 0 && nd.arg0 != e.xmm0Val && nd.arg0 != e.xmm1Val
		bSpilled := bNd.physReg == regNone && !bNd.op.isConst() && bNd.homeSlot >= 0 && nd.arg1 != e.xmm0Val && nd.arg1 != e.xmm1Val
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			if e.fused[nd.arg1] || (comm && e.fused[nd.arg0]) {
				loadID, otherID := nd.arg1, nd.arg0
				if comm && e.fused[nd.arg0] {
					loadID, otherID = nd.arg0, nd.arg1
				}
				ln := &e.ir.nodes[loadID]
				rOther := e.loadFP(otherID, 0)
				rAddr := e.loadGP(ln.arg0, RAX)
				if ln.sub&irMemConstBaseFlag != 0 {
					rBase := e.ir.nodes[ln.arg2].physReg
					scale := (ln.sub & irMemScaleMask) >> irMemScaleShift
					a.VFMemIdxScaled(sseOp, d, rOther, rBase, rAddr, scale, int32(ln.imm32), f64)
				} else {
					a.VFMemIdx(sseOp, d, rOther, RBX, rAddr, int32(ln.imm32), f64)
				}
			} else if bNd.op.isConst() && bNd.physReg == regNone && bNd.imm64 != 0 {
				r0 := e.loadFP(nd.arg0, 0)
				site := a.VFMemRipPlaceholder(sseOp, d, r0, f64)
				e.recordFPConst(bNd.imm64, f64, site)
			} else if comm && aNd.op.isConst() && aNd.physReg == regNone && aNd.imm64 != 0 {
				r1 := e.loadFP(nd.arg1, 0)
				site := a.VFMemRipPlaceholder(sseOp, d, r1, f64)
				e.recordFPConst(aNd.imm64, f64, site)
			} else if nd.arg0 == nd.arg1 {
				r0 := e.loadFP(nd.arg0, 0)
				switch sseOp {
				case 0x58:
					a.VFAdd(d, r0, r0, f64)
				case 0x5C:
					a.VFSub(d, r0, r0, f64)
				case 0x59:
					a.VFMul(d, r0, r0, f64)
				default:
					a.VFDiv(d, r0, r0, f64)
				}
			} else if bSpilled {
				r0 := e.loadFP(nd.arg0, 0)
				a.VFMemDisp(sseOp, d, r0, RSP, e.spillOff(bNd.homeSlot), f64)
			} else if comm && aSpilled {
				r1 := e.loadFP(nd.arg1, 0)
				a.VFMemDisp(sseOp, d, r1, RSP, e.spillOff(aNd.homeSlot), f64)
			} else {
				var r0, r1 Reg
				if bNd.physReg == regNone && e.xmm0Val == nd.arg1 && nd.arg0 != nd.arg1 {
					r1 = e.loadFP(nd.arg1, 0)
					r0 = e.loadFP(nd.arg0, 1)
				} else {
					r0 = e.loadFP(nd.arg0, 0)
					r1 = e.loadFP(nd.arg1, 1)
				}
				switch sseOp {
				case 0x58:
					a.VFAdd(d, r0, r1, f64)
				case 0x5C:
					a.VFSub(d, r0, r1, f64)
				case 0x59:
					a.VFMul(d, r0, r1, f64)
				default:
					a.VFDiv(d, r0, r1, f64)
				}
			}
		} else {
			if bSpilled {
				r0 := e.loadFP(nd.arg0, 0)
				if d != r0 {
					a.FMov(d, r0, f64)
				}
				a.FMemDisp(sseOp, d, RSP, e.spillOff(bNd.homeSlot), f64)
			} else if comm && aSpilled {
				r1 := e.loadFP(nd.arg1, 0)
				if d != r1 {
					a.FMov(d, r1, f64)
				}
				a.FMemDisp(sseOp, d, RSP, e.spillOff(aNd.homeSlot), f64)
			} else {
				var r0, r1 Reg
				if nd.arg0 == nd.arg1 {
					r0 = e.loadFP(nd.arg0, 0)
					r1 = r0
				} else if bNd.physReg == regNone && e.xmm0Val == nd.arg1 {
					a.FMov(1, 0, f64)
					e.xmm1Val = nd.arg1
					e.xmm1Mask = 0
					r1 = 1
					r0 = e.loadFP(nd.arg0, 0)
				} else {
					r0 = e.loadFP(nd.arg0, 0)
					r1 = e.loadFP(nd.arg1, 1)
				}
				if comm && d == r1 && d != r0 {
					r0, r1 = r1, r0
				} else if d == r1 && d != r0 {
					e.xmm1Val = railIRNoVal
					e.xmm1Mask = 0
					a.FMov(1, r1, f64)
					r1 = 1
				}
				if d != r0 {
					a.FMov(d, r0, f64)
				}
				switch sseOp {
				case 0x58:
					a.FAdd(d, r1, f64)
				case 0x5C:
					a.FSub(d, r1, f64)
				case 0x59:
					a.FMul(d, r1, f64)
				default:
					a.FDiv(d, r1, f64)
				}
			}
		}
		e.commitFP(nd, d)

	case irF32Min, irF32Max, irF64Min, irF64Max:
		f64 := nd.op == irF64Min || nd.op == irF64Max
		isMax := nd.op == irF32Max || nd.op == irF64Max
		constFinNonZero := func(id uint16) bool {
			cn := &e.ir.nodes[id]
			if !f64 && cn.op == irConstF32 {
				bits := uint32(cn.imm64)
				exp := (bits >> 23) & 0xFF
				return (bits&0x7FFFFFFF) != 0 && exp != 0xFF
			}
			if f64 && cn.op == irConstF64 {
				bits := cn.imm64
				exp := (bits >> 52) & 0x7FF
				return (bits&0x7FFFFFFFFFFFFFFF) != 0 && exp != 0x7FF
			}
			return false
		}
		if e.f.cpuHas(shared.AMD64AVX) && (constFinNonZero(nd.arg0) || constFinNonZero(nd.arg1)) {
			cArg, xArg := nd.arg0, nd.arg1
			if !constFinNonZero(cArg) {
				cArg, xArg = xArg, cArg
			}
			rX := e.loadFP(xArg, 0)
			rC := e.loadFP(cArg, 1)
			d := e.destFP(nd, 0)
			a.VUcomis(rX, rX, f64)
			if isMax {
				a.VFMax(d, rC, rX, f64)
			} else {
				a.VFMin(d, rC, rX, f64)
			}
			jok := a.JccPlaceholder(condNP)
			a.VFAdd(d, d, d, f64) // quieten sNaN -> qNaN (d holds rX when rX is NaN)
			a.PatchRel32(jok, a.Len())
			e.commitFP(nd, d)
			break
		}
		r0 := e.loadFP(nd.arg0, 0)
		r1 := e.loadFP(nd.arg1, 1)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			if d != r0 && d != r1 {
				if isMax {
					a.VFMax(d, r0, r1, f64)
				} else {
					a.VFMin(d, r0, r1, f64)
				}
				a.VUcomis(r0, r1, f64)
				jdone := a.JccPlaceholder(condNE)
				jnan := a.JccPlaceholder(condP)
				if isMax {
					a.VPand(d, r0, r1)
				} else {
					a.VPor(d, r0, r1)
				}
				jdone2 := a.JmpPlaceholder()
				a.PatchRel32(jnan, a.Len())
				a.VFAdd(d, r0, r1, f64)
				a.PatchRel32(jdone, a.Len())
				a.PatchRel32(jdone2, a.Len())
			} else {
				a.VUcomis(r0, r1, f64)
				jslow := a.JccPlaceholder(condE)
				if isMax {
					a.VFMax(d, r0, r1, f64)
				} else {
					a.VFMin(d, r0, r1, f64)
				}
				jdone := a.JmpPlaceholder()
				a.PatchRel32(jslow, a.Len())
				jnan := a.JccPlaceholder(condP)
				if isMax {
					a.VPand(d, r0, r1)
				} else {
					a.VPor(d, r0, r1)
				}
				jdone2 := a.JmpPlaceholder()
				a.PatchRel32(jnan, a.Len())
				a.VFAdd(d, r0, r1, f64)
				a.PatchRel32(jdone, a.Len())
				a.PatchRel32(jdone2, a.Len())
			}
		} else {
			if d == r0 {
				e.f.scalarFMinMaxInto(d, r1, f64, isMax)
			} else if d == r1 {
				e.f.scalarFMinMaxInto(d, r0, f64, isMax)
			} else {
				a.FMov(d, r0, f64)
				e.f.scalarFMinMaxInto(d, r1, f64, isMax)
			}
		}
		e.commitFP(nd, d)

	case irF32Sqrt, irF64Sqrt:
		f64 := nd.op == irF64Sqrt
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VFSqrt(d, r0, r0, f64)
		} else {
			a.FSqrt(d, r0, f64)
		}
		e.commitFP(nd, d)

	case irF32Abs, irF64Abs:
		f64 := nd.op == irF64Abs
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		mask := uint64(0x7FFF_FFFF)
		if f64 {
			mask = 0x7FFF_FFFF_FFFF_FFFF
		}
		if e.f.cpuHas(shared.AMD64AVX) {
			if e.xmm1Mask != mask {
				site := a.VMovsRipPlaceholder(1, f64)
				e.recordFPConst(mask, f64, site)
				e.xmm1Val = railIRNoVal
				e.xmm1Mask = mask
			}
			if f64 {
				a.VAndpd(d, r0, 1)
			} else {
				a.VAndps(d, r0, 1)
			}
		} else {
			if d != r0 {
				a.FMov(d, r0, f64)
			}
			if e.xmm1Mask != mask {
				if f64 {
					a.MovImm64(RAX, 0x7FFF_FFFF_FFFF_FFFF)
					a.MovGprToXmm(1, RAX, true)
				} else {
					a.MovImm32(RAX, 0x7FFF_FFFF)
					a.MovGprToXmm(1, RAX, false)
				}
				e.raxVal = railIRNoVal
				e.xmm1Val = railIRNoVal
				e.xmm1Mask = mask
			}
			a.SseRR(0x66, 0xDB, d, 1, false) // PAND
		}
		e.commitFP(nd, d)

	case irF32Neg, irF64Neg:
		f64 := nd.op == irF64Neg
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		mask := uint64(0x8000_0000)
		if f64 {
			mask = 0x8000_0000_0000_0000
		}
		if e.f.cpuHas(shared.AMD64AVX) {
			if e.xmm1Mask != mask {
				site := a.VMovsRipPlaceholder(1, f64)
				e.recordFPConst(mask, f64, site)
				e.xmm1Val = railIRNoVal
				e.xmm1Mask = mask
			}
			if f64 {
				a.VXorpd(d, r0, 1)
			} else {
				a.VXorps(d, r0, 1)
			}
		} else {
			if d != r0 {
				a.FMov(d, r0, f64)
			}
			if e.xmm1Mask != mask {
				if f64 {
					a.MovImm64(RAX, 0x8000_0000_0000_0000)
					a.MovGprToXmm(1, RAX, true)
				} else {
					a.MovImm32(RAX, -0x8000_0000)
					a.MovGprToXmm(1, RAX, false)
				}
				e.raxVal = railIRNoVal
				e.xmm1Val = railIRNoVal
				e.xmm1Mask = mask
			}
			a.SseRR(0x66, 0xEF, d, 1, false) // PXOR
		}
		e.commitFP(nd, d)

	case irF32Copysign, irF64Copysign:
		f64 := nd.op == irF64Copysign
		r0 := e.loadFP(nd.arg0, 0)
		r1 := e.loadFP(nd.arg1, 1)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) && r0 != 0 && r1 != 1 {
			signMask := uint64(0x8000_0000)
			if f64 {
				signMask = 0x8000_0000_0000_0000
			}
			site := a.VMovsRipPlaceholder(0, f64)
			e.recordFPConst(signMask, f64, site)
			a.VPand(1, 0, r1)
			a.VPandn(0, 0, r0)
			a.VPor(d, 0, 1)
		} else {
			a.MovXmmToGpr(RAX, r0, f64)
			a.MovXmmToGpr(RDX, r1, f64)
			if f64 {
				a.Push(RCX)
				a.MovImm64(RCX, 0x7FFF_FFFF_FFFF_FFFF)
				a.AluRR(0x21, RAX, RCX, true)
				a.MovImm64(RCX, 0x8000_0000_0000_0000)
				a.AluRR(0x21, RDX, RCX, true)
				a.Pop(RCX)
				a.AluRR(0x09, RAX, RDX, true)
			} else {
				a.AluRI(4, RAX, 0x7FFF_FFFF, false)
				a.AluRI(4, RDX, -0x8000_0000, false)
				a.AluRR(0x09, RAX, RDX, false)
			}
			a.MovGprToXmm(d, RAX, f64)
		}
		e.commitFP(nd, d)

	case irF32Ceil, irF64Ceil, irF32Floor, irF64Floor, irF32Trunc, irF64Trunc, irF32Nearest, irF64Nearest:
		f64 := nd.typ == mtF64
		var mode byte
		switch nd.op {
		case irF32Nearest, irF64Nearest:
			mode = 0x08
		case irF32Floor, irF64Floor:
			mode = 0x09
		case irF32Ceil, irF64Ceil:
			mode = 0x0A
		default:
			mode = 0x0B
		}
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VRound(d, r0, f64, mode)
		} else {
			a.Round(d, r0, f64, mode)
		}
		e.commitFP(nd, d)

	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
		irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		f64 := nd.op >= irF64Eq
		emitCmp := func(lhsID, rhsID uint16) {
			rNd := &e.ir.nodes[rhsID]
			if e.f.cpuHas(shared.AMD64AVX) && rNd.op.isConst() && rNd.physReg == regNone && rNd.imm64 != 0 {
				r0 := e.loadFP(lhsID, 0)
				site := a.VUcomiRipPlaceholder(r0, f64)
				e.recordFPConst(rNd.imm64, f64, site)
				return
			}
			r0 := e.loadFP(lhsID, 0)
			r1 := e.loadFP(rhsID, 1)
			e.emitUcomis(r0, r1, f64)
		}
		flagsOnly := e.flagsOnly != nil && e.curEmitNode != railIRNoVal && e.flagsOnly[e.curEmitNode]
		d := Reg(RAX)
		if !flagsOnly {
			d = e.destGP(nd, RAX)
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		switch nd.op {
		case irF32Eq, irF64Eq:
			if nd.arg0 == nd.arg1 {
				r0 := e.loadFP(nd.arg0, 0)
				e.emitUcomis(r0, r0, f64)
				if !flagsOnly {
					a.SetccReg(condNP, d)
				}
				e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condNP
			} else {
				emitCmp(nd.arg0, nd.arg1)
				a.SetccAL(condE)
				a.MovImm32(RDX, 0)
				a.Cmovcc(condP, RAX, RDX, false)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
		case irF32Ne, irF64Ne:
			if nd.arg0 == nd.arg1 {
				r0 := e.loadFP(nd.arg0, 0)
				e.emitUcomis(r0, r0, f64)
				if !flagsOnly {
					a.SetccReg(condP, d)
				}
				e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condP
			} else {
				emitCmp(nd.arg0, nd.arg1)
				a.SetccAL(condNE)
				a.MovImm32(RDX, 1)
				a.Cmovcc(condP, RAX, RDX, false)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
		case irF32Gt, irF64Gt:
			emitCmp(nd.arg0, nd.arg1)
			if !flagsOnly {
				a.SetccAL(condA)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condA
		case irF32Ge, irF64Ge:
			emitCmp(nd.arg0, nd.arg1)
			if !flagsOnly {
				a.SetccAL(condAE)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condAE
		case irF32Lt, irF64Lt:
			emitCmp(nd.arg1, nd.arg0)
			if !flagsOnly {
				a.SetccAL(condA)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condA
		case irF32Le, irF64Le:
			emitCmp(nd.arg1, nd.arg0)
			if !flagsOnly {
				a.SetccAL(condAE)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condAE
		}
		if !flagsOnly {
			e.commitGP(nd, d)
		}

	case irF64PromoteF32:
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtss2sd(d, r0, r0)
		} else {
			a.Cvtss2sd(d, r0)
		}
		e.commitFP(nd, d)
	case irF32DemoteF64:
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtsd2ss(d, r0, r0)
		} else {
			a.Cvtsd2ss(d, r0)
		}
		e.commitFP(nd, d)
	case irF32ConvertI32S, irF64ConvertI32S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, r0, nd.op == irF64ConvertI32S, false)
		e.commitFP(nd, d)
	case irF32ConvertI32U, irF64ConvertI32U:
		r0 := e.loadGP(nd.arg0, RAX)
		a.MovRegReg32(RAX, r0) // zero-extend to 64-bit
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, RAX, nd.op == irF64ConvertI32U, true)
		e.commitFP(nd, d)
	case irF32ConvertI64S, irF64ConvertI64S:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, r0, nd.op == irF64ConvertI64S, true)
		e.commitFP(nd, d)
	case irF32ConvertI64U, irF64ConvertI64U:
		isF64 := nd.op == irF64ConvertI64U
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destFP(nd, 0)
		e.f.scalarZero(d)
		a.TestSelf(r0, true)
		big := a.JccPlaceholder(condS)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtsi2f(d, d, r0, isF64, true)
		} else {
			a.Cvtsi2f(d, r0, isF64, true)
		}
		done := a.JmpPlaceholder()
		a.PatchRel32(big, a.Len())
		if r0 != RAX {
			a.MovReg64(RAX, r0)
		}
		a.MovReg64(RDX, RAX)
		a.ShiftImm(5, RAX, 1, true)
		a.AluRI(4, RDX, 1, true)
		a.AluRR(0x09, RAX, RDX, true)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtsi2f(d, d, RAX, isF64, true)
			a.VFAdd(d, d, d, isF64)
		} else {
			a.Cvtsi2f(d, RAX, isF64, true)
			a.FAdd(d, d, isF64)
		}
		a.PatchRel32(done, a.Len())
		e.commitFP(nd, d)
	case irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
		e.emitTrunc(nd)
	case irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U:
		e.emitTruncSat(nd)
	case irI32ReinterpretF32, irI64ReinterpretF64:
		r0 := e.loadFP(nd.arg0, 0)
		d := e.destGP(nd, RAX)
		a.MovXmmToGpr(d, r0, nd.op == irI64ReinterpretF64)
		e.commitGP(nd, d)
	case irF32ReinterpretI32, irF64ReinterpretI64:
		r0 := e.loadGP(nd.arg0, RAX)
		d := e.destFP(nd, 0)
		a.MovGprToXmm(d, r0, nd.op == irF64ReinterpretI64)
		e.commitFP(nd, d)

	case irSelect:
		// Branchless AVX FP select:
		// 1) Exact IEEE-754 min/max: select(a, b, a < b) -> VMIN, select(a, b, a > b) -> VMAX,
		//    select(b, a, a < b) -> VMAX(b, a), select(b, a, a > b) -> VMIN(b, a).
		//    Valid even when cond has multiple uses (e.g. argmax/argmin: best + idx) because
		//    a and b are operands of nd itself and VMIN/VMAX preserves EFLAGS for sibling selects!
		// 2) General FP-compare select: VCMPSS/VCMPSD + VBLENDVPS/VBLENDVPD (zero branch mispredicts!).
		if nd.typ.isFloat() && e.f.cpuHas(shared.AMD64AVX) && nd.arg2 != railIRNoVal {
			cnd := &e.ir.nodes[nd.arg2]
			isF64 := nd.typ == mtF64
			cmpF64 := cnd.op >= irF64Eq && cnd.op <= irF64Ge
			if !cnd.dead && cnd.op.isOrderedFloatCompare() && cmpF64 == isF64 &&
				!e.fused[cnd.arg0] && !e.fused[cnd.arg1] {
				d := e.destFP(nd, 0)
				isLt := cnd.op == irF32Lt || cnd.op == irF64Lt
				isGt := cnd.op == irF32Gt || cnd.op == irF64Gt
				if isLt && nd.arg0 == cnd.arg0 && nd.arg1 == cnd.arg1 {
					rA := e.loadFP(cnd.arg0, 0)
					rB := e.loadFP(cnd.arg1, 1)
					a.VFMin(d, rA, rB, isF64)
					e.commitFP(nd, d)
					return
				}
				if isGt && nd.arg0 == cnd.arg0 && nd.arg1 == cnd.arg1 {
					rA := e.loadFP(cnd.arg0, 0)
					rB := e.loadFP(cnd.arg1, 1)
					a.VFMax(d, rA, rB, isF64)
					e.commitFP(nd, d)
					return
				}
				if isLt && nd.arg0 == cnd.arg1 && nd.arg1 == cnd.arg0 {
					rB := e.loadFP(cnd.arg1, 0)
					rA := e.loadFP(cnd.arg0, 1)
					a.VFMax(d, rB, rA, isF64)
					e.commitFP(nd, d)
					return
				}
				if isGt && nd.arg0 == cnd.arg1 && nd.arg1 == cnd.arg0 {
					rB := e.loadFP(cnd.arg1, 0)
					rA := e.loadFP(cnd.arg0, 1)
					a.VFMin(d, rB, rA, isF64)
					e.commitFP(nd, d)
					return
				}
				// General ordered FP compare -> VCMPSS/VCMPSD xmm0, a, b, imm + VBLENDVPS/VBLENDVPD.
				// Safe whenever at least one of (arg0, arg1) is in a register OR dest d >= 2
				// (so d can stage arg0 while XMM0 holds the mask and XMM1 stages arg1).
				tReg := e.ir.nodes[nd.arg0].physReg
				fReg := e.ir.nodes[nd.arg1].physReg
				if e.fused[nd.arg2] && e.useCount[nd.arg2] == 1 && (tReg != regNone || fReg != regNone || (d != 0 && d != 1)) {
					var imm byte
					switch cnd.op {
					case irF32Lt, irF64Lt:
						imm = 1 // LT_OS
					case irF32Le, irF64Le:
						imm = 2 // LE_OS
					case irF32Ge, irF64Ge:
						imm = 13 // GE_OQ
					case irF32Gt, irF64Gt:
						imm = 14 // GT_OQ
					}
					rA := e.loadFP(cnd.arg0, 0)
					rB := e.loadFP(cnd.arg1, 1)
					a.VFCmpS(0, rA, rB, isF64, imm)
					rT := tReg
					if rT == regNone {
						if fReg == regNone {
							rT = e.loadFP(nd.arg0, d)
						} else {
							rT = e.loadFP(nd.arg0, 1)
						}
					}
					rF := fReg
					if rF == regNone {
						rF = e.loadFP(nd.arg1, 1)
					}
					a.VBlendV(d, rF, rT, 0, isF64)
					e.commitFP(nd, d)
					return
				}
			}
		}
		// Fused compound integer select:
		//   select(T, F, and(c0, c1)) -> cmp0; mov tmp, T; cmov!cc0 tmp, F; cmp1; cmov!cc1 / cmovcc1
		//   select(T, F, or(c0, c1))  -> cmp0; mov tmp, F; cmovcc0  tmp, T; cmp1; cmovcc1  / cmov!cc1
		// Eliminates setcc + movzx + setcc + movzx + test in favor of two direct CMOVs.
		if !nd.typ.isFloat() && nd.arg2 != railIRNoVal && e.fused[nd.arg2] {
			cnd := &e.ir.nodes[nd.arg2]
			if (cnd.op == irI32And || cnd.op == irI32Or) && e.fused[cnd.arg0] && e.fused[cnd.arg1] {
				w := nd.typ == mtI64
				d := nd.physReg
				c0, c1 := cnd.arg0, cnd.arg1
				loadIntoNoFlags := func(valID uint16, dst Reg) {
					vn := &e.ir.nodes[valID]
					if vn.physReg == dst {
						return
					}
					if !w && vn.op == irConstI32 {
						a.MovImm32(dst, int32(vn.imm64))
					} else if w && vn.op == irConstI64 {
						a.MovImm64(dst, vn.imm64)
					} else {
						r := e.loadGPNoFlags(valID, dst)
						if r != dst {
							if w {
								a.MovReg64(dst, r)
							} else {
								a.MovRegReg32(dst, r)
							}
						}
					}
					if dst == RDX {
						e.rdxVal = railIRNoVal
					} else if dst == RAX {
						e.raxVal = railIRNoVal
					}
				}
				if cnd.op == irI32And {
					if d == e.ir.nodes[nd.arg1].physReg {
						// d already holds F; use RDX for intermediate and update d last.
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.arg0, RDX)
						a.Cmovcc(invertCond(cc0), RDX, d, w)
						e.rdxVal = railIRNoVal
						e.raxVal = railIRNoVal
						cc1 := e.emitIntCompareToFlags(c1)
						a.Cmovcc(cc1, d, RDX, w)
					} else {
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.arg0, d)
						rF := e.loadGPNoFlags(nd.arg1, RAX)
						a.Cmovcc(invertCond(cc0), d, rF, w)
						cc1 := e.emitIntCompareToFlags(c1)
						rF = e.loadGPNoFlags(nd.arg1, RAX)
						a.Cmovcc(invertCond(cc1), d, rF, w)
					}
				} else {
					if d == e.ir.nodes[nd.arg0].physReg {
						// d already holds T; use RDX for intermediate and update d last.
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.arg1, RDX)
						a.Cmovcc(cc0, RDX, d, w)
						e.rdxVal = railIRNoVal
						e.raxVal = railIRNoVal
						cc1 := e.emitIntCompareToFlags(c1)
						a.Cmovcc(invertCond(cc1), d, RDX, w)
					} else {
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.arg1, d)
						rT := e.loadGPNoFlags(nd.arg0, RAX)
						a.Cmovcc(cc0, d, rT, w)
						cc1 := e.emitIntCompareToFlags(c1)
						rT = e.loadGPNoFlags(nd.arg0, RAX)
						a.Cmovcc(cc1, d, rT, w)
					}
				}
				e.commitGP(nd, d)
				return
			}
		}
		var cc Cond
		if e.fused[nd.arg2] {
			cc = e.emitIntCompareToFlags(nd.arg2)
		} else if e.cmpFlagVal == nd.arg2 {
			cc = e.cmpFlagCC
		} else {
			if e.zfVal != nd.arg2 || e.zfWidth {
				rc := e.loadGP(nd.arg2, RAX)
				a.TestSelf(rc, false)
				e.zfVal, e.zfWidth, e.zfSignValid = nd.arg2, false, true
			}
			cc = condNE
			e.cmpFlagVal, e.cmpFlagCC = nd.arg2, cc
		}
		if nd.typ.isFloat() {
			rT := e.loadFP(nd.arg0, 0)
			rF := e.loadFP(nd.arg1, 1)
			d := e.destFP(nd, 0)
			if d == rF {
				skip := a.JccPlaceholder(invertCond(cc))
				e.emitFMov(d, rT, nd.typ == mtF64)
				a.PatchRel32(skip, a.Len())
			} else {
				if d != rT {
					e.emitFMov(d, rT, nd.typ == mtF64)
				}
				skip := a.JccPlaceholder(cc)
				e.emitFMov(d, rF, nd.typ == mtF64)
				a.PatchRel32(skip, a.Len())
			}
			e.commitFP(nd, d)
		} else {
			w := nd.typ == mtI64
			d := e.destGP(nd, RAX)
			tNd := &e.ir.nodes[nd.arg0]
			fNd := &e.ir.nodes[nd.arg1]
			fIsImm32 := (!w && fNd.op == irConstI32) || (w && fNd.op == irConstI64 && int64(fNd.imm64) >= -0x8000_0000 && int64(fNd.imm64) <= 0x7FFF_FFFF)
			tIsImm32 := (!w && tNd.op == irConstI32) || (w && tNd.op == irConstI64 && int64(tNd.imm64) >= -0x8000_0000 && int64(tNd.imm64) <= 0x7FFF_FFFF)
			if fIsImm32 && (tNd.physReg != d || tNd.physReg == regNone) && d != RAX {
				rT := e.loadGPNoFlags(nd.arg0, RAX)
				if d == rT {
					rF := e.loadGPNoFlags(nd.arg1, RDX)
					a.Cmovcc(invertCond(cc), d, rF, w)
				} else {
					if w {
						a.MovImm64(d, fNd.imm64)
					} else {
						a.MovImm32(d, int32(fNd.imm64))
					}
					a.Cmovcc(cc, d, rT, w)
				}
			} else if tIsImm32 && (fNd.physReg != d || fNd.physReg == regNone) && d != RAX {
				rF := e.loadGPNoFlags(nd.arg1, RAX)
				if d == rF {
					rT := e.loadGPNoFlags(nd.arg0, RDX)
					a.Cmovcc(cc, d, rT, w)
				} else {
					if w {
						a.MovImm64(d, tNd.imm64)
					} else {
						a.MovImm32(d, int32(tNd.imm64))
					}
					a.Cmovcc(invertCond(cc), d, rF, w)
				}
			} else {
				rT := e.loadGPNoFlags(nd.arg0, RAX)
				rF := e.loadGPNoFlags(nd.arg1, RDX)
				if d == rT {
					a.Cmovcc(invertCond(cc), d, rF, w)
				} else if d == rF {
					a.Cmovcc(cc, d, rT, w)
				} else {
					if w {
						a.MovReg64(d, rF)
					} else {
						a.MovRegReg32(d, rF)
					}
					a.Cmovcc(cc, d, rT, w)
				}
			}
			e.commitGP(nd, d)
		}

	case irLoad:
		e.emitLoad(nd)
	case irStore:
		e.emitStore(nd)

	case irGlobalGet:
		if reg, ok := e.modGlobalRegOf(nd.imm32); ok {
			d := e.destGP(nd, RAX)
			if d != reg {
				if nd.typ == mtI64 {
					a.MovReg64(d, reg)
				} else {
					a.MovRegReg32(d, reg)
				}
			}
			e.commitGP(nd, d)
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
			if !e.rdxGlobalsValid {
				e.rdxVal = railIRNoVal
				a.Load64(RDX, RBX, -int32(offGlobalsPtr))
				e.rdxGlobalsValid = true
			}
			if nd.typ.isFloat() {
				d := e.destFP(nd, 0)
				a.FLoadDisp(d, RDX, directOff, nd.typ == mtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, RAX)
				if nd.typ == mtI64 {
					a.Load64(d, RDX, directOff)
				} else {
					a.Load32(d, RDX, directOff)
				}
				e.commitGP(nd, d)
			}
			return
		}
		e.raxVal = railIRNoVal
		a.Load64(RAX, RBX, -int32(offGlobalsPtr))
		a.Load64(RAX, RAX, int32(nd.imm32)*8)
		if nd.typ.isFloat() {
			d := e.destFP(nd, 0)
			a.FLoadDisp(d, RAX, 0, nd.typ == mtF64)
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			if nd.typ == mtI64 {
				a.Load64(d, RAX, 0)
			} else {
				a.Load32(d, RAX, 0)
			}
			e.commitGP(nd, d)
		}

	case irGlobalSet:
		if reg, ok := e.modGlobalRegOf(nd.imm32); ok {
			r := e.loadGP(nd.arg0, RAX)
			if r != reg {
				if e.ir.nodes[nd.arg0].typ == mtI64 {
					a.MovReg64(reg, r)
				} else {
					a.MovRegReg32(reg, r)
				}
			}
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.imm32); ok {
			if !e.rdxGlobalsValid {
				e.rdxVal = railIRNoVal
				a.Load64(RDX, RBX, -int32(offGlobalsPtr))
				e.rdxGlobalsValid = true
			}
			vNd := &e.ir.nodes[nd.arg0]
			if vNd.typ.isFloat() {
				r := e.loadFP(nd.arg0, 0)
				a.FStoreDisp(RDX, directOff, r, vNd.typ == mtF64)
			} else if vNd.op == irConstI32 {
				a.StoreImm32Mem(RDX, directOff, int32(vNd.imm64))
			} else {
				r := e.loadGP(nd.arg0, RAX)
				if vNd.typ == mtI64 {
					a.Store64(RDX, directOff, r)
				} else {
					a.Store32(RDX, directOff, r)
				}
			}
			return
		}
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		a.Load64(RDX, RBX, -int32(offGlobalsPtr))
		a.Load64(RDX, RDX, int32(nd.imm32)*8)
		vNd := &e.ir.nodes[nd.arg0]
		if vNd.typ.isFloat() {
			r := e.loadFP(nd.arg0, 0)
			a.FStoreDisp(RDX, 0, r, vNd.typ == mtF64)
		} else if vNd.op == irConstI32 {
			a.StoreImm32Mem(RDX, 0, int32(vNd.imm64))
		} else {
			r := e.loadGP(nd.arg0, RAX)
			if vNd.typ == mtI64 {
				a.Store64(RDX, 0, r)
			} else {
				a.Store32(RDX, 0, r)
			}
		}

	case irMemSize:
		d := e.destGP(nd, RAX)
		a.Load32(d, RBX, -int32(bdCurPages))
		e.commitGP(nd, d)

	case irMemGrow:
		rDelta := e.loadGP(nd.arg0, RDX)
		a.Load32(RAX, RBX, -int32(bdCurPages))
		a.TestSelf(rDelta, false)
		zeroDelta := a.JccPlaceholder(condE)
		a.MovRegReg32(RCX, RAX)
		a.Add32(RCX, rDelta)
		failOverflow := a.JccPlaceholder(condB)
		a.Load32(RDX, RBX, -int32(bdMaxPages))
		a.Cmp32(RCX, RDX)
		failMax := a.JccPlaceholder(condA)
		a.Load64(RDX, RBX, -int32(offMemoryDirPtr))
		a.TestSelf(RDX, true)
		noPolicyDir := a.JccPlaceholder(condE)
		a.Load32(RDX, RDX, abi.MemoryDirPolicyMaxPagesOffset)
		a.TestSelf(RDX, false)
		noPolicy := a.JccPlaceholder(condE)
		a.Cmp32(RCX, RDX)
		failPolicy := a.JccPlaceholder(condA)
		policyDone := a.Len()
		a.PatchRel32(noPolicyDir, policyDone)
		a.PatchRel32(noPolicy, policyDone)
		a.Store32(RBX, -int32(bdCurPages), RCX)
		a.MovRegReg32(RDX, RCX)
		if pageLog := e.f.memoryPageSizeLog2(0); pageLog != 0 {
			a.ShiftImm(4, RDX, pageLog, true)
		}
		a.Store64(RBX, -int32(bdCurBytes), RDX)
		a.Store32(RBX, -8, RDX)
		if e.f.memSizeReg != regNone {
			a.MovReg64(e.f.memSizeReg, RDX)
		}
		done := a.JmpPlaceholder()
		failOff := a.Len()
		a.PatchRel32(failOverflow, failOff)
		a.PatchRel32(failMax, failOff)
		a.PatchRel32(failPolicy, failOff)
		a.MovImm32(RAX, -1)
		endOff := a.Len()
		a.PatchRel32(zeroDelta, endOff)
		a.PatchRel32(done, endOff)
		d := e.destGP(nd, RAX)
		if d != RAX {
			a.MovRegReg32(d, RAX)
		}
		e.commitGP(nd, d)

	case irMemCopy:
		e.emitMemCopy(nd)

	case irMemFill:
		e.emitMemFill(nd)

	case irCall:
		e.emitCall(nid, nd)

	case irCallIndirect:
		e.emitCallIndirect(nid, nd)
	}
}

func (e *irEmitter) emitMemCopy(nd *irNode) {
	a := e.f.a
	// Fast path: small constant length (<= 32B) unrolled straight-line with
	// load-all-before-store-all overlap safety and zero pushes/branches.
	if cntNd := &e.ir.nodes[nd.arg2]; cntNd.op == irConstI32 {
		n := uint32(cntNd.imm64)
		if n <= 32 {
			a.Load64(RCX, RBX, -int32(bdCurBytes))
			if n > 0 {
				a.AluRI(5, RCX, int32(n), true)
				e.f.trapIf(condB, trapMemOOB)
			}
			rDst := e.loadGP(nd.arg0, RAX)
			a.MovRegReg32(RAX, rDst)
			e.raxVal = railIRNoVal
			a.AluRR(0x39, RAX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			rSrc := e.loadGP(nd.arg1, RDX)
			a.MovRegReg32(RDX, rSrc)
			e.rdxVal = railIRNoVal
			a.AluRR(0x39, RDX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			ni := int32(n)
			switch {
			case n == 1:
				a.LoadIdx(RCX, RBX, RDX, 0, 1, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 1)
			case n == 2:
				a.LoadIdx(RCX, RBX, RDX, 0, 2, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 2)
			case n == 3:
				a.LoadIdx(RCX, RBX, RDX, 0, 2, false, false)
				a.MovGprToXmm(0, RCX, false)
				a.LoadIdx(RCX, RBX, RDX, 2, 1, false, false)
				a.StoreIdx(RBX, RAX, RCX, 2, 1)
				a.MovXmmToGpr(RCX, 0, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 2)
			case n == 4:
				a.LoadIdx(RCX, RBX, RDX, 0, 4, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 4)
			case n < 8:
				a.LoadIdx(RCX, RBX, RDX, 0, 4, false, false)
				a.MovGprToXmm(0, RCX, false)
				a.LoadIdx(RCX, RBX, RDX, ni-4, 4, false, false)
				a.StoreIdx(RBX, RAX, RCX, ni-4, 4)
				a.MovXmmToGpr(RCX, 0, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 4)
			case n == 8:
				a.LoadIdx(RCX, RBX, RDX, 0, 8, false, true)
				a.StoreIdx(RBX, RAX, RCX, 0, 8)
			case n < 16:
				a.LoadIdx(RCX, RBX, RDX, 0, 8, false, true)
				a.MovGprToXmm(0, RCX, true)
				a.LoadIdx(RCX, RBX, RDX, ni-8, 8, false, true)
				a.StoreIdx(RBX, RAX, RCX, ni-8, 8)
				a.MovXmmToGpr(RCX, 0, true)
				a.StoreIdx(RBX, RAX, RCX, 0, 8)
			case n == 16:
				a.MovdquLoadIdx(0, RBX, RDX, 0)
				a.MovdquStoreIdx(RBX, RAX, 0, 0)
			default: // 17..32
				a.MovdquLoadIdx(0, RBX, RDX, 0)
				a.MovdquLoadIdx(1, RBX, RDX, ni-16)
				a.MovdquStoreIdx(RBX, RAX, 0, 0)
				a.MovdquStoreIdx(RBX, RAX, 1, ni-16)
			}
			return
		}
	}

	// Exact Wasm 3.0 bounds check (including count == 0) before touching RSP/RDI/RSI.
	rCnt := e.loadGP(nd.arg2, RCX)
	a.MovRegReg32(RCX, rCnt) // zero-extends 32-bit count into RCX
	a.Load64(RAX, RBX, -int32(bdCurBytes))
	e.raxVal = railIRNoVal
	a.AluRR(0x29, RAX, RCX, true) // RAX = memBytes - count
	e.f.trapIf(condB, trapMemOOB)
	rDst := e.loadGP(nd.arg0, RDX)
	a.MovRegReg32(RDX, rDst)
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true) // dst > memBytes - count
	e.f.trapIf(condA, trapMemOOB)
	rSrc := e.loadGP(nd.arg1, RDX)
	a.MovRegReg32(RDX, rSrc)
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true) // src > memBytes - count
	e.f.trapIf(condA, trapMemOOB)

	a.TestSelf(RCX, true)
	doneZero := a.JccPlaceholder(condE)

	// Load dst -> RAX, src -> RDX (both zero-extended u32; RAX/RCX/RDX are unallocated).
	rDst2 := e.loadGP(nd.arg0, RAX)
	a.MovRegReg32(RAX, rDst2)
	e.raxVal = railIRNoVal
	rSrc2 := e.loadGP(nd.arg1, RDX)
	a.MovRegReg32(RDX, rSrc2)

	a.Push(RDI)
	a.Push(RSI)
	a.MovReg64(RDI, RAX)
	a.AluRR(0x01, RDI, RBX, true) // RDI = &mem[dst]
	a.MovReg64(RSI, RDX)
	a.AluRR(0x01, RSI, RBX, true) // RSI = &mem[src]

	a.AluRR(0x29, RAX, RDX, true) // RAX = dst - src
	doneSame := a.JccPlaceholder(condE)
	a.AluRR(0x39, RAX, RCX, true) // (uint64)(dst - src) < count iff src < dst < src+count
	bwdBr := a.JccPlaceholder(condB)

	// Forward copy (DF=0 by ABI).
	a.RepMovsb()
	fwdDone := a.JmpPlaceholder()

	// Backward copy (src < dst < src + count): 8B loop, 1B tail.
	a.PatchRel32(bwdBr, a.Len())
	back8 := a.Len()
	a.AluRI(7, RCX, 8, true)
	back8Done := a.JccPlaceholder(condB)
	a.LoadIdx(RAX, RSI, RCX, -8, 8, false, true)
	a.StoreIdx(RDI, RCX, RAX, -8, 8)
	a.AluRI(5, RCX, 8, true)
	a.JmpBack(back8)
	a.PatchRel32(back8Done, a.Len())

	back1 := a.Len()
	a.TestSelf(RCX, true)
	bwdDone := a.JccPlaceholder(condE)
	a.LoadIdx(RAX, RSI, RCX, -1, 1, false, false)
	a.StoreIdx(RDI, RCX, RAX, -1, 1)
	a.AluRI(5, RCX, 1, true)
	a.JmpBack(back1)

	popPC := a.Len()
	a.PatchRel32(doneSame, popPC)
	a.PatchRel32(fwdDone, popPC)
	a.PatchRel32(bwdDone, popPC)
	a.Pop(RSI)
	a.Pop(RDI)
	a.PatchRel32(doneZero, a.Len())
}

func (e *irEmitter) emitMemFill(nd *irNode) {
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	a := e.f.a
	// Fast path: small constant length (<= 32B) unrolled straight-line.
	if cntNd := &e.ir.nodes[nd.arg2]; cntNd.op == irConstI32 {
		n := uint32(cntNd.imm64)
		if n <= 32 {
			a.Load64(RCX, RBX, -int32(bdCurBytes))
			if n > 0 {
				a.AluRI(5, RCX, int32(n), true)
				e.f.trapIf(condB, trapMemOOB)
			}
			rDst := e.loadGP(nd.arg0, RDX)
			a.MovRegReg32(RDX, rDst)
			a.AluRR(0x39, RDX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			if valNd := &e.ir.nodes[nd.arg1]; valNd.op == irConstI32 {
				b := uint8(valNd.imm64)
				if b == 0 {
					a.AluRR(0x31, RAX, RAX, false) // XOR EAX, EAX
				} else {
					a.MovImm64(RAX, uint64(b)*0x0101010101010101)
				}
			} else {
				rVal := e.loadGP(nd.arg1, RAX)
				a.MovRegReg32(RAX, rVal)
				a.AluRI(4, RAX, 0xFF, false)
				a.MovImm64(RCX, 0x0101010101010101)
				a.IMul(RAX, RCX, true)
			}
			ni := int32(n)
			switch {
			case n == 1:
				a.StoreIdx(RBX, RDX, RAX, 0, 1)
			case n == 2:
				a.StoreIdx(RBX, RDX, RAX, 0, 2)
			case n == 3:
				a.StoreIdx(RBX, RDX, RAX, 0, 2)
				a.StoreIdx(RBX, RDX, RAX, 2, 1)
			case n == 4:
				a.StoreIdx(RBX, RDX, RAX, 0, 4)
			case n < 8:
				a.StoreIdx(RBX, RDX, RAX, 0, 4)
				a.StoreIdx(RBX, RDX, RAX, ni-4, 4)
			case n == 8:
				a.StoreIdx(RBX, RDX, RAX, 0, 8)
			case n < 16:
				a.StoreIdx(RBX, RDX, RAX, 0, 8)
				a.StoreIdx(RBX, RDX, RAX, ni-8, 8)
			default: // 16..32
				off := int32(0)
				for ; off+8 <= ni; off += 8 {
					a.StoreIdx(RBX, RDX, RAX, off, 8)
				}
				if off < ni {
					a.StoreIdx(RBX, RDX, RAX, ni-8, 8)
				}
			}
			return
		}
	}

	// Exact Wasm 3.0 bounds check (including count == 0) before touching RSP/RDI.
	rCnt := e.loadGP(nd.arg2, RCX)
	a.MovRegReg32(RCX, rCnt)
	a.Load64(RAX, RBX, -int32(bdCurBytes))
	e.raxVal = railIRNoVal
	a.AluRR(0x29, RAX, RCX, true)
	e.f.trapIf(condB, trapMemOOB)
	rDst := e.loadGP(nd.arg0, RDX)
	a.MovRegReg32(RDX, rDst)
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true)
	e.f.trapIf(condA, trapMemOOB)

	a.TestSelf(RCX, true)
	doneZero := a.JccPlaceholder(condE)

	// RDX already holds zero-extended dst; load val into RAX (AL = fill byte).
	rVal := e.loadGP(nd.arg1, RAX)
	a.MovRegReg32(RAX, rVal)
	a.Push(RDI)
	a.MovReg64(RDI, RDX)
	a.AluRR(0x01, RDI, RBX, true) // RDI = &mem[dst]
	a.RepStosb()
	a.Pop(RDI)
	a.PatchRel32(doneZero, a.Len())
}

func (e *irEmitter) emitTrunc(nd *irNode) {
	a := e.f.a
	f64src := nd.op == irI32TruncF64S || nd.op == irI32TruncF64U ||
		nd.op == irI64TruncF64S || nd.op == irI64TruncF64U
	dstWide := nd.op >= irI64TruncF32S
	signed := nd.op == irI32TruncF32S || nd.op == irI32TruncF64S ||
		nd.op == irI64TruncF32S || nd.op == irI64TruncF64S

	x := e.loadFP(nd.arg0, 0)
	d := e.destGP(nd, RAX)
	minBits, maxBits := truncLimitBits(signed, f64src, dstWide)
	e.emitUcomisImm(x, minBits, f64src)
	e.f.trapIf(condBE, trapTruncOverflow)
	e.emitUcomisImm(x, maxBits, f64src)
	e.f.trapIf(condAE, trapTruncOverflow)

	switch {
	case signed:
		a.Cvttf2si(d, x, f64src, dstWide)
	case !dstWide:
		a.Cvttf2si(d, x, f64src, true)
	default:
		if x != 0 {
			e.emitFMov(0, x, f64src)
			x = 0
		}
		e.loadImmFP(1, floatBits2p63(f64src), f64src)
		e.emitUcomis(x, 1, f64src)
		simple := a.JccPlaceholder(condB)
		a.FSub(x, 1, f64src)
		a.Cvttf2si(d, x, f64src, true)
		a.MovImm64(RDX, 0x8000000000000000)
		a.Add64(d, RDX)
		done := a.JmpPlaceholder()
		a.PatchRel32(simple, a.Len())
		a.Cvttf2si(d, x, f64src, true)
		a.PatchRel32(done, a.Len())
	}
	e.commitGP(nd, d)
}

func (e *irEmitter) emitTruncSat(nd *irNode) {
	a := e.f.a
	f64src := nd.op == irI32TruncSatF64S || nd.op == irI32TruncSatF64U ||
		nd.op == irI64TruncSatF64S || nd.op == irI64TruncSatF64U
	dstWide := nd.op >= irI64TruncSatF32S
	signed := nd.op == irI32TruncSatF32S || nd.op == irI32TruncSatF64S ||
		nd.op == irI64TruncSatF32S || nd.op == irI64TruncSatF64S

	x := e.loadFP(nd.arg0, 0)
	// Use RDX (or RAX for u64 where loadImmFP finishes before writing d) if spilled so RCX stays free.
	scratchDst := RDX
	if !signed && dstWide {
		scratchDst = RAX
	}
	d := e.destGP(nd, scratchDst)
	if signed {
		n := 32
		if dstWide {
			n = 64
		}
		a.Cvttf2si(d, x, f64src, dstWide)
		e.emitUcomis(x, x, f64src)
		notNaN := a.JccPlaceholder(condNP)
		a.XorSelf32(d)
		toEnd := a.JmpPlaceholder()
		a.PatchRel32(notNaN, a.Len())
		e.emitUcomisImm(x, floatBits(math.Ldexp(1, n-1), f64src), f64src)
		below := a.JccPlaceholder(condB)
		if dstWide {
			a.MovImm64(d, 0x7FFFFFFFFFFFFFFF)
		} else {
			a.MovImm32(d, 0x7FFFFFFF)
		}
		a.PatchRel32(below, a.Len())
		a.PatchRel32(toEnd, a.Len())
	} else if !dstWide {
		a.Cvttf2si(d, x, f64src, true)
		e.loadImmFP(1, 0, f64src)
		e.emitUcomis(x, 1, f64src)
		pos := a.JccPlaceholder(condA)
		a.XorSelf32(d)
		toEnd := a.JmpPlaceholder()
		a.PatchRel32(pos, a.Len())
		e.emitUcomisImm(x, floatBits(math.Ldexp(1, 32), f64src), f64src)
		below := a.JccPlaceholder(condB)
		a.MovImm32(d, -1)
		a.PatchRel32(below, a.Len())
		a.PatchRel32(toEnd, a.Len())
	} else {
		// Copy x to XMM0 so FSub does not clobber a live allocated XMM register.
		if x != 0 {
			e.emitFMov(0, x, f64src)
			x = 0
		}
		e.loadImmFP(1, 0, f64src)
		e.emitUcomis(x, 1, f64src)
		pos := a.JccPlaceholder(condA)
		a.XorSelf32(d)
		end0 := a.JmpPlaceholder()
		a.PatchRel32(pos, a.Len())
		e.emitUcomisImm(x, floatBits(math.Ldexp(1, 64), f64src), f64src)
		inRange := a.JccPlaceholder(condB)
		a.MovImm64(d, 0xFFFFFFFFFFFFFFFF)
		endMax := a.JmpPlaceholder()
		a.PatchRel32(inRange, a.Len())
		e.loadImmFP(1, floatBits2p63(f64src), f64src)
		e.emitUcomis(x, 1, f64src)
		simple := a.JccPlaceholder(condB)
		a.FSub(x, 1, f64src)
		a.Cvttf2si(d, x, f64src, true)
		a.MovImm64(RDX, 0x8000000000000000)
		a.Add64(d, RDX)
		biasEnd := a.JmpPlaceholder()
		a.PatchRel32(simple, a.Len())
		a.Cvttf2si(d, x, f64src, true)
		a.PatchRel32(biasEnd, a.Len())
		a.PatchRel32(endMax, a.Len())
		a.PatchRel32(end0, a.Len())
	}
	e.commitGP(nd, d)
}

func (e *irEmitter) emitMulDivCheck(nd *irNode) {
	a := e.f.a
	w := nd.op == irI64MulDivCheck
	inv := nd.sub&1 != 0
	nonZero := nd.sub&2 != 0

	rA := e.loadGP(nd.arg0, RAX)
	if rA != RAX {
		e.raxVal = railIRNoVal
		if w {
			a.MovReg64(RAX, rA)
		} else {
			a.MovRegReg32(RAX, rA)
		}
	}
	if !nonZero {
		a.TestSelf(RAX, w)
		e.f.trapIf(condE, trapDivZero)
	}
	rB := e.ir.nodes[nd.arg1].physReg
	if rB == regNone {
		rB = e.loadGP(nd.arg1, RDX)
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	a.IMulHigh(rB, w)

	d := e.destGP(nd, RAX)
	noOvf := a.JccPlaceholder(condNO)
	// Cold overflow path: RAX holds p = a*b; trap iff a == -1 && p == INT_MIN.
	aReg := e.ir.nodes[nd.arg0].physReg
	if aReg == regNone {
		aReg = e.loadGP(nd.arg0, RDX)
	}
	a.AluRI(7, aReg, -1, w)
	notM1 := a.JccPlaceholder(condNE)
	if w {
		a.MovImm64(RDX, 0x8000_0000_0000_0000)
		a.Cmp64(RAX, RDX)
	} else {
		a.AluRI(7, RAX, -0x8000_0000, false)
	}
	e.f.trapIf(condE, trapDivOverflow)
	a.PatchRel32(notM1, a.Len())
	if inv {
		a.MovImm32(d, 1)
	} else {
		a.XorSelf32(d)
	}
	done := a.JmpPlaceholder()
	a.PatchRel32(noOvf, a.Len())
	if inv {
		a.XorSelf32(d)
	} else {
		a.MovImm32(d, 1)
	}
	a.PatchRel32(done, a.Len())
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.commitGP(nd, d)
}

func (e *irEmitter) emitDivRem(nid uint16, nd *irNode) {
	a := e.f.a
	w := nd.typ == mtI64
	signed := nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI64DivS || nd.op == irI64RemS
	wantRem := nd.op == irI32RemS || nd.op == irI32RemU || nd.op == irI64RemS || nd.op == irI64RemU

	// Reuse remainder/quotient left in RDX/RAX by a preceding companion DIV/IDIV in the same block.
	if wantRem && e.rdxVal == nid {
		d := e.destGP(nd, RDX)
		if d != RDX {
			if w {
				a.MovReg64(d, RDX)
			} else {
				a.MovRegReg32(d, RDX)
			}
		}
		e.commitGP(nd, d)
		return
	}
	if !wantRem && e.raxVal == nid {
		d := e.destGP(nd, RAX)
		if d != RAX {
			if w {
				a.MovReg64(d, RAX)
			} else {
				a.MovRegReg32(d, RAX)
			}
		}
		e.commitGP(nd, d)
		return
	}

	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal

	// Strength-reduce constant division/remainder via 2-operand 64-bit IMUL (zero MUL, zero RCX!).
	if bNd := &e.ir.nodes[nd.arg1]; bNd.op == irConstI32 && !w {
		if !signed && uint32(bNd.imm64) >= 2 {
			c32 := uint32(bNd.imm64)
			r0 := e.loadGP(nd.arg0, RDX)
			d := e.destGP(nd, RAX)
			if c32&(c32-1) == 0 {
				if wantRem {
					if d != r0 {
						a.MovRegReg32(d, r0)
					}
					a.AluRI(4, d, int32(c32-1), false)
				} else {
					if d != r0 {
						a.MovRegReg32(d, r0)
					}
					a.ShiftImm(5, d, byte(bits.TrailingZeros32(c32)), false)
				}
				e.commitGP(nd, d)
				return
			}
			mag, sh, addN := railcore.MagicU(uint64(c32), 32)
			a.MovRegReg32(RAX, r0) // zero-extend r0 into 64-bit RAX
			if !addN && 32+sh < 64 {
				m32 := uint32(mag)
				shTot := byte(32 + sh)
				if m32 > 0x7FFF_FFFF && (m32&1) == 0 {
					m32 >>= 1
					shTot--
				}
				if m32 <= 0x7FFF_FFFF {
					if !wantRem && d != RAX {
						a.ImulRRI(d, RAX, int32(m32), true)
						a.ShiftImm(5, d, shTot, true)
						e.commitGP(nd, d)
						return
					}
					a.ImulRRI(RAX, RAX, int32(m32), true)
					a.ShiftImm(5, RAX, shTot, true)
				} else {
					if !wantRem && d != RAX && d != r0 {
						a.MovImm32(d, int32(m32))
						a.IMul(d, RAX, true)
						a.ShiftImm(5, d, shTot, true)
						e.commitGP(nd, d)
						return
					}
					if r0 != RDX {
						e.rdxVal = railIRNoVal
						a.MovImm32(RDX, int32(m32))
						a.IMul(RAX, RDX, true)
						a.ShiftImm(5, RAX, shTot, true)
					} else {
						e.rdxVal = railIRNoVal
						a.MovImm32(RDX, int32(m32))
						a.IMul(RAX, RDX, true)
						a.ShiftImm(5, RAX, shTot, true)
						if wantRem {
							r0 = e.loadGP(nd.arg0, RDX)
						}
					}
				}
			} else {
				// addN path: t = (uint64(r0) * uint64(mag)) >> 32; q = (((r0 - t) >> 1) + t) >> sh.
				m32 := uint32(mag)
				if r0 != RDX {
					e.rdxVal = railIRNoVal
					a.MovImm32(RDX, int32(m32))
					a.IMul(RAX, RDX, true)
					a.ShiftImm(5, RAX, 32, true) // RAX = t
					a.MovRegReg32(RDX, r0)
					a.AluRR(0x29, RDX, RAX, false) // RDX = r0 - t
					a.ShiftImm(5, RDX, 1, false)   // RDX = (r0 - t) >> 1
					a.AluRR(0x01, RAX, RDX, false) // RAX = ((r0 - t) >> 1) + t
					if sh > 0 {
						a.ShiftImm(5, RAX, byte(sh), false)
					}
				} else {
					e.rdxVal = railIRNoVal
					a.MovImm32(RDX, int32(m32))
					a.IMul(RAX, RDX, true)
					a.ShiftImm(5, RAX, 32, true) // RAX = t
					r0 = e.loadGP(nd.arg0, RDX)
					e.rdxVal = railIRNoVal
					a.AluRR(0x29, RDX, RAX, false) // RDX = r0 - t
					a.ShiftImm(5, RDX, 1, false)
					a.AluRR(0x01, RAX, RDX, false)
					if sh > 0 {
						a.ShiftImm(5, RAX, byte(sh), false)
					}
					if wantRem {
						r0 = e.loadGP(nd.arg0, RDX)
					}
				}
			}
			if wantRem {
				a.ImulRRI(RAX, RAX, int32(c32), false)
				if d == RAX {
					// Need r0 - RAX -> RAX
					a.Neg(RAX, false)
					a.AluRR(0x01, RAX, r0, false)
				} else {
					if d != r0 {
						a.MovRegReg32(d, r0)
					}
					a.AluRR(0x29, d, RAX, false)
				}
			} else if d != RAX {
				a.MovRegReg32(d, RAX)
			}
			e.commitGP(nd, d)
			return
		}
		sc32 := int32(bNd.imm64)
		if signed && sc32 != 0 && sc32 != 1 && sc32 != -1 && sc32 != -0x80000000 {
			r0 := e.loadGP(nd.arg0, RDX)
			neg := sc32 < 0
			ad := uint64(sc32)
			if neg {
				ad = uint64(-int64(sc32))
			}
			if ad&(ad-1) == 0 {
				sh := byte(bits.TrailingZeros64(ad))
				a.MovRegReg32(RAX, r0)
				if sh == 1 {
					a.ShiftImm(5, RAX, 31, false)
				} else {
					a.ShiftImm(7, RAX, 31, false)
					if sh < 32 {
						a.ShiftImm(5, RAX, 32-sh, false)
					}
				}
				a.AluRR(0x01, RAX, r0, false)
				if wantRem {
					a.AluRI(4, RAX, -int32(ad), false) // RAX = (r0 + bias) & -ad == trunc(r0/ad)*ad
					d := e.destGP(nd, RAX)
					if d == RAX {
						a.Neg(RAX, false)
						a.AluRR(0x01, RAX, r0, false)
					} else {
						if d != r0 {
							a.MovRegReg32(d, r0)
						}
						a.AluRR(0x29, d, RAX, false)
					}
					e.commitGP(nd, d)
					return
				}
				a.ShiftImm(7, RAX, sh, false)
			} else {
				magic, shift, addN := railcore.MagicS(ad, 32)
				d := e.destGP(nd, RAX)
				if !wantRem && d != RAX && d != r0 {
					a.Movsxd(d, r0)
					a.ImulRRI(d, d, int32(magic), true)
					if !addN && 32+shift < 64 {
						a.ShiftImm(7, d, byte(32+shift), true)
					} else {
						a.ShiftImm(7, d, 32, true)
						if addN {
							a.AluRR(0x01, d, r0, false)
						}
						if shift > 0 {
							a.ShiftImm(7, d, byte(shift), false)
						}
					}
					a.MovRegReg32(RAX, d)
					a.ShiftImm(5, RAX, 31, false)
					a.AluRR(0x01, d, RAX, false)
					if neg {
						a.Neg(d, false)
					}
					e.commitGP(nd, d)
					return
				}
				a.Movsxd(RAX, r0)
				a.ImulRRI(RAX, RAX, int32(magic), true)
				if !addN && 32+shift < 64 {
					a.ShiftImm(7, RAX, byte(32+shift), true)
				} else {
					a.ShiftImm(7, RAX, 32, true)
					if addN {
						a.AluRR(0x01, RAX, r0, false)
					}
					if shift > 0 {
						a.ShiftImm(7, RAX, byte(shift), false)
					}
				}
				// Add sign bit (q += uint32(q) >> 31) using RDX (never RCX!).
				e.rdxVal = railIRNoVal
				a.MovRegReg32(RDX, RAX)
				a.ShiftImm(5, RDX, 31, false)
				a.AluRR(0x01, RAX, RDX, false)
				if r0 == RDX && wantRem {
					r0 = e.loadGP(nd.arg0, RDX)
				}
			}
			if neg {
				a.Neg(RAX, false)
			}
			d := e.destGP(nd, RAX)
			if wantRem {
				if ad&(ad-1) == 0 {
					sh := byte(bits.TrailingZeros64(ad))
					if neg {
						a.Neg(RAX, false)
					}
					a.ShiftImm(4, RAX, sh, false) // RAX = q_pos << sh (exact, no IMUL, no RCX!)
				} else {
					a.ImulRRI(RAX, RAX, sc32, false) // RAX = q * sc32 (no RCX!)
				}
				if d == RAX {
					a.Neg(RAX, false)
					a.AluRR(0x01, RAX, r0, false)
				} else {
					if d != r0 {
						a.MovRegReg32(d, r0)
					}
					a.AluRR(0x29, d, RAX, false)
				}
			} else if d != RAX {
				a.MovRegReg32(d, RAX)
			}
			e.commitGP(nd, d)
			return
		}
	} else if bNd.op == irConstI64 && w && signed {
		sc64 := int64(bNd.imm64)
		if sc64 >= 2 && (sc64&(sc64-1)) == 0 {
			sh := byte(bits.TrailingZeros64(uint64(sc64)))
			r0 := e.loadGP(nd.arg0, RDX)
			a.MovReg64(RAX, r0)
			a.ShiftImm(7, RAX, 63, true) // sign mask
			if sh < 64 {
				a.ShiftImm(5, RAX, 64-sh, true) // bias = (2^sh - 1) if r0 < 0 else 0
			}
			a.AluRR(0x01, RAX, r0, true) // RAX = r0 + bias
			a.ShiftImm(7, RAX, sh, true) // RAX = q
			d := e.destGP(nd, RAX)
			if wantRem {
				a.ShiftImm(4, RAX, sh, true) // RAX = q << sh
				if d == RAX {
					a.Neg(RAX, true)
					a.AluRR(0x01, RAX, r0, true)
				} else {
					if d != r0 {
						a.MovReg64(d, r0)
					}
					a.AluRR(0x29, d, RAX, true) // d = r0 - (q << sh)
				}
			} else if d != RAX {
				a.MovReg64(d, RAX)
			}
			e.commitGP(nd, d)
			return
		}
	} else if bNd.op == irConstI64 && w && !signed && bNd.imm64 >= 2 {
		if bNd.imm64&(bNd.imm64-1) == 0 {
			r0 := e.loadGP(nd.arg0, RDX)
			d := e.destGP(nd, RAX)
			if wantRem {
				mask := bNd.imm64 - 1
				if mask <= 0x7FFF_FFFF {
					if d != r0 {
						a.MovReg64(d, r0)
					}
					a.AluRI(4, d, int32(mask), true)
				} else {
					a.MovImm64(RAX, mask)
					e.raxVal = railIRNoVal
					if d == RAX {
						a.AluRR(0x21, RAX, r0, true)
					} else {
						if d != r0 {
							a.MovReg64(d, r0)
						}
						a.AluRR(0x21, d, RAX, true)
					}
				}
			} else {
				if d != r0 {
					a.MovReg64(d, r0)
				}
				a.ShiftImm(5, d, byte(bits.TrailingZeros64(bNd.imm64)), true)
			}
			e.commitGP(nd, d)
			return
		}
		magic, shift, add := railcore.MagicU(bNd.imm64, 64)
		if shift < 64 {
			r0 := e.loadGP(nd.arg0, RAX)
			if r0 != RAX {
				a.MovReg64(RAX, r0)
			}
			a.MovImm64(RDX, magic)
			a.Mul(RDX, true) // RDX = umulh(dividend, magic) (no RCX!)
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			if add {
				if r0 == RAX {
					r0 = e.loadGP(nd.arg0, RAX)
				} else {
					a.MovReg64(RAX, r0)
				}
				a.AluRR(0x29, RAX, RDX, true)
				a.ShiftImm(5, RAX, 1, true)
				a.AluRR(0x01, RDX, RAX, true)
			}
			if shift > 0 {
				a.ShiftImm(5, RDX, byte(shift), true)
			}
			d := e.destGP(nd, RAX)
			if wantRem {
				if bNd.imm64 <= 0x7FFF_FFFF {
					a.ImulRRI(RDX, RDX, int32(bNd.imm64), true)
				} else {
					a.MovImm64(RAX, bNd.imm64)
					a.IMul(RDX, RAX, true)
				}
				if r0 == RAX {
					e.raxVal = railIRNoVal
					e.rdxVal = railIRNoVal
					r0 = e.loadGP(nd.arg0, RAX)
				}
				if d != r0 {
					a.MovReg64(d, r0)
				}
				a.AluRR(0x29, d, RDX, true)
			} else if d != RDX {
				a.MovReg64(d, RDX)
			}
			e.commitGP(nd, d)
			return
		}
	}

	r0 := e.loadGP(nd.arg0, RAX)
	if r0 != RAX {
		e.raxVal = railIRNoVal
		if w {
			a.MovReg64(RAX, r0)
		} else {
			a.MovRegReg32(RAX, r0)
		}
	}
	divReg := e.ir.nodes[nd.arg1].physReg
	noDivZero := nd.sub&1 != 0
	noOvf := nd.sub != 0
	divSpillOff := int32(-1)
	pushedRCX := false
	if divReg == regNone {
		dn := &e.ir.nodes[nd.arg1]
		if noDivZero && (!signed || noOvf) && dn.homeSlot >= 0 && !dn.remat && !dn.op.isConst() && e.nodeAltHome(dn).kind == irAltNone {
			// Guard-free div/rem with a stack-spilled divisor: divide directly
			// from the spill slot (IDIV/DIV [RSP+off]) with zero RCX push/pop!
			divSpillOff = e.spillOff(dn.homeSlot)
		} else {
			// arg1 is spilled or constant: load into RDX before touching RSP,
			// then borrow RCX across IDIV/DIV so RCX stays allocatable!
			tmp := e.loadGP(nd.arg1, RDX)
			a.Push(RCX)
			pushedRCX = true
			if w {
				a.MovReg64(RCX, tmp)
			} else {
				a.MovRegReg32(RCX, tmp)
			}
			divReg = RCX
		}
	}
	if !noDivZero {
		// Divide-by-zero trap check.
		a.TestSelf(divReg, w)
		e.f.trapIf(condE, trapDivZero)
	}
	// DIV/IDIV clobbers both RAX and RDX (including any arg0/arg1 cached by loadGP above).
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal

	if signed {
		if noOvf {
			a.Cdq(w)
			if divSpillOff >= 0 {
				a.IdivDisp(RSP, divSpillOff, w)
			} else {
				a.Idiv(divReg, w)
			}
		} else {
			// Check MIN_INT / -1 overflow (for div_s: trap; for rem_s: result is 0).
			a.AluRI(7, divReg, -1, w)
			notNeg1 := a.JccPlaceholder(condNE)
			if !wantRem {
				if w {
					a.MovImm64(RDX, 0x8000_0000_0000_0000)
					a.Cmp64(RAX, RDX)
				} else {
					a.AluRI(7, RAX, -0x8000_0000, false)
				}
				e.f.trapIf(condE, trapDivOverflow)
			} else {
				a.XorSelf32(RDX)
				doneRem := a.JmpPlaceholder()
				a.PatchRel32(notNeg1, a.Len())
				a.Cdq(w)
				a.Idiv(divReg, w)
				a.PatchRel32(doneRem, a.Len())
				if pushedRCX {
					a.Pop(RCX)
				}
				d := e.destGP(nd, RAX)
				if w {
					a.MovReg64(d, RDX)
				} else {
					a.MovRegReg32(d, RDX)
				}
				e.commitGP(nd, d)
				return
			}
			a.PatchRel32(notNeg1, a.Len())
			a.Cdq(w)
			a.Idiv(divReg, w)
		}
	} else {
		a.XorSelf32(RDX)
		if divSpillOff >= 0 {
			a.DivDisp(RSP, divSpillOff, w)
		} else {
			a.Div(divReg, w)
		}
	}
	if pushedRCX {
		a.Pop(RCX)
	}
	d := e.destGP(nd, RAX)
	src := RAX
	if wantRem {
		src = RDX
	}
	if d != src {
		if w {
			a.MovReg64(d, src)
		} else {
			a.MovRegReg32(d, src)
		}
	}
	e.commitGP(nd, d)
	// Cache the companion output (RDX remainder after Div, or RAX quotient after RemU)
	// for a subsequent matching Rem/Div in the same block.
	if !wantRem {
		var compOp irOp
		switch nd.op {
		case irI32DivS:
			compOp = irI32RemS
		case irI32DivU:
			compOp = irI32RemU
		case irI64DivS:
			compOp = irI64RemS
		case irI64DivU:
			compOp = irI64RemU
		}
		if compOp != 0 {
			bn := e.ir.blocks[nd.block].nodes
			seenSelf := false
			for _, cid := range bn {
				if cid == nid {
					seenSelf = true
					continue
				}
				if !seenSelf {
					continue
				}
				cnd := &e.ir.nodes[cid]
				if !cnd.dead && !e.fused[cid] && cnd.op == compOp && cnd.arg0 == nd.arg0 && cnd.arg1 == nd.arg1 {
					e.rdxVal = cid
					break
				}
			}
		}
	} else if !signed && d != RAX {
		var compOp irOp
		if nd.op == irI32RemU {
			compOp = irI32DivU
		} else if nd.op == irI64RemU {
			compOp = irI64DivU
		}
		if compOp != 0 {
			bn := e.ir.blocks[nd.block].nodes
			seenSelf := false
			for _, cid := range bn {
				if cid == nid {
					seenSelf = true
					continue
				}
				if !seenSelf {
					continue
				}
				cnd := &e.ir.nodes[cid]
				if !cnd.dead && !e.fused[cid] && cnd.op == compOp && cnd.arg0 == nd.arg0 && cnd.arg1 == nd.arg1 {
					e.raxVal = cid
					break
				}
			}
		}
	}
}

// emitMemAddr prepares (base, idx, disp, hasIdx) for a linear-memory load/store,
// emitting explicit bounds check when !guardMode.
func (e *irEmitter) emitMemAddr(addrVal uint16, offset uint32, size int) (base Reg, idx Reg, disp int32, hasIdx bool) {
	a := e.f.a
	aNd := &e.ir.nodes[addrVal]
	if !e.f.guardMode {
		if aNd.op == irConstI32 {
			ea := uint64(uint32(aNd.imm64)) + uint64(offset)
			e.raxVal = railIRNoVal
			a.MovImm64(RAX, ea)
		} else {
			rA := e.loadGP(addrVal, RAX)
			e.raxVal = railIRNoVal
			a.MovRegReg32(RAX, rA)
			if offset != 0 {
				if offset <= 0x7FFF_FFFF {
					a.AluRI(0, RAX, int32(offset), true)
				} else {
					e.rdxVal = railIRNoVal
					a.MovImm64(RDX, uint64(offset))
					a.Add64(RAX, RDX)
				}
			}
		}
		e.rdxVal = railIRNoVal
		a.LeaDisp(RDX, RAX, int32(size))
		if e.f.memSizeReg != regNone {
			a.Cmp64(RDX, e.f.memSizeReg)
		} else {
			a.Load64(RCX, RBX, -int32(bdCurBytes))
			a.Cmp64(RDX, RCX)
		}
		e.f.trapIf(condA, trapMemOOB)
		return RBX, RAX, 0, true
	}

	// Guard-page mode: 1-instruction SIB [RBX + R_idx + disp32]!
	if aNd.op == irConstI32 {
		ea := uint64(uint32(aNd.imm64)) + uint64(offset)
		if ea <= 0x7FFF_FFFF {
			return RBX, regNone, int32(ea), false
		}
		e.raxVal = railIRNoVal
		a.MovImm64(RAX, ea)
		return RBX, RAX, 0, true
	}
	rA := e.loadGP(addrVal, RAX)
	// All mtI32 values inside RailIR are guaranteed zero-extended (mtI32 irParams
	// are canonicalized once in the prologue), so rA can be indexed directly.
	if offset <= 0x7FFF_FFFF {
		return RBX, rA, int32(offset), true
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	a.MovRegReg32(RAX, rA)
	a.MovImm64(RDX, uint64(offset))
	a.Add64(RAX, RDX)
	return RBX, RAX, 0, true
}

func (e *irEmitter) emitNodeMemAddr(nd *irNode, size int) (base Reg, idx Reg, disp int32, hasIdx bool) {
	if nd.sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.arg0, RAX)
		return base, regNone, int32(nd.imm32), false
	}
	if nd.sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.arg2, RAX)
		idx = e.loadGP(nd.arg0, RDX)
		return base, idx, int32(nd.imm32), true
	}
	return e.emitMemAddr(nd.arg0, nd.imm32, size)
}

func (e *irEmitter) emitLoad(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	scale := (nd.sub & irMemScaleMask) >> irMemScaleShift
	size := irMemSizeBytes(sub)
	base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 0)
		if hasIdx {
			a.FLoadIdxScaled(d, base, idx, scale, disp, f64)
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
	d := e.destGP(nd, RAX)
	if hasIdx {
		a.LoadIdxScaled(d, base, idx, scale, disp, size, signed, wide)
	} else {
		// Use LoadIdx with a zeroed index or direct base+disp for 32/64-bit loads.
		if !signed && size == 4 {
			a.Load32(d, base, disp)
		} else if !signed && size == 8 {
			a.Load64(d, base, disp)
		} else {
			e.rdxVal = railIRNoVal
			a.XorSelf32(RDX)
			a.LoadIdx(d, base, RDX, disp, size, signed, wide)
		}
	}
	e.commitGP(nd, d)
}

func (e *irEmitter) emitStore(nd *irNode) {
	a := e.f.a
	sub := nd.sub &^ irMemFlagMask
	scale := (nd.sub & irMemScaleMask) >> irMemScaleShift
	size := irMemSizeBytes(sub)
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		// Load FP value BEFORE emitMemAddr because loadImmFP uses RAX as scratch!
		v := e.loadFP(nd.arg1, 0)
		base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
		if hasIdx {
			a.FStoreIdxScaled(base, idx, v, scale, disp, f64)
		} else {
			a.FStoreDisp(base, disp, v, f64)
		}
		return
	}
	base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
	if e.fused[nd.arg1] {
		an := &e.ir.nodes[nd.arg1]
		w := sub == irMemI64
		rhsID := an.arg1
		if e.fused[an.arg1] {
			rhsID = an.arg0
		}
		var digit, mrOp byte
		switch an.op {
		case irI32Add, irI64Add:
			digit, mrOp = 0, 0x01
		case irI32Sub, irI64Sub:
			digit, mrOp = 5, 0x29
		case irI32And, irI64And:
			digit, mrOp = 4, 0x21
		case irI32Or, irI64Or:
			digit, mrOp = 1, 0x09
		default: // irI32Xor, irI64Xor
			digit, mrOp = 6, 0x31
		}
		rNd := &e.ir.nodes[rhsID]
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		if (!w && rNd.op == irConstI32) || (w && rNd.op == irConstI64 && int64(rNd.imm64) >= -0x8000_0000 && int64(rNd.imm64) <= 0x7FFF_FFFF) {
			imm := int32(rNd.imm64)
			if hasIdx {
				a.AluMIIdxScaled(digit, base, idx, scale, disp, imm, w)
			} else {
				a.AluMI(digit, base, disp, imm, w)
			}
			return
		}
		if hasIdx && idx == RDX {
			if base != RAX {
				e.raxVal = railIRNoVal
				v := e.loadGP(rhsID, RAX)
				a.AluMRIdxScaled(mrOp, base, idx, scale, disp, v, w)
			} else if rNd.physReg != regNone {
				a.AluMRIdxScaled(mrOp, base, idx, scale, disp, rNd.physReg, w)
			} else {
				a.Push(RCX)
				if rNd.op.isConst() {
					e.loadImmGP(RCX, rNd.imm64, rNd.typ == mtI64)
				} else if rNd.remat {
					e.rdxGlobalsValid = false
					e.emitRematAddGP(RCX, rNd)
				} else if ah := e.nodeAltHome(rNd); ah.kind != irAltNone {
					e.emitLoadAltFP(RCX, ah, rNd.typ == mtI64)
				} else {
					a.Load64(RCX, RSP, e.spillOff(rNd.homeSlot)+8)
				}
				a.AluMRIdxScaled(mrOp, base, idx, scale, disp, RCX, w)
				a.Pop(RCX)
			}
			return
		}
		v := e.loadGP(rhsID, RDX)
		if hasIdx {
			a.AluMRIdxScaled(mrOp, base, idx, scale, disp, v, w)
		} else {
			a.AluMR(mrOp, base, disp, v, w)
		}
		return
	}
	vNd := &e.ir.nodes[nd.arg1]
	if hasIdx {
		if (vNd.op == irConstI32 && size <= 4) || (vNd.op == irConstI64 && (size < 8 || (int64(vNd.imm64) >= -0x8000_0000 && int64(vNd.imm64) <= 0x7FFF_FFFF))) {
			a.StoreImmIdxScaled(base, idx, scale, disp, int32(vNd.imm64), size)
			return
		}
	} else if size == 4 && vNd.op == irConstI32 {
		a.StoreImm32Mem(base, disp, int32(vNd.imm64))
		return
	}
	// Preserve idx in RAX if emitMemAddr returned RAX; use RDX (or RAX if base!=RAX,
	// else save/restore RCX) as spill scratch so RCX remains allocatable.
	if hasIdx && idx == RDX {
		if base != RAX {
			e.raxVal = railIRNoVal
			v := e.loadGP(nd.arg1, RAX)
			a.StoreIdxScaled(base, idx, v, scale, disp, size)
		} else if vNd.physReg != regNone {
			a.StoreIdxScaled(base, idx, vNd.physReg, scale, disp, size)
		} else {
			a.Push(RCX)
			if vNd.op.isConst() {
				e.loadImmGP(RCX, vNd.imm64, vNd.typ == mtI64)
			} else if vNd.remat {
				e.rdxGlobalsValid = false
				e.emitRematAddGP(RCX, vNd)
			} else if ah := e.nodeAltHome(vNd); ah.kind != irAltNone {
				e.emitLoadAltFP(RCX, ah, vNd.typ == mtI64)
			} else {
				a.Load64(RCX, RSP, e.spillOff(vNd.homeSlot)+8)
			}
			a.StoreIdxScaled(base, idx, RCX, scale, disp, size)
			a.Pop(RCX)
		}
		return
	}
	v := e.loadGP(nd.arg1, RDX)
	if hasIdx {
		a.StoreIdxScaled(base, idx, v, scale, disp, size)
	} else if size == 4 {
		a.Store32(base, disp, v)
	} else if size == 8 {
		a.Store64(base, disp, v)
	} else {
		if base != RAX && v != RAX {
			e.raxVal = railIRNoVal
			a.XorSelf32(RAX)
			a.StoreIdx(base, RAX, v, disp, size)
		} else if base != RDX && v != RDX {
			e.rdxVal = railIRNoVal
			a.XorSelf32(RDX)
			a.StoreIdx(base, RDX, v, disp, size)
		} else {
			a.Push(RCX)
			a.XorSelf32(RCX)
			a.StoreIdx(base, RCX, v, disp, size)
			a.Pop(RCX)
		}
	}
}

func (e *irEmitter) emitCallerSave(saveGP, saveFP regMask) {
	if saveGP == 0 && saveFP == 0 {
		return
	}
	a := e.f.a
	off := e.callSaveBase
	for m := saveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		a.StoreRsp64(off, r)
		off += 8
	}
	for m := saveFP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		a.FStoreDisp(RSP, off, r, true)
		off += 8
	}
}

func (e *irEmitter) emitCallerRestore(saveGP, saveFP regMask) {
	if saveGP == 0 && saveFP == 0 {
		return
	}
	a := e.f.a
	off := e.callSaveBase
	for m := saveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		a.LoadRsp64(r, off)
		off += 8
	}
	for m := saveFP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		a.FLoadDisp(r, RSP, off, true)
		off += 8
	}
}

func (e *irEmitter) emitCall(nid uint16, nd *irNode) {
	var saveGP, saveFP regMask
	if e.ir.callSiteOf != nil {
		if ci, ok := e.ir.callSiteOf[nid]; ok {
			saveGP = e.ir.callSites[ci].saveGP
			saveFP = e.ir.callSites[ci].saveFP
		}
	}
	e.emitCallerSave(saveGP, saveFP)

	calleeFT, _ := e.f.m.LocalFuncType(int(nd.imm32))
	if calleeFT != nil && !sigFitsRegABI(calleeFT) {
		a := e.f.a
		for i := uint16(0); i < nd.arg1; i++ {
			argV := e.ir.extraArgs[nd.arg0+i]
			aNd := &e.ir.nodes[argV]
			off := e.wrapperCallBufOff + int32(8*i)
			if aNd.typ.isFloat() {
				r := e.loadFP(argV, 0)
				a.FStoreDisp(RSP, off, r, true)
			} else {
				r := e.loadGP(argV, RAX)
				a.StoreRsp64(off, r)
			}
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.xmm1Mask = 0
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		e.rdxGlobalsValid = false
		e.f.storeModuleGlobals(RDX)
		a.LeaDisp(RDI, RSP, e.wrapperCallBufOff)
		a.MovReg64(RSI, RBX)
		a.MovReg64(RCX, RDI)
		callOff := a.CallRel32()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(callOff),
			target:   nd.imm32,
			internal: false,
		})
		if e.f.memSizeReg != regNone {
			e.f.loadMemoryCache()
		}
		e.f.deriveModuleGlobals()
		if nd.typ != mtNone && !nd.dead {
			if nd.typ.isFloat() {
				d := e.destFP(nd, 0)
				a.FLoadDisp(d, RSP, e.wrapperCallBufOff, nd.typ == mtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, RAX)
				if nd.typ == mtI64 {
					a.LoadRsp64(d, e.wrapperCallBufOff)
				} else {
					a.LoadRsp32(d, e.wrapperCallBufOff)
				}
				e.commitGP(nd, d)
			}
		}
		e.emitCallerRestore(saveGP, saveFP)
		return
	}

	if e.shrinkWrapCalls {
		e.f.skipFence = false
		e.f.emitStackFenceCheck(RBX, RAX)
		e.f.skipFence = true
	}

	var gpMovesBuf [8]irParMove
	var fpMovesBuf [8]irParMove
	gpMoves := gpMovesBuf[:0]
	fpMoves := fpMovesBuf[:0]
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
	// FP moves first (may use RAX for float consts), then GP moves!
	// For FP parallel moves, XMM0..XMM7 can be targets so use XMM15 if free? No, XMM0..XMM7
	// never overlap with XMM0/XMM1 as sources since XMM0/XMM1 are never allocated!
	// Wait: XMM2..XMM7 CAN be both sources and targets, so use XMM0 as cycleTmp ONLY if XMM0 is
	// not in pending; actually XMM0 is NEVER a source, so any cycle is strictly within XMM2..XMM7,
	// meaning XMM0 is ALWAYS free to break FP cycles!
	e.emitParallelMoves(fpMoves, true, 0)
	// For GP parallel moves, RAX/RCX/RDX are NEVER sources (reserved scratch), so XCHG64 breaks
	// any cycle within R8..R11/RDI cleanly with zero scratch!
	e.emitParallelMoves(gpMoves, false, RAX)

	if e.shrinkWrapCalls {
		e.f.a.SubRsp(8)
	}
	callOff := e.f.a.CallRel32()
	e.f.relocs = append(e.f.relocs, callReloc{
		at:       uint32(callOff),
		target:   nd.imm32,
		internal: true,
	})
	if e.shrinkWrapCalls {
		e.f.a.AddRsp(8)
	}

	if nd.typ != mtNone && !nd.dead {
		if nd.typ.isFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				e.emitFMov(d, 0, nd.typ == mtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			if d != RAX {
				if nd.typ == mtI64 {
					e.f.a.MovReg64(d, RAX)
				} else {
					e.f.a.MovRegReg32(d, RAX)
				}
			}
			e.commitGP(nd, d)
		}
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) emitCallIndirect(nid uint16, nd *irNode) {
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

	// 1. Load table 0 descriptor into RAX and zero-extended 32-bit index into RCX.
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.f.loadTableDescriptor(RAX, 0)
	rIdx := e.loadGP(idxVal, RCX)
	a.MovRegReg32(RCX, rIdx)

	// 2. Table bounds check: idx < tbl.len.
	a.Load32(RDX, RAX, 0)
	a.AluRR(0x39, RCX, RDX, false)
	e.f.trapIf(condAE, trapIndirectOOB)

	// 3. Entry pointer: RAX = tbl + (idx << 5).
	a.ShiftImm(4, RCX, 5, true)
	a.AluRR(0x01, RAX, RCX, true)

	// 4. Null entry check (must precede signature check per Wasm spec).
	a.Load64(RDX, RAX, 8)
	a.TestSelf(RDX, true)
	e.f.trapIf(condE, trapIndirectOOB)

	// 5. Structural signature check (elided when table 0 is uniformly typed with canon).
	th, hasImmTbl := e.f.immutableTable(0)
	skipSig := hasImmTbl && th.typed && th.typeKey == canon
	skipHome := hasImmTbl && th.internalEntries && e.f.m.ImportedFuncCount() == 0
	if !skipSig {
		a.Load64(RCX, RAX, 8+runtime.TableEntrySigKeyOffset)
		a.MovImm64(RDX, canon)
		a.AluRR(0x39, RCX, RDX, true)
		e.f.trapIf(condNE, trapIndirectSig)
	}

	// 6. Validate internal same-instance home tag (elided for immutable local tables).
	if !skipHome {
		a.Load64(RCX, RAX, 24)
		a.MovImm64(RDX, abi.FuncRefInternalHomeTag)
		a.AluRR(0x09, RDX, RBX, true) // RDX = RBX | FuncRefInternalHomeTag
		a.AluRR(0x39, RCX, RDX, true)
		e.f.trapIf(condNE, trapTailUnsupported)
	}

	monoLocal := int(int64(nd.imm64))
	// 7. Stash entry code pointer in frame slot across int+FP argument staging (not needed when devirtualized).
	if monoLocal < 0 {
		if !skipSig || !skipHome {
			a.Load64(RDX, RAX, 8)
		}
		a.StoreRsp64(e.indirectTargetOff, RDX)
	}

	// 8. Stage FP and integer call arguments into fpArgRegs/intArgRegs (RSI is not an arg reg).
	var gpMovesBuf [8]irParMove
	var fpMovesBuf [8]irParMove
	gpMoves := gpMovesBuf[:0]
	fpMoves := fpMovesBuf[:0]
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
	e.emitParallelMoves(fpMoves, true, 0)
	e.emitParallelMoves(gpMoves, false, RAX)

	if monoLocal >= 0 {
		callOff := a.CallRel32()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(callOff),
			target:   uint32(monoLocal),
			internal: true,
		})
	} else {
		a.LoadRsp64(RSI, e.indirectTargetOff)
		a.CallReg(RSI)
	}

	if nd.typ != mtNone && !nd.dead {
		if nd.typ.isFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				e.emitFMov(d, 0, nd.typ == mtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			if d != RAX {
				if nd.typ == mtI64 {
					a.MovReg64(d, RAX)
				} else {
					a.MovRegReg32(d, RAX)
				}
			}
			e.commitGP(nd, d)
		}
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) addColdStub(pred, succ uint16) int {
	idx := len(e.coldStubs)
	e.coldStubs = append(e.coldStubs, irColdEdgeStub{pred: pred, succ: succ, isBack: e.ir.blocks[succ].loopScalarOff >= 0})
	return idx
}

func (e *irEmitter) emitBlockTerminator(ri int, bid uint16) {
	a := e.f.a
	b := &e.ir.blocks[bid]
	nextBid := railIRNoBlock
	if ri+1 < len(e.ir.rpo) {
		nextBid = e.ir.rpo[ri+1]
	}

	emitJmpTo := func(target uint16) {
		tb := &e.ir.blocks[target]
		if tb.codeOff > 0 {
			tgtOff := tb.codeOff
			if tb.loopScalarOff >= 0 {
				tgtOff = tb.loopScalarOff
			}
			rel := tgtOff - (a.Len() + 2)
			if rel >= -128 && rel <= 127 {
				a.B = append(a.B, 0xEB, byte(int8(rel)))
				return
			}
		}
		at := a.JmpPlaceholder()
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: target, stubIdx: -1, selfBack: tb.loopScalarOff >= 0})
	}
	emitJccTo := func(cc Cond, target uint16, stub int) {
		tb := &e.ir.blocks[target]
		if stub < 0 && tb.codeOff > 0 {
			tgtOff := tb.codeOff
			if tb.loopScalarOff >= 0 {
				tgtOff = tb.loopScalarOff
			}
			if a.JccRel8(cc, tgtOff) {
				return
			}
		}
		at := a.JccPlaceholder(cc)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: target, stubIdx: stub, selfBack: tb.loopScalarOff >= 0})
	}

	switch b.term {
	case irTermReturn:
		if b.termCond != railIRNoVal {
			rv := &e.ir.nodes[b.termCond]
			if rv.typ.isFloat() {
				r := e.loadFP(b.termCond, 0)
				if r != 0 {
					e.emitFMov(0, r, rv.typ == mtF64)
				}
			} else {
				r := e.loadGP(b.termCond, RAX)
				if r != RAX {
					if rv.typ == mtI64 {
						a.MovReg64(RAX, r)
					} else {
						a.MovRegReg32(RAX, r)
					}
				}
			}
		}
		if ri+1 < len(e.ir.rpo) {
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, toEpil: true, stubIdx: -1})
		}

	case irTermTrap:
		e.f.trapAlways(trapUnreachable)

	case irTermJump:
		e.emitEdgeMoves(bid, b.succ0)
		if b.succ0 != nextBid {
			emitJmpTo(b.succ0)
		}

	case irTermBranch:
		tMoves := e.hasEdgeMoves(bid, b.succ0)
		fMoves := e.hasEdgeMoves(bid, b.succ1)
		var trueCC Cond
		if b.termOvf {
			trueCC = condO
		} else if e.fused[b.termCond] {
			cn := &e.ir.nodes[b.termCond]
			if (cn.op == irI32And || cn.op == irI32Or) && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && e.fused[cn.arg0] && e.fused[cn.arg1] {
				cc0 := e.emitIntCompareToFlags(cn.arg0)
				if cn.op == irI32And {
					fStub := -1
					if fMoves {
						fStub = e.addColdStub(bid, b.succ1)
					}
					emitJccTo(invertCond(cc0), b.succ1, fStub)
				} else {
					tStub := -1
					if tMoves {
						tStub = e.addColdStub(bid, b.succ0)
					}
					emitJccTo(cc0, b.succ0, tStub)
				}
				trueCC = e.emitIntCompareToFlags(cn.arg1)
			} else {
				trueCC = e.emitIntCompareToFlags(b.termCond)
			}
		} else if e.cmpFlagVal == b.termCond {
			trueCC = e.cmpFlagCC
		} else {
			if e.zfVal != b.termCond || e.zfWidth {
				rc := e.loadGP(b.termCond, RAX)
				a.TestSelf(rc, false)
			}
			trueCC = condNE
		}
		if b.succ1 == nextBid {
			if tMoves && e.ir.blocks[b.succ0].isLoopHdr {
				skip := a.JccPlaceholder(invertCond(trueCC))
				e.emitEdgeMoves(bid, b.succ0)
				emitJmpTo(b.succ0)
				a.PatchRel32(skip, a.Len())
			} else {
				stub := -1
				if tMoves {
					stub = e.addColdStub(bid, b.succ0)
				}
				emitJccTo(trueCC, b.succ0, stub)
			}
			if fMoves {
				e.emitEdgeMoves(bid, b.succ1)
			}
		} else if b.succ0 == nextBid {
			if fMoves && e.ir.blocks[b.succ1].isLoopHdr {
				skip := a.JccPlaceholder(trueCC)
				e.emitEdgeMoves(bid, b.succ1)
				emitJmpTo(b.succ1)
				a.PatchRel32(skip, a.Len())
			} else {
				stub := -1
				if fMoves {
					stub = e.addColdStub(bid, b.succ1)
				}
				emitJccTo(invertCond(trueCC), b.succ1, stub)
			}
			if tMoves {
				e.emitEdgeMoves(bid, b.succ0)
			}
		} else if tMoves && e.ir.blocks[b.succ0].isLoopHdr && !e.ir.blocks[b.succ1].isLoopHdr {
			stub := -1
			if fMoves {
				stub = e.addColdStub(bid, b.succ1)
			}
			emitJccTo(invertCond(trueCC), b.succ1, stub)
			e.emitEdgeMoves(bid, b.succ0)
			emitJmpTo(b.succ0)
		} else {
			stub := -1
			if tMoves {
				stub = e.addColdStub(bid, b.succ0)
			}
			emitJccTo(trueCC, b.succ0, stub)
			e.emitEdgeMoves(bid, b.succ1)
			emitJmpTo(b.succ1)
		}

	case irTermBrTable:
		rIdx := e.loadGP(b.termCond, RAX)
		n := uint32(b.tableCount)
		defStub := -1
		if e.hasEdgeMoves(bid, b.succ0) {
			defStub = e.addColdStub(bid, b.succ0)
		}
		if n == 0 {
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: b.succ0, stubIdx: defStub})
			return
		}
		if n <= 3 {
			for i := uint32(0); i < n; i++ {
				tgt := e.ir.tableTargets[b.tableStart+i]
				stIdx := -1
				if e.hasEdgeMoves(bid, tgt) {
					stIdx = e.addColdStub(bid, tgt)
				}
				a.AluRI(7, rIdx, int32(i), false)
				at := a.JccPlaceholder(condE)
				e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: tgt, stubIdx: stIdx})
			}
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: b.succ0, stubIdx: defStub})
			return
		}
		a.AluRI(7, rIdx, int32(n), false)
		atDef := a.JccPlaceholder(condAE)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: atDef, target: b.succ0, stubIdx: defStub})
		if rIdx != RAX {
			a.MovRegReg32(RAX, rIdx)
		}
		leaPatch := a.LeaRipPlaceholder(RDX)
		// Load signed 32-bit relative offset: RAX = int64(int32([RDX + RAX*4])), RDX += RAX, JMP RDX.
		a.LoadIdxScaled(RAX, RDX, RAX, 2, 0, 4, true, true)
		a.Add64(RDX, RAX)
		a.JmpReg(RDX)
		e.outTables = append(e.outTables, irOutTable{
			leaPatch: leaPatch, bid: bid,
			tableStart: b.tableStart, tableCount: b.tableCount,
		})
	}
}

func (e *irEmitter) emitFunction(hostAdapter bool) (int, error) {
	f := e.f
	a := f.a
	ir := e.ir
	np := len(f.ft.Params)
	rN := len(f.ft.Results)

	// 1. Optional host->internal adapter at offset 0 (register-ABI only).
	var adapterCall int
	if hostAdapter && !e.wrapperABI {
		a.MovReg64(RBX, RSI) // linMem -> RBX
		if f.memSizeReg != regNone {
			f.loadMemoryCache()
		}
		f.deriveModuleGlobals()
		a.Push(RCX) // results ptr (also aligns RSP to 16B before CALL)
		gp, fp := 0, 0
		rdiArgOff := int32(-1)
		for i := 0; i < np; i++ {
			mt := mtOf(f.ft.Params[i])
			if mt.isFloat() {
				a.FLoadDisp(fpArgRegs[fp], RDI, int32(8*i), mt == mtF64)
				fp++
			} else if intArgRegs[gp] == RDI {
				rdiArgOff = int32(8 * i)
				gp++
			} else if mt == mtI32 {
				a.Load32(intArgRegs[gp], RDI, int32(8*i))
				gp++
			} else {
				a.Load64(intArgRegs[gp], RDI, int32(8*i))
				gp++
			}
		}
		if rdiArgOff >= 0 {
			if mtOf(f.ft.Params[rdiArgOff/8]) == mtI32 {
				a.Load32(RDI, RDI, rdiArgOff)
			} else {
				a.Load64(RDI, RDI, rdiArgOff)
			}
		}
		adapterCall = a.CallRel32()
		a.Pop(RCX)
		f.storeModuleGlobals(RDX)
		if rN == 1 {
			mt := mtOf(f.ft.Results[0])
			if mt.isFloat() {
				a.FStoreDisp(RCX, 0, 0, mt == mtF64)
			} else {
				a.Store64(RCX, 0, RAX)
			}
		}
		a.XorSelf32(RAX)
		a.Ret()
	}

	internalOff := a.Len()
	f.makesCalls = len(ir.callSites) > 0
	f.compactFrameHeader = true
	f.calleeSaveGP = ir.usedCSGP
	f.calleeSaveFP = ir.usedCSFP
	if totalCS := ir.usedCSGP.count() + ir.usedCSFP.count(); totalCS > 0 {
		f.calleeSaveBytes = align16(8 * totalCS)
	}
	e.spillBase = int32(f.calleeSaveBytes)
	e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.numSpillGP+ir.numSpillFP+ir.numGapSlots)))
	rawFrame := int(e.callSaveBase) + 8*ir.callSaveSlots
	if e.wrapperABI {
		e.wrapperResPtrOff = int32(rawFrame)
		rawFrame += 8
	}
	hasIndirectCall := false
	maxWrapperCallArgs := 0
	if ir.hasAnyCall {
		for i := range ir.nodes {
			nd := &ir.nodes[i]
			if nd.dead {
				continue
			}
			if nd.op == irCallIndirect {
				hasIndirectCall = true
			} else if nd.op == irCall {
				if cft, ok := f.m.LocalFuncType(int(nd.imm32)); ok && !sigFitsRegABI(cft) {
					need := max(int(nd.arg1), 1)
					if need > maxWrapperCallArgs {
						maxWrapperCallArgs = need
					}
				}
			}
		}
	}
	if hasIndirectCall {
		e.indirectTargetOff = int32(rawFrame)
		rawFrame += 8
	}
	if maxWrapperCallArgs > 0 {
		e.wrapperCallBufOff = int32(rawFrame)
		rawFrame += 8 * maxWrapperCallArgs
	}
	e.simdSaveOff = -1
	if ir.hasAnyLoop && f.guardMode {
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			if b.isLoopHdr && b.term == irTermBranch && (b.succ0 == bid || b.succ1 == bid) {
				e.simdSaveOff = int32(rawFrame)
				rawFrame += 64
				break
			}
		}
	}
	// Shrink-wrap zero-frame acyclic functions whose entry block has no calls:
	// omit RSP alignment and stack fence from the fast-path prologue/epilogue and
	// emit them only around cold direct calls.
	if rawFrame == 0 && f.makesCalls && !e.wrapperABI && !ir.hasAnyLoop && !hasIndirectCall && maxWrapperCallArgs == 0 && len(ir.rpo) > 1 {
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
				case irCallIndirect, irMemGrow, irMemCopy, irMemFill:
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
	// At internal entry RSP % 16 == 8 (return address pushed by CALL).
	// Keep RSP % 16 == 0 at all call sites by making frameSize == 8 mod 16 when non-zero or making calls!
	if rawFrame > 0 || (f.makesCalls && !e.shrinkWrapCalls) || e.wrapperABI {
		e.frameSize = int32(align16(rawFrame) + 8)
	}

	emitStandardEntry := func() {
		if e.frameSize > 0 {
			a.SubRsp(e.frameSize)
		}
		f.emitCalleeSavePrologue()

		if e.wrapperABI {
			a.MovReg64(RBX, RSI) // linMem -> RBX
			a.Store64(RSP, e.wrapperResPtrOff, RCX)
			if f.memSizeReg != regNone {
				f.loadMemoryCache()
			}
			f.deriveModuleGlobals()
			if (!f.makesCalls || e.shrinkWrapCalls) && e.frameSize <= 4096 {
				f.skipFence = true
			}
			f.emitStackFenceCheck(RBX, RAX)
			f.entryTrapEnd = a.Len()
			rdiParamIdx := -1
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
						a.FLoadDisp(nd.physReg, RDI, off, mt == mtF64)
					} else if nd.homeSlot >= 0 {
						a.FLoadDisp(0, RDI, off, mt == mtF64)
						a.FStoreDisp(RSP, e.spillOff(nd.homeSlot), 0, nd.typ == mtF64)
					}
				} else if nd.physReg == RDI {
					rdiParamIdx = i
				} else if nd.physReg != regNone {
					if mt == mtI32 {
						a.Load32(nd.physReg, RDI, off)
					} else {
						a.Load64(nd.physReg, RDI, off)
					}
				} else if nd.homeSlot >= 0 || e.nodeAltHome(nd).kind != irAltNone {
					if mt == mtI32 {
						a.Load32(RAX, RDI, off)
					} else {
						a.Load64(RAX, RDI, off)
					}
					e.curEmitNode = nid
					e.commitGP(nd, RAX)
				}
			}
			if rdiParamIdx >= 0 {
				mt := mtOf(f.ft.Params[rdiParamIdx])
				off := int32(8 * rdiParamIdx)
				if mt == mtI32 {
					a.Load32(RDI, RDI, off)
				} else {
					a.Load64(RDI, RDI, off)
				}
			}
		} else {
			// 3. Move incoming register-ABI parameters into their allocated locations
			// BEFORE emitStackFenceCheck clobbers RAX (which carries intArgRegs[0]!).
			var pGPBuf, pFPBuf [8]irParMove
			pGP, pFP := pGPBuf[:0], pFPBuf[:0]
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
			e.emitParallelMoves(pFP, true, 0)
			e.emitParallelMoves(pGP, false, RAX)
			for i := 0; i < ir.nParams; i++ {
				nd := &ir.nodes[i]
				if !nd.dead && nd.op == irParam && nd.typ == mtI32 && nd.physReg != regNone {
					a.MovRegReg32(nd.physReg, nd.physReg)
				}
			}

			if (!f.makesCalls || e.shrinkWrapCalls) && e.frameSize <= 4096 {
				f.skipFence = true
			}
			f.emitStackFenceCheck(RBX, RAX)
			f.entryTrapEnd = a.Len()
		}
	}

	// 4. Thread empty jump-only blocks.
	resolveEmpty := func(tgt uint16) uint16 {
		for steps := 0; steps < 4; steps++ {
			tb := &ir.blocks[tgt]
			if tb.term != irTermJump || tb.succ0 == tgt || len(tb.phis) != 0 {
				break
			}
			hasLiveNode := false
			for _, nid := range tb.nodes {
				nd := &ir.nodes[nid]
				if !nd.dead && !nd.remat && nd.op != irParam && nd.op != irPhi && nd.op != irNop {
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
			for k := uint32(0); k < b.tableCount; k++ {
				t := ir.tableTargets[b.tableStart+k]
				if len(ir.blocks[t].phis) == 0 {
					ir.tableTargets[b.tableStart+k] = resolveEmpty(t)
				}
			}
		}
	}
	// Thread single-predecessor empty jump blocks even when the target has Phis
	// (e.g. Wasm `(br_if $exit) (br $hdr)` empty latch trampolines), renaming the
	// target's Phi predecessor from the empty block to its unique predecessor so
	// hot loop backedges emit a single conditional jump instead of `jcc +5; jmp hdr`.
	{
		inDeg := make([]int, len(ir.blocks))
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
				for k := uint32(0); k < b.tableCount; k++ {
					inDeg[ir.tableTargets[b.tableStart+k]]++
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
				if !nd.dead && !nd.remat && nd.op != irParam && nd.op != irPhi && nd.op != irNop {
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
	}
	// Compact unreferenced empty blocks out of ir.rpo so fallthrough checks
	// (succ == nextBid) see the actual next emitted block instead of a dead trampoline.
	if len(ir.rpo) > 1 {
		refBlk := make([]bool, len(ir.blocks))
		refBlk[ir.rpo[0]] = true
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			switch b.term {
			case irTermJump:
				if b.succ0 != railIRNoBlock {
					refBlk[b.succ0] = true
				}
			case irTermBranch:
				if b.succ0 != railIRNoBlock {
					refBlk[b.succ0] = true
				}
				if b.succ1 != railIRNoBlock {
					refBlk[b.succ1] = true
				}
			case irTermBrTable:
				if b.succ0 != railIRNoBlock {
					refBlk[b.succ0] = true
				}
				for k := uint32(0); k < b.tableCount; k++ {
					t := ir.tableTargets[b.tableStart+k]
					if t != railIRNoBlock {
						refBlk[t] = true
					}
				}
			}
		}
		wRPO := 0
		for _, bid := range ir.rpo {
			if refBlk[bid] {
				ir.rpo[wRPO] = bid
				wRPO++
			}
		}
		ir.rpo = ir.rpo[:wRPO]
	}

	// 5. Emit prologue (or fast-path shrink-wrapped prefix) and RPO basic blocks.
	e.computeUsesAndFusions()
	// Strip callee-saved registers that were only held by nodes eliminated via
	// post-regalloc fusion (e.g. loads folded into AVX memory operands) or pruned
	// unreachable blocks, then recompute frame offsets before prologue emission.
	if ir.usedCSGP != 0 || ir.usedCSFP != 0 {
		var realCSGP, realCSFP regMask
		markCS := func(nid uint16) {
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || (int(nid) < len(e.fused) && e.fused[nid]) {
				return
			}
			if nd.physReg != regNone {
				if nd.typ.isFloat() {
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
			e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*(ir.numSpillGP+ir.numSpillFP+ir.numGapSlots)))
			rawFrame := int(e.callSaveBase) + 8*ir.callSaveSlots
			if e.wrapperABI {
				e.wrapperResPtrOff = int32(rawFrame)
				rawFrame += 8
			}
			if hasIndirectCall {
				e.indirectTargetOff = int32(rawFrame)
				rawFrame += 8
			}
			if maxWrapperCallArgs > 0 {
				e.wrapperCallBufOff = int32(rawFrame)
				rawFrame += 8 * maxWrapperCallArgs
			}
			if e.simdSaveOff >= 0 {
				e.simdSaveOff = int32(rawFrame)
				rawFrame += 64
			}
			e.frameSize = 0
			if rawFrame > 0 || (f.makesCalls && !e.shrinkWrapCalls) || e.wrapperABI {
				e.frameSize = int32(align16(rawFrame) + 8)
			}
		}
	}
	for i := range ir.blocks {
		ir.blocks[i].loopScalarOff = -1
	}
	emitStandardEntry()
	lastEmittedBid := railIRNoBlock
	for ri, bid := range ir.rpo {
		b := &ir.blocks[bid]
		if b.isLoopHdr {
			a.Align16()
		}
		b.codeOff = a.Len()
		b.loopScalarOff = -1
		if b.isLoopHdr && ir.opFlags&irFlagMem != 0 {
			if scalarOff := e.tryEmitSIMDConstFillPreLoop(bid); scalarOff >= 0 {
				b.loopScalarOff = scalarOff
			} else if scalarOff := e.tryEmitSIMDCopyPreLoop(bid); scalarOff >= 0 {
				b.loopScalarOff = scalarOff
			} else if scalarOff := e.tryEmitSIMDReduceDAGPreLoop(bid); scalarOff >= 0 {
				b.loopScalarOff = scalarOff
			} else if scalarOff := e.tryEmitSIMDMapPreLoop(bid); scalarOff >= 0 {
				b.loopScalarOff = scalarOff
			} else if scalarOff := e.tryEmitSIMDArrayPreLoop(bid); scalarOff >= 0 {
				b.loopScalarOff = scalarOff
			}
		}
		keepXmm1Mask := lastEmittedBid != railIRNoBlock && len(b.preds) == 1 && b.preds[0] == lastEmittedBid &&
			len(b.phis) == 0 && !b.isLoopHdr && b.loopScalarOff < 0
		if keepXmm1Mask {
			pb := &ir.blocks[lastEmittedBid]
			keepXmm1Mask = (pb.term == irTermJump && pb.succ0 == bid) ||
				(pb.term == irTermBranch && (pb.succ0 == bid || pb.succ1 == bid))
		}
		if !keepXmm1Mask {
			e.xmm1Mask = 0
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		e.rdxGlobalsValid = false
		e.skippedSpillGP = railIRNoVal
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			e.curEmitNode = nid
			e.skipSpillStore = false
			// Local virtual-register forwarding: if this spilled GP node has a single use
			// in the entire function and that use is the immediately following live op in
			// this block (consuming it from RAX), skip the dead [RSP+off] spill store!
			if nd.physReg == regNone && nd.homeSlot >= 0 && !nd.typ.isFloat() &&
				int(nid) < len(e.useCount) && e.useCount[nid] == 1 &&
				(int(nid) >= len(e.ir.altHomes) || e.ir.altHomes[nid].kind == irAltNone) {
				nextNid := uint16(railIRNoVal)
				for nj := ni + 1; nj < len(b.nodes); nj++ {
					cand := b.nodes[nj]
					cn := &ir.nodes[cand]
					if cn.dead || cn.remat || e.fused[cand] || cn.op == irParam || cn.op == irPhi || cn.op == irNop {
						continue
					}
					nextNid = cand
					break
				}
				if nextNid != railIRNoVal {
					nx := &ir.nodes[nextNid]
					isNotFused := func(v uint16) bool {
						return v == railIRNoVal || int(v) >= len(e.fused) || !e.fused[v]
					}
					noFused := isNotFused(nx.arg0) && isNotFused(nx.arg1)
					switch nx.op {
					case irI32Add, irI64Add, irI32Mul, irI64Mul,
						irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
						if noFused && (nx.arg0 == nid || nx.arg1 == nid) {
							e.skipSpillStore = true
						}
					case irI32Sub, irI64Sub:
						if noFused && (nx.arg0 == nid || (nx.arg1 == nid && nx.arg0 != railIRNoVal && ir.nodes[nx.arg0].physReg != regNone)) {
							e.skipSpillStore = true
						}
					case irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
						irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
						irI32Bswap:
						if nx.arg0 == nid {
							e.skipSpillStore = true
						}
					case irI32Shl, irI32ShrU, irI32ShrS, irI32Rotl, irI32Rotr,
						irI64Shl, irI64ShrU, irI64ShrS, irI64Rotl, irI64Rotr:
						if nx.arg0 == nid && nx.arg1 != railIRNoVal && ir.nodes[nx.arg1].op.isConst() {
							e.skipSpillStore = true
						}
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
						noFused := (nx.arg0 == railIRNoVal || !e.fused[nx.arg0]) && (nx.arg1 == railIRNoVal || !e.fused[nx.arg1])
						switch nx.op {
						case irF32Add, irF64Add, irF32Sub, irF64Sub, irF64Mul, irF32Div, irF64Div:
							if noFused && (nx.arg0 == nid || nx.arg1 == nid) {
								e.skipSpillStore = true
							}
						case irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt, irF32DemoteF64, irF64PromoteF32:
							if nx.arg0 == nid {
								e.skipSpillStore = true
							}
						}
						break
					}
				}
			}
			e.emitNode(nid)
			e.skipSpillStore = false
			if e.raxVal != e.skippedSpillGP {
				e.skippedSpillGP = railIRNoVal
			}
			switch nd.op {
			case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
				irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32Bswap,
				irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div,
				irF32Sqrt, irF64Sqrt, irF32Abs, irF64Abs, irF32Neg, irF64Neg:
				if nd.physReg == regNone && !nd.typ.isFloat() && e.raxVal != nid {
					e.raxVal = railIRNoVal
				}
				if nd.physReg == regNone && nd.typ.isFloat() && e.xmm0Val != nid {
					e.xmm0Val = railIRNoVal
				}
			case irI32Shl, irI32ShrU, irI32ShrS, irI32Rotl, irI32Rotr,
				irI64Shl, irI64ShrU, irI64ShrS, irI64Rotl, irI64Rotr:
				if nd.arg1 != railIRNoVal && ir.nodes[nd.arg1].op.isConst() {
					if nd.physReg == regNone && e.raxVal != nid {
						e.raxVal = railIRNoVal
					}
				} else {
					if e.raxVal != nid {
						e.raxVal = railIRNoVal
					}
					e.rdxVal = railIRNoVal
				}
			case irI32DivS, irI32DivU, irI64DivS, irI64DivU,
				irI32RemS, irI32RemU, irI64RemS, irI64RemU:
				// Preserve companion quotient/remainder cache set by variable-divisor emitDivRem;
				// clear scratch caches on constant-divisor early returns.
				if nd.arg1 != railIRNoVal && ir.nodes[nd.arg1].op.isConst() {
					if e.raxVal != nid {
						e.raxVal = railIRNoVal
					}
					e.rdxVal = railIRNoVal
				}
			case irI32Eqz, irI64Eqz,
				irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
				irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
				if nd.physReg == regNone && e.raxVal != nid {
					e.raxVal = railIRNoVal
				}
			case irLoad, irStore:
				// emitLoad/emitStore and emitNodeMemAddr maintain raxVal/rdxVal/xmm0Val/xmm1Val
				// precisely; preserve cached spilled base pointers and FP values across memory ops.
				if nd.op == irLoad {
					if nd.physReg == regNone && !nd.typ.isFloat() && e.raxVal != nid {
						e.raxVal = railIRNoVal
					}
					if nd.physReg == regNone && nd.typ.isFloat() && e.xmm0Val != nid {
						e.xmm0Val = railIRNoVal
					}
				}
			default:
				if e.raxVal != nid {
					e.raxVal = railIRNoVal
				}
				e.rdxVal = railIRNoVal
				if e.xmm0Val != nid {
					e.xmm0Val = railIRNoVal
				}
				e.xmm1Val = railIRNoVal
				e.xmm1Mask = 0
			}
		}
		e.emitBlockTerminator(ri, bid)
		lastEmittedBid = bid
	}

	// 6. Shared epilogue.
	epilogueOff := a.Len()
	if e.wrapperABI {
		if rN == 1 {
			a.Load64(RCX, RSP, e.wrapperResPtrOff)
			mt := mtOf(f.ft.Results[0])
			if mt.isFloat() {
				a.FStoreDisp(RCX, 0, 0, mt == mtF64)
			} else {
				a.Store64(RCX, 0, RAX)
			}
		}
		f.storeModuleGlobals(RDX)
		a.XorSelf32(RAX)
	}
	f.emitCalleeRestoreEpilogue()
	if e.frameSize > 0 {
		a.AddRsp(e.frameSize)
	}
	a.Ret()

	// 7a. Out-of-line br_table jump tables (keeps hot loop code pure in L1i/OpCache).
	for _, ot := range e.outTables {
		for a.Len()&3 != 0 {
			a.B = append(a.B, 0xCC)
		}
		tableOff := a.Len()
		a.PatchRel32(ot.leaPatch, tableOff)
		for i := uint32(0); i < ot.tableCount; i++ {
			tgt := e.ir.tableTargets[ot.tableStart+i]
			stub := -1
			if e.hasEdgeMoves(ot.bid, tgt) {
				stub = e.addColdStub(ot.bid, tgt)
			}
			a.B = append(a.B, 0, 0, 0, 0)
			e.tablePatches = append(e.tablePatches, irTablePatch{
				tableOff: tableOff, entryIdx: int(i), target: tgt, stubIdx: stub,
			})
		}
	}

	// 7b. Cold edge stubs.
	for i := range e.coldStubs {
		st := &e.coldStubs[i]
		st.off = a.Len()
		e.emitEdgeMoves(st.pred, st.succ)
		st.branch = a.JmpPlaceholder()
	}

	// 8. Patch all branches and br_table entries.
	for _, bp := range e.branchPatches {
		var tgtOff int
		switch {
		case bp.toEpil:
			tgtOff = epilogueOff
		case bp.stubIdx >= 0:
			tgtOff = e.coldStubs[bp.stubIdx].off
		default:
			if bp.selfBack && ir.blocks[bp.target].loopScalarOff >= 0 {
				tgtOff = ir.blocks[bp.target].loopScalarOff
			} else {
				tgtOff = ir.blocks[bp.target].codeOff
			}
		}
		if tgtOff == bp.at+4 && bp.at >= 1 && a.B[bp.at-1] == 0xE9 {
			// Replace dead fallthrough `jmp +0` with a 5-byte NOP (saves a BTB slot).
			a.B[bp.at-1] = 0x0F
			a.B[bp.at] = 0x1F
			a.B[bp.at+1] = 0x44
			a.B[bp.at+2] = 0x00
			a.B[bp.at+3] = 0x00
		} else {
			a.PatchRel32(bp.at, tgtOff)
		}
	}
	for i := range e.coldStubs {
		st := &e.coldStubs[i]
		tgtOff := ir.blocks[st.succ].codeOff
		if st.isBack && ir.blocks[st.succ].loopScalarOff >= 0 {
			tgtOff = ir.blocks[st.succ].loopScalarOff
		}
		a.PatchRel32(st.branch, tgtOff)
	}
	for _, tp := range e.tablePatches {
		tgtOff := ir.blocks[tp.target].codeOff
		if tp.stubIdx >= 0 {
			tgtOff = e.coldStubs[tp.stubIdx].off
		}
		rel := int32(tgtOff - tp.tableOff)
		a.PatchU32(tp.tableOff+tp.entryIdx*4, uint32(rel))
	}

	// 9. Trap stubs & host adapter patch.
	f.emitTrapStubs()
	f.emitV128ConstPool()
	if hostAdapter && !e.wrapperABI {
		a.PatchRel32(adapterCall, internalOff)
	}
	return internalOff, nil
}

func sigFitsRailIRWrapperABI(ft *wasm.CompType) bool {
	if len(ft.Results) > 1 || len(ft.Params) > 256 {
		return false
	}
	for _, pt := range ft.Params {
		if !isIntValType(pt) && !isFloatValType(pt) {
			return false
		}
	}
	for _, rt := range ft.Results {
		if !isIntValType(rt) && !isFloatValType(rt) {
			return false
		}
	}
	return true
}

// tryCompileRailIR attempts to compile a hot loop function through Switchyard
// Level-2 RailIR SSA on amd64. Returns errRailIRFallback for unsupported features.
func tryCompileRailIR(
	m *wasm.Module,
	funcIdx int,
	body []byte,
	ft *wasm.CompType,
	nLocals int,
	hostAdapter, guardMode, interruptible bool,
	modGlobals []moduleGlobalPin,
	hints *funcHintView,
	gcFrameRoots *shared.GCFrameRootPlan,
	gcStructHelpers, gcArrayHelpers bool,
	customInstructions map[uint32]CustomInstruction,
	inlineTargets inlineTargetTable,
	immutableTables []immutableTableHint,
	sc *scratch,
) ([]byte, []callReloc, int, error) {
	if !railIREnabled || os.Getenv("WAGO_RAILIR_DISABLE") == "1" || profileEnabled || interruptible || len(customInstructions) != 0 {
		return nil, nil, 0, errRailIRFallback
	}
	if sc != nil && sc.policy.CompactNative {
		return nil, nil, 0, errRailIRFallback
	}
	// Very large modules (e.g. 20k+ function AOT binaries) push TinyGo's
	// precise GC into continuous collection cycles when RailIR runs on every
	// function; fall back to the single-pass compiler to keep compile time bounded.
	if goruntime.Compiler == "tinygo" && len(m.Code) >= 8192 {
		return nil, nil, 0, errRailIRFallback
	}
	if gcFrameRoots != nil || gcStructHelpers || gcArrayHelpers || (sc != nil && sc.v6GCABI) {
		return nil, nil, 0, errRailIRFallback
	}
	regABI := sigFitsRegABI(ft) && len(ft.Results) <= 1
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
	if !forceAll {
		hasLoop := hints.flags.has(hintHasLoop)
		if hints.flags.has(hintModuleEH|hintHasTailCall) ||
			len(body) > 98304 || nLocals > railIRMaxLocals {
			return nil, nil, 0, errRailIRFallback
		}
		if !hasLoop {
			hotLeaf := hints.calledInLoop() && sc != nil && len(sc.startGlobalConsts) > 0 && hints.flags.has(hintHasControlFlow)
			if !lazyCompile {
				if !hints.flags.has(hintHasCall) && len(body) < 80 && nLocals <= 10 && !hotLeaf {
					return nil, nil, 0, errRailIRFallback
				}
				if len(m.Code) >= 32 && !hints.flags.has(hintCallsSelf) &&
					((!hints.calledInLoop() && (!hostAdapter || len(body) < 512)) ||
						(!hints.flags.has(hintHasCall) && !hotLeaf && len(body) < 160 && nLocals < 10) ||
						(len(m.Code) >= 256 && ((len(body) < 160 && nLocals < 10 && !hotLeaf) ||
							(!hints.flags.has(hintHasCall) && !hotLeaf && len(body) < 256 && nLocals < 14)))) {
					return nil, nil, 0, errRailIRFallback
				}
			} else if !hints.flags.has(hintHasCall) && len(body) < 48 && nLocals <= 8 && !hotLeaf {
				return nil, nil, 0, errRailIRFallback
			}
		}
	} else if hints.flags.has(hintModuleEH) || len(body) > 98304 || nLocals > railIRMaxLocals {
		return nil, nil, 0, errRailIRFallback
	}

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

	var immTable immutableTableHint
	if len(immutableTables) > 0 {
		immTable = immutableTables[0]
	}
	var calleeClobbers []irCalleeClobber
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
	allowInline := sc == nil || sc.policy.EnabledOption(optInline)
	inHotCaller := hints != nil && (hints.calledInLoop() || (len(body) <= 8192 && ((lazyCompile || len(m.Code) <= 32) && hints.inlineCallSiteCount() > 0 || hints.inlineCallSiteCount() >= 2 && len(body) <= 2048)))
	ir, err := buildRailIR(m, funcIdx, ft, localTypes, body, inlineTargets, allowInline, inHotCaller, calleeClobbers, globalInitOnlyWriter, startGlobalConsts, startReachable, startFuncIdx, immTable, lazyCompile, reuseIR)
	if err != nil {
		return nil, nil, 0, err
	}
	ir.lazyCompile = lazyCompile
	if reuseIR == nil {
		defer releaseIRFunc(ir)
	}

	features := shared.AMD64ModernBaseline | shared.AMD64BMI2
	if sc != nil {
		features = sc.amd64Features
	}
	if !features.Has(shared.AMD64POPCNT) || !features.Has(shared.AMD64SSE41) {
		hasPopcnt := features.Has(shared.AMD64POPCNT)
		hasSSE41 := features.Has(shared.AMD64SSE41)
		for i := range ir.nodes {
			switch ir.nodes[i].op {
			case irI32Popcnt, irI64Popcnt:
				if !hasPopcnt {
					return nil, nil, 0, errRailIRFallback
				}
			case irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest,
				irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest:
				if !hasSSE41 {
					return nil, nil, 0, errRailIRFallback
				}
			}
		}
	}

	ir.computeRPO()
	// Very large control-flow graphs put RailIR's loop transforms and register
	// allocator beyond their bounded admission range. Match ARM64's 2048-block
	// cap and defer giant flat dispatchers to Level 1.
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
	if !forceAll && len(ir.rpo) > rpoCap {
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
			(len(m.Code) >= 32 && len(ir.nodes) > 2048 && len(ir.rpo) > 128) ||
			(ir.hasAnyCall && len(m.Code) >= 32 && (len(ir.rpo) > 96 || len(ir.nodes) > 1536))
	}
	fastTier := isFastTier()
	if sc != nil && len(sc.privateGlobalOwner) > 0 && ir.opFlags&irFlagGlobal != 0 {
		ir.promotePrivateGlobals(funcIdx, sc.privateGlobalOwner, modGlobals)
	}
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
	ir.elimRedundantZeroExt()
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
		if ir.mergeSinglePredBlocks() {
			idomValid = false
			if ir.opFlags&irFlagMem != 0 {
				ir.forwardDominatedLoads()
			}
		}
		if fastTier && !isFastTier() {
			fastTier = false
		}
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
		if ir.opFlags&irFlagDivRem != 0 {
			ir.lowerLoopConstDivRem()
			dceDirty = true
		}
		if dceDirty {
			ir.runDCE()
			dceDirty = false
		}
		ir.runLICM(guardMode, memMinBytes, idomValid, calleeClobbers, true)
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
		promotedDiamond, _ := ir.runLICM(guardMode, memMinBytes, idomValid, calleeClobbers, false)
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
		if guardMode && ir.opFlags&irFlagMem != 0 {
			ir.foldSafeLoadOffsets()
			if ir.opFlags&irFlagShift != 0 {
				ir.foldSafeScaledLoads(memBelow4GiB)
			}
		}
		if ir.opFlags&irFlagMem != 0 && ir.foldSafeAddOffsets(guardMode, memBelow4GiB) {
			ir.runDCE()
		}
		if ir.opFlags&irFlagMem != 0 && ir.opFlags&irFlagShift != 0 && ir.opFlags&irFlagBitwise != 0 && ir.combineAdjacentByteLoads() {
			ir.runDCE()
		}
		ir.sinkColdExitPureNodes()
		if ir.unrollCountedLoops() {
			ir.computeRPO()
			ir.foldUnrolledConstants()
			ir.runLocalCSE()
			ir.runDCE()
			if ir.unrollCountedLoops() {
				ir.computeRPO()
				ir.foldUnrolledConstants()
				ir.runLocalCSE()
				ir.runDCE()
			}
		}
		if ir.unrollSmallInnerLoops(4) {
			ir.runDCE()
		}
		postDirty := false
		if ir.opFlags&irFlagMem != 0 {
			ir.foldKnownBoundOffsets()
			postDirty = true
		}
		if ir.dedupConstants() {
			postDirty = true
		}
		if ir.splitColdTrapOrBranches() {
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
	} else if ir.dedupConstants() {
		ir.runDCE()
	}
	if ir.opFlags&irFlagDivRem != 0 {
		ir.markNonTrappingDivs()
	}

	memSizeReserved := !guardMode && len(m.Memories) > 0
	guardVecCalleeSaveR15 := false
	var excludeGP regMask
	if !guardMode {
		excludeGP = excludeGP.add(R15)
		excludeGP = excludeGP.add(RCX)
	} else {
		// Unlock RCX as a 12th allocatable GP register whenever no op in this
		// function requires RCX as an architectural or scratch register.
		// Also unlock R15 in guardMode leaf functions (saving/restoring R15 if
		// sc.guardVectorCache is active in a multi-function module).
		needsRCX := false
		hasMemGrow := false
		for _, bid := range ir.rpo {
			b := &ir.blocks[bid]
			for _, nid := range b.nodes {
				nd := &ir.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irI32Shl, irI32ShrS, irI32ShrU, irI64Shl, irI64ShrS, irI64ShrU:
					if !features.Has(shared.AMD64BMI2) && (nd.arg1 == railIRNoVal || !ir.nodes[nd.arg1].op.isConst()) {
						needsRCX = true
					}
				case irI32Rotl, irI32Rotr, irI64Rotl, irI64Rotr:
					if nd.arg1 == railIRNoVal || !ir.nodes[nd.arg1].op.isConst() {
						needsRCX = true
					}
				case irMemGrow:
					needsRCX = true
					hasMemGrow = true
				case irMemCopy, irMemFill, irCallIndirect:
					needsRCX = true
				}
			}
		}
		if sc != nil && sc.guardVectorCache && len(m.Memories) > 0 {
			if ir.hasAnyCall || hasMemGrow {
				memSizeReserved = true
				excludeGP = excludeGP.add(R15)
			} else if len(m.Code) > 1 {
				guardVecCalleeSaveR15 = true
			}
		}
		if needsRCX {
			excludeGP = excludeGP.add(RCX)
		}
	}
	for _, mg := range modGlobals {
		excludeGP = excludeGP.add(mg.reg)
	}

	var csGP, csFP regMask
	var csABI bool
	var clobbers []irCalleeClobber
	if sc != nil {
		csGP = sc.calleeSavedGP
		csFP = sc.calleeSavedFP
		csABI = csGP != 0
		clobbers = sc.calleeClobbers
	}
	if guardVecCalleeSaveR15 {
		csGP = csGP.add(R15)
		csABI = true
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
	if err := ir.runRegAlloc(csGP, csFP, excludeGP, clobbers, csABI, features.Has(shared.AMD64SSE41), features.Has(shared.AMD64BMI2), guardMode, fastTier && !(ir.hasAnyLoop && len(m.Code) < 32 && len(ir.rpo) <= 512 && len(ir.nodes) <= 6144)); err != nil {
		return nil, nil, 0, err
	}

	sc.reset()
	sc.asm.CompactAccumulatorImmediates = compactAccumulatorImmediatePolicy(sc.policy)
	sc.asm.Grow(asmCapForBody(len(body)))
	var f *fn
	if sc != nil {
		f = &sc.fnState
	} else {
		f = &fn{}
	}
	*f = fn{
		m:                 m,
		ft:                ft,
		a:                 sc.asm,
		sc:                sc,
		localType:         localTypes,
		guardMode:         guardMode,
		policy:            sc.policy,
		memSizeReg:        R15,
		calleeSavedABI:    csABI,
		calleeSavedGPMask: csGP,
		calleeSavedFPMask: csFP,
		immutableTables:   immutableTables,
		traceFuncIdx:      uint32(m.ImportedFuncCount() + funcIdx),
	}
	if !memSizeReserved {
		f.memSizeReg = regNone
	}
	f.installModuleGlobals(modGlobals)
	emMark := ir.tmpArena.Mark()
	defer ir.tmpArena.Rewind(emMark)
	em := irEmitter{
		f:              f,
		ir:             ir,
		wrapperABI:     !regABI,
		modGlobals:     modGlobals,
		branchPatches:  irArenaCap[irBranchPatch](ir.tmpArena, max(32, len(ir.rpo))),
		tablePatches:   irArenaCap[irTablePatch](ir.tmpArena, max(64, len(ir.tableTargets))),
		coldStubs:      irArenaCap[irColdEdgeStub](ir.tmpArena, 16),
		gpMoves0:       irArenaCap[irParMove](ir.tmpArena, 16),
		fpMoves0:       irArenaCap[irParMove](ir.tmpArena, 16),
		skippedSpillGP: railIRNoVal,
	}
	internalOff, err := em.emitFunction(hostAdapter)
	if err != nil {
		return nil, nil, 0, err
	}
	if sc != nil {
		gp, fp := computeAMD64RailIRClobbers(ir, csGP, csFP, csABI, !memSizeReserved)
		gp = gp.union(em.extraClobberGP)
		fp = fp.union(em.extraClobberFP)
		sc.lastRailIRClobber = irCalleeClobber{gp: gp, fp: fp, valid: true}
	}
	return f.a.B, f.relocs, internalOff, nil
}
