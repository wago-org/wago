//go:build amd64

package amd64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

// tryEmitStraightLineSAD16 recognizes a contiguous 16-byte straight-line unsigned
// byte SAD (sum of absolute differences):
//
//	acc = initAcc + sum_{k=0..15} |u8(mem[baseA + offA + k]) - u8(mem[baseB + offB + k])|
//
// in guardMode with AVX2 and emits a 7-instruction 128-bit VEX VPSADBW fast path
// (zero AVX-SSE penalty, no VZEROUPPER needed, with a wraparound-safe cold scalar
// fallback when addresses are formed by 32-bit wrapping irI32Add). Tolerates up to
// 4 pure, independent intervening nodes (e.g. from scheduleTermCondEarly).
func (e *irEmitter) tryEmitStraightLineSAD16(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) || startNi+48 >= len(b.nodes) {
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

	if finalAcc == railIRNoVal || offA > 0x7FFF_0000 || offB > 0x7FFF_0000 {
		return 0, false
	}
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
			if finNd.physReg != regNone && vn.physReg == finNd.physReg && vn.typ.isFloat() == finNd.typ.isFloat() {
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
			finNd.physReg == ir.nodes[baseB].physReg {
			return 0, false
		}
	}

	a := e.f.a
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal

	rA := e.loadGP(baseA, RAX)
	rB := e.loadGP(baseB, RDX)
	d := e.destGP(finNd, RAX)

	var patchA, patchB int
	if usesAddA {
		a.AluRI(7, rA, -int32(offA+16), false) // CMP rA, -(offA+16)
		patchA = a.JccPlaceholder(condAE)
	}
	if usesAddB {
		a.AluRI(7, rB, -int32(offB+16), false) // CMP rB, -(offB+16)
		patchB = a.JccPlaceholder(condAE)
	}

	// Fast path: 128-bit VEX VPSADBW (zero AVX-SSE transition, no VZEROUPPER).
	a.MovRegReg32(RAX, rA)
	a.VMovdquLoadIdx(0, RBX, RAX, int32(offA))
	a.MovRegReg32(RAX, rB)
	a.VMovdquLoadIdx(1, RBX, RAX, int32(offB))
	a.VPsadbw(0, 0, 1)
	a.VPshufd(1, 0, 0x4E)
	a.VPaddq(0, 0, 1)
	a.VMovdToGpr(RAX, 0)
	if hasInitAcc {
		rInit := e.loadGP(initAcc, RDX)
		if d == rInit {
			a.AluRR(0x01, d, RAX, false)
		} else {
			a.AluRR(0x01, RAX, rInit, false)
			if d != RAX {
				a.MovRegReg32(d, RAX)
			}
		}
	} else if d != RAX {
		a.MovRegReg32(d, RAX)
	}
	e.commitGP(finNd, d)

	if needWrapCheck {
		donePatch := a.JmpPlaceholder()
		slowOff := a.Len()
		if usesAddA {
			a.PatchRel32(patchA, slowOff)
		}
		if usesAddB {
			a.PatchRel32(patchB, slowOff)
		}
		if hasInitAcc {
			rInit := e.loadGP(initAcc, RDX)
			if d != rInit {
				a.MovRegReg32(d, rInit)
			}
		} else {
			a.AluRR(0x31, d, d, false)
		}
		a.Push(RCX)
		a.AluRR(0x31, RCX, RCX, false)
		loopOff := a.Len()
		a.MovRegReg32(RAX, rA)
		a.AluRR(0x01, RAX, RCX, false)
		if offA > 0 {
			a.AluRI(0, RAX, int32(offA), false)
		}
		a.LoadIdx(RAX, RBX, RAX, 0, 1, false, false)
		a.MovRegReg32(RDX, rB)
		a.AluRR(0x01, RDX, RCX, false)
		if offB > 0 {
			a.AluRI(0, RDX, int32(offB), false)
		}
		a.LoadIdx(RDX, RBX, RDX, 0, 1, false, false)
		a.AluRR(0x29, RAX, RDX, false)
		a.MovRegReg32(RDX, RAX)
		a.Neg(RDX, false)
		a.Cmovcc(condS, RAX, RDX, false)
		a.AluRR(0x01, d, RAX, false)
		a.AluRI(0, RCX, 1, false)
		a.AluRI(7, RCX, 16, false)
		backJcc := a.JccPlaceholder(condB)
		a.PatchRel32(backJcc, loopOff)
		a.Pop(RCX)
		a.PatchRel32(donePatch, a.Len())
	}

	for i := 0; i < nDeferred; i++ {
		e.emitNode(deferred[i])
	}
	return ni, true
}
