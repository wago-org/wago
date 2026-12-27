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

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var floatDotLoopEnabled = true

// floatDotStream describes one contiguous f64 memory stream:
//
//	addr(lane k) = ptrLocal + optional invLocal + (baseBias + k*8), memOff.
type floatDotStream struct {
	ptrLocal int
	invLocal int // -1 if none
	baseBias uint32
	memOff   uint32
}

type floatDotPlan struct {
	accLocal   int
	subAcc     bool // true for f64.sub, false for f64.add
	selfSquare bool // true when streamB == streamA (norm-squared)
	streamA    floatDotStream
	streamB    floatDotStream
	unroll     uint32 // 2 or 4 doubles per Wasm iteration
	cntLocal   int    // -1 if latch is on ptrLocal
	cntStep    uint32 // step of cntLocal (if >= 0)
	latchLocal int    // local tested in ne(local, limit)
	latchStep  uint32 // step of latchLocal
	limitLocal int    // -1 if constant
	limitConst uint32
	extraPtr   int // optional second ptrLocal when streamB uses its own ptrLocal (-1 if same)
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
		case 0x2b: // f64.load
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

			// Classify carried written locals: exactly 1 f64 accumulator + 1..3 i32 affine inductions.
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

			// Peel exact left-to-right chain: acc = acc (±) p0 (±) p1 ... (±) p_{U-1}
			// where every p_k is f64.mul(f64.load(addrA_k), f64.load(addrB_k)).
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
			// Reject any dead/unmatched f64.load so OOB load traps are never dropped.
			var usedLoad [96]bool
			for k := 0; k < nProd; k++ {
				usedLoad[prodA[k]] = true
				usedLoad[prodB[k]] = true
			}
			for i := f.nLocals; i < n; i++ {
				if nodes[i].op == 0x2b && !usedLoad[i] {
					return p, false
				}
			}
			// Reverse to exact source execution order [0..nProd-1].
			for l, r := 0, nProd-1; l < r; l, r = l+1, r-1 {
				prodA[l], prodA[r] = prodA[r], prodA[l]
				prodB[l], prodB[r] = prodB[r], prodB[l]
			}

			unroll := uint32(nProd)
			ptrStep := unroll * 8

			// Flatten linear address expression into (ptrLocal, invLocal, bias).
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

			// Verify streamA and streamB are contiguous with exact +8 byte spacing per lane.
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

			// Match latch condition against one of the inductions.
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

			// Verify every induction local is either streamA.ptrLocal, streamB.ptrLocal, or cntLocal (step == unroll).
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
	if !floatDotLoopEnabled || f.dotLoop != nil || f.pureReduce != nil ||
		len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	p, ok := f.inspectFloatDotLoop(source)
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
	// Need 5 FP regs for selfSquare (acc, va0, va1, vt0, vt1), or 7 for two streams (+ vb0, vb1).
	needFP := 5
	if !p.selfSquare {
		needFP = 7
	}
	available := 0
	blocked := f.blockedFRegs(0)
	for _, r := range fpAllocRegs {
		if !blocked.has(r) && f.fregUser[r] == nilNodeID {
			available++
		}
	}
	if available < needFP {
		return
	}

	remElem, doneElem, pa, pb, memSz := gp[0], gp[1], gp[2], gp[3], gp[4]

	read32 := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dst, 0)
		} else {
			f.ld32(dst, SP, f.localOff(local))
		}
	}
	for _, loc := range []int{p.accLocal, p.streamA.ptrLocal, p.streamA.invLocal, p.streamB.ptrLocal, p.streamB.invLocal, p.cntLocal, p.limitLocal} {
		if loc >= 0 {
			f.recoverLocal(loc)
			if f.locals[loc].state == lsConstZero {
				_, _, pinned := f.pinReg(loc)
				f.materializeZeroLocal(loc, !pinned)
			}
		}
	}

	var guards [8]int
	ng := 0
	guard := func(cc Cond) { guards[ng] = f.a.Bcond(cc); ng++ }

	// Compute remaining elements (doubles) in remElem.
	read32(p.latchLocal, X16)
	if p.limitLocal >= 0 {
		read32(p.limitLocal, remElem)
	} else {
		f.a.MovImm64(remElem, uint64(p.limitConst))
	}
	f.a.Sub32(remElem, remElem, X16)
	if p.latchStep > 1 {
		f.a.TstImm32(remElem, p.latchStep-1)
		guard(condNE)
	}
	// If latchStep == unroll*8 (bytes), convert bytes -> elements via >> 3.
	if p.latchStep == p.unroll*8 {
		f.a.LsrImm32(remElem, remElem, 3)
	}
	// Leave >= 1 source iteration (p.unroll elements) for the scalar tail.
	minElem := uint32(4) + p.unroll
	f.cmpImm(remElem, minElem, false)
	guard(condB)

	// doneElem = (remElem - p.unroll) &^ 3 (always multiple of 4 doubles = 32 bytes!).
	// Note: when unroll == 4, doneElem is also a multiple of unroll; when unroll == 2, multiple of 4 is also multiple of 2!
	f.a.SubImm32(doneElem, remElem, p.unroll)
	f.a.AndImm32(doneElem, doneElem, ^uint32(3))

	// Range & 32-bit wrap guard for streamA (and streamB if !selfSquare).
	f.ld64(memSz, linMemReg, -int32(bdCurBytes))
	prepStream := func(st floatDotStream, dst Reg) {
		read32(st.ptrLocal, dst)
		if st.invLocal >= 0 {
			read32(st.invLocal, X16)
			f.a.Add32(dst, dst, X16)
		}
		if st.baseBias != 0 {
			f.a.MovImm64(X16, uint64(st.baseBias))
			f.a.Add32(dst, dst, X16)
		}
		f.a.LslImm64(X16, doneElem, 3)
		f.a.Add64(X16, dst, X16)
		f.a.MovImm64(X17, 1<<32)
		f.cmpRR(X16, X17, true)
		guard(condA)
		if st.memOff != 0 {
			f.a.MovImm64(X17, uint64(st.memOff))
			f.a.Add64(X16, X16, X17)
		}
		f.cmpRR(X16, memSz, true)
		guard(condA)
		if st.memOff != 0 {
			f.a.MovImm64(X16, uint64(st.memOff))
			f.a.Add64(dst, dst, X16)
		}
		f.a.Add64(dst, dst, linMemReg)
	}
	prepStream(p.streamA, pa)
	if !p.selfSquare {
		prepStream(p.streamB, pb)
	}

	// Allocate FP registers and load accumulator.
	allocF := func() Reg { r := f.allocFReg(0); f.fpinned = f.fpinned.add(r); return r }
	acc := allocF()
	va0, va1 := allocF(), allocF()
	vt0, vt1 := allocF(), allocF()
	var vb0, vb1 Reg = regNone, regNone
	if !p.selfSquare {
		vb0, vb1 = allocF(), allocF()
	}
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		f.a.FmovReg(acc, reg, true)
	} else {
		f.a.FLoadDisp(acc, SP, f.localOff(p.accLocal), true)
	}

	f.a.MovReg32(remElem, doneElem)
	for f.a.Len()%32 != 0 {
		f.a.Nop()
	}
	loop := f.a.Len()
	f.a.LdpQ(va0, va1, pa, 0)
	if !p.selfSquare {
		f.a.LdpQ(vb0, vb1, pb, 0)
		f.a.NeonFmul(va0, va0, vb0, true)
		f.a.NeonFmul(va1, va1, vb1, true)
	} else {
		f.a.NeonFmul(va0, va0, va0, true)
		f.a.NeonFmul(va1, va1, va1, true)
	}
	f.a.NeonDupLaneD(vt0, va0, 1)
	f.a.NeonDupLaneD(vt1, va1, 1)
	if p.subAcc {
		f.a.Fsub(acc, acc, va0, true)
		f.a.Fsub(acc, acc, vt0, true)
		f.a.Fsub(acc, acc, va1, true)
		f.a.Fsub(acc, acc, vt1, true)
	} else {
		f.a.Fadd(acc, acc, va0, true)
		f.a.Fadd(acc, acc, vt0, true)
		f.a.Fadd(acc, acc, va1, true)
		f.a.Fadd(acc, acc, vt1, true)
	}
	f.a.AddImm64(pa, pa, 32)
	if !p.selfSquare {
		f.a.AddImm64(pb, pb, 32)
	}
	f.a.SubsImm32(remElem, remElem, 4)
	f.patchBranch19(f.a.Bcond(condNE), loop)

	// Publish updated accumulator, pointer(s), and optional counter, then fall into scalar tail.
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		f.a.FmovReg(reg, acc, true)
		f.markLocalDirty(p.accLocal)
	} else {
		f.a.FStoreDisp(SP, f.localOff(p.accLocal), acc, true)
		f.locals[p.accLocal].state = lsMem
	}
	publish32 := func(local int, val Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.a.MovReg32(reg, val)
			f.markLocalDirty(local)
		} else {
			f.st64(SP, f.localOff(local), val)
			f.locals[local].state = lsMem
		}
	}
	// Advance ptrLocal(s) by doneElem * 8 bytes.
	f.a.LslImm(X17, doneElem, 3, true)
	read32(p.streamA.ptrLocal, X16)
	f.a.Add32(X16, X16, X17)
	publish32(p.streamA.ptrLocal, X16)
	if p.extraPtr >= 0 {
		read32(p.extraPtr, X16)
		f.a.Add32(X16, X16, X17)
		publish32(p.extraPtr, X16)
	}
	if p.cntLocal >= 0 {
		read32(p.cntLocal, X16)
		// cntStep == p.unroll, so advancing by doneElem elements adds doneElem!
		_ = bits.TrailingZeros32(p.cntStep)
		f.a.Add32(X16, X16, doneElem)
		publish32(p.cntLocal, X16)
	}

	for i := 0; i < ng; i++ {
		f.patchBranch19(guards[i], f.a.Len())
	}
	for _, r := range []Reg{acc, va0, va1, vt0, vt1, vb0, vb1} {
		if r != regNone {
			f.fpinned = f.fpinned.remove(r)
			f.releaseF(r)
		}
	}
	f.setFactsForLocal(p.accLocal, 0)
	f.setFactsForLocal(p.streamA.ptrLocal, 0)
	if p.extraPtr >= 0 {
		f.setFactsForLocal(p.extraPtr, 0)
	}
	if p.cntLocal >= 0 {
		f.setFactsForLocal(p.cntLocal, 0)
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("float-dot-vector")
}
