// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import (
	"encoding/binary"
	"math"
)

// runSLPVectorize performs sound straight-line Superword-Level Parallelism
// (SLP) vectorization on 128-bit packs (4x f32, 2x f64, 4x i32, 2x i64) of:
//  1. Adjacent constant-offset stores within a single basic block (supporting
//     plain, MemHostBaseFlag, MemConstBaseFlag, proven-non-wrapping Add(base, c),
//     and static OpConstI32 addresses).
//  2. Horizontal reduction chains (4-way i32 / 2-way i64 add/xor/or/and, and
//     exact IEEE-754 left-to-right 4-way f32 / 2-way f64 dot-product reductions).
//
// Soundness invariants:
//   - Only operates in GuardMode on targets with SupportsV128.
//   - Every packed load/store group shares the exact same canonical base and
//     consecutive constant byte offsets off + 0, off + elemSz, ..., off + (W-1)*elemSz
//     with uint64(off) + 16 <= 0xFFFFFFFF (exact Wasm 64-bit effective-address equivalence).
//   - Zero UB aliasing assumptions: no non-pack store, call, memory op, global.set,
//     or trap may appear between the earliest participating node and the final store/reduce
//     in the pack. Loads appearing after the first pack store are admitted ONLY when
//     proven same-base identical (in-place lane k -> lane k) or same-base disjoint.
//
//go:noinline
func (f *zRareFunc) runSLPVectorize(allowFullSIMD bool) bool {
	tgt := f.target()
	if (!tgt.Caps.SupportsV128 && tgt.Arch != ArchAMD64) || f.OpFlags&FlagMem == 0 || len(f.Nodes) > MaxNodes-64 {
		return false
	}
	// Skip SLP only for loop blocks that already match a dedicated NEON/AVX2
	// loop vectorizer (never bail out of the whole function — other loops in
	// multi-loop functions still benefit from intra-block SLP!).
	slpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(slpMark)
	var skipVecLoop []bool
	if f.HasAnyLoop {
		for _, bid := range f.RPO {
			if !f.Blocks[bid].IsLoopHdr {
				continue
			}
			if f.VecPlanFor(bid) != nil || (f.VecLoopMatcher != nil && f.VecLoopMatcher(f.Func, bid)) {
				if skipVecLoop == nil {
					skipVecLoop = SlabMake[bool](f.TmpSlab, len(f.Blocks))
				}
				skipVecLoop[bid] = true
			}
		}
	}

	// Fast pre-check: bail out before allocating `uses` and scanning every
	// node's args unless at least one non-skipped block has >= 2 eligible
	// 32/64-bit loads or stores.
	hasCandBlk := false
	for _, bid := range f.RPO {
		if skipVecLoop != nil && skipVecLoop[bid] {
			continue
		}
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 {
			continue
		}
		sc, lc := 0, 0
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpStore || nd.Op == OpLoad {
				flags := nd.Sub & MemFlagMask
				if flags == 0 || flags == MemHostBaseFlag || flags == MemConstBaseFlag {
					baseSub := nd.Sub &^ MemFlagMask
					if baseSub == MemF32 || baseSub == MemF64 || baseSub == MemI32 || baseSub == MemI64 {
						if nd.Op == OpStore {
							sc++
						} else {
							lc++
						}
						if sc >= 2 || lc >= 2 {
							hasCandBlk = true
							break
						}
					}
				}
			}
		}
		if hasCandBlk {
			break
		}
	}
	if !hasCandBlk {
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
		if skipVecLoop != nil && skipVecLoop[bid] {
			continue
		}
		b := &f.Blocks[bid]
		if b.TermCond != NoVal && int(b.TermCond) < nNodes {
			uses[b.TermCond]++
		}
	}

	posInBlk := SlabMake[int32](f.TmpSlab, nNodes)
	for i := range posInBlk {
		posInBlk[i] = -1
	}

	type aliasLoopCand struct {
		bid    uint16
		pairs  [4]slpAliasPair
		nPairs int
	}
	var aliasCands []aliasLoopCand
	var candDeadLoads []uint16

	anyChanged := false
	for _, bid := range f.RPO {
		if skipVecLoop != nil && skipVecLoop[bid] {
			continue
		}
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 || len(f.Nodes) > MaxNodes-48 {
			continue
		}
		storeCount := 0
		loadCount := 0
		for idx, nid := range b.Nodes {
			if int(nid) < len(posInBlk) {
				posInBlk[nid] = int32(idx)
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpStore || nd.Op == OpLoad {
				flags := nd.Sub & MemFlagMask
				if flags == 0 || flags == MemHostBaseFlag || flags == MemConstBaseFlag {
					baseSub := nd.Sub &^ MemFlagMask
					if baseSub == MemF32 || baseSub == MemF64 || baseSub == MemI32 || baseSub == MemI64 {
						if nd.Op == OpStore {
							storeCount++
						} else {
							loadCount++
						}
					}
				}
			}
		}
		blkChanged := false
		if storeCount >= 2 {
			var blocked []slpAliasPair
			var collectPtr *[]slpAliasPair
			if !f.MemAddr64 && b.IsLoopHdr && b.Term == TermBranch && len(b.Preds) == 2 &&
				((b.Succ0 == bid) != (b.Succ1 == bid)) && len(b.Nodes) <= 96 {
				collectPtr = &blocked
			}
			if f.slpVectorizeBlock(bid, uses, posInBlk, allowFullSIMD, nil, collectPtr, &candDeadLoads) {
				blkChanged = true
			} else if len(blocked) > 0 && len(blocked) <= 4 {
				var c aliasLoopCand
				c.bid = bid
				c.nPairs = len(blocked)
				for i := 0; i < c.nPairs; i++ {
					c.pairs[i] = blocked[i]
				}
				aliasCands = append(aliasCands, c)
			}
		}
		if allowFullSIMD && loadCount >= 2 && len(f.Nodes) < MaxNodes-48 {
			// Refresh posInBlk if store SLP mutated b.Nodes.
			if blkChanged {
				for _, nid := range b.Nodes {
					if int(nid) < len(posInBlk) {
						posInBlk[nid] = -1
					}
				}
				for idx, nid := range b.Nodes {
					if int(nid) < len(posInBlk) {
						posInBlk[nid] = int32(idx)
					}
				}
			}
			if f.slpVectorizeReductions(bid, uses, posInBlk, allowFullSIMD, &candDeadLoads) {
				blkChanged = true
			}
		}
		for _, nid := range b.Nodes {
			if int(nid) < len(posInBlk) {
				posInBlk[nid] = -1
			}
		}
		if blkChanged {
			anyChanged = true
		}
	}
	if len(aliasCands) > 0 {
		versioned := false
		for i := range aliasCands {
			c := &aliasCands[i]
			if f.tryVersionAliasGuardedSLPLoop(c.bid, c.pairs[:c.nPairs], allowFullSIMD, &candDeadLoads) {
				versioned = true
				anyChanged = true
			}
		}
		if versioned {
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
		}
	}
	if len(candDeadLoads) > 0 {
		// First DCE kills dead scalar arithmetic trees that consumed these loads.
		f.runDCE()
		// Check which replaced scalar loads now have zero live consumers.
		nCur := len(f.Nodes)
		hasLiveUse := SlabMake[bool](f.TmpSlab, nCur)
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal && int(b.TermCond) < nCur {
				hasLiveUse[b.TermCond] = true
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op == OpPhi {
					continue
				}
				f.RemapNodeArgs(nd, func(arg uint16) uint16 {
					if arg != NoVal && int(arg) < nCur {
						hasLiveUse[arg] = true
					}
					return arg
				})
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				v := f.PhiInputs[p.InStart+uint32(k)].Val
				if v != NoVal && int(v) < nCur {
					hasLiveUse[v] = true
				}
			}
		}
		killedAnyLoad := false
		for _, ld := range candDeadLoads {
			if int(ld) < nCur && !f.Nodes[ld].Dead && f.Nodes[ld].Op == OpLoad && !hasLiveUse[ld] {
				f.Nodes[ld].Dead = true
				killedAnyLoad = true
			}
		}
		if killedAnyLoad {
			// Second DCE strips the dead loads from block lists and kills any
			// now-dead scalar address arithmetic that only fed those loads.
			f.runDCE()
		}
	}
	return anyChanged
}

type slpAliasPair struct {
	dstBase      uint16
	dstOff       uint32
	srcBase      uint16
	srcOff       uint32
	width        uint32
	allowInPlace bool
}

type slpLaneKind uint8

const (
	slpNone slpLaneKind = iota
	slpF32x4
	slpF32x2
	slpF64x2
	slpI32x4
	slpI32x2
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
	case slpF32x4, slpF32x2:
		return 19 // f32x4.splat
	case slpF64x2:
		return 20 // f64x2.splat
	case slpI32x4, slpI32x2:
		return 17 // i32x4.splat
	case slpI64x2:
		return 18 // i64x2.splat
	}
	return 0
}

func slpBinarySubOp(arch Arch, allowFullSIMD bool, k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpF32x4, slpF32x2:
		switch op {
		case OpF32Add:
			return 228, true
		case OpF32Sub:
			return 229, true
		case OpF32Mul:
			return 230, true
		case OpF32Div:
			return 231, true
		case OpF32Min:
			return 232, true
		case OpF32Max:
			return 233, true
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
		case OpF64Min:
			return 244, true
		case OpF64Max:
			return 245, true
		}
	case slpI32x4, slpI32x2:
		switch op {
		case OpI32Add:
			return 174, true
		case OpI32Sub:
			return 177, true
		case OpI32Mul:
			if arch == ArchAMD64 && !allowFullSIMD {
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
		case OpI64Mul:
			return 213, true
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

func slpConvertSubOp(dstKind slpLaneKind, op Op) (slpLaneKind, uint32, bool) {
	// cSub == 0 with ok == true denotes a zero-cost bitcast (reinterpret) on the same v128 value.
	switch dstKind {
	case slpF32x4:
		switch op {
		case OpF32ConvertI32S:
			return slpI32x4, 250, true
		case OpF32ConvertI32U:
			return slpI32x4, 251, true
		case OpF32ReinterpretI32:
			return slpI32x4, 0, true
		}
	case slpF32x2:
		switch op {
		case OpF32ConvertI32S:
			return slpI32x2, 250, true
		case OpF32ConvertI32U:
			return slpI32x2, 251, true
		case OpF32DemoteF64:
			return slpF64x2, 94, true
		case OpF32ReinterpretI32:
			return slpI32x2, 0, true
		}
	case slpF64x2:
		switch op {
		case OpF64PromoteF32:
			return slpF32x2, 95, true
		case OpF64ConvertI32S:
			return slpI32x2, 254, true
		case OpF64ConvertI32U:
			return slpI32x2, 255, true
		case OpF64ReinterpretI64:
			return slpI64x2, 0, true
		}
	case slpI32x4:
		switch op {
		case OpI32TruncSatF32S:
			return slpF32x4, 248, true
		case OpI32TruncSatF32U:
			return slpF32x4, 249, true
		case OpI32ReinterpretF32:
			return slpF32x4, 0, true
		}
	case slpI64x2:
		switch op {
		case OpI64ExtendI32S:
			return slpI32x2, 199, true // i64x2.extend_low_i32x4_s
		case OpI64ExtendI32U:
			return slpI32x2, 201, true // i64x2.extend_low_i32x4_u
		case OpI64ReinterpretF64:
			return slpF64x2, 0, true
		}
	case slpI32x2:
		switch op {
		case OpI32TruncSatF32S:
			return slpF32x2, 248, true
		case OpI32TruncSatF32U:
			return slpF32x2, 249, true
		case OpI32TruncSatF64S:
			return slpF64x2, 252, true // i32x4.trunc_sat_f64x2_s_zero
		case OpI32TruncSatF64U:
			return slpF64x2, 253, true // i32x4.trunc_sat_f64x2_u_zero
		case OpI32ReinterpretF32:
			return slpF32x2, 0, true
		}
	}
	return slpNone, 0, false
}

func slpKindProps(k slpLaneKind) (elemSz uint32, memSub uint8, vecLoadSub uint8) {
	switch k {
	case slpF32x4:
		return 4, MemF32, MemV128
	case slpF32x2:
		return 4, MemF32, MemV128Load64Zero
	case slpF64x2:
		return 8, MemF64, MemV128
	case slpI32x4:
		return 4, MemI32, MemV128
	case slpI32x2:
		return 4, MemI32, MemV128Load64Zero
	case slpI64x2:
		return 8, MemI64, MemV128
	}
	return 0, 0, 0
}

func slpUnarySubOp(k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpF32x4, slpF32x2:
		switch op {
		case OpF32Ceil:
			return 103, true
		case OpF32Floor:
			return 104, true
		case OpF32Trunc:
			return 105, true
		case OpF32Nearest:
			return 106, true
		case OpF32Abs:
			return 224, true
		case OpF32Neg:
			return 225, true
		case OpF32Sqrt:
			return 227, true
		}
	case slpF64x2:
		switch op {
		case OpF64Ceil:
			return 116, true
		case OpF64Floor:
			return 117, true
		case OpF64Trunc:
			return 122, true
		case OpF64Nearest:
			return 148, true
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

func slpShiftSubOp(k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpI32x4, slpI32x2:
		switch op {
		case OpI32Shl:
			return 171, true
		case OpI32ShrS:
			return 172, true
		case OpI32ShrU:
			return 173, true
		}
	case slpI64x2:
		switch op {
		case OpI64Shl:
			return 203, true
		case OpI64ShrS:
			return 204, true
		case OpI64ShrU:
			return 205, true
		}
	}
	return 0, false
}

func slpCmpSubOp(k slpLaneKind, op Op) (uint32, bool) {
	switch k {
	case slpI32x4, slpI32x2:
		switch op {
		case OpI32Eq:
			return 55, true
		case OpI32Ne:
			return 56, true
		case OpI32LtS:
			return 57, true
		case OpI32LtU:
			return 58, true
		case OpI32GtS:
			return 59, true
		case OpI32GtU:
			return 60, true
		case OpI32LeS:
			return 61, true
		case OpI32LeU:
			return 62, true
		case OpI32GeS:
			return 63, true
		case OpI32GeU:
			return 64, true
		}
	case slpI64x2:
		switch op {
		case OpI64Eq:
			return 214, true
		case OpI64Ne:
			return 215, true
		case OpI64LtS:
			return 216, true
		case OpI64GtS:
			return 217, true
		case OpI64LeS:
			return 218, true
		case OpI64GeS:
			return 219, true
		}
	case slpF32x4, slpF32x2:
		switch op {
		case OpF32Eq:
			return 65, true
		case OpF32Ne:
			return 66, true
		case OpF32Lt:
			return 67, true
		case OpF32Gt:
			return 68, true
		case OpF32Le:
			return 69, true
		case OpF32Ge:
			return 70, true
		}
	case slpF64x2:
		switch op {
		case OpF64Eq:
			return 71, true
		case OpF64Ne:
			return 72, true
		case OpF64Lt:
			return 73, true
		case OpF64Gt:
			return 74, true
		case OpF64Le:
			return 75, true
		case OpF64Ge:
			return 76, true
		}
	}
	return 0, false
}

// slpI32SelectMinMax checks if OpSelect(tVal, fVal, cond) computes i32 min/max
// and returns the Wasm SIMD subop (182=min_s, 183=min_u, 184=max_s, 185=max_u).
func slpI32SelectMinMax(f *Func, selID uint16) (uint32, bool) {
	sn := &f.Nodes[selID]
	if sn.Op != OpSelect || sn.Arg2 == NoVal || int(sn.Arg2) >= len(f.Nodes) {
		return 0, false
	}
	cn := &f.Nodes[sn.Arg2]
	if cn.Dead {
		return 0, false
	}
	same := cn.Arg0 == sn.Arg0 && cn.Arg1 == sn.Arg1
	swap := cn.Arg0 == sn.Arg1 && cn.Arg1 == sn.Arg0
	if !same && !swap {
		return 0, false
	}
	switch cn.Op {
	case OpI32LtS, OpI32LeS:
		if same {
			return 182, true
		}
		return 184, true
	case OpI32GtS, OpI32GeS:
		if same {
			return 184, true
		}
		return 182, true
	case OpI32LtU, OpI32LeU:
		if same {
			return 183, true
		}
		return 185, true
	case OpI32GtU, OpI32GeU:
		if same {
			return 185, true
		}
		return 183, true
	}
	return 0, false
}

// slpFloatSelectPMinMax checks if OpSelect(tVal, fVal, cmp) is bit-exact
// IEEE-754 f32x4/f64x2 pmin or pmax (strict < or > only, preserving exact NaN
// and signed-zero semantics). Returns (subOp, lhs, rhs, ok) where
// pmin(lhs, rhs) = rhs < lhs ? rhs : lhs and pmax(lhs, rhs) = lhs < rhs ? rhs : lhs.
func slpFloatSelectPMinMax(f *Func, kind slpLaneKind, selID uint16) (uint32, uint16, uint16, bool) {
	if kind != slpF32x4 && kind != slpF64x2 {
		return 0, NoVal, NoVal, false
	}
	sn := &f.Nodes[selID]
	if sn.Op != OpSelect || sn.Arg0 == NoVal || sn.Arg1 == NoVal || sn.Arg2 == NoVal || int(sn.Arg2) >= len(f.Nodes) {
		return 0, NoVal, NoVal, false
	}
	cn := &f.Nodes[sn.Arg2]
	if cn.Dead {
		return 0, NoVal, NoVal, false
	}
	var wantLt, wantGt Op
	var subMin, subMax uint32
	if kind == slpF32x4 {
		wantLt, wantGt, subMin, subMax = OpF32Lt, OpF32Gt, 234, 235
	} else {
		wantLt, wantGt, subMin, subMax = OpF64Lt, OpF64Gt, 246, 247
	}
	same := cn.Arg0 == sn.Arg0 && cn.Arg1 == sn.Arg1
	swap := cn.Arg0 == sn.Arg1 && cn.Arg1 == sn.Arg0
	if !same && !swap {
		return 0, NoVal, NoVal, false
	}
	// pmin(fVal, tVal) = tVal < fVal ? tVal : fVal
	// pmax(fVal, tVal) = fVal < tVal ? tVal : fVal
	if (cn.Op == wantLt && same) || (cn.Op == wantGt && swap) {
		return subMin, sn.Arg1, sn.Arg0, true
	}
	if (cn.Op == wantLt && swap) || (cn.Op == wantGt && same) {
		return subMax, sn.Arg1, sn.Arg0, true
	}
	return 0, NoVal, NoVal, false
}

func slpI32SelectAbs(f *Func, selID uint16) (uint16, bool) {
	sn := &f.Nodes[selID]
	if sn.Op != OpSelect || sn.Arg0 == NoVal || sn.Arg1 == NoVal || sn.Arg2 == NoVal || int(sn.Arg2) >= len(f.Nodes) {
		return NoVal, false
	}
	cn := &f.Nodes[sn.Arg2]
	if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal {
		return NoVal, false
	}
	isNegOf := func(negID, x uint16) bool {
		if negID == NoVal || int(negID) >= len(f.Nodes) {
			return false
		}
		nn := &f.Nodes[negID]
		return !nn.Dead && nn.Op == OpI32Sub && nn.Arg1 == x &&
			nn.Arg0 != NoVal && f.Nodes[nn.Arg0].Op == OpConstI32 && uint32(f.Nodes[nn.Arg0].Imm64) == 0
	}
	var x uint16
	var negOnTrue bool
	if isNegOf(sn.Arg0, sn.Arg1) {
		x, negOnTrue = sn.Arg1, true
	} else if isNegOf(sn.Arg1, sn.Arg0) {
		x, negOnTrue = sn.Arg0, false
	} else {
		return NoVal, false
	}
	var cmpOp Op
	if cn.Arg0 == x && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 0 {
		cmpOp = cn.Op
	} else if cn.Arg1 == x && f.Nodes[cn.Arg0].Op == OpConstI32 && uint32(f.Nodes[cn.Arg0].Imm64) == 0 {
		cmpOp = SwapIntCmpOp(cn.Op)
	} else {
		return NoVal, false
	}
	if negOnTrue {
		if cmpOp == OpI32LtS || cmpOp == OpI32LeS {
			return x, true
		}
	} else {
		if cmpOp == OpI32GtS || cmpOp == OpI32GeS {
			return x, true
		}
	}
	return NoVal, false
}

// slpI32BranchlessAbs matches Clang/LLVM branchless i32 abs idioms:
//
//	(x ^ (x >>s 31)) - (x >>s 31)
//	(x + (x >>s 31)) ^ (x >>s 31)
//
// Returns (x, extraUsesOfX, ok) where extraUsesOfX is the number of internal
// uses of x inside the matched tree that can be discounted when the internal
// shift/xor/add nodes have no external uses.
func slpI32BranchlessAbs(f *Func, id uint16, uses []uint16) (uint16, uint16, bool) {
	nd := &f.Nodes[id]
	if nd.Arg0 == NoVal || nd.Arg1 == NoVal {
		return NoVal, 0, false
	}
	isShr31 := func(mid uint16) (uint16, bool) {
		if mid == NoVal || int(mid) >= len(f.Nodes) {
			return NoVal, false
		}
		mn := &f.Nodes[mid]
		if mn.Dead || mn.Op != OpI32ShrS || mn.Arg0 == NoVal || mn.Arg1 == NoVal {
			return NoVal, false
		}
		cn := &f.Nodes[mn.Arg1]
		if cn.Op != OpConstI32 || (uint32(cn.Imm64)&31) != 31 {
			return NoVal, false
		}
		return mn.Arg0, true
	}
	checkPair := func(innerID, m2 uint16, wantInner Op) (uint16, uint16, bool) {
		x, ok := isShr31(m2)
		if !ok || innerID == NoVal || int(innerID) >= len(f.Nodes) {
			return NoVal, 0, false
		}
		in := &f.Nodes[innerID]
		if in.Dead || in.Op != wantInner || in.Arg0 == NoVal || in.Arg1 == NoVal {
			return NoVal, 0, false
		}
		var m1 uint16
		if in.Arg0 == x {
			m1 = in.Arg1
		} else if in.Arg1 == x {
			m1 = in.Arg0
		} else {
			return NoVal, 0, false
		}
		x1, ok1 := isShr31(m1)
		if !ok1 || x1 != x {
			return NoVal, 0, false
		}
		var dec uint16
		if int(innerID) < len(uses) && uses[innerID] == 1 && int(x) < len(uses) {
			if m1 == m2 && int(m1) < len(uses) && uses[m1] == 2 && uses[x] >= 2 {
				dec = 1
			} else if m1 != m2 && int(m1) < len(uses) && int(m2) < len(uses) && uses[m1] == 1 && uses[m2] == 1 && uses[x] >= 3 {
				dec = 2
			}
		}
		return x, dec, true
	}
	switch nd.Op {
	case OpI32Sub:
		return checkPair(nd.Arg0, nd.Arg1, OpI32Xor)
	case OpI32Xor:
		if x, dec, ok := checkPair(nd.Arg0, nd.Arg1, OpI32Add); ok {
			return x, dec, true
		}
		return checkPair(nd.Arg1, nd.Arg0, OpI32Add)
	}
	return NoVal, 0, false
}

func slpWideningLoadMatch(curKind slpLaneKind, ldSub uint8, allowFullSIMD bool) (elemSz uint32, loadSub uint8, ext1, ext2 uint32, ok bool) {
	if !allowFullSIMD {
		return 0, 0, 0, 0, false
	}
	switch curKind {
	case slpI32x4:
		switch ldSub {
		case MemI16S:
			return 2, MemV128Load16x4S, 0, 0, true
		case MemI16U:
			return 2, MemV128Load16x4U, 0, 0, true
		case MemI8S:
			return 1, MemV128Load32Zero, 135, 167, true // i16x8.extend_low_i8x16_s -> i32x4.extend_low_i16x8_s
		case MemI8U:
			return 1, MemV128Load32Zero, 137, 169, true // i16x8.extend_low_i8x16_u -> i32x4.extend_low_i16x8_u
		}
	case slpI64x2:
		switch ldSub {
		case MemI32S:
			return 4, MemV128Load32x2S, 0, 0, true
		case MemI32U:
			return 4, MemV128Load32x2U, 0, 0, true
		}
	}
	return 0, 0, 0, 0, false
}

func slpOpMayBarrier(op Op) bool {
	switch op {
	case OpStore, OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow, OpGlobalSet, OpUnreachable:
		return true
	}
	return !op.IsPure() && op != OpLoad
}

// slpAddr describes a canonical memory address for SLP adjacency matching.
type slpAddr struct {
	flags    uint8  // 0 (plain/const), MemHostBaseFlag, MemConstBaseFlag
	isConst  bool   // true when plain address has OpConstI32 Arg0
	base     uint16 // canonical SSA base (or NoVal if isConst)
	off      uint64 // effective byte offset (for adjacency & disjointness checks)
	emitArg0 uint16 // Arg0 to emit on lane 0
	emitArg2 uint16 // Arg2 to emit on lane 0 (for MemConstBaseFlag)
	emitImm  uint32 // Imm32 to emit on lane 0
}

func (f *zRareFunc) slpDecomposeAddr(nd *Node) (slpAddr, bool) {
	flags := nd.Sub & MemFlagMask
	if f.MemAddr64 && flags != MemHostBaseFlag {
		return slpAddr{}, false
	}
	switch flags {
	case MemHostBaseFlag:
		if nd.Arg0 == NoVal {
			return slpAddr{}, false
		}
		return slpAddr{
			flags:    MemHostBaseFlag,
			base:     nd.Arg0,
			off:      uint64(nd.Imm32),
			emitArg0: nd.Arg0,
			emitArg2: NoVal,
			emitImm:  nd.Imm32,
		}, true
	case MemConstBaseFlag:
		if nd.Arg0 == NoVal || nd.Arg2 == NoVal || int(nd.Arg2) >= len(f.Nodes) {
			return slpAddr{}, false
		}
		cb := &f.Nodes[nd.Arg2]
		if cb.Op != OpHostConstBase {
			return slpAddr{}, false
		}
		if f.target().Arch == ArchARM64 && nd.Imm32 != 0 {
			return slpAddr{}, false
		}
		effOff := uint64(cb.Imm32) + uint64(nd.Imm32)
		if effOff > math.MaxUint32 {
			return slpAddr{}, false
		}
		return slpAddr{
			flags:    MemConstBaseFlag,
			base:     nd.Arg0,
			off:      effOff,
			emitArg0: nd.Arg0,
			emitArg2: nd.Arg2,
			emitImm:  nd.Imm32,
		}, true
	case 0:
		if nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) {
			return slpAddr{}, false
		}
		aNd := &f.Nodes[nd.Arg0]
		if aNd.Op == OpConstI32 {
			effOff := uint64(uint32(aNd.Imm64)) + uint64(nd.Imm32)
			if effOff > math.MaxUint32 {
				return slpAddr{}, false
			}
			return slpAddr{
				flags:    0,
				isConst:  true,
				base:     NoVal,
				off:      effOff,
				emitArg0: nd.Arg0,
				emitArg2: NoVal,
				emitImm:  nd.Imm32,
			}, true
		}
		// Peel proven-non-wrapping OpI32Add(b, c) so base+4, base+8, base+12
		// unify onto base with consecutive offsets.
		if aNd.Op == OpI32Add && aNd.Arg0 != NoVal && aNd.Arg1 != NoVal {
			var bV uint16
			var cVal uint32
			okAdd := false
			if f.Nodes[aNd.Arg1].Op == OpConstI32 && !f.Nodes[aNd.Arg0].Op.IsConst() {
				bV, cVal, okAdd = aNd.Arg0, uint32(f.Nodes[aNd.Arg1].Imm64), true
			} else if f.Nodes[aNd.Arg0].Op == OpConstI32 && !f.Nodes[aNd.Arg1].Op.IsConst() {
				bV, cVal, okAdd = aNd.Arg1, uint32(f.Nodes[aNd.Arg0].Imm64), true
			}
			if okAdd && cVal > 0 && cVal < 0x80000000 {
				noWrap := f.irKnownLZ32(bV) >= 1
				if !noWrap {
					if tz := f.irKnownTZ32(bV, 0); tz >= 32 || (tz >= 1 && cVal < (uint32(1)<<uint(tz))) {
						noWrap = true
					}
				}
				if noWrap {
					effOff := uint64(nd.Imm32) + uint64(cVal)
					if effOff <= math.MaxUint32 {
						return slpAddr{
							flags:    0,
							base:     bV,
							off:      effOff,
							emitArg0: nd.Arg0,
							emitArg2: NoVal,
							emitImm:  nd.Imm32,
						}, true
					}
				}
			}
		}
		return slpAddr{
			flags:    0,
			base:     nd.Arg0,
			off:      uint64(nd.Imm32),
			emitArg0: nd.Arg0,
			emitArg2: NoVal,
			emitImm:  nd.Imm32,
		}, true
	default:
		return slpAddr{}, false
	}
}

func (a slpAddr) sameBase(b slpAddr) bool {
	return a.flags == b.flags && a.isConst == b.isConst && a.base == b.base
}

type slpOpSpec struct {
	kind       uint8 // 0=load, 1=const, 2=splat, 3=unary, 4=binary, 5=shift, 6=ternary
	memSub     uint8 // MemV128 (default if 0) or MemV128Load64Zero
	memFlags   uint8
	nDeadLoads uint8
	base       uint16
	arg2       uint16
	off        uint32
	subOp      uint32
	cLo, cHi   uint64
	arg0       int
	arg1       int
	arg2Spec   int
	scalar     uint16
	deadLoads  [4]uint16
}

func (f *zRareFunc) slpEmitSpecs(bid uint16, specs []slpOpSpec, uses []uint16, blockConstCache *map[[2]uint64]uint16, blockConsts *[]uint16, candDeadLoads *[]uint16) ([]uint16, [16]uint16) {
	var specID [16]uint16
	emitted := make([]uint16, 0, len(specs)+6)
	for si, sp := range specs {
		var nd Node
		switch sp.kind {
		case 0: // OpLoad(MemV128 or MemV128Load64Zero)
			ms := sp.memSub
			if ms == 0 {
				ms = MemV128
			}
			nd = Node{
				Op: OpLoad, Typ: MtV128, Block: bid,
				Arg0: sp.base, Arg1: NoVal, Arg2: sp.arg2,
				Sub: ms | sp.memFlags, Imm32: sp.off, HomeSlot: NoSlot,
			}
			// Record replaced scalar loads for post-DCE elimination: the covering
			// v128.load reads the exact same byte range and preserves trap semantics.
			if candDeadLoads != nil {
				for li := uint8(0); li < sp.nDeadLoads; li++ {
					ld := sp.deadLoads[li]
					if int(ld) < len(uses) && uses[ld] == 1 && f.Nodes[ld].Op == OpLoad {
						*candDeadLoads = append(*candDeadLoads, ld)
					}
				}
			}
		case 1: // OpConstV128 — deduplicate within the same block (avoids cross-call spills)
			key := [2]uint64{sp.cLo, sp.cHi}
			if blockConstCache != nil {
				if cached, ok := (*blockConstCache)[key]; ok {
					specID[si] = cached
					continue
				}
			}
			cIdx := uint32(len(f.V128Consts))
			f.V128Consts = append(f.V128Consts, key)
			nd = Node{
				Op: OpConstV128, Typ: MtV128, Block: bid,
				Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
				Imm32: cIdx, HomeSlot: NoSlot,
			}
			if blockConstCache != nil && blockConsts != nil {
				nid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
				if *blockConstCache == nil {
					*blockConstCache = make(map[[2]uint64]uint16, 4)
				}
				(*blockConstCache)[key] = nid
				*blockConsts = append(*blockConsts, nid)
				specID[si] = nid
				continue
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
		case 5: // OpV128Binary(shift) with scalar i32 shift count
			shVal := sp.scalar
			if shVal == NoVal {
				shVal = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Block: bid,
					Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
					Imm64: uint64(sp.off), HomeSlot: NoSlot, Remat: true,
				})
				emitted = append(emitted, shVal)
			}
			nd = Node{
				Op: OpV128Binary, Typ: MtV128, Block: bid,
				Arg0: specID[sp.arg0], Arg1: shVal, Arg2: NoVal,
				Imm32: sp.subOp, HomeSlot: NoSlot,
			}
		case 6: // OpV128Ternary (e.g. v128.bitselect)
			nd = Node{
				Op: OpV128Ternary, Typ: MtV128, Block: bid,
				Arg0: specID[sp.arg0], Arg1: specID[sp.arg1], Arg2: specID[sp.arg2Spec],
				Imm32: sp.subOp, HomeSlot: NoSlot,
			}
		}
		nid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, nd)
		specID[si] = nid
		emitted = append(emitted, nid)
	}
	return emitted, specID
}

func (f *zRareFunc) slpVectorizeBlock(bid uint16, uses []uint16, posInBlk []int32, allowFullSIMD bool, noAlias []slpAliasPair, collectBlocked *[]slpAliasPair, candDeadLoads *[]uint16) bool {
	b := &f.Blocks[bid]
	nOrig := len(b.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	usedStore := SlabMake[bool](f.TmpSlab, nOrig)
	var blockConstCache map[[2]uint64]uint16
	var blockConsts []uint16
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
		if st0.Dead || st0.Op != OpStore {
			continue
		}
		st0Addr, okAddr0 := f.slpDecomposeAddr(st0)
		if !okAddr0 {
			continue
		}
		stBaseSub := st0.Sub &^ MemFlagMask
		kind, w, elemSz := slpKindForStoreSub(stBaseSub)
		if kind == slpNone {
			continue
		}

		tryPack := func(kind slpLaneKind, w int, elemSz uint32) bool {
			packBytes := uint64(w) * uint64(elemSz)
			storeMemSub := MemV128
			if packBytes == 8 {
				storeMemSub = MemV128Store64
			}

			// Collect up to w stores sharing canonical base and element type within a
			// local window, skipping over provably disjoint same-base/static stores.
			var candPos [4]int32
			var candID [4]uint16
			var candAddr [4]slpAddr
			nCand := 1
			candPos[0] = int32(idx)
			candID[0] = st0ID
			candAddr[0] = st0Addr

			isDisjointFromPack := func(nd *Node, packStart, packEnd uint64) bool {
				ca, ok := f.slpDecomposeAddr(nd)
				if !ok || !ca.sameBase(st0Addr) {
					return false
				}
				ndSz := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
				if ndSz == 0 || ca.off+ndSz > math.MaxUint32 {
					return false
				}
				return ca.off+ndSz <= packStart || packEnd <= ca.off
			}

			const maxWindow = 96
			for j := idx + 1; j < nOrig && j <= idx+maxWindow && nCand < w; j++ {
				nid := b.Nodes[j]
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpStore {
					if ca, ok := f.slpDecomposeAddr(nd); ok && ca.sameBase(st0Addr) {
						if !usedStore[j] && (nd.Sub&^MemFlagMask) == stBaseSub {
							// Accept if within packBytes distance of st0Addr.off so
							// interleaved same-base packs (e.g. off 0,16,4,20,8,24,12,28)
							// don't pollute each other's candidate list.
							var dist uint64
							if ca.off >= st0Addr.off {
								dist = ca.off - st0Addr.off
							} else {
								dist = st0Addr.off - ca.off
							}
							if dist < packBytes {
								candPos[nCand] = int32(j)
								candID[nCand] = nid
								candAddr[nCand] = ca
								nCand++
								continue
							}
						}
						// Same-base store outside this pack's byte window: skip if disjoint.
						ndSz := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
						if ndSz > 0 && ca.off+ndSz <= math.MaxUint32 &&
							(ca.off+ndSz <= st0Addr.off || st0Addr.off+packBytes <= ca.off) {
							continue
						}
					}
					break
				}
				if slpOpMayBarrier(nd.Op) {
					break
				}
			}
			if nCand != w {
				return false
			}

			// Sort lanes by effective byte offset and verify exact contiguous range
			// [minOff, minOff + packBytes) with no 32-bit offset overflow.
			for i := 1; i < w; i++ {
				cp, ci, ca := candPos[i], candID[i], candAddr[i]
				k := i - 1
				for k >= 0 && candAddr[k].off > ca.off {
					candPos[k+1], candID[k+1], candAddr[k+1] = candPos[k], candID[k], candAddr[k]
					k--
				}
				candPos[k+1], candID[k+1], candAddr[k+1] = cp, ci, ca
			}
			dst0 := candAddr[0]
			if dst0.off+packBytes > math.MaxUint32 {
				return false
			}
			for i := 1; i < w; i++ {
				if candAddr[i].off != dst0.off+uint64(i)*uint64(elemSz) {
					return false
				}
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
			// Ensure lane 0's emitArg0/emitArg2 dominate lastStPos (OpPhi in bid always dominates).
			if dst0.emitArg0 != NoVal && f.Nodes[dst0.emitArg0].Block == bid && f.Nodes[dst0.emitArg0].Op != OpPhi {
				if int(dst0.emitArg0) >= len(posInBlk) || posInBlk[dst0.emitArg0] < 0 || posInBlk[dst0.emitArg0] > lastStPos {
					return false
				}
			}
			if dst0.emitArg2 != NoVal && f.Nodes[dst0.emitArg2].Block == bid && f.Nodes[dst0.emitArg2].Op != OpPhi {
				if int(dst0.emitArg2) >= len(posInBlk) || posInBlk[dst0.emitArg2] < 0 || posInBlk[dst0.emitArg2] > lastStPos {
					return false
				}
			}

			var valLanes [4]uint16
			for i := 0; i < w; i++ {
				valLanes[i] = f.Nodes[candID[i]].Arg1
			}

			var specs [16]slpOpSpec
			nSpecs := 0
			earliestPos := firstStPos
			hasArith := false
			hasLoad := false
			isConstOrSplat := false

			isPackStore := func(p int32) bool {
				for i := 0; i < w; i++ {
					if candPos[i] == p {
						return true
					}
				}
				return false
			}
			noBarriersFrom := func(startPos int32) bool {
				packStart := dst0.off
				packEnd := dst0.off + packBytes
				for p := startPos; p < lastStPos; p++ {
					if isPackStore(p) {
						continue
					}
					nd := &f.Nodes[b.Nodes[p]]
					if nd.Dead {
						continue
					}
					if nd.Op == OpStore {
						// Safe to skip a same-base/static store disjoint from our pack
						// only if no pack load occurs after it (conservative: require no
						// pack load at all, or check earliestPos > p).
						if !hasLoad && isDisjointFromPack(nd, packStart, packEnd) {
							continue
						}
						return false
					}
					if slpOpMayBarrier(nd.Op) {
						return false
					}
				}
				return true
			}

			var matchTree func(lanes [4]uint16, curKind slpLaneKind, depth int) (int, bool)
			matchTree = func(lanes [4]uint16, curKind slpLaneKind, depth int) (int, bool) {
				if depth > 4 || nSpecs >= len(specs) {
					return -1, false
				}
				curElemSz, curBaseSub, curLoadSub := slpKindProps(curKind)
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
					if n0.Op == OpConstF32 || n0.Op == OpConstI32 || n0.Op == OpConstF64 || n0.Op == OpConstI64 {
						var lo, hi uint64
						if curElemSz == 4 {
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
						if depth == 0 && packBytes == 16 {
							isConstOrSplat = true
						}
						return idx, true
					}
					if n0.Block == bid && n0.Op != OpPhi && (int(lanes[0]) >= len(posInBlk) || posInBlk[lanes[0]] < 0 || posInBlk[lanes[0]] > lastStPos) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 2, subOp: slpSplatSubOp(curKind), scalar: lanes[0]}
					nSpecs++
					if depth == 0 && w == 4 {
						isConstOrSplat = true
					}
					return idx, true
				}

				// 2. Pack of distinct scalar constants -> OpConstV128.
				allConst := true
				wantConstOp := OpConstF32
				switch curKind {
				case slpF64x2:
					wantConstOp = OpConstF64
				case slpI32x4, slpI32x2:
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
					} else if curElemSz == 4 {
						lo = uint64(uint32(f.Nodes[lanes[0]].Imm64)) | (uint64(uint32(f.Nodes[lanes[1]].Imm64)) << 32)
						hi = lo
					} else {
						lo = f.Nodes[lanes[0]].Imm64
						hi = f.Nodes[lanes[1]].Imm64
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 1, cLo: lo, cHi: hi}
					nSpecs++
					if depth == 0 && w == 4 {
						isConstOrSplat = true
					}
					return idx, true
				}

				// 3. Adjacent constant-offset OpLoad pack in the same block.
				op0 := f.Nodes[lanes[0]].Op
				for i := 1; i < w; i++ {
					if f.Nodes[lanes[i]].Op != op0 {
						return -1, false
					}
				}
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
					ldBaseSub := ld0.Sub &^ MemFlagMask
					ldElemSz := curElemSz
					ldLoadSub := curLoadSub
					var ldExt1, ldExt2 uint32
					if ldBaseSub != curBaseSub {
						var okW bool
						ldElemSz, ldLoadSub, ldExt1, ldExt2, okW = slpWideningLoadMatch(curKind, ldBaseSub, allowFullSIMD)
						if !okW {
							return -1, false
						}
					}
					needSpecs := 1
					if ldExt1 != 0 {
						needSpecs++
					}
					if ldExt2 != 0 {
						needSpecs++
					}
					if nSpecs+needSpecs > len(specs) {
						return -1, false
					}
					ldPackBytes := uint64(w) * uint64(ldElemSz)
					ld0Addr, okLd0 := f.slpDecomposeAddr(ld0)
					if !okLd0 || ld0Addr.off+ldPackBytes > math.MaxUint32 {
						return -1, false
					}
					if ld0Addr.emitArg0 != NoVal && f.Nodes[ld0Addr.emitArg0].Block == bid && f.Nodes[ld0Addr.emitArg0].Op != OpPhi {
						if int(ld0Addr.emitArg0) >= len(posInBlk) || posInBlk[ld0Addr.emitArg0] < 0 || posInBlk[ld0Addr.emitArg0] > lastStPos {
							return -1, false
						}
					}
					if ld0Addr.emitArg2 != NoVal && f.Nodes[ld0Addr.emitArg2].Block == bid && f.Nodes[ld0Addr.emitArg2].Op != OpPhi {
						if int(ld0Addr.emitArg2) >= len(posInBlk) || posInBlk[ld0Addr.emitArg2] < 0 || posInBlk[ld0Addr.emitArg2] > lastStPos {
							return -1, false
						}
					}
					minLdPos := posInBlk[lanes[0]]
					maxLdPos := minLdPos
					for i := 0; i < w; i++ {
						ld := &f.Nodes[lanes[i]]
						if (ld.Sub &^ MemFlagMask) != ldBaseSub {
							return -1, false
						}
						la, okLa := f.slpDecomposeAddr(ld)
						if !okLa || !la.sameBase(ld0Addr) || la.off != ld0Addr.off+uint64(i)*uint64(ldElemSz) {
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
					//   either exact in-place [ldOff, ldOff+packBytes) == [dstOff, dstOff+packBytes)
					//   or proven same-base disjoint ranges.
					if maxLdPos > firstStPos {
						if !ld0Addr.sameBase(dst0) {
							provenDisjoint := false
							reqW := uint32(packBytes)
							if uint32(ldPackBytes) > reqW {
								reqW = uint32(ldPackBytes)
							}
							if (dst0.flags == 0 || dst0.flags == MemHostBaseFlag) &&
								(ld0Addr.flags == 0 || ld0Addr.flags == MemHostBaseFlag) &&
								!dst0.isConst && !ld0Addr.isConst &&
								dst0.base != NoVal && ld0Addr.base != NoVal &&
								dst0.off <= math.MaxUint32 && ld0Addr.off <= math.MaxUint32 {
								for _, np := range noAlias {
									if np.dstBase == dst0.base && np.dstOff == uint32(dst0.off) &&
										np.srcBase == ld0Addr.base && np.srcOff == uint32(ld0Addr.off) &&
										np.width >= reqW {
										provenDisjoint = true
										break
									}
								}
								if !provenDisjoint && collectBlocked != nil && len(*collectBlocked) < 4 {
									inPlaceOK := ldPackBytes == packBytes
									if inPlaceOK {
										for i := 0; i < w; i++ {
											if posInBlk[lanes[i]] >= candPos[i] {
												inPlaceOK = false
												break
											}
										}
									}
									cand := slpAliasPair{
										dstBase:      dst0.base,
										dstOff:       uint32(dst0.off),
										srcBase:      ld0Addr.base,
										srcOff:       uint32(ld0Addr.off),
										width:        reqW,
										allowInPlace: inPlaceOK,
									}
									dup := false
									for _, prev := range *collectBlocked {
										if prev.dstBase == cand.dstBase && prev.dstOff == cand.dstOff &&
											prev.srcBase == cand.srcBase && prev.srcOff == cand.srcOff &&
											prev.width == cand.width {
											dup = true
											break
										}
									}
									if !dup {
										*collectBlocked = append(*collectBlocked, cand)
									}
								}
							}
							if !provenDisjoint {
								return -1, false
							}
						} else {
							disjoint := ld0Addr.off+ldPackBytes <= dst0.off || dst0.off+packBytes <= ld0Addr.off
							inPlace := ldPackBytes == packBytes && ld0Addr.off == dst0.off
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
					}
					if minLdPos < earliestPos {
						earliestPos = minLdPos
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{
						kind:       0,
						memSub:     ldLoadSub,
						memFlags:   ld0Addr.flags,
						nDeadLoads: uint8(w),
						base:       ld0Addr.emitArg0,
						arg2:       ld0Addr.emitArg2,
						off:        ld0Addr.emitImm,
						deadLoads:  lanes,
					}
					nSpecs++
					if ldExt1 != 0 {
						e1 := nSpecs
						specs[e1] = slpOpSpec{kind: 3, subOp: ldExt1, arg0: idx}
						nSpecs++
						idx = e1
					}
					if ldExt2 != 0 {
						e2 := nSpecs
						specs[e2] = slpOpSpec{kind: 3, subOp: ldExt2, arg0: idx}
						nSpecs++
						idx = e2
					}
					hasLoad = true
					return idx, true
				}

				// 4. Vectorizable unary op (same-kind or cross-kind conversion).
				if uSub, ok := slpUnarySubOp(curKind, op0); ok {
					var a0 [4]uint16
					for i := 0; i < w; i++ {
						a0[i] = f.Nodes[lanes[i]].Arg0
					}
					r0, ok0 := matchTree(a0, curKind, depth+1)
					if !ok0 || nSpecs >= len(specs) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 3, subOp: uSub, arg0: r0}
					nSpecs++
					hasArith = true
					return idx, true
				}
				if allowFullSIMD {
					if srcKind, cSub, okC := slpConvertSubOp(curKind, op0); okC {
						var a0 [4]uint16
						for i := 0; i < w; i++ {
							a0[i] = f.Nodes[lanes[i]].Arg0
						}
						r0, ok0 := matchTree(a0, srcKind, depth+1)
						if !ok0 {
							return -1, false
						}
						if cSub == 0 {
							return r0, true
						}
						if nSpecs >= len(specs) {
							return -1, false
						}
						idx := nSpecs
						specs[idx] = slpOpSpec{kind: 3, subOp: cSub, arg0: r0}
						nSpecs++
						hasArith = true
						return idx, true
					}
				}

				// 4b. Branchless i32x4.abs: (x^(x>>31))-(x>>31) or (x+(x>>31))^(x>>31).
				if allowFullSIMD && (curKind == slpI32x4 || curKind == slpI32x2) && (op0 == OpI32Sub || op0 == OpI32Xor) {
					if x0, dec0, okAbs := slpI32BranchlessAbs(f.Func, lanes[0], uses); okAbs {
						allAbs := true
						var a0, dec [4]uint16
						a0[0], dec[0] = x0, dec0
						for i := 1; i < w; i++ {
							xi, deci, oki := slpI32BranchlessAbs(f.Func, lanes[i], uses)
							if !oki {
								allAbs = false
								break
							}
							a0[i], dec[i] = xi, deci
						}
						if allAbs {
							for i := 0; i < w; i++ {
								uses[a0[i]] -= dec[i]
							}
							r0, ok0 := matchTree(a0, curKind, depth+1)
							for i := 0; i < w; i++ {
								uses[a0[i]] += dec[i]
							}
							if ok0 && nSpecs < len(specs) {
								idx := nSpecs
								specs[idx] = slpOpSpec{kind: 3, subOp: 160, arg0: r0}
								nSpecs++
								hasArith = true
								return idx, true
							}
						}
					}
				}

				// 5. Vectorizable binary op.
				if bSub, ok := slpBinarySubOp(f.target().Arch, allowFullSIMD, curKind, op0); ok {
					subOK := true
					for i := 0; i < w; i++ {
						if f.Nodes[lanes[i]].Sub != 0 {
							subOK = false
							break
						}
					}
					if !subOK {
						return -1, false
					}
					var a0, a1 [4]uint16
					for i := 0; i < w; i++ {
						a0[i] = f.Nodes[lanes[i]].Arg0
						a1[i] = f.Nodes[lanes[i]].Arg1
					}
					r0, ok0 := matchTree(a0, curKind, depth+1)
					if !ok0 {
						return -1, false
					}
					r1, ok1 := matchTree(a1, curKind, depth+1)
					if !ok1 || nSpecs >= len(specs) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 4, subOp: bSub, arg0: r0, arg1: r1}
					nSpecs++
					hasArith = true
					return idx, true
				}

				// 6. Vectorizable uniform-count integer shift (i32x4 / i64x2).
				if allowFullSIMD {
					if sSub, ok := slpShiftSubOp(curKind, op0); ok {
						var a0 [4]uint16
						for i := 0; i < w; i++ {
							a0[i] = f.Nodes[lanes[i]].Arg0
						}
						sh0 := f.Nodes[lanes[0]].Arg1
						if sh0 != NoVal && int(sh0) < len(f.Nodes) {
							shScalar := NoVal
							var shConst uint32
							shOK := false
							if curKind == slpI32x4 || curKind == slpI32x2 {
								sameNode := true
								for i := 1; i < w; i++ {
									if f.Nodes[lanes[i]].Arg1 != sh0 {
										sameNode = false
										break
									}
								}
								if sameNode {
									if f.Nodes[sh0].Block != bid || (int(sh0) < len(posInBlk) && posInBlk[sh0] >= 0 && posInBlk[sh0] <= lastStPos) {
										shScalar = sh0
										shOK = true
									}
								} else if f.Nodes[sh0].Op == OpConstI32 {
									amt := uint32(f.Nodes[sh0].Imm64) & 31
									sameConst := true
									for i := 1; i < w; i++ {
										shi := f.Nodes[lanes[i]].Arg1
										if shi == NoVal || int(shi) >= len(f.Nodes) || f.Nodes[shi].Op != OpConstI32 || (uint32(f.Nodes[shi].Imm64)&31) != amt {
											sameConst = false
											break
										}
									}
									if sameConst {
										shConst = amt
										shOK = true
									}
								}
							} else if curKind == slpI64x2 && f.Nodes[sh0].Op == OpConstI64 {
								amt := uint32(f.Nodes[sh0].Imm64) & 63
								sameConst := true
								for i := 1; i < w; i++ {
									shi := f.Nodes[lanes[i]].Arg1
									if shi == NoVal || int(shi) >= len(f.Nodes) || f.Nodes[shi].Op != OpConstI64 || (uint32(f.Nodes[shi].Imm64)&63) != amt {
										sameConst = false
										break
									}
								}
								if sameConst {
									shConst = amt
									shOK = true
								}
							}
							if shOK {
								r0, ok0 := matchTree(a0, curKind, depth+1)
								if ok0 && nSpecs < len(specs) {
									idx := nSpecs
									specs[idx] = slpOpSpec{kind: 5, subOp: sSub, arg0: r0, scalar: shScalar, off: shConst}
									nSpecs++
									hasArith = true
									return idx, true
								}
							}
						}
					}
				}

				// 7. Vectorizable OpSelect: i32x4 abs/min/max, f32x4/f64x2 pmin/pmax, or general cmp + v128.bitselect.
				if allowFullSIMD && op0 == OpSelect {
					if curKind == slpF32x4 || curKind == slpF64x2 {
						if pmSub, l0, r0id, okPM := slpFloatSelectPMinMax(f.Func, curKind, lanes[0]); okPM {
							allPM := true
							var a0, a1, dec0, dec1 [4]uint16
							a0[0], a1[0] = l0, r0id
							for i := 0; i < w; i++ {
								s2, li, ri, ok2 := slpFloatSelectPMinMax(f.Func, curKind, lanes[i])
								if !ok2 || s2 != pmSub {
									allPM = false
									break
								}
								a0[i], a1[i] = li, ri
								sn := &f.Nodes[lanes[i]]
								if int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 {
									if int(li) < len(uses) && uses[li] >= 2 {
										dec0[i] = 1
									}
									if int(ri) < len(uses) && uses[ri] >= 2 {
										dec1[i] = 1
									}
								}
							}
							if allPM {
								for i := 0; i < w; i++ {
									uses[a0[i]] -= dec0[i]
									uses[a1[i]] -= dec1[i]
								}
								r0, ok0 := matchTree(a0, curKind, depth+1)
								r1, ok1 := -1, false
								if ok0 {
									r1, ok1 = matchTree(a1, curKind, depth+1)
								}
								for i := 0; i < w; i++ {
									uses[a0[i]] += dec0[i]
									uses[a1[i]] += dec1[i]
								}
								if ok0 && ok1 && nSpecs < len(specs) {
									idx := nSpecs
									specs[idx] = slpOpSpec{kind: 4, subOp: pmSub, arg0: r0, arg1: r1}
									nSpecs++
									hasArith = true
									return idx, true
								}
							}
						}
					}
					if curKind == slpI32x4 || curKind == slpI32x2 {
						if x0, okAbs := slpI32SelectAbs(f.Func, lanes[0]); okAbs {
							allAbs := true
							var a0 [4]uint16
							var dec [4]uint16
							a0[0] = x0
							for i := 0; i < w; i++ {
								xi, oki := slpI32SelectAbs(f.Func, lanes[i])
								if !oki {
									allAbs = false
									break
								}
								a0[i] = xi
								sn := &f.Nodes[lanes[i]]
								negID := sn.Arg0
								if negID == xi {
									negID = sn.Arg1
								}
								if int(negID) < len(uses) && uses[negID] == 1 && int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 && int(xi) < len(uses) && uses[xi] >= 3 {
									dec[i] = 2
								}
							}
							if allAbs {
								for i := 0; i < w; i++ {
									uses[a0[i]] -= dec[i]
								}
								r0, ok0 := matchTree(a0, curKind, depth+1)
								for i := 0; i < w; i++ {
									uses[a0[i]] += dec[i]
								}
								if ok0 && nSpecs < len(specs) {
									idx := nSpecs
									specs[idx] = slpOpSpec{kind: 3, subOp: 160, arg0: r0}
									nSpecs++
									hasArith = true
									return idx, true
								}
							}
						}
						if mmSub, okMM := slpI32SelectMinMax(f.Func, lanes[0]); okMM {
							allMM := true
							var a0, a1 [4]uint16
							var dec0, dec1 [4]uint16
							for i := 0; i < w; i++ {
								s2, ok2 := slpI32SelectMinMax(f.Func, lanes[i])
								if !ok2 || s2 != mmSub {
									allMM = false
									break
								}
								sn := &f.Nodes[lanes[i]]
								a0[i] = sn.Arg0
								a1[i] = sn.Arg1
								if int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 {
									if int(a0[i]) < len(uses) && uses[a0[i]] >= 2 {
										dec0[i] = 1
									}
									if int(a1[i]) < len(uses) && uses[a1[i]] >= 2 {
										dec1[i] = 1
									}
								}
							}
							if allMM {
								for i := 0; i < w; i++ {
									uses[a0[i]] -= dec0[i]
									uses[a1[i]] -= dec1[i]
								}
								r0, ok0 := matchTree(a0, curKind, depth+1)
								var r1 int
								var ok1 bool
								if ok0 {
									r1, ok1 = matchTree(a1, curKind, depth+1)
								}
								for i := 0; i < w; i++ {
									uses[a0[i]] += dec0[i]
									uses[a1[i]] += dec1[i]
								}
								if ok0 && ok1 && nSpecs < len(specs) {
									idx := nSpecs
									specs[idx] = slpOpSpec{kind: 4, subOp: mmSub, arg0: r0, arg1: r1}
									nSpecs++
									hasArith = true
									return idx, true
								}
							}
						}
					}
					c0 := f.Nodes[lanes[0]].Arg2
					if c0 != NoVal && int(c0) < len(f.Nodes) {
						cmpOp := f.Nodes[c0].Op
						if cmpSub, okCmp := slpCmpSubOp(curKind, cmpOp); okCmp {
							allCmp := true
							tIsC0, tIsC1, fIsC0, fIsC1 := true, true, true, true
							var ca0, ca1, tVals, fVals [4]uint16
							var cmpUse1 [4]bool
							for i := 0; i < w; i++ {
								ci := f.Nodes[lanes[i]].Arg2
								if ci == NoVal || int(ci) >= len(f.Nodes) || f.Nodes[ci].Dead || f.Nodes[ci].Op != cmpOp {
									allCmp = false
									break
								}
								ca0[i] = f.Nodes[ci].Arg0
								ca1[i] = f.Nodes[ci].Arg1
								tVals[i] = f.Nodes[lanes[i]].Arg0
								fVals[i] = f.Nodes[lanes[i]].Arg1
								cmpUse1[i] = int(ci) < len(uses) && uses[ci] == 1
								if tVals[i] != ca0[i] {
									tIsC0 = false
								}
								if tVals[i] != ca1[i] {
									tIsC1 = false
								}
								if fVals[i] != ca0[i] {
									fIsC0 = false
								}
								if fVals[i] != ca1[i] {
									fIsC1 = false
								}
							}
							if allCmp && nSpecs+2 <= len(specs) {
								savedSpecs := nSpecs
								var decC0, decC1 [4]uint16
								for i := 0; i < w; i++ {
									if cmpUse1[i] {
										var d0, d1 uint16
										if tIsC0 {
											d0++
										}
										if fIsC0 {
											d0++
										}
										if tIsC1 {
											d1++
										}
										if fIsC1 {
											d1++
										}
										if d0 > 0 && int(ca0[i]) < len(uses) && uses[ca0[i]] > d0 {
											decC0[i] = d0
											uses[ca0[i]] -= d0
										}
										if d1 > 0 && int(ca1[i]) < len(uses) && uses[ca1[i]] > d1 {
											decC1[i] = d1
											uses[ca1[i]] -= d1
										}
									}
								}
								rC0, okC0 := matchTree(ca0, curKind, depth+1)
								var rC1 int
								var okC1 bool
								if okC0 {
									rC1, okC1 = matchTree(ca1, curKind, depth+1)
								}
								for i := 0; i < w; i++ {
									uses[ca0[i]] += decC0[i]
									uses[ca1[i]] += decC1[i]
								}
								if okC0 && okC1 && nSpecs+2 <= len(specs) {
									maskIdx := nSpecs
									specs[maskIdx] = slpOpSpec{kind: 4, subOp: cmpSub, arg0: rC0, arg1: rC1}
									nSpecs++
									var rT, rF int
									var okT, okF bool
									if tIsC0 {
										rT, okT = rC0, true
									} else if tIsC1 {
										rT, okT = rC1, true
									} else {
										rT, okT = matchTree(tVals, curKind, depth+1)
									}
									if okT {
										if fIsC0 {
											rF, okF = rC0, true
										} else if fIsC1 {
											rF, okF = rC1, true
										} else {
											rF, okF = matchTree(fVals, curKind, depth+1)
										}
										if okF && nSpecs < len(specs) {
											idx := nSpecs
											specs[idx] = slpOpSpec{kind: 6, subOp: 82, arg0: rT, arg1: rF, arg2Spec: maskIdx}
											nSpecs++
											hasArith = true
											return idx, true
										}
									}
								}
								nSpecs = savedSpecs
							}
						}
					}
				}

				return -1, false
			}

			rootSpec, ok := matchTree(valLanes, kind, 0)
			if !ok || (!hasArith && !hasLoad && !isConstOrSplat) {
				return false
			}
			if !noBarriersFrom(earliestPos) {
				return false
			}
			if len(f.Nodes)+nSpecs+2 >= MaxNodes {
				return false
			}

			emitted, specID := f.slpEmitSpecs(bid, specs[:nSpecs], uses, &blockConstCache, &blockConsts, candDeadLoads)
			stNID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpStore, Typ: MtNone, Block: bid,
					Arg0: dst0.emitArg0, Arg1: specID[rootSpec], Arg2: dst0.emitArg2,
					Sub: storeMemSub | dst0.flags, Imm32: dst0.emitImm, HomeSlot: NoSlot,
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
			return true
		}

		if !tryPack(kind, w, elemSz) {
			if stBaseSub == MemF32 {
				tryPack(slpF32x2, 2, 4)
			} else if stBaseSub == MemI32 {
				tryPack(slpI32x2, 2, 4)
			}
		}
	}

	if len(plans) == 0 {
		return false
	}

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
	newList := SlabCap[uint16](f.Slab, len(b.Nodes)+extraLen+len(blockConsts))
	// Place deduplicated block-local V128 constants right after any leading
	// OpParam nodes so def-before-use holds even when plans overlap in order.
	insertedConsts := len(blockConsts) == 0
	for pos, nid := range b.Nodes {
		if !insertedConsts && f.Nodes[nid].Op != OpParam {
			newList = SlabAppendSlice(f.Slab, newList, blockConsts)
			insertedConsts = true
		}
		if !f.Nodes[nid].Dead {
			newList = SlabAppendOne(f.Slab, newList, nid)
		}
		if pi, ok := planAt[int32(pos)]; ok {
			newList = SlabAppendSlice(f.Slab, newList, plans[pi].newNodes)
		}
	}
	if !insertedConsts {
		newList = SlabAppendSlice(f.Slab, newList, blockConsts)
	}
	b.Nodes = newList
	f.HasV128 = true
	return true
}

// slpVectorizeReductions recognizes 4-way i32 / 2-way i64 associative reduction
// chains (add/xor/or/and) and strict IEEE-754 left-to-right 4-way f32 / 2-way f64
// dot-product/arithmetic reduction chains inside a basic block, vectorizing the
// operand trees into 128-bit loads + SIMD arithmetic.
func (f *zRareFunc) slpVectorizeReductions(bid uint16, uses []uint16, posInBlk []int32, allowFullSIMD bool, candDeadLoads *[]uint16) bool {
	b := &f.Blocks[bid]
	nOrig := len(b.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	usedRed := SlabMake[bool](f.TmpSlab, nOrig)

	type redPlan struct {
		insertAfter int32
		oldRoot     uint16
		newRoot     uint16
		deadChain   [4]uint16
		w           int
		newNodes    []uint16
	}
	var plans []redPlan

	// Scan backwards from the end of the block so we find the outermost root
	// of each 4-step (or 2-step) reduction chain.
	for idx := nOrig - 1; idx >= 1; idx-- {
		if usedRed[idx] || len(f.Nodes) > MaxNodes-48 {
			continue
		}
		rootID := b.Nodes[idx]
		root := &f.Nodes[rootID]
		if root.Dead {
			continue
		}
		var kind slpLaneKind
		var w int
		var isFP bool
		var extractSub uint32
		var vecBinSub uint32
		switch root.Op {
		case OpI32Add, OpI32Xor, OpI32Or, OpI32And, OpI32Mul:
			kind, w, extractSub = slpI32x4, 4, 27
			var okOp bool
			vecBinSub, okOp = slpBinarySubOp(f.target().Arch, allowFullSIMD, kind, root.Op)
			if !okOp {
				continue
			}
		case OpI64Add, OpI64Xor, OpI64Or, OpI64And, OpI64Mul:
			kind, w, extractSub = slpI64x2, 2, 29
			var okOp bool
			vecBinSub, okOp = slpBinarySubOp(f.target().Arch, allowFullSIMD, kind, root.Op)
			if !okOp {
				continue
			}
		case OpF32Add:
			kind, w, extractSub, isFP = slpF32x4, 4, 31, true
		case OpF32Min, OpF32Max:
			if root.Sub != 0 {
				continue
			}
			kind, w, extractSub = slpF32x4, 4, 31
			vecBinSub, _ = slpBinarySubOp(f.target().Arch, allowFullSIMD, kind, root.Op)
		case OpF64Add:
			kind, w, extractSub, isFP = slpF64x2, 2, 33, true
		case OpF64Min, OpF64Max:
			if root.Sub != 0 {
				continue
			}
			kind, w, extractSub = slpF64x2, 2, 33
			vecBinSub, _ = slpBinarySubOp(f.target().Arch, allowFullSIMD, kind, root.Op)
		default:
			continue
		}

		// Peel w chained nodes of identical op: t_{w-1} -> ... -> t_0 -> acc.
		// For w == 4, also recognize balanced 4-way trees: (e0 op e1) op (e2 op e3).
		var chain [4]uint16
		var chainPos [4]int32
		var elem [4]uint16
		chainW := w
		isTree := false
		chain[w-1] = rootID
		chainPos[w-1] = int32(idx)
		cur := rootID
		okChain := true
		for step := w - 1; step >= 1; step-- {
			cn := &f.Nodes[cur]
			var prevLink, laneVal uint16 = NoVal, NoVal
			checkLink := func(cand, other uint16) bool {
				if cand == NoVal || int(cand) >= len(f.Nodes) || int(cand) >= len(uses) {
					return false
				}
				pn := &f.Nodes[cand]
				if pn.Dead || pn.Block != bid || pn.Op != root.Op || uses[cand] != 1 {
					return false
				}
				p := posInBlk[cand]
				if p < 0 || p >= chainPos[step] || usedRed[p] {
					return false
				}
				prevLink = cand
				laneVal = other
				return true
			}
			if !checkLink(cn.Arg0, cn.Arg1) && !checkLink(cn.Arg1, cn.Arg0) {
				okChain = false
				break
			}
			elem[step] = laneVal
			chain[step-1] = prevLink
			chainPos[step-1] = posInBlk[prevLink]
			cur = prevLink
		}
		if !okChain && w == 4 && root.Arg0 != NoVal && root.Arg1 != NoVal && root.Arg0 != root.Arg1 {
			lID, rID := root.Arg0, root.Arg1
			if int(lID) < len(f.Nodes) && int(rID) < len(f.Nodes) && int(lID) < len(uses) && int(rID) < len(uses) {
				ln, rn := &f.Nodes[lID], &f.Nodes[rID]
				if !ln.Dead && !rn.Dead && ln.Block == bid && rn.Block == bid &&
					ln.Op == root.Op && rn.Op == root.Op && uses[lID] == 1 && uses[rID] == 1 {
					pl, pr := posInBlk[lID], posInBlk[rID]
					if pl >= 0 && pr >= 0 && pl < int32(idx) && pr < int32(idx) && !usedRed[pl] && !usedRed[pr] {
						isTree = true
						okChain = true
						chainW = 3
						chain[0], chain[1], chain[2] = lID, rID, rootID
						chainPos[0], chainPos[1], chainPos[2] = pl, pr, int32(idx)
						elem[0], elem[1], elem[2], elem[3] = ln.Arg0, ln.Arg1, rn.Arg0, rn.Arg1
					}
				}
			}
		}
		if !okChain && w == 2 && root.Arg0 != NoVal && root.Arg1 != NoVal && root.Arg0 != root.Arg1 {
			isTree = true
			okChain = true
			chainW = 1
			chain[0] = rootID
			chainPos[0] = int32(idx)
			elem[0], elem[1] = root.Arg0, root.Arg1
		}
		if !okChain {
			continue
		}
		// At step 0, one operand of chain[0] is acc and the other is elem[0]
		// (unless isTree, where all 4 leaves are in elem[0..3] with no acc).
		c0 := &f.Nodes[chain[0]]
		var accID uint16 = NoVal
		var specs [16]slpOpSpec
		nSpecs := 0
		earliestPos := chainPos[0]
		if isTree && chainPos[1] < earliestPos {
			earliestPos = chainPos[1]
		}
		rootPos := chainPos[chainW-1]
		hasArith := false
		hasLoad := false

		tryMatchReduction := func(candAcc, candE0 uint16) (int, bool) {
			var lanes [4]uint16
			if isTree {
				lanes = elem
			} else {
				if candAcc == NoVal || candE0 == NoVal {
					return -1, false
				}
				if f.Nodes[candAcc].Block == bid && f.Nodes[candAcc].Op != OpPhi && (int(candAcc) >= len(posInBlk) || posInBlk[candAcc] < 0 || posInBlk[candAcc] > rootPos) {
					return -1, false
				}
				lanes[0] = candE0
				for i := 1; i < w; i++ {
					lanes[i] = elem[i]
				}
			}
			nSpecs = 0
			earliestPos = chainPos[0]
			if isTree && chainPos[1] < earliestPos {
				earliestPos = chainPos[1]
			}
			hasArith = false
			hasLoad = false

			var matchTree func(curKind slpLaneKind, ls [4]uint16, depth int) (int, bool)
			matchTree = func(curKind slpLaneKind, ls [4]uint16, depth int) (int, bool) {
				if depth > 4 || nSpecs >= len(specs) {
					return -1, false
				}
				var curW int
				var curElemSz uint32
				var curMemSub, curLoadSub uint8
				switch curKind {
				case slpI32x4:
					curW, curElemSz, curMemSub, curLoadSub = 4, 4, MemI32, MemV128
				case slpF32x4:
					curW, curElemSz, curMemSub, curLoadSub = 4, 4, MemF32, MemV128
				case slpI32x2:
					curW, curElemSz, curMemSub, curLoadSub = 2, 4, MemI32, MemV128Load64Zero
				case slpF32x2:
					curW, curElemSz, curMemSub, curLoadSub = 2, 4, MemF32, MemV128Load64Zero
				case slpI64x2:
					curW, curElemSz, curMemSub, curLoadSub = 2, 8, MemI64, MemV128
				case slpF64x2:
					curW, curElemSz, curMemSub, curLoadSub = 2, 8, MemF64, MemV128
				default:
					return -1, false
				}
				for i := 0; i < curW; i++ {
					if ls[i] == NoVal || int(ls[i]) >= len(f.Nodes) || f.Nodes[ls[i]].Dead {
						return -1, false
					}
				}
				// Splat
				allSame := true
				for i := 1; i < curW; i++ {
					if ls[i] != ls[0] {
						allSame = false
						break
					}
				}
				if allSame {
					n0 := &f.Nodes[ls[0]]
					if n0.Op == OpConstF32 || n0.Op == OpConstI32 || n0.Op == OpConstF64 || n0.Op == OpConstI64 {
						var lo, hi uint64
						if curElemSz == 4 {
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
					if n0.Block == bid && n0.Op != OpPhi && (int(ls[0]) >= len(posInBlk) || posInBlk[ls[0]] < 0 || posInBlk[ls[0]] > rootPos) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 2, subOp: slpSplatSubOp(curKind), scalar: ls[0]}
					nSpecs++
					return idx, true
				}
				op0 := f.Nodes[ls[0]].Op
				for i := 1; i < curW; i++ {
					if f.Nodes[ls[i]].Op != op0 {
						return -1, false
					}
				}
				for i := 0; i < curW; i++ {
					id := ls[i]
					if f.Nodes[id].Block != bid || int(id) >= len(uses) || uses[id] != 1 {
						return -1, false
					}
					for j := 0; j < i; j++ {
						if ls[j] == id {
							return -1, false
						}
					}
				}
				if op0 == OpLoad {
					ld0 := &f.Nodes[ls[0]]
					ldBaseSub := ld0.Sub &^ MemFlagMask
					ldElemSz := curElemSz
					ldLoadSub := curLoadSub
					var ldExt1, ldExt2 uint32
					if ldBaseSub != curMemSub {
						var okW bool
						ldElemSz, ldLoadSub, ldExt1, ldExt2, okW = slpWideningLoadMatch(curKind, ldBaseSub, allowFullSIMD)
						if !okW {
							return -1, false
						}
					}
					needSpecs := 1
					if ldExt1 != 0 {
						needSpecs++
					}
					if ldExt2 != 0 {
						needSpecs++
					}
					if nSpecs+needSpecs > len(specs) {
						return -1, false
					}
					ld0Addr, okLd0 := f.slpDecomposeAddr(ld0)
					curPackBytes := uint64(curW) * uint64(ldElemSz)
					if !okLd0 || ld0Addr.off+curPackBytes > math.MaxUint32 {
						return -1, false
					}
					if ld0Addr.emitArg0 != NoVal && f.Nodes[ld0Addr.emitArg0].Block == bid && f.Nodes[ld0Addr.emitArg0].Op != OpPhi {
						if int(ld0Addr.emitArg0) >= len(posInBlk) || posInBlk[ld0Addr.emitArg0] < 0 || posInBlk[ld0Addr.emitArg0] > rootPos {
							return -1, false
						}
					}
					if ld0Addr.emitArg2 != NoVal && f.Nodes[ld0Addr.emitArg2].Block == bid && f.Nodes[ld0Addr.emitArg2].Op != OpPhi {
						if int(ld0Addr.emitArg2) >= len(posInBlk) || posInBlk[ld0Addr.emitArg2] < 0 || posInBlk[ld0Addr.emitArg2] > rootPos {
							return -1, false
						}
					}
					minLdPos := posInBlk[ls[0]]
					for i := 0; i < curW; i++ {
						ld := &f.Nodes[ls[i]]
						if (ld.Sub &^ MemFlagMask) != ldBaseSub {
							return -1, false
						}
						la, okLa := f.slpDecomposeAddr(ld)
						if !okLa || !la.sameBase(ld0Addr) || la.off != ld0Addr.off+uint64(i)*uint64(ldElemSz) {
							return -1, false
						}
						p := posInBlk[ls[i]]
						if p < 0 || p > rootPos {
							return -1, false
						}
						if p < minLdPos {
							minLdPos = p
						}
					}
					if minLdPos < earliestPos {
						earliestPos = minLdPos
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{
						kind:       0,
						memSub:     ldLoadSub,
						memFlags:   ld0Addr.flags,
						nDeadLoads: uint8(curW),
						base:       ld0Addr.emitArg0,
						arg2:       ld0Addr.emitArg2,
						off:        ld0Addr.emitImm,
						deadLoads:  ls,
					}
					nSpecs++
					if ldExt1 != 0 {
						e1 := nSpecs
						specs[e1] = slpOpSpec{kind: 3, subOp: ldExt1, arg0: idx}
						nSpecs++
						idx = e1
					}
					if ldExt2 != 0 {
						e2 := nSpecs
						specs[e2] = slpOpSpec{kind: 3, subOp: ldExt2, arg0: idx}
						nSpecs++
						idx = e2
					}
					hasLoad = true
					return idx, true
				}
				if allowFullSIMD {
					if srcKind, cSub, okConv := slpConvertSubOp(curKind, op0); okConv {
						var a0 [4]uint16
						for i := 0; i < curW; i++ {
							a0[i] = f.Nodes[ls[i]].Arg0
						}
						r0, ok0 := matchTree(srcKind, a0, depth+1)
						if ok0 {
							if cSub == 0 {
								return r0, true
							}
							if nSpecs < len(specs) {
								idx := nSpecs
								specs[idx] = slpOpSpec{kind: 3, subOp: cSub, arg0: r0}
								nSpecs++
								hasArith = true
								return idx, true
							}
						}
					}
				}
				if uSub, ok := slpUnarySubOp(curKind, op0); ok {
					var a0 [4]uint16
					for i := 0; i < curW; i++ {
						a0[i] = f.Nodes[ls[i]].Arg0
					}
					r0, ok0 := matchTree(curKind, a0, depth+1)
					if !ok0 || nSpecs >= len(specs) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 3, subOp: uSub, arg0: r0}
					nSpecs++
					hasArith = true
					return idx, true
				}
				if allowFullSIMD && (curKind == slpI32x4 || curKind == slpI32x2) && (op0 == OpI32Sub || op0 == OpI32Xor) {
					if x0, dec0, okAbs := slpI32BranchlessAbs(f.Func, ls[0], uses); okAbs {
						allAbs := true
						var a0, dec [4]uint16
						a0[0], dec[0] = x0, dec0
						for i := 1; i < curW; i++ {
							xi, deci, oki := slpI32BranchlessAbs(f.Func, ls[i], uses)
							if !oki {
								allAbs = false
								break
							}
							a0[i], dec[i] = xi, deci
						}
						if allAbs {
							for i := 0; i < curW; i++ {
								uses[a0[i]] -= dec[i]
							}
							r0, ok0 := matchTree(curKind, a0, depth+1)
							for i := 0; i < curW; i++ {
								uses[a0[i]] += dec[i]
							}
							if ok0 && nSpecs < len(specs) {
								idx := nSpecs
								specs[idx] = slpOpSpec{kind: 3, subOp: 160, arg0: r0}
								nSpecs++
								hasArith = true
								return idx, true
							}
						}
					}
				}
				if bSub, ok := slpBinarySubOp(f.target().Arch, allowFullSIMD, curKind, op0); ok {
					subOK := true
					for i := 0; i < curW; i++ {
						if f.Nodes[ls[i]].Sub != 0 {
							subOK = false
							break
						}
					}
					if !subOK {
						return -1, false
					}
					var a0, a1 [4]uint16
					for i := 0; i < curW; i++ {
						a0[i] = f.Nodes[ls[i]].Arg0
						a1[i] = f.Nodes[ls[i]].Arg1
					}
					r0, ok0 := matchTree(curKind, a0, depth+1)
					if !ok0 {
						return -1, false
					}
					r1, ok1 := matchTree(curKind, a1, depth+1)
					if !ok1 || nSpecs >= len(specs) {
						return -1, false
					}
					idx := nSpecs
					specs[idx] = slpOpSpec{kind: 4, subOp: bSub, arg0: r0, arg1: r1}
					nSpecs++
					hasArith = true
					return idx, true
				}
				if allowFullSIMD {
					if sSub, ok := slpShiftSubOp(curKind, op0); ok {
						var a0 [4]uint16
						for i := 0; i < curW; i++ {
							a0[i] = f.Nodes[ls[i]].Arg0
						}
						sh0 := f.Nodes[ls[0]].Arg1
						if sh0 != NoVal && int(sh0) < len(f.Nodes) {
							shScalar := NoVal
							var shConst uint32
							shOK := false
							if curKind == slpI32x4 || curKind == slpI32x2 {
								sameNode := true
								for i := 1; i < curW; i++ {
									if f.Nodes[ls[i]].Arg1 != sh0 {
										sameNode = false
										break
									}
								}
								if sameNode && (f.Nodes[sh0].Block != bid || (int(sh0) < len(posInBlk) && posInBlk[sh0] >= 0 && posInBlk[sh0] <= chainPos[w-1])) {
									shScalar = sh0
									shOK = true
								} else if f.Nodes[sh0].Op == OpConstI32 {
									c0 := uint32(f.Nodes[sh0].Imm64)
									sameConst := true
									for i := 1; i < curW; i++ {
										shi := f.Nodes[ls[i]].Arg1
										if shi == NoVal || int(shi) >= len(f.Nodes) || f.Nodes[shi].Op != OpConstI32 || uint32(f.Nodes[shi].Imm64) != c0 {
											sameConst = false
											break
										}
									}
									if sameConst {
										shConst = c0
										shOK = true
									}
								}
							} else if curKind == slpI64x2 && f.Nodes[sh0].Op == OpConstI64 {
								c0 := f.Nodes[sh0].Imm64
								sh1 := f.Nodes[ls[1]].Arg1
								if sh1 != NoVal && int(sh1) < len(f.Nodes) && f.Nodes[sh1].Op == OpConstI64 && f.Nodes[sh1].Imm64 == c0 {
									shConst = uint32(c0 & 63)
									shOK = true
								}
							}
							if shOK {
								r0, ok0 := matchTree(curKind, a0, depth+1)
								if ok0 && nSpecs < len(specs) {
									idx := nSpecs
									specs[idx] = slpOpSpec{kind: 5, subOp: sSub, arg0: r0, scalar: shScalar, off: shConst}
									nSpecs++
									hasArith = true
									return idx, true
								}
							}
						}
					}
					if op0 == OpSelect {
						if curKind == slpF32x4 || curKind == slpF64x2 {
							if pmSub, l0, r0id, okPM := slpFloatSelectPMinMax(f.Func, curKind, ls[0]); okPM {
								allPM := true
								var a0, a1, dec0, dec1 [4]uint16
								a0[0], a1[0] = l0, r0id
								for i := 0; i < curW; i++ {
									s2, li, ri, ok2 := slpFloatSelectPMinMax(f.Func, curKind, ls[i])
									if !ok2 || s2 != pmSub {
										allPM = false
										break
									}
									a0[i], a1[i] = li, ri
									sn := &f.Nodes[ls[i]]
									if int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 {
										if int(li) < len(uses) && uses[li] >= 2 {
											dec0[i] = 1
										}
										if int(ri) < len(uses) && uses[ri] >= 2 {
											dec1[i] = 1
										}
									}
								}
								if allPM {
									for i := 0; i < curW; i++ {
										uses[a0[i]] -= dec0[i]
										uses[a1[i]] -= dec1[i]
									}
									r0, ok0 := matchTree(curKind, a0, depth+1)
									r1, ok1 := -1, false
									if ok0 {
										r1, ok1 = matchTree(curKind, a1, depth+1)
									}
									for i := 0; i < curW; i++ {
										uses[a0[i]] += dec0[i]
										uses[a1[i]] += dec1[i]
									}
									if ok0 && ok1 && nSpecs < len(specs) {
										idx := nSpecs
										specs[idx] = slpOpSpec{kind: 4, subOp: pmSub, arg0: r0, arg1: r1}
										nSpecs++
										hasArith = true
										return idx, true
									}
								}
							}
						}
						if curKind == slpI32x4 || curKind == slpI32x2 {
							if x0, okAbs := slpI32SelectAbs(f.Func, ls[0]); okAbs {
								allAbs := true
								var a0 [4]uint16
								var dec [4]uint16
								a0[0] = x0
								for i := 0; i < curW; i++ {
									xi, oki := slpI32SelectAbs(f.Func, ls[i])
									if !oki {
										allAbs = false
										break
									}
									a0[i] = xi
									sn := &f.Nodes[ls[i]]
									negID := sn.Arg0
									if negID == xi {
										negID = sn.Arg1
									}
									if int(negID) < len(uses) && uses[negID] == 1 && int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 && int(xi) < len(uses) && uses[xi] >= 3 {
										dec[i] = 2
									}
								}
								if allAbs {
									for i := 0; i < curW; i++ {
										uses[a0[i]] -= dec[i]
									}
									r0, ok0 := matchTree(curKind, a0, depth+1)
									for i := 0; i < curW; i++ {
										uses[a0[i]] += dec[i]
									}
									if ok0 && nSpecs < len(specs) {
										idx := nSpecs
										specs[idx] = slpOpSpec{kind: 3, subOp: 160, arg0: r0}
										nSpecs++
										hasArith = true
										return idx, true
									}
								}
							}
							if mmSub, okMM := slpI32SelectMinMax(f.Func, ls[0]); okMM {
								allMM := true
								var a0, a1 [4]uint16
								var dec0, dec1 [4]uint16
								for i := 0; i < curW; i++ {
									s2, ok2 := slpI32SelectMinMax(f.Func, ls[i])
									if !ok2 || s2 != mmSub {
										allMM = false
										break
									}
									sn := &f.Nodes[ls[i]]
									a0[i] = sn.Arg0
									a1[i] = sn.Arg1
									if int(sn.Arg2) < len(uses) && uses[sn.Arg2] == 1 {
										if int(a0[i]) < len(uses) && uses[a0[i]] >= 2 {
											dec0[i] = 1
										}
										if int(a1[i]) < len(uses) && uses[a1[i]] >= 2 {
											dec1[i] = 1
										}
									}
								}
								if allMM {
									for i := 0; i < curW; i++ {
										uses[a0[i]] -= dec0[i]
										uses[a1[i]] -= dec1[i]
									}
									r0, ok0 := matchTree(curKind, a0, depth+1)
									var r1 int
									var ok1 bool
									if ok0 {
										r1, ok1 = matchTree(curKind, a1, depth+1)
									}
									for i := 0; i < curW; i++ {
										uses[a0[i]] += dec0[i]
										uses[a1[i]] += dec1[i]
									}
									if ok0 && ok1 && nSpecs < len(specs) {
										idx := nSpecs
										specs[idx] = slpOpSpec{kind: 4, subOp: mmSub, arg0: r0, arg1: r1}
										nSpecs++
										hasArith = true
										return idx, true
									}
								}
							}
						}
						c0 := f.Nodes[ls[0]].Arg2
						if c0 != NoVal && int(c0) < len(f.Nodes) {
							cmpOp := f.Nodes[c0].Op
							if cmpSub, okCmp := slpCmpSubOp(curKind, cmpOp); okCmp {
								allCmp := true
								tIsC0, tIsC1, fIsC0, fIsC1 := true, true, true, true
								var ca0, ca1, tVals, fVals [4]uint16
								var cmpUse1 [4]bool
								for i := 0; i < curW; i++ {
									ci := f.Nodes[ls[i]].Arg2
									if ci == NoVal || int(ci) >= len(f.Nodes) || f.Nodes[ci].Dead || f.Nodes[ci].Op != cmpOp {
										allCmp = false
										break
									}
									ca0[i] = f.Nodes[ci].Arg0
									ca1[i] = f.Nodes[ci].Arg1
									tVals[i] = f.Nodes[ls[i]].Arg0
									fVals[i] = f.Nodes[ls[i]].Arg1
									cmpUse1[i] = int(ci) < len(uses) && uses[ci] == 1
									if tVals[i] != ca0[i] {
										tIsC0 = false
									}
									if tVals[i] != ca1[i] {
										tIsC1 = false
									}
									if fVals[i] != ca0[i] {
										fIsC0 = false
									}
									if fVals[i] != ca1[i] {
										fIsC1 = false
									}
								}
								if allCmp && nSpecs+2 <= len(specs) {
									savedSpecs := nSpecs
									var decC0, decC1 [4]uint16
									for i := 0; i < curW; i++ {
										if cmpUse1[i] {
											var d0, d1 uint16
											if tIsC0 {
												d0++
											}
											if fIsC0 {
												d0++
											}
											if tIsC1 {
												d1++
											}
											if fIsC1 {
												d1++
											}
											if d0 > 0 && int(ca0[i]) < len(uses) && uses[ca0[i]] > d0 {
												decC0[i] = d0
												uses[ca0[i]] -= d0
											}
											if d1 > 0 && int(ca1[i]) < len(uses) && uses[ca1[i]] > d1 {
												decC1[i] = d1
												uses[ca1[i]] -= d1
											}
										}
									}
									rC0, okC0 := matchTree(curKind, ca0, depth+1)
									var rC1 int
									var okC1 bool
									if okC0 {
										rC1, okC1 = matchTree(curKind, ca1, depth+1)
									}
									for i := 0; i < curW; i++ {
										uses[ca0[i]] += decC0[i]
										uses[ca1[i]] += decC1[i]
									}
									if okC0 && okC1 && nSpecs+2 <= len(specs) {
										maskIdx := nSpecs
										specs[maskIdx] = slpOpSpec{kind: 4, subOp: cmpSub, arg0: rC0, arg1: rC1}
										nSpecs++
										var rT, rF int
										var okT, okF bool
										if tIsC0 {
											rT, okT = rC0, true
										} else if tIsC1 {
											rT, okT = rC1, true
										} else {
											rT, okT = matchTree(curKind, tVals, depth+1)
										}
										if okT {
											if fIsC0 {
												rF, okF = rC0, true
											} else if fIsC1 {
												rF, okF = rC1, true
											} else {
												rF, okF = matchTree(curKind, fVals, depth+1)
											}
											if okF && nSpecs < len(specs) {
												idx := nSpecs
												specs[idx] = slpOpSpec{kind: 6, subOp: 82, arg0: rT, arg1: rF, arg2Spec: maskIdx}
												nSpecs++
												hasArith = true
												return idx, true
											}
										}
									}
									nSpecs = savedSpecs
								}
							}
						}
					}
				}
				return -1, false
			}

			rSpec, ok := matchTree(kind, lanes, 0)
			if !ok || !hasLoad {
				return -1, false
			}
			// For FP reductions (strict IEEE-754 left-to-right), 2-way i64, or
			// standalone 2-way trees, require arithmetic (e.g. dot product
			// a[i]*b[i]) so vectorizing saves loads AND arithmetic.
			if (isFP || kind == slpI64x2 || (isTree && w == 2)) && !hasArith {
				return -1, false
			}
			// Verify no barrier (store/call/trap) between earliestPos and root.
			for p := earliestPos; p < rootPos; p++ {
				nd := &f.Nodes[b.Nodes[p]]
				if !nd.Dead && slpOpMayBarrier(nd.Op) {
					return -1, false
				}
			}
			return rSpec, true
		}

		var rootSpec int
		var okMatch bool
		if isTree {
			rootSpec, okMatch = tryMatchReduction(NoVal, NoVal)
		} else {
			rootSpec, okMatch = tryMatchReduction(c0.Arg0, c0.Arg1)
			if okMatch {
				accID = c0.Arg0
			} else {
				rootSpec, okMatch = tryMatchReduction(c0.Arg1, c0.Arg0)
				if okMatch {
					accID = c0.Arg1
				}
			}
		}
		if !okMatch {
			continue
		}
		if len(f.Nodes)+nSpecs+12 >= MaxNodes {
			continue
		}

		emitted, specID := f.slpEmitSpecs(bid, specs[:nSpecs], uses, nil, nil, candDeadLoads)
		vecID := specID[rootSpec]
		addNode := func(nd Node) uint16 {
			nd.Block = bid
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			id := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			emitted = append(emitted, id)
			return id
		}

		var resID uint16
		if isFP && isTree && w == 4 {
			// Exact IEEE-754 balanced tree order: (v[0] + v[1]) + (v[2] + v[3]).
			swapPairs := [16]byte{4, 5, 6, 7, 0, 1, 2, 3, 12, 13, 14, 15, 8, 9, 10, 11}
			cIdx := uint32(len(f.V128Consts))
			f.V128Consts = append(f.V128Consts, [2]uint64{
				binary.LittleEndian.Uint64(swapPairs[0:8]),
				binary.LittleEndian.Uint64(swapPairs[8:16]),
			})
			vSwap := addNode(Node{
				Op: OpV128Binary, Typ: MtV128, Imm32: 13, Imm64: uint64(cIdx),
				Arg0: vecID, Arg1: vecID, Arg2: NoVal,
			})
			vPair := addNode(Node{
				Op: OpV128Binary, Typ: MtV128, Imm32: 228, // f32x4.add
				Arg0: vecID, Arg1: vSwap, Arg2: NoVal,
			})
			l0 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 0, Imm32: extractSub,
				Arg0: vPair, Arg1: NoVal, Arg2: NoVal,
			})
			l2 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 2, Imm32: extractSub,
				Arg0: vPair, Arg1: NoVal, Arg2: NoVal,
			})
			resID = addNode(Node{
				Op: root.Op, Typ: root.Typ, Arg0: l0, Arg1: l2, Arg2: NoVal,
			})
		} else if isFP && isTree && w == 2 {
			// Exact IEEE-754 2-lane tree order: v[0] + v[1].
			l0 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 0, Imm32: extractSub,
				Arg0: vecID, Arg1: NoVal, Arg2: NoVal,
			})
			l1 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 1, Imm32: extractSub,
				Arg0: vecID, Arg1: NoVal, Arg2: NoVal,
			})
			resID = addNode(Node{
				Op: root.Op, Typ: root.Typ, Arg0: l0, Arg1: l1, Arg2: NoVal,
			})
		} else if isFP {
			// Exact left-to-right IEEE-754 order: (((acc + v[0]) + v[1]) + v[2]) + v[3]
			curAcc := accID
			for lane := uint8(0); lane < uint8(w); lane++ {
				lID := addNode(Node{
					Op: OpV128Unary, Typ: root.Typ, Sub: lane, Imm32: extractSub,
					Arg0: vecID, Arg1: NoVal, Arg2: NoVal,
				})
				curAcc = addNode(Node{
					Op: root.Op, Typ: root.Typ, Arg0: curAcc, Arg1: lID, Arg2: NoVal,
				})
			}
			resID = curAcc
		} else if w == 4 {
			// Associative 4-lane reduction: swap 64-bit halves, vector op, extract lanes 0 & 1.
			swapLanes := [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 0, 1, 2, 3, 4, 5, 6, 7}
			cIdx := uint32(len(f.V128Consts))
			f.V128Consts = append(f.V128Consts, [2]uint64{
				binary.LittleEndian.Uint64(swapLanes[0:8]),
				binary.LittleEndian.Uint64(swapLanes[8:16]),
			})
			vSwap := addNode(Node{
				Op: OpV128Binary, Typ: MtV128, Imm32: 13, Imm64: uint64(cIdx),
				Arg0: vecID, Arg1: vecID, Arg2: NoVal,
			})
			vPair := addNode(Node{
				Op: OpV128Binary, Typ: MtV128, Imm32: vecBinSub,
				Arg0: vecID, Arg1: vSwap, Arg2: NoVal,
			})
			l0 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 0, Imm32: extractSub,
				Arg0: vPair, Arg1: NoVal, Arg2: NoVal,
			})
			l1 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 1, Imm32: extractSub,
				Arg0: vPair, Arg1: NoVal, Arg2: NoVal,
			})
			sum4 := addNode(Node{
				Op: root.Op, Typ: root.Typ, Arg0: l0, Arg1: l1, Arg2: NoVal,
			})
			if isTree {
				resID = sum4
			} else {
				resID = addNode(Node{
					Op: root.Op, Typ: root.Typ, Arg0: accID, Arg1: sum4, Arg2: NoVal,
				})
			}
		} else {
			// Associative 2-lane reduction: extract lanes 0 & 1, scalar op, combine with acc.
			l0 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 0, Imm32: extractSub,
				Arg0: vecID, Arg1: NoVal, Arg2: NoVal,
			})
			l1 := addNode(Node{
				Op: OpV128Unary, Typ: root.Typ, Sub: 1, Imm32: extractSub,
				Arg0: vecID, Arg1: NoVal, Arg2: NoVal,
			})
			sum2 := addNode(Node{
				Op: root.Op, Typ: root.Typ, Arg0: l0, Arg1: l1, Arg2: NoVal,
			})
			if isTree {
				resID = sum2
			} else {
				resID = addNode(Node{
					Op: root.Op, Typ: root.Typ, Arg0: accID, Arg1: sum2, Arg2: NoVal,
				})
			}
		}

		for i := 0; i < chainW; i++ {
			usedRed[chainPos[i]] = true
		}
		plans = append(plans, redPlan{
			insertAfter: rootPos,
			oldRoot:     rootID,
			newRoot:     resID,
			deadChain:   chain,
			w:           chainW,
			newNodes:    emitted,
		})
	}

	if len(plans) == 0 {
		return false
	}

	remap := make(map[uint16]uint16, len(plans))
	planAt := make(map[int32]int, len(plans))
	extraLen := 0
	for pi := range plans {
		p := &plans[pi]
		for i := 0; i < p.w; i++ {
			f.Nodes[p.deadChain[i]].Dead = true
		}
		remap[p.oldRoot] = p.newRoot
		planAt[p.insertAfter] = pi
		extraLen += len(p.newNodes)
	}
	sub := func(v uint16) uint16 {
		if nv, ok := remap[v]; ok {
			return nv
		}
		return v
	}
	// Splice emitted vector reduction nodes at each oldRoot's position.
	newList := SlabCap[uint16](f.Slab, len(b.Nodes)+extraLen)
	for pos, nid := range b.Nodes {
		if !f.Nodes[nid].Dead {
			newList = SlabAppendOne(f.Slab, newList, nid)
		}
		if pi, ok := planAt[int32(pos)]; ok {
			newList = SlabAppendSlice(f.Slab, newList, plans[pi].newNodes)
		}
	}
	b.Nodes = newList

	// Rewrite all references to replaced reduction roots across the function.
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, sub)
	}
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if f.Nodes[pd.ValID].Dead {
			continue
		}
		for k := uint16(0); k < pd.InCount; k++ {
			inp := &f.PhiInputs[pd.InStart+uint32(k)]
			if inp.Val != NoVal {
				inp.Val = sub(inp.Val)
			}
		}
	}
	for i := range f.Blocks {
		if f.Blocks[i].TermCond != NoVal {
			f.Blocks[i].TermCond = sub(f.Blocks[i].TermCond)
		}
	}
	f.HasV128 = true
	return true
}

// tryVersionAliasGuardedSLPLoop clones a 1-block bottom-tested loop whose SLP
// store pack is blocked only by cross-base store-to-load aliasing with
// loop-invariant pointer distance (e.g. stepping dst/src pointers with equal
// stride, or invBase + sharedIdx). A 3-instruction unsigned range guard in the
// preheader dispatches to the vectorized clone when the 8/16-byte packs cannot
// overlap, falling back to the unmodified scalar loop otherwise.
//
//go:noinline
func (f *zRareFunc) tryVersionAliasGuardedSLPLoop(bid uint16, pairs []slpAliasPair, allowFullSIMD bool, candDeadLoads *[]uint16) bool {
	if f.MemAddr64 || len(pairs) == 0 || len(pairs) > 4 ||
		len(f.Blocks) >= MaxBlocks-4 || len(f.Nodes) >= MaxNodes-160 ||
		int(bid) >= len(f.Blocks) {
		return false
	}
	b := &f.Blocks[bid]
	if !b.IsLoopHdr || b.Term != TermBranch || len(b.Preds) != 2 || len(b.Nodes) > 96 {
		return false
	}
	var preID, exitID uint16
	if b.Preds[0] == bid {
		preID = b.Preds[1]
	} else if b.Preds[1] == bid {
		preID = b.Preds[0]
	} else {
		return false
	}
	if b.Succ0 == bid && b.Succ1 != bid {
		exitID = b.Succ1
	} else if b.Succ1 == bid && b.Succ0 != bid {
		exitID = b.Succ0
	} else {
		return false
	}
	if preID == NoBlock || exitID == NoBlock || preID == bid || exitID == bid ||
		int(preID) >= len(f.Blocks) || int(exitID) >= len(f.Blocks) {
		return false
	}
	pre := &f.Blocks[preID]
	if pre.Term != TermJump || pre.Succ0 != bid {
		return false
	}

	// Reject loops with calls/extra-arg ops so cloning stays simple and exact.
	for _, nid := range b.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow ||
			nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
			return false
		}
	}

	// Verify no node defined in bid is used outside bid except as a Phi input in exitID.
	nOrigNodes := len(f.Nodes)
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Block == bid || nd.Op == OpPhi {
			continue
		}
		usedOutside := false
		f.RemapNodeArgs(nd, func(arg uint16) uint16 {
			if arg != NoVal && int(arg) < nOrigNodes && f.Nodes[arg].Block == bid {
				usedOutside = true
			}
			return arg
		})
		if usedOutside {
			return false
		}
	}
	for pi := range f.Phis {
		pd := &f.Phis[pi]
		if f.Nodes[pd.ValID].Dead || pd.Block == bid {
			continue
		}
		for k := uint16(0); k < pd.InCount; k++ {
			v := f.PhiInputs[pd.InStart+uint32(k)].Val
			if v != NoVal && int(v) < nOrigNodes && f.Nodes[v].Block == bid {
				if pd.Block != exitID || f.PhiInputs[pd.InStart+uint32(k)].Pred != bid {
					return false
				}
			}
		}
	}
	for blkID := range f.Blocks {
		if uint16(blkID) == bid {
			continue
		}
		tc := f.Blocks[blkID].TermCond
		if tc != NoVal && int(tc) < nOrigNodes && f.Nodes[tc].Block == bid {
			return false
		}
	}

	// Decompose each base into (preheaderInitVal, strideKey) to prove dstBase - srcBase
	// is loop-invariant across all iterations.
	type baseKey struct {
		initVal uint16
		step    int32  // stepping Phi stride (when kind == 1)
		idxNode uint16 // shared index node (when kind == 2)
		idxShl  uint8  // shift on shared index node (when kind == 2)
		kind    uint8  // 0 = invariant, 1 = stepping Phi, 2 = inv + (idx << shl)
	}
	analyzeBase := func(v uint16) (baseKey, bool) {
		if v == NoVal || int(v) >= nOrigNodes {
			return baseKey{}, false
		}
		if f.Nodes[v].Op == OpHostBase && f.Nodes[v].Arg0 != NoVal && int(f.Nodes[v].Arg0) < nOrigNodes {
			v = f.Nodes[v].Arg0
		}
		nd := &f.Nodes[v]
		if nd.Typ != MtI32 {
			return baseKey{}, false
		}
		if nd.Block != bid {
			return baseKey{initVal: v, kind: 0}, true
		}
		if nd.Op == OpPhi {
			pd := &f.Phis[nd.Arg0]
			if pd.InCount != 2 {
				return baseKey{}, false
			}
			var initV, backV uint16 = NoVal, NoVal
			for k := uint16(0); k < 2; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == bid {
					backV = inp.Val
				}
			}
			if initV == NoVal || backV == NoVal || int(backV) >= nOrigNodes {
				return baseKey{}, false
			}
			bn := &f.Nodes[backV]
			if bn.Op == OpI32Add {
				if bn.Arg0 == v && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
					return baseKey{initVal: initV, step: int32(uint32(f.Nodes[bn.Arg1].Imm64)), kind: 1}, true
				}
				if bn.Arg1 == v && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 {
					return baseKey{initVal: initV, step: int32(uint32(f.Nodes[bn.Arg0].Imm64)), kind: 1}, true
				}
			} else if bn.Op == OpI32Sub && bn.Arg0 == v && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
				return baseKey{initVal: initV, step: -int32(uint32(f.Nodes[bn.Arg1].Imm64)), kind: 1}, true
			}
			return baseKey{}, false
		}
		if nd.Op == OpI32Add && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			checkInvIdx := func(inv, idx uint16) (baseKey, bool) {
				if f.Nodes[inv].Block == bid || f.Nodes[inv].Typ != MtI32 {
					return baseKey{}, false
				}
				in := &f.Nodes[idx]
				if in.Op == OpI32Shl && in.Arg0 != NoVal && in.Arg1 != NoVal && f.Nodes[in.Arg1].Op == OpConstI32 {
					sh := uint8(f.Nodes[in.Arg1].Imm64 & 31)
					return baseKey{initVal: inv, idxNode: in.Arg0, idxShl: sh, kind: 2}, true
				}
				return baseKey{initVal: inv, idxNode: idx, idxShl: 0, kind: 2}, true
			}
			if k, ok := checkInvIdx(nd.Arg0, nd.Arg1); ok {
				return k, true
			}
			if k, ok := checkInvIdx(nd.Arg1, nd.Arg0); ok {
				return k, true
			}
		}
		return baseKey{}, false
	}

	type guardSpec struct {
		dstInit      uint16
		dstOff       uint32
		srcInit      uint16
		srcOff       uint32
		width        uint32
		allowInPlace bool
	}
	var guards [4]guardSpec
	for i, p := range pairs {
		if p.width != 8 && p.width != 16 {
			return false
		}
		dk, okD := analyzeBase(p.dstBase)
		sk, okS := analyzeBase(p.srcBase)
		if !okD || !okS || dk.kind != sk.kind {
			return false
		}
		if dk.kind == 1 && dk.step != sk.step {
			return false
		}
		if dk.kind == 2 && (dk.idxNode != sk.idxNode || dk.idxShl != sk.idxShl) {
			return false
		}
		guards[i] = guardSpec{
			dstInit:      dk.initVal,
			dstOff:       p.dstOff,
			srcInit:      sk.initVal,
			srcOff:       p.srcOff,
			width:        p.width,
			allowInPlace: p.allowInPlace,
		}
	}

	// Clone bid into vecBlk.
	vecBlkID := uint16(len(f.Blocks))
	f.Blocks = SlabAppendOne(f.Slab, f.Blocks, Block{
		ID:        vecBlkID,
		IsLoopHdr: true,
		Term:      b.Term,
		Preds:     []uint16{preID, vecBlkID},
	})
	b = &f.Blocks[bid]
	if b.Succ0 == bid {
		f.Blocks[vecBlkID].Succ0 = vecBlkID
		f.Blocks[vecBlkID].Succ1 = exitID
	} else {
		f.Blocks[vecBlkID].Succ0 = exitID
		f.Blocks[vecBlkID].Succ1 = vecBlkID
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nodeMap := SlabMakeNoZero[uint16](f.TmpSlab, nOrigNodes)
	for i := range nodeMap {
		nodeMap[i] = NoVal
	}
	mapVal := func(v uint16) uint16 {
		if v != NoVal && int(v) < nOrigNodes && nodeMap[v] != NoVal {
			return nodeMap[v]
		}
		return v
	}

	// 1. Allocate cloned Phi nodes first (back-edge inputs filled after body clone).
	origPhis := b.Phis
	for _, oldPhiID := range origPhis {
		oldNd := f.Nodes[oldPhiID]
		if oldNd.Dead || oldNd.Op != OpPhi {
			continue
		}
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab, f.PhiInputs, PhiInput{Pred: preID, Val: NoVal}, PhiInput{Pred: vecBlkID, Val: NoVal})
		newPhiIdx := uint16(len(f.Phis))
		newPhiID := uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
			ValID: newPhiID, Block: vecBlkID, InStart: inStart, InCount: 2,
		})
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpPhi, Typ: oldNd.Typ, Arg0: newPhiIdx, Arg1: NoVal, Arg2: NoVal,
			Block: vecBlkID, IsGCRef: oldNd.IsGCRef, RefKind: oldNd.RefKind,
			PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[vecBlkID].Phis = SlabAppendOne(f.Slab, f.Blocks[vecBlkID].Phis, newPhiID)
		nodeMap[oldPhiID] = newPhiID
	}

	// 2. Clone non-dead body nodes in order.
	for _, oldNID := range b.Nodes {
		oldNd := f.Nodes[oldNID]
		if oldNd.Dead {
			continue
		}
		cloned := oldNd
		cloned.Block = vecBlkID
		cloned.PhysReg = RegNone
		cloned.HomeSlot = NoSlot
		f.RemapNodeArgs(&cloned, mapVal)
		newNID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, cloned)
		f.Blocks[vecBlkID].Nodes = SlabAppendOne(f.Slab, f.Blocks[vecBlkID].Nodes, newNID)
		nodeMap[oldNID] = newNID
	}

	// 3. Patch cloned Phi inputs and terminator condition.
	for _, oldPhiID := range origPhis {
		newPhiID := nodeMap[oldPhiID]
		if newPhiID == NoVal {
			continue
		}
		oldPD := f.Phis[f.Nodes[oldPhiID].Arg0]
		newPD := f.Phis[f.Nodes[newPhiID].Arg0]
		for k := uint16(0); k < oldPD.InCount; k++ {
			inp := f.PhiInputs[oldPD.InStart+uint32(k)]
			if inp.Pred == preID {
				f.PhiInputs[newPD.InStart] = PhiInput{Pred: preID, Val: inp.Val}
			} else if inp.Pred == bid {
				f.PhiInputs[newPD.InStart+1] = PhiInput{Pred: vecBlkID, Val: mapVal(inp.Val)}
			}
		}
	}
	f.Blocks[vecBlkID].TermCond = mapVal(b.TermCond)

	// 4. Run SLP vectorization on vecBlkID with proven-disjoint alias pairs.
	var mappedPairs [4]slpAliasPair
	for i, p := range pairs {
		mappedPairs[i] = slpAliasPair{
			dstBase:      mapVal(p.dstBase),
			dstOff:       p.dstOff,
			srcBase:      mapVal(p.srcBase),
			srcOff:       p.srcOff,
			width:        p.width,
			allowInPlace: p.allowInPlace,
		}
	}
	nCurNodes := len(f.Nodes)
	usesVec := SlabMake[uint16](f.TmpSlab, nCurNodes)
	posVec := SlabMakeNoZero[int32](f.TmpSlab, nCurNodes)
	for i := range posVec {
		posVec[i] = -1
	}
	vb := &f.Blocks[vecBlkID]
	for idx, nid := range vb.Nodes {
		posVec[nid] = int32(idx)
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		f.RemapNodeArgs(nd, func(arg uint16) uint16 {
			if arg != NoVal && int(arg) < nCurNodes {
				usesVec[arg]++
			}
			return arg
		})
	}
	for _, pnid := range vb.Phis {
		pd := &f.Phis[f.Nodes[pnid].Arg0]
		for k := uint16(0); k < pd.InCount; k++ {
			v := f.PhiInputs[pd.InStart+uint32(k)].Val
			if v != NoVal && int(v) < nCurNodes {
				usesVec[v]++
			}
		}
	}
	if vb.TermCond != NoVal && int(vb.TermCond) < nCurNodes {
		usesVec[vb.TermCond]++
	}
	// Account for exit Phi uses so live-out values aren't dropped.
	for _, epnid := range f.Blocks[exitID].Phis {
		epd := &f.Phis[f.Nodes[epnid].Arg0]
		for k := uint16(0); k < epd.InCount; k++ {
			inp := f.PhiInputs[epd.InStart+uint32(k)]
			if inp.Pred == bid {
				mv := mapVal(inp.Val)
				if mv != NoVal && int(mv) < nCurNodes {
					usesVec[mv]++
				}
			}
		}
	}

	if !f.slpVectorizeBlock(vecBlkID, usesVec, posVec, allowFullSIMD, mappedPairs[:len(pairs)], nil, candDeadLoads) {
		// Vectorization did not fire; leave preheader jumping directly to bid
		// so vecBlkID stays unreachable and is pruned on next ComputeRPO.
		return false
	}

	// 5. Wire exit Phis to accept values from vecBlkID.
	for _, epnid := range f.Blocks[exitID].Phis {
		if f.Nodes[epnid].Dead {
			continue
		}
		pIdx := f.Nodes[epnid].Arg0
		pd := f.Phis[pIdx]
		var fromBid uint16 = NoVal
		foundBid := false
		for k := uint16(0); k < pd.InCount; k++ {
			inp := f.PhiInputs[pd.InStart+uint32(k)]
			if inp.Pred == bid {
				fromBid = mapVal(inp.Val)
				foundBid = true
				break
			}
		}
		if foundBid {
			newStart := uint32(len(f.PhiInputs))
			for k := uint16(0); k < pd.InCount; k++ {
				f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, f.PhiInputs[pd.InStart+uint32(k)])
			}
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: vecBlkID, Val: fromBid})
			f.Phis[pIdx].InStart = newStart
			f.Phis[pIdx].InCount = pd.InCount + 1
		}
	}

	// 6. Emit compact preheader overlap check:
	//    uint32((dstStart - srcStart) - width) <=u uint32(0xFFFFFFFF - 2*width + 1)
	emitPreNode := func(nd Node) uint16 {
		nd.Block = preID
		nd.PhysReg = RegNone
		nd.HomeSlot = NoSlot
		id := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
		f.Blocks[preID].Nodes = SlabAppendOne(f.Slab, f.Blocks[preID].Nodes, id)
		return id
	}
	var condID uint16 = NoVal
	for i := 0; i < len(pairs); i++ {
		g := guards[i]
		dstStart := g.dstInit
		if g.dstOff != 0 {
			cOff := emitPreNode(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(g.dstOff)})
			dstStart = emitPreNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: dstStart, Arg1: cOff})
		}
		srcStart := g.srcInit
		if g.srcOff != 0 {
			cOff := emitPreNode(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(g.srcOff)})
			srcStart = emitPreNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: srcStart, Arg1: cOff})
		}
		diff := emitPreNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: dstStart, Arg1: srcStart})
		cW := emitPreNode(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(g.width)})
		shifted := emitPreNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: diff, Arg1: cW})
		limit := uint32(0xFFFFFFFF) - 2*g.width + 1
		cLim := emitPreNode(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(limit)})
		okID := emitPreNode(Node{Op: OpI32LeU, Typ: MtI32, Arg0: shifted, Arg1: cLim})
		if g.allowInPlace {
			eqZero := emitPreNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: diff, Arg1: NoVal})
			okID = emitPreNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: okID, Arg1: eqZero})
		}
		if condID == NoVal {
			condID = okID
		} else {
			condID = emitPreNode(Node{Op: OpI32And, Typ: MtI32, Arg0: condID, Arg1: okID})
		}
	}
	pre = &f.Blocks[preID]
	pre.Term = TermBranch
	pre.TermCond = condID
	pre.Succ0 = vecBlkID
	pre.Succ1 = bid
	return true
}
