// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// hoistMem64LoopBounds performs spec-exact loop versioning with hoisted
// 64-bit bounds checks and host-pointer strength reduction for Memory64
// counted inner loops.
//
// In Memory64 mode, hardware 32-bit guard pages cannot elide bounds checks, so
// every scalar loop load/store otherwise emits a 64-bit add + bounds compare +
// trap branch + host base add. For any call-free, memory.grow-free counted
// inner loop with linear affine Memory64 streams (stepping pointer Phis or
// base + (iv << sh)), this pass emits a preheader range & wraparound check
// against `memory.size << 16`:
//   - If ALL promoted streams are proven in-bounds without 64-bit overflow for
//     all trip iterations, execution enters a cloned fast loop where those
//     loads/stores use pre-offset OpHostBase pointer Phis with MemHostBaseFlag
//     (single direct [hostPtr + disp] instruction, zero bounds checks).
//   - If ANY guard fails (tripCount < 4, wraparound, or OOB), execution falls
//     back to the untouched original loop, preserving bit-exact Wasm trap and
//     partial-write semantics.
//
//go:noinline
func (f *zRareFunc) hoistMem64LoopBounds() bool {
	if !f.MemAddr64 || !f.HasAnyLoop || len(f.Blocks) < 2 || len(f.RPO) < 2 {
		return false
	}
	if len(f.Nodes) >= MaxNodes-160 || len(f.Blocks) >= MaxBlocks-16 {
		return false
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)
	changed := false

	for _, hdrID := range origRPO {
		if len(f.Nodes) >= MaxNodes-160 || len(f.Blocks) >= MaxBlocks-16 {
			break
		}
		if f.IsVectorizableLoop(hdrID) {
			continue
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) != 2 || len(hdr.Phis) == 0 {
			continue
		}

		// Match a clean single-latch inner loop: either 1-block self-loop or a
		// linear chain of up to 8 blocks whose side exits are cold trap blocks
		// (TermTrap), terminating with a bottom-tested branch back to hdrID.
		var loopBlks [8]uint16
		nLoopBlks := 0
		var latchID uint16 = NoBlock
		var condBlkID uint16 = NoBlock
		var exitID uint16 = NoBlock
		var loopOnTrue bool
		var topTested bool

		isColdTrap := func(bid uint16) bool {
			if bid == NoBlock || int(bid) >= len(f.Blocks) {
				return false
			}
			tb := &f.Blocks[bid]
			if tb.Term != TermTrap || len(tb.Phis) != 0 {
				return false
			}
			for _, nid := range tb.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop && nd.Op != OpUnreachable {
					return false
				}
			}
			return true
		}

		if hdr.Term == TermBranch && hdr.TermCond != NoVal && (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
			loopBlks[0] = hdrID
			nLoopBlks = 1
			latchID = hdrID
			condBlkID = hdrID
			if hdr.Succ0 == hdrID {
				loopOnTrue = true
				exitID = hdr.Succ1
			} else {
				loopOnTrue = false
				exitID = hdr.Succ0
			}
		} else if hdr.Term == TermBranch && hdr.TermCond != NoVal && hdr.Succ0 != NoBlock && hdr.Succ1 != NoBlock && hdr.Succ0 != hdr.Succ1 {
			// Check 2-block top-tested loop: hdr -> body -> hdr (with hdr -> exit).
			checkTop := func(cand, ex uint16, onTrue bool) bool {
				cb := &f.Blocks[cand]
				if !cb.IsLoopHdr && len(cb.Preds) == 1 && cb.Preds[0] == hdrID && len(cb.Phis) == 0 && cb.Term == TermJump && cb.Succ0 == hdrID {
					loopBlks[0] = hdrID
					loopBlks[1] = cand
					nLoopBlks = 2
					latchID = cand
					condBlkID = hdrID
					exitID = ex
					loopOnTrue = onTrue
					topTested = true
					return true
				}
				return false
			}
			if !checkTop(hdr.Succ0, hdr.Succ1, true) {
				checkTop(hdr.Succ1, hdr.Succ0, false)
			}
		}
		if latchID == NoBlock {
			cur := hdrID
			loopBlks[0] = hdrID
			nLoopBlks = 1
			for nLoopBlks < len(loopBlks) {
				cb := &f.Blocks[cur]
				if cb.Term == TermJump {
					nxt := cb.Succ0
					if nxt == NoBlock || nxt == cur || nxt == hdrID {
						break
					}
					nb := &f.Blocks[nxt]
					if nb.IsLoopHdr || len(nb.Preds) != 1 || nb.Preds[0] != cur || len(nb.Phis) != 0 {
						break
					}
					loopBlks[nLoopBlks] = nxt
					nLoopBlks++
					cur = nxt
					continue
				}
				if cb.Term == TermBranch && cb.TermCond != NoVal && cb.Succ0 != cb.Succ1 {
					if cb.Succ0 == hdrID && cb.Succ1 != NoBlock {
						latchID, condBlkID, exitID, loopOnTrue = cur, cur, cb.Succ1, true
						break
					}
					if cb.Succ1 == hdrID && cb.Succ0 != NoBlock {
						latchID, condBlkID, exitID, loopOnTrue = cur, cur, cb.Succ0, false
						break
					}
					// Follow linear body past a cold trap exit (e.g. Swift/Rust overflow check).
					var nxt uint16 = NoBlock
					if isColdTrap(cb.Succ1) {
						nxt = cb.Succ0
					} else if isColdTrap(cb.Succ0) {
						nxt = cb.Succ1
					}
					if nxt == NoBlock || nxt == cur || nxt == hdrID {
						break
					}
					nb := &f.Blocks[nxt]
					if nb.IsLoopHdr || len(nb.Preds) != 1 || nb.Preds[0] != cur || len(nb.Phis) != 0 {
						break
					}
					loopBlks[nLoopBlks] = nxt
					nLoopBlks++
					cur = nxt
					continue
				}
				break
			}
		}
		if latchID == NoBlock || exitID == NoBlock || exitID == hdrID {
			continue
		}
		// Require single preheader jumping unconditionally to hdrID.
		var preID uint16 = NoBlock
		if hdr.Preds[0] == latchID && hdr.Preds[1] != latchID {
			preID = hdr.Preds[1]
		} else if hdr.Preds[1] == latchID && hdr.Preds[0] != latchID {
			preID = hdr.Preds[0]
		} else {
			continue
		}
		if preID == NoBlock || f.Blocks[preID].Term != TermJump || f.Blocks[preID].Succ0 != hdrID {
			continue
		}
		// Keep exit rewriting simple: exitID must have condBlkID as its sole predecessor.
		if len(f.Blocks[exitID].Preds) != 1 || f.Blocks[exitID].Preds[0] != condBlkID || len(f.Blocks[exitID].Phis) != 0 {
			continue
		}

		inLoop := func(bid uint16) bool {
			for i := 0; i < nLoopBlks; i++ {
				if loopBlks[i] == bid {
					return true
				}
			}
			return false
		}
		isInv := func(v uint16) bool {
			return v != NoVal && int(v) < len(f.Nodes) && !f.Nodes[v].Dead && !inLoop(f.Nodes[v].Block)
		}

		// Scan loop body: forbid calls/mem.grow/bulk-mem/throw/GC and bound node count.
		totalNodes := 0
		okBody := true
		hasMemOp := false
		for bi := 0; bi < nLoopBlks; bi++ {
			b := &f.Blocks[loopBlks[bi]]
			totalNodes += len(b.Nodes)
			if totalNodes > 220 {
				okBody = false
				break
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpMemGrow, OpMemCopy, OpMemFill, OpThrow,
					OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpSpillGap, OpReloadGap:
					okBody = false
				case OpLoad, OpStore:
					hasMemOp = true
				}
				if !okBody {
					break
				}
			}
			if !okBody {
				break
			}
		}
		if !okBody || !hasMemOp || len(f.Nodes)+totalNodes+80 >= MaxNodes || len(f.Blocks)+nLoopBlks+4 >= MaxBlocks {
			continue
		}

		// Collect live header Phis.
		type phiRec struct {
			id, initV, nextV uint16
			typ              MachineType
			step             int64
			hasStep          bool
		}
		var phis [20]phiRec
		nPhis := 0
		nGPPhis := 0
		okPhis := true
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead {
				continue
			}
			if pn.Op != OpPhi || nPhis >= len(phis) {
				okPhis = false
				break
			}
			if !pn.Typ.IsFPBank() {
				nGPPhis++
			}
			p := &f.Phis[pn.Arg0]
			var initV, nextV uint16 = NoVal, NoVal
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == latchID {
					nextV = inp.Val
				}
			}
			if initV == NoVal || nextV == NoVal {
				okPhis = false
				break
			}
			pr := phiRec{id: pnid, initV: initV, nextV: nextV, typ: pn.Typ}
			if pn.Typ == MtI64 && !f.Nodes[nextV].Dead && inLoop(f.Nodes[nextV].Block) {
				nn := &f.Nodes[nextV]
				if nn.Op == OpI64Add {
					if nn.Arg0 == pnid && f.Nodes[nn.Arg1].Op == OpConstI64 {
						pr.step, pr.hasStep = int64(f.Nodes[nn.Arg1].Imm64), true
					} else if nn.Arg1 == pnid && f.Nodes[nn.Arg0].Op == OpConstI64 {
						pr.step, pr.hasStep = int64(f.Nodes[nn.Arg0].Imm64), true
					}
				} else if nn.Op == OpI64Sub && nn.Arg0 == pnid && f.Nodes[nn.Arg1].Op == OpConstI64 {
					pr.step, pr.hasStep = -int64(f.Nodes[nn.Arg1].Imm64), true
				}
			}
			phis[nPhis] = pr
			nPhis++
		}
		if !okPhis || nPhis == 0 {
			continue
		}

		// Identify the counted MtI64 induction variable controlling condBlkID.TermCond.
		condBlk := &f.Blocks[condBlkID]
		condNd := &f.Nodes[condBlk.TermCond]
		if condNd.Dead || !inLoop(condNd.Block) {
			continue
		}
		ivIdx := -1
		var ivCmpOp Op // normalized continue op: OpI64LtU, OpI64LtS, OpI64Ne, OpI64GtS, OpI64GtU
		var ivLim uint16 = NoVal
		var ivNeg bool
		var ivStepShift uint64
		for pi := 0; pi < nPhis; pi++ {
			pr := phis[pi]
			if !pr.hasStep {
				continue
			}
			isPow2Step := pr.step == 1 || pr.step == 2 || pr.step == 4 || pr.step == 8 || pr.step == 16 || pr.step == 32
			if !isPow2Step && pr.step != -1 {
				continue
			}
			testV := pr.nextV
			if topTested {
				testV = pr.id
			}
			var op Op
			var lim uint16 = NoVal
			implicitZero := false
			if condNd.Op == OpI64Eqz && condNd.Arg0 == testV && !loopOnTrue {
				op, implicitZero = OpI64Ne, true
			} else if condNd.Arg0 == testV && condNd.Arg1 != NoVal {
				op, lim = condNd.Op, condNd.Arg1
				if !loopOnTrue {
					op = invertCmpOp64(op)
				}
			} else if condNd.Arg1 == testV && condNd.Arg0 != NoVal {
				op, lim = condNd.Op, condNd.Arg0
				if !loopOnTrue {
					op = invertCmpOp64(op)
				}
				op = swapCmpOp64(op)
			} else {
				continue
			}
			if pr.step == -1 {
				isZero := implicitZero || (lim != NoVal && f.Nodes[lim].Op == OpConstI64 && f.Nodes[lim].Imm64 == 0)
				if !isZero || (op != OpI64Ne && op != OpI64GtS && op != OpI64GtU) {
					continue
				}
				ivIdx, ivCmpOp, ivLim, ivNeg = pi, op, NoVal, true
				break
			}
			if op != OpI64LtU && op != OpI64LtS && op != OpI64Ne {
				continue
			}
			if !implicitZero && (lim == NoVal || !isInv(lim)) {
				continue
			}
			var sh uint64
			for s := pr.step; s > 1; s >>= 1 {
				sh++
			}
			ivIdx, ivCmpOp, ivLim, ivNeg, ivStepShift = pi, op, lim, false, sh
			break
		}
		if ivIdx < 0 {
			continue
		}

		// Match linear Memory64 streams:
		//   kind 0: direct stepping pointer Phi p_k (step > 0, <= 256)
		//   kind 1: base + (iv << sh) (when !ivNeg && ivStep*2^sh <= 256)
		//   kind 2: loop-invariant Memory64 address (stride == 0, single OpHostBase in preheader)
		type streamSpec struct {
			kind      uint8  // 0 = ptrPhi, 1 = base+(iv<<sh), 2 = invariant
			ptrPhiIdx int    // phi index for kind 0
			baseNode  uint16 // invariant base for kind 1/2 (NoVal if none)
			scaleSh   uint64 // shift for kind 1
			stride    uint64 // byte advance per iteration (0 for kind 2)
			maxEnd    uint64 // max(nd.Imm32 + elemSize)
			uses      []uint16
		}
		var streams [6]streamSpec
		nStreams := 0

		memSizeOf := func(sub uint8) uint64 {
			switch sub &^ MemFlagMask {
			case MemI8U, MemI8S:
				return 1
			case MemI16U, MemI16S:
				return 2
			case MemI32, MemI32U, MemI32S, MemF32:
				return 4
			case MemI64, MemF64:
				return 8
			case MemV128:
				return 16
			}
			return 0
		}
		offEncodable := func(off uint32, sz uint64) bool {
			if off == 0 {
				return true
			}
			return off <= 4095 && sz > 0 && uint64(off)%sz == 0
		}

		findOrAddPtrStream := func(pIdx int, nid uint16, endOff uint64) {
			for si := 0; si < nStreams; si++ {
				if streams[si].kind == 0 && streams[si].ptrPhiIdx == pIdx {
					if endOff > streams[si].maxEnd {
						streams[si].maxEnd = endOff
					}
					streams[si].uses = append(streams[si].uses, nid)
					return
				}
			}
			if nStreams >= len(streams) {
				return
			}
			streams[nStreams] = streamSpec{
				kind:      0,
				ptrPhiIdx: pIdx,
				stride:    uint64(phis[pIdx].step),
				maxEnd:    endOff,
				uses:      []uint16{nid},
			}
			nStreams++
		}

		findOrAddIdxStream := func(base uint16, sh uint64, stride uint64, nid uint16, endOff uint64) {
			for si := 0; si < nStreams; si++ {
				if streams[si].kind == 1 && streams[si].baseNode == base && streams[si].scaleSh == sh {
					if endOff > streams[si].maxEnd {
						streams[si].maxEnd = endOff
					}
					streams[si].uses = append(streams[si].uses, nid)
					return
				}
			}
			if nStreams >= len(streams) {
				return
			}
			streams[nStreams] = streamSpec{
				kind:     1,
				baseNode: base,
				scaleSh:  sh,
				stride:   stride,
				maxEnd:   endOff,
				uses:     []uint16{nid},
			}
			nStreams++
		}

		findOrAddInvStream := func(base uint16, nid uint16, endOff uint64) {
			for si := 0; si < nStreams; si++ {
				if streams[si].kind == 2 && streams[si].baseNode == base {
					if endOff > streams[si].maxEnd {
						streams[si].maxEnd = endOff
					}
					streams[si].uses = append(streams[si].uses, nid)
					return
				}
			}
			if nStreams >= len(streams) {
				return
			}
			streams[nStreams] = streamSpec{
				kind:     2,
				baseNode: base,
				stride:   0,
				maxEnd:   endOff,
				uses:     []uint16{nid},
			}
			nStreams++
		}

		ivPhiID := phis[ivIdx].id
		ivStep := phis[ivIdx].step
		for bi := 0; bi < nLoopBlks; bi++ {
			for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || (nd.Sub&MemFlagMask) != 0 {
					continue
				}
				sz := memSizeOf(nd.Sub)
				if sz == 0 || !offEncodable(nd.Imm32, sz) {
					continue
				}
				endOff := uint64(nd.Imm32) + sz
				addrV := nd.Arg0
				// Form 0: direct stepping pointer Phi.
				matchedPtr := false
				for pi := 0; pi < nPhis; pi++ {
					if phis[pi].id == addrV && phis[pi].hasStep && phis[pi].step > 0 && phis[pi].step <= 256 {
						findOrAddPtrStream(pi, nid, endOff)
						matchedPtr = true
						break
					}
				}
				if matchedPtr {
					continue
				}
				// Form 2: loop-invariant Memory64 address (zero-stride OpHostBase in preheader).
				if isInv(addrV) && f.Nodes[addrV].Typ == MtI64 {
					findOrAddInvStream(addrV, nid, endOff)
					continue
				}
				// Form 1: [base +] (iv << sh) when !ivNeg && ivStep*2^sh <= 256.
				if !ivNeg && ivStep > 0 && addrV != NoVal && int(addrV) < len(f.Nodes) {
					an := &f.Nodes[addrV]
					if !an.Dead && an.Op == OpI64Shl && an.Arg0 == ivPhiID && f.Nodes[an.Arg1].Op == OpConstI64 {
						sh := f.Nodes[an.Arg1].Imm64 & 63
						if sh <= 4 && (uint64(ivStep)<<sh) <= 256 {
							findOrAddIdxStream(NoVal, sh, uint64(ivStep)<<sh, nid, endOff)
						}
					} else if !an.Dead && an.Op == OpI64Add {
						matchScaled := func(t uint16) (uint64, bool) {
							if t == ivPhiID {
								return 0, true
							}
							tn := &f.Nodes[t]
							if !tn.Dead && tn.Op == OpI64Shl && tn.Arg0 == ivPhiID && f.Nodes[tn.Arg1].Op == OpConstI64 {
								sh := tn.Arg1
								s := f.Nodes[sh].Imm64 & 63
								if s <= 4 {
									return s, true
								}
							}
							return 0, false
						}
						if sh, ok := matchScaled(an.Arg0); ok && isInv(an.Arg1) && (uint64(ivStep)<<sh) <= 256 {
							findOrAddIdxStream(an.Arg1, sh, uint64(ivStep)<<sh, nid, endOff)
						} else if sh, ok := matchScaled(an.Arg1); ok && isInv(an.Arg0) && (uint64(ivStep)<<sh) <= 256 {
							findOrAddIdxStream(an.Arg0, sh, uint64(ivStep)<<sh, nid, endOff)
						}
					}
				}
			}
		}
		maxGPBudget := 9
		if f.target().Arch == ArchARM64 {
			maxGPBudget = 12
		}
		nStepping := 0
		for si := 0; si < nStreams; si++ {
			if streams[si].kind != 2 {
				nStepping++
			}
		}
		if nStreams == 0 || nGPPhis+nStepping > maxGPBudget {
			continue
		}

		// Find all values defined inside the loop that are used outside the loop
		// (so we can merge them via 2-input Phis in joinExit).
		var escapes []uint16
		escSeen := make(map[uint16]bool, 8)
		noteEsc := func(v uint16) {
			if v != NoVal && int(v) < len(f.Nodes) && inLoop(f.Nodes[v].Block) && !escSeen[v] {
				escSeen[v] = true
				escapes = append(escapes, v)
			}
		}
		for _, obid := range f.RPO {
			if inLoop(obid) {
				continue
			}
			ob := &f.Blocks[obid]
			if ob.TermCond != NoVal {
				noteEsc(ob.TermCond)
			}
			for _, pnid := range ob.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead {
					continue
				}
				p := &f.Phis[pn.Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					noteEsc(f.PhiInputs[p.InStart+uint32(k)].Val)
				}
			}
			for _, nid := range ob.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) { noteEsc(*vp) })
			}
		}
		if len(escapes) > 12 {
			continue
		}

		// =========================================================================
		// Emit preheader range & wraparound guard in preID.
		// =========================================================================
		addPre := func(nd Node) uint16 {
			id := uint16(len(f.Nodes))
			nd.Block = preID
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[preID].Nodes, id)
			return id
		}
		mkConst64 := func(v uint64) uint16 {
			return addPre(Node{Op: OpConstI64, Typ: MtI64, Imm64: v, Remat: true})
		}

		ivInit := phis[ivIdx].initV
		var tripCnt uint16
		var okCond uint16
		if ivNeg {
			tripCnt = ivInit
			if ivCmpOp == OpI64GtS {
				okCond = addPre(Node{Op: OpI64GtS, Typ: MtI32, Arg0: tripCnt, Arg1: mkConst64(0)})
			} else {
				okCond = addPre(Node{Op: OpI64Ne, Typ: MtI32, Arg0: tripCnt, Arg1: mkConst64(0)})
			}
		} else {
			limV := ivLim
			if limV == NoVal {
				limV = mkConst64(0)
			}
			switch ivCmpOp {
			case OpI64LtS:
				okCond = addPre(Node{Op: OpI64LtS, Typ: MtI32, Arg0: ivInit, Arg1: limV})
			case OpI64LtU:
				okCond = addPre(Node{Op: OpI64LtU, Typ: MtI32, Arg0: ivInit, Arg1: limV})
			default: // OpI64Ne
				okCond = addPre(Node{Op: OpI64LtU, Typ: MtI32, Arg0: ivInit, Arg1: limV})
			}
			span := addPre(Node{Op: OpI64Sub, Typ: MtI64, Arg0: limV, Arg1: ivInit})
			if ivStep == 1 {
				tripCnt = span
			} else {
				if ivCmpOp == OpI64Ne {
					remMask := addPre(Node{Op: OpI64And, Typ: MtI64, Arg0: span, Arg1: mkConst64(uint64(ivStep - 1))})
					divOK := addPre(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: remMask})
					okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: divOK})
				}
				spanM1 := addPre(Node{Op: OpI64Sub, Typ: MtI64, Arg0: span, Arg1: mkConst64(1)})
				shr := addPre(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: spanM1, Arg1: mkConst64(ivStepShift)})
				tripCnt = addPre(Node{Op: OpI64Add, Typ: MtI64, Arg0: shr, Arg1: mkConst64(1)})
			}
		}
		// Require 4 <= tripCnt <= 0x0FFF_FFFF (avoids guard cost on tiny loops and guarantees
		// (tripCnt-1)*stride + maxEnd cannot overflow uint64).
		geMin := addPre(Node{Op: OpI64GeU, Typ: MtI32, Arg0: tripCnt, Arg1: mkConst64(4)})
		leMax := addPre(Node{Op: OpI64LeU, Typ: MtI32, Arg0: tripCnt, Arg1: mkConst64(0x0FFF_FFFF)})
		okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: geMin})
		okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: leMax})

		tripM1 := addPre(Node{Op: OpI64Sub, Typ: MtI64, Arg0: tripCnt, Arg1: mkConst64(1)})
		memSz := addPre(Node{Op: OpMemSize, Typ: MtI64})
		memBytes := addPre(Node{Op: OpI64Shl, Typ: MtI64, Arg0: memSz, Arg1: mkConst64(16)})

		var streamHostInit [6]uint16
		for si := 0; si < nStreams; si++ {
			st := &streams[si]
			var startAddr uint16
			if st.kind == 0 {
				startAddr = phis[st.ptrPhiIdx].initV
			} else if st.kind == 2 {
				startAddr = st.baseNode
			} else {
				var scaledInit uint16
				if st.scaleSh == 0 {
					scaledInit = ivInit
				} else {
					scaledInit = addPre(Node{Op: OpI64Shl, Typ: MtI64, Arg0: ivInit, Arg1: mkConst64(st.scaleSh)})
					// Verify ivInit << sh did not wrap 64-bit.
					unsh := addPre(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: scaledInit, Arg1: mkConst64(st.scaleSh)})
					noShWrap := addPre(Node{Op: OpI64Eq, Typ: MtI32, Arg0: unsh, Arg1: ivInit})
					okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: noShWrap})
				}
				if st.baseNode == NoVal {
					startAddr = scaledInit
				} else {
					startAddr = addPre(Node{Op: OpI64Add, Typ: MtI64, Arg0: st.baseNode, Arg1: scaledInit})
					noAddWrap := addPre(Node{Op: OpI64GeU, Typ: MtI32, Arg0: startAddr, Arg1: st.baseNode})
					okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: noAddWrap})
				}
			}
			// byteSpan = (tripCnt - 1) * stride + maxEnd (cannot overflow uint64 since tripM1 <= 0x0FFFFFFF, stride <= 256).
			var spanBytes uint16
			if st.stride == 0 {
				spanBytes = mkConst64(st.maxEnd)
			} else {
				var iterBytes uint16
				if st.stride == 1 {
					iterBytes = tripM1
				} else if st.stride&(st.stride-1) == 0 {
					var sh uint64
					for s := st.stride; s > 1; s >>= 1 {
						sh++
					}
					iterBytes = addPre(Node{Op: OpI64Shl, Typ: MtI64, Arg0: tripM1, Arg1: mkConst64(sh)})
				} else {
					iterBytes = addPre(Node{Op: OpI64Mul, Typ: MtI64, Arg0: tripM1, Arg1: mkConst64(st.stride)})
				}
				spanBytes = addPre(Node{Op: OpI64Add, Typ: MtI64, Arg0: iterBytes, Arg1: mkConst64(st.maxEnd)})
			}
			endAddr := addPre(Node{Op: OpI64Add, Typ: MtI64, Arg0: startAddr, Arg1: spanBytes})
			noWrap := addPre(Node{Op: OpI64GeU, Typ: MtI32, Arg0: endAddr, Arg1: startAddr})
			inBnd := addPre(Node{Op: OpI64LeU, Typ: MtI32, Arg0: endAddr, Arg1: memBytes})
			okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: noWrap})
			okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: inBnd})
			streamHostInit[si] = addPre(Node{Op: OpHostBase, Typ: MtI64, Arg0: startAddr, Arg1: NoVal})
		}

		// =========================================================================
		// Clone loop blocks into fastBlks[0..nLoopBlks-1] with host pointer Phis!
		// =========================================================================
		var fastBlks [8]uint16
		blkMap := make(map[uint16]uint16, nLoopBlks)
		for bi := 0; bi < nLoopBlks; bi++ {
			origB := &f.Blocks[loopBlks[bi]]
			fbID := uint16(len(f.Blocks))
			fastBlks[bi] = fbID
			blkMap[loopBlks[bi]] = fbID
			f.AppendBlock(Block{
				ID:        fbID,
				LoopDepth: origB.LoopDepth,
				IsLoopHdr: origB.IsLoopHdr,
				Term:      origB.Term,
				Succ0:     origB.Succ0,
				Succ1:     origB.Succ1,
			})
		}
		fastHdrID := fastBlks[0]
		fastLatchID := fastBlks[nLoopBlks-1]

		valMap := make(map[uint16]uint16, totalNodes+nPhis)
		remapV := func(v uint16) uint16 {
			if nv, ok := valMap[v]; ok {
				return nv
			}
			return v
		}

		// Clone header Phis first (inputs patched after body nodes are cloned).
		for pi := 0; pi < nPhis; pi++ {
			origPN := f.Nodes[phis[pi].id]
			newPNID := uint16(len(f.Nodes))
			phiDataIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppend(f.Slab,

				f.PhiInputs,
				PhiInput{Pred: preID, Val: phis[pi].initV},
				PhiInput{Pred: fastLatchID, Val: NoVal},
			)
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{ValID: newPNID, Local: 0xFFFF, Typ: origPN.Typ, Block: fastHdrID, InStart: inStart, InCount: 2, InCap: 2})
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpPhi, Typ: origPN.Typ, Arg0: phiDataIdx, Arg1: NoVal,
					Block: fastHdrID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			f.Blocks[fastHdrID].Phis = SlabAppendOne(f.Slab,

				f.Blocks[fastHdrID].Phis, newPNID)
			valMap[phis[pi].id] = newPNID
		}

		// Add host-pointer Phis for each stepping promoted stream (invariant kind 2 reuses streamHostInit directly).
		var streamHostPhi [6]uint16
		var streamHostPhiDesc [6]uint16
		for si := 0; si < nStreams; si++ {
			if streams[si].kind == 2 {
				streamHostPhi[si] = streamHostInit[si]
				continue
			}
			hpID := uint16(len(f.Nodes))
			phiDataIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppend(f.Slab,

				f.PhiInputs,
				PhiInput{Pred: preID, Val: streamHostInit[si]},
				PhiInput{Pred: fastLatchID, Val: NoVal},
			)
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{ValID: hpID, Local: 0xFFFF, Typ: MtI64, Block: fastHdrID, InStart: inStart, InCount: 2, InCap: 2})
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpPhi, Typ: MtI64, Arg0: phiDataIdx, Arg1: NoVal,
					Block: fastHdrID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			f.Blocks[fastHdrID].Phis = SlabAppendOne(f.Slab,

				f.Blocks[fastHdrID].Phis, hpID)
			streamHostPhi[si] = hpID
			streamHostPhiDesc[si] = phiDataIdx
		}

		// Map each promoted load/store node ID -> stream index.
		nodeStream := make(map[uint16]int, 16)
		for si := 0; si < nStreams; si++ {
			for _, nid := range streams[si].uses {
				nodeStream[nid] = si
			}
		}

		// Clone body nodes in order, rewriting promoted loads/stores to MemHostBaseFlag!
		for bi := 0; bi < nLoopBlks; bi++ {
			origB := &f.Blocks[loopBlks[bi]]
			fbID := fastBlks[bi]
			for _, nid := range origB.Nodes {
				origN := f.Nodes[nid]
				if origN.Dead {
					continue
				}
				nn := origN
				nn.Block = fbID
				nn.PhysReg = RegNone
				nn.HomeSlot = NoSlot
				f.RemapNodeArgs(&nn, remapV)
				if si, ok := nodeStream[nid]; ok {
					nn.Arg0 = streamHostPhi[si]
					nn.Sub |= MemHostBaseFlag
				}
				newID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, nn)
				f.Blocks[fbID].Nodes = SlabAppendOne(f.Slab,

					f.Blocks[fbID].Nodes, newID)
				valMap[nid] = newID
			}
			// Wire successors and TermCond.
			fb := &f.Blocks[fbID]
			if origB.TermCond != NoVal {
				fb.TermCond = remapV(origB.TermCond)
			}
			if ns0, ok := blkMap[origB.Succ0]; ok {
				fb.Succ0 = ns0
			}
			if ns1, ok := blkMap[origB.Succ1]; ok {
				fb.Succ1 = ns1
			}
			// If a cold trap successor is shared, add fbID to its Preds.
			if fb.Succ0 != NoBlock && !inLoop(origB.Succ0) && origB.Succ0 != exitID {
				f.Blocks[fb.Succ0].Preds = SlabAppendOne(f.Slab, f.Blocks[fb.Succ0].Preds, fbID)
			}
			if fb.Succ1 != NoBlock && !inLoop(origB.Succ1) && origB.Succ1 != exitID {
				f.Blocks[fb.Succ1].Preds = SlabAppendOne(f.Slab, f.Blocks[fb.Succ1].Preds, fbID)
			}
		}

		// Emit host-pointer step nodes in fastLatchID and patch all fastHdr Phis.
		for si := 0; si < nStreams; si++ {
			if streams[si].kind == 2 {
				continue
			}
			cID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpConstI64, Typ: MtI64, Imm64: streams[si].stride,
					Block: fastLatchID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
			stepID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpI64Add, Typ: MtI64, Arg0: streamHostPhi[si], Arg1: cID,
					Block: fastLatchID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			f.Blocks[fastLatchID].Nodes = SlabAppend(f.Slab,

				f.Blocks[fastLatchID].Nodes, cID, stepID)
			pd := &f.Phis[streamHostPhiDesc[si]]
			f.PhiInputs[pd.InStart+1].Val = stepID
		}
		for pi := 0; pi < nPhis; pi++ {
			newPN := &f.Nodes[valMap[phis[pi].id]]
			pd := &f.Phis[newPN.Arg0]
			f.PhiInputs[pd.InStart+1].Val = remapV(phis[pi].nextV)
		}

		// Wire fastBlks Preds.
		f.Blocks[fastHdrID].Preds = SlabAppendOne(f.Slab, SlabAppendOne(f.Slab, nil, preID), fastLatchID)
		for bi := 1; bi < nLoopBlks; bi++ {
			f.Blocks[fastBlks[bi]].Preds = SlabAppendOne(f.Slab, nil, fastBlks[bi-1])
		}

		// Wire preID -> okCond ? fastHdrID : hdrID.
		preBlk := &f.Blocks[preID]
		preBlk.Term = TermBranch
		preBlk.TermCond = okCond
		preBlk.Succ0 = fastHdrID
		preBlk.Succ1 = hdrID

		// Wire exitID Preds and merge any escaping loop values via 2-input Phis in exitID.
		fastExitPred := fastLatchID
		if topTested {
			fastExitPred = fastHdrID
		}
		f.Blocks[exitID].Preds = SlabAppendOne(f.Slab, f.Blocks[exitID].Preds, fastExitPred)
		if len(escapes) > 0 {
			escMap := make(map[uint16]uint16, len(escapes))
			for _, ev := range escapes {
				fv := remapV(ev)
				epID := uint16(len(f.Nodes))
				phiDataIdx := uint16(len(f.Phis))
				inStart := uint32(len(f.PhiInputs))
				f.PhiInputs = SlabAppend(f.Slab,

					f.PhiInputs,
					PhiInput{Pred: condBlkID, Val: ev},
					PhiInput{Pred: fastExitPred, Val: fv},
				)
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{ValID: epID, Local: 0xFFFF, Typ: f.Nodes[ev].Typ, Block: exitID, InStart: inStart, InCount: 2, InCap: 2})
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpPhi, Typ: f.Nodes[ev].Typ, Arg0: phiDataIdx, Arg1: NoVal,
						Block: exitID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.Blocks[exitID].Phis = SlabAppendOne(f.Slab,

					f.Blocks[exitID].Phis, epID)
				escMap[ev] = epID
			}
			// Rewrite all uses of escaping values in non-loop blocks (excluding exitID's new Phis).
			isFastBlk := func(bid uint16) bool {
				for bi := 0; bi < nLoopBlks; bi++ {
					if fastBlks[bi] == bid {
						return true
					}
				}
				return false
			}
			for bi := range f.Blocks {
				bid := uint16(bi)
				if inLoop(bid) || isFastBlk(bid) {
					continue
				}
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					if nv, ok := escMap[b.TermCond]; ok {
						b.TermCond = nv
					}
				}
				if bid != exitID {
					for _, pnid := range b.Phis {
						pn := &f.Nodes[pnid]
						if pn.Dead {
							continue
						}
						p := &f.Phis[pn.Arg0]
						for k := uint16(0); k < p.InCount; k++ {
							ip := &f.PhiInputs[p.InStart+uint32(k)]
							if nv, ok := escMap[ip.Val]; ok {
								ip.Val = nv
							}
						}
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					f.VisitNodeArgs(nd, func(vp *uint16) {
						if nv, ok := escMap[*vp]; ok {
							*vp = nv
						}
					})
				}
			}
		}

		changed = true
	}

	if changed {
		f.ComputeRPO()
	}
	return changed
}

func invertCmpOp64(op Op) Op {
	switch op {
	case OpI64Eq:
		return OpI64Ne
	case OpI64Ne:
		return OpI64Eq
	case OpI64LtS:
		return OpI64GeS
	case OpI64GeS:
		return OpI64LtS
	case OpI64GtS:
		return OpI64LeS
	case OpI64LeS:
		return OpI64GtS
	case OpI64LtU:
		return OpI64GeU
	case OpI64GeU:
		return OpI64LtU
	case OpI64GtU:
		return OpI64LeU
	case OpI64LeU:
		return OpI64GtU
	}
	return OpNop
}

func swapCmpOp64(op Op) Op {
	switch op {
	case OpI64LtS:
		return OpI64GtS
	case OpI64LeS:
		return OpI64GeS
	case OpI64GtS:
		return OpI64LtS
	case OpI64GeS:
		return OpI64LeS
	case OpI64LtU:
		return OpI64GtU
	case OpI64LeU:
		return OpI64GeU
	case OpI64GtU:
		return OpI64LtU
	case OpI64GeU:
		return OpI64LeU
	case OpI64Eq, OpI64Ne:
		return op
	}
	return OpNop
}
