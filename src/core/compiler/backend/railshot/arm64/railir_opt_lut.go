// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// foldConstBrTableToLUT lowers dense constant-producing irTermBrTable switches
// (both native Wasm br_table — including nested block merge cascades — and
// if/else-if chains converted by foldSwitchChainsToBrTable) into branchless
// PC-relative irConstLUT32 lookups.
func (f *irFunc) foldConstBrTableToLUT() bool {
	if len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-4 {
		return false
	}

	constVal32 := func(v uint16) (int32, bool) {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < len(f.nodes); hops++ {
			nd := &f.nodes[v]
			if nd.dead {
				return 0, false
			}
			if nd.op == irConstI32 {
				return int32(nd.imm64), true
			}
			if nd.op == irCopy {
				v = nd.arg0
				continue
			}
			return 0, false
		}
		return 0, false
	}

	isPureNodesOnly := func(tid uint16) bool {
		tb := &f.blocks[tid]
		for _, nid := range tb.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op == irNop || nd.op == irConstI32 {
				continue
			}
			if nd.op == irCopy {
				continue
			}
			return false
		}
		return true
	}

	isPureConstBlock := func(hid, tid uint16) bool {
		if tid == railIRNoBlock || tid == hid || int(tid) >= len(f.blocks) {
			return false
		}
		tb := &f.blocks[tid]
		if len(tb.phis) != 0 || len(tb.preds) == 0 {
			return false
		}
		for _, p := range tb.preds {
			if p != hid {
				return false
			}
		}
		return isPureNodesOnly(tid)
	}

	removePred := func(bid, pred uint16) {
		ps := f.blocks[bid].preds
		out := ps[:0]
		for _, p := range ps {
			if p != pred {
				out = append(out, p)
			}
		}
		f.blocks[bid].preds = out
	}

	hasLivePhi := func(bid uint16) bool {
		for _, pid := range f.blocks[bid].phis {
			if !f.nodes[pid].dead {
				return true
			}
		}
		return false
	}

	changed := false
	for _, hid := range f.rpo {
		if len(f.nodes) >= railIRMaxNodes-4 {
			break
		}
		h := &f.blocks[hid]
		if h.term != irTermBrTable || h.tableCount < 3 || h.tableCount > 64 || h.termCond == railIRNoVal || h.succ0 == railIRNoBlock {
			continue
		}
		n := int(h.tableCount)
		defTgt := h.succ0

		// Case 1: every arm is a pure constant-returning block.
		allReturnConst := isPureConstBlock(hid, defTgt) && f.blocks[defTgt].term == irTermReturn && f.blocks[defTgt].termCond != railIRNoVal
		var defRetVal int32
		if allReturnConst {
			var ok bool
			defRetVal, ok = constVal32(f.blocks[defTgt].termCond)
			allReturnConst = ok
		}
		if allReturnConst {
			for i := 0; i < n; i++ {
				t := f.tableTargets[h.tableStart+uint32(i)]
				if !isPureConstBlock(hid, t) || f.blocks[t].term != irTermReturn || f.blocks[t].termCond == railIRNoVal {
					allReturnConst = false
					break
				}
				if _, ok := constVal32(f.blocks[t].termCond); !ok {
					allReturnConst = false
					break
				}
			}
		}
		if allReturnConst {
			start := uint32(len(f.constLUTVals))
			for i := 0; i < n; i++ {
				t := f.tableTargets[h.tableStart+uint32(i)]
				c, _ := constVal32(f.blocks[t].termCond)
				f.constLUTVals = append(f.constLUTVals, c)
			}
			f.constLUTVals = append(f.constLUTVals, defRetVal)
			lutIdx := uint32(len(f.constLUTs))
			f.constLUTs = append(f.constLUTs, irConstLUT{start: start, count: uint32(n)})

			lutID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstLUT32, typ: mtI32,
				arg0: h.termCond, arg1: railIRNoVal, arg2: railIRNoVal,
				block: hid, imm32: lutIdx,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			h.nodes = append(h.nodes, lutID)

			removePred(defTgt, hid)
			for i := 0; i < n; i++ {
				removePred(f.tableTargets[h.tableStart+uint32(i)], hid)
			}
			h.term = irTermReturn
			h.termCond = lutID
			h.succ0 = railIRNoBlock
			h.succ1 = railIRNoBlock
			h.tableStart = 0
			h.tableCount = 0
			changed = true
			continue
		}

		// Case 1b: every arm jumps (directly or via empty jump trampolines) to a
		// common merge block and either stores a constant i32 to the exact same
		// (addr, sub, imm32) or falls through empty after an unconditional
		// dominating default store in h.
		{
			followEmptyJumps := func(tid uint16) (uint16, uint16) {
				prev := hid
				for hops := 0; hops < 8 && tid != railIRNoBlock && int(tid) < len(f.blocks); hops++ {
					tb := &f.blocks[tid]
					if tb.term != irTermJump || tb.succ0 == railIRNoBlock || tb.succ0 == tid || hasLivePhi(tid) {
						break
					}
					empty := true
					for _, nid := range tb.nodes {
						if !f.nodes[nid].dead && f.nodes[nid].op != irNop {
							empty = false
							break
						}
					}
					if !empty {
						break
					}
					prev = tid
					tid = tb.succ0
				}
				return tid, prev
			}
			var mergeID uint16 = railIRNoBlock
			var stAddr uint16 = railIRNoVal
			var stSub uint8
			var stImm32 uint32
			haveStore := false
			storeOK := true
			armHasStore := make([]bool, n+1)
			armStoreVal := make([]int32, n+1)
			armStoreNID := make([]uint16, n+1)
			armBlks := make([]uint16, n+1)
			armMergePred := make([]uint16, n+1)
			for i := 0; i <= n; i++ {
				t := defTgt
				if i < n {
					t = f.tableTargets[h.tableStart+uint32(i)]
				}
				armBlks[i] = t
			}
			// Determine candidate mergeID by following empty jump chains from each store arm.
			for i := 0; i <= n; i++ {
				t := armBlks[i]
				if t == railIRNoBlock || t == hid || int(t) >= len(f.blocks) {
					storeOK = false
					break
				}
				tb := &f.blocks[t]
				if len(tb.preds) == 1 && tb.preds[0] == hid && !hasLivePhi(t) && tb.term == irTermJump && tb.succ0 != railIRNoBlock && tb.succ0 != t {
					hasSt := false
					for _, nid := range tb.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && nd.op == irStore {
							hasSt = true
							break
						}
					}
					if hasSt {
						dst, _ := followEmptyJumps(tb.succ0)
						if mergeID == railIRNoBlock {
							mergeID = dst
						} else if mergeID != dst {
							storeOK = false
							break
						}
					}
				}
			}
			if storeOK && mergeID != railIRNoBlock && mergeID != hid && int(mergeID) < len(f.blocks) && !hasLivePhi(mergeID) {
				anyEmpty := false
				for i := 0; i <= n; i++ {
					t := armBlks[i]
					if dst, lastP := followEmptyJumps(t); dst == mergeID {
						anyEmpty = true
						armMergePred[i] = lastP
						continue
					}
					tb := &f.blocks[t]
					if len(tb.preds) == 0 || hasLivePhi(t) || tb.term != irTermJump || tb.succ0 == railIRNoBlock {
						storeOK = false
						break
					}
					dst, lastP := followEmptyJumps(tb.succ0)
					if dst != mergeID {
						storeOK = false
						break
					}
					if lastP == hid {
						lastP = t
					}
					armMergePred[i] = lastP
					for _, p := range tb.preds {
						if p != hid {
							storeOK = false
							break
						}
					}
					if !storeOK {
						break
					}
					var stNID uint16 = railIRNoVal
					for _, nid := range tb.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op == irNop || nd.op == irConstI32 || nd.op == irCopy {
							continue
						}
						if nd.op == irStore && stNID == railIRNoVal {
							stNID = nid
							continue
						}
						storeOK = false
						break
					}
					if !storeOK {
						break
					}
					if stNID == railIRNoVal {
						anyEmpty = true
						continue
					}
					st := &f.nodes[stNID]
					if (st.sub&irMemFlagMask) != 0 || (st.sub != irMemI32 && st.sub != irMemI16U && st.sub != irMemI8U) ||
						st.arg0 == railIRNoVal || st.arg1 == railIRNoVal || f.nodes[st.arg0].block == t {
						storeOK = false
						break
					}
					cv, okC := constVal32(st.arg1)
					if !okC {
						storeOK = false
						break
					}
					if !haveStore {
						stAddr, stSub, stImm32 = st.arg0, st.sub, st.imm32
						haveStore = true
					} else if st.arg0 != stAddr || st.sub != stSub || st.imm32 != stImm32 {
						storeOK = false
						break
					}
					armHasStore[i] = true
					armStoreVal[i] = cv
					armStoreNID[i] = stNID
				}
				if storeOK && haveStore {
					var defStoreC int32
					headStoreOK := !anyEmpty
					if anyEmpty {
						scanBlk := hid
						for hop := 0; hop < 3 && !headStoreOK; hop++ {
							sb := &f.blocks[scanBlk]
							stopped := false
							for ni := len(sb.nodes) - 1; ni >= 0; ni-- {
								nd := &f.nodes[sb.nodes[ni]]
								if nd.dead {
									continue
								}
								if nd.op == irStore {
									if nd.arg0 == stAddr && nd.sub == stSub && nd.imm32 == stImm32 {
										if cv, okC := constVal32(nd.arg1); okC {
											defStoreC = cv
											headStoreOK = true
										}
									}
									stopped = true
									break
								}
								if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
									stopped = true
									break
								}
							}
							if stopped || len(sb.preds) != 1 || sb.preds[0] == scanBlk || sb.preds[0] == railIRNoBlock {
								break
							}
							scanBlk = sb.preds[0]
						}
					}
					if headStoreOK && len(f.nodes)+2 < railIRMaxNodes {
						start := uint32(len(f.constLUTVals))
						for i := 0; i <= n; i++ {
							v := defStoreC
							if armHasStore[i] {
								v = armStoreVal[i]
							}
							f.constLUTVals = append(f.constLUTVals, v)
						}
						lutIdx := uint32(len(f.constLUTs))
						f.constLUTs = append(f.constLUTs, irConstLUT{start: start, count: uint32(n)})

						lutID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstLUT32, typ: mtI32,
							arg0: h.termCond, arg1: railIRNoVal, arg2: railIRNoVal,
							block: hid, imm32: lutIdx,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						stID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irStore, typ: mtNone, sub: stSub,
							arg0: stAddr, arg1: lutID, arg2: railIRNoVal,
							block: hid, imm32: stImm32,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						h.nodes = append(h.nodes, lutID, stID)

						mb := &f.blocks[mergeID]
						for i := 0; i <= n; i++ {
							t := armBlks[i]
							if armHasStore[i] {
								f.nodes[armStoreNID[i]].dead = true
							}
							removePred(t, hid)
							if armMergePred[i] != railIRNoBlock && armMergePred[i] != mergeID {
								removePred(mergeID, armMergePred[i])
							}
						}
						mb.preds = append(mb.preds, hid)
						h.term = irTermJump
						h.termCond = railIRNoVal
						h.succ0 = mergeID
						h.succ1 = railIRNoBlock
						h.tableStart = 0
						h.tableCount = 0
						changed = true
						continue
					}
				}
			}
		}

		// Case 2: every arm converges to a single merge block M, either directly,
		// via a pure constant-only jump block, or via a cascade of pure jump merge
		// blocks (nested Wasm blocks / if-else-if chains).
		// Collect all unique arm targets and find the common merge block M by
		// walking single-succ pure jump chains from each arm.
		armTargets := make([]uint16, n+1)
		for i := 0; i < n; i++ {
			armTargets[i] = f.tableTargets[h.tableStart+uint32(i)]
		}
		armTargets[n] = defTgt

		// Optional 1-level constant irSelect tail in defTgt (e.g. an if/else-if
		// chain whose final else was lowered to select(outC, defC, key == k)).
		var defSelID uint16 = railIRNoVal
		var defSelIdx int = -1
		var defSelMatchC, defSelDefC int32
		if defTgt != railIRNoBlock && defTgt != hid && len(f.blocks[defTgt].phis) == 0 && len(f.blocks[defTgt].preds) == 1 && f.blocks[defTgt].preds[0] == hid && f.blocks[defTgt].term == irTermJump {
			// Extract (key, minC) from h.termCond = key or key - minC.
			condKey := h.termCond
			var condMinC int32
			if cn := &f.nodes[h.termCond]; !cn.dead && cn.op == irI32Sub && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if c, okC := constVal32(cn.arg1); okC {
					condKey, condMinC = cn.arg0, c
				}
			}
			// Check if defTgt's non-const/copy nodes are solely a single eq/ne + select on condKey.
			var selNode uint16 = railIRNoVal
			var cmpNode uint16 = railIRNoVal
			onlySel := true
			for _, nid := range f.blocks[defTgt].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op == irNop || nd.op == irConstI32 || nd.op == irCopy {
					continue
				}
				if nd.op == irSelect && selNode == railIRNoVal {
					selNode = nid
					continue
				}
				if (nd.op == irI32Eq || nd.op == irI32Ne || nd.op == irI32Eqz) && cmpNode == railIRNoVal {
					cmpNode = nid
					continue
				}
				onlySel = false
				break
			}
			if onlySel && selNode != railIRNoVal {
				sn := &f.nodes[selNode]
				if sn.typ == mtI32 && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal && sn.arg2 != railIRNoVal {
					cn := &f.nodes[sn.arg2]
					var kVal int32
					inv := false
					okEq := false
					if !cn.dead {
						switch cn.op {
						case irI32Eqz:
							if cn.arg0 == condKey {
								kVal, okEq = 0, true
							}
						case irI32Eq, irI32Ne:
							if cn.arg0 == condKey {
								if c, okC := constVal32(cn.arg1); okC {
									kVal, inv, okEq = c, cn.op == irI32Ne, true
								}
							} else if cn.arg1 == condKey {
								if c, okC := constVal32(cn.arg0); okC {
									kVal, inv, okEq = c, cn.op == irI32Ne, true
								}
							}
						}
					}
					if okEq {
						mArm, dArm := sn.arg0, sn.arg1
						if inv {
							mArm, dArm = dArm, mArm
						}
						if mc, okM := constVal32(mArm); okM {
							if dc, okD := constVal32(dArm); okD {
								extraIdx := int64(kVal) - int64(condMinC)
								if extraIdx >= int64(n) && extraIdx < 64 {
									defSelID = selNode
									defSelIdx = int(extraIdx)
									defSelMatchC = mc
									defSelDefC = dc
								}
							}
						}
					}
				}
			}
		}

		// Build jump paths from each arm target until reaching a block that is
		// NOT a pure jump-only block (or a block with non-pure nodes / non-jump term).
		// Wait: M itself might be a pure jump block if something follows it, so
		// find the earliest common block reached by ALL arms!
		armPaths := make([][]uint16, n+1)
		pathOK := true
		for ai, t := range armTargets {
			if t == hid || t == railIRNoBlock {
				pathOK = false
				break
			}
			path := []uint16{hid, t}
			seen := map[uint16]bool{hid: true, t: true}
			cur := t
			for steps := 0; steps < 64; steps++ {
				cb := &f.blocks[cur]
				if cb.term != irTermJump || cb.succ0 == railIRNoBlock || (!isPureNodesOnly(cur) && !(cur == defTgt && defSelID != railIRNoVal)) {
					break
				}
				nxt := cb.succ0
				if seen[nxt] {
					break
				}
				seen[nxt] = true
				path = append(path, nxt)
				cur = nxt
			}
			armPaths[ai] = path
		}
		if !pathOK {
			continue
		}
		// Find earliest block on armPaths[0][1:] that appears in EVERY armPath[ai][1:].
		mergeBlk := railIRNoBlock
		for _, cand := range armPaths[0][1:] {
			inAll := true
			for ai := 1; ai < len(armPaths); ai++ {
				found := false
				for _, b := range armPaths[ai][1:] {
					if b == cand {
						found = true
						break
					}
				}
				if !found {
					inAll = false
					break
				}
			}
			if inAll {
				mergeBlk = cand
				break
			}
		}
		if mergeBlk == railIRNoBlock || mergeBlk == hid {
			continue
		}

		// Truncate each arm path at mergeBlk and verify every intermediate block
		// (strictly between hid and mergeBlk) is only entered from hid or other
		// intermediate blocks of this switch.
		interBlks := make(map[uint16]bool, n+8)
		armPreds := make(map[uint16]bool, n+2) // blocks directly preceding mergeBlk on arm paths
		for ai, path := range armPaths {
			mIdx := -1
			for j := 1; j < len(path); j++ {
				if path[j] == mergeBlk {
					mIdx = j
					break
				}
			}
			if mIdx < 1 {
				pathOK = false
				break
			}
			armPaths[ai] = path[:mIdx+1]
			for j := 1; j < mIdx; j++ {
				interBlks[path[j]] = true
			}
			armPreds[path[mIdx-1]] = true
		}
		if !pathOK {
			continue
		}
		for ib := range interBlks {
			b := &f.blocks[ib]
			if b.term != irTermJump || len(b.preds) == 0 || (!isPureNodesOnly(ib) && !(ib == defTgt && defSelID != railIRNoVal)) {
				pathOK = false
				break
			}
			for _, p := range b.preds {
				if p != hid && !interBlks[p] {
					pathOK = false
					break
				}
			}
			if !pathOK {
				break
			}
		}
		if !pathOK {
			continue
		}

		// Trace value v backwards along armPaths[ai] from index k down to 0.
		traceValAlongPath := func(path []uint16, v uint16) uint16 {
			curIdx := len(path) - 1
			for hops := 0; hops < 72 && v != railIRNoVal && int(v) < len(f.nodes); hops++ {
				nd := &f.nodes[v]
				if nd.dead {
					return railIRNoVal
				}
				if nd.op == irCopy {
					v = nd.arg0
					continue
				}
				if nd.op == irPhi {
					// If this Phi is defined in path[curIdx] (or an earlier block on path),
					// step to the incoming edge from path[j-1].
					foundPos := -1
					for j := curIdx; j >= 1; j-- {
						if path[j] == nd.block {
							foundPos = j
							break
						}
					}
					if foundPos >= 1 {
						pd := &f.phis[nd.arg0]
						pred := path[foundPos-1]
						nextV := railIRNoVal
						for k := uint16(0); k < pd.inCount; k++ {
							in := f.phiInputs[pd.inStart+uint32(k)]
							if in.pred == pred {
								nextV = in.val
								break
							}
						}
						if nextV == railIRNoVal {
							return railIRNoVal
						}
						v = nextV
						curIdx = foundPos - 1
						continue
					}
				}
				return v
			}
			return v
		}

		mb := &f.blocks[mergeBlk]
		type phiPlan struct {
			phiIdx  uint16
			isConst bool
			allSame bool
			sameVal uint16
			sameC   int32
			lutVals []int32
		}
		var plans []phiPlan
		nNewNodes := 0
		phisOK := true
		for _, pid := range mb.phis {
			pnd := &f.nodes[pid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			defV := traceValAlongPath(armPaths[n], pid)
			if defV == railIRNoVal {
				phisOK = false
				break
			}
			allSameV := true
			allConst := pnd.typ == mtI32
			usedDefSel := false
			var defC int32
			if allConst {
				if defSelID != railIRNoVal && defV == defSelID {
					defC = defSelDefC
					usedDefSel = true
				} else {
					defC, allConst = constVal32(defV)
				}
			}
			lutN := n
			if usedDefSel && defSelIdx+1 > lutN {
				lutN = defSelIdx + 1
			}
			var vals []int32
			if allConst {
				vals = make([]int32, lutN+1)
				for j := range vals {
					vals[j] = defC
				}
				if usedDefSel {
					vals[defSelIdx] = defSelMatchC
				}
			}
			for i := 0; i < n; i++ {
				v := traceValAlongPath(armPaths[i], pid)
				if v == railIRNoVal {
					phisOK = false
					break
				}
				if v != defV {
					allSameV = false
				}
				if allConst {
					c, okC := constVal32(v)
					if !okC {
						allConst = false
					} else {
						vals[i] = c
					}
				}
			}
			if !phisOK {
				break
			}
			if allConst {
				allSameC := true
				for i := 0; i < len(vals)-1; i++ {
					if vals[i] != defC {
						allSameC = false
						break
					}
				}
				if allSameC {
					plans = append(plans, phiPlan{phiIdx: pnd.arg0, isConst: true, allSame: true, sameC: defC})
					nNewNodes++
				} else {
					plans = append(plans, phiPlan{phiIdx: pnd.arg0, isConst: true, lutVals: vals})
					nNewNodes++
				}
			} else if allSameV && !interBlks[f.nodes[defV].block] {
				plans = append(plans, phiPlan{phiIdx: pnd.arg0, allSame: true, sameVal: defV})
			} else {
				phisOK = false
				break
			}
		}
		if !phisOK || len(f.nodes)+nNewNodes >= railIRMaxNodes-2 {
			continue
		}

		// Emit LUT / constant nodes in h and collapse all arm edges into a single
		// edge hid -> mergeBlk.
		for _, pl := range plans {
			var newVal uint16
			if pl.isConst && pl.allSame {
				newVal = uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: hid, imm64: uint64(uint32(pl.sameC)),
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				h.nodes = append(h.nodes, newVal)
			} else if pl.isConst {
				start := uint32(len(f.constLUTVals))
				f.constLUTVals = append(f.constLUTVals, pl.lutVals...)
				lutIdx := uint32(len(f.constLUTs))
				f.constLUTs = append(f.constLUTs, irConstLUT{start: start, count: uint32(len(pl.lutVals) - 1)})
				newVal = uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstLUT32, typ: mtI32,
					arg0: h.termCond, arg1: railIRNoVal, arg2: railIRNoVal,
					block: hid, imm32: lutIdx,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				h.nodes = append(h.nodes, newVal)
			} else {
				newVal = pl.sameVal
			}

			pd := &f.phis[pl.phiIdx]
			write := uint16(0)
			for k := uint16(0); k < pd.inCount; k++ {
				in := f.phiInputs[pd.inStart+uint32(k)]
				if !armPreds[in.pred] {
					f.phiInputs[pd.inStart+uint32(write)] = in
					write++
				}
			}
			f.phiInputs[pd.inStart+uint32(write)] = irPhiInput{pred: hid, val: newVal}
			pd.inCount = write + 1
		}

		outPreds := mb.preds[:0]
		for _, p := range mb.preds {
			if !armPreds[p] {
				outPreds = append(outPreds, p)
			}
		}
		mb.preds = append(outPreds, hid)

		for ib := range interBlks {
			f.blocks[ib].preds = f.blocks[ib].preds[:0]
		}
		h.term = irTermJump
		h.succ0 = mergeBlk
		h.succ1 = railIRNoBlock
		h.termCond = railIRNoVal
		h.tableStart = 0
		h.tableCount = 0
		changed = true
	}
	return changed
}

// foldConstSelectChainToLUT lowers chains of >= 4 constant-valued irSelect nodes
// keyed on equality of the same i32 value (e.g. from if-converted if/else-if
// chains) into a single branchless PC-relative irConstLUT32 lookup.
func (f *irFunc) foldConstSelectChainToLUT() bool {
	if len(f.nodes) >= railIRMaxNodes-4 {
		return false
	}

	constVal32 := func(v uint16) (int32, bool) {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < len(f.nodes); hops++ {
			nd := &f.nodes[v]
			if nd.dead {
				return 0, false
			}
			if nd.op == irConstI32 {
				return int32(nd.imm64), true
			}
			if nd.op == irCopy {
				v = nd.arg0
				continue
			}
			return 0, false
		}
		return 0, false
	}

	matchEq := func(condID uint16) (key uint16, k int32, inverted bool, ok bool) {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return 0, 0, false, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return 0, 0, false, false
		}
		switch cn.op {
		case irI32Eqz:
			if cn.arg0 != railIRNoVal && int(cn.arg0) < len(f.nodes) && f.nodes[cn.arg0].typ == mtI32 && !f.nodes[cn.arg0].op.isConst() {
				return cn.arg0, 0, false, true
			}
		case irI32Eq, irI32Ne:
			if cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return 0, 0, false, false
			}
			if c, okC := constVal32(cn.arg1); okC && f.nodes[cn.arg0].typ == mtI32 && !f.nodes[cn.arg0].op.isConst() {
				return cn.arg0, c, cn.op == irI32Ne, true
			}
			if c, okC := constVal32(cn.arg0); okC && f.nodes[cn.arg1].typ == mtI32 && !f.nodes[cn.arg1].op.isConst() {
				return cn.arg1, c, cn.op == irI32Ne, true
			}
		}
		return 0, 0, false, false
	}

	type selCase struct {
		keyVal int32
		outVal int32
	}

	folded := make([]bool, len(f.nodes))
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		// Walk in reverse so we fold the outermost select of a chain first.
		for idx := len(b.nodes) - 1; idx >= 0; idx-- {
			if len(f.nodes) >= railIRMaxNodes-4 {
				break
			}
			nid := b.nodes[idx]
			if int(nid) >= len(folded) || folded[nid] {
				continue
			}
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.typ != mtI32 {
				continue
			}
			var key uint16 = railIRNoVal
			var cases []selCase
			var chainIDs []uint16
			cur := nid
			var defVal int32
			okChain := false
			for steps := 0; steps < 64; steps++ {
				if cur == railIRNoVal || int(cur) >= len(f.nodes) {
					break
				}
				if c, okC := constVal32(cur); okC {
					defVal = c
					okChain = true
					break
				}
				cn := &f.nodes[cur]
				if cn.dead || cn.op != irSelect || cn.typ != mtI32 {
					break
				}
				kNode, kVal, inv, okEq := matchEq(cn.arg2)
				if !okEq {
					break
				}
				if key == railIRNoVal {
					key = kNode
				} else if key != kNode {
					break
				}
				matchArm, nextArm := cn.arg0, cn.arg1
				if inv {
					matchArm, nextArm = nextArm, matchArm
				}
				outC, okOut := constVal32(matchArm)
				if !okOut {
					break
				}
				cases = append(cases, selCase{keyVal: kVal, outVal: outC})
				chainIDs = append(chainIDs, cur)
				cur = nextArm
			}
			if !okChain || len(cases) < 4 {
				continue
			}
			minC, maxC := int64(cases[0].keyVal), int64(cases[0].keyVal)
			for _, cs := range cases[1:] {
				if int64(cs.keyVal) < minC {
					minC = int64(cs.keyVal)
				}
				if int64(cs.keyVal) > maxC {
					maxC = int64(cs.keyVal)
				}
			}
			span := maxC - minC + 1
			if span < 3 || span > 64 {
				continue
			}

			vals := make([]int32, int(span)+1)
			for i := range vals {
				vals[i] = defVal
			}
			// Fill in reverse order so earlier matches in the select chain win.
			for i := len(cases) - 1; i >= 0; i-- {
				vals[int(int64(cases[i].keyVal)-minC)] = cases[i].outVal
			}

			idxNode := key
			if minC != 0 {
				cMinID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: bid, imm64: uint64(uint32(int32(minC))),
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				subID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irI32Sub, typ: mtI32,
					arg0: key, arg1: cMinID, arg2: railIRNoVal,
					block:   bid,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				// Insert cMinID and subID right before nid in b.nodes.
				b.nodes = append(b.nodes, 0, 0)
				copy(b.nodes[idx+2:], b.nodes[idx:])
				b.nodes[idx] = cMinID
				b.nodes[idx+1] = subID
				idxNode = subID
			}

			start := uint32(len(f.constLUTVals))
			f.constLUTVals = append(f.constLUTVals, vals...)
			lutIdx := uint32(len(f.constLUTs))
			f.constLUTs = append(f.constLUTs, irConstLUT{start: start, count: uint32(span)})

			nd = &f.nodes[nid]
			nd.op = irConstLUT32
			nd.arg0 = idxNode
			nd.arg1 = railIRNoVal
			nd.arg2 = railIRNoVal
			nd.imm32 = lutIdx
			for _, cid := range chainIDs {
				if int(cid) < len(folded) {
					folded[cid] = true
				}
			}
			changed = true
		}
	}
	return changed
}
