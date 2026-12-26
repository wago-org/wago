// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

// threadConstAndOrBranchEdges threads short-circuit `AND`/`OR` branch edges
// through pure merge blocks (e.g. `while (p > 0 && flag > 0)` where a `break`
// path sets `flag = 0` and jumps to the merge block). When an incoming edge
// provides a constant to a Phi that forces `AND` to 0 or `OR` to 1, redirect
// that edge directly to the known successor, resolving any live merge-block
// Phis passed into the target's Phis.
func (f *irFunc) threadConstAndOrBranchEdges() bool {
	if len(f.blocks) < 3 {
		return false
	}
	nNodes := len(f.nodes)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	// Track whether any node/Phi is used outside its defining block by a non-Phi
	// (or by a Phi on an edge not coming from its defining block).
	badOutside := irArenaMake[bool](f.tmpArena, nNodes)
	markNonPhiUse := func(v, useBlk uint16) {
		if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].op.isConst() && f.nodes[v].block != useBlk {
			badOutside[v] = true
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.val != railIRNoVal && int(inp.val) < nNodes && !f.nodes[inp.val].op.isConst() {
					defBlk := f.nodes[inp.val].block
					if defBlk != bid && inp.pred != defBlk {
						badOutside[inp.val] = true
					}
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
				for i := uint16(0); i < nd.arg1; i++ {
					markNonPhiUse(f.extraArgs[nd.arg0+i], bid)
				}
				if nd.op == irCallIndirect {
					markNonPhiUse(nd.arg2, bid)
				}
			case irSelect, irMemCopy, irMemFill:
				markNonPhiUse(nd.arg0, bid)
				markNonPhiUse(nd.arg1, bid)
				markNonPhiUse(nd.arg2, bid)
			case irLoad:
				markNonPhiUse(nd.arg0, bid)
				if nd.sub&irMemConstBaseFlag != 0 {
					markNonPhiUse(nd.arg2, bid)
				}
			case irStore:
				markNonPhiUse(nd.arg0, bid)
				markNonPhiUse(nd.arg1, bid)
				if nd.sub&irMemConstBaseFlag != 0 {
					markNonPhiUse(nd.arg2, bid)
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			default:
				markNonPhiUse(nd.arg0, bid)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					markNonPhiUse(nd.arg1, bid)
				}
			}
		}
		if b.termCond != railIRNoVal {
			markNonPhiUse(b.termCond, bid)
		}
	}

	evalArm := func(armID, mID uint16) (phiID uint16, eval func(uint32) bool, ok bool) {
		if armID == railIRNoVal || int(armID) >= nNodes || f.nodes[armID].dead {
			return railIRNoVal, nil, false
		}
		an := &f.nodes[armID]
		if an.block != mID {
			return railIRNoVal, nil, false
		}
		if an.op == irPhi && an.typ == mtI32 {
			return armID, func(c uint32) bool { return c != 0 }, true
		}
		if an.op == irI32Eqz && an.arg0 != railIRNoVal && int(an.arg0) < nNodes {
			p := &f.nodes[an.arg0]
			if !p.dead && p.op == irPhi && p.block == mID && p.typ == mtI32 {
				return an.arg0, func(c uint32) bool { return c == 0 }, true
			}
		}
		if an.arg0 == railIRNoVal || an.arg1 == railIRNoVal || int(an.arg0) >= nNodes || int(an.arg1) >= nNodes {
			return railIRNoVal, nil, false
		}
		a0, a1 := &f.nodes[an.arg0], &f.nodes[an.arg1]
		var pID uint16
		var imm uint32
		swapped := false
		if !a0.dead && a0.op == irPhi && a0.block == mID && a0.typ == mtI32 && a1.op == irConstI32 {
			pID, imm = an.arg0, uint32(a1.imm64)
		} else if !a1.dead && a1.op == irPhi && a1.block == mID && a1.typ == mtI32 && a0.op == irConstI32 {
			pID, imm, swapped = an.arg1, uint32(a0.imm64), true
		} else {
			return railIRNoVal, nil, false
		}
		op := an.op
		switch op {
		case irI32Eq:
			return pID, func(c uint32) bool { return c == imm }, true
		case irI32Ne:
			return pID, func(c uint32) bool { return c != imm }, true
		case irI32LtS:
			if swapped {
				return pID, func(c uint32) bool { return int32(imm) < int32(c) }, true
			}
			return pID, func(c uint32) bool { return int32(c) < int32(imm) }, true
		case irI32LeS:
			if swapped {
				return pID, func(c uint32) bool { return int32(imm) <= int32(c) }, true
			}
			return pID, func(c uint32) bool { return int32(c) <= int32(imm) }, true
		case irI32GtS:
			if swapped {
				return pID, func(c uint32) bool { return int32(imm) > int32(c) }, true
			}
			return pID, func(c uint32) bool { return int32(c) > int32(imm) }, true
		case irI32GeS:
			if swapped {
				return pID, func(c uint32) bool { return int32(imm) >= int32(c) }, true
			}
			return pID, func(c uint32) bool { return int32(c) >= int32(imm) }, true
		case irI32LtU:
			if swapped {
				return pID, func(c uint32) bool { return imm < c }, true
			}
			return pID, func(c uint32) bool { return c < imm }, true
		case irI32LeU:
			if swapped {
				return pID, func(c uint32) bool { return imm <= c }, true
			}
			return pID, func(c uint32) bool { return c <= imm }, true
		case irI32GtU:
			if swapped {
				return pID, func(c uint32) bool { return imm > c }, true
			}
			return pID, func(c uint32) bool { return c > imm }, true
		case irI32GeU:
			if swapped {
				return pID, func(c uint32) bool { return imm >= c }, true
			}
			return pID, func(c uint32) bool { return c >= imm }, true
		}
		return railIRNoVal, nil, false
	}

	changed := false
	for _, mID := range f.rpo {
		m := &f.blocks[mID]
		if m.isLoopHdr || m.term != irTermBranch || m.termCond == railIRNoVal ||
			m.succ0 == railIRNoBlock || m.succ1 == railIRNoBlock || m.succ0 == m.succ1 || len(m.phis) == 0 {
			continue
		}
		// Require all live nodes in M to be pure and not used outside M.
		pureAndLocal := true
		for _, nid := range m.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if !nd.op.isPure() || badOutside[nid] {
				pureAndLocal = false
				break
			}
		}
		if !pureAndLocal {
			continue
		}
		for _, pnid := range m.phis {
			if !f.nodes[pnid].dead && badOutside[pnid] {
				pureAndLocal = false
				break
			}
		}
		if !pureAndLocal {
			continue
		}
		// Match `irI32And(a, b)` or `irI32Or(a, b)` (optionally wrapped in `irI32Eqz`).
		condID := m.termCond
		invertCond := false
		if int(condID) < nNodes && f.nodes[condID].op == irI32Eqz && f.nodes[condID].arg0 != railIRNoVal {
			invertCond = true
			condID = f.nodes[condID].arg0
		}
		if int(condID) >= nNodes || f.nodes[condID].dead {
			continue
		}
		cn := &f.nodes[condID]
		if cn.op != irI32And && cn.op != irI32Or {
			continue
		}
		isAnd := cn.op == irI32And
		type armSpec struct {
			phiID uint16
			eval  func(uint32) bool
		}
		var arms [2]armSpec
		nArms := 0
		if pid, ev, ok := evalArm(cn.arg0, mID); ok {
			arms[nArms] = armSpec{pid, ev}
			nArms++
		}
		if pid, ev, ok := evalArm(cn.arg1, mID); ok {
			arms[nArms] = armSpec{pid, ev}
			nArms++
		}
		if nArms == 0 {
			continue
		}

		// Helper to look up a Phi in M's incoming value from predID.
		mPhiVal := func(mpID, predID uint16) (uint16, bool) {
			mp := &f.phis[f.nodes[mpID].arg0]
			for k := uint16(0); k < mp.inCount; k++ {
				inp := f.phiInputs[mp.inStart+uint32(k)]
				if inp.pred == predID {
					return inp.val, true
				}
			}
			return railIRNoVal, false
		}

		// Snapshot predecessors of M and thread any that short-circuit.
		predsSnap := make([]uint16, len(m.preds))
		copy(predsSnap, m.preds)
		for _, predID := range predsSnap {
			if predID == railIRNoBlock || predID == mID || len(m.preds) < 2 {
				continue
			}
			pb := &f.blocks[predID]
			if pb.term != irTermJump && pb.term != irTermBranch {
				continue
			}
			if pb.term == irTermBranch && pb.succ0 == mID && pb.succ1 == mID {
				continue
			}
			known := false
			resTrue := false
			for ai := 0; ai < nArms; ai++ {
				v, ok := mPhiVal(arms[ai].phiID, predID)
				if !ok || v == railIRNoVal || int(v) >= nNodes || f.nodes[v].op != irConstI32 {
					continue
				}
				armT := arms[ai].eval(uint32(f.nodes[v].imm64))
				if isAnd && !armT {
					known, resTrue = true, false
					break
				}
				if !isAnd && armT {
					known, resTrue = true, true
					break
				}
			}
			if !known {
				continue
			}
			if invertCond {
				resTrue = !resTrue
			}
			tgtID := m.succ1
			if resTrue {
				tgtID = m.succ0
			}
			if tgtID == mID || tgtID == predID {
				continue
			}
			tgt := &f.blocks[tgtID]
			if tgt.isLoopHdr || pb.succ0 == tgtID || pb.succ1 == tgtID {
				continue
			}
			alreadyPred := false
			for _, pr := range tgt.preds {
				if pr == predID {
					alreadyPred = true
					break
				}
			}
			if alreadyPred {
				continue
			}
			// Verify every live Phi in tgt can resolve its incoming value from mID.
			tgtOK := true
			for _, pnid := range tgt.phis {
				if f.nodes[pnid].dead {
					continue
				}
				tp := &f.phis[f.nodes[pnid].arg0]
				found := false
				for ti := uint16(0); ti < tp.inCount; ti++ {
					tinp := f.phiInputs[tp.inStart+uint32(ti)]
					if tinp.pred == mID {
						found = true
						if tinp.val == railIRNoVal || int(tinp.val) >= nNodes {
							tgtOK = false
						} else if f.nodes[tinp.val].block == mID {
							if f.nodes[tinp.val].op != irPhi {
								tgtOK = false
							} else if _, ok := mPhiVal(tinp.val, predID); !ok {
								tgtOK = false
							}
						}
						break
					}
				}
				if !found || !tgtOK {
					tgtOK = false
					break
				}
			}
			if !tgtOK {
				continue
			}
			// Redirect predID -> tgtID.
			if pb.succ0 == mID {
				pb.succ0 = tgtID
			} else if pb.succ1 == mID {
				pb.succ1 = tgtID
			} else {
				continue
			}
			tgt.preds = append(tgt.preds, predID)
			for _, pnid := range tgt.phis {
				if f.nodes[pnid].dead {
					continue
				}
				phiIdx := f.nodes[pnid].arg0
				tp := &f.phis[phiIdx]
				for ti := uint16(0); ti < tp.inCount; ti++ {
					tinp := f.phiInputs[tp.inStart+uint32(ti)]
					if tinp.pred == mID {
						rval := tinp.val
						if f.nodes[rval].block == mID && f.nodes[rval].op == irPhi {
							rval, _ = mPhiVal(rval, predID)
						}
						f.appendPhiInputAlloc(phiIdx, predID, rval)
						break
					}
				}
			}
			for pi, pr := range m.preds {
				if pr == predID {
					m.preds = append(m.preds[:pi], m.preds[pi+1:]...)
					break
				}
			}
			for _, pnid := range m.phis {
				if f.nodes[pnid].dead {
					continue
				}
				mp := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < mp.inCount; k++ {
					if f.phiInputs[mp.inStart+uint32(k)].pred == predID {
						last := mp.inCount - 1
						if k < last {
							f.phiInputs[mp.inStart+uint32(k)] = f.phiInputs[mp.inStart+uint32(last)]
						}
						mp.inCount--
						break
					}
				}
			}
			changed = true
		}
	}
	return changed
}

// foldBranchCondSelectPhis specializes Phi inputs and single-predecessor uses
// along conditional branch edges when a value is an irSelect controlled by a
// condition implied by the branch (exact, negated, structurally equivalent or
// inverted compare, or conjunctive/disjunctive AND/OR clauses), and narrows
// single-use compares combined with a matching boolean guard via irI32And.
// Eliminates redundant cmov/csel, breaks false loop-carried dependencies, and
// uncovers pure induction variables.
func (f *irFunc) foldBranchCondSelectPhis() bool {
	if len(f.blocks) < 2 {
		return false
	}
	nNodes := len(f.nodes)
	changed := false

	sameVal := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if a == railIRNoVal || b == railIRNoVal || int(a) >= nNodes || int(b) >= nNodes {
			return false
		}
		na, nb := &f.nodes[a], &f.nodes[b]
		return na.op == nb.op && na.op.isConst() && na.imm64 == nb.imm64
	}
	isIntCmpOp := func(op irOp) bool {
		return (op >= irI32Eq && op <= irI32GeU) || (op >= irI64Eq && op <= irI64GeU)
	}
	// matchCondPolarity compares condition node `sc` against known condition `fc`.
	// Returns (matched, samePolarity): if matched, `sc != 0` iff `fc != 0` when
	// samePolarity is true, or `sc != 0` iff `fc == 0` when samePolarity is false.
	matchCondPolarity := func(sc, fc uint16) (bool, bool) {
		if sc == railIRNoVal || fc == railIRNoVal || int(sc) >= nNodes || int(fc) >= nNodes {
			return false, false
		}
		if sc == fc {
			return true, true
		}
		sn, fn := &f.nodes[sc], &f.nodes[fc]
		if sn.dead || fn.dead {
			return false, false
		}
		if fn.op == irI32Eqz && fn.arg0 == sc {
			return true, false
		}
		if sn.op == irI32Eqz && sn.arg0 == fc {
			return true, false
		}
		// Unwrap trivial x != 0 / x == 0 against bare value.
		if sn.op == irI32Ne && ((sn.arg0 == fc && sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 && f.nodes[sn.arg1].imm64 == 0) ||
			(sn.arg1 == fc && sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irConstI32 && f.nodes[sn.arg0].imm64 == 0)) {
			return true, true
		}
		if sn.op == irI32Eq && ((sn.arg0 == fc && sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 && f.nodes[sn.arg1].imm64 == 0) ||
			(sn.arg1 == fc && sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irConstI32 && f.nodes[sn.arg0].imm64 == 0)) {
			return true, false
		}
		if fn.op == irI32Ne && ((fn.arg0 == sc && fn.arg1 != railIRNoVal && f.nodes[fn.arg1].op == irConstI32 && f.nodes[fn.arg1].imm64 == 0) ||
			(fn.arg1 == sc && fn.arg0 != railIRNoVal && f.nodes[fn.arg0].op == irConstI32 && f.nodes[fn.arg0].imm64 == 0)) {
			return true, true
		}
		if fn.op == irI32Eq && ((fn.arg0 == sc && fn.arg1 != railIRNoVal && f.nodes[fn.arg1].op == irConstI32 && f.nodes[fn.arg1].imm64 == 0) ||
			(fn.arg1 == sc && fn.arg0 != railIRNoVal && f.nodes[fn.arg0].op == irConstI32 && f.nodes[fn.arg0].imm64 == 0)) {
			return true, false
		}
		if isIntCmpOp(sn.op) && isIntCmpOp(fn.op) {
			if sameVal(sn.arg0, fn.arg0) && sameVal(sn.arg1, fn.arg1) {
				if sn.op == fn.op {
					return true, true
				}
				if sn.op == invertIntCmpOp(fn.op) {
					return true, false
				}
			}
			if sameVal(sn.arg0, fn.arg1) && sameVal(sn.arg1, fn.arg0) {
				sw := swapIntCmpOp(fn.op)
				if sn.op == sw {
					return true, true
				}
				if sn.op == invertIntCmpOp(sw) {
					return true, false
				}
			}
		}
		return false, false
	}

	// Narrow single-use boolean compares combined via irI32And(cmp(select(c, t, f), y), c):
	// when both operands of irI32And are 0/1 booleans, the AND is 0 whenever c==0,
	// so inside the single-use compare we can specialize select(c, t, f) -> t (or f).
	hasAndSelCand := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI32And || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
				continue
			}
			a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
			if a.op.isCompare() && b.op.isCompare() {
				if (isIntCmpOp(a.op) && ((a.arg0 != railIRNoVal && f.nodes[a.arg0].op == irSelect) || (a.arg1 != railIRNoVal && f.nodes[a.arg1].op == irSelect))) ||
					(isIntCmpOp(b.op) && ((b.arg0 != railIRNoVal && f.nodes[b.arg0].op == irSelect) || (b.arg1 != railIRNoVal && f.nodes[b.arg1].op == irSelect))) {
					hasAndSelCand = true
					break
				}
			}
		}
		if hasAndSelCand {
			break
		}
	}
	if hasAndSelCand {
		mark := f.tmpArena.Mark()
		uses := irArenaMake[uint16](f.tmpArena, nNodes)
		addU := func(v uint16) {
			if v != railIRNoVal && int(v) < nNodes && uses[v] < 2 {
				uses[v]++
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			addU(b.termCond)
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					addU(f.phiInputs[p.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						addU(f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						addU(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill:
					addU(nd.arg0)
					addU(nd.arg1)
					addU(nd.arg2)
				case irLoad, irStore:
					addU(nd.arg0)
					if nd.op == irStore {
						addU(nd.arg1)
					}
					if nd.sub&irMemConstBaseFlag != 0 {
						addU(nd.arg2)
					}
				case irPhi, irParam, irNop, irHostConstBase, irGlobalGet, irMemSize:
				default:
					addU(nd.arg0)
					addU(nd.arg1)
				}
			}
		}
		tryNarrowAndCmp := func(cmpID, guardID uint16) {
			if uses[cmpID] != 1 {
				return
			}
			cn := &f.nodes[cmpID]
			if cn.dead || !isIntCmpOp(cn.op) {
				return
			}
			for side := 0; side < 2; side++ {
				opv := cn.arg0
				if side == 1 {
					opv = cn.arg1
				}
				if opv == railIRNoVal || int(opv) >= nNodes {
					continue
				}
				sn := &f.nodes[opv]
				if sn.dead || sn.op != irSelect || sn.arg2 == railIRNoVal {
					continue
				}
				if ok, samePol := matchCondPolarity(sn.arg2, guardID); ok {
					repl := sn.arg0
					if !samePol {
						repl = sn.arg1
					}
					if side == 0 {
						cn.arg0 = repl
					} else {
						cn.arg1 = repl
					}
					changed = true
				}
			}
		}
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op != irI32And || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
					continue
				}
				a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
				if a.op.isCompare() && b.op.isCompare() {
					tryNarrowAndCmp(nd.arg0, nd.arg1)
					tryNarrowAndCmp(nd.arg1, nd.arg0)
				}
			}
		}
		f.tmpArena.Rewind(mark)
	}

	type branchFact struct {
		cond   uint16
		isTrue bool
	}
	collectFacts := func(cond uint16, isTrue bool, dst *[8]branchFact) int {
		n := 0
		var work [8]branchFact
		work[0] = branchFact{cond: cond, isTrue: isTrue}
		wHead, wTail := 0, 1
		for wHead < wTail && n < len(dst) {
			cur := work[wHead]
			wHead++
			if cur.cond == railIRNoVal || int(cur.cond) >= nNodes || f.nodes[cur.cond].dead {
				continue
			}
			dst[n] = cur
			n++
			cn := &f.nodes[cur.cond]
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
				if wTail < len(work) {
					work[wTail] = branchFact{cond: cn.arg0, isTrue: !cur.isTrue}
					wTail++
				}
			} else if cur.isTrue && cn.op == irI32And {
				if cn.arg0 != railIRNoVal && wTail < len(work) {
					work[wTail] = branchFact{cond: cn.arg0, isTrue: true}
					wTail++
				}
				if cn.arg1 != railIRNoVal && wTail < len(work) {
					work[wTail] = branchFact{cond: cn.arg1, isTrue: true}
					wTail++
				}
			} else if !cur.isTrue && cn.op == irI32Or {
				if cn.arg0 != railIRNoVal && wTail < len(work) {
					work[wTail] = branchFact{cond: cn.arg0, isTrue: false}
					wTail++
				}
				if cn.arg1 != railIRNoVal && wTail < len(work) {
					work[wTail] = branchFact{cond: cn.arg1, isTrue: false}
					wTail++
				}
			}
		}
		return n
	}
	resolveSelect := func(v uint16, facts *[8]branchFact, nFacts int) (uint16, bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return v, false
		}
		sn := &f.nodes[v]
		if sn.dead || sn.op != irSelect || sn.arg2 == railIRNoVal || int(sn.arg2) >= nNodes {
			return v, false
		}
		for i := 0; i < nFacts; i++ {
			if ok, samePol := matchCondPolarity(sn.arg2, facts[i].cond); ok {
				takeT := facts[i].isTrue
				if !samePol {
					takeT = !takeT
				}
				if takeT {
					return sn.arg0, true
				}
				return sn.arg1, true
			}
		}
		return v, false
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal ||
			b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock || b.succ0 == b.succ1 {
			continue
		}
		cond := b.termCond
		if int(cond) >= nNodes || f.nodes[cond].dead {
			continue
		}
		for edge := 0; edge < 2; edge++ {
			succ := b.succ0
			isTrue := true
			if edge == 1 {
				succ = b.succ1
				isTrue = false
			}
			var facts [8]branchFact
			nFacts := collectFacts(cond, isTrue, &facts)
			if nFacts == 0 {
				continue
			}
			sb := &f.blocks[succ]
			for _, pnid := range sb.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred != bid {
						continue
					}
					if repl, ok := resolveSelect(inp.val, &facts, nFacts); ok {
						inp.val = repl
						changed = true
					}
				}
			}
			// If succ has bid as its sole predecessor, facts also hold throughout succ
			// and along succ's outgoing edges (e.g. unrolled iterations or chained checks).
			if succ != bid && len(sb.preds) == 1 && sb.preds[0] == bid {
				for _, nid := range sb.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect:
						for i := uint16(0); i < nd.arg1; i++ {
							if repl, ok := resolveSelect(f.extraArgs[nd.arg0+i], &facts, nFacts); ok {
								f.extraArgs[nd.arg0+i] = repl
								changed = true
							}
						}
						if nd.op == irCallIndirect {
							if repl, ok := resolveSelect(nd.arg2, &facts, nFacts); ok {
								nd.arg2 = repl
								changed = true
							}
						}
					case irSelect, irMemCopy, irMemFill:
						if repl, ok := resolveSelect(nd.arg0, &facts, nFacts); ok {
							nd.arg0 = repl
							changed = true
						}
						if repl, ok := resolveSelect(nd.arg1, &facts, nFacts); ok {
							nd.arg1 = repl
							changed = true
						}
						if repl, ok := resolveSelect(nd.arg2, &facts, nFacts); ok {
							nd.arg2 = repl
							changed = true
						}
					case irLoad, irStore:
						if repl, ok := resolveSelect(nd.arg0, &facts, nFacts); ok {
							nd.arg0 = repl
							changed = true
						}
						if nd.op == irStore {
							if repl, ok := resolveSelect(nd.arg1, &facts, nFacts); ok {
								nd.arg1 = repl
								changed = true
							}
						}
					case irPhi, irParam, irNop, irHostConstBase, irGlobalGet, irMemSize:
					default:
						if repl, ok := resolveSelect(nd.arg0, &facts, nFacts); ok {
							nd.arg0 = repl
							changed = true
						}
						if repl, ok := resolveSelect(nd.arg1, &facts, nFacts); ok {
							nd.arg1 = repl
							changed = true
						}
					}
				}
				if repl, ok := resolveSelect(sb.termCond, &facts, nFacts); ok {
					sb.termCond = repl
					changed = true
				}
				for outE := 0; outE < 2; outE++ {
					s2 := sb.succ0
					if outE == 1 {
						s2 = sb.succ1
					}
					if s2 == railIRNoBlock || (outE == 1 && s2 == sb.succ0) {
						continue
					}
					for _, pnid := range f.blocks[s2].phis {
						if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
							continue
						}
						p := &f.phis[f.nodes[pnid].arg0]
						for k := uint16(0); k < p.inCount; k++ {
							inp := &f.phiInputs[p.inStart+uint32(k)]
							if inp.pred != succ {
								continue
							}
							if repl, ok := resolveSelect(inp.val, &facts, nFacts); ok {
								inp.val = repl
								changed = true
							}
						}
					}
				}
			}
		}
	}
	return changed
}

// threadConstBranchEdges threads incoming edges P -> M directly to M.succ0/succ1
// when M has no side-effecting nodes, branches on its sole live Phi (used ONLY as
// M.termCond), and that Phi's incoming value from P is a constant i32 (and the
// target has no live Phis).
func (f *irFunc) threadConstBranchEdges(allowShortCircuit bool) bool {
	if len(f.blocks) < 3 {
		return false
	}
	// Cheap fast-exit: skip scanning all nodes if no candidate block exists.
	hasCand := false
	for _, mID := range f.rpo {
		m := &f.blocks[mID]
		if !m.isLoopHdr && m.term == irTermBranch && m.termCond != railIRNoVal &&
			m.succ0 != railIRNoBlock && m.succ1 != railIRNoBlock && m.succ0 != m.succ1 && len(m.phis) > 0 {
			cn := &f.nodes[m.termCond]
			if !cn.dead && cn.op == irI32Eqz && cn.block == mID && cn.arg0 != railIRNoVal && int(cn.arg0) < len(f.nodes) {
				cn = &f.nodes[cn.arg0]
			}
			if !cn.dead && cn.op == irPhi && cn.block == mID && cn.typ == mtI32 {
				hasCand = true
				break
			}
		}
	}
	if !hasCand {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nNodes := len(f.nodes)
	otherUses := irArenaMake[uint16](f.tmpArena, nNodes)
	addUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes {
			otherUses[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				addUse(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, n, extra := f.nodeArgs(nd)
			for i := 0; i < n; i++ {
				addUse(args[i])
			}
			for _, v := range extra {
				addUse(v)
			}
		}
		if b.termCond != railIRNoVal {
			addUse(b.termCond)
		}
	}

	changed := false
	for _, mID := range f.rpo {
		m := &f.blocks[mID]
		if m.isLoopHdr || m.term != irTermBranch || m.termCond == railIRNoVal ||
			m.succ0 == railIRNoBlock || m.succ1 == railIRNoBlock || m.succ0 == m.succ1 {
			continue
		}
		// Unwrap a single in-block irI32Eqz(phi) branch condition (common in Wasm short-circuit &&/||).
		phiID := m.termCond
		invertCond := false
		if int(phiID) < len(f.nodes) && f.nodes[phiID].op == irI32Eqz &&
			f.nodes[phiID].block == mID && otherUses[phiID] == 1 && f.nodes[phiID].arg0 != railIRNoVal {
			invertCond = true
			phiID = f.nodes[phiID].arg0
		}
		hasLiveNode := false
		for _, nid := range m.nodes {
			if invertCond && nid == m.termCond {
				continue
			}
			nd := &f.nodes[nid]
			if !nd.dead && !nd.op.isConst() && nd.op != irNop {
				hasLiveNode = true
				break
			}
		}
		if hasLiveNode {
			continue
		}
		condNd := &f.nodes[phiID]
		if condNd.dead || condNd.op != irPhi || condNd.block != mID || condNd.typ != mtI32 || otherUses[phiID] != 1 {
			continue
		}
		livePhis := 0
		for _, pnid := range m.phis {
			if !f.nodes[pnid].dead {
				livePhis++
			}
		}
		if livePhis != 1 {
			continue
		}
		p := &f.phis[condNd.arg0]
		if p.inCount < 2 {
			continue
		}
		for k := uint16(0); k < p.inCount; {
			inp := f.phiInputs[p.inStart+uint32(k)]
			predID := inp.pred
			if predID == railIRNoBlock || predID == mID || inp.val == railIRNoVal || int(inp.val) >= len(f.nodes) {
				k++
				continue
			}
			pb := &f.blocks[predID]
			vn := &f.nodes[inp.val]
			knownVal := false
			isTrue := false
			if vn.op == irConstI32 {
				knownVal = true
				isTrue = vn.imm64 != 0
			} else if allowShortCircuit && pb.term == irTermBranch && pb.termCond != railIRNoVal && pb.succ0 != pb.succ1 {
				// Short-circuit `&&` / `||`: pred branches on inp.val (or eqz(inp.val))
				// directly to mID, so inp.val's truthiness is known along that edge.
				if pb.termCond == inp.val {
					if pb.succ0 == mID {
						knownVal, isTrue = true, true
					} else if pb.succ1 == mID {
						knownVal, isTrue = true, false
					}
				} else if int(pb.termCond) < len(f.nodes) && f.nodes[pb.termCond].op == irI32Eqz && f.nodes[pb.termCond].arg0 == inp.val {
					if pb.succ0 == mID {
						knownVal, isTrue = true, false
					} else if pb.succ1 == mID {
						knownVal, isTrue = true, true
					}
				}
			}
			if !knownVal {
				k++
				continue
			}
			if invertCond {
				isTrue = !isTrue
			}
			tgtID := m.succ1
			if isTrue {
				tgtID = m.succ0
			}
			if tgtID == mID || tgtID == predID {
				k++
				continue
			}
			// Check whether target can accept the threaded edge from predID.
			// If target has live Phis, require !tgt.isLoopHdr and that every live Phi
			// has an incoming value from mID not defined in mID (so it dominates predID).
			tgt := &f.blocks[tgtID]
			tgtHasPhi := false
			tgtPhiOK := true
			for _, pnid := range tgt.phis {
				if f.nodes[pnid].dead {
					continue
				}
				tgtHasPhi = true
				if tgt.isLoopHdr {
					tgtPhiOK = false
					break
				}
				tp := &f.phis[f.nodes[pnid].arg0]
				found := false
				for ti := uint16(0); ti < tp.inCount; ti++ {
					tinp := f.phiInputs[tp.inStart+uint32(ti)]
					if tinp.pred == mID {
						if tinp.val == railIRNoVal || int(tinp.val) >= len(f.nodes) ||
							f.nodes[tinp.val].block == mID || tinp.val == m.termCond || tinp.val == phiID {
							tgtPhiOK = false
						}
						found = true
						break
					}
				}
				if !found || !tgtPhiOK {
					tgtPhiOK = false
					break
				}
			}
			if tgtHasPhi && !tgtPhiOK {
				k++
				continue
			}
			if pb.term != irTermJump && pb.term != irTermBranch {
				k++
				continue
			}
			if pb.succ0 == tgtID || pb.succ1 == tgtID {
				k++
				continue
			}
			if pb.term == irTermBranch && pb.succ0 == mID && pb.succ1 == mID {
				k++
				continue
			}
			alreadyPred := false
			for _, pr := range tgt.preds {
				if pr == predID {
					alreadyPred = true
					break
				}
			}
			if alreadyPred {
				k++
				continue
			}
			if pb.succ0 == mID {
				pb.succ0 = tgtID
			} else if pb.succ1 == mID {
				pb.succ1 = tgtID
			} else {
				k++
				continue
			}
			tgt.preds = append(tgt.preds, predID)
			if tgtHasPhi {
				for _, pnid := range tgt.phis {
					if f.nodes[pnid].dead {
						continue
					}
					phiIdx := f.nodes[pnid].arg0
					tp := &f.phis[phiIdx]
					for ti := uint16(0); ti < tp.inCount; ti++ {
						tinp := f.phiInputs[tp.inStart+uint32(ti)]
						if tinp.pred == mID {
							f.appendPhiInputAlloc(phiIdx, predID, tinp.val)
							break
						}
					}
				}
			}
			for pi, pr := range m.preds {
				if pr == predID {
					m.preds = append(m.preds[:pi], m.preds[pi+1:]...)
					break
				}
			}
			last := p.inCount - 1
			if k < last {
				f.phiInputs[p.inStart+uint32(k)] = f.phiInputs[p.inStart+uint32(last)]
			}
			p.inCount--
			changed = true
		}
		if p.inCount == 1 {
			soleVal := f.phiInputs[p.inStart].val
			condNd.op = irCopy
			condNd.arg0 = soleVal
			condNd.arg1 = railIRNoVal
			condNd.arg2 = railIRNoVal
			p.inCount = 0
			m.phis = m.phis[:0]
			m.nodes = append([]uint16{phiID}, m.nodes...)
		} else if p.inCount == 0 {
			condNd.dead = true
			if invertCond {
				f.nodes[m.termCond].dead = true
			}
			m.phis = m.phis[:0]
			m.term = irTermNone
			m.succ0, m.succ1 = railIRNoBlock, railIRNoBlock
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// mergeSinglePredBlocks merges trivial `A -> jump B` chains where B is not a
// loop header, has A as its sole predecessor, and has no live Phis.
func (f *irFunc) mergeSinglePredBlocks() bool {
	if len(f.blocks) < 2 || len(f.rpo) < 2 {
		return false
	}
	hasLivePhi := func(b *irBlock) bool {
		for _, pnid := range b.phis {
			if !f.nodes[pnid].dead {
				return true
			}
		}
		return false
	}
	succHasPred := func(s, pred uint16) bool {
		if s == railIRNoBlock {
			return false
		}
		for _, p := range f.blocks[s].preds {
			if p == pred {
				return true
			}
		}
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	deadBlk := irArenaMake[bool](f.tmpArena, len(f.blocks))
	var mergedInto []uint16
	changed := false
	for _, aID := range f.rpo {
		if deadBlk[aID] {
			continue
		}
		for {
			a := &f.blocks[aID]
			if a.term != irTermJump || a.succ0 == railIRNoBlock || a.succ0 == aID {
				break
			}
			bID := a.succ0
			if bID == 0 || deadBlk[bID] {
				break
			}
			b := &f.blocks[bID]
			if b.isLoopHdr || b.loopDepth != a.loopDepth || len(b.preds) != 1 || b.preds[0] != aID || hasLivePhi(b) {
				break
			}
			dup := false
			switch b.term {
			case irTermJump:
				dup = succHasPred(b.succ0, aID)
			case irTermBranch:
				dup = succHasPred(b.succ0, aID) || succHasPred(b.succ1, aID)
			case irTermBrTable:
				dup = succHasPred(b.succ0, aID)
				for k := uint32(0); k < b.tableCount && !dup; k++ {
					if succHasPred(f.tableTargets[b.tableStart+k], aID) {
						dup = true
					}
				}
			}
			if dup {
				break
			}
			for _, nid := range b.nodes {
				if !f.nodes[nid].dead {
					f.nodes[nid].block = aID
					a.nodes = append(a.nodes, nid)
				}
			}
			b.nodes = b.nodes[:0]
			a.term = b.term
			a.termCond = b.termCond
			for a.termCond != railIRNoVal && int(a.termCond) < len(f.nodes) && f.nodes[a.termCond].op == irCopy && f.nodes[a.termCond].arg0 != railIRNoVal {
				a.termCond = f.nodes[a.termCond].arg0
			}
			a.succ0 = b.succ0
			a.succ1 = b.succ1
			a.tableStart = b.tableStart
			a.tableCount = b.tableCount
			retarget := func(s uint16) {
				if s == railIRNoBlock {
					return
				}
				sb := &f.blocks[s]
				for i, p := range sb.preds {
					if p == bID {
						sb.preds[i] = aID
					}
				}
				for _, pnid := range sb.phis {
					if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						if f.phiInputs[p.inStart+uint32(k)].pred == bID {
							f.phiInputs[p.inStart+uint32(k)].pred = aID
						}
					}
				}
			}
			switch a.term {
			case irTermJump:
				retarget(a.succ0)
			case irTermBranch:
				retarget(a.succ0)
				if a.succ1 != a.succ0 {
					retarget(a.succ1)
				}
			case irTermBrTable:
				retarget(a.succ0)
				seen := make(map[uint16]bool, a.tableCount+1)
				seen[a.succ0] = true
				for k := uint32(0); k < a.tableCount; k++ {
					t := f.tableTargets[a.tableStart+k]
					if !seen[t] {
						seen[t] = true
						retarget(t)
					}
				}
			}
			if f.hasAnyLoop {
				if mergedInto == nil {
					mergedInto = irArenaMake[uint16](f.tmpArena, len(f.blocks))
					for i := range mergedInto {
						mergedInto[i] = railIRNoBlock
					}
				}
				mergedInto[bID] = aID
			}
			b.term = irTermNone
			b.succ0, b.succ1 = railIRNoBlock, railIRNoBlock
			b.preds = b.preds[:0]
			deadBlk[bID] = true
			changed = true
		}
	}
	if mergedInto != nil {
		for bi := range f.blocks {
			le := f.blocks[bi].loopEndBlk
			if le != railIRNoBlock && int(le) < len(mergedInto) && mergedInto[le] != railIRNoBlock {
				for int(le) < len(mergedInto) && mergedInto[le] != railIRNoBlock {
					le = mergedInto[le]
				}
				f.blocks[bi].loopEndBlk = le
			}
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// foldSafeLoadOffsets folds `load(i32.add(base, K), O)` into `load(base, K+O)`
// within a side-effect-free segment of a block whenever the same segment also
// executes `load(base, M)` with `M >= K+O` (x86-64 disp32 up to 0x7FFF_FFFF).
func (f *irFunc) foldSafeLoadOffsets() {
	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}
	var maxOff map[uint16]uint64
	isBarrier := func(op irOp) bool {
		switch op {
		case irStore, irCall, irCallIndirect, irGlobalSet, irMemCopy, irMemFill, irMemGrow, irUnreachable,
			irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI64DivS, irI64DivU, irI64RemS, irI64RemU,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
			return true
		}
		return false
	}
	for _, bid := range f.rpo {
		nodes := f.blocks[bid].nodes
		segStart := 0
		for segStart < len(nodes) {
			segEnd := segStart
			nLoads := 0
			for segEnd < len(nodes) {
				nd := &f.nodes[nodes[segEnd]]
				if !nd.dead {
					if isBarrier(nd.op) {
						break
					}
					if nd.op == irLoad {
						nLoads++
					}
				}
				segEnd++
			}
			if nLoads >= 2 {
				if maxOff == nil {
					maxOff = make(map[uint16]uint64, 8)
				} else {
					clear(maxOff)
				}
				for i := segStart; i < segEnd; i++ {
					nd := &f.nodes[nodes[i]]
					if nd.dead || nd.op != irLoad || (nd.sub&irMemFlagMask) != 0 || nd.arg0 == railIRNoVal {
						continue
					}
					off := uint64(nd.imm32)
					if off > maxOff[nd.arg0] {
						maxOff[nd.arg0] = off
					}
				}
				for i := segStart; i < segEnd; i++ {
					nd := &f.nodes[nodes[i]]
					if nd.dead || nd.op != irLoad || (nd.sub&irMemFlagMask) != 0 || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
						continue
					}
					an := &f.nodes[nd.arg0]
					if an.dead || (an.op != irI32Add && an.op != irI32Sub) || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
						continue
					}
					var base uint16
					var k uint64
					if an.op == irI32Add {
						if f.nodes[an.arg1].op == irConstI32 && !f.nodes[an.arg0].op.isConst() {
							base, k = an.arg0, uint64(uint32(f.nodes[an.arg1].imm64))
						} else if f.nodes[an.arg0].op == irConstI32 && !f.nodes[an.arg1].op.isConst() {
							base, k = an.arg1, uint64(uint32(f.nodes[an.arg0].imm64))
						} else {
							continue
						}
					} else {
						if f.nodes[an.arg1].op == irConstI32 && !f.nodes[an.arg0].op.isConst() {
							c := int32(f.nodes[an.arg1].imm64)
							if c >= 0 || c == -0x80000000 {
								continue
							}
							base, k = an.arg0, uint64(uint32(-c))
						} else {
							continue
						}
					}
					if k == 0 {
						continue
					}
					comb := k + uint64(nd.imm32)
					if comb > 0x7FFF_FFFF {
						continue
					}
					if maxM, ok := maxOff[base]; ok && comb <= maxM {
						nd.arg0 = base
						nd.imm32 = uint32(comb)
					}
				}
			}
			segStart = segEnd + 1
		}
	}
}

// sinkColdExitPureNodes sinks pure arithmetic used only in a dedicated cold loop
// exit block out of hot loops, reducing loop body instructions and register pressure.
func (f *irFunc) sinkColdExitPureNodes() bool {
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return false
	}
	isSinkablePure := func(nd *irNode) bool {
		if !nd.op.isPure() || nd.op.isConst() || nd.op.isCompare() {
			return false
		}
		switch nd.op {
		case irParam, irPhi, irNop, irCopy, irSelect, irHostBase, irHostConstBase:
			return false
		}
		return true
	}
	nonConstArgs := func(nd *irNode) int {
		cnt := 0
		args, n, extra := f.nodeArgs(nd)
		for i := 0; i < n; i++ {
			v := args[i]
			if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].op.isConst() {
				cnt++
			}
		}
		for _, v := range extra {
			if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].op.isConst() {
				cnt++
			}
		}
		return cnt
	}
	isColdReturnExit := func(eb *irBlock) bool {
		if eb.term == irTermReturn {
			return true
		}
		return eb.term == irTermJump && eb.succ0 != railIRNoBlock && f.blocks[eb.succ0].term == irTermReturn
	}
	isColdLoopExit := func(eb *irBlock) bool {
		return eb.loopDepth == 0 || isColdReturnExit(eb)
	}
	hasColdExit := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || b.term != irTermBranch {
			continue
		}
		if (b.succ0 != railIRNoBlock && b.succ0 != bid && len(f.blocks[b.succ0].preds) == 1 && f.blocks[b.succ0].preds[0] == bid && isColdLoopExit(&f.blocks[b.succ0])) ||
			(b.succ1 != railIRNoBlock && b.succ1 != bid && len(f.blocks[b.succ1].preds) == 1 && f.blocks[b.succ1].preds[0] == bid && isColdLoopExit(&f.blocks[b.succ1])) {
			hasColdExit = true
			break
		}
	}
	if !hasColdExit {
		return false
	}
	changed := false
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	const multiUse uint16 = 0xFFFE
	useBlk := irArenaMake[uint16](f.tmpArena, nNodes)
	for round := 0; round < 4; round++ {
		for i := range useBlk {
			useBlk[i] = railIRNoBlock
		}
		markUse := func(v, blk uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			if useBlk[v] == railIRNoBlock {
				useBlk[v] = blk
			} else if useBlk[v] != blk {
				useBlk[v] = multiUse
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				markUse(b.termCond, bid)
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					markUse(f.phiInputs[p.inStart+uint32(k)].val, multiUse)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				args, n, extra := f.nodeArgs(nd)
				for i := 0; i < n; i++ {
					markUse(args[i], bid)
				}
				for _, v := range extra {
					markUse(v, bid)
				}
			}
		}

		roundChanged := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.loopDepth == 0 || b.term != irTermBranch {
				continue
			}
			checkExit := func(s uint16) bool {
				return s != railIRNoBlock && s != bid && len(f.blocks[s].preds) == 1 && f.blocks[s].preds[0] == bid && isColdLoopExit(&f.blocks[s])
			}
			e0OK := checkExit(b.succ0)
			e1OK := checkExit(b.succ1)
			if !e0OK && !e1OK {
				continue
			}
			w := len(b.nodes)
			var keep []uint16
			for i := len(b.nodes) - 1; i >= 0; i-- {
				nid := b.nodes[i]
				nd := &f.nodes[nid]
				if !nd.dead && isSinkablePure(nd) {
					ub := useBlk[nid]
					if (e0OK && ub == b.succ0) || (e1OK && ub == b.succ1) {
						eb := &f.blocks[ub]
						if !isColdReturnExit(eb) && nonConstArgs(nd) > 1 {
							keep = append(keep, nid)
							continue
						}
						eb.nodes = append(eb.nodes, 0)
						copy(eb.nodes[1:], eb.nodes[:len(eb.nodes)-1])
						eb.nodes[0] = nid
						nd.block = ub
						roundChanged = true
						changed = true
						continue
					}
				}
				keep = append(keep, nid)
			}
			if len(keep) != w {
				for l, r := 0, len(keep)-1; l < r; l, r = l+1, r-1 {
					keep[l], keep[r] = keep[r], keep[l]
				}
				b.nodes = keep
			}
		}
		if !roundChanged {
			break
		}
	}
	return changed
}

// scheduleTermCondEarly hoists pure dependency cones of loop branch conditions
// ahead of independent pure tail operations to hide branch latency.
func (f *irFunc) scheduleTermCondEarly() {
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return
	}
	isPureSchedOp := func(op irOp) bool {
		switch op {
		case irLoad, irStore, irCall, irCallIndirect, irGlobalGet, irGlobalSet,
			irMemCopy, irMemFill, irMemGrow, irMemSize, irUnreachable,
			irSpillGap, irReloadGap, irParam, irPhi, irHostBase, irHostConstBase,
			irI32DivS, irI32DivU, irI32RemS, irI32RemU,
			irI64DivS, irI64DivU, irI64RemS, irI64RemU,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
			return false
		}
		return true
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	inCone := irArenaMake[uint32](f.tmpArena, nNodes)
	var epoch uint32
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || b.term != irTermBranch || b.termCond == railIRNoVal || len(b.nodes) < 12 {
			continue
		}
		tc := b.termCond
		if int(tc) >= nNodes || f.nodes[tc].dead || f.nodes[tc].block != bid {
			continue
		}
		epoch++
		var markCone func(v uint16)
		markCone = func(v uint16) {
			if v == railIRNoVal || int(v) >= nNodes || inCone[v] == epoch {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.block != bid || nd.op == irPhi || nd.op == irParam {
				return
			}
			inCone[v] = epoch
			args, n, extra := f.nodeArgs(nd)
			if extra == nil {
				for i := 0; i < n; i++ {
					markCone(args[i])
				}
			}
		}
		markCone(tc)
		lastImpure := -1
		for i, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !isPureSchedOp(nd.op) {
				lastImpure = i
			}
		}
		tailStart := lastImpure + 1
		if len(b.nodes)-tailStart < 6 {
			continue
		}
		holdLast := f.nodes[tc].op.isCompare()
		if holdLast {
			// Only hold the compare last when no other node in this block
			// consumes it; otherwise a use would precede its definition.
			for _, nid := range b.nodes {
				if nid == tc {
					continue
				}
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.arg0 == tc || nd.arg1 == tc || nd.arg2 == tc {
					holdLast = false
					break
				}
			}
		}
		nCone, nOther := 0, 0
		for i := tailStart; i < len(b.nodes); i++ {
			nid := b.nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] == epoch {
				nCone++
			} else if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				nOther++
			}
		}
		if nCone == 0 || nOther < 4 {
			continue
		}
		reordMark := f.tmpArena.Mark()
		reordered := irArenaCap[uint16](f.tmpArena, len(b.nodes)-tailStart)
		for i := tailStart; i < len(b.nodes); i++ {
			nid := b.nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] == epoch {
				reordered = append(reordered, nid)
			}
		}
		for i := tailStart; i < len(b.nodes); i++ {
			nid := b.nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] != epoch {
				reordered = append(reordered, nid)
			}
		}
		if holdLast {
			for i := tailStart; i < len(b.nodes); i++ {
				if b.nodes[i] == tc {
					reordered = append(reordered, tc)
					break
				}
			}
		}
		copy(b.nodes[tailStart:], reordered)
		f.tmpArena.Rewind(reordMark)
	}
}

// forwardLocalGlobals forwards intra-block irGlobalGet nodes that follow an
// irGlobalSet or earlier irGlobalGet of the same global with no intervening
// write to that global (using exact calleeClobbers.writtenGlobals across direct
// calls), and propagates function-invariant entry globals.
func (f *irFunc) forwardLocalGlobals(calleeClobbers []irCalleeClobber) {
	var funcWritten uint64
	funcWritesHigh := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irGlobalSet:
				if nd.imm32 < 64 {
					funcWritten |= 1 << nd.imm32
				} else {
					funcWritesHigh = true
				}
			case irCall:
				tgt := int(nd.imm32)
				if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].globalsValid {
					funcWritten |= calleeClobbers[tgt].writtenGlobals
					if calleeClobbers[tgt].writesHighGlobal {
						funcWritesHigh = true
					}
				} else {
					funcWritten = ^uint64(0)
					funcWritesHigh = true
				}
			case irCallIndirect:
				funcWritten = ^uint64(0)
				funcWritesHigh = true
			}
		}
	}
	isFuncInvariantGlobal := func(g uint32) bool {
		if g < 64 {
			return (funcWritten & (1 << g)) == 0
		}
		return !funcWritesHigh
	}
	var remap map[uint16]uint16
	var known map[uint32]uint16
	var entryImm map[uint32]uint16
	entryMutCount := 0
	entryBid := uint16(railIRNoBlock)
	if len(f.rpo) > 0 {
		entryBid = f.rpo[0]
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(known) > 0 {
			clear(known)
		}
		for g, v := range entryImm {
			if known == nil {
				known = make(map[uint32]uint16, len(entryImm)+4)
			}
			known[g] = v
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall:
				tgt := int(nd.imm32)
				hasSummary := tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].globalsValid
				var cwg uint64
				var cwh bool
				if hasSummary {
					cwg = calleeClobbers[tgt].writtenGlobals
					cwh = calleeClobbers[tgt].writesHighGlobal
				}
				for g, v := range known {
					if int(v) < len(f.nodes) && f.nodes[v].op == irGlobalGet && f.nodes[v].sub == 1 {
						continue
					}
					if hasSummary {
						if (g < 64 && (cwg&(1<<g)) == 0) || (g >= 64 && !cwh) {
							continue
						}
					}
					delete(known, g)
				}
			case irCallIndirect:
				for g, v := range known {
					if int(v) >= len(f.nodes) || f.nodes[v].op != irGlobalGet || f.nodes[v].sub != 1 {
						delete(known, g)
					}
				}
			case irGlobalSet:
				if known == nil {
					known = make(map[uint32]uint16, 8)
				}
				known[nd.imm32] = nd.arg0
			case irGlobalGet:
				if v, ok := known[nd.imm32]; ok && v != railIRNoVal && int(v) < len(f.nodes) && !f.nodes[v].dead && f.nodes[v].typ == nd.typ {
					if remap == nil {
						remap = make(map[uint16]uint16, 8)
					}
					remap[nid] = v
					nd.dead = true
				} else {
					if known == nil {
						known = make(map[uint32]uint16, 8)
					}
					known[nd.imm32] = nid
					if bid == entryBid && (nd.sub == 1 || (entryMutCount < 6 && isFuncInvariantGlobal(nd.imm32))) {
						if entryImm == nil {
							entryImm = make(map[uint32]uint16, 8)
						}
						if _, exists := entryImm[nd.imm32]; !exists {
							entryImm[nd.imm32] = nid
							if nd.sub != 1 {
								entryMutCount++
							}
						}
					}
				}
			}
		}
	}
	if len(remap) == 0 {
		return
	}
	sub := func(v uint16) uint16 {
		for {
			nv, ok := remap[v]
			if !ok {
				return v
			}
			v = nv
		}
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
			f.remapNodeArgs(nd, sub)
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
}

// peepholeDeMorgan applies De Morgan's laws and bitwise-NOT identities (i32 & i64):
//   - ~(~x)       -> x
//   - (~a) ^ (~b) -> a ^ b
//   - (~a) & (~b) -> ~(a | b)
//   - (~a) | (~b) -> ~(a & b)
func (f *irFunc) peepholeDeMorgan() {
	nNodes := len(f.nodes)
	if nNodes < 4 || nNodes >= railIRMaxNodes-8 {
		return
	}
	isAllOnesConst := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		cn := &f.nodes[v]
		if is64 {
			return cn.op == irConstI64 && cn.imm64 == ^uint64(0)
		}
		return cn.op == irConstI32 && uint32(cn.imm64) == 0xFFFFFFFF
	}
	hasNot := false
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		if nd.op == irI64Xor && (isAllOnesConst(nd.arg1, true) || isAllOnesConst(nd.arg0, true)) {
			hasNot = true
			break
		}
		if nd.op == irI32Xor && (isAllOnesConst(nd.arg1, false) || isAllOnesConst(nd.arg0, false)) {
			hasNot = true
			break
		}
	}
	if !hasNot {
		return
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	useCount := irArenaMake[uint16](f.tmpArena, nNodes)
	inc := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes {
			useCount[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		inc(b.termCond)
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inc(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, n, extra := f.nodeArgs(nd)
			for i := 0; i < n; i++ {
				inc(args[i])
			}
			for _, v := range extra {
				inc(v)
			}
		}
	}

	matchNotAny := func(v uint16, is64 bool, singleUseOnly bool) (src, negOne uint16, ok bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, 0, false
		}
		if singleUseOnly && useCount[v] != 1 {
			return 0, 0, false
		}
		xn := &f.nodes[v]
		if xn.dead {
			return 0, 0, false
		}
		wantXor := irI32Xor
		if is64 {
			wantXor = irI64Xor
		}
		if xn.op == wantXor {
			if isAllOnesConst(xn.arg1, is64) && !f.nodes[xn.arg0].op.isConst() {
				return xn.arg0, xn.arg1, true
			}
			if isAllOnesConst(xn.arg0, is64) && !f.nodes[xn.arg1].op.isConst() {
				return xn.arg1, xn.arg0, true
			}
		}
		return 0, 0, false
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for i := 0; i < len(b.nodes); i++ {
			nid := b.nodes[i]
			nd := &f.nodes[nid]
			if nd.dead || len(f.nodes) >= railIRMaxNodes-2 {
				continue
			}
			if nd.op == irI64Xor || nd.op == irI32Xor {
				is64 := nd.op == irI64Xor
				if isAllOnesConst(nd.arg1, is64) {
					if inner, _, ok := matchNotAny(nd.arg0, is64, false); ok {
						nd.op = irCopy
						nd.arg0 = inner
						nd.arg1 = railIRNoVal
						continue
					}
				} else if isAllOnesConst(nd.arg0, is64) {
					if inner, _, ok := matchNotAny(nd.arg1, is64, false); ok {
						nd.op = irCopy
						nd.arg0 = inner
						nd.arg1 = railIRNoVal
						continue
					}
				}
				if a, _, ok0 := matchNotAny(nd.arg0, is64, false); ok0 {
					if bVal, _, ok1 := matchNotAny(nd.arg1, is64, false); ok1 {
						nd.arg0 = a
						nd.arg1 = bVal
						continue
					}
				}
				continue
			}
			var is64 bool
			var innerOp, xorOp irOp
			var typ machineType
			switch nd.op {
			case irI64And:
				is64, innerOp, xorOp, typ = true, irI64Or, irI64Xor, mtI64
			case irI64Or:
				is64, innerOp, xorOp, typ = true, irI64And, irI64Xor, mtI64
			case irI32And:
				is64, innerOp, xorOp, typ = false, irI32Or, irI32Xor, mtI32
			case irI32Or:
				is64, innerOp, xorOp, typ = false, irI32And, irI32Xor, mtI32
			default:
				continue
			}
			a, neg1, ok0 := matchNotAny(nd.arg0, is64, true)
			if !ok0 {
				continue
			}
			bVal, _, ok1 := matchNotAny(nd.arg1, is64, true)
			if !ok1 {
				continue
			}
			innerID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:       innerOp,
				typ:      typ,
				arg0:     a,
				arg1:     bVal,
				block:    bid,
				physReg:  regNone,
				homeSlot: railIRNoSlot,
			})
			b.nodes = append(b.nodes, 0)
			copy(b.nodes[i+1:], b.nodes[i:])
			b.nodes[i] = innerID
			i++
			nd = &f.nodes[nid]
			nd.op = xorOp
			nd.arg0 = innerID
			nd.arg1 = neg1
		}
	}
}

// foldSafeScaledLoads folds `load(i32.add(base, i32.shl(idx, s)), 0)` into
// scaled host-base addressing `[hostBase(base) + idx*scale]` when a dominating
// load `load(base, M, W)` proves `[base .. base+M+W)` did not wrap 32-bit unsigned
// and `idx` (mtI32, zero-extended) has a statically proved upper bound
// `(maxIdx << shift) + size <= M + W`.
func (f *irFunc) foldSafeScaledLoads(memBelow4GiB bool) bool {
	if len(f.blocks) < 2 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	hasCand := false
	hasCallOrGrow := f.hasAnyCall
	var blkHasCall []bool
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemGrow {
				hasCallOrGrow = true
				if blkHasCall == nil {
					blkHasCall = make([]bool, len(f.blocks))
				}
				blkHasCall[bid] = true
			}
			if !hasCand && b.loopDepth > 0 && (nd.op == irLoad || nd.op == irStore) && (nd.sub&irMemFlagMask) == 0 && nd.imm32 == 0 &&
				nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irI32Add {
				an := &f.nodes[nd.arg0]
				if (an.arg0 != railIRNoVal && int(an.arg0) < len(f.nodes) && f.nodes[an.arg0].op == irI32Shl) ||
					(an.arg1 != railIRNoVal && int(an.arg1) < len(f.nodes) && f.nodes[an.arg1].op == irI32Shl) {
					hasCand = true
				}
			}
		}
	}
	if !hasCand {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nBlocks := len(f.blocks)
	nNodes := len(f.nodes)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	idom := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.rpo[0]] = 0
	intersect := func(a, b int) int {
		for a != b {
			for a > b {
				a = idom[f.rpo[a]]
			}
			for b > a {
				b = idom[f.rpo[b]]
			}
		}
		return a
	}
	for changed := true; changed; {
		changed = false
		for ri := 1; ri < len(f.rpo); ri++ {
			bid := f.rpo[ri]
			newIdom := -1
			for _, p := range f.blocks[bid].preds {
				pr := rpoIdx[p]
				if pr < 0 || idom[p] < 0 {
					continue
				}
				if newIdom < 0 {
					newIdom = pr
				} else {
					newIdom = intersect(pr, newIdom)
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}

	type hbKey struct{ blk, base uint16 }
	var hostBases map[hbKey]uint16
	type blkEndNode struct {
		base uint16
		next int32
		end  uint64
	}
	blkEndHead := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	for i := range blkEndHead {
		blkEndHead[i] = -1
	}
	blkEndPool := irArenaCap[blkEndNode](f.tmpArena, max(64, nNodes/4))
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.arg0 == railIRNoVal {
				continue
			}
			var base uint16
			if (nd.sub & irMemFlagMask) == 0 {
				base = nd.arg0
			} else if (nd.sub&irMemFlagMask) == irMemHostBaseFlag && f.nodes[nd.arg0].op == irHostBase && f.nodes[nd.arg0].arg0 != railIRNoVal {
				base = f.nodes[nd.arg0].arg0
				if hostBases == nil {
					hostBases = make(map[hbKey]uint16, 4)
				}
				hostBases[hbKey{blk: bid, base: base}] = nd.arg0
			} else {
				continue
			}
			end := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub&^irMemFlagMask))
			found := false
			for idx := blkEndHead[bid]; idx >= 0; idx = blkEndPool[idx].next {
				if blkEndPool[idx].base == base {
					if end > blkEndPool[idx].end {
						blkEndPool[idx].end = end
					}
					found = true
					break
				}
			}
			if !found {
				ni := int32(len(blkEndPool))
				blkEndPool = append(blkEndPool, blkEndNode{base: base, next: blkEndHead[bid], end: end})
				blkEndHead[bid] = ni
			}
		}
	}

	unwrapCopy := func(v uint16) uint16 {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irCopy && f.nodes[v].arg0 != railIRNoVal; hops++ {
			v = f.nodes[v].arg0
		}
		return v
	}

	edgeProvesNonZero := func(pred, succ, val uint16) bool {
		val = unwrapCopy(val)
		for hops := 0; hops < 3; hops++ {
			pb := &f.blocks[pred]
			if pb.term == irTermJump && pb.succ0 == succ && len(pb.preds) == 1 {
				succ = pred
				pred = pb.preds[0]
				continue
			}
			if pb.term != irTermBranch || pb.termCond == railIRNoVal || int(pb.termCond) >= nNodes {
				return false
			}
			if unwrapCopy(pb.termCond) == val && pb.succ0 == succ {
				return true
			}
			cn := &f.nodes[pb.termCond]
			if cn.dead {
				return false
			}
			switch cn.op {
			case irI32Eqz, irI64Eqz:
				return unwrapCopy(cn.arg0) == val && pb.succ1 == succ
			case irI32Ne, irI64Ne:
				if unwrapCopy(cn.arg0) == val && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op.isConst() && f.nodes[cn.arg1].imm64 == 0 {
					return pb.succ0 == succ
				}
				if unwrapCopy(cn.arg1) == val && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op.isConst() && f.nodes[cn.arg0].imm64 == 0 {
					return pb.succ0 == succ
				}
			case irI32Eq, irI64Eq:
				if unwrapCopy(cn.arg0) == val && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op.isConst() && f.nodes[cn.arg1].imm64 == 0 {
					return pb.succ1 == succ
				}
				if unwrapCopy(cn.arg1) == val && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op.isConst() && f.nodes[cn.arg0].imm64 == 0 {
					return pb.succ1 == succ
				}
			}
			return false
		}
		return false
	}

	isNonZeroAt := func(bid, val uint16) bool {
		if val == railIRNoVal || int(val) >= nNodes {
			return false
		}
		vn := &f.nodes[val]
		if vn.op == irPhi {
			pblk := vn.block
			if len(f.blocks[pblk].preds) == 0 {
				return false
			}
			p := &f.phis[vn.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == railIRNoBlock || rpoIdx[inp.pred] < 0 {
					continue
				}
				if !edgeProvesNonZero(inp.pred, pblk, inp.val) {
					return false
				}
			}
			return true
		}
		cur := bid
		for steps := 0; steps < 8; steps++ {
			if len(f.blocks[cur].preds) == 1 && edgeProvesNonZero(f.blocks[cur].preds[0], cur, val) {
				return true
			}
			if cur == f.rpo[0] || idom[cur] < 0 {
				break
			}
			cur = f.rpo[idom[cur]]
		}
		return false
	}

	var maxIdxBound func(bid, idx uint16, depth int) (uint64, bool)
	maxIdxBound = func(bid, idx uint16, depth int) (uint64, bool) {
		if depth <= 0 || idx == railIRNoVal || int(idx) >= nNodes {
			return 0, false
		}
		cur := unwrapCopy(idx)
		if f.nodes[cur].op == irI32WrapI64 && f.nodes[cur].arg0 != railIRNoVal {
			cur = unwrapCopy(f.nodes[cur].arg0)
		}
		nd := &f.nodes[cur]
		switch nd.op {
		case irConstI32, irConstI64:
			return uint64(uint32(nd.imm64)), true
		case irI64Ctz, irI64Clz:
			if isNonZeroAt(bid, nd.arg0) {
				return 63, true
			}
			return 64, true
		case irI32Ctz, irI32Clz:
			if isNonZeroAt(bid, nd.arg0) {
				return 31, true
			}
			return 32, true
		case irI64Popcnt:
			return 64, true
		case irI32Popcnt:
			return 32, true
		case irI32And:
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				return uint64(uint32(f.nodes[nd.arg1].imm64)), true
			}
			if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 {
				return uint64(uint32(f.nodes[nd.arg0].imm64)), true
			}
		case irI64And:
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
				return uint64(uint32(f.nodes[nd.arg1].imm64)), true
			}
			if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI64 {
				return uint64(uint32(f.nodes[nd.arg0].imm64)), true
			}
		case irI32ShrU:
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				s := uint32(f.nodes[nd.arg1].imm64) & 31
				if s >= 1 {
					return (uint64(1) << (32 - s)) - 1, true
				}
			}
		case irI64ShrU:
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
				s := uint32(f.nodes[nd.arg1].imm64) & 63
				if s >= 33 {
					return (uint64(1) << (64 - s)) - 1, true
				}
			}
		case irLoad:
			switch nd.sub &^ irMemFlagMask {
			case irMemI8U:
				return 0xFF, true
			case irMemI16U:
				return 0xFFFF, true
			}
		case irSelect:
			b0, ok0 := maxIdxBound(bid, nd.arg0, depth-1)
			b1, ok1 := maxIdxBound(bid, nd.arg1, depth-1)
			if ok0 && ok1 {
				if b1 > b0 {
					return b1, true
				}
				return b0, true
			}
		}
		return 0, false
	}

	getOrInsertHostBase := func(domBlk, base uint16) uint16 {
		k := hbKey{blk: domBlk, base: base}
		if hid, ok := hostBases[k]; ok {
			return hid
		}
		hid := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op:       irHostBase,
			typ:      mtI64,
			arg0:     base,
			block:    domBlk,
			physReg:  regNone,
			homeSlot: railIRNoSlot,
		})
		db := &f.blocks[domBlk]
		insIdx := 0
		if f.nodes[base].block == domBlk && f.nodes[base].op != irPhi && f.nodes[base].op != irParam {
			for i, nid := range db.nodes {
				if nid == base {
					insIdx = i + 1
					break
				}
			}
		}
		db.nodes = append(db.nodes, 0)
		copy(db.nodes[insIdx+1:], db.nodes[insIdx:])
		db.nodes[insIdx] = hid
		if hostBases == nil {
			hostBases = make(map[hbKey]uint16, 4)
		}
		hostBases[k] = hid
		return hid
	}

	var bfsSeen []uint32
	var bfsEpoch uint32
	var bfsQueue []uint16
	noCallBetween := func(domBlk, useBlk uint16) bool {
		if !hasCallOrGrow {
			return true
		}
		if blkHasCall != nil && (blkHasCall[domBlk] || blkHasCall[useBlk]) {
			return false
		}
		if bfsSeen == nil {
			bfsSeen = make([]uint32, nBlocks)
		}
		bfsEpoch++
		bfsSeen[useBlk] = bfsEpoch
		bfsQueue = append(bfsQueue[:0], useBlk)
		for head := 0; head < len(bfsQueue); head++ {
			v := bfsQueue[head]
			for _, p := range f.blocks[v].preds {
				if p == domBlk || rpoIdx[p] < 0 || bfsSeen[p] == bfsEpoch {
					continue
				}
				if blkHasCall != nil && blkHasCall[p] {
					return false
				}
				bfsSeen[p] = bfsEpoch
				bfsQueue = append(bfsQueue, p)
			}
		}
		return true
	}

	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || (blkHasCall != nil && blkHasCall[bid]) {
			continue
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) || (nd.sub&irMemFlagMask) != 0 || nd.imm32 != 0 || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
				continue
			}
			if len(f.nodes) >= railIRMaxNodes-8 {
				break
			}
			sz := irMemSizeBytes(nd.sub &^ irMemFlagMask)
			if sz == 0 {
				continue
			}
			an := &f.nodes[nd.arg0]
			if an.dead || an.op != irI32Add || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
				continue
			}
			// Match idx or (idx << s) where s in 0..3 (x86-64 SIB supports scale 1/2/4/8 for any load width)
			// and idx is mtI32 (guaranteed zero-extended to 64 bits in RailIR).
			matchShl := func(v uint16) (uint16, uint64, bool) {
				if v == railIRNoVal || int(v) >= nNodes {
					return 0, 0, false
				}
				sn := &f.nodes[v]
				if sn.dead {
					return 0, 0, false
				}
				if sn.op == irI32Shl && sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 {
					s := f.nodes[sn.arg1].imm64 & 31
					if s >= 1 && s <= 3 && sn.arg0 != railIRNoVal && !f.nodes[sn.arg0].op.isConst() && f.nodes[sn.arg0].typ == mtI32 {
						return sn.arg0, s, true
					}
				}
				if !sn.op.isConst() && sn.typ == mtI32 {
					return v, 0, true
				}
				return 0, 0, false
			}
			tryBaseIdx := func(base, idx uint16, shift uint64) (uint16, bool) {
				if f.nodes[base].op.isConst() {
					return railIRNoBlock, false
				}
				maxIdx, okBound := maxIdxBound(bid, idx, 3)
				if !okBound || maxIdx > 0x1FFFFFFF {
					return railIRNoBlock, false
				}
				maxByteOff := maxIdx << shift
				needEnd := maxByteOff + uint64(sz)
				cur := bid
				for steps := 0; steps < 16; steps++ {
					if cur == f.rpo[0] || idom[cur] < 0 {
						break
					}
					cur = f.rpo[idom[cur]]
					for ei := blkEndHead[cur]; ei >= 0; ei = blkEndPool[ei].next {
						if blkEndPool[ei].base == base {
							domEnd := blkEndPool[ei].end
							if domEnd >= needEnd && (maxByteOff < domEnd || memBelow4GiB) && noCallBetween(cur, bid) {
								return cur, true
							}
							break
						}
					}
				}
				return railIRNoBlock, false
			}
			var base, idx, domBlk uint16 = railIRNoVal, railIRNoVal, railIRNoBlock
			var shift uint64
			if iv, sh, ok := matchShl(an.arg1); ok {
				if db, okD := tryBaseIdx(an.arg0, iv, sh); okD {
					base, idx, shift, domBlk = an.arg0, iv, sh, db
				}
			}
			if domBlk == railIRNoBlock {
				if iv, sh, ok := matchShl(an.arg0); ok {
					if db, okD := tryBaseIdx(an.arg1, iv, sh); okD {
						base, idx, shift, domBlk = an.arg1, iv, sh, db
					}
				}
			}
			if domBlk == railIRNoBlock {
				continue
			}
			hbID := getOrInsertHostBase(domBlk, base)
			nd = &f.nodes[nid]
			nd.arg0 = idx
			nd.arg2 = hbID
			nd.sub |= irMemConstBaseFlag | (uint8(shift) << irMemScaleShift)
			changed = true
		}
	}
	return changed
}
