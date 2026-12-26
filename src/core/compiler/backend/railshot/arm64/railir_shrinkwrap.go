// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// fastShrinkWrapPlan describes a fast-path early-return prefix emitted BEFORE
// the function prologue (saving FP/LR, SP frame, callee-saved registers, and
// stack fence check for fast-path returns such as refcount/allocator/cache hits).
type fastShrinkWrapPlan struct {
	fastBlk    []bool
	pureRetBlk []bool
	fastOrder  []uint16
	remapGP    [32]Reg // rCS -> rTmp (regNone if unmapped)
	remapFP    [32]Reg // rCS -> rTmp (regNone if unmapped)
	csGPList   []Reg
	csFPList   []Reg
}

func (e *irEmitter) planFastPathShrinkWrap(hasRefBarrier bool) *fastShrinkWrapPlan {
	ir := e.ir
	f := e.f
	if e.wrapperABI || e.shrinkWrapCalls || f.interruptible || ir.hasGCAlloc || hasRefBarrier || f.gcFrameRoots != nil {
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
	// Build exact incoming-edge CSR from the threaded RPO CFG (zero Go heap).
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

	// Identify small SP-free non-call tail return blocks (including pure Phi/const
	// return blocks and short epilogue tails like allocator header-init + return).
	isScalarNonCallNode := func(nid uint16, nd *irNode) bool {
		if nd.dead || nd.op == irNop {
			return true
		}
		if nd.typ == mtV128 || nd.homeSlot != railIRNoSlot || e.ir.hasNodeHome(nid) {
			return false
		}
		if nd.op != irStore && nd.op != irGlobalSet && nd.physReg == regNone && !nd.op.isConst() && !nd.remat && !e.fused[nid] && nd.op != irPhi {
			return false
		}
		switch nd.op {
		case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irUnreachable,
			irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6BoundsCheck,
			irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ElemAddr,
			irGCV6RefTest, irGCV6RefCast, irGCV6TypeHeader,
			irGCV6StructAlloc, irGCV6ArrayAlloc, irGCV6RefFunc,
			irConstV128, irV128Unary, irV128Binary, irV128Ternary, irConstLUT32:
			return false
		}
		return true
	}

	// Helper to check whether a node's operands/result are SP-free and scalar.
	valSPFree := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(ir.nodes) {
			return true
		}
		nd := &ir.nodes[v]
		if nd.dead {
			return true
		}
		if nd.typ == mtV128 || nd.homeSlot != railIRNoSlot || e.ir.hasNodeHome(v) {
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
					if !nd.dead && nd.op == irPhi && nd.homeSlot != railIRNoSlot {
						ok = false
						break
					}
					continue
				}
				if !isScalarNonCallNode(nid, nd) {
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

	// Check all live irParam nodes are SP-free (in registers).
	for i := 0; i < np; i++ {
		nid := uint16(i)
		if int(nid) < len(ir.nodes) && ir.nodes[nid].op == irParam && int(ir.nodes[nid].imm32) == i && !ir.nodes[nid].dead {
			nd := &ir.nodes[nid]
			if nd.homeSlot != railIRNoSlot || nd.physReg == regNone {
				return nil
			}
		}
	}

	// Grow acyclic fast-path prefix rooted at entryBlk.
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
			if !isScalarNonCallNode(nid, nd) {
				blkOK = false
				break
			}
			switch nd.op {
			case irPhi:
				pd := &ir.phis[nd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if !valSPFree(ir.phiInputs[pd.inStart+uint32(k)].val) {
						blkOK = false
						break
					}
				}
			default:
				if !valSPFree(nd.arg0) || !valSPFree(nd.arg1) {
					blkOK = false
				}
				if (nd.op == irSelect || (nd.op == irLoad && nd.sub&irMemConstBaseFlag != 0) || (nd.op == irStore && nd.sub&irMemConstBaseFlag != 0)) && !valSPFree(nd.arg2) {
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

	// Validate and collect registers from a tail return chain (pred -> retBid -> ... -> irTermReturn).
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
				if pnd.homeSlot != railIRNoSlot || pnd.physReg == regNone {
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

	// Count fast returns and slow exits.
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

	// Collect all GP/FP registers used in fastBlk (plus all live irParams).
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
		if irIsFPBank(nd.typ) {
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
			if nd.op == irPhi {
				pd := &ir.phis[nd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					recordVal(ir.phiInputs[pd.inStart+uint32(k)].val)
				}
			} else {
				recordVal(nd.arg0)
				recordVal(nd.arg1)
				if nd.op == irSelect || (nd.op == irLoad && nd.sub&irMemConstBaseFlag != 0) || (nd.op == irStore && nd.sub&irMemConstBaseFlag != 0) {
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

	// Map every callee-saved register used in fastBlk to a free caller-saved register.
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
	callerGPPool := []Reg{X9, X10, X11, X12, X13, X14, X15, X2, X3, X4, X5, X6, X7, X8, X0}
	callerFPPool := []Reg{2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 0}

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

// emitFastPathShrinkWrap emits the prologue-free fast-path prefix, fast return
// stubs, and slow-entry prologue trampolines. After it returns, the main block
// loop simply skips blocks with sw.fastBlk[bid] == true.
func (e *irEmitter) emitFastPathShrinkWrap(sw *fastShrinkWrapPlan, emitPrologue func()) {
	ir := e.ir
	f := e.f
	a := f.a
	np := len(f.ft.Params)
	rN := len(f.ft.Results)

	// Temporarily remap callee-saved physRegs to their caller-saved temps.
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
			if irIsFPBank(nd.typ) {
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

	// Emit incoming register-ABI param moves into the (possibly remapped) locations.
	f.entryTrapEnd = a.Len()
	{
		var pGP, pFP []irParMove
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
		e.emitParallelMoves(pGP, false)
		e.emitParallelMoves(pFP, true)
	}

	type fastRetStub struct {
		pred   uint16
		retBid uint16
		brs    []irBranchPatch
	}
	type slowStub struct {
		pred uint16
		succ uint16
		brs  []irBranchPatch
	}
	var fastRetStubs []fastRetStub
	var slowStubs []slowStub
	addFastRet := func(pred, retBid uint16, bp irBranchPatch) {
		for i := range fastRetStubs {
			if fastRetStubs[i].pred == pred && fastRetStubs[i].retBid == retBid {
				fastRetStubs[i].brs = append(fastRetStubs[i].brs, bp)
				return
			}
		}
		fastRetStubs = append(fastRetStubs, fastRetStub{pred: pred, retBid: retBid, brs: []irBranchPatch{bp}})
	}
	addSlowStub := func(pred, succ uint16, bp irBranchPatch) {
		for i := range slowStubs {
			if slowStubs[i].pred == pred && slowStubs[i].succ == succ {
				slowStubs[i].brs = append(slowStubs[i].brs, bp)
				return
			}
		}
		slowStubs = append(slowStubs, slowStub{pred: pred, succ: succ, brs: []irBranchPatch{bp}})
	}

	emitFastRetVal := func(v uint16) {
		if rN == 1 && v != railIRNoVal {
			rv := &ir.nodes[v]
			if rv.typ.isFloat() {
				r := e.loadFP(v, 0)
				if r != 0 {
					a.FmovReg(0, r, rv.typ == mtF64)
				}
			} else {
				r := e.loadGP(v, X0)
				if r != X0 {
					if rv.typ == mtI64 {
						a.MovReg64(X0, r)
					} else {
						a.MovReg32(X0, r)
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
				if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
					continue
				}
				e.emitNode(nid)
			}
			if rb.term == irTermReturn {
				emitFastRetVal(rb.termCond)
				return
			}
			curPred, cur = cur, rb.succ0
		}
	}

	// Emit each block in fastOrder.
	for fi, bid := range sw.fastOrder {
		b := &ir.blocks[bid]
		b.codeOff = a.Len()
		if fi == 0 || len(b.preds) != 1 || e.lastFallthroughBlk != bid {
			e.clobberX16()
			e.clobberScratchGP()
			e.clobberScratchFP()
			e.clobberFlags()
		}
		for _, nid := range b.nodes {
			nd := &ir.nodes[nid]
			if nd.dead || nd.remat || e.fused[nid] || e.isSkipped(nid) || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			e.emitNode(nid)
		}

		e.lastFallthroughBlk = railIRNoBlock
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
						at: a.Branch(), target: b.succ0, isB19: false, stubIdx: -1,
					})
				} else {
					e.lastFallthroughBlk = nextFast
				}
			} else {
				addSlowStub(bid, b.succ0, irBranchPatch{at: a.Branch(), isB19: false})
			}

		case irTermBranch:
			// Prefer falling through to nextFast (if either succ0 or succ1 is nextFast).
			emitCond := func(invert bool) int {
				if b.termOvf {
					if invert {
						return a.Bcond(a64.CondVC)
					}
					return a.Bcond(a64.CondVS)
				}
				if e.flagsBoolValid && e.flagsBoolNode == b.termCond {
					cc := e.flagsBoolCond
					if invert {
						cc ^= 1
					}
					return a.Bcond(cc)
				}
				if e.fused[b.termCond] {
					cnd := &ir.nodes[b.termCond]
					arg0Fused := cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(e.fused) && e.fused[cnd.arg0]
					switch cnd.op {
					case irI32Eqz:
						if e.flagsBoolValid && e.flagsBoolNode == cnd.arg0 {
							cc := e.flagsBoolCond ^ 1
							if invert {
								cc ^= 1
							}
							return a.Bcond(cc)
						}
						if !arg0Fused {
							r := e.loadGP(cnd.arg0, X1)
							if invert {
								return a.Cbnz32(r)
							}
							return a.Cbz32(r)
						}
					case irI64Eqz:
						if !arg0Fused {
							r := e.loadGP(cnd.arg0, X1)
							if invert {
								return a.Cbnz64(r)
							}
							return a.Cbz64(r)
						}
					case irI32Eq:
						if !arg0Fused && ir.nodes[cnd.arg1].op == irConstI32 && ir.nodes[cnd.arg1].imm64 == 0 {
							r := e.loadGP(cnd.arg0, X1)
							if invert {
								return a.Cbnz32(r)
							}
							return a.Cbz32(r)
						}
					case irI32Ne:
						if !arg0Fused && ir.nodes[cnd.arg1].op == irConstI32 && ir.nodes[cnd.arg1].imm64 == 0 {
							r := e.loadGP(cnd.arg0, X1)
							if invert {
								return a.Cbz32(r)
							}
							return a.Cbnz32(r)
						}
					}
					cc := e.emitCompareToFlags(b.termCond)
					if invert {
						cc ^= 1
					}
					return a.Bcond(cc)
				}
				r := e.loadGP(b.termCond, X1)
				if invert {
					return a.Cbz32(r)
				}
				return a.Cbnz32(r)
			}

			invert := b.succ0 == nextFast && b.succ1 != nextFast
			takenTgt, fallTgt := b.succ0, b.succ1
			if invert {
				takenTgt, fallTgt = b.succ1, b.succ0
			}
			at := emitCond(invert)
			if sw.pureRetBlk[takenTgt] {
				addFastRet(bid, takenTgt, irBranchPatch{at: at, isB19: true})
			} else if sw.fastBlk[takenTgt] {
				stub := -1
				tGP, tFP := e.collectEdgeMovesInto(bid, takenTgt, e.gpMoves0[:0], e.fpMoves0[:0])
				if len(tGP)+len(tFP) > 0 {
					stub = e.addColdStub(bid, takenTgt)
				}
				e.branchPatches = append(e.branchPatches, irBranchPatch{
					at: at, target: takenTgt, isB19: true, stubIdx: stub,
				})
			} else {
				addSlowStub(bid, takenTgt, irBranchPatch{at: at, isB19: true})
			}

			if sw.pureRetBlk[fallTgt] {
				emitTailRetChain(bid, fallTgt)
			} else if sw.fastBlk[fallTgt] {
				e.emitEdgeMoves(bid, fallTgt)
				if fallTgt != nextFast {
					e.branchPatches = append(e.branchPatches, irBranchPatch{
						at: a.Branch(), target: fallTgt, isB19: false, stubIdx: -1,
					})
				} else {
					e.lastFallthroughBlk = nextFast
				}
			} else {
				addSlowStub(bid, fallTgt, irBranchPatch{at: a.Branch(), isB19: false})
			}
		}
	}

	// Emit fast-return stubs while remapped regs are still active.
	for i := range fastRetStubs {
		st := &fastRetStubs[i]
		off := a.Len()
		for _, bp := range st.brs {
			if bp.isB19 {
				a.PatchBranch19(bp.at, off)
			} else {
				a.PatchBranch26(bp.at, off)
			}
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		emitTailRetChain(st.pred, st.retBid)
	}

	// Restore original callee-saved physRegs before emitting slow-entry prologues and slow blocks.
	for _, sr := range saved {
		ir.nodes[sr.nid].physReg = sr.reg
	}

	// Emit slow-entry prologue trampolines.
	for i := range slowStubs {
		st := &slowStubs[i]
		off := a.Len()
		for _, bp := range st.brs {
			if bp.isB19 {
				a.PatchBranch19(bp.at, off)
			} else {
				a.PatchBranch26(bp.at, off)
			}
		}
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberScratchFP()
		e.clobberFlags()
		emitPrologue()
		for _, rCS := range sw.csGPList {
			a.MovReg64(rCS, sw.remapGP[rCS])
		}
		for _, rCS := range sw.csFPList {
			a.FmovReg(rCS, sw.remapFP[rCS], true)
		}
		e.emitEdgeMoves(st.pred, st.succ)
		e.branchPatches = append(e.branchPatches, irBranchPatch{
			at: a.Branch(), target: st.succ, isB19: false, stubIdx: -1,
		})
	}
	e.lastFallthroughBlk = railIRNoBlock
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()
}
