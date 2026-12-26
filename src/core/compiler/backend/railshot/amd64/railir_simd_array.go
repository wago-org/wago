// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	a64 "github.com/wago-org/wago/src/core/encoder/amd64"
)

// isSIMDArrayVectorizable reports whether 1-block self-loop hdrID matches a
// bit-exact 128-bit SSE2/SSE4.1 elementwise array pattern (i32x4 min-plus or
// general f64x2 elementwise DAG), so unrollCountedLoops preserves its 1-block
// form for tryEmitSIMDArrayPreLoop.
func (f *irFunc) isSIMDArrayVectorizable(hdrID uint16) bool {
	b := &f.blocks[hdrID]
	if !b.isLoopHdr || b.term != irTermBranch || len(b.preds) != 2 || b.termCond == railIRNoVal {
		return false
	}
	if (b.succ0 == hdrID) == (b.succ1 == hdrID) {
		return false
	}
	if len(b.nodes) < 6 || len(b.nodes) > 384 {
		return false
	}
	var rawSteps [5]uint32
	nRaw := 0
	var maxStep uint32
	for _, pnid := range b.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == hdrID {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if pnd.typ != mtI32 || bv == railIRNoVal {
			return false
		}
		bn := &f.nodes[bv]
		if bn.dead || bn.op != irI32Add {
			return false
		}
		var st uint32
		if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
			st = uint32(f.nodes[bn.arg1].imm64)
		} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
			st = uint32(f.nodes[bn.arg0].imm64)
		} else {
			return false
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != 16 {
			return false
		}
		if nRaw >= len(rawSteps) {
			return false
		}
		rawSteps[nRaw] = st
		nRaw++
		if st > maxStep {
			maxStep = st
		}
	}
	if nRaw == 0 || (maxStep != 4 && maxStep != 8 && maxStep != 16) {
		return false
	}
	step := maxStep
	nStep := 0
	var cntStep uint32
	for i := 0; i < nRaw; i++ {
		if rawSteps[i] == step {
			nStep++
		} else {
			if cntStep != 0 {
				return false
			}
			cntStep = rawSteps[i]
		}
	}
	if nStep == 0 || nStep > 4 {
		return false
	}
	if cntStep != 0 && !((step == 16 && (cntStep == 2 || cntStep == 4)) || (cntStep == 1 && (step == 8 || step == 4))) {
		return false
	}
	nStores := 0
	var storeSub uint8
	hasF64Op := false
	hasF32Op := false
	hasSelect := false
	for _, nid := range b.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irStore:
			fl := nd.sub & irMemFlagMask
			if fl != 0 && fl != irMemHostBaseFlag {
				return false
			}
			sub := nd.sub &^ irMemFlagMask
			if sub != irMemI32 && sub != irMemF32 && sub != irMemF64 {
				return false
			}
			if nStores == 0 {
				storeSub = sub
			} else if storeSub != sub {
				return false
			}
			nStores++
		case irLoad:
			fl := nd.sub & irMemFlagMask
			if fl != 0 && fl != irMemHostBaseFlag {
				return false
			}
			sub := nd.sub &^ irMemFlagMask
			if sub != irMemI32 && sub != irMemF32 && sub != irMemF64 {
				return false
			}
		case irI32Add, irI32Sub, irI32Ne, irI32Eq, irI32LtU, irI32Eqz, irHostBase:
		case irI32LtS:
			if nid != b.termCond {
				hasSelect = true
			}
		case irF64Add, irF64Sub, irF64Mul, irF64Div, irF64Neg:
			hasF64Op = true
		case irF32Add, irF32Sub, irF32Mul, irF32Div, irF32Neg:
			hasF32Op = true
		case irSelect, irI32LeS, irI32GtS, irI32GeS:
			hasSelect = true
		default:
			return false
		}
	}
	if storeSub == irMemI32 {
		return hasSelect && ((nStores == 1 && step == 4) || (nStores == 2 && step == 8) || (nStores == 4 && step == 16))
	}
	if storeSub == irMemF64 {
		return hasF64Op && !hasF32Op && !hasSelect &&
			(((nStores == 1 || nStores == 2) && step == 8) || ((nStores == 2 || nStores == 4) && step == 16))
	}
	if storeSub == irMemF32 {
		return hasF32Op && !hasF64Op && !hasSelect &&
			(((nStores == 1 || nStores == 2) && step == 4) || ((nStores == 4 || nStores == 8) && step == 16))
	}
	return false
}

// tryEmitSIMDArrayPreLoop emits a runtime-guarded 128-bit SSE2/SSE4.1 vector
// pre-loop at the start of 1-block bottom-tested self-loop bid and returns
// scalarOff (where the scalar tail loop starts), or -1 if not applicable.
// All patterns are 100% bit-exact with scalar Wasm execution:
//  1. i32x4 min-plus: dst[j] = smin(dst[j], src[j] + scalar) (SSE4.1 PMINSD)
//  2. General f64x2 elementwise DAG: FADD/FSUB/FMUL/FDIV/FNEG over contiguous
//     f64 loads and loop-invariant f64 values (baseline SSE2).
func (e *irEmitter) tryEmitSIMDArrayPreLoop(bid uint16) int {
	if !e.f.guardMode {
		return -1
	}
	b := &e.ir.blocks[bid]
	if !b.isLoopHdr || b.term != irTermBranch || len(b.preds) != 2 || b.termCond == railIRNoVal {
		return -1
	}
	backTrue := b.succ0 == bid
	backFalse := b.succ1 == bid
	if backTrue == backFalse {
		return -1
	}
	if len(b.nodes) < 6 || len(b.nodes) > 384 {
		return -1
	}
	gpM, fpM := e.collectEdgeMoves(bid, bid)
	if len(gpM) != 0 || len(fpM) != 0 {
		return -1
	}

	type stepPhi struct {
		id     uint16
		nextID uint16
		reg    Reg
		st     uint32
	}
	var rawPhis [5]stepPhi
	nRaw := 0
	var maxStep uint32
	for _, pnid := range b.phis {
		pnd := &e.ir.nodes[pnid]
		if pnd.dead {
			continue
		}
		pd := &e.ir.phis[pnd.arg0]
		if pd.inCount != 2 {
			return -1
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.inCount; k++ {
			if e.ir.phiInputs[pd.inStart+uint32(k)].pred == bid {
				bv = e.ir.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if pnd.typ != mtI32 || pnd.physReg == regNone || bv == railIRNoVal {
			return -1
		}
		r := pnd.physReg
		if r == RAX || r == RDX || r == RBX || r == RSP {
			return -1
		}
		bn := &e.ir.nodes[bv]
		if bn.dead || bn.op != irI32Add {
			return -1
		}
		var st uint32
		if bn.arg0 == pnid && e.ir.nodes[bn.arg1].op == irConstI32 {
			st = uint32(e.ir.nodes[bn.arg1].imm64)
		} else if bn.arg1 == pnid && e.ir.nodes[bn.arg0].op == irConstI32 {
			st = uint32(e.ir.nodes[bn.arg0].imm64)
		} else {
			return -1
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != 16 {
			return -1
		}
		if nRaw >= len(rawPhis) {
			return -1
		}
		rawPhis[nRaw] = stepPhi{id: pnid, nextID: bv, reg: r, st: st}
		nRaw++
		if st > maxStep {
			maxStep = st
		}
	}
	if nRaw == 0 || (maxStep != 4 && maxStep != 8 && maxStep != 16) {
		return -1
	}
	var stepPhis [4]stepPhi
	nStep := 0
	step := maxStep
	var cntPhi stepPhi
	var cntStep uint32
	for i := 0; i < nRaw; i++ {
		if rawPhis[i].st == step {
			if nStep >= len(stepPhis) {
				return -1
			}
			stepPhis[nStep] = rawPhis[i]
			nStep++
		} else {
			if cntStep != 0 {
				return -1
			}
			cntStep = rawPhis[i].st
			cntPhi = rawPhis[i]
		}
	}
	if nStep == 0 {
		return -1
	}
	hasCntPhi := cntStep != 0
	var cntByteShift byte
	if hasCntPhi {
		if cntStep == 4 && step == 16 {
			cntByteShift = 2
		} else if cntStep == 2 && step == 16 {
			cntByteShift = 3
		} else if cntStep == 1 && step == 8 {
			cntByteShift = 3
		} else if cntStep == 1 && step == 4 {
			cntByteShift = 2
		} else {
			return -1
		}
		for i := 0; i < nStep; i++ {
			if stepPhis[i].reg == cntPhi.reg {
				return -1
			}
		}
	}

	jReg := regNone
	var limitConst uint32
	limitReg := regNone
	hasLimitConst := false
	condNd := &e.ir.nodes[b.termCond]
	if condNd.dead {
		return -1
	}
	findStepPhiByNext := func(nid uint16) Reg {
		if hasCntPhi {
			if cntPhi.nextID == nid {
				return cntPhi.reg
			}
			return regNone
		}
		for i := 0; i < nStep; i++ {
			if stepPhis[i].nextID == nid {
				return stepPhis[i].reg
			}
		}
		return regNone
	}
	isSafeInvGPOrSlot := func(v uint16) (Reg, int16, bool) {
		if v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return regNone, railIRNoSlot, false
		}
		vn := &e.ir.nodes[v]
		if vn.dead || vn.block == bid || vn.typ.isFloat() {
			return regNone, railIRNoSlot, false
		}
		if vn.physReg != regNone {
			r := vn.physReg
			if r == RAX || r == RDX || r == RBX || r == RSP {
				return regNone, railIRNoSlot, false
			}
			if hasCntPhi && r == cntPhi.reg {
				return regNone, railIRNoSlot, false
			}
			for i := 0; i < nStep; i++ {
				if stepPhis[i].reg == r {
					return regNone, railIRNoSlot, false
				}
			}
			return r, railIRNoSlot, true
		}
		if vn.homeSlot != railIRNoSlot {
			return regNone, vn.homeSlot, true
		}
		return regNone, railIRNoSlot, false
	}
	isSafeInvGP := func(v uint16) (Reg, bool) {
		r, _, ok := isSafeInvGPOrSlot(v)
		return r, ok && r != regNone
	}

	condIsLtU := false
	condIsLtS := false
	switch {
	case backTrue && findStepPhiByNext(b.termCond) != regNone:
		jReg = findStepPhiByNext(b.termCond)
		hasLimitConst, limitConst = true, 0
	case condNd.op == irI32Eqz && backFalse && findStepPhiByNext(condNd.arg0) != regNone:
		jReg = findStepPhiByNext(condNd.arg0)
		hasLimitConst, limitConst = true, 0
	case (condNd.op == irI32Ne && backTrue) || (condNd.op == irI32Eq && backFalse) || (condNd.op == irI32LtU && backTrue) || (condNd.op == irI32LtS && backTrue):
		condIsLtU = condNd.op == irI32LtU && backTrue
		condIsLtS = condNd.op == irI32LtS && backTrue
		jReg = findStepPhiByNext(condNd.arg0)
		if jReg == regNone {
			return -1
		}
		ln := &e.ir.nodes[condNd.arg1]
		if ln.op == irConstI32 {
			hasLimitConst, limitConst = true, uint32(ln.imm64)
			if condIsLtU && limitConst == 0 {
				return -1
			}
		} else if r, ok := isSafeInvGP(condNd.arg1); ok {
			limitReg = r
		} else {
			return -1
		}
	default:
		return -1
	}

	var stores [8]uint16
	nStores := 0
	totalLoads := 0
	for _, nid := range b.nodes {
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		if nd.op == irStore {
			if nStores >= len(stores) {
				return -1
			}
			stores[nStores] = nid
			nStores++
			continue
		}
		if nd.op == irLoad {
			totalLoads++
			continue
		}
		if !nd.op.isPure() {
			return -1
		}
	}
	if nStores == 0 {
		return -1
	}

	type loadSet struct {
		ids [64]uint16
		n   int
	}
	addLoadID := func(ls *loadSet, id uint16) bool {
		for i := 0; i < ls.n; i++ {
			if ls.ids[i] == id {
				return true
			}
		}
		if ls.n >= len(ls.ids) {
			return false
		}
		ls.ids[ls.n] = id
		ls.n++
		return true
	}

	// linAddr represents a Wasm linear memory address of the form:
	//   uint64(uint32(invBase + phiReg + addOff)) + uint64(memOff)
	// Keeping addOff (32-bit wrapping i32.add) separate from memOff (64-bit
	// Wasm memarg.offset) preserves exact Wasm wrap/OOB trap semantics.
	type linAddr struct {
		phiReg  Reg
		invBase Reg
		invSlot int16
		addOff  uint32
		memOff  uint32
	}
	linAddrShiftedBy := func(la, lb linAddr, delta uint32) bool {
		if la.phiReg != lb.phiReg || la.invBase != lb.invBase || la.invSlot != lb.invSlot {
			return false
		}
		if la.addOff == lb.addOff && uint64(la.memOff)+uint64(delta) == uint64(lb.memOff) {
			return true
		}
		if la.memOff == lb.memOff && la.addOff+delta == lb.addOff {
			return true
		}
		return false
	}
	findStepPhiReg := func(v uint16) Reg {
		for i := 0; i < nStep; i++ {
			if stepPhis[i].id == v {
				return stepPhis[i].reg
			}
		}
		return regNone
	}
	var matchAdd func(v uint16, addOff uint32, depth int) (Reg, Reg, int16, uint32, bool)
	matchAdd = func(v uint16, addOff uint32, depth int) (Reg, Reg, int16, uint32, bool) {
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return regNone, regNone, railIRNoSlot, 0, false
		}
		if pr := findStepPhiReg(v); pr != regNone {
			return pr, regNone, railIRNoSlot, addOff, true
		}
		vn := &e.ir.nodes[v]
		if vn.dead || vn.op != irI32Add {
			return regNone, regNone, railIRNoSlot, 0, false
		}
		a0, a1 := vn.arg0, vn.arg1
		if e.ir.nodes[a1].op == irConstI32 {
			return matchAdd(a0, addOff+uint32(e.ir.nodes[a1].imm64), depth+1)
		}
		if e.ir.nodes[a0].op == irConstI32 {
			return matchAdd(a1, addOff+uint32(e.ir.nodes[a0].imm64), depth+1)
		}
		if pr := findStepPhiReg(a0); pr != regNone {
			if ib, islot, ok := isSafeInvGPOrSlot(a1); ok {
				return pr, ib, islot, addOff, true
			}
		}
		if pr := findStepPhiReg(a1); pr != regNone {
			if ib, islot, ok := isSafeInvGPOrSlot(a0); ok {
				return pr, ib, islot, addOff, true
			}
		}
		return regNone, regNone, railIRNoSlot, 0, false
	}
	matchAddr := func(v uint16, memOff uint32) (linAddr, bool) {
		if v != railIRNoVal && int(v) < len(e.ir.nodes) && e.ir.nodes[v].op == irHostBase {
			v = e.ir.nodes[v].arg0
		}
		pr, ib, islot, ao, ok := matchAdd(v, 0, 0)
		if !ok {
			return linAddr{}, false
		}
		return linAddr{phiReg: pr, invBase: ib, invSlot: islot, addOff: ao, memOff: memOff}, true
	}
	memFlagsOK := func(sub uint8) bool {
		fl := sub & irMemFlagMask
		return fl == 0 || fl == irMemHostBaseFlag
	}

	// Use exact per-loop-header live GP/FP register masks computed at end of runRegAlloc.
	usedGP := uint32(b.loopLiveGP)
	usedFP := uint32(b.loopEntryFP)
	if limitReg != regNone {
		usedGP |= 1 << uint(limitReg)
	}
	for i := 0; i < nStep; i++ {
		usedGP |= 1 << uint(stepPhis[i].reg)
	}
	if hasCntPhi {
		usedGP |= 1 << uint(cntPhi.reg)
	}

	var freeXMM [16]Reg
	nFreeXMM := 0
	freeXMM[nFreeXMM] = 0
	nFreeXMM++
	freeXMM[nFreeXMM] = 1
	nFreeXMM++
	for r := Reg(2); r <= 15; r++ {
		if !e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) == 0 {
			freeXMM[nFreeXMM] = r
			nFreeXMM++
		}
	}

	// Free caller-saved GP regs (excluding RAX, RDX which are always available, RBX=linMem, RSP).
	candGP := [...]Reg{RCX, R8, R9, R10, R11, RDI, RSI}
	var freeGP [7]Reg
	nFreeGP := 0
	for _, r := range candGP {
		if !e.f.calleeSavedGPMask.has(r) && (usedGP&(1<<uint(r))) == 0 {
			freeGP[nFreeGP] = r
			nFreeGP++
		}
	}
	baseLiveGP := uint32(1<<uint(RAX) | 1<<uint(RDX) | 1<<uint(RBX) | 1<<uint(RBP) | 1<<uint(RSP))
	if limitReg != regNone {
		baseLiveGP |= 1 << uint(limitReg)
	}
	for i := 0; i < nStep; i++ {
		baseLiveGP |= 1 << uint(stepPhis[i].reg)
	}
	if hasCntPhi {
		baseLiveGP |= 1 << uint(cntPhi.reg)
	}
	borrowGP := func(need int, extraLive uint32) (regs [8]Reg, borrowed [8]Reg, nBorrowed int, ok bool) {
		if need > len(regs) {
			return regs, borrowed, 0, false
		}
		got := 0
		var picked uint32
		for i := 0; i < nFreeGP && got < need; i++ {
			r := freeGP[i]
			if extraLive&(1<<uint(r)) != 0 {
				continue
			}
			regs[got] = r
			picked |= 1 << uint(r)
			got++
		}
		if got < need && e.simdSaveOff >= 0 {
			forbid := baseLiveGP | extraLive | picked
			borrowPool := [...]Reg{RCX, R8, R9, R10, R11, RDI, RSI, R12, R13, R14, R15}
			for _, r := range borrowPool {
				if got >= need {
					break
				}
				if forbid&(1<<uint(r)) != 0 {
					continue
				}
				regs[got] = r
				borrowed[nBorrowed] = r
				nBorrowed++
				got++
			}
		}
		return regs, borrowed, nBorrowed, got == need
	}
	isBorrowedReg := func(r Reg, borrowed [8]Reg, nBorrowed int) bool {
		for i := 0; i < nBorrowed; i++ {
			if borrowed[i] == r {
				return true
			}
		}
		return false
	}

	// Helper: compute vecBytes into RAX (aligned to vecAlign in {16, 32}, leaving >=1 scalar iter).
	emitRemAndVecBytes := func(a *a64.Asm, vecAlign int32) int {
		var skipJumps [6]int
		nSkip := 0
		addSkip := func(j int) {
			skipJumps[nSkip] = j
			nSkip++
		}
		if condIsLtS {
			if hasLimitConst {
				if limitConst == 0 {
					a.XorSelf32(RAX)
				} else {
					a.MovImm32(RAX, int32(limitConst))
				}
			} else {
				a.MovRegReg32(RAX, limitReg)
			}
			a.AluRR(0x39, RAX, jReg, false) // CMP EAX, jReg (signed)
			addSkip(a.JccPlaceholder(condLE))
			a.AluRR(0x29, RAX, jReg, false) // SUB EAX, jReg (diff >= 1)
		} else if condIsLtU {
			// Bottom-tested jNext = (j + stepOfJ) <u limit:
			stepOfJ := step
			if hasCntPhi {
				stepOfJ = cntStep
			}
			a.LeaDispW(RDX, jReg, int32(stepOfJ), false) // EDX = jNext (32-bit wrap)
			if hasLimitConst {
				if limitConst == 0 {
					a.XorSelf32(RAX)
				} else {
					a.MovImm32(RAX, int32(limitConst))
				}
			} else {
				a.MovRegReg32(RAX, limitReg)
			}
			a.AluRR(0x29, RAX, RDX, false) // SUB EAX, EDX
			addSkip(a.JccPlaceholder(condBE)) // limit <=u jNext
			if hasCntPhi {
				// RAX = diff >= 1; nIter = diff / cntStep leaves >= 1 scalar tail iter.
				// Round down to multiple of (vecAlign/16) vector iters when step==16, etc.
				if cntStep == 4 && step == 16 {
					a.ShiftImm(5, RAX, 2, false) // nIter = diff >> 2
					if vecAlign == 32 {
						a.AluRI(4, RAX, -2, false) // multiple of 2 iters = 32B
					}
					a.TestSelf(RAX, false)
					addSkip(a.JccPlaceholder(condE))
					a.TestImm(RAX, 0xF0000000, false)
					addSkip(a.JccPlaceholder(condNE))
					a.ShiftImm(4, RAX, 4, false) // vecBytes = nIter << 4
				} else if cntStep == 2 && step == 16 {
					a.ShiftImm(5, RAX, 1, false)
					if vecAlign == 32 {
						a.AluRI(4, RAX, -2, false)
					}
					a.TestSelf(RAX, false)
					addSkip(a.JccPlaceholder(condE))
					a.TestImm(RAX, 0xF0000000, false)
					addSkip(a.JccPlaceholder(condNE))
					a.ShiftImm(4, RAX, 4, false)
				} else if cntStep == 1 && step == 8 {
					mask := int32(-2)
					if vecAlign == 32 {
						mask = -4
					}
					a.AluRI(4, RAX, mask, false)
					a.TestSelf(RAX, false)
					addSkip(a.JccPlaceholder(condE))
					a.TestImm(RAX, 0xE0000000, false)
					addSkip(a.JccPlaceholder(condNE))
					a.ShiftImm(4, RAX, 3, false)
				} else { // cntStep == 1 && step == 4
					mask := int32(-4)
					if vecAlign == 32 {
						mask = -8
					}
					a.AluRI(4, RAX, mask, false)
					a.TestSelf(RAX, false)
					addSkip(a.JccPlaceholder(condE))
					a.TestImm(RAX, 0xC0000000, false)
					addSkip(a.JccPlaceholder(condNE))
					a.ShiftImm(4, RAX, 2, false)
				}
				okJmp := a.JmpPlaceholder()
				skipOff := a.Len()
				for si := 0; si < nSkip; si++ {
					a.PatchRel32(skipJumps[si], skipOff)
				}
				skipAll := a.JmpPlaceholder()
				a.PatchRel32(okJmp, a.Len())
				return skipAll
			}
			a.AluRI(4, RAX, -vecAlign, false)
			a.TestSelf(RAX, false)
			addSkip(a.JccPlaceholder(condE))
			okJmp := a.JmpPlaceholder()
			skipOff := a.Len()
			for si := 0; si < nSkip; si++ {
				a.PatchRel32(skipJumps[si], skipOff)
			}
			skipAll := a.JmpPlaceholder()
			a.PatchRel32(okJmp, a.Len())
			return skipAll
		} else {
			if hasLimitConst {
				if limitConst == 0 {
					a.XorSelf32(RAX)
				} else {
					a.MovImm32(RAX, int32(limitConst))
				}
			} else {
				a.MovRegReg32(RAX, limitReg)
			}
			a.AluRR(0x29, RAX, jReg, false) // SUB EAX, jReg
		}
		if hasCntPhi {
			if !condIsLtS && cntStep > 1 {
				a.TestImm(RAX, cntStep-1, false)
				addSkip(a.JccPlaceholder(condNE))
			}
			a.AluRI(5, RAX, 1, false)
			addSkip(a.JccPlaceholder(condB))
			if cntStep == 4 && step == 16 {
				a.ShiftImm(5, RAX, 2, false)
				if vecAlign == 32 {
					a.AluRI(4, RAX, -2, false)
				}
				a.TestSelf(RAX, false)
				addSkip(a.JccPlaceholder(condE))
				a.TestImm(RAX, 0xF0000000, false)
				addSkip(a.JccPlaceholder(condNE))
				a.ShiftImm(4, RAX, 4, false)
			} else if cntStep == 2 && step == 16 {
				a.ShiftImm(5, RAX, 1, false)
				if vecAlign == 32 {
					a.AluRI(4, RAX, -2, false)
				}
				a.TestSelf(RAX, false)
				addSkip(a.JccPlaceholder(condE))
				a.TestImm(RAX, 0xF0000000, false)
				addSkip(a.JccPlaceholder(condNE))
				a.ShiftImm(4, RAX, 4, false)
			} else if cntStep == 1 && step == 8 {
				mask := int32(-2)
				if vecAlign == 32 {
					mask = -4
				}
				a.AluRI(4, RAX, mask, false)
				a.TestSelf(RAX, false)
				addSkip(a.JccPlaceholder(condE))
				a.TestImm(RAX, 0xE0000000, false)
				addSkip(a.JccPlaceholder(condNE))
				a.ShiftImm(4, RAX, 3, false)
			} else {
				mask := int32(-4)
				if vecAlign == 32 {
					mask = -8
				}
				a.AluRI(4, RAX, mask, false)
				a.TestSelf(RAX, false)
				addSkip(a.JccPlaceholder(condE))
				a.TestImm(RAX, 0xC0000000, false)
				addSkip(a.JccPlaceholder(condNE))
				a.ShiftImm(4, RAX, 2, false)
			}
			okJmp := a.JmpPlaceholder()
			skipOff := a.Len()
			for si := 0; si < nSkip; si++ {
				a.PatchRel32(skipJumps[si], skipOff)
			}
			skipAll := a.JmpPlaceholder()
			a.PatchRel32(okJmp, a.Len())
			return skipAll
		}
		if !condIsLtS && step > 1 {
			a.TestImm(RAX, step-1, false)
			addSkip(a.JccPlaceholder(condNE))
		}
		a.AluRI(5, RAX, int32(step), false)
		addSkip(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -vecAlign, false)
		a.TestSelf(RAX, false)
		addSkip(a.JccPlaceholder(condE))
		okJmp := a.JmpPlaceholder()
		skipOff := a.Len()
		for si := 0; si < nSkip; si++ {
			a.PatchRel32(skipJumps[si], skipOff)
		}
		skipAll := a.JmpPlaceholder()
		a.PatchRel32(okJmp, a.Len())
		return skipAll
	}

	emitComputeAddr32 := func(a *a64.Asm, dst Reg, la linAddr) {
		if la.invBase != regNone {
			a.LeaScaledW(dst, la.invBase, la.phiReg, 0, int32(la.addOff), false)
		} else if la.invSlot != railIRNoSlot {
			a.LoadRsp32(dst, e.spillOff(la.invSlot))
			a.LeaScaledW(dst, dst, la.phiReg, 0, int32(la.addOff), false)
		} else if la.addOff != 0 {
			a.LeaDispW(dst, la.phiReg, int32(la.addOff), false)
		} else {
			a.MovRegReg32(dst, la.phiReg)
		}
	}

	emitAddU32To64 := func(a *a64.Asm, dst Reg, imm uint32) {
		if imm == 0 {
			return
		}
		if imm <= 0x7FFF_FFFF {
			a.AluRI(0, dst, int32(imm), true)
			return
		}
		a.MovImm32(RDX, int32(imm))
		a.Add64(dst, RDX)
	}

	// emitMemRangeGuard computes validated 64-bit Wasm byte offset
	//   eaStart64 = uint64(uint32(invBase + phiReg + la.addOff)) + uint64(la.memOff)
	// into dstReg, guarding:
	//   1) 32-bit no-wrap for base32 + addSpan + RAX (vecBytes)
	//   2) 64-bit bounds eaStart64 + eaSpan + RAX <= [RBX - bdCurBytes]
	emitMemRangeGuard := func(a *a64.Asm, la linAddr, addSpan, eaSpan uint32, dstReg Reg) (skips []int) {
		emitComputeAddr32(a, dstReg, la)
		a.MovRegReg32(RDX, dstReg)
		if addSpan != 0 {
			a.AluRI(0, RDX, int32(addSpan), false)
			skips = append(skips, a.JccPlaceholder(condB))
		}
		a.AluRR(0x01, RDX, RAX, false)
		skips = append(skips, a.JccPlaceholder(condB))
		emitAddU32To64(a, dstReg, la.memOff)
		a.MovReg64(RDX, dstReg)
		if eaSpan != 0 {
			a.AluRI(0, RDX, int32(eaSpan), true)
		}
		a.Add64(RDX, RAX)
		a.AluRM(0x3B, RDX, RBX, -int32(bdCurBytes), true)
		skips = append(skips, a.JccPlaceholder(condA))
		return skips
	}

	advanceAllStepPhis := func(a *a64.Asm, vecBytesReg Reg) {
		for i := 0; i < nStep; i++ {
			a.AluRR(0x01, stepPhis[i].reg, vecBytesReg, false)
		}
		if hasCntPhi {
			a.MovRegReg32(RDX, vecBytesReg)
			a.ShiftImm(5, RDX, cntByteShift, false)
			a.AluRR(0x01, cntPhi.reg, RDX, false)
		}
	}

	patchSkips := func(a *a64.Asm, skips []int, target int) {
		for _, sk := range skips {
			a.PatchRel32(sk, target)
		}
	}

	hasSSE41 := e.f.sc == nil || e.f.sc.amd64Features.Has(shared.AMD64SSE41)

	// =========================================================================
	// Pattern 1: i32x4 Min-Plus (floyd-warshall): dst[j] = smin(dst[j], src[j] + scalar)
	// =========================================================================
	if hasSSE41 && nFreeXMM >= 3 &&
		((nStores == 1 && step == 4) || (nStores == 2 && step == 8) || (nStores == 4 && step == 16)) {
		type minPlusLane struct {
			dstA, srcA     linAddr
			scalarReg      Reg
			scalarLoadAddr Reg
			scalarFromLoad bool
		}
		var matchedLoads loadSet
		matchMinPlusStore := func(stID uint16) (minPlusLane, bool) {
			var res minPlusLane
			st := &e.ir.nodes[stID]
			if st.sub != irMemI32 {
				return res, false
			}
			da, ok := matchAddr(st.arg0, st.imm32)
			if !ok {
				return res, false
			}
			res.dstA = da
			sel := &e.ir.nodes[st.arg1]
			if sel.dead || sel.op != irSelect || sel.typ != mtI32 {
				return res, false
			}
			cmpNd := &e.ir.nodes[sel.arg2]
			if cmpNd.dead {
				return res, false
			}
			var vA, vB uint16
			switch cmpNd.op {
			case irI32GtS, irI32GeS:
				if cmpNd.arg0 == sel.arg1 && cmpNd.arg1 == sel.arg0 {
					vA, vB = sel.arg0, sel.arg1
				} else {
					return res, false
				}
			case irI32LtS, irI32LeS:
				if cmpNd.arg0 == sel.arg0 && cmpNd.arg1 == sel.arg1 {
					vA, vB = sel.arg0, sel.arg1
				} else {
					return res, false
				}
			default:
				return res, false
			}
			var dstLdID, addID uint16
			if e.ir.nodes[vA].op == irLoad && e.ir.nodes[vB].op == irI32Add {
				dstLdID, addID = vA, vB
			} else if e.ir.nodes[vB].op == irLoad && e.ir.nodes[vA].op == irI32Add {
				dstLdID, addID = vB, vA
			} else {
				return res, false
			}
			dld := &e.ir.nodes[dstLdID]
			if dld.sub != irMemI32 {
				return res, false
			}
			dlda, ok := matchAddr(dld.arg0, dld.imm32)
			if !ok || dlda != da || !addLoadID(&matchedLoads, dstLdID) {
				return res, false
			}
			an := &e.ir.nodes[addID]
			matchSrcAndScalar := func(srcV, scV uint16) bool {
				sld := &e.ir.nodes[srcV]
				if sld.dead || sld.op != irLoad || sld.sub != irMemI32 {
					return false
				}
				sa, okS := matchAddr(sld.arg0, sld.imm32)
				if !okS {
					return false
				}
				if r, okR := isSafeInvGP(scV); okR {
					if !addLoadID(&matchedLoads, srcV) {
						return false
					}
					res.srcA = sa
					res.scalarReg = r
					return true
				}
				scn := &e.ir.nodes[scV]
				if !scn.dead && scn.op == irLoad && scn.sub == irMemI32 && scn.imm32 == 0 {
					if ar, okAR := isSafeInvGP(scn.arg0); okAR {
						if !addLoadID(&matchedLoads, srcV) || !addLoadID(&matchedLoads, scV) {
							return false
						}
						res.srcA = sa
						res.scalarLoadAddr = ar
						res.scalarFromLoad = true
						return true
					}
				}
				return false
			}
			if !matchSrcAndScalar(an.arg0, an.arg1) && !matchSrcAndScalar(an.arg1, an.arg0) {
				return res, false
			}
			return res, true
		}

		var lanes [4]minPlusLane
		allOK := true
		for i := 0; i < nStores; i++ {
			l, ok := matchMinPlusStore(stores[i])
			if !ok {
				allOK = false
				break
			}
			lanes[i] = l
		}
		if allOK {
			for i := 1; i < nStores; i++ {
				if !linAddrShiftedBy(lanes[0].dstA, lanes[i].dstA, uint32(i*4)) ||
					!linAddrShiftedBy(lanes[0].srcA, lanes[i].srcA, uint32(i*4)) ||
					lanes[i].scalarFromLoad != lanes[0].scalarFromLoad ||
					lanes[i].scalarReg != lanes[0].scalarReg || lanes[i].scalarLoadAddr != lanes[0].scalarLoadAddr {
					allOK = false
					break
				}
			}
		}
		if allOK && matchedLoads.n != totalLoads {
			allOK = false
		}
		if allOK {
			var extraLive uint32
			if lanes[0].dstA.invBase != regNone {
				extraLive |= 1 << uint(lanes[0].dstA.invBase)
			}
			if lanes[0].srcA.invBase != regNone {
				extraLive |= 1 << uint(lanes[0].srcA.invBase)
			}
			if lanes[0].scalarFromLoad {
				extraLive |= 1 << uint(lanes[0].scalarLoadAddr)
			} else if lanes[0].scalarReg != regNone {
				extraLive |= 1 << uint(lanes[0].scalarReg)
			}
			wantGP := 2
			if lanes[0].scalarFromLoad {
				wantGP = 3
			}
			gpRegs, borrowed, nBorrowed, okGP := borrowGP(wantGP, extraLive)
			hasRemReg := okGP && wantGP == 3
			if !okGP && wantGP == 3 {
				gpRegs, borrowed, nBorrowed, okGP = borrowGP(2, extraLive)
			}
			if !okGP {
				allOK = false
			}
			if allOK {
				a := e.f.a
				dstPtr := gpRegs[0]
				srcPtr := gpRegs[1]
				vTmp := freeXMM[0]
				vDst := freeXMM[1]
				vSc := freeXMM[2]
				if !isBorrowedReg(dstPtr, borrowed, nBorrowed) {
					e.ir.simdClobGP = e.ir.simdClobGP.add(dstPtr)
				}
				if !isBorrowedReg(srcPtr, borrowed, nBorrowed) {
					e.ir.simdClobGP = e.ir.simdClobGP.add(srcPtr)
				}
				e.ir.simdClobFP = e.ir.simdClobFP.add(vTmp).add(vDst).add(vSc)

				skipRem := emitRemAndVecBytes(a, 16) // RAX = vecBytes (multiple of 16, >= 16)
				for i := 0; i < nBorrowed; i++ {
					a.StoreRsp64(e.simdSaveOff+int32(8*i), borrowed[i])
				}
				var skips []int

				// Guard dst and src for 32-bit wrap and current Wasm memory length.
				skips = append(skips, emitMemRangeGuard(a, lanes[0].dstA, 0, 0, dstPtr)...)
				skips = append(skips, emitMemRangeGuard(a, lanes[0].srcA, 0, 0, srcPtr)...)
				if lanes[0].scalarFromLoad {
					// Guard [sAddr, sAddr+4) <= current Wasm memory length.
					a.LeaDisp(RDX, lanes[0].scalarLoadAddr, 4)
					a.AluRM(0x3B, RDX, RBX, -int32(bdCurBytes), true)
					skips = append(skips, a.JccPlaceholder(condA))
				}

				// 64-bit disjointness or exact equality: dst == src || dst+vecBytes <= src || src+vecBytes <= dst.
				a.Cmp64(dstPtr, srcPtr)
				okEq := a.JccPlaceholder(condE)
				a.MovReg64(RDX, dstPtr)
				a.Add64(RDX, RAX)
				a.Cmp64(RDX, srcPtr)
				okD1 := a.JccPlaceholder(condBE)
				a.MovReg64(RDX, srcPtr)
				a.Add64(RDX, RAX)
				a.Cmp64(RDX, dstPtr)
				okD2 := a.JccPlaceholder(condBE)
				skips = append(skips, a.JmpPlaceholder())
				guardOK := a.Len()
				a.PatchRel32(okEq, guardOK)
				a.PatchRel32(okD1, guardOK)
				a.PatchRel32(okD2, guardOK)

				// Helper to emit the i32 min-plus vector loop:
				// - AVX2: 256-bit i32x8 (2x unrolled 64B/iter when nFreeXMM >= 5, plus 32B/16B tail)
				// - SSE4.1: 128-bit i32x4 (2x unrolled 32B/iter + 16B tail)
				useAVX2MinPlus := e.f.cpuHas(shared.AMD64AVX2)
				emitVecLoop := func(cntReg Reg) {
					if useAVX2MinPlus {
						a.AluRI(7, cntReg, 32, false)
						brTail16 := a.JccPlaceholder(condB)
						a.YInsertI128(vSc, vSc, vSc, 1)
						if nFreeXMM >= 5 {
							vTmp2 := freeXMM[3]
							vDst2 := freeXMM[4]
							e.ir.simdClobFP = e.ir.simdClobFP.add(vTmp2).add(vDst2)
							a.AluRI(7, cntReg, 64, false)
							brRem32 := a.JccPlaceholder(condB)
							loop64 := a.Len()
							a.YMovdquLoadDisp(vTmp, srcPtr, 0)
							a.YMovdquLoadDisp(vTmp2, srcPtr, 32)
							a.YPaddd(vTmp, vTmp, vSc)
							a.YPaddd(vTmp2, vTmp2, vSc)
							a.YMovdquLoadDisp(vDst, dstPtr, 0)
							a.YMovdquLoadDisp(vDst2, dstPtr, 32)
							a.YPminsd(vDst, vDst, vTmp)
							a.YPminsd(vDst2, vDst2, vTmp2)
							a.YMovdquStoreDisp(dstPtr, 0, vDst)
							a.YMovdquStoreDisp(dstPtr, 32, vDst2)
							a.AluRI(0, dstPtr, 64, true)
							a.AluRI(0, srcPtr, 64, true)
							a.AluRI(5, cntReg, 64, false)
							a.AluRI(7, cntReg, 64, false)
							a.PatchRel32(a.JccPlaceholder(condAE), loop64)
							a.PatchRel32(brRem32, a.Len())
						}
						a.AluRI(7, cntReg, 32, false)
						brDone32 := a.JccPlaceholder(condB)
						loop32 := a.Len()
						a.YMovdquLoadDisp(vTmp, srcPtr, 0)
						a.YPaddd(vTmp, vTmp, vSc)
						a.YMovdquLoadDisp(vDst, dstPtr, 0)
						a.YPminsd(vDst, vDst, vTmp)
						a.YMovdquStoreDisp(dstPtr, 0, vDst)
						a.AluRI(0, dstPtr, 32, true)
						a.AluRI(0, srcPtr, 32, true)
						a.AluRI(5, cntReg, 32, false)
						a.AluRI(7, cntReg, 32, false)
						a.PatchRel32(a.JccPlaceholder(condAE), loop32)
						a.PatchRel32(brDone32, a.Len())
						a.VZeroUpper()

						a.PatchRel32(brTail16, a.Len())
						a.AluRI(7, cntReg, 0, false)
						brDone16 := a.JccPlaceholder(condE)
						a.MovdquLoadDisp(vTmp, srcPtr, 0)
						a.SseRR(0x66, 0xFE, vTmp, vSc, false)
						a.MovdquLoadDisp(vDst, dstPtr, 0)
						a.SseMapRR(0x66, 0x38, 0x39, vDst, vTmp)
						a.MovdquStoreDisp(dstPtr, 0, vDst)
						a.AluRI(0, dstPtr, 16, true)
						a.AluRI(0, srcPtr, 16, true)
						a.PatchRel32(brDone16, a.Len())
						return
					}
					if nFreeXMM >= 5 {
						vTmp2 := freeXMM[3]
						vDst2 := freeXMM[4]
						e.ir.simdClobFP = e.ir.simdClobFP.add(vTmp2).add(vDst2)
						a.AluRI(7, cntReg, 32, false)
						brTail := a.JccPlaceholder(condB)
						loop32 := a.Len()
						a.MovdquLoadDisp(vTmp, srcPtr, 0)
						a.MovdquLoadDisp(vTmp2, srcPtr, 16)
						a.SseRR(0x66, 0xFE, vTmp, vSc, false)
						a.SseRR(0x66, 0xFE, vTmp2, vSc, false)
						a.MovdquLoadDisp(vDst, dstPtr, 0)
						a.MovdquLoadDisp(vDst2, dstPtr, 16)
						a.SseMapRR(0x66, 0x38, 0x39, vDst, vTmp)
						a.SseMapRR(0x66, 0x38, 0x39, vDst2, vTmp2)
						a.MovdquStoreDisp(dstPtr, 0, vDst)
						a.MovdquStoreDisp(dstPtr, 16, vDst2)
						a.AluRI(0, dstPtr, 32, true)
						a.AluRI(0, srcPtr, 32, true)
						a.AluRI(5, cntReg, 32, false)
						a.AluRI(7, cntReg, 32, false)
						a.PatchRel32(a.JccPlaceholder(condAE), loop32)

						a.PatchRel32(brTail, a.Len())
						a.AluRI(7, cntReg, 0, false)
						brDone := a.JccPlaceholder(condE)
						a.MovdquLoadDisp(vTmp, srcPtr, 0)
						a.SseRR(0x66, 0xFE, vTmp, vSc, false)
						a.MovdquLoadDisp(vDst, dstPtr, 0)
						a.SseMapRR(0x66, 0x38, 0x39, vDst, vTmp)
						a.MovdquStoreDisp(dstPtr, 0, vDst)
						a.AluRI(0, dstPtr, 16, true)
						a.AluRI(0, srcPtr, 16, true)
						a.PatchRel32(brDone, a.Len())
						return
					}
					loopTop := a.Len()
					a.MovdquLoadDisp(vTmp, srcPtr, 0)
					a.SseRR(0x66, 0xFE, vTmp, vSc, false) // PADDD vTmp, vSc
					a.MovdquLoadDisp(vDst, dstPtr, 0)
					a.SseMapRR(0x66, 0x38, 0x39, vDst, vTmp) // PMINSD vDst, vTmp
					a.MovdquStoreDisp(dstPtr, 0, vDst)
					a.AluRI(0, dstPtr, 16, true)
					a.AluRI(0, srcPtr, 16, true)
					a.AluRI(5, cntReg, 16, false)
					brLoop := a.JccPlaceholder(condNE)
					a.PatchRel32(brLoop, loopTop)
				}

				if !lanes[0].scalarFromLoad {
					a.MovGprToXmm(vSc, lanes[0].scalarReg, false)
					a.Pshufd(vSc, vSc, 0x00)
					a.AluRR(0x01, dstPtr, RBX, true)
					a.AluRR(0x01, srcPtr, RBX, true)
					advanceAllStepPhis(a, RAX)
					emitVecLoop(RAX)
					restoreOff := a.Len()
					patchSkips(a, skips, restoreOff)
					for i := 0; i < nBorrowed; i++ {
						a.LoadRsp64(borrowed[i], e.simdSaveOff+int32(8*i))
					}
					scalarOff := a.Len()
					a.PatchRel32(skipRem, scalarOff)
					return scalarOff
				}

				// scalarFromLoad == true: check byte-range overlap between [sAddr, sAddr+4) and [dstStart, dstStart+vecBytes).
				// Disjoint (sAddr >= dstEnd || sAddr + 4 <= dstStart): fast single vector loop.
				// Fully inside one 16-byte chunk (dstStart <= sAddr < dstEnd && (sAddr - dstStart) & 15 <= 12):
				//   bit-exact prefix (preBytes) + 4-element scalar bridge + suffix (sufBytes).
				// Unaligned straddling (dstStart or 16-byte chunk boundary): skip to scalar.
				sAddrReg := lanes[0].scalarLoadAddr
				a.MovReg64(RDX, dstPtr)
				a.Add64(RDX, RAX)
				a.Cmp64(sAddrReg, RDX)
				brFast1 := a.JccPlaceholder(condAE) // sAddr >= dstEnd -> disjoint

				a.Cmp64(sAddrReg, dstPtr)
				brInRange := a.JccPlaceholder(condAE) // sAddr >= dstStart -> split path
				// sAddr < dstStart: disjoint iff sAddr + 4 <= dstStart, else straddles dstStart -> skip.
				a.LeaDisp(RDX, sAddrReg, 4)
				a.Cmp64(RDX, dstPtr)
				brFast2 := a.JccPlaceholder(condBE)
				skips = append(skips, a.JmpPlaceholder())

				// --- Split path (dstStart <= sAddr < dstStart+vecBytes) ---
				a.PatchRel32(brInRange, a.Len())
				if !hasRemReg {
					skips = append(skips, a.JmpPlaceholder())
				} else {
					remReg := gpRegs[2]
					if !isBorrowedReg(remReg, borrowed, nBorrowed) {
						e.ir.simdClobGP = e.ir.simdClobGP.add(remReg)
					}

					// rel = sAddr - dstStart; reject if [sAddr, sAddr+4) straddles a 16-byte chunk boundary ((rel & 15) > 12).
					a.MovReg64(RDX, sAddrReg)
					a.AluRR(0x29, RDX, dstPtr, true) // RDX = rel (< vecBytes < 2^32)
					a.AluRI(4, RDX, 15, false)       // EDX = rel & 15
					a.AluRI(7, RDX, 12, false)       // CMP EDX, 12
					skips = append(skips, a.JccPlaceholder(condA))

					// preBytes = rel &^ 15; sufBytes = vecBytes - preBytes - 16.
					a.MovReg64(RDX, sAddrReg)
					a.AluRR(0x29, RDX, dstPtr, true) // RDX = rel
					a.AluRI(4, RDX, -16, false)      // EDX = preBytes (multiple of 16)
					a.MovRegReg32(remReg, RAX)
					a.AluRR(0x29, remReg, RDX, false) // remReg = vecBytes - preBytes
					a.AluRI(5, remReg, 16, false)     // remReg = sufBytes

					// Advance Phis by total vecBytes (RAX), then convert dstPtr/srcPtr to host pointers.
					advanceAllStepPhis(a, RAX)
					a.AluRR(0x01, dstPtr, RBX, true)
					a.AluRR(0x01, srcPtr, RBX, true)

					// Load initial scalar and broadcast.
					a.MovRegReg32(RAX, sAddrReg)
					a.AluRR(0x01, RAX, RBX, true)
					a.Load32(RAX, RAX, 0)
					a.MovGprToXmm(vSc, RAX, false)
					a.Pshufd(vSc, vSc, 0x00)

					// Prefix loop if preBytes (EDX) != 0.
					a.AluRI(7, RDX, 0, false)
					skipPre := a.JccPlaceholder(condE)
					emitVecLoop(RDX)
					a.PatchRel32(skipPre, a.Len())

					// 4-element bit-exact scalar bridge (reloads [RBX + sAddr] each element).
					for elem := int32(0); elem < 16; elem += 4 {
						a.MovRegReg32(RAX, sAddrReg)
						a.AluRR(0x01, RAX, RBX, true)
						a.Load32(RAX, RAX, 0)          // EAX = scalar
						a.Load32(RDX, srcPtr, elem)    // EDX = src[elem]
						a.AluRR(0x01, RAX, RDX, false) // EAX = src[elem] + scalar
						a.Load32(RDX, dstPtr, elem)    // EDX = dst[elem]
						a.Cmp32(RAX, RDX)              // if EAX <s EDX -> store EAX else EDX
						keepDst := a.JccPlaceholder(condGE)
						a.Store32(dstPtr, elem, RAX)
						a.PatchRel32(keepDst, a.Len())
					}
					a.AluRI(0, dstPtr, 16, true)
					a.AluRI(0, srcPtr, 16, true)

					// Suffix loop if sufBytes (remReg) != 0.
					a.AluRI(7, remReg, 0, false)
					skipSuf := a.JccPlaceholder(condE)
					// Reload scalar after bridge in case sAddr was updated!
					a.MovRegReg32(RAX, sAddrReg)
					a.AluRR(0x01, RAX, RBX, true)
					a.Load32(RAX, RAX, 0)
					a.MovGprToXmm(vSc, RAX, false)
					a.Pshufd(vSc, vSc, 0x00)
					emitVecLoop(remReg)
					a.PatchRel32(skipSuf, a.Len())
					skips = append(skips, a.JmpPlaceholder())
				}

				// --- Fast path (sAddr outside [dstStart, dstStart+vecBytes)) ---
				fastOff := a.Len()
				a.PatchRel32(brFast1, fastOff)
				a.PatchRel32(brFast2, fastOff)
				a.MovRegReg32(RDX, sAddrReg)
				a.AluRR(0x01, RDX, RBX, true)
				a.Load32(RDX, RDX, 0)
				a.MovGprToXmm(vSc, RDX, false)
				a.Pshufd(vSc, vSc, 0x00)
				a.AluRR(0x01, dstPtr, RBX, true)
				a.AluRR(0x01, srcPtr, RBX, true)
				advanceAllStepPhis(a, RAX)
				emitVecLoop(RAX)

				restoreOff := a.Len()
				patchSkips(a, skips, restoreOff)
				for i := 0; i < nBorrowed; i++ {
					a.LoadRsp64(borrowed[i], e.simdSaveOff+int32(8*i))
				}
				scalarOff := a.Len()
				a.PatchRel32(skipRem, scalarOff)
				return scalarOff
			}
		}
	}

	// =========================================================================
	// Pattern 2: General f64x2/f64x4 & f32x4/f32x8 Elementwise DAG (1 or 2 outputs)
	//   dst_o[j] = F_o(loads from src_g[j + off], loop-invariant floats)
	//   using pure bit-exact IEEE-754 AVX2/SSE2 ops (ADD/SUB/MUL/DIV/XOR).
	// =========================================================================
	if st0 := &e.ir.nodes[stores[0]]; memFlagsOK(st0.sub) &&
		(((st0.sub&^irMemFlagMask) == irMemF64 && (((nStores == 1 || nStores == 2) && step == 8) || ((nStores == 2 || nStores == 4) && step == 16))) ||
			((st0.sub&^irMemFlagMask) == irMemF32 && (((nStores == 1 || nStores == 2) && step == 4) || ((nStores == 4 || nStores == 8) && step == 16)))) {
		isF64 := (st0.sub &^ irMemFlagMask) == irMemF64
		wantMem := uint8(irMemF64)
		wantTyp := mtF64
		wantConst := irConstF64
		elemSz := uint32(8)
		if !isF64 {
			wantMem = irMemF32
			wantTyp = mtF32
			wantConst = irConstF32
			elemSz = 4
		}
		lanes := int(step / elemSz)
		nOut := nStores / lanes
		var dstA [2]linAddr
		var laneVals [2][4]uint16
		okPair := nStores == nOut*lanes && (nOut == 1 || nOut == 2) && lanes >= 1 && lanes <= 4
		if okPair {
			var sAddrs [8]linAddr
			var sVals [8]uint16
			for si := 0; si < nStores; si++ {
				sti := &e.ir.nodes[stores[si]]
				if (sti.sub&^irMemFlagMask) != wantMem || !memFlagsOK(sti.sub) {
					okPair = false
					break
				}
				ai, okAi := matchAddr(sti.arg0, sti.imm32)
				if !okAi {
					okPair = false
					break
				}
				sAddrs[si], sVals[si] = ai, sti.arg1
			}
			if okPair {
				var usedStore [8]bool
				for o := 0; o < nOut && okPair; o++ {
					foundBase := false
					for bi := 0; bi < nStores && !foundBase; bi++ {
						if usedStore[bi] {
							continue
						}
						var ordered [4]uint16
						var picked [4]int
						ordered[0] = sVals[bi]
						picked[0] = bi
						allMatch := true
						for lane := 1; lane < lanes; lane++ {
							delta := uint32(lane) * elemSz
							hit := -1
							for sj := 0; sj < nStores; sj++ {
								if !usedStore[sj] && sj != bi && linAddrShiftedBy(sAddrs[bi], sAddrs[sj], delta) {
									hit = sj
									break
								}
							}
							if hit < 0 {
								allMatch = false
								break
							}
							ordered[lane] = sVals[hit]
							picked[lane] = hit
						}
						if allMatch {
							for lane := 0; lane < lanes; lane++ {
								usedStore[picked[lane]] = true
							}
							dstA[o] = sAddrs[bi]
							laneVals[o] = ordered
							foundBase = true
						}
					}
					if !foundBase {
						okPair = false
					}
				}
				if okPair && nOut == 2 && dstA[0].phiReg == dstA[1].phiReg && dstA[0].invBase == dstA[1].invBase && dstA[0].invSlot == dstA[1].invSlot {
					okPair = false
				}
			}
			if okPair && lanes > 1 {
				var isShifted func(aID, bID uint16, depth int) bool
				isShifted = func(aID, bID uint16, depth int) bool {
					if depth > 24 || aID == railIRNoVal || bID == railIRNoVal {
						return false
					}
					an, bn := &e.ir.nodes[aID], &e.ir.nodes[bID]
					if an.dead || bn.dead {
						return false
					}
					if aID == bID {
						return an.block != bid || an.op == wantConst
					}
					if an.op == wantConst && bn.op == wantConst {
						return an.imm64 == bn.imm64
					}
					if an.op != bn.op {
						return false
					}
					switch an.op {
					case irLoad:
						if (an.sub&^irMemFlagMask) != wantMem || !memFlagsOK(an.sub) ||
							(bn.sub&^irMemFlagMask) != wantMem || !memFlagsOK(bn.sub) {
							return false
						}
						la, okA := matchAddr(an.arg0, an.imm32)
						lb, okB := matchAddr(bn.arg0, bn.imm32)
						return okA && okB && linAddrShiftedBy(la, lb, elemSz)
					case irF64Neg, irF32Neg:
						if (isF64 && an.op != irF64Neg) || (!isF64 && an.op != irF32Neg) {
							return false
						}
						return isShifted(an.arg0, bn.arg0, depth+1)
					case irF64Sub, irF64Div, irF32Sub, irF32Div:
						if (isF64 && an.op != irF64Sub && an.op != irF64Div) || (!isF64 && an.op != irF32Sub && an.op != irF32Div) {
							return false
						}
						return isShifted(an.arg0, bn.arg0, depth+1) && isShifted(an.arg1, bn.arg1, depth+1)
					case irF64Add, irF64Mul, irF32Add, irF32Mul:
						if (isF64 && an.op != irF64Add && an.op != irF64Mul) || (!isF64 && an.op != irF32Add && an.op != irF32Mul) {
							return false
						}
						if isShifted(an.arg0, bn.arg0, depth+1) && isShifted(an.arg1, bn.arg1, depth+1) {
							return true
						}
						return isShifted(an.arg0, bn.arg1, depth+1) && isShifted(an.arg1, bn.arg0, depth+1)
					default:
						return false
					}
				}
				for o := 0; o < nOut && okPair; o++ {
					for lane := 1; lane < lanes && okPair; lane++ {
						okPair = isShifted(laneVals[o][lane-1], laneVals[o][lane], 0)
					}
				}
			}
		}

		if okPair {
				type dagKind uint8
				const (
					dagConst dagKind = iota
					dagInvFP
					dagLoad
					dagAdd
					dagSub
					dagMul
					dagDiv
					dagNeg
				)
				type dagNode struct {
					kind       dagKind
					nid        uint16
					arg0       int8
					arg1       int8
					groupIdx   int8
					imm64      uint64
					invReg     Reg
					loadAddOff uint32
					loadMemOff uint32
					loadOff    uint32
					uses       int16
				}
				type baseGroup struct {
					phiReg    Reg
					invBase   Reg
					invSlot   int16
					refAddOff uint32
					minRelAdd int64
					maxRelAdd int64
					minAddOff uint32
					addSpan   uint32
					minEAOff  uint64
					eaSpan    uint32
					ptrReg    Reg
				}
				var nodes [64]dagNode
				nNodes := 0
				var groups [8]baseGroup
				for o := 0; o < nOut; o++ {
					groups[o] = baseGroup{phiReg: dstA[o].phiReg, invBase: dstA[o].invBase, invSlot: dstA[o].invSlot, refAddOff: dstA[o].addOff}
				}
				nGroups := nOut
				dagOK := true
				hasNeg := false
				var matchedLoads loadSet

				findOrAddGroup := func(la linAddr) (int8, bool) {
					for o := 0; o < nOut; o++ {
						if la.phiReg == dstA[o].phiReg && la.invBase == dstA[o].invBase && la.invSlot == dstA[o].invSlot {
							if la == dstA[o] {
								return int8(o), true
							}
							return -1, false
						}
					}
					for g := nOut; g < nGroups; g++ {
						if groups[g].phiReg == la.phiReg && groups[g].invBase == la.invBase && groups[g].invSlot == la.invSlot {
							rel := int64(int32(la.addOff - groups[g].refAddOff))
							if rel < groups[g].minRelAdd {
								groups[g].minRelAdd = rel
							}
							if rel > groups[g].maxRelAdd {
								groups[g].maxRelAdd = rel
							}
							return int8(g), true
						}
					}
					if nGroups >= len(groups) {
						return -1, false
					}
					g := nGroups
					groups[g] = baseGroup{phiReg: la.phiReg, invBase: la.invBase, invSlot: la.invSlot, refAddOff: la.addOff}
					nGroups++
					return int8(g), true
				}

				var buildDAG func(nid uint16, depth int) int8
				buildDAG = func(nid uint16, depth int) int8 {
					if !dagOK || depth > 24 || nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
						dagOK = false
						return -1
					}
					for i := 0; i < nNodes; i++ {
						if nodes[i].nid == nid {
							return int8(i)
						}
					}
					nd := &e.ir.nodes[nid]
					if nd.dead || nd.typ != wantTyp {
						dagOK = false
						return -1
					}
					if nd.op == wantConst {
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagConst && nodes[i].imm64 == nd.imm64 {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{kind: dagConst, nid: nid, imm64: nd.imm64}
						nNodes++
						return int8(idx)
					}
					if nd.block != bid {
						if nd.physReg == regNone {
							dagOK = false
							return -1
						}
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagInvFP && nodes[i].invReg == nd.physReg {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{kind: dagInvFP, nid: nid, invReg: nd.physReg}
						nNodes++
						return int8(idx)
					}
					if nd.op == irLoad {
						if (nd.sub&^irMemFlagMask) != wantMem || !memFlagsOK(nd.sub) {
							dagOK = false
							return -1
						}
						la, okL := matchAddr(nd.arg0, nd.imm32)
						if !okL || !addLoadID(&matchedLoads, nid) {
							dagOK = false
							return -1
						}
						gIdx, okG := findOrAddGroup(la)
						if !okG {
							dagOK = false
							return -1
						}
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagLoad && nodes[i].groupIdx == gIdx &&
								nodes[i].loadAddOff == la.addOff && nodes[i].loadMemOff == la.memOff {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{
							kind:       dagLoad,
							nid:        nid,
							groupIdx:   gIdx,
							loadAddOff: la.addOff,
							loadMemOff: la.memOff,
						}
						nNodes++
						return int8(idx)
					}
					var k dagKind
					if isF64 {
						switch nd.op {
						case irF64Add:
							k = dagAdd
						case irF64Sub:
							k = dagSub
						case irF64Mul:
							k = dagMul
						case irF64Div:
							k = dagDiv
						case irF64Neg:
							k = dagNeg
							hasNeg = true
						default:
							dagOK = false
							return -1
						}
					} else {
						switch nd.op {
						case irF32Add:
							k = dagAdd
						case irF32Sub:
							k = dagSub
						case irF32Mul:
							k = dagMul
						case irF32Div:
							k = dagDiv
						case irF32Neg:
							k = dagNeg
							hasNeg = true
						default:
							dagOK = false
							return -1
						}
					}
					a0 := buildDAG(nd.arg0, depth+1)
					a1 := int8(-1)
					if k != dagNeg {
						a1 = buildDAG(nd.arg1, depth+1)
					}
					if !dagOK || nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					idx := nNodes
					nodes[idx] = dagNode{kind: k, nid: nid, arg0: a0, arg1: a1}
					nNodes++
					return int8(idx)
				}

				var rootIdx [2]int8
				rootIdx[0] = buildDAG(laneVals[0][0], 0)
				if dagOK && nOut == 2 {
					rootIdx[1] = buildDAG(laneVals[1][0], 0)
				}
				if dagOK && lanes > 1 {
					var markLaneLoads func(nid uint16, depth int)
					markLaneLoads = func(nid uint16, depth int) {
						if !dagOK || depth > 24 || nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
							return
						}
						nd := &e.ir.nodes[nid]
						if nd.block != bid || nd.op.isConst() {
							return
						}
						if nd.op == irLoad {
							if !addLoadID(&matchedLoads, nid) {
								dagOK = false
							}
							return
						}
						markLaneLoads(nd.arg0, depth+1)
						if nd.op != irF64Neg && nd.op != irF32Neg {
							markLaneLoads(nd.arg1, depth+1)
						}
					}
					for o := 0; o < nOut && dagOK; o++ {
						for lane := 1; lane < lanes && dagOK; lane++ {
							if laneVals[o][lane] != railIRNoVal {
								markLaneLoads(laneVals[o][lane], 0)
							}
						}
					}
				}
				rootsOK := rootIdx[0] >= 0 && (nOut == 1 || rootIdx[1] >= 0)
				if !dagOK || !rootsOK || nNodes < 2 || matchedLoads.n != totalLoads {
					dagOK = false
				}
				for g := nOut; dagOK && g < nGroups; g++ {
					addSpan := uint64(groups[g].maxRelAdd - groups[g].minRelAdd)
					if addSpan > 1<<20 {
						dagOK = false
						break
					}
					minAdd := uint32(int64(groups[g].refAddOff) + groups[g].minRelAdd)
					groups[g].minAddOff = minAdd
					groups[g].addSpan = uint32(addSpan)
					first := true
					var minEA, maxEA uint64
					for i := 0; i < nNodes; i++ {
						if nodes[i].kind != dagLoad || int(nodes[i].groupIdx) != g {
							continue
						}
						eo := uint64(uint32(nodes[i].loadAddOff-minAdd)) + uint64(nodes[i].loadMemOff)
						if first || eo < minEA {
							minEA = eo
						}
						if first || eo > maxEA {
							maxEA = eo
						}
						first = false
					}
					if first || maxEA-minEA > 1<<20 || minEA > 0xFFFF_FFFF {
						dagOK = false
						break
					}
					groups[g].minEAOff = minEA
					groups[g].eaSpan = uint32(maxEA - minEA)
					for i := 0; i < nNodes; i++ {
						if nodes[i].kind != dagLoad || int(nodes[i].groupIdx) != g {
							continue
						}
						eo := uint64(uint32(nodes[i].loadAddOff-minAdd)) + uint64(nodes[i].loadMemOff)
						nodes[i].loadOff = uint32(eo - minEA)
					}
				}

				if dagOK {
					for i := 0; i < nNodes; i++ {
						if nodes[i].kind >= dagAdd {
							nodes[nodes[i].arg0].uses++
							if nodes[i].arg1 >= 0 {
								nodes[nodes[i].arg1].uses++
							}
						}
					}
					for o := 0; o < nOut; o++ {
						nodes[rootIdx[o]].uses++
					}

					// Dry-run XMM allocation for 2-address SSE2 ops (dst = op(dst, src)).
					var nodeVReg [64]Reg
					var negMaskReg Reg = regNone
					pool := freeXMM[:nFreeXMM]
					popV := func() (Reg, bool) {
						if len(pool) == 0 {
							return regNone, false
						}
						r := pool[len(pool)-1]
						pool = pool[:len(pool)-1]
						return r, true
					}
					pushV := func(r Reg) {
						pool = append(pool, r)
					}
					if hasNeg {
						r, ok := popV()
						if !ok {
							dagOK = false
						}
						negMaskReg = r
					}
					for i := 0; dagOK && i < nNodes; i++ {
						if nodes[i].kind == dagConst || nodes[i].kind == dagInvFP {
							r, ok := popV()
							if !ok {
								dagOK = false
								break
							}
							nodeVReg[i] = r
						}
					}
					var remUses [64]int16
					for i := 0; i < nNodes; i++ {
						remUses[i] = nodes[i].uses
					}
					for i := 0; dagOK && i < nNodes; i++ {
						k := nodes[i].kind
						if k == dagConst || k == dagInvFP {
							continue
						}
						if k == dagLoad {
							r, ok := popV()
							if !ok {
								dagOK = false
								break
							}
							nodeVReg[i] = r
							continue
						}
						a0 := nodes[i].arg0
						a1 := nodes[i].arg1
						reused := Reg(regNone)
						freedA1 := Reg(regNone)
						remUses[a0]--
						if remUses[a0] == 0 && nodes[a0].kind != dagConst && nodes[a0].kind != dagInvFP {
							reused = nodeVReg[a0]
						}
						if a1 >= 0 {
							remUses[a1]--
							if remUses[a1] == 0 && nodes[a1].kind != dagConst && nodes[a1].kind != dagInvFP {
								// For non-commutative sub/div, never reuse a1 as dst (emitter copies a0 into dst
								// before reading a1). Delay pushing freed a1 until after popV() selects dst.
								if reused == regNone && (k == dagAdd || k == dagMul) {
									reused = nodeVReg[a1]
								} else if nodeVReg[a1] != reused {
									freedA1 = nodeVReg[a1]
								}
							}
						}
						if reused != regNone {
							nodeVReg[i] = reused
						} else {
							r, ok := popV()
							if !ok {
								dagOK = false
								break
							}
							nodeVReg[i] = r
						}
						if freedA1 != regNone {
							pushV(freedA1)
						}
					}

					if dagOK {
						// Assign ptrRegs to groups. If a group has a unique register-resident invBase
						// not used by any other group (or baseLiveGP), it can safely reuse that invBase
						// register as its own ptrReg (saved/restored via borrowed) because emitComputeAddr32
						// reads invBase and writes dst in one LEA instruction.
						var extraLive uint32
						var invUseCnt [16]int
						for g := 0; g < nGroups; g++ {
							if groups[g].invBase != regNone {
								invUseCnt[groups[g].invBase]++
								extraLive |= 1 << uint(groups[g].invBase)
							}
							if groups[g].phiReg != regNone {
								extraLive |= 1 << uint(groups[g].phiReg)
							}
						}
						var borrowed [8]Reg
						nBorrowed := 0
						var needIdx [8]int
						nNeed := 0
						if e.simdSaveOff >= 0 {
							for g := 0; g < nGroups; g++ {
								ib := groups[g].invBase
								if ib != regNone && invUseCnt[ib] == 1 && (baseLiveGP&(1<<uint(ib))) == 0 {
									groups[g].ptrReg = ib
									borrowed[nBorrowed] = ib
									nBorrowed++
								} else {
									needIdx[nNeed] = g
									nNeed++
								}
							}
						} else {
							for g := 0; g < nGroups; g++ {
								needIdx[nNeed] = g
								nNeed++
							}
						}
						gpRegs, b2, nb2, okGP := borrowGP(nNeed, extraLive)
						if !okGP || nBorrowed+nb2 > len(borrowed) {
							dagOK = false
						}
						if dagOK {
							for i := 0; i < nb2; i++ {
								borrowed[nBorrowed] = b2[i]
								nBorrowed++
							}
							for i := 0; i < nNeed; i++ {
								g := needIdx[i]
								groups[g].ptrReg = gpRegs[i]
								if !isBorrowedReg(gpRegs[i], borrowed, nBorrowed) {
									e.ir.simdClobGP = e.ir.simdClobGP.add(gpRegs[i])
								}
							}
							for i := 0; i < nNodes; i++ {
								e.ir.simdClobFP = e.ir.simdClobFP.add(nodeVReg[i])
							}
							if negMaskReg != regNone {
								e.ir.simdClobFP = e.ir.simdClobFP.add(negMaskReg)
							}

							a := e.f.a
							useAVX2 := e.f.cpuHas(shared.AMD64AVX2)
							vecAlign := int32(16)
							if useAVX2 {
								vecAlign = 32
							}
							skipRem := emitRemAndVecBytes(a, vecAlign) // RAX = vecBytes
							for i := 0; i < nBorrowed; i++ {
								a.StoreRsp64(e.simdSaveOff+int32(8*i), borrowed[i])
							}
							var skips []int

							// Guard all output groups first, then every source group, checking 64-bit disjointness
							// of every output group against every other group.
							for o := 0; o < nOut; o++ {
								skips = append(skips, emitMemRangeGuard(a, dstA[o], 0, 0, groups[o].ptrReg)...)
							}
							emitDisjoint := func(dstPtr, otherPtr Reg, otherSpan uint32) {
								a.MovReg64(RDX, otherPtr)
								if otherSpan != 0 {
									a.AluRI(0, RDX, int32(otherSpan), true)
								}
								a.Add64(RDX, RAX)
								a.Cmp64(RDX, dstPtr)
								ok1 := a.JccPlaceholder(condBE)
								a.MovReg64(RDX, dstPtr)
								a.Add64(RDX, RAX)
								a.Cmp64(RDX, otherPtr)
								ok2 := a.JccPlaceholder(condBE)
								skips = append(skips, a.JmpPlaceholder())
								doneG := a.Len()
								a.PatchRel32(ok1, doneG)
								a.PatchRel32(ok2, doneG)
							}
							if nOut == 2 {
								emitDisjoint(groups[0].ptrReg, groups[1].ptrReg, 0)
							}
							for g := nOut; g < nGroups; g++ {
								gBase := linAddr{
									phiReg:  groups[g].phiReg,
									invBase: groups[g].invBase,
									invSlot: groups[g].invSlot,
									addOff:  groups[g].minAddOff,
									memOff:  uint32(groups[g].minEAOff),
								}
								eaSpan := groups[g].eaSpan
								pReg := groups[g].ptrReg
								skips = append(skips, emitMemRangeGuard(a, gBase, groups[g].addSpan, eaSpan, pReg)...)
								for o := 0; o < nOut; o++ {
									emitDisjoint(groups[o].ptrReg, pReg, eaSpan)
								}
							}

							// Splat invariant float leaves and optional neg sign-bit mask.
							// Do all 128-bit SSE2 loads/UNPCKLPD BEFORE any 256-bit VEX ops to avoid AVX-SSE stalls.
							if hasNeg {
								if isF64 {
									e.loadImmFP(negMaskReg, 0x8000_0000_0000_0000, true)
								} else {
									e.loadImmFP(negMaskReg, 0x8000_0000_8000_0000, true)
								}
								a.SseRR(0x66, 0x14, negMaskReg, negMaskReg, false) // UNPCKLPD
							}
							for i := 0; i < nNodes; i++ {
								if nodes[i].kind == dagConst {
									if isF64 {
										e.loadImmFP(nodeVReg[i], nodes[i].imm64, true)
									} else {
										u32 := uint64(uint32(nodes[i].imm64))
										e.loadImmFP(nodeVReg[i], u32|(u32<<32), true)
									}
									a.SseRR(0x66, 0x14, nodeVReg[i], nodeVReg[i], false) // UNPCKLPD
								} else if nodes[i].kind == dagInvFP {
									a.FMov(nodeVReg[i], nodes[i].invReg, isF64)
									if !isF64 {
										a.SseRR(0x00, 0x14, nodeVReg[i], nodeVReg[i], false) // UNPCKLPS
									}
									a.SseRR(0x66, 0x14, nodeVReg[i], nodeVReg[i], false) // UNPCKLPD
								}
							}
							if useAVX2 {
								if hasNeg {
									a.YInsertF128(negMaskReg, negMaskReg, negMaskReg, 1)
								}
								for i := 0; i < nNodes; i++ {
									if nodes[i].kind == dagConst || nodes[i].kind == dagInvFP {
										a.YInsertF128(nodeVReg[i], nodeVReg[i], nodeVReg[i], 1)
									}
								}
							}

							// Convert group offsets to host pointers and advance Phis.
							for g := 0; g < nGroups; g++ {
								a.AluRR(0x01, groups[g].ptrReg, RBX, true)
							}
							advanceAllStepPhis(a, RAX)

							// Emit 256-bit AVX2 (f64x4/f32x8) or 128-bit SSE2 (f64x2/f32x4) DAG vector loop!
							loopTop := a.Len()
							if useAVX2 {
								for i := 0; i < nNodes; i++ {
									n := &nodes[i]
									vd := nodeVReg[i]
									switch n.kind {
									case dagLoad:
										g := int(n.groupIdx)
										disp := int32(n.loadOff)
										a.YMovdquLoadDisp(vd, groups[g].ptrReg, disp)
									case dagAdd:
										a.YFPackedAdd(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
									case dagMul:
										a.YFPackedMul(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
									case dagSub:
										a.YFPackedSub(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
									case dagDiv:
										a.YFPackedDiv(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
									case dagNeg:
										a.YPxor(vd, nodeVReg[n.arg0], negMaskReg)
									}
								}
								for o := 0; o < nOut; o++ {
									a.YMovdquStoreDisp(groups[o].ptrReg, 0, nodeVReg[rootIdx[o]])
								}
								for g := 0; g < nGroups; g++ {
									a.AluRI(0, groups[g].ptrReg, 32, true)
								}
								a.AluRI(5, RAX, 32, false)
								brLoop := a.JccPlaceholder(condNE)
								a.PatchRel32(brLoop, loopTop)
								a.VZeroUpper()
							} else {
								ssePfx := byte(0x66)
								if !isF64 {
									ssePfx = 0x00
								}
								for i := 0; i < nNodes; i++ {
									n := &nodes[i]
									vd := nodeVReg[i]
									switch n.kind {
									case dagLoad:
										g := int(n.groupIdx)
										disp := int32(n.loadOff)
										a.MovdquLoadDisp(vd, groups[g].ptrReg, disp)
									case dagAdd, dagMul:
										op := byte(0x58) // ADDPD / ADDPS
										if n.kind == dagMul {
											op = 0x59 // MULPD / MULPS
										}
										r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
										if vd == r0 {
											a.SseRR(ssePfx, op, vd, r1, false)
										} else if vd == r1 {
											a.SseRR(ssePfx, op, vd, r0, false)
										} else {
											a.SseRR(0x66, 0x6F, vd, r0, false) // MOVDQA vd, r0
											a.SseRR(ssePfx, op, vd, r1, false)
										}
									case dagSub, dagDiv:
										op := byte(0x5C) // SUBPD / SUBPS
										if n.kind == dagDiv {
											op = 0x5E // DIVPD / DIVPS
										}
										r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
										if vd != r0 {
											a.SseRR(0x66, 0x6F, vd, r0, false) // MOVDQA vd, r0
										}
										a.SseRR(ssePfx, op, vd, r1, false)
									case dagNeg:
										r0 := nodeVReg[n.arg0]
										if vd != r0 {
											a.SseRR(0x66, 0x6F, vd, r0, false)
										}
										a.SseRR(ssePfx, 0x57, vd, negMaskReg, false) // XORPD / XORPS
									}
								}
								for o := 0; o < nOut; o++ {
									a.MovdquStoreDisp(groups[o].ptrReg, 0, nodeVReg[rootIdx[o]])
								}
								for g := 0; g < nGroups; g++ {
									a.AluRI(0, groups[g].ptrReg, 16, true)
								}
								a.AluRI(5, RAX, 16, false)
								brLoop := a.JccPlaceholder(condNE)
								a.PatchRel32(brLoop, loopTop)
							}

							restoreOff := a.Len()
							patchSkips(a, skips, restoreOff)
							for i := 0; i < nBorrowed; i++ {
								a.LoadRsp64(borrowed[i], e.simdSaveOff+int32(8*i))
							}
							scalarOff := a.Len()
							a.PatchRel32(skipRem, scalarOff)
							return scalarOff
						}
					}
				}
			}
	}

	return -1
}
