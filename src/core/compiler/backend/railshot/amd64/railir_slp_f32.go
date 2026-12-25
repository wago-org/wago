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
)

// tryEmitStraightLineF32AXPY4 recognizes 4 consecutive straight-line f32 AXPY
// lanes in guardMode (AVX 128-bit VEX, zero VZEROUPPER overhead):
//
//	dst[k] = alpha * src[k] + beta * dst[k]   (or dst[k] +/- alpha * src[k])
//
// where src and dst each form 4 contiguous 4-byte f32 accesses (+4 or -4 stride;
// opposite directions handled via VSHUFPS 0x1B), emitting a 100% IEEE-754 bit-exact
// VMULPS + VADDPS/VSUBPS fast path with wraparound & overlap cold scalar fallback.
func (e *irEmitter) tryEmitStraightLineF32AXPY4(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX) || startNi+12 >= len(b.nodes) {
		return 0, false
	}
	ir := e.ir
	firstID := b.nodes[startNi]
	firstNd := &ir.nodes[firstID]
	if firstNd.op != irLoad && firstNd.op != irI32Add && firstNd.op != irF32Mul {
		return 0, false
	}
	if firstNd.op == irLoad && firstNd.sub != irMemF32 {
		return 0, false
	}

	var stNis [4]int
	var stIDs [4]uint16
	nSt := 0
	limit := startNi + 48
	if limit > len(b.nodes) {
		limit = len(b.nodes)
	}
	for ni := startNi; ni < limit && nSt < 4; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irStore:
			if nd.sub != irMemF32 {
				return 0, false
			}
			stNis[nSt] = ni
			stIDs[nSt] = nid
			nSt++
		case irLoad:
			if nd.sub != irMemF32 {
				return 0, false
			}
		case irI32Add, irF32Mul, irF32Add, irF32Sub:
		default:
			return 0, false
		}
	}
	if nSt < 4 {
		return 0, false
	}
	lastStNi := stNis[3]

	unwrapCopy := func(v uint16) uint16 {
		for steps := 0; steps < 4 && v != railIRNoVal && int(v) < len(ir.nodes) && ir.nodes[v].op == irCopy; steps++ {
			v = ir.nodes[v].arg0
		}
		return v
	}
	canonAddr := func(addrID uint16, imm32 uint32) (b0, b1 uint16, off uint32, viaAdd bool, addID uint16) {
		b0, b1, off, viaAdd, addID = railIRNoVal, railIRNoVal, 0, false, railIRNoVal
		if addrID == railIRNoVal || int(addrID) >= len(ir.nodes) {
			return
		}
		if imm32 != 0 {
			b0, off = addrID, imm32
			return
		}
		an := &ir.nodes[addrID]
		if an.op == irI32Add && an.block == b.id && !an.dead && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
			a0, a1 := an.arg0, an.arg1
			u0, u1 := unwrapCopy(a0), unwrapCopy(a1)
			n0, n1 := &ir.nodes[u0], &ir.nodes[u1]
			if n1.op == irConstI32 {
				b0, off, viaAdd, addID = a0, uint32(n1.imm64), true, addrID
			} else if n0.op == irConstI32 {
				b0, off, viaAdd, addID = a1, uint32(n0.imm64), true, addrID
			} else if n1.op == irI32Add && n1.arg0 != railIRNoVal && n1.arg1 != railIRNoVal {
				if ir.nodes[unwrapCopy(n1.arg1)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a0, n1.arg0, uint32(ir.nodes[unwrapCopy(n1.arg1)].imm64), true, addrID
				} else if ir.nodes[unwrapCopy(n1.arg0)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a0, n1.arg1, uint32(ir.nodes[unwrapCopy(n1.arg0)].imm64), true, addrID
				}
			} else if n0.op == irI32Add && n0.arg0 != railIRNoVal && n0.arg1 != railIRNoVal {
				if ir.nodes[unwrapCopy(n0.arg1)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a1, n0.arg0, uint32(ir.nodes[unwrapCopy(n0.arg1)].imm64), true, addrID
				} else if ir.nodes[unwrapCopy(n0.arg0)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a1, n0.arg1, uint32(ir.nodes[unwrapCopy(n0.arg0)].imm64), true, addrID
				}
			}
			if b0 != railIRNoVal && b1 == railIRNoVal {
				bn := &ir.nodes[unwrapCopy(b0)]
				if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal &&
					!ir.nodes[unwrapCopy(bn.arg0)].op.isConst() && !ir.nodes[unwrapCopy(bn.arg1)].op.isConst() {
					b0, b1 = bn.arg0, bn.arg1
				}
			}
			if b0 != railIRNoVal {
				if b1 != railIRNoVal && b0 > b1 {
					b0, b1 = b1, b0
				}
				return
			}
		}
		b0 = addrID
		return
	}

	type laneInfo struct {
		baseSrc0, baseSrc1 uint16
		baseDst0, baseDst1 uint16
		offSrc, offDst     uint32
		viaAddSrc          bool
		viaAddDst          bool
		alpha              uint16
		beta               uint16
		isSub              bool
	}
	var lanes [4]laneInfo
	laneNodes := make(map[uint16]bool, 32)
	addLN := func(id uint16) {
		if id != railIRNoVal {
			laneNodes[id] = true
		}
	}

	for k := 0; k < 4; k++ {
		stID := stIDs[k]
		st := &ir.nodes[stID]
		resID := st.arg1
		if resID == railIRNoVal || e.useCount[resID] != 1 {
			return 0, false
		}
		res := &ir.nodes[resID]
		if res.dead || res.block != b.id || (res.op != irF32Add && res.op != irF32Sub) {
			return 0, false
		}
		bDst0, bDst1, oDst, viaDst, addDstSt := canonAddr(st.arg0, st.imm32)
		if bDst0 == railIRNoVal {
			return 0, false
		}

		matchDstTerm := func(v uint16) (ldID, betaID, addID uint16, ok bool) {
			if v == railIRNoVal || e.useCount[v] != 1 {
				return 0, railIRNoVal, railIRNoVal, false
			}
			vn := &ir.nodes[v]
			if vn.dead || vn.block != b.id {
				return 0, railIRNoVal, railIRNoVal, false
			}
			if vn.op == irLoad && vn.sub == irMemF32 {
				b20, b21, o2, _, a2 := canonAddr(vn.arg0, vn.imm32)
				if b20 == bDst0 && b21 == bDst1 && o2 == oDst {
					return v, railIRNoVal, a2, true
				}
				return 0, railIRNoVal, railIRNoVal, false
			}
			if vn.op == irF32Mul && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
				tryPair := func(lCand, sCand uint16) (uint16, uint16, uint16, bool) {
					if e.useCount[lCand] != 1 {
						return 0, railIRNoVal, railIRNoVal, false
					}
					ln := &ir.nodes[lCand]
					if ln.dead || ln.block != b.id || ln.op != irLoad || ln.sub != irMemF32 {
						return 0, railIRNoVal, railIRNoVal, false
					}
					b20, b21, o2, _, a2 := canonAddr(ln.arg0, ln.imm32)
					if b20 == bDst0 && b21 == bDst1 && o2 == oDst {
						return lCand, sCand, a2, true
					}
					return 0, railIRNoVal, railIRNoVal, false
				}
				if l, s, a2, ok := tryPair(vn.arg0, vn.arg1); ok {
					return l, s, a2, true
				}
				return tryPair(vn.arg1, vn.arg0)
			}
			return 0, railIRNoVal, railIRNoVal, false
		}
		matchSrcTerm := func(v uint16) (ldID, alphaID, bSrc0, bSrc1 uint16, oSrc uint32, viaSrc bool, addID uint16, ok bool) {
			if v == railIRNoVal || e.useCount[v] != 1 {
				return 0, railIRNoVal, railIRNoVal, railIRNoVal, 0, false, railIRNoVal, false
			}
			vn := &ir.nodes[v]
			if vn.dead || vn.block != b.id || vn.op != irF32Mul || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
				return 0, railIRNoVal, railIRNoVal, railIRNoVal, 0, false, railIRNoVal, false
			}
			tryPair := func(lCand, sCand uint16) (uint16, uint16, uint16, uint16, uint32, bool, uint16, bool) {
				if e.useCount[lCand] != 1 {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, 0, false, railIRNoVal, false
				}
				ln := &ir.nodes[lCand]
				if ln.dead || ln.block != b.id || ln.op != irLoad || ln.sub != irMemF32 {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, 0, false, railIRNoVal, false
				}
				bs0, bs1, os, vs, as := canonAddr(ln.arg0, ln.imm32)
				if bs0 == railIRNoVal {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, 0, false, railIRNoVal, false
				}
				return lCand, sCand, bs0, bs1, os, vs, as, true
			}
			if l, s, bs0, bs1, os, vs, as, ok := tryPair(vn.arg0, vn.arg1); ok {
				return l, s, bs0, bs1, os, vs, as, true
			}
			return tryPair(vn.arg1, vn.arg0)
		}

		var ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, addSrc, mulSrcID, mulDstID uint16
		var oSrc uint32
		var viaSrc, matched bool
		if res.op == irF32Sub {
			if ld, bt, ad, okD := matchDstTerm(res.arg0); okD {
				if ls, al, bs0, bs1, os, vs, as, okS := matchSrcTerm(res.arg1); okS {
					ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, os, vs, as
					mulSrcID = res.arg1
					if bt != railIRNoVal {
						mulDstID = res.arg0
					}
					matched = true
				}
			}
		} else {
			if ld, bt, ad, okD := matchDstTerm(res.arg0); okD {
				if ls, al, bs0, bs1, os, vs, as, okS := matchSrcTerm(res.arg1); okS {
					ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, os, vs, as
					mulSrcID = res.arg1
					if bt != railIRNoVal {
						mulDstID = res.arg0
					}
					matched = true
				}
			}
			if !matched {
				if ld, bt, ad, okD := matchDstTerm(res.arg1); okD {
					if ls, al, bs0, bs1, os, vs, as, okS := matchSrcTerm(res.arg0); okS {
						ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, os, vs, as
						mulSrcID = res.arg0
						if bt != railIRNoVal {
							mulDstID = res.arg1
						}
						matched = true
					}
				}
			}
		}
		if !matched {
			return 0, false
		}
		if addSrc != railIRNoVal && e.useCount[addSrc] != 1 {
			return 0, false
		}
		if addDstSt != railIRNoVal {
			if addDstSt == addDstLd {
				if e.useCount[addDstSt] != 2 {
					return 0, false
				}
			} else if e.useCount[addDstSt] != 1 || (addDstLd != railIRNoVal && e.useCount[addDstLd] != 1) {
				return 0, false
			}
		}
		addLN(stID)
		addLN(resID)
		addLN(ldDst)
		addLN(ldSrc)
		addLN(mulSrcID)
		if mulDstID != 0 {
			addLN(mulDstID)
		}
		addLN(addSrc)
		addLN(addDstSt)
		addLN(addDstLd)
		lanes[k] = laneInfo{
			baseSrc0: bSrc0, baseSrc1: bSrc1, baseDst0: bDst0, baseDst1: bDst1,
			offSrc: oSrc, offDst: oDst,
			viaAddSrc: viaSrc, viaAddDst: viaDst,
			alpha: alphaID, beta: betaID,
			isSub: res.op == irF32Sub,
		}
	}

	if !laneNodes[firstID] {
		return 0, false
	}
	for ni := startNi; ni <= lastStNi; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		if !laneNodes[nid] {
			return 0, false
		}
	}

	l0 := lanes[0]
	if laneNodes[l0.baseSrc0] || (l0.baseSrc1 != railIRNoVal && laneNodes[l0.baseSrc1]) ||
		laneNodes[l0.baseDst0] || (l0.baseDst1 != railIRNoVal && laneNodes[l0.baseDst1]) ||
		laneNodes[l0.alpha] || (l0.beta != railIRNoVal && laneNodes[l0.beta]) {
		return 0, false
	}
	dirSrc := int32(lanes[1].offSrc - l0.offSrc)
	dirDst := int32(lanes[1].offDst - l0.offDst)
	if (dirSrc != 4 && dirSrc != -4) || (dirDst != 4 && dirDst != -4) {
		return 0, false
	}
	usesAddSrc := l0.viaAddSrc || l0.baseSrc1 != railIRNoVal
	usesAddDst := l0.viaAddDst || l0.baseDst1 != railIRNoVal
	for k := 1; k < 4; k++ {
		lk := lanes[k]
		if lk.baseSrc0 != l0.baseSrc0 || lk.baseSrc1 != l0.baseSrc1 ||
			lk.baseDst0 != l0.baseDst0 || lk.baseDst1 != l0.baseDst1 ||
			lk.alpha != l0.alpha || lk.beta != l0.beta || lk.isSub != l0.isSub {
			return 0, false
		}
		if int32(lk.offSrc-lanes[k-1].offSrc) != dirSrc || int32(lk.offDst-lanes[k-1].offDst) != dirDst {
			return 0, false
		}
		usesAddSrc = usesAddSrc || lk.viaAddSrc
		usesAddDst = usesAddDst || lk.viaAddDst
	}
	minSrc := l0.offSrc
	if dirSrc < 0 {
		minSrc = lanes[3].offSrc
	}
	minDst := l0.offDst
	if dirDst < 0 {
		minDst = lanes[3].offDst
	}

	rAlpha := ir.nodes[l0.alpha].physReg
	rBeta := regNone
	var freeXMM Reg = regNone
	if rAlpha == regNone {
		return 0, false
	}
	if l0.beta != railIRNoVal {
		rBeta = ir.nodes[l0.beta].physReg
		if rBeta == regNone {
			return 0, false
		}
		// Find a 3rd scratch XMM register unused in this function for beta broadcast.
		var usedMask uint16
		for i := range ir.nodes {
			if !ir.nodes[i].dead && (ir.nodes[i].typ == mtF32 || ir.nodes[i].typ == mtF64) && ir.nodes[i].physReg != regNone {
				usedMask |= 1 << ir.nodes[i].physReg
			}
		}
		for r := Reg(2); r <= 15; r++ {
			if (usedMask & (1 << r)) == 0 {
				freeXMM = r
				break
			}
		}
		if freeXMM == regNone {
			return 0, false
		}
	}
	if ir.nodes[l0.baseSrc0].physReg == regNone || (l0.baseSrc1 != railIRNoVal && ir.nodes[l0.baseSrc1].physReg == regNone) ||
		ir.nodes[l0.baseDst0].physReg == regNone || (l0.baseDst1 != railIRNoVal && ir.nodes[l0.baseDst1].physReg == regNone) {
		return 0, false
	}

	a := e.f.a
	e.skipSpillStore = false
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal

	// Compute 64-bit Wasm byte offsets in RAX (src) and RDX (dst).
	var slowPatches [3]int
	nSlow := 0
	rSrc0 := ir.nodes[l0.baseSrc0].physReg
	a.MovRegReg32(RAX, rSrc0)
	if l0.baseSrc1 != railIRNoVal {
		a.AluRR(0x01, RAX, ir.nodes[l0.baseSrc1].physReg, false)
	}
	if minSrc != 0 {
		a.MovImm64(RDX, uint64(minSrc))
		a.Add64(RAX, RDX)
	}
	if usesAddSrc {
		a.MovImm64(RDX, 0x1_0000_0000-16)
		a.Cmp64(RAX, RDX)
		slowPatches[nSlow] = a.JccPlaceholder(condA)
		nSlow++
	}
	rDst0 := ir.nodes[l0.baseDst0].physReg
	a.MovRegReg32(RDX, rDst0)
	if l0.baseDst1 != railIRNoVal {
		a.AluRR(0x01, RDX, ir.nodes[l0.baseDst1].physReg, false)
	}
	if minDst != 0 {
		if minDst <= 0x7FFFFFFF {
			a.AluRI(0, RDX, int32(minDst), true)
		} else {
			a.Push(RAX)
			a.MovImm64(RAX, uint64(minDst))
			a.Add64(RDX, RAX)
			a.Pop(RAX)
		}
	}
	if usesAddDst {
		a.Push(RAX)
		a.MovImm64(RAX, 0x1_0000_0000-16)
		a.Cmp64(RDX, RAX)
		a.Pop(RAX)
		slowPatches[nSlow] = a.JccPlaceholder(condA)
		nSlow++
	}
	// Non-overlap check: if -15 <= (eaDst - eaSrc) <= +15, fall back to scalar.
	a.Push(RDX)
	a.AluRR(0x29, RDX, RAX, true)
	a.AluRI(0, RDX, 15, true)
	a.AluRI(7, RDX, 31, true)
	a.Pop(RDX)
	slowPatches[nSlow] = a.JccPlaceholder(condB)
	nSlow++

	// Fast path: 128-bit VEX VMULPS + VADDPS/VSUBPS!
	a.VMovdquLoadIdx(0, RBX, RAX, 0)
	if dirSrc != dirDst {
		a.VShufps(0, 0, 0, 0x1B)
	}
	a.VShufps(1, rAlpha, rAlpha, 0x00)
	a.VFPackedMul(0, 0, 1, false)
	a.VMovdquLoadIdx(1, RBX, RDX, 0)
	if l0.beta != railIRNoVal {
		a.VShufps(freeXMM, rBeta, rBeta, 0x00)
		a.VFPackedMul(1, 1, freeXMM, false)
	}
	if l0.isSub {
		a.VFPackedSub(0, 1, 0, false)
	} else {
		a.VFPackedAdd(0, 1, 0, false)
	}
	a.VMovdquStoreIdx(RBX, RDX, 0, 0)

	donePatch := a.JmpPlaceholder()
	slowOff := a.Len()
	for i := 0; i < nSlow; i++ {
		a.PatchRel32(slowPatches[i], slowOff)
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal
	for ni := startNi; ni <= lastStNi; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		e.emitNode(nid)
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal
	a.PatchRel32(donePatch, a.Len())
	return lastStNi, true
}

// tryEmitStraightLineF32Dot4 recognizes 4 consecutive straight-line f32
// multiply-accumulate lanes in guardMode (AVX 128-bit VEX) and emits
// 2x VMOVDQU + VMULPS + 4 scalar VADDSS (100% IEEE-754 bit-exact).
func (e *irEmitter) tryEmitStraightLineF32Dot4(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX) || startNi+12 >= len(b.nodes) {
		return 0, false
	}
	ir := e.ir
	firstID := b.nodes[startNi]
	firstNd := &ir.nodes[firstID]
	if firstNd.op != irLoad && firstNd.op != irI32Add && firstNd.op != irF32Mul {
		return 0, false
	}
	if firstNd.op == irLoad && firstNd.sub != irMemF32 {
		return 0, false
	}

	var addNis [4]int
	var addIDs [4]uint16
	nAdd := 0
	limit := startNi + 44
	if limit > len(b.nodes) {
		limit = len(b.nodes)
	}
	for ni := startNi; ni < limit && nAdd < 4; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irF32Add:
			addNis[nAdd] = ni
			addIDs[nAdd] = nid
			nAdd++
		case irLoad:
			if nd.sub != irMemF32 {
				return 0, false
			}
		case irI32Add, irF32Mul:
		default:
			return 0, false
		}
	}
	if nAdd < 4 {
		return 0, false
	}
	lastNi := addNis[3]

	unwrapCopy := func(v uint16) uint16 {
		for steps := 0; steps < 4 && v != railIRNoVal && int(v) < len(ir.nodes) && ir.nodes[v].op == irCopy; steps++ {
			v = ir.nodes[v].arg0
		}
		return v
	}
	canonAddr := func(addrID uint16, imm32 uint32) (b0, b1 uint16, off uint32, viaAdd bool, addID uint16) {
		b0, b1, off, viaAdd, addID = railIRNoVal, railIRNoVal, 0, false, railIRNoVal
		if addrID == railIRNoVal || int(addrID) >= len(ir.nodes) {
			return
		}
		if imm32 != 0 {
			b0, off = addrID, imm32
			return
		}
		an := &ir.nodes[addrID]
		if an.op == irI32Add && an.block == b.id && !an.dead && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
			a0, a1 := an.arg0, an.arg1
			u0, u1 := unwrapCopy(a0), unwrapCopy(a1)
			n0, n1 := &ir.nodes[u0], &ir.nodes[u1]
			if n1.op == irConstI32 {
				b0, off, viaAdd, addID = a0, uint32(n1.imm64), true, addrID
			} else if n0.op == irConstI32 {
				b0, off, viaAdd, addID = a1, uint32(n0.imm64), true, addrID
			} else if n1.op == irI32Add && n1.arg0 != railIRNoVal && n1.arg1 != railIRNoVal {
				if ir.nodes[unwrapCopy(n1.arg1)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a0, n1.arg0, uint32(ir.nodes[unwrapCopy(n1.arg1)].imm64), true, addrID
				} else if ir.nodes[unwrapCopy(n1.arg0)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a0, n1.arg1, uint32(ir.nodes[unwrapCopy(n1.arg0)].imm64), true, addrID
				}
			} else if n0.op == irI32Add && n0.arg0 != railIRNoVal && n0.arg1 != railIRNoVal {
				if ir.nodes[unwrapCopy(n0.arg1)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a1, n0.arg0, uint32(ir.nodes[unwrapCopy(n0.arg1)].imm64), true, addrID
				} else if ir.nodes[unwrapCopy(n0.arg0)].op == irConstI32 {
					b0, b1, off, viaAdd, addID = a1, n0.arg1, uint32(ir.nodes[unwrapCopy(n0.arg0)].imm64), true, addrID
				}
			}
			if b0 != railIRNoVal && b1 == railIRNoVal {
				bn := &ir.nodes[unwrapCopy(b0)]
				if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal &&
					!ir.nodes[unwrapCopy(bn.arg0)].op.isConst() && !ir.nodes[unwrapCopy(bn.arg1)].op.isConst() {
					b0, b1 = bn.arg0, bn.arg1
				}
			}
			if b0 != railIRNoVal {
				if b1 != railIRNoVal && b0 > b1 {
					b0, b1 = b1, b0
				}
				return
			}
		}
		b0 = addrID
		return
	}

	type dotLane struct {
		bA0, bA1 uint16
		bB0, bB1 uint16
		offA     uint32
		offB     uint32
		viaA     bool
		viaB     bool
		accIn    uint16
		accOut   uint16
	}
	var lanes [4]dotLane
	laneNodes := make(map[uint16]bool, 32)
	addLN := func(id uint16) {
		if id != railIRNoVal {
			laneNodes[id] = true
		}
	}

	for k := 0; k < 4; k++ {
		faddID := addIDs[k]
		fadd := &ir.nodes[faddID]
		if fadd.arg0 == railIRNoVal || fadd.arg1 == railIRNoVal || fadd.physReg == regNone {
			return 0, false
		}
		matchMul := func(mID, accID uint16) (uint16, uint16, uint16, uint16, uint32, uint32, bool, bool, uint16, uint16, uint16, uint16, bool) {
			if e.useCount[mID] != 1 {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			mn := &ir.nodes[mID]
			if mn.dead || mn.block != b.id || mn.op != irF32Mul || mn.arg0 == railIRNoVal || mn.arg1 == railIRNoVal {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			l0ID, l1ID := mn.arg0, mn.arg1
			if e.useCount[l0ID] != 1 || e.useCount[l1ID] != 1 {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			l0, l1 := &ir.nodes[l0ID], &ir.nodes[l1ID]
			if l0.dead || l1.dead || l0.block != b.id || l1.block != b.id || l0.op != irLoad || l1.op != irLoad || l0.sub != irMemF32 || l1.sub != irMemF32 {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			a0, a1, oa, va, addA := canonAddr(l0.arg0, l0.imm32)
			b0, b1, ob, vb, addB := canonAddr(l1.arg0, l1.imm32)
			if a0 == railIRNoVal || b0 == railIRNoVal {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			if (addA != railIRNoVal && e.useCount[addA] != 1) || (addB != railIRNoVal && e.useCount[addB] != 1) {
				return 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			return a0, a1, b0, b1, oa, ob, va, vb, l0ID, l1ID, addA, addB, true
		}
		var a0, a1, b0, b1, l0ID, l1ID, addA, addB, mulID, accID uint16
		var oa, ob uint32
		var va, vb, ok bool
		if a0, a1, b0, b1, oa, ob, va, vb, l0ID, l1ID, addA, addB, ok = matchMul(fadd.arg1, fadd.arg0); ok {
			mulID, accID = fadd.arg1, fadd.arg0
		} else if a0, a1, b0, b1, oa, ob, va, vb, l0ID, l1ID, addA, addB, ok = matchMul(fadd.arg0, fadd.arg1); ok {
			mulID, accID = fadd.arg0, fadd.arg1
		} else {
			return 0, false
		}
		if ir.nodes[accID].physReg == regNone {
			return 0, false
		}
		addLN(faddID)
		addLN(mulID)
		addLN(l0ID)
		addLN(l1ID)
		addLN(addA)
		addLN(addB)
		lanes[k] = dotLane{
			bA0: a0, bA1: a1, bB0: b0, bB1: b1,
			offA: oa, offB: ob, viaA: va, viaB: vb,
			accIn: accID, accOut: faddID,
		}
	}

	if !laneNodes[firstID] {
		return 0, false
	}
	for ni := startNi; ni <= lastNi; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		if !laneNodes[nid] {
			return 0, false
		}
	}

	l0 := lanes[0]
	for k := 1; k < 4; k++ {
		lk := &lanes[k]
		if lk.bA0 == l0.bB0 && lk.bA1 == l0.bB1 && lk.bB0 == l0.bA0 && lk.bB1 == l0.bA1 &&
			!(lk.bA0 == l0.bA0 && lk.bA1 == l0.bA1) {
			lk.bA0, lk.bB0 = lk.bB0, lk.bA0
			lk.bA1, lk.bB1 = lk.bB1, lk.bA1
			lk.offA, lk.offB = lk.offB, lk.offA
			lk.viaA, lk.viaB = lk.viaB, lk.viaA
		}
	}
	if laneNodes[l0.bA0] || (l0.bA1 != railIRNoVal && laneNodes[l0.bA1]) ||
		laneNodes[l0.bB0] || (l0.bB1 != railIRNoVal && laneNodes[l0.bB1]) {
		return 0, false
	}
	dirA := int32(lanes[1].offA - l0.offA)
	dirB := int32(lanes[1].offB - l0.offB)
	if (dirA != 4 && dirA != -4) || (dirB != 4 && dirB != -4) {
		return 0, false
	}
	usesAddA := l0.viaA || l0.bA1 != railIRNoVal
	usesAddB := l0.viaB || l0.bB1 != railIRNoVal
	for k := 1; k < 4; k++ {
		lk := lanes[k]
		if lk.bA0 != l0.bA0 || lk.bA1 != l0.bA1 || lk.bB0 != l0.bB0 || lk.bB1 != l0.bB1 {
			return 0, false
		}
		if int32(lk.offA-lanes[k-1].offA) != dirA || int32(lk.offB-lanes[k-1].offB) != dirB {
			return 0, false
		}
		usesAddA = usesAddA || lk.viaA
		usesAddB = usesAddB || lk.viaB
	}
	for k := 0; k < 4; k++ {
		if laneNodes[lanes[k].accIn] {
			return 0, false
		}
		rOut := ir.nodes[lanes[k].accOut].physReg
		for j := k + 1; j < 4; j++ {
			if ir.nodes[lanes[j].accIn].physReg == rOut || ir.nodes[lanes[j].accOut].physReg == rOut {
				return 0, false
			}
		}
	}
	if ir.nodes[l0.bA0].physReg == regNone || (l0.bA1 != railIRNoVal && ir.nodes[l0.bA1].physReg == regNone) ||
		ir.nodes[l0.bB0].physReg == regNone || (l0.bB1 != railIRNoVal && ir.nodes[l0.bB1].physReg == regNone) {
		return 0, false
	}

	minA := l0.offA
	if dirA < 0 {
		minA = lanes[3].offA
	}
	minB := l0.offB
	if dirB < 0 {
		minB = lanes[3].offB
	}

	a := e.f.a
	e.skipSpillStore = false
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal

	var slowPatches [2]int
	nSlow := 0
	a.MovRegReg32(RAX, ir.nodes[l0.bA0].physReg)
	if l0.bA1 != railIRNoVal {
		a.AluRR(0x01, RAX, ir.nodes[l0.bA1].physReg, false)
	}
	if minA != 0 {
		a.MovImm64(RDX, uint64(minA))
		a.Add64(RAX, RDX)
	}
	if usesAddA {
		a.MovImm64(RDX, 0x1_0000_0000-16)
		a.Cmp64(RAX, RDX)
		slowPatches[nSlow] = a.JccPlaceholder(condA)
		nSlow++
	}
	a.MovRegReg32(RDX, ir.nodes[l0.bB0].physReg)
	if l0.bB1 != railIRNoVal {
		a.AluRR(0x01, RDX, ir.nodes[l0.bB1].physReg, false)
	}
	if minB != 0 {
		if minB <= 0x7FFFFFFF {
			a.AluRI(0, RDX, int32(minB), true)
		} else {
			a.Push(RAX)
			a.MovImm64(RAX, uint64(minB))
			a.Add64(RDX, RAX)
			a.Pop(RAX)
		}
	}
	if usesAddB {
		a.Push(RAX)
		a.MovImm64(RAX, 0x1_0000_0000-16)
		a.Cmp64(RDX, RAX)
		a.Pop(RAX)
		slowPatches[nSlow] = a.JccPlaceholder(condA)
		nSlow++
	}

	// Fast path: 2x VMOVDQU + VMULPS + 4 scalar VADDSS!
	a.VMovdquLoadIdx(0, RBX, RAX, 0)
	a.VMovdquLoadIdx(1, RBX, RDX, 0)
	if dirA != dirB {
		a.VShufps(1, 1, 1, 0x1B)
	}
	a.VFPackedMul(0, 0, 1, false)
	for k := 0; k < 4; k++ {
		laneIdx := byte(k)
		if dirA < 0 {
			laneIdx = byte(3 - k)
		}
		rIn := ir.nodes[lanes[k].accIn].physReg
		rOut := ir.nodes[lanes[k].accOut].physReg
		if laneIdx == 0 {
			a.VFAdd(rOut, rIn, 0, false)
		} else {
			a.VShufps(1, 0, 0, laneIdx)
			a.VFAdd(rOut, rIn, 1, false)
		}
	}

	if nSlow > 0 {
		donePatch := a.JmpPlaceholder()
		slowOff := a.Len()
		for i := 0; i < nSlow; i++ {
			a.PatchRel32(slowPatches[i], slowOff)
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		for ni := startNi; ni <= lastNi; ni++ {
			nid := b.nodes[ni]
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			e.emitNode(nid)
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		a.PatchRel32(donePatch, a.Len())
	}
	return lastNi, true
}
