package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// tryEmitStraightLineSAD16 recognizes a contiguous 16-byte straight-line unsigned
// byte SAD (sum of absolute differences):
//
//	acc = initAcc + sum_{k=0..15} |u8(mem[baseA + offA + k]) - u8(mem[baseB + offB + k])|
//
// in guardMode and emits a 6-8 instruction NEON UABD.16B + UADDLV.16B fast path
// (with a wraparound-safe cold scalar fallback when addresses are formed by
// 32-bit wrapping irI32Add). Tolerates up to 4 pure, independent intervening
// nodes (e.g. hoisted by scheduleTermCondEarly) by emitting them right after
// the SAD when safe.
func (e *irEmitter) tryEmitStraightLineSAD16(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || startNi+48 >= len(b.nodes) {
		return 0, false
	}
	ir := e.ir
	firstID := b.nodes[startNi]
	firstNd := &ir.nodes[firstID]
	if firstNd.op != irLoad || firstNd.sub != irMemI8U || firstNd.arg0 == railIRNoVal || e.useCount[firstID] != 1 {
		return 0, false
	}

	matchAddr := func(ldID uint16) (base uint16, off uint32, viaAdd bool, addID uint16, ok bool) {
		ld := &ir.nodes[ldID]
		if ld.dead || ld.op != irLoad || ld.sub != irMemI8U || ld.arg0 == railIRNoVal || e.useCount[ldID] != 1 {
			return 0, 0, false, railIRNoVal, false
		}
		if ld.imm32 != 0 {
			return ld.arg0, ld.imm32, false, railIRNoVal, true
		}
		an := &ir.nodes[ld.arg0]
		if an.op == irI32Add && an.block == b.id && e.useCount[ld.arg0] == 1 {
			if an.arg1 != railIRNoVal && ir.nodes[an.arg1].op == irConstI32 && an.arg0 != railIRNoVal {
				return an.arg0, uint32(ir.nodes[an.arg1].imm64), true, ld.arg0, true
			}
			if an.arg0 != railIRNoVal && ir.nodes[an.arg0].op == irConstI32 && an.arg1 != railIRNoVal {
				return an.arg1, uint32(ir.nodes[an.arg0].imm64), true, ld.arg0, true
			}
		}
		return ld.arg0, 0, false, railIRNoVal, true
	}

	nextActive := func(ni int) int {
		for ni < len(b.nodes) {
			nid := b.nodes[ni]
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				ni++
				continue
			}
			break
		}
		return ni
	}

	var deferred [4]uint16
	nDeferred := 0
	deferPure := func(nid uint16) bool {
		if nDeferred >= len(deferred) {
			return false
		}
		nd := &ir.nodes[nid]
		if !nd.op.isPure() || nd.op.isCompare() || e.fused[nid] {
			return false
		}
		deferred[nDeferred] = nid
		nDeferred++
		return true
	}

	matchAbs := func(diffID uint16, ni int) (uint16, int, bool) {
		ni = nextActive(ni)
		if ni >= len(b.nodes) {
			return 0, ni, false
		}
		sID := b.nodes[ni]
		sNd := &ir.nodes[sID]
		if sNd.op == irI32ShrS && sNd.arg0 == diffID && sNd.arg1 != railIRNoVal &&
			ir.nodes[sNd.arg1].op == irConstI32 && (ir.nodes[sNd.arg1].imm64&31) == 31 &&
			e.useCount[sID] == 2 && e.useCount[diffID] == 2 {
			ni2 := nextActive(ni + 1)
			if ni2 >= len(b.nodes) {
				return 0, ni, false
			}
			xID := b.nodes[ni2]
			xNd := &ir.nodes[xID]
			if xNd.op == irI32Xor && e.useCount[xID] == 1 &&
				((xNd.arg0 == diffID && xNd.arg1 == sID) || (xNd.arg0 == sID && xNd.arg1 == diffID)) {
				ni3 := nextActive(ni2 + 1)
				if ni3 >= len(b.nodes) {
					return 0, ni, false
				}
				aID := b.nodes[ni3]
				aNd := &ir.nodes[aID]
				if aNd.op == irI32Sub && aNd.arg0 == xID && aNd.arg1 == sID && e.useCount[aID] == 1 {
					return aID, ni3 + 1, true
				}
			}
		}
		return 0, ni, false
	}

	var baseA, baseB uint16
	var offA, offB uint32
	var usesAddA, usesAddB bool
	var initAcc uint16 = railIRNoVal
	var hasInitAcc bool
	var prevAcc uint16 = railIRNoVal
	var finalAcc uint16 = railIRNoVal

	ni := startNi
	for k := uint32(0); k < 16; k++ {
		ni = nextActive(ni)
		if ni >= len(b.nodes) {
			return 0, false
		}
		var candAdd1 uint16 = railIRNoVal
		if ir.nodes[b.nodes[ni]].op == irI32Add {
			candAdd1 = b.nodes[ni]
			ni = nextActive(ni + 1)
			if ni >= len(b.nodes) {
				return 0, false
			}
		}
		ld1ID := b.nodes[ni]
		b1, o1, via1, add1, ok1 := matchAddr(ld1ID)
		if !ok1 || (candAdd1 != railIRNoVal && add1 != candAdd1) || (candAdd1 == railIRNoVal && via1) {
			return 0, false
		}
		ni = nextActive(ni + 1)
		if ni >= len(b.nodes) {
			return 0, false
		}
		var candAdd2 uint16 = railIRNoVal
		if ir.nodes[b.nodes[ni]].op == irI32Add {
			candAdd2 = b.nodes[ni]
			ni = nextActive(ni + 1)
			if ni >= len(b.nodes) {
				return 0, false
			}
		}
		ld2ID := b.nodes[ni]
		b2, o2, via2, add2, ok2 := matchAddr(ld2ID)
		if !ok2 || (candAdd2 != railIRNoVal && add2 != candAdd2) || (candAdd2 == railIRNoVal && via2) {
			return 0, false
		}
		if k == 0 {
			if b1 == b2 && o1 == o2 {
				return 0, false
			}
			baseA, offA, usesAddA = b1, o1, via1
			baseB, offB, usesAddB = b2, o2, via2
		} else {
			if b1 == baseA && o1 == offA+k && b2 == baseB && o2 == offB+k {
				if via1 {
					usesAddA = true
				}
				if via2 {
					usesAddB = true
				}
			} else if b1 == baseB && o1 == offB+k && b2 == baseA && o2 == offA+k {
				if via1 {
					usesAddB = true
				}
				if via2 {
					usesAddA = true
				}
			} else {
				return 0, false
			}
		}

		// diff = ld1 - ld2 (or ld2 - ld1), allowing independent pure scheduled nodes in between.
		ni = nextActive(ni + 1)
		for ni < len(b.nodes) {
			cand := &ir.nodes[b.nodes[ni]]
			if cand.op == irI32Sub && ((cand.arg0 == ld1ID && cand.arg1 == ld2ID) || (cand.arg0 == ld2ID && cand.arg1 == ld1ID)) {
				break
			}
			if !deferPure(b.nodes[ni]) {
				return 0, false
			}
			ni = nextActive(ni + 1)
		}
		if ni >= len(b.nodes) {
			return 0, false
		}
		diffID := b.nodes[ni]

		absID, afterAbs, okAbs := matchAbs(diffID, ni+1)
		if !okAbs {
			return 0, false
		}
		ni = nextActive(afterAbs)
		for ni < len(b.nodes) {
			cand := &ir.nodes[b.nodes[ni]]
			if cand.op == irI32Add && (cand.arg0 == absID || cand.arg1 == absID) {
				break
			}
			if k == 0 && !deferPure(b.nodes[ni]) {
				break
			}
			if k > 0 && !deferPure(b.nodes[ni]) {
				return 0, false
			}
			ni = nextActive(ni + 1)
		}
		if ni >= len(b.nodes) {
			return 0, false
		}
		accID := b.nodes[ni]
		accNd := &ir.nodes[accID]
		if k == 0 {
			if accNd.op == irI32Add && (accNd.arg0 == absID || accNd.arg1 == absID) {
				if accNd.arg0 == absID {
					initAcc = accNd.arg1
				} else {
					initAcc = accNd.arg0
				}
				hasInitAcc = true
				prevAcc = accID
				ni++
			} else {
				hasInitAcc = false
				prevAcc = absID
			}
		} else {
			if accNd.op != irI32Add || !((accNd.arg0 == prevAcc && accNd.arg1 == absID) || (accNd.arg0 == absID && accNd.arg1 == prevAcc)) {
				return 0, false
			}
			if e.useCount[prevAcc] != 1 {
				return 0, false
			}
			prevAcc = accID
			if k == 15 {
				finalAcc = accID
			} else {
				ni++
			}
		}
	}

	if finalAcc == railIRNoVal || offA > 4080 || offB > 4080 {
		return 0, false
	}
	// Verify deferred pure nodes do not read any node defined inside startNi..ni
	// and do not have an input clobbered by writing finalAcc.
	finNd := &ir.nodes[finalAcc]
	if nDeferred > 0 {
		inSpan := func(v uint16) bool {
			if v == railIRNoVal {
				return false
			}
			for i := startNi; i <= ni; i++ {
				if b.nodes[i] == v {
					return true
				}
			}
			return false
		}
		clobberedByFin := func(v uint16) bool {
			if v == railIRNoVal || ir.nodes[v].op.isConst() {
				return false
			}
			vn := &ir.nodes[v]
			if finNd.physReg != regNone && vn.physReg == finNd.physReg && irIsFPBank(vn.typ) == irIsFPBank(finNd.typ) {
				return true
			}
			if finNd.physReg == regNone && vn.physReg == regNone && finNd.homeSlot >= 0 && vn.homeSlot == finNd.homeSlot {
				return true
			}
			return false
		}
		for i := 0; i < nDeferred; i++ {
			dn := &ir.nodes[deferred[i]]
			if inSpan(dn.arg0) || inSpan(dn.arg1) || inSpan(dn.arg2) ||
				clobberedByFin(dn.arg0) || clobberedByFin(dn.arg1) || clobberedByFin(dn.arg2) {
				return 0, false
			}
		}
	}

	needWrapCheck := usesAddA || usesAddB
	if needWrapCheck {
		if ir.nodes[baseA].physReg == regNone || ir.nodes[baseB].physReg == regNone ||
			finNd.physReg == regNone ||
			finNd.physReg == ir.nodes[baseA].physReg ||
			finNd.physReg == ir.nodes[baseB].physReg ||
			ir.isLo32Protected(finNd.physReg, finNd.pos) {
			return 0, false
		}
	}

	a := e.f.a
	e.clobberX16()
	e.clobberScratchFP()
	e.clobberFlags()

	rA := e.loadGP(baseA, X1)
	rB := e.loadGP(baseB, X17)
	d := e.destGP(finNd, X1)

	var patchA, patchB int
	if usesAddA {
		a.CmnImm32(rA, offA+16)
		patchA = a.Bcond(a64.CondCS)
	}
	if usesAddB {
		a.CmnImm32(rB, offB+16)
		patchB = a.Bcond(a64.CondCS)
	}

	// Fast path: 2x 16-byte loads + UABD.16B + UADDLV.16B + FMOV + ADD!
	if offA == 0 {
		a.LdrQIdxUXTW(1, linMemReg, rA)
	} else {
		a.AddExtUXTW(X16, linMemReg, rA)
		a.LdrQ(1, X16, int32(offA))
	}
	if offB == 0 {
		a.LdrQIdxUXTW(15, linMemReg, rB)
	} else {
		a.AddExtUXTW(X16, linMemReg, rB)
		a.LdrQ(15, X16, int32(offB))
	}
	a.NeonUabd16b(1, 1, 15)
	a.NeonUaddlv16b(1, 1)
	a.FmovToGpr(X16, 1, false)
	if hasInitAcc {
		rInit := e.loadGP(initAcc, X17)
		a.Add32(d, rInit, X16)
	} else {
		a.MovReg32(d, X16)
	}
	e.commitGP(finNd, d)

	if needWrapCheck {
		donePatch := a.Branch()
		slowOff := a.Len()
		if usesAddA {
			a.PatchBranch19(patchA, slowOff)
		}
		if usesAddB {
			a.PatchBranch19(patchB, slowOff)
		}
		e.clobberGP(X1)
		e.clobberGP(X17)
		if hasInitAcc {
			rInit := e.loadGP(initAcc, X17)
			if d != rInit {
				a.MovReg32(d, rInit)
			}
		} else {
			a.MovImm32(d, 0)
		}
		a.MovImm32(X1, 0)
		loopOff := a.Len()
		a.Add32(X16, rA, X1)
		if offA > 0 {
			a.AddImm32(X16, X16, offA)
		}
		a.LdrIdxUXTW(X16, linMemReg, X16, 1, false, false)
		a.Add32(X17, rB, X1)
		if offB > 0 {
			a.AddImm32(X17, X17, offB)
		}
		a.LdrIdxUXTW(X17, linMemReg, X17, 1, false, false)
		a.Subs32(X16, X16, X17)
		a.Csneg(X16, X16, X16, a64.CondPL, false)
		a.Add32(d, d, X16)
		a.AddImm32(X1, X1, 1)
		a.CmpImm32(X1, 16)
		backBr := a.Bcond(a64.CondCC)
		a.PatchBranch19(backBr, loopOff)
		a.PatchBranch26(donePatch, a.Len())
		e.clobberScratchGP()
	}

	for i := 0; i < nDeferred; i++ {
		e.curEmitNode = deferred[i]
		e.emitNode(deferred[i])
	}
	return ni, true
}
