// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "math/bits"

// into a single irTermBrTable jump table.
func (f *irFunc) foldSwitchChainsToBrTable() bool {
	if len(f.rpo) < 6 || len(f.nodes) >= railIRMaxNodes-4 {
		return false
	}

	matchEqConst := func(b *irBlock) (key uint16, c int32, matchBlk, nextBlk uint16, ok bool) {
		if b.term != irTermBranch || b.termCond == railIRNoVal || int(b.termCond) >= len(f.nodes) {
			return 0, 0, 0, 0, false
		}
		if b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock || b.succ0 == b.succ1 {
			return 0, 0, 0, 0, false
		}
		cnd := &f.nodes[b.termCond]
		if cnd.dead {
			return 0, 0, 0, 0, false
		}
		switch cnd.op {
		case irI32Eqz:
			if cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(f.nodes) && f.nodes[cnd.arg0].typ == mtI32 && !f.nodes[cnd.arg0].op.isConst() {
				return cnd.arg0, 0, b.succ0, b.succ1, true
			}
		case irI32Eq, irI32Ne:
			if cnd.arg0 == railIRNoVal || cnd.arg1 == railIRNoVal || int(cnd.arg0) >= len(f.nodes) || int(cnd.arg1) >= len(f.nodes) {
				return 0, 0, 0, 0, false
			}
			a0, a1 := &f.nodes[cnd.arg0], &f.nodes[cnd.arg1]
			var k uint16
			var cv int32
			if a1.op == irConstI32 && a0.typ == mtI32 && !a0.op.isConst() {
				k, cv = cnd.arg0, int32(a1.imm64)
			} else if a0.op == irConstI32 && a1.typ == mtI32 && !a1.op.isConst() {
				k, cv = cnd.arg1, int32(a0.imm64)
			} else {
				return 0, 0, 0, 0, false
			}
			if cnd.op == irI32Eq {
				return k, cv, b.succ0, b.succ1, true
			}
			return k, cv, b.succ1, b.succ0, true
		}
		return 0, 0, 0, 0, false
	}

	// Only allow intermediate link blocks that contain nothing except their branch
	// comparison and pure constant nodes (which we hoist to head on fold).
	isPureLinkBlock := func(b *irBlock) bool {
		if len(b.phis) != 0 {
			return false
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nid == b.termCond || nd.op.isConst() {
				continue
			}
			return false
		}
		return true
	}

	isEmptyJump := func(b *irBlock) bool {
		if b.term != irTermJump || b.succ0 == railIRNoBlock || len(b.phis) != 0 {
			return false
		}
		for _, nid := range b.nodes {
			if !f.nodes[nid].dead {
				return false
			}
		}
		return true
	}

	type switchCase struct {
		val int32
		tgt uint16
	}

	folded := make([]bool, len(f.blocks))
	changed := false

	for _, headID := range f.rpo {
		if folded[headID] || len(f.nodes) >= railIRMaxNodes-6 {
			continue
		}
		head := &f.blocks[headID]
		key, c0, m0, nxt, ok := matchEqConst(head)
		if !ok {
			continue
		}

		// Walk the sequential equality chain from head.
		var cases []switchCase
		cases = append(cases, switchCase{val: c0, tgt: m0})
		chainBlks := []uint16{headID}
		inChain := map[uint16]bool{headID: true}
		seenVal := map[int32]bool{c0: true}
		defaultBlk := nxt
		prev := headID

		for len(chainBlks) < 96 {
			// Skip at most one empty single-predecessor jump trampoline between links.
			cur := nxt
			if cur == railIRNoBlock || inChain[cur] || folded[cur] {
				break
			}
			cb := &f.blocks[cur]
			if len(cb.preds) != 1 || cb.preds[0] != prev {
				break
			}
			if isEmptyJump(cb) {
				trampNext := cb.succ0
				if trampNext == railIRNoBlock || inChain[trampNext] || folded[trampNext] {
					break
				}
				tb := &f.blocks[trampNext]
				if len(tb.preds) != 1 || tb.preds[0] != cur || !isPureLinkBlock(tb) {
					break
				}
				k2, c2, m2, n2, ok2 := matchEqConst(tb)
				if !ok2 || k2 != key {
					break
				}
				inChain[cur] = true
				chainBlks = append(chainBlks, cur)
				inChain[trampNext] = true
				chainBlks = append(chainBlks, trampNext)
				if !seenVal[c2] {
					seenVal[c2] = true
					cases = append(cases, switchCase{val: c2, tgt: m2})
				}
				defaultBlk = n2
				prev = trampNext
				nxt = n2
				continue
			}
			if !isPureLinkBlock(cb) {
				break
			}
			k2, c2, m2, n2, ok2 := matchEqConst(cb)
			if !ok2 || k2 != key {
				break
			}
			inChain[cur] = true
			chainBlks = append(chainBlks, cur)
			if !seenVal[c2] {
				seenVal[c2] = true
				cases = append(cases, switchCase{val: c2, tgt: m2})
			}
			defaultBlk = n2
			prev = cur
			nxt = n2
		}

		if len(cases) < 5 || defaultBlk == railIRNoBlock || inChain[defaultBlk] {
			continue
		}
		minC, maxC := int64(cases[0].val), int64(cases[0].val)
		for _, cs := range cases[1:] {
			if int64(cs.val) < minC {
				minC = int64(cs.val)
			}
			if int64(cs.val) > maxC {
				maxC = int64(cs.val)
			}
		}
		var orDiff uint32
		for _, cs := range cases {
			orDiff |= uint32(int64(cs.val) - minC)
		}
		shift := 0
		if orDiff != 0 {
			if tz := bits.TrailingZeros32(orDiff); tz >= 1 && tz <= 3 {
				shift = tz
			}
		}
		scaledSpan := ((maxC - minC) >> uint(shift)) + 1
		maxSpan := int64(128)
		maxInvDensity := int64(2)
		if len(cases) >= 10 {
			maxSpan = 256
			maxInvDensity = 4
		}
		if scaledSpan < 5 || scaledSpan > maxSpan || int64(len(cases))*maxInvDensity < scaledSpan {
			continue
		}
		// Never target an intermediate chain block.
		badTgt := false
		for _, cs := range cases {
			if cs.tgt == railIRNoBlock || inChain[cs.tgt] {
				badTgt = true
				break
			}
		}
		if badTgt {
			continue
		}

		// Collect unique outgoing targets (all cases + defaultBlk) and verify Phi
		// compatibility: every target with Phis must agree on incoming values across
		// all predecessors in chainBlks.
		uniqTgts := make([]uint16, 0, len(cases)+1)
		seenTgt := make(map[uint16]bool, len(cases)+1)
		addTgt := func(t uint16) {
			if !seenTgt[t] {
				seenTgt[t] = true
				uniqTgts = append(uniqTgts, t)
			}
		}
		addTgt(defaultBlk)
		for _, cs := range cases {
			addTgt(cs.tgt)
		}

		phiOK := true
		for _, t := range uniqTgts {
			tb := &f.blocks[t]
			if len(tb.phis) == 0 {
				continue
			}
			for _, pnid := range tb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				var agreed uint16 = railIRNoVal
				hasAgreed := false
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inChain[inp.pred] {
						if !hasAgreed {
							agreed = inp.val
							hasAgreed = true
						} else if inp.val != agreed {
							phiOK = false
							break
						}
					}
				}
				if !phiOK {
					break
				}
			}
			if !phiOK {
				break
			}
		}
		if !phiOK {
			continue
		}

		// Hoist any constant nodes from intermediate chain blocks into head so no
		// surviving target can reference a dead block's constant.
		for _, bid := range chainBlks[1:] {
			folded[bid] = true
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op.isConst() {
					nd.block = headID
					head.nodes = append(head.nodes, nid)
				}
			}
			f.blocks[bid].nodes = nil
			f.blocks[bid].term = irTermTrap
			f.blocks[bid].termCond = railIRNoVal
			f.blocks[bid].succ0 = railIRNoBlock
			f.blocks[bid].succ1 = railIRNoBlock
		}
		// Update any loopEndBlk pointing to a removed chain block.
		for bi := range f.blocks {
			if lb := f.blocks[bi].loopEndBlk; lb != railIRNoBlock && lb != headID && inChain[lb] {
				f.blocks[bi].loopEndBlk = headID
			}
		}

		// Compute index = key - minC (if minC != 0).
		idxVal := key
		if minC != 0 {
			cMinID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(uint32(int32(minC))), block: headID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			subID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Sub, typ: mtI32, arg0: key, arg1: cMinID, arg2: railIRNoVal, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cMinID, subID)
			idxVal = subID
		}

		if shift > 0 {
			cShID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(shift), block: headID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			rotID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Rotr, typ: mtI32, arg0: idxVal, arg1: cShID, arg2: railIRNoVal, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cShID, rotID)
			idxVal = rotID
		}

		// Rewrite head into irTermBrTable.
		tStart := uint32(len(f.tableTargets))
		for i := int64(0); i < scaledSpan; i++ {
			f.tableTargets = append(f.tableTargets, defaultBlk)
		}
		for _, cs := range cases {
			f.tableTargets[tStart+uint32((int64(cs.val)-minC)>>uint(shift))] = cs.tgt
		}
		head.term = irTermBrTable
		head.termCond = idxVal
		head.succ0 = defaultBlk
		head.succ1 = railIRNoBlock
		head.tableStart = tStart
		head.tableCount = uint32(scaledSpan)

		// Rewrite preds and Phi inputs on every outgoing target block.
		for _, t := range uniqTgts {
			tb := &f.blocks[t]
			hasHead := false
			w := 0
			for _, p := range tb.preds {
				if inChain[p] {
					if !hasHead {
						tb.preds[w] = headID
						w++
						hasHead = true
					}
					continue
				}
				tb.preds[w] = p
				w++
			}
			if !hasHead {
				tb.preds = append(tb.preds[:w], headID)
			} else {
				tb.preds = tb.preds[:w]
			}
			for _, pnid := range tb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				hasHeadPhi := false
				pw := uint16(0)
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inChain[inp.pred] {
						if !hasHeadPhi {
							inp.pred = headID
							f.phiInputs[pd.inStart+uint32(pw)] = inp
							pw++
							hasHeadPhi = true
						}
						continue
					}
					f.phiInputs[pd.inStart+uint32(pw)] = inp
					pw++
				}
				pd.inCount = pw
			}
		}
		changed = true
	}

	if changed {
		f.computeRPO()
	}
	return changed
}

// ifConvertDiamonds converts small pure 1-arm (`if (c) x = a`) and 2-arm
// (`if (c) x = a else x = b`) control-flow diamonds into branchless irSelect
// (ARM64 CSEL/FCSEL), eliminating branch mispredictions in binary search,
// clamping, min/max, and ring-buffer wraparound, and collapsing multi-block
// loop bodies into single blocks for LICM and loop rotation.
// foldSelectBranches simplifies branches on irSelect(constT, constF, cond) (and
// eq/ne/eqz comparisons against such selects) directly to branches on cond, and
// specializes irSelect(vT, vF, cond) uses along outgoing edges and single-pred
// successors. This cleans up state-flag breaks produced by ifConvertDiamonds
// and restores linear induction variables for LSR.
func (f *irFunc) foldSelectBranches() bool {
	changed := false
	hasSel := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			if !f.nodes[nid].dead && f.nodes[nid].op == irSelect {
				hasSel = true
				break
			}
		}
		if hasSel {
			break
		}
	}
	if hasSel {
		nNodes := len(f.nodes)
		isBool := irArenaMake[bool](f.tmpArena, nNodes)
		// Optimistically mark mtI32 Phis as boolean, then refine to fixed point.
		for _, bid := range f.rpo {
			for _, pid := range f.blocks[bid].phis {
				nd := &f.nodes[pid]
				if !nd.dead && nd.typ == mtI32 {
					isBool[pid] = true
				}
			}
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				switch {
				case nd.op == irConstI32 && nd.imm64 <= 1:
					isBool[nid] = true
				case nd.op.isCompare():
					isBool[nid] = true
				case nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if (f.nodes[nd.arg0].op == irConstI32 && f.nodes[nd.arg0].imm64 <= 1) ||
						(f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg1].imm64 <= 1) ||
						(isBool[nd.arg0] && isBool[nd.arg1]) {
						isBool[nid] = true
					}
				case (nd.op == irI32Or || nd.op == irI32Xor) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if isBool[nd.arg0] && isBool[nd.arg1] {
						isBool[nid] = true
					}
				case nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if isBool[nd.arg0] && isBool[nd.arg1] {
						isBool[nid] = true
					}
				case nd.op == irCopy && nd.arg0 != railIRNoVal:
					isBool[nid] = isBool[nd.arg0]
				}
			}
		}
		for refining := true; refining; {
			refining = false
			for _, bid := range f.rpo {
				for _, pid := range f.blocks[bid].phis {
					if !isBool[pid] {
						continue
					}
					p := &f.phis[f.nodes[pid].arg0]
					if p.inCount == 0 {
						isBool[pid] = false
						refining = true
						continue
					}
					for k := uint16(0); k < p.inCount; k++ {
						inV := f.phiInputs[p.inStart+uint32(k)].val
						if inV == railIRNoVal || int(inV) >= nNodes || !isBool[inV] {
							isBool[pid] = false
							refining = true
							break
						}
					}
				}
				for _, nid := range f.blocks[bid].nodes {
					if !isBool[nid] {
						continue
					}
					nd := &f.nodes[nid]
					switch nd.op {
					case irI32And:
						if !((f.nodes[nd.arg0].op == irConstI32 && f.nodes[nd.arg0].imm64 <= 1) ||
							(f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg1].imm64 <= 1) ||
							(isBool[nd.arg0] && isBool[nd.arg1])) {
							isBool[nid] = false
							refining = true
						}
					case irI32Or, irI32Xor, irSelect:
						if !isBool[nd.arg0] || !isBool[nd.arg1] {
							isBool[nid] = false
							refining = true
						}
					case irCopy:
						if !isBool[nd.arg0] {
							isBool[nid] = false
							refining = true
						}
					}
				}
			}
		}
		var copyRemap map[uint16]uint16
		resolveCopy := func(v uint16) uint16 {
			if copyRemap == nil || v == railIRNoVal {
				return v
			}
			for {
				nv, ok := copyRemap[v]
				if !ok {
					return v
				}
				v = nv
			}
		}
		recordCopy := func(nid, src uint16) {
			src = resolveCopy(src)
			if copyRemap == nil {
				copyRemap = make(map[uint16]uint16, 8)
			}
			copyRemap[nid] = src
			f.nodes[nid].dead = true
			changed = true
		}
		stripHigh32 := func(v uint16) uint16 {
			v = resolveCopy(v)
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return v
			}
			vn := &f.nodes[v]
			if vn.op == irI64Add && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
				if f.nodes[vn.arg1].op == irConstI64 && uint32(f.nodes[vn.arg1].imm64) == 0 {
					return resolveCopy(vn.arg0)
				}
				if f.nodes[vn.arg0].op == irConstI64 && uint32(f.nodes[vn.arg0].imm64) == 0 {
					return resolveCopy(vn.arg1)
				}
			} else if vn.op == irI64Sub && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
				if f.nodes[vn.arg1].op == irConstI64 && uint32(f.nodes[vn.arg1].imm64) == 0 {
					return resolveCopy(vn.arg0)
				}
			}
			return v
		}
		matchSignBitI64 := func(cID uint16, wantNeg bool) uint16 {
			if cID == railIRNoVal || int(cID) >= len(f.nodes) {
				return railIRNoVal
			}
			cn := &f.nodes[cID]
			if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return railIRNoVal
			}
			ca0, ca1 := resolveCopy(cn.arg0), resolveCopy(cn.arg1)
			if wantNeg {
				if cn.op == irI64LtS && f.nodes[ca1].op == irConstI64 && f.nodes[ca1].imm64 == 0 {
					return ca0
				}
				if cn.op == irI64GtS && f.nodes[ca0].op == irConstI64 && f.nodes[ca0].imm64 == 0 {
					return ca1
				}
			} else {
				if cn.op == irI64GeS && f.nodes[ca1].op == irConstI64 && f.nodes[ca1].imm64 == 0 {
					return ca0
				}
				if cn.op == irI64LeS && f.nodes[ca0].op == irConstI64 && f.nodes[ca0].imm64 == 0 {
					return ca1
				}
			}
			return railIRNoVal
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for ni := 0; ni < len(b.nodes); ni++ {
				nid := b.nodes[ni]
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irI32WrapI64 && nd.arg0 != railIRNoVal {
					s := resolveCopy(nd.arg0)
					if s != railIRNoVal && int(s) < len(f.nodes) && f.nodes[s].op == irSelect &&
						f.nodes[s].arg0 != railIRNoVal && f.nodes[s].arg1 != railIRNoVal {
						sa, sb := stripHigh32(f.nodes[s].arg0), stripHigh32(f.nodes[s].arg1)
						if sa == sb && sa != railIRNoVal {
							nd.arg0 = sa
							changed = true
						}
					} else if s2 := stripHigh32(s); s2 != s && s2 != railIRNoVal {
						nd.arg0 = s2
						changed = true
					}
					continue
				}
				if nd.op == irStore && (nd.sub&^irMemFlagMask) == irMemI32 && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].typ == mtI64 {
					s := resolveCopy(nd.arg1)
					if s != railIRNoVal && int(s) < len(f.nodes) && f.nodes[s].op == irSelect &&
						f.nodes[s].arg0 != railIRNoVal && f.nodes[s].arg1 != railIRNoVal {
						sa, sb := stripHigh32(f.nodes[s].arg0), stripHigh32(f.nodes[s].arg1)
						if sa == sb && sa != railIRNoVal {
							nd.arg1 = sa
							changed = true
						}
					} else if s2 := stripHigh32(s); s2 != s && s2 != railIRNoVal {
						nd.arg1 = s2
						changed = true
					}
					continue
				}
				if nd.op == irSelect && nd.typ == mtI64 {
					a0, a1, cond := resolveCopy(nd.arg0), resolveCopy(nd.arg1), resolveCopy(nd.arg2)
					if a0 == railIRNoVal || a1 == railIRNoVal || cond == railIRNoVal {
						continue
					}
					if a0 == a1 {
						recordCopy(nid, a0)
						continue
					}
					if f.nodes[a0].op == irConstI64 && f.nodes[a1].op == irConstI64 && len(f.nodes)+2 < railIRMaxNodes {
						c0, c1 := f.nodes[a0].imm64, f.nodes[a1].imm64
						if c0 == c1 {
							nd.op = irConstI64
							nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
							nd.imm64 = c0
							nd.remat = true
							changed = true
							continue
						}
						var xSign uint16 = railIRNoVal
						if c0 == 1 && c1 == 0 {
							xSign = matchSignBitI64(cond, true)
						} else if c0 == 0 && c1 == 1 {
							xSign = matchSignBitI64(cond, false)
						}
						if xSign != railIRNoVal {
							c63 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI64, typ: mtI64, imm64: 63, remat: true,
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = c63
							ni++
							nd = &f.nodes[nid]
							nd.op = irI64ShrU
							nd.arg0 = xSign
							nd.arg1 = c63
							nd.arg2 = railIRNoVal
							changed = true
							continue
						}
					}
					continue
				}
				if nd.typ != mtI32 {
					continue
				}
				switch nd.op {
				case irSelect:
					a0, a1, cond := resolveCopy(nd.arg0), resolveCopy(nd.arg1), resolveCopy(nd.arg2)
					if a0 == railIRNoVal || a1 == railIRNoVal || cond == railIRNoVal {
						continue
					}
					if a0 == a1 {
						recordCopy(nid, a0)
						continue
					}
					if f.nodes[a0].op == irConstI32 && f.nodes[a1].op == irConstI32 {
						c0, c1 := uint32(f.nodes[a0].imm64), uint32(f.nodes[a1].imm64)
						if c0 == c1 {
							nd.op = irConstI32
							nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
							nd.imm64 = uint64(c0)
							nd.remat = true
							changed = true
							continue
						} else if c0 == 1 && c1 == 0 && isBool[cond] {
							recordCopy(nid, cond)
							continue
						} else if c0 == 0 && c1 == 1 {
							nd.op = irI32Eqz
							nd.arg0 = cond
							nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
							isBool[nid] = true
							changed = true
							continue
						}
					}
					if isBool[cond] {
						if ((f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 0) || a1 == cond) && isBool[a0] {
							nd.op = irI32And
							nd.arg0, nd.arg1, nd.arg2 = a0, cond, railIRNoVal
							isBool[nid] = true
							changed = true
						} else if ((f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 1) || a0 == cond) && isBool[a1] {
							nd.op = irI32Or
							nd.arg0, nd.arg1, nd.arg2 = a1, cond, railIRNoVal
							isBool[nid] = true
							changed = true
						} else if f.nodes[cond].op == irI32Eqz && f.nodes[cond].arg0 != railIRNoVal {
							x := resolveCopy(f.nodes[cond].arg0)
							if x != railIRNoVal {
								isNeZero := func(v uint16) bool {
									vn := &f.nodes[v]
									if vn.op != irI32Ne || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
										return false
									}
									va, vb := resolveCopy(vn.arg0), resolveCopy(vn.arg1)
									return (va == x && f.nodes[vb].op == irConstI32 && f.nodes[vb].imm64 == 0) ||
										(vb == x && f.nodes[va].op == irConstI32 && f.nodes[va].imm64 == 0)
								}
								if isBool[x] && isBool[a1] && ((f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 0) || a0 == x) {
									nd.op = irI32And
									nd.arg0, nd.arg1, nd.arg2 = x, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isBool[x] && isBool[a0] && ((f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 1) || a1 == x) {
									nd.op = irI32Or
									nd.arg0, nd.arg1, nd.arg2 = a0, x, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isNeZero(a0) && isBool[a1] {
									nd.op = irI32And
									nd.arg0, nd.arg1, nd.arg2 = a0, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isNeZero(a1) && isBool[a0] {
									nd.op = irI32Or
									nd.arg0, nd.arg1, nd.arg2 = a0, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								}
							}
						}
					}
				case irI32Eq:
					a0, a1 := resolveCopy(nd.arg0), resolveCopy(nd.arg1)
					if a0 != railIRNoVal && a1 != railIRNoVal {
						var x uint16 = railIRNoVal
						var k uint32
						if f.nodes[a1].op == irConstI32 {
							x, k = a0, uint32(f.nodes[a1].imm64)
						} else if f.nodes[a0].op == irConstI32 {
							x, k = a1, uint32(f.nodes[a0].imm64)
						}
						if x != railIRNoVal {
							if k == 1 && isBool[x] {
								recordCopy(nid, x)
							} else if k == 0 {
								nd.op = irI32Eqz
								nd.arg0 = x
								nd.arg1 = railIRNoVal
								changed = true
							}
						}
					}
				case irI32Ne:
					a0, a1 := resolveCopy(nd.arg0), resolveCopy(nd.arg1)
					if a0 != railIRNoVal && a1 != railIRNoVal {
						var x uint16 = railIRNoVal
						var k uint32
						if f.nodes[a1].op == irConstI32 {
							x, k = a0, uint32(f.nodes[a1].imm64)
						} else if f.nodes[a0].op == irConstI32 {
							x, k = a1, uint32(f.nodes[a0].imm64)
						}
						if x != railIRNoVal && isBool[x] {
							if k == 0 {
								recordCopy(nid, x)
							} else if k == 1 {
								nd.op = irI32Eqz
								nd.arg0 = x
								nd.arg1 = railIRNoVal
								changed = true
							}
						}
					}
				case irI32Eqz:
					a0 := resolveCopy(nd.arg0)
					if a0 != railIRNoVal && !f.nodes[a0].dead && f.nodes[a0].op == irI32Eqz {
						inner := resolveCopy(f.nodes[a0].arg0)
						if inner != railIRNoVal && isBool[inner] {
							recordCopy(nid, inner)
						}
					}
				}
			}
		}
		if len(copyRemap) > 0 {
			for _, bid := range f.rpo {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					b.termCond = resolveCopy(b.termCond)
				}
				for _, pid := range b.phis {
					if f.nodes[pid].dead {
						continue
					}
					p := &f.phis[f.nodes[pid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						idx := p.inStart + uint32(k)
						f.phiInputs[idx].val = resolveCopy(f.phiInputs[idx].val)
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect:
						for k := uint16(0); k < nd.arg1; k++ {
							f.extraArgs[nd.arg0+k] = resolveCopy(f.extraArgs[nd.arg0+k])
						}
					case irSelect, irMemCopy, irMemFill:
						nd.arg0 = resolveCopy(nd.arg0)
						nd.arg1 = resolveCopy(nd.arg1)
						nd.arg2 = resolveCopy(nd.arg2)
					case irLoad:
						nd.arg0 = resolveCopy(nd.arg0)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = resolveCopy(nd.arg2)
						}
					case irStore:
						nd.arg0 = resolveCopy(nd.arg0)
						nd.arg1 = resolveCopy(nd.arg1)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = resolveCopy(nd.arg2)
						}
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
					default:
						nd.arg0 = resolveCopy(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irGlobalSet && nd.op != irSpillGap {
							nd.arg1 = resolveCopy(nd.arg1)
						}
					}
				}
			}
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 || b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock {
			continue
		}
		tc := &f.nodes[b.termCond]
		if !tc.dead {
			var sel *irNode
			var cmpOp irOp
			var cmpK uint32
			if tc.op == irSelect {
				sel = tc
			} else if tc.op == irI32Eqz && tc.arg0 != railIRNoVal && !f.nodes[tc.arg0].dead && f.nodes[tc.arg0].op == irSelect {
				sel = &f.nodes[tc.arg0]
				cmpOp = irI32Eqz
			} else if (tc.op == irI32Eq || tc.op == irI32Ne) && tc.arg0 != railIRNoVal && tc.arg1 != railIRNoVal {
				if !f.nodes[tc.arg0].dead && f.nodes[tc.arg0].op == irSelect && f.nodes[tc.arg1].op == irConstI32 {
					sel = &f.nodes[tc.arg0]
					cmpOp = tc.op
					cmpK = uint32(f.nodes[tc.arg1].imm64)
				} else if !f.nodes[tc.arg1].dead && f.nodes[tc.arg1].op == irSelect && f.nodes[tc.arg0].op == irConstI32 {
					sel = &f.nodes[tc.arg1]
					cmpOp = tc.op
					cmpK = uint32(f.nodes[tc.arg0].imm64)
				}
			}
			if sel != nil && sel.arg0 != railIRNoVal && sel.arg1 != railIRNoVal && sel.arg2 != railIRNoVal &&
				f.nodes[sel.arg0].op == irConstI32 && f.nodes[sel.arg1].op == irConstI32 &&
				!f.nodes[sel.arg2].dead && f.nodes[sel.arg2].typ == mtI32 {
				cT := uint32(f.nodes[sel.arg0].imm64)
				cF := uint32(f.nodes[sel.arg1].imm64)
				eval := func(v uint32) bool {
					switch cmpOp {
					case 0:
						return v != 0
					case irI32Eqz:
						return v == 0
					case irI32Eq:
						return v == cmpK
					case irI32Ne:
						return v != cmpK
					}
					return false
				}
				tRes := eval(cT)
				fRes := eval(cF)
				if tRes && !fRes {
					b.termCond = sel.arg2
					changed = true
				} else if !tRes && fRes {
					b.termCond = sel.arg2
					b.succ0, b.succ1 = b.succ1, b.succ0
					changed = true
				}
			}
		}

		cond := b.termCond
		if cond == railIRNoVal || f.nodes[cond].dead {
			continue
		}
		matchCondRel := func(sc, bc uint16) (same, inv bool) {
			if sc == bc {
				return true, false
			}
			if sc == railIRNoVal || bc == railIRNoVal || int(sc) >= len(f.nodes) || int(bc) >= len(f.nodes) {
				return false, false
			}
			sn, bn := &f.nodes[sc], &f.nodes[bc]
			if sn.dead || bn.dead {
				return false, false
			}
			if (sn.op == irI32Eqz && sn.arg0 == bc) || (bn.op == irI32Eqz && bn.arg0 == sc) {
				return false, true
			}
			swapCmp := func(op irOp) irOp {
				switch op {
				case irI32LtS:
					return irI32GtS
				case irI32GtS:
					return irI32LtS
				case irI32LeS:
					return irI32GeS
				case irI32GeS:
					return irI32LeS
				case irI32LtU:
					return irI32GtU
				case irI32GtU:
					return irI32LtU
				case irI32LeU:
					return irI32GeU
				case irI32GeU:
					return irI32LeU
				case irI64LtS:
					return irI64GtS
				case irI64GtS:
					return irI64LtS
				case irI64LeS:
					return irI64GeS
				case irI64GeS:
					return irI64LeS
				case irI64LtU:
					return irI64GtU
				case irI64GtU:
					return irI64LtU
				case irI64LeU:
					return irI64GeU
				case irI64GeU:
					return irI64LeU
				}
				return op
			}
			if sn.op >= irI32Eq && sn.op <= irI64GeU && bn.op >= irI32Eq && bn.op <= irI64GeU {
				sameArgs := sn.arg0 == bn.arg0 && sn.arg1 == bn.arg1
				swapArgs := sn.arg0 == bn.arg1 && sn.arg1 == bn.arg0
				if sameArgs {
					if sn.op == bn.op {
						return true, false
					}
					if invertIntCmpOp(sn.op) == bn.op {
						return false, true
					}
				} else if swapArgs {
					sop := swapCmp(sn.op)
					if sop == bn.op {
						return true, false
					}
					if invertIntCmpOp(sop) == bn.op {
						return false, true
					}
				}
			}
			// Canonicalize integer constant comparisons (including ±1 equivalent
			// bounds like `x <s 1` vs `!(x >s 0)` and `eqz(x)` vs `x <u 1`).
			type canonCmp struct {
				ok     bool
				is64   bool
				domain uint8 // 1: eq(bound), 2: lt_s(bound), 3: lt_u(bound)
				neg    bool
				lhs    uint16
				bound  uint64
			}
			canon := func(n *irNode) canonCmp {
				if n.op == irI32Eqz && n.arg0 != railIRNoVal {
					return canonCmp{ok: true, is64: false, domain: 1, neg: false, lhs: n.arg0, bound: 0}
				}
				if n.op == irI64Eqz && n.arg0 != railIRNoVal {
					return canonCmp{ok: true, is64: true, domain: 1, neg: false, lhs: n.arg0, bound: 0}
				}
				if n.op < irI32Eq || n.op > irI64GeU || n.arg0 == railIRNoVal || n.arg1 == railIRNoVal {
					return canonCmp{}
				}
				is64 := n.op >= irI64Eq
				constOp := irConstI32
				if is64 {
					constOp = irConstI64
				}
				op := n.op
				lhs := n.arg0
				var k uint64
				if f.nodes[n.arg1].op == constOp {
					k = f.nodes[n.arg1].imm64
				} else if f.nodes[n.arg0].op == constOp {
					lhs = n.arg1
					k = f.nodes[n.arg0].imm64
					op = swapCmp(op)
				} else {
					return canonCmp{}
				}
				if !is64 {
					k = uint64(uint32(k))
				}
				switch op {
				case irI32Eq, irI64Eq:
					return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: k}
				case irI32Ne, irI64Ne:
					return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: k}
				case irI32LtS, irI32GeS, irI32LeS, irI32GtS:
					ks := int64(int32(k))
					const minS, maxS = -1 << 31, 1<<31 - 1
					switch op {
					case irI32LtS:
						if ks > minS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: false, lhs: lhs, bound: uint64(ks)}
						}
					case irI32GeS:
						if ks > minS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: true, lhs: lhs, bound: uint64(ks)}
						}
					case irI32LeS:
						if ks < maxS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: false, lhs: lhs, bound: uint64(ks + 1)}
						}
					case irI32GtS:
						if ks < maxS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: true, lhs: lhs, bound: uint64(ks + 1)}
						}
					}
				case irI64LtS, irI64GeS, irI64LeS, irI64GtS:
					ks := int64(k)
					const minS, maxS = -1 << 63, 1<<63 - 1
					switch op {
					case irI64LtS:
						if ks > minS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: false, lhs: lhs, bound: uint64(ks)}
						}
					case irI64GeS:
						if ks > minS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: true, lhs: lhs, bound: uint64(ks)}
						}
					case irI64LeS:
						if ks < maxS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: false, lhs: lhs, bound: uint64(ks + 1)}
						}
					case irI64GtS:
						if ks < maxS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: true, lhs: lhs, bound: uint64(ks + 1)}
						}
					}
				case irI32LtU, irI32GeU, irI32LeU, irI32GtU, irI64LtU, irI64GeU, irI64LeU, irI64GtU:
					maxU := ^uint64(0)
					if !is64 {
						maxU = 0xffffffff
					}
					switch op {
					case irI32LtU, irI64LtU:
						if k == 1 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: 0}
						} else if k > 1 {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: false, lhs: lhs, bound: k}
						}
					case irI32GeU, irI64GeU:
						if k == 1 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: 0}
						} else if k > 1 {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: true, lhs: lhs, bound: k}
						}
					case irI32LeU, irI64LeU:
						if k == 0 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: 0}
						} else if k < maxU {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: false, lhs: lhs, bound: k + 1}
						}
					case irI32GtU, irI64GtU:
						if k == 0 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: 0}
						} else if k < maxU {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: true, lhs: lhs, bound: k + 1}
						}
					}
				}
				return canonCmp{}
			}
			cs, cb := canon(sn), canon(bn)
			if cs.ok && cb.ok && cs.is64 == cb.is64 && cs.domain == cb.domain && cs.lhs == cb.lhs && cs.bound == cb.bound {
				if cs.neg == cb.neg {
					return true, false
				}
				return false, true
			}
			return false, false
		}
		for side := 0; side < 2; side++ {
			succID := b.succ0
			isTrue := true
			if side == 1 {
				succID = b.succ1
				isTrue = false
			}
			if succID == railIRNoBlock {
				continue
			}
			sb := &f.blocks[succID]
			for _, pnid := range sb.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := &f.phiInputs[pd.inStart+uint32(k)]
					if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < len(f.nodes) {
						vn := &f.nodes[inp.val]
						if !vn.dead && vn.op == irSelect {
							if same, inv := matchCondRel(vn.arg2, cond); same || inv {
								pickTrue := isTrue
								if inv {
									pickTrue = !pickTrue
								}
								if pickTrue {
									inp.val = vn.arg0
								} else {
									inp.val = vn.arg1
								}
								changed = true
							}
						}
					}
				}
			}
			if succID != bid && len(sb.preds) == 1 && sb.preds[0] == bid {
				spec := func(v uint16) uint16 {
					if v != railIRNoVal && int(v) < len(f.nodes) {
						vn := &f.nodes[v]
						if !vn.dead && vn.op == irSelect {
							if same, inv := matchCondRel(vn.arg2, cond); same || inv {
								changed = true
								pickTrue := isTrue
								if inv {
									pickTrue = !pickTrue
								}
								if pickTrue {
									return vn.arg0
								}
								return vn.arg1
							}
						}
					}
					return v
				}
				if sb.termCond != railIRNoVal {
					sb.termCond = spec(sb.termCond)
				}
				for _, nid := range sb.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && nd.op != irPhi && !nd.op.isConst() {
						f.remapNodeArgs(nd, spec)
					}
				}
				for s2i := 0; s2i < 2; s2i++ {
					s2 := sb.succ0
					if s2i == 1 {
						s2 = sb.succ1
					}
					if s2 == railIRNoBlock || (s2i == 1 && s2 == sb.succ0) {
						continue
					}
					s2b := &f.blocks[s2]
					for _, pnid := range s2b.phis {
						pnd := &f.nodes[pnid]
						if pnd.dead || pnd.op != irPhi {
							continue
						}
						pd := &f.phis[pnd.arg0]
						for k := uint16(0); k < pd.inCount; k++ {
							inp := &f.phiInputs[pd.inStart+uint32(k)]
							if inp.pred == succID {
								inp.val = spec(inp.val)
							}
						}
					}
				}
			}
		}
	}
	return changed
}

func (f *irFunc) ifConvertDiamonds(allowCondStore bool) bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 {
		return false
	}
	isPureSpeculable := func(nd *irNode) bool {
		if nd.op.isConst() {
			return true
		}
		if !nd.op.isPure() {
			// Power-of-2 constant div/rem can never trap and lowers to cheap shifts.
			switch nd.op {
			case irI32DivS, irI32DivU, irI32RemS, irI32RemU:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
					d := int32(f.nodes[nd.arg1].imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			case irI64DivS, irI64DivU, irI64RemS, irI64RemU:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
					d := int64(f.nodes[nd.arg1].imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			}
			return false
		}
		switch nd.op {
		case irParam, irPhi, irNop, irHostBase, irHostConstBase,
			irF32Div, irF64Div, irF32Sqrt, irF64Sqrt:
			return false
		}
		return true
	}
	anyChanged := false
	for pass := 0; pass < 8; pass++ {
		changed := false
		deadBlk := make([]bool, len(f.blocks))
		for _, headID := range f.rpo {
			if deadBlk[headID] {
				continue
			}
			head := &f.blocks[headID]
			if head.term != irTermBranch || head.termCond == railIRNoVal ||
				head.succ0 == railIRNoBlock || head.succ1 == railIRNoBlock ||
				head.succ0 == head.succ1 || head.succ0 == headID || head.succ1 == headID {
				continue
			}
			if f.nodes[head.termCond].typ != mtI32 {
				continue
			}
			isPureArm := func(armID, mergeID uint16, oneArm bool) (bool, int) {
				if deadBlk[armID] {
					return false, 0
				}
				arm := &f.blocks[armID]
				if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || len(arm.phis) != 0 {
					return false, 0
				}
				if arm.term != irTermJump || arm.succ0 != mergeID {
					return false, 0
				}
				cost := 0
				selectChainOnly := true
				for _, nid := range arm.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					if !isPureSpeculable(nd) {
						return false, 0
					}
					if !nd.op.isConst() && nd.op != irCopy {
						opCost := 1
						switch nd.op {
						case irF32Div, irF64Div, irF32Sqrt, irF64Sqrt, irF32Min, irF32Max, irF64Min, irF64Max:
							opCost = 10
						case irI32Mul, irI64Mul, irF32Add, irF32Sub, irF32Mul, irF64Add, irF64Sub, irF64Mul:
							if oneArm {
								opCost = 2
							}
						}
						if nd.op != irSelect && !nd.op.isCompare() &&
							nd.op != irI32And && nd.op != irI32Or && nd.op != irI32Xor && nd.op != irI32Eqz {
							selectChainOnly = false
						}
						cost += opCost
						maxC := 5
						if head.loopDepth > 0 {
							maxC = 8
						}
						if selectChainOnly && (!oneArm || head.loopDepth > 0) {
							maxC = 20
						}
						if cost > maxC {
							return false, 0
						}
					}
				}
				return true, cost
			}

			var thenID, elseID, mergeID uint16 = railIRNoBlock, railIRNoBlock, railIRNoBlock
			twoArm := false
			condTrueIsThen := true
			var condStoreID, condStoreOldLoad uint16 = railIRNoVal, railIRNoVal
			condStoreKeepOld := false
			var dualLoad0, dualLoad1 uint16 = railIRNoVal, railIRNoVal

			hasPred := func(m *irBlock, p uint16) bool {
				for _, x := range m.preds {
					if x == p {
						return true
					}
				}
				return false
			}
			s0, s1 := head.succ0, head.succ1
			b0, b1 := &f.blocks[s0], &f.blocks[s1]
			// Case 1: 2-arm diamond (head -> s0 -> M, head -> s1 -> M), including when M has >2 preds!
			if b0.term == irTermJump && b1.term == irTermJump && b0.succ0 == b1.succ0 && b0.succ0 != railIRNoBlock {
				mID := b0.succ0
				if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
					m := &f.blocks[mID]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPred(m, s0) && hasPred(m, s1) && (len(m.preds) == 2 || !hasPred(m, headID)) {
						ok0, c0 := isPureArm(s0, mID, false)
						ok1, c1 := isPureArm(s1, mID, false)
						maxSum := 6
						if c0 > 5 || c1 > 5 {
							maxSum = 22
						}
						if ok0 && ok1 && c0+c1 <= maxSum {
							thenID, elseID, mergeID = s0, s1, mID
							twoArm = true
						}
					}
					// Case 1b: 2-arm dual-load diamond (`if c { *p0 } else { *p1 }` -> `*select(p0, p1, c)`).
					if mergeID == railIRNoBlock && len(f.nodes)+4 < railIRMaxNodes &&
						(!m.isLoopHdr || (len(m.preds) > 2 && head.loopDepth >= m.loopDepth)) &&
						len(m.preds) >= 2 && hasPred(m, s0) && hasPred(m, s1) && (len(m.preds) == 2 || !hasPred(m, headID)) {
						matchDualLoadArm := func(armID uint16) (uint16, int, bool) {
							if deadBlk[armID] {
								return railIRNoVal, 0, false
							}
							arm := &f.blocks[armID]
							if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || len(arm.phis) != 0 ||
								arm.term != irTermJump || arm.succ0 != mID {
								return railIRNoVal, 0, false
							}
							ldID := uint16(railIRNoVal)
							cost := 0
							for _, nid := range arm.nodes {
								nd := &f.nodes[nid]
								if nd.dead {
									continue
								}
								if nd.op == irLoad {
									if ldID != railIRNoVal || (nd.sub&irMemFlagMask) != 0 ||
										nd.arg0 == railIRNoVal || int(nd.arg0) >= len(f.nodes) || f.nodes[nd.arg0].typ != mtI32 {
										return railIRNoVal, 0, false
									}
									ldID = nid
									continue
								}
								if !isPureSpeculable(nd) {
									return railIRNoVal, 0, false
								}
								if ldID != railIRNoVal && (nd.arg0 == ldID || nd.arg1 == ldID || nd.arg2 == ldID) {
									return railIRNoVal, 0, false
								}
								if !nd.op.isConst() {
									cost++
									if cost > 4 {
										return railIRNoVal, 0, false
									}
								}
							}
							return ldID, cost, ldID != railIRNoVal
						}
						if ld0, c0, ok0 := matchDualLoadArm(s0); ok0 {
							if ld1, c1, ok1 := matchDualLoadArm(s1); ok1 && c0+c1 <= 6 {
								n0, n1 := &f.nodes[ld0], &f.nodes[ld1]
								if n0.sub == n1.sub && n0.imm32 == n1.imm32 && n0.typ == n1.typ {
									thenID, elseID, mergeID, twoArm = s0, s1, mID, true
									dualLoad0, dualLoad1 = ld0, ld1
								}
							}
						}
					}
				}
			}
			// Case 2: 1-arm triangle (head -> arm -> M, head -> M), including when M has >2 preds!
			if mergeID == railIRNoBlock {
				maxOneArm := 3
				if head.loopDepth > 0 {
					maxOneArm = 20 // non-select-chain arms are already capped at 6 in isPureArm
				}
				if b0.term == irTermJump && b0.succ0 == s1 && !deadBlk[s1] {
					m := &f.blocks[s1]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPred(m, headID) && hasPred(m, s0) {
						if ok0, c0 := isPureArm(s0, s1, true); ok0 && c0 <= maxOneArm {
							thenID, mergeID, condTrueIsThen = s0, s1, true
						}
					}
				} else if b1.term == irTermJump && b1.succ0 == s0 && !deadBlk[s0] {
					m := &f.blocks[s0]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPred(m, headID) && hasPred(m, s1) {
						if ok1, c1 := isPureArm(s1, s0, true); ok1 && c1 <= maxOneArm {
							thenID, mergeID, condTrueIsThen = s1, s0, false
						}
					}
				}
			}
			// Case 3: Conditional store after unconditional load of the exact same
			// address & width in head (`old = *p; if (c) *p = v` -> `*p = select(v, old, c)`).
			// Safe in single-threaded Wasm (non-shared memory): the preceding load
			// already proved `*p` is in-bounds and writable.
			if mergeID == railIRNoBlock && allowCondStore && len(f.nodes)+2 < railIRMaxNodes {
				matchCondStoreArm := func(armID, mID uint16) (uint16, uint16, bool, bool) {
					if deadBlk[armID] {
						return railIRNoVal, railIRNoVal, false, false
					}
					arm := &f.blocks[armID]
					if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || len(arm.phis) != 0 ||
						arm.term != irTermJump || arm.succ0 != mID {
						return railIRNoVal, railIRNoVal, false, false
					}
					stID := uint16(railIRNoVal)
					pureCost := 0
					for _, nid := range arm.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() || nd.op == irNop {
							continue
						}
						if nd.op == irStore {
							if stID != railIRNoVal || nd.arg1 == railIRNoVal || (nd.sub&irMemFlagMask) != 0 {
								return railIRNoVal, railIRNoVal, false, false
							}
							switch nd.sub {
							case irMemI32, irMemI64, irMemF32, irMemF64:
							default:
								return railIRNoVal, railIRNoVal, false, false
							}
							stID = nid
							continue
						}
						if !isPureSpeculable(nd) {
							return railIRNoVal, railIRNoVal, false, false
						}
						pureCost++
						if pureCost > 4 {
							return railIRNoVal, railIRNoVal, false, false
						}
					}
					if stID == railIRNoVal {
						return railIRNoVal, railIRNoVal, false, false
					}
					var sameAddrExpr func(a, b uint16, depth int) bool
					sameAddrExpr = func(a, b uint16, depth int) bool {
						if a == b {
							return true
						}
						if depth <= 0 || a == railIRNoVal || b == railIRNoVal || int(a) >= len(f.nodes) || int(b) >= len(f.nodes) {
							return false
						}
						na, nb := &f.nodes[a], &f.nodes[b]
						if na.dead || nb.dead || na.op != nb.op {
							return false
						}
						switch na.op {
						case irConstI32:
							return uint32(na.imm64) == uint32(nb.imm64)
						case irConstI64:
							return na.imm64 == nb.imm64
						case irCopy:
							return sameAddrExpr(na.arg0, nb.arg0, depth-1)
						case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor:
							return (sameAddrExpr(na.arg0, nb.arg0, depth-1) && sameAddrExpr(na.arg1, nb.arg1, depth-1)) ||
								(sameAddrExpr(na.arg0, nb.arg1, depth-1) && sameAddrExpr(na.arg1, nb.arg0, depth-1))
						case irI32Sub, irI32Shl, irI32ShrU, irI32ShrS:
							return sameAddrExpr(na.arg0, nb.arg0, depth-1) && sameAddrExpr(na.arg1, nb.arg1, depth-1)
						}
						return false
					}
					st := &f.nodes[stID]
					// Skip if-converting conditional stores to indirect/scattered addresses
					// (e.g. DP/graph updates `if (cand < dp[next[i]]) dp[next[i]] = cand`)
					// where the address depends on an in-loop load: those loops cannot be
					// vectorized and unconditional stores trigger store-to-load forwarding
					// stalls whenever indices repeat.
					if head.loopDepth > 0 {
						var addrUsesLoad func(v uint16, depth int) bool
						addrUsesLoad = func(v uint16, depth int) bool {
							if depth <= 0 || v == railIRNoVal || int(v) >= len(f.nodes) {
								return false
							}
							an := &f.nodes[v]
							if an.dead || an.op.isConst() || f.blocks[an.block].loopDepth < head.loopDepth {
								return false
							}
							if an.op == irLoad {
								return true
							}
							if an.op == irPhi {
								return false
							}
							return addrUsesLoad(an.arg0, depth-1) || addrUsesLoad(an.arg1, depth-1)
						}
						if addrUsesLoad(st.arg0, 5) {
							return railIRNoVal, railIRNoVal, false, false
						}
					}
					wantTyp := f.nodes[st.arg1].typ
					// Scan head backward for either:
					// (a) an unconditional irLoad of the exact same address/width (no intervening stores/calls), or
					// (b) an unconditional irStore of the exact same address/width (no intervening loads/stores/calls),
					//     converting `store(p, v0); if (c) store(p, v1)` -> `store(p, select(v1, v0, c))`!
					stSz := uint32(irMemSizeBytes(st.sub &^ irMemFlagMask))
					unwrapAddr := func(v uint16) (uint16, uint32) {
						if v == railIRNoVal || int(v) >= len(f.nodes) {
							return v, 0
						}
						an := &f.nodes[v]
						if an.dead {
							return v, 0
						}
						if an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
							if f.nodes[an.arg1].op == irConstI32 {
								return an.arg0, uint32(f.nodes[an.arg1].imm64)
							}
							if f.nodes[an.arg0].op == irConstI32 {
								return an.arg1, uint32(f.nodes[an.arg0].imm64)
							}
						} else if an.op == irI32Sub && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI32 {
							return an.arg0, -uint32(f.nodes[an.arg1].imm64)
						}
						return v, 0
					}
					stBase, stAdd := unwrapAddr(st.arg0)
					stCanonOff := stAdd + st.imm32
					isDisjointFromSt := func(hnd *irNode) bool {
						if (hnd.sub & irMemFlagMask) != 0 {
							return false
						}
						hSz := uint32(irMemSizeBytes(hnd.sub &^ irMemFlagMask))
						hBase, hAdd := unwrapAddr(hnd.arg0)
						if hBase == stBase {
							hCanonOff := hAdd + hnd.imm32
							return (stCanonOff-hCanonOff) >= hSz && (hCanonOff-stCanonOff) >= stSz
						}
						return false
					}
					seenAliasingLoad := false
					for hi := len(head.nodes) - 1; hi >= 0; hi-- {
						hnid := head.nodes[hi]
						hnd := &f.nodes[hnid]
						if hnd.dead || hnd.op.isConst() || hnd.op == irNop {
							continue
						}
						if hnd.op == irLoad {
							if hnd.imm32 == st.imm32 && hnd.sub == st.sub && hnd.typ == wantTyp && sameAddrExpr(hnd.arg0, st.arg0, 3) {
								st.arg0 = hnd.arg0
								return stID, hnid, false, true
							}
							if !isDisjointFromSt(hnd) {
								seenAliasingLoad = true
							}
							continue
						}
						if hnd.op == irStore {
							if hnd.imm32 == st.imm32 && hnd.sub == st.sub &&
								hnd.arg1 != railIRNoVal && f.nodes[hnd.arg1].typ == wantTyp && sameAddrExpr(hnd.arg0, st.arg0, 3) {
								st.arg0 = hnd.arg0
								return stID, hnid, seenAliasingLoad, true
							}
							if isDisjointFromSt(hnd) {
								continue
							}
							break
						}
						if !hnd.op.isPure() {
							break
						}
					}
					return railIRNoVal, railIRNoVal, false, false
				}
				isEmptyArm := func(armID, mID uint16) bool {
					if deadBlk[armID] {
						return false
					}
					arm := &f.blocks[armID]
					if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || len(arm.phis) != 0 ||
						arm.term != irTermJump || arm.succ0 != mID {
						return false
					}
					for _, nid := range arm.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && !nd.op.isConst() && nd.op != irNop {
							return false
						}
					}
					return true
				}
				hasNoLivePhis := func(m *irBlock) bool {
					for _, pnid := range m.phis {
						if !f.nodes[pnid].dead {
							return false
						}
					}
					return true
				}
				if b0.term == irTermJump && b1.term == irTermJump && b0.succ0 == b1.succ0 && b0.succ0 != railIRNoBlock {
					mID := b0.succ0
					if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
						m := &f.blocks[mID]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, s0) && hasPred(m, s1) && hasNoLivePhis(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, mID); okS && isEmptyArm(s1, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else if stID, oldID, keepOld, okS := matchCondStoreArm(s1, mID); okS && isEmptyArm(s0, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s1, s0, mID, true, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else {
								// Case 3b: 2-arm same-address store diamond (`if (c) *p = v0 else *p = v1` -> `*p = select(v0, v1, c)`).
								// 100% sound with zero speculation or aliasing assumptions: both arms write *p unconditionally.
								matchSingleStoreArm := func(armID uint16) (uint16, bool) {
									if deadBlk[armID] {
										return railIRNoVal, false
									}
									arm := &f.blocks[armID]
									if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || len(arm.phis) != 0 ||
										arm.term != irTermJump || arm.succ0 != mID {
										return railIRNoVal, false
									}
									stID := uint16(railIRNoVal)
									pureCost := 0
									for _, nid := range arm.nodes {
										nd := &f.nodes[nid]
										if nd.dead || nd.op.isConst() || nd.op == irNop {
											continue
										}
										if nd.op == irStore {
											if stID != railIRNoVal || nd.arg1 == railIRNoVal || (nd.sub&irMemFlagMask) != 0 {
												return railIRNoVal, false
											}
											switch nd.sub {
											case irMemI32, irMemI64, irMemF32, irMemF64:
											default:
												return railIRNoVal, false
											}
											stID = nid
											continue
										}
										if !isPureSpeculable(nd) {
											return railIRNoVal, false
										}
										pureCost++
										if pureCost > 4 {
											return railIRNoVal, false
										}
									}
									return stID, stID != railIRNoVal
								}
								if st0, ok0 := matchSingleStoreArm(s0); ok0 {
									if st1, ok1 := matchSingleStoreArm(s1); ok1 {
										n0, n1 := &f.nodes[st0], &f.nodes[st1]
										var sameAddr func(a, b uint16, depth int) bool
										sameAddr = func(a, b uint16, depth int) bool {
											if a == b {
												return true
											}
											if depth <= 0 || a == railIRNoVal || b == railIRNoVal || int(a) >= len(f.nodes) || int(b) >= len(f.nodes) {
												return false
											}
											na, nb := &f.nodes[a], &f.nodes[b]
											if na.dead || nb.dead || na.op != nb.op {
												return false
											}
											switch na.op {
											case irConstI32:
												return uint32(na.imm64) == uint32(nb.imm64)
											case irConstI64:
												return na.imm64 == nb.imm64
											case irCopy:
												return sameAddr(na.arg0, nb.arg0, depth-1)
											case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor:
												return (sameAddr(na.arg0, nb.arg0, depth-1) && sameAddr(na.arg1, nb.arg1, depth-1)) ||
													(sameAddr(na.arg0, nb.arg1, depth-1) && sameAddr(na.arg1, nb.arg0, depth-1))
											case irI32Sub, irI32Shl, irI32ShrU, irI32ShrS:
												return sameAddr(na.arg0, nb.arg0, depth-1) && sameAddr(na.arg1, nb.arg1, depth-1)
											}
											return false
										}
										if n0.sub == n1.sub && n0.imm32 == n1.imm32 &&
											f.nodes[n0.arg1].typ == f.nodes[n1.arg1].typ &&
											sameAddr(n0.arg0, n1.arg0, 4) {
											thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
											condStoreID, condStoreOldLoad = st0, st1
										}
									}
								}
							}
						}
					}
				}
				if mergeID == railIRNoBlock {
					if b0.term == irTermJump && b0.succ0 == s1 && !deadBlk[s1] {
						m := &f.blocks[s1]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, headID) && hasPred(m, s0) && hasNoLivePhis(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, s1); okS {
								thenID, mergeID, condTrueIsThen = s0, s1, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					} else if b1.term == irTermJump && b1.succ0 == s0 && !deadBlk[s0] {
						m := &f.blocks[s0]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, headID) && hasPred(m, s1) && hasNoLivePhis(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s1, s0); okS {
								thenID, mergeID, condTrueIsThen = s1, s0, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					}
				}
			}
			if mergeID == railIRNoBlock {
				hasLivePhi := func(b *irBlock) bool {
					for _, pnid := range b.phis {
						if !f.nodes[pnid].dead {
							return true
						}
					}
					return false
				}
				if f.tryIfConvertSemiDiamond(headID, s0, s1, deadBlk, hasLivePhi, isPureSpeculable, isPureArm) {
					changed = true
				}
				continue
			}
			mBlk := &f.blocks[mergeID]
			multiPred := len(mBlk.preds) > 2
			livePhis := 0
			okPhis := true
			for _, pnid := range mBlk.phis {
				if f.nodes[pnid].dead {
					continue
				}
				livePhis++
				if livePhis > 4 {
					okPhis = false
					break
				}
				p := &f.phis[f.nodes[pnid].arg0]
				if int(p.inCount) != len(mBlk.preds) {
					okPhis = false
					break
				}
			}
			if !okPhis || (multiPred && len(f.nodes)+livePhis+4 >= railIRMaxNodes) {
				continue
			}

			if !multiPred {
				succHasHead := func(s uint16) bool {
					if s == railIRNoBlock {
						return false
					}
					for _, p := range f.blocks[s].preds {
						if p == headID {
							return true
						}
					}
					return false
				}
				badSucc := false
				switch mBlk.term {
				case irTermJump:
					badSucc = succHasHead(mBlk.succ0)
				case irTermBranch:
					badSucc = succHasHead(mBlk.succ0) || succHasHead(mBlk.succ1)
				case irTermBrTable:
					if succHasHead(mBlk.succ0) {
						badSucc = true
					}
					for k := uint32(0); k < mBlk.tableCount && !badSucc; k++ {
						if succHasHead(f.tableTargets[mBlk.tableStart+k]) {
							badSucc = true
						}
					}
				}
				if badSucc {
					continue
				}
			}

			// 1. Move pure arm nodes into headBlk (and rewrite conditional store to select+store).
			condID := head.termCond
			for _, nid := range f.blocks[thenID].nodes {
				if f.nodes[nid].dead || nid == dualLoad0 || nid == dualLoad1 {
					continue
				}
				if nid == condStoreID {
					continue
				}
				f.nodes[nid].block = headID
				head.nodes = append(head.nodes, nid)
			}
			f.blocks[thenID].nodes = f.blocks[thenID].nodes[:0]
			if twoArm {
				for _, nid := range f.blocks[elseID].nodes {
					if !f.nodes[nid].dead && nid != dualLoad0 && nid != dualLoad1 && nid != condStoreOldLoad {
						f.nodes[nid].block = headID
						head.nodes = append(head.nodes, nid)
					}
				}
				f.blocks[elseID].nodes = f.blocks[elseID].nodes[:0]
			}
			if condStoreID != railIRNoVal {
				st := &f.nodes[condStoreID]
				oldVal := condStoreOldLoad
				if f.nodes[oldVal].op == irStore {
					if !condStoreKeepOld {
						f.nodes[oldVal].dead = true
					}
					oldVal = f.nodes[oldVal].arg1
				}
				tVal, fVal := st.arg1, oldVal
				if !condTrueIsThen {
					tVal, fVal = oldVal, st.arg1
				}
				selID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: f.nodes[tVal].typ,
					arg0: tVal, arg1: fVal, arg2: condID,
					block: headID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				head.nodes = append(head.nodes, selID)
				f.nodes[condStoreID].arg1 = selID
				f.nodes[condStoreID].block = headID
				head.nodes = append(head.nodes, condStoreID)
			}
			if dualLoad0 != railIRNoVal && dualLoad1 != railIRNoVal {
				selAddr := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: mtI32,
					arg0: f.nodes[dualLoad0].arg0, arg1: f.nodes[dualLoad1].arg0, arg2: condID,
					block: headID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				head.nodes = append(head.nodes, selAddr)
				f.nodes[dualLoad0].arg0 = selAddr
				f.nodes[dualLoad0].block = headID
				head.nodes = append(head.nodes, dualLoad0)
				f.nodes[dualLoad1].dead = true
				for _, pnid := range mBlk.phis {
					if f.nodes[pnid].dead {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						inp := &f.phiInputs[p.inStart+uint32(k)]
						if inp.val == dualLoad1 {
							inp.val = dualLoad0
						}
					}
				}
			}

			// 2. Rewrite each live Phi in mergeBlk into irSelect (or collapse 2 inputs for multiPred).
			truePred, falsePred := thenID, elseID
			if !twoArm {
				if condTrueIsThen {
					truePred, falsePred = thenID, headID
				} else {
					truePred, falsePred = headID, thenID
				}
			}
			if multiPred {
				for _, pnid := range mBlk.phis {
					pnd := &f.nodes[pnid]
					if pnd.dead {
						continue
					}
					p := &f.phis[pnd.arg0]
					var vTrue, vFalse uint16 = railIRNoVal, railIRNoVal
					for k := uint16(0); k < p.inCount; k++ {
						inp := f.phiInputs[p.inStart+uint32(k)]
						if inp.pred == truePred {
							vTrue = inp.val
						} else if inp.pred == falsePred {
							vFalse = inp.val
						}
					}
					selID := vTrue
					if vTrue != vFalse {
						selID = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op:       irSelect,
							typ:      pnd.typ,
							arg0:     vTrue,
							arg1:     vFalse,
							arg2:     condID,
							block:    headID,
							physReg:  regNone,
							homeSlot: railIRNoSlot,
						})
						head.nodes = append(head.nodes, selID)
					}
					// Replace truePred & falsePred entries with a single (headID, selID) entry.
					w := uint16(0)
					for k := uint16(0); k < p.inCount; k++ {
						inp := f.phiInputs[p.inStart+uint32(k)]
						if inp.pred == truePred || inp.pred == falsePred {
							continue
						}
						f.phiInputs[p.inStart+uint32(w)] = inp
						w++
					}
					f.phiInputs[p.inStart+uint32(w)] = irPhiInput{pred: headID, val: selID}
					p.inCount = w + 1
				}
				// Update mBlk.preds: remove truePred & falsePred, append headID.
				newPreds := mBlk.preds[:0]
				for _, p := range mBlk.preds {
					if p != truePred && p != falsePred {
						newPreds = append(newPreds, p)
					}
				}
				mBlk.preds = append(newPreds, headID)
				if mBlk.isLoopHdr && (mBlk.loopEndBlk == thenID || mBlk.loopEndBlk == elseID) {
					mBlk.loopEndBlk = headID
				}
				head.term = irTermJump
				head.termCond = railIRNoVal
				head.succ0 = mergeID
				head.succ1 = railIRNoBlock
				deadBlk[thenID] = true
				f.blocks[thenID].preds = f.blocks[thenID].preds[:0]
				f.blocks[thenID].term = irTermNone
				if twoArm {
					deadBlk[elseID] = true
					f.blocks[elseID].preds = f.blocks[elseID].preds[:0]
					f.blocks[elseID].term = irTermNone
				}
				changed = true
				continue
			}
			for _, pnid := range mBlk.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				p := &f.phis[pnd.arg0]
				var vTrue, vFalse uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == truePred {
						vTrue = inp.val
					} else if inp.pred == falsePred {
						vFalse = inp.val
					}
				}
				p.inCount = 0
				if vTrue == vFalse {
					pnd.op = irCopy
					pnd.arg0 = vTrue
					pnd.arg1 = railIRNoVal
					pnd.arg2 = railIRNoVal
				} else {
					pnd.op = irSelect
					pnd.arg0 = vTrue
					pnd.arg1 = vFalse
					pnd.arg2 = condID
				}
				pnd.block = headID
				head.nodes = append(head.nodes, pnid)
			}
			mBlk.phis = mBlk.phis[:0]

			// 3. Append mergeBlk's body and adopt its terminator.
			for _, nid := range mBlk.nodes {
				if !f.nodes[nid].dead {
					f.nodes[nid].block = headID
					head.nodes = append(head.nodes, nid)
				}
			}
			mBlk.nodes = mBlk.nodes[:0]
			head.term = mBlk.term
			head.termCond = mBlk.termCond
			head.succ0 = mBlk.succ0
			head.succ1 = mBlk.succ1
			head.tableStart = mBlk.tableStart
			head.tableCount = mBlk.tableCount

			// 4. Retarget successor pred & Phi references from mergeID -> headID.
			retargetSucc := func(s uint16) {
				if s == railIRNoBlock {
					return
				}
				sb := &f.blocks[s]
				for i, p := range sb.preds {
					if p == mergeID {
						sb.preds[i] = headID
					}
				}
				for _, pnid := range sb.phis {
					if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						if f.phiInputs[p.inStart+uint32(k)].pred == mergeID {
							f.phiInputs[p.inStart+uint32(k)].pred = headID
						}
					}
				}
			}
			switch head.term {
			case irTermJump:
				retargetSucc(head.succ0)
			case irTermBranch:
				retargetSucc(head.succ0)
				if head.succ1 != head.succ0 {
					retargetSucc(head.succ1)
				}
			case irTermBrTable:
				retargetSucc(head.succ0)
				for k := uint32(0); k < head.tableCount; k++ {
					retargetSucc(f.tableTargets[head.tableStart+k])
				}
			}
			for bi := range f.blocks {
				le := f.blocks[bi].loopEndBlk
				if le == mergeID || le == thenID || (twoArm && le == elseID) {
					f.blocks[bi].loopEndBlk = headID
				}
			}

			deadBlk[thenID] = true
			if twoArm {
				deadBlk[elseID] = true
			}
			deadBlk[mergeID] = true
			changed = true
		}
		if !changed {
			break
		}
		anyChanged = true
		f.computeRPO()
	}
	return anyChanged
}

// tryIfConvertSemiDiamond converts semi-diamonds (head -> jumpArm -> M,
// head -> branchArm -> (Exit | M)) where one arm is a tiny pure update and the
// other arm is pure + a single exit/continuation branch.
func (f *irFunc) tryIfConvertSemiDiamond(
	headID, s0, s1 uint16,
	deadBlk []bool,
	hasLivePhi func(*irBlock) bool,
	isPureSpeculable func(*irNode) bool,
	isPureArm func(armID, mergeTarget uint16, oneArm bool) (bool, int),
) bool {
	head := &f.blocks[headID]
	isPureBranchArm := func(armID uint16) (bool, int) {
		if deadBlk[armID] {
			return false, 0
		}
		arm := &f.blocks[armID]
		if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) {
			return false, 0
		}
		if arm.term != irTermBranch || arm.termCond == railIRNoVal ||
			arm.succ0 == railIRNoBlock || arm.succ1 == railIRNoBlock ||
			arm.succ0 == arm.succ1 || f.nodes[arm.termCond].typ != mtI32 {
			return false, 0
		}
		cost := 0
		for _, nid := range arm.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if !isPureSpeculable(nd) {
				return false, 0
			}
			if !nd.op.isConst() && nd.op != irCopy {
				opCost := 1
				switch nd.op {
				case irF32Div, irF64Div, irF32Sqrt, irF64Sqrt, irF32Min, irF32Max, irF64Min, irF64Max:
					opCost = 10
				}
				cost += opCost
				if cost > 6 {
					return false, 0
				}
			}
		}
		return true, cost
	}

	trySemiDiamond := func(jumpArm, branchArm uint16, jumpIsTrue bool) bool {
		jb, bb := &f.blocks[jumpArm], &f.blocks[branchArm]
		if jb.term != irTermJump || jb.succ0 == railIRNoBlock {
			return false
		}
		mID := jb.succ0
		if mID == headID || mID == jumpArm || mID == branchArm || deadBlk[mID] {
			return false
		}
		okJ, cJ := isPureArm(jumpArm, mID, false)
		if !okJ || cJ > 2 {
			return false
		}
		okB, cB := isPureBranchArm(branchArm)
		if !okB || cJ+cB > 7 {
			return false
		}
		followEmptyTrampolines := func(startID, fromID, targetID uint16) (bool, uint16, [3]uint16, int) {
			var tramps [3]uint16
			nTramps := 0
			prev := fromID
			cur := startID
			for hops := 0; hops < 3; hops++ {
				if cur == railIRNoBlock || deadBlk[cur] || cur == targetID || cur == prev || cur == headID || cur == jumpArm || cur == branchArm {
					return false, 0, tramps, 0
				}
				tb := &f.blocks[cur]
				if tb.isLoopHdr || len(tb.preds) != 1 || tb.preds[0] != prev || hasLivePhi(tb) || tb.term != irTermJump || tb.succ0 == railIRNoBlock {
					return false, 0, tramps, 0
				}
				for _, nid := range tb.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && !nd.op.isConst() && nd.op != irNop {
						return false, 0, tramps, 0
					}
				}
				tramps[nTramps] = cur
				nTramps++
				if tb.succ0 == targetID {
					return true, cur, tramps, nTramps
				}
				prev = cur
				cur = tb.succ0
			}
			return false, 0, tramps, 0
		}
		var exitID uint16
		var exitIsBTrue bool
		branchPredInM := branchArm
		var tramps [3]uint16
		nTramps := 0
		if bb.succ0 == mID {
			exitID = bb.succ1
			exitIsBTrue = false
		} else if bb.succ1 == mID {
			exitID = bb.succ0
			exitIsBTrue = true
		} else if okT, lastT, ts, nt := followEmptyTrampolines(bb.succ0, branchArm, mID); okT {
			tramps, nTramps = ts, nt
			branchPredInM = lastT
			exitID = bb.succ1
			exitIsBTrue = false
		} else if okT, lastT, ts, nt := followEmptyTrampolines(bb.succ1, branchArm, mID); okT {
			tramps, nTramps = ts, nt
			branchPredInM = lastT
			exitID = bb.succ0
			exitIsBTrue = true
		} else {
			return false
		}
		if exitID == headID || exitID == jumpArm || exitID == branchArm || exitID == mID || deadBlk[exitID] {
			return false
		}
		for ti := 0; ti < nTramps; ti++ {
			if exitID == tramps[ti] {
				return false
			}
		}
		mBlk := &f.blocks[mID]
		hasJumpPred, hasBranchPred := false, false
		for _, p := range mBlk.preds {
			if p == headID {
				return false
			}
			if p == jumpArm {
				hasJumpPred = true
			}
			if p == branchPredInM {
				hasBranchPred = true
			}
		}
		if !hasJumpPred || !hasBranchPred {
			return false
		}
		for _, p := range f.blocks[exitID].preds {
			if p == headID {
				return false
			}
		}
		livePhis := 0
		for _, pnid := range mBlk.phis {
			if f.nodes[pnid].dead {
				continue
			}
			livePhis++
			if livePhis > 4 {
				return false
			}
		}
		if len(f.nodes)+livePhis+4 >= int(railIRNoVal) {
			return false
		}

		condID := head.termCond
		bCondID := bb.termCond
		mutuallyExclusive := false
		mutExInnerCond := uint16(railIRNoVal)
		isEqConst := func(v uint16) (uint16, uint64, bool, bool) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return 0, 0, false, false
			}
			cn := &f.nodes[v]
			if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && !f.nodes[cn.arg0].op.isConst() {
					return cn.arg0, uint64(uint32(f.nodes[cn.arg1].imm64)), false, true
				}
				if f.nodes[cn.arg0].op == irConstI32 && !f.nodes[cn.arg1].op.isConst() {
					return cn.arg1, uint64(uint32(f.nodes[cn.arg0].imm64)), false, true
				}
			} else if cn.op == irI64Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI64 && !f.nodes[cn.arg0].op.isConst() {
					return cn.arg0, f.nodes[cn.arg1].imm64, true, true
				}
				if f.nodes[cn.arg0].op == irConstI64 && !f.nodes[cn.arg1].op.isConst() {
					return cn.arg1, f.nodes[cn.arg0].imm64, true, true
				}
			}
			return 0, 0, false, false
		}
		if jumpIsTrue {
			if hx, hc, h64, okH := isEqConst(condID); okH {
				selID := bCondID
				effExitIsBTrue := exitIsBTrue
				if f.nodes[selID].op == irI32Eqz && f.nodes[selID].arg0 != railIRNoVal {
					selID = f.nodes[selID].arg0
					effExitIsBTrue = !effExitIsBTrue
				}
				bcn := &f.nodes[selID]
				if bcn.op == irSelect && bcn.arg1 != railIRNoVal && bcn.arg2 != railIRNoVal {
					if bx, bc, b64, okB2 := isEqConst(bcn.arg2); okB2 && hx == bx && h64 == b64 && hc != bc {
						vf := &f.nodes[bcn.arg1]
						if vf.op == irConstI32 && ((!effExitIsBTrue && vf.imm64 != 0) || (effExitIsBTrue && vf.imm64 == 0)) {
							mutuallyExclusive = true
							mutExInnerCond = bcn.arg2
						}
					}
				}
			}
		}

		// When the two arms are NOT mutually exclusive, merging them still emits two
		// branches (via irSelect -> irI32Or/And); if mBlk also has differing Phis,
		// the merge adds speculative CMOV + edge-move cold stubs on both branches.
		if !mutuallyExclusive {
			hasDiffPhi := false
			for _, pnid := range mBlk.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				p := &f.phis[pnd.arg0]
				var vJ, vB uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == jumpArm {
						vJ = inp.val
					} else if inp.pred == branchPredInM {
						vB = inp.val
					}
				}
				if vJ != vB {
					hasDiffPhi = true
					break
				}
			}
			if hasDiffPhi {
				return false
			}
		}

		for _, nid := range jb.nodes {
			if !f.nodes[nid].dead {
				f.nodes[nid].block = headID
				head.nodes = append(head.nodes, nid)
			}
		}
		jb.nodes = jb.nodes[:0]

		truePred, falsePred := jumpArm, branchPredInM
		if !jumpIsTrue {
			truePred, falsePred = branchPredInM, jumpArm
		}
		reorderedPhi := make([]bool, len(mBlk.phis))
		reorderedVal := make([]uint16, len(mBlk.phis))
		reorderedInPlace := make([]bool, len(mBlk.phis))
		if mutuallyExclusive && jumpIsTrue && len(f.nodes)+len(mBlk.phis)+4 < int(railIRNoVal) {
			onlyTwoPredsPreview := len(mBlk.preds) == 2 && !mBlk.isLoopHdr
			usedOutsideMPhi := func(val uint16) bool {
				if bCondID == val {
					return true
				}
				for _, bid := range f.rpo {
					b := &f.blocks[bid]
					if b.termCond == val {
						return true
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() {
							continue
						}
						args, n, extra := f.nodeArgs(nd)
						if extra != nil {
							for _, a := range extra {
								if a == val {
									return true
								}
							}
						} else {
							for i := 0; i < n; i++ {
								if args[i] == val {
									return true
								}
							}
						}
					}
					if bid == mID {
						continue
					}
					for _, pnid := range b.phis {
						if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
							continue
						}
						p := &f.phis[f.nodes[pnid].arg0]
						for k := uint16(0); k < p.inCount; k++ {
							if f.phiInputs[p.inStart+uint32(k)].val == val {
								return true
							}
						}
					}
				}
				return false
			}
			for pi, pnid := range mBlk.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				p := &f.phis[pnd.arg0]
				var vT, vF uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == truePred {
						vT = inp.val
					} else if inp.pred == falsePred {
						vF = inp.val
					}
				}
				if vT != railIRNoVal && vF != railIRNoVal && int(vF) < len(f.nodes) {
					vfn := &f.nodes[vF]
					if !vfn.dead && vfn.block == branchArm && vfn.op == irSelect &&
						vfn.arg2 == mutExInnerCond &&
						vfn.arg1 != railIRNoVal && int(vfn.arg1) < len(f.nodes) &&
						f.nodes[vfn.arg1].block != branchArm && !usedOutsideMPhi(vF) {
						xBase := vfn.arg1
						is64Phi := pnd.typ == mtI64
						extractAddConst := func(id, base uint16) (int64, bool) {
							if id == railIRNoVal || int(id) >= len(f.nodes) {
								return 0, false
							}
							an := &f.nodes[id]
							if an.dead || an.typ != pnd.typ {
								return 0, false
							}
							if !is64Phi {
								if an.op == irI32Add {
									if an.arg0 == base && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI32 {
										return int64(int32(f.nodes[an.arg1].imm64)), true
									}
									if an.arg1 == base && an.arg0 != railIRNoVal && f.nodes[an.arg0].op == irConstI32 {
										return int64(int32(f.nodes[an.arg0].imm64)), true
									}
								} else if an.op == irI32Sub && an.arg0 == base && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI32 {
									c := int32(f.nodes[an.arg1].imm64)
									if c != -0x80000000 {
										return int64(-c), true
									}
								}
							} else {
								if an.op == irI64Add {
									if an.arg0 == base && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI64 {
										return int64(f.nodes[an.arg1].imm64), true
									}
									if an.arg1 == base && an.arg0 != railIRNoVal && f.nodes[an.arg0].op == irConstI64 {
										return int64(f.nodes[an.arg0].imm64), true
									}
								} else if an.op == irI64Sub && an.arg0 == base && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI64 {
									c := int64(f.nodes[an.arg1].imm64)
									if c != (-1 << 63) {
										return -c, true
									}
								}
							}
							return 0, false
						}
						k1, okK1 := extractAddConst(vT, xBase)
						k2, okK2 := extractAddConst(vfn.arg0, xBase)
						if (pnd.typ == mtI32 || pnd.typ == mtI64) && okK1 && okK2 &&
							k1 != 0 && k2 != 0 && ((k1 >= -1 && k1 <= 1) || (k2 >= -1 && k2 <= 1)) &&
							len(f.nodes)+8 < int(railIRNoVal) {
							oldSub := vfn.arg0
							innerCond := vfn.arg2
							constOp, addOp := irConstI32, irI32Add
							k1Bits, k2Bits := uint64(uint32(k1)), uint64(uint32(k2))
							if is64Phi {
								constOp, addOp = irConstI64, irI64Add
								k1Bits, k2Bits = uint64(k1), uint64(k2)
							}
							c0 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: 0, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID, physReg: regNone, homeSlot: railIRNoSlot})
							cK1 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: k1Bits, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID, physReg: regNone, homeSlot: railIRNoSlot})
							cK2 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: k2Bits, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID, physReg: regNone, homeSlot: railIRNoSlot})
							d1 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: irSelect, typ: pnd.typ, arg0: cK1, arg1: c0, arg2: condID, block: headID, physReg: regNone, homeSlot: railIRNoSlot})
							head.nodes = append(head.nodes, c0, cK1, cK2, d1)
							f.nodes[vF].arg0 = cK2
							f.nodes[vF].arg1 = d1
							var xNext uint16
							if onlyTwoPredsPreview {
								f.phis[f.nodes[pnid].arg0].inCount = 0
								f.nodes[pnid] = irNode{op: addOp, typ: pnd.typ, arg0: xBase, arg1: vF, arg2: railIRNoVal, block: headID, physReg: regNone, homeSlot: railIRNoSlot}
								xNext = pnid
								reorderedInPlace[pi] = true
							} else {
								xNext = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{op: addOp, typ: pnd.typ, arg0: xBase, arg1: vF, arg2: railIRNoVal, block: headID, physReg: regNone, homeSlot: railIRNoSlot})
							}
							for _, bnid := range bb.nodes {
								bn := &f.nodes[bnid]
								if !bn.dead && bn.op == irSelect && bn.arg0 == oldSub && bn.arg2 == innerCond {
									bn.arg0 = xNext
								}
							}
							posVF := -1
							for bi, bnid := range bb.nodes {
								if bnid == vF {
									posVF = bi
									break
								}
							}
							if posVF >= 0 {
								bb.nodes = append(bb.nodes, 0)
								copy(bb.nodes[posVF+2:], bb.nodes[posVF+1:])
								bb.nodes[posVF+1] = xNext
							} else {
								bb.nodes = append(bb.nodes, xNext)
							}
							reorderedPhi[pi] = true
							reorderedVal[pi] = xNext
						} else {
							midID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irSelect, typ: pnd.typ,
								arg0: vT, arg1: vfn.arg1, arg2: condID, block: headID,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							head.nodes = append(head.nodes, midID)
							f.nodes[vF].arg1 = midID
							reorderedPhi[pi] = true
							reorderedVal[pi] = vF
						}
					}
				}
			}
		}

		for _, nid := range bb.nodes {
			if !f.nodes[nid].dead {
				f.nodes[nid].block = headID
				head.nodes = append(head.nodes, nid)
			}
		}
		bb.nodes = bb.nodes[:0]
		for ti := 0; ti < nTramps; ti++ {
			tb := &f.blocks[tramps[ti]]
			for _, nid := range tb.nodes {
				if !f.nodes[nid].dead {
					f.nodes[nid].block = headID
					head.nodes = append(head.nodes, nid)
				}
			}
			tb.nodes = tb.nodes[:0]
		}

		onlyTwoPreds := len(mBlk.preds) == 2 && !mBlk.isLoopHdr
		for pi, pnid := range mBlk.phis {
			if reorderedInPlace[pi] {
				continue
			}
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			p := &f.phis[pnd.arg0]
			var vTrue, vFalse uint16 = railIRNoVal, railIRNoVal
			idxTrue, idxFalse := -1, -1
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == truePred {
					vTrue = inp.val
					idxTrue = int(k)
				} else if inp.pred == falsePred {
					vFalse = inp.val
					idxFalse = int(k)
				}
			}
			if onlyTwoPreds {
				p.inCount = 0
				if reorderedPhi[pi] {
					pnd.op = irCopy
					pnd.arg0 = reorderedVal[pi]
					pnd.arg1 = railIRNoVal
					pnd.arg2 = railIRNoVal
				} else if vTrue == vFalse {
					pnd.op = irCopy
					pnd.arg0 = vTrue
					pnd.arg1 = railIRNoVal
					pnd.arg2 = railIRNoVal
				} else {
					pnd.op = irSelect
					pnd.arg0 = vTrue
					pnd.arg1 = vFalse
					pnd.arg2 = condID
				}
				pnd.block = headID
				head.nodes = append(head.nodes, pnid)
			} else {
				var combVal uint16
				if reorderedPhi[pi] {
					combVal = reorderedVal[pi]
				} else if vTrue == vFalse {
					combVal = vTrue
				} else {
					selID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irSelect, typ: pnd.typ,
						arg0: vTrue, arg1: vFalse, arg2: condID, block: headID,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					head.nodes = append(head.nodes, selID)
					combVal = selID
				}
				if idxTrue >= 0 {
					f.phiInputs[p.inStart+uint32(idxTrue)].pred = headID
					f.phiInputs[p.inStart+uint32(idxTrue)].val = combVal
				}
				if idxFalse >= 0 {
					last := int(p.inCount - 1)
					if idxFalse != last {
						f.phiInputs[p.inStart+uint32(idxFalse)] = f.phiInputs[p.inStart+uint32(last)]
					}
					p.inCount--
				}
			}
		}
		if onlyTwoPreds {
			mBlk.phis = mBlk.phis[:0]
			mBlk.preds = []uint16{headID}
		} else {
			newPreds := mBlk.preds[:0]
			for _, p := range mBlk.preds {
				if p == jumpArm {
					newPreds = append(newPreds, headID)
				} else if p != branchPredInM {
					newPreds = append(newPreds, p)
				}
			}
			mBlk.preds = newPreds
		}

		newCond := bCondID
		if !mutuallyExclusive {
			var safeConst uint64
			if !exitIsBTrue {
				safeConst = 1
			} else {
				safeConst = 0
			}
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: safeConst, remat: true,
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			selID := uint16(len(f.nodes))
			arg0, arg1 := cID, bCondID
			if !jumpIsTrue {
				arg0, arg1 = bCondID, cID
			}
			f.nodes = append(f.nodes, irNode{
				op: irSelect, typ: mtI32,
				arg0: arg0, arg1: arg1, arg2: condID, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cID, selID)
			newCond = selID
		}

		head.term = irTermBranch
		head.termCond = newCond
		if exitIsBTrue {
			head.succ0 = exitID
			head.succ1 = mID
		} else {
			head.succ0 = mID
			head.succ1 = exitID
		}
		eb := &f.blocks[exitID]
		for i, p := range eb.preds {
			if p == branchArm {
				eb.preds[i] = headID
			}
		}
		for _, pnid := range eb.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				if f.phiInputs[p.inStart+uint32(k)].pred == branchArm {
					f.phiInputs[p.inStart+uint32(k)].pred = headID
				}
			}
		}
		for bi := range f.blocks {
			le := f.blocks[bi].loopEndBlk
			hit := le == jumpArm || le == branchArm
			for ti := 0; !hit && ti < nTramps; ti++ {
				if le == tramps[ti] {
					hit = true
				}
			}
			if hit {
				f.blocks[bi].loopEndBlk = headID
			}
		}
		jb.term = irTermNone
		jb.succ0, jb.succ1 = railIRNoBlock, railIRNoBlock
		jb.preds = jb.preds[:0]
		bb.term = irTermNone
		bb.succ0, bb.succ1 = railIRNoBlock, railIRNoBlock
		bb.preds = bb.preds[:0]
		deadBlk[jumpArm] = true
		deadBlk[branchArm] = true
		for ti := 0; ti < nTramps; ti++ {
			tb := &f.blocks[tramps[ti]]
			tb.term = irTermNone
			tb.succ0, tb.succ1 = railIRNoBlock, railIRNoBlock
			tb.preds = tb.preds[:0]
			deadBlk[tramps[ti]] = true
		}
		return true
	}
	return trySemiDiamond(s0, s1, true) || trySemiDiamond(s1, s0, false)
}

// sinkBitmaskSelectChains guards chains of >= 3 expensive bitmask-controlled
// pure irSelect updates (`h = select(f_i(h), h, mask & bit_i)`) behind a single
// `if (mask & unionMask) != 0` branch so the common zero-mask fast path skips
// the entire speculative multiply/hash chain.
func (f *irFunc) sinkBitmaskSelectChains() bool {
	if len(f.blocks)+2 >= railIRMaxBlocks || len(f.nodes)+8 >= railIRMaxNodes {
		return false
	}
	hasCandidate := false
	for _, bid := range f.rpo {
		nSel := 0
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irSelect && nd.typ == mtI32 {
				nSel++
				if nSel >= 3 {
					hasCandidate = true
					break
				}
			}
		}
		if hasCandidate {
			break
		}
	}
	if !hasCandidate {
		return false
	}

	nNodes := len(f.nodes)
	useCount := make([]uint16, nNodes)
	addUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes {
			useCount[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			p := &f.phis[pnd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				addUse(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					addUse(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill:
				addUse(nd.arg0)
				addUse(nd.arg1)
				addUse(nd.arg2)
			case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				addUse(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					addUse(nd.arg2)
				}
			case irStore:
				addUse(nd.arg0)
				addUse(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					addUse(nd.arg2)
				}
			default:
				addUse(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz && nd.op != irGlobalSet && nd.op != irSpillGap {
					addUse(nd.arg1)
				}
			}
		}
		switch b.term {
		case irTermBranch, irTermBrTable, irTermReturn:
			addUse(b.termCond)
		}
	}

	matchBitMask := func(condID uint16) (maskVal uint16, bit uint32, ok bool) {
		if condID == railIRNoVal || int(condID) >= nNodes {
			return 0, 0, false
		}
		cn := &f.nodes[condID]
		if cn.op == irI32Ne {
			if cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && f.nodes[cn.arg1].imm64 == 0 {
				condID = cn.arg0
			} else if cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && f.nodes[cn.arg0].imm64 == 0 {
				condID = cn.arg1
			} else {
				return 0, 0, false
			}
			if condID == railIRNoVal || int(condID) >= nNodes {
				return 0, 0, false
			}
			cn = &f.nodes[condID]
		}
		if cn.op != irI32And {
			return 0, 0, false
		}
		if cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && cn.arg0 != railIRNoVal && !f.nodes[cn.arg0].op.isConst() {
			b := uint32(f.nodes[cn.arg1].imm64)
			return cn.arg0, b, b != 0
		}
		if cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && cn.arg1 != railIRNoVal && !f.nodes[cn.arg1].op.isConst() {
			b := uint32(f.nodes[cn.arg0].imm64)
			return cn.arg1, b, b != 0
		}
		return 0, 0, false
	}

	isPureChainOp := func(op irOp) bool {
		if !op.isPure() || op.isConst() {
			return false
		}
		switch op {
		case irParam, irPhi, irNop, irHostBase, irHostConstBase, irCopy:
			return false
		}
		return true
	}

	changed := false
	origRPO := append([]uint16(nil), f.rpo...)
	for _, bid := range origRPO {
		if len(f.blocks)+2 >= railIRMaxBlocks || len(f.nodes)+8 >= railIRMaxNodes {
			break
		}
		b := &f.blocks[bid]
		type selLink struct {
			nid     uint16
			nodeIdx int
			maskVal uint16
			bit     uint32
			cost    int
		}
		// Compute local speculative cost of a single select's true-arm pure tree.
		armPureCost := func(trueID, falseID uint16) int {
			if trueID == falseID || trueID == railIRNoVal || int(trueID) >= nNodes {
				return 0
			}
			seen := make(map[uint16]struct{}, 8)
			cost := 0
			var walk func(v uint16, depth int)
			walk = func(v uint16, depth int) {
				if depth > 12 || v == falseID || v == railIRNoVal || int(v) >= nNodes {
					return
				}
				if _, ok := seen[v]; ok {
					return
				}
				nd := &f.nodes[v]
				if nd.dead || nd.block != bid || !isPureChainOp(nd.op) || nd.op == irSelect {
					return
				}
				seen[v] = struct{}{}
				if nd.op == irI32Mul || nd.op == irI64Mul {
					cost += 4
				} else {
					cost += 1
				}
				walk(nd.arg0, depth+1)
				if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
					walk(nd.arg1, depth+1)
				}
			}
			walk(trueID, 0)
			return cost
		}

		// Find longest qualifying chain of >= 3 expensive selects on the same maskVal.
		var bestChain []selLink
		var bestUnion uint32
		var bestCost int
		var curChain []selLink
		var curMask uint16 = railIRNoVal
		var curUnion uint32
		curCost := 0
		flushChain := func() {
			if len(curChain) >= 3 && curCost >= 20 && bits.OnesCount32(curUnion) >= 4 && curCost > bestCost {
				bestChain = append(bestChain[:0], curChain...)
				bestUnion = curUnion
				bestCost = curCost
			}
			curChain = curChain[:0]
			curMask = railIRNoVal
			curUnion = 0
			curCost = 0
		}
		for ni, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.typ != mtI32 {
				continue
			}
			mv, bit, ok := matchBitMask(nd.arg2)
			if !ok {
				flushChain()
				continue
			}
			c := armPureCost(nd.arg0, nd.arg1)
			if c < 6 {
				flushChain()
				continue
			}
			if len(curChain) > 0 && mv == curMask && nd.arg1 == curChain[len(curChain)-1].nid {
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curUnion |= bit
				curCost += c
			} else {
				flushChain()
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curMask = mv
				curUnion = bit
				curCost = c
			}
		}
		flushChain()
		if len(bestChain) < 3 {
			continue
		}

		initVal := f.nodes[bestChain[0].nid].arg1
		lastSel := bestChain[len(bestChain)-1].nid
		lastIdx := bestChain[len(bestChain)-1].nodeIdx
		maskVal := bestChain[0].maskVal
		if maskVal == initVal {
			continue
		}

		// Collect the exact closed pure slice inside bid belonging strictly to bestChain.
		inSlice := make(map[uint16]bool, len(bestChain)*6)
		var collect func(v uint16) bool
		collect = func(v uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes || v == initVal || v == maskVal {
				return true
			}
			if inSlice[v] {
				return true
			}
			nd := &f.nodes[v]
			if nd.dead || nd.block != bid || nd.op.isConst() {
				return true
			}
			if !isPureChainOp(nd.op) || (nd.op != irSelect && useCount[v] != 1) {
				return true
			}
			inSlice[v] = true
			if !collect(nd.arg0) {
				return false
			}
			if nd.op == irSelect {
				if !collect(nd.arg1) || !collect(nd.arg2) {
					return false
				}
			} else if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
				if !collect(nd.arg1) {
					return false
				}
			}
			return true
		}
		sliceOK := true
		for _, lk := range bestChain {
			inSlice[lk.nid] = true
		}
		for _, lk := range bestChain {
			nd := &f.nodes[lk.nid]
			if !collect(nd.arg0) || !collect(nd.arg2) {
				sliceOK = false
				break
			}
		}
		if !sliceOK || inSlice[initVal] || inSlice[maskVal] {
			continue
		}

		// Verify every node in inSlice (except lastSel) has ZERO uses outside inSlice.
		sliceUses := make(map[uint16]uint16, len(inSlice))
		for v := range inSlice {
			nd := &f.nodes[v]
			if inSlice[nd.arg0] {
				sliceUses[nd.arg0]++
			}
			if nd.op == irSelect {
				if inSlice[nd.arg1] {
					sliceUses[nd.arg1]++
				}
				if inSlice[nd.arg2] {
					sliceUses[nd.arg2]++
				}
			} else if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
				if inSlice[nd.arg1] {
					sliceUses[nd.arg1]++
				}
			}
		}
		for v := range inSlice {
			if v == lastSel {
				continue
			}
			if sliceUses[v] != useCount[v] {
				sliceOK = false
				break
			}
		}
		if !sliceOK {
			continue
		}

		// Split bid into: bid (prefix + if (mask & bestUnion)) -> chainBlk (slice) -> mergeBlk (phi + suffix).
		chainID := uint16(len(f.blocks))
		mergeID := chainID + 1
		origTerm := b.term
		origTermCond := b.termCond
		origSucc0 := b.succ0
		origSucc1 := b.succ1
		origTableStart := b.tableStart
		origTableCount := b.tableCount
		origLoopDepth := b.loopDepth

		var headNodes, chainNodes, mergeNodes []uint16
		for ni, nid := range b.nodes {
			if ni <= lastIdx {
				if inSlice[nid] {
					chainNodes = append(chainNodes, nid)
				} else {
					headNodes = append(headNodes, nid)
				}
			} else {
				mergeNodes = append(mergeNodes, nid)
			}
		}

		cMaskID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, block: bid, imm64: uint64(bestUnion), physReg: regNone, homeSlot: -1, remat: true})
		tstID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32And, typ: mtI32, block: bid, arg0: maskVal, arg1: cMaskID, physReg: regNone, homeSlot: -1})
		headNodes = append(headNodes, cMaskID, tstID)

		phiInStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: bid, val: initVal},
			irPhiInput{pred: chainID, val: lastSel},
		)
		phiIdx := uint16(len(f.phis))
		resPhiID := uint16(len(f.nodes))
		f.phis = append(f.phis, irPhiDesc{valID: resPhiID, block: mergeID, inStart: phiInStart, inCount: 2})
		f.nodes = append(f.nodes, irNode{op: irPhi, typ: mtI32, block: mergeID, arg0: phiIdx, physReg: regNone, homeSlot: -1})

		f.blocks = append(f.blocks,
			irBlock{
				nodes:     chainNodes,
				preds:     []uint16{bid},
				term:      irTermJump,
				succ0:     mergeID,
				succ1:     railIRNoBlock,
				loopDepth: origLoopDepth,
			},
			irBlock{
				phis:       []uint16{resPhiID},
				nodes:      mergeNodes,
				preds:      []uint16{bid, chainID},
				term:       origTerm,
				termCond:   origTermCond,
				succ0:      origSucc0,
				succ1:      origSucc1,
				tableStart: origTableStart,
				tableCount: origTableCount,
				loopDepth:  origLoopDepth,
			},
		)
		// Re-fetch b after append.
		b = &f.blocks[bid]
		b.nodes = headNodes
		b.term = irTermBranch
		b.termCond = tstID
		b.succ0 = chainID
		b.succ1 = mergeID
		b.tableStart = 0
		b.tableCount = 0

		for _, nid := range chainNodes {
			f.nodes[nid].block = chainID
		}
		for _, nid := range mergeNodes {
			f.nodes[nid].block = mergeID
		}

		// Retarget successors' pred & Phi references from bid -> mergeID.
		retarget := func(s uint16) {
			if s == railIRNoBlock {
				return
			}
			sb := &f.blocks[s]
			for i, p := range sb.preds {
				if p == bid {
					sb.preds[i] = mergeID
				}
			}
			for _, pnid := range sb.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].pred == bid {
						f.phiInputs[p.inStart+uint32(k)].pred = mergeID
					}
				}
			}
		}
		switch origTerm {
		case irTermJump:
			retarget(origSucc0)
		case irTermBranch:
			retarget(origSucc0)
			if origSucc1 != origSucc0 {
				retarget(origSucc1)
			}
		case irTermBrTable:
			retarget(origSucc0)
			for k := uint32(0); k < origTableCount; k++ {
				retarget(f.tableTargets[origTableStart+k])
			}
		}
		for bi := range f.blocks {
			if f.blocks[bi].loopEndBlk == bid {
				f.blocks[bi].loopEndBlk = mergeID
			}
		}

		// Rewrite all uses of lastSel outside chainBlk to resPhiID.
		sub := func(v uint16) uint16 {
			if v == lastSel {
				return resPhiID
			}
			return v
		}
		for bi := range f.blocks {
			if uint16(bi) == chainID {
				continue
			}
			blk := &f.blocks[bi]
			for _, pnid := range blk.phis {
				if pnid == resPhiID || f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].val == lastSel {
						f.phiInputs[p.inStart+uint32(k)].val = resPhiID
					}
				}
			}
			for _, nid := range blk.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
					}
				case irSelect, irMemCopy, irMemFill:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = sub(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				case irStore:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				default:
					nd.arg0 = sub(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz && nd.op != irGlobalSet && nd.op != irSpillGap {
						nd.arg1 = sub(nd.arg1)
					}
				}
			}
			switch blk.term {
			case irTermBranch, irTermBrTable, irTermReturn:
				blk.termCond = sub(blk.termCond)
			}
		}
		changed = true
		nNodes = len(f.nodes)
		useCount = append(useCount, 0, 0, 0)
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// rotateTopTestedLoops converts top-tested `while (cond) { body }` loops into
// bottom-tested `if (cond) { do { body } while (cond); }` loops right before
// runLICM. Reuses hdrID as the dedicated fallthrough preheader (so LICM/spills
// hoisted into hdrID never execute on the 0-trip path, and emitIR threads hdrID
// away with zero cost when empty). Cuts hot-loop branches in half (2 -> 1/iter)
// and turns 2-block `while` loops into 1-block loops for LICM & scalar promotion.
func (f *irFunc) rotateTopTestedLoops(idomValid bool) bool {
	nBlocks := len(f.blocks)
	if nBlocks < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	// Fast O(B) pre-check: skip dominator computation entirely if no loop header
	// has the 2-pred conditional-branch shape eligible for rotation.
	hasRotCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.isLoopHdr && b.term == irTermBranch && len(b.preds) == 2 &&
			b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock &&
			b.succ0 != b.succ1 && b.succ0 != bid && b.succ1 != bid {
			hasRotCand = true
			break
		}
	}
	if !hasRotCand {
		return false
	}
	if cap(f.raRPOIdx) < nBlocks {
		f.raRPOIdx = make([]int, nBlocks)
	} else {
		f.raRPOIdx = f.raRPOIdx[:nBlocks]
	}
	rpoIdx := f.raRPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	if !idomValid || len(f.raIdom) != nBlocks {
		if cap(f.raIdom) < nBlocks {
			f.raIdom = make([]int, nBlocks)
		} else {
			f.raIdom = f.raIdom[:nBlocks]
		}
		idom := f.raIdom
		for i := range idom {
			idom[i] = -1
		}
		if len(f.rpo) > 0 {
			idom[f.rpo[0]] = int(f.rpo[0])
			intersect := func(b1, b2 int) int {
				for b1 != b2 {
					for rpoIdx[b1] > rpoIdx[b2] {
						b1 = idom[b1]
					}
					for rpoIdx[b2] > rpoIdx[b1] {
						b2 = idom[b2]
					}
				}
				return b1
			}
			for {
				changed := false
				for ri := 1; ri < len(f.rpo); ri++ {
					bid := f.rpo[ri]
					newIDom := -1
					for _, p := range f.blocks[bid].preds {
						if rpoIdx[p] >= 0 && idom[p] >= 0 {
							if newIDom < 0 {
								newIDom = int(p)
							} else {
								newIDom = intersect(int(p), newIDom)
							}
						}
					}
					if newIDom >= 0 && idom[bid] != newIDom {
						idom[bid] = newIDom
						changed = true
					}
				}
				if !changed {
					break
				}
			}
		}
	}
	rotTmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rotTmpMark)
	idom := f.raIdom
	domIn := irArenaMake[int32](f.tmpArena, nBlocks)
	domOut := irArenaMake[int32](f.tmpArena, nBlocks)
	domHead := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	domNext := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	for i := range domHead {
		domHead[i] = -1
	}
	if len(f.rpo) > 0 {
		root := int(f.rpo[0])
		for _, bid := range f.rpo[1:] {
			b := int(bid)
			p := idom[b]
			if p >= 0 && p != b {
				domNext[b] = domHead[p]
				domHead[p] = int32(b)
			}
		}
		stk := irArenaCap[int32](f.tmpArena, max(64, nBlocks*2))
		stk = append(stk, int32(root))
		var timer int32
		for len(stk) > 0 {
			u := stk[len(stk)-1]
			stk = stk[:len(stk)-1]
			if u < 0 {
				domOut[^u] = timer
				continue
			}
			timer++
			domIn[u] = timer
			stk = append(stk, ^u)
			for ch := domHead[u]; ch >= 0; ch = domNext[ch] {
				stk = append(stk, ch)
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if int(a) >= len(domIn) || int(b) >= len(domIn) {
			return false
		}
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	evalConstCond := func(v uint16) (known bool, val bool) {
		nd := &f.nodes[v]
		switch nd.op {
		case irConstI32:
			return true, uint32(nd.imm64) != 0
		case irI32Eqz:
			if f.nodes[nd.arg0].op == irConstI32 {
				return true, uint32(f.nodes[nd.arg0].imm64) == 0
			}
		case irI64Eqz:
			if f.nodes[nd.arg0].op == irConstI64 {
				return true, f.nodes[nd.arg0].imm64 == 0
			}
		case irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU:
			a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
			if a.op == irConstI32 && b.op == irConstI32 {
				ua, ub := uint32(a.imm64), uint32(b.imm64)
				sa, sb := int32(ua), int32(ub)
				switch nd.op {
				case irI32Eq:
					return true, ua == ub
				case irI32Ne:
					return true, ua != ub
				case irI32LtS:
					return true, sa < sb
				case irI32LtU:
					return true, ua < ub
				case irI32GtS:
					return true, sa > sb
				case irI32GtU:
					return true, ua > ub
				case irI32LeS:
					return true, sa <= sb
				case irI32LeU:
					return true, ua <= ub
				case irI32GeS:
					return true, sa >= sb
				case irI32GeU:
					return true, ua >= ub
				}
			}
		case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
			a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
			if a.op == irConstI64 && b.op == irConstI64 {
				ua, ub := a.imm64, b.imm64
				sa, sb := int64(ua), int64(ub)
				switch nd.op {
				case irI64Eq:
					return true, ua == ub
				case irI64Ne:
					return true, ua != ub
				case irI64LtS:
					return true, sa < sb
				case irI64LtU:
					return true, ua < ub
				case irI64GtS:
					return true, sa > sb
				case irI64GtU:
					return true, ua > ub
				case irI64LeS:
					return true, sa <= sb
				case irI64LeU:
					return true, ua <= ub
				case irI64GeS:
					return true, sa >= sb
				case irI64GeU:
					return true, ua >= ub
				}
			}
		}
		return false, false
	}

	touched := irArenaMake[bool](f.tmpArena, nBlocks+16)[:nBlocks]
	retiredHdr := irArenaMake[bool](f.tmpArena, nBlocks+16)[:nBlocks]
	natEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	var curNat uint32
	natQ := irArenaCap[uint16](f.tmpArena, max(16, nBlocks))

	// Pre-index all uses of nodes/phis defined in candidate loop headers in one O(N) pass
	// so each loop checks only its own header uses instead of rescanning the entire CFG.
	nInitNodes := len(f.nodes)
	isCandHdr := irArenaMake[bool](f.tmpArena, nBlocks)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.isLoopHdr && b.term == irTermBranch && len(b.preds) == 2 &&
			b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock &&
			b.succ0 != b.succ1 && b.succ0 != bid && b.succ1 != bid {
			isCandHdr[bid] = true
		}
	}
	type rotUse struct {
		useBlk uint16
		phiBlk uint16 // railIRNoBlock for non-phi use, else block owning the Phi
	}
	type rotExtraUse struct {
		val    uint16
		useBlk uint16
		phiBlk uint16
	}
	useCount := irArenaMake[uint32](f.tmpArena, nInitNodes)
	countCandUse := func(v uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			useCount[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			countCandUse(b.termCond)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					countCandUse(inp.val)
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					countCandUse(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					countCandUse(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill:
				countCandUse(nd.arg0)
				countCandUse(nd.arg1)
				countCandUse(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				countCandUse(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					countCandUse(nd.arg2)
				}
			case irStore:
				countCandUse(nd.arg0)
				countCandUse(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					countCandUse(nd.arg2)
				}
			default:
				countCandUse(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					countCandUse(nd.arg1)
				}
			}
		}
	}
	useOff := irArenaMakeNoZero[uint32](f.tmpArena, nInitNodes+1)
	var totalCandUses uint32
	for i := 0; i < nInitNodes; i++ {
		useOff[i] = totalCandUses
		totalCandUses += useCount[i]
	}
	useOff[nInitNodes] = totalCandUses
	useBuf := irArenaMakeNoZero[rotUse](f.tmpArena, int(totalCandUses))
	useCur := irArenaMakeNoZero[uint32](f.tmpArena, nInitNodes)
	copy(useCur, useOff[:nInitNodes])
	addCandUse := func(v, useBlk, phiBlk uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			idx := useCur[v]
			useBuf[idx] = rotUse{useBlk: useBlk, phiBlk: phiBlk}
			useCur[v] = idx + 1
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			addCandUse(b.termCond, bid, railIRNoBlock)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					addCandUse(inp.val, inp.pred, bid)
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					addCandUse(f.extraArgs[nd.arg0+k], bid, railIRNoBlock)
				}
				if nd.op == irCallIndirect {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			case irSelect, irMemCopy, irMemFill:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				addCandUse(nd.arg1, bid, railIRNoBlock)
				addCandUse(nd.arg2, bid, railIRNoBlock)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				if nd.sub&irMemConstBaseFlag != 0 {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			case irStore:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				addCandUse(nd.arg1, bid, railIRNoBlock)
				if nd.sub&irMemConstBaseFlag != 0 {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			default:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					addCandUse(nd.arg1, bid, railIRNoBlock)
				}
			}
		}
	}
	var extraUses []rotExtraUse
	recordExtraUse := func(v, useBlk, phiBlk uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			extraUses = append(extraUses, rotExtraUse{val: v, useBlk: useBlk, phiBlk: phiBlk})
		}
	}
	rewriteBodyEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	rewritePhiEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	var curRewriteEpoch uint32
	rewriteBodyBlks := irArenaCap[uint16](f.tmpArena, 16)
	rewritePhiBlks := irArenaCap[uint16](f.tmpArena, 16)

	anyRotated := false
	for pass := 0; pass < 1; pass++ {
		if pass > 0 {
			nBlocks = len(f.blocks)
			if cap(f.raRPOIdx) < nBlocks {
				f.raRPOIdx = make([]int, nBlocks)
			} else {
				f.raRPOIdx = f.raRPOIdx[:nBlocks]
			}
			rpoIdx = f.raRPOIdx
			for i := range rpoIdx {
				rpoIdx[i] = -1
			}
			for i, bid := range f.rpo {
				rpoIdx[bid] = i
			}
			if cap(f.raIdom) < nBlocks {
				f.raIdom = make([]int, nBlocks)
			} else {
				f.raIdom = f.raIdom[:nBlocks]
			}
			idom = f.raIdom
			for i := range idom {
				idom[i] = -1
			}
			if len(f.rpo) > 0 {
				idom[f.rpo[0]] = int(f.rpo[0])
				intersect := func(b1, b2 int) int {
					for b1 != b2 {
						for rpoIdx[b1] > rpoIdx[b2] {
							b1 = idom[b1]
						}
						for rpoIdx[b2] > rpoIdx[b1] {
							b2 = idom[b2]
						}
					}
					return b1
				}
				for {
					changed := false
					for ri := 1; ri < len(f.rpo); ri++ {
						bid := f.rpo[ri]
						newIDom := -1
						for _, p := range f.blocks[bid].preds {
							if rpoIdx[p] >= 0 && idom[p] >= 0 {
								if newIDom < 0 {
									newIDom = int(p)
								} else {
									newIDom = intersect(int(p), newIDom)
								}
							}
						}
						if newIDom >= 0 && idom[bid] != newIDom {
							idom[bid] = newIDom
							changed = true
						}
					}
					if !changed {
						break
					}
				}
			}
			if len(touched) < nBlocks {
				touched = make([]bool, nBlocks)
			} else {
				clear(touched[:nBlocks])
			}
			if len(natEpoch) < nBlocks {
				natEpoch = make([]uint32, nBlocks)
			}
		}
		rotated := false
		skippedTouched := false
		// Walk in reverse RPO so innermost loops rotate before enclosing outer loops!
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			hdrID := f.rpo[ri]
			hdr := &f.blocks[hdrID]
			if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 {
				continue
			}
			if touched[hdrID] {
				skippedTouched = true
				continue
			}
			if hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 ||
				hdr.succ0 == hdrID || hdr.succ1 == hdrID || hdr.termCond == railIRNoVal {
				continue
			}
			hdrRPO := rpoIdx[hdrID]
			if hdrRPO <= 0 {
				continue
			}
			var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
			for _, p := range hdr.preds {
				pr := rpoIdx[p]
				if pr < 0 {
					continue
				}
				if pr < hdrRPO {
					if preID != railIRNoBlock {
						preID = railIRNoBlock
						break
					}
					preID = p
				} else if pr > hdrRPO {
					if latchID != railIRNoBlock {
						latchID = railIRNoBlock
						break
					}
					latchID = p
				}
			}
			if preID == railIRNoBlock || latchID == railIRNoBlock {
				continue
			}
			if touched[preID] || touched[latchID] {
				skippedTouched = true
				continue
			}
			pre := &f.blocks[preID]
			latch := &f.blocks[latchID]
			preIsJump := pre.term == irTermJump && pre.succ0 == hdrID
			preIsBranch := pre.term == irTermBranch && (pre.succ0 == hdrID || pre.succ1 == hdrID) && pre.succ0 != pre.succ1
			if (!preIsJump && !preIsBranch) || latch.term != irTermJump || latch.succ0 != hdrID {
				continue
			}
			var bodyID, exitID uint16
			var condTrueEntersBody bool
			if dominates(hdr.succ0, latchID) && !dominates(hdr.succ1, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.succ0, hdr.succ1, true
			} else if dominates(hdr.succ1, latchID) && !dominates(hdr.succ0, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.succ1, hdr.succ0, false
			} else {
				continue
			}
			if bodyID == hdrID || bodyID == preID || exitID == hdrID || exitID == preID || exitID == latchID {
				continue
			}
			if touched[bodyID] || touched[exitID] {
				skippedTouched = true
				continue
			}
			body := &f.blocks[bodyID]
			exit := &f.blocks[exitID]
			if body.isLoopHdr || len(body.preds) != 1 || body.preds[0] != hdrID || len(body.phis) != 0 {
				continue
			}
			exitHasLivePhi := false
			for _, pnid := range exit.phis {
				if !f.nodes[pnid].dead {
					exitHasLivePhi = true
					break
				}
			}
			exitMultiPred := len(exit.preds) != 1 || exit.preds[0] != hdrID || exitHasLivePhi
			if exitMultiPred {
				hasHdrPred := false
				hasLatchPred := false
				for _, p := range exit.preds {
					if p == hdrID {
						hasHdrPred = true
					}
					if p == latchID {
						hasLatchPred = true
					}
				}
				if !hasHdrPred || hasLatchPred {
					continue
				}
			}

			liveHdrNodes := 0
			okHdr := true
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				liveHdrNodes++
				if liveHdrNodes > 8 {
					okHdr = false
					break
				}
				if !nd.op.isConst() && (!nd.op.isPure() || nd.op == irParam || nd.op == irPhi || nd.op == irNop ||
					nd.op == irHostBase || nd.op == irHostConstBase || nd.op == irCopy) {
					okHdr = false
					break
				}
			}
			if !okHdr || len(f.nodes)+2*liveHdrNodes+len(hdr.phis)+4 >= railIRMaxNodes {
				continue
			}

			type phiPair struct {
				phiID   uint16
				initVal uint16
				nextVal uint16
			}
			phiPairs := make([]phiPair, 0, len(hdr.phis))
			phiIdxOf := make(map[uint16]int, len(hdr.phis))
			okPhis := true
			for _, pnid := range hdr.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				var initV, nextV uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == preID {
						initV = inp.val
					} else if inp.pred == latchID {
						nextV = inp.val
					}
				}
				if initV == railIRNoVal || nextV == railIRNoVal {
					okPhis = false
					break
				}
				phiIdxOf[pnid] = len(phiPairs)
				phiPairs = append(phiPairs, phiPair{phiID: pnid, initVal: initV, nextVal: nextV})
			}
			if !okPhis {
				continue
			}

			// Reject if any hdr.phi's initVal or nextVal is defined inside hdr.nodes
			// (since hdr.nodes will be retired/deleted).
			hdrNodeSet := make(map[uint16]bool, liveHdrNodes)
			for _, nid := range hdr.nodes {
				if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
					hdrNodeSet[nid] = true
				}
			}
			for _, pp := range phiPairs {
				if hdrNodeSet[pp.initVal] || hdrNodeSet[pp.nextVal] {
					okPhis = false
					break
				}
			}
			if !okPhis {
				continue
			}

			// Ensure exitID is not itself a loop header at this depth.
			if exit.loopDepth >= hdr.loopDepth && exit.isLoopHdr {
				continue
			}

			curNat++
			natEpoch[hdrID] = curNat
			natQ = natQ[:0]
			if natEpoch[latchID] != curNat {
				natEpoch[latchID] = curNat
				natQ = append(natQ, latchID)
			}
			for qi := 0; qi < len(natQ); qi++ {
				for _, p := range f.blocks[natQ[qi]].preds {
					if rpoIdx[p] >= 0 && natEpoch[p] != curNat {
						natEpoch[p] = curNat
						natQ = append(natQ, p)
					}
				}
			}
			// Compute actual max-RPO block inside the natural loop for body.loopEndBlk.
			maxNatBlk := latchID
			maxNatRPO := rpoIdx[latchID]
			for _, nb := range natQ {
				if rpoIdx[nb] > maxNatRPO {
					maxNatRPO = rpoIdx[nb]
					maxNatBlk = nb
				}
			}
			// Check only uses of hdr.nodes and hdr.phis via the O(N) CSR index (plus any
			// uses introduced by earlier rotations in this pass).
			var phiNeedsBuf [16]bool
			var phiNeedsExit []bool
			if len(phiPairs) <= len(phiNeedsBuf) {
				phiNeedsExit = phiNeedsBuf[:len(phiPairs)]
			} else {
				phiNeedsExit = make([]bool, len(phiPairs))
			}
			badUse := false
			for _, nid := range hdr.nodes {
				if f.nodes[nid].dead || f.nodes[nid].op.isConst() || int(nid) >= nInitNodes {
					continue
				}
				for ui := useOff[nid]; ui < useOff[nid+1]; ui++ {
					u := useBuf[ui]
					if u.phiBlk == hdrID || (u.phiBlk == railIRNoBlock && u.useBlk == hdrID) {
						continue
					}
					if (u.phiBlk != railIRNoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == railIRNoBlock && retiredHdr[u.useBlk]) {
						continue
					}
					if u.useBlk != hdrID {
						badUse = true
						break
					}
				}
				if badUse {
					break
				}
			}
			if !badUse {
				for pi, pp := range phiPairs {
					if int(pp.phiID) >= nInitNodes {
						continue
					}
					for ui := useOff[pp.phiID]; ui < useOff[pp.phiID+1]; ui++ {
						u := useBuf[ui]
						if u.phiBlk == hdrID || (u.phiBlk == railIRNoBlock && u.useBlk == hdrID) {
							continue
						}
						if (u.phiBlk != railIRNoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == railIRNoBlock && retiredHdr[u.useBlk]) {
							continue
						}
						if natEpoch[u.useBlk] != curNat {
							if dominates(exitID, u.useBlk) {
								phiNeedsExit[pi] = true
							} else if !dominates(bodyID, u.useBlk) {
								badUse = true
								break
							}
						}
					}
					if badUse {
						break
					}
				}
			}
			if !badUse && len(extraUses) > 0 {
				for _, eu := range extraUses {
					if eu.phiBlk == hdrID || (eu.phiBlk == railIRNoBlock && eu.useBlk == hdrID) {
						continue
					}
					if hdrNodeSet[eu.val] {
						if eu.useBlk != hdrID {
							badUse = true
							break
						}
					} else if pi, ok := phiIdxOf[eu.val]; ok {
						if int(eu.useBlk) < len(natEpoch) && natEpoch[eu.useBlk] != curNat {
							if int(eu.useBlk) < nBlocks && dominates(exitID, eu.useBlk) {
								phiNeedsExit[pi] = true
							} else if int(eu.useBlk) >= nBlocks || !dominates(bodyID, eu.useBlk) {
								badUse = true
								break
							}
						}
					}
				}
			}
			if exitMultiPred {
				for _, need := range phiNeedsExit {
					if need {
						badUse = true
						break
					}
				}
			}
			if badUse {
				continue
			}

			cloneNodesInto := func(dstBlk uint16, srcNodes []uint16, srcCond uint16, useNext bool) uint16 {
				subMap := make(map[uint16]uint16, len(phiPairs)+liveHdrNodes)
				for _, pp := range phiPairs {
					if useNext {
						subMap[pp.phiID] = pp.nextVal
					} else {
						subMap[pp.phiID] = pp.initVal
					}
				}
				mapV := func(v uint16) uint16 {
					if v == railIRNoVal {
						return v
					}
					if nv, ok := subMap[v]; ok {
						return nv
					}
					return v
				}
				for _, nid := range srcNodes {
					orig := f.nodes[nid]
					if orig.dead || orig.op.isConst() {
						continue
					}
					c := orig
					c.block = dstBlk
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					if !c.op.isConst() {
						c.arg0 = mapV(c.arg0)
						recordExtraUse(c.arg0, dstBlk, railIRNoBlock)
						if c.arg1 != railIRNoVal && c.op != irI32Eqz && c.op != irI64Eqz {
							c.arg1 = mapV(c.arg1)
							recordExtraUse(c.arg1, dstBlk, railIRNoBlock)
						}
						if c.op == irSelect {
							c.arg2 = mapV(c.arg2)
							recordExtraUse(c.arg2, dstBlk, railIRNoBlock)
						}
					}
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.blocks[dstBlk].nodes = append(f.blocks[dstBlk].nodes, newID)
					subMap[nid] = newID
				}
				resCond := mapV(srcCond)
				recordExtraUse(resCond, dstBlk, railIRNoBlock)
				return resCond
			}

			preNodesBefore := len(f.blocks[preID].nodes)
			nodesBefore := len(f.nodes)
			extraBefore := len(extraUses)
			preCond := cloneNodesInto(preID, hdr.nodes, hdr.termCond, false)
			knownPre, preTaken := evalConstCond(preCond)
			if knownPre && preTaken != condTrueEntersBody {
				// Roll back cloned nodes for 0-trip constant loop.
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			}
			alwaysEnters := knownPre && preTaken == condTrueEntersBody
			guardInHdr := false
			if alwaysEnters {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
			} else if exitMultiPred {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			} else if !preIsJump {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				if len(f.blocks) >= railIRMaxBlocks-4 {
					continue
				}
				guardInHdr = true
			}
			origHdrNodes := hdr.nodes
			origHdrCond := hdr.termCond
			latchCond := cloneNodesInto(latchID, origHdrNodes, origHdrCond, true)

			var prehdrID uint16 = hdrID
			var guardCond uint16 = preCond
			if guardInHdr {
				prehdrID = uint16(len(f.blocks))
				f.blocks = append(f.blocks, irBlock{
					id:         prehdrID,
					loopDepth:  pre.loopDepth,
					loopEndBlk: railIRNoBlock,
					preds:      []uint16{hdrID},
					term:       irTermJump,
					termCond:   railIRNoVal,
					succ0:      bodyID,
					succ1:      railIRNoBlock,
				})
				touched = append(touched, true)
				retiredHdr = append(retiredHdr, false)
				natEpoch = append(natEpoch, 0)
				rewriteBodyEpoch = append(rewriteBodyEpoch, 0)
				rewritePhiEpoch = append(rewritePhiEpoch, 0)
				pre = &f.blocks[preID]
				hdr = &f.blocks[hdrID]
				body = &f.blocks[bodyID]
				latch = &f.blocks[latchID]
				exit = &f.blocks[exitID]
				hdr.nodes = nil
				guardCond = cloneNodesInto(hdrID, origHdrNodes, origHdrCond, false)
			}

			constDstID := preID
			if guardInHdr {
				constDstID = hdrID
			}
			var keepConsts []uint16
			for _, nid := range origHdrNodes {
				if !f.nodes[nid].dead && f.nodes[nid].op.isConst() {
					f.nodes[nid].block = constDstID
					keepConsts = append(keepConsts, nid)
				} else {
					f.nodes[nid].dead = true
				}
			}
			if !guardInHdr {
				hdr.nodes = hdr.nodes[:0]
			}
			if len(keepConsts) > 0 {
				dstB := &f.blocks[constDstID]
				dstB.nodes = append(keepConsts, dstB.nodes...)
			}
			body.phis = hdr.phis
			hdr.phis = nil
			body.isLoopHdr = true
			hdr.isLoopHdr = false
			body.loopEndBlk = maxNatBlk
			hdr.loopEndBlk = railIRNoBlock
			hdr.loopDepth = pre.loopDepth
			if exit.loopDepth >= body.loopDepth {
				exit.loopDepth = pre.loopDepth
			}
			for _, pnid := range body.phis {
				f.nodes[pnid].block = bodyID
				p := &f.phis[f.nodes[pnid].arg0]
				p.block = bodyID
				livePhi := !f.nodes[pnid].dead
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == preID {
						inp.pred = prehdrID
					}
					if livePhi {
						useB := inp.pred
						if int(useB) >= nBlocks {
							useB = hdrID
						}
						recordExtraUse(inp.val, useB, bodyID)
					}
				}
			}

			if guardInHdr {
				hdr.term = irTermBranch
				hdr.termCond = guardCond
				if condTrueEntersBody {
					hdr.succ0 = prehdrID
					hdr.succ1 = exitID
				} else {
					hdr.succ0 = exitID
					hdr.succ1 = prehdrID
				}
				hdr.preds = []uint16{preID}
				body.preds = []uint16{prehdrID, latchID}
				exit.preds = []uint16{hdrID, latchID}
			} else {
				hdr.term = irTermJump
				hdr.succ0 = bodyID
				hdr.succ1 = railIRNoBlock
				hdr.termCond = railIRNoVal
				hdr.preds = []uint16{preID}

				body.preds = []uint16{hdrID, latchID}

				if alwaysEnters {
					if preIsJump {
						pre.term = irTermJump
						pre.succ0 = hdrID
						pre.succ1 = railIRNoBlock
						pre.termCond = railIRNoVal
					}
					if exitMultiPred {
						for i, p := range exit.preds {
							if p == hdrID {
								exit.preds[i] = latchID
							}
						}
						for _, pnid := range exit.phis {
							if f.nodes[pnid].dead {
								continue
							}
							ep := &f.phis[f.nodes[pnid].arg0]
							for k := uint16(0); k < ep.inCount; k++ {
								inp := &f.phiInputs[ep.inStart+uint32(k)]
								if inp.pred == hdrID {
									inp.pred = latchID
									if pi, ok := phiIdxOf[inp.val]; ok {
										inp.val = phiPairs[pi].nextVal
									}
									recordExtraUse(inp.val, latchID, exitID)
								}
							}
						}
					} else {
						exit.preds = []uint16{latchID}
					}
				} else {
					pre.term = irTermBranch
					pre.termCond = preCond
					if condTrueEntersBody {
						pre.succ0 = hdrID
						pre.succ1 = exitID
					} else {
						pre.succ0 = exitID
						pre.succ1 = hdrID
					}
					exit.preds = []uint16{preID, latchID}
				}
			}

			latch.term = irTermBranch
			latch.termCond = latchCond
			if condTrueEntersBody {
				latch.succ0 = bodyID
				latch.succ1 = exitID
			} else {
				latch.succ0 = exitID
				latch.succ1 = bodyID
			}

			guardPred := preID
			if guardInHdr {
				guardPred = hdrID
			}
			var exitRemap map[uint16]uint16
			for pi, pp := range phiPairs {
				if !phiNeedsExit[pi] {
					continue
				}
				if exitRemap == nil {
					exitRemap = make(map[uint16]uint16, len(phiPairs))
				}
				if alwaysEnters {
					exitRemap[pp.phiID] = pp.nextVal
					continue
				}
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: guardPred, val: pp.initVal},
					irPhiInput{pred: latchID, val: pp.nextVal},
				)
				recordExtraUse(pp.initVal, guardPred, exitID)
				recordExtraUse(pp.nextVal, latchID, exitID)
				exID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:       irPhi,
					typ:      f.nodes[pp.phiID].typ,
					arg0:     phiIdx,
					arg1:     railIRNoVal,
					arg2:     railIRNoVal,
					block:    exitID,
					physReg:  regNone,
					homeSlot: railIRNoSlot,
				})
				f.phis = append(f.phis, irPhiDesc{
					valID:   exID,
					block:   exitID,
					inStart: inStart,
					inCount: 2,
				})
				exit.phis = append(exit.phis, exID)
				exitRemap[pp.phiID] = exID
			}
			if len(exitRemap) > 0 {
				subEx := func(v uint16) uint16 {
					if nv, ok := exitRemap[v]; ok {
						return nv
					}
					return v
				}
				curRewriteEpoch++
				rewriteBodyBlks = rewriteBodyBlks[:0]
				rewritePhiBlks = rewritePhiBlks[:0]
				markRewrite := func(useBlk, phiBlk uint16) {
					if !dominates(exitID, useBlk) {
						return
					}
					if phiBlk == railIRNoBlock {
						if int(useBlk) < len(rewriteBodyEpoch) && rewriteBodyEpoch[useBlk] != curRewriteEpoch {
							rewriteBodyEpoch[useBlk] = curRewriteEpoch
							rewriteBodyBlks = append(rewriteBodyBlks, useBlk)
						}
					} else if int(phiBlk) < len(rewritePhiEpoch) && rewritePhiEpoch[phiBlk] != curRewriteEpoch {
						rewritePhiEpoch[phiBlk] = curRewriteEpoch
						rewritePhiBlks = append(rewritePhiBlks, phiBlk)
					}
				}
				for oldV := range exitRemap {
					if int(oldV) < nInitNodes {
						for ui := useOff[oldV]; ui < useOff[oldV+1]; ui++ {
							u := useBuf[ui]
							markRewrite(u.useBlk, u.phiBlk)
						}
					}
				}
				for _, eu := range extraUses {
					if _, ok := exitRemap[eu.val]; ok {
						markRewrite(eu.useBlk, eu.phiBlk)
					}
				}
				for _, bid := range rewriteBodyBlks {
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						nv := subEx(b.termCond)
						if nv != b.termCond {
							b.termCond = nv
							recordExtraUse(nv, bid, railIRNoBlock)
						}
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() {
							continue
						}
						switch nd.op {
						case irCall, irCallIndirect:
							for k := uint16(0); k < nd.arg1; k++ {
								ov := f.extraArgs[nd.arg0+k]
								nv := subEx(ov)
								if nv != ov {
									f.extraArgs[nd.arg0+k] = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
							if nd.op == irCallIndirect {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						case irSelect, irMemCopy, irMemFill:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg1); nv != nd.arg1 {
								nd.arg1 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg2); nv != nd.arg2 {
								nd.arg2 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
						case irLoad:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.sub&irMemConstBaseFlag != 0 {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						case irStore:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg1); nv != nd.arg1 {
								nd.arg1 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.sub&irMemConstBaseFlag != 0 {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						default:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
								if nv := subEx(nd.arg1); nv != nd.arg1 {
									nd.arg1 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						}
					}
				}
				for _, bid := range rewritePhiBlks {
					b := &f.blocks[bid]
					for _, pnid := range b.phis {
						if f.nodes[pnid].dead {
							continue
						}
						p := &f.phis[f.nodes[pnid].arg0]
						for k := uint16(0); k < p.inCount; k++ {
							inp := &f.phiInputs[p.inStart+uint32(k)]
							if inp.pred != railIRNoBlock && int(inp.pred) < len(rpoIdx) && rpoIdx[inp.pred] >= 0 && dominates(exitID, inp.pred) {
								if nv := subEx(inp.val); nv != inp.val {
									inp.val = nv
									recordExtraUse(nv, inp.pred, bid)
								}
							}
						}
					}
				}
			}

			touched[preID] = true
			touched[hdrID] = true
			retiredHdr[hdrID] = true
			touched[bodyID] = true
			touched[latchID] = true
			touched[exitID] = true
			rotated = true
		}
		if !rotated {
			break
		}
		anyRotated = true
		f.computeRPO()
		if !skippedTouched {
			break
		}
	}
	return anyRotated
}

// unrollCountedLoops performs exact 2x scalar unrolling on tight single-block
// bottom-tested call-free loops whose constant trip count T is guaranteed even
// (T >= 4 && T%2 == 0). Halves branch/latch overhead and exposes back-to-back
// loads/stores & independent ALU chains with zero epilogue and exact trap/FP order.
func (f *irFunc) unrollCountedLoops() bool {
	nBlocks := len(f.blocks)
	if nBlocks < 2 || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	unrolledAny := false
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var outUses irOutUseIndex
	outUsesBuilt := false
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := make([]uint16, 0, 16)
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
			continue
		}
		var condTrueLoops bool
		if hdr.succ0 == hdrID && hdr.succ1 != hdrID && hdr.succ1 != railIRNoBlock {
			condTrueLoops = true
		} else if hdr.succ1 == hdrID && hdr.succ0 != hdrID && hdr.succ0 != railIRNoBlock {
			condTrueLoops = false
		} else {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == hdrID && hdr.preds[1] != hdrID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == hdrID && hdr.preds[0] != hdrID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		if preID == railIRNoBlock || len(hdr.phis) == 0 {
			continue
		}
		liveHdrPhis := 0
		for _, pnid := range hdr.phis {
			if !f.nodes[pnid].dead {
				liveHdrPhis++
			}
		}
		if liveHdrPhis == 0 || liveHdrPhis > 8 {
			continue
		}

		// Require tight call-free body (<= 24 for 2x unroll, <= 36 for full const-trip unroll).
		liveBody := 0
		okBody := true
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi:
				okBody = false
			}
			if !okBody {
				break
			}
			if !nd.op.isConst() {
				liveBody++
				if liveBody > 40 {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 || len(f.nodes)+2*len(hdr.nodes)+8 >= railIRMaxNodes {
			continue
		}

		// Collect live header Phis and their (initVal, nextVal) pairs.
		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		phis := make([]uPhi, 0, len(hdr.phis))
		phiByID := make(map[uint16]int, len(hdr.phis))
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == hdrID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phiByID[pnid] = len(phis)
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 {
			continue
		}

		// Match exact constant even trip count on hdr.termCond.
		condNd := &f.nodes[hdr.termCond]
		if condNd.dead || condNd.block != hdrID {
			continue
		}
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || nextNd.block != hdrID || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))

			// Check condNd tests up.nextVal against a constant limit.
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.op == irI32Eqz && condNd.arg0 == up.nextVal && !condTrueLoops {
				op, c1s, c1u, matched = irI32Ne, 0, 0, true
			} else if condNd.arg0 == up.nextVal && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		fullUnroll := exactTrips >= 2 && exactTrips <= 12 && int64(liveBody)*exactTrips <= 320 &&
			len(f.nodes)+int(exactTrips)*len(hdr.nodes)+32 < railIRMaxNodes
		if !fullUnroll && !(liveBody <= 24 && exactTrips >= 4 && exactTrips%2 == 0) {
			continue
		}
		if f.isSIMDArrayVectorizable(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDCopyLoop(hdrID) || f.isSIMDReduceLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) || f.isSIMDMapLoop(hdrID) {
			continue
		}

		origNodes := make([]uint16, len(hdr.nodes))
		copy(origNodes, hdr.nodes)
		var cloneMap map[uint16]uint16
		if fullUnroll {
			// Full constant-trip unrolling: eliminate loop backedge & Phis completely
			// so GVN folds constant IV arithmetic and outer loops become inner loops.
			origSnap := make([]irNode, len(origNodes))
			for i, nid := range origNodes {
				origSnap[i] = f.nodes[nid]
			}
			rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
				switch nd.op {
				case irSelect:
					nd.arg0 = mv(nd.arg0)
					nd.arg1 = mv(nd.arg1)
					nd.arg2 = mv(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase:
				case irLoad:
					nd.arg0 = mv(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = mv(nd.arg2)
					}
				case irStore:
					nd.arg0 = mv(nd.arg0)
					nd.arg1 = mv(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = mv(nd.arg2)
					}
				default:
					nd.arg0 = mv(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = mv(nd.arg1)
					}
				}
			}
			curMap := make(map[uint16]uint16, len(phis)+len(origNodes))
			for _, up := range phis {
				curMap[up.phiID] = up.initVal
			}
			mapCur := func(v uint16) uint16 {
				if nv, ok := curMap[v]; ok {
					return nv
				}
				return v
			}
			// Iteration 0: rewrite existing hdr.nodes in-place substituting phi -> initVal.
			for _, nid := range origNodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() {
					rewriteNodeArgs(nd, mapCur)
				}
				curMap[nid] = nid
			}
			// Iterations 1..exactTrips-1: clone from origSnap feeding previous nextVals.
			for iter := int64(1); iter < exactTrips; iter++ {
				nextMap := make(map[uint16]uint16, len(phis)+len(origNodes))
				for _, up := range phis {
					nextMap[up.phiID] = mapCur(up.nextVal)
				}
				mapNext := func(v uint16) uint16 {
					if nv, ok := nextMap[v]; ok {
						return nv
					}
					return v
				}
				for i, nid := range origNodes {
					orig := origSnap[i]
					if orig.dead {
						continue
					}
					if orig.op.isConst() {
						nextMap[nid] = nid
						continue
					}
					c := orig
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					rewriteNodeArgs(&c, mapNext)
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					hdr.nodes = append(hdr.nodes, newID)
					nextMap[nid] = newID
				}
				curMap = nextMap
			}
			cloneMap = curMap
			// Remove loop backedge and convert hdr to a straight-line jump to exitID.
			exitID := hdr.succ1
			if !condTrueLoops {
				exitID = hdr.succ0
			}
			for _, up := range phis {
				f.nodes[up.phiID].dead = true
			}
			hdr.phis = hdr.phis[:0]
			hdr.isLoopHdr = false
			hdr.term = irTermJump
			hdr.succ0 = exitID
			hdr.succ1 = railIRNoBlock
			hdr.termCond = railIRNoVal
			newPreds := hdr.preds[:0]
			for _, p := range hdr.preds {
				if p != hdrID {
					newPreds = append(newPreds, p)
				}
			}
			hdr.preds = newPreds
		} else {
			// Clone hdr.nodes once for iteration 1, mapping each header Phi -> its iter-0 nextVal.
			cloneMap = make(map[uint16]uint16, len(phis)+len(origNodes))
			for _, up := range phis {
				cloneMap[up.phiID] = up.nextVal
			}
			mapV := func(v uint16) uint16 {
				if v == railIRNoVal {
					return v
				}
				if nv, ok := cloneMap[v]; ok {
					return nv
				}
				return v
			}
			for _, nid := range origNodes {
				orig := f.nodes[nid]
				if orig.dead {
					continue
				}
				if orig.op.isConst() {
					cloneMap[nid] = nid
					continue
				}
				c := orig
				c.physReg = regNone
				c.homeSlot = railIRNoSlot
				switch c.op {
				case irSelect:
					c.arg0 = mapV(c.arg0)
					c.arg1 = mapV(c.arg1)
					c.arg2 = mapV(c.arg2)
				case irGlobalGet, irMemSize, irHostConstBase:
				case irLoad:
					c.arg0 = mapV(c.arg0)
					if c.sub&irMemConstBaseFlag != 0 {
						c.arg2 = mapV(c.arg2)
					}
				case irStore:
					c.arg0 = mapV(c.arg0)
					c.arg1 = mapV(c.arg1)
					if c.sub&irMemConstBaseFlag != 0 {
						c.arg2 = mapV(c.arg2)
					}
				default:
					c.arg0 = mapV(c.arg0)
					if c.arg1 != railIRNoVal && c.op != irCopy && c.op != irHostBase && c.op != irGlobalSet && c.op != irI32Eqz && c.op != irI64Eqz {
						c.arg1 = mapV(c.arg1)
					}
					// Fold chained constant IV updates: (x + C1) + C2 -> x + (C1 + C2)
					// so iter-0's dead IV increment is eliminated by runDCE!
					if c.op == irI32Add && f.nodes[c.arg1].op == irConstI32 && f.nodes[c.arg0].op == irI32Add && f.nodes[f.nodes[c.arg0].arg1].op == irConstI32 {
						sum := uint32(f.nodes[f.nodes[c.arg0].arg1].imm64) + uint32(f.nodes[c.arg1].imm64)
						cNew := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(sum), block: hdrID,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						hdr.nodes = append(hdr.nodes, cNew)
						c.arg0 = f.nodes[c.arg0].arg0
						c.arg1 = cNew
					} else if c.op == irI64Add && f.nodes[c.arg1].op == irConstI64 && f.nodes[c.arg0].op == irI64Add && f.nodes[f.nodes[c.arg0].arg1].op == irConstI64 {
						sum := f.nodes[f.nodes[c.arg0].arg1].imm64 + f.nodes[c.arg1].imm64
						cNew := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI64, typ: mtI64, imm64: sum, block: hdrID,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						hdr.nodes = append(hdr.nodes, cNew)
						c.arg0 = f.nodes[c.arg0].arg0
						c.arg1 = cNew
					}
				}
				// Fold 64-bit host-pointer offset adds directly into iter-1 loads/stores:
				// load([p + C1] + off) -> load([p] + (off + C1)) so iter-0 & iter-1 pair into LDP/STP!
				if (c.op == irLoad || c.op == irStore) && c.sub&irMemHostBaseFlag != 0 && c.arg0 != railIRNoVal {
					aNd := &f.nodes[c.arg0]
					if aNd.op == irI64Add && aNd.arg1 != railIRNoVal && f.nodes[aNd.arg1].op == irConstI64 {
						addC := int64(f.nodes[aNd.arg1].imm64)
						if addC > 0 && addC <= 4095 {
							newOff := uint64(c.imm32) + uint64(addC)
							if newOff <= 0x7FFFFFFF {
								c.arg0 = aNd.arg0
								c.imm32 = uint32(newOff)
							}
						}
					}
				}
				newID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, c)
				hdr.nodes = append(hdr.nodes, newID)
				cloneMap[nid] = newID
			}

			// Update hdr.termCond to iteration-1's comparison and backedge Phi inputs to iter-1 nextVals.
			hdr.termCond = mapV(hdr.termCond)
			for _, up := range phis {
				p := &f.phis[f.nodes[up.phiID].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == hdrID {
						inp.val = mapV(up.nextVal)
					}
				}
			}
		}

		// Rewrite any outside uses (in blocks != hdrID, or Phi inputs from pred == hdrID)
		// of hdr.phis -> iter-0 nextVal and hdr.nodes -> iter-1 cloneMap[nid].
		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}
		if len(useBlkEpoch) < len(f.blocks) {
			useBlkEpoch = irArenaMake[uint32](f.tmpArena, len(f.blocks)+32)
			curUseEp = 0
		}
		curUseEp++
		candBlks = candBlks[:0]
		for oldV := range cloneMap {
			outUses.forEachUseBlock(oldV, func(bid uint16) {
				if bid != hdrID && int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		for _, bid := range candBlks {
			b := &f.blocks[bid]
			subOut := func(v uint16) uint16 {
				if nv, ok := cloneMap[v]; ok {
					if nv != v {
						outUses.addExtra(nv, bid)
					}
					return nv
				}
				return v
			}
			if b.termCond != railIRNoVal {
				b.termCond = subOut(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = subOut(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subOut(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					nd.arg2 = subOut(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subOut(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				case irStore:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				default:
					nd.arg0 = subOut(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subOut(nd.arg1)
					}
				}
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					inp.val = subOut(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	if f.unrollTopTestedCountedLoops() {
		unrolledAny = true
	}
	if f.unrollCountedTrapChainLoops() {
		unrolledAny = true
	}
	return unrolledAny
}

// unrollCountedTrapChainLoops fully unrolls small constant-trip bottom-tested
// loops whose body is a linear chain of 2..12 blocks exiting only to cold trap
// blocks (e.g. Virgil/Swift/Pascal bounds- or overflow-checked 3x3 kernels).
func (f *irFunc) unrollCountedTrapChainLoops() bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	isPureColdTrap := func(bid uint16) bool {
		for hops := 0; hops < 2; hops++ {
			if bid == railIRNoBlock || int(bid) >= len(f.blocks) {
				return false
			}
			tb := &f.blocks[bid]
			if len(tb.phis) != 0 {
				return false
			}
			for _, nid := range tb.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() && nd.op != irNop && nd.op != irUnreachable {
					return false
				}
			}
			if tb.term == irTermTrap {
				return true
			}
			if tb.term == irTermJump && tb.succ0 != bid {
				bid = tb.succ0
				continue
			}
			return false
		}
		return false
	}
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)
	unrolledAny := false
	for _, hdrID := range rpoSnap {
		if len(f.blocks) >= railIRMaxBlocks-64 || len(f.nodes) >= railIRMaxNodes-128 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || len(hdr.phis) == 0 {
			continue
		}
		var chain [12]uint16
		var trapSucc [12]uint16
		var contOnTrue [12]bool
		chain[0] = hdrID
		k := 1
		var latchID, exitID uint16 = railIRNoBlock, railIRNoBlock
		var condTrueLoops bool
		cur := hdrID
		for k < len(chain) {
			cb := &f.blocks[cur]
			if cb.term == irTermJump && cb.succ0 != railIRNoBlock && cb.succ0 != hdrID && cb.succ0 != cur {
				nxt := cb.succ0
				nb := &f.blocks[nxt]
				if nb.isLoopHdr || len(nb.preds) != 1 || nb.preds[0] != cur || len(nb.phis) != 0 {
					break
				}
				trapSucc[k-1] = railIRNoBlock
				chain[k] = nxt
				k++
				cur = nxt
				continue
			}
			if cb.term == irTermBranch && cb.termCond != railIRNoVal && cb.succ0 != cb.succ1 {
				if cur != hdrID && (cb.succ0 == hdrID || cb.succ1 == hdrID) {
					latchID = cur
					if cb.succ0 == hdrID {
						exitID, condTrueLoops = cb.succ1, true
					} else {
						exitID, condTrueLoops = cb.succ0, false
					}
					break
				}
				var nxt, trp uint16 = railIRNoBlock, railIRNoBlock
				var ct bool
				if isPureColdTrap(cb.succ1) && cb.succ0 != railIRNoBlock && cb.succ0 != hdrID {
					nxt, trp, ct = cb.succ0, cb.succ1, true
				} else if isPureColdTrap(cb.succ0) && cb.succ1 != railIRNoBlock && cb.succ1 != hdrID {
					nxt, trp, ct = cb.succ1, cb.succ0, false
				}
				if nxt == railIRNoBlock {
					break
				}
				nb := &f.blocks[nxt]
				if nb.isLoopHdr || len(nb.preds) != 1 || nb.preds[0] != cur || len(nb.phis) != 0 {
					break
				}
				trapSucc[k-1] = trp
				contOnTrue[k-1] = ct
				chain[k] = nxt
				k++
				cur = nxt
				continue
			}
			break
		}
		if latchID == railIRNoBlock || exitID == railIRNoBlock || exitID == hdrID || k < 2 {
			continue
		}
		inChain := make(map[uint16]bool, k)
		for ci := 0; ci < k; ci++ {
			inChain[chain[ci]] = true
		}
		if inChain[exitID] {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == latchID && hdr.preds[1] != latchID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == latchID && hdr.preds[0] != latchID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		if preID == railIRNoBlock || inChain[preID] {
			continue
		}

		liveBody, totalNodes := 0, 0
		okBody := true
		for ci := 0; ci < k && okBody; ci++ {
			b := &f.blocks[chain[ci]]
			totalNodes += len(b.nodes)
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi:
					okBody = false
				}
				if !okBody {
					break
				}
				if !nd.op.isConst() {
					liveBody++
					if liveBody > 56 {
						okBody = false
						break
					}
				}
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}

		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		var phis []uPhi
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for j := uint16(0); j < p.inCount; j++ {
				inp := f.phiInputs[p.inStart+uint32(j)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == latchID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 || len(phis) > 8 {
			continue
		}

		condNd := &f.nodes[f.blocks[latchID].termCond]
		if condNd.dead || !inChain[condNd.block] {
			continue
		}
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || !inChain[nextNd.block] || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.op == irI32Eqz && condNd.arg0 == up.nextVal && !condTrueLoops {
				op, c1s, c1u, matched = irI32Ne, 0, 0, true
			} else if condNd.arg0 == up.nextVal && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			} else if condNd.arg1 == up.nextVal && condNd.arg0 != railIRNoVal && f.nodes[condNd.arg0].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg0].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg0].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				switch op {
				case irI32GtS:
					op = irI32LtS
				case irI32GeS:
					op = irI32LeS
				case irI32GtU:
					op = irI32LtU
				case irI32LtS:
					op = irI32GtS
				case irI32Ne:
				default:
					op = irNop
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		if exactTrips < 2 || exactTrips > 12 || int64(liveBody)*exactTrips > 480 ||
			len(f.nodes)+int(exactTrips)*totalNodes+32 >= railIRMaxNodes ||
			len(f.blocks)+int(exactTrips-1)*k+8 >= railIRMaxBlocks {
			continue
		}

		origBlkNodes := make([][]uint16, k)
		origBlkSnaps := make([][]irNode, k)
		origTermCond := make([]uint16, k)
		for ci := 0; ci < k; ci++ {
			b := &f.blocks[chain[ci]]
			origBlkNodes[ci] = make([]uint16, len(b.nodes))
			copy(origBlkNodes[ci], b.nodes)
			origBlkSnaps[ci] = make([]irNode, len(b.nodes))
			for ni, nid := range b.nodes {
				origBlkSnaps[ci][ni] = f.nodes[nid]
			}
			origTermCond[ci] = b.termCond
		}
		rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
			switch nd.op {
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				nd.arg2 = mv(nd.arg2)
			case irGlobalGet, irMemSize, irHostConstBase:
			case irLoad:
				nd.arg0 = mv(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			case irStore:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			default:
				nd.arg0 = mv(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = mv(nd.arg1)
				}
			}
		}

		curMap := make(map[uint16]uint16, len(phis)+totalNodes)
		for _, up := range phis {
			curMap[up.phiID] = up.initVal
		}
		mapCur := func(v uint16) uint16 {
			if nv, ok := curMap[v]; ok {
				return nv
			}
			return v
		}
		for ci := 0; ci < k; ci++ {
			for _, nid := range origBlkNodes[ci] {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() {
					rewriteNodeArgs(nd, mapCur)
				}
				curMap[nid] = nid
			}
			if ci < k-1 && f.blocks[chain[ci]].termCond != railIRNoVal {
				f.blocks[chain[ci]].termCond = mapCur(f.blocks[chain[ci]].termCond)
			}
		}

		prevLatch := latchID
		baseDepth := f.blocks[hdrID].loopDepth
		if baseDepth > 0 {
			baseDepth--
		}
		for iter := int64(1); iter < exactTrips; iter++ {
			nextMap := make(map[uint16]uint16, len(phis)+totalNodes)
			for _, up := range phis {
				nextMap[up.phiID] = mapCur(up.nextVal)
			}
			mapNext := func(v uint16) uint16 {
				if nv, ok := nextMap[v]; ok {
					return nv
				}
				return v
			}
			var newChain [12]uint16
			for ci := 0; ci < k; ci++ {
				newID := uint16(len(f.blocks))
				newChain[ci] = newID
				f.blocks = append(f.blocks, irBlock{
					loopDepth:  baseDepth,
					loopEndBlk: railIRNoBlock,
				})
			}
			pl := &f.blocks[prevLatch]
			pl.term = irTermJump
			pl.termCond = railIRNoVal
			pl.succ0 = newChain[0]
			pl.succ1 = railIRNoBlock
			f.blocks[newChain[0]].preds = []uint16{prevLatch}

			for ci := 0; ci < k; ci++ {
				nbID := newChain[ci]
				if ci > 0 {
					f.blocks[nbID].preds = []uint16{newChain[ci-1]}
				}
				for ni, nid := range origBlkNodes[ci] {
					orig := origBlkSnaps[ci][ni]
					if orig.dead {
						continue
					}
					if orig.op.isConst() {
						nextMap[nid] = nid
						continue
					}
					c := orig
					c.block = nbID
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					rewriteNodeArgs(&c, mapNext)
					newNID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.blocks[nbID].nodes = append(f.blocks[nbID].nodes, newNID)
					nextMap[nid] = newNID
				}
				if ci < k-1 {
					if trapSucc[ci] == railIRNoBlock {
						f.blocks[nbID].term = irTermJump
						f.blocks[nbID].succ0 = newChain[ci+1]
						f.blocks[nbID].succ1 = railIRNoBlock
						f.blocks[nbID].termCond = railIRNoVal
					} else {
						f.blocks[nbID].term = irTermBranch
						f.blocks[nbID].termCond = mapNext(origTermCond[ci])
						if contOnTrue[ci] {
							f.blocks[nbID].succ0 = newChain[ci+1]
							f.blocks[nbID].succ1 = trapSucc[ci]
						} else {
							f.blocks[nbID].succ0 = trapSucc[ci]
							f.blocks[nbID].succ1 = newChain[ci+1]
						}
						f.blocks[trapSucc[ci]].preds = append(f.blocks[trapSucc[ci]].preds, nbID)
					}
				}
			}
			prevLatch = newChain[k-1]
			curMap = nextMap
		}

		ll := &f.blocks[prevLatch]
		ll.term = irTermJump
		ll.termCond = railIRNoVal
		ll.succ0 = exitID
		ll.succ1 = railIRNoBlock

		for _, up := range phis {
			f.nodes[up.phiID].dead = true
		}
		hdr = &f.blocks[hdrID]
		hdr.phis = hdr.phis[:0]
		hdr.isLoopHdr = false
		newHdrPreds := hdr.preds[:0]
		for _, p := range hdr.preds {
			if p != latchID {
				newHdrPreds = append(newHdrPreds, p)
			}
		}
		hdr.preds = newHdrPreds

		eb := &f.blocks[exitID]
		for pi, p := range eb.preds {
			if p == latchID {
				eb.preds[pi] = prevLatch
			}
		}
		for _, pnid := range eb.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for j := uint16(0); j < p.inCount; j++ {
				inp := &f.phiInputs[p.inStart+uint32(j)]
				if inp.pred == latchID {
					inp.pred = prevLatch
				}
			}
		}

		subOut := func(v uint16) uint16 {
			if nv, ok := curMap[v]; ok {
				return nv
			}
			return v
		}
		for _, obid := range rpoSnap {
			if inChain[obid] {
				continue
			}
			ob := &f.blocks[obid]
			if ob.termCond != railIRNoVal {
				ob.termCond = subOut(ob.termCond)
			}
			for _, nid := range ob.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for j := uint16(0); j < nd.arg1; j++ {
						f.extraArgs[nd.arg0+j] = subOut(f.extraArgs[nd.arg0+j])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subOut(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					nd.arg2 = subOut(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subOut(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				case irStore:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				default:
					nd.arg0 = subOut(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subOut(nd.arg1)
					}
				}
			}
			for _, pnid := range ob.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for j := uint16(0); j < p.inCount; j++ {
					inp := &f.phiInputs[p.inStart+uint32(j)]
					inp.val = subOut(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	return unrolledAny
}

func (f *irFunc) unrollTopTestedCountedLoops() bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	swapCmp := func(op irOp) irOp {
		switch op {
		case irI32Eq, irI32Ne:
			return op
		case irI32LtS:
			return irI32GtS
		case irI32LeS:
			return irI32GeS
		case irI32GtS:
			return irI32LtS
		case irI32GeS:
			return irI32LeS
		case irI32LtU:
			return irI32GtU
		case irI32LeU:
			return irI32GeU
		case irI32GtU:
			return irI32LtU
		case irI32GeU:
			return irI32LeU
		default:
			return irNop
		}
	}
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)
	unrolledAny := false
	for _, hdrID := range rpoSnap {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
			continue
		}
		if hdr.succ0 == hdrID || hdr.succ1 == hdrID || hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 {
			continue
		}
		var bodyID, exitID uint16 = railIRNoBlock, railIRNoBlock
		var trueEntersBody bool
		isSinglePredLatch := func(cid uint16) bool {
			cb := &f.blocks[cid]
			return cb.term == irTermJump && cb.succ0 == hdrID && len(cb.preds) == 1 && cb.preds[0] == hdrID && len(cb.phis) == 0
		}
		if isSinglePredLatch(hdr.succ0) {
			bodyID, exitID, trueEntersBody = hdr.succ0, hdr.succ1, true
		} else if isSinglePredLatch(hdr.succ1) {
			bodyID, exitID, trueEntersBody = hdr.succ1, hdr.succ0, false
		} else {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == bodyID && hdr.preds[1] != bodyID && hdr.preds[1] != hdrID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == bodyID && hdr.preds[0] != bodyID && hdr.preds[0] != hdrID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		if f.isSIMDArrayVectorizable(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDCopyLoop(hdrID) || f.isSIMDReduceLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) || f.isSIMDMapLoop(hdrID) {
			continue
		}

		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		var phis []uPhi
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == bodyID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 || len(phis) > 8 {
			continue
		}

		okHdr := true
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if !nd.op.isPure() {
				okHdr = false
				break
			}
		}
		if !okHdr {
			continue
		}

		body := &f.blocks[bodyID]
		liveBody := 0
		okBody := true
		for _, nid := range body.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi:
				okBody = false
			}
			if !okBody {
				break
			}
			if !nd.op.isConst() {
				liveBody++
				if liveBody > 40 {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}

		cndID := hdr.termCond
		for peel := 0; peel < 2; peel++ {
			cn := &f.nodes[cndID]
			if cn.dead || cn.block != hdrID {
				break
			}
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
				cndID = cn.arg0
				trueEntersBody = !trueEntersBody
			} else if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0 {
					cndID = cn.arg0
					trueEntersBody = !trueEntersBody
				} else if f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0 {
					cndID = cn.arg1
					trueEntersBody = !trueEntersBody
				} else {
					break
				}
			} else {
				break
			}
		}
		condNd := &f.nodes[cndID]
		if condNd.dead || condNd.block != hdrID {
			continue
		}

		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || nextNd.block != bodyID || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.arg0 == up.phiID && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !trueEntersBody {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			} else if condNd.arg1 == up.phiID && condNd.arg0 != railIRNoVal && f.nodes[condNd.arg0].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg0].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg0].imm64))
				op = swapCmp(condNd.op)
				if op != irNop && !trueEntersBody {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		if exactTrips < 2 || exactTrips > 12 || int64(liveBody)*exactTrips > 320 ||
			len(f.nodes)+int(exactTrips)*len(body.nodes)+32 >= railIRMaxNodes {
			continue
		}

		hdrNonConst := make(map[uint16]bool, len(hdr.nodes))
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				hdrNonConst[nid] = true
			}
		}
		hdrEscapes := false
		if len(hdrNonConst) > 0 {
			checkUse := func(v uint16) {
				if hdrNonConst[v] {
					hdrEscapes = true
				}
			}
			for _, bid := range f.rpo {
				if bid == hdrID {
					continue
				}
				b := &f.blocks[bid]
				checkUse(b.termCond)
				for _, pnid := range b.phis {
					if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						checkUse(f.phiInputs[p.inStart+uint32(k)].val)
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					if nd.op == irCall || nd.op == irCallIndirect {
						for k := uint16(0); k < nd.arg1; k++ {
							checkUse(f.extraArgs[nd.arg0+k])
						}
						if nd.op == irCallIndirect {
							checkUse(nd.arg2)
						}
						continue
					}
					checkUse(nd.arg0)
					if nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						checkUse(nd.arg1)
					}
					if nd.op == irSelect || nd.op == irMemCopy || nd.op == irMemFill || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
						checkUse(nd.arg2)
					}
				}
				if hdrEscapes {
					break
				}
			}
		}
		if hdrEscapes {
			continue
		}

		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				f.nodes[nid].dead = true
			}
		}

		origBodyNodes := make([]uint16, len(body.nodes))
		copy(origBodyNodes, body.nodes)
		origSnap := make([]irNode, len(origBodyNodes))
		for i, nid := range origBodyNodes {
			origSnap[i] = f.nodes[nid]
			if !f.nodes[nid].dead && f.nodes[nid].op.isConst() {
				f.nodes[nid].block = hdrID
				hdr.nodes = append(hdr.nodes, nid)
			} else if !f.nodes[nid].dead {
				f.nodes[nid].dead = true
			}
		}

		rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
			switch nd.op {
			case irSelect, irMemCopy, irMemFill:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				nd.arg2 = mv(nd.arg2)
			case irGlobalGet, irMemSize, irHostConstBase:
			case irLoad:
				nd.arg0 = mv(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			case irStore:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			default:
				nd.arg0 = mv(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = mv(nd.arg1)
				}
			}
		}

		var curMap map[uint16]uint16
		for iter := int64(0); iter < exactTrips; iter++ {
			nextMap := make(map[uint16]uint16, len(phis)+len(origBodyNodes))
			for _, up := range phis {
				if iter == 0 {
					nextMap[up.phiID] = up.initVal
				} else {
					v := up.nextVal
					if nv, ok := curMap[v]; ok {
						v = nv
					}
					nextMap[up.phiID] = v
				}
			}
			mapNext := func(v uint16) uint16 {
				if nv, ok := nextMap[v]; ok {
					return nv
				}
				return v
			}
			for i, nid := range origBodyNodes {
				orig := origSnap[i]
				if orig.dead {
					continue
				}
				if orig.op.isConst() {
					nextMap[nid] = nid
					continue
				}
				c := orig
				c.block = hdrID
				c.physReg = regNone
				c.homeSlot = railIRNoSlot
				rewriteNodeArgs(&c, mapNext)
				newID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, c)
				hdr.nodes = append(hdr.nodes, newID)
				nextMap[nid] = newID
			}
			curMap = nextMap
		}

		finalPhiMap := make(map[uint16]uint16, len(phis))
		for _, up := range phis {
			v := up.nextVal
			if nv, ok := curMap[v]; ok {
				v = nv
			}
			finalPhiMap[up.phiID] = v
			f.nodes[up.phiID].dead = true
		}

		hdr.phis = hdr.phis[:0]
		hdr.isLoopHdr = false
		hdr.term = irTermJump
		hdr.succ0 = exitID
		hdr.succ1 = railIRNoBlock
		hdr.termCond = railIRNoVal
		newPreds := hdr.preds[:0]
		for _, p := range hdr.preds {
			if p != bodyID {
				newPreds = append(newPreds, p)
			}
		}
		hdr.preds = newPreds

		body.nodes = body.nodes[:0]
		body.term = irTermTrap
		body.succ0 = railIRNoBlock
		body.succ1 = railIRNoBlock
		body.termCond = railIRNoVal
		body.preds = body.preds[:0]

		subOut := func(v uint16) uint16 {
			if nv, ok := finalPhiMap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range f.rpo {
			if bid == hdrID || bid == bodyID {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = subOut(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = subOut(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subOut(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					nd.arg2 = subOut(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subOut(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				case irStore:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				default:
					nd.arg0 = subOut(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subOut(nd.arg1)
					}
				}
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					inp.val = subOut(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	if unrolledAny {
		f.computeRPO()
	}
	return unrolledAny
}

// foldUnrolledConstants folds constant arithmetic, identities (x+0, x*1, x*0),
// and affine address distributions ((x+C1)*C2 -> x*C2 + C1*C2, (x+C1)+C2 -> x+(C1+C2),
// (x+C1)<<S -> (x<<S)+(C1<<S)) exposed by full constant-trip loop unrolling.
func (f *irFunc) foldUnrolledConstants() bool {
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			a0, a1 := nd.arg0, nd.arg1
			var c0, c1 uint64
			has0 := a0 != railIRNoVal && int(a0) < len(f.nodes) && (f.nodes[a0].op == irConstI32 || f.nodes[a0].op == irConstI64)
			if has0 {
				c0 = f.nodes[a0].imm64
			}
			has1 := a1 != railIRNoVal && int(a1) < len(f.nodes) && (f.nodes[a1].op == irConstI32 || f.nodes[a1].op == irConstI64)
			if has1 {
				c1 = f.nodes[a1].imm64
			}
			setConst32 := func(v uint32) {
				nd.op = irConstI32
				nd.typ = mtI32
				nd.imm64 = uint64(v)
				nd.arg0 = railIRNoVal
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				nd.remat = true
				changed = true
			}
			setConst64 := func(v uint64) {
				nd.op = irConstI64
				nd.typ = mtI64
				nd.imm64 = v
				nd.arg0 = railIRNoVal
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				nd.remat = true
				changed = true
			}
			setCopy := func(src uint16) {
				nd.op = irCopy
				nd.arg0 = src
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				changed = true
			}
			switch nd.op {
			case irCopy:
				if has0 {
					if f.nodes[a0].op == irConstI32 {
						setConst32(uint32(c0))
					} else {
						setConst64(c0)
					}
				}
			case irI64ExtendI32S:
				if has0 {
					setConst64(uint64(int64(int32(uint32(c0)))))
				}
			case irI64ExtendI32U:
				if has0 {
					setConst64(uint64(uint32(c0)))
				}
			case irI32WrapI64:
				if has0 {
					setConst32(uint32(c0))
				}
			case irI32Eqz:
				if has0 {
					if uint32(c0) == 0 {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			case irI32Add:
				if has0 && has1 {
					setConst32(uint32(c0) + uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.nodes) < railIRMaxNodes-2 {
					// Fold (x + C1) + C2 -> x + (C1 + C2)
					x, k2 := a0, uint32(c1)
					if has0 {
						x, k2 = a1, uint32(c0)
					}
					xn := &f.nodes[x]
					if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
						var base uint16 = railIRNoVal
						var k1 uint32
						if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
							base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
						} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
							base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
						}
						if base != railIRNoVal {
							sum := k1 + k2
							if sum == 0 {
								setCopy(base)
							} else {
								cID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: uint64(sum),
									arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
									block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = cID
								ni++
								nd = &f.nodes[nid]
								nd.arg0 = base
								nd.arg1 = cID
								changed = true
							}
						}
					}
				}
			case irI32Sub:
				if has0 && has1 {
					setConst32(uint32(c0) - uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				}
			case irI32Mul:
				if has0 && has1 {
					setConst32(uint32(c0) * uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 1 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.nodes) < railIRMaxNodes-4 {
					x, k2, k2ID := a0, uint32(c1), a1
					if has0 {
						x, k2, k2ID = a1, uint32(c0), a0
					}
					if k2 > 1 && (k2&(k2-1)) == 0 {
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(bits.TrailingZeros32(k2)),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						b.nodes = append(b.nodes, 0)
						copy(b.nodes[ni+1:], b.nodes[ni:])
						b.nodes[ni] = cID
						ni++
						nd = &f.nodes[nid]
						nd.op = irI32Shl
						nd.arg0 = x
						nd.arg1 = cID
						changed = true
					} else {
						// Distribute (x + C1) * C2 -> (x * C2) + (C1 * C2) (exact mod 2^32)
						xn := &f.nodes[x]
						if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
							var base uint16 = railIRNoVal
							var k1 uint32
							if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
								base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
							} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
								base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
							}
							if base != railIRNoVal {
								mulID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Mul, typ: mtI32,
									arg0: base, arg1: k2ID, arg2: railIRNoVal,
									block: bid, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = mulID
								ni++
								cID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: uint64(k1 * k2),
									arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
									block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = cID
								ni++
								nd = &f.nodes[nid]
								nd.op = irI32Add
								nd.arg0 = mulID
								nd.arg1 = cID
								changed = true
							}
						}
					}
				}
			case irI32Shl:
				if has0 && has1 {
					setConst32(uint32(c0) << (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				} else if has1 && !has0 && len(f.nodes) < railIRMaxNodes-4 {
					sh := uint32(c1) & 31
					xn := &f.nodes[a0]
					if !xn.dead && xn.op == irI32Shl && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal && f.nodes[xn.arg1].op == irConstI32 {
						sh1 := uint32(f.nodes[xn.arg1].imm64) & 31
						if sh1+sh >= 32 {
							setConst32(0)
						} else {
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: uint64(sh1 + sh),
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = cID
							ni++
							nd = &f.nodes[nid]
							nd.arg0 = xn.arg0
							nd.arg1 = cID
							changed = true
						}
					} else if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
						var base uint16 = railIRNoVal
						var k1 uint32
						if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
							base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
						} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
							base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
						}
						if base != railIRNoVal {
							shlID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI32Shl, typ: mtI32,
								arg0: base, arg1: a1, arg2: railIRNoVal,
								block: bid, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = shlID
							ni++
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: uint64(k1 << sh),
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = cID
							ni++
							nd = &f.nodes[nid]
							nd.op = irI32Add
							nd.arg0 = shlID
							nd.arg1 = cID
							changed = true
						}
					}
				}
			case irI32ShrS:
				if has0 && has1 {
					setConst32(uint32(int32(uint32(c0)) >> (uint32(c1) & 31)))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case irI32ShrU:
				if has0 && has1 {
					setConst32(uint32(c0) >> (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case irI32And:
				if has0 && has1 {
					setConst32(uint32(c0) & uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 0xFFFFFFFF {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0xFFFFFFFF {
					setCopy(a1)
				} else if has1 && uint32(c1) == 1 && f.nodes[a0].op.isCompare() {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 && f.nodes[a1].op.isCompare() {
					setCopy(a1)
				}
			case irI32Or:
				if has0 && has1 {
					setConst32(uint32(c0) | uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case irI32Xor:
				if has0 && has1 {
					setConst32(uint32(c0) ^ uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case irI32DivS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n / d))
					}
				}
			case irI32DivU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) / uint32(c1))
				}
			case irI32RemS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n % d))
					}
				}
			case irI32RemU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) % uint32(c1))
				}
			case irI64Add:
				if has0 && has1 {
					setConst64(c0 + c1)
				}
			case irI64Sub:
				if has0 && has1 {
					setConst64(c0 - c1)
				}
			case irI64Mul:
				if has0 && has1 {
					setConst64(c0 * c1)
				}
			case irI32Umulh:
				if has0 && has1 && nd.sub < 32 {
					setConst32(uint32((uint64(uint32(c0)) * uint64(uint32(c1))) >> (32 + uint(nd.sub))))
				}
			case irI32Smulh:
				if has0 && has1 && nd.sub < 32 {
					setConst32(uint32(int32((int64(int32(c0)) * int64(int32(c1))) >> (32 + uint(nd.sub)))))
				}
			case irI64Umulh:
				if has0 && has1 && nd.sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					setConst64(hi >> uint(nd.sub))
				}
			case irI64Smulh:
				if has0 && has1 && nd.sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					if int64(c0) < 0 {
						hi -= c1
					}
					if int64(c1) < 0 {
						hi -= c0
					}
					setConst64(uint64(int64(hi) >> uint(nd.sub)))
				}
			case irI64ShrS:
				if has0 && has1 {
					setConst64(uint64(int64(c0) >> (c1 & 63)))
				}
			case irI64ShrU:
				if has0 && has1 {
					setConst64(c0 >> (c1 & 63))
				}
			case irI64Shl:
				if has0 && has1 {
					setConst64(c0 << (c1 & 63))
				}
			case irI64And:
				if has0 && has1 {
					setConst64(c0 & c1)
				}
			case irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS, irI32LtU, irI32LeU, irI32GtU, irI32GeU:
				if has0 && has1 {
					u0, u1 := uint32(c0), uint32(c1)
					var res bool
					switch nd.op {
					case irI32Eq:
						res = u0 == u1
					case irI32Ne:
						res = u0 != u1
					case irI32LtS:
						res = int32(u0) < int32(u1)
					case irI32LeS:
						res = int32(u0) <= int32(u1)
					case irI32GtS:
						res = int32(u0) > int32(u1)
					case irI32GeS:
						res = int32(u0) >= int32(u1)
					case irI32LtU:
						res = u0 < u1
					case irI32LeU:
						res = u0 <= u1
					case irI32GtU:
						res = u0 > u1
					case irI32GeU:
						res = u0 >= u1
					}
					if res {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			}
		}
	}
	if changed {
		// Propagate irCopy created above to all consumers.
		resolve := func(v uint16) uint16 {
			for steps := 0; steps < 8 && v != railIRNoVal && int(v) < len(f.nodes); steps++ {
				if f.nodes[v].op != irCopy || f.nodes[v].arg0 == railIRNoVal {
					break
				}
				v = f.nodes[v].arg0
			}
			return v
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					pIn := &f.phiInputs[p.inStart+uint32(k)]
					pIn.val = resolve(pIn.val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irSelect, irMemCopy, irMemFill:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
					nd.arg2 = resolve(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase:
				case irLoad:
					nd.arg0 = resolve(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = resolve(nd.arg2)
					}
					if scale := (nd.sub & irMemScaleMask) >> irMemScaleShift; scale != 0 && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && len(f.nodes) < railIRMaxNodes-2 {
						scaled := uint32(f.nodes[nd.arg0].imm64) << scale
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(scaled),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						nd = &f.nodes[nid]
						nd.arg0 = cID
						nd.sub &^= irMemScaleMask
					}
				case irStore:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = resolve(nd.arg2)
					}
					if scale := (nd.sub & irMemScaleMask) >> irMemScaleShift; scale != 0 && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && len(f.nodes) < railIRMaxNodes-2 {
						scaled := uint32(f.nodes[nd.arg0].imm64) << scale
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(scaled),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						nd = &f.nodes[nid]
						nd.arg0 = cID
						nd.sub &^= irMemScaleMask
					}
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = resolve(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect && nd.arg2 != railIRNoVal {
						nd.arg2 = resolve(nd.arg2)
					}
				default:
					nd.arg0 = resolve(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = resolve(nd.arg1)
					}
				}
			}
			if b.termCond != railIRNoVal {
				b.termCond = resolve(b.termCond)
			}
		}
	}
	return changed
}

func invertIntCmpOp(op irOp) irOp {
	switch op {
	case irI32Eq:
		return irI32Ne
	case irI32Ne:
		return irI32Eq
	case irI32LtS:
		return irI32GeS
	case irI32GeS:
		return irI32LtS
	case irI32GtS:
		return irI32LeS
	case irI32LeS:
		return irI32GtS
	case irI32LtU:
		return irI32GeU
	case irI32GeU:
		return irI32LtU
	case irI32GtU:
		return irI32LeU
	case irI32LeU:
		return irI32GtU
	case irI64Eq:
		return irI64Ne
	case irI64Ne:
		return irI64Eq
	case irI64LtS:
		return irI64GeS
	case irI64GeS:
		return irI64LtS
	case irI64GtS:
		return irI64LeS
	case irI64LeS:
		return irI64GtS
	case irI64LtU:
		return irI64GeU
	case irI64GeU:
		return irI64LtU
	case irI64GtU:
		return irI64LeU
	case irI64LeU:
		return irI64GtU
	default:
		return irNop
	}
}

func swapIntCmpOp(op irOp) irOp {
	switch op {
	case irI32Eq, irI32Ne, irI64Eq, irI64Ne:
		return op
	case irI32LtS:
		return irI32GtS
	case irI32GtS:
		return irI32LtS
	case irI32LeS:
		return irI32GeS
	case irI32GeS:
		return irI32LeS
	case irI32LtU:
		return irI32GtU
	case irI32GtU:
		return irI32LtU
	case irI32LeU:
		return irI32GeU
	case irI32GeU:
		return irI32LeU
	case irI64LtS:
		return irI64GtS
	case irI64GtS:
		return irI64LtS
	case irI64LeS:
		return irI64GeS
	case irI64GeS:
		return irI64LeS
	case irI64LtU:
		return irI64GtU
	case irI64GtU:
		return irI64LtU
	case irI64LeU:
		return irI64GeU
	case irI64GeU:
		return irI64LeU
	default:
		return irNop
	}
}

// architecturally zero-extended to 64 bits on ARM64 (32-bit loads and 32-bit
// W-register ALU/compare/conversion ops). Eliminates redundant `mov w, w`
// instructions and halves GP register pressure when both x and zext(x) are live.
func (f *irFunc) elimRedundantZeroExt() {
	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}
	isZeroExt32 := func(nd *irNode) bool {
		if nd.dead || nd.typ != mtI32 {
			return false
		}
		switch nd.op {
		case irLoad, irMemSize,
			irI32Add, irI32Sub, irI32Mul,
			irI32And, irI32Or, irI32Xor,
			irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
			irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
			irI32WrapI64, irI32Extend8S, irI32Extend16S,
			irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
			irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
			irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
			irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
			irI32ReinterpretF32:
			return true
		}
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var remap []uint16
	remapCnt := 0
	var remapList []uint16
	for nid := 0; nid < nNodes; nid++ {
		nd := &f.nodes[nid]
		if nd.dead || nd.op != irI64ExtendI32U || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
			continue
		}
		if isZeroExt32(&f.nodes[nd.arg0]) {
			if remap == nil {
				remap = irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
				for i := range remap {
					remap[i] = railIRNoVal
				}
				remapList = irArenaCap[uint16](f.tmpArena, 16)
			}
			remap[nid] = nd.arg0
			remapList = append(remapList, uint16(nid))
			remapCnt++
		}
	}
	if remapCnt == 0 {
		return
	}
	// irGlobalSet inspects arg0.typ to pick st64 vs st32; keep any irI64ExtendI32U
	// consumed by irGlobalSet untouched.
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irGlobalSet && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && remap[nd.arg0] != railIRNoVal {
				remap[nd.arg0] = railIRNoVal
				remapCnt--
			}
		}
	}
	if remapCnt == 0 {
		return
	}
	sub := func(v uint16) uint16 {
		if int(v) < nNodes {
			if nv := remap[v]; nv != railIRNoVal {
				return nv
			}
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = sub(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				nd.arg0 = sub(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			case irStore:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			default:
				nd.arg0 = sub(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = sub(nd.arg1)
				}
			}
		}
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			inp.val = sub(inp.val)
		}
	}
	for _, nid := range remapList {
		if remap[nid] != railIRNoVal {
			f.nodes[nid].dead = true
		}
	}
}

// or unrolled copies), eliminating redundant constant loads and register pressure.
func (f *irFunc) dedupConstants() bool {
	if len(f.blocks) == 0 || len(f.nodes) == 0 {
		return false
	}
	type constKey struct {
		op   irOp
		bits uint64
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nNodes := len(f.nodes)
	var entryMap map[constKey]uint16
	var remap []uint16
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
			for i := range remap {
				remap[i] = railIRNoVal
			}
		}
		remap[oldV] = newV
		hasRemap = true
	}
	scanBlock := func(bid uint16, isEntry bool) {
		b := &f.blocks[bid]
		var blkMap map[constKey]uint16
		nNonRemat := 0
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.remat && nd.op.isConst() {
				nNonRemat++
			}
		}
		if nNonRemat == 0 {
			return
		}
		if isEntry {
			entryMap = make(map[constKey]uint16, nNonRemat)
		} else if nNonRemat >= 2 {
			blkMap = make(map[constKey]uint16, nNonRemat)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.remat || !nd.op.isConst() {
				continue
			}
			k := constKey{op: nd.op, bits: nd.imm64}
			if !isEntry && entryMap != nil {
				if prev, ok := entryMap[k]; ok {
					setRemap(nid, prev)
					nd.dead = true
					continue
				}
			}
			m := blkMap
			if isEntry {
				m = entryMap
			}
			if m != nil {
				if prev, ok := m[k]; ok {
					setRemap(nid, prev)
					nd.dead = true
				} else {
					m[k] = nid
				}
			}
		}
	}
	scanBlock(0, true)
	for _, bid := range f.rpo {
		if bid != 0 {
			scanBlock(bid, false)
		}
	}
	if !hasRemap {
		return false
	}
	sub := func(v uint16) uint16 {
		if int(v) < nNodes {
			if nv := remap[v]; nv != railIRNoVal {
				return nv
			}
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = sub(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irLoad:
				nd.arg0 = sub(nd.arg0)
			case irStore:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
			case irGlobalGet, irMemSize, irHostConstBase:
			default:
				nd.arg0 = sub(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = sub(nd.arg1)
				}
			}
		}
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			inp.val = sub(inp.val)
		}
	}
	return true
}
