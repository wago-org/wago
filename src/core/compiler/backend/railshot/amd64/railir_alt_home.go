// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"os"
	"slices"
	"strings"
	"sync/atomic"
)

type irAltHomeKind uint8

const (
	irAltNone     irAltHomeKind = iota
	irAltHi32                   // packed into bits 32..63 of read-only i32 GP reg (BMI2 RORX/SHL/OR)
	irAltFPScalar               // scalar XMM home (MOVD/MOVQ; bits 0..63 only)
	irAltFPLane32               // 32-bit XMM lane 0..3 (PINSRD/PEXTRD; SSE4.1)
	irAltFPLane64               // 64-bit XMM lane 0..1 (PINSRQ/PEXTRQ; SSE4.1)
)

type irAltHome struct {
	kind irAltHomeKind
	reg  Reg
	lane uint8
}

type irPosRange struct {
	start int32
	end   int32
}

type amd64AltHomePolicy struct {
	enableTierA  bool // hi32 of read-only i32 GP host via 1-cycle BMI2 RORX
	enableTierB1 bool // scalar XMM spill (MOVD/MOVQ)
	enableTierB2 bool // multi-lane XMM packing (PINSRD/PEXTRD, PINSRQ/PEXTRQ)
	enableTierD  bool // stack-slot re-compaction
}

func defaultAMD64AltHomePolicy() amd64AltHomePolicy {
	// Default: disabled on amd64. On x86-64, L1D stack spill slots ([RSP+off])
	// fold directly into ALU/CMP/IMUL instructions with 4-cycle store-to-load
	// forwarding, whereas GP<->XMM spills incur cross-domain latency and hi32
	// GP packing risks 32-bit zero-extension clobbers. Opt-in via WAGO_AMD64_ALT_HOME.
	v := strings.TrimSpace(strings.ToLower(os.Getenv("WAGO_AMD64_ALT_HOME")))
	switch v {
	case "tiera", "hi32":
		return amd64AltHomePolicy{enableTierA: true, enableTierD: true}
	case "b1":
		return amd64AltHomePolicy{enableTierA: true, enableTierB1: true, enableTierD: true}
	case "b1b2", "all":
		return amd64AltHomePolicy{enableTierA: true, enableTierB1: true, enableTierB2: true, enableTierD: true}
	default:
		return amd64AltHomePolicy{}
	}
}

var amd64AltHomeCfg = defaultAMD64AltHomePolicy()

// SetAMD64AltHomeMode overrides the active AMD64 alt-home policy (used by tests/benchmarks).
func SetAMD64AltHomeMode(mode string) {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case "off", "0", "false", "none":
		amd64AltHomeCfg = amd64AltHomePolicy{}
	case "tiera", "hi32":
		amd64AltHomeCfg = amd64AltHomePolicy{enableTierA: true, enableTierD: true}
	case "b1":
		amd64AltHomeCfg = amd64AltHomePolicy{enableTierA: true, enableTierB1: true, enableTierD: true}
	default:
		amd64AltHomeCfg = amd64AltHomePolicy{enableTierA: true, enableTierB1: true, enableTierB2: true, enableTierD: true}
	}
}

// AMD64AltHomeAuditStats tracks alt-home spill elimination across compiled functions.
type AMD64AltHomeAuditStats struct {
	SpillingFuncs  atomic.Int64
	TotalGPSpills  atomic.Int64
	TierAAssigned  atomic.Int64
	TierB1Assigned atomic.Int64
	TierB2Assigned atomic.Int64
	SlotsSaved     atomic.Int64
}

var GlobalAMD64AltHomeAudit AMD64AltHomeAuditStats

func rangesOverlapAMD64(rs []irPosRange, s, e int32) bool {
	for _, r := range rs {
		if !(e <= r.start || s >= r.end) {
			return true
		}
	}
	return false
}

// assignAltSpillHomes promotes stack-spilled GP values into unused XMM registers
// (Tier B1: MOVD/MOVQ; Tier B2: multi-lane PINSRD/PEXTRD / PINSRQ/PEXTRQ) and
// re-compacts any remaining stack spill slots (Tier D).
// Fast path: returns immediately with zero work when f.numSpillGP == 0.
func (f *irFunc) assignAltSpillHomes(calleeSavedGP, calleeSavedFP, excludeGP regMask, hasSSE41, hasBMI2 bool) {
	cfg := amd64AltHomeCfg
	if f.numSpillGP == 0 || (!cfg.enableTierA && !cfg.enableTierB1 && !cfg.enableTierB2) {
		return
	}

	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}

	// Build exact [start, end] map from f.intervals.
	ivStart := irArenaMake[int32](f.tmpArena, nNodes)
	ivEnd := irArenaMake[int32](f.tmpArena, nNodes)
	for i := range ivStart {
		ivStart[i] = -1
		ivEnd[i] = -1
	}
	for idx := range f.intervals {
		iv := &f.intervals[idx]
		v := int(iv.val)
		if v >= 0 && v < nNodes {
			if ivStart[v] < 0 || iv.start < ivStart[v] {
				ivStart[v] = iv.start
			}
			if iv.end > ivEnd[v] {
				ivEnd[v] = iv.end
			}
		}
	}

	// Count x86-64 [RSP+off] memory-foldable ALU uses vs non-foldable uses per node.
	// Promoting a spilled GP value into an XMM register breaks [RSP+off] folding into
	// ADD/SUB/MUL/AND/OR/XOR (turning 1 fused uop into MOVQ+ALU + cross-domain stall).
	foldUses := irArenaMake[uint16](f.tmpArena, nNodes)
	otherUses := irArenaMake[uint16](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				if v := f.phiInputs[p.inStart+uint32(k)].val; v != railIRNoVal && int(v) < nNodes {
					otherUses[v]++
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irI32Add, irI64Add, irI32Mul, irI64Mul, irI32And, irI64And, irI32Or, irI64Or, irI32Xor, irI64Xor:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					foldUses[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
					foldUses[nd.arg1]++
				}
			case irI32Sub, irI64Sub:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					otherUses[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
					foldUses[nd.arg1]++
				}
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					if v := f.extraArgs[nd.arg0+k]; v != railIRNoVal && int(v) < nNodes {
						otherUses[v]++
					}
				}
			default:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					otherUses[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
					otherUses[nd.arg1]++
				}
				if nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes {
					otherUses[nd.arg2]++
				}
			}
		}
	}

	// Collect spilled GP candidates and native FP busy ranges.
	type spillCand struct {
		v       uint16
		start   int32
		end     int32
		weight  int64
		is64    bool
		isParam bool
		clobGP  regMask
		clobFP  regMask
	}
	var cands []spillCand
	var nativeFPBusy [16][]irPosRange
	var fpBusy [16][]irPosRange
	var gpWrites [16][]int32
	var gpNonI32Busy [16][]irPosRange
	var hi32Busy [16][]irPosRange

	var markNeeds64 func(v uint16, depth int)
	markNeeds64 = func(v uint16, depth int) {
		if depth > 3 || v == railIRNoVal || int(v) >= nNodes {
			return
		}
		vn := &f.nodes[v]
		if vn.dead || vn.typ.isFloat() {
			return
		}
		if vn.physReg != regNone && int(vn.physReg) < 16 {
			s, e := ivStart[v], ivEnd[v]
			if s < 0 {
				s, e = 0, 1<<30
			}
			gpNonI32Busy[vn.physReg] = append(gpNonI32Busy[vn.physReg], irPosRange{start: s, end: e})
		}
		// Walk through addressing expressions that emitMemAddr/remat can decompose into 64-bit SIB regs.
		if vn.op == irI32Add || vn.op == irI32Sub || vn.op == irI32Shl || vn.op == irSelect {
			markNeeds64(vn.arg0, depth+1)
			markNeeds64(vn.arg1, depth+1)
		} else if vn.op == irCopy {
			markNeeds64(vn.arg0, depth+1)
		} else if vn.op == irPhi && vn.physReg != regNone {
			p := &f.phis[vn.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				if inVal := f.phiInputs[p.inStart+uint32(k)].val; inVal != v {
					markNeeds64(inVal, depth+1)
				}
			}
		}
	}

	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		if nd.typ.isFloat() {
			if nd.physReg != regNone && int(nd.physReg) < 16 {
				s, e := ivStart[i], ivEnd[i]
				if s < 0 {
					s, e = 0, 1<<30
				}
				r := irPosRange{start: s, end: e}
				nativeFPBusy[nd.physReg] = append(nativeFPBusy[nd.physReg], r)
				fpBusy[nd.physReg] = append(fpBusy[nd.physReg], r)
			}
			continue
		}
		if nd.physReg != regNone && int(nd.physReg) < 16 {
			gpWrites[nd.physReg] = append(gpWrites[nd.physReg], nd.pos)
			if nd.op == irPhi {
				p := &f.phis[nd.arg0]
				for k := uint16(0); k < p.inCount; k++ {
					in := f.phiInputs[p.inStart+uint32(k)]
					if int(in.pred) < len(f.blocks) {
						gpWrites[nd.physReg] = append(gpWrites[nd.physReg], f.blocks[in.pred].endPos)
					}
					if nd.typ == mtI64 {
						markNeeds64(in.val, 0)
					}
				}
			}
			if nd.typ != mtI32 {
				s, e := ivStart[i], ivEnd[i]
				if s < 0 {
					s, e = 0, 1<<30
				}
				gpNonI32Busy[nd.physReg] = append(gpNonI32Busy[nd.physReg], irPosRange{start: s, end: e})
			}
		} else if nd.op == irPhi && nd.typ == mtI64 {
			p := &f.phis[nd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				markNeeds64(f.phiInputs[p.inStart+uint32(k)].val, 0)
			}
		}
		switch nd.op {
		case irLoad:
			markNeeds64(nd.arg0, 0)
			markNeeds64(nd.arg1, 0)
			markNeeds64(nd.arg2, 0)
		case irHostBase, irI64ExtendI32U, irMemGrow, irF32ConvertI32U, irF64ConvertI32U, irGlobalSet:
			markNeeds64(nd.arg0, 0)
		case irStore:
			markNeeds64(nd.arg0, 0)
			if nd.sub&^irMemFlagMask == irMemI64 {
				markNeeds64(nd.arg1, 0)
			}
			markNeeds64(nd.arg2, 0)
		case irCall:
			for k := uint16(0); k < nd.arg1; k++ {
				markNeeds64(f.extraArgs[nd.arg0+k], 0)
			}
		case irCallIndirect:
			markNeeds64(nd.arg2, 0)
			for k := uint16(0); k < nd.arg1; k++ {
				markNeeds64(f.extraArgs[nd.arg0+k], 0)
			}
		case irCopy, irSpillGap:
			if nd.typ == mtI64 {
				markNeeds64(nd.arg0, 0)
			}
		case irMemCopy, irMemFill:
			markNeeds64(nd.arg0, 0)
			markNeeds64(nd.arg1, 0)
			markNeeds64(nd.arg2, 0)
		case irI64Add, irI64Sub, irI64Mul, irI64DivS, irI64DivU, irI64RemS, irI64RemU, irI64MulDivCheck,
			irI64And, irI64Or, irI64Xor, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
			irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
			irI64Eqz, irI64Clz, irI64Ctz, irI64Popcnt, irI64Extend8S, irI64Extend16S, irI64Extend32S,
			irF32ConvertI64S, irF32ConvertI64U, irF64ConvertI64S, irF64ConvertI64U, irF64ReinterpretI64:
			markNeeds64(nd.arg0, 0)
			markNeeds64(nd.arg1, 0)
		case irSelect:
			if nd.typ == mtI64 {
				markNeeds64(nd.arg0, 0)
				markNeeds64(nd.arg1, 0)
			}
		}
		if ivStart[i] < 0 {
			continue
		}
		if nd.physReg != regNone || nd.homeSlot == railIRNoSlot || nd.remat || nd.op.isConst() {
			continue
		}
		if foldUses[i] > 0 && foldUses[i] >= otherUses[i] {
			continue
		}
		var clobG, clobF regMask
		s, e := ivStart[i], ivEnd[i]
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			if cs.nodeID == uint16(i) {
				continue
			}
			if s <= cs.pos && cs.pos <= e {
				clobG |= cs.clobGP
				clobF |= cs.clobFP
			}
		}
		var w int64 = 1
		if i < len(f.raWeight) && f.raWeight[i] > 0 {
			w = int64(f.raWeight[i])
		}
		cands = append(cands, spillCand{
			v:       uint16(i),
			start:   s,
			end:     e,
			weight:  w,
			is64:    nd.typ == mtI64,
			isParam: nd.op == irParam,
			clobGP:  clobG,
			clobFP:  clobF,
		})
	}
	for bi := range f.blocks {
		b := &f.blocks[bi]
		if b.term == irTermBrTable {
			markNeeds64(b.termCond, 0)
		} else if b.term == irTermReturn && f.resultType == mtI64 {
			markNeeds64(b.termCond, 0)
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if (b.term == irTermBrTable || b.term == irTermReturn) && b.termCond != railIRNoVal {
			markNeeds64(b.termCond, 0)
		}
	}

	if len(cands) == 0 {
		return
	}

	GlobalAMD64AltHomeAudit.SpillingFuncs.Add(1)
	GlobalAMD64AltHomeAudit.TotalGPSpills.Add(int64(len(cands)))

	// Sort hottest candidates first so hot spills get 1-insn Tier B1 scalar XMM.
	slices.SortFunc(cands, func(a, b spillCand) int {
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		return int(a.v) - int(b.v)
	})

	// Build XMM candidate pool: XMM2..XMM15 (XMM0, XMM1 are reserved FP scratch).
	// Prefer caller-saved XMM regs first, then callee-saved XMM regs (Tier B1 only!).
	var xmmPool [14]Reg
	nPool := 0
	for r := Reg(2); r <= 15; r++ {
		if !calleeSavedFP.has(r) {
			xmmPool[nPool] = r
			nPool++
		}
	}
	for r := Reg(2); r <= 15; r++ {
		if calleeSavedFP.has(r) {
			xmmPool[nPool] = r
			nPool++
		}
	}

	// Per-XMM multi-lane state:
	//   fpMode[r] == 0: unused by alt-home
	//   fpMode[r] == 1: Tier B1 scalar (lane 0 only, MOVD/MOVQ; fpLane0Node[r] tracks node)
	//   fpMode[r] == 2: Tier B2 4x32-bit (PINSRD/PEXTRD)
	//   fpMode[r] == 3: Tier B2 2x64-bit (PINSRQ/PEXTRQ)
	var fpMode [16]uint8
	var fpLane0Node [16]uint16
	var fpLane0Is64 [16]bool
	var fpLaneBusy [16][4][]irPosRange

	// Build GP host pool for Tier A (all allocatable GP regs, excluding scratch RAX/RCX/RDX, RBX/RSP and excludeGP).
	rawGPHost := [...]Reg{RDI, RSI, RBP, R8, R9, R10, R11, R12, R13, R14, R15}
	var gpHostPool [11]Reg
	nGPHost := 0
	for _, r := range rawGPHost {
		if !excludeGP.has(r) {
			gpHostPool[nGPHost] = r
			nGPHost++
		}
	}
	hasWriteInRange := func(ws []int32, s, e int32) bool {
		for _, p := range ws {
			if p >= s && p <= e {
				return true
			}
		}
		return false
	}

	altHomes := irArenaMake[irAltHome](f.arena, nNodes)
	assigned := 0

	for _, c := range cands {
		placed := false
		// If c.v is a call result, emitCall/emitCallIndirect restores saveGP/saveFP
		// AFTER commitGP/commitFP — never place c.v in a register that will be restored.
		var defCallSaveGP, defCallSaveFP regMask
		if f.callSiteOf != nil {
			if ci, ok := f.callSiteOf[c.v]; ok {
				defCallSaveGP = f.callSites[ci].saveGP
				defCallSaveFP = f.callSites[ci].saveFP
			}
		}

		// Tier A: hi32 of a read-only i32 GP host (1-cycle BMI2 RORX, zero host overhead!).
		if cfg.enableTierA && hasBMI2 && !c.is64 && !c.isParam {
			for gi := 0; gi < nGPHost; gi++ {
				r := gpHostPool[gi]
				if defCallSaveGP.has(r) || c.clobGP.has(r) {
					continue
				}
				if calleeSavedGP.has(r) && !f.usedCSGP.has(r) {
					continue
				}
				if rangesOverlapAMD64(hi32Busy[r], c.start, c.end) {
					continue
				}
				if rangesOverlapAMD64(gpNonI32Busy[r], c.start, c.end) {
					continue
				}
				if hasWriteInRange(gpWrites[r], c.start, c.end) {
					continue
				}
				altHomes[c.v] = irAltHome{kind: irAltHi32, reg: r}
				f.nodes[c.v].homeSlot = railIRNoSlot
				hi32Busy[r] = append(hi32Busy[r], irPosRange{start: c.start, end: c.end})
				GlobalAMD64AltHomeAudit.TierAAssigned.Add(1)
				assigned++
				placed = true
				break
			}
		}
		if placed {
			continue
		}

		// Tier B1: dedicated scalar XMM register (MOVD/MOVQ).
		if cfg.enableTierB1 {
			for pi := 0; pi < nPool; pi++ {
				r := xmmPool[pi]
				if defCallSaveFP.has(r) || c.clobFP.has(r) || fpMode[r] != 0 {
					continue
				}
				if rangesOverlapAMD64(fpBusy[r], c.start, c.end) {
					continue
				}
				altHomes[c.v] = irAltHome{kind: irAltFPScalar, reg: r}
				f.nodes[c.v].homeSlot = railIRNoSlot
				rng := irPosRange{start: c.start, end: c.end}
				fpBusy[r] = append(fpBusy[r], rng)
				fpLaneBusy[r][0] = append(fpLaneBusy[r][0], rng)
				fpMode[r] = 1
				fpLane0Node[r] = c.v
				fpLane0Is64[r] = c.is64
				if calleeSavedFP.has(r) {
					f.usedCSFP = f.usedCSFP.add(r)
				}
				GlobalAMD64AltHomeAudit.TierB1Assigned.Add(1)
				assigned++
				placed = true
				break
			}
		}
		if placed {
			continue
		}

		// Tier B2: multi-lane XMM packing (PINSRD/PEXTRD for 4xi32, PINSRQ/PEXTRQ for 2xi64).
		// Caller-saved XMM regs only (calleeSaveFP only preserves low 64 bits!).
		if cfg.enableTierB2 && hasSSE41 {
			wantMode := uint8(2)
			nLanes := 4
			laneKind := irAltFPLane32
			if c.is64 {
				wantMode = 3
				nLanes = 2
				laneKind = irAltFPLane64
			}
			for pi := 0; pi < nPool; pi++ {
				r := xmmPool[pi]
				if calleeSavedFP.has(r) || c.clobFP.has(r) {
					continue
				}
				if rangesOverlapAMD64(nativeFPBusy[r], c.start, c.end) {
					continue
				}
				if fpMode[r] == 1 {
					if fpLane0Is64[r] != c.is64 {
						continue
					}
					// Upgrade lane 0 from scalar MOVD/MOVQ to PINSRD/PINSRQ so writes preserve upper lanes.
					l0 := fpLane0Node[r]
					if c.is64 {
						altHomes[l0].kind = irAltFPLane64
					} else {
						altHomes[l0].kind = irAltFPLane32
					}
					altHomes[l0].lane = 0
					fpMode[r] = wantMode
				} else if fpMode[r] != wantMode {
					continue
				}
				foundLane := -1
				for l := 0; l < nLanes; l++ {
					if !rangesOverlapAMD64(fpLaneBusy[r][l], c.start, c.end) {
						foundLane = l
						break
					}
				}
				if foundLane < 0 {
					continue
				}
				altHomes[c.v] = irAltHome{kind: laneKind, reg: r, lane: uint8(foundLane)}
				f.nodes[c.v].homeSlot = railIRNoSlot
				rng := irPosRange{start: c.start, end: c.end}
				fpBusy[r] = append(fpBusy[r], rng)
				fpLaneBusy[r][foundLane] = append(fpLaneBusy[r][foundLane], rng)
				GlobalAMD64AltHomeAudit.TierB2Assigned.Add(1)
				assigned++
				placed = true
				break
			}
		}
	}

	if assigned == 0 {
		return
	}
	f.altHomes = altHomes

	// Tier D: re-compact remaining stack-spilled GP slots and rebase FP spill slots.
	if cfg.enableTierD {
		oldNumGP := f.numSpillGP
		var remGP []uint16
		for i := 0; i < nNodes; i++ {
			nd := &f.nodes[i]
			if nd.dead || nd.typ.isFloat() || nd.physReg != regNone || nd.homeSlot == railIRNoSlot || altHomes[i].kind != irAltNone {
				continue
			}
			remGP = append(remGP, uint16(i))
		}
		var slotBusy [][]irPosRange
		for _, v := range remGP {
			s, e := ivStart[v], ivEnd[v]
			if s < 0 {
				s, e = 0, 1<<30
			}
			chosen := -1
			for si := range slotBusy {
				if !rangesOverlapAMD64(slotBusy[si], s, e) {
					chosen = si
					break
				}
			}
			if chosen < 0 {
				chosen = len(slotBusy)
				slotBusy = append(slotBusy, nil)
			}
			slotBusy[chosen] = append(slotBusy[chosen], irPosRange{start: s, end: e})
			f.nodes[v].homeSlot = int16(chosen)
		}
		newNumGP := len(slotBusy)
		if newNumGP < oldNumGP {
			delta := int16(oldNumGP - newNumGP)
			for i := 0; i < nNodes; i++ {
				nd := &f.nodes[i]
				if nd.dead || !nd.typ.isFloat() || nd.physReg != regNone || nd.homeSlot == railIRNoSlot {
					continue
				}
				if nd.homeSlot >= int16(oldNumGP) {
					nd.homeSlot -= delta
				}
			}
			f.numSpillGP = newNumGP
			GlobalAMD64AltHomeAudit.SlotsSaved.Add(int64(delta))
		}
	}
}
