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
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var minPlusBranchLoopEnabled = true

type minPlusBranchPlan struct {
	backward    bool
	dstPtr      int
	srcPtr      int
	srcInv      int
	dstBias     uint32
	srcBias     uint32
	pivotLocal  int
	pivotIsLoad bool
	cntLocal    int
	limitLocal  int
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
		cmpOp  byte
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
		case 0x02:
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
		case 0x0b:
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
				if inBlock && (sawBrIf || entryRead[x]) {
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
		case 0x28:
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
		case 0x36:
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

			cond := nodes[stack[0]]
			if !backward {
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
				dstPtr, srcPtr := pLocs[0], pLocs[1]
				if hasP, inv, _, ok0 := flatten(updates[0].stAddr, dstPtr); !ok0 || !hasP || inv >= 0 {
					dstPtr, srcPtr = pLocs[1], pLocs[0]
				}
				var usedLoad [96]bool
				pivotLoc := -1
				pivotIsLoad := false
				var dstBias, srcBias uint32
				for k := 0; k < 2; k++ {
					u := updates[k]
					if u.stVal != u.cand || nodes[u.dstLd].op != 0x28 {
						return p, false
					}
					usedLoad[u.dstLd] = true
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
			var usedLoad [96]bool
			valLoc, srcInv := -1, -1
			var dstBias, srcBias uint32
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
	if !minPlusBranchLoopEnabled || f.byteReduceLoop != nil || f.usesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources ||
		!f.cpuHas(shared.AMD64SSE41) {
		return
	}
	p, ok := f.inspectMinPlusBranchLoop(source)
	if !ok {
		return
	}
	var localPins regallocReadMask
	if regallocCheckEnabled {
		localPins = f.checkProtectLocalPins()
		defer checkRestoreRead(f, localPins)
	}
	gpBlocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved).add(RAX).add(RDX)
	var regs [4]Reg
	ng := 0
	for _, reg := range gpAlloc {
		if gpBlocked.has(reg) || f.regUser[reg] != nil {
			continue
		}
		regs[ng] = reg
		ng++
		if ng == len(regs) {
			break
		}
	}
	if ng != len(regs) {
		return
	}
	fpBlocked := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	var vecs [3]Reg
	nv := 0
	for reg := Reg(0); reg < 16; reg++ {
		if fpBlocked.has(reg) || f.fregUser[reg] != nil {
			continue
		}
		vecs[nv] = reg
		nv++
		if nv == len(vecs) {
			break
		}
	}
	if nv != len(vecs) {
		return
	}

	oldPinned, oldFPinned := f.pinned, f.fpinned
	f.pinned = f.pinned.add(RAX).add(RDX)
	for _, r := range regs {
		f.pinned = f.pinned.add(r)
	}
	for _, v := range vecs {
		f.fpinned = f.fpinned.add(v)
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, r := range regs {
			f.release(r)
		}
		for _, v := range vecs {
			f.releaseF(v)
		}
	}()

	remElem, doneElem, pd, ps := regs[0], regs[1], regs[2], regs[3]
	vPiv, vSrc, vDst := vecs[0], vecs[1], vecs[2]

	read32 := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovRegReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.XorSelf32(dst)
		} else {
			f.loadFrameInt(dst, f.localAddr(local), mtI32)
		}
	}
	publish32 := func(local int, val Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			if regallocCheckEnabled {
				f.checkAllowLocalPinWrite(localPins, local)
			}
			f.a.MovRegReg32(reg, val)
			f.markLocalDirty(local)
		} else {
			f.storeFrameInt(f.localAddr(local), val, mtI32)
			f.locals[local].state = lsMem
		}
	}
	for _, loc := range []int{p.dstPtr, p.srcPtr, p.srcInv, p.pivotLocal, p.cntLocal, p.limitLocal} {
		if loc >= 0 {
			f.recoverLocal(loc)
		}
	}

	var guards [16]int
	ngd := 0
	guard := func(cc Cond) {
		guards[ngd] = f.a.JccPlaceholder(cc)
		ngd++
	}
	checkBounds := func(endReg Reg) {
		if f.memSizeReg != regNone {
			f.a.Cmp64(endReg, f.memSizeReg)
		} else {
			f.a.Load64(RDX, RBX, -bdCurBytes)
			f.a.Cmp64(endReg, RDX)
		}
		guard(condA)
	}

	if !p.backward {
		// Forward signed min-plus (Floyd-Warshall).
		read32(p.cntLocal, RAX)
		read32(p.limitLocal, remElem)
		f.a.Sub32(remElem, RAX)
		f.a.TestImm(remElem, 1, false)
		guard(condNE)
		f.a.AluRI(cmpDigit, remElem, 6, false)
		guard(condB)

		// doneElem = (remElem - 2) &^ 3
		f.a.MovRegReg32(doneElem, remElem)
		f.a.AluRI(5, doneElem, 2, false)
		f.a.AluRI(4, doneElem, ^int32(3), false)

		// Check pivot load bounds if pivotIsLoad.
		if p.pivotIsLoad {
			read32(p.pivotLocal, RAX)
			f.a.AluRI(0, RAX, 4, true)
			checkBounds(RAX)
		}

		// pd = dstPtr + dstBias, ps = srcPtr + srcBias (32-bit, zero-extended).
		read32(p.dstPtr, pd)
		if p.dstBias != 0 {
			f.a.AluRI(0, pd, int32(p.dstBias), false)
		}
		read32(p.srcPtr, ps)
		if p.srcBias != 0 {
			f.a.AluRI(0, ps, int32(p.srcBias), false)
		}

		// Non-overlap: pd + doneBytes <= ps || ps + doneBytes <= pd.
		f.a.MovRegReg32(RAX, doneElem)
		f.a.ShiftImm(4, RAX, 2, true) // doneBytes in RAX
		f.a.MovReg64(RDX, pd)
		f.a.Add64(RDX, RAX)
		f.a.MovImm64(remElem, 1<<32)
		f.a.Cmp64(RDX, remElem)
		guard(condA)
		checkBounds(RDX)

		f.a.MovReg64(RAX, doneElem)
		f.a.ShiftImm(4, RAX, 2, true)
		f.a.Add64(RAX, ps)
		f.a.Cmp64(RAX, remElem)
		guard(condA)
		checkBounds(RAX)

		// Non-overlap between [pd, pd+doneBytes) and [ps, ps+doneBytes):
		f.a.MovRegReg32(RAX, doneElem)
		f.a.ShiftImm(4, RAX, 2, true)
		f.a.MovReg64(RDX, pd)
		f.a.Add64(RDX, RAX)
		f.a.Cmp64(RDX, ps)
		okDisjoint1 := f.a.JccPlaceholder(condBE)
		f.a.MovReg64(RDX, ps)
		f.a.Add64(RDX, RAX)
		f.a.Cmp64(RDX, pd)
		guard(condA)
		f.a.PatchRel32(okDisjoint1, f.a.Len())

		if p.pivotIsLoad {
			// Non-overlap between [pd, pd+doneBytes) and [pivot, pivot+4):
			// pd + doneBytes <= pivot || pivot + 4 <= pd (RAX still holds doneBytes).
			read32(p.pivotLocal, remElem)
			f.a.MovReg64(RDX, pd)
			f.a.Add64(RDX, RAX)
			f.a.Cmp64(RDX, remElem)
			okPivDisjoint := f.a.JccPlaceholder(condBE)
			f.a.AluRI(0, remElem, 4, true)
			f.a.Cmp64(remElem, pd)
			guard(condA)
			f.a.PatchRel32(okPivDisjoint, f.a.Len())
		}

		// Broadcast pivot value into vPiv.
		if p.pivotIsLoad {
			read32(p.pivotLocal, RAX)
			f.a.Add64(RAX, RBX)
			f.a.Load32(RAX, RAX, 0)
		} else {
			read32(p.pivotLocal, RAX)
		}
		f.a.MovGprToXmm(vPiv, RAX, false)
		f.a.Pshufd(vPiv, vPiv, 0x00)

		f.a.Add64(pd, RBX)
		f.a.Add64(ps, RBX)
		f.a.MovRegReg32(remElem, doneElem)
		f.a.AlignLoop32()
		loop := f.a.Len()
		f.mov128LoadDisp(vSrc, ps, 0)
		f.mov128LoadDisp(vDst, pd, 0)
		opVPaddd.emit(f, vSrc, vSrc, vPiv)
		opVPminsd.emit(f, vDst, vDst, vSrc)
		f.mov128StoreDisp(pd, 0, vDst)
		f.a.AluRI(0, ps, 16, true)
		f.a.AluRI(0, pd, 16, true)
		f.a.AluRI(5, remElem, 4, false)
		f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

		// Advance dstPtr, srcPtr by doneElem*4, cntLocal by doneElem.
		f.a.MovRegReg32(RDX, doneElem)
		f.a.ShiftImm(4, RDX, 2, false)
		read32(p.dstPtr, RAX)
		f.a.Add32(RAX, RDX)
		publish32(p.dstPtr, RAX)
		read32(p.srcPtr, RAX)
		f.a.Add32(RAX, RDX)
		publish32(p.srcPtr, RAX)
		read32(p.cntLocal, RAX)
		f.a.Add32(RAX, doneElem)
		publish32(p.cntLocal, RAX)
	} else {
		// Backward unsigned max-plus (0/1 Knapsack DP):
		//   idx steps by -8; loop continues while (idx + limitLocal) != 0.
		//   remBytes = idx + limitLocal; remElem = remBytes >> 2.
		read32(p.dstPtr, RAX)
		read32(p.limitLocal, remElem)
		f.a.Add32(remElem, RAX)
		f.a.TestImm(remElem, 7, false)
		guard(condNE)
		f.a.ShiftImm(5, remElem, 2, false) // remElem in words
		f.a.AluRI(cmpDigit, remElem, 6, false)
		guard(condB)

		// doneElem = (remElem - 2) &^ 3
		f.a.MovRegReg32(doneElem, remElem)
		f.a.AluRI(5, doneElem, 2, false)
		f.a.AluRI(4, doneElem, ^int32(3), false)

		// Compute highest-lane addresses (lane 0):
		//   dstHigh = idx + dstBias (32-bit), srcHigh = idx + srcInv + srcBias (32-bit).
		read32(p.dstPtr, pd)
		if p.dstBias != 0 {
			f.a.AluRI(0, pd, int32(p.dstBias), false)
		}
		read32(p.srcPtr, ps)
		if p.srcInv >= 0 {
			read32(p.srcInv, RAX)
			f.a.Add32(ps, RAX)
		}
		if p.srcBias != 0 {
			f.a.AluRI(0, ps, int32(p.srcBias), false)
		}

		// Runtime non-overlap guard for 4-wide backward chunks:
		// Safe when dstHigh >= srcHigh + 16 OR srcHigh >= dstHigh + doneBytes.
		f.a.MovReg64(RAX, ps)
		f.a.AluRI(0, RAX, 16, true)
		f.a.Cmp64(pd, RAX)
		safeBack := f.a.JccPlaceholder(condAE)
		f.a.MovRegReg32(RAX, doneElem)
		f.a.ShiftImm(4, RAX, 2, true)
		f.a.Add64(RAX, pd)
		f.a.Cmp64(ps, RAX)
		guard(condB)
		f.a.PatchRel32(safeBack, f.a.Len())

		// Underflow & upper-bounds check for both descending streams:
		// Stream covers [high - (doneElem-1)*4, high + 4).
		f.a.MovRegReg32(RAX, doneElem)
		f.a.AluRI(5, RAX, 1, false)
		f.a.ShiftImm(4, RAX, 2, true) // span = (doneElem-1)*4
		f.a.Cmp64(pd, RAX)
		guard(condB) // underflow
		f.a.Cmp64(ps, RAX)
		guard(condB) // underflow

		f.a.MovReg64(RAX, pd)
		f.a.AluRI(0, RAX, 4, true)
		checkBounds(RAX)
		f.a.MovReg64(RAX, ps)
		f.a.AluRI(0, RAX, 4, true)
		checkBounds(RAX)

		// Broadcast value into vPiv.
		read32(p.pivotLocal, RAX)
		f.a.MovGprToXmm(vPiv, RAX, false)
		f.a.Pshufd(vPiv, vPiv, 0x00)

		// Point pd, ps to the first 16-byte chunk [high - 12 .. high + 4).
		f.a.Add64(pd, RBX)
		f.a.Add64(ps, RBX)
		f.a.AluRI(5, pd, 12, true)
		f.a.AluRI(5, ps, 12, true)
		f.a.MovRegReg32(remElem, doneElem)
		f.a.AlignLoop32()
		loop := f.a.Len()
		f.mov128LoadDisp(vSrc, ps, 0)
		f.mov128LoadDisp(vDst, pd, 0)
		opVPaddd.emit(f, vSrc, vSrc, vPiv)
		opVPmaxud.emit(f, vDst, vDst, vSrc)
		f.mov128StoreDisp(pd, 0, vDst)
		f.a.AluRI(5, ps, 16, true)
		f.a.AluRI(5, pd, 16, true)
		f.a.AluRI(5, remElem, 4, false)
		f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

		// Advance idx by -doneElem*4.
		f.a.MovRegReg32(RDX, doneElem)
		f.a.ShiftImm(4, RDX, 2, false)
		read32(p.dstPtr, RAX)
		f.a.Sub32(RAX, RDX)
		publish32(p.dstPtr, RAX)
	}

	for i := 0; i < ngd; i++ {
		f.a.PatchRel32(guards[i], f.a.Len())
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("minplus-branch-vector")
}
