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

// tryEmitNeonPreLoop checks whether single-block self-loop bid matches a
// bit-exact 128-bit NEON vectorizable reduction or contiguous copy pattern.
// When matched, it emits a runtime-guarded NEON vector pre-loop at b.codeOff
// that processes floor((rem-1)/VL)*VL elements using only reserved scratch
// registers (X1, X16, X17, V1, V15, V31) and falls through to the returned
// scalarOff so the existing scalar loop handles the remaining 1..VL tail
// iterations with 100% exact Wasm semantics. Returns -1 when not applicable.
func (e *irEmitter) tryEmitNeonPreLoop(bid uint16) int {
	if !e.f.guardMode || e.ir.hasV128 {
		return -1
	}
	if off := e.tryEmitNeonMultiWordCopyPreLoop(bid); off >= 0 {
		return off
	}
	if off := e.tryEmitNeonIndexedCopyPreLoop(bid); off >= 0 {
		return off
	}
	if off := e.tryEmitNeonConstFillPreLoop(bid); off >= 0 {
		return off
	}
	if off := e.tryEmitNeonArrayPreLoop(bid); off >= 0 {
		return off
	}
	if off := e.tryEmitNeonMapPreLoop(bid); off >= 0 {
		return off
	}
	if off := e.tryEmitNeonReduceDAGPreLoop(bid); off >= 0 {
		return off
	}
	b := &e.ir.blocks[bid]
	if !b.isLoopHdr || b.term != irTermBranch || len(b.preds) != 2 {
		return -1
	}
	backTrue := b.succ0 == bid
	backFalse := b.succ1 == bid
	if backTrue == backFalse {
		return -1
	}
	if len(b.nodes) == 0 || len(b.nodes) > 32 {
		return -1
	}
	// Require zero register-shuffling moves on the self-backedge so NEON updates
	// to Phi physical registers match the scalar loop header identically.
	gpM, fpM := e.collectEdgeMoves(bid, bid)
	if len(gpM) != 0 || len(fpM) != 0 {
		return -1
	}

	// Collect live Phis and their self-backedge values.
	type livePhi struct {
		id      uint16
		backVal uint16
		typ     machineType
		reg     Reg
	}
	var phisBuf [6]livePhi
	phis := phisBuf[:0]
	for _, pnid := range b.phis {
		pnd := &e.ir.nodes[pnid]
		if pnd.dead {
			continue
		}
		if len(phis) >= len(phisBuf) || pnd.physReg == regNone {
			return -1
		}
		pd := &e.ir.phis[pnd.arg0]
		if pd.inCount != 2 {
			return -1
		}
		ins := e.ir.phiInputs[pd.inStart : pd.inStart+2]
		backVal := railIRNoVal
		if ins[0].pred == bid {
			backVal = ins[0].val
		} else if ins[1].pred == bid {
			backVal = ins[1].val
		}
		if backVal == railIRNoVal || int(backVal) >= len(e.ir.nodes) {
			return -1
		}
		phis = append(phis, livePhi{id: pnid, backVal: backVal, typ: pnd.typ, reg: pnd.physReg})
	}
	if len(phis) < 1 || len(phis) > 5 {
		return -1
	}
	// Verify all Phi physical registers are distinct and not scratch registers.
	for i := range phis {
		r := phis[i].reg
		if phis[i].typ.isFloat() {
			if r == 15 || r == 31 {
				return -1
			}
		} else if r == X1 || r == X16 || r == X17 {
			return -1
		}
		for j := i + 1; j < len(phis); j++ {
			if phis[i].typ.isFloat() == phis[j].typ.isFloat() && phis[i].reg == phis[j].reg {
				return -1
			}
		}
	}

	// Helper: check if val is phi + constStep (32-bit or 64-bit).
	matchStep := func(phiID, nextID uint16) (int64, bool) {
		nn := &e.ir.nodes[nextID]
		if nn.dead || nn.block != bid {
			return 0, false
		}
		switch nn.op {
		case irI32Add:
			if nn.arg0 == phiID && nn.arg1 != railIRNoVal && e.ir.nodes[nn.arg1].op == irConstI32 {
				return int64(int32(e.ir.nodes[nn.arg1].imm64)), true
			}
			if nn.arg1 == phiID && nn.arg0 != railIRNoVal && e.ir.nodes[nn.arg0].op == irConstI32 {
				return int64(int32(e.ir.nodes[nn.arg0].imm64)), true
			}
		case irI32Sub:
			if nn.arg0 == phiID && nn.arg1 != railIRNoVal && e.ir.nodes[nn.arg1].op == irConstI32 {
				return -int64(int32(e.ir.nodes[nn.arg1].imm64)), true
			}
		case irI64Add:
			if nn.arg0 == phiID && nn.arg1 != railIRNoVal && e.ir.nodes[nn.arg1].op == irConstI64 {
				return int64(e.ir.nodes[nn.arg1].imm64), true
			}
			if nn.arg1 == phiID && nn.arg0 != railIRNoVal && e.ir.nodes[nn.arg0].op == irConstI64 {
				return int64(e.ir.nodes[nn.arg0].imm64), true
			}
		}
		return 0, false
	}

	// Scan body nodes: reject calls/globals/traps/extra memory ops.
	var loadsBuf [4]uint16
	var storesBuf [2]uint16
	loads := loadsBuf[:0]
	stores := storesBuf[:0]
	for _, nid := range b.nodes {
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irParam || nd.op == irPhi {
			continue
		}
		if nd.op == irLoad {
			if len(loads) >= len(loadsBuf) {
				return -1
			}
			loads = append(loads, nid)
		} else if nd.op == irStore {
			if len(stores) >= len(storesBuf) {
				return -1
			}
			stores = append(stores, nid)
		} else if !nd.op.isPure() {
			return -1
		}
	}

	// Parse loop exit condition on one of the counter Phis.
	if b.termCond == railIRNoVal || int(b.termCond) >= len(e.ir.nodes) {
		return -1
	}
	condNd := &e.ir.nodes[b.termCond]
	if condNd.dead || condNd.block != bid {
		return -1
	}

	type loopBound struct {
		idxPhiIdx int    // index into phis[]
		step      int64  // +1, +4, +8, or -1 (countdown)
		cmpOp     irOp   // normalized continue condition: irI32LtU, irI32LtS, irI32Ne
		limNode   uint16 // loop-invariant limit node (or railIRNoVal for countdown != 0)
		isCountDn bool
	}
	var bound loopBound
	boundOK := false

	// Check countdown: cbnz(cntNext) or irI32Ne(cntNext, 0).
	if backTrue && condNd.op == irI32Sub {
		for pi, lp := range phis {
			if lp.typ == mtI32 && lp.backVal == b.termCond {
				if st, ok := matchStep(lp.id, lp.backVal); ok && st == -1 {
					bound = loopBound{idxPhiIdx: pi, step: -1, cmpOp: irI32Ne, limNode: railIRNoVal, isCountDn: true}
					boundOK = true
					break
				}
			}
		}
	}
	if !boundOK && condNd.op == irI32Eqz && backFalse {
		for pi, lp := range phis {
			if lp.typ == mtI32 && lp.backVal == condNd.arg0 {
				if st, ok := matchStep(lp.id, lp.backVal); ok && st == -1 {
					bound = loopBound{idxPhiIdx: pi, step: -1, cmpOp: irI32Ne, limNode: railIRNoVal, isCountDn: true}
					boundOK = true
					break
				}
			}
		}
	}
	if !boundOK {
		op := condNd.op
		if backFalse {
			op = invertIntCmpOp(op)
		}
		if op == irI32LtU || op == irI32LtS || op == irI32GtU || op == irI32GtS || op == irI32Ne {
			for pi, lp := range phis {
				if lp.typ != mtI32 {
					continue
				}
				st, ok := matchStep(lp.id, lp.backVal)
				if !ok {
					continue
				}
				var other uint16 = railIRNoVal
				normOp := op
				if condNd.arg0 == lp.backVal {
					other = condNd.arg1
				} else if condNd.arg1 == lp.backVal {
					other = condNd.arg0
					normOp = swapIntCmpOp(op)
				} else {
					continue
				}
				if other == railIRNoVal || int(other) >= len(e.ir.nodes) {
					continue
				}
				on := &e.ir.nodes[other]
				if on.block == bid && !on.op.isConst() {
					continue
				}
				if st == -1 && normOp == irI32Ne && on.op == irConstI32 && on.imm64 == 0 {
					bound = loopBound{idxPhiIdx: pi, step: -1, cmpOp: irI32Ne, limNode: railIRNoVal, isCountDn: true}
					boundOK = true
					break
				}
				if st > 0 && (normOp == irI32LtU || normOp == irI32LtS || normOp == irI32Ne) {
					if !on.op.isConst() && on.physReg == regNone {
						continue
					}
					if !on.op.isConst() {
						conflict := false
						for _, p2 := range phis {
							if !p2.typ.isFloat() && p2.reg == on.physReg {
								conflict = true
								break
							}
						}
						if conflict {
							continue
						}
					}
					bound = loopBound{idxPhiIdx: pi, step: st, cmpOp: normOp, limNode: other}
					boundOK = true
					break
				}
			}
		}
	}
	if !boundOK {
		return -1
	}

	// =========================================================================
	// Pattern 1 & 2: Read-only Reduction (Byte-Eq Count, Byte-Sum, i32-Sum)
	// =========================================================================
	if len(loads) == 1 && len(stores) == 0 && (len(phis) == 2 || len(phis) == 3) {
		ldID := loads[0]
		ld := &e.ir.nodes[ldID]
		flags := ld.sub & irMemFlagMask
		sub := ld.sub &^ irMemFlagMask
		if (flags != 0 && flags != irMemHostBaseFlag) || ld.imm32 != 0 {
			return -1
		}
		if sub != irMemI8U && sub != irMemI32 && sub != irMemI32U {
			return -1
		}
		elemSz := int64(irMemSizeBytes(sub))
		// Find pointer Phi feeding ld.arg0.
		ptrIdx := -1
		for pi, lp := range phis {
			if lp.id == ld.arg0 {
				ptrIdx = pi
				break
			}
		}
		if ptrIdx < 0 {
			return -1
		}
		ptrStep, okPtr := matchStep(phis[ptrIdx].id, phis[ptrIdx].backVal)
		if !okPtr || ptrStep != elemSz {
			return -1
		}
		if ptrIdx != bound.idxPhiIdx {
			// Separate counter Phi must step by +1 or -1.
			if bound.step != 1 && bound.step != -1 {
				return -1
			}
		} else {
			if bound.step != elemSz {
				return -1
			}
		}
		// Remaining Phi is the accumulator.
		accIdx := -1
		for pi := range phis {
			if pi == bound.idxPhiIdx || pi == ptrIdx {
				continue
			}
			if accIdx >= 0 {
				return -1
			}
			accIdx = pi
		}
		if accIdx < 0 || phis[accIdx].typ.isFloat() {
			return -1
		}
		accPhi := phis[accIdx]
		accNext := &e.ir.nodes[accPhi.backVal]
		if accNext.dead || accNext.block != bid {
			return -1
		}
		var termID uint16 = railIRNoVal
		if accPhi.typ == mtI32 && accNext.op == irI32Add {
			if accNext.arg0 == accPhi.id {
				termID = accNext.arg1
			} else if accNext.arg1 == accPhi.id {
				termID = accNext.arg0
			}
		} else if accPhi.typ == mtI64 && accNext.op == irI64Add {
			if accNext.arg0 == accPhi.id {
				termID = accNext.arg1
			} else if accNext.arg1 == accPhi.id {
				termID = accNext.arg0
			}
		}
		if termID == railIRNoVal || int(termID) >= len(e.ir.nodes) {
			return -1
		}
		// Unwrap optional i64.extend_i32_u for 64-bit accumulators.
		if accPhi.typ == mtI64 {
			tn := &e.ir.nodes[termID]
			if tn.op == irI64ExtendI32U && tn.arg0 != railIRNoVal {
				termID = tn.arg0
			} else {
				return -1
			}
		}

		const (
			redNone = iota
			redByteEq
			redByteSum
			redI32Sum
		)
		kind := redNone
		var targetID uint16 = railIRNoVal
		if sub == irMemI8U && termID == ldID {
			kind = redByteSum
		} else if (sub == irMemI32 || sub == irMemI32U) && termID == ldID && accPhi.typ == mtI32 {
			kind = redI32Sum
		} else if sub == irMemI8U {
			tn := &e.ir.nodes[termID]
			if tn.op == irI32Eq && tn.block == bid {
				if tn.arg0 == ldID {
					targetID = tn.arg1
				} else if tn.arg1 == ldID {
					targetID = tn.arg0
				}
				if targetID != railIRNoVal && int(targetID) < len(e.ir.nodes) {
					tnd := &e.ir.nodes[targetID]
					if tnd.op == irConstI32 && tnd.imm64 <= 255 {
						kind = redByteEq
					} else if tnd.block != bid && tnd.physReg != regNone {
						conflict := false
						for _, p2 := range phis {
							if !p2.typ.isFloat() && p2.reg == tnd.physReg {
								conflict = true
								break
							}
						}
						if !conflict {
							kind = redByteEq
						}
					}
				}
			}
		}
		if kind == redNone {
			return -1
		}

		// Emit guarded 128-bit NEON reduction pre-loop!
		a := e.f.a
		idxPhi := phis[bound.idxPhiIdx]
		ptrPhi := phis[ptrIdx]
		isHostPtr := flags == irMemHostBaseFlag
		var bailPatches [10]int
		nBail := 0
		addBail := func(br int) {
			bailPatches[nBail] = br
			nBail++
		}

		// 1. Compute remaining element count into W1 (leaving at least 1 tail iter).
		if bound.isCountDn {
			a.SubsImm32(X1, idxPhi.reg, 1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			var limReg Reg
			if e.ir.nodes[bound.limNode].op.isConst() {
				e.loadImmGP(X17, e.ir.nodes[bound.limNode].imm64, false)
				limReg = X17
			} else {
				limReg = e.ir.nodes[bound.limNode].physReg
			}
			if bound.cmpOp == irI32LtS {
				a.CmpReg32(idxPhi.reg, limReg)
				addBail(a.Bcond(a64.CondGE))
				a.Sub32(X1, limReg, idxPhi.reg)
			} else {
				a.Subs32(X1, limReg, idxPhi.reg)
				addBail(a.Bcond(a64.CondLS))
			}
			if bound.step == 4 && bound.cmpOp == irI32Ne {
				if !a.TstImm32(X1, 3) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
			}
			a.SubsImm32(X1, X1, 1)
			addBail(a.Bcond(a64.CondCC))
		}

		// Round down X1 to vector multiple and check >= 1 vector.
		if elemSz == 1 {
			a.CmpImm32(X1, 16)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(15)) {
				return -1
			}
			// X1 = kBytes (multiple of 16, >= 16).
		} else { // elemSz == 4
			if ptrIdx == bound.idxPhiIdx {
				// X1 is already byte distance - 1.
				a.CmpImm32(X1, 16)
				addBail(a.Bcond(a64.CondCC))
				if !a.AndImm32(X1, X1, ^uint32(15)) {
					return -1
				}
			} else {
				// X1 is element count - 1.
				a.CmpImm32(X1, 4)
				addBail(a.Bcond(a64.CondCC))
				if !a.AndImm32(X1, X1, ^uint32(3)) {
					return -1
				}
				// Check kElems * 4 doesn't overflow 32-bit, then convert X1 to kBytes = kElems << 2.
				if !a.TstImm32(X1, 0xC0000000) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
				a.LslImm(X1, X1, 2, true)
			}
		}

		// 2. Check target fits in 0..255 for dynamic byte-eq target (after length bailout!).
		if kind == redByteEq && !e.ir.nodes[targetID].op.isConst() {
			tReg := e.ir.nodes[targetID].physReg
			if !a.TstImm32(tReg, 0xFFFFFF00) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
		}

		// 3. Verify 32-bit Wasm pointer won't wrap across kBytes, then materialize host ptr X16.
		if !isHostPtr {
			a.Adds32(X16, ptrPhi.reg, X1)
			addBail(a.Bcond(a64.CondCS))
			a.AddExtUXTW(X16, linMemReg, ptrPhi.reg)
		} else {
			a.MovReg64(X16, ptrPhi.reg)
		}

		// 4. Advance pointer & counter Phis past the kBytes NEON prefix before shifting X1 -> vecCount.
		if !isHostPtr {
			a.Add32(ptrPhi.reg, ptrPhi.reg, X1)
		} else {
			a.AddExtUXTW(ptrPhi.reg, ptrPhi.reg, X1)
		}
		if ptrIdx != bound.idxPhiIdx {
			if elemSz == 1 {
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X1)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X1)
				}
			} else {
				a.LsrImm32(X17, X1, 2)
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X17)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X17)
				}
			}
		}
		// X1 = totalVecs = kBytes >> 4 (>= 1).
		a.LsrImm32(X1, X1, 4)

		// 5. Emit 128-bit NEON vector loop using ONLY V1, V15, V31, X1, X16, X17.
		switch kind {
		case redByteEq:
			if tnd := &e.ir.nodes[targetID]; tnd.op.isConst() {
				a.NeonMoviB(1, uint8(tnd.imm64))
			} else {
				a.NeonDupGprB(1, tnd.physReg)
			}
			outerOff := a.Len()
			a.MovImm32(X17, 255)
			a.CmpReg32(X1, X17)
			a.Csel32(X17, X1, X17, a64.CondCC)
			a.Sub32(X1, X1, X17)
			a.NeonMoviB(31, 0)
			innerOff := a.Len()
			a.LdrQ(15, X16, 0)
			a.AddImm64(X16, X16, 16)
			a.NeonCmeqB(15, 15, 1)
			a.NeonSubB(31, 31, 15)
			a.SubsImm32(X17, X17, 1)
			brIn := a.Bcond(a64.CondNE)
			a.PatchBranch19(brIn, innerOff)
			a.NeonUaddlpHfromB(31, 31)
			a.NeonAddvH(31, 31)
			a.NeonUmovH(X17, 31, 0)
			if accPhi.typ == mtI64 {
				a.Add64(accPhi.reg, accPhi.reg, X17)
			} else {
				a.Add32(accPhi.reg, accPhi.reg, X17)
			}
			a.CmpImm32(X1, 0)
			brOut := a.Bcond(a64.CondNE)
			a.PatchBranch19(brOut, outerOff)

		case redByteSum:
			outerOff := a.Len()
			a.MovImm32(X17, 128)
			a.CmpReg32(X1, X17)
			a.Csel32(X17, X1, X17, a64.CondCC)
			a.Sub32(X1, X1, X17)
			a.NeonMoviB(31, 0)
			innerOff := a.Len()
			a.LdrQ(15, X16, 0)
			a.AddImm64(X16, X16, 16)
			a.NeonUaddlpHfromB(15, 15)
			a.NeonAddH(31, 31, 15)
			a.SubsImm32(X17, X17, 1)
			brIn := a.Bcond(a64.CondNE)
			a.PatchBranch19(brIn, innerOff)
			a.NeonUaddlpSfromH(31, 31)
			a.NeonAddvS(31, 31)
			a.NeonUmovS(X17, 31, 0)
			if accPhi.typ == mtI64 {
				a.Add64(accPhi.reg, accPhi.reg, X17)
			} else {
				a.Add32(accPhi.reg, accPhi.reg, X17)
			}
			a.CmpImm32(X1, 0)
			brOut := a.Bcond(a64.CondNE)
			a.PatchBranch19(brOut, outerOff)

		case redI32Sum:
			a.NeonMoviB(31, 0)
			innerOff := a.Len()
			a.LdrQ(15, X16, 0)
			a.AddImm64(X16, X16, 16)
			a.NeonAddS(31, 31, 15)
			a.SubsImm32(X1, X1, 1)
			brIn := a.Bcond(a64.CondNE)
			a.PatchBranch19(brIn, innerOff)
			a.NeonAddvS(31, 31)
			a.NeonUmovS(X17, 31, 0)
			a.Add32(accPhi.reg, accPhi.reg, X17)
		}

		scalarOff := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchBranch19(bailPatches[i], scalarOff)
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		return scalarOff
	}

	// =========================================================================
	// Pattern 3: Contiguous 1B / 4B / 8B Array Copy (dst[i] = src[i] -> LdrQ/StrQ)
	// =========================================================================
	if len(loads) == 1 && len(stores) == 1 && (len(phis) == 2 || len(phis) == 3) {
		ldID := loads[0]
		stID := stores[0]
		ld := &e.ir.nodes[ldID]
		st := &e.ir.nodes[stID]
		ldFlags := ld.sub & irMemFlagMask
		stFlags := st.sub & irMemFlagMask
		ldSub := ld.sub &^ irMemFlagMask
		stSub := st.sub &^ irMemFlagMask
		if (ldFlags != 0 && ldFlags != irMemHostBaseFlag) || (stFlags != 0 && stFlags != irMemHostBaseFlag) {
			return -1
		}
		if ld.imm32 != 0 || st.imm32 != 0 || st.arg1 != ldID {
			return -1
		}
		elemSz := int64(irMemSizeBytes(ldSub))
		// Restrict array-copy NEON pre-loop to 4B/8B elements: 1B byte-copy loops
		// are frequently short 3..15B LZ77/string copies where the vector guard adds overhead.
		if int64(irMemSizeBytes(stSub)) != elemSz || (elemSz != 4 && elemSz != 8) {
			return -1
		}
		srcIdx, dstIdx := -1, -1
		for pi, lp := range phis {
			if lp.id == ld.arg0 {
				srcIdx = pi
			}
			if lp.id == st.arg0 {
				dstIdx = pi
			}
		}
		if srcIdx < 0 || dstIdx < 0 || srcIdx == dstIdx {
			return -1
		}
		srcStep, okS := matchStep(phis[srcIdx].id, phis[srcIdx].backVal)
		dstStep, okD := matchStep(phis[dstIdx].id, phis[dstIdx].backVal)
		if !okS || !okD || srcStep != elemSz || dstStep != elemSz {
			return -1
		}
		// Account for every Phi in phis[].
		if len(phis) == 3 {
			if bound.idxPhiIdx == srcIdx || bound.idxPhiIdx == dstIdx {
				return -1
			}
			if bound.step != 1 && bound.step != -1 {
				return -1
			}
		} else {
			if bound.idxPhiIdx != srcIdx && bound.idxPhiIdx != dstIdx {
				return -1
			}
			if bound.step != elemSz {
				return -1
			}
		}

		a := e.f.a
		idxPhi := phis[bound.idxPhiIdx]
		srcPhi := phis[srcIdx]
		dstPhi := phis[dstIdx]
		srcHost := ldFlags == irMemHostBaseFlag
		dstHost := stFlags == irMemHostBaseFlag
		var bailPatches [10]int
		nBail := 0
		addBail := func(br int) {
			bailPatches[nBail] = br
			nBail++
		}

		if bound.isCountDn {
			a.SubsImm32(X1, idxPhi.reg, 1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			var limReg Reg
			if e.ir.nodes[bound.limNode].op.isConst() {
				e.loadImmGP(X17, e.ir.nodes[bound.limNode].imm64, false)
				limReg = X17
			} else {
				limReg = e.ir.nodes[bound.limNode].physReg
			}
			if bound.cmpOp == irI32LtS {
				a.CmpReg32(idxPhi.reg, limReg)
				addBail(a.Bcond(a64.CondGE))
				a.Sub32(X1, limReg, idxPhi.reg)
			} else {
				a.Subs32(X1, limReg, idxPhi.reg)
				addBail(a.Bcond(a64.CondLS))
			}
			if bound.step > 1 && bound.cmpOp == irI32Ne {
				if !a.TstImm32(X1, uint32(bound.step-1)) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
			}
			a.SubsImm32(X1, X1, 1)
			addBail(a.Bcond(a64.CondCC))
		}

		// Convert X1 to kBytes (multiple of 16, >= 16).
		if len(phis) == 2 || elemSz == 1 {
			a.CmpImm32(X1, 16)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(15)) {
				return -1
			}
		} else if elemSz == 4 {
			a.CmpImm32(X1, 4)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(3)) {
				return -1
			}
			if !a.TstImm32(X1, 0xC0000000) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X1, X1, 2, true)
		} else { // elemSz == 8
			a.CmpImm32(X1, 2)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(1)) {
				return -1
			}
			if !a.TstImm32(X1, 0xE0000000) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X1, X1, 3, true)
		}

		// Non-wrap checks for 32-bit Wasm pointers.
		if !srcHost {
			a.Adds32(X16, srcPhi.reg, X1)
			addBail(a.Bcond(a64.CondCS))
			a.AddExtUXTW(X16, linMemReg, srcPhi.reg)
		} else {
			a.MovReg64(X16, srcPhi.reg)
		}
		if !dstHost {
			a.Adds32(X17, dstPhi.reg, X1)
			addBail(a.Bcond(a64.CondCS))
			a.AddExtUXTW(X17, linMemReg, dstPhi.reg)
		} else {
			a.MovReg64(X17, dstPhi.reg)
		}

		// Alias safety: uint64(dst - src) >= 16 (handles dst < src and dst >= src+16!).
		a.Sub64(X17, X17, X16)
		a.CmpImm64(X17, 16)
		addBail(a.Bcond(a64.CondCC))
		// Restore X17 = dstHost.
		if !dstHost {
			a.AddExtUXTW(X17, linMemReg, dstPhi.reg)
		} else {
			a.MovReg64(X17, dstPhi.reg)
		}

		// Advance Phis past kBytes.
		if !srcHost {
			a.Add32(srcPhi.reg, srcPhi.reg, X1)
		} else {
			a.AddExtUXTW(srcPhi.reg, srcPhi.reg, X1)
		}
		if !dstHost {
			a.Add32(dstPhi.reg, dstPhi.reg, X1)
		} else {
			a.AddExtUXTW(dstPhi.reg, dstPhi.reg, X1)
		}
		if len(phis) == 3 {
			switch elemSz {
			case 1:
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X1)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X1)
				}
			case 4:
				a.LsrImm32(X16, X1, 2)
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X16)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X16)
				}
				// Restore X16 = srcHost - kBytes -> wait, recompute srcHost before advancing!
			case 8:
				a.LsrImm32(X16, X1, 3)
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X16)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X16)
				}
			}
			if elemSz != 1 {
				// Restore X16 = old srcHost (srcPhi.reg - kBytes).
				if !srcHost {
					a.Sub32(X16, srcPhi.reg, X1)
					a.AddExtUXTW(X16, linMemReg, X16)
				} else {
					a.Sub64(X16, srcPhi.reg, X1)
				}
			}
		}

		// X1 = totalVecs = kBytes >> 4 (>= 1).
		a.LsrImm32(X1, X1, 4)
		innerOff := a.Len()
		a.LdrQ(15, X16, 0)
		a.AddImm64(X16, X16, 16)
		a.StrQ(X17, 0, 15)
		a.AddImm64(X17, X17, 16)
		a.SubsImm32(X1, X1, 1)
		brIn := a.Bcond(a64.CondNE)
		a.PatchBranch19(brIn, innerOff)

		scalarOff := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchBranch19(bailPatches[i], scalarOff)
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		return scalarOff
	}

	// =========================================================================
	// Pattern 4: Contiguous Zero/Invariant Fill (dst[i] = val -> 64B StpQ/StpQ)
	// =========================================================================
	if len(loads) == 0 && len(stores) == 1 && (len(phis) == 1 || len(phis) == 2) {
		stID := stores[0]
		st := &e.ir.nodes[stID]
		stFlags := st.sub & irMemFlagMask
		stSub := st.sub &^ irMemFlagMask
		if (stFlags != 0 && stFlags != irMemHostBaseFlag) || st.imm32 != 0 || st.arg1 == railIRNoVal {
			return -1
		}
		elemSz := int64(irMemSizeBytes(stSub))
		if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
			return -1
		}
		dstIdx := -1
		for pi, lp := range phis {
			if lp.id == st.arg0 {
				dstIdx = pi
				break
			}
		}
		if dstIdx < 0 {
			return -1
		}
		dstStep, okD := matchStep(phis[dstIdx].id, phis[dstIdx].backVal)
		if !okD || dstStep != elemSz {
			return -1
		}
		if len(phis) == 2 {
			if bound.idxPhiIdx == dstIdx || (bound.step != 1 && bound.step != -1) {
				return -1
			}
		} else {
			if bound.idxPhiIdx != dstIdx || bound.step != elemSz {
				return -1
			}
		}
		valNd := &e.ir.nodes[st.arg1]
		valIsConst := valNd.op.isConst()
		if !valIsConst && (valNd.block == bid || valNd.physReg == regNone) {
			return -1
		}
		if !valIsConst && !valNd.typ.isFloat() {
			for _, p2 := range phis {
				if !p2.typ.isFloat() && p2.reg == valNd.physReg {
					return -1
				}
			}
		}

		a := e.f.a
		idxPhi := phis[bound.idxPhiIdx]
		dstPhi := phis[dstIdx]
		dstHost := stFlags == irMemHostBaseFlag
		var bailPatches [10]int
		nBail := 0
		addBail := func(br int) {
			bailPatches[nBail] = br
			nBail++
		}

		if bound.isCountDn {
			a.SubsImm32(X1, idxPhi.reg, 1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			var limReg Reg
			if e.ir.nodes[bound.limNode].op.isConst() {
				e.loadImmGP(X17, e.ir.nodes[bound.limNode].imm64, false)
				limReg = X17
			} else {
				limReg = e.ir.nodes[bound.limNode].physReg
			}
			if bound.cmpOp == irI32LtS {
				a.CmpReg32(idxPhi.reg, limReg)
				addBail(a.Bcond(a64.CondGE))
				a.Sub32(X1, limReg, idxPhi.reg)
			} else {
				a.Subs32(X1, limReg, idxPhi.reg)
				addBail(a.Bcond(a64.CondLS))
			}
			if bound.step > 1 && bound.cmpOp == irI32Ne {
				if !a.TstImm32(X1, uint32(bound.step-1)) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
			}
			a.SubsImm32(X1, X1, 1)
			addBail(a.Bcond(a64.CondCC))
		}

		// Convert X1 to kBytes (multiple of 64, >= 64) for 64B/iter STP Q1, Q1 x2!
		if len(phis) == 1 || elemSz == 1 {
			a.CmpImm32(X1, 64)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(63)) {
				return -1
			}
		} else {
			shift := uint8(1)
			elemsPer64 := uint32(32)
			ovfMask := uint32(0x80000000)
			if elemSz == 4 {
				shift, elemsPer64, ovfMask = 2, 16, 0xC0000000
			} else if elemSz == 8 {
				shift, elemsPer64, ovfMask = 3, 8, 0xE0000000
			}
			a.CmpImm32(X1, elemsPer64)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^(elemsPer64 - 1)) {
				return -1
			}
			if !a.TstImm32(X1, ovfMask) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X1, X1, shift, true)
		}

		if !dstHost {
			a.Adds32(X16, dstPhi.reg, X1)
			addBail(a.Bcond(a64.CondCS))
			a.AddExtUXTW(X16, linMemReg, dstPhi.reg)
		} else {
			a.MovReg64(X16, dstPhi.reg)
		}

		// Splat fill value into V1.
		if valIsConst && valNd.imm64 == 0 {
			a.NeonMoviB(1, 0)
		} else if valIsConst {
			e.loadImmGP(X17, valNd.imm64, elemSz == 8)
			switch elemSz {
			case 1:
				a.NeonDupGprB(1, X17)
			case 2:
				a.NeonDupGprH(1, X17)
			case 4:
				a.NeonDupGprS(1, X17)
			default:
				a.NeonDupGprD(1, X17)
			}
		} else if valNd.typ.isFloat() {
			if elemSz == 8 {
				a.NeonDupLaneD(1, valNd.physReg, 0)
			} else {
				a.NeonDupLaneS(1, valNd.physReg, 0)
			}
		} else {
			switch elemSz {
			case 1:
				a.NeonDupGprB(1, valNd.physReg)
			case 2:
				a.NeonDupGprH(1, valNd.physReg)
			case 4:
				a.NeonDupGprS(1, valNd.physReg)
			default:
				a.NeonDupGprD(1, valNd.physReg)
			}
		}

		// Advance Phis past kBytes.
		if !dstHost {
			a.Add32(dstPhi.reg, dstPhi.reg, X1)
		} else {
			a.AddExtUXTW(dstPhi.reg, dstPhi.reg, X1)
		}
		if len(phis) == 2 {
			if elemSz == 1 {
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X1)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X1)
				}
			} else {
				sh := uint8(1)
				if elemSz == 4 {
					sh = 2
				} else if elemSz == 8 {
					sh = 3
				}
				a.LsrImm32(X17, X1, sh)
				if bound.isCountDn {
					a.Sub32(idxPhi.reg, idxPhi.reg, X17)
				} else {
					a.Add32(idxPhi.reg, idxPhi.reg, X17)
				}
			}
		}

		a.LsrImm32(X1, X1, 6)
		innerOff := a.Len()
		a.StpQ(1, 1, X16, 0)
		a.StpQ(1, 1, X16, 32)
		a.AddImm64(X16, X16, 64)
		a.SubsImm32(X1, X1, 1)
		brIn := a.Bcond(a64.CondNE)
		a.PatchBranch19(brIn, innerOff)

		scalarOff := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchBranch19(bailPatches[i], scalarOff)
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		return scalarOff
	}

	// =========================================================================
	// Pattern 5: Contiguous f32/f64 Elementwise Scale/Map or In-Place Binary Op
	//   - dst[i] = src[i] op k   (fadd/fsub/fmul, 4xf32 or 2xf64 per iter!)
	//   - dst[i] = dst[i] op src[i] (or src[i] op dst[i])
	// =========================================================================
	if (len(loads) == 1 || len(loads) == 2) && len(stores) == 1 && (len(phis) >= 1 && len(phis) <= 3) {
		stID := stores[0]
		st := &e.ir.nodes[stID]
		stFlags := st.sub & irMemFlagMask
		stSub := st.sub &^ irMemFlagMask
		if (stFlags != 0 && stFlags != irMemHostBaseFlag) || st.imm32 != 0 || (stSub != irMemF32 && stSub != irMemF64) {
			return -1
		}
		f64 := stSub == irMemF64
		elemSz := int64(4)
		if f64 {
			elemSz = 8
		}
		opID := st.arg1
		if opID == railIRNoVal || int(opID) >= len(e.ir.nodes) {
			return -1
		}
		opNd := &e.ir.nodes[opID]
		if opNd.dead || opNd.block != bid {
			return -1
		}
		isFAdd := (!f64 && opNd.op == irF32Add) || (f64 && opNd.op == irF64Add)
		isFSub := (!f64 && opNd.op == irF32Sub) || (f64 && opNd.op == irF64Sub)
		isFMul := (!f64 && opNd.op == irF32Mul) || (f64 && opNd.op == irF64Mul)
		if !isFAdd && !isFSub && !isFMul {
			return -1
		}

		dstIdx := -1
		for pi, lp := range phis {
			if lp.id == st.arg0 {
				dstIdx = pi
				break
			}
		}
		if dstIdx < 0 {
			return -1
		}
		if dstStep, okD := matchStep(phis[dstIdx].id, phis[dstIdx].backVal); !okD || dstStep != elemSz {
			return -1
		}

		var srcIdx int = -1
		var srcHost bool
		var invFP uint16 = railIRNoVal
		invOnLHS := false
		twoLoads := len(loads) == 2

		if !twoLoads {
			ldID := loads[0]
			ld := &e.ir.nodes[ldID]
			ldFlags := ld.sub & irMemFlagMask
			if (ldFlags != 0 && ldFlags != irMemHostBaseFlag) || ld.sub&^irMemFlagMask != stSub || ld.imm32 != 0 {
				return -1
			}
			for pi, lp := range phis {
				if lp.id == ld.arg0 {
					srcIdx = pi
					break
				}
			}
			if srcIdx < 0 {
				return -1
			}
			if srcStep, okS := matchStep(phis[srcIdx].id, phis[srcIdx].backVal); !okS || srcStep != elemSz {
				return -1
			}
			srcHost = ldFlags == irMemHostBaseFlag
			if opNd.arg0 == ldID {
				invFP = opNd.arg1
			} else if opNd.arg1 == ldID {
				invFP = opNd.arg0
				invOnLHS = true
			} else {
				return -1
			}
			if invFP == railIRNoVal || int(invFP) >= len(e.ir.nodes) {
				return -1
			}
			invNd := &e.ir.nodes[invFP]
			if !invNd.op.isConst() && (invNd.block == bid || invNd.physReg == regNone) {
				return -1
			}
		} else {
			// Two loads: one must read from dstPhi (in-place) and the other from srcPhi != dstPhi!
			ld0, ld1 := &e.ir.nodes[loads[0]], &e.ir.nodes[loads[1]]
			if (ld0.sub&irMemFlagMask != 0 && ld0.sub&irMemFlagMask != irMemHostBaseFlag) ||
				(ld1.sub&irMemFlagMask != 0 && ld1.sub&irMemFlagMask != irMemHostBaseFlag) ||
				ld0.sub&^irMemFlagMask != stSub || ld1.sub&^irMemFlagMask != stSub ||
				ld0.imm32 != 0 || ld1.imm32 != 0 {
				return -1
			}
			var dstLdID, srcLdID uint16
			if ld0.arg0 == phis[dstIdx].id && ld1.arg0 != phis[dstIdx].id {
				dstLdID, srcLdID = loads[0], loads[1]
				srcHost = ld1.sub&irMemFlagMask == irMemHostBaseFlag
			} else if ld1.arg0 == phis[dstIdx].id && ld0.arg0 != phis[dstIdx].id {
				dstLdID, srcLdID = loads[1], loads[0]
				srcHost = ld0.sub&irMemFlagMask == irMemHostBaseFlag
			} else {
				return -1
			}
			srcLd := &e.ir.nodes[srcLdID]
			for pi, lp := range phis {
				if lp.id == srcLd.arg0 {
					srcIdx = pi
					break
				}
			}
			if srcIdx < 0 {
				return -1
			}
			if srcStep, okS := matchStep(phis[srcIdx].id, phis[srcIdx].backVal); !okS || srcStep != elemSz {
				return -1
			}
			if opNd.arg0 == dstLdID && opNd.arg1 == srcLdID {
				invOnLHS = false
			} else if opNd.arg0 == srcLdID && opNd.arg1 == dstLdID {
				invOnLHS = true
			} else {
				return -1
			}
		}

		// Account for every live Phi in phis[].
		distinctPtrs := 1
		if srcIdx != dstIdx {
			distinctPtrs = 2
		}
		hasSepIdx := len(phis) > distinctPtrs
		if hasSepIdx {
			if len(phis) != distinctPtrs+1 || bound.idxPhiIdx == dstIdx || bound.idxPhiIdx == srcIdx {
				return -1
			}
			if bound.step != 1 && bound.step != -1 {
				return -1
			}
		} else {
			if bound.idxPhiIdx != dstIdx && bound.idxPhiIdx != srcIdx {
				return -1
			}
			if bound.step != elemSz {
				return -1
			}
		}

		a := e.f.a
		idxPhi := phis[bound.idxPhiIdx]
		srcPhi := phis[srcIdx]
		dstPhi := phis[dstIdx]
		dstHost := stFlags == irMemHostBaseFlag
		var bailPatches [10]int
		nBail := 0
		addBail := func(br int) {
			bailPatches[nBail] = br
			nBail++
		}

		if bound.isCountDn {
			a.SubsImm32(X1, idxPhi.reg, 1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			var limReg Reg
			if e.ir.nodes[bound.limNode].op.isConst() {
				e.loadImmGP(X17, e.ir.nodes[bound.limNode].imm64, false)
				limReg = X17
			} else {
				limReg = e.ir.nodes[bound.limNode].physReg
			}
			if bound.cmpOp == irI32LtS {
				a.CmpReg32(idxPhi.reg, limReg)
				addBail(a.Bcond(a64.CondGE))
				a.Sub32(X1, limReg, idxPhi.reg)
			} else {
				a.Subs32(X1, limReg, idxPhi.reg)
				addBail(a.Bcond(a64.CondLS))
			}
			if bound.step > 1 && bound.cmpOp == irI32Ne {
				if !a.TstImm32(X1, uint32(bound.step-1)) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
			}
			a.SubsImm32(X1, X1, 1)
			addBail(a.Bcond(a64.CondCC))
		}

		if !hasSepIdx {
			a.CmpImm32(X1, 16)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(15)) {
				return -1
			}
		} else if !f64 {
			a.CmpImm32(X1, 4)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(3)) {
				return -1
			}
			if !a.TstImm32(X1, 0xC0000000) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X1, X1, 2, true)
		} else {
			a.CmpImm32(X1, 2)
			addBail(a.Bcond(a64.CondCC))
			if !a.AndImm32(X1, X1, ^uint32(1)) {
				return -1
			}
			if !a.TstImm32(X1, 0xE0000000) {
				return -1
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X1, X1, 3, true)
		}

		if !dstHost {
			a.Adds32(X17, dstPhi.reg, X1)
			addBail(a.Bcond(a64.CondCS))
			a.AddExtUXTW(X17, linMemReg, dstPhi.reg)
		} else {
			a.MovReg64(X17, dstPhi.reg)
		}
		if srcIdx != dstIdx {
			if !srcHost {
				a.Adds32(X16, srcPhi.reg, X1)
				addBail(a.Bcond(a64.CondCS))
				a.AddExtUXTW(X16, linMemReg, srcPhi.reg)
			} else {
				a.MovReg64(X16, srcPhi.reg)
			}
			// Alias safety: allow dst == src or uint64(dst - src) >= 16!
			a.Sub64(X17, X17, X16)
			skipAlias := a.Cbz64(X17)
			a.CmpImm64(X17, 16)
			addBail(a.Bcond(a64.CondCC))
			a.PatchBranch19(skipAlias, a.Len())
			if !dstHost {
				a.AddExtUXTW(X17, linMemReg, dstPhi.reg)
			} else {
				a.MovReg64(X17, dstPhi.reg)
			}
		}

		// Splat invariant FP scalar into V1 for 1-load maps.
		if !twoLoads {
			invNd := &e.ir.nodes[invFP]
			if invNd.op.isConst() {
				e.loadImmFP(1, invNd.imm64, f64)
				if f64 {
					a.NeonDupLaneD(1, 1, 0)
				} else {
					a.NeonDupLaneS(1, 1, 0)
				}
			} else if f64 {
				a.NeonDupLaneD(1, invNd.physReg, 0)
			} else {
				a.NeonDupLaneS(1, invNd.physReg, 0)
			}
		}

		// Advance Phis past kBytes.
		if !dstHost {
			a.Add32(dstPhi.reg, dstPhi.reg, X1)
		} else {
			a.AddExtUXTW(dstPhi.reg, dstPhi.reg, X1)
		}
		if srcIdx != dstIdx {
			if !srcHost {
				a.Add32(srcPhi.reg, srcPhi.reg, X1)
			} else {
				a.AddExtUXTW(srcPhi.reg, srcPhi.reg, X1)
			}
		}
		if hasSepIdx {
			sh := uint8(2)
			if f64 {
				sh = 3
			}
			// Temporarily use X16 for idx update if srcIdx == dstIdx, else save/restore X16.
			a.LsrImm32(X16, X1, sh)
			if bound.isCountDn {
				a.Sub32(idxPhi.reg, idxPhi.reg, X16)
			} else {
				a.Add32(idxPhi.reg, idxPhi.reg, X16)
			}
			if srcIdx != dstIdx {
				if !srcHost {
					a.Sub32(X16, srcPhi.reg, X1)
					a.AddExtUXTW(X16, linMemReg, X16)
				} else {
					a.Sub64(X16, srcPhi.reg, X1)
				}
			}
		}

		a.LsrImm32(X1, X1, 4)
		innerOff := a.Len()
		if !twoLoads {
			if srcIdx == dstIdx {
				a.LdrQ(15, X17, 0)
			} else {
				a.LdrQ(15, X16, 0)
				a.AddImm64(X16, X16, 16)
			}
			lhs, rhs := Reg(15), Reg(1)
			if invOnLHS {
				lhs, rhs = 1, 15
			}
			if isFAdd {
				a.NeonFadd(15, lhs, rhs, f64)
			} else if isFSub {
				a.NeonFsub(15, lhs, rhs, f64)
			} else {
				a.NeonFmul(15, lhs, rhs, f64)
			}
			a.StrQ(X17, 0, 15)
			a.AddImm64(X17, X17, 16)
		} else {
			a.LdrQ(15, X17, 0)
			a.LdrQ(31, X16, 0)
			a.AddImm64(X16, X16, 16)
			lhs, rhs := Reg(15), Reg(31)
			if invOnLHS {
				lhs, rhs = 31, 15
			}
			if isFAdd {
				a.NeonFadd(15, lhs, rhs, f64)
			} else if isFSub {
				a.NeonFsub(15, lhs, rhs, f64)
			} else {
				a.NeonFmul(15, lhs, rhs, f64)
			}
			a.StrQ(X17, 0, 15)
			a.AddImm64(X17, X17, 16)
		}
		a.SubsImm32(X1, X1, 1)
		brIn := a.Bcond(a64.CondNE)
		a.PatchBranch19(brIn, innerOff)

		scalarOff := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchBranch19(bailPatches[i], scalarOff)
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		return scalarOff
	}

	// =========================================================================
	// Pattern 6: 2-Accumulator Bit-Exact f64x2 Dot-Product / Sum Pre-Loop
	//   acc0 = acc0 +/- (a[0] * b[0])   (or acc0 +/- a[0])
	//   acc1 = acc1 +/- (a[8] * b[8])   (or acc1 +/- a[8])
	//   with ptrA += 16 (, ptrB += 16), optional separate counter (+1/+2/-1).
	//   100% IEEE-754 bit-exact: lane 0 = acc0, lane 1 = acc1, zero reassociation.
	// =========================================================================
	if len(stores) == 0 && (len(loads) == 2 || len(loads) == 4) && len(phis) >= 3 && len(phis) <= 5 {
		var accIdxs [2]int
		nAcc := 0
		for pi, lp := range phis {
			if lp.typ == mtF64 {
				if nAcc >= 2 {
					nAcc = 3
					break
				}
				accIdxs[nAcc] = pi
				nAcc++
			} else if lp.typ != mtI32 {
				nAcc = 3
				break
			}
		}
		if nAcc == 2 {
			acc0Phi := phis[accIdxs[0]]
			acc1Phi := phis[accIdxs[1]]
			n0 := &e.ir.nodes[acc0Phi.backVal]
			n1 := &e.ir.nodes[acc1Phi.backVal]
			isSub := false
			opOK := false
			var term0, term1 uint16 = railIRNoVal, railIRNoVal
			if !n0.dead && !n1.dead && n0.block == bid && n1.block == bid && n0.op == n1.op {
				switch n0.op {
				case irF64Add:
					if n0.arg0 == acc0Phi.id {
						term0 = n0.arg1
					} else if n0.arg1 == acc0Phi.id {
						term0 = n0.arg0
					}
					if n1.arg0 == acc1Phi.id {
						term1 = n1.arg1
					} else if n1.arg1 == acc1Phi.id {
						term1 = n1.arg0
					}
					opOK = term0 != railIRNoVal && term1 != railIRNoVal
				case irF64Sub:
					if n0.arg0 == acc0Phi.id && n1.arg0 == acc1Phi.id {
						term0, term1 = n0.arg1, n1.arg1
						isSub = true
						opOK = term0 != railIRNoVal && term1 != railIRNoVal
					}
				}
			}
			// Helper: match a contiguous f64.load [ptrPhi + off] (flags == 0).
			matchF64Load := func(nid uint16) (int, uint32, bool) {
				if nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
					return -1, 0, false
				}
				nd := &e.ir.nodes[nid]
				if nd.dead || nd.op != irLoad || nd.sub != irMemF64 {
					return -1, 0, false
				}
				for pi, lp := range phis {
					if lp.typ == mtI32 && lp.id == nd.arg0 {
						return pi, nd.imm32, true
					}
				}
				return -1, 0, false
			}
			// Match either simple sum (term_k = loadA_k) or dot product (term_k = loadA_k * loadB_k).
			isDot := false
			ptrAIdx, ptrBIdx := -1, -1
			var baseOffA, baseOffB uint32
			swapAcc := false
			matched := false
			if opOK && len(loads) == 2 {
				p0, o0, ok0 := matchF64Load(term0)
				p1, o1, ok1 := matchF64Load(term1)
				if ok0 && ok1 && p0 == p1 {
					if uint64(o0)+8 == uint64(o1) && o0 <= 4096 {
						ptrAIdx, baseOffA, matched = p0, o0, true
					} else if uint64(o1)+8 == uint64(o0) && o1 <= 4096 {
						ptrAIdx, baseOffA, swapAcc, matched = p0, o1, true, true
					}
				}
			} else if opOK && (len(loads) == 4 || len(loads) == 2) {
				t0, t1 := &e.ir.nodes[term0], &e.ir.nodes[term1]
				if !t0.dead && !t1.dead && t0.block == bid && t1.block == bid && t0.op == irF64Mul && t1.op == irF64Mul {
					pa0, oa0, oka0 := matchF64Load(t0.arg0)
					pb0, ob0, okb0 := matchF64Load(t0.arg1)
					pa1, oa1, oka1 := matchF64Load(t1.arg0)
					pb1, ob1, okb1 := matchF64Load(t1.arg1)
					tryPair := func(pA0 int, oA0 uint32, pB0 int, oB0 uint32, pA1 int, oA1 uint32, pB1 int, oB1 uint32) bool {
						if pA0 != pA1 || pB0 != pB1 {
							return false
						}
						if uint64(oA0)+8 == uint64(oA1) && uint64(oB0)+8 == uint64(oB1) && oA0 <= 4096 && oB0 <= 4096 {
							ptrAIdx, baseOffA, ptrBIdx, baseOffB, swapAcc, isDot, matched = pA0, oA0, pB0, oB0, false, true, true
							return true
						}
						if uint64(oA1)+8 == uint64(oA0) && uint64(oB1)+8 == uint64(oB0) && oA1 <= 4096 && oB1 <= 4096 {
							ptrAIdx, baseOffA, ptrBIdx, baseOffB, swapAcc, isDot, matched = pA0, oA1, pB0, oB1, true, true, true
							return true
						}
						return false
					}
					if oka0 && okb0 && oka1 && okb1 {
						if !tryPair(pa0, oa0, pb0, ob0, pa1, oa1, pb1, ob1) {
							tryPair(pa0, oa0, pb0, ob0, pb1, ob1, pa1, oa1)
						}
					}
				}
			}
			// Verify pointer steps == +16 and all GP Phis are accounted for.
			if matched {
				stA, okStA := matchStep(phis[ptrAIdx].id, phis[ptrAIdx].backVal)
				if !okStA || stA != 16 {
					matched = false
				}
				if matched && isDot && ptrBIdx != ptrAIdx {
					stB, okStB := matchStep(phis[ptrBIdx].id, phis[ptrBIdx].backVal)
					if !okStB || stB != 16 {
						matched = false
					}
				}
				// Verify bound step matches either a pointer Phi (+16) or a separate counter (+1, +2, -1).
				sepCnt := bound.idxPhiIdx != ptrAIdx && (!isDot || bound.idxPhiIdx != ptrBIdx)
				if matched {
					if sepCnt {
						if bound.step != 1 && bound.step != 2 && bound.step != -1 {
							matched = false
						}
					} else {
						if bound.step != 16 {
							matched = false
						}
					}
				}
				// Every Phi must be one of {acc0, acc1, ptrA, ptrB, bound.idxPhiIdx}.
				if matched {
					for pi := range phis {
						if pi != accIdxs[0] && pi != accIdxs[1] && pi != ptrAIdx && (!isDot || pi != ptrBIdx) && pi != bound.idxPhiIdx {
							matched = false
							break
						}
					}
				}
			}
			if matched {
				if swapAcc {
					acc0Phi, acc1Phi = acc1Phi, acc0Phi
				}
				a := e.f.a
				var bailPatches [12]int
				nBail := 0
				addBail := func(p int) {
					bailPatches[nBail] = p
					nBail++
				}

				idxPhi := phis[bound.idxPhiIdx]
				// 1. Compute nIter = floor((rem - 1) / step) in W1 (leaving >= 1 iter for scalar tail).
				if bound.isCountDn {
					a.SubsImm32(X1, idxPhi.reg, 1)
					addBail(a.Bcond(a64.CondLS)) // idx <= 1 -> nIter == 0
				} else {
					var limReg Reg
					if e.ir.nodes[bound.limNode].op.isConst() {
						e.loadImmGP(X17, e.ir.nodes[bound.limNode].imm64, false)
						limReg = X17
					} else {
						limReg = e.ir.nodes[bound.limNode].physReg
					}
					if bound.cmpOp == irI32LtS {
						a.CmpReg32(idxPhi.reg, limReg)
						addBail(a.Bcond(a64.CondGE))
						a.Sub32(X1, limReg, idxPhi.reg)
					} else if bound.cmpOp == irI32LtU {
						a.Subs32(X1, limReg, idxPhi.reg)
						addBail(a.Bcond(a64.CondLS))
					} else { // irI32Ne
						a.Subs32(X1, limReg, idxPhi.reg)
						addBail(a.Bcond(a64.CondEQ))
						if bound.step > 1 {
							if !a.TstImm32(X1, uint32(bound.step-1)) {
								return -1
							}
							addBail(a.Bcond(a64.CondNE))
						}
					}
					a.SubsImm32(X1, X1, 1)
					if bound.step == 1 {
						addBail(a.Bcond(a64.CondEQ))
					} else if bound.step == 2 {
						a.LsrImm(X1, X1, 1, false)
						addBail(a.Cbz32(X1))
					} else { // bound.step == 16
						a.LsrImm(X1, X1, 4, false)
						addBail(a.Cbz32(X1))
					}
				}
				// Ensure kBytes = nIter * 16 fits in 32-bit without overflow.
				if !a.TstImm32(X1, 0xF0000000) {
					return -1
				}
				addBail(a.Bcond(a64.CondNE))
				a.LslImm(X17, X1, 4, false) // W17 = kBytes

				// 2. Verify 32-bit Wasm pointer(s) + baseOff + kBytes won't wrap uint32.
				ptrAPhi := phis[ptrAIdx]
				if baseOffA == 0 {
					a.Adds32(X16, ptrAPhi.reg, X17)
					addBail(a.Bcond(a64.CondCS))
				} else {
					a.AddsImm32(X16, ptrAPhi.reg, baseOffA)
					addBail(a.Bcond(a64.CondCS))
					a.Adds32(X16, X16, X17)
					addBail(a.Bcond(a64.CondCS))
				}
				if isDot && ptrBIdx != ptrAIdx {
					ptrBPhi := phis[ptrBIdx]
					if baseOffB == 0 {
						a.Adds32(X16, ptrBPhi.reg, X17)
						addBail(a.Bcond(a64.CondCS))
					} else {
						a.AddsImm32(X16, ptrBPhi.reg, baseOffB)
						addBail(a.Bcond(a64.CondCS))
						a.Adds32(X16, X16, X17)
						addBail(a.Bcond(a64.CondCS))
					}
				}

				// 3. Past all bailouts: materialize host pointers X16 (and X17) and advance Phis.
				a.AddExtUXTW(X16, linMemReg, ptrAPhi.reg)
				if baseOffA != 0 {
					a.AddImm64(X16, X16, baseOffA)
				}
				a.Add32(ptrAPhi.reg, ptrAPhi.reg, X17)
				if isDot && ptrBIdx != ptrAIdx {
					ptrBPhi := phis[ptrBIdx]
					a.Add32(ptrBPhi.reg, ptrBPhi.reg, X17)
					a.Sub32(X17, ptrBPhi.reg, X17) // W17 = old ptrB
					a.AddExtUXTW(X17, linMemReg, X17)
					if baseOffB != 0 {
						a.AddImm64(X17, X17, baseOffB)
					}
				}
				if bound.idxPhiIdx != ptrAIdx && (!isDot || bound.idxPhiIdx != ptrBIdx) {
					if bound.isCountDn {
						a.Sub32(idxPhi.reg, idxPhi.reg, X1)
					} else if bound.step == 1 {
						a.Add32(idxPhi.reg, idxPhi.reg, X1)
					} else { // bound.step == 2
						a.Add32(idxPhi.reg, idxPhi.reg, X1)
						a.Add32(idxPhi.reg, idxPhi.reg, X1)
					}
				}

				// 4. Pack [acc0, acc1] into acc0Phi.reg, run 128-bit NEON f64x2 loop, unpack acc1.
				a.NeonInsLaneD(acc0Phi.reg, 1, acc1Phi.reg)
				innerOff := a.Len()
				a.LdrQPost(15, X16, 16)
				if isDot {
					if ptrBIdx == ptrAIdx {
						a.NeonFmul(15, 15, 15, true)
					} else {
						a.LdrQPost(31, X17, 16)
						a.NeonFmul(15, 15, 31, true)
					}
				}
				if isSub {
					a.NeonFsub(acc0Phi.reg, acc0Phi.reg, 15, true)
				} else {
					a.NeonFadd(acc0Phi.reg, acc0Phi.reg, 15, true)
				}
				a.SubsImm32(X1, X1, 1)
				brIn := a.Bcond(a64.CondNE)
				a.PatchBranch19(brIn, innerOff)

				a.NeonDupLaneD(acc1Phi.reg, acc0Phi.reg, 1)

				scalarOff := a.Len()
				for i := 0; i < nBail; i++ {
					a.PatchBranch19(bailPatches[i], scalarOff)
				}
				e.clobberX16()
				e.clobberScratchGP()
				e.clobberScratchFP()
				e.clobberFlags()
				return scalarOff
			}
		}
	}

	return -1
}

// isNeonF64x2DotLoop reports whether 1-block self-loop hdrID matches Pattern 6
// (2-accumulator bit-exact f64x2 dot-product/sum), so loop unrolling and host-ptr
// IV promotion preserve its 1-block form for tryEmitNeonPreLoop.
func (f *irFunc) isNeonF64x2DotLoop(hdrID uint16) bool {
	b := &f.blocks[hdrID]
	if !b.isLoopHdr || b.term != irTermBranch || len(b.preds) != 2 || b.termCond == railIRNoVal {
		return false
	}
	if (b.succ0 == hdrID) == (b.succ1 == hdrID) {
		return false
	}
	if len(b.nodes) < 6 || len(b.nodes) > 32 {
		return false
	}
	nAcc, nGP := 0, 0
	for _, pnid := range b.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead {
			continue
		}
		if pnd.typ == mtF64 {
			nAcc++
		} else if pnd.typ == mtI32 {
			nGP++
		} else {
			return false
		}
	}
	if nAcc != 2 || nGP < 1 || nGP > 3 {
		return false
	}
	nF64Loads := 0
	for _, nid := range b.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irParam || nd.op == irPhi {
			continue
		}
		if nd.op == irLoad {
			if nd.sub != irMemF64 {
				return false
			}
			nF64Loads++
		} else if nd.op == irStore || !nd.op.isPure() {
			return false
		}
	}
	return nF64Loads == 2 || nF64Loads == 4
}

// tryEmitNeonMultiWordCopyPreLoop recognizes two general 16B/iter (4x i32)
// contiguous copy loop idioms commonly produced by software memcpy implementations:
//
//  1. Aligned 4x32-bit copy (2-block top-tested hdr -> body -> hdr, or 1-block
//     bottom-tested self-loop): loads 4 contiguous i32 words at src+{0,4,8,12}
//     and stores them to dst+{0,4,8,12} with dst+=16, src+=16, cnt-=16.
//  2. Unaligned shift-stitching 4x32-bit copy (1-block bottom-tested self-loop):
//     carries a 32-bit word carry=mem32[src-k] (k in {1,2,3}, sh=8*k), loads
//     mem32[src+{4-k,8-k,12-k,16-k}], stitches each adjacent pair with
//     (next<<(32-sh))|(prev>>>sh), and stores to dst+{0,4,8,12} with
//     dst+=16, src+=16, cnt-=16, cntNext >= C (C >= 16+k).
//
// Both lower to a runtime-guarded 64B/16B NEON pre-loop (using LDNP/STNP for
// >= 16 KiB disjoint copies and LDPQ/STPQ otherwise) using only reserved scratch
// registers (X1, X16, X17, Q1, Q15), falling back cleanly to the scalar loop on
// OOB, wrap, overlap (< 64B), or carry-in mismatch.
func (e *irEmitter) tryEmitNeonMultiWordCopyPreLoop(hdrID uint16) int {
	hdr := &e.ir.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
		return -1
	}

	// Determine whether this is a 1-block bottom-tested self-loop or a 2-block
	// top-tested loop (hdr -> body -> hdr).
	var bodyID uint16
	isTopTested := false
	backTrue := hdr.succ0 == hdrID
	backFalse := hdr.succ1 == hdrID
	if backTrue != backFalse {
		bodyID = hdrID
	} else if !backTrue && !backFalse {
		// Check 2-block top-tested loop: one successor is body (single pred hdr, jumps to hdr).
		tryBody := func(cand uint16) bool {
			if cand == railIRNoBlock || cand == hdrID {
				return false
			}
			cb := &e.ir.blocks[cand]
			if cb.isLoopHdr || len(cb.preds) != 1 || cb.preds[0] != hdrID || cb.term != irTermJump || cb.succ0 != hdrID {
				return false
			}
			for _, pnid := range cb.phis {
				if !e.ir.nodes[pnid].dead {
					return false
				}
			}
			return true
		}
		if tryBody(hdr.succ0) {
			bodyID = hdr.succ0
			isTopTested = true
			backTrue = true
		} else if tryBody(hdr.succ1) {
			bodyID = hdr.succ1
			isTopTested = true
			backFalse = true
		} else {
			return -1
		}
		// Header must have only pure compare/const nodes (no loads/stores/calls).
		for _, nid := range hdr.nodes {
			nd := &e.ir.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irParam || nd.op == irPhi {
				continue
			}
			if !nd.op.isPure() {
				return -1
			}
		}
	} else {
		return -1
	}

	body := &e.ir.blocks[bodyID]
	if len(body.nodes) < 10 || len(body.nodes) > 40 {
		return -1
	}
	// Require zero edge shuffle moves on the backedge bodyID -> hdrID.
	gpM, fpM := e.collectEdgeMoves(bodyID, hdrID)
	if len(gpM) != 0 || len(fpM) != 0 {
		return -1
	}

	// Collect live Phis at hdr (3 for aligned copy, 4 for shift-stitching copy).
	type livePhi struct {
		id      uint16
		backVal uint16
		reg     Reg
	}
	var phisBuf [5]livePhi
	phis := phisBuf[:0]
	for _, pnid := range hdr.phis {
		pnd := &e.ir.nodes[pnid]
		if pnd.dead {
			continue
		}
		if len(phis) >= len(phisBuf) || pnd.typ != mtI32 || pnd.physReg == regNone {
			return -1
		}
		if pnd.physReg == X1 || pnd.physReg == X16 || pnd.physReg == X17 {
			return -1
		}
		pd := &e.ir.phis[pnd.arg0]
		if pd.inCount != 2 {
			return -1
		}
		ins := e.ir.phiInputs[pd.inStart : pd.inStart+2]
		backVal := railIRNoVal
		if ins[0].pred == bodyID {
			backVal = ins[0].val
		} else if ins[1].pred == bodyID {
			backVal = ins[1].val
		}
		if backVal == railIRNoVal || int(backVal) >= len(e.ir.nodes) {
			return -1
		}
		phis = append(phis, livePhi{id: pnid, backVal: backVal, reg: pnd.physReg})
	}
	if len(phis) != 3 && len(phis) != 4 {
		return -1
	}
	for i := range phis {
		for j := i + 1; j < len(phis); j++ {
			if phis[i].reg == phis[j].reg {
				return -1
			}
		}
	}

	matchI32Step := func(phiID, nextID uint16) (int32, bool) {
		nn := &e.ir.nodes[nextID]
		if nn.dead || nn.block != bodyID {
			return 0, false
		}
		if nn.op == irI32Add {
			if nn.arg0 == phiID && nn.arg1 != railIRNoVal && e.ir.nodes[nn.arg1].op == irConstI32 {
				return int32(e.ir.nodes[nn.arg1].imm64), true
			}
			if nn.arg1 == phiID && nn.arg0 != railIRNoVal && e.ir.nodes[nn.arg0].op == irConstI32 {
				return int32(e.ir.nodes[nn.arg0].imm64), true
			}
		} else if nn.op == irI32Sub {
			if nn.arg0 == phiID && nn.arg1 != railIRNoVal && e.ir.nodes[nn.arg1].op == irConstI32 {
				return -int32(e.ir.nodes[nn.arg1].imm64), true
			}
		}
		return 0, false
	}

	// Scan body: require exactly 4 i32 loads and 4 i32 stores and no other side effects.
	var loadsBuf [4]uint16
	var storesBuf [4]uint16
	nLoads, nStores := 0, 0
	for _, nid := range body.nodes {
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irParam || nd.op == irPhi {
			continue
		}
		switch nd.op {
		case irLoad:
			if nLoads >= 4 || (nd.sub&^irMemFlagMask) != irMemI32 {
				return -1
			}
			flags := nd.sub & irMemFlagMask
			if flags != 0 && flags != irMemConstBaseFlag {
				return -1
			}
			loadsBuf[nLoads] = nid
			nLoads++
		case irStore:
			if nStores >= 4 || (nd.sub&^irMemFlagMask) != irMemI32 {
				return -1
			}
			flags := nd.sub & irMemFlagMask
			if flags != 0 && flags != irMemConstBaseFlag {
				return -1
			}
			storesBuf[nStores] = nid
			nStores++
		default:
			if !nd.op.isPure() {
				return -1
			}
		}
	}
	if nLoads != 4 || nStores != 4 {
		return -1
	}

	// Identify dstPhi (common store base with step +16), srcPhi (common load base with step +16),
	// and cntPhi (step -16).
	dstBase := e.ir.nodes[storesBuf[0]].arg0
	srcBase := e.ir.nodes[loadsBuf[0]].arg0
	if dstBase == srcBase {
		return -1
	}
	for i := 1; i < 4; i++ {
		if e.ir.nodes[storesBuf[i]].arg0 != dstBase || e.ir.nodes[loadsBuf[i]].arg0 != srcBase {
			return -1
		}
	}
	dstIdx, srcIdx, cntIdx, carryIdx := -1, -1, -1, -1
	for pi, lp := range phis {
		if lp.id == dstBase {
			if st, ok := matchI32Step(lp.id, lp.backVal); ok && st == 16 {
				dstIdx = pi
			}
		} else if lp.id == srcBase {
			if st, ok := matchI32Step(lp.id, lp.backVal); ok && st == 16 {
				srcIdx = pi
			}
		} else if st, ok := matchI32Step(lp.id, lp.backVal); ok && st == -16 {
			cntIdx = pi
		} else {
			carryIdx = pi
		}
	}
	if dstIdx < 0 || srcIdx < 0 || cntIdx < 0 {
		return -1
	}
	if len(phis) == 3 && carryIdx >= 0 {
		return -1
	}
	if len(phis) == 4 && (carryIdx < 0 || isTopTested) {
		return -1
	}

	// Verify loop condition on cntPhi (if top-tested) or cntPhi.backVal (if bottom-tested):
	// continue while val >= minBound (unsigned).
	condNd := &e.ir.nodes[hdr.termCond]
	if condNd.dead || condNd.block != hdrID {
		return -1
	}
	op := condNd.op
	if backFalse {
		op = invertIntCmpOp(op)
	}
	wantCntVal := phis[cntIdx].backVal
	if isTopTested {
		wantCntVal = phis[cntIdx].id
	}
	var cVal uint32
	if condNd.arg0 == wantCntVal && condNd.arg1 != railIRNoVal && e.ir.nodes[condNd.arg1].op == irConstI32 {
		cVal = uint32(e.ir.nodes[condNd.arg1].imm64)
	} else if condNd.arg1 == wantCntVal && condNd.arg0 != railIRNoVal && e.ir.nodes[condNd.arg0].op == irConstI32 {
		op = swapIntCmpOp(op)
		cVal = uint32(e.ir.nodes[condNd.arg0].imm64)
	} else {
		return -1
	}
	var minBound uint32
	switch op {
	case irI32GeU:
		minBound = cVal
	case irI32GtU:
		if cVal == 0xFFFFFFFF {
			return -1
		}
		minBound = cVal + 1
	default:
		return -1
	}

	// Verify the 4 stores cover dst+{0,4,8,12} in order.
	var stByOff [4]uint16
	for i := 0; i < 4; i++ {
		st := &e.ir.nodes[storesBuf[i]]
		if st.imm32 > 12 || (st.imm32&3) != 0 {
			return -1
		}
		slot := st.imm32 >> 2
		if stByOff[slot] != 0 {
			return -1
		}
		stByOff[slot] = storesBuf[i]
	}

	var kShift uint32
	var minKeep uint32
	var carryReg Reg
	if len(phis) == 3 {
		// Pattern 1: Aligned 4x32-bit direct copy (store[m] = load at src+4m).
		if minBound != 16 {
			return -1
		}
		for m := uint32(0); m < 4; m++ {
			st := &e.ir.nodes[stByOff[m]]
			ldID := st.arg1
			if ldID == railIRNoVal || int(ldID) >= len(e.ir.nodes) {
				return -1
			}
			ld := &e.ir.nodes[ldID]
			if ld.op != irLoad || ld.block != bodyID || ld.arg0 != srcBase || ld.imm32 != m*4 {
				return -1
			}
		}
		if isTopTested {
			minKeep = 0
		} else {
			minKeep = 16
		}
	} else {
		// Pattern 2: Unaligned shift-stitching 4x32-bit copy:
		// store[m] = (ld[m] << (32-sh)) | (prev >>> sh), sh in {8, 16, 24}, k = sh/8,
		// ld[m] at src + 4*(m+1) - k, carry.backVal == ld[3].
		matchExtr := func(v uint16) (hiWord, loWord uint16, sh uint32, ok bool) {
			if v == railIRNoVal || int(v) >= len(e.ir.nodes) {
				return 0, 0, 0, false
			}
			orNd := &e.ir.nodes[v]
			if orNd.dead || orNd.op != irI32Or || orNd.arg0 == railIRNoVal || orNd.arg1 == railIRNoVal {
				return 0, 0, 0, false
			}
			a0, a1 := &e.ir.nodes[orNd.arg0], &e.ir.nodes[orNd.arg1]
			var shlNd, shrNd *irNode
			if a0.op == irI32Shl && a1.op == irI32ShrU {
				shlNd, shrNd = a0, a1
			} else if a1.op == irI32Shl && a0.op == irI32ShrU {
				shlNd, shrNd = a1, a0
			} else {
				return 0, 0, 0, false
			}
			if shlNd.arg1 == railIRNoVal || shrNd.arg1 == railIRNoVal {
				return 0, 0, 0, false
			}
			cL, cR := &e.ir.nodes[shlNd.arg1], &e.ir.nodes[shrNd.arg1]
			if cL.op != irConstI32 || cR.op != irConstI32 {
				return 0, 0, 0, false
			}
			sL := uint32(cL.imm64) & 31
			sR := uint32(cR.imm64) & 31
			if (sR != 8 && sR != 16 && sR != 24) || sL+sR != 32 {
				return 0, 0, 0, false
			}
			return shlNd.arg0, shrNd.arg0, sR, true
		}

		prevWord := phis[carryIdx].id
		var sh uint32
		for m := uint32(0); m < 4; m++ {
			st := &e.ir.nodes[stByOff[m]]
			hiW, loW, sR, ok := matchExtr(st.arg1)
			if !ok || loW != prevWord {
				return -1
			}
			if m == 0 {
				sh = sR
				kShift = sh >> 3
			} else if sR != sh {
				return -1
			}
			if hiW == railIRNoVal || int(hiW) >= len(e.ir.nodes) {
				return -1
			}
			ld := &e.ir.nodes[hiW]
			if ld.op != irLoad || ld.block != bodyID || ld.arg0 != srcBase || ld.imm32 != 4*(m+1)-kShift {
				return -1
			}
			prevWord = hiW
		}
		if phis[carryIdx].backVal != prevWord {
			return -1
		}
		if minBound < 16+kShift || minBound > 64 {
			return -1
		}
		minKeep = minBound
		carryReg = phis[carryIdx].reg
	}

	// Emit runtime-guarded 64B/16B NEON copy pre-loop using ONLY X1, X16, X17, Q1, Q15.
	a := e.f.a
	dstReg := phis[dstIdx].reg
	srcReg := phis[srcIdx].reg
	cntReg := phis[cntIdx].reg

	var bailPatches [12]int
	nBail := 0
	addBail := func(br int) {
		bailPatches[nBail] = br
		nBail++
	}

	// 1. Compute kBytes = floor((cnt - minKeep) / 16) * 16; bail if < 16.
	if minKeep > 0 {
		a.SubsImm32(X1, cntReg, minKeep)
		addBail(a.Bcond(a64.CondCC))
	} else {
		a.MovReg32(X1, cntReg)
	}
	a.CmpImm32(X1, 16)
	addBail(a.Bcond(a64.CondCC))
	if !a.AndImm32(X1, X1, ^uint32(15)) {
		return -1
	}

	// 2. If shift-stitching, require src >= kShift (no 32-bit underflow on src - kShift).
	if kShift > 0 {
		a.CmpImm32(srcReg, kShift)
		addBail(a.Bcond(a64.CondCC))
	}

	// 3. Exact Wasm memory bounds check (guarantees zero OOB traps and zero 32-bit wrap).
	e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
	if kShift > 0 {
		a.AddImm64(X16, X1, 4) // covers carry reload [src + kBytes - kShift .. +3]
		a.Subs64(X17, X17, X16)
	} else {
		a.Subs64(X17, X17, X1)
	}
	addBail(a.Bcond(a64.CondCC))
	a.MovReg32(X16, dstReg)
	a.CmpReg64(X16, X17)
	addBail(a.Bcond(a64.CondHI))
	a.MovReg32(X16, srcReg)
	a.CmpReg64(X16, X17)
	addBail(a.Bcond(a64.CondHI))

	// 4. Runtime alias check:
	//    - If dst >= src: require dst - src >= kBytes + 4 (100% disjoint; scalar forward
	//      loop has a RAW dependence when 0 < dst - src < kBytes + 4).
	//    - If src > dst:  require src - dst >= 128 so 64B loads stay strictly ahead of stores.
	a.AddExtUXTW(X16, linMemReg, srcReg)
	a.AddExtUXTW(X17, linMemReg, dstReg)
	a.Sub64(X17, X17, X16)
	a.AddImm64(X1, X1, 4)
	a.CmpReg64(X17, X1)
	addBail(a.Bcond(a64.CondCC))
	a.SubImm64(X1, X1, 4)
	a.AddExtUXTW(X17, linMemReg, dstReg)
	a.Sub64(X17, X16, X17)
	a.CmpImm64(X17, 128)
	addBail(a.Bcond(a64.CondCC))

	// 5. Carry-in identity guard: verify carryReg == mem32[src - kShift].
	if kShift > 0 {
		a.Ldur32(X17, X16, -int32(kShift))
		a.CmpReg32(X17, carryReg)
		addBail(a.Bcond(a64.CondNE))
	}

	// All guards passed! Advance Phis by kBytes and compute host dst pointer in X17
	// (X16 already holds host old_src pointer).
	a.AddExtUXTW(X17, linMemReg, dstReg)
	a.Add32(dstReg, dstReg, X1)
	a.Add32(srcReg, srcReg, X1)
	a.Sub32(cntReg, cntReg, X1)

	// Non-temporal 64B LDNP/STNP loop when kBytes >= 256 KiB and src/dst are completely disjoint.
	a.CmpImm64LSL12(X1, 0x40000)
	useCached := a.Bcond(a64.CondCC)
	// Check |X17 - X16| >= kBytes + 4 using dstReg/srcReg (difference equals old_dst - old_src).
	// Compute unsigned 64-bit diffs without clobbering X16/X17 by testing via X16/X17 after?
	// Even simpler: dstReg - srcReg in 32-bit isn't enough if signed, so compute via X17-X16 temporarily:
	a.Sub64(X17, X17, X16)
	a.CmpReg64(X17, X1)
	useCachedOv1 := a.Bcond(a64.CondCC)
	a.Add64(X17, X17, X16) // restore X17 = host dst
	a.Sub64(X16, X16, X17)
	a.CmpReg64(X16, X1)
	useCachedOv2 := a.Bcond(a64.CondCC)
	a.Add64(X16, X16, X17) // restore X16 = host src

	a.SubImm64(X1, X1, 64)
	ntLoop := a.Len()
	a.LdnpQ(1, 15, X16, 0)
	a.StnpQ(1, 15, X17, 0)
	a.LdnpQ(1, 15, X16, 32)
	a.StnpQ(1, 15, X17, 32)
	a.AddImm64(X16, X16, 64)
	a.AddImm64(X17, X17, 64)
	a.SubsImm64(X1, X1, 64)
	a.PatchBranch19(a.Bcond(a64.CondCS), ntLoop)
	a.AddImm64(X1, X1, 64)
	doneNT := a.Branch()

	// Restore X17/X16 if we bailed from the disjoint check into cached 64B loop.
	a.PatchBranch19(useCachedOv1, a.Len())
	a.Add64(X17, X17, X16)
	brFromOv1 := a.Branch()
	a.PatchBranch19(useCachedOv2, a.Len())
	a.Add64(X16, X16, X17)
	a.PatchBranch19(useCached, a.Len())
	a.PatchBranch26(brFromOv1, a.Len())

	// Cached 64B LDPQ/STPQ loop.
	a.CmpImm64(X1, 64)
	skipC64 := a.Bcond(a64.CondCC)
	a.SubImm64(X1, X1, 64)
	cLoop := a.Len()
	a.LdpQ(1, 15, X16, 0)
	a.StpQ(1, 15, X17, 0)
	a.LdpQ(1, 15, X16, 32)
	a.StpQ(1, 15, X17, 32)
	a.AddImm64(X16, X16, 64)
	a.AddImm64(X17, X17, 64)
	a.SubsImm64(X1, X1, 64)
	a.PatchBranch19(a.Bcond(a64.CondCS), cLoop)
	a.AddImm64(X1, X1, 64)
	a.PatchBranch19(skipC64, a.Len())
	a.PatchBranch26(doneNT, a.Len())

	// Remaining 0/16/32/48 bytes.
	a.TstImm64(X1, 32)
	skip32 := a.Bcond(a64.CondEQ)
	a.LdpQ(1, 15, X16, 0)
	a.StpQ(1, 15, X17, 0)
	a.AddImm64(X16, X16, 32)
	a.AddImm64(X17, X17, 32)
	a.PatchBranch19(skip32, a.Len())

	a.TstImm64(X1, 16)
	skip16 := a.Bcond(a64.CondEQ)
	a.LdrQ(1, X16, 0)
	a.StrQ(X17, 0, 1)
	a.AddImm64(X16, X16, 16)
	a.PatchBranch19(skip16, a.Len())

	// Reload carryReg = mem32[new_src - kShift] so the final scalar iteration matches identically.
	if kShift > 0 {
		a.Ldur32(carryReg, X16, -int32(kShift))
	}

	scalarOff := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchBranch19(bailPatches[i], scalarOff)
	}
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()

	if isTopTested {
		e.scalarLoopHdr = hdrID
		e.scalarLoopBody = bodyID
		e.scalarLoopOff = scalarOff
		return -1 // caller patches bodyID's backedge via e.scalarLoopBody
	}
	return scalarOff
}
