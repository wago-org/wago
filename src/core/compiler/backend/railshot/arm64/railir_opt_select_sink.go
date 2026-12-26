// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// sinkExpensiveSelectsToBranch converts branchless irSelect nodes inside loops
// whose single-use pure arm computes expensive FP operations (f32/f64 div or
// sqrt) into a conditional branch + Phi merge, skipping the div/sqrt when the
// guard condition is false. Pure ops only -> 100% IEEE-754 & trap exact.
func (f *irFunc) sinkExpensiveSelectsToBranch() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 || len(f.blocks) >= railIRMaxBlocks-16 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	isExpFP := func(op irOp) bool {
		switch op {
		case irF32Div, irF64Div, irF32Sqrt, irF64Sqrt:
			return true
		}
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || len(b.nodes) < 3 {
			continue
		}
		hasSel, hasExp := false, false
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irSelect {
				hasSel = true
			} else if isExpFP(nd.op) {
				hasExp = true
			}
		}
		if hasSel && hasExp {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	changedAny := false
	for round := 0; round < 16; round++ {
		if len(f.blocks) >= railIRMaxBlocks-8 || len(f.nodes) >= railIRMaxNodes-32 {
			break
		}
		nNodes := len(f.nodes)
		mark := f.tmpArena.Mark()
		uses := irArenaMake[int32](f.tmpArena, nNodes)
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
				uses[b.termCond]++
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op == irPhi {
					continue
				}
				args, nA, extra := f.nodeArgs(nd)
				for k := 0; k < nA; k++ {
					if args[k] != railIRNoVal && int(args[k]) < nNodes {
						uses[args[k]]++
					}
				}
				for _, a := range extra {
					if a != railIRNoVal && int(a) < nNodes {
						uses[a]++
					}
				}
			}
			for _, pnid := range b.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					v := f.phiInputs[pd.inStart+uint32(k)].val
					if v != railIRNoVal && int(v) < nNodes {
						uses[v]++
					}
				}
			}
		}

		didSplit := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.loopDepth == 0 || len(b.nodes) < 3 {
				continue
			}
			type candPlan struct {
				condID      uint16
				expIsTrue   bool
				lastSelIdx  int
				selSet      map[uint16]bool
				absorbedSel map[uint16]bool
				inS         map[uint16]bool
				survSels    []uint16
				preNodes    []uint16
				expNodes    []uint16
				postNodes   []uint16
			}
			var best *candPlan
			type condKey struct {
				cond uint16
				pol  bool
			}
			tried := make(map[condKey]bool, 8)

			for si := 0; si < len(b.nodes); si++ {
				s0ID := b.nodes[si]
				s0 := &f.nodes[s0ID]
				if s0.dead || s0.op != irSelect || s0.arg0 == railIRNoVal || s0.arg1 == railIRNoVal || s0.arg2 == railIRNoVal || s0.arg0 == s0.arg1 {
					continue
				}
				condID := s0.arg2
				for _, expIsTrue := range [2]bool{true, false} {
					ck := condKey{cond: condID, pol: expIsTrue}
					if tried[ck] {
						continue
					}
					expRoot := s0.arg0
					if !expIsTrue {
						expRoot = s0.arg1
					}
					if int(expRoot) >= nNodes || f.nodes[expRoot].block != bid || uses[expRoot] != 1 {
						continue
					}
					en := &f.nodes[expRoot]
					if en.dead || !en.op.isPure() || en.op == irPhi || en.op == irParam || en.op.isConst() {
						continue
					}
					hasExp := isExpFP(en.op)
					if !hasExp {
						var st [16]uint16
						sp := 1
						st[0] = expRoot
						for sp > 0 && !hasExp {
							sp--
							cur := &f.nodes[st[sp]]
							args, nA, _ := f.nodeArgs(cur)
							for k := 0; k < nA; k++ {
								a := args[k]
								if a == railIRNoVal || int(a) >= nNodes || f.nodes[a].block != bid || uses[a] != 1 {
									continue
								}
								an := &f.nodes[a]
								if an.dead || !an.op.isPure() || an.op == irPhi || an.op == irParam || an.op.isConst() {
									continue
								}
								if isExpFP(an.op) {
									hasExp = true
									break
								}
								if sp < len(st) {
									st[sp] = a
									sp++
								}
							}
						}
					}
					if !hasExp {
						continue
					}
					tried[ck] = true

					var selIDs []uint16
					var selPos []int
					selSet := make(map[uint16]bool, 4)
					depOnSel := make(map[uint16]bool, 16)
					for j := si; j < len(b.nodes); j++ {
						nid := b.nodes[j]
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						isSameSel := nd.op == irSelect && nd.arg2 == condID && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg0 != nd.arg1
						if isSameSel {
							ch := nd.arg1
							if !expIsTrue {
								ch = nd.arg0
							}
							if !depOnSel[ch] && !selSet[ch] {
								selIDs = append(selIDs, nid)
								selPos = append(selPos, j)
								selSet[nid] = true
								continue
							}
						}
						args, nA, extra := f.nodeArgs(nd)
						deps := false
						for k := 0; k < nA; k++ {
							if selSet[args[k]] || depOnSel[args[k]] {
								deps = true
								break
							}
						}
						if !deps {
							for _, a := range extra {
								if selSet[a] || depOnSel[a] {
									deps = true
									break
								}
							}
						}
						if deps {
							if !nd.op.isPure() {
								break
							}
							depOnSel[nid] = true
						}
					}
					if len(selIDs) == 0 {
						continue
					}
					lastSelIdx := selPos[len(selPos)-1]
					if best != nil && lastSelIdx <= best.lastSelIdx {
						continue
					}

					inS := make(map[uint16]bool, 24)
					absorbedSel := make(map[uint16]bool, 4)
					sUseCnt := make(map[uint16]int32, 32)
					for _, sid := range selIDs {
						sn := &f.nodes[sid]
						ea := sn.arg0
						if !expIsTrue {
							ea = sn.arg1
						}
						if ea != railIRNoVal {
							sUseCnt[ea]++
						}
					}
					cheapBlocked := make(map[uint16]bool, 8)
					cheapBlocked[condID] = true
					for _, sid := range selIDs {
						sn := &f.nodes[sid]
						ch := sn.arg1
						if !expIsTrue {
							ch = sn.arg0
						}
						cheapBlocked[ch] = true
					}
					for idx := lastSelIdx; idx >= 0; idx-- {
						nid := b.nodes[idx]
						nd := &f.nodes[nid]
						if nd.dead || cheapBlocked[nid] {
							continue
						}
						if selSet[nid] {
							if sUseCnt[nid] > 0 && sUseCnt[nid] == uses[nid] {
								absorbedSel[nid] = true
							}
							continue
						}
						if !nd.op.isPure() || nd.op == irPhi || nd.op == irParam || nd.op.isConst() {
							continue
						}
						if sUseCnt[nid] > 0 && sUseCnt[nid] == uses[nid] {
							inS[nid] = true
							args, nA, _ := f.nodeArgs(nd)
							for k := 0; k < nA; k++ {
								if args[k] != railIRNoVal {
									sUseCnt[args[k]]++
								}
							}
						}
					}

					sinkExpCount := 0
					for nid := range inS {
						if isExpFP(f.nodes[nid].op) {
							sinkExpCount++
						}
					}
					var survSels []uint16
					for _, sid := range selIDs {
						if !absorbedSel[sid] {
							survSels = append(survSels, sid)
						}
					}
					if sinkExpCount == 0 || len(survSels) == 0 {
						continue
					}

					resolveSel := func(v uint16) uint16 {
						for steps := 0; steps < 16 && selSet[v]; steps++ {
							sn := &f.nodes[v]
							if expIsTrue {
								v = sn.arg0
							} else {
								v = sn.arg1
							}
						}
						return v
					}

					inPost := make(map[uint16]bool, 16)
					preNodes := make([]uint16, 0, len(b.nodes))
					expNodes := make([]uint16, 0, len(inS))
					postNodes := make([]uint16, 0, len(b.nodes)-lastSelIdx)
					badOrder := false
					for idx, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						if idx > lastSelIdx {
							inPost[nid] = true
							postNodes = append(postNodes, nid)
							continue
						}
						if selSet[nid] {
							continue
						}
						if inS[nid] {
							args, nA, _ := f.nodeArgs(nd)
							for k := 0; k < nA; k++ {
								ra := resolveSel(args[k])
								if selSet[ra] || inPost[ra] {
									badOrder = true
									break
								}
							}
							if badOrder {
								break
							}
							expNodes = append(expNodes, nid)
							continue
						}
						args, nA, extra := f.nodeArgs(nd)
						usesPostOrSel := false
						for k := 0; k < nA; k++ {
							a := args[k]
							if inS[a] || absorbedSel[a] {
								badOrder = true
								break
							}
							if selSet[a] || inPost[a] {
								usesPostOrSel = true
							}
						}
						if !badOrder {
							for _, a := range extra {
								if inS[a] || absorbedSel[a] {
									badOrder = true
									break
								}
								if selSet[a] || inPost[a] {
									usesPostOrSel = true
								}
							}
						}
						if badOrder {
							break
						}
						if usesPostOrSel {
							if !nd.op.isPure() {
								badOrder = true
								break
							}
							inPost[nid] = true
							postNodes = append(postNodes, nid)
						} else {
							preNodes = append(preNodes, nid)
						}
					}
					if badOrder || inPost[condID] || selSet[condID] || inS[condID] {
						continue
					}
					for _, sid := range survSels {
						sn := &f.nodes[sid]
						expA, cheapA := sn.arg0, sn.arg1
						if !expIsTrue {
							expA, cheapA = sn.arg1, sn.arg0
						}
						expA = resolveSel(expA)
						if selSet[expA] || inPost[expA] || selSet[cheapA] || inS[cheapA] || inPost[cheapA] {
							badOrder = true
							break
						}
					}
					if badOrder {
						continue
					}

					best = &candPlan{
						condID:      condID,
						expIsTrue:   expIsTrue,
						lastSelIdx:  lastSelIdx,
						selSet:      selSet,
						absorbedSel: absorbedSel,
						inS:         inS,
						survSels:    survSels,
						preNodes:    preNodes,
						expNodes:    expNodes,
						postNodes:   postNodes,
					}
				}
			}
			if best == nil {
				continue
			}

			resolveSel := func(v uint16) uint16 {
				for steps := 0; steps < 16 && best.selSet[v]; steps++ {
					sn := &f.nodes[v]
					if best.expIsTrue {
						v = sn.arg0
					} else {
						v = sn.arg1
					}
				}
				return v
			}

			expBlkID := uint16(len(f.blocks))
			mergeBlkID := expBlkID + 1
			f.blocks = append(f.blocks,
				irBlock{id: expBlkID, preds: []uint16{bid}, loopDepth: b.loopDepth, loopEndBlk: railIRNoBlock},
				irBlock{id: mergeBlkID, preds: []uint16{bid, expBlkID}, loopDepth: b.loopDepth, loopEndBlk: railIRNoBlock},
			)
			b = &f.blocks[bid]

			for sid := range best.absorbedSel {
				f.nodes[sid].dead = true
			}
			for _, nid := range best.expNodes {
				nd := &f.nodes[nid]
				f.remapNodeArgs(nd, resolveSel)
				nd.block = expBlkID
			}
			for _, nid := range best.postNodes {
				f.nodes[nid].block = mergeBlkID
			}

			for _, sid := range best.survSels {
				sn := &f.nodes[sid]
				expA, cheapA := sn.arg0, sn.arg1
				if !best.expIsTrue {
					expA, cheapA = sn.arg1, sn.arg0
				}
				expA = resolveSel(expA)
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: expBlkID, val: expA},
					irPhiInput{pred: bid, val: cheapA},
				)
				f.phis = append(f.phis, irPhiDesc{valID: sid, block: mergeBlkID, inStart: inStart, inCount: 2})
				sn.op = irPhi
				sn.block = mergeBlkID
				sn.arg0 = phiIdx
				sn.arg1 = railIRNoVal
				sn.arg2 = railIRNoVal
				f.blocks[mergeBlkID].phis = append(f.blocks[mergeBlkID].phis, sid)
			}

			mb := &f.blocks[mergeBlkID]
			mb.nodes = best.postNodes
			mb.term = b.term
			mb.termCond = b.termCond
			mb.termOvf = b.termOvf
			mb.succ0 = b.succ0
			mb.succ1 = b.succ1
			mb.tableStart = b.tableStart
			mb.tableCount = b.tableCount

			eb := &f.blocks[expBlkID]
			eb.nodes = best.expNodes
			eb.term = irTermJump
			eb.succ0 = mergeBlkID
			eb.succ1 = railIRNoBlock

			b.nodes = best.preNodes
			b.term = irTermBranch
			b.termCond = best.condID
			b.termOvf = false
			if best.expIsTrue {
				b.succ0 = expBlkID
				b.succ1 = mergeBlkID
			} else {
				b.succ0 = mergeBlkID
				b.succ1 = expBlkID
			}
			b.tableStart = 0
			b.tableCount = 0

			updSucc := func(s uint16) {
				if s == railIRNoBlock || int(s) >= len(f.blocks) {
					return
				}
				sb := &f.blocks[s]
				for pi := range sb.preds {
					if sb.preds[pi] == bid {
						sb.preds[pi] = mergeBlkID
					}
				}
				for _, pnid := range sb.phis {
					if f.nodes[pnid].dead {
						continue
					}
					pd := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						if f.phiInputs[pd.inStart+uint32(k)].pred == bid {
							f.phiInputs[pd.inStart+uint32(k)].pred = mergeBlkID
						}
					}
				}
			}
			switch mb.term {
			case irTermJump:
				updSucc(mb.succ0)
			case irTermBranch:
				updSucc(mb.succ0)
				if mb.succ1 != mb.succ0 {
					updSucc(mb.succ1)
				}
			case irTermBrTable:
				updSucc(mb.succ0)
				for k := uint32(0); k < mb.tableCount; k++ {
					updSucc(f.tableTargets[mb.tableStart+k])
				}
			}
			for bi := range f.blocks {
				if f.blocks[bi].loopEndBlk == bid {
					f.blocks[bi].loopEndBlk = mergeBlkID
				}
			}

			didSplit = true
			changedAny = true
			break
		}
		f.tmpArena.Rewind(mark)
		if !didSplit {
			break
		}
		f.computeRPO()
	}
	if changedAny {
		f.runDCE()
	}
	return changedAny
}

// splitColdTrapOrBranches splits cold trap-guarded OR-branches
// (`if (a | b) trap else cont`) into sequential short-circuit checks
// (`if (a) trap; if (b) trap; cont`), sinking single-use pure operands of `b`
// so cset/orr/cbnz chains become direct flag-fused branches.
func (f *irFunc) splitColdTrapOrBranches() bool {
	if len(f.blocks) < 2 || len(f.rpo) < 2 || len(f.blocks) >= railIRMaxBlocks-16 {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)

	alwaysTraps := irArenaMake[bool](f.tmpArena, len(f.blocks))
	hasAnyTrap := false
	for ri := len(f.rpo) - 1; ri >= 0; ri-- {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		switch b.term {
		case irTermTrap:
			alwaysTraps[bid] = true
			hasAnyTrap = true
		case irTermJump:
			if b.succ0 != railIRNoBlock && alwaysTraps[b.succ0] {
				alwaysTraps[bid] = true
			}
		case irTermBranch:
			if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && alwaysTraps[b.succ0] && alwaysTraps[b.succ1] {
				alwaysTraps[bid] = true
			}
		}
	}
	if !hasAnyTrap {
		return false
	}

	isBoolOrCmp := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		op := f.nodes[v].op
		return op.isCompare() || op == irI32Or || op == irI32And
	}

	hasLivePhi := func(bid uint16) bool {
		for _, pnid := range f.blocks[bid].phis {
			if !f.nodes[pnid].dead {
				return true
			}
		}
		return false
	}

	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		if b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock {
			continue
		}
		if !alwaysTraps[b.succ0] || alwaysTraps[b.succ1] || hasLivePhi(b.succ0) {
			continue
		}
		cn := &f.nodes[b.termCond]
		if !cn.dead && cn.op == irI32Or && cn.block == bid && cn.arg0 != cn.arg1 &&
			(isBoolOrCmp(cn.arg0) || isBoolOrCmp(cn.arg1)) {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	nNodes := len(f.nodes)
	uses := irArenaMake[int32](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
			uses[b.termCond]++
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op == irPhi {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if args[i] != railIRNoVal && int(args[i]) < nNodes {
					uses[args[i]]++
				}
			}
			for _, arg := range extra {
				if arg != railIRNoVal && int(arg) < nNodes {
					uses[arg]++
				}
			}
		}
		for _, pid := range b.phis {
			pnd := &f.nodes[pid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				v := f.phiInputs[pd.inStart+uint32(k)].val
				if v != railIRNoVal && int(v) < nNodes {
					uses[v]++
				}
			}
		}
	}

	sunk := irArenaMake[bool](f.tmpArena, nNodes)
	// Index loopEndBlk -> owning loop headers once in O(B) instead of scanning all blocks per split.
	var loopEndHdrs map[uint16][]uint16
	for bi := range f.blocks {
		if eb := f.blocks[bi].loopEndBlk; eb != railIRNoBlock {
			if loopEndHdrs == nil {
				loopEndHdrs = make(map[uint16][]uint16, 8)
			}
			loopEndHdrs[eb] = append(loopEndHdrs[eb], uint16(bi))
		}
	}
	changed := false
	work := make([]uint16, 0, len(f.rpo))
	work = append(work, f.rpo...)
	for wi := 0; wi < len(work) && len(f.blocks) < railIRMaxBlocks-16; wi++ {
		bid := work[wi]
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		trapID, contID := b.succ0, b.succ1
		if trapID == railIRNoBlock || contID == railIRNoBlock || int(trapID) >= len(alwaysTraps) {
			continue
		}
		contIsTrap := int(contID) < len(alwaysTraps) && alwaysTraps[contID]
		if !alwaysTraps[trapID] || contIsTrap || hasLivePhi(trapID) {
			continue
		}
		orID := b.termCond
		if int(orID) >= nNodes || uses[orID] != 1 {
			continue
		}
		orn := &f.nodes[orID]
		if orn.dead || orn.op != irI32Or || orn.block != bid || orn.arg0 == railIRNoVal || orn.arg1 == railIRNoVal || orn.arg0 == orn.arg1 {
			continue
		}
		aID, bID := orn.arg0, orn.arg1
		if !isBoolOrCmp(aID) && !isBoolOrCmp(bID) {
			continue
		}

		var sunkList [16]uint16
		nSunk := 0
		if int(bID) < nNodes {
			bn := &f.nodes[bID]
			if !bn.dead && bn.block == bid && bn.op.isPure() && bn.op != irPhi && bn.op != irParam && !bn.op.isConst() && uses[bID] == 1 {
				sunk[bID] = true
				sunkList[nSunk] = bID
				nSunk++
			}
		}
		if nSunk > 0 {
			for i := len(b.nodes) - 1; i >= 0 && nSunk < len(sunkList); i-- {
				nid := b.nodes[i]
				if nid == orID || nid == aID || int(nid) >= nNodes || sunk[nid] {
					continue
				}
				nd := &f.nodes[nid]
				if nd.dead || !nd.op.isPure() || nd.op == irPhi || nd.op == irParam || nd.op.isConst() {
					continue
				}
				sunkUses := int32(0)
				for si := 0; si < nSunk; si++ {
					sn := &f.nodes[sunkList[si]]
					args, nA, extra := f.nodeArgs(sn)
					for k := 0; k < nA; k++ {
						if args[k] == nid {
							sunkUses++
						}
					}
					for _, arg := range extra {
						if arg == nid {
							sunkUses++
						}
					}
				}
				if sunkUses > 0 && sunkUses == uses[nid] {
					sunk[nid] = true
					sunkList[nSunk] = nid
					nSunk++
				}
			}
		}

		midID := uint16(len(f.blocks))
		midNodes := irArenaCap[uint16](f.arena, nSunk)
		kept := b.nodes[:0]
		for _, nid := range b.nodes {
			if nid == orID {
				continue
			}
			if int(nid) < nNodes && sunk[nid] {
				f.nodes[nid].block = midID
				midNodes = append(midNodes, nid)
				continue
			}
			kept = append(kept, nid)
		}
		b.nodes = kept
		for si := 0; si < nSunk; si++ {
			sunk[sunkList[si]] = false
		}
		orn.dead = true
		uses[orID] = 0

		f.blocks = append(f.blocks, irBlock{
			id:         midID,
			preds:      []uint16{bid},
			nodes:      midNodes,
			term:       irTermBranch,
			termCond:   bID,
			succ0:      trapID,
			succ1:      contID,
			loopDepth:  b.loopDepth,
			loopEndBlk: railIRNoBlock,
		})
		b = &f.blocks[bid]
		b.termCond = aID
		b.succ1 = midID

		f.blocks[trapID].preds = append(f.blocks[trapID].preds, midID)
		cBlk := &f.blocks[contID]
		for pi := range cBlk.preds {
			if cBlk.preds[pi] == bid {
				cBlk.preds[pi] = midID
				break
			}
		}
		for _, pnid := range cBlk.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				if f.phiInputs[p.inStart+uint32(k)].pred == bid {
					f.phiInputs[p.inStart+uint32(k)].pred = midID
				}
			}
		}
		if hdrs := loopEndHdrs[bid]; len(hdrs) > 0 {
			for _, bi := range hdrs {
				f.blocks[bi].loopEndBlk = midID
			}
			loopEndHdrs[midID] = hdrs
			delete(loopEndHdrs, bid)
		}

		changed = true
		if int(aID) < nNodes && f.nodes[aID].op == irI32Or {
			work = append(work, bid)
		}
		if int(bID) < nNodes && f.nodes[bID].op == irI32Or {
			work = append(work, midID)
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}
