// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"encoding/binary"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Synthetic v128 bitmask-combining sub-opcodes emitted by PeepholeSIMDBitmask.
const (
	V128SubBitmaskPair     uint32 = 0x1001 // OpV128Ternary(v0, v1, pow2) -> MtV128
	V128SubBitmaskReduce64 uint32 = 0x1002 // OpV128Binary(p01, p23) -> MtI64
	V128SubBitmaskReduce32 uint32 = 0x1003 // OpV128Unary(p01) -> MtI32
)

const (
	v128ArityUnary  uint8 = 1
	v128ArityBinary uint8 = 2
)

// v128OpArity classifies standard Wasm 0xfd vector ops handled uniformly by
// unary/binary v128 lowering (arch-independent replacement for backend recipe tables).
var v128OpArity = [275]uint8{
	35: v128ArityBinary, 36: v128ArityBinary, 37: v128ArityBinary, 38: v128ArityBinary, 39: v128ArityBinary,
	40: v128ArityBinary, 41: v128ArityBinary, 42: v128ArityBinary, 43: v128ArityBinary, 44: v128ArityBinary,
	45: v128ArityBinary, 46: v128ArityBinary, 47: v128ArityBinary, 48: v128ArityBinary, 49: v128ArityBinary,
	50: v128ArityBinary, 51: v128ArityBinary, 52: v128ArityBinary, 53: v128ArityBinary, 54: v128ArityBinary,
	55: v128ArityBinary, 56: v128ArityBinary, 57: v128ArityBinary, 58: v128ArityBinary, 59: v128ArityBinary,
	60: v128ArityBinary, 61: v128ArityBinary, 62: v128ArityBinary, 63: v128ArityBinary, 64: v128ArityBinary,
	79: v128ArityBinary, 80: v128ArityBinary, 81: v128ArityBinary,
	94: v128ArityUnary, 95: v128ArityUnary, 96: v128ArityUnary, 97: v128ArityUnary, 98: v128ArityUnary,
	103: v128ArityUnary, 104: v128ArityUnary, 105: v128ArityUnary, 106: v128ArityUnary,
	110: v128ArityBinary, 111: v128ArityBinary, 112: v128ArityBinary, 113: v128ArityBinary, 114: v128ArityBinary, 115: v128ArityBinary,
	116: v128ArityUnary, 117: v128ArityUnary,
	118: v128ArityBinary, 119: v128ArityBinary, 120: v128ArityBinary, 121: v128ArityBinary,
	122: v128ArityUnary, 123: v128ArityBinary,
	124: v128ArityUnary, 125: v128ArityUnary, 126: v128ArityUnary, 127: v128ArityUnary,
	128: v128ArityUnary, 129: v128ArityUnary,
	135: v128ArityUnary, 136: v128ArityUnary, 137: v128ArityUnary, 138: v128ArityUnary,
	142: v128ArityBinary, 143: v128ArityBinary, 144: v128ArityBinary, 145: v128ArityBinary, 146: v128ArityBinary, 147: v128ArityBinary,
	148: v128ArityUnary, 149: v128ArityBinary, 150: v128ArityBinary, 151: v128ArityBinary, 152: v128ArityBinary, 153: v128ArityBinary,
	155: v128ArityBinary, 156: v128ArityBinary, 157: v128ArityBinary, 158: v128ArityBinary, 159: v128ArityBinary,
	160: v128ArityUnary, 161: v128ArityUnary,
	167: v128ArityUnary, 168: v128ArityUnary, 169: v128ArityUnary, 170: v128ArityUnary,
	174: v128ArityBinary, 177: v128ArityBinary, 181: v128ArityBinary, 182: v128ArityBinary, 183: v128ArityBinary, 184: v128ArityBinary, 185: v128ArityBinary,
	188: v128ArityBinary, 189: v128ArityBinary, 190: v128ArityBinary, 191: v128ArityBinary,
	192: v128ArityUnary, 193: v128ArityUnary,
	199: v128ArityUnary, 200: v128ArityUnary, 201: v128ArityUnary, 202: v128ArityUnary,
	206: v128ArityBinary, 209: v128ArityBinary, 214: v128ArityBinary, 215: v128ArityBinary,
	224: v128ArityUnary, 225: v128ArityUnary, 227: v128ArityUnary,
	228: v128ArityBinary, 229: v128ArityBinary, 230: v128ArityBinary, 231: v128ArityBinary,
	236: v128ArityUnary, 237: v128ArityUnary, 239: v128ArityUnary,
	240: v128ArityBinary, 241: v128ArityBinary, 242: v128ArityBinary, 243: v128ArityBinary,
	248: v128ArityUnary, 249: v128ArityUnary, 250: v128ArityUnary, 251: v128ArityUnary,
	252: v128ArityUnary, 253: v128ArityUnary, 254: v128ArityUnary, 255: v128ArityUnary,
	256: v128ArityBinary, 257: v128ArityUnary, 258: v128ArityUnary, 259: v128ArityUnary, 260: v128ArityUnary,
	269: v128ArityBinary, 270: v128ArityBinary, 271: v128ArityBinary, 272: v128ArityBinary, 273: v128ArityBinary, 274: v128ArityBinary,
}

// internV128Const interns a 128-bit constant (lo, hi) in fn.V128Consts.
func (b *zColdBuilder) internV128Const(lo, hi uint64) uint32 {
	for i, c := range b.fn.V128Consts {
		if c[0] == lo && c[1] == hi {
			return uint32(i)
		}
	}
	idx := uint32(len(b.fn.V128Consts))
	b.fn.V128Consts = append(b.fn.V128Consts, [2]uint64{lo, hi})
	return idx
}

func (b *zColdBuilder) addConstV128(lo, hi uint64) (uint16, error) {
	b.fn.HasV128 = true
	idx := b.internV128Const(lo, hi)
	return b.addGVNNode(Node{
		Op:    OpConstV128,
		Typ:   MtV128,
		Imm32: idx,
		Arg0:  NoVal,
		Arg1:  NoVal,
		Arg2:  NoVal,
	}, false)
}

func (b *zColdBuilder) isZeroV128(valID uint16) bool {
	if valID == NoVal || int(valID) >= len(b.fn.Nodes) {
		return false
	}
	nd := &b.fn.Nodes[valID]
	if nd.Op != OpConstV128 || int(nd.Imm32) >= len(b.fn.V128Consts) {
		return false
	}
	c := b.fn.V128Consts[nd.Imm32]
	return c[0] == 0 && c[1] == 0
}

// v128CompareMaskWidth returns the largest lane width W in {1, 2, 4, 8} such that
// every W-byte lane of valID is guaranteed to be all-0s or all-1s (0 when unknown).
// When W >= bitmask lane width, bitmask can skip the arithmetic sign-extension shift.
func (b *zColdBuilder) v128CompareMaskWidth(valID uint16, depth int) int {
	if depth > 6 || valID == NoVal || int(valID) >= len(b.fn.Nodes) {
		return 0
	}
	nd := &b.fn.Nodes[valID]
	switch nd.Op {
	case OpV128Unary:
		switch nd.Imm32 {
		case 35, 36: // i8x16.eq/ne zero
			return 1
		case 45, 46: // i16x8.eq/ne zero
			return 2
		case 55, 56: // i32x4.eq/ne zero
			return 4
		case 214, 215: // i64x2.eq/ne zero
			return 8
		case 77: // v128.not
			return b.v128CompareMaskWidth(nd.Arg0, depth+1)
		}
	case OpV128Binary:
		sub := nd.Imm32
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
			w0 := b.v128CompareMaskWidth(nd.Arg0, depth+1)
			if w0 == 0 {
				return 0
			}
			w1 := b.v128CompareMaskWidth(nd.Arg1, depth+1)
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

func (b *zColdBuilder) lowerSIMDLoad(r *wasm.Reader, sub uint8) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := b.readMemOffset(r)
	if err != nil {
		return ErrFallback
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.HasV128 = true
	if hit, ok := b.memCacheLookup(addr, off, sub, MtV128); ok {
		b.pushVal(hit)
		return nil
	}
	id, err := b.addGVNNode(Node{
		Op:    OpLoad,
		Typ:   MtV128,
		Sub:   sub,
		Arg0:  addr,
		Arg1:  NoVal,
		Arg2:  NoVal,
		Imm32: off,
	}, true)
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr:  addr,
		val:   id,
		off:   off,
		sub:   sub,
		typ:   MtV128,
		width: MemSubWidth(sub),
	})
	b.pushVal(id)
	return nil
}

func (b *zColdBuilder) lowerSIMDStore(r *wasm.Reader) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := b.readMemOffset(r)
	if err != nil {
		return ErrFallback
	}
	val, err := b.popVal()
	if err != nil {
		return err
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.HasV128 = true
	b.memEpoch++
	b.memCacheKillOverlapping(addr, off, 16)
	_, err = b.addNode(Node{
		Op:    OpStore,
		Typ:   MtNone,
		Sub:   MemV128,
		Arg0:  addr,
		Arg1:  val,
		Arg2:  NoVal,
		Imm32: off,
	})
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr:  addr,
		val:   val,
		off:   off,
		sub:   MemV128,
		typ:   MtV128,
		width: 16,
	})
	h := uint32(OpLoad)*31 ^ uint32(addr)*131 ^ uint32(NoVal)*977 ^ off*17 ^ uint32(MemV128)*7 ^ b.memEpoch*13
	b.gvnSet(uint16(h&1023), irGVNEntry{
		block: b.curBlk, epoch: b.memEpoch, op: OpLoad, typ: MtV128, sub: MemV128,
		arg0: addr, arg1: NoVal, imm32: off, val: val,
	})
	return nil
}

func (b *zColdBuilder) lowerSIMDLoadLane(r *wasm.Reader, memSub uint8, scalarTyp MachineType, replaceSub uint32, maxLane uint8) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := b.readMemOffset(r)
	if err != nil {
		return ErrFallback
	}
	lane, err := r.Byte()
	if err != nil || lane >= maxLane {
		return ErrFallback
	}
	vec, err := b.popVal()
	if err != nil {
		return err
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.HasV128 = true
	var scalar uint16
	if hit, ok := b.memCacheLookup(addr, off, memSub, scalarTyp); ok {
		scalar = hit
	} else {
		scalar, err = b.addGVNNode(Node{
			Op:    OpLoad,
			Typ:   scalarTyp,
			Sub:   memSub,
			Arg0:  addr,
			Arg1:  NoVal,
			Arg2:  NoVal,
			Imm32: off,
		}, true)
		if err != nil {
			return err
		}
		b.memCacheInsert(irMemCacheEntry{
			addr:  addr,
			val:   scalar,
			off:   off,
			sub:   memSub,
			typ:   scalarTyp,
			width: MemSubWidth(memSub),
		})
	}
	res, err := b.addGVNNode(Node{
		Op:    OpV128Binary,
		Typ:   MtV128,
		Sub:   lane,
		Imm32: replaceSub,
		Arg0:  vec,
		Arg1:  scalar,
		Arg2:  NoVal,
	}, false)
	if err != nil {
		return err
	}
	b.pushVal(res)
	return nil
}

func (b *zColdBuilder) lowerSIMDStoreLane(r *wasm.Reader, extractSub uint32, scalarTyp MachineType, memSub uint8, maxLane uint8) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := b.readMemOffset(r)
	if err != nil {
		return ErrFallback
	}
	lane, err := r.Byte()
	if err != nil || lane >= maxLane {
		return ErrFallback
	}
	vec, err := b.popVal()
	if err != nil {
		return err
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	b.fn.HasV128 = true
	scalar, err := b.addGVNNode(Node{
		Op:    OpV128Unary,
		Typ:   scalarTyp,
		Sub:   lane,
		Imm32: extractSub,
		Arg0:  vec,
		Arg1:  NoVal,
		Arg2:  NoVal,
	}, false)
	if err != nil {
		return err
	}
	b.memEpoch++
	b.memCacheKillOverlapping(addr, off, MemSubWidth(memSub))
	if _, err := b.addNode(Node{
		Op:    OpStore,
		Typ:   MtNone,
		Sub:   memSub,
		Arg0:  addr,
		Arg1:  scalar,
		Arg2:  NoVal,
		Imm32: off,
	}); err != nil {
		return err
	}
	if memSub == MemI32 || memSub == MemI64 {
		b.memCacheInsert(irMemCacheEntry{
			addr:  addr,
			val:   scalar,
			off:   off,
			sub:   memSub,
			typ:   scalarTyp,
			width: MemSubWidth(memSub),
		})
	}
	return nil
}

func (b *zColdBuilder) lowerSIMD(r *wasm.Reader) error {
	if !b.target.Caps.SupportsV128 || buildfeatures.SIMD == 0 {
		return ErrFallback
	}
	sub, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	b.fn.HasV128 = true

	// Loads & stores
	switch sub {
	case 0: // v128.load
		return b.lowerSIMDLoad(r, MemV128)
	case 1:
		return b.lowerSIMDLoad(r, MemV128Load8x8S)
	case 2:
		return b.lowerSIMDLoad(r, MemV128Load8x8U)
	case 3:
		return b.lowerSIMDLoad(r, MemV128Load16x4S)
	case 4:
		return b.lowerSIMDLoad(r, MemV128Load16x4U)
	case 5:
		return b.lowerSIMDLoad(r, MemV128Load32x2S)
	case 6:
		return b.lowerSIMDLoad(r, MemV128Load32x2U)
	case 7:
		return b.lowerSIMDLoad(r, MemV128Load8Splat)
	case 8:
		return b.lowerSIMDLoad(r, MemV128Load16Splat)
	case 9:
		return b.lowerSIMDLoad(r, MemV128Load32Splat)
	case 10:
		return b.lowerSIMDLoad(r, MemV128Load64Splat)
	case 11: // v128.store
		return b.lowerSIMDStore(r)
	case 84: // v128.load8_lane
		return b.lowerSIMDLoadLane(r, MemI8U, MtI32, 23, 16)
	case 85: // v128.load16_lane
		return b.lowerSIMDLoadLane(r, MemI16U, MtI32, 26, 8)
	case 86: // v128.load32_lane
		return b.lowerSIMDLoadLane(r, MemI32, MtI32, 28, 4)
	case 87: // v128.load64_lane
		return b.lowerSIMDLoadLane(r, MemI64, MtI64, 30, 2)
	case 88: // v128.store8_lane
		return b.lowerSIMDStoreLane(r, 22, MtI32, MemI8U, 16)
	case 89: // v128.store16_lane
		return b.lowerSIMDStoreLane(r, 25, MtI32, MemI16U, 8)
	case 90: // v128.store32_lane
		return b.lowerSIMDStoreLane(r, 27, MtI32, MemI32, 4)
	case 91: // v128.store64_lane
		return b.lowerSIMDStoreLane(r, 29, MtI64, MemI64, 2)
	case 92:
		return b.lowerSIMDLoad(r, MemV128Load32Zero)
	case 93:
		return b.lowerSIMDLoad(r, MemV128Load64Zero)
	}

	// v128.const
	if sub == 12 {
		bs, err := r.Bytes(16)
		if err != nil {
			return ErrFallback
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
			return ErrFallback
		}
		var lanes [16]byte
		allA, allB := true, true
		for i := range 16 {
			if bs[i] >= 32 {
				return ErrFallback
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
			id, err := b.addGVNNode(Node{
				Op:    OpV128Binary,
				Typ:   MtV128,
				Imm32: 14, // i8x16.swizzle
				Arg0:  src,
				Arg1:  mID,
				Arg2:  NoVal,
			}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
		laneIdx := b.internV128Const(binary.LittleEndian.Uint64(lanes[0:8]), binary.LittleEndian.Uint64(lanes[8:16]))
		id, err := b.addNode(Node{
			Op:    OpV128Binary,
			Typ:   MtV128,
			Imm32: 13,
			Imm64: uint64(laneIdx),
			Arg0:  lhs,
			Arg1:  rhs,
			Arg2:  NoVal,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil
	}

	// Unary / binary standard v128 ops.
	if sub < uint32(len(v128OpArity)) {
		if arity := v128OpArity[sub]; arity != 0 {
			if sub >= 256 && buildfeatures.RelaxedSIMD == 0 {
				return ErrFallback
			}
			if arity == v128ArityUnary {
				a, err := b.popVal()
				if err != nil {
					return err
				}
				id, err := b.addGVNNode(Node{
					Op:    OpV128Unary,
					Typ:   MtV128,
					Imm32: sub,
					Arg0:  a,
					Arg1:  NoVal,
					Arg2:  NoVal,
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
					id, err := b.addGVNNode(Node{
						Op:    OpV128Unary,
						Typ:   MtV128,
						Imm32: sub,
						Arg0:  lhs,
						Arg1:  NoVal,
						Arg2:  NoVal,
					}, false)
					if err != nil {
						return err
					}
					b.pushVal(id)
					return nil
				}
				if b.isZeroV128(lhs) {
					id, err := b.addGVNNode(Node{
						Op:    OpV128Unary,
						Typ:   MtV128,
						Imm32: sub,
						Arg0:  rhs,
						Arg1:  NoVal,
						Arg2:  NoVal,
					}, false)
					if err != nil {
						return err
					}
					b.pushVal(id)
					return nil
				}
			}
			id, err := b.addGVNNode(Node{
				Op:    OpV128Binary,
				Typ:   MtV128,
				Imm32: sub,
				Arg0:  lhs,
				Arg1:  rhs,
				Arg2:  NoVal,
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
		id, err := b.addGVNNode(Node{
			Op:    OpV128Binary,
			Typ:   MtV128,
			Imm32: sub,
			Arg0:  lhs,
			Arg1:  rhs,
			Arg2:  NoVal,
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
		id, err := b.addGVNNode(Node{
			Op:    OpV128Unary,
			Typ:   MtV128,
			Imm32: sub,
			Arg0:  a,
			Arg1:  NoVal,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 21, 22, 24, 25, 27, 29, 31, 33: // extract_lane
		lane, err := r.Byte()
		if err != nil {
			return ErrFallback
		}
		v, err := b.popVal()
		if err != nil {
			return err
		}
		var typ MachineType
		switch sub {
		case 21, 22, 24, 25, 27:
			typ = MtI32
		case 29:
			typ = MtI64
		case 31:
			typ = MtF32
		case 33:
			typ = MtF64
		}
		id, err := b.addGVNNode(Node{
			Op:    OpV128Unary,
			Typ:   typ,
			Sub:   lane,
			Imm32: sub,
			Arg0:  v,
			Arg1:  NoVal,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 23, 26, 28, 30, 32, 34: // replace_lane
		lane, err := r.Byte()
		if err != nil {
			return ErrFallback
		}
		s, err := b.popVal()
		if err != nil {
			return err
		}
		v, err := b.popVal()
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(Node{
			Op:    OpV128Binary,
			Typ:   MtV128,
			Sub:   lane,
			Imm32: sub,
			Arg0:  v,
			Arg1:  s,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 82, 265, 266, 267, 268: // v128.bitselect + relaxed_laneselect (exact spec alias)
		if sub >= 256 && buildfeatures.RelaxedSIMD == 0 {
			return ErrFallback
		}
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
		id, err := b.addNode(Node{
			Op:    OpV128Ternary,
			Typ:   MtV128,
			Imm32: 82,
			Arg0:  aVal,
			Arg1:  bVal,
			Arg2:  mask,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 275: // i32x4.relaxed_dot_i8x16_i7x16_add_s
		if buildfeatures.RelaxedSIMD == 0 || (b.target.Arch != ArchARM64 && b.target.Arch != ArchAMD64) {
			return ErrFallback
		}
		cVal, err := b.popVal()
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
		id, err := b.addNode(Node{
			Op:    OpV128Ternary,
			Typ:   MtV128,
			Imm32: 275,
			Arg0:  aVal,
			Arg1:  bVal,
			Arg2:  cVal,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 261, 262, 263, 264: // f32x4/f64x2 relaxed_madd / relaxed_nmadd
		if buildfeatures.RelaxedSIMD == 0 {
			return ErrFallback
		}
		cVal, err := b.popVal()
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
		if b.target.Arch == ArchARM64 || b.target.Arch == ArchAMD64 {
			id, err := b.addNode(Node{
				Op:    OpV128Ternary,
				Typ:   MtV128,
				Imm32: sub,
				Arg0:  aVal,
				Arg1:  bVal,
				Arg2:  cVal,
			})
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
		// Unfused spec-valid lowering on targets without OpV128Ternary FMA:
		// madd(a, b, c) = (a * b) + c; nmadd(a, b, c) = c - (a * b).
		mulSub, addSub, isSub := uint32(230), uint32(228), false
		switch sub {
		case 262:
			mulSub, addSub, isSub = 230, 229, true
		case 263:
			mulSub, addSub = 242, 240
		case 264:
			mulSub, addSub, isSub = 242, 241, true
		}
		prod, err := b.addGVNNode(Node{
			Op:    OpV128Binary,
			Typ:   MtV128,
			Imm32: mulSub,
			Arg0:  aVal,
			Arg1:  bVal,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		lhs, rhs := prod, cVal
		if isSub {
			lhs, rhs = cVal, prod
		}
		id, err := b.addGVNNode(Node{
			Op:    OpV128Binary,
			Typ:   MtV128,
			Imm32: addSub,
			Arg0:  lhs,
			Arg1:  rhs,
			Arg2:  NoVal,
		}, false)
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
		id, err := b.addGVNNode(Node{
			Op:    OpV128Unary,
			Typ:   MtI32,
			Imm32: sub,
			Arg0:  v,
			Arg1:  NoVal,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 100, 132, 164: // i8x16/i16x8/i32x4.bitmask
		v, err := b.popVal()
		if err != nil {
			return err
		}
		if b.target.Arch == ArchAMD64 {
			id, err := b.addGVNNode(Node{
				Op:    OpV128Unary,
				Typ:   MtI32,
				Imm32: sub,
				Arg0:  v,
				Arg1:  NoVal,
				Arg2:  NoVal,
			}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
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
		id, err := b.addGVNNode(Node{
			Op:    OpV128Binary,
			Typ:   MtI32,
			Sub:   isMask,
			Imm32: sub,
			Arg0:  v,
			Arg1:  maskID,
			Arg2:  NoVal,
		}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	default:
		return ErrFallback
	}
}

// PeepholeSIMDBitmask folds common i8x16.bitmask comparison/popcnt patterns.
func (zr *zRareFunc) PeepholeSIMDBitmask() {
	f := zr.Func
	if !f.HasV128 {
		return
	}
	nNodes := len(f.Nodes)

	// Unwrap optional i64.extend_i32_u / i64.extend_i32_s and match i8x16.bitmask (OpV128Binary, sub=100).
	matchBM8 := func(v uint16, allowExtend bool) (uint16, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return 0, false
		}
		if allowExtend && (nd.Op == OpI64ExtendI32U || nd.Op == OpI64ExtendI32S) {
			v = nd.Arg0
			if v == NoVal || int(v) >= nNodes {
				return 0, false
			}
			nd = &f.Nodes[v]
			if nd.Dead {
				return 0, false
			}
		}
		if nd.Op == OpV128Binary && nd.Imm32 == 100 && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			return v, true
		}
		return 0, false
	}

	isCombine64 := func(op Op) bool {
		return op == OpI64Or || op == OpI64Add || op == OpI64Xor
	}
	isCombine32 := func(op Op) bool {
		return op == OpI32Or || op == OpI32Add || op == OpI32Xor
	}

	var flatten64 func(v uint16, out []uint16, maxT int) []uint16
	flatten64 = func(v uint16, out []uint16, maxT int) []uint16 {
		if len(out) >= maxT || v == NoVal || int(v) >= nNodes {
			return append(out, v)
		}
		nd := &f.Nodes[v]
		if !nd.Dead && isCombine64(nd.Op) {
			out = flatten64(nd.Arg0, out, maxT)
			if len(out) >= maxT {
				return out
			}
			return flatten64(nd.Arg1, out, maxT)
		}
		return append(out, v)
	}

	needSshr := func(bmID uint16) uint8 {
		if f.Nodes[bmID].Sub == 0 {
			return 1
		}
		return 0
	}

	// Pass 1a: 4-way i8x16.bitmask -> i64 tree reduction.
	// Pass 1b: 2-way i8x16.bitmask -> i32 pair reduction.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for ni := 0; ni < len(b.Nodes); ni++ {
			nid := b.Nodes[ni]
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if isCombine64(nd.Op) {
				var termsBuf [5]uint16
				terms := flatten64(nid, termsBuf[:0], 5)
				if len(terms) != 4 {
					continue
				}
				var bm [4]uint16
				var seen uint8
				ok := true
				for _, t := range terms {
					if t == NoVal || int(t) >= len(f.Nodes) {
						ok = false
						break
					}
					tn := &f.Nodes[t]
					if tn.Dead {
						ok = false
						break
					}
					var shift uint64
					inner := t
					if tn.Op == OpI64Shl && tn.Arg1 != NoVal && int(tn.Arg1) < len(f.Nodes) {
						cn := &f.Nodes[tn.Arg1]
						if cn.Op == OpConstI64 {
							shift = cn.Imm64 & 63
							inner = tn.Arg0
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
				if !ok || seen != 0x0f || len(f.Nodes)+2 >= int(NoVal) {
					continue
				}
				pow2 := f.Nodes[bm[0]].Arg1
				p01ID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:    OpV128Ternary,
						Typ:   MtV128,
						Sub:   needSshr(bm[0]) | (needSshr(bm[1]) << 1),
						Imm32: V128SubBitmaskPair,
						Arg0:  f.Nodes[bm[0]].Arg0,
						Arg1:  f.Nodes[bm[1]].Arg0,
						Arg2:  pow2,
						Block: bid,
					})
				p23ID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:    OpV128Ternary,
						Typ:   MtV128,
						Sub:   needSshr(bm[2]) | (needSshr(bm[3]) << 1),
						Imm32: V128SubBitmaskPair,
						Arg0:  f.Nodes[bm[2]].Arg0,
						Arg1:  f.Nodes[bm[3]].Arg0,
						Arg2:  pow2,
						Block: bid,
					})
				// Rewrite nid in-place to irV128SubBitmaskReduce64(p01, p23).
				nd = &f.Nodes[nid]
				nd.Op = OpV128Binary
				nd.Typ = MtI64
				nd.Sub = 0
				nd.Imm32 = V128SubBitmaskReduce64
				nd.Arg0 = p01ID
				nd.Arg1 = p23ID
				nd.Arg2 = NoVal
				// Insert p01ID, p23ID immediately before nid in b.Nodes.
				b.Nodes = SlabAppend(f.Slab,

					b.Nodes, 0, 0)
				copy(b.Nodes[ni+2:], b.Nodes[ni:len(b.Nodes)-2])
				b.Nodes[ni] = p01ID
				b.Nodes[ni+1] = p23ID
				ni += 2
			} else if isCombine32(nd.Op) && nd.Arg0 != NoVal && nd.Arg1 != NoVal && len(f.Nodes)+1 < int(NoVal) {
				matchPair32 := func(loCand, hiCand uint16) (uint16, uint16, bool) {
					bm0, ok0 := matchBM8(loCand, false)
					if !ok0 || int(hiCand) >= len(f.Nodes) {
						return 0, 0, false
					}
					hn := &f.Nodes[hiCand]
					if hn.Dead || hn.Op != OpI32Shl || hn.Arg1 == NoVal || int(hn.Arg1) >= len(f.Nodes) {
						return 0, 0, false
					}
					cn := &f.Nodes[hn.Arg1]
					if cn.Op != OpConstI32 || (cn.Imm64&31) != 16 {
						return 0, 0, false
					}
					bm1, ok1 := matchBM8(hn.Arg0, false)
					if !ok1 {
						return 0, 0, false
					}
					return bm0, bm1, true
				}
				bm0, bm1, matched := matchPair32(nd.Arg0, nd.Arg1)
				if !matched {
					bm0, bm1, matched = matchPair32(nd.Arg1, nd.Arg0)
				}
				if !matched {
					continue
				}
				pow2 := f.Nodes[bm0].Arg1
				p01ID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:    OpV128Ternary,
						Typ:   MtV128,
						Sub:   needSshr(bm0) | (needSshr(bm1) << 1),
						Imm32: V128SubBitmaskPair,
						Arg0:  f.Nodes[bm0].Arg0,
						Arg1:  f.Nodes[bm1].Arg0,
						Arg2:  pow2,
						Block: bid,
					})
				nd = &f.Nodes[nid]
				nd.Op = OpV128Unary
				nd.Typ = MtI32
				nd.Sub = 0
				nd.Imm32 = V128SubBitmaskReduce32
				nd.Arg0 = p01ID
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				b.Nodes = SlabAppendOne(f.Slab,

					b.Nodes, 0)
				copy(b.Nodes[ni+1:], b.Nodes[ni:len(b.Nodes)-1])
				b.Nodes[ni] = p01ID
				ni++
			}
		}
	}

	// Pass 2: Rewrite compare-mask bitmask nodes whose ONLY uses are zero/non-zero tests
	// into v128.any_true (which fuses directly to umaxp.4s + fmov + cbz/cbnz).
	nCur := len(f.Nodes)
	var candCount int
	for i := 0; i < nCur; i++ {
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Op == OpV128Binary && (nd.Imm32 == 100 || nd.Imm32 == 132 || nd.Imm32 == 164) && nd.Sub == 1 {
			candCount++
		}
	}
	if candCount == 0 {
		return
	}
	// bit 0: has any use; bit 1: has a non-boolean-zero use (disqualified).
	useFlags := make([]uint8, nCur)
	markUse := func(v uint16, boolOnly bool) {
		if v == NoVal || int(v) >= nCur {
			return
		}
		useFlags[v] |= 1
		if !boolOnly {
			useFlags[v] |= 2
		}
	}
	isConstZero32 := func(v uint16) bool {
		return v != NoVal && int(v) < nCur && f.Nodes[v].Op == OpConstI32 && f.Nodes[v].Imm64 == 0
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for i := uint16(0); i < p.InCount; i++ {
				markUse(f.PhiInputs[p.InStart+uint32(i)].Val, false)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			switch nd.Op {
			case OpI32Eqz:
				markUse(nd.Arg0, true)
			case OpI32Eq, OpI32Ne:
				if isConstZero32(nd.Arg1) {
					markUse(nd.Arg0, true)
				} else if isConstZero32(nd.Arg0) {
					markUse(nd.Arg1, true)
				} else {
					markUse(nd.Arg0, false)
					markUse(nd.Arg1, false)
				}
			case OpSelect:
				markUse(nd.Arg0, false)
				markUse(nd.Arg1, false)
				markUse(nd.Arg2, true)
			case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
				for i := uint16(0); i < nd.Arg1; i++ {
					markUse(f.ExtraArgs[nd.Arg0+i], false)
				}
			case OpMemCopy, OpMemFill, OpV128Ternary:
				markUse(nd.Arg0, false)
				markUse(nd.Arg1, false)
				markUse(nd.Arg2, false)
			case OpLoad:
				markUse(nd.Arg0, false)
				if nd.Sub&MemConstBaseFlag != 0 {
					markUse(nd.Arg2, false)
				}
			case OpStore:
				markUse(nd.Arg0, false)
				markUse(nd.Arg1, false)
				if nd.Sub&MemConstBaseFlag != 0 {
					markUse(nd.Arg2, false)
				}
			case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
			default:
				markUse(nd.Arg0, false)
				if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
					markUse(nd.Arg1, false)
				}
			}
		}
		if b.TermCond != NoVal {
			markUse(b.TermCond, b.Term == TermBranch)
		}
	}
	for i := 0; i < nCur; i++ {
		if useFlags[i] != 1 {
			continue
		}
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Op == OpV128Binary && (nd.Imm32 == 100 || nd.Imm32 == 132 || nd.Imm32 == 164) && nd.Sub == 1 {
			nd.Op = OpV128Unary
			nd.Typ = MtI32
			nd.Sub = 0
			nd.Imm32 = 83 // v128.any_true
			nd.Arg1 = NoVal
			nd.Arg2 = NoVal
		}
	}
}
