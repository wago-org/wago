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
	if len(b.nodes) < 6 || len(b.nodes) > 384 {
		return false
	}
	// Check all live Phis are mtI32: 1..4 byte-stepping Phis sharing step in {4, 8, 16},
	// plus at most 1 optional separate element-counter Phi with step in {1, 2, 4}.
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
	// Quick op/store check: 1..4 stores, all loads/stores i32, f32, or f64 with flag==0,
	// and only ops actually handled by tryEmitNeonArrayPreLoop.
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
			// addressing, stepping, and loop-exit condition
		case irI32LtS:
			// loop-exit condition (or select compare)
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
	if len(b.nodes) < 6 || len(b.nodes) > 384 {
		return -1
	}
	gpM, fpM := e.collectEdgeMoves(bid, bid)
	if len(gpM) != 0 || len(fpM) != 0 {
		return -1
	}

	// Collect all live stepping mtI32 Phis: 1..4 byte-stepping Phis sharing step in {4, 8, 16},
	// plus at most 1 optional separate element-counter Phi with step in {1, 2, 4}.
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
			continue // self-looping invariant phi
		}
		if pnd.typ != mtI32 || pnd.physReg == regNone || bv == railIRNoVal {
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
	var cntByteShift uint8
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

	// Match exit condition on one of the stepping Phis (or cntPhi when present):
	// jNext != limit / jNext != 0 / jNext <u limit / jNext <s limit.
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
		if hasCntPhi && r == cntPhi.reg {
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

	// Collect all stores (1..8), count all live loads, and verify no calls/traps/other side effects.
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
		if memOff >= (1 << 24) {
			return linAddr{}, false
		}
		if v != railIRNoVal && int(v) < len(e.ir.nodes) && e.ir.nodes[v].op == irHostBase {
			v = e.ir.nodes[v].arg0
		}
		pr, ib, ao, ok := matchAdd(v, 0, 0)
		if !ok {
			return linAddr{}, false
		}
		return linAddr{phiReg: pr, invBase: ib, addOff: ao, memOff: memOff}, true
	}
	memFlagsOK := func(sub uint8) bool {
		fl := sub & irMemFlagMask
		return fl == 0 || fl == irMemHostBaseFlag
	}

	emitRemAndVecBytes := func(a *a64.Asm) (skips []int) {
		if condIsLtS {
			if hasLimitConst {
				a.MovImm32(X1, int32(limitConst))
				a.CmpReg32(jReg, X1)
				skips = append(skips, a.Bcond(a64.CondGE))
				a.Sub32(X1, X1, jReg)
			} else {
				a.CmpReg32(jReg, limitReg)
				skips = append(skips, a.Bcond(a64.CondGE))
				a.Sub32(X1, limitReg, jReg)
			}
		} else if condIsLtU {
			// Bottom-tested jNext = (j + stepOfJ) <u limit:
			// Compute jNext = j + stepOfJ (32-bit wrap), skip if jNext >=u limit,
			// else diff = limit - jNext (>= 1, guaranteed no 32-bit wrap up to limit).
			stepOfJ := step
			if hasCntPhi {
				stepOfJ = cntStep
			}
			a.AddImm32(X17, jReg, stepOfJ)
			if hasLimitConst {
				if limitConst == 0 {
					a.Subs32(X1, a64.XZR, X17)
				} else {
					a.MovImm32(X1, int32(limitConst))
					a.Subs32(X1, X1, X17)
				}
			} else {
				a.Subs32(X1, limitReg, X17)
			}
			// Skip if limit <=u jNext (i.e. jNext >=u limit -> only 1 scalar iter).
			skips = append(skips, a.Bcond(a64.CondLS))
			if hasCntPhi {
				// X1 holds diff = limit - jNext >= 1; nIter = diff / cntStep leaves >= 1 scalar tail iter.
				if cntStep == 4 && step == 16 {
					a.LsrImm(X1, X1, 2, true)
					skips = append(skips, a.Cbz32(X1))
					if a.TstImm32(X1, 0xF0000000) {
						skips = append(skips, a.Bcond(a64.CondNE))
					}
					a.LslImm(X1, X1, 4, true)
				} else if cntStep == 2 && step == 16 {
					a.LsrImm(X1, X1, 1, true)
					skips = append(skips, a.Cbz32(X1))
					if a.TstImm32(X1, 0xF0000000) {
						skips = append(skips, a.Bcond(a64.CondNE))
					}
					a.LslImm(X1, X1, 4, true)
				} else if cntStep == 1 && step == 8 {
					a.AndImm32(X1, X1, ^uint32(1))
					skips = append(skips, a.Cbz32(X1))
					if a.TstImm32(X1, 0xE0000000) {
						skips = append(skips, a.Bcond(a64.CondNE))
					}
					a.LslImm(X1, X1, 3, true)
				} else { // cntStep == 1 && step == 4
					a.AndImm32(X1, X1, ^uint32(3))
					skips = append(skips, a.Cbz32(X1))
					if a.TstImm32(X1, 0xC0000000) {
						skips = append(skips, a.Bcond(a64.CondNE))
					}
					a.LslImm(X1, X1, 2, true)
				}
				return skips
			}
			// Byte-stepped jNext <u limit: vecBytes = diff &^ 15 (leaves >= 1 scalar tail iter).
			a.AndImm32(X1, X1, ^uint32(15))
			skips = append(skips, a.Cbz32(X1))
			return skips
		} else {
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
		}
		if hasCntPhi {
			// X1 holds element distance diff >= 0; require >= 1 vector + >= 1 scalar tail iter.
			if !condIsLtU && !condIsLtS && cntStep > 1 {
				if a.TstImm32(X1, cntStep-1) {
					skips = append(skips, a.Bcond(a64.CondNE))
				}
			}
			if cntStep == 4 && step == 16 {
				// 1 iter = 4 f32 elems = 16 bytes; nIter = (diff - 1) >> 2; vecBytes = nIter << 4.
				a.SubsImm32(X1, X1, 1)
				skips = append(skips, a.Bcond(a64.CondCC))
				a.LsrImm(X1, X1, 2, true)
				skips = append(skips, a.Cbz32(X1))
				if a.TstImm32(X1, 0xF0000000) {
					skips = append(skips, a.Bcond(a64.CondNE))
				}
				a.LslImm(X1, X1, 4, true)
			} else if cntStep == 2 && step == 16 {
				// 1 iter = 2 elems = 16 bytes; nIter = (diff - 1) >> 1; vecBytes = nIter << 4.
				a.SubsImm32(X1, X1, 1)
				skips = append(skips, a.Bcond(a64.CondCC))
				a.LsrImm(X1, X1, 1, true)
				skips = append(skips, a.Cbz32(X1))
				if a.TstImm32(X1, 0xF0000000) {
					skips = append(skips, a.Bcond(a64.CondNE))
				}
				a.LslImm(X1, X1, 4, true)
			} else if cntStep == 1 && step == 8 {
				// 2 iters = 2 elems = 16 bytes.
				a.CmpImm32(X1, 3)
				skips = append(skips, a.Bcond(a64.CondCC))
				a.SubImm32(X1, X1, 1)
				a.AndImm32(X1, X1, ^uint32(1))
				if a.TstImm32(X1, 0xE0000000) {
					skips = append(skips, a.Bcond(a64.CondNE))
				}
				a.LslImm(X1, X1, 3, true)
			} else { // cntStep == 1 && step == 4
				// 4 iters = 4 elems = 16 bytes.
				a.CmpImm32(X1, 5)
				skips = append(skips, a.Bcond(a64.CondCC))
				a.SubImm32(X1, X1, 1)
				a.AndImm32(X1, X1, ^uint32(3))
				if a.TstImm32(X1, 0xC0000000) {
					skips = append(skips, a.Bcond(a64.CondNE))
				}
				a.LslImm(X1, X1, 2, true)
			}
			return skips
		}
		if !condIsLtU && !condIsLtS && step > 1 {
			if a.TstImm32(X1, step-1) {
				skips = append(skips, a.Bcond(a64.CondNE))
			}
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
		if hasCntPhi {
			a.LsrImm(X1, X1, cntByteShift, true)
			a.Add32(cntPhi.reg, cntPhi.reg, X1)
			a.LslImm(X1, X1, cntByteShift, true)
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
		for idx := range e.ir.intervals {
			iv := &e.ir.intervals[idx]
			if iv.start <= b.endPos && iv.end >= b.startPos {
				markFP(iv.val)
			}
		}
		for i := range e.ir.nodes {
			nd := &e.ir.nodes[i]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if nd.block == bid || nd.pos == 0 {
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
		var matchedLoads loadSet
		matchMinPlusStore := func(stID uint16) (minPlusLane, bool) {
			var res minPlusLane
			st := &e.ir.nodes[stID]
			if (st.sub&^irMemFlagMask) != irMemI32 || (st.sub&irMemFlagMask) != 0 {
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
			isDstLoad := func(vid uint16) bool {
				ln := &e.ir.nodes[vid]
				if ln.dead || ln.op != irLoad || (ln.sub&^irMemFlagMask) != irMemI32 || (ln.sub&irMemFlagMask) != 0 {
					return false
				}
				la, ok2 := matchAddr(ln.arg0, ln.imm32)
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
			addNd := &e.ir.nodes[addID]
			if addNd.dead || addNd.op != irI32Add {
				return res, false
			}
			trySrcAndScalar := func(sCand, kCand uint16) bool {
				sn := &e.ir.nodes[sCand]
				if sn.dead || sn.op != irLoad || (sn.sub&^irMemFlagMask) != irMemI32 || (sn.sub&irMemFlagMask) != 0 {
					return false
				}
				sa, okS := matchAddr(sn.arg0, sn.imm32)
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
				kn := &e.ir.nodes[kCand]
				if !kn.dead && kn.op == irLoad && (kn.sub&^irMemFlagMask) == irMemI32 && (kn.sub&irMemFlagMask) == 0 && kn.imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.arg0); okL {
						if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, kCand) {
							return false
						}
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
				if !okk || !linAddrShiftedBy(l0.dstA, lk.dstA, uint32(k*4)) ||
					!linAddrShiftedBy(l0.srcA, lk.srcA, uint32(k*4)) ||
					lk.scalarFromLoad != l0.scalarFromLoad ||
					lk.scalarReg != l0.scalarReg || lk.scalarLoadAddr != l0.scalarLoadAddr {
					allOK = false
					break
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
					jmpMainLoop := a.Branch()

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

					a.PatchBranch26(jmpMainLoop, a.Len())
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
			st := &e.ir.nodes[stID]
			if (st.sub&^irMemFlagMask) != irMemF64 || (st.sub&irMemFlagMask) != 0 {
				return res, false
			}
			da, ok := matchAddr(st.arg0, st.imm32)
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
				la, ok2 := matchAddr(ln.arg0, ln.imm32)
				return ok2 && la == res.dstA
			}
			var dstLdID, mulID uint16
			if isDstLoad(acc.arg0) {
				dstLdID, mulID = acc.arg0, acc.arg1
			} else if !res.isSub && isDstLoad(acc.arg1) {
				dstLdID, mulID = acc.arg1, acc.arg0
			} else {
				return res, false
			}
			if !addLoadID(&matchedLoads, dstLdID) {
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
				sa, okS := matchAddr(sn.arg0, sn.imm32)
				if !okS {
					return false
				}
				res.srcA = sa
				kn := &e.ir.nodes[kCand]
				if kn.dead {
					return false
				}
				if kn.block != bid && kn.physReg != regNone && irIsFPBank(kn.typ) && kn.physReg != 1 && kn.physReg != 15 && kn.physReg != 31 {
					if !addLoadID(&matchedLoads, sCand) {
						return false
					}
					res.scaleFReg = kn.physReg
					res.scaleFromLoad = false
					return true
				}
				if kn.op == irLoad && (kn.sub&^irMemFlagMask) == irMemF64 && (kn.sub&irMemFlagMask) == 0 && kn.imm32 == 0 {
					if lr, okL := isSafeInvGP(kn.arg0); okL {
						if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, kCand) {
							return false
						}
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
								if !addLoadID(&matchedLoads, sCand) || !addLoadID(&matchedLoads, lID) {
									return false
								}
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
		st := &e.ir.nodes[stores[0]]
		if (st.sub&^irMemFlagMask) == irMemF64 && (st.sub&irMemFlagMask) == 0 {
			if dstA, okD := matchAddr(st.arg0, st.imm32); okD {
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
						var tapAddrs [6]linAddr
						nTaps := 0
						var srcBase linAddr
						hasSrc := false
						okChain := true
						var matchedLoads loadSet
						var collect func(v uint16)
						collect = func(v uint16) {
							if !okChain || nTaps >= len(tapAddrs) {
								okChain = false
								return
							}
							vn := &e.ir.nodes[v]
							if vn.dead {
								okChain = false
								return
							}
							if vn.op == irF64Add {
								collect(vn.arg0)
								collect(vn.arg1)
								return
							}
							if vn.op == irLoad && (vn.sub&^irMemFlagMask) == irMemF64 && (vn.sub&irMemFlagMask) == 0 {
								sa, okS := matchAddr(vn.arg0, vn.imm32)
								if !okS || !addLoadID(&matchedLoads, v) {
									okChain = false
									return
								}
								if !hasSrc {
									srcBase = linAddr{phiReg: sa.phiReg, invBase: sa.invBase}
									hasSrc = true
								} else if sa.phiReg != srcBase.phiReg || sa.invBase != srcBase.invBase {
									okChain = false
									return
								}
								tapAddrs[nTaps] = sa
								nTaps++
								return
							}
							okChain = false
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
	// Pattern 4: General f64x2 / f32x4 Elementwise DAG (1 or 2 output streams)
	//   - f64x2: 1..2 outputs x (1x step=8 or 2x step=16)
	//   - f32x4: 1..2 outputs x (1x step=4 or 4x step=16)
	//   dst_o[j] = F_o(loads from src_g[j + off], loop-invariant floats)
	//   using pure bit-exact IEEE-754 NEON ops (FADD/FSUB/FMUL/FDIV/FNEG).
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
				// Partition stores into nOut contiguous output groups of `lanes` stores each.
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
				// For 2 outputs, require distinct (phiReg, invBase) so alias checking is clean.
				if okPair && nOut == 2 && dstA[0].phiReg == dstA[1].phiReg && dstA[0].invBase == dstA[1].invBase {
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
						// Identical node is only valid if loop-invariant or const.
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
					groupIdx   int8 // 0..nOut-1 = exact self-load on dst_o, nOut..7 = src group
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
				var nodes [64]dagNode
				nNodes := 0
				var groups [8]baseGroup
				for o := 0; o < nOut; o++ {
					groups[o] = baseGroup{phiReg: dstA[o].phiReg, invBase: dstA[o].invBase, refAddOff: dstA[o].addOff}
				}
				nGroups := nOut
				dagOK := true
				var matchedLoads loadSet

				findOrAddGroup := func(la linAddr) (int8, bool) {
					for o := 0; o < nOut; o++ {
						if la.phiReg == dstA[o].phiReg && la.invBase == dstA[o].invBase {
							if la == dstA[o] {
								return int8(o), true // exact self-load
							}
							return -1, false // same base with different offset: loop-carried dependence
						}
					}
					for g := nOut; g < nGroups; g++ {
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
					// Deduplicate by IR node ID.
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
				if dagOK && rootsOK && nNodes >= 2 && matchedLoads.n == totalLoads {
					// Finalize signed modular addSpan and 64-bit eaSpan for every source group.
					for g := nOut; g < nGroups; g++ {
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
					for o := 0; o < nOut; o++ {
						nodes[rootIdx[o]].uses++
					}

					// Collect free caller-saved V-regs and GP-regs not live at loop entry bid,
					// using liveRegsAtLoopEntry to conservatively preserve enclosing outer-loop values.
					usedGP, usedFP := e.liveRegsAtLoopEntry(bid)
					for i := range e.ir.nodes {
						nd := &e.ir.nodes[i]
						if nd.dead || nd.op.isConst() {
							continue
						}
						if (nd.block == bid && nd.op == irPhi) || nd.pos == 0 {
							if nd.physReg != regNone {
								if irIsFPBank(nd.typ) {
									usedFP |= 1 << uint(nd.physReg)
								} else {
									usedGP |= 1 << uint(nd.physReg)
								}
							}
							if i < len(e.ir.altHomes) {
								ah := e.ir.altHomes[i]
								if ah.kind == irAltHi32 {
									usedGP |= 1 << uint(ah.reg)
								} else if ah.kind != irAltNone {
									usedFP |= 1 << uint(ah.reg)
								}
							}
						}
					}
					if limitReg != regNone {
						usedGP |= 1 << uint(limitReg)
					}
					for i := 0; i < nStep; i++ {
						usedGP |= 1 << uint(stepPhis[i].reg)
					}
					if hasCntPhi {
						usedGP |= 1 << uint(cntPhi.reg)
					}

					var freeV [32]Reg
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

					// Build mask of GP regs read during guard setup (cannot be overwritten as ptrRegs).
					var guardReadGP regMask
					guardReadGP |= 1 << uint(X1)
					if limitReg != regNone {
						guardReadGP |= 1 << uint(limitReg)
					}
					for i := 0; i < nStep; i++ {
						guardReadGP |= 1 << uint(stepPhis[i].reg)
					}
					if hasCntPhi {
						guardReadGP |= 1 << uint(cntPhi.reg)
					}
					for g := 0; g < nGroups; g++ {
						if groups[g].phiReg != regNone {
							guardReadGP |= 1 << uint(groups[g].phiReg)
						}
						if groups[g].invBase != regNone {
							guardReadGP |= 1 << uint(groups[g].invBase)
						}
					}

					// Need 1 GP per extra group beyond groups[0..1].
					extraGPNeeded := 0
					if nGroups > 2 {
						extraGPNeeded = nGroups - 2
					}
					var freeGP [6]Reg
					var savedGP [6]Reg
					nFreeGP := 0
					nSavedGP := 0
					// First pass: truly dead caller-saved GP regs (zero save/restore cost).
					for _, r := range []Reg{X9, X10, X11, X12, X13, X14, X15, X0, X2, X3, X4, X5, X6, X7, X8} {
						if nFreeGP >= extraGPNeeded {
							break
						}
						if (usedGP&(1<<uint(r))) == 0 && (guardReadGP&(1<<uint(r))) == 0 {
							freeGP[nFreeGP] = r
							nFreeGP++
						}
					}
					// Second pass: live caller-saved GP regs not read by guards (save/restore on stack around pre-loop).
					for _, r := range []Reg{X9, X10, X11, X12, X13, X14, X15, X0, X2, X3, X4, X5, X6, X7, X8} {
						if nFreeGP >= extraGPNeeded {
							break
						}
						if (usedGP&(1<<uint(r))) != 0 && (guardReadGP&(1<<uint(r))) == 0 {
							freeGP[nFreeGP] = r
							savedGP[nSavedGP] = r
							nFreeGP++
							nSavedGP++
						}
					}
					if nFreeGP < extraGPNeeded {
						dagOK = false
					}

					// Dry-run V-reg allocation for the DAG.
					var nodeVReg [64]Reg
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
							e.clobberGP(groups[g].ptrReg)
						}

						a := e.f.a
						e.clobberX16()
						e.clobberScratchGP()
						e.clobberScratchFP()
						e.clobberFlags()

						var remSkips []int
						remSkips = append(remSkips, emitRemAndVecBytes(a)...)

						// Save any borrowed live caller-saved GP regs on a 16-byte aligned stack frame.
						saveFrameBytes := uint32(((nSavedGP + 1) / 2) * 16)
						if nSavedGP > 0 {
							a.SubImm64(a64.SP, a64.SP, saveFrameBytes)
							for si := 0; si < nSavedGP; si += 2 {
								if si+1 < nSavedGP {
									a.StpOffset(savedGP[si], savedGP[si+1], a64.SP, int32(si*8))
								} else {
									e.f.st64(a64.SP, int32(si*8), savedGP[si])
								}
							}
						}

						var skips []int

						emitDisjoint := func(dstReg, otherReg Reg, otherSpan uint32) {
							// Disjointness of [dstReg, dstReg+X1) vs [otherReg, otherReg+X1+otherSpan):
							//   dstReg + X1 <= otherReg   OR   otherReg + X1 + otherSpan <= dstReg
							a.Add64(dstReg, dstReg, X1)
							a.CmpReg64(dstReg, otherReg)
							ok1 := a.Bcond(a64.CondLS)
							a.Sub64(dstReg, dstReg, X1)

							a.Add64(otherReg, otherReg, X1)
							if otherSpan != 0 {
								emitAddImm64U24(a, otherReg, otherReg, otherSpan)
							}
							a.CmpReg64(otherReg, dstReg)
							ok2 := a.Bcond(a64.CondLS)
							skips = append(skips, a.Branch())

							a.PatchBranch19(ok1, a.Len())
							a.Sub64(dstReg, dstReg, X1)
							jDone := a.Branch()

							a.PatchBranch19(ok2, a.Len())
							a.Sub64(otherReg, otherReg, X1)
							if otherSpan != 0 {
								emitSubImm64U24(a, otherReg, otherReg, otherSpan)
							}
							a.PatchBranch26(jDone, a.Len())
						}

						// Compute & guard all base groups against 32-bit wrap, current Wasm memory
						// length, and 64-bit disjointness vs every output group.
						if nGroups == 1 {
							skips = append(skips, emitMemRangeGuard(a, dstA[0], 0, 0, X16, X17)...)
						} else if nGroups == 2 {
							var otherBase linAddr
							var otherAddSpan, otherEASpan uint32
							if nOut == 2 {
								otherBase = dstA[1]
							} else {
								otherBase = linAddr{
									phiReg:  groups[1].phiReg,
									invBase: groups[1].invBase,
									addOff:  groups[1].minAddOff,
									memOff:  uint32(groups[1].minEAOff),
								}
								otherAddSpan = groups[1].addSpan
								otherEASpan = groups[1].eaSpan
							}
							skips = append(skips, emitTwoPtrGuards(a, dstA[0], otherBase, otherAddSpan, otherEASpan, false)...)
						} else {
							// Guard dst0 first using X17 as scratch, then guard every other group using X16 as scratch,
							// then recompute dst0 into X16 and check 64-bit disjointness vs every other group.
							skips = append(skips, emitMemRangeGuard(a, dstA[0], 0, 0, X16, X17)...)
							for g := 1; g < nGroups; g++ {
								var gBase linAddr
								var gAddSpan, gEASpan uint32
								if g < nOut {
									gBase = dstA[g]
								} else {
									gBase = linAddr{
										phiReg:  groups[g].phiReg,
										invBase: groups[g].invBase,
										addOff:  groups[g].minAddOff,
										memOff:  uint32(groups[g].minEAOff),
									}
									gAddSpan = groups[g].addSpan
									gEASpan = groups[g].eaSpan
								}
								skips = append(skips, emitMemRangeGuard(a, gBase, gAddSpan, gEASpan, groups[g].ptrReg, X16)...)
							}
							emitComputeAddr32(a, X16, dstA[0])
							emitAddImm64U24(a, X16, X16, dstA[0].memOff)
							for g := 1; g < nGroups; g++ {
								span := uint32(0)
								if g >= nOut {
									span = groups[g].eaSpan
								}
								emitDisjoint(X16, groups[g].ptrReg, span)
							}
							if nOut == 2 {
								for g := 2; g < nGroups; g++ {
									emitDisjoint(X17, groups[g].ptrReg, groups[g].eaSpan)
								}
							}
						}

						// Splat all invariant float leaves into their pinned V-regs.
						for i := 0; i < nNodes; i++ {
							if nodes[i].kind == dagConst {
								e.loadImmFP(nodeVReg[i], nodes[i].imm64, isF64)
								if isF64 {
									a.NeonDupLaneD(nodeVReg[i], nodeVReg[i], 0)
								} else {
									a.NeonDupLaneS(nodeVReg[i], nodeVReg[i], 0)
								}
							} else if nodes[i].kind == dagInvFP {
								if isF64 {
									a.NeonDupLaneD(nodeVReg[i], nodes[i].invReg, 0)
								} else {
									a.NeonDupLaneS(nodeVReg[i], nodes[i].invReg, 0)
								}
							}
						}

						// Convert validated 64-bit group offsets to host pointers, pick optimal anchor per src group, and advance Phis.
						for g := 0; g < nGroups; g++ {
							a.Add64(groups[g].ptrReg, linMemReg, groups[g].ptrReg)
						}
						advanceAllStepPhis(a)

						for g := nOut; g < nGroups; g++ {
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

						// Emit the 128-bit f64x2/f32x4 DAG vector loop!
						loopTop := a.Len()
						for i := 0; i < nNodes; i++ {
							n := &nodes[i]
							vd := nodeVReg[i]
							switch n.kind {
							case dagLoad:
								g := int(n.groupIdx)
								pReg := groups[g].ptrReg
								if g < nOut {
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
								a.NeonFadd(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
							case dagSub:
								a.NeonFsub(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
							case dagMul:
								a.NeonFmul(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
							case dagDiv:
								a.NeonFdiv(vd, nodeVReg[n.arg0], nodeVReg[n.arg1], isF64)
							case dagNeg:
								a.NeonFneg(vd, nodeVReg[n.arg0], isF64)
							}
						}
						for o := 0; o < nOut; o++ {
							a.StrQPost(groups[o].ptrReg, 16, nodeVReg[rootIdx[o]])
						}
						for g := nOut; g < nGroups; g++ {
							a.AddImm64(groups[g].ptrReg, groups[g].ptrReg, 16)
						}
						a.SubsImm32(X1, X1, 16)
						brLoop := a.Bcond(a64.CondNE)
						a.PatchBranch19(brLoop, loopTop)

						restoreOff := a.Len()
						patchSkips(a, skips, restoreOff)
						if nSavedGP > 0 {
							for si := 0; si < nSavedGP; si += 2 {
								if si+1 < nSavedGP {
									a.LdpOffset(savedGP[si], savedGP[si+1], a64.SP, int32(si*8))
								} else {
									e.f.ld64(savedGP[si], a64.SP, int32(si*8))
								}
							}
							a.AddImm64(a64.SP, a64.SP, saveFrameBytes)
						}
						scalarOff := a.Len()
						patchSkips(a, remSkips, scalarOff)
						return scalarOff
					}
				}
			}
		}

	return -1
}
