// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// reversePriorityEncoderSelects rewrites forward first-match priority-encoder
// select chains:
//
//	acc_i = select(cond_i, acc_{i-1}, select(acc_{i-1} == C, val_i, acc_{i-1}))
//
// (and inverted / != C variants, including simplified 1-2 step bases) into
// equivalent reverse-order simple select chains:
//
//	r = C; for i = N-1 down to 0: r = select(cond_i, r, val_i)
//
// cutting the select count in half and eliminating all sentinel comparisons.
func (f *irFunc) reversePriorityEncoderSelects() bool {
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return false
	}
	hasEnoughSelects := false
	for _, bid := range f.rpo {
		cnt := 0
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irSelect && nd.typ == mtI32 {
				cnt++
				if cnt >= 6 {
					hasEnoughSelects = true
					break
				}
			}
		}
		if hasEnoughSelects {
			break
		}
	}
	if !hasEnoughSelects {
		return false
	}

	peMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(peMark)
	useCnt := irArenaMake[uint16](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if v := f.phiInputs[pd.inStart+uint32(k)].val; v != railIRNoVal && int(v) < nNodes {
					useCnt[v]++
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irPhi {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if v := args[i]; v != railIRNoVal && int(v) < nNodes {
					useCnt[v]++
				}
			}
			for _, v := range extra {
				if v != railIRNoVal && int(v) < nNodes {
					useCnt[v]++
				}
			}
		}
		if (b.term == irTermBranch || b.term == irTermBrTable || b.term == irTermReturn) && b.termCond != railIRNoVal && int(b.termCond) < nNodes {
			useCnt[b.termCond]++
		}
	}

	type peStep struct {
		cond       uint16
		val        uint16
		keepOnTrue bool
	}

	matchInnerGuard := func(innerID, accID uint16, bid uint16) (valID uint16, sentinel int32, cmpID uint16, ok bool) {
		if innerID == railIRNoVal || int(innerID) >= nNodes || useCnt[innerID] != 1 {
			return 0, 0, 0, false
		}
		in := &f.nodes[innerID]
		if in.dead || in.op != irSelect || in.typ != mtI32 || in.block != bid {
			return 0, 0, 0, false
		}
		cid := in.arg2
		if cid == railIRNoVal || int(cid) >= nNodes || useCnt[cid] != 1 {
			return 0, 0, 0, false
		}
		cn := &f.nodes[cid]
		if cn.dead || cn.block != bid || (cn.op != irI32Eq && cn.op != irI32Ne) {
			return 0, 0, 0, false
		}
		var cVal int32
		if cn.arg0 == accID && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 {
			cVal = int32(f.nodes[cn.arg1].imm64)
		} else if cn.arg1 == accID && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 {
			cVal = int32(f.nodes[cn.arg0].imm64)
		} else {
			return 0, 0, 0, false
		}
		var vID uint16
		if cn.op == irI32Eq && in.arg1 == accID {
			vID = in.arg0
		} else if cn.op == irI32Ne && in.arg0 == accID {
			vID = in.arg1
		} else {
			return 0, 0, 0, false
		}
		if vID == railIRNoVal || int(vID) >= nNodes || f.nodes[vID].op != irConstI32 {
			return 0, 0, 0, false
		}
		if int32(f.nodes[vID].imm64) == cVal {
			return 0, 0, 0, false
		}
		return vID, cVal, cid, true
	}

	changed := false
	visited := make([]bool, nNodes)
	var steps []peStep
	var baseSteps []peStep
	var deadOld []uint16

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) < 6 {
			continue
		}
		for ni := len(b.nodes) - 1; ni >= 0; ni-- {
			rootID := b.nodes[ni]
			if int(rootID) >= nNodes || visited[rootID] {
				continue
			}
			rn := &f.nodes[rootID]
			if rn.dead || rn.op != irSelect || rn.typ != mtI32 {
				continue
			}

			steps = steps[:0]
			deadOld = deadOld[:0]
			var sentinel int32
			haveSentinel := false
			curID := rootID
			for len(steps) < 32 {
				cn := &f.nodes[curID]
				if cn.dead || cn.op != irSelect || cn.typ != mtI32 || cn.block != bid {
					break
				}
				if curID != rootID && useCnt[curID] != 3 {
					break
				}
				var prevAcc, valID, innerID, cmpID uint16
				var sent int32
				var keepOnTrue, ok bool
				if v, s, c, m := matchInnerGuard(cn.arg1, cn.arg0, bid); m {
					prevAcc, valID, innerID, cmpID, sent, keepOnTrue, ok = cn.arg0, v, cn.arg1, c, s, true, true
				} else if v, s, c, m := matchInnerGuard(cn.arg0, cn.arg1, bid); m {
					prevAcc, valID, innerID, cmpID, sent, keepOnTrue, ok = cn.arg1, v, cn.arg0, c, s, false, true
				}
				if !ok {
					break
				}
				if !haveSentinel {
					sentinel = sent
					haveSentinel = true
				} else if sent != sentinel {
					break
				}
				if curID != rootID {
					deadOld = append(deadOld, curID)
				}
				deadOld = append(deadOld, innerID, cmpID)
				steps = append(steps, peStep{cond: cn.arg2, val: valID, keepOnTrue: keepOnTrue})
				curID = prevAcc
			}
			if len(steps) < 3 {
				continue
			}

			baseSteps = baseSteps[:0]
			baseID := curID
			var sentNodeID uint16 = railIRNoVal
			for hops := 0; hops < 3; hops++ {
				if baseID == railIRNoVal || int(baseID) >= nNodes {
					break
				}
				bn := &f.nodes[baseID]
				if bn.dead {
					break
				}
				if bn.op == irConstI32 && int32(bn.imm64) == sentinel {
					sentNodeID = baseID
					break
				}
				if bn.op != irSelect || bn.typ != mtI32 || bn.block != bid {
					break
				}
				wantUses := uint16(1)
				if hops == 0 {
					wantUses = 3
				}
				if useCnt[baseID] != wantUses {
					break
				}
				if bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && int32(f.nodes[bn.arg1].imm64) != sentinel {
					deadOld = append(deadOld, baseID)
					baseSteps = append(baseSteps, peStep{cond: bn.arg2, val: bn.arg1, keepOnTrue: true})
					baseID = bn.arg0
					continue
				}
				if bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op == irConstI32 && int32(f.nodes[bn.arg0].imm64) != sentinel {
					deadOld = append(deadOld, baseID)
					baseSteps = append(baseSteps, peStep{cond: bn.arg2, val: bn.arg0, keepOnTrue: false})
					baseID = bn.arg1
					continue
				}
				break
			}
			if sentNodeID == railIRNoVal {
				continue
			}

			total := len(steps) + len(baseSteps)
			if len(f.nodes)+total >= railIRMaxNodes {
				continue
			}
			ordered := make([]peStep, 0, total)
			ordered = append(ordered, steps...)
			for k := len(baseSteps) - 1; k >= 0; k-- {
				ordered = append(ordered, baseSteps[k])
			}

			newIDs := make([]uint16, 0, total-1)
			acc := sentNodeID
			for i := 0; i < total-1; i++ {
				st := ordered[i]
				nid := uint16(len(f.nodes))
				a0, a1 := acc, st.val
				if !st.keepOnTrue {
					a0, a1 = st.val, acc
				}
				f.nodes = append(f.nodes, irNode{
					op:       irSelect,
					typ:      mtI32,
					arg0:     a0,
					arg1:     a1,
					arg2:     st.cond,
					block:    bid,
					physReg:  regNone,
					homeSlot: railIRNoSlot,
				})
				newIDs = append(newIDs, nid)
				acc = nid
			}
			last := ordered[total-1]
			rn = &f.nodes[rootID]
			if last.keepOnTrue {
				rn.arg0 = acc
				rn.arg1 = last.val
			} else {
				rn.arg0 = last.val
				rn.arg1 = acc
			}
			rn.arg2 = last.cond
			visited[rootID] = true
			for _, oid := range deadOld {
				visited[oid] = true
				f.nodes[oid].dead = true
			}

			if len(newIDs) > 0 {
				oldLen := len(b.nodes)
				b.nodes = append(b.nodes, make([]uint16, len(newIDs))...)
				copy(b.nodes[ni+len(newIDs):], b.nodes[ni:oldLen])
				copy(b.nodes[ni:ni+len(newIDs)], newIDs)
			}
			changed = true
		}
	}
	return changed
}

func isMemWriteOp(op irOp) bool {
	switch op {
	case irStore, irMemCopy, irMemFill, irMemVecAddI32, irCall, irCallIndirect, irMemGrow:
		return true
	}
	return false
}

func (f *irFunc) makeNoMemWriteBetween() (
	nodeOrder []int32,
	blockHasWrite []bool,
	dominates func(a, b uint16) bool,
	noMemWriteBetween func(ldID, targetID, targetBlk uint16) bool,
) {
	nNodes := len(f.nodes)
	nBlks := len(f.blocks)
	nodeOrder = make([]int32, nNodes)
	blockHasWrite = make([]bool, nBlks)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for i, nid := range b.nodes {
			nodeOrder[nid] = int32(i)
			nd := &f.nodes[nid]
			if !nd.dead && isMemWriteOp(nd.op) {
				blockHasWrite[bid] = true
			}
		}
	}

	rpoIdx := make([]int, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	idom := make([]int, len(f.rpo))
	for i := range idom {
		idom[i] = -1
	}
	if len(f.rpo) > 0 {
		idom[0] = 0
		intersect := func(a, b int) int {
			for a != b {
				for a > b {
					a = idom[a]
				}
				for b > a {
					b = idom[b]
				}
			}
			return a
		}
		for {
			ch := false
			for ri := 1; ri < len(f.rpo); ri++ {
				bid := f.rpo[ri]
				newID := -1
				for _, p := range f.blocks[bid].preds {
					pri := rpoIdx[p]
					if pri < 0 || idom[pri] < 0 {
						continue
					}
					if newID < 0 {
						newID = pri
					} else {
						newID = intersect(pri, newID)
					}
				}
				if newID >= 0 && newID != idom[ri] {
					idom[ri] = newID
					ch = true
				}
			}
			if !ch {
				break
			}
		}
	}
	dominates = func(a, b uint16) bool {
		if a == b {
			return true
		}
		ra, rb := rpoIdx[a], rpoIdx[b]
		if ra < 0 || rb < 0 || ra > rb {
			return false
		}
		cur := rb
		for cur > ra {
			next := idom[cur]
			if next < 0 || next == cur {
				return false
			}
			cur = next
		}
		return cur == ra
	}

	vis := make([]uint32, nBlks)
	var epoch uint32
	var stack []uint16

	noMemWriteBetween = func(ldID, targetID, targetBlk uint16) bool {
		ldBlk := f.nodes[ldID].block
		if ldBlk == targetBlk {
			lo, hi := nodeOrder[ldID], nodeOrder[targetID]
			if lo > hi {
				return false
			}
			if !blockHasWrite[targetBlk] {
				return true
			}
			b := &f.blocks[targetBlk]
			for i := lo + 1; i < hi; i++ {
				nd := &f.nodes[b.nodes[i]]
				if !nd.dead && isMemWriteOp(nd.op) {
					return false
				}
			}
			return true
		}
		if !dominates(ldBlk, targetBlk) {
			return false
		}
		if blockHasWrite[ldBlk] {
			lb := &f.blocks[ldBlk]
			for i := nodeOrder[ldID] + 1; i < int32(len(lb.nodes)); i++ {
				nd := &f.nodes[lb.nodes[i]]
				if !nd.dead && isMemWriteOp(nd.op) {
					return false
				}
			}
		}
		if blockHasWrite[targetBlk] {
			tb := &f.blocks[targetBlk]
			for i := int32(0); i < nodeOrder[targetID]; i++ {
				nd := &f.nodes[tb.nodes[i]]
				if !nd.dead && isMemWriteOp(nd.op) {
					return false
				}
			}
		}
		epoch++
		if epoch == 0 {
			for i := range vis {
				vis[i] = 0
			}
			epoch = 1
		}
		stack = stack[:0]
		for _, p := range f.blocks[targetBlk].preds {
			if p == ldBlk {
				continue
			}
			if vis[p] != epoch {
				vis[p] = epoch
				stack = append(stack, p)
			}
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if blockHasWrite[cur] {
				return false
			}
			if cur == targetBlk {
				continue
			}
			for _, p := range f.blocks[cur].preds {
				if p == ldBlk {
					continue
				}
				if vis[p] != epoch {
					vis[p] = epoch
					stack = append(stack, p)
				}
			}
		}
		return true
	}
	return nodeOrder, blockHasWrite, dominates, noMemWriteBetween
}

func (f *irFunc) extractConstOffI32Mem(nd *irNode) (base uint16, off uint32, ok bool) {
	if (nd.sub &^ irMemFlagMask) != irMemI32 {
		return railIRNoVal, 0, false
	}
	fl := nd.sub & irMemFlagMask
	if fl == 0 {
		if nd.arg0 == railIRNoVal || int(nd.arg0) >= len(f.nodes) {
			return railIRNoVal, 0, false
		}
		a0 := &f.nodes[nd.arg0]
		if a0.op == irConstI32 {
			sum := uint64(uint32(a0.imm64)) + uint64(nd.imm32)
			if sum > 0x7FFF_FFFF {
				return railIRNoVal, 0, false
			}
			return railIRNoVal, uint32(sum), true
		}
		if nd.imm32 > 0x7FFF_FFFF {
			return railIRNoVal, 0, false
		}
		return nd.arg0, nd.imm32, true
	}
	if fl == irMemConstBaseFlag {
		if nd.arg2 == railIRNoVal || int(nd.arg2) >= len(f.nodes) || f.nodes[nd.arg2].op != irHostConstBase {
			return railIRNoVal, 0, false
		}
		cbOff := uint64(f.nodes[nd.arg2].imm32)
		if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irConstI32 {
			sum := cbOff + uint64(uint32(f.nodes[nd.arg0].imm64))
			if sum > 0x7FFF_FFFF {
				return railIRNoVal, 0, false
			}
			return railIRNoVal, uint32(sum), true
		}
		if cbOff > 0x7FFF_FFFF {
			return railIRNoVal, 0, false
		}
		return nd.arg0, uint32(cbOff), true
	}
	return railIRNoVal, 0, false
}

func invertI32CmpMemScan(op irOp) (irOp, bool) {
	switch op {
	case irI32Eq:
		return irI32Ne, true
	case irI32Ne:
		return irI32Eq, true
	case irI32GtS:
		return irI32LeS, true
	case irI32LeS:
		return irI32GtS, true
	case irI32GeS:
		return irI32LtS, true
	case irI32LtS:
		return irI32GeS, true
	}
	return irNop, false
}

func swapI32CmpMemScan(op irOp) (irOp, bool) {
	switch op {
	case irI32Eq, irI32Ne:
		return op, true
	case irI32GtS:
		return irI32LtS, true
	case irI32LtS:
		return irI32GtS, true
	case irI32GeS:
		return irI32LeS, true
	case irI32LeS:
		return irI32GeS, true
	}
	return irNop, false
}

// lowerContiguousMemSelectScans recognizes straight-line select chains scanning
// 4..16 contiguous i32 array elements (1-array or 2-array AND predicate) and
// lowers them to a single irMemScanI32 node (NEON vector compare + narrow + rbit/clz).
func (f *irFunc) lowerContiguousMemSelectScans() bool {
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		cnt := 0
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irSelect && nd.typ == mtI32 {
				cnt++
				if cnt >= 4 {
					hasCand = true
					break
				}
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	nodeOrder, _, dominates, noMemWriteBetween := f.makeNoMemWriteBetween()

	type predInfo struct {
		ldID     uint16
		base     uint16
		off      uint32
		cmp      irOp
		rhsNode  uint16
		rhsConst int32
	}
	extractPred := func(condID uint16, inverted bool) (predInfo, bool) {
		var p predInfo
		if condID == railIRNoVal || int(condID) >= nNodes {
			return p, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return p, false
		}
		switch cn.op {
		case irLoad:
			base, off, ok := f.extractConstOffI32Mem(cn)
			if !ok {
				return p, false
			}
			cmp := irI32Ne
			if inverted {
				cmp = irI32Eq
			}
			return predInfo{ldID: condID, base: base, off: off, cmp: cmp, rhsNode: railIRNoVal, rhsConst: 0}, true
		case irI32Eqz:
			if cn.arg0 == railIRNoVal || int(cn.arg0) >= nNodes || f.nodes[cn.arg0].op != irLoad {
				return p, false
			}
			base, off, ok := f.extractConstOffI32Mem(&f.nodes[cn.arg0])
			if !ok {
				return p, false
			}
			cmp := irI32Eq
			if inverted {
				cmp = irI32Ne
			}
			return predInfo{ldID: cn.arg0, base: base, off: off, cmp: cmp, rhsNode: railIRNoVal, rhsConst: 0}, true
		case irI32Eq, irI32Ne, irI32GtS, irI32GeS, irI32LtS, irI32LeS:
			cmp := cn.op
			var ldID, rhs uint16
			if cn.arg0 != railIRNoVal && int(cn.arg0) < nNodes && f.nodes[cn.arg0].op == irLoad {
				ldID, rhs = cn.arg0, cn.arg1
			} else if cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes && f.nodes[cn.arg1].op == irLoad {
				ldID, rhs = cn.arg1, cn.arg0
				var okS bool
				cmp, okS = swapI32CmpMemScan(cmp)
				if !okS {
					return p, false
				}
			} else {
				return p, false
			}
			if rhs == railIRNoVal || int(rhs) >= nNodes {
				return p, false
			}
			base, off, ok := f.extractConstOffI32Mem(&f.nodes[ldID])
			if !ok {
				return p, false
			}
			if inverted {
				var okI bool
				cmp, okI = invertI32CmpMemScan(cmp)
				if !okI {
					return p, false
				}
			}
			if f.nodes[rhs].op == irConstI32 {
				return predInfo{ldID: ldID, base: base, off: off, cmp: cmp, rhsNode: railIRNoVal, rhsConst: int32(f.nodes[rhs].imm64)}, true
			}
			return predInfo{ldID: ldID, base: base, off: off, cmp: cmp, rhsNode: rhs}, true
		}
		return p, false
	}

	type scanStep struct {
		val  int32
		pA   predInfo
		pB   predInfo
		hasB bool
	}

	selUse := make([]uint16, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if v := f.phiInputs[pd.inStart+uint32(k)].val; v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irSelect {
					selUse[v]++
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irPhi {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if v := args[i]; v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irSelect {
					selUse[v]++
				}
			}
			for _, v := range extra {
				if v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irSelect {
					selUse[v]++
				}
			}
		}
		if (b.term == irTermBranch || b.term == irTermBrTable || b.term == irTermReturn) && b.termCond != railIRNoVal && int(b.termCond) < nNodes && f.nodes[b.termCond].op == irSelect {
			selUse[b.termCond]++
		}
	}

	availAt := func(v, targetID, targetBlk uint16) bool {
		if v == railIRNoVal {
			return true
		}
		if int(v) >= nNodes || f.nodes[v].dead {
			return false
		}
		vb := f.nodes[v].block
		if vb == targetBlk {
			return nodeOrder[v] < nodeOrder[targetID]
		}
		return dominates(vb, targetBlk)
	}

	changed := false
	consumed := make([]bool, nNodes)
	var steps []scanStep
	var chainNodes []uint16

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := len(b.nodes) - 1; ni >= 0; ni-- {
			rootID := b.nodes[ni]
			if consumed[rootID] {
				continue
			}
			rn := &f.nodes[rootID]
			if rn.dead || rn.op != irSelect || rn.typ != mtI32 {
				continue
			}

			steps = steps[:0]
			chainNodes = chainNodes[:0]
			curID := rootID
			var sentinel int32
			foundInit := false
			expectUses := uint16(0)

			for len(steps) < 16 {
				if curID == railIRNoVal || int(curID) >= nNodes {
					break
				}
				cn := &f.nodes[curID]
				if cn.dead {
					break
				}
				if cn.op == irConstI32 {
					sentinel = int32(cn.imm64)
					foundInit = true
					break
				}
				if cn.op != irSelect || cn.typ != mtI32 || cn.block != bid {
					break
				}
				if curID != rootID && selUse[curID] != expectUses {
					break
				}

				matched := false
				tryNested := func(innerID, prevID uint16, outerInv bool) bool {
					if innerID == railIRNoVal || int(innerID) >= nNodes || selUse[innerID] != 1 {
						return false
					}
					in := &f.nodes[innerID]
					if in.dead || in.op != irSelect || in.typ != mtI32 || in.block != bid {
						return false
					}
					var valNode uint16
					var innerInv bool
					if in.arg1 == prevID && in.arg0 != railIRNoVal && f.nodes[in.arg0].op == irConstI32 {
						valNode, innerInv = in.arg0, false
					} else if in.arg0 == prevID && in.arg1 != railIRNoVal && f.nodes[in.arg1].op == irConstI32 {
						valNode, innerInv = in.arg1, true
					} else {
						return false
					}
					p2, ok2 := extractPred(cn.arg2, outerInv)
					p1, ok1 := extractPred(in.arg2, innerInv)
					if !ok1 || !ok2 {
						return false
					}
					if curID != rootID {
						chainNodes = append(chainNodes, curID)
					}
					chainNodes = append(chainNodes, innerID)
					steps = append(steps, scanStep{val: int32(f.nodes[valNode].imm64), pA: p2, pB: p1, hasB: true})
					curID = prevID
					expectUses = 2
					return true
				}
				if tryNested(cn.arg0, cn.arg1, false) || tryNested(cn.arg1, cn.arg0, true) {
					matched = true
				}
				if !matched {
					tryOne := func(valNode, prevID uint16, inv bool) bool {
						if valNode == railIRNoVal || int(valNode) >= nNodes || f.nodes[valNode].op != irConstI32 {
							return false
						}
						cnd := &f.nodes[cn.arg2]
						if !inv && cnd.op == irI32And && cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal {
							p1, ok1 := extractPred(cnd.arg0, false)
							p2, ok2 := extractPred(cnd.arg1, false)
							if ok1 && ok2 {
								if len(steps) > 0 && (!steps[0].hasB || p1.cmp != steps[0].pA.cmp || p2.cmp != steps[0].pB.cmp) {
									return false
								}
								if curID != rootID {
									chainNodes = append(chainNodes, curID)
								}
								steps = append(steps, scanStep{val: int32(f.nodes[valNode].imm64), pA: p1, pB: p2, hasB: true})
								curID = prevID
								expectUses = 1
								return true
							}
						}
						if p1, ok1 := extractPred(cn.arg2, inv); ok1 {
							if len(steps) > 0 && (steps[0].hasB || p1.cmp != steps[0].pA.cmp || p1.base != steps[0].pA.base) {
								return false
							}
							if curID != rootID {
								chainNodes = append(chainNodes, curID)
							}
							steps = append(steps, scanStep{val: int32(f.nodes[valNode].imm64), pA: p1, hasB: false})
							curID = prevID
							expectUses = 1
							return true
						}
						return false
					}
					if tryOne(cn.arg0, cn.arg1, false) || tryOne(cn.arg1, cn.arg0, true) {
						matched = true
					}
				}
				if !matched {
					break
				}
			}

			n := len(steps)
			if !foundInit || n < 4 || n > 16 {
				continue
			}

			for l, r := 0, n-1; l < r; l, r = l+1, r-1 {
				steps[l], steps[r] = steps[r], steps[l]
			}

			s0 := steps[0]
			ok := true
			lastMatch := false
			var minOffA, minOffB uint32
			var startVal int32
			if steps[1].pA.off == s0.pA.off+4 {
				lastMatch = true
				minOffA = s0.pA.off
				minOffB = s0.pB.off
				startVal = s0.val
			} else if s0.pA.off >= 4 && steps[1].pA.off == s0.pA.off-4 {
				lastMatch = false
				minOffA = steps[n-1].pA.off
				minOffB = steps[n-1].pB.off
				startVal = steps[n-1].val
			} else {
				ok = false
			}
			if ok && (uint64(minOffA)+4*uint64(n) > 0x7FFF_FFFF || (s0.hasB && uint64(minOffB)+4*uint64(n) > 0x7FFF_FFFF)) {
				ok = false
			}
			if ok && s0.hasB && s0.pA.base != s0.pB.base {
				ok = false
			}
			if ok && (!availAt(s0.pA.base, rootID, bid) || !availAt(s0.pA.rhsNode, rootID, bid) || (s0.hasB && !availAt(s0.pB.rhsNode, rootID, bid))) {
				ok = false
			}
			for i := 0; i < n && ok; i++ {
				st := steps[i]
				lane := i
				if !lastMatch {
					lane = n - 1 - i
				}
				if st.hasB != s0.hasB ||
					st.val != startVal+int32(lane) ||
					st.pA.base != s0.pA.base ||
					st.pA.cmp != s0.pA.cmp ||
					st.pA.rhsNode != s0.pA.rhsNode ||
					(st.pA.rhsNode == railIRNoVal && st.pA.rhsConst != s0.pA.rhsConst) ||
					st.pA.off != minOffA+4*uint32(lane) {
					ok = false
					break
				}
				if st.hasB {
					if st.pB.base != s0.pB.base ||
						st.pB.cmp != s0.pB.cmp ||
						st.pB.rhsNode != s0.pB.rhsNode ||
						(st.pB.rhsNode == railIRNoVal && st.pB.rhsConst != s0.pB.rhsConst) ||
						st.pB.off != minOffB+4*uint32(lane) {
						ok = false
						break
					}
				}
				if !noMemWriteBetween(st.pA.ldID, rootID, bid) {
					ok = false
					break
				}
				if st.hasB && !noMemWriteBetween(st.pB.ldID, rootID, bid) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}

			descIdx := uint32(len(f.memScans))
			f.memScans = append(f.memScans, irMemScanDesc{
				count:     uint16(n),
				offA:      minOffA,
				offB:      minOffB,
				rhsAConst: s0.pA.rhsConst,
				rhsBConst: s0.pB.rhsConst,
				cmpA:      s0.pA.cmp,
				cmpB:      s0.pB.cmp,
				sentinel:  sentinel,
				startVal:  startVal,
				lastMatch: lastMatch,
				hasB:      s0.hasB,
			})
			rn.op = irMemScanI32
			rn.typ = mtI32
			rn.arg0 = s0.pA.rhsNode
			rn.arg1 = railIRNoVal
			if s0.hasB {
				rn.arg1 = s0.pB.rhsNode
			}
			rn.arg2 = s0.pA.base
			rn.imm32 = descIdx
			consumed[rootID] = true
			for _, cid := range chainNodes {
				consumed[cid] = true
				f.nodes[cid].dead = true
			}
			changed = true
		}
	}
	return changed
}

// lowerContiguousMemVecAdds recognizes >= 4 contiguous straight-line i32
// read-modify-write stores `A[k] = A[k] + delta` in a single basic block and
// lowers them to one irMemVecAddI32 node (NEON vector load + add + store).
func (f *irFunc) lowerContiguousMemVecAdds() bool {
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		cnt := 0
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irStore && (nd.sub&^irMemFlagMask) == irMemI32 &&
				nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes &&
				(f.nodes[nd.arg1].op == irI32Add || f.nodes[nd.arg1].op == irI32Sub) {
				cnt++
				if cnt >= 4 {
					hasCand = true
					break
				}
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	nodeOrder, _, dominates, noMemWriteBetween := f.makeNoMemWriteBetween()
	availAt := func(v, targetID, targetBlk uint16) bool {
		if v == railIRNoVal {
			return true
		}
		if int(v) >= nNodes || f.nodes[v].dead {
			return false
		}
		vb := f.nodes[v].block
		if vb == targetBlk {
			return nodeOrder[v] < nodeOrder[targetID]
		}
		return dominates(vb, targetBlk)
	}

	type rmwItem struct {
		stID       uint16
		ldID       uint16
		base       uint16
		off        uint32
		deltaNode  uint16
		deltaConst int32
	}

	changed := false
	var run []rmwItem

	flushRun := func(bid uint16) {
		n := len(run)
		if n < 4 {
			run = run[:0]
			return
		}
		first := run[0]
		last := run[n-1]
		minOff := first.off
		maxOff := first.off
		for i := 1; i < n; i++ {
			if run[i].off < minOff {
				minOff = run[i].off
			}
			if run[i].off > maxOff {
				maxOff = run[i].off
			}
		}
		if uint64(maxOff)-uint64(minOff) != 4*uint64(n-1) || uint64(minOff)+4*uint64(n) > 0x7FFF_FFFF || n > 64 {
			run = run[:0]
			return
		}
		var seen uint64
		ok := availAt(first.base, last.stID, bid) && availAt(first.deltaNode, last.stID, bid)
		for i := 0; i < n && ok; i++ {
			d := run[i].off - minOff
			if d&3 != 0 {
				ok = false
				break
			}
			idx := d >> 2
			if seen&(1<<idx) != 0 {
				ok = false
				break
			}
			seen |= 1 << idx
			if !noMemWriteBetween(run[i].ldID, first.stID, bid) {
				ok = false
				break
			}
		}
		if !ok || seen != (uint64(1)<<uint(n))-1 {
			run = run[:0]
			return
		}

		descIdx := uint32(len(f.memVecAdds))
		f.memVecAdds = append(f.memVecAdds, irMemVecAddDesc{
			count:      uint16(n),
			off:        minOff,
			deltaConst: first.deltaConst,
		})
		for i := 0; i < n-1; i++ {
			f.nodes[run[i].stID].dead = true
		}
		ln := &f.nodes[last.stID]
		ln.op = irMemVecAddI32
		ln.typ = mtNone
		ln.sub = 0
		ln.arg0 = first.base
		ln.arg1 = first.deltaNode
		ln.arg2 = railIRNoVal
		ln.imm32 = descIdx
		changed = true
		run = run[:0]
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		run = run[:0]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if nd.op != irStore {
				if isMemWriteOp(nd.op) {
					flushRun(bid)
				}
				continue
			}
			base, off, ok := f.extractConstOffI32Mem(nd)
			if !ok || nd.arg1 == railIRNoVal || int(nd.arg1) >= nNodes {
				flushRun(bid)
				continue
			}
			an := &f.nodes[nd.arg1]
			var ldID, deltaNode uint16 = railIRNoVal, railIRNoVal
			var deltaConst int32
			matchAdd := false
			if an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
				tryPair := func(lCand, dCand uint16) bool {
					if int(lCand) >= nNodes || int(dCand) >= nNodes || f.nodes[lCand].op != irLoad {
						return false
					}
					lb, lo, okL := f.extractConstOffI32Mem(&f.nodes[lCand])
					if !okL || lb != base || lo != off {
						return false
					}
					ldID = lCand
					if f.nodes[dCand].op == irConstI32 {
						deltaNode = railIRNoVal
						deltaConst = int32(f.nodes[dCand].imm64)
					} else {
						deltaNode = dCand
					}
					return true
				}
				if tryPair(an.arg0, an.arg1) || tryPair(an.arg1, an.arg0) {
					matchAdd = true
				}
			} else if an.op == irI32Sub && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal &&
				int(an.arg0) < nNodes && int(an.arg1) < nNodes &&
				f.nodes[an.arg0].op == irLoad && f.nodes[an.arg1].op == irConstI32 {
				lb, lo, okL := f.extractConstOffI32Mem(&f.nodes[an.arg0])
				if okL && lb == base && lo == off {
					ldID = an.arg0
					deltaNode = railIRNoVal
					deltaConst = -int32(f.nodes[an.arg1].imm64)
					matchAdd = true
				}
			}
			if !matchAdd {
				flushRun(bid)
				continue
			}
			item := rmwItem{stID: nid, ldID: ldID, base: base, off: off, deltaNode: deltaNode, deltaConst: deltaConst}
			if len(run) > 0 {
				p := run[0]
				if p.base != item.base || p.deltaNode != item.deltaNode || (p.deltaNode == railIRNoVal && p.deltaConst != item.deltaConst) {
					flushRun(bid)
				}
			}
			run = append(run, item)
		}
		flushRun(bid)
	}
	return changed
}

// emitMemScanI32 lowers irMemScanI32 using only non-allocatable scratch regs
// V1, V15, V31 and X1, X16, X17.
func (e *irEmitter) emitMemScanI32(nid uint16) {
	a := e.f.a
	nd := &e.ir.nodes[nid]
	desc := &e.ir.memScans[nd.imm32]
	n := int(desc.count)

	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberGP(X17)

	basePtr := linMemReg
	if nd.arg2 != railIRNoVal {
		rBase := e.loadGP(nd.arg2, X1)
		a.AddExtUXTW(X1, linMemReg, rBase)
		basePtr = X1
	}
	// Ensure subsequent loadGP(..., X17) never thinks X1 holds a cached IR value.
	e.clobberScratchGP()

	broadcastRhs := func(rhsNode uint16, rhsConst int32) {
		if rhsNode == railIRNoVal && rhsConst == 0 {
			a.Eor16b(15, 15, 15)
			return
		}
		var r Reg
		if rhsNode == railIRNoVal {
			a.MovImm32(X17, rhsConst)
			r = X17
		} else {
			r = e.loadGP(rhsNode, X17)
		}
		a.NeonDupGprS(15, r)
	}

	// emitChunk4Mask loads 4 i32s at [basePtr + byteOff], compares against V15,
	// narrows to 4 bytes (0xFF/0x00 per lane) in low 32 bits of dstGP (high 32 bits 0).
	// Clobbers V1 and X17 (never touches X1, X16 unless dstGP==X16, V15, V31).
	emitChunk4Mask := func(dstGP Reg, byteOff uint32, cmpOp irOp) {
		if byteOff%16 == 0 && byteOff <= 65520 {
			a.LdrQ(1, basePtr, int32(byteOff))
		} else if byteOff <= 4095 {
			a.AddImm64(X17, basePtr, byteOff)
			a.LdrQ(1, X17, 0)
		} else {
			a.MovImm32(X17, int32(byteOff))
			a.Add64(X17, basePtr, X17)
			a.LdrQ(1, X17, 0)
		}
		switch cmpOp {
		case irI32Eq:
			a.NeonCmeqS(1, 1, 15)
		case irI32Ne:
			a.NeonCmeqS(1, 1, 15)
			a.NeonNot16b(1, 1)
		case irI32GtS:
			a.NeonCmgtS(1, 1, 15)
		case irI32GeS:
			a.NeonCmgeS(1, 1, 15)
		case irI32LtS:
			a.NeonCmgtS(1, 15, 1)
		case irI32LeS:
			a.NeonCmgeS(1, 15, 1)
		}
		a.NeonXtnHfromS(1, 1)
		a.NeonXtnBfromH(1, 1)
		a.FmovToGpr(dstGP, 1, true)
	}

	// emitGroupMask computes an up-to-8-lane byte mask (bytes 0..grpCount-1 = 0xFF/0x00,
	// upper bytes 0) into X16 for lanes [grpStart .. grpStart+grpCount-1].
	emitGroupMask := func(baseOff uint32, grpStart, grpCount int, cmpOp irOp) {
		emitChunk4Mask(X16, baseOff+4*uint32(grpStart), cmpOp)
		if grpCount > 4 {
			shift := grpCount - 4
			emitChunk4Mask(X17, baseOff+4*uint32(grpStart+shift), cmpOp)
			a.LslImm(X17, X17, uint8(8*shift), false)
			a.Orr64(X16, X16, X17)
		}
	}

	// For 2-array AND scans, scan a dynamic-RHS array before a constant-RHS array
	// and short-circuit on mask1 == 0.
	arg1, rhs1, off1, cmp1 := nd.arg0, desc.rhsAConst, desc.offA, desc.cmpA
	arg2, rhs2, off2, cmp2 := nd.arg1, desc.rhsBConst, desc.offB, desc.cmpB
	if desc.hasB && nd.arg0 == railIRNoVal && nd.arg1 != railIRNoVal {
		arg1, rhs1, off1, cmp1, arg2, rhs2, off2, cmp2 = arg2, rhs2, off2, cmp2, arg1, rhs1, off1, cmp1
	}

	// emitCombinedGroup computes the combined mask (Array1 [& Array2]) for
	// [grpStart .. grpStart+grpCount-1] into X16.
	emitCombinedGroup := func(grpStart, grpCount int) {
		broadcastRhs(arg1, rhs1)
		emitGroupMask(off1, grpStart, grpCount, cmp1)
		if desc.hasB {
			cbzSkip := a.Cbz64(X16)
			a.FmovFromGpr(31, X16, true)
			broadcastRhs(arg2, rhs2)
			emitGroupMask(off2, grpStart, grpCount, cmp2)
			a.FmovToGpr(X17, 31, true)
			a.And64(X16, X16, X17)
			e.f.patchBranch19(cbzSkip, a.Len())
		}
	}

	d := e.destGP(nd, X1)

	emitExtractFromX16 := func(grpStart int) {
		if desc.lastMatch {
			a.Clz(X17, X16, false)
			a.EorImm64(X17, X17, 63)
			a.LsrImm(X17, X17, 3, false)
		} else {
			a.Rbit(X17, X16, false)
			a.Clz(X17, X17, false)
			a.LsrImm(X17, X17, 3, false)
		}
		adj := desc.startVal + int32(grpStart)
		if adj == 0 {
			a.MovReg32(d, X17)
		} else if adj > 0 && adj <= 4095 {
			a.AddImm32(d, X17, uint32(adj))
		} else if adj < 0 && -adj <= 4095 {
			a.SubImm32(d, X17, uint32(-adj))
		} else {
			a.MovImm32(X16, adj)
			a.Add32(d, X17, X16)
		}
	}

	if n <= 8 {
		emitCombinedGroup(0, n)
		cbzMiss := a.Cbz64(X16)
		emitExtractFromX16(0)
		doneBr := a.Branch()
		e.f.patchBranch19(cbzMiss, a.Len())
		a.MovImm32(d, desc.sentinel)
		e.f.patchBranch26(doneBr, a.Len())
	} else {
		// 9..16 lanes: two 8-lane groups [0..7] and [n-8..n-1]; check priority group first!
		firstStart, secondStart := 0, n-8
		if desc.lastMatch {
			firstStart, secondStart = n-8, 0
		}
		emitCombinedGroup(firstStart, 8)
		cbzTrySecond := a.Cbz64(X16)
		emitExtractFromX16(firstStart)
		doneBr1 := a.Branch()
		e.f.patchBranch19(cbzTrySecond, a.Len())
		emitCombinedGroup(secondStart, 8)
		cbzMiss := a.Cbz64(X16)
		emitExtractFromX16(secondStart)
		doneBr2 := a.Branch()
		e.f.patchBranch19(cbzMiss, a.Len())
		a.MovImm32(d, desc.sentinel)
		donePC := a.Len()
		e.f.patchBranch26(doneBr1, donePC)
		e.f.patchBranch26(doneBr2, donePC)
	}

	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberGP(X17)
	e.commitGP(nd, d)
}

// emitMemVecAddI32 lowers irMemVecAddI32 using only non-allocatable scratch
// regs V1, V15 and X1, X16, X17.
func (e *irEmitter) emitMemVecAddI32(nid uint16) {
	a := e.f.a
	nd := &e.ir.nodes[nid]
	desc := &e.ir.memVecAdds[nd.imm32]
	n := int(desc.count)

	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberGP(X17)

	// Load delta into X17 (or its allocated reg) and broadcast into V15.
	var deltaReg Reg
	if nd.arg1 == railIRNoVal {
		a.MovImm32(X17, desc.deltaConst)
		deltaReg = X17
	} else {
		deltaReg = e.loadGP(nd.arg1, X17)
	}
	a.NeonDupGprS(15, deltaReg)

	// Compute basePtr = linMem + uint32(base) + desc.off in X1.
	basePtr := X1
	if nd.arg0 != railIRNoVal {
		rBase := e.loadGP(nd.arg0, X1)
		a.AddExtUXTW(X1, linMemReg, rBase)
		if desc.off != 0 {
			if desc.off <= 4095 {
				a.AddImm64(X1, X1, desc.off)
			} else {
				a.MovImm32(X16, int32(desc.off))
				a.Add64(X1, X1, X16)
			}
		}
	} else if desc.off == 0 {
		basePtr = linMemReg
	} else if desc.off <= 4095 {
		a.AddImm64(X1, linMemReg, desc.off)
	} else {
		a.MovImm32(X16, int32(desc.off))
		a.Add64(X1, linMemReg, X16)
	}

	pos := 0
	for pos+4 <= n {
		disp := int32(4 * pos)
		a.LdrQ(1, basePtr, disp)
		a.NeonAddS(1, 1, 15)
		a.StrQ(basePtr, disp, 1)
		pos += 4
	}
	for ; pos < n; pos++ {
		off := uint32(4 * pos)
		a.Load32(X16, basePtr, off)
		a.Add32(X16, X16, deltaReg)
		a.Store32(X16, basePtr, off)
	}

	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberGP(X17)
}
