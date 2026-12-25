// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// hoistPureLoopBoundsChecks hoists unconditional loop-invariant unsigned array
// bounds checks (`if (len <=_u iv) trap` / `if (iv >=_u len) trap`) out of
// side-effect-free counted loops (`iv = c0; iv < N; iv++`, `0 <= c0 < N`) into
// a preheader guard `if (len <_u N) trap`. Because the loop has no stores,
// calls, or global writes, hoisting the trap guard preserves exact Wasm
// semantics while eliminating inner-loop trap branches and unlocking
// downstream LICM, unrolling, and NEON vectorization.
func (f *irFunc) hoistPureLoopBoundsChecks(idomValid bool) bool {
	if !f.hasAnyLoop || len(f.rpo) < 3 || len(f.blocks) >= railIRMaxBlocks-16 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	nBlocks := len(f.blocks)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	idom := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	if idomValid && len(f.raIdom) >= nBlocks && len(f.raRPOIdx) >= nBlocks {
		copy(idom, f.raIdom[:nBlocks])
	} else {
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
		changed := true
		for changed {
			changed = false
			for ri := 1; ri < len(f.rpo); ri++ {
				bid := f.rpo[ri]
				newIdom := -1
				for _, p := range f.blocks[bid].preds {
					if int(p) >= nBlocks || rpoIdx[p] < 0 || idom[p] < 0 {
						continue
					}
					if newIdom < 0 {
						newIdom = int(p)
					} else {
						newIdom = intersect(int(p), newIdom)
					}
				}
				if newIdom >= 0 && idom[bid] != newIdom {
					idom[bid] = newIdom
					changed = true
				}
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if int(a) >= nBlocks || int(b) >= nBlocks {
			return false
		}
		ra, rb := rpoIdx[a], rpoIdx[b]
		if ra < 0 || rb < 0 || ra > rb {
			return false
		}
		cur := b
		for rpoIdx[cur] > ra {
			d := idom[cur]
			if d < 0 || d >= nBlocks || uint16(d) == cur {
				return false
			}
			cur = uint16(d)
		}
		return cur == a
	}

	isTrapBlock := func(bid uint16) bool {
		if bid == railIRNoBlock || int(bid) >= len(f.blocks) {
			return false
		}
		b := &f.blocks[bid]
		if b.term == irTermTrap {
			return true
		}
		if b.term == irTermJump && b.succ0 != railIRNoBlock && b.succ0 != bid && f.blocks[b.succ0].term == irTermTrap {
			for _, nid := range b.nodes {
				if !f.nodes[nid].dead && !f.nodes[nid].op.isPure() {
					return false
				}
			}
			return true
		}
		return false
	}

	inLoop := irArenaMake[uint32](f.tmpArena, nBlocks)
	var epoch uint32
	hoistedAny := false

	// Snapshot f.rpo since we may append preheader check blocks.
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)

	for _, hdrID := range rpoSnap {
		if len(f.blocks) >= railIRMaxBlocks-8 || len(f.nodes) >= railIRMaxNodes-32 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || len(hdr.phis) == 0 {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO <= 0 {
			continue
		}
		var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			if int(p) >= nBlocks {
				continue
			}
			pr := rpoIdx[p]
			if pr >= 0 && pr < hdrRPO {
				preID = p
			} else if pr >= hdrRPO {
				latchID = p
			}
		}
		if preID == railIRNoBlock || latchID == railIRNoBlock {
			continue
		}
		latch := &f.blocks[latchID]
		if latch.term != irTermBranch || latch.termCond == railIRNoVal {
			continue
		}
		var condTrueLoops bool
		if latch.succ0 == hdrID && latch.succ1 != hdrID && latch.succ1 != railIRNoBlock {
			condTrueLoops = true
		} else if latch.succ1 == hdrID && latch.succ0 != hdrID && latch.succ0 != railIRNoBlock {
			condTrueLoops = false
		} else {
			continue
		}

		// Collect natural loop blocks.
		epoch++
		natBlks := []uint16{hdrID}
		inLoop[hdrID] = epoch
		if latchID != hdrID {
			natBlks = append(natBlks, latchID)
			inLoop[latchID] = epoch
		}
		for qi := 1; qi < len(natBlks); qi++ {
			for _, p := range f.blocks[natBlks[qi]].preds {
				if int(p) < nBlocks && rpoIdx[p] >= hdrRPO && inLoop[p] != epoch {
					inLoop[p] = epoch
					natBlks = append(natBlks, p)
				}
			}
		}
		if len(natBlks) < 2 || len(natBlks) > 16 {
			continue
		}

		// Verify loop is side-effect-free (no stores, calls, global writes, mem grow/copy/fill, GC alloc).
		pureLoop := true
		for _, bid := range natBlks {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irStore, irCall, irCallIndirect, irGlobalSet, irMemGrow, irMemCopy, irMemFill,
					irGCV6StructSet, irGCV6StructAlloc, irGCV6ArrayAlloc, irUnreachable:
					pureLoop = false
				}
				if !pureLoop {
					break
				}
			}
			if !pureLoop {
				break
			}
		}
		if !pureLoop {
			continue
		}

		// Match counted induction variable: iv = phi(pre: c0 >= 0, latch: iv + step)
		// with latch condition `nextVal <_s N` / `nextVal <_u N` / `nextVal != N`, where either:
		// (a) N is a positive constant > c0 (any positive const step), or
		// (b) step == 1, c0 == 0, N is loop-invariant, and preID guards entry with N > 0 / N != 0.
		preGuaranteesPos := func(nID uint16, isSigned bool) bool {
			pb := &f.blocks[preID]
			if pb.term != irTermBranch || pb.termCond == railIRNoVal {
				return false
			}
			var trueEnters bool
			if pb.succ0 == hdrID && pb.succ1 != hdrID {
				trueEnters = true
			} else if pb.succ1 == hdrID && pb.succ0 != hdrID {
				trueEnters = false
			} else {
				return false
			}
			pc := &f.nodes[pb.termCond]
			if pc.dead {
				return false
			}
			op := pc.op
			if !trueEnters {
				op = invertIntCmpOp(op)
			}
			isZero := func(v uint16) bool {
				return v != railIRNoVal && int(v) < len(f.nodes) && f.nodes[v].op == irConstI32 && uint32(f.nodes[v].imm64) == 0
			}
			// Check `0 <_s N`, `N >_s 0`, `0 <_u N`, `N >_u 0`, or (unsigned) `N != 0`.
			if pc.arg0 == nID && isZero(pc.arg1) {
				if isSigned {
					return op == irI32GtS
				}
				return op == irI32GtU || op == irI32Ne || op == irI32GtS
			}
			if pc.arg1 == nID && isZero(pc.arg0) {
				if isSigned {
					return op == irI32LtS
				}
				return op == irI32LtU || op == irI32Ne || op == irI32LtS
			}
			return false
		}
		var ivPhi uint16 = railIRNoVal
		var limNode uint16 = railIRNoVal
		var limIsConst bool
		var limVal uint32
		condNd := &f.nodes[latch.termCond]
		if condNd.dead || inLoop[condNd.block] != epoch {
			continue
		}
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi || pnd.typ != mtI32 {
				continue
			}
			p := &f.phis[pnd.arg0]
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
				continue
			}
			initNd := &f.nodes[initV]
			nextNd := &f.nodes[nextV]
			if initNd.op != irConstI32 || int32(initNd.imm64) < 0 {
				continue
			}
			if nextNd.dead || nextNd.op != irI32Add || inLoop[nextNd.block] != epoch {
				continue
			}
			var step int32
			if nextNd.arg0 == pnid && f.nodes[nextNd.arg1].op == irConstI32 {
				step = int32(f.nodes[nextNd.arg1].imm64)
			} else if nextNd.arg1 == pnid && f.nodes[nextNd.arg0].op == irConstI32 {
				step = int32(f.nodes[nextNd.arg0].imm64)
			}
			if step <= 0 || step > 64 {
				continue
			}
			c0 := int32(initNd.imm64)
			var cmpOp irOp
			var rhs uint16 = railIRNoVal
			if condNd.arg0 == nextV && condNd.arg1 != railIRNoVal {
				cmpOp, rhs = condNd.op, condNd.arg1
				if !condTrueLoops {
					cmpOp = invertIntCmpOp(cmpOp)
				}
			}
			if rhs == railIRNoVal || (cmpOp != irI32LtS && cmpOp != irI32LtU && cmpOp != irI32Ne) {
				continue
			}
			if f.nodes[rhs].op == irConstI32 {
				nS := int32(f.nodes[rhs].imm64)
				if nS <= c0 || nS <= 0 {
					continue
				}
				if cmpOp == irI32Ne && (nS-c0)%step != 0 {
					continue
				}
				exactMaxIV := c0 + ((nS-1-c0)/step)*step
				if exactMaxIV < 0 || exactMaxIV >= 0x7FFF_FFFF {
					continue
				}
				ivPhi = pnid
				limNode = rhs
				limIsConst = true
				limVal = uint32(exactMaxIV + 1)
				break
			}
			// Dynamic invariant N with step == 1 and c0 == 0, proved >= 1 by preID.
			if step == 1 && c0 == 0 && !f.nodes[rhs].dead && f.nodes[rhs].typ == mtI32 &&
				inLoop[f.nodes[rhs].block] != epoch && dominates(f.nodes[rhs].block, preID) &&
				preGuaranteesPos(rhs, cmpOp == irI32LtS) {
				ivPhi = pnid
				limNode = rhs
				limIsConst = false
				break
			}
		}
		if ivPhi == railIRNoVal {
			continue
		}

		// Find unconditional bounds-check branches inside the loop:
		// b dominates latchID, b.term == irTermBranch, one succ is a trap block,
		// and b.termCond checks `len <=_u ivPhi` / `ivPhi >=_u len` (traps)
		// or `ivPhi <_u len` / `len >_u ivPhi` (continues).
		type bceItem struct {
			blk      uint16
			trapSucc uint16
			contSucc uint16
			lenVal   uint16
			hoistLd  bool // true if lenVal is a pure loop-invariant irLoad inside L
		}
		var items []bceItem
		for _, bid := range natBlks {
			if bid == latchID || !dominates(bid, latchID) {
				continue
			}
			b := &f.blocks[bid]
			if b.term != irTermBranch || b.termCond == railIRNoVal {
				continue
			}
			var trapSucc, contSucc uint16 = railIRNoBlock, railIRNoBlock
			var trapOnTrue bool
			if isTrapBlock(b.succ0) && inLoop[b.succ1] == epoch {
				trapSucc, contSucc, trapOnTrue = b.succ0, b.succ1, true
			} else if isTrapBlock(b.succ1) && inLoop[b.succ0] == epoch {
				trapSucc, contSucc, trapOnTrue = b.succ1, b.succ0, false
			} else {
				continue
			}
			cn := &f.nodes[b.termCond]
			if cn.dead {
				continue
			}
			op := cn.op
			if !trapOnTrue {
				op = invertIntCmpOp(op)
			}
			var lenVal uint16 = railIRNoVal
			switch op {
			case irI32LeU: // len <=_u iv -> trap
				if cn.arg1 == ivPhi && cn.arg0 != railIRNoVal {
					lenVal = cn.arg0
				}
			case irI32GeU: // iv >=_u len -> trap
				if cn.arg0 == ivPhi && cn.arg1 != railIRNoVal {
					lenVal = cn.arg1
				}
			}
			if lenVal == railIRNoVal {
				continue
			}
			ln := &f.nodes[lenVal]
			if ln.dead || ln.typ != mtI32 {
				continue
			}
			hoistLd := false
			if inLoop[ln.block] == epoch {
				// Allow hoisting a loop-invariant load (e.g. arr.len) out of the pure loop.
				if ln.op == irLoad && ln.sub&irMemFlagMask == 0 && ln.arg0 != railIRNoVal {
					a0 := &f.nodes[ln.arg0]
					if a0.op.isConst() || (inLoop[a0.block] != epoch && dominates(a0.block, preID)) {
						hoistLd = true
					} else {
						continue
					}
				} else {
					continue
				}
			} else if !ln.op.isConst() && !dominates(ln.block, preID) {
				continue
			}
			items = append(items, bceItem{
				blk: bid, trapSucc: trapSucc, contSucc: contSucc, lenVal: lenVal, hoistLd: hoistLd,
			})
		}
		if len(items) == 0 {
			continue
		}

		// Insert a chain of preheader check blocks between preID and hdrID.
		// Entry edge: preID -> firstChk -> ... -> hdrID (each failing check jumps to its trapSucc).
		curPred := preID
		for i, it := range items {
			chkID := uint16(len(f.blocks))
			f.blocks = append(f.blocks, irBlock{
				id: chkID, term: irTermBranch, succ0: it.trapSucc, succ1: hdrID,
				preds: []uint16{curPred}, loopEndBlk: railIRNoBlock,
			})
			chk := &f.blocks[chkID]

			// If this is the first check block, redirect preID's edge to hdrID -> chkID.
			if i == 0 {
				pb := &f.blocks[preID]
				if pb.succ0 == hdrID {
					pb.succ0 = chkID
				}
				if pb.succ1 == hdrID {
					pb.succ1 = chkID
				}
			} else {
				// Previous check block's fallthrough succ1 -> chkID.
				f.blocks[curPred].succ1 = chkID
			}

			lenV := it.lenVal
			if it.hoistLd {
				orig := f.nodes[lenV]
				arg0 := orig.arg0
				if f.nodes[arg0].op.isConst() && inLoop[f.nodes[arg0].block] == epoch {
					cCopy := f.nodes[arg0]
					cCopy.block = chkID
					cCopy.physReg = regNone
					cCopy.homeSlot = railIRNoSlot
					cID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, cCopy)
					chk.nodes = append(chk.nodes, cID)
					arg0 = cID
				}
				ldCopy := orig
				ldCopy.arg0 = arg0
				ldCopy.block = chkID
				ldCopy.physReg = regNone
				ldCopy.homeSlot = railIRNoSlot
				newLd := uint16(len(f.nodes))
				f.nodes = append(f.nodes, ldCopy)
				chk.nodes = append(chk.nodes, newLd)
				lenV = newLd
			}

			// Use limConst in chkID for constant bounds, or limNode directly for dynamic invariant bounds.
			boundV := limNode
			if limIsConst {
				cLim := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32, imm64: uint64(limVal),
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: chkID, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
				})
				chk.nodes = append(chk.nodes, cLim)
				boundV = cLim
			}

			// If lenV <_u boundV -> jump to trapSucc, else continue to next check / hdrID.
			cmpID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32LtU, typ: mtI32, arg0: lenV, arg1: boundV, arg2: railIRNoVal,
				block: chkID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			chk.nodes = append(chk.nodes, cmpID)
			chk.termCond = cmpID

			// Add chkID to trapSucc.preds, remove it.blk from trapSucc.preds.
			tb := &f.blocks[it.trapSucc]
			tb.preds = append(tb.preds, chkID)
			newTP := tb.preds[:0]
			for _, p := range tb.preds {
				if p != it.blk {
					newTP = append(newTP, p)
				}
			}
			tb.preds = newTP

			// Simplify in-loop branch to unconditional jump to contSucc.
			ib := &f.blocks[it.blk]
			ib.term = irTermJump
			ib.succ0 = it.contSucc
			ib.succ1 = railIRNoBlock
			ib.termCond = railIRNoVal

			curPred = chkID
			_ = limNode
		}

		// Update hdr.preds and hdr.phis: replace preID with curPred (last check block).
		hdr = &f.blocks[hdrID]
		for pi, p := range hdr.preds {
			if p == preID {
				hdr.preds[pi] = curPred
			}
		}
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := &f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == preID {
					inp.pred = curPred
				}
			}
		}
		hoistedAny = true
	}

	if hoistedAny {
		f.computeRPO()
		f.mergeSinglePredBlocks()
		f.runDCE()
	}
	return hoistedAny
}
