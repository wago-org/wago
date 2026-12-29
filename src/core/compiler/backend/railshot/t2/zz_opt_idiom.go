// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

// recognizeLoopIdioms detects single-block memset and memcpy/memmove scalar
// loops (including MVP-lowered bulk-memory loops) and routes them through
// native OpMemFill / OpMemCopy on a guarded fast path, falling back to the
// original scalar loop if any bounds, wraparound, or overlap guard fails so
// trap and partial-write semantics remain bit-for-bit spec-identical.
//
//go:noinline
func (zc *zRareFunc) recognizeLoopIdioms() bool {
	f := zc.Func
	if len(f.Blocks) < 2 || len(f.RPO) < 2 || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	if len(f.Blocks) >= MaxBlocks-8 {
		return false
	}
	is64 := f.MemAddr64
	addrTyp := MtI32
	constOp, addOp, subOp, shlOp := OpConstI32, OpI32Add, OpI32Sub, OpI32Shl
	eqzOp, eqOp, neOp := OpI32Eqz, OpI32Eq, OpI32Ne
	ltUOp, ltSOp, leUOp, geUOp, geSOp, gtUOp, gtSOp := OpI32LtU, OpI32LtS, OpI32LeU, OpI32GeU, OpI32GeS, OpI32GtU, OpI32GtS
	shMask := uint64(31)
	if is64 {
		addrTyp = MtI64
		constOp, addOp, subOp, shlOp = OpConstI64, OpI64Add, OpI64Sub, OpI64Shl
		eqzOp, eqOp, neOp = OpI64Eqz, OpI64Eq, OpI64Ne
		ltUOp, ltSOp, leUOp, geUOp, geSOp, gtUOp, gtSOp = OpI64LtU, OpI64LtS, OpI64LeU, OpI64GeU, OpI64GeS, OpI64GtU, OpI64GtS
		shMask = 63
	}

	// Build a quick outside-block use check by scanning all nodes/phis once?
	// We only check loops that match an idiom, so defer the scan until a match.
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	changed := false
	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)

	for _, hdrID := range origRPO {
		if len(f.Nodes) >= MaxNodes-64 || len(f.Blocks) >= MaxBlocks-8 {
			break
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal {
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
		if len(f.Blocks[exitID].Phis) != 0 {
			continue
		}

		// Collect live phis and classify nodes in hdr.
		type phiRec struct {
			id, initV, nextV uint16
		}
		var phis [4]phiRec
		nPhis := 0
		okPhis := true
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead {
				continue
			}
			if pn.Op != OpPhi || pn.Typ != addrTyp || nPhis >= len(phis) {
				okPhis = false
				break
			}
			p := &f.Phis[pn.Arg0]
			var initV, nextV uint16 = NoVal, NoVal
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == hdrID {
					nextV = inp.Val
				}
			}
			if initV == NoVal || nextV == NoVal {
				okPhis = false
				break
			}
			phis[nPhis] = phiRec{id: pnid, initV: initV, nextV: nextV}
			nPhis++
		}
		if !okPhis || nPhis == 0 || nPhis > 3 {
			continue
		}

		var storeID uint16 = NoVal
		var loadID uint16 = NoVal
		okBody := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpStore:
				if storeID != NoVal || nd.Sub&MemFlagMask != 0 {
					okBody = false
				}
				storeID = nid
			case OpLoad:
				if loadID != NoVal || nd.Sub&MemFlagMask != 0 {
					okBody = false
				}
				loadID = nid
			case OpConstI32, OpConstI64, OpCopy,
				OpI32Add, OpI32Sub, OpI32Shl,
				OpI32Eq, OpI32Ne, OpI32Eqz, OpI32LtU, OpI32LtS, OpI32LeU, OpI32LeS, OpI32GtU, OpI32GtS, OpI32GeU, OpI32GeS,
				OpI64Add, OpI64Sub, OpI64Shl,
				OpI64Eq, OpI64Ne, OpI64Eqz, OpI64LtU, OpI64LtS, OpI64LeU, OpI64LeS, OpI64GtU, OpI64GtS, OpI64GeU, OpI64GeS:
			default:
				okBody = false
			}
			if !okBody {
				break
			}
		}
		if !okBody || storeID == NoVal {
			continue
		}

		isInv := func(v uint16) bool {
			return v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block != hdrID
		}
		unwrapConstAddr := func(v uint16) (uint64, bool) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return 0, false
			}
			nd := &f.Nodes[v]
			if nd.Op == constOp {
				if is64 {
					return nd.Imm64, true
				}
				return uint64(uint32(nd.Imm64)), true
			}
			return 0, false
		}
		// matchStep checks if nextV == phiID + step (returns stepVal, isConst, constStep).
		matchAddStep := func(phiID, nextV uint16) (stepV uint16, constStep int64, isConst bool, ok bool) {
			if nextV == NoVal || int(nextV) >= len(f.Nodes) {
				return NoVal, 0, false, false
			}
			nn := &f.Nodes[nextV]
			if nn.Op == addOp {
				var other uint16
				if nn.Arg0 == phiID {
					other = nn.Arg1
				} else if nn.Arg1 == phiID {
					other = nn.Arg0
				} else {
					return NoVal, 0, false, false
				}
				if c, okC := unwrapConstAddr(other); okC {
					if is64 {
						return other, int64(c), true, true
					}
					return other, int64(int32(c)), true, true
				}
				if isInv(other) {
					return other, 0, false, true
				}
			} else if nn.Op == subOp && nn.Arg0 == phiID {
				if c, okC := unwrapConstAddr(nn.Arg1); okC {
					if is64 {
						return NoVal, -int64(c), true, true
					}
					return NoVal, -int64(int32(c)), true, true
				}
			}
			return NoVal, 0, false, false
		}
		// matchBasePlusScaled matches addr == base + (idx << sh) or base + idx or idx itself.
		matchAddr := func(addrV, idxV uint16, wantShift uint32) (baseV uint16, hasBase bool, ok bool) {
			if wantShift == 0 && addrV == idxV {
				return NoVal, false, true
			}
			if addrV == NoVal || int(addrV) >= len(f.Nodes) {
				return NoVal, false, false
			}
			an := &f.Nodes[addrV]
			if an.Op != addOp {
				return NoVal, false, false
			}
			matchIdxTerm := func(t uint16) bool {
				if wantShift == 0 {
					return t == idxV
				}
				if t == NoVal || int(t) >= len(f.Nodes) {
					return false
				}
				tn := &f.Nodes[t]
				if tn.Op == shlOp && tn.Arg0 == idxV {
					if c, okC := unwrapConstAddr(tn.Arg1); okC && (c&shMask) == uint64(wantShift) {
						return true
					}
				}
				return false
			}
			if matchIdxTerm(an.Arg0) && isInv(an.Arg1) {
				return an.Arg1, true, true
			}
			if matchIdxTerm(an.Arg1) && isInv(an.Arg0) {
				return an.Arg0, true, true
			}
			return NoVal, false, false
		}

		// Verify no value defined inside hdr is used outside hdr.
		usedOutside := func() bool {
			for _, bid := range f.RPO {
				if bid == hdrID {
					continue
				}
				b := &f.Blocks[bid]
				if b.TermCond != NoVal && f.Nodes[b.TermCond].Block == hdrID {
					return true
				}
				for _, pnid := range b.Phis {
					pn := &f.Nodes[pnid]
					if pn.Dead {
						continue
					}
					p := &f.Phis[pn.Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						v := f.PhiInputs[p.InStart+uint32(k)].Val
						if v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block == hdrID {
							return true
						}
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					found := false
					f.VisitNodeArgs(nd, func(vp *uint16) {
						v := *vp
						if v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block == hdrID {
							found = true
						}
					})
					if found {
						return true
					}
				}
			}
			return false
		}

		stNd := &f.Nodes[storeID]
		stKind := stNd.Sub &^ MemFlagMask
		var elemSz uint32
		var elemShift uint32
		switch stKind {
		case MemI8S, MemI8U:
			elemSz, elemShift = 1, 0
		case MemI32:
			elemSz, elemShift = 4, 2
		case MemI64:
			elemSz, elemShift = 8, 3
		default:
			continue
		}

		// Match exit condition on an IV next value:
		// returns (testedV, boundV, isBoundConst, boundConst, kind)
		// kind: 1 = loop while tested != bound, 2 = loop while tested <u bound, 3 = loop while tested <s bound
		condNd := &f.Nodes[hdr.TermCond]
		var testedV, boundV uint16 = NoVal, NoVal
		var condKind int // 1=ne, 2=ltu, 3=lts
		if !condNd.Dead {
			if condNd.Op == eqzOp {
				if !loopOnTrue {
					testedV = condNd.Arg0
					condKind = 1 // loop while tested != 0
					boundV = NoVal
				}
			} else if condNd.Op == neOp && loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 1
			} else if condNd.Op == eqOp && !loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 1
			} else if condNd.Op == ltUOp && loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 2
			} else if condNd.Op == geUOp && !loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 2
			} else if condNd.Op == ltSOp && loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 3
			} else if condNd.Op == geSOp && !loopOnTrue {
				testedV, boundV, condKind = condNd.Arg0, condNd.Arg1, 3
			} else if condNd.Op == gtUOp && loopOnTrue {
				// loop while bound >u tested  <=> tested <u bound
				testedV, boundV, condKind = condNd.Arg1, condNd.Arg0, 2
			} else if condNd.Op == gtSOp && loopOnTrue {
				testedV, boundV, condKind = condNd.Arg1, condNd.Arg0, 3
			} else if !is64 && condNd.Block == hdrID && condNd.Typ == MtI32 && loopOnTrue {
				// Direct `br ivNext ? hdr : exit` => loop while ivNext != 0.
				testedV = hdr.TermCond
				boundV = NoVal
				condKind = 1
			}
		}
		if condKind == 0 || testedV == NoVal {
			continue
		}

		// Helper to check if boundV represents zero.
		boundIsZero := func() bool {
			if boundV == NoVal {
				return true
			}
			c, ok := unwrapConstAddr(boundV)
			return ok && c == 0
		}

		// Emit guarded fast path:
		//   preID -> [check non-empty & in-bounds & optional non-overlap] ? fastBlk : hdrID
		//   fastBlk: OpMemFill / OpMemCopy -> exitID
		// On ANY guard failure, control enters the original scalar loop hdrID unchanged.
		emitGuardedIdiom := func(isCopy bool, dstBase uint16, dstImm uint64, srcOrVal uint16, srcImm uint64, byteLenV uint16, byteLenConst uint64, isLenConst bool, needOverlapCheck bool) bool {
			if usedOutside() {
				return false
			}
			preBlk := &f.Blocks[preID]
			addPre := func(nd Node) uint16 {
				id := uint16(len(f.Nodes))
				nd.Block = preID
				nd.PhysReg = RegNone
				nd.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, nd)
				preBlk.Nodes = SlabAppendOne(f.Slab,

					preBlk.Nodes, id)
				return id
			}
			mkConst := func(v uint64) uint16 {
				return addPre(Node{Op: constOp, Typ: addrTyp, Imm64: v, Remat: true})
			}

			// Compute final dst pointer (dstBase + dstImm), guarding against wrap if dstImm != 0.
			dstPtr := dstBase
			var ptrNoWrap uint16 = NoVal
			if dstPtr == NoVal {
				dstPtr = mkConst(dstImm)
			} else if dstImm != 0 {
				dstPtr = addPre(Node{Op: addOp, Typ: addrTyp, Arg0: dstBase, Arg1: mkConst(dstImm)})
				ptrNoWrap = addPre(Node{Op: geUOp, Typ: MtI32, Arg0: dstPtr, Arg1: dstBase})
			}
			srcPtr := srcOrVal
			if isCopy {
				if srcPtr == NoVal {
					srcPtr = mkConst(srcImm)
				} else if srcImm != 0 {
					srcPtr = addPre(Node{Op: addOp, Typ: addrTyp, Arg0: srcOrVal, Arg1: mkConst(srcImm)})
					sNW := addPre(Node{Op: geUOp, Typ: MtI32, Arg0: srcPtr, Arg1: srcOrVal})
					if ptrNoWrap == NoVal {
						ptrNoWrap = sNW
					} else {
						ptrNoWrap = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: ptrNoWrap, Arg1: sNW})
					}
				}
			}
			lenV := byteLenV
			if isLenConst {
				if byteLenConst < 32 {
					return false
				}
				lenV = mkConst(byteLenConst)
			}

			// Compute memBytes = memory.size << 16.
			memSz := addPre(Node{Op: OpMemSize, Typ: addrTyp})
			c16 := mkConst(16)
			memBytes := addPre(Node{Op: shlOp, Typ: addrTyp, Arg0: memSz, Arg1: c16})
			// Guard 1: lenV > 0 (when dynamic) and dstEnd = dstPtr + lenV >=u dstPtr and dstEnd <=u memBytes.
			dstEnd := addPre(Node{Op: addOp, Typ: addrTyp, Arg0: dstPtr, Arg1: lenV})
			okCond := addPre(Node{Op: geUOp, Typ: MtI32, Arg0: dstEnd, Arg1: dstPtr})
			dstInB := addPre(Node{Op: leUOp, Typ: MtI32, Arg0: dstEnd, Arg1: memBytes})
			okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: dstInB})
			if ptrNoWrap != NoVal {
				okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: ptrNoWrap})
			}
			if !isLenConst {
				minLen := addPre(Node{Op: geUOp, Typ: MtI32, Arg0: lenV, Arg1: mkConst(32)})
				okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: minLen})
			}
			if isCopy {
				srcEnd := addPre(Node{Op: addOp, Typ: addrTyp, Arg0: srcPtr, Arg1: lenV})
				srcNoWrap := addPre(Node{Op: geUOp, Typ: MtI32, Arg0: srcEnd, Arg1: srcPtr})
				srcInB := addPre(Node{Op: leUOp, Typ: MtI32, Arg0: srcEnd, Arg1: memBytes})
				okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: srcNoWrap})
				okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: srcInB})
				if needOverlapCheck {
					// Forward byte/word loop matches OpMemCopy iff (dst - src) >=u lenV (or dst == src).
					diff := addPre(Node{Op: subOp, Typ: addrTyp, Arg0: dstPtr, Arg1: srcPtr})
					noOv := addPre(Node{Op: geUOp, Typ: MtI32, Arg0: diff, Arg1: lenV})
					okCond = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: okCond, Arg1: noOv})
				}
			}

			// Create fastBlk: preID -> fastBlk (true) / hdrID (false), fastBlk -> exitID.
			fastID := uint16(len(f.Blocks))
			fastBlk := Block{
				ID:        fastID,
				LoopDepth: preBlk.LoopDepth,
				Preds:     SlabAppendOne(f.Slab, nil, preID),
				Term:      TermJump,
				Succ0:     exitID,
				Succ1:     NoBlock,
			}
			op := OpMemFill
			if isCopy {
				op = OpMemCopy
			}
			opID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: op, Typ: MtNone, Arg0: dstPtr, Arg1: srcPtr, Arg2: lenV,
					Block: fastID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			fastBlk.Nodes = SlabAppendOne(f.Slab,

				fastBlk.Nodes, opID)
			f.AppendBlock(fastBlk)

			preBlk = &f.Blocks[preID]
			preBlk.Term = TermBranch
			preBlk.TermCond = okCond
			preBlk.Succ0 = fastID
			preBlk.Succ1 = hdrID
			f.Blocks[exitID].Preds = SlabAppendOne(f.Slab, f.Blocks[exitID].Preds, fastID)
			return true
		}

		// =========================================================================
		// CASE 1: OpMemFill (0 loads, 1 store of i8 or zero i32/i64)
		// =========================================================================
		if loadID == NoVal {
			valV := stNd.Arg1
			if !isInv(valV) {
				continue
			}
			var fillByteV uint16 = valV
			if elemSz != 1 {
				// Only zero-fill for 4/8-byte stores.
				vn := &f.Nodes[valV]
				if !((vn.Op == OpConstI32 || vn.Op == OpConstI64) && vn.Imm64 == 0) {
					continue
				}
				fillByteV = NoVal // will materialize const 0 in preheader
			}
			getFillByte := func() uint16 {
				if fillByteV != NoVal {
					return fillByteV
				}
				id := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true})
				f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

					f.Blocks[preID].Nodes, id)
				return id
			}

			// Form 1A: 1 phi count-down (iv = phi(N, iv - 1), store at base + (iv-1)*elemSz, loop while iv-1 != 0)
			if nPhis == 1 {
				p := phis[0]
				_, cStep, isCStep, okStep := matchAddStep(p.id, p.nextV)
				if okStep && isCStep && cStep == -1 && testedV == p.nextV && condKind == 1 && boundIsZero() {
					if dstBase, hasBase, okA := matchAddr(stNd.Arg0, p.nextV, elemShift); okA {
						if !hasBase {
							dstBase = NoVal
						}
						if cN, okN := unwrapConstAddr(p.initV); okN && cN > 0 && cN*uint64(elemSz) < (1<<30) {
							if emitGuardedIdiom(false, dstBase, uint64(stNd.Imm32), getFillByte(), 0, NoVal, cN*uint64(elemSz), true, false) {
								changed = true
								continue
							}
						} else if isInv(p.initV) && elemSz == 1 {
							if emitGuardedIdiom(false, dstBase, uint64(stNd.Imm32), getFillByte(), 0, p.initV, 0, false, false) {
								changed = true
								continue
							}
						}
					}
				}
				// Form 1B: 1 phi count-up (iv = phi(start, iv + 1), store at base + iv*elemSz, loop while iv+1 != limit or <u limit)
				if okStep && isCStep && cStep == 1 && testedV == p.nextV && boundV != NoVal && isInv(boundV) && (condKind == 1 || condKind == 2 || condKind == 3) {
					if dstBase, hasBase, okA := matchAddr(stNd.Arg0, p.id, elemShift); okA {
						if !hasBase {
							dstBase = NoVal
						}
						cStart, okS := unwrapConstAddr(p.initV)
						cEnd, okE := unwrapConstAddr(boundV)
						if okS && okE && cEnd > cStart && (cEnd-cStart)*uint64(elemSz) < (1<<30) {
							if emitGuardedIdiom(false, dstBase, uint64(stNd.Imm32)+cStart*uint64(elemSz), getFillByte(), 0, NoVal, (cEnd-cStart)*uint64(elemSz), true, false) {
								changed = true
								continue
							}
						} else if okS && cStart == 0 && elemSz == 1 && (condKind == 1 || condKind == 2) {
							if emitGuardedIdiom(false, dstBase, uint64(stNd.Imm32), getFillByte(), 0, boundV, 0, false, false) {
								changed = true
								continue
							}
						}
					}
				}
				// Form 1B-ptr: 1 phi pointer increment (p = phi(startPtr, p + elemSz), store at p + imm, loop while pNext != endPtr or <u endPtr)
				if okStep && isCStep && cStep == int64(elemSz) && testedV == p.nextV && boundV != NoVal && isInv(boundV) && (condKind == 1 || condKind == 2) && stNd.Arg0 == p.id {
					if elemSz == 1 {
						// byteLen = boundV - initV (checked > 0 via unsigned compare in guard if bound > init).
						preBlk := &f.Blocks[preID]
						lenID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{Op: subOp, Typ: addrTyp, Arg0: boundV, Arg1: p.initV, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
						preBlk.Nodes = SlabAppendOne(f.Slab,

							preBlk.Nodes, lenID)
						if emitGuardedIdiom(false, p.initV, uint64(stNd.Imm32), getFillByte(), 0, lenID, 0, false, false) {
							changed = true
							continue
						}
					}
				}
			}
			continue
		}

		// =========================================================================
		// CASE 2: OpMemCopy (1 load -> 1 store)
		// =========================================================================
		ldNd := &f.Nodes[loadID]
		if stNd.Arg1 != loadID {
			continue
		}
		ldKind := ldNd.Sub &^ MemFlagMask
		matchLoadStore := ((stKind == MemI8S || stKind == MemI8U) && (ldKind == MemI8U || ldKind == MemI8S)) ||
			(stKind == MemI32 && ldKind == MemI32) ||
			(stKind == MemI64 && ldKind == MemI64)
		if !matchLoadStore {
			continue
		}

		if nPhis == 1 {
			p := phis[0]
			stepV, cStep, isCStep, okStep := matchAddStep(p.id, p.nextV)
			if !okStep || testedV != p.nextV || boundV == NoVal || !isInv(boundV) {
				continue
			}
			// Form 2A: Binaryen memmove select-direction loop!
			//   initV = select(N-1, 0, cmp), boundV = select(-1, N, cmp), stepV = select(-1, 1, cmp)
			//   where cmp is (src <u dst) or (dst >u src), copying bytes in exact memmove order.
			if elemSz == 1 && !isCStep && condKind == 1 && stepV != NoVal {
				initNd := &f.Nodes[p.initV]
				bndNd := &f.Nodes[boundV]
				stpNd := &f.Nodes[stepV]
				if initNd.Op == OpSelect && bndNd.Op == OpSelect && stpNd.Op == OpSelect &&
					initNd.Arg2 == bndNd.Arg2 && initNd.Arg2 == stpNd.Arg2 {
					cmpNd := &f.Nodes[initNd.Arg2]
					dstBase, hasDst, okD := matchAddr(stNd.Arg0, p.id, 0)
					srcBase, hasSrc, okS := matchAddr(ldNd.Arg0, p.id, 0)
					if okD && okS && hasDst && hasSrc && stNd.Imm32 == 0 && ldNd.Imm32 == 0 {
						// Check cmp checks src <u dst (or dst >u src) on the backward arm.
						bwdIsTrue := false
						cmpOK := false
						if cmpNd.Op == ltUOp && cmpNd.Arg0 == srcBase && cmpNd.Arg1 == dstBase {
							bwdIsTrue, cmpOK = true, true
						} else if cmpNd.Op == gtUOp && cmpNd.Arg0 == dstBase && cmpNd.Arg1 == srcBase {
							bwdIsTrue, cmpOK = true, true
						} else if cmpNd.Op == geUOp && cmpNd.Arg0 == srcBase && cmpNd.Arg1 == dstBase {
							bwdIsTrue, cmpOK = false, true
						} else if cmpNd.Op == leUOp && cmpNd.Arg0 == dstBase && cmpNd.Arg1 == srcBase {
							bwdIsTrue, cmpOK = false, true
						}
						if cmpOK {
							bwdInit, fwdInit := initNd.Arg1, initNd.Arg0
							bwdEnd, fwdEnd := bndNd.Arg1, bndNd.Arg0
							bwdStep, fwdStep := stpNd.Arg1, stpNd.Arg0
							if bwdIsTrue {
								bwdInit, fwdInit = initNd.Arg0, initNd.Arg1
								bwdEnd, fwdEnd = bndNd.Arg0, bndNd.Arg1
								bwdStep, fwdStep = stpNd.Arg0, stpNd.Arg1
							}
							cFInit, okFI := unwrapConstAddr(fwdInit)
							cBEnd, okBE := unwrapConstAddr(bwdEnd)
							cBStep, okBS := unwrapConstAddr(bwdStep)
							cFStep, okFS := unwrapConstAddr(fwdStep)
							negOne := uint64(0xFFFF_FFFF)
							if is64 {
								negOne = ^uint64(0)
							}
							if okFI && cFInit == 0 && okBE && cBEnd == negOne && okBS && cBStep == negOne && okFS && cFStep == 1 {
								// Verify bwdInit == fwdEnd - 1 (const or sub(fwdEnd, 1)).
								if cN, okN := unwrapConstAddr(fwdEnd); okN && cN > 0 {
									if cBI, okBI := unwrapConstAddr(bwdInit); okBI && cBI == cN-1 {
										if emitGuardedIdiom(true, dstBase, 0, srcBase, 0, NoVal, cN, true, false) {
											changed = true
											continue
										}
									}
								} else if isInv(fwdEnd) {
									biNd := &f.Nodes[bwdInit]
									if (biNd.Op == subOp && biNd.Arg0 == fwdEnd && func() bool { c, ok := unwrapConstAddr(biNd.Arg1); return ok && c == 1 }()) ||
										(biNd.Op == addOp && biNd.Arg0 == fwdEnd && func() bool { c, ok := unwrapConstAddr(biNd.Arg1); return ok && c == negOne }()) {
										if emitGuardedIdiom(true, dstBase, 0, srcBase, 0, fwdEnd, 0, false, false) {
											changed = true
											continue
										}
									}
								}
							}
						}
					}
				}
			}

			// Form 2B: Plain forward copy (iv = phi(start, iv + 1), load(src+iv*elemSz), store(dst+iv*elemSz), loop while iv+1 != limit or <u limit)
			if isCStep && cStep == 1 && (condKind == 1 || condKind == 2 || condKind == 3) {
				dstBase, hasDst, okD := matchAddr(stNd.Arg0, p.id, elemShift)
				srcBase, hasSrc, okS := matchAddr(ldNd.Arg0, p.id, elemShift)
				if okD && okS {
					if !hasDst {
						dstBase = NoVal
					}
					if !hasSrc {
						srcBase = NoVal
					}
					cStart, okSt := unwrapConstAddr(p.initV)
					cEnd, okEn := unwrapConstAddr(boundV)
					if okSt && okEn && cEnd > cStart && (cEnd-cStart)*uint64(elemSz) < (1<<30) {
						if emitGuardedIdiom(true, dstBase, uint64(stNd.Imm32)+cStart*uint64(elemSz), srcBase, uint64(ldNd.Imm32)+cStart*uint64(elemSz), NoVal, (cEnd-cStart)*uint64(elemSz), true, true) {
							changed = true
							continue
						}
					} else if okSt && cStart == 0 && elemSz == 1 && (condKind == 1 || condKind == 2) {
						if emitGuardedIdiom(true, dstBase, uint64(stNd.Imm32), srcBase, uint64(ldNd.Imm32), boundV, 0, false, true) {
							changed = true
							continue
						}
					}
				}
			}
		} else if nPhis == 2 || nPhis == 3 {
			// Form 2C: Pointer-increment forward copy (pDst += elemSz, pSrc += elemSz, optional cnt -= 1).
			var dstP, srcP, cntP *phiRec
			for i := 0; i < nPhis; i++ {
				if phis[i].id == stNd.Arg0 {
					dstP = &phis[i]
				} else if phis[i].id == ldNd.Arg0 {
					srcP = &phis[i]
				} else {
					cntP = &phis[i]
				}
			}
			if dstP != nil && srcP != nil && dstP != srcP {
				_, dStep, okDS, okD := matchAddStep(dstP.id, dstP.nextV)
				_, sStep, okSS, okS := matchAddStep(srcP.id, srcP.nextV)
				if okD && okDS && dStep == int64(elemSz) && okS && okSS && sStep == int64(elemSz) {
					if cntP != nil {
						_, cStep, okCS, okC := matchAddStep(cntP.id, cntP.nextV)
						if okC && okCS && cStep == -1 && testedV == cntP.nextV && condKind == 1 && boundIsZero() {
							if cN, okN := unwrapConstAddr(cntP.initV); okN && cN > 0 && cN*uint64(elemSz) < (1<<30) {
								if emitGuardedIdiom(true, dstP.initV, uint64(stNd.Imm32), srcP.initV, uint64(ldNd.Imm32), NoVal, cN*uint64(elemSz), true, true) {
									changed = true
									continue
								}
							} else if elemSz == 1 && isInv(cntP.initV) {
								if emitGuardedIdiom(true, dstP.initV, uint64(stNd.Imm32), srcP.initV, uint64(ldNd.Imm32), cntP.initV, 0, false, true) {
									changed = true
									continue
								}
							}
						}
					} else if elemSz == 1 && (condKind == 1 || condKind == 2) && boundV != NoVal && isInv(boundV) && (testedV == dstP.nextV || testedV == srcP.nextV) {
						initPtr := dstP.initV
						if testedV == srcP.nextV {
							initPtr = srcP.initV
						}
						preBlk := &f.Blocks[preID]
						lenID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{Op: subOp, Typ: addrTyp, Arg0: boundV, Arg1: initPtr, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
						preBlk.Nodes = SlabAppendOne(f.Slab,

							preBlk.Nodes, lenID)
						if emitGuardedIdiom(true, dstP.initV, uint64(stNd.Imm32), srcP.initV, uint64(ldNd.Imm32), lenID, 0, false, true) {
							changed = true
							continue
						}
					}
				}
			}
		}
	}

	if changed {
		f.ComputeRPO()
	}
	return changed
}
