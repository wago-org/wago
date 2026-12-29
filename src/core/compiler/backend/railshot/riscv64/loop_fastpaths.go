// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"math/bits"
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

var (
	rvLoopFastPathsEnabled = os.Getenv("WAGO_RV64_NO_LOOP_FASTPATHS") != "1"
	rvByteXorMaskEnabled   = os.Getenv("WAGO_RV64_NO_BYTE_XOR_MASK") != "1"
	rvConstFillEnabled     = os.Getenv("WAGO_RV64_NO_CONST_FILL") != "1"
	rvFloatDotEnabled      = os.Getenv("WAGO_RV64_NO_FLOAT_DOT") != "1"
	rvMinPlusBranchEnabled = os.Getenv("WAGO_RV64_NO_MINPLUS_BRANCH") != "1"
	rvPureLaneEnabled      = os.Getenv("WAGO_RV64_NO_PURE_LANE") != "1"
)

func rvReadMemArg(r *wasm.Reader) (mem uint32, off uint64, err error) {
	flags, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	if flags&0x40 != 0 {
		mem, err = r.U32()
		if err != nil {
			return 0, 0, err
		}
	}
	off, err = r.U64()
	return mem, off, err
}

func rvHasSimpleMem0(state *moduleState) bool {
	return state != nil && state.memoryCount >= 1 && len(state.memories) >= 1 &&
		!state.memories[0].Limits.Addr64 && !state.memories[0].Shared
}

func rvLoadMem0BaseAndSize(emit *integerEmitter, baseReg, sizeReg enc.Reg) {
	if emit.mode.production {
		emit.productionMemoryBaseAt(0, baseReg)
		emit.productionMemorySizeAt(0, sizeReg)
	} else {
		emit.a.Ld(enc.Scratch0, enc.X24, 0)
		emit.a.Ld(baseReg, enc.Scratch0, 0)
		emit.a.Ld(sizeReg, enc.Scratch0, 8)
	}
}

// rvEmitPeriodicInterruptBreak emits a low-overhead cooperative interrupt check
// every 256 bulk iterations when emit.mode.interruptible is true. If an
// interrupt is pending, it branches to breakSite (which publishes updated
// locals and falls through into the scalar loop header, immediately trapping).
func rvEmitPeriodicInterruptBreak(emit *integerEmitter, remReg enc.Reg, breakSites *[]int) {
	if !emit.mode.production || !emit.mode.interruptible {
		return
	}
	emit.a.Andi(enc.X28, remReg, 0xff)
	skip := emit.a.Len()
	emit.a.Branch(enc.NE, enc.X28, enc.Zero, 0)
	emit.productionInterruptLoad()
	*breakSites = append(*breakSites, emit.a.Len())
	emit.a.Branch(enc.NE, enc.X29, enc.Zero, 0)
	if err := emit.a.PatchBranch(skip, emit.a.Len()); err != nil {
		emit.err = err
	}
}

// emitRVLoopFastPaths emits an optional preheader fast path immediately before
// a zero-arity loop header in walkInteger (pass 2 only). Every fast path guards
// alignment, 32-bit address wrap, memory bounds, and aliasing, processes bulk
// iterations while leaving >= 1 source iteration for the scalar loop tail,
// writes updated locals back to their canonical stack homes, and falls through
// to the original scalar loop without consuming any bytes from source.
func emitRVLoopFastPaths(
	source *wasm.Reader,
	nlocals int,
	locals, localRefs []bool,
	state *moduleState,
	emit *integerEmitter,
) int {
	if !rvLoopFastPathsEnabled || emit == nil || emit.err != nil || emit.a.Err() != nil {
		return -1
	}
	if profileEnabled {
		return -1
	}
	// Non-production mode keeps the trap-cell pointer live in X12; the 5 bulk
	// loop fast paths clobber X12 (for memSize or temp pool) so restrict them
	// to production mode.
	if emit.mode.production {
		hasMem0 := rvHasSimpleMem0(state)
		if hasMem0 && rvByteXorMaskEnabled && emitRVByteXorMaskLoop(source, nlocals, locals, localRefs, emit) {
			return -1
		}
		if hasMem0 && rvConstFillEnabled && emitRVConstFillLoop(source, nlocals, locals, localRefs, emit) {
			return -1
		}
		if hasMem0 && rvFloatDotEnabled && emitRVFloatDotLoop(source, nlocals, locals, localRefs, emit) {
			return -1
		}
		if hasMem0 && rvMinPlusBranchEnabled && emitRVMinPlusBranchLoop(source, nlocals, locals, localRefs, emit) {
			return -1
		}
		if rvPureLaneEnabled && emitRVPureLaneLoop(source, nlocals, locals, localRefs, hasMem0, emit) {
			return -1
		}
	}
	return emitRVPopcountLoopSummary(source, nlocals, locals, localRefs, emit)
}

// -----------------------------------------------------------------------------
// 1. 64-bit SWAR repeating-4-byte-key XOR mask (32 bytes/iter via 4x Ld/Xor/Sd)
// -----------------------------------------------------------------------------

type rvByteXorPlan struct {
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

type rvBXNode struct {
	op     byte
	a, b   int16
	v      uint32
	memOff uint32
}

func inspectRVByteXorMaskLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool) (p rvByteXorPlan, ok bool) {
	if nlocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [96]rvBXNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := nlocals
	for i := 0; i < n; i++ {
		nodes[i] = rvBXNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd rvBXNode) int {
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
			if err != nil || int(x) >= nlocals || locals[x] || localRefs[x] {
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
			if err != nil || !push(addNode(rvBXNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x71, 0x72, 0x73, 0x47:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(rvBXNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x2d:
			if depth == 0 {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			x := addNode(rvBXNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x3a:
			if depth < 2 || nStores == len(stores) {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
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
			for loc := 0; loc < nlocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if idxLocal >= 0 {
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
			} else if lim.op == 0x20 && written&(1<<uint(lim.a)) == 0 {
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
						if written&(1<<uint(loc)) == 0 {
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
						if loc != idxLocal && written&(1<<uint(loc)) == 0 {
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

			var sawLane [2]bool
			var usedLoad [len(nodes)]bool
			p.bufBaseLoc, p.keyBaseLoc = -1, -1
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
				var keyLoad rvBXNode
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
					p.bufBaseLoc, p.bufBase, p.bufMemOff = bLoc, bBias, st.memOff
					if nStores == 2 {
						if kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 0); okK {
							p.keyBaseLoc, p.keyBase, p.keyMemOff, lane = kLoc, kBase, keyLoad.memOff, 0
						} else if kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 1); okK {
							p.bufBase = bBias - 1
							p.keyBaseLoc, p.keyBase, p.keyMemOff, lane = kLoc, kBase, keyLoad.memOff, 1
						} else {
							return p, false
						}
					} else {
						kLoc, kBase, okK := matchKeyAddr(int(keyLoad.a), 0)
						if !okK {
							return p, false
						}
						p.keyBaseLoc, p.keyBase, p.keyMemOff, lane = kLoc, kBase, keyLoad.memOff, 0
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
			for i := nlocals; i < n; i++ {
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

func emitRVByteXorMaskLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, emit *integerEmitter) bool {
	p, ok := inspectRVByteXorMaskLoop(source, nlocals, locals, localRefs)
	if !ok {
		return false
	}
	// Reg map: X5=idx, X6=rem, X7=done, X9=bufAddr, X10=keyAddr, X11=memBase, X12=memSize, X13=key64, X14..X17=data, X18/X19=tmp.
	var guards []int
	guard := func(cond enc.Cond, l, r enc.Reg) {
		guards = append(guards, emit.a.Len())
		emit.a.Branch(cond, l, r, 0)
	}

	emit.Load(5, emit.LocalOffset(p.idxLocal), false)
	emit.a.Andi(enc.X18, enc.X5, 3)
	guard(enc.NE, enc.X18, enc.Zero)

	if p.limitLocal >= 0 {
		emit.Load(6, emit.LocalOffset(p.limitLocal), false)
	} else {
		emit.a.Constant32(enc.X6, p.limitConst)
	}
	emit.a.Subw(enc.X6, enc.X6, enc.X5)
	emit.a.ZeroExtend32(enc.X6, enc.X6)
	if p.unroll == 2 {
		emit.a.Andi(enc.X18, enc.X6, 1)
		guard(enc.NE, enc.X18, enc.Zero)
	}
	// Require >= 32 + unroll bytes so >= 1 scalar iteration remains.
	emit.a.Addi(enc.X18, enc.Zero, int32(32+p.unroll))
	guard(enc.LTU, enc.X6, enc.X18)

	// done = (rem - unroll) &^ 31
	emit.a.Addi(enc.X7, enc.X6, -int32(p.unroll))
	emit.a.Andi(enc.X7, enc.X7, -32)

	// bufAddr (32-bit unsigned) = idx + bufBase
	emit.a.Addi(enc.X9, enc.X5, 0)
	if p.bufBaseLoc >= 0 {
		emit.Load(18, emit.LocalOffset(p.bufBaseLoc), false)
		emit.a.Addw(enc.X9, enc.X9, enc.X18)
		emit.a.ZeroExtend32(enc.X9, enc.X9)
	}
	if p.bufBase != 0 {
		emit.a.Constant32(enc.X18, p.bufBase)
		emit.a.Addw(enc.X9, enc.X9, enc.X18)
		emit.a.ZeroExtend32(enc.X9, enc.X9)
	}
	// Check 32-bit wrap: bufAddr + done <= 1<<32.
	emit.a.Add(enc.X18, enc.X9, enc.X7)
	emit.a.Constant64(enc.X19, 1<<32)
	guard(enc.LTU, enc.X19, enc.X18)

	if p.bufMemOff != 0 {
		emit.a.Constant64(enc.X19, int64(p.bufMemOff))
		emit.a.Add(enc.X9, enc.X9, enc.X19)
		emit.a.Add(enc.X18, enc.X18, enc.X19)
	}
	// Require 8-byte alignment for native Ld/Sd (linear memory base is page-aligned).
	emit.a.Andi(enc.X19, enc.X9, 7)
	guard(enc.NE, enc.X19, enc.Zero)

	rvLoadMem0BaseAndSize(emit, enc.X11, enc.X12)
	guard(enc.LTU, enc.X12, enc.X18) // memSize < bufEnd

	// keyAddr = keyBase (32-bit unsigned)
	if p.keyBaseLoc >= 0 {
		emit.Load(10, emit.LocalOffset(p.keyBaseLoc), false)
	} else {
		emit.a.Addi(enc.X10, enc.Zero, 0)
	}
	if p.keyBase != 0 {
		emit.a.Constant32(enc.X19, p.keyBase)
		emit.a.Addw(enc.X10, enc.X10, enc.X19)
		emit.a.ZeroExtend32(enc.X10, enc.X10)
	}
	emit.a.Addi(enc.X19, enc.X10, 4)
	emit.a.Constant64(enc.X14, 1<<32)
	guard(enc.LTU, enc.X14, enc.X19)
	if p.keyMemOff != 0 {
		emit.a.Constant64(enc.X14, int64(p.keyMemOff))
		emit.a.Add(enc.X10, enc.X10, enc.X14)
		emit.a.Add(enc.X19, enc.X19, enc.X14)
	}
	guard(enc.LTU, enc.X12, enc.X19) // memSize < keyEnd

	// Non-aliasing: disjoint iff bufAddr >= keyEnd || keyAddr >= bufEnd.
	// Overlap iff bufAddr < keyEnd && keyAddr < bufEnd (X18 == bufEnd, X19 == keyEnd).
	noOv := emit.a.Len()
	emit.a.Branch(enc.GEU, enc.X9, enc.X19, 0)
	guard(enc.LTU, enc.X10, enc.X18)
	if err := emit.a.PatchBranch(noOv, emit.a.Len()); err != nil {
		emit.err = err
	}

	// Assemble 4-byte key byte-by-byte (alignment-safe!) and replicate into X13 (64-bit).
	emit.a.Add(enc.X10, enc.X11, enc.X10)
	emit.a.Lbu(enc.X13, enc.X10, 0)
	emit.a.Lbu(enc.X14, enc.X10, 1)
	emit.a.Slli(enc.X14, enc.X14, 8)
	emit.a.Or(enc.X13, enc.X13, enc.X14)
	emit.a.Lbu(enc.X14, enc.X10, 2)
	emit.a.Slli(enc.X14, enc.X14, 16)
	emit.a.Or(enc.X13, enc.X13, enc.X14)
	emit.a.Lbu(enc.X14, enc.X10, 3)
	emit.a.Slli(enc.X14, enc.X14, 24)
	emit.a.Or(enc.X13, enc.X13, enc.X14)
	emit.a.Slli(enc.X14, enc.X13, 32)
	emit.a.Or(enc.X13, enc.X13, enc.X14)

	// Run 32-byte/iter SWAR loop.
	emit.a.Add(enc.X9, enc.X11, enc.X9)
	emit.a.Addi(enc.X6, enc.X7, 0) // remBytes = done
	var breakSites []int
	loopPC := emit.a.Len()
	emit.a.Ld(enc.X14, enc.X9, 0)
	emit.a.Ld(enc.X15, enc.X9, 8)
	emit.a.Ld(enc.X16, enc.X9, 16)
	emit.a.Ld(enc.X17, enc.X9, 24)
	emit.a.Xor(enc.X14, enc.X14, enc.X13)
	emit.a.Xor(enc.X15, enc.X15, enc.X13)
	emit.a.Xor(enc.X16, enc.X16, enc.X13)
	emit.a.Xor(enc.X17, enc.X17, enc.X13)
	emit.a.Sd(enc.X14, enc.X9, 0)
	emit.a.Sd(enc.X15, enc.X9, 8)
	emit.a.Sd(enc.X16, enc.X9, 16)
	emit.a.Sd(enc.X17, enc.X9, 24)
	emit.a.Addi(enc.X9, enc.X9, 32)
	emit.a.Addi(enc.X6, enc.X6, -32)
	rvEmitPeriodicInterruptBreak(emit, enc.X6, &breakSites)
	emit.a.Branch(enc.NE, enc.X6, enc.Zero, int32(loopPC-emit.a.Len()))

	pubPC := emit.a.Len()
	for _, bs := range breakSites {
		if err := emit.a.PatchBranch(bs, pubPC); err != nil {
			emit.err = err
		}
	}
	// Advance idxLocal by actual completed bytes (done - remBytes).
	emit.a.Sub(enc.X7, enc.X7, enc.X6)
	emit.a.Addw(enc.X5, enc.X5, enc.X7)
	emit.a.ZeroExtend32(enc.X5, enc.X5)
	emit.Store(emit.LocalOffset(p.idxLocal), 5, false)

	donePC := emit.a.Len()
	for _, g := range guards {
		if err := emit.a.PatchBranch(g, donePC); err != nil {
			emit.err = err
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// 2. 64-byte unrolled Sd constant/invariant memory fill
// -----------------------------------------------------------------------------

type rvConstFillLatch uint8

const (
	rvCFLatchCountdown rvConstFillLatch = iota
	rvCFLatchCountUpToZero
	rvCFLatchNE
	rvCFLatchLTU
)

type rvConstFillPlan struct {
	ptrLocal   int
	invLocal   int
	baseBias   uint32
	memOff     uint32
	elemSize   uint32
	iterBytes  uint32
	valConst   bool
	valBits    uint64
	valLocal   int
	latchKind  rvConstFillLatch
	latchLocal int
	latchStep  uint32
	limitLocal int
	limitConst uint32
	cntLocal   int
	cntStep    uint32
}

type rvCFNode struct {
	op   byte
	a, b int16
	v    uint64
}

func inspectRVConstFillLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool) (p rvConstFillPlan, ok bool) {
	if nlocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [128]rvCFNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := nlocals
	for i := 0; i < n; i++ {
		nodes[i] = rvCFNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd rvCFNode) int {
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
			if err != nil || int(x) >= nlocals || localRefs[x] {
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
			if err != nil || !push(addNode(rvCFNode{op: op, v: uint64(uint32(v))})) {
				return p, false
			}
		case 0x42:
			v, err := scan.I64()
			if err != nil || !push(addNode(rvCFNode{op: op, v: uint64(v)})) {
				return p, false
			}
		case 0x43:
			v, err := scan.LEU32()
			if err != nil || !push(addNode(rvCFNode{op: op, v: uint64(v)})) {
				return p, false
			}
		case 0x44:
			v, err := scan.LEU64()
			if err != nil || !push(addNode(rvCFNode{op: op, v: v})) {
				return p, false
			}
		case 0x6a, 0x47, 0x49:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(rvCFNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x36, 0x37, 0x38, 0x39, 0x3a:
			if depth < 2 || nStores == len(stores) {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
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
			if err != nil || end != 0x0b || nStores == 0 {
				return p, false
			}
			type indRec struct {
				local int
				step  uint32
			}
			var inds [2]indRec
			nInd := 0
			for loc := 0; loc < nlocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if locals[loc] || nInd == len(inds) {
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
				valConst, valBits = true, vn0.v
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
				} else if vn.op != 0x20 || int(vn.a) != valLocal {
					return p, false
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
						if written&(1<<uint(loc)) == 0 && !locals[loc] {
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
				if rel := int32(biases[s] - anchor); rel < minRel {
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
			p.limitLocal, p.cntLocal = -1, -1
			if nInd == 2 {
				other := 1 - ptrIdx
				p.cntLocal = inds[other].local
				p.cntStep = inds[other].step
			}
			matchedLatch := false
			for i := 0; i < nInd; i++ {
				loc, step := inds[i].local, inds[i].step
				if condID == values[loc] {
					if int32(step) < 0 {
						mag := uint32(-int32(step))
						if mag&(mag-1) == 0 && mag <= 64 {
							p.latchKind, p.latchLocal, p.latchStep, matchedLatch = rvCFLatchCountdown, loc, mag, true
							break
						}
					} else if step&(step-1) == 0 && step <= 64 {
						p.latchKind, p.latchLocal, p.latchStep, matchedLatch = rvCFLatchCountUpToZero, loc, step, true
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
					} else if int(cond.a) == values[loc] {
						limID, okCond = int(cond.b), true
					}
					if okCond && int32(step) > 0 && step&(step-1) == 0 && step <= 64 {
						ln := nodes[limID]
						if ln.op == 0x41 {
							p.limitConst = uint32(ln.v)
						} else if ln.op == 0x20 && written&(1<<uint(ln.a)) == 0 && !locals[ln.a] {
							p.limitLocal = int(ln.a)
						} else {
							continue
						}
						if cond.op == 0x47 {
							p.latchKind = rvCFLatchNE
						} else {
							p.latchKind = rvCFLatchLTU
						}
						p.latchLocal, p.latchStep, matchedLatch = loc, step, true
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
			p.ptrLocal, p.invLocal, p.baseBias, p.memOff = ptrLocal, invLocal, baseBias, stores[0].memOff
			p.elemSize, p.iterBytes, p.valConst, p.valBits, p.valLocal = elemSize, iterBytes, valConst, valBits, valLocal
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func emitRVConstFillLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, emit *integerEmitter) bool {
	p, ok := inspectRVConstFillLoop(source, nlocals, locals, localRefs)
	if !ok {
		return false
	}
	// Reg map: X5=remIters, X6=doneIters, X7=bytesDone, X9=dstPtr, X10=val64, X11=memBase, X12=memSize, X13/X14/X15=tmp.
	var guards []int
	guard := func(cond enc.Cond, l, r enc.Reg) {
		guards = append(guards, emit.a.Len())
		emit.a.Branch(cond, l, r, 0)
	}

	emit.Load(13, emit.LocalOffset(p.latchLocal), false)
	stepShift := uint8(bits.TrailingZeros32(p.latchStep))
	switch p.latchKind {
	case rvCFLatchCountdown:
		if p.latchStep > 1 {
			emit.a.Andi(enc.X14, enc.X13, int32(p.latchStep-1))
			guard(enc.NE, enc.X14, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X13, stepShift)
	case rvCFLatchCountUpToZero:
		emit.a.Subw(enc.X5, enc.Zero, enc.X13)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		if p.latchStep > 1 {
			emit.a.Andi(enc.X14, enc.X5, int32(p.latchStep-1))
			guard(enc.NE, enc.X14, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X5, stepShift)
	case rvCFLatchNE:
		if p.limitLocal >= 0 {
			emit.Load(5, emit.LocalOffset(p.limitLocal), false)
		} else {
			emit.a.Constant32(enc.X5, p.limitConst)
		}
		emit.a.Subw(enc.X5, enc.X5, enc.X13)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		if p.latchStep > 1 {
			emit.a.Andi(enc.X14, enc.X5, int32(p.latchStep-1))
			guard(enc.NE, enc.X14, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X5, stepShift)
	case rvCFLatchLTU:
		if p.limitLocal >= 0 {
			emit.Load(14, emit.LocalOffset(p.limitLocal), false)
		} else {
			emit.a.Constant32(enc.X14, p.limitConst)
		}
		guard(enc.GEU, enc.X13, enc.X14)
		emit.a.Sub(enc.X5, enc.X14, enc.X13)
		emit.a.Srli(enc.X5, enc.X5, stepShift)
		emit.a.Slli(enc.X15, enc.X5, stepShift)
		emit.a.Add(enc.X15, enc.X15, enc.X13)
		emit.a.Constant64(enc.X14, 1<<32)
		guard(enc.GEU, enc.X15, enc.X14)
	}

	chunkIters := uint32(64) / p.iterBytes
	if chunkIters == 0 {
		chunkIters = 1
	}
	emit.a.Addi(enc.X14, enc.Zero, int32(chunkIters+1))
	guard(enc.LTU, enc.X5, enc.X14)

	emit.a.Addi(enc.X6, enc.X5, -1)
	if chunkIters > 1 {
		emit.a.Andi(enc.X6, enc.X6, -int32(chunkIters))
	}
	iterShift := uint8(bits.TrailingZeros32(p.iterBytes))
	emit.a.Slli(enc.X7, enc.X6, iterShift) // bytesDone (64-bit)

	emit.Load(9, emit.LocalOffset(p.ptrLocal), false)
	if p.invLocal >= 0 {
		emit.Load(13, emit.LocalOffset(p.invLocal), false)
		emit.a.Addw(enc.X9, enc.X9, enc.X13)
		emit.a.ZeroExtend32(enc.X9, enc.X9)
	}
	if p.baseBias != 0 {
		emit.a.Constant32(enc.X13, p.baseBias)
		emit.a.Addw(enc.X9, enc.X9, enc.X13)
		emit.a.ZeroExtend32(enc.X9, enc.X9)
	}
	emit.a.Add(enc.X13, enc.X9, enc.X7)
	emit.a.Constant64(enc.X14, 1<<32)
	guard(enc.LTU, enc.X14, enc.X13)
	if p.memOff != 0 {
		emit.a.Constant64(enc.X14, int64(p.memOff))
		emit.a.Add(enc.X9, enc.X9, enc.X14)
		emit.a.Add(enc.X13, enc.X13, enc.X14)
	}
	// Require 8-byte alignment for Sd.
	emit.a.Andi(enc.X14, enc.X9, 7)
	guard(enc.NE, enc.X14, enc.Zero)

	rvLoadMem0BaseAndSize(emit, enc.X11, enc.X12)
	guard(enc.LTU, enc.X12, enc.X13)

	// Replicate fill value into 64-bit X10.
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
		emit.a.Constant64(enc.X10, int64(rep64))
	} else {
		emit.Load(10, emit.LocalOffset(p.valLocal), locals[p.valLocal])
		switch p.elemSize {
		case 1:
			emit.a.Andi(enc.X10, enc.X10, 0xff)
			emit.a.Constant64(enc.X13, 0x0101010101010101)
			emit.a.Mul(enc.X10, enc.X10, enc.X13)
		case 4:
			emit.a.ZeroExtend32(enc.X10, enc.X10)
			emit.a.Slli(enc.X13, enc.X10, 32)
			emit.a.Or(enc.X10, enc.X10, enc.X13)
		}
	}

	// Execute 64-byte unrolled Sd loop.
	emit.a.Add(enc.X9, enc.X11, enc.X9)
	emit.a.Addi(enc.X5, enc.X7, 0) // remBytes = bytesDone
	var breakSites []int
	loopPC := emit.a.Len()
	for off := int32(0); off < 64; off += 8 {
		emit.a.Sd(enc.X10, enc.X9, off)
	}
	emit.a.Addi(enc.X9, enc.X9, 64)
	emit.a.Addi(enc.X5, enc.X5, -64)
	rvEmitPeriodicInterruptBreak(emit, enc.X5, &breakSites)
	emit.a.Branch(enc.NE, enc.X5, enc.Zero, int32(loopPC-emit.a.Len()))

	pubPC := emit.a.Len()
	for _, bs := range breakSites {
		if err := emit.a.PatchBranch(bs, pubPC); err != nil {
			emit.err = err
		}
	}
	// Completed bytes = bytesDone - remBytes; completed iters = completedBytes >> iterShift.
	emit.a.Sub(enc.X7, enc.X7, enc.X5)
	emit.a.Srli(enc.X6, enc.X7, iterShift)

	emit.Load(13, emit.LocalOffset(p.ptrLocal), false)
	emit.a.Addw(enc.X13, enc.X13, enc.X7)
	emit.a.ZeroExtend32(enc.X13, enc.X13)
	emit.Store(emit.LocalOffset(p.ptrLocal), 13, false)

	if p.cntLocal >= 0 {
		emit.Load(13, emit.LocalOffset(p.cntLocal), false)
		if int32(p.cntStep) < 0 {
			mag := uint32(-int32(p.cntStep))
			emit.a.Slli(enc.X14, enc.X6, uint8(bits.TrailingZeros32(mag)))
			emit.a.Subw(enc.X13, enc.X13, enc.X14)
		} else {
			emit.a.Slli(enc.X14, enc.X6, uint8(bits.TrailingZeros32(p.cntStep)))
			emit.a.Addw(enc.X13, enc.X13, enc.X14)
		}
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.cntLocal), 13, false)
	}

	donePC := emit.a.Len()
	for _, g := range guards {
		if err := emit.a.PatchBranch(g, donePC); err != nil {
			emit.err = err
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// 3. 4x unrolled register-resident Fld + FmulD + exact-order FaddD/FsubD
// -----------------------------------------------------------------------------

type rvFloatDotStream struct {
	ptrLocal int
	invLocal int
	baseBias uint32
	memOff   uint32
}

type rvFloatDotPlan struct {
	accLocal   int
	subAcc     bool
	selfSquare bool
	streamA    rvFloatDotStream
	streamB    rvFloatDotStream
	unroll     uint32
	cntLocal   int
	cntStep    uint32
	latchLocal int
	latchStep  uint32
	limitLocal int
	limitConst uint32
	extraPtr   int
}

type rvFDNode struct {
	op     byte
	a, b   int16
	v      uint32
	memOff uint32
}

func inspectRVFloatDotLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool) (p rvFloatDotPlan, ok bool) {
	if nlocals > 32 {
		return p, false
	}
	scan := *source
	start := scan.Offset()
	var nodes [192]rvFDNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := nlocals
	for i := 0; i < n; i++ {
		nodes[i] = rvFDNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd rvFDNode) int {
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
			if err != nil || int(x) >= nlocals || localRefs[x] {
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
			if err != nil || !push(addNode(rvFDNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x47, 0xa0, 0xa1, 0xa2:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(rvFDNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x2b:
			if depth == 0 {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return p, false
			}
			x := addNode(rvFDNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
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
			for loc := 0; loc < nlocals; loc++ {
				if written&(1<<loc) == 0 || !entryRead[loc] {
					continue
				}
				if locals[loc] {
					if accLocal >= 0 {
						return p, false
					}
					accLocal = loc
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
				if a != loc || nodes[b].op != 0x41 || nodes[b].v == 0 {
					return p, false
				}
				inds[nInd] = indRec{local: loc, step: nodes[b].v}
				nInd++
			}
			if accLocal < 0 || nInd == 0 {
				return p, false
			}
			var prodA, prodB [4]int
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
				if nodes[term.a].op != 0x2b || nodes[term.b].op != 0x2b {
					return p, false
				}
				prodA[nProd], prodB[nProd] = int(term.a), int(term.b)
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
						if written&(1<<uint(loc)) == 0 && !locals[loc] {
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
			checkStream := func(loadIDs []int) (rvFloatDotStream, bool) {
				var st rvFloatDotStream
				for k, lid := range loadIDs {
					ld := nodes[lid]
					pl, il, b, valid := flatten(int(ld.a))
					if !valid {
						return st, false
					}
					if k == 0 {
						st = rvFloatDotStream{ptrLocal: pl, invLocal: il, baseBias: b, memOff: ld.memOff}
					} else if pl != st.ptrLocal || il != st.invLocal || b != st.baseBias+uint32(k)*8 || ld.memOff != st.memOff {
						return st, false
					}
				}
				return st, true
			}
			var usedLoad [len(nodes)]bool
			for k := 0; k < nProd; k++ {
				usedLoad[prodA[k]] = true
				usedLoad[prodB[k]] = true
			}
			for i := nlocals; i < n; i++ {
				if nodes[i].op == 0x2b && !usedLoad[i] {
					return p, false
				}
			}
			stA, okA := checkStream(prodA[:nProd])
			stB, okB := checkStream(prodB[:nProd])
			if !okA || !okB {
				return p, false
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
			latchLoc, latchStep := inds[latchIdx].local, inds[latchIdx].step
			if latchStep != unroll && latchStep != ptrStep {
				return p, false
			}
			ln := nodes[limID]
			p.limitLocal = -1
			if ln.op == 0x41 {
				p.limitConst = ln.v
			} else if ln.op == 0x20 && written&(1<<uint(ln.a)) == 0 && !locals[ln.a] {
				p.limitLocal = int(ln.a)
			} else {
				return p, false
			}
			p.cntLocal, p.extraPtr = -1, -1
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
				p.cntLocal, p.cntStep = loc, inds[i].step
			}
			p.accLocal, p.subAcc, p.streamA, p.streamB = accLocal, accOp == 0xa1, stA, stB
			p.selfSquare, p.unroll, p.latchLocal, p.latchStep = stA == stB, unroll, latchLoc, latchStep
			return p, true
		default:
			return p, false
		}
	}
	return p, false
}

func emitRVFloatDotLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, emit *integerEmitter) bool {
	p, ok := inspectRVFloatDotLoop(source, nlocals, locals, localRefs)
	if !ok {
		return false
	}
	// Reg map: X5=remElem, X6=doneElem, X7=pa, X9=pb, X11=memBase, X12=memSize, X13/X14=tmp; F0=acc, F1..F4=a, F5..F8=b.
	var guards []int
	guard := func(cond enc.Cond, l, r enc.Reg) {
		guards = append(guards, emit.a.Len())
		emit.a.Branch(cond, l, r, 0)
	}

	emit.Load(13, emit.LocalOffset(p.latchLocal), false)
	if p.limitLocal >= 0 {
		emit.Load(5, emit.LocalOffset(p.limitLocal), false)
	} else {
		emit.a.Constant32(enc.X5, p.limitConst)
	}
	emit.a.Subw(enc.X5, enc.X5, enc.X13)
	emit.a.ZeroExtend32(enc.X5, enc.X5)
	if p.latchStep > 1 {
		emit.a.Andi(enc.X14, enc.X5, int32(p.latchStep-1))
		guard(enc.NE, enc.X14, enc.Zero)
	}
	if p.latchStep == p.unroll*8 {
		emit.a.Srli(enc.X5, enc.X5, 3)
	}
	emit.a.Addi(enc.X14, enc.Zero, int32(4+p.unroll))
	guard(enc.LTU, enc.X5, enc.X14)

	emit.a.Addi(enc.X6, enc.X5, -int32(p.unroll))
	emit.a.Andi(enc.X6, enc.X6, -4)

	rvLoadMem0BaseAndSize(emit, enc.X11, enc.X12)
	prepStream := func(st rvFloatDotStream, dst enc.Reg) {
		emit.Load(uint8(dst), emit.LocalOffset(st.ptrLocal), false)
		if st.invLocal >= 0 {
			emit.Load(13, emit.LocalOffset(st.invLocal), false)
			emit.a.Addw(dst, dst, enc.X13)
			emit.a.ZeroExtend32(dst, dst)
		}
		if st.baseBias != 0 {
			emit.a.Constant32(enc.X13, st.baseBias)
			emit.a.Addw(dst, dst, enc.X13)
			emit.a.ZeroExtend32(dst, dst)
		}
		emit.a.Slli(enc.X13, enc.X6, 3)
		emit.a.Add(enc.X13, dst, enc.X13)
		emit.a.Constant64(enc.X14, 1<<32)
		guard(enc.LTU, enc.X14, enc.X13)
		if st.memOff != 0 {
			emit.a.Constant64(enc.X14, int64(st.memOff))
			emit.a.Add(dst, dst, enc.X14)
			emit.a.Add(enc.X13, enc.X13, enc.X14)
		}
		// Require 8-byte alignment for Fld.
		emit.a.Andi(enc.X14, dst, 7)
		guard(enc.NE, enc.X14, enc.Zero)
		guard(enc.LTU, enc.X12, enc.X13)
		emit.a.Add(dst, enc.X11, dst)
	}
	prepStream(p.streamA, enc.X7)
	if !p.selfSquare {
		prepStream(p.streamB, enc.X9)
	}

	// Load accumulator into F0.
	emit.Load(13, emit.LocalOffset(p.accLocal), true)
	emit.a.FmvDX(enc.F0, enc.X13)

	emit.a.Addi(enc.X5, enc.X6, 0) // remElem = doneElem
	var breakSites []int
	loopPC := emit.a.Len()
	emit.a.Fld(enc.F1, enc.X7, 0)
	emit.a.Fld(enc.F2, enc.X7, 8)
	emit.a.Fld(enc.F3, enc.X7, 16)
	emit.a.Fld(enc.F4, enc.X7, 24)
	if !p.selfSquare {
		emit.a.Fld(enc.F5, enc.X9, 0)
		emit.a.Fld(enc.F6, enc.X9, 8)
		emit.a.Fld(enc.F7, enc.X9, 16)
		emit.a.Fld(enc.F8, enc.X9, 24)
		emit.a.FmulD(enc.F1, enc.F1, enc.F5, enc.RNE)
		emit.a.FmulD(enc.F2, enc.F2, enc.F6, enc.RNE)
		emit.a.FmulD(enc.F3, enc.F3, enc.F7, enc.RNE)
		emit.a.FmulD(enc.F4, enc.F4, enc.F8, enc.RNE)
	} else {
		emit.a.FmulD(enc.F1, enc.F1, enc.F1, enc.RNE)
		emit.a.FmulD(enc.F2, enc.F2, enc.F2, enc.RNE)
		emit.a.FmulD(enc.F3, enc.F3, enc.F3, enc.RNE)
		emit.a.FmulD(enc.F4, enc.F4, enc.F4, enc.RNE)
	}
	if p.subAcc {
		emit.a.FsubD(enc.F0, enc.F0, enc.F1, enc.RNE)
		emit.a.FsubD(enc.F0, enc.F0, enc.F2, enc.RNE)
		emit.a.FsubD(enc.F0, enc.F0, enc.F3, enc.RNE)
		emit.a.FsubD(enc.F0, enc.F0, enc.F4, enc.RNE)
	} else {
		emit.a.FaddD(enc.F0, enc.F0, enc.F1, enc.RNE)
		emit.a.FaddD(enc.F0, enc.F0, enc.F2, enc.RNE)
		emit.a.FaddD(enc.F0, enc.F0, enc.F3, enc.RNE)
		emit.a.FaddD(enc.F0, enc.F0, enc.F4, enc.RNE)
	}
	emit.a.Addi(enc.X7, enc.X7, 32)
	if !p.selfSquare {
		emit.a.Addi(enc.X9, enc.X9, 32)
	}
	emit.a.Addi(enc.X5, enc.X5, -4)
	rvEmitPeriodicInterruptBreak(emit, enc.X5, &breakSites)
	emit.a.Branch(enc.NE, enc.X5, enc.Zero, int32(loopPC-emit.a.Len()))

	pubPC := emit.a.Len()
	for _, bs := range breakSites {
		if err := emit.a.PatchBranch(bs, pubPC); err != nil {
			emit.err = err
		}
	}
	emit.a.Sub(enc.X6, enc.X6, enc.X5) // actual doneElem
	emit.a.FmvXD(enc.X13, enc.F0)
	emit.Store(emit.LocalOffset(p.accLocal), 13, true)

	emit.a.Slli(enc.X14, enc.X6, 3)
	emit.Load(13, emit.LocalOffset(p.streamA.ptrLocal), false)
	emit.a.Addw(enc.X13, enc.X13, enc.X14)
	emit.a.ZeroExtend32(enc.X13, enc.X13)
	emit.Store(emit.LocalOffset(p.streamA.ptrLocal), 13, false)
	if p.extraPtr >= 0 {
		emit.Load(13, emit.LocalOffset(p.extraPtr), false)
		emit.a.Addw(enc.X13, enc.X13, enc.X14)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.extraPtr), 13, false)
	}
	if p.cntLocal >= 0 {
		emit.Load(13, emit.LocalOffset(p.cntLocal), false)
		emit.a.Addw(enc.X13, enc.X13, enc.X6)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.cntLocal), 13, false)
	}

	donePC := emit.a.Len()
	for _, g := range guards {
		if err := emit.a.PatchBranch(g, donePC); err != nil {
			emit.err = err
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// 4. 4x unrolled register-resident forward min-plus & backward max-plus
// -----------------------------------------------------------------------------

type rvMinPlusPlan struct {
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

type rvMPNode struct {
	op   byte
	a, b int16
	v    uint32
}

func inspectRVMinPlusBranchLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool) (p rvMinPlusPlan, ok bool) {
	if nlocals > 32 {
		return p, false
	}
	for i := 0; i < nlocals; i++ {
		if locals[i] || localRefs[i] {
			return p, false
		}
	}
	scan := *source
	start := scan.Offset()
	var nodes [96]rvMPNode
	var values [32]int
	var entryRead [32]bool
	var written uint32
	n := nlocals
	for i := 0; i < n; i++ {
		nodes[i] = rvMPNode{op: 0x20, a: int16(i)}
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
	addNode := func(nd rvMPNode) int {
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
	inBlock, sawBrIf, sawStore := false, false, false
	var curUpd blkUpdate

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
			inBlock, sawBrIf, sawStore, curUpd = true, false, false, blkUpdate{}
		case 0x0b:
			if !inBlock || !sawBrIf || !sawStore || depth != 0 {
				return p, false
			}
			updates[nUpd] = curUpd
			nUpd++
			inBlock = false
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= nlocals {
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
				if depth == 0 || (inBlock && entryRead[x]) {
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
			if err != nil || !push(addNode(rvMPNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x47, 0x4d, 0x4e:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(addNode(rvMPNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return p, false
			}
		case 0x28:
			if depth == 0 || !inBlock || sawBrIf {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
			if err != nil || mem != 0 || off != 0 {
				return p, false
			}
			x := addNode(rvMPNode{op: op, a: int16(stack[depth-1])})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x36:
			if depth < 2 || !inBlock || !sawBrIf || sawStore {
				return p, false
			}
			mem, off, err := rvReadMemArg(&scan)
			if err != nil || mem != 0 || off != 0 {
				return p, false
			}
			depth -= 2
			curUpd.stAddr, curUpd.stVal, sawStore = stack[depth], stack[depth+1], true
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
				curUpd.cmpOp, curUpd.cand, curUpd.dstLd, sawBrIf = cn.op, int(cn.a), int(cn.b), true
				continue
			}
			if nUpd != 2 {
				return p, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b || updates[0].cmpOp != updates[1].cmpOp {
				return p, false
			}
			backward := updates[0].cmpOp == 0x4d
			type indRec struct {
				local int
				step  int32
			}
			var inds [3]indRec
			nInd := 0
			for loc := 0; loc < nlocals; loc++ {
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
			isInv := func(loc int) bool { return written&(1<<uint(loc)) == 0 }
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
				pivotLoc, pivotIsLoad := -1, false
				var usedLoad [len(nodes)]bool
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
				for i := nlocals; i < n; i++ {
					if nodes[i].op == 0x28 && !usedLoad[i] {
						return p, false
					}
				}
				return rvMinPlusPlan{false, dstPtr, srcPtr, -1, dstBias, srcBias, pivotLoc, pivotIsLoad, cntLoc, int(nodes[limID].a)}, true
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
			valLoc, srcInv := -1, -1
			var usedLoadBack [len(nodes)]bool
			var dstBias, srcBias uint32
			for k := 0; k < 2; k++ {
				u := updates[k]
				if u.stVal != u.cand || nodes[u.dstLd].op != 0x28 {
					return p, false
				}
				usedLoadBack[u.dstLd] = true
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
				usedLoadBack[sNode] = true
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
			for i := nlocals; i < n; i++ {
				if nodes[i].op == 0x28 && !usedLoadBack[i] {
					return p, false
				}
			}
			return rvMinPlusPlan{true, idxLoc, idxLoc, srcInv, dstBias, srcBias, valLoc, false, -1, int(nodes[limID].a)}, true
		default:
			return p, false
		}
	}
	return p, false
}

func emitRVMinPlusBranchLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, emit *integerEmitter) bool {
	p, ok := inspectRVMinPlusBranchLoop(source, nlocals, locals, localRefs)
	if !ok {
		return false
	}
	// Reg map: X5=remElem, X6=doneElem, X7=pd, X9=ps, X10=pivot, X11=memBase, X12=memSize, X13..X17=tmp.
	var guards []int
	guard := func(cond enc.Cond, l, r enc.Reg) {
		guards = append(guards, emit.a.Len())
		emit.a.Branch(cond, l, r, 0)
	}
	rvLoadMem0BaseAndSize(emit, enc.X11, enc.X12)

	if !p.backward {
		emit.Load(13, emit.LocalOffset(p.cntLocal), false)
		emit.Load(5, emit.LocalOffset(p.limitLocal), false)
		emit.a.Subw(enc.X5, enc.X5, enc.X13)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		emit.a.Andi(enc.X14, enc.X5, 1)
		guard(enc.NE, enc.X14, enc.Zero)
		emit.a.Addi(enc.X14, enc.Zero, 6)
		guard(enc.LTU, enc.X5, enc.X14)

		emit.a.Addi(enc.X6, enc.X5, -2)
		emit.a.Andi(enc.X6, enc.X6, -4)

		if p.pivotIsLoad {
			emit.Load(13, emit.LocalOffset(p.pivotLocal), false)
			emit.a.Andi(enc.X14, enc.X13, 3)
			guard(enc.NE, enc.X14, enc.Zero)
			emit.a.Addi(enc.X14, enc.X13, 4)
			guard(enc.LTU, enc.X12, enc.X14)
		}

		emit.Load(7, emit.LocalOffset(p.dstPtr), false)
		if p.dstBias != 0 {
			emit.a.Constant32(enc.X13, p.dstBias)
			emit.a.Addw(enc.X7, enc.X7, enc.X13)
			emit.a.ZeroExtend32(enc.X7, enc.X7)
		}
		emit.Load(9, emit.LocalOffset(p.srcPtr), false)
		if p.srcBias != 0 {
			emit.a.Constant32(enc.X13, p.srcBias)
			emit.a.Addw(enc.X9, enc.X9, enc.X13)
			emit.a.ZeroExtend32(enc.X9, enc.X9)
		}
		// Require 4-byte alignment for Lw/Sw.
		emit.a.Or(enc.X13, enc.X7, enc.X9)
		emit.a.Andi(enc.X13, enc.X13, 3)
		guard(enc.NE, enc.X13, enc.Zero)

		// Wrap & bounds check for pd, ps.
		emit.a.Slli(enc.X15, enc.X6, 2) // doneBytes
		emit.a.Constant64(enc.X16, 1<<32)
		emit.a.Add(enc.X13, enc.X7, enc.X15)
		guard(enc.LTU, enc.X16, enc.X13)
		guard(enc.LTU, enc.X12, enc.X13)
		emit.a.Add(enc.X14, enc.X9, enc.X15)
		guard(enc.LTU, enc.X16, enc.X14)
		guard(enc.LTU, enc.X12, enc.X14)

		// Non-overlap between [pd, pd+doneBytes) and [ps, ps+doneBytes).
		okDisj := emit.a.Len()
		emit.a.Branch(enc.GEU, enc.X9, enc.X13, 0)
		guard(enc.LTU, enc.X7, enc.X14)
		if err := emit.a.PatchBranch(okDisj, emit.a.Len()); err != nil {
			emit.err = err
		}

		// Non-overlap between [pd, pd+doneBytes) and [pivotAddr, pivotAddr+4).
		if p.pivotIsLoad {
			emit.Load(14, emit.LocalOffset(p.pivotLocal), false)
			okPivot := emit.a.Len()
			emit.a.Branch(enc.GEU, enc.X14, enc.X13, 0)
			emit.a.Addi(enc.X15, enc.X14, 4)
			guard(enc.LTU, enc.X7, enc.X15)
			if err := emit.a.PatchBranch(okPivot, emit.a.Len()); err != nil {
				emit.err = err
			}
		}

		// Load pivot value into X10.
		if p.pivotIsLoad {
			emit.Load(13, emit.LocalOffset(p.pivotLocal), false)
			emit.a.Add(enc.X13, enc.X11, enc.X13)
			emit.a.Lw(enc.X10, enc.X13, 0)
		} else {
			emit.Load(10, emit.LocalOffset(p.pivotLocal), false)
		}

		emit.a.Add(enc.X7, enc.X11, enc.X7)
		emit.a.Add(enc.X9, enc.X11, enc.X9)
		emit.a.Addi(enc.X5, enc.X6, 0)
		var breakSites []int
		loopPC := emit.a.Len()
		for off := int32(0); off < 16; off += 4 {
			emit.a.Lw(enc.X13, enc.X9, off)
			emit.a.Lw(enc.X14, enc.X7, off)
			emit.a.Addw(enc.X13, enc.X13, enc.X10) // signed 32-bit sign-extended!
			skip := emit.a.Len()
			emit.a.Branch(enc.GE, enc.X13, enc.X14, 0) // cand >=s dst -> skip store
			emit.a.Sw(enc.X13, enc.X7, off)
			if err := emit.a.PatchBranch(skip, emit.a.Len()); err != nil {
				emit.err = err
			}
		}
		emit.a.Addi(enc.X9, enc.X9, 16)
		emit.a.Addi(enc.X7, enc.X7, 16)
		emit.a.Addi(enc.X5, enc.X5, -4)
		rvEmitPeriodicInterruptBreak(emit, enc.X5, &breakSites)
		emit.a.Branch(enc.NE, enc.X5, enc.Zero, int32(loopPC-emit.a.Len()))

		pubPC := emit.a.Len()
		for _, bs := range breakSites {
			if err := emit.a.PatchBranch(bs, pubPC); err != nil {
				emit.err = err
			}
		}
		emit.a.Sub(enc.X6, enc.X6, enc.X5)
		emit.a.Slli(enc.X14, enc.X6, 2)
		emit.Load(13, emit.LocalOffset(p.dstPtr), false)
		emit.a.Addw(enc.X13, enc.X13, enc.X14)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.dstPtr), 13, false)
		emit.Load(13, emit.LocalOffset(p.srcPtr), false)
		emit.a.Addw(enc.X13, enc.X13, enc.X14)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.srcPtr), 13, false)
		emit.Load(13, emit.LocalOffset(p.cntLocal), false)
		emit.a.Addw(enc.X13, enc.X13, enc.X6)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.cntLocal), 13, false)
	} else {
		// Backward unsigned max-plus (0/1 Knapsack DP).
		emit.Load(13, emit.LocalOffset(p.dstPtr), false)
		emit.Load(5, emit.LocalOffset(p.limitLocal), false)
		emit.a.Addw(enc.X5, enc.X5, enc.X13)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		emit.a.Andi(enc.X14, enc.X5, 7)
		guard(enc.NE, enc.X14, enc.Zero)
		emit.a.Srli(enc.X5, enc.X5, 2) // remElem
		emit.a.Addi(enc.X14, enc.Zero, 6)
		guard(enc.LTU, enc.X5, enc.X14)

		emit.a.Addi(enc.X6, enc.X5, -2)
		emit.a.Andi(enc.X6, enc.X6, -4)

		emit.Load(7, emit.LocalOffset(p.dstPtr), false)
		if p.dstBias != 0 {
			emit.a.Constant32(enc.X13, p.dstBias)
			emit.a.Addw(enc.X7, enc.X7, enc.X13)
			emit.a.ZeroExtend32(enc.X7, enc.X7)
		}
		emit.Load(9, emit.LocalOffset(p.srcPtr), false)
		if p.srcInv >= 0 {
			emit.Load(13, emit.LocalOffset(p.srcInv), false)
			emit.a.Addw(enc.X9, enc.X9, enc.X13)
			emit.a.ZeroExtend32(enc.X9, enc.X9)
		}
		if p.srcBias != 0 {
			emit.a.Constant32(enc.X13, p.srcBias)
			emit.a.Addw(enc.X9, enc.X9, enc.X13)
			emit.a.ZeroExtend32(enc.X9, enc.X9)
		}
		// 4-byte alignment check.
		emit.a.Or(enc.X13, enc.X7, enc.X9)
		emit.a.Andi(enc.X13, enc.X13, 3)
		guard(enc.NE, enc.X13, enc.Zero)

		// Underflow & upper-bounds check: stream covers [high - (doneElem-1)*4, high+4).
		emit.a.Addi(enc.X13, enc.X6, -1)
		emit.a.Slli(enc.X13, enc.X13, 2)
		guard(enc.LTU, enc.X7, enc.X13)
		guard(enc.LTU, enc.X9, enc.X13)
		emit.a.Addi(enc.X14, enc.X7, 4)
		guard(enc.LTU, enc.X12, enc.X14)
		emit.a.Addi(enc.X14, enc.X9, 4)
		guard(enc.LTU, enc.X12, enc.X14)

		// Notice: scalar backward 1-by-1 order (off = 0, -4, -8, -12) is EXACT even for
		// arbitrary weight >= 1 word! We don't even need a non-overlap guard on RV64!
		emit.Load(10, emit.LocalOffset(p.pivotLocal), false)
		emit.a.Add(enc.X7, enc.X11, enc.X7)
		emit.a.Add(enc.X9, enc.X11, enc.X9)
		emit.a.Addi(enc.X5, enc.X6, 0)
		var breakSites []int
		loopPC := emit.a.Len()
		for off := int32(0); off > -16; off -= 4 {
			emit.a.Lwu(enc.X13, enc.X9, off)
			emit.a.Lwu(enc.X14, enc.X7, off)
			emit.a.Addw(enc.X13, enc.X13, enc.X10)
			emit.a.ZeroExtend32(enc.X13, enc.X13)
			skip := emit.a.Len()
			emit.a.Branch(enc.GEU, enc.X14, enc.X13, 0) // dst >=u cand (cand <=u dst) -> skip store
			emit.a.Sw(enc.X13, enc.X7, off)
			if err := emit.a.PatchBranch(skip, emit.a.Len()); err != nil {
				emit.err = err
			}
		}
		emit.a.Addi(enc.X9, enc.X9, -16)
		emit.a.Addi(enc.X7, enc.X7, -16)
		emit.a.Addi(enc.X5, enc.X5, -4)
		rvEmitPeriodicInterruptBreak(emit, enc.X5, &breakSites)
		emit.a.Branch(enc.NE, enc.X5, enc.Zero, int32(loopPC-emit.a.Len()))

		pubPC := emit.a.Len()
		for _, bs := range breakSites {
			if err := emit.a.PatchBranch(bs, pubPC); err != nil {
				emit.err = err
			}
		}
		emit.a.Sub(enc.X6, enc.X6, enc.X5)
		emit.a.Slli(enc.X14, enc.X6, 2)
		emit.Load(13, emit.LocalOffset(p.dstPtr), false)
		emit.a.Subw(enc.X13, enc.X13, enc.X14)
		emit.a.ZeroExtend32(enc.X13, enc.X13)
		emit.Store(emit.LocalOffset(p.dstPtr), 13, false)
	}

	donePC := emit.a.Len()
	for _, g := range guards {
		if err := emit.a.PatchBranch(g, donePC); err != nil {
			emit.err = err
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// 5. Register-resident RV64G pure-compute & read-only i32.load loop fast path
//    (eliminates all stack homes, byte-by-byte loads, and per-iter bounds checks)
// -----------------------------------------------------------------------------

const (
	rvPLMaxLocals     = 32
	rvPLMaxNodes      = 384
	rvPLMaxBody       = 768
	rvPLMaxInds       = 4
	rvPLMaxAccs       = 4
	rvPLMaxAccTerms   = 6
	rvPLMaxLoadGroups = 4
)

type rvPLLatch uint8

const (
	rvPLLatchCountdown rvPLLatch = iota
	rvPLLatchNEUp
	rvPLLatchNEDown
	rvPLLatchLTU
)

type rvPLAccKind uint8

const (
	rvPLAccAdd rvPLAccKind = iota
	rvPLAccXor
	rvPLAccFNV
)

type rvPLNode struct {
	op      byte
	a, b, c int16
	v       uint32
	memOff  uint32
	loadGrp int8
}

type rvPLPlan struct {
	locals     int
	n          int
	nodes      [rvPLMaxNodes]rvPLNode
	values     [rvPLMaxLocals]int
	entryRead  [rvPLMaxLocals]bool
	written    uint32
	isIndLocal [rvPLMaxLocals]bool
	isAccLocal [rvPLMaxLocals]bool
	nInd       int
	inds       [rvPLMaxInds]struct {
		local int
		step  uint32
	}
	counterInd int
	latch      rvPLLatch
	limitNode  int
	stepMag    uint32
	nAcc       int
	accs       [rvPLMaxAccs]struct {
		local   int
		kind    rvPLAccKind
		nTerms  int
		terms   [rvPLMaxAccTerms]int
		mulNode int
	}
	hasLoads    bool
	nLoadGroups int
	loadGroups  [rvPLMaxLoadGroups]struct {
		indIdx   int
		invLocal int
		memOff   uint32
		step     uint32
		baseBias uint32
		span     uint32
	}
}

func inspectRVPureLaneLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, hasMem0 bool) (*rvPLPlan, bool) {
	if nlocals == 0 || nlocals > rvPLMaxLocals {
		return nil, false
	}
	p := &rvPLPlan{locals: nlocals, n: nlocals, counterInd: -1, limitNode: -1}
	for i := 0; i < nlocals; i++ {
		p.nodes[i] = rvPLNode{op: 0x20, a: int16(i), loadGrp: -1}
		p.values[i] = i
	}
	scan := *source
	start := scan.Offset()
	var stack [32]int
	depth := 0
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	addNode := func(nd rvPLNode) int {
		if p.n == len(p.nodes) {
			return -1
		}
		nd.loadGrp = -1
		p.nodes[p.n] = nd
		p.n++
		return p.n - 1
	}

	var condID int
	matchedEnd := false
	for scan.Offset()-start < rvPLMaxBody {
		op, err := scan.Byte()
		if err != nil {
			return nil, false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= nlocals || locals[x] || localRefs[x] {
				return nil, false
			}
			if op == 0x20 {
				if p.values[x] == int(x) {
					p.entryRead[x] = true
				}
				if !push(p.values[x]) {
					return nil, false
				}
			} else {
				if depth == 0 {
					return nil, false
				}
				p.values[x] = stack[depth-1]
				p.written |= 1 << x
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			v, err := scan.I32()
			if err != nil || !push(addNode(rvPLNode{op: op, v: uint32(v)})) {
				return nil, false
			}
		case 0x45:
			if depth < 1 {
				return nil, false
			}
			x := addNode(rvPLNode{op: op, a: int16(stack[depth-1])})
			if x < 0 {
				return nil, false
			}
			stack[depth-1] = x
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			if depth < 2 {
				return nil, false
			}
			depth -= 2
			if !push(addNode(rvPLNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return nil, false
			}
		case 0x1b:
			if depth < 3 {
				return nil, false
			}
			depth -= 3
			if !push(addNode(rvPLNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1]), c: int16(stack[depth+2])})) {
				return nil, false
			}
		case 0x28:
			if !hasMem0 || depth == 0 {
				return nil, false
			}
			mem, off, err := rvReadMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return nil, false
			}
			x := addNode(rvPLNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return nil, false
			}
			stack[depth-1] = x
			p.hasLoads = true
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return nil, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return nil, false
			}
			condID = stack[0]
			matchedEnd = true
		default:
			return nil, false
		}
		if matchedEnd {
			break
		}
	}
	if !matchedEnd {
		return nil, false
	}

	// 1. Identify affine inductions.
	for loc := 0; loc < p.locals; loc++ {
		if p.written&(1<<uint(loc)) == 0 || !p.entryRead[loc] {
			continue
		}
		v := p.nodes[p.values[loc]]
		if v.op != 0x6a {
			continue
		}
		a, b := int(v.a), int(v.b)
		if p.nodes[a].op == 0x41 {
			a, b = b, a
		}
		if a == loc && p.nodes[b].op == 0x41 && p.nodes[b].v != 0 {
			if p.nInd == len(p.inds) {
				return nil, false
			}
			p.inds[p.nInd].local, p.inds[p.nInd].step = loc, p.nodes[b].v
			p.isIndLocal[loc] = true
			p.nInd++
		}
	}
	if p.nInd == 0 {
		return nil, false
	}

	// 2. Match latch.
	cond := p.nodes[condID]
	for i := 0; i < p.nInd; i++ {
		loc, step := p.inds[i].local, p.inds[i].step
		if condID == p.values[loc] && int32(step) < 0 {
			mag := uint32(-int32(step))
			if mag&(mag-1) == 0 && mag <= 16 {
				p.counterInd, p.latch, p.stepMag = i, rvPLLatchCountdown, mag
				break
			}
		} else if cond.op == 0x47 || cond.op == 0x49 {
			var lim int
			okC := false
			if cond.op == 0x47 {
				if int(cond.a) == p.values[loc] {
					lim, okC = int(cond.b), true
				} else if int(cond.b) == p.values[loc] {
					lim, okC = int(cond.a), true
				}
			} else if int(cond.a) == p.values[loc] {
				lim, okC = int(cond.b), true
			}
			if !okC {
				continue
			}
			ln := p.nodes[lim]
			if ln.op != 0x41 && !(ln.op == 0x20 && p.written&(1<<uint(ln.a)) == 0) {
				continue
			}
			if int32(step) > 0 && step&(step-1) == 0 && step <= 16 {
				p.counterInd, p.limitNode, p.stepMag = i, lim, step
				if cond.op == 0x47 {
					p.latch = rvPLLatchNEUp
				} else {
					p.latch = rvPLLatchLTU
				}
				break
			} else if cond.op == 0x47 && int32(step) < 0 {
				mag := uint32(-int32(step))
				if mag&(mag-1) == 0 && mag <= 16 {
					p.counterInd, p.limitNode, p.stepMag, p.latch = i, lim, mag, rvPLLatchNEDown
					break
				}
			}
		}
	}
	if p.counterInd < 0 {
		return nil, false
	}

	// 3. Group read-only i32.load addresses.
	if p.hasLoads {
		affineAddr := func(x int) (indIdx, invLocal int, bias uint32, ok bool) {
			indIdx, invLocal = -1, -1
			var walk func(int, int) bool
			walk = func(id, d int) bool {
				if d > 16 {
					return false
				}
				nd := p.nodes[id]
				switch nd.op {
				case 0x41:
					bias += nd.v
					return true
				case 0x20:
					loc := int(nd.a)
					if p.isIndLocal[loc] {
						if indIdx >= 0 {
							return false
						}
						for i := 0; i < p.nInd; i++ {
							if p.inds[i].local == loc {
								if p.inds[i].step != 4 && p.inds[i].step != 8 {
									return false
								}
								indIdx = i
								return true
							}
						}
						return false
					}
					if p.written&(1<<uint(loc)) == 0 {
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
			return indIdx, invLocal, bias, walk(x, 0) && indIdx >= 0
		}
		type rawLoad struct {
			nodeID, indIdx, invLocal int
			memOff, bias             uint32
		}
		var rawLoads [64]rawLoad
		nRaw := 0
		for i := p.locals; i < p.n; i++ {
			if p.nodes[i].op != 0x28 {
				continue
			}
			if nRaw == len(rawLoads) {
				return nil, false
			}
			ii, il, b, okA := affineAddr(int(p.nodes[i].a))
			if !okA {
				return nil, false
			}
			rawLoads[nRaw] = rawLoad{i, ii, il, p.nodes[i].memOff, b}
			nRaw++
		}
		var grpAnchor [rvPLMaxLoadGroups]uint32
		var grpMinRel, grpMaxRel [rvPLMaxLoadGroups]int32
		for k := 0; k < nRaw; k++ {
			rl := rawLoads[k]
			g := -1
			for j := 0; j < p.nLoadGroups; j++ {
				lg := &p.loadGroups[j]
				if lg.indIdx == rl.indIdx && lg.invLocal == rl.invLocal && lg.memOff == rl.memOff {
					if rel := int32(rl.bias - grpAnchor[j]); rel >= -1024 && rel <= 1024 {
						g = j
						break
					}
				}
			}
			if g < 0 {
				if p.nLoadGroups == len(p.loadGroups) {
					return nil, false
				}
				g = p.nLoadGroups
				p.loadGroups[g].indIdx = rl.indIdx
				p.loadGroups[g].invLocal = rl.invLocal
				p.loadGroups[g].memOff = rl.memOff
				p.loadGroups[g].step = p.inds[rl.indIdx].step
				grpAnchor[g] = rl.bias
				p.nLoadGroups++
			}
			rel := int32(rl.bias - grpAnchor[g])
			if rel < -1024 || rel > 1024 {
				return nil, false
			}
			if rel < grpMinRel[g] {
				grpMinRel[g] = rel
			}
			if rel > grpMaxRel[g] {
				grpMaxRel[g] = rel
			}
			p.nodes[rl.nodeID].loadGrp = int8(g)
		}
		for g := 0; g < p.nLoadGroups; g++ {
			span := grpMaxRel[g] - grpMinRel[g]
			if span < 0 || span > 2040 {
				return nil, false
			}
			p.loadGroups[g].baseBias = uint32(int32(grpAnchor[g]) + grpMinRel[g])
			p.loadGroups[g].span = uint32(span)
		}
		for k := 0; k < nRaw; k++ {
			rl := rawLoads[k]
			g := p.nodes[rl.nodeID].loadGrp
			delta := uint32(int32(rl.bias - p.loadGroups[g].baseBias))
			if delta > 2040 || delta&3 != 0 {
				return nil, false
			}
			p.nodes[rl.nodeID].v = delta
		}
	}

	// 4. Mark lane-independent nodes + proven strictly-positive divisors.
	var valid [rvPLMaxNodes]bool
	var posMin, posMax [rvPLMaxNodes]uint32
	var posOK [rvPLMaxNodes]bool
	for i := 0; i < p.n; i++ {
		v := p.nodes[i]
		switch v.op {
		case 0x20:
			loc := int(v.a)
			valid[i] = p.isIndLocal[loc] || p.written&(1<<uint(loc)) == 0
		case 0x28:
			valid[i] = v.loadGrp >= 0
		case 0x41:
			valid[i] = true
			if v.v <= 0x7fffffff {
				posMin[i], posMax[i], posOK[i] = v.v, v.v, true
			}
		case 0x45:
			valid[i] = valid[v.a]
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			valid[i] = valid[v.a] && valid[v.b]
			if valid[i] {
				if v.op == 0x71 {
					if p.nodes[v.b].op == 0x41 && p.nodes[v.b].v <= 0x7fffffff {
						posMin[i], posMax[i], posOK[i] = 0, p.nodes[v.b].v, true
					} else if p.nodes[v.a].op == 0x41 && p.nodes[v.a].v <= 0x7fffffff {
						posMin[i], posMax[i], posOK[i] = 0, p.nodes[v.a].v, true
					}
				} else if v.op == 0x6a && posOK[v.a] && posOK[v.b] && uint64(posMax[v.a])+uint64(posMax[v.b]) <= 0x7fffffff {
					posMin[i], posMax[i], posOK[i] = posMin[v.a]+posMin[v.b], posMax[v.a]+posMax[v.b], true
				} else if v.op == 0x72 && p.nodes[v.b].op == 0x41 && p.nodes[v.b].v >= 1 && p.nodes[v.b].v <= 0x7fffffff && posOK[v.a] {
					// An interval upper bound is not a bit mask: smear all bits
					// below the highest set bit of posMax[v.a] before ORing.
					env := posMax[v.a]
					env |= env >> 1
					env |= env >> 2
					env |= env >> 4
					env |= env >> 8
					env |= env >> 16
					posMin[i], posMax[i] = p.nodes[v.b].v, env|p.nodes[v.b].v
					posOK[i] = posMax[i] <= 0x7fffffff
				}
			}
		case 0x6d, 0x6e, 0x6f, 0x70:
			// Safe when divisor is proven strictly positive in [1, 0x7fffffff] (never 0, never -1).
			valid[i] = valid[v.a] && valid[v.b] && posOK[v.b] && posMin[v.b] >= 1
		case 0x1b:
			valid[i] = valid[v.a] && valid[v.b] && valid[v.c]
		}
	}
	// Reject any trapping i32 div/rem whose divisor is not proven strictly positive,
	// even if its result is overwritten before loop exit (dead in the DAG).
	for i := p.locals; i < p.n; i++ {
		if op := p.nodes[i].op; op >= 0x6d && op <= 0x70 && !valid[i] {
			return nil, false
		}
	}

	// 5. Classify accumulators.
	var peelAdd func(x, local int, terms *[]int) bool
	peelAdd = func(x, local int, terms *[]int) bool {
		if x == local {
			return true
		}
		v := p.nodes[x]
		if v.op != 0x6a {
			return false
		}
		if valid[v.b] && peelAdd(int(v.a), local, terms) {
			if len(*terms) >= rvPLMaxAccTerms {
				return false
			}
			*terms = append(*terms, int(v.b))
			return true
		}
		if valid[v.a] && peelAdd(int(v.b), local, terms) {
			if len(*terms) >= rvPLMaxAccTerms {
				return false
			}
			*terms = append(*terms, int(v.a))
			return true
		}
		return false
	}
	var peelFNV func(x, local int, terms *[]int, mulNode *int) bool
	peelFNV = func(x, local int, terms *[]int, mulNode *int) bool {
		if x == local {
			return true
		}
		v := p.nodes[x]
		if v.op != 0x6c {
			return false
		}
		var xLeaf, mLeaf int
		if p.nodes[v.b].op == 0x41 || (p.nodes[v.b].op == 0x20 && p.written&(1<<uint(p.nodes[v.b].a)) == 0) {
			xLeaf, mLeaf = int(v.a), int(v.b)
		} else if p.nodes[v.a].op == 0x41 || (p.nodes[v.a].op == 0x20 && p.written&(1<<uint(p.nodes[v.a].a)) == 0) {
			xLeaf, mLeaf = int(v.b), int(v.a)
		} else {
			return false
		}
		if *mulNode >= 0 && *mulNode != mLeaf {
			if !(p.nodes[*mulNode].op == 0x41 && p.nodes[mLeaf].op == 0x41 && p.nodes[*mulNode].v == p.nodes[mLeaf].v) {
				return false
			}
		}
		xv := p.nodes[xLeaf]
		if xv.op != 0x73 {
			return false
		}
		if valid[xv.b] {
			saved := *mulNode
			*mulNode = mLeaf
			if peelFNV(int(xv.a), local, terms, mulNode) {
				if len(*terms) >= rvPLMaxAccTerms {
					*mulNode = saved
					return false
				}
				*terms = append(*terms, int(xv.b))
				return true
			}
			*mulNode = saved
		}
		if valid[xv.a] {
			saved := *mulNode
			*mulNode = mLeaf
			if peelFNV(int(xv.b), local, terms, mulNode) {
				if len(*terms) >= rvPLMaxAccTerms {
					*mulNode = saved
					return false
				}
				*terms = append(*terms, int(xv.a))
				return true
			}
			*mulNode = saved
		}
		return false
	}

	var termBuf [rvPLMaxAccTerms]int
	for loc := 0; loc < p.locals; loc++ {
		if p.written&(1<<uint(loc)) == 0 || p.isIndLocal[loc] {
			continue
		}
		x := p.values[loc]
		if !p.entryRead[loc] && valid[x] {
			continue
		}
		if p.nAcc == len(p.accs) {
			return nil, false
		}
		terms := termBuf[:0]
		if peelAdd(x, loc, &terms) && len(terms) > 0 {
			a := &p.accs[p.nAcc]
			a.local, a.kind, a.nTerms = loc, rvPLAccAdd, len(terms)
			copy(a.terms[:], terms)
			p.isAccLocal[loc] = true
			p.nAcc++
			continue
		}
		v := p.nodes[x]
		if v.op == 0x73 {
			if int(v.a) == loc && valid[v.b] {
				a := &p.accs[p.nAcc]
				a.local, a.kind, a.nTerms, a.terms[0] = loc, rvPLAccXor, 1, int(v.b)
				p.isAccLocal[loc] = true
				p.nAcc++
				continue
			}
			if int(v.b) == loc && valid[v.a] {
				a := &p.accs[p.nAcc]
				a.local, a.kind, a.nTerms, a.terms[0] = loc, rvPLAccXor, 1, int(v.a)
				p.isAccLocal[loc] = true
				p.nAcc++
				continue
			}
		}
		terms = termBuf[:0]
		mulNode := -1
		if peelFNV(x, loc, &terms, &mulNode) && len(terms) > 0 && mulNode >= 0 {
			a := &p.accs[p.nAcc]
			a.local, a.kind, a.nTerms, a.mulNode = loc, rvPLAccFNV, len(terms), mulNode
			copy(a.terms[:], terms)
			p.isAccLocal[loc] = true
			p.nAcc++
			continue
		}
		return nil, false
	}
	if p.nAcc == 0 {
		return nil, false
	}
	return p, true
}

func emitRVPureLaneLoop(source *wasm.Reader, nlocals int, locals, localRefs []bool, hasMem0 bool, emit *integerEmitter) bool {
	p, ok := inspectRVPureLaneLoop(source, nlocals, locals, localRefs, hasMem0)
	if !ok {
		return false
	}

	// Mark live DAG nodes & compute Sethi-Ullman schedule.
	var needed [rvPLMaxNodes]bool
	var mark func(int)
	mark = func(id int) {
		if id < 0 || needed[id] {
			return
		}
		needed[id] = true
		nd := p.nodes[id]
		switch nd.op {
		case 0x20, 0x41, 0x28:
		case 0x45:
			mark(int(nd.a))
		case 0x1b:
			mark(int(nd.a))
			mark(int(nd.b))
			mark(int(nd.c))
		default:
			mark(int(nd.a))
			mark(int(nd.b))
		}
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			mark(p.accs[i].terms[t])
		}
	}
	for i := p.locals; i < p.n; i++ {
		if p.nodes[i].op == 0x28 && !needed[i] {
			return false
		}
	}
	var useCount [rvPLMaxNodes]int16
	for i := p.locals; i < p.n; i++ {
		if !needed[i] {
			continue
		}
		nd := p.nodes[i]
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			useCount[nd.a]++
		case 0x1b:
			useCount[nd.a]++
			useCount[nd.b]++
			useCount[nd.c]++
		default:
			useCount[nd.a]++
			useCount[nd.b]++
		}
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			useCount[p.accs[i].terms[t]]++
		}
	}
	var suCost [rvPLMaxNodes]int8
	for i := 0; i < p.n; i++ {
		if !needed[i] {
			continue
		}
		nd := p.nodes[i]
		switch nd.op {
		case 0x20, 0x41, 0x28:
			suCost[i] = 1
		case 0x45:
			suCost[i] = suCost[nd.a]
		case 0x1b:
			suCost[i] = max(suCost[nd.a], max(suCost[nd.b], suCost[nd.c])) + 1
		default:
			ca, cb := suCost[nd.a], suCost[nd.b]
			if ca == cb {
				suCost[i] = ca + 1
			} else if ca > cb {
				suCost[i] = ca
			} else {
				suCost[i] = cb
			}
		}
	}
	var order [rvPLMaxNodes]int16
	nOrder := 0
	var emitted [rvPLMaxNodes]bool
	var visit func(int)
	visit = func(id int) {
		if id < p.locals || emitted[id] {
			return
		}
		nd := p.nodes[id]
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			visit(int(nd.a))
		case 0x1b:
			visit(int(nd.a))
			visit(int(nd.b))
			visit(int(nd.c))
		default:
			if suCost[nd.a] >= suCost[nd.b] {
				visit(int(nd.a))
				visit(int(nd.b))
			} else {
				visit(int(nd.b))
				visit(int(nd.a))
			}
		}
		emitted[id] = true
		order[nOrder] = int16(id)
		nOrder++
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			visit(p.accs[i].terms[t])
		}
	}

	// Available GP regs for loop: X5, X6, X7, X9..X23 (18 regs total; X28/X29 reserved for interrupt poll & scratch).
	// Fixed allocations:
	//   X5 = remIters, X6 = doneIters
	//   X7, X9 = scratch temps for leaf loads / ops
	//   Remaining 14 regs: X10..X23 -> induction regs + acc regs + loadGroup ptrs + eval pool!
	pool := [...]enc.Reg{enc.X10, enc.X11, enc.X12, enc.X13, enc.X14, enc.X15, enc.X16, enc.X17, enc.X18, enc.X19, enc.X20, enc.X21, enc.X22, enc.X23}
	var indUsedInExpr [rvPLMaxInds]bool
	nIndRegs := 0
	for i := 0; i < p.nInd; i++ {
		if needed[p.inds[i].local] {
			indUsedInExpr[i] = true
			nIndRegs++
		}
	}
	persNeed := nIndRegs + p.nAcc + p.nLoadGroups
	if persNeed+3 > len(pool) {
		return false
	}
	evalPoolN := len(pool) - persNeed

	// Dry-run register pressure check.
	var simRem [rvPLMaxNodes]int16
	copy(simRem[:p.n], useCount[:p.n])
	simLive, simMax := 0, 0
	for oi := 0; oi < nOrder; oi++ {
		id := int(order[oi])
		nd := p.nodes[id]
		simLive++
		if simLive > simMax {
			simMax = simLive
		}
		dec := func(kid int) {
			if kid >= p.locals {
				simRem[kid]--
				if simRem[kid] == 0 {
					simLive--
				}
			}
		}
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			dec(int(nd.a))
		case 0x1b:
			dec(int(nd.a))
			dec(int(nd.b))
			dec(int(nd.c))
		default:
			dec(int(nd.a))
			dec(int(nd.b))
		}
	}
	if simMax > evalPoolN || nOrder > 120 {
		return false
	}

	// Assign persistent registers.
	curReg := 0
	takeReg := func() enc.Reg { r := pool[curReg]; curReg++; return r }
	var indRegs [rvPLMaxInds]enc.Reg
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			indRegs[i] = takeReg()
		}
	}
	var accRegs [rvPLMaxAccs]enc.Reg
	for i := 0; i < p.nAcc; i++ {
		accRegs[i] = takeReg()
	}
	var lgPtrs [rvPLMaxLoadGroups]enc.Reg
	for g := 0; g < p.nLoadGroups; g++ {
		lgPtrs[g] = takeReg()
	}
	evalRegs := pool[curReg:]

	// Preflight guards: X5=remIters, X6=doneIters, X7/X9/X28/X29=scratch.
	var guards []int
	guard := func(cond enc.Cond, l, r enc.Reg) {
		guards = append(guards, emit.a.BranchLong(cond, l, r))
	}

	cntLoc := p.inds[p.counterInd].local
	emit.Load(7, emit.LocalOffset(cntLoc), false)
	stepShift := uint8(bits.TrailingZeros32(p.stepMag))
	switch p.latch {
	case rvPLLatchCountdown:
		if p.stepMag > 1 {
			emit.a.Andi(enc.X9, enc.X7, int32(p.stepMag-1))
			guard(enc.NE, enc.X9, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X7, stepShift)
	case rvPLLatchNEUp:
		if p.nodes[p.limitNode].op == 0x41 {
			emit.a.Constant32(enc.X5, p.nodes[p.limitNode].v)
		} else {
			emit.Load(5, emit.LocalOffset(int(p.nodes[p.limitNode].a)), false)
		}
		emit.a.Subw(enc.X5, enc.X5, enc.X7)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		if p.stepMag > 1 {
			emit.a.Andi(enc.X9, enc.X5, int32(p.stepMag-1))
			guard(enc.NE, enc.X9, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X5, stepShift)
	case rvPLLatchNEDown:
		if p.nodes[p.limitNode].op == 0x41 {
			emit.a.Constant32(enc.X9, p.nodes[p.limitNode].v)
		} else {
			emit.Load(9, emit.LocalOffset(int(p.nodes[p.limitNode].a)), false)
		}
		emit.a.Subw(enc.X5, enc.X7, enc.X9)
		emit.a.ZeroExtend32(enc.X5, enc.X5)
		if p.stepMag > 1 {
			emit.a.Andi(enc.X9, enc.X5, int32(p.stepMag-1))
			guard(enc.NE, enc.X9, enc.Zero)
		}
		emit.a.Srli(enc.X5, enc.X5, stepShift)
	case rvPLLatchLTU:
		if p.nodes[p.limitNode].op == 0x41 {
			emit.a.Constant32(enc.X9, p.nodes[p.limitNode].v)
		} else {
			emit.Load(9, emit.LocalOffset(int(p.nodes[p.limitNode].a)), false)
		}
		guard(enc.GEU, enc.X7, enc.X9)
		emit.a.Sub(enc.X5, enc.X9, enc.X7)
		emit.a.Srli(enc.X5, enc.X5, stepShift)
		emit.a.Slli(enc.X28, enc.X5, stepShift)
		emit.a.Add(enc.X28, enc.X28, enc.X7)
		emit.a.Constant64(enc.X29, 1<<32)
		guard(enc.GEU, enc.X28, enc.X29)
	}

	// Leave >= 1 iteration for scalar tail; require >= 4 iterations to enter fast path.
	emit.a.Addi(enc.X9, enc.Zero, 4)
	guard(enc.LTU, enc.X5, enc.X9)
	emit.a.Addi(enc.X6, enc.X5, -1) // doneIters = remIters - 1

	// Preflight alignment, wrap, and bounds checks for all load groups.
	if p.nLoadGroups > 0 {
		rvLoadMem0BaseAndSize(emit, enc.X28, enc.X29) // X28=memBase, X29=memSize
		for g := 0; g < p.nLoadGroups; g++ {
			lg := p.loadGroups[g]
			emit.Load(uint8(lgPtrs[g]), emit.LocalOffset(p.inds[lg.indIdx].local), false)
			if lg.invLocal >= 0 {
				emit.Load(7, emit.LocalOffset(lg.invLocal), false)
				emit.a.Addw(lgPtrs[g], lgPtrs[g], enc.X7)
				emit.a.ZeroExtend32(lgPtrs[g], lgPtrs[g])
			}
			if lg.baseBias != 0 {
				emit.a.Constant32(enc.X7, lg.baseBias)
				emit.a.Addw(lgPtrs[g], lgPtrs[g], enc.X7)
				emit.a.ZeroExtend32(lgPtrs[g], lgPtrs[g])
			}
			emit.a.Addi(enc.X7, enc.X6, -1)
			if lg.step == 4 {
				emit.a.Slli(enc.X7, enc.X7, 2)
			} else {
				emit.a.Slli(enc.X7, enc.X7, 3)
			}
			emit.a.Add(enc.X7, lgPtrs[g], enc.X7)
			emit.a.Constant64(enc.X9, int64(lg.span)+4)
			emit.a.Add(enc.X7, enc.X7, enc.X9)
			emit.a.Constant64(enc.X9, 1<<32)
			guard(enc.LTU, enc.X9, enc.X7)
			if lg.memOff != 0 {
				emit.a.Constant64(enc.X9, int64(lg.memOff))
				emit.a.Add(lgPtrs[g], lgPtrs[g], enc.X9)
				emit.a.Add(enc.X7, enc.X7, enc.X9)
			}
			// Require 4-byte alignment for native Lwu.
			emit.a.Andi(enc.X9, lgPtrs[g], 3)
			guard(enc.NE, enc.X9, enc.Zero)
			guard(enc.LTU, enc.X29, enc.X7)
			emit.a.Add(lgPtrs[g], enc.X28, lgPtrs[g])
		}
	}

	// Load persistent inductions and accumulators into registers.
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			emit.Load(uint8(indRegs[i]), emit.LocalOffset(p.inds[i].local), false)
		}
	}
	for i := 0; i < p.nAcc; i++ {
		emit.Load(uint8(accRegs[i]), emit.LocalOffset(p.accs[i].local), false)
	}

	// Main register-resident scalar loop!
	emit.a.Addi(enc.X5, enc.X6, 0) // remIters = doneIters
	var breakSites []int
	loopPC := emit.a.Len()

	var nodeReg [rvPLMaxNodes]enc.Reg
	var hasReg [rvPLMaxNodes]bool
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			nodeReg[p.inds[i].local] = indRegs[i]
			hasReg[p.inds[i].local] = true
		}
	}
	var remUse [rvPLMaxNodes]int16
	copy(remUse[:p.n], useCount[:p.n])
	var poolFree [16]bool
	for i := range evalRegs {
		poolFree[i] = true
	}
	allocEval := func() enc.Reg {
		for i := range evalRegs {
			if poolFree[i] {
				poolFree[i] = false
				return evalRegs[i]
			}
		}
		return enc.X7
	}
	freeEval := func(r enc.Reg) {
		for i, er := range evalRegs {
			if er == r {
				poolFree[i] = true
				return
			}
		}
	}
	getOp := func(id int, scratch enc.Reg) enc.Reg {
		if hasReg[id] {
			return nodeReg[id]
		}
		nd := p.nodes[id]
		if nd.op == 0x20 {
			emit.Load(uint8(scratch), emit.LocalOffset(int(nd.a)), false)
			return scratch
		}
		emit.a.Constant32(scratch, nd.v)
		return scratch
	}
	releaseOp := func(id int) {
		if id >= p.locals {
			remUse[id]--
			if remUse[id] == 0 {
				freeEval(nodeReg[id])
				hasReg[id] = false
			}
		}
	}

	// All values are kept zero-extended in 64-bit GP regs (canonical Wasm i32).
	for oi := 0; oi < nOrder; oi++ {
		id := int(order[oi])
		nd := p.nodes[id]
		dst := allocEval()
		switch nd.op {
		case 0x41:
			emit.a.Constant32(dst, nd.v)
		case 0x28:
			emit.a.Lwu(dst, lgPtrs[nd.loadGrp], int32(nd.v))
		case 0x45:
			ra := getOp(int(nd.a), enc.X7)
			emit.a.Sltiu(dst, ra, 1)
			releaseOp(int(nd.a))
		case 0x6a:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Addw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6b:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Subw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6c:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Mulw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6d: // div_s (proven divisor >= 1)
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Divw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6e: // div_u (proven divisor >= 1)
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Divuw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6f: // rem_s
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Remw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x70: // rem_u
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Remuw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x71:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.And(dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x72:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Or(dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x73:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Xor(dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x74:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sllw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x75:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sraw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x76:
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Srlw(dst, ra, rb)
			emit.a.ZeroExtend32(dst, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x46: // eq
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Xor(dst, ra, rb)
			emit.a.Sltiu(dst, dst, 1)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x47: // ne
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Xor(dst, ra, rb)
			emit.a.Sltu(dst, enc.Zero, dst)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x49: // lt_u
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sltu(dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x4b: // gt_u
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sltu(dst, rb, ra)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x4d: // le_u
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sltu(dst, rb, ra)
			emit.a.Xori(dst, dst, 1)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x4f: // ge_u
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Sltu(dst, ra, rb)
			emit.a.Xori(dst, dst, 1)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x48, 0x4a, 0x4c, 0x4e: // signed compares (sign-extend 32 -> 64 first)
			ra, rb := getOp(int(nd.a), enc.X7), getOp(int(nd.b), enc.X9)
			emit.a.Addiw(enc.X28, ra, 0)
			emit.a.Addiw(enc.X29, rb, 0)
			switch nd.op {
			case 0x48:
				emit.a.Slt(dst, enc.X28, enc.X29)
			case 0x4a:
				emit.a.Slt(dst, enc.X29, enc.X28)
			case 0x4c:
				emit.a.Slt(dst, enc.X29, enc.X28)
				emit.a.Xori(dst, dst, 1)
			case 0x4e:
				emit.a.Slt(dst, enc.X28, enc.X29)
				emit.a.Xori(dst, dst, 1)
			}
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x1b: // select(a, b, cond)
			ra := getOp(int(nd.a), enc.X7)
			rb := getOp(int(nd.b), enc.X9)
			rc := getOp(int(nd.c), enc.X28)
			// Branchless select: mask = -(rc != 0); dst = (a & mask) | (b & ~mask) = b ^ ((a ^ b) & mask).
			emit.a.Sltu(enc.X29, enc.Zero, rc)
			emit.a.Sub(enc.X29, enc.Zero, enc.X29)
			emit.a.Xor(dst, ra, rb)
			emit.a.And(dst, dst, enc.X29)
			emit.a.Xor(dst, dst, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
			releaseOp(int(nd.c))
		}
		nodeReg[id] = dst
		hasReg[id] = true
	}

	// Update accumulators in-register.
	for i := 0; i < p.nAcc; i++ {
		a := &p.accs[i]
		switch a.kind {
		case rvPLAccAdd:
			for t := 0; t < a.nTerms; t++ {
				rt := getOp(a.terms[t], enc.X7)
				emit.a.Addw(accRegs[i], accRegs[i], rt)
				emit.a.ZeroExtend32(accRegs[i], accRegs[i])
				releaseOp(a.terms[t])
			}
		case rvPLAccXor:
			rt := getOp(a.terms[0], enc.X7)
			emit.a.Xor(accRegs[i], accRegs[i], rt)
			releaseOp(a.terms[0])
		case rvPLAccFNV:
			if p.nodes[a.mulNode].op == 0x41 {
				emit.a.Constant32(enc.X9, p.nodes[a.mulNode].v)
			} else {
				emit.Load(9, emit.LocalOffset(int(p.nodes[a.mulNode].a)), false)
			}
			for t := 0; t < a.nTerms; t++ {
				rt := getOp(a.terms[t], enc.X7)
				emit.a.Xor(accRegs[i], accRegs[i], rt)
				emit.a.Mulw(accRegs[i], accRegs[i], enc.X9)
				emit.a.ZeroExtend32(accRegs[i], accRegs[i])
				releaseOp(a.terms[t])
			}
		}
	}

	// Advance persistent inductions and load group pointers.
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			s := int32(p.inds[i].step)
			if s >= -2048 && s <= 2047 {
				emit.a.Addiw(indRegs[i], indRegs[i], s)
			} else {
				emit.a.Constant32(enc.X7, p.inds[i].step)
				emit.a.Addw(indRegs[i], indRegs[i], enc.X7)
			}
			emit.a.ZeroExtend32(indRegs[i], indRegs[i])
		}
	}
	for g := 0; g < p.nLoadGroups; g++ {
		emit.a.Addi(lgPtrs[g], lgPtrs[g], int32(p.loadGroups[g].step))
	}
	emit.a.Addi(enc.X5, enc.X5, -1)
	rvEmitPeriodicInterruptBreak(emit, enc.X5, &breakSites)
	if disp := loopPC - emit.a.Len(); disp >= -4096 && disp <= 4092 {
		emit.a.Branch(enc.NE, enc.X5, enc.Zero, int32(disp))
	} else {
		site := emit.a.BranchLong(enc.NE, enc.X5, enc.Zero)
		if err := emit.Patch(site, loopPC); err != nil {
			emit.err = err
		}
	}

	pubPC := emit.a.Len()
	for _, bs := range breakSites {
		if err := emit.a.PatchBranch(bs, pubPC); err != nil {
			emit.err = err
		}
	}
	// Completed iterations = doneIters - remIters.
	emit.a.Sub(enc.X6, enc.X6, enc.X5)
	for i := 0; i < p.nAcc; i++ {
		emit.Store(emit.LocalOffset(p.accs[i].local), uint8(accRegs[i]), false)
	}
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			emit.Store(emit.LocalOffset(p.inds[i].local), uint8(indRegs[i]), false)
		} else {
			emit.Load(7, emit.LocalOffset(p.inds[i].local), false)
			emit.a.Constant32(enc.X9, p.inds[i].step)
			emit.a.Mulw(enc.X9, enc.X9, enc.X6)
			emit.a.Addw(enc.X7, enc.X7, enc.X9)
			emit.a.ZeroExtend32(enc.X7, enc.X7)
			emit.Store(emit.LocalOffset(p.inds[i].local), 7, false)
		}
	}

	donePC := emit.a.Len()
	for _, g := range guards {
		if err := emit.Patch(g, donePC); err != nil {
			emit.err = err
		}
	}
	return true
}
