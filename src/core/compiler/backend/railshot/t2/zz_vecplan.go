// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// VecPlanKind identifies the recognized vectorizable loop family.
type VecPlanKind uint8

const (
	VecNone VecPlanKind = iota
	VecCopy
	VecFill
	VecArray
)

// VecCopyPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested contiguous memory copy loop (pointer-stepping or indexed)
// eligible for NEON / AVX2 / RVV vector pre-loop lowering.
type VecCopyPlan struct {
	BodyID          uint16
	TwoBlock        bool
	HasSeparatePtrs bool
	SrcPhiID        uint16
	DstPhiID        uint16
	CntPhiID        uint16
	CntStep         int64
	CondPhiID       uint16
	Step            int64
	StepNode        uint16
	CmpOp           Op
	LimNode         uint16
	IsCountDn       bool
	OutOfOrder      bool
	ElemSz          int64
	SrcBaseNode     uint16
	SrcHostBase     uint16
	SrcAddC         uint32
	SrcMemOff       uint32
	DstBaseNode     uint16
	DstHostBase     uint16
	DstAddC         uint32
	DstMemOff       uint32
}

// VecFillPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested contiguous memory fill loop (memset / array fill).
type VecFillPlan struct {
	BodyID      uint16
	TwoBlock    bool
	IdxPhiID    uint16
	IdxNextID   uint16
	PtrPhiID    uint16
	PtrNextID   uint16
	Step        int64
	PtrStep     int64
	CmpOp       Op
	LimNode     uint16
	IsCountDn   bool
	UsesNextIdx bool
	ElemSz      int64
	IterBytes   int64
	StoreFlags  uint8
	HostBase    uint16
	BaseNode    uint16
	BaseConst   uint32
	ValNode     uint16
}

// VecPlan is the unified arch-neutral vectorization descriptor attached to a
// loop header block. Backends lower VecPlan directly to NEON, AVX2, or RVV 1.0.
type VecPlan struct {
	Kind   VecPlanKind
	HdrID  uint16
	Copy   *VecCopyPlan
	Fill   *VecFillPlan
	ElemSz int64
}

// VecPlanFor returns the cached VecPlan for loop header hdrID (or nil).
func (f *Func) VecPlanFor(hdrID uint16) *VecPlan {
	if int(hdrID) >= len(f.Blocks) || !f.Blocks[hdrID].HasVecPlan || f.VecPlans == nil {
		return nil
	}
	return f.VecPlans[hdrID]
}

// MatchVecPlans scans all loop headers in RPO once, attaching VecPlan entries
// to f.VecPlans and setting Block.HasVecPlan = true.
//
//go:noinline
func (f *Func) MatchVecPlans() int {
	matched := 0
	for _, bid := range f.RPO {
		if !f.Blocks[bid].IsLoopHdr {
			continue
		}
		if f.MatchVecPlan(bid) != nil {
			matched++
		}
	}
	return matched
}

// MatchVecPlan matches and caches a VecPlan for loop header hdrID if eligible.
func (f *Func) MatchVecPlan(hdrID uint16) *VecPlan {
	if int(hdrID) >= len(f.Blocks) || !f.Blocks[hdrID].IsLoopHdr {
		return nil
	}
	if f.Blocks[hdrID].HasVecPlan && f.VecPlans != nil {
		return f.VecPlans[hdrID]
	}
	if cp, ok := f.MatchCopyLoop(hdrID); ok {
		plan := &VecPlan{Kind: VecCopy, HdrID: hdrID, Copy: cp, ElemSz: cp.ElemSz}
		(&zColdFunc{f}).attachVecPlan(hdrID, plan)
		return plan
	}
	if fp, ok := f.MatchFillLoop(hdrID); ok {
		plan := &VecPlan{Kind: VecFill, HdrID: hdrID, Fill: fp, ElemSz: fp.ElemSz}
		(&zColdFunc{f}).attachVecPlan(hdrID, plan)
		return plan
	}
	return nil
}

func (f *zColdFunc) attachVecPlan(hdrID uint16, plan *VecPlan) {
	if f.VecPlans == nil {
		f.VecPlans = make(map[uint16]*VecPlan, 4)
	}
	f.VecPlans[hdrID] = plan
	f.Blocks[hdrID].HasVecPlan = true
}

// IsVecConstTripsTooSmall reports whether a loop with known constant start and
// limit has fewer iterations than minTrips (so a SIMD pre-loop would bail to
// scalar at runtime and needlessly block unrolling).
func IsVecConstTripsTooSmall(f *Func, phiID, backPred uint16, step int64, cmpOp Op, limNode uint16, twoBlock bool, minTrips int64) bool {
	if phiID == NoVal || int(phiID) >= len(f.Nodes) || step == 0 {
		return false
	}
	var limC uint32
	if limNode == NoVal {
		limC = 0
	} else if int(limNode) >= len(f.Nodes) || f.Nodes[limNode].Op != OpConstI32 {
		return false
	} else {
		limC = uint32(f.Nodes[limNode].Imm64)
	}
	phiNd := &f.Nodes[phiID]
	if phiNd.Op != OpPhi {
		return false
	}
	pd := &f.Phis[phiNd.Arg0]
	initID := NoVal
	for k := uint16(0); k < pd.InCount; k++ {
		inp := f.PhiInputs[pd.InStart+uint32(k)]
		if inp.Pred != backPred {
			initID = inp.Val
			break
		}
	}
	if initID == NoVal || int(initID) >= len(f.Nodes) || f.Nodes[initID].Op != OpConstI32 {
		return false
	}
	initC := uint32(f.Nodes[initID].Imm64)
	if !twoBlock {
		minTrips++
	}
	var diff int64
	if step > 0 {
		switch cmpOp {
		case OpI32LtS:
			diff = int64(int32(limC)) - int64(int32(initC))
		case OpI32LtU:
			diff = int64(limC) - int64(initC)
		case OpI32Ne:
			diff = int64(limC - initC)
		default:
			return false
		}
		return diff <= 0 || (diff+step-1)/step < minTrips
	}
	st := -step
	switch cmpOp {
	case OpI32GtS:
		diff = int64(int32(initC)) - int64(int32(limC))
	case OpI32GtU:
		diff = int64(initC) - int64(limC)
	case OpI32Ne:
		diff = int64(initC - limC)
	default:
		return false
	}
	return diff <= 0 || (diff+st-1)/st < minTrips
}

// MatchCopyLoop recognizes simple 1-block bottom-tested and 2-block top-tested
// contiguous copy loops (pointer-stepping or indexed) into a slab-allocated VecCopyPlan.
func (f *Func) MatchCopyLoop(hdrID uint16) (*VecCopyPlan, bool) {
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal {
		return nil, false
	}
	var bodyID, backPred uint16
	var twoBlock, backTrue bool
	if (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		bodyID = hdrID
		backPred = hdrID
		backTrue = hdr.Succ0 == hdrID
	} else {
		cand := NoBlock
		if hdr.Succ0 != NoBlock && hdr.Succ0 != hdrID {
			b0 := &f.Blocks[hdr.Succ0]
			if b0.Term == TermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
				cand = hdr.Succ0
				backTrue = true
			}
		}
		if cand == NoBlock && hdr.Succ1 != NoBlock && hdr.Succ1 != hdrID {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == TermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				backTrue = false
			}
		}
		if cand == NoBlock {
			return nil, false
		}
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop && !nd.Op.IsPure() {
				return nil, false
			}
		}
		bodyID = cand
		backPred = bodyID
		twoBlock = true
	}

	body := &f.Blocks[bodyID]
	if len(body.Nodes) < 2 || len(body.Nodes) > 32 {
		return nil, false
	}

	// Collect 1..3 stepping i32 Phis.
	type stepPhi struct {
		phiID, nextID uint16
		step          int64
	}
	var steps [3]stepPhi
	nStep := 0
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return nil, false
		}
		bv := NoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if nStep >= 3 || pnd.Typ != MtI32 || bv == NoVal || int(bv) >= len(f.Nodes) {
			return nil, false
		}
		nn := &f.Nodes[bv]
		if nn.Dead || nn.Block != bodyID {
			return nil, false
		}
		var st int64
		if nn.Op == OpI32Add {
			if nn.Arg0 == pnid && f.Nodes[nn.Arg1].Op == OpConstI32 {
				st = int64(int32(f.Nodes[nn.Arg1].Imm64))
			} else if nn.Arg1 == pnid && f.Nodes[nn.Arg0].Op == OpConstI32 {
				st = int64(int32(f.Nodes[nn.Arg0].Imm64))
			}
		} else if nn.Op == OpI32Sub && nn.Arg0 == pnid && f.Nodes[nn.Arg1].Op == OpConstI32 {
			st = -int64(int32(f.Nodes[nn.Arg1].Imm64))
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != -1 {
			return nil, false
		}
		steps[nStep] = stepPhi{phiID: pnid, nextID: bv, step: st}
		nStep++
	}
	if nStep == 0 {
		return nil, false
	}

	// Single paired Load -> Store in body.
	ldID, stID := NoVal, NoVal
	for _, nid := range body.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() || nd.Op == OpNop {
			continue
		}
		switch nd.Op {
		case OpLoad:
			if ldID != NoVal || (nd.MemFlags()&^MemFlagMask) != 0 || nd.MemFlags() != 0 {
				return nil, false
			}
			ldID = nid
		case OpStore:
			if stID != NoVal || nd.MemFlags() != 0 {
				return nil, false
			}
			stID = nid
		case OpI32Add, OpI32Sub, OpI32Shl, OpI32Eq, OpI32Ne, OpI32Eqz,
			OpI32LtU, OpI32LtS, OpI32GeU, OpI32GeS, OpI32GtU, OpI32GtS:
		default:
			return nil, false
		}
	}
	if ldID == NoVal || stID == NoVal {
		return nil, false
	}
	ld, st := &f.Nodes[ldID], &f.Nodes[stID]
	if st.Arg1 != ldID {
		return nil, false
	}
	elemSz := int64(MemSizeBytes(st.MemKind()))
	if int64(MemSizeBytes(ld.MemKind())) != elemSz || (elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8) {
		return nil, false
	}

	// Match exit branch condition on one of the stepping Phis.
	inLoop := func(bid uint16) bool { return bid == hdrID || bid == bodyID }
	isInv := func(v uint16) bool {
		return v != NoVal && int(v) < len(f.Nodes) && (f.Nodes[v].Op.IsConst() || !inLoop(f.Nodes[v].Block))
	}
	condNd := &f.Nodes[hdr.TermCond]
	if condNd.Dead {
		return nil, false
	}
	var condIdx int = -1
	var cmpOp Op
	var limNode uint16 = NoVal
	for i := 0; i < nStep; i++ {
		testVal := steps[i].nextID
		if twoBlock {
			testVal = steps[i].phiID
		}
		if backTrue {
			if hdr.TermCond == testVal && steps[i].step == -1 {
				condIdx, cmpOp, limNode = i, OpI32Ne, NoVal
				break
			}
			if (condNd.Op == OpI32Ne || condNd.Op == OpI32LtU || condNd.Op == OpI32LtS) && condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				condIdx, cmpOp, limNode = i, condNd.Op, condNd.Arg1
				break
			}
		} else {
			if condNd.Op == OpI32Eqz && condNd.Arg0 == testVal && steps[i].step == -1 {
				condIdx, cmpOp, limNode = i, OpI32Ne, NoVal
				break
			}
			if condNd.Op == OpI32Eq && condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				condIdx, cmpOp, limNode = i, OpI32Ne, condNd.Arg1
				break
			}
			if condNd.Op == OpI32GeU && condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				condIdx, cmpOp, limNode = i, OpI32LtU, condNd.Arg1
				break
			}
			if condNd.Op == OpI32GeS && condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				condIdx, cmpOp, limNode = i, OpI32LtS, condNd.Arg1
				break
			}
		}
	}
	if condIdx < 0 {
		return nil, false
	}

	// Pointer-stepping copy: srcPhi += elemSz, dstPhi += elemSz, optional cntPhi -= 1.
	if nStep >= 2 && ld.Arg0 != st.Arg0 {
		srcIdx, dstIdx := -1, -1
		for i := 0; i < nStep; i++ {
			if steps[i].phiID == ld.Arg0 && steps[i].step == elemSz {
				srcIdx = i
			}
			if steps[i].phiID == st.Arg0 && steps[i].step == elemSz {
				dstIdx = i
			}
		}
		if srcIdx >= 0 && dstIdx >= 0 {
			cntPhi := NoVal
			isCountDn := false
			for i := 0; i < nStep; i++ {
				if i != srcIdx && i != dstIdx {
					if steps[i].step != -1 {
						return nil, false
					}
					cntPhi = steps[i].phiID
					isCountDn = true
				}
			}
			if IsVecConstTripsTooSmall(f, steps[condIdx].phiID, backPred, steps[condIdx].step, cmpOp, limNode, twoBlock, 16/elemSz) {
				return nil, false
			}
			cp := &SlabMake[VecCopyPlan](f.Slab, 1)[0]
			*cp = VecCopyPlan{
				BodyID:          bodyID,
				TwoBlock:        twoBlock,
				HasSeparatePtrs: true,
				SrcPhiID:        steps[srcIdx].phiID,
				DstPhiID:        steps[dstIdx].phiID,
				CntPhiID:        cntPhi,
				CondPhiID:       steps[condIdx].phiID,
				Step:            steps[condIdx].step,
				StepNode:        NoVal,
				CmpOp:           cmpOp,
				LimNode:         limNode,
				IsCountDn:       isCountDn,
				ElemSz:          elemSz,
				SrcBaseNode:     NoVal,
				SrcHostBase:     NoVal,
				SrcMemOff:       ld.Imm32,
				DstBaseNode:     NoVal,
				DstHostBase:     NoVal,
				DstMemOff:       st.Imm32,
			}
			return cp, true
		}
	}

	// Single-index copy: idxPhi += step, ld(srcBase + idx*scale), st(dstBase + idx*scale).
	if nStep == 1 && steps[0].step > 0 {
		idxPhi := steps[0].phiID
		srcBase, srcOff, okS := matchLinearAddr(f, ld.Arg0, idxPhi, elemSz, steps[0].step, ld.Imm32, inLoop)
		dstBase, dstOff, okD := matchLinearAddr(f, st.Arg0, idxPhi, elemSz, steps[0].step, st.Imm32, inLoop)
		if okS && okD {
			if IsVecConstTripsTooSmall(f, idxPhi, backPred, steps[0].step, cmpOp, limNode, twoBlock, 16/elemSz) {
				return nil, false
			}
			cp := &SlabMake[VecCopyPlan](f.Slab, 1)[0]
			*cp = VecCopyPlan{
				BodyID:          bodyID,
				TwoBlock:        twoBlock,
				HasSeparatePtrs: false,
				SrcPhiID:        idxPhi,
				DstPhiID:        idxPhi,
				CntPhiID:        NoVal,
				CondPhiID:       idxPhi,
				Step:            steps[0].step,
				StepNode:        NoVal,
				CmpOp:           cmpOp,
				LimNode:         limNode,
				ElemSz:          elemSz,
				SrcBaseNode:     srcBase,
				SrcHostBase:     NoVal,
				SrcMemOff:       srcOff,
				DstBaseNode:     dstBase,
				DstHostBase:     NoVal,
				DstMemOff:       dstOff,
			}
			return cp, true
		}
	}
	return nil, false
}

// MatchFillLoop recognizes simple 1-block bottom-tested and 2-block top-tested
// contiguous constant/invariant fill loops (memset / array fill).
func (f *Func) MatchFillLoop(hdrID uint16) (*VecFillPlan, bool) {
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal {
		return nil, false
	}
	var bodyID, backPred uint16
	var twoBlock, backTrue bool
	if (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		bodyID = hdrID
		backPred = hdrID
		backTrue = hdr.Succ0 == hdrID
	} else {
		cand := NoBlock
		if hdr.Succ0 != NoBlock && hdr.Succ0 != hdrID {
			b0 := &f.Blocks[hdr.Succ0]
			if b0.Term == TermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
				cand = hdr.Succ0
				backTrue = true
			}
		}
		if cand == NoBlock && hdr.Succ1 != NoBlock && hdr.Succ1 != hdrID {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == TermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				backTrue = false
			}
		}
		if cand == NoBlock {
			return nil, false
		}
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop && !nd.Op.IsPure() {
				return nil, false
			}
		}
		bodyID = cand
		backPred = bodyID
		twoBlock = true
	}

	body := &f.Blocks[bodyID]
	if len(body.Nodes) < 2 || len(body.Nodes) > 32 {
		return nil, false
	}
	inLoop := func(bid uint16) bool { return bid == hdrID || bid == bodyID }
	isInv := func(v uint16) bool {
		return v != NoVal && int(v) < len(f.Nodes) && (f.Nodes[v].Op.IsConst() || !inLoop(f.Nodes[v].Block))
	}

	var idxPhi, idxNext uint16 = NoVal, NoVal
	var step int64
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return nil, false
		}
		bv := NoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if idxPhi != NoVal || pnd.Typ != MtI32 || bv == NoVal || int(bv) >= len(f.Nodes) {
			return nil, false
		}
		nn := &f.Nodes[bv]
		if nn.Dead || nn.Block != bodyID {
			return nil, false
		}
		if nn.Op == OpI32Add {
			if nn.Arg0 == pnid && f.Nodes[nn.Arg1].Op == OpConstI32 {
				step = int64(int32(f.Nodes[nn.Arg1].Imm64))
			} else if nn.Arg1 == pnid && f.Nodes[nn.Arg0].Op == OpConstI32 {
				step = int64(int32(f.Nodes[nn.Arg0].Imm64))
			}
		}
		if step != 1 && step != 2 && step != 4 && step != 8 {
			return nil, false
		}
		idxPhi, idxNext = pnid, bv
	}
	if idxPhi == NoVal {
		return nil, false
	}

	stID := NoVal
	for _, nid := range body.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() || nd.Op == OpNop {
			continue
		}
		switch nd.Op {
		case OpStore:
			if stID != NoVal || nd.MemFlags() != 0 {
				return nil, false
			}
			stID = nid
		case OpI32Add, OpI32Sub, OpI32Shl, OpI32Eq, OpI32Ne,
			OpI32LtU, OpI32LtS, OpI32GeU, OpI32GeS:
		default:
			return nil, false
		}
	}
	if stID == NoVal {
		return nil, false
	}
	st := &f.Nodes[stID]
	if !isInv(st.Arg1) {
		return nil, false
	}
	elemSz := int64(MemSizeBytes(st.MemKind()))
	if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
		return nil, false
	}
	baseNode, baseOff, okAddr := matchLinearAddr(f, st.Arg0, idxPhi, elemSz, step, st.Imm32, inLoop)
	if !okAddr {
		return nil, false
	}

	condNd := &f.Nodes[hdr.TermCond]
	testVal := idxNext
	if twoBlock {
		testVal = idxPhi
	}
	var cmpOp Op
	var limNode uint16 = NoVal
	if backTrue {
		if (condNd.Op == OpI32Ne || condNd.Op == OpI32LtU || condNd.Op == OpI32LtS) && condNd.Arg0 == testVal && isInv(condNd.Arg1) {
			cmpOp, limNode = condNd.Op, condNd.Arg1
		}
	} else {
		switch condNd.Op {
		case OpI32Eq:
			if condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				cmpOp, limNode = OpI32Ne, condNd.Arg1
			}
		case OpI32GeU:
			if condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				cmpOp, limNode = OpI32LtU, condNd.Arg1
			}
		case OpI32GeS:
			if condNd.Arg0 == testVal && isInv(condNd.Arg1) {
				cmpOp, limNode = OpI32LtS, condNd.Arg1
			}
		}
	}
	if cmpOp == 0 || IsVecConstTripsTooSmall(f, idxPhi, backPred, step, cmpOp, limNode, twoBlock, 16/elemSz) {
		return nil, false
	}
	fp := &SlabMake[VecFillPlan](f.Slab, 1)[0]
	*fp = VecFillPlan{
		BodyID:    bodyID,
		TwoBlock:  twoBlock,
		IdxPhiID:  idxPhi,
		IdxNextID: idxNext,
		PtrPhiID:  NoVal,
		PtrNextID: NoVal,
		Step:      step,
		CmpOp:     cmpOp,
		LimNode:   limNode,
		ElemSz:    elemSz,
		IterBytes: elemSz,
		HostBase:  NoVal,
		BaseNode:  baseNode,
		BaseConst: baseOff,
		ValNode:   st.Arg1,
	}
	return fp, true
}

func matchLinearAddr(f *Func, addrNode, targetID uint16, elemSz, absStep int64, storeOff uint32, inLoop func(uint16) bool) (baseNode uint16, baseConst uint32, ok bool) {
	wantScale := elemSz / absStep
	if wantScale*absStep != elemSz || (wantScale != 1 && wantScale != 2 && wantScale != 4 && wantScale != 8) {
		return NoVal, 0, false
	}
	var wantShift uint32
	switch wantScale {
	case 2:
		wantShift = 1
	case 4:
		wantShift = 2
	case 8:
		wantShift = 3
	}
	isInv := func(nid uint16) bool {
		return nid != NoVal && int(nid) < len(f.Nodes) && !f.Nodes[nid].Dead && (f.Nodes[nid].Op.IsConst() || !inLoop(f.Nodes[nid].Block))
	}
	matchIdx := func(nid uint16) bool {
		if wantScale == 1 {
			return nid == targetID
		}
		if nid == NoVal || int(nid) >= len(f.Nodes) || f.Nodes[nid].Dead {
			return false
		}
		nd := &f.Nodes[nid]
		return nd.Op == OpI32Shl && nd.Arg0 == targetID && nd.Arg1 != NoVal &&
			f.Nodes[nd.Arg1].Op == OpConstI32 && (uint32(f.Nodes[nd.Arg1].Imm64)&31) == wantShift
	}
	baseNode = NoVal
	baseConst = storeOff
	cur := addrNode
	for depth := 0; depth < 3; depth++ {
		if matchIdx(cur) {
			return baseNode, baseConst, true
		}
		if cur == NoVal || int(cur) >= len(f.Nodes) || f.Nodes[cur].Dead {
			return NoVal, 0, false
		}
		nd := &f.Nodes[cur]
		if nd.Op != OpI32Add {
			return NoVal, 0, false
		}
		a, b := nd.Arg0, nd.Arg1
		if isInv(b) {
			if f.Nodes[b].Op == OpConstI32 {
				baseConst += uint32(f.Nodes[b].Imm64)
			} else if baseNode == NoVal {
				baseNode = b
			} else {
				return NoVal, 0, false
			}
			cur = a
		} else if isInv(a) {
			if f.Nodes[a].Op == OpConstI32 {
				baseConst += uint32(f.Nodes[a].Imm64)
			} else if baseNode == NoVal {
				baseNode = a
			} else {
				return NoVal, 0, false
			}
			cur = b
		} else {
			return NoVal, 0, false
		}
	}
	return NoVal, 0, false
}
