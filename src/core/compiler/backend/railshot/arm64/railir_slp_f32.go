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

type irSLPSlowStub struct {
	blockID     uint16
	startNi     int
	endNi       int
	resumeOff   int
	slowPatches [3]int
	nSlow       int
}

// tryEmitStraightLineF32AXPY4 recognizes 4 consecutive straight-line f32 AXPY
// lanes in guardMode:
//
//	dst[k] = alpha * src[k] + beta * dst[k]   (or dst[k] +/- alpha * src[k])
//
// where src and dst each form 4 contiguous 4-byte f32 accesses (ascending +4 or
// descending -4; opposite directions are handled via REV64.4S + EXT.16B #8), and
// emits a 100% IEEE-754 bit-exact NEON 4S fast path with wraparound & overlap
// checks falling back to the exact original scalar instructions.
func (e *irEmitter) tryEmitStraightLineF32AXPY4(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || startNi+12 >= len(b.nodes) {
		return 0, false
	}
	ir := e.ir
	firstID := b.nodes[startNi]
	firstNd := &ir.nodes[firstID]
	if firstNd.op != irLoad && firstNd.op != irI32Add {
		return 0, false
	}
	if firstNd.op == irLoad && (firstNd.sub&^irMemHostBaseFlag) != irMemF32 {
		return 0, false
	}

	// Collect up to 4 consecutive irStore(irMemF32) nodes within a bounded window.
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
		if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irStore:
			if (nd.sub &^ irMemHostBaseFlag) != irMemF32 {
				return 0, false
			}
			stNis[nSt] = ni
			stIDs[nSt] = nid
			nSt++
		case irLoad:
			if (nd.sub &^ irMemHostBaseFlag) != irMemF32 {
				return 0, false
			}
		case irI32Add, irF32Mul, irF32Add, irF32Sub, irHostBase:
		default:
			return 0, false
		}
	}
	if nSt < 4 {
		return 0, false
	}
	lastStNi := stNis[3]

	// Canonicalize an f32 load/store address into (base0, base1, off, viaAdd, addNodeID),
	// normalizing both `(a + b) + c` and `a + (b + c)` (after LICM reassociation)
	// and unwrapping irCopy / loop-invariant self-loop irPhi (from loop reg promotion)
	// and irMemHostBaseFlag to the same sorted base pair (base0, base1) + off.
	unwrapCopy := func(v uint16) uint16 {
		for steps := 0; steps < 6 && v != railIRNoVal && int(v) < len(ir.nodes); steps++ {
			nd := &ir.nodes[v]
			if nd.op == irCopy {
				v = nd.arg0
				continue
			}
			if nd.op == irReloadGap && nd.sub == 2 {
				v = uint16(nd.imm64)
				continue
			}
			if nd.op == irPhi && int(nd.arg0) < len(ir.phis) {
				p := &ir.phis[nd.arg0]
				var sole uint16 = railIRNoVal
				ok := true
				for k := uint16(0); k < p.inCount; k++ {
					iv := ir.phiInputs[p.inStart+uint32(k)].val
					if iv == v {
						continue
					}
					if sole == railIRNoVal {
						sole = iv
					} else if sole != iv {
						ok = false
						break
					}
				}
				if ok && sole != railIRNoVal {
					v = sole
					continue
				}
			}
			break
		}
		return v
	}
	regOf := func(orig, canon uint16) Reg {
		if orig != railIRNoVal && int(orig) < len(ir.nodes) && ir.nodes[orig].physReg != regNone {
			return ir.nodes[orig].physReg
		}
		if canon != railIRNoVal && int(canon) < len(ir.nodes) {
			return ir.nodes[canon].physReg
		}
		return regNone
	}
	constI32Of := func(v uint16) (uint32, bool) {
		u := unwrapCopy(v)
		if u == railIRNoVal || int(u) >= len(ir.nodes) {
			return 0, false
		}
		nd := &ir.nodes[u]
		if nd.op == irConstI32 || (nd.op == irReloadGap && nd.sub == 1) {
			return uint32(nd.imm64), true
		}
		return 0, false
	}
	canonAddr := func(addrID uint16, imm32 uint32, sub uint8) (b0, b1 uint16, r0, r1 Reg, off uint32, viaAdd bool, addID uint16) {
		b0, b1, r0, r1, off, viaAdd, addID = railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal
		if addrID == railIRNoVal || int(addrID) >= len(ir.nodes) {
			return
		}
		if sub&irMemHostBaseFlag != 0 {
			hbID := addrID
			hb := &ir.nodes[unwrapCopy(hbID)]
			if hb.op != irHostBase || hb.arg0 == railIRNoVal {
				return
			}
			u := unwrapCopy(hb.arg0)
			b0, r0, off, viaAdd = u, regOf(hb.arg0, u), imm32, imm32 != 0
			if hb.block == b.id && e.useCount[hbID] == 1 {
				addID = hbID
			}
			return
		}
		if imm32 != 0 {
			u := unwrapCopy(addrID)
			b0, r0, off = u, regOf(addrID, u), imm32
			return
		}
		an := &ir.nodes[addrID]
		if an.op == irI32Add && an.block == b.id && !an.dead && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
			a0, a1 := an.arg0, an.arg1
			u0, u1 := unwrapCopy(a0), unwrapCopy(a1)
			n0, n1 := &ir.nodes[u0], &ir.nodes[u1]
			var raw0, raw1 uint16 = railIRNoVal, railIRNoVal
			if c1, ok := constI32Of(a1); ok {
				raw0, off, viaAdd, addID = a0, c1, true, addrID
			} else if c0, ok := constI32Of(a0); ok {
				raw0, off, viaAdd, addID = a1, c0, true, addrID
			} else if n1.op == irI32Add && n1.arg0 != railIRNoVal && n1.arg1 != railIRNoVal {
				if c, ok := constI32Of(n1.arg1); ok {
					raw0, raw1, off, viaAdd, addID = a0, n1.arg0, c, true, addrID
				} else if c, ok := constI32Of(n1.arg0); ok {
					raw0, raw1, off, viaAdd, addID = a0, n1.arg1, c, true, addrID
				}
			} else if n0.op == irI32Add && n0.arg0 != railIRNoVal && n0.arg1 != railIRNoVal {
				if c, ok := constI32Of(n0.arg1); ok {
					raw0, raw1, off, viaAdd, addID = a1, n0.arg0, c, true, addrID
				} else if c, ok := constI32Of(n0.arg0); ok {
					raw0, raw1, off, viaAdd, addID = a1, n0.arg1, c, true, addrID
				}
			}
			// Expand single base0 = (x + y) so `(x + y) + c` matches `x + (y + c)`.
			if raw0 != railIRNoVal && raw1 == railIRNoVal {
				bn := &ir.nodes[unwrapCopy(raw0)]
				_, c0 := constI32Of(bn.arg0)
				_, c1 := constI32Of(bn.arg1)
				if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal && !c0 && !c1 {
					raw0, raw1 = bn.arg0, bn.arg1
				}
			}
			if raw0 != railIRNoVal {
				b0 = unwrapCopy(raw0)
				r0 = regOf(raw0, b0)
				if raw1 != railIRNoVal {
					b1 = unwrapCopy(raw1)
					r1 = regOf(raw1, b1)
					if b0 > b1 {
						b0, b1 = b1, b0
						r0, r1 = r1, r0
					}
				}
				return
			}
		}
		u := unwrapCopy(addrID)
		b0, r0 = u, regOf(addrID, u)
		return
	}

	type laneInfo struct {
		baseSrc0, baseSrc1 uint16
		baseDst0, baseDst1 uint16
		rSrc0, rSrc1       Reg
		rDst0, rDst1       Reg
		offSrc, offDst     uint32
		viaAddSrc          bool
		viaAddDst          bool
		alpha              uint16
		beta               uint16 // railIRNoVal if unscaled
		isSub              bool
	}
	var lanes [4]laneInfo
	laneNodes := make(map[uint16]bool, 32)
	addLaneNode := func(id uint16) {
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
		bDst0, bDst1, rDst0, rDst1, oDst, viaDst, addDstSt := canonAddr(st.arg0, st.imm32, st.sub)
		if bDst0 == railIRNoVal {
			return 0, false
		}

		// Match operand as either dst-term (`ldDst` or `mul(ldDst, beta)`) or src-term (`mul(ldSrc, alpha)`).
		matchDstTerm := func(v uint16) (ldID, betaID, addID uint16, ok bool) {
			if v == railIRNoVal || e.useCount[v] != 1 {
				return 0, railIRNoVal, railIRNoVal, false
			}
			vn := &ir.nodes[v]
			if vn.dead || vn.block != b.id {
				return 0, railIRNoVal, railIRNoVal, false
			}
			if vn.op == irLoad && (vn.sub&^irMemHostBaseFlag) == irMemF32 {
				b20, b21, _, _, o2, _, a2 := canonAddr(vn.arg0, vn.imm32, vn.sub)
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
					if ln.dead || ln.block != b.id || ln.op != irLoad || (ln.sub&^irMemHostBaseFlag) != irMemF32 {
						return 0, railIRNoVal, railIRNoVal, false
					}
					b20, b21, _, _, o2, _, a2 := canonAddr(ln.arg0, ln.imm32, ln.sub)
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
		matchSrcTerm := func(v uint16) (ldID, alphaID, bSrc0, bSrc1 uint16, rS0, rS1 Reg, oSrc uint32, viaSrc bool, addID uint16, ok bool) {
			if v == railIRNoVal || e.useCount[v] != 1 {
				return 0, railIRNoVal, railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal, false
			}
			vn := &ir.nodes[v]
			if vn.dead || vn.block != b.id || vn.op != irF32Mul || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
				return 0, railIRNoVal, railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal, false
			}
			tryPair := func(lCand, sCand uint16) (uint16, uint16, uint16, uint16, Reg, Reg, uint32, bool, uint16, bool) {
				if e.useCount[lCand] != 1 {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal, false
				}
				ln := &ir.nodes[lCand]
				if ln.dead || ln.block != b.id || ln.op != irLoad || (ln.sub&^irMemHostBaseFlag) != irMemF32 {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal, false
				}
				bs0, bs1, rs0, rs1, os, vs, as := canonAddr(ln.arg0, ln.imm32, ln.sub)
				if bs0 == railIRNoVal {
					return 0, railIRNoVal, railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal, false
				}
				return lCand, sCand, bs0, bs1, rs0, rs1, os, vs, as, true
			}
			if l, s, bs0, bs1, rs0, rs1, os, vs, as, ok := tryPair(vn.arg0, vn.arg1); ok {
				return l, s, bs0, bs1, rs0, rs1, os, vs, as, true
			}
			return tryPair(vn.arg1, vn.arg0)
		}

		var ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, addSrc, mulSrcID, mulDstID uint16
		var rSrc0, rSrc1 Reg
		var oSrc uint32
		var viaSrc, matched bool
		if res.op == irF32Sub {
			if ld, bt, ad, okD := matchDstTerm(res.arg0); okD {
				if ls, al, bs0, bs1, rs0, rs1, os, vs, as, okS := matchSrcTerm(res.arg1); okS {
					ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, rSrc0, rSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, rs0, rs1, os, vs, as
					mulSrcID = res.arg1
					if bt != railIRNoVal {
						mulDstID = res.arg0
					}
					matched = true
				}
			}
		} else {
			if ld, bt, ad, okD := matchDstTerm(res.arg0); okD {
				if ls, al, bs0, bs1, rs0, rs1, os, vs, as, okS := matchSrcTerm(res.arg1); okS {
					ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, rSrc0, rSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, rs0, rs1, os, vs, as
					mulSrcID = res.arg1
					if bt != railIRNoVal {
						mulDstID = res.arg0
					}
					matched = true
				}
			}
			if !matched {
				if ld, bt, ad, okD := matchDstTerm(res.arg1); okD {
					if ls, al, bs0, bs1, rs0, rs1, os, vs, as, okS := matchSrcTerm(res.arg0); okS {
						ldDst, betaID, addDstLd, ldSrc, alphaID, bSrc0, bSrc1, rSrc0, rSrc1, oSrc, viaSrc, addSrc = ld, bt, ad, ls, al, bs0, bs1, rs0, rs1, os, vs, as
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
		addLaneNode(stID)
		addLaneNode(resID)
		addLaneNode(ldDst)
		addLaneNode(ldSrc)
		addLaneNode(mulSrcID)
		if mulDstID != 0 {
			addLaneNode(mulDstID)
		}
		addLaneNode(addSrc)
		addLaneNode(addDstSt)
		addLaneNode(addDstLd)

		lanes[k] = laneInfo{
			baseSrc0: bSrc0, baseSrc1: bSrc1, baseDst0: bDst0, baseDst1: bDst1,
			rSrc0: rSrc0, rSrc1: rSrc1, rDst0: rDst0, rDst1: rDst1,
			offSrc: oSrc, offDst: oDst,
			viaAddSrc: viaSrc, viaAddDst: viaDst,
			alpha: alphaID, beta: betaID,
			isSub: res.op == irF32Sub,
		}
	}

	// Verify startNi belongs to lane 0 and every active node in [startNi..lastStNi] belongs to the 4 lanes.
	if !laneNodes[firstID] {
		return 0, false
	}
	for ni := startNi; ni <= lastStNi; ni++ {
		nid := b.nodes[ni]
		nd := &ir.nodes[nid]
		if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		if !laneNodes[nid] {
			return 0, false
		}
	}

	// Check uniform bases, scalars, ops, and contiguous +4 / -4 strides.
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
	rSrc0, rSrc1 := l0.rSrc0, l0.rSrc1
	rDst0, rDst1 := l0.rDst0, l0.rDst1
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
		if rSrc0 == regNone {
			rSrc0 = lk.rSrc0
		}
		if rSrc1 == regNone {
			rSrc1 = lk.rSrc1
		}
		if rDst0 == regNone {
			rDst0 = lk.rDst0
		}
		if rDst1 == regNone {
			rDst1 = lk.rDst1
		}
	}
	minSrc := l0.offSrc
	if dirSrc < 0 {
		minSrc = lanes[3].offSrc
	}
	minDst := l0.offDst
	if dirDst < 0 {
		minDst = lanes[3].offDst
	}

	// Ensure scalar FP multipliers fit our 2-scratch-FP-reg sequence (V1, V15):
	// if both alpha and beta are present, at least one must live in V0..V15 for
	// FMUL.4S by-element without needing a 3rd scratch vector register.
	rAlpha := ir.nodes[l0.alpha].physReg
	rBeta := regNone
	if l0.beta != railIRNoVal {
		rBeta = ir.nodes[l0.beta].physReg
		if rAlpha == regNone || rBeta == regNone || (rAlpha >= 16 && rBeta >= 16) {
			return 0, false
		}
	} else if rAlpha == regNone {
		return 0, false
	}
	if rSrc0 == regNone || (l0.baseSrc1 != railIRNoVal && rSrc1 == regNone) ||
		rDst0 == regNone || (l0.baseDst1 != railIRNoVal && rDst1 == regNone) {
		return 0, false
	}

	a := e.f.a
	e.clobberGP(X1)
	e.clobberGP(X17)
	e.clobberX16()
	e.clobberScratchFP()
	e.clobberFlags()

	// Compute 64-bit Wasm byte offsets in X16 (src) and X17 (dst), checking 32-bit wraparound if viaAdd.
	var slowPatches [3]int
	nSlow := 0
	if l0.baseSrc1 != railIRNoVal {
		a.Add32(X16, rSrc0, rSrc1)
		if minSrc != 0 {
			a.MovImm64(X1, uint64(minSrc))
			a.Add64(X16, X16, X1)
		}
	} else if minSrc == 0 {
		a.MovReg32(X16, rSrc0)
	} else {
		a.MovImm64(X1, uint64(minSrc))
		a.AddExtUXTW(X16, X1, rSrc0)
	}
	if usesAddSrc {
		a.AddImm64(X1, X16, 16)
		a.LsrImm(X1, X1, 32, false)
		slowPatches[nSlow] = a.Cbnz64(X1)
		nSlow++
	}
	if l0.baseDst1 != railIRNoVal {
		a.Add32(X17, rDst0, rDst1)
		if minDst != 0 {
			a.MovImm64(X1, uint64(minDst))
			a.Add64(X17, X17, X1)
		}
	} else if minDst == 0 {
		a.MovReg32(X17, rDst0)
	} else {
		a.MovImm64(X1, uint64(minDst))
		a.AddExtUXTW(X17, X1, rDst0)
	}
	if usesAddDst {
		a.AddImm64(X1, X17, 16)
		a.LsrImm(X1, X1, 32, false)
		slowPatches[nSlow] = a.Cbnz64(X1)
		nSlow++
	}
	// Non-overlap check: if -15 <= (eaDst - eaSrc) <= +15, fall back to scalar.
	a.Sub64(X1, X17, X16)
	a.AddImm64(X1, X1, 15)
	a.CmpImm64(X1, 31)
	slowPatches[nSlow] = a.Bcond(a64.CondCC)
	nSlow++

	// Fast path: 100% IEEE-754 bit-exact NEON 4S AXPY!
	a.Add64(X16, linMemReg, X16)
	a.Add64(X17, linMemReg, X17)

	if l0.beta == railIRNoVal {
		// dst = dst +/- alpha * src
		a.LdrQ(1, X16, 0)
		if dirSrc != dirDst {
			a.NeonRev64S(1, 1)
			a.NeonExt16b(1, 1, 1, 8)
		}
		if rAlpha < 16 {
			a.NeonFmulElemS(1, 1, rAlpha)
		} else {
			a.NeonDupLaneS(15, rAlpha, 0)
			a.NeonFmul(1, 1, 15, false)
		}
		a.LdrQ(15, X17, 0)
		if l0.isSub {
			a.NeonFsub(1, 15, 1, false)
		} else {
			a.NeonFadd(1, 15, 1, false)
		}
		a.StrQ(X17, 0, 1)
	} else if rBeta < 16 {
		// Compute alpha*src into V1, then dst*beta into V15 via FMUL by-element!
		a.LdrQ(1, X16, 0)
		if dirSrc != dirDst {
			a.NeonRev64S(1, 1)
			a.NeonExt16b(1, 1, 1, 8)
		}
		a.NeonDupLaneS(15, rAlpha, 0)
		a.NeonFmul(1, 1, 15, false)
		a.LdrQ(15, X17, 0)
		a.NeonFmulElemS(15, 15, rBeta)
		if l0.isSub {
			a.NeonFsub(1, 15, 1, false)
		} else {
			a.NeonFadd(1, 15, 1, false)
		}
		a.StrQ(X17, 0, 1)
	} else {
		// rAlpha < 16: compute beta*dst into V1, then src*alpha into V15 via FMUL by-element!
		a.LdrQ(1, X17, 0)
		a.NeonDupLaneS(15, rBeta, 0)
		a.NeonFmul(1, 1, 15, false)
		a.LdrQ(15, X16, 0)
		if dirSrc != dirDst {
			a.NeonRev64S(15, 15)
			a.NeonExt16b(15, 15, 15, 8)
		}
		a.NeonFmulElemS(15, 15, rAlpha)
		if l0.isSub {
			a.NeonFsub(1, 1, 15, false)
		} else {
			a.NeonFadd(1, 1, 15, false)
		}
		a.StrQ(X17, 0, 1)
	}

	e.slpSlowStubs = append(e.slpSlowStubs, irSLPSlowStub{
		blockID:     b.id,
		startNi:     startNi,
		endNi:       lastStNi,
		resumeOff:   a.Len(),
		slowPatches: slowPatches,
		nSlow:       nSlow,
	})
	return lastStNi, true
}

// tryEmitStraightLineF32Dot4 recognizes 4 consecutive straight-line f32
// multiply-accumulate lanes in guardMode:
//
//	acc[k] = acc[k] + load_f32(baseA + offA[k]) * load_f32(baseB + offB[k])
//
// where baseA+offA[0..3] and baseB+offB[0..3] each form 4 contiguous f32 loads
// (+4 or -4 stride), and emits 2x 128-bit LDR Q + FMUL.4S + 4 lane FADD.S
// (100% IEEE-754 bit-exact, zero FMA contraction, wraparound-safe cold fallback).
func (e *irEmitter) tryEmitStraightLineF32Dot4(b *irBlock, startNi int) (int, bool) {
	if !e.f.guardMode || startNi+12 >= len(b.nodes) {
		return 0, false
	}
	ir := e.ir
	firstID := b.nodes[startNi]
	firstNd := &ir.nodes[firstID]
	if firstNd.op != irLoad && firstNd.op != irI32Add {
		return 0, false
	}
	if firstNd.op == irLoad && (firstNd.sub&^irMemHostBaseFlag) != irMemF32 {
		return 0, false
	}

	// Collect 4 consecutive irF32Add nodes within a bounded window.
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
		if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		switch nd.op {
		case irF32Add:
			addNis[nAdd] = ni
			addIDs[nAdd] = nid
			nAdd++
		case irLoad:
			if (nd.sub &^ irMemHostBaseFlag) != irMemF32 {
				return 0, false
			}
		case irI32Add, irF32Mul, irHostBase:
		default:
			return 0, false
		}
	}
	if nAdd < 4 {
		return 0, false
	}
	lastNi := addNis[3]

	unwrapCopy := func(v uint16) uint16 {
		for steps := 0; steps < 6 && v != railIRNoVal && int(v) < len(ir.nodes); steps++ {
			nd := &ir.nodes[v]
			if nd.op == irCopy {
				v = nd.arg0
				continue
			}
			if nd.op == irReloadGap && nd.sub == 2 {
				v = uint16(nd.imm64)
				continue
			}
			if nd.op == irPhi && int(nd.arg0) < len(ir.phis) {
				p := &ir.phis[nd.arg0]
				var sole uint16 = railIRNoVal
				ok := true
				for k := uint16(0); k < p.inCount; k++ {
					iv := ir.phiInputs[p.inStart+uint32(k)].val
					if iv == v {
						continue
					}
					if sole == railIRNoVal {
						sole = iv
					} else if sole != iv {
						ok = false
						break
					}
				}
				if ok && sole != railIRNoVal {
					v = sole
					continue
				}
			}
			break
		}
		return v
	}
	regOf := func(orig, canon uint16) Reg {
		if orig != railIRNoVal && int(orig) < len(ir.nodes) && ir.nodes[orig].physReg != regNone {
			return ir.nodes[orig].physReg
		}
		if canon != railIRNoVal && int(canon) < len(ir.nodes) {
			return ir.nodes[canon].physReg
		}
		return regNone
	}
	constI32Of := func(v uint16) (uint32, bool) {
		u := unwrapCopy(v)
		if u == railIRNoVal || int(u) >= len(ir.nodes) {
			return 0, false
		}
		nd := &ir.nodes[u]
		if nd.op == irConstI32 || (nd.op == irReloadGap && nd.sub == 1) {
			return uint32(nd.imm64), true
		}
		return 0, false
	}
	canonAddr := func(addrID uint16, imm32 uint32, sub uint8) (b0, b1 uint16, r0, r1 Reg, off uint32, viaAdd bool, addID uint16) {
		b0, b1, r0, r1, off, viaAdd, addID = railIRNoVal, railIRNoVal, regNone, regNone, 0, false, railIRNoVal
		if addrID == railIRNoVal || int(addrID) >= len(ir.nodes) {
			return
		}
		if sub&irMemHostBaseFlag != 0 {
			hbID := addrID
			hb := &ir.nodes[unwrapCopy(hbID)]
			if hb.op != irHostBase || hb.arg0 == railIRNoVal {
				return
			}
			u := unwrapCopy(hb.arg0)
			b0, r0, off, viaAdd = u, regOf(hb.arg0, u), imm32, imm32 != 0
			if hb.block == b.id && e.useCount[hbID] == 1 {
				addID = hbID
			}
			return
		}
		if imm32 != 0 {
			u := unwrapCopy(addrID)
			b0, r0, off = u, regOf(addrID, u), imm32
			return
		}
		an := &ir.nodes[addrID]
		if an.op == irI32Add && an.block == b.id && !an.dead && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
			a0, a1 := an.arg0, an.arg1
			u0, u1 := unwrapCopy(a0), unwrapCopy(a1)
			n0, n1 := &ir.nodes[u0], &ir.nodes[u1]
			var raw0, raw1 uint16 = railIRNoVal, railIRNoVal
			if c1, ok := constI32Of(a1); ok {
				raw0, off, viaAdd, addID = a0, c1, true, addrID
			} else if c0, ok := constI32Of(a0); ok {
				raw0, off, viaAdd, addID = a1, c0, true, addrID
			} else if n1.op == irI32Add && n1.arg0 != railIRNoVal && n1.arg1 != railIRNoVal {
				if c, ok := constI32Of(n1.arg1); ok {
					raw0, raw1, off, viaAdd, addID = a0, n1.arg0, c, true, addrID
				} else if c, ok := constI32Of(n1.arg0); ok {
					raw0, raw1, off, viaAdd, addID = a0, n1.arg1, c, true, addrID
				}
			} else if n0.op == irI32Add && n0.arg0 != railIRNoVal && n0.arg1 != railIRNoVal {
				if c, ok := constI32Of(n0.arg1); ok {
					raw0, raw1, off, viaAdd, addID = a1, n0.arg0, c, true, addrID
				} else if c, ok := constI32Of(n0.arg0); ok {
					raw0, raw1, off, viaAdd, addID = a1, n0.arg1, c, true, addrID
				}
			}
			if raw0 != railIRNoVal && raw1 == railIRNoVal {
				bn := &ir.nodes[unwrapCopy(raw0)]
				_, c0 := constI32Of(bn.arg0)
				_, c1 := constI32Of(bn.arg1)
				if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal && !c0 && !c1 {
					raw0, raw1 = bn.arg0, bn.arg1
				}
			}
			if raw0 != railIRNoVal {
				b0 = unwrapCopy(raw0)
				r0 = regOf(raw0, b0)
				if raw1 != railIRNoVal {
					b1 = unwrapCopy(raw1)
					r1 = regOf(raw1, b1)
					if b0 > b1 {
						b0, b1 = b1, b0
						r0, r1 = r1, r0
					}
				}
				return
			}
		}
		u := unwrapCopy(addrID)
		b0, r0 = u, regOf(addrID, u)
		return
	}

	type dotLane struct {
		bA0, bA1 uint16
		bB0, bB1 uint16
		rA0, rA1 Reg
		rB0, rB1 Reg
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
		matchMul := func(mID, accID uint16) (uint16, uint16, uint16, uint16, Reg, Reg, Reg, Reg, uint32, uint32, bool, bool, uint16, uint16, uint16, uint16, bool) {
			if e.useCount[mID] != 1 {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			mn := &ir.nodes[mID]
			if mn.dead || mn.block != b.id || mn.op != irF32Mul || mn.arg0 == railIRNoVal || mn.arg1 == railIRNoVal {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			l0ID, l1ID := mn.arg0, mn.arg1
			if e.useCount[l0ID] != 1 || e.useCount[l1ID] != 1 {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			l0, l1 := &ir.nodes[l0ID], &ir.nodes[l1ID]
			if l0.dead || l1.dead || l0.block != b.id || l1.block != b.id || l0.op != irLoad || l1.op != irLoad || (l0.sub&^irMemHostBaseFlag) != irMemF32 || (l1.sub&^irMemHostBaseFlag) != irMemF32 {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			a0, a1, ra0, ra1, oa, va, addA := canonAddr(l0.arg0, l0.imm32, l0.sub)
			b0, b1, rb0, rb1, ob, vb, addB := canonAddr(l1.arg0, l1.imm32, l1.sub)
			if a0 == railIRNoVal || b0 == railIRNoVal {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			if (addA != railIRNoVal && e.useCount[addA] != 1) || (addB != railIRNoVal && e.useCount[addB] != 1) {
				return 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, false, 0, 0, 0, 0, false
			}
			return a0, a1, b0, b1, ra0, ra1, rb0, rb1, oa, ob, va, vb, l0ID, l1ID, addA, addB, true
		}
		var a0, a1, b0, b1, l0ID, l1ID, addA, addB, mulID, accID uint16
		var ra0, ra1, rb0, rb1 Reg
		var oa, ob uint32
		var va, vb, ok bool
		if a0, a1, b0, b1, ra0, ra1, rb0, rb1, oa, ob, va, vb, l0ID, l1ID, addA, addB, ok = matchMul(fadd.arg1, fadd.arg0); ok {
			mulID, accID = fadd.arg1, fadd.arg0
		} else if a0, a1, b0, b1, ra0, ra1, rb0, rb1, oa, ob, va, vb, l0ID, l1ID, addA, addB, ok = matchMul(fadd.arg0, fadd.arg1); ok {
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
			rA0: ra0, rA1: ra1, rB0: rb0, rB1: rb1,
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
		if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
			continue
		}
		if !laneNodes[nid] {
			return 0, false
		}
	}

	// Align (A, B) orientation across all 4 lanes (since f32.mul is commutative).
	l0 := lanes[0]
	for k := 1; k < 4; k++ {
		lk := &lanes[k]
		if lk.bA0 == l0.bB0 && lk.bA1 == l0.bB1 && lk.bB0 == l0.bA0 && lk.bB1 == l0.bA1 &&
			!(lk.bA0 == l0.bA0 && lk.bA1 == l0.bA1) {
			lk.bA0, lk.bB0 = lk.bB0, lk.bA0
			lk.bA1, lk.bB1 = lk.bB1, lk.bA1
			lk.rA0, lk.rB0 = lk.rB0, lk.rA0
			lk.rA1, lk.rB1 = lk.rB1, lk.rA1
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
	rA0, rA1 := l0.rA0, l0.rA1
	rB0, rB1 := l0.rB0, l0.rB1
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
		if rA0 == regNone {
			rA0 = lk.rA0
		}
		if rA1 == regNone {
			rA1 = lk.rA1
		}
		if rB0 == regNone {
			rB0 = lk.rB0
		}
		if rB1 == regNone {
			rB1 = lk.rB1
		}
	}
	// Require all 4 accumulators to be independent (no accIn in laneNodes, no dst/src reg collision).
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
	if rA0 == regNone || (l0.bA1 != railIRNoVal && rA1 == regNone) ||
		rB0 == regNone || (l0.bB1 != railIRNoVal && rB1 == regNone) {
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
	e.clobberGP(X1)
	e.clobberGP(X17)
	e.clobberX16()
	e.clobberScratchFP()
	e.clobberFlags()

	var slowPatches [2]int
	nSlow := 0
	if l0.bA1 != railIRNoVal {
		a.Add32(X16, rA0, rA1)
		if minA != 0 {
			a.MovImm64(X1, uint64(minA))
			a.Add64(X16, X16, X1)
		}
	} else if minA == 0 {
		a.MovReg32(X16, rA0)
	} else {
		a.MovImm64(X1, uint64(minA))
		a.AddExtUXTW(X16, X1, rA0)
	}
	if usesAddA {
		a.AddImm64(X1, X16, 16)
		a.LsrImm(X1, X1, 32, false)
		slowPatches[nSlow] = a.Cbnz64(X1)
		nSlow++
	}
	if l0.bB1 != railIRNoVal {
		a.Add32(X17, rB0, rB1)
		if minB != 0 {
			a.MovImm64(X1, uint64(minB))
			a.Add64(X17, X17, X1)
		}
	} else if minB == 0 {
		a.MovReg32(X17, rB0)
	} else {
		a.MovImm64(X1, uint64(minB))
		a.AddExtUXTW(X17, X1, rB0)
	}
	if usesAddB {
		a.AddImm64(X1, X17, 16)
		a.LsrImm(X1, X1, 32, false)
		slowPatches[nSlow] = a.Cbnz64(X1)
		nSlow++
	}

	// Fast path: 2x LDR Q + FMUL.4S + 4 scalar FADD.S!
	a.Add64(X16, linMemReg, X16)
	a.Add64(X17, linMemReg, X17)
	a.LdrQ(1, X16, 0)
	a.LdrQ(15, X17, 0)
	if dirA != dirB {
		a.NeonRev64S(15, 15)
		a.NeonExt16b(15, 15, 15, 8)
	}
	a.NeonFmul(1, 1, 15, false)
	for k := 0; k < 4; k++ {
		laneIdx := byte(k)
		if dirA < 0 {
			laneIdx = byte(3 - k)
		}
		rIn := ir.nodes[lanes[k].accIn].physReg
		rOut := ir.nodes[lanes[k].accOut].physReg
		if laneIdx == 0 {
			a.Fadd(rOut, rIn, 1, false)
		} else {
			a.NeonDupLaneS(15, 1, laneIdx)
			a.Fadd(rOut, rIn, 15, false)
		}
	}

	if nSlow > 0 {
		var sp [3]int
		copy(sp[:], slowPatches[:nSlow])
		e.slpSlowStubs = append(e.slpSlowStubs, irSLPSlowStub{
			blockID:     b.id,
			startNi:     startNi,
			endNi:       lastNi,
			resumeOff:   a.Len(),
			slowPatches: sp,
			nSlow:       nSlow,
		})
	}
	return lastNi, true
}
