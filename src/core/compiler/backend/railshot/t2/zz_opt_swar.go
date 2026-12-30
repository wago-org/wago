// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// recognizeSWARByteScan detects single-block byte-scanning loops (`strlen` /
// `memchr` pattern: `while (mem_u8[p + off] != targetByte) p++`) in 32-bit
// guarded memory and prepends an arch-neutral 64-bit SWAR fast-path pre-loop
// (8 bytes/iter using `((w - 0x0101010101010101) & ~w) & 0x8080808080808080`).
//
// Soundness & trap exactness:
//   - Before every 8-byte load, the SWAR pre-loop verifies `p + off + 8 <= memBytes`
//     (and non-wrap `p + off < p + off + 8`) so it can NEVER trap out-of-bounds
//     ahead of the original 1-byte scalar loop.
//   - As soon as any matching byte is detected in the 8-byte word (or within 8
//     bytes of memory end), control falls through cleanly into the unmodified
//     original 1-byte scalar loop for the final <= 7 bytes.
//
//go:noinline
func (f *Func) recognizeSWARByteScan(guardMode bool) bool {
	if !guardMode || f.MemAddr64 || f.OpFlags&FlagLoad == 0 ||
		len(f.Blocks) < 2 || len(f.RPO) < 2 ||
		len(f.Blocks) >= MaxBlocks-4 || len(f.Nodes) >= MaxNodes-48 {
		return false
	}

	origRPO := make([]uint16, len(f.RPO))
	copy(origRPO, f.RPO)
	changed := false

	for _, hdrID := range origRPO {
		if len(f.Blocks) >= MaxBlocks-4 || len(f.Nodes) >= MaxNodes-48 {
			break
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal || hdr.HasVecPlan {
			continue
		}
		var loopOnTrue bool
		var exitID uint16
		if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			loopOnTrue = true
			exitID = hdr.Succ1
		} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			loopOnTrue = false
			exitID = hdr.Succ0
		} else {
			continue
		}
		_ = exitID
		var preID uint16 = NoBlock
		if hdr.Preds[0] == hdrID && hdr.Preds[1] != hdrID {
			preID = hdr.Preds[1]
		} else if hdr.Preds[1] == hdrID && hdr.Preds[0] != hdrID {
			preID = hdr.Preds[0]
		} else {
			continue
		}
		if preID == NoBlock || f.Blocks[preID].Term != TermJump || f.Blocks[preID].Succ0 != hdrID {
			continue
		}

		// Require exactly 1 live i32 pointer Phi in hdr: p = phi(pInit, p + 1).
		var ptrPhi uint16 = NoVal
		var ptrInit, ptrNext uint16 = NoVal, NoVal
		nLivePhis := 0
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead {
				continue
			}
			nLivePhis++
			if nLivePhis > 1 || pn.Op != OpPhi || pn.Typ != MtI32 {
				ptrPhi = NoVal
				break
			}
			pd := &f.Phis[pn.Arg0]
			if pd.InCount != 2 {
				ptrPhi = NoVal
				break
			}
			for k := uint16(0); k < 2; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					ptrInit = inp.Val
				} else if inp.Pred == hdrID {
					ptrNext = inp.Val
				}
			}
			ptrPhi = pnid
		}
		if ptrPhi == NoVal || ptrInit == NoVal || ptrNext == NoVal {
			continue
		}
		// Verify ptrNext == OpI32Add(ptrPhi, ConstI32(1)).
		pnNd := &f.Nodes[ptrNext]
		isStep1 := pnNd.Op == OpI32Add &&
			((pnNd.Arg0 == ptrPhi && pnNd.Arg1 != NoVal && f.Nodes[pnNd.Arg1].Op == OpConstI32 && f.Nodes[pnNd.Arg1].Imm64 == 1) ||
				(pnNd.Arg1 == ptrPhi && pnNd.Arg0 != NoVal && f.Nodes[pnNd.Arg0].Op == OpConstI32 && f.Nodes[pnNd.Arg0].Imm64 == 1))
		if !isStep1 {
			continue
		}

		// Scan hdr.Nodes: must contain ONLY pure ops + exactly one MemI8U load from ptrPhi.
		var loadID uint16 = NoVal
		var loadOff uint32
		bodyOK := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpLoad {
				if loadID != NoVal || (nd.Sub&MemFlagMask) != 0 || (nd.Sub&^MemFlagMask) != MemI8U || nd.Arg0 != ptrPhi {
					bodyOK = false
					break
				}
				loadID = nid
				loadOff = nd.Imm32
				continue
			}
			if !nd.Op.IsPure() {
				bodyOK = false
				break
			}
		}
		if !bodyOK || loadID == NoVal || loadOff > 65536 {
			continue
		}

		// Match continue condition: loadID != targetByte (or !(loadID == targetByte)).
		tc := &f.Nodes[hdr.TermCond]
		var targetByte uint64
		matched := false
		if loopOnTrue {
			// Continue when TermCond != 0:
			//   - TermCond == loadID (i.e. byte != 0 -> strlen!)
			//   - TermCond == OpI32Ne(loadID, ConstI32(c))
			if hdr.TermCond == loadID {
				targetByte = 0
				matched = true
			} else if tc.Op == OpI32Ne {
				if tc.Arg0 == loadID && tc.Arg1 != NoVal && f.Nodes[tc.Arg1].Op == OpConstI32 && f.Nodes[tc.Arg1].Imm64 <= 255 {
					targetByte = f.Nodes[tc.Arg1].Imm64
					matched = true
				} else if tc.Arg1 == loadID && tc.Arg0 != NoVal && f.Nodes[tc.Arg0].Op == OpConstI32 && f.Nodes[tc.Arg0].Imm64 <= 255 {
					targetByte = f.Nodes[tc.Arg0].Imm64
					matched = true
				}
			}
		} else {
			// Continue when TermCond == 0:
			//   - TermCond == OpI32Eqz(loadID) -> byte != 0
			//   - TermCond == OpI32Eq(loadID, ConstI32(c)) -> byte != c
			if tc.Op == OpI32Eqz && tc.Arg0 == loadID {
				targetByte = 0
				matched = true
			} else if tc.Op == OpI32Eq {
				if tc.Arg0 == loadID && tc.Arg1 != NoVal && f.Nodes[tc.Arg1].Op == OpConstI32 && f.Nodes[tc.Arg1].Imm64 <= 255 {
					targetByte = f.Nodes[tc.Arg1].Imm64
					matched = true
				} else if tc.Arg1 == loadID && tc.Arg0 != NoVal && f.Nodes[tc.Arg0].Op == OpConstI32 && f.Nodes[tc.Arg0].Imm64 <= 255 {
					targetByte = f.Nodes[tc.Arg0].Imm64
					matched = true
				}
			}
		}
		if !matched {
			continue
		}

		// Build 2-block SWAR pre-loop:
		//   swarChk: check (p + loadOff + 8 <= memBytes) && (p + loadOff + 8 > p) -> swarBody else hdrID
		//   swarBody: w = load_i64(p + loadOff); if hasZero(w ^ splat(targetByte)) == 0 { p += 8; goto swarChk } else goto hdrID
		swarChkID := uint16(len(f.Blocks))
		swarBodyID := swarChkID + 1
		f.Blocks = SlabAppend(f.Slab, f.Blocks,
			Block{ID: swarChkID, IsLoopHdr: true, LoopDepth: hdr.LoopDepth, Term: TermBranch, Succ0: swarBodyID, Succ1: hdrID},
			Block{ID: swarBodyID, LoopDepth: hdr.LoopDepth, Term: TermBranch, Succ0: swarChkID, Succ1: hdrID},
		)

		emit := func(bid uint16, nd Node) uint16 {
			nd.Block = bid
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			id := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
			f.Blocks[bid].Nodes = SlabAppendOne(f.Slab, f.Blocks[bid].Nodes, id)
			return id
		}

		// Compute safe upper bound in preID: memBytes = OpMemSize << 16, safeEnd = memBytes - (loadOff + 8).
		// Wait: if memBytes < loadOff + 8, skip SWAR cleanly via preID check or unsigned check in swarChk:
		//   p64 = zext32(p) + loadOff + 8; ok = (p64 <=u memBytes64)
		memPages := emit(preID, Node{Op: OpMemSize, Typ: MtI32})
		memPages64 := emit(preID, Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: memPages, Arg1: NoVal})
		c16 := emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: 16})
		memBytes64 := emit(preID, Node{Op: OpI64Shl, Typ: MtI64, Arg0: memPages64, Arg1: c16})
		cOff8 := emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: uint64(loadOff) + 8})
		cOnes := emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: 0x0101010101010101})
		cHigh := emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: 0x8080808080808080})
		cAllOnes := emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: ^uint64(0)})
		c8 := emit(preID, Node{Op: OpConstI32, Typ: MtI32, Imm64: 8})
		var splatTarget uint16 = NoVal
		if targetByte != 0 {
			splatTarget = emit(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: targetByte * 0x0101010101010101})
		}

		// swarPhi in swarChk: phi(preID: ptrInit, swarBodyID: pPlus8).
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab, f.PhiInputs, PhiInput{Pred: preID, Val: ptrInit}, PhiInput{Pred: swarBodyID, Val: NoVal})
		pIdx := uint16(len(f.Phis))
		swarPhi := uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{ValID: swarPhi, Block: swarChkID, InStart: inStart, InCount: 2})
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpPhi, Typ: MtI32, Arg0: pIdx, Arg1: NoVal, Arg2: NoVal,
			Block: swarChkID, PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[swarChkID].Phis = SlabAppendOne(f.Slab, f.Blocks[swarChkID].Phis, swarPhi)

		// swarChk: zext64(swarPhi) + loadOff + 8 <=u memBytes64
		p64 := emit(swarChkID, Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: swarPhi, Arg1: NoVal})
		end64 := emit(swarChkID, Node{Op: OpI64Add, Typ: MtI64, Arg0: p64, Arg1: cOff8})
		inBounds := emit(swarChkID, Node{Op: OpI64LeU, Typ: MtI32, Arg0: end64, Arg1: memBytes64})
		f.Blocks[swarChkID].TermCond = inBounds

		// swarBody: w = load_i64(swarPhi + loadOff); check zero-byte mask; pPlus8 = swarPhi + 8.
		w := emit(swarBodyID, Node{Op: OpLoad, Typ: MtI64, Sub: MemI64, Arg0: swarPhi, Arg1: NoVal, Arg2: NoVal, Imm32: loadOff})
		if splatTarget != NoVal {
			w = emit(swarBodyID, Node{Op: OpI64Xor, Typ: MtI64, Arg0: w, Arg1: splatTarget})
		}
		wSub := emit(swarBodyID, Node{Op: OpI64Sub, Typ: MtI64, Arg0: w, Arg1: cOnes})
		notW := emit(swarBodyID, Node{Op: OpI64Xor, Typ: MtI64, Arg0: w, Arg1: cAllOnes})
		t1 := emit(swarBodyID, Node{Op: OpI64And, Typ: MtI64, Arg0: wSub, Arg1: notW})
		hasZero := emit(swarBodyID, Node{Op: OpI64And, Typ: MtI64, Arg0: t1, Arg1: cHigh})
		noMatch := emit(swarBodyID, Node{Op: OpI64Eqz, Typ: MtI32, Arg0: hasZero, Arg1: NoVal})
		pPlus8 := emit(swarBodyID, Node{Op: OpI32Add, Typ: MtI32, Arg0: swarPhi, Arg1: c8})
		f.PhiInputs[inStart+1].Val = pPlus8
		f.Blocks[swarBodyID].TermCond = noMatch

		// Rewire preID -> swarChkID, and update hdr's ptrPhi to take swarPhi from swarChkID & swarBodyID.
		f.Blocks[preID].Succ0 = swarChkID
		hdrPD := f.Phis[f.Nodes[ptrPhi].Arg0]
		newStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab, f.PhiInputs,
			PhiInput{Pred: swarChkID, Val: swarPhi},
			PhiInput{Pred: swarBodyID, Val: swarPhi},
			PhiInput{Pred: hdrID, Val: ptrNext},
		)
		f.Phis[f.Nodes[ptrPhi].Arg0].InStart = newStart
		f.Phis[f.Nodes[ptrPhi].Arg0].InCount = 3
		_ = hdrPD
		changed = true
	}

	if changed {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
	}
	return changed
}
