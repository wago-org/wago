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
	if len(b.nodes) < 6 || len(b.nodes) > 128 {
		return false
	}
	var step uint32
	nStep := 0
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
		if st != 4 && st != 8 && st != 16 {
			return false
		}
		if nStep == 0 {
			step = st
		} else if step != st {
			return false
		}
		nStep++
	}
	if nStep == 0 || nStep > 4 {
		return false
	}
	nStores := 0
	var storeSub uint8
	hasF64Op := false
	hasSelect := false
	for _, nid := range b.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irStore:
			if nd.sub != irMemI32 && nd.sub != irMemF64 {
				return false
			}
			if nStores == 0 {
				storeSub = nd.sub
			} else if storeSub != nd.sub {
				return false
			}
			nStores++
		case irLoad:
			if nd.sub != irMemI32 && nd.sub != irMemF64 {
				return false
			}
		case irI32Add, irI32Sub, irI32Ne, irI32Eq, irI32LtU, irI32Eqz:
		case irF64Add, irF64Sub, irF64Mul, irF64Div, irF64Neg:
			hasF64Op = true
		case irSelect, irI32LtS, irI32LeS, irI32GtS, irI32GeS:
			hasSelect = true
		default:
			return false
		}
	}
	if storeSub == irMemI32 {
		return hasSelect && ((nStores == 1 && step == 4) || (nStores == 2 && step == 8) || (nStores == 4 && step == 16))
	}
	if storeSub == irMemF64 {
		return hasF64Op && !hasSelect && ((nStores == 1 && step == 8) || (nStores == 2 && step == 16))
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
	if len(b.nodes) < 6 || len(b.nodes) > 128 {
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
	}
	var stepPhis [4]stepPhi
	nStep := 0
	var step uint32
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
		if nStep >= len(stepPhis) || pnd.typ != mtI32 || pnd.physReg == regNone || bv == railIRNoVal {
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
		if st != 4 && st != 8 && st != 16 {
			return -1
		}
		if nStep == 0 {
			step = st
		} else if step != st {
			return -1
		}
		stepPhis[nStep] = stepPhi{id: pnid, nextID: bv, reg: r}
		nStep++
	}
	if nStep == 0 {
		return -1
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
		for i := 0; i < nStep; i++ {
			if stepPhis[i].nextID == nid {
				return stepPhis[i].reg
			}
		}
		return regNone
	}
	isSafeInvGP := func(v uint16) (Reg, bool) {
		if v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return regNone, false
		}
		vn := &e.ir.nodes[v]
		if vn.dead || vn.block == bid || vn.physReg == regNone || vn.typ.isFloat() {
			return regNone, false
		}
		r := vn.physReg
		if r == RAX || r == RDX || r == RBX || r == RSP {
			return regNone, false
		}
		for i := 0; i < nStep; i++ {
			if stepPhis[i].reg == r {
				return regNone, false
			}
		}
		return r, true
	}

	condIsLtU := false
	switch {
	case backTrue && findStepPhiByNext(b.termCond) != regNone:
		jReg = findStepPhiByNext(b.termCond)
		hasLimitConst, limitConst = true, 0
	case condNd.op == irI32Eqz && backFalse && findStepPhiByNext(condNd.arg0) != regNone:
		jReg = findStepPhiByNext(condNd.arg0)
		hasLimitConst, limitConst = true, 0
	case (condNd.op == irI32Ne && backTrue) || (condNd.op == irI32Eq && backFalse) || (condNd.op == irI32LtU && backTrue):
		condIsLtU = condNd.op == irI32LtU && backTrue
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

	var stores [4]uint16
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
		ids [32]uint16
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
		addOff  uint32
		memOff  uint32
	}
	linAddrShiftedBy := func(la, lb linAddr, delta uint32) bool {
		if la.phiReg != lb.phiReg || la.invBase != lb.invBase {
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
	var matchAdd func(v uint16, addOff uint32, depth int) (Reg, Reg, uint32, bool)
	matchAdd = func(v uint16, addOff uint32, depth int) (Reg, Reg, uint32, bool) {
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return regNone, regNone, 0, false
		}
		if pr := findStepPhiReg(v); pr != regNone {
			return pr, regNone, addOff, true
		}
		vn := &e.ir.nodes[v]
		if vn.dead || vn.op != irI32Add {
			return regNone, regNone, 0, false
		}
		a0, a1 := vn.arg0, vn.arg1
		if e.ir.nodes[a1].op == irConstI32 {
			return matchAdd(a0, addOff+uint32(e.ir.nodes[a1].imm64), depth+1)
		}
		if e.ir.nodes[a0].op == irConstI32 {
			return matchAdd(a1, addOff+uint32(e.ir.nodes[a0].imm64), depth+1)
		}
		if pr := findStepPhiReg(a0); pr != regNone {
			if ib, ok := isSafeInvGP(a1); ok {
				return pr, ib, addOff, true
			}
		}
		if pr := findStepPhiReg(a1); pr != regNone {
			if ib, ok := isSafeInvGP(a0); ok {
				return pr, ib, addOff, true
			}
		}
		return regNone, regNone, 0, false
	}
	matchAddr := func(v uint16, memOff uint32) (linAddr, bool) {
		pr, ib, ao, ok := matchAdd(v, 0, 0)
		if !ok {
			return linAddr{}, false
		}
		return linAddr{phiReg: pr, invBase: ib, addOff: ao, memOff: memOff}, true
	}

	// Use exact per-loop-header live GP/FP register masks computed at end of runRegAlloc.
	usedGP := uint32(b.loopLiveGP)
	usedFP := uint32(b.loopLiveFP)
	if limitReg != regNone {
		usedGP |= 1 << uint(limitReg)
	}
	for i := 0; i < nStep; i++ {
		usedGP |= 1 << uint(stepPhis[i].reg)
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
	baseLiveGP := uint32(1<<uint(RAX) | 1<<uint(RCX) | 1<<uint(RDX) | 1<<uint(RBX) | 1<<uint(RBP) | 1<<uint(RSP))
	if limitReg != regNone {
		baseLiveGP |= 1 << uint(limitReg)
	}
	for i := 0; i < nStep; i++ {
		baseLiveGP |= 1 << uint(stepPhis[i].reg)
	}
	borrowGP := func(need int, extraLive uint32) (regs [6]Reg, borrowed [6]Reg, nBorrowed int, ok bool) {
		if need > len(regs) {
			return regs, borrowed, 0, false
		}
		got := 0
		var picked uint32
		for i := 0; i < nFreeGP && got < need; i++ {
			r := freeGP[i]
			regs[got] = r
			picked |= 1 << uint(r)
			got++
		}
		if got < need && e.simdSaveOff >= 0 {
			forbid := baseLiveGP | extraLive | picked
			borrowPool := [...]Reg{R8, R9, R10, R11, RDI, RSI, R12, R13, R14, R15}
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
	isBorrowedReg := func(r Reg, borrowed [6]Reg, nBorrowed int) bool {
		for i := 0; i < nBorrowed; i++ {
			if borrowed[i] == r {
				return true
			}
		}
		return false
	}

	// Helper: compute rem = (limit - jReg) in RAX, require rem >= vecAlign + step (leaves >=1 scalar iter),
	// and round vecBytes = (rem - step) & ^(vecAlign-1) into RAX.
	emitRemAndVecBytes := func(a *a64.Asm, vecAlign int32) int {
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
		skipLtU := -1
		if condIsLtU {
			// For bottom-tested jNext <u limit: CF=1 iff jReg >u limit.
			skipLtU = a.JccPlaceholder(condB)
		}
		a.AluRI(5, RAX, int32(step), false)
		skipUnder := a.JccPlaceholder(condB) // rem < step (also catches jReg == limit)
		a.AluRI(4, RAX, -vecAlign, false)    // AND EAX, ~(vecAlign-1)
		a.AluRI(7, RAX, 0, false)            // CMP EAX, 0
		skipZero := a.JccPlaceholder(condE)
		okJmp := a.JmpPlaceholder()
		skipOff := a.Len()
		if skipLtU >= 0 {
			a.PatchRel32(skipLtU, skipOff)
		}
		a.PatchRel32(skipUnder, skipOff)
		a.PatchRel32(skipZero, skipOff)
		skipAll := a.JmpPlaceholder()
		a.PatchRel32(okJmp, a.Len())
		return skipAll
	}

	emitComputeAddr32 := func(a *a64.Asm, dst Reg, la linAddr) {
		if la.invBase != regNone {
			a.LeaScaledW(dst, la.invBase, la.phiReg, 0, int32(la.addOff), false)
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
	// Pattern 2: General f64x2 Elementwise DAG (1x step=8 or 2x step=16)
	//   dst[j] = F(loads from src_g[j + off], loop-invariant f64s)
	//   using pure bit-exact IEEE-754 SSE2 ops (ADDPD/SUBPD/MULPD/DIVPD/XORPD).
	// =========================================================================
	if (nStores == 1 && step == 8) || (nStores == 2 && step == 16) {
		st0 := &e.ir.nodes[stores[0]]
		if st0.sub == irMemF64 {
			dstA, okDst := matchAddr(st0.arg0, st0.imm32)
			val0 := st0.arg1
			val1 := uint16(railIRNoVal)
			okPair := okDst
			if okPair && nStores == 2 {
				st1 := &e.ir.nodes[stores[1]]
				if st1.sub != irMemF64 {
					okPair = false
				} else {
					dstA1, okDst1 := matchAddr(st1.arg0, st1.imm32)
					val1 = st1.arg1
					if !okDst1 {
						okPair = false
					} else if linAddrShiftedBy(dstA, dstA1, 8) {
					} else if linAddrShiftedBy(dstA1, dstA, 8) {
						dstA = dstA1
						val0, val1 = val1, val0
					} else {
						okPair = false
					}
					if okPair {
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
								return an.block != bid || an.op == irConstF64
							}
							if an.op == irConstF64 && bn.op == irConstF64 {
								return an.imm64 == bn.imm64
							}
							if an.op != bn.op {
								return false
							}
							switch an.op {
							case irLoad:
								if an.sub != irMemF64 || bn.sub != irMemF64 {
									return false
								}
								la, okA := matchAddr(an.arg0, an.imm32)
								lb, okB := matchAddr(bn.arg0, bn.imm32)
								return okA && okB && linAddrShiftedBy(la, lb, 8)
							case irF64Neg:
								return isShifted(an.arg0, bn.arg0, depth+1)
							case irF64Sub, irF64Div:
								return isShifted(an.arg0, bn.arg0, depth+1) && isShifted(an.arg1, bn.arg1, depth+1)
							case irF64Add, irF64Mul:
								if isShifted(an.arg0, bn.arg0, depth+1) && isShifted(an.arg1, bn.arg1, depth+1) {
									return true
								}
								return isShifted(an.arg0, bn.arg1, depth+1) && isShifted(an.arg1, bn.arg0, depth+1)
							default:
								return false
							}
						}
						okPair = isShifted(val0, val1, 0)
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
					refAddOff uint32
					minRelAdd int64
					maxRelAdd int64
					minAddOff uint32
					addSpan   uint32
					minEAOff  uint64
					eaSpan    uint32
					ptrReg    Reg
				}
				var nodes [48]dagNode
				nNodes := 0
				var groups [4]baseGroup
				groups[0] = baseGroup{phiReg: dstA.phiReg, invBase: dstA.invBase, refAddOff: dstA.addOff}
				nGroups := 1
				dagOK := true
				hasNeg := false
				var matchedLoads loadSet

				findOrAddGroup := func(la linAddr) (int8, bool) {
					if la.phiReg == dstA.phiReg && la.invBase == dstA.invBase {
						if la == dstA {
							return 0, true
						}
						return -1, false
					}
					for g := 1; g < nGroups; g++ {
						if groups[g].phiReg == la.phiReg && groups[g].invBase == la.invBase {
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
					groups[g] = baseGroup{phiReg: la.phiReg, invBase: la.invBase, refAddOff: la.addOff}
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
					if nd.dead || nd.typ != mtF64 {
						dagOK = false
						return -1
					}
					if nd.op == irConstF64 {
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
						if nd.sub != irMemF64 {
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

				rootIdx := buildDAG(val0, 0)
				if dagOK && nStores == 2 && val1 != railIRNoVal {
					var markVal1Loads func(nid uint16, depth int)
					markVal1Loads = func(nid uint16, depth int) {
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
						markVal1Loads(nd.arg0, depth+1)
						if nd.op != irF64Neg {
							markVal1Loads(nd.arg1, depth+1)
						}
					}
					markVal1Loads(val1, 0)
				}
				if !dagOK || rootIdx < 0 || nNodes < 2 || matchedLoads.n != totalLoads {
					dagOK = false
				}
				for g := 1; dagOK && g < nGroups; g++ {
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
					nodes[rootIdx].uses++

					// Dry-run XMM allocation for 2-address SSE2 ops (dst = op(dst, src)).
					var nodeVReg [48]Reg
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
					var remUses [48]int16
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
						var extraLive uint32
						for g := 0; g < nGroups; g++ {
							if groups[g].invBase != regNone {
								extraLive |= 1 << uint(groups[g].invBase)
							}
							if groups[g].phiReg != regNone {
								extraLive |= 1 << uint(groups[g].phiReg)
							}
						}
						gpRegs, borrowed, nBorrowed, okGP := borrowGP(nGroups, extraLive)
						if !okGP {
							dagOK = false
						}
						if dagOK {
							for g := 0; g < nGroups; g++ {
								groups[g].ptrReg = gpRegs[g]
								if !isBorrowedReg(gpRegs[g], borrowed, nBorrowed) {
									e.ir.simdClobGP = e.ir.simdClobGP.add(gpRegs[g])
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

							// Guard dst for 32-bit wrap and current Wasm memory length.
							dstPtr := groups[0].ptrReg
							skips = append(skips, emitMemRangeGuard(a, dstA, 0, 0, dstPtr)...)

							// Guard every source group for 32-bit wrap, current Wasm memory length, and 64-bit disjointness vs dst.
							for g := 1; g < nGroups; g++ {
								gBase := linAddr{
									phiReg:  groups[g].phiReg,
									invBase: groups[g].invBase,
									addOff:  groups[g].minAddOff,
									memOff:  uint32(groups[g].minEAOff),
								}
								eaSpan := groups[g].eaSpan
								pReg := groups[g].ptrReg
								skips = append(skips, emitMemRangeGuard(a, gBase, groups[g].addSpan, eaSpan, pReg)...)
								// 64-bit disjointness: pReg + eaSpan + vecBytes <= dstPtr || dstPtr + vecBytes <= pReg.
								// Note RDX still holds pReg + eaSpan + vecBytes from emitMemRangeGuard!
								a.Cmp64(RDX, dstPtr)
								ok1 := a.JccPlaceholder(condBE)
								a.MovReg64(RDX, dstPtr)
								a.Add64(RDX, RAX)
								a.Cmp64(RDX, pReg)
								ok2 := a.JccPlaceholder(condBE)
								skips = append(skips, a.JmpPlaceholder())
								doneG := a.Len()
								a.PatchRel32(ok1, doneG)
								a.PatchRel32(ok2, doneG)
							}

							// Splat invariant f64 leaves and optional neg sign-bit mask.
							// Do all 128-bit SSE2 loads/UNPCKLPD BEFORE any 256-bit VEX ops to avoid AVX-SSE stalls.
							if hasNeg {
								e.loadImmFP(negMaskReg, 0x8000_0000_0000_0000, true)
								a.SseRR(0x66, 0x14, negMaskReg, negMaskReg, false) // UNPCKLPD
							}
							for i := 0; i < nNodes; i++ {
								if nodes[i].kind == dagConst {
									e.loadImmFP(nodeVReg[i], nodes[i].imm64, true)
									a.SseRR(0x66, 0x14, nodeVReg[i], nodeVReg[i], false) // UNPCKLPD
								} else if nodes[i].kind == dagInvFP {
									a.FMov(nodeVReg[i], nodes[i].invReg, true)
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

							// Emit 256-bit AVX2 f64x4 or 128-bit SSE2 f64x2 DAG vector loop!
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
										a.YFPackedAdd(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
									case dagMul:
										a.YFPackedMul(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
									case dagSub:
										a.YFPackedSub(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
									case dagDiv:
										a.YFPackedDiv(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
									case dagNeg:
										a.YPxor(vd, nodeVReg[n.arg0], negMaskReg)
									}
								}
								a.YMovdquStoreDisp(dstPtr, 0, nodeVReg[rootIdx])
								for g := 0; g < nGroups; g++ {
									a.AluRI(0, groups[g].ptrReg, 32, true)
								}
								a.AluRI(5, RAX, 32, false)
								brLoop := a.JccPlaceholder(condNE)
								a.PatchRel32(brLoop, loopTop)
								a.VZeroUpper()
							} else {
								for i := 0; i < nNodes; i++ {
									n := &nodes[i]
									vd := nodeVReg[i]
									switch n.kind {
									case dagLoad:
										g := int(n.groupIdx)
										disp := int32(n.loadOff)
										a.MovdquLoadDisp(vd, groups[g].ptrReg, disp)
									case dagAdd, dagMul:
										op := byte(0x58) // ADDPD
										if n.kind == dagMul {
											op = 0x59 // MULPD
										}
										r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
										if vd == r0 {
											a.SseRR(0x66, op, vd, r1, false)
										} else if vd == r1 {
											a.SseRR(0x66, op, vd, r0, false)
										} else {
											a.SseRR(0x66, 0x6F, vd, r0, false) // MOVDQA vd, r0
											a.SseRR(0x66, op, vd, r1, false)
										}
									case dagSub, dagDiv:
										op := byte(0x5C) // SUBPD
										if n.kind == dagDiv {
											op = 0x5E // DIVPD
										}
										r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
										if vd != r0 {
											a.SseRR(0x66, 0x6F, vd, r0, false) // MOVDQA vd, r0
										}
										a.SseRR(0x66, op, vd, r1, false)
									case dagNeg:
										r0 := nodeVReg[n.arg0]
										if vd != r0 {
											a.SseRR(0x66, 0x6F, vd, r0, false)
										}
										a.SseRR(0x66, 0x57, vd, negMaskReg, false) // XORPD vd, signMask
									}
								}
								a.MovdquStoreDisp(dstPtr, 0, nodeVReg[rootIdx])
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
	}

	return -1
}
