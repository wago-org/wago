// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "math/bits"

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
			case irSelect, irMemCopy, irMemFill, irV128Ternary:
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
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
	// Count all uses, including branch conditions. A Phi may also be the
	// condition of a different block's branch, so the candidate's own branch
	// must be its only use.
	nNodes := len(f.nodes)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	otherUses := irArenaMake[uint16](f.tmpArena, nNodes)
	addUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes && otherUses[v] < 2 {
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
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					addUse(f.extraArgs[nd.arg0+i])
				}
			case irSelect, irMemCopy, irMemFill, irV128Ternary:
				addUse(nd.arg0)
				addUse(nd.arg1)
				addUse(nd.arg2)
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
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
			default:
				addUse(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					addUse(nd.arg1)
				}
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
		// Require M to have no live non-const nodes (other than an unwrapped irI32Eqz termCond).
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
		// Require phiID to be M's sole live Phi and unused anywhere else.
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
		// Inspect each incoming edge P -> M.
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
// loop header, has A as its sole predecessor, and has no live Phis. Exposes
// straight-line fusion opportunities (such as CMP+CCMP branch fusion after
// constant-edge jump threading or if-conversion) and removes redundant jumps.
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
			if b.isLoopHdr || len(b.preds) != 1 || b.preds[0] != aID || hasLivePhi(b) {
				break
			}
			// Avoid creating duplicate predecessor edges on any successor of B.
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
// executes `load(base, M)` with `M >= K+O`. Because any 32-bit wrap of `base+K`
// implies `base+M >= 2^32` (guaranteeing an OOB trap in the same segment with
// zero observable side effects), folding is bit-exact and unlocks aligned LDP
// load-pairing across consecutive vector/scalar loads.
// foldSafeLoadOffsets folds safe constant address additions into load/store offsets.

func (f *irFunc) foldSafeLoadOffsets() {
	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}
	var maxOff map[uint16]uint64
	isBarrier := func(op irOp) bool {
		switch op {
		case irStore, irCall, irCallIndirect, irGlobalSet, irMemCopy, irMemFill, irMemGrow, irUnreachable:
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
					if nd.dead || nd.op != irLoad || (nd.sub&irMemConstBaseFlag) != 0 || nd.arg0 == railIRNoVal {
						continue
					}
					off := uint64(nd.imm32)
					if off > maxOff[nd.arg0] {
						maxOff[nd.arg0] = off
					}
				}
				for i := segStart; i < segEnd; i++ {
					nd := &f.nodes[nodes[i]]
					if nd.dead || nd.op != irLoad || (nd.sub&irMemConstBaseFlag) != 0 || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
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
						// i32.sub(base, -K) == i32.add(base, +K) (common in Binaryen LEB128 encoding).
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
					sz := uint64(irMemSizeBytes(nd.sub &^ irMemFlagMask))
					if sz == 0 {
						sz = 1
					}
					if comb > 4095*sz || (comb%sz != 0 && comb > 255) {
						continue
					}
					if maxM, ok := maxOff[base]; ok && comb <= maxM && comb <= 0xFFFFFFFF {
						nd.arg0 = base
						nd.imm32 = uint32(comb)
					}
				}
			}
			segStart = segEnd + 1
		}
	}
}

// foldSafeScaledLoads folds `load/store(i32.add(base, i32.shl(idx, log2(size))), 0)`
// into scaled host-base addressing `[hostBase(base), idx, UXTW #log2(size)]`
// when a dominating load `load(base, M, W)` proves `[base .. base+M+W)` did not
// wrap 32-bit unsigned and `idx` has a statically proved upper bound
// `(maxIdx << shift) + size <= M + W` (so `base + (idx << shift)` cannot wrap).
// Only runs in guardMode; when f.hasAnyCall or irMemGrow is present, requires
// every path from domBlk to the use block (including loop backedges) to be free
// of calls and memory.grow so X26 never moves while hostBase is live.
func (f *irFunc) foldSafeScaledLoads(memBelow4GiB bool) bool {
	if len(f.blocks) < 2 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	sMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(sMark)
	// Fast pre-check: record call/memgrow blocks and require at least one candidate load/store in a loop.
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
					blkHasCall = irArenaMake[bool](f.tmpArena, len(f.blocks))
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
	nBlocks := len(f.blocks)
	nNodes := len(f.nodes)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	// Compute immediate dominators (Cooper-Harvey-Kennedy).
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

	// For each block, collect max (off + width) of direct loads on each base ValueID
	// using a flat tmpArena-backed linked list per block (zero Go map allocations).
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

	// Check whether edge pred -> succ guarantees `val != 0` (walking back through
	// single-predecessor jump preheaders, e.g. created by loop rotation).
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

	// Check whether val is provably non-zero at block bid.
	isNonZeroAt := func(bid, val uint16) bool {
		if val == railIRNoVal || int(val) >= nNodes {
			return false
		}
		vn := &f.nodes[val]
		if vn.op == irPhi {
			pblk := vn.block
			// Only check when bid == pblk or pblk dominates bid (true for SSA defs).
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
		// Walk immediate dominators checking if a single-pred entry edge proved val != 0.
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

	// Compute provable upper bound on unsigned 32-bit index value at block bid.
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
		case irConstI32:
			return uint64(uint32(nd.imm64)), true
		case irConstI64:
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

	// Track materialized irHostBase(base) per (domBlk, base) so we reuse one per chunk.
	getOrInsertHostBase := func(domBlk, base uint16) uint16 {
		k := hbKey{blk: domBlk, base: base}
		if hid, ok := hostBases[k]; ok {
			return hid
		}
		// Insert irHostBase(base) right after base's def if in domBlk, else at start of domBlk.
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
			bfsSeen = irArenaMake[uint32](f.tmpArena, nBlocks)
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
			var shift uint64
			switch sz {
			case 1:
				shift = 0
			case 2:
				shift = 1
			case 4:
				shift = 2
			case 8:
				shift = 3
			default:
				continue
			}
			an := &f.nodes[nd.arg0]
			if an.dead || an.op != irI32Add || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
				continue
			}
			matchShl := func(v uint16) (uint16, bool) {
				if v == railIRNoVal || int(v) >= nNodes {
					return 0, false
				}
				sn := &f.nodes[v]
				if sn.dead {
					return 0, false
				}
				if shift == 0 {
					if sn.op.isConst() {
						return 0, false
					}
					return v, true
				}
				if sn.op == irI32Shl && sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 {
					if (f.nodes[sn.arg1].imm64&31) == shift && sn.arg0 != railIRNoVal && !f.nodes[sn.arg0].op.isConst() {
						return sn.arg0, true
					}
				}
				if sn.op == irI32WrapI64 && sn.arg0 != railIRNoVal && int(sn.arg0) < nNodes {
					sh64 := &f.nodes[sn.arg0]
					if !sh64.dead && sh64.op == irI64Shl && sh64.arg1 != railIRNoVal && f.nodes[sh64.arg1].op == irConstI64 {
						if (f.nodes[sh64.arg1].imm64&63) == shift && sh64.arg0 != railIRNoVal && !f.nodes[sh64.arg0].op.isConst() {
							return sh64.arg0, true
						}
					}
				}
				return 0, false
			}
			// For shift == 0 (byte load), try both (arg0=base, arg1=idx) and (arg1=base, arg0=idx).
			tryBaseIdx := func(base, idx uint16) (uint16, bool) {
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
			if iv, ok := matchShl(an.arg1); ok {
				if db, okD := tryBaseIdx(an.arg0, iv); okD {
					base, idx, domBlk = an.arg0, iv, db
				}
			}
			if domBlk == railIRNoBlock {
				if iv, ok := matchShl(an.arg0); ok {
					if db, okD := tryBaseIdx(an.arg1, iv); okD {
						base, idx, domBlk = an.arg1, iv, db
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
			if shift > 0 {
				nd.sub |= irMemConstBaseFlag | irMemScaledIdxFlag
			} else {
				nd.sub |= irMemConstBaseFlag
			}
			// Reuse hbID on domBlk's own direct loads on base that appear after hbID
			// and have an ARM64-encodable offset so domBlk avoids a duplicate address add.
			seenHB := false
			for _, dnid := range f.blocks[domBlk].nodes {
				if dnid == hbID {
					seenHB = true
					continue
				}
				if !seenHB {
					continue
				}
				dn := &f.nodes[dnid]
				if !dn.dead && dn.op == irLoad && (dn.sub&irMemFlagMask) == 0 && dn.arg0 == base && irArm64OffEncodable(dn.sub, dn.imm32) {
					dn.arg0 = hbID
					dn.sub |= irMemHostBaseFlag
				}
			}
			changed = true
		}
	}
	return changed
}

// sinkColdExitPureNodes sinks pure, non-trapping nodes inside a loop block whose
// ONLY uses lie inside a single dedicated loop-exit successor block E
// (len(E.preds) == 1 && (E.loopDepth < b.loopDepth || E returns)). Removing
// exit-only arithmetic from hot inner loops before unrolling cuts loop body
// instructions and register pressure.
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
		case irParam, irPhi, irNop, irCopy, irSelect, irHostBase, irHostConstBase, irConstV128, irGCV6RefFunc:
			return false
		}
		return true
	}
	// Only sink into non-return outer-loop blocks when the sunk node does not
	// increase live-out register pressure (at most 1 non-constant operand).
	nonConstArgs := func(nd *irNode) int {
		cnt := 0
		args, n, extra := f.nodeArgs(nd)
		if extra != nil {
			for _, v := range extra {
				if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].op.isConst() {
					cnt++
				}
			}
		} else {
			for i := 0; i < n; i++ {
				v := args[i]
				if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].op.isConst() {
					cnt++
				}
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
	isColdLoopExit := func(eb *irBlock, loopDepth uint8) bool {
		return eb.loopDepth == 0 || isColdReturnExit(eb)
	}
	// Fast pre-check: skip allocation/scan when no loop block has a dedicated cold exit.
	hasColdExit := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || b.term != irTermBranch {
			continue
		}
		if (b.succ0 != railIRNoBlock && b.succ0 != bid && len(f.blocks[b.succ0].preds) == 1 && f.blocks[b.succ0].preds[0] == bid && isColdLoopExit(&f.blocks[b.succ0], b.loopDepth)) ||
			(b.succ1 != railIRNoBlock && b.succ1 != bid && len(f.blocks[b.succ1].preds) == 1 && f.blocks[b.succ1].preds[0] == bid && isColdLoopExit(&f.blocks[b.succ1], b.loopDepth)) {
			hasColdExit = true
			break
		}
	}
	if !hasColdExit {
		return false
	}
	changed := false
	// Run up to 4 rounds (stopping immediately when converged) so chained exit-only ops sink together.
	const multiUse uint16 = 0xFFFE
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	useBlk := irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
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
				if extra != nil {
					for _, v := range extra {
						markUse(v, bid)
					}
				} else {
					for i := 0; i < n; i++ {
						markUse(args[i], bid)
					}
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
				return s != railIRNoBlock && s != bid && len(f.blocks[s].preds) == 1 && f.blocks[s].preds[0] == bid && isColdLoopExit(&f.blocks[s], b.loopDepth)
			}
			e0OK := checkExit(b.succ0)
			e1OK := checkExit(b.succ1)
			if !e0OK && !e1OK {
				continue
			}
			// Walk backwards so sunk nodes keep topological order when prepended to E.nodes.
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

type smallInnerLoop struct {
	hdrID, b1ID, latchID, e0ID, e1ID uint16
	hSuccIsB1, latchSucc0Back        bool
}

func (lp smallInnerLoop) contains(bid uint16) bool {
	return bid == lp.hdrID || (lp.b1ID != railIRNoBlock && bid == lp.b1ID)
}

type loopUnrollPhi struct {
	phiID   uint16
	backVal uint16
}

type loopExitPhiPlan struct {
	origVal  uint16
	exitBlk  uint16
	origPred uint16
	inputs   []irPhiInput
	newPhiID uint16
}

type loopExistPhiPatch struct {
	phiNID   uint16
	origVal  uint16
	origPred uint16
	isE1     bool
	inputs   []irPhiInput
}

func (f *irFunc) buildRPOIndex() ([]int, []uint16) {
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	rpoSnap := irArenaMakeNoZero[uint16](f.tmpArena, len(f.rpo))
	copy(rpoSnap, f.rpo)
	return rpoIdx, rpoSnap
}

// matchSmallInnerLoop matches a 1-block [H] or 2-block [H, B1] natural inner loop
// with a unique latch backedge and strictly forward entry predecessors.
func (f *irFunc) matchSmallInnerLoop(hdrID uint16, maxPhis int, rpoIdx []int) (smallInnerLoop, bool) {
	var lp smallInnerLoop
	if int(hdrID) >= len(f.blocks) {
		return lp, false
	}
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || hdr.termCond == railIRNoVal ||
		hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 ||
		len(hdr.phis) == 0 || len(hdr.phis) > maxPhis {
		return lp, false
	}
	lp = smallInnerLoop{
		hdrID: hdrID, b1ID: railIRNoBlock, latchID: railIRNoBlock,
		e0ID: railIRNoBlock, e1ID: railIRNoBlock,
	}
	if hdr.succ0 == hdrID || hdr.succ1 == hdrID {
		lp.latchID = hdrID
		if hdr.succ0 == hdrID {
			lp.latchSucc0Back, lp.e1ID = true, hdr.succ1
		} else {
			lp.e1ID = hdr.succ0
		}
	} else {
		tryB1 := func(cand, other uint16, isSucc0 bool) bool {
			cb := &f.blocks[cand]
			if cand == hdrID || cb.isLoopHdr || cb.loopDepth != hdr.loopDepth || len(cb.phis) != 0 ||
				len(cb.preds) != 1 || cb.preds[0] != hdrID || cb.term != irTermBranch || cb.termCond == railIRNoVal ||
				cb.succ0 == railIRNoBlock || cb.succ1 == railIRNoBlock || cb.succ0 == cb.succ1 {
				return false
			}
			if cb.succ0 == hdrID && cb.succ1 != hdrID && cb.succ1 != cand && cb.succ1 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.succ1, true
				return true
			}
			if cb.succ1 == hdrID && cb.succ0 != hdrID && cb.succ0 != cand && cb.succ0 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.succ0, false
				return true
			}
			return false
		}
		if !tryB1(hdr.succ0, hdr.succ1, true) && !tryB1(hdr.succ1, hdr.succ0, false) {
			return lp, false
		}
	}
	if lp.latchID == railIRNoBlock || lp.e1ID == railIRNoBlock {
		return lp, false
	}
	backPreds, entryPreds := 0, 0
	for _, p := range hdr.preds {
		if p == lp.latchID {
			backPreds++
		} else if int(p) < len(rpoIdx) && rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdrID] {
			entryPreds++
		} else {
			return lp, false
		}
	}
	if backPreds != 1 || entryPreds == 0 {
		return lp, false
	}
	return lp, true
}

func (f *irFunc) collectLoopHeaderPhis(hdrID, latchID uint16) ([]loopUnrollPhi, bool) {
	hdr := &f.blocks[hdrID]
	phis := make([]loopUnrollPhi, 0, len(hdr.phis))
	for _, pnid := range hdr.phis {
		if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
			continue
		}
		p := &f.phis[f.nodes[pnid].arg0]
		backV := railIRNoVal
		for k := uint16(0); k < p.inCount; k++ {
			inp := f.phiInputs[p.inStart+uint32(k)]
			if inp.pred == latchID {
				backV = inp.val
				break
			}
		}
		if backV == railIRNoVal {
			return nil, false
		}
		phis = append(phis, loopUnrollPhi{phiID: pnid, backVal: backV})
	}
	return phis, len(phis) > 0
}

func (f *irFunc) collectLoopDirectUses(lp smallInnerLoop, isInLoopDef func(uint16) bool) map[uint16]map[uint16]bool {
	return f.collectLoopDirectUsesInBlks(lp, isInLoopDef, f.rpo)
}

func (f *irFunc) collectLoopDirectUsesInBlks(lp smallInnerLoop, isInLoopDef func(uint16) bool, blks []uint16) map[uint16]map[uint16]bool {
	var directUseBlks map[uint16]map[uint16]bool
	addDirectUse := func(v, useBlk uint16) {
		if !isInLoopDef(v) {
			return
		}
		if directUseBlks == nil {
			directUseBlks = make(map[uint16]map[uint16]bool, 4)
		}
		m := directUseBlks[v]
		if m == nil {
			m = make(map[uint16]bool, 2)
			directUseBlks[v] = m
		}
		m[useBlk] = true
	}
	for _, bid := range blks {
		if lp.contains(bid) {
			continue
		}
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			addDirectUse(b.termCond, bid)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if !isInLoopDef(inp.val) {
					continue
				}
				if (bid == lp.e1ID && inp.pred == lp.latchID) || (lp.e0ID != railIRNoBlock && bid == lp.e0ID && inp.pred == lp.hdrID) {
					continue
				}
				addDirectUse(inp.val, inp.pred)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { addDirectUse(v, bid) })
		}
	}
	return directUseBlks
}

func (f *irFunc) collectLoopExistPhiPatches(lp smallInnerLoop) []loopExistPhiPatch {
	var patches []loopExistPhiPatch
	collect := func(exitBlk, origPred uint16, isE1 bool) {
		if exitBlk == railIRNoBlock {
			return
		}
		for _, pnid := range f.blocks[exitBlk].phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == origPred {
					patches = append(patches, loopExistPhiPatch{
						phiNID: pnid, origVal: inp.val, origPred: origPred, isE1: isE1,
					})
					break
				}
			}
		}
	}
	collect(lp.e1ID, lp.latchID, true)
	collect(lp.e0ID, lp.hdrID, false)
	return patches
}

func (f *irFunc) finalizeUnrolledLoop(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks map[uint16]bool,
) {
	f.finalizeUnrolledLoopInBlks(lp, lastLatch, phis, curOf, existPatches, replaceOldE1, newExitPhis, clonedBlks, f.rpo, nil)
}

func (f *irFunc) finalizeUnrolledLoopInBlks(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks map[uint16]bool,
	rewriteBlks []uint16,
	outUses *irOutUseIndex,
) {
	hdr := &f.blocks[lp.hdrID]
	for i, p := range hdr.preds {
		if p == lp.latchID {
			hdr.preds[i] = lastLatch
		}
	}
	for bi := range f.blocks {
		le := f.blocks[bi].loopEndBlk
		if le == lp.latchID || (lp.b1ID != railIRNoBlock && le == lp.hdrID) {
			f.blocks[bi].loopEndBlk = lastLatch
		}
	}
	for _, up := range phis {
		p := &f.phis[f.nodes[up.phiID].arg0]
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			if inp.pred == lp.latchID {
				inp.pred = lastLatch
				inp.val = curOf(up.backVal)
			}
		}
	}
	for _, ep := range existPatches {
		if len(ep.inputs) == 0 {
			continue
		}
		p := &f.phis[f.nodes[ep.phiNID].arg0]
		newStart := uint32(len(f.phiInputs))
		for k := uint16(0); k < p.inCount; k++ {
			inp := f.phiInputs[p.inStart+uint32(k)]
			if replaceOldE1 && ep.isE1 && inp.pred == lp.latchID {
				continue
			}
			f.phiInputs = append(f.phiInputs, inp)
		}
		f.phiInputs = append(f.phiInputs, ep.inputs...)
		p.inStart = newStart
		p.inCount = uint16(uint32(len(f.phiInputs)) - newStart)
	}
	if len(newExitPhis) == 0 {
		return
	}
	rewriteMap := make(map[uint16]uint16, len(newExitPhis))
	for pi := range newExitPhis {
		np := &newExitPhis[pi]
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs, np.inputs...)
		phiIdx := uint16(len(f.phis))
		phiNID := uint16(len(f.nodes))
		f.phis = append(f.phis, irPhiDesc{
			valID:   phiNID,
			local:   0xFFFF,
			typ:     f.nodes[np.origVal].typ,
			block:   np.exitBlk,
			inStart: inStart,
			inCount: uint16(len(np.inputs)),
			inCap:   uint16(len(np.inputs)),
		})
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: f.nodes[np.origVal].typ, arg0: phiIdx, block: np.exitBlk,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[np.exitBlk].phis = append(f.blocks[np.exitBlk].phis, phiNID)
		np.newPhiID = phiNID
		rewriteMap[np.origVal] = phiNID
	}
	subOut := func(v uint16) uint16 {
		if nv, ok := rewriteMap[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range rewriteBlks {
		if lp.contains(bid) || clonedBlks[bid] {
			continue
		}
		subAndTrack := func(v uint16) uint16 {
			if nv, ok := rewriteMap[v]; ok {
				if outUses != nil {
					outUses.addExtra(nv, bid)
				}
				return nv
			}
			return v
		}
		_ = subOut
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = subAndTrack(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.remapNodeArgs(nd, subAndTrack)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := &f.phiInputs[p.inStart+uint32(k)]
				if lp.contains(inp.pred) || clonedBlks[inp.pred] {
					continue
				}
				inp.val = subAndTrack(inp.val)
			}
		}
	}
}

func evalConstIntOp(op irOp, sub uint8, c0, c1 uint64, ok0, ok1 bool) (uint64, bool) {
	b2u := func(b bool) uint64 {
		if b {
			return 1
		}
		return 0
	}
	if ok0 {
		switch op {
		case irI32WrapI64, irI64ExtendI32U:
			return uint64(uint32(c0)), true
		case irI64ExtendI32S:
			return uint64(int64(int32(c0))), true
		case irI32Extend8S:
			return uint64(uint32(int32(int8(c0)))), true
		case irI32Extend16S:
			return uint64(uint32(int32(int16(c0)))), true
		case irI64Extend8S:
			return uint64(int64(int8(c0))), true
		case irI64Extend16S:
			return uint64(int64(int16(c0))), true
		case irI64Extend32S:
			return uint64(int64(int32(c0))), true
		case irI32Eqz:
			return b2u(uint32(c0) == 0), true
		case irI64Eqz:
			return b2u(c0 == 0), true
		}
	}
	if !ok0 || !ok1 {
		return 0, false
	}
	a32, b32 := uint32(c0), uint32(c1)
	switch op {
	case irI32And:
		return uint64(a32 & b32), true
	case irI64And:
		return c0 & c1, true
	case irI32Or:
		return uint64(a32 | b32), true
	case irI64Or:
		return c0 | c1, true
	case irI32Xor:
		return uint64(a32 ^ b32), true
	case irI64Xor:
		return c0 ^ c1, true
	case irI32Add:
		return uint64(a32 + b32), true
	case irI64Add:
		return c0 + c1, true
	case irI32Sub:
		return uint64(a32 - b32), true
	case irI64Sub:
		return c0 - c1, true
	case irI32Mul:
		return uint64(a32 * b32), true
	case irI64Mul:
		return c0 * c1, true
	case irI32Umulh:
		if sub < 32 {
			return uint64(uint32((uint64(a32) * uint64(b32)) >> (32 + uint(sub)))), true
		}
		return 0, false
	case irI32Smulh:
		if sub < 32 {
			return uint64(uint32(int32((int64(int32(a32)) * int64(int32(b32))) >> (32 + uint(sub))))), true
		}
		return 0, false
	case irI64Umulh:
		if sub < 64 {
			hi, _ := bits.Mul64(c0, c1)
			return hi >> uint(sub), true
		}
		return 0, false
	case irI64Smulh:
		if sub < 64 {
			hi, _ := bits.Mul64(c0, c1)
			if int64(c0) < 0 {
				hi -= c1
			}
			if int64(c1) < 0 {
				hi -= c0
			}
			return uint64(int64(hi) >> uint(sub)), true
		}
		return 0, false
	case irI32Shl:
		return uint64(a32 << (b32 & 31)), true
	case irI32ShrU:
		return uint64(a32 >> (b32 & 31)), true
	case irI32ShrS:
		return uint64(uint32(int32(a32) >> (b32 & 31))), true
	case irI64Shl:
		return c0 << (c1 & 63), true
	case irI64ShrU:
		return c0 >> (c1 & 63), true
	case irI64ShrS:
		return uint64(int64(c0) >> (c1 & 63)), true
	case irI32Eq:
		return b2u(a32 == b32), true
	case irI32Ne:
		return b2u(a32 != b32), true
	case irI32LtU:
		return b2u(a32 < b32), true
	case irI32GtU:
		return b2u(a32 > b32), true
	case irI32LeU:
		return b2u(a32 <= b32), true
	case irI32GeU:
		return b2u(a32 >= b32), true
	case irI32LtS:
		return b2u(int32(a32) < int32(b32)), true
	case irI32GtS:
		return b2u(int32(a32) > int32(b32)), true
	case irI32LeS:
		return b2u(int32(a32) <= int32(b32)), true
	case irI32GeS:
		return b2u(int32(a32) >= int32(b32)), true
	case irI64Eq:
		return b2u(c0 == c1), true
	case irI64Ne:
		return b2u(c0 != c1), true
	case irI64LtU:
		return b2u(c0 < c1), true
	case irI64GtU:
		return b2u(c0 > c1), true
	case irI64LeU:
		return b2u(c0 <= c1), true
	case irI64GeU:
		return b2u(c0 >= c1), true
	case irI64LtS:
		return b2u(int64(c0) < int64(c1)), true
	case irI64GtS:
		return b2u(int64(c0) > int64(c1)), true
	case irI64LeS:
		return b2u(int64(c0) <= int64(c1)), true
	case irI64GeS:
		return b2u(int64(c0) >= int64(c1)), true
	}
	return 0, false
}

// unrollPredicatedBitScanLoops transforms tight natural inner Kernighan bit-scan
// loops (`while (mask) { idx = ctz(mask); mask &= mask-1; v = load[base+idx*sz]; ... }`)
// into predicated multi-bit groups (e.g. 2 groups of 3 bits = 1 exit branch per 3 bits).
// Soundness is proved purely by abstract constant-evaluation: if setting the loaded
// value `v = 0` makes every non-mask Phi update an identity (`phi + 0 == phi`) and
// makes the early-exit branch condition statically NOT-EXIT, and the load uses
// proved-safe scaled addressing (`[hBase, idx, uxtw #shift]`), then clamping
// `idx & 63` and masking `v = (mask != 0) ? v : 0` makes zero-mask lanes a bit-exact
// trap-free no-op — cutting unpredictable loop-exit branch mispredictions by ~4-5x.
func (f *irFunc) unrollPredicatedBitScanLoops(groupSizes []int) bool {
	groups := len(groupSizes)
	totalBits := 0
	for _, gs := range groupSizes {
		if gs < 1 {
			return false
		}
		totalBits += gs
	}
	if groups < 1 || totalBits < 2 || totalBits > 8 || len(f.blocks) < 2 || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-256 {
		return false
	}
	nNodes := len(f.nodes)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoIdx, rpoSnap := f.buildRPOIndex()
	changedAny := false

	for _, hdrID := range rpoSnap {
		lp, ok := f.matchSmallInnerLoop(hdrID, 4, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.blocks[hdrID]
		// Require B1 (if present) to have no live non-const nodes besides its backedge compare.
		if lp.b1ID != railIRNoBlock {
			b1OK := true
			for _, nid := range f.blocks[lp.b1ID].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nid == f.blocks[lp.b1ID].termCond {
					continue
				}
				b1OK = false
				break
			}
			if !b1OK {
				continue
			}
		}
		phis, okPhis := f.collectLoopHeaderPhis(hdrID, lp.latchID)
		if !okPhis || len(phis) > 3 {
			continue
		}

		// Identify Kernighan bit-scan mask Phi (i32 or i64):
		//   M_next = M & (M - 1)  OR  M ^ (M & (0 - M))
		// and latch loops iff M_next != 0.
		maskPhiIdx := -1
		var maskPhiID, maskNextID uint16 = railIRNoVal, railIRNoVal
		var maskIs64 bool
		for pi, up := range phis {
			mTyp := f.nodes[up.phiID].typ
			if (mTyp != mtI64 && mTyp != mtI32) || int(up.backVal) >= nNodes {
				continue
			}
			is64 := mTyp == mtI64
			bn := &f.nodes[up.backVal]
			if bn.dead || bn.arg0 == railIRNoVal || bn.arg1 == railIRNoVal {
				continue
			}
			andOp, xorOp, subOp, addOp, constOp := irI32And, irI32Xor, irI32Sub, irI32Add, irConstI32
			neOp, eqOp, eqzOp := irI32Ne, irI32Eq, irI32Eqz
			allOnes := uint64(^uint32(0))
			if is64 {
				andOp, xorOp, subOp, addOp, constOp = irI64And, irI64Xor, irI64Sub, irI64Add, irConstI64
				neOp, eqOp, eqzOp = irI64Ne, irI64Eq, irI64Eqz
				allOnes = ^uint64(0)
			}
			isConstEq := func(v uint16, want uint64) bool {
				if v == railIRNoVal || int(v) >= nNodes || f.nodes[v].op != constOp {
					return false
				}
				if is64 {
					return f.nodes[v].imm64 == want
				}
				return uint32(f.nodes[v].imm64) == uint32(want)
			}
			isSub1 := func(v uint16) bool {
				if int(v) >= nNodes || f.nodes[v].dead {
					return false
				}
				sn := &f.nodes[v]
				return (sn.op == subOp && sn.arg0 == up.phiID && isConstEq(sn.arg1, 1)) ||
					(sn.op == addOp && ((sn.arg0 == up.phiID && isConstEq(sn.arg1, allOnes)) || (sn.arg1 == up.phiID && isConstEq(sn.arg0, allOnes))))
			}
			isIsolateLSB := func(v uint16) bool {
				if int(v) >= nNodes || f.nodes[v].dead || f.nodes[v].op != andOp {
					return false
				}
				in := &f.nodes[v]
				isNeg := func(nv uint16) bool {
					return int(nv) < nNodes && !f.nodes[nv].dead && f.nodes[nv].op == subOp && isConstEq(f.nodes[nv].arg0, 0) && f.nodes[nv].arg1 == up.phiID
				}
				return (in.arg0 == up.phiID && isNeg(in.arg1)) || (in.arg1 == up.phiID && isNeg(in.arg0))
			}
			matchedClear := (bn.op == andOp && ((bn.arg0 == up.phiID && isSub1(bn.arg1)) || (bn.arg1 == up.phiID && isSub1(bn.arg0)))) ||
				(bn.op == xorOp && ((bn.arg0 == up.phiID && isIsolateLSB(bn.arg1)) || (bn.arg1 == up.phiID && isIsolateLSB(bn.arg0))))
			if matchedClear {
				lb := &f.blocks[lp.latchID]
				lcn := &f.nodes[lb.termCond]
				loopsNonZero := (!is64 && lb.termCond == up.backVal && lp.latchSucc0Back) ||
					(lcn.op == neOp && ((lcn.arg0 == up.backVal && isConstEq(lcn.arg1, 0)) || (lcn.arg1 == up.backVal && isConstEq(lcn.arg0, 0))) && lp.latchSucc0Back) ||
					(lcn.op == eqzOp && lcn.arg0 == up.backVal && !lp.latchSucc0Back) ||
					(lcn.op == eqOp && ((lcn.arg0 == up.backVal && isConstEq(lcn.arg1, 0)) || (lcn.arg1 == up.backVal && isConstEq(lcn.arg0, 0))) && !lp.latchSucc0Back)
				if loopsNonZero {
					maskPhiIdx, maskPhiID, maskNextID, maskIs64 = pi, up.phiID, up.backVal, is64
					break
				}
			}
		}
		if maskPhiIdx < 0 {
			continue
		}

		// Inspect H body: call-free, store-free, <= 18 live non-const nodes, exactly 1 safe indexed load on ctz(maskPhi).
		liveBody, loadCount := 0, 0
		okBody := true
		var ldNID, ctzNID uint16 = railIRNoVal, railIRNoVal
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irStore, irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi, irGlobalSet, irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6BoundsCheck:
				okBody = false
			case irLoad:
				loadCount++
				ldNID = nid
			}
			if !okBody || loadCount > 1 {
				okBody = false
				break
			}
			if !nd.op.isConst() {
				liveBody++
				if liveBody > 18 {
					okBody = false
					break
				}
			}
		}
		if !okBody || loadCount != 1 || ldNID == railIRNoVal {
			continue
		}
		ldNd := &f.nodes[ldNID]
		ldSz := irMemSizeBytes(ldNd.sub &^ irMemFlagMask)
		reqFlags := irMemConstBaseFlag | irMemScaledIdxFlag
		if ldSz == 1 {
			reqFlags = irMemConstBaseFlag
		}
		if (ldNd.sub&reqFlags) != reqFlags || (ldNd.typ != mtI32 && ldNd.typ != mtI64) || ldNd.imm32 != 0 {
			continue
		}
		idxV := ldNd.arg0
		if f.nodes[idxV].op == irI32WrapI64 && f.nodes[idxV].arg0 != railIRNoVal {
			idxV = f.nodes[idxV].arg0
		}
		wantCtzOp := irI32Ctz
		if maskIs64 {
			wantCtzOp = irI64Ctz
		}
		if f.nodes[idxV].op != wantCtzOp || f.nodes[idxV].arg0 != maskPhiID {
			continue
		}
		ctzNID = idxV

		// Abstract constant-evaluation proof: substituting ldNID = 0 must make every
		// non-mask Phi update an identity and make H's early-exit branch NOT-EXIT.
		kVal := make(map[uint16]uint64, len(hdr.nodes)+8)
		kOK := make(map[uint16]bool, len(hdr.nodes)+8)
		sameAs := make(map[uint16]uint16, len(hdr.nodes)+8)
		for _, up := range phis {
			sameAs[up.phiID] = up.phiID
		}
		kVal[ldNID], kOK[ldNID] = 0, true
		getConst := func(v uint16) (uint64, bool) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return 0, false
			}
			if kOK[v] {
				return kVal[v], true
			}
			if f.nodes[v].op == irConstI32 || f.nodes[v].op == irConstI64 {
				return f.nodes[v].imm64, true
			}
			return 0, false
		}
		getSame := func(v uint16) uint16 {
			if s, ok := sameAs[v]; ok {
				return s
			}
			return v
		}
		isZero := func(op irOp, v uint64) bool {
			if op == irI32And || op == irI32Or || op == irI32Xor || op == irI32Add || op == irI32Sub || op == irI32Mul {
				return uint32(v) == 0
			}
			return v == 0
		}
		isOne := func(op irOp, v uint64) bool {
			if op == irI32Mul {
				return uint32(v) == 1
			}
			return v == 1
		}
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nid == ldNID || nd.op.isConst() {
				continue
			}
			c0, ok0 := getConst(nd.arg0)
			c1, ok1 := getConst(nd.arg1)
			if nd.op == irCopy {
				if ok0 {
					kVal[nid], kOK[nid] = c0, true
				} else {
					sameAs[nid] = getSame(nd.arg0)
				}
				continue
			}
			if nd.op == irSelect {
				if cc, okC := getConst(nd.arg2); okC {
					chosen := nd.arg1
					if uint32(cc) != 0 {
						chosen = nd.arg0
					}
					if cv, okV := getConst(chosen); okV {
						kVal[nid], kOK[nid] = cv, true
					} else {
						sameAs[nid] = getSame(chosen)
					}
				}
				continue
			}
			if val, ok := evalConstIntOp(nd.op, nd.sub, c0, c1, ok0, ok1); ok {
				kVal[nid], kOK[nid] = val, true
				continue
			}
			switch nd.op {
			case irI32And, irI64And:
				if (ok0 && isZero(nd.op, c0)) || (ok1 && isZero(nd.op, c1)) {
					kVal[nid], kOK[nid] = 0, true
				}
			case irI32Or, irI64Or, irI32Xor, irI64Xor, irI32Add, irI64Add:
				if ok1 && isZero(nd.op, c1) {
					sameAs[nid] = getSame(nd.arg0)
				} else if ok0 && isZero(nd.op, c0) {
					sameAs[nid] = getSame(nd.arg1)
				}
			case irI32Sub, irI64Sub:
				if ok1 && isZero(nd.op, c1) {
					sameAs[nid] = getSame(nd.arg0)
				}
			case irI32Mul, irI64Mul:
				if (ok0 && isZero(nd.op, c0)) || (ok1 && isZero(nd.op, c1)) {
					kVal[nid], kOK[nid] = 0, true
				} else if ok1 && isOne(nd.op, c1) {
					sameAs[nid] = getSame(nd.arg0)
				} else if ok0 && isOne(nd.op, c0) {
					sameAs[nid] = getSame(nd.arg1)
				}
			}
		}
		proofOK := true
		for pi, up := range phis {
			if pi != maskPhiIdx && getSame(up.backVal) != up.phiID {
				proofOK = false
				break
			}
		}
		if proofOK && lp.b1ID != railIRNoBlock {
			tcVal, okTC := getConst(hdr.termCond)
			if !okTC || (lp.hSuccIsB1 && uint32(tcVal) == 0) || (!lp.hSuccIsB1 && uint32(tcVal) != 0) {
				proofOK = false
			}
		}
		if !proofOK {
			continue
		}

		// Verify escaping values outside L.
		inLoopDef := make(map[uint16]bool, len(phis)+len(hdr.nodes)+4)
		for _, up := range phis {
			inLoopDef[up.phiID] = true
		}
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				inLoopDef[nid] = true
			}
		}
		if lp.b1ID != railIRNoBlock {
			for _, nid := range f.blocks[lp.b1ID].nodes {
				if !f.nodes[nid].dead {
					inLoopDef[nid] = true
				}
			}
		}
		directUseBlks := f.collectLoopDirectUses(lp, func(v uint16) bool { return inLoopDef[v] })
		var newExitPhis []loopExitPhiPlan
		okEscape := true
		for v, ublks := range directUseBlks {
			if lp.e0ID != railIRNoBlock && len(f.blocks[lp.e0ID].preds) == 1 && len(ublks) == 1 && ublks[lp.e0ID] {
				newExitPhis = append(newExitPhis, loopExitPhiPlan{
					origVal: v, exitBlk: lp.e0ID, origPred: hdrID,
					inputs: []irPhiInput{{pred: hdrID, val: v}},
				})
			} else if len(f.blocks[lp.e1ID].preds) == 1 && len(ublks) == 1 && ublks[lp.e1ID] {
				newExitPhis = append(newExitPhis, loopExitPhiPlan{
					origVal: v, exitBlk: lp.e1ID, origPred: lp.latchID,
				})
			} else {
				okEscape = false
				break
			}
		}
		if !okEscape {
			continue
		}
		if len(f.nodes)+totalBits*(len(hdr.nodes)+12)+len(newExitPhis)+32 >= railIRMaxNodes ||
			len(f.blocks)+totalBits+groups+4 >= railIRMaxBlocks {
			continue
		}

		origHNodes := make([]uint16, len(f.blocks[hdrID].nodes))
		copy(origHNodes, f.blocks[hdrID].nodes)
		existPatches := f.collectLoopExistPhiPatches(lp)

		// Remove original latchID from E1.preds (replaced by group-end latch blocks).
		eb := &f.blocks[lp.e1ID]
		w := 0
		for _, p := range eb.preds {
			if p != lp.latchID {
				eb.preds[w] = p
				w++
			}
		}
		eb.preds = eb.preds[:w]

		addConst := func(op irOp, typ machineType, val uint64) uint16 {
			cid := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: op, typ: typ, imm64: val, block: hdrID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			f.blocks[hdrID].nodes = append(f.blocks[hdrID].nodes, cid)
			return cid
		}
		clampBits := uint64(31)
		maskNeOp := irI32Ne
		c0Mask := addConst(irConstI32, mtI32, 0)
		if maskIs64 {
			clampBits = 63
			maskNeOp = irI64Ne
			c0Mask = addConst(irConstI64, mtI64, 0)
		}
		cClamp := addConst(irConstI32, mtI32, clampBits)
		ldTyp := f.nodes[ldNID].typ
		c0Ld := c0Mask
		if ldTyp == mtI64 && !maskIs64 {
			c0Ld = addConst(irConstI64, mtI64, 0)
		} else if ldTyp != mtI64 && maskIs64 {
			c0Ld = addConst(irConstI32, mtI32, 0)
		}

		curVal := make(map[uint16]uint16, len(inLoopDef))
		for v := range inLoopDef {
			curVal[v] = v
		}
		curOf := func(v uint16) uint16 {
			if nv, ok := curVal[v]; ok {
				return nv
			}
			return v
		}
		clonedBlks := make(map[uint16]bool, totalBits+groups)
		prevBlk := hdrID
		prevWasLatch := false
		var lastLatch uint16

		for g := 0; g < groups; g++ {
			for bit := 0; bit < groupSizes[g]; bit++ {
				if g == 0 && bit == 0 {
					continue
				}
				predicated := bit > 0
				hbID := uint16(len(f.blocks))
				f.blocks = append(f.blocks, irBlock{
					id: hbID, loopDepth: f.blocks[hdrID].loopDepth,
					loopEndBlk: railIRNoBlock, succ0: railIRNoBlock, succ1: railIRNoBlock,
					termCond: railIRNoVal, preds: []uint16{prevBlk},
				})
				clonedBlks[hbID] = true

				pb := &f.blocks[prevBlk]
				if prevWasLatch {
					pb.succ0 = hbID
				} else if lp.b1ID != railIRNoBlock {
					if lp.hSuccIsB1 {
						pb.succ0 = hbID
					} else {
						pb.succ1 = hbID
					}
				} else {
					pb.term, pb.succ0, pb.succ1, pb.termCond = irTermJump, hbID, railIRNoBlock, railIRNoVal
				}

				cloneMap := make(map[uint16]uint16, len(phis)+len(origHNodes)+4)
				for _, up := range phis {
					cloneMap[up.phiID] = curOf(up.backVal)
				}
				curMask := cloneMap[maskPhiID]
				mapV := func(v uint16) uint16 {
					if nv, ok := cloneMap[v]; ok {
						return nv
					}
					return v
				}
				idxMasked := railIRNoVal
				for _, nid := range origHNodes {
					orig := f.nodes[nid]
					if orig.dead {
						continue
					}
					if orig.op.isConst() {
						cloneMap[nid] = nid
						continue
					}
					c := orig
					c.block, c.physReg, c.homeSlot = hbID, regNone, railIRNoSlot
					if c.op == irLoad && predicated && nid == ldNID && idxMasked != railIRNoVal {
						c.arg0 = idxMasked
						if c.sub&irMemConstBaseFlag != 0 {
							c.arg2 = mapV(c.arg2)
						}
					} else {
						f.remapNodeArgs(&c, mapV)
					}
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.blocks[hbID].nodes = append(f.blocks[hbID].nodes, newID)
					cloneMap[nid] = newID

					if predicated && nid == ctzNID {
						andID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32And, typ: mtI32, arg0: newID, arg1: cClamp, block: hbID,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						f.blocks[hbID].nodes = append(f.blocks[hbID].nodes, andID)
						idxMasked = andID
					}
					if predicated && nid == ldNID {
						nzID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: maskNeOp, typ: mtI32, arg0: curMask, arg1: c0Mask, block: hbID,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						selID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irSelect, typ: ldTyp, arg0: newID, arg1: c0Ld, arg2: nzID, block: hbID,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						f.blocks[hbID].nodes = append(f.blocks[hbID].nodes, nzID, selID)
						cloneMap[ldNID] = selID
					}
				}

				hb := &f.blocks[hbID]
				if lp.b1ID != railIRNoBlock {
					hb.term = irTermBranch
					hb.termCond = mapV(f.blocks[hdrID].termCond)
					if lp.hSuccIsB1 {
						hb.succ1 = lp.e0ID
					} else {
						hb.succ0 = lp.e0ID
					}
					f.blocks[lp.e0ID].preds = append(f.blocks[lp.e0ID].preds, hbID)
					for pi := range existPatches {
						if !existPatches[pi].isE1 {
							existPatches[pi].inputs = append(existPatches[pi].inputs, irPhiInput{pred: hbID, val: mapV(existPatches[pi].origVal)})
						}
					}
					for pi := range newExitPhis {
						if newExitPhis[pi].exitBlk == lp.e0ID {
							newExitPhis[pi].inputs = append(newExitPhis[pi].inputs, irPhiInput{pred: hbID, val: mapV(newExitPhis[pi].origVal)})
						}
					}
				}
				for v := range inLoopDef {
					if nv, ok := cloneMap[v]; ok {
						curVal[v] = nv
					}
				}
				prevBlk, prevWasLatch = hbID, false
			}

			// End of group: emit latch checking `curMaskNext != 0`.
			lgID := uint16(len(f.blocks))
			f.blocks = append(f.blocks, irBlock{
				id: lgID, loopDepth: f.blocks[hdrID].loopDepth,
				loopEndBlk: railIRNoBlock, succ0: hdrID, succ1: lp.e1ID,
				term: irTermBranch, termCond: railIRNoVal, preds: []uint16{prevBlk},
			})
			clonedBlks[lgID] = true
			pb := &f.blocks[prevBlk]
			if lp.b1ID != railIRNoBlock {
				if lp.hSuccIsB1 {
					pb.succ0 = lgID
				} else {
					pb.succ1 = lgID
				}
			} else {
				pb.term, pb.succ0, pb.succ1, pb.termCond = irTermJump, lgID, railIRNoBlock, railIRNoVal
			}
			neID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: maskNeOp, typ: mtI32, arg0: curOf(maskNextID), arg1: c0Mask, block: lgID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[lgID].nodes = append(f.blocks[lgID].nodes, neID)
			f.blocks[lgID].termCond = neID
			f.blocks[lp.e1ID].preds = append(f.blocks[lp.e1ID].preds, lgID)
			for pi := range existPatches {
				if existPatches[pi].isE1 {
					existPatches[pi].inputs = append(existPatches[pi].inputs, irPhiInput{pred: lgID, val: curOf(existPatches[pi].origVal)})
				}
			}
			for pi := range newExitPhis {
				if newExitPhis[pi].exitBlk == lp.e1ID {
					newExitPhis[pi].inputs = append(newExitPhis[pi].inputs, irPhiInput{pred: lgID, val: curOf(newExitPhis[pi].origVal)})
				}
			}
			prevBlk, prevWasLatch, lastLatch = lgID, true, lgID
		}

		f.finalizeUnrolledLoop(lp, lastLatch, phis, curOf, existPatches, true, newExitPhis, clonedBlks)
		if lp.b1ID != railIRNoBlock {
			f.blocks[lp.b1ID].preds = nil
		}
		f.computeRPO()
		rpoIdx, _ = f.buildRPOIndex()
		changedAny = true
	}
	return changedAny
}

// unrollSmallInnerLoops performs clean non-predicated K-way unrolling of small
// 1- or 2-block call-free natural inner loops (<= 20 live non-const nodes)
// without inserting speculative code or trampolines. This halves taken backedge
// branches and separates exit branch PCs for better branch prediction.
func (f *irFunc) unrollSmallInnerLoops(factor int) bool {
	if factor < 2 || len(f.blocks) < 2 || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoIdx, rpoSnap := f.buildRPOIndex()
	var inLoopEpoch []uint32
	var loopEpoch uint32
	var outUses irOutUseIndex
	var domIn, domOut []int32
	var clonedDomProxy map[uint16]uint16
	lazyBuilt := false
	origNBlocks := len(f.blocks)
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := irArenaCap[uint16](f.tmpArena, 16)
	unrolledAny := false

	for _, hdrID := range rpoSnap {
		if !f.blocks[hdrID].isLoopHdr {
			continue
		}
		lp, ok := f.matchSmallInnerLoop(hdrID, 6, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.blocks[hdrID]
		loopBlks := make([]uint16, 0, 2)
		loopBlks = append(loopBlks, hdrID)
		if lp.b1ID != railIRNoBlock {
			loopBlks = append(loopBlks, lp.b1ID)
		}
		liveBody, totalNodes := 0, 0
		hasMemOp := false
		okBody := true
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			totalNodes += len(b.nodes)
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi, irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6BoundsCheck:
					okBody = false
				case irLoad, irStore:
					hasMemOp = true
				}
				if !okBody {
					break
				}
				if !nd.op.isConst() {
					liveBody++
					if liveBody > 32 {
						okBody = false
						break
					}
				}
			}
			if !okBody {
				break
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}
		phis, okPhis := f.collectLoopHeaderPhis(hdrID, lp.latchID)
		if !okPhis {
			continue
		}
		// Skip unrolling memory-free serial FP-compare loops (e.g. angle-wrapping
		// `while (a > pi) a -= 2*pi`): serial FP recurrences have zero ILP and
		// unrolling bloats code size / destroys I-cache locality.
		if !hasMemOp && len(phis) == 1 && f.nodes[phis[0].phiID].typ.isFloat() {
			if tc := f.blocks[lp.latchID].termCond; tc != railIRNoVal {
				op := f.nodes[tc].op
				if (op >= irF32Eq && op <= irF32Ge) || (op >= irF64Eq && op <= irF64Ge) {
					continue
				}
			}
		}
		if hasMemOp && (f.isNeonArrayVectorizable(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID)) {
			continue
		}
		effFactor := factor
		if effFactor > 4 && (liveBody > 16 || len(phis) > 2) {
			effFactor = 4
		}
		if effFactor > 2 && (liveBody > 20 || len(phis) > 3) {
			effFactor = 2
		}
		if len(f.nodes)+effFactor*(totalNodes+len(phis)+8)+32 >= railIRMaxNodes ||
			len(f.blocks)+effFactor*len(loopBlks)+4 >= railIRMaxBlocks {
			continue
		}

		if cap(inLoopEpoch) < len(f.nodes) {
			inLoopEpoch = irArenaMake[uint32](f.tmpArena, len(f.nodes)+256)
			loopEpoch = 0
		} else {
			prevLen := len(inLoopEpoch)
			inLoopEpoch = inLoopEpoch[:len(f.nodes)]
			if loopEpoch == 0 {
				clear(inLoopEpoch)
			} else if len(inLoopEpoch) > prevLen {
				clear(inLoopEpoch[prevLen:])
			}
		}
		loopEpoch++
		var inLoopDefList []uint16
		markInLoop := func(v uint16) {
			if int(v) < len(inLoopEpoch) && inLoopEpoch[v] != loopEpoch {
				inLoopEpoch[v] = loopEpoch
				inLoopDefList = append(inLoopDefList, v)
			}
		}
		for _, up := range phis {
			markInLoop(up.phiID)
		}
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				markInLoop(nid)
			}
		}
		if lp.b1ID != railIRNoBlock {
			for _, nid := range f.blocks[lp.b1ID].nodes {
				if !f.nodes[nid].dead {
					markInLoop(nid)
				}
			}
		}
		if !lazyBuilt {
			outUses = f.buildOutUseIndex()
			domIn, domOut = f.buildDomEuler(rpoIdx)
			lazyBuilt = true
		}
		if len(useBlkEpoch) < len(f.blocks) {
			useBlkEpoch = irArenaMake[uint32](f.tmpArena, len(f.blocks)+64)
			curUseEp = 0
		}
		curUseEp++
		candBlks = candBlks[:0]
		for _, v := range inLoopDefList {
			outUses.forEachUseBlock(v, func(bid uint16) {
				if !lp.contains(bid) && int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		directUseBlks := f.collectLoopDirectUsesInBlks(lp, func(v uint16) bool {
			return v != railIRNoVal && int(v) < len(inLoopEpoch) && inLoopEpoch[v] == loopEpoch
		}, candBlks)

		domByExit := func(exitBlk uint16, useBlks map[uint16]bool) bool {
			if len(f.blocks[exitBlk].preds) != 1 {
				return false
			}
			if len(useBlks) == 1 && useBlks[exitBlk] {
				return true
			}
			if exitBlk == 0 {
				return false
			}
			if int(exitBlk) < origNBlocks && domIn[exitBlk] != 0 {
				ein, eout := domIn[exitBlk], domOut[exitBlk]
				for u := range useBlks {
					uu := u
					if int(uu) >= origNBlocks {
						if p, ok := clonedDomProxy[uu]; ok {
							uu = p
						} else {
							return false
						}
					}
					if domIn[uu] != 0 && !(ein <= domIn[uu] && domOut[uu] <= eout) {
						return false
					}
				}
				return true
			}
			vMark := f.tmpArena.Mark()
			vis := irArenaMake[bool](f.tmpArena, len(f.blocks))
			q := irArenaCap[uint16](f.tmpArena, len(f.blocks))
			defer f.tmpArena.Rewind(vMark)
			q = append(q, 0)
			vis[0] = true
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				if useBlks[cur] {
					return false
				}
				cb := &f.blocks[cur]
				push := func(s uint16) {
					if s != railIRNoBlock && s != exitBlk && int(s) < len(vis) && !vis[s] {
						vis[s] = true
						q = append(q, s)
					}
				}
				switch cb.term {
				case irTermJump:
					push(cb.succ0)
				case irTermBranch:
					push(cb.succ0)
					push(cb.succ1)
				case irTermBrTable:
					push(cb.succ0)
					for ti := uint32(0); ti < cb.tableCount; ti++ {
						push(f.tableTargets[cb.tableStart+ti])
					}
				}
			}
			return true
		}

		var newExitPhis []loopExitPhiPlan
		okEscape := true
		for v, ublks := range directUseBlks {
			var chosenExit, chosenPred uint16 = railIRNoBlock, railIRNoBlock
			if lp.e0ID != railIRNoBlock && domByExit(lp.e0ID, ublks) {
				chosenExit, chosenPred = lp.e0ID, hdrID
			} else if domByExit(lp.e1ID, ublks) {
				chosenExit, chosenPred = lp.e1ID, lp.latchID
			} else {
				okEscape = false
				break
			}
			newExitPhis = append(newExitPhis, loopExitPhiPlan{
				origVal: v, exitBlk: chosenExit, origPred: chosenPred,
				inputs: []irPhiInput{{pred: chosenPred, val: v}},
			})
		}
		if !okEscape || len(f.nodes)+effFactor*(totalNodes+len(hdr.phis)+8)+len(newExitPhis)+16 >= railIRMaxNodes {
			continue
		}

		origHNodes := irArenaMakeNoZero[uint16](f.tmpArena, len(f.blocks[hdrID].nodes))
		copy(origHNodes, f.blocks[hdrID].nodes)
		var origB1Nodes []uint16
		if lp.b1ID != railIRNoBlock {
			origB1Nodes = irArenaMakeNoZero[uint16](f.tmpArena, len(f.blocks[lp.b1ID].nodes))
			copy(origB1Nodes, f.blocks[lp.b1ID].nodes)
		}
		existPatches := f.collectLoopExistPhiPatches(lp)

		// Detect associative integer reduction Phis (acc_next = op(acc_phi, term))
		// eligible for 2-accumulator ILP splitting across 2x/4x unrolled lanes.
		type splitAccInfo struct {
			phiIdx       int
			phiID        uint16
			backVal      uint16
			op           irOp
			typ          machineType
			phiB         uint16
			curA         uint16
			curB         uint16
			exitPhiIdx   int // index into newExitPhis, or -1
			existPhiNID  uint16
			exitInputsA  []irPhiInput
			exitInputsB  []irPhiInput
		}
		var splitAccs []splitAccInfo
		splitByPhi := make(map[uint16]int)
		var preHdrID uint16 = railIRNoBlock
		preHdrCnt := 0
		for _, p := range f.blocks[hdrID].preds {
			if p != lp.latchID {
				preHdrID = p
				preHdrCnt++
			}
		}
		useMergeBlk := len(f.blocks[lp.e1ID].preds) > 1 || len(existPatches) > 0
		canSplitAcc := effFactor >= 2 && lp.b1ID == railIRNoBlock && preHdrCnt == 1 && preHdrID != railIRNoBlock && len(phis) <= 3 &&
			(!useMergeBlk || len(newExitPhis) == 0)
		if canSplitAcc {
			// Count in-loop uses of each node in hdrID.
			useCnt := make(map[uint16]int, len(origHNodes)+len(phis))
			bumpUse := func(v uint16) {
				if v != railIRNoVal {
					useCnt[v]++
				}
			}
			if f.blocks[hdrID].termCond != railIRNoVal {
				bumpUse(f.blocks[hdrID].termCond)
			}
			for _, nid := range origHNodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irSelect:
					bumpUse(nd.arg0)
					bumpUse(nd.arg1)
					bumpUse(nd.arg2)
				case irLoad:
					bumpUse(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						bumpUse(nd.arg2)
					}
				case irStore:
					bumpUse(nd.arg0)
					bumpUse(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						bumpUse(nd.arg2)
					}
				default:
					bumpUse(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet {
						bumpUse(nd.arg1)
					}
				}
			}
			for pi, up := range phis {
				if len(splitAccs) >= 2 {
					break
				}
				if up.backVal == railIRNoVal || int(up.backVal) >= len(f.nodes) {
					continue
				}
				bn := &f.nodes[up.backVal]
				if bn.dead || bn.block != hdrID {
					continue
				}
				switch bn.op {
				case irI32Add, irI64Add, irI32Xor, irI64Xor, irI32Or, irI64Or, irI32And, irI64And:
				default:
					continue
				}
				if !((bn.arg0 == up.phiID && bn.arg1 != up.phiID) || (bn.arg1 == up.phiID && bn.arg0 != up.phiID)) {
					continue
				}
				if useCnt[up.phiID] != 1 || useCnt[up.backVal] != 0 {
					continue
				}
				if _, escPhi := directUseBlks[up.phiID]; escPhi {
					continue
				}
				exitIdx := -1
				for ni := range newExitPhis {
					if newExitPhis[ni].origVal == up.backVal {
						exitIdx = ni
						break
					}
				}
				var existPhiNID uint16 = railIRNoVal
				if useMergeBlk {
					// Require up.backVal to appear in at most one existPatch (targeting lp.e1ID)
					// and not be shadowed by any other existPatch on a different value if we redirect edges.
					for ei := range existPatches {
						if existPatches[ei].origVal == up.backVal {
							if existPhiNID != railIRNoVal || !existPatches[ei].isE1 {
								existPhiNID = railIRNoVal
								break
							}
							existPhiNID = existPatches[ei].phiNID
						}
					}
					if existPhiNID == railIRNoVal || len(existPatches) != 1 {
						continue
					}
				}
				// Create identity constant in preheader and second accumulator Phi in hdrID.
				var idOp irOp = irConstI32
				var idVal uint64 = 0
				if bn.typ == mtI64 {
					idOp = irConstI64
				}
				if bn.op == irI32And {
					idVal = 0xFFFFFFFF
				} else if bn.op == irI64And {
					idVal = ^uint64(0)
				}
				idNID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: idOp, typ: bn.typ, imm64: idVal,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: preHdrID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.blocks[preHdrID].nodes = append(f.blocks[preHdrID].nodes, idNID)

				phiBIdx := uint16(len(f.phis))
				phiBNID := uint16(len(f.nodes))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: preHdrID, val: idNID},
					irPhiInput{pred: lp.latchID, val: phiBNID},
				)
				f.phis = append(f.phis, irPhiDesc{
					valID: phiBNID, block: hdrID, inStart: inStart, inCount: 2,
				})
				f.nodes = append(f.nodes, irNode{
					op: irPhi, typ: bn.typ, arg0: phiBIdx, arg1: railIRNoVal, arg2: railIRNoVal,
					block: hdrID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.blocks[hdrID].phis = append(f.blocks[hdrID].phis, phiBNID)

				saIdx := len(splitAccs)
				splitByPhi[up.phiID] = saIdx
				splitAccs = append(splitAccs, splitAccInfo{
					phiIdx:      pi,
					phiID:       up.phiID,
					backVal:     up.backVal,
					op:          bn.op,
					typ:         bn.typ,
					phiB:        phiBNID,
					curA:        up.backVal,
					curB:        phiBNID,
					exitPhiIdx:  exitIdx,
					existPhiNID: existPhiNID,
					exitInputsA: []irPhiInput{{pred: hdrID, val: up.backVal}},
					exitInputsB: []irPhiInput{{pred: hdrID, val: phiBNID}},
				})
			}
		}

		origN := len(f.nodes)
		uMapMark := f.tmpArena.Mark()
		curValArr := irArenaMakeNoZero[uint16](f.tmpArena, origN)
		curValEpoch := irArenaMake[uint32](f.tmpArena, origN)
		const curEp uint32 = 1
		for _, v := range inLoopDefList {
			if int(v) < origN {
				curValEpoch[v] = curEp
				curValArr[v] = v
			}
		}
		curOf := func(v uint16) uint16 {
			if int(v) < origN && curValEpoch[v] == curEp {
				return curValArr[v]
			}
			return v
		}
		cloneValArr := irArenaMakeNoZero[uint16](f.tmpArena, origN)
		cloneEpoch := irArenaMake[uint32](f.tmpArena, origN)
		var curCloneEp uint32
		prevLatch := lp.latchID
		clonedBlks := make(map[uint16]bool, (effFactor-1)*len(loopBlks))

		for k := 1; k < effFactor; k++ {
			hkID := uint16(len(f.blocks))
			hkPreds := irArenaCap[uint16](f.arena, 2)
			hkPreds = append(hkPreds, prevLatch)
			hkNodes := irArenaCap[uint16](f.arena, max(8, len(origHNodes)))
			f.blocks = append(f.blocks, irBlock{
				id: hkID, loopDepth: f.blocks[hdrID].loopDepth,
				loopEndBlk: railIRNoBlock, succ0: railIRNoBlock, succ1: railIRNoBlock,
				termCond: railIRNoVal, preds: hkPreds, nodes: hkNodes,
			})
			clonedBlks[hkID] = true

			b1kID := railIRNoBlock
			if lp.b1ID != railIRNoBlock {
				b1kID = uint16(len(f.blocks))
				b1Preds := irArenaCap[uint16](f.arena, 2)
				b1Preds = append(b1Preds, hkID)
				b1Nodes := irArenaCap[uint16](f.arena, max(8, len(origB1Nodes)))
				f.blocks = append(f.blocks, irBlock{
					id: b1kID, loopDepth: f.blocks[hdrID].loopDepth,
					loopEndBlk: railIRNoBlock, succ0: railIRNoBlock, succ1: railIRNoBlock,
					termCond: railIRNoVal, preds: b1Preds, nodes: b1Nodes,
				})
				clonedBlks[b1kID] = true
			}

			curCloneEp++
			for _, up := range phis {
				if int(up.phiID) < origN {
					cloneEpoch[up.phiID] = curCloneEp
					if saIdx, okSA := splitByPhi[up.phiID]; okSA {
						if k%2 == 1 {
							cloneValArr[up.phiID] = splitAccs[saIdx].curB
						} else {
							cloneValArr[up.phiID] = splitAccs[saIdx].curA
						}
					} else {
						cloneValArr[up.phiID] = curOf(up.backVal)
					}
				}
			}
			mapV := func(v uint16) uint16 {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					return cloneValArr[v]
				}
				return v
			}
			cloneNodesInto := func(srcNodes []uint16, dstBlk uint16, cloneConsts bool) {
				for _, nid := range srcNodes {
					orig := f.nodes[nid]
					if orig.dead {
						continue
					}
					if orig.op.isConst() && !cloneConsts {
						if int(nid) < origN {
							cloneEpoch[nid] = curCloneEp
							cloneValArr[nid] = nid
						}
						continue
					}
					c := orig
					c.block, c.physReg, c.homeSlot = dstBlk, regNone, railIRNoSlot
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.remapNodeArgs(&f.nodes[newID], mapV)
					f.blocks[dstBlk].nodes = append(f.blocks[dstBlk].nodes, newID)
					if int(nid) < origN {
						cloneEpoch[nid] = curCloneEp
						cloneValArr[nid] = newID
					}
				}
			}

			cloneNodesInto(origHNodes, hkID, false)
			hk := &f.blocks[hkID]
			hk.term, hk.termCond = irTermBranch, mapV(f.blocks[hdrID].termCond)
			var latchK uint16
			if lp.b1ID == railIRNoBlock {
				latchK = hkID
				if lp.latchSucc0Back {
					hk.succ0, hk.succ1 = hdrID, lp.e1ID
				} else {
					hk.succ0, hk.succ1 = lp.e1ID, hdrID
				}
				f.blocks[lp.e1ID].preds = append(f.blocks[lp.e1ID].preds, hkID)
			} else {
				latchK = b1kID
				if lp.hSuccIsB1 {
					hk.succ0, hk.succ1 = b1kID, lp.e0ID
				} else {
					hk.succ0, hk.succ1 = lp.e0ID, b1kID
				}
				f.blocks[lp.e0ID].preds = append(f.blocks[lp.e0ID].preds, hkID)

				cloneNodesInto(origB1Nodes, b1kID, true)
				b1k := &f.blocks[b1kID]
				b1k.term, b1k.termCond = irTermBranch, mapV(f.blocks[lp.b1ID].termCond)
				if lp.latchSucc0Back {
					b1k.succ0, b1k.succ1 = hdrID, lp.e1ID
				} else {
					b1k.succ0, b1k.succ1 = lp.e1ID, hdrID
				}
				f.blocks[lp.e1ID].preds = append(f.blocks[lp.e1ID].preds, b1kID)
			}

			pl := &f.blocks[prevLatch]
			if lp.latchSucc0Back {
				pl.succ0 = hkID
			} else {
				pl.succ1 = hkID
			}

			for si := range splitAccs {
				sa := &splitAccs[si]
				nv := mapV(sa.backVal)
				if k%2 == 1 {
					sa.curB = nv
				} else {
					sa.curA = nv
				}
				sa.exitInputsA = append(sa.exitInputsA, irPhiInput{pred: latchK, val: sa.curA})
				sa.exitInputsB = append(sa.exitInputsB, irPhiInput{pred: latchK, val: sa.curB})
			}

			for pi := range existPatches {
				ep := &existPatches[pi]
				clonedPred := hkID
				if ep.origPred == lp.latchID {
					clonedPred = latchK
				}
				ep.inputs = append(ep.inputs, irPhiInput{pred: clonedPred, val: mapV(ep.origVal)})
			}
			for pi := range newExitPhis {
				np := &newExitPhis[pi]
				clonedPred := hkID
				if np.origPred == lp.latchID {
					clonedPred = latchK
				}
				ev := mapV(np.origVal)
				for si := range splitAccs {
					if splitAccs[si].exitPhiIdx == pi {
						ev = splitAccs[si].curA
						break
					}
				}
				np.inputs = append(np.inputs, irPhiInput{pred: clonedPred, val: ev})
			}

			for _, v := range inLoopDefList {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					curValEpoch[v] = curEp
					curValArr[v] = cloneValArr[v]
				}
			}
			prevLatch = latchK
		}

		prevExitPhiCount := len(f.blocks[lp.e1ID].phis)
		if useMergeBlk && len(splitAccs) > 0 {
			// Clear existPatches for splitAccs; we will route all loop exits through a dedicated mergeBlk.
			existPatches = nil
		}
		f.finalizeUnrolledLoopInBlks(lp, prevLatch, phis, curOf, existPatches, false, newExitPhis, clonedBlks, candBlks, &outUses)
		if clonedDomProxy == nil {
			clonedDomProxy = make(map[uint16]uint16, 16)
		}
		for cbid := range clonedBlks {
			clonedDomProxy[cbid] = hdrID
			outUses.recordBlockUses(f, cbid)
		}
		if len(splitAccs) > 0 {
			for si := range splitAccs {
				sa := &splitAccs[si]
				// Wire backedge of phiA -> curA and phiB -> curB.
				pA := &f.phis[f.nodes[sa.phiID].arg0]
				for k := uint16(0); k < pA.inCount; k++ {
					if f.phiInputs[pA.inStart+uint32(k)].pred == prevLatch {
						f.phiInputs[pA.inStart+uint32(k)].val = sa.curA
					}
				}
				pB := &f.phis[f.nodes[sa.phiB].arg0]
				for k := uint16(0); k < pB.inCount; k++ {
					if f.phiInputs[pB.inStart+uint32(k)].pred == lp.latchID {
						f.phiInputs[pB.inStart+uint32(k)].pred = prevLatch
						f.phiInputs[pB.inStart+uint32(k)].val = sa.curB
					}
				}
				if useMergeBlk && sa.existPhiNID != railIRNoVal {
					// Create mergeBlk: all loop exits (hdrID + cloned latches) -> mergeBlk -> lp.e1ID.
					mergeBlkID := uint16(len(f.blocks))
					mPreds := irArenaCap[uint16](f.arena, len(sa.exitInputsA))
					for _, inp := range sa.exitInputsA {
						mPreds = append(mPreds, inp.pred)
						pb := &f.blocks[inp.pred]
						if pb.succ0 == lp.e1ID {
							pb.succ0 = mergeBlkID
						}
						if pb.succ1 == lp.e1ID {
							pb.succ1 = mergeBlkID
						}
					}
					// Update lp.e1ID.preds: remove hdrID + cloned latches, add mergeBlkID.
					eb := &f.blocks[lp.e1ID]
					newEPreds := irArenaCap[uint16](f.arena, len(eb.preds))
					for _, p := range eb.preds {
						if p == hdrID || clonedBlks[p] {
							continue
						}
						newEPreds = append(newEPreds, p)
					}
					newEPreds = append(newEPreds, mergeBlkID)
					eb.preds = newEPreds

					f.blocks = append(f.blocks, irBlock{
						id: mergeBlkID, loopDepth: f.blocks[lp.e1ID].loopDepth,
						loopEndBlk: railIRNoBlock, term: irTermJump,
						succ0: lp.e1ID, succ1: railIRNoBlock, termCond: railIRNoVal,
						preds: mPreds,
					})
					// Emit exitPhiA, exitPhiB, and mergeID = op(exitPhiA, exitPhiB) in mergeBlk.
					inStartA := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsA...)
					paIdx := uint16(len(f.phis))
					exitPhiA := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiA, block: mergeBlkID, inStart: inStartA, inCount: uint16(len(sa.exitInputsA)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: paIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					inStartB := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.phis))
					exitPhiB := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiB, block: mergeBlkID, inStart: inStartB, inCount: uint16(len(sa.exitInputsB)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: pbIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[mergeBlkID].phis = append(f.blocks[mergeBlkID].phis, exitPhiA, exitPhiB)

					mergeID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: sa.op, typ: sa.typ, arg0: exitPhiA, arg1: exitPhiB, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[mergeBlkID].nodes = append(f.blocks[mergeBlkID].nodes, mergeID)

					// Patch existPhiNID in lp.e1ID: replace (pred: hdrID, val: up.backVal) with (pred: mergeBlkID, val: mergeID).
					ep := &f.phis[f.nodes[sa.existPhiNID].arg0]
					for k := uint16(0); k < ep.inCount; k++ {
						if f.phiInputs[ep.inStart+uint32(k)].pred == hdrID {
							f.phiInputs[ep.inStart+uint32(k)].pred = mergeBlkID
							f.phiInputs[ep.inStart+uint32(k)].val = mergeID
						}
					}
					clonedDomProxy[mergeBlkID] = hdrID
					outUses.recordBlockUses(f, mergeBlkID)
					outUses.addExtra(mergeID, lp.e1ID)
					continue
				}
				if sa.exitPhiIdx >= 0 {
					// Find exitPhiA created by finalizeUnrolledLoop in lp.e1ID.
					exitPhiA := f.blocks[lp.e1ID].phis[prevExitPhiCount+sa.exitPhiIdx]
					inStart := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.phis))
					exitPhiB := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiB, block: lp.e1ID, inStart: inStart, inCount: uint16(len(sa.exitInputsB)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: pbIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: lp.e1ID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[lp.e1ID].phis = append(f.blocks[lp.e1ID].phis, exitPhiB)

					mergeID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: sa.op, typ: sa.typ, arg0: exitPhiA, arg1: exitPhiB, arg2: railIRNoVal,
						block: lp.e1ID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					eb := &f.blocks[lp.e1ID]
					eb.nodes = append(eb.nodes, 0)
					copy(eb.nodes[1:], eb.nodes[:len(eb.nodes)-1])
					eb.nodes[0] = mergeID

					// Rewrite all uses of exitPhiA (except mergeID itself) to mergeID.
					for _, bid := range candBlks {
						remapMerge := func(v uint16) uint16 {
							if v == exitPhiA {
								outUses.addExtra(mergeID, bid)
								return mergeID
							}
							return v
						}
						b := &f.blocks[bid]
						if b.termCond == exitPhiA {
							b.termCond = mergeID
							outUses.addExtra(mergeID, bid)
						}
						for _, pnid := range b.phis {
							if f.nodes[pnid].dead {
								continue
							}
							pd := &f.phis[f.nodes[pnid].arg0]
							for k := uint16(0); k < pd.inCount; k++ {
								if f.phiInputs[pd.inStart+uint32(k)].val == exitPhiA {
									f.phiInputs[pd.inStart+uint32(k)].val = mergeID
									outUses.addExtra(mergeID, bid)
								}
							}
						}
						for _, nid := range b.nodes {
							if nid == mergeID || f.nodes[nid].dead {
								continue
							}
							f.remapNodeArgs(&f.nodes[nid], remapMerge)
						}
					}
				}
			}
		}
		f.tmpArena.Rewind(uMapMark)
		for len(rpoIdx) < len(f.blocks) {
			rpoIdx = append(rpoIdx, rpoIdx[hdrID])
		}
		unrolledAny = true
	}
	if unrolledAny {
		f.computeRPO()
	}
	return unrolledAny
}

// scheduleTermCondEarly hoists the pure dependency cone of a loop block's
// branch condition ahead of independent pure instructions in the same block.
// Because a downward-closed pure dependency cone has no dependencies on nodes
// outside the cone, moving it before independent pure work is always valid and
// hides branch-condition latency (e.g. SIMD bitmask reductions) behind sibling work.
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
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
			irGCV6AsNonNull, irGCV6RefCast, irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6BoundsCheck,
			irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ArrayLen:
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
			switch nd.op {
			case irSelect, irV128Ternary:
				markCone(nd.arg0)
				markCone(nd.arg1)
				markCone(nd.arg2)
			case irLoad:
				markCone(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					markCone(nd.arg2)
				}
			case irCall, irCallIndirect, irStore, irMemCopy, irMemFill, irMemGrow, irGlobalGet, irGlobalSet, irMemSize, irHostConstBase, irConstV128, irConstI32, irConstI64, irConstF32, irConstF64, irReloadGap, irUnreachable, irNop:
			case irCopy, irHostBase, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
				irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary:
				markCone(nd.arg0)
			default:
				markCone(nd.arg0)
				markCone(nd.arg1)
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
			// The compare may only be held to the end of the block when no
			// other node in this block consumes it; otherwise a use would be
			// scheduled before its definition.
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
		reordered := make([]uint16, 0, len(b.nodes)-tailStart)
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
	}
}

// promotePrivateGlobals promotes dead-on-entry single-function private globals in
// leaf functions into pure SSA values and Phis, eliminating redundant global memory
// traffic and unlocking if-conversion on branches that return struct values via
// module-private scratch globals.
func (f *irFunc) promotePrivateGlobals(funcIdx int, privateGlobalOwner []int32, modGlobals []moduleGlobalPin) bool {
	if f.hasAnyCall || len(privateGlobalOwner) == 0 || funcIdx < 0 || len(f.rpo) == 0 {
		return false
	}
	isPinned := func(g uint32) bool {
		for _, mg := range modGlobals {
			if mg.global == g {
				return true
			}
		}
		return false
	}
	var cands []uint32
	var candTyps []machineType
	seen := make(map[uint32]int, 8)
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irGlobalGet && nd.op != irGlobalSet) {
				continue
			}
			g := nd.imm32
			if int(g) >= len(privateGlobalOwner) || privateGlobalOwner[g] != int32(funcIdx) || isPinned(g) {
				continue
			}
			var t machineType
			if nd.op == irGlobalGet {
				t = nd.typ
			} else if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
				t = f.nodes[nd.arg0].typ
			} else {
				continue
			}
			if idx, ok := seen[g]; ok {
				if candTyps[idx] != t {
					candTyps[idx] = mtNone
				}
			} else if len(cands) < 16 {
				seen[g] = len(cands)
				cands = append(cands, g)
				candTyps = append(candTyps, t)
			}
		}
	}
	if len(cands) == 0 {
		return false
	}
	nBlks := len(f.blocks)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	inRPO := irArenaMake[bool](f.tmpArena, nBlks)
	for _, bid := range f.rpo {
		inRPO[bid] = true
	}
	hasSet := irArenaMake[bool](f.tmpArena, nBlks)
	defIn := irArenaMake[bool](f.tmpArena, nBlks)
	defOut := irArenaMake[bool](f.tmpArena, nBlks)
	lastDef := irArenaMake[uint16](f.tmpArena, nBlks)
	inVal := irArenaMake[uint16](f.tmpArena, nBlks)
	usedRec := irArenaMake[bool](f.tmpArena, nBlks)
	var remap map[uint16]uint16
	promoted := false

	for ci, g := range cands {
		gTyp := candTyps[ci]
		if gTyp != mtI32 && gTyp != mtI64 && gTyp != mtF32 && gTyp != mtF64 {
			continue
		}
		if len(f.nodes)+nBlks >= int(railIRNoVal) || len(f.phis)+nBlks >= 65500 {
			break
		}
		clear(hasSet)
		clear(defIn)
		clear(defOut)
		anySet := false
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					hasSet[bid] = true
					anySet = true
				}
			}
		}
		if !anySet {
			continue
		}
		// Forward must-def fixed point: defIn[b] is true iff every path from
		// entry (block 0) to b writes global g before entering b.
		for _, bid := range f.rpo {
			if bid != 0 {
				defIn[bid] = true
				defOut[bid] = true
			} else {
				defIn[bid] = false
				defOut[bid] = hasSet[bid]
			}
		}
		for changed := true; changed; {
			changed = false
			for _, bid := range f.rpo {
				if bid == 0 {
					continue
				}
				b := &f.blocks[bid]
				allDef := true
				reachPreds := 0
				for _, p := range b.preds {
					if !inRPO[p] {
						continue
					}
					reachPreds++
					if !defOut[p] {
						allDef = false
						break
					}
				}
				if reachPreds == 0 {
					allDef = false
				}
				out := allDef || hasSet[bid]
				if defIn[bid] != allDef || defOut[bid] != out {
					defIn[bid] = allDef
					defOut[bid] = out
					changed = true
				}
			}
		}
		// Verify g is dead-on-entry: every irGlobalGet(g) must be preceded by a
		// write on all paths from entry.
		deadOnEntry := true
		for _, bid := range f.rpo {
			defined := defIn[bid]
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irGlobalGet && nd.imm32 == g {
					if !defined {
						deadOnEntry = false
						break
					}
				} else if nd.op == irGlobalSet && nd.imm32 == g {
					defined = true
				}
			}
			if !deadOnEntry {
				break
			}
		}
		if !deadOnEntry {
			continue
		}

		baseNodes := len(f.nodes)
		basePhis := len(f.phis)
		basePhiInputs := len(f.phiInputs)
		var addedPhiBlks []uint16
		// Record last definition per block and construct minimal SSA Phis lazily.
		for i := range lastDef {
			lastDef[i] = railIRNoVal
			inVal[i] = railIRNoVal
			usedRec[i] = false
		}
		for _, bid := range f.rpo {
			cur := uint16(railIRNoVal)
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					cur = nd.arg0
				}
			}
			lastDef[bid] = cur
		}
		var readBefore func(bid uint16) uint16
		readAtEnd := func(bid uint16) uint16 {
			if lastDef[bid] != railIRNoVal {
				return lastDef[bid]
			}
			return readBefore(bid)
		}
		readBefore = func(bid uint16) uint16 {
			if inVal[bid] != railIRNoVal {
				usedRec[bid] = true
				return inVal[bid]
			}
			b := &f.blocks[bid]
			var rpreds [8]uint16
			rp := rpreds[:0]
			for _, p := range b.preds {
				if inRPO[p] {
					rp = append(rp, p)
				}
			}
			if len(rp) == 1 {
				v := readAtEnd(rp[0])
				inVal[bid] = v
				return v
			}
			if len(rp) == 0 || len(f.nodes)+1 >= int(railIRNoVal) || len(f.phis)+1 >= 65500 {
				return railIRNoVal
			}
			phiIdx := uint16(len(f.phis))
			phiNodeID := uint16(len(f.nodes))
			f.phis = append(f.phis, irPhiDesc{valID: phiNodeID, local: 0xFFFF, typ: gTyp, block: bid})
			f.nodes = append(f.nodes, irNode{
				op: irPhi, typ: gTyp, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			inVal[bid] = phiNodeID
			inputs := make([]irPhiInput, len(rp))
			same := uint16(railIRNoVal)
			allSame := true
			for i, p := range rp {
				v := readAtEnd(p)
				if v == railIRNoVal {
					f.nodes[phiNodeID].dead = true
					return railIRNoVal
				}
				inputs[i] = irPhiInput{pred: p, val: v}
				if v == phiNodeID {
					continue
				}
				if same == railIRNoVal {
					same = v
				} else if same != v {
					allSame = false
				}
			}
			if allSame && same != railIRNoVal && !usedRec[bid] {
				f.nodes[phiNodeID].dead = true
				inVal[bid] = same
				return same
			}
			start := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs, inputs...)
			f.phis[phiIdx].inStart = start
			f.phis[phiIdx].inCount = uint16(len(inputs))
			f.phis[phiIdx].inCap = uint16(len(inputs))
			f.blocks[bid].phis = append(f.blocks[bid].phis, phiNodeID)
			addedPhiBlks = append(addedPhiBlks, bid)
			return phiNodeID
		}

		// Collect get -> SSA value remappings; abort this global only if capacity hit.
		var gRemap []struct{ from, to uint16 }
		okG := true
		for _, bid := range f.rpo {
			cur := uint16(railIRNoVal)
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irGlobalSet && nd.imm32 == g {
					cur = nd.arg0
				} else if nd.op == irGlobalGet && nd.imm32 == g {
					if cur == railIRNoVal {
						cur = readBefore(bid)
					}
					if cur == railIRNoVal {
						okG = false
						break
					}
					gRemap = append(gRemap, struct{ from, to uint16 }{nid, cur})
				}
			}
			if !okG {
				break
			}
		}
		if !okG {
			for i := len(addedPhiBlks) - 1; i >= 0; i-- {
				pb := &f.blocks[addedPhiBlks[i]]
				if len(pb.phis) > 0 {
					pb.phis = pb.phis[:len(pb.phis)-1]
				}
			}
			f.nodes = f.nodes[:baseNodes]
			f.phis = f.phis[:basePhis]
			f.phiInputs = f.phiInputs[:basePhiInputs]
			continue
		}
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					nd.op = irNop
					nd.arg0 = railIRNoVal
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					nd.imm32 = 0
					nd.dead = true
				}
			}
		}
		for _, pair := range gRemap {
			if remap == nil {
				remap = make(map[uint16]uint16, 16)
			}
			remap[pair.from] = pair.to
			f.nodes[pair.from].dead = true
		}
		promoted = true
	}

	if len(remap) > 0 {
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
	return promoted
}

// forwardLocalGlobals eliminates same-block redundant irGlobalGet instructions
// that follow an irGlobalSet or earlier irGlobalGet of the same global with no
// intervening write to that global (using exact calleeClobbers.writtenGlobals
// across direct calls), and propagates function-invariant entry globals.
func (f *irFunc) forwardLocalGlobals(calleeClobbers []calleeClobberSummary) {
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

// peepholeUmulh recognizes standard software 64x64->128-bit and 64x32->128-bit
// unsigned multiply idioms and rewrites the high 64-bit result to irI64Umulh
// (and matching low 64-bit reconstruction to irI64Mul). Subsequent runDCE deletes
// intermediate half-product nodes.
// peepholeDeMorgan applies De Morgan's laws and bitwise-NOT identities (i32 & i64):
//   - ~(~x)       -> x
//   - (~a) ^ (~b) -> a ^ b
//   - (~a) & (~b) -> ~(a | b)  (single-use NOTs; exposes outer NOT for BIC/ORN/EON)
//   - (~a) | (~b) -> ~(a & b)
//
// peepholePrefixXor recognizes both 64-bit 6-stage (`{1,2,4,8,16,32}`) and
// 32-bit 5-stage (`{1,2,4,8,16}`) XOR-prefix-sum chains in any shift order
// and replaces the final XOR with irPrefixXor (ARM64 PMULL by ~0) when
// FEAT_PMULL is available on the host CPU.
func (f *irFunc) peepholePrefixXor(allowPMULL bool) {
	if !allowPMULL {
		return
	}
	nNodes := len(f.nodes)
	if nNodes < 10 {
		return
	}
	const (
		wantMask64 = (uint64(1) << 1) | (uint64(1) << 2) | (uint64(1) << 4) | (uint64(1) << 8) | (uint64(1) << 16) | (uint64(1) << 32)
		wantMask32 = (uint64(1) << 1) | (uint64(1) << 2) | (uint64(1) << 4) | (uint64(1) << 8) | (uint64(1) << 16)
	)
	unwrapCopy := func(v uint16) uint16 {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irCopy && f.nodes[v].arg0 != railIRNoVal; hops++ {
			v = f.nodes[v].arg0
		}
		return v
	}
	matchXorShl := func(v uint16, is64 bool) (prev uint16, sh uint64, ok bool) {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, 0, false
		}
		nd := &f.nodes[v]
		xorOp, shlOp, constOp := irI32Xor, irI32Shl, irConstI32
		shMask := uint64(31)
		if is64 {
			xorOp, shlOp, constOp = irI64Xor, irI64Shl, irConstI64
			shMask = 63
		}
		if nd.dead || nd.op != xorOp || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return 0, 0, false
		}
		tryPair := func(base, shifted uint16) (uint64, bool) {
			base = unwrapCopy(base)
			shifted = unwrapCopy(shifted)
			if int(shifted) >= nNodes {
				return 0, false
			}
			sn := &f.nodes[shifted]
			if sn.dead || sn.op != shlOp || unwrapCopy(sn.arg0) != base || sn.arg1 == railIRNoVal || int(sn.arg1) >= nNodes {
				return 0, false
			}
			cn := &f.nodes[sn.arg1]
			if cn.op != constOp {
				return 0, false
			}
			s := cn.imm64 & shMask
			if s == 1 || s == 2 || s == 4 || s == 8 || s == 16 || (is64 && s == 32) {
				return s, true
			}
			return 0, false
		}
		if s, yes := tryPair(nd.arg0, nd.arg1); yes {
			return unwrapCopy(nd.arg0), s, true
		}
		if s, yes := tryPair(nd.arg1, nd.arg0); yes {
			return unwrapCopy(nd.arg1), s, true
		}
		return 0, 0, false
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI64Xor && nd.op != irI32Xor) {
				continue
			}
			is64 := nd.op == irI64Xor
			steps := 5
			wantMask := wantMask32
			if is64 {
				steps = 6
				wantMask = wantMask64
			}
			var seen uint64
			cur := nid
			ok := true
			for step := 0; step < steps; step++ {
				prev, sh, matched := matchXorShl(cur, is64)
				if !matched || (seen&(uint64(1)<<sh)) != 0 {
					ok = false
					break
				}
				seen |= uint64(1) << sh
				cur = prev
			}
			if ok && seen == wantMask && !f.nodes[cur].op.isConst() {
				nd.op = irPrefixXor
				nd.arg0 = cur
				nd.arg1 = railIRNoVal
			}
		}
	}
}

func (f *irFunc) peepholeDeMorgan() {
	nNodes := len(f.nodes)
	if nNodes < 4 || nNodes >= railIRMaxNodes-8 {
		return
	}
	// Fast pre-check: skip allocation/scan unless the function contains a bitwise NOT (`xor ..., -1`).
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
			if extra != nil {
				for _, v := range extra {
					inc(v)
				}
			} else {
				for i := 0; i < n; i++ {
					inc(args[i])
				}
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
				// Double-NOT cancellation: ~(~x) -> irCopy(x).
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
				// XOR of two NOTs: (~a) ^ (~b) -> a ^ b.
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
			// Insert innerOp(a, bVal) right before nid, and rewrite nid -> xorOp(innerID, -1).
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
			i++ // skip past newly inserted node
			nd = &f.nodes[nid]
			nd.op = xorOp
			nd.arg0 = innerID
			nd.arg1 = neg1
		}
	}
}

// tryIfConvertSemiDiamond converts semi-diamonds (head -> jumpArm -> M,
// head -> branchArm -> (Exit | M)) where one arm is a tiny pure update and the
// other arm is pure + a single exit/continuation branch.
func (f *irFunc) tryIfConvertSemiDiamond(
	headID, s0, s1 uint16,
	deadBlk []bool,
	hasLivePhi func(*irBlock) bool,
	isPureSpeculable func(*irNode) bool,
	isPureArm func(armID, mergeTarget uint16, allowRemat bool) (bool, int),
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
				return false // avoid duplicate pred edge headID -> mID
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
		// Ensure exitID does not already have headID as a pred (avoid duplicate pred edges).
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

		// Check if headCond (x == C1) and branchArm's select-cond (x == C2, C1 != C2)
		// are provably mutually exclusive so bCond already prevents exiting when jumpArm runs.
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
				// Unwrap irI32Eqz(select(...)) if present.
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
		// the merge adds speculative CSEL + edge-move cold stubs on both branches.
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

		// 1. Move pure nodes from jumpArm into head.
		for _, nid := range jb.nodes {
			if !f.nodes[nid].dead {
				f.nodes[nid].block = headID
				head.nodes = append(head.nodes, nid)
			}
		}
		jb.nodes = jb.nodes[:0]

		// When headCond and branchArm's inner compare are mutually exclusive,
		// reorder `select(vJump, select(vInnerT, vBase, innerCond), headCond)` into
		// `select(vInnerT, select(vJump, vBase, headCond), innerCond)` BEFORE moving
		// bb.nodes so headCond stays adjacent to its CINC/CSEL and innerCond stays
		// live in NZCV flags straight into the terminator CCMP.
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
						// Associative recurrence delta extraction (i32 and i64):
						// When `vT = x + K1`, `vInnerT = x + K2`, `vBase = x` (mutually exclusive
						// headCond & innerCond), factor out `x` into `x + select(K2, select(K1, 0, headCond), innerCond)`
						// so the loop-carried latency on `x` drops from 2-3 cycles to 1 cycle.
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
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: 0, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID})
							cK1 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: k1Bits, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID})
							cK2 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: constOp, typ: pnd.typ, imm64: k2Bits, remat: true, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID})
							d1 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{op: irSelect, typ: pnd.typ, arg0: cK1, arg1: c0, arg2: condID, block: headID})
							head.nodes = append(head.nodes, c0, cK1, cK2, d1)
							// Rewrite vF in place to d2 = select(K2, d1, innerCond).
							f.nodes[vF].arg0 = cK2
							f.nodes[vF].arg1 = d1
							var xNext uint16
							if onlyTwoPredsPreview {
								// Reuse pnid in-place as addOp(xBase, vF) to avoid an extra irCopy
								// that would interfere with xNext's loop-Phi register coalescing.
								f.phis[f.nodes[pnid].arg0].inCount = 0
								f.nodes[pnid] = irNode{op: addOp, typ: pnd.typ, arg0: xBase, arg1: vF, arg2: railIRNoVal, block: headID}
								xNext = pnid
								reorderedInPlace[pi] = true
							} else {
								xNext = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{op: addOp, typ: pnd.typ, arg0: xBase, arg1: vF, arg2: railIRNoVal, block: headID})
							}
							// In branchArm's exit select `select(oldSub, const, innerCond)`, when innerCond is true
							// `d2 == K2` so `xNext == xBase + K2 == oldSub`; substitute `oldSub -> xNext` so `oldSub` becomes dead.
							for _, bnid := range bb.nodes {
								bn := &f.nodes[bnid]
								if !bn.dead && bn.op == irSelect && bn.arg0 == oldSub && bn.arg2 == innerCond {
									bn.arg0 = xNext
								}
							}
							// Insert xNext right after vF inside bb.nodes so it precedes any exit select using it.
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

		// 2. Combine jumpArm and branchPredInM inputs for each live Phi in mBlk.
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
					})
					head.nodes = append(head.nodes, selID)
					combVal = selID
				}
				// Replace truePred entry with (headID, combVal) and drop falsePred entry.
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

		// 3. Build combined exit branch condition in head.
		newCond := bCondID
		if !mutuallyExclusive {
			var safeConst uint64
			if !exitIsBTrue {
				safeConst = 1 // non-zero goes to M (skip exit)
			} else {
				safeConst = 0 // zero goes to M (skip exit)
			}
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: safeConst, remat: true,
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID,
			})
			selID := uint16(len(f.nodes))
			arg0, arg1 := cID, bCondID
			if !jumpIsTrue {
				arg0, arg1 = bCondID, cID
			}
			f.nodes = append(f.nodes, irNode{
				op: irSelect, typ: mtI32,
				arg0: arg0, arg1: arg1, arg2: condID, block: headID,
			})
			head.nodes = append(head.nodes, cID, selID)
			newCond = selID
		}

		// 4. Update head terminator and retarget exitID pred/phis from branchArm -> headID.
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
