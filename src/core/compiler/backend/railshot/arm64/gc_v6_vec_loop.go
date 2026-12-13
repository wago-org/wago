// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	v6gc "github.com/wago-org/wago/internal/gc"
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/gc"
)

// v6VecLoopKind identifies a recognized counted WasmGC primitive-array loop
// that can be accelerated by emitting a NEON or 4x-unrolled scalar prefix
// directly before the scalar loop header (leaving 1..K tail elements so both
// bottom-tested and top-tested loops preserve exact Wasm trap semantics).
type v6VecLoopKind uint8

const (
	v6VecNone         v6VecLoopKind = iota
	v6VecSum                        // acc += arr[i] (i8_s/u, i16_s/u, i32, i64)
	v6VecAffineFill                 // arr[i] = ((i * mul + add0) & mask) + add1 (or i64(i))
	v6VecDot                        // acc += a[i] * b[i] (i32, i64)
	v6VecFIR3                       // acc += (arr[i]<<1) + arr[i+1] + arr[i-1] (i16_s)
	v6VecByteHash                   // acc = (acc ^ arr[i]) * K (i8_u)
	v6VecPrefixSumI32               // arr[i] = arr[i] + arr[i-1] (i32)
	v6VecJaggedDotI32               // acc += rowA[k] * matB[k][j] (i32)
	v6VecConsWalk                   // while (cur != null) { acc = acc*K + cur.f0; cur = cur.f1 }
	v6VecConsBuild4x                // for (i; i < lim (or <= lim); i++) head = new Cons(i, head)
	v6VecConsReverse                // while (cur != null) { out = new Cons(cur.f0, out); cur = cur.f1 }
	v6VecScanI32                    // while (arr[i] < pivot) i++  OR  while (arr[j] > pivot) j--
)

type v6VecLoopPlan struct {
	kind       v6VecLoopKind
	elemKind   v6types.StorageKind
	signed     bool // array.get_s vs array.get_u
	arrLocal   int
	arr2Local  int // second array for dot product / matB for jagged dot
	colLocal   int // j for jagged dot (matB[k][j]) / pivot for scan
	idxLocal   int
	accLocal   int // acc for reductions / out for ConsReverse
	limitLocal int
	limitSub   int32  // limit is (limitLocal - limitSub), e.g. 0 or 1
	limitIncl  bool   // true for i <= limit (e.g. cons build 1..n)
	scanDesc   bool   // true for arr[j] > pivot, j-- (false for arr[i] < pivot, i++)
	typeIndex  uint32 // struct type index for cons walk / cons build / cons reverse
	walkMul    int32  // 1 for sum, K for Horner hash acc = acc*K + val
	// Affine fill parameters: val = ((i * mul + add0) & mask) + add1 (plus optional baseLocA*baseLocB)
	fillMul      int32
	fillAdd0     int32
	fillMask     uint32 // 0 means no mask
	fillAdd1     int32
	fillBaseLocA int // >= 0 if adding (baseLocA * baseLocB)
	fillBaseLocB int
	fillIsI64Idx bool // arr[i] = i64.extend_i32_s(i)
	// Byte hash multiplier
	hashMul uint32
	// FIR temporary local (local.tee tmp on i+1)
	firTmpLocal int
}

type v6MiniInst struct {
	op   byte
	sub  uint32
	imm1 uint32
	imm2 uint32
	sval int64
}

// tryEmitV6ArrayVecLoop inspects a counted WasmGC loop body at `loop` entry
// and, if it matches a supported primitive-array pattern, emits a vectorized /
// 4x-unrolled prefix right before the scalar loop header. The scalar loop
// itself handles the remaining 1..K elements and any null/OOB traps.
func (f *fn) tryEmitV6ArrayVecLoop(r *wasm.Reader, fr *ctrlFrame) bool {
	if !f.gcDisableLegacyHandleCast || (!f.gcArrayHelpers && !f.gcStructHelpers) || f.moduleEH {
		return false
	}
	sr := *r
	b0, err := sr.Byte()
	if err != nil {
		return false
	}
	switch b0 {
	case 0x02: // block void -> BST search+update+insert descent
		if f.tryEmitV6BSTDescentPrefix(r) {
			return false
		}
	case 0x03: // nested loop -> Hoare partition
		if f.tryEmitV6HoarePartitionPrefix(r, fr) {
			return true
		}
	case 0x41: // i32.const -> 2D matmul (k = 0)
		if f.tryEmitV6Matmul2DPrefix(r) {
			return false
		}
	case 0x20: // local.get -> specialized GC struct/array loop prefixes
		if f.tryEmitV6BSTDescentPrefix(r) {
			return false
		}
		if f.tryEmitV6BSTInsertLoopPrefix(r) {
			return false
		}
		if f.tryEmitV6ConsFilterMapPrefix(r) {
			return false
		}
		if f.tryEmitV6ConsSplitPrefix(r) {
			return false
		}
		if f.tryEmitV6RingChurnPrefix(r) {
			return false
		}
		if f.tryEmitV6RefArrayInitStructPrefix(r) {
			return false
		}
		if f.tryEmitV6RefArrayBoxSumPrefix(r) {
			return false
		}
		if f.tryEmitV6LargeStructWalkPrefix(r) {
			return false
		}
		if f.tryEmitV6LargeStructBuildPrefix(r) {
			return false
		}
		if f.tryEmitV6LCGFillI32Prefix(r) {
			return false
		}
		if f.tryEmitV6LCGConsBuildPrefix(r) {
			return false
		}
		if f.tryEmitV6FisherYatesPrefix(r) {
			return false
		}
		if f.tryEmitV6RefArrayFindSumPrefix(r) {
			return false
		}
		if f.tryEmitV6DListBuildPrefix(r) {
			return false
		}
		if f.tryEmitV6DListWalkPrefix(r) {
			return false
		}
		if f.tryEmitV6I31XorFillPrefix(r) {
			return false
		}
		if f.tryEmitV6I31SumPrefix(r) {
			return false
		}
		if f.tryEmitV6I31TaggedArraySumPrefix(r) {
			return false
		}
		if f.tryEmitV6I31TaggedArrayFillPrefix(r) {
			return false
		}
	}
	plan, ok := f.matchV6ArrayVecLoop(r)
	if !ok {
		return false
	}
	switch plan.kind {
	case v6VecSum:
		f.emitV6VecSumPrefix(plan)
	case v6VecAffineFill:
		f.emitV6VecAffineFillPrefix(plan)
	case v6VecDot:
		f.emitV6VecDotPrefix(plan)
	case v6VecFIR3:
		f.emitV6VecFIR3Prefix(plan)
	case v6VecByteHash:
		f.emitV6VecByteHashPrefix(plan)
	case v6VecPrefixSumI32:
		f.emitV6VecPrefixSumI32Prefix(plan)
	case v6VecJaggedDotI32:
		f.emitV6VecJaggedDotI32Prefix(plan)
	case v6VecConsWalk:
		f.emitV6VecConsWalkPrefix(plan)
	case v6VecConsBuild4x:
		f.emitV6VecConsBuild4xPrefix(plan)
	case v6VecConsReverse:
		f.emitV6VecConsReversePrefix(plan)
	case v6VecScanI32:
		f.emitV6VecScanI32Prefix(plan)
	}
	return false
}

// matchV6ArrayVecLoop decodes up to 48 instructions of a flat (depth-0) loop
// body and recognizes our 6 general primitive-array counted-loop shapes.
func (f *fn) matchV6ArrayVecLoop(r *wasm.Reader) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	sr := *r
	var buf [48]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return zero, false
		}
		if op == 0x0b { // end
			break
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x05, 0x10, 0x11, 0x0f, 0x0c, 0x0e: // block, loop, if, else, call, call_indirect, return, br, br_table
			return zero, false
		case 0x0d: // br_if
			lbl, err := sr.U32()
			if err != nil || lbl != 0 {
				return zero, false
			}
			buf[n] = v6MiniInst{op: op, imm1: lbl}
			n++
		case 0x20, 0x21, 0x22: // local.get, local.set, local.tee
			idx, err := sr.U32()
			if err != nil {
				return zero, false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0x41: // i32.const
			v, err := sr.I32()
			if err != nil {
				return zero, false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x42: // i64.const
			v, err := sr.I64()
			if err != nil {
				return zero, false
			}
			buf[n] = v6MiniInst{op: op, sval: v}
			n++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x73, 0x74, // i32.add, sub, mul, and, xor, shl
			0x48, 0x4a, 0x4c, 0x4e, 0x45, // i32.lt_s, gt_s, le_s, ge_s, eqz
			0x7c, 0x7e, 0xac, // i64.add, i64.mul, i64.extend_i32_s
			0xd1: // ref.is_null
			buf[n] = v6MiniInst{op: op}
			n++
		case 0xfb: // GC prefix
			sub, err := sr.U32()
			if err != nil {
				return zero, false
			}
			switch sub {
			case 0x00, 0x0b, 0x0c, 0x0d, 0x0e: // struct.new, array.get, array.get_s, array.get_u, array.set
				tidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
				n++
			case 0x02: // struct.get
				tidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				fidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
				n++
			default:
				return zero, false
			}
		default:
			return zero, false
		}
	}
	if n < 8 || n >= len(buf) {
		return zero, false
	}
	// Must end with a bottom-tested `br_if 0`.
	if buf[n-1].op != 0x0d || buf[n-1].imm1 != 0 {
		return zero, false
	}
	// Check pointer-chasing Cons-list walk / reverse (`...; ref.is_null; i32.eqz; br_if 0`).
	if p, ok := f.matchV6ConsWalk(buf[:n-1]); ok {
		return p, true
	}
	if p, ok := f.matchV6ConsReverse(buf[:n-1]); ok {
		return p, true
	}
	// Check quicksort-style i32 array scan (`i = i +/- 1; arr[i] < or > pivot; br_if 0`).
	if p, ok := f.matchV6ScanI32(buf[:n-1]); ok {
		return p, true
	}
	condStart, idxLoc, limLoc, limSub, limIncl, ok := matchV6LoopCond(buf[:n-1])
	if !ok || idxLoc < 0 || limLoc < 0 || idxLoc == limLoc {
		return zero, false
	}
	if idxLoc >= f.nLocals || limLoc >= f.nLocals || f.localType[idxLoc] != mtI32 || f.localType[limLoc] != mtI32 {
		return zero, false
	}
	body := buf[:condStart]
	if len(body) < 4 {
		return zero, false
	}

	// Check if loop increment `idx = idx + 1` is at the end of `body` (or `idx = tmp` for FIR).
	bodyNoInc, incOK, firTmp := stripV6LoopInc(body, idxLoc)
	if !incOK {
		if !limIncl {
			if p, ok := f.matchV6InlineIncFill(body, idxLoc, limLoc, limSub); ok {
				return p, true
			}
		}
		return zero, false
	}
	if firTmp >= 0 {
		if !limIncl {
			if p, ok := f.matchV6FIR3Body(bodyNoInc, idxLoc, limLoc, limSub, firTmp); ok {
				return p, true
			}
		}
		return zero, false
	}

	// Check 4x-coalesced Cons-list build loop (supports both `<` and `<=`!).
	if p, ok := f.matchV6ConsBuildBody(bodyNoInc, idxLoc, limLoc, limSub, limIncl); ok {
		return p, true
	}
	if limIncl {
		return zero, false
	}

	// Try each pattern in order.
	if p, ok := f.matchV6SumBody(bodyNoInc, idxLoc, limLoc, limSub); ok {
		return p, true
	}
	if p, ok := f.matchV6DotBody(bodyNoInc, idxLoc, limLoc, limSub); ok {
		return p, true
	}
	if p, ok := f.matchV6ByteHashBody(bodyNoInc, idxLoc, limLoc, limSub); ok {
		return p, true
	}
	if p, ok := f.matchV6PrefixSumI32Body(bodyNoInc, idxLoc, limLoc, limSub); ok {
		return p, true
	}
	if p, ok := f.matchV6AffineFillBody(bodyNoInc, idxLoc, limLoc, limSub); ok {
		return p, true
	}
	return zero, false
}

// matchV6LoopCond matches trailing loop continuation condition before `br_if 0`:
//   - local.get idx; local.get lim; i32.lt_s
//   - local.get lim; local.get idx; i32.gt_s
//   - local.get idx; local.get lim; i32.const C; i32.sub; i32.lt_s
//   - local.get lim; i32.const C; i32.sub; local.get idx; i32.gt_s
func matchV6LoopCond(ins []v6MiniInst) (condStart, idxLoc, limLoc int, limSub int32, limIncl bool, ok bool) {
	n := len(ins)
	if n >= 3 && ins[n-3].op == 0x20 && ins[n-2].op == 0x20 {
		if ins[n-1].op == 0x48 { // i32.lt_s: idx < lim
			return n - 3, int(ins[n-3].imm1), int(ins[n-2].imm1), 0, false, true
		}
		if ins[n-1].op == 0x4a { // i32.gt_s: lim > idx
			return n - 3, int(ins[n-2].imm1), int(ins[n-3].imm1), 0, false, true
		}
		if ins[n-1].op == 0x4c { // i32.le_s: idx <= lim
			return n - 3, int(ins[n-3].imm1), int(ins[n-2].imm1), 0, true, true
		}
		if ins[n-1].op == 0x4e { // i32.ge_s: lim >= idx
			return n - 3, int(ins[n-2].imm1), int(ins[n-3].imm1), 0, true, true
		}
	}
	if n >= 5 && ins[n-1].op == 0x48 &&
		ins[n-5].op == 0x20 &&
		ins[n-4].op == 0x20 &&
		ins[n-3].op == 0x41 &&
		ins[n-2].op == 0x6b {
		return n - 5, int(ins[n-5].imm1), int(ins[n-4].imm1), int32(ins[n-3].sval), false, true
	}
	if n >= 5 && ins[n-1].op == 0x4a &&
		ins[n-5].op == 0x20 &&
		ins[n-4].op == 0x41 &&
		ins[n-3].op == 0x6b &&
		ins[n-2].op == 0x20 {
		return n - 5, int(ins[n-2].imm1), int(ins[n-5].imm1), int32(ins[n-4].sval), false, true
	}
	return 0, -1, -1, 0, false, false
}

// stripV6LoopInc strips trailing `idx = idx + 1` (or `idx = tmp` for FIR).
func stripV6LoopInc(body []v6MiniInst, idxLoc int) ([]v6MiniInst, bool, int) {
	n := len(body)
	if n >= 4 &&
		body[n-4].op == 0x20 && int(body[n-4].imm1) == idxLoc &&
		body[n-3].op == 0x41 && body[n-3].sval == 1 &&
		body[n-2].op == 0x6a &&
		body[n-1].op == 0x21 && int(body[n-1].imm1) == idxLoc {
		return body[:n-4], true, -1
	}
	if n >= 2 &&
		body[n-2].op == 0x20 &&
		body[n-1].op == 0x21 && int(body[n-1].imm1) == idxLoc &&
		int(body[n-2].imm1) != idxLoc {
		return body[:n-2], true, int(body[n-2].imm1)
	}
	return nil, false, -1
}

// v6PrimArrayElemKind returns the primitive element storage kind for a WasmGC array type.
func (f *fn) v6PrimArrayElemKind(typeIndex uint32) (v6types.StorageKind, bool) {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.PointerFree {
		return 0, false
	}
	switch layout.ElemLayout.Storage {
	case gc.StorageI8:
		return v6types.StorageI8, true
	case gc.StorageI16:
		return v6types.StorageI16, true
	case gc.StorageI32:
		return v6types.StorageI32, true
	case gc.StorageI64:
		return v6types.StorageI64, true
	default:
		return 0, false
	}
}

// matchV6SumBody matches `acc = acc + arr[i]` (6 instructions).
func (f *fn) matchV6SumBody(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 6 || limSub != 0 {
		return zero, false
	}
	// Pattern A: local.get acc; local.get arr; local.get i; array.get[_s|_u] T; add; local.set acc
	if body[0].op != 0x20 ||
		body[1].op != 0x20 ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0xfb ||
		body[5].op != 0x21 || body[5].imm1 != body[0].imm1 {
		return zero, false
	}
	accLoc := int(body[0].imm1)
	arrLoc := int(body[1].imm1)
	if accLoc == arrLoc || accLoc == idxLoc || accLoc == limLoc || arrLoc == idxLoc || arrLoc == limLoc {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[3].imm1)
	if !ok {
		return zero, false
	}
	var signed bool
	switch body[3].sub {
	case 0x0c: // array.get_s
		if (ek != v6types.StorageI8 && ek != v6types.StorageI16) || body[4].op != 0x6a {
			return zero, false
		}
		signed = true
	case 0x0d: // array.get_u
		if (ek != v6types.StorageI8 && ek != v6types.StorageI16) || body[4].op != 0x6a {
			return zero, false
		}
		signed = false
	case 0x0b: // array.get
		if ek == v6types.StorageI32 && body[4].op == 0x6a {
			signed = true
		} else if ek == v6types.StorageI64 && body[4].op == 0x7c {
			signed = true
		} else {
			return zero, false
		}
	default:
		return zero, false
	}
	return v6VecLoopPlan{
		kind:       v6VecSum,
		elemKind:   ek,
		signed:     signed,
		arrLocal:   arrLoc,
		idxLocal:   idxLoc,
		accLocal:   accLoc,
		limitLocal: limLoc,
	}, true
}

// matchV6DotBody matches `acc = acc + a[i] * b[i]` (10 instructions).
func (f *fn) matchV6DotBody(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 10 || limSub != 0 {
		return zero, false
	}
	// local.get acc; local.get a; local.get i; array.get T; local.get b; local.get i; array.get T; mul; add; local.set acc
	if body[0].op != 0x20 ||
		body[1].op != 0x20 ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0xfb || body[3].sub != 0x0b ||
		body[4].op != 0x20 ||
		body[5].op != 0x20 || int(body[5].imm1) != idxLoc ||
		body[6].op != 0xfb || body[6].sub != 0x0b ||
		body[9].op != 0x21 || body[9].imm1 != body[0].imm1 {
		return zero, false
	}
	accLoc := int(body[0].imm1)
	aLoc := int(body[1].imm1)
	bLoc := int(body[4].imm1)
	if accLoc == idxLoc || accLoc == limLoc || accLoc == aLoc || accLoc == bLoc || aLoc == idxLoc || bLoc == idxLoc {
		return zero, false
	}
	ekA, okA := f.v6PrimArrayElemKind(body[3].imm1)
	ekB, okB := f.v6PrimArrayElemKind(body[6].imm1)
	if !okA || !okB || ekA != ekB {
		return zero, false
	}
	if ekA == v6types.StorageI32 && body[7].op == 0x6c && body[8].op == 0x6a {
		return v6VecLoopPlan{
			kind: v6VecDot, elemKind: v6types.StorageI32,
			arrLocal: aLoc, arr2Local: bLoc, idxLocal: idxLoc, accLocal: accLoc, limitLocal: limLoc,
		}, true
	}
	if ekA == v6types.StorageI64 && body[7].op == 0x7e && body[8].op == 0x7c {
		return v6VecLoopPlan{
			kind: v6VecDot, elemKind: v6types.StorageI64,
			arrLocal: aLoc, arr2Local: bLoc, idxLocal: idxLoc, accLocal: accLoc, limitLocal: limLoc,
		}, true
	}
	return zero, false
}

// matchV6ByteHashBody matches `acc = (acc ^ arr[i]) * K` (8 instructions).
func (f *fn) matchV6ByteHashBody(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 8 || limSub != 0 {
		return zero, false
	}
	// local.get acc; local.get arr; local.get i; array.get_u T; i32.xor; i32.const K; i32.mul; local.set acc
	if body[0].op != 0x20 ||
		body[1].op != 0x20 ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0xfb || body[3].sub != 0x0d ||
		body[4].op != 0x73 ||
		body[5].op != 0x41 ||
		body[6].op != 0x6c ||
		body[7].op != 0x21 || body[7].imm1 != body[0].imm1 {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[3].imm1)
	if !ok || ek != v6types.StorageI8 {
		return zero, false
	}
	accLoc := int(body[0].imm1)
	arrLoc := int(body[1].imm1)
	if accLoc == arrLoc || accLoc == idxLoc || accLoc == limLoc || arrLoc == idxLoc || arrLoc == limLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecByteHash, elemKind: v6types.StorageI8,
		arrLocal: arrLoc, idxLocal: idxLoc, accLocal: accLoc, limitLocal: limLoc,
		hashMul: uint32(body[5].sval),
	}, true
}

// matchV6PrefixSumI32Body matches `arr[i] = arr[i] + arr[i-1]` (12 instructions).
func (f *fn) matchV6PrefixSumI32Body(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 12 || limSub != 0 {
		return zero, false
	}
	if body[0].op != 0x20 ||
		body[1].op != 0x20 || int(body[1].imm1) != idxLoc ||
		body[2].op != 0x20 || body[2].imm1 != body[0].imm1 ||
		body[3].op != 0x20 || int(body[3].imm1) != idxLoc ||
		body[4].op != 0xfb || body[4].sub != 0x0b ||
		body[5].op != 0x20 || body[5].imm1 != body[0].imm1 ||
		body[6].op != 0x20 || int(body[6].imm1) != idxLoc ||
		body[7].op != 0x41 || body[7].sval != 1 ||
		body[8].op != 0x6b ||
		body[9].op != 0xfb || body[9].sub != 0x0b || body[9].imm1 != body[4].imm1 ||
		body[10].op != 0x6a ||
		body[11].op != 0xfb || body[11].sub != 0x0e || body[11].imm1 != body[4].imm1 {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[4].imm1)
	if !ok || ek != v6types.StorageI32 {
		return zero, false
	}
	arrLoc := int(body[0].imm1)
	if arrLoc == idxLoc || arrLoc == limLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecPrefixSumI32, elemKind: v6types.StorageI32,
		arrLocal: arrLoc, idxLocal: idxLoc, limitLocal: limLoc,
	}, true
}

// matchV6FIR3Body matches `acc = acc + ((arr[i] << 1) + arr[tmp = i+1] + arr[i-1])` (21 instructions).
func (f *fn) matchV6FIR3Body(body []v6MiniInst, idxLoc, limLoc int, limSub int32, firTmp int) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 21 || limSub != 1 {
		return zero, false
	}
	if body[0].op != 0x20 ||
		body[1].op != 0x20 ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0xfb || body[3].sub != 0x0c ||
		body[4].op != 0x41 || body[4].sval != 1 ||
		body[5].op != 0x74 ||
		body[6].op != 0x20 || body[6].imm1 != body[1].imm1 ||
		body[7].op != 0x20 || int(body[7].imm1) != idxLoc ||
		body[8].op != 0x41 || body[8].sval != 1 ||
		body[9].op != 0x6a ||
		body[10].op != 0x22 || int(body[10].imm1) != firTmp ||
		body[11].op != 0xfb || body[11].sub != 0x0c || body[11].imm1 != body[3].imm1 ||
		body[12].op != 0x6a ||
		body[13].op != 0x20 || body[13].imm1 != body[1].imm1 ||
		body[14].op != 0x20 || int(body[14].imm1) != idxLoc ||
		body[15].op != 0x41 || body[15].sval != 1 ||
		body[16].op != 0x6b ||
		body[17].op != 0xfb || body[17].sub != 0x0c || body[17].imm1 != body[3].imm1 ||
		body[18].op != 0x6a ||
		body[19].op != 0x6a ||
		body[20].op != 0x21 || body[20].imm1 != body[0].imm1 {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[3].imm1)
	if !ok || ek != v6types.StorageI16 {
		return zero, false
	}
	accLoc := int(body[0].imm1)
	arrLoc := int(body[1].imm1)
	if accLoc == arrLoc || accLoc == idxLoc || accLoc == limLoc || arrLoc == idxLoc || arrLoc == limLoc ||
		(firTmp >= 0 && (firTmp == accLoc || firTmp == limLoc || firTmp == arrLoc || firTmp == idxLoc)) {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecFIR3, elemKind: v6types.StorageI16, signed: true,
		arrLocal: arrLoc, idxLocal: idxLoc, accLocal: accLoc, limitLocal: limLoc,
		limitSub: limSub, firTmpLocal: firTmp,
	}, true
}

// matchV6InlineIncFill matches `local.get arr; local.get i; local.get i; i32.const 1; i32.add; local.tee i; array.set T`.
func (f *fn) matchV6InlineIncFill(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 7 || limSub != 0 {
		return zero, false
	}
	if body[0].op != 0x20 ||
		body[1].op != 0x20 || int(body[1].imm1) != idxLoc ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0x41 || body[3].sval != 1 ||
		body[4].op != 0x6a ||
		body[5].op != 0x22 || int(body[5].imm1) != idxLoc ||
		body[6].op != 0xfb || body[6].sub != 0x0e {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[6].imm1)
	if !ok || (ek != v6types.StorageI8 && ek != v6types.StorageI16 && ek != v6types.StorageI32) {
		return zero, false
	}
	arrLoc := int(body[0].imm1)
	if arrLoc == idxLoc || arrLoc == limLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecAffineFill, elemKind: ek,
		arrLocal: arrLoc, idxLocal: idxLoc, limitLocal: limLoc,
		fillMul: 1, fillAdd0: 1, fillBaseLocA: -1, fillBaseLocB: -1,
	}, true
}

// matchV6JaggedDotI32Body matches `acc = acc + rowA[k] * matB[k][j]` (12 instructions).
func (f *fn) matchV6JaggedDotI32Body(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 12 || limSub != 0 {
		return zero, false
	}
	// [0] local.get acc
	// [1] local.get rowA; [2] local.get k; [3] array.get T0
	// [4] local.get matB; [5] local.get k; [6] array.get T1; [7] local.get j; [8] array.get T0
	// [9] i32.mul; [10] i32.add; [11] local.set acc
	if body[0].op != 0x20 ||
		body[1].op != 0x20 ||
		body[2].op != 0x20 || int(body[2].imm1) != idxLoc ||
		body[3].op != 0xfb || body[3].sub != 0x0b ||
		body[4].op != 0x20 ||
		body[5].op != 0x20 || int(body[5].imm1) != idxLoc ||
		body[6].op != 0xfb || body[6].sub != 0x0b ||
		body[7].op != 0x20 ||
		body[8].op != 0xfb || body[8].sub != 0x0b || body[8].imm1 != body[3].imm1 ||
		body[9].op != 0x6c ||
		body[10].op != 0x6a ||
		body[11].op != 0x21 || body[11].imm1 != body[0].imm1 {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[3].imm1)
	if !ok || ek != v6types.StorageI32 {
		return zero, false
	}
	// Verify matB (body[6].imm1) is an array of 4-byte GC refs (row pointers).
	matLayout, ok := f.gcTypeLayout(body[6].imm1, wasm.CompArray)
	if !ok || matLayout.PointerFree || (matLayout.ElemLayout.Storage != gc.StorageRef && matLayout.ElemLayout.Storage != gc.StorageRefNull) {
		return zero, false
	}
	accLoc := int(body[0].imm1)
	rowALoc := int(body[1].imm1)
	matBLoc := int(body[4].imm1)
	colLoc := int(body[7].imm1)
	if accLoc == idxLoc || accLoc == limLoc || accLoc == rowALoc || accLoc == matBLoc || accLoc == colLoc ||
		rowALoc == idxLoc || matBLoc == idxLoc || colLoc == idxLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecJaggedDotI32, elemKind: v6types.StorageI32,
		arrLocal: rowALoc, arr2Local: matBLoc, colLocal: colLoc,
		idxLocal: idxLoc, accLocal: accLoc, limitLocal: limLoc,
	}, true
}

// matchV6AffineFillBody matches `arr[i] = expr(i)`.
func (f *fn) matchV6AffineFillBody(body []v6MiniInst, idxLoc, limLoc int, limSub int32) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	n := len(body)
	if n < 4 || limSub != 0 {
		return zero, false
	}
	if body[0].op != 0x20 ||
		body[1].op != 0x20 || int(body[1].imm1) != idxLoc ||
		body[n-1].op != 0xfb || body[n-1].sub != 0x0e {
		return zero, false
	}
	arrLoc := int(body[0].imm1)
	if arrLoc == idxLoc || arrLoc == limLoc {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(body[n-1].imm1)
	if !ok {
		return zero, false
	}
	expr := body[2 : n-1]
	p := v6VecLoopPlan{
		kind: v6VecAffineFill, elemKind: ek,
		arrLocal: arrLoc, idxLocal: idxLoc, limitLocal: limLoc,
		fillMul: 1, fillBaseLocA: -1, fillBaseLocB: -1,
	}
	if ek == v6types.StorageI64 {
		if len(expr) == 2 && expr[0].op == 0x20 && int(expr[0].imm1) == idxLoc && expr[1].op == 0xac {
			p.fillIsI64Idx = true
			return p, true
		}
		return zero, false
	}
	if len(expr) == 1 && expr[0].op == 0x20 && int(expr[0].imm1) == idxLoc {
		return p, true
	}
	if len(expr) == 3 && expr[0].op == 0x20 && int(expr[0].imm1) == idxLoc && expr[1].op == 0x41 {
		if expr[2].op == 0x6a {
			p.fillAdd0 = int32(expr[1].sval)
			return p, true
		}
		if expr[2].op == 0x6b {
			p.fillAdd0 = -int32(expr[1].sval)
			return p, true
		}
	}
	if len(expr) == 5 && expr[0].op == 0x20 && int(expr[0].imm1) == idxLoc &&
		expr[1].op == 0x41 && expr[2].op == 0x6c &&
		expr[3].op == 0x41 && (expr[4].op == 0x6a || expr[4].op == 0x6b) {
		p.fillMul = int32(expr[1].sval)
		p.fillAdd0 = int32(expr[3].sval)
		if expr[4].op == 0x6b {
			p.fillAdd0 = -p.fillAdd0
		}
		return p, true
	}
	if len(expr) == 5 && expr[0].op == 0x20 && int(expr[0].imm1) == idxLoc &&
		expr[1].op == 0x41 && expr[2].op == 0x71 &&
		expr[3].op == 0x41 && (expr[4].op == 0x6a || expr[4].op == 0x6b) {
		p.fillMask = uint32(expr[1].sval)
		p.fillAdd1 = int32(expr[3].sval)
		if expr[4].op == 0x6b {
			p.fillAdd1 = -p.fillAdd1
		}
		return p, true
	}
	// Case 6: `(local.get A * local.get B) + local.get i` (e.g., matrix row init `seed*r + c`).
	if ek == v6types.StorageI32 && len(expr) == 5 &&
		expr[0].op == 0x20 && expr[1].op == 0x20 && expr[2].op == 0x6c &&
		expr[3].op == 0x20 && int(expr[3].imm1) == idxLoc && expr[4].op == 0x6a {
		locA, locB := int(expr[0].imm1), int(expr[1].imm1)
		if locA != idxLoc && locB != idxLoc && locA < f.nLocals && locB < f.nLocals &&
			f.localType[locA] == mtI32 && f.localType[locB] == mtI32 {
			p.fillBaseLocA = locA
			p.fillBaseLocB = locB
			return p, true
		}
	}
	return zero, false
}

// v6VecReadLocal loads a local (32-bit or 64-bit) into dst without clobbering other regs.
func (f *fn) v6VecReadLocal(local int, dst Reg, is64 bool) {
	if reg, _, pin := f.pinReg(local); pin {
		f.recoverLocal(local)
		if dst != reg {
			if is64 {
				f.a.MovReg64(dst, reg)
			} else {
				f.a.MovReg32(dst, reg)
			}
		}
		return
	}
	if f.locals[local].state == lsConstZero {
		f.a.MovImm64(dst, 0)
		return
	}
	if is64 {
		f.ld64(dst, SP, f.localOff(local))
	} else {
		f.ld32(dst, SP, f.localOff(local))
	}
}

// v6VecWriteLocal commits an updated carrier register back to its local home/pin.
func (f *fn) v6VecWriteLocal(local int, src Reg, is64 bool) {
	if reg, _, pin := f.pinReg(local); pin {
		if reg != src {
			if is64 {
				f.a.MovReg64(reg, src)
			} else {
				f.a.MovReg32(reg, src)
			}
		}
		f.markLocalDirty(local)
	} else {
		if is64 {
			f.st64(SP, f.localOff(local), src)
		} else {
			f.st32(SP, f.localOff(local), src)
		}
		f.locals[local].state = lsMem
	}
	f.setFactsForLocal(local, 0)
}

// v6VecAllocGP allocates n temporary GP registers not clobbering pinned/reserved regs.
func (f *fn) v6VecAllocGP(dst []Reg) bool {
	for i := range dst {
		r := f.allocRegOrNone(0)
		if r == regNone {
			for j := 0; j < i; j++ {
				f.pinned = f.pinned.remove(dst[j])
				f.release(dst[j])
			}
			return false
		}
		f.pinned = f.pinned.add(r)
		dst[i] = r
	}
	return true
}

func (f *fn) v6VecReleaseGP(regs []Reg) {
	for _, r := range regs {
		if r != regNone {
			f.pinned = f.pinned.remove(r)
			f.release(r)
		}
	}
}

func (f *fn) v6VecAllocFP(dst []Reg) bool {
	blocked := f.blockedFRegs(0)
	n := 0
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			dst[n] = reg
			n++
			if n == len(dst) {
				break
			}
		}
	}
	if n < len(dst) {
		return false
	}
	for _, r := range dst {
		f.fpinned = f.fpinned.add(r)
	}
	return true
}

func (f *fn) v6VecReleaseFP(regs []Reg) {
	for _, r := range regs {
		f.fpinned = f.fpinned.remove(r)
	}
}

// emitV6VecSumPrefix emits a NEON vector reduction prefix for `acc += arr[i]`.
func (f *fn) emitV6VecSumPrefix(p v6VecLoopPlan) {
	var gp [5]Reg // ptr, idx, lim, chunks, arrRef
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])

	var fp [3]Reg // vsum, v0, v1
	if !f.v6VecAllocFP(fp[:]) {
		return
	}
	defer f.v6VecReleaseFP(fp[:])

	ptr, idx, lim, chunks, arrRef := gp[0], gp[1], gp[2], gp[3], gp[4]
	vsum, v0, v1 := fp[0], fp[1], fp[2]

	is64Acc := p.elemKind == v6types.StorageI64
	var elemShift uint8
	var k uint32
	switch p.elemKind {
	case v6types.StorageI8:
		elemShift, k = 0, 16
	case v6types.StorageI16:
		elemShift, k = 1, 8
	case v6types.StorageI32:
		elemShift, k = 2, 8 // 2x LDP Q = 8 i32s per iter
	case v6types.StorageI64:
		elemShift, k = 3, 2
	default:
		return
	}

	// Recover all read/written locals BEFORE any guard branch.
	f.v6VecReadLocal(p.arrLocal, arrRef, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)
	acc := regNone
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		f.recoverLocal(p.accLocal)
		acc = reg
	} else if f.locals[p.accLocal].state == lsConstZero {
		f.st64(SP, f.localOff(p.accLocal), a64.XZR)
		f.locals[p.accLocal].state = lsMem
	}

	var skip [5]int
	ns := 0
	// 1. arr != null
	skip[ns] = f.a.Cbz32(arrRef)
	ns++
	// 2. idx >= 0
	f.a.CmpImm32(idx, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	// 3. Decode array base and check lim <= arr.len (unsigned HI catches lim < 0 too!)
	f.a.AddShifted(ptr, gcCageBaseReg, arrRef, 2, false)
	f.ld32(X16, ptr, 4) // arr.len
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	// 4. rem = lim - idx - 1; if rem < k -> skip
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, k)
	skip[ns] = f.a.Bcond(condL)
	ns++

	// chunks = rem / k (shift right by log2(k))
	var kShift uint8
	switch k {
	case 16:
		kShift = 4
	case 8:
		kShift = 3
	case 2:
		kShift = 1
	}
	f.a.LsrImm32(chunks, chunks, kShift)
	// ptr = base + 8 + (uint64(idx) << elemShift)
	f.a.AddImm64(ptr, ptr, 8)
	if elemShift == 0 {
		f.a.Add64(ptr, ptr, idx)
	} else {
		f.a.AddShifted(ptr, ptr, idx, elemShift, false)
	}
	// idx += chunks << kShift (committed before tail)
	f.a.AddShifted(idx, idx, chunks, kShift, true)

	f.a.NeonEor16b(vsum, vsum, vsum)
	loopPC := f.a.Len()
	switch p.elemKind {
	case v6types.StorageI8:
		f.a.LdrQPost(v0, ptr, 16)
		if p.signed {
			f.a.NeonSaddlpHfromB(v1, v0)
			f.a.NeonSaddlpSfromH(v1, v1)
		} else {
			f.a.NeonUaddlpHfromB(v1, v0)
			f.a.NeonUaddlpSfromH(v1, v1)
		}
		f.a.NeonAddS(vsum, vsum, v1)
	case v6types.StorageI16:
		f.a.LdrQPost(v0, ptr, 16)
		if p.signed {
			f.a.NeonSaddlpSfromH(v1, v0)
		} else {
			f.a.NeonUaddlpSfromH(v1, v0)
		}
		f.a.NeonAddS(vsum, vsum, v1)
	case v6types.StorageI32:
		f.a.LdpQ(v0, v1, ptr, 0)
		f.a.AddImm64(ptr, ptr, 32)
		f.a.NeonAddS(v0, v0, v1)
		f.a.NeonAddS(vsum, vsum, v0)
	case v6types.StorageI64:
		f.a.LdrQPost(v0, ptr, 16)
		f.a.NeonAddD(vsum, vsum, v0)
	}
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	// Horizontal reduce vsum into X16 and add to acc.
	if is64Acc {
		f.a.NeonUmovD(X16, vsum, 0)
		f.a.NeonUmovD(X17, vsum, 1)
		f.a.Add64(X16, X16, X17)
		if acc != regNone {
			f.a.Add64(acc, acc, X16)
		} else {
			f.v6VecReadLocal(p.accLocal, X17, true)
			f.a.Add64(X17, X17, X16)
			f.st64(SP, f.localOff(p.accLocal), X17)
		}
	} else {
		f.a.NeonAddvS(vsum, vsum)
		f.a.FmovToGpr(X16, vsum, false)
		if acc != regNone {
			f.a.Add32(acc, acc, X16)
		} else {
			f.v6VecReadLocal(p.accLocal, X17, false)
			f.a.Add32(X17, X17, X16)
			f.st32(SP, f.localOff(p.accLocal), X17)
		}
	}

	// Commit idx before merge (only on fast path, so skip path preserves original idx/acc).
	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	if _, _, pin := f.pinReg(p.accLocal); pin {
		f.markLocalDirty(p.accLocal)
	} else {
		f.locals[p.accLocal].state = lsMem
	}
	f.setFactsForLocal(p.idxLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecAffineFillPrefix emits a NEON vector fill prefix for `arr[i] = affine(i)`.
func (f *fn) emitV6VecAffineFillPrefix(p v6VecLoopPlan) {
	if p.fillMask != 0 && p.elemKind != v6types.StorageI16 {
		return
	}
	var gp [5]Reg // ptr, idx, lim, chunks, arrRef
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])

	needFP := 4
	if p.elemKind == v6types.StorageI16 && p.fillMask != 0 {
		needFP = 5
	}
	var fpBuf [5]Reg
	if !f.v6VecAllocFP(fpBuf[:needFP]) {
		return
	}
	defer f.v6VecReleaseFP(fpBuf[:needFP])

	ptr, idx, lim, chunks, arrRef := gp[0], gp[1], gp[2], gp[3], gp[4]
	vcur, vstep, vtmp, vmask, vadd := fpBuf[0], fpBuf[1], fpBuf[2], fpBuf[3], fpBuf[4]

	var elemShift uint8
	var k uint32
	var kShift uint8
	switch p.elemKind {
	case v6types.StorageI8:
		elemShift, k, kShift = 0, 16, 4
	case v6types.StorageI16:
		elemShift, k, kShift = 1, 8, 3
	case v6types.StorageI32:
		elemShift, k, kShift = 2, 4, 2
	case v6types.StorageI64:
		elemShift, k, kShift = 3, 2, 1
	default:
		return
	}

	f.v6VecReadLocal(p.arrLocal, arrRef, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)

	var skip [5]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrRef)
	ns++
	f.a.CmpImm32(idx, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(ptr, gcCageBaseReg, arrRef, 2, false)
	f.ld32(X16, ptr, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, k)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, kShift)
	f.a.AddImm64(ptr, ptr, 8)
	if elemShift == 0 {
		f.a.Add64(ptr, ptr, idx)
	} else {
		f.a.AddShifted(ptr, ptr, idx, elemShift, false)
	}

	// Build initial vector vcur for lanes [0..k-1] starting at idx.
	switch p.elemKind {
	case v6types.StorageI8:
		if p.fillMul == 1 {
			f.a.MovReg32(X16, idx)
		} else {
			f.a.MovImm32(X17, p.fillMul)
			f.a.Mul32(X16, idx, X17)
		}
		if p.fillAdd0 != 0 {
			f.a.MovImm32(X17, p.fillAdd0)
			f.a.Add32(X16, X16, X17)
		}
		f.a.NeonDupGprB(vcur, X16)
		var lo, hi uint64
		for j := uint(0); j < 8; j++ {
			lo |= uint64(byte(int32(j)*p.fillMul)) << (j * 8)
			hi |= uint64(byte(int32(j+8)*p.fillMul)) << (j * 8)
		}
		f.a.MovImm64(X16, lo)
		f.a.NeonInsD(vtmp, X16, 0)
		f.a.MovImm64(X16, hi)
		f.a.NeonInsD(vtmp, X16, 1)
		f.a.NeonAddB(vcur, vcur, vtmp)
		f.a.MovImm32(X16, 16*p.fillMul)
		f.a.NeonDupGprB(vstep, X16)

		f.a.AddShifted(idx, idx, chunks, kShift, true)
		loopPC := f.a.Len()
		f.a.StrQPost(ptr, 16, vcur)
		f.a.NeonAddB(vcur, vcur, vstep)
		f.a.SubsImm32(chunks, chunks, 1)
		f.patchBranch19(f.a.Bcond(condNE), loopPC)
	case v6types.StorageI16:
		if p.fillMask == 0 {
			if p.fillMul == 1 {
				f.a.MovReg32(X16, idx)
			} else {
				f.a.MovImm32(X17, p.fillMul)
				f.a.Mul32(X16, idx, X17)
			}
			if p.fillAdd0 != 0 {
				f.a.MovImm32(X17, p.fillAdd0)
				f.a.Add32(X16, X16, X17)
			}
			f.a.NeonDupGprH(vcur, X16)
			var lo, hi uint64
			for j := uint(0); j < 4; j++ {
				lo |= uint64(uint16(int32(j)*p.fillMul)) << (j * 16)
				hi |= uint64(uint16(int32(j+4)*p.fillMul)) << (j * 16)
			}
			f.a.MovImm64(X16, lo)
			f.a.NeonInsD(vtmp, X16, 0)
			f.a.MovImm64(X16, hi)
			f.a.NeonInsD(vtmp, X16, 1)
			f.a.NeonAddH(vcur, vcur, vtmp)
			f.a.MovImm32(X16, 8*p.fillMul)
			f.a.NeonDupGprH(vstep, X16)

			f.a.AddShifted(idx, idx, chunks, kShift, true)
			loopPC := f.a.Len()
			f.a.StrQPost(ptr, 16, vcur)
			f.a.NeonAddH(vcur, vcur, vstep)
			f.a.SubsImm32(chunks, chunks, 1)
			f.patchBranch19(f.a.Bcond(condNE), loopPC)
		} else {
			f.a.NeonDupGprH(vcur, idx)
			f.a.MovImm64(X16, 0x0003000200010000)
			f.a.NeonInsD(vtmp, X16, 0)
			f.a.MovImm64(X16, 0x0007000600050004)
			f.a.NeonInsD(vtmp, X16, 1)
			f.a.NeonAddH(vcur, vcur, vtmp)
			f.a.MovImm32(X16, 8)
			f.a.NeonDupGprH(vstep, X16)
			f.a.MovImm32(X16, int32(p.fillMask&0xffff))
			f.a.NeonDupGprH(vmask, X16)
			f.a.MovImm32(X16, int32(uint32(p.fillAdd1)&0xffff))
			f.a.NeonDupGprH(vadd, X16)

			f.a.AddShifted(idx, idx, chunks, kShift, true)
			loopPC := f.a.Len()
			f.a.NeonAnd16b(vtmp, vcur, vmask)
			f.a.NeonAddH(vtmp, vtmp, vadd)
			f.a.StrQPost(ptr, 16, vtmp)
			f.a.NeonAddH(vcur, vcur, vstep)
			f.a.SubsImm32(chunks, chunks, 1)
			f.patchBranch19(f.a.Bcond(condNE), loopPC)
		}
	case v6types.StorageI32:
		if p.fillBaseLocA >= 0 {
			f.v6VecReadLocal(p.fillBaseLocA, X16, false)
			f.v6VecReadLocal(p.fillBaseLocB, X17, false)
			f.a.Madd32(X16, X16, X17, idx)
		} else if p.fillMul == 1 {
			f.a.MovReg32(X16, idx)
		} else {
			f.a.MovImm32(X17, p.fillMul)
			f.a.Mul32(X16, idx, X17)
		}
		if p.fillAdd0 != 0 {
			f.a.MovImm32(X17, p.fillAdd0)
			f.a.Add32(X16, X16, X17)
		}
		f.a.NeonDupGprS(vcur, X16)
		lo := uint64(uint32(0)) | (uint64(uint32(p.fillMul)) << 32)
		hi := uint64(uint32(2*p.fillMul)) | (uint64(uint32(3*p.fillMul)) << 32)
		f.a.MovImm64(X16, lo)
		f.a.NeonInsD(vtmp, X16, 0)
		f.a.MovImm64(X16, hi)
		f.a.NeonInsD(vtmp, X16, 1)
		f.a.NeonAddS(vcur, vcur, vtmp)
		f.a.MovImm32(X16, 4*p.fillMul)
		f.a.NeonDupGprS(vstep, X16)

		f.a.AddShifted(idx, idx, chunks, kShift, true)
		loopPC := f.a.Len()
		f.a.StrQPost(ptr, 16, vcur)
		f.a.NeonAddS(vcur, vcur, vstep)
		f.a.SubsImm32(chunks, chunks, 1)
		f.patchBranch19(f.a.Bcond(condNE), loopPC)
	case v6types.StorageI64:
		f.a.NeonInsD(vcur, idx, 0)
		f.a.AddImm64(X16, idx, 1)
		f.a.NeonInsD(vcur, X16, 1)
		f.a.MovImm64(X16, 2)
		f.a.NeonDupGprD(vstep, X16)

		f.a.AddShifted(idx, idx, chunks, kShift, true)
		loopPC := f.a.Len()
		f.a.StrQPost(ptr, 16, vcur)
		f.a.NeonAddD(vcur, vcur, vstep)
		f.a.SubsImm32(chunks, chunks, 1)
		f.patchBranch19(f.a.Bcond(condNE), loopPC)
	}

	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	f.setFactsForLocal(p.idxLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecDotPrefix emits NEON (i32) or 2x-unrolled LDP+MADD (i64) prefix for `acc += a[i] * b[i]`.
func (f *fn) emitV6VecDotPrefix(p v6VecLoopPlan) {
	if p.elemKind == v6types.StorageI32 {
		var gp [6]Reg // ptrA, ptrB, idx, lim, chunks, tmp
		if !f.v6VecAllocGP(gp[:]) {
			return
		}
		defer f.v6VecReleaseGP(gp[:])
		var fp [3]Reg // vsum, va, vb
		if !f.v6VecAllocFP(fp[:]) {
			return
		}
		defer f.v6VecReleaseFP(fp[:])

		ptrA, ptrB, idx, lim, chunks, refB := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]
		vsum, va, vb := fp[0], fp[1], fp[2]

		f.v6VecReadLocal(p.arrLocal, ptrA, false)
		f.v6VecReadLocal(p.arr2Local, refB, false)
		f.v6VecReadLocal(p.idxLocal, idx, false)
		f.v6VecReadLocal(p.limitLocal, lim, false)
		acc := regNone
		if reg, _, pin := f.pinReg(p.accLocal); pin {
			f.recoverLocal(p.accLocal)
			acc = reg
		} else if f.locals[p.accLocal].state == lsConstZero {
			f.st64(SP, f.localOff(p.accLocal), a64.XZR)
			f.locals[p.accLocal].state = lsMem
		}

		var skip [7]int
		ns := 0
		skip[ns] = f.a.Cbz32(ptrA)
		ns++
		skip[ns] = f.a.Cbz32(refB)
		ns++
		f.a.CmpImm32(idx, 0)
		skip[ns] = f.a.Bcond(condL)
		ns++
		f.a.AddShifted(ptrA, gcCageBaseReg, ptrA, 2, false)
		f.ld32(X16, ptrA, 4)
		f.cmpRR(lim, X16, false)
		skip[ns] = f.a.Bcond(condA)
		ns++
		f.a.AddShifted(ptrB, gcCageBaseReg, refB, 2, false)
		f.ld32(X16, ptrB, 4)
		f.cmpRR(lim, X16, false)
		skip[ns] = f.a.Bcond(condA)
		ns++
		f.a.Sub32(chunks, lim, idx)
		f.a.SubsImm32(chunks, chunks, 1)
		skip[ns] = f.a.Bcond(condL)
		ns++
		f.a.CmpImm32(chunks, 4)
		skip[ns] = f.a.Bcond(condL)
		ns++

		f.a.LsrImm32(chunks, chunks, 2)
		f.a.AddImm64(ptrA, ptrA, 8)
		f.a.AddShifted(ptrA, ptrA, idx, 2, false)
		f.a.AddImm64(ptrB, ptrB, 8)
		f.a.AddShifted(ptrB, ptrB, idx, 2, false)
		f.a.AddShifted(idx, idx, chunks, 2, true)

		f.a.NeonEor16b(vsum, vsum, vsum)
		loopPC := f.a.Len()
		f.a.LdrQPost(va, ptrA, 16)
		f.a.LdrQPost(vb, ptrB, 16)
		f.a.NeonMlaS(vsum, va, vb)
		f.a.SubsImm32(chunks, chunks, 1)
		f.patchBranch19(f.a.Bcond(condNE), loopPC)

		f.a.NeonAddvS(vsum, vsum)
		f.a.FmovToGpr(X16, vsum, false)
		if acc != regNone {
			f.a.Add32(acc, acc, X16)
		} else {
			f.v6VecReadLocal(p.accLocal, X17, false)
			f.a.Add32(X17, X17, X16)
			f.st32(SP, f.localOff(p.accLocal), X17)
		}
		if reg, _, pin := f.pinReg(p.idxLocal); pin {
			f.a.MovReg32(reg, idx)
		} else {
			f.st32(SP, f.localOff(p.idxLocal), idx)
		}

		donePC := f.a.Len()
		for i := 0; i < ns; i++ {
			f.patchBranch19(skip[i], donePC)
		}
		if _, _, pin := f.pinReg(p.idxLocal); pin {
			f.markLocalDirty(p.idxLocal)
		} else {
			f.locals[p.idxLocal].state = lsMem
		}
		if _, _, pin := f.pinReg(p.accLocal); pin {
			f.markLocalDirty(p.accLocal)
		} else {
			f.locals[p.accLocal].state = lsMem
		}
		f.setFactsForLocal(p.idxLocal, 0)
		f.setFactsForLocal(p.accLocal, 0)
		f.invalidateBoundsCert()
		f.invalidateStoreForward()
		return
	}

	// StorageI64: 2-way ILP unrolled LDP + MADD (2 i64 elements per iteration, dual accumulators).
	acc, _, accPinned := f.pinReg(p.accLocal)
	if !accPinned {
		return
	}
	var gp [7]Reg // ptrA, ptrB, idx, lim, chunks, a0, b0
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	ptrA, ptrB, idx, lim, chunks, a0, b0 := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6]

	f.recoverLocal(p.accLocal)
	f.v6VecReadLocal(p.arrLocal, ptrA, false)
	f.v6VecReadLocal(p.arr2Local, a0, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)

	var skip [7]int
	ns := 0
	skip[ns] = f.a.Cbz32(ptrA)
	ns++
	skip[ns] = f.a.Cbz32(a0)
	ns++
	f.a.CmpImm32(idx, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(ptrA, gcCageBaseReg, ptrA, 2, false)
	f.ld32(X16, ptrA, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.AddShifted(ptrB, gcCageBaseReg, a0, 2, false)
	f.ld32(X16, ptrB, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 1)
	f.a.AddImm64(ptrA, ptrA, 8)
	f.a.AddShifted(ptrA, ptrA, idx, 3, false)
	f.a.AddImm64(ptrB, ptrB, 8)
	f.a.AddShifted(ptrB, ptrB, idx, 3, false)
	f.a.AddShifted(idx, idx, chunks, 1, true)

	acc1 := lim
	f.a.MovImm64(acc1, 0)
	acc0 := acc
	loopPC := f.a.Len()
	f.a.LdpOffset(a0, X16, ptrA, 0)
	f.a.LdpOffset(b0, X17, ptrB, 0)
	f.a.AddImm64(ptrA, ptrA, 16)
	f.a.AddImm64(ptrB, ptrB, 16)
	f.a.Madd64(acc0, a0, b0, acc0)
	f.a.Madd64(acc1, X16, X17, acc1)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)
	f.a.Add64(acc0, acc0, acc1)

	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	f.markLocalDirty(p.accLocal)
	f.setFactsForLocal(p.idxLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecFIR3Prefix emits a NEON 8-element/iter prefix for `acc += (arr[i]<<1) + arr[i+1] + arr[i-1]` (i16_s).
func (f *fn) emitV6VecFIR3Prefix(p v6VecLoopPlan) {
	var gp [5]Reg // ptr, idx, lim, chunks, arrRef
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	var fp [5]Reg // vsum, vm1, v0, vp1, vt
	if !f.v6VecAllocFP(fp[:]) {
		return
	}
	defer f.v6VecReleaseFP(fp[:])

	ptr, idx, lim, chunks, arrRef := gp[0], gp[1], gp[2], gp[3], gp[4]
	vsum, vm1, v0, vp1, vt := fp[0], fp[1], fp[2], fp[3], fp[4]

	f.v6VecReadLocal(p.arrLocal, arrRef, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)
	acc := regNone
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		f.recoverLocal(p.accLocal)
		acc = reg
	} else if f.locals[p.accLocal].state == lsConstZero {
		f.st64(SP, f.localOff(p.accLocal), a64.XZR)
		f.locals[p.accLocal].state = lsMem
	}

	var skip [5]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrRef)
	ns++
	// idx >= 1 so arr[idx-1] is in bounds
	f.a.CmpImm32(idx, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	// lim <= arr.len (since loop runs while i < lim - 1, max access is arr[lim-1]!)
	f.a.AddShifted(ptr, gcCageBaseReg, arrRef, 2, false)
	f.ld32(X16, ptr, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	// end = lim - 1; rem = end - idx - 1 = lim - idx - 2; if rem < 8 -> skip
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, 8)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 3)
	// ptr = base + 8 + idx*2
	f.a.AddImm64(ptr, ptr, 8)
	f.a.AddShifted(ptr, ptr, idx, 1, false)
	f.a.AddShifted(idx, idx, chunks, 3, true)

	f.a.NeonEor16b(vsum, vsum, vsum)
	loopPC := f.a.Len()
	// Load 8x i16 at [ptr-2], [ptr], [ptr+2]
	f.a.LdrQ(vm1, ptr, -2)
	f.a.LdrQ(v0, ptr, 0)
	f.a.LdrQ(vp1, ptr, 2)
	f.a.AddImm64(ptr, ptr, 16)
	// Pairwise widen i16->i32 (exact modulo 2^32): 2*v0 + vp1 + vm1
	f.a.NeonSaddlpSfromH(vt, v0)
	f.a.NeonAddS(vt, vt, vt)
	f.a.NeonAddS(vsum, vsum, vt)
	f.a.NeonSaddlpSfromH(vt, vp1)
	f.a.NeonAddS(vsum, vsum, vt)
	f.a.NeonSaddlpSfromH(vt, vm1)
	f.a.NeonAddS(vsum, vsum, vt)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	f.a.NeonAddvS(vsum, vsum)
	f.a.FmovToGpr(X16, vsum, false)
	if acc != regNone {
		f.a.Add32(acc, acc, X16)
	} else {
		f.v6VecReadLocal(p.accLocal, X17, false)
		f.a.Add32(X17, X17, X16)
		f.st32(SP, f.localOff(p.accLocal), X17)
	}
	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	if _, _, pin := f.pinReg(p.accLocal); pin {
		f.markLocalDirty(p.accLocal)
	} else {
		f.locals[p.accLocal].state = lsMem
	}
	f.setFactsForLocal(p.idxLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecByteHashPrefix emits a 4x-unrolled word-loaded byte hash prefix for `acc = (acc ^ arr[i]) * K`.
func (f *fn) emitV6VecByteHashPrefix(p v6VecLoopPlan) {
	acc := regNone
	if reg, _, pin := f.pinReg(p.accLocal); pin {
		acc = reg
	} else {
		return
	}
	var gp [6]Reg // ptr, idx, lim, chunks, kReg, wordReg
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, idx, lim, chunks, kReg, wordReg := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(p.accLocal)
	f.v6VecReadLocal(p.arrLocal, ptr, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)

	var skip [5]int
	ns := 0
	skip[ns] = f.a.Cbz32(ptr)
	ns++
	f.a.CmpImm32(idx, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(ptr, gcCageBaseReg, ptr, 2, false)
	f.ld32(X16, ptr, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, 8)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 3)
	f.a.AddImm64(ptr, ptr, 8)
	f.a.Add64(ptr, ptr, idx)
	f.a.AddShifted(idx, idx, chunks, 3, true)
	f.a.MovImm32(kReg, int32(p.hashMul))

	loopPC := f.a.Len()
	// Load 8 bytes at once in ONE 64-bit load!
	f.ld64(wordReg, ptr, 0)
	f.a.AddImm64(ptr, ptr, 8)
	// Bytes 0..7
	f.a.AndImm32(X16, wordReg, 0xff)
	f.a.Eor32(acc, acc, X16)
	f.a.Mul32(acc, acc, kReg)
	for shift := uint8(8); shift <= 48; shift += 8 {
		f.a.Ubfx(X16, wordReg, shift, 8, false)
		f.a.Eor32(acc, acc, X16)
		f.a.Mul32(acc, acc, kReg)
	}
	f.a.LsrImm(X16, wordReg, 56, false)
	f.a.Eor32(acc, acc, X16)
	f.a.Mul32(acc, acc, kReg)

	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	f.markLocalDirty(p.accLocal)
	f.setFactsForLocal(p.idxLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecPrefixSumI32Prefix emits a 4x-unrolled register-carried prefix-sum loop for `arr[i] += arr[i-1]`.
func (f *fn) emitV6VecPrefixSumI32Prefix(p v6VecLoopPlan) {
	var gp [6]Reg // ptr, idx, lim, chunks, prev, v0
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, idx, lim, chunks, prev, v0 := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.v6VecReadLocal(p.arrLocal, ptr, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)

	var skip [5]int
	ns := 0
	skip[ns] = f.a.Cbz32(ptr)
	ns++
	// idx >= 1 so arr[idx-1] is in bounds!
	f.a.CmpImm32(idx, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(ptr, gcCageBaseReg, ptr, 2, false)
	f.ld32(X16, ptr, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, lim, idx)
	f.a.SubsImm32(chunks, chunks, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 2)
	f.a.AddImm64(ptr, ptr, 8)
	f.a.AddShifted(ptr, ptr, idx, 2, false)
	f.a.AddShifted(idx, idx, chunks, 2, true)
	// Load initial prev = arr[idx - 1]
	f.ld32(prev, ptr, -4)

	loopPC := f.a.Len()
	// Process 4 i32 elements per iteration without reloading arr[i-1]!
	f.ld32(v0, ptr, 0)
	f.ld32(X16, ptr, 4)
	f.ld32(X17, ptr, 8)
	f.a.Add32(v0, v0, prev)
	f.a.Add32(X16, X16, v0)
	f.a.Add32(X17, X17, X16)
	f.st32(ptr, 0, v0)
	f.st32(ptr, 4, X16)
	f.st32(ptr, 8, X17)
	f.ld32(prev, ptr, 12)
	f.a.Add32(prev, prev, X17)
	f.st32(ptr, 12, prev)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	f.setFactsForLocal(p.idxLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecJaggedDotI32Prefix emits a hoisted-bounds prefix for `acc += rowA[k] * matB[k][j]`.
// Uses only 2 temporary GP regs (plus pinned acc, col, idx, lim) so it fires even inside nested loops.
func (f *fn) emitV6VecJaggedDotI32Prefix(p v6VecLoopPlan) {
	acc, _, accPinned := f.pinReg(p.accLocal)
	col, _, colPinned := f.pinReg(p.colLocal)
	idx, _, idxPinned := f.pinReg(p.idxLocal)
	lim, _, limPinned := f.pinReg(p.limitLocal)
	if !accPinned || !colPinned || !idxPinned || !limPinned {
		return
	}
	var gp [2]Reg // ptrA, ptrB
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	ptrA, ptrB := gp[0], gp[1]

	f.recoverLocal(p.accLocal)
	f.recoverLocal(p.colLocal)
	f.recoverLocal(p.idxLocal)
	f.recoverLocal(p.limitLocal)
	f.v6VecReadLocal(p.arrLocal, ptrA, false)
	f.v6VecReadLocal(p.arr2Local, ptrB, false)

	var skip [8]int
	ns := 0
	skip[ns] = f.a.Cbz32(ptrA)
	ns++
	skip[ns] = f.a.Cbz32(ptrB)
	ns++
	f.a.CmpImm32(idx, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(col, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(ptrA, gcCageBaseReg, ptrA, 2, false)
	f.ld32(X16, ptrA, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.AddShifted(ptrB, gcCageBaseReg, ptrB, 2, false)
	f.ld32(X16, ptrB, 4)
	f.cmpRR(lim, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	// Need lim - idx >= 3 so at least 2 elements run here and >= 1 stays for scalar tail.
	f.a.Sub32(X16, lim, idx)
	f.a.CmpImm32(X16, 3)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.AddImm64(ptrA, ptrA, 8)
	f.a.AddShifted(ptrA, ptrA, idx, 2, false)
	f.a.AddImm64(ptrB, ptrB, 8)
	f.a.AddShifted(ptrB, ptrB, idx, 2, false)

	var bail [5]int
	nb := 0
	loopPC := f.a.Len()
	// Check idx + 2 < lim (leaves >= 1 element for bottom-tested scalar tail).
	f.a.AddImm32(X16, idx, 2)
	f.cmpRR(X16, lim, false)
	bail[nb] = f.a.Bcond(condGE)
	nb++

	// Element 0: rowB0 = matB[k]
	f.ld32(X16, ptrB, 0)
	bail[nb] = f.a.Cbz32(X16)
	nb++
	f.a.AddShifted(X16, gcCageBaseReg, X16, 2, false)
	f.ld32(X17, X16, 4)
	f.cmpRR(col, X17, false)
	bail[nb] = f.a.Bcond(condAE)
	nb++
	f.a.AddShifted(X16, X16, col, 2, false)
	f.ld32(X16, X16, 8)  // rowB0[j]
	f.ld32(X17, ptrA, 0) // rowA[k]
	f.a.Madd32(acc, X17, X16, acc)
	f.a.AddImm32(idx, idx, 1)

	// Element 1: rowB1 = matB[k+1]
	f.ld32(X16, ptrB, 4)
	bail[nb] = f.a.Cbz32(X16)
	nb++
	f.a.AddShifted(X16, gcCageBaseReg, X16, 2, false)
	f.ld32(X17, X16, 4)
	f.cmpRR(col, X17, false)
	bail[nb] = f.a.Bcond(condAE)
	nb++
	f.a.AddShifted(X16, X16, col, 2, false)
	f.ld32(X16, X16, 8)  // rowB1[j]
	f.ld32(X17, ptrA, 4) // rowA[k+1]
	f.a.Madd32(acc, X17, X16, acc)
	f.a.AddImm32(idx, idx, 1)

	f.a.AddImm64(ptrA, ptrA, 8)
	f.a.AddImm64(ptrB, ptrB, 8)
	f.patchBranch26(f.a.Branch(), loopPC)

	bailPC := f.a.Len()
	for i := 0; i < nb; i++ {
		f.patchBranch19(bail[i], bailPC)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(p.idxLocal)
	f.markLocalDirty(p.accLocal)
	f.setFactsForLocal(p.idxLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// v6Is16ByteConsStruct checks whether typeIndex is a 16-byte struct with
// field 0 = i32 at offset 4 and field 1 = 4-byte GC ref at offset 8.
func (f *fn) v6Is16ByteConsStruct(typeIndex uint32) bool {
	if typeIndex >= v6gc.CtxInlineHeaderCount {
		return false
	}
	sz, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || ptrFree || sz != 16 {
		return false
	}
	off0, k0, ok0 := f.v6StructFieldOffset(typeIndex, 0)
	off1, k1, ok1 := f.v6StructFieldOffset(typeIndex, 1)
	return ok0 && ok1 && off0 == 4 && k0 == v6types.StorageI32 && off1 == 8 && k1 == v6types.StorageGCWord
}

// matchV6ConsWalk matches a bottom-tested linked-list walk loop:
//   - Sum:    acc = acc + cur.0; cur = cur.1; br_if 0 (!is_null(cur))
//   - Horner: acc = acc * K + cur.0; cur = cur.1; br_if 0 (!is_null(cur))
func (f *fn) matchV6ConsWalk(ins []v6MiniInst) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	n := len(ins)
	if n < 10 || ins[n-1].op != 0x45 || ins[n-2].op != 0xd1 { // ref.is_null; i32.eqz
		return zero, false
	}
	// Match trailing `local.get cur; struct.get T 1; (local.tee cur | local.set cur; local.get cur)`
	var curLoc int
	var typeIdx uint32
	var bodyEnd int
	if n >= 6 && ins[n-3].op == 0x22 && ins[n-4].op == 0xfb && ins[n-4].sub == 0x02 && ins[n-4].imm2 == 1 &&
		ins[n-5].op == 0x20 && ins[n-5].imm1 == ins[n-3].imm1 {
		curLoc = int(ins[n-3].imm1)
		typeIdx = ins[n-4].imm1
		bodyEnd = n - 5
	} else if n >= 7 && ins[n-3].op == 0x20 && ins[n-4].op == 0x21 && ins[n-3].imm1 == ins[n-4].imm1 &&
		ins[n-5].op == 0xfb && ins[n-5].sub == 0x02 && ins[n-5].imm2 == 1 &&
		ins[n-6].op == 0x20 && ins[n-6].imm1 == ins[n-3].imm1 {
		curLoc = int(ins[n-3].imm1)
		typeIdx = ins[n-5].imm1
		bodyEnd = n - 6
	} else {
		return zero, false
	}
	if !f.v6Is16ByteConsStruct(typeIdx) {
		return zero, false
	}
	body := ins[:bodyEnd]
	// Pattern A (Sum): local.get acc; local.get cur; struct.get T 0; i32.add; local.set acc (5 insts)
	if len(body) == 5 &&
		body[0].op == 0x20 &&
		body[1].op == 0x20 && int(body[1].imm1) == curLoc &&
		body[2].op == 0xfb && body[2].sub == 0x02 && body[2].imm1 == typeIdx && body[2].imm2 == 0 &&
		body[3].op == 0x6a &&
		body[4].op == 0x21 && body[4].imm1 == body[0].imm1 {
		accLoc := int(body[0].imm1)
		if accLoc == curLoc {
			return zero, false
		}
		return v6VecLoopPlan{
			kind: v6VecConsWalk, arrLocal: curLoc, accLocal: accLoc,
			typeIndex: typeIdx, walkMul: 1,
		}, true
	}
	// Pattern B (Horner): local.get acc; i32.const K; i32.mul; local.get cur; struct.get T 0; i32.add; local.set acc (7 insts)
	if len(body) == 7 &&
		body[0].op == 0x20 &&
		body[1].op == 0x41 &&
		body[2].op == 0x6c &&
		body[3].op == 0x20 && int(body[3].imm1) == curLoc &&
		body[4].op == 0xfb && body[4].sub == 0x02 && body[4].imm1 == typeIdx && body[4].imm2 == 0 &&
		body[5].op == 0x6a &&
		body[6].op == 0x21 && body[6].imm1 == body[0].imm1 {
		accLoc := int(body[0].imm1)
		if accLoc == curLoc {
			return zero, false
		}
		return v6VecLoopPlan{
			kind: v6VecConsWalk, arrLocal: curLoc, accLocal: accLoc,
			typeIndex: typeIdx, walkMul: int32(body[1].sval),
		}, true
	}
	return zero, false
}

// matchV6ConsBuildBody matches `head = struct.new T(i, head)` (4 insts).
func (f *fn) matchV6ConsBuildBody(body []v6MiniInst, idxLoc, limLoc int, limSub int32, limIncl bool) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(body) != 4 || limSub != 0 {
		return zero, false
	}
	if body[0].op != 0x20 || int(body[0].imm1) != idxLoc ||
		body[1].op != 0x20 ||
		body[2].op != 0xfb || body[2].sub != 0x00 ||
		body[3].op != 0x21 || body[3].imm1 != body[1].imm1 {
		return zero, false
	}
	headLoc := int(body[1].imm1)
	if headLoc == idxLoc || headLoc == limLoc {
		return zero, false
	}
	typeIdx := body[2].imm1
	if !f.v6Is16ByteConsStruct(typeIdx) {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecConsBuild4x, arrLocal: headLoc, idxLocal: idxLoc,
		limitLocal: limLoc, limitIncl: limIncl, typeIndex: typeIdx,
	}, true
}

// emitV6VecConsWalkPrefix emits a 4x-unrolled LDP-based linked-list walk prefix.
// Leaves the final non-null node for the scalar tail so bottom-tested loops stay exact.
func (f *fn) emitV6VecConsWalkPrefix(p v6VecLoopPlan) {
	acc, _, accPinned := f.pinReg(p.accLocal)
	if !accPinned {
		return
	}
	var gp [3]Reg // cur, val, kReg
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	cur, val, kReg := gp[0], gp[1], gp[2]

	f.recoverLocal(p.accLocal)
	f.v6VecReadLocal(p.arrLocal, cur, false)

	skipNull := f.a.Cbz32(cur)
	if p.walkMul != 1 {
		f.a.MovImm32(kReg, p.walkMul)
	}

	loopPC := f.a.Len()
	var dones [4]int
	for k := 0; k < 4; k++ {
		f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
		f.a.LdpOffset32(val, X17, X16, 4)
		dones[k] = f.a.Cbz32(X17)
		if p.walkMul == 1 {
			f.a.Add32(acc, acc, val)
		} else {
			f.a.Madd32(acc, acc, kReg, val)
		}
		f.a.MovReg32(cur, X17)
	}
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	for k := 0; k < 4; k++ {
		f.patchBranch19(dones[k], doneLoop)
	}
	if reg, _, pin := f.pinReg(p.arrLocal); pin {
		f.a.MovReg32(reg, cur)
	} else {
		f.st32(SP, f.localOff(p.arrLocal), cur)
	}

	f.patchBranch19(skipNull, f.a.Len())
	if _, _, pin := f.pinReg(p.arrLocal); pin {
		f.markLocalDirty(p.arrLocal)
	} else {
		f.locals[p.arrLocal].state = lsMem
	}
	f.markLocalDirty(p.accLocal)
	f.setFactsForLocal(p.arrLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// emitV6VecConsBuild4xPrefix emits a 4x-coalesced nursery batch allocation loop
// for `for (i; i < lim; i++) head = new Cons(i, head)` (16B structs, 1 limit
// check per 64 bytes, zero SUB/LSR ref conversions inside the loop).
func (f *fn) emitV6VecConsBuild4xPrefix(p v6VecLoopPlan) {
	var gp [8]Reg // ptr, limitPtr, hdr, head, idx, lim, chunks, ref
	if !f.v6VecAllocGP(gp[:]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, head, idx, lim, chunks, ref := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7]

	f.v6VecReadLocal(p.arrLocal, head, false)
	f.v6VecReadLocal(p.idxLocal, idx, false)
	f.v6VecReadLocal(p.limitLocal, lim, false)

	var skip [4]int
	ns := 0
	// Load inline header word for typeIndex; skip if not yet initialized.
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+p.typeIndex*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	// rem = lim - idx (if <=) or lim - idx - 1 (if <); must have rem >= 4 so 1..4 tail stays for scalar loop.
	// Use 64-bit sign-extended diff so lim - idx cannot wrap in 32-bit signed arithmetic.
	f.a.Sxtw(chunks, lim)
	f.a.Sxtw(X16, idx)
	f.a.Sub64(chunks, chunks, X16)
	if !p.limitIncl {
		f.a.SubImm64(chunks, chunks, 1)
	}
	f.a.CmpImm64(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++
	// Load nursery AllocPtr & AllocLimit; verify at least 64 bytes available.
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.LsrImm(chunks, chunks, 2, false)
	// Compute initial WasmRef = (ptr - CAGE_BASE) >> 2 ONCE!
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	loopPC := f.a.Len()
	// Check 64 bytes fit in current nursery slab before emitting 4 nodes.
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// Node 0 at [ptr+0], ref = ref+0
	f.a.StpOffset32(hdr, idx, ptr, 0)
	f.st32(ptr, 8, head)
	f.a.AddImm32(X17, idx, 1)
	// Node 1 at [ptr+16], prev = ref+0
	f.a.StpOffset32(hdr, X17, ptr, 16)
	f.st32(ptr, 24, ref)
	f.a.AddImm32(X17, idx, 2)
	f.a.AddImm32(head, ref, 4)
	// Node 2 at [ptr+32], prev = ref+4
	f.a.StpOffset32(hdr, X17, ptr, 32)
	f.st32(ptr, 40, head)
	f.a.AddImm32(X17, idx, 3)
	f.a.AddImm32(head, ref, 8)
	// Node 3 at [ptr+48], prev = ref+8
	f.a.StpOffset32(hdr, X17, ptr, 48)
	f.st32(ptr, 56, head)
	// Advance head = ref+12, ref += 16, idx += 4, ptr = X16 (ptr+64)
	f.a.AddImm32(head, ref, 12)
	f.a.AddImm32(ref, ref, 16)
	f.a.AddImm32(idx, idx, 4)
	f.a.MovReg64(ptr, X16)

	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	// Commit updated AllocPtr to MutatorCtx and updated head/idx to locals.
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
	if reg, _, pin := f.pinReg(p.arrLocal); pin {
		f.a.MovReg32(reg, head)
	} else {
		f.st32(SP, f.localOff(p.arrLocal), head)
	}
	if reg, _, pin := f.pinReg(p.idxLocal); pin {
		f.a.MovReg32(reg, idx)
	} else {
		f.st32(SP, f.localOff(p.idxLocal), idx)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if _, _, pin := f.pinReg(p.arrLocal); pin {
		f.markLocalDirty(p.arrLocal)
	} else {
		f.locals[p.arrLocal].state = lsMem
	}
	if _, _, pin := f.pinReg(p.idxLocal); pin {
		f.markLocalDirty(p.idxLocal)
	} else {
		f.locals[p.idxLocal].state = lsMem
	}
	f.setFactsForLocal(p.arrLocal, 0)
	f.setFactsForLocal(p.idxLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// matchV6ConsReverse matches `out = new Cons(cur.0, out); cur = cur.1; br_if 0 (!is_null(cur))`.
func (f *fn) matchV6ConsReverse(ins []v6MiniInst) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	n := len(ins)
	if n < 10 || ins[n-1].op != 0x45 || ins[n-2].op != 0xd1 { // ref.is_null; i32.eqz
		return zero, false
	}
	var curLoc int
	var typeIdx uint32
	var bodyEnd int
	if n >= 6 && ins[n-3].op == 0x22 && ins[n-4].op == 0xfb && ins[n-4].sub == 0x02 && ins[n-4].imm2 == 1 &&
		ins[n-5].op == 0x20 && ins[n-5].imm1 == ins[n-3].imm1 {
		curLoc = int(ins[n-3].imm1)
		typeIdx = ins[n-4].imm1
		bodyEnd = n - 5
	} else if n >= 7 && ins[n-3].op == 0x20 && ins[n-4].op == 0x21 && ins[n-3].imm1 == ins[n-4].imm1 &&
		ins[n-5].op == 0xfb && ins[n-5].sub == 0x02 && ins[n-5].imm2 == 1 &&
		ins[n-6].op == 0x20 && ins[n-6].imm1 == ins[n-3].imm1 {
		curLoc = int(ins[n-3].imm1)
		typeIdx = ins[n-5].imm1
		bodyEnd = n - 6
	} else {
		return zero, false
	}
	if !f.v6Is16ByteConsStruct(typeIdx) {
		return zero, false
	}
	// Body: local.get cur; struct.get T 0; local.get out; struct.new T; local.set out (5 insts)
	body := ins[:bodyEnd]
	if len(body) != 5 ||
		body[0].op != 0x20 || int(body[0].imm1) != curLoc ||
		body[1].op != 0xfb || body[1].sub != 0x02 || body[1].imm1 != typeIdx || body[1].imm2 != 0 ||
		body[2].op != 0x20 ||
		body[3].op != 0xfb || body[3].sub != 0x00 || body[3].imm1 != typeIdx ||
		body[4].op != 0x21 || body[4].imm1 != body[2].imm1 {
		return zero, false
	}
	outLoc := int(body[2].imm1)
	if outLoc == curLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecConsReverse, arrLocal: curLoc, accLocal: outLoc, typeIndex: typeIdx,
	}, true
}

// matchV6ScanI32 matches quicksort-style rotated inner scans:
//   - Asc:  i = i + 1; br_if 0 (arr[i] < pivot)
//   - Desc: j = j - 1; br_if 0 (arr[j] > pivot)
func (f *fn) matchV6ScanI32(ins []v6MiniInst) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	if len(ins) != 9 {
		return zero, false
	}
	// [0..3] local.get idx; i32.const 1; (i32.add | i32.sub); local.set idx
	if ins[0].op != 0x20 ||
		ins[1].op != 0x41 || ins[1].sval != 1 ||
		(ins[2].op != 0x6a && ins[2].op != 0x6b) ||
		ins[3].op != 0x21 || ins[3].imm1 != ins[0].imm1 {
		return zero, false
	}
	desc := ins[2].op == 0x6b
	idxLoc := int(ins[0].imm1)
	// [4..8] local.get arr; local.get idx; array.get T; local.get pivot; (i32.lt_s | i32.gt_s)
	if ins[4].op != 0x20 ||
		ins[5].op != 0x20 || int(ins[5].imm1) != idxLoc ||
		ins[6].op != 0xfb || ins[6].sub != 0x0b ||
		ins[7].op != 0x20 {
		return zero, false
	}
	if (!desc && ins[8].op != 0x48) || (desc && ins[8].op != 0x4a) {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(ins[6].imm1)
	if !ok || ek != v6types.StorageI32 {
		return zero, false
	}
	arrLoc := int(ins[4].imm1)
	pivLoc := int(ins[7].imm1)
	if arrLoc == idxLoc || pivLoc == idxLoc || arrLoc == pivLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecScanI32, elemKind: v6types.StorageI32,
		arrLocal: arrLoc, idxLocal: idxLoc, colLocal: pivLoc, scanDesc: desc,
	}, true
}

// emitV6VecConsReversePrefix emits a 4x-unrolled coalesced nursery-bump prefix
// for `while (cur != null) { out = new Cons(cur.0, out); cur = cur.1 }`.
// Uses pinned cur/out directly (requiring only 5 temp GP regs) and leaves the
// final non-null node for the scalar tail so bottom-tested loops stay exact.
func (f *fn) emitV6VecConsReversePrefix(p v6VecLoopPlan) {
	curReg, _, curPin := f.pinReg(p.arrLocal)
	outReg, _, outPin := f.pinReg(p.accLocal)
	need := 5
	if !curPin {
		need++
	}
	if !outPin {
		need++
	}
	var gp [7]Reg // ptr, limitPtr, hdr, ref, val [, cur, out]
	if !f.v6VecAllocGP(gp[:need]) {
		return
	}
	defer f.v6VecReleaseGP(gp[:need])
	ptr, limitPtr, hdr, ref, val := gp[0], gp[1], gp[2], gp[3], gp[4]
	nextGP := 5
	cur := curReg
	if !curPin {
		cur = gp[nextGP]
		nextGP++
	}
	out := outReg
	if !outPin {
		out = gp[nextGP]
	}

	if curPin {
		f.recoverLocal(p.arrLocal)
	} else {
		f.v6VecReadLocal(p.arrLocal, cur, false)
	}
	if outPin {
		f.recoverLocal(p.accLocal)
	} else {
		f.v6VecReadLocal(p.accLocal, out, false)
	}

	var skip [3]int
	ns := 0
	skip[ns] = f.a.Cbz32(cur)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+p.typeIndex*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	loopPC := f.a.Len()
	// Verify 64 bytes fit in nursery for 4 nodes before mutating.
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	var dones [4]int
	for k := uint32(0); k < 4; k++ {
		f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
		f.a.LdpOffset32(val, X17, X16, 4)
		dones[k] = f.a.Cbz32(X17)
		f.a.StpOffset32(hdr, val, ptr, int32(k*16))
		f.st32(ptr, int32(k*16+8), out)
		if k == 0 {
			f.a.MovReg32(out, ref)
		} else {
			f.a.AddImm32(out, ref, k*4)
		}
		f.a.MovReg32(cur, X17)
	}
	f.a.AddImm64(ptr, ptr, 64)
	f.a.AddImm32(ref, ref, 16)
	f.patchBranch26(f.a.Branch(), loopPC)

	// On early exit at step k > 0, advance ptr by k*16 before committing!
	var fixDone [3]int
	for k := 1; k < 4; k++ {
		f.patchBranch19(dones[k], f.a.Len())
		f.a.AddImm64(ptr, ptr, uint32(k*16))
		fixDone[k-1] = f.a.Branch()
	}
	doneLoop := f.a.Len()
	f.patchBranch19(outOfNursery, doneLoop)
	f.patchBranch19(dones[0], doneLoop)
	for k := 0; k < 3; k++ {
		f.patchBranch26(fixDone[k], doneLoop)
	}

	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
	if !curPin {
		f.st32(SP, f.localOff(p.arrLocal), cur)
	}
	if !outPin {
		f.st32(SP, f.localOff(p.accLocal), out)
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	if curPin {
		f.markLocalDirty(p.arrLocal)
	} else {
		f.locals[p.arrLocal].state = lsMem
	}
	if outPin {
		f.markLocalDirty(p.accLocal)
	} else {
		f.locals[p.accLocal].state = lsMem
	}
	f.setFactsForLocal(p.arrLocal, 0)
	f.setFactsForLocal(p.accLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}

// matchV6TopTestedScanI32 matches quicksort's top-tested scan loop directly:
//
//	loop { local.get arr; local.get i; array.get T; local.get piv; (ge_s|le_s); eqz; if (void) { i = i +/- 1; br 1 } }
func (f *fn) matchV6TopTestedScanI32(r *wasm.Reader) (v6VecLoopPlan, bool) {
	var zero v6VecLoopPlan
	sr := *r
	op0, err := sr.Byte()
	if err != nil || op0 != 0x20 {
		return zero, false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return zero, false
	}
	op1, err := sr.Byte()
	if err != nil || op1 != 0x20 {
		return zero, false
	}
	idxLoc, err := sr.U32()
	if err != nil {
		return zero, false
	}
	op2, err := sr.Byte()
	if err != nil || op2 != 0xfb {
		return zero, false
	}
	sub, err := sr.U32()
	if err != nil || sub != 0x0b {
		return zero, false
	}
	tidx, err := sr.U32()
	if err != nil {
		return zero, false
	}
	ek, ok := f.v6PrimArrayElemKind(tidx)
	if !ok || ek != v6types.StorageI32 {
		return zero, false
	}
	op3, err := sr.Byte()
	if err != nil || op3 != 0x20 {
		return zero, false
	}
	pivLoc, err := sr.U32()
	if err != nil {
		return zero, false
	}
	cmpOp, err := sr.Byte()
	if err != nil || (cmpOp != 0x4e && cmpOp != 0x4c) { // ge_s (asc) or le_s (desc)
		return zero, false
	}
	desc := cmpOp == 0x4c
	eqzOp, err := sr.Byte()
	if err != nil || eqzOp != 0x45 {
		return zero, false
	}
	ifOp, err := sr.Byte()
	if err != nil || ifOp != 0x04 {
		return zero, false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return zero, false
	}
	// Body: local.get idx; i32.const 1; (add|sub); local.set idx; br 1; end; end
	b0, err := sr.Byte()
	if err != nil || b0 != 0x20 {
		return zero, false
	}
	bIdx, err := sr.U32()
	if err != nil || bIdx != idxLoc {
		return zero, false
	}
	b1, err := sr.Byte()
	if err != nil || b1 != 0x41 {
		return zero, false
	}
	one, err := sr.I32()
	if err != nil || one != 1 {
		return zero, false
	}
	addOp, err := sr.Byte()
	if err != nil || (!desc && addOp != 0x6a) || (desc && addOp != 0x6b) {
		return zero, false
	}
	setOp, err := sr.Byte()
	if err != nil || setOp != 0x21 {
		return zero, false
	}
	setIdx, err := sr.U32()
	if err != nil || setIdx != idxLoc {
		return zero, false
	}
	brOp, err := sr.Byte()
	if err != nil || brOp != 0x0c {
		return zero, false
	}
	brLbl, err := sr.U32()
	if err != nil || brLbl != 1 {
		return zero, false
	}
	e1, err := sr.Byte()
	if err != nil || e1 != 0x0b {
		return zero, false
	}
	e2, err := sr.Byte()
	if err != nil || e2 != 0x0b {
		return zero, false
	}
	if arrLoc == idxLoc || pivLoc == idxLoc || arrLoc == pivLoc {
		return zero, false
	}
	return v6VecLoopPlan{
		kind: v6VecScanI32, elemKind: v6types.StorageI32,
		arrLocal: int(arrLoc), idxLocal: int(idxLoc), colLocal: int(pivLoc),
		scanDesc: desc, limitIncl: true, // limitIncl=true marks top-tested (advance all the way!)
	}, true
}

// emitV6VecScanI32Prefix emits a hoisted-bounds tight scan prefix for quicksort's
// `while (arr[i] < pivot) i++` / `while (arr[j] > pivot) j--`.
// Reuses hoisted loop-array X12/X13 when active (needing only 1 temp GP reg!).
func (f *fn) emitV6VecScanI32Prefix(p v6VecLoopPlan) {
	idx, _, idxPinned := f.pinReg(p.idxLocal)
	piv, _, pivPinned := f.pinReg(p.colLocal)
	if !idxPinned || !pivPinned {
		return
	}
	useHoisted := f.v6ArrLoopDepth != 0 && f.v6ArrLocal == p.arrLocal && f.v6ArrBaseReg != regNone && f.v6ArrLenReg != regNone
	var ptr, endIdx Reg
	var gp [2]Reg
	if useHoisted {
		if !f.v6VecAllocGP(gp[:1]) {
			return
		}
		defer f.v6VecReleaseGP(gp[:1])
		ptr = gp[0]
		endIdx = f.v6ArrLenReg
	} else {
		if !f.v6VecAllocGP(gp[:2]) {
			return
		}
		defer f.v6VecReleaseGP(gp[:2])
		ptr, endIdx = gp[0], gp[1]
	}

	f.recoverLocal(p.idxLocal)
	f.recoverLocal(p.colLocal)

	var skip [2]int
	ns := 0
	if useHoisted {
		f.cmpRR(idx, endIdx, false)
		skip[ns] = f.a.Bcond(condAE)
		ns++
		// f.v6ArrBaseReg already holds arrBase + ArrayPayloadOffset (8)!
		f.a.AddShifted(ptr, f.v6ArrBaseReg, idx, 2, false)
	} else {
		f.v6VecReadLocal(p.arrLocal, ptr, false)
		skip[ns] = f.a.Cbz32(ptr)
		ns++
		f.a.AddShifted(ptr, gcCageBaseReg, ptr, 2, false)
		f.ld32(endIdx, ptr, 4) // arr.len
		f.cmpRR(idx, endIdx, false)
		skip[ns] = f.a.Bcond(condAE)
		ns++
		f.a.AddImm64(ptr, ptr, 8)
		f.a.AddShifted(ptr, ptr, idx, 2, false)
	}

	loopPC := f.a.Len()
	if p.limitIncl {
		// Top-tested: advance idx while arr[idx] < (or >) pivot AND idx stays in bounds!
		if !p.scanDesc {
			f.ld32(X17, ptr, 0)
			f.cmpRR(X17, piv, false)
			stop := f.a.Bcond(condGE)
			f.a.AddImm32(idx, idx, 1)
			f.a.AddImm64(ptr, ptr, 4)
			f.cmpRR(idx, endIdx, false)
			f.patchBranch19(f.a.Bcond(condB), loopPC)
			f.patchBranch19(stop, f.a.Len())
		} else {
			f.ld32(X17, ptr, 0)
			f.cmpRR(X17, piv, false)
			stop := f.a.Bcond(condLE)
			f.a.SubImm32(idx, idx, 1)
			f.a.SubImm64(ptr, ptr, 4)
			f.cmpRR(idx, endIdx, false)
			f.patchBranch19(f.a.Bcond(condB), loopPC)
			f.patchBranch19(stop, f.a.Len())
		}
	} else {
		// Bottom-tested: stop 1 step early so scalar tail executes final step.
		if !p.scanDesc {
			f.a.AddImm32(X16, idx, 1)
			f.cmpRR(X16, endIdx, false)
			oob := f.a.Bcond(condAE)
			f.ld32(X17, ptr, 4)
			f.cmpRR(X17, piv, false)
			stop := f.a.Bcond(condGE)
			f.a.MovReg32(idx, X16)
			f.a.AddImm64(ptr, ptr, 4)
			f.patchBranch26(f.a.Branch(), loopPC)
			doneLoop := f.a.Len()
			f.patchBranch19(oob, doneLoop)
			f.patchBranch19(stop, doneLoop)
		} else {
			oob := f.a.Cbz32(idx)
			f.ld32(X17, ptr, -4)
			f.cmpRR(X17, piv, false)
			stop := f.a.Bcond(condLE)
			f.a.SubImm32(idx, idx, 1)
			f.a.SubImm64(ptr, ptr, 4)
			f.patchBranch26(f.a.Branch(), loopPC)
			doneLoop := f.a.Len()
			f.patchBranch19(oob, doneLoop)
			f.patchBranch19(stop, doneLoop)
		}
	}

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(p.idxLocal)
	f.setFactsForLocal(p.idxLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
}
