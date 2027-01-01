// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// Strict IEEE-754 bit-exact outer-loop 2-row f64x2 NEON vectorizer for arm64.
//
// Matches nested matrix-vector / dot-product reductions of the form:
//   for i = i0; i != iLim; i += 8:       // outerHdr -> innerHdr -> outerLatch
//     acc = dst[i]  (or 0.0)
//     for j = j0; j != jLim; j += 8*U:   // U in {1, 2, 4}
//       for k = 0..U-1:
//         acc = acc + A[rowPtr + j + 8*k] * X[xBase + j + 8*k]
//         (optional: dst[i] = acc)
//     rowPtr += strideA
//
// Processes 2 independent rows (i and i+1) simultaneously in one 128-bit f64x2
// NEON vector (FMUL.2D + FADD.2D, no FMA), preserving exact IEEE-754 rounding
// and accumulation order for each row while halving X loads and hoisting dst
// stores out of the inner loop behind runtime bounds & non-aliasing guards.

type outerStepPhi struct {
	phiID uint16
	reg   Reg
	step  uint32
}

type outerF64MatvecSpec struct {
	outerHdr   uint16
	innerHdr   uint16
	outerLatch uint16
	outerExit  uint16

	stepPhis  [6]outerStepPhi
	nStepPhis int

	iPhiIdx     int    // index in stepPhis for row index (step == 1) or byte-offset (step == 8)
	iStepIsElem bool   // true if iPhi steps by 1 element (dstAddr = dstBase + (iPhi << 3)), false if step == 8 bytes
	ptrAIdx     int    // index in stepPhis for row pointer A (step == strideA)
	strideA   uint32 // constant byte stride between consecutive rows of A
	dstBase   uint16 // railIRNoVal if dstAddr IS stepPhis[iPhiIdx], else invariant base node
	dstBaseR  Reg    // reg of dstBase if dstBase != railIRNoVal
	accIsZero bool   // true if acc starts at 0.0, false if loaded from dstAddr

	iLimitNode uint16
	iLimitReg  Reg
	iLimitIsC  bool
	iLimitC    uint32

	j0IsConst  bool
	j0Const    uint32
	j0Reg      Reg
	jStep      uint32
	jLimitIsC  bool
	jLimitC    uint32
	jLimitReg  Reg

	xBaseIsC bool
	xBaseC   uint32
	xBaseReg Reg
}

// isNeonOuterF64MatvecInner reports whether 1-block inner loop hdrID is the
// inner dot-product loop of an outer-loop 2-row f64x2 matvec candidate, so
// unrollSmallInnerLoops preserves its clean 1-block form.
func (zColdNeon) isNeonOuterF64MatvecInner(f *irFunc, innerID uint16) bool {
	ib := &f.Blocks[innerID]
	if !ib.IsLoopHdr || ib.Term != irTermBranch || len(ib.Preds) != 2 || ib.TermCond == railIRNoVal {
		return false
	}
	if (ib.Succ0 == innerID) == (ib.Succ1 == innerID) {
		return false
	}
	var outerID uint16 = railIRNoBlock
	for _, p := range ib.Preds {
		if p != innerID {
			outerID = p
			break
		}
	}
	if outerID == railIRNoBlock || int(outerID) >= len(f.Blocks) {
		return false
	}
	_, ok := matchOuterF64Matvec(f, outerID, false)
	return ok
}

func matchOuterF64Matvec(f *irFunc, outerID uint16, requireRegAlloc bool) (outerF64MatvecSpec, bool) {
	var sp outerF64MatvecSpec
	ob := &f.Blocks[outerID]
	if !ob.IsLoopHdr || ob.Term != irTermJump || len(ob.Preds) != 2 || ob.Succ0 == railIRNoBlock || len(ob.Nodes) > 16 {
		return sp, false
	}
	innerID := ob.Succ0
	if innerID == outerID || int(innerID) >= len(f.Blocks) {
		return sp, false
	}
	ib := &f.Blocks[innerID]
	if !ib.IsLoopHdr || ib.Term != irTermBranch || len(ib.Preds) != 2 || ib.TermCond == railIRNoVal {
		return sp, false
	}
	// Allow either direct 1-block self-loop (innerID -> innerID) or an empty
	// critical-edge backedge trampoline (innerID -> backPred -> innerID).
	innerBackPred := innerID
	outerLatch := railIRNoBlock
	if ib.Succ0 == innerID && ib.Succ1 != innerID {
		outerLatch = ib.Succ1
	} else if ib.Succ1 == innerID && ib.Succ0 != innerID {
		outerLatch = ib.Succ0
	} else {
		isBackTramp := func(c uint16) bool {
			if c == railIRNoBlock || int(c) >= len(f.Blocks) {
				return false
			}
			cb := &f.Blocks[c]
			return !cb.IsLoopHdr && len(cb.Preds) == 1 && cb.Preds[0] == innerID && len(cb.Phis) == 0 && len(cb.Nodes) == 0 && cb.Term == irTermJump && cb.Succ0 == innerID
		}
		if isBackTramp(ib.Succ0) && !isBackTramp(ib.Succ1) {
			innerBackPred = ib.Succ0
			outerLatch = ib.Succ1
		} else if isBackTramp(ib.Succ1) && !isBackTramp(ib.Succ0) {
			innerBackPred = ib.Succ1
			outerLatch = ib.Succ0
		} else {
			return sp, false
		}
	}
	if len(ib.Nodes) < 6 || len(ib.Nodes) > 64 {
		return sp, false
	}
	// Verify innerHdr's preheader is outerID and its backedge pred is innerBackPred.
	innerHasOuterPred := false
	for _, p := range ib.Preds {
		if p == outerID {
			innerHasOuterPred = true
		} else if p != innerBackPred {
			return sp, false
		}
	}
	if !innerHasOuterPred {
		return sp, false
	}
	if outerLatch == railIRNoBlock || int(outerLatch) >= len(f.Blocks) {
		return sp, false
	}
	lb := &f.Blocks[outerLatch]
	if lb.IsLoopHdr || len(lb.Preds) != 1 || lb.Preds[0] != innerID || lb.Term != irTermBranch || lb.TermCond == railIRNoVal {
		return sp, false
	}
	if (lb.Succ0 == outerID) == (lb.Succ1 == outerID) {
		return sp, false
	}
	outerExit := lb.Succ1
	outerBackTrue := lb.Succ0 == outerID
	if !outerBackTrue {
		outerExit = lb.Succ0
	}
	if outerExit == railIRNoBlock || int(outerExit) >= len(f.Blocks) {
		return sp, false
	}
	// Verify outerLatch is the backedge pred of outerHdr.
	outerHasLatchPred := false
	for _, p := range ob.Preds {
		if p == outerLatch {
			outerHasLatchPred = true
		}
	}
	if !outerHasLatchPred {
		return sp, false
	}

	isOuterInv := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.Nodes) {
			return false
		}
		vn := &f.Nodes[v]
		if vn.Dead {
			return false
		}
		if vn.Op.IsConst() || vn.Op == irParam {
			return true
		}
		if vn.Op == irPhi && vn.Block == outerID {
			pd := &f.Phis[vn.Arg0]
			if pd.InCount == 2 {
				for k := uint16(0); k < pd.InCount; k++ {
					if f.PhiInputs[pd.InStart+uint32(k)].Pred == outerLatch && f.PhiInputs[pd.InStart+uint32(k)].Val == v {
						return true
					}
				}
			}
		}
		return vn.Block != outerID && vn.Block != innerID && vn.Block != outerLatch
	}

	// 1. Collect stepping Phis of outerHdr (all live non-invariant Phis must be mtI32 adding a positive const).
	sp.outerHdr = outerID
	sp.innerHdr = innerID
	sp.outerLatch = outerLatch
	sp.outerExit = outerExit
	sp.iPhiIdx = -1
	sp.ptrAIdx = -1
	sp.dstBase = railIRNoVal
	sp.dstBaseR = regNone

	phiNextID := [6]uint16{}
	for _, pnid := range ob.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return sp, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == outerLatch {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue // self-looping invariant phi
		}
		if sp.nStepPhis >= len(sp.stepPhis) || pnd.Typ != t2.MtI32 || bv == railIRNoVal {
			return sp, false
		}
		if requireRegAlloc {
			if pnd.PhysReg == t2.RegNone || Reg(pnd.PhysReg) == X1 || Reg(pnd.PhysReg) == X16 || Reg(pnd.PhysReg) == X17 {
				return sp, false
			}
		}
		bn := &f.Nodes[bv]
		if bn.Dead || bn.Op != irI32Add {
			return sp, false
		}
		var st uint32
		if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
			st = uint32(f.Nodes[bn.Arg1].Imm64)
		} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI32 {
			st = uint32(f.Nodes[bn.Arg0].Imm64)
		} else {
			return sp, false
		}
		if st == 0 || st > 65536 {
			return sp, false
		}
		idx := sp.nStepPhis
		sp.stepPhis[idx] = outerStepPhi{phiID: pnid, reg: Reg(pnd.PhysReg), step: st}
		phiNextID[idx] = bv
		sp.nStepPhis++
	}
	if sp.nStepPhis < 2 {
		return sp, false
	}

	// 2. Parse outerLatch loop-back condition: iNext != iLimit (or iNext <u iLimit).
	oc := &f.Nodes[lb.TermCond]
	if oc.Dead {
		return sp, false
	}
	ocOp := oc.Op
	if !outerBackTrue {
		ocOp = invertIntCmpOp(ocOp)
	}
	if ocOp != irI32Ne && ocOp != irI32LtU {
		return sp, false
	}
	findStepNext := func(v uint16) int {
		for k := 0; k < sp.nStepPhis; k++ {
			if phiNextID[k] == v {
				return k
			}
		}
		return -1
	}
	if k := findStepNext(oc.Arg0); k >= 0 && (sp.stepPhis[k].step == 8 || sp.stepPhis[k].step == 1) && isOuterInv(oc.Arg1) {
		sp.iPhiIdx = k
		sp.iStepIsElem = sp.stepPhis[k].step == 1
		sp.iLimitNode = oc.Arg1
	} else if ocOp == irI32Ne {
		if k := findStepNext(oc.Arg1); k >= 0 && (sp.stepPhis[k].step == 8 || sp.stepPhis[k].step == 1) && isOuterInv(oc.Arg0) {
			sp.iPhiIdx = k
			sp.iStepIsElem = sp.stepPhis[k].step == 1
			sp.iLimitNode = oc.Arg0
		}
	}
	if sp.iPhiIdx < 0 {
		return sp, false
	}
	if ln := &f.Nodes[sp.iLimitNode]; ln.Op == irConstI32 {
		sp.iLimitIsC = true
		sp.iLimitC = uint32(ln.Imm64)
	} else if requireRegAlloc {
		if ln.PhysReg == t2.RegNone || Reg(ln.PhysReg) == X1 || Reg(ln.PhysReg) == X16 || Reg(ln.PhysReg) == X17 {
			return sp, false
		}
		sp.iLimitReg = Reg(ln.PhysReg)
	}

	// 3. Parse innerHdr Phis: exactly 1 mtI32 stepping Phi (j) and 1 mtF64 acc Phi.
	var jPhi, jNext, jInit, accPhi, accNext, accInit uint16 = railIRNoVal, railIRNoVal, railIRNoVal, railIRNoVal, railIRNoVal, railIRNoVal
	for _, pnid := range ib.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return sp, false
		}
		var initV, backV uint16 = railIRNoVal, railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			in := f.PhiInputs[pd.InStart+uint32(k)]
			if in.Pred == outerID {
				initV = in.Val
			} else if in.Pred == innerBackPred {
				backV = in.Val
			}
		}
		if backV == pnid {
			continue
		}
		if pnd.Typ == t2.MtI32 && jPhi == railIRNoVal {
			jPhi, jInit, jNext = pnid, initV, backV
		} else if pnd.Typ == t2.MtF64 && accPhi == railIRNoVal {
			accPhi, accInit, accNext = pnid, initV, backV
		} else {
			return sp, false
		}
	}
	if jPhi == railIRNoVal || accPhi == railIRNoVal {
		return sp, false
	}
	// Follow jNext back to jPhi through up to 4 chained `i32.add(_, const)` nodes
	// (e.g. clang 4x unrolled `(j + 24) + 8` -> total step 32).
	var jStepSum uint32
	jCur := jNext
	jFound := false
	for hops := 0; hops < 4; hops++ {
		if jCur == railIRNoVal || int(jCur) >= len(f.Nodes) {
			break
		}
		jn := &f.Nodes[jCur]
		if jn.Dead || jn.Op != irI32Add {
			break
		}
		var nextV uint16
		var c uint32
		if f.Nodes[jn.Arg1].Op == irConstI32 {
			nextV = jn.Arg0
			c = uint32(f.Nodes[jn.Arg1].Imm64)
		} else if f.Nodes[jn.Arg0].Op == irConstI32 {
			nextV = jn.Arg1
			c = uint32(f.Nodes[jn.Arg0].Imm64)
		} else {
			break
		}
		jStepSum += c
		if nextV == jPhi {
			jFound = true
			break
		}
		jCur = nextV
	}
	if !jFound {
		return sp, false
	}
	sp.jStep = jStepSum
	if sp.jStep < 8 || sp.jStep > 32 || (sp.jStep&7) != 0 {
		return sp, false
	}
	if j0n := &f.Nodes[jInit]; j0n.Op == irConstI32 {
		sp.j0IsConst = true
		sp.j0Const = uint32(j0n.Imm64)
	} else if isOuterInv(jInit) {
		if requireRegAlloc {
			if j0n.PhysReg == t2.RegNone || Reg(j0n.PhysReg) == X1 || Reg(j0n.PhysReg) == X16 || Reg(j0n.PhysReg) == X17 {
				return sp, false
			}
			sp.j0Reg = Reg(j0n.PhysReg)
		}
	} else {
		return sp, false
	}

	// Parse innerHdr exit condition: jNext != jLimit or jNext <u jLimit.
	ic := &f.Nodes[ib.TermCond]
	if ic.Dead {
		return sp, false
	}
	icOp := ic.Op
	if ib.Succ1 == innerBackPred {
		icOp = invertIntCmpOp(icOp)
	}
	if icOp != irI32Ne && icOp != irI32LtU {
		return sp, false
	}
	var jLimNode uint16 = railIRNoVal
	if ic.Arg0 == jNext && isOuterInv(ic.Arg1) {
		jLimNode = ic.Arg1
	} else if icOp == irI32Ne && ic.Arg1 == jNext && isOuterInv(ic.Arg0) {
		jLimNode = ic.Arg0
	} else {
		return sp, false
	}
	if jln := &f.Nodes[jLimNode]; jln.Op == irConstI32 {
		sp.jLimitIsC = true
		sp.jLimitC = uint32(jln.Imm64)
	} else if requireRegAlloc {
		if jln.PhysReg == t2.RegNone || Reg(jln.PhysReg) == X1 || Reg(jln.PhysReg) == X16 || Reg(jln.PhysReg) == X17 {
			return sp, false
		}
		sp.jLimitReg = Reg(jln.PhysReg)
	}
	if sp.jStep == 24 && (!sp.jLimitIsC || !sp.j0IsConst || sp.jLimitC <= sp.j0Const || (sp.jLimitC-sp.j0Const)%24 != 0) {
		return sp, false
	}

	// 4. Identify dstAddr and accInit in outerHdr.
	var dstAddrNode uint16 = railIRNoVal
	matchDstAddr := func(addr uint16) bool {
		if addr == railIRNoVal || int(addr) >= len(f.Nodes) {
			return false
		}
		iPhiID := sp.stepPhis[sp.iPhiIdx].phiID
		isRowByteOff := func(v uint16) bool {
			if !sp.iStepIsElem {
				return v == iPhiID
			}
			if v == railIRNoVal || int(v) >= len(f.Nodes) {
				return false
			}
			vn := &f.Nodes[v]
			return vn.Op == irI32Shl && vn.Arg0 == iPhiID && vn.Arg1 != railIRNoVal && f.Nodes[vn.Arg1].Op == irConstI32 && f.Nodes[vn.Arg1].Imm64 == 3
		}
		if !sp.iStepIsElem && addr == iPhiID {
			sp.dstBase = railIRNoVal
			return true
		}
		an := &f.Nodes[addr]
		if an.Op == irI32Add {
			if isRowByteOff(an.Arg0) && isOuterInv(an.Arg1) {
				sp.dstBase = an.Arg1
				return true
			}
			if isRowByteOff(an.Arg1) && isOuterInv(an.Arg0) {
				sp.dstBase = an.Arg0
				return true
			}
		}
		return false
	}
	if an := &f.Nodes[accInit]; an.Op == irConstF64 && an.Imm64 == 0 {
		sp.accIsZero = true
	} else if an.Op == irLoad && an.Sub == irMemF64 && an.Imm32 == 0 && an.Block == outerID {
		if !matchDstAddr(an.Arg0) {
			return sp, false
		}
		dstAddrNode = an.Arg0
	} else {
		return sp, false
	}

	// Verify outerHdr has no side effects (stores/calls).
	for _, nid := range ob.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == irStore || nd.Op == irCall || nd.Op == irCallIndirect || nd.Op == irMemCopy || nd.Op == irMemFill || nd.Op == irMemGrow || nd.Op == irUnreachable {
			return sp, false
		}
	}

	// 5. Walk innerHdr f64.add chain backward from accNext to accPhi (length == unroll = jStep/8).
	unroll := int(sp.jStep / 8)
	var muls [4]uint16
	cur := accNext
	for k := unroll - 1; k >= 0; k-- {
		if cur == railIRNoVal || int(cur) >= len(f.Nodes) {
			return sp, false
		}
		cn := &f.Nodes[cur]
		if cn.Dead || cn.Op != irF64Add || cn.Block != innerID {
			return sp, false
		}
		var prevAcc, mulID uint16
		if k == 0 {
			if cn.Arg0 == accPhi {
				prevAcc, mulID = cn.Arg0, cn.Arg1
			} else if cn.Arg1 == accPhi {
				prevAcc, mulID = cn.Arg1, cn.Arg0
			} else {
				return sp, false
			}
		} else {
			if f.Nodes[cn.Arg0].Op == irF64Add && f.Nodes[cn.Arg1].Op == irF64Mul {
				prevAcc, mulID = cn.Arg0, cn.Arg1
			} else if f.Nodes[cn.Arg1].Op == irF64Add && f.Nodes[cn.Arg0].Op == irF64Mul {
				prevAcc, mulID = cn.Arg1, cn.Arg0
			} else {
				return sp, false
			}
		}
		mn := &f.Nodes[mulID]
		if mn.Dead || mn.Op != irF64Mul || mn.Block != innerID {
			return sp, false
		}
		muls[k] = mulID
		cur = prevAcc
	}
	if cur != accPhi {
		return sp, false
	}

	// Helper to decompose an innerHdr f64 load address into (baseNode, offFromJ).
	decompInnerLoad := func(ldID uint16) (baseNode uint16, off uint32, ok bool) {
		if ldID == railIRNoVal || int(ldID) >= len(f.Nodes) {
			return railIRNoVal, 0, false
		}
		ln := &f.Nodes[ldID]
		if ln.Dead || ln.Op != irLoad || ln.Block != innerID || (ln.Sub&^irMemFlagMask) != irMemF64 {
			return railIRNoVal, 0, false
		}
		flags := ln.Sub & irMemFlagMask
		addr := ln.Arg0
		imm := ln.Imm32
		if flags == irMemHostBaseFlag {
			if addr == railIRNoVal || f.Nodes[addr].Op != irHostBase || f.Nodes[addr].Sub != 0 {
				return railIRNoVal, 0, false
			}
			addr = f.Nodes[addr].Arg0
		} else if flags != 0 {
			return railIRNoVal, 0, false
		}
		// Peel outer `+ const` from `(base + jPhi) + c` into imm (only when the other
		// operand is itself an i32.add, so `constBase + jPhi` is not peeled).
		if an := &f.Nodes[addr]; an.Op == irI32Add {
			if f.Nodes[an.Arg1].Op == irConstI32 && f.Nodes[an.Arg0].Op == irI32Add {
				imm += uint32(f.Nodes[an.Arg1].Imm64)
				addr = an.Arg0
			} else if f.Nodes[an.Arg0].Op == irConstI32 && f.Nodes[an.Arg1].Op == irI32Add {
				imm += uint32(f.Nodes[an.Arg0].Imm64)
				addr = an.Arg1
			}
		}
		// Expect addr == base + (jPhi + c) or base + jPhi.
		an := &f.Nodes[addr]
		if an.Op != irI32Add {
			return railIRNoVal, 0, false
		}
		extractJOff := func(v uint16) (uint32, bool) {
			if v == jPhi {
				return 0, true
			}
			vn := &f.Nodes[v]
			if vn.Op == irI32Add {
				if vn.Arg0 == jPhi && f.Nodes[vn.Arg1].Op == irConstI32 {
					return uint32(f.Nodes[vn.Arg1].Imm64), true
				}
				if vn.Arg1 == jPhi && f.Nodes[vn.Arg0].Op == irConstI32 {
					return uint32(f.Nodes[vn.Arg0].Imm64), true
				}
			}
			return 0, false
		}
		if jo, ok := extractJOff(an.Arg1); ok {
			return an.Arg0, jo + imm, true
		}
		if jo, ok := extractJOff(an.Arg0); ok {
			return an.Arg1, jo + imm, true
		}
		return railIRNoVal, 0, false
	}

	findOuterPhi := func(v uint16) int {
		for k := 0; k < sp.nStepPhis; k++ {
			if sp.stepPhis[k].phiID == v {
				return k
			}
		}
		return -1
	}

	var xBaseNode uint16 = railIRNoVal
	for k := 0; k < unroll; k++ {
		mn := &f.Nodes[muls[k]]
		b0, o0, ok0 := decompInnerLoad(mn.Arg0)
		b1, o1, ok1 := decompInnerLoad(mn.Arg1)
		if !ok0 || !ok1 || o0 != uint32(k*8) || o1 != uint32(k*8) {
			return sp, false
		}
		// One base must be a stepping outerHdr Phi (ptrA), the other must be outer-invariant (xBase).
		p0, p1 := findOuterPhi(b0), findOuterPhi(b1)
		var aIdx int
		var xb uint16
		if p0 >= 0 && p0 != sp.iPhiIdx && isOuterInv(b1) {
			aIdx, xb = p0, b1
		} else if p1 >= 0 && p1 != sp.iPhiIdx && isOuterInv(b0) {
			aIdx, xb = p1, b0
		} else {
			return sp, false
		}
		if k == 0 {
			sp.ptrAIdx = aIdx
			sp.strideA = sp.stepPhis[aIdx].step
			xBaseNode = xb
		} else if aIdx != sp.ptrAIdx || xb != xBaseNode {
			return sp, false
		}
	}
	if sp.ptrAIdx < 0 || xBaseNode == railIRNoVal {
		return sp, false
	}
	if xn := &f.Nodes[xBaseNode]; xn.Op == irConstI32 {
		sp.xBaseIsC = true
		sp.xBaseC = uint32(xn.Imm64)
	} else if requireRegAlloc {
		if xn.PhysReg == t2.RegNone || Reg(xn.PhysReg) == X1 || Reg(xn.PhysReg) == X16 || Reg(xn.PhysReg) == X17 {
			return sp, false
		}
		sp.xBaseReg = Reg(xn.PhysReg)
	}

	// 6. Verify all stores/side-effects in innerHdr and outerLatch only store final/intermediate acc to dstAddr.
	sawStore := false
	checkStore := func(nd *irNode, mustBeFinal bool) bool {
		if nd.Sub != irMemF64 || nd.Imm32 != 0 {
			return false
		}
		if dstAddrNode == railIRNoVal {
			if !matchDstAddr(nd.Arg0) {
				return false
			}
			dstAddrNode = nd.Arg0
		} else if nd.Arg0 != dstAddrNode {
			return false
		}
		if mustBeFinal && nd.Arg1 != accNext {
			return false
		}
		sawStore = true
		return true
	}
	for _, nid := range ib.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		switch nd.Op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow, irUnreachable:
			return sp, false
		case irStore:
			if !checkStore(nd, false) {
				return sp, false
			}
		}
	}
	for _, nid := range lb.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		switch nd.Op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow, irUnreachable:
			return sp, false
		case irStore:
			if !checkStore(nd, true) {
				return sp, false
			}
		}
	}
	if !sawStore {
		return sp, false
	}
	if sp.dstBase != railIRNoVal && requireRegAlloc {
		dn := &f.Nodes[sp.dstBase]
		if dn.PhysReg == t2.RegNone || Reg(dn.PhysReg) == X1 || Reg(dn.PhysReg) == X16 || Reg(dn.PhysReg) == X17 {
			return sp, false
		}
		sp.dstBaseR = Reg(dn.PhysReg)
	}
	return sp, true
}

func (e *zColdVecEmit) tryEmitNeonOuterF64MatvecPreLoop(outerID uint16) int {
	if !e.f.guardMode || e.ir.MemAddr64 {
		return -1
	}
	sp, ok := matchOuterF64Matvec(e.ir, outerID, true)
	if !ok {
		return -1
	}
	gpM, fpM := e.collectEdgeMoves(sp.outerLatch, outerID)
	if len(gpM) != 0 || len(fpM) != 0 {
		return -1
	}
	// Ensure no value defined inside outerHdr/innerHdr/outerLatch escapes live into outerExit
	// except outerHdr's stepping Phis (which our 2-row loop keeps updated!).
	inOuter := func(bid uint16) bool {
		return bid == sp.outerHdr || bid == sp.innerHdr || bid == sp.outerLatch
	}
	isStepPhi := func(v uint16) bool {
		for k := 0; k < sp.nStepPhis; k++ {
			if sp.stepPhis[k].phiID == v {
				return true
			}
		}
		return false
	}
	isSelfInvPhi := func(v uint16) bool {
		nd := &e.ir.Nodes[v]
		if nd.Op != irPhi || nd.Block != sp.outerHdr {
			return false
		}
		pd := &e.ir.Phis[nd.Arg0]
		for k := uint16(0); k < pd.InCount; k++ {
			if e.ir.PhiInputs[pd.InStart+uint32(k)].Pred == sp.outerLatch && e.ir.PhiInputs[pd.InStart+uint32(k)].Val == v {
				return true
			}
		}
		return false
	}
	// Collect registers live across [outerHdr.StartPos, outerLatch.EndPos] so we
	// pick 100% collision-free caller-saved GP and FP scratch registers.
	var liveGP, liveFP regMask
	oStart := e.ir.Blocks[sp.outerHdr].StartPos
	oEnd := e.ir.Blocks[sp.outerLatch].EndPos
	if e.ir.Blocks[sp.innerHdr].EndPos > oEnd {
		oEnd = e.ir.Blocks[sp.innerHdr].EndPos
	}
	for i := range e.ir.Intervals {
		iv := &e.ir.Intervals[i]
		if iv.End < oStart || iv.Start > oEnd {
			continue
		}
		nd := &e.ir.Nodes[iv.Val]
		if inOuter(nd.Block) && iv.End > oEnd && !isStepPhi(iv.Val) && !isSelfInvPhi(iv.Val) {
			return -1
		}
		if nd.PhysReg != t2.RegNone {
			if iv.IsFloat {
				liveFP = liveFP.add(Reg(nd.PhysReg))
			} else {
				liveGP = liveGP.add(Reg(nd.PhysReg))
			}
		}
	}
	// Also exclude regs used by our spec inputs.
	for k := 0; k < sp.nStepPhis; k++ {
		liveGP = liveGP.add(sp.stepPhis[k].reg)
	}
	if sp.dstBaseR != regNone {
		liveGP = liveGP.add(sp.dstBaseR)
	}
	if !sp.iLimitIsC {
		liveGP = liveGP.add(sp.iLimitReg)
	}
	if !sp.j0IsConst {
		liveGP = liveGP.add(sp.j0Reg)
	}
	if !sp.jLimitIsC {
		liveGP = liveGP.add(sp.jLimitReg)
	}
	if !sp.xBaseIsC {
		liveGP = liveGP.add(sp.xBaseReg)
	}

	// Pick 5 free caller-saved GP scratch regs (rRows, rInnerCnt, rA0, rA1, rX) + 4 free FP regs (vAcc, vA0, vA1, vX).
	gpPool := [...]Reg{X0, X2, X3, X4, X5, X6, X7, X8, X9, X10, X11, X12, X13, X14, X15}
	var freeGP [5]Reg
	nGP := 0
	for _, r := range gpPool {
		if !liveGP.has(r) {
			freeGP[nGP] = r
			nGP++
			if nGP == len(freeGP) {
				break
			}
		}
	}
	if nGP < len(freeGP) {
		return -1
	}
	fpPool := [...]Reg{0, 1, 2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
	var freeFP [4]Reg
	nFP := 0
	for _, r := range fpPool {
		if !liveFP.has(r) {
			freeFP[nFP] = r
			nFP++
			if nFP == len(freeFP) {
				break
			}
		}
	}
	if nFP < len(freeFP) {
		return -1
	}

	rRows, rInnerCnt, rA0, rA1, rX := freeGP[0], freeGP[1], freeGP[2], freeGP[3], freeGP[4]
	vAcc, vA0, vA1, vX := freeFP[0], freeFP[1], freeFP[2], freeFP[3]
	rIPhi := sp.stepPhis[sp.iPhiIdx].reg
	rAPhi := sp.stepPhis[sp.ptrAIdx].reg

	a := e.f.a
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()

	var skips []int
	loadU32 := func(dst Reg, isC bool, c uint32, src Reg) {
		if isC {
			a.MovImm32(dst, int32(c))
		} else {
			a.MovReg32(dst, src)
		}
	}

	// 1. Compute remaining outer rows (rRows >= 2) and remaining outer bytes (X16 = rRows * 8).
	loadU32(X16, sp.iLimitIsC, sp.iLimitC, sp.iLimitReg)
	a.Subs32(X16, X16, rIPhi)
	skips = append(skips, a.Bcond(a64.CondLS)) // iLimit <= iCur (unsigned)
	if sp.iStepIsElem {
		a.CmpImm32(X16, 2)
		skips = append(skips, a.Bcond(a64.CondCC)) // < 2 rows
		a.MovReg32(rRows, X16)
		a.LslImm64(X16, rRows, 3) // X16 = remBytes (rRows * 8)
	} else {
		a.TstImm32(X16, 7)
		skips = append(skips, a.Bcond(a64.CondNE))
		a.CmpImm32(X16, 16)
		skips = append(skips, a.Bcond(a64.CondCC)) // < 2 rows
		a.LsrImm32(rRows, X16, 3)                  // rRows = remRows (>= 2)
	}

	// 2. Compute inner bytes: X17 = jLimit - j0 (must be >= 8 and multiple of jStep).
	loadU32(X17, sp.jLimitIsC, sp.jLimitC, sp.jLimitReg)
	loadU32(X1, sp.j0IsConst, sp.j0Const, sp.j0Reg)
	a.Subs32(X17, X17, X1)
	skips = append(skips, a.Bcond(a64.CondLS))
	if sp.jStep == 16 || sp.jStep == 32 {
		a.TstImm32(X17, uint32(sp.jStep-1))
	} else {
		a.TstImm32(X17, 7)
	}
	skips = append(skips, a.Bcond(a64.CondNE))
	a.LsrImm32(rInnerCnt, X17, 3) // rInnerCnt = inner f64 elements (>= 1)

	// 3. Load current linear memory byte size into rX temporarily for bounds checks,
	//    and check non-aliasing of dst [dstStart, dstEnd) against A and X.
	//    X16 = remBytes (rRows*8), X17 = innerBytes, X1 = j0.
	//    Compute dstStart in rA0 (64-bit zero-extended), dstEnd = dstStart + remBytes in rA1.
	if sp.dstBase != railIRNoVal {
		if sp.iStepIsElem {
			a.LslImm64(rA0, rIPhi, 3)
			a.Add32(rA0, sp.dstBaseR, rA0)
		} else {
			a.Add32(rA0, sp.dstBaseR, rIPhi)
		}
	} else {
		a.MovReg32(rA0, rIPhi)
	}
	a.Add64(rA1, rA0, X16) // dstEnd (64-bit, exact)

	// Load memBytes into rX.
	a.SubImm64(rX, linMemReg, uint32(bdCurBytes))
	a.Load64(rX, rX, 0)
	// dstEnd <= memBytes
	a.CmpReg64(rA1, rX)
	skips = append(skips, a.Bcond(a64.CondHI))

	// Check X range: xStart = uint32(xBase + j0), xEnd = xStart + innerBytes <= memBytes,
	// and disjoint from [dstStart, dstEnd).
	loadU32(X16, sp.xBaseIsC, sp.xBaseC, sp.xBaseReg)
	a.Add64(X16, X16, X1) // xStart (64-bit, no wrap check via <= 0xFFFFFFFF below)
	a.Add64(X1, X16, X17) // xEnd (64-bit)
	a.CmpReg64(X1, rX)
	skips = append(skips, a.Bcond(a64.CondHI))
	// Disjoint: dstEnd <= xStart || xEnd <= dstStart.
	a.CmpReg64(rA1, X16)
	xDisj1 := a.Bcond(a64.CondLS)
	a.CmpReg64(X1, rA0)
	skips = append(skips, a.Bcond(a64.CondHI))
	a.PatchBranch19(xDisj1, a.Len())

	// Check A range: aStart = uint32(ptrA) + j0, aSpan = (remRows - 1)*strideA + innerBytes,
	// aEnd = aStart + aSpan <= memBytes, and disjoint from [dstStart, dstEnd).
	loadU32(X1, sp.j0IsConst, sp.j0Const, sp.j0Reg)
	a.MovReg32(X16, rAPhi)
	a.Add64(X16, X16, X1) // aStart (64-bit)
	a.SubImm64(X1, rRows, 1)
	a.MovImm64(rA1, uint64(sp.strideA))
	a.Mul64(X1, X1, rA1)
	a.Add64(X1, X1, X17)  // aSpan
	a.Add64(X1, X16, X1)  // aEnd
	a.CmpReg64(X1, rX)
	skips = append(skips, a.Bcond(a64.CondHI))
	// Recompute dstEnd in rA1 (rA0 + rRows*8) for A-vs-dst disjointness.
	a.LslImm64(rA1, rRows, 3)
	a.Add64(rA1, rA0, rA1)
	a.CmpReg64(rA1, X16)
	aDisj1 := a.Bcond(a64.CondLS)
	a.CmpReg64(X1, rA0)
	skips = append(skips, a.Bcond(a64.CondHI))
	a.PatchBranch19(aDisj1, a.Len())

	// 4. All guards passed! Enter 2-row f64x2 NEON outer loop.
	//    Keep rRows = number of remaining rows (decremented by 2 per outer iter).
	//    Outer loop runs while rRows >= 2.
	outerLoopOff := a.Len()
	// Compute host pointers:
	//   X16 = linMemReg + uint32(dstBase + iCur)
	//   rA0 = linMemReg + uint32(ptrA + j0)
	//   rA1 = rA0 + strideA
	//   rX  = linMemReg + uint32(xBase + j0)
	if sp.dstBase != railIRNoVal {
		if sp.iStepIsElem {
			a.LslImm64(X16, rIPhi, 3)
			a.Add32(X16, sp.dstBaseR, X16)
		} else {
			a.Add32(X16, sp.dstBaseR, rIPhi)
		}
	} else {
		a.MovReg32(X16, rIPhi)
	}
	a.Add64(X16, linMemReg, X16)

	loadU32(X1, sp.j0IsConst, sp.j0Const, sp.j0Reg)
	a.Add32(rA0, rAPhi, X1)
	a.Add64(rA0, linMemReg, rA0)
	a.MovImm64(rA1, uint64(sp.strideA))
	a.Add64(rA1, rA0, rA1)

	loadU32(rX, sp.xBaseIsC, sp.xBaseC, sp.xBaseReg)
	a.Add32(rX, rX, X1)
	a.Add64(rX, linMemReg, rX)

	// Load initial 2-row accumulator {y[i], y[i+1]} into vAcc.
	if sp.accIsZero {
		a.FmovFromGpr(vAcc, a64.ZR, true)
		a.NeonZip1D(vAcc, vAcc, vAcc)
	} else {
		a.LdrQ(vAcc, X16, 0)
	}

	// Inner f64x2 loop: 2x unrolled (16B/iter) + 1-element scalar-pair tail.
	a.MovReg64(X17, rInnerCnt)
	a.CmpImm64(X17, 2)
	skipUnroll := a.Bcond(a64.CondCC)
	inner2Off := a.Len()
	// Step 0 (offset 0)
	a.FLoadDisp(vA0, rA0, 0, true)
	a.FLoadDisp(vA1, rA1, 0, true)
	a.NeonZip1D(vA0, vA0, vA1)
	a.FLoadDisp(vX, rX, 0, true)
	a.NeonZip1D(vX, vX, vX)
	a.NeonFmul(vA0, vA0, vX, true)
	a.NeonFadd(vAcc, vAcc, vA0, true)
	// Step 1 (offset 8)
	a.FLoadDisp(vA0, rA0, 8, true)
	a.FLoadDisp(vA1, rA1, 8, true)
	a.NeonZip1D(vA0, vA0, vA1)
	a.FLoadDisp(vX, rX, 8, true)
	a.NeonZip1D(vX, vX, vX)
	a.NeonFmul(vA0, vA0, vX, true)
	a.NeonFadd(vAcc, vAcc, vA0, true)
	a.AddImm64(rA0, rA0, 16)
	a.AddImm64(rA1, rA1, 16)
	a.AddImm64(rX, rX, 16)
	a.SubImm64(X17, X17, 2)
	a.CmpImm64(X17, 2)
	brInner2 := a.Bcond(a64.CondCS)
	a.PatchBranch19(brInner2, inner2Off)

	a.PatchBranch19(skipUnroll, a.Len())
	skipTail := a.Cbz64(X17)
	a.FLoadDisp(vA0, rA0, 0, true)
	a.FLoadDisp(vA1, rA1, 0, true)
	a.NeonZip1D(vA0, vA0, vA1)
	a.FLoadDisp(vX, rX, 0, true)
	a.NeonZip1D(vX, vX, vX)
	a.NeonFmul(vA0, vA0, vX, true)
	a.NeonFadd(vAcc, vAcc, vA0, true)
	a.PatchBranch19(skipTail, a.Len())

	// Store both completed row accumulators {y[i], y[i+1]} ONCE!
	a.StrQ(X16, 0, vAcc)

	// Advance ALL stepping outerHdr Phi registers by 2 * step.
	for k := 0; k < sp.nStepPhis; k++ {
		st2 := sp.stepPhis[k].step * 2
		r := sp.stepPhis[k].reg
		if st2 <= 4095 {
			a.AddImm32(r, r, st2)
		} else {
			a.MovImm32(X17, int32(st2))
			a.Add32(r, r, X17)
		}
	}
	a.SubImm64(rRows, rRows, 2)
	a.CmpImm64(rRows, 2)
	brOuter := a.Bcond(a64.CondCS)
	a.PatchBranch19(brOuter, outerLoopOff)

	// If rRows == 0 (all rows completed!), jump directly to outerExit!
	doneBr := a.Cbz64(rRows)
	e.branchPatches = append(e.branchPatches, irBranchPatch{
		at:      doneBr,
		target:  sp.outerExit,
		isB19:   true,
		stubIdx: -1,
	})

	scalarOff := a.Len()
	for _, s := range skips {
		a.PatchBranch19(s, scalarOff)
	}
	return scalarOff
}
