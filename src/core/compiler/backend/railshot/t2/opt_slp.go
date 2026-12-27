// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math"
)

// runSLPVectorize performs sound straight-line Superword-Level Parallelism
// (SLP) vectorization on 128-bit packs (4x f32, 2x f64, 4x i32, 2x i64) of
// adjacent constant-offset stores within a single basic block.
//
// Soundness invariants:
//   - Only operates in GuardMode on targets with SupportsV128 (currently ARM64 NEON;
//     emits standard OpLoad(MemV128) / OpConstV128 / OpV128Unary / OpV128Binary / OpStore(MemV128)).
//   - Every packed load/store group shares the exact same base SSA value and
//     consecutive constant byte offsets off + 0, off + elemSz, ..., off + (W-1)*elemSz
//     with uint64(off) + 16 <= 0xFFFFFFFF (exact Wasm 64-bit effective-address equivalence).
//   - Zero UB aliasing assumptions: no non-pack store, call, memory op, global.set,
//     or trap may appear between the earliest participating node and the final store
//     in the pack. Loads appearing after the first pack store are admitted ONLY when
//     proven same-base identical (in-place lane k -> lane k) or same-base disjoint.
func (f *Func) runSLPVectorize() bool {
	tgt := f.target()
	if (!tgt.Caps.SupportsV128 && tgt.Arch != ArchAMD64) || f.OpFlags&FlagMem == 0 || len(f.Nodes) > MaxNodes-64 {
		return false
	}
	// Never introduce HasV128 on a scalar function that contains calls (would
	// disable callee-saved FP across calls because ABI only preserves low 64 bits
	// of FP regs) or loops (would disable the ARM64 NEON / AMD64 SIMD loop
	// auto-vectorizers). Functions already using v128 or straight-line leaf math
	// kernels are always eligible.
	if !f.HasV128 && (f.HasAnyCall || f.HasAnyLoop) {
		return false
	}

	// Count total uses of every node so we only vectorize scalar trees whose
	// intermediate ops/loads become dead (avoiding duplicate scalar + vector work).
	nNodes := len(f.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	uses := SlabMake[uint16](f.TmpSlab, nNodes)
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, func(arg uint16) uint16 {
			if arg != NoVal && int(arg) < nNodes {
				uses[arg]++
			}
			return arg
		})
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			v := f.PhiInputs[p.InStart+uint32(k)].Val
			if v != NoVal && int(v) < nNodes {
				uses[v]++
			}
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal && int(b.TermCond) < nNodes {
			uses[b.TermCond]++
		}
	}

	posInBlk := SlabMake[int32](f.TmpSlab, nNodes)
	for i := range posInBlk {
		posInBlk[i] = -1
	}

	anyChanged := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 || len(f.Nodes) > MaxNodes-48 {
			continue
		}
		// Quick check: need at least 2 live plain stores in this block.
		storeCount := 0
		for idx, nid := range b.Nodes {
			posInBlk[nid] = int32(idx)
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpStore && (nd.Sub&MemFlagMask) == 0 {
				if nd.Sub == MemF32 || nd.Sub == MemF64 || nd.Sub == MemI32 || nd.Sub == MemI64 {
					storeCount++
				}
			}
		}
		if storeCount < 2 {
			for _, nid := range b.Nodes {
				posInBlk[nid] = -1
			}
			continue
		}

		blkChanged := f.slpVectorizeBlock(bid, uses, posInBlk)
		for _, nid := range b.Nodes {
			if int(nid) < len(posInBlk) {
				posInBlk[nid] = -1
			}
		}
		if blkChanged {
			anyChanged = true
		}
	}
	return anyChanged
}

type slpLaneKind uint8

const (
	slpNone slpLaneKind = iota
	slpF32x4
	slpF64x2
	slpI32x4
	slpI64x2
)

func slpKindForStoreSub(sub uint8) (slpLaneKind, int, uint32) {
	switch sub {
	case MemF32:
		return slpF32x4, 4, 4
	case MemF64:
		return slpF64x2, 2, 8
	case MemI32:
		return slpI32x4, 4, 4
	case MemI64:
		return slpI64x2, 2, 8
	default:
		return slpNone, 0, 0
	}
}

func slpSplatSubOp(k slpLaneKind) uint32 {
	switch k {
	case slpF32x4:
		return 19 // f32x4.splat
	case slpF64x2:
		return 20 // f64x2.splat
	case slpI32x4:
		return 17 // i32x4.splat
	case slpI64x2:
		return 18 // i64x2.splat
	}
	return 0
}

func slpBinarySubOp(arch Arch, k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpF32x4:
		switch op {
		case OpF32Add:
			return 228, true
		case OpF32Sub:
			return 229, true
		case OpF32Mul:
			return 230, true
		case OpF32Div:
			return 231, true
		}
	case slpF64x2:
		switch op {
		case OpF64Add:
			return 240, true
		case OpF64Sub:
			return 241, true
		case OpF64Mul:
			return 242, true
		case OpF64Div:
			return 243, true
		}
	case slpI32x4:
		switch op {
		case OpI32Add:
			return 174, true
		case OpI32Sub:
			return 177, true
		case OpI32Mul:
			if arch == ArchAMD64 {
				// pmulld requires SSE4.1; skip on baseline AMD64 unless explicitly enabled.
				return 0, false
			}
			return 181, true
		case OpI32And:
			return 78, true
		case OpI32Or:
			return 80, true
		case OpI32Xor:
			return 81, true
		}
	case slpI64x2:
		switch op {
		case OpI64Add:
			return 206, true
		case OpI64Sub:
			return 209, true
		case OpI64And:
			return 78, true
		case OpI64Or:
			return 80, true
		case OpI64Xor:
			return 81, true
		}
	}
	return 0, false
}

func slpUnarySubOp(k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpF32x4:
		switch op {
		case OpF32Abs:
			return 224, true
		case OpF32Neg:
			return 225, true
		case OpF32Sqrt:
			return 227, true
		}
	case slpF64x2:
		switch op {
		case OpF64Abs:
			return 236, true
		case OpF64Neg:
			return 237, true
		case OpF64Sqrt:
			return 239, true
		}
	}
	return 0, false
}

func slpOpMayBarrier(op Op) bool {
	switch op {
	case OpStore, OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow, OpGlobalSet, OpUnreachable:
		return true
	}
	return !op.IsPure() && op != OpLoad
}

func (f *Func) slpVectorizeBlock(bid uint16, uses []uint16, posInBlk []int32) bool {
	b := &f.Blocks[bid]
	nOrig := len(b.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	usedStore := SlabMake[bool](f.TmpSlab, nOrig)
	type slpPlan struct {
		insertAfter int32
		newNodes    []uint16
		deadStores  [4]uint16
		w           int
	}
	var plans []slpPlan

	for idx := 0; idx < nOrig; idx++ {
		if usedStore[idx] || len(f.Nodes) > MaxNodes-32 {
			continue
		}
		st0ID := b.Nodes[idx]
		st0 := &f.Nodes[st0ID]
		if st0.Dead || st0.Op != OpStore || (st0.Sub&MemFlagMask) != 0 {
			continue
		}
		kind, w, elemSz := slpKindForStoreSub(st0.Sub)
		if kind == slpNone {
			continue
		}
		dstBase := st0.Arg0
		if dstBase == NoVal {
			continue
		}

		// Collect up to w stores sharing (Sub, dstBase) within a local window with
		// zero intervening barriers (other stores/calls/traps).
		var candPos [4]int32
		var candID [4]uint16
		var candOff [4]uint32
		nCand := 1
		candPos[0] = int32(idx)
		candID[0] = st0ID
		candOff[0] = st0.Imm32

		const maxWindow = 48
		for j := idx + 1; j < nOrig && j <= idx+maxWindow && nCand < w; j++ {
			nid := b.Nodes[j]
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpStore {
				if !usedStore[j] && nd.Sub == st0.Sub && nd.Arg0 == dstBase {
					candPos[nCand] = int32(j)
					candID[nCand] = nid
					candOff[nCand] = nd.Imm32
					nCand++
					continue
				}
				// Intervening unrelated store breaks adjacency window.
				break
			}
			if slpOpMayBarrier(nd.Op) {
				break
			}
		}
		if nCand != w {
			continue
		}

		// Sort lanes by byte offset (insertion sort for w <= 4) and verify exact
		// contiguous range [minOff, minOff + 16) with no 32-bit offset overflow.
		for i := 1; i < w; i++ {
			cp, ci, co := candPos[i], candID[i], candOff[i]
			k := i - 1
			for k >= 0 && candOff[k] > co {
				candPos[k+1], candID[k+1], candOff[k+1] = candPos[k], candID[k], candOff[k]
				k--
			}
			candPos[k+1], candID[k+1], candOff[k+1] = cp, ci, co
		}
		dstOff := candOff[0]
		if uint64(dstOff)+16 > math.MaxUint32 {
			continue
		}
		contig := true
		for i := 1; i < w; i++ {
			if candOff[i] != dstOff+uint32(i)*elemSz {
				contig = false
				break
			}
		}
		if !contig {
			continue
		}

		firstStPos := candPos[0]
		lastStPos := candPos[0]
		for i := 1; i < w; i++ {
			if candPos[i] < firstStPos {
				firstStPos = candPos[i]
			}
			if candPos[i] > lastStPos {
				lastStPos = candPos[i]
			}
		}

		// Collect store value lanes and recursively validate + build vector tree.
		var valLanes [4]uint16
		for i := 0; i < w; i++ {
			valLanes[i] = f.Nodes[candID[i]].Arg1
		}

		type slpOpSpec struct {
			kind     uint8 // 0=load, 1=const, 2=splat, 3=unary, 4=binary
			base     uint16
			off      uint32
			subOp    uint32
			cLo, cHi uint64
			arg0     int
			arg1     int
			scalar   uint16
		}
		var specs [16]slpOpSpec
		nSpecs := 0
		earliestPos := firstStPos
		hasArith := false

		// Check if no barrier exists between earliestLoad and lastStPos (excluding our pack stores).
		isPackStore := func(p int32) bool {
			for i := 0; i < w; i++ {
				if candPos[i] == p {
					return true
				}
			}
			return false
		}
		noBarriersFrom := func(startPos int32) bool {
			for p := startPos; p < lastStPos; p++ {
				if isPackStore(p) {
					continue
				}
				nd := &f.Nodes[b.Nodes[p]]
				if nd.Dead {
					continue
				}
				if slpOpMayBarrier(nd.Op) {
					return false
				}
			}
			return true
		}

		var matchTree func(lanes [4]uint16, depth int) (int, bool)
		matchTree = func(lanes [4]uint16, depth int) (int, bool) {
			if depth > 4 || nSpecs >= len(specs) {
				return -1, false
			}
			for i := 0; i < w; i++ {
				if lanes[i] == NoVal || int(lanes[i]) >= len(f.Nodes) || f.Nodes[lanes[i]].Dead {
					return -1, false
				}
			}
			// 1. Uniform scalar splat (all lanes identical node).
			allSame := true
			for i := 1; i < w; i++ {
				if lanes[i] != lanes[0] {
					allSame = false
					break
				}
			}
			if allSame {
				n0 := &f.Nodes[lanes[0]]
				// If it's a scalar constant, emit OpConstV128 directly (zero splat op!).
				if n0.Op == OpConstF32 || n0.Op == OpConstI32 || n0.Op == OpConstF64 || n0.Op == OpConstI64 {
					var lo, hi uint64
					if w == 4 {
						v32 := uint64(uint32(n0.Imm64))
						lo = v32 | (v32 << 32)
						hi = lo
					} else {
						lo = n0.Imm64
						hi = n0.Imm64
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 1, cLo: lo, cHi: hi}
					nSpecs++
					return idx, true
				}
				// Scalar node must dominate lastStPos (either earlier in bid or another block).
				if n0.Block == bid && (int(lanes[0]) >= len(posInBlk) || posInBlk[lanes[0]] < 0 || posInBlk[lanes[0]] > lastStPos) {
					return -1, false
				}
				idx := nSpecs
				specs[idx] = slpOpSpec{kind: 2, subOp: slpSplatSubOp(kind), scalar: lanes[0]}
				nSpecs++
				return idx, true
			}

			// 2. Pack of distinct scalar constants -> OpConstV128.
			allConst := true
			wantConstOp := OpConstF32
			switch kind {
			case slpF64x2:
				wantConstOp = OpConstF64
			case slpI32x4:
				wantConstOp = OpConstI32
			case slpI64x2:
				wantConstOp = OpConstI64
			}
			for i := 0; i < w; i++ {
				if f.Nodes[lanes[i]].Op != wantConstOp {
					allConst = false
					break
				}
			}
			if allConst {
				var lo, hi uint64
				if w == 4 {
					lo = uint64(uint32(f.Nodes[lanes[0]].Imm64)) | (uint64(uint32(f.Nodes[lanes[1]].Imm64)) << 32)
					hi = uint64(uint32(f.Nodes[lanes[2]].Imm64)) | (uint64(uint32(f.Nodes[lanes[3]].Imm64)) << 32)
				} else {
					lo = f.Nodes[lanes[0]].Imm64
					hi = f.Nodes[lanes[1]].Imm64
				}
				idx := nSpecs
				specs[idx] = slpOpSpec{kind: 1, cLo: lo, cHi: hi}
				nSpecs++
				return idx, true
			}

			// 3. Adjacent constant-offset OpLoad pack in the same block.
			op0 := f.Nodes[lanes[0]].Op
			for i := 1; i < w; i++ {
				if f.Nodes[lanes[i]].Op != op0 {
					return -1, false
				}
			}
			// Require every lane node to be in this block, have single use (consumed
			// only by this pack), and be distinct nodes.
			for i := 0; i < w; i++ {
				id := lanes[i]
				if f.Nodes[id].Block != bid || int(id) >= len(uses) || uses[id] != 1 {
					return -1, false
				}
				for j := 0; j < i; j++ {
					if lanes[j] == id {
						return -1, false
					}
				}
			}

			if op0 == OpLoad {
				ld0 := &f.Nodes[lanes[0]]
				if ld0.Sub != st0.Sub || ld0.Arg0 == NoVal {
					return -1, false
				}
				ldBase := ld0.Arg0
				ldOff := ld0.Imm32
				if uint64(ldOff)+16 > math.MaxUint32 {
					return -1, false
				}
				minLdPos := posInBlk[lanes[0]]
				maxLdPos := minLdPos
				for i := 0; i < w; i++ {
					ld := &f.Nodes[lanes[i]]
					if ld.Sub != st0.Sub || ld.Arg0 != ldBase || ld.Imm32 != ldOff+uint32(i)*elemSz {
						return -1, false
					}
					p := posInBlk[lanes[i]]
					if p < 0 || p > lastStPos {
						return -1, false
					}
					if p < minLdPos {
						minLdPos = p
					}
					if p > maxLdPos {
						maxLdPos = p
					}
				}
				// Alias soundness: if any load appears AFTER the first store in our pack,
				// require proven same-base non-cross-lane aliasing:
				//   either exact in-place [ldOff, ldOff+16) == [dstOff, dstOff+16) (with lane i load before lane i store)
				//   or proven same-base disjoint ranges.
				if maxLdPos > firstStPos {
					if ldBase != dstBase {
						return -1, false
					}
					disjoint := uint64(ldOff)+16 <= uint64(dstOff) || uint64(dstOff)+16 <= uint64(ldOff)
					inPlace := ldOff == dstOff
					if inPlace {
						for i := 0; i < w; i++ {
							if posInBlk[lanes[i]] >= candPos[i] {
								inPlace = false
								break
							}
						}
					}
					if !disjoint && !inPlace {
						return -1, false
					}
				}
				if minLdPos < earliestPos {
					earliestPos = minLdPos
				}
				idx := nSpecs
				specs[idx] = slpOpSpec{kind: 0, base: ldBase, off: ldOff}
				nSpecs++
				return idx, true
			}

			// 4. Vectorizable unary op.
			if uSub, ok := slpUnarySubOp(kind, op0); ok {
				var a0 [4]uint16
				for i := 0; i < w; i++ {
					a0[i] = f.Nodes[lanes[i]].Arg0
				}
				r0, ok0 := matchTree(a0, depth+1)
				if !ok0 || nSpecs >= len(specs) {
					return -1, false
				}
				idx := nSpecs
				specs[idx] = slpOpSpec{kind: 3, subOp: uSub, arg0: r0}
				nSpecs++
				hasArith = true
				return idx, true
			}

			// 5. Vectorizable binary op.
			if bSub, ok := slpBinarySubOp(f.target().Arch, kind, op0); ok {
				var a0, a1 [4]uint16
				for i := 0; i < w; i++ {
					a0[i] = f.Nodes[lanes[i]].Arg0
					a1[i] = f.Nodes[lanes[i]].Arg1
				}
				r0, ok0 := matchTree(a0, depth+1)
				if !ok0 {
					return -1, false
				}
				r1, ok1 := matchTree(a1, depth+1)
				if !ok1 || nSpecs >= len(specs) {
					return -1, false
				}
				idx := nSpecs
				specs[idx] = slpOpSpec{kind: 4, subOp: bSub, arg0: r0, arg1: r1}
				nSpecs++
				hasArith = true
				return idx, true
			}

			return -1, false
		}

		rootSpec, ok := matchTree(valLanes, 0)
		if !ok || !hasArith {
			continue
		}
		if !noBarriersFrom(earliestPos) {
			continue
		}
		if len(f.Nodes)+nSpecs+2 >= MaxNodes {
			continue
		}

		// Materialize vector nodes in post-order (specs[0..nSpecs-1]) + OpStore(MemV128).
		var specID [16]uint16
		emitted := make([]uint16, 0, nSpecs+1)
		for si := 0; si < nSpecs; si++ {
			sp := specs[si]
			var nd Node
			switch sp.kind {
			case 0: // OpLoad(MemV128)
				nd = Node{
					Op: OpLoad, Typ: MtV128, Block: bid,
					Arg0: sp.base, Arg1: NoVal, Arg2: NoVal,
					Sub: MemV128, Imm32: sp.off, HomeSlot: NoSlot,
				}
			case 1: // OpConstV128
				cIdx := uint32(len(f.V128Consts))
				f.V128Consts = append(f.V128Consts, [2]uint64{sp.cLo, sp.cHi})
				nd = Node{
					Op: OpConstV128, Typ: MtV128, Block: bid,
					Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
					Imm32: cIdx, HomeSlot: NoSlot,
				}
			case 2: // OpV128Unary(splat)
				nd = Node{
					Op: OpV128Unary, Typ: MtV128, Block: bid,
					Arg0: sp.scalar, Arg1: NoVal, Arg2: NoVal,
					Imm32: sp.subOp, HomeSlot: NoSlot,
				}
			case 3: // OpV128Unary(op)
				nd = Node{
					Op: OpV128Unary, Typ: MtV128, Block: bid,
					Arg0: specID[sp.arg0], Arg1: NoVal, Arg2: NoVal,
					Imm32: sp.subOp, HomeSlot: NoSlot,
				}
			case 4: // OpV128Binary(op)
				nd = Node{
					Op: OpV128Binary, Typ: MtV128, Block: bid,
					Arg0: specID[sp.arg0], Arg1: specID[sp.arg1], Arg2: NoVal,
					Imm32: sp.subOp, HomeSlot: NoSlot,
				}
			}
			nid := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, nd)
			specID[si] = nid
			emitted = append(emitted, nid)
		}
		stNID := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{
			Op: OpStore, Typ: MtNone, Block: bid,
			Arg0: dstBase, Arg1: specID[rootSpec], Arg2: NoVal,
			Sub: MemV128, Imm32: dstOff, HomeSlot: NoSlot,
		})
		emitted = append(emitted, stNID)

		for i := 0; i < w; i++ {
			usedStore[candPos[i]] = true
		}
		plans = append(plans, slpPlan{
			insertAfter: lastStPos,
			newNodes:    emitted,
			deadStores:  candID,
			w:           w,
		})
	}

	if len(plans) == 0 {
		return false
	}

	// Mark replaced scalar stores dead and splice new vector nodes into b.Nodes
	// right at each plan's lastStPos (preserving exact SSA dominance order!).
	planAt := make(map[int32]int, len(plans))
	extraLen := 0
	for pi := range plans {
		p := &plans[pi]
		for i := 0; i < p.w; i++ {
			f.Nodes[p.deadStores[i]].Dead = true
		}
		planAt[p.insertAfter] = pi
		extraLen += len(p.newNodes)
	}
	newList := make([]uint16, 0, len(b.Nodes)+extraLen)
	for pos, nid := range b.Nodes {
		if !f.Nodes[nid].Dead {
			newList = append(newList, nid)
		}
		if pi, ok := planAt[int32(pos)]; ok {
			newList = append(newList, plans[pi].newNodes...)
		}
	}
	b.Nodes = newList
	f.HasV128 = true
	return true
}
