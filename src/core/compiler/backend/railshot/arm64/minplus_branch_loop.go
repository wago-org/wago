// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var minPlusBranchLoopEnabled = true

// minPlusBranchPlan represents a 2x-unrolled conditional-store min-plus or max-plus loop:
//   - Forward signed min-plus (Floyd-Warshall):
//     block { cand = src[k] + *pivot; if cand >=s dst[k] br 0; dst[k] = cand } end (k=0,1)
//     dst += 8; src += 8; cnt += 2; br_if(cnt != limit)
//   - Backward unsigned max-plus (0/1 Knapsack DP):
//     block { cand = val + *(idx+srcInv+srcBias-4k); if cand <=u *(idx+dstBias-4k) br 0; *(idx+dstBias-4k) = cand } end (k=0,1)
//     idx -= 8; br_if(idx + limitLocal != 0)
type minPlusBranchPlan struct {
	backward    bool // false = forward +4 signed min (SminS), true = backward -4 unsigned max (UmaxS)
	dstPtr      int  // i32 ptr local (+8 forward, or idx local -8 backward)
	srcPtr      int  // i32 ptr local (+8 forward, or same as dstPtr backward)
	srcInv      int  // optional invariant local added to srcPtr (-1 if none)
	dstBias     uint32
	srcBias     uint32
	pivotLocal  int  // invariant local (address if pivotIsLoad, else value)
	pivotIsLoad bool // true if *pivotLocal is loaded from memory
	cntLocal    int  // forward counter local (+2), or -1 if backward
	limitLocal  int  // invariant limit local (cnt != limitLocal forward, or idx + limitLocal != 0 backward)
}

type mpNode struct {
	op   byte
	a, b int16
	v    uint32
}

func (f *fn) inspectMinPlusBranchLoop(source *wasm.Reader) (p minPlusBranchPlan, ok bool) {
	if f.nLocals > 32 {
		return p, false
	}
	for _, t := range f.localType {
		if t != mtI32 {
			return p, false
		}
	}
	scan := *source
	start := scan.Offset()
	var nodes [96]mpNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = mpNode{op: 0x20, a: int16(i)}
		values[i] = i
	}
	var stack [16]int
	depth := 0
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	addNode := func(nd mpNode) int {
		if n == len(nodes) {
			return -1
		}
		nodes[n] = nd
		n++
		return n - 1
	}

	type blkUpdate struct {
		cmpOp  byte // 0x4e (ge_s) or 0x4d (le_u)
		cand   int
		dstLd  int
		stAddr int
		stVal  int
	}
	var updates [2]blkUpdate
	nUpd := 0
	inBlock := false
	var curUpd blkUpdate
	sawBrIf := false
	sawStore := false

	for scan.Offset()-start < 256 {
		op, err := scan.Byte()
		if err != nil {
			return p, false
		}
		switch op {
		case 0x02: // block (void)
			if inBlock || nUpd == 2 || depth != 0 {
				return p, false
			}
			bt, err := scan.Byte()
			if err != nil || bt != 0x40 {
				return p, false
			}
			inBlock = true
			curUpd = blkUpdate{}
			sawBrIf = false
			sawStore = false
		case 0x0b: // end
			if !inBlock || !sawBrIf || !sawStore || depth != 0 {
				return p, false
			}
			updates[nUpd] = curUpd
			nUpd++
			inBlock = false
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= f.nLocals {
				return p, false
			}
			if op == 0x20 {
				if values[x] == int(x) {
					entryRead[x] = true
				}
				if !push(values[x]) {
					return p, false
				}
			} else {
				if depth == 0 {
					return p, false
				}
				// Disallow writing a carried induction local inside a conditional block,
				// or any local after a conditional br_if inside the block.
				if inBlock && (entryRead[x] || sawBrIf) {
					return p, false
				}
				values[x] = stack[depth-1]
				written |= 1 << x
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			v, err := scan.I32()
			if err != nil || !push(addNode(mpNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x47, 0x4d, 0x4e:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(mpNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x28: // i32.load
			if depth == 0 || !inBlock || sawBrIf {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off != 0 {
				return p, false
			}
			x := addNode(mpNode{op: op, a: int16(stack[depth-1])})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x36: // i32.store
			if depth < 2 || !inBlock || !sawBrIf || sawStore {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off != 0 {
				return p, false
			}
			depth -= 2
			curUpd.stAddr = stack[depth]
			curUpd.stVal = stack[depth+1]
			sawStore = true
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return p, false
			}
			if inBlock {
				if sawBrIf {
					return p, false
				}
				depth--
				cn := nodes[stack[0]]
				if cn.op != 0x4e && cn.op != 0x4d {
					return p, false
				}
				curUpd.cmpOp = cn.op
				curUpd.cand = int(cn.a)
				curUpd.dstLd = int(cn.b)
				sawBrIf = true
				continue
			}
			// Loop backedge br_if 0; end.
			if nUpd != 2 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return p, false
			}
			if updates[0].cmpOp != updates[1].cmpOp {
				return p, false
			}
			backward := updates[0].cmpOp == 0x4d

			// Identify all carried written locals (must be simple affine inductions).
			type indRec struct {
				local int
				step  int32
			}
			var inds [3]indRec
			nInd := 0
			for loc := 0; loc < f.nLocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if nInd == len(inds) {
					return p, false
				}
				v := nodes[values[loc]]
				if v.op != 0x6a {
					return p, false
				}
				a, b := int(v.a), int(v.b)
				if nodes[a].op == 0x41 {
					a, b = b, a
				}
				if a != loc || nodes[b].op != 0x41 {
					return p, false
				}
				inds[nInd] = indRec{local: loc, step: int32(nodes[b].v)}
				nInd++
			}
			isInv := func(loc int) bool {
				return written&(1<<uint(loc)) == 0
			}
			flatten := func(x, ptrLoc int) (hasPtr bool, invLoc int, bias uint32, valid bool) {
				invLoc = -1
				var walk func(int, int) bool
				walk = func(id, d int) bool {
					if d > 16 {
						return false
					}
					nd := nodes[id]
					switch nd.op {
					case 0x41:
						bias += nd.v
						return true
					case 0x20:
						loc := int(nd.a)
						if loc == ptrLoc {
							if hasPtr {
								return false
							}
							hasPtr = true
							return true
						}
						if isInv(loc) {
							if invLoc >= 0 {
								return false
							}
							invLoc = loc
							return true
						}
						return false
					case 0x6a:
						return walk(int(nd.a), d+1) && walk(int(nd.b), d+1)
					default:
						return false
					}
				}
				return hasPtr, invLoc, bias, walk(x, 0)
			}

			condNode := stack[0]
			cond := nodes[condNode]

			if !backward {
				// Forward Floyd-Warshall: 3 inductions (dst +8, src +8, cnt +2), latch cnt != limitLocal.
				if nInd != 3 || cond.op != 0x47 {
					return p, false
				}
				cntIdx := -1
				for i := 0; i < 3; i++ {
					if inds[i].step == 2 {
						cntIdx = i
						break
					}
				}
				if cntIdx < 0 {
					return p, false
				}
				cntLoc := inds[cntIdx].local
				var limID int
				if int(cond.a) == values[cntLoc] {
					limID = int(cond.b)
				} else if int(cond.b) == values[cntLoc] {
					limID = int(cond.a)
				} else {
					return p, false
				}
				if nodes[limID].op != 0x20 || !isInv(int(nodes[limID].a)) {
					return p, false
				}
				var pLocs [2]int
				np := 0
				for i := 0; i < 3; i++ {
					if i == cntIdx {
						continue
					}
					if inds[i].step != 8 {
						return p, false
					}
					pLocs[np] = inds[i].local
					np++
				}
				// Determine which of pLocs[0], pLocs[1] is dstPtr (stored to in updates[0]).
				dstPtr, srcPtr := pLocs[0], pLocs[1]
				if hasP, inv, _, ok0 := flatten(updates[0].stAddr, dstPtr); !ok0 || !hasP || inv >= 0 {
					dstPtr, srcPtr = pLocs[1], pLocs[0]
				}
				pivotLoc := -1
				pivotIsLoad := false
				var dstBias, srcBias uint32
				var usedLoad [96]bool
				for k := 0; k < 2; k++ {
					u := updates[k]
					if u.stVal != u.cand || nodes[u.dstLd].op != 0x28 {
						return p, false
					}
					usedLoad[u.dstLd] = true
					// dst load addr and store addr must both be dstPtr + dstBias + 4*k.
					hp1, iv1, b1, ok1 := flatten(u.stAddr, dstPtr)
					hp2, iv2, b2, ok2 := flatten(int(nodes[u.dstLd].a), dstPtr)
					if !ok1 || !ok2 || !hp1 || !hp2 || iv1 >= 0 || iv2 >= 0 || b1 != b2 {
						return p, false
					}
					if k == 0 {
						dstBias = b1
					} else if b1 != dstBias+4 {
						return p, false
					}
					// cand must be add(srcLoad, pivot).
					cn := nodes[u.cand]
					if cn.op != 0x6a {
						return p, false
					}
					sNode, pvNode := int(cn.a), int(cn.b)
					checkSrc := func(id int) (uint32, bool) {
						if nodes[id].op != 0x28 {
							return 0, false
						}
						hp, iv, b, ok := flatten(int(nodes[id].a), srcPtr)
						return b, ok && hp && iv < 0
					}
					sb, okS := checkSrc(sNode)
					if !okS {
						sNode, pvNode = pvNode, sNode
						sb, okS = checkSrc(sNode)
					}
					if !okS {
						return p, false
					}
					usedLoad[sNode] = true
					if k == 0 {
						srcBias = sb
					} else if sb != srcBias+4 {
						return p, false
					}
					pn := nodes[pvNode]
					var pl int
					var isLd bool
					if pn.op == 0x28 && nodes[pn.a].op == 0x20 && isInv(int(nodes[pn.a].a)) {
						pl, isLd = int(nodes[pn.a].a), true
						usedLoad[pvNode] = true
					} else if pn.op == 0x20 && isInv(int(pn.a)) {
						pl, isLd = int(pn.a), false
					} else {
						return p, false
					}
					if k == 0 {
						pivotLoc, pivotIsLoad = pl, isLd
					} else if pl != pivotLoc || isLd != pivotIsLoad {
						return p, false
					}
				}
				for i := f.nLocals; i < n; i++ {
					if nodes[i].op == 0x28 && !usedLoad[i] {
						return p, false
					}
				}
				return minPlusBranchPlan{
					backward:    false,
					dstPtr:      dstPtr,
					srcPtr:      srcPtr,
					srcInv:      -1,
					dstBias:     dstBias,
					srcBias:     srcBias,
					pivotLocal:  pivotLoc,
					pivotIsLoad: pivotIsLoad,
					cntLocal:    cntLoc,
					limitLocal:  int(nodes[limID].a),
				}, true
			}

			// Backward unsigned max-plus (0/1 Knapsack DP):
			// 1 induction idx (-8), latch br_if(limitLocal + idx_new).
			if nInd != 1 || inds[0].step != -8 || cond.op != 0x6a {
				return p, false
			}
			idxLoc := inds[0].local
			var limID int
			if int(cond.a) == values[idxLoc] {
				limID = int(cond.b)
			} else if int(cond.b) == values[idxLoc] {
				limID = int(cond.a)
			} else {
				return p, false
			}
			if nodes[limID].op != 0x20 || !isInv(int(nodes[limID].a)) {
				return p, false
			}
			valLoc, srcInv := -1, -1
			var dstBias, srcBias uint32
			var usedLoad [96]bool
			for k := 0; k < 2; k++ {
				u := updates[k]
				if u.stVal != u.cand || nodes[u.dstLd].op != 0x28 {
					return p, false
				}
				usedLoad[u.dstLd] = true
				hp1, iv1, b1, ok1 := flatten(u.stAddr, idxLoc)
				hp2, iv2, b2, ok2 := flatten(int(nodes[u.dstLd].a), idxLoc)
				if !ok1 || !ok2 || !hp1 || !hp2 || iv1 >= 0 || iv2 >= 0 || b1 != b2 {
					return p, false
				}
				if k == 0 {
					dstBias = b1
				} else if b1 != dstBias-4 {
					return p, false
				}
				cn := nodes[u.cand]
				if cn.op != 0x6a {
					return p, false
				}
				sNode, vNode := int(cn.a), int(cn.b)
				if nodes[sNode].op != 0x28 {
					sNode, vNode = vNode, sNode
				}
				if nodes[sNode].op != 0x28 || nodes[vNode].op != 0x20 || !isInv(int(nodes[vNode].a)) {
					return p, false
				}
				usedLoad[sNode] = true
				hpS, ivS, bS, okS := flatten(int(nodes[sNode].a), idxLoc)
				if !okS || !hpS {
					return p, false
				}
				if k == 0 {
					valLoc, srcInv, srcBias = int(nodes[vNode].a), ivS, bS
				} else if int(nodes[vNode].a) != valLoc || ivS != srcInv || bS != srcBias-4 {
					return p, false
				}
			}
			for i := f.nLocals; i < n; i++ {
				if nodes[i].op == 0x28 && !usedLoad[i] {
					return p, false
				}
			}
			return minPlusBranchPlan{
				backward:    true,
				dstPtr:      idxLoc,
				srcPtr:      idxLoc,
				srcInv:      srcInv,
				dstBias:     dstBias,
				srcBias:     srcBias,
				pivotLocal:  valLoc,
				pivotIsLoad: false,
				cntLocal:    -1,
				limitLocal:  int(nodes[limID].a),
			}, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitMinPlusBranchLoop(source *wasm.Reader) {
	if !minPlusBranchLoopEnabled || f.dotLoop != nil || f.pureReduce != nil ||
		len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	p, ok := f.inspectMinPlusBranchLoop(source)
	if !ok {
		return
	}
	oldPinned, oldFPinned := f.pinned, f.fpinned
	var gp [5]Reg
	for i := range gp {
		gp[i] = regNone
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, r := range gp {
			if r != regNone {
				f.release(r)
			}
		}
	}()
	for i := range gp {
		gp[i] = f.allocRegOrNone(0)
		if gp[i] == regNone {
			return
		}
		f.pinned = f.pinned.add(gp[i])
	}
	available := 0
	blocked := f.blockedFRegs(0)
	for _, r := range fpAllocRegs {
		if !blocked.has(r) && f.fregUser[r] == nilNodeID {
			available++
		}
	}
	if available < 3 {
		return
	}

	dst, src, rem, done, memSz := gp[0], gp[1], gp[2], gp[3], gp[4]

	read32 := func(local int, dstReg Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(dstReg, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dstReg, 0)
		} else {
			f.ld32(dstReg, SP, f.localOff(local))
		}
	}
	for _, loc := range []int{p.dstPtr, p.srcPtr, p.srcInv, p.pivotLocal, p.cntLocal, p.limitLocal} {
		if loc >= 0 {
			f.recoverLocal(loc)
			if f.locals[loc].state == lsConstZero {
				_, _, pinned := f.pinReg(loc)
				f.materializeZeroLocal(loc, !pinned)
			}
		}
	}

	var guards [12]int
	ng := 0
	guard := func(cc Cond) { guards[ng] = f.a.Bcond(cc); ng++ }
	f.ld64(memSz, linMemReg, -int32(bdCurBytes))

	if !p.backward {
		// Forward signed min-plus (Floyd-Warshall): rem = limit - cnt (in elements, step 2).
		read32(p.cntLocal, X16)
		read32(p.limitLocal, rem)
		f.a.Sub32(rem, rem, X16)
		f.a.TstImm32(rem, 1)
		guard(condNE)
		// Leave >= 2 elements (1 source iter) for scalar tail.
		f.cmpImm(rem, 6, false)
		guard(condB)
		// done = (rem - 2) &^ 3 (elements, multiple of 4).
		f.a.SubImm32(done, rem, 2)
		f.a.AndImm32(done, done, ^uint32(3))

		// dstStart = uint32(dstPtr + dstBias), srcStart = uint32(srcPtr + srcBias).
		read32(p.dstPtr, dst)
		if p.dstBias != 0 {
			f.a.MovImm64(X16, uint64(p.dstBias))
			f.a.Add32(dst, dst, X16)
		}
		read32(p.srcPtr, src)
		if p.srcBias != 0 {
			f.a.MovImm64(X16, uint64(p.srcBias))
			f.a.Add32(src, src, X16)
		}
		// doneBytes in rem = done << 2.
		f.a.LslImm64(rem, done, 2)
		// Bounds & 32-bit wrap for dst and src.
		for _, base := range []Reg{dst, src} {
			f.a.Add64(X16, base, rem)
			f.a.MovImm64(X17, 1<<32)
			f.cmpRR(X16, X17, true)
			guard(condA)
			f.cmpRR(X16, memSz, true)
			guard(condA)
		}
		// Non-overlap between dst and src (allow exact equality dst == src!).
		f.cmpRR(dst, src, true)
		samePtr := f.a.Bcond(condE)
		f.a.Add64(X16, dst, rem)
		f.cmpRR(X16, src, true)
		disj1 := f.a.Bcond(condBE)
		f.a.Add64(X16, src, rem)
		f.cmpRR(X16, dst, true)
		guard(condA)
		f.patchBranch19(samePtr, f.a.Len())
		f.patchBranch19(disj1, f.a.Len())

		// Pivot bounds + non-overlap with [dst, dst+doneBytes) if pivotIsLoad.
		if p.pivotIsLoad {
			read32(p.pivotLocal, X16)
			f.a.AddImm64(X17, X16, 4)
			f.cmpRR(X17, memSz, true)
			guard(condA)
			// Overlap iff (pivot+4 > dst) && (dst+rem > pivot).
			f.cmpRR(X17, dst, true)
			pDisj1 := f.a.Bcond(condBE)
			f.a.Add64(X17, dst, rem)
			f.cmpRR(X17, X16, true)
			guard(condA)
			f.patchBranch19(pDisj1, f.a.Len())
			f.a.Add64(X16, X16, linMemReg)
			f.a.Load32(X16, X16, 0)
		} else {
			read32(p.pivotLocal, X16)
		}

		vPivot := f.allocFReg(0)
		f.fpinned = f.fpinned.add(vPivot)
		vDst := f.allocFReg(0)
		f.fpinned = f.fpinned.add(vDst)
		vSrc := f.allocFReg(0)
		f.fpinned = f.fpinned.add(vSrc)
		f.a.NeonDupGprS(vPivot, X16)

		f.a.Add64(dst, dst, linMemReg)
		f.a.Add64(src, src, linMemReg)

		for f.a.Len()%32 != 0 {
			f.a.Nop()
		}
		loop := f.a.Len()
		f.a.LdrQ(vSrc, src, 0)
		f.a.LdrQ(vDst, dst, 0)
		f.a.NeonAddS(vSrc, vSrc, vPivot)
		f.a.NeonSminS(vDst, vDst, vSrc)
		f.a.StrQ(dst, 0, vDst)
		f.a.AddImm64(src, src, 16)
		f.a.AddImm64(dst, dst, 16)
		f.a.SubsImm32(rem, rem, 16)
		f.patchBranch19(f.a.Bcond(condNE), loop)

		publish := func(local int, val Reg) {
			if reg, _, pin := f.pinReg(local); pin {
				f.a.MovReg32(reg, val)
				f.markLocalDirty(local)
			} else {
				f.st64(SP, f.localOff(local), val)
				f.locals[local].state = lsMem
			}
		}
		f.a.LslImm(X17, done, 2, true)
		read32(p.dstPtr, X16)
		f.a.Add32(X16, X16, X17)
		publish(p.dstPtr, X16)
		read32(p.srcPtr, X16)
		f.a.Add32(X16, X16, X17)
		publish(p.srcPtr, X16)
		read32(p.cntLocal, X16)
		f.a.Add32(X16, X16, done)
		publish(p.cntLocal, X16)

		for i := 0; i < ng; i++ {
			f.patchBranch19(guards[i], f.a.Len())
		}
		f.fpinned = f.fpinned.remove(vPivot).remove(vDst).remove(vSrc)
		f.releaseF(vPivot)
		f.releaseF(vDst)
		f.releaseF(vSrc)
		f.setFactsForLocal(p.dstPtr, 0)
		f.setFactsForLocal(p.srcPtr, 0)
		f.setFactsForLocal(p.cntLocal, 0)
		f.invalidateBoundsCert()
		f.invalidateStoreForward()
		f.stats.peep("minplus-branch-vector")
		return
	}

	// Backward unsigned max-plus (0/1 Knapsack DP):
	// remBytes = uint32(idx + limitLocal), step = 8 bytes per source iter.
	read32(p.dstPtr, X16)
	read32(p.limitLocal, rem)
	f.a.Add32(rem, rem, X16)
	f.a.TstImm32(rem, 7)
	guard(condNE)
	// Leave >= 8 bytes (1 source iter) for scalar tail.
	f.cmpImm(rem, 24, false)
	guard(condB)
	// done = (rem - 8) &^ 15 (bytes, multiple of 16).
	f.a.SubImm32(done, rem, 8)
	f.a.AndImm32(done, done, ^uint32(15))

	// dst0 = uint32(idx + dstBias), src0 = uint32(idx + srcInv + srcBias).
	read32(p.dstPtr, dst)
	if p.dstBias != 0 {
		f.a.MovImm64(X16, uint64(p.dstBias))
		f.a.Add32(dst, dst, X16)
	}
	read32(p.dstPtr, src)
	if p.srcInv >= 0 {
		read32(p.srcInv, X16)
		f.a.Add32(src, src, X16)
	}
	if p.srcBias != 0 {
		f.a.MovImm64(X16, uint64(p.srcBias))
		f.a.Add32(src, src, X16)
	}
	// Backward range [base - done + 4, base + 4): require base + 4 >= done (no 32-bit underflow)
	// and base + 4 <= memSize && base + 4 <= 1<<32.
	for _, base := range []Reg{dst, src} {
		f.a.AddImm64(X16, base, 4)
		f.cmpRR(X16, done, true)
		guard(condB)
		f.a.MovImm64(X17, 1<<32)
		f.cmpRR(X16, X17, true)
		guard(condA)
		f.cmpRR(X16, memSz, true)
		guard(condA)
	}
	// Soundness for backward 4-lane vector: require dst0 >= src0 + 16 (i.e. weight >= 4 items,
	// so every 16-byte write [dst-12, dst+4) sits strictly above its 16-byte read [src-12, src+4)
	// and earlier writes stay strictly above later reads!).
	f.a.AddImm64(X16, src, 16)
	f.cmpRR(dst, X16, true)
	guard(condB)

	vVal := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vVal)
	vDst := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vDst)
	vSrc := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vSrc)
	read32(p.pivotLocal, X16)
	f.a.NeonDupGprS(vVal, X16)

	// Point dst and src at the start of the first 16-byte chunk (base - 12).
	f.a.SubImm64(dst, dst, 12)
	f.a.Add64(dst, dst, linMemReg)
	f.a.SubImm64(src, src, 12)
	f.a.Add64(src, src, linMemReg)
	f.a.MovReg32(rem, done)

	for f.a.Len()%32 != 0 {
		f.a.Nop()
	}
	loop := f.a.Len()
	f.a.LdrQ(vSrc, src, 0)
	f.a.LdrQ(vDst, dst, 0)
	f.a.NeonAddS(vSrc, vSrc, vVal)
	f.a.NeonUmaxS(vDst, vDst, vSrc)
	f.a.StrQ(dst, 0, vDst)
	f.a.SubImm64(src, src, 16)
	f.a.SubImm64(dst, dst, 16)
	f.a.SubsImm32(rem, rem, 16)
	f.patchBranch19(f.a.Bcond(condNE), loop)

	// Publish idx = idx - done.
	read32(p.dstPtr, X16)
	f.a.Sub32(X16, X16, done)
	if reg, _, pin := f.pinReg(p.dstPtr); pin {
		f.a.MovReg32(reg, X16)
		f.markLocalDirty(p.dstPtr)
	} else {
		f.st64(SP, f.localOff(p.dstPtr), X16)
		f.locals[p.dstPtr].state = lsMem
	}

	for i := 0; i < ng; i++ {
		f.patchBranch19(guards[i], f.a.Len())
	}
	f.fpinned = f.fpinned.remove(vVal).remove(vDst).remove(vSrc)
	f.releaseF(vVal)
	f.releaseF(vDst)
	f.releaseF(vSrc)
	f.setFactsForLocal(p.dstPtr, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("minplus-branch-vector")
}
