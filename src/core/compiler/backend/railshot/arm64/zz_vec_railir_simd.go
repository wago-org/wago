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
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func (e *zColdEmitter) canUseV128LiteralPool() bool {
	return floatLiteralPoolEnabled && len(e.ir.Nodes) <= 16000 && e.f.a.Len() < 256*1024
}

func (e *zColdEmitter) emitV128ConstBits(dst Reg, lo, hi uint64) {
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
		w := uint32(v)
		switch {
		case w&0xFFFF_FF00 == 0:
			a.NeonMoviS(dst, uint8(w), 0)
			return
		case w&0xFFFF_00FF == 0:
			a.NeonMoviS(dst, uint8(w>>8), 1)
			return
		case w&0xFF00_FFFF == 0:
			a.NeonMoviS(dst, uint8(w>>16), 2)
			return
		case w&0x00FF_FFFF == 0:
			a.NeonMoviS(dst, uint8(w>>24), 3)
			return
		case (^w)&0xFFFF_FF00 == 0:
			a.NeonMvniS(dst, uint8(^w), 0)
			return
		case (^w)&0xFFFF_00FF == 0:
			a.NeonMvniS(dst, uint8((^w)>>8), 1)
			return
		case (^w)&0xFF00_FFFF == 0:
			a.NeonMvniS(dst, uint8((^w)>>16), 2)
			return
		case (^w)&0x00FF_FFFF == 0:
			a.NeonMvniS(dst, uint8((^w)>>24), 3)
			return
		}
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

func (e *zColdEmitter) emitConstV128(nd *irNode) {
	c := e.ir.V128Consts[nd.Imm32]
	d := e.destFP(nd, 1)
	e.emitV128ConstBits(d, c[0], c[1])
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128CondToFlags(nid uint16) a64.Cond {
	nd := &e.ir.Nodes[nid]
	a := e.f.a
	r := e.loadFP(nd.Arg0, 1)
	e.clobberScratchFP()
	e.clobberGP(X17)
	e.clobberFlags()
	switch nd.Imm32 {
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

func (e *zColdEmitter) emitV128Unary(nid uint16, nd *irNode) {
	a := e.f.a
	sub := nd.Imm32

	// 2-way i8x16.bitmask reduction: (p01) -> i32
	if sub == irV128SubBitmaskReduce32 {
		r01 := e.loadFP(nd.Arg0, 1)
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
		r0 := e.loadFP(nd.Arg0, 1)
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
			r0 := e.loadFP(nd.Arg0, 1)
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
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		a.NeonNot16b(d, r0)
		e.commitFP(nd, d)

	case 15, 16, 17, 18: // integer splat
		if a0 := &e.ir.Nodes[nd.Arg0]; a0.Op.IsConst() {
			d := e.destFP(nd, 1)
			var lo, hi uint64
			switch sub {
			case 15:
				b := uint64(uint8(a0.Imm64))
				lo = b * 0x0101010101010101
				hi = lo
			case 16:
				h := uint64(uint16(a0.Imm64))
				lo = h | (h << 16) | (h << 32) | (h << 48)
				hi = lo
			case 17:
				w := uint64(uint32(a0.Imm64))
				lo = w | (w << 32)
				hi = lo
			case 18:
				lo = a0.Imm64
				hi = a0.Imm64
			}
			e.emitV128ConstBits(d, lo, hi)
			e.commitFP(nd, d)
			return
		}
		r0 := e.loadGP(nd.Arg0, X1)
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
		if a0 := &e.ir.Nodes[nd.Arg0]; a0.Op.IsConst() {
			d := e.destFP(nd, 1)
			var lo, hi uint64
			if sub == 19 {
				w := uint64(uint32(a0.Imm64))
				lo = w | (w << 32)
				hi = lo
			} else {
				lo = a0.Imm64
				hi = a0.Imm64
			}
			e.emitV128ConstBits(d, lo, hi)
			e.commitFP(nd, d)
			return
		}
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		if sub == 19 {
			a.NeonDupS(d, r0)
		} else {
			a.NeonDupD(d, r0)
		}
		e.commitFP(nd, d)

	case 21, 22, 24, 25, 27, 29: // integer extract_lane
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destGP(nd, X1)
		lane := nd.Sub
		switch sub {
		case 21:
			a.NeonSmovB(d, r0, lane)
		case 22:
			a.NeonUmovB(d, r0, lane)
		case 24:
			a.NeonSmovH(d, r0, lane)
		case 25:
			a.NeonUmovH(d, r0, lane)
		case 27:
			a.NeonUmovS(d, r0, lane)
		case 29:
			a.NeonUmovD(d, r0, lane)
		}
		e.commitGP(nd, d)

	case 31, 33: // float extract_lane
		r0 := e.loadFP(nd.Arg0, 1)
		d := e.destFP(nd, 1)
		lane := nd.Sub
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
		r0 := e.loadFP(nd.Arg0, 1)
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
func (e *zColdEmitter) emitV128Binary(nd *irNode) {
	a := e.f.a
	sub := nd.Imm32

	// 4-way i8x16.bitmask reduction: (p01, p23) -> i64
	if sub == irV128SubBitmaskReduce64 {
		r01 := e.loadFP(nd.Arg0, 1)
		r23 := e.loadFP(nd.Arg1, 15)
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
		rV := e.loadFP(nd.Arg0, 1)
		rM := e.loadFP(nd.Arg1, 15)
		e.clobberScratchFP()
		src := rV
		if nd.Sub == 0 {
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
		rV := e.loadFP(nd.Arg0, 1)
		rS := e.loadGP(nd.Arg1, X1)
		d := e.destFP(nd, 1)
		if d != rV {
			a.NeonMov16b(d, rV)
		}
		lane := nd.Sub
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
		rV := e.loadFP(nd.Arg0, 1)
		rS := e.loadFP(nd.Arg1, 15)
		d := e.destFP(nd, 1)
		if d == rS && d != rV {
			a.NeonMov16b(31, rS)
			rS = 31
		}
		if d != rV {
			a.NeonMov16b(d, rV)
		}
		if sub == 32 {
			a.NeonInsLaneS(d, nd.Sub, rS)
		} else {
			a.NeonInsLaneD(d, nd.Sub, rS)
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
			rA := e.loadFP(nd.Arg0, 1)
			rB := e.loadFP(nd.Arg1, 15)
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
	rA := e.loadFP(nd.Arg0, 1)
	rB := e.loadFP(nd.Arg1, 15)
	d := e.destFP(nd, 1)

	switch sub {
	case 13: // general 2-vector i8x16.shuffle
		e.emitV128Shuffle2(d, rA, rB, e.ir.V128Consts[uint32(nd.Imm64)])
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
	case 274: // i16x8.relaxed_dot_i8x16_i7x16_s
		a.NeonSmullHfromB(31, rA, rB)
		a.NeonSmull2HfromB(d, rA, rB)
		a.NeonSaddlpSfromH(31, 31)
		a.NeonSaddlpSfromH(d, d)
		a.NeonSqxtnHfromS(31, 31)
		a.NeonSqxtn2HfromS(31, d)
		a.NeonMov16b(d, 31)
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

func (e *zColdEmitter) emitV128Shuffle2(d, rA, rB Reg, laneWords [2]uint64) {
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
	case [16]byte{0, 16, 1, 17, 2, 18, 3, 19, 4, 20, 5, 21, 6, 22, 7, 23}:
		a.NeonZip1B(d, rA, rB)
		return
	case [16]byte{8, 24, 9, 25, 10, 26, 11, 27, 12, 28, 13, 29, 14, 30, 15, 31}:
		a.NeonZip2B(d, rA, rB)
		return
	case [16]byte{0, 1, 16, 17, 2, 3, 18, 19, 4, 5, 20, 21, 6, 7, 22, 23}:
		a.NeonZip1H(d, rA, rB)
		return
	case [16]byte{8, 9, 24, 25, 10, 11, 26, 27, 12, 13, 28, 29, 14, 15, 30, 31}:
		a.NeonZip2H(d, rA, rB)
		return
	case [16]byte{0, 2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 22, 24, 26, 28, 30}:
		a.NeonUzp1B(d, rA, rB)
		return
	case [16]byte{1, 3, 5, 7, 9, 11, 13, 15, 17, 19, 21, 23, 25, 27, 29, 31}:
		a.NeonUzp2B(d, rA, rB)
		return
	case [16]byte{0, 1, 4, 5, 8, 9, 12, 13, 16, 17, 20, 21, 24, 25, 28, 29}:
		a.NeonUzp1H(d, rA, rB)
		return
	case [16]byte{2, 3, 6, 7, 10, 11, 14, 15, 18, 19, 22, 23, 26, 27, 30, 31}:
		a.NeonUzp2H(d, rA, rB)
		return
	case [16]byte{0, 1, 2, 3, 8, 9, 10, 11, 16, 17, 18, 19, 24, 25, 26, 27}:
		a.NeonUzp1S(d, rA, rB)
		return
	case [16]byte{4, 5, 6, 7, 12, 13, 14, 15, 20, 21, 22, 23, 28, 29, 30, 31}:
		a.NeonUzp2S(d, rA, rB)
		return
	case [16]byte{0, 16, 2, 18, 4, 20, 6, 22, 8, 24, 10, 26, 12, 28, 14, 30}:
		a.NeonTrn1B(d, rA, rB)
		return
	case [16]byte{1, 17, 3, 19, 5, 21, 7, 23, 9, 25, 11, 27, 13, 29, 15, 31}:
		a.NeonTrn2B(d, rA, rB)
		return
	case [16]byte{0, 1, 16, 17, 4, 5, 20, 21, 8, 9, 24, 25, 12, 13, 28, 29}:
		a.NeonTrn1H(d, rA, rB)
		return
	case [16]byte{2, 3, 18, 19, 6, 7, 22, 23, 10, 11, 26, 27, 14, 15, 30, 31}:
		a.NeonTrn2H(d, rA, rB)
		return
	case [16]byte{0, 1, 2, 3, 16, 17, 18, 19, 8, 9, 10, 11, 24, 25, 26, 27}:
		a.NeonTrn1S(d, rA, rB)
		return
	case [16]byte{4, 5, 6, 7, 20, 21, 22, 23, 12, 13, 14, 15, 28, 29, 30, 31}:
		a.NeonTrn2S(d, rA, rB)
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

func (e *zColdEmitter) emitV128Shift(nd *irNode) {
	a := e.f.a
	sub := nd.Imm32
	rV := e.loadFP(nd.Arg0, 1)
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

	if cntNd := &e.ir.Nodes[nd.Arg1]; cntNd.Op == irConstI32 {
		sh := uint8(uint32(cntNd.Imm64) & mask)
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

	rCnt := e.loadGP(nd.Arg1, X1)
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

func (e *zColdEmitter) emitV128Ternary(nd *irNode) {
	a := e.f.a
	if nd.Imm32 == irV128SubBitmaskPair {
		rA := e.loadFP(nd.Arg0, 1)
		rB := e.loadFP(nd.Arg1, 15)
		mNd := &e.ir.Nodes[nd.Arg2]
		if mNd.PhysReg != t2.RegNone {
			rM := mNd.PhysReg
			d := e.destFP(nd, 1)
			e.clobberScratchFP()
			if nd.Sub&2 != 0 {
				a.NeonSshrB(31, rB, 7)
				a.NeonAnd16b(31, 31, Reg(rM))
			} else {
				a.NeonAnd16b(31, rB, Reg(rM))
			}
			if nd.Sub&1 != 0 {
				tA := d
				if tA == Reg(rM) {
					tA = 15
				}
				a.NeonSshrB(tA, rA, 7)
				a.NeonAnd16b(d, tA, Reg(rM))
			} else {
				a.NeonAnd16b(d, rA, Reg(rM))
			}
			a.NeonAddpB(d, d, 31)
			e.commitFP(nd, d)
			return
		}
		a.LdrQ(31, SP, e.spillOff(mNd.HomeSlot))
		e.clobberScratchFP()
		if nd.Sub&1 != 0 {
			a.NeonSshrB(1, rA, 7)
			a.NeonAnd16b(1, 1, 31)
		} else {
			a.NeonAnd16b(1, rA, 31)
		}
		if nd.Sub&2 != 0 {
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
	if nd.Imm32 >= 261 && nd.Imm32 <= 264 {
		// f32x4/f64x2 relaxed_madd (c + a*b) / relaxed_nmadd (c - a*b) via hardware FMLA/FMLS.
		is64 := nd.Imm32 == 263 || nd.Imm32 == 264
		isSub := nd.Imm32 == 262 || nd.Imm32 == 264
		rA := e.loadFP(nd.Arg0, 1)
		rB := e.loadFP(nd.Arg1, 15)
		var rC Reg
		cNd := &e.ir.Nodes[nd.Arg2]
		if cNd.PhysReg != t2.RegNone {
			rC = Reg(cNd.PhysReg)
		} else {
			a.LdrQ(31, SP, e.spillOff(cNd.HomeSlot))
			rC = 31
		}
		d := e.destFP(nd, 31)
		e.clobberScratchFP()
		if d != rA && d != rB {
			if d != rC {
				a.NeonMov16b(d, rC)
			}
			if isSub {
				a.NeonFmls(d, rA, rB, is64)
			} else {
				a.NeonFmla(d, rA, rB, is64)
			}
		} else {
			if rC != 31 {
				a.NeonMov16b(31, rC)
			}
			if isSub {
				a.NeonFmls(31, rA, rB, is64)
			} else {
				a.NeonFmla(31, rA, rB, is64)
			}
			a.NeonMov16b(d, 31)
		}
		e.commitFP(nd, d)
		return
	}
	if nd.Imm32 == 275 { // i32x4.relaxed_dot_i8x16_i7x16_add_s
		rA := e.loadFP(nd.Arg0, 1)
		rB := e.loadFP(nd.Arg1, 15)
		d := e.destFP(nd, 1)
		e.clobberScratchFP()
		a.NeonSmullHfromB(31, rA, rB)
		a.NeonSmull2HfromB(15, rA, rB)
		a.NeonSaddlpSfromH(31, 31)
		a.NeonSaddlpSfromH(15, 15)
		a.NeonSqxtnHfromS(31, 31)
		a.NeonSqxtn2HfromS(31, 15)
		a.NeonSaddlpSfromH(31, 31)
		rC := e.loadFP(nd.Arg2, 15)
		a.NeonAddS(d, 31, rC)
		e.commitFP(nd, d)
		return
	}
	if nd.Imm32 != 82 { // v128.bitselect
		return
	}
	// Load all 3 operands without colliding scratches (V1, V15, V31).
	rA := e.loadFP(nd.Arg0, 1)
	rB := e.loadFP(nd.Arg1, 15)
	var rM Reg
	mNd := &e.ir.Nodes[nd.Arg2]
	if mNd.PhysReg != t2.RegNone {
		rM = Reg(mNd.PhysReg)
	} else {
		a.LdrQ(31, SP, e.spillOff(mNd.HomeSlot))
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

func (e *zColdEmitter) emitV128Load(nd *irNode, sub uint8, base Reg, disp int32, useIdx bool, idxReg Reg) {
	a := e.f.a
	d := e.destFP(nd, 1)
	switch sub {
	case irMemV128:
		if useIdx {
			if nd.Sub&irMemScaledIdxFlag != 0 {
				a.LdrQIdxUXTWScaled(d, base, idxReg)
			} else {
				a.LdrQIdxUXTW(d, base, idxReg)
			}
		} else {
			if !irArm64OffEncodable(irMemV128, uint32(disp)) {
				e.clobberX16()
			}
			a.LdrQ(d, base, disp)
		}
	case irMemV128Load8x8S, irMemV128Load8x8U,
		irMemV128Load16x4S, irMemV128Load16x4U,
		irMemV128Load32x2S, irMemV128Load32x2U:
		if useIdx {
			if nd.Sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, true)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, true)
			}
		} else {
			if !irArm64OffEncodable(irMemF64, uint32(disp)) {
				e.clobberX16()
			}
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
			if nd.Sub&irMemScaledIdxFlag != 0 {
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
			if nd.Sub&irMemScaledIdxFlag != 0 {
				a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
			} else {
				a.FLdrIdxUXTW(d, base, idxReg, f64)
			}
		} else {
			encSub := uint8(irMemF32)
			if f64 {
				encSub = irMemF64
			}
			if !irArm64OffEncodable(encSub, uint32(disp)) {
				e.clobberX16()
			}
			a.FLoadDisp(d, base, disp, f64)
		}
	}
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128Store(nd *irNode, base Reg, disp int32, useIdx bool, idxReg Reg) {
	a := e.f.a
	v := e.loadFP(nd.Arg1, 15)
	if useIdx {
		if nd.Sub&irMemScaledIdxFlag != 0 {
			a.StrQIdxUXTWScaled(v, base, idxReg)
		} else {
			a.StrQIdxUXTW(v, base, idxReg)
		}
	} else {
		if !irArm64OffEncodable(irMemV128, uint32(disp)) {
			e.clobberX16()
		}
		a.StrQ(base, disp, v)
	}
}
