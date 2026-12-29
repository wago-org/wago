// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

func rvvSEWForBytes(elemSz int64) (enc.SEW, uint8, bool) {
	switch elemSz {
	case 1:
		return enc.SEW8, 8, true
	case 2:
		return enc.SEW16, 16, true
	case 4:
		return enc.SEW32, 32, true
	case 8:
		return enc.SEW64, 64, true
	default:
		return 0, 0, false
	}
}

// emitRVVCopyLoop emits a VLEN-agnostic RVV 1.0 strip-mined copy pre-loop for a
// recognized t2.VecCopyPlan. It proves positive trip count, 32-bit address
// non-wrap, memory bounds (when !elideBounds), and non-overlapping src/dst
// ranges before entering the RVV loop; any guard failure falls through cleanly
// into the scalar loop body.
func (e *t2RV64Emitter) emitRVVCopyLoop(hdrID uint16, cp *t2.VecCopyPlan) bool {
	if !e.rvv || cp == nil || cp.IsCountDn || cp.Step <= 0 || cp.ElemSz <= 0 {
		return false
	}
	if cp.TwoBlock || cp.HasSeparatePtrs || cp.Step != cp.ElemSz {
		return false
	}
	if cp.CmpOp != t2.OpI32LtU && cp.CmpOp != t2.OpI32LtS && cp.CmpOp != t2.OpI32Ne {
		return false
	}
	sew, elemBits, ok := rvvSEWForBytes(cp.ElemSz)
	if !ok {
		return false
	}
	if int(cp.CondPhiID) >= len(e.ir.Nodes) || int(cp.LimNode) >= len(e.ir.Nodes) {
		return false
	}
	idxLoc := e.ir.Nodes[cp.CondPhiID]
	if idxLoc.PhysReg == t2.RegNone {
		return false
	}
	// Reserve scratch GP registers that do not alias the loop induction variable
	// or memory base/size pins. We only emit RVV fast paths when a clean set of
	// temporaries is available outside the live loop-carried registers.
	var used uint32 = 1<<uint(enc.Zero) | 1<<uint(enc.RA) | 1<<uint(enc.SP) |
		1<<uint(enc.GP) | 1<<uint(enc.TP) | 1<<uint(enc.FP) |
		1<<uint(enc.X24) | 1<<uint(enc.X25) | 1<<uint(enc.X26) | 1<<uint(enc.X27) |
		1<<uint(enc.Scratch0) | 1<<uint(enc.Scratch1)
	for _, nid := range e.ir.Blocks[hdrID].Nodes {
		nd := &e.ir.Nodes[nid]
		if !nd.Dead && nd.Op == t2.OpPhi && nd.Typ.IsInt() && nd.PhysReg != t2.RegNone {
			used |= 1 << uint(nd.PhysReg)
		}
	}
	if cp.LimNode != t2.NoVal && e.ir.Nodes[cp.LimNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[cp.LimNode].PhysReg)
	}
	if cp.SrcBaseNode != t2.NoVal && e.ir.Nodes[cp.SrcBaseNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[cp.SrcBaseNode].PhysReg)
	}
	if cp.DstBaseNode != t2.NoVal && e.ir.Nodes[cp.DstBaseNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[cp.DstBaseNode].PhysReg)
	}
	pickFree := func() (enc.Reg, bool) {
		for _, r := range []enc.Reg{enc.X5, enc.X6, enc.X7, enc.X10, enc.X11, enc.X12, enc.X13, enc.X14, enc.X15, enc.X16, enc.X17, enc.X28, enc.X29} {
			if used&(1<<uint(r)) == 0 {
				used |= 1 << uint(r)
				return r, true
			}
		}
		return 0, false
	}
	rRem, ok1 := pickFree()
	rSrc, ok2 := pickFree()
	rDst, ok3 := pickFree()
	rVL, ok4 := pickFree()
	rBytes, ok5 := pickFree()
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return false
	}

	idxReg := enc.Reg(idxLoc.PhysReg)
	var bailSites []int

	// Compute remaining element count = (lim - idx) / elemSz.
	e.loadValGP(cp.LimNode, enc.Scratch0)
	e.a.ZeroExtend32(enc.Scratch0, enc.Scratch0)
	e.a.ZeroExtend32(rRem, idxReg)
	// Require idx < lim (unsigned when LtU/Ne, signed when LtS).
	if cp.CmpOp == t2.OpI32LtS {
		e.a.Addiw(enc.Scratch1, idxReg, 0)
		e.a.Addiw(rBytes, enc.Scratch0, 0)
		bailSites = append(bailSites, e.a.BranchLong(enc.GE, enc.Scratch1, rBytes))
	} else {
		bailSites = append(bailSites, e.a.BranchLong(enc.GEU, rRem, enc.Scratch0))
	}
	e.a.Sub(rRem, enc.Scratch0, rRem) // remaining bytes in rRem
	// Require at least one full element and exact alignment to elemSz.
	if cp.ElemSz > 1 {
		e.a.Andi(enc.Scratch0, rRem, int32(cp.ElemSz-1))
		bailSites = append(bailSites, e.a.BranchLong(enc.NE, enc.Scratch0, enc.Zero))
	}
	// Compute guest src and dst start addresses: base + idx + addC + memOff.
	e.computeGuestVecAddr(cp.SrcBaseNode, idxReg, uint64(cp.SrcAddC)+uint64(cp.SrcMemOff), rSrc)
	e.computeGuestVecAddr(cp.DstBaseNode, idxReg, uint64(cp.DstAddC)+uint64(cp.DstMemOff), rDst)
	// Guard 32-bit wrap & memory bounds: src + remBytes <= memSize, dst + remBytes <= memSize.
	e.a.Add(enc.Scratch0, rSrc, rRem)
	bailSites = append(bailSites, e.a.BranchLong(enc.LTU, enc.Scratch0, rSrc))
	if !e.elideBounds {
		bailSites = append(bailSites, e.a.BranchLong(enc.LTU, rvMemSizeReg, enc.Scratch0))
	}
	e.a.Add(enc.Scratch0, rDst, rRem)
	bailSites = append(bailSites, e.a.BranchLong(enc.LTU, enc.Scratch0, rDst))
	if !e.elideBounds {
		bailSites = append(bailSites, e.a.BranchLong(enc.LTU, rvMemSizeReg, enc.Scratch0))
	}
	// Guard against forward overlap (src < dst && dst < src + remBytes).
	e.a.Sub(enc.Scratch0, rDst, rSrc)
	bailSites = append(bailSites, e.a.BranchLong(enc.LTU, enc.Scratch0, rRem))

	// Convert guest addresses to host addresses: rSrc += memBase, rDst += memBase.
	e.a.Add(rSrc, rvMemBaseReg, rSrc)
	e.a.Add(rDst, rvMemBaseReg, rDst)
	// Keep remaining element count in rRem (divide byte span by elemSz).
	elemShift := uint8(0)
	switch cp.ElemSz {
	case 2:
		elemShift = 1
	case 4:
		elemShift = 2
	case 8:
		elemShift = 3
	}
	// Leave the final element for the scalar loop so loop exit semantics are exact.
	if elemShift > 0 {
		e.a.Srli(rRem, rRem, elemShift)
	}
	e.a.Addi(rRem, rRem, -1)
	bailSites = append(bailSites, e.a.BranchLong(enc.EQ, rRem, enc.Zero))
	bailSites = append(bailSites, e.a.BranchLong(enc.LT, rRem, enc.Zero))

	// Advance idxReg by total bytes we are about to copy in RVV.
	if elemShift > 0 {
		e.a.Slli(rBytes, rRem, elemShift)
	} else {
		e.a.Addi(rBytes, rRem, 0)
	}
	e.a.Addw(idxReg, idxReg, rBytes)
	e.a.ZeroExtend32(idxReg, idxReg)

	// VLEN-agnostic RVV 1.0 strip-mined copy loop:
	//   loop:
	//     vsetvli rVL, rRem, e<SEW>, m4, ta, ma
	//     vle<elemBits>.v v0, (rSrc)
	//     vse<elemBits>.v v0, (rDst)
	//     sub rRem, rRem, rVL
	//     slli rBytes, rVL, elemShift
	//     add rSrc, rSrc, rBytes
	//     add rDst, rDst, rBytes
	//     bne rRem, zero, loop
	vtype := enc.VType(sew, enc.LMUL4, true, true)
	loopTop := e.a.Len()
	e.a.Vsetvli(rVL, rRem, vtype)
	e.a.Vle(enc.V0, rSrc, elemBits)
	e.a.Vse(enc.V0, rDst, elemBits)
	e.a.Sub(rRem, rRem, rVL)
	if elemShift > 0 {
		e.a.Slli(rBytes, rVL, elemShift)
	} else {
		e.a.Addi(rBytes, rVL, 0)
	}
	e.a.Add(rSrc, rSrc, rBytes)
	e.a.Add(rDst, rDst, rBytes)
	e.a.Branch(enc.NE, rRem, enc.Zero, int32(loopTop-e.a.Len()))

	donePos := e.a.Len()
	for _, site := range bailSites {
		if err := e.a.PatchLong(site, int64(donePos)); err != nil {
			e.err = err
		}
	}
	e.rvvLoopsEmitted++
	return true
}

// emitRVVFillLoop emits a VLEN-agnostic RVV 1.0 strip-mined fill (memset)
// pre-loop for a recognized t2.VecFillPlan.
func (e *t2RV64Emitter) emitRVVFillLoop(hdrID uint16, fp *t2.VecFillPlan) bool {
	if !e.rvv || fp == nil || fp.TwoBlock || fp.IsCountDn || fp.Step <= 0 || fp.ElemSz <= 0 {
		return false
	}
	if fp.Step != fp.ElemSz || fp.IterBytes != fp.ElemSz {
		return false
	}
	if fp.CmpOp != t2.OpI32LtU && fp.CmpOp != t2.OpI32LtS && fp.CmpOp != t2.OpI32Ne {
		return false
	}
	sew, elemBits, ok := rvvSEWForBytes(fp.ElemSz)
	if !ok {
		return false
	}
	if int(fp.IdxPhiID) >= len(e.ir.Nodes) || int(fp.LimNode) >= len(e.ir.Nodes) || int(fp.ValNode) >= len(e.ir.Nodes) {
		return false
	}
	idxLoc := e.ir.Nodes[fp.IdxPhiID]
	if idxLoc.PhysReg == t2.RegNone || e.ir.Nodes[fp.ValNode].Typ.IsFloat() {
		return false
	}
	var used uint32 = 1<<uint(enc.Zero) | 1<<uint(enc.RA) | 1<<uint(enc.SP) |
		1<<uint(enc.GP) | 1<<uint(enc.TP) | 1<<uint(enc.FP) |
		1<<uint(enc.X24) | 1<<uint(enc.X25) | 1<<uint(enc.X26) | 1<<uint(enc.X27) |
		1<<uint(enc.Scratch0) | 1<<uint(enc.Scratch1)
	for _, nid := range e.ir.Blocks[hdrID].Nodes {
		nd := &e.ir.Nodes[nid]
		if !nd.Dead && nd.Op == t2.OpPhi && nd.Typ.IsInt() && nd.PhysReg != t2.RegNone {
			used |= 1 << uint(nd.PhysReg)
		}
	}
	if fp.LimNode != t2.NoVal && e.ir.Nodes[fp.LimNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[fp.LimNode].PhysReg)
	}
	if fp.BaseNode != t2.NoVal && e.ir.Nodes[fp.BaseNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[fp.BaseNode].PhysReg)
	}
	if fp.ValNode != t2.NoVal && e.ir.Nodes[fp.ValNode].PhysReg != t2.RegNone {
		used |= 1 << uint(e.ir.Nodes[fp.ValNode].PhysReg)
	}
	pickFree := func() (enc.Reg, bool) {
		for _, r := range []enc.Reg{enc.X5, enc.X6, enc.X7, enc.X10, enc.X11, enc.X12, enc.X13, enc.X14, enc.X15, enc.X16, enc.X17, enc.X28, enc.X29} {
			if used&(1<<uint(r)) == 0 {
				used |= 1 << uint(r)
				return r, true
			}
		}
		return 0, false
	}
	rRem, ok1 := pickFree()
	rDst, ok2 := pickFree()
	rVL, ok3 := pickFree()
	rBytes, ok4 := pickFree()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return false
	}

	idxReg := enc.Reg(idxLoc.PhysReg)
	var bailSites []int
	e.loadValGP(fp.LimNode, enc.Scratch0)
	e.a.ZeroExtend32(enc.Scratch0, enc.Scratch0)
	e.a.ZeroExtend32(rRem, idxReg)
	if fp.CmpOp == t2.OpI32LtS {
		e.a.Addiw(enc.Scratch1, idxReg, 0)
		e.a.Addiw(rBytes, enc.Scratch0, 0)
		bailSites = append(bailSites, e.a.BranchLong(enc.GE, enc.Scratch1, rBytes))
	} else {
		bailSites = append(bailSites, e.a.BranchLong(enc.GEU, rRem, enc.Scratch0))
	}
	e.a.Sub(rRem, enc.Scratch0, rRem)
	if fp.ElemSz > 1 {
		e.a.Andi(enc.Scratch0, rRem, int32(fp.ElemSz-1))
		bailSites = append(bailSites, e.a.BranchLong(enc.NE, enc.Scratch0, enc.Zero))
	}
	e.computeGuestVecAddr(fp.BaseNode, idxReg, uint64(fp.BaseConst), rDst)
	e.a.Add(enc.Scratch0, rDst, rRem)
	bailSites = append(bailSites, e.a.BranchLong(enc.LTU, enc.Scratch0, rDst))
	if !e.elideBounds {
		bailSites = append(bailSites, e.a.BranchLong(enc.LTU, rvMemSizeReg, enc.Scratch0))
	}
	e.a.Add(rDst, rvMemBaseReg, rDst)

	elemShift := uint8(0)
	switch fp.ElemSz {
	case 2:
		elemShift = 1
	case 4:
		elemShift = 2
	case 8:
		elemShift = 3
	}
	if elemShift > 0 {
		e.a.Srli(rRem, rRem, elemShift)
	}
	e.a.Addi(rRem, rRem, -1)
	bailSites = append(bailSites, e.a.BranchLong(enc.EQ, rRem, enc.Zero))
	bailSites = append(bailSites, e.a.BranchLong(enc.LT, rRem, enc.Zero))

	if elemShift > 0 {
		e.a.Slli(rBytes, rRem, elemShift)
	} else {
		e.a.Addi(rBytes, rRem, 0)
	}
	e.a.Addw(idxReg, idxReg, rBytes)
	e.a.ZeroExtend32(idxReg, idxReg)

	// Splat scalar fill value into v0 once with maximum vl, then strip-mine vse.
	e.loadValGP(fp.ValNode, enc.Scratch0)
	vtype := enc.VType(sew, enc.LMUL4, true, true)
	e.a.Vsetvli(enc.Zero, rRem, vtype)
	e.a.VmvVX(enc.V0, enc.Scratch0)

	loopTop := e.a.Len()
	e.a.Vsetvli(rVL, rRem, vtype)
	e.a.Vse(enc.V0, rDst, elemBits)
	e.a.Sub(rRem, rRem, rVL)
	if elemShift > 0 {
		e.a.Slli(rBytes, rVL, elemShift)
	} else {
		e.a.Addi(rBytes, rVL, 0)
	}
	e.a.Add(rDst, rDst, rBytes)
	e.a.Branch(enc.NE, rRem, enc.Zero, int32(loopTop-e.a.Len()))

	donePos := e.a.Len()
	for _, site := range bailSites {
		if err := e.a.PatchLong(site, int64(donePos)); err != nil {
			e.err = err
		}
	}
	e.rvvLoopsEmitted++
	return true
}

func (e *t2RV64Emitter) computeGuestVecAddr(baseNode uint16, idxReg enc.Reg, constOff uint64, dst enc.Reg) {
	if baseNode != t2.NoVal {
		e.loadValGP(baseNode, dst)
		e.a.Addw(dst, dst, idxReg)
		e.a.ZeroExtend32(dst, dst)
	} else {
		e.a.ZeroExtend32(dst, idxReg)
	}
	if constOff != 0 {
		e.a.Constant64(enc.Scratch0, int64(constOff))
		e.a.Add(dst, dst, enc.Scratch0)
	}
}
