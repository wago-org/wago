// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// isNeonArrayVectorizable reports whether 1-block self-loop hdrID matches a
// bit-exact 128-bit NEON elementwise array pattern (i32x4 min-plus, f64x2 AXPY,
// or f64x2 linear stencil), so unrollSmallInnerLoops preserves its 1-block form
// for tryEmitNeonArrayPreLoop instead of splitting it into multi-block scalar code.
func (f *irFunc) isNeonArrayVectorizable(hdrID uint16) bool {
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
	// Check all live Phis are mtI32 stepping by the same constant step in {4, 8, 16}.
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
			continue // self-looping invariant phi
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
	// Quick op/store check: 1..4 stores, all loads/stores i32 or f64 with flag==0,
	// and only ops actually handled by tryEmitNeonArrayPreLoop (so loops with
	// f64.div, f64.sqrt, i32.mul, etc. still get scalar unrolling).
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
			if (nd.sub & irMemFlagMask) != 0 {
				return false
			}
			sub := nd.sub &^ irMemFlagMask
			if sub != irMemI32 && sub != irMemF64 {
				return false
			}
			if nStores == 0 {
				storeSub = sub
			} else if storeSub != sub {
				return false
			}
			nStores++
		case irLoad:
			if (nd.sub & irMemFlagMask) != 0 {
				return false
			}
			sub := nd.sub &^ irMemFlagMask
			if sub != irMemI32 && sub != irMemF64 {
				return false
			}
		case irI32Add, irI32Sub, irI32Ne, irI32Eq, irI32LtU, irI32Eqz:
			// addressing, stepping, and loop-exit condition
		case irF64Add, irF64Sub, irF64Mul, irF64Neg:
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

// tryEmitNeonArrayPreLoop recognizes general, 100% bit-exact 128-bit NEON
// elementwise array loops (1-block bottom-tested self-loops where all live
// stepping Phis are mtI32 advancing by the same constant step in {4, 8, 16}):
//  1. i32x4 min-plus: dst[j] = smin(dst[j], src[j] + scalar)   (1x/2x/4x unrolled)
//  2. f64x2 AXPY    : dst[j] = dst[j] +/- scale * src[j]       (1x/2x unrolled)
//  3. f64x2 stencil : dst[j] = scale * sum_k(src[j + off_k])   (2..6 taps)
func (e *irEmitter) tryEmitNeonArrayPreLoop(bid uint16) int {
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

	// Collect all live stepping mtI32 Phis (all must share the same step in {4, 8, 16}).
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
			continue // self-looping invariant phi
		}
		if nStep >= len(stepPhis) || pnd.typ != mtI32 || pnd.physReg == regNone || bv == railIRNoVal {
			return -1
		}
		r := pnd.physReg
		if r == X1 || r == X16 || r == X17 {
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

	// Match exit condition on one of the stepping Phis: jNext != limit / jNext != 0 / jNext <u limit.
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
		if vn.dead || vn.block == bid || vn.physReg == regNone || irIsFPBank(vn.typ) {
			return regNone, false
		}
		r := vn.physReg
		if r == X1 || r == X16 || r == X17 {
			return regNone, false
		}
		for i := 0; i < nStep; i++ {
			if stepPhis[i].reg == r {
				return regNone, false
			}
		}
		return r, true
	}

	switch {
	case backTrue && findStepPhiByNext(b.termCond) != regNone:
		jReg = findStepPhiByNext(b.termCond)
		hasLimitConst, limitConst = true, 0
	case condNd.op == irI32Eqz && backFalse && findStepPhiByNext(condNd.arg0) != regNone:
		jReg = findStepPhiByNext(condNd.arg0)
		hasLimitConst, limitConst = true, 0
	case (condNd.op == irI32Ne && backTrue) || (condNd.op == irI32Eq && backFalse) || (condNd.op == irI32LtU && backTrue):
		jReg = findStepPhiByNext(condNd.arg0)
		if jReg == regNone {
			return -1
		}
		ln := &e.ir.nodes[condNd.arg1]
		if ln.op == irConstI32 {
			hasLimitConst, limitConst = true, uint32(ln.imm64)
		} else if r, ok := isSafeInvGP(condNd.arg1); ok {
			limitReg = r
		} else {
			return -1
		}
	default:
		return -1
	}

	// Collect all stores (1..4), count non-dead loads, and verify no calls/traps/other side effects.
	var stores [4]uint16
	nStores := 0
	nLoadsInBlock := 0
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
			nLoadsInBlock++
			continue
		}
		if !nd.op.isPure() {
			return -1
		}
	}
	if nStores == 0 {
		return -1
	}

	// linAddr represents a Wasm effective address:
	//   uint64(uint32(invBase + phiReg + addOff)) + uint64(memOff)
	// where addOff is 32-bit wrapping (from i32.add) and memOff is non-wrapping
	// 33-bit Wasm memarg.offset (from nd.imm32).
	type linAddr struct {
		phiReg  Reg
		invBase Reg
		addOff  uint32
		memOff  uint32
	}
	isEncodableAddOff := func(off uint32) bool {
		return off <= 0xFFFFFF || (-off) <= 0xFFFFFF
	}
	linAddrStepDelta := func(a, b linAddr, delta uint32) bool {
		if a.phiReg != b.phiReg || a.invBase != b.invBase {
			return false
		}
		if a.addOff == b.addOff && a.memOff+delta == b.memOff && b.memOff >= a.memOff {
			return true
		}
		return a.memOff == 0 && b.memOff == 0 && a.addOff+delta == b.addOff
	}
	findStepPhiReg := func(v uint16) Reg {
		for i := 0; i < nStep; i++ {
			if stepPhis[i].id == v {
				return stepPhis[i].reg
			}
		}
		return regNone
	}
	var matchAddrRec func(v uint16, addOff uint32, depth int) (linAddr, bool)
	matchAddrRec = func(v uint16, addOff uint32, depth int) (linAddr, bool) {
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return linAddr{}, false
		}
		if pr := findStepPhiReg(v); pr != regNone {
			return linAddr{phiReg: pr, invBase: regNone, addOff: addOff}, true
		}
		vn := &e.ir.nodes[v]
		if vn.dead || vn.op != irI32Add {
			return linAddr{}, false
		}
		a0, a1 := vn.arg0, vn.arg1
		if e.ir.nodes[a1].op == irConstI32 {
			return matchAddrRec(a0, addOff+uint32(e.ir.nodes[a1].imm64), depth+1)
		}
		if e.ir.nodes[a0].op == irConstI32 {
			return matchAddrRec(a1, addOff+uint32(e.ir.nodes[a0].imm64), depth+1)
		}
		if pr := findStepPhiReg(a0); pr != regNone {
			if ib, ok := isSafeInvGP(a1); ok {
				return linAddr{phiReg: pr, invBase: ib, addOff: addOff}, true
			}
		}
		if pr := findStepPhiReg(a1); pr != regNone {
			if ib, ok := isSafeInvGP(a0); ok {
				return linAddr{phiReg: pr, invBase: ib, addOff: addOff}, true
			}
		}
		return linAddr{}, false
	}
	matchAddr := func(v uint16, memOff uint32, depth int) (linAddr, bool) {
		if memOff > 0xFFFFFF {
			return linAddr{}, false
		}
		la, ok := matchAddrRec(v, 0, depth)
		if !ok || !isEncodableAddOff(la.addOff) {
			return linAddr{}, false
		}
		la.memOff = memOff
		return la, true
	}

	emitRemAndVecBytes := func(a *a64.Asm) (skips []int) {
		if hasLimitConst {
			if limitConst == 0 {
				if condNd.op == irI32LtU {
					// j <u 0 is always false; bottom-tested loop runs 1 scalar iter.
					skips = append(skips, a.Branch())
					return skips
				}
				a.Sub32(X1, a64.XZR, jReg)
			} else {
				a.MovImm32(X1, int32(limitConst))
				if condNd.op == irI32LtU {
					a.CmpReg32(jReg, X1)
					skips = append(skips, a.Bcond(a64.CondCS))
				}
				a.Sub32(X1, X1, jReg)
			}
		} else {
			if condNd.op == irI32LtU {
				a.CmpReg32(jReg, limitReg)
				skips = append(skips, a.Bcond(a64.CondCS))
			}
			a.Sub32(X1, limitReg, jReg)
		}
		a.CmpImm32(X1, 16+step)
		skips = append(skips, a.Bcond(a64.CondCC))
		a.SubImm32(X1, X1, step)
		a.AndImm32(X1, X1, ^uint32(15))
		return skips
	}

	emitComputeAddr32 := func(a *a64.Asm, dst Reg, la linAddr) (skips []int) {
		if la.invBase != regNone {
			a.Add32(dst, la.invBase, la.phiReg)
		} else {
			a.MovReg32(dst, la.phiReg)
		}
		if la.addOff != 0 {
			if la.addOff <= 4095 {
				a.AddImm32(dst, dst, la.addOff)
			} else if la.addOff <= 0xFFFFFF {
				if hi := la.addOff & 0xFFF000; hi != 0 {
					a.AddImm32LSL12(dst, dst, hi)
				}
				if lo := la.addOff & 0xFFF; lo != 0 {
					a.AddImm32(dst, dst, lo)
				}
			} else {
				neg := -la.addOff
				if hi := neg & 0xFFF000; hi != 0 {
					a.SubImm32LSL12(dst, dst, hi)
				}
				if lo := neg & 0xFFF; lo != 0 {
					a.SubImm32(dst, dst, lo)
				}
			}
		}
		if la.memOff != 0 {
			if hi := la.memOff & 0xFFF000; hi != 0 {
				a.AddImm64LSL12(dst, dst, hi)
			}
			if lo := la.memOff & 0xFFF; lo != 0 {
				a.AddImm64(dst, dst, lo)
			}
			a.TstImm64(dst, 1<<32)
			skips = append(skips, a.Bcond(a64.CondNE))
		}
		return skips
	}

	emitTwoPtrGuards := func(a *a64.Asm, dstA, srcA linAddr, srcExtra uint32, allowEqual bool) (skips []int) {
		skips = append(skips, emitComputeAddr32(a, X16, dstA)...)
		a.Adds32(a64.XZR, X16, X1)
		skips = append(skips, a.Bcond(a64.CondCS))

		skips = append(skips, emitComputeAddr32(a, X17, srcA)...)
		if srcExtra == 0 {
			a.Adds32(a64.XZR, X17, X1)
			skips = append(skips, a.Bcond(a64.CondCS))
		} else {
			a.AddImm32(X17, X17, srcExtra)
			a.CmpImm32(X17, srcExtra)
			skips = append(skips, a.Bcond(a64.CondCC))
			a.Adds32(a64.XZR, X17, X1)
			skips = append(skips, a.Bcond(a64.CondCS))
			a.SubImm32(X17, X17, srcExtra)
		}

		var okBr1, okBr2, okBr3 int = -1, -1, -1
		if allowEqual && srcExtra == 0 {
			a.CmpReg32(X16, X17)
			okBr3 = a.Bcond(a64.CondEQ)
		}
		a.Add32(X16, X16, X1)
		a.CmpReg32(X16, X17)
		okBr1 = a.Bcond(a64.CondLS)
		a.Sub32(X16, X16, X1)

		a.Add32(X17, X17, X1)
		if srcExtra != 0 {
			a.AddImm32(X17, X17, srcExtra)
		}
		a.CmpReg32(X17, X16)
		okBr2 = a.Bcond(a64.CondLS)
		skips = append(skips, a.Branch())

		fix1 := a.Len()
		a.PatchBranch19(okBr1, fix1)
		a.Sub32(X16, X16, X1)
		jmpDone1 := a.Branch()

		fix2 := a.Len()
		a.PatchBranch19(okBr2, fix2)
		a.Sub32(X17, X17, X1)
		if srcExtra != 0 {
			a.SubImm32(X17, X17, srcExtra)
		}

		done := a.Len()
		a.PatchBranch26(jmpDone1, done)
		if okBr3 >= 0 {
			a.PatchBranch19(okBr3, done)
		}
		return skips
	}

	advanceAllStepPhis := func(a *a64.Asm) {
		for i := 0; i < nStep; i++ {
			a.Add32(stepPhis[i].reg, stepPhis[i].reg, X1)
		}
	}

	patchSkips := func(a *a64.Asm, skips []int, scalarOff int) {
		for _, sk := range skips {
			w := uint32(a.B[sk]) | uint32(a.B[sk+1])<<8 | uint32(a.B[sk+2])<<16 | uint32(a.B[sk+3])<<24
			if (w >> 26) == 0x05 {
				a.PatchBranch26(sk, scalarOff)
			} else {
				a.PatchBranch19(sk, scalarOff)
			}
		}
	}

	// findFreeCallerVRegs returns up to 4 caller-saved V-regs (excluding V1, V15, V31)
	// that are provably dead across loop block bid.
	findFreeCallerVRegs := func() (regs [4]Reg, n int) {
		var usedFP uint32
		markFP := func(nid uint16) {
			if int(nid) >= len(e.ir.nodes) {
				return
			}
			nd := &e.ir.nodes[nid]
			if nd.dead {
				return
			}
			if nd.physReg != regNone && irIsFPBank(nd.typ) {
				usedFP |= 1 << uint(nd.physReg)
			}
			if int(nid) < len(e.ir.altHomes) {
				ah := e.ir.altHomes[nid]
				if ah.kind != irAltNone && ah.kind != irAltHi32 {
					usedFP |= 1 << uint(ah.reg)
				}
			}
		}
		var maxIvVal uint16
		for idx := range e.ir.intervals {
			iv := &e.ir.intervals[idx]
			if iv.val > maxIvVal {
				maxIvVal = iv.val
			}
			if iv.start <= b.endPos && iv.end >= b.startPos {
				markFP(iv.val)
			}
		}
		for i := range e.ir.nodes {
			nd := &e.ir.nodes[i]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if nd.block == bid || nd.pos == 0 || nd.op == irPhi || uint16(i) > maxIvVal {
				markFP(uint16(i))
			}
		}
		for _, r := range fpAllocRegs[:24] {
			if r == 1 || r == 15 || r == 31 {
				continue
			}
			if (usedFP & (1 << uint(r))) == 0 {
				regs[n] = r
				n++
				if n == len(regs) {
					break
				}
			}
		}
		return
	}

	// =========================================================================
	// Pattern 1: i32x4 Min-Plus (floyd-warshall): dst[j] = smin(dst[j], src[j] + scalar)
	// =========================================================================
	if (nStores == 1 && step == 4) || (nStores == 2 && step == 8) || (nStores == 4 && step == 16) {
		type minPlusLane struct {
			dstA, srcA     linAddr
			scalarReg      Reg
			scalarLoadAddr Reg
			scalarFromLoad bool
		}
		matchMinPlusStore := func(stID uint16) (minPlusLane, bool) {
			var res minPlusLane
			st := &e.ir.nodes[stID]
			if (st.sub&^irMemFlagMask) != irMemI32 || (st.sub&irMemFlagMask) != 0 {
				return res, false
			}
			da, ok := matchAddr(st.arg0, st.imm32, 0)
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
			isDstLoad := func(vid uint16) bool {
				ln := &e.ir.nodes[vid]
				if ln.dead || ln.op != irLoad || (ln.sub&^irMemFlagMask) != irMemI32 || (ln.sub&irMemFlagMask) != 0 {
					return false
				}
				la, ok2 := matchAddr(ln.arg0, ln.imm32, 0)
				return ok2 && la == res.dstA
			}
			var addID uint16
			if isDstLoad(vA) {
				addID = vB
			} else if isDstLoad(vB) {
				addID = vA
			} else {
				return res, false
			}
			addNd := &e.ir.nodes[addID]
			if addNd.dead || addNd.op != irI32Add {
				return res, false
			}
			trySrcAndScalar := func(sCand, kCand uint16) bool {
				sn := &e.ir.nodes[sCand]
				if sn.dead || sn.op != irLoad || (sn.sub&^irMemFlagMask) != irMemI32 || (sn.sub&irMemFlagMask) != 0 {
					return false
				}
				sa, okS := matchAddr(sn.arg0, sn.imm32, 0)
				if !okS {
					return false
				}
				res.srcA = sa
				if r, okR := isSafeInvGP(kCand); okR {
					res.scalarReg = r
					res.scalarFromLoad = false
					return true
				}
				kn := &e.ir.nodes[kCand]
				if !kn.dead && kn.op == irLoad && (kn.sub&^irMemFlagMask) == irMemI32 && (kn.sub&irMemFlagMask) == 0 && kn.imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.arg0); okL {
						res.scalarLoadAddr = lr
						res.scalarFromLoad = true
						return true
					}
				}
				return false
			}
			if !trySrcAndScalar(addNd.arg0, addNd.arg1) && !trySrcAndScalar(addNd.arg1, addNd.arg0) {
				return res, false
			}
			return res, true
		}

		l0, ok0 := matchMinPlusStore(stores[0])
		if ok0 {
			allOK := true
			for k := 1; k < nStores; k++ {
				lk, okk := matchMinPlusStore(stores[k])
				if !okk || !linAddrStepDelta(l0.dstA, lk.dstA, uint32(k*4)) || !linAddrStepDelta(l0.srcA, lk.srcA, uint32(k*4)) ||
					lk.scalarFromLoad != l0.scalarFromLoad ||
					lk.scalarReg != l0.scalarReg || lk.scalarLoadAddr != l0.scalarLoadAddr {
					allOK = false
					break
				}
			}
			// Verify no unmatched irLoad exists in block (which could trap before stores).
			expectedLoads := nStores * 2
			if l0.scalarFromLoad {
				expectedLoads += nStores
			}
			if nLoadsInBlock > expectedLoads {
				allOK = false
			}
			if allOK {
				a := e.f.a
				e.clobberX16()
				e.clobberScratchGP()
				e.clobberScratchFP()
				e.clobberFlags()

				var skips []int
				skips = append(skips, emitRemAndVecBytes(a)...)
				skips = append(skips, emitTwoPtrGuards(a, l0.dstA, l0.srcA, 0, true)...)

				extraV, nExtraV := findFreeCallerVRegs()
				emitMinPlusLoop := func(a *a64.Asm) {
					if nExtraV >= 2 {
						v2, v3 := extraV[0], extraV[1]
						a.CmpImm32(X1, 32)
						brTail := a.Bcond(a64.CondCC)
						loop32 := a.Len()
						a.LdrQ(1, X16, 0)
						a.LdrQ(v2, X16, 16)
						a.LdrQ(15, X17, 0)
						a.LdrQ(v3, X17, 16)
						a.AddImm64(X17, X17, 32)
						a.NeonAddS(15, 15, 31)
						a.NeonAddS(v3, v3, 31)
						a.NeonSminS(1, 1, 15)
						a.NeonSminS(v2, v2, v3)
						a.StrQ(X16, 0, 1)
						a.StrQ(X16, 16, v2)
						a.AddImm64(X16, X16, 32)
						a.SubsImm32(X1, X1, 32)
						a.CmpImm32(X1, 32)
						a.PatchBranch19(a.Bcond(a64.CondCS), loop32)

						a.PatchBranch19(brTail, a.Len())
						brDone := a.Cbz32(X1)
						a.LdrQ(1, X16, 0)
						a.LdrQPost(15, X17, 16)
						a.NeonAddS(15, 15, 31)
						a.NeonSminS(1, 1, 15)
						a.StrQPost(X16, 16, 1)
						a.PatchBranch19(brDone, a.Len())
						return
					}
					loop16 := a.Len()
					a.LdrQ(1, X16, 0)
					a.LdrQPost(15, X17, 16)
					a.NeonAddS(15, 15, 31)
					a.NeonSminS(1, 1, 15)
					a.StrQPost(X16, 16, 1)
					a.SubsImm32(X1, X1, 16)
					a.PatchBranch19(a.Bcond(a64.CondNE), loop16)
				}

				if l0.scalarFromLoad {
					// Fast path: [sAddr, sAddr+4) disjoint from [X16, X16+X1) -> single NEON loop.
					// Split path: dstStart <= sAddr < dstEnd (e.g. floyd-warshall where path[i][k]
					// is in row i) -> NEON prefix [dstStart, part1), 4-element bit-exact bridge
					// covering sAddr (reloading [sAddr] on each element), then NEON suffix!
					a.Add32(X16, X16, X1)
					a.CmpReg32(l0.scalarLoadAddr, X16)
					okHi := a.Bcond(a64.CondCS) // sAddr >= dstEnd -> disjoint
					a.Sub32(X16, X16, X1)

					a.CmpReg32(l0.scalarLoadAddr, X16)
					ltStart := a.Bcond(a64.CondCC)

					// --- Split path: dstStart <= sAddr < dstEnd ---
					// Require 4-byte alignment of (sAddr - dstStart) so sAddr cannot straddle a 16B bridge boundary.
					a.Sub32(X1, l0.scalarLoadAddr, X16)
					a.TstImm32(X1, 3)
					skips = append(skips, a.Bcond(a64.CondNE))
					// Compute part1 = (sAddr - dstStart) &^ 15 into X1.
					a.AndImm32(X1, X1, ^uint32(15))
					a.AddExtUXTW(X16, linMemReg, X16)
					a.AddExtUXTW(X17, linMemReg, X17)
					skipPart1 := a.Cbz32(X1)
					a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
					a.NeonDupLaneS(31, 31, 0)
					advanceAllStepPhis(a)
					emitMinPlusLoop(a)

					// 4-element bit-exact bridge covering [X16, X16+16) (contains sAddr).
					a.PatchBranch19(skipPart1, a.Len())
					for bk := int32(0); bk < 16; bk += 4 {
						a.FLoadDisp(1, X16, bk, false)
						a.FLoadDisp(15, X17, bk, false)
						a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
						a.NeonAddS(15, 15, 31)
						a.NeonSminS(1, 1, 15)
						a.FStoreDisp(X16, bk, 1, false)
					}
					a.AddImm64(X16, X16, 16)
					a.AddImm64(X17, X17, 16)
					for si := 0; si < nStep; si++ {
						a.AddImm32(stepPhis[si].reg, stepPhis[si].reg, 16)
					}
					// Recompute remaining vecBytes for suffix after sAddr (now sAddr < dst).
					skips = append(skips, emitRemAndVecBytes(a)...)
					a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
					a.NeonDupLaneS(31, 31, 0)
					advanceAllStepPhis(a)
					jmpMainLoop := a.Branch()

					// --- sAddr < dstStart: disjoint iff dstStart >= 4 && sAddr <= dstStart - 4 ---
					a.PatchBranch19(ltStart, a.Len())
					a.CmpImm32(X16, 4)
					skips = append(skips, a.Bcond(a64.CondCC))
					a.SubImm32(X16, X16, 4)
					a.CmpReg32(l0.scalarLoadAddr, X16)
					okLo := a.Bcond(a64.CondLS)
					a.AddImm32(X16, X16, 4)
					skips = append(skips, a.Branch())

					a.PatchBranch19(okHi, a.Len())
					a.Sub32(X16, X16, X1)
					jmpDisjoint := a.Branch()

					a.PatchBranch19(okLo, a.Len())
					a.AddImm32(X16, X16, 4)

					a.PatchBranch26(jmpDisjoint, a.Len())
					a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
					a.NeonDupLaneS(31, 31, 0)
					a.AddExtUXTW(X16, linMemReg, X16)
					a.AddExtUXTW(X17, linMemReg, X17)
					advanceAllStepPhis(a)

					a.PatchBranch26(jmpMainLoop, a.Len())
					emitMinPlusLoop(a)
				} else {
					a.NeonDupGprS(31, l0.scalarReg)
					a.AddExtUXTW(X16, linMemReg, X16)
					a.AddExtUXTW(X17, linMemReg, X17)
					advanceAllStepPhis(a)
					emitMinPlusLoop(a)
				}

				scalarOff := a.Len()
				patchSkips(a, skips, scalarOff)
				return scalarOff
			}
		}
	}

	// =========================================================================
	// Pattern 2: f64x2 AXPY (gemm/2mm/3mm/syrk): dst[j] = dst[j] +/- scale * src[j]
	// =========================================================================
	if (nStores == 1 && step == 8) || (nStores == 2 && step == 16) {
		type axpyLane struct {
			dstA, srcA       linAddr
			isSub            bool
			scaleFReg        Reg
			scaleLoadAddr    Reg
			hasScaleMulConst bool
			scaleMulBits     uint64
			scaleFromLoad    bool
		}
		matchAxpyStore := func(stID uint16) (axpyLane, bool) {
			var res axpyLane
			st := &e.ir.nodes[stID]
			if (st.sub&^irMemFlagMask) != irMemF64 || (st.sub&irMemFlagMask) != 0 {
				return res, false
			}
			da, ok := matchAddr(st.arg0, st.imm32, 0)
			if !ok {
				return res, false
			}
			res.dstA = da
			acc := &e.ir.nodes[st.arg1]
			if acc.dead || (acc.op != irF64Add && acc.op != irF64Sub) {
				return res, false
			}
			res.isSub = acc.op == irF64Sub
			isDstLoad := func(vid uint16) bool {
				ln := &e.ir.nodes[vid]
				if ln.dead || ln.op != irLoad || (ln.sub&^irMemFlagMask) != irMemF64 || (ln.sub&irMemFlagMask) != 0 {
					return false
				}
				la, ok2 := matchAddr(ln.arg0, ln.imm32, 0)
				return ok2 && la == res.dstA
			}
			var mulID uint16
			if isDstLoad(acc.arg0) {
				mulID = acc.arg1
			} else if !res.isSub && isDstLoad(acc.arg1) {
				mulID = acc.arg0
			} else {
				return res, false
			}
			mulNd := &e.ir.nodes[mulID]
			if mulNd.dead || mulNd.op != irF64Mul {
				return res, false
			}
			trySrcAndScale := func(sCand, kCand uint16) bool {
				sn := &e.ir.nodes[sCand]
				if sn.dead || sn.op != irLoad || (sn.sub&^irMemFlagMask) != irMemF64 || (sn.sub&irMemFlagMask) != 0 {
					return false
				}
				sa, okS := matchAddr(sn.arg0, sn.imm32, 0)
				if !okS {
					return false
				}
				res.srcA = sa
				kn := &e.ir.nodes[kCand]
				if kn.dead {
					return false
				}
				if kn.block != bid && kn.physReg != regNone && irIsFPBank(kn.typ) && kn.physReg != 1 && kn.physReg != 15 && kn.physReg != 31 {
					res.scaleFReg = kn.physReg
					res.scaleFromLoad = false
					return true
				}
				if kn.op == irLoad && (kn.sub&^irMemFlagMask) == irMemF64 && (kn.sub&irMemFlagMask) == 0 && kn.imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.arg0); okL {
						res.scaleLoadAddr = lr
						res.scaleFromLoad = true
						res.hasScaleMulConst = false
						return true
					}
				}
				if kn.op == irF64Mul {
					checkLM := func(lID, cID uint16) bool {
						ln := &e.ir.nodes[lID]
						cn := &e.ir.nodes[cID]
						if !ln.dead && ln.op == irLoad && (ln.sub&^irMemFlagMask) == irMemF64 && (ln.sub&irMemFlagMask) == 0 && ln.imm32 == 0 && cn.op == irConstF64 {
							if lr, okL := isSafeInvGP(ln.arg0); okL {
								res.scaleLoadAddr = lr
								res.scaleFromLoad = true
								res.hasScaleMulConst = true
								res.scaleMulBits = cn.imm64
								return true
							}
						}
						return false
					}
					if checkLM(kn.arg0, kn.arg1) || checkLM(kn.arg1, kn.arg0) {
						return true
					}
				}
				return false
			}
			if !trySrcAndScale(mulNd.arg0, mulNd.arg1) && !trySrcAndScale(mulNd.arg1, mulNd.arg0) {
				return res, false
			}
			return res, true
		}

		l0, ok0 := matchAxpyStore(stores[0])
		if ok0 {
			allOK := true
			if nStores == 2 {
				l1, ok1 := matchAxpyStore(stores[1])
				if !ok1 || !linAddrStepDelta(l0.dstA, l1.dstA, 8) || !linAddrStepDelta(l0.srcA, l1.srcA, 8) ||
					l1.isSub != l0.isSub || l1.scaleFromLoad != l0.scaleFromLoad ||
					l1.scaleFReg != l0.scaleFReg || l1.scaleLoadAddr != l0.scaleLoadAddr ||
					l1.hasScaleMulConst != l0.hasScaleMulConst || l1.scaleMulBits != l0.scaleMulBits {
					allOK = false
				}
			}
			expectedLoads := nStores * 2
			if l0.scaleFromLoad {
				expectedLoads += nStores
			}
			if nLoadsInBlock > expectedLoads {
				allOK = false
			}
			if allOK {
				a := e.f.a
				e.clobberX16()
				e.clobberScratchGP()
				e.clobberScratchFP()
				e.clobberFlags()

				var skips []int
				skips = append(skips, emitRemAndVecBytes(a)...)
				skips = append(skips, emitTwoPtrGuards(a, l0.dstA, l0.srcA, 0, true)...)

				if l0.scaleFromLoad {
					a.Add32(X16, X16, X1)
					a.CmpReg32(l0.scaleLoadAddr, X16)
					okHi := a.Bcond(a64.CondCS)
					a.Sub32(X16, X16, X1)
					a.CmpImm32(X16, 8)
					skips = append(skips, a.Bcond(a64.CondCC))
					a.SubImm32(X16, X16, 8)
					a.CmpReg32(l0.scaleLoadAddr, X16)
					okLo := a.Bcond(a64.CondLS)
					a.AddImm32(X16, X16, 8)
					skips = append(skips, a.Branch())

					fixHi := a.Len()
					a.PatchBranch19(okHi, fixHi)
					a.Sub32(X16, X16, X1)
					jmpLoaded := a.Branch()

					fixLo := a.Len()
					a.PatchBranch19(okLo, fixLo)
					a.AddImm32(X16, X16, 8)

					a.PatchBranch26(jmpLoaded, a.Len())
					a.FLdrIdxUXTW(31, linMemReg, l0.scaleLoadAddr, true)
					if l0.hasScaleMulConst {
						e.loadImmFP(15, l0.scaleMulBits, true)
						a.Fmul(31, 31, 15, true)
					}
					a.NeonDupLaneD(31, 31, 0)
				} else {
					a.NeonDupLaneD(31, l0.scaleFReg, 0)
				}

				a.AddExtUXTW(X16, linMemReg, X16)
				a.AddExtUXTW(X17, linMemReg, X17)
				advanceAllStepPhis(a)

				extraV, nExtraV := findFreeCallerVRegs()
				if nExtraV >= 2 {
					v2, v3 := extraV[0], extraV[1]
					a.CmpImm32(X1, 32)
					brTail := a.Bcond(a64.CondCC)
					loop32 := a.Len()
					a.LdrQ(1, X16, 0)
					a.LdrQ(v2, X16, 16)
					a.LdrQ(15, X17, 0)
					a.LdrQ(v3, X17, 16)
					a.AddImm64(X17, X17, 32)
					a.NeonFmul(15, 15, 31, true)
					a.NeonFmul(v3, v3, 31, true)
					if l0.isSub {
						a.NeonFsub(1, 1, 15, true)
						a.NeonFsub(v2, v2, v3, true)
					} else {
						a.NeonFadd(1, 15, 1, true)
						a.NeonFadd(v2, v3, v2, true)
					}
					a.StrQ(X16, 0, 1)
					a.StrQ(X16, 16, v2)
					a.AddImm64(X16, X16, 32)
					a.SubsImm32(X1, X1, 32)
					a.CmpImm32(X1, 32)
					a.PatchBranch19(a.Bcond(a64.CondCS), loop32)

					a.PatchBranch19(brTail, a.Len())
					brDone := a.Cbz32(X1)
					a.LdrQ(1, X16, 0)
					a.LdrQPost(15, X17, 16)
					a.NeonFmul(15, 15, 31, true)
					if l0.isSub {
						a.NeonFsub(1, 1, 15, true)
					} else {
						a.NeonFadd(1, 15, 1, true)
					}
					a.StrQPost(X16, 16, 1)
					a.PatchBranch19(brDone, a.Len())
				} else {
					loopTop := a.Len()
					a.LdrQ(1, X16, 0)
					a.LdrQPost(15, X17, 16)
					a.NeonFmul(15, 15, 31, true)
					if l0.isSub {
						a.NeonFsub(1, 1, 15, true)
					} else {
						a.NeonFadd(1, 15, 1, true)
					}
					a.StrQPost(X16, 16, 1)
					a.SubsImm32(X1, X1, 16)
					brLoop := a.Bcond(a64.CondNE)
					a.PatchBranch19(brLoop, loopTop)
				}

				scalarOff := a.Len()
				patchSkips(a, skips, scalarOff)
				return scalarOff
			}
		}
	}

	// =========================================================================
	// Pattern 3: f64x2 Linear Stencil (jacobi-2d/1d): dst[j] = scale * sum_k(src[j + off_k])
	// =========================================================================
	if nStores == 1 && step == 8 {
		st := &e.ir.nodes[stores[0]]
		if (st.sub&^irMemFlagMask) == irMemF64 && (st.sub&irMemFlagMask) == 0 {
			if dstA, okD := matchAddr(st.arg0, st.imm32, 0); okD {
				valNd := &e.ir.nodes[st.arg1]
				if !valNd.dead && valNd.op == irF64Mul {
					var sumID uint16 = railIRNoVal
					var scaleBits uint64
					if e.ir.nodes[valNd.arg1].op == irConstF64 {
						sumID, scaleBits = valNd.arg0, e.ir.nodes[valNd.arg1].imm64
					} else if e.ir.nodes[valNd.arg0].op == irConstF64 {
						sumID, scaleBits = valNd.arg1, e.ir.nodes[valNd.arg0].imm64
					}
					if sumID != railIRNoVal {
						var tapOffs [6]uint32
						nTaps := 0
						var srcBase linAddr
						srcUseMemOff := false
						hasSrc := false
						okChain := true
						collectLeaf := func(v uint16) {
							if !okChain || nTaps >= len(tapOffs) {
								okChain = false
								return
							}
							vn := &e.ir.nodes[v]
							if vn.dead || vn.op != irLoad || (vn.sub&^irMemFlagMask) != irMemF64 || (vn.sub&irMemFlagMask) != 0 {
								okChain = false
								return
							}
							sa, okS := matchAddr(vn.arg0, vn.imm32, 0)
							if !okS {
								okChain = false
								return
							}
							if !hasSrc {
								srcBase = linAddr{phiReg: sa.phiReg, invBase: sa.invBase, addOff: sa.addOff}
								srcUseMemOff = sa.memOff != 0
								hasSrc = true
							} else if sa.phiReg != srcBase.phiReg || sa.invBase != srcBase.invBase {
								okChain = false
								return
							} else if srcUseMemOff {
								if sa.addOff != srcBase.addOff {
									okChain = false
									return
								}
							} else if sa.memOff != 0 {
								if nTaps == 1 && tapOffs[0] == 0 && sa.addOff == srcBase.addOff {
									srcUseMemOff = true
								} else {
									okChain = false
									return
								}
							}
							if srcUseMemOff {
								tapOffs[nTaps] = sa.memOff
							} else {
								tapOffs[nTaps] = sa.addOff
							}
							nTaps++
						}
						// Strictly left-associative f64.add spine (((t0 + t1) + t2) + ...) to preserve
						// bit-exact IEEE-754 rounding (arbitrary trees fall through to Pattern 4 DAG).
						var collect func(v uint16)
						collect = func(v uint16) {
							if !okChain {
								return
							}
							vn := &e.ir.nodes[v]
							if vn.dead {
								okChain = false
								return
							}
							if vn.op == irF64Add {
								collect(vn.arg0)
								collectLeaf(vn.arg1)
								return
							}
							collectLeaf(v)
						}
						collect(sumID)
						if okChain && nTaps >= 2 && hasSrc && nLoadsInBlock <= nTaps {
							var minOff, maxOff uint32
							if srcUseMemOff {
								minOff, maxOff = tapOffs[0], tapOffs[0]
								for i := 1; i < nTaps; i++ {
									if tapOffs[i] < minOff {
										minOff = tapOffs[i]
									}
									if tapOffs[i] > maxOff {
										maxOff = tapOffs[i]
									}
								}
							} else {
								// Signed comparison on i32.add offsets handles negative stencils (e.g. j-8, j, j+8).
								minS, maxS := int32(tapOffs[0]), int32(tapOffs[0])
								for i := 1; i < nTaps; i++ {
									s := int32(tapOffs[i])
									if s < minS {
										minS = s
									}
									if s > maxS {
										maxS = s
									}
								}
								minOff, maxOff = uint32(minS), uint32(maxS)
							}
							span := maxOff - minOff
							// Keep span <= 4079 so tapOffs[ti]-minOff+16 fits in 12-bit AddImm64.
							if span <= 4079 {
								if srcUseMemOff {
									srcBase.memOff = minOff
								} else {
									srcBase.addOff = minOff
									if !isEncodableAddOff(srcBase.addOff) {
										okChain = false
									}
								}
							} else {
								okChain = false
							}
							if okChain {
								a := e.f.a
								e.clobberX16()
								e.clobberScratchGP()
								e.clobberScratchFP()
								e.clobberFlags()

								var skips []int
								skips = append(skips, emitRemAndVecBytes(a)...)
								skips = append(skips, emitTwoPtrGuards(a, dstA, srcBase, span, false)...)

								e.loadImmFP(31, scaleBits, true)
								a.NeonDupLaneD(31, 31, 0)

								a.AddExtUXTW(X16, linMemReg, X16)
								a.AddExtUXTW(X17, linMemReg, X17)
								advanceAllStepPhis(a)

								// Pick an anchor offset (first tap that is 16B-aligned relative to minOff,
								// e.g. the center tap in a 5-point stencil) so neighbor taps at +/-8 use
								// single-instruction LDUR Q [X17, #+/-8] with zero Add/Sub overhead!
								anchor := uint32(0)
								bestCost := nTaps * 3
								for ci := 0; ci < nTaps; ci++ {
									cand := tapOffs[ci] - minOff
									cost := 0
									for ti := 0; ti < nTaps; ti++ {
										d := int32(tapOffs[ti]-minOff) - int32(cand)
										if (d >= -256 && d <= 255) || (d >= 0 && d%16 == 0) {
											cost++
										} else {
											cost += 3
										}
									}
									if cost < bestCost {
										bestCost = cost
										anchor = cand
									}
								}
								if anchor != 0 {
									a.AddImm64(X17, X17, anchor)
								}
								emitTapLdrQ := func(dst Reg, rel uint32) {
									d := int32(rel) - int32(anchor)
									if (d >= -256 && d <= 255) || (d >= 0 && d%16 == 0) {
										a.LdrQ(dst, X17, d)
									} else if d > 0 {
										a.AddImm64(X17, X17, uint32(d))
										a.LdrQ(dst, X17, 0)
										a.SubImm64(X17, X17, uint32(d))
									} else {
										a.SubImm64(X17, X17, uint32(-d))
										a.LdrQ(dst, X17, 0)
										a.AddImm64(X17, X17, uint32(-d))
									}
								}

								extraV, nExtraV := findFreeCallerVRegs()
								if nExtraV >= 2 {
									v2, v3 := extraV[0], extraV[1]
									a.CmpImm32(X1, 32)
									brTail := a.Bcond(a64.CondCC)
									loop32 := a.Len()
									emitTapLdrQ(1, tapOffs[0]-minOff)
									emitTapLdrQ(v2, tapOffs[0]-minOff+16)
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapOffs[ti]-minOff)
										emitTapLdrQ(v3, tapOffs[ti]-minOff+16)
										a.NeonFadd(1, 1, 15, true)
										a.NeonFadd(v2, v2, v3, true)
									}
									a.NeonFmul(1, 1, 31, true)
									a.NeonFmul(v2, v2, 31, true)
									a.StrQ(X16, 0, 1)
									a.StrQ(X16, 16, v2)
									a.AddImm64(X16, X16, 32)
									a.AddImm64(X17, X17, 32)
									a.SubsImm32(X1, X1, 32)
									a.CmpImm32(X1, 32)
									a.PatchBranch19(a.Bcond(a64.CondCS), loop32)

									a.PatchBranch19(brTail, a.Len())
									brDone := a.Cbz32(X1)
									emitTapLdrQ(1, tapOffs[0]-minOff)
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapOffs[ti]-minOff)
										a.NeonFadd(1, 1, 15, true)
									}
									a.NeonFmul(1, 1, 31, true)
									a.StrQPost(X16, 16, 1)
									a.AddImm64(X17, X17, 16)
									a.PatchBranch19(brDone, a.Len())
								} else {
									loopTop := a.Len()
									emitTapLdrQ(1, tapOffs[0]-minOff)
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapOffs[ti]-minOff)
										a.NeonFadd(1, 1, 15, true)
									}
									a.NeonFmul(1, 1, 31, true)
									a.StrQPost(X16, 16, 1)
									a.AddImm64(X17, X17, 16)
									a.SubsImm32(X1, X1, 16)
									brLoop := a.Bcond(a64.CondNE)
									a.PatchBranch19(brLoop, loopTop)
								}

								scalarOff := a.Len()
								patchSkips(a, skips, scalarOff)
								return scalarOff
							}
						}
					}
				}
			}
		}
	}

	// =========================================================================
	// Pattern 4: General f64x2 Elementwise DAG (1x step=8 or 2x step=16)
	//   dst[j] = F(loads from src_g[j + off], loop-invariant f64s)
	//   using pure bit-exact IEEE-754 f64x2 ops (FADD/FSUB/FMUL/FNEG).
	//   Handles heat-3d (7-tap 3D stencil), fdtd-2d (multi-array diff),
	//   jacobi-1d (2x unrolled 3-tap stencil), syrk scale, etc.
	// =========================================================================
	if (nStores == 1 && step == 8) || (nStores == 2 && step == 16) {
		st0 := &e.ir.nodes[stores[0]]
		if (st0.sub&^irMemFlagMask) == irMemF64 && (st0.sub&irMemFlagMask) == 0 {
			dstA, okDst := matchAddr(st0.arg0, st0.imm32, 0)
			val0 := st0.arg1
			okPair := okDst
			if okPair && nStores == 2 {
				st1 := &e.ir.nodes[stores[1]]
				if (st1.sub&^irMemFlagMask) != irMemF64 || (st1.sub&irMemFlagMask) != 0 {
					okPair = false
				} else {
					dstA1, okDst1 := matchAddr(st1.arg0, st1.imm32, 0)
					val1 := st1.arg1
					if !okDst1 {
						okPair = false
					} else if linAddrStepDelta(dstA, dstA1, 8) {
						// (st0, st1) already ordered
					} else if linAddrStepDelta(dstA1, dstA, 8) {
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
								// Identical node is only valid if loop-invariant or const.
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
								if (an.sub&^irMemFlagMask) != irMemF64 || (an.sub&irMemFlagMask) != 0 ||
									(bn.sub&^irMemFlagMask) != irMemF64 || (bn.sub&irMemFlagMask) != 0 {
									return false
								}
								la, okA := matchAddr(an.arg0, an.imm32, 0)
								lb, okB := matchAddr(bn.arg0, bn.imm32, 0)
								return okA && okB && linAddrStepDelta(la, lb, 8)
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
					kind     dagKind
					nid      uint16
					arg0     int8
					arg1     int8
					groupIdx int8 // for dagLoad: 0 = exact self-load on dst, 1..3 = src group
					imm64    uint64
					invReg   Reg
					loadOff  uint32
					uses     int16
				}
				type baseGroup struct {
					phiReg    Reg
					invBase   Reg
					addOff    uint32 // fixed addOff when useMemOff==true
					useMemOff bool   // true: vary memOff; false: memOff==0, vary addOff
					minOff    uint32
					maxOff    uint32
					ptrReg    Reg
					anchor    uint32
				}
				var nodes [48]dagNode
				nNodes := 0
				nMatchedLoads := 0
				var groups [4]baseGroup
				groups[0] = baseGroup{phiReg: dstA.phiReg, invBase: dstA.invBase, addOff: dstA.addOff, useMemOff: dstA.memOff != 0 || dstA.addOff == 0, minOff: dstA.memOff, maxOff: dstA.memOff}
				if !groups[0].useMemOff {
					groups[0].minOff, groups[0].maxOff = dstA.addOff, dstA.addOff
				}
				nGroups := 1
				dagOK := true

				findOrAddGroup := func(la linAddr) (int8, uint32, bool) {
					if la.phiReg == dstA.phiReg && la.invBase == dstA.invBase {
						if la == dstA {
							return 0, groups[0].minOff, true // exact self-load
						}
						return -1, 0, false // same base with different offset: loop-carried dependence
					}
					for g := 1; g < nGroups; g++ {
						if groups[g].phiReg == la.phiReg && groups[g].invBase == la.invBase {
							var off uint32
							if groups[g].useMemOff {
								if la.addOff != groups[g].addOff {
									return -1, 0, false
								}
								off = la.memOff
								if off < groups[g].minOff {
									groups[g].minOff = off
								}
								if off > groups[g].maxOff {
									groups[g].maxOff = off
								}
							} else {
								if la.memOff != 0 {
									if groups[g].minOff == 0 && groups[g].maxOff == 0 && la.addOff == groups[g].addOff {
										groups[g].useMemOff = true
										off = la.memOff
										if off < groups[g].minOff {
											groups[g].minOff = off
										}
										if off > groups[g].maxOff {
											groups[g].maxOff = off
										}
										return int8(g), off, true
									}
									return -1, 0, false
								}
								off = la.addOff
								if int32(off) < int32(groups[g].minOff) {
									groups[g].minOff = off
								}
								if int32(off) > int32(groups[g].maxOff) {
									groups[g].maxOff = off
								}
							}
							return int8(g), off, true
						}
					}
					if nGroups >= len(groups) {
						return -1, 0, false
					}
					g := nGroups
					useMem := la.memOff != 0
					off := la.memOff
					if !useMem {
						off = la.addOff
					}
					groups[g] = baseGroup{phiReg: la.phiReg, invBase: la.invBase, addOff: la.addOff, useMemOff: useMem, minOff: off, maxOff: off}
					nGroups++
					return int8(g), off, true
				}

				var buildDAG func(nid uint16, depth int) int8
				buildDAG = func(nid uint16, depth int) int8 {
					if !dagOK || depth > 24 || nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
						dagOK = false
						return -1
					}
					// Deduplicate by IR node ID.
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
						if (nd.sub&^irMemFlagMask) != irMemF64 || (nd.sub&irMemFlagMask) != 0 {
							dagOK = false
							return -1
						}
						la, okL := matchAddr(nd.arg0, nd.imm32, 0)
						if !okL {
							dagOK = false
							return -1
						}
						gIdx, loadOff, okG := findOrAddGroup(la)
						if !okG {
							dagOK = false
							return -1
						}
						nMatchedLoads++
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagLoad && nodes[i].groupIdx == gIdx && nodes[i].loadOff == loadOff {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{kind: dagLoad, nid: nid, groupIdx: gIdx, loadOff: loadOff}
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
				if dagOK && rootIdx >= 0 && nNodes >= 2 && nLoadsInBlock <= nMatchedLoads*nStores {
					// Check span and offset encodability limits for every source group.
					for g := 1; g < nGroups; g++ {
						if groups[g].maxOff-groups[g].minOff > 16384 || (!groups[g].useMemOff && !isEncodableAddOff(groups[g].minOff)) {
							dagOK = false
							break
						}
					}
				} else {
					dagOK = false
				}

				if dagOK {
					// Compute use counts.
					for i := 0; i < nNodes; i++ {
						if nodes[i].kind >= dagAdd {
							nodes[nodes[i].arg0].uses++
							if nodes[i].arg1 >= 0 {
								nodes[nodes[i].arg1].uses++
							}
						}
					}
					nodes[rootIdx].uses++

					// Collect free caller-saved V-regs and GP-regs not live during loop block bid.
					var usedFP, usedGP uint32
					markBusy := func(nid uint16) {
						if int(nid) >= len(e.ir.nodes) {
							return
						}
						nd := &e.ir.nodes[nid]
						if nd.dead {
							return
						}
						if nd.physReg != regNone {
							if irIsFPBank(nd.typ) {
								usedFP |= 1 << uint(nd.physReg)
							} else {
								usedGP |= 1 << uint(nd.physReg)
							}
						}
						if int(nid) < len(e.ir.altHomes) {
							ah := e.ir.altHomes[nid]
							if ah.kind == irAltHi32 {
								usedGP |= 1 << uint(ah.reg)
							} else if ah.kind != irAltNone {
								usedFP |= 1 << uint(ah.reg)
							}
						}
					}
					var maxIvVal uint16
					for idx := range e.ir.intervals {
						iv := &e.ir.intervals[idx]
						if iv.val > maxIvVal {
							maxIvVal = iv.val
						}
						if iv.start <= b.endPos && iv.end >= b.startPos {
							markBusy(iv.val)
						}
					}
					for i := range e.ir.nodes {
						nd := &e.ir.nodes[i]
						if nd.dead || nd.op.isConst() {
							continue
						}
						if nd.block == bid || nd.pos == 0 || nd.op == irPhi || uint16(i) > maxIvVal {
							markBusy(uint16(i))
						}
					}
					if limitReg != regNone {
						usedGP |= 1 << uint(limitReg)
					}
					for i := 0; i < nStep; i++ {
						usedGP |= 1 << uint(stepPhis[i].reg)
					}

					var freeV [24]Reg
					nFreeV := 0
					freeV[nFreeV] = 1
					nFreeV++
					freeV[nFreeV] = 15
					nFreeV++
					freeV[nFreeV] = 31
					nFreeV++
					for _, r := range fpAllocRegs[:24] {
						if r == 1 || r == 15 || r == 31 {
							continue
						}
						if (usedFP & (1 << uint(r))) == 0 {
							freeV[nFreeV] = r
							nFreeV++
						}
					}

					var freeGP [7]Reg
					nFreeGP := 0
					for r := X9; r <= X15; r++ {
						if (usedGP & (1 << uint(r))) == 0 {
							freeGP[nFreeGP] = r
							nFreeGP++
						}
					}
					// Need 1 GP per extra group beyond groups[0..1], plus 1 tmpGP if any span > 4095.
					needTmpGP := false
					for g := 1; g < nGroups; g++ {
						if groups[g].maxOff-groups[g].minOff > 4095 {
							needTmpGP = true
						}
					}
					extraGPNeeded := 0
					if nGroups > 2 {
						extraGPNeeded += nGroups - 2
					}
					if needTmpGP {
						extraGPNeeded++
					}
					if nFreeGP < extraGPNeeded {
						dagOK = false
					}

					// Dry-run V-reg allocation for the DAG.
					var nodeVReg [48]Reg
					if dagOK {
						pool := freeV[:nFreeV]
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
						// Pin invariants (const / invFP) first.
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagConst || nodes[i].kind == dagInvFP {
								r, ok := popV()
								if !ok {
									dagOK = false
									break
								}
								nodeVReg[i] = r
							}
						}
						// Allocate loop-body nodes with immediate ref-count recycling.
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
							// Decrement child uses and reclaim any non-invariant dead child.
							a0 := nodes[i].arg0
							a1 := nodes[i].arg1
							reused := Reg(regNone)
							remUses[a0]--
							if remUses[a0] == 0 && nodes[a0].kind != dagConst && nodes[a0].kind != dagInvFP {
								reused = nodeVReg[a0]
							}
							if a1 >= 0 {
								remUses[a1]--
								if remUses[a1] == 0 && nodes[a1].kind != dagConst && nodes[a1].kind != dagInvFP {
									if reused == regNone {
										reused = nodeVReg[a1]
									} else if nodeVReg[a1] != reused {
										pushV(nodeVReg[a1])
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
						}
					}

					if dagOK {
						// Assign pointer registers to groups.
						groups[0].ptrReg = X16
						if nGroups >= 2 {
							groups[1].ptrReg = X17
						}
						var tmpGP Reg = regNone
						for g := 2; g < nGroups; g++ {
							groups[g].ptrReg = freeGP[g-2]
						}
						if needTmpGP {
							if nGroups > 2 {
								tmpGP = freeGP[nGroups-2]
							} else {
								tmpGP = freeGP[0]
							}
						}

						a := e.f.a
						e.clobberX16()
						e.clobberScratchGP()
						e.clobberScratchFP()
						e.clobberFlags()

						emitAddImm32Any := func(dst, src Reg, imm uint32) {
							if imm == 0 {
								if dst != src {
									a.MovReg32(dst, src)
								}
								return
							}
							cur := src
							if hi := imm & 0xFFF000; hi != 0 {
								a.AddImm32LSL12(dst, cur, hi)
								cur = dst
							}
							if lo := imm & 0xFFF; lo != 0 {
								a.AddImm32(dst, cur, lo)
							}
						}
						emitSubImm32Any := func(dst, src Reg, imm uint32) {
							if imm == 0 {
								if dst != src {
									a.MovReg32(dst, src)
								}
								return
							}
							cur := src
							if hi := imm & 0xFFF000; hi != 0 {
								a.SubImm32LSL12(dst, cur, hi)
								cur = dst
							}
							if lo := imm & 0xFFF; lo != 0 {
								a.SubImm32(dst, cur, lo)
							}
						}
						emitAddImm64Any := func(dst, src Reg, imm uint32) {
							if imm == 0 {
								return
							}
							cur := src
							if hi := imm & 0xFFF000; hi != 0 {
								a.AddImm64LSL12(dst, cur, hi)
								cur = dst
							}
							if lo := imm & 0xFFF; lo != 0 {
								a.AddImm64(dst, cur, lo)
							}
						}
						emitSubImm64Any := func(dst, src Reg, imm uint32) {
							if imm == 0 {
								return
							}
							cur := src
							if hi := imm & 0xFFF000; hi != 0 {
								a.SubImm64LSL12(dst, cur, hi)
								cur = dst
							}
							if lo := imm & 0xFFF; lo != 0 {
								a.SubImm64(dst, cur, lo)
							}
						}

						var skips []int
						skips = append(skips, emitRemAndVecBytes(a)...)

						groupBaseAddr := func(g int) linAddr {
							if groups[g].useMemOff {
								return linAddr{phiReg: groups[g].phiReg, invBase: groups[g].invBase, addOff: groups[g].addOff, memOff: groups[g].minOff}
							}
							return linAddr{phiReg: groups[g].phiReg, invBase: groups[g].invBase, addOff: groups[g].minOff}
						}

						// Compute & guard all base groups.
						if nGroups == 1 {
							// Self-only (e.g. dst[j] = dst[j] * scale): only need dst 32-bit wrap guard.
							skips = append(skips, emitComputeAddr32(a, X16, dstA)...)
							a.Adds32(a64.XZR, X16, X1)
							skips = append(skips, a.Bcond(a64.CondCS))
						} else if nGroups == 2 && groups[1].maxOff-groups[1].minOff <= 4095 {
							srcBase := groupBaseAddr(1)
							skips = append(skips, emitTwoPtrGuards(a, dstA, srcBase, groups[1].maxOff-groups[1].minOff, false)...)
						} else {
							// General multi-group or large-span bounds + aliasing guards.
							skips = append(skips, emitComputeAddr32(a, X16, dstA)...)
							a.Adds32(a64.XZR, X16, X1)
							skips = append(skips, a.Bcond(a64.CondCS))
							for g := 1; g < nGroups; g++ {
								gBase := groupBaseAddr(g)
								span := groups[g].maxOff - groups[g].minOff
								pReg := groups[g].ptrReg
								skips = append(skips, emitComputeAddr32(a, pReg, gBase)...)
								if span == 0 {
									a.Adds32(a64.XZR, pReg, X1)
									skips = append(skips, a.Bcond(a64.CondCS))
								} else {
									emitAddImm32Any(pReg, pReg, span)
									if span <= 4095 {
										a.CmpImm32(pReg, span)
									} else {
										a.MovImm32(tmpGP, int32(span))
										a.CmpReg32(pReg, tmpGP)
									}
									skips = append(skips, a.Bcond(a64.CondCC))
									a.Adds32(a64.XZR, pReg, X1)
									skips = append(skips, a.Bcond(a64.CondCS))
									emitSubImm32Any(pReg, pReg, span)
								}
								// Disjointness vs dst [X16, X16+X1):
								//   X16 + X1 <= pReg   OR   pReg + X1 + span <= X16
								a.Add32(X16, X16, X1)
								a.CmpReg32(X16, pReg)
								ok1 := a.Bcond(a64.CondLS)
								a.Sub32(X16, X16, X1)

								a.Add32(pReg, pReg, X1)
								if span != 0 {
									emitAddImm32Any(pReg, pReg, span)
								}
								a.CmpReg32(pReg, X16)
								ok2 := a.Bcond(a64.CondLS)
								skips = append(skips, a.Branch())

								a.PatchBranch19(ok1, a.Len())
								a.Sub32(X16, X16, X1)
								jDone := a.Branch()

								a.PatchBranch19(ok2, a.Len())
								a.Sub32(pReg, pReg, X1)
								if span != 0 {
									emitSubImm32Any(pReg, pReg, span)
								}
								a.PatchBranch26(jDone, a.Len())
							}
						}

						// Splat all invariant f64 leaves into their pinned V-regs.
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagConst {
								e.loadImmFP(nodeVReg[i], nodes[i].imm64, true)
								a.NeonDupLaneD(nodeVReg[i], nodeVReg[i], 0)
							} else if nodes[i].kind == dagInvFP {
								a.NeonDupLaneD(nodeVReg[i], nodes[i].invReg, 0)
							}
						}

						// Convert group offsets to host pointers, pick optimal anchor per src group, and advance Phis.
						for g := 0; g < nGroups; g++ {
							a.AddExtUXTW(groups[g].ptrReg, linMemReg, groups[g].ptrReg)
						}
						advanceAllStepPhis(a)

						for g := 1; g < nGroups; g++ {
							bestAnchor := uint32(0)
							bestCost := 1 << 30
							for i := 0; i < nNodes; i++ {
								if nodes[i].kind != dagLoad || int(nodes[i].groupIdx) != g {
									continue
								}
								cand := nodes[i].loadOff - groups[g].minOff
								cost := 0
								for j := 0; j < nNodes; j++ {
									if nodes[j].kind != dagLoad || int(nodes[j].groupIdx) != g {
										continue
									}
									d := int32(nodes[j].loadOff-groups[g].minOff) - int32(cand)
									if (d >= -256 && d <= 255) || (d >= 0 && d <= 65520 && d%16 == 0) {
										cost++
									} else {
										cost += 3
									}
								}
								if cost < bestCost {
									bestCost = cost
									bestAnchor = cand
								}
							}
							groups[g].anchor = bestAnchor
							if bestAnchor != 0 {
								emitAddImm64Any(groups[g].ptrReg, groups[g].ptrReg, bestAnchor)
							}
						}

						// Emit the 128-bit f64x2 DAG vector loop!
						loopTop := a.Len()
						for i := 0; i < nNodes; i++ {
							n := &nodes[i]
							vd := nodeVReg[i]
							switch n.kind {
							case dagLoad:
								g := int(n.groupIdx)
								pReg := groups[g].ptrReg
								if g == 0 {
									a.LdrQ(vd, pReg, 0)
								} else {
									d := int32(n.loadOff-groups[g].minOff) - int32(groups[g].anchor)
									if (d >= -256 && d <= 255) || (d >= 0 && d <= 65520 && d%16 == 0) {
										a.LdrQ(vd, pReg, d)
									} else if d > 0 {
										emitAddImm64Any(pReg, pReg, uint32(d))
										a.LdrQ(vd, pReg, 0)
										emitSubImm64Any(pReg, pReg, uint32(d))
									} else {
										emitSubImm64Any(pReg, pReg, uint32(-d))
										a.LdrQ(vd, pReg, 0)
										emitAddImm64Any(pReg, pReg, uint32(-d))
									}
								}
							case dagAdd:
								a.NeonFadd(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
							case dagSub:
								a.NeonFsub(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
							case dagMul:
								a.NeonFmul(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
							case dagDiv:
								a.NeonFdiv(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], true)
							case dagNeg:
								a.NeonFneg(vd, nodeVReg[n.arg0], true)
							}
						}
						a.StrQPost(X16, 16, nodeVReg[rootIdx])
						for g := 1; g < nGroups; g++ {
							a.AddImm64(groups[g].ptrReg, groups[g].ptrReg, 16)
						}
						a.SubsImm32(X1, X1, 16)
						brLoop := a.Bcond(a64.CondNE)
						a.PatchBranch19(brLoop, loopTop)

						scalarOff := a.Len()
						patchSkips(a, skips, scalarOff)
						return scalarOff
					}
				}
			}
		}
	}

	return -1
}
