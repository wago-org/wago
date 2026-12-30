// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func refKindSubsumes(have, want uint8) bool {
	return want == 0 || have == want || (have == 2 && (want == 1 || want == 3))
}

func (f *Func) isNonNullAddr(addrID uint16) bool {
	if addrID == NoVal || int(addrID) >= len(f.Nodes) {
		return false
	}
	an := &f.Nodes[addrID]
	if an.Op != OpGCV6Decode || an.Arg0 == NoVal || int(an.Arg0) >= len(f.Nodes) {
		return false
	}
	rn := &f.Nodes[an.Arg0]
	return (rn.Op == OpParam && rn.Imm32 < 64 && f.NonNullParams&(1<<rn.Imm32) != 0) ||
		rn.Op == OpGCV6AsNonNull ||
		rn.Op == OpGCV6StructAlloc || rn.Op == OpGCV6ArrayAlloc ||
		(rn.Op == OpGCV6RefCast && rn.Sub&1 == 0) ||
		rn.RefKind == 2
}

// cseDominatedGCV6Metadata eliminates dominated duplicate WasmGC v6 metadata
// nodes (OpGCV6AsNonNull, OpGCV6Decode, OpGCV6ArrayLen, and payload addr+8).
//
//go:noinline
func (f *zRareFunc) cseDominatedGCV6Metadata(domIn, domOut []int32) {
	nNodes := len(f.Nodes)
	if nNodes == 0 || len(f.RPO) == 0 {
		return
	}
	hasGC := false
	funcHasStructSet := false
	funcHasArraySet := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		switch nd.Op {
		case OpGCV6AsNonNull, OpGCV6Decode, OpGCV6ArrayLen, OpGCV6TypeHeader, OpGCV6StructGet, OpGCV6RefCast, OpGCV6RefTest:
			hasGC = true
		case OpGCV6StructSet:
			if nd.Flags&FlagGCArrayAccess != 0 {
				funcHasArraySet = true
			} else {
				funcHasStructSet = true
			}
		}
	}
	if !hasGC {
		return
	}

	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	// Prove non-null SSA values (non-null params, AsNonNull, non-null RefCast,
	// and phis whose every incoming edge is non-null or guarded by a branch
	// proving val != 0).
	edgeProvesNonNull := func(pred, dst, val uint16) bool {
		if pred == NoBlock || int(pred) >= len(f.Blocks) || val == NoVal {
			return false
		}
		pb := &f.Blocks[pred]
		if pb.Term != TermBranch || pb.TermCond == NoVal || int(pb.TermCond) >= nNodes {
			return false
		}
		cn := &f.Nodes[pb.TermCond]
		if pb.TermCond == val && pb.Succ0 == dst && pb.Succ1 != dst {
			return true
		}
		switch cn.Op {
		case OpI64Eqz, OpI32Eqz:
			return cn.Arg0 == val && pb.Succ1 == dst && pb.Succ0 != dst
		case OpI64Ne, OpI32Ne:
			if pb.Succ0 == dst && pb.Succ1 != dst {
				if cn.Arg0 == val && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op.IsConst() && f.Nodes[cn.Arg1].Imm64 == 0 {
					return true
				}
				if cn.Arg1 == val && cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op.IsConst() && f.Nodes[cn.Arg0].Imm64 == 0 {
					return true
				}
			}
		case OpI64Eq, OpI32Eq:
			if pb.Succ1 == dst && pb.Succ0 != dst {
				if cn.Arg0 == val && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op.IsConst() && f.Nodes[cn.Arg1].Imm64 == 0 {
					return true
				}
				if cn.Arg1 == val && cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op.IsConst() && f.Nodes[cn.Arg0].Imm64 == 0 {
					return true
				}
			}
		}
		return false
	}

	matchesDecomposedTypeEq := func(eqID, ref uint16, typeIdx uint32) bool {
		if eqID == NoVal || int(eqID) >= nNodes {
			return false
		}
		en := &f.Nodes[eqID]
		if en.Dead || en.Op != OpI32Eq || en.Arg0 == NoVal || en.Arg1 == NoVal {
			return false
		}
		checkPair := func(hdrID, expID uint16) bool {
			if int(hdrID) >= nNodes || int(expID) >= nNodes {
				return false
			}
			hn, xn := &f.Nodes[hdrID], &f.Nodes[expID]
			if hn.Dead || xn.Dead || xn.Op != OpGCV6TypeHeader || xn.Imm32 != typeIdx {
				return false
			}
			if hn.Op != OpGCV6StructGet || hn.Imm32 != 0 || hn.Flags&FlagGCArrayAccess != 0 || hn.Arg0 == NoVal || int(hn.Arg0) >= nNodes {
				return false
			}
			dn := &f.Nodes[hn.Arg0]
			if dn.Dead || dn.Op != OpGCV6Decode {
				return false
			}
			dref := dn.Arg0
			if dref == ref {
				return true
			}
			if dref != NoVal && int(dref) < nNodes && f.Nodes[dref].Op == OpGCV6AsNonNull && f.Nodes[dref].Arg0 == ref {
				return true
			}
			return false
		}
		return checkPair(en.Arg0, en.Arg1) || checkPair(en.Arg1, en.Arg0)
	}
	edgeProvesRefType := func(pred, dst, ref uint16, typeIdx uint32, allowNull bool) bool {
		if pred == NoBlock || int(pred) >= len(f.Blocks) || ref == NoVal {
			return false
		}
		pb := &f.Blocks[pred]
		if pb.Term != TermBranch || pb.TermCond == NoVal || int(pb.TermCond) >= nNodes {
			return false
		}
		cn := &f.Nodes[pb.TermCond]
		if pb.Succ0 == dst && pb.Succ1 != dst {
			if cn.Op == OpGCV6RefTest && cn.Arg0 == ref && cn.Imm32 == typeIdx {
				return cn.Sub&1 == 0 || allowNull
			}
			if matchesDecomposedTypeEq(pb.TermCond, ref, typeIdx) {
				return true
			}
		}
		if cn.Op == OpI32Eqz && cn.Arg0 != NoVal && int(cn.Arg0) < nNodes && pb.Succ1 == dst && pb.Succ0 != dst {
			tn := &f.Nodes[cn.Arg0]
			if tn.Op == OpGCV6RefTest && tn.Arg0 == ref && tn.Imm32 == typeIdx {
				return tn.Sub&1 == 0 || allowNull
			}
			if matchesDecomposedTypeEq(cn.Arg0, ref, typeIdx) {
				return true
			}
		}
		return false
	}

	nonNull := make([]bool, nNodes)
	knownType := make([]int32, nNodes)
	for i := range knownType {
		knownType[i] = -1
	}
	retFacts := f.CalleeReturnFacts
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		if (nd.Op == OpParam && nd.Imm32 < 64 && f.NonNullParams&(1<<nd.Imm32) != 0) ||
			nd.Op == OpGCV6AsNonNull ||
			nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc ||
			(nd.Op == OpGCV6RefCast && nd.Sub&1 == 0) ||
			nd.RefKind == 2 || nd.RefKind == 3 {
			nonNull[i] = true
		}
		switch nd.Op {
		case OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6RefCast:
			knownType[i] = int32(nd.Imm32)
		case OpCall:
			if nd.Sub == 0 && int(nd.Imm32) < len(retFacts) {
				rf := retFacts[nd.Imm32]
				if rf.Flags&analysis.ReturnFactExactGCType != 0 {
					knownType[i] = int32(rf.GCTypeIdx)
				}
			}
		}
	}
	for iter := 0; iter < 4; iter++ {
		prog := false
		for pi := range f.Phis {
			pd := &f.Phis[pi]
			if pd.InCount == 0 || f.Nodes[pd.ValID].Dead {
				continue
			}
			if !nonNull[pd.ValID] {
				allNN := true
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Val == NoVal || inp.Val == pd.ValID {
						continue
					}
					if !nonNull[inp.Val] && !edgeProvesNonNull(inp.Pred, pd.Block, inp.Val) {
						allNN = false
						break
					}
				}
				if allNN {
					nonNull[pd.ValID] = true
					prog = true
				}
			}
			if knownType[pd.ValID] < 0 {
				var commonT int32 = -1
				allSameT := true
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Val == NoVal || inp.Val == pd.ValID {
						continue
					}
					kt := knownType[inp.Val]
					if kt < 0 {
						allSameT = false
						break
					}
					if commonT < 0 {
						commonT = kt
					} else if commonT != kt {
						allSameT = false
						break
					}
				}
				if allSameT && commonT >= 0 {
					knownType[pd.ValID] = commonT
					prog = true
				}
			}
		}
		if !prog {
			break
		}
	}

	type cseEntry struct {
		op      Op
		arg0    uint16
		blk     uint16
		val     uint16
		epoch   uint32
		stEpoch uint32
		off     uint32
		sub     uint8
	}
	seen := make([]cseEntry, 0, 16)
	var remap []uint16
	resolve := func(v uint16) uint16 {
		if remap == nil || v == NoVal || int(v) >= len(remap) {
			return v
		}
		for remap[v] != v {
			v = remap[v]
		}
		return v
	}

	// Detect functions that only allocate in the non-looping entry block (no
	// allocating calls and no GC allocations in any non-entry block). After the
	// last allocation in entryBlk, zero GC safepoints can occur on any path, so
	// OpGCV6Decode / OpGCV6ArrayLen / OpI64Add(decode, 8) CSE safely across all
	// dominated blocks without redundant decode+spills per loop.
	entryBlk := f.RPO[0]
	noGCAllocAfterEntry := f.HasGCAlloc && !f.HasAllocCall && len(f.Blocks[entryBlk].Preds) == 0
	var entryFinalGCEpoch uint32
	if noGCAllocAfterEntry {
		for _, bid := range f.RPO {
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
					if bid == entryBlk {
						entryFinalGCEpoch++
					} else {
						noGCAllocAfterEntry = false
						break
					}
				}
			}
			if !noGCAllocAfterEntry {
				break
			}
		}
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		var gcEpoch uint32
		var structEpoch uint32
		var arrayEpoch uint32
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			// Canonicalize inputs first so cascaded Decode(AsNonNull(x)) and
			// ArrayLen(Decode(x)) and Payload(Decode(x)+8) unify in one RPO pass.
			if remap != nil {
				if nd.Arg0 != NoVal && nd.Op != OpPhi && nd.Op != OpCall && nd.Op != OpCallIndirect && nd.Op != OpTailCall && nd.Op != OpThrow && nd.Op != OpReturn {
					nd.Arg0 = resolve(nd.Arg0)
				}
				if nd.Arg1 != NoVal && nd.Op != OpPhi && nd.Op != OpCall && nd.Op != OpCallIndirect && nd.Op != OpTailCall && nd.Op != OpThrow && nd.Op != OpReturn {
					nd.Arg1 = resolve(nd.Arg1)
				}
				if nd.Arg2 != NoVal && (nd.Op == OpSelect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpV128Ternary || ((nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemConstBaseFlag != 0)) {
					nd.Arg2 = resolve(nd.Arg2)
				}
			}
			if nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
				gcEpoch++
				structEpoch++
				arrayEpoch++
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect {
				if f.HasAllocCall {
					gcEpoch++
				}
				structEpoch++
				arrayEpoch++
				continue
			}
			if nd.Op == OpGCV6StructSet {
				isArr := nd.Flags&FlagGCArrayAccess != 0
				if isArr {
					arrayEpoch++
				} else {
					structEpoch++
				}
				// Store-to-load forwarding for full-width GC struct/array writes
				// (including struct.new field initializers) into subsequent
				// OpGCV6StructGet nodes in the same block/epoch.
				baseSub := nd.Sub &^ MemFlagMask
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
					(baseSub == MemI32 || baseSub == MemI64 || baseSub == MemF32 || baseSub == MemF64) {
					stEp := structEpoch
					if isArr {
						stEp = arrayEpoch
					}
					seen = append(seen, cseEntry{
						op:      OpGCV6StructGet,
						arg0:    nd.Arg0,
						blk:     bid,
						val:     nd.Arg1,
						epoch:   gcEpoch,
						stEpoch: stEp,
						off:     nd.Imm32,
						sub:     baseSub | (nd.Flags & FlagGCArrayAccess),
					})
				}
				continue
			}

			unwrapGCRef := func(arg uint16) (uint16, bool) {
				if arg == NoVal || int(arg) >= len(f.Nodes) || f.Nodes[arg].Op != OpGCV6Decode {
					return NoVal, false
				}
				ref := f.Nodes[arg].Arg0
				if ref != NoVal && int(ref) < len(f.Nodes) && f.Nodes[ref].Op == OpGCV6AsNonNull {
					ref = f.Nodes[ref].Arg0
				}
				if ref == NoVal {
					return NoVal, false
				}
				return ref, true
			}
			var keyOp Op
			var keyArg uint16
			var keyOff uint32
			var keySub uint8
			checkGCPath := false
			checkMemEpoch := false
			wantMemEpoch := structEpoch
			switch nd.Op {
			case OpGCV6AsNonNull:
				// Eliminate AsNonNull if arg0 is already provably non-null (or
				// immediately guarded by single-predecessor branch proving arg0 != 0).
				if nd.Arg0 != NoVal && (nonNull[nd.Arg0] || (len(b.Preds) == 1 && edgeProvesNonNull(b.Preds[0], bid, nd.Arg0))) {
					if remap == nil {
						remap = make([]uint16, nNodes)
						for i := range remap {
							remap[i] = uint16(i)
						}
					}
					remap[nid] = nd.Arg0
					nd.Dead = true
					continue
				}
				keyOp = nd.Op
				keyArg = nd.Arg0
			case OpGCV6RefCast:
				if nd.Arg0 != NoVal {
					if nonNull[nd.Arg0] || (len(b.Preds) == 1 && edgeProvesNonNull(b.Preds[0], bid, nd.Arg0)) {
						nd.Sub |= 128
					}
					allowNull := nd.Sub&1 != 0
					an := &f.Nodes[nd.Arg0]
					if an.RefKind == 2 {
						nd.Sub |= 64
					}
					proven := (knownType[nd.Arg0] == int32(nd.Imm32) && (nonNull[nd.Arg0] || allowNull)) ||
						(len(b.Preds) == 1 && edgeProvesRefType(b.Preds[0], bid, nd.Arg0, nd.Imm32, allowNull))
					if proven {
						if remap == nil {
							remap = make([]uint16, nNodes)
							for i := range remap {
								remap[i] = uint16(i)
							}
						}
						remap[nid] = nd.Arg0
						nd.Dead = true
						continue
					}
				}
				keyOp = OpGCV6RefCast
				keyArg = nd.Arg0
				keyOff = nd.Imm32
				keySub = nd.Sub & 1
			case OpGCV6RefTest:
				if nd.Arg0 != NoVal {
					if nonNull[nd.Arg0] || (len(b.Preds) == 1 && edgeProvesNonNull(b.Preds[0], bid, nd.Arg0)) {
						nd.Sub |= 128
					}
					allowNull := nd.Sub&1 != 0
					an := &f.Nodes[nd.Arg0]
					if an.RefKind == 2 {
						nd.Sub |= 64
					}
					if (knownType[nd.Arg0] == int32(nd.Imm32) && (nonNull[nd.Arg0] || allowNull)) ||
						(len(b.Preds) == 1 && edgeProvesRefType(b.Preds[0], bid, nd.Arg0, nd.Imm32, allowNull)) {
						nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Sub, nd.Imm32, nd.Imm64, nd.Remat = OpConstI32, MtI32, NoVal, NoVal, NoVal, 0, 0, 1, true
						continue
					}
				}
				keyOp = OpGCV6RefTest
				keyArg = nd.Arg0
				keyOff = nd.Imm32
				keySub = nd.Sub & 1
			case OpGCV6TypeHeader:
				keyOp = nd.Op
				keyArg = uint16(nd.Imm32)
			case OpGCV6Decode:
				if f.HasGCAlloc {
					checkGCPath = true
				}
				keyOp = nd.Op
				keyArg = nd.Arg0
			case OpGCV6StructGet:
				// Dominated struct.get / const-index array.get CSE: structs and
				// arrays are disjoint WasmGC heap types, so track their epochs
				// separately via FlagGCArrayAccess.
				isArr := nd.Flags&FlagGCArrayAccess != 0
				keyOp = nd.Op
				keyArg = nd.Arg0
				keyOff = nd.Imm32
				keySub = (nd.Sub &^ MemFlagMask) | (nd.Flags & FlagGCArrayAccess)
				if isArr {
					wantMemEpoch = arrayEpoch
					if f.HasGCAlloc || funcHasArraySet || f.HasAnyCall {
						checkMemEpoch = true
					}
				} else if nd.Sub&MemConstBaseFlag != 0 {
					// Immutable struct fields never change for the lifetime of the object.
					// Key on the underlying GC ref (unwrapping the volatile OpGCV6Decode)
					// so CSE succeeds across GC allocations and calls.
					if rawRef, ok := unwrapGCRef(nd.Arg0); ok {
						keyArg = rawRef
					} else if f.HasGCAlloc {
						checkMemEpoch = true
						wantMemEpoch = structEpoch
					}
				} else {
					wantMemEpoch = structEpoch
					if f.HasGCAlloc || funcHasStructSet || f.HasAnyCall {
						checkMemEpoch = true
					}
				}
			case OpGCV6ArrayLen:
				// Array length is immutable: if decoding a known OpGCV6ArrayAlloc,
				// fold directly to the allocation's length operand (enabling BCE!).
				if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpGCV6Decode {
					ref := f.Nodes[nd.Arg0].Arg0
					if ref != NoVal && f.Nodes[ref].Op == OpGCV6AsNonNull {
						ref = f.Nodes[ref].Arg0
					}
					if ref != NoVal && f.Nodes[ref].Op == OpGCV6ArrayAlloc {
						lenVal := f.Nodes[ref].Arg0
						if lenVal != NoVal && dominates(f.Nodes[lenVal].Block, bid) {
							if remap == nil {
								remap = make([]uint16, nNodes)
								for i := range remap {
									remap[i] = uint16(i)
								}
							}
							remap[nid] = lenVal
							nd.Dead = true
							continue
						}
					}
				}
				keyOp = nd.Op
				if rawRef, ok := unwrapGCRef(nd.Arg0); ok {
					// Array length is immutable: key on the underlying GC ref so CSE
					// succeeds across GC allocations and calls.
					keyArg = rawRef
				} else {
					if f.HasGCAlloc {
						checkGCPath = true
					}
					keyArg = nd.Arg0
				}
			case OpI64Add:
				if f.HasGCAlloc {
					checkGCPath = true
				}
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
					f.Nodes[nd.Arg0].Op == OpGCV6Decode &&
					f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 == 8 {
					keyOp = OpI64Add
					keyArg = nd.Arg0
				} else {
					continue
				}
			default:
				continue
			}

			found := NoVal
			for _, e := range seen {
				subMatch := e.sub == keySub || (keyOp == OpGCV6RefCast && e.sub == 0 && keySub == 1)
				if e.op == keyOp && e.arg0 == keyArg && e.off == keyOff && subMatch {
					if keyOp == OpGCV6StructGet {
						ev := &f.Nodes[e.val]
						if ev.Typ != nd.Typ || ev.IsGCRef != nd.IsGCRef || !refKindSubsumes(ev.RefKind, nd.RefKind) {
							continue
						}
					}
					if checkMemEpoch {
						if e.blk == bid && e.stEpoch == wantMemEpoch {
							found = e.val
							break
						}
					} else if checkGCPath {
						if e.blk == bid && e.epoch == gcEpoch {
							found = e.val
							break
						}
						if noGCAllocAfterEntry && bid != entryBlk &&
							((e.blk == entryBlk && e.epoch == entryFinalGCEpoch) ||
								(e.blk != entryBlk && dominates(e.blk, bid))) {
							found = e.val
							break
						}
					} else if dominates(e.blk, bid) {
						found = e.val
						break
					}
				}
			}
			if found != NoVal {
				if remap == nil {
					remap = make([]uint16, nNodes)
					for i := range remap {
						remap[i] = uint16(i)
					}
				}
				remap[nid] = found
				nd.Dead = true
			} else {
				seen = append(seen, cseEntry{op: keyOp, arg0: keyArg, blk: bid, val: nid, epoch: gcEpoch, stEpoch: wantMemEpoch, off: keyOff, sub: keySub})
			}
		}
	}
	if remap == nil {
		return
	}

	// Rewrite any remaining references (calls, terminators, phis, and non-RPO nodes).
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow || nd.Op == OpReturn {
			if nd.Op == OpCallIndirect && nd.Arg2 != NoVal {
				nd.Arg2 = resolve(nd.Arg2)
			}
			continue
		}
		if nd.Arg0 != NoVal {
			nd.Arg0 = resolve(nd.Arg0)
		}
		if nd.Arg1 != NoVal {
			nd.Arg1 = resolve(nd.Arg1)
		}
		if nd.Arg2 != NoVal {
			nd.Arg2 = resolve(nd.Arg2)
		}
	}
	for i := range f.ExtraArgs {
		f.ExtraArgs[i] = resolve(f.ExtraArgs[i])
	}
	for i := range f.PhiInputs {
		if f.PhiInputs[i].Val != NoVal {
			f.PhiInputs[i].Val = resolve(f.PhiInputs[i].Val)
		}
	}
	for i := range f.Blocks {
		b := &f.Blocks[i]
		if b.TermCond != NoVal {
			b.TermCond = resolve(b.TermCond)
		}
	}
}

// runV6LoopFreeCSE computes the dominator tree for loop-free WasmGC v6
// functions and runs cseDominatedGCV6Metadata so chained casts/decodes/headers
// share a single dominated load.
//
//go:noinline
func (f *zRareFunc) runV6LoopFreeCSE() {
	if len(f.Nodes) == 0 || len(f.RPO) < 2 {
		return
	}
	if cap(f.RARPOIdx) < len(f.Blocks) {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, len(f.Blocks))
	} else {
		f.RARPOIdx = f.RARPOIdx[:len(f.Blocks)]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	if cap(f.RAIdom) < len(f.Blocks) {
		f.RAIdom = SlabMakeNoZero[int](f.Slab, len(f.Blocks))
	} else {
		f.RAIdom = f.RAIdom[:len(f.Blocks)]
	}
	idom := f.RAIdom
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = int(f.RPO[0])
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
		for _, bid := range f.RPO[1:] {
			newIDom := -1
			for _, p := range f.Blocks[bid].Preds {
				if rpoIdx[p] >= 0 && idom[p] >= 0 {
					if newIDom < 0 {
						newIDom = int(p)
					} else {
						newIDom = intersect(int(p), newIDom)
					}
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
	domIn, domOut := f.buildDomTimes(idom)
	f.cseDominatedGCV6Metadata(domIn, domOut)
}

// elimGCV6BoundsChecks eliminates redundant OpGCV6BoundsCheck(idx, arrLen) nodes
// dominated by a signed or unsigned range check proving 0 <= idx < arrLen.
// Recomputes f.RARPOIdx / f.RAIdom from the current CFG so prior CFG mutations
// (e.g. ifConvertDiamonds / mergeSinglePredBlocks / threadConstBranchEdges) never
// leave stale dominators.
//
//go:noinline
func (f *zRareFunc) elimGCV6BoundsChecks() {
	nNodes := len(f.Nodes)
	nBlocks := len(f.Blocks)
	if nNodes == 0 || nBlocks == 0 || len(f.RPO) == 0 {
		return
	}
	hasCheck := false
	for i := range f.Nodes {
		if !f.Nodes[i].Dead && (f.Nodes[i].Op == OpGCV6BoundsCheck || f.Nodes[i].Op == OpGCV6AsNonNull) {
			hasCheck = true
			break
		}
	}
	if !hasCheck {
		return
	}

	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlocks)
	} else {
		f.RARPOIdx = f.RARPOIdx[:nBlocks]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	if cap(f.RAIdom) < nBlocks {
		f.RAIdom = SlabMakeNoZero[int](f.Slab, nBlocks)
	} else {
		f.RAIdom = f.RAIdom[:nBlocks]
	}
	idom := f.RAIdom
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = int(f.RPO[0])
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
		for ri := 1; ri < len(f.RPO); ri++ {
			bid := f.RPO[ri]
			newIDom := -1
			for _, p := range f.Blocks[bid].Preds {
				if rpoIdx[p] >= 0 && idom[p] >= 0 {
					if newIDom < 0 {
						newIDom = int(p)
					} else {
						newIDom = intersect(int(p), newIDom)
					}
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
		if rpoIdx[a] < 0 || rpoIdx[b] < 0 {
			return false
		}
		cur := int(b)
		for cur >= 0 && rpoIdx[cur] > rpoIdx[a] {
			next := idom[cur]
			if next == cur {
				break
			}
			cur = next
		}
		return cur == int(a)
	}

	// Step 1: Collect provably non-negative i32 SSA values (0 <= int32(v) <= 0x7fffffff).
	nonNeg := make([]bool, nNodes)
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		switch nd.Op {
		case OpConstI32:
			if int32(nd.Imm64) >= 0 {
				nonNeg[i] = true
			}
		case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
			sub := nd.Sub &^ MemFlagMask
			if sub == MemI8U || sub == MemI16U {
				nonNeg[i] = true
			}
		case OpI32And:
			if (nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 && int32(f.Nodes[nd.Arg0].Imm64) >= 0) ||
				(nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 && int32(f.Nodes[nd.Arg1].Imm64) >= 0) {
				nonNeg[i] = true
			}
		case OpI32ShrU:
			if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 && (f.Nodes[nd.Arg1].Imm64&31) >= 1 {
				nonNeg[i] = true
			}
		case OpCall:
			if nd.Sub == 0 && int(nd.Imm32) < len(f.CalleeReturnFacts) &&
				f.CalleeReturnFacts[nd.Imm32].Flags&analysis.ReturnFactNonNegI32 != 0 {
				nonNeg[i] = true
			}
		}
	}

	// Step 1b: Proven non-negative loop induction phis:
	//   phi(preheader: nonNeg, backedge: phi + step) with 1 <= step <= 0x3fffffff
	//   where the loop continues only when phi <s bound (or phi+step <s bound when
	//   preVal + step cannot overflow int32) and bound + (step - 1) <= 0x7fffffff.
	//   Note: when step == 1, ANY signed i32 bound guarantees phi <= 0x7ffffffe so
	//   phi + 1 <= 0x7fffffff can never overflow int32.
	isSmallUnsignedLoad := func(v uint16) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.Nodes[v]
		if nd.Op == OpLoad || nd.Op == OpGCV6StructGet || nd.Op == OpGCV6ArrayLoad {
			sub := nd.Sub &^ MemFlagMask
			return sub == MemI8U || sub == MemI16U
		}
		return false
	}
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if pd.Typ != MtI32 || f.Nodes[pd.ValID].Dead || pd.InCount != 2 {
			continue
		}
		hdr := &f.Blocks[pd.Block]
		if !hdr.IsLoopHdr {
			continue
		}
		in0 := f.PhiInputs[pd.InStart]
		in1 := f.PhiInputs[pd.InStart+1]
		var preVal, backVal uint16
		var backBlk uint16
		if rpoIdx[in0.Pred] < rpoIdx[pd.Block] && rpoIdx[in1.Pred] >= rpoIdx[pd.Block] {
			preVal, backVal, backBlk = in0.Val, in1.Val, in1.Pred
		} else if rpoIdx[in1.Pred] < rpoIdx[pd.Block] && rpoIdx[in0.Pred] >= rpoIdx[pd.Block] {
			preVal, backVal, backBlk = in1.Val, in0.Val, in0.Pred
		} else {
			continue
		}
		if preVal == NoVal || backVal == NoVal || !nonNeg[preVal] {
			continue
		}
		bn := &f.Nodes[backVal]
		if bn.Op != OpI32Add {
			continue
		}
		var step int32
		if bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
			step = int32(f.Nodes[bn.Arg1].Imm64)
		} else if bn.Arg1 == pd.ValID && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 {
			step = int32(f.Nodes[bn.Arg0].Imm64)
		} else {
			continue
		}
		if step <= 0 || step > 0x3fffffff {
			continue
		}
		// Ensure preVal + step cannot overflow int32 on iteration 1 if guarded by backVal <s bound.
		preSmall := false
		if pn := &f.Nodes[preVal]; pn.Op == OpConstI32 {
			c := int64(int32(pn.Imm64))
			preSmall = c >= 0 && c+int64(step) <= 0x7fffffff
		} else if isSmallUnsignedLoad(preVal) && step <= 0x7fff0000 {
			preSmall = true
		}
		// Ensure bound - 1 + step cannot overflow int32.
		boundSafeForStep := func(v uint16) bool {
			if v == NoVal || int(v) >= nNodes {
				return false
			}
			if step == 1 {
				// Signed comparison `<s bound` implies LHS <= 0x7ffffffe, so LHS + 1 <= 0x7fffffff.
				return true
			}
			nd := &f.Nodes[v]
			if nd.Op == OpConstI32 {
				return int64(int32(nd.Imm64))+int64(step-1) <= 0x7fffffff
			}
			return isSmallUnsignedLoad(v) && step <= 0x7fff0000
		}
		// Ensure bound - 1 + 2*step cannot overflow int32 so even on an exiting
		// iteration after a taken `phi <s bound` backedge, `backVal = phi + step`
		// stays non-negative.
		boundSafeForTwoSteps := func(v uint16) bool {
			if v == NoVal || int(v) >= nNodes {
				return false
			}
			nd := &f.Nodes[v]
			if nd.Op == OpConstI32 {
				return int64(int32(nd.Imm64))-1+2*int64(step) <= 0x7fffffff
			}
			return isSmallUnsignedLoad(v) && step <= 0x3fff0000
		}
		// Check if backBlk (bottom-tested loop) or hdr (top-tested loop) guards
		// the backedge with `phi <s bound` or `phi + step <s bound`.
		// Return (okPhi, okBack) separately: `phi <s bound` proves the backedge
		// input stays non-negative (so phi >= 0), but on the exiting iteration
		// `phi + step` can still wrap to negative unless preSmall && bound - 1 + 2*step <= 0x7fffffff.
		guardedPhi, guardedBack := false, false
		checkGuard := func(blk *Block, loopSucc uint16) (bool, bool) {
			if blk.Term != TermBranch || blk.TermCond == NoVal || blk.Succ0 == blk.Succ1 {
				return false, false
			}
			cn := &f.Nodes[blk.TermCond]
			isTrueEdge := blk.Succ0 == loopSucc
			if !isTrueEdge && blk.Succ1 != loopSucc {
				return false, false
			}
			op := cn.Op
			a0, a1 := cn.Arg0, cn.Arg1
			if op == OpI32Eqz && a0 != NoVal {
				cn = &f.Nodes[a0]
				op, a0, a1 = cn.Op, cn.Arg0, cn.Arg1
				isTrueEdge = !isTrueEdge
			}
			evalBound := func(lhs, bound uint16) (bool, bool) {
				if !boundSafeForStep(bound) {
					return false, false
				}
				if lhs == backVal && preSmall {
					// On iter 0, preSmall proves 0 <= preVal + step <= 0x7fffffff;
					// on iter k >= 1, previous taken backedge proved phi <s bound,
					// so boundSafeForStep proves 0 <= phi + step <= 0x7fffffff even
					// on the exiting iteration.
					return true, true
				}
				if lhs == pd.ValID {
					return true, preSmall && boundSafeForTwoSteps(bound)
				}
				return false, false
			}
			if isTrueEdge {
				if op == OpI32LtS {
					return evalBound(a0, a1)
				}
				if op == OpI32GtS {
					return evalBound(a1, a0)
				}
			} else {
				if op == OpI32GeS {
					return evalBound(a0, a1)
				}
				if op == OpI32LeS {
					return evalBound(a1, a0)
				}
			}
			return false, false
		}
		if okP, okB := checkGuard(&f.Blocks[backBlk], pd.Block); okP {
			guardedPhi, guardedBack = okP, okB
		} else if hdr.Term == TermBranch {
			if hdr.Succ0 != NoBlock && len(f.Blocks[hdr.Succ0].Preds) == 1 && dominates(hdr.Succ0, backBlk) {
				if okP, okB := checkGuard(hdr, hdr.Succ0); okP {
					guardedPhi, guardedBack = okP, okB
				}
			}
			if !guardedPhi && hdr.Succ1 != NoBlock && len(f.Blocks[hdr.Succ1].Preds) == 1 && dominates(hdr.Succ1, backBlk) {
				if okP, okB := checkGuard(hdr, hdr.Succ1); okP {
					guardedPhi, guardedBack = okP, okB
				}
			}
		}
		if guardedPhi {
			nonNeg[pd.ValID] = true
			if guardedBack {
				nonNeg[backVal] = true
			}
		}
	}

	// Step 2: Collect branch-proven (idx, arrLen) facts on single-predecessor blocks
	// and on bottom-tested rotated loop induction phis (whose preheader proves
	// 0 <= preVal < arrLen and whose backedge proves backVal < arrLen), then
	// eliminate dominated OpGCV6BoundsCheck(idx, arrLen) nodes.
	type boundFact struct {
		blk    uint16
		idx    uint16
		arrLen uint16
		slack  uint32 // proven: uint32(idx) + k < uint32(arrLen) for 0 <= k <= slack
	}
	var facts []boundFact

	// Helper: extract (idx, arrLen, isSigned) proven by branch edge pred -> dst
	// (returns NoVal if none). When checkNonNeg is true, signed comparisons
	// require nonNeg[idx].
	edgeBound := func(pred, dst uint16, checkNonNeg bool) (uint16, uint16, bool) {
		p := &f.Blocks[pred]
		if p.Term != TermBranch || p.TermCond == NoVal {
			return NoVal, NoVal, false
		}
		isTrueEdge := p.Succ0 == dst
		if !isTrueEdge && p.Succ1 != dst {
			return NoVal, NoVal, false
		}
		if p.Succ0 == p.Succ1 {
			return NoVal, NoVal, false
		}
		cn := &f.Nodes[p.TermCond]
		op, a0, a1 := cn.Op, cn.Arg0, cn.Arg1
		if op == OpI32Eqz && a0 != NoVal {
			cn = &f.Nodes[a0]
			op, a0, a1 = cn.Op, cn.Arg0, cn.Arg1
			isTrueEdge = !isTrueEdge
		}
		if isTrueEdge {
			switch op {
			case OpI32LtU:
				return a0, a1, false
			case OpI32GtU:
				return a1, a0, false
			case OpI32LtS:
				if a0 != NoVal && (!checkNonNeg || nonNeg[a0]) {
					return a0, a1, true
				}
			case OpI32GtS:
				if a1 != NoVal && (!checkNonNeg || nonNeg[a1]) {
					return a1, a0, true
				}
			}
		} else {
			switch op {
			case OpI32GeU:
				return a0, a1, false
			case OpI32LeU:
				return a1, a0, false
			case OpI32GeS:
				if a0 != NoVal && (!checkNonNeg || nonNeg[a0]) {
					return a0, a1, true
				}
			case OpI32LeS:
				if a1 != NoVal && (!checkNonNeg || nonNeg[a1]) {
					return a1, a0, true
				}
			}
		}
		return NoVal, NoVal, false
	}

	// Step 2a: Single-predecessor branch-proven bounds.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Preds) != 1 {
			continue
		}
		idx, arrLen, isSigned := edgeBound(b.Preds[0], bid, true)
		if idx != NoVal && arrLen != NoVal {
			facts = append(facts, boundFact{blk: bid, idx: idx, arrLen: arrLen})
			// Signed i <s (realLen - C) with 0 <= i, 0 <= realLen, 0 < C <= 0x3fffffff
			// proves realLen >= C and 0 <= i + k < realLen for all 0 <= k <= C!
			if isSigned && nonNeg[idx] {
				an := &f.Nodes[arrLen]
				if an.Op == OpI32Sub && an.Arg0 != NoVal && an.Arg1 != NoVal &&
					nonNeg[an.Arg0] && f.Nodes[an.Arg1].Op == OpConstI32 {
					c := int32(f.Nodes[an.Arg1].Imm64)
					if c > 0 && c <= 0x3fffffff {
						facts = append(facts, boundFact{blk: bid, idx: idx, arrLen: an.Arg0, slack: uint32(c)})
					}
				}
			}
		}
	}

	// Step 2b: Bottom-tested rotated loop induction phis.
	// If phi(preBlk: preVal, backBlk: backVal) is nonNeg, backBlk -> hdr proves
	// backVal < arrLen, and preBlk is dominated by a fact proving preVal < arrLen
	// (including constant preVal == K with a dominating `arrLen > K` / `K < arrLen`),
	// then `0 <= phi < arrLen` holds at hdr!
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if pd.Typ != MtI32 || f.Nodes[pd.ValID].Dead || pd.InCount != 2 {
			continue
		}
		hdr := &f.Blocks[pd.Block]
		if !hdr.IsLoopHdr {
			continue
		}
		in0 := f.PhiInputs[pd.InStart]
		in1 := f.PhiInputs[pd.InStart+1]
		var preBlk, preVal, backBlk, backVal uint16
		if rpoIdx[in0.Pred] < rpoIdx[pd.Block] && rpoIdx[in1.Pred] >= rpoIdx[pd.Block] {
			preBlk, preVal, backBlk, backVal = in0.Pred, in0.Val, in1.Pred, in1.Val
		} else if rpoIdx[in1.Pred] < rpoIdx[pd.Block] && rpoIdx[in0.Pred] >= rpoIdx[pd.Block] {
			preBlk, preVal, backBlk, backVal = in1.Pred, in1.Val, in0.Pred, in0.Val
		} else {
			continue
		}
		if preVal == NoVal || backVal == NoVal {
			continue
		}
		bIdx, arrLen, _ := edgeBound(backBlk, pd.Block, true)
		if bIdx != backVal || arrLen == NoVal {
			continue
		}
		// Verify preVal < arrLen holds on entry from preBlk.
		preOK := false
		// Case 0: both preVal and arrLen are compile-time constants with uint32(preVal) < uint32(arrLen).
		if f.Nodes[preVal].Op == OpConstI32 && f.Nodes[arrLen].Op == OpConstI32 &&
			uint32(f.Nodes[preVal].Imm64) < uint32(f.Nodes[arrLen].Imm64) {
			preOK = true
		}
		// Case 1: direct edge preBlk -> hdr proves preVal < arrLen.
		if !preOK {
			if pIdx, pLen, _ := edgeBound(preBlk, pd.Block, true); pLen == arrLen && pIdx == preVal {
				preOK = true
			}
		}
		// Case 2: a dominating single-pred fact proves preVal < arrLen (or const K <= preVal? No: const preVal <= K < arrLen).
		if !preOK && nonNeg[preVal] {
			preIsConst := f.Nodes[preVal].Op == OpConstI32
			preConst := int32(f.Nodes[preVal].Imm64)
			for _, fc := range facts {
				if fc.arrLen != arrLen || !dominates(fc.blk, preBlk) {
					continue
				}
				if fc.idx == preVal {
					preOK = true
					break
				}
				// If preVal is constant C >= 0 and a dominating fact proves K < arrLen with K >= C, then C < arrLen!
				if preIsConst && f.Nodes[fc.idx].Op == OpConstI32 && int32(f.Nodes[fc.idx].Imm64) >= preConst {
					preOK = true
					break
				}
			}
		}
		if preOK {
			facts = append(facts, boundFact{blk: pd.Block, idx: pd.ValID, arrLen: arrLen})
		}
	}

	// Step 2c: Countdown loop induction phis:
	//   phi(preBlk: const start >= 0, backBlk: phi - step) with 1 <= step <= 0x3fffffff.
	//   On any block dominated by a branch proving phi >=s 0 (or !(phi <s 0)),
	//   0 <= phi <= start holds, so uint32(phi) < uint32(L) for any constant L > start.
	type constUpperFact struct {
		blk   uint16
		idx   uint16
		limit uint32 // proven: uint32(idx) < limit
	}
	var upperFacts []constUpperFact
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if pd.Typ != MtI32 || f.Nodes[pd.ValID].Dead || pd.InCount != 2 {
			continue
		}
		hdr := &f.Blocks[pd.Block]
		if !hdr.IsLoopHdr {
			continue
		}
		in0 := f.PhiInputs[pd.InStart]
		in1 := f.PhiInputs[pd.InStart+1]
		var preBlk, preVal, backBlk, backVal uint16
		if rpoIdx[in0.Pred] < rpoIdx[pd.Block] && rpoIdx[in1.Pred] >= rpoIdx[pd.Block] {
			preBlk, preVal, backBlk, backVal = in0.Pred, in0.Val, in1.Pred, in1.Val
		} else if rpoIdx[in1.Pred] < rpoIdx[pd.Block] && rpoIdx[in0.Pred] >= rpoIdx[pd.Block] {
			preBlk, preVal, backBlk, backVal = in1.Pred, in1.Val, in0.Pred, in0.Val
		} else {
			continue
		}
		_ = preBlk
		if preVal == NoVal || backVal == NoVal || f.Nodes[preVal].Op != OpConstI32 {
			continue
		}
		start := int32(f.Nodes[preVal].Imm64)
		if start < 0 || start >= 0x3fffffff {
			continue
		}
		bn := &f.Nodes[backVal]
		isDec := false
		if bn.Op == OpI32Sub && bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
			step := int32(f.Nodes[bn.Arg1].Imm64)
			isDec = step >= 1 && step <= 0x3fffffff
		} else if bn.Op == OpI32Add && ((bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && int32(f.Nodes[bn.Arg1].Imm64) <= -1 && int32(f.Nodes[bn.Arg1].Imm64) >= -0x3fffffff) ||
			(bn.Arg1 == pd.ValID && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 && int32(f.Nodes[bn.Arg0].Imm64) <= -1 && int32(f.Nodes[bn.Arg0].Imm64) >= -0x3fffffff)) {
			isDec = true
		}
		if !isDec {
			continue
		}
		checkGeZero := func(blk *Block, val uint16) uint16 {
			if blk.Term != TermBranch || blk.TermCond == NoVal || blk.Succ0 == blk.Succ1 {
				return NoBlock
			}
			cn := &f.Nodes[blk.TermCond]
			op, a0, a1 := cn.Op, cn.Arg0, cn.Arg1
			inv := false
			if op == OpI32Eqz && a0 != NoVal {
				cn = &f.Nodes[a0]
				op, a0, a1 = cn.Op, cn.Arg0, cn.Arg1
				inv = true
			}
			if op == OpI32GeS && a0 == val && a1 != NoVal && f.Nodes[a1].Op == OpConstI32 && int32(f.Nodes[a1].Imm64) == 0 {
				if inv {
					return blk.Succ1
				}
				return blk.Succ0
			}
			if op == OpI32LtS && a0 == val && a1 != NoVal && f.Nodes[a1].Op == OpConstI32 && int32(f.Nodes[a1].Imm64) == 0 {
				if inv {
					return blk.Succ0
				}
				return blk.Succ1
			}
			return NoBlock
		}
		// Top-tested countdown loop: header branches on phi >=s 0 -> bodyBlk,
		// and bodyBlk must dominate backBlk so phi < 0 cannot reach backBlk and wrap.
		if bodyBlk := checkGeZero(hdr, pd.ValID); bodyBlk != NoBlock && len(f.Blocks[bodyBlk].Preds) == 1 && dominates(bodyBlk, backBlk) {
			upperFacts = append(upperFacts, constUpperFact{blk: bodyBlk, idx: pd.ValID, limit: uint32(start) + 1})
		} else if checkGeZero(&f.Blocks[backBlk], backVal) == pd.Block {
			// Bottom-tested rotated countdown loop: preVal = start >= 0 and backedge
			// only returns to hdr when backVal >=s 0, so 0 <= phi <= start at hdr!
			upperFacts = append(upperFacts, constUpperFact{blk: pd.Block, idx: pd.ValID, limit: uint32(start) + 1})
		}
	}

	// Step 2d: Dominated OpGCV6AsNonNull elision.
	// On any single-pred edge proving x != 0 (e.g. false edge of ref.is_null),
	// or after a dominating OpGCV6AsNonNull(x), mark subsequent OpGCV6AsNonNull(x)
	// with sub=1 so emission skips the redundant null trap.
	type nonNullFact struct {
		blk uint16
		val uint16
	}
	var nnFacts []nonNullFact
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Preds) == 1 {
			p := &f.Blocks[b.Preds[0]]
			if p.Term == TermBranch && p.TermCond != NoVal && p.Succ0 != p.Succ1 {
				isTrue := p.Succ0 == bid
				cn := &f.Nodes[p.TermCond]
				op, a0, a1 := cn.Op, cn.Arg0, cn.Arg1
				if op == OpI32Eqz && a0 != NoVal {
					cn = &f.Nodes[a0]
					op, a0, a1 = cn.Op, cn.Arg0, cn.Arg1
					isTrue = !isTrue
				}
				var nnVal uint16 = NoVal
				if !isTrue && (op == OpI64Eqz || op == OpI32Eqz) {
					nnVal = a0
				} else if !isTrue && (op == OpI64Eq || op == OpI32Eq) && a1 != NoVal && f.Nodes[a1].Op.IsConst() && f.Nodes[a1].Imm64 == 0 {
					nnVal = a0
				} else if isTrue && (op == OpI64Ne || op == OpI32Ne) && a1 != NoVal && f.Nodes[a1].Op.IsConst() && f.Nodes[a1].Imm64 == 0 {
					nnVal = a0
				}
				if nnVal != NoVal {
					nnFacts = append(nnFacts, nonNullFact{blk: bid, val: nnVal})
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpGCV6AsNonNull || nd.Sub != 0 {
				continue
			}
			known := false
			for _, nf := range nnFacts {
				if nf.val == nd.Arg0 && dominates(nf.blk, bid) {
					known = true
					break
				}
			}
			if known {
				nd.Sub = 1
			} else {
				nnFacts = append(nnFacts, nonNullFact{blk: bid, val: nd.Arg0})
			}
		}
	}

	// Walk blocks in RPO order so every surviving OpGCV6BoundsCheck(idx, arrLen)
	// also proves `uint32(idx) < uint32(arrLen)` for all subsequent checks in the
	// same block and all dominated blocks.
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpGCV6BoundsCheck {
				continue
			}
			arg1IsConst := nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32
			arg1Const := uint32(0)
			if arg1IsConst {
				arg1Const = uint32(f.Nodes[nd.Arg1].Imm64)
			}
			if arg1IsConst && nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) < arg1Const {
				nd.Dead = true
				continue
			}
			// i32.rem_u(x, arrLen) already traps if arrLen == 0 and always yields < uint32(arrLen).
			if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpI32RemU && f.Nodes[nd.Arg0].Arg1 == nd.Arg1 {
				nd.Dead = true
				continue
			}
			// Proven leading-zero upper bound against constant array length (e.g. x & 255 < 256,
			// u8/u16 load < 256/65536, x >>u 24 < 256).
			if arg1IsConst && nd.Arg0 != NoVal {
				if lz := f.irKnownLZ32(nd.Arg0); lz > 0 && (uint32(0xFFFFFFFF)>>uint(lz)) < arg1Const {
					nd.Dead = true
					continue
				}
			}
			elided := false
			idxNode := &f.Nodes[nd.Arg0]
			for _, fc := range facts {
				if !dominates(fc.blk, bid) {
					continue
				}
				if !(fc.arrLen == nd.Arg1 || (arg1IsConst && f.Nodes[fc.arrLen].Op == OpConstI32 && uint32(f.Nodes[fc.arrLen].Imm64) <= arg1Const)) {
					continue
				}
				matched := fc.idx == nd.Arg0
				if !matched && fc.slack > 0 && idxNode.Op == OpI32Add && idxNode.Arg0 != NoVal && idxNode.Arg1 != NoVal {
					if idxNode.Arg0 == fc.idx && f.Nodes[idxNode.Arg1].Op == OpConstI32 && uint32(f.Nodes[idxNode.Arg1].Imm64) <= fc.slack {
						matched = true
					} else if idxNode.Arg1 == fc.idx && f.Nodes[idxNode.Arg0].Op == OpConstI32 && uint32(f.Nodes[idxNode.Arg0].Imm64) <= fc.slack {
						matched = true
					}
				}
				if !matched && idxNode.Op == OpI32ShrU && idxNode.Arg0 == fc.idx {
					matched = true
				}
				if !matched && idxNode.Op == OpI32And && (idxNode.Arg0 == fc.idx || idxNode.Arg1 == fc.idx) {
					matched = true
				}
				if !matched && nonNeg[nd.Arg0] {
					fn := &f.Nodes[fc.idx]
					if fn.Op == OpI32Add && fn.Arg0 != NoVal && fn.Arg1 != NoVal {
						if fn.Arg0 == nd.Arg0 && f.Nodes[fn.Arg1].Op == OpConstI32 {
							k := uint32(f.Nodes[fn.Arg1].Imm64)
							if k > 0 && k <= 0x7fffffff {
								matched = true
							}
						} else if fn.Arg1 == nd.Arg0 && f.Nodes[fn.Arg0].Op == OpConstI32 {
							k := uint32(f.Nodes[fn.Arg0].Imm64)
							if k > 0 && k <= 0x7fffffff {
								matched = true
							}
						}
					}
				}
				if matched {
					nd.Dead = true
					elided = true
					break
				}
			}
			if !elided && arg1IsConst {
				for _, uf := range upperFacts {
					if uf.idx == nd.Arg0 && uf.limit <= arg1Const && dominates(uf.blk, bid) {
						nd.Dead = true
						elided = true
						break
					}
				}
			}
			if !elided {
				facts = append(facts, boundFact{blk: bid, idx: nd.Arg0, arrLen: nd.Arg1})
			}
		}
	}
}

// promoteLoopStructFields promotes mutable scalar fields of a single
// loop-invariant struct in a call-free, alloc-free, trap-free single-block
// natural loop to loop-carried SSA phis (loading initial values in the
// preheader and storing final values back on loop exit).
//
//go:noinline
func (f *zRareFunc) promoteLoopStructFields() {
	nBlocks := len(f.Blocks)
	if nBlocks < 3 || len(f.RPO) < 3 {
		return
	}
	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlocks)
	} else {
		f.RARPOIdx = f.RARPOIdx[:nBlocks]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}

	type fieldSpec struct {
		off       uint32
		storeKind uint8
		typ       MachineType
		phiVal    uint16
		curVal    uint16
	}

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 {
			continue
		}
		var preID uint16 = NoBlock
		var backID uint16 = NoBlock
		for _, p := range hdr.Preds {
			if p == hdrID {
				backID = hdrID
			} else if rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdrID] {
				preID = p
			} else {
				backID = p
			}
		}
		if backID == NoBlock || preID == NoBlock {
			continue
		}
		var exitID uint16 = NoBlock
		var bodyID uint16 = NoBlock
		if backID == hdrID {
			if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID {
				exitID = hdr.Succ1
			} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID {
				exitID = hdr.Succ0
			} else {
				continue
			}
		} else {
			// 2-block top-tested loop: hdr -> {body, exit}, body -> hdr.
			if hdr.Succ0 == backID && hdr.Succ1 != backID && hdr.Succ1 != hdrID {
				bodyID = backID
				exitID = hdr.Succ1
			} else if hdr.Succ1 == backID && hdr.Succ0 != backID && hdr.Succ0 != hdrID {
				bodyID = backID
				exitID = hdr.Succ0
			} else {
				continue
			}
			bb := &f.Blocks[bodyID]
			if bb.IsLoopHdr || bb.Term != TermJump || bb.Succ0 != hdrID || len(bb.Preds) != 1 || bb.Preds[0] != hdrID || len(bb.Phis) != 0 {
				continue
			}
		}
		if exitID == NoBlock || len(f.Blocks[exitID].Preds) != 1 || f.Blocks[exitID].Preds[0] != hdrID {
			continue
		}

		// Verify all nodes in loop blocks (hdr, and body if 2-block) are non-trapping,
		// call-free, alloc-free, and collect the single loop-invariant mutated struct baseAddr and fields.
		baseAddr := NoVal
		var fields [8]fieldSpec
		nFields := 0
		ok := true
		loopBlks := [2]uint16{hdrID, bodyID}
		nLoopBlks := 1
		if bodyID != NoBlock {
			nLoopBlks = 2
		}
		inLoop := func(blk uint16) bool {
			return blk == hdrID || (bodyID != NoBlock && blk == bodyID)
		}
		for bi := 0; bi < nLoopBlks && ok; bi++ {
			for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case OpGCV6StructSet:
					if nd.Arg0 == NoVal || inLoop(f.Nodes[nd.Arg0].Block) || nd.Sub&MemRefBarrierFlag != 0 || nd.Flags&FlagGCArrayAccess != 0 {
						ok = false
						break
					}
					sk := nd.Sub &^ MemFlagMask
					var ftyp MachineType
					switch sk {
					case MemI8S, MemI8U, MemI16S, MemI16U, MemI32:
						ftyp = MtI32
					case MemI64:
						ftyp = MtI64
					case MemF32:
						ftyp = MtF32
					case MemF64:
						ftyp = MtF64
					default:
						ok = false
					}
					if !ok || nd.Arg1 == NoVal || int(nd.Arg1) >= len(f.Nodes) || f.Nodes[nd.Arg1].Typ != ftyp || f.Nodes[nd.Arg1].IsGCRef {
						ok = false
						break
					}
					if baseAddr == NoVal {
						baseAddr = nd.Arg0
					} else if baseAddr != nd.Arg0 {
						ok = false
						break
					}
					found := -1
					for k := 0; k < nFields; k++ {
						if fields[k].off == nd.Imm32 {
							if fields[k].storeKind != sk {
								ok = false
							}
							found = k
							break
						}
					}
					if found < 0 {
						if nFields >= len(fields) {
							ok = false
							break
						}
						fields[nFields] = fieldSpec{off: nd.Imm32, storeKind: sk, typ: ftyp}
						nFields++
					}
				case OpGCV6StructGet:
					// Checked in second pass once baseAddr and fields are known.
				case OpGCV6ArrayLoad:
					// Arrays never alias structs; trap-free since OpGCV6BoundsCheck is rejected.
				case OpPhi, OpCopy, OpGlobalGet, OpGlobalSet:
				default:
					if !nd.Op.IsPure() {
						ok = false
					}
				}
				if !ok {
					break
				}
			}
		}
		if !ok || nFields == 0 || baseAddr == NoVal || !f.isNonNullAddr(baseAddr) {
			continue
		}
		// Second pass: ensure no aliasing OpGCV6StructGet and compatible field kinds.
		for bi := 0; bi < nLoopBlks && ok; bi++ {
			for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op != OpGCV6StructGet {
					continue
				}
				if nd.Arg0 != baseAddr {
					if nd.Sub&MemConstBaseFlag == 0 || !f.isNonNullAddr(nd.Arg0) {
						ok = false
						break
					}
					continue
				}
				gk := nd.Sub &^ MemFlagMask
				for k := 0; k < nFields; k++ {
					if fields[k].off != nd.Imm32 {
						continue
					}
					sk := fields[k].storeKind
					compat := false
					switch sk {
					case MemI8S, MemI8U:
						compat = gk == MemI8S || gk == MemI8U
					case MemI16S, MemI16U:
						compat = gk == MemI16S || gk == MemI16U
					case MemI32:
						compat = gk == MemI32
					case MemI64:
						compat = gk == MemI64
					case MemF32:
						compat = gk == MemF32
					case MemF64:
						compat = gk == MemF64
					}
					if !compat {
						ok = false
					}
					break
				}
				if !ok {
					break
				}
			}
		}
		if !ok {
			continue
		}

		// Ensure we have room for new nodes/phis.
		if len(f.Nodes)+nFields*4+16 >= int(NoVal) {
			continue
		}

		// 1. Insert initial loads into preID (before termCond if present).
		pb := &f.Blocks[preID]
		appendPre := func(nid uint16) {
			if pb.Term == TermBranch && pb.TermCond != NoVal && len(pb.Nodes) > 0 && pb.Nodes[len(pb.Nodes)-1] == pb.TermCond {
				last := pb.Nodes[len(pb.Nodes)-1]
				pb.Nodes[len(pb.Nodes)-1] = nid
				pb.Nodes = SlabAppendOne(f.Slab,

					pb.Nodes, last)
				return
			}
			pb.Nodes = SlabAppendOne(f.Slab,

				pb.Nodes, nid)
		}

		var newPhis [8]uint16
		for k := 0; k < nFields; k++ {
			initSub := fields[k].storeKind
			if initSub == MemI8S {
				initSub = MemI8U
			} else if initSub == MemI16S {
				initSub = MemI16U
			}
			initID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:    OpGCV6StructGet,
					Typ:   fields[k].typ,
					Sub:   initSub,
					Arg0:  baseAddr,
					Arg1:  NoVal,
					Arg2:  NoVal,
					Imm32: fields[k].off,
					Block: preID,
				})
			appendPre(initID)

			phiIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppend(f.Slab,

				f.PhiInputs,
				PhiInput{Pred: preID, Val: initID},
				PhiInput{Pred: backID, Val: NoVal},
			)
			phiValID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:    OpPhi,
					Typ:   fields[k].typ,
					Arg0:  phiIdx,
					Arg1:  NoVal,
					Arg2:  NoVal,
					Block: hdrID,
				})
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{
					ValID:   phiValID,
					Local:   0xFFFF,
					Block:   hdrID,
					Typ:     fields[k].typ,
					InStart: inStart,
					InCount: 2,
					InCap:   2,
				})
			hdr.Phis = SlabAppendOne(f.Slab,

				hdr.Phis, phiValID)
			fields[k].phiVal = phiValID
			fields[k].curVal = phiValID
			newPhis[k] = phiValID
		}

		// 2. Rewrite hdr (and body for 2-block loops) in order, replacing promoted StructGet/StructSet.
		remap := make(map[uint16]uint16, 16)
		resolve := func(v uint16) uint16 {
			for {
				nv, ok := remap[v]
				if !ok || nv == v {
					return v
				}
				v = nv
			}
		}

		_ = newPhis
		rewriteBlock := func(blkID uint16) {
			blk := &f.Blocks[blkID]
			newNodes := SlabCap[uint16](f.Slab, len(blk.Nodes)+nFields*2)
			for _, nid := range blk.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op != OpPhi {
					f.RemapNodeArgs(nd, resolve)
				}
				if nd.Op == OpGCV6StructGet && nd.Arg0 == baseAddr {
					k := -1
					for i := 0; i < nFields; i++ {
						if fields[i].off == nd.Imm32 {
							k = i
							break
						}
					}
					if k >= 0 {
						gk := nd.Sub &^ MemFlagMask
						rep := fields[k].curVal
						switch gk {
						case MemI8S:
							extID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32Extend8S, Typ: MtI32, Arg0: rep, Arg1: NoVal, Arg2: NoVal, Block: blkID,
								})
							newNodes = append(newNodes, extID)
							rep = extID
						case MemI8U:
							maskID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0xff, Remat: true, Block: blkID,
								})
							andID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32And, Typ: MtI32, Arg0: rep, Arg1: maskID, Arg2: NoVal, Block: blkID,
								})
							newNodes = append(newNodes, maskID, andID)
							rep = andID
						case MemI16S:
							extID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32Extend16S, Typ: MtI32, Arg0: rep, Arg1: NoVal, Arg2: NoVal, Block: blkID,
								})
							newNodes = append(newNodes, extID)
							rep = extID
						case MemI16U:
							maskID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0xffff, Remat: true, Block: blkID,
								})
							andID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32And, Typ: MtI32, Arg0: rep, Arg1: maskID, Arg2: NoVal, Block: blkID,
								})
							newNodes = append(newNodes, maskID, andID)
							rep = andID
						}
						remap[nid] = rep
						nd.Dead = true
						continue
					}
				}
				if nd.Op == OpGCV6StructSet && nd.Arg0 == baseAddr {
					k := -1
					for i := 0; i < nFields; i++ {
						if fields[i].off == nd.Imm32 {
							k = i
							break
						}
					}
					if k >= 0 {
						fields[k].curVal = nd.Arg1
						nd.Dead = true
						continue
					}
				}
				newNodes = append(newNodes, nid)
			}
			blk.Nodes = SlabAppendSlice(f.Slab, nil, newNodes)
		}

		rewriteBlock(hdrID)
		var exitVals [8]uint16
		for k := 0; k < nFields; k++ {
			exitVals[k] = fields[k].curVal
		}
		if bodyID != NoBlock {
			rewriteBlock(bodyID)
		}

		// 3. Patch promoted phis' backedge inputs to final curVal.
		for k := 0; k < nFields; k++ {
			phiIdx := f.Nodes[fields[k].phiVal].Arg0
			pd := &f.Phis[phiIdx]
			f.PhiInputs[pd.InStart+1].Val = fields[k].curVal
		}

		// 4. Rewrite any remaining uses of dead StructGets in terminators, phis, and other blocks.
		if len(remap) > 0 {
			for bi := range f.Blocks {
				b := &f.Blocks[bi]
				if b.TermCond != NoVal {
					b.TermCond = resolve(b.TermCond)
				}
				if uint16(bi) != hdrID && uint16(bi) != bodyID {
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && nd.Op != OpPhi {
							f.RemapNodeArgs(nd, resolve)
						}
					}
				}
			}
			for i := range f.PhiInputs {
				if f.PhiInputs[i].Val != NoVal {
					f.PhiInputs[i].Val = resolve(f.PhiInputs[i].Val)
				}
			}
		}

		// 5. Store final promoted field values back to the struct at exitID entry.
		eb := &f.Blocks[exitID]
		exitStores := SlabCap[uint16](f.Slab, nFields+len(eb.Nodes))
		for k := 0; k < nFields; k++ {
			stID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:    OpGCV6StructSet,
					Typ:   MtNone,
					Sub:   fields[k].storeKind,
					Arg0:  baseAddr,
					Arg1:  exitVals[k],
					Arg2:  NoVal,
					Imm32: fields[k].off,
					Block: exitID,
				})
			exitStores = append(exitStores, stID)
		}
		exitStores = append(exitStores, eb.Nodes...)
		eb.Nodes = exitStores
	}
}

// EnsureIdomForGC computes RPO-based immediate dominators (stored as block IDs
// in f.RAIdom) for O(depth) DominatesBlock queries during GC safepoint emission.
func (f *Func) EnsureIdomForGC() {
	nBlocks := len(f.Blocks)
	if nBlocks == 0 || len(f.RPO) == 0 {
		return
	}
	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMake[int](f.Slab, nBlocks)
	} else {
		f.RARPOIdx = f.RARPOIdx[:nBlocks]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	if cap(f.RAIdom) < nBlocks {
		f.RAIdom = SlabMake[int](f.Slab, nBlocks)
	} else {
		f.RAIdom = f.RAIdom[:nBlocks]
	}
	idom := f.RAIdom
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = 0
	intersect := func(b1, b2 int) int {
		for b1 != b2 {
			for b1 > b2 {
				b1 = idom[f.RPO[b1]]
			}
			for b2 > b1 {
				b2 = idom[f.RPO[b2]]
			}
		}
		return b1
	}
	changed := true
	for changed {
		changed = false
		for _, bid := range f.RPO[1:] {
			newIdom := -1
			for _, p := range f.Blocks[bid].Preds {
				pi := rpoIdx[p]
				if pi >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = pi
					} else {
						newIdom = intersect(pi, newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}
	idom[f.RPO[0]] = int(f.RPO[0])
	for _, bid := range f.RPO[1:] {
		if pRPO := idom[bid]; pRPO >= 0 {
			idom[bid] = int(f.RPO[pRPO])
		}
	}
}

// DominatesBlock reports whether block dom dominates blk using f.RAIdom.
func (f *Func) DominatesBlock(dom, blk uint16) bool {
	if dom == blk {
		return true
	}
	if int(blk) >= len(f.RAIdom) {
		return false
	}
	cur := int(blk)
	for cur >= 0 {
		if cur == int(dom) {
			return true
		}
		next := f.RAIdom[cur]
		if next == cur || next < 0 {
			return false
		}
		cur = next
	}
	return false
}

// gcValFitsPacked reports whether SSA value v is already guaranteed to be in
// the exact value range of packed WasmGC storage kind sub (so storing v and
// loading it back with sub is the identity function with zero masking/extension).
func gcValFitsPacked(f *Func, v uint16, sub uint8) bool {
	s := sub &^ MemFlagMask
	if s != MemI8S && s != MemI8U && s != MemI16S && s != MemI16U {
		return true
	}
	if v == NoVal || int(v) >= len(f.Nodes) {
		return false
	}
	vn := &f.Nodes[v]
	if vn.Dead {
		return false
	}
	switch vn.Op {
	case OpConstI32:
		u := uint32(vn.Imm64)
		switch s {
		case MemI8U:
			return u <= 0xff
		case MemI8S:
			return int32(u) >= -128 && int32(u) <= 127
		case MemI16U:
			return u <= 0xffff
		case MemI16S:
			return int32(u) >= -32768 && int32(u) <= 32767
		}
	case OpI32Eqz, OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
		OpI64Eqz, OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU,
		OpF32Eq, OpF32Ne, OpF32Lt, OpF32Gt, OpF32Le, OpF32Ge,
		OpF64Eq, OpF64Ne, OpF64Lt, OpF64Gt, OpF64Le, OpF64Ge,
		OpGCV6RefTest:
		return true // always 0 or 1
	case OpI32Extend8S:
		return s == MemI8S || s == MemI16S
	case OpI32Extend16S:
		return s == MemI16S
	case OpI32And:
		for _, a := range [2]uint16{vn.Arg0, vn.Arg1} {
			if a != NoVal && int(a) < len(f.Nodes) && f.Nodes[a].Op == OpConstI32 {
				m := uint32(f.Nodes[a].Imm64)
				switch s {
				case MemI8U:
					if m <= 0xff {
						return true
					}
				case MemI8S:
					if m <= 0x7f {
						return true
					}
				case MemI16U:
					if m <= 0xffff {
						return true
					}
				case MemI16S:
					if m <= 0x7fff {
						return true
					}
				}
			}
		}
	case OpGCV6StructGet:
		return (vn.Sub &^ MemFlagMask) == s
	}
	return false
}

// scalarReplaceNonEscapingStructs performs sound escape analysis and scalar
// replacement for non-escaping OpGCV6StructAlloc nodes. A struct allocation
// that never escapes into memory, calls, returns, phis, selects, or identity
// comparisons — and whose mutations all occur in its defining block — is
// eliminated completely, forwarding every OpGCV6StructGet to the tracked SSA
// field value and folding null/exact-type checks to constants. When all GC
// allocations in f are removed, f.HasGCAlloc is cleared so cross-block GC CSE
// and LICM unlock across the function.
//
//go:noinline
func (f *zRareFunc) scalarReplaceNonEscapingStructs() bool {
	if !f.HasGCAlloc || len(f.Nodes) == 0 || len(f.RPO) == 0 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nNodes := len(f.Nodes)
	var allocs []uint16
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpGCV6StructAlloc ||
				(nd.Op == OpGCV6ArrayAlloc && nd.Imm64 > 0 && nd.Imm64 <= 8 &&
					nd.Arg0 != NoVal && int(nd.Arg0) < nNodes &&
					f.Nodes[nd.Arg0].Op == OpConstI32 && f.Nodes[nd.Arg0].Imm64 <= 32)) {
				allocs = append(allocs, nid)
			}
		}
	}
	if len(allocs) == 0 {
		return false
	}

	// Map each alloc node and its direct non-escaping ref aliases / decodes back
	// to the originating OpGCV6StructAlloc node ID.
	allocOf := SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
	decodeOf := SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
	for i := range allocOf {
		allocOf[i] = NoVal
		decodeOf[i] = NoVal
	}
	escaped := SlabMake[bool](f.TmpSlab, nNodes)
	for _, sid := range allocs {
		allocOf[sid] = sid
	}

	// Propagate ref aliases (AsNonNull, Copy, exact-type RefCast) and Decodes in RPO.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpGCV6AsNonNull, OpCopy:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal {
					allocOf[nid] = allocOf[nd.Arg0]
				}
			case OpGCV6RefCast:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal {
					sid := allocOf[nd.Arg0]
					if nd.Imm32 == f.Nodes[sid].Imm32 {
						allocOf[nid] = sid
					} else {
						escaped[sid] = true
					}
				}
			case OpGCV6Decode:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal {
					decodeOf[nid] = allocOf[nd.Arg0]
				}
			}
		}
	}

	isZeroConst64 := func(v uint16) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		n := &f.Nodes[v]
		return n.Op == OpConstI64 && n.Imm64 == 0
	}

	markEscapeIfTracked := func(v uint16) {
		if v == NoVal || int(v) >= nNodes {
			return
		}
		if s := allocOf[v]; s != NoVal {
			escaped[s] = true
		}
		if s := decodeOf[v]; s != NoVal {
			escaped[s] = true
		}
	}

	// Scan every use across all blocks, phis, and terminators.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		markEscapeIfTracked(b.TermCond)
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi {
				continue
			}
			p := &f.Phis[pnd.Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				markEscapeIfTracked(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpGCV6AsNonNull, OpCopy, OpGCV6Decode, OpI64Eqz:
				// Arg0 allowed to be a tracked alloc ref; never a decode addr.
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] != NoVal {
					escaped[decodeOf[nd.Arg0]] = true
				}
				continue
			case OpGCV6RefCast, OpGCV6RefTest:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
					if s := decodeOf[nd.Arg0]; s != NoVal {
						escaped[s] = true
					}
					if s := allocOf[nd.Arg0]; s != NoVal && nd.Imm32 != f.Nodes[s].Imm32 {
						escaped[s] = true
					}
				}
				markEscapeIfTracked(nd.Arg1)
				continue
			case OpI64Eq, OpI64Ne:
				a0, a1 := nd.Arg0, nd.Arg1
				if a0 != NoVal && int(a0) < nNodes && allocOf[a0] != NoVal && isZeroConst64(a1) {
					continue
				}
				if a1 != NoVal && int(a1) < nNodes && allocOf[a1] != NoVal && isZeroConst64(a0) {
					continue
				}
			case OpGCV6ArrayLen:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] != NoVal && f.Nodes[decodeOf[nd.Arg0]].Op == OpGCV6ArrayAlloc {
					continue
				}
			case OpGCV6StructGet:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] != NoVal {
					isArr := nd.Flags&FlagGCArrayAccess != 0
					if isArr == (f.Nodes[decodeOf[nd.Arg0]].Op == OpGCV6ArrayAlloc) {
						// Allowed read of tracked struct/array; verify non-packed below.
						continue
					}
				}
			case OpGCV6StructSet:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] != NoVal {
					sid := decodeOf[nd.Arg0]
					isArr := nd.Flags&FlagGCArrayAccess != 0
					if isArr == (f.Nodes[sid].Op == OpGCV6ArrayAlloc) {
						// Mutations must stay in the alloc's defining block so all
						// dominated cross-block reads see the final value at end of s.Block.
						if nd.Block != f.Nodes[sid].Block {
							escaped[sid] = true
						}
						// Stored value must not be the alloc itself (or its decode) or escape another tracked alloc.
						markEscapeIfTracked(nd.Arg1)
						continue
					}
				}
			}
			// Default: any other use escapes all referenced tracked allocs/decodes.
			f.forEachNodeUse(nd, markEscapeIfTracked)
		}
	}

	// Collect candidate non-escaping allocs.
	var candidates []uint16
	for _, sid := range allocs {
		if !escaped[sid] {
			candidates = append(candidates, sid)
		}
	}
	if len(candidates) == 0 {
		return false
	}

	// For each candidate, simulate field values in s.Block and validate every
	// StructGet in s.Block and in all other blocks.
	type fieldSlot struct {
		off uint32
		val uint16
	}
	type replEntry struct {
		getID uint16
		valID uint16 // NoVal means synthesize zero constant of getNd.Typ
	}
	var allRepls []replEntry
	eliminated := make([]bool, nNodes)
	nElim := 0

	for _, sid := range candidates {
		sNd := &f.Nodes[sid]
		sBlk := sNd.Block
		isArrAlloc := sNd.Op == OpGCV6ArrayAlloc
		zeroDefault := sNd.Sub&1 != 0
		var nElems, elemSize uint32
		if isArrAlloc {
			nElems = uint32(f.Nodes[sNd.Arg0].Imm64)
			elemSize = uint32(sNd.Imm64)
		}
		var fields [16]fieldSlot
		nFields := 0
		ok := true
		var localRepls []replEntry

		lookupField := func(off uint32) (uint16, bool) {
			for i := 0; i < nFields; i++ {
				if fields[i].off == off {
					return fields[i].val, true
				}
			}
			return NoVal, false
		}
		setField := func(off uint32, val uint16) bool {
			for i := 0; i < nFields; i++ {
				if fields[i].off == off {
					fields[i].val = val
					return true
				}
			}
			if nFields >= len(fields) {
				return false
			}
			fields[nFields] = fieldSlot{off: off, val: val}
			nFields++
			return true
		}
		if isArrAlloc && sNd.Sub&4 != 0 && sNd.Arg1 != NoVal {
			for i := uint32(0); i < nElems; i++ {
				if !setField(8+i*elemSize, sNd.Arg1) {
					ok = false
					break
				}
			}
		}

		// Walk s.Block in exact order.
		seenAlloc := false
		for _, nid := range f.Blocks[sBlk].Nodes {
			if !ok {
				break
			}
			if nid == sid {
				seenAlloc = true
				continue
			}
			if !seenAlloc {
				continue
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpGCV6StructSet && (nd.Flags&FlagGCArrayAccess != 0) == isArrAlloc && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] == sid {
				if isArrAlloc && (nd.Imm32 < 8 || (nd.Imm32-8)%elemSize != 0 || (nd.Imm32-8)/elemSize >= nElems) {
					ok = false
					break
				}
				if !setField(nd.Imm32, nd.Arg1) {
					ok = false
					break
				}
			} else if nd.Op == OpGCV6StructGet && (nd.Flags&FlagGCArrayAccess != 0) == isArrAlloc && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] == sid {
				sub := nd.Sub &^ MemFlagMask
				if isArrAlloc && (nd.Imm32 < 8 || (nd.Imm32-8)%elemSize != 0 || (nd.Imm32-8)/elemSize >= nElems) {
					ok = false
					break
				}
				v, found := lookupField(nd.Imm32)
				if !found {
					if !zeroDefault {
						ok = false
						break
					}
					localRepls = append(localRepls, replEntry{getID: nid, valID: NoVal})
				} else {
					if f.Nodes[v].Typ != nd.Typ || !gcValFitsPacked(f.Func, v, sub) {
						ok = false
						break
					}
					localRepls = append(localRepls, replEntry{getID: nid, valID: v})
				}
			}
		}
		if !ok {
			escaped[sid] = true
			continue
		}

		// Validate all cross-block StructGets (they all see the final field state of s.Block).
		for _, bid := range f.RPO {
			if bid == sBlk {
				continue
			}
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op != OpGCV6StructGet || (nd.Flags&FlagGCArrayAccess != 0) != isArrAlloc {
					continue
				}
				if nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes || decodeOf[nd.Arg0] != sid {
					continue
				}
				sub := nd.Sub &^ MemFlagMask
				if isArrAlloc && (nd.Imm32 < 8 || (nd.Imm32-8)%elemSize != 0 || (nd.Imm32-8)/elemSize >= nElems) {
					ok = false
					break
				}
				v, found := lookupField(nd.Imm32)
				if !found {
					if !zeroDefault {
						ok = false
						break
					}
					localRepls = append(localRepls, replEntry{getID: nid, valID: NoVal})
				} else {
					if f.Nodes[v].Typ != nd.Typ || !gcValFitsPacked(f.Func, v, sub) {
						ok = false
						break
					}
					localRepls = append(localRepls, replEntry{getID: nid, valID: v})
				}
			}
			if !ok {
				break
			}
		}
		if !ok {
			escaped[sid] = true
			continue
		}

		eliminated[sid] = true
		nElim++
		allRepls = append(allRepls, localRepls...)
	}

	if nElim == 0 {
		return false
	}

	// Build replacement map and synthesize zero/boolean constants in entry block as needed.
	remap := make([]uint16, nNodes)
	for i := range remap {
		remap[i] = uint16(i)
	}
	entryBlk := f.RPO[0]
	var zeroI32, zeroI64, zeroF32, zeroF64, oneI32 uint16 = NoVal, NoVal, NoVal, NoVal, NoVal
	getConst := func(op Op, typ MachineType, imm uint64, cache *uint16) uint16 {
		if *cache != NoVal {
			return *cache
		}
		if len(f.Nodes) >= MaxNodes-4 {
			return NoVal
		}
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op:       op,
			Typ:      typ,
			Block:    entryBlk,
			Arg0:     NoVal,
			Arg1:     NoVal,
			Arg2:     NoVal,
			Imm64:    imm,
			HomeSlot: NoSlot,
		})
		f.Blocks[entryBlk].Nodes = SlabPrependOneU16(f.Slab, cid, f.Blocks[entryBlk].Nodes)
		*cache = cid
		return cid
	}
	getZero := func(typ MachineType) uint16 {
		switch typ {
		case MtI32:
			return getConst(OpConstI32, MtI32, 0, &zeroI32)
		case MtI64:
			return getConst(OpConstI64, MtI64, 0, &zeroI64)
		case MtF32:
			return getConst(OpConstF32, MtF32, 0, &zeroF32)
		case MtF64:
			return getConst(OpConstF64, MtF64, 0, &zeroF64)
		default:
			return NoVal
		}
	}

	for _, r := range allRepls {
		val := r.valID
		if val == NoVal {
			val = getZero(f.Nodes[r.getID].Typ)
			if val == NoVal {
				return false
			}
		}
		remap[r.getID] = val
		f.Nodes[r.getID].Dead = true
	}

	// Fold null checks / exact RefTest on eliminated allocs and kill dead alloc/decode/set/alias nodes.
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			if int(nid) >= nNodes {
				continue
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpGCV6StructAlloc, OpGCV6ArrayAlloc:
				if eliminated[nid] {
					nd.Dead = true
				}
			case OpGCV6AsNonNull, OpCopy, OpGCV6RefCast:
				if allocOf[nid] != NoVal && eliminated[allocOf[nid]] {
					nd.Dead = true
				}
			case OpGCV6Decode:
				if decodeOf[nid] != NoVal && eliminated[decodeOf[nid]] {
					nd.Dead = true
				}
			case OpGCV6ArrayLen:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && decodeOf[nd.Arg0] != NoVal && eliminated[decodeOf[nd.Arg0]] {
					remap[nid] = f.Nodes[decodeOf[nd.Arg0]].Arg0
					nd.Dead = true
				}
			case OpGCV6StructSet:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes &&
					decodeOf[nd.Arg0] != NoVal && eliminated[decodeOf[nd.Arg0]] {
					nd.Dead = true
				}
			case OpI64Eqz:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal && eliminated[allocOf[nd.Arg0]] {
					if c := getConst(OpConstI32, MtI32, 0, &zeroI32); c != NoVal {
						remap[nid] = c
						nd.Dead = true
					}
				}
			case OpI64Eq:
				if (nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal && eliminated[allocOf[nd.Arg0]] && isZeroConst64(nd.Arg1)) ||
					(nd.Arg1 != NoVal && int(nd.Arg1) < nNodes && allocOf[nd.Arg1] != NoVal && eliminated[allocOf[nd.Arg1]] && isZeroConst64(nd.Arg0)) {
					if c := getConst(OpConstI32, MtI32, 0, &zeroI32); c != NoVal {
						remap[nid] = c
						nd.Dead = true
					}
				}
			case OpI64Ne:
				if (nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal && eliminated[allocOf[nd.Arg0]] && isZeroConst64(nd.Arg1)) ||
					(nd.Arg1 != NoVal && int(nd.Arg1) < nNodes && allocOf[nd.Arg1] != NoVal && eliminated[allocOf[nd.Arg1]] && isZeroConst64(nd.Arg0)) {
					if c := getConst(OpConstI32, MtI32, 1, &oneI32); c != NoVal {
						remap[nid] = c
						nd.Dead = true
					}
				}
			case OpGCV6RefTest:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && allocOf[nd.Arg0] != NoVal && eliminated[allocOf[nd.Arg0]] {
					if c := getConst(OpConstI32, MtI32, 1, &oneI32); c != NoVal {
						remap[nid] = c
						nd.Dead = true
					}
				}
			}
		}
	}

	resolve := func(v uint16) uint16 {
		if v == NoVal || int(v) >= len(remap) {
			return v
		}
		for int(v) < len(remap) && remap[v] != v {
			v = remap[v]
		}
		return v
	}

	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, resolve)
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = resolve(inp.Val)
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = resolve(b.TermCond)
		}
	}

	// Recompute f.HasGCAlloc: if zero alloc nodes remain, clearing HasGCAlloc
	// unlocks cross-block GC CSE and LICM across the entire function.
	stillHasAlloc := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && (nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc) {
			stillHasAlloc = true
			break
		}
	}
	// Keep f.HasGCAlloc true when !stillHasAlloc so v6AllocMode functions
	// whose allocations were fully eliminated by SRA still emit exact
	// gcFrameRoots metadata instead of hitting the !ir.HasGCAlloc T1 fallback.
	_ = stillHasAlloc
	return true
}

// forwardGCV6StructLoads performs intra-block store-to-load forwarding and
// redundant load elimination for WasmGC v6 OpGCV6StructSet / OpGCV6StructGet
// (even for escaping structs) after inlining, unrolling, and LICM. Clears
// entries on any GC safepoint / call / allocation, and invalidates same-offset
// entries on any OpGCV6StructSet to remain 100% sound under aliasing.
//
//go:noinline
func (f *zRareFunc) forwardGCV6StructLoads() bool {
	if len(f.Nodes) == 0 || len(f.RPO) == 0 {
		return false
	}
	nNodes := len(f.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var remap []uint16
	changed := false

	type fwdEntry struct {
		addr  uint16
		idx   uint16 // NoVal for StructGet/Set; element index for ArrayLoad / Store(ElemAddr)
		off   uint32
		val   uint16
		sub   uint8 // 0 if from StructSet/Store, else MemSub of StructGet/ArrayLoad
		isArr bool
		immut bool // immutable GC field/array element (MemConstBaseFlag): never invalidated by stores
	}
	var tbl [16]fwdEntry

	canonGCAddr := func(arg uint16) uint16 {
		if arg != NoVal && int(arg) < nNodes && f.Nodes[arg].Op == OpGCV6Decode {
			ref := f.Nodes[arg].Arg0
			if ref != NoVal && int(ref) < nNodes && f.Nodes[ref].Op == OpGCV6AsNonNull {
				ref = f.Nodes[ref].Arg0
			}
			if ref != NoVal {
				return ref
			}
		}
		return arg
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		nEnt := 0
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpMemGrow, OpMemCopy, OpMemFill:
				// Linear memory operations cannot mutate WasmGC heap objects.
			case OpGCV6StructAlloc, OpGCV6ArrayAlloc:
				// Allocating a fresh GC object cannot mutate existing fields;
				// preserve non-GC-ref scalar entries (avoiding extending GC ref
				// live ranges across allocation safepoints).
				dst := 0
				for i := 0; i < nEnt; i++ {
					if !f.Nodes[tbl[i].val].IsGCRef {
						tbl[dst] = tbl[i]
						dst++
					}
				}
				nEnt = dst
			case OpCall:
				// If callee never mutates GC fields, preserve all non-GC-ref scalar entries;
				// otherwise preserve only immutable scalar GC fields. Never extend GC-ref
				// live ranges across calls (potential GC safepoints).
				noGCWrite := int(nd.Imm32) < len(f.CalleeClobbers) && f.CalleeClobbers[nd.Imm32].NoGCWrite
				dst := 0
				for i := 0; i < nEnt; i++ {
					if (noGCWrite || tbl[i].immut) && !f.Nodes[tbl[i].val].IsGCRef {
						tbl[dst] = tbl[i]
						dst++
					}
				}
				nEnt = dst
			case OpCallIndirect, OpTailCall:
				// Immutable scalar GC fields cannot be mutated by callees.
				dst := 0
				for i := 0; i < nEnt; i++ {
					if tbl[i].immut && !f.Nodes[tbl[i].val].IsGCRef {
						tbl[dst] = tbl[i]
						dst++
					}
				}
				nEnt = dst
			case OpStore:
				// Raw OpStore on an OpGCV6ElemAddr may mutate any mutable GC array element.
				dst := 0
				for i := 0; i < nEnt; i++ {
					if !tbl[i].isArr || tbl[i].immut {
						tbl[dst] = tbl[i]
						dst++
					}
				}
				nEnt = dst
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpGCV6ElemAddr &&
					nd.Arg1 != NoVal && nEnt < len(tbl) {
					ea := &f.Nodes[nd.Arg0]
					if ea.Arg0 != NoVal && ea.Arg1 != NoVal {
						val := nd.Arg1
						if remap != nil && int(val) < len(remap) {
							for remap[val] != val {
								val = remap[val]
							}
						}
						tbl[nEnt] = fwdEntry{addr: ea.Arg0, idx: ea.Arg1, val: val, sub: 0, isArr: true}
						nEnt++
					}
				}
			case OpGCV6StructSet:
				isArr := nd.Flags&FlagGCArrayAccess != 0
				// Invalidate any mutable entry of the same heap kind (struct vs array) at the
				// same byte offset, plus mutable dynamic-index array entries on constant-offset array.set.
				dst := 0
				for i := 0; i < nEnt; i++ {
					if tbl[i].immut || tbl[i].isArr != isArr || (tbl[i].idx == NoVal && tbl[i].off != nd.Imm32) {
						tbl[dst] = tbl[i]
						dst++
					}
				}
				nEnt = dst
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && nEnt < len(tbl) {
					val := nd.Arg1
					if remap != nil && int(val) < len(remap) {
						for remap[val] != val {
							val = remap[val]
						}
					}
					tbl[nEnt] = fwdEntry{addr: canonGCAddr(nd.Arg0), idx: NoVal, off: nd.Imm32, val: val, sub: 0, isArr: isArr}
					nEnt++
				}
			case OpGCV6StructGet:
				isArr := nd.Flags&FlagGCArrayAccess != 0
				if nd.Arg0 == NoVal {
					continue
				}
				getSub := nd.Sub &^ MemFlagMask
				cAddr := canonGCAddr(nd.Arg0)
				found := -1
				for i := 0; i < nEnt; i++ {
					if tbl[i].isArr == isArr && tbl[i].idx == NoVal && tbl[i].addr == cAddr && tbl[i].off == nd.Imm32 {
						found = i
						break
					}
				}
				if found >= 0 {
					fv := tbl[found].val
					subOK := (tbl[found].sub != 0 && tbl[found].sub == getSub) ||
						(tbl[found].sub == 0 && gcValFitsPacked(f.Func, fv, getSub))
					if subOK && f.Nodes[fv].Typ == nd.Typ && f.Nodes[fv].IsGCRef == nd.IsGCRef && refKindSubsumes(f.Nodes[fv].RefKind, nd.RefKind) {
						if remap == nil {
							remap = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
							for i := range remap {
								remap[i] = uint16(i)
							}
						}
						remap[nid] = fv
						nd.Dead = true
						changed = true
						continue
					}
				}
				if nEnt < len(tbl) {
					tbl[nEnt] = fwdEntry{addr: cAddr, idx: NoVal, off: nd.Imm32, val: nid, sub: getSub, isArr: isArr, immut: nd.Sub&MemConstBaseFlag != 0}
					nEnt++
				}
			case OpGCV6ArrayLoad:
				if nd.Arg0 == NoVal || nd.Arg1 == NoVal {
					continue
				}
				getSub := nd.Sub &^ MemFlagMask
				found := -1
				for i := 0; i < nEnt; i++ {
					if tbl[i].isArr && tbl[i].idx == nd.Arg1 && tbl[i].addr == nd.Arg0 {
						found = i
						break
					}
				}
				if found >= 0 {
					fv := tbl[found].val
					subOK := (tbl[found].sub != 0 && tbl[found].sub == getSub) ||
						(tbl[found].sub == 0 && gcValFitsPacked(f.Func, fv, getSub))
					if subOK && f.Nodes[fv].Typ == nd.Typ && f.Nodes[fv].IsGCRef == nd.IsGCRef && refKindSubsumes(f.Nodes[fv].RefKind, nd.RefKind) {
						if remap == nil {
							remap = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
							for i := range remap {
								remap[i] = uint16(i)
							}
						}
						remap[nid] = fv
						nd.Dead = true
						changed = true
						continue
					}
				}
				if nEnt < len(tbl) {
					tbl[nEnt] = fwdEntry{addr: nd.Arg0, idx: nd.Arg1, val: nid, sub: getSub, isArr: true, immut: nd.Sub&MemConstBaseFlag != 0}
					nEnt++
				}
			}
		}
	}
	if !changed {
		return false
	}
	resolve := func(v uint16) uint16 {
		if v == NoVal || int(v) >= len(remap) {
			return v
		}
		for remap[v] != v {
			v = remap[v]
		}
		return v
	}
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, resolve)
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = resolve(inp.Val)
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = resolve(b.TermCond)
		}
	}
	return true
}

// CollectGCRootsAtPos returns the sorted frame stack offsets (in bytes from SP)
// of all live traced WasmGC references at (blk, pos), mapping register-resident
// refs through regToOff and spilled refs through spillOff.
func (f *Func) CollectGCRootsAtPos(blk uint16, pos int32, regToOff []int32, fused []bool, spillOff func(int16) int32) []uint32 {
	nNodes := len(f.Nodes)
	crossWords := (len(f.RACrossToVal) + 63) / 64
	if crossWords == 0 {
		crossWords = 1
	}
	bo := int(blk) * crossWords
	hasLiveSets := bo+crossWords <= len(f.RALiveIn) && bo+crossWords <= len(f.RALiveOut) && len(f.RAValToCross) > 0

	isLiveOut := func(v uint16) bool {
		if !hasLiveSets || int(v) >= len(f.RAValToCross) {
			return false
		}
		c := f.RAValToCross[v]
		if c == NoVal {
			return false
		}
		return f.RALiveOut[bo+int(c>>6)]&(uint64(1)<<(c&63)) != 0
	}

	isFused := func(v uint16) bool {
		return (int(v) < len(f.Fused) && f.Fused[v]) || (int(v) < len(fused) && fused[v])
	}

	// Single backward pass over nodes at/after pos in blk to mark all values
	// referenced after pos in O(blockLen) instead of O(candidates * blockLen).
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nWords := (nNodes + 63) / 64
	usedBits := SlabMake[uint64](f.TmpSlab, nWords)
	var markUsed func(v uint16)
	markUsed = func(v uint16) {
		if v == NoVal || int(v) >= nNodes {
			return
		}
		w := int(v >> 6)
		bit := uint64(1) << (v & 63)
		if usedBits[w]&bit != 0 {
			return
		}
		usedBits[w] |= bit
		if isFused(v) {
			fn := &f.Nodes[v]
			markUsed(fn.Arg0)
			if fn.Arg1 != NoVal && fn.Op != OpI32Eqz && fn.Op != OpI64Eqz {
				markUsed(fn.Arg1)
			}
			if fn.Arg2 != NoVal && (fn.Op == OpSelect || fn.Op == OpMemCopy || fn.Op == OpMemFill || fn.Op == OpV128Ternary || ((fn.Op == OpLoad || fn.Op == OpStore) && fn.Sub&MemConstBaseFlag != 0)) {
				markUsed(fn.Arg2)
			}
		}
	}

	b := &f.Blocks[blk]
	if b.TermCond != NoVal {
		markUsed(b.TermCond)
	}
	for j := len(b.Nodes) - 1; j >= 0; j-- {
		nid := b.Nodes[j]
		nd := &f.Nodes[nid]
		if nd.Pos < pos {
			break
		}
		if nd.Pos == pos {
			if nd.Op == OpGCV6ArrayAlloc && nd.Arg1 != NoVal {
				markUsed(nd.Arg1)
			}
			if nd.Op == OpGCV6StructAlloc {
				if nd.Arg0 != NoVal {
					markUsed(nd.Arg0)
				}
				if nd.Arg1 != NoVal {
					markUsed(nd.Arg1)
				}
			}
			continue
		}
		if nd.Dead || nd.Op.IsConst() || isFused(nid) {
			continue
		}
		f.forEachNodeUse(nd, markUsed)
	}

	var offs []uint32
	consider := func(v uint16) {
		if int(v) >= nNodes {
			return
		}
		vn := &f.Nodes[v]
		if !vn.IsGCRef || vn.Remat || vn.Dead {
			return
		}
		if !isLiveOut(v) && (usedBits[v>>6]&(uint64(1)<<(v&63)) == 0) {
			return
		}
		var off int32 = -1
		if vn.PhysReg != RegNone && int(vn.PhysReg) < len(regToOff) {
			off = regToOff[vn.PhysReg]
		} else if vn.HomeSlot != NoSlot {
			off = spillOff(vn.HomeSlot)
		}
		if off >= 0 {
			for _, ex := range offs {
				if ex == uint32(off) {
					return
				}
			}
			offs = append(offs, uint32(off))
		}
	}

	if hasLiveSets {
		for w := 0; w < crossWords; w++ {
			for m := f.RALiveIn[bo+w]; m != 0; m &= m - 1 {
				c := w*64 + bits.TrailingZeros64(m)
				if c < len(f.RACrossToVal) {
					consider(f.RACrossToVal[c])
				}
			}
		}
	}
	for _, pnid := range b.Phis {
		consider(pnid)
	}
	for _, nid := range b.Nodes {
		if f.Nodes[nid].Pos >= pos {
			break
		}
		consider(nid)
	}

	for i := 1; i < len(offs); i++ {
		k := offs[i]
		j := i - 1
		for j >= 0 && offs[j] > k {
			offs[j+1] = offs[j]
			j--
		}
		offs[j+1] = k
	}
	return offs
}

// FuncCallsCanGCAlloc reports whether any call node inside f can transitively
// allocate on the GC heap or trigger a GC safepoint.
func FuncCallsCanGCAlloc(m *wasm.Module, f *Func) bool {
	if m == nil || len(m.Code) == 0 || len(m.Code) > 256 || m.ImportedFuncCount() > 0 {
		return true
	}
	n := len(m.Code)
	canAlloc := make([]bool, n)
	directCalls := make([][]int, n)
	hasIndirect := make([]bool, n)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	var imm wasm.InstructionImmediate
	for fi := 0; fi < n; fi++ {
		r := wasm.NewReader(m.Code[fi].BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				canAlloc[fi] = true
				break
			}
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				canAlloc[fi] = true
				break
			}
			switch imm.Kind {
			case wasm.InstrCall, wasm.InstrReturnCall:
				if int(imm.Index) >= n {
					canAlloc[fi] = true
				} else {
					directCalls[fi] = append(directCalls[fi], int(imm.Index))
				}
			case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				hasIndirect[fi] = true
			case wasm.InstrThrow, wasm.InstrThrowRef:
				canAlloc[fi] = true
			}
			if op == 0xfb {
				switch imm.Subopcode {
				case 0, 1, 6, 7, 8, 9, 10, 26, 27:
					canAlloc[fi] = true
				}
			}
			if canAlloc[fi] {
				break
			}
		}
	}
	changed := true
	for changed {
		changed = false
		for fi := 0; fi < n; fi++ {
			if canAlloc[fi] && hasIndirect[fi] {
				continue
			}
			for _, dst := range directCalls[fi] {
				if canAlloc[dst] && !canAlloc[fi] {
					canAlloc[fi] = true
					changed = true
				}
				if hasIndirect[dst] && !hasIndirect[fi] {
					hasIndirect[fi] = true
					changed = true
				}
			}
		}
	}
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		switch nd.Op {
		case OpCall:
			dst := int(nd.Imm32)
			if dst < 0 || dst >= n || canAlloc[dst] || hasIndirect[dst] {
				return true
			}
		case OpCallIndirect:
			typeIdx := nd.Imm32
			reqRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIdx}), false)
			for fi := 0; fi < n; fi++ {
				if fi >= len(m.FuncTypes) {
					return true
				}
				actRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: m.FuncTypes[fi].Index}), false)
				if m.ReferenceTypeSubtype(actRef, reqRef) && (canAlloc[fi] || hasIndirect[fi]) {
					return true
				}
			}
		}
	}
	return false
}

// isGCSafepoint reports whether op can trigger a GC cycle (minor or major),
// promoting nursery objects to tenured space or starting an SATB mark cycle.
func isGCSafepoint(op Op) bool {
	switch op {
	case OpCall, OpCallIndirect, OpTailCall, OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpMemGrow, OpThrow:
		return true
	}
	return false
}

// elideFreshGCWriteBarriers clears MemRefBarrierFlag on OpGCV6StructSet stores
// targeting freshly allocated guaranteed-nursery objects when NO CFG path from
// the allocation to the store crosses any GC safepoint (including safepoint-free
// initializer loops and diamonds).
//
// Soundness against SLUICE (v6 GC):
//   - Guaranteed-nursery allocations (struct/array <= 4096B <= MaxSmallObject)
//     are never placed in LOS or tenured space during normal execution, and
//     cannot be promoted before the next safepoint, so generational remembered-set
//     card marks are unnecessary.
//   - Because no safepoint occurred since allocation, the object was not part of
//     any pre-existing SATB snapshot, so overwriting its slots requires no SATB
//     old-value logging.
//
//go:noinline
func (f *zRareFunc) elideFreshGCWriteBarriers() bool {
	if !f.HasGCAlloc || len(f.Nodes) == 0 || len(f.RPO) == 0 {
		return false
	}
	const maxTrackedAllocs = 64
	const maxNurseryObjBytes = 4096 // strictly <= cage.MaxSmallObject (8192)
	nNodes := len(f.Nodes)
	nBlocks := len(f.Blocks)

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	originBit := SlabMakeNoZero[uint8](f.TmpSlab, nNodes)
	for i := range originBit {
		originBit[i] = 0xFF
	}

	hasBarrierSet := false
	hasZeroDefault := false
	nAllocs := uint8(0)
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpGCV6StructSet:
				if nd.Sub&MemRefBarrierFlag != 0 {
					hasBarrierSet = true
				}
			case OpGCV6StructAlloc:
				if nAllocs < maxTrackedAllocs && nd.Imm64 > 0 && nd.Imm64 <= maxNurseryObjBytes {
					originBit[nid] = nAllocs
					nAllocs++
					if nd.Sub&1 != 0 && nd.Imm64 > 4 && nd.Imm64 <= 64 {
						hasZeroDefault = true
					}
				}
			case OpGCV6ArrayAlloc:
				if nAllocs < maxTrackedAllocs && nd.Imm64 > 0 && nd.Imm64 <= 16 &&
					nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpConstI32 {
					nElems := uint64(uint32(f.Nodes[nd.Arg0].Imm64))
					if nElems <= maxNurseryObjBytes {
						objSize := (8 + nElems*nd.Imm64 + 7) &^ 7
						if objSize <= maxNurseryObjBytes {
							originBit[nid] = nAllocs
							nAllocs++
						}
					}
				}
			}
		}
	}
	if nAllocs == 0 || (!hasBarrierSet && !hasZeroDefault) {
		return false
	}

	// Propagate allocation origin through address-deriving ops and single-origin Phis in RPO.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi || originBit[pnid] != 0xFF {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			if pd.InCount == 0 {
				continue
			}
			common := uint8(0xFF)
			allMatch := true
			for k := uint16(0); k < pd.InCount; k++ {
				v := f.PhiInputs[pd.InStart+uint32(k)].Val
				if v == NoVal || int(v) >= nNodes {
					allMatch = false
					break
				}
				ob := originBit[v]
				if ob == 0xFF {
					allMatch = false
					break
				}
				if common == 0xFF {
					common = ob
				} else if common != ob {
					allMatch = false
					break
				}
			}
			if allMatch && common != 0xFF {
				originBit[pnid] = common
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || originBit[nid] != 0xFF {
				continue
			}
			switch nd.Op {
			case OpGCV6AsNonNull, OpCopy, OpGCV6RefCast, OpGCV6Decode, OpGCV6ElemAddr:
				if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
					originBit[nid] = originBit[nd.Arg0]
				}
			case OpI64Add:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && int(nd.Arg0) < nNodes && int(nd.Arg1) < nNodes {
					if b0 := originBit[nd.Arg0]; b0 != 0xFF && f.Nodes[nd.Arg1].Op.IsConst() {
						originBit[nid] = b0
					} else if b1 := originBit[nd.Arg1]; b1 != 0xFF && f.Nodes[nd.Arg0].Op.IsConst() {
						originBit[nid] = b1
					}
				}
			}
		}
	}

	elided := false
	if hasBarrierSet {
		inRPO := SlabMake[bool](f.TmpSlab, nBlocks)
		for _, bid := range f.RPO {
			inRPO[bid] = true
		}

		inFresh := SlabMake[uint64](f.TmpSlab, nBlocks)
		outFresh := SlabMakeNoZero[uint64](f.TmpSlab, nBlocks)
		for i := range outFresh {
			outFresh[i] = ^uint64(0)
		}

		entry := f.RPO[0]
		for iter := 0; iter < 16; iter++ {
			changed := false
			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				var inMask uint64
				if bid == entry {
					inMask = 0
				} else {
					inMask = ^uint64(0)
					hasPred := false
					for _, p := range b.Preds {
						if int(p) < nBlocks && inRPO[p] {
							inMask &= outFresh[p]
							hasPred = true
						}
					}
					if !hasPred {
						inMask = 0
					}
				}
				inFresh[bid] = inMask
				cur := inMask
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
						cur = 0
						if bit := originBit[nid]; bit < maxTrackedAllocs {
							cur = uint64(1) << bit
						}
					} else if isGCSafepoint(nd.Op) {
						cur = 0
					}
				}
				if cur != outFresh[bid] {
					outFresh[bid] = cur
					changed = true
				}
			}
			if !changed {
				break
			}
		}

		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			cur := inFresh[bid]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
					cur = 0
					if bit := originBit[nid]; bit < maxTrackedAllocs {
						cur = uint64(1) << bit
					}
				} else if isGCSafepoint(nd.Op) {
					cur = 0
				} else if nd.Op == OpGCV6StructSet && nd.Sub&MemRefBarrierFlag != 0 {
					if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
						if bit := originBit[nd.Arg0]; bit < maxTrackedAllocs && cur&(uint64(1)<<bit) != 0 {
							nd.Sub &^= MemRefBarrierFlag
							elided = true
						}
					}
				}
			}
		}
	}

	if !hasZeroDefault {
		return elided
	}
	// Redundant zero-init elision: for small struct.new_default (OpGCV6StructAlloc
	// with Sub&1 != 0, Imm64 <= 64), if every 4-byte payload word [4..objSize) is
	// overwritten in the same block before any read or safepoint, clear Sub&1.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for idx, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpGCV6StructAlloc || nd.Sub&1 == 0 || nd.Imm64 <= 4 || nd.Imm64 > 64 || nd.Imm64&3 != 0 {
				continue
			}
			allocBit := originBit[nid]
			if allocBit >= maxTrackedAllocs {
				continue
			}
			nWords := uint32((nd.Imm64 - 4) / 4)
			fullMask := uint16((uint32(1) << nWords) - 1)
			var covered uint16
			for j := idx + 1; j < len(b.Nodes); j++ {
				jn := &f.Nodes[b.Nodes[j]]
				if jn.Dead {
					continue
				}
				if isGCSafepoint(jn.Op) {
					break
				}
				if jn.Op == OpGCV6StructGet && jn.Arg0 != NoVal && int(jn.Arg0) < nNodes && originBit[jn.Arg0] == allocBit {
					break
				}
				if jn.Op == OpGCV6StructSet && jn.Flags&FlagGCArrayAccess == 0 &&
					jn.Arg0 != NoVal && int(jn.Arg0) < nNodes && originBit[jn.Arg0] == allocBit {
					sz := uint32(MemSizeBytes(jn.Sub &^ MemFlagMask))
					if jn.Imm32 >= 4 && jn.Imm32&3 == 0 && (sz == 4 || sz == 8) && uint64(jn.Imm32)+uint64(sz) <= nd.Imm64 {
						w0 := (jn.Imm32 - 4) / 4
						covered |= 1 << w0
						if sz == 8 {
							covered |= 1 << (w0 + 1)
						}
						if covered == fullMask {
							nd.Sub &^= 1
							elided = true
							break
						}
					}
				}
			}
		}
	}
	return elided
}

// ElideFreshGCWriteBarriers exports fresh-object write-barrier elision for unit tests.
func (f *Func) ElideFreshGCWriteBarriers() bool {
	return (&zRareFunc{f}).elideFreshGCWriteBarriers()
}
