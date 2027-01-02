// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && arm64

package arm64

import (
	"encoding/binary"
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

var pooledT0Compiler atomic.Pointer[t0Compiler]

func acquireT0Compiler() *t0Compiler {
	if p := pooledT0Compiler.Swap(nil); p != nil {
		return p
	}
	return new(t0Compiler)
}

func releaseT0Compiler(p *t0Compiler) {
	if p == nil {
		return
	}
	p.m = nil
	p.ft = nil
	p.a.B = nil
	p.allocICSlot = nil
	pooledT0Compiler.CompareAndSwap(nil, p)
}

const (
	t0MaxLocals = 384
	t0MaxStack  = 240
	t0MaxCtrl   = 128
	t0MaxFrame  = 4080 // fits in 12-bit unsigned ADD/SUB immediate
	t0MTNone    = machineType(0xFF)
)

type t0ValKind uint8

const (
	t0KReg t0ValKind = iota
	t0KImm
	t0KSpill
)

type t0Val struct {
	kind   t0ValKind
	typ    machineType
	regIdx uint8 // index into t0GPRegs (0..6) or t0FPRegs (0..7)
	imm    uint64
}

var t0GPRegs = [7]Reg{X9, X10, X11, X12, X13, X14, X15}
var t0FPRegs = [8]Reg{16, 17, 18, 19, 20, 21, 22, 23}

type t0CtrlKind uint8

const (
	t0CFunc t0CtrlKind = iota
	t0CBlock
	t0CLoop
	t0CIf
)

type t0Ctrl struct {
	kind        t0CtrlKind
	resType     machineType
	height      int
	startOff    int
	elseBranch  int
	hasElse     bool
	unreachable bool
	brHead      int // index into brNext/brSite linked list (-1 = empty)
}

// t0Compiler is a reusable, zero-allocation single-pass ARM64 baseline
// compiler for cold/startup Wasm functions under TierUpCompiler. Any function
// using unsupported opcodes or shapes immediately returns ok=false and falls
// back to T1.
type t0Compiler struct {
	m              *wasm.Module
	importedFuncs  int
	funcIdx        int
	ft             *wasm.CompType
	privTable0     bool
	pinGlobal0     bool
	allocICSlot    func(opOff uint32) uint64
	adapterCallOff int
	a              a64.Asm
	relocs         []callReloc

	nParams  int
	nLocals  int
	localTyp [t0MaxLocals]machineType

	vals     [t0MaxStack]t0Val
	sp       int
	maxSpill int
	gpFree   uint8 // bits 0..6
	fpFree   uint8 // bits 0..7

	ctrl      [t0MaxCtrl]t0Ctrl
	cp        int
	brSite    []int
	brNext    []int
	trapSites [8][]int // indexed by small trap kind
	trapCodes [8]uint32
	nTraps    int
}

func t0MemType(vt wasm.ValType) (machineType, bool) {
	switch vt {
	case wasm.I32:
		return mtI32, true
	case wasm.I64:
		return mtI64, true
	case wasm.F32:
		return mtF32, true
	case wasm.F64:
		return mtF64, true
	default:
		return t0MTNone, false
	}
}

func (t *t0Compiler) allocGP() (uint8, Reg) {
	if t.gpFree == 0 {
		t.spillOldestGP()
	}
	idx := uint8(0)
	for (t.gpFree & (1 << idx)) == 0 {
		idx++
	}
	t.gpFree &^= 1 << idx
	return idx, t0GPRegs[idx]
}

func (t *t0Compiler) allocFP() (uint8, Reg) {
	if t.fpFree == 0 {
		t.spillOldestFP()
	}
	idx := uint8(0)
	for (t.fpFree & (1 << idx)) == 0 {
		idx++
	}
	t.fpFree &^= 1 << idx
	return idx, t0FPRegs[idx]
}

func (t *t0Compiler) freeVal(v t0Val) {
	if v.kind == t0KReg {
		if v.typ.isFloat() {
			t.fpFree |= 1 << v.regIdx
		} else {
			t.gpFree |= 1 << v.regIdx
		}
	}
}

func (t *t0Compiler) spillOff(slot int) uint32 {
	if slot+1 > t.maxSpill {
		t.maxSpill = slot + 1
	}
	return uint32((t.nLocals + slot) * 8)
}

func (t *t0Compiler) spillSlot(slot int) {
	v := &t.vals[slot]
	if v.kind != t0KReg {
		return
	}
	off := t.spillOff(slot)
	if v.typ.isFloat() {
		r := t0FPRegs[v.regIdx]
		if v.typ == mtF64 {
			t.a.StrD(SP, int32(off), r)
		} else {
			t.a.StrS(SP, int32(off), r)
		}
		t.fpFree |= 1 << v.regIdx
	} else {
		r := t0GPRegs[v.regIdx]
		t.a.Store64(r, SP, off)
		t.gpFree |= 1 << v.regIdx
	}
	v.kind = t0KSpill
}

func (t *t0Compiler) spillOldestGP() {
	for i := 0; i < t.sp; i++ {
		if t.vals[i].kind == t0KReg && !t.vals[i].typ.isFloat() {
			t.spillSlot(i)
			return
		}
	}
}

func (t *t0Compiler) spillOldestFP() {
	for i := 0; i < t.sp; i++ {
		if t.vals[i].kind == t0KReg && t.vals[i].typ.isFloat() {
			t.spillSlot(i)
			return
		}
	}
}

func (t *t0Compiler) spillAll(below int) {
	for i := 0; i < below; i++ {
		if t.vals[i].kind == t0KReg {
			t.spillSlot(i)
		}
	}
}

func (t *t0Compiler) loadIntoGP(v t0Val, dst Reg, slot int) {
	switch v.kind {
	case t0KReg:
		src := t0GPRegs[v.regIdx]
		if src != dst {
			if v.typ == mtI32 {
				t.a.MovReg32(dst, src)
			} else {
				t.a.MovReg64(dst, src)
			}
		}
	case t0KImm:
		if v.typ == mtI32 {
			t.a.MovImm32(dst, int32(v.imm))
		} else {
			t.a.MovImm64(dst, v.imm)
		}
	case t0KSpill:
		off := uint32((t.nLocals + slot) * 8)
		if v.typ == mtI32 {
			t.a.Load32(dst, SP, off)
		} else {
			t.a.Load64(dst, SP, off)
		}
	}
}

func (t *t0Compiler) loadIntoFP(v t0Val, dst Reg, slot int) {
	f64 := v.typ == mtF64
	switch v.kind {
	case t0KReg:
		src := t0FPRegs[v.regIdx]
		if src != dst {
			t.a.FmovReg(dst, src, f64)
		}
	case t0KImm:
		if f64 {
			t.a.MovImm64(X16, v.imm)
			t.a.FmovFromGpr(dst, X16, true)
		} else {
			t.a.MovImm32(X16, int32(v.imm))
			t.a.FmovFromGpr(dst, X16, false)
		}
	case t0KSpill:
		off := int32((t.nLocals + slot) * 8)
		if f64 {
			t.a.LdrD(dst, SP, off)
		} else {
			t.a.LdrS(dst, SP, off)
		}
	}
}

func (t *t0Compiler) popGPTo(dst Reg) (machineType, bool) {
	if t.sp <= 0 {
		return t0MTNone, false
	}
	t.sp--
	v := t.vals[t.sp]
	t.loadIntoGP(v, dst, t.sp)
	t.freeVal(v)
	return v.typ, true
}

func (t *t0Compiler) popGP() (Reg, uint8, machineType, bool) {
	if t.sp <= 0 {
		return 0, 0, t0MTNone, false
	}
	t.sp--
	v := t.vals[t.sp]
	if v.kind == t0KReg {
		r := t0GPRegs[v.regIdx]
		t.gpFree |= 1 << v.regIdx
		return r, v.regIdx, v.typ, true
	}
	t.loadIntoGP(v, X16, t.sp)
	return X16, 255, v.typ, true
}

func (t *t0Compiler) popFPTo(dst Reg) (machineType, bool) {
	if t.sp <= 0 {
		return t0MTNone, false
	}
	t.sp--
	v := t.vals[t.sp]
	t.loadIntoFP(v, dst, t.sp)
	t.freeVal(v)
	return v.typ, true
}

func (t *t0Compiler) pushGPReg(idx uint8, typ machineType) bool {
	if t.sp >= t0MaxStack {
		return false
	}
	t.vals[t.sp] = t0Val{kind: t0KReg, typ: typ, regIdx: idx}
	t.sp++
	return true
}

func (t *t0Compiler) pushFPReg(idx uint8, typ machineType) bool {
	if t.sp >= t0MaxStack {
		return false
	}
	t.vals[t.sp] = t0Val{kind: t0KReg, typ: typ, regIdx: idx}
	t.sp++
	return true
}

func (t *t0Compiler) pushImm(val uint64, typ machineType) bool {
	if t.sp >= t0MaxStack {
		return false
	}
	t.vals[t.sp] = t0Val{kind: t0KImm, typ: typ, imm: val}
	t.sp++
	return true
}

func (t *t0Compiler) addEndBranch(frameIdx, site int) {
	id := len(t.brSite)
	t.brSite = append(t.brSite, site)
	t.brNext = append(t.brNext, t.ctrl[frameIdx].brHead)
	t.ctrl[frameIdx].brHead = id
}

func (t *t0Compiler) recordTrapSite(code uint32, site int) {
	for i := 0; i < t.nTraps; i++ {
		if t.trapCodes[i] == code {
			t.trapSites[i] = append(t.trapSites[i], site)
			return
		}
	}
	if t.nTraps < len(t.trapCodes) {
		idx := t.nTraps
		t.nTraps++
		t.trapCodes[idx] = code
		t.trapSites[idx] = append(t.trapSites[idx][:0], site)
	}
}

func (t *t0Compiler) trapBranchCond(cc Cond, code uint32) {
	site := t.a.Bcond(cc)
	t.recordTrapSite(code, site)
}

func (t *t0Compiler) trapBranchAlways(code uint32) {
	site := t.a.Branch()
	t.recordTrapSite(code, site)
}

func (t *t0Compiler) popUnreachable(height int) {
	for t.sp > height {
		t.sp--
		t.freeVal(t.vals[t.sp])
	}
}

func (t *t0Compiler) compileFunc(
	m *wasm.Module,
	funcIdx int,
	ft *wasm.CompType,
	hostAdapter bool,
	guardMode bool,
	pinGlobal0 bool,
	tierCounterAddr uint64,
	allocICSlot func(opOff uint32) uint64,
	dst []byte,
) (code []byte, relocs []callReloc, internalOff int, tierResumeOff int, tierDispatchBranchOff int, ok bool) {
	if !guardMode || ft == nil || !sigFitsRegABI(ft) || len(ft.Results) > 1 {
		return nil, nil, 0, 0, -1, false
	}
	c := &m.Code[funcIdx]
	nParams := len(ft.Params)
	nLocals := nParams
	for _, run := range c.Locals.Runs {
		nLocals += int(run.Count)
	}
	if nLocals > t0MaxLocals {
		return nil, nil, 0, 0, -1, false
	}
	for i, p := range ft.Params {
		mt, valid := t0MemType(p)
		if !valid {
			return nil, nil, 0, 0, -1, false
		}
		t.localTyp[i] = mt
	}
	locIdx := nParams
	for _, run := range c.Locals.Runs {
		mt, valid := t0MemType(run.Type)
		if !valid {
			return nil, nil, 0, 0, -1, false
		}
		for k := uint32(0); k < run.Count; k++ {
			t.localTyp[locIdx] = mt
			locIdx++
		}
	}
	resTyp := t0MTNone
	if len(ft.Results) == 1 {
		rt, valid := t0MemType(ft.Results[0])
		if !valid {
			return nil, nil, 0, 0, -1, false
		}
		resTyp = rt
	}

	t.m = m
	t.importedFuncs = m.ImportedFuncCount()
	t.funcIdx = funcIdx
	t.ft = ft
	t.pinGlobal0 = pinGlobal0
	t.allocICSlot = allocICSlot
	t.privTable0 = t.importedFuncs == 0 && m.ImportedTableCount() == 0 && len(m.Tables) > 0 && !m.Tables[0].Type.Limits.Addr64 && !shared.LocalFuncRefsMayEscape(m)
	if t.privTable0 {
		for _, ex := range m.Exports {
			if ex.Index.Kind == wasm.ExternTable && ex.Index.Index == 0 {
				t.privTable0 = false
				break
			}
		}
	}
	t.a = a64.Asm{B: dst[:0]}
	t.relocs = t.relocs[:0]
	t.nParams = nParams
	t.nLocals = nLocals
	t.sp = 0
	t.maxSpill = 0
	t.gpFree = 0x7F
	t.fpFree = 0xFF
	t.cp = 0
	t.brSite = t.brSite[:0]
	t.brNext = t.brNext[:0]
	t.nTraps = 0
	tierDispatchBranchOff = -1

	// Optional host adapter at offset 0.
	adapterCall := -1
	t.adapterCallOff = -1
	if hostAdapter {
		t.a.MovReg64(linMemReg, X1)
		if pinGlobal0 {
			t.a.Ldur64(X16, linMemReg, -int32(offGlobalsPtr))
			t.a.Load64(X16, X16, 0)
			t.a.Load32(X25, X16, 0)
		}
		t.a.StpPre(LR, X3, SP, -16)
		gp, fp := 0, 0
		x0Off := int32(-1)
		for i := 0; i < nParams; i++ {
			mt := t.localTyp[i]
			if mt.isFloat() {
				t.a.FLoadDisp(fpArgRegs[fp], X0, int32(8*i), mt == mtF64)
				fp++
			} else {
				if intArgRegs[gp] == X0 {
					x0Off = int32(8 * i)
				} else {
					t.a.Load64(intArgRegs[gp], X0, uint32(8*i))
				}
				gp++
			}
		}
		if x0Off >= 0 {
			t.a.Load64(X0, X0, uint32(x0Off))
		}
		adapterCall = t.a.Bl()
		t.a.LdpPost(LR, X3, SP, 16)
		if pinGlobal0 {
			t.a.Ldur64(X16, linMemReg, -int32(offGlobalsPtr))
			t.a.Load64(X16, X16, 0)
			t.a.Store32(X25, X16, 0)
		}
		if resTyp != t0MTNone {
			if resTyp.isFloat() {
				t.a.FStoreDisp(X3, 0, 0, resTyp == mtF64)
			} else {
				t.a.Store64(X0, X3, 0)
			}
		}
		t.a.Ret()
	}

	internalOff = t.a.Len()
	tierUpBranchPos := -1
	if tierCounterAddr != 0 {
		t.a.Nop() // atomic CMODX patch slot -> B t3InternalOff
		t.a.MovImm64(X16, tierCounterAddr)
		t.a.Load32(X17, X16, 0)
		t.a.SubImm32(X17, X17, 1)
		t.a.Store32(X17, X16, 0)
		tierUpBranchPos = t.a.Cbz32(X17)
		tierResumeOff = t.a.Len() - internalOff
	}

	// Prologue: save FP/LR, reserve frame (patched at end), check stack fence.
	t.a.StpPre(FP, LR, SP, -16)
	t.a.AddImm64(FP, SP, 0)
	subSPPos := t.a.Len()
	t.a.SubImm64(SP, SP, 0) // patched at end
	t.a.Ldur64(X16, linMemReg, -int32(offStackFence))
	t.a.CmpSP64(X16)
	t.trapBranchCond(a64.CondCC, trapStackFence)

	// Store incoming params to local slots.
	gp, fp := 0, 0
	for i := 0; i < nParams; i++ {
		mt := t.localTyp[i]
		off := uint32(i * 8)
		if mt.isFloat() {
			if mt == mtF64 {
				t.a.StrD(SP, int32(off), fpArgRegs[fp])
			} else {
				t.a.StrS(SP, int32(off), fpArgRegs[fp])
			}
			fp++
		} else {
			t.a.Store64(intArgRegs[gp], SP, off)
			gp++
		}
	}
	// Zero non-param locals.
	for i := nParams; i < nLocals; i++ {
		t.a.Store64(ZR, SP, uint32(i*8))
	}

	// Push function control frame.
	t.ctrl[0] = t0Ctrl{kind: t0CFunc, resType: resTyp, height: 0, brHead: -1}
	t.cp = 1

	// Single-pass bytecode lowering.
	r := wasm.NewReader(c.BodyBytes)
	if !t.lowerBody(r) {
		return nil, nil, 0, 0, -1, false
	}

	frameSize := align16((t.nLocals + t.maxSpill) * 8)
	if frameSize > t0MaxFrame {
		return nil, nil, 0, 0, -1, false
	}

	// Function epilogue (all `return` and `br` to func frame jump here).
	epilogueOff := t.a.Len()
	for id := t.ctrl[0].brHead; id >= 0; id = t.brNext[id] {
		if !t.patchBranch(t.brSite[id], epilogueOff) {
			return nil, nil, 0, 0, -1, false
		}
	}
	if frameSize != 0 {
		// Patch prologue SUB SP, SP, #frameSize (0xD10003FF | imm12<<10).
		binary.LittleEndian.PutUint32(t.a.B[subSPPos:], 0xD10003FF|(uint32(frameSize)<<10))
		t.a.AddImm64(SP, SP, uint32(frameSize))
	} else {
		binary.LittleEndian.PutUint32(t.a.B[subSPPos:], 0xD503201F) // NOP
	}
	t.a.LdpPost(FP, LR, SP, 16)
	t.a.Ret()

	// Cold trap stubs.
	for ti := 0; ti < t.nTraps; ti++ {
		stubOff := t.a.Len()
		for _, site := range t.trapSites[ti] {
			if !t.patchBranch(site, stubOff) {
				return nil, nil, 0, 0, -1, false
			}
		}
		t.a.Ldur64(X9, linMemReg, -int32(offTrapCellPtr))
		t.a.MovImm64(X16, uint64(funcIdx+1))
		t.a.Store32(X16, X9, 16)
		t.a.Store32(X17, X9, 20)
		t.a.MovImm64(X16, uint64(t.trapCodes[ti]))
		t.a.Store32(X16, X9, 0)
		t.a.Ldur64(X16, linMemReg, -int32(offTrapStackReentry))
		t.a.Ldur64(LR, linMemReg, -int32(offTrapHandlerPtr))
		t.a.AddImm64(SP, X16, 0)
		t.a.Ret()
	}

	// Cold tier-up dispatch branch.
	if tierUpBranchPos >= 0 {
		coldOff := t.a.Len()
		if t.a.PatchBranch19(tierUpBranchPos, coldOff) {
			t.a.MovImm32(X16, int32(funcIdx))
			tierDispatchBranchOff = t.a.Len()
			t.a.Branch()
		} else {
			binary.LittleEndian.PutUint32(t.a.B[tierUpBranchPos:], 0xD503201F)
		}
	}

	if adapterCall >= 0 {
		if !t.a.PatchBranch26(adapterCall, internalOff) {
			return nil, nil, 0, 0, -1, false
		}
		t.adapterCallOff = adapterCall
	}
	return t.a.B, t.relocs, internalOff, tierResumeOff, tierDispatchBranchOff, true
}

func (t *t0Compiler) patchBranch(site, target int) bool {
	w := binary.LittleEndian.Uint32(t.a.B[site:])
	// Unconditional B (0x14000000) vs B.cond / CBZ / CBNZ.
	if w&0xFC000000 == 0x14000000 {
		return t.a.PatchBranch26(site, target)
	}
	return t.a.PatchBranch19(site, target)
}

func (t *t0Compiler) emitBlockResult(resType machineType, pop bool) bool {
	if resType == t0MTNone {
		return true
	}
	if t.sp <= 0 {
		return false
	}
	v := t.vals[t.sp-1]
	if resType.isFloat() {
		t.loadIntoFP(v, 0, t.sp-1)
	} else {
		t.loadIntoGP(v, X0, t.sp-1)
	}
	if pop {
		t.sp--
		t.freeVal(v)
	}
	return true
}

func (t *t0Compiler) emitBranchResult(target *t0Ctrl, pop bool) bool {
	if target.kind == t0CLoop {
		return true
	}
	return t.emitBlockResult(target.resType, pop)
}

func (t *t0Compiler) lowerBody(r *wasm.Reader) bool {
	for r.BytesLeft() > 0 {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		cur := &t.ctrl[t.cp-1]
		if cur.unreachable {
			switch op {
			case 0x02, 0x03, 0x04: // block, loop, if
				bt, err := r.Byte()
				if err != nil {
					return false
				}
				if bt != 0x40 && bt != 0x7F && bt != 0x7E && bt != 0x7D && bt != 0x7C {
					return false
				}
				if t.cp >= t0MaxCtrl {
					return false
				}
				k := t0CBlock
				if op == 0x03 {
					k = t0CLoop
				} else if op == 0x04 {
					k = t0CIf
				}
				t.ctrl[t.cp] = t0Ctrl{kind: k, resType: t0BlockRes(bt), height: t.sp, elseBranch: -1, unreachable: true, brHead: -1}
				t.cp++
			case 0x05: // else
				if cur.kind != t0CIf || cur.hasElse {
					return false
				}
				cur.hasElse = true
				parentUnreach := t.cp >= 2 && t.ctrl[t.cp-2].unreachable
				if !parentUnreach {
					if cur.elseBranch >= 0 {
						if !t.patchBranch(cur.elseBranch, t.a.Len()) {
							return false
						}
						cur.elseBranch = -1
					}
					t.popUnreachable(cur.height)
					cur.unreachable = false
				}
			case 0x0B: // end
				if !t.handleEnd() {
					return false
				}
				if t.cp == 0 {
					return true
				}
			default:
				if !t.skipUnreachableOp(op, r) {
					return false
				}
			}
			continue
		}

		switch op {
		case 0x00: // unreachable
			t.trapBranchAlways(trapUnreachable)
			cur.unreachable = true
		case 0x01: // nop
		case 0x02, 0x03, 0x04: // block, loop, if
			bt, err := r.Byte()
			if err != nil {
				return false
			}
			if bt != 0x40 && bt != 0x7F && bt != 0x7E && bt != 0x7D && bt != 0x7C {
				return false
			}
			if t.cp >= t0MaxCtrl {
				return false
			}
			elseBr := -1
			k := t0CBlock
			if op == 0x03 {
				k = t0CLoop
				t.spillAll(t.sp)
			} else if op == 0x04 {
				k = t0CIf
				if _, ok := t.popGPTo(X16); !ok {
					return false
				}
				t.spillAll(t.sp)
				elseBr = t.a.Cbz32(X16)
			} else {
				t.spillAll(t.sp)
			}
			t.ctrl[t.cp] = t0Ctrl{
				kind:       k,
				resType:    t0BlockRes(bt),
				height:     t.sp,
				startOff:   t.a.Len(),
				elseBranch: elseBr,
				brHead:     -1,
			}
			t.cp++

		case 0x05: // else
			if cur.kind != t0CIf || cur.hasElse {
				return false
			}
			if !t.emitBranchResult(cur, true) {
				return false
			}
			t.popUnreachable(cur.height)
			t.addEndBranch(t.cp-1, t.a.Branch())
			cur.hasElse = true
			if cur.elseBranch >= 0 {
				if !t.patchBranch(cur.elseBranch, t.a.Len()) {
					return false
				}
				cur.elseBranch = -1
			}

		case 0x0B: // end
			if !t.handleEnd() {
				return false
			}
			if t.cp == 0 {
				return true
			}

		case 0x0C: // br
			depth, err := r.U32()
			if err != nil || int(depth) >= t.cp {
				return false
			}
			tIdx := t.cp - 1 - int(depth)
			target := &t.ctrl[tIdx]
			if !t.emitBranchResult(target, true) {
				return false
			}
			t.popUnreachable(cur.height)
			br := t.a.Branch()
			if target.kind == t0CLoop {
				if !t.a.PatchBranch26(br, target.startOff) {
					return false
				}
			} else {
				t.addEndBranch(tIdx, br)
			}
			cur.unreachable = true

		case 0x0D: // br_if
			depth, err := r.U32()
			if err != nil || int(depth) >= t.cp {
				return false
			}
			// Keep condition in X17 so emitBranchResult's loadIntoFP (which uses X16)
			// cannot clobber the branch condition.
			if _, ok := t.popGPTo(X17); !ok {
				return false
			}
			tIdx := t.cp - 1 - int(depth)
			target := &t.ctrl[tIdx]
			t.spillAll(t.sp)
			if !t.emitBranchResult(target, false) {
				return false
			}
			br := t.a.Cbnz32(X17)
			if target.kind == t0CLoop {
				if !t.a.PatchBranch19(br, target.startOff) {
					return false
				}
			} else {
				t.addEndBranch(tIdx, br)
			}

		case 0x0E: // br_table
			cnt, err := r.U32()
			if err != nil || cnt > 256 {
				return false
			}
			var targets [257]uint32
			for i := uint32(0); i <= cnt; i++ {
				d, err := r.U32()
				if err != nil || int(d) >= t.cp {
					return false
				}
				targets[i] = d
			}
			if _, ok := t.popGPTo(X16); !ok {
				return false
			}
			defIdx := t.cp - 1 - int(targets[cnt])
			if !t.emitBranchResult(&t.ctrl[defIdx], true) {
				return false
			}
			t.popUnreachable(cur.height)
			for i := uint32(0); i < cnt; i++ {
				t.a.MovImm32(X17, int32(i))
				t.a.CmpReg32(X16, X17)
				tIdx := t.cp - 1 - int(targets[i])
				br := t.a.Bcond(a64.CondEQ)
				if t.ctrl[tIdx].kind == t0CLoop {
					if !t.a.PatchBranch19(br, t.ctrl[tIdx].startOff) {
						return false
					}
				} else {
					t.addEndBranch(tIdx, br)
				}
			}
			defBr := t.a.Branch()
			if t.ctrl[defIdx].kind == t0CLoop {
				if !t.a.PatchBranch26(defBr, t.ctrl[defIdx].startOff) {
					return false
				}
			} else {
				t.addEndBranch(defIdx, defBr)
			}
			cur.unreachable = true

		case 0x0F: // return
			if !t.emitBranchResult(&t.ctrl[0], true) {
				return false
			}
			t.popUnreachable(cur.height)
			t.addEndBranch(0, t.a.Branch())
			cur.unreachable = true

		case 0x10: // call
			fidx, err := r.U32()
			if err != nil || int(fidx) < t.importedFuncs {
				return false
			}
			localCallee := int(fidx) - t.importedFuncs
			cft, ok := t.m.LocalFuncType(localCallee)
			if !ok || !sigFitsRegABI(cft) || len(cft.Results) > 1 {
				return false
			}
			np := len(cft.Params)
			if t.sp < np {
				return false
			}
			var cRes machineType = t0MTNone
			if len(cft.Results) == 1 {
				rt, valid := t0MemType(cft.Results[0])
				if !valid {
					return false
				}
				cRes = rt
			}
			base := t.sp - np
			t.spillAll(base)
			gp, fp := 0, 0
			for i := 0; i < np; i++ {
				mt, valid := t0MemType(cft.Params[i])
				if !valid {
					return false
				}
				v := t.vals[base+i]
				if mt.isFloat() {
					t.loadIntoFP(v, fpArgRegs[fp], base+i)
					fp++
				} else {
					t.loadIntoGP(v, intArgRegs[gp], base+i)
					gp++
				}
				t.freeVal(v)
			}
			t.sp = base
			site := t.a.Bl()
			t.relocs = append(t.relocs, callReloc{
				at:       uint32(site),
				target:   uint32(localCallee),
				internal: true,
			})
			if cRes != t0MTNone {
				if cRes.isFloat() {
					idx, r := t.allocFP()
					t.a.FmovReg(r, 0, cRes == mtF64)
					if !t.pushFPReg(idx, cRes) {
						return false
					}
				} else {
					idx, r := t.allocGP()
					if cRes == mtI32 {
						t.a.MovReg32(r, X0)
					} else {
						t.a.MovReg64(r, X0)
					}
					if !t.pushGPReg(idx, cRes) {
						return false
					}
				}
			}

		case 0x11: // call_indirect
			opOff := uint32(r.Offset() - 1)
			typeIdx, err := r.U32()
			if err != nil {
				return false
			}
			tableIdx, err := r.U32()
			if err != nil || tableIdx != 0 || !t.privTable0 {
				return false
			}
			cft, ok := t.m.TypeFunc(typeIdx)
			if !ok || !sigFitsRegABI(cft) || len(cft.Results) > 1 {
				return false
			}
			canon, ok := t.m.StructuralTypeKeyChecked(typeIdx)
			if !ok {
				return false
			}
			np := len(cft.Params)
			if t.sp < np+1 {
				return false
			}
			var cRes machineType = t0MTNone
			if len(cft.Results) == 1 {
				rt, valid := t0MemType(cft.Results[0])
				if !valid {
					return false
				}
				cRes = rt
			}
			// Pop table index (32-bit zero-extended in X17).
			if _, ok := t.popGPTo(X17); !ok {
				return false
			}
			t.a.MovReg32(X17, X17)
			if t.allocICSlot != nil {
				if slotAddr := t.allocICSlot(opOff); slotAddr != 0 {
					// Record monomorphic table 0 index in *slotAddr:
					// -2 = unseen, >=0 = monomorphic slot, -1 = polymorphic.
					t.a.MovImm64(X16, slotAddr)
					t.a.Load32(X0, X16, 0)
					t.a.CmpReg32(X0, X17)
					brDone1 := t.a.Bcond(a64.CondEQ)
					t.a.AddsImm32(ZR, X0, 1)
					brDone2 := t.a.Bcond(a64.CondEQ)
					t.a.AddsImm32(ZR, X0, 2)
					brPoly := t.a.Bcond(a64.CondNE)
					t.a.Store32(X17, X16, 0)
					brDone3 := t.a.Branch()
					polyOff := t.a.Len()
					t.a.MovImm32(X0, -1)
					t.a.Store32(X0, X16, 0)
					doneOff := t.a.Len()
					t.a.PatchBranch19(brPoly, polyOff)
					t.a.PatchBranch19(brDone1, doneOff)
					t.a.PatchBranch19(brDone2, doneOff)
					t.a.PatchBranch26(brDone3, doneOff)
				}
			}
			base := t.sp - np
			t.spillAll(base)
			// Table 0 bounds, null, and structural type check.
			t.a.Ldur64(X16, linMemReg, -int32(offTablePtr))
			t.a.Load32(X0, X16, 0)
			t.a.CmpReg32(X17, X0)
			t.trapBranchCond(a64.CondCS, trapIndirectOOB)
			t.a.AddShifted(X16, X16, X17, 5, false) // entry = tbl + idx*32
			t.a.Load64(X17, X16, 8)                 // code ptr
			t.recordTrapSite(trapIndirectOOB, t.a.Cbz64(X17))
			t.a.Load64(X0, X16, 16) // sig key
			t.a.MovImm64(X16, canon)
			t.a.CmpReg64(X0, X16)
			t.trapBranchCond(a64.CondNE, trapIndirectSig)
			// Keep target code ptr in X17 (never clobbered by loadIntoGP/loadIntoFP).
			gp, fp := 0, 0
			for i := 0; i < np; i++ {
				mt, valid := t0MemType(cft.Params[i])
				if !valid {
					return false
				}
				v := t.vals[base+i]
				if mt.isFloat() {
					t.loadIntoFP(v, fpArgRegs[fp], base+i)
					fp++
				} else {
					t.loadIntoGP(v, intArgRegs[gp], base+i)
					gp++
				}
				t.freeVal(v)
			}
			t.sp = base
			t.a.Blr(X17)
			if cRes != t0MTNone {
				if cRes.isFloat() {
					idx, reg := t.allocFP()
					t.a.FmovReg(reg, 0, cRes == mtF64)
					if !t.pushFPReg(idx, cRes) {
						return false
					}
				} else {
					idx, reg := t.allocGP()
					if cRes == mtI32 {
						t.a.MovReg32(reg, X0)
					} else {
						t.a.MovReg64(reg, X0)
					}
					if !t.pushGPReg(idx, cRes) {
						return false
					}
				}
			}

		case 0x1A: // drop
			if t.sp <= 0 {
				return false
			}
			t.sp--
			t.freeVal(t.vals[t.sp])

		case 0x1B: // select
			if t.sp < 3 {
				return false
			}
			if _, ok := t.popGPTo(X16); !ok {
				return false
			}
			t.a.CmpImm32(X16, 0)
			if t.vals[t.sp-1].typ.isFloat() {
				vt, ok1 := t.popFPTo(1)
				_, ok2 := t.popFPTo(0)
				if !ok1 || !ok2 {
					return false
				}
				idx, dst := t.allocFP()
				t.a.Fcsel(dst, 0, 1, a64.CondNE, vt == mtF64)
				if !t.pushFPReg(idx, vt) {
					return false
				}
			} else {
				vt, ok1 := t.popGPTo(X17)
				_, ok2 := t.popGPTo(X16)
				if !ok1 || !ok2 {
					return false
				}
				idx, dst := t.allocGP()
				if vt == mtI32 {
					t.a.Csel32(dst, X16, X17, a64.CondNE)
				} else {
					t.a.Csel64(dst, X16, X17, a64.CondNE)
				}
				if !t.pushGPReg(idx, vt) {
					return false
				}
			}

		case 0x20: // local.get
			lidx, err := r.U32()
			if err != nil || int(lidx) >= t.nLocals {
				return false
			}
			mt := t.localTyp[lidx]
			off := uint32(lidx * 8)
			if mt.isFloat() {
				idx, dst := t.allocFP()
				if mt == mtF64 {
					t.a.LdrD(dst, SP, int32(off))
				} else {
					t.a.LdrS(dst, SP, int32(off))
				}
				if !t.pushFPReg(idx, mt) {
					return false
				}
			} else {
				idx, dst := t.allocGP()
				if mt == mtI32 {
					t.a.Load32(dst, SP, off)
				} else {
					t.a.Load64(dst, SP, off)
				}
				if !t.pushGPReg(idx, mt) {
					return false
				}
			}

		case 0x21, 0x22: // local.set, local.tee
			lidx, err := r.U32()
			if err != nil || int(lidx) >= t.nLocals || t.sp <= 0 {
				return false
			}
			mt := t.localTyp[lidx]
			off := uint32(lidx * 8)
			v := t.vals[t.sp-1]
			if mt.isFloat() {
				t.loadIntoFP(v, 0, t.sp-1)
				if mt == mtF64 {
					t.a.StrD(SP, int32(off), 0)
				} else {
					t.a.StrS(SP, int32(off), 0)
				}
			} else {
				t.loadIntoGP(v, X16, t.sp-1)
				t.a.Store64(X16, SP, off)
			}
			if op == 0x21 {
				t.sp--
				t.freeVal(v)
			}

		case 0x23: // global.get
			gidx, err := r.U32()
			if err != nil || gidx*8 > 32760 {
				return false
			}
			if gidx == 0 && t.pinGlobal0 {
				idx, dst := t.allocGP()
				t.a.MovReg32(dst, X25)
				if !t.pushGPReg(idx, mtI32) {
					return false
				}
				continue
			}
			gt, ok := t.t0GlobalType(gidx)
			if !ok {
				return false
			}
			mt, valid := t0MemType(wasm.GlobalValueType(gt))
			if !valid {
				return false
			}
			t.a.Ldur64(X16, linMemReg, -int32(offGlobalsPtr))
			t.a.Load64(X16, X16, gidx*8)
			if mt.isFloat() {
				idx, dst := t.allocFP()
				if mt == mtF64 {
					t.a.LdrD(dst, X16, 0)
				} else {
					t.a.LdrS(dst, X16, 0)
				}
				if !t.pushFPReg(idx, mt) {
					return false
				}
			} else {
				idx, dst := t.allocGP()
				if mt == mtI32 {
					t.a.Load32(dst, X16, 0)
				} else {
					t.a.Load64(dst, X16, 0)
				}
				if !t.pushGPReg(idx, mt) {
					return false
				}
			}

		case 0x24: // global.set
			gidx, err := r.U32()
			if err != nil || gidx*8 > 32760 || t.sp <= 0 {
				return false
			}
			if gidx == 0 && t.pinGlobal0 {
				if _, ok := t.popGPTo(X25); !ok {
					return false
				}
				continue
			}
			gt, ok := t.t0GlobalType(gidx)
			if !ok {
				return false
			}
			mt, valid := t0MemType(wasm.GlobalValueType(gt))
			if !valid {
				return false
			}
			t.a.Ldur64(X16, linMemReg, -int32(offGlobalsPtr))
			t.a.Load64(X16, X16, gidx*8)
			if mt.isFloat() {
				if _, ok := t.popFPTo(0); !ok {
					return false
				}
				if mt == mtF64 {
					t.a.StrD(X16, 0, 0)
				} else {
					t.a.StrS(X16, 0, 0)
				}
			} else {
				if _, ok := t.popGPTo(X17); !ok {
					return false
				}
				if mt == mtI32 {
					t.a.Store32(X17, X16, 0)
				} else {
					t.a.Store64(X17, X16, 0)
				}
			}

		case 0x28, 0x29, 0x2A, 0x2B, 0x2C, 0x2D, 0x2E, 0x2F, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35: // loads
			if !t.emitLoad(op, r) {
				return false
			}

		case 0x36, 0x37, 0x38, 0x39, 0x3A, 0x3B, 0x3C, 0x3D, 0x3E: // stores
			if !t.emitStore(op, r) {
				return false
			}

		case 0x3F: // memory.size
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return false
			}
			idx, dst := t.allocGP()
			t.a.Ldur32(dst, linMemReg, -int32(bdCurPages))
			if !t.pushGPReg(idx, mtI32) {
				return false
			}

		case 0x40: // memory.grow (default 64 KiB non-shared memory 0)
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return false
			}
			mt0, ok := t.m.MemoryType(0)
			if !ok || mt0.Limits.Addr64 || mt0.Shared || mt0.EffectivePageSizeLog2() != 16 {
				return false
			}
			if _, ok := t.popGPTo(X17); !ok {
				return false
			}
			idx, dst := t.allocGP()
			t.a.Ldur32(dst, linMemReg, -int32(bdCurPages))
			zeroDelta := t.a.Cbz32(X17)
			t.a.Adds32(X16, dst, X17)
			failOverflow := t.a.Bcond(a64.CondCS)
			t.a.Ldur32(X17, linMemReg, -int32(bdMaxPages))
			t.a.CmpReg32(X16, X17)
			failMax := t.a.Bcond(a64.CondHI)
			t.a.Ldur64(X17, linMemReg, -int32(offMemoryDirPtr))
			noPolicyDir := t.a.Cbz64(X17)
			t.a.Load32(X17, X17, uint32(abi.MemoryDirPolicyMaxPagesOffset))
			noPolicy := t.a.Cbz32(X17)
			t.a.CmpReg32(X16, X17)
			failPolicy := t.a.Bcond(a64.CondHI)
			policyDone := t.a.Len()
			t.a.PatchBranch19(noPolicyDir, policyDone)
			t.a.PatchBranch19(noPolicy, policyDone)
			t.a.Stur32(X16, linMemReg, -int32(bdCurPages))
			t.a.LslImm64(X16, X16, 16)
			t.a.SubImm64(X17, linMemReg, uint32(bdCurBytes))
			t.a.Store64(X16, X17, 0)
			t.a.Stur32(X16, linMemReg, -8)
			doneBr := t.a.Branch()
			failOff := t.a.Len()
			t.a.PatchBranch19(failOverflow, failOff)
			t.a.PatchBranch19(failMax, failOff)
			t.a.PatchBranch19(failPolicy, failOff)
			t.a.MovImm32(dst, -1)
			doneOff := t.a.Len()
			t.a.PatchBranch19(zeroDelta, doneOff)
			t.a.PatchBranch26(doneBr, doneOff)
			if !t.pushGPReg(idx, mtI32) {
				return false
			}

		case 0xFC: // saturating float->int trunc (sub-opcodes 0..7)
			sub, err := r.U32()
			if err != nil || sub > 7 {
				return false
			}
			srcF64 := sub == 2 || sub == 3 || sub == 6 || sub == 7
			dstWide := sub >= 4
			signed := sub&1 == 0
			if _, ok := t.popFPTo(0); !ok {
				return false
			}
			idx, dst := t.allocGP()
			if signed {
				t.a.Fcvtzs(dst, 0, srcF64, dstWide)
			} else {
				t.a.Fcvtzu(dst, 0, srcF64, dstWide)
			}
			if dstWide {
				if !t.pushGPReg(idx, mtI64) {
					return false
				}
			} else {
				if !t.pushGPReg(idx, mtI32) {
					return false
				}
			}

		case 0x41: // i32.const
			v, err := r.I32()
			if err != nil || !t.pushImm(uint64(uint32(v)), mtI32) {
				return false
			}
		case 0x42: // i64.const
			v, err := r.I64()
			if err != nil || !t.pushImm(uint64(v), mtI64) {
				return false
			}
		case 0x43: // f32.const
			bs, err := r.Bytes(4)
			if err != nil || !t.pushImm(uint64(binary.LittleEndian.Uint32(bs)), mtF32) {
				return false
			}
		case 0x44: // f64.const
			bs, err := r.Bytes(8)
			if err != nil || !t.pushImm(binary.LittleEndian.Uint64(bs), mtF64) {
				return false
			}

		default:
			if !t.emitNumeric(op) {
				return false
			}
		}
	}
	return false
}

func t0BlockRes(bt byte) machineType {
	switch bt {
	case 0x7F:
		return mtI32
	case 0x7E:
		return mtI64
	case 0x7D:
		return mtF32
	case 0x7C:
		return mtF64
	default:
		return t0MTNone
	}
}

func (t *t0Compiler) handleEnd() bool {
	cur := &t.ctrl[t.cp-1]
	t.cp--
	if cur.kind == t0CFunc {
		if !cur.unreachable && cur.resType != t0MTNone {
			if !t.emitBlockResult(cur.resType, true) {
				return false
			}
		}
		return true
	}
	if !cur.unreachable {
		if !t.emitBlockResult(cur.resType, true) {
			return false
		}
		t.popUnreachable(cur.height)
	} else {
		t.popUnreachable(cur.height)
	}
	endOff := t.a.Len()
	if cur.elseBranch >= 0 {
		if !t.patchBranch(cur.elseBranch, endOff) {
			return false
		}
	}
	for id := cur.brHead; id >= 0; id = t.brNext[id] {
		if !t.patchBranch(t.brSite[id], endOff) {
			return false
		}
	}
	// If block produces a result and is reachable (either fell through or had a br), push canonical X0/V0.
	if cur.resType != t0MTNone {
		if cur.resType.isFloat() {
			idx, r := t.allocFP()
			t.a.FmovReg(r, 0, cur.resType == mtF64)
			if !t.pushFPReg(idx, cur.resType) {
				return false
			}
		} else {
			idx, r := t.allocGP()
			if cur.resType == mtI32 {
				t.a.MovReg32(r, X0)
			} else {
				t.a.MovReg64(r, X0)
			}
			if !t.pushGPReg(idx, cur.resType) {
				return false
			}
		}
	}
	return true
}

func (t *t0Compiler) skipUnreachableOp(op byte, r *wasm.Reader) bool {
	switch {
	case op == 0x00 || op == 0x01 || op == 0x0F || op == 0x1A || op == 0x1B:
		return true
	case op == 0x0C || op == 0x0D || op == 0x10 || (op >= 0x20 && op <= 0x24):
		_, err := r.U32()
		return err == nil
	case op == 0x0E:
		cnt, err := r.U32()
		if err != nil {
			return false
		}
		for i := uint32(0); i <= cnt; i++ {
			if _, err := r.U32(); err != nil {
				return false
			}
		}
		return true
	case op == 0x11:
		if _, err := r.U32(); err != nil {
			return false
		}
		_, err := r.U32()
		return err == nil
	case op == 0x3F || op == 0x40:
		_, err := r.U32()
		return err == nil
	case op == 0xFC:
		sub, err := r.U32()
		return err == nil && sub <= 7
	case op >= 0x28 && op <= 0x3E:
		align, err := r.U32()
		if err != nil || align >= 64 {
			return false
		}
		_, err = r.U32()
		return err == nil
	case op == 0x41:
		_, err := r.I32()
		return err == nil
	case op == 0x42:
		_, err := r.I64()
		return err == nil
	case op == 0x43:
		_, err := r.Bytes(4)
		return err == nil
	case op == 0x44:
		_, err := r.Bytes(8)
		return err == nil
	case op >= 0x45 && op <= 0xC4:
		return true
	default:
		return false
	}
}

func (t *t0Compiler) emitMemAddr(r *wasm.Reader) (uint32, bool) {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return 0, false // multi-memory bit 64 -> fallback to T1
	}
	off, err := r.U32()
	if err != nil {
		return 0, false
	}
	if _, ok := t.popGPTo(X17); !ok {
		return 0, false
	}
	t.a.AddExtUXTW(X16, linMemReg, X17)
	if off != 0 {
		t.a.MovImm64(X17, uint64(off))
		t.a.Add64(X16, X16, X17)
	}
	return 0, true
}

func (t *t0Compiler) emitLoad(op byte, r *wasm.Reader) bool {
	if _, ok := t.emitMemAddr(r); !ok {
		return false
	}
	switch op {
	case 0x28: // i32.load
		idx, dst := t.allocGP()
		t.a.Load32(dst, X16, 0)
		return t.pushGPReg(idx, mtI32)
	case 0x29: // i64.load
		idx, dst := t.allocGP()
		t.a.Load64(dst, X16, 0)
		return t.pushGPReg(idx, mtI64)
	case 0x2A: // f32.load
		idx, dst := t.allocFP()
		t.a.LdrS(dst, X16, 0)
		return t.pushFPReg(idx, mtF32)
	case 0x2B: // f64.load
		idx, dst := t.allocFP()
		t.a.LdrD(dst, X16, 0)
		return t.pushFPReg(idx, mtF64)
	case 0x2C: // i32.load8_s
		idx, dst := t.allocGP()
		t.a.LdrsbImm(dst, X16, 0, false)
		return t.pushGPReg(idx, mtI32)
	case 0x2D: // i32.load8_u
		idx, dst := t.allocGP()
		t.a.LdrIdx(dst, X16, ZR, 1, false, false)
		return t.pushGPReg(idx, mtI32)
	case 0x2E: // i32.load16_s
		idx, dst := t.allocGP()
		t.a.LdrshImm(dst, X16, 0, false)
		return t.pushGPReg(idx, mtI32)
	case 0x2F: // i32.load16_u
		idx, dst := t.allocGP()
		t.a.LdrIdx(dst, X16, ZR, 2, false, false)
		return t.pushGPReg(idx, mtI32)
	case 0x30: // i64.load8_s
		idx, dst := t.allocGP()
		t.a.LdrsbImm(dst, X16, 0, true)
		return t.pushGPReg(idx, mtI64)
	case 0x31: // i64.load8_u
		idx, dst := t.allocGP()
		t.a.LdrIdx(dst, X16, ZR, 1, false, true)
		return t.pushGPReg(idx, mtI64)
	case 0x32: // i64.load16_s
		idx, dst := t.allocGP()
		t.a.LdrshImm(dst, X16, 0, true)
		return t.pushGPReg(idx, mtI64)
	case 0x33: // i64.load16_u
		idx, dst := t.allocGP()
		t.a.LdrIdx(dst, X16, ZR, 2, false, true)
		return t.pushGPReg(idx, mtI64)
	case 0x34: // i64.load32_s
		idx, dst := t.allocGP()
		t.a.LdrswImm(dst, X16, 0)
		return t.pushGPReg(idx, mtI64)
	case 0x35: // i64.load32_u
		idx, dst := t.allocGP()
		t.a.Load32(dst, X16, 0)
		return t.pushGPReg(idx, mtI64)
	}
	return false
}

func (t *t0Compiler) emitStore(op byte, r *wasm.Reader) bool {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return false
	}
	off, err := r.U32()
	if err != nil {
		return false
	}
	if op == 0x38 || op == 0x39 { // f32.store / f64.store
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		t.a.AddExtUXTW(X16, linMemReg, X17)
		if off != 0 {
			t.a.MovImm64(X17, uint64(off))
			t.a.Add64(X16, X16, X17)
		}
		if op == 0x39 {
			t.a.StrD(X16, 0, 0)
		} else {
			t.a.StrS(X16, 0, 0)
		}
		return true
	}
	if _, ok := t.popGPTo(X0); !ok {
		return false
	}
	if _, ok := t.popGPTo(X17); !ok {
		return false
	}
	t.a.AddExtUXTW(X16, linMemReg, X17)
	if off != 0 {
		t.a.MovImm64(X17, uint64(off))
		t.a.Add64(X16, X16, X17)
	}
	switch op {
	case 0x36, 0x3E: // i32.store, i64.store32
		t.a.Store32(X0, X16, 0)
	case 0x37: // i64.store
		t.a.Store64(X0, X16, 0)
	case 0x3A, 0x3C: // i32.store8, i64.store8
		t.a.StrIdx(X0, X16, ZR, 1)
	case 0x3B, 0x3D: // i32.store16, i64.store16
		t.a.StrIdx(X0, X16, ZR, 2)
	default:
		return false
	}
	return true
}

func (t *t0Compiler) emitNumeric(op byte) bool {
	switch op {
	// i32 comparisons
	case 0x45: // i32.eqz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.a.CmpImm32(X16, 0)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, a64.CondEQ)
		return t.pushGPReg(idx, mtI32)
	case 0x46, 0x47, 0x48, 0x49, 0x4A, 0x4B, 0x4C, 0x4D, 0x4E, 0x4F:
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.a.CmpReg32(X16, X17)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, t0IntCmpCond(op-0x46))
		return t.pushGPReg(idx, mtI32)

	// i64 comparisons
	case 0x50: // i64.eqz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.a.CmpImm64(X16, 0)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, a64.CondEQ)
		return t.pushGPReg(idx, mtI32)
	case 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5A:
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.a.CmpReg64(X16, X17)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, t0IntCmpCond(op-0x51))
		return t.pushGPReg(idx, mtI32)

	// f32 / f64 comparisons
	case 0x5B, 0x5C, 0x5D, 0x5E, 0x5F, 0x60:
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		t.a.Fcmp(0, 1, false)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, t0FloatCmpCond(op-0x5B))
		return t.pushGPReg(idx, mtI32)
	case 0x61, 0x62, 0x63, 0x64, 0x65, 0x66:
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		t.a.Fcmp(0, 1, true)
		idx, dst := t.allocGP()
		t.a.Cset32(dst, t0FloatCmpCond(op-0x61))
		return t.pushGPReg(idx, mtI32)

	// i32 unary
	case 0x67: // i32.clz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Clz(dst, X16, true)
		return t.pushGPReg(idx, mtI32)
	case 0x68: // i32.ctz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Rbit(dst, X16, true)
		t.a.Clz(dst, dst, true)
		return t.pushGPReg(idx, mtI32)
	case 0x69: // i32.popcnt
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.MovReg32(X16, X16)
		t.a.FmovFromGpr(0, X16, true)
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E205800)                // CNT V0.8B, V0.8B
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E31B800)                // ADDV B0, V0.8B
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E013C00|uint32(dst&31)) // UMOV Wd, V0.B[0]
		return t.pushGPReg(idx, mtI32)

	// i32 binary
	case 0x6A, 0x6B, 0x6C, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78:
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		switch op {
		case 0x6A:
			t.a.Add32(dst, X16, X17)
		case 0x6B:
			t.a.Sub32(dst, X16, X17)
		case 0x6C:
			t.a.Mul32(dst, X16, X17)
		case 0x71:
			t.a.And32(dst, X16, X17)
		case 0x72:
			t.a.Orr32(dst, X16, X17)
		case 0x73:
			t.a.Eor32(dst, X16, X17)
		case 0x74:
			t.a.Lslv32(dst, X16, X17)
		case 0x75:
			t.a.Asrv32(dst, X16, X17)
		case 0x76:
			t.a.Lsrv32(dst, X16, X17)
		case 0x77: // rotl32(a, b) = rotr32(a, -b)
			t.a.Sub32(X17, ZR, X17)
			t.a.Rorv32(dst, X16, X17)
		case 0x78:
			t.a.Rorv32(dst, X16, X17)
		}
		return t.pushGPReg(idx, mtI32)

	case 0x6D, 0x6E, 0x6F, 0x70: // i32 div/rem
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.recordTrapSite(trapDivZero, t.a.Cbz32(X17))
		idx, dst := t.allocGP()
		switch op {
		case 0x6D: // div_s: trap if X16 == -2^31 && X17 == -1
			t.a.MovImm32(X0, -1)
			t.a.CmpReg32(X17, X0)
			ok1 := t.a.Bcond(a64.CondNE)
			t.a.MovImm32(X0, -0x80000000)
			t.a.CmpReg32(X16, X0)
			t.trapBranchCond(a64.CondEQ, trapDivOverflow)
			t.a.PatchBranch19(ok1, t.a.Len())
			t.a.Sdiv32(dst, X16, X17)
		case 0x6E: // div_u
			t.a.Udiv32(dst, X16, X17)
		case 0x6F: // rem_s (INT_MIN % -1 == 0 on ARM64 SDIV+MSUB)
			t.a.Sdiv32(X0, X16, X17)
			t.a.Msub32(dst, X0, X17, X16)
		case 0x70: // rem_u
			t.a.Udiv32(X0, X16, X17)
			t.a.Msub32(dst, X0, X17, X16)
		}
		return t.pushGPReg(idx, mtI32)

	// i64 unary
	case 0x79: // i64.clz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Clz(dst, X16, false)
		return t.pushGPReg(idx, mtI64)
	case 0x7A: // i64.ctz
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Rbit(dst, X16, false)
		t.a.Clz(dst, dst, false)
		return t.pushGPReg(idx, mtI64)
	case 0x7B: // i64.popcnt
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.FmovFromGpr(0, X16, true)
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E205800)                // CNT V0.8B, V0.8B
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E31B800)                // ADDV B0, V0.8B
		t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x0E013C00|uint32(dst&31)) // UMOV Wd, V0.B[0]
		return t.pushGPReg(idx, mtI64)

	// i64 binary
	case 0x7C, 0x7D, 0x7E, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8A:
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		switch op {
		case 0x7C:
			t.a.Add64(dst, X16, X17)
		case 0x7D:
			t.a.Sub64(dst, X16, X17)
		case 0x7E:
			t.a.Mul64(dst, X16, X17)
		case 0x83:
			t.a.And64(dst, X16, X17)
		case 0x84:
			t.a.Orr64(dst, X16, X17)
		case 0x85:
			t.a.Eor64(dst, X16, X17)
		case 0x86:
			t.a.Lslv64(dst, X16, X17)
		case 0x87:
			t.a.Asrv64(dst, X16, X17)
		case 0x88:
			t.a.Lsrv64(dst, X16, X17)
		case 0x89:
			t.a.Sub64(X17, ZR, X17)
			t.a.Rorv64(dst, X16, X17)
		case 0x8A:
			t.a.Rorv64(dst, X16, X17)
		}
		return t.pushGPReg(idx, mtI64)

	case 0x7F, 0x80, 0x81, 0x82: // i64 div/rem
		if _, ok := t.popGPTo(X17); !ok {
			return false
		}
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		t.recordTrapSite(trapDivZero, t.a.Cbz64(X17))
		idx, dst := t.allocGP()
		switch op {
		case 0x7F: // div_s
			t.a.MovImm64(X0, ^uint64(0))
			t.a.CmpReg64(X17, X0)
			ok1 := t.a.Bcond(a64.CondNE)
			t.a.MovImm64(X0, 1<<63)
			t.a.CmpReg64(X16, X0)
			t.trapBranchCond(a64.CondEQ, trapDivOverflow)
			t.a.PatchBranch19(ok1, t.a.Len())
			t.a.Sdiv64(dst, X16, X17)
		case 0x80:
			t.a.Udiv64(dst, X16, X17)
		case 0x81:
			t.a.Sdiv64(X0, X16, X17)
			t.a.Msub64(dst, X0, X17, X16)
		case 0x82:
			t.a.Udiv64(X0, X16, X17)
			t.a.Msub64(dst, X0, X17, X16)
		}
		return t.pushGPReg(idx, mtI64)

	// f32/f64 binary arith
	case 0x92, 0x93, 0x94, 0x95: // f32 add/sub/mul/div
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		switch op {
		case 0x92:
			t.a.Fadd(dst, 0, 1, false)
		case 0x93:
			t.a.Fsub(dst, 0, 1, false)
		case 0x94:
			t.a.Fmul(dst, 0, 1, false)
		case 0x95:
			t.a.Fdiv(dst, 0, 1, false)
		}
		return t.pushFPReg(idx, mtF32)

	case 0xA0, 0xA1, 0xA2, 0xA3: // f64 add/sub/mul/div
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		switch op {
		case 0xA0:
			t.a.Fadd(dst, 0, 1, true)
		case 0xA1:
			t.a.Fsub(dst, 0, 1, true)
		case 0xA2:
			t.a.Fmul(dst, 0, 1, true)
		case 0xA3:
			t.a.Fdiv(dst, 0, 1, true)
		}
		return t.pushFPReg(idx, mtF64)

	// f32/f64 unary ops
	case 0x8B, 0x8C, 0x8D, 0x8E, 0x8F, 0x90, 0x91: // f32 abs/neg/ceil/floor/trunc/nearest/sqrt
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		switch op {
		case 0x8B: // f32.abs: FABS Sd, S0 (0x1E20C000)
			t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x1E20C000|uint32(dst&31))
		case 0x8C: // f32.neg: FNEG Sd, S0 (0x1E214000)
			t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x1E214000|uint32(dst&31))
		case 0x8D:
			t.a.Frint(dst, 0, false, 'p')
		case 0x8E:
			t.a.Frint(dst, 0, false, 'm')
		case 0x8F:
			t.a.Frint(dst, 0, false, 'z')
		case 0x90:
			t.a.Frint(dst, 0, false, 'n')
		case 0x91:
			t.a.Fsqrt(dst, 0, false)
		}
		return t.pushFPReg(idx, mtF32)
	case 0x99, 0x9A, 0x9B, 0x9C, 0x9D, 0x9E, 0x9F: // f64 abs/neg/ceil/floor/trunc/nearest/sqrt
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		switch op {
		case 0x99: // f64.abs: FABS Dd, D0 (0x1E60C000)
			t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x1E60C000|uint32(dst&31))
		case 0x9A: // f64.neg: FNEG Dd, D0 (0x1E614000)
			t.a.B = binary.LittleEndian.AppendUint32(t.a.B, 0x1E614000|uint32(dst&31))
		case 0x9B:
			t.a.Frint(dst, 0, true, 'p')
		case 0x9C:
			t.a.Frint(dst, 0, true, 'm')
		case 0x9D:
			t.a.Frint(dst, 0, true, 'z')
		case 0x9E:
			t.a.Frint(dst, 0, true, 'n')
		case 0x9F:
			t.a.Fsqrt(dst, 0, true)
		}
		return t.pushFPReg(idx, mtF64)

	case 0x98: // f32.copysign
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		t.a.FmovToGpr(X16, 0, false)
		t.a.FmovToGpr(X17, 1, false)
		t.a.MovImm32(X0, 0x7FFFFFFF)
		t.a.And32(X16, X16, X0)
		t.a.MovImm32(X0, -0x80000000)
		t.a.And32(X17, X17, X0)
		t.a.Orr32(X16, X16, X17)
		idx, dst := t.allocFP()
		t.a.FmovFromGpr(dst, X16, false)
		return t.pushFPReg(idx, mtF32)
	case 0xA6: // f64.copysign
		if _, ok := t.popFPTo(1); !ok {
			return false
		}
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		t.a.FmovToGpr(X16, 0, true)
		t.a.FmovToGpr(X17, 1, true)
		t.a.MovImm64(X0, 0x7FFFFFFFFFFFFFFF)
		t.a.And64(X16, X16, X0)
		t.a.MovImm64(X0, 1<<63)
		t.a.And64(X17, X17, X0)
		t.a.Orr64(X16, X16, X17)
		idx, dst := t.allocFP()
		t.a.FmovFromGpr(dst, X16, true)
		return t.pushFPReg(idx, mtF64)

	case 0xA8, 0xA9, 0xAA, 0xAB, 0xAE, 0xAF, 0xB0, 0xB1: // trapping float->int trunc
		dstWide := op >= 0xAE
		srcF64 := op == 0xAA || op == 0xAB || op == 0xB0 || op == 0xB1
		signed := op == 0xA8 || op == 0xAA || op == 0xAE || op == 0xB0
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		minBits, maxBits := truncLimitBits(signed, srcF64, dstWide)
		if srcF64 {
			t.a.MovImm64(X16, minBits)
			t.a.FmovFromGpr(1, X16, true)
			t.a.Fcmp(0, 1, true)
			t.trapBranchCond(a64.CondLE, trapTruncOverflow)
			t.a.MovImm64(X16, maxBits)
			t.a.FmovFromGpr(1, X16, true)
			t.a.Fcmp(0, 1, true)
			t.trapBranchCond(a64.CondGE, trapTruncOverflow)
		} else {
			t.a.MovImm32(X16, int32(minBits))
			t.a.FmovFromGpr(1, X16, false)
			t.a.Fcmp(0, 1, false)
			t.trapBranchCond(a64.CondLE, trapTruncOverflow)
			t.a.MovImm32(X16, int32(maxBits))
			t.a.FmovFromGpr(1, X16, false)
			t.a.Fcmp(0, 1, false)
			t.trapBranchCond(a64.CondGE, trapTruncOverflow)
		}
		idx, dst := t.allocGP()
		if signed {
			t.a.Fcvtzs(dst, 0, srcF64, dstWide)
		} else {
			t.a.Fcvtzu(dst, 0, srcF64, dstWide)
		}
		if dstWide {
			return t.pushGPReg(idx, mtI64)
		}
		return t.pushGPReg(idx, mtI32)

	// Conversions & sign extensions
	case 0xA7: // i32.wrap_i64
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.MovReg32(dst, X16)
		return t.pushGPReg(idx, mtI32)
	case 0xAC: // i64.extend_i32_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxtw(dst, X16)
		return t.pushGPReg(idx, mtI64)
	case 0xAD: // i64.extend_i32_u
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.MovReg32(dst, X16)
		return t.pushGPReg(idx, mtI64)
	case 0xB2, 0xB3, 0xB4, 0xB5, 0xB7, 0xB8, 0xB9, 0xBA: // convert int -> float
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocFP()
		switch op {
		case 0xB2:
			t.a.Scvtf(dst, X16, false, false)
			return t.pushFPReg(idx, mtF32)
		case 0xB3:
			t.a.Ucvtf(dst, X16, false, false)
			return t.pushFPReg(idx, mtF32)
		case 0xB4:
			t.a.Scvtf(dst, X16, false, true)
			return t.pushFPReg(idx, mtF32)
		case 0xB5:
			t.a.Ucvtf(dst, X16, false, true)
			return t.pushFPReg(idx, mtF32)
		case 0xB7:
			t.a.Scvtf(dst, X16, true, false)
			return t.pushFPReg(idx, mtF64)
		case 0xB8:
			t.a.Ucvtf(dst, X16, true, false)
			return t.pushFPReg(idx, mtF64)
		case 0xB9:
			t.a.Scvtf(dst, X16, true, true)
			return t.pushFPReg(idx, mtF64)
		case 0xBA:
			t.a.Ucvtf(dst, X16, true, true)
			return t.pushFPReg(idx, mtF64)
		}
	case 0xB6: // f32.demote_f64
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		t.a.FcvtD2S(dst, 0)
		return t.pushFPReg(idx, mtF32)
	case 0xBB: // f64.promote_f32
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocFP()
		t.a.FcvtS2D(dst, 0)
		return t.pushFPReg(idx, mtF64)
	case 0xBC: // i32.reinterpret_f32
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.FmovToGpr(dst, 0, false)
		return t.pushGPReg(idx, mtI32)
	case 0xBD: // i64.reinterpret_f64
		if _, ok := t.popFPTo(0); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.FmovToGpr(dst, 0, true)
		return t.pushGPReg(idx, mtI64)
	case 0xBE: // f32.reinterpret_i32
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocFP()
		t.a.FmovFromGpr(dst, X16, false)
		return t.pushFPReg(idx, mtF32)
	case 0xBF: // f64.reinterpret_i64
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocFP()
		t.a.FmovFromGpr(dst, X16, true)
		return t.pushFPReg(idx, mtF64)
	case 0xC0: // i32.extend8_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxtb(dst, X16, true)
		return t.pushGPReg(idx, mtI32)
	case 0xC1: // i32.extend16_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxth(dst, X16, true)
		return t.pushGPReg(idx, mtI32)
	case 0xC2: // i64.extend8_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxtb(dst, X16, false)
		return t.pushGPReg(idx, mtI64)
	case 0xC3: // i64.extend16_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxth(dst, X16, false)
		return t.pushGPReg(idx, mtI64)
	case 0xC4: // i64.extend32_s
		if _, ok := t.popGPTo(X16); !ok {
			return false
		}
		idx, dst := t.allocGP()
		t.a.Sxtw(dst, X16)
		return t.pushGPReg(idx, mtI64)
	}
	return false
}

func t0IntCmpCond(off byte) Cond {
	switch off {
	case 0:
		return a64.CondEQ
	case 1:
		return a64.CondNE
	case 2:
		return a64.CondLT
	case 3:
		return a64.CondCC
	case 4:
		return a64.CondGT
	case 5:
		return a64.CondHI
	case 6:
		return a64.CondLE
	case 7:
		return a64.CondLS
	case 8:
		return a64.CondGE
	default:
		return a64.CondCS
	}
}

func (t *t0Compiler) t0GlobalType(idx uint32) (wasm.GlobalType, bool) {
	return t.m.GlobalTypeByIndex(idx)
}

func t0FloatCmpCond(off byte) Cond {
	switch off {
	case 0: // eq
		return a64.CondEQ
	case 1: // ne (true if unordered too -> NE)
		return a64.CondNE
	case 2: // lt (MI = N==1, false on NaN)
		return a64.CondMI
	case 3: // gt
		return a64.CondGT
	case 4: // le (LS = C==0 || Z==1, false on NaN since NaN sets C=1,V=1,Z=0)
		return a64.CondLS
	default: // ge
		return a64.CondGE
	}
}
