// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// synthesizeTailRecursionLoop rewrites direct and associative-accumulator
// self-recursive calls in tail-return position into a zero-call loop:
//
//  1. Direct tail recursion:
//     return f(a0, a1, ...)
//     -> jump to loopHdr with parameter Phis updated to (a0, a1, ...).
//
//  2. Associative-accumulator tail recursion (exact modular integer ops):
//     return f(a0, a1, ...) <op> expr   (op in i32/i64 add, mul, xor, or, and)
//     -> introduce accPhi initialized to op's identity (0, 1, or -1),
//     update accNext = op(accPhi, expr) and jump to loopHdr;
//     at every non-recursive TermReturn(baseVal), return op(accPhi, baseVal).
//
// Running early in OptimizeIR converts recursive functions into T3 loops that
// immediately unlock LICM, unrolling, divrem, and SLP/VecPlan.
//
//go:noinline
func (f *Func) synthesizeTailRecursionLoop(funcIdx int) bool {
	if funcIdx < 0 || !f.HasAnyCall || f.HasTailCall || f.NumResults > 1 ||
		len(f.RPO) == 0 || len(f.Blocks) >= MaxBlocks-4 || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	entryID := f.RPO[0]
	entry := &f.Blocks[entryID]
	// Entry block must not already be a loop header (no incoming edges).
	if len(entry.Preds) != 0 {
		return false
	}

	// Collect OpParam nodes in entry block (must be <= 8 scalar params).
	var paramIDs [8]uint16
	nParams := 0
	for _, nid := range entry.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op != OpParam {
			continue
		}
		if int(nd.Imm32) >= len(paramIDs) || nd.Typ == MtV128 {
			return false
		}
		if int(nd.Imm32)+1 > nParams {
			nParams = int(nd.Imm32) + 1
		}
		paramIDs[nd.Imm32] = nid
	}
	for i := 0; i < nParams; i++ {
		if paramIDs[i] == 0 && (len(f.Nodes) == 0 || f.Nodes[0].Op != OpParam || f.Nodes[0].Imm32 != uint32(i)) {
			// Sparse/unused param is fine — mark NoVal.
			paramIDs[i] = NoVal
		}
	}

	// Classify associative/commutative integer combine ops.
	assocIdentity := func(op Op) (uint64, MachineType, bool) {
		switch op {
		case OpI32Add, OpI32Xor, OpI32Or:
			return 0, MtI32, true
		case OpI32Mul:
			return 1, MtI32, true
		case OpI32And:
			return 0xFFFFFFFF, MtI32, true
		case OpI64Add, OpI64Xor, OpI64Or:
			return 0, MtI64, true
		case OpI64Mul:
			return 1, MtI64, true
		case OpI64And:
			return ^uint64(0), MtI64, true
		}
		return 0, MtNone, false
	}

	type tailSite struct {
		blk     uint16
		callID  uint16
		combID  uint16 // NoVal for direct tail recursion
		exprID  uint16 // other operand of combID (NoVal for direct)
		callPos int
	}
	var sites [4]tailSite
	nSites := 0
	var accOp Op
	var accID uint64
	var accTyp MachineType
	var baseRetBlks [8]uint16
	nBaseRets := 0

	// Check every reachable TermReturn block.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermReturn {
			continue
		}
		retVal := b.TermCond
		if retVal == NoVal {
			// Void return: check if last non-dead node in b is a void self-call.
			lastIdx := -1
			for i := len(b.Nodes) - 1; i >= 0; i-- {
				if !f.Nodes[b.Nodes[i]].Dead {
					lastIdx = i
					break
				}
			}
			if lastIdx >= 0 {
				cn := &f.Nodes[b.Nodes[lastIdx]]
				if cn.Op == OpCall && int(cn.Imm32) == funcIdx && int(cn.Arg1) == nParams && cn.Typ == MtNone {
					if accOp != OpNop || nSites >= len(sites) {
						return false
					}
					sites[nSites] = tailSite{blk: bid, callID: b.Nodes[lastIdx], combID: NoVal, exprID: NoVal, callPos: lastIdx}
					nSites++
					continue
				}
			}
			if nBaseRets < len(baseRetBlks) {
				baseRetBlks[nBaseRets] = bid
				nBaseRets++
			}
			continue
		}
		if int(retVal) >= len(f.Nodes) {
			return false
		}
		rn := &f.Nodes[retVal]
		// Direct tail call returning self(args).
		if rn.Op == OpCall && int(rn.Imm32) == funcIdx && rn.Block == bid && int(rn.Arg1) == nParams {
			// Verify no side-effecting ops occur after rn in b.
			pos := -1
			safe := true
			for i, nid := range b.Nodes {
				if nid == retVal {
					pos = i
					continue
				}
				if pos >= 0 && !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsPure() {
					safe = false
					break
				}
			}
			if pos >= 0 && safe && nSites < len(sites) {
				sites[nSites] = tailSite{blk: bid, callID: retVal, combID: NoVal, exprID: NoVal, callPos: pos}
				nSites++
				continue
			}
		}
		// Associative accumulator tail call: return op(self(args), expr).
		if idVal, mt, okAssoc := assocIdentity(rn.Op); okAssoc && rn.Block == bid && rn.Arg0 != NoVal && rn.Arg1 != NoVal {
			var callID, exprID uint16 = NoVal, NoVal
			if c0 := &f.Nodes[rn.Arg0]; c0.Op == OpCall && int(c0.Imm32) == funcIdx && c0.Block == bid && int(c0.Arg1) == nParams {
				callID, exprID = rn.Arg0, rn.Arg1
			} else if c1 := &f.Nodes[rn.Arg1]; c1.Op == OpCall && int(c1.Imm32) == funcIdx && c1.Block == bid && int(c1.Arg1) == nParams {
				callID, exprID = rn.Arg1, rn.Arg0
			}
			if callID != NoVal && (accOp == OpNop || accOp == rn.Op) && nSites < len(sites) {
				// Verify callID has NO other uses besides rn, and no side-effecting
				// ops appear after callID in b, and exprID does not depend on callID.
				pos := -1
				safe := true
				for i, nid := range b.Nodes {
					if nid == callID {
						pos = i
						continue
					}
					if pos >= 0 {
						nd := &f.Nodes[nid]
						if nd.Dead || nid == retVal {
							continue
						}
						if !nd.Op.IsPure() {
							safe = false
							break
						}
						if nid == exprID {
							// exprID computed after callID is fine as long as it doesn't use callID.
							usesCall := false
							f.VisitNodeArgs(nd, func(arg *uint16) {
								if *arg == callID {
									usesCall = true
								}
							})
							if usesCall {
								safe = false
								break
							}
						}
					}
				}
				// Ensure callID is not used outside rn anywhere in the function.
				if safe {
					for i := range f.Nodes {
						if uint16(i) == retVal || f.Nodes[i].Dead || f.Nodes[i].Op == OpPhi {
							continue
						}
						f.VisitNodeArgs(&f.Nodes[i], func(arg *uint16) {
							if *arg == callID {
								safe = false
							}
						})
						if !safe {
							break
						}
					}
				}
				if pos >= 0 && safe {
					accOp, accID, accTyp = rn.Op, idVal, mt
					sites[nSites] = tailSite{blk: bid, callID: callID, combID: retVal, exprID: exprID, callPos: pos}
					nSites++
					continue
				}
			}
		}
		if nBaseRets >= len(baseRetBlks) {
			return false
		}
		baseRetBlks[nBaseRets] = bid
		nBaseRets++
	}

	if nSites == 0 || nBaseRets == 0 {
		return false
	}
	// If accumulator mode is active, require ALL tail sites to use the same accOp
	// (or direct tail call which passes accPhi unchanged!).
	// Split entry block into a tiny preheader (holding OpParams + accInit) and
	// loopHdr (holding the rest of entry.Nodes + parameter/acc Phis).
	loopHdrID := uint16(len(f.Blocks))
	f.Blocks = SlabAppendOne(f.Slab, f.Blocks, Block{
		ID:        loopHdrID,
		IsLoopHdr: true,
		Term:      entry.Term,
		TermCond:  entry.TermCond,
		Succ0:     entry.Succ0,
		Succ1:     entry.Succ1,
		TermOvf:   entry.TermOvf,
	})
	entry = &f.Blocks[entryID]
	f.Blocks[loopHdrID].TableStart = entry.TableStart
	f.Blocks[loopHdrID].TableCount = entry.TableCount
	entry.TableStart = 0
	entry.TableCount = 0

	// Move non-Param nodes from entry into loopHdr; keep OpParam nodes in entry.
	var keptEntry []uint16
	var movedHdr []uint16
	for _, nid := range entry.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpParam {
			keptEntry = SlabAppendOne(f.Slab, keptEntry, nid)
		} else {
			nd.Block = loopHdrID
			movedHdr = SlabAppendOne(f.Slab, movedHdr, nid)
		}
	}
	entry.Nodes = keptEntry
	f.Blocks[loopHdrID].Nodes = movedHdr
	entry.Term = TermJump
	entry.TermCond = NoVal
	entry.Succ0 = loopHdrID
	entry.Succ1 = NoBlock
	entry.TermOvf = false

	// Update any Phi inputs that referenced entryID as pred -> now reference loopHdrID.
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if f.Nodes[pd.ValID].Dead || pd.Block == loopHdrID {
			continue
		}
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == entryID {
				f.PhiInputs[pd.InStart+uint32(k)].Pred = loopHdrID
			}
		}
	}

	// Create parameter Phis in loopHdr and remap all uses of OpParam -> paramPhi.
	var paramPhis [8]uint16
	for i := 0; i < nParams; i++ {
		pid := paramIDs[i]
		if pid == NoVal {
			paramPhis[i] = NoVal
			continue
		}
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: entryID, Val: pid})
		for s := 0; s < nSites; s++ {
			cn := &f.Nodes[sites[s].callID]
			argVal := f.ExtraArgs[cn.Arg0+uint16(i)]
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: sites[s].blk, Val: argVal})
		}
		pIdx := uint16(len(f.Phis))
		phiID := uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
			ValID: phiID, Block: loopHdrID, InStart: inStart, InCount: uint16(1 + nSites),
		})
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpPhi, Typ: f.Nodes[pid].Typ, Arg0: pIdx, Arg1: NoVal, Arg2: NoVal,
			Block: loopHdrID, IsGCRef: f.Nodes[pid].IsGCRef, RefKind: f.Nodes[pid].RefKind,
			PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[loopHdrID].Phis = SlabAppendOne(f.Slab, f.Blocks[loopHdrID].Phis, phiID)
		paramPhis[i] = phiID
	}

	// Remap all uses of paramIDs[i] outside entryID (and in PhiInputs except the
	// entryID edge of paramPhis[i]) to paramPhis[i].
	remapParam := func(v uint16) uint16 {
		for i := 0; i < nParams; i++ {
			if paramIDs[i] != NoVal && v == paramIDs[i] {
				return paramPhis[i]
			}
		}
		return v
	}
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Block == entryID || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, remapParam)
	}
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if f.Nodes[pd.ValID].Dead {
			continue
		}
		isParamPhi := false
		for i := 0; i < nParams; i++ {
			if paramPhis[i] == pd.ValID {
				isParamPhi = true
				break
			}
		}
		for k := uint16(0); k < pd.InCount; k++ {
			inp := &f.PhiInputs[pd.InStart+uint32(k)]
			if isParamPhi && inp.Pred == entryID {
				continue
			}
			inp.Val = remapParam(inp.Val)
		}
	}
	for bi := range f.Blocks {
		if uint16(bi) == entryID {
			continue
		}
		if f.Blocks[bi].TermCond != NoVal {
			f.Blocks[bi].TermCond = remapParam(f.Blocks[bi].TermCond)
		}
	}

	// If accumulator mode is active, create accInit in entry, accPhi in loopHdr,
	// update each tail site's accNext, and combine accPhi at each base TermReturn.
	var accPhiID uint16 = NoVal
	if accOp != OpNop {
		cOp := OpConstI32
		if accTyp == MtI64 {
			cOp = OpConstI64
		}
		accInitID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: cOp, Typ: accTyp, Imm64: accID, Block: entryID,
			PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, accInitID)

		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: entryID, Val: accInitID})
		for s := 0; s < nSites; s++ {
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: sites[s].blk, Val: NoVal})
		}
		pIdx := uint16(len(f.Phis))
		accPhiID = uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
			ValID: accPhiID, Block: loopHdrID, InStart: inStart, InCount: uint16(1 + nSites),
		})
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpPhi, Typ: accTyp, Arg0: pIdx, Arg1: NoVal, Arg2: NoVal,
			Block: loopHdrID, PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[loopHdrID].Phis = SlabAppendOne(f.Slab, f.Blocks[loopHdrID].Phis, accPhiID)

		for s := 0; s < nSites; s++ {
			st := sites[s]
			if st.combID != NoVal {
				expr := remapParam(st.exprID)
				nextAcc := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: accOp, Typ: accTyp, Arg0: accPhiID, Arg1: expr, Arg2: NoVal,
					Block: st.blk, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[st.blk].Nodes = SlabAppendOne(f.Slab, f.Blocks[st.blk].Nodes, nextAcc)
				f.PhiInputs[inStart+1+uint32(s)].Val = nextAcc
				f.Nodes[st.combID].Dead = true
			} else {
				f.PhiInputs[inStart+1+uint32(s)].Val = accPhiID
			}
		}

		for bi := 0; bi < nBaseRets; bi++ {
			rbID := baseRetBlks[bi]
			rb := &f.Blocks[rbID]
			if rb.TermCond == NoVal {
				continue
			}
			finID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: accOp, Typ: accTyp, Arg0: accPhiID, Arg1: rb.TermCond, Arg2: NoVal,
				Block: rbID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
			rb.Nodes = SlabAppendOne(f.Slab, rb.Nodes, finID)
			rb.TermCond = finID
		}
	}

	// Kill each converted self-call and turn its block's TermReturn into TermJump -> loopHdrID.
	for s := 0; s < nSites; s++ {
		st := sites[s]
		f.Nodes[st.callID].Dead = true
		sb := &f.Blocks[st.blk]
		sb.Term = TermJump
		sb.TermCond = NoVal
		sb.Succ0 = loopHdrID
		sb.Succ1 = NoBlock
	}

	f.HasAnyLoop = true
	// Recompute HasAnyCall accurately (may now be a pure call-free loop!).
	hasCall := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall) {
			hasCall = true
			break
		}
	}
	f.HasAnyCall = hasCall
	f.ComputeRPO()
	f.rebuildPredsAndPrunePhis()
	return true
}
