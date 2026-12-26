// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

// hoistAliasedLoopInvariantDAG performs zero-clone runtime-guarded hoisting of
// loop-invariant loads (and the pure computation DAG rooted at them, e.g.
// struct-field loads feeding expensive f64/f32 divisions or sqrts) out of
// call-free counted loops that have a single linear store stream.
//
// When flat linear-memory aliasing blocks static LICM (e.g. reading config
// struct fields [base+0..K) while writing output array out[i]), a lightweight
// 64-bit unsigned pre-loop disjointness guard checks:
//
//	limit > ivInit  &&  stNoWrap32  &&  (stHi <= ldLo || ldHi <= stLo)
//
// When disjoint (100% of non-aliasing calls), the invariant loads + expensive
// pure DAG execute once before the loop and the loop header skips the in-loop
// DAG via a single predicted branch. When potentially aliasing, the loop falls
// back to the exact original in-loop loads and computations (100% bit-exact,
// trap-exact, and IEEE-754 compliant).
func (f *irFunc) hoistAliasedLoopInvariantDAG(memMinBytes uint64) bool {
	if !f.hasAnyLoop || len(f.rpo) < 3 || len(f.blocks) >= railIRMaxBlocks-24 || len(f.nodes) >= railIRMaxNodes-192 {
		return false
	}
	transformedAny := false
	var doneHdr []bool
	for round := 0; round < 4; round++ {
		if doneHdr == nil {
			doneHdr = make([]bool, len(f.blocks))
		}
		if !f.hoistAliasedLoopInvariantDAGOnce(memMinBytes, doneHdr) {
			break
		}
		transformedAny = true
	}
	return transformedAny
}

func (f *irFunc) hoistAliasedLoopInvariantDAGOnce(memMinBytes uint64, doneHdr []bool) bool {
	if len(f.rpo) < 3 || len(f.blocks) >= railIRMaxBlocks-24 || len(f.nodes) >= railIRMaxNodes-192 {
		return false
	}
	nBlocks := len(f.blocks)
	nNodes := len(f.nodes)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)

	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	idom := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.rpo[0]] = int(f.rpo[0])
	intersect := func(b1, b2 int) int {
		for b1 != b2 {
			for rpoIdx[b1] > rpoIdx[b2] {
				b1 = idom[b1]
			}
			for rpoIdx[b2] > rpoIdx[b1] {
				b2 = idom[b2]
			}
		}
		return b1
	}
	for {
		changed := false
		for ri := 1; ri < len(f.rpo); ri++ {
			bid := f.rpo[ri]
			newIDom := -1
			for _, p := range f.blocks[bid].preds {
				if int(p) >= nBlocks || rpoIdx[p] < 0 || idom[p] < 0 {
					continue
				}
				if newIDom < 0 {
					newIDom = int(p)
				} else {
					newIDom = intersect(int(p), newIDom)
				}
			}
			if newIDom >= 0 && idom[bid] != newIDom {
				idom[bid] = newIDom
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if int(a) >= nBlocks || int(b) >= nBlocks {
			return false
		}
		ra, rb := rpoIdx[a], rpoIdx[b]
		if ra < 0 || rb < 0 || ra > rb {
			return false
		}
		cur := b
		for rpoIdx[cur] > ra {
			d := idom[cur]
			if d < 0 || d >= nBlocks || uint16(d) == cur {
				return false
			}
			cur = uint16(d)
		}
		return cur == a
	}

	inLoop := irArenaMake[uint32](f.tmpArena, nBlocks)
	var epoch uint32
	transformed := false

	// Snapshot current loop headers so new blocks added during transform are skipped.
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)

	for _, hdrID := range rpoSnap {
		if len(f.blocks) >= railIRMaxBlocks-16 || len(f.nodes) >= railIRMaxNodes-160 {
			break
		}
		if int(hdrID) < len(doneHdr) && doneHdr[hdrID] {
			continue
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || len(hdr.phis) == 0 {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO <= 0 {
			continue
		}
		var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			if int(p) >= nBlocks {
				continue
			}
			pr := rpoIdx[p]
			if pr >= 0 && pr < hdrRPO {
				preID = p
			} else if pr >= hdrRPO {
				latchID = p
			}
		}
		if preID == railIRNoBlock || latchID == railIRNoBlock {
			continue
		}
		latch := &f.blocks[latchID]
		hasLatchBranch := false
		var condTrueLoops bool
		if latch.term == irTermBranch && latch.termCond != railIRNoVal && latch.succ0 != latch.succ1 {
			if latch.succ0 == hdrID && latch.succ1 != hdrID && latch.succ1 != railIRNoBlock {
				hasLatchBranch, condTrueLoops = true, true
			} else if latch.succ1 == hdrID && latch.succ0 != hdrID && latch.succ0 != railIRNoBlock {
				hasLatchBranch, condTrueLoops = true, false
			}
		} else if latch.term != irTermJump || latch.succ0 != hdrID {
			continue
		}

		// Collect natural loop blocks.
		epoch++
		natBlks := []uint16{hdrID}
		inLoop[hdrID] = epoch
		if latchID != hdrID {
			natBlks = append(natBlks, latchID)
			inLoop[latchID] = epoch
		}
		for qi := 1; qi < len(natBlks); qi++ {
			for _, p := range f.blocks[natBlks[qi]].preds {
				if int(p) < nBlocks && rpoIdx[p] >= hdrRPO && inLoop[p] != epoch {
					inLoop[p] = epoch
					natBlks = append(natBlks, p)
				}
			}
		}
		// Require inner loop (no nested loop headers inside) and check calls / single store.
		hasSubLoop := false
		hasBadSideEffect := false
		storeCount := 0
		var soleStoreID uint16 = railIRNoVal
		for _, bid := range natBlks {
			if bid != hdrID && f.blocks[bid].isLoopHdr {
				hasSubLoop = true
				break
			}
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
					hasBadSideEffect = true
				case irStore:
					storeCount++
					soleStoreID = nid
				}
			}
			if hasBadSideEffect || storeCount > 1 {
				break
			}
		}
		if hasSubLoop || hasBadSideEffect || storeCount != 1 {
			continue
		}
		stNd := &f.nodes[soleStoreID]
		if stNd.sub&irMemFlagMask != 0 || stNd.arg0 == railIRNoVal {
			continue
		}
		stSz := uint64(irMemSizeBytes(stNd.sub &^ irMemFlagMask))
		if stSz == 0 {
			continue
		}

		isInvariant := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes {
				return true
			}
			vn := &f.nodes[v]
			if vn.op.isConst() && vn.remat {
				return true
			}
			return vn.block != hdrID && dominates(vn.block, preID)
		}

		var ivPhi, ivInit, ivLimit uint16
		var ivInitConst0 bool
		var isSignedCmp bool
		var stInit uint16 = railIRNoVal
		var stStep uint64

		// Path A: Match counted i32 loop induction variable on latch + linear store IV.
		if hasLatchBranch {
			cID := latch.termCond
			wantTrue := condTrueLoops
			if int(cID) < nNodes && f.nodes[cID].op == irI32Eqz && f.nodes[cID].arg0 != railIRNoVal {
				cID = f.nodes[cID].arg0
				wantTrue = !wantTrue
			}
			if int(cID) < nNodes {
				cNd := &f.nodes[cID]
				if !cNd.dead && cNd.arg0 != railIRNoVal && cNd.arg1 != railIRNoVal {
					op := cNd.op
					if !wantTrue {
						op = invertIntCmpOp(op)
					}
					cmpA, cmpB := cNd.arg0, cNd.arg1
					var signedC, neC, okOp bool
					switch op {
					case irI32Ne:
						neC, okOp = true, true
					case irI32LtU:
						okOp = true
					case irI32GtU:
						cmpA, cmpB, okOp = cmpB, cmpA, true
					case irI32LtS:
						signedC, okOp = true, true
					case irI32GtS:
						cmpA, cmpB, signedC, okOp = cmpB, cmpA, true, true
					}
					if okOp {
						matchStep1Phi := func(nextV uint16) (phiID, initV uint16, ok bool) {
							if nextV == railIRNoVal || int(nextV) >= nNodes {
								return 0, 0, false
							}
							nn := &f.nodes[nextV]
							if nn.dead || nn.op != irI32Add || nn.arg0 == railIRNoVal || nn.arg1 == railIRNoVal {
								return 0, 0, false
							}
							var cand uint16 = railIRNoVal
							if int(nn.arg1) < nNodes && f.nodes[nn.arg1].op == irConstI32 && int32(f.nodes[nn.arg1].imm64) == 1 {
								cand = nn.arg0
							} else if int(nn.arg0) < nNodes && f.nodes[nn.arg0].op == irConstI32 && int32(f.nodes[nn.arg0].imm64) == 1 {
								cand = nn.arg1
							}
							if cand == railIRNoVal || int(cand) >= nNodes {
								return 0, 0, false
							}
							pn := &f.nodes[cand]
							if pn.dead || pn.op != irPhi || pn.block != hdrID || pn.typ != mtI32 {
								return 0, 0, false
							}
							pd := &f.phis[pn.arg0]
							if pd.inCount != 2 {
								return 0, 0, false
							}
							var pInit, pBack uint16 = railIRNoVal, railIRNoVal
							for k := uint16(0); k < pd.inCount; k++ {
								inp := f.phiInputs[pd.inStart+uint32(k)]
								if inp.pred == preID {
									pInit = inp.val
								} else if inp.pred == latchID {
									pBack = inp.val
								}
							}
							if pBack != nextV || pInit == railIRNoVal || !isInvariant(pInit) {
								return 0, 0, false
							}
							return cand, pInit, true
						}
						matchedIV := false
						if p, ini, ok := matchStep1Phi(cmpA); ok && isInvariant(cmpB) {
							ivPhi, ivInit, ivLimit, isSignedCmp, matchedIV = p, ini, cmpB, signedC, true
						} else if neC {
							if p, ini, ok := matchStep1Phi(cmpB); ok && isInvariant(cmpA) {
								ivPhi, ivInit, ivLimit, isSignedCmp, matchedIV = p, ini, cmpA, signedC, true
							}
						}
						if matchedIV {
							ivInitConst0 = int(ivInit) < nNodes && f.nodes[ivInit].op == irConstI32 && uint32(f.nodes[ivInit].imm64) == 0
							if isSignedCmp && (int(ivInit) >= nNodes || f.nodes[ivInit].op != irConstI32 || int32(f.nodes[ivInit].imm64) < 0) {
								matchedIV = false
							}
						}
						if matchedIV {
							stAddrNd := &f.nodes[stNd.arg0]
							if stAddrNd.op == irPhi && stAddrNd.block == hdrID && stAddrNd.typ == mtI32 {
								pd := &f.phis[stAddrNd.arg0]
								if pd.inCount == 2 {
									var pInit, pBack uint16 = railIRNoVal, railIRNoVal
									for k := uint16(0); k < pd.inCount; k++ {
										inp := f.phiInputs[pd.inStart+uint32(k)]
										if inp.pred == preID {
											pInit = inp.val
										} else if inp.pred == latchID {
											pBack = inp.val
										}
									}
									if pInit != railIRNoVal && pBack != railIRNoVal && isInvariant(pInit) && int(pBack) < nNodes {
										bn := &f.nodes[pBack]
										if !bn.dead && bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
											if bn.arg0 == stNd.arg0 && int(bn.arg1) < nNodes && f.nodes[bn.arg1].op == irConstI32 {
												c := int32(f.nodes[bn.arg1].imm64)
												if c > 0 && c <= 4096 {
													stInit, stStep = pInit, uint64(c)
												}
											} else if bn.arg1 == stNd.arg0 && int(bn.arg0) < nNodes && f.nodes[bn.arg0].op == irConstI32 {
												c := int32(f.nodes[bn.arg0].imm64)
												if c > 0 && c <= 4096 {
													stInit, stStep = pInit, uint64(c)
												}
											}
										}
									}
								}
							} else if ivInitConst0 && stAddrNd.op == irI32Add && stAddrNd.arg0 != railIRNoVal && stAddrNd.arg1 != railIRNoVal {
								matchScaledIV := func(scaled uint16) (uint64, bool) {
									if int(scaled) >= nNodes {
										return 0, false
									}
									sn := &f.nodes[scaled]
									if sn.dead {
										return 0, false
									}
									if scaled == ivPhi {
										return 1, true
									}
									if sn.op == irI32Shl && sn.arg0 == ivPhi && sn.arg1 != railIRNoVal && int(sn.arg1) < nNodes && f.nodes[sn.arg1].op == irConstI32 {
										sh := uint32(f.nodes[sn.arg1].imm64) & 31
										if sh <= 12 {
											return uint64(1) << sh, true
										}
									}
									if sn.op == irI32Mul && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal {
										if sn.arg0 == ivPhi && int(sn.arg1) < nNodes && f.nodes[sn.arg1].op == irConstI32 {
											c := int32(f.nodes[sn.arg1].imm64)
											if c > 0 && c <= 4096 {
												return uint64(c), true
											}
										} else if sn.arg1 == ivPhi && int(sn.arg0) < nNodes && f.nodes[sn.arg0].op == irConstI32 {
											c := int32(f.nodes[sn.arg0].imm64)
											if c > 0 && c <= 4096 {
												return uint64(c), true
											}
										}
									}
									return 0, false
								}
								if step, ok := matchScaledIV(stAddrNd.arg1); ok && isInvariant(stAddrNd.arg0) {
									stInit, stStep = stAddrNd.arg0, step
								} else if step, ok := matchScaledIV(stAddrNd.arg0); ok && isInvariant(stAddrNd.arg1) {
									stInit, stStep = stAddrNd.arg1, step
								}
							}
						}
					}
				}
			}
		}

		// Path B: Bounds-checked slice store `stAddr = arrBase + (idx << sh)` (or `idx * elemSz`)
		// where a dominating branch inside the loop proves `idx <u invLen` (with invariant
		// arrBase & invLen). Works for forward, backward, strided, or indirect writes!
		if stInit == railIRNoVal {
			stAddrNd := &f.nodes[stNd.arg0]
			if stAddrNd.op == irI32Add && stAddrNd.arg0 != railIRNoVal && stAddrNd.arg1 != railIRNoVal {
				unwrapScaledIdx := func(v uint16) (idx uint16, step uint64, ok bool) {
					if int(v) >= nNodes {
						return 0, 0, false
					}
					vn := &f.nodes[v]
					if vn.dead {
						return 0, 0, false
					}
					if vn.op == irI32Shl && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal && int(vn.arg1) < nNodes && f.nodes[vn.arg1].op == irConstI32 {
						sh := uint32(f.nodes[vn.arg1].imm64) & 31
						if sh <= 12 {
							return vn.arg0, uint64(1) << sh, true
						}
					}
					if vn.op == irI32Mul && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
						if int(vn.arg1) < nNodes && f.nodes[vn.arg1].op == irConstI32 {
							c := int32(f.nodes[vn.arg1].imm64)
							if c > 0 && c <= 4096 {
								return vn.arg0, uint64(c), true
							}
						}
						if int(vn.arg0) < nNodes && f.nodes[vn.arg0].op == irConstI32 {
							c := int32(f.nodes[vn.arg0].imm64)
							if c > 0 && c <= 4096 {
								return vn.arg1, uint64(c), true
							}
						}
					}
					return v, 1, true
				}
				var arrBase, idxVal uint16 = railIRNoVal, railIRNoVal
				var elemStep uint64
				if isInvariant(stAddrNd.arg0) {
					if iv, st, ok := unwrapScaledIdx(stAddrNd.arg1); ok {
						arrBase, idxVal, elemStep = stAddrNd.arg0, iv, st
					}
				} else if isInvariant(stAddrNd.arg1) {
					if iv, st, ok := unwrapScaledIdx(stAddrNd.arg0); ok {
						arrBase, idxVal, elemStep = stAddrNd.arg1, iv, st
					}
				}
				if arrBase != railIRNoVal && idxVal != railIRNoVal {
					// Walk dominator chain from stNd.block up to hdrID looking for `idxVal <u invLen`.
					cur := stNd.block
					for hops := 0; hops < 64 && cur != hdrID; hops++ {
						d := idom[cur]
						if d < 0 || d >= nBlocks || uint16(d) == cur {
							break
						}
						pBlk := uint16(d)
						if inLoop[pBlk] != epoch {
							break
						}
						pb := &f.blocks[pBlk]
						if len(f.blocks[cur].preds) == 1 && f.blocks[cur].preds[0] == pBlk &&
							pb.term == irTermBranch && pb.termCond != railIRNoVal && pb.succ0 != pb.succ1 {
							tc := pb.termCond
							wTrue := cur == pb.succ0
							if int(tc) < nNodes && f.nodes[tc].op == irI32Eqz && f.nodes[tc].arg0 != railIRNoVal {
								tc = f.nodes[tc].arg0
								wTrue = !wTrue
							}
							if int(tc) < nNodes {
								tn := &f.nodes[tc]
								if !tn.dead && tn.arg0 != railIRNoVal && tn.arg1 != railIRNoVal {
									op := tn.op
									if !wTrue {
										op = invertIntCmpOp(op)
									}
									if op == irI32LtU && tn.arg0 == idxVal && isInvariant(tn.arg1) {
										stInit, stStep, ivLimit, ivInitConst0, isSignedCmp = arrBase, elemStep, tn.arg1, true, false
										break
									}
									if op == irI32GtU && tn.arg1 == idxVal && isInvariant(tn.arg0) {
										stInit, stStep, ivLimit, ivInitConst0, isSignedCmp = arrBase, elemStep, tn.arg0, true, false
										break
									}
								}
							}
						}
						cur = pBlk
					}
				}
			}
		}
		if stInit == railIRNoVal || stStep == 0 {
			continue
		}

		// Sort natBlks in RPO order so DAG topological order is guaranteed.
		for i := 1; i < len(natBlks); i++ {
			b := natBlks[i]
			rb := rpoIdx[b]
			j := i - 1
			for j >= 0 && rpoIdx[natBlks[j]] > rb {
				natBlks[j+1] = natBlks[j]
				j--
			}
			natBlks[j+1] = b
		}

		// Helper: check whether an invariant load is guaranteed never to trap OOB
		// (already accessed in a dominating pre-loop block, or constant in-bounds).
		loadSafeToSpeculate := func(ld *irNode) bool {
			if ld.sub&irMemFlagMask != 0 || ld.arg0 == railIRNoVal {
				return false
			}
			ldSz := uint32(irMemSizeBytes(ld.sub &^ irMemFlagMask))
			if memMinBytes > 0 && int(ld.arg0) < nNodes && f.nodes[ld.arg0].op == irConstI32 {
				if uint64(uint32(f.nodes[ld.arg0].imm64))+uint64(ld.imm32)+uint64(ldSz) <= memMinBytes {
					return true
				}
			}
			cur := int(preID)
			for hops := 0; hops < 256 && cur >= 0; hops++ {
				cb := &f.blocks[cur]
				for _, pid := range cb.nodes {
					pn := &f.nodes[pid]
					if pn.dead || (pn.op != irLoad && pn.op != irStore) || pn.sub&irMemFlagMask != 0 {
						continue
					}
					if pn.arg0 == ld.arg0 && pn.imm32 == ld.imm32 && uint32(irMemSizeBytes(pn.sub&^irMemFlagMask)) >= ldSz {
						return true
					}
				}
				next := idom[cur]
				if next == cur || next < 0 {
					break
				}
				cur = next
			}
			return false
		}

		// Collect candidate alias-blocked invariant loads grouped by invariant base ptr.
		// Loads in hdrID before any side-effect/trap are unconditionally executed on iter 0;
		// loads elsewhere in L must be loadSafeToSpeculate (non-trapping).
		type baseGroup struct {
			base   uint16
			minOff uint64
			maxEnd uint64
			loads  []uint16
		}
		var groups []baseGroup
		for _, bid := range natBlks {
			sawTrapInHdr := false
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irLoad && nd.sub&irMemFlagMask == 0 && nd.arg0 != railIRNoVal && isInvariant(nd.arg0) {
					safe := (hasLatchBranch && bid == hdrID && !sawTrapInHdr) || loadSafeToSpeculate(nd)
					if safe {
						sz := uint64(irMemSizeBytes(nd.sub &^ irMemFlagMask))
						lo := uint64(nd.imm32)
						hi := lo + sz
						found := false
						for gi := range groups {
							if groups[gi].base == nd.arg0 {
								if lo < groups[gi].minOff {
									groups[gi].minOff = lo
								}
								if hi > groups[gi].maxEnd {
									groups[gi].maxEnd = hi
								}
								groups[gi].loads = append(groups[gi].loads, nid)
								found = true
								break
							}
						}
						if !found && len(groups) < 8 {
							groups = append(groups, baseGroup{
								base:   nd.arg0,
								minOff: lo,
								maxEnd: hi,
								loads:  []uint16{nid},
							})
						}
					}
				}
				if bid == hdrID && !nd.op.isPure() {
					sawTrapInHdr = true
				}
			}
		}
		if len(groups) == 0 {
			continue
		}

		// Pick the most profitable invariant base group (must span <= 4096B and feed
		// expensive pure ops like FP div/sqrt, or have >= 4 invariant loads).
		bestGI := -1
		bestScore := 0
		var bestDagList []uint16
		var bestFrontier []uint16
		dagInv := irArenaMake[bool](f.tmpArena, nNodes)
		for gi := range groups {
			g := &groups[gi]
			if g.maxEnd-g.minOff > 4096 {
				continue
			}
			for i := range dagInv {
				dagInv[i] = false
			}
			for _, lid := range g.loads {
				dagInv[lid] = true
			}
			var dagList []uint16
			nExpensive := 0
			for _, bid := range natBlks {
				for _, nid := range f.blocks[bid].nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					if dagInv[nid] {
						dagList = append(dagList, nid)
						continue
					}
					if !nd.op.isPure() || nd.op == irPhi || nd.op == irParam || nd.op.isConst() {
						continue
					}
					args, nA, extra := f.nodeArgs(nd)
					if len(extra) > 0 {
						continue
					}
					allInvOrDag := true
					usesDag := false
					for k := 0; k < nA; k++ {
						a := args[k]
						if a == railIRNoVal {
							continue
						}
						if int(a) < nNodes && dagInv[a] {
							usesDag = true
						} else if !isInvariant(a) {
							allInvOrDag = false
							break
						}
					}
					if allInvOrDag && usesDag {
						dagInv[nid] = true
						dagList = append(dagList, nid)
						switch nd.op {
						case irF64Div, irF32Div, irF64Sqrt, irF32Sqrt:
							nExpensive++
						}
					}
				}
			}
			if nExpensive == 0 && len(g.loads) < 4 {
				continue
			}
			// Never split a 1-block branchless loop (which simd_map / unrollCountedLoops
			// can vectorize or unroll cleanly) unless hoisting eliminates >= 2 expensive ops.
			if len(natBlks) == 1 && nExpensive < 2 {
				continue
			}
			if len(dagList) > 64 {
				continue
			}
			// Compute frontier: nodes in dagList that are used outside dagInv.
			isFront := irArenaMake[bool](f.tmpArena, nNodes)
			var frontier []uint16
			markFront := func(v uint16) {
				if v != railIRNoVal && int(v) < nNodes && dagInv[v] && !isFront[v] {
					isFront[v] = true
					frontier = append(frontier, v)
				}
			}
			for _, bid := range f.rpo {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					markFront(b.termCond)
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || (int(nid) < nNodes && dagInv[nid]) || nd.op == irPhi {
						continue
					}
					args, nA, extra := f.nodeArgs(nd)
					for k := 0; k < nA; k++ {
						markFront(args[k])
					}
					for _, a := range extra {
						markFront(a)
					}
				}
				for _, pnid := range b.phis {
					pnd := &f.nodes[pnid]
					if pnd.dead || pnd.op != irPhi {
						continue
					}
					pd := &f.phis[pnd.arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						markFront(f.phiInputs[pd.inStart+uint32(k)].val)
					}
				}
			}
			if len(frontier) == 0 || len(frontier) > 12 {
				continue
			}
			score := nExpensive*16 + len(g.loads)*2
			if score > bestScore {
				bestScore = score
				bestGI = gi
				bestDagList = dagList
				bestFrontier = frontier
			}
		}
		if bestGI < 0 {
			continue
		}
		g := &groups[bestGI]

		// Mark the winning dagInv set.
		for i := range dagInv {
			dagInv[i] = false
		}
		for _, nid := range bestDagList {
			dagInv[nid] = true
		}

		// Ensure node/block headroom before mutating IR.
		needNodes := 32 + len(bestDagList)*2 + len(bestFrontier)*3
		if len(f.blocks)+5 >= railIRMaxBlocks || len(f.nodes)+needNodes >= railIRMaxNodes {
			continue
		}

		// Allocate the 5 new blocks:
		//   preID -> guardBlk -> {fastPreBlk -> mergePreBlk, mergePreBlk} -> hdrID
		//   hdrID (phis only) -> {contHdrBlk, slowDagBlk -> contHdrBlk}
		guardBlkID := uint16(len(f.blocks))
		fastPreBlkID := guardBlkID + 1
		mergePreBlkID := guardBlkID + 2
		slowDagBlkID := guardBlkID + 3
		contHdrBlkID := guardBlkID + 4
		preLoopDepth := hdr.loopDepth
		if preLoopDepth > 0 {
			preLoopDepth--
		}
		f.blocks = append(f.blocks,
			irBlock{id: guardBlkID, preds: []uint16{preID}, loopDepth: preLoopDepth, loopEndBlk: railIRNoBlock},
			irBlock{id: fastPreBlkID, preds: []uint16{guardBlkID}, loopDepth: preLoopDepth, loopEndBlk: railIRNoBlock},
			irBlock{id: mergePreBlkID, preds: []uint16{fastPreBlkID, guardBlkID}, loopDepth: preLoopDepth, loopEndBlk: railIRNoBlock},
			irBlock{id: slowDagBlkID, preds: []uint16{hdrID}, loopDepth: hdr.loopDepth, loopEndBlk: railIRNoBlock},
			irBlock{id: contHdrBlkID, preds: []uint16{hdrID, slowDagBlkID}, loopDepth: hdr.loopDepth, loopEndBlk: railIRNoBlock},
		)

		addNode := func(blk uint16, nd irNode) uint16 {
			id := uint16(len(f.nodes))
			nd.block = blk
			nd.physReg = regNone
			nd.homeSlot = railIRNoSlot
			f.nodes = append(f.nodes, nd)
			f.blocks[blk].nodes = append(f.blocks[blk].nodes, id)
			return id
		}
		addConstI64 := func(blk uint16, v uint64) uint16 {
			return addNode(blk, irNode{op: irConstI64, typ: mtI64, imm64: v, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
		}
		addConstI32 := func(blk uint16, v uint32) uint16 {
			return addNode(blk, irNode{op: irConstI32, typ: mtI32, imm64: uint64(v), arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
		}
		addZeroForType := func(blk uint16, t machineType) uint16 {
			switch t {
			case mtI64:
				return addConstI64(blk, 0)
			case mtF32:
				return addNode(blk, irNode{op: irConstF32, typ: mtF32, imm64: 0, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
			case mtF64:
				return addNode(blk, irNode{op: irConstF64, typ: mtF64, imm64: 0, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
			default:
				return addConstI32(blk, 0)
			}
		}

		// Build runtime 64-bit unsigned disjointness guard in guardBlkID:
		//   limitOK = (limit >u ivInit) [& (limit <u 0x80000000) if signed]
		//   nIter64 = zext64(limit) [- zext64(ivInit)]
		//   stInit64 = zext64(stInit)
		//   stLast64 = stInit64 + (nIter64 - 1) * stStep
		//   noWrap = stLast64 <=u 0xFFFFFFFF
		//   stLo64 = stInit64 + stOff
		//   stHi64 = stLast64 + (stOff + stSz)
		//   ldBase64 = zext64(g.base)
		//   ldLo64 = ldBase64 + g.minOff
		//   ldHi64 = ldBase64 + g.maxEnd
		//   disjoint = limitOK & noWrap & ((stHi64 <=u ldLo64) | (ldHi64 <=u stLo64))
		//
		// Clone any remat constant operands that were defined inside the loop.
		ensurePreVal := func(blk, v uint16) uint16 {
			if v == railIRNoVal || int(v) >= nNodes {
				return v
			}
			vn := &f.nodes[v]
			if vn.op.isConst() && (vn.block == hdrID || !dominates(vn.block, preID)) {
				return addNode(blk, irNode{op: vn.op, typ: vn.typ, imm64: vn.imm64, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: vn.remat})
			}
			return v
		}
		gLimit := ensurePreVal(guardBlkID, ivLimit)
		var gInit uint16
		if ivInitConst0 {
			gInit = addConstI32(guardBlkID, 0)
		} else {
			gInit = ensurePreVal(guardBlkID, ivInit)
		}
		gStInit := ensurePreVal(guardBlkID, stInit)
		gLdBase := ensurePreVal(guardBlkID, g.base)

		limitOK := addNode(guardBlkID, irNode{op: irI32GtU, typ: mtI32, arg0: gLimit, arg1: gInit, arg2: railIRNoVal})
		if isSignedCmp {
			cSign := addConstI32(guardBlkID, 0x8000_0000)
			nonNegLim := addNode(guardBlkID, irNode{op: irI32LtU, typ: mtI32, arg0: gLimit, arg1: cSign, arg2: railIRNoVal})
			limitOK = addNode(guardBlkID, irNode{op: irI32And, typ: mtI32, arg0: limitOK, arg1: nonNegLim, arg2: railIRNoVal})
		}
		lim64 := addNode(guardBlkID, irNode{op: irI64ExtendI32U, typ: mtI64, arg0: gLimit, arg1: railIRNoVal, arg2: railIRNoVal})
		nIter64 := lim64
		if !ivInitConst0 {
			init64 := addNode(guardBlkID, irNode{op: irI64ExtendI32U, typ: mtI64, arg0: gInit, arg1: railIRNoVal, arg2: railIRNoVal})
			nIter64 = addNode(guardBlkID, irNode{op: irI64Sub, typ: mtI64, arg0: lim64, arg1: init64, arg2: railIRNoVal})
		}
		cOne64 := addConstI64(guardBlkID, 1)
		nMinus1 := addNode(guardBlkID, irNode{op: irI64Sub, typ: mtI64, arg0: nIter64, arg1: cOne64, arg2: railIRNoVal})
		spanLast := nMinus1
		if stStep > 1 {
			if stStep&(stStep-1) == 0 {
				var sh uint64
				for (uint64(1) << sh) < stStep {
					sh++
				}
				cSh := addConstI64(guardBlkID, sh)
				spanLast = addNode(guardBlkID, irNode{op: irI64Shl, typ: mtI64, arg0: nMinus1, arg1: cSh, arg2: railIRNoVal})
			} else {
				cStep := addConstI64(guardBlkID, stStep)
				spanLast = addNode(guardBlkID, irNode{op: irI64Mul, typ: mtI64, arg0: nMinus1, arg1: cStep, arg2: railIRNoVal})
			}
		}
		stInit64 := addNode(guardBlkID, irNode{op: irI64ExtendI32U, typ: mtI64, arg0: gStInit, arg1: railIRNoVal, arg2: railIRNoVal})
		stLast64 := addNode(guardBlkID, irNode{op: irI64Add, typ: mtI64, arg0: stInit64, arg1: spanLast, arg2: railIRNoVal})
		cMaxU32 := addConstI64(guardBlkID, 0xFFFF_FFFF)
		noWrap := addNode(guardBlkID, irNode{op: irI64LeU, typ: mtI32, arg0: stLast64, arg1: cMaxU32, arg2: railIRNoVal})
		stLo64 := stInit64
		if stNd.imm32 != 0 {
			cStOff := addConstI64(guardBlkID, uint64(stNd.imm32))
			stLo64 = addNode(guardBlkID, irNode{op: irI64Add, typ: mtI64, arg0: stInit64, arg1: cStOff, arg2: railIRNoVal})
		}
		cStTail := addConstI64(guardBlkID, uint64(stNd.imm32)+stSz)
		stHi64 := addNode(guardBlkID, irNode{op: irI64Add, typ: mtI64, arg0: stLast64, arg1: cStTail, arg2: railIRNoVal})

		ldBase64 := addNode(guardBlkID, irNode{op: irI64ExtendI32U, typ: mtI64, arg0: gLdBase, arg1: railIRNoVal, arg2: railIRNoVal})
		ldLo64 := ldBase64
		if g.minOff != 0 {
			cLdMin := addConstI64(guardBlkID, g.minOff)
			ldLo64 = addNode(guardBlkID, irNode{op: irI64Add, typ: mtI64, arg0: ldBase64, arg1: cLdMin, arg2: railIRNoVal})
		}
		cLdMax := addConstI64(guardBlkID, g.maxEnd)
		ldHi64 := addNode(guardBlkID, irNode{op: irI64Add, typ: mtI64, arg0: ldBase64, arg1: cLdMax, arg2: railIRNoVal})

		stBeforeLd := addNode(guardBlkID, irNode{op: irI64LeU, typ: mtI32, arg0: stHi64, arg1: ldLo64, arg2: railIRNoVal})
		ldBeforeSt := addNode(guardBlkID, irNode{op: irI64LeU, typ: mtI32, arg0: ldHi64, arg1: stLo64, arg2: railIRNoVal})
		noOverlap := addNode(guardBlkID, irNode{op: irI32Or, typ: mtI32, arg0: stBeforeLd, arg1: ldBeforeSt, arg2: railIRNoVal})
		ok1 := addNode(guardBlkID, irNode{op: irI32And, typ: mtI32, arg0: limitOK, arg1: noWrap, arg2: railIRNoVal})
		disjointID := addNode(guardBlkID, irNode{op: irI32And, typ: mtI32, arg0: ok1, arg1: noOverlap, arg2: railIRNoVal})

		f.blocks[guardBlkID].term = irTermBranch
		f.blocks[guardBlkID].termCond = disjointID
		f.blocks[guardBlkID].succ0 = fastPreBlkID
		f.blocks[guardBlkID].succ1 = mergePreBlkID

		// Clone bestDagList into fastPreBlkID in topological order.
		fastMap := make(map[uint16]uint16, len(bestDagList))
		mapFastArg := func(a uint16) uint16 {
			if a == railIRNoVal {
				return railIRNoVal
			}
			if m, ok := fastMap[a]; ok {
				return m
			}
			return ensurePreVal(fastPreBlkID, a)
		}
		for _, origID := range bestDagList {
			orig := f.nodes[origID]
			cloned := irNode{
				op:    orig.op,
				typ:   orig.typ,
				sub:   orig.sub,
				imm32: orig.imm32,
				imm64: orig.imm64,
				arg0:  mapFastArg(orig.arg0),
				arg1:  mapFastArg(orig.arg1),
				arg2:  mapFastArg(orig.arg2),
			}
			fastMap[origID] = addNode(fastPreBlkID, cloned)
		}
		f.blocks[fastPreBlkID].term = irTermJump
		f.blocks[fastPreBlkID].succ0 = mergePreBlkID
		f.blocks[fastPreBlkID].succ1 = railIRNoBlock

		// In mergePreBlkID, create Phis for each frontier value:
		//   preVal[u] = phi(fastPreBlk: fastMap[u], guardBlk: zeroConst)
		// and jump unconditionally to hdrID.
		preVal := make([]uint16, len(bestFrontier))
		for fi, u := range bestFrontier {
			utyp := f.nodes[u].typ
			zID := addZeroForType(guardBlkID, utyp)
			// Keep guardBlkID.termCond at the end of guardBlkID.nodes if it was last.
			gb := &f.blocks[guardBlkID]
			if len(gb.nodes) >= 2 && gb.nodes[len(gb.nodes)-2] == disjointID {
				gb.nodes[len(gb.nodes)-2], gb.nodes[len(gb.nodes)-1] = gb.nodes[len(gb.nodes)-1], gb.nodes[len(gb.nodes)-2]
			}
			phiIdx := uint16(len(f.phis))
			inStart := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs,
				irPhiInput{pred: fastPreBlkID, val: fastMap[u]},
				irPhiInput{pred: guardBlkID, val: zID},
			)
			vPhi := uint16(len(f.nodes))
			f.phis = append(f.phis, irPhiDesc{valID: vPhi, block: mergePreBlkID, inStart: inStart, inCount: 2})
			f.nodes = append(f.nodes, irNode{
				op: irPhi, typ: utyp, block: mergePreBlkID, arg0: phiIdx,
				arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[mergePreBlkID].phis = append(f.blocks[mergePreBlkID].phis, vPhi)
			preVal[fi] = vPhi
		}
		f.blocks[mergePreBlkID].term = irTermJump
		f.blocks[mergePreBlkID].succ0 = hdrID
		f.blocks[mergePreBlkID].succ1 = railIRNoBlock

		// Rewire preID -> hdrID edge to preID -> guardBlkID.
		pb := &f.blocks[preID]
		if pb.succ0 == hdrID {
			pb.succ0 = guardBlkID
		}
		if pb.succ1 == hdrID {
			pb.succ1 = guardBlkID
		}
		if pb.term == irTermBrTable {
			for k := uint32(0); k < pb.tableCount; k++ {
				if f.tableTargets[pb.tableStart+k] == hdrID {
					f.tableTargets[pb.tableStart+k] = guardBlkID
				}
			}
		}
		// Update hdrID's preheader pred and Phi inputs from preID -> mergePreBlkID.
		hdr = &f.blocks[hdrID]
		for pi := range hdr.preds {
			if hdr.preds[pi] == preID {
				hdr.preds[pi] = mergePreBlkID
			}
		}
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if f.phiInputs[pd.inStart+uint32(k)].pred == preID {
					f.phiInputs[pd.inStart+uint32(k)].pred = mergePreBlkID
				}
			}
		}

		// Remove dagInv nodes from their original blocks in L and move them into slowDagBlkID.
		for _, bid := range natBlks {
			b := &f.blocks[bid]
			kept := b.nodes[:0]
			for _, nid := range b.nodes {
				if int(nid) < nNodes && dagInv[nid] {
					continue
				}
				kept = append(kept, nid)
			}
			b.nodes = kept
		}
		slowNodes := make([]uint16, 0, len(bestDagList))
		for _, nid := range bestDagList {
			// Ensure any in-loop remat constant operand is cloned into slowDagBlkID so it dominates slowDagBlkID.
			nd := &f.nodes[nid]
			ensureSlowArg := func(a uint16) uint16 {
				if a == railIRNoVal || int(a) >= nNodes || dagInv[a] {
					return a
				}
				an := &f.nodes[a]
				if an.op.isConst() && (an.block == hdrID || !dominates(an.block, preID)) {
					cid := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: an.op, typ: an.typ, imm64: an.imm64, block: slowDagBlkID,
						arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
						remat: an.remat, physReg: regNone, homeSlot: railIRNoSlot,
					})
					slowNodes = append(slowNodes, cid)
					return cid
				}
				return a
			}
			a0 := ensureSlowArg(nd.arg0)
			a1 := ensureSlowArg(nd.arg1)
			a2 := ensureSlowArg(nd.arg2)
			nd = &f.nodes[nid]
			nd.arg0, nd.arg1, nd.arg2 = a0, a1, a2
			nd.block = slowDagBlkID
			slowNodes = append(slowNodes, nid)
		}
		f.blocks[slowDagBlkID].nodes = slowNodes
		f.blocks[slowDagBlkID].term = irTermJump
		f.blocks[slowDagBlkID].succ0 = contHdrBlkID
		f.blocks[slowDagBlkID].succ1 = railIRNoBlock

		// Split hdrID right after its Phis:
		//   hdrID keeps Phis + branches on disjointID -> contHdrBlkID / slowDagBlkID.
		//   contHdrBlkID gets hdrID's remaining nodes + original terminator + frontier merge Phis.
		hdr = &f.blocks[hdrID]
		cont := &f.blocks[contHdrBlkID]
		cont.nodes = hdr.nodes
		for _, nid := range cont.nodes {
			f.nodes[nid].block = contHdrBlkID
		}
		cont.term = hdr.term
		cont.termCond = hdr.termCond
		cont.termOvf = hdr.termOvf
		cont.succ0 = hdr.succ0
		cont.succ1 = hdr.succ1
		cont.tableStart = hdr.tableStart
		cont.tableCount = hdr.tableCount

		hdr.nodes = nil
		hdr.term = irTermBranch
		hdr.termCond = disjointID
		hdr.termOvf = false
		hdr.succ0 = contHdrBlkID
		hdr.succ1 = slowDagBlkID
		hdr.tableStart = 0
		hdr.tableCount = 0

		// Update predecessors & phi inputs of cont's original successors from hdrID -> contHdrBlkID.
		updateSuccPred := func(s uint16) {
			if s == railIRNoBlock || int(s) >= len(f.blocks) {
				return
			}
			sb := &f.blocks[s]
			for pi := range sb.preds {
				if sb.preds[pi] == hdrID {
					sb.preds[pi] = contHdrBlkID
				}
			}
			for _, pnid := range sb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if f.phiInputs[pd.inStart+uint32(k)].pred == hdrID {
						f.phiInputs[pd.inStart+uint32(k)].pred = contHdrBlkID
					}
				}
			}
		}
		switch cont.term {
		case irTermJump:
			updateSuccPred(cont.succ0)
		case irTermBranch:
			updateSuccPred(cont.succ0)
			if cont.succ1 != cont.succ0 {
				updateSuccPred(cont.succ1)
			}
		case irTermBrTable:
			updateSuccPred(cont.succ0)
			for k := uint32(0); k < cont.tableCount; k++ {
				updateSuccPred(f.tableTargets[cont.tableStart+k])
			}
		}
		for bi := range f.blocks {
			if f.blocks[bi].loopEndBlk == hdrID {
				f.blocks[bi].loopEndBlk = contHdrBlkID
			}
		}

		// Create frontier merge Phis in contHdrBlkID and remap all non-dagInv uses.
		frontRemap := make(map[uint16]uint16, len(bestFrontier))
		for fi, u := range bestFrontier {
			utyp := f.nodes[u].typ
			phiIdx := uint16(len(f.phis))
			inStart := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs,
				irPhiInput{pred: hdrID, val: preVal[fi]},
				irPhiInput{pred: slowDagBlkID, val: u},
			)
			vPhi := uint16(len(f.nodes))
			f.phis = append(f.phis, irPhiDesc{valID: vPhi, block: contHdrBlkID, inStart: inStart, inCount: 2})
			f.nodes = append(f.nodes, irNode{
				op: irPhi, typ: utyp, block: contHdrBlkID, arg0: phiIdx,
				arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[contHdrBlkID].phis = append(f.blocks[contHdrBlkID].phis, vPhi)
			frontRemap[u] = vPhi
		}
		remapFn := func(v uint16) uint16 {
			if nv, ok := frontRemap[v]; ok {
				return nv
			}
			return v
		}
		for bi := range f.blocks {
			if uint16(bi) == slowDagBlkID || uint16(bi) == fastPreBlkID || uint16(bi) == mergePreBlkID || uint16(bi) == guardBlkID {
				continue
			}
			b := &f.blocks[bi]
			if b.termCond != railIRNoVal {
				b.termCond = remapFn(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || (int(nid) < nNodes && dagInv[nid]) {
					continue
				}
				f.remapNodeArgs(nd, remapFn)
			}
			if uint16(bi) == contHdrBlkID {
				continue
			}
			for _, pnid := range b.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := &f.phiInputs[pd.inStart+uint32(k)]
					inp.val = remapFn(inp.val)
				}
			}
		}

		if int(hdrID) < len(doneHdr) {
			doneHdr[hdrID] = true
		}
		transformed = true
		break
	}
	if transformed {
		f.computeRPO()
		f.runDCE()
	}
	return transformed
}

// sinkExpensiveSelectsToBranch converts loop-body `select(expVal, cheapVal, cond)`
// patterns whose selected arm depends on an expensive single-use FP divide or
// sqrt (`irF32Div`/`irF64Div`/`irF32Sqrt`/`irF64Sqrt`) into a guarded diamond:
//
//	bid:      if (cond) goto expBlk else mergeBlk
//	expBlk:   <pure backward slice of expVal(s)> ; goto mergeBlk
//	mergeBlk: res = phi(expBlk: expVal, bid: cheapVal)
//
// When multiple selects in the same block share the same `cond` (e.g., Lennard-Jones
// cutoff mask guarding `1/r^2`, potential, and force), intermediate selects whose
// only uses are inside the guarded slice are absorbed so the entire gated computation
// skips execution when `cond` is false. Pure ops only -> 100% IEEE-754 & trap exact.
func (f *irFunc) sinkExpensiveSelectsToBranch() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 || len(f.blocks) >= railIRMaxBlocks-16 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	isExpFP := func(op irOp) bool {
		switch op {
		case irF32Div, irF64Div, irF32Sqrt, irF64Sqrt:
			return true
		}
		return false
	}
	// Quick pre-check: any loop block with both an irSelect and an expensive FP op?
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || len(b.nodes) < 3 {
			continue
		}
		hasSel, hasExp := false, false
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irSelect {
				hasSel = true
			} else if isExpFP(nd.op) {
				hasExp = true
			}
		}
		if hasSel && hasExp {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	changedAny := false
	for round := 0; round < 16; round++ {
		if len(f.blocks) >= railIRMaxBlocks-8 || len(f.nodes) >= railIRMaxNodes-32 {
			break
		}
		nNodes := len(f.nodes)
		mark := f.tmpArena.Mark()
		uses := irArenaMake[int32](f.tmpArena, nNodes)
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
				uses[b.termCond]++
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op == irPhi {
					continue
				}
				args, nA, extra := f.nodeArgs(nd)
				for k := 0; k < nA; k++ {
					if args[k] != railIRNoVal && int(args[k]) < nNodes {
						uses[args[k]]++
					}
				}
				for _, a := range extra {
					if a != railIRNoVal && int(a) < nNodes {
						uses[a]++
					}
				}
			}
			for _, pnid := range b.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					v := f.phiInputs[pd.inStart+uint32(k)].val
					if v != railIRNoVal && int(v) < nNodes {
						uses[v]++
					}
				}
			}
		}

		didSplit := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.loopDepth == 0 || len(b.nodes) < 3 {
				continue
			}
			type candPlan struct {
				condID      uint16
				expIsTrue   bool
				lastSelIdx  int
				selSet      map[uint16]bool
				absorbedSel map[uint16]bool
				inS         map[uint16]bool
				survSels    []uint16
				preNodes    []uint16
				expNodes    []uint16
				postNodes   []uint16
			}
			var best *candPlan
			type condKey struct {
				cond uint16
				pol  bool
			}
			tried := make(map[condKey]bool, 8)

			for si := 0; si < len(b.nodes); si++ {
				s0ID := b.nodes[si]
				s0 := &f.nodes[s0ID]
				if s0.dead || s0.op != irSelect || s0.arg0 == railIRNoVal || s0.arg1 == railIRNoVal || s0.arg2 == railIRNoVal || s0.arg0 == s0.arg1 {
					continue
				}
				condID := s0.arg2
				for _, expIsTrue := range [2]bool{true, false} {
					ck := condKey{cond: condID, pol: expIsTrue}
					if tried[ck] {
						continue
					}
					expRoot := s0.arg0
					if !expIsTrue {
						expRoot = s0.arg1
					}
					if int(expRoot) >= nNodes || f.nodes[expRoot].block != bid || uses[expRoot] != 1 {
						continue
					}
					en := &f.nodes[expRoot]
					if en.dead || !en.op.isPure() || en.op == irPhi || en.op == irParam || en.op.isConst() {
						continue
					}
					// Quick check: does expRoot's single-use pure slice in bid contain div/sqrt?
					hasExp := isExpFP(en.op)
					if !hasExp {
						var st [16]uint16
						sp := 1
						st[0] = expRoot
						for sp > 0 && !hasExp {
							sp--
							cur := &f.nodes[st[sp]]
							args, nA, _ := f.nodeArgs(cur)
							for k := 0; k < nA; k++ {
								a := args[k]
								if a == railIRNoVal || int(a) >= nNodes || f.nodes[a].block != bid || uses[a] != 1 {
									continue
								}
								an := &f.nodes[a]
								if an.dead || !an.op.isPure() || an.op == irPhi || an.op == irParam || an.op.isConst() {
									continue
								}
								if isExpFP(an.op) {
									hasExp = true
									break
								}
								if sp < len(st) {
									st[sp] = a
									sp++
								}
							}
						}
					}
					if !hasExp {
						continue
					}
					tried[ck] = true

					// Collect all selects in b.nodes[si:] sharing (condID, expIsTrue), stopping
					// only if an impure op transitively depends on an already-collected select
					// (since moving an impure op into postNodes past later impure ops is illegal).
					var selIDs []uint16
					var selPos []int
					selSet := make(map[uint16]bool, 4)
					depOnSel := make(map[uint16]bool, 16)
					for j := si; j < len(b.nodes); j++ {
						nid := b.nodes[j]
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						isSameSel := nd.op == irSelect && nd.arg2 == condID && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg0 != nd.arg1
						if isSameSel {
							ch := nd.arg1
							if !expIsTrue {
								ch = nd.arg0
							}
							if !depOnSel[ch] && !selSet[ch] {
								selIDs = append(selIDs, nid)
								selPos = append(selPos, j)
								selSet[nid] = true
								continue
							}
						}
						args, nA, extra := f.nodeArgs(nd)
						deps := false
						for k := 0; k < nA; k++ {
							if selSet[args[k]] || depOnSel[args[k]] {
								deps = true
								break
							}
						}
						if !deps {
							for _, a := range extra {
								if selSet[a] || depOnSel[a] {
									deps = true
									break
								}
							}
						}
						if deps {
							if !nd.op.isPure() {
								break
							}
							depOnSel[nid] = true
						}
					}
					if len(selIDs) == 0 {
						continue
					}
					lastSelIdx := selPos[len(selPos)-1]
					if best != nil && lastSelIdx <= best.lastSelIdx {
						continue
					}

					// Compute closed set `inS` of pure nodes in b.nodes[:lastSelIdx+1]
					// whose EVERY use in the function is inside `inS` or is the expArm of selIDs.
					// Also absorb intermediate selects in selIDs whose every use is inside `inS`/expArm.
					inS := make(map[uint16]bool, 24)
					absorbedSel := make(map[uint16]bool, 4)
					sUseCnt := make(map[uint16]int32, 32)
					for _, sid := range selIDs {
						sn := &f.nodes[sid]
						ea := sn.arg0
						if !expIsTrue {
							ea = sn.arg1
						}
						if ea != railIRNoVal {
							sUseCnt[ea]++
						}
					}
					cheapBlocked := make(map[uint16]bool, 8)
					cheapBlocked[condID] = true
					for _, sid := range selIDs {
						sn := &f.nodes[sid]
						ch := sn.arg1
						if !expIsTrue {
							ch = sn.arg0
						}
						cheapBlocked[ch] = true
					}
					for idx := lastSelIdx; idx >= 0; idx-- {
						nid := b.nodes[idx]
						nd := &f.nodes[nid]
						if nd.dead || cheapBlocked[nid] {
							continue
						}
						if selSet[nid] {
							if sUseCnt[nid] > 0 && sUseCnt[nid] == uses[nid] {
								absorbedSel[nid] = true
							}
							continue
						}
						if !nd.op.isPure() || nd.op == irPhi || nd.op == irParam || nd.op.isConst() {
							continue
						}
						if sUseCnt[nid] > 0 && sUseCnt[nid] == uses[nid] {
							inS[nid] = true
							args, nA, _ := f.nodeArgs(nd)
							for k := 0; k < nA; k++ {
								if args[k] != railIRNoVal {
									sUseCnt[args[k]]++
								}
							}
						}
					}

					sinkExpCount := 0
					for nid := range inS {
						if isExpFP(f.nodes[nid].op) {
							sinkExpCount++
						}
					}
					var survSels []uint16
					for _, sid := range selIDs {
						if !absorbedSel[sid] {
							survSels = append(survSels, sid)
						}
					}
					if sinkExpCount == 0 || len(survSels) == 0 {
						continue
					}

					resolveSel := func(v uint16) uint16 {
						for steps := 0; steps < 16 && selSet[v]; steps++ {
							sn := &f.nodes[v]
							if expIsTrue {
								v = sn.arg0
							} else {
								v = sn.arg1
							}
						}
						return v
					}

					// Partition b.nodes into preNodes, expNodes, postNodes while verifying
					// strict SSA dominance and side-effect ordering.
					// Pure nodes in b.nodes[:lastSelIdx+1] that depend on surviving selects
					// (e.g. `acc += select(...)` between two selects) safely move to postNodes.
					inPost := make(map[uint16]bool, 16)
					preNodes := make([]uint16, 0, len(b.nodes))
					expNodes := make([]uint16, 0, len(inS))
					postNodes := make([]uint16, 0, len(b.nodes)-lastSelIdx)
					badOrder := false
					for idx, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						if idx > lastSelIdx {
							inPost[nid] = true
							postNodes = append(postNodes, nid)
							continue
						}
						if selSet[nid] {
							continue
						}
						if inS[nid] {
							args, nA, _ := f.nodeArgs(nd)
							for k := 0; k < nA; k++ {
								ra := resolveSel(args[k])
								if selSet[ra] || inPost[ra] {
									badOrder = true
									break
								}
							}
							if badOrder {
								break
							}
							expNodes = append(expNodes, nid)
							continue
						}
						args, nA, extra := f.nodeArgs(nd)
						usesPostOrSel := false
						for k := 0; k < nA; k++ {
							a := args[k]
							if inS[a] || absorbedSel[a] {
								badOrder = true
								break
							}
							if selSet[a] || inPost[a] {
								usesPostOrSel = true
							}
						}
						if !badOrder {
							for _, a := range extra {
								if inS[a] || absorbedSel[a] {
									badOrder = true
									break
								}
								if selSet[a] || inPost[a] {
									usesPostOrSel = true
								}
							}
						}
						if badOrder {
							break
						}
						if usesPostOrSel {
							if !nd.op.isPure() {
								badOrder = true
								break
							}
							inPost[nid] = true
							postNodes = append(postNodes, nid)
						} else {
							preNodes = append(preNodes, nid)
						}
					}
					if badOrder || inPost[condID] || selSet[condID] || inS[condID] {
						continue
					}
					for _, sid := range survSels {
						sn := &f.nodes[sid]
						expA, cheapA := sn.arg0, sn.arg1
						if !expIsTrue {
							expA, cheapA = sn.arg1, sn.arg0
						}
						expA = resolveSel(expA)
						if selSet[expA] || inPost[expA] || selSet[cheapA] || inS[cheapA] || inPost[cheapA] {
							badOrder = true
							break
						}
					}
					if badOrder {
						continue
					}

					best = &candPlan{
						condID:      condID,
						expIsTrue:   expIsTrue,
						lastSelIdx:  lastSelIdx,
						selSet:      selSet,
						absorbedSel: absorbedSel,
						inS:         inS,
						survSels:    survSels,
						preNodes:    preNodes,
						expNodes:    expNodes,
						postNodes:   postNodes,
					}
				}
			}
			if best == nil {
				continue
			}

			resolveSel := func(v uint16) uint16 {
				for steps := 0; steps < 16 && best.selSet[v]; steps++ {
					sn := &f.nodes[v]
					if best.expIsTrue {
						v = sn.arg0
					} else {
						v = sn.arg1
					}
				}
				return v
			}

			// Split bid into:
			//   bid:      preNodes ; if (cond) goto expBlk/mergeBlk
			//   expBlk:   expNodes ; goto mergeBlk
			//   mergeBlk: survSels Phis + postNodes + orig terminator
			expBlkID := uint16(len(f.blocks))
			mergeBlkID := expBlkID + 1
			f.blocks = append(f.blocks,
				irBlock{id: expBlkID, preds: []uint16{bid}, loopDepth: b.loopDepth, loopEndBlk: railIRNoBlock},
				irBlock{id: mergeBlkID, preds: []uint16{bid, expBlkID}, loopDepth: b.loopDepth, loopEndBlk: railIRNoBlock},
			)
			b = &f.blocks[bid]

			for sid := range best.absorbedSel {
				f.nodes[sid].dead = true
			}
			for _, nid := range best.expNodes {
				nd := &f.nodes[nid]
				f.remapNodeArgs(nd, resolveSel)
				nd.block = expBlkID
			}
			for _, nid := range best.postNodes {
				f.nodes[nid].block = mergeBlkID
			}

			// Convert each surviving select into a Phi in mergeBlkID (reusing its ValueID!).
			for _, sid := range best.survSels {
				sn := &f.nodes[sid]
				expA, cheapA := sn.arg0, sn.arg1
				if !best.expIsTrue {
					expA, cheapA = sn.arg1, sn.arg0
				}
				expA = resolveSel(expA)
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: expBlkID, val: expA},
					irPhiInput{pred: bid, val: cheapA},
				)
				f.phis = append(f.phis, irPhiDesc{valID: sid, block: mergeBlkID, inStart: inStart, inCount: 2})
				sn.op = irPhi
				sn.block = mergeBlkID
				sn.arg0 = phiIdx
				sn.arg1 = railIRNoVal
				sn.arg2 = railIRNoVal
				f.blocks[mergeBlkID].phis = append(f.blocks[mergeBlkID].phis, sid)
			}

			// Move original terminator to mergeBlkID and wire bid -> expBlkID / mergeBlkID.
			mb := &f.blocks[mergeBlkID]
			mb.nodes = best.postNodes
			mb.term = b.term
			mb.termCond = b.termCond
			mb.termOvf = b.termOvf
			mb.succ0 = b.succ0
			mb.succ1 = b.succ1
			mb.tableStart = b.tableStart
			mb.tableCount = b.tableCount

			eb := &f.blocks[expBlkID]
			eb.nodes = best.expNodes
			eb.term = irTermJump
			eb.succ0 = mergeBlkID
			eb.succ1 = railIRNoBlock

			b.nodes = best.preNodes
			b.term = irTermBranch
			b.termCond = best.condID
			b.termOvf = false
			if best.expIsTrue {
				b.succ0 = expBlkID
				b.succ1 = mergeBlkID
			} else {
				b.succ0 = mergeBlkID
				b.succ1 = expBlkID
			}
			b.tableStart = 0
			b.tableCount = 0

			// Update successor preds & Phi inputs from bid -> mergeBlkID.
			updSucc := func(s uint16) {
				if s == railIRNoBlock || int(s) >= len(f.blocks) {
					return
				}
				sb := &f.blocks[s]
				for pi := range sb.preds {
					if sb.preds[pi] == bid {
						sb.preds[pi] = mergeBlkID
					}
				}
				for _, pnid := range sb.phis {
					if f.nodes[pnid].dead {
						continue
					}
					pd := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						if f.phiInputs[pd.inStart+uint32(k)].pred == bid {
							f.phiInputs[pd.inStart+uint32(k)].pred = mergeBlkID
						}
					}
				}
			}
			switch mb.term {
			case irTermJump:
				updSucc(mb.succ0)
			case irTermBranch:
				updSucc(mb.succ0)
				if mb.succ1 != mb.succ0 {
					updSucc(mb.succ1)
				}
			case irTermBrTable:
				updSucc(mb.succ0)
				for k := uint32(0); k < mb.tableCount; k++ {
					updSucc(f.tableTargets[mb.tableStart+k])
				}
			}
			for bi := range f.blocks {
				if f.blocks[bi].loopEndBlk == bid {
					f.blocks[bi].loopEndBlk = mergeBlkID
				}
			}

			didSplit = true
			changedAny = true
			break
		}
		f.tmpArena.Rewind(mark)
		if !didSplit {
			break
		}
		f.computeRPO()
	}
	if changedAny {
		f.runDCE()
	}
	return changedAny
}
