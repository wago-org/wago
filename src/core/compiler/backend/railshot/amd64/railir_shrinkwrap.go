// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "math/bits"

// fastShrinkWrapPlan describes a fast-path early-return prefix emitted BEFORE
// the function prologue (saving RSP frame, callee-saved registers, and stack
// fence check for fast-path returns such as refcount/allocator/cache hits).
type fastShrinkWrapPlan struct {
	fastBlk    []bool
	pureRetBlk []bool
	fastOrder  []uint16
	remapGP    [16]Reg // rCS -> rTmp (regNone if unmapped)
	remapFP    [16]Reg // rCS -> rTmp (regNone if unmapped)
	csGPList   []Reg
	csFPList   []Reg
}

func (e *irEmitter) planFastPathShrinkWrap() *fastShrinkWrapPlan {
	ir := e.ir
	f := e.f
	if e.wrapperABI || e.shrinkWrapCalls || f.interruptible || f.gcFrameRoots != nil {
		return nil
	}
	if !f.makesCalls && e.frameSize == 0 && f.calleeSaveBytes == 0 {
		return nil
	}
	if len(ir.rpo) < 2 || len(ir.rpo) > 512 || len(f.ft.Results) > 1 {
		return nil
	}
	if len(f.ft.Results) == 1 && mtOf(f.ft.Results[0]) == mtV128 {
		return nil
	}
	np := len(f.ft.Params)
	for i := 0; i < np; i++ {
		if mtOf(f.ft.Params[i]) == mtV128 {
			return nil
		}
	}

	nBlks := len(ir.blocks)
	entryBlk := ir.rpo[0]
	if ir.blocks[entryBlk].isLoopHdr || ir.blocks[entryBlk].term != irTermBranch {
		return nil
	}

	swMark := ir.tmpArena.Mark()
	defer ir.tmpArena.Rewind(swMark)
	predOff := irArenaMake[uint32](ir.tmpArena, nBlks+1)
	for _, bid := range ir.rpo {
		b := &ir.blocks[bid]
		switch b.term {
		case irTermJump:
			if b.succ0 != railIRNoBlock {
				predOff[b.succ0+1]++
			}
		case irTermBranch:
			if b.succ0 != railIRNoBlock {
				predOff[b.succ0+1]++
			}
			if b.succ1 != railIRNoBlock && b.succ1 != b.succ0 {
				predOff[b.succ1+1]++
			}
		case irTermBrTable:
			if b.succ0 != railIRNoBlock {
				predOff[b.succ0+1]++
			}
			for i := uint32(0); i < b.tableCount; i++ {
				t := ir.tableTargets[b.tableStart+i]
				predOff[t+1]++
			}
		}
	}
	if predOff[entryBlk+1] != 0 {
		return nil
	}
	for i := 1; i <= nBlks; i++ {
		predOff[i] += predOff[i-1]
	}
	predPool := irArenaMakeNoZero[uint16](ir.tmpArena, int(predOff[nBlks]))
	predCur := irArenaMakeNoZero[uint32](ir.tmpArena, nBlks)
	copy(predCur, predOff[:nBlks])
	for _, bid := range ir.rpo {
		b := &ir.blocks[bid]
		switch b.term {
		case irTermJump:
			if b.succ0 != railIRNoBlock {
				predPool[predCur[b.succ0]] = bid
				predCur[b.succ0]++
			}
		case irTermBranch:
			if b.succ0 != railIRNoBlock {
				predPool[predCur[b.succ0]] = bid
				predCur[b.succ0]++
			}
			if b.succ1 != railIRNoBlock && b.succ1 != b.succ0 {
				predPool[predCur[b.succ1]] = bid
				predCur[b.succ1]++
			}
		case irTermBrTable:
			if b.succ0 != railIRNoBlock {
				predPool[predCur[b.succ0]] = bid
				predCur[b.succ0]++
			}
			for i := uint32(0); i < b.tableCount; i++ {
				t := ir.tableTargets[b.tableStart+i]
				predPool[predCur[t]] = bid
				predCur[t]++
			}
		}
	}

	isScalarNonCallNode := func(nd *irNode) bool {
		if nd.dead || nd.op == irNop {
			return true
		}
		if nd.typ == mtV128 || nd.homeSlot >= 0 || e.nodeAltHome(nd).kind != irAltNone {
			return false
		}
		switch nd.op {
		case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irUnreachable, irSpillGap, irConstLUT32:
			return false
		}
		return true
	}

	valSPFree := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(ir.nodes) {
			return true
		}
		nd := &ir.nodes[v]
		if nd.dead {
			return true
		}
		if nd.typ == mtV128 || nd.homeSlot >= 0 || e.nodeAltHome(nd).kind != irAltNone {
			return false
		}
		if nd.physReg != regNone || nd.op.isConst() || nd.remat || e.fused[v] {
			return true
		}
		return false
	}

	pureRetBlk := irArenaMake[bool](ir.tmpArena, nBlks)
	for pass := 0; pass < 3; pass++ {
		changed := false
		for _, bid := range ir.rpo {
			if pureRetBlk[bid] || bid == entryBlk {
				continue
			}
			b := &ir.blocks[bid]
			if b.isLoopHdr {
				continue
			}
			isRet := b.term == irTermReturn
			isJumpRet := b.term == irTermJump && b.succ0 != railIRNoBlock && pureRetBlk[b.succ0]
			if !isRet && !isJumpRet {
				continue
			}
			ok := true
			liveOps := 0
			for _, nid := range b.nodes {
				nd := &ir.nodes[nid]
				if nd.dead || nd.op == irPhi || nd.op == irNop || nd.op.isConst() {
					if !nd.dead && nd.op == irPhi && (nd.homeSlot >= 0 || e.nodeAltHome(nd).kind != irAltNone) {
						ok = false
						break
					}
					continue
				}
				if !isScalarNonCallNode(nd) {
					ok = false
					break
				}
				if !valSPFree(nd.arg0) || !valSPFree(nd.arg1) {
					ok = false
					break
				}
				if (nd.op == irSelect || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0)) && !valSPFree(nd.arg2) {
					ok = false
					break
				}
				liveOps++
				if liveOps > 12 {
					ok = false
					break
				}
			}
			if ok && isRet && b.termCond != railIRNoVal && !valSPFree(b.termCond) {
				ok = false
			}
			if ok {
				pureRetBlk[bid] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	for i := 0; i < np; i++ {
		nid := uint16(i)
		if int(nid) < len(ir.nodes) && ir.nodes[nid].op == irParam && int(ir.nodes[nid].imm32) == i && !ir.nodes[nid].dead {
			nd := &ir.nodes[nid]
			if nd.homeSlot >= 0 || nd.physReg == regNone || e.nodeAltHome(nd).kind != irAltNone {
				return nil
			}
		}
	}

	fastBlk := irArenaMake[bool](ir.tmpArena, nBlks)
	var fastOrderBuf [6]uint16
	fastOrder := fastOrderBuf[:0]
	const maxFastBlks = 6
	for _, bid := range ir.rpo {
		if len(fastOrder) >= maxFastBlks {
			break
		}
		b := &ir.blocks[bid]
		if bid != entryBlk {
			pStart, pEnd := predOff[bid], predOff[bid+1]
			if b.isLoopHdr || pStart == pEnd || pureRetBlk[bid] || len(b.phis) != 0 {
				continue
			}
			allFast := true
			for pi := pStart; pi < pEnd; pi++ {
				if !fastBlk[predPool[pi]] {
					allFast = false
					break
				}
			}
			if !allFast {
				continue
			}
		}
		if b.term != irTermBranch && b.term != irTermJump && b.term != irTermReturn {
			if bid == entryBlk {
				return nil
			}
			continue
		}
		blkOK := true
		liveBlkOps := 0
		for _, nid := range b.nodes {
			nd := &ir.nodes[nid]
			if nd.dead || nd.op == irNop {
				continue
			}
			if !nd.op.isConst() && nd.op != irParam && nd.op != irPhi {
				liveBlkOps++
				if bid != entryBlk && liveBlkOps > 24 {
					blkOK = false
					break
				}
			}
			if !isScalarNonCallNode(nd) {
				blkOK = false
				break
			}
			if nd.op == irPhi {
				pd := &ir.phis[nd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if !valSPFree(ir.phiInputs[pd.inStart+uint32(k)].val) {
						blkOK = false
						break
					}
				}
			} else {
				if !valSPFree(nd.arg0) || !valSPFree(nd.arg1) {
					blkOK = false
				}
				if (nd.op == irSelect || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0)) && !valSPFree(nd.arg2) {
					blkOK = false
				}
			}
			if !blkOK {
				break
			}
		}
		if blkOK && (b.term == irTermBranch || b.term == irTermReturn) && b.termCond != railIRNoVal {
			if !valSPFree(b.termCond) {
				blkOK = false
			}
		}
		if !blkOK {
			if bid == entryBlk {
				return nil
			}
			continue
		}
		fastBlk[bid] = true
		fastOrder = append(fastOrder, bid)
	}
	if len(fastOrder) == 0 {
		return nil
	}

	var tailRetBlks []uint16
	tailRetSeen := make([]bool, nBlks)
	checkTailRetEdge := func(pred, retBid uint16) bool {
		curPred, cur := pred, retBid
		for hops := 0; hops < 4; hops++ {
			rb := &ir.blocks[cur]
			for _, pnid := range rb.phis {
				pnd := &ir.nodes[pnid]
				if pnd.dead {
					continue
				}
				if pnd.homeSlot >= 0 || pnd.physReg == regNone || e.nodeAltHome(pnd).kind != irAltNone {
					return false
				}
				pd := &ir.phis[pnd.arg0]
				found := false
				for k := uint16(0); k < pd.inCount; k++ {
					pi := ir.phiInputs[pd.inStart+uint32(k)]
					if pi.pred == curPred {
						if !valSPFree(pi.val) {
							return false
						}
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
			if !tailRetSeen[cur] {
				tailRetSeen[cur] = true
				tailRetBlks = append(tailRetBlks, cur)
			}
			if rb.term == irTermReturn {
				return true
			}
			if rb.term == irTermJump && rb.succ0 != railIRNoBlock && pureRetBlk[rb.succ0] {
				curPred, cur = cur, rb.succ0
				continue
			}
			return false
		}
		return false
	}

	fastRets := 0
	slowExits := 0
	for _, bid := range fastOrder {
		b := &ir.blocks[bid]
		checkEdge := func(succ uint16) bool {
			if succ == railIRNoBlock || fastBlk[succ] {
				return true
			}
			if pureRetBlk[succ] {
				if !checkTailRetEdge(bid, succ) {
					return false
				}
				fastRets++
				return true
			}
			slowExits++
			return true
		}
		switch b.term {
		case irTermReturn:
			fastRets++
		case irTermJump:
			if !checkEdge(b.succ0) {
				return nil
			}
		case irTermBranch:
			if !checkEdge(b.succ0) || !checkEdge(b.succ1) {
				return nil
			}
		}
	}
	if fastRets == 0 || slowExits == 0 || slowExits > 3 {
		return nil
	}

	var usedGP, usedFP regMask
	var csGP, csFP regMask
	recordVal := func(v uint16) {
		if v == railIRNoVal || int(v) >= len(ir.nodes) {
			return
		}
		nd := &ir.nodes[v]
		if nd.dead || nd.physReg == regNone {
			return
		}
		if nd.typ.isFloat() {
			if f.calleeSaveFP.has(nd.physReg) {
				csFP = csFP.add(nd.physReg)
			} else {
				usedFP = usedFP.add(nd.physReg)
			}
		} else {
			if f.calleeSaveGP.has(nd.physReg) {
				csGP = csGP.add(nd.physReg)
			} else {
				usedGP = usedGP.add(nd.physReg)
			}
		}
	}
	for i := 0; i < np; i++ {
		nid := uint16(i)
		if int(nid) < len(ir.nodes) && ir.nodes[nid].op == irParam && int(ir.nodes[nid].imm32) == i && !ir.nodes[nid].dead {
			recordVal(nid)
		}
	}
	for _, bid := range fastOrder {
		b := &ir.blocks[bid]
		for _, nid := range b.nodes {
			nd := &ir.nodes[nid]
			if nd.dead {
				continue
			}
			recordVal(nid)
			if nd.op != irPhi {
				recordVal(nd.arg0)
				recordVal(nd.arg1)
				if nd.op == irSelect || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
					recordVal(nd.arg2)
				}
			}
		}
		if b.term == irTermBranch || b.term == irTermReturn {
			recordVal(b.termCond)
		}
	}
	for _, bid := range tailRetBlks {
		b := &ir.blocks[bid]
		for _, nid := range b.nodes {
			nd := &ir.nodes[nid]
			if nd.dead {
				continue
			}
			recordVal(nid)
			if nd.op != irPhi {
				recordVal(nd.arg0)
				recordVal(nd.arg1)
				if nd.op == irSelect || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
					recordVal(nd.arg2)
				}
			}
		}
		if b.term == irTermReturn {
			recordVal(b.termCond)
		}
	}

	fastBlkOut := make([]bool, nBlks)
	copy(fastBlkOut, fastBlk)
	pureRetOut := make([]bool, nBlks)
	copy(pureRetOut, pureRetBlk)
	fastOrderOut := make([]uint16, len(fastOrder))
	copy(fastOrderOut, fastOrder)
	plan := &fastShrinkWrapPlan{
		fastBlk:    fastBlkOut,
		pureRetBlk: pureRetOut,
		fastOrder:  fastOrderOut,
	}
	for i := range plan.remapGP {
		plan.remapGP[i] = regNone
		plan.remapFP[i] = regNone
	}
	callerGPPool := []Reg{RCX, RSI, RDI, R8, R9, R10, R11}
	callerFPPool := []Reg{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

	for m := csGP; m != 0; m &= m - 1 {
		rCS := Reg(bits.TrailingZeros32(uint32(m)))
		pick := regNone
		for _, cand := range callerGPPool {
			if !f.reserved.has(cand) && !f.calleeSavedGPMask.has(cand) && !f.calleeSaveGP.has(cand) && !usedGP.has(cand) {
				pick = cand
				break
			}
		}
		if pick == regNone {
			return nil
		}
		usedGP = usedGP.add(pick)
		plan.remapGP[rCS] = pick
		plan.csGPList = append(plan.csGPList, rCS)
	}
	for m := csFP; m != 0; m &= m - 1 {
		rCS := Reg(bits.TrailingZeros32(uint32(m)))
		pick := regNone
		for _, cand := range callerFPPool {
			if !f.calleeSavedFPMask.has(cand) && !f.calleeSaveFP.has(cand) && !usedFP.has(cand) {
				pick = cand
				break
			}
		}
		if pick == regNone {
			return nil
		}
		usedFP = usedFP.add(pick)
		plan.remapFP[rCS] = pick
		plan.csFPList = append(plan.csFPList, rCS)
	}

	return plan
}

func (e *irEmitter) emitFastPathShrinkWrap(sw *fastShrinkWrapPlan, emitPrologue func()) {
	ir := e.ir
	f := e.f
	a := f.a
	np := len(f.ft.Params)
	rN := len(f.ft.Results)

	type savedReg struct {
		nid uint16
		reg Reg
	}
	var saved []savedReg
	if len(sw.csGPList) > 0 || len(sw.csFPList) > 0 {
		for i := range ir.nodes {
			nd := &ir.nodes[i]
			if nd.dead || nd.physReg == regNone {
				continue
			}
			if nd.typ.isFloat() {
				if tr := sw.remapFP[nd.physReg]; tr != regNone {
					saved = append(saved, savedReg{uint16(i), nd.physReg})
					nd.physReg = tr
				}
			} else {
				if tr := sw.remapGP[nd.physReg]; tr != regNone {
					saved = append(saved, savedReg{uint16(i), nd.physReg})
					nd.physReg = tr
				}
			}
		}
	}

	f.entryTrapEnd = a.Len()
	{
		var pGPBuf, pFPBuf [8]irParMove
		pGP, pFP := pGPBuf[:0], pFPBuf[:0]
		gpIdx, fpIdx := 0, 0
		for i := 0; i < np; i++ {
			mt := mtOf(f.ft.Params[i])
			nid := uint16(i)
			if int(nid) < len(ir.nodes) && ir.nodes[nid].op == irParam && int(ir.nodes[nid].imm32) == i && !ir.nodes[nid].dead {
				dst := e.valLoc(nid)
				if mt.isFloat() {
					pFP = append(pFP, irParMove{dst: dst, src: irMoveLoc{kind: irLocReg, reg: fpArgRegs[fpIdx], typ: mt}})
				} else {
					pGP = append(pGP, irParMove{dst: dst, src: irMoveLoc{kind: irLocReg, reg: intArgRegs[gpIdx], typ: mt}})
				}
			}
			if mt.isFloat() {
				fpIdx++
			} else {
				gpIdx++
			}
		}
		e.emitParallelMoves(pFP, true, 0)
		e.emitParallelMoves(pGP, false, RAX)
		for i := 0; i < ir.nParams; i++ {
			nd := &ir.nodes[i]
			if !nd.dead && nd.op == irParam && nd.typ == mtI32 && nd.physReg != regNone {
				a.MovRegReg32(nd.physReg, nd.physReg)
			}
		}
	}

	type fastRetStub struct {
		pred   uint16
		retBid uint16
		patches []int
	}
	type slowStub struct {
		pred    uint16
		succ    uint16
		patches []int
	}
	var fastRetStubs []fastRetStub
	var slowStubs []slowStub
	addFastRet := func(pred, retBid uint16, patch int) {
		for i := range fastRetStubs {
			if fastRetStubs[i].pred == pred && fastRetStubs[i].retBid == retBid {
				fastRetStubs[i].patches = append(fastRetStubs[i].patches, patch)
				return
			}
		}
		fastRetStubs = append(fastRetStubs, fastRetStub{pred: pred, retBid: retBid, patches: []int{patch}})
	}
	addSlowStub := func(pred, succ uint16, patch int) {
		for i := range slowStubs {
			if slowStubs[i].pred == pred && slowStubs[i].succ == succ {
				slowStubs[i].patches = append(slowStubs[i].patches, patch)
				return
			}
		}
		slowStubs = append(slowStubs, slowStub{pred: pred, succ: succ, patches: []int{patch}})
	}

	resetScratch := func() {
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.xmm0Val = railIRNoVal
		e.xmm1Val = railIRNoVal
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		e.rdxGlobalsValid = false
	}

	emitFastRetVal := func(v uint16) {
		if rN == 1 && v != railIRNoVal {
			rv := &ir.nodes[v]
			if rv.typ.isFloat() {
				r := e.loadFP(v, 0)
				if r != 0 {
					e.emitFMov(0, r, rv.typ == mtF64)
				}
			} else {
				r := e.loadGP(v, RAX)
				if r != RAX {
					if rv.typ == mtI64 {
						a.MovReg64(RAX, r)
					} else {
						a.MovRegReg32(RAX, r)
					}
				}
			}
		}
		a.Ret()
	}

	emitTailRetChain := func(pred, retBid uint16) {
		curPred, cur := pred, retBid
		for hops := 0; hops < 4; hops++ {
			e.emitEdgeMoves(curPred, cur)
			rb := &ir.blocks[cur]
			for _, nid := range rb.nodes {
				nd := &ir.nodes[nid]
				if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
					continue
				}
				e.curEmitNode = nid
				e.skipSpillStore = false
				e.emitNode(nid)
			}
			if rb.term == irTermReturn {
				emitFastRetVal(rb.termCond)
				return
			}
			curPred, cur = cur, rb.succ0
		}
	}

	for fi, bid := range sw.fastOrder {
		b := &ir.blocks[bid]
		b.codeOff = a.Len()
		b.loopScalarOff = -1
		resetScratch()
		for _, nid := range b.nodes {
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || e.fused[nid] || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			e.curEmitNode = nid
			e.skipSpillStore = false
			e.emitNode(nid)
		}

		nextFast := railIRNoBlock
		if fi+1 < len(sw.fastOrder) {
			nextFast = sw.fastOrder[fi+1]
		}

		switch b.term {
		case irTermReturn:
			emitFastRetVal(b.termCond)

		case irTermJump:
			if sw.pureRetBlk[b.succ0] {
				emitTailRetChain(bid, b.succ0)
			} else if sw.fastBlk[b.succ0] {
				e.emitEdgeMoves(bid, b.succ0)
				if b.succ0 != nextFast {
					e.branchPatches = append(e.branchPatches, irBranchPatch{
						at: a.JmpPlaceholder(), target: b.succ0, stubIdx: -1,
					})
				}
			} else {
				addSlowStub(bid, b.succ0, a.JmpPlaceholder())
			}

		case irTermBranch:
			var trueCC Cond
			if b.termOvf {
				trueCC = condO
			} else if e.fused[b.termCond] {
				cn := &ir.nodes[b.termCond]
				if (cn.op == irI32And || cn.op == irI32Or) && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && e.fused[cn.arg0] && e.fused[cn.arg1] {
					cc0 := e.emitIntCompareToFlags(cn.arg0)
					if cn.op == irI32And {
						at0 := a.JccPlaceholder(invertCond(cc0))
						if sw.pureRetBlk[b.succ1] {
							addFastRet(bid, b.succ1, at0)
						} else if sw.fastBlk[b.succ1] {
							e.branchPatches = append(e.branchPatches, irBranchPatch{at: at0, target: b.succ1, stubIdx: -1})
						} else {
							addSlowStub(bid, b.succ1, at0)
						}
					} else {
						at0 := a.JccPlaceholder(cc0)
						if sw.pureRetBlk[b.succ0] {
							addFastRet(bid, b.succ0, at0)
						} else if sw.fastBlk[b.succ0] {
							e.branchPatches = append(e.branchPatches, irBranchPatch{at: at0, target: b.succ0, stubIdx: -1})
						} else {
							addSlowStub(bid, b.succ0, at0)
						}
					}
					trueCC = e.emitIntCompareToFlags(cn.arg1)
				} else {
					trueCC = e.emitIntCompareToFlags(b.termCond)
				}
			} else if e.cmpFlagVal == b.termCond {
				trueCC = e.cmpFlagCC
			} else {
				if e.zfVal != b.termCond || e.zfWidth {
					rc := e.loadGP(b.termCond, RAX)
					a.TestSelf(rc, false)
				}
				trueCC = condNE
			}

			invert := b.succ0 == nextFast && b.succ1 != nextFast
			takenTgt, fallTgt := b.succ0, b.succ1
			cc := trueCC
			if invert {
				takenTgt, fallTgt = b.succ1, b.succ0
				cc = invertCond(trueCC)
			}
			at := a.JccPlaceholder(cc)
			if sw.pureRetBlk[takenTgt] {
				addFastRet(bid, takenTgt, at)
			} else if sw.fastBlk[takenTgt] {
				e.branchPatches = append(e.branchPatches, irBranchPatch{at: at, target: takenTgt, stubIdx: -1})
			} else {
				addSlowStub(bid, takenTgt, at)
			}

			if sw.pureRetBlk[fallTgt] {
				emitTailRetChain(bid, fallTgt)
			} else if sw.fastBlk[fallTgt] {
				if fallTgt != nextFast {
					e.branchPatches = append(e.branchPatches, irBranchPatch{at: a.JmpPlaceholder(), target: fallTgt, stubIdx: -1})
				}
			} else {
				addSlowStub(bid, fallTgt, a.JmpPlaceholder())
			}
		}
	}

	for i := range fastRetStubs {
		st := &fastRetStubs[i]
		off := a.Len()
		for _, p := range st.patches {
			a.PatchRel32(p, off)
		}
		resetScratch()
		emitTailRetChain(st.pred, st.retBid)
	}

	for _, sr := range saved {
		ir.nodes[sr.nid].physReg = sr.reg
	}
	for _, rCS := range sw.csGPList {
		e.extraClobberGP = e.extraClobberGP.add(sw.remapGP[rCS])
	}
	for _, rCS := range sw.csFPList {
		e.extraClobberFP = e.extraClobberFP.add(sw.remapFP[rCS])
	}

	for i := range slowStubs {
		st := &slowStubs[i]
		off := a.Len()
		for _, p := range st.patches {
			a.PatchRel32(p, off)
		}
		resetScratch()
		emitPrologue()
		for _, rCS := range sw.csGPList {
			a.MovReg64(rCS, sw.remapGP[rCS])
		}
		for _, rCS := range sw.csFPList {
			e.emitFMov(rCS, sw.remapFP[rCS], true)
		}
		e.emitEdgeMoves(st.pred, st.succ)
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: a.JmpPlaceholder(), target: st.succ, stubIdx: -1,
		})
	}
	resetScratch()
}
