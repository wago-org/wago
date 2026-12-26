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
	hasTrap := false
	for _, bid := range f.rpo {
		if f.blocks[bid].term == irTermTrap {
			hasTrap = true
			break
		}
	}
	if !hasTrap {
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
	var idom []int
	ensureIdom := func() {
		if idom != nil {
			return
		}
		idom = irArenaMakeNoZero[int](f.tmpArena, nBlocks)
		for i := range idom {
			idom[i] = -1
		}
		if idomValid && len(f.raIdom) >= nBlocks && len(f.raRPOIdx) >= nBlocks {
			copy(idom, f.raIdom[:nBlocks])
			return
		}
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
		ensureIdom()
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
	rpoSnap := irArenaMakeNoZero[uint16](f.tmpArena, len(f.rpo))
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
		var condTrueLoops bool
		var isTopTested bool
		if latch.term == irTermBranch && latch.termCond != railIRNoVal {
			if latch.succ0 == hdrID && latch.succ1 != hdrID && latch.succ1 != railIRNoBlock {
				condTrueLoops = true
			} else if latch.succ1 == hdrID && latch.succ0 != hdrID && latch.succ0 != railIRNoBlock {
				condTrueLoops = false
			} else {
				continue
			}
		} else if latch.term == irTermJump && latch.succ0 == hdrID && hdr.term == irTermBranch && hdr.termCond != railIRNoVal &&
			hdr.succ0 != railIRNoBlock && hdr.succ1 != railIRNoBlock && hdr.succ0 != hdr.succ1 {
			isTopTested = true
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
		if isTopTested {
			if inLoop[hdr.succ0] == epoch && inLoop[hdr.succ1] != epoch {
				condTrueLoops = true
			} else if inLoop[hdr.succ1] == epoch && inLoop[hdr.succ0] != epoch {
				condTrueLoops = false
			} else {
				continue
			}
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
		hasLoopTrapBr := false
		for _, bid := range natBlks {
			if bid == latchID {
				continue
			}
			b := &f.blocks[bid]
			if b.term == irTermBranch && b.termCond != railIRNoVal &&
				((isTrapBlock(b.succ0) && inLoop[b.succ1] == epoch) ||
					(isTrapBlock(b.succ1) && inLoop[b.succ0] == epoch)) {
				hasLoopTrapBr = true
				break
			}
		}
		if !hasLoopTrapBr {
			continue
		}

		// Match counted induction variable: iv = phi(pre: c0 >= 0, latch: iv + step)
		// with latch condition `nextVal <_s N` / `nextVal <_u N` / `nextVal != N`, where either:
		// (a) N is a positive constant > c0 (any positive const step), or
		// (b) step == 1, c0 == 0, N is loop-invariant, and preID guards entry with N > 0 / N != 0.
		preGuaranteesPos := func(nID uint16, isSigned bool) bool {
			pb := &f.blocks[preID]
			enterBlk := hdrID
			if pb.term == irTermJump && len(pb.preds) == 1 && int(pb.preds[0]) < nBlocks {
				enterBlk = preID
				pb = &f.blocks[pb.preds[0]]
			}
			if pb.term != irTermBranch || pb.termCond == railIRNoVal {
				return false
			}
			var trueEnters bool
			if pb.succ0 == enterBlk && pb.succ1 != enterBlk {
				trueEnters = true
			} else if pb.succ1 == enterBlk && pb.succ0 != enterBlk {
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
		// Prove 0 <= v < maxLim statically (constant or enclosing counted loop IV).
		proveNonNegLt := func(v uint16, maxLim int32) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) || maxLim <= 0 {
				return false
			}
			vn := &f.nodes[v]
			if vn.dead || vn.typ != mtI32 {
				return false
			}
			if vn.op == irConstI32 {
				c := int32(vn.imm64)
				return c >= 0 && c < maxLim
			}
			if vn.op != irPhi || inLoop[vn.block] == epoch || !dominates(vn.block, preID) {
				return false
			}
			ob := &f.blocks[vn.block]
			if !ob.isLoopHdr || len(ob.preds) != 2 || ob.term != irTermBranch || ob.termCond == railIRNoVal {
				return false
			}
			// Verify outer IV starts at const >= 0 and steps by positive const.
			op := &f.phis[vn.arg0]
			if op.inCount != 2 {
				return false
			}
			obRPO := rpoIdx[vn.block]
			var oInit, oNext uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < op.inCount; k++ {
				inp := f.phiInputs[op.inStart+uint32(k)]
				if int(inp.pred) < nBlocks && rpoIdx[inp.pred] >= 0 && rpoIdx[inp.pred] < obRPO {
					oInit = inp.val
				} else {
					oNext = inp.val
				}
			}
			if oInit == railIRNoVal || oNext == railIRNoVal || f.nodes[oInit].op != irConstI32 || int32(f.nodes[oInit].imm64) < 0 {
				return false
			}
			on := &f.nodes[oNext]
			if on.dead || on.op != irI32Add {
				return false
			}
			oStep := int32(0)
			if on.arg0 == v && f.nodes[on.arg1].op == irConstI32 {
				oStep = int32(f.nodes[on.arg1].imm64)
			} else if on.arg1 == v && f.nodes[on.arg0].op == irConstI32 {
				oStep = int32(f.nodes[on.arg0].imm64)
			}
			if oStep <= 0 || oStep > 64 {
				return false
			}
			// Check ob's branch proves v <_s oLim (with oLim <= maxLim) on the edge dominating preID.
			var trueDom bool
			if ob.succ0 != railIRNoBlock && dominates(ob.succ0, preID) && (ob.succ1 == railIRNoBlock || !dominates(ob.succ1, preID)) {
				trueDom = true
			} else if ob.succ1 != railIRNoBlock && dominates(ob.succ1, preID) && (ob.succ0 == railIRNoBlock || !dominates(ob.succ0, preID)) {
				trueDom = false
			} else {
				return false
			}
			oc := &f.nodes[ob.termCond]
			if oc.dead {
				return false
			}
			cop := oc.op
			if !trueDom {
				cop = invertIntCmpOp(cop)
			}
			if oc.arg0 == v && oc.arg1 != railIRNoVal && f.nodes[oc.arg1].op == irConstI32 {
				oLim := int32(f.nodes[oc.arg1].imm64)
				if (cop == irI32LtS || cop == irI32LtU) && oLim > 0 && oLim <= maxLim {
					return true
				}
				if (cop == irI32LeS || cop == irI32LeU) && oLim >= 0 && oLim < maxLim {
					return true
				}
			}
			return false
		}
		var ivPhi uint16 = railIRNoVal
		var ivInit uint16 = railIRNoVal
		var ivInitConst bool
		var ivInitVal int32
		var ivStep int32
		var limNode uint16 = railIRNoVal
		var limIsConst bool
		var limVal uint32
		var limNConst int32
		condTerm := latch.termCond
		if isTopTested {
			condTerm = hdr.termCond
		}
		condNd := &f.nodes[condTerm]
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
			testVar := nextV
			if isTopTested {
				testVar = pnid
			}
			var cmpOp irOp
			var rhs uint16 = railIRNoVal
			if condNd.arg0 == testVar && condNd.arg1 != railIRNoVal {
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
				if nS <= 0 || nS >= 0x7FFF_FFFF {
					continue
				}
				if initNd.op == irConstI32 && int32(initNd.imm64) >= 0 {
					c0 := int32(initNd.imm64)
					if nS <= c0 {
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
					ivInit = initV
					ivInitConst = true
					ivInitVal = c0
					ivStep = step
					limNode = rhs
					limIsConst = true
					limVal = uint32(exactMaxIV + 1)
					limNConst = nS
					break
				}
				// Dynamic non-negative init proven < nS with power-of-2 step (e.g. outer loop IV).
				if cmpOp != irI32Ne && (step&(step-1)) == 0 && proveNonNegLt(initV, nS) {
					ivPhi = pnid
					ivInit = initV
					ivInitConst = false
					ivStep = step
					limNode = rhs
					limIsConst = true
					limNConst = nS
					break
				}
			}
			// Dynamic invariant N with step == 1 and c0 == 0, proved >= 1 by preID.
			if !isTopTested && initNd.op == irConstI32 && int32(initNd.imm64) == 0 && step == 1 &&
				!f.nodes[rhs].dead && f.nodes[rhs].typ == mtI32 &&
				inLoop[f.nodes[rhs].block] != epoch && dominates(f.nodes[rhs].block, preID) &&
				preGuaranteesPos(rhs, cmpOp == irI32LtS) {
				ivPhi = pnid
				ivInit = initV
				ivInitConst = true
				ivInitVal = 0
				ivStep = 1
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
			hoistLd  bool   // true if lenVal is a pure loop-invariant irLoad inside L
			subBase  uint16 // railIRNoVal unless (subBase - ivPhi)
			addBase  uint16 // railIRNoVal unless (addBase + ivPhi + addOff)
			addOff   uint32 // constant offset for (ivPhi + addOff) or (addBase + ivPhi + addOff)
			hasAdd   bool
		}
		// Match `ivPhi`, `ivPhi + C`, `invBase + ivPhi`, or `(invBase + ivPhi) + C` (commutatively).
		// Also accept pure in-loop i32 ALU expressions whose operands are loop-invariant
		// (depth <= 3, e.g. `row*W` or `i + 32` before LICM hoists them), which are
		// materialized into the preheader check block when emitting the hoisted guard.
		var isLoopInvI32Depth func(v uint16, depth int) bool
		isLoopInvI32Depth = func(v uint16, depth int) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return false
			}
			vn := &f.nodes[v]
			if vn.dead || vn.typ != mtI32 {
				return false
			}
			if vn.op.isConst() {
				return true
			}
			if inLoop[vn.block] != epoch {
				return dominates(vn.block, preID)
			}
			if depth <= 0 {
				return false
			}
			switch vn.op {
			case irI32Add, irI32Sub, irI32Mul, irI32Shl, irI32ShrU, irI32ShrS, irI32And, irI32Or, irI32Xor:
				return isLoopInvI32Depth(vn.arg0, depth-1) && isLoopInvI32Depth(vn.arg1, depth-1)
			}
			return false
		}
		isLoopInvI32 := func(v uint16) bool {
			return isLoopInvI32Depth(v, 3)
		}
		matchAddIV := func(v uint16) (base uint16, off uint32, ok bool) {
			cur := v
			base = railIRNoVal
			for depth := 0; depth < 4 && cur != railIRNoVal && int(cur) < len(f.nodes); depth++ {
				if cur == ivPhi {
					return base, off, true
				}
				nd := &f.nodes[cur]
				if nd.dead || nd.op != irI32Add || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
					return railIRNoVal, 0, false
				}
				if f.nodes[nd.arg1].op == irConstI32 {
					off += uint32(f.nodes[nd.arg1].imm64)
					cur = nd.arg0
					continue
				}
				if f.nodes[nd.arg0].op == irConstI32 {
					off += uint32(f.nodes[nd.arg0].imm64)
					cur = nd.arg1
					continue
				}
				if base == railIRNoVal && isLoopInvI32(nd.arg0) {
					base = nd.arg0
					cur = nd.arg1
					continue
				}
				if base == railIRNoVal && isLoopInvI32(nd.arg1) {
					base = nd.arg1
					cur = nd.arg0
					continue
				}
				return railIRNoVal, 0, false
			}
			return railIRNoVal, 0, false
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
			var idxVal uint16 = railIRNoVal
			switch op {
			case irI32LeU: // len <=_u idx -> trap
				if cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
					lenVal, idxVal = cn.arg0, cn.arg1
				}
			case irI32GeU: // idx >=_u len -> trap
				if cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
					idxVal, lenVal = cn.arg0, cn.arg1
				}
			}
			if lenVal == railIRNoVal || idxVal == railIRNoVal {
				continue
			}
			var subBase uint16 = railIRNoVal
			var addBase uint16 = railIRNoVal
			var addOff uint32
			hasAdd := false
			if idxVal != ivPhi {
				inNd := &f.nodes[idxVal]
				if (limIsConst || ivStep == 1) && (ivStep&(ivStep-1)) == 0 && !inNd.dead && inNd.op == irI32Sub && inNd.arg1 == ivPhi && isLoopInvI32(inNd.arg0) {
					subBase = inNd.arg0
				} else if (limIsConst || ivStep == 1) && (ivStep&(ivStep-1)) == 0 {
					ab, ao, okA := matchAddIV(idxVal)
					if !okA {
						continue
					}
					addBase, addOff, hasAdd = ab, ao, true
				} else {
					continue
				}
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
				subBase: subBase, addBase: addBase, addOff: addOff, hasAdd: hasAdd,
			})
		}
		if len(items) == 0 || len(f.nodes)+len(items)*24 >= railIRMaxNodes {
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
				loopDepth: f.blocks[preID].loopDepth,
			})
			chk := &f.blocks[chkID]
			addNode := func(nd irNode) uint16 {
				nd.block = chkID
				nd.physReg = regNone
				nd.homeSlot = railIRNoSlot
				id := uint16(len(f.nodes))
				f.nodes = append(f.nodes, nd)
				chk.nodes = append(chk.nodes, id)
				return id
			}
			addConst := func(v uint32) uint16 {
				return addNode(irNode{
					op: irConstI32, typ: mtI32, imm64: uint64(v),
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true,
				})
			}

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
					arg0 = addNode(f.nodes[arg0])
				}
				ldCopy := orig
				ldCopy.arg0 = arg0
				lenV = addNode(ldCopy)
			}

			// Compute span = ((nS - 1 - init) &^ (step - 1)) when needed.
			emitSpan := func() uint16 {
				if !limIsConst {
					// Dynamic limNode proven >= 1 with ivStep == 1 and ivInitVal == 0: span = limNode - 1.
					c1 := addConst(1)
					return addNode(irNode{op: irI32Sub, typ: mtI32, arg0: limNode, arg1: c1, arg2: railIRNoVal})
				}
				if ivInitConst {
					exactMax := ivInitVal + ((limNConst-1-ivInitVal)/ivStep)*ivStep
					return addConst(uint32(exactMax - ivInitVal))
				}
				cN1 := addConst(uint32(limNConst - 1))
				rem := addNode(irNode{op: irI32Sub, typ: mtI32, arg0: cN1, arg1: ivInit, arg2: railIRNoVal})
				if ivStep == 1 {
					return rem
				}
				cMask := addConst(^uint32(ivStep - 1))
				return addNode(irNode{op: irI32And, typ: mtI32, arg0: rem, arg1: cMask, arg2: railIRNoVal})
			}

			var materializeInv func(v uint16) uint16
			materializeInv = func(v uint16) uint16 {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return v
				}
				orig := f.nodes[v]
				if int(orig.block) >= nBlocks || inLoop[orig.block] != epoch {
					return v
				}
				if orig.op.isConst() {
					return addNode(orig)
				}
				a0 := materializeInv(orig.arg0)
				a1 := materializeInv(orig.arg1)
				cp := orig
				cp.arg0 = a0
				cp.arg1 = a1
				cp.arg2 = railIRNoVal
				return addNode(cp)
			}

			var cmpID uint16
			if it.subBase != railIRNoVal {
				// Exact max unsigned value of (subBase - iv) across all iterations:
				// firstIdx = subBase - init; if firstIdx >=_u span -> firstIdx else (firstIdx & (step-1)) - step.
				initNode := ivInit
				if ivInitConst {
					initNode = addConst(uint32(ivInitVal))
				}
				subBaseV := materializeInv(it.subBase)
				firstIdx := addNode(irNode{op: irI32Sub, typ: mtI32, arg0: subBaseV, arg1: initNode, arg2: railIRNoVal})
				spanV := emitSpan()
				noUnder := addNode(irNode{op: irI32GeU, typ: mtI32, arg0: firstIdx, arg1: spanV, arg2: railIRNoVal})
				var wrapVal uint16
				if ivStep == 1 {
					wrapVal = addConst(0xFFFF_FFFF)
				} else {
					cMod := addConst(uint32(ivStep - 1))
					modV := addNode(irNode{op: irI32And, typ: mtI32, arg0: firstIdx, arg1: cMod, arg2: railIRNoVal})
					cSt := addConst(uint32(ivStep))
					wrapVal = addNode(irNode{op: irI32Sub, typ: mtI32, arg0: modV, arg1: cSt, arg2: railIRNoVal})
				}
				maxIdx := addNode(irNode{op: irSelect, typ: mtI32, arg0: firstIdx, arg1: wrapVal, arg2: noUnder})
				cmpID = addNode(irNode{op: irI32LeU, typ: mtI32, arg0: lenV, arg1: maxIdx, arg2: railIRNoVal})
			} else if it.hasAdd {
				// Exact max unsigned value of (addBase + iv + addOff) across all iterations:
				// firstIdx = addBase + init + addOff; lastIdx = firstIdx + span;
				// if lastIdx >=_u firstIdx (no wrap) -> lastIdx else (^uint32(step-1) | (firstIdx & (step-1))).
				var firstIdx uint16
				if it.addBase != railIRNoVal {
					firstIdx = materializeInv(it.addBase)
					if !ivInitConst {
						firstIdx = addNode(irNode{op: irI32Add, typ: mtI32, arg0: firstIdx, arg1: ivInit, arg2: railIRNoVal})
					}
					cOff := it.addOff
					if ivInitConst {
						cOff += uint32(ivInitVal)
					}
					if cOff != 0 {
						cNode := addConst(cOff)
						firstIdx = addNode(irNode{op: irI32Add, typ: mtI32, arg0: firstIdx, arg1: cNode, arg2: railIRNoVal})
					}
				} else if ivInitConst {
					firstIdx = addConst(uint32(ivInitVal) + it.addOff)
				} else {
					firstIdx = ivInit
					if it.addOff != 0 {
						cNode := addConst(it.addOff)
						firstIdx = addNode(irNode{op: irI32Add, typ: mtI32, arg0: firstIdx, arg1: cNode, arg2: railIRNoVal})
					}
				}
				spanV := emitSpan()
				lastIdx := addNode(irNode{op: irI32Add, typ: mtI32, arg0: firstIdx, arg1: spanV, arg2: railIRNoVal})
				noWrap := addNode(irNode{op: irI32GeU, typ: mtI32, arg0: lastIdx, arg1: firstIdx, arg2: railIRNoVal})
				var wrapVal uint16
				if ivStep == 1 {
					wrapVal = addConst(0xFFFF_FFFF)
				} else {
					cMod := addConst(uint32(ivStep - 1))
					modV := addNode(irNode{op: irI32And, typ: mtI32, arg0: firstIdx, arg1: cMod, arg2: railIRNoVal})
					cHi := addConst(^uint32(ivStep - 1))
					wrapVal = addNode(irNode{op: irI32Or, typ: mtI32, arg0: cHi, arg1: modV, arg2: railIRNoVal})
				}
				maxIdx := addNode(irNode{op: irSelect, typ: mtI32, arg0: lastIdx, arg1: wrapVal, arg2: noWrap})
				cmpID = addNode(irNode{op: irI32LeU, typ: mtI32, arg0: lenV, arg1: maxIdx, arg2: railIRNoVal})
			} else if limIsConst && !ivInitConst {
				// Dynamic init proven 0 <= init < limNConst: lastIV = init + span; trap iff lenV <=_u lastIV.
				spanV := emitSpan()
				lastIV := addNode(irNode{op: irI32Add, typ: mtI32, arg0: ivInit, arg1: spanV, arg2: railIRNoVal})
				cmpID = addNode(irNode{op: irI32LeU, typ: mtI32, arg0: lenV, arg1: lastIV, arg2: railIRNoVal})
			} else {
				// Use limConst in chkID for constant bounds, or limNode directly for dynamic invariant bounds.
				boundV := limNode
				if limIsConst {
					boundV = addConst(limVal)
				}
				cmpID = addNode(irNode{op: irI32LtU, typ: mtI32, arg0: lenV, arg1: boundV, arg2: railIRNoVal})
			}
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
