// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// scheduleInnerLoops performs register-pressure-aware critical-path list
// scheduling on compact inner loop blocks (8..96 nodes) in T3 before register
// allocation. It hoists high-latency operations (loads, FP div/sqrt, mul/add
// critical chains) ahead of independent short-latency ops while strictly
// preserving all data, memory, and trap/side-effect dependencies and throttling
// live-range growth when intra-block register pressure approaches target limits.
//
//go:noinline
func (f *Func) scheduleInnerLoops() bool {
	if !f.HasAnyLoop || len(f.RPO) == 0 || len(f.Nodes) < 8 {
		return false
	}
	const maxSchedNodes = 96

	gpCap := 16
	fpCap := 20
	if f.targetArch() == ArchAMD64 {
		gpCap = 9
		fpCap = 11
	}

	opLatency := func(op Op) int16 {
		switch op {
		case OpF32Div, OpF64Div, OpF32Sqrt, OpF64Sqrt:
			return 12
		case OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU,
			OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
			return 10
		case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad, OpGCV6ArrayLen:
			return 4
		case OpF32Mul, OpF64Mul, OpF32Add, OpF64Add, OpF32Sub, OpF64Sub,
			OpI32Mul, OpI64Mul, OpV128Unary, OpV128Binary, OpV128Ternary:
			return 3
		case OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpConstV128:
			return 0
		default:
			return 1
		}
	}

	// Classify side-effect / memory ordering category.
	//   0 = pure (never traps, no mem/state effect)
	//   1 = linear memory load (traps only OOB, reads linear memory)
	//   2 = linear memory store (traps OOB, writes linear memory)
	//   3 = GC heap read (OpGCV6StructGet/ArrayLoad/ArrayLen)
	//   4 = GC heap write (OpGCV6StructSet)
	//   5 = full barrier (calls, traps, global/table ops, allocs, mem.grow/copy/fill, div/trunc)
	schedEffect := func(nd *Node) uint8 {
		switch nd.Op {
		case OpLoad:
			return 1
		case OpStore:
			if nd.Flags&FlagGCArrayAccess != 0 ||
				(nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpGCV6ElemAddr) {
				return 4
			}
			return 2
		case OpGCV6StructGet, OpGCV6ArrayLoad, OpGCV6ArrayLen:
			return 3
		case OpGCV6StructSet:
			return 4
		case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpUnreachable,
			OpGlobalGet, OpGlobalSet, OpTableGet, OpTableSet,
			OpMemCopy, OpMemFill, OpMemGrow, OpMemSize,
			OpHostBase, OpHostConstBase,
			OpGCV6Decode, OpGCV6ElemAddr, OpGCV6RefTest, OpGCV6TypeHeader, OpGCV6RefFunc,
			OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6BoundsCheck, OpGCV6AsNonNull, OpGCV6RefCast,
			OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU,
			OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU,
			OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
			OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
			OpReturn, OpResult, OpSpillGap, OpReloadGap, OpParam, OpPhi:
			return 5
		}
		if !nd.Op.IsPure() {
			return 5
		}
		return 0
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nTotal := len(f.Nodes)
	localIdx := SlabMakeNoZero[int16](f.TmpSlab, nTotal)
	for i := range localIdx {
		localIdx[i] = -1
	}

	// Fixed-size stack buffers for up to maxSchedNodes nodes per block.
	var (
		nids       [maxSchedNodes]uint16
		lat        [maxSchedNodes]int16
		height     [maxSchedNodes]int16
		inDeg      [maxSchedNodes]int16
		remUses    [maxSchedNodes]int16
		isFP       [maxSchedNodes]bool
		isConst    [maxSchedNodes]bool
		hasDef     [maxSchedNodes]bool
		scheduled  [maxSchedNodes]bool
		result     [maxSchedNodes]uint16
		succLo     [maxSchedNodes]uint64 // bitset of successors in 0..63
		succHi     [maxSchedNodes]uint32 // bitset of successors in 64..95
		predLo     [maxSchedNodes]uint64
		predHi     [maxSchedNodes]uint32
		effectKind [maxSchedNodes]uint8
	)

	addEdge := func(u, v int) {
		if u >= v {
			return
		}
		if v < 64 {
			bit := uint64(1) << uint(v)
			if succLo[u]&bit != 0 {
				return
			}
			succLo[u] |= bit
		} else {
			bit := uint32(1) << uint(v-64)
			if succHi[u]&bit != 0 {
				return
			}
			succHi[u] |= bit
		}
		if u < 64 {
			predLo[v] |= uint64(1) << uint(u)
		} else {
			predHi[v] |= uint32(1) << uint(u-64)
		}
		inDeg[v]++
	}

	anyChanged := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth == 0 || b.HasVecPlan {
			continue
		}
		// Collect live nodes in block.
		n := 0
		for _, nid := range b.Nodes {
			if f.Nodes[nid].Dead {
				continue
			}
			if n >= maxSchedNodes {
				n = 0
				break
			}
			nids[n] = nid
			localIdx[nid] = int16(n)
			n++
		}
		if n < 8 {
			for i := 0; i < n; i++ {
				localIdx[nids[i]] = -1
			}
			continue
		}

		// Reset per-block arrays.
		hasHighLat := false
		hasMultiValResult := false
		for i := 0; i < n; i++ {
			nd := &f.Nodes[nids[i]]
			if nd.Op == OpResult {
				hasMultiValResult = true
				break
			}
			l := opLatency(nd.Op)
			lat[i] = l
			if l >= 3 {
				hasHighLat = true
			}
			height[i] = l
			inDeg[i] = 0
			remUses[i] = 0
			isFP[i] = nd.Typ.IsFPBank()
			isConst[i] = nd.Op.IsConst()
			hasDef[i] = nd.Typ != MtNone
			scheduled[i] = false
			succLo[i] = 0
			succHi[i] = 0
			predLo[i] = 0
			predHi[i] = 0
			effectKind[i] = schedEffect(nd)
		}
		if !hasHighLat || hasMultiValResult {
			for i := 0; i < n; i++ {
				localIdx[nids[i]] = -1
			}
			continue
		}

		// 1. Build data-dependency edges and count intra-block uses.
		for i := 0; i < n; i++ {
			nd := &f.Nodes[nids[i]]
			f.VisitNodeArgs(nd, func(arg *uint16) {
				v := *arg
				if v != NoVal && int(v) < nTotal {
					if u := localIdx[v]; u >= 0 && int(u) < i {
						addEdge(int(u), i)
						remUses[u]++
					}
				}
			})
			if (nd.Op == OpLoad || nd.Op == OpStore) && nd.MemScale() != 0 && nd.Arg2 != NoVal && int(nd.Arg2) < nTotal {
				if u := localIdx[nd.Arg2]; u >= 0 && int(u) < i {
					addEdge(int(u), i)
					remUses[u]++
				}
			}
		}

		// 2. Build sound memory, GC, and side-effect ordering edges, disambiguating
		// same-base disjoint WasmGC struct field accesses (which never trap OOB)
		// and trap-safe same-base disjoint linear loads/stores so independent
		// memory streams can software-pipeline across unrolled iterations.
		gcStructFieldsDisjoint := func(a, b *Node) bool {
			if a.Flags&FlagGCArrayAccess != 0 || b.Flags&FlagGCArrayAccess != 0 {
				return false
			}
			if a.Arg0 == NoVal || a.Arg0 != b.Arg0 {
				return false
			}
			szA := uint64(MemSizeBytes(a.Sub &^ MemFlagMask))
			szB := uint64(MemSizeBytes(b.Sub &^ MemFlagMask))
			if szA == 0 || szB == 0 {
				return false
			}
			sA, eA := uint64(a.Imm32), uint64(a.Imm32)+szA
			sB, eB := uint64(b.Imm32), uint64(b.Imm32)+szB
			return eA <= sB || eB <= sA
		}
		linLoadDisjointBeforeStore := func(st, ld *Node) bool {
			if st.Sub&MemFlagMask != ld.Sub&MemFlagMask || st.Flags != ld.Flags || st.MemScale() != 0 || ld.MemScale() != 0 {
				return false
			}
			if st.Arg0 == NoVal || st.Arg0 != ld.Arg0 {
				return false
			}
			if st.Sub&MemConstBaseFlag != 0 && st.Arg2 != ld.Arg2 {
				return false
			}
			szSt := uint64(MemSizeBytes(st.Sub &^ MemFlagMask))
			szLd := uint64(MemSizeBytes(ld.Sub &^ MemFlagMask))
			if szSt == 0 || szLd == 0 {
				return false
			}
			sSt, eSt := uint64(st.Imm32), uint64(st.Imm32)+szSt
			sLd, eLd := uint64(ld.Imm32), uint64(ld.Imm32)+szLd
			// Require eLd <= eSt so hoisting ld ahead of st is also 100% trap-exact.
			return eLd <= eSt && (eLd <= sSt || eSt <= sLd)
		}

		lastBarrier := -1
		var recentStores [maxSchedNodes]int
		nStores := 0
		var recentGCStores [maxSchedNodes]int
		nGCStores := 0
		var lastLoads [maxSchedNodes]int
		nLoads := 0
		var lastGCLoads [maxSchedNodes]int
		nGCLoads := 0

		for i := 0; i < n; i++ {
			ek := effectKind[i]
			ndI := &f.Nodes[nids[i]]
			switch ek {
			case 1: // linear memory load
				if lastBarrier >= 0 {
					addEdge(lastBarrier, i)
				}
				for k := 0; k < nStores; k++ {
					if !linLoadDisjointBeforeStore(&f.Nodes[nids[recentStores[k]]], ndI) {
						addEdge(recentStores[k], i)
					}
				}
				lastLoads[nLoads] = i
				nLoads++
			case 2: // linear memory store
				if lastBarrier >= 0 {
					addEdge(lastBarrier, i)
				}
				for k := 0; k < nStores; k++ {
					addEdge(recentStores[k], i)
				}
				for k := 0; k < nLoads; k++ {
					addEdge(lastLoads[k], i)
				}
				recentStores[nStores] = i
				nStores++
			case 3: // GC heap read
				if lastBarrier >= 0 {
					addEdge(lastBarrier, i)
				}
				for k := 0; k < nGCStores; k++ {
					if !gcStructFieldsDisjoint(&f.Nodes[nids[recentGCStores[k]]], ndI) {
						addEdge(recentGCStores[k], i)
					}
				}
				lastGCLoads[nGCLoads] = i
				nGCLoads++
			case 4: // GC heap write
				if lastBarrier >= 0 {
					addEdge(lastBarrier, i)
				}
				for k := 0; k < nGCStores; k++ {
					if !gcStructFieldsDisjoint(&f.Nodes[nids[recentGCStores[k]]], ndI) {
						addEdge(recentGCStores[k], i)
					}
				}
				for k := 0; k < nGCLoads; k++ {
					if !gcStructFieldsDisjoint(&f.Nodes[nids[lastGCLoads[k]]], ndI) {
						addEdge(lastGCLoads[k], i)
					}
				}
				recentGCStores[nGCStores] = i
				nGCStores++
			case 5: // full barrier
				if lastBarrier >= 0 {
					addEdge(lastBarrier, i)
				}
				for k := 0; k < nStores; k++ {
					addEdge(recentStores[k], i)
				}
				for k := 0; k < nGCStores; k++ {
					addEdge(recentGCStores[k], i)
				}
				for k := 0; k < nLoads; k++ {
					addEdge(lastLoads[k], i)
				}
				for k := 0; k < nGCLoads; k++ {
					addEdge(lastGCLoads[k], i)
				}
				nLoads = 0
				nGCLoads = 0
				nStores = 0
				nGCStores = 0
				lastBarrier = i
			}
		}

		// 3. Compute critical-path height bottom-up.
		for i := n - 1; i >= 0; i-- {
			maxSucc := int16(0)
			lo := succLo[i]
			for lo != 0 {
				j := trailingZeros64(lo)
				lo &= lo - 1
				if height[j] > maxSucc {
					maxSucc = height[j]
				}
			}
			hi := succHi[i]
			for hi != 0 {
				j := 64 + trailingZeros32(hi)
				hi &= hi - 1
				if height[j] > maxSucc {
					maxSucc = height[j]
				}
			}
			// Constants with a single local use get depressed height so they stay
			// adjacent to their consumer instead of bloating live ranges.
			if isConst[i] && remUses[i] <= 1 {
				height[i] = 0
			} else {
				height[i] = lat[i] + maxSucc
			}
		}

		// 4. Pressure-aware list scheduling.
		liveGP := 0
		liveFP := 0
		changed := false
		for step := 0; step < n; step++ {
			highPressure := liveGP >= gpCap || liveFP >= fpCap
			best := -1
			bestScore := int32(-1 << 30)
			for i := 0; i < n; i++ {
				if scheduled[i] || inDeg[i] != 0 {
					continue
				}
				var score int32
				if highPressure {
					// Estimate net register delta (negative = frees regs).
					delta := int32(0)
					if hasDef[i] && !isConst[i] && remUses[i] > 0 {
						delta++
					}
					nd := &f.Nodes[nids[i]]
					f.VisitNodeArgs(nd, func(arg *uint16) {
						v := *arg
						if v != NoVal && int(v) < nTotal {
							if u := localIdx[v]; u >= 0 && !isConst[u] && remUses[u] == 1 {
								delta--
							}
						}
					})
					score = (-delta)*1000 + int32(height[i])
				} else {
					score = int32(height[i]) * 16
					// Slightly prefer issuing loads early when tied on height.
					if effectKind[i] == 1 || effectKind[i] == 3 {
						score += 4
					}
				}
				if best < 0 || score > bestScore {
					best = i
					bestScore = score
				}
			}
			if best < 0 {
				break
			}
			scheduled[best] = true
			result[step] = nids[best]
			if best != step {
				changed = true
			}

			// Update live register estimates.
			nd := &f.Nodes[nids[best]]
			f.VisitNodeArgs(nd, func(arg *uint16) {
				v := *arg
				if v != NoVal && int(v) < nTotal {
					if u := localIdx[v]; u >= 0 && remUses[u] > 0 {
						remUses[u]--
						if remUses[u] == 0 && !isConst[u] && hasDef[u] {
							if isFP[u] {
								liveFP--
							} else {
								liveGP--
							}
						}
					}
				}
			})
			if hasDef[best] && !isConst[best] && remUses[best] > 0 {
				if isFP[best] {
					liveFP++
				} else {
					liveGP++
				}
			}

			// Decrement in-degree of successors.
			lo := succLo[best]
			for lo != 0 {
				j := trailingZeros64(lo)
				lo &= lo - 1
				inDeg[j]--
			}
			hi := succHi[best]
			for hi != 0 {
				j := 64 + trailingZeros32(hi)
				hi &= hi - 1
				inDeg[j]--
			}
		}

		for i := 0; i < n; i++ {
			localIdx[nids[i]] = -1
		}

		if changed {
			// Rebuild b.Nodes with scheduled live nodes (dropping dead nodes).
			b.Nodes = b.Nodes[:0]
			for i := 0; i < n; i++ {
				b.Nodes = SlabAppendOne(f.Slab, b.Nodes, result[i])
			}
			anyChanged = true
		}
	}
	return anyChanged
}

func trailingZeros64(x uint64) int {
	n := 0
	if x&0xFFFFFFFF == 0 {
		n += 32
		x >>= 32
	}
	if x&0xFFFF == 0 {
		n += 16
		x >>= 16
	}
	if x&0xFF == 0 {
		n += 8
		x >>= 8
	}
	if x&0xF == 0 {
		n += 4
		x >>= 4
	}
	if x&0x3 == 0 {
		n += 2
		x >>= 2
	}
	if x&0x1 == 0 {
		n++
	}
	return n
}

func trailingZeros32(x uint32) int {
	n := 0
	if x&0xFFFF == 0 {
		n += 16
		x >>= 16
	}
	if x&0xFF == 0 {
		n += 8
		x >>= 8
	}
	if x&0xF == 0 {
		n += 4
		x >>= 4
	}
	if x&0x3 == 0 {
		n += 2
		x >>= 2
	}
	if x&0x1 == 0 {
		n++
	}
	return n
}
