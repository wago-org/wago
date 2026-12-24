// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

// simdMapPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested elementwise array map loop over i32x8, f32x8, or f64x4:
//   dst[i] = F(src0[i], src1[i], invScalars, consts)
// eligible for a 256-bit AVX2 32B/iter pre-loop.
type simdMapPlan struct {
	bodyID    uint16
	twoBlock  bool
	idxPhiID  uint16
	step      int64 // +1, +4, +8
	cmpOp     irOp  // irI32LtU, irI32LtS, irI32Ne
	limNode   uint16
	elemTyp   machineType // mtI32, mtF32, mtF64
	elemSz    int64       // 4 or 8
	storeID   uint16
	dstBase   uint16
	dstHost   uint16
	dstConst  uint32
}

func (f *irFunc) matchSIMDMapLoop(hdrID uint16) (simdMapPlan, bool) {
	var plan simdMapPlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
		return plan, false
	}

	var bodyID uint16
	var twoBlock bool
	var backPred uint16
	var backFalse bool

	if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
		bodyID = hdrID
		twoBlock = false
		backPred = hdrID
		backFalse = hdr.succ1 == hdrID
	} else {
		cand := railIRNoBlock
		if hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
			b0 := &f.blocks[hdr.succ0]
			if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
				cand = hdr.succ0
			}
		}
		if cand == railIRNoBlock && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
			b1 := &f.blocks[hdr.succ1]
			if b1.term == irTermJump && b1.succ0 == hdrID && len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
				cand = hdr.succ1
				backFalse = true
			}
		}
		if cand == railIRNoBlock {
			return plan, false
		}
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if !nd.op.isPure() {
				return plan, false
			}
		}
		bodyID = cand
		twoBlock = true
		backPred = bodyID
	}

	body := &f.blocks[bodyID]
	if len(body.nodes) < 3 || len(body.nodes) > 48 {
		return plan, false
	}

	// Require exactly 1 stepping mtI32 Phi (+1, +4, or +8).
	idxPhiID := uint16(railIRNoVal)
	idxNextID := uint16(railIRNoVal)
	for _, pnid := range hdr.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		bv := uint16(railIRNoVal)
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == backPred {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if idxPhiID != railIRNoVal || pnd.typ != mtI32 || bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		idxPhiID = pnid
		idxNextID = bv
	}
	if idxPhiID == railIRNoVal {
		return plan, false
	}

	step := int64(0)
	nextNd := &f.nodes[idxNextID]
	if nextNd.dead || nextNd.block != bodyID || nextNd.op != irI32Add {
		return plan, false
	}
	if nextNd.arg0 == idxPhiID && f.nodes[nextNd.arg1].op == irConstI32 {
		step = int64(int32(f.nodes[nextNd.arg1].imm64))
	} else if nextNd.arg1 == idxPhiID && f.nodes[nextNd.arg0].op == irConstI32 {
		step = int64(int32(f.nodes[nextNd.arg0].imm64))
	}
	if step != 1 && step != 4 && step != 8 {
		return plan, false
	}

	// Scan body: require exactly 1 irStore (i32/f32/f64), >= 1 irLoad, no other side effects.
	storeID := uint16(railIRNoVal)
	nLoads := 0
	for _, nid := range body.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		if nd.op == irStore {
			if storeID != railIRNoVal {
				return plan, false
			}
			storeID = nid
			continue
		}
		if nd.op == irLoad {
			nLoads++
			continue
		}
		if !nd.op.isPure() {
			return plan, false
		}
	}
	if storeID == railIRNoVal || nLoads == 0 {
		return plan, false
	}

	st := &f.nodes[storeID]
	stFlags := st.sub & irMemFlagMask
	stSub := st.sub &^ irMemFlagMask
	if stFlags != 0 || st.arg1 == railIRNoVal {
		return plan, false
	}
	var elemTyp machineType
	var elemSz int64
	switch stSub {
	case irMemI32:
		elemTyp, elemSz = mtI32, 4
	case irMemF32:
		elemTyp, elemSz = mtF32, 4
	case irMemF64:
		elemTyp, elemSz = mtF64, 8
	default:
		return plan, false
	}
	if step != 1 && step != elemSz {
		return plan, false
	}

	// Match loop continue condition.
	condTestVal := idxNextID
	if twoBlock {
		condTestVal = idxPhiID
	}
	condNd := &f.nodes[hdr.termCond]
	if condNd.dead {
		return plan, false
	}
	op := condNd.op
	if backFalse {
		op = invertIntCmpOp(op)
	}
	var limNode uint16 = railIRNoVal
	if condNd.arg0 == condTestVal {
		limNode = condNd.arg1
	} else if condNd.arg1 == condTestVal {
		limNode = condNd.arg0
		op = swapIntCmpOp(op)
	} else {
		return plan, false
	}
	if limNode == railIRNoVal || int(limNode) >= len(f.nodes) {
		return plan, false
	}
	ln := &f.nodes[limNode]
	if ln.dead || (!ln.op.isConst() && (ln.block == hdrID || ln.block == bodyID)) {
		return plan, false
	}
	if op != irI32LtU && op != irI32LtS && op != irI32Ne {
		return plan, false
	}

	// Match destination store address (require RBX-based addressing so disjointness
	// check is exact 32-bit Wasm addr; never claim host-based loops that emitter bails on).
	dstBase, dstConst, okD := f.matchSIMDConstFillAddr(st.arg0, idxPhiID, hdrID, bodyID, elemSz, step, st.imm32)
	if !okD {
		return plan, false
	}
	dstHost := uint16(railIRNoVal)

	// Validate the entire value DAG here so isSIMDMapLoop never blocks loop unrolling
	// on loops that tryEmitSIMDMapPreLoop cannot vectorize!
	valNd := &f.nodes[st.arg1]
	if valNd.dead || valNd.op == irLoad || valNd.op.isConst() || valNd.block != bodyID {
		return plan, false
	}
	wantMemSub := irMemI32
	if elemTyp == mtF32 {
		wantMemSub = irMemF32
	} else if elemTyp == mtF64 {
		wantMemSub = irMemF64
	}
	var seenLoads [16]uint16
	nSeenLoads := 0
	var checkDAG func(nid uint16, depth int) bool
	checkDAG = func(nid uint16, depth int) bool {
		if depth > 20 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[nid]
		if nd.dead || nd.typ != elemTyp {
			return false
		}
		if nd.op.isConst() || (nd.block != hdrID && nd.block != bodyID) {
			return true
		}
		if nd.op == irLoad {
			if (nd.sub&irMemFlagMask) != 0 || (nd.sub&^irMemFlagMask) != wantMemSub {
				return false
			}
			if _, _, okL := f.matchSIMDConstFillAddr(nd.arg0, idxPhiID, hdrID, bodyID, elemSz, step, nd.imm32); !okL {
				return false
			}
			for i := 0; i < nSeenLoads; i++ {
				if seenLoads[i] == nid {
					return true
				}
			}
			if nSeenLoads >= len(seenLoads) {
				return false
			}
			seenLoads[nSeenLoads] = nid
			nSeenLoads++
			return true
		}
		switch elemTyp {
		case mtI32:
			switch nd.op {
			case irI32Add, irI32Sub, irI32Mul, irI32And, irI32Or, irI32Xor:
				return checkDAG(nd.arg0, depth+1) && checkDAG(nd.arg1, depth+1)
			case irI32Shl, irI32ShrU, irI32ShrS:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return false
				}
				return checkDAG(nd.arg0, depth+1)
			default:
				return false
			}
		case mtF32:
			switch nd.op {
			case irF32Add, irF32Sub, irF32Mul, irF32Div:
				return checkDAG(nd.arg0, depth+1) && checkDAG(nd.arg1, depth+1)
			case irF32Neg, irF32Sqrt:
				return checkDAG(nd.arg0, depth+1)
			default:
				return false
			}
		case mtF64:
			switch nd.op {
			case irF64Add, irF64Sub, irF64Mul, irF64Div:
				return checkDAG(nd.arg0, depth+1) && checkDAG(nd.arg1, depth+1)
			case irF64Neg, irF64Sqrt:
				return checkDAG(nd.arg0, depth+1)
			default:
				return false
			}
		}
		return false
	}
	if !checkDAG(st.arg1, 0) || nSeenLoads != nLoads {
		return plan, false
	}

	plan = simdMapPlan{
		bodyID:   bodyID,
		twoBlock: twoBlock,
		idxPhiID: idxPhiID,
		step:     step,
		cmpOp:    op,
		limNode:  limNode,
		elemTyp:  elemTyp,
		elemSz:   elemSz,
		storeID:  storeID,
		dstBase:  dstBase,
		dstHost:  dstHost,
		dstConst: dstConst,
	}
	return plan, true
}

func (f *irFunc) isSIMDMapLoop(hdrID uint16) bool {
	_, ok := f.matchSIMDMapLoop(hdrID)
	return ok
}

// tryEmitSIMDMapPreLoop emits a 256-bit AVX2 32B/iter elementwise map pre-loop
// (i32x8, f32x8, or f64x4) for a single-store DAG. Leaves >= 1 scalar iteration.
func (e *irEmitter) tryEmitSIMDMapPreLoop(hdrID uint16) int {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) {
		return -1
	}
	plan, ok := e.ir.matchSIMDMapLoop(hdrID)
	if !ok {
		return -1
	}
	hdr := &e.ir.blocks[hdrID]
	bodyID := plan.bodyID
	isBadGP := func(r Reg) bool {
		return r == regNone || r == RAX || r == RCX || r == RDX || r == RSP || r == RBX
	}
	idxReg := e.ir.nodes[plan.idxPhiID].physReg
	if isBadGP(idxReg) {
		return -1
	}
	var limReg Reg = regNone
	limIsConst := false
	var limConst uint32
	ln := &e.ir.nodes[plan.limNode]
	if ln.op.isConst() {
		limIsConst = true
		limConst = uint32(ln.imm64)
	} else {
		if isBadGP(ln.physReg) || ln.physReg == idxReg {
			return -1
		}
		limReg = ln.physReg
	}
	// Require dst uses RBX (no irHostBase/irHostConstBase) so disjointness check is exact 32-bit Wasm addr.
	if plan.dstHost != railIRNoVal {
		return -1
	}
	dstBaseReg := regNone
	if plan.dstBase != railIRNoVal {
		r := e.ir.nodes[plan.dstBase].physReg
		if isBadGP(r) {
			return -1
		}
		dstBaseReg = r
	}

	type mapOpKind uint8
	const (
		mapConst mapOpKind = iota
		mapInv
		mapLoad
		mapAdd
		mapSub
		mapMul
		mapDiv
		mapNeg
		mapSqrt
		mapAnd
		mapOr
		mapXor
		mapShlImm
		mapShrUImm
		mapShrSImm
	)
	type mapNode struct {
		kind     mapOpKind
		nid      uint16
		arg0     int8
		arg1     int8
		srcIdx   int8 // 0 = dst (in-place), 1 = src1, 2 = src2
		imm64    uint64
		invReg   Reg
		shiftImm byte
		uses     int16
	}
	type srcSpec struct {
		baseNode  uint16
		baseReg   Reg
		baseConst uint32
		ptrReg    Reg
	}
	var srcs [3]srcSpec
	srcs[0] = srcSpec{baseNode: plan.dstBase, baseReg: dstBaseReg, baseConst: plan.dstConst}
	nSrcs := 1

	var nodes [32]mapNode
	nNodes := 0
	dagOK := true
	hasNeg := false
	wantMemSub := irMemI32
	if plan.elemTyp == mtF32 {
		wantMemSub = irMemF32
	} else if plan.elemTyp == mtF64 {
		wantMemSub = irMemF64
	}

	findOrAddSrc := func(bn uint16, bc uint32) (int8, bool) {
		for i := 0; i < nSrcs; i++ {
			if srcs[i].baseNode == bn && srcs[i].baseConst == bc {
				return int8(i), true
			}
		}
		if nSrcs >= len(srcs) {
			return -1, false
		}
		br := regNone
		if bn != railIRNoVal {
			r := e.ir.nodes[bn].physReg
			if isBadGP(r) {
				return -1, false
			}
			br = r
		}
		idx := nSrcs
		srcs[idx] = srcSpec{baseNode: bn, baseReg: br, baseConst: bc}
		nSrcs++
		return int8(idx), true
	}

	var buildDAG func(nid uint16, depth int) int8
	buildDAG = func(nid uint16, depth int) int8 {
		if !dagOK || depth > 20 || nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
			dagOK = false
			return -1
		}
		for i := 0; i < nNodes; i++ {
			if nodes[i].nid == nid {
				return int8(i)
			}
		}
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.typ != plan.elemTyp {
			dagOK = false
			return -1
		}
		if nd.op.isConst() {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = mapNode{kind: mapConst, nid: nid, imm64: nd.imm64}
			nNodes++
			return int8(idx)
		}
		if nd.block != hdrID && nd.block != bodyID {
			if nd.physReg == regNone {
				dagOK = false
				return -1
			}
			if !plan.elemTyp.isFloat() && isBadGP(nd.physReg) {
				dagOK = false
				return -1
			}
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = mapNode{kind: mapInv, nid: nid, invReg: nd.physReg}
			nNodes++
			return int8(idx)
		}
		if nd.op == irLoad {
			fl := nd.sub & irMemFlagMask
			if fl != 0 || (nd.sub&^irMemFlagMask) != wantMemSub {
				dagOK = false
				return -1
			}
			bn, bc, okL := e.ir.matchSIMDConstFillAddr(nd.arg0, plan.idxPhiID, hdrID, bodyID, plan.elemSz, plan.step, nd.imm32)
			if !okL {
				dagOK = false
				return -1
			}
			sIdx, okS := findOrAddSrc(bn, bc)
			if !okS || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = mapNode{kind: mapLoad, nid: nid, srcIdx: sIdx}
			nNodes++
			return int8(idx)
		}

		var k mapOpKind
		var shImm byte
		unary := false
		switch plan.elemTyp {
		case mtI32:
			switch nd.op {
			case irI32Add:
				k = mapAdd
			case irI32Sub:
				k = mapSub
			case irI32Mul:
				k = mapMul
			case irI32And:
				k = mapAnd
			case irI32Or:
				k = mapOr
			case irI32Xor:
				k = mapXor
			case irI32Shl, irI32ShrU, irI32ShrS:
				if nd.arg1 == railIRNoVal || e.ir.nodes[nd.arg1].op != irConstI32 {
					dagOK = false
					return -1
				}
				shImm = byte(uint32(e.ir.nodes[nd.arg1].imm64) & 31)
				unary = true
				if nd.op == irI32Shl {
					k = mapShlImm
				} else if nd.op == irI32ShrU {
					k = mapShrUImm
				} else {
					k = mapShrSImm
				}
			default:
				dagOK = false
				return -1
			}
		case mtF32:
			switch nd.op {
			case irF32Add:
				k = mapAdd
			case irF32Sub:
				k = mapSub
			case irF32Mul:
				k = mapMul
			case irF32Div:
				k = mapDiv
			case irF32Neg:
				k, unary, hasNeg = mapNeg, true, true
			case irF32Sqrt:
				k, unary = mapSqrt, true
			default:
				dagOK = false
				return -1
			}
		case mtF64:
			switch nd.op {
			case irF64Add:
				k = mapAdd
			case irF64Sub:
				k = mapSub
			case irF64Mul:
				k = mapMul
			case irF64Div:
				k = mapDiv
			case irF64Neg:
				k, unary, hasNeg = mapNeg, true, true
			case irF64Sqrt:
				k, unary = mapSqrt, true
			default:
				dagOK = false
				return -1
			}
		}

		a0 := buildDAG(nd.arg0, depth+1)
		a1 := int8(-1)
		if !unary {
			a1 = buildDAG(nd.arg1, depth+1)
		}
		if !dagOK || nNodes >= len(nodes) {
			dagOK = false
			return -1
		}
		idx := nNodes
		nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: a1, shiftImm: shImm}
		nNodes++
		return int8(idx)
	}

	st := &e.ir.nodes[plan.storeID]
	rootIdx := buildDAG(st.arg1, 0)
	if !dagOK || rootIdx < 0 || nNodes < 2 {
		return -1
	}

	// Verify every load in body was matched by the DAG (no unmatched loads).
	matchedLoads := 0
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapLoad {
			matchedLoads++
		}
	}
	bodyLoads := 0
	for _, nid := range e.ir.blocks[bodyID].nodes {
		if !e.ir.nodes[nid].dead && e.ir.nodes[nid].op == irLoad {
			bodyLoads++
		}
	}
	if matchedLoads != bodyLoads {
		return -1
	}

	// Allocate YMM registers for DAG nodes from free XMM pool.
	usedFP := uint32(hdr.loopLiveFP)
	var freeYMM [16]Reg
	nFreeYMM := 0
	freeYMM[nFreeYMM] = 0
	nFreeYMM++
	freeYMM[nFreeYMM] = 1
	nFreeYMM++
	for r := Reg(2); r <= 15; r++ {
		if !e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) == 0 {
			freeYMM[nFreeYMM] = r
			nFreeYMM++
		}
	}

	for i := 0; i < nNodes; i++ {
		if nodes[i].kind >= mapAdd {
			nodes[nodes[i].arg0].uses++
			if nodes[i].arg1 >= 0 {
				nodes[nodes[i].arg1].uses++
			}
		}
	}
	nodes[rootIdx].uses++

	pool := freeYMM[:nFreeYMM]
	popV := func() (Reg, bool) {
		if len(pool) == 0 {
			return regNone, false
		}
		r := pool[len(pool)-1]
		pool = pool[:len(pool)-1]
		return r, true
	}
	pushV := func(r Reg) { pool = append(pool, r) }

	var nodeVReg [32]Reg
	var negMaskReg Reg = regNone
	if hasNeg {
		r, okV := popV()
		if !okV {
			return -1
		}
		negMaskReg = r
	}
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapConst || nodes[i].kind == mapInv {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
		}
	}
	var remUses [32]int16
	for i := 0; i < nNodes; i++ {
		remUses[i] = nodes[i].uses
	}
	for i := 0; i < nNodes; i++ {
		k := nodes[i].kind
		if k == mapConst || k == mapInv {
			continue
		}
		if k == mapLoad {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
			continue
		}
		a0, a1 := nodes[i].arg0, nodes[i].arg1
		reused := Reg(regNone)
		freedA1 := Reg(regNone)
		remUses[a0]--
		if remUses[a0] == 0 && nodes[a0].kind != mapConst && nodes[a0].kind != mapInv {
			reused = nodeVReg[a0]
		}
		if a1 >= 0 {
			remUses[a1]--
			if remUses[a1] == 0 && nodes[a1].kind != mapConst && nodes[a1].kind != mapInv {
				if reused == regNone {
					reused = nodeVReg[a1]
				} else if nodeVReg[a1] != reused {
					freedA1 = nodeVReg[a1]
				}
			}
		}
		if reused != regNone {
			nodeVReg[i] = reused
		} else {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
		}
		if freedA1 != regNone {
			pushV(freedA1)
		}
	}

	// Assign pointer GP regs: srcs[0] = RDX, srcs[1] = RCX (pushed/popped),
	// srcs[2] = free caller-saved GP reg if nSrcs == 3.
	srcs[0].ptrReg = RDX
	needRCX := nSrcs >= 2
	if needRCX {
		srcs[1].ptrReg = RCX
	}
	extraPtrReg := regNone
	if nSrcs == 3 {
		usedGP := uint32(hdr.loopLiveGP)
		usedGP |= 1 << uint(idxReg)
		if limReg != regNone {
			usedGP |= 1 << uint(limReg)
		}
		for s := 0; s < nSrcs; s++ {
			if srcs[s].baseReg != regNone {
				usedGP |= 1 << uint(srcs[s].baseReg)
			}
		}
		for i := 0; i < nNodes; i++ {
			if nodes[i].kind == mapInv && !plan.elemTyp.isFloat() {
				usedGP |= 1 << uint(nodes[i].invReg)
			}
		}
		for _, r := range [...]Reg{R8, R9, R10, R11, RDI, RSI} {
			if !e.f.calleeSavedGPMask.has(r) && (usedGP&(1<<uint(r))) == 0 {
				extraPtrReg = r
				break
			}
		}
		if extraPtrReg == regNone {
			return -1
		}
		srcs[2].ptrReg = extraPtrReg
		e.ir.simdClobGP = e.ir.simdClobGP.add(extraPtrReg)
	}
	for i := 0; i < nNodes; i++ {
		e.ir.simdClobFP = e.ir.simdClobFP.add(nodeVReg[i])
	}
	if negMaskReg != regNone {
		e.ir.simdClobFP = e.ir.simdClobFP.add(negMaskReg)
	}

	a := e.f.a
	if needRCX {
		a.Push(RCX)
	}
	var bailPatches [24]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}

	// Step 1: Remaining step-units - 1 in EAX.
	if limIsConst {
		if limConst == 0 {
			a.XorSelf32(RAX)
		} else {
			a.MovImm32(RAX, int32(limConst))
		}
	} else {
		a.MovRegReg32(RAX, limReg)
	}
	if plan.cmpOp == irI32LtS {
		a.TestSelf(idxReg, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRR(0x39, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condLE))
		a.AluRR(0x29, RAX, idxReg, false)
	} else {
		a.AluRR(0x29, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condBE))
	}
	if plan.step > 1 && plan.cmpOp == irI32Ne {
		a.TestImm(RAX, uint32(plan.step-1), false)
		addBail(a.JccPlaceholder(condNE))
	}
	a.AluRI(5, RAX, 1, false)
	addBail(a.JccPlaceholder(condB))

	// Step 2: Convert EAX to kBytes (multiple of 32, >= 32).
	scaleShift := byte(0)
	if plan.step == 1 {
		if plan.elemSz == 4 {
			scaleShift = 2
		} else {
			scaleShift = 3
		}
	}
	if scaleShift == 0 {
		a.AluRI(7, RAX, 32, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -32, false)
	} else {
		elemsPer32 := int32(32) >> scaleShift
		ovfMask := ^uint32(0) << (32 - scaleShift)
		a.AluRI(7, RAX, elemsPer32, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -elemsPer32, false)
		a.TestImm(RAX, ovfMask, false)
		addBail(a.JccPlaceholder(condNE))
		a.ShiftImm(4, RAX, scaleShift, false)
	}

	// Step 3: Compute 32-bit Wasm linear addresses for dst and each distinct src,
	// checking 32-bit no-wrap for [addr, addr + kBytes).
	for s := 0; s < nSrcs; s++ {
		pr := srcs[s].ptrReg
		a.MovRegReg32(pr, idxReg)
		if scaleShift > 0 {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			a.TestImm(pr, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, pr, scaleShift, false)
		}
		if srcs[s].baseReg != regNone {
			a.AluRR(0x01, pr, srcs[s].baseReg, false)
			addBail(a.JccPlaceholder(condB))
		}
		if srcs[s].baseConst != 0 {
			a.AluRI(0, pr, int32(srcs[s].baseConst), false)
			addBail(a.JccPlaceholder(condB))
		}
		a.AluRR(0x01, pr, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, pr, RAX, false)
	}

	// Step 4: Disjointness check between dst (srcs[0]) and every distinct src s >= 1:
	// safe iff src == dst OR (src + kBytes <= dst) OR (dst + kBytes <= src).
	for s := 1; s < nSrcs; s++ {
		sr := srcs[s].ptrReg
		a.Cmp64(sr, RDX)
		okEq := a.JccPlaceholder(condE)
		a.Push(RAX)
		// Check sr + kBytes <= RDX
		a.Add64(RAX, sr)
		a.Cmp64(RAX, RDX)
		a.Pop(RAX)
		ok1 := a.JccPlaceholder(condBE)
		a.Push(RAX)
		// Check RDX + kBytes <= sr
		a.Add64(RAX, RDX)
		a.Cmp64(RAX, sr)
		a.Pop(RAX)
		ok2 := a.JccPlaceholder(condBE)
		addBail(a.JmpPlaceholder())
		doneS := a.Len()
		a.PatchRel32(okEq, doneS)
		a.PatchRel32(ok1, doneS)
		a.PatchRel32(ok2, doneS)
	}

	// Convert Wasm offsets to host pointers.
	for s := 0; s < nSrcs; s++ {
		a.Add64(srcs[s].ptrReg, RBX)
	}

	// Step 5: Splat constants, loop-invariant scalars, and optional sign-bit mask into YMM regs.
	splatConst32 := func(vd Reg, u32 uint32) {
		a.Push(RAX)
		a.MovImm32(RAX, int32(u32))
		a.MovGprToXmm(vd, RAX, false)
		a.Pop(RAX)
		a.Pshufd(vd, vd, 0)
		a.YInsertI128(vd, vd, vd, 1)
	}
	splatConst64 := func(vd Reg, u64 uint64) {
		a.Push(RAX)
		a.MovImm64(RAX, u64)
		a.MovGprToXmm(vd, RAX, true)
		a.Pop(RAX)
		a.Punpcklqdq(vd, vd)
		a.YInsertI128(vd, vd, vd, 1)
	}
	if hasNeg {
		if plan.elemTyp == mtF32 {
			splatConst32(negMaskReg, 0x8000_0000)
		} else {
			splatConst64(negMaskReg, 0x8000_0000_0000_0000)
		}
	}
	for i := 0; i < nNodes; i++ {
		vd := nodeVReg[i]
		if nodes[i].kind == mapConst {
			if plan.elemSz == 4 {
				splatConst32(vd, uint32(nodes[i].imm64))
			} else {
				splatConst64(vd, nodes[i].imm64)
			}
		} else if nodes[i].kind == mapInv {
			if plan.elemTyp == mtI32 {
				a.MovGprToXmm(vd, nodes[i].invReg, false)
				a.Pshufd(vd, vd, 0)
				a.YInsertI128(vd, vd, vd, 1)
			} else if plan.elemTyp == mtF32 {
				a.Pshufd(vd, nodes[i].invReg, 0)
				a.YInsertI128(vd, vd, vd, 1)
			} else {
				a.Pshufd(vd, nodes[i].invReg, 0x44)
				a.YInsertI128(vd, vd, vd, 1)
			}
		}
	}

	// Step 6: Advance idxReg past kBytes.
	if scaleShift == 0 {
		a.AluRR(0x01, idxReg, RAX, false)
	} else {
		a.Push(RAX)
		a.ShiftImm(5, RAX, scaleShift, false)
		a.AluRR(0x01, idxReg, RAX, false)
		a.Pop(RAX)
	}

	// Step 7: 32B/iter 256-bit AVX2 elementwise DAG loop!
	isF64 := plan.elemTyp == mtF64
	a.Align16()
	innerOff := a.Len()
	for i := 0; i < nNodes; i++ {
		n := &nodes[i]
		vd := nodeVReg[i]
		switch n.kind {
		case mapLoad:
			a.YMovdquLoadDisp(vd, srcs[n.srcIdx].ptrReg, 0)
		case mapAdd:
			r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
			if plan.elemTyp == mtI32 {
				a.YPaddd(vd, r0, r1)
			} else {
				a.YFPackedAdd(vd, r0, r1, isF64)
			}
		case mapSub:
			r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
			if plan.elemTyp == mtI32 {
				a.YPsubd(vd, r0, r1)
			} else {
				a.YFPackedSub(vd, r0, r1, isF64)
			}
		case mapMul:
			r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
			if plan.elemTyp == mtI32 {
				a.YPmulld(vd, r0, r1)
			} else {
				a.YFPackedMul(vd, r0, r1, isF64)
			}
		case mapDiv:
			r0, r1 := nodeVReg[n.arg0], nodeVReg[n.arg1]
			a.YFPackedDiv(vd, r0, r1, isF64)
		case mapNeg:
			a.YPxor(vd, nodeVReg[n.arg0], negMaskReg)
		case mapSqrt:
			a.YFPackedSqrt(vd, nodeVReg[n.arg0], isF64)
		case mapAnd:
			a.YPand(vd, nodeVReg[n.arg0], nodeVReg[n.arg1])
		case mapOr:
			a.YPor(vd, nodeVReg[n.arg0], nodeVReg[n.arg1])
		case mapXor:
			a.YPxor(vd, nodeVReg[n.arg0], nodeVReg[n.arg1])
		case mapShlImm:
			a.YPslldImm(vd, nodeVReg[n.arg0], n.shiftImm)
		case mapShrUImm:
			a.YPsrldImm(vd, nodeVReg[n.arg0], n.shiftImm)
		case mapShrSImm:
			a.YPsradImm(vd, nodeVReg[n.arg0], n.shiftImm)
		}
	}
	a.YMovdquStoreDisp(RDX, 0, nodeVReg[rootIdx])
	for s := 0; s < nSrcs; s++ {
		a.AluRI(0, srcs[s].ptrReg, 32, true)
	}
	a.AluRI(5, RAX, 32, false)
	a.PatchRel32(a.JccPlaceholder(condNE), innerOff)
	a.VZeroUpper()

	bailTarget := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchRel32(bailPatches[i], bailTarget)
	}
	if needRCX {
		a.Pop(RCX)
	}
	scalarOff := a.Len()
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return scalarOff
}
