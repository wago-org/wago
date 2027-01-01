// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// isNeonArrayVectorizable reports whether 1-block self-loop hdrID matches a
// bit-exact 128-bit NEON elementwise array pattern (i32x4 min-plus, f64x2 AXPY,
// or f64x2 linear stencil), so unrollSmallInnerLoops preserves its 1-block form
// for tryEmitNeonArrayPreLoop instead of splitting it into multi-block scalar code.
func (zColdNeon) isNeonArrayVectorizable(f *irFunc, hdrID uint16) bool {
	b := &f.Blocks[hdrID]
	if !b.IsLoopHdr || b.Term != irTermBranch || len(b.Preds) != 2 || b.TermCond == railIRNoVal {
		return false
	}
	twoBlockMidExit := false
	var bodyID uint16 = railIRNoBlock
	backPred := hdrID
	if (b.Succ0 == hdrID) != (b.Succ1 == hdrID) {
		// 1-block bottom-tested self-loop.
		if len(b.Nodes) < 6 || len(b.Nodes) > 128 {
			return false
		}
	} else if b.Succ0 != hdrID && b.Succ1 != hdrID {
		// 2-block mid-loop-exit (e.g. odd-trip 2x unrolled f64x2 AXPY):
		// hdr (lane 0 + exit branch) -> body (lane 1 + step +16) -> hdr.
		for _, cand := range [2]uint16{b.Succ0, b.Succ1} {
			if cand == railIRNoBlock || int(cand) >= len(f.Blocks) {
				continue
			}
			cb := &f.Blocks[cand]
			if !cb.IsLoopHdr && len(cb.Preds) == 1 && cb.Preds[0] == hdrID && len(cb.Phis) == 0 && cb.Term == irTermJump && cb.Succ0 == hdrID {
				bodyID = cand
				break
			}
		}
		if bodyID == railIRNoBlock || len(b.Nodes)+len(f.Blocks[bodyID].Nodes) < 6 || len(b.Nodes)+len(f.Blocks[bodyID].Nodes) > 128 {
			return false
		}
		twoBlockMidExit = true
		backPred = bodyID
	} else {
		return false
	}
	// Check all live Phis are mtI32 stepping by the same constant step in {4, 8, 16}.
	var step uint32
	nStep := 0
	for _, pnid := range b.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue // self-looping invariant phi
		}
		if pnd.Typ != t2.MtI32 || bv == railIRNoVal {
			return false
		}
		bn := &f.Nodes[bv]
		if bn.Dead || bn.Op != irI32Add {
			return false
		}
		var st uint32
		if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
			st = uint32(f.Nodes[bn.Arg1].Imm64)
		} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI32 {
			st = uint32(f.Nodes[bn.Arg0].Imm64)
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
	if nStep == 0 || nStep > 4 || (twoBlockMidExit && step != 16) {
		return false
	}
	// Quick op/store check: 1..4 stores, all loads/stores i32 or f64 with flag==0,
	// and only ops actually handled by tryEmitNeonArrayPreLoop (so loops with
	// f64.div, f64.sqrt, i32.mul, etc. still get scalar unrolling).
	nStores := 0
	var storeSub uint8
	hasF64Op := false
	hasSelect := false
	scanBlk := func(blk *irBlock) bool {
		for _, nid := range blk.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
				continue
			}
			switch nd.Op {
			case irStore:
				if (nd.Sub & irMemFlagMask) != 0 {
					return false
				}
				sub := nd.Sub &^ irMemFlagMask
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
				if (nd.Sub & irMemFlagMask) != 0 {
					return false
				}
				sub := nd.Sub &^ irMemFlagMask
				if sub != irMemI32 && sub != irMemF64 {
					return false
				}
			case irI32Add, irI32Sub, irI32Ne, irI32Eq, irI32LtU, irI32Eqz:
				// addressing, stepping, and loop-exit condition
			case irF64Add, irF64Sub, irF64Mul, irF64Div, irF64Neg:
				hasF64Op = true
			case irSelect, irI32LtS, irI32LeS, irI32GtS, irI32GeS:
				hasSelect = true
			default:
				return false
			}
		}
		return true
	}
	if !scanBlk(b) {
		return false
	}
	if twoBlockMidExit {
		if nStores != 1 || !scanBlk(&f.Blocks[bodyID]) || nStores != 2 {
			return false
		}
		return storeSub == irMemF64 && hasF64Op && !hasSelect && step == 16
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
func (e *zColdVecEmit) tryEmitNeonArrayPreLoop(bid uint16) int {
	b := &e.ir.Blocks[bid]
	if !b.IsLoopHdr || b.Term != irTermBranch || len(b.Preds) != 2 || b.TermCond == railIRNoVal {
		return -1
	}
	backTrue := b.Succ0 == bid
	backFalse := b.Succ1 == bid
	twoBlockMidExit := false
	var bodyBid uint16 = railIRNoBlock
	backPred := bid
	if backTrue != backFalse {
		if len(b.Nodes) < 6 || len(b.Nodes) > 128 {
			return -1
		}
	} else if !backTrue && !backFalse {
		for _, cand := range [2]uint16{b.Succ0, b.Succ1} {
			if cand == railIRNoBlock || int(cand) >= len(e.ir.Blocks) {
				continue
			}
			cb := &e.ir.Blocks[cand]
			if !cb.IsLoopHdr && len(cb.Preds) == 1 && cb.Preds[0] == bid && len(cb.Phis) == 0 && cb.Term == irTermJump && cb.Succ0 == bid {
				bodyBid = cand
				break
			}
		}
		if bodyBid == railIRNoBlock || len(b.Nodes)+len(e.ir.Blocks[bodyBid].Nodes) < 6 || len(b.Nodes)+len(e.ir.Blocks[bodyBid].Nodes) > 128 {
			return -1
		}
		twoBlockMidExit = true
		backPred = bodyBid
		backTrue = b.Succ0 == bodyBid
		backFalse = b.Succ1 == bodyBid
	} else {
		return -1
	}
	gpM, fpM := e.collectEdgeMoves(backPred, bid)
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
	for _, pnid := range b.Phis {
		pnd := &e.ir.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &e.ir.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return -1
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if e.ir.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = e.ir.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue // self-looping invariant phi
		}
		if nStep >= len(stepPhis) || pnd.Typ != t2.MtI32 || pnd.PhysReg == t2.RegNone || bv == railIRNoVal {
			return -1
		}
		r := pnd.PhysReg
		if Reg(r) == X1 || Reg(r) == X16 || Reg(r) == X17 {
			return -1
		}
		bn := &e.ir.Nodes[bv]
		if bn.Dead || bn.Op != irI32Add {
			return -1
		}
		var st uint32
		if bn.Arg0 == pnid && e.ir.Nodes[bn.Arg1].Op == irConstI32 {
			st = uint32(e.ir.Nodes[bn.Arg1].Imm64)
		} else if bn.Arg1 == pnid && e.ir.Nodes[bn.Arg0].Op == irConstI32 {
			st = uint32(e.ir.Nodes[bn.Arg0].Imm64)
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
		stepPhis[nStep] = stepPhi{id: pnid, nextID: bv, reg: Reg(r)}
		nStep++
	}
	if nStep == 0 || (twoBlockMidExit && step != 16) {
		return -1
	}

	// Match exit condition on one of the stepping Phis: jNext != limit / jNext != 0 / jNext <u limit
	// (or for 2-block mid-loop-exit: j != limit / j == limit on the Phi itself).
	jReg := regNone
	var limitConst uint32
	limitReg := regNone
	hasLimitConst := false
	condNd := &e.ir.Nodes[b.TermCond]
	if condNd.Dead {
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
	findStepPhiByID := func(nid uint16) Reg {
		for i := 0; i < nStep; i++ {
			if stepPhis[i].id == nid {
				return stepPhis[i].reg
			}
		}
		return regNone
	}
	isSafeInvGP := func(v uint16) (Reg, bool) {
		if v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
			return regNone, false
		}
		vn := &e.ir.Nodes[v]
		if vn.Dead || vn.Block == bid || (twoBlockMidExit && vn.Block == bodyBid) || vn.PhysReg == t2.RegNone || irIsFPBank(vn.Typ) {
			return regNone, false
		}
		r := vn.PhysReg
		if Reg(r) == X1 || Reg(r) == X16 || Reg(r) == X17 {
			return regNone, false
		}
		for i := 0; i < nStep; i++ {
			if stepPhis[i].reg == Reg(r) {
				return regNone, false
			}
		}
		return Reg(r), true
	}

	condIsLtU := false
	if twoBlockMidExit {
		switch {
		case backTrue && findStepPhiByID(b.TermCond) != regNone:
			jReg = findStepPhiByID(b.TermCond)
			hasLimitConst, limitConst = true, 0
		case condNd.Op == irI32Eqz && backFalse && findStepPhiByID(condNd.Arg0) != regNone:
			jReg = findStepPhiByID(condNd.Arg0)
			hasLimitConst, limitConst = true, 0
		case (condNd.Op == irI32Ne && backTrue) || (condNd.Op == irI32Eq && backFalse):
			limID := condNd.Arg1
			jReg = findStepPhiByID(condNd.Arg0)
			if jReg == regNone {
				jReg = findStepPhiByID(condNd.Arg1)
				limID = condNd.Arg0
			}
			if jReg == regNone {
				return -1
			}
			ln := &e.ir.Nodes[limID]
			if ln.Op == irConstI32 {
				hasLimitConst, limitConst = true, uint32(ln.Imm64)
			} else if r, ok := isSafeInvGP(limID); ok {
				limitReg = r
			} else {
				return -1
			}
		default:
			return -1
		}
	} else {
		switch {
		case backTrue && findStepPhiByNext(b.TermCond) != regNone:
			jReg = findStepPhiByNext(b.TermCond)
			hasLimitConst, limitConst = true, 0
		case condNd.Op == irI32Eqz && backFalse && findStepPhiByNext(condNd.Arg0) != regNone:
			jReg = findStepPhiByNext(condNd.Arg0)
			hasLimitConst, limitConst = true, 0
		case (condNd.Op == irI32Ne && backTrue) || (condNd.Op == irI32Eq && backFalse) || (condNd.Op == irI32LtU && backTrue):
			condIsLtU = condNd.Op == irI32LtU && backTrue
			jReg = findStepPhiByNext(condNd.Arg0)
			if jReg == regNone {
				return -1
			}
			ln := &e.ir.Nodes[condNd.Arg1]
			if ln.Op == irConstI32 {
				hasLimitConst, limitConst = true, uint32(ln.Imm64)
				if condIsLtU && limitConst == 0 {
					return -1
				}
			} else if r, ok := isSafeInvGP(condNd.Arg1); ok {
				limitReg = r
			} else {
				return -1
			}
		default:
			return -1
		}
	}

	// Collect all stores (1..4), count all live loads, and verify no calls/traps/other side effects.
	var stores [4]uint16
	nStores := 0
	totalLoads := 0
	collectBlk := func(blk *irBlock) bool {
		for _, nid := range blk.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
				continue
			}
			if nd.Op == irStore {
				if nStores >= len(stores) {
					return false
				}
				stores[nStores] = nid
				nStores++
				continue
			}
			if nd.Op == irLoad {
				totalLoads++
				continue
			}
			if !nd.Op.IsPure() {
				return false
			}
		}
		return true
	}
	if !collectBlk(b) {
		return -1
	}
	if twoBlockMidExit {
		if nStores != 1 || !collectBlk(&e.ir.Blocks[bodyBid]) || nStores != 2 {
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
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
			return regNone, regNone, 0, false
		}
		if pr := findStepPhiReg(v); pr != regNone {
			return pr, regNone, addOff, true
		}
		vn := &e.ir.Nodes[v]
		if vn.Dead || vn.Op != irI32Add {
			return regNone, regNone, 0, false
		}
		a0, a1 := vn.Arg0, vn.Arg1
		if e.ir.Nodes[a1].Op == irConstI32 {
			return matchAdd(a0, addOff+uint32(e.ir.Nodes[a1].Imm64), depth+1)
		}
		if e.ir.Nodes[a0].Op == irConstI32 {
			return matchAdd(a1, addOff+uint32(e.ir.Nodes[a0].Imm64), depth+1)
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
		if memOff >= (1 << 24) {
			return linAddr{}, false
		}
		pr, ib, ao, ok := matchAdd(v, 0, 0)
		if !ok {
			return linAddr{}, false
		}
		return linAddr{phiReg: pr, invBase: ib, addOff: ao, memOff: memOff}, true
	}

	emitRemAndVecBytes := func(a *a64.Asm) (skips []int) {
		if hasLimitConst {
			if limitConst == 0 {
				a.Subs32(X1, a64.XZR, jReg)
			} else {
				a.MovImm32(X1, int32(limitConst))
				a.Subs32(X1, X1, jReg)
			}
		} else {
			a.Subs32(X1, limitReg, jReg)
		}
		if twoBlockMidExit {
			// For 2-block mid-exit (`j == limit` exits after lane 0): require
			// `rem = limit - j` to be a non-zero multiple of 16 so `j + rem == limit`
			// leaves the final odd lane 0 for the scalar loop.
			a.TstImm32(X1, 15)
			skips = append(skips, a.Bcond(a64.CondNE))
			a.CmpImm32(X1, 16)
			skips = append(skips, a.Bcond(a64.CondCC))
			return skips
		}
		if condIsLtU {
			// For bottom-tested jNext <u limit: Subs32 clears C (CondCC) iff jReg >u limit.
			skips = append(skips, a.Bcond(a64.CondCC))
		}
		a.CmpImm32(X1, 16+step)
		skips = append(skips, a.Bcond(a64.CondCC))
		a.SubImm32(X1, X1, step)
		a.AndImm32(X1, X1, ^uint32(15))
		return skips
	}

	emitAddImm64U24 := func(a *a64.Asm, dst, src Reg, imm uint32) {
		if imm == 0 {
			if dst != src {
				a.MovReg64(dst, src)
			}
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
	emitSubImm64U24 := func(a *a64.Asm, dst, src Reg, imm uint32) {
		if imm == 0 {
			if dst != src {
				a.MovReg64(dst, src)
			}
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

	// emitComputeAddr32 computes full 32-bit wrapping uint32(invBase + phiReg + addOff)
	// into dst (zero-extended to 64 bits) without clobbering any other register.
	emitComputeAddr32 := func(a *a64.Asm, dst Reg, la linAddr) {
		off := la.addOff
		if off == 0 {
			if la.invBase != regNone {
				a.Add32(dst, la.invBase, la.phiReg)
			} else {
				a.MovReg32(dst, la.phiReg)
			}
			return
		}
		if off < (1 << 24) {
			if la.invBase != regNone {
				a.Add32(dst, la.invBase, la.phiReg)
			} else {
				a.MovReg32(dst, la.phiReg)
			}
			if hi := off & 0xFFF000; hi != 0 {
				a.AddImm32LSL12(dst, dst, hi)
			}
			if lo := off & 0xFFF; lo != 0 {
				a.AddImm32(dst, dst, lo)
			}
			return
		}
		if neg := -off; neg < (1 << 24) {
			if la.invBase != regNone {
				a.Add32(dst, la.invBase, la.phiReg)
			} else {
				a.MovReg32(dst, la.phiReg)
			}
			if hi := neg & 0xFFF000; hi != 0 {
				a.SubImm32LSL12(dst, dst, hi)
			}
			if lo := neg & 0xFFF; lo != 0 {
				a.SubImm32(dst, dst, lo)
			}
			return
		}
		a.MovImm32(dst, int32(off))
		a.Add32(dst, dst, la.phiReg)
		if la.invBase != regNone {
			a.Add32(dst, dst, la.invBase)
		}
	}

	emitLoadMemBytes := func(a *a64.Asm, dst Reg) {
		a.SubImm64(dst, linMemReg, uint32(bdCurBytes))
		a.Load64(dst, dst, 0)
	}

	// emitMemRangeGuard computes validated 64-bit Wasm byte offset
	//   eaStart64 = uint64(uint32(invBase + phiReg + la.addOff)) + uint64(la.memOff)
	// into dstReg, guarding:
	//   1) 32-bit no-wrap for base32 + addSpan + X1 (vecBytes)
	//   2) 64-bit bounds eaStart64 + eaSpan + X1 <= current Wasm memory length
	// Uses scratchReg (must be distinct from dstReg and X1) for carry/memBytes checks.
	emitMemRangeGuard := func(a *a64.Asm, la linAddr, addSpan, eaSpan uint32, dstReg, scratchReg Reg) (skips []int) {
		emitComputeAddr32(a, dstReg, la)
		if addSpan == 0 {
			a.Adds32(a64.XZR, dstReg, X1)
			skips = append(skips, a.Bcond(a64.CondCS))
		} else {
			a.MovImm32(scratchReg, int32(addSpan))
			a.Adds32(scratchReg, dstReg, scratchReg)
			skips = append(skips, a.Bcond(a64.CondCS))
			a.Adds32(a64.XZR, scratchReg, X1)
			skips = append(skips, a.Bcond(a64.CondCS))
		}
		emitAddImm64U24(a, dstReg, dstReg, la.memOff)
		emitLoadMemBytes(a, scratchReg)
		a.Add64(dstReg, dstReg, X1)
		if eaSpan != 0 {
			emitAddImm64U24(a, dstReg, dstReg, eaSpan)
		}
		a.CmpReg64(dstReg, scratchReg)
		skips = append(skips, a.Bcond(a64.CondHI))
		if eaSpan != 0 {
			emitSubImm64U24(a, dstReg, dstReg, eaSpan)
		}
		a.Sub64(dstReg, dstReg, X1)
		return skips
	}

	// emitTwoPtrGuards computes validated 64-bit Wasm offsets X16=dstStart64, X17=srcStart64,
	// checks 32-bit no-wrap and Wasm memory bounds for both, and checks 64-bit disjointness
	// (or exact equality if allowEqual && srcEASpan == 0).
	emitTwoPtrGuards := func(a *a64.Asm, dstA, srcA linAddr, srcAddSpan, srcEASpan uint32, allowEqual bool) (skips []int) {
		skips = append(skips, emitMemRangeGuard(a, dstA, 0, 0, X16, X17)...)
		skips = append(skips, emitMemRangeGuard(a, srcA, srcAddSpan, srcEASpan, X17, X16)...)
		emitComputeAddr32(a, X16, dstA)
		emitAddImm64U24(a, X16, X16, dstA.memOff)

		var okBr1, okBr2, okBr3 int = -1, -1, -1
		if allowEqual && srcEASpan == 0 {
			a.CmpReg64(X16, X17)
			okBr3 = a.Bcond(a64.CondEQ)
		}
		a.Add64(X16, X16, X1)
		a.CmpReg64(X16, X17)
		okBr1 = a.Bcond(a64.CondLS)
		a.Sub64(X16, X16, X1)

		a.Add64(X17, X17, X1)
		if srcEASpan != 0 {
			emitAddImm64U24(a, X17, X17, srcEASpan)
		}
		a.CmpReg64(X17, X16)
		okBr2 = a.Bcond(a64.CondLS)
		skips = append(skips, a.Branch())

		fix1 := a.Len()
		a.PatchBranch19(okBr1, fix1)
		a.Sub64(X16, X16, X1)
		jmpDone1 := a.Branch()

		fix2 := a.Len()
		a.PatchBranch19(okBr2, fix2)
		a.Sub64(X17, X17, X1)
		if srcEASpan != 0 {
			emitSubImm64U24(a, X17, X17, srcEASpan)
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
			if int(nid) >= len(e.ir.Nodes) {
				return
			}
			nd := &e.ir.Nodes[nid]
			if nd.Dead {
				return
			}
			if nd.PhysReg != t2.RegNone && irIsFPBank(nd.Typ) {
				usedFP |= 1 << uint(nd.PhysReg)
			}
			if int(nid) < len(e.ir.AltHomes) {
				ah := e.ir.AltHomes[nid]
				if ah.Kind != irAltNone && ah.Kind != irAltHi32 {
					usedFP |= 1 << uint(ah.Reg)
				}
			}
		}
		_, liveFP := e.liveRegsAtLoopEntry(bid)
		usedFP |= uint32(liveFP)
		for i := range e.ir.Nodes {
			nd := &e.ir.Nodes[i]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			if nd.Block == bid || (twoBlockMidExit && nd.Block == bodyBid) || nd.Pos == 0 {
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
	if !twoBlockMidExit && ((nStores == 1 && step == 4) || (nStores == 2 && step == 8) || (nStores == 4 && step == 16)) {
		type minPlusLane struct {
			dstA, srcA     linAddr
			scalarReg      Reg
			scalarLoadAddr Reg
			scalarLoadNID  uint16
			scalarFromLoad bool
		}
		var matchedLoads loadSet
		matchMinPlusStore := func(stID uint16) (minPlusLane, bool) {
			var res minPlusLane
			st := &e.ir.Nodes[stID]
			if (st.Sub&^irMemFlagMask) != irMemI32 || (st.Sub&irMemFlagMask) != 0 {
				return res, false
			}
			da, ok := matchAddr(st.Arg0, st.Imm32)
			if !ok {
				return res, false
			}
			res.dstA = da
			sel := &e.ir.Nodes[st.Arg1]
			if sel.Dead || sel.Op != irSelect || sel.Typ != t2.MtI32 {
				return res, false
			}
			cmpNd := &e.ir.Nodes[sel.Arg2]
			if cmpNd.Dead {
				return res, false
			}
			var vA, vB uint16
			switch cmpNd.Op {
			case irI32GtS, irI32GeS:
				if cmpNd.Arg0 == sel.Arg1 && cmpNd.Arg1 == sel.Arg0 {
					vA, vB = sel.Arg0, sel.Arg1
				} else {
					return res, false
				}
			case irI32LtS, irI32LeS:
				if cmpNd.Arg0 == sel.Arg0 && cmpNd.Arg1 == sel.Arg1 {
					vA, vB = sel.Arg0, sel.Arg1
				} else {
					return res, false
				}
			default:
				return res, false
			}
			isDstLoad := func(vid uint16) bool {
				ln := &e.ir.Nodes[vid]
				if ln.Dead || ln.Op != irLoad || (ln.Sub&^irMemFlagMask) != irMemI32 || (ln.Sub&irMemFlagMask) != 0 {
					return false
				}
				la, ok2 := matchAddr(ln.Arg0, ln.Imm32)
				return ok2 && la == res.dstA
			}
			var dstLdID, addID uint16
			if isDstLoad(vA) {
				dstLdID, addID = vA, vB
			} else if isDstLoad(vB) {
				dstLdID, addID = vB, vA
			} else {
				return res, false
			}
			if !addLoadID(&matchedLoads, dstLdID) {
				return res, false
			}
			addNd := &e.ir.Nodes[addID]
			if addNd.Dead || addNd.Op != irI32Add {
				return res, false
			}
			trySrcAndScalar := func(sCand, kCand uint16) bool {
				sn := &e.ir.Nodes[sCand]
				if sn.Dead || sn.Op != irLoad || (sn.Sub&^irMemFlagMask) != irMemI32 || (sn.Sub&irMemFlagMask) != 0 {
					return false
				}
				sa, okS := matchAddr(sn.Arg0, sn.Imm32)
				if !okS {
					return false
				}
				res.srcA = sa
				if r, okR := isSafeInvGP(kCand); okR {
					if !addLoadID(&matchedLoads, sCand) {
						return false
					}
					res.scalarReg = r
					res.scalarFromLoad = false
					return true
				}
				kn := &e.ir.Nodes[kCand]
				if !kn.Dead && kn.Op == irLoad && (kn.Sub&^irMemFlagMask) == irMemI32 && (kn.Sub&irMemFlagMask) == 0 && kn.Imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.Arg0); okL {
						if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, kCand) {
							return false
						}
						res.scalarLoadAddr = lr
						res.scalarLoadNID = kCand
						res.scalarFromLoad = true
						return true
					}
				}
				return false
			}
			if !trySrcAndScalar(addNd.Arg0, addNd.Arg1) && !trySrcAndScalar(addNd.Arg1, addNd.Arg0) {
				return res, false
			}
			return res, true
		}

		l0, ok0 := matchMinPlusStore(stores[0])
		if ok0 {
			allOK := true
			var laneScalarLoads [4]uint16
			laneScalarLoads[0] = l0.scalarLoadNID
			for k := 1; k < nStores; k++ {
				lk, okk := matchMinPlusStore(stores[k])
				if !okk || !linAddrShiftedBy(l0.dstA, lk.dstA, uint32(k*4)) ||
					!linAddrShiftedBy(l0.srcA, lk.srcA, uint32(k*4)) ||
					lk.scalarFromLoad != l0.scalarFromLoad ||
					lk.scalarReg != l0.scalarReg || lk.scalarLoadAddr != l0.scalarLoadAddr {
					allOK = false
					break
				}
				laneScalarLoads[k] = lk.scalarLoadNID
			}
			// For unrolled loops (nStores > 1) with scalarFromLoad, the 4-element
			// aliasing bridge reloads sAddr before each element store. That is only
			// bit-exact when each unrolled lane had its own distinct reload AFTER the
			// previous lane's store; otherwise bail to scalar if sAddr aliases dst.
			reloadPerElem := nStores == 1
			if allOK && l0.scalarFromLoad && nStores > 1 {
				nodePos := func(target uint16) int {
					for idx, nid := range b.Nodes {
						if nid == target {
							return idx
						}
					}
					return -1
				}
				reloadPerElem = true
				for k := 0; k < nStores; k++ {
					lPos := nodePos(laneScalarLoads[k])
					sPos := nodePos(stores[k])
					if lPos < 0 || sPos < 0 || lPos > sPos {
						reloadPerElem = false
						break
					}
					if k > 0 {
						prevSPos := nodePos(stores[k-1])
						if prevSPos < 0 || lPos < prevSPos {
							reloadPerElem = false
							break
						}
					}
				}
			}
			if allOK && matchedLoads.n != totalLoads {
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
				if l0.scalarFromLoad {
					// Verify [sAddr, sAddr+4) is in bounds of current Wasm memory.
					emitLoadMemBytes(a, X17)
					a.AddImm64(X16, l0.scalarLoadAddr, 4)
					a.CmpReg64(X16, X17)
					skips = append(skips, a.Bcond(a64.CondHI))
				}
				skips = append(skips, emitTwoPtrGuards(a, l0.dstA, l0.srcA, 0, 0, true)...)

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
					// Split path: dstStart <= sAddr < dstEnd and (sAddr - dstStart) & 15 <= 12 ->
					//   NEON prefix [dstStart, part1), 4-element bit-exact bridge covering [sAddr, sAddr+4),
					//   then NEON suffix. Unaligned straddling cases skip to scalar.
					a.Add64(X16, X16, X1)
					a.CmpReg64(l0.scalarLoadAddr, X16)
					okHi := a.Bcond(a64.CondCS) // sAddr >= dstEnd -> disjoint
					a.Sub64(X16, X16, X1)

					a.CmpReg64(l0.scalarLoadAddr, X16)
					ltStart := a.Bcond(a64.CondCC)

					// --- Split path: dstStart <= sAddr < dstEnd ---
					var jmpMainLoop int
					hasSplitPath := reloadPerElem
					if !hasSplitPath {
						// Shared pre-store scalar load in an unrolled loop: bail to
						// scalar when sAddr aliases [dstStart, dstEnd).
						skips = append(skips, a.Branch())
					} else {
						// Reject if [sAddr, sAddr+4) straddles a 16-byte chunk boundary ((rel & 15) > 12).
						a.Sub64(X1, l0.scalarLoadAddr, X16)
						a.AndImm32(X1, X1, 15)
						a.CmpImm32(X1, 12)
						skips = append(skips, a.Bcond(a64.CondHI))
						// Compute part1 = (sAddr - dstStart) &^ 15 into X1.
						a.Sub64(X1, l0.scalarLoadAddr, X16)
						a.AndImm32(X1, X1, ^uint32(15))
						a.Add64(X16, linMemReg, X16)
						a.Add64(X17, linMemReg, X17)
						skipPart1 := a.Cbz32(X1)
						a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
						a.NeonDupLaneS(31, 31, 0)
						advanceAllStepPhis(a)
						emitMinPlusLoop(a)

						// 4-element bit-exact bridge covering [X16, X16+16) (contains [sAddr, sAddr+4)).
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
						// Recompute remaining vecBytes for suffix after sAddr (now sAddr + 4 <= dst).
						skips = append(skips, emitRemAndVecBytes(a)...)
						a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
						a.NeonDupLaneS(31, 31, 0)
						advanceAllStepPhis(a)
						jmpMainLoop = a.Branch()
					}

					// --- sAddr < dstStart: disjoint iff dstStart >= 4 && sAddr <= dstStart - 4 ---
					a.PatchBranch19(ltStart, a.Len())
					a.CmpImm64(X16, 4)
					skips = append(skips, a.Bcond(a64.CondCC))
					a.SubImm64(X16, X16, 4)
					a.CmpReg64(l0.scalarLoadAddr, X16)
					okLo := a.Bcond(a64.CondLS)
					a.AddImm64(X16, X16, 4)
					skips = append(skips, a.Branch())

					a.PatchBranch19(okHi, a.Len())
					a.Sub64(X16, X16, X1)
					jmpDisjoint := a.Branch()

					a.PatchBranch19(okLo, a.Len())
					a.AddImm64(X16, X16, 4)

					a.PatchBranch26(jmpDisjoint, a.Len())
					a.FLdrIdxUXTW(31, linMemReg, l0.scalarLoadAddr, false)
					a.NeonDupLaneS(31, 31, 0)
					a.Add64(X16, linMemReg, X16)
					a.Add64(X17, linMemReg, X17)
					advanceAllStepPhis(a)

					if hasSplitPath {
						a.PatchBranch26(jmpMainLoop, a.Len())
					}
					emitMinPlusLoop(a)
				} else {
					a.NeonDupGprS(31, l0.scalarReg)
					a.Add64(X16, linMemReg, X16)
					a.Add64(X17, linMemReg, X17)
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
		var matchedLoads loadSet
		matchAxpyStore := func(stID uint16) (axpyLane, bool) {
			var res axpyLane
			st := &e.ir.Nodes[stID]
			if (st.Sub&^irMemFlagMask) != irMemF64 || (st.Sub&irMemFlagMask) != 0 {
				return res, false
			}
			da, ok := matchAddr(st.Arg0, st.Imm32)
			if !ok {
				return res, false
			}
			res.dstA = da
			acc := &e.ir.Nodes[st.Arg1]
			if acc.Dead || (acc.Op != irF64Add && acc.Op != irF64Sub) {
				return res, false
			}
			res.isSub = acc.Op == irF64Sub
			isDstLoad := func(vid uint16) bool {
				ln := &e.ir.Nodes[vid]
				if ln.Dead || ln.Op != irLoad || (ln.Sub&^irMemFlagMask) != irMemF64 || (ln.Sub&irMemFlagMask) != 0 {
					return false
				}
				la, ok2 := matchAddr(ln.Arg0, ln.Imm32)
				return ok2 && la == res.dstA
			}
			var dstLdID, mulID uint16
			if isDstLoad(acc.Arg0) {
				dstLdID, mulID = acc.Arg0, acc.Arg1
			} else if !res.isSub && isDstLoad(acc.Arg1) {
				dstLdID, mulID = acc.Arg1, acc.Arg0
			} else {
				return res, false
			}
			if !addLoadID(&matchedLoads, dstLdID) {
				return res, false
			}
			mulNd := &e.ir.Nodes[mulID]
			if mulNd.Dead || mulNd.Op != irF64Mul {
				return res, false
			}
			trySrcAndScale := func(sCand, kCand uint16) bool {
				sn := &e.ir.Nodes[sCand]
				if sn.Dead || sn.Op != irLoad || (sn.Sub&^irMemFlagMask) != irMemF64 || (sn.Sub&irMemFlagMask) != 0 {
					return false
				}
				sa, okS := matchAddr(sn.Arg0, sn.Imm32)
				if !okS {
					return false
				}
				res.srcA = sa
				kn := &e.ir.Nodes[kCand]
				if kn.Dead {
					return false
				}
				if kn.Block != bid && (!twoBlockMidExit || kn.Block != bodyBid) && kn.PhysReg != t2.RegNone && irIsFPBank(kn.Typ) && kn.PhysReg != 1 && kn.PhysReg != 15 && kn.PhysReg != 31 {
					if !addLoadID(&matchedLoads, sCand) {
						return false
					}
					res.scaleFReg = Reg(kn.PhysReg)
					res.scaleFromLoad = false
					return true
				}
				if kn.Op == irLoad && (kn.Sub&^irMemFlagMask) == irMemF64 && (kn.Sub&irMemFlagMask) == 0 && kn.Imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.Arg0); okL {
						if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, kCand) {
							return false
						}
						res.scaleLoadAddr = lr
						res.scaleFromLoad = true
						res.hasScaleMulConst = false
						return true
					}
				}
				if kn.Op == irF64Mul {
					checkLM := func(lID, cID uint16) bool {
						ln := &e.ir.Nodes[lID]
						cn := &e.ir.Nodes[cID]
						if !ln.Dead && ln.Op == irLoad && (ln.Sub&^irMemFlagMask) == irMemF64 && (ln.Sub&irMemFlagMask) == 0 && ln.Imm32 == 0 && cn.Op == irConstF64 {
							if lr, okL := isSafeInvGP(ln.Arg0); okL {
								if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, lID) {
									return false
								}
								res.scaleLoadAddr = lr
								res.scaleFromLoad = true
								res.hasScaleMulConst = true
								res.scaleMulBits = cn.Imm64
								return true
							}
						}
						return false
					}
					if checkLM(kn.Arg0, kn.Arg1) || checkLM(kn.Arg1, kn.Arg0) {
						return true
					}
				}
				return false
			}
			if !trySrcAndScale(mulNd.Arg0, mulNd.Arg1) && !trySrcAndScale(mulNd.Arg1, mulNd.Arg0) {
				return res, false
			}
			return res, true
		}

		l0, ok0 := matchAxpyStore(stores[0])
		if ok0 {
			allOK := true
			if nStores == 2 {
				l1, ok1 := matchAxpyStore(stores[1])
				if !ok1 || !linAddrShiftedBy(l0.dstA, l1.dstA, 8) ||
					!linAddrShiftedBy(l0.srcA, l1.srcA, 8) ||
					l1.isSub != l0.isSub || l1.scaleFromLoad != l0.scaleFromLoad ||
					l1.scaleFReg != l0.scaleFReg || l1.scaleLoadAddr != l0.scaleLoadAddr ||
					l1.hasScaleMulConst != l0.hasScaleMulConst || l1.scaleMulBits != l0.scaleMulBits {
					allOK = false
				}
			}
			if allOK && matchedLoads.n != totalLoads {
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
				if l0.scaleFromLoad {
					// Verify [scaleAddr, scaleAddr+8) is in bounds of current Wasm memory.
					emitLoadMemBytes(a, X17)
					a.AddImm64(X16, l0.scaleLoadAddr, 8)
					a.CmpReg64(X16, X17)
					skips = append(skips, a.Bcond(a64.CondHI))
				}
				skips = append(skips, emitTwoPtrGuards(a, l0.dstA, l0.srcA, 0, 0, true)...)

				if l0.scaleFromLoad {
					a.Add64(X16, X16, X1)
					a.CmpReg64(l0.scaleLoadAddr, X16)
					okHi := a.Bcond(a64.CondCS)
					a.Sub64(X16, X16, X1)
					// Disjoint below dstStart iff dstStart >= 8 && scaleAddr <= dstStart - 8.
					a.CmpImm64(X16, 8)
					skips = append(skips, a.Bcond(a64.CondCC))
					a.SubImm64(X16, X16, 8)
					a.CmpReg64(l0.scaleLoadAddr, X16)
					okLo := a.Bcond(a64.CondLS)
					a.AddImm64(X16, X16, 8)
					skips = append(skips, a.Branch())

					fixHi := a.Len()
					a.PatchBranch19(okHi, fixHi)
					a.Sub64(X16, X16, X1)
					jmpLoaded := a.Branch()

					fixLo := a.Len()
					a.PatchBranch19(okLo, fixLo)
					a.AddImm64(X16, X16, 8)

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

				a.Add64(X16, linMemReg, X16)
				a.Add64(X17, linMemReg, X17)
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
		st := &e.ir.Nodes[stores[0]]
		if (st.Sub&^irMemFlagMask) == irMemF64 && (st.Sub&irMemFlagMask) == 0 {
			if dstA, okD := matchAddr(st.Arg0, st.Imm32); okD {
				valNd := &e.ir.Nodes[st.Arg1]
				if !valNd.Dead && valNd.Op == irF64Mul {
					var sumID uint16 = railIRNoVal
					var scaleBits uint64
					if e.ir.Nodes[valNd.Arg1].Op == irConstF64 {
						sumID, scaleBits = valNd.Arg0, e.ir.Nodes[valNd.Arg1].Imm64
					} else if e.ir.Nodes[valNd.Arg0].Op == irConstF64 {
						sumID, scaleBits = valNd.Arg1, e.ir.Nodes[valNd.Arg0].Imm64
					}
					if sumID != railIRNoVal {
						var tapAddrs [6]linAddr
						nTaps := 0
						var srcBase linAddr
						hasSrc := false
						okChain := true
						var matchedLoads loadSet
						addTapLoad := func(v uint16) bool {
							if nTaps >= len(tapAddrs) {
								return false
							}
							vn := &e.ir.Nodes[v]
							if vn.Dead || vn.Op != irLoad || (vn.Sub&^irMemFlagMask) != irMemF64 || (vn.Sub&irMemFlagMask) != 0 {
								return false
							}
							sa, okS := matchAddr(vn.Arg0, vn.Imm32)
							if !okS || !addLoadID(&matchedLoads, v) {
								return false
							}
							if !hasSrc {
								srcBase = linAddr{phiReg: sa.phiReg, invBase: sa.invBase}
								hasSrc = true
							} else if sa.phiReg != srcBase.phiReg || sa.invBase != srcBase.invBase {
								return false
							}
							tapAddrs[nTaps] = sa
							nTaps++
							return true
						}
						// Restrict to strictly left-associative f64.add chains (((t0+t1)+t2)+...)
						// because IEEE-754 f64.add is non-associative and NEON evaluates
						// left-to-right.
						var collect func(v uint16)
						collect = func(v uint16) {
							if !okChain || nTaps >= len(tapAddrs) {
								okChain = false
								return
							}
							vn := &e.ir.Nodes[v]
							if vn.Dead {
								okChain = false
								return
							}
							if vn.Op == irF64Add {
								collect(vn.Arg0)
								if !okChain || !addTapLoad(vn.Arg1) {
									okChain = false
								}
								return
							}
							if !addTapLoad(v) {
								okChain = false
							}
						}
						collect(sumID)
						if okChain && nTaps >= 2 && hasSrc && matchedLoads.n == totalLoads {
							refAdd := tapAddrs[0].addOff
							minRelAdd, maxRelAdd := int64(0), int64(0)
							for i := 1; i < nTaps; i++ {
								rel := int64(int32(tapAddrs[i].addOff - refAdd))
								if rel < minRelAdd {
									minRelAdd = rel
								}
								if rel > maxRelAdd {
									maxRelAdd = rel
								}
							}
							addSpan := uint64(maxRelAdd - minRelAdd)
							minAddOff := uint32(int64(refAdd) + minRelAdd)
							var tapEAOff [6]uint64
							minEAOff := uint64(uint32(tapAddrs[0].addOff-minAddOff)) + uint64(tapAddrs[0].memOff)
							maxEAOff := minEAOff
							tapEAOff[0] = minEAOff
							for i := 1; i < nTaps; i++ {
								eo := uint64(uint32(tapAddrs[i].addOff-minAddOff)) + uint64(tapAddrs[i].memOff)
								tapEAOff[i] = eo
								if eo < minEAOff {
									minEAOff = eo
								}
								if eo > maxEAOff {
									maxEAOff = eo
								}
							}
							eaSpan := maxEAOff - minEAOff
							if addSpan <= 4095 && eaSpan <= 4095 && minEAOff < (1<<24) {
								var tapRel [6]uint32
								for i := 0; i < nTaps; i++ {
									tapRel[i] = uint32(tapEAOff[i] - minEAOff)
								}
								srcBase.addOff = minAddOff
								srcBase.memOff = uint32(minEAOff)
								a := e.f.a
								e.clobberX16()
								e.clobberScratchGP()
								e.clobberScratchFP()
								e.clobberFlags()

								var skips []int
								skips = append(skips, emitRemAndVecBytes(a)...)
								skips = append(skips, emitTwoPtrGuards(a, dstA, srcBase, uint32(addSpan), uint32(eaSpan), false)...)

								e.loadImmFP(31, scaleBits, true)
								a.NeonDupLaneD(31, 31, 0)

								a.Add64(X16, linMemReg, X16)
								a.Add64(X17, linMemReg, X17)
								advanceAllStepPhis(a)

								// Pick an anchor offset (first tap that is 16B-aligned relative to minEAOff,
								// e.g. the center tap in a 5-point stencil) so neighbor taps at +/-8 use
								// single-instruction LDUR Q [X17, #+/-8] with zero Add/Sub overhead!
								anchor := uint32(0)
								bestCost := nTaps * 3
								for ci := 0; ci < nTaps; ci++ {
									cand := tapRel[ci]
									cost := 0
									for ti := 0; ti < nTaps; ti++ {
										d := int32(tapRel[ti]) - int32(cand)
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
									emitAddImm64U24(a, X17, X17, anchor)
								}
								emitTapLdrQ := func(dst Reg, rel uint32) {
									d := int32(rel) - int32(anchor)
									if (d >= -256 && d <= 255) || (d >= 0 && d%16 == 0) {
										a.LdrQ(dst, X17, d)
									} else if d > 0 {
										emitAddImm64U24(a, X17, X17, uint32(d))
										a.LdrQ(dst, X17, 0)
										emitSubImm64U24(a, X17, X17, uint32(d))
									} else {
										emitSubImm64U24(a, X17, X17, uint32(-d))
										a.LdrQ(dst, X17, 0)
										emitAddImm64U24(a, X17, X17, uint32(-d))
									}
								}

								extraV, nExtraV := findFreeCallerVRegs()
								if nExtraV >= 2 {
									v2, v3 := extraV[0], extraV[1]
									a.CmpImm32(X1, 32)
									brTail := a.Bcond(a64.CondCC)
									loop32 := a.Len()
									emitTapLdrQ(1, tapRel[0])
									emitTapLdrQ(v2, tapRel[0]+16)
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapRel[ti])
										emitTapLdrQ(v3, tapRel[ti]+16)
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
									emitTapLdrQ(1, tapRel[0])
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapRel[ti])
										a.NeonFadd(1, 1, 15, true)
									}
									a.NeonFmul(1, 1, 31, true)
									a.StrQPost(X16, 16, 1)
									a.AddImm64(X17, X17, 16)
									a.PatchBranch19(brDone, a.Len())
								} else {
									loopTop := a.Len()
									emitTapLdrQ(1, tapRel[0])
									for ti := 1; ti < nTaps; ti++ {
										emitTapLdrQ(15, tapRel[ti])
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
		st0 := &e.ir.Nodes[stores[0]]
		if (st0.Sub&^irMemFlagMask) == irMemF64 && (st0.Sub&irMemFlagMask) == 0 {
			dstA, okDst := matchAddr(st0.Arg0, st0.Imm32)
			val0 := st0.Arg1
			val1 := uint16(railIRNoVal)
			okPair := okDst
			if okPair && nStores == 2 {
				st1 := &e.ir.Nodes[stores[1]]
				if (st1.Sub&^irMemFlagMask) != irMemF64 || (st1.Sub&irMemFlagMask) != 0 {
					okPair = false
				} else {
					dstA1, okDst1 := matchAddr(st1.Arg0, st1.Imm32)
					val1 = st1.Arg1
					if !okDst1 {
						okPair = false
					} else if linAddrShiftedBy(dstA, dstA1, 8) {
						// (st0, st1) already ordered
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
							an, bn := &e.ir.Nodes[aID], &e.ir.Nodes[bID]
							if an.Dead || bn.Dead {
								return false
							}
							if aID == bID {
								// Identical node is only valid if loop-invariant or const.
								return an.Block != bid || an.Op == irConstF64
							}
							if an.Op == irConstF64 && bn.Op == irConstF64 {
								return an.Imm64 == bn.Imm64
							}
							if an.Op != bn.Op {
								return false
							}
							switch an.Op {
							case irLoad:
								if (an.Sub&^irMemFlagMask) != irMemF64 || (an.Sub&irMemFlagMask) != 0 ||
									(bn.Sub&^irMemFlagMask) != irMemF64 || (bn.Sub&irMemFlagMask) != 0 {
									return false
								}
								la, okA := matchAddr(an.Arg0, an.Imm32)
								lb, okB := matchAddr(bn.Arg0, bn.Imm32)
								return okA && okB && linAddrShiftedBy(la, lb, 8)
							case irF64Neg:
								return isShifted(an.Arg0, bn.Arg0, depth+1)
							case irF64Sub, irF64Div:
								return isShifted(an.Arg0, bn.Arg0, depth+1) && isShifted(an.Arg1, bn.Arg1, depth+1)
							case irF64Add, irF64Mul:
								if isShifted(an.Arg0, bn.Arg0, depth+1) && isShifted(an.Arg1, bn.Arg1, depth+1) {
									return true
								}
								return isShifted(an.Arg0, bn.Arg1, depth+1) && isShifted(an.Arg1, bn.Arg0, depth+1)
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
					groupIdx   int8 // for dagLoad: 0 = exact self-load on dst, 1..3 = src group
					imm64      uint64
					invReg     Reg
					loadAddOff uint32
					loadMemOff uint32
					loadOff    uint32 // relative byte offset from groups[groupIdx].minEAOff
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
					anchor    uint32
				}
				var nodes [48]dagNode
				nNodes := 0
				var groups [4]baseGroup
				groups[0] = baseGroup{phiReg: dstA.phiReg, invBase: dstA.invBase, refAddOff: dstA.addOff}
				nGroups := 1
				dagOK := true
				var matchedLoads loadSet

				findOrAddGroup := func(la linAddr) (int8, bool) {
					if la.phiReg == dstA.phiReg && la.invBase == dstA.invBase {
						if la == dstA {
							return 0, true // exact self-load
						}
						return -1, false // same base with different offset: loop-carried dependence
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
					if !dagOK || depth > 24 || nid == railIRNoVal || int(nid) >= len(e.ir.Nodes) {
						dagOK = false
						return -1
					}
					// Deduplicate by IR node ID.
					for i := 0; i < nNodes; i++ {
						if nodes[i].nid == nid {
							return int8(i)
						}
					}
					nd := &e.ir.Nodes[nid]
					if nd.Dead || nd.Typ != t2.MtF64 {
						dagOK = false
						return -1
					}
					if nd.Op == irConstF64 {
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagConst && nodes[i].imm64 == nd.Imm64 {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{kind: dagConst, nid: nid, imm64: nd.Imm64}
						nNodes++
						return int8(idx)
					}
					if nd.Block != bid {
						if nd.PhysReg == t2.RegNone {
							dagOK = false
							return -1
						}
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagInvFP && nodes[i].invReg == Reg(nd.PhysReg) {
								return int8(i)
							}
						}
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = dagNode{kind: dagInvFP, nid: nid, invReg: Reg(nd.PhysReg)}
						nNodes++
						return int8(idx)
					}
					if nd.Op == irLoad {
						if (nd.Sub&^irMemFlagMask) != irMemF64 || (nd.Sub&irMemFlagMask) != 0 {
							dagOK = false
							return -1
						}
						la, okL := matchAddr(nd.Arg0, nd.Imm32)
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
					switch nd.Op {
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
					a0 := buildDAG(nd.Arg0, depth+1)
					a1 := int8(-1)
					if k != dagNeg {
						a1 = buildDAG(nd.Arg1, depth+1)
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
						if !dagOK || depth > 24 || nid == railIRNoVal || int(nid) >= len(e.ir.Nodes) {
							return
						}
						nd := &e.ir.Nodes[nid]
						if nd.Block != bid || nd.Op.IsConst() {
							return
						}
						if nd.Op == irLoad {
							if !addLoadID(&matchedLoads, nid) {
								dagOK = false
							}
							return
						}
						markVal1Loads(nd.Arg0, depth+1)
						if nd.Op != irF64Neg {
							markVal1Loads(nd.Arg1, depth+1)
						}
					}
					markVal1Loads(val1, 0)
				}
				if dagOK && rootIdx >= 0 && nNodes >= 2 && matchedLoads.n == totalLoads {
					// Finalize signed modular addSpan and 64-bit eaSpan for every source group.
					for g := 1; g < nGroups; g++ {
						addSpan := uint64(groups[g].maxRelAdd - groups[g].minRelAdd)
						if addSpan > 16384 {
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
						if first || maxEA-minEA > 16384 || minEA >= (1<<24) {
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
						if int(nid) >= len(e.ir.Nodes) {
							return
						}
						nd := &e.ir.Nodes[nid]
						if nd.Dead {
							return
						}
						if nd.PhysReg != t2.RegNone {
							if irIsFPBank(nd.Typ) {
								usedFP |= 1 << uint(nd.PhysReg)
							} else {
								usedGP |= 1 << uint(nd.PhysReg)
							}
						}
						if int(nid) < len(e.ir.AltHomes) {
							ah := e.ir.AltHomes[nid]
							if ah.Kind == irAltHi32 {
								usedGP |= 1 << uint(ah.Reg)
							} else if ah.Kind != irAltNone {
								usedFP |= 1 << uint(ah.Reg)
							}
						}
					}
					liveGP, liveFP := e.liveRegsAtLoopEntry(bid)
					usedGP |= uint32(liveGP)
					usedFP |= uint32(liveFP)
					for i := range e.ir.Nodes {
						nd := &e.ir.Nodes[i]
						if nd.Dead || nd.Op.IsConst() {
							continue
						}
						if nd.Block == bid || nd.Pos == 0 {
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
					// Need 1 GP per extra group beyond groups[0..1].
					extraGPNeeded := 0
					if nGroups > 2 {
						extraGPNeeded = nGroups - 2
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
						for g := 2; g < nGroups; g++ {
							groups[g].ptrReg = freeGP[g-2]
						}

						a := e.f.a
						e.clobberX16()
						e.clobberScratchGP()
						e.clobberScratchFP()
						e.clobberFlags()

						var skips []int
						skips = append(skips, emitRemAndVecBytes(a)...)

						// Compute & guard all base groups against 32-bit wrap, current Wasm memory
						// length, and 64-bit disjointness vs dst.
						if nGroups == 1 {
							skips = append(skips, emitMemRangeGuard(a, dstA, 0, 0, X16, X17)...)
						} else if nGroups == 2 {
							srcBase := linAddr{
								phiReg:  groups[1].phiReg,
								invBase: groups[1].invBase,
								addOff:  groups[1].minAddOff,
								memOff:  uint32(groups[1].minEAOff),
							}
							skips = append(skips, emitTwoPtrGuards(a, dstA, srcBase, groups[1].addSpan, groups[1].eaSpan, false)...)
						} else {
							// Guard dst first using X17 as scratch, then guard every source group using X16 as scratch,
							// then recompute dstStart64 into X16 and check 64-bit disjointness vs every source group.
							skips = append(skips, emitMemRangeGuard(a, dstA, 0, 0, X16, X17)...)
							for g := 1; g < nGroups; g++ {
								gBase := linAddr{
									phiReg:  groups[g].phiReg,
									invBase: groups[g].invBase,
									addOff:  groups[g].minAddOff,
									memOff:  uint32(groups[g].minEAOff),
								}
								skips = append(skips, emitMemRangeGuard(a, gBase, groups[g].addSpan, groups[g].eaSpan, groups[g].ptrReg, X16)...)
							}
							emitComputeAddr32(a, X16, dstA)
							emitAddImm64U24(a, X16, X16, dstA.memOff)
							for g := 1; g < nGroups; g++ {
								pReg := groups[g].ptrReg
								eaSpan := groups[g].eaSpan
								// Disjointness vs dst [X16, X16+X1):
								//   X16 + X1 <= pReg   OR   pReg + X1 + eaSpan <= X16
								a.Add64(X16, X16, X1)
								a.CmpReg64(X16, pReg)
								ok1 := a.Bcond(a64.CondLS)
								a.Sub64(X16, X16, X1)

								a.Add64(pReg, pReg, X1)
								if eaSpan != 0 {
									emitAddImm64U24(a, pReg, pReg, eaSpan)
								}
								a.CmpReg64(pReg, X16)
								ok2 := a.Bcond(a64.CondLS)
								skips = append(skips, a.Branch())

								a.PatchBranch19(ok1, a.Len())
								a.Sub64(X16, X16, X1)
								jDone := a.Branch()

								a.PatchBranch19(ok2, a.Len())
								a.Sub64(pReg, pReg, X1)
								if eaSpan != 0 {
									emitSubImm64U24(a, pReg, pReg, eaSpan)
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

						// Convert validated 64-bit group offsets to host pointers, pick optimal anchor per src group, and advance Phis.
						for g := 0; g < nGroups; g++ {
							a.Add64(groups[g].ptrReg, linMemReg, groups[g].ptrReg)
						}
						advanceAllStepPhis(a)

						for g := 1; g < nGroups; g++ {
							bestAnchor := uint32(0)
							bestCost := 1 << 30
							for i := 0; i < nNodes; i++ {
								if nodes[i].kind != dagLoad || int(nodes[i].groupIdx) != g {
									continue
								}
								cand := nodes[i].loadOff
								cost := 0
								for j := 0; j < nNodes; j++ {
									if nodes[j].kind != dagLoad || int(nodes[j].groupIdx) != g {
										continue
									}
									d := int32(nodes[j].loadOff) - int32(cand)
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
								emitAddImm64U24(a, groups[g].ptrReg, groups[g].ptrReg, bestAnchor)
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
									d := int32(n.loadOff) - int32(groups[g].anchor)
									if (d >= -256 && d <= 255) || (d >= 0 && d <= 65520 && d%16 == 0) {
										a.LdrQ(vd, pReg, d)
									} else if d > 0 {
										emitAddImm64U24(a, pReg, pReg, uint32(d))
										a.LdrQ(vd, pReg, 0)
										emitSubImm64U24(a, pReg, pReg, uint32(d))
									} else {
										emitSubImm64U24(a, pReg, pReg, uint32(-d))
										a.LdrQ(vd, pReg, 0)
										emitAddImm64U24(a, pReg, pReg, uint32(-d))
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
