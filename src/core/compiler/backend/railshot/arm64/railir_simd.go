// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// internV128Const interns a 128-bit constant (lo, hi) in fn.v128Consts.
func (b *irBuilder) internV128Const(lo, hi uint64) uint32 {
	for i, c := range b.fn.v128Consts {
		if c[0] == lo && c[1] == hi {
			return uint32(i)
		}
	}
	idx := uint32(len(b.fn.v128Consts))
	b.fn.v128Consts = append(b.fn.v128Consts, [2]uint64{lo, hi})
	return idx
}

func (b *irBuilder) addConstV128(lo, hi uint64) (uint16, error) {
	b.fn.hasV128 = true
	idx := b.internV128Const(lo, hi)
	return b.addGVNNode(irNode{
		op:    irConstV128,
		typ:   mtV128,
		imm32: idx,
		arg0:  railIRNoVal,
		arg1:  railIRNoVal,
		arg2:  railIRNoVal,
	}, false)
}

func (b *irBuilder) isZeroV128(valID uint16) bool {
	if valID == railIRNoVal || int(valID) >= len(b.fn.nodes) {
		return false
	}
	nd := &b.fn.nodes[valID]
	if nd.op != irConstV128 || int(nd.imm32) >= len(b.fn.v128Consts) {
		return false
	}
	c := b.fn.v128Consts[nd.imm32]
	return c[0] == 0 && c[1] == 0
}

// v128CompareMaskWidth returns the largest lane width W in {1, 2, 4, 8} such that
// every W-byte lane of valID is guaranteed to be all-0s or all-1s (0 when unknown).
// When W >= bitmask lane width, bitmask can skip the arithmetic sign-extension shift.
func (b *irBuilder) v128CompareMaskWidth(valID uint16, depth int) int {
	if depth > 6 || valID == railIRNoVal || int(valID) >= len(b.fn.nodes) {
		return 0
	}
	nd := &b.fn.nodes[valID]
	switch nd.op {
	case irV128Unary:
		switch nd.imm32 {
		case 35, 36: // i8x16.eq/ne zero
			return 1
		case 45, 46: // i16x8.eq/ne zero
			return 2
		case 55, 56: // i32x4.eq/ne zero
			return 4
		case 214, 215: // i64x2.eq/ne zero
			return 8
		case 77: // v128.not
			return b.v128CompareMaskWidth(nd.arg0, depth+1)
		}
	case irV128Binary:
		sub := nd.imm32
		switch {
		case sub >= 35 && sub <= 44: // i8x16 compares
			return 1
		case sub >= 45 && sub <= 54: // i16x8 compares
			return 2
		case (sub >= 55 && sub <= 64) || (sub >= 65 && sub <= 70): // i32x4 / f32x4 compares
			return 4
		case (sub >= 71 && sub <= 76) || (sub >= 214 && sub <= 219): // f64x2 / i64x2 compares
			return 8
		case sub >= 78 && sub <= 81: // v128.and / andnot / or / xor
			w0 := b.v128CompareMaskWidth(nd.arg0, depth+1)
			if w0 == 0 {
				return 0
			}
			w1 := b.v128CompareMaskWidth(nd.arg1, depth+1)
			if w1 == 0 {
				return 0
			}
			if w0 < w1 {
				return w0
			}
			return w1
		}
	}
	return 0
}

func (b *irBuilder) lowerSIMDLoad(r *wasm.Reader, sub uint8) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return errRailIRFallback
	}
	off, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.hasV128 = true
	if hit, ok := b.memCacheLookup(addr, off, sub, mtV128); ok {
		b.pushVal(hit)
		return nil
	}
	id, err := b.addGVNNode(irNode{
		op:    irLoad,
		typ:   mtV128,
		sub:   sub,
		arg0:  addr,
		arg1:  railIRNoVal,
		arg2:  railIRNoVal,
		imm32: off,
	}, true)
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr:  addr,
		val:   id,
		off:   off,
		sub:   sub,
		typ:   mtV128,
		width: irMemSubWidth(sub),
	})
	b.pushVal(id)
	return nil
}

func (b *irBuilder) lowerSIMDStore(r *wasm.Reader) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return errRailIRFallback
	}
	off, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	val, err := b.popVal()
	if err != nil {
		return err
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.hasV128 = true
	b.memEpoch++
	b.memCacheKillOverlapping(addr, off, 16)
	_, err = b.addNode(irNode{
		op:    irStore,
		typ:   mtNone,
		sub:   irMemV128,
		arg0:  addr,
		arg1:  val,
		arg2:  railIRNoVal,
		imm32: off,
	})
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr:  addr,
		val:   val,
		off:   off,
		sub:   irMemV128,
		typ:   mtV128,
		width: 16,
	})
	h := uint32(irLoad)*31 ^ uint32(addr)*131 ^ uint32(railIRNoVal)*977 ^ off*17 ^ uint32(irMemV128)*7 ^ b.memEpoch*13
	b.gvnSet(uint16(h&1023), irGVNEntry{
		block: b.curBlk, epoch: b.memEpoch, op: irLoad, typ: mtV128, sub: irMemV128,
		arg0: addr, arg1: railIRNoVal, imm32: off, val: val,
	})
	return nil
}

func (b *irBuilder) lowerSIMD(r *wasm.Reader) error {
	if buildfeatures.SIMD == 0 {
		return errRailIRFallback
	}
	sub, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	b.fn.hasV128 = true

	// Loads & stores
	switch sub {
	case 0: // v128.load
		return b.lowerSIMDLoad(r, irMemV128)
	case 1:
		return b.lowerSIMDLoad(r, irMemV128Load8x8S)
	case 2:
		return b.lowerSIMDLoad(r, irMemV128Load8x8U)
	case 3:
		return b.lowerSIMDLoad(r, irMemV128Load16x4S)
	case 4:
		return b.lowerSIMDLoad(r, irMemV128Load16x4U)
	case 5:
		return b.lowerSIMDLoad(r, irMemV128Load32x2S)
	case 6:
		return b.lowerSIMDLoad(r, irMemV128Load32x2U)
	case 7:
		return b.lowerSIMDLoad(r, irMemV128Load8Splat)
	case 8:
		return b.lowerSIMDLoad(r, irMemV128Load16Splat)
	case 9:
		return b.lowerSIMDLoad(r, irMemV128Load32Splat)
	case 10:
		return b.lowerSIMDLoad(r, irMemV128Load64Splat)
	case 11: // v128.store
		return b.lowerSIMDStore(r)
	case 92:
		return b.lowerSIMDLoad(r, irMemV128Load32Zero)
	case 93:
		return b.lowerSIMDLoad(r, irMemV128Load64Zero)
	}

	// v128.const
	if sub == 12 {
		bs, err := r.Bytes(16)
		if err != nil {
			return errRailIRFallback
		}
		lo := binary.LittleEndian.Uint64(bs[0:8])
		hi := binary.LittleEndian.Uint64(bs[8:16])
		id, err := b.addConstV128(lo, hi)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil
	}

	// i8x16.shuffle
	if sub == 13 {
		bs, err := r.Bytes(16)
		if err != nil {
			return errRailIRFallback
		}
		var lanes [16]byte
		allA, allB := true, true
		for i := range 16 {
			if bs[i] >= 32 {
				return errRailIRFallback
			}
			lanes[i] = bs[i]
			if bs[i] >= 16 {
				allA = false
			} else {
				allB = false
			}
		}
		rhs, err := b.popVal()
		if err != nil {
			return err
		}
		lhs, err := b.popVal()
		if err != nil {
			return err
		}
		if allA || allB || lhs == rhs {
			src := lhs
			var mask [16]byte
			if allB {
				src = rhs
				for i := range 16 {
					mask[i] = lanes[i] - 16
				}
			} else if allA {
				mask = lanes
			} else {
				for i := range 16 {
					mask[i] = lanes[i] & 15
				}
			}
			mLo := binary.LittleEndian.Uint64(mask[0:8])
			mHi := binary.LittleEndian.Uint64(mask[8:16])
			mID, err := b.addConstV128(mLo, mHi)
			if err != nil {
				return err
			}
			id, err := b.addGVNNode(irNode{
				op:    irV128Binary,
				typ:   mtV128,
				imm32: 14, // i8x16.swizzle
				arg0:  src,
				arg1:  mID,
				arg2:  railIRNoVal,
			}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
		laneIdx := b.internV128Const(binary.LittleEndian.Uint64(lanes[0:8]), binary.LittleEndian.Uint64(lanes[8:16]))
		id, err := b.addNode(irNode{
			op:    irV128Binary,
			typ:   mtV128,
			imm32: 13,
			imm64: uint64(laneIdx),
			arg0:  lhs,
			arg1:  rhs,
			arg2:  railIRNoVal,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil
	}

	// Unary / binary simdRecipes
	if sub < uint32(len(simdRecipes)) {
		if recipe := simdRecipes[sub]; recipe != 0 {
			if sub >= 256 && buildfeatures.RelaxedSIMD == 0 {
				return errRailIRFallback
			}
			if recipe&simdRecipeUnary != 0 {
				a, err := b.popVal()
				if err != nil {
					return err
				}
				id, err := b.addGVNNode(irNode{
					op:    irV128Unary,
					typ:   mtV128,
					imm32: sub,
					arg0:  a,
					arg1:  railIRNoVal,
					arg2:  railIRNoVal,
				}, false)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			rhs, err := b.popVal()
			if err != nil {
				return err
			}
			lhs, err := b.popVal()
			if err != nil {
				return err
			}
			// Strength-reduce eq/ne against zero vector to unary CMEQ #0 (eliminates zero-reg pressure).
			if sub == 35 || sub == 36 || sub == 45 || sub == 46 || sub == 55 || sub == 56 || sub == 214 || sub == 215 {
				if b.isZeroV128(rhs) {
					id, err := b.addGVNNode(irNode{
						op:    irV128Unary,
						typ:   mtV128,
						imm32: sub,
						arg0:  lhs,
						arg1:  railIRNoVal,
						arg2:  railIRNoVal,
					}, false)
					if err != nil {
						return err
					}
					b.pushVal(id)
					return nil
				}
				if b.isZeroV128(lhs) {
					id, err := b.addGVNNode(irNode{
						op:    irV128Unary,
						typ:   mtV128,
						imm32: sub,
						arg0:  rhs,
						arg1:  railIRNoVal,
						arg2:  railIRNoVal,
					}, false)
					if err != nil {
						return err
					}
					b.pushVal(id)
					return nil
				}
			}
			id, err := b.addGVNNode(irNode{
				op:    irV128Binary,
				typ:   mtV128,
				imm32: sub,
				arg0:  lhs,
				arg1:  rhs,
				arg2:  railIRNoVal,
			}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
	}

	switch sub {
	case 14, // i8x16.swizzle
		65, 66, 67, 68, 69, 70, 71, 72, 73, 74, 75, 76, // f32x4/f64x2 compares
		78,                 // v128.and
		101, 102, 133, 134, // narrow
		107, 108, 109, 139, 140, 141, 171, 172, 173, 203, 204, 205, // shifts
		130,                // i16x8.q15mulr_sat_s
		186,                // i32x4.dot_i16x8_s
		213,                // i64x2.mul
		216, 217, 218, 219, // i64x2 signed compares
		220, 221, 222, 223, // i64x2 extmul
		232, 233, 234, 235, 244, 245, 246, 247: // f32x4/f64x2 min/max/pmin/pmax
		rhs, err := b.popVal()
		if err != nil {
			return err
		}
		lhs, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Binary,
			typ:   mtV128,
			imm32: sub,
			arg0:  lhs,
			arg1:  rhs,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 15, 16, 17, 18, 19, 20, // splat
		77: // v128.not
		a, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Unary,
			typ:   mtV128,
			imm32: sub,
			arg0:  a,
			arg1:  railIRNoVal,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 21, 22, 24, 25, 27, 29, 31, 33: // extract_lane
		lane, err := r.Byte()
		if err != nil {
			return errRailIRFallback
		}
		v, err := b.popVal()
		if err != nil {
			return err
		}
		var typ machineType
		switch sub {
		case 21, 22, 24, 25, 27:
			typ = mtI32
		case 29:
			typ = mtI64
		case 31:
			typ = mtF32
		case 33:
			typ = mtF64
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Unary,
			typ:   typ,
			sub:   lane,
			imm32: sub,
			arg0:  v,
			arg1:  railIRNoVal,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 23, 26, 28, 30, 32, 34: // replace_lane
		lane, err := r.Byte()
		if err != nil {
			return errRailIRFallback
		}
		s, err := b.popVal()
		if err != nil {
			return err
		}
		v, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Binary,
			typ:   mtV128,
			sub:   lane,
			imm32: sub,
			arg0:  v,
			arg1:  s,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 82: // v128.bitselect
		mask, err := b.popVal()
		if err != nil {
			return err
		}
		bVal, err := b.popVal()
		if err != nil {
			return err
		}
		aVal, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addNode(irNode{
			op:    irV128Ternary,
			typ:   mtV128,
			imm32: 82,
			arg0:  aVal,
			arg1:  bVal,
			arg2:  mask,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 83, 99, 131, 163, 195, 196: // any_true, all_true, i64x2.bitmask
		v, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Unary,
			typ:   mtI32,
			imm32: sub,
			arg0:  v,
			arg1:  railIRNoVal,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 100, 132, 164: // i8x16/i16x8/i32x4.bitmask with hoisted power-of-2 mask operand
		v, err := b.popVal()
		if err != nil {
			return err
		}
		var lo, hi uint64
		var minWidth int
		switch sub {
		case 100:
			lo, hi = 0x8040201008040201, 0x8040201008040201
			minWidth = 1
		case 132:
			lo, hi = 0x0008000400020001, 0x0080004000200010
			minWidth = 2
		case 164:
			lo, hi = 0x0000000200000001, 0x0000000800000004
			minWidth = 4
		}
		maskID, err := b.addConstV128(lo, hi)
		if err != nil {
			return err
		}
		var isMask uint8
		if b.v128CompareMaskWidth(v, 0) >= minWidth {
			isMask = 1
		}
		id, err := b.addGVNNode(irNode{
			op:    irV128Binary,
			typ:   mtI32,
			sub:   isMask,
			imm32: sub,
			arg0:  v,
			arg1:  maskID,
			arg2:  railIRNoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	default:
		return errRailIRFallback
	}
}

// =============================================================================
// RailIR v128 ARM64 NEON Emitter
// =============================================================================

func (e *irEmitter) canUseV128LiteralPool() bool {
	return floatLiteralPoolEnabled && len(e.ir.nodes) <= 16000 && e.f.a.Len() < 256*1024
}

func (e *irEmitter) emitV128ConstBits(dst Reg, lo, hi uint64) {
	a := e.f.a
	if lo == 0 && hi == 0 {
		a.NeonMoviB(dst, 0)
		return
	}
	v, laneBytes := v128Splat(lo, hi)
	switch laneBytes {
	case 1:
		a.NeonMoviB(dst, uint8(v))
		return
	case 2:
		h := uint16(v)
		switch {
		case h&0xFF00 == 0:
			a.NeonMoviH(dst, uint8(h), false)
			return
		case h&0x00FF == 0:
			a.NeonMoviH(dst, uint8(h>>8), true)
			return
		case (^h)&0xFF00 == 0:
			a.NeonMvniH(dst, uint8(^h), false)
			return
		case (^h)&0x00FF == 0:
			a.NeonMvniH(dst, uint8((^h)>>8), true)
			return
		}
		if e.canUseV128LiteralPool() {
			e.f.recordV128Literal(lo, hi, a.LdrLiteralQ(dst))
			return
		}
		e.clobberGP(X17)
		a.MovImm64(X17, v)
		a.NeonDupGprH(dst, X17)
		return
	case 4:
		if e.canUseV128LiteralPool() {
			e.f.recordV128Literal(lo, hi, a.LdrLiteralQ(dst))
			return
		}
		e.clobberGP(X17)
		a.MovImm64(X17, v)
		a.NeonDupGprS(dst, X17)
		return
	case 8:
		if e.canUseV128LiteralPool() {
			e.f.recordV128Literal(lo, hi, a.LdrLiteralQ(dst))
			return
		}
		e.clobberGP(X17)
		a.MovImm64(X17, v)
		a.NeonDupGprD(dst, X17)
		return
	}
	if e.canUseV128LiteralPool() {
		e.f.recordV128Literal(lo, hi, a.LdrLiteralQ(dst))
		return
	}
	e.clobberGP(X17)
	a.MovImm64(X17, lo)
	a.FmovFromGpr(dst, X17, true)
	if hi != 0 {
		a.MovImm64(X17, hi)
		a.NeonInsD(dst, X17, 1)
	}
}

func (e *irEmitter) emitConstV128(nd *irNode) {
	c := e.ir.v128Consts[nd.imm32]
	d := e.destFP(nd, 1)
	e.emitV128ConstBits(d, c[0], c[1])
	e.commitFP(nd, d)
}

func (e *irEmitter) emitV128CondToFlags(nid uint16) a64.Cond {
	nd := &e.ir.nodes[nid]
	a := e.f.a
	r := e.loadFP(nd.arg0, 1)
	e.clobberScratchFP()
	e.clobberGP(X17)
	e.clobberFlags()
	switch nd.imm32 {
	case 83: // v128.any_true
		a.NeonUmaxpS(15, r, r)
		a.FmovToGpr(X17, 15, true)
		a.CmpImm64(X17, 0)
		return a64.CondNE
	case 99: // i8x16.all_true
		a.NeonUminvB(15, r)
		a.FmovToGpr(X17, 15, false)
		a.CmpImm32(X17, 0)
		return a64.CondNE
	case 131: // i16x8.all_true
		a.NeonUminvH(15, r)
		a.FmovToGpr(X17, 15, false)
		a.CmpImm32(X17, 0)
		return a64.CondNE
	case 163: // i32x4.all_true
		a.NeonUminvS(15, r)
		a.FmovToGpr(X17, 15, false)
		a.CmpImm32(X17, 0)
		return a64.CondNE
	case 195: // i64x2.all_true
		a.NeonCmeqZero(15, r, 8)
		a.NeonUmaxpS(15, 15, 15)
		a.FmovToGpr(X17, 15, true)
		a.CmpImm64(X17, 0)
		return a64.CondEQ
	}
	return a64.CondNE
}

func (e *irEmitter) emitV128Unary(nid uint16, nd *irNode) {
	a := e.f.a
	sub := nd.imm32

	// 2-way i8x16.bitmask reduction: (p01) -> i32
	if sub == irV128SubBitmaskReduce32 {
		r01 := e.loadFP(nd.arg0, 1)
		e.clobberScratchFP()
		a.NeonAddpB(31, r01, r01)
		a.NeonAddpB(31, 31, 31)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, 31, false)
		e.commitGP(nd, d)
		return
	}

	// Conditions (any_true / all_true)
	if irIsV128CondOp(nd) {
		cc := e.emitV128CondToFlags(nid)
		if e.flagsOnly == nil || !e.flagsOnly[nid] {
			d := e.destGP(nd, X1)
			a.Cset32(d, cc)
			e.commitGP(nd, d)
		}
		e.flagsBoolValid = true
		e.flagsBoolNode = nid
		e.flagsBoolCond = cc
		return
	}

	// Unary compare against zero (strength-reduced from eq/ne with zero v128.const)
	switch sub {
	case 35, 36, 45, 46, 55, 56, 214, 215:
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		bytes := 1
		switch sub {
		case 45, 46:
			bytes = 2
		case 55, 56:
			bytes = 4
		case 214, 215:
			bytes = 8
		}
		a.NeonCmeqZero(d, r0, bytes)
		if sub == 36 || sub == 46 || sub == 56 || sub == 215 {
			a.NeonNot16b(d, d)
		}
		e.commitFP(nd, d)
		return
	}

	// simdRecipes unary
	if sub < uint32(len(simdRecipes)) {
		if recipe := simdRecipes[sub]; recipe != 0 && recipe&simdRecipeUnary != 0 {
			r0 := e.loadFP(nd.arg0, 1)
			d := e.destFP(nd, 1)
			word := uint32(recipe) &^ 31
			a.NeonRecipe(word, d, r0, 0)
			if follow := uint32(recipe >> 32); follow != 0 {
				a.NeonRecipe(follow, d, d, 0)
			}
			e.commitFP(nd, d)
			return
		}
	}

	switch sub {
	case 77: // v128.not
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonNot16b(d, r0)
		e.commitFP(nd, d)

	case 15, 16, 17, 18: // integer splat
		if sub == 15 {
			if a0 := &e.ir.nodes[nd.arg0]; a0.op == irConstI32 {
				d := e.destFP(nd, 1)
				a.NeonMoviB(d, uint8(a0.imm64))
				e.commitFP(nd, d)
				return
			}
		}
		r0 := e.loadGP(nd.arg0, X1)
		d := e.destFP(nd, 1)
		switch sub {
		case 15:
			a.NeonDupGprB(d, r0)
		case 16:
			a.NeonDupGprH(d, r0)
		case 17:
			a.NeonDupGprS(d, r0)
		case 18:
			a.NeonDupGprD(d, r0)
		}
		e.commitFP(nd, d)

	case 19, 20: // float splat
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		if sub == 19 {
			a.NeonDupS(d, r0)
		} else {
			a.NeonDupD(d, r0)
		}
		e.commitFP(nd, d)

	case 21, 22, 24, 25, 27, 29: // integer extract_lane
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destGP(nd, X1)
		lane := nd.sub
		switch sub {
		case 21:
			a.NeonUmovB(d, r0, lane)
			a.Sxtb(d, d, true)
		case 22:
			a.NeonUmovB(d, r0, lane)
		case 24:
			a.NeonUmovH(d, r0, lane)
			a.Sxth(d, d, true)
		case 25:
			a.NeonUmovH(d, r0, lane)
		case 27:
			a.NeonUmovS(d, r0, lane)
		case 29:
			a.NeonUmovD(d, r0, lane)
		}
		e.commitGP(nd, d)

	case 31, 33: // float extract_lane
		r0 := e.loadFP(nd.arg0, 1)
		d := e.destFP(nd, 1)
		lane := nd.sub
		if sub == 31 {
			if lane != 0 {
				a.NeonDupLaneS(d, r0, lane)
			} else if d != r0 {
				a.FmovReg(d, r0, false)
			}
		} else {
			if lane != 0 {
				a.NeonDupLaneD(d, r0, lane)
			} else if d != r0 {
				a.FmovReg(d, r0, true)
			}
		}
		e.commitFP(nd, d)

	case 196: // i64x2.bitmask
		r0 := e.loadFP(nd.arg0, 1)
		e.clobberScratchFP()
		e.clobberGP(X17)
		a.NeonUshrD(31, r0, 63)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, 31, true)
		a.NeonUmovD(X17, 31, 1)
		a.LslImm(X17, X17, 1, true)
		a.Orr32(d, d, X17)
		e.commitGP(nd, d)
	}
}

// Internal RailIR v128 sub-opcodes (above Wasm 0xfd range) for multi-vector
// NEON bitmask tree reductions (2x -> i32 in 6 insns, 4x -> i64 in 9 insns).
const (
	irV128SubBitmaskPair     uint32 = 0x1001 // irV128Ternary(v0, v1, pow2) -> mtV128: addp.16b(mask(v0), mask(v1))
	irV128SubBitmaskReduce64 uint32 = 0x1002 // irV128Binary(p01, p23) -> mtI64: 2x addp.16b + fmov xD, d31
	irV128SubBitmaskReduce32 uint32 = 0x1003 // irV128Unary(p01) -> mtI32: 2x addp.16b + fmov wD, s31
)

// peepholeSIMDBitmask applies general NEON bitmask optimizations before DCE/LICM:
//  1. Multi-way i8x16.bitmask tree reductions:
//     - 4-way -> i64: or/add/xor of ext(bm(v0)), ext(bm(v1))<<16, ext(bm(v2))<<32, ext(bm(v3))<<48
//     - 2-way -> i32: or/add/xor of bm(v0), bm(v1)<<16
//  2. Boolean-only compare-mask bitmask:
//     if a bitmask on a known compare-mask vector (lanes 0x00/0xFF) is only tested
//     against zero (branch cond, eqz, ==0, !=0, select cond), rewrite it to v128.any_true
//     which fuses to umaxp.4s + fmov + cbz/cbnz (3 insns instead of 6).
func (f *irFunc) peepholeSIMDBitmask() {
	if !f.hasV128 {
		return
	}
	nNodes := len(f.nodes)

	// Unwrap optional i64.extend_i32_u / i64.extend_i32_s and match i8x16.bitmask (irV128Binary, sub=100).
	matchBM8 := func(v uint16, allowExtend bool) (uint16, bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return 0, false
		}
		if allowExtend && (nd.op == irI64ExtendI32U || nd.op == irI64ExtendI32S) {
			v = nd.arg0
			if v == railIRNoVal || int(v) >= nNodes {
				return 0, false
			}
			nd = &f.nodes[v]
			if nd.dead {
				return 0, false
			}
		}
		if nd.op == irV128Binary && nd.imm32 == 100 && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			return v, true
		}
		return 0, false
	}

	isCombine64 := func(op irOp) bool {
		return op == irI64Or || op == irI64Add || op == irI64Xor
	}
	isCombine32 := func(op irOp) bool {
		return op == irI32Or || op == irI32Add || op == irI32Xor
	}

	var flatten64 func(v uint16, out []uint16, maxT int) []uint16
	flatten64 = func(v uint16, out []uint16, maxT int) []uint16 {
		if len(out) >= maxT || v == railIRNoVal || int(v) >= nNodes {
			return append(out, v)
		}
		nd := &f.nodes[v]
		if !nd.dead && isCombine64(nd.op) {
			out = flatten64(nd.arg0, out, maxT)
			if len(out) >= maxT {
				return out
			}
			return flatten64(nd.arg1, out, maxT)
		}
		return append(out, v)
	}

	needSshr := func(bmID uint16) uint8 {
		if f.nodes[bmID].sub == 0 {
			return 1
		}
		return 0
	}

	// Pass 1a: 4-way i8x16.bitmask -> i64 tree reduction.
	// Pass 1b: 2-way i8x16.bitmask -> i32 pair reduction.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if isCombine64(nd.op) {
				var termsBuf [5]uint16
				terms := flatten64(nid, termsBuf[:0], 5)
				if len(terms) != 4 {
					continue
				}
				var bm [4]uint16
				var seen uint8
				ok := true
				for _, t := range terms {
					if t == railIRNoVal || int(t) >= len(f.nodes) {
						ok = false
						break
					}
					tn := &f.nodes[t]
					if tn.dead {
						ok = false
						break
					}
					var shift uint64
					inner := t
					if tn.op == irI64Shl && tn.arg1 != railIRNoVal && int(tn.arg1) < len(f.nodes) {
						cn := &f.nodes[tn.arg1]
						if cn.op == irConstI64 {
							shift = cn.imm64 & 63
							inner = tn.arg0
						}
					}
					if shift != 0 && shift != 16 && shift != 32 && shift != 48 {
						ok = false
						break
					}
					slot := shift >> 4
					if seen&(1<<slot) != 0 {
						ok = false
						break
					}
					bmID, isBM := matchBM8(inner, true)
					if !isBM {
						ok = false
						break
					}
					seen |= 1 << slot
					bm[slot] = bmID
				}
				if !ok || seen != 0x0f || len(f.nodes)+2 >= int(railIRNoVal) {
					continue
				}
				pow2 := f.nodes[bm[0]].arg1
				p01ID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:    irV128Ternary,
					typ:   mtV128,
					sub:   needSshr(bm[0]) | (needSshr(bm[1]) << 1),
					imm32: irV128SubBitmaskPair,
					arg0:  f.nodes[bm[0]].arg0,
					arg1:  f.nodes[bm[1]].arg0,
					arg2:  pow2,
					block: bid,
				})
				p23ID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:    irV128Ternary,
					typ:   mtV128,
					sub:   needSshr(bm[2]) | (needSshr(bm[3]) << 1),
					imm32: irV128SubBitmaskPair,
					arg0:  f.nodes[bm[2]].arg0,
					arg1:  f.nodes[bm[3]].arg0,
					arg2:  pow2,
					block: bid,
				})
				// Rewrite nid in-place to irV128SubBitmaskReduce64(p01, p23).
				nd = &f.nodes[nid]
				nd.op = irV128Binary
				nd.typ = mtI64
				nd.sub = 0
				nd.imm32 = irV128SubBitmaskReduce64
				nd.arg0 = p01ID
				nd.arg1 = p23ID
				nd.arg2 = railIRNoVal
				// Insert p01ID, p23ID immediately before nid in b.nodes.
				b.nodes = append(b.nodes, 0, 0)
				copy(b.nodes[ni+2:], b.nodes[ni:len(b.nodes)-2])
				b.nodes[ni] = p01ID
				b.nodes[ni+1] = p23ID
				ni += 2
			} else if isCombine32(nd.op) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && len(f.nodes)+1 < int(railIRNoVal) {
				matchPair32 := func(loCand, hiCand uint16) (uint16, uint16, bool) {
					bm0, ok0 := matchBM8(loCand, false)
					if !ok0 || int(hiCand) >= len(f.nodes) {
						return 0, 0, false
					}
					hn := &f.nodes[hiCand]
					if hn.dead || hn.op != irI32Shl || hn.arg1 == railIRNoVal || int(hn.arg1) >= len(f.nodes) {
						return 0, 0, false
					}
					cn := &f.nodes[hn.arg1]
					if cn.op != irConstI32 || (cn.imm64&31) != 16 {
						return 0, 0, false
					}
					bm1, ok1 := matchBM8(hn.arg0, false)
					if !ok1 {
						return 0, 0, false
					}
					return bm0, bm1, true
				}
				bm0, bm1, matched := matchPair32(nd.arg0, nd.arg1)
				if !matched {
					bm0, bm1, matched = matchPair32(nd.arg1, nd.arg0)
				}
				if !matched {
					continue
				}
				pow2 := f.nodes[bm0].arg1
				p01ID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:    irV128Ternary,
					typ:   mtV128,
					sub:   needSshr(bm0) | (needSshr(bm1) << 1),
					imm32: irV128SubBitmaskPair,
					arg0:  f.nodes[bm0].arg0,
					arg1:  f.nodes[bm1].arg0,
					arg2:  pow2,
					block: bid,
				})
				nd = &f.nodes[nid]
				nd.op = irV128Unary
				nd.typ = mtI32
				nd.sub = 0
				nd.imm32 = irV128SubBitmaskReduce32
				nd.arg0 = p01ID
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				b.nodes = append(b.nodes, 0)
				copy(b.nodes[ni+1:], b.nodes[ni:len(b.nodes)-1])
				b.nodes[ni] = p01ID
				ni++
			}
		}
	}

	// Pass 2: Rewrite compare-mask bitmask nodes whose ONLY uses are zero/non-zero tests
	// into v128.any_true (which fuses directly to umaxp.4s + fmov + cbz/cbnz).
	nCur := len(f.nodes)
	var candCount int
	for i := 0; i < nCur; i++ {
		nd := &f.nodes[i]
		if !nd.dead && nd.op == irV128Binary && (nd.imm32 == 100 || nd.imm32 == 132 || nd.imm32 == 164) && nd.sub == 1 {
			candCount++
		}
	}
	if candCount == 0 {
		return
	}
	// bit 0: has any use; bit 1: has a non-boolean-zero use (disqualified).
	useFlags := make([]uint8, nCur)
	markUse := func(v uint16, boolOnly bool) {
		if v == railIRNoVal || int(v) >= nCur {
			return
		}
		useFlags[v] |= 1
		if !boolOnly {
			useFlags[v] |= 2
		}
	}
	isConstZero32 := func(v uint16) bool {
		return v != railIRNoVal && int(v) < nCur && f.nodes[v].op == irConstI32 && f.nodes[v].imm64 == 0
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				markUse(f.phiInputs[p.inStart+uint32(i)].val, false)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irI32Eqz:
				markUse(nd.arg0, true)
			case irI32Eq, irI32Ne:
				if isConstZero32(nd.arg1) {
					markUse(nd.arg0, true)
				} else if isConstZero32(nd.arg0) {
					markUse(nd.arg1, true)
				} else {
					markUse(nd.arg0, false)
					markUse(nd.arg1, false)
				}
			case irSelect:
				markUse(nd.arg0, false)
				markUse(nd.arg1, false)
				markUse(nd.arg2, true)
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					markUse(f.extraArgs[nd.arg0+i], false)
				}
			case irMemCopy, irMemFill, irV128Ternary:
				markUse(nd.arg0, false)
				markUse(nd.arg1, false)
				markUse(nd.arg2, false)
			case irLoad:
				markUse(nd.arg0, false)
				if nd.sub&irMemConstBaseFlag != 0 {
					markUse(nd.arg2, false)
				}
			case irStore:
				markUse(nd.arg0, false)
				markUse(nd.arg1, false)
				if nd.sub&irMemConstBaseFlag != 0 {
					markUse(nd.arg2, false)
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
			default:
				markUse(nd.arg0, false)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					markUse(nd.arg1, false)
				}
			}
		}
		if b.termCond != railIRNoVal {
			markUse(b.termCond, b.term == irTermBranch)
		}
	}
	for i := 0; i < nCur; i++ {
		if useFlags[i] != 1 {
			continue
		}
		nd := &f.nodes[i]
		if !nd.dead && nd.op == irV128Binary && (nd.imm32 == 100 || nd.imm32 == 132 || nd.imm32 == 164) && nd.sub == 1 {
			nd.op = irV128Unary
			nd.typ = mtI32
			nd.sub = 0
			nd.imm32 = 83 // v128.any_true
			nd.arg1 = railIRNoVal
			nd.arg2 = railIRNoVal
		}
	}
}

func (e *irEmitter) emitV128Binary(nd *irNode) {
	a := e.f.a
	sub := nd.imm32

	// 4-way i8x16.bitmask reduction: (p01, p23) -> i64
	if sub == irV128SubBitmaskReduce64 {
		r01 := e.loadFP(nd.arg0, 1)
		r23 := e.loadFP(nd.arg1, 15)
		e.clobberScratchFP()
		a.NeonAddpB(31, r01, r23)
		a.NeonAddpB(31, 31, 31)
		d := e.destGP(nd, X1)
		a.FmovToGpr(d, 31, true)
		e.commitGP(nd, d)
		return
	}

	// bitmask (i8x16, i16x8, i32x4) with hoisted pow2 mask in arg1
	if sub == 100 || sub == 132 || sub == 164 {
		rV := e.loadFP(nd.arg0, 1)
		rM := e.loadFP(nd.arg1, 15)
		e.clobberScratchFP()
		src := rV
		if nd.sub == 0 {
			switch sub {
			case 100:
				a.NeonSshrB(31, rV, 7)
			case 132:
				a.NeonSshrH(31, rV, 15)
			case 164:
				a.NeonSshrS(31, rV, 31)
			}
			src = 31
		}
		a.NeonAnd16b(31, src, rM)
		d := e.destGP(nd, X1)
		switch sub {
		case 100:
			a.NeonAddpB(31, 31, 31)
			a.NeonAddpB(31, 31, 31)
			a.NeonAddpB(31, 31, 31)
			a.NeonUmovH(d, 31, 0)
		case 132:
			a.NeonAddvH(31, 31)
			a.FmovToGpr(d, 31, false)
		case 164:
			a.NeonAddvS(31, 31)
			a.FmovToGpr(d, 31, false)
		}
		e.commitGP(nd, d)
		return
	}

	// replace_lane
	switch sub {
	case 23, 26, 28, 30:
		rV := e.loadFP(nd.arg0, 1)
		rS := e.loadGP(nd.arg1, X1)
		d := e.destFP(nd, 1)
		if d != rV {
			a.NeonMov16b(d, rV)
		}
		lane := nd.sub
		switch sub {
		case 23:
			a.NeonInsB(d, rS, lane)
		case 26:
			a.NeonInsH(d, rS, lane)
		case 28:
			a.NeonInsS(d, rS, lane)
		case 30:
			a.NeonInsD(d, rS, lane)
		}
		e.commitFP(nd, d)
		return
	case 32, 34:
		rV := e.loadFP(nd.arg0, 1)
		rS := e.loadFP(nd.arg1, 15)
		d := e.destFP(nd, 1)
		if d == rS && d != rV {
			a.NeonMov16b(31, rS)
			rS = 31
		}
		if d != rV {
			a.NeonMov16b(d, rV)
		}
		if sub == 32 {
			a.NeonInsLaneS(d, nd.sub, rS)
		} else {
			a.NeonInsLaneD(d, nd.sub, rS)
		}
		e.commitFP(nd, d)
		return
	}

	// Vector shifts
	switch sub {
	case 107, 108, 109, 139, 140, 141, 171, 172, 173, 203, 204, 205:
		e.emitV128Shift(nd)
		return
	}

	// Binary simdRecipes
	if sub < uint32(len(simdRecipes)) {
		if recipe := simdRecipes[sub]; recipe != 0 && recipe&simdRecipeBinary != 0 {
			rA := e.loadFP(nd.arg0, 1)
			rB := e.loadFP(nd.arg1, 15)
			d := e.destFP(nd, 1)
			word := uint32(recipe) &^ 31
			lhs, rhs := rA, rB
			if recipe&simdRecipeSwap != 0 {
				lhs, rhs = rB, rA
			}
			a.NeonRecipe(word, d, lhs, rhs)
			if recipe&simdRecipeInvert != 0 {
				a.NeonNot16b(d, d)
			}
			e.commitFP(nd, d)
			return
		}
	}

	// Remaining v128, v128 -> v128 binary ops
	rA := e.loadFP(nd.arg0, 1)
	rB := e.loadFP(nd.arg1, 15)
	d := e.destFP(nd, 1)

	switch sub {
	case 13: // general 2-vector i8x16.shuffle
		e.emitV128Shuffle2(d, rA, rB, e.ir.v128Consts[uint32(nd.imm64)])
	case 14: // i8x16.swizzle
		a.NeonTbl(d, rA, rB)
	case 78: // v128.and
		a.NeonAnd16b(d, rA, rB)
	case 65:
		a.NeonFcmp(d, rA, rB, false, vfcmpEqOQ)
	case 66:
		a.NeonFcmp(d, rA, rB, false, vfcmpEqOQ)
		a.NeonNot16b(d, d) // ne = not(eq); the encoder has no native FCMNE
	case 67:
		a.NeonFcmp(d, rA, rB, false, vfcmpLtOQ)
	case 68:
		a.NeonFcmp(d, rA, rB, false, vfcmpGtOQ)
	case 69:
		a.NeonFcmp(d, rA, rB, false, vfcmpLeOQ)
	case 70:
		a.NeonFcmp(d, rA, rB, false, vfcmpGeOQ)
	case 71:
		a.NeonFcmp(d, rA, rB, true, vfcmpEqOQ)
	case 72:
		a.NeonFcmp(d, rA, rB, true, vfcmpEqOQ)
		a.NeonNot16b(d, d) // ne = not(eq); the encoder has no native FCMNE
	case 73:
		a.NeonFcmp(d, rA, rB, true, vfcmpLtOQ)
	case 74:
		a.NeonFcmp(d, rA, rB, true, vfcmpGtOQ)
	case 75:
		a.NeonFcmp(d, rA, rB, true, vfcmpLeOQ)
	case 76:
		a.NeonFcmp(d, rA, rB, true, vfcmpGeOQ)
	case 101, 102, 133, 134: // narrow
		var loOp, hiOp func(dst, n Reg)
		switch sub {
		case 101:
			loOp, hiOp = a.NeonSqxtnBfromH, a.NeonSqxtn2BfromH
		case 102:
			loOp, hiOp = a.NeonSqxtunBfromH, a.NeonSqxtun2BfromH
		case 133:
			loOp, hiOp = a.NeonSqxtnHfromS, a.NeonSqxtn2HfromS
		case 134:
			loOp, hiOp = a.NeonSqxtunHfromS, a.NeonSqxtun2HfromS
		}
		if d == rB {
			loOp(31, rA)
			hiOp(31, rB)
			a.NeonMov16b(d, 31)
		} else {
			loOp(d, rA)
			hiOp(d, rB)
		}
	case 130: // i16x8.q15mulr_sat_s
		a.NeonSqrdmulhH(d, rA, rB)
	case 186: // i32x4.dot_i16x8_s
		a.NeonSmullSfromH(31, rA, rB)
		a.NeonSmull2SfromH(d, rA, rB)
		a.NeonAddpS(d, 31, d)
	case 213: // i64x2.mul
		e.clobberScratchFP()
		a.NeonRev64S(31, rB)
		a.NeonMulS(31, 31, rA)
		a.NeonUaddlpDfromS(31, 31)
		a.NeonShlD(31, 31, 32)
		a.NeonXtnSfromD(1, rA)
		a.NeonXtnSfromD(15, rB)
		a.NeonUmlalDfromS(31, 1, 15)
		if d != 31 {
			a.NeonMov16b(d, 31)
		}
	case 216: // i64x2.lt_s
		a.NeonCmgtD(d, rB, rA)
	case 217: // i64x2.gt_s
		a.NeonCmgtD(d, rA, rB)
	case 218: // i64x2.le_s
		a.NeonCmgeD(d, rB, rA)
	case 219: // i64x2.ge_s
		a.NeonCmgeD(d, rA, rB)
	case 220: // i64x2.extmul_low_i32x4_s
		a.NeonSmullDfromS(d, rA, rB)
	case 221: // i64x2.extmul_high_i32x4_s
		a.NeonSmull2DfromS(d, rA, rB)
	case 222: // i64x2.extmul_low_i32x4_u
		a.NeonUmullDfromS(d, rA, rB)
	case 223: // i64x2.extmul_high_i32x4_u
		a.NeonUmull2DfromS(d, rA, rB)
	case 232:
		a.NeonFmin(d, rA, rB, false)
	case 233:
		a.NeonFmax(d, rA, rB, false)
	case 244:
		a.NeonFmin(d, rA, rB, true)
	case 245:
		a.NeonFmax(d, rA, rB, true)
	case 234, 235, 246, 247: // pmin / pmax
		f64 := sub == 246 || sub == 247
		pred := byte(vfcmpLtOQ)
		if sub == 235 || sub == 247 {
			pred = vfcmpGtOQ
		}
		a.NeonFcmp(31, rB, rA, f64, pred)
		a.NeonBsl16b(31, rB, rA)
		a.NeonMov16b(d, 31)
	}
	e.commitFP(nd, d)
}

func (e *irEmitter) emitV128Shuffle2(d, rA, rB Reg, laneWords [2]uint64) {
	a := e.f.a
	var lanes [16]byte
	binary.LittleEndian.PutUint64(lanes[0:8], laneWords[0])
	binary.LittleEndian.PutUint64(lanes[8:16], laneWords[1])

	if off, ok := i8x16ExtOffset(lanes); ok {
		a.NeonExt16b(d, rA, rB, off)
		return
	}
	switch lanes {
	case i8x16Zip1D:
		a.NeonZip1D(d, rA, rB)
		return
	case i8x16Zip2D:
		a.NeonZip2D(d, rA, rB)
		return
	case i8x16Zip1S:
		a.NeonZip1S(d, rA, rB)
		return
	case i8x16Zip2S:
		a.NeonZip2S(d, rA, rB)
		return
	}

	var aMask, bMask [16]byte
	for i := range 16 {
		if lanes[i] < 16 {
			aMask[i] = lanes[i]
			bMask[i] = 0x80
		} else {
			aMask[i] = 0x80
			bMask[i] = lanes[i] - 16
		}
	}
	// Carefully avoid clobbering rA/rB (which might be in V1/V15 if spilled).
	// Save rA/rB if needed? No: V31 is always free, and once we compute partA into d
	// (if d != rB) or V31, we can compute partB.
	// Use V31 for maskA -> partA, then if d != rB put partA into d and compute partB in V31.
	aLo := binary.LittleEndian.Uint64(aMask[0:8])
	aHi := binary.LittleEndian.Uint64(aMask[8:16])
	bLo := binary.LittleEndian.Uint64(bMask[0:8])
	bHi := binary.LittleEndian.Uint64(bMask[8:16])
	e.clobberScratchFP()
	if d != rB {
		e.emitV128ConstBits(31, aLo, aHi)
		a.NeonTbl(d, rA, 31)
		e.emitV128ConstBits(31, bLo, bHi)
		a.NeonTbl(31, rB, 31)
		a.NeonOrr16b(d, d, 31)
		return
	}
	// d == rB: compute partB first (reads rB), put in V31, then overwrite d with partA.
	e.emitV128ConstBits(31, bLo, bHi)
	a.NeonTbl(31, rB, 31)
	if rA == d {
		// unreachable since lhs == rhs handled by swizzle, but safe:
		a.NeonMov16b(d, 31)
		return
	}
	// Need a second scratch for maskA without clobbering V31 or rA.
	// rB is no longer needed; if rA != 15 use 15, else use 1.
	mTmp := Reg(15)
	if rA == 15 {
		mTmp = 1
	}
	e.emitV128ConstBits(mTmp, aLo, aHi)
	a.NeonTbl(d, rA, mTmp)
	a.NeonOrr16b(d, d, 31)
}

func (e *irEmitter) emitV128Shift(nd *irNode) {
	a := e.f.a
	sub := nd.imm32
	rV := e.loadFP(nd.arg0, 1)
	d := e.destFP(nd, 1)

	var mask uint32
	var right bool
	switch sub {
	case 107:
		mask, right = 7, false
	case 108, 109:
		mask, right = 7, true
	case 139:
		mask, right = 15, false
	case 140, 141:
		mask, right = 15, true
	case 171:
		mask, right = 31, false
	case 172, 173:
		mask, right = 31, true
	case 203:
		mask, right = 63, false
	case 204, 205:
		mask, right = 63, true
	}

	if cntNd := &e.ir.nodes[nd.arg1]; cntNd.op == irConstI32 {
		sh := uint8(uint32(cntNd.imm64) & mask)
		if sh == 0 {
			if d != rV {
				a.NeonMov16b(d, rV)
			}
			e.commitFP(nd, d)
			return
		}
		switch sub {
		case 107:
			a.NeonShlB(d, rV, sh)
		case 108:
			a.NeonSshrB(d, rV, sh)
		case 109:
			a.NeonUshrB(d, rV, sh)
		case 139:
			a.NeonShlH(d, rV, sh)
		case 140:
			a.NeonSshrH(d, rV, sh)
		case 141:
			a.NeonUshrH(d, rV, sh)
		case 171:
			a.NeonShlS(d, rV, sh)
		case 172:
			a.NeonSshrS(d, rV, sh)
		case 173:
			a.NeonUshrS(d, rV, sh)
		case 203:
			a.NeonShlD(d, rV, sh)
		case 204:
			a.NeonSshrD(d, rV, sh)
		case 205:
			a.NeonUshrD(d, rV, sh)
		}
		e.commitFP(nd, d)
		return
	}

	rCnt := e.loadGP(nd.arg1, X1)
	e.clobberGP(X17)
	a.AndImm32(X17, rCnt, mask)
	if right {
		a.Sub32(X17, a64.XZR, X17)
	}
	switch sub {
	case 107, 108, 109:
		a.NeonDupGprB(31, X17)
	case 139, 140, 141:
		a.NeonDupGprH(31, X17)
	case 171, 172, 173:
		a.NeonDupGprS(31, X17)
	case 203, 204, 205:
		a.NeonDupGprD(31, X17)
	}
	switch sub {
	case 107:
		a.NeonUshlB(d, rV, 31)
	case 108:
		a.NeonSshrvB(d, rV, 31)
	case 109:
		a.NeonUshrvB(d, rV, 31)
	case 139:
		a.NeonUshlH(d, rV, 31)
	case 140:
		a.NeonSshrvH(d, rV, 31)
	case 141:
		a.NeonUshrvH(d, rV, 31)
	case 171:
		a.NeonUshlS(d, rV, 31)
	case 172:
		a.NeonSshrvS(d, rV, 31)
	case 173:
		a.NeonUshrvS(d, rV, 31)
	case 203:
		a.NeonUshlD(d, rV, 31)
	case 204:
		a.NeonSshrvD(d, rV, 31)
	case 205:
		a.NeonUshrvD(d, rV, 31)
	}
	e.commitFP(nd, d)
}

func (e *irEmitter) emitV128Ternary(nd *irNode) {
	a := e.f.a
	if nd.imm32 == irV128SubBitmaskPair {
		rA := e.loadFP(nd.arg0, 1)
		rB := e.loadFP(nd.arg1, 15)
		mNd := &e.ir.nodes[nd.arg2]
		if mNd.physReg != regNone {
			rM := mNd.physReg
			d := e.destFP(nd, 1)
			e.clobberScratchFP()
			if nd.sub&2 != 0 {
				a.NeonSshrB(31, rB, 7)
				a.NeonAnd16b(31, 31, rM)
			} else {
				a.NeonAnd16b(31, rB, rM)
			}
			if nd.sub&1 != 0 {
				tA := d
				if tA == rM {
					tA = 15
				}
				a.NeonSshrB(tA, rA, 7)
				a.NeonAnd16b(d, tA, rM)
			} else {
				a.NeonAnd16b(d, rA, rM)
			}
			a.NeonAddpB(d, d, 31)
			e.commitFP(nd, d)
			return
		}
		a.LdrQ(31, SP, e.spillOff(mNd.homeSlot))
		e.clobberScratchFP()
		if nd.sub&1 != 0 {
			a.NeonSshrB(1, rA, 7)
			a.NeonAnd16b(1, 1, 31)
		} else {
			a.NeonAnd16b(1, rA, 31)
		}
		if nd.sub&2 != 0 {
			a.NeonSshrB(15, rB, 7)
			a.NeonAnd16b(15, 15, 31)
		} else {
			a.NeonAnd16b(15, rB, 31)
		}
		d := e.destFP(nd, 1)
		a.NeonAddpB(d, 1, 15)
		e.commitFP(nd, d)
		return
	}
	if nd.imm32 != 82 { // v128.bitselect
		return
	}
	// Load all 3 operands without colliding scratches (V1, V15, V31).
	rA := e.loadFP(nd.arg0, 1)
	rB := e.loadFP(nd.arg1, 15)
	var rM Reg
	mNd := &e.ir.nodes[nd.arg2]
	if mNd.physReg != regNone {
		rM = mNd.physReg
	} else {
		a.LdrQ(31, SP, e.spillOff(mNd.homeSlot))
		rM = 31
	}
	d := e.destFP(nd, 1)
	if d != rA && d != rB {
		if d != rM {
			a.NeonMov16b(d, rM)
		}
		a.NeonBsl16b(d, rA, rB)
	} else {
		if rM != 31 {
			a.NeonMov16b(31, rM)
		}
		a.NeonBsl16b(31, rA, rB)
		a.NeonMov16b(d, 31)
	}
	e.commitFP(nd, d)
}

func (e *irEmitter) emitV128Load(nd *irNode, sub uint8, base Reg, disp int32, useIdx bool, idxReg Reg) {
	a := e.f.a
	d := e.destFP(nd, 1)
	switch sub {
	case irMemV128:
		if useIdx {
			if nd.sub&irMemScaledIdxFlag != 0 {
				a.LdrQIdxUXTWScaled(d, base, idxReg)
			} else {
				a.LdrQIdxUXTW(d, base, idxReg)
			}
		} else {
			a.LdrQ(d, base, disp)
		}
	case irMemV128Load8x8S, irMemV128Load8x8U,
		irMemV128Load16x4S, irMemV128Load16x4U,
		irMemV128Load32x2S, irMemV128Load32x2U:
		if useIdx {
			if nd.sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, true)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, true)
			}
		} else {
			a.FLoadDisp(d, base, disp, true)
		}
		var recipeIdx uint32
		switch sub {
		case irMemV128Load8x8S:
			recipeIdx = 135
		case irMemV128Load8x8U:
			recipeIdx = 137
		case irMemV128Load16x4S:
			recipeIdx = 167
		case irMemV128Load16x4U:
			recipeIdx = 169
		case irMemV128Load32x2S:
			recipeIdx = 199
		case irMemV128Load32x2U:
			recipeIdx = 201
		}
		a.NeonRecipe(uint32(simdRecipes[recipeIdx])&^31, d, d, 0)
	case irMemV128Load8Splat, irMemV128Load16Splat, irMemV128Load32Splat, irMemV128Load64Splat:
		e.clobberGP(X17)
		sz := irMemSizeBytes(sub)
		if useIdx {
			if nd.sub&irMemScaledIdxFlag != 0 {
				a.LdrIdxUXTWScaled(X17, base, idxReg, sz, false, sz == 8)
			} else {
				a.LdrIdxUXTW(X17, base, idxReg, sz, false, sz == 8)
			}
		} else {
			switch sz {
			case 1:
				a.Ldrb(X17, base, uint32(disp))
			case 2:
				a.Ldrh(X17, base, uint32(disp))
			case 4:
				if disp%4 != 0 {
					a.Ldur32(X17, base, disp)
				} else {
					a.Load32(X17, base, uint32(disp))
				}
			case 8:
				if disp%8 != 0 {
					a.Ldur64(X17, base, disp)
				} else {
					a.Load64(X17, base, uint32(disp))
				}
			}
		}
		switch sz {
		case 1:
			a.NeonDupGprB(d, X17)
		case 2:
			a.NeonDupGprH(d, X17)
		case 4:
			a.NeonDupGprS(d, X17)
		case 8:
			a.NeonDupGprD(d, X17)
		}
	case irMemV128Load32Zero, irMemV128Load64Zero:
		f64 := sub == irMemV128Load64Zero
		if useIdx {
			if nd.sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, f64)
			}
		} else {
			a.FLoadDisp(d, base, disp, f64)
		}
	}
	e.commitFP(nd, d)
}

func (e *irEmitter) emitV128Store(nd *irNode, base Reg, disp int32, useIdx bool, idxReg Reg) {
	a := e.f.a
	v := e.loadFP(nd.arg1, 15)
	if useIdx {
		if nd.sub&irMemScaledIdxFlag != 0 {
			a.StrQIdxUXTWScaled(v, base, idxReg)
		} else {
			a.StrQIdxUXTW(v, base, idxReg)
		}
	} else {
		a.StrQ(base, disp, v)
	}
}
