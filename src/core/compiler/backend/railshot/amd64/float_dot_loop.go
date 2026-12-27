// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var floatDotLoopEnabled = true

type floatDotStream struct {
	ptrLocal int
	invLocal int
	baseBias uint32
	memOff   uint32
}

type floatDotPlan struct {
	accLocal   int
	subAcc     bool
	selfSquare bool
	streamA    floatDotStream
	streamB    floatDotStream
	unroll     uint32
	cntLocal   int
	cntStep    uint32
	latchLocal int
	latchStep  uint32
	limitLocal int
	limitConst uint32
	extraPtr   int
}

type floatDotNode struct {
	op     byte
	a, b   int16
	v      uint32
	memOff uint32
}

func (f *fn) inspectFloatDotLoop(source *wasm.Reader) (p floatDotPlan, ok bool) {
	if f.nLocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [192]floatDotNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = floatDotNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd floatDotNode) int {
		if n == len(nodes) {
			return -1
		}
		nodes[n] = nd
		n++
		return n - 1
	}
	for scan.Offset()-start < 256 {
		op, err := scan.Byte()
		if err != nil {
			return p, false
		}
		switch op {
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
				values[x] = stack[depth-1]
				written |= 1 << x
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			v, err := scan.I32()
			if err != nil || !push(addNode(floatDotNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x47, 0xa0, 0xa1, 0xa2:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(floatDotNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x2b:
			if depth == 0 {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			x := addNode(floatDotNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return p, false
			}
			cond := nodes[stack[0]]
			if cond.op != 0x47 {
				return p, false
			}
			type indRec struct {
				local int
				step  uint32
			}
			var inds [3]indRec
			nInd := 0
			accLocal := -1
			for loc := 0; loc < f.nLocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if f.localType[loc] == mtF64 {
					if accLocal >= 0 {
						return p, false
					}
					accLocal = loc
					continue
				}
				if f.localType[loc] != mtI32 || nInd == len(inds) {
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
				if a != loc || nodes[b].op != 0x41 || nodes[b].v == 0 {
					return p, false
				}
				inds[nInd] = indRec{local: loc, step: nodes[b].v}
				nInd++
			}
			if accLocal < 0 || nInd == 0 {
				return p, false
			}

			var prodA [4]int
			var prodB [4]int
			nProd := 0
			var accOp byte
			cur := values[accLocal]
			for cur != accLocal {
				if nProd == 4 {
					return p, false
				}
				nd := nodes[cur]
				if nd.op != 0xa0 && nd.op != 0xa1 {
					return p, false
				}
				if nProd == 0 {
					accOp = nd.op
				} else if nd.op != accOp {
					return p, false
				}
				term := nodes[nd.b]
				if term.op != 0xa2 {
					return p, false
				}
				la, lb := nodes[term.a], nodes[term.b]
				if la.op != 0x2b || lb.op != 0x2b {
					return p, false
				}
				prodA[nProd] = int(term.a)
				prodB[nProd] = int(term.b)
				nProd++
				cur = int(nd.a)
			}
			if nProd != 2 && nProd != 4 {
				return p, false
			}
			for l, r := 0, nProd-1; l < r; l, r = l+1, r-1 {
				prodA[l], prodA[r] = prodA[r], prodA[l]
				prodB[l], prodB[r] = prodB[r], prodB[l]
			}

			unroll := uint32(nProd)
			ptrStep := unroll * 8
			isPtrInd := func(loc int) bool {
				for i := 0; i < nInd; i++ {
					if inds[i].local == loc && inds[i].step == ptrStep {
						return true
					}
				}
				return false
			}
			flatten := func(x int) (ptrLoc, invLoc int, bias uint32, valid bool) {
				ptrLoc, invLoc = -1, -1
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
						if isPtrInd(loc) {
							if ptrLoc >= 0 {
								return false
							}
							ptrLoc = loc
							return true
						}
						if written&(1<<uint(loc)) == 0 && f.localType[loc] == mtI32 {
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
				return ptrLoc, invLoc, bias, walk(x, 0) && ptrLoc >= 0
			}
			checkStream := func(loadIDs []int) (floatDotStream, bool) {
				var st floatDotStream
				for k, lid := range loadIDs {
					ld := nodes[lid]
					pl, il, b, valid := flatten(int(ld.a))
					if !valid {
						return st, false
					}
					if k == 0 {
						st = floatDotStream{ptrLocal: pl, invLocal: il, baseBias: b, memOff: ld.memOff}
					} else if pl != st.ptrLocal || il != st.invLocal || b != st.baseBias+uint32(k)*8 || ld.memOff != st.memOff {
						return st, false
					}
				}
				return st, true
			}
			stA, okA := checkStream(prodA[:nProd])
			stB, okB := checkStream(prodB[:nProd])
			if !okA || !okB {
				return p, false
			}
			var usedLoad [192]bool
			for k := 0; k < nProd; k++ {
				usedLoad[prodA[k]] = true
				usedLoad[prodB[k]] = true
			}
			for i := f.nLocals; i < n; i++ {
				if nodes[i].op == 0x2b && !usedLoad[i] {
					return p, false
				}
			}

			latchIdx := -1
			var limID int
			for i := 0; i < nInd; i++ {
				loc := inds[i].local
				if int(cond.a) == values[loc] {
					latchIdx, limID = i, int(cond.b)
					break
				}
				if int(cond.b) == values[loc] {
					latchIdx, limID = i, int(cond.a)
					break
				}
			}
			if latchIdx < 0 {
				return p, false
			}
			latchLoc := inds[latchIdx].local
			latchStep := inds[latchIdx].step
			if latchStep != unroll && latchStep != ptrStep {
				return p, false
			}
			ln := nodes[limID]
			p.limitLocal = -1
			if ln.op == 0x41 {
				p.limitConst = ln.v
			} else if ln.op == 0x20 && written&(1<<uint(ln.a)) == 0 && f.localType[ln.a] == mtI32 {
				p.limitLocal = int(ln.a)
			} else {
				return p, false
			}

			p.cntLocal = -1
			p.extraPtr = -1
			if stB.ptrLocal != stA.ptrLocal {
				p.extraPtr = stB.ptrLocal
			}
			for i := 0; i < nInd; i++ {
				loc := inds[i].local
				if loc == stA.ptrLocal || loc == stB.ptrLocal {
					continue
				}
				if p.cntLocal >= 0 || inds[i].step != unroll {
					return p, false
				}
				p.cntLocal = loc
				p.cntStep = inds[i].step
			}

			p.accLocal = accLocal
			p.subAcc = accOp == 0xa1
			p.streamA = stA
			p.streamB = stB
			p.selfSquare = stA == stB
			p.unroll = unroll
			p.latchLocal = latchLoc
			p.latchStep = latchStep
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitFloatDotLoop(source *wasm.Reader) {
	if !floatDotLoopEnabled || f.byteReduceLoop != nil || f.usesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	p, ok := f.inspectFloatDotLoop(source)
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
	needFP := 5
	if !p.selfSquare {
		needFP = 7
	}
	fpBlocked := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	var vecs [7]Reg
	nv := 0
	for reg := Reg(0); reg < 16; reg++ {
		if fpBlocked.has(reg) || f.fregUser[reg] != nil {
			continue
		}
		vecs[nv] = reg
		nv++
		if nv == needFP {
			break
		}
	}
	if nv != needFP {
		return
	}

	oldPinned, oldFPinned := f.pinned, f.fpinned
	f.pinned = f.pinned.add(RAX).add(RDX)
	for _, r := range regs {
		f.pinned = f.pinned.add(r)
	}
	for i := 0; i < needFP; i++ {
		f.fpinned = f.fpinned.add(vecs[i])
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, r := range regs {
			f.release(r)
		}
		for i := 0; i < needFP; i++ {
			f.releaseF(vecs[i])
		}
	}()

	remElem, doneElem, pa, pb := regs[0], regs[1], regs[2], regs[3]
	acc, va0, va1, vt0, vt1 := vecs[0], vecs[1], vecs[2], vecs[3], vecs[4]
	var vb0, vb1 Reg
	if !p.selfSquare {
		vb0, vb1 = vecs[5], vecs[6]
	}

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
	for _, loc := range []int{p.accLocal, p.streamA.ptrLocal, p.streamA.invLocal, p.streamB.ptrLocal, p.streamB.invLocal, p.cntLocal, p.limitLocal} {
		if loc >= 0 {
			f.recoverLocal(loc)
		}
	}

	var guards [8]int
	ngd := 0
	guard := func(cc Cond) {
		guards[ngd] = f.a.JccPlaceholder(cc)
		ngd++
	}

	read32(p.latchLocal, RAX)
	if p.limitLocal >= 0 {
		read32(p.limitLocal, remElem)
	} else {
		f.a.MovImm32(remElem, int32(p.limitConst))
	}
	f.a.Sub32(remElem, RAX)
	if p.latchStep > 1 {
		f.a.TestImm(remElem, p.latchStep-1, false)
		guard(condNE)
	}
	if p.latchStep == p.unroll*8 {
		f.a.ShiftImm(5, remElem, 3, false)
	}
	f.a.AluRI(cmpDigit, remElem, int32(4+p.unroll), false)
	guard(condB)

	// doneElem = (remElem - p.unroll) &^ 3
	f.a.MovRegReg32(doneElem, remElem)
	f.a.AluRI(5, doneElem, int32(p.unroll), false)
	f.a.AluRI(4, doneElem, ^int32(3), false)

	prepStream := func(st floatDotStream, dst Reg) {
		read32(st.ptrLocal, dst)
		if st.invLocal >= 0 {
			read32(st.invLocal, RAX)
			f.a.Add32(dst, RAX)
		}
		if st.baseBias != 0 {
			f.a.AluRI(0, dst, int32(st.baseBias), false)
		}
		f.a.MovRegReg32(RAX, doneElem)
		f.a.ShiftImm(4, RAX, 3, true)
		f.a.Add64(RAX, dst)
		f.a.MovImm64(RDX, 1<<32)
		f.a.Cmp64(RAX, RDX)
		guard(condA)
		if st.memOff != 0 {
			f.a.MovImm64(RDX, uint64(st.memOff))
			f.a.Add64(dst, RDX)
			f.a.Add64(RAX, RDX)
		}
		if f.memSizeReg != regNone {
			f.a.Cmp64(RAX, f.memSizeReg)
		} else {
			f.a.Load64(RDX, RBX, -bdCurBytes)
			f.a.Cmp64(RAX, RDX)
		}
		guard(condA)
		f.a.Add64(dst, RBX)
	}
	prepStream(p.streamA, pa)
	if !p.selfSquare {
		prepStream(p.streamB, pb)
	}

	// Load accumulator.
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		f.a.FMov(acc, reg, true)
	} else if f.locals[p.accLocal].state == lsConstZero {
		f.a.SseRR(0x66, 0xef, acc, acc, false)
	} else {
		f.a.FLoadDisp(acc, RSP, f.localAddr(p.accLocal), true)
	}

	f.a.MovRegReg32(remElem, doneElem)
	f.a.AlignLoop32()
	loop := f.a.Len()
	f.mov128LoadDisp(va0, pa, 0)
	f.mov128LoadDisp(va1, pa, 16)
	if !p.selfSquare {
		f.mov128LoadDisp(vb0, pb, 0)
		f.mov128LoadDisp(vb1, pb, 16)
		f.emitVFPackedMul(va0, va0, vb0, true)
		f.emitVFPackedMul(va1, va1, vb1, true)
	} else {
		f.emitVFPackedMul(va0, va0, va0, true)
		f.emitVFPackedMul(va1, va1, va1, true)
	}
	// Extract lane 1 of va0 and va1 via PSHUFD $0x4e (swap low/high 64-bit halves).
	f.a.Pshufd(vt0, va0, 0x4e)
	f.a.Pshufd(vt1, va1, 0x4e)
	if p.subAcc {
		f.a.FSub(acc, va0, true)
		f.a.FSub(acc, vt0, true)
		f.a.FSub(acc, va1, true)
		f.a.FSub(acc, vt1, true)
	} else {
		f.a.FAdd(acc, va0, true)
		f.a.FAdd(acc, vt0, true)
		f.a.FAdd(acc, va1, true)
		f.a.FAdd(acc, vt1, true)
	}
	f.a.AluRI(0, pa, 32, true)
	if !p.selfSquare {
		f.a.AluRI(0, pb, 32, true)
	}
	f.a.AluRI(5, remElem, 4, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

	// Publish updated accumulator, pointer(s), and optional counter.
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		if regallocCheckEnabled {
			f.checkAllowLocalPinWrite(localPins, p.accLocal)
		}
		f.a.FMov(reg, acc, true)
		f.markLocalDirty(p.accLocal)
	} else {
		f.a.FStoreDisp(RSP, f.localAddr(p.accLocal), acc, true)
		f.locals[p.accLocal].state = lsMem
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
	f.a.MovRegReg32(RDX, doneElem)
	f.a.ShiftImm(4, RDX, 3, false)
	read32(p.streamA.ptrLocal, RAX)
	f.a.Add32(RAX, RDX)
	publish32(p.streamA.ptrLocal, RAX)
	if p.extraPtr >= 0 {
		read32(p.extraPtr, RAX)
		f.a.Add32(RAX, RDX)
		publish32(p.extraPtr, RAX)
	}
	if p.cntLocal >= 0 {
		read32(p.cntLocal, RAX)
		f.a.Add32(RAX, doneElem)
		publish32(p.cntLocal, RAX)
	}

	for i := 0; i < ngd; i++ {
		f.a.PatchRel32(guards[i], f.a.Len())
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("float-dot-vector")
}
