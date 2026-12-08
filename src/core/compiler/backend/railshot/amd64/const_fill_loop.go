// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"math/bits"
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var constFillLoopEnabled = os.Getenv("WAGO_AMD64_NO_CONST_FILL") != "1"

type constFillLatch uint8

const (
	cfLatchCountdown constFillLatch = iota
	cfLatchCountUpToZero
	cfLatchNE
	cfLatchLTU
)

type constFillPlan struct {
	ptrLocal   int
	invLocal   int
	baseBias   uint32
	memOff     uint32
	elemSize   uint32 // 1, 4, or 8
	iterBytes  uint32 // unroll * elemSize
	valConst   bool
	valBits    uint64
	valLocal   int
	latchKind  constFillLatch
	latchLocal int
	latchStep  uint32
	limitLocal int
	limitConst uint32
	cntLocal   int
	cntStep    uint32
}

type cfNode struct {
	op   byte
	a, b int16
	v    uint64
}

func (f *fn) inspectConstFillLoop(source *wasm.Reader) (p constFillPlan, ok bool) {
	if f.nLocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [128]cfNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = cfNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd cfNode) int {
		if n == len(nodes) {
			return -1
		}
		nodes[n] = nd
		n++
		return n - 1
	}
	type storeRec struct {
		op     byte
		addr   int
		val    int
		memOff uint32
		size   uint32
	}
	var stores [8]storeRec
	nStores := 0
	for scan.Offset()-start < 180 {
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
			if err != nil || !push(addNode(cfNode{op: op, v: uint64(uint32(v))})) {
				return p, false
			}
		case 0x42:
			v, err := scan.I64()
			if err != nil || !push(addNode(cfNode{op: op, v: uint64(v)})) {
				return p, false
			}
		case 0x43:
			v, err := scan.LEU32()
			if err != nil || !push(addNode(cfNode{op: op, v: uint64(v)})) {
				return p, false
			}
		case 0x44:
			v, err := scan.LEU64()
			if err != nil || !push(addNode(cfNode{op: op, v: v})) {
				return p, false
			}
		case 0x6a, 0x47, 0x49:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(cfNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x36, 0x37, 0x38, 0x39, 0x3a:
			if depth < 2 || nStores == len(stores) {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			var sz uint32
			switch op {
			case 0x3a:
				sz = 1
			case 0x36, 0x38:
				sz = 4
			case 0x37, 0x39:
				sz = 8
			}
			depth -= 2
			stores[nStores] = storeRec{op: op, addr: stack[depth], val: stack[depth+1], memOff: uint32(off), size: sz}
			nStores++
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return p, false
			}
			if nStores == 0 {
				return p, false
			}
			type indRec struct {
				local int
				step  uint32
			}
			var inds [2]indRec
			nInd := 0
			for loc := 0; loc < f.nLocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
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
				inds[nInd] = indRec{local: loc, step: uint32(nodes[b].v)}
				nInd++
			}
			if nInd == 0 {
				return p, false
			}

			elemSize := stores[0].size
			for s := 1; s < nStores; s++ {
				if stores[s].size != elemSize || stores[s].memOff != stores[0].memOff {
					return p, false
				}
			}
			iterBytes := uint32(nStores) * elemSize
			if iterBytes&(iterBytes-1) != 0 || iterBytes > 64 {
				return p, false
			}

			ptrIdx := -1
			for i := 0; i < nInd; i++ {
				if inds[i].step == iterBytes {
					ptrIdx = i
					break
				}
			}
			if ptrIdx < 0 {
				return p, false
			}
			ptrLocal := inds[ptrIdx].local

			vn0 := nodes[stores[0].val]
			valConst := false
			var valBits uint64
			valLocal := -1
			switch vn0.op {
			case 0x41, 0x42, 0x43, 0x44:
				valConst = true
				valBits = vn0.v
			case 0x20:
				loc := int(vn0.a)
				if written&(1<<uint(loc)) != 0 {
					return p, false
				}
				valLocal = loc
			default:
				return p, false
			}
			for s := 1; s < nStores; s++ {
				vn := nodes[stores[s].val]
				if valConst {
					if vn.op != vn0.op || vn.v != valBits {
						return p, false
					}
				} else {
					if vn.op != 0x20 || int(vn.a) != valLocal {
						return p, false
					}
				}
			}

			flatten := func(x int) (hasPtr bool, invLoc int, bias uint32, valid bool) {
				invLoc = -1
				var walk func(int, int) bool
				walk = func(id, d int) bool {
					if d > 12 {
						return false
					}
					nd := nodes[id]
					switch nd.op {
					case 0x41:
						bias += uint32(nd.v)
						return true
					case 0x20:
						loc := int(nd.a)
						if loc == ptrLocal {
							if hasPtr {
								return false
							}
							hasPtr = true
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
				return hasPtr, invLoc, bias, walk(x, 0)
			}

			var biases [8]uint32
			invLocal := -1
			for s := 0; s < nStores; s++ {
				hasP, iLoc, b, valid := flatten(stores[s].addr)
				if !valid || !hasP {
					return p, false
				}
				if s == 0 {
					invLocal = iLoc
				} else if iLoc != invLocal {
					return p, false
				}
				biases[s] = b
			}
			anchor := biases[0]
			var minRel int32
			for s := 1; s < nStores; s++ {
				rel := int32(biases[s] - anchor)
				if rel < minRel {
					minRel = rel
				}
			}
			baseBias := uint32(int32(anchor) + minRel)
			var seen uint8
			for s := 0; s < nStores; s++ {
				off := biases[s] - baseBias
				if off%elemSize != 0 || off/elemSize >= uint32(nStores) {
					return p, false
				}
				bit := uint8(1) << (off / elemSize)
				if seen&bit != 0 {
					return p, false
				}
				seen |= bit
			}
			if seen != (uint8(1)<<nStores)-1 {
				return p, false
			}

			condID := stack[0]
			cond := nodes[condID]
			p.limitLocal = -1
			p.cntLocal = -1
			if nInd == 2 {
				other := 1 - ptrIdx
				p.cntLocal = inds[other].local
				p.cntStep = inds[other].step
			}
			matchedLatch := false
			for i := 0; i < nInd; i++ {
				loc := inds[i].local
				step := inds[i].step
				if condID == values[loc] {
					if int32(step) < 0 {
						mag := uint32(-int32(step))
						if mag&(mag-1) == 0 && mag <= 64 {
							p.latchKind = cfLatchCountdown
							p.latchLocal = loc
							p.latchStep = mag
							matchedLatch = true
							break
						}
					} else if step&(step-1) == 0 && step <= 64 {
						p.latchKind = cfLatchCountUpToZero
						p.latchLocal = loc
						p.latchStep = step
						matchedLatch = true
						break
					}
				} else if cond.op == 0x47 || cond.op == 0x49 {
					var limID int
					var okCond bool
					if cond.op == 0x47 {
						if int(cond.a) == values[loc] {
							limID, okCond = int(cond.b), true
						} else if int(cond.b) == values[loc] {
							limID, okCond = int(cond.a), true
						}
					} else {
						if int(cond.a) == values[loc] {
							limID, okCond = int(cond.b), true
						}
					}
					if okCond && int32(step) > 0 && step&(step-1) == 0 && step <= 64 {
						ln := nodes[limID]
						if ln.op == 0x41 {
							p.limitConst = uint32(ln.v)
						} else if ln.op == 0x20 && written&(1<<uint(ln.a)) == 0 && f.localType[ln.a] == mtI32 {
							p.limitLocal = int(ln.a)
						} else {
							continue
						}
						if cond.op == 0x47 {
							p.latchKind = cfLatchNE
						} else {
							p.latchKind = cfLatchLTU
						}
						p.latchLocal = loc
						p.latchStep = step
						matchedLatch = true
						break
					}
				}
			}
			if !matchedLatch {
				return p, false
			}
			if p.cntLocal >= 0 && p.cntLocal != p.latchLocal {
				cMag := p.cntStep
				if int32(cMag) < 0 {
					cMag = uint32(-int32(cMag))
				}
				if cMag == 0 || cMag&(cMag-1) != 0 {
					return p, false
				}
			}

			p.ptrLocal = ptrLocal
			p.invLocal = invLocal
			p.baseBias = baseBias
			p.memOff = stores[0].memOff
			p.elemSize = elemSize
			p.iterBytes = iterBytes
			p.valConst = valConst
			p.valBits = valBits
			p.valLocal = valLocal
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitConstFillLoop(source *wasm.Reader) {
	if !constFillLoopEnabled || f.byteReduceLoop != nil || f.usesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	p, ok := f.inspectConstFillLoop(source)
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
	vFill := regNone
	for reg := Reg(0); reg < 16; reg++ {
		if !fpBlocked.has(reg) && f.fregUser[reg] == nil {
			vFill = reg
			break
		}
	}
	if vFill == regNone {
		return
	}

	oldPinned, oldFPinned := f.pinned, f.fpinned
	f.pinned = f.pinned.add(RAX).add(RDX)
	for _, r := range regs {
		f.pinned = f.pinned.add(r)
	}
	f.fpinned = f.fpinned.add(vFill)
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, r := range regs {
			f.release(r)
		}
		f.releaseF(vFill)
	}()

	remIters, doneIters, dstPtr, bytesDone := regs[0], regs[1], regs[2], regs[3]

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
	for _, loc := range []int{p.ptrLocal, p.invLocal, p.latchLocal, p.limitLocal, p.cntLocal, p.valLocal} {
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

	// Compute remaining Wasm iterations into remIters.
	read32(p.latchLocal, RAX)
	stepShift := uint8(bits.TrailingZeros32(p.latchStep))
	switch p.latchKind {
	case cfLatchCountdown:
		if p.latchStep > 1 {
			f.a.TestImm(RAX, p.latchStep-1, false)
			guard(condNE)
		}
		f.a.MovRegReg32(remIters, RAX)
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case cfLatchCountUpToZero:
		f.a.XorSelf32(remIters)
		f.a.Sub32(remIters, RAX)
		if p.latchStep > 1 {
			f.a.TestImm(remIters, p.latchStep-1, false)
			guard(condNE)
		}
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case cfLatchNE:
		if p.limitLocal >= 0 {
			read32(p.limitLocal, remIters)
		} else {
			f.a.MovImm32(remIters, int32(p.limitConst))
		}
		f.a.Sub32(remIters, RAX)
		if p.latchStep > 1 {
			f.a.TestImm(remIters, p.latchStep-1, false)
			guard(condNE)
		}
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case cfLatchLTU:
		if p.limitLocal >= 0 {
			read32(p.limitLocal, RDX)
		} else {
			f.a.MovImm32(RDX, int32(p.limitConst))
		}
		f.a.Cmp32(RAX, RDX)
		guard(condAE)
		f.a.MovRegReg32(remIters, RDX)
		f.a.Sub32(remIters, RAX)
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
		// Ensure latchLocal + remIters*step doesn't wrap 32-bit unsigned.
		f.a.MovRegReg32(RDX, remIters)
		if stepShift > 0 {
			f.a.ShiftImm(4, RDX, stepShift, true)
		}
		f.a.Add64(RDX, RAX)
		f.a.MovImm64(RAX, 1<<32)
		f.a.Cmp64(RDX, RAX)
		guard(condAE)
	}

	// Choose chunk of 64 bytes (= 4 × 16B MOVDQU stores).
	chunkIters := uint32(64) / p.iterBytes
	if chunkIters == 0 {
		chunkIters = 1
	}
	f.a.AluRI(cmpDigit, remIters, int32(chunkIters+1), false)
	guard(condB)

	// doneIters = (remIters - 1) &^ (chunkIters - 1)
	f.a.MovRegReg32(doneIters, remIters)
	f.a.AluRI(5, doneIters, 1, false)
	if chunkIters > 1 {
		f.a.AluRI(4, doneIters, ^int32(chunkIters-1), false)
	}

	// bytesDone = uint64(doneIters) * iterBytes (64-bit).
	iterShift := uint8(bits.TrailingZeros32(p.iterBytes))
	f.a.MovRegReg32(bytesDone, doneIters)
	if iterShift > 0 {
		f.a.ShiftImm(4, bytesDone, iterShift, true)
	}

	// Compute 32-bit start address in dstPtr, check 32-bit wrap and memory bounds.
	read32(p.ptrLocal, dstPtr)
	if p.invLocal >= 0 {
		read32(p.invLocal, RAX)
		f.a.Add32(dstPtr, RAX)
	}
	if p.baseBias != 0 {
		f.a.AluRI(0, dstPtr, int32(p.baseBias), false)
	}
	f.a.MovReg64(RAX, dstPtr)
	f.a.Add64(RAX, bytesDone)
	f.a.MovImm64(RDX, 1<<32)
	f.a.Cmp64(RAX, RDX)
	guard(condA)
	if p.memOff != 0 {
		f.a.MovImm64(RDX, uint64(p.memOff))
		f.a.Add64(dstPtr, RDX)
		f.a.Add64(RAX, RDX)
	}
	if f.memSizeReg != regNone {
		f.a.Cmp64(RAX, f.memSizeReg)
	} else {
		f.a.Load64(RDX, RBX, -bdCurBytes)
		f.a.Cmp64(RAX, RDX)
	}
	guard(condA)

	// Materialize 16-byte fill vector in vFill.
	if p.valConst {
		var rep64 uint64
		switch p.elemSize {
		case 1:
			rep64 = uint64(byte(p.valBits)) * 0x0101010101010101
		case 4:
			w := uint64(uint32(p.valBits))
			rep64 = w | (w << 32)
		case 8:
			rep64 = p.valBits
		}
		if rep64 == 0 {
			f.a.SseRR(0x66, 0xef, vFill, vFill, false)
		} else {
			f.a.MovImm64(RAX, rep64)
			f.a.MovGprToXmm(vFill, RAX, true)
			f.a.Punpcklqdq(vFill, vFill)
		}
	} else {
		lt := f.localType[p.valLocal]
		switch lt {
		case mtI32:
			read32(p.valLocal, RAX)
			if p.elemSize == 1 {
				f.a.AluRI(4, RAX, 0xff, false)
				f.a.MovImm64(RDX, 0x0101010101010101)
				f.a.IMul(RAX, RDX, true)
				f.a.MovGprToXmm(vFill, RAX, true)
				f.a.Punpcklqdq(vFill, vFill)
			} else {
				f.a.MovGprToXmm(vFill, RAX, false)
				f.a.Pshufd(vFill, vFill, 0x00)
			}
		case mtI64:
			if reg, _, pin := f.pinReg(p.valLocal); pin {
				f.a.MovGprToXmm(vFill, reg, true)
			} else if f.locals[p.valLocal].state == lsConstZero {
				f.a.SseRR(0x66, 0xef, vFill, vFill, false)
			} else {
				f.a.Load64(RAX, RSP, f.localAddr(p.valLocal))
				f.a.MovGprToXmm(vFill, RAX, true)
			}
			f.a.Punpcklqdq(vFill, vFill)
		case mtF32:
			if reg, _, pin := f.pinReg(p.valLocal); pin {
				f.a.Pshufd(vFill, reg, 0x00)
			} else if f.locals[p.valLocal].state == lsConstZero {
				f.a.SseRR(0x66, 0xef, vFill, vFill, false)
			} else {
				f.a.FLoadDisp(vFill, RSP, f.localAddr(p.valLocal), false)
				f.a.Pshufd(vFill, vFill, 0x00)
			}
		case mtF64:
			if reg, _, pin := f.pinReg(p.valLocal); pin {
				f.a.FMov(vFill, reg, true)
			} else if f.locals[p.valLocal].state == lsConstZero {
				f.a.SseRR(0x66, 0xef, vFill, vFill, false)
			} else {
				f.a.FLoadDisp(vFill, RSP, f.localAddr(p.valLocal), true)
			}
			f.a.Punpcklqdq(vFill, vFill)
		}
	}

	// Execute 64-byte unrolled MOVDQU fill loop.
	f.a.Add64(dstPtr, RBX)
	f.a.MovReg64(remIters, bytesDone)
	f.a.AlignLoop32()
	loop := f.a.Len()
	f.mov128StoreDisp(dstPtr, 0, vFill)
	f.mov128StoreDisp(dstPtr, 16, vFill)
	f.mov128StoreDisp(dstPtr, 32, vFill)
	f.mov128StoreDisp(dstPtr, 48, vFill)
	f.a.AluRI(0, dstPtr, 64, true)
	f.a.AluRI(5, remIters, 64, true)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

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
	read32(p.ptrLocal, RAX)
	f.a.Add32(RAX, bytesDone)
	publish32(p.ptrLocal, RAX)

	if p.cntLocal >= 0 {
		read32(p.cntLocal, RAX)
		f.a.MovRegReg32(RDX, doneIters)
		if int32(p.cntStep) < 0 {
			mag := uint32(-int32(p.cntStep))
			if sh := uint8(bits.TrailingZeros32(mag)); sh > 0 {
				f.a.ShiftImm(4, RDX, sh, false)
			}
			f.a.Sub32(RAX, RDX)
		} else {
			if sh := uint8(bits.TrailingZeros32(p.cntStep)); sh > 0 {
				f.a.ShiftImm(4, RDX, sh, false)
			}
			f.a.Add32(RAX, RDX)
		}
		publish32(p.cntLocal, RAX)
	}

	for i := 0; i < ngd; i++ {
		f.a.PatchRel32(guards[i], f.a.Len())
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("const-fill-vector")
}
