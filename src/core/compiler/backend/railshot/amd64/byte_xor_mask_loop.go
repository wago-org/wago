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

var byteXorMaskEnabled = true

type byteXorMaskPlan struct {
	idxLocal   int
	limitLocal int
	limitConst uint32
	unroll     uint32
	bufBase    uint32
	bufBaseLoc int
	bufMemOff  uint32
	keyBase    uint32
	keyBaseLoc int
	keyMemOff  uint32
}

type bxNode struct {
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
	var nodes [96]bxNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := f.nLocals
	for i := 0; i < n; i++ {
		nodes[i] = bxNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd bxNode) int {
		if n == len(nodes) {
			return -1
		}
		nodes[n] = nd
		n++
		return n - 1
	}
	type storeRec struct {
		addr, val int
		memOff    uint32
	}
	var stores [4]storeRec
	nStores := 0
	for scan.Offset()-start < 160 {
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
			if err != nil || !push(addNode(bxNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x71, 0x72, 0x73, 0x47:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(bxNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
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
			x := addNode(bxNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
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
			stores[nStores] = storeRec{addr: stack[depth], val: stack[depth+1], memOff: uint32(off)}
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
			if nStores != 1 && nStores != 2 {
				return p, false
			}
			cond := nodes[stack[0]]
			if cond.op != 0x47 {
				return p, false
			}
			idxLocal := -1
			for loc := 0; loc < f.nLocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if idxLocal >= 0 || f.localType[loc] != mtI32 {
					return p, false
				}
				idxLocal = loc
			}
			if idxLocal < 0 {
				return p, false
			}
			upd := nodes[values[idxLocal]]
			if upd.op != 0x6a {
				return p, false
			}
			ua, ub := int(upd.a), int(upd.b)
			if nodes[ua].op == 0x41 {
				ua, ub = ub, ua
			}
			if ua != idxLocal || nodes[ub].op != 0x41 || nodes[ub].v != uint32(nStores) {
				return p, false
			}
			var limID int
			if int(cond.a) == values[idxLocal] {
				limID = int(cond.b)
			} else if int(cond.b) == values[idxLocal] {
				limID = int(cond.a)
			} else {
				return p, false
			}
			lim := nodes[limID]
			p.limitLocal = -1
			if lim.op == 0x41 {
				p.limitConst = lim.v
			} else if lim.op == 0x20 && written&(1<<uint(lim.a)) == 0 && f.localType[lim.a] == mtI32 {
				p.limitLocal = int(lim.a)
			} else {
				return p, false
			}

			flatten := func(x int) (hasIdx bool, invLoc int, bias uint32, valid bool) {
				invLoc = -1
				var walk func(int, int) bool
				walk = func(id, d int) bool {
					if d > 12 {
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
				return hasIdx, invLoc, bias, walk(x, 0)
			}

			matchKeyAddr := func(x int, lane uint32) (invLoc int, base uint32, valid bool) {
				invLoc = -1
				hasMod := false
				var walk func(int, int) bool
				walk = func(id, d int) bool {
					if d > 12 {
						return false
					}
					nd := nodes[id]
					switch nd.op {
					case 0x41:
						base += nd.v
						return true
					case 0x20:
						loc := int(nd.a)
						if loc != idxLocal && written&(1<<uint(loc)) == 0 && f.localType[loc] == mtI32 {
							if invLoc >= 0 {
								return false
							}
							invLoc = loc
							return true
						}
						return false
					case 0x6a:
						return walk(int(nd.a), d+1) && walk(int(nd.b), d+1)
					case 0x71:
						if hasMod {
							return false
						}
						a, b := int(nd.a), int(nd.b)
						if nodes[a].op == 0x41 {
							a, b = b, a
						}
						if nodes[b].op != 0x41 {
							return false
						}
						mask := nodes[b].v
						hasI, iLoc, bias, okF := flatten(a)
						if !okF || !hasI || iLoc >= 0 {
							return false
						}
						if mask == 3 && bias == lane {
							hasMod = true
							return true
						}
						if nStores == 2 && mask == 2 && lane == 0 && bias == 0 {
							hasMod = true
							return true
						}
						return false
					case 0x72:
						if hasMod || nStores != 2 || lane != 1 {
							return false
						}
						a, b := int(nd.a), int(nd.b)
						if nodes[a].op == 0x41 {
							a, b = b, a
						}
						if nodes[b].op != 0x41 || nodes[b].v != 1 {
							return false
						}
						inner := nodes[a]
						if inner.op != 0x71 {
							return false
						}
						ia, ib := int(inner.a), int(inner.b)
						if nodes[ia].op == 0x41 {
							ia, ib = ib, ia
						}
						if ia == idxLocal && nodes[ib].op == 0x41 && nodes[ib].v == 2 {
							hasMod = true
							return true
						}
						return false
					default:
						return false
					}
				}
				return invLoc, base, walk(x, 0) && hasMod
			}

			var usedLoad [96]bool
			var sawLane [2]bool
			p.bufBaseLoc = -1
			p.keyBaseLoc = -1
			for s := 0; s < nStores; s++ {
				st := stores[s]
				hasI, bLoc, bBias, okB := flatten(st.addr)
				if !okB || !hasI {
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
				var keyLoad bxNode
				hasI2, bLoc2, bBias2, okB2 := flatten(int(la.a))
				if okB2 && hasI2 && bLoc2 == bLoc && bBias2 == bBias && la.memOff == st.memOff {
					keyLoad = lb
				} else {
					hasI2, bLoc2, bBias2, okB2 = flatten(int(lb.a))
					if !okB2 || !hasI2 || bLoc2 != bLoc || bBias2 != bBias || lb.memOff != st.memOff {
						return p, false
					}
					keyLoad = la
				}
				var lane uint32
				if s == 0 {
					p.bufBaseLoc = bLoc
					p.bufBase = bBias
					p.bufMemOff = st.memOff
					lane = 0
					if nStores == 2 {
						if kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 0); okK {
							p.keyBaseLoc = kLoc
							p.keyBase = kBase
							p.keyMemOff = keyLoad.memOff
							lane = 0
						} else if kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 1); okK {
							p.bufBase = bBias - 1
							p.keyBaseLoc = kLoc
							p.keyBase = kBase
							p.keyMemOff = keyLoad.memOff
							lane = 1
						} else {
							return p, false
						}
					} else {
						kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 0)
						if !okK {
							return p, false
						}
						p.keyBaseLoc = kLoc
						p.keyBase = kBase
						p.keyMemOff = keyLoad.memOff
					}
				} else {
					if bLoc != p.bufBaseLoc || st.memOff != p.bufMemOff {
						return p, false
					}
					lane = bBias - p.bufBase
					if lane > 1 {
						return p, false
					}
					kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), lane)
					if !okK || kLoc != p.keyBaseLoc || kBase != p.keyBase || keyLoad.memOff != p.keyMemOff {
						return p, false
					}
				}
				if sawLane[lane] {
					return p, false
				}
				sawLane[lane] = true
			}
			for l := 0; l < nStores; l++ {
				if !sawLane[l] {
					return p, false
				}
			}
			for i := f.nLocals; i < n; i++ {
				if nodes[i].op == 0x2d && !usedLoad[i] {
					return p, false
				}
			}
			p.idxLocal = idxLocal
			p.unroll = uint32(nStores)
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func (f *fn) emitByteXorMaskLoop(source *wasm.Reader) {
	if !byteXorMaskEnabled || f.byteReduceLoop != nil || f.usesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	p, ok := f.inspectByteXorMaskLoop(source)
	if !ok {
		return
	}
	var localPins regallocReadMask
	if regallocCheckEnabled {
		localPins = f.checkProtectLocalPins()
		defer checkRestoreRead(f, localPins)
	}
	gpBlocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved).add(RAX).add(RDX)
	var regs [5]Reg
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
	var vecs [2]Reg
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

	idxR, remR, doneR, bufAddr, keyAddr := regs[0], regs[1], regs[2], regs[3], regs[4]
	vKey, vData := vecs[0], vecs[1]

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
	for _, loc := range []int{p.idxLocal, p.limitLocal, p.bufBaseLoc, p.keyBaseLoc} {
		if loc >= 0 {
			f.recoverLocal(loc)
		}
	}

	var guards [10]int
	nGuards := 0
	guard := func(cc Cond) {
		guards[nGuards] = f.a.JccPlaceholder(cc)
		nGuards++
	}

	read32(p.idxLocal, idxR)
	// Require idx % 4 == 0 so repeating 4-byte key aligns directly to byte 0.
	f.a.TestImm(idxR, 3, false)
	guard(condNE)

	if p.limitLocal >= 0 {
		read32(p.limitLocal, remR)
	} else {
		f.a.MovImm32(remR, int32(p.limitConst))
	}
	f.a.Sub32(remR, idxR)
	if p.unroll == 2 {
		f.a.TestImm(remR, 1, false)
		guard(condNE)
	}
	// Leave >= 1 source iteration for the scalar tail.
	f.a.AluRI(cmpDigit, remR, int32(16+p.unroll), false)
	guard(condB)

	// doneR = (remR - p.unroll) &^ 15
	f.a.MovRegReg32(doneR, remR)
	f.a.AluRI(5, doneR, int32(p.unroll), false)
	f.a.AluRI(4, doneR, ^int32(15), false)

	// Compute 32-bit buf start = idx + bufBase (zero-extended in 64-bit bufAddr).
	f.a.MovRegReg32(bufAddr, idxR)
	if p.bufBaseLoc >= 0 {
		read32(p.bufBaseLoc, RAX)
		f.a.Add32(bufAddr, RAX)
	}
	if p.bufBase != 0 {
		f.a.AluRI(0, bufAddr, int32(p.bufBase), false)
	}
	// Wrap check: uint64(bufAddr) + uint64(doneR) <= 1<<32.
	f.a.MovReg64(RAX, bufAddr)
	f.a.Add64(RAX, doneR)
	f.a.MovImm64(RDX, 1<<32)
	f.a.Cmp64(RAX, RDX)
	guard(condA)

	// Effective buf range [bufStart, bufEnd) with memOff.
	if p.bufMemOff != 0 {
		f.a.MovImm64(RDX, uint64(p.bufMemOff))
		f.a.Add64(bufAddr, RDX)
		f.a.Add64(RAX, RDX)
	}
	// Bounds check against current memory size.
	if f.memSizeReg != regNone {
		f.a.Cmp64(RAX, f.memSizeReg)
	} else {
		f.a.Load64(RDX, RBX, -bdCurBytes)
		f.a.Cmp64(RAX, RDX)
	}
	guard(condA)

	// Compute 32-bit key start = keyBase, check 4-byte wrap & bounds.
	if p.keyBaseLoc >= 0 {
		read32(p.keyBaseLoc, keyAddr)
	} else {
		f.a.XorSelf32(keyAddr)
	}
	if p.keyBase != 0 {
		f.a.AluRI(0, keyAddr, int32(p.keyBase), false)
	}
	f.a.MovReg64(RDX, keyAddr)
	f.a.AluRI(0, RDX, 4, true)
	f.a.MovImm64(RAX, 1<<32)
	f.a.Cmp64(RDX, RAX)
	guard(condA)
	if p.keyMemOff != 0 {
		f.a.MovImm64(RAX, uint64(p.keyMemOff))
		f.a.Add64(keyAddr, RAX)
		f.a.Add64(RDX, RAX)
	}
	if f.memSizeReg != regNone {
		f.a.Cmp64(RDX, f.memSizeReg)
	} else {
		f.a.Load64(RAX, RBX, -bdCurBytes)
		f.a.Cmp64(RDX, RAX)
	}
	guard(condA)

	// Non-aliasing check: [bufAddr, bufAddr+doneR) disjoint from [keyAddr, keyAddr+4).
	// Overlapping iff bufAddr < keyAddr+4 && keyAddr < bufAddr+doneR.
	f.a.Cmp64(bufAddr, RDX) // RDX == keyAddr + 4
	noOverlap1 := f.a.JccPlaceholder(condAE)
	f.a.MovReg64(RAX, bufAddr)
	f.a.Add64(RAX, doneR)
	f.a.Cmp64(keyAddr, RAX)
	guard(condB) // overlap -> scalar fallback
	f.a.PatchRel32(noOverlap1, f.a.Len())

	// Load 4-byte key and broadcast across all 4 lanes of vKey.
	f.a.Add64(keyAddr, RBX)
	f.a.Load32(RAX, keyAddr, 0)
	f.a.MovGprToXmm(vKey, RAX, false)
	f.a.Pshufd(vKey, vKey, 0x00)

	f.a.Add64(bufAddr, RBX)
	f.a.MovRegReg32(remR, doneR)
	f.a.AlignLoop32()
	loop := f.a.Len()
	f.mov128LoadDisp(vData, bufAddr, 0)
	opVPxor.emit(f, vData, vData, vKey)
	f.mov128StoreDisp(bufAddr, 0, vData)
	f.a.AluRI(0, bufAddr, 16, true)
	f.a.AluRI(5, remR, 16, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

	// Advance idxLocal by doneR and publish back.
	f.a.Add32(idxR, doneR)
	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		if regallocCheckEnabled {
			f.checkAllowLocalPinWrite(localPins, p.idxLocal)
		}
		f.a.MovRegReg32(reg, idxR)
		f.markLocalDirty(p.idxLocal)
	} else {
		f.storeFrameInt(f.localAddr(p.idxLocal), idxR, mtI32)
		f.locals[p.idxLocal].state = lsMem
	}

	for i := 0; i < nGuards; i++ {
		f.a.PatchRel32(guards[i], f.a.Len())
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("byte-xor-mask-vector")
}
