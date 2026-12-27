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

var byteXorMaskEnabled = true

type byteXorMaskPlan struct {
	idxLocal   int
	limitLocal int // -1 if limit is constant
	limitConst uint32
	bufBase    uint32 // constant base added to idxLocal (mod 2^32)
	bufInv     int    // optional invariant local added to bufBase (-1 if none)
	bufMemOff  uint32 // Wasm memarg offset on buffer load/store
	keyInv     int    // invariant local for key base (-1 if constant only)
	keyBias    uint32 // constant offset added to keyInv (mod 2^32)
	keyMemOff  uint32 // Wasm memarg offset on key load
	keyOrMask  bool   // true if key address uses OR instead of ADD (requires keyAddr&3 == 0)
	unroll     uint32 // 1 or 2 bytes per Wasm loop iteration
	latchLtU   bool   // true for lt_u, false for ne
}

type byteXorNode struct {
	op     byte
	a, b   int16
	v      uint32
	memOff uint32
}

func (f *fn) inspectByteXorMaskLoop(source *wasm.Reader) (p byteXorMaskPlan, ok bool) {
	if f.nLocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [96]byteXorNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = byteXorNode{op: 0x20, a: int16(i)}
		values[i] = i
	}
	var stack [16]int
	depth := 0
	type stRec struct {
		addr, val int
		memOff    uint32
	}
	var stores [2]stRec
	nStores := 0
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	addNode := func(nd byteXorNode) int {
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
			if err != nil || int(x) >= f.nLocals || f.localType[x] != mtI32 {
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
			if err != nil {
				return p, false
			}
			if !push(addNode(byteXorNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x71, 0x72, 0x73, 0x47, 0x49:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(byteXorNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x2d: // i32.load8_u
			if depth == 0 {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			x := addNode(byteXorNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x3a: // i32.store8
			if depth < 2 || nStores == len(stores) {
				return p, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			depth -= 2
			stores[nStores] = stRec{addr: stack[depth], val: stack[depth+1], memOff: uint32(off)}
			nStores++
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 || nStores == 0 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return p, false
			}
			cond := nodes[stack[0]]
			if cond.op != 0x47 && cond.op != 0x49 {
				return p, false
			}
			// Find unique carried index local with step == nStores.
			idxLocal := -1
			for loc := 0; loc < f.nLocals; loc++ {
				if written&(1<<loc) == 0 {
					continue
				}
				if entryRead[loc] {
					if idxLocal >= 0 {
						return p, false
					}
					idxLocal = loc
				}
			}
			if idxLocal < 0 {
				return p, false
			}
			inc := nodes[values[idxLocal]]
			if inc.op != 0x6a {
				return p, false
			}
			ia, ib := int(inc.a), int(inc.b)
			if nodes[ia].op == 0x41 {
				ia, ib = ib, ia
			}
			if ia != idxLocal || nodes[ib].op != 0x41 || nodes[ib].v != uint32(nStores) {
				return p, false
			}
			// Match latch condition against values[idxLocal] and an invariant limit.
			var limNode int
			if int(cond.a) == values[idxLocal] {
				limNode = int(cond.b)
			} else if cond.op == 0x47 && int(cond.b) == values[idxLocal] {
				limNode = int(cond.a)
			} else {
				return p, false
			}
			lim := nodes[limNode]
			p.idxLocal = idxLocal
			p.unroll = uint32(nStores)
			p.latchLtU = cond.op == 0x49
			if lim.op == 0x41 {
				p.limitLocal = -1
				p.limitConst = lim.v
			} else if lim.op == 0x20 && written&(1<<uint(lim.a)) == 0 {
				p.limitLocal = int(lim.a)
			} else {
				return p, false
			}

			// Helper: flatten linear sum (only 0x6a) into (hasIdx, invLocal, bias).
			flatten := func(x int) (hasIdx bool, invLocal int, bias uint32, valid bool) {
				invLocal = -1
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
						if loc == idxLocal {
							if hasIdx {
								return false
							}
							hasIdx = true
							return true
						}
						if written&(1<<uint(loc)) == 0 {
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
				return hasIdx, invLocal, bias, walk(x, 0)
			}

			// Verify each store k=0..nStores-1 is buf[idx+k] ^= key[(idx+k)&3].
			p.bufInv = -1
			p.keyInv = -1
			var usedLoad [96]bool
			for k := 0; k < nStores; k++ {
				st := stores[k]
				hasIdx, bInv, bBias, ok := flatten(st.addr)
				if !ok || !hasIdx {
					return p, false
				}
				if k == 0 {
					p.bufInv, p.bufBase, p.bufMemOff = bInv, bBias, st.memOff
				} else if bInv != p.bufInv || bBias != p.bufBase+uint32(k) || st.memOff != p.bufMemOff {
					return p, false
				}
				xv := nodes[st.val]
				if xv.op != 0x73 {
					return p, false
				}
				la, lb := nodes[xv.a], nodes[xv.b]
				if la.op != 0x2d || lb.op != 0x2d {
					return p, false
				}
				usedLoad[xv.a] = true
				usedLoad[xv.b] = true
				// One load must match the exact store address; the other is the key byte.
				bufLoad, keyLoad := la, lb
				hA, iA, bsA, okA := flatten(int(la.a))
				if !(okA && hA && iA == bInv && bsA == bBias && la.memOff == st.memOff) {
					hB, iB, bsB, okB := flatten(int(lb.a))
					if !(okB && hB && iB == bInv && bsB == bBias && lb.memOff == st.memOff) {
						return p, false
					}
					bufLoad, keyLoad = lb, la
				}
				_ = bufLoad
				// Key load address must be keyBase (+ or |) ((idx + k) & mask),
				// where mask == 3, or mask == 2 when unroll == 2 and k == 0 (since idx is even!).
				ka := nodes[keyLoad.a]
				if ka.op != 0x72 && ka.op != 0x6a {
					return p, false
				}
				orForm := ka.op == 0x72
				kbNode, kmNode := int(ka.a), int(ka.b)
				if nodes[kmNode].op != 0x71 {
					kbNode, kmNode = kmNode, kbNode
				}
				if nodes[kmNode].op != 0x71 {
					return p, false
				}
				kHasIdx, kInv, kBias, okK := flatten(kbNode)
				if !okK || kHasIdx {
					return p, false
				}
				if k == 0 {
					p.keyInv, p.keyBias, p.keyMemOff, p.keyOrMask = kInv, kBias, keyLoad.memOff, orForm
				} else if kInv != p.keyInv || kBias != p.keyBias || keyLoad.memOff != p.keyMemOff || orForm != p.keyOrMask {
					return p, false
				}
				// Verify mask expression is (idx + k) & 3 (or idx & 2 for unroll==2, k==0).
				mn := nodes[kmNode]
				ma, mb := int(mn.a), int(mn.b)
				if nodes[ma].op == 0x41 {
					ma, mb = mb, ma
				}
				if nodes[mb].op != 0x41 {
					return p, false
				}
				maskVal := nodes[mb].v
				wantMask := maskVal == 3 || (nStores == 2 && k == 0 && maskVal == 2)
				if !wantMask {
					return p, false
				}
				mHasIdx, mInv, mBias, okM := flatten(ma)
				if !okM || !mHasIdx || mInv >= 0 || mBias != uint32(k) {
					return p, false
				}
			}
			// Reject any dead/unmatched i32.load8_u so OOB load traps are never dropped.
			for i := f.nLocals; i < n; i++ {
				if nodes[i].op == 0x2d && !usedLoad[i] {
					return p, false
				}
			}
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitByteXorMaskLoop(source *wasm.Reader) {
	if !byteXorMaskEnabled || f.dotLoop != nil || f.pureReduce != nil ||
		len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	p, ok := f.inspectByteXorMaskLoop(source)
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
	// Check 2 free FP registers for vMask and vBuf.
	available := 0
	blocked := f.blockedFRegs(0)
	for _, r := range fpAllocRegs {
		if !blocked.has(r) && f.fregUser[r] == nilNodeID {
			available++
		}
	}
	if available < 2 {
		return
	}
	idx, rem, ptr, keyAddr, memSz := gp[0], gp[1], gp[2], gp[3], gp[4]

	read := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dst, 0)
		} else {
			f.ld32(dst, SP, f.localOff(local))
		}
	}
	for _, loc := range []int{p.idxLocal, p.limitLocal, p.bufInv, p.keyInv} {
		if loc >= 0 {
			f.recoverLocal(loc)
			if f.locals[loc].state == lsConstZero {
				_, _, pinned := f.pinReg(loc)
				f.materializeZeroLocal(loc, !pinned)
			}
		}
	}

	read(p.idxLocal, idx)
	if p.limitLocal >= 0 {
		read(p.limitLocal, rem)
	} else {
		f.a.MovImm64(rem, uint64(p.limitConst))
	}

	var guards [10]int
	ng := 0
	guard := func(cc Cond) { guards[ng] = f.a.Bcond(cc); ng++ }

	// Guard: idx <u limit, (idx & 3) == 0, rem = limit - idx >= 16 + unroll.
	f.cmpRR(idx, rem, false)
	guard(condAE)
	f.a.TstImm32(idx, 3)
	guard(condNE)
	f.a.Sub32(rem, rem, idx)
	minRem := uint32(16) + p.unroll
	f.cmpImm(rem, minRem, false)
	guard(condB)
	if p.unroll == 2 && !p.latchLtU {
		f.a.TstImm32(rem, 1)
		guard(condNE)
	}

	// Compute keyAddr = uint32(keyInv + keyBias) and check 4-byte bounds + optional alignment.
	if p.keyInv >= 0 {
		read(p.keyInv, keyAddr)
		if p.keyBias != 0 {
			f.a.MovImm64(X16, uint64(p.keyBias))
			f.a.Add32(keyAddr, keyAddr, X16)
		}
	} else {
		f.a.MovImm64(keyAddr, uint64(p.keyBias))
	}
	if p.keyOrMask {
		f.a.TstImm32(keyAddr, 3)
		guard(condNE)
	}
	// Check keyAddr + 4 <= 2^32 and keyAddr + keyMemOff + 4 <= memSize.
	f.ld64(memSz, linMemReg, -int32(bdCurBytes))
	f.a.AddImm64(X16, keyAddr, 4)
	f.a.MovImm64(X17, 1<<32)
	f.cmpRR(X16, X17, true)
	guard(condA)
	if p.keyMemOff != 0 {
		f.a.MovImm64(X17, uint64(p.keyMemOff))
		f.a.Add64(X16, X16, X17)
	}
	f.cmpRR(X16, memSz, true)
	guard(condA)

	// Compute bufStart = uint32(bufInv + bufBase + idx) in ptr and check bounds + wrap.
	if p.bufInv >= 0 {
		read(p.bufInv, ptr)
		f.a.Add32(ptr, ptr, idx)
	} else {
		f.a.MovReg32(ptr, idx)
	}
	if p.bufBase != 0 {
		f.a.MovImm64(X16, uint64(p.bufBase))
		f.a.Add32(ptr, ptr, X16)
	}
	// vecBytes = ((rem - unroll) &^ 15) <= rem. Guarding [ptr, ptr+rem) is even simpler and exact.
	f.a.Add64(X16, ptr, rem)
	f.a.MovImm64(X17, 1<<32)
	f.cmpRR(X16, X17, true)
	guard(condA)
	if p.bufMemOff != 0 {
		f.a.MovImm64(X17, uint64(p.bufMemOff))
		f.a.Add64(X16, X16, X17)
	}
	f.cmpRR(X16, memSz, true)
	guard(condA)

	// Non-aliasing guard between [keyStart, keyStart+4) and [bufStart, bufStart+rem).
	// Compute full 64-bit linear addresses keyStart (in keyAddr) and bufStart (in ptr).
	if p.keyMemOff != 0 {
		f.a.MovImm64(X16, uint64(p.keyMemOff))
		f.a.Add64(keyAddr, keyAddr, X16)
	}
	if p.bufMemOff != 0 {
		f.a.MovImm64(X16, uint64(p.bufMemOff))
		f.a.Add64(ptr, ptr, X16)
	}
	// Disjoint iff (keyAddr + 4 <= ptr) || (ptr + rem <= keyAddr).
	// Overlap iff (keyAddr + 4 > ptr) && (ptr + rem > keyAddr) -> fallback.
	f.a.AddImm64(X16, keyAddr, 4)
	f.cmpRR(X16, ptr, true)
	disjoint1 := f.a.Bcond(condBE)
	f.a.Add64(X16, ptr, rem)
	f.cmpRR(X16, keyAddr, true)
	guard(condA)
	f.patchBranch19(disjoint1, f.a.Len())

	// Load 4-byte repeating mask into vMask (16 bytes) and convert ptr to host address.
	vMask := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vMask)
	vBuf := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vBuf)
	f.a.Add64(keyAddr, keyAddr, linMemReg)
	f.a.Load32(X16, keyAddr, 0)
	f.a.NeonDupGprS(vMask, X16)
	f.a.Add64(ptr, ptr, linMemReg)

	for f.a.Len()%32 != 0 {
		f.a.Nop()
	}
	loop := f.a.Len()
	f.a.LdrQ(vBuf, ptr, 0)
	f.a.NeonEor16b(vBuf, vBuf, vMask)
	f.a.StrQ(ptr, 0, vBuf)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.AddImm32(idx, idx, 16)
	f.a.SubImm32(rem, rem, 16)
	f.cmpImm(rem, minRem, false)
	f.patchBranch19(f.a.Bcond(condAE), loop)

	// Publish updated idx and fall through to scalar tail (which handles final 2..17 bytes).
	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
		f.markLocalDirty(p.idxLocal)
	} else {
		f.st64(SP, f.localOff(p.idxLocal), idx)
		f.locals[p.idxLocal].state = lsMem
	}

	for i := 0; i < ng; i++ {
		f.patchBranch19(guards[i], f.a.Len())
	}
	f.fpinned = f.fpinned.remove(vMask).remove(vBuf)
	f.releaseF(vMask)
	f.releaseF(vBuf)
	f.setFactsForLocal(p.idxLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("byte-xor-mask-vector")
}
