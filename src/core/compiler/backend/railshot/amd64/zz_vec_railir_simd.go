// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"encoding/binary"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
)

const amd64FullSIMDFeatures = shared.AMD64AVX | shared.AMD64SSSE3 | shared.AMD64SSE41 | shared.AMD64SSE42

// zColdSIMD groups cold SIMD loop vectorizer matchers/DAG builders under a
// zz-prefixed receiver so Go/TinyGo linkers place them at the end of amd64's
// .text section, avoiding cold page faults on non-vectorizable modules.
type zColdSIMD struct{}

func (e *zColdEmitter) invalidateSIMDScratch() {
	e.xmm0Val = railIRNoVal
	e.xmm1Val = railIRNoVal
	e.xmm1Mask = 0
}

// withSimdTemps reserves n (1..3) XMM scratch registers distinct from avoid,
// spilling/restoring any allocatable register (>= 2) into e.simdTmpOff.
// When AVX/SSSE3/SSE4.x is present, this guarantees zero clobbering of live
// allocated XMM registers even for multi-temp emulation ops (popcnt, minmax,
// trunc_sat_u, i64x2.mul, shuffle2).
func (e *zColdEmitter) withSimdTemps(avoid regMask, n int, body func(t [3]Reg)) {
	var t [3]Reg
	var saved [3]bool
	used := avoid
	for i := 0; i < n; i++ {
		found := regNone
		for r := Reg(0); r < 16; r++ {
			if !used.has(r) {
				found = r
				break
			}
		}
		t[i] = found
		used = used.add(found)
		if found >= 2 {
			e.emitV128StoreDisp(RSP, e.simdTmpOff+int32(i)*16, found)
			saved[i] = true
		} else if found == 0 {
			e.xmm0Val = railIRNoVal
		} else if found == 1 {
			e.xmm1Val, e.xmm1Mask = railIRNoVal, 0
		}
	}
	body(t)
	for i := n - 1; i >= 0; i-- {
		if saved[i] {
			e.emitV128LoadDisp(t[i], RSP, e.simdTmpOff+int32(i)*16)
		}
	}
}

func (e *zColdEmitter) emitV128ConstBits(dst Reg, lo, hi uint64) {
	if dst == 0 {
		e.xmm0Val = railIRNoVal
	} else if dst == 1 {
		e.xmm1Val, e.xmm1Mask = railIRNoVal, 0
	}
	if lo == 0 && hi == 0 {
		if e.f.cpuHas(shared.AMD64AVX) {
			opVPxor.emit(e.f, dst, dst, dst)
		} else {
			e.f.a.SseRR(0x66, 0xEF, dst, dst, false)
		}
		return
	}
	var site int
	if e.f.cpuHas(shared.AMD64AVX) {
		site = e.f.a.VMovdquRipPlaceholder(dst)
	} else {
		site = e.f.a.MovdquRipPlaceholder(dst)
	}
	e.f.recordV128Const(lo, hi, site)
}

func (e *zColdEmitter) emitConstV128(nd *irNode) {
	c := e.ir.V128Consts[nd.Imm32]
	d := e.destFP(nd, 0)
	e.emitV128ConstBits(d, c[0], c[1])
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128Load(nd *irNode, sub uint8, base, idx Reg, scale byte, disp int32, hasIdx bool) {
	a := e.f.a
	f := e.f
	d := e.destFP(nd, 0)
	if d == 0 {
		e.xmm0Val = railIRNoVal
	}
	switch sub {
	case irMemV128:
		if hasIdx {
			a.MovdquLoadIdxScaled(d, base, idx, scale, disp)
		} else {
			e.emitV128LoadDisp(d, base, disp)
		}
	case irMemV128Load8x8S, irMemV128Load8x8U,
		irMemV128Load16x4S, irMemV128Load16x4U,
		irMemV128Load32x2S, irMemV128Load32x2U:
		if hasIdx {
			a.FLoadIdxScaled(d, base, idx, scale, disp, true)
		} else {
			a.FLoadDisp(d, base, disp, true)
		}
		if f.cpuHas(shared.AMD64AVX | shared.AMD64SSE41) {
			switch sub {
			case irMemV128Load8x8S:
				opVPmovsxbw.emit(f, d, d)
			case irMemV128Load8x8U:
				opVPmovzxbw.emit(f, d, d)
			case irMemV128Load16x4S:
				opVPmovsxwd.emit(f, d, d)
			case irMemV128Load16x4U:
				opVPmovzxwd.emit(f, d, d)
			case irMemV128Load32x2S:
				opVPmovsxdq.emit(f, d, d)
			case irMemV128Load32x2U:
				opVPmovzxdq.emit(f, d, d)
			}
			break
		}
		e.invalidateSIMDScratch()
		switch sub {
		case irMemV128Load8x8S:
			opVPunpcklbw.emit(f, d, d, d)
			opVPsrawImm.emit(f, d, d, 8)
		case irMemV128Load8x8U:
			z := Reg(1)
			if d == z {
				z = 0
			}
			opVPxor.emit(f, z, z, z)
			opVPunpcklbw.emit(f, d, d, z)
		case irMemV128Load16x4S:
			opVPunpcklwd.emit(f, d, d, d)
			opVPsradImm.emit(f, d, d, 16)
		case irMemV128Load16x4U:
			z := Reg(1)
			if d == z {
				z = 0
			}
			opVPxor.emit(f, z, z, z)
			opVPunpcklwd.emit(f, d, d, z)
		case irMemV128Load32x2S:
			e.withSimdTemps(maskOf(d), 2, func(t [3]Reg) {
				opVPxor.emit(f, t[0], t[0], t[0])
				opVPcmpgtd.emit(f, t[1], t[0], d)
				opVPunpckldq.emit(f, d, d, t[1])
			})
		case irMemV128Load32x2U:
			z := Reg(1)
			if d == z {
				z = 0
			}
			opVPxor.emit(f, z, z, z)
			opVPunpckldq.emit(f, d, d, z)
		}
	case irMemV128Load8Splat, irMemV128Load16Splat, irMemV128Load32Splat, irMemV128Load64Splat:
		sz := irMemSizeBytes(sub)
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		if hasIdx {
			a.LoadIdxScaled(RAX, base, idx, scale, disp, sz, false, sz == 8)
		} else if sz == 4 {
			a.Load32(RAX, base, disp)
		} else if sz == 8 {
			a.Load64(RAX, base, disp)
		} else {
			a.XorSelf32(RDX)
			a.LoadIdx(RAX, base, RDX, disp, sz, false, false)
		}
		e.emitV128SplatGP(d, RAX, sz)
	case irMemV128Load32Zero, irMemV128Load64Zero:
		f64 := sub == irMemV128Load64Zero
		if hasIdx {
			a.FLoadIdxScaled(d, base, idx, scale, disp, f64)
		} else {
			a.FLoadDisp(d, base, disp, f64)
		}
	}
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128SplatGP(d, src Reg, size int) {
	a := e.f.a
	switch size {
	case 1:
		if e.f.cpuHas(shared.AMD64AVX | shared.AMD64AVX2) {
			e.emitMovGprToXmm(d, src, false)
			opVPbroadcastb.emit(e.f, d, d)
			return
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		if src != RAX {
			a.MovRegReg32(RAX, src)
		}
		a.AluRI(4, RAX, 0xff, false)
		a.MovImm64(RDX, 0x0101010101010101)
		a.IMul(RAX, RDX, true)
		e.emitMovGprToXmm(d, RAX, true)
		opVPunpcklqdq.emit(e.f, d, d, d)
	case 2:
		if e.f.cpuHas(shared.AMD64AVX | shared.AMD64AVX2) {
			e.emitMovGprToXmm(d, src, false)
			opVPbroadcastw.emit(e.f, d, d)
			return
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		if src != RAX {
			a.MovRegReg32(RAX, src)
		}
		a.AluRI(4, RAX, 0xffff, false)
		a.MovImm64(RDX, 0x0001000100010001)
		a.IMul(RAX, RDX, true)
		e.emitMovGprToXmm(d, RAX, true)
		opVPunpcklqdq.emit(e.f, d, d, d)
	case 4:
		e.emitMovGprToXmm(d, src, false)
		e.emitPshufd(d, d, 0x00)
	case 8:
		e.emitMovGprToXmm(d, src, true)
		opVPunpcklqdq.emit(e.f, d, d, d)
	}
}

func (e *zColdEmitter) emitPshufd(dst, src Reg, imm byte) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VPshufd(dst, src, imm)
		return
	}
	e.f.a.Pshufd(dst, src, imm)
}

func (e *zColdEmitter) emitMovGprToXmm(dst, src Reg, is64 bool) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VMovGprToXmm(dst, src, is64)
		return
	}
	e.f.a.MovGprToXmm(dst, src, is64)
}

func (e *zColdEmitter) emitMovXmmToGpr(dst, src Reg, is64 bool) {
	if e.f.cpuHas(shared.AMD64AVX) {
		e.f.a.VMovXmmToGpr(dst, src, is64)
		return
	}
	e.f.a.MovXmmToGpr(dst, src, is64)
}

func (e *zColdEmitter) emitV128Unary(nid uint16, nd *irNode) {
	a := e.f.a
	f := e.f
	sub := nd.Imm32

	// Reductions / conditions returning i32
	switch sub {
	case 83: // v128.any_true
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		f.emitVPtest(r0, r0)
		a.SetccReg(condNE, d)
		e.commitGP(nd, d)
		return
	case 99, 131, 163, 195: // all_true
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		e.invalidateSIMDScratch()
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		var cmpOp simdBinaryOp
		switch sub {
		case 99:
			cmpOp = opVPcmpeqb
		case 131:
			cmpOp = opVPcmpeqw
		case 163:
			cmpOp = opVPcmpeqd
		default:
			cmpOp = opVPcmpeqq
		}
		e.withSimdTemps(maskOf(r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			cmpOp.emit(f, t[0], r0, t[0])
			opVPmovmskb.emit(f, d, t[0])
		})
		a.TestSelf(d, false)
		a.SetccReg(condE, d)
		e.commitGP(nd, d)
		return
	case 100: // i8x16.bitmask
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		opVPmovmskb.emit(f, d, r0)
		e.commitGP(nd, d)
		return
	case 132: // i16x8.bitmask
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		e.invalidateSIMDScratch()
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		e.withSimdTemps(maskOf(r0), 1, func(t [3]Reg) {
			opVPacksswb.emit(f, t[0], r0, r0)
			opVPmovmskb.emit(f, d, t[0])
		})
		a.AluRI(4, d, 0x00ff, false)
		e.commitGP(nd, d)
		return
	case 164: // i32x4.bitmask
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		opVMovmskps.emit(f, d, r0)
		e.commitGP(nd, d)
		return
	case 196: // i64x2.bitmask
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		opVMovmskpd.emit(f, d, r0)
		e.commitGP(nd, d)
		return
	case 21, 22, 24, 25, 27, 29: // integer extract_lane
		r0 := e.loadFP(nd.Arg0, 0)
		d := e.destGP(nd, RAX)
		lane := nd.Sub
		switch sub {
		case 21, 22:
			f.emitPextrLane(d, r0, lane, 1)
			if sub == 21 {
				a.Movsx8(d, d, false)
			}
		case 24, 25:
			if f.cpuHas(shared.AMD64AVX) {
				a.VPextrw(d, r0, lane)
			} else {
				a.Pextrw(d, r0, lane)
			}
			if sub == 24 {
				a.Movsx16(d, d, false)
			}
		case 27:
			if lane == 0 {
				e.emitMovXmmToGpr(d, r0, false)
			} else {
				f.emitPextrLane(d, r0, lane, 4)
			}
		case 29:
			if lane == 0 {
				e.emitMovXmmToGpr(d, r0, true)
			} else {
				f.emitPextrLane(d, r0, lane, 8)
			}
		}
		e.commitGP(nd, d)
		return
	}

	// Results in XMM (v128 or scalar f32/f64 extract_lane)
	d := e.destFP(nd, 0)
	if d == 0 {
		e.xmm0Val = railIRNoVal
	}

	// Splats
	switch sub {
	case 15, 16, 17, 18:
		if a0 := &e.ir.Nodes[nd.Arg0]; a0.Op.IsConst() {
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
		r0 := e.loadGP(nd.Arg0, RAX)
		sz := 1 << (sub - 15)
		e.emitV128SplatGP(d, r0, sz)
		e.commitFP(nd, d)
		return
	case 19: // f32x4.splat
		if a0 := &e.ir.Nodes[nd.Arg0]; a0.Op.IsConst() {
			w := uint64(uint32(a0.Imm64))
			lo := w | (w << 32)
			e.emitV128ConstBits(d, lo, lo)
			e.commitFP(nd, d)
			return
		}
		r0 := e.loadFP(nd.Arg0, 0)
		e.emitPshufd(d, r0, 0x00)
		e.commitFP(nd, d)
		return
	case 20: // f64x2.splat
		if a0 := &e.ir.Nodes[nd.Arg0]; a0.Op.IsConst() {
			e.emitV128ConstBits(d, a0.Imm64, a0.Imm64)
			e.commitFP(nd, d)
			return
		}
		r0 := e.loadFP(nd.Arg0, 0)
		opVPunpcklqdq.emit(f, d, r0, r0)
		e.commitFP(nd, d)
		return
	case 31: // f32x4.extract_lane
		r0 := e.loadFP(nd.Arg0, 0)
		if nd.Sub != 0 {
			e.emitPshufd(d, r0, nd.Sub)
		} else if d != r0 {
			f.mov128(d, r0)
		}
		e.commitFP(nd, d)
		return
	case 33: // f64x2.extract_lane
		r0 := e.loadFP(nd.Arg0, 0)
		if nd.Sub != 0 {
			e.emitPshufd(d, r0, 0xee)
		} else if d != r0 {
			f.mov128(d, r0)
		}
		e.commitFP(nd, d)
		return
	}

	// VEX memory-operand folding for 128-bit unary ops (fused v128.load or spilled [RSP+off]).
	if f.cpuHas(shared.AMD64AVX) {
		if memMap, memPP, memOp, canFold := amd64V128UnaryMemFoldSpec(f, sub); canFold {
			if e.fused[nd.Arg0] {
				ln := &e.ir.Nodes[nd.Arg0]
				rAddr := e.loadGP(ln.Arg0, RAX)
				rBase := RBX
				if ln.Sub&irMemConstBaseFlag != 0 {
					rBase = Reg(e.ir.Nodes[ln.Arg2].PhysReg)
				}
				a.VexMapMemIdxScaled(memMap, memPP, memOp, d, 0, rBase, rAddr, ln.MemScale(), int32(ln.Imm32))
				e.commitFP(nd, d)
				return
			}
			a0 := &e.ir.Nodes[nd.Arg0]
			if a0.PhysReg == t2.RegNone && !a0.Op.IsConst() && !(a0.Op == irConstV128 && a0.Remat) && a0.HomeSlot != t2.NoSlot && nd.Arg0 != e.xmm0Val && nd.Arg0 != e.xmm1Val {
				a.VexMapMemDisp(memMap, memPP, memOp, d, 0, RSP, e.spillOff(a0.HomeSlot))
				e.commitFP(nd, d)
				return
			}
		}
	}

	r0 := e.loadFP(nd.Arg0, 0)
	e.invalidateSIMDScratch()

	// Unary eq/ne against zero vector
	switch sub {
	case 35, 36, 45, 46, 55, 56, 214, 215:
		var cmpOp simdBinaryOp
		switch sub {
		case 35, 36:
			cmpOp = opVPcmpeqb
		case 45, 46:
			cmpOp = opVPcmpeqw
		case 55, 56:
			cmpOp = opVPcmpeqd
		default:
			cmpOp = opVPcmpeqq
		}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			cmpOp.emit(f, d, r0, t[0])
			if sub == 36 || sub == 46 || sub == 56 || sub == 215 {
				opVPcmpeqb.emit(f, t[0], t[0], t[0])
				opVPxor.emit(f, d, d, t[0])
			}
		})
		e.commitFP(nd, d)
		return
	}

	switch sub {
	case 77: // v128.not
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPcmpeqb.emit(f, t[0], t[0], t[0])
			opVPxor.emit(f, d, r0, t[0])
		})
	case 94: // f32x4.demote_f64x2_zero
		opVcvtpd2ps.emit(f, d, r0)
	case 95: // f64x2.promote_low_f32x4
		opVcvtps2pd.emit(f, d, r0)
	case 96: // i8x16.abs
		opVPabsb.emit(f, d, r0)
	case 128: // i16x8.abs
		opVPabsw.emit(f, d, r0)
	case 160: // i32x4.abs
		opVPabsd.emit(f, d, r0)
	case 192: // i64x2.abs
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			opVPcmpgtq.emit(f, t[0], t[0], r0)
			opVPxor.emit(f, d, r0, t[0])
			opVPsubq.emit(f, d, d, t[0])
		})
	case 97, 129, 161, 193: // int neg
		var subOp simdBinaryOp
		switch sub {
		case 97:
			subOp = opVPsubb
		case 129:
			subOp = opVPsubw
		case 161:
			subOp = opVPsubd
		default:
			subOp = opVPsubq
		}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			subOp.emit(f, d, t[0], r0)
		})
	case 98: // i8x16.popcnt
		e.withSimdTemps(maskOf(d, r0), 3, func(t [3]Reg) {
			hi, mask, lut := t[0], t[1], t[2]
			opVPsrlwImm.emit(f, hi, r0, 4)
			e.emitV128ConstBits(mask, 0x0f0f0f0f0f0f0f0f, 0x0f0f0f0f0f0f0f0f)
			e.emitV128ConstBits(lut, 0x0302020102010100, 0x0403030203020201)
			opVPand.emit(f, d, r0, mask)
			opVPand.emit(f, hi, hi, mask)
			opVPshufb.emit(f, d, lut, d)
			opVPshufb.emit(f, hi, lut, hi)
			opVPaddb.emit(f, d, d, hi)
		})
	case 103:
		f.emitVFRoundPacked(d, r0, false, roundCeil)
	case 104:
		f.emitVFRoundPacked(d, r0, false, roundFloor)
	case 105:
		f.emitVFRoundPacked(d, r0, false, roundTrunc)
	case 106:
		f.emitVFRoundPacked(d, r0, false, roundNearest)
	case 116:
		f.emitVFRoundPacked(d, r0, true, roundCeil)
	case 117:
		f.emitVFRoundPacked(d, r0, true, roundFloor)
	case 122:
		f.emitVFRoundPacked(d, r0, true, roundTrunc)
	case 148:
		f.emitVFRoundPacked(d, r0, true, roundNearest)
	case 124, 125: // i16x8.extadd_pairwise_i8x16_{s,u}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			ones := t[0]
			opVPcmpeqb.emit(f, ones, ones, ones)
			opVPabsb.emit(f, ones, ones)
			if sub == 124 {
				opVPmaddubsw.emit(f, d, ones, r0)
			} else {
				opVPmaddubsw.emit(f, d, r0, ones)
			}
		})
	case 126: // i32x4.extadd_pairwise_i16x8_s
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			ones := t[0]
			opVPcmpeqw.emit(f, ones, ones, ones)
			opVPsrlwImm.emit(f, ones, ones, 15)
			opVPmaddwd.emit(f, d, r0, ones)
		})
	case 127: // i32x4.extadd_pairwise_i16x8_u
		e.withSimdTemps(maskOf(d, r0), 2, func(t [3]Reg) {
			hi, z := t[0], t[1]
			opVPxor.emit(f, z, z, z)
			opVPunpckhwd.emit(f, hi, r0, z)
			opVPunpcklwd.emit(f, d, r0, z)
			opVPhaddd.emit(f, d, d, hi)
		})
	case 135, 136: // i16x8.extend_{low,high}_i8x16_s
		if sub == 135 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovsxbw.emit(f, d, r0)
			break
		}
		if sub == 136 {
			opVPunpckhbw.emit(f, d, r0, r0)
		} else {
			opVPunpcklbw.emit(f, d, r0, r0)
		}
		opVPsrawImm.emit(f, d, d, 8)
	case 137, 138: // i16x8.extend_{low,high}_i8x16_u
		if sub == 137 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovzxbw.emit(f, d, r0)
			break
		}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			if sub == 138 {
				opVPunpckhbw.emit(f, d, r0, t[0])
			} else {
				opVPunpcklbw.emit(f, d, r0, t[0])
			}
		})
	case 167, 168: // i32x4.extend_{low,high}_i16x8_s
		if sub == 167 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovsxwd.emit(f, d, r0)
			break
		}
		if sub == 168 {
			opVPunpckhwd.emit(f, d, r0, r0)
		} else {
			opVPunpcklwd.emit(f, d, r0, r0)
		}
		opVPsradImm.emit(f, d, d, 16)
	case 169, 170: // i32x4.extend_{low,high}_i16x8_u
		if sub == 169 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovzxwd.emit(f, d, r0)
			break
		}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			if sub == 170 {
				opVPunpckhwd.emit(f, d, r0, t[0])
			} else {
				opVPunpcklwd.emit(f, d, r0, t[0])
			}
		})
	case 199, 200: // i64x2.extend_{low,high}_i32x4_s
		if sub == 199 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovsxdq.emit(f, d, r0)
			break
		}
		e.withSimdTemps(maskOf(d, r0), 2, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			opVPcmpgtd.emit(f, t[1], t[0], r0)
			if sub == 200 {
				opVPunpckhdq.emit(f, d, r0, t[1])
			} else {
				opVPunpckldq.emit(f, d, r0, t[1])
			}
		})
	case 201, 202: // i64x2.extend_{low,high}_i32x4_u
		if sub == 201 && f.cpuHas(shared.AMD64SSE41) {
			opVPmovzxdq.emit(f, d, r0)
			break
		}
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			opVPxor.emit(f, t[0], t[0], t[0])
			if sub == 202 {
				opVPunpckhdq.emit(f, d, r0, t[0])
			} else {
				opVPunpckldq.emit(f, d, r0, t[0])
			}
		})
	case 224, 236: // f32x4.abs / f64x2.abs
		if e.f.cpuHas(shared.AMD64AVX) {
			if sub == 224 {
				site := a.VexMapMemRipPlaceholder(0, 0, 0x54, d, r0)
				f.recordV128Const(0x7fffffff7fffffff, 0x7fffffff7fffffff, site)
			} else {
				site := a.VexMapMemRipPlaceholder(0, 1, 0x54, d, r0)
				f.recordV128Const(0x7fffffffffffffff, 0x7fffffffffffffff, site)
			}
		} else {
			e.raxVal = railIRNoVal
			if sub == 224 {
				a.MovImm32(RAX, 0x7FFF_FFFF)
				a.MovGprToXmm(1, RAX, false)
				a.Pshufd(1, 1, 0x00)
			} else {
				a.MovImm64(RAX, 0x7FFF_FFFF_FFFF_FFFF)
				a.MovGprToXmm(1, RAX, true)
				a.SseRR(0x66, 0x6C, 1, 1, false)
			}
			if d != r0 {
				a.SseRR(0x66, 0x6F, d, r0, false)
			}
			a.SseRR(0x66, 0xDB, d, 1, false)
		}
	case 225, 237: // f32x4.neg / f64x2.neg
		if e.f.cpuHas(shared.AMD64AVX) {
			if sub == 225 {
				site := a.VexMapMemRipPlaceholder(0, 0, 0x57, d, r0)
				f.recordV128Const(0x8000000080000000, 0x8000000080000000, site)
			} else {
				site := a.VexMapMemRipPlaceholder(0, 1, 0x57, d, r0)
				f.recordV128Const(0x8000000000000000, 0x8000000000000000, site)
			}
		} else {
			e.raxVal = railIRNoVal
			if sub == 225 {
				a.MovImm32(RAX, -0x8000_0000)
				a.MovGprToXmm(1, RAX, false)
				a.Pshufd(1, 1, 0x00)
			} else {
				a.MovImm64(RAX, 0x8000_0000_0000_0000)
				a.MovGprToXmm(1, RAX, true)
				a.SseRR(0x66, 0x6C, 1, 1, false)
			}
			if d != r0 {
				a.SseRR(0x66, 0x6F, d, r0, false)
			}
			a.SseRR(0x66, 0xEF, d, 1, false)
		}
	case 227: // f32x4.sqrt
		if e.f.cpuHas(shared.AMD64AVX) {
			simdUnaryOp(0x51).emit(f, d, r0)
		} else {
			a.SseRR(0x00, 0x51, d, r0, false)
		}
	case 239: // f64x2.sqrt
		if e.f.cpuHas(shared.AMD64AVX) {
			simdUnaryOp(0x51|1<<8).emit(f, d, r0)
		} else {
			a.SseRR(0x66, 0x51, d, r0, false)
		}
	case 248, 257: // i32x4.trunc_sat_f32x4_s / relaxed
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			tmp := t[0]
			f.emitVFCmpPacked(tmp, r0, r0, false, vfcmpEqOQ)
			f.emitVSseRRR(0, 0x54, d, r0, tmp)
			f.emitVSseRRR(0, 0x57, tmp, tmp, d)
			opVcvttps2dq.emit(f, d, d)
			f.emitVSseRRR(0, 0x54, tmp, tmp, d)
			opVPsradImm.emit(f, tmp, tmp, 31)
			opVPxor.emit(f, d, d, tmp)
		})
	case 249, 258: // i32x4.trunc_sat_f32x4_u / relaxed
		e.withSimdTemps(maskOf(d, r0), 3, func(t [3]Reg) {
			zero, tmp, tmp2 := t[0], t[1], t[2]
			opVPxor.emit(f, zero, zero, zero)
			f.emitVSseRRR(0, 0x5F, d, r0, zero)
			opVPcmpeqd.emit(f, tmp, tmp, tmp)
			opVPsrldImm.emit(f, tmp, tmp, 1)
			opVcvtdq2ps.emit(f, tmp, tmp)
			f.mov128(tmp2, d)
			opVcvttps2dq.emit(f, d, d)
			f.emitVSseRRR(0, 0x5C, tmp2, tmp2, tmp)
			f.emitVFCmpPacked(tmp, tmp, tmp2, false, vfcmpLeOQ)
			opVcvttps2dq.emit(f, tmp2, tmp2)
			opVPxor.emit(f, tmp2, tmp2, tmp)
			opVPmaxsd.emit(f, tmp2, tmp2, zero)
			opVPaddd.emit(f, d, d, tmp2)
		})
	case 250: // f32x4.convert_i32x4_s
		opVcvtdq2ps.emit(f, d, r0)
	case 251: // f32x4.convert_i32x4_u
		e.withSimdTemps(maskOf(d, r0), 2, func(t [3]Reg) {
			mask, hi := t[0], t[1]
			e.emitV128ConstBits(mask, 0x0000ffff0000ffff, 0x0000ffff0000ffff)
			opVPsrldImm.emit(f, hi, r0, 16)
			opVPand.emit(f, d, r0, mask)
			opVcvtdq2ps.emit(f, d, d)
			opVcvtdq2ps.emit(f, hi, hi)
			e.emitV128ConstBits(mask, 0x4780000047800000, 0x4780000047800000)
			f.emitVFPackedMul(hi, hi, mask, false)
			f.emitVFPackedAdd(d, d, hi, false)
		})
	case 252, 259: // i32x4.trunc_sat_f64x2_s_zero / relaxed
		e.withSimdTemps(maskOf(d, r0), 2, func(t [3]Reg) {
			tmp, maxc := t[0], t[1]
			f.emitVFCmpPacked(tmp, r0, r0, true, vfcmpEqOQ)
			e.emitV128ConstBits(maxc, 0x41dfffffffc00000, 0x41dfffffffc00000)
			f.emitVSseRRR(0, 0x54, tmp, tmp, maxc)
			f.emitVSseRRR(1, 0x5d, d, r0, tmp)
			opVcvttpd2dq.emit(f, d, d)
		})
	case 253, 260: // i32x4.trunc_sat_f64x2_u_zero / relaxed
		e.withSimdTemps(maskOf(d, r0), 2, func(t [3]Reg) {
			zero, tmp := t[0], t[1]
			opVPxor.emit(f, zero, zero, zero)
			f.emitVSseRRR(1, 0x5f, d, r0, zero)
			e.emitV128ConstBits(tmp, 0x41efffffffe00000, 0x41efffffffe00000)
			f.emitVSseRRR(1, 0x5d, d, d, tmp)
			f.emitVFRoundPacked(d, d, true, roundTrunc)
			e.emitV128ConstBits(tmp, 0x4330000000000000, 0x4330000000000000)
			f.emitVSseRRR(1, 0x58, d, d, tmp)
			f.emitVShufps(d, d, zero, 0b00_00_10_00)
		})
	case 254: // f64x2.convert_low_i32x4_s
		opVcvtdq2pd.emit(f, d, r0)
	case 255: // f64x2.convert_low_i32x4_u
		e.withSimdTemps(maskOf(d, r0), 1, func(t [3]Reg) {
			tmp := t[0]
			opVPxor.emit(f, tmp, tmp, tmp)
			opVPunpckldq.emit(f, d, r0, tmp)
			e.emitV128ConstBits(tmp, 0x4330000000000000, 0x4330000000000000)
			opVPor.emit(f, d, d, tmp)
			f.emitVFPackedSub(d, d, tmp, true)
		})
	}
	e.commitFP(nd, d)
}

// amd64V128UnaryMemFoldSpec returns VEX encoding parameters for 128-bit unary
// ops whose memory form reads the full 128 bits (preserving exact Wasm bounds
// trapping semantics when folding a fused v128.load).
func amd64V128UnaryMemFoldSpec(f *zT1Fn, sub uint32) (memMap, memPP, memOp byte, ok bool) {
	switch sub {
	case 94: // f32x4.demote_f64x2_zero (vcvtpd2ps)
		return 0, 1, 0x5A, true
	case 96: // i8x16.abs (vpabsb)
		if f.cpuHas(shared.AMD64SSSE3) {
			return 0x38, 1, 0x1C, true
		}
	case 128: // i16x8.abs (vpabsw)
		if f.cpuHas(shared.AMD64SSSE3) {
			return 0x38, 1, 0x1D, true
		}
	case 160: // i32x4.abs (vpabsd)
		if f.cpuHas(shared.AMD64SSSE3) {
			return 0x38, 1, 0x1E, true
		}
	case 227: // f32x4.sqrt (vsqrtps)
		return 0, 0, 0x51, true
	case 239: // f64x2.sqrt (vsqrtpd)
		return 0, 1, 0x51, true
	case 250: // f32x4.convert_i32x4_s (vcvtdq2ps)
		return 0, 0, 0x5B, true
	}
	return 0, 0, 0, false
}

func amd64V128MemFoldSpec(f *zT1Fn, sub uint32) (memMap, memPP, memOp byte, comm, ok bool) {
	var needFeat shared.AMD64Features
	ok = true
	switch sub {
	case 35:
		memPP, memOp, comm = 1, 0x74, true
	case 39:
		memPP, memOp = 1, 0x64
	case 45:
		memPP, memOp, comm = 1, 0x75, true
	case 49:
		memPP, memOp = 1, 0x65
	case 55:
		memPP, memOp, comm = 1, 0x76, true
	case 59:
		memPP, memOp = 1, 0x66
	case 214:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x29, true, shared.AMD64SSE41
	case 217:
		memMap, memPP, memOp, needFeat = 0x38, 1, 0x37, shared.AMD64SSE42
	case 78:
		memPP, memOp, comm = 1, 0xDB, true
	case 80:
		memPP, memOp, comm = 1, 0xEB, true
	case 81:
		memPP, memOp, comm = 1, 0xEF, true
	case 110:
		memPP, memOp, comm = 1, 0xFC, true
	case 111:
		memPP, memOp, comm = 1, 0xEC, true
	case 112:
		memPP, memOp, comm = 1, 0xDC, true
	case 113:
		memPP, memOp = 1, 0xF8
	case 114:
		memPP, memOp = 1, 0xE8
	case 115:
		memPP, memOp = 1, 0xD8
	case 118:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x38, true, shared.AMD64SSE41
	case 119:
		memPP, memOp, comm = 1, 0xDA, true
	case 120:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3C, true, shared.AMD64SSE41
	case 121:
		memPP, memOp, comm = 1, 0xDE, true
	case 142:
		memPP, memOp, comm = 1, 0xFD, true
	case 143:
		memPP, memOp, comm = 1, 0xED, true
	case 144:
		memPP, memOp, comm = 1, 0xDD, true
	case 145:
		memPP, memOp = 1, 0xF9
	case 146:
		memPP, memOp = 1, 0xE9
	case 147:
		memPP, memOp = 1, 0xD9
	case 149:
		memPP, memOp, comm = 1, 0xD5, true
	case 150:
		memPP, memOp, comm = 1, 0xEA, true
	case 151:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3A, true, shared.AMD64SSE41
	case 152:
		memPP, memOp, comm = 1, 0xEE, true
	case 153:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3E, true, shared.AMD64SSE41
	case 174:
		memPP, memOp, comm = 1, 0xFE, true
	case 177:
		memPP, memOp = 1, 0xFA
	case 181:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x40, true, shared.AMD64SSE41
	case 182:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x39, true, shared.AMD64SSE41
	case 183:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3B, true, shared.AMD64SSE41
	case 184:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3D, true, shared.AMD64SSE41
	case 185:
		memMap, memPP, memOp, comm, needFeat = 0x38, 1, 0x3F, true, shared.AMD64SSE41
	case 186:
		memPP, memOp, comm = 1, 0xF5, true
	case 206:
		memPP, memOp, comm = 1, 0xD4, true
	case 209:
		memPP, memOp = 1, 0xFB
	case 228:
		memPP, memOp, comm = 0, 0x58, true
	case 229:
		memPP, memOp = 0, 0x5C
	case 230:
		memPP, memOp, comm = 0, 0x59, true
	case 231:
		memPP, memOp = 0, 0x5E
	case 240:
		memPP, memOp, comm = 1, 0x58, true
	case 241:
		memPP, memOp = 1, 0x5C
	case 242:
		memPP, memOp, comm = 1, 0x59, true
	case 243:
		memPP, memOp = 1, 0x5E
	default:
		ok = false
	}
	if ok && needFeat != 0 && !f.cpuHas(needFeat) {
		ok = false
	}
	return
}

func (e *zColdEmitter) emitV128Binary(nd *irNode) {
	a := e.f.a
	f := e.f
	sub := nd.Imm32

	// replace_lane (arg0 = v128, arg1 = scalar GP/FP)
	switch sub {
	case 23, 26, 28, 30:
		rV := e.loadFP(nd.Arg0, 0)
		rS := e.loadGP(nd.Arg1, RAX)
		d := e.destFP(nd, 0)
		if d == 0 {
			e.xmm0Val = railIRNoVal
		}
		lane := nd.Sub
		if f.cpuHas(shared.AMD64AVX | shared.AMD64SSE41) {
			switch sub {
			case 23:
				a.VPinsrb(d, rV, rS, lane)
			case 26:
				a.VPinsrw(d, rV, rS, lane)
			case 28:
				a.VPinsrd(d, rV, rS, lane)
			case 30:
				a.VPinsrq(d, rV, rS, lane)
			}
			e.commitFP(nd, d)
			return
		}
		if d != rV {
			f.mov128(d, rV)
		}
		switch sub {
		case 23:
			f.emitPinsrLane(d, rS, lane, 1)
		case 26:
			a.Pinsrw(d, rS, lane)
		case 28:
			f.emitPinsrLane(d, rS, lane, 4)
		case 30:
			f.emitPinsrLane(d, rS, lane, 8)
		}
		e.commitFP(nd, d)
		return
	case 32, 34:
		rV := e.loadFP(nd.Arg0, 0)
		rS := e.loadFP(nd.Arg1, 1)
		d := e.destFP(nd, 0)
		if d == 0 {
			e.xmm0Val = railIRNoVal
		}
		if f.cpuHas(shared.AMD64AVX) {
			if sub == 32 {
				a.VInsertps(d, rV, rS, nd.Sub<<4)
			} else if nd.Sub == 0 {
				a.VMovsdReg(d, rV, rS)
			} else {
				a.VMovlhps(d, rV, rS)
			}
			e.commitFP(nd, d)
			return
		}
		e.raxVal = railIRNoVal
		a.MovXmmToGpr(RAX, rS, sub == 34)
		if d != rV {
			f.mov128(d, rV)
		}
		if sub == 32 {
			f.emitPinsrLane(d, RAX, nd.Sub, 4)
		} else {
			f.emitPinsrLane(d, RAX, nd.Sub, 8)
		}
		e.commitFP(nd, d)
		return
	}

	// Vector shifts (arg0 = v128, arg1 = i32 count)
	switch sub {
	case 107, 108, 109, 139, 140, 141, 171, 172, 173, 203, 204, 205:
		e.emitV128Shift(nd)
		return
	}

	// VEX memory-operand folding: fold fused v128.load, RIP-relative v128.const,
	// or spilled [RSP+off] directly into single-op AVX instructions.
	if f.cpuHas(shared.AMD64AVX) {
		if memMap, memPP, memOp, comm, canFold := amd64V128MemFoldSpec(f, sub); canFold {
			if e.fused[nd.Arg1] || (comm && e.fused[nd.Arg0]) {
				loadID, otherID := nd.Arg1, nd.Arg0
				if comm && e.fused[nd.Arg0] {
					loadID, otherID = nd.Arg0, nd.Arg1
				}
				ln := &e.ir.Nodes[loadID]
				rOther := e.loadFP(otherID, 0)
				rAddr := e.loadGP(ln.Arg0, RAX)
				rBase := RBX
				if ln.Sub&irMemConstBaseFlag != 0 {
					rBase = Reg(e.ir.Nodes[ln.Arg2].PhysReg)
				}
				d := e.destFP(nd, 0)
				if d == 0 {
					e.xmm0Val = railIRNoVal
				}
				a.VexMapMemIdxScaled(memMap, memPP, memOp, d, rOther, rBase, rAddr, ln.MemScale(), int32(ln.Imm32))
				e.commitFP(nd, d)
				return
			}
			isNonZeroConst := func(v uint16) bool {
				vn := &e.ir.Nodes[v]
				if vn.Op != irConstV128 || vn.PhysReg != t2.RegNone || !vn.Remat {
					return false
				}
				c := e.ir.V128Consts[vn.Imm32]
				return c[0] != 0 || c[1] != 0
			}
			if isNonZeroConst(nd.Arg1) {
				r0 := e.loadFP(nd.Arg0, 0)
				d := e.destFP(nd, 0)
				if d == 0 {
					e.xmm0Val = railIRNoVal
				}
				c := e.ir.V128Consts[e.ir.Nodes[nd.Arg1].Imm32]
				site := a.VexMapMemRipPlaceholder(memMap, memPP, memOp, d, r0)
				f.recordV128Const(c[0], c[1], site)
				e.commitFP(nd, d)
				return
			}
			if comm && isNonZeroConst(nd.Arg0) {
				r1 := e.loadFP(nd.Arg1, 0)
				d := e.destFP(nd, 0)
				if d == 0 {
					e.xmm0Val = railIRNoVal
				}
				c := e.ir.V128Consts[e.ir.Nodes[nd.Arg0].Imm32]
				site := a.VexMapMemRipPlaceholder(memMap, memPP, memOp, d, r1)
				f.recordV128Const(c[0], c[1], site)
				e.commitFP(nd, d)
				return
			}
			isSpilled := func(v uint16) bool {
				vn := &e.ir.Nodes[v]
				return vn.PhysReg == t2.RegNone && !vn.Op.IsConst() && !(vn.Op == irConstV128 && vn.Remat) && vn.HomeSlot != t2.NoSlot && v != e.xmm0Val && v != e.xmm1Val
			}
			a0Spill, a1Spill := isSpilled(nd.Arg0), isSpilled(nd.Arg1)
			if a1Spill && !a0Spill {
				r0 := e.loadFP(nd.Arg0, 0)
				d := e.destFP(nd, 0)
				if d == 0 {
					e.xmm0Val = railIRNoVal
				}
				a.VexMapMemDisp(memMap, memPP, memOp, d, r0, RSP, e.spillOff(e.ir.Nodes[nd.Arg1].HomeSlot))
				e.commitFP(nd, d)
				return
			}
			if comm && a0Spill && !a1Spill {
				r1 := e.loadFP(nd.Arg1, 0)
				d := e.destFP(nd, 0)
				if d == 0 {
					e.xmm0Val = railIRNoVal
				}
				a.VexMapMemDisp(memMap, memPP, memOp, d, r1, RSP, e.spillOff(e.ir.Nodes[nd.Arg0].HomeSlot))
				e.commitFP(nd, d)
				return
			}
		}
	}

	r0 := e.loadFP(nd.Arg0, 0)
	r1 := e.loadFP(nd.Arg1, 1)
	d := e.destFP(nd, 0)
	if d == 0 {
		e.xmm0Val = railIRNoVal
	}

	// Baseline SSE2 fast-path for SLP ops when AVX is absent
	if !f.cpuHas(shared.AMD64AVX) {
		if d == r1 && d != r0 {
			a.SseRR(0x66, 0x6F, 1, r1, false)
			e.xmm1Val, e.xmm1Mask = railIRNoVal, 0
			r1 = 1
		}
		if d != r0 {
			a.SseRR(0x66, 0x6F, d, r0, false)
		}
		switch sub {
		case 78:
			a.SseRR(0x66, 0xDB, d, r1, false)
		case 80:
			a.SseRR(0x66, 0xEB, d, r1, false)
		case 81:
			a.SseRR(0x66, 0xEF, d, r1, false)
		case 174:
			a.SseRR(0x66, 0xFE, d, r1, false)
		case 177:
			a.SseRR(0x66, 0xFA, d, r1, false)
		case 206:
			a.SseRR(0x66, 0xD4, d, r1, false)
		case 209:
			a.SseRR(0x66, 0xFB, d, r1, false)
		case 228:
			a.SseRR(0x00, 0x58, d, r1, false)
		case 229:
			a.SseRR(0x00, 0x5C, d, r1, false)
		case 230:
			a.SseRR(0x00, 0x59, d, r1, false)
		case 231:
			a.SseRR(0x00, 0x5E, d, r1, false)
		case 240:
			a.SseRR(0x66, 0x58, d, r1, false)
		case 241:
			a.SseRR(0x66, 0x5C, d, r1, false)
		case 242:
			a.SseRR(0x66, 0x59, d, r1, false)
		case 243:
			a.SseRR(0x66, 0x5E, d, r1, false)
		}
		e.commitFP(nd, d)
		return
	}

	e.invalidateSIMDScratch()

	// Helper for inverted binary ops (not(op(a, b)))
	emitBinNot := func(op simdBinaryOp, lhs, rhs Reg) {
		e.withSimdTemps(maskOf(d, lhs, rhs), 1, func(t [3]Reg) {
			op.emit(f, d, lhs, rhs)
			opVPcmpeqb.emit(f, t[0], t[0], t[0])
			opVPxor.emit(f, d, d, t[0])
		})
	}
	emitUnsignedCmp := func(mmOp, eqOp simdBinaryOp, invert bool) {
		e.withSimdTemps(maskOf(d, r0, r1), 1, func(t [3]Reg) {
			mmOp.emit(f, t[0], r0, r1)
			eqOp.emit(f, d, t[0], r0)
			if invert {
				opVPcmpeqb.emit(f, t[0], t[0], t[0])
				opVPxor.emit(f, d, d, t[0])
			}
		})
	}

	switch sub {
	case 13: // i8x16.shuffle (2-vector)
		laneWords := e.ir.V128Consts[uint32(nd.Imm64)]
		var lanes [16]byte
		binary.LittleEndian.PutUint64(lanes[0:8], laneWords[0])
		binary.LittleEndian.PutUint64(lanes[8:16], laneWords[1])
		// Fast single-instruction 2-vector unpack patterns.
		switch lanes {
		case [16]byte{0, 16, 1, 17, 2, 18, 3, 19, 4, 20, 5, 21, 6, 22, 7, 23}:
			opVPunpcklbw.emit(f, d, r0, r1)
			break
		case [16]byte{8, 24, 9, 25, 10, 26, 11, 27, 12, 28, 13, 29, 14, 30, 15, 31}:
			opVPunpckhbw.emit(f, d, r0, r1)
			break
		case [16]byte{0, 1, 16, 17, 2, 3, 18, 19, 4, 5, 20, 21, 6, 7, 22, 23}:
			opVPunpcklwd.emit(f, d, r0, r1)
			break
		case [16]byte{8, 9, 24, 25, 10, 11, 26, 27, 12, 13, 28, 29, 14, 15, 30, 31}:
			opVPunpckhwd.emit(f, d, r0, r1)
			break
		case [16]byte{0, 1, 2, 3, 16, 17, 18, 19, 4, 5, 6, 7, 20, 21, 22, 23}:
			opVPunpckldq.emit(f, d, r0, r1)
			break
		case [16]byte{8, 9, 10, 11, 24, 25, 26, 27, 12, 13, 14, 15, 28, 29, 30, 31}:
			opVPunpckhdq.emit(f, d, r0, r1)
			break
		case [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23}:
			opVPunpcklqdq.emit(f, d, r0, r1)
			break
		case [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 24, 25, 26, 27, 28, 29, 30, 31}:
			opVPunpckhqdq.emit(f, d, r0, r1)
			break
		default:
			allA, allB := true, true
			for i := range 16 {
				if lanes[i] >= 16 {
					allA = false
				} else {
					allB = false
				}
			}
			if allA || allB {
				src := r0
				var base byte
				if allB {
					src = r1
					base = 16
				}
				// Check for 32-bit lane shuffle -> single vpshufd!
				isDword := true
				var shufImm byte
				for g := range 4 {
					b0 := lanes[g*4] - base
					if b0&3 != 0 || lanes[g*4+1]-base != b0+1 || lanes[g*4+2]-base != b0+2 || lanes[g*4+3]-base != b0+3 {
						isDword = false
						break
					}
					shufImm |= (b0 >> 2) << (g * 2)
				}
				if isDword {
					e.emitPshufd(d, src, shufImm)
					break
				}
				var m [16]byte
				for i := range 16 {
					m[i] = lanes[i] - base
				}
				mLo, mHi := v128MaskBits(m)
				if f.cpuHas(shared.AMD64AVX | shared.AMD64SSSE3) {
					site := a.VexMapMemRipPlaceholder(0x38, 1, 0x00, d, src)
					f.recordV128Const(mLo, mHi, site)
					break
				}
				e.withSimdTemps(maskOf(d, src), 1, func(t [3]Reg) {
					e.emitV128ConstBits(t[0], mLo, mHi)
					opVPshufb.emit(f, d, src, t[0])
				})
				break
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
			aLo, aHi := v128MaskBits(aMask)
			bLo, bHi := v128MaskBits(bMask)
			if f.cpuHas(shared.AMD64AVX | shared.AMD64SSSE3) {
				e.withSimdTemps(maskOf(d, r0, r1), 1, func(t [3]Reg) {
					sA := a.VexMapMemRipPlaceholder(0x38, 1, 0x00, t[0], r0)
					f.recordV128Const(aLo, aHi, sA)
					sB := a.VexMapMemRipPlaceholder(0x38, 1, 0x00, d, r1)
					f.recordV128Const(bLo, bHi, sB)
					opVPor.emit(f, d, t[0], d)
				})
				break
			}
			e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
				e.emitV128ConstBits(t[0], aLo, aHi)
				opVPshufb.emit(f, t[0], r0, t[0])
				e.emitV128ConstBits(t[1], bLo, bHi)
				opVPshufb.emit(f, t[1], r1, t[1])
				opVPor.emit(f, d, t[0], t[1])
			})
		}
	case 14: // i8x16.swizzle
		e.withSimdTemps(maskOf(d, r0, r1), 1, func(t [3]Reg) {
			e.emitV128ConstBits(t[0], 0x7070707070707070, 0x7070707070707070)
			opVPaddusb.emit(f, t[0], r1, t[0])
			opVPshufb.emit(f, d, r0, t[0])
		})
	case 256: // i8x16.relaxed_swizzle
		opVPshufb.emit(f, d, r0, r1)

	// Compares
	case 35:
		opVPcmpeqb.emit(f, d, r0, r1)
	case 36:
		emitBinNot(opVPcmpeqb, r0, r1)
	case 37:
		opVPcmpgtb.emit(f, d, r1, r0)
	case 38:
		emitUnsignedCmp(opVPmaxub, opVPcmpeqb, true)
	case 39:
		opVPcmpgtb.emit(f, d, r0, r1)
	case 40:
		emitUnsignedCmp(opVPminub, opVPcmpeqb, true)
	case 41:
		emitBinNot(opVPcmpgtb, r0, r1)
	case 42:
		emitUnsignedCmp(opVPminub, opVPcmpeqb, false)
	case 43:
		emitBinNot(opVPcmpgtb, r1, r0)
	case 44:
		emitUnsignedCmp(opVPmaxub, opVPcmpeqb, false)
	case 45:
		opVPcmpeqw.emit(f, d, r0, r1)
	case 46:
		emitBinNot(opVPcmpeqw, r0, r1)
	case 47:
		opVPcmpgtw.emit(f, d, r1, r0)
	case 48:
		emitUnsignedCmp(opVPmaxuw, opVPcmpeqw, true)
	case 49:
		opVPcmpgtw.emit(f, d, r0, r1)
	case 50:
		emitUnsignedCmp(opVPminuw, opVPcmpeqw, true)
	case 51:
		emitBinNot(opVPcmpgtw, r0, r1)
	case 52:
		emitUnsignedCmp(opVPminuw, opVPcmpeqw, false)
	case 53:
		emitBinNot(opVPcmpgtw, r1, r0)
	case 54:
		emitUnsignedCmp(opVPmaxuw, opVPcmpeqw, false)
	case 55:
		opVPcmpeqd.emit(f, d, r0, r1)
	case 56:
		emitBinNot(opVPcmpeqd, r0, r1)
	case 57:
		opVPcmpgtd.emit(f, d, r1, r0)
	case 58:
		emitUnsignedCmp(opVPmaxud, opVPcmpeqd, true)
	case 59:
		opVPcmpgtd.emit(f, d, r0, r1)
	case 60:
		emitUnsignedCmp(opVPminud, opVPcmpeqd, true)
	case 61:
		emitBinNot(opVPcmpgtd, r0, r1)
	case 62:
		emitUnsignedCmp(opVPminud, opVPcmpeqd, false)
	case 63:
		emitBinNot(opVPcmpgtd, r1, r0)
	case 64:
		emitUnsignedCmp(opVPmaxud, opVPcmpeqd, false)
	case 65:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpEqOQ)
	case 66:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpNeqUQ)
	case 67:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpLtOQ)
	case 68:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpGtOQ)
	case 69:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpLeOQ)
	case 70:
		f.emitVFCmpPacked(d, r0, r1, false, vfcmpGeOQ)
	case 71:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpEqOQ)
	case 72:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpNeqUQ)
	case 73:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpLtOQ)
	case 74:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpGtOQ)
	case 75:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpLeOQ)
	case 76:
		f.emitVFCmpPacked(d, r0, r1, true, vfcmpGeOQ)
	case 214:
		opVPcmpeqq.emit(f, d, r0, r1)
	case 215:
		emitBinNot(opVPcmpeqq, r0, r1)
	case 216:
		opVPcmpgtq.emit(f, d, r1, r0)
	case 217:
		opVPcmpgtq.emit(f, d, r0, r1)
	case 218:
		emitBinNot(opVPcmpgtq, r0, r1)
	case 219:
		emitBinNot(opVPcmpgtq, r1, r0)

	// Bitwise
	case 78:
		opVPand.emit(f, d, r0, r1)
	case 79: // andnot: a & ~b = vpandn(b, a)
		opVPandn.emit(f, d, r1, r0)
	case 80:
		opVPor.emit(f, d, r0, r1)
	case 81:
		opVPxor.emit(f, d, r0, r1)

	// Narrow
	case 101:
		opVPpacksswb.emit(f, d, r0, r1)
	case 102:
		opVPpackuswb.emit(f, d, r0, r1)
	case 133:
		opVPpackssdw.emit(f, d, r0, r1)
	case 134:
		opVPpackusdw.emit(f, d, r0, r1)

	// i8x16 arithmetic
	case 110:
		opVPaddb.emit(f, d, r0, r1)
	case 111:
		opVPaddsb.emit(f, d, r0, r1)
	case 112:
		opVPaddusb.emit(f, d, r0, r1)
	case 113:
		opVPsubb.emit(f, d, r0, r1)
	case 114:
		opVPsubsb.emit(f, d, r0, r1)
	case 115:
		opVPsubusb.emit(f, d, r0, r1)
	case 118:
		opVPminsb.emit(f, d, r0, r1)
	case 119:
		opVPminub.emit(f, d, r0, r1)
	case 120:
		opVPmaxsb.emit(f, d, r0, r1)
	case 121:
		opVPmaxub.emit(f, d, r0, r1)
	case 123:
		opVPavgb.emit(f, d, r0, r1)

	// i16x8 arithmetic & extmul
	case 130: // i16x8.q15mulr_sat_s
		e.withSimdTemps(maskOf(d, r0, r1), 3, func(t [3]Reg) {
			minC, m1, m2 := t[0], t[1], t[2]
			e.emitV128ConstBits(minC, 0x8000800080008000, 0x8000800080008000)
			opVPcmpeqw.emit(f, m1, r0, minC)
			opVPcmpeqw.emit(f, m2, r1, minC)
			opVPand.emit(f, m1, m1, m2)
			opVPmulhrsw.emit(f, d, r0, r1)
			e.emitV128ConstBits(m2, 0x7fff7fff7fff7fff, 0x7fff7fff7fff7fff)
			opVPand.emit(f, m2, m2, m1)
			opVPandn.emit(f, d, m1, d)
			opVPor.emit(f, d, d, m2)
		})
	case 273: // i16x8.relaxed_q15mulr_s
		opVPmulhrsw.emit(f, d, r0, r1)
	case 274: // i16x8.relaxed_dot_i8x16_i7x16_s
		opVPmaddubsw.emit(f, d, r1, r0)
	case 142:
		opVPaddw.emit(f, d, r0, r1)
	case 143:
		opVPaddsw.emit(f, d, r0, r1)
	case 144:
		opVPaddusw.emit(f, d, r0, r1)
	case 145:
		opVPsubw.emit(f, d, r0, r1)
	case 146:
		opVPsubsw.emit(f, d, r0, r1)
	case 147:
		opVPsubusw.emit(f, d, r0, r1)
	case 149:
		opVPmullw.emit(f, d, r0, r1)
	case 150:
		opVPminsw.emit(f, d, r0, r1)
	case 151:
		opVPminuw.emit(f, d, r0, r1)
	case 152:
		opVPmaxsw.emit(f, d, r0, r1)
	case 153:
		opVPmaxuw.emit(f, d, r0, r1)
	case 155:
		opVPavgw.emit(f, d, r0, r1)
	case 156, 157, 158, 159: // i16x8.extmul_{low,high}_i8x16_{s,u}
		signed := sub == 156 || sub == 157
		high := sub == 157 || sub == 159
		if !high && f.cpuHas(shared.AMD64SSE41) {
			e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
				ta, tb := t[0], t[1]
				if signed {
					opVPmovsxbw.emit(f, ta, r0)
					opVPmovsxbw.emit(f, tb, r1)
				} else {
					opVPmovzxbw.emit(f, ta, r0)
					opVPmovzxbw.emit(f, tb, r1)
				}
				opVPmullw.emit(f, d, ta, tb)
			})
			break
		}
		e.withSimdTemps(maskOf(d, r0, r1), 3, func(t [3]Reg) {
			ta, tb, z := t[0], t[1], t[2]
			if signed {
				if high {
					opVPunpckhbw.emit(f, ta, r0, r0)
					opVPunpckhbw.emit(f, tb, r1, r1)
				} else {
					opVPunpcklbw.emit(f, ta, r0, r0)
					opVPunpcklbw.emit(f, tb, r1, r1)
				}
				opVPsrawImm.emit(f, ta, ta, 8)
				opVPsrawImm.emit(f, tb, tb, 8)
			} else {
				opVPxor.emit(f, z, z, z)
				if high {
					opVPunpckhbw.emit(f, ta, r0, z)
					opVPunpckhbw.emit(f, tb, r1, z)
				} else {
					opVPunpcklbw.emit(f, ta, r0, z)
					opVPunpcklbw.emit(f, tb, r1, z)
				}
			}
			opVPmullw.emit(f, d, ta, tb)
		})

	// i32x4 arithmetic & extmul
	case 174:
		opVPaddd.emit(f, d, r0, r1)
	case 177:
		opVPsubd.emit(f, d, r0, r1)
	case 181:
		opVPmulld.emit(f, d, r0, r1)
	case 182:
		opVPminsd.emit(f, d, r0, r1)
	case 183:
		opVPminud.emit(f, d, r0, r1)
	case 184:
		opVPmaxsd.emit(f, d, r0, r1)
	case 185:
		opVPmaxud.emit(f, d, r0, r1)
	case 186:
		opVPmaddwd.emit(f, d, r0, r1)
	case 188, 189, 190, 191: // i32x4.extmul_{low,high}_i16x8_{s,u}
		signed := sub == 188 || sub == 189
		high := sub == 189 || sub == 191
		if !high && f.cpuHas(shared.AMD64SSE41) {
			e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
				ta, tb := t[0], t[1]
				if signed {
					opVPmovsxwd.emit(f, ta, r0)
					opVPmovsxwd.emit(f, tb, r1)
				} else {
					opVPmovzxwd.emit(f, ta, r0)
					opVPmovzxwd.emit(f, tb, r1)
				}
				opVPmulld.emit(f, d, ta, tb)
			})
			break
		}
		e.withSimdTemps(maskOf(d, r0, r1), 3, func(t [3]Reg) {
			ta, tb, z := t[0], t[1], t[2]
			if signed {
				if high {
					opVPunpckhwd.emit(f, ta, r0, r0)
					opVPunpckhwd.emit(f, tb, r1, r1)
				} else {
					opVPunpcklwd.emit(f, ta, r0, r0)
					opVPunpcklwd.emit(f, tb, r1, r1)
				}
				opVPsradImm.emit(f, ta, ta, 16)
				opVPsradImm.emit(f, tb, tb, 16)
			} else {
				opVPxor.emit(f, z, z, z)
				if high {
					opVPunpckhwd.emit(f, ta, r0, z)
					opVPunpckhwd.emit(f, tb, r1, z)
				} else {
					opVPunpcklwd.emit(f, ta, r0, z)
					opVPunpcklwd.emit(f, tb, r1, z)
				}
			}
			opVPmulld.emit(f, d, ta, tb)
		})

	// i64x2 arithmetic & extmul
	case 206:
		opVPaddq.emit(f, d, r0, r1)
	case 209:
		opVPsubq.emit(f, d, r0, r1)
	case 213: // i64x2.mul
		e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
			cross, tmp := t[0], t[1]
			opVPsrlqImm.emit(f, cross, r1, 32)
			opVPmuludq.emit(f, cross, cross, r0)
			opVPsrlqImm.emit(f, tmp, r0, 32)
			opVPmuludq.emit(f, tmp, tmp, r1)
			opVPaddq.emit(f, cross, cross, tmp)
			opVPsllqImm.emit(f, cross, cross, 32)
			opVPmuludq.emit(f, d, r0, r1)
			opVPaddq.emit(f, d, d, cross)
		})
	case 220, 221, 222, 223: // i64x2.extmul_{low,high}_i32x4_{s,u}
		signed := sub == 220 || sub == 221
		shuf := byte(0x10)
		if sub == 221 || sub == 223 {
			shuf = 0x32
		}
		e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
			e.emitPshufd(t[0], r0, shuf)
			e.emitPshufd(t[1], r1, shuf)
			if signed {
				opVPmuldq.emit(f, d, t[0], t[1])
			} else {
				opVPmuludq.emit(f, d, t[0], t[1])
			}
		})

	// f32x4 / f64x2 arithmetic & min/max/pmin/pmax
	case 228:
		simdFloatBinary(0x58, false, false).emit(f, d, r0, r1)
	case 229:
		simdFloatBinary(0x5c, false, false).emit(f, d, r0, r1)
	case 230:
		simdFloatBinary(0x59, false, false).emit(f, d, r0, r1)
	case 231:
		simdFloatBinary(0x5e, false, false).emit(f, d, r0, r1)
	case 232, 233, 244, 245: // f32x4/f64x2 min/max (IEEE + Wasm NaN/-0 semantics)
		f64 := sub == 244 || sub == 245
		isMax := sub == 233 || sub == 245
		pp := byte(0)
		if f64 {
			pp = 1
		}
		packed := simdFloatBinary(0x5d, f64, false)
		if isMax {
			packed = simdFloatBinary(0x5f, f64, false)
		}
		e.withSimdTemps(maskOf(d, r0, r1), 2, func(t [3]Reg) {
			tSwap, c := t[0], t[1]
			packed.emit(f, tSwap, r1, r0)
			packed.emit(f, d, r0, r1)
			f.emitVFCmpPacked(c, d, tSwap, f64, 0x03)
			if isMax {
				f.emitVSseRRR(pp, 0x54, d, d, tSwap)
			} else {
				f.emitVSseRRR(pp, 0x56, d, d, tSwap)
			}
			f.emitVSseRRR(pp, 0x56, d, d, c)
			if f64 {
				opVPsrlqImm.emit(f, c, c, 13)
			} else {
				opVPsrldImm.emit(f, c, c, 10)
			}
			f.emitVSseRRR(pp, 0x55, d, c, d)
		})
	case 234:
		simdFloatBinary(0x5d, false, true).emit(f, d, r0, r1)
	case 235:
		simdFloatBinary(0x5f, false, true).emit(f, d, r0, r1)
	case 240:
		simdFloatBinary(0x58, true, false).emit(f, d, r0, r1)
	case 241:
		simdFloatBinary(0x5c, true, false).emit(f, d, r0, r1)
	case 242:
		simdFloatBinary(0x59, true, false).emit(f, d, r0, r1)
	case 243:
		simdFloatBinary(0x5e, true, false).emit(f, d, r0, r1)
	case 246:
		simdFloatBinary(0x5d, true, true).emit(f, d, r0, r1)
	case 247:
		simdFloatBinary(0x5f, true, true).emit(f, d, r0, r1)
	case 269:
		simdFloatBinary(0x5d, false, false).emit(f, d, r0, r1)
	case 270:
		simdFloatBinary(0x5f, false, false).emit(f, d, r0, r1)
	case 271:
		simdFloatBinary(0x5d, true, false).emit(f, d, r0, r1)
	case 272:
		simdFloatBinary(0x5f, true, false).emit(f, d, r0, r1)
	}
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128Shift(nd *irNode) {
	a := e.f.a
	f := e.f
	sub := nd.Imm32
	rV := e.loadFP(nd.Arg0, 0)
	d := e.destFP(nd, 0)
	if d == 0 {
		e.xmm0Val = railIRNoVal
	}
	e.invalidateSIMDScratch()

	// Constant shift fast path
	if cntNd := &e.ir.Nodes[nd.Arg1]; cntNd.Op == irConstI32 {
		c := uint32(cntNd.Imm64)
		switch sub {
		case 107, 108, 109: // i8x16
			n := byte(c & 7)
			if n == 0 {
				if d != rV {
					f.mov128(d, rV)
				}
				e.commitFP(nd, d)
				return
			}
			e.withSimdTemps(maskOf(d, rV), 1, func(t [3]Reg) {
				if sub == 107 {
					opVPsllwImm.emit(f, d, rV, n)
					e.emitV128ConstBits(t[0], bcastByte((0xff<<n)&0xff), bcastByte((0xff<<n)&0xff))
					opVPand.emit(f, d, d, t[0])
				} else if sub == 109 {
					opVPsrlwImm.emit(f, d, rV, n)
					e.emitV128ConstBits(t[0], bcastByte(0xff>>n), bcastByte(0xff>>n))
					opVPand.emit(f, d, d, t[0])
				} else {
					opVPsrlwImm.emit(f, d, rV, n)
					e.emitV128ConstBits(t[0], bcastByte(0xff>>n), bcastByte(0xff>>n))
					opVPand.emit(f, d, d, t[0])
					e.emitV128ConstBits(t[0], bcastByte(0x80>>n), bcastByte(0x80>>n))
					opVPxor.emit(f, d, d, t[0])
					opVPsubb.emit(f, d, d, t[0])
				}
			})
			e.commitFP(nd, d)
			return
		case 139:
			opVPsllwImm.emit(f, d, rV, byte(c&15))
			e.commitFP(nd, d)
			return
		case 140:
			opVPsrawImm.emit(f, d, rV, byte(c&15))
			e.commitFP(nd, d)
			return
		case 141:
			opVPsrlwImm.emit(f, d, rV, byte(c&15))
			e.commitFP(nd, d)
			return
		case 171:
			opVPslldImm.emit(f, d, rV, byte(c&31))
			e.commitFP(nd, d)
			return
		case 172:
			opVPsradImm.emit(f, d, rV, byte(c&31))
			e.commitFP(nd, d)
			return
		case 173:
			opVPsrldImm.emit(f, d, rV, byte(c&31))
			e.commitFP(nd, d)
			return
		case 203:
			opVPsllqImm.emit(f, d, rV, byte(c&63))
			e.commitFP(nd, d)
			return
		case 205:
			opVPsrlqImm.emit(f, d, rV, byte(c&63))
			e.commitFP(nd, d)
			return
		case 204: // i64x2.shr_s const
			n := byte(c & 63)
			if n == 0 {
				if d != rV {
					f.mov128(d, rV)
				}
				e.commitFP(nd, d)
				return
			}
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.zfVal, e.zfSignValid = railIRNoVal, false
			e.cmpFlagVal = railIRNoVal
			e.emitMovXmmToGpr(RAX, rV, true)
			f.emitPextrLane(RDX, rV, 1, 8)
			a.ShiftImm(7, RAX, n, true)
			a.ShiftImm(7, RDX, n, true)
			e.emitMovGprToXmm(d, RAX, true)
			f.emitPinsrLane(d, RDX, 1, 8)
			e.commitFP(nd, d)
			return
		}
	}

	// Variable shift count
	rCnt := e.loadGP(nd.Arg1, RAX)
	e.raxVal = railIRNoVal
	e.zfVal, e.zfSignValid = railIRNoVal, false
	e.cmpFlagVal = railIRNoVal
	if rCnt != RAX {
		a.MovRegReg32(RAX, rCnt)
	}

	switch sub {
	case 107, 108, 109: // i8x16 variable shift
		a.AluRI(4, RAX, 7, false)
		signed := sub == 108
		var vop simdBinaryOp
		switch sub {
		case 107:
			vop = opVPsllw
		case 108:
			vop = opVPsraw
		default:
			vop = opVPsrlw
		}
		e.withSimdTemps(maskOf(d, rV), 3, func(t [3]Reg) {
			cntX, hi, z := t[0], t[1], t[2]
			e.emitMovGprToXmm(cntX, RAX, false)
			if signed {
				opVPunpckhbw.emit(f, hi, rV, rV)
				opVPunpcklbw.emit(f, d, rV, rV)
				opVPsrawImm.emit(f, hi, hi, 8)
				opVPsrawImm.emit(f, d, d, 8)
			} else {
				opVPxor.emit(f, z, z, z)
				opVPunpckhbw.emit(f, hi, rV, z)
				opVPunpcklbw.emit(f, d, rV, z)
			}
			vop.emit(f, d, d, cntX)
			vop.emit(f, hi, hi, cntX)
			if signed {
				opVPpacksswb.emit(f, d, d, hi)
			} else {
				opVPcmpeqw.emit(f, z, z, z)
				opVPsrlwImm.emit(f, z, z, 8)
				opVPand.emit(f, d, d, z)
				opVPand.emit(f, hi, hi, z)
				opVPpackuswb.emit(f, d, d, hi)
			}
		})
	case 204: // i64x2.shr_s variable shift (uses CL)
		a.AluRI(4, RAX, 63, false)
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		a.StoreRsp64(e.simdTmpOff, RCX)
		a.MovRegReg32(RCX, RAX)
		e.emitMovXmmToGpr(RAX, rV, true)
		f.emitPextrLane(RDX, rV, 1, 8)
		a.ShiftCL(7, RAX, true)
		a.ShiftCL(7, RDX, true)
		a.LoadRsp64(RCX, e.simdTmpOff)
		e.emitMovGprToXmm(d, RAX, true)
		f.emitPinsrLane(d, RDX, 1, 8)
	default:
		var mask int32
		var vop simdBinaryOp
		switch sub {
		case 139:
			mask, vop = 15, opVPsllw
		case 140:
			mask, vop = 15, opVPsraw
		case 141:
			mask, vop = 15, opVPsrlw
		case 171:
			mask, vop = 31, opVPslld
		case 172:
			mask, vop = 31, opVPsrad
		case 173:
			mask, vop = 31, opVPsrld
		case 203:
			mask, vop = 63, opVPsllq
		case 205:
			mask, vop = 63, opVPsrlq
		}
		a.AluRI(4, RAX, mask, false)
		e.withSimdTemps(maskOf(d, rV), 1, func(t [3]Reg) {
			e.emitMovGprToXmm(t[0], RAX, false)
			vop.emit(f, d, rV, t[0])
		})
	}
	e.commitFP(nd, d)
}

func (e *zColdEmitter) emitV128Ternary(nd *irNode) {
	f := e.f
	switch nd.Imm32 {
	case 261, 262, 263, 264: // f32x4/f64x2 relaxed_madd / relaxed_nmadd
		f64 := nd.Imm32 >= 263
		neg := nd.Imm32 == 262 || nd.Imm32 == 264
		rA := e.loadFP(nd.Arg0, 0)
		rB := e.loadFP(nd.Arg1, 1)
		d := e.destFP(nd, 0)
		if d == 0 {
			e.xmm0Val = railIRNoVal
		}
		e.invalidateSIMDScratch()
		cNd := &e.ir.Nodes[nd.Arg2]
		if f.cpuHas(shared.AMD64AVX | shared.AMD64FMA) {
			// VFMAdd231Packed(d, rA, rB) computes d = +/- (rA * rB) + d.
			// Preserve rA/rB in scratch if d aliases either source before loading c into d.
			needTmp := 0
			if d == rA {
				needTmp++
			}
			if d == rB && rB != rA {
				needTmp++
			}
			loadC := func(dst Reg) {
				if cNd.PhysReg != t2.RegNone {
					rC := Reg(cNd.PhysReg)
					if dst != rC {
						f.a.VMovaps(dst, rC)
					}
				} else if cNd.Op == irConstV128 {
					c := e.ir.V128Consts[cNd.Imm32]
					e.emitV128ConstBits(dst, c[0], c[1])
				} else {
					e.emitV128LoadDisp(dst, RSP, e.spillOff(cNd.HomeSlot))
				}
			}
			if needTmp == 0 {
				loadC(d)
				if neg {
					f.a.VFNMAdd231Packed(d, rA, rB, f64)
				} else {
					f.a.VFMAdd231Packed(d, rA, rB, f64)
				}
			} else {
				avoid := maskOf(d, rA, rB)
				if cNd.PhysReg != t2.RegNone {
					avoid |= maskOf(Reg(cNd.PhysReg))
				}
				e.withSimdTemps(avoid, needTmp, func(t [3]Reg) {
					aReg, bReg := rA, rB
					ti := 0
					if d == aReg {
						f.a.VMovaps(t[ti], aReg)
						if bReg == aReg {
							bReg = t[ti]
						}
						aReg = t[ti]
						ti++
					}
					if d == bReg {
						f.a.VMovaps(t[ti], bReg)
						bReg = t[ti]
					}
					loadC(d)
					if neg {
						f.a.VFNMAdd231Packed(d, aReg, bReg, f64)
					} else {
						f.a.VFMAdd231Packed(d, aReg, bReg, f64)
					}
				})
			}
			e.commitFP(nd, d)
			return
		}
		// Non-FMA fallback: prod = a * b; result = c +/- prod.
		avoid := maskOf(d, rA, rB)
		if cNd.PhysReg != t2.RegNone {
			avoid |= maskOf(Reg(cNd.PhysReg))
		}
		e.withSimdTemps(avoid, 2, func(t [3]Reg) {
			prod, rC := t[0], t[1]
			f.emitVFPackedMul(prod, rA, rB, f64)
			if cNd.PhysReg != t2.RegNone {
				rC = Reg(cNd.PhysReg)
			} else if cNd.Op == irConstV128 {
				c := e.ir.V128Consts[cNd.Imm32]
				e.emitV128ConstBits(rC, c[0], c[1])
			} else {
				e.emitV128LoadDisp(rC, RSP, e.spillOff(cNd.HomeSlot))
			}
			if neg {
				f.emitVFPackedSub(d, rC, prod, f64)
			} else {
				f.emitVFPackedAdd(d, prod, rC, f64)
			}
		})
		e.commitFP(nd, d)
		return
	case 275: // i32x4.relaxed_dot_i8x16_i7x16_add_s
		rA := e.loadFP(nd.Arg0, 0)
		rB := e.loadFP(nd.Arg1, 1)
		d := e.destFP(nd, 0)
		if d == 0 {
			e.xmm0Val = railIRNoVal
		}
		e.invalidateSIMDScratch()
		bNd := &e.ir.Nodes[nd.Arg1]
		cNd := &e.ir.Nodes[nd.Arg2]
		bKnownI7 := false
		if bNd.Op == irConstV128 {
			c := e.ir.V128Consts[bNd.Imm32]
			bKnownI7 = ((c[0] | c[1]) & 0x8080808080808080) == 0
		}
		avoid := maskOf(d, rA, rB)
		if cNd.PhysReg != t2.RegNone {
			avoid |= maskOf(Reg(cNd.PhysReg))
		}
		loadRC := func(scratch Reg) Reg {
			if cNd.PhysReg != t2.RegNone {
				return Reg(cNd.PhysReg)
			}
			if cNd.Op == irConstV128 {
				c := e.ir.V128Consts[cNd.Imm32]
				e.emitV128ConstBits(scratch, c[0], c[1])
				return scratch
			}
			e.emitV128LoadDisp(scratch, RSP, e.spillOff(cNd.HomeSlot))
			return scratch
		}
		if bKnownI7 {
			e.withSimdTemps(avoid, 2, func(t [3]Reg) {
				tmp, ones := t[0], t[1]
				opVPmaddubsw.emit(f, tmp, rB, rA)
				e.emitV128ConstBits(ones, 0x0001000100010001, 0x0001000100010001)
				opVPmaddwd.emit(f, tmp, tmp, ones)
				rC := loadRC(ones)
				opVPaddd.emit(f, d, tmp, rC)
			})
		} else {
			// Exact signed i8 * signed i8 -> i32 dot-add (matches ARM64 & T1 even when b has bit 7 set).
			e.withSimdTemps(avoid, 3, func(t [3]Reg) {
				lo, hi, tb := t[0], t[1], t[2]
				opVPunpcklbw.emit(f, lo, rA, rA)
				opVPsrawImm.emit(f, lo, lo, 8)
				opVPunpcklbw.emit(f, tb, rB, rB)
				opVPsrawImm.emit(f, tb, tb, 8)
				opVPmaddwd.emit(f, lo, lo, tb)
				opVPunpckhbw.emit(f, hi, rA, rA)
				opVPsrawImm.emit(f, hi, hi, 8)
				opVPunpckhbw.emit(f, tb, rB, rB)
				opVPsrawImm.emit(f, tb, tb, 8)
				opVPmaddwd.emit(f, hi, hi, tb)
				opVPhaddd.emit(f, lo, lo, hi)
				rC := loadRC(hi)
				opVPaddd.emit(f, d, lo, rC)
			})
		}
		e.commitFP(nd, d)
		return
	case 82: // v128.bitselect: (a & mask) | (b & ~mask)
	default:
		return
	}
	rA := e.loadFP(nd.Arg0, 0)
	rB := e.loadFP(nd.Arg1, 1)
	d := e.destFP(nd, 0)
	if d == 0 {
		e.xmm0Val = railIRNoVal
	}
	e.invalidateSIMDScratch()
	mNd := &e.ir.Nodes[nd.Arg2]
	if mNd.PhysReg != t2.RegNone {
		rM := Reg(mNd.PhysReg)
		e.withSimdTemps(maskOf(d, rA, rB, rM), 1, func(t [3]Reg) {
			opVPand.emit(f, t[0], rA, rM)
			opVPandn.emit(f, d, rM, rB)
			opVPor.emit(f, d, t[0], d)
		})
	} else {
		e.withSimdTemps(maskOf(d, rA, rB), 2, func(t [3]Reg) {
			rM, tmp := t[0], t[1]
			if mNd.Op == irConstV128 {
				c := e.ir.V128Consts[mNd.Imm32]
				e.emitV128ConstBits(rM, c[0], c[1])
			} else {
				e.emitV128LoadDisp(rM, RSP, e.spillOff(mNd.HomeSlot))
			}
			opVPand.emit(f, tmp, rA, rM)
			opVPandn.emit(f, d, rM, rB)
			opVPor.emit(f, d, tmp, d)
		})
	}
	e.commitFP(nd, d)
}
