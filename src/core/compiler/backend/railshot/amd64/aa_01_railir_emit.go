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
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"math"
	"math/bits"
	"os"
	goruntime "runtime"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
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
	return t2.MemSizeBytes(sub)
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
	f                 *zT1Fn
	ir                *irFunc
	spillBase         int32
	callSaveBase      int32
	frameSize         int32
	wrapperABI        bool
	shrinkWrapCalls   bool
	inPrefixFast      bool
	prefixBlockMask   []bool
	extraClobberGP    regMask
	extraClobberFP    regMask
	wrapperResPtrOff  int32
	indirectTargetOff int32
	wrapperCallBufOff int32
	coldSaveBase      int32
	simdSaveOff       int32
	simdTmpOff        int32
	modGlobals        []moduleGlobalPin
	branchPatches     []irBranchPatch
	tablePatches      []irTablePatch
	outTables         []irOutTable
	coldStubs         []irColdEdgeStub
	hdrStubs          []irHdrStub
	structAllocStubs  []irStructAllocStub
	arrayAllocStubs   []irArrayAllocStub
	refBarrierStubs   []irRefBarrierStub
	gpMoves0          []irParMove
	fpMoves0          []irParMove
	useCount          []uint16
	fused             []bool
	flagsOnly         []bool
	curEmitNode       uint16
	curEmitBlk        *irBlock
	curEmitIdx        int
	checked64         [8]struct {
		addr   uint16
		maxEnd uint64
	}
	checked64Len    uint8
	mem64MinBytes   uint64
	zfVal           uint16 // SSA node whose value currently defines ZF in EFLAGS (or railIRNoVal)
	zfWidth         bool   // false=32-bit, true=64-bit
	zfSignValid     bool   // true if OF=0 & SF=sign(zfVal) (from TEST/AND/OR/XOR)
	cmpFlagVal      uint16 // SSA compare/cond node whose result currently lives in EFLAGS (or railIRNoVal)
	cmpFlagCC       Cond   // condition code for cmpFlagVal
	rdxGlobalsValid bool   // RDX currently holds [RBX - offGlobalsPtr]
	raxVal          uint16
	rdxVal          uint16
	xmm0Val         uint16
	xmm1Val         uint16
	xmm1Mask        uint64 // cached f32/f64 abs/neg bitmask currently in XMM1 (0 = unknown)
	skipSpillStore  bool
	skippedSpillGP  uint16 // SSA node whose [RSP+homeSlot] spill store was skipped (lives only in RAX)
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
	if e.ir.HasV128 && slot >= int16(e.ir.NumSpillGP) {
		return e.spillBase + int32(e.ir.NumSpillGP)*8 + int32(slot-int16(e.ir.NumSpillGP))*16
	}
	return e.spillBase + int32(slot)*8
}

func (e *irEmitter) nodeAltHome(nd *irNode) irAltHome {
	if len(e.ir.AltHomes) == 0 || len(e.ir.Nodes) == 0 {
		return irAltHome{}
	}
	base := uintptr(unsafe.Pointer(&e.ir.Nodes[0]))
	ptr := uintptr(unsafe.Pointer(nd))
	if ptr < base {
		return irAltHome{}
	}
	idx := (ptr - base) / unsafe.Sizeof(irNode{})
	if idx >= uintptr(len(e.ir.AltHomes)) {
		return irAltHome{}
	}
	return e.ir.AltHomes[idx]
}

func (e *irEmitter) emitLoadAltFP(dst Reg, ah irAltHome, is64 bool) {
	a := e.f.a
	switch ah.Kind {
	case irAltHi32:
		a.Rorx(dst, Reg(ah.Reg), 32, true)
		a.MovRegReg32(dst, dst)
	case irAltFPScalar:
		a.MovXmmToGpr(dst, Reg(ah.Reg), is64)
	case irAltFPLane32:
		a.Pextrd(dst, Reg(ah.Reg), ah.Lane)
	case irAltFPLane64:
		a.Pextrq(dst, Reg(ah.Reg), ah.Lane)
	}
}

func (e *irEmitter) emitStoreAltFP(ah irAltHome, src Reg, is64 bool) {
	a := e.f.a
	switch ah.Kind {
	case irAltHi32:
		e.rdxVal = railIRNoVal
		if src != RDX {
			a.MovRegReg32(RDX, src)
		}
		a.ShiftImm(4, RDX, 32, true)            // SHL RDX, 32
		a.MovRegReg32(Reg(ah.Reg), Reg(ah.Reg)) // zero old upper 32 bits, preserving low 32 bits
		a.AluRR(0x09, Reg(ah.Reg), RDX, true)   // OR ah.reg, RDX
	case irAltFPScalar:
		a.MovGprToXmm(Reg(ah.Reg), src, is64)
	case irAltFPLane32:
		a.Pinsrd(Reg(ah.Reg), src, ah.Lane)
	case irAltFPLane64:
		a.Pinsrq(Reg(ah.Reg), src, ah.Lane)
	}
}

func (e *irEmitter) valLoc(v uint16) irMoveLoc {
	nd := &e.ir.Nodes[v]
	if (nd.Op.IsConst() || (nd.Op == irConstV128 && nd.Remat)) && nd.PhysReg == t2.RegNone {
		imm := nd.Imm64
		if nd.Op == irConstV128 {
			imm = uint64(nd.Imm32)
		}
		return irMoveLoc{kind: irLocConst, imm64: imm, typ: machineType(nd.Typ)}
	}
	if nd.PhysReg != t2.RegNone {
		return irMoveLoc{kind: irLocReg, reg: Reg(nd.PhysReg), typ: machineType(nd.Typ)}
	}
	if int(v) < len(e.ir.AltHomes) && e.ir.AltHomes[v].Kind != irAltNone {
		return irMoveLoc{kind: irLocAltFP, alt: e.ir.AltHomes[v], typ: machineType(nd.Typ)}
	}
	return irMoveLoc{kind: irLocSlot, slot: nd.HomeSlot, typ: machineType(nd.Typ)}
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
	if reg, ok := e.modGlobalRegOf(nd.Imm32); ok {
		if dst != reg {
			if nd.Typ == t2.MtI64 {
				a.MovReg64(dst, reg)
			} else {
				a.MovRegReg32(dst, reg)
			}
		}
		return
	}
	if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
		if e.rdxGlobalsValid && dst != RDX {
			if nd.Typ == t2.MtI64 {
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
		if nd.Typ == t2.MtI64 {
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
	a.Load64(dst, dst, int32(nd.Imm32)*8)
	if nd.Typ == t2.MtI64 {
		a.Load64(dst, dst, 0)
	} else {
		a.Load32(dst, dst, 0)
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
			e.f.a.Load64(dst, RBX, ea)
		} else {
			e.f.a.Load32(dst, RBX, ea)
		}
		return
	}
	baseReg := e.ir.Nodes[nd.Arg0].PhysReg
	imm := e.ir.Nodes[nd.Arg1].Imm64
	is64 := nd.Op == irI64Add || nd.Op == irI64Sub
	var delta int32
	if is64 {
		d64 := int64(imm)
		if nd.Op == irI64Sub {
			d64 = -d64
		}
		delta = int32(d64)
	} else {
		delta = int32(imm)
		if nd.Op == irI32Sub {
			delta = -delta
		}
	}
	e.f.a.LeaDispW(dst, Reg(baseReg), delta, is64)
}

func (e *irEmitter) loadGP(v uint16, scratch Reg) Reg {
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	if nd.Op.IsConst() || (nd.Op == irConstV128 && nd.Remat) {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		e.loadImmGP(scratch, nd.Imm64, nd.Typ == t2.MtI64)
		return scratch
	}
	if nd.Remat {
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
	if int(v) < len(e.ir.AltHomes) && e.ir.AltHomes[v].Kind != irAltNone {
		e.emitLoadAltFP(scratch, e.ir.AltHomes[v], nd.Typ == t2.MtI64)
	} else if nd.Typ == t2.MtI64 {
		e.f.a.LoadRsp64(scratch, e.spillOff(nd.HomeSlot))
	} else {
		e.f.a.LoadRsp32(scratch, e.spillOff(nd.HomeSlot))
	}
	if scratch == RAX {
		e.raxVal = v
	} else if scratch == RDX {
		e.rdxVal = v
	}
	return scratch
}

func (e *irEmitter) loadGPNoFlags(v uint16, scratch Reg) Reg {
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	if nd.Op.IsConst() || (nd.Op == irConstV128 && nd.Remat) {
		if scratch == RAX {
			e.raxVal = railIRNoVal
		} else if scratch == RDX {
			e.rdxVal = railIRNoVal
		}
		if nd.Typ == t2.MtI64 && nd.Imm64 > 0x7FFF_FFFF {
			e.f.a.MovImm64(scratch, nd.Imm64)
		} else {
			e.f.a.MovImm32(scratch, int32(uint32(nd.Imm64)))
		}
		return scratch
	}
	if nd.Remat {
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
	if int(v) < len(e.ir.AltHomes) && e.ir.AltHomes[v].Kind != irAltNone {
		e.emitLoadAltFP(scratch, e.ir.AltHomes[v], nd.Typ == t2.MtI64)
	} else if nd.Typ == t2.MtI64 {
		e.f.a.LoadRsp64(scratch, e.spillOff(nd.HomeSlot))
	} else {
		e.f.a.LoadRsp32(scratch, e.spillOff(nd.HomeSlot))
	}
	if scratch == RAX {
		e.raxVal = v
	} else if scratch == RDX {
		e.rdxVal = v
	}
	return scratch
}

func (e *irEmitter) loadFP(v uint16, scratch Reg) Reg {
	nd := &e.ir.Nodes[v]
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	if nd.Op.IsConst() || (nd.Op == irConstV128 && nd.Remat) {
		if scratch == 0 {
			e.xmm0Val = railIRNoVal
		} else if scratch == 1 {
			e.xmm1Val = railIRNoVal
			e.xmm1Mask = 0
		}
		if nd.Op == irConstV128 {
			c := e.ir.V128Consts[nd.Imm32]
			coldEmitV128BitsHook(e, scratch, c[0], c[1])
		} else {
			e.loadImmFP(scratch, nd.Imm64, nd.Typ == t2.MtF64)
		}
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
	if nd.Typ == t2.MtV128 {
		e.emitV128LoadDisp(scratch, RSP, e.spillOff(nd.HomeSlot))
	} else {
		e.f.a.FLoadDisp(scratch, RSP, e.spillOff(nd.HomeSlot), nd.Typ == t2.MtF64)
	}
	if scratch == 0 {
		e.xmm0Val = v
	} else if scratch == 1 {
		e.xmm1Val = v
		e.xmm1Mask = 0
	}
	return scratch
}

func (e *irEmitter) emitV128LoadDisp(dst, base Reg, disp int32) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VMovdquLoadDisp(dst, base, disp)
	} else {
		e.f.a.MovdquLoadDisp(dst, base, disp)
	}
}

func (e *irEmitter) emitV128StoreDisp(base Reg, disp int32, src Reg) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VMovdquStoreDisp(base, disp, src)
	} else {
		e.f.a.MovdquStoreDisp(base, disp, src)
	}
}

func (e *irEmitter) destGP(nd *irNode, scratch Reg) Reg {
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	return scratch
}

func (e *irEmitter) commitGP(nd *irNode, r Reg) {
	if nd.PhysReg == t2.RegNone {
		if ah := e.nodeAltHome(nd); ah.Kind != irAltNone {
			e.emitStoreAltFP(ah, r, nd.Typ == t2.MtI64)
			if r == RAX {
				e.raxVal = e.curEmitNode
			}
			return
		}
		if nd.HomeSlot >= 0 {
			if e.skipSpillStore && r == RAX {
				e.raxVal = e.curEmitNode
				e.skippedSpillGP = e.curEmitNode
				return
			}
			e.f.a.StoreRsp64(e.spillOff(nd.HomeSlot), r)
			if r == RAX {
				e.raxVal = e.curEmitNode
				e.skippedSpillGP = railIRNoVal
			}
		}
	}
}

func (e *irEmitter) destFP(nd *irNode, scratch Reg) Reg {
	if nd.PhysReg != t2.RegNone {
		return Reg(nd.PhysReg)
	}
	return scratch
}

func (e *irEmitter) commitFP(nd *irNode, r Reg) {
	if nd.PhysReg == t2.RegNone && nd.HomeSlot >= 0 {
		if e.skipSpillStore && r == 0 {
			e.xmm0Val = e.curEmitNode
			return
		}
		if nd.Typ == t2.MtV128 {
			e.emitV128StoreDisp(RSP, e.spillOff(nd.HomeSlot), r)
		} else {
			e.f.a.FStoreDisp(RSP, e.spillOff(nd.HomeSlot), r, nd.Typ == t2.MtF64)
		}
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
			if dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64) {
				a.MovReg64(dst.reg, src.reg)
			} else {
				a.MovRegReg32(dst.reg, src.reg)
			}
		case dst.kind == irLocReg && src.kind == irLocSlot:
			if dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64) {
				a.LoadRsp64(dst.reg, e.spillOff(src.slot))
			} else {
				a.LoadRsp32(dst.reg, e.spillOff(src.slot))
			}
		case dst.kind == irLocReg && src.kind == irLocConst:
			e.loadImmGP(dst.reg, src.imm64, src.typ == machineType(t2.MtI64))
		case dst.kind == irLocSlot && src.kind == irLocReg:
			a.StoreRsp64(e.spillOff(dst.slot), src.reg)
		case dst.kind == irLocSlot && src.kind == irLocSlot:
			// Use RDX (not RAX!) so we never clobber emitParallelMoves's tmpReg (RAX)!
			a.LoadRsp64(RDX, e.spillOff(src.slot))
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocSlot && src.kind == irLocConst:
			e.loadImmGP(RDX, src.imm64, src.typ == machineType(t2.MtI64))
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocReg && src.kind == irLocAltFP:
			e.emitLoadAltFP(dst.reg, src.alt, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
		case dst.kind == irLocAltFP && src.kind == irLocReg:
			e.emitStoreAltFP(dst.alt, src.reg, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
		case dst.kind == irLocAltFP && src.kind == irLocConst:
			e.loadImmGP(RDX, src.imm64, src.typ == machineType(t2.MtI64))
			e.emitStoreAltFP(dst.alt, RDX, src.typ == machineType(t2.MtI64))
		case dst.kind == irLocAltFP && src.kind == irLocSlot:
			a.LoadRsp64(RDX, e.spillOff(src.slot))
			e.emitStoreAltFP(dst.alt, RDX, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
		case dst.kind == irLocSlot && src.kind == irLocAltFP:
			e.emitLoadAltFP(RDX, src.alt, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
			a.StoreRsp64(e.spillOff(dst.slot), RDX)
		case dst.kind == irLocAltFP && src.kind == irLocAltFP:
			e.emitLoadAltFP(RDX, src.alt, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
			e.emitStoreAltFP(dst.alt, RDX, dst.typ == machineType(t2.MtI64) || src.typ == machineType(t2.MtI64))
		}
		return
	}
	isV128 := dst.typ == machineType(t2.MtV128) || src.typ == machineType(t2.MtV128)
	switch {
	case dst.kind == irLocReg && src.kind == irLocReg:
		if isV128 || e.ir.HasV128 {
			e.f.mov128(dst.reg, src.reg)
		} else {
			e.emitFMov(dst.reg, src.reg, true)
		}
	case dst.kind == irLocReg && src.kind == irLocSlot:
		if isV128 {
			e.emitV128LoadDisp(dst.reg, RSP, e.spillOff(src.slot))
		} else {
			a.FLoadDisp(dst.reg, RSP, e.spillOff(src.slot), src.typ == machineType(t2.MtF64))
		}
	case dst.kind == irLocReg && src.kind == irLocConst:
		if isV128 {
			c := e.ir.V128Consts[uint32(src.imm64)]
			coldEmitV128BitsHook(e, dst.reg, c[0], c[1])
		} else {
			e.loadImmFP(dst.reg, src.imm64, src.typ == machineType(t2.MtF64))
		}
	case dst.kind == irLocSlot && src.kind == irLocReg:
		if isV128 {
			e.emitV128StoreDisp(RSP, e.spillOff(dst.slot), src.reg)
		} else {
			a.FStoreDisp(RSP, e.spillOff(dst.slot), src.reg, dst.typ == machineType(t2.MtF64))
		}
	case dst.kind == irLocSlot && src.kind == irLocSlot:
		// Use XMM1 (not XMM0!) so we never clobber emitParallelMoves's tmpReg (XMM0)!
		if isV128 {
			e.emitV128LoadDisp(1, RSP, e.spillOff(src.slot))
			e.emitV128StoreDisp(RSP, e.spillOff(dst.slot), 1)
		} else {
			f64 := src.typ == machineType(t2.MtF64) || dst.typ == machineType(t2.MtF64)
			a.FLoadDisp(1, RSP, e.spillOff(src.slot), f64)
			a.FStoreDisp(RSP, e.spillOff(dst.slot), 1, f64)
		}
	case dst.kind == irLocSlot && src.kind == irLocConst:
		if isV128 {
			c := e.ir.V128Consts[uint32(src.imm64)]
			coldEmitV128BitsHook(e, 1, c[0], c[1])
			e.emitV128StoreDisp(RSP, e.spillOff(dst.slot), 1)
		} else {
			e.loadImmFP(1, src.imm64, src.typ == machineType(t2.MtF64))
			a.FStoreDisp(RSP, e.spillOff(dst.slot), 1, dst.typ == machineType(t2.MtF64))
		}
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
			if !m.dst.equal(m.src) && m.dst.kind == irLocAltFP && m.dst.alt.Kind == irAltHi32 {
				hi32DstMask = hi32DstMask.add(Reg(m.dst.alt.Reg))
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
					(!isFloat && pending[i].dst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 && pending[i].dst.reg == Reg(pending[j].src.alt.Reg)) ||
					(!isFloat && pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.Kind == irAltHi32 && pending[j].src.kind == irLocReg && Reg(pending[i].dst.alt.Reg) == pending[j].src.reg) ||
					(!isFloat && pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.Kind == irAltHi32 && pending[j].dst.kind == irLocReg && Reg(pending[i].dst.alt.Reg) == pending[j].dst.reg) {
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
				if pending[k].dst.kind == irLocAltFP && pending[k].dst.alt.Kind == irAltHi32 && Reg(pending[k].dst.alt.Reg) == r {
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
				if m.dst.typ == mtI32 && len(e.ir.AltHomes) > 0 {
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
					} else if pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 {
						if Reg(pending[j].src.alt.Reg) == oldDst.reg {
							pending[j].src.alt.Reg = t2.Reg(oldSrc.reg)
						} else if Reg(pending[j].src.alt.Reg) == oldSrc.reg {
							pending[j].src.alt.Reg = t2.Reg(oldDst.reg)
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
					pending[i].src.kind == irLocAltFP && pending[i].src.alt.Kind == irAltHi32 &&
					pending[i].dst.reg != Reg(pending[i].src.alt.Reg) &&
					hasPendingRegDst(Reg(pending[i].src.alt.Reg)) &&
					!hasPendingHi32Dst(pending[i].dst.reg) && !hasPendingHi32Dst(Reg(pending[i].src.alt.Reg)) {
					hiSwapIdx = i
					break
				}
			}
			if hiSwapIdx >= 0 {
				rD := pending[hiSwapIdx].dst.reg
				rS := Reg(pending[hiSwapIdx].src.alt.Reg)
				e.f.a.Xchg64(rD, rS)
				for j := range pending {
					if pending[j].src.kind == irLocReg {
						if pending[j].src.reg == rD {
							pending[j].src.reg = rS
							if pending[j].dst.equal(pending[j].src) && pending[j].dst.typ == mtI32 && len(e.ir.AltHomes) > 0 {
								zeroExtMask = zeroExtMask.add(pending[j].dst.reg)
							}
						} else if pending[j].src.reg == rS {
							pending[j].src.reg = rD
							if pending[j].dst.equal(pending[j].src) && pending[j].dst.typ == mtI32 && len(e.ir.AltHomes) > 0 {
								zeroExtMask = zeroExtMask.add(pending[j].dst.reg)
							}
						}
					} else if pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 {
						if Reg(pending[j].src.alt.Reg) == rD {
							pending[j].src.alt.Reg = t2.Reg(rS)
						} else if Reg(pending[j].src.alt.Reg) == rS {
							pending[j].src.alt.Reg = t2.Reg(rD)
						}
					}
				}
				continue
			}
		}
		pickIdx := 0
		if !isFloat {
			for i := range pending {
				if pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.Kind == irAltHi32 {
					hr := Reg(pending[i].dst.alt.Reg)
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
				} else if !isFloat && pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 {
					if Reg(pending[j].src.alt.Reg) == oldDst.reg {
						pending[j].src.alt.Reg = t2.Reg(oldSrc.reg)
					} else if Reg(pending[j].src.alt.Reg) == oldSrc.reg {
						pending[j].src.alt.Reg = t2.Reg(oldDst.reg)
					}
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
					if moves[k].dst.kind == irLocAltFP && moves[k].dst.alt.Kind == irAltHi32 && Reg(moves[k].dst.alt.Reg) == r {
						return true
					}
					if moves[k].src.kind == irLocAltFP && moves[k].src.alt.Kind == irAltHi32 && Reg(moves[k].src.alt.Reg) == r {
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
			} else if !isFloat && oldDst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 && Reg(pending[j].src.alt.Reg) == oldDst.reg {
				pending[j].src.alt.Reg = t2.Reg(useTmp)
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
		srcLoc := e.valLoc(srcVal)
		if dstLoc.equal(srcLoc) {
			continue
		}
		if nd.Typ.IsFPBank() {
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
			if m.dst.kind == irLocAltFP && m.dst.alt.Kind != irAltNone && m.dst.alt.Kind != irAltHi32 {
				gpXmmWrite = gpXmmWrite.add(Reg(m.dst.alt.Reg))
			}
			if m.src.kind == irLocAltFP && m.src.alt.Kind != irAltNone && m.src.alt.Kind != irAltHi32 {
				gpXmmRead = gpXmmRead.add(Reg(m.src.alt.Reg))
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
		if loc.kind == irLocAltFP && loc.alt.Kind != irAltNone && loc.alt.Kind != irAltHi32 {
			return Reg(loc.alt.Reg), true
		}
		return regNone, false
	}
	var hi32DstMask, fpXmmDstMask regMask
	for _, m := range gp {
		if !m.dst.equal(m.src) && m.dst.kind == irLocAltFP && m.dst.alt.Kind == irAltHi32 {
			hi32DstMask = hi32DstMask.add(Reg(m.dst.alt.Reg))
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
				if a.dst.kind == irLocReg && b.src.kind == irLocAltFP && b.src.alt.Kind == irAltHi32 && a.dst.reg == Reg(b.src.alt.Reg) {
					return true
				}
				if a.dst.kind == irLocAltFP && a.dst.alt.Kind == irAltHi32 && b.src.kind == irLocReg && Reg(a.dst.alt.Reg) == b.src.reg {
					return true
				}
				if a.dst.kind == irLocAltFP && a.dst.alt.Kind == irAltHi32 && b.dst.kind == irLocReg && Reg(a.dst.alt.Reg) == b.dst.reg {
					return true
				}
				// Scalar XMM write zeroes upper lanes; ensure it runs after any lane read on the same XMM.
				if a.dst.kind == irLocAltFP && a.dst.alt.Kind == irAltFPScalar {
					if r, ok := xmmAltReg(b.src); ok && r == Reg(a.dst.alt.Reg) {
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
					if pending[i].dst.kind == irLocAltFP && pending[i].dst.alt.Kind == irAltHi32 {
						hr := Reg(pending[i].dst.alt.Reg)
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
						pending[j].src.alt.Reg = 0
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
					} else if oldDst.kind == irLocReg && pending[j].src.kind == irLocAltFP && pending[j].src.alt.Kind == irAltHi32 && Reg(pending[j].src.alt.Reg) == oldDst.reg {
						pending[j].src.alt.Reg = t2.Reg(RAX)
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

	var clobbersArg func(m *irNode, av uint16) bool
	clobbersArg = func(m *irNode, av uint16) bool {
		if av == railIRNoVal || e.ir.Nodes[av].Op.IsConst() {
			return false
		}
		an := &e.ir.Nodes[av]
		if m.Op == irCall || m.Op == irCallIndirect || m.Op == irTailCall || m.Op == irThrow {
			return true
		}
		if !m.Op.HasResult() {
			return false
		}
		if an.Remat {
			if an.Op == irLoad {
				return m.Op == irStore || m.Op == irMemCopy || m.Op == irMemFill || m.Op == irMemGrow
			}
			return an.Arg0 != railIRNoVal && clobbersArg(m, an.Arg0)
		}
		if an.PhysReg != t2.RegNone {
			if !an.Typ.IsFPBank() && Reg(an.PhysReg) == RCX {
				// Variable shifts/rotates use CL (RCX).
				switch m.Op {
				case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
					irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
					if m.Arg1 != railIRNoVal && !e.ir.Nodes[m.Arg1].Op.IsConst() {
						return true
					}
				}
			}
			return m.PhysReg == an.PhysReg && m.Typ.IsFPBank() == an.Typ.IsFPBank()
		}
		if int(av) < len(e.ir.AltHomes) && e.ir.AltHomes[av].Kind != irAltNone {
			ah := e.ir.AltHomes[av]
			if ah.Kind == irAltHi32 {
				if !m.Typ.IsFPBank() && m.PhysReg == ah.Reg {
					return true
				}
				if mh := e.nodeAltHome(m); mh.Kind == irAltHi32 && mh.Reg == ah.Reg {
					return true
				}
				return false
			}
			if m.Typ.IsFPBank() && m.PhysReg == ah.Reg {
				return true
			}
			if mh := e.nodeAltHome(m); mh.Kind != irAltNone && mh.Kind != irAltHi32 && mh.Reg == ah.Reg {
				return true
			}
			return false
		}
		return an.HomeSlot >= 0 && m.HomeSlot == an.HomeSlot && m.Typ.IsFPBank() == an.Typ.IsFPBank()
	}

	canSinkLoadPast := func(m *irNode) bool {
		return m.Op.IsPure() || m.Op == irLoad || m.Op == irGlobalGet || m.Op == irMemSize
	}

	tryFuseLoad := func(b *irBlock, bid uint16, useIdx int, cand uint16, wantSub uint8, allowConstAddr bool) bool {
		if cand == railIRNoVal || int(cand) >= n || e.fused[cand] || e.useCount[cand] != 1 {
			return false
		}
		cn := &e.ir.Nodes[cand]
		if cn.Dead || cn.Block != bid || cn.Op != irLoad || cn.Imm32 > 0x7FFF_FFFF {
			return false
		}
		fl := (cn.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		isCB := fl == irMemConstBaseFlag
		if (cn.Sub&^irMemFlagMask) != wantSub || (fl != 0 && !isCB) {
			return false
		}
		if e.ir.Nodes[cn.Arg0].Op.IsConst() {
			if !allowConstAddr || fl != 0 {
				return false
			}
			if uint64(uint32(e.ir.Nodes[cn.Arg0].Imm64))+uint64(cn.Imm32) > 0x7FFF_FFFF {
				return false
			}
		}
		if isCB {
			if cn.Arg2 == railIRNoVal || int(cn.Arg2) >= n {
				return false
			}
			br := e.ir.Nodes[cn.Arg2].PhysReg
			if Reg(br) == regNone || Reg(br) == RAX || Reg(br) == RDX {
				return false
			}
			if useIdx < len(b.Nodes) {
				useNd := &e.ir.Nodes[b.Nodes[useIdx]]
				if !useNd.Typ.IsFPBank() && br == useNd.PhysReg {
					return false
				}
			}
		}
		minK := useIdx - 24
		if minK < 0 {
			minK = 0
		}
		for k := useIdx - 1; k >= minK; k-- {
			knid := b.Nodes[k]
			if knid == cand {
				e.fused[cand] = true
				return true
			}
			mn := &e.ir.Nodes[knid]
			if mn.Dead || mn.Remat || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[knid] {
				continue
			}
			if !canSinkLoadPast(mn) || clobbersArg(mn, cn.Arg0) || (isCB && clobbersArg(mn, cn.Arg2)) {
				return false
			}
		}
		return false
	}

	isIntCmpForSelect := func(c uint16, bid uint16) bool {
		if c == railIRNoVal || int(c) >= n || e.fused[c] || e.useCount[c] != 1 {
			return false
		}
		cn := &e.ir.Nodes[c]
		if cn.Dead || cn.Block != bid {
			return false
		}
		if !(cn.Op == irI32Eqz || cn.Op == irI64Eqz ||
			(cn.Op >= irI32Eq && cn.Op <= irI32GeU) ||
			(cn.Op >= irI64Eq && cn.Op <= irI64GeU)) {
			return false
		}
		// Allow fused irLoad operands on binary compares (already fused when visiting c),
		// reject other fused operands (e.g. fused irI32And).
		if cn.Arg0 != railIRNoVal && int(cn.Arg0) < n && e.fused[cn.Arg0] && e.ir.Nodes[cn.Arg0].Op != irLoad {
			return false
		}
		if cn.Arg1 != railIRNoVal && int(cn.Arg1) < n && e.fused[cn.Arg1] && e.ir.Nodes[cn.Arg1].Op != irLoad {
			return false
		}
		return true
	}

	canSinkCmpTo := func(b *irBlock, useIdx int, cand uint16) bool {
		cn := &e.ir.Nodes[cand]
		var ldArg0, ldArg2 uint16 = railIRNoVal, railIRNoVal
		hasFusedLoad := false
		if cn.Arg0 != railIRNoVal && int(cn.Arg0) < n && e.fused[cn.Arg0] && e.ir.Nodes[cn.Arg0].Op == irLoad {
			ln := &e.ir.Nodes[cn.Arg0]
			hasFusedLoad = true
			ldArg0 = ln.Arg0
			if (ln.Sub & irMemConstBaseFlag) != 0 {
				ldArg2 = ln.Arg2
			}
		} else if cn.Arg1 != railIRNoVal && int(cn.Arg1) < n && e.fused[cn.Arg1] && e.ir.Nodes[cn.Arg1].Op == irLoad {
			ln := &e.ir.Nodes[cn.Arg1]
			hasFusedLoad = true
			ldArg0 = ln.Arg0
			if (ln.Sub & irMemConstBaseFlag) != 0 {
				ldArg2 = ln.Arg2
			}
		}
		minK := useIdx - 24
		if minK < 0 {
			minK = 0
		}
		for k := useIdx - 1; k >= minK; k-- {
			knid := b.Nodes[k]
			if knid == cand {
				return true
			}
			mn := &e.ir.Nodes[knid]
			if mn.Dead || mn.Remat || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[knid] {
				continue
			}
			if hasFusedLoad && !canSinkLoadPast(mn) {
				return false
			}
			if (!e.fused[cn.Arg0] && clobbersArg(mn, cn.Arg0)) ||
				(cn.Arg1 != railIRNoVal && !e.fused[cn.Arg1] && clobbersArg(mn, cn.Arg1)) ||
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
			un := &e.ir.Nodes[u]
			if Reg(un.PhysReg) == r {
				return true
			}
			if un.PhysReg == t2.RegNone && int(u) < len(e.ir.AltHomes) && e.ir.AltHomes[u].Kind == irAltHi32 && Reg(e.ir.AltHomes[u].Reg) == r {
				return true
			}
			if un.Remat {
				if un.Op == irGlobalGet {
					if reg, ok := e.modGlobalRegOf(un.Imm32); ok && reg == r {
						return true
					}
					return false
				}
				if un.Op != irLoad && un.Arg0 != railIRNoVal {
					return checkArg(un.Arg0, depth+1)
				}
				return false
			}
			if e.fused[u] && un.Op == irLoad {
				if checkArg(un.Arg0, depth+1) {
					return true
				}
				if (un.Sub&irMemConstBaseFlag) != 0 && checkArg(un.Arg2, depth+1) {
					return true
				}
				return false
			}
			if e.fused[u] && (un.Op == irI32And || un.Op == irI64And) {
				return checkArg(un.Arg0, depth+1) || checkArg(un.Arg1, depth+1)
			}
			return false
		}
		return checkArg(v, 0)
	}
	cmpUsesReg := func(c uint16, r Reg) bool {
		cn := &e.ir.Nodes[c]
		return valUsesReg(cn.Arg0, r) || valUsesReg(cn.Arg1, r)
	}

	cmpMayClobberRDX := func(c uint16) bool {
		cn := &e.ir.Nodes[c]
		if cn.Op == irI32Eqz || cn.Op == irI64Eqz {
			if cn.Arg0 != railIRNoVal && int(cn.Arg0) < n && e.fused[cn.Arg0] {
				ln := &e.ir.Nodes[cn.Arg0]
				return ln.Op != irLoad || !e.ir.Nodes[ln.Arg0].Op.IsConst()
			}
			return false
		}
		if cn.Arg0 != railIRNoVal && int(cn.Arg0) < n && e.fused[cn.Arg0] {
			ln := &e.ir.Nodes[cn.Arg0]
			return ln.Op != irLoad || !e.ir.Nodes[ln.Arg0].Op.IsConst()
		}
		if cn.Arg1 != railIRNoVal && int(cn.Arg1) < n && e.fused[cn.Arg1] {
			ln := &e.ir.Nodes[cn.Arg1]
			return ln.Op != irLoad || !e.ir.Nodes[ln.Arg0].Op.IsConst()
		}
		w := cn.Op >= irI64Eq && cn.Op <= irI64GeU
		aNd := &e.ir.Nodes[cn.Arg0]
		bNd := &e.ir.Nodes[cn.Arg1]
		isImm32 := func(x *irNode) bool {
			return (!w && x.Op == irConstI32) || (w && x.Op == irConstI64 && int64(x.Imm64) >= -0x8000_0000 && int64(x.Imm64) <= 0x7FFF_FFFF)
		}
		if isImm32(aNd) && !bNd.Op.IsConst() {
			return false
		}
		if isImm32(bNd) {
			return false
		}
		if bNd.PhysReg != t2.RegNone {
			return false
		}
		if !bNd.Op.IsConst() && !bNd.Remat && bNd.HomeSlot >= 0 && e.nodeAltHome(bNd).Kind == irAltNone {
			return false
		}
		return true
	}

	tryFuseLoadForCmp := func(b *irBlock, bid uint16, useIdx int, cnd *irNode) {
		switch cnd.Op {
		case irI32Eqz:
			if cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < n && !e.fused[cnd.Arg0] {
				if !tryFuseLoad(b, bid, useIdx, cnd.Arg0, irMemI8U, true) &&
					!tryFuseLoad(b, bid, useIdx, cnd.Arg0, irMemI8S, true) {
					tryFuseLoad(b, bid, useIdx, cnd.Arg0, irMemI32, true)
				}
			}
		case irI64Eqz:
			if cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < n && !e.fused[cnd.Arg0] {
				tryFuseLoad(b, bid, useIdx, cnd.Arg0, irMemI64, true)
			}
		default:
			if cnd.Arg0 == cnd.Arg1 || e.fused[cnd.Arg0] || e.fused[cnd.Arg1] {
				return
			}
			wantSub := irMemI32
			if cnd.Op >= irI64Eq {
				wantSub = irMemI64
			}
			if tryFuseLoad(b, bid, useIdx, cnd.Arg1, wantSub, true) || tryFuseLoad(b, bid, useIdx, cnd.Arg0, wantSub, true) {
				return
			}
			if cnd.Op >= irI32Eq && cnd.Op <= irI32GeU {
				// Fuse 8-bit load compared against an in-range immediate into CMP byte [mem], imm8.
				var ldCand, constCand uint16 = railIRNoVal, railIRNoVal
				if e.ir.Nodes[cnd.Arg1].Op == irConstI32 && !e.ir.Nodes[cnd.Arg0].Op.IsConst() {
					ldCand, constCand = cnd.Arg0, cnd.Arg1
				} else if e.ir.Nodes[cnd.Arg0].Op == irConstI32 && !e.ir.Nodes[cnd.Arg1].Op.IsConst() {
					ldCand, constCand = cnd.Arg1, cnd.Arg0
				}
				if ldCand != railIRNoVal {
					imm := uint32(e.ir.Nodes[constCand].Imm64)
					isEqNe := cnd.Op == irI32Eq || cnd.Op == irI32Ne
					isUns := cnd.Op == irI32LtU || cnd.Op == irI32LeU || cnd.Op == irI32GtU || cnd.Op == irI32GeU
					isSgn := cnd.Op == irI32LtS || cnd.Op == irI32LeS || cnd.Op == irI32GtS || cnd.Op == irI32GeS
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
	for _, bid := range e.ir.RPO {
		b := &e.ir.Blocks[bid]
		prevEmit := railIRNoVal
		prevPrevEmit := railIRNoVal
		for ni, nid := range b.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || nd.Remat || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop || e.fused[nid] {
				continue
			}
			hasFusedArg := nd.Op != irCall && nd.Op != irCallIndirect && nd.Op != irTailCall && nd.Op != irThrow &&
				((nd.Arg0 != railIRNoVal && int(nd.Arg0) < n && e.fused[nd.Arg0]) ||
					(nd.Arg1 != railIRNoVal && int(nd.Arg1) < n && e.fused[nd.Arg1]))
			if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.Op == irSelect && prevEmit == nd.Arg2 && e.useCount[prevEmit] == 1 {
				pn := &e.ir.Nodes[prevEmit]
				if (pn.Op.IsCompare() && (!pn.Op.IsFloatCompare() || isSingleFlagFloatCompare(pn))) ||
					(pn.Op == irI32And &&
						!(pn.Arg0 != railIRNoVal && int(pn.Arg0) < n && e.fused[pn.Arg0]) &&
						!(pn.Arg1 != railIRNoVal && int(pn.Arg1) < n && e.fused[pn.Arg1])) {
					e.fused[prevEmit] = true
				}
			} else if prevEmit != railIRNoVal && prevPrevEmit != railIRNoVal && !e.fused[prevEmit] && !e.fused[prevPrevEmit] && !hasFusedArg &&
				(nd.Op == irI32Sub || nd.Op == irI64Sub) && !nd.NeedOF() &&
				prevEmit == nd.Arg0 && prevPrevEmit == nd.Arg1 &&
				e.useCount[prevEmit] == 1 && e.useCount[prevPrevEmit] == 2 {
				wantXor, wantShr, wantConst, wantMask, wantShift := irI32Xor, irI32ShrS, irConstI32, uint64(31), uint64(31)
				if nd.Op == irI64Sub {
					wantXor, wantShr, wantConst, wantMask, wantShift = irI64Xor, irI64ShrS, irConstI64, 63, 63
				}
				xn, sn := &e.ir.Nodes[prevEmit], &e.ir.Nodes[prevPrevEmit]
				if xn.Op == wantXor && sn.Op == wantShr &&
					sn.Arg0 != railIRNoVal && sn.Arg1 != railIRNoVal &&
					e.ir.Nodes[sn.Arg1].Op == wantConst && (e.ir.Nodes[sn.Arg1].Imm64&wantMask) == wantShift &&
					((xn.Arg0 == sn.Arg0 && xn.Arg1 == prevPrevEmit) || (xn.Arg1 == sn.Arg0 && xn.Arg0 == prevPrevEmit)) &&
					!e.fused[sn.Arg0] {
					e.fused[prevEmit] = true
					e.fused[prevPrevEmit] = true
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.Op == irI32Add && !nd.NeedOF() && (prevEmit == nd.Arg0 || prevEmit == nd.Arg1) && e.useCount[prevEmit] == 1 {
				pn := &e.ir.Nodes[prevEmit]
				if pn.Op == irSelect && pn.Typ == t2.MtI32 && pn.Arg0 != railIRNoVal && pn.Arg1 != railIRNoVal &&
					e.ir.Nodes[pn.Arg0].Op == irConstI32 && e.ir.Nodes[pn.Arg1].Op == irConstI32 {
					cT := int32(e.ir.Nodes[pn.Arg0].Imm64)
					cF := int32(e.ir.Nodes[pn.Arg1].Imm64)
					isCompoundCond := false
					if pn.Arg2 != railIRNoVal && int(pn.Arg2) < n && e.fused[pn.Arg2] {
						cn := &e.ir.Nodes[pn.Arg2]
						if cn.Op == irI32Or || (cn.Op == irI32And &&
							((cn.Arg0 != railIRNoVal && int(cn.Arg0) < n && e.fused[cn.Arg0]) ||
								(cn.Arg1 != railIRNoVal && int(cn.Arg1) < n && e.fused[cn.Arg1]))) {
							isCompoundCond = true
						}
					}
					if !isCompoundCond && (cT == 0) != (cF == 0) {
						e.fused[prevEmit] = true
					}
				} else if pn.Op == irI32Shl && pn.Arg1 != railIRNoVal {
					if cn := &e.ir.Nodes[pn.Arg1]; cn.Op.IsConst() {
						amt := cn.Imm64 & 31
						if amt >= 1 && amt <= 3 {
							e.fused[prevEmit] = true
						}
					}
				} else if (pn.Op == irI32LtU || pn.Op == irI64LtU) && pn.Arg0 != railIRNoVal && pn.Arg1 != railIRNoVal &&
					!e.ir.Nodes[pn.Arg0].Op.IsConst() && !e.fused[pn.Arg0] && !e.fused[pn.Arg1] {
					e.fused[prevEmit] = true
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.Op == irI32Sub && !nd.NeedOF() && prevEmit == nd.Arg1 && e.useCount[prevEmit] == 1 {
				pn := &e.ir.Nodes[prevEmit]
				if (pn.Op == irI32LtU || pn.Op == irI64LtU) && pn.Arg0 != railIRNoVal && pn.Arg1 != railIRNoVal &&
					!e.ir.Nodes[pn.Arg0].Op.IsConst() && !e.fused[pn.Arg0] && !e.fused[pn.Arg1] {
					e.fused[prevEmit] = true
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.Op == irI64Add && !nd.NeedOF() && (prevEmit == nd.Arg0 || prevEmit == nd.Arg1) && e.useCount[prevEmit] == 1 {
				pn := &e.ir.Nodes[prevEmit]
				if pn.Op == irI64Shl && pn.Arg1 != railIRNoVal {
					if cn := &e.ir.Nodes[pn.Arg1]; cn.Op.IsConst() {
						amt := cn.Imm64 & 63
						if amt >= 1 && amt <= 3 {
							e.fused[prevEmit] = true
						}
					}
				} else if pn.Op == irI64ExtendI32U && prevPrevEmit != railIRNoVal && pn.Arg0 == prevPrevEmit && !e.fused[prevPrevEmit] && e.useCount[prevPrevEmit] == 1 {
					cn := &e.ir.Nodes[prevPrevEmit]
					if (cn.Op == irI32LtU || cn.Op == irI64LtU) && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal &&
						!e.ir.Nodes[cn.Arg0].Op.IsConst() && !e.fused[cn.Arg0] && !e.fused[cn.Arg1] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					}
				}
			} else if prevEmit != railIRNoVal && !e.fused[prevEmit] && !hasFusedArg && nd.Op == irI64Sub && !nd.NeedOF() && prevEmit == nd.Arg1 && e.useCount[prevEmit] == 1 {
				pn := &e.ir.Nodes[prevEmit]
				if pn.Op == irI64ExtendI32U && prevPrevEmit != railIRNoVal && pn.Arg0 == prevPrevEmit && !e.fused[prevPrevEmit] && e.useCount[prevPrevEmit] == 1 {
					cn := &e.ir.Nodes[prevPrevEmit]
					if (cn.Op == irI32LtU || cn.Op == irI64LtU) && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal &&
						!e.ir.Nodes[cn.Arg0].Op.IsConst() && !e.fused[cn.Arg0] && !e.fused[cn.Arg1] {
						e.fused[prevEmit] = true
						e.fused[prevPrevEmit] = true
					}
				}
			}
			// If irSelect consumes a fused integer compare, try fusing a single-use load into that compare!
			if e.f.guardMode && nd.Op == irSelect && nd.Arg2 != railIRNoVal && int(nd.Arg2) < n && e.fused[nd.Arg2] {
				cnd := &e.ir.Nodes[nd.Arg2]
				if cnd.Op == irI32Eqz || cnd.Op == irI64Eqz ||
					(cnd.Op >= irI32Eq && cnd.Op <= irI32GeU) || (cnd.Op >= irI64Eq && cnd.Op <= irI64GeU) {
					tryFuseLoadForCmp(b, bid, ni, cnd)
				}
			}
			// Fuse compound integer select(T, F, and/or(c0, c1)) into two branchless CMOVs
			// (handles both pre-fused irI32And from markPreRegAllocFusions and non-fused irI32And/irI32Or).
			if !nd.Typ.IsFPBank() && nd.Op == irSelect && nd.Arg2 != railIRNoVal && int(nd.Arg2) < n &&
				nd.PhysReg != t2.RegNone && Reg(nd.PhysReg) != RAX && Reg(nd.PhysReg) != RDX && e.useCount[nd.Arg2] == 1 {
				pn := &e.ir.Nodes[nd.Arg2]
				if (pn.Op == irI32And || pn.Op == irI32Or) && pn.Block == bid && pn.Arg0 != pn.Arg1 &&
					isIntCmpForSelect(pn.Arg0, bid) && isIntCmpForSelect(pn.Arg1, bid) &&
					canSinkCmpTo(b, ni, pn.Arg0) && canSinkCmpTo(b, ni, pn.Arg1) {
					d := nd.PhysReg
					needRDXSafe := (pn.Op == irI32And && d == e.ir.Nodes[nd.Arg1].PhysReg) ||
						(pn.Op == irI32Or && d == e.ir.Nodes[nd.Arg0].PhysReg)
					otherVal := nd.Arg1
					if pn.Op == irI32Or {
						otherVal = nd.Arg0
					}
					okCompound := false
					if needRDXSafe {
						if !cmpMayClobberRDX(pn.Arg1) {
							okCompound = true
						} else if !cmpMayClobberRDX(pn.Arg0) {
							pn.Arg0, pn.Arg1 = pn.Arg1, pn.Arg0
							okCompound = true
						}
					} else if !valUsesReg(otherVal, Reg(d)) {
						if !cmpUsesReg(pn.Arg1, Reg(d)) {
							okCompound = true
						} else if !cmpUsesReg(pn.Arg0, Reg(d)) {
							pn.Arg0, pn.Arg1 = pn.Arg1, pn.Arg0
							okCompound = true
						}
					}
					if okCompound {
						e.fused[nd.Arg2] = true
						e.fused[pn.Arg0] = true
						e.fused[pn.Arg1] = true
						if e.f.guardMode {
							for ci, cid := range [2]uint16{pn.Arg0, pn.Arg1} {
								cn := &e.ir.Nodes[cid]
								if ((cn.Op >= irI32Eq && cn.Op <= irI32GeU) || (cn.Op >= irI64Eq && cn.Op <= irI64GeU)) &&
									cn.Arg0 != cn.Arg1 && !e.fused[cn.Arg0] && !e.fused[cn.Arg1] {
									wantSub := irMemI32
									if cn.Op >= irI64Eq {
										wantSub = irMemI64
									}
									if ci == 0 {
										if !tryFuseLoad(b, bid, ni, cn.Arg1, wantSub, true) {
											tryFuseLoad(b, bid, ni, cn.Arg0, wantSub, true)
										}
									} else {
										if cn.Arg1 != railIRNoVal && e.ir.Nodes[cn.Arg1].Op == irLoad && e.ir.Nodes[e.ir.Nodes[cn.Arg1].Arg0].Op.IsConst() {
											tryFuseLoad(b, bid, ni, cn.Arg1, wantSub, true)
										} else if cn.Arg0 != railIRNoVal && e.ir.Nodes[cn.Arg0].Op == irLoad && e.ir.Nodes[e.ir.Nodes[cn.Arg0].Arg0].Op.IsConst() {
											tryFuseLoad(b, bid, ni, cn.Arg0, wantSub, true)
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
			hasFusedArg = nd.Op != irCall && nd.Op != irCallIndirect && nd.Op != irTailCall && nd.Op != irThrow &&
				((nd.Arg0 != railIRNoVal && int(nd.Arg0) < n && e.fused[nd.Arg0]) ||
					(nd.Arg1 != railIRNoVal && int(nd.Arg1) < n && e.fused[nd.Arg1]))
			if !hasFusedArg && e.f.guardMode {
				switch nd.Op {
				case irI32Add, irI64Add, irI32Sub, irI64Sub,
					irI32Mul, irI64Mul,
					irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
					if nd.NeedOF() {
						break
					}
					wantSub := irMemI32
					if nd.Typ == t2.MtI64 {
						wantSub = irMemI64
					}
					comm := nd.Op != irI32Sub && nd.Op != irI64Sub
					isMul := nd.Op == irI32Mul || nd.Op == irI64Mul
					if !(isMul && nd.Arg0 != railIRNoVal && e.ir.Nodes[nd.Arg0].Op.IsConst()) {
						if tryFuseLoad(b, bid, ni, nd.Arg1, wantSub, false) {
							hasFusedArg = true
						}
					}
					if !hasFusedArg && comm && !(isMul && nd.Arg1 != railIRNoVal && e.ir.Nodes[nd.Arg1].Op.IsConst()) {
						if tryFuseLoad(b, bid, ni, nd.Arg0, wantSub, false) {
							hasFusedArg = true
						}
					}
					// BMI1 ANDN/BLSR/BLSI/BLSMSK fusion.
					if !hasFusedArg && !e.fused[nid] && (nd.Op == irI32And || nd.Op == irI64And || nd.Op == irI32Xor || nd.Op == irI64Xor) && prevEmit != railIRNoVal &&
						(prevEmit == nd.Arg1 || prevEmit == nd.Arg0) && e.useCount[prevEmit] == 1 && !e.fused[prevEmit] {
						otherV := nd.Arg0
						if prevEmit == nd.Arg0 {
							otherV = nd.Arg1
						}
						pn := &e.ir.Nodes[prevEmit]
						wantXor, wantSub, wantAdd, wantConst := irI32Xor, irI32Sub, irI32Add, irConstI32
						wantMask := uint64(0xFFFFFFFF)
						if nd.Op == irI64And || nd.Op == irI64Xor {
							wantXor, wantSub, wantAdd, wantConst = irI64Xor, irI64Sub, irI64Add, irConstI64
							wantMask = ^uint64(0)
						}
						isConstEq := func(cn *irNode, val uint64) bool {
							if cn.Op != wantConst {
								return false
							}
							if wantConst == irConstI32 {
								return uint32(cn.Imm64) == uint32(val)
							}
							return cn.Imm64 == val
						}
						if pn.Arg0 != railIRNoVal && pn.Arg1 != railIRNoVal &&
							!e.fused[pn.Arg0] && !e.fused[pn.Arg1] &&
							otherV != railIRNoVal && !e.ir.Nodes[otherV].Op.IsConst() {
							p0, p1 := &e.ir.Nodes[pn.Arg0], &e.ir.Nodes[pn.Arg1]
							matchedBMI1 := false
							if (nd.Op == irI32And || nd.Op == irI64And) && pn.Op == wantXor {
								matchedBMI1 = (isConstEq(p1, wantMask) && !p0.Op.IsConst()) ||
									(isConstEq(p0, wantMask) && !p1.Op.IsConst())
							} else if pn.Op == wantSub {
								if pn.Arg0 == otherV && isConstEq(p1, 1) {
									matchedBMI1 = true // x & (x-1) or x ^ (x-1)
								} else if (nd.Op == irI32And || nd.Op == irI64And) && pn.Arg1 == otherV && isConstEq(p0, 0) {
									matchedBMI1 = true // x & (0-x)
								}
							} else if pn.Op == wantAdd {
								matchedBMI1 = (pn.Arg0 == otherV && isConstEq(p1, wantMask)) ||
									(pn.Arg1 == otherV && isConstEq(p0, wantMask)) // x & (x+-1) or x ^ (x+-1)
							}
							if matchedBMI1 && e.f.cpuHas(shared.AMD64BMI1) {
								e.fused[prevEmit] = true
								hasFusedArg = true
							}
						}
					}
				case irF32Add, irF64Add, irF32Sub, irF64Sub,
					irF32Mul, irF64Mul, irF32Div, irF64Div:
					if e.f.cpuHas(shared.AMD64AVX) {
						wantSub := irMemF32
						if nd.Typ == t2.MtF64 {
							wantSub = irMemF64
						}
						comm := nd.Op == irF32Add || nd.Op == irF64Add || nd.Op == irF32Mul || nd.Op == irF64Mul
						if !tryFuseLoad(b, bid, ni, nd.Arg1, wantSub, false) && comm {
							tryFuseLoad(b, bid, ni, nd.Arg0, wantSub, false)
						}
					}
				case irV128Unary:
					if e.f.cpuHas(shared.AMD64AVX) {
						if _, _, _, ok := amd64V128UnaryMemFoldSpec(e.f, nd.Imm32); ok {
							tryFuseLoad(b, bid, ni, nd.Arg0, irMemV128, false)
						}
					}
				case irV128Binary:
					if e.f.cpuHas(shared.AMD64AVX) {
						if _, _, _, comm, ok := amd64V128MemFoldSpec(e.f, nd.Imm32); ok {
							if !tryFuseLoad(b, bid, ni, nd.Arg1, irMemV128, false) && comm {
								tryFuseLoad(b, bid, ni, nd.Arg0, irMemV128, false)
							}
						}
					}
				case irI32Eqz, irI64Eqz,
					irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
					irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
					tryFuseLoadForCmp(b, bid, ni, nd)
				case irStore:
					// Fuse memory read-modify-write: store(addr, alu(load(addr), rhs)) -> single RMW op!
					stSub := nd.Sub &^ irMemFlagMask
					stFl := (nd.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
					isCB := stFl == irMemConstBaseFlag
					if (stSub == irMemI32 || stSub == irMemI64) && ((stFl&irMemConstBaseFlag) == 0 || (isCB && nd.Arg2 != railIRNoVal && int(nd.Arg2) < n)) && nd.Imm32 <= 0x7FFF_FFFF &&
						nd.Arg1 != railIRNoVal && int(nd.Arg1) < n && !e.fused[nd.Arg1] && e.useCount[nd.Arg1] == 1 {
						aluID := nd.Arg1
						an := &e.ir.Nodes[aluID]
						w64 := stSub == irMemI64
						okOp := false
						comm := true
						if !w64 {
							switch an.Op {
							case irI32Add, irI32And, irI32Or, irI32Xor:
								okOp = true
							case irI32Sub:
								okOp, comm = true, false
							}
						} else {
							switch an.Op {
							case irI64Add, irI64And, irI64Or, irI64Xor:
								okOp = true
							case irI64Sub:
								okOp, comm = true, false
							}
						}
						if okOp && !an.Dead && !an.NeedOF() && an.Block == bid {
							ldID := uint16(railIRNoVal)
							rhsID := uint16(railIRNoVal)
							isMatchingLoad := func(v uint16) bool {
								if v == railIRNoVal || int(v) >= n || e.useCount[v] != 1 {
									return false
								}
								ln := &e.ir.Nodes[v]
								return !ln.Dead && ln.Block == bid && ln.Op == irLoad &&
									ln.Sub == nd.Sub && ln.MemScale() == nd.MemScale() && ln.Arg0 == nd.Arg0 && ln.Imm32 == nd.Imm32 && (!isCB || ln.Arg2 == nd.Arg2)
							}
							if isMatchingLoad(an.Arg0) {
								ldID, rhsID = an.Arg0, an.Arg1
							} else if comm && isMatchingLoad(an.Arg1) {
								ldID, rhsID = an.Arg1, an.Arg0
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
									knid := b.Nodes[k]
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
									mn := &e.ir.Nodes[knid]
									if mn.Dead || mn.Remat || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[knid] {
										continue
									}
									if !canSinkLoadPast(mn) || clobbersArg(mn, nd.Arg0) || (isCB && clobbersArg(mn, nd.Arg2)) || (!foundAlu && clobbersArg(mn, rhsID)) {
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
		if b.Term == irTermBranch && b.TermCond != railIRNoVal && e.fused[b.TermCond] && e.f.guardMode {
			cnd := &e.ir.Nodes[b.TermCond]
			if cnd.Op == irI32Eqz || cnd.Op == irI64Eqz ||
				(cnd.Op >= irI32Eq && cnd.Op <= irI32GeU) || (cnd.Op >= irI64Eq && cnd.Op <= irI64GeU) {
				tryFuseLoadForCmp(b, bid, len(b.Nodes), cnd)
			}
		}
		if b.Term == irTermBranch && b.TermCond != railIRNoVal && !e.fused[b.TermCond] {
			cnd := &e.ir.Nodes[b.TermCond]
			if e.f.guardMode && cnd.Op == irLoad && cnd.Block == bid && e.useCount[b.TermCond] == 1 {
				sub := cnd.Sub &^ irMemFlagMask
				if sub == irMemI8U || sub == irMemI8S || sub == irMemI32 {
					tryFuseLoad(b, bid, len(b.Nodes), b.TermCond, sub, true)
				}
			}
			if !e.fused[b.TermCond] && cnd.Op.IsCompare() && (!cnd.Op.IsFloatCompare() || isSingleFlagFloatCompare(cnd)) && cnd.Block == bid && e.useCount[b.TermCond] == 1 {
				if prevEmit == b.TermCond {
					e.fused[b.TermCond] = true
				} else {
					cndIdx := -1
					for idx := len(b.Nodes) - 1; idx >= 0; idx-- {
						if b.Nodes[idx] == b.TermCond {
							cndIdx = idx
							break
						}
					}
					if cndIdx >= 0 {
						fusedLd := uint16(railIRNoVal)
						if cnd.Arg0 != railIRNoVal && int(cnd.Arg0) < n && e.fused[cnd.Arg0] {
							fusedLd = cnd.Arg0
						} else if cnd.Arg1 != railIRNoVal && int(cnd.Arg1) < n && e.fused[cnd.Arg1] {
							fusedLd = cnd.Arg1
						}
						safe := true
						for idx := cndIdx + 1; idx < len(b.Nodes); idx++ {
							mn := &e.ir.Nodes[b.Nodes[idx]]
							if mn.Dead || mn.Remat || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[b.Nodes[idx]] {
								continue
							}
							if fusedLd != railIRNoVal {
								if !canSinkLoadPast(mn) || clobbersArg(mn, e.ir.Nodes[fusedLd].Arg0) {
									safe = false
									break
								}
							}
							if clobbersArg(mn, cnd.Arg0) || (cnd.Op != irI32Eqz && cnd.Op != irI64Eqz && clobbersArg(mn, cnd.Arg1)) {
								safe = false
								break
							}
						}
						if safe {
							e.fused[b.TermCond] = true
						}
					}
				}
			}
		}
		// Flag-only compare elision: if a non-fused integer compare in this block is used
		// exclusively as the condition (arg2) of one or more integer irSelects (and/or
		// b.termCond) in the same block, and all intervening emitted nodes preserve EFLAGS,
		// skip materializing SetccReg (emitting only CMP and reusing EFLAGS across selects).
		for idx, nid := range b.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || e.fused[nid] || !nd.Op.IsCompare() || (nd.Op.IsFloatCompare() && !isSingleFlagFloatCompare(nd)) || e.useCount[nid] == 0 {
				continue
			}
			usesFound := 0
			ok := true
			for j := idx + 1; j < len(b.Nodes); j++ {
				mid := b.Nodes[j]
				mn := &e.ir.Nodes[mid]
				if mn.Dead || mn.Remat || mn.Op == irParam || mn.Op == irPhi || mn.Op == irNop || e.fused[mid] {
					continue
				}
				if mn.Op == irSelect {
					if mn.Arg2 == nid && mn.Arg0 != nid && mn.Arg1 != nid {
						usesFound++
						if usesFound == int(e.useCount[nid]) {
							break
						}
						continue
					}
					ok = false
					break
				}
				if mn.Op.IsCompare() || !e.nodePreservesFlags(mid) {
					ok = false
					break
				}
			}
			if ok && usesFound < int(e.useCount[nid]) && b.Term == irTermBranch && b.TermCond == nid {
				usesFound++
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

func (e *irEmitter) nodePreservesFlags(nid uint16) bool {
	mn := &e.ir.Nodes[nid]
	switch mn.Op {
	case irCopy, irSpillGap, irReloadGap:
		return mn.Arg0 != railIRNoVal && !e.ir.Nodes[mn.Arg0].Op.IsConst()
	case irLoad:
		return e.f.guardMode &&
			mn.Sub&irMemHostBaseFlag == 0 &&
			mn.Arg0 != railIRNoVal && !e.ir.Nodes[mn.Arg0].Op.IsConst() &&
			(mn.Sub&irMemConstBaseFlag == 0 || (mn.Arg2 != railIRNoVal && !e.ir.Nodes[mn.Arg2].Op.IsConst())) &&
			mn.Imm32 <= 0x7FFF_FFFF
	case irI32Add, irI64Add:
		if mn.NeedOF() {
			return false
		}
		if (mn.Arg0 != railIRNoVal && e.fused[mn.Arg0]) || (mn.Arg1 != railIRNoVal && e.fused[mn.Arg1]) {
			return false
		}
		w := mn.Op == irI64Add
		aNd := &e.ir.Nodes[mn.Arg0]
		bNd := &e.ir.Nodes[mn.Arg1]
		isImm := (!w && bNd.Op == irConstI32) || (w && bNd.Op == irConstI64 && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF)
		return isImm && bNd.Imm64 != 0 && !aNd.Op.IsConst() && mn.PhysReg != t2.RegNone && aNd.PhysReg != t2.RegNone && mn.PhysReg != aNd.PhysReg
	}
	return false
}

// tryEmitSpillRMW emits a single in-place `[RSP + slot] <op>= imm/reg`
// instruction when a spilled ALU result shares the exact same stack slot as its
// spilled operand (e.g. spilled loop counters/accumulators).
func (e *irEmitter) tryEmitSpillRMW(nd *irNode, digit, mrOp byte, comm, w bool) bool {
	if nd.PhysReg != t2.RegNone || nd.HomeSlot < 0 || e.nodeAltHome(nd).Kind != irAltNone {
		return false
	}
	lhsID, rhsID := nd.Arg0, nd.Arg1
	matchSlot := func(id uint16) bool {
		if id == railIRNoVal || int(id) >= len(e.ir.Nodes) || id == e.skippedSpillGP {
			return false
		}
		ln := &e.ir.Nodes[id]
		return ln.PhysReg == t2.RegNone && !ln.Op.IsConst() && ln.HomeSlot == nd.HomeSlot && e.nodeAltHome(ln).Kind == irAltNone
	}
	if !matchSlot(lhsID) {
		if !comm || !matchSlot(rhsID) {
			return false
		}
		lhsID, rhsID = rhsID, lhsID
	}
	if rhsID == railIRNoVal || int(rhsID) >= len(e.ir.Nodes) {
		return false
	}
	rNd := &e.ir.Nodes[rhsID]
	a := e.f.a
	off := e.spillOff(nd.HomeSlot)
	if (!w && rNd.Op == irConstI32) || (w && rNd.Op == irConstI64 && int64(rNd.Imm64) >= -0x8000_0000 && int64(rNd.Imm64) <= 0x7FFF_FFFF) {
		a.AluMI(digit, RSP, off, int32(rNd.Imm64), w)
	} else if rNd.PhysReg != t2.RegNone {
		a.AluMR(mrOp, RSP, off, Reg(rNd.PhysReg), w)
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

// isSingleFlagFloatCompare reports whether nd maps to a single UCOMIS + Jcc/CMOVcc
// (ordered <, <=, >, >=, or self-compare x == x / x != x using PF via condNP/condP).
func isSingleFlagFloatCompare(nd *irNode) bool {
	if nd.Op.IsOrderedFloatCompare() {
		return true
	}
	switch nd.Op {
	case irF32Eq, irF32Ne, irF64Eq, irF64Ne:
		return nd.Arg0 == nd.Arg1
	}
	return false
}

func (e *irEmitter) emitTestAnd(andID uint16, w bool) {
	a := e.f.a
	an := &e.ir.Nodes[andID]
	a0, a1 := an.Arg0, an.Arg1
	bNd := &e.ir.Nodes[a1]
	aNd := &e.ir.Nodes[a0]
	if (!w && aNd.Op == irConstI32 && bNd.Op != irConstI32) ||
		(w && aNd.Op == irConstI64 && bNd.Op != irConstI64 && int64(int32(aNd.Imm64)) == int64(aNd.Imm64)) {
		a0, a1 = a1, a0
		bNd = aNd
	}
	r0 := e.loadGP(a0, RAX)
	if !w && bNd.Op == irConstI32 {
		imm := uint32(bNd.Imm64)
		if imm <= 0xFF {
			a.TestImm8(r0, byte(imm))
		} else {
			a.TestImm(r0, imm, false)
		}
	} else if w && bNd.Op == irConstI64 && int64(int32(bNd.Imm64)) == int64(bNd.Imm64) {
		imm := uint64(bNd.Imm64)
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
	if e.ir.Nodes[fNd.Arg0].Op.IsConst() {
		disp := int32(uint32(e.ir.Nodes[fNd.Arg0].Imm64) + fNd.Imm32)
		if isByte {
			a.CmpMemImm8(RBX, disp, byte(imm))
		} else {
			a.AluMI(7, RBX, disp, imm, w)
		}
		return
	}
	rAddr := e.loadGP(fNd.Arg0, RDX)
	rBase := RBX
	if fNd.Sub&irMemConstBaseFlag != 0 {
		rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
	}
	scale := fNd.MemScale()
	if isByte {
		a.CmpIdxScaledImm8(rBase, rAddr, scale, int32(fNd.Imm32), byte(imm))
	} else {
		a.AluMIIdxScaled(7, rBase, rAddr, scale, int32(fNd.Imm32), imm, w)
	}
}

func (e *irEmitter) emitIntCompareToFlags(v uint16) Cond {
	if e.cmpFlagVal == v {
		return e.cmpFlagCC
	}
	a := e.f.a
	nd := &e.ir.Nodes[v]
	var cc Cond
	switch nd.Op {
	case irF32Eq, irF32Ne, irF64Eq, irF64Ne:
		// Self-compare (x == x / x != x): PF=0 iff non-NaN (condNP), PF=1 iff NaN (condP).
		f64 := nd.Op == irF64Eq || nd.Op == irF64Ne
		r0 := e.loadFP(nd.Arg0, 0)
		e.emitUcomis(r0, r0, f64)
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.Op == irF32Eq || nd.Op == irF64Eq {
			cc = condNP
		} else {
			cc = condP
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	case irF32Gt, irF32Ge, irF64Gt, irF64Ge:
		f64 := nd.Op == irF64Gt || nd.Op == irF64Ge
		r0 := e.loadFP(nd.Arg0, 0)
		bNd := &e.ir.Nodes[nd.Arg1]
		if e.f.cpuHas(shared.AMD64AVX) && bNd.Op.IsConst() && bNd.PhysReg == t2.RegNone && bNd.Imm64 != 0 {
			site := a.VUcomiRipPlaceholder(r0, f64)
			e.recordFPConst(bNd.Imm64, f64, site)
		} else {
			r1 := e.loadFP(nd.Arg1, 1)
			e.emitUcomis(r0, r1, f64)
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.Op == irF32Gt || nd.Op == irF64Gt {
			cc = condA
		} else {
			cc = condAE
		}
		e.cmpFlagVal, e.cmpFlagCC = v, cc
		return cc
	case irF32Lt, irF32Le, irF64Lt, irF64Le:
		f64 := nd.Op == irF64Lt || nd.Op == irF64Le
		aNd := &e.ir.Nodes[nd.Arg0]
		if e.f.cpuHas(shared.AMD64AVX) && aNd.Op.IsConst() && aNd.PhysReg == t2.RegNone && aNd.Imm64 != 0 {
			r1 := e.loadFP(nd.Arg1, 0)
			site := a.VUcomiRipPlaceholder(r1, f64)
			e.recordFPConst(aNd.Imm64, f64, site)
		} else {
			r0 := e.loadFP(nd.Arg0, 0)
			r1 := e.loadFP(nd.Arg1, 1)
			e.emitUcomis(r1, r0, f64)
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
		if nd.Op == irF32Lt || nd.Op == irF64Lt {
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
		sub := nd.Sub &^ irMemFlagMask
		e.emitFusedLoadCmpImm(nd, 0, sub == irMemI64, sub == irMemI8U || sub == irMemI8S)
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal, e.cmpFlagCC = v, condNE
		return condNE
	case irI32Eqz:
		if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI32And {
			e.emitTestAnd(nd.Arg0, false)
		} else if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irLoad {
			fNd := &e.ir.Nodes[nd.Arg0]
			sub := fNd.Sub &^ irMemFlagMask
			e.emitFusedLoadCmpImm(fNd, 0, false, sub == irMemI8U || sub == irMemI8S)
			e.zfVal, e.zfSignValid = railIRNoVal, false
		} else if e.zfVal != nd.Arg0 || e.zfWidth {
			aNd := &e.ir.Nodes[nd.Arg0]
			if aNd.Op == irLoad && aNd.Remat && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
				ea := int32(uint64(uint32(e.ir.Nodes[aNd.Arg0].Imm64)) + uint64(aNd.Imm32))
				a.AluMI(7, RBX, ea, 0, false)
			} else if aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && !aNd.Remat && aNd.HomeSlot >= 0 && e.nodeAltHome(aNd).Kind == irAltNone && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
				a.AluMI(7, RSP, e.spillOff(aNd.HomeSlot), 0, false)
			} else {
				r := e.loadGP(nd.Arg0, RAX)
				a.TestSelf(r, false)
			}
			e.zfVal, e.zfWidth, e.zfSignValid = nd.Arg0, false, true
		}
		e.cmpFlagVal, e.cmpFlagCC = v, condE
		return condE
	case irI64Eqz:
		if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irI64And {
			e.emitTestAnd(nd.Arg0, true)
		} else if nd.Arg0 != railIRNoVal && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irLoad {
			fNd := &e.ir.Nodes[nd.Arg0]
			e.emitFusedLoadCmpImm(fNd, 0, true, false)
			e.zfVal, e.zfSignValid = railIRNoVal, false
		} else if e.zfVal != nd.Arg0 || !e.zfWidth {
			aNd := &e.ir.Nodes[nd.Arg0]
			if aNd.Op == irLoad && aNd.Remat && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
				ea := int32(uint64(uint32(e.ir.Nodes[aNd.Arg0].Imm64)) + uint64(aNd.Imm32))
				a.AluMI(7, RBX, ea, 0, true)
			} else if aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && !aNd.Remat && aNd.HomeSlot >= 0 && e.nodeAltHome(aNd).Kind == irAltNone && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
				a.AluMI(7, RSP, e.spillOff(aNd.HomeSlot), 0, true)
			} else {
				r := e.loadGP(nd.Arg0, RAX)
				a.TestSelf(r, true)
			}
			e.zfVal, e.zfWidth, e.zfSignValid = nd.Arg0, true, true
		}
		e.cmpFlagVal, e.cmpFlagCC = v, condE
		return condE
	}
	w := nd.Op >= irI64Eq && nd.Op <= irI64GeU
	op := nd.Op
	arg0, arg1 := nd.Arg0, nd.Arg1
	// Fuse (x & mask) == 0 / != 0 / == pow2 / != pow2 directly into TEST.
	if (e.fused[arg0] && (e.ir.Nodes[arg0].Op == irI32And || e.ir.Nodes[arg0].Op == irI64And)) ||
		(e.fused[arg1] && (e.ir.Nodes[arg1].Op == irI32And || e.ir.Nodes[arg1].Op == irI64And)) {
		andID, constID := arg0, arg1
		if e.fused[arg1] && (e.ir.Nodes[arg1].Op == irI32And || e.ir.Nodes[arg1].Op == irI64And) {
			andID, constID = arg1, arg0
		}
		e.emitTestAnd(andID, w)
		c := e.ir.Nodes[constID].Imm64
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
		fNd := &e.ir.Nodes[fID]
		oNd := &e.ir.Nodes[otherID]
		sub := fNd.Sub &^ irMemFlagMask
		isByte := sub == irMemI8U || sub == irMemI8S
		otherIsImm32 := (oNd.Op == irConstI32 && !w) || (oNd.Op == irConstI64 && w && int64(oNd.Imm64) >= -0x8000_0000 && int64(oNd.Imm64) <= 0x7FFF_FFFF)
		if isByte || otherIsImm32 {
			if !memOnLHS {
				op = swapIntCmpOp(op)
			}
			e.emitFusedLoadCmpImm(fNd, int32(oNd.Imm64), w, isByte)
		} else {
			if memOnLHS {
				op = swapIntCmpOp(op)
			}
			r0 := e.loadGP(otherID, RAX)
			if e.ir.Nodes[fNd.Arg0].Op.IsConst() {
				disp := int32(uint32(e.ir.Nodes[fNd.Arg0].Imm64) + fNd.Imm32)
				a.AluRM(0x3B, r0, RBX, disp, w)
			} else if fNd.Sub&irMemConstBaseFlag != 0 {
				rAddr := e.loadGP(fNd.Arg0, RDX)
				rBase := e.ir.Nodes[fNd.Arg2].PhysReg
				scale := fNd.MemScale()
				a.AluIdxScaled(0x3B, r0, Reg(rBase), rAddr, scale, int32(fNd.Imm32), w)
			} else {
				rAddr := e.loadGP(fNd.Arg0, RDX)
				scale := fNd.MemScale()
				if scale != 0 {
					a.AluIdxScaled(0x3B, r0, RBX, rAddr, scale, int32(fNd.Imm32), w)
				} else {
					a.AluIdx(0x3B, r0, RBX, rAddr, int32(fNd.Imm32), w)
				}
			}
		}
		e.zfVal, e.zfSignValid = railIRNoVal, false
	} else {
		aNd := &e.ir.Nodes[arg0]
		bNd := &e.ir.Nodes[arg1]
		// Swap constant LHS into RHS so CMP uses imm32 instead of materializing into RAX.
		if ((aNd.Op == irConstI32 && !w) || (aNd.Op == irConstI64 && w && int64(aNd.Imm64) >= -0x8000_0000 && int64(aNd.Imm64) <= 0x7FFF_FFFF)) && !bNd.Op.IsConst() {
			arg0, arg1 = arg1, arg0
			aNd, bNd = bNd, aNd
			op = swapIntCmpOp(op)
		}
		bIsImm32 := (bNd.Op == irConstI32 && !w) || (bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF)
		if bIsImm32 && arg0 != e.raxVal && arg0 != e.rdxVal &&
			((aNd.Op == irLoad && aNd.Remat) || (aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && !aNd.Remat && aNd.HomeSlot >= 0 && e.nodeAltHome(aNd).Kind == irAltNone)) {
			memBase, memOff := RSP, e.spillOff(aNd.HomeSlot)
			if aNd.Op == irLoad && aNd.Remat {
				memBase = RBX
				memOff = int32(uint64(uint32(e.ir.Nodes[aNd.Arg0].Imm64)) + uint64(aNd.Imm32))
			}
			if bNd.Imm64 == 0 {
				eqZero := op == irI32Eq || op == irI32Ne || op == irI64Eq || op == irI64Ne
				signZero := op == irI32LtS || op == irI32LeS || op == irI32GtS || op == irI32GeS || op == irI64LtS || op == irI64LeS || op == irI64GtS || op == irI64GeS
				if !((eqZero && e.zfVal == arg0 && e.zfWidth == w) || (signZero && e.zfVal == arg0 && e.zfWidth == w && e.zfSignValid)) {
					a.AluMI(7, memBase, memOff, 0, w)
					e.zfVal, e.zfWidth, e.zfSignValid = arg0, w, true
				}
			} else {
				a.AluMI(7, memBase, memOff, int32(bNd.Imm64), w)
				e.zfVal, e.zfSignValid = railIRNoVal, false
			}
		} else {
			r0 := e.loadGP(arg0, RAX)
			if bNd.Op == irConstI32 && !w {
				if bNd.Imm64 == 0 {
					eqZero := op == irI32Eq || op == irI32Ne
					signZero := op == irI32LtS || op == irI32LeS || op == irI32GtS || op == irI32GeS
					if !((eqZero && e.zfVal == arg0 && !e.zfWidth) || (signZero && e.zfVal == arg0 && !e.zfWidth && e.zfSignValid)) {
						a.TestSelf(r0, false)
						e.zfVal, e.zfWidth, e.zfSignValid = arg0, false, true
					}
				} else {
					a.AluRI(7, r0, int32(bNd.Imm64), false)
					e.zfVal, e.zfSignValid = railIRNoVal, false
				}
			} else if bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF {
				if bNd.Imm64 == 0 {
					eqZero := op == irI64Eq || op == irI64Ne
					signZero := op == irI64LtS || op == irI64LeS || op == irI64GtS || op == irI64GeS
					if !((eqZero && e.zfVal == arg0 && e.zfWidth) || (signZero && e.zfVal == arg0 && e.zfWidth && e.zfSignValid)) {
						a.TestSelf(r0, true)
						e.zfVal, e.zfWidth, e.zfSignValid = arg0, true, true
					}
				} else {
					a.AluRI(7, r0, int32(bNd.Imm64), true)
					e.zfVal, e.zfSignValid = railIRNoVal, false
				}
			} else if bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && arg1 != e.raxVal && arg1 != e.rdxVal {
				a.AluRM(0x3B, r0, RSP, e.spillOff(bNd.HomeSlot), w)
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
	nd := &e.ir.Nodes[nid]
	if nd.Dead || nd.Remat || e.fused[nid] || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop {
		return
	}
	if nd.Op != irSelect && !e.nodePreservesFlags(nid) {
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
	}
	if nd.Op != irGlobalGet && nd.Op != irGlobalSet {
		e.rdxGlobalsValid = false
	}
	a := e.f.a
	switch nd.Op {
	case irConstI32, irConstI64:
		if nd.Remat {
			return
		}
		d := e.destGP(nd, RAX)
		e.loadImmGP(d, nd.Imm64, nd.Op == irConstI64)
		e.commitGP(nd, d)
	case irConstF32, irConstF64:
		if nd.Remat {
			return
		}
		d := e.destFP(nd, 0)
		e.loadImmFP(d, nd.Imm64, nd.Op == irConstF64)
		e.commitFP(nd, d)
	case irCopy:
		dst := e.valLoc(nid)
		src := e.valLoc(nd.Arg0)
		e.emitSingleMove(dst, src, nd.Typ.IsFPBank())
	case irSpillGap:
		slot := int16(e.ir.NumSpillGP+e.ir.NumSpillFP) + int16(nd.Imm32)
		dst := irMoveLoc{kind: irLocSlot, slot: slot, typ: machineType(nd.Typ)}
		src := e.valLoc(nd.Arg0)
		e.emitSingleMove(dst, src, nd.Typ.IsFPBank())
	case irReloadGap:
		slot := int16(e.ir.NumSpillGP+e.ir.NumSpillFP) + int16(nd.Imm32)
		dst := e.valLoc(nid)
		src := irMoveLoc{kind: irLocSlot, slot: slot, typ: machineType(nd.Typ)}
		e.emitSingleMove(dst, src, nd.Typ.IsFPBank())
	case irUnreachable:
		e.f.trapAlways(trapUnreachable)

	case irThrow:
		coldEmitThrowHook(e, nd)
	case irHostBase:
		rA := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.LeaScaled(d, RBX, rA, 0, 0)
		e.commitGP(nd, d)
	case irHostConstBase:
		d := e.destGP(nd, RAX)
		if nd.Imm32 <= 0x7FFF_FFFF {
			a.LeaDisp(d, RBX, int32(nd.Imm32))
		} else {
			a.MovImm32(d, int32(nd.Imm32))
			a.Add64(d, RBX)
		}
		e.commitGP(nd, d)

	case irI32Add, irI64Add:
		w := nd.Op == irI64Add
		needOF := nd.NeedOF()
		if !needOF && !e.fused[nd.Arg1] && !e.fused[nd.Arg0] && e.tryEmitSpillRMW(nd, 0, 0x01, true, w) {
			return
		}
		d := e.destGP(nd, RAX)
		// Fuse ADD(x, SHL(y, 1/2/3)) into 1-instruction LEA d, [x + y*scale],
		// or ADD(x, Load([RBX + idx + disp])) into 1-instruction ADD d, [RBX + idx + disp].
		if e.fused[nd.Arg1] || e.fused[nd.Arg0] {
			fV, otherV := nd.Arg1, nd.Arg0
			if e.fused[nd.Arg0] {
				fV, otherV = nd.Arg0, nd.Arg1
			}
			fNd := &e.ir.Nodes[fV]
			if fNd.Op == irI32LtU || fNd.Op == irI64LtU || (w && fNd.Op == irI64ExtendI32U) {
				cmpID := fV
				if fNd.Op == irI64ExtendI32U {
					cmpID = fNd.Arg0
				}
				e.emitIntCompareToFlags(cmpID)
				rOther := e.loadGPNoFlags(otherV, RAX)
				if d != rOther {
					if w {
						a.MovReg64(d, rOther)
					} else {
						a.MovRegReg32(d, rOther)
					}
				}
				a.AluRI(2, d, 0, w) // ADC d, 0
				e.zfVal, e.zfSignValid, e.cmpFlagVal = railIRNoVal, false, railIRNoVal
				e.commitGP(nd, d)
				return
			}
			if fNd.Op == irSelect {
				var cc Cond
				if e.fused[fNd.Arg2] {
					cc = e.emitIntCompareToFlags(fNd.Arg2)
				} else if e.cmpFlagVal == fNd.Arg2 {
					cc = e.cmpFlagCC
				} else {
					if e.zfVal != fNd.Arg2 || e.zfWidth {
						rc := e.loadGP(fNd.Arg2, RAX)
						a.TestSelf(rc, false)
						e.zfVal, e.zfWidth, e.zfSignValid = fNd.Arg2, false, true
					}
					cc = condNE
					e.cmpFlagVal, e.cmpFlagCC = fNd.Arg2, cc
				}
				imm := int32(e.ir.Nodes[fNd.Arg0].Imm64)
				if imm == 0 {
					imm = int32(e.ir.Nodes[fNd.Arg1].Imm64)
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
			if fNd.Op == irLoad {
				otherNd := &e.ir.Nodes[otherV]
				if (!w && otherNd.Op == irConstI32) || (w && otherNd.Op == irConstI64 && int64(otherNd.Imm64) >= -0x8000_0000 && int64(otherNd.Imm64) <= 0x7FFF_FFFF) {
					rAddr := e.loadGP(fNd.Arg0, RDX)
					sz := 4
					if w {
						sz = 8
					}
					rBase := RBX
					if fNd.Sub&irMemConstBaseFlag != 0 {
						rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
					}
					a.LoadIdxScaled(d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), sz, false, w)
					imm := int32(otherNd.Imm64)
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
				rAddr := e.loadGP(fNd.Arg0, RDX)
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
				rBase := RBX
				if fNd.Sub&irMemConstBaseFlag != 0 {
					rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
				}
				a.AluIdxScaled(0x03, d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), w)
				e.zfVal, e.zfWidth = nid, w
				e.commitGP(nd, d)
				return
			}
			mask := uint64(31)
			if w {
				mask = 63
			}
			scale := uint8(e.ir.Nodes[fNd.Arg1].Imm64 & mask)
			otherNd := &e.ir.Nodes[otherV]
			if (!w && otherNd.Op == irConstI32) || (w && otherNd.Op == irConstI64 && int64(otherNd.Imm64) >= -0x8000_0000 && int64(otherNd.Imm64) <= 0x7FFF_FFFF) {
				rIdx := e.loadGP(fNd.Arg0, RDX)
				a.LeaIndexDispW(d, rIdx, scale, int32(otherNd.Imm64), w)
				e.commitGP(nd, d)
				return
			}
			rBase := e.loadGP(otherV, RAX)
			rIdx := e.loadGP(fNd.Arg0, RDX)
			a.LeaScaledW(d, rBase, rIdx, scale, 0, w)
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.Nodes[nd.Arg0]
		bNd := &e.ir.Nodes[nd.Arg1]
		// Use 3-address LEA when adding an encodable int32 immediate or two registers!
		if (bNd.Op == irConstI32 && !w) || (bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.Arg0, RAX)
			imm := int32(bNd.Imm64)
			if r0 == d {
				if imm == 1 {
					a.Inc(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm == -1 {
					a.Dec(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm != 0 || needOF {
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
		if bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && nd.Arg1 != e.raxVal && nd.Arg1 != e.rdxVal {
			loadDst := d
			if nd.Arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.Arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(0x03, d, RSP, e.spillOff(bNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && aNd.HomeSlot >= 0 && bNd.PhysReg != t2.RegNone && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
			if d != Reg(bNd.PhysReg) {
				if w {
					a.MovReg64(d, Reg(bNd.PhysReg))
				} else {
					a.MovRegReg32(d, Reg(bNd.PhysReg))
				}
			}
			a.AluRM(0x03, d, RSP, e.spillOff(aNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.Arg0, nd.Arg1
		if a1 == e.raxVal && a0 != e.raxVal {
			a0, a1 = a1, a0
		}
		r0 := e.loadGP(a0, RAX)
		r1 := e.loadGP(a1, RDX)
		if !needOF && d != r0 && d != r1 && e.ir.Nodes[a0].PhysReg != t2.RegNone && e.ir.Nodes[a1].PhysReg != t2.RegNone {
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
		w := nd.Op == irI64Sub
		needOF := nd.NeedOF()
		if e.fused[nd.Arg0] && e.fused[nd.Arg1] {
			srcX := e.ir.Nodes[nd.Arg1].Arg0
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
		if !needOF && !e.fused[nd.Arg1] && e.tryEmitSpillRMW(nd, 5, 0x29, false, w) {
			return
		}
		d := e.destGP(nd, RAX)
		if e.fused[nd.Arg1] {
			fNd := &e.ir.Nodes[nd.Arg1]
			if fNd.Op == irI32LtU || fNd.Op == irI64LtU || (w && fNd.Op == irI64ExtendI32U) {
				cmpID := nd.Arg1
				if fNd.Op == irI64ExtendI32U {
					cmpID = fNd.Arg0
				}
				e.emitIntCompareToFlags(cmpID)
				rOther := e.loadGPNoFlags(nd.Arg0, RAX)
				if d != rOther {
					if w {
						a.MovReg64(d, rOther)
					} else {
						a.MovRegReg32(d, rOther)
					}
				}
				a.AluRI(3, d, 0, w) // SBB d, 0
				e.zfVal, e.zfSignValid, e.cmpFlagVal = railIRNoVal, false, railIRNoVal
				e.commitGP(nd, d)
				return
			}
			rOther := e.loadGP(nd.Arg0, RAX)
			rAddr := e.loadGP(fNd.Arg0, RDX)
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
			rBase := RBX
			if fNd.Sub&irMemConstBaseFlag != 0 {
				rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
			}
			a.AluIdxScaled(0x2B, d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), w)
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.Nodes[nd.Arg0]
		if ((aNd.Op == irConstI32 && !w) || (aNd.Op == irConstI64 && w)) && aNd.Imm64 == 0 {
			r1 := e.loadGP(nd.Arg1, RAX)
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
		bNd := &e.ir.Nodes[nd.Arg1]
		if (bNd.Op == irConstI32 && !w) || (bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x7FFF_FFFF && int64(bNd.Imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.Arg0, RAX)
			imm := int32(bNd.Imm64)
			if r0 == d {
				if imm == 1 {
					a.Dec(d, w)
					e.zfVal, e.zfWidth = nid, w
				} else if imm != 0 || needOF {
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
		if bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && nd.Arg1 != e.raxVal && nd.Arg1 != e.rdxVal {
			loadDst := d
			if nd.Arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.Arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(0x2B, d, RSP, e.spillOff(bNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, RAX)
		r1 := e.loadGP(nd.Arg1, RDX)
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
		w := nd.Op == irI64Umulh
		if !w && nd.Arg1 != railIRNoVal {
			if cNd := &e.ir.Nodes[nd.Arg1]; cNd.Op == irConstI32 {
				mag := uint32(cNd.Imm64)
				sh := byte(32) + nd.Sub
				if mag > 0x7FFF_FFFF && (mag&1) == 0 {
					mag >>= 1
					sh--
				}
				if sh < 64 {
					r0 := e.loadGP(nd.Arg0, RAX)
					d := e.destGP(nd, RAX)
					srcOp := e.ir.Nodes[nd.Arg0].Op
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
		r1 := e.loadGP(nd.Arg1, RDX)
		if r1 == RAX {
			e.rdxVal = railIRNoVal
			a.MovReg64(RDX, RAX)
			r1 = RDX
		}
		r0 := e.loadGP(nd.Arg0, RAX)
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
		if nd.Sub > 0 {
			a.ShiftImm(5, RDX, nd.Sub, w)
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
		w := nd.Op == irI64Smulh
		if !w && nd.Arg1 != railIRNoVal {
			if cNd := &e.ir.Nodes[nd.Arg1]; cNd.Op == irConstI32 && nd.Sub < 32 {
				r0 := e.loadGP(nd.Arg0, RAX)
				d := e.destGP(nd, RAX)
				a.Movsxd(d, r0)
				a.ImulRRI(d, d, int32(cNd.Imm64), true)
				a.ShiftImm(7, d, byte(32)+nd.Sub, true)
				e.commitGP(nd, d)
				return
			}
		}
		r1 := e.loadGP(nd.Arg1, RDX)
		if r1 == RAX {
			e.rdxVal = railIRNoVal
			a.MovReg64(RDX, RAX)
			r1 = RDX
		}
		r0 := e.loadGP(nd.Arg0, RAX)
		if !w {
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			a.Movsxd(RAX, r0)
			a.Movsxd(RDX, r1)
			a.IMul(RAX, RDX, true)
			a.ShiftImm(7, RAX, byte(32)+nd.Sub, true)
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
		if nd.Sub > 0 {
			a.ShiftImm(7, RDX, nd.Sub, true)
		}
		d := e.destGP(nd, RDX)
		if d != RDX {
			a.MovReg64(d, RDX)
		}
		e.commitGP(nd, d)

	case irI32Mul, irI64Mul:
		w := nd.Op == irI64Mul
		d := e.destGP(nd, RAX)
		if e.fused[nd.Arg1] || e.fused[nd.Arg0] {
			fV, otherV := nd.Arg1, nd.Arg0
			if e.fused[nd.Arg0] {
				fV, otherV = nd.Arg0, nd.Arg1
			}
			fNd := &e.ir.Nodes[fV]
			rOther := e.loadGP(otherV, RAX)
			rAddr := e.loadGP(fNd.Arg0, RDX)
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
			rBase := RBX
			if fNd.Sub&irMemConstBaseFlag != 0 {
				rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
			}
			a.ImulIdxScaled(d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), w)
			e.commitGP(nd, d)
			return
		}
		bNd := &e.ir.Nodes[nd.Arg1]
		if (bNd.Op == irConstI32 && !w) || (bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.Arg0, RAX)
			c := int32(bNd.Imm64)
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
		aNd := &e.ir.Nodes[nd.Arg0]
		if bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && nd.Arg1 != e.raxVal && nd.Arg1 != e.rdxVal {
			r0 := e.loadGP(nd.Arg0, RAX)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.ImulRM(d, RSP, e.spillOff(bNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && aNd.HomeSlot >= 0 && bNd.PhysReg != t2.RegNone && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
			if d != Reg(bNd.PhysReg) {
				if w {
					a.MovReg64(d, Reg(bNd.PhysReg))
				} else {
					a.MovRegReg32(d, Reg(bNd.PhysReg))
				}
			}
			a.ImulRM(d, RSP, e.spillOff(aNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.Arg0, nd.Arg1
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
		w := nd.Op == irI64And || nd.Op == irI64Or || nd.Op == irI64Xor
		var rrOp, rmOp, riDigit byte
		switch nd.Op {
		case irI32And, irI64And:
			rrOp, rmOp, riDigit = 0x21, 0x23, 4
		case irI32Or, irI64Or:
			rrOp, rmOp, riDigit = 0x09, 0x0B, 1
		default:
			rrOp, rmOp, riDigit = 0x31, 0x33, 6
		}
		if !e.fused[nd.Arg1] && !e.fused[nd.Arg0] && e.tryEmitSpillRMW(nd, riDigit, rrOp, true, w) {
			return
		}
		d := e.destGP(nd, RAX)
		if e.fused[nd.Arg1] || e.fused[nd.Arg0] {
			fV, otherV := nd.Arg1, nd.Arg0
			if e.fused[nd.Arg0] {
				fV, otherV = nd.Arg0, nd.Arg1
			}
			fNd := &e.ir.Nodes[fV]
			if fNd.Op == irI32Xor || fNd.Op == irI64Xor {
				notSrc := fNd.Arg0
				if e.ir.Nodes[notSrc].Op.IsConst() {
					notSrc = fNd.Arg1
				}
				rNotSrc := e.loadGP(notSrc, RAX)
				rOther := e.loadGP(otherV, RDX)
				e.zfVal, e.zfSignValid = railIRNoVal, false
				e.cmpFlagVal = railIRNoVal
				a.Andn(d, rNotSrc, rOther, w)
				e.commitGP(nd, d)
				return
			}
			if fNd.Op == irI32Sub || fNd.Op == irI64Sub || fNd.Op == irI32Add || fNd.Op == irI64Add {
				rOther := e.loadGP(otherV, RAX)
				e.cmpFlagVal = railIRNoVal
				if nd.Op == irI32Xor || nd.Op == irI64Xor {
					e.zfVal, e.zfSignValid = railIRNoVal, false
					a.Blsmsk(d, rOther, w)
				} else if (fNd.Op == irI32Sub || fNd.Op == irI64Sub) && fNd.Arg1 == otherV {
					a.Blsi(d, rOther, w)
					e.zfVal, e.zfWidth, e.zfSignValid = nid, w, false
				} else {
					a.Blsr(d, rOther, w)
					e.zfVal, e.zfWidth, e.zfSignValid = nid, w, false
				}
				e.commitGP(nd, d)
				return
			}
			otherNd := &e.ir.Nodes[otherV]
			if (!w && otherNd.Op == irConstI32) || (w && otherNd.Op == irConstI64 && int64(otherNd.Imm64) >= -0x8000_0000 && int64(otherNd.Imm64) <= 0x7FFF_FFFF) {
				rAddr := e.loadGP(fNd.Arg0, RDX)
				sz := 4
				if w {
					sz = 8
				}
				rBase := RBX
				if fNd.Sub&irMemConstBaseFlag != 0 {
					rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
				}
				a.LoadIdxScaled(d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), sz, false, w)
				imm := int32(otherNd.Imm64)
				if (nd.Op == irI32And || nd.Op == irI64And) && uint32(imm) == 0xFF && (!w || otherNd.Imm64 == 0xFF) {
					a.Movzx8(d, d, false)
				} else if (nd.Op == irI32And || nd.Op == irI64And) && uint32(imm) == 0xFFFF && (!w || otherNd.Imm64 == 0xFFFF) {
					a.Movzx16(d, d, false)
				} else {
					a.AluRI(riDigit, d, imm, w)
					e.zfVal, e.zfWidth = nid, w
				}
				e.commitGP(nd, d)
				return
			}
			rOther := e.loadGP(otherV, RAX)
			rAddr := e.loadGP(fNd.Arg0, RDX)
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
			rBase := RBX
			if fNd.Sub&irMemConstBaseFlag != 0 {
				rBase = Reg(e.ir.Nodes[fNd.Arg2].PhysReg)
			}
			a.AluIdxScaled(rmOp, d, rBase, rAddr, fNd.MemScale(), int32(fNd.Imm32), w)
			e.commitGP(nd, d)
			return
		}
		aNd := &e.ir.Nodes[nd.Arg0]
		bNd := &e.ir.Nodes[nd.Arg1]
		if (nd.Op == irI32And || nd.Op == irI64And) && (bNd.Op == irConstI32 || bNd.Op == irConstI64) {
			maskVal := bNd.Imm64
			if !w {
				maskVal &= 0xFFFF_FFFF
			}
			if maskVal == 0xFF {
				r0 := e.loadGP(nd.Arg0, RAX)
				a.Movzx8(d, r0, false)
				e.commitGP(nd, d)
				return
			}
			if maskVal == 0xFFFF {
				r0 := e.loadGP(nd.Arg0, RAX)
				a.Movzx16(d, r0, false)
				e.commitGP(nd, d)
				return
			}
			if w && maskVal == 0xFFFF_FFFF {
				r0 := e.loadGP(nd.Arg0, RAX)
				a.MovRegReg32(d, r0)
				e.commitGP(nd, d)
				return
			}
		}
		if (bNd.Op == irConstI32 && !w) || (bNd.Op == irConstI64 && w && int64(bNd.Imm64) >= -0x8000_0000 && int64(bNd.Imm64) <= 0x7FFF_FFFF) {
			r0 := e.loadGP(nd.Arg0, RAX)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRI(riDigit, d, int32(bNd.Imm64), w)
			e.zfVal, e.zfWidth, e.zfSignValid = nid, w, true
			e.commitGP(nd, d)
			return
		}
		if bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && nd.Arg1 != e.raxVal && nd.Arg1 != e.rdxVal {
			loadDst := d
			if nd.Arg0 == e.raxVal {
				loadDst = RAX
			}
			r0 := e.loadGP(nd.Arg0, loadDst)
			if d != r0 {
				if w {
					a.MovReg64(d, r0)
				} else {
					a.MovRegReg32(d, r0)
				}
			}
			a.AluRM(rmOp, d, RSP, e.spillOff(bNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		if aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && aNd.HomeSlot >= 0 && bNd.PhysReg != t2.RegNone && nd.Arg0 != e.raxVal && nd.Arg0 != e.rdxVal {
			if d != Reg(bNd.PhysReg) {
				if w {
					a.MovReg64(d, Reg(bNd.PhysReg))
				} else {
					a.MovRegReg32(d, Reg(bNd.PhysReg))
				}
			}
			a.AluRM(rmOp, d, RSP, e.spillOff(aNd.HomeSlot), w)
			e.commitGP(nd, d)
			return
		}
		a0, a1 := nd.Arg0, nd.Arg1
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
		w := nd.Op >= irI64Shl && nd.Op <= irI64Rotr
		var digit byte
		switch nd.Op {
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
		bNd := &e.ir.Nodes[nd.Arg1]
		hasBMI2 := e.f.cpuHas(shared.AMD64BMI2)
		if bNd.Op == irConstI32 || bNd.Op == irConstI64 {
			r0 := e.loadGP(nd.Arg0, RAX)
			mask := uint64(31)
			if w {
				mask = 63
			}
			amt := byte(bNd.Imm64 & mask)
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
			r0 := e.loadGP(nd.Arg0, RAX)
			r1 := e.loadGP(nd.Arg1, RDX)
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
			r1 := e.loadGP(nd.Arg1, RCX)
			if r1 != RCX {
				a.MovRegReg32(RCX, r1)
			}
			r0 := e.loadGP(nd.Arg0, RAX)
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
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		if d != r0 {
			a.MovRegReg32(d, r0)
		}
		a.Bswap32(d)
		e.commitGP(nd, d)

	case irI64Bswap:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		if d != r0 {
			a.MovReg64(d, r0)
		}
		a.Bswap64(d)
		e.commitGP(nd, d)

	case irI32Clz, irI64Clz:
		w := nd.Op == irI64Clz
		r0 := e.loadGP(nd.Arg0, RAX)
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
		w := nd.Op == irI64Ctz
		r0 := e.loadGP(nd.Arg0, RAX)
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
		w := nd.Op == irI64Popcnt
		r0 := e.loadGP(nd.Arg0, RAX)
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
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		skipZeroExt := false
		if d == r0 {
			src := &e.ir.Nodes[nd.Arg0]
			switch src.Op {
			case irI64ExtendI32U:
				skipZeroExt = true
			case irI64ShrU:
				if src.Arg1 != railIRNoVal && e.ir.Nodes[src.Arg1].Op == irConstI64 && (e.ir.Nodes[src.Arg1].Imm64&63) >= 32 {
					skipZeroExt = true
				}
			case irI64Umulh:
				if (src.Arg0 != railIRNoVal && e.ir.Nodes[src.Arg0].Op == irI64ExtendI32U) ||
					(src.Arg1 != railIRNoVal && e.ir.Nodes[src.Arg1].Op == irI64ExtendI32U) {
					skipZeroExt = true
				}
			}
		}
		if !skipZeroExt {
			a.MovRegReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI64ExtendI32S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsxd(d, r0)
		e.commitGP(nd, d)
	case irI64ExtendI32U:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		srcOp := e.ir.Nodes[nd.Arg0].Op
		if d != r0 || srcOp == irParam || srcOp == irPhi || srcOp == irGlobalGet || srcOp == irCall || srcOp == irCallIndirect || srcOp == irCopy || srcOp == irI32Smulh {
			a.MovRegReg32(d, r0)
		}
		e.commitGP(nd, d)
	case irI32Extend8S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx8(d, r0, false)
		e.commitGP(nd, d)
	case irI32Extend16S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx16(d, r0, false)
		e.commitGP(nd, d)
	case irI64Extend8S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx8(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend16S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsx16(d, r0, true)
		e.commitGP(nd, d)
	case irI64Extend32S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Movsxd(d, r0)
		e.commitGP(nd, d)

	case irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div:
		f64 := nd.Typ == t2.MtF64
		var sseOp byte
		comm := false
		switch nd.Op {
		case irF32Add, irF64Add:
			sseOp, comm = 0x58, true
		case irF32Sub, irF64Sub:
			sseOp = 0x5C
		case irF32Mul, irF64Mul:
			sseOp, comm = 0x59, true
		default:
			sseOp = 0x5E
		}
		aNd := &e.ir.Nodes[nd.Arg0]
		bNd := &e.ir.Nodes[nd.Arg1]
		aSpilled := aNd.PhysReg == t2.RegNone && !aNd.Op.IsConst() && aNd.HomeSlot >= 0 && nd.Arg0 != e.xmm0Val && nd.Arg0 != e.xmm1Val
		bSpilled := bNd.PhysReg == t2.RegNone && !bNd.Op.IsConst() && bNd.HomeSlot >= 0 && nd.Arg1 != e.xmm0Val && nd.Arg1 != e.xmm1Val
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			if e.fused[nd.Arg1] || (comm && e.fused[nd.Arg0]) {
				loadID, otherID := nd.Arg1, nd.Arg0
				if comm && e.fused[nd.Arg0] {
					loadID, otherID = nd.Arg0, nd.Arg1
				}
				ln := &e.ir.Nodes[loadID]
				rOther := e.loadFP(otherID, 0)
				rAddr := e.loadGP(ln.Arg0, RAX)
				rBase := RBX
				if ln.Sub&irMemConstBaseFlag != 0 {
					rBase = Reg(e.ir.Nodes[ln.Arg2].PhysReg)
				}
				a.VFMemIdxScaled(sseOp, d, rOther, rBase, rAddr, ln.MemScale(), int32(ln.Imm32), f64)
			} else if bNd.Op.IsConst() && bNd.PhysReg == t2.RegNone && bNd.Imm64 != 0 {
				r0 := e.loadFP(nd.Arg0, 0)
				site := a.VFMemRipPlaceholder(sseOp, d, r0, f64)
				e.recordFPConst(bNd.Imm64, f64, site)
			} else if comm && aNd.Op.IsConst() && aNd.PhysReg == t2.RegNone && aNd.Imm64 != 0 {
				r1 := e.loadFP(nd.Arg1, 0)
				site := a.VFMemRipPlaceholder(sseOp, d, r1, f64)
				e.recordFPConst(aNd.Imm64, f64, site)
			} else if nd.Arg0 == nd.Arg1 {
				r0 := e.loadFP(nd.Arg0, 0)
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
				r0 := e.loadFP(nd.Arg0, 0)
				a.VFMemDisp(sseOp, d, r0, RSP, e.spillOff(bNd.HomeSlot), f64)
			} else if comm && aSpilled {
				r1 := e.loadFP(nd.Arg1, 0)
				a.VFMemDisp(sseOp, d, r1, RSP, e.spillOff(aNd.HomeSlot), f64)
			} else {
				var r0, r1 Reg
				if bNd.PhysReg == t2.RegNone && e.xmm0Val == nd.Arg1 && nd.Arg0 != nd.Arg1 {
					r1 = e.loadFP(nd.Arg1, 0)
					r0 = e.loadFP(nd.Arg0, 1)
				} else {
					r0 = e.loadFP(nd.Arg0, 0)
					r1 = e.loadFP(nd.Arg1, 1)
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
				r0 := e.loadFP(nd.Arg0, 0)
				if d != r0 {
					a.FMov(d, r0, f64)
				}
				a.FMemDisp(sseOp, d, RSP, e.spillOff(bNd.HomeSlot), f64)
			} else if comm && aSpilled {
				r1 := e.loadFP(nd.Arg1, 0)
				if d != r1 {
					a.FMov(d, r1, f64)
				}
				a.FMemDisp(sseOp, d, RSP, e.spillOff(aNd.HomeSlot), f64)
			} else {
				var r0, r1 Reg
				if nd.Arg0 == nd.Arg1 {
					r0 = e.loadFP(nd.Arg0, 0)
					r1 = r0
				} else if bNd.PhysReg == t2.RegNone && e.xmm0Val == nd.Arg1 {
					a.FMov(1, 0, f64)
					e.xmm1Val = nd.Arg1
					e.xmm1Mask = 0
					r1 = 1
					r0 = e.loadFP(nd.Arg0, 0)
				} else {
					r0 = e.loadFP(nd.Arg0, 0)
					r1 = e.loadFP(nd.Arg1, 1)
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
		f64 := nd.Op == irF64Min || nd.Op == irF64Max
		isMax := nd.Op == irF32Max || nd.Op == irF64Max
		constFinNonZero := func(id uint16) bool {
			cn := &e.ir.Nodes[id]
			if !f64 && cn.Op == irConstF32 {
				bits := uint32(cn.Imm64)
				exp := (bits >> 23) & 0xFF
				return (bits&0x7FFFFFFF) != 0 && exp != 0xFF
			}
			if f64 && cn.Op == irConstF64 {
				bits := cn.Imm64
				exp := (bits >> 52) & 0x7FF
				return (bits&0x7FFFFFFFFFFFFFFF) != 0 && exp != 0x7FF
			}
			return false
		}
		if e.f.cpuHas(shared.AMD64AVX) && (constFinNonZero(nd.Arg0) || constFinNonZero(nd.Arg1)) {
			cArg, xArg := nd.Arg0, nd.Arg1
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
		r0 := e.loadFP(nd.Arg0, 0)
		r1 := e.loadFP(nd.Arg1, 1)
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
		f64 := nd.Op == irF64Sqrt
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VFSqrt(d, r0, r0, f64)
		} else {
			a.FSqrt(d, r0, f64)
		}
		e.commitFP(nd, d)

	case irF32Abs, irF64Abs:
		f64 := nd.Op == irF64Abs
		r0 := e.loadFP(nd.Arg0, 0)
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
		f64 := nd.Op == irF64Neg
		r0 := e.loadFP(nd.Arg0, 0)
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
		f64 := nd.Op == irF64Copysign
		r0 := e.loadFP(nd.Arg0, 0)
		r1 := e.loadFP(nd.Arg1, 1)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) && (r0 != 0 || r1 != 1) {
			signMask := uint64(0x8000_0000)
			if f64 {
				signMask = 0x8000_0000_0000_0000
			}
			if r1 != 1 {
				site := a.VMovsRipPlaceholder(1, f64)
				e.recordFPConst(signMask, f64, site)
				a.VPandn(0, 1, r0)
				a.VPand(1, 1, r1)
				a.VPor(d, 0, 1)
			} else {
				site := a.VMovsRipPlaceholder(0, f64)
				e.recordFPConst(signMask, f64, site)
				a.VPand(1, 0, r1)
				a.VPandn(0, 0, r0)
				a.VPor(d, 0, 1)
			}
			e.xmm0Val = railIRNoVal
			e.xmm1Val = railIRNoVal
			e.xmm1Mask = 0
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
		f64 := nd.Typ == t2.MtF64
		var mode byte
		switch nd.Op {
		case irF32Nearest, irF64Nearest:
			mode = 0x08
		case irF32Floor, irF64Floor:
			mode = 0x09
		case irF32Ceil, irF64Ceil:
			mode = 0x0A
		default:
			mode = 0x0B
		}
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VRound(d, r0, f64, mode)
		} else {
			a.Round(d, r0, f64, mode)
		}
		e.commitFP(nd, d)

	case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
		irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
		f64 := nd.Op >= irF64Eq
		emitCmp := func(lhsID, rhsID uint16) {
			rNd := &e.ir.Nodes[rhsID]
			if e.f.cpuHas(shared.AMD64AVX) && rNd.Op.IsConst() && rNd.PhysReg == t2.RegNone && rNd.Imm64 != 0 {
				r0 := e.loadFP(lhsID, 0)
				site := a.VUcomiRipPlaceholder(r0, f64)
				e.recordFPConst(rNd.Imm64, f64, site)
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
		switch nd.Op {
		case irF32Eq, irF64Eq:
			if nd.Arg0 == nd.Arg1 {
				r0 := e.loadFP(nd.Arg0, 0)
				e.emitUcomis(r0, r0, f64)
				if !flagsOnly {
					a.SetccReg(condNP, d)
				}
				e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condNP
			} else {
				emitCmp(nd.Arg0, nd.Arg1)
				a.SetccAL(condE)
				a.MovImm32(RDX, 0)
				a.Cmovcc(condP, RAX, RDX, false)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
		case irF32Ne, irF64Ne:
			if nd.Arg0 == nd.Arg1 {
				r0 := e.loadFP(nd.Arg0, 0)
				e.emitUcomis(r0, r0, f64)
				if !flagsOnly {
					a.SetccReg(condP, d)
				}
				e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condP
			} else {
				emitCmp(nd.Arg0, nd.Arg1)
				a.SetccAL(condNE)
				a.MovImm32(RDX, 1)
				a.Cmovcc(condP, RAX, RDX, false)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
		case irF32Gt, irF64Gt:
			emitCmp(nd.Arg0, nd.Arg1)
			if !flagsOnly {
				a.SetccAL(condA)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condA
		case irF32Ge, irF64Ge:
			emitCmp(nd.Arg0, nd.Arg1)
			if !flagsOnly {
				a.SetccAL(condAE)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condAE
		case irF32Lt, irF64Lt:
			emitCmp(nd.Arg1, nd.Arg0)
			if !flagsOnly {
				a.SetccAL(condA)
				if d != RAX {
					a.MovRegReg32(d, RAX)
				}
			}
			e.cmpFlagVal, e.cmpFlagCC = e.curEmitNode, condA
		case irF32Le, irF64Le:
			emitCmp(nd.Arg1, nd.Arg0)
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
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtss2sd(d, r0, r0)
		} else {
			a.Cvtss2sd(d, r0)
		}
		e.commitFP(nd, d)
	case irF32DemoteF64:
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destFP(nd, 0)
		if e.f.cpuHas(shared.AMD64AVX) {
			a.VCvtsd2ss(d, r0, r0)
		} else {
			a.Cvtsd2ss(d, r0)
		}
		e.commitFP(nd, d)
	case irF32ConvertI32S, irF64ConvertI32S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, r0, nd.Op == irF64ConvertI32S, false)
		e.commitFP(nd, d)
	case irF32ConvertI32U, irF64ConvertI32U:
		r0 := e.loadGP(nd.Arg0, RAX)
		a.MovRegReg32(RAX, r0) // zero-extend to 64-bit
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, RAX, nd.Op == irF64ConvertI32U, true)
		e.commitFP(nd, d)
	case irF32ConvertI64S, irF64ConvertI64S:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destFP(nd, 0)
		e.emitCvtsi2f(d, r0, nd.Op == irF64ConvertI64S, true)
		e.commitFP(nd, d)
	case irF32ConvertI64U, irF64ConvertI64U:
		isF64 := nd.Op == irF64ConvertI64U
		r0 := e.loadGP(nd.Arg0, RAX)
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
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		a.MovXmmToGpr(d, r0, nd.Op == irI64ReinterpretF64)
		e.commitGP(nd, d)
	case irF32ReinterpretI32, irF64ReinterpretI64:
		r0 := e.loadGP(nd.Arg0, RAX)
		d := e.destFP(nd, 0)
		a.MovGprToXmm(d, r0, nd.Op == irF64ReinterpretI64)
		e.commitFP(nd, d)

	case irSelect:
		// Branchless AVX FP select:
		// 1) Exact IEEE-754 min/max: select(a, b, a < b) -> VMIN, select(a, b, a > b) -> VMAX,
		//    select(b, a, a < b) -> VMAX(b, a), select(b, a, a > b) -> VMIN(b, a).
		//    Valid even when cond has multiple uses (e.g. argmax/argmin: best + idx) because
		//    a and b are operands of nd itself and VMIN/VMAX preserves EFLAGS for sibling selects!
		// 2) General FP-compare select: VCMPSS/VCMPSD + VBLENDVPS/VBLENDVPD (zero branch mispredicts!).
		if nd.Typ.IsFloat() && e.f.cpuHas(shared.AMD64AVX) && nd.Arg2 != railIRNoVal {
			cnd := &e.ir.Nodes[nd.Arg2]
			isF64 := nd.Typ == t2.MtF64
			cmpF64 := cnd.Op >= irF64Eq && cnd.Op <= irF64Ge
			if !cnd.Dead && cnd.Op.IsOrderedFloatCompare() && cmpF64 == isF64 &&
				!e.fused[cnd.Arg0] && !e.fused[cnd.Arg1] {
				d := e.destFP(nd, 0)
				isLt := cnd.Op == irF32Lt || cnd.Op == irF64Lt
				isGt := cnd.Op == irF32Gt || cnd.Op == irF64Gt
				if isLt && nd.Arg0 == cnd.Arg0 && nd.Arg1 == cnd.Arg1 {
					rA := e.loadFP(cnd.Arg0, 0)
					rB := e.loadFP(cnd.Arg1, 1)
					a.VFMin(d, rA, rB, isF64)
					e.commitFP(nd, d)
					return
				}
				if isGt && nd.Arg0 == cnd.Arg0 && nd.Arg1 == cnd.Arg1 {
					rA := e.loadFP(cnd.Arg0, 0)
					rB := e.loadFP(cnd.Arg1, 1)
					a.VFMax(d, rA, rB, isF64)
					e.commitFP(nd, d)
					return
				}
				if isLt && nd.Arg0 == cnd.Arg1 && nd.Arg1 == cnd.Arg0 {
					rB := e.loadFP(cnd.Arg1, 0)
					rA := e.loadFP(cnd.Arg0, 1)
					a.VFMax(d, rB, rA, isF64)
					e.commitFP(nd, d)
					return
				}
				if isGt && nd.Arg0 == cnd.Arg1 && nd.Arg1 == cnd.Arg0 {
					rB := e.loadFP(cnd.Arg1, 0)
					rA := e.loadFP(cnd.Arg0, 1)
					a.VFMin(d, rB, rA, isF64)
					e.commitFP(nd, d)
					return
				}
				// General ordered FP compare -> VCMPSS/VCMPSD xmm0, a, b, imm + VBLENDVPS/VBLENDVPD.
				// Safe whenever at least one of (arg0, arg1) is in a register OR dest d >= 2
				// (so d can stage arg0 while XMM0 holds the mask and XMM1 stages arg1).
				tReg := e.ir.Nodes[nd.Arg0].PhysReg
				fReg := e.ir.Nodes[nd.Arg1].PhysReg
				if e.fused[nd.Arg2] && e.useCount[nd.Arg2] == 1 && (Reg(tReg) != regNone || Reg(fReg) != regNone || (d != 0 && d != 1)) {
					var imm byte
					switch cnd.Op {
					case irF32Lt, irF64Lt:
						imm = 1 // LT_OS
					case irF32Le, irF64Le:
						imm = 2 // LE_OS
					case irF32Ge, irF64Ge:
						imm = 13 // GE_OQ
					case irF32Gt, irF64Gt:
						imm = 14 // GT_OQ
					}
					rA := e.loadFP(cnd.Arg0, 0)
					rB := e.loadFP(cnd.Arg1, 1)
					a.VFCmpS(0, rA, rB, isF64, imm)
					rT := tReg
					if Reg(rT) == regNone {
						if Reg(fReg) == regNone {
							rT = t2.Reg(e.loadFP(nd.Arg0, d))
						} else {
							rT = t2.Reg(e.loadFP(nd.Arg0, 1))
						}
					}
					rF := fReg
					if Reg(rF) == regNone {
						rF = t2.Reg(e.loadFP(nd.Arg1, 1))
					}
					a.VBlendV(d, Reg(rF), Reg(rT), 0, isF64)
					e.commitFP(nd, d)
					return
				}
			}
		}
		// Fused compound integer select:
		//   select(T, F, and(c0, c1)) -> cmp0; mov tmp, T; cmov!cc0 tmp, F; cmp1; cmov!cc1 / cmovcc1
		//   select(T, F, or(c0, c1))  -> cmp0; mov tmp, F; cmovcc0  tmp, T; cmp1; cmovcc1  / cmov!cc1
		// Eliminates setcc + movzx + setcc + movzx + test in favor of two direct CMOVs.
		if !nd.Typ.IsFPBank() && nd.Arg2 != railIRNoVal && e.fused[nd.Arg2] {
			cnd := &e.ir.Nodes[nd.Arg2]
			if (cnd.Op == irI32And || cnd.Op == irI32Or) && e.fused[cnd.Arg0] && e.fused[cnd.Arg1] {
				w := nd.Typ == t2.MtI64
				d := nd.PhysReg
				c0, c1 := cnd.Arg0, cnd.Arg1
				loadIntoNoFlags := func(valID uint16, dst Reg) {
					vn := &e.ir.Nodes[valID]
					if Reg(vn.PhysReg) == dst {
						return
					}
					if !w && vn.Op == irConstI32 {
						a.MovImm32(dst, int32(vn.Imm64))
					} else if w && vn.Op == irConstI64 {
						a.MovImm64(dst, vn.Imm64)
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
				if cnd.Op == irI32And {
					if d == e.ir.Nodes[nd.Arg1].PhysReg {
						// d already holds F; use RDX for intermediate and update d last.
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.Arg0, RDX)
						a.Cmovcc(invertCond(cc0), RDX, Reg(d), w)
						e.rdxVal = railIRNoVal
						e.raxVal = railIRNoVal
						cc1 := e.emitIntCompareToFlags(c1)
						a.Cmovcc(cc1, Reg(d), RDX, w)
					} else {
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.Arg0, Reg(d))
						rF := e.loadGPNoFlags(nd.Arg1, RAX)
						a.Cmovcc(invertCond(cc0), Reg(d), rF, w)
						cc1 := e.emitIntCompareToFlags(c1)
						rF = e.loadGPNoFlags(nd.Arg1, RAX)
						a.Cmovcc(invertCond(cc1), Reg(d), rF, w)
					}
				} else {
					if d == e.ir.Nodes[nd.Arg0].PhysReg {
						// d already holds T; use RDX for intermediate and update d last.
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.Arg1, RDX)
						a.Cmovcc(cc0, RDX, Reg(d), w)
						e.rdxVal = railIRNoVal
						e.raxVal = railIRNoVal
						cc1 := e.emitIntCompareToFlags(c1)
						a.Cmovcc(invertCond(cc1), Reg(d), RDX, w)
					} else {
						cc0 := e.emitIntCompareToFlags(c0)
						loadIntoNoFlags(nd.Arg1, Reg(d))
						rT := e.loadGPNoFlags(nd.Arg0, RAX)
						a.Cmovcc(cc0, Reg(d), rT, w)
						cc1 := e.emitIntCompareToFlags(c1)
						rT = e.loadGPNoFlags(nd.Arg0, RAX)
						a.Cmovcc(cc1, Reg(d), rT, w)
					}
				}
				e.commitGP(nd, Reg(d))
				return
			}
		}
		var cc Cond
		if e.fused[nd.Arg2] {
			cc = e.emitIntCompareToFlags(nd.Arg2)
		} else if e.cmpFlagVal == nd.Arg2 {
			cc = e.cmpFlagCC
		} else {
			if e.zfVal != nd.Arg2 || e.zfWidth {
				rc := e.loadGP(nd.Arg2, RAX)
				a.TestSelf(rc, false)
				e.zfVal, e.zfWidth, e.zfSignValid = nd.Arg2, false, true
			}
			cc = condNE
			e.cmpFlagVal, e.cmpFlagCC = nd.Arg2, cc
		}
		if nd.Typ.IsFPBank() {
			rT := e.loadFP(nd.Arg0, 0)
			rF := e.loadFP(nd.Arg1, 1)
			d := e.destFP(nd, 0)
			movFP := func(dst, src Reg) {
				if nd.Typ == t2.MtV128 {
					e.f.mov128(dst, src)
				} else {
					e.emitFMov(dst, src, nd.Typ == t2.MtF64)
				}
			}
			if d == rF {
				skip := a.JccPlaceholder(invertCond(cc))
				movFP(d, rT)
				a.PatchRel32(skip, a.Len())
			} else {
				if d != rT {
					movFP(d, rT)
				}
				skip := a.JccPlaceholder(cc)
				movFP(d, rF)
				a.PatchRel32(skip, a.Len())
			}
			e.commitFP(nd, d)
		} else {
			w := nd.Typ == t2.MtI64
			d := e.destGP(nd, RAX)
			tNd := &e.ir.Nodes[nd.Arg0]
			fNd := &e.ir.Nodes[nd.Arg1]
			fIsImm32 := (!w && fNd.Op == irConstI32) || (w && fNd.Op == irConstI64 && int64(fNd.Imm64) >= -0x8000_0000 && int64(fNd.Imm64) <= 0x7FFF_FFFF)
			tIsImm32 := (!w && tNd.Op == irConstI32) || (w && tNd.Op == irConstI64 && int64(tNd.Imm64) >= -0x8000_0000 && int64(tNd.Imm64) <= 0x7FFF_FFFF)
			if fIsImm32 && (Reg(tNd.PhysReg) != d || tNd.PhysReg == t2.RegNone) && d != RAX {
				rT := e.loadGPNoFlags(nd.Arg0, RAX)
				if d == rT {
					rF := e.loadGPNoFlags(nd.Arg1, RDX)
					a.Cmovcc(invertCond(cc), d, rF, w)
				} else {
					if w {
						a.MovImm64(d, fNd.Imm64)
					} else {
						a.MovImm32(d, int32(fNd.Imm64))
					}
					a.Cmovcc(cc, d, rT, w)
				}
			} else if tIsImm32 && (Reg(fNd.PhysReg) != d || fNd.PhysReg == t2.RegNone) && d != RAX {
				rF := e.loadGPNoFlags(nd.Arg1, RAX)
				if d == rF {
					rT := e.loadGPNoFlags(nd.Arg0, RDX)
					a.Cmovcc(cc, d, rT, w)
				} else {
					if w {
						a.MovImm64(d, tNd.Imm64)
					} else {
						a.MovImm32(d, int32(tNd.Imm64))
					}
					a.Cmovcc(invertCond(cc), d, rF, w)
				}
			} else {
				rT := e.loadGPNoFlags(nd.Arg0, RAX)
				rF := e.loadGPNoFlags(nd.Arg1, RDX)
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
		if reg, ok := e.modGlobalRegOf(nd.Imm32); ok {
			d := e.destGP(nd, RAX)
			if d != reg {
				if nd.Typ == t2.MtI64 {
					a.MovReg64(d, reg)
				} else {
					a.MovRegReg32(d, reg)
				}
			}
			e.commitGP(nd, d)
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
			if !e.rdxGlobalsValid {
				e.rdxVal = railIRNoVal
				a.Load64(RDX, RBX, -int32(offGlobalsPtr))
				e.rdxGlobalsValid = true
			}
			if nd.Typ.IsFloat() {
				d := e.destFP(nd, 0)
				a.FLoadDisp(d, RDX, directOff, nd.Typ == t2.MtF64)
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, RAX)
				if nd.Typ == t2.MtI64 {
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
		a.Load64(RAX, RAX, int32(nd.Imm32)*8)
		if nd.Typ.IsFloat() {
			d := e.destFP(nd, 0)
			a.FLoadDisp(d, RAX, 0, nd.Typ == t2.MtF64)
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			if nd.Typ == t2.MtI64 {
				a.Load64(d, RAX, 0)
			} else {
				a.Load32(d, RAX, 0)
			}
			e.commitGP(nd, d)
		}

	case irGlobalSet:
		if nd.Sub == 2 {
			// v6 GC reference global write with SATB/dirty-global write barrier.
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			a.Load64(RDX, RBX, -int32(offGlobalsPtr))
			if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
				if directOff != 0 {
					a.LeaDisp(RDX, RDX, directOff)
				}
			} else {
				a.Load64(RDX, RDX, int32(nd.Imm32)*8)
			}
			e.f.emitV6GlobalSetBarrier(RDX)
			r := e.loadGP(nd.Arg0, RAX)
			a.Store64(RDX, 0, r)
			return
		}
		if reg, ok := e.modGlobalRegOf(nd.Imm32); ok {
			r := e.loadGP(nd.Arg0, RAX)
			if r != reg {
				if e.ir.Nodes[nd.Arg0].Typ == t2.MtI64 {
					a.MovReg64(reg, r)
				} else {
					a.MovRegReg32(reg, r)
				}
			}
			return
		}
		if directOff, ok := irLocalGlobalCellOffset(e.f.m, nd.Imm32); ok {
			if !e.rdxGlobalsValid {
				e.rdxVal = railIRNoVal
				a.Load64(RDX, RBX, -int32(offGlobalsPtr))
				e.rdxGlobalsValid = true
			}
			vNd := &e.ir.Nodes[nd.Arg0]
			if vNd.Typ.IsFloat() {
				r := e.loadFP(nd.Arg0, 0)
				a.FStoreDisp(RDX, directOff, r, vNd.Typ == t2.MtF64)
			} else if vNd.Op == irConstI32 {
				a.StoreImm32Mem(RDX, directOff, int32(vNd.Imm64))
			} else {
				r := e.loadGP(nd.Arg0, RAX)
				if vNd.Typ == t2.MtI64 {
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
		a.Load64(RDX, RDX, int32(nd.Imm32)*8)
		vNd := &e.ir.Nodes[nd.Arg0]
		if vNd.Typ.IsFloat() {
			r := e.loadFP(nd.Arg0, 0)
			a.FStoreDisp(RDX, 0, r, vNd.Typ == t2.MtF64)
		} else if vNd.Op == irConstI32 {
			a.StoreImm32Mem(RDX, 0, int32(vNd.Imm64))
		} else {
			r := e.loadGP(nd.Arg0, RAX)
			if vNd.Typ == t2.MtI64 {
				a.Store64(RDX, 0, r)
			} else {
				a.Store32(RDX, 0, r)
			}
		}

	case irMemSize:
		d := e.destGP(nd, RAX)
		a.Load32(d, RBX, -int32(bdCurPages))
		e.commitGP(nd, d)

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

	case irTableGet, irTableSet, irMemGrow, irConstV128, irV128Unary, irV128Binary, irV128Ternary,
		irMemCopy, irMemFill,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6BoundsCheck,
		irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ElemAddr,
		irGCV6StructAlloc, irGCV6ArrayAlloc,
		irGCV6RefTest, irGCV6RefCast, irGCV6TypeHeader, irGCV6RefFunc:
		coldEmitNodeHook(e, nid, nd)
	}
}

func (e *irEmitter) emitTrunc(nd *irNode) {
	a := e.f.a
	f64src := nd.Op == irI32TruncF64S || nd.Op == irI32TruncF64U ||
		nd.Op == irI64TruncF64S || nd.Op == irI64TruncF64U
	dstWide := nd.Op >= irI64TruncF32S
	signed := nd.Op == irI32TruncF32S || nd.Op == irI32TruncF64S ||
		nd.Op == irI64TruncF32S || nd.Op == irI64TruncF64S

	x := e.loadFP(nd.Arg0, 0)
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
	f64src := nd.Op == irI32TruncSatF64S || nd.Op == irI32TruncSatF64U ||
		nd.Op == irI64TruncSatF64S || nd.Op == irI64TruncSatF64U
	dstWide := nd.Op >= irI64TruncSatF32S
	signed := nd.Op == irI32TruncSatF32S || nd.Op == irI32TruncSatF64S ||
		nd.Op == irI64TruncSatF32S || nd.Op == irI64TruncSatF64S

	x := e.loadFP(nd.Arg0, 0)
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
	w := nd.Op == irI64MulDivCheck
	inv := nd.Sub&1 != 0
	nonZero := nd.Sub&2 != 0

	rA := e.loadGP(nd.Arg0, RAX)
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
	rB := e.ir.Nodes[nd.Arg1].PhysReg
	if Reg(rB) == regNone {
		rB = t2.Reg(e.loadGP(nd.Arg1, RDX))
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	a.IMulHigh(Reg(rB), w)

	d := e.destGP(nd, RAX)
	noOvf := a.JccPlaceholder(condNO)
	// Cold overflow path: RAX holds p = a*b; trap iff a == -1 && p == INT_MIN.
	aReg := e.ir.Nodes[nd.Arg0].PhysReg
	if Reg(aReg) == regNone {
		aReg = t2.Reg(e.loadGP(nd.Arg0, RDX))
	}
	a.AluRI(7, Reg(aReg), -1, w)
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
	w := nd.Typ == t2.MtI64
	signed := nd.Op == irI32DivS || nd.Op == irI32RemS || nd.Op == irI64DivS || nd.Op == irI64RemS
	wantRem := nd.Op == irI32RemS || nd.Op == irI32RemU || nd.Op == irI64RemS || nd.Op == irI64RemU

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
	if bNd := &e.ir.Nodes[nd.Arg1]; bNd.Op == irConstI32 && !w {
		if !signed && uint32(bNd.Imm64) >= 2 {
			c32 := uint32(bNd.Imm64)
			r0 := e.loadGP(nd.Arg0, RDX)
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
							r0 = e.loadGP(nd.Arg0, RDX)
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
					r0 = e.loadGP(nd.Arg0, RDX)
					e.rdxVal = railIRNoVal
					a.AluRR(0x29, RDX, RAX, false) // RDX = r0 - t
					a.ShiftImm(5, RDX, 1, false)
					a.AluRR(0x01, RAX, RDX, false)
					if sh > 0 {
						a.ShiftImm(5, RAX, byte(sh), false)
					}
					if wantRem {
						r0 = e.loadGP(nd.Arg0, RDX)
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
		sc32 := int32(bNd.Imm64)
		if signed && sc32 != 0 && sc32 != 1 && sc32 != -1 && sc32 != -0x80000000 {
			r0 := e.loadGP(nd.Arg0, RDX)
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
					r0 = e.loadGP(nd.Arg0, RDX)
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
	} else if bNd.Op == irConstI64 && w && signed {
		sc64 := int64(bNd.Imm64)
		if sc64 >= 2 && (sc64&(sc64-1)) == 0 {
			sh := byte(bits.TrailingZeros64(uint64(sc64)))
			r0 := e.loadGP(nd.Arg0, RDX)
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
	} else if bNd.Op == irConstI64 && w && !signed && bNd.Imm64 >= 2 {
		if bNd.Imm64&(bNd.Imm64-1) == 0 {
			r0 := e.loadGP(nd.Arg0, RDX)
			d := e.destGP(nd, RAX)
			if wantRem {
				mask := bNd.Imm64 - 1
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
				a.ShiftImm(5, d, byte(bits.TrailingZeros64(bNd.Imm64)), true)
			}
			e.commitGP(nd, d)
			return
		}
		magic, shift, add := railcore.MagicU(bNd.Imm64, 64)
		if shift < 64 {
			r0 := e.loadGP(nd.Arg0, RAX)
			if r0 != RAX {
				a.MovReg64(RAX, r0)
			}
			a.MovImm64(RDX, magic)
			a.Mul(RDX, true) // RDX = umulh(dividend, magic) (no RCX!)
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			if add {
				if r0 == RAX {
					r0 = e.loadGP(nd.Arg0, RAX)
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
				if bNd.Imm64 <= 0x7FFF_FFFF {
					a.ImulRRI(RDX, RDX, int32(bNd.Imm64), true)
				} else {
					a.MovImm64(RAX, bNd.Imm64)
					a.IMul(RDX, RAX, true)
				}
				if r0 == RAX {
					e.raxVal = railIRNoVal
					e.rdxVal = railIRNoVal
					r0 = e.loadGP(nd.Arg0, RAX)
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

	r0 := e.loadGP(nd.Arg0, RAX)
	if r0 != RAX {
		e.raxVal = railIRNoVal
		if w {
			a.MovReg64(RAX, r0)
		} else {
			a.MovRegReg32(RAX, r0)
		}
	}
	divReg := e.ir.Nodes[nd.Arg1].PhysReg
	noDivZero := nd.Sub&1 != 0
	noOvf := nd.Sub != 0
	divSpillOff := int32(-1)
	pushedRCX := false
	if Reg(divReg) == regNone {
		dn := &e.ir.Nodes[nd.Arg1]
		if noDivZero && (!signed || noOvf) && dn.HomeSlot >= 0 && !dn.Remat && !dn.Op.IsConst() && e.nodeAltHome(dn).Kind == irAltNone {
			// Guard-free div/rem with a stack-spilled divisor: divide directly
			// from the spill slot (IDIV/DIV [RSP+off]) with zero RCX push/pop!
			divSpillOff = e.spillOff(dn.HomeSlot)
		} else {
			// arg1 is spilled or constant: load into RDX before touching RSP,
			// then borrow RCX across IDIV/DIV so RCX stays allocatable!
			tmp := e.loadGP(nd.Arg1, RDX)
			a.Push(RCX)
			pushedRCX = true
			if w {
				a.MovReg64(RCX, tmp)
			} else {
				a.MovRegReg32(RCX, tmp)
			}
			divReg = t2.Reg(RCX)
		}
	}
	if !noDivZero {
		// Divide-by-zero trap check.
		a.TestSelf(Reg(divReg), w)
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
				a.Idiv(Reg(divReg), w)
			}
		} else {
			// Check MIN_INT / -1 overflow (for div_s: trap; for rem_s: result is 0).
			a.AluRI(7, Reg(divReg), -1, w)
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
				a.Idiv(Reg(divReg), w)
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
			a.Idiv(Reg(divReg), w)
		}
	} else {
		a.XorSelf32(RDX)
		if divSpillOff >= 0 {
			a.DivDisp(RSP, divSpillOff, w)
		} else {
			a.Div(Reg(divReg), w)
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
		switch nd.Op {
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
			bn := e.ir.Blocks[nd.Block].Nodes
			seenSelf := false
			for _, cid := range bn {
				if cid == nid {
					seenSelf = true
					continue
				}
				if !seenSelf {
					continue
				}
				cnd := &e.ir.Nodes[cid]
				if !cnd.Dead && !e.fused[cid] && cnd.Op == compOp && cnd.Arg0 == nd.Arg0 && cnd.Arg1 == nd.Arg1 {
					e.rdxVal = cid
					break
				}
			}
		}
	} else if !signed && d != RAX {
		var compOp irOp
		if nd.Op == irI32RemU {
			compOp = irI32DivU
		} else if nd.Op == irI64RemU {
			compOp = irI64DivU
		}
		if compOp != 0 {
			bn := e.ir.Blocks[nd.Block].Nodes
			seenSelf := false
			for _, cid := range bn {
				if cid == nid {
					seenSelf = true
					continue
				}
				if !seenSelf {
					continue
				}
				cnd := &e.ir.Nodes[cid]
				if !cnd.Dead && !e.fused[cid] && cnd.Op == compOp && cnd.Arg0 == nd.Arg0 && cnd.Arg1 == nd.Arg1 {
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
	aNd := &e.ir.Nodes[addrVal]
	if e.ir.MemAddr64 {
		endOff := uint64(offset) + uint64(size)
		if aNd.Op == irConstI64 {
			endAddr, carry := bits.Add64(aNd.Imm64, endOff, 0)
			if carry != 0 {
				e.f.trapAlways(trapMemOOB)
				return RBX, regNone, 0, false
			}
			if endAddr > e.mem64MinBytes {
				e.rdxVal = railIRNoVal
				a.MovImm64(RDX, endAddr)
				if e.f.memSizeReg != regNone {
					a.Cmp64(RDX, e.f.memSizeReg)
				} else {
					a.Load64(RCX, RBX, -int32(bdCurBytes))
					a.Cmp64(RDX, RCX)
				}
				e.f.trapIf(condA, trapMemOOB)
			}
			ea := aNd.Imm64 + uint64(offset)
			if ea <= 0x7FFF_FFFF {
				return RBX, regNone, int32(ea), false
			}
			e.raxVal = railIRNoVal
			a.MovImm64(RAX, ea)
			return RBX, RAX, 0, true
		}
		rA := e.loadGP(addrVal, RAX)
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
							break
						}
					}
				}
			}
		}
		if !alreadyChecked {
			checkEnd := endOff
			// Forward maxEnd pre-check for Memory64 loads: if subsequent
			// side-effect-free loads in this same basic block read from the
			// same addrVal (or addrVal + const) at higher offsets, check the
			// maximum end offset once upfront so all of them share a single
			// bounds check.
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
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.zfVal, e.zfSignValid = railIRNoVal, false
			e.cmpFlagVal = railIRNoVal
			if checkEnd <= e.mem64MinBytes && checkEnd <= 0x7FFF_FFFF {
				if e.f.memSizeReg != regNone {
					a.LeaDisp(RDX, e.f.memSizeReg, -int32(checkEnd))
				} else {
					a.Load64(RDX, RBX, -int32(bdCurBytes))
					a.AluRI(5, RDX, int32(checkEnd), true)
				}
				a.Cmp64(rA, RDX)
				e.f.trapIf(condA, trapMemOOB)
			} else {
				a.MovReg64(RDX, rA)
				if checkEnd <= 0x7FFF_FFFF {
					a.AluRI(0, RDX, int32(checkEnd), true)
				} else {
					a.MovImm64(RCX, checkEnd)
					a.Add64(RDX, RCX)
				}
				e.f.trapIf(condB, trapMemOOB)
				if e.f.memSizeReg != regNone {
					a.Cmp64(RDX, e.f.memSizeReg)
				} else {
					a.Load64(RCX, RBX, -int32(bdCurBytes))
					a.Cmp64(RDX, RCX)
				}
				e.f.trapIf(condA, trapMemOOB)
			}
			updated := false
			for ci := uint8(0); ci < e.checked64Len; ci++ {
				if e.checked64[ci].addr == addrVal {
					if checkEnd > e.checked64[ci].maxEnd {
						e.checked64[ci].maxEnd = checkEnd
					}
					updated = true
					break
				}
			}
			if !updated {
				idx := e.checked64Len
				if int(idx) < len(e.checked64) {
					e.checked64Len++
				} else {
					copy(e.checked64[:len(e.checked64)-1], e.checked64[1:])
					idx = uint8(len(e.checked64) - 1)
				}
				e.checked64[idx].addr = addrVal
				e.checked64[idx].maxEnd = checkEnd
			}
		}
		if offset <= 0x7FFF_FFFF {
			return RBX, rA, int32(offset), true
		}
		e.raxVal = railIRNoVal
		if rA != RAX {
			a.MovReg64(RAX, rA)
		}
		a.MovImm64(RDX, uint64(offset))
		a.Add64(RAX, RDX)
		return RBX, RAX, 0, true
	}
	if !e.f.guardMode {
		if aNd.Op == irConstI32 {
			ea := uint64(uint32(aNd.Imm64)) + uint64(offset)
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
	if aNd.Op == irConstI32 {
		ea := uint64(uint32(aNd.Imm64)) + uint64(offset)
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
	if nd.Sub&irMemHostBaseFlag != 0 {
		base = e.loadGP(nd.Arg0, RAX)
		return base, regNone, int32(nd.Imm32), false
	}
	if nd.Sub&irMemConstBaseFlag != 0 {
		base = e.loadGP(nd.Arg2, RAX)
		idx = e.loadGP(nd.Arg0, RDX)
		return base, idx, int32(nd.Imm32), true
	}
	if sc := nd.MemScale(); sc != 0 && !e.ir.MemAddr64 && e.ir.Nodes[nd.Arg0].Op == irConstI32 {
		ea := (uint64(uint32(e.ir.Nodes[nd.Arg0].Imm64)) << sc) + uint64(nd.Imm32)
		if !e.f.guardMode {
			a := e.f.a
			e.raxVal = railIRNoVal
			a.MovImm64(RAX, ea)
			e.rdxVal = railIRNoVal
			a.LeaDisp(RDX, RAX, int32(size))
			if e.f.memSizeReg != regNone {
				a.Cmp64(RDX, e.f.memSizeReg)
			} else {
				a.Load64(RCX, RBX, -int32(bdCurBytes))
				a.Cmp64(RDX, RCX)
			}
			e.f.trapIf(condA, trapMemOOB)
			a.Add64(RAX, RBX)
			return RAX, regNone, 0, false
		}
		if ea <= 0x7FFF_FFFF {
			return RBX, regNone, int32(ea), false
		}
		e.raxVal = railIRNoVal
		e.f.a.MovImm64(RAX, ea)
		e.f.a.Add64(RAX, RBX)
		return RAX, regNone, 0, false
	}
	return e.emitMemAddr(nd.Arg0, nd.Imm32, size)
}

func (e *irEmitter) emitLoad(nd *irNode) {
	a := e.f.a
	sub := nd.Sub &^ irMemFlagMask
	scale := nd.MemScale()
	size := irMemSizeBytes(sub)
	base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
	if sub == irMemV128 || (sub >= irMemV128Load8x8S && sub <= irMemV128Load64Zero) {
		coldEmitV128LoadHook(e, nd, sub, base, idx, scale, disp, hasIdx)
		return
	}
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
	if nd.Typ == t2.MtI64 && (sub == irMemI8S || sub == irMemI16S) {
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
	sub := nd.Sub &^ irMemFlagMask
	scale := nd.MemScale()
	size := irMemSizeBytes(sub)
	if sub == irMemV128 {
		v := e.loadFP(nd.Arg1, 0)
		base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
		if hasIdx {
			a.MovdquStoreIdxScaled(base, idx, v, scale, disp)
		} else {
			e.emitV128StoreDisp(base, disp, v)
		}
		return
	}
	if sub == irMemF32 || sub == irMemF64 || sub == irMemV128Store64 {
		f64 := sub != irMemF32
		// Load FP value BEFORE emitMemAddr because loadImmFP uses RAX as scratch!
		v := e.loadFP(nd.Arg1, 0)
		base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
		if hasIdx {
			a.FStoreIdxScaled(base, idx, v, scale, disp, f64)
		} else {
			a.FStoreDisp(base, disp, v, f64)
		}
		return
	}
	base, idx, disp, hasIdx := e.emitNodeMemAddr(nd, size)
	if e.fused[nd.Arg1] {
		an := &e.ir.Nodes[nd.Arg1]
		w := sub == irMemI64
		rhsID := an.Arg1
		if e.fused[an.Arg1] {
			rhsID = an.Arg0
		}
		var digit, mrOp byte
		switch an.Op {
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
		rNd := &e.ir.Nodes[rhsID]
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		if (!w && rNd.Op == irConstI32) || (w && rNd.Op == irConstI64 && int64(rNd.Imm64) >= -0x8000_0000 && int64(rNd.Imm64) <= 0x7FFF_FFFF) {
			imm := int32(rNd.Imm64)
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
			} else if rNd.PhysReg != t2.RegNone {
				a.AluMRIdxScaled(mrOp, base, idx, scale, disp, Reg(rNd.PhysReg), w)
			} else {
				a.Push(RCX)
				if rNd.Op.IsConst() {
					e.loadImmGP(RCX, rNd.Imm64, rNd.Typ == t2.MtI64)
				} else if rNd.Remat {
					e.rdxGlobalsValid = false
					e.emitRematAddGP(RCX, rNd)
				} else if ah := e.nodeAltHome(rNd); ah.Kind != irAltNone {
					e.emitLoadAltFP(RCX, ah, rNd.Typ == t2.MtI64)
				} else {
					a.Load64(RCX, RSP, e.spillOff(rNd.HomeSlot)+8)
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
	vNd := &e.ir.Nodes[nd.Arg1]
	if hasIdx {
		if (vNd.Op == irConstI32 && size <= 4) || (vNd.Op == irConstI64 && (size < 8 || (int64(vNd.Imm64) >= -0x8000_0000 && int64(vNd.Imm64) <= 0x7FFF_FFFF))) {
			a.StoreImmIdxScaled(base, idx, scale, disp, int32(vNd.Imm64), size)
			return
		}
	} else if size == 4 && vNd.Op == irConstI32 {
		a.StoreImm32Mem(base, disp, int32(vNd.Imm64))
		return
	}
	// Preserve idx in RAX if emitMemAddr returned RAX; use RDX (or RAX if base!=RAX,
	// else save/restore RCX) as spill scratch so RCX remains allocatable.
	if hasIdx && idx == RDX {
		if base != RAX {
			e.raxVal = railIRNoVal
			v := e.loadGP(nd.Arg1, RAX)
			a.StoreIdxScaled(base, idx, v, scale, disp, size)
		} else if vNd.PhysReg != t2.RegNone {
			a.StoreIdxScaled(base, idx, Reg(vNd.PhysReg), scale, disp, size)
		} else {
			a.Push(RCX)
			if vNd.Op.IsConst() {
				e.loadImmGP(RCX, vNd.Imm64, vNd.Typ == t2.MtI64)
			} else if vNd.Remat {
				e.rdxGlobalsValid = false
				e.emitRematAddGP(RCX, vNd)
			} else if ah := e.nodeAltHome(vNd); ah.Kind != irAltNone {
				e.emitLoadAltFP(RCX, ah, vNd.Typ == t2.MtI64)
			} else {
				a.Load64(RCX, RSP, e.spillOff(vNd.HomeSlot)+8)
			}
			a.StoreIdxScaled(base, idx, RCX, scale, disp, size)
			a.Pop(RCX)
		}
		return
	}
	v := e.loadGP(nd.Arg1, RDX)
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
	if e.ir.HasCrossCallV128 && saveFP != 0 {
		if off&15 != 0 {
			off += 8
		}
		for m := saveFP; m != 0; m &= m - 1 {
			r := Reg(bits.TrailingZeros64(uint64(m)))
			e.emitV128StoreDisp(RSP, off, r)
			off += 16
		}
		return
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
	if e.ir.HasCrossCallV128 && saveFP != 0 {
		if off&15 != 0 {
			off += 8
		}
		for m := saveFP; m != 0; m &= m - 1 {
			r := Reg(bits.TrailingZeros64(uint64(m)))
			e.emitV128LoadDisp(r, RSP, off)
			off += 16
		}
		return
	}
	for m := saveFP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		a.FLoadDisp(r, RSP, off, true)
		off += 8
	}
}

func (e *irEmitter) emitTailCall(nd *irNode) {
	a := e.f.a
	if nd.Sub == 2 || nd.Sub == 3 {
		// Wrapper-ABI tail call (Sub == 2: direct offset-0 wrapper, Sub == 3: return_call_ref).
		nArgs := nd.Arg1
		if nd.Sub == 3 {
			nArgs--
		}
		for i := uint16(0); i < nArgs; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := -int32(abi.TailArgsOffset) + int32(i)*8
			if aNd.Typ.IsFloat() {
				r := e.loadFP(argV, 0)
				a.FStoreDisp(RBX, off, r, aNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(argV, RAX)
				a.Store64(RBX, off, r)
			}
		}
		if nd.Sub == 3 {
			refV := e.ir.ExtraArgs[nd.Arg0+nArgs]
			rRef := e.loadGP(refV, R11)
			if rRef != R11 {
				a.MovReg64(R11, rRef)
			}
			a.TestSelf(R11, true)
			e.f.trapIf(condE, trapIndirectOOB)
			a.Load64(RAX, R11, runtime.TableEntryCodePtrOffset)
			a.TestSelf(RAX, true)
			e.f.trapIf(condE, trapIndirectOOB)
			a.Load64(RDX, R11, runtime.TableEntryHomeLinMemOffset)
			a.ShiftImm(5, RDX, abi.FuncRefEntryTagShift, true)
			a.AluRI(7, RDX, int32(abi.FuncRefInternalTagValue), true)
			notInternal := a.JccPlaceholder(condNE)
			a.Load32(R8, RAX, -4)
			a.AluRR(0x29, RAX, R8, true) // internal entry - backlink = adapter
			a.PatchRel32(notInternal, a.Len())
			a.MovReg64(R11, RAX)
		}
		e.f.storeModuleGlobals(RDX)
		a.LeaDisp(RDI, RBX, -int32(abi.TailArgsOffset))
		a.MovReg64(RSI, RBX)
		a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
		a.Load64(RCX, RSP, e.wrapperResPtrOff)
		e.f.emitCalleeRestoreEpilogue()
		if e.frameSize > 0 {
			a.AddRsp(e.frameSize)
		}
		if nd.Sub == 3 {
			a.JmpReg(R11)
			return
		}
		jmpOff := a.JmpPlaceholder()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(jmpOff),
			target:   nd.Imm32,
			internal: false,
		})
		return
	}
	nArgs := nd.Arg1
	if nd.Sub == 1 {
		nArgs--
	}
	var gpMovesBuf [9]irParMove
	var fpMovesBuf [8]irParMove
	gpMoves := gpMovesBuf[:0]
	fpMoves := fpMovesBuf[:0]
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
			dst: irMoveLoc{kind: irLocReg, reg: R11, typ: mtI64},
			src: e.valLoc(refV),
		})
	}
	e.emitParallelMoves(fpMoves, true, 0)
	e.emitParallelMoves(gpMoves, false, RAX)
	if nd.Sub == 1 {
		a.TestSelf(R11, true)
		e.f.trapIf(condE, trapIndirectOOB)
		a.Load64(R11, R11, runtime.TableEntryCodePtrOffset)
		a.TestSelf(R11, true)
		e.f.trapIf(condE, trapIndirectOOB)
	}
	e.f.emitCalleeRestoreEpilogue()
	if e.frameSize > 0 {
		a.AddRsp(e.frameSize)
	}
	if nd.Sub == 1 {
		a.JmpReg(R11)
		return
	}
	jmpOff := a.JmpPlaceholder()
	e.f.relocs = append(e.f.relocs, callReloc{
		at:       uint32(jmpOff),
		target:   nd.Imm32,
		internal: true,
	})
}

var amd64IntRetRegs = [4]Reg{RAX, RDX, RCX, R8}

func (e *irEmitter) emitMultiReturn(nd *irNode) {
	a := e.f.a
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.rdxGlobalsValid = false
	if e.wrapperABI {
		for i := uint16(0); i < nd.Arg1; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := int32(i) * 8
			if aNd.Typ.IsFloat() {
				r := e.loadFP(argV, 0)
				a.Load64(RDX, RSP, e.wrapperResPtrOff)
				a.FStoreDisp(RDX, off, r, aNd.Typ == t2.MtF64)
			} else {
				r := e.loadGP(argV, RAX)
				a.Load64(RDX, RSP, e.wrapperResPtrOff)
				a.Store64(RDX, off, r)
			}
		}
		return
	}
	var gpMovesBuf [4]irParMove
	var fpMovesBuf [4]irParMove
	gpMoves := gpMovesBuf[:0]
	fpMoves := fpMovesBuf[:0]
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
			dst := irMoveLoc{kind: irLocReg, reg: amd64IntRetRegs[gpIdx], typ: machineType(aNd.Typ)}
			gpMoves = append(gpMoves, irParMove{dst: dst, src: src})
			gpIdx++
		}
	}
	e.emitParallelMoves(fpMoves, true, 0)
	e.emitParallelMoves(gpMoves, false, RAX)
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
	var saveGP, saveFP regMask
	if ci, ok := e.ir.CallSiteByNode(nid); ok {
		saveGP = regMask(e.ir.CallSites[ci].SaveGP)
		saveFP = regMask(e.ir.CallSites[ci].SaveFP)
	}
	e.emitCallerSave(saveGP, saveFP)

	calleeFT, _ := e.f.m.LocalFuncType(int(nd.Imm32))
	if calleeFT != nil && !sigFitsRegABI(calleeFT) && !e.f.directReferenceRegABI(int(nd.Imm32), calleeFT) && !(e.f.gcV6ABI && sigFitsV6RefRegABI(calleeFT)) {
		a := e.f.a
		for i := uint16(0); i < nd.Arg1; i++ {
			argV := e.ir.ExtraArgs[nd.Arg0+i]
			aNd := &e.ir.Nodes[argV]
			off := e.wrapperCallBufOff + int32(8*i)
			if aNd.Typ.IsFloat() {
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
		a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
		a.MovReg64(RCX, RDI)
		callOff := a.CallRel32()
		e.f.relocs = append(e.f.relocs, callReloc{
			at:       uint32(callOff),
			target:   nd.Imm32,
			internal: false,
		})
		if e.f.gcFrameRoots != nil {
			coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
		}
		if e.f.gcV6ABI {
			e.f.emitV6LoadPinnedRegs(RAX)
		}
		if e.f.memSizeReg != regNone {
			e.f.loadMemoryCache()
		}
		e.f.deriveModuleGlobals()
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
			off := e.wrapperCallBufOff + int32(k)*8
			if rNd.Typ.IsFloat() {
				d := e.destFP(rNd, 0)
				a.FLoadDisp(d, RSP, off, rNd.Typ == t2.MtF64)
				e.commitFP(rNd, d)
			} else {
				d := e.destGP(rNd, RAX)
				if rNd.Typ == t2.MtI64 {
					a.LoadRsp64(d, off)
				} else {
					a.LoadRsp32(d, off)
				}
				e.commitGP(rNd, d)
			}
		}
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
		target:   nd.Imm32,
		internal: true,
	})
	if e.f.gcFrameRoots != nil {
		coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
	}
	if e.f.gcV6ABI {
		e.f.emitV6LoadPinnedRegs(R11)
	}
	if e.shrinkWrapCalls {
		e.f.a.AddRsp(8)
	}

	resIDs, rN := e.collectCallResults(nid, nd)
	if rN == 1 {
		if nd.Typ != t2.MtNone && !nd.Dead {
			if nd.Typ.IsFloat() {
				d := e.destFP(nd, 0)
				if d != 0 {
					e.emitFMov(d, 0, nd.Typ == t2.MtF64)
				}
				e.commitFP(nd, d)
			} else {
				d := e.destGP(nd, RAX)
				if d != RAX {
					if nd.Typ == t2.MtI64 {
						e.f.a.MovReg64(d, RAX)
					} else {
						e.f.a.MovRegReg32(d, RAX)
					}
				}
				e.commitGP(nd, d)
			}
		}
	} else if rN > 1 {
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
				retReg = amd64IntRetRegs[gpIdx]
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
		e.emitParallelMoves(fpRet, true, 0)
		e.emitParallelMoves(gpRet, false, RAX)
	}
	e.emitCallerRestore(saveGP, saveFP)
}

func (e *irEmitter) emitCallIndirect(nid uint16, nd *irNode) {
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

	// 1. Load target code pointer into RDX (or dispatch wrapper call_ref when Sub == 2).
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.rdxGlobalsValid = false
	if nd.Sub == 1 || nd.Sub == 2 || nd.Sub == 3 {
		if nd.Sub == 3 {
			// Wrapper-ABI local table 0 call_indirect: bounds, null, sig, then step back
			// from regABI internal entry to offset-0 wrapper if tagged internal.
			// Uses only reserved scratch RAX, RCX, RDX so live arg regs stay intact!
			e.f.loadTableDescriptor(RAX, 0)
			rIdx := e.loadGP(idxVal, RCX)
			isTbl64 := e.ir.Nodes[idxVal].Typ == t2.MtI64
			if isTbl64 {
				if rIdx != RCX {
					a.MovReg64(RCX, rIdx)
				}
			} else {
				a.MovRegReg32(RCX, rIdx)
			}
			a.Load32(RDX, RAX, 0)
			a.AluRR(0x39, RCX, RDX, isTbl64)
			e.f.trapIf(condAE, trapIndirectOOB)
			a.ShiftImm(4, RCX, 5, true)
			a.AluRR(0x01, RAX, RCX, true)
			a.Load64(RDX, RAX, 8)
			a.TestSelf(RDX, true)
			e.f.trapIf(condE, trapIndirectOOB)
			th, hasImmTbl := e.f.immutableTable(0)
			skipSig := hasImmTbl && th.typed && th.typeKey == canon
			if !skipSig {
				a.Load64(RCX, RAX, 8+runtime.TableEntrySigKeyOffset)
				a.MovImm64(RDX, canon)
				a.AluRR(0x39, RCX, RDX, true)
				e.f.trapIf(condNE, trapIndirectSig)
				a.Load64(RDX, RAX, 8)
			}
			a.Load64(RCX, RAX, 24)
			a.ShiftImm(5, RCX, abi.FuncRefEntryTagShift, true)
			a.AluRI(7, RCX, int32(abi.FuncRefInternalTagValue), true)
			notInternal := a.JccPlaceholder(condNE)
			a.Load32(RCX, RDX, -4)
			a.AluRR(0x29, RDX, RCX, true)
			a.PatchRel32(notInternal, a.Len())
			a.StoreRsp64(e.indirectTargetOff, RDX)
		} else {
			rRef := e.loadGP(idxVal, RAX)
			if e.ir.Nodes[idxVal].RefKind != 2 && e.ir.Nodes[idxVal].RefKind != 3 {
				a.TestSelf(rRef, true)
				e.f.trapIf(condE, trapIndirectOOB)
			}
			a.Load64(RDX, rRef, runtime.TableEntryCodePtrOffset)
			a.TestSelf(RDX, true)
			e.f.trapIf(condE, trapIndirectOOB)
			if nd.Sub == 2 {
				// If descriptor points to a regABI internal entry, step back to offset-0 adapter.
				a.Load64(RCX, rRef, runtime.TableEntryHomeLinMemOffset)
				a.ShiftImm(5, RCX, abi.FuncRefEntryTagShift, true)
				a.AluRI(7, RCX, int32(abi.FuncRefInternalTagValue), true)
				notInternal := a.JccPlaceholder(condNE)
				a.Load32(RCX, RDX, -4)
				a.AluRR(0x29, RDX, RCX, true)
				a.PatchRel32(notInternal, a.Len())
			}
			a.StoreRsp64(e.indirectTargetOff, RDX)
		}
		if nd.Sub == 2 || nd.Sub == 3 {
			for i := uint16(0); i < nArgs; i++ {
				argV := e.ir.ExtraArgs[nd.Arg0+i]
				aNd := &e.ir.Nodes[argV]
				off := e.wrapperCallBufOff + int32(8*i)
				if aNd.Typ.IsFloat() {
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
			a.LeaRsp(RDI, e.wrapperCallBufOff)
			a.MovReg64(RSI, RBX)
			a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
			a.MovReg64(RCX, RDI)
			a.LoadRsp64(RAX, e.indirectTargetOff)
			a.CallReg(RAX)
			if e.f.gcFrameRoots != nil {
				coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
			}
			if e.f.gcV6ABI {
				e.f.emitV6LoadPinnedRegs(RAX)
			}
			if e.f.memSizeReg != regNone {
				e.f.loadMemoryCache()
			}
			e.f.deriveModuleGlobals()
			e.emitCallerRestore(saveGP, saveFP)
			if nd.Typ != t2.MtNone && !nd.Dead {
				if nd.Typ.IsFloat() {
					d := e.destFP(nd, 0)
					a.FLoadDisp(d, RSP, e.wrapperCallBufOff, nd.Typ == t2.MtF64)
					e.commitFP(nd, d)
				} else {
					d := e.destGP(nd, RAX)
					if nd.Typ == t2.MtI64 {
						a.LoadRsp64(d, e.wrapperCallBufOff)
					} else {
						a.LoadRsp32(d, e.wrapperCallBufOff)
					}
					e.commitGP(nd, d)
				}
			}
			return
		}
	} else {
		e.f.loadTableDescriptor(RAX, 0)
		rIdx := e.loadGP(idxVal, RCX)
		isTbl64 := e.ir.Nodes[idxVal].Typ == t2.MtI64
		if isTbl64 {
			if rIdx != RCX {
				a.MovReg64(RCX, rIdx)
			}
		} else {
			a.MovRegReg32(RCX, rIdx)
		}

		// 2. Table bounds check: idx < tbl.len.
		a.Load32(RDX, RAX, 0)
		a.AluRR(0x39, RCX, RDX, isTbl64)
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

		// 7. Stash entry code pointer in frame slot across int+FP argument staging (not needed when devirtualized).
		if int(int64(nd.Imm64)) < 0 {
			if !skipSig || !skipHome {
				a.Load64(RDX, RAX, 8)
			}
			a.StoreRsp64(e.indirectTargetOff, RDX)
		}
	}

	monoLocal := int(int64(nd.Imm64))

	// 8. Stage FP and integer call arguments into fpArgRegs/intArgRegs (RSI is not an arg reg).
	var gpMovesBuf [8]irParMove
	var fpMovesBuf [8]irParMove
	gpMoves := gpMovesBuf[:0]
	fpMoves := fpMovesBuf[:0]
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
	if e.f.gcFrameRoots != nil {
		coldRecordGCHook(e, nd.Block, nd.Pos, saveGP)
	}
	if e.f.gcV6ABI {
		e.f.emitV6LoadPinnedRegs(R11)
	}

	if nd.Typ != t2.MtNone && !nd.Dead {
		if nd.Typ.IsFloat() {
			d := e.destFP(nd, 0)
			if d != 0 {
				e.emitFMov(d, 0, nd.Typ == t2.MtF64)
			}
			e.commitFP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			if d != RAX {
				if nd.Typ == t2.MtI64 {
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
	e.coldStubs = t2.SlabAppendOne(e.ir.TmpSlab, e.coldStubs, irColdEdgeStub{pred: pred, succ: succ, isBack: e.ir.Blocks[succ].LoopScalarOff >= 0})
	return idx
}

func (e *irEmitter) canTailDupBrTable(bid, dstID uint16) bool {
	if e.inPrefixFast || dstID == bid || dstID == railIRNoBlock || len(e.ir.Nodes) > 3000 || e.ir.HasGCAlloc || e.f.moduleEH {
		return false
	}
	dst := &e.ir.Blocks[dstID]
	if dst.Term != irTermBrTable || dst.TermCond == railIRNoVal || dst.TableCount < 8 || dst.TableCount > 256 || dst.LoopScalarOff >= 0 {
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
	a := e.f.a
	b := &e.ir.Blocks[bid]
	nextBid := railIRNoBlock
	if ri+1 < len(e.ir.RPO) {
		nextBid = e.ir.RPO[ri+1]
		if e.inPrefixFast && int(nextBid) < len(e.prefixBlockMask) && !e.prefixBlockMask[nextBid] {
			nextBid = railIRNoBlock
		}
	}

	emitJmpTo := func(target uint16) {
		tb := &e.ir.Blocks[target]
		if tb.CodeOff > 0 {
			tgtOff := tb.CodeOff
			if tb.LoopScalarOff >= 0 {
				tgtOff = tb.LoopScalarOff
			}
			rel := tgtOff - (a.Len() + 2)
			if rel >= -128 && rel <= 127 {
				a.B = append(a.B, 0xEB, byte(int8(rel)))
				return
			}
		}
		at := a.JmpPlaceholder()
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: target, stubIdx: -1, selfBack: tb.LoopScalarOff >= 0})
	}
	emitJccTo := func(cc Cond, target uint16, stub int) {
		tb := &e.ir.Blocks[target]
		if stub < 0 && tb.CodeOff > 0 {
			tgtOff := tb.CodeOff
			if tb.LoopScalarOff >= 0 {
				tgtOff = tb.LoopScalarOff
			}
			if a.JccRel8(cc, tgtOff) {
				return
			}
		}
		at := a.JccPlaceholder(cc)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: target, stubIdx: stub, selfBack: tb.LoopScalarOff >= 0})
	}

	switch b.Term {
	case irTermReturn:
		if b.TermCond != railIRNoVal {
			rv := &e.ir.Nodes[b.TermCond]
			if rv.Typ.IsFloat() {
				r := e.loadFP(b.TermCond, 0)
				if r != 0 {
					e.emitFMov(0, r, rv.Typ == t2.MtF64)
				}
			} else {
				r := e.loadGP(b.TermCond, RAX)
				if r != RAX {
					if rv.Typ == t2.MtI64 {
						a.MovReg64(RAX, r)
					} else {
						a.MovRegReg32(RAX, r)
					}
				}
			}
		}
		if e.inPrefixFast {
			a.Ret()
			return
		}
		if ri+1 < len(e.ir.RPO) {
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, toEpil: true, stubIdx: -1})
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
		// OpTailCall already emitted arg setup, frame teardown, and direct jump.

	case irTermJump:
		e.emitEdgeMoves(bid, b.Succ0)
		if b.Succ0 != nextBid {
			if e.canTailDupBrTable(bid, b.Succ0) {
				e.emitBlockNodes(len(e.ir.RPO), b.Succ0, &e.ir.Blocks[b.Succ0], railIRNoBlock)
				return
			}
			emitJmpTo(b.Succ0)
		}

	case irTermBranch:
		tMoves := e.hasEdgeMoves(bid, b.Succ0)
		fMoves := e.hasEdgeMoves(bid, b.Succ1)
		var trueCC Cond
		if b.TermOvf {
			trueCC = condO
		} else if e.fused[b.TermCond] {
			cn := &e.ir.Nodes[b.TermCond]
			if (cn.Op == irI32And || cn.Op == irI32Or) && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal && e.fused[cn.Arg0] && e.fused[cn.Arg1] {
				cc0 := e.emitIntCompareToFlags(cn.Arg0)
				if cn.Op == irI32And {
					fStub := -1
					if fMoves {
						fStub = e.addColdStub(bid, b.Succ1)
					}
					emitJccTo(invertCond(cc0), b.Succ1, fStub)
				} else {
					tStub := -1
					if tMoves {
						tStub = e.addColdStub(bid, b.Succ0)
					}
					emitJccTo(cc0, b.Succ0, tStub)
				}
				trueCC = e.emitIntCompareToFlags(cn.Arg1)
			} else {
				trueCC = e.emitIntCompareToFlags(b.TermCond)
			}
		} else if e.cmpFlagVal == b.TermCond {
			trueCC = e.cmpFlagCC
		} else {
			if e.zfVal != b.TermCond || e.zfWidth {
				rc := e.loadGP(b.TermCond, RAX)
				a.TestSelf(rc, false)
			}
			trueCC = condNE
		}
		if b.Succ1 == nextBid {
			if tMoves && e.ir.Blocks[b.Succ0].IsLoopHdr {
				skip := a.JccPlaceholder(invertCond(trueCC))
				e.emitEdgeMoves(bid, b.Succ0)
				emitJmpTo(b.Succ0)
				a.PatchRel32(skip, a.Len())
			} else {
				stub := -1
				if tMoves {
					stub = e.addColdStub(bid, b.Succ0)
				}
				emitJccTo(trueCC, b.Succ0, stub)
			}
			if fMoves {
				e.emitEdgeMoves(bid, b.Succ1)
			}
		} else if b.Succ0 == nextBid {
			if fMoves && e.ir.Blocks[b.Succ1].IsLoopHdr {
				skip := a.JccPlaceholder(trueCC)
				e.emitEdgeMoves(bid, b.Succ1)
				emitJmpTo(b.Succ1)
				a.PatchRel32(skip, a.Len())
			} else {
				stub := -1
				if fMoves {
					stub = e.addColdStub(bid, b.Succ1)
				}
				emitJccTo(invertCond(trueCC), b.Succ1, stub)
			}
			if tMoves {
				e.emitEdgeMoves(bid, b.Succ0)
			}
		} else if tMoves && e.ir.Blocks[b.Succ0].IsLoopHdr && !e.ir.Blocks[b.Succ1].IsLoopHdr {
			stub := -1
			if fMoves {
				stub = e.addColdStub(bid, b.Succ1)
			}
			emitJccTo(invertCond(trueCC), b.Succ1, stub)
			e.emitEdgeMoves(bid, b.Succ0)
			emitJmpTo(b.Succ0)
		} else {
			stub := -1
			if tMoves {
				stub = e.addColdStub(bid, b.Succ0)
			}
			emitJccTo(trueCC, b.Succ0, stub)
			e.emitEdgeMoves(bid, b.Succ1)
			emitJmpTo(b.Succ1)
		}

	case irTermBrTable:
		rIdx := e.loadGP(b.TermCond, RAX)
		n := uint32(b.TableCount)
		defStub := -1
		if e.hasEdgeMoves(bid, b.Succ0) {
			defStub = e.addColdStub(bid, b.Succ0)
		}
		if n == 0 {
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: b.Succ0, stubIdx: defStub})
			return
		}
		if n <= 3 {
			for i := uint32(0); i < n; i++ {
				tgt := e.ir.TableTargets[b.TableStart+i]
				stIdx := -1
				if e.hasEdgeMoves(bid, tgt) {
					stIdx = e.addColdStub(bid, tgt)
				}
				a.AluRI(7, rIdx, int32(i), false)
				at := a.JccPlaceholder(condE)
				e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: tgt, stubIdx: stIdx})
			}
			at := a.JmpPlaceholder()
			e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: b.Succ0, stubIdx: defStub})
			return
		}
		a.AluRI(7, rIdx, int32(n), false)
		atDef := a.JccPlaceholder(condAE)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: atDef, target: b.Succ0, stubIdx: defStub})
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
			tableStart: b.TableStart, tableCount: b.TableCount,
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
		if f.gcV6ABI {
			f.emitV6LoadPinnedRegs(RAX)
		}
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
		if f.sharedTailAdapterReturn {
			if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
				leaSite := a.LeaRipPlaceholder(RSI)
				f.relocs = append(f.relocs, callReloc{
					at:     uint32(leaSite),
					gcStub: sharedTailAdapterStubKind(shape),
				})
				a.Push(RSI)
				adapterCall = a.JmpPlaceholder()
				f.adapterReturnOff = 0
				goto railirAdapterDone
			}
		}
		adapterCall = a.CallRel32()
		f.adapterReturnOff = a.Len()
		if rN <= 1 {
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
		} else {
			// Pop results pointer into R11 (never in amd64IntRetRegs={RAX,RDX,RCX,R8})
			// and store all multi-return results before storeModuleGlobals(RDX).
			a.Pop(R11)
			gpIdx, fpIdx := 0, 0
			for k := 0; k < rN; k++ {
				mt := mtOf(f.ft.Results[k])
				if mt.isFloat() {
					a.FStoreDisp(R11, int32(k)*8, fpArgRegs[fpIdx], mt == mtF64)
					fpIdx++
				} else {
					a.Store64(R11, int32(k)*8, amd64IntRetRegs[gpIdx])
					gpIdx++
				}
			}
			f.storeModuleGlobals(RDX)
		}
		a.XorSelf32(RAX)
		a.Ret()
	railirAdapterDone:
		if f.stagedTailDescriptors || f.gcV6ABI {
			pad := (-(a.Len() + 4)) & 15
			var link [4]byte
			binary.LittleEndian.PutUint32(link[:], uint32(a.Len()+pad+4))
			for range pad {
				a.EmitBytes([]byte{0xcc})
			}
			a.EmitBytes(link[:])
		}
	}

	internalOff := a.Len()
	f.makesCalls = len(ir.CallSites) > 0 || ir.HasGCAlloc
	f.compactFrameHeader = true
	f.calleeSaveGP = regMask(ir.UsedCSGP)
	f.calleeSaveFP = regMask(ir.UsedCSFP)
	fpCSStride := 8
	if f.calleeSaveFP16 {
		fpCSStride = 16
	}
	if totalCS := 8*ir.UsedCSGP.Count() + fpCSStride*ir.UsedCSFP.Count(); totalCS > 0 {
		f.calleeSaveBytes = align16(totalCS)
	}
	e.spillBase = int32(f.calleeSaveBytes)
	fpSpillStride := 8
	if ir.HasV128 {
		fpSpillStride = 16
	}
	e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*ir.NumSpillGP + fpSpillStride*(ir.NumSpillFP+ir.NumGapSlots)))
	rawFrame := int(e.callSaveBase) + 8*ir.CallSaveSlots
	if e.wrapperABI {
		e.wrapperResPtrOff = int32(rawFrame)
		rawFrame += 8
	}
	hasIndirectCall := false
	maxWrapperCallArgs := 0
	if ir.HasAnyCall {
		for i := range ir.Nodes {
			nd := &ir.Nodes[i]
			if nd.Dead {
				continue
			}
			if nd.Op == irCallIndirect {
				hasIndirectCall = true
				if nd.Sub == 2 || nd.Sub == 3 {
					need := max(int(nd.Arg1)-1, 1)
					if need > maxWrapperCallArgs {
						maxWrapperCallArgs = need
					}
				}
			} else if nd.Op == irCall {
				if cft, ok := f.m.LocalFuncType(int(nd.Imm32)); ok && !sigFitsRegABI(cft) && !f.directReferenceRegABI(int(nd.Imm32), cft) && !(f.gcV6ABI && sigFitsV6RefRegABI(cft)) {
					need := max(int(nd.Arg1), max(len(cft.Results), 1))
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
	if ir.HasGCAlloc {
		e.coldSaveBase = int32(align16(rawFrame))
		rawFrame = int(e.coldSaveBase) + coldSaveBytesAMD64
		if f.gcFrameRoots != nil {
			if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > rawFrame {
				rawFrame = minLocalBytes
			}
		}
	}
	if ir.HasV128 {
		e.simdTmpOff = int32(align16(rawFrame))
		rawFrame = int(e.simdTmpOff) + 48
	}
	e.simdSaveOff = -1
	if ir.HasAnyLoop && f.guardMode {
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			if b.IsLoopHdr && b.Term == irTermBranch && (b.Succ0 == bid || b.Succ1 == bid) {
				e.simdSaveOff = int32(rawFrame)
				rawFrame += 64
				break
			}
		}
	}
	// Shrink-wrap zero-frame acyclic functions whose entry block has no calls:
	// omit RSP alignment and stack fence from the fast-path prologue/epilogue and
	// emit them only around cold direct calls.
	if rawFrame == 0 && f.makesCalls && !ir.HasGCAlloc && !e.wrapperABI && !ir.HasAnyLoop && !hasIndirectCall && maxWrapperCallArgs == 0 && len(ir.RPO) > 1 {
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
	if f.gcFrameRoots != nil && ir.HasGCAlloc {
		if e.frameSize == 0 {
			e.frameSize = 8
		}
		f.gcFrameRoots.FrameBytes = uint32(e.frameSize)
		for i := range f.gcFrameRoots.Locals {
			flags := f.gcFrameRoots.Locals[i].Offset & (shared.GCFrameExternRefRootFlag | shared.GCFrameFuncRefRootFlag)
			f.gcFrameRoots.Locals[i].Offset = flags | uint32(i*8)
		}
		f.gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
	}

	emitRegParamMoves := func() {
		// 3. Move incoming register-ABI parameters into their allocated locations
		// BEFORE emitStackFenceCheck clobbers RAX (which carries intArgRegs[0]!).
		var pGPBuf, pFPBuf [8]irParMove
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
		e.emitParallelMoves(pFP, true, 0)
		e.emitParallelMoves(pGP, false, RAX)
		for i := 0; i < ir.NParams; i++ {
			nd := &ir.Nodes[i]
			if !nd.Dead && nd.Op == irParam && nd.Typ == t2.MtI32 && nd.PhysReg != t2.RegNone {
				a.MovRegReg32(Reg(nd.PhysReg), Reg(nd.PhysReg))
			}
		}
	}

	emitSlowPrologue := func() {
		if e.frameSize > 0 {
			a.SubRsp(e.frameSize)
		}
		f.emitCalleeSavePrologue()
		if (!f.makesCalls || e.shrinkWrapCalls) && e.frameSize <= 4096 {
			f.skipFence = true
		}
		f.emitStackFenceCheck(RBX, RAX)
	}

	emitStandardEntry := func() {
		if e.frameSize > 0 {
			a.SubRsp(e.frameSize)
		}
		f.emitCalleeSavePrologue()

		if e.wrapperABI {
			a.MovReg64(RBX, RSI) // linMem -> RBX
			a.Store64(RSP, e.wrapperResPtrOff, RCX)
			if f.gcV6ABI {
				f.emitV6LoadPinnedRegs(RAX)
			}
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
				if int(nid) >= len(ir.Nodes) || ir.Nodes[nid].Op != irParam || int(ir.Nodes[nid].Imm32) != i || ir.Nodes[nid].Dead {
					continue
				}
				nd := &ir.Nodes[nid]
				mt := mtOf(f.ft.Params[i])
				off := int32(8 * i)
				if mt.isFloat() {
					if nd.PhysReg != t2.RegNone {
						a.FLoadDisp(Reg(nd.PhysReg), RDI, off, mt == mtF64)
					} else if nd.HomeSlot >= 0 {
						a.FLoadDisp(0, RDI, off, mt == mtF64)
						a.FStoreDisp(RSP, e.spillOff(nd.HomeSlot), 0, nd.Typ == t2.MtF64)
					}
				} else if Reg(nd.PhysReg) == RDI {
					rdiParamIdx = i
				} else if nd.PhysReg != t2.RegNone {
					if mt == mtI32 {
						a.Load32(Reg(nd.PhysReg), RDI, off)
					} else {
						a.Load64(Reg(nd.PhysReg), RDI, off)
					}
				} else if nd.HomeSlot >= 0 || e.nodeAltHome(nd).Kind != irAltNone {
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
			emitRegParamMoves()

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
			tb := &ir.Blocks[tgt]
			if tb.Term != irTermJump || tb.Succ0 == tgt || len(tb.Phis) != 0 {
				break
			}
			hasLiveNode := false
			for _, nid := range tb.Nodes {
				nd := &ir.Nodes[nid]
				if !nd.Dead && !nd.Remat && nd.Op != irParam && nd.Op != irPhi && nd.Op != irNop {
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
			for k := uint32(0); k < b.TableCount; k++ {
				t := ir.TableTargets[b.TableStart+k]
				if len(ir.Blocks[t].Phis) == 0 {
					ir.TableTargets[b.TableStart+k] = resolveEmpty(t)
				}
			}
		}
	}
	// Thread single-predecessor empty jump blocks even when the target has Phis
	// (e.g. Wasm `(br_if $exit) (br $hdr)` empty latch trampolines), renaming the
	// target's Phi predecessor from the empty block to its unique predecessor so
	// hot loop backedges emit a single conditional jump instead of `jcc +5; jmp hdr`.
	{
		inDeg := make([]int, len(ir.Blocks))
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
				for k := uint32(0); k < b.TableCount; k++ {
					inDeg[ir.TableTargets[b.TableStart+k]]++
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
				if !nd.Dead && !nd.Remat && nd.Op != irParam && nd.Op != irPhi && nd.Op != irNop {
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
	}
	// Compact unreferenced empty blocks out of ir.RPO so fallthrough checks
	// (succ == nextBid) see the actual next emitted block instead of a dead trampoline.
	if len(ir.RPO) > 1 {
		refBlk := make([]bool, len(ir.Blocks))
		refBlk[ir.RPO[0]] = true
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			switch b.Term {
			case irTermJump:
				if b.Succ0 != railIRNoBlock {
					refBlk[b.Succ0] = true
				}
			case irTermBranch:
				if b.Succ0 != railIRNoBlock {
					refBlk[b.Succ0] = true
				}
				if b.Succ1 != railIRNoBlock {
					refBlk[b.Succ1] = true
				}
			case irTermBrTable:
				if b.Succ0 != railIRNoBlock {
					refBlk[b.Succ0] = true
				}
				for k := uint32(0); k < b.TableCount; k++ {
					t := ir.TableTargets[b.TableStart+k]
					if t != railIRNoBlock {
						refBlk[t] = true
					}
				}
			}
		}
		wRPO := 0
		for _, bid := range ir.RPO {
			if refBlk[bid] {
				ir.RPO[wRPO] = bid
				wRPO++
			}
		}
		ir.RPO = ir.RPO[:wRPO]
	}

	// 5. Emit prologue (or fast-path shrink-wrapped prefix) and RPO basic blocks.
	e.computeUsesAndFusions()
	// Strip callee-saved registers that were only held by nodes eliminated via
	// post-regalloc fusion (e.g. loads folded into AVX memory operands) or pruned
	// unreachable blocks, then recompute frame offsets before prologue emission.
	if ir.UsedCSGP != 0 || ir.UsedCSFP != 0 {
		var realCSGP, realCSFP regMask
		markCS := func(nid uint16) {
			nd := &ir.Nodes[nid]
			if nd.Dead || nd.Remat || (int(nid) < len(e.fused) && e.fused[nid]) {
				return
			}
			if nd.PhysReg != t2.RegNone {
				if nd.Typ.IsFPBank() {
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
			if totalCS := 8*realCSGP.count() + fpCSStride*realCSFP.count(); totalCS > 0 {
				f.calleeSaveBytes = align16(totalCS)
			}
			e.spillBase = int32(f.calleeSaveBytes)
			e.callSaveBase = int32(align16(f.calleeSaveBytes + 8*ir.NumSpillGP + fpSpillStride*(ir.NumSpillFP+ir.NumGapSlots)))
			rawFrame := int(e.callSaveBase) + 8*ir.CallSaveSlots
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
			if ir.HasGCAlloc {
				e.coldSaveBase = int32(align16(rawFrame))
				rawFrame = int(e.coldSaveBase) + coldSaveBytesAMD64
				if f.gcFrameRoots != nil {
					if minLocalBytes := len(f.gcFrameRoots.Locals) * 8; minLocalBytes > rawFrame {
						rawFrame = minLocalBytes
					}
				}
			}
			if ir.HasV128 {
				e.simdTmpOff = int32(align16(rawFrame))
				rawFrame = int(e.simdTmpOff) + 48
			}
			if e.simdSaveOff >= 0 {
				e.simdSaveOff = int32(rawFrame)
				rawFrame += 64
			}
			e.frameSize = 0
			if rawFrame > 0 || (f.makesCalls && !e.shrinkWrapCalls) || e.wrapperABI {
				e.frameSize = int32(align16(rawFrame) + 8)
			}
			if f.gcFrameRoots != nil && ir.HasGCAlloc {
				if e.frameSize == 0 {
					e.frameSize = 8
				}
				f.gcFrameRoots.FrameBytes = uint32(e.frameSize)
				for i := range f.gcFrameRoots.Locals {
					flags := f.gcFrameRoots.Locals[i].Offset & (shared.GCFrameExternRefRootFlag | shared.GCFrameFuncRefRootFlag)
					f.gcFrameRoots.Locals[i].Offset = flags | uint32(i*8)
				}
				f.gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
			}
		}
	}
	for i := range ir.Blocks {
		ir.Blocks[i].LoopScalarOff = -1
	}
	// Prefix shrink-wrapping: emit clean caller-saved, spill-free, call-free
	// entry prefix before the standard prologue and sink the prologue into <= 4
	// slow-entry stubs.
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
				if nd.PhysReg == t2.RegNone || e.nodeAltHome(nd).Kind != irAltNone {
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
	if usePrefixSW {
		emitRegParamMoves()
		f.entryTrapEnd = a.Len()
		e.inPrefixFast = true
	} else {
		emitStandardEntry()
	}
	lastEmittedBid := railIRNoBlock
	for ri, bid := range ir.RPO {
		if usePrefixSW && ri == nPrefix {
			e.inPrefixFast = false
			prefixPatchEnd := len(e.branchPatches)
			var slowStubOff [4]int
			for si := 0; si < nSlowEntries; si++ {
				slowStubOff[si] = a.Len()
				emitSlowPrologue()
				if slowEntries[si] != bid || si+1 < nSlowEntries {
					at := a.JmpPlaceholder()
					e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: slowEntries[si], stubIdx: -1})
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
						a.PatchRel32(bp.at, slowStubOff[matched])
						continue
					}
				}
				kept = append(kept, bp)
			}
			e.branchPatches = kept
			lastEmittedBid = railIRNoBlock
		}
		b := &ir.Blocks[bid]
		if b.IsLoopHdr {
			a.Align16()
		}
		b.CodeOff = a.Len()
		b.LoopScalarOff = -1
		if !b.IsLoopHdr || ir.OpFlags&irFlagMem == 0 {
			e.emitBlockNodes(ri, bid, b, lastEmittedBid)
		} else {
			if hasLoad, hasStore := ir.LoopVecEligible(bid); hasLoad || hasStore {
				if scalarOff := dispatchColdVecPreLoop(e, bid, hasLoad, hasStore); scalarOff >= 0 {
					b.LoopScalarOff = scalarOff
				}
			}
			e.emitBlockNodes(ri, bid, b, lastEmittedBid)
		}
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
	// Deduplicate by block ID so tail-duplicated threaded-dispatch sites share one table.
	var emittedTableOff map[uint16]int
	for _, ot := range e.outTables {
		if emittedTableOff != nil {
			if prevOff, ok := emittedTableOff[ot.bid]; ok {
				a.PatchRel32(ot.leaPatch, prevOff)
				continue
			}
		}
		for a.Len()&3 != 0 {
			a.B = append(a.B, 0xCC)
		}
		tableOff := a.Len()
		if len(e.outTables) > 1 {
			if emittedTableOff == nil {
				emittedTableOff = make(map[uint16]int, 4)
			}
			emittedTableOff[ot.bid] = tableOff
		}
		a.PatchRel32(ot.leaPatch, tableOff)
		for i := uint32(0); i < ot.tableCount; i++ {
			tgt := e.ir.TableTargets[ot.tableStart+i]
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

	// 7b. Cold edge stubs and v6 GC header stubs.
	for i := range e.coldStubs {
		st := &e.coldStubs[i]
		st.off = a.Len()
		e.emitEdgeMoves(st.pred, st.succ)
		st.branch = a.JmpPlaceholder()
	}
	if len(e.hdrStubs) > 0 || len(e.structAllocStubs) > 0 || len(e.arrayAllocStubs) > 0 {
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
	if len(e.refBarrierStubs) > 0 {
		coldEmitV6BarrierHk(e)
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
			if bp.selfBack && ir.Blocks[bp.target].LoopScalarOff >= 0 {
				tgtOff = ir.Blocks[bp.target].LoopScalarOff
			} else {
				tgtOff = ir.Blocks[bp.target].CodeOff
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
		tgtOff := ir.Blocks[st.succ].CodeOff
		if st.isBack && ir.Blocks[st.succ].LoopScalarOff >= 0 {
			tgtOff = ir.Blocks[st.succ].LoopScalarOff
		}
		a.PatchRel32(st.branch, tgtOff)
	}
	for _, tp := range e.tablePatches {
		tgtOff := ir.Blocks[tp.target].CodeOff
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

// emitBlockNodes emits all live SSA nodes and the terminator for one basic block.
// Kept separate and called on the non-loop-header path before SIMD pre-loop
// dispatch in emitFunction so hot emitter code (emitFunction -> emitBlockNodes ->
// emitNode) stays contiguous in binary layout ahead of cold SIMD vectorizers.
//
//go:noinline
func (e *irEmitter) emitBlockNodes(ri int, bid uint16, b *irBlock, lastEmittedBid uint16) {
	ir := e.ir
	keepXmm1Mask := lastEmittedBid != railIRNoBlock && len(b.Preds) == 1 && b.Preds[0] == lastEmittedBid &&
		len(b.Phis) == 0 && !b.IsLoopHdr && b.LoopScalarOff < 0
	if keepXmm1Mask {
		pb := &ir.Blocks[lastEmittedBid]
		keepXmm1Mask = (pb.Term == irTermJump && pb.Succ0 == bid) ||
			(pb.Term == irTermBranch && (pb.Succ0 == bid || pb.Succ1 == bid))
	}
	if !keepXmm1Mask {
		e.xmm1Mask = 0
		e.checked64Len = 0
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal
	e.rdxGlobalsValid = false
	e.skippedSpillGP = railIRNoVal
	e.curEmitBlk = b
	for ni := 0; ni < len(b.Nodes); ni++ {
		nid := b.Nodes[ni]
		nd := &ir.Nodes[nid]
		if nd.Dead || nd.Remat || e.fused[nid] || nd.Op == irParam || nd.Op == irPhi || nd.Op == irNop {
			continue
		}
		e.curEmitNode = nid
		e.curEmitIdx = ni
		e.skipSpillStore = false
		if nd.PhysReg == t2.RegNone && nd.HomeSlot >= 0 && !nd.Typ.IsFPBank() &&
			int(nid) < len(e.useCount) && e.useCount[nid] == 1 &&
			(int(nid) >= len(e.ir.AltHomes) || e.ir.AltHomes[nid].Kind == irAltNone) {
			nextNid := uint16(railIRNoVal)
			for nj := ni + 1; nj < len(b.Nodes); nj++ {
				cand := b.Nodes[nj]
				cn := &ir.Nodes[cand]
				if cn.Dead || cn.Remat || e.fused[cand] || cn.Op == irParam || cn.Op == irPhi || cn.Op == irNop {
					continue
				}
				nextNid = cand
				break
			}
			if nextNid != railIRNoVal {
				nx := &ir.Nodes[nextNid]
				isNotFused := func(v uint16) bool {
					return v == railIRNoVal || int(v) >= len(e.fused) || !e.fused[v]
				}
				noFused := isNotFused(nx.Arg0) && isNotFused(nx.Arg1)
				switch nx.Op {
				case irI32Add, irI64Add, irI32Mul, irI64Mul,
					irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
					if noFused && (nx.Arg0 == nid || nx.Arg1 == nid) {
						e.skipSpillStore = true
					}
				case irI32Sub, irI64Sub:
					if noFused && (nx.Arg0 == nid || (nx.Arg1 == nid && nx.Arg0 != railIRNoVal && ir.Nodes[nx.Arg0].PhysReg != t2.RegNone)) {
						e.skipSpillStore = true
					}
				case irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
					irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
					irI32Bswap, irI64Bswap:
					if nx.Arg0 == nid {
						e.skipSpillStore = true
					}
				case irI32Shl, irI32ShrU, irI32ShrS, irI32Rotl, irI32Rotr,
					irI64Shl, irI64ShrU, irI64ShrS, irI64Rotl, irI64Rotr:
					if nx.Arg0 == nid && nx.Arg1 != railIRNoVal && ir.Nodes[nx.Arg1].Op.IsConst() {
						e.skipSpillStore = true
					}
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
					if nx.Dead || nx.Remat || e.fused[nxID] || nx.Op == irParam || nx.Op == irPhi || nx.Op == irNop {
						continue
					}
					noFused := (nx.Arg0 == railIRNoVal || !e.fused[nx.Arg0]) && (nx.Arg1 == railIRNoVal || !e.fused[nx.Arg1])
					switch nx.Op {
					case irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div:
						if noFused && (nx.Arg0 == nid || nx.Arg1 == nid) {
							e.skipSpillStore = true
						}
					case irF32Abs, irF64Abs, irF32Neg, irF64Neg, irF32Sqrt, irF64Sqrt, irF32DemoteF64, irF64PromoteF32:
						if nx.Arg0 == nid {
							e.skipSpillStore = true
						}
					case irStore:
						stSub := nx.Sub &^ irMemFlagMask
						if nx.Arg1 == nid && (stSub == irMemF32 || stSub == irMemF64) {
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
		switch nd.Op {
		case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Mul, irI64Mul,
			irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor,
			irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
			irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
			irI32Bswap, irI64Bswap,
			irF32Add, irF64Add, irF32Sub, irF64Sub, irF32Mul, irF64Mul, irF32Div, irF64Div,
			irF32Sqrt, irF64Sqrt, irF32Abs, irF64Abs, irF32Neg, irF64Neg:
			if nd.PhysReg == t2.RegNone && !nd.Typ.IsFPBank() && e.raxVal != nid {
				e.raxVal = railIRNoVal
			}
			if nd.PhysReg == t2.RegNone && nd.Typ.IsFPBank() && e.xmm0Val != nid {
				e.xmm0Val = railIRNoVal
			}
		case irI32Shl, irI32ShrU, irI32ShrS, irI32Rotl, irI32Rotr,
			irI64Shl, irI64ShrU, irI64ShrS, irI64Rotl, irI64Rotr:
			if nd.Arg1 != railIRNoVal && ir.Nodes[nd.Arg1].Op.IsConst() {
				if nd.PhysReg == t2.RegNone && e.raxVal != nid {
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
			if nd.Arg1 != railIRNoVal && ir.Nodes[nd.Arg1].Op.IsConst() {
				if e.raxVal != nid {
					e.raxVal = railIRNoVal
				}
				e.rdxVal = railIRNoVal
			}
		case irI32Eqz, irI64Eqz,
			irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
			irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
			if nd.PhysReg == t2.RegNone && e.raxVal != nid {
				e.raxVal = railIRNoVal
			}
		case irLoad, irStore:
			if nd.Op == irLoad {
				if nd.PhysReg == t2.RegNone && !nd.Typ.IsFPBank() && e.raxVal != nid {
					e.raxVal = railIRNoVal
				}
				if nd.PhysReg == t2.RegNone && nd.Typ.IsFPBank() && e.xmm0Val != nid {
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
	e.curEmitBlk = nil
	e.curEmitIdx = -1
	e.emitBlockTerminator(ri, bid)
}

func sigFitsRailIRWrapperABI(ft *wasm.CompType) bool {
	if len(ft.Results) > 4 || len(ft.Params) > 256 {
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
	customInstructions map[uint32]CustomInstruction,
	immutableTables []immutableTableHint,
	referenceWrapperTargets []bool,
	sc *scratch,
) ([]byte, []callReloc, int, error) {
	if !railIREnabled || os.Getenv("WAGO_RAILIR_DISABLE") == "1" || profileEnabled || interruptible || len(customInstructions) != 0 {
		return nil, nil, 0, errRailIRFallback
	}
	if !hints.flags.has(hintHasLoop|hintTouchesMemory|hintHasCall|hintUsesBulkMem|hintMutatesTable|hintHasTailCall|hintModuleEH|hintHasSIMD) &&
		len(body) <= 96 && nLocals <= 8 && len(modGlobals) == 0 && len(gcTypeLayouts) == 0 {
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
	v6GCMode := sc != nil && sc.v6GCABI && runtime.GCGuardPageSupported && len(gcTypeLayouts) > 0
	v6NoGC := v6GCMode && sc.v6FuncNoGC != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncNoGC) && sc.v6FuncNoGC[funcIdx]
	v6ReadOnly := v6NoGC && sc.v6FuncReadOnly != nil && funcIdx >= 0 && funcIdx < len(sc.v6FuncReadOnly) && sc.v6FuncReadOnly[funcIdx]
	v6AllocMode := v6GCMode && !v6NoGC && !hints.hasFuncEHOps() && (hints.flags.has(hintHasLoop) || hints.flags.has(hintHasCall) || hints.hasFuncTailCall())
	if gcFrameRoots != nil && !v6NoGC && !v6AllocMode {
		return nil, nil, 0, errRailIRFallback
	}
	if (gcStructHelpers || gcArrayHelpers || (sc != nil && sc.v6GCABI)) && !v6GCMode {
		return nil, nil, 0, errRailIRFallback
	}
	if v6GCMode && hints.hasFuncEHOps() {
		return nil, nil, 0, errRailIRFallback
	}
	if v6GCMode && !v6NoGC && !v6AllocMode {
		return nil, nil, 0, errRailIRFallback
	}
	directRefABI := sc != nil && sc.policy.EnabledOption(optRegABI) &&
		(buildfeatures.ReferenceTypes != 0 && sc.policy.EnabledOption(optDirectReferenceABI)) &&
		!hints.flags.has(hintModuleEH) &&
		funcIdx >= 0 && funcIdx < len(referenceWrapperTargets) && !referenceWrapperTargets[funcIdx] &&
		sigFitsDirectReferenceRegABI(ft)
	regABI := sigFitsRegABI(ft) || directRefABI || (v6GCMode && sigFitsV6RefRegABI(ft))
	wrapperOK := sigFitsRailIRWrapperABI(ft) || (v6GCMode && sigFitsV6WrapperABI(ft))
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
	routedTier := t2.TierT3
	if forceT2 {
		routedTier = t2.TierT2
	}
	smallMod := false
	hasRoute := !lazyCompile && sc != nil && sc.tierPlan != nil && funcIdx >= 0 && funcIdx < len(sc.tierPlan.Tiers)
	if hasRoute {
		routedTier = sc.tierPlan.Tiers[funcIdx]
		smallMod = sc.tierPlan.SmallModule || (routedTier == t2.TierT3 && sc.tierPlan.IsExportRoot(funcIdx))
	}
	if !forceAll {
		if v6GCMode && !smallMod && len(m.Code) >= 256 && !hints.flags.has(hintHasLoop) && !hints.hasFuncTailCall() && !hints.calledInLoop() {
			return nil, nil, 0, errRailIRFallback
		}
		if hasRoute {
			if routedTier == t2.TierT1 {
				return nil, nil, 0, errRailIRFallback
			}
		} else {
			hasLoop := hints.flags.has(hintHasLoop)
			if hints.hasFuncEHOps() ||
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
		}
	} else if hints.hasFuncEHOps() || len(body) > 98304 || nLocals > railIRMaxLocals {
		return nil, nil, 0, errRailIRFallback
	}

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
	allowInline := (sc == nil || sc.policy.EnabledOption(optInline)) && !(hasRoute && routedTier == t2.TierT2 && (hints == nil || !hints.flags.has(hintHasLoop)))
	inHotCaller := hints != nil && (hints.calledInLoop() || (len(body) <= 8192 && ((lazyCompile || smallMod || len(m.Code) <= 32) && hints.inlineCallSiteCount() > 0 || hints.inlineCallSiteCount() >= 2 && len(body) <= 2048)))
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
		Target:               &t2.TargetAMD64,
		Module:               m,
		FuncIdx:              funcIdx,
		FuncType:             ft,
		LocalTypes:           t2Locals,
		Body:                 body,
		AllowInline:          allowInline,
		FastTier:             forceT2 || (hasRoute && routedTier == t2.TierT2),
		RegABIEnabled:        true,
		HasTailCall:          hints.hasFuncTailCall(),
		InHotCaller:          inHotCaller,
		CalleeClobbers:       calleeClobbers,
		GlobalInitOnlyWriter: globalInitOnlyWriter,
		StartGlobalConsts:    startGlobalConsts,
		StartReachable:       startReachable,
		StartFuncIdx:         startFuncIdx,
		ImmutableTable: t2.ImmutableTableHint{
			Local:             immTable.local,
			InternalEntries:   immTable.internalEntries,
			TypeKey:           immTable.typeKey,
			Typed:             immTable.typed,
			MonomorphicTarget: immTable.monomorphicTarget,
		},
		GCTypeLayouts:     gcTypeLayouts,
		V6GCMode:          v6GCMode,
		V6AllocMode:       v6AllocMode,
		V6NoRefRegABI:     false,
		ModuleNoExternRef: scV6NoExternRefAMD64(sc, m, v6GCMode),
		LazyCompile:       lazyCompile,
		SmallModule:       smallMod,
		Reuse:             reuseIR,
	})
	if err != nil {
		return nil, nil, 0, err
	}
	ir.LazyCompile = lazyCompile
	if v6AllocMode && ir.HasAnyCall {
		if t2.FuncCallsCanGCAlloc(m, ir) {
			ir.HasGCAlloc = true
			ir.HasAllocCall = true
		}
	}
	ir.VecLoopMatcher = amd64VecLoopMatcher
	if reuseIR == nil {
		defer releaseIRFunc(ir)
	}

	features := shared.AMD64ModernBaseline | shared.AMD64BMI2
	if sc != nil {
		features = sc.amd64Features
	}
	if ir.HasV128 && !features.Has(amd64FullSIMDFeatures) {
		return nil, nil, 0, errRailIRFallback
	}
	if !features.Has(shared.AMD64POPCNT) || !features.Has(shared.AMD64SSE41) {
		hasPopcnt := features.Has(shared.AMD64POPCNT)
		hasSSE41 := features.Has(shared.AMD64SSE41)
		for i := range ir.Nodes {
			switch ir.Nodes[i].Op {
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

	rpoCap := 2048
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
	if !forceAll && len(ir.RPO) > rpoCap {
		return nil, nil, 0, errRailIRFallback
	}
	fastRPOCap := 192
	if len(m.Code) < 32 {
		fastRPOCap = 256
	}
	fastTier := forceT2 || (!forceAll && (routedTier == t2.TierT2 ||
		(v6GCMode && !smallMod && len(m.Code) >= 256 && !ir.HasAnyLoop && len(ir.Nodes) > 128) ||
		((lazyCompile || hasRoute) && (len(ir.RPO) > 2048 || len(ir.Nodes) > 32768)) ||
		(!lazyCompile && !hasRoute && (len(ir.RPO) > fastRPOCap || len(ir.Nodes) > 4096 ||
			(len(m.Code) >= 32 && len(ir.Nodes) > 2048 && len(ir.RPO) > 128) ||
			(ir.HasAnyCall && len(m.Code) >= 32 && (len(ir.RPO) > 96 || len(ir.Nodes) > 1536))))))
	var privOwner []int32
	if sc != nil {
		privOwner = sc.privateGlobalOwner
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
	raFast, err := ir.OptimizeIR(&t2.OptimizeConfig{
		Module:               m,
		FuncIdx:              funcIdx,
		BodyLen:              len(body),
		GuardMode:            effGuardMode,
		FastTier:             fastTier,
		ForceAll:             forceAll && !forceT2,
		LazyCompile:          lazyCompile,
		SmallModule:          smallMod,
		MemNoGrowKnown:       memNoGrowKnown,
		MemNoGrow:            memNoGrow,
		AllowFullSIMD:        features.Has(amd64FullSIMDFeatures),
		V6GCMode:             v6GCMode,
		V6ReadOnly:           v6ReadOnly,
		CalleeClobbers:       calleeClobbers,
		CalleeReturnFacts:    retFacts,
		PrivateGlobalOwner:   privOwner,
		GlobalInitOnlyWriter: globalInitOnlyWriter,
		ModGlobals:           toT2ModGlobalsInto(t2ModGlobBuf[:0], modGlobals),
	})
	if err != nil {
		return nil, nil, 0, err
	}
	if sc != nil {
		sc.lastReturnFact = ir.ExtractReturnFact()
	}

	memSizeReserved := !guardMode && len(m.Memories) > 0
	guardVecCalleeSaveR15 := false
	var excludeGP regMask
	if !guardMode {
		excludeGP = excludeGP.add(R15)
		excludeGP = excludeGP.add(RCX)
	} else if !effGuardMode {
		excludeGP = excludeGP.add(RCX)
	} else {
		// Unlock RCX as a 12th allocatable GP register whenever no op in this
		// function requires RCX as an architectural or scratch register.
		needsRCX := false
		for _, bid := range ir.RPO {
			b := &ir.Blocks[bid]
			for _, nid := range b.Nodes {
				nd := &ir.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case irI32Shl, irI32ShrS, irI32ShrU, irI64Shl, irI64ShrS, irI64ShrU:
					if !features.Has(shared.AMD64BMI2) && (nd.Arg1 == railIRNoVal || !ir.Nodes[nd.Arg1].Op.IsConst()) {
						needsRCX = true
					}
				case irI32Rotl, irI32Rotr, irI64Rotl, irI64Rotr:
					if nd.Arg1 == railIRNoVal || !ir.Nodes[nd.Arg1].Op.IsConst() {
						needsRCX = true
					}
				case irMemGrow:
					needsRCX = true
				case irMemCopy, irMemFill, irCallIndirect, irGCV6RefTest, irGCV6RefCast, irGCV6StructAlloc, irGCV6ArrayAlloc:
					needsRCX = true
				case irGCV6StructSet:
					if nd.Sub&irMemRefBarrierFlag != 0 {
						needsRCX = true
					}
				}
			}
		}
		if needsRCX {
			excludeGP = excludeGP.add(RCX)
		}
	}
	if v6GCMode {
		excludeGP = excludeGP.add(gcCageBaseReg).add(gcMutatorCtxReg)
	}
	for _, mg := range modGlobals {
		excludeGP = excludeGP.add(mg.reg)
	}
	if hints.flags.has(hintModuleEH) {
		// RBP carries the active EH handler chain across calls in EH modules.
		excludeGP = excludeGP.add(RBP)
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
	if err := ir.RunRegAlloc(t2.RegMask(csGP), t2.RegMask(csFP), t2.RegMask(excludeGP), clobbers, csABI, nil, effGuardMode, raFast); err != nil {
		return nil, nil, 0, err
	}

	sc.reset()
	sc.asm.CompactAccumulatorImmediates = compactAccumulatorImmediatePolicy(sc.policy)
	sc.asm.Grow(asmCapForBody(len(body)))
	var prevGCHelperUses uint64
	var prevLocalSlot []uint32
	var prevLocals []localDef
	var prevGlobalReg []Reg
	var f *zT1Fn
	if sc != nil {
		prevGCHelperUses = sc.fnState.gcHelperUses
		prevLocalSlot = sc.fnState.localSlot[:0]
		prevLocals = sc.fnState.locals[:0]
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
		guardMode:                 effGuardMode,
		gcV6ABI:                   v6GCMode,
		stagedTailDescriptors:     hints.flags.has(hintHasTailCall),
		sharedTailAdapterReturn:   sc != nil && sc.sharedTailAdapterReturn,
		gcStructHelpers:           gcStructHelpers,
		gcArrayHelpers:            gcArrayHelpers,
		gcTypeLayouts:             gcTypeLayouts,
		gcFrameRoots:              gcFrameRoots,
		gcHelperUses:              prevGCHelperUses,
		moduleEH:                  hints.flags.has(hintModuleEH),
		referenceWrapperTargets:   referenceWrapperTargets,
		policy:                    sc.policy,
		memSizeReg:                R15,
		globalCellReg:             regNone,
		moduleGlobalRegionalLease: regNone,
		calleeSavedABI:            csABI,
		calleeSavedGPMask:         csGP,
		calleeSavedFPMask:         csFP,
		calleeSaveFP16:            sc != nil && sc.calleeSaveFP16,
		immutableTables:           immutableTables,
		traceFuncIdx:              uint32(m.ImportedFuncCount() + funcIdx),
	}
	if !ir.HasGCAlloc {
		if !(v6AllocMode && !ir.HasAnyCall && !ir.HasAllocCall && !ir.HasTailCall && !ir.HasThrow && !hints.hasNonDirectCall() && !hints.flags.has(hintHasTailCall)) && gcFrameRoots != nil && gcFrameRoots.Candidate && (!v6NoGC || gcFrameRoots.AllocationMaskCount() > 0) {
			if sc != nil {
				sc.fnState.gcHelperUses = prevGCHelperUses
			}
			return nil, nil, 0, errRailIRFallback
		}
		f.gcFrameRoots = nil
	} else {
		ir.EnsureIdomForGC()
	}
	if !memSizeReserved || v6GCMode {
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
		f:              f,
		ir:             ir,
		wrapperABI:     !regABI,
		modGlobals:     modGlobals,
		mem64MinBytes:  mem64MinBytes,
		branchPatches:  irArenaCap[irBranchPatch](ir.TmpSlab, max(64, len(ir.RPO)*2)),
		tablePatches:   irArenaCap[irTablePatch](ir.TmpSlab, max(64, len(ir.TableTargets))),
		coldStubs:      irArenaCap[irColdEdgeStub](ir.TmpSlab, max(32, len(ir.RPO))),
		gpMoves0:       irArenaCap[irParMove](ir.TmpSlab, 16),
		fpMoves0:       irArenaCap[irParMove](ir.TmpSlab, 16),
		skippedSpillGP: railIRNoVal,
	}
	internalOff, err := em.emitFunction(hostAdapter)
	if err != nil {
		if sc != nil {
			sc.fnState.gcHelperUses = prevGCHelperUses
		}
		if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
			f.gcFrameRoots.Exact = true
			f.gcFrameRoots.ResetSafepoints()
			f.gcFrameRoots.ResetCallsites()
			f.gcFrameRoots.FrameBytes = 0
			f.gcFrameRoots.AdapterReturnOffset = 0
		}
		return nil, nil, 0, err
	}
	if sc != nil {
		gp, fp := computeAMD64RailIRClobbers(ir, csGP, csFP, csABI, !memSizeReserved)
		gp = gp.union(em.extraClobberGP)
		fp = fp.union(em.extraClobberFP)
		sc.lastRailIRClobber = irCalleeClobber{GP: t2.RegMask(gp), FP: t2.RegMask(fp), Valid: true}
	}
	return f.a.B, f.relocs, internalOff, nil
}
