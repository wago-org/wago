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
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

var constFillLoopEnabled = os.Getenv("WAGO_ARM64_NO_CONST_FILL") != "1"

type constFillLatch uint8

const (
	constFillNegZeroPtr constFillLatch = iota + 1 // ptr += iterBytes; br_if(ptr)
	constFillNePtr                                // ptr += iterBytes; br_if(ptr != limit)
	constFillNeCnt                                // cnt += cntStep;   br_if(cnt != limit)
	constFillCountdown                            // cnt += -cntStep;  br_if(cnt)
)

type constFillPlan struct {
	ptrLocal   int
	cntLocal   int // -1 if latch is on ptrLocal
	cntStep    uint32
	limitLocal int // -1 if constant or zero-latch
	limitConst uint32
	invLocal   int // optional invariant local added to ptr (-1 if none)
	baseBias   uint32
	memOff     uint32
	storeOp    byte
	elemBytes  uint32
	iterBytes  uint32 // nStores * elemBytes (power of 2)
	valIsLocal bool
	valLocal   int
	valBits    uint64
	latch      constFillLatch
}

type constFillNode struct {
	op   byte
	a, b int16
	bits uint64
}

func (f *fn) inspectConstFillLoop(source *wasm.Reader) (p constFillPlan, ok bool) {
	if f.nLocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [96]constFillNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = constFillNode{op: 0x20, a: int16(i)}
		values[i] = i
	}
	var stack [16]int
	depth := 0
	type stRec struct {
		addr, val int
		memOff    uint32
	}
	var stores [8]stRec
	nStores := 0
	var storeOp byte
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	addNode := func(nd constFillNode) int {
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
			if err != nil || !push(addNode(constFillNode{op: op, bits: uint64(uint32(v))})) {
				return p, false
			}
		case 0x42:
			v, err := scan.I64()
			if err != nil || !push(addNode(constFillNode{op: op, bits: uint64(v)})) {
				return p, false
			}
		case 0x43:
			v, err := scan.LEU32()
			if err != nil || !push(addNode(constFillNode{op: op, bits: uint64(v)})) {
				return p, false
			}
		case 0x44:
			v, err := scan.LEU64()
			if err != nil || !push(addNode(constFillNode{op: op, bits: v})) {
				return p, false
			}
		case 0x6a, 0x6b, 0x47:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(constFillNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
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
			if nStores == 0 {
				storeOp = op
			} else if storeOp != op {
				return p, false
			}
			depth -= 2
			stores[nStores] = stRec{addr: stack[depth], val: stack[depth+1], memOff: uint32(off)}
			nStores++
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 || nStores == 0 || (nStores&(nStores-1)) != 0 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return p, false
			}
			var elemBytes uint32
			switch storeOp {
			case 0x3a:
				elemBytes = 1
			case 0x36, 0x38:
				elemBytes = 4
			case 0x37, 0x39:
				elemBytes = 8
			default:
				return p, false
			}
			iterBytes := elemBytes * uint32(nStores)
			if iterBytes > 64 {
				return p, false
			}
			// Check every store writes the exact same invariant constant or invariant local.
			v0 := nodes[stores[0].val]
			if v0.op == 0x20 {
				if written&(1<<uint(v0.a)) != 0 {
					return p, false
				}
				p.valIsLocal = true
				p.valLocal = int(v0.a)
			} else if v0.op == 0x41 || v0.op == 0x42 || v0.op == 0x43 || v0.op == 0x44 {
				p.valBits = v0.bits
			} else {
				return p, false
			}
			for k := 1; k < nStores; k++ {
				vk := nodes[stores[k].val]
				if vk.op != v0.op || vk.a != v0.a || vk.bits != v0.bits {
					return p, false
				}
			}

			// Find induction locals (all carried written locals must be simple affine step locals).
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
				if v.op != 0x6a && v.op != 0x6b {
					return p, false
				}
				a, b := int(v.a), int(v.b)
				if v.op == 0x6a && nodes[a].op == 0x41 {
					a, b = b, a
				}
				if a != loc || nodes[b].op != 0x41 {
					return p, false
				}
				step := uint32(nodes[b].bits)
				if v.op == 0x6b {
					step = -step
				}
				if step == 0 {
					return p, false
				}
				inds[nInd] = indRec{local: loc, step: step}
				nInd++
			}
			if nInd == 0 {
				return p, false
			}

			// Identify ptrLocal (step == iterBytes) and optional cntLocal.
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
			cntLocal := -1
			cntStep := uint32(0)
			if nInd == 2 {
				other := inds[1-ptrIdx]
				cntLocal = other.local
				cntStep = other.step
			}

			// Match latch condition.
			condNode := stack[0]
			cond := nodes[condNode]
			p.ptrLocal = ptrLocal
			p.cntLocal = cntLocal
			p.limitLocal = -1
			if cond.op == 0x47 {
				// i32.ne(updated, limit)
				matchNe := func(loc int) (int, bool) {
					if int(cond.a) == values[loc] {
						return int(cond.b), true
					}
					if int(cond.b) == values[loc] {
						return int(cond.a), true
					}
					return -1, false
				}
				var limID int
				if cntLocal < 0 {
					var matched bool
					if limID, matched = matchNe(ptrLocal); !matched {
						return p, false
					}
					p.latch = constFillNePtr
				} else {
					if id, matched := matchNe(cntLocal); matched && cntStep > 0 && (cntStep&(cntStep-1)) == 0 && cntStep <= 64 {
						limID = id
						p.latch = constFillNeCnt
						p.cntStep = cntStep
					} else {
						return p, false
					}
				}
				ln := nodes[limID]
				if ln.op == 0x41 {
					p.limitConst = uint32(ln.bits)
				} else if ln.op == 0x20 && written&(1<<uint(ln.a)) == 0 && f.localType[ln.a] == mtI32 {
					p.limitLocal = int(ln.a)
				} else {
					return p, false
				}
			} else if cntLocal < 0 && condNode == values[ptrLocal] {
				p.latch = constFillNegZeroPtr
			} else if cntLocal >= 0 && condNode == values[cntLocal] && (-cntStep) > 0 && ((-cntStep)&((-cntStep)-1)) == 0 && (-cntStep) <= 64 {
				p.latch = constFillCountdown
				p.cntStep = -cntStep
			} else {
				return p, false
			}

			// Verify all nStores addresses are ptrLocal + optional invLocal + (baseBias + k*elemBytes)
			// covering every lane k = 0..nStores-1 exactly once.
			flatten := func(x int) (hasPtr bool, invLocal int, bias uint32, valid bool) {
				invLocal = -1
				var walk func(int, int) bool
				walk = func(id, d int) bool {
					if d > 16 {
						return false
					}
					nd := nodes[id]
					switch nd.op {
					case 0x41:
						bias += uint32(nd.bits)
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
							if invLocal >= 0 {
								return false
							}
							invLocal = loc
							return true
						}
						return false
					case 0x6a:
						return walk(int(nd.a), d+1) && walk(int(nd.b), d+1)
					default:
						return false
					}
				}
				return hasPtr, invLocal, bias, walk(x, 0)
			}
			var biases [8]uint32
			p.invLocal = -1
			p.memOff = stores[0].memOff
			minBias := uint32(0xffffffff)
			for k := 0; k < nStores; k++ {
				st := stores[k]
				if st.memOff != p.memOff {
					return p, false
				}
				hasPtr, inv, b, valid := flatten(st.addr)
				if !valid || !hasPtr {
					return p, false
				}
				if k == 0 {
					p.invLocal = inv
				} else if inv != p.invLocal {
					return p, false
				}
				biases[k] = b
				if b < minBias {
					minBias = b
				}
			}
			var seen uint8
			for k := 0; k < nStores; k++ {
				d := biases[k] - minBias
				if d%elemBytes != 0 || d/elemBytes >= uint32(nStores) {
					return p, false
				}
				bit := uint8(1 << (d / elemBytes))
				if seen&bit != 0 {
					return p, false
				}
				seen |= bit
			}
			p.baseBias = minBias
			p.storeOp = storeOp
			p.elemBytes = elemBytes
			p.iterBytes = iterBytes
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitConstFillLoop(source *wasm.Reader) {
	if !constFillLoopEnabled || f.dotLoop != nil || f.pureReduce != nil ||
		len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	p, ok := f.inspectConstFillLoop(source)
	if !ok {
		return
	}
	oldPinned, oldFPinned := f.pinned, f.fpinned
	var gp [4]Reg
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
	if available < 1 {
		return
	}
	ptr, remBytes, cnt, memSz := gp[0], gp[1], gp[2], gp[3]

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
	read64 := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg64(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dst, 0)
		} else {
			f.ld64(dst, SP, f.localOff(local))
		}
	}
	for _, loc := range []int{p.ptrLocal, p.cntLocal, p.limitLocal, p.invLocal} {
		if loc >= 0 {
			f.recoverLocal(loc)
			if f.locals[loc].state == lsConstZero {
				_, _, pinned := f.pinReg(loc)
				f.materializeZeroLocal(loc, !pinned)
			}
		}
	}
	if p.valIsLocal {
		f.recoverLocal(p.valLocal)
		if f.locals[p.valLocal].state == lsConstZero {
			_, _, pinned := f.pinReg(p.valLocal)
			f.materializeZeroLocal(p.valLocal, !pinned)
		}
	}

	read32(p.ptrLocal, ptr)
	var guards [8]int
	ng := 0
	guard := func(cc Cond) { guards[ng] = f.a.Bcond(cc); ng++ }

	// Compute total remaining bytes (must be a multiple of iterBytes and >= 64 + iterBytes).
	iterShift := uint8(bits.TrailingZeros32(p.iterBytes))
	switch p.latch {
	case constFillNegZeroPtr:
		f.a.Sub32(remBytes, a64.ZR, ptr)
		if p.iterBytes > 1 {
			f.a.TstImm32(remBytes, p.iterBytes-1)
			guard(condNE)
		}
	case constFillNePtr:
		if p.limitLocal >= 0 {
			read32(p.limitLocal, remBytes)
		} else {
			f.a.MovImm64(remBytes, uint64(p.limitConst))
		}
		f.a.Sub32(remBytes, remBytes, ptr)
		if p.iterBytes > 1 {
			f.a.TstImm32(remBytes, p.iterBytes-1)
			guard(condNE)
		}
	case constFillNeCnt:
		read32(p.cntLocal, cnt)
		if p.limitLocal >= 0 {
			read32(p.limitLocal, X16)
		} else {
			f.a.MovImm64(X16, uint64(p.limitConst))
		}
		f.a.Sub32(X16, X16, cnt)
		if p.cntStep > 1 {
			f.a.TstImm32(X16, p.cntStep-1)
			guard(condNE)
		}
		cntShift := uint8(bits.TrailingZeros32(p.cntStep))
		// remBytes = (diff >> cntShift) << iterShift; guard against 32-bit overflow.
		if cntShift > 0 {
			f.a.LsrImm32(X16, X16, cntShift)
		}
		f.a.LslImm64(remBytes, X16, iterShift)
		f.a.MovImm64(X17, 1<<32)
		f.cmpRR(remBytes, X17, true)
		guard(condAE)
	case constFillCountdown:
		read32(p.cntLocal, cnt)
		if p.cntStep > 1 {
			f.a.TstImm32(cnt, p.cntStep-1)
			guard(condNE)
		}
		cntShift := uint8(bits.TrailingZeros32(p.cntStep))
		f.a.MovReg32(X16, cnt)
		if cntShift > 0 {
			f.a.LsrImm32(X16, X16, cntShift)
		}
		f.a.LslImm64(remBytes, X16, iterShift)
		f.a.MovImm64(X17, 1<<32)
		f.cmpRR(remBytes, X17, true)
		guard(condAE)
	}

	minRem := uint32(64) + p.iterBytes
	f.cmpImm(remBytes, minRem, false)
	guard(condB)

	// Compute start32 = uint32(ptr + invLocal + baseBias) in ptr.
	if p.invLocal >= 0 {
		read32(p.invLocal, X16)
		f.a.Add32(ptr, ptr, X16)
	}
	if p.baseBias != 0 {
		f.a.MovImm64(X16, uint64(p.baseBias))
		f.a.Add32(ptr, ptr, X16)
	}
	// Check [start32, start32 + remBytes) does not wrap 32-bit and fits in linear memory.
	f.a.Add64(X16, ptr, remBytes)
	f.a.MovImm64(X17, 1<<32)
	f.cmpRR(X16, X17, true)
	guard(condA)
	if p.memOff != 0 {
		f.a.MovImm64(X17, uint64(p.memOff))
		f.a.Add64(X16, X16, X17)
	}
	f.ld64(memSz, linMemReg, -int32(bdCurBytes))
	f.cmpRR(X16, memSz, true)
	guard(condA)

	// Broadcast fill value into vFill.
	vFill := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vFill)
	if p.valIsLocal {
		typ := f.localType[p.valLocal]
		if typ == mtF64 || typ == mtF32 {
			if reg, _, pin := f.pinReg(p.valLocal); pin {
				f.recoverLocal(p.valLocal)
				if typ == mtF64 {
					f.a.NeonDupD(vFill, reg)
				} else {
					f.a.NeonDupS(vFill, reg)
				}
			} else {
				if typ == mtF64 {
					f.a.LdrD(vFill, SP, f.localOff(p.valLocal))
					f.a.NeonDupD(vFill, vFill)
				} else {
					f.a.LdrS(vFill, SP, f.localOff(p.valLocal))
					f.a.NeonDupS(vFill, vFill)
				}
			}
		} else {
			switch p.storeOp {
			case 0x3a:
				read32(p.valLocal, X16)
				f.a.NeonDupGprB(vFill, X16)
			case 0x36:
				read32(p.valLocal, X16)
				f.a.NeonDupGprS(vFill, X16)
			case 0x37:
				read64(p.valLocal, X16)
				f.a.NeonDupGprD(vFill, X16)
			}
		}
	} else {
		if p.valBits == 0 {
			f.a.NeonEor16b(vFill, vFill, vFill)
		} else {
			switch p.storeOp {
			case 0x3a:
				f.a.MovImm64(X16, p.valBits&0xff)
				f.a.NeonDupGprB(vFill, X16)
			case 0x36, 0x38:
				f.a.MovImm64(X16, p.valBits&0xffffffff)
				f.a.NeonDupGprS(vFill, X16)
			case 0x37, 0x39:
				f.a.MovImm64(X16, p.valBits)
				f.a.NeonDupGprD(vFill, X16)
			}
		}
	}

	// Host pointer in ptr; compute how many 64-byte chunks to execute in memSz (reused as doneBytes).
	if p.memOff != 0 {
		f.a.MovImm64(X16, uint64(p.memOff))
		f.a.Add64(ptr, ptr, X16)
	}
	f.a.Add64(ptr, ptr, linMemReg)
	// doneBytes = (remBytes - iterBytes) &^ 63
	f.a.SubImm32(memSz, remBytes, p.iterBytes)
	f.a.AndImm32(memSz, memSz, ^uint32(63))
	f.a.MovReg32(remBytes, memSz)

	for f.a.Len()%32 != 0 {
		f.a.Nop()
	}
	loop := f.a.Len()
	f.a.StpQ(vFill, vFill, ptr, 0)
	f.a.StpQ(vFill, vFill, ptr, 32)
	f.a.AddImm64(ptr, ptr, 64)
	f.a.SubsImm32(remBytes, remBytes, 64)
	f.patchBranch19(f.a.Bcond(condNE), loop)

	// Publish updated ptrLocal (ptr_old + doneBytes) and cntLocal if present.
	publish := func(local int, val Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.a.MovReg32(reg, val)
			f.markLocalDirty(local)
		} else {
			f.st64(SP, f.localOff(local), val)
			f.locals[local].state = lsMem
		}
	}
	read32(p.ptrLocal, X16)
	f.a.Add32(X16, X16, memSz)
	publish(p.ptrLocal, X16)
	if p.cntLocal >= 0 {
		// deltaCnt = (doneBytes >> iterShift) << cntShift
		cntShift := uint8(bits.TrailingZeros32(p.cntStep))
		f.a.MovReg32(X16, memSz)
		if iterShift > 0 {
			f.a.LsrImm32(X16, X16, iterShift)
		}
		if cntShift > 0 {
			f.a.LslImm(X16, X16, cntShift, true)
		}
		if p.latch == constFillCountdown {
			f.a.Sub32(cnt, cnt, X16)
		} else {
			f.a.Add32(cnt, cnt, X16)
		}
		publish(p.cntLocal, cnt)
	}

	for i := 0; i < ng; i++ {
		f.patchBranch19(guards[i], f.a.Len())
	}
	f.fpinned = f.fpinned.remove(vFill)
	f.releaseF(vFill)
	f.setFactsForLocal(p.ptrLocal, 0)
	if p.cntLocal >= 0 {
		f.setFactsForLocal(p.cntLocal, 0)
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("const-fill-vector")
}
