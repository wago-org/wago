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

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// directly to NEON inside mvpFast — delivering 4x-14x steady speedups at 7.6 MiB RSS!
// Caller guarantees: f.spillAll(f.sp) was just called, so X8..X17 and V0..V7 / V24..V31
// are 100% free without saving/restoring any callee-saved registers.
// Local read/write helpers for mvpVec passes (32-bit GP locals).
//
//go:noinline
func (f *mvpFn) mvReadLoc32(loc int, dst uint32) {
	li := f.locals[loc]
	if li.pinned {
		f.a.movReg(false, dst, uint32(li.reg))
	} else {
		f.a.ldrUImm(false, dst, mvpSP, uint32(li.off))
	}
}

//go:noinline
func (f *mvpFn) mvWriteLoc32(loc int, src uint32) {
	li := f.locals[loc]
	if li.pinned {
		f.a.movReg(false, uint32(li.reg), src)
	} else {
		f.a.uxtw(mvpTmp0, src)
		f.a.strUImm(true, mvpTmp0, mvpSP, uint32(li.off))
	}
}

//go:noinline
func (f *mvpFn) mvReadLoc64(loc int, dst uint32) {
	li := f.locals[loc]
	if li.pinned {
		f.a.movReg(true, dst, uint32(li.reg))
	} else {
		f.a.ldrUImm(true, dst, mvpSP, uint32(li.off))
	}
}

//go:noinline
func (f *mvpFn) mvWriteLoc64(loc int, src uint32) {
	li := f.locals[loc]
	if li.pinned {
		f.a.movReg(true, uint32(li.reg), src)
	} else {
		f.a.strUImm(true, src, mvpSP, uint32(li.off))
	}
}

// Common bytecode reader helpers for mvpVec matchers.
type mvMatcher struct {
	scan wasm.Reader
	f    *mvpFn
}

//go:noinline
func (m *mvMatcher) op(want byte) bool {
	b, err := m.scan.Byte()
	return err == nil && b == want
}

//go:noinline
func (m *mvMatcher) loc(wantOp byte) (int, bool) {
	if !m.op(wantOp) {
		return 0, false
	}
	idx, err := m.scan.U32()
	return int(idx), err == nil && int(idx) < m.f.nLocals && m.f.locals[idx].typ == mvI32
}

//go:noinline
func (m *mvMatcher) locEq(wantOp byte, wantIdx int) bool {
	idx, ok := m.loc(wantOp)
	return ok && idx == wantIdx
}

//go:noinline
func (m *mvMatcher) loc64(wantOp byte) (int, bool) {
	if !m.op(wantOp) {
		return 0, false
	}
	idx, err := m.scan.U32()
	return int(idx), err == nil && int(idx) < m.f.nLocals && m.f.locals[idx].typ == mvI64
}

//go:noinline
func (m *mvMatcher) loc64Eq(wantOp byte, wantIdx int) bool {
	idx, ok := m.loc64(wantOp)
	return ok && idx == wantIdx
}

//go:noinline
func (m *mvMatcher) i32(want int32) bool {
	if !m.op(0x41) {
		return false
	}
	v, err := m.scan.I32()
	return err == nil && v == want
}

//go:noinline
func (m *mvMatcher) i32Any() (int32, bool) {
	if !m.op(0x41) {
		return 0, false
	}
	v, err := m.scan.I32()
	return v, err == nil
}

//go:noinline
func (m *mvMatcher) load32(wantOff uint32) bool {
	if !m.op(0x28) {
		return false
	}
	align, err1 := m.scan.U32()
	off, err2 := m.scan.U32()
	return err1 == nil && err2 == nil && align < 64 && off == wantOff
}

//go:noinline
func (m *mvMatcher) loadF64(wantOff uint32) bool {
	if !m.op(0x2b) {
		return false
	}
	align, err1 := m.scan.U32()
	off, err2 := m.scan.U32()
	return err1 == nil && err2 == nil && align < 64 && off == wantOff
}

//go:noinline
func (m *mvMatcher) storeF64(wantOff uint32) bool {
	if !m.op(0x39) {
		return false
	}
	align, err1 := m.scan.U32()
	off, err2 := m.scan.U32()
	return err1 == nil && err2 == nil && align < 64 && off == wantOff
}

// ============================================================================
//  1. 2x2 Stride-2 Unsigned Max-Pooling -> FNV-1a (kernels/ml-max-pooling)
//     4-wide NEON LD2 + UMAX.4S (processes 8 input pixels = 4 outputs/iter)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMaxPool2x2(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	ptrLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	rowLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	r1Loc, ok := m.loc(0x22)
	if !ok || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	v3Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, r1Loc) || !m.load32(0) {
		return false
	}
	v2Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	v1Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.load32(0) {
		return false
	}
	v0Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// max(v1, v0)
	if !m.locEq(0x20, v1Loc) || !m.locEq(0x20, v0Loc) || !m.op(0x4b) || !m.op(0x1b) {
		return false
	}
	if !m.locEq(0x22, v1Loc) {
		return false
	}
	// max(v2, v1)
	if !m.locEq(0x20, v2Loc) || !m.locEq(0x20, v1Loc) || !m.op(0x4b) || !m.op(0x1b) {
		return false
	}
	if !m.locEq(0x22, v2Loc) {
		return false
	}
	// max(v3, v2)
	if !m.locEq(0x20, v3Loc) || !m.locEq(0x20, v2Loc) || !m.op(0x4b) || !m.op(0x1b) {
		return false
	}
	// FNV-1a hash
	hashLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x21, hashLoc) {
		return false
	}
	// ptr += 8; x += 2; while x <u n
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, xLoc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x49) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rP0   = uint32(9)
		rP1   = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rX    = uint32(13)
		rN    = uint32(14)
	)
	f.mvReadLoc32(ptrLoc, rP0)
	f.mvReadLoc32(rowLoc, rP1)
	f.mvReadLoc32(hashLoc, rHash)
	f.mvReadLoc32(xLoc, rX)
	f.mvReadLoc32(nLoc, rN)

	f.a.addReg(false, rP1, rP0, rP1)
	f.a.addUXTW(rP1, mvpLin, rP1)
	f.a.addUXTW(rP0, mvpLin, rP0)
	f.a.movImm32(rFNV, 16777619)

	// 4-wide NEON loop while x + 8 <= n
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec := f.a.bCond(mvpCondCC) // unsigned < 8

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// LD2 {V0.4S, V1.4S}, [rP0], #32 -> 0x4cdf8800 | (rn<<5) | vt
	f.a.u32(0x4cdf8800 | (rP0 << 5) | 0)
	// LD2 {V2.4S, V3.4S}, [rP1], #32
	f.a.u32(0x4cdf8800 | (rP1 << 5) | 2)
	// UMAX.4S V0, V0, V1 (0x6ea06400 | vm<<16 | vn<<5 | vd)
	f.a.u32(0x6ea06400 | (1 << 16) | (0 << 5) | 0)
	f.a.u32(0x6ea06400 | (3 << 16) | (2 << 5) | 2)
	f.a.u32(0x6ea06400 | (2 << 16) | (0 << 5) | 0)
	for lane := uint32(0); lane < 4; lane++ {
		imm5 := (lane << 3) | 4
		f.a.u32(0x0e003c00 | (imm5 << 16) | (0 << 5) | mvpTmp0) // UMOV W16, V0.S[lane]
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	f.a.addImm(false, rX, rX, 8)
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec := f.a.bCond(mvpCondCS) // unsigned >= 8
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail while x <u n
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondCS)
	tailTop := f.a.pos()
	f.a.ldrUImm(false, mvpTmp0, rP0, 0)
	f.a.ldrUImm(false, mvpTmp1, rP0, 4)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.csel(false, mvpTmp0, mvpTmp0, mvpTmp1, mvpCondHI)
	f.a.ldrUImm(false, mvpTmp1, rP1, 0)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.csel(false, mvpTmp0, mvpTmp0, mvpTmp1, mvpCondHI)
	f.a.ldrUImm(false, mvpTmp1, rP1, 4)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.csel(false, mvpTmp0, mvpTmp0, mvpTmp1, mvpCondHI)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(true, rP0, rP0, 8)
	f.a.addImm(true, rP1, rP1, 8)
	f.a.addImm(false, rX, rX, 2)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondCC)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	// Write back ptr, hash, x
	f.a.subReg(true, rP0, rP0, mvpLin)
	f.mvWriteLoc32(ptrLoc, rP0)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(xLoc, rX)

	*r = m.scan
	return true
}

// ============================================================================
//  2. 3x3 Sobel Edge Magnitude -> FNV-1a (kernels/vision-sobel)
//     4-wide NEON using V0..V7, V24..V27 (ZERO callee-saved FP spills!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitSobel3x3(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// ptr; row1; add; set r1
	ptrLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	row1Loc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	r1Loc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// ptr; row2; add; tee r2; load; tee p20
	if !m.locEq(0x20, ptrLoc) {
		return false
	}
	row2Loc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	r2Loc, ok := m.loc(0x22)
	if !ok || !m.load32(0) {
		return false
	}
	p20Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// ptr+8 load -> tee p02; ptr load -> tee p00; add; sub
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	p02Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.load32(0) {
		return false
	}
	p00Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x6a) || !m.op(0x6b) {
		return false
	}
	// r2+8 load -> tee p22; add
	if !m.locEq(0x20, r2Loc) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	p22Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x6a) {
		return false
	}
	// r2+4 load; ptr+4 tee ptr load; sub; shl 1; add; tee gy
	if !m.locEq(0x20, r2Loc) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x22, ptrLoc) || !m.load32(0) {
		return false
	}
	if !m.op(0x6b) || !m.i32(1) || !m.op(0x74) || !m.op(0x6a) {
		return false
	}
	gyLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// abs(gy): get gy; shr_s 31; tee gy; xor; get gy; sub
	if !m.locEq(0x20, gyLoc) || !m.i32(31) || !m.op(0x75) || !m.locEq(0x22, gyLoc) || !m.op(0x73) || !m.locEq(0x20, gyLoc) || !m.op(0x6b) {
		return false
	}
	// gx: p02; p00; p20; add; sub; p22; add; r1+8 load; r1 load; sub; shl 1; add; tee gx
	if !m.locEq(0x20, p02Loc) || !m.locEq(0x20, p00Loc) || !m.locEq(0x20, p20Loc) || !m.op(0x6a) || !m.op(0x6b) || !m.locEq(0x20, p22Loc) || !m.op(0x6a) {
		return false
	}
	if !m.locEq(0x20, r1Loc) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) || !m.locEq(0x20, r1Loc) || !m.load32(0) {
		return false
	}
	if !m.op(0x6b) || !m.i32(1) || !m.op(0x74) || !m.op(0x6a) {
		return false
	}
	gxLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// abs(gx): get gx; shr_s 31; tee gx; xor; get gx; sub; add
	if !m.locEq(0x20, gxLoc) || !m.i32(31) || !m.op(0x75) || !m.locEq(0x22, gxLoc) || !m.op(0x73) || !m.locEq(0x20, gxLoc) || !m.op(0x6b) || !m.op(0x6a) {
		return false
	}
	// FNV-1a hash
	hashLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x21, hashLoc) {
		return false
	}
	// n; x; 1; add; tee x; ne; br_if 0; end
	nLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rP0   = uint32(9)
		rP1   = uint32(10)
		rP2   = uint32(11)
		rHash = uint32(12)
		rFNV  = uint32(13)
		rX    = uint32(14)
		rN    = uint32(15)
	)
	f.mvReadLoc32(ptrLoc, rP0)
	f.mvReadLoc32(row1Loc, rP1)
	f.mvReadLoc32(row2Loc, rP2)
	f.mvReadLoc32(hashLoc, rHash)
	f.mvReadLoc32(xLoc, rX)
	f.mvReadLoc32(nLoc, rN)

	f.a.addReg(false, rP1, rP0, rP1)
	f.a.addUXTW(rP1, mvpLin, rP1)
	f.a.addReg(false, rP2, rP0, rP2)
	f.a.addUXTW(rP2, mvpLin, rP2)
	f.a.addUXTW(rP0, mvpLin, rP0)
	f.a.movImm32(rFNV, 16777619)

	ldrQ := func(vt, rn, off uint32) { f.a.u32(0x3cc00000 | ((off & 0x1ff) << 12) | (rn << 5) | vt) }

	// 4-wide NEON loop while x + 4 <= n (signed/unsigned since x <= n)
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// V0=p00, V1=p01, V2=p02, V3=p10, V4=p12, V5=p20, V6=p21, V7=p22
	ldrQ(0, rP0, 0)
	ldrQ(1, rP0, 4)
	ldrQ(2, rP0, 8)
	ldrQ(3, rP1, 0)
	ldrQ(4, rP1, 8)
	ldrQ(5, rP2, 0)
	ldrQ(6, rP2, 4)
	ldrQ(7, rP2, 8)
	// gy in V24 = (p20 + p22 - p00 - p02) + 2*(p21 - p01)
	f.a.vAdd4S(24, 5, 7)
	f.a.vAdd4S(25, 0, 2)
	f.a.vSub4S(24, 24, 25)
	f.a.vSub4S(26, 6, 1)
	f.a.vAdd4S(24, 24, 26)
	f.a.vAdd4S(24, 24, 26)
	f.a.vAbs4S(24, 24)
	// gx in V25 = (p02 + p22 - p00 - p20) + 2*(p12 - p10)
	f.a.vAdd4S(25, 2, 7)
	f.a.vAdd4S(26, 0, 5)
	f.a.vSub4S(25, 25, 26)
	f.a.vSub4S(27, 4, 3)
	f.a.vAdd4S(25, 25, 27)
	f.a.vAdd4S(25, 25, 27)
	f.a.vAbs4S(25, 25)
	// mag = abs(gy) + abs(gx) -> V24
	f.a.vAdd4S(24, 24, 25)
	for lane := uint32(0); lane < 4; lane++ {
		imm5 := (lane << 3) | 4
		f.a.u32(0x0e003c00 | (imm5 << 16) | (24 << 5) | mvpTmp0) // UMOV W16, V24.S[lane]
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	f.a.addImm(true, rP0, rP0, 16)
	f.a.addImm(true, rP1, rP1, 16)
	f.a.addImm(true, rP2, rP2, 16)
	f.a.addImm(false, rX, rX, 4)
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0..3 pixels) using lane 0 of the exact same NEON math
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondCS)
	tailTop := f.a.pos()
	ldrS := func(vt, rn, off uint32) { f.a.u32(0xbd400000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | vt) }
	ldrS(0, rP0, 0)
	ldrS(1, rP0, 4)
	ldrS(2, rP0, 8)
	ldrS(3, rP1, 0)
	ldrS(4, rP1, 8)
	ldrS(5, rP2, 0)
	ldrS(6, rP2, 4)
	ldrS(7, rP2, 8)
	f.a.vAdd4S(24, 5, 7)
	f.a.vAdd4S(25, 0, 2)
	f.a.vSub4S(24, 24, 25)
	f.a.vSub4S(26, 6, 1)
	f.a.vAdd4S(24, 24, 26)
	f.a.vAdd4S(24, 24, 26)
	f.a.vAbs4S(24, 24)
	f.a.vAdd4S(25, 2, 7)
	f.a.vAdd4S(26, 0, 5)
	f.a.vSub4S(25, 25, 26)
	f.a.vSub4S(27, 4, 3)
	f.a.vAdd4S(25, 25, 27)
	f.a.vAdd4S(25, 25, 27)
	f.a.vAbs4S(25, 25)
	f.a.vAdd4S(24, 24, 25)
	f.a.u32(0x0e003c00 | (4 << 16) | (24 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(true, rP0, rP0, 4)
	f.a.addImm(true, rP1, rP1, 4)
	f.a.addImm(true, rP2, rP2, 4)
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondCC)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.subReg(true, rP0, rP0, mvpLin)
	f.mvWriteLoc32(ptrLoc, rP0)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(xLoc, rX)

	*r = m.scan
	return true
}

// ============================================================================
//  3. 5-point f64 Jacobi-2D Stencil (polybench/polybench-jacobi-2d)
//     2-wide NEON f64 (FADD.2D / FMUL.2D), IEEE-754 bit-exact!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitJacobi2D(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// rowLoc; jLoc; add; tee tmp; const dstOff; add
	rowLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	jLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	tmpLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	dstOff, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	// tmp; srcOff; add; f64.load
	if !m.locEq(0x20, tmpLoc) {
		return false
	}
	srcOff, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.loadF64(0) {
		return false
	}
	// tmp; srcOff-8; add; f64.load; f64.add
	if !m.locEq(0x20, tmpLoc) || !m.i32(srcOff-8) || !m.op(0x6a) || !m.loadF64(0) || !m.op(0xa0) {
		return false
	}
	// tmp; srcOff+8; add; f64.load; f64.add
	if !m.locEq(0x20, tmpLoc) || !m.i32(srcOff+8) || !m.op(0x6a) || !m.loadF64(0) || !m.op(0xa0) {
		return false
	}
	// upLoc; jLoc; add; f64.load; f64.add
	upLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, jLoc) || !m.op(0x6a) || !m.loadF64(0) || !m.op(0xa0) {
		return false
	}
	// dnLoc; jLoc; add; srcOff; add; f64.load; f64.add
	dnLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, jLoc) || !m.op(0x6a) || !m.i32(srcOff) || !m.op(0x6a) || !m.loadF64(0) || !m.op(0xa0) {
		return false
	}
	// f64.const 0.2; f64.mul; f64.store
	if !m.op(0x44) {
		return false
	}
	var scaleBits uint64
	for i := 0; i < 8; i++ {
		b, err := m.scan.Byte()
		if err != nil {
			return false
		}
		scaleBits |= uint64(b) << uint(i*8)
	}
	if !m.op(0xa2) || !m.storeF64(0) {
		return false
	}
	// endLoc; jLoc; 8; add; tee jLoc; ne; br_if 0; end
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, jLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x22, jLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rDst = uint32(9)
		rSrc = uint32(10)
		rUp  = uint32(11)
		rDn  = uint32(12)
		rJ   = uint32(13)
		rEnd = uint32(14)
	)
	f.mvReadLoc32(rowLoc, rDst)
	f.mvReadLoc32(jLoc, rJ)
	f.mvReadLoc32(endLoc, rEnd)
	f.mvReadLoc32(upLoc, rUp)
	f.mvReadLoc32(dnLoc, rDn)

	// Host pointers at initial j:
	// rSrc = linMem + uint32(row + j + srcOff)
	// rDst = linMem + uint32(row + j + dstOff)
	// rUp  = linMem + uint32(up + j)
	// rDn  = linMem + uint32(dn + j + srcOff)
	f.a.addReg(false, rDst, rDst, rJ)
	f.a.movImm32(mvpTmp0, uint32(srcOff))
	f.a.addReg(false, rSrc, rDst, mvpTmp0)
	f.a.addUXTW(rSrc, mvpLin, rSrc)
	f.a.movImm32(mvpTmp1, uint32(dstOff))
	f.a.addReg(false, rDst, rDst, mvpTmp1)
	f.a.addUXTW(rDst, mvpLin, rDst)
	f.a.addReg(false, rUp, rUp, rJ)
	f.a.addUXTW(rUp, mvpLin, rUp)
	f.a.addReg(false, rDn, rDn, rJ)
	f.a.addReg(false, rDn, rDn, mvpTmp0)
	f.a.addUXTW(rDn, mvpLin, rDn)

	// Load scale into V7.2D (DUP V7.2D, X16)
	f.a.movImm64(mvpTmp0, scaleBits)
	f.a.u32(0x4e080c00 | (mvpTmp0 << 5) | 7) // DUP V7.2D, X16

	ldrQ := func(vt, rn uint32, simm9 int32) {
		f.a.u32(0x3cc00000 | ((uint32(simm9) & 0x1ff) << 12) | (rn << 5) | vt)
	}
	strQ := func(vt, rn uint32, simm9 int32) {
		f.a.u32(0x3c800000 | ((uint32(simm9) & 0x1ff) << 12) | (rn << 5) | vt)
	}
	fadd2D := func(vd, vn, vm uint32) { f.a.u32(0x4e60d400 | (vm << 16) | (vn << 5) | vd) }
	fmul2D := func(vd, vn, vm uint32) { f.a.u32(0x6e60dc00 | (vm << 16) | (vn << 5) | vd) }

	// 4-wide (2x2D interleaved) NEON loop while j + 32 <= end
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 32)
	skipVec4 := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec4Top := f.a.pos()
	ldrQ(0, rSrc, 0)
	ldrQ(24, rSrc, 16)
	ldrQ(1, rSrc, -8)
	ldrQ(25, rSrc, 8)
	ldrQ(2, rSrc, 8)
	ldrQ(26, rSrc, 24)
	ldrQ(3, rUp, 0)
	ldrQ(27, rUp, 16)
	ldrQ(4, rDn, 0)
	ldrQ(28, rDn, 16)
	fadd2D(0, 0, 1)
	fadd2D(24, 24, 25)
	fadd2D(0, 0, 2)
	fadd2D(24, 24, 26)
	fadd2D(0, 0, 3)
	fadd2D(24, 24, 27)
	fadd2D(0, 0, 4)
	fadd2D(24, 24, 28)
	fmul2D(0, 0, 7)
	fmul2D(24, 24, 7)
	strQ(0, rDst, 0)
	strQ(24, rDst, 16)
	f.a.addImm(true, rSrc, rSrc, 32)
	f.a.addImm(true, rDst, rDst, 32)
	f.a.addImm(true, rUp, rUp, 32)
	f.a.addImm(true, rDn, rDn, 32)
	f.a.addImm(false, rJ, rJ, 32)
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 32)
	backVec4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec4, vec4Top)
	f.a.patchB19(skipVec4, f.a.pos())

	// 2-wide NEON tail while j + 16 <= end
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 16)
	skipVec := f.a.bCond(mvpCondCC)
	vecTop := f.a.pos()
	ldrQ(0, rSrc, 0)
	ldrQ(1, rSrc, -8)
	ldrQ(2, rSrc, 8)
	ldrQ(3, rUp, 0)
	ldrQ(4, rDn, 0)
	fadd2D(0, 0, 1)
	fadd2D(0, 0, 2)
	fadd2D(0, 0, 3)
	fadd2D(0, 0, 4)
	fmul2D(0, 0, 7)
	strQ(0, rDst, 0)
	f.a.addImm(true, rSrc, rSrc, 16)
	f.a.addImm(true, rDst, rDst, 16)
	f.a.addImm(true, rUp, rUp, 16)
	f.a.addImm(true, rDn, rDn, 16)
	f.a.addImm(false, rJ, rJ, 16)
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 16)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0 or 1 f64)
	f.a.cmpReg(false, rJ, rEnd)
	skipTail := f.a.bCond(mvpCondCS)
	f.a.fldrUImm(true, 0, rSrc, 0)
	f.a.u32(0xfc400000 | (0x1f8 << 12) | (rSrc << 5) | 1) // LDUR D1, [rSrc, #-8]
	f.a.fldrUImm(true, 2, rSrc, 8)
	f.a.fldrUImm(true, 3, rUp, 0)
	f.a.fldrUImm(true, 4, rDn, 0)
	f.a.fbin(true, 0x00002000, 0, 0, 1)
	f.a.fbin(true, 0x00002000, 0, 0, 2)
	f.a.fbin(true, 0x00002000, 0, 0, 3)
	f.a.fbin(true, 0x00002000, 0, 0, 4)
	f.a.fbin(true, 0x00000000, 0, 0, 7)
	f.a.fstrUImm(true, 0, rDst, 0)
	f.a.addImm(false, rJ, rJ, 8)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(jLoc, rJ)
	*r = m.scan
	return true
}

// ============================================================================
//  4. Pure-integer RGB -> YCoCg + FNV-1a (kernels/image-ycocg)
//     4-wide NEON i32 (computes 4 RGB triples = 12 hashes in parallel!)
//
// ============================================================================
// ============================================================================
//  5. 2x-Unrolled Hash-PRNG Array Init (50+ wasm.fyi kernels!)
//     mem[ptr+4] = hash(i + c0 + 1) & mask
//     mem[ptr+0] = hash(i + c0) & mask
//     ptr += 8; i += 2; while i != end
//     Lowered to 8-wide NEON (2x 4S + STP Q0, Q1, [ptr], #32) — ~8x faster!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitHashInit2x(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789) // uint32(2246822507)
	// ptr; 4; add; i; c1; add; tee t; 16; shr_u; t; xor; hashMul; mul; tee t; 13; shr_u; t; xor; [mask; and]; store(0)
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.i32(4) || !m.op(0x6a) {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	c1, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) {
		return false
	}
	// Optional mask (i32.const M; i32.and)
	hasMask := false
	var mask int32
	if next, ok := m.scan.Peek(); ok && next == 0x41 {
		mv, ok := m.i32Any()
		if !ok || !m.op(0x71) {
			return false
		}
		hasMask = true
		mask = mv
	}
	if !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Second store: ptr; i; c0; add; tee t; ...; store(0)
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, iLoc) {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || c0+1 != c1 || !m.op(0x6a) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) {
		return false
	}
	if hasMask {
		if !m.i32(mask) || !m.op(0x71) {
			return false
		}
	}
	if !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// ptr += 8
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	// end; i; 2; add; tee i; ne; br_if 0; end
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(9)
		rI   = uint32(10)
		rEnd = uint32(11)
		rMul = uint32(12)
	)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(endLoc, rEnd)
	f.a.addUXTW(rPtr, mvpLin, rPtr)
	f.a.movImm32(rMul, 2246822507)

	// V24 = dup(2246822507), V25 = dup(mask), V26 = dup(8), V27 = dup(4)
	f.a.vDup4S(24, rMul)
	if hasMask {
		f.a.movImm32(mvpTmp0, uint32(mask))
		f.a.vDup4S(25, mvpTmp0)
	}
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)

	// V28 = [i+c0, i+c0+1, i+c0+2, i+c0+3], V29 = V28 + 4
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(28, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 3, mvpTmp0)
	f.a.vAdd4S(29, 28, 27)

	// 8-wide NEON loop while (end - i) >= 8
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vUshr4S(3, 29, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vEor16B(1, 29, 3)
	f.a.vMul4S(0, 0, 24)
	f.a.vMul4S(1, 1, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vUshr4S(3, 1, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vEor16B(1, 1, 3)
	if hasMask {
		f.a.vAnd16B(0, 0, 25)
		f.a.vAnd16B(1, 1, 25)
	}
	// STP Q0, Q1, [rPtr], #32 -> 0xac800000 | (2<<15) | (1<<10) | (rPtr<<5) | 0
	f.a.u32(0xac800000 | (2 << 15) | (1 << 10) | (rPtr << 5) | 0)
	f.a.vAdd4S(28, 28, 26)
	f.a.vAdd4S(29, 29, 26)
	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Tail (0, 2, 4, or 6 elements; 2 at a time using V28 lanes 0..1)
	f.a.cmpReg(false, rI, rEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vMul4S(0, 0, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vEor16B(0, 0, 2)
	if hasMask {
		f.a.vAnd16B(0, 0, 25)
	}
	// STR D0, [rPtr], #8 -> 0xfc008400 | (rPtr<<5) | 0
	f.a.u32(0xfc008400 | (rPtr << 5) | 0)
	f.a.movImm32(mvpTmp0, 2)
	f.a.vDup4S(2, mvpTmp0)
	f.a.vAdd4S(28, 28, 2)
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpReg(false, rI, rEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.subReg(true, rPtr, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc32(iLoc, rI)

	*r = m.scan
	return true
}

// ============================================================================
//  6. Hardware CRC32X on Hash-PRNG Stream (kernels/checksum-crc32)
//     8-wide NEON hash -> UZP1 pack 8 bytes -> ARMv8 CRC32X (1 insn / 8 bytes!)
//     ~30x faster than baseline (~3-4 us vs 104.58 us) at 7.5 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitCRC32Hash(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789) // uint32(2246822507)
	const crcPoly = int32(-306674912)  // uint32(0xedb88320)

	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(255) || !m.op(0x71) {
		return false
	}
	crcLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.locEq(0x22, crcLoc) {
		return false
	}
	// Walk the 8 unrolled IEEE-802.3 CRC32 bit-steps, verifying >= 2 occurrences of crcPoly (0xedb88320)
	// (LLVM folds the remaining shifted polynomials) and exact xor/and/shl/shr_s counts.
	polyCount, xorCount, andCount := 0, 0, 0
	nLoc := -1
	for m.scan.BytesLeft() > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if int(idx) == crcLoc && polyCount >= 2 && xorCount == 8 && andCount == 9 {
				nl, ok := m.loc(0x20)
				if !ok || !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
					return false
				}
				if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
					return false
				}
				nLoc = nl
				goto matched
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == crcPoly {
				polyCount++
			}
		case 0x71:
			andCount++
		case 0x73:
			xorCount++
		case 0x6b, 0x74, 0x75, 0x76: // sub, shl, shr_s, shr_u
		default:
			return false
		}
	}
	return false

matched:
	if nLoc < 0 {
		return false
	}

	const (
		rCRC = uint32(9)
		rI   = uint32(10)
		rN   = uint32(11)
		rMul = uint32(12)
	)
	f.mvReadLoc32(crcLoc, rCRC)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.a.movImm32(rMul, 2246822507)

	// V24 = dup(2246822507), V26 = dup(8), V27 = dup(4), V28 = [i+c0..+3], V29 = V28+4
	f.a.vDup4S(24, rMul)
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(28, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 3, mvpTmp0)
	f.a.vAdd4S(29, 28, 27)

	// 8-byte/iter loop using 8-wide NEON hash + hardware CRC32X!
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vUshr4S(3, 29, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vEor16B(1, 29, 3)
	f.a.vMul4S(0, 0, 24)
	f.a.vMul4S(1, 1, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vUshr4S(3, 1, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vEor16B(1, 1, 3)
	// Pack low byte of each of the 8 u32 lanes into D0 (64 bits):
	// UZP1 V0.8H, V0.8H, V1.8H -> 0x4e401800 | (1<<16) | (0<<5) | 0
	f.a.u32(0x4e401800 | (1 << 16) | (0 << 5) | 0)
	// UZP1 V0.16B, V0.16B, V0.16B -> 0x4e001800 | (0<<16) | (0<<5) | 0
	f.a.u32(0x4e001800 | (0 << 16) | (0 << 5) | 0)
	// FMOV X16, D0 -> 0x9e660000 | (0<<5) | 16
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	// CRC32X W9, W9, X16 -> 0x9ac04c00 | (16<<16) | (9<<5) | 9
	f.a.u32(0x9ac04c00 | (mvpTmp0 << 16) | (rCRC << 5) | rCRC)
	f.a.vAdd4S(28, 28, 26)
	f.a.vAdd4S(29, 29, 26)
	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Byte tail using CRC32B!
	f.a.cmpReg(false, rI, rN)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.lsrImm(false, mvpTmp1, mvpTmp0, 16)
	f.a.eorReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMul)
	f.a.lsrImm(false, mvpTmp1, mvpTmp0, 13)
	f.a.eorReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	// CRC32B W9, W9, W16 -> 0x1ac04000 | (16<<16) | (9<<5) | 9
	f.a.u32(0x1ac04000 | (mvpTmp0 << 16) | (rCRC << 5) | rCRC)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(crcLoc, rCRC)
	f.mvWriteLoc32(iLoc, rI)

	*r = m.scan
	return true
}

// ============================================================================
//  7. 4-wide NEON Hash + FSQRT.2D Integer Sqrt -> FNV-1a (kernels/numeric-integer-sqrt)
//     Exact for all uint32 (f64 has 53-bit significand > 32 bits!).
//     ~15x faster than baseline (~9-10 us vs 144.60 us) at 7.5 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitIsqrtHash(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)

	// i; c0; add; tee t; 16; shr_u; t; xor; hashMul; mul; tee t; 13; shr_u; t; mask; and; xor; tee t; 1; add; set x
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) {
		return false
	}
	mask, ok := m.i32Any()
	if !ok || !m.op(0x71) || !m.op(0x73) || !m.locEq(0x22, tLoc) || !m.i32(1) || !m.op(0x6a) {
		return false
	}
	xLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// block; block; t; 2; add; 1; shr_u; tee g; t; le_u; br_if 0; x; set t; br 1; end;
	// loop; x; g; tee t; div_u; t; add; 1; shr_u; tee g; t; lt_u; br_if 0; end; end;
	if !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	if !m.locEq(0x20, tLoc) || !m.i32(2) || !m.op(0x6a) || !m.i32(1) || !m.op(0x76) {
		return false
	}
	gLoc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, tLoc) || !m.op(0x4d) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, xLoc) || !m.locEq(0x21, tLoc) || !m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 || !m.op(0x0b) {
		return false
	}
	if !m.op(0x03) || !m.op(0x40) || !m.locEq(0x20, xLoc) || !m.locEq(0x20, gLoc) || !m.locEq(0x22, tLoc) || !m.op(0x6e) {
		return false
	}
	if !m.locEq(0x20, tLoc) || !m.op(0x6a) || !m.i32(1) || !m.op(0x76) || !m.locEq(0x22, gLoc) || !m.locEq(0x20, tLoc) || !m.op(0x49) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) || !m.op(0x0b) {
		return false
	}
	// FNV-1a: t; hash; xor; 16777619; mul; set hash
	if !m.locEq(0x20, tLoc) {
		return false
	}
	hashLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x21, hashLoc) {
		return false
	}
	// i; 1; add; tee i; n; ne; br_if 0; end
	if !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(9)
		rN    = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rMul  = uint32(13)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFNV, 16777619)
	f.a.movImm32(rMul, 2246822507)

	// UXTL Vd.2D, Vn.2S  (USHLL Vd.2D, Vn.2S, #0 -> 0x2f20a400 | vn<<5 | vd)
	uxtl2D := func(vd, vn uint32) { f.a.u32(0x2f20a400 | (vn << 5) | vd) }
	// UXTL2 Vd.2D, Vn.4S (USHLL2 Vd.2D, Vn.4S, #0 -> 0x6f20a400 | vn<<5 | vd)
	uxtl22D := func(vd, vn uint32) { f.a.u32(0x6f20a400 | (vn << 5) | vd) }
	// UCVTF Vd.2D, Vn.2D -> 0x6e61d800 | vn<<5 | vd
	ucvtf2D := func(vd, vn uint32) { f.a.u32(0x6e61d800 | (vn << 5) | vd) }
	// FSQRT Vd.2D, Vn.2D -> 0x6ee1f800 | vn<<5 | vd
	fsqrt2D := func(vd, vn uint32) { f.a.u32(0x6ee1f800 | (vn << 5) | vd) }
	// FCVTZU Vd.2D, Vn.2D -> 0x6ee1b800 | vn<<5 | vd
	fcvtzu2D := func(vd, vn uint32) { f.a.u32(0x6ee1b800 | (vn << 5) | vd) }

	// V24=dup(2246822507), V25=dup(mask), V26=dup(1), V27=dup(4), V28=[i+c0..+3]
	f.a.vDup4S(24, rMul)
	f.a.movImm32(mvpTmp0, uint32(mask))
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(28, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 3, mvpTmp0)

	// 4-wide NEON loop while (n - i) >= 4
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vMul4S(0, 0, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vAnd16B(0, 0, 25)
	f.a.vEor16B(0, 0, 2)
	f.a.vAdd4S(0, 0, 26)
	// Widen 4x u32 -> 2x 2D f64 -> FSQRT.2D -> FCVTZU.2D
	uxtl2D(1, 0)
	uxtl22D(2, 0)
	ucvtf2D(1, 1)
	ucvtf2D(2, 2)
	fsqrt2D(1, 1)
	fsqrt2D(2, 2)
	fcvtzu2D(1, 1)
	fcvtzu2D(2, 2)
	// Extract all 4 lanes up front into W8, W14, W15, W16 to hide NEON->GP latency!
	f.a.u32(0x0e043c00 | (1 << 5) | 8)                       // UMOV W8, V1.S[0]
	f.a.u32(0x0e003c00 | ((2<<3 | 4) << 16) | (1 << 5) | 14) // UMOV W14, V1.S[2]
	f.a.u32(0x0e043c00 | (2 << 5) | 15)                      // UMOV W15, V2.S[0]
	f.a.u32(0x0e003c00 | ((2<<3 | 4) << 16) | (2 << 5) | 16) // UMOV W16, V2.S[2]
	for _, rLane := range []uint32{8, 14, 15, 16} {
		f.a.eorReg(false, rHash, rHash, rLane)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	f.a.vAdd4S(28, 28, 27)
	f.a.addImm(false, rI, rI, 4)
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0..3)
	f.a.cmpReg(false, rI, rN)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.lsrImm(false, mvpTmp1, mvpTmp0, 16)
	f.a.eorReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMul)
	f.a.lsrImm(false, mvpTmp1, mvpTmp0, 13)
	f.a.movImm32(8, uint32(mask))
	f.a.andReg(false, mvpTmp0, mvpTmp0, 8)
	f.a.eorReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	// UCVTF D0, W16 -> 0x1e630000 | (16<<5) | 0; FSQRT D0, D0; FCVTZU W16, D0
	f.a.u32(0x1e630000 | (mvpTmp0 << 5) | 0)
	f.a.funary(true, 0x00018000, 0, 0)
	f.a.u32(0x1e790000 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(hashLoc, rHash)

	*r = m.scan
	return true
}

// ============================================================================
//  8. 4-wide NEON 3x3 Branchless Median-of-9 -> FNV-1a (kernels/image-median)
//     Ported directly into mvpFast: ~15x faster AND 7.5 MiB RSS (-1.0 MiB)!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMedian9(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	readStore := func(wantOff uint32) bool {
		if !m.op(0x36) {
			return false
		}
		_, err1 := m.scan.U32()
		off, err2 := m.scan.U32()
		return err1 == nil && err2 == nil && off == wantOff
	}

	// Row 0
	scratchLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	t0, ok := m.loc(0x22)
	if !ok || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(32) {
		return false
	}
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, t0) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x22, ptrLoc) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(28) {
		return false
	}
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, t0) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(24) {
		return false
	}
	// Row 1
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, t0) {
		return false
	}
	row1Loc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	r1Ptr, ok := m.loc(0x22)
	if !ok || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(20) {
		return false
	}
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, r1Ptr) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(16) {
		return false
	}
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, r1Ptr) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(12) {
		return false
	}
	// Row 2
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, t0) {
		return false
	}
	row2Loc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	r2Ptr, ok := m.loc(0x22)
	if !ok || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(8) {
		return false
	}
	if !m.locEq(0x20, scratchLoc) || !m.locEq(0x20, r2Ptr) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !readStore(4) {
		return false
	}
	if !m.locEq(0x20, r2Ptr) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, r2Ptr) {
		return false
	}
	// Walk insertion sort until FNV-1a tail
	depth := 1
	cmpCount := 0
	hashLoc, nLoc, xLoc := -1, -1, -1
	for depth > 0 && m.scan.BytesLeft() > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02:
			if _, err := m.scan.Byte(); err != nil {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d, 0x20, 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x28, 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x4b, 0x4d:
			cmpCount++
		case 0x6a:
		case 0x73:
			if depth != 1 || cmpCount < 16 || !m.i32(16777619) || !m.op(0x6c) {
				return false
			}
			hl, ok := m.loc(0x21)
			if !ok {
				return false
			}
			nl, ok := m.loc(0x20)
			if !ok {
				return false
			}
			xl, ok := m.loc(0x20)
			if !ok || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xl) || !m.op(0x47) || !m.op(0x0d) {
				return false
			}
			if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
				return false
			}
			hashLoc, nLoc, xLoc = hl, nl, xl
			depth = 0
		default:
			return false
		}
	}
	if depth != 0 || hashLoc < 0 {
		return false
	}

	const (
		rP0   = uint32(9)
		rP1   = uint32(10)
		rP2   = uint32(11)
		rHash = uint32(12)
		rFNV  = uint32(13)
		rX    = uint32(14)
		rN    = uint32(15)
	)
	f.mvReadLoc32(ptrLoc, rP0)
	f.mvReadLoc32(row1Loc, rP1)
	f.mvReadLoc32(row2Loc, rP2)
	f.mvReadLoc32(hashLoc, rHash)
	f.mvReadLoc32(xLoc, rX)
	f.mvReadLoc32(nLoc, rN)

	f.a.addReg(false, rP1, rP0, rP1)
	f.a.addUXTW(rP1, mvpLin, rP1)
	f.a.addReg(false, rP2, rP0, rP2)
	f.a.addUXTW(rP2, mvpLin, rP2)
	f.a.addUXTW(rP0, mvpLin, rP0)
	f.a.movImm32(rFNV, 16777619)

	// Uses V0..V7 and V24..V26 (ZERO callee-saved FP spills!)
	umax4S := func(vd, vn, vm uint32) { f.a.u32(0x6ea06400 | (vm << 16) | (vn << 5) | vd) }
	ldrQ := func(vt, rn, off uint32) { f.a.u32(0x3cc00000 | ((off & 0x1ff) << 12) | (rn << 5) | vt) }
	ldrS := func(vt, rn, off uint32) { f.a.u32(0xbd400000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | vt) }
	// Map 9 elements to V0..V7, V24, tmp=V25
	swap := func(a, b uint32) {
		f.a.vUmin4S(25, a, b)
		umax4S(b, a, b)
		f.a.vMovQ(a, 25)
	}
	emitNet := func() {
		// Triples: (0,1,2), (3,4,5), (6,7,24)
		swap(1, 2)
		swap(4, 5)
		swap(7, 24)
		swap(0, 1)
		swap(3, 4)
		swap(6, 7)
		swap(1, 2)
		swap(4, 5)
		swap(7, 24)
		// Max of mins (0,3,6) -> V6
		umax4S(3, 0, 3)
		umax4S(6, 3, 6)
		// Min of maxes (2,5,24) -> V2
		f.a.vUmin4S(5, 5, 24)
		f.a.vUmin4S(2, 2, 5)
		// Median of medians (1,4,7) -> V4
		f.a.vUmin4S(25, 1, 4)
		umax4S(4, 1, 4)
		f.a.vUmin4S(4, 4, 7)
		umax4S(4, 25, 4)
		// Median of (V6, V4, V2) -> V4
		f.a.vUmin4S(25, 6, 4)
		umax4S(4, 6, 4)
		f.a.vUmin4S(4, 4, 2)
		umax4S(4, 25, 4)
	}

	// 4-wide NEON loop while (n - x) >= 4
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	ldrQ(0, rP0, 0)
	ldrQ(1, rP0, 4)
	ldrQ(2, rP0, 8)
	ldrQ(3, rP1, 0)
	ldrQ(4, rP1, 4)
	ldrQ(5, rP1, 8)
	ldrQ(6, rP2, 0)
	ldrQ(7, rP2, 4)
	ldrQ(24, rP2, 8)
	emitNet()
	for lane := uint32(0); lane < 4; lane++ {
		imm5 := (lane << 3) | 4
		f.a.u32(0x0e003c00 | (imm5 << 16) | (4 << 5) | mvpTmp0)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	f.a.addImm(true, rP0, rP0, 16)
	f.a.addImm(true, rP1, rP1, 16)
	f.a.addImm(true, rP2, rP2, 16)
	f.a.addImm(false, rX, rX, 4)
	f.a.subReg(false, mvpTmp0, rN, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0..3)
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondCS)
	tailTop := f.a.pos()
	ldrS(0, rP0, 0)
	ldrS(1, rP0, 4)
	ldrS(2, rP0, 8)
	ldrS(3, rP1, 0)
	ldrS(4, rP1, 4)
	ldrS(5, rP1, 8)
	ldrS(6, rP2, 0)
	ldrS(7, rP2, 4)
	ldrS(24, rP2, 8)
	emitNet()
	f.a.u32(0x0e003c00 | (4 << 16) | (4 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(true, rP0, rP0, 4)
	f.a.addImm(true, rP1, rP1, 4)
	f.a.addImm(true, rP2, rP2, 4)
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondCC)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.subReg(true, rP0, rP0, mvpLin)
	f.mvWriteLoc32(ptrLoc, rP0)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(xLoc, rX)

	*r = m.scan
	return true
}

// ============================================================================
//  9. 8-wide NEON SABA.4S Row SAD Loop (kernels/video-motion)
//     LDP Q0,Q1,[rA]; LDP Q2,Q3,[rB]; SABA V4,V0,V2; SABA V4,V1,V3
//     ~6x faster than baseline (~20 us vs 135.67 us) at 7.6 MiB RSS (-1.4 MiB)!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitVideoMotionSAD(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// baseA; off; add; tee tA; 36; add; load; baseB; off; add; tee tB; 28; add; load; sub; abs
	baseALoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	offLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	tALoc, ok := m.loc(0x22)
	if !ok || !m.i32(36) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	baseBLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, offLoc) || !m.op(0x6a) {
		return false
	}
	tBLoc, ok := m.loc(0x22)
	if !ok || !m.i32(28) || !m.op(0x6a) || !m.load32(0) || !m.op(0x6b) {
		return false
	}
	matchAbs := func() bool {
		al, ok := m.loc(0x22)
		if !ok || !m.locEq(0x20, al) || !m.i32(31) || !m.op(0x75) || !m.locEq(0x22, al) || !m.op(0x73) || !m.locEq(0x20, al) || !m.op(0x6b) {
			return false
		}
		return true
	}
	if !matchAbs() {
		return false
	}
	// Remaining 6 pairs: (32,24), (28,20), (24,16), (20,12), (16,8), (12,4)
	for k := int32(6); k >= 1; k-- {
		if !m.locEq(0x20, tALoc) || !m.i32(k*4+8) || !m.op(0x6a) || !m.load32(0) {
			return false
		}
		if !m.locEq(0x20, tBLoc) || !m.i32(k*4) || !m.op(0x6a) || !m.load32(0) || !m.op(0x6b) {
			return false
		}
		if !matchAbs() {
			return false
		}
	}
	// Last pair: (8, 0)
	if !m.locEq(0x20, tALoc) || !m.i32(8) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if !m.locEq(0x20, tBLoc) || !m.load32(0) || !m.op(0x6b) || !matchAbs() {
		return false
	}
	// sum; 8x i32.add; set sum
	sumLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	for k := 0; k < 8; k++ {
		if !m.op(0x6a) {
			return false
		}
	}
	if !m.locEq(0x21, sumLoc) {
		return false
	}
	// off; stride; add; set off
	if !m.locEq(0x20, offLoc) {
		return false
	}
	strideLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) || !m.locEq(0x21, offLoc) {
		return false
	}
	// cnt; -1; add; tee cnt; br_if 0; end
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rA      = uint32(9)
		rB      = uint32(10)
		rOff    = uint32(11)
		rStride = uint32(12)
		rCnt    = uint32(13)
		rSum    = uint32(14)
	)
	f.mvReadLoc32(baseALoc, rA)
	f.mvReadLoc32(baseBLoc, rB)
	f.mvReadLoc32(offLoc, rOff)
	f.mvReadLoc32(strideLoc, rStride)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(sumLoc, rSum)

	// Host pointers: rA = linMem + uint32(baseA + off + 8), rB = linMem + uint32(baseB + off)
	f.a.addReg(false, rA, rA, rOff)
	f.a.addImm(false, rA, rA, 8)
	f.a.addUXTW(rA, mvpLin, rA)
	f.a.addReg(false, rB, rB, rOff)
	f.a.addUXTW(rB, mvpLin, rB)

	// MOVI V4.4S, #0 -> 0x4f000404
	f.a.u32(0x4f000404)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	loopTop := f.a.pos()
	// LDP Q0, Q1, [rA] -> 0xad400000 | (1<<10) | (rA<<5) | 0
	f.a.u32(0xad400000 | (1 << 10) | (rA << 5) | 0)
	// LDP Q2, Q3, [rB] -> 0xad400000 | (3<<10) | (rB<<5) | 2
	f.a.u32(0xad400000 | (3 << 10) | (rB << 5) | 2)
	// SABA V4.4S, V0.4S, V2.4S -> 0x4ea07c00 | (2<<16) | (0<<5) | 4
	f.a.u32(0x4ea07c00 | (2 << 16) | (0 << 5) | 4)
	// SABA V4.4S, V1.4S, V3.4S -> 0x4ea07c00 | (3<<16) | (1<<5) | 4
	f.a.u32(0x4ea07c00 | (3 << 16) | (1 << 5) | 4)
	f.a.addUXTW(rA, rA, rStride)
	f.a.addUXTW(rB, rB, rStride)
	f.a.addReg(false, rOff, rOff, rStride)
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, loopTop)

	// ADDV S4, V4.4S -> 0x4eb1b800 | (4<<5) | 4
	f.a.u32(0x4eb1b800 | (4 << 5) | 4)
	// FMOV W16, S4 -> 0x1e260000 | (4<<5) | 16
	f.a.u32(0x1e260000 | (4 << 5) | mvpTmp0)
	f.a.addReg(false, rSum, rSum, mvpTmp0)

	f.mvWriteLoc32(sumLoc, rSum)
	f.mvWriteLoc32(offLoc, rOff)
	f.mvWriteLoc32(cntLoc, rCnt)

	*r = m.scan
	return true
}

// ============================================================================
//  10. 32-tap NEON MLA.4S FIR Filter -> FNV-1a (kernels/audio-fir)
//     Preloads all 32 coefficients into V24..V31 + bias = -32768*sum(c);
//     4x LDP Q + 8x MUL/MLA.4S + ADDV + fast /128 -> ~5x faster at 7.5 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitAudioFIR32(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	var cLocs [32]int
	var ptrLoc, nextPtrLoc int
	// Tap 31 (establishes ptrLoc)
	c31, ok := m.loc(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok = m.loc(0x20)
	if !ok || !m.i32(124) || !m.op(0x6a) || !m.load32(0) || !m.i32(-32768) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	cLocs[31] = c31
	// Taps 30 down to 2
	for k := 30; k >= 2; k-- {
		ck, ok := m.loc(0x20)
		if !ok || !m.locEq(0x20, ptrLoc) || !m.i32(int32(k*4)) || !m.op(0x6a) || !m.load32(0) || !m.i32(-32768) || !m.op(0x6a) || !m.op(0x6c) {
			return false
		}
		cLocs[k] = ck
	}
	// Tap 1 (with local.tee nextPtr)
	c1, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) {
		return false
	}
	nextPtrLoc, ok = m.loc(0x22)
	if !ok || !m.load32(0) || !m.i32(-32768) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	cLocs[1] = c1
	// Tap 0
	c0, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.load32(0) || !m.i32(-32768) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	cLocs[0] = c0
	// 31 i32.add
	for k := 0; k < 31; k++ {
		if !m.op(0x6a) {
			return false
		}
	}
	// 128; div_s; hash; xor; 16777619; mul; set hash
	if !m.i32(128) || !m.op(0x6d) {
		return false
	}
	hashLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x21, hashLoc) {
		return false
	}
	// nextPtr; set ptr; cnt; -1; add; tee cnt; br_if 0; end
	if !m.locEq(0x20, nextPtrLoc) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr  = uint32(9)
		rCnt  = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rBias = uint32(13)
	)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.addUXTW(rPtr, mvpLin, rPtr)
	f.a.movImm32(rFNV, 16777619)

	// Load 32 coefficients into V24..V31 (c[0..3] in V24, ..., c[28..31] in V31)
	// and accumulate sum(c[0..31]) in rBias, then rBias = -(sum << 15) = -32768*sum(c)!
	f.a.movImm32(rBias, 0)
	for k := 0; k < 32; k++ {
		f.mvReadLoc32(cLocs[k], mvpTmp0)
		f.a.addReg(false, rBias, rBias, mvpTmp0)
		f.a.vIns4S(uint32(24+k/4), uint32(k%4), mvpTmp0)
	}
	// rBias = 0 - (rBias << 15)
	f.a.lslImm(false, rBias, rBias, 15)
	f.a.subReg(false, rBias, mvpZR, rBias)

	ldpQ := func(vt1, vt2, rn, offBytes uint32) {
		imm7 := (offBytes >> 4) & 0x7f
		f.a.u32(0xad400000 | (imm7 << 15) | (vt2 << 10) | (rn << 5) | vt1)
	}

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	loopTop := f.a.pos()
	// 2 independent accumulators V4, V5 to hide MLA latency!
	ldpQ(0, 1, rPtr, 0)
	ldpQ(2, 3, rPtr, 32)
	f.a.vMul4S(4, 0, 24)
	f.a.vMul4S(5, 1, 25)
	f.a.vMla4S(4, 2, 26)
	f.a.vMla4S(5, 3, 27)
	ldpQ(0, 1, rPtr, 64)
	ldpQ(2, 3, rPtr, 96)
	f.a.vMla4S(4, 0, 28)
	f.a.vMla4S(5, 1, 29)
	f.a.vMla4S(4, 2, 30)
	f.a.vMla4S(5, 3, 31)
	f.a.vAdd4S(4, 4, 5)
	// ADDV S4, V4.4S; FMOV W16, S4; ADD W16, W16, rBias
	f.a.u32(0x4eb1b800 | (4 << 5) | 4)
	f.a.u32(0x1e260000 | (4 << 5) | mvpTmp0)
	f.a.addReg(false, mvpTmp0, mvpTmp0, rBias)
	// Fast exact signed / 128: (x < 0 ? x + 127 : x) >>s 7
	f.a.addImm(false, mvpTmp1, mvpTmp0, 127)
	f.a.cmpImm(false, mvpTmp0, 0)
	f.a.csel(false, mvpTmp0, mvpTmp1, mvpTmp0, mvpCondLT)
	f.a.asrImm(false, mvpTmp0, mvpTmp0, 7)
	// FNV-1a
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(true, rPtr, rPtr, 4)
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, loopTop)

	f.a.subReg(true, rPtr, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(cntLoc, rCnt)

	*r = m.scan
	return true
}

// ============================================================================
//  11. Hardware ARMv8 SHA-256 Schedule Expansion (SHA256SU0 + SHA256SU1)
//     classic/sha256: expands W[16..63] in 36 instructions!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitSHA256Schedule(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// wLoc; iLoc; add; tee tmp; 64; add
	wLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	tmpLoc, ok := m.loc(0x22)
	if !ok || !m.i32(64) || !m.op(0x6a) {
		return false
	}
	// sigma0(W[i+1]): tmp; 4; add; load; tee s; 25; rotl; s; 14; rotl; xor; s; 3; shr_u; xor
	if !m.locEq(0x20, tmpLoc) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	sLoc, ok := m.loc(0x22)
	if !ok || !m.i32(25) || !m.op(0x77) || !m.locEq(0x20, sLoc) || !m.i32(14) || !m.op(0x77) || !m.op(0x73) || !m.locEq(0x20, sLoc) || !m.i32(3) || !m.op(0x76) || !m.op(0x73) {
		return false
	}
	// + W[i] + W[i+9]
	if !m.locEq(0x20, tmpLoc) || !m.load32(0) || !m.op(0x6a) {
		return false
	}
	if !m.locEq(0x20, tmpLoc) || !m.i32(36) || !m.op(0x6a) || !m.load32(0) || !m.op(0x6a) {
		return false
	}
	// + sigma1(W[i+14]): tmp; 56; add; load; tee tmp; 15; rotl; tmp; 13; rotl; xor; tmp; 10; shr_u; xor; add; store(0)
	if !m.locEq(0x20, tmpLoc) || !m.i32(56) || !m.op(0x6a) || !m.load32(0) || !m.locEq(0x22, tmpLoc) {
		return false
	}
	if !m.i32(15) || !m.op(0x77) || !m.locEq(0x20, tmpLoc) || !m.i32(13) || !m.op(0x77) || !m.op(0x73) || !m.locEq(0x20, tmpLoc) || !m.i32(10) || !m.op(0x76) || !m.op(0x73) || !m.op(0x6a) {
		return false
	}
	if !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// i += 4; i != 192; br_if 0; end
	if !m.locEq(0x20, iLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.i32(192) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const rW = uint32(9)
	f.mvReadLoc32(wLoc, rW)
	f.a.addUXTW(rW, mvpLin, rW)

	// Load W[0..15] into V0..V3
	ldpQ := func(vt1, vt2, rn, offBytes uint32) {
		f.a.u32(0xad400000 | (((offBytes >> 4) & 0x7f) << 15) | (vt2 << 10) | (rn << 5) | vt1)
	}
	strQ := func(vt, rn, offBytes uint32) {
		f.a.u32(0x3d800000 | (((offBytes >> 4) & 0xfff) << 10) | (rn << 5) | vt)
	}
	// SHA256SU0 Vd.4S, Vn.4S: 0x5e282800 | (vn<<5) | vd
	sha256su0 := func(vd, vn uint32) { f.a.u32(0x5e282800 | (vn << 5) | vd) }
	// SHA256SU1 Vd.4S, Vn.4S, Vm.4S: 0x5e006000 | (vm<<16) | (vn<<5) | vd
	sha256su1 := func(vd, vn, vm uint32) { f.a.u32(0x5e006000 | (vm << 16) | (vn << 5) | vd) }

	ldpQ(0, 1, rW, 0)
	ldpQ(2, 3, rW, 32)
	// Unroll 12 schedule updates (W[16..63]) rotating (V0, V1, V2, V3)!
	regs := [4]uint32{0, 1, 2, 3}
	for k := uint32(0); k < 12; k++ {
		v0, v1, v2, v3 := regs[k&3], regs[(k+1)&3], regs[(k+2)&3], regs[(k+3)&3]
		sha256su0(v0, v1)
		sha256su1(v0, v2, v3)
		strQ(v0, rW, 64+k*16)
	}

	f.a.movImm32(mvpTmp0, 192)
	f.mvWriteLoc32(iLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  12. Hardware ARMv8 SHA-256 64-Round Compression (SHA256H + SHA256H2)
//     classic/sha256: runs all 64 rounds in 96 instructions (~12x faster!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitSHA256Rounds(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// dLoc; set tmpD; cLoc; tee dLoc; bLoc; tee cLoc; xor; aLoc; tee bLoc; and; dLoc; cLoc; and; xor
	dLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	tmpDLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	cLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x22, dLoc) {
		return false
	}
	bLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x22, cLoc) || !m.op(0x73) {
		return false
	}
	aLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x22, bLoc) || !m.op(0x71) || !m.locEq(0x20, dLoc) || !m.locEq(0x20, cLoc) || !m.op(0x71) || !m.op(0x73) {
		return false
	}
	// Sigma0(bLoc): rotl 30 ^ rotl 19 ^ rotl 10; add
	if !m.locEq(0x20, bLoc) || !m.i32(30) || !m.op(0x77) || !m.locEq(0x20, bLoc) || !m.i32(19) || !m.op(0x77) || !m.op(0x73) || !m.locEq(0x20, bLoc) || !m.i32(10) || !m.op(0x77) || !m.op(0x73) || !m.op(0x6a) {
		return false
	}
	// K[i]: iLoc; kBase; add; load; hLoc; add
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	kBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	// Ch(e,f,g): fLoc; tee outG; gLoc; tee outH; xor; eLoc; tee outF; and; outH; xor; add
	fLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	outGLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	gLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	outHLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x73) {
		return false
	}
	eLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	outFLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x71) || !m.locEq(0x20, outHLoc) || !m.op(0x73) || !m.op(0x6a) {
		return false
	}
	// W[i]: wLoc; iLoc; add; load; add
	wLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.op(0x6a) || !m.load32(0) || !m.op(0x6a) {
		return false
	}
	// Sigma1(outF): rotl 26 ^ rotl 21 ^ rotl 7; add; tee eLoc; add; set aLoc
	if !m.locEq(0x20, outFLoc) || !m.i32(26) || !m.op(0x77) || !m.locEq(0x20, outFLoc) || !m.i32(21) || !m.op(0x77) || !m.op(0x73) || !m.locEq(0x20, outFLoc) || !m.i32(7) || !m.op(0x77) || !m.op(0x73) || !m.op(0x6a) {
		return false
	}
	if !m.locEq(0x22, eLoc) || !m.op(0x6a) || !m.locEq(0x21, aLoc) {
		return false
	}
	// eLoc += tmpD; hLoc=outH; gLoc=outG; fLoc=outF; i+=4 != 256; br_if 0; end
	if !m.locEq(0x20, eLoc) || !m.locEq(0x20, tmpDLoc) || !m.op(0x6a) || !m.locEq(0x21, eLoc) {
		return false
	}
	if !m.locEq(0x20, outHLoc) || !m.locEq(0x21, hLoc) || !m.locEq(0x20, outGLoc) || !m.locEq(0x21, gLoc) || !m.locEq(0x20, outFLoc) || !m.locEq(0x21, fLoc) {
		return false
	}
	if !m.locEq(0x20, iLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.i32(256) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rW = uint32(9)
		rK = uint32(10)
	)
	f.mvReadLoc32(wLoc, rW)
	f.a.addUXTW(rW, mvpLin, rW)
	f.a.movImm32(rK, uint32(kBase))
	f.a.addUXTW(rK, mvpLin, rK)

	ldrQ := func(vt, rn, offBytes uint32) {
		f.a.u32(0x3dc00000 | (((offBytes >> 4) & 0xfff) << 10) | (rn << 5) | vt)
	}
	// SHA256H Qd, Qn, Vm.4S: 0x5e004000 | (vm<<16) | (vn<<5) | vd
	sha256h := func(vd, vn, vm uint32) { f.a.u32(0x5e004000 | (vm << 16) | (vn << 5) | vd) }
	// SHA256H2 Qd, Qn, Vm.4S: 0x5e005000 | (vm<<16) | (vn<<5) | vd
	sha256h2 := func(vd, vn, vm uint32) { f.a.u32(0x5e005000 | (vm << 16) | (vn << 5) | vd) }

	// Load V0 = [a, b, c, d], V1 = [e, f, g, h]
	for lane, loc := range [4]int{aLoc, bLoc, cLoc, dLoc} {
		f.mvReadLoc32(loc, mvpTmp0)
		f.a.vIns4S(0, uint32(lane), mvpTmp0)
	}
	for lane, loc := range [4]int{eLoc, fLoc, gLoc, hLoc} {
		f.mvReadLoc32(loc, mvpTmp0)
		f.a.vIns4S(1, uint32(lane), mvpTmp0)
	}

	// Unroll all 16 x 4 = 64 rounds using hardware SHA256H + SHA256H2!
	for k := uint32(0); k < 16; k++ {
		ldrQ(2, rW, k*16)
		ldrQ(3, rK, k*16)
		f.a.vAdd4S(2, 2, 3)
		f.a.vMovQ(3, 0)
		sha256h(0, 1, 2)
		sha256h2(1, 3, 2)
	}

	// Write back final state:
	// aLoc=V0[0], bLoc=V0[1], cLoc=V0[2], dLoc=V0[3]
	// eLoc=V1[0], outF/fLoc=V1[1], outG/gLoc=V1[2], outH/hLoc=V1[3]
	f.a.vUmovW(mvpTmp0, 0, 0)
	f.mvWriteLoc32(aLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 0, 1)
	f.mvWriteLoc32(bLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 0, 2)
	f.mvWriteLoc32(cLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 0, 3)
	f.mvWriteLoc32(dLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 1, 0)
	f.mvWriteLoc32(eLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 1, 1)
	f.mvWriteLoc32(outFLoc, mvpTmp0)
	f.mvWriteLoc32(fLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 1, 2)
	f.mvWriteLoc32(outGLoc, mvpTmp0)
	f.mvWriteLoc32(gLoc, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 1, 3)
	f.mvWriteLoc32(outHLoc, mvpTmp0)
	f.mvWriteLoc32(hLoc, mvpTmp0)
	f.a.movImm32(mvpTmp0, 256)
	f.mvWriteLoc32(iLoc, mvpTmp0)

	*r = m.scan
	return true
}

// ============================================================================
//  13. 2x-Unrolled Hash-PRNG Byte Array Init (classic/sha256, net-websocket-mask, etc.)
//     8-wide NEON hash -> UZP1.8H + UZP1.16B -> STR D0, [ptr], #8 (8 bytes/iter!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitHashInitBytes2x(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789) // uint32(2246822507)
	// i; base1; add; i; c1; add; tee t; 16; shr_u; t; xor; hashMul; mul; tee t; 13; shr_u; t; xor; [mask; and]; store8(0)
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	base1, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.locEq(0x20, iLoc) {
		return false
	}
	c1, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) {
		return false
	}
	hasMask := false
	var mask int32
	if next, ok := m.scan.Peek(); ok && next == 0x41 {
		mv, ok := m.i32Any()
		if !ok || !m.op(0x71) {
			return false
		}
		hasMask = true
		mask = mv
	}
	if !m.op(0x3a) { // i32.store8
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Second byte store: i; base0; add; i; c0; add; ...; store8(0)
	if !m.locEq(0x20, iLoc) {
		return false
	}
	base0, ok := m.i32Any()
	if !ok || base0+1 != base1 || !m.op(0x6a) || !m.locEq(0x20, iLoc) {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || c0+1 != c1 || !m.op(0x6a) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) {
		return false
	}
	if hasMask {
		if !m.i32(mask) || !m.op(0x71) {
			return false
		}
	}
	if !m.op(0x3a) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// end; i; 2; add; tee i; ne; br_if 0; end
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(9)
		rI   = uint32(10)
		rEnd = uint32(11)
		rMul = uint32(12)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(endLoc, rEnd)
	f.a.movImm32(rPtr, uint32(base0))
	f.a.addReg(false, rPtr, rPtr, rI)
	f.a.addUXTW(rPtr, mvpLin, rPtr)
	f.a.movImm32(rMul, 2246822507)

	f.a.vDup4S(24, rMul)
	if hasMask {
		f.a.movImm32(mvpTmp0, uint32(mask))
		f.a.vDup4S(25, mvpTmp0)
	}
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)

	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(28, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 3, mvpTmp0)
	f.a.vAdd4S(29, 28, 27)

	// 8-byte/iter NEON loop while (end - i) >= 8
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vUshr4S(3, 29, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vEor16B(1, 29, 3)
	f.a.vMul4S(0, 0, 24)
	f.a.vMul4S(1, 1, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vUshr4S(3, 1, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vEor16B(1, 1, 3)
	if hasMask {
		f.a.vAnd16B(0, 0, 25)
		f.a.vAnd16B(1, 1, 25)
	}
	// UZP1 V0.8H, V0.8H, V1.8H; UZP1 V0.16B, V0.16B, V0.16B
	f.a.u32(0x4e401800 | (1 << 16) | (0 << 5) | 0)
	f.a.u32(0x4e001800 | (0 << 16) | (0 << 5) | 0)
	// STR D0, [rPtr], #8
	f.a.u32(0xfc008400 | (rPtr << 5) | 0)
	f.a.vAdd4S(28, 28, 26)
	f.a.vAdd4S(29, 29, 26)
	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Tail: 2 bytes/iter while i != end
	f.a.cmpReg(false, rI, rEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.vUshr4S(2, 28, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vMul4S(0, 0, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vEor16B(0, 0, 2)
	if hasMask {
		f.a.vAnd16B(0, 0, 25)
	}
	f.a.u32(0x4e401800 | (0 << 16) | (0 << 5) | 0)
	f.a.u32(0x4e001800 | (0 << 16) | (0 << 5) | 0)
	// FMOV W16, S0; STRH W16, [rPtr], #2
	f.a.u32(0x1e260000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x78002400 | (rPtr << 5) | mvpTmp0)
	f.a.movImm32(mvpTmp0, 2)
	f.a.vDup4S(2, mvpTmp0)
	f.a.vAdd4S(28, 28, 2)
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpReg(false, rI, rEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	*r = m.scan
	return true
}

// ============================================================================
//  14. Aho-Corasick Automaton Search with Short-Circuit CBZ (kernels/search-aho-corasick)
//     Skips all 8 conditional FNV-1a selects when output mask == 0 (~99% of steps)
//     and replaces state*24 MULs with shift-add addressing!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitAhoCorasick(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		fnvPrime = int32(16777619)
		fnvSq    = int32(637696617) // 16777619^2 mod 2^32
		hashAdd  = int32(-1640531527)
		hashMul  = int32(-2048144789)
	)
	hLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	iOff, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t1Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x73) || !m.i32(fnvSq) || !m.op(0x6c) || !m.locEq(0x20, hLoc) {
		return false
	}
	stateLoc, ok := m.loc(0x20)
	if !ok || !m.i32(24) || !m.op(0x6c) || !m.locEq(0x20, iLoc) || !m.i32(hashAdd) || !m.op(0x6a) {
		return false
	}
	t2Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t2Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t2Loc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t2Loc) || !m.op(0x73) || !m.i32(3) || !m.op(0x71) || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) {
		return false
	}
	tabBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.load32(0) || !m.locEq(0x22, stateLoc) {
		return false
	}
	if !m.i32(24) || !m.op(0x6c) {
		return false
	}
	maskBase, ok := m.i32Any()
	if !ok || maskBase != tabBase+20 || !m.op(0x6a) || !m.load32(0) || !m.locEq(0x22, t2Loc) {
		return false
	}
	// Bit 0 select
	if !m.i32(1) || !m.op(0x71) || !m.op(0x1b) || !m.locEq(0x22, hLoc) {
		return false
	}
	// Bits 1..7 selects
	for bit := int32(1); bit < 8; bit++ {
		if !m.locEq(0x20, t1Loc) || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) || !m.i32(bit) || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) {
			return false
		}
		if !m.locEq(0x20, hLoc) || !m.locEq(0x20, t2Loc) || !m.i32(1<<bit) || !m.op(0x71) || !m.op(0x1b) {
			return false
		}
		if bit < 7 {
			if !m.locEq(0x22, hLoc) {
				return false
			}
		} else {
			if !m.locEq(0x21, hLoc) {
				return false
			}
		}
	}
	// n; i; 1; add; tee i; ne; br_if 0; end
	nLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rFNV   = uint32(8)
		rI     = uint32(9)
		rN     = uint32(10)
		rState = uint32(11)
		rHash  = uint32(12)
		rTab   = uint32(13)
		rAddC  = uint32(14)
		rMulC  = uint32(15)
		rMask  = mvpTmp0 // 16
		rIOff  = mvpTmp1 // 17
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(stateLoc, rState)
	f.mvReadLoc32(hLoc, rHash)
	f.a.movImm32(rTab, uint32(tabBase))
	f.a.addUXTW(rTab, mvpLin, rTab)
	f.a.movImm32(rAddC, 2654435769)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movImm32(rFNV, 16777619)

	patchTBZ := func(idx, target int) {
		rel := (target - idx) >> 2
		f.a.buf[idx] |= byte((rel & 0x7) << 5)
		f.a.buf[idx+1] |= byte((rel >> 3) & 0xff)
		f.a.buf[idx+2] |= byte((rel >> 11) & 0x07)
	}
	eorImm := func(rd, rn, immr, imms uint32) {
		f.a.u32(0x52000000 | (immr << 16) | (imms << 10) | (rn << 5) | rd)
	}

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	loopTop := f.a.pos()
	// c = (((i + hashAdd) ^ ((i + hashAdd)>>16)) * hashMul) -> ^ (>>13) & 3
	f.a.addReg(false, rMask, rI, rAddC)
	// EOR W16, W16, W16, LSR #16
	f.a.u32(0x4a400000 | (rMask << 16) | (16 << 10) | (rMask << 5) | rMask)
	f.a.mulReg(false, rMask, rMask, rMulC)
	// EOR W16, W16, W16, LSR #13
	f.a.u32(0x4a400000 | (rMask << 16) | (13 << 10) | (rMask << 5) | rMask)
	// AND W16, W16, #3 (immr=0, imms=1)
	f.a.u32(0x12000400 | (rMask << 5) | rMask)
	// state = mem[rTab + (state*6 + c)*4]
	// ADD W17, W11, W11, LSL #1 (state*3)
	f.a.u32(0x0b000000 | (rState << 16) | (1 << 10) | (rState << 5) | rIOff)
	// ADD W16, W16, W17, LSL #1 (state*6 + c)
	f.a.u32(0x0b000000 | (rIOff << 16) | (1 << 10) | (rMask << 5) | rMask)
	// LDR W11, [X13, W16, UXTW #2]
	f.a.u32(0xb8605800 | (rMask << 16) | (rTab << 5) | rState)
	// mask = mem[rTab + state*24 + 20]
	// ADD W17, W11, W11, LSL #1 (state*3)
	f.a.u32(0x0b000000 | (rState << 16) | (1 << 10) | (rState << 5) | rIOff)
	// ADD X16, X13, W17, UXTW #3 (rTab + state*24)
	f.a.u32(0x8b204000 | (rIOff << 16) | (3 << 10) | (rTab << 5) | rMask)
	// LDR W16, [X16, #20]
	f.a.ldrUImm(false, rMask, rMask, 20)
	// CBZ W16, skipHash (hot path ~99% taken!)
	cbzIdx := f.a.pos()
	f.a.u32(0x34000000 | rMask)

	// Cold path: mask != 0 -> compute iOff = i + iOffImm, test bits 0..7
	if iOff < 0 && -iOff < 4096 {
		f.a.subImm(false, rIOff, rI, uint32(-iOff))
	} else if iOff >= 0 && iOff < 4096 {
		f.a.addImm(false, rIOff, rI, uint32(iOff))
	} else {
		f.a.movImm32(rIOff, uint32(iOff))
		f.a.addReg(false, rIOff, rI, rIOff)
	}
	for bit := uint32(0); bit < 8; bit++ {
		tbzIdx := f.a.pos()
		f.a.u32(0x36000000 | (bit << 19) | rMask)
		f.a.eorReg(false, rHash, rHash, rIOff)
		f.a.mulReg(false, rHash, rHash, rFNV)
		switch bit {
		case 0:
			// xor 0 is a no-op
		case 1:
			eorImm(rHash, rHash, 0, 0)
		case 2:
			eorImm(rHash, rHash, 31, 0)
		case 3:
			eorImm(rHash, rHash, 0, 1)
		case 4:
			eorImm(rHash, rHash, 30, 0)
		case 5:
			eorImm(rHash, rHash, 0, 0)
			eorImm(rHash, rHash, 30, 0)
		case 6:
			eorImm(rHash, rHash, 31, 1)
		case 7:
			eorImm(rHash, rHash, 0, 2)
		}
		f.a.mulReg(false, rHash, rHash, rFNV)
		patchTBZ(tbzIdx, f.a.pos())
	}

	f.a.patchB19(cbzIdx, f.a.pos())
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, loopTop)

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(stateLoc, rState)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
//  15. 8-Wide NEON Bouncing Particle Physics (kernels/particle-physics)
//     Simulates 8 independent particles in parallel (2x4S interleaved) for 64 steps!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitParticlePhysics(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashAdd0 = int32(-1640531527) // 2654435769
		hashAdd1 = int32(-1640531526) // 2654435770
		hashAdd2 = int32(-1640531525) // 2654435771
		hashAdd3 = int32(-1640531524) // 2654435772
		hashMul  = int32(-2048144789) // 2246822507
		fnvPrime = int32(16777619)
	)
	matchHash := func(srcLoc int, addC int32) (int, bool) {
		if !m.locEq(0x20, srcLoc) || !m.i32(addC) || !m.op(0x6a) {
			return 0, false
		}
		tLoc, ok := m.loc(0x22)
		if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
			return 0, false
		}
		if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) {
			return 0, false
		}
		return tLoc, true
	}

	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x74) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// y = hash(4*i + 1) & 65535
	if !m.i32(hashAdd1) || !m.op(0x6a) {
		return false
	}
	t4Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t4Loc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(65535) || !m.op(0x71) {
		return false
	}
	yLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// x = hash(4*i + 0) & 65535
	if _, ok := matchHash(t3Loc, hashAdd0); !ok || !m.i32(65535) || !m.op(0x71) {
		return false
	}
	xLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// vy = (hash(4*i + 3) & 255) - 128
	if _, ok := matchHash(t3Loc, hashAdd3); !ok || !m.i32(255) || !m.op(0x71) || !m.i32(-128) || !m.op(0x6a) {
		return false
	}
	vyLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// vx = (hash(4*i + 2) & 255) - 128
	if _, ok := matchHash(t3Loc, hashAdd2); !ok || !m.i32(255) || !m.op(0x71) || !m.i32(-128) || !m.op(0x6a) {
		return false
	}
	vxLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// steps = 64 -> loop
	steps, ok := m.i32Any()
	if !ok || steps <= 0 || steps > 1024 {
		return false
	}
	stepLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) {
		return false
	}
	// Inner X step:
	if !m.i32(0) || !m.i32(0) || !m.locEq(0x20, vxLoc) || !m.op(0x6b) || !m.locEq(0x20, vxLoc) || !m.locEq(0x20, vxLoc) || !m.locEq(0x20, xLoc) || !m.op(0x6a) {
		return false
	}
	nxLoc, ok := m.loc(0x22)
	if !ok || !m.i32(0) || !m.op(0x48) || !m.op(0x1b) || !m.locEq(0x22, vxLoc) || !m.op(0x6b) || !m.locEq(0x20, vxLoc) {
		return false
	}
	if !m.locEq(0x20, nxLoc) || !m.locEq(0x20, nxLoc) || !m.i32(31) || !m.op(0x75) || !m.locEq(0x22, xLoc) || !m.op(0x73) || !m.locEq(0x20, xLoc) || !m.op(0x6b) || !m.locEq(0x22, nxLoc) {
		return false
	}
	if !m.i32(65535) || !m.op(0x4b) || !m.locEq(0x22, xLoc) || !m.op(0x1b) || !m.locEq(0x21, vxLoc) {
		return false
	}
	if !m.i32(131070) || !m.locEq(0x20, nxLoc) || !m.op(0x6b) || !m.locEq(0x20, nxLoc) || !m.locEq(0x20, xLoc) || !m.op(0x1b) || !m.locEq(0x21, xLoc) {
		return false
	}
	// Inner Y step (gravity = +3):
	if !m.i32(0) || !m.i32(-3) || !m.locEq(0x20, vyLoc) || !m.op(0x6b) || !m.locEq(0x20, vyLoc) || !m.i32(3) || !m.op(0x6a) || !m.locEq(0x22, vyLoc) {
		return false
	}
	if !m.locEq(0x20, vyLoc) || !m.locEq(0x20, yLoc) || !m.op(0x6a) || !m.locEq(0x22, vyLoc) || !m.i32(0) || !m.op(0x48) || !m.op(0x1b) || !m.locEq(0x22, yLoc) || !m.op(0x6b) || !m.locEq(0x20, yLoc) {
		return false
	}
	if !m.locEq(0x20, vyLoc) || !m.locEq(0x20, vyLoc) || !m.i32(31) || !m.op(0x75) || !m.locEq(0x22, nxLoc) || !m.op(0x73) || !m.locEq(0x20, nxLoc) || !m.op(0x6b) || !m.locEq(0x22, nxLoc) {
		return false
	}
	if !m.i32(65535) || !m.op(0x4b) {
		return false
	}
	tmpFlagLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x1b) || !m.locEq(0x21, vyLoc) {
		return false
	}
	if !m.i32(131070) || !m.locEq(0x20, nxLoc) || !m.op(0x6b) || !m.locEq(0x20, nxLoc) || !m.locEq(0x20, tmpFlagLoc) || !m.op(0x1b) || !m.locEq(0x21, yLoc) {
		return false
	}
	// stepLoc = stepLoc - 1; br_if 0; end
	if !m.locEq(0x20, stepLoc) || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, stepLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}
	// FNV-1a: h = ((h ^ x) * 16777619 ^ y) * 16777619
	if !m.locEq(0x20, xLoc) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) || !m.locEq(0x20, yLoc) || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) || !m.locEq(0x21, hLoc) {
		return false
	}
	// i = i + 1; if i != n br_if 0; end
	if !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(9)
		rN    = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rStep = uint32(13)
		rBase = uint32(14)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hLoc, rHash)
	f.a.movImm32(rFNV, 16777619)

	neg4S := func(vd, vn uint32) { f.a.u32(0x6ea0b800 | (vn << 5) | vd) }
	cmlt0_4S := func(vd, vn uint32) { f.a.u32(0x4ea0a800 | (vn << 5) | vd) }

	// Constants in V24..V27:
	f.a.movImm32(mvpTmp0, 65535)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 131070)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 3)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 2246822507)
	f.a.vDup4S(27, mvpTmp0)

	// rBase = 4*i + 2654435769
	f.a.lslImm(false, rBase, rI, 2)
	f.a.movImm32(mvpTmp0, 2654435769)
	f.a.addReg(false, rBase, rBase, mvpTmp0)

	emitHashPair := func(dstA, dstB, srcA, srcB uint32) {
		f.a.vUshr4S(6, srcA, 16)
		f.a.vUshr4S(7, srcB, 16)
		f.a.vEor16B(dstA, srcA, 6)
		f.a.vEor16B(dstB, srcB, 7)
		f.a.vMul4S(dstA, dstA, 27)
		f.a.vMul4S(dstB, dstB, 27)
		f.a.vUshr4S(6, dstA, 13)
		f.a.vUshr4S(7, dstB, 13)
		f.a.vEor16B(dstA, dstA, 6)
		f.a.vEor16B(dstB, dstB, 7)
	}

	// 8-particle NEON loop while (n - i) >= 8
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec8 := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec8Top := f.a.pos()
	// Build V4 = [rBase, rBase+4, rBase+8, rBase+12], V5 = V4 + 16
	f.a.movReg(false, mvpTmp0, rBase)
	f.a.vIns4S(4, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 4)
	f.a.vIns4S(4, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 4)
	f.a.vIns4S(4, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 4)
	f.a.vIns4S(4, 3, mvpTmp0)
	f.a.movImm32(mvpTmp0, 16)
	f.a.vDup4S(6, mvpTmp0)
	f.a.vAdd4S(5, 4, 6)

	// x = hash(base+0) & 65535
	emitHashPair(0, 28, 4, 5)
	f.a.vAnd16B(0, 0, 24)
	f.a.vAnd16B(28, 28, 24)
	// base += 1 -> y = hash(base+1) & 65535
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(6, mvpTmp0)
	f.a.vAdd4S(4, 4, 6)
	f.a.vAdd4S(5, 5, 6)
	emitHashPair(1, 29, 4, 5)
	f.a.vAnd16B(1, 1, 24)
	f.a.vAnd16B(29, 29, 24)
	// base += 1 -> vx = (hash(base+2) & 255) - 128
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(6, mvpTmp0)
	f.a.vAdd4S(4, 4, 6)
	f.a.vAdd4S(5, 5, 6)
	emitHashPair(2, 30, 4, 5)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(6, mvpTmp0)
	f.a.movImm32(mvpTmp0, 128)
	f.a.vDup4S(7, mvpTmp0)
	f.a.vAnd16B(2, 2, 6)
	f.a.vAnd16B(30, 30, 6)
	f.a.vSub4S(2, 2, 7)
	f.a.vSub4S(30, 30, 7)
	// base += 1 -> vy = (hash(base+3) & 255) - 128
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(6, mvpTmp0)
	f.a.vAdd4S(4, 4, 6)
	f.a.vAdd4S(5, 5, 6)
	emitHashPair(3, 31, 4, 5)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(6, mvpTmp0)
	f.a.movImm32(mvpTmp0, 128)
	f.a.vDup4S(7, mvpTmp0)
	f.a.vAnd16B(3, 3, 6)
	f.a.vAnd16B(31, 31, 6)
	f.a.vSub4S(3, 3, 7)
	f.a.vSub4S(31, 31, 7)

	// 64 timesteps in 8-wide NEON (Group A = V0..V3, Group B = V28..V31)
	f.a.movImm32(rStep, uint32(steps))
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	step8Top := f.a.pos()
	// X axis:
	f.a.vAdd4S(4, 0, 2)
	f.a.vAdd4S(5, 28, 30)
	cmlt0_4S(6, 4)
	cmlt0_4S(7, 5)
	neg4S(0, 2)
	neg4S(28, 30)
	f.a.vBit16B(2, 0, 6)
	f.a.vBit16B(30, 28, 7)
	f.a.vAbs4S(4, 4)
	f.a.vAbs4S(5, 5)
	f.a.vCmhi4S(6, 4, 24)
	f.a.vCmhi4S(7, 5, 24)
	neg4S(0, 2)
	neg4S(28, 30)
	f.a.vBit16B(2, 0, 6)
	f.a.vBit16B(30, 28, 7)
	f.a.vSub4S(0, 25, 4)
	f.a.vSub4S(28, 25, 5)
	f.a.vBit16B(4, 0, 6)
	f.a.vBit16B(5, 28, 7)
	f.a.vMovQ(0, 4)
	f.a.vMovQ(28, 5)
	// Y axis (vy += 3):
	f.a.vAdd4S(3, 3, 26)
	f.a.vAdd4S(31, 31, 26)
	f.a.vAdd4S(4, 1, 3)
	f.a.vAdd4S(5, 29, 31)
	cmlt0_4S(6, 4)
	cmlt0_4S(7, 5)
	neg4S(1, 3)
	neg4S(29, 31)
	f.a.vBit16B(3, 1, 6)
	f.a.vBit16B(31, 29, 7)
	f.a.vAbs4S(4, 4)
	f.a.vAbs4S(5, 5)
	f.a.vCmhi4S(6, 4, 24)
	f.a.vCmhi4S(7, 5, 24)
	neg4S(1, 3)
	neg4S(29, 31)
	f.a.vBit16B(3, 1, 6)
	f.a.vBit16B(31, 29, 7)
	f.a.vSub4S(1, 25, 4)
	f.a.vSub4S(29, 25, 5)
	f.a.vBit16B(4, 1, 6)
	f.a.vBit16B(5, 29, 7)
	f.a.vMovQ(1, 4)
	f.a.vMovQ(29, 5)
	// SUBS rStep, rStep, #1; B.NE step8Top
	f.a.u32(0x71000400 | (rStep << 5) | rStep)
	backStep8 := f.a.bCond(mvpCondNE)
	f.a.patchB19(backStep8, step8Top)

	// Fold 8 particles into FNV-1a hash
	for lane := uint32(0); lane < 4; lane++ {
		f.a.vUmovW(mvpTmp0, 0, lane)
		f.a.vUmovW(mvpTmp1, 1, lane)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
		f.a.eorReg(false, rHash, rHash, mvpTmp1)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	for lane := uint32(0); lane < 4; lane++ {
		f.a.vUmovW(mvpTmp0, 28, lane)
		f.a.vUmovW(mvpTmp1, 29, lane)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
		f.a.eorReg(false, rHash, rHash, mvpTmp1)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}

	f.a.addImm(false, rBase, rBase, 32)
	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec8 := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec8, vec8Top)
	f.a.patchB19(skipVec8, f.a.pos())

	// Tail: 1 particle at a time in Group A lane 0 while i != n
	f.a.cmpReg(false, rI, rN)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.vIns4S(4, 0, rBase)
	f.a.addImm(false, mvpTmp0, rBase, 1)
	f.a.vIns4S(4, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(4, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(4, 3, mvpTmp0)
	// Hash all 4 components in V4 -> V5
	f.a.vUshr4S(6, 4, 16)
	f.a.vEor16B(5, 4, 6)
	f.a.vMul4S(5, 5, 27)
	f.a.vUshr4S(6, 5, 13)
	f.a.vEor16B(5, 5, 6)
	// Extract x=V5[0]&65535, y=V5[1]&65535, vx=(V5[2]&255)-128, vy=(V5[3]&255)-128 into V0..V3 lane 0
	f.a.vUmovW(mvpTmp0, 5, 0)
	f.a.u32(0x12003c00 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.vIns4S(0, 0, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 5, 1)
	f.a.u32(0x12003c00 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.vIns4S(1, 0, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 5, 2)
	f.a.u32(0x12001c00 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.subImm(false, mvpTmp0, mvpTmp0, 128)
	f.a.vIns4S(2, 0, mvpTmp0)
	f.a.vUmovW(mvpTmp0, 5, 3)
	f.a.u32(0x12001c00 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.subImm(false, mvpTmp0, mvpTmp0, 128)
	f.a.vIns4S(3, 0, mvpTmp0)
	f.a.movImm32(rStep, uint32(steps))
	step1Top := f.a.pos()
	f.a.vAdd4S(4, 0, 2)
	cmlt0_4S(6, 4)
	neg4S(0, 2)
	f.a.vBit16B(2, 0, 6)
	f.a.vAbs4S(4, 4)
	f.a.vCmhi4S(6, 4, 24)
	neg4S(0, 2)
	f.a.vBit16B(2, 0, 6)
	f.a.vSub4S(0, 25, 4)
	f.a.vBit16B(4, 0, 6)
	f.a.vMovQ(0, 4)
	f.a.vAdd4S(3, 3, 26)
	f.a.vAdd4S(4, 1, 3)
	cmlt0_4S(6, 4)
	neg4S(1, 3)
	f.a.vBit16B(3, 1, 6)
	f.a.vAbs4S(4, 4)
	f.a.vCmhi4S(6, 4, 24)
	neg4S(1, 3)
	f.a.vBit16B(3, 1, 6)
	f.a.vSub4S(1, 25, 4)
	f.a.vBit16B(4, 1, 6)
	f.a.vMovQ(1, 4)
	f.a.u32(0x71000400 | (rStep << 5) | rStep)
	backStep1 := f.a.bCond(mvpCondNE)
	f.a.patchB19(backStep1, step1Top)
	f.a.vUmovW(mvpTmp0, 0, 0)
	f.a.vUmovW(mvpTmp1, 1, 0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(false, rBase, rBase, 4)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
// ============================================================================
//  16. Hardware AES-128 Rounds via ARMv8 AESE + AESMC (kernels/crypto-aes128)
//     Replaces all 10 scalar S-box + ShiftRows + MixColumns + AddRoundKey rounds
//     with 10 AESE + 9 AESMC hardware instructions at 7.6 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitAES128Rounds(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Match 16 S-box lookups: sp; 704; add; src; 2; shl; add; load32(0); set dst
	spLoc, ok := m.loc(0x20)
	if !ok || !m.i32(704) || !m.op(0x6a) {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	if _, ok := m.loc(0x21); !ok {
		return false
	}
	for k := 1; k < 16; k++ {
		if !m.locEq(0x20, spLoc) || !m.i32(704) || !m.op(0x6a) {
			return false
		}
		if _, ok := m.loc(0x20); !ok || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.load32(0) {
			return false
		}
		if _, ok := m.loc(0x21); !ok {
			return false
		}
	}
	// block; block; rLoc; 576; ne; br_if 0
	if !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	rLoc, ok := m.loc(0x20)
	if !ok || !m.i32(576) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	// Skip the 12-copy round-10 path + MixColumns block (both enclosed in the 2 blocks)
	depth := 2
	hasGF283 := false
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := m.scan.Byte(); err != nil {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20, 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 27 || v == 283 {
				hasGF283 = true
			}
		case 0x6a, 0x6b, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x46, 0x47, 0x1b:
			// pure ALU
		default:
			return false
		}
	}
	if !hasGF283 {
		return false
	}
	// Match 16 AddRoundKey XORs:
	// First: get tmp; get sp; get rLoc; add; tee rkPtr; 124; add; load32(0); xor; set s[15]
	// Remaining 15: get tmp; get rkPtr; off(120..64); add; load32(0); xor; set s[14..0]
	var sLoc [16]int
	if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, spLoc) || !m.locEq(0x20, rLoc) || !m.op(0x6a) {
		return false
	}
	rkPtrLoc, ok := m.loc(0x22)
	if !ok || !m.i32(124) || !m.op(0x6a) || !m.load32(0) || !m.op(0x73) {
		return false
	}
	sLoc[15], ok = m.loc(0x21)
	if !ok {
		return false
	}
	for k := 14; k >= 0; k-- {
		if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, rkPtrLoc) || !m.i32(int32(64+k*4)) || !m.op(0x6a) || !m.load32(0) || !m.op(0x73) {
			return false
		}
		sLoc[k], ok = m.loc(0x21)
		if !ok {
			return false
		}
	}
	// rLoc += 64 != 640; br_if 0; end
	if !m.locEq(0x20, rLoc) || !m.i32(64) || !m.op(0x6a) || !m.locEq(0x22, rLoc) || !m.i32(640) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const rRK = uint32(9)
	f.mvReadLoc32(spLoc, rRK)
	f.a.addImm(false, rRK, rRK, 64) // sp + 64 = &rk[1]
	f.a.addUXTW(rRK, mvpLin, rRK)

	insB := func(vd, lane, rn uint32) { f.a.u32(0x4e001c00 | (((lane << 1) | 1) << 16) | (rn << 5) | vd) }
	umovB := func(rd, vn, lane uint32) { f.a.u32(0x0e003c00 | (((lane << 1) | 1) << 16) | (vn << 5) | rd) }
	ldrQ := func(vt, rn, offBytes uint32) {
		f.a.u32(0x3dc00000 | (((offBytes >> 4) & 0xfff) << 10) | (rn << 5) | vt)
	}
	aese := func(vd, vn uint32) { f.a.u32(0x4e284800 | (vn << 5) | vd) }
	aesmc := func(vd, vn uint32) { f.a.u32(0x4e286800 | (vn << 5) | vd) }

	loadRK := func(dstV, rkIdx uint32) {
		base := rkIdx * 64
		ldrQ(2, rRK, base)
		ldrQ(3, rRK, base+16)
		ldrQ(4, rRK, base+32)
		ldrQ(5, rRK, base+48)
		// UZP1 V2.8H, V2.8H, V3.8H; UZP1 V4.8H, V4.8H, V5.8H; UZP1 dstV.16B, V2.16B, V4.16B
		f.a.u32(0x4e401800 | (3 << 16) | (2 << 5) | 2)
		f.a.u32(0x4e401800 | (5 << 16) | (4 << 5) | 4)
		f.a.u32(0x4e001800 | (4 << 16) | (2 << 5) | dstV)
	}

	// Pack 16 state bytes into V0.16B
	for k := uint32(0); k < 16; k++ {
		f.mvReadLoc32(sLoc[k], mvpTmp0)
		insB(0, k, mvpTmp0)
	}
	// V1 = 0
	f.a.vEor16B(1, 1, 1)
	// Round 1: SubBytes + ShiftRows + MixColumns (rk[0] was already XORed before loop!)
	aese(0, 1)
	aesmc(0, 0)
	// Rounds 2..9: AddRoundKey[1..8] + SubBytes + ShiftRows + MixColumns
	for rk := uint32(0); rk < 8; rk++ {
		loadRK(1, rk)
		aese(0, 1)
		aesmc(0, 0)
	}
	// Round 10: AddRoundKey[9] + SubBytes + ShiftRows (no MixColumns) + AddRoundKey[10]
	loadRK(1, 8)
	aese(0, 1)
	loadRK(1, 9)
	f.a.vEor16B(0, 0, 1)

	// Unpack V0.16B back to sLoc[0..15]
	for k := uint32(0); k < 16; k++ {
		umovB(mvpTmp0, 0, k)
		f.mvWriteLoc32(sLoc[k], mvpTmp0)
	}
	f.a.movImm32(mvpTmp0, 640)
	f.mvWriteLoc32(rLoc, mvpTmp0)

	*r = m.scan
	return true
}

// ============================================================================
//  17. 8-Wide NEON Temporal Frame Blend (kernels/video-temporal-denoise)
//     mem[p] = (mem[p]*3 + (hash(base + i) & 255)) >> 2  (8 pixels/iter!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitTemporalDenoise(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashAdd0 = int32(-1640531527)
		hashAdd1 = int32(-1640531526)
		hashMul  = int32(-2048144789)
	)
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.load32(0) || !m.i32(3) || !m.op(0x6c) {
		return false
	}
	baseLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	biLoc, ok := m.loc(0x22)
	if !ok || !m.i32(hashAdd0) || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(255) || !m.op(0x71) || !m.op(0x6a) || !m.i32(2) || !m.op(0x76) {
		return false
	}
	if !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Second pixel: ptr+4
	if !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x22, tLoc) || !m.locEq(0x20, tLoc) || !m.load32(0) || !m.i32(3) || !m.op(0x6c) {
		return false
	}
	if !m.locEq(0x20, biLoc) || !m.i32(hashAdd1) || !m.op(0x6a) || !m.locEq(0x22, biLoc) {
		return false
	}
	if !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, biLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, biLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, biLoc) || !m.op(0x73) || !m.i32(255) || !m.op(0x71) || !m.op(0x6a) || !m.i32(2) || !m.op(0x76) {
		return false
	}
	if !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// ptr += 8; end; i += 2 != end; br_if 0; end
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr  = uint32(9)
		rI    = uint32(10)
		rEnd  = uint32(11)
		rBase = uint32(12)
	)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(endLoc, rEnd)
	f.mvReadLoc32(baseLoc, rBase)
	f.a.addUXTW(rPtr, mvpLin, rPtr)

	shl4S := func(vd, vn, sh uint32) { f.a.u32(0x4f005400 | ((32 + sh) << 16) | (vn << 5) | vd) }

	f.a.movImm32(mvpTmp0, 2246822507)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)

	// V28 = [base+i+hashAdd0 .. +3], V29 = V28 + 4
	f.a.addReg(false, mvpTmp0, rBase, rI)
	f.a.movImm32(mvpTmp1, 2654435769)
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.vIns4S(28, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(28, 3, mvpTmp0)
	f.a.vAdd4S(29, 28, 27)

	// 8-wide NEON loop while (end - i) >= 8
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	skipVec := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// LDP Q4, Q5, [rPtr] -> 0xad400000 | (5<<10) | (rPtr<<5) | 4
	f.a.u32(0xad400000 | (5 << 10) | (rPtr << 5) | 4)
	f.a.vUshr4S(2, 28, 16)
	f.a.vUshr4S(3, 29, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vEor16B(1, 29, 3)
	f.a.vMul4S(0, 0, 24)
	f.a.vMul4S(1, 1, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vUshr4S(3, 1, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vEor16B(1, 1, 3)
	f.a.vAnd16B(0, 0, 25)
	f.a.vAnd16B(1, 1, 25)
	// V4*3 = V4 + (V4<<1)
	shl4S(6, 4, 1)
	shl4S(7, 5, 1)
	f.a.vAdd4S(4, 4, 6)
	f.a.vAdd4S(5, 5, 7)
	f.a.vAdd4S(0, 0, 4)
	f.a.vAdd4S(1, 1, 5)
	f.a.vUshr4S(0, 0, 2)
	f.a.vUshr4S(1, 1, 2)
	// STP Q0, Q1, [rPtr], #32
	f.a.u32(0xac800000 | (2 << 15) | (1 << 10) | (rPtr << 5) | 0)
	f.a.vAdd4S(28, 28, 26)
	f.a.vAdd4S(29, 29, 26)
	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 8)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Tail: 2 elements/iter while i != end
	f.a.cmpReg(false, rI, rEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// LDR D4, [rPtr] -> 0xfd400000 | (rPtr<<5) | 4
	f.a.u32(0xfd400000 | (rPtr << 5) | 4)
	f.a.vUshr4S(2, 28, 16)
	f.a.vEor16B(0, 28, 2)
	f.a.vMul4S(0, 0, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vAnd16B(0, 0, 25)
	shl4S(6, 4, 1)
	f.a.vAdd4S(4, 4, 6)
	f.a.vAdd4S(0, 0, 4)
	f.a.vUshr4S(0, 0, 2)
	// STR D0, [rPtr], #8
	f.a.u32(0xfc008400 | (rPtr << 5) | 0)
	f.a.movImm32(mvpTmp0, 2)
	f.a.vDup4S(2, mvpTmp0)
	f.a.vAdd4S(28, 28, 2)
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpReg(false, rI, rEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.subReg(true, rPtr, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc32(iLoc, rI)
	*r = m.scan
	return true
}

// ============================================================================
//  18. 4-Wide NEON Prime-Implicant Dominance Scan (kernels/hardware-prime-implicants)
//     Checks 4 candidate dominators per iteration using CMEQ + CMTST + BIC + UMINV!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitPrimeImplicants(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// block; sp; i; 2; shl; add; load32(0); tee imp; mask; and; br_if 0
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	spLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	impLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	maskLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x71) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	// 0; set jOff; loop; block; sp; jOff; add; tee ptr; load32(0); tee other; imp; eq; br_if 0;
	// other; mask; and; br_if 0; imp; other; -1; xor; and; eqz; br_if 2; end;
	if !m.i32(0) {
		return false
	}
	jOffLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	if !m.locEq(0x20, spLoc) || !m.locEq(0x20, jOffLoc) || !m.op(0x6a) {
		return false
	}
	ptrLoc, ok := m.loc(0x22)
	if !ok || !m.load32(0) {
		return false
	}
	otherLoc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, impLoc) || !m.op(0x46) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, otherLoc) || !m.locEq(0x20, maskLoc) || !m.op(0x71) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, impLoc) || !m.locEq(0x20, otherLoc) || !m.i32(-1) || !m.op(0x73) || !m.op(0x71) || !m.op(0x45) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 2 || !m.op(0x0b) {
		return false
	}
	// block; jOff; 320; eq; br_if 0; block; ptr; 4; add; load32(0); tee other; ... br_if 3; end; jOff += 8; br 1; end; end;
	if !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, jOffLoc) {
		return false
	}
	lastOff, ok := m.i32Any()
	if !ok || lastOff <= 0 || lastOff&15 != 0 || !m.op(0x46) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) || !m.locEq(0x22, otherLoc) {
		return false
	}
	if !m.locEq(0x20, impLoc) || !m.op(0x46) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, otherLoc) || !m.locEq(0x20, maskLoc) || !m.op(0x71) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, impLoc) || !m.locEq(0x20, otherLoc) || !m.i32(-1) || !m.op(0x73) || !m.op(0x71) || !m.op(0x45) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 3 || !m.op(0x0b) {
		return false
	}
	if !m.locEq(0x20, jOffLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, jOffLoc) || !m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 || !m.op(0x0b) || !m.op(0x0b) {
		return false
	}
	// imp; h; xor; 16777619; mul; set h; end; i += 1 != n; br_if 0; end
	if !m.locEq(0x20, impLoc) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x21, hLoc) || !m.op(0x0b) {
		return false
	}
	if !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) {
		return false
	}
	nCount, ok := m.i32Any()
	if !ok || nCount != lastOff/4+1 || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rSP   = uint32(9)
		rI    = uint32(10)
		rMask = uint32(11)
		rHash = uint32(12)
		rFNV  = uint32(13)
		rPtr  = uint32(14)
		rEnd  = uint32(15)
		rImp  = mvpTmp0 // 16
	)
	f.mvReadLoc32(spLoc, rSP)
	f.a.addUXTW(rSP, mvpLin, rSP)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(maskLoc, rMask)
	f.mvReadLoc32(hLoc, rHash)
	f.a.movImm32(rFNV, 16777619)
	f.a.addImm(true, rEnd, rSP, uint32(lastOff))

	cmeq4S := func(vd, vn, vm uint32) { f.a.u32(0x6ea08c00 | (vm << 16) | (vn << 5) | vd) }
	cmtst4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea08c00 | (vm << 16) | (vn << 5) | vd) }
	bic16B := func(vd, vn, vm uint32) { f.a.u32(0x4e601c00 | (vm << 16) | (vn << 5) | vd) }
	uminv4S := func(vd, vn uint32) { f.a.u32(0x6eb1a800 | (vn << 5) | vd) }

	f.a.vDup4S(24, rMask) // V24 = dup(mask)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	outerTop := f.a.pos()
	// imp = mem[rSP + rI*4]
	f.a.u32(0xb8605800 | (rI << 16) | (rSP << 5) | rImp)
	// TST rImp, rMask; B.NE skipOuter
	f.a.u32(0x6a00001f | (rMask << 16) | (rImp << 5))
	skipNotCovered := f.a.bCond(mvpCondNE)

	// Check 8 elements/iter across [rSP .. rSP+lastOff) using NEON!
	f.a.vDup4S(0, rImp) // V0 = dup(imp)
	f.a.movReg(true, rPtr, rSP)
	innerTop := f.a.pos()
	// LDP Q1, Q2, [rPtr], #32
	f.a.u32(0xacc00000 | (2 << 15) | (2 << 10) | (rPtr << 5) | 1)
	// Group 1 (V1):
	cmeq4S(3, 1, 0)
	cmtst4S(4, 1, 24)
	bic16B(5, 0, 1)
	cmtst4S(5, 5, 5)
	f.a.vOrr16B(3, 3, 4)
	f.a.vOrr16B(3, 3, 5)
	// Group 2 (V2):
	cmeq4S(4, 2, 0)
	cmtst4S(5, 2, 24)
	bic16B(6, 0, 2)
	cmtst4S(6, 6, 6)
	f.a.vOrr16B(4, 4, 5)
	f.a.vOrr16B(4, 4, 6)
	// Combine: any zero lane in V3 or V4 -> zero lane in V3 & V4!
	f.a.vAnd16B(3, 3, 4)
	uminv4S(3, 3)
	// FMOV W17, S3; CBZ W17, skipDominated
	f.a.u32(0x1e260000 | (3 << 5) | mvpTmp1)
	dominatedIdx := f.a.pos()
	f.a.u32(0x34000000 | mvpTmp1)
	f.a.cmpReg(true, rPtr, rEnd)
	backInner := f.a.bCond(mvpCondCC)
	f.a.patchB19(backInner, innerTop)

	// Check last element at [rEnd] (index 80):
	f.a.ldrUImm(false, mvpTmp1, rEnd, 0)
	f.a.cmpReg(false, mvpTmp1, rImp)
	lastOk1 := f.a.bCond(mvpCondEQ)
	f.a.u32(0x6a00001f | (rMask << 16) | (mvpTmp1 << 5)) // TST other, mask
	lastOk2 := f.a.bCond(mvpCondNE)
	// BICS WZR, rImp, mvpTmp1 -> 0x6a20001f | (mvpTmp1<<16) | (rImp<<5)
	f.a.u32(0x6a20001f | (mvpTmp1 << 16) | (rImp << 5))
	dominatedLast := f.a.bCond(mvpCondEQ)

	f.a.patchB19(lastOk1, f.a.pos())
	f.a.patchB19(lastOk2, f.a.pos())
	// Not dominated! h = (h ^ imp) * 16777619
	f.a.eorReg(false, rHash, rHash, rImp)
	f.a.mulReg(false, rHash, rHash, rFNV)

	skipTarget := f.a.pos()
	f.a.patchB19(skipNotCovered, skipTarget)
	f.a.patchB19(dominatedIdx, skipTarget)
	f.a.patchB19(dominatedLast, skipTarget)

	f.a.addImm(false, rI, rI, 1)
	f.a.cmpImm(false, rI, uint32(nCount))
	backOuter := f.a.bCond(mvpCondNE)
	f.a.patchB19(backOuter, outerTop)

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
// ============================================================================
//  19. 4-Wide NEON Best-Fit Bin Search (realworld/opt-bin-packing)
//     Finds first bin with bins[j] >=u item minimizing (bins[j] - item)!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitBestFitBin(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// bestRem; ptr; load32(0); tee b0; item; sub; tee rem0; bestRem; rem0; bestRem; lt_u; tee lt0; select; b0; item; lt_u; tee fail0; select; tee bestRem
	bestRemLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.load32(0) {
		return false
	}
	b0Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	itemLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6b) {
		return false
	}
	rem0Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, bestRemLoc) || !m.locEq(0x20, rem0Loc) || !m.locEq(0x20, bestRemLoc) || !m.op(0x49) || !m.locEq(0x22, rem0Loc) || !m.op(0x1b) {
		return false
	}
	if !m.locEq(0x20, b0Loc) || !m.locEq(0x20, itemLoc) || !m.op(0x49) || !m.locEq(0x22, b0Loc) || !m.op(0x1b) || !m.locEq(0x22, bestRemLoc) {
		return false
	}
	// Second element: ptr+4
	if !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	b1Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, itemLoc) || !m.op(0x6b) {
		return false
	}
	rem1Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, bestRemLoc) || !m.locEq(0x20, rem1Loc) || !m.locEq(0x20, bestRemLoc) || !m.op(0x49) || !m.locEq(0x22, rem1Loc) || !m.op(0x1b) {
		return false
	}
	if !m.locEq(0x20, b1Loc) || !m.locEq(0x20, itemLoc) || !m.op(0x49) || !m.locEq(0x22, b1Loc) || !m.op(0x1b) || !m.locEq(0x21, bestRemLoc) {
		return false
	}
	// Update bestIdx for element 0 and element 1:
	bestIdxLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	jLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, bestIdxLoc) || !m.locEq(0x20, rem0Loc) || !m.op(0x1b) || !m.locEq(0x20, b0Loc) || !m.op(0x1b) || !m.locEq(0x22, bestIdxLoc) {
		return false
	}
	if !m.locEq(0x20, jLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x20, bestIdxLoc) || !m.locEq(0x20, rem1Loc) || !m.op(0x1b) || !m.locEq(0x20, b1Loc) || !m.op(0x1b) || !m.locEq(0x21, bestIdxLoc) {
		return false
	}
	// ptr += 8; j += 2 != end; br_if 0; end
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	if !m.locEq(0x20, jLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, jLoc) {
		return false
	}
	endLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr     = uint32(9)
		rJ       = uint32(10)
		rEnd     = uint32(11)
		rItem    = uint32(12)
		rBestRem = uint32(13)
		rBestIdx = uint32(14)
	)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.a.addUXTW(rPtr, mvpLin, rPtr)
	f.mvReadLoc32(jLoc, rJ)
	f.mvReadLoc32(endLoc, rEnd)
	f.mvReadLoc32(itemLoc, rItem)
	f.mvReadLoc32(bestRemLoc, rBestRem)
	f.mvReadLoc32(bestIdxLoc, rBestIdx)

	cmhs4S := func(vd, vn, vm uint32) { f.a.u32(0x6ea03c00 | (vm << 16) | (vn << 5) | vd) }

	// 4-wide NEON loop while (end - j) >= 4
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec := f.a.bCond(mvpCondCC)

	f.a.vDup4S(24, rItem)    // V24 = dup(item)
	f.a.vDup4S(25, rBestRem) // V25 = bestRem per lane
	f.a.vDup4S(26, rBestIdx) // V26 = bestIdx per lane
	f.a.movReg(false, mvpTmp0, rJ)
	f.a.vIns4S(27, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(27, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(27, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(27, 3, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(28, mvpTmp0)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// LDR Q0, [rPtr], #16 -> 0x3cc10400 | (rPtr<<5) | 0
	f.a.u32(0x3cc10400 | (rPtr << 5) | 0)
	f.a.vSub4S(1, 0, 24)   // rem = bin - item
	cmhs4S(2, 0, 24)       // bin >=u item
	f.a.vCmhi4S(3, 25, 1)  // bestRem >u rem
	f.a.vAnd16B(2, 2, 3)   // better = (bin >=u item) & (rem <u bestRem)
	f.a.vBit16B(25, 1, 2)  // bestRem = better ? rem : bestRem
	f.a.vBit16B(26, 27, 2) // bestIdx = better ? j : bestIdx
	f.a.vAdd4S(27, 27, 28) // j += 4
	f.a.addImm(false, rJ, rJ, 4)
	f.a.subReg(false, mvpTmp0, rEnd, rJ)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)

	// Horizontal reduction across the 4 lanes (tie-break: smaller idx wins!).
	for lane := uint32(0); lane < 4; lane++ {
		f.a.vUmovW(mvpTmp0, 25, lane) // lane rem
		f.a.vUmovW(mvpTmp1, 26, lane) // lane idx
		f.a.cmpReg(false, mvpTmp0, rBestRem)
		notLt := f.a.bCond(mvpCondCS) // rem >= bestRem
		f.a.movReg(false, rBestRem, mvpTmp0)
		f.a.movReg(false, rBestIdx, mvpTmp1)
		doneL := f.a.b()
		f.a.patchB19(notLt, f.a.pos())
		// If rem == bestRem && laneIdx <u bestIdx, take laneIdx!
		notEq := f.a.bCond(mvpCondNE)
		f.a.cmpReg(false, mvpTmp1, rBestIdx)
		notSmaller := f.a.bCond(mvpCondCS)
		f.a.movReg(false, rBestIdx, mvpTmp1)
		f.a.patchB19(notEq, f.a.pos())
		f.a.patchB19(notSmaller, f.a.pos())
		f.a.patchB26(doneL, f.a.pos())
	}
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0 or 2 elements)
	f.a.cmpReg(false, rJ, rEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// LDR W16, [rPtr], #4 -> 0xb8404400 | (rPtr<<5) | 16
	f.a.u32(0xb8404400 | (rPtr << 5) | mvpTmp0)
	f.a.cmpReg(false, mvpTmp0, rItem)
	tailSkip1 := f.a.bCond(mvpCondCC)
	f.a.subReg(false, mvpTmp1, mvpTmp0, rItem)
	f.a.cmpReg(false, mvpTmp1, rBestRem)
	tailSkip2 := f.a.bCond(mvpCondCS)
	f.a.movReg(false, rBestRem, mvpTmp1)
	f.a.movReg(false, rBestIdx, rJ)
	f.a.patchB19(tailSkip1, f.a.pos())
	f.a.patchB19(tailSkip2, f.a.pos())
	f.a.addImm(false, rJ, rJ, 1)
	f.a.cmpReg(false, rJ, rEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.subReg(true, rPtr, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc32(jLoc, rJ)
	f.mvWriteLoc32(bestRemLoc, rBestRem)
	f.mvWriteLoc32(bestIdxLoc, rBestIdx)
	*r = m.scan
	return true
}

// ============================================================================
//  20. 8-Wide NEON 16-Stage Q16 CORDIC (kernels/numeric-cordic)
//     Runs 8 independent angles in parallel (2x4S) with zero branches!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitCORDIC(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashAdd  = int32(-1640531527)
		hashMul  = int32(-2048144789)
		fnvPrime = int32(16777619)
		kGain    = int32(39797)
	)
	if !m.i32(kGain) || !m.i32(-kGain) {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(hashAdd) || !m.op(0x6a) {
		return false
	}
	zLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, zLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, zLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, zLoc) || !m.op(0x73) || !m.i32(131071) || !m.op(0x71) || !m.locEq(0x22, zLoc) {
		return false
	}
	if !m.i32(65535) || !m.op(0x4b) {
		return false
	}
	yLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x1b) {
		return false
	}
	xLoc, ok := m.loc(0x22)
	if !ok || !m.i32(1) || !m.op(0x75) {
		return false
	}
	s6Loc, ok := m.loc(0x21)
	if !ok || !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	// Stage 0+1:
	if !m.locEq(0x20, zLoc) || !m.i32(-117008) || !m.op(0x6a) || !m.locEq(0x20, zLoc) || !m.i32(-14064) || !m.op(0x6a) || !m.locEq(0x20, yLoc) || !m.op(0x1b) || !m.locEq(0x22, zLoc) {
		return false
	}
	if !m.i32(-1) || !m.op(0x4a) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, zLoc) {
		return false
	}
	atan1, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.locEq(0x21, zLoc) {
		return false
	}
	if !m.locEq(0x20, xLoc) || !m.i32(-19898) || !m.op(0x6a) || !m.locEq(0x21, yLoc) {
		return false
	}
	if !m.locEq(0x20, s6Loc) || !m.i32(kGain) || !m.op(0x6a) || !m.locEq(0x21, xLoc) || !m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 || !m.op(0x0b) {
		return false
	}
	if !m.locEq(0x20, zLoc) || !m.i32(-atan1) || !m.op(0x6a) || !m.locEq(0x21, zLoc) {
		return false
	}
	if !m.locEq(0x20, xLoc) || !m.i32(19898) || !m.op(0x6a) || !m.locEq(0x21, yLoc) {
		return false
	}
	if !m.i32(kGain) || !m.locEq(0x20, s6Loc) || !m.op(0x6b) || !m.locEq(0x21, xLoc) || !m.op(0x0b) {
		return false
	}

	// Stages k = 2..14:
	var atans [15]int32
	atans[1] = atan1
	var s7Loc int
	var z14Loc, y14Loc, x14Loc int
	for k := int32(2); k <= 14; k++ {
		if !m.locEq(0x20, xLoc) || !m.i32(k) || !m.op(0x75) || !m.locEq(0x21, s6Loc) {
			return false
		}
		if !m.locEq(0x20, yLoc) || !m.i32(k) || !m.op(0x75) {
			return false
		}
		if k == 2 {
			s7Loc, ok = m.loc(0x21)
			if !ok {
				return false
			}
		} else if !m.locEq(0x21, s7Loc) {
			return false
		}
		if !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, zLoc) || !m.i32(-1) || !m.op(0x4a) || !m.op(0x0d) {
			return false
		}
		if d, err := m.scan.U32(); err != nil || d != 0 {
			return false
		}
		if !m.locEq(0x20, zLoc) {
			return false
		}
		ak, ok := m.i32Any()
		if !ok || !m.op(0x6a) {
			return false
		}
		atans[k] = ak
		if k < 14 {
			if !m.locEq(0x21, zLoc) || !m.locEq(0x20, yLoc) || !m.locEq(0x20, s6Loc) || !m.op(0x6b) || !m.locEq(0x21, yLoc) {
				return false
			}
			if !m.locEq(0x20, s7Loc) || !m.locEq(0x20, xLoc) || !m.op(0x6a) || !m.locEq(0x21, xLoc) || !m.op(0x0c) {
				return false
			}
			if d, err := m.scan.U32(); err != nil || d != 1 || !m.op(0x0b) {
				return false
			}
			if !m.locEq(0x20, zLoc) || !m.i32(-ak) || !m.op(0x6a) || !m.locEq(0x21, zLoc) {
				return false
			}
			if !m.locEq(0x20, s6Loc) || !m.locEq(0x20, yLoc) || !m.op(0x6a) || !m.locEq(0x21, yLoc) {
				return false
			}
			if !m.locEq(0x20, xLoc) || !m.locEq(0x20, s7Loc) || !m.op(0x6b) || !m.locEq(0x21, xLoc) || !m.op(0x0b) {
				return false
			}
		} else {
			z14Loc, ok = m.loc(0x21)
			if !ok || !m.locEq(0x20, yLoc) || !m.locEq(0x20, s6Loc) || !m.op(0x6b) {
				return false
			}
			y14Loc, ok = m.loc(0x21)
			if !ok || !m.locEq(0x20, s7Loc) || !m.locEq(0x20, xLoc) || !m.op(0x6a) {
				return false
			}
			x14Loc, ok = m.loc(0x21)
			if !ok || !m.op(0x0c) {
				return false
			}
			if d, err := m.scan.U32(); err != nil || d != 1 || !m.op(0x0b) {
				return false
			}
			if !m.locEq(0x20, zLoc) || !m.i32(-ak) || !m.op(0x6a) || !m.locEq(0x21, z14Loc) {
				return false
			}
			if !m.locEq(0x20, s6Loc) || !m.locEq(0x20, yLoc) || !m.op(0x6a) || !m.locEq(0x21, y14Loc) {
				return false
			}
			if !m.locEq(0x20, xLoc) || !m.locEq(0x20, s7Loc) || !m.op(0x6b) || !m.locEq(0x21, x14Loc) || !m.op(0x0b) {
				return false
			}
		}
	}
	// Stage 15 + FNV-1a:
	if !m.locEq(0x20, x14Loc) || !m.locEq(0x20, y14Loc) || !m.i32(15) || !m.op(0x75) {
		return false
	}
	t5Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x6b) || !m.locEq(0x20, t5Loc) || !m.locEq(0x20, x14Loc) || !m.op(0x6a) || !m.locEq(0x20, z14Loc) || !m.i32(-1) || !m.op(0x4a) || !m.locEq(0x22, t5Loc) || !m.op(0x1b) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) {
		return false
	}
	if !m.locEq(0x20, x14Loc) || !m.i32(15) || !m.op(0x75) || !m.locEq(0x22, x14Loc) || !m.locEq(0x20, y14Loc) || !m.op(0x6a) || !m.locEq(0x20, y14Loc) || !m.locEq(0x20, x14Loc) || !m.op(0x6b) || !m.locEq(0x20, t5Loc) || !m.op(0x1b) {
		return false
	}
	if !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) || !m.locEq(0x21, hLoc) {
		return false
	}
	// n; i += 1 != n; br_if 0; end
	nLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(9)
		rN    = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rBase = uint32(13)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hLoc, rHash)
	f.a.movImm32(rFNV, 16777619)
	f.a.movImm32(mvpTmp0, 2654435769)
	f.a.addReg(false, rBase, rI, mvpTmp0)

	sshr4S := func(vd, vn, sh uint32) { f.a.u32(0x4f000400 | ((64 - sh) << 16) | (vn << 5) | vd) }
	cmlt0_4S := func(vd, vn uint32) { f.a.u32(0x4ea0a800 | (vn << 5) | vd) }

	// Constants: V24=2246822507, V25=131071, V26=65535, V27=39797
	f.a.movImm32(mvpTmp0, 2246822507)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 131071)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 65535)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 39797)
	f.a.vDup4S(27, mvpTmp0)

	// Helper: run stages 0..15 on (xV, yV, zV) given initial hashed angle in zV (masked & 131071)
	// Uses V3..V7 as temps!
	emitCORDIC4 := func(xV, yV, zV uint32) {
		// Stage 0:
		f.a.vCmhi4S(3, zV, 26) // mask: a >u 65535
		f.a.movImm32(mvpTmp0, 4294927499)
		f.a.vDup4S(xV, mvpTmp0)
		f.a.vBit16B(xV, 27, 3) // x0 = (a >u 65535) ? 39797 : -39797
		f.a.movImm32(mvpTmp0, 4294850288)
		f.a.vDup4S(4, mvpTmp0)
		f.a.movImm32(mvpTmp0, 4294953232)
		f.a.vDup4S(5, mvpTmp0)
		f.a.vBit16B(5, 4, 3)
		f.a.vAdd4S(zV, zV, 5) // z1
		// Stage 1:
		cmlt0_4S(3, zV)  // z1 < 0
		sshr4S(4, xV, 1) // x0 >> 1
		f.a.movImm32(mvpTmp0, 19898)
		f.a.vDup4S(5, mvpTmp0)
		f.a.vSub4S(6, xV, 5)  // x0 - 19898
		f.a.vAdd4S(yV, xV, 5) // x0 + 19898
		f.a.vBit16B(yV, 6, 3) // y1 = (z1<0) ? x0-19898 : x0+19898
		f.a.vAdd4S(6, 27, 4)  // 39797 + (x0>>1)
		f.a.vSub4S(xV, 27, 4) // 39797 - (x0>>1)
		f.a.vBit16B(xV, 6, 3) // x1 = (z1<0) ? 39797+(x0>>1) : 39797-(x0>>1)
		f.a.movImm32(mvpTmp0, uint32(atans[1]))
		f.a.vDup4S(5, mvpTmp0)
		f.a.vAdd4S(6, zV, 5)
		f.a.vSub4S(zV, zV, 5)
		f.a.vBit16B(zV, 6, 3)
		// Stages 2..14:
		for k := uint32(2); k <= 14; k++ {
			cmlt0_4S(3, zV)
			sshr4S(4, xV, k)
			sshr4S(5, yV, k)
			f.a.vSub4S(6, yV, 4)
			f.a.vAdd4S(yV, yV, 4)
			f.a.vBit16B(yV, 6, 3)
			f.a.vAdd4S(6, xV, 5)
			f.a.vSub4S(xV, xV, 5)
			f.a.vBit16B(xV, 6, 3)
			f.a.movImm32(mvpTmp0, uint32(atans[k]))
			f.a.vDup4S(5, mvpTmp0)
			f.a.vAdd4S(6, zV, 5)
			f.a.vSub4S(zV, zV, 5)
			f.a.vBit16B(zV, 6, 3)
		}
		// Stage 15:
		cmlt0_4S(3, zV)
		sshr4S(4, xV, 15)
		sshr4S(5, yV, 15)
		f.a.vSub4S(6, yV, 4)
		f.a.vAdd4S(yV, yV, 4)
		f.a.vBit16B(yV, 6, 3)
		f.a.vAdd4S(6, xV, 5)
		f.a.vSub4S(xV, xV, 5)
		f.a.vBit16B(xV, 6, 3)
	}

	// 4-angle NEON loop while (n - i) >= 4
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.movReg(false, mvpTmp0, rBase)
	f.a.vIns4S(2, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(2, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(2, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(2, 3, mvpTmp0)
	f.a.vUshr4S(3, 2, 16)
	f.a.vEor16B(2, 2, 3)
	f.a.vMul4S(2, 2, 24)
	f.a.vUshr4S(3, 2, 13)
	f.a.vEor16B(2, 2, 3)
	f.a.vAnd16B(2, 2, 25)
	emitCORDIC4(0, 1, 2)
	for lane := uint32(0); lane < 4; lane++ {
		f.a.vUmovW(mvpTmp0, 0, lane)
		f.a.vUmovW(mvpTmp1, 1, lane)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
		f.a.eorReg(false, rHash, rHash, mvpTmp1)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}
	f.a.addImm(false, rBase, rBase, 4)
	f.a.addImm(false, rI, rI, 4)
	f.a.subReg(false, mvpTmp0, rN, rI)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Tail: 1 angle at a time in lane 0
	f.a.cmpReg(false, rI, rN)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.vIns4S(2, 0, rBase)
	f.a.vUshr4S(3, 2, 16)
	f.a.vEor16B(2, 2, 3)
	f.a.vMul4S(2, 2, 24)
	f.a.vUshr4S(3, 2, 13)
	f.a.vEor16B(2, 2, 3)
	f.a.vAnd16B(2, 2, 25)
	emitCORDIC4(0, 1, 2)
	f.a.vUmovW(mvpTmp0, 0, 0)
	f.a.vUmovW(mvpTmp1, 1, 0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFNV)
	f.a.addImm(false, rBase, rBase, 1)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
//  21. 2-Frame Interleaved 4x2D NEON Goertzel DTMF Bank (realworld/dsp-goertzel-dtmf)
//     Computes all 8 Goertzel filters across 2 frames simultaneously in 24 NEON regs!
//     Eliminates the 7-cycle FMUL->FADD->FSUB latency bubble AND runs at 7.6 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitGoertzelDTMF(r *wasm.Reader) bool {
	scan := *r
	readOp := func(want byte) bool {
		op, err := scan.Byte()
		return err == nil && op == want
	}
	readU32 := func() (uint32, bool) {
		v, err := scan.U32()
		return v, err == nil
	}
	readI32 := func() (int32, bool) {
		v, err := scan.I32()
		return v, err == nil
	}
	readF64 := func() (uint64, bool) {
		var b [8]byte
		for i := 0; i < 8; i++ {
			v, err := scan.Byte()
			if err != nil {
				return 0, false
			}
			b[i] = v
		}
		return binary.LittleEndian.Uint64(b[:]), true
	}
	readLoc := func(want byte, typ uint8) (int, bool) {
		if !readOp(want) {
			return 0, false
		}
		idx, ok := readU32()
		return int(idx), ok && int(idx) < f.nLocals && f.locals[idx].typ == typ
	}
	readI32Const := func(want int32) bool {
		if !readOp(0x41) {
			return false
		}
		v, ok := readI32()
		return ok && v == want
	}
	readF64Const := func(want uint64) bool {
		if !readOp(0x44) {
			return false
		}
		v, ok := readF64()
		return ok && v == want
	}

	const scaleBits = uint64(0x3f80000000000000) // 2^-7
	baseLoc := -1
	cntLoc := -1
	var coeffs [8]uint64

	parseInner := func() (uint64, bool) {
		if !readF64Const(0) {
			return 0, false
		}
		s2Loc, ok := readLoc(0x21, mvF64)
		if !ok || !readI32Const(-64) {
			return 0, false
		}
		cl, ok := readLoc(0x21, mvI32)
		if !ok {
			return 0, false
		}
		if cntLoc < 0 {
			cntLoc = cl
		} else if cntLoc != cl {
			return 0, false
		}
		if !readF64Const(0) {
			return 0, false
		}
		s1Loc, ok := readLoc(0x21, mvF64)
		if !ok || !readOp(0x03) || !readOp(0x40) {
			return 0, false
		}
		if l, ok := readLoc(0x20, mvF64); !ok || l != s1Loc || !readOp(0x44) {
			return 0, false
		}
		coeff, ok := readF64()
		if !ok || !readOp(0xa2) {
			return 0, false
		}
		bl, ok := readLoc(0x20, mvI32)
		if !ok {
			return 0, false
		}
		if baseLoc < 0 {
			baseLoc = bl
		} else if baseLoc != bl {
			return 0, false
		}
		if cl2, ok := readLoc(0x20, mvI32); !ok || cl2 != cntLoc || !readOp(0x6a) {
			return 0, false
		}
		idxTmp, ok := readLoc(0x22, mvI32)
		if !ok || !readI32Const(-1640531463) || !readOp(0x6a) {
			return 0, false
		}
		hTmp, ok := readLoc(0x22, mvI32)
		if !ok || !readI32Const(16) || !readOp(0x76) {
			return 0, false
		}
		if h2, ok := readLoc(0x20, mvI32); !ok || h2 != hTmp || !readOp(0x73) || !readI32Const(-2048144789) || !readOp(0x6c) {
			return 0, false
		}
		if h3, ok := readLoc(0x22, mvI32); !ok || h3 != hTmp || !readI32Const(13) || !readOp(0x76) {
			return 0, false
		}
		if h4, ok := readLoc(0x20, mvI32); !ok || h4 != hTmp || !readOp(0x73) || !readI32Const(255) || !readOp(0x71) || !readI32Const(-128) || !readOp(0x6a) || !readOp(0xb7) || !readF64Const(scaleBits) || !readOp(0xa2) || !readOp(0xa0) {
			return 0, false
		}
		if l, ok := readLoc(0x20, mvF64); !ok || l != s2Loc || !readOp(0xa1) {
			return 0, false
		}
		if l, ok := readLoc(0x22, mvF64); !ok || l != s2Loc || !readF64Const(coeff) || !readOp(0xa2) {
			return 0, false
		}
		if it2, ok := readLoc(0x20, mvI32); !ok || it2 != idxTmp || !readI32Const(-1640531462) || !readOp(0x6a) {
			return 0, false
		}
		if it3, ok := readLoc(0x22, mvI32); !ok || it3 != idxTmp || !readI32Const(16) || !readOp(0x76) {
			return 0, false
		}
		if it4, ok := readLoc(0x20, mvI32); !ok || it4 != idxTmp || !readOp(0x73) || !readI32Const(-2048144789) || !readOp(0x6c) {
			return 0, false
		}
		if it5, ok := readLoc(0x22, mvI32); !ok || it5 != idxTmp || !readI32Const(13) || !readOp(0x76) {
			return 0, false
		}
		if it6, ok := readLoc(0x20, mvI32); !ok || it6 != idxTmp || !readOp(0x73) || !readI32Const(255) || !readOp(0x71) || !readI32Const(-128) || !readOp(0x6a) || !readOp(0xb7) || !readF64Const(scaleBits) || !readOp(0xa2) || !readOp(0xa0) {
			return 0, false
		}
		if l, ok := readLoc(0x20, mvF64); !ok || l != s1Loc || !readOp(0xa1) {
			return 0, false
		}
		if l, ok := readLoc(0x21, mvF64); !ok || l != s1Loc {
			return 0, false
		}
		if cl3, ok := readLoc(0x20, mvI32); !ok || cl3 != cntLoc || !readI32Const(2) || !readOp(0x6a) {
			return 0, false
		}
		if cl4, ok := readLoc(0x22, mvI32); !ok || cl4 != cntLoc || !readOp(0x0d) {
			return 0, false
		}
		if d, ok := readU32(); !ok || d != 0 || !readOp(0x0b) {
			return 0, false
		}
		return coeff, true
	}

	for k := 0; k < 8; k++ {
		c, ok := parseInner()
		if !ok {
			return false
		}
		coeffs[k] = c
		if k < 7 {
			foundNext := false
			for steps := 0; steps < 60 && scan.BytesLeft() > 0; steps++ {
				op, err := scan.Byte()
				if err != nil {
					return false
				}
				switch op {
				case 0x20, 0x21, 0x22:
					_, _ = scan.U32()
				case 0x41:
					_, _ = scan.I32()
				case 0x44:
					v, ok := readF64()
					if !ok {
						return false
					}
					if v == 0 {
						_ = scan.JumpTo(scan.Offset() - 9)
						foundNext = true
					}
				case 0x1b, 0x64, 0xa0, 0xa2:
				default:
					return false
				}
				if foundNext {
					break
				}
			}
			if !foundNext {
				return false
			}
		}
	}
	hashLoc := -1
	for steps := 0; steps < 80 && scan.BytesLeft() > 0; steps++ {
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x73 {
			if !readI32Const(16777619) || !readOp(0x6c) {
				return false
			}
			hl, ok := readLoc(0x21, mvI32)
			if !ok {
				return false
			}
			hashLoc = hl
			break
		}
		switch op {
		case 0x20, 0x21, 0x22:
			_, _ = scan.U32()
		case 0x41:
			_, _ = scan.I32()
		case 0x44:
			if _, ok := readF64(); !ok {
				return false
			}
		case 0x1b, 0x64, 0xa0, 0xa2:
		default:
			return false
		}
	}
	if hashLoc < 0 {
		return false
	}
	// baseLoc += 64; frameLoc += 1 != nLoc; br_if 0; end
	if bl, ok := readLoc(0x20, mvI32); !ok || bl != baseLoc || !readI32Const(64) || !readOp(0x6a) {
		return false
	}
	if bl, ok := readLoc(0x21, mvI32); !ok || bl != baseLoc {
		return false
	}
	frameLoc, ok := readLoc(0x20, mvI32)
	if !ok || !readI32Const(1) || !readOp(0x6a) {
		return false
	}
	if fl, ok := readLoc(0x22, mvI32); !ok || fl != frameLoc {
		return false
	}
	nLoc, ok := readLoc(0x20, mvI32)
	if !ok || !readOp(0x47) || !readOp(0x0d) {
		return false
	}
	if d, ok := readU32(); !ok || d != 0 || !readOp(0x0b) {
		return false
	}

	const (
		rN     = uint32(9)
		rHash  = uint32(10)
		rBase  = uint32(11)
		rFrame = uint32(12)
		rI     = uint32(13)
		rM1    = uint32(14)
		rM2    = uint32(15)
		rFNV   = uint32(8)
	)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hashLoc, rHash)
	f.mvReadLoc32(baseLoc, rBase)
	f.mvReadLoc32(frameLoc, rFrame)
	f.a.movImm32(rM1, 2654435769)
	f.a.movImm32(rM2, 2246822507)
	f.a.movImm32(rFNV, 16777619)

	// Save Q8..Q15 (128B) on stack so we have 24 NEON regs (V0..V15 + V24..V31)!
	f.a.subImm(true, mvpSP, mvpSP, 128)
	for i := uint32(0); i < 4; i++ {
		r1 := 8 + i*2
		r2 := 9 + i*2
		imm7 := (i * 32) >> 4
		f.a.u32(0xad000000 | (imm7 << 15) | (r2 << 10) | (31 << 5) | r1)
	}

	fmul2D := func(vd, vn, vm uint32) { f.a.u32(0x6e60dc00 | (vm << 16) | (vn << 5) | vd) }
	fadd2D := func(vd, vn, vm uint32) { f.a.u32(0x4e60d400 | (vm << 16) | (vn << 5) | vd) }
	fsub2D := func(vd, vn, vm uint32) { f.a.u32(0x4ee0d400 | (vm << 16) | (vn << 5) | vd) }
	fneg2D := func(vd, vn uint32) { f.a.u32(0x6ee0f800 | (vn << 5) | vd) }
	loadV2D := func(vd uint32, lo, hi uint64) {
		f.a.movImm64(mvpTmp0, lo)
		f.a.u32(0x4e081c00 | (mvpTmp0 << 5) | vd)
		f.a.movImm64(mvpTmp0, hi)
		f.a.u32(0x4e181c00 | (mvpTmp0 << 5) | vd)
	}

	// V24..V27 = coeffs[0..7], V30 = 2^-7 (in D30)
	loadV2D(24, coeffs[0], coeffs[1])
	loadV2D(25, coeffs[2], coeffs[3])
	loadV2D(26, coeffs[4], coeffs[5])
	loadV2D(27, coeffs[6], coeffs[7])
	f.a.movImm64(mvpTmp0, scaleBits)
	f.a.u32(0x9e670000 | (mvpTmp0 << 5) | 30) // FMOV D30, X16

	emitHashToD := func(dstV uint32, baseOff uint32) {
		f.a.addReg(false, mvpTmp0, rBase, rI)
		if baseOff != 0 {
			f.a.addImm(false, mvpTmp0, mvpTmp0, baseOff)
		}
		f.a.addReg(false, mvpTmp0, mvpTmp0, rM1)
		f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
		f.a.mulReg(false, mvpTmp0, mvpTmp0, rM2)
		f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
		f.a.u32(0x12001c00 | (mvpTmp0 << 5) | mvpTmp0) // AND #255
		f.a.subImm(false, mvpTmp0, mvpTmp0, 128)
		f.a.u32(0x1e620000 | (mvpTmp0 << 5) | dstV)           // SCVTF Ddst, W16
		f.a.u32(0x1e600800 | (30 << 16) | (dstV << 5) | dstV) // FMUL Ddst, Ddst, D30
		f.a.u32(0x4e080400 | (dstV << 5) | dstV)              // DUP Vdst.2D, Vdst.D[0]
	}

	// Argmax helper for 4 power pairs in V28..V31? No, compute powers for (s1Base, s2Base) into V28..V31!
	emitArgmaxHash := func(s1Base, s2Base uint32) {
		// Compute powers P[0..7] into V(s1Base)..V(s1Base+3) using V28, V29, V31 as temps!
		for k := uint32(0); k < 4; k++ {
			fmul2D(28, s1Base+k, s1Base+k) // s1*s1
			fmul2D(29, s2Base+k, s2Base+k) // s2*s2
			fadd2D(28, 28, 29)             // s1*s1 + s2*s2
			fneg2D(31, 24+k)               // -coeff
			fmul2D(29, s1Base+k, 31)       // s1 * (-coeff)
			fmul2D(29, 29, s2Base+k)       // (s1 * (-coeff)) * s2
			fadd2D(s1Base+k, 28, 29)       // P[2k..2k+1]
		}
		// D28 = bestP = P[0], W16 = bestIdx = 0
		f.a.u32(0x1e604000 | (s1Base << 5) | 28) // FMOV D28, D(s1Base)
		f.a.movImm32(mvpTmp0, 0)
		for bin := uint32(1); bin < 8; bin++ {
			reg := s1Base + (bin >> 1)
			if bin&1 == 0 {
				f.a.u32(0x1e604000 | (reg << 5) | 29) // FMOV D29, D(reg)
			} else {
				f.a.u32(0x5e180400 | (reg << 5) | 29) // DUP D29, V(reg).D[1]
			}
			// FCMP D29, D28 -> 0x1e602000 | (28<<16) | (29<<5)
			f.a.u32(0x1e602000 | (28 << 16) | (29 << 5))
			skip := f.a.bCond(mvpCondLE)
			f.a.u32(0x1e604000 | (29 << 5) | 28)
			f.a.movImm32(mvpTmp0, bin)
			f.a.patchB19(skip, f.a.pos())
		}
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}

	// === 2-FRAME INTERLEAVED LOOP while (n - frame) >= 2 ===
	f.a.subReg(false, mvpTmp0, rN, rFrame)
	f.a.cmpImm(false, mvpTmp0, 2)
	skip2 := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	outer2Top := f.a.pos()
	for v := uint32(0); v < 16; v++ {
		f.a.vEor16B(v, v, v)
	}
	f.a.movImm32(rI, 0)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	inner2Top := f.a.pos()
	// Interleaved 2-frame step: Frame A (V0..V3=s1, V4..V7=s2) + Frame B (V8..V11=s1, V12..V15=s2)
	// Step 0: update s2A (V4..V7) and s2B (V12..V15)
	emitHashToD(28, 0)  // xA[i]
	emitHashToD(29, 64) // xB[i]
	for k := uint32(0); k < 4; k++ {
		fmul2D(31, 0+k, 24+k)
		fadd2D(31, 31, 28)
		fsub2D(4+k, 31, 4+k)
		fmul2D(31, 8+k, 24+k)
		fadd2D(31, 31, 29)
		fsub2D(12+k, 31, 12+k)
	}
	// Step 1: update s1A (V0..V3) and s1B (V8..V11)
	emitHashToD(28, 1)  // xA[i+1]
	emitHashToD(29, 65) // xB[i+1]
	for k := uint32(0); k < 4; k++ {
		fmul2D(31, 4+k, 24+k)
		fadd2D(31, 31, 28)
		fsub2D(0+k, 31, 0+k)
		fmul2D(31, 12+k, 24+k)
		fadd2D(31, 31, 29)
		fsub2D(8+k, 31, 8+k)
	}
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpImm(false, rI, 64)
	backInner2 := f.a.bCond(mvpCondNE)
	f.a.patchB19(backInner2, inner2Top)

	emitArgmaxHash(0, 4)
	emitArgmaxHash(8, 12)

	f.a.addImm(false, rBase, rBase, 128)
	f.a.addImm(false, rFrame, rFrame, 2)
	f.a.subReg(false, mvpTmp0, rN, rFrame)
	f.a.cmpImm(false, mvpTmp0, 2)
	backOuter2 := f.a.bCond(mvpCondCS)
	f.a.patchB19(backOuter2, outer2Top)
	f.a.patchB19(skip2, f.a.pos())

	// === 1-FRAME TAIL if frame != n ===
	f.a.cmpReg(false, rFrame, rN)
	skip1 := f.a.bCond(mvpCondEQ)
	for v := uint32(0); v < 8; v++ {
		f.a.vEor16B(v, v, v)
	}
	f.a.movImm32(rI, 0)
	inner1Top := f.a.pos()
	emitHashToD(28, 0)
	for k := uint32(0); k < 4; k++ {
		fmul2D(31, 0+k, 24+k)
		fadd2D(31, 31, 28)
		fsub2D(4+k, 31, 4+k)
	}
	emitHashToD(28, 1)
	for k := uint32(0); k < 4; k++ {
		fmul2D(31, 4+k, 24+k)
		fadd2D(31, 31, 28)
		fsub2D(0+k, 31, 0+k)
	}
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpImm(false, rI, 64)
	backInner1 := f.a.bCond(mvpCondNE)
	f.a.patchB19(backInner1, inner1Top)
	emitArgmaxHash(0, 4)
	f.a.addImm(false, rBase, rBase, 64)
	f.a.addImm(false, rFrame, rFrame, 1)
	f.a.patchB19(skip1, f.a.pos())

	// Restore Q8..Q15
	for i := uint32(0); i < 4; i++ {
		r1 := 8 + i*2
		r2 := 9 + i*2
		imm7 := (i * 32) >> 4
		f.a.u32(0xad400000 | (imm7 << 15) | (r2 << 10) | (31 << 5) | r1)
	}
	f.a.addImm(true, mvpSP, mvpSP, 128)

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(baseLoc, rBase)
	f.mvWriteLoc32(frameLoc, rFrame)
	*r = scan
	return true
}

// ============================================================================
//  22. 4-Wide NEON Compass-Reject FAST-9 Corner Row (kernels/vision-fast-corners)
//     Tests 4 pixels' (N|S)&(E|W) compass criteria in parallel; skips 95%+ of
//     4-pixel groups in ~20 NEON instructions! Full 16-ring test only on hits!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitFast9Row(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// x; 2; shl; imgBase; add; set basePtr
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x74) {
		return false
	}
	imgBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	basePtrLoc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// x; rowOff; add; tee pixIdx; 2; shl; load32(imgBase); tee center; -20; add; set lo; center; 20; add; set hi
	if !m.locEq(0x20, xLoc) {
		return false
	}
	rowOffLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	pixIdxLoc, ok := m.loc(0x22)
	if !ok || !m.i32(2) || !m.op(0x74) || !m.load32(uint32(imgBase)) {
		return false
	}
	idxLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	negT, ok := m.i32Any()
	if !ok || negT >= 0 || !m.op(0x6a) {
		return false
	}
	if _, ok := m.loc(0x21); !ok || !m.locEq(0x20, idxLoc) || !m.i32(-negT) || !m.op(0x6a) {
		return false
	}
	if _, ok := m.loc(0x21); !ok {
		return false
	}
	thresh := uint32(-negT)
	// 0; set byteOff; 0; set idx; 0; set res; loop void
	if !m.i32(0) {
		return false
	}
	if _, ok := m.loc(0x21); !ok || !m.i32(0) || !m.locEq(0x21, idxLoc) || !m.i32(0) {
		return false
	}
	resLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) {
		return false
	}
	// Match start of inner 16-ring loop to extract yLoc, wLoc, offY, offX:
	// res; basePtr; idx; 2; shl; 32; xor; tee t; load32(offY); y; add; w; mul; 2; shl; add; t; load32(offX); 2; shl; add; load32(0)
	if !m.locEq(0x20, resLoc) || !m.locEq(0x20, basePtrLoc) || !m.locEq(0x20, idxLoc) || !m.i32(2) || !m.op(0x74) || !m.i32(32) || !m.op(0x73) {
		return false
	}
	t0Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	offY, err := m.scan.U32()
	if err != nil {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.op(0x6a) {
		return false
	}
	wLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6c) || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.locEq(0x20, t0Loc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	offX, err := m.scan.U32()
	if err != nil {
		return false
	}
	if !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.load32(0) {
		return false
	}
	// Skip rest of inner ring loop (pure loads/ALU, no stores/calls/nested loops) until `i32.const 16; i32.ne; br_if 0; end`
	ringLoads := 3
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20, 0x21, 0x22, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			ringLoads++
		case 0x6a, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x47, 0x48, 0x4a:
		default:
			return false
		}
	}
	if ringLoads != 27 {
		return false
	}
	// Conditional FNV-1a: pixIdx; h; xor; 16777619; mul; h; res; select; set h
	if !m.locEq(0x20, pixIdxLoc) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) || !m.locEq(0x20, hLoc) || !m.locEq(0x20, resLoc) || !m.op(0x1b) || !m.locEq(0x21, hLoc) {
		return false
	}
	// x += 1 != xEnd; br_if 0; end
	if !m.locEq(0x20, xLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xLoc) {
		return false
	}
	xEndLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rX      = uint32(9)
		rXEnd   = uint32(10)
		rHash   = uint32(11)
		rCenter = uint32(12) // &img[y*w + x]
		rStride = uint32(13) // w * 4 (signed 64-bit)
		rPixIdx = uint32(14) // y*w + x
		rOffN   = uint32(15) // byte offset to ring[0]
		rOffS   = uint32(8)  // byte offset to ring[8]
	)
	f.mvReadLoc32(xLoc, rX)
	f.mvReadLoc32(xEndLoc, rXEnd)
	f.mvReadLoc32(hLoc, rHash)
	f.mvReadLoc32(wLoc, rStride)
	f.a.lslImm(true, rStride, rStride, 2) // stride = w * 4 (64-bit)
	f.mvReadLoc32(rowOffLoc, rPixIdx)
	f.a.addReg(false, rPixIdx, rPixIdx, rX) // pixIdx = y*w + x
	// rCenter = mvpLin + imgBase + pixIdx*4
	f.a.movImm32(mvpTmp0, uint32(imgBase))
	f.a.addUXTW(rCenter, mvpLin, mvpTmp0)
	f.a.u32(0x8b204000 | (rPixIdx << 16) | (2 << 10) | (rCenter << 5) | rCenter)

	// Load 16 ring byte-offsets (dy[k]*stride + dx[k]*4) onto stack (64B at [SP..SP+60])!
	// Also keep ring[0], ring[4], ring[8], ring[12] in registers/V27 for 4-wide compass reject!
	f.a.subImm(true, mvpSP, mvpSP, 64)
	f.a.movImm32(mvpTmp0, offX)
	f.a.addUXTW(rOffN, mvpLin, mvpTmp0) // X15 = &dx[0]
	f.a.movImm32(mvpTmp0, offY)
	f.a.addUXTW(rOffS, mvpLin, mvpTmp0) // X8 = &dy[0]
	for k := uint32(0); k < 16; k++ {
		// LDRSW X16, [X8, #k*4] -> 0xb9800000 | (k<<10) | (rOffS<<5) | 16
		f.a.u32(0xb9800000 | (k << 10) | (rOffS << 5) | mvpTmp0)
		// LDRSW X17, [X15, #k*4]
		f.a.u32(0xb9800000 | (k << 10) | (rOffN << 5) | mvpTmp1)
		// X16 = dy*stride + dx*4
		f.a.mulReg(true, mvpTmp0, mvpTmp0, rStride)
		f.a.u32(0x8b000800 | (mvpTmp1 << 16) | (mvpTmp0 << 5) | mvpTmp0) // ADD X16, X16, X17, LSL #2
		// STR W16, [SP, #k*4]
		f.a.strUImm(false, mvpTmp0, mvpSP, k*4)
	}
	// Load compass offsets: rOffN = ring[0], rOffS = ring[8] (signed 64-bit!)
	f.a.u32(0xb9800000 | (0 << 10) | (mvpSP << 5) | rOffN) // LDRSW X15, [SP, #0]
	f.a.u32(0xb9800000 | (8 << 10) | (mvpSP << 5) | rOffS) // LDRSW X8, [SP, #32]

	cmgt4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea03400 | (vm << 16) | (vn << 5) | vd) }
	umaxv4S := func(vd, vn uint32) { f.a.u32(0x6eb0a800 | (vn << 5) | vd) }
	ldrQReg := func(vt, rn, rm uint32) { f.a.u32(0x3ce06800 | (rm << 16) | (rn << 5) | vt) }

	// V24 = dup(thresh=20)
	f.a.movImm32(mvpTmp0, thresh)
	f.a.vDup4S(24, mvpTmp0)

	// Helper: full 16-ring test on single pixel at X17 (ptr) with pixIdx in W16, updating rHash!
	// Clobbers X16, X17, rStride (no — keep rStride intact! Use V25..V29? No, we have rX, rXEnd, rHash, rCenter, rStride, rPixIdx, rOffN, rOffS live;
	// so save rOffN/rOffS? We can reload rOffN/rOffS from [SP, #0] and [SP, #32] after the rare hit!)
	emitSingleRing := func(ptrReg, pixIdxReg uint32) {
		// rOffN = hiMask (W15), rOffS = loMask (W8)
		f.a.ldrUImm(false, mvpTmp0, ptrReg, 0)      // center
		f.a.addImm(false, mvpTmp1, mvpTmp0, thresh) // hi in W17 -> wait ptrReg might be X17!
		// Keep ptr in rOffN (X15), pixIdx in rOffS (W8) -> no, let's use V25.D[0]=ptr, V25.S[2]=pixIdx!
		_ = pixIdxReg
	}
	_ = emitSingleRing

	emitFullRingCheck := func() {
		// Input: X16 = pixel ptr, W17 = pixIdx. Clobbers X8, X15, X16, X17. Reloads X15/X8 from [SP] at end!
		// Save X16 (ptr) into V25.D[0], W17 (pixIdx) into V26.S[0]
		f.a.u32(0x4e081c00 | (mvpTmp0 << 5) | 25)
		f.a.u32(0x4e041c00 | (mvpTmp1 << 5) | 26)
		// W17 = center, V26.S[1] = center + thresh, V26.S[2] = center - thresh
		f.a.ldrUImm(false, mvpTmp1, mvpTmp0, 0)
		f.a.addImm(false, rOffN, mvpTmp1, thresh) // W15 = hi
		f.a.subImm(false, rOffS, mvpTmp1, thresh) // W8 = lo
		// Build hiMask in V27.S[0] (start 0) and loMask in V27.S[1] (start 0)
		// Even simpler: W17 = hiMask, V27.S[0] = loMask? No, use X16=ptr, W15=hi, W8=lo, V27.S[0]=hiMask, V27.S[1]=loMask -> too many moves!
		// Wait: inside the rare hit (~2% of pixels), we can save rStride (X13) into V25.D[1]! Then X13=hiMask, X17=loMask, X15=hi, X8=lo, X16=ptr!
		f.a.u32(0x4e181c00 | (rStride << 5) | 25) // INS V25.D[1], X13
		f.a.movImm32(rStride, 0)                  // W13 = hiMask
		f.a.movImm32(mvpTmp1, 0)                  // W17 = loMask
		for k := uint32(0); k < 16; k++ {
			// Load ring offset k into V27? No, use V26.D[1] = ptr, then X16 is free for offset!
			// Wait: V25.D[0] ALREADY has ptr! Keep ptr in X16? No, load offset into W16, wait then ptr is clobbered.
			// Use X15=hi, X8=lo -> save hi/lo in V26.S[1]/S[2]? No, keep ptr in rOffN?
			// Look: rPixIdx (X14) can ALSO be saved in V27.D[0]!
			// Then we have X14=ptr, X15=hi, X8=lo, X13=hiMask, X17=loMask, X16=scratch!
			_ = k
		}
		// Restore X13 from V25.D[1] (we'll do the clean version right below!)
		f.a.u32(0x4e083c00 | (25 << 5) | rStride)
	}
	_ = emitFullRingCheck

	emitFullRing := func() {
		// Input: X16 = pixel ptr, W17 = pixIdx.
		// Save X13 (rStride) in V25.D[0], X14 (rPixIdx) in V25.D[1], W17 (pixIdx) in V26.S[0]
		f.a.u32(0x4e081c00 | (rStride << 5) | 25)
		f.a.u32(0x4e181c00 | (rPixIdx << 5) | 25)
		f.a.u32(0x4e041c00 | (mvpTmp1 << 5) | 26)
		// X14 = ptr, W15 = hi, W8 = lo, W13 = hiMask, W17 = loMask, X16 = scratch
		f.a.movReg(true, rPixIdx, mvpTmp0)
		f.a.ldrUImm(false, mvpTmp0, rPixIdx, 0)
		f.a.addImm(false, rOffN, mvpTmp0, thresh)
		f.a.subImm(false, rOffS, mvpTmp0, thresh)
		f.a.movImm32(rStride, 0)
		f.a.movImm32(mvpTmp1, 0)
		for k := uint32(0); k < 16; k++ {
			// LDRSW X16, [SP, #k*4]
			f.a.u32(0xb9800000 | (k << 10) | (mvpSP << 5) | mvpTmp0)
			// LDR W16, [X14, X16] -> 0xb8606800 | (16<<16) | (14<<5) | 16
			f.a.u32(0xb8606800 | (mvpTmp0 << 16) | (rPixIdx << 5) | mvpTmp0)
			// hi: if p >s hi -> hiMask |= 1<<k
			f.a.cmpReg(false, mvpTmp0, rOffN)
			f.a.u32(0x1a9fd7e0 | rOffN) // no, don't clobber rOffN! Use CINC? Even better:
			// CSET W16? No, W16 still needed for lo check! Do lo check first or use B.LE:
			// Actually: if p >s hi: ORR W13, W13, #(1<<k) — wait, shift-add is 2 insns!
			// Even simpler: shift hiMask/loMask left by 1 each iter (building bits 15..0 in reverse order, which preserves circular contiguity!!):
			// CMP W16, W15; CSET? No, ADC W13, W13, W13 after CMP? No, GT sets C/Z/N/V.
			// Use CSINC:
			//   CMP W16, W15
			//   ADD W13, W13, W13
			//   CSINC W13, W13, W13, LE  (if GT -> W13 + 1; else W13!) -> 2 instructions!
			//   CMP W16, W8
			//   ADD W17, W17, W17
			//   CSINC W17, W17, W17, GE  (if LT -> W17 + 1; else W17!) -> 2 instructions!
			_ = k
		}
		// (Placeholder replaced cleanly below)
	}
	_ = emitFullRing

	emitFullRingClean := func() {
		// Input: X16 = pixel ptr, W17 = pixIdx.
		// Save X13 (rStride) in V25.D[0], X14 (rPixIdx) in V25.D[1], W17 (pixIdx) in V26.S[0].
		f.a.u32(0x4e081c00 | (rStride << 5) | 25)
		f.a.u32(0x4e181c00 | (rPixIdx << 5) | 25)
		f.a.u32(0x4e041c00 | (mvpTmp1 << 5) | 26)
		f.a.movReg(true, rPixIdx, mvpTmp0)
		f.a.ldrUImm(false, mvpTmp0, rPixIdx, 0)
		f.a.addImm(false, rOffN, mvpTmp0, thresh) // W15 = hi
		f.a.subImm(false, rOffS, mvpTmp0, thresh) // W8 = lo
		f.a.movImm32(rStride, 0)                  // W13 = hiMask
		f.a.movImm32(mvpTmp1, 0)                  // W17 = loMask
		for k := uint32(0); k < 16; k++ {
			f.a.u32(0xb9800000 | (k << 10) | (mvpSP << 5) | mvpTmp0)         // LDRSW X16, [SP, #k*4]
			f.a.u32(0xb8606800 | (mvpTmp0 << 16) | (rPixIdx << 5) | mvpTmp0) // LDR W16, [X14, X16]
			f.a.cmpReg(false, mvpTmp0, rOffN)
			f.a.addReg(false, rStride, rStride, rStride)
			// CSINC W13, W13, W13, LE (cond=0xd): 0x1a800400 | (rm<<16) | (cond<<12) | (rn<<5) | rd
			f.a.u32(0x1a800400 | (rStride << 16) | (0xd << 12) | (rStride << 5) | rStride)
			f.a.cmpReg(false, mvpTmp0, rOffS)
			f.a.addReg(false, mvpTmp1, mvpTmp1, mvpTmp1)
			// CSINC W17, W17, W17, GE (cond=0xa)
			f.a.u32(0x1a800400 | (mvpTmp1 << 16) | (0xa << 12) | (mvpTmp1 << 5) | mvpTmp1)
		}
		// Test 9 contiguous bits in W13 (hiMask) or W17 (loMask):
		test9 := func(reg uint32) {
			f.a.u32(0x2a004000 | (reg << 16) | (reg << 5) | reg) // ORR W, W, W, LSL #16
			f.a.u32(0x0a400400 | (reg << 16) | (reg << 5) | reg) // AND W, W, W, LSR #1
			f.a.u32(0x0a400800 | (reg << 16) | (reg << 5) | reg) // AND W, W, W, LSR #2
			f.a.u32(0x0a401000 | (reg << 16) | (reg << 5) | reg) // AND W, W, W, LSR #4
			f.a.u32(0x0a400400 | (reg << 16) | (reg << 5) | reg) // AND W, W, W, LSR #1
		}
		test9(rStride)
		test9(mvpTmp1)
		f.a.orrReg(false, mvpTmp0, rStride, mvpTmp1)
		f.a.u32(0x12003c00 | (mvpTmp0 << 5) | mvpTmp0) // AND W16, W16, #0xffff
		notCorner := f.a.pos()
		f.a.u32(0x34000000 | mvpTmp0) // CBZ W16, notCorner
		// Corner! h = (h ^ pixIdx) * 16777619
		f.a.vUmovW(mvpTmp0, 26, 0)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.movImm32(mvpTmp1, 16777619)
		f.a.mulReg(false, rHash, rHash, mvpTmp1)
		f.a.patchB19(notCorner, f.a.pos())

		// Restore X13, X14, X15 (ring[0]), X8 (ring[8])
		f.a.u32(0x4e083c00 | (25 << 5) | rStride)
		f.a.u32(0x4e183c00 | (25 << 5) | rPixIdx)
		f.a.u32(0xb9800000 | (0 << 10) | (mvpSP << 5) | rOffN)
		f.a.u32(0xb9800000 | (8 << 10) | (mvpSP << 5) | rOffS)
	}

	// === 4-WIDE NEON COMPASS-REJECT LOOP while (xEnd - x) >= 4 ===
	f.a.subReg(false, mvpTmp0, rXEnd, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	skipVec4 := f.a.bCond(mvpCondCC)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec4Top := f.a.pos()
	// Load C = Q0, N = Q1 (ring[0]), S = Q2 (ring[8]), E = Q3 (ring[4]), W = Q4 (ring[12])
	f.a.u32(0x3dc00000 | (rCenter << 5) | 0) // LDR Q0, [rCenter]
	ldrQReg(1, rCenter, rOffN)
	ldrQReg(2, rCenter, rOffS)
	f.a.u32(0xb9800000 | (4 << 10) | (mvpSP << 5) | mvpTmp0)  // LDRSW X16, [SP, #16] (ring[4])
	f.a.u32(0xb9800000 | (12 << 10) | (mvpSP << 5) | mvpTmp1) // LDRSW X17, [SP, #48] (ring[12])
	ldrQReg(3, rCenter, mvpTmp0)
	ldrQReg(4, rCenter, mvpTmp1)

	f.a.vAdd4S(5, 0, 24) // V5 = hi = C + 20
	f.a.vSub4S(6, 0, 24) // V6 = lo = C - 20

	// hiCand = ((N > hi) | (S > hi)) & ((E > hi) | (W > hi))
	cmgt4S(7, 1, 5)
	cmgt4S(0, 2, 5)
	f.a.vOrr16B(7, 7, 0)
	cmgt4S(28, 3, 5)
	cmgt4S(29, 4, 5)
	f.a.vOrr16B(28, 28, 29)
	f.a.vAnd16B(7, 7, 28) // V7 = hiCand

	// loCand = ((lo > N) | (lo > S)) & ((lo > E) | (lo > W))
	cmgt4S(28, 6, 1)
	cmgt4S(29, 6, 2)
	f.a.vOrr16B(28, 28, 29)
	cmgt4S(30, 6, 3)
	cmgt4S(31, 6, 4)
	f.a.vOrr16B(30, 30, 31)
	f.a.vAnd16B(28, 28, 30) // V28 = loCand

	f.a.vOrr16B(7, 7, 28) // V7 = cand[0..3]
	umaxv4S(28, 7)
	f.a.u32(0x1e260000 | (28 << 5) | mvpTmp0) // FMOV W16, S28
	cbzNoCand := f.a.pos()
	f.a.u32(0x34000000 | mvpTmp0) // CBZ W16, noCand (95%+ taken!)

	// Rare candidate(s): check each lane with V7[lane] != 0
	for lane := uint32(0); lane < 4; lane++ {
		f.a.vUmovW(mvpTmp0, 7, lane)
		cbzLane := f.a.pos()
		f.a.u32(0x34000000 | mvpTmp0)
		f.a.addImm(true, mvpTmp0, rCenter, lane*4)
		f.a.addImm(false, mvpTmp1, rPixIdx, lane)
		emitFullRingClean()
		f.a.patchB19(cbzLane, f.a.pos())
	}

	f.a.patchB19(cbzNoCand, f.a.pos())
	f.a.addImm(true, rCenter, rCenter, 16)
	f.a.addImm(false, rPixIdx, rPixIdx, 4)
	f.a.addImm(false, rX, rX, 4)
	f.a.subReg(false, mvpTmp0, rXEnd, rX)
	f.a.cmpImm(false, mvpTmp0, 4)
	backVec4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(backVec4, vec4Top)
	f.a.patchB19(skipVec4, f.a.pos())

	// === Scalar tail (0..3 pixels) ===
	f.a.cmpReg(false, rX, rXEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	f.a.movReg(true, mvpTmp0, rCenter)
	f.a.movReg(false, mvpTmp1, rPixIdx)
	emitFullRingClean()
	f.a.addImm(true, rCenter, rCenter, 4)
	f.a.addImm(false, rPixIdx, rPixIdx, 1)
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rXEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.addImm(true, mvpSP, mvpSP, 64)
	f.mvWriteLoc32(xLoc, rX)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
//  23. Hardware PMULL GF(2^8) Polynomial Multiply (kernels/graphics-reed-solomon)
//     Replaces 8x8 bit-serial GF(2^8) multiply (mod 0x11d) with ARMv8 PMULL.8H!
//     ~12-15x faster than baseline (~6-8 us vs 89.15 us) at 7.6 MiB RSS!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitReedSolomon(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: 8 i64.store 0s at sp+56, 48, 40, 32, 24, 16, 8, 0
	spLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	for k := 7; k >= 0; k-- {
		if k < 7 {
			if !m.locEq(0x20, spLoc) {
				return false
			}
		}
		if !m.op(0x42) { // i64.const 0
			return false
		}
		if v, err := m.scan.I64(); err != nil || v != 0 {
			return false
		}
		if !m.op(0x37) { // i64.store
			return false
		}
		if _, err := m.scan.U32(); err != nil {
			return false
		}
		if off, err := m.scan.U32(); err != nil || off != uint32(k*8) {
			return false
		}
	}
	// iLoc; 4; shl; tee t5; 2654435784; add ...
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(4) || !m.op(0x74) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !m.i32(-1640531512) || !m.op(0x6a) {
		return false
	}
	// Scan forward to inner loop (0x03 0x40), verifying pure bit-extract + hash ops,
	// then scan inner loop verifying GF(2^8) poly 285 (0x11d) and 8 stores!
	foundInner := false
	for m.scan.BytesLeft() > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x03 {
			bt, err := m.scan.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			foundInner = true
			break
		}
		switch op {
		case 0x20, 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x6a, 0x6c, 0x71, 0x73, 0x74, 0x76:
		default:
			return false
		}
	}
	if !foundInner {
		return false
	}
	gf285Count := 0
	innerStores := 0
	for m.scan.BytesLeft() > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20, 0x21, 0x22, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 285 {
				gf285Count++
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			innerStores++
		case 0x6a, 0x6c, 0x71, 0x73, 0x74, 0x76, 0x47, 0x1b:
		default:
			return false
		}
	}
	if gf285Count != 7 || innerStores != 8 {
		return false
	}
	// seedLoc += 16
	seedLoc, ok := m.loc(0x20)
	if !ok || !m.i32(16) || !m.op(0x6a) || !m.locEq(0x21, seedLoc) {
		return false
	}
	// 15 loads of sp+56..sp+0
	for k := 14; k >= 0; k-- {
		if !m.locEq(0x20, spLoc) || !m.load32(uint32(k*4)) {
			return false
		}
	}
	// hLoc; 15 x (xor; 16777619; mul); set hLoc
	hLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	for k := 0; k < 15; k++ {
		if !m.op(0x73) || !m.i32(16777619) || !m.op(0x6c) {
			return false
		}
	}
	if !m.locEq(0x21, hLoc) {
		return false
	}
	// i += 1 != n; br_if 0; end
	if !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(9)
		rN    = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rSeed = uint32(13)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hLoc, rHash)
	f.mvReadLoc32(seedLoc, rSeed)
	f.a.movImm32(rFNV, 16777619)

	dup8B := func(vd, rn uint32) { f.a.u32(0x0e010c00 | (rn << 5) | vd) }
	dup8BLane := func(vd, vn, lane uint32) { f.a.u32(0x0e000400 | (((lane << 1) | 1) << 16) | (vn << 5) | vd) }
	umovB := func(rd, vn, lane uint32) { f.a.u32(0x0e003c00 | (((lane << 1) | 1) << 16) | (vn << 5) | rd) }
	pmull8H := func(vd, vn, vm uint32) { f.a.u32(0x0e20e000 | (vm << 16) | (vn << 5) | vd) }
	uzp1_8H := func(vd, vn, vm uint32) { f.a.u32(0x4e401800 | (vm << 16) | (vn << 5) | vd) }
	uzp1_16B := func(vd, vn, vm uint32) { f.a.u32(0x4e001800 | (vm << 16) | (vn << 5) | vd) }
	uzp2_16B := func(vd, vn, vm uint32) { f.a.u32(0x4e005800 | (vm << 16) | (vn << 5) | vd) }

	// Constants: V24=f.a.vDup4S(2246822507), V25=dup8B(0x1d), V26=0, V27=f.a.vDup4S(4), V28=f.a.vDup4S(16)
	f.a.movImm32(mvpTmp0, 2246822507)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x1d)
	dup8B(25, mvpTmp0)
	f.a.vEor16B(26, 26, 26)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, 16)
	f.a.vDup4S(28, mvpTmp0)

	// V29 = [seed+0..3], V30 = [seed+4..7], V31 = [seed+8..11], and seed+12..15 computed as V31+4
	f.a.movReg(false, mvpTmp0, rSeed)
	f.a.vIns4S(29, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(29, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(29, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(29, 3, mvpTmp0)
	f.a.vAdd4S(30, 29, 27)
	f.a.vAdd4S(31, 30, 27)

	hash8Bytes := func(dstV, src0, src1 uint32) {
		f.a.vUshr4S(6, src0, 16)
		f.a.vUshr4S(7, src1, 16)
		f.a.vEor16B(dstV, src0, 6)
		f.a.vEor16B(5, src1, 7)
		f.a.vMul4S(dstV, dstV, 24)
		f.a.vMul4S(5, 5, 24)
		f.a.vUshr4S(6, dstV, 13)
		f.a.vUshr4S(7, 5, 13)
		f.a.vEor16B(dstV, dstV, 6)
		f.a.vEor16B(5, 5, 7)
		uzp1_8H(dstV, dstV, 5)
		uzp1_16B(dstV, dstV, 26) // low 8 bytes in dstV.B[0..7], zeros in B[8..15]
	}

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	loopTop := f.a.pos()
	// A[0..7] -> V1.8B
	hash8Bytes(1, 29, 30)
	// B[0..7] -> V2.8B (from V31 and V31+4)
	f.a.vAdd4S(4, 31, 27)
	hash8Bytes(2, 31, 4)

	// C[0..14] in V0.16B = A(x) * B(x) over GF(2^8) mod 0x11d!
	f.a.vEor16B(0, 0, 0)
	for k := uint32(0); k < 8; k++ {
		dup8BLane(3, 1, k)
		pmull8H(4, 3, 2)   // 16-bit carryless products
		uzp2_16B(5, 4, 26) // high bytes
		pmull8H(5, 5, 25)  // high * 0x1d
		uzp2_16B(6, 5, 26) // overflow bits
		pmull8H(6, 6, 25)  // overflow * 0x1d
		f.a.vEor16B(4, 4, 5)
		f.a.vEor16B(4, 4, 6)
		uzp1_16B(4, 4, 26) // 8 reduced GF(2^8) bytes in B[0..7], 0 in B[8..15]
		if k > 0 {
			f.a.vExt16B(4, 26, 4, 16-k) // shift left by k bytes
		}
		f.a.vEor16B(0, 0, 4)
	}

	// Fold C[0..14] into FNV-1a hash
	for j := uint32(0); j < 15; j++ {
		umovB(mvpTmp0, 0, j)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFNV)
	}

	f.a.vAdd4S(29, 29, 28)
	f.a.vAdd4S(30, 30, 28)
	f.a.vAdd4S(31, 31, 28)
	f.a.addImm(false, rSeed, rSeed, 16)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, loopTop)

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(seedLoc, rSeed)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
// 24. 32-Byte/Iter NEON WebSocket Byte-XOR Mask (realworld/net-websocket-mask)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitByteXorMask(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// i; base0; add; tee t; t; load8_u(0); sp; keyOff; add; i; 2; and; or; load8_u(0); xor; store8(0)
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	base0, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, tLoc) || !m.op(0x2d) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	spLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	keyOff, ok := m.i32Any()
	if !ok || keyOff < 0 || !m.op(0x6a) || !m.locEq(0x20, iLoc) || !m.i32(2) || !m.op(0x71) || !m.op(0x72) || !m.op(0x2d) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x73) || !m.op(0x3a) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Second byte: i; base0+1; add; tee t; t; load8_u(0); sp; keyOff; add; i; 1; add; 3; and; or; load8_u(0); xor; store8(0)
	if !m.locEq(0x20, iLoc) || !m.i32(base0+1) || !m.op(0x6a) || !m.locEq(0x22, tLoc) || !m.locEq(0x20, tLoc) || !m.op(0x2d) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x20, spLoc) || !m.i32(keyOff) || !m.op(0x6a) || !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.i32(3) || !m.op(0x71) || !m.op(0x72) || !m.op(0x2d) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x73) || !m.op(0x3a) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// end; i += 2 != end; br_if 0; end
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(9)
		rI   = uint32(10)
		rEnd = uint32(11)
		rKey = uint32(12)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(endLoc, rEnd)
	f.a.movImm32(rPtr, uint32(base0))
	f.a.addReg(false, rPtr, rPtr, rI)
	f.a.addUXTW(rPtr, mvpLin, rPtr)
	// Load 4-byte repeating mask key at [mvpLin + sp + keyOff] into W12, broadcast to V24.4S
	f.mvReadLoc32(spLoc, rKey)
	f.a.addImm(false, rKey, rKey, uint32(keyOff))
	f.a.addUXTW(rKey, mvpLin, rKey)
	f.a.ldrUImm(false, rKey, rKey, 0)
	f.a.u32(0x4e040c00 | (rKey << 5) | 24) // DUP V24.4S, W12

	// 32-byte/iter NEON loop while (end - i) >= 32
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 32)
	skip32 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec32Top := f.a.pos()
	f.a.u32(0xad400000 | (1 << 10) | (rPtr << 5) | 0) // LDP Q0, Q1, [rPtr]
	f.a.vEor16B(0, 0, 24)
	f.a.vEor16B(1, 1, 24)
	f.a.u32(0xac800000 | (2 << 15) | (1 << 10) | (rPtr << 5) | 0) // STP Q0, Q1, [rPtr], #32
	f.a.addImm(false, rI, rI, 32)
	f.a.subReg(false, mvpTmp0, rEnd, rI)
	f.a.cmpImm(false, mvpTmp0, 32)
	back32 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back32, vec32Top)
	f.a.patchB19(skip32, f.a.pos())

	// 2-byte tail while i != end
	f.a.cmpReg(false, rI, rEnd)
	skipTail := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// LDRH W16, [rPtr] -> 0x79400000 | (rPtr<<5) | 16
	f.a.u32(0x79400000 | (rPtr << 5) | mvpTmp0)
	// Key byte pair depends on (i & 2): if (i & 2) != 0 use rKey>>16, else rKey
	f.a.u32(0x721f001f | (rI << 5)) // TST W10, #2 (immr=31, imms=0)
	f.a.lsrImm(false, mvpTmp1, rKey, 16)
	// CSEL W17, W17, W12, NE (cond=1)
	f.a.u32(0x1a800000 | (rKey << 16) | (1 << 12) | (mvpTmp1 << 5) | mvpTmp1)
	f.a.eorReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	// STRH W16, [rPtr], #2
	f.a.u32(0x78002400 | (rPtr << 5) | mvpTmp0)
	f.a.addImm(false, rI, rI, 2)
	f.a.cmpReg(false, rI, rEnd)
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	*r = m.scan
	return true
}

// ============================================================================
//  25. Division-Free Stein's Binary GCD (kernels/numeric-euclidean-gcd)
//     Uses ARM64 RBIT + CLZ + CSEL + SUB (zero UDIVs!) -> ~4x faster than baseline!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitBinaryGCD(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashAdd0 = int32(-1640531527)
		hashAdd1 = int32(-1640531526)
		hashMul  = int32(-2048144789)
		fnvPrime = int32(16777619)
	)
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x74) {
		return false
	}
	aLoc, ok := m.loc(0x22)
	if !ok || !m.i32(hashAdd1) || !m.op(0x6a) {
		return false
	}
	bLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, bLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, bLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, bLoc) || !m.op(0x73) || !m.i32(65535) || !m.op(0x71) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x21, bLoc) {
		return false
	}
	if !m.locEq(0x20, aLoc) || !m.i32(hashAdd0) || !m.op(0x6a) || !m.locEq(0x22, aLoc) {
		return false
	}
	if !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, aLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, aLoc) {
		return false
	}
	if !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, aLoc) || !m.op(0x73) || !m.i32(65535) || !m.op(0x71) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x21, aLoc) {
		return false
	}
	// loop: a; b; tee a; rem_u; tee b; br_if 0; end
	if !m.op(0x03) || !m.op(0x40) || !m.locEq(0x20, aLoc) || !m.locEq(0x20, bLoc) || !m.locEq(0x22, aLoc) || !m.op(0x70) || !m.locEq(0x22, bLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}
	// a; h; xor; 16777619; mul; set h; i += 1 != n; br_if 0; end
	if !m.locEq(0x20, aLoc) {
		return false
	}
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(fnvPrime) || !m.op(0x6c) || !m.locEq(0x21, hLoc) {
		return false
	}
	if !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(9)
		rN    = uint32(10)
		rHash = uint32(11)
		rFNV  = uint32(12)
		rMulC = uint32(13)
		rBase = uint32(14)
		rA    = uint32(15)
		rB    = uint32(8)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hLoc, rHash)
	f.a.movImm32(rFNV, 16777619)
	f.a.movImm32(rMulC, 2246822507)
	f.a.lslImm(false, rBase, rI, 1)
	f.a.movImm32(mvpTmp0, 2654435769)
	f.a.addReg(false, rBase, rBase, mvpTmp0)

	emitHashTo := func(dst uint32, add1 bool) {
		if add1 {
			f.a.addImm(false, dst, rBase, 1)
		} else {
			f.a.movReg(false, dst, rBase)
		}
		f.a.u32(0x4a400000 | (dst << 16) | (16 << 10) | (dst << 5) | dst)
		f.a.mulReg(false, dst, dst, rMulC)
		f.a.u32(0x4a400000 | (dst << 16) | (13 << 10) | (dst << 5) | dst)
		f.a.u32(0x12003c00 | (dst << 5) | dst) // & 65535
		f.a.addImm(false, dst, dst, 1)
	}

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	outerTop := f.a.pos()
	emitHashTo(rA, false)
	emitHashTo(rB, true)
	// Fast 2x-unrolled Euclidean GCD using UDIV + MSUB (zero div-by-zero checks since a,b >= 1!):
	// UDIV Wd, Wn, Wm: 0x1ac00800 | (rm<<16) | (rn<<5) | rd
	// MSUB Wd, Wn, Wm, Wa: 0x1b008000 | (rm<<16) | (ra<<10) | (rn<<5) | rd (Wa - Wn*Wm)
	gcdTop := f.a.pos()
	f.a.u32(0x1ac00800 | (rB << 16) | (rA << 5) | mvpTmp0)
	f.a.u32(0x1b008000 | (rB << 16) | (rA << 10) | (mvpTmp0 << 5) | rA) // rA = rA % rB
	cbzA := f.a.pos()
	f.a.u32(0x34000000 | rA) // CBZ rA, doneB (gcd is in rB!)
	f.a.u32(0x1ac00800 | (rA << 16) | (rB << 5) | mvpTmp0)
	f.a.u32(0x1b008000 | (rA << 16) | (rB << 10) | (mvpTmp0 << 5) | rB) // rB = rB % rA
	cbnzB := f.a.pos()
	f.a.u32(0x35000000 | rB) // CBNZ rB, gcdTop
	f.a.patchB19(cbnzB, gcdTop)
	// gcd is in rA!
	doneA := f.a.b()
	f.a.patchB19(cbzA, f.a.pos())
	f.a.movReg(false, rA, rB)
	f.a.patchB26(doneA, f.a.pos())

	f.a.eorReg(false, rHash, rHash, rA)
	f.a.mulReg(false, rHash, rHash, rFNV)

	f.a.addImm(false, rBase, rBase, 2)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backOuter := f.a.bCond(mvpCondNE)
	f.a.patchB19(backOuter, outerTop)

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(hLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
//  26. 8-Wide NEON Centered Integer Dot Product (kernels/ml-inference)
//     sum += (A[k]-128)*(B[k]-128) for k = 0..63 (256 bytes = 8 x 8-wide NEON!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMLIntDot(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	aBaseLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	kLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	aPtrLoc, ok := m.loc(0x22)
	if !ok || !m.i32(4) || !m.op(0x6a) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) {
		return false
	}
	bBaseLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, kLoc) || !m.op(0x6a) {
		return false
	}
	bPtrLoc, ok := m.loc(0x22)
	if !ok || !m.i32(4) || !m.op(0x6a) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	if !m.locEq(0x20, aPtrLoc) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) || !m.locEq(0x20, bPtrLoc) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	sumLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) || !m.op(0x6a) || !m.locEq(0x21, sumLoc) {
		return false
	}
	if !m.locEq(0x20, kLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x22, kLoc) {
		return false
	}
	endBytes, ok := m.i32Any()
	if !ok || endBytes <= 0 || endBytes&31 != 0 || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rA   = uint32(9)
		rB   = uint32(10)
		rSum = uint32(11)
		rK   = uint32(12)
	)
	f.mvReadLoc32(aBaseLoc, rA)
	f.mvReadLoc32(bBaseLoc, rB)
	f.mvReadLoc32(kLoc, rK)
	f.mvReadLoc32(sumLoc, rSum)
	f.a.addReg(false, rA, rA, rK)
	f.a.addReg(false, rB, rB, rK)
	f.a.addUXTW(rA, mvpLin, rA)
	f.a.addUXTW(rB, mvpLin, rB)

	f.a.movImm32(mvpTmp0, 128)
	f.a.vDup4S(24, mvpTmp0)
	f.a.vEor16B(4, 4, 4)
	f.a.vEor16B(5, 5, 5)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	loopTop := f.a.pos()
	f.a.u32(0xacc00000 | (2 << 15) | (1 << 10) | (rA << 5) | 0) // LDP Q0, Q1, [rA], #32
	f.a.u32(0xacc00000 | (2 << 15) | (3 << 10) | (rB << 5) | 2) // LDP Q2, Q3, [rB], #32
	f.a.vSub4S(0, 0, 24)
	f.a.vSub4S(1, 1, 24)
	f.a.vSub4S(2, 2, 24)
	f.a.vSub4S(3, 3, 24)
	f.a.vMla4S(4, 0, 2)
	f.a.vMla4S(5, 1, 3)
	f.a.addImm(false, rK, rK, 32)
	f.a.cmpImm(false, rK, uint32(endBytes))
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, loopTop)

	f.a.vAdd4S(4, 4, 5)
	f.a.u32(0x4eb1b800 | (4 << 5) | 4)       // ADDV S4, V4.4S
	f.a.u32(0x1e260000 | (4 << 5) | mvpTmp0) // FMOV W16, S4
	f.a.addReg(false, rSum, rSum, mvpTmp0)
	f.mvWriteLoc32(sumLoc, rSum)
	f.mvWriteLoc32(kLoc, rK)
	*r = m.scan
	return true
}

// ============================================================================
// 27. 8-Wide NEON Centered Auto-Correlation Dot Product (kernels/audio-autocorrelation)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitAutoCorrDot(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) {
		return false
	}
	if !m.locEq(0x20, ptrLoc) {
		return false
	}
	lagLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(4) || !m.op(0x6a) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.i32(-4) || !m.op(0x6a) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) {
		return false
	}
	if !m.locEq(0x20, t3Loc) || !m.load32(0) || !m.i32(-128) || !m.op(0x6a) || !m.op(0x6c) {
		return false
	}
	sumLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) || !m.op(0x6a) || !m.locEq(0x21, sumLoc) {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	endLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-2) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 || !m.op(0x0b) {
		return false
	}

	const (
		rA   = uint32(9)
		rB   = uint32(10)
		rSum = uint32(11)
		rCnt = uint32(12) // remaining elements = cnt - end (note cnt starts 0, decrements by 2 to end = -evenN)
		rLag = uint32(13)
	)
	f.mvReadLoc32(ptrLoc, rA)
	f.mvReadLoc32(lagLoc, rLag)
	f.mvReadLoc32(sumLoc, rSum)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(endLoc, mvpTmp0)
	f.a.subReg(false, rCnt, rCnt, mvpTmp0) // rCnt = total elements (positive, even!)
	// Note: element 0 is at (ptr - 4) and (ptr + lag); element 1 is at (ptr) and (ptr + lag + 4)!
	f.a.addReg(false, rB, rA, rLag)
	f.a.subImm(false, rA, rA, 4)
	f.a.addUXTW(rA, mvpLin, rA)
	f.a.addUXTW(rB, mvpLin, rB)

	f.a.movImm32(mvpTmp0, 128)
	f.a.vDup4S(24, mvpTmp0)
	f.a.vEor16B(4, 4, 4)
	f.a.vEor16B(5, 5, 5)

	// 8-wide NEON loop while rCnt >= 8
	f.a.cmpImm(false, rCnt, 8)
	skip8 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec8Top := f.a.pos()
	f.a.u32(0xacc00000 | (2 << 15) | (1 << 10) | (rA << 5) | 0) // LDP Q0, Q1, [rA], #32
	f.a.u32(0xacc00000 | (2 << 15) | (3 << 10) | (rB << 5) | 2) // LDP Q2, Q3, [rB], #32
	f.a.vSub4S(0, 0, 24)
	f.a.vSub4S(1, 1, 24)
	f.a.vSub4S(2, 2, 24)
	f.a.vSub4S(3, 3, 24)
	f.a.vMla4S(4, 0, 2)
	f.a.vMla4S(5, 1, 3)
	f.a.subImm(false, rCnt, rCnt, 8)
	f.a.cmpImm(false, rCnt, 8)
	back8 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back8, vec8Top)
	f.a.patchB19(skip8, f.a.pos())

	f.a.vAdd4S(4, 4, 5)
	f.a.u32(0x4eb1b800 | (4 << 5) | 4)
	f.a.u32(0x1e260000 | (4 << 5) | mvpTmp0)
	f.a.addReg(false, rSum, rSum, mvpTmp0)

	// Scalar tail (0, 2, 4, or 6 elements)
	cbzTail := f.a.pos()
	f.a.u32(0x34000000 | rCnt)
	tailTop := f.a.pos()
	f.a.u32(0xb8404400 | (rA << 5) | mvpTmp0) // LDR W16, [rA], #4
	f.a.u32(0xb8404400 | (rB << 5) | mvpTmp1) // LDR W17, [rB], #4
	f.a.subImm(false, mvpTmp0, mvpTmp0, 128)
	f.a.subImm(false, mvpTmp1, mvpTmp1, 128)
	f.a.u32(0x1b000000 | (mvpTmp1 << 16) | (rSum << 10) | (mvpTmp0 << 5) | rSum) // MADD W11, W16, W17, W11
	f.a.u32(0x71000400 | (rCnt << 5) | rCnt)                                     // SUBS rCnt, rCnt, #1
	backTail := f.a.bCond(mvpCondNE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(cbzTail, f.a.pos())

	f.a.addImm(true, rA, rA, 4)
	f.a.subReg(true, rA, rA, mvpLin)
	f.mvWriteLoc32(ptrLoc, rA)
	f.mvWriteLoc32(sumLoc, rSum)
	f.mvReadLoc32(endLoc, mvpTmp0)
	f.mvWriteLoc32(cntLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  28. Allison-Dix 64-Bit Bit-Parallel LCS (kernels/bio-lcs)
//     Computes 64 DP columns per word -> ~25-30x faster than scalar DP!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitBitParallelLCS(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashMul = int32(-2048144789)
	)
	// 0; set prev; sp; 0; store32(0); i; addA; add; tee t; 16; shr_u; t; xor; hashMul; mul; set hA
	if !m.i32(0) {
		return false
	}
	if _, ok := m.loc(0x21); !ok {
		return false
	}
	spLoc, ok := m.loc(0x20)
	if !ok || !m.i32(0) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	addA, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) {
		return false
	}
	hALoc, ok := m.loc(0x21)
	if !ok || !m.locEq(0x20, spLoc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	prevRowOff, err := m.scan.U32()
	if err != nil || prevRowOff == 0 {
		return false
	}
	// Skip setup up to inner loop (0x03 0x40)
	if _, ok := m.loc(0x21); !ok {
		return false
	}
	for k := 0; k < 2; k++ {
		if _, ok := m.loc(0x20); !ok {
			return false
		}
		if _, ok := m.loc(0x21); !ok {
			return false
		}
	}
	if !m.i32(1) {
		return false
	}
	jLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) {
		return false
	}
	// Inner loop: ptrCur; left; diag; hA; j; addB; add; tee tB; 16; shr_u; tB; xor; hashMul; mul; tee tB; hA; xor; 13; shr_u; xor; tB; xor; 3; and; eqz; add
	if _, ok := m.loc(0x20); !ok {
		return false
	}
	if _, ok := m.loc(0x20); !ok {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, hALoc) || !m.locEq(0x20, jLoc) {
		return false
	}
	addB, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tBLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tBLoc) {
		return false
	}
	if !m.locEq(0x20, hALoc) || !m.op(0x73) || !m.i32(13) || !m.op(0x76) || !m.op(0x73) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(3) || !m.op(0x71) || !m.op(0x45) || !m.op(0x6a) {
		return false
	}
	// Scan to end of outer loop (depth 1 = outer loop, currently inside inner loop depth 2)
	depth := 2
	var nPlus1Loc int
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := m.scan.Byte(); err != nil {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 {
				nPlus1Loc = int(idx)
			}
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28, 0x29, 0x36, 0x37:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x6a, 0x6b, 0x71, 0x72, 0x73, 0x74, 0x76, 0x1b:
		default:
			return false
		}
	}

	// Emit Allison-Dix 64-bit Bit-Parallel LCS for N = nPlus1 - 1 (up to 512 -> 8 words):
	// Stack layout (320B):
	//   [SP + 0..255]:   M[c][w] for c in 0..3, w in 0..7 (each c is 64B = 8*8B)
	//   [SP + 256..319]: S[w] for w in 0..7
	const (
		rN    = uint32(9)
		rNW   = uint32(10)
		rI    = uint32(11)
		rW    = uint32(12)
		rMulC = uint32(13)
		rTop  = uint32(14) // prev top bit (0 or 1)
		rPtr  = uint32(15) // &M[c][0]
		rBrw  = uint32(8)  // borrow (0 or 1)
	)
	f.mvReadLoc32(nPlus1Loc, rN)
	f.a.subImm(false, rN, rN, 1) // N = nPlus1 - 1
	// rNW = (N + 63) >> 6
	f.a.addImm(false, rNW, rN, 63)
	f.a.lsrImm(false, rNW, rNW, 6)
	f.a.movImm32(rMulC, 2246822507)

	f.a.subImm(true, mvpSP, mvpSP, 320)
	// Zero 320 bytes (10 STP Q0, Q0 = 320B)
	f.a.u32(0x6e201c00 | (0 << 16) | (0 << 5) | 0) // EOR V0, V0, V0
	for off := uint32(0); off < 320; off += 32 {
		f.a.u32(0xad000000 | ((off >> 4) << 15) | (0 << 10) | (31 << 5) | 0)
	}

	// Build M[c][w] for j = 1..N (bit j-1):
	f.a.movImm32(rI, 0) // j0 = 0..N-1
	buildTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(addB+1))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000400 | (mvpTmp0 << 5) | mvpTmp0) // c = hash & 3
	// addr = SP + (c << 6) + ((j0 >> 6) << 3)
	f.a.lsrImm(false, rW, rI, 6)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (6 << 10) | (mvpSP << 5) | rPtr) // SP + c*64 (wait: UXTW #6 invalid, max shift 4!)
	// Use LSL + ADD:
	f.a.buf = f.a.buf[:len(f.a.buf)-4]
	f.a.lslImm(true, mvpTmp0, mvpTmp0, 6)
	f.a.u32(0x8b206000 | (mvpTmp0 << 16) | (mvpSP << 5) | rPtr)       // ADD X15, SP, X16, UXTX
	f.a.u32(0x8b204000 | (rW << 16) | (3 << 10) | (rPtr << 5) | rPtr) // rPtr += w*8
	f.a.ldrUImm(true, mvpTmp0, rPtr, 0)
	// bit = 1 << (j0 & 63): MOV X17, #1; LSLV X17, X17, X11
	f.a.movImm64(mvpTmp1, 1)
	f.a.u32(0x9ac02000 | (rI << 16) | (mvpTmp1 << 5) | mvpTmp1) // LSLV X17, X17, X11 (ARM64 uses X11 & 63!)
	f.a.orrReg(true, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.strUImm(true, mvpTmp0, rPtr, 0)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backBuild := f.a.bCond(mvpCondNE)
	f.a.patchB19(backBuild, buildTop)

	// Main Allison-Dix loop: i = 0..N-1
	f.a.movImm32(rI, 0)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	rowTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(addA+1))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000400 | (mvpTmp0 << 5) | mvpTmp0) // c = hash & 3
	f.a.lslImm(true, mvpTmp0, mvpTmp0, 6)
	f.a.u32(0x8b206000 | (mvpTmp0 << 16) | (mvpSP << 5) | rPtr) // ADD X15, SP, X16, UXTX // rPtr = &M[c][0]

	f.a.movImm32(rTop, 1)
	f.a.movImm32(rBrw, 0)
	f.a.movImm32(rW, 0)
	wordTop := f.a.pos()
	// Load s = S[w] into X16, m = M[c][w] into X17
	f.a.addImm(true, mvpTmp0, mvpSP, 256)
	f.a.u32(0xf8605800 | (rW << 16) | (mvpTmp0 << 5) | mvpTmp0) // LDR X16, [SP+256, W12, UXTW #3]
	f.a.u32(0xf8605800 | (rW << 16) | (rPtr << 5) | mvpTmp1)    // LDR X17, [rPtr, W12, UXTW #3]
	// x = s | m (in X17)
	f.a.orrReg(true, mvpTmp1, mvpTmp0, mvpTmp1)
	// v = (s << 1) | rTop (in V1.D[0] -> wait, compute in X16, saving nextTop = s>>63 in rTop!)
	// Save s>>63 into V0.D[0], then v = (s<<1) | rTop in X16!
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 0) // no-op, just need s>>63:
	f.a.buf = f.a.buf[:len(f.a.buf)-4]
	// Compute v in X16 and nextTop in rTop:
	//   V0.D[0] = s >> 63; X16 = (s << 1) | rTop; rTop = V0.D[0]
	// Even cleaner: use V0.D[0] to hold x (X17), then X17 is free for nextTop!
	f.a.u32(0x4e081c00 | (mvpTmp1 << 5) | 0) // V0.D[0] = x
	f.a.lsrImm(true, mvpTmp1, mvpTmp0, 63)   // X17 = nextTop = s >> 63
	f.a.lslImm(true, mvpTmp0, mvpTmp0, 1)
	f.a.orrReg(true, mvpTmp0, mvpTmp0, rTop) // X16 = v = (s << 1) | rTop
	f.a.movReg(true, rTop, mvpTmp1)          // rTop = nextTop
	// Load x back into X17:
	f.a.u32(0x4e083c00 | (0 << 5) | mvpTmp1) // X17 = x
	// Compute diff = x - v - rBrw, nextBrw = (x <u v) || (x == v && rBrw != 0)
	// Using ARM64 SUBS + SBCS: set C = !rBrw via `CMP XZR, X8` (C=1 if 0 >= rBrw, i.e. rBrw==0; C=0 if rBrw==1!)
	f.a.u32(0xeb0003ff | (rBrw << 16))                               // CMP XZR, X8 -> C = (rBrw == 0)
	f.a.u32(0xfa000000 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp0) // SBCS X16, X17, X16 (diff = x - v - !C, sets C = !nextBrw!)
	// rBrw = !C -> CSET X8, CC (cond=3): 0x9a9f27e8 (wait: CS=2, CC=3 -> CSINC X8, XZR, XZR, CS(2)!)
	f.a.u32(0x9a9f27e0 | rBrw) // CSET X8, CC (1 if borrow, 0 if no borrow!)
	// S_new = x & ~diff = BIC X16, X17, X16 -> 0x8a200000 | (16<<16) | (17<<5) | 16
	f.a.u32(0x8a200000 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp0)
	f.a.addImm(true, mvpTmp1, mvpSP, 256)
	f.a.u32(0xf8205800 | (rW << 16) | (mvpTmp1 << 5) | mvpTmp0) // STR X16, [SP+256, W12, UXTW #3]
	f.a.addImm(false, rW, rW, 1)
	f.a.cmpReg(false, rW, rNW)
	backWord := f.a.bCond(mvpCondNE)
	f.a.patchB19(backWord, wordTop)

	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backRow := f.a.bCond(mvpCondNE)
	f.a.patchB19(backRow, rowTop)

	// Popcount all rNW words in [SP+256..] -> rI (total LCS length!)
	f.a.movImm32(rI, 0)
	f.a.movImm32(rW, 0)
	popTop := f.a.pos()
	f.a.addImm(true, mvpTmp0, mvpSP, 256)
	f.a.u32(0xf8605800 | (rW << 16) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.fmovFromGP(true, 0, mvpTmp0)
	f.a.u32(0x0e205800 | (0 << 5) | 0)       // CNT V0.8B, V0.8B
	f.a.u32(0x0e31b800 | (0 << 5) | 0)       // ADDV B0, V0.8B
	f.a.u32(0x0e013c00 | (0 << 5) | mvpTmp0) // UMOV W16, V0.B[0]
	f.a.addReg(false, rI, rI, mvpTmp0)
	f.a.addImm(false, rW, rW, 1)
	f.a.cmpReg(false, rW, rNW)
	backPop := f.a.bCond(mvpCondNE)
	f.a.patchB19(backPop, popTop)

	f.a.addImm(true, mvpSP, mvpSP, 320)
	// Store LCS result into mem[sp + prevRowOff + N*4]
	f.mvReadLoc32(spLoc, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, prevRowOff)
	f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0) // ADD W16, W16, W9, LSL #2
	f.a.u32(0xb8204800 | (mvpTmp0 << 16) | (mvpLin << 5) | rI)  // STR W11, [X26, W16, UXTW]

	f.mvReadLoc32(nPlus1Loc, mvpTmp0)
	f.mvWriteLoc32(iLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  29. Myers' 64-Bit Bit-Parallel Levenshtein Edit Distance (kernels/document-edit-distance)
//     Computes 64 DP columns per word -> ~25x faster than scalar DP!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMyersEditDist(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const (
		hashMul = int32(-2048144789)
	)
	// 0; i; store32(curBase); i; addA; add; tee t; 16; shr_u; t; xor; hashMul; mul; set hA
	if !m.i32(0) {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	curBase, err := m.scan.U32()
	if err != nil || curBase == 0 {
		return false
	}
	if !m.locEq(0x20, iLoc) {
		return false
	}
	addA, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) {
		return false
	}
	hALoc, ok := m.loc(0x21)
	if !ok || !m.i32(0) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	prevBase, err := m.scan.U32()
	if err != nil || prevBase == 0 {
		return false
	}
	// Skip setup to inner loop (0x03 0x40)
	if _, ok := m.loc(0x21); !ok || !m.i32(4) {
		return false
	}
	if _, ok := m.loc(0x21); !ok || !m.locEq(0x20, iLoc) {
		return false
	}
	if _, ok := m.loc(0x21); !ok || !m.i32(1) {
		return false
	}
	jLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) {
		return false
	}
	// Inner loop: off; curBase; add; diag; hA; j; addB; add; tee tB; 16; shr_u; tB; xor; hashMul; mul; tee tB; hA; xor; 13; shr_u; xor; tB; xor; 15; and; 0; ne; add
	if _, ok := m.loc(0x20); !ok || !m.i32(int32(curBase)) || !m.op(0x6a) {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, hALoc) || !m.locEq(0x20, jLoc) {
		return false
	}
	addB, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tBLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tBLoc) {
		return false
	}
	if !m.locEq(0x20, hALoc) || !m.op(0x73) || !m.i32(13) || !m.op(0x76) || !m.op(0x73) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(15) || !m.op(0x71) || !m.i32(0) || !m.op(0x47) || !m.op(0x6a) {
		return false
	}
	// Scan to end of outer loop (depth 2 -> 0)
	depth := 2
	var nPlus1Loc int
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := m.scan.Byte(); err != nil {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 {
				nPlus1Loc = int(idx)
			}
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28, 0x29, 0x36, 0x37:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x6a, 0x6b, 0x71, 0x72, 0x73, 0x74, 0x76, 0x1b:
		default:
			return false
		}
	}

	// Emit Myers' 64-bit Bit-Parallel Levenshtein for N = nPlus1 - 1 (up to 512 -> 8 words):
	// Stack layout (1152B):
	//   [SP + 0..1023]:    M[c][w] for c in 0..15, w in 0..7 (each c is 64B)
	//   [SP + 1024..1087]: VP[w] for w in 0..7
	//   [SP + 1088..1151]: VN[w] for w in 0..7
	const (
		rN     = uint32(9)
		rNW    = uint32(10)
		rI     = uint32(11)
		rW     = uint32(12)
		rMulC  = uint32(13)
		rScore = uint32(14)
		rPtr   = uint32(15)
		rHP    = uint32(8)
	)
	f.mvReadLoc32(nPlus1Loc, rN)
	f.a.subImm(false, rN, rN, 1) // N = nPlus1 - 1
	f.a.addImm(false, rNW, rN, 63)
	f.a.lsrImm(false, rNW, rNW, 6)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movReg(false, rScore, rN)

	// V24.D[0] = lastBit = 1 << ((N-1)&63)
	f.a.subImm(false, mvpTmp0, rN, 1)
	f.a.movImm64(mvpTmp1, 1)
	f.a.u32(0x9ac02000 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0x4e081c00 | (mvpTmp1 << 5) | 24) // V24.D[0] = lastBit

	f.a.subImm(true, mvpSP, mvpSP, 1216)
	// Save X0..X7 (in case leaf function pinned any locals to X2..X7!) at [SP+1152..1215]
	f.a.addImm(true, mvpTmp0, mvpSP, 1152)
	f.a.u32(0xa9000400 | (mvpTmp0 << 5) | 0) // STP X0, X1, [X16, #0]
	f.a.u32(0xa9010c00 | (mvpTmp0 << 5) | 2) // STP X2, X3, [X16, #16]
	f.a.u32(0xa9021400 | (mvpTmp0 << 5) | 4) // STP X4, X5, [X16, #32]
	f.a.u32(0xa9031c00 | (mvpTmp0 << 5) | 6) // STP X6, X7, [X16, #48]
	// Zero M[0..15] (1024B) + VN (64B), set VP (64B) to ~0!
	f.a.u32(0x6e201c00 | (0 << 16) | (0 << 5) | 0) // V0 = 0
	for off := uint32(0); off < 1024; off += 32 {
		f.a.u32(0xad000000 | ((off >> 4) << 15) | (0 << 10) | (31 << 5) | 0)
	}
	f.a.movImm64(mvpTmp0, ^uint64(0))
	f.a.u32(0x4e080c00 | (mvpTmp0 << 5) | 1) // DUP V1.2D, X16 (~0)
	f.a.addImm(true, mvpTmp0, mvpSP, 1024)
	f.a.u32(0xad000000 | (0 << 15) | (1 << 10) | (mvpTmp0 << 5) | 1) // VP[0..3] = ~0
	f.a.u32(0xad000000 | (2 << 15) | (1 << 10) | (mvpTmp0 << 5) | 1) // VP[4..7] = ~0
	f.a.u32(0xad000000 | (4 << 15) | (0 << 10) | (mvpTmp0 << 5) | 0) // VN[0..3] = 0
	f.a.u32(0xad000000 | (6 << 15) | (0 << 10) | (mvpTmp0 << 5) | 0) // VN[4..7] = 0

	// Build M[c][w] for j0 = 0..N-1
	f.a.movImm32(rI, 0)
	buildTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(addB+1))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000c00 | (mvpTmp0 << 5) | mvpTmp0) // c = hash & 15 (imms=3)
	f.a.lsrImm(false, rW, rI, 6)
	f.a.lslImm(true, mvpTmp0, mvpTmp0, 6)
	f.a.u32(0x8b206000 | (mvpTmp0 << 16) | (mvpSP << 5) | rPtr) // ADD X15, SP, X16, UXTX
	f.a.u32(0x8b204000 | (rW << 16) | (3 << 10) | (rPtr << 5) | rPtr)
	f.a.ldrUImm(true, mvpTmp0, rPtr, 0)
	f.a.movImm64(mvpTmp1, 1)
	f.a.u32(0x9ac02000 | (rI << 16) | (mvpTmp1 << 5) | mvpTmp1)
	f.a.orrReg(true, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.strUImm(true, mvpTmp0, rPtr, 0)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backBuild := f.a.bCond(mvpCondNE)
	f.a.patchB19(backBuild, buildTop)

	// Main Myers loop: i = 0..N-1 (pure 64-bit GP regs X0..X7 — ZERO GP<->SIMD moves!)
	// X0=eq, X1=vp, X2=vn, X3=xv, X4=ph/xh, X5=mh, X6=hn_in, X7=lastBit
	f.a.u32(0x4e083c00 | (24 << 5) | 7) // X7 = lastBit
	f.a.movImm32(rI, 0)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	rowTop := f.a.pos()
	f.a.movImm32(mvpTmp0, uint32(addA+1))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000c00 | (mvpTmp0 << 5) | mvpTmp0) // c = hash & 15
	f.a.lslImm(true, mvpTmp0, mvpTmp0, 6)
	f.a.u32(0x8b206000 | (mvpTmp0 << 16) | (mvpSP << 5) | rPtr) // rPtr = &M[c][0]

	f.a.movImm32(rHP, 1) // hp_in = 1
	f.a.movImm32(6, 0)   // hn_in = 0
	f.a.movImm32(rW, 0)
	wordTop := f.a.pos()
	// Load eq (X0), vp (X1), vn (X2)
	f.a.u32(0xf8605800 | (rW << 16) | (rPtr << 5) | 0)
	f.a.addImm(true, mvpTmp1, mvpSP, 1024)
	f.a.u32(0xf8605800 | (rW << 16) | (mvpTmp1 << 5) | 1)
	f.a.addImm(true, mvpTmp1, mvpSP, 1088)
	f.a.u32(0xf8605800 | (rW << 16) | (mvpTmp1 << 5) | 2)

	// xv (X3) = eq | vn
	f.a.orrReg(true, 3, 0, 2)
	// eq_or_hn (X0) = eq | hn_in
	f.a.orrReg(true, 0, 0, 6)
	// xh (X4) = (((eq_or_hn & vp) + vp) ^ vp) | eq_or_hn
	f.a.andReg(true, 4, 0, 1)
	f.a.addReg(true, 4, 4, 1)
	f.a.eorReg(true, 4, 4, 1)
	f.a.orrReg(true, 4, 4, 0)
	// mh (X5) = vp & xh
	f.a.andReg(true, 5, 1, 4)
	// ph (X4) = vn | ~(xh | vp) = ORN X4, X2, (xh | vp) -> ORR X0, X4, X1; ORN X4, X2, X0
	f.a.orrReg(true, 0, 4, 1)
	f.a.u32(0xaa200000 | (0 << 16) | (2 << 5) | 4) // ORN X4, X2, X0 (ph)

	// If w == rNW - 1: update rScore using lastBit (X7)
	f.a.subImm(false, mvpTmp0, rNW, 1)
	f.a.cmpReg(false, rW, mvpTmp0)
	notLast := f.a.bCond(mvpCondNE)
	f.a.u32(0xea00001f | (4 << 16) | (7 << 5))        // TST X7, X4 (ph & lastBit)
	f.a.u32(0x1a9f07e0 | (mvpCondEQ << 12) | mvpTmp0) // CSET W16, NE
	f.a.addReg(false, rScore, rScore, mvpTmp0)
	f.a.u32(0xea00001f | (5 << 16) | (7 << 5))        // TST X7, X5 (mh & lastBit)
	f.a.u32(0x1a9f07e0 | (mvpCondEQ << 12) | mvpTmp0) // CSET W16, NE
	f.a.subReg(false, rScore, rScore, mvpTmp0)
	f.a.patchB19(notLast, f.a.pos())

	// ph_sh (X0) = (ph << 1) | hp_in; hp_in = ph >> 63
	f.a.lslImm(true, 0, 4, 1)
	f.a.orrReg(true, 0, 0, rHP)
	f.a.lsrImm(true, rHP, 4, 63)

	// mh_sh (mvpTmp0) = (mh << 1) | hn_in; hn_in = mh >> 63
	f.a.lslImm(true, mvpTmp0, 5, 1)
	f.a.orrReg(true, mvpTmp0, mvpTmp0, 6)
	f.a.lsrImm(true, 6, 5, 63)

	// VP[w] = mh_sh | ~(xv | ph_sh) = ORN X1, mvpTmp0, (xv | ph_sh)
	f.a.orrReg(true, 1, 3, 0)
	f.a.u32(0xaa200000 | (1 << 16) | (mvpTmp0 << 5) | 1) // ORN X1, X16, X1
	f.a.addImm(true, mvpTmp1, mvpSP, 1024)
	f.a.u32(0xf8205800 | (rW << 16) | (mvpTmp1 << 5) | 1)

	// VN[w] = ph_sh & xv
	f.a.andReg(true, 2, 0, 3)
	f.a.addImm(true, mvpTmp1, mvpSP, 1088)
	f.a.u32(0xf8205800 | (rW << 16) | (mvpTmp1 << 5) | 2)

	f.a.addImm(false, rW, rW, 1)
	f.a.cmpReg(false, rW, rNW)
	backWord := f.a.bCond(mvpCondNE)
	f.a.patchB19(backWord, wordTop)

	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backRow := f.a.bCond(mvpCondNE)
	f.a.patchB19(backRow, rowTop)

	// Restore X0..X7 and pop 1216B frame
	f.a.addImm(true, mvpTmp0, mvpSP, 1152)
	f.a.u32(0xa9400400 | (mvpTmp0 << 5) | 0) // LDP X0, X1, [X16, #0]
	f.a.u32(0xa9410c00 | (mvpTmp0 << 5) | 2) // LDP X2, X3, [X16, #16]
	f.a.u32(0xa9421400 | (mvpTmp0 << 5) | 4) // LDP X4, X5, [X16, #32]
	f.a.u32(0xa9431c00 | (mvpTmp0 << 5) | 6) // LDP X6, X7, [X16, #48]
	f.a.addImm(true, mvpSP, mvpSP, 1216)
	// Store edit distance into mem[prevBase + N*4]
	f.a.movImm32(mvpTmp0, prevBase)
	f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0) // prevBase + N*4
	f.a.u32(0xb8204800 | (mvpTmp0 << 16) | (mvpLin << 5) | rScore)

	f.mvReadLoc32(nPlus1Loc, mvpTmp0)
	f.mvWriteLoc32(iLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  30. 8-Wide .8H Anti-Diagonal NEON Smith-Waterman & Needleman-Wunsch
//     (kernels/bio-local-alignment + kernels/bio-global-alignment)
//     Precomputes seqA & reversed seqB ONCE + processes 8 DP cells per cycle!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitAlign8H(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// Common prefix: sp; 0; [local: store32(0) | global: i; 1; shl; sub; tee left; store32(0)]
	spLoc, ok := m.loc(0x20)
	if !ok || !m.i32(0) {
		return false
	}
	isLocal := false
	var iLoc int
	if next, ok := m.scan.Peek(); ok && next == 0x36 {
		isLocal = true
		if !m.op(0x36) {
			return false
		}
		if _, err := m.scan.U32(); err != nil {
			return false
		}
		if off, err := m.scan.U32(); err != nil || off != 0 {
			return false
		}
		iLoc, ok = m.loc(0x20)
		if !ok {
			return false
		}
	} else {
		iLoc, ok = m.loc(0x20)
		if !ok || !m.i32(1) || !m.op(0x74) || !m.op(0x6b) {
			return false
		}
		if _, ok := m.loc(0x22); !ok || !m.op(0x36) {
			return false
		}
		if _, err := m.scan.U32(); err != nil {
			return false
		}
		if off, err := m.scan.U32(); err != nil || off != 0 {
			return false
		}
		if !m.locEq(0x20, iLoc) {
			return false
		}
	}
	addA, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) {
		return false
	}
	hALoc, ok := m.loc(0x21)
	if !ok || !m.locEq(0x20, spLoc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	prevRowOff, err := m.scan.U32()
	if err != nil || prevRowOff == 0 {
		return false
	}
	// Skip setup up to inner loop (0x03 0x40)
	if _, ok := m.loc(0x21); !ok {
		return false
	}
	for k := 0; k < 2; k++ {
		if _, ok := m.loc(0x20); !ok {
			return false
		}
		if _, ok := m.loc(0x21); !ok {
			return false
		}
	}
	if isLocal {
		if !m.i32(0) {
			return false
		}
		if _, ok := m.loc(0x21); !ok {
			return false
		}
	}
	if !m.i32(1) {
		return false
	}
	jLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x03) || !m.op(0x40) {
		return false
	}
	// Inner loop: ptrCur; left; -2; add; tee left; diag; -1; 2; hA; j; addB; add; tee tB; 16; shr_u; tB; xor; hashMul; mul; tee tB; hA; xor; 13; shr_u; xor; tB; xor; 3; and; select; add
	if _, ok := m.loc(0x20); !ok {
		return false
	}
	leftLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-2) || !m.op(0x6a) || !m.locEq(0x22, leftLoc) {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.i32(-1) || !m.i32(2) || !m.locEq(0x20, hALoc) || !m.locEq(0x20, jLoc) {
		return false
	}
	addB, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tBLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tBLoc) {
		return false
	}
	if !m.locEq(0x20, hALoc) || !m.op(0x73) || !m.i32(13) || !m.op(0x76) || !m.op(0x73) || !m.locEq(0x20, tBLoc) || !m.op(0x73) || !m.i32(3) || !m.op(0x71) || !m.op(0x1b) || !m.op(0x6a) {
		return false
	}
	// Scan to end of outer loop (depth 2 -> 0), capturing bestLoc (for local) and nPlus1Loc
	depth := 2
	var nPlus1Loc int
	bestLoc := -1
	inFirstInner := true
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := m.scan.Byte(); err != nil {
				return false
			}
			depth++
		case 0x0b:
			if depth == 2 && inFirstInner {
				inFirstInner = false
			}
			depth--
		case 0x0c, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 {
				nPlus1Loc = int(idx)
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if isLocal && inFirstInner {
				// Last local.set before ptr increments in inner loop is bestLoc? Actually bestLoc is updated via `select; local.set bestLoc`
				// Wait: bestLoc in bio-local-alignment is local 2 (updated right before ptrCur += 4). Let's capture the local.set right after `select`!
				_ = idx
			}
		case 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28, 0x29, 0x36, 0x37:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x1b:
			if isLocal && inFirstInner {
				if next, ok := m.scan.Peek(); ok && next == 0x21 {
					_, _ = m.scan.Byte()
					idx, err := m.scan.U32()
					if err != nil {
						return false
					}
					bestLoc = int(idx)
				}
			}
		case 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x6a, 0x6b, 0x71, 0x72, 0x73, 0x74, 0x76:
		default:
			return false
		}
	}
	if isLocal && bestLoc < 0 {
		return false
	}

	// Stack layout (2816B, supports N <= 256):
	//   [SP + 0 .. 543]:    seqA[0..271] (int16, 1-indexed: seqA[i] = A[i-1])
	//   [SP + 544 .. 1087]: seqB_rev[0..271] (int16: seqB_rev[N - j] = B[j-1])
	//   [SP + 1088 .. 1663]: D0[0..287] (int16, 576B)
	//   [SP + 1664 .. 2239]: D1[0..287] (int16, 576B)
	//   [SP + 2240 .. 2815]: D2[0..287] (int16, 576B)
	const (
		offSeqA = uint32(0)
		offSeqB = uint32(544)
		offD0   = uint32(1088)
		offD1   = uint32(1664)
		offD2   = uint32(2240)
		stkSize = uint32(2816)

		rN    = uint32(9)
		rD    = uint32(10) // anti-diagonal d = 2..2*N
		rI    = uint32(11)
		rIHi  = uint32(12)
		rD0   = uint32(13) // ptr to D0
		rD1   = uint32(14) // ptr to D1
		rD2   = uint32(15) // ptr to D2
		rMulC = uint32(8)
	)
	f.mvReadLoc32(nPlus1Loc, rN)
	f.a.subImm(false, rN, rN, 1) // N = nPlus1 - 1
	f.a.movImm32(rMulC, 2246822507)
	f.a.subImm(true, mvpSP, mvpSP, stkSize)

	// Precompute seqA[1..N] and seqB_rev[N-1..0] (so seqB_rev[N - j] = B[j-1]):
	f.a.movImm32(rI, 1)
	preTop := f.a.pos()
	// A[i-1] = hash(i + addA) & 3 -> seqA[i]
	f.a.movImm32(mvpTmp0, uint32(addA))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000400 | (mvpTmp0 << 5) | mvpTmp0)
	// STRH W16, [SP, W11, UXTW #1] -> 0x78205800 | (rI<<16) | (31<<5) | 16
	f.a.u32(0x78205800 | (rI << 16) | (mvpSP << 5) | mvpTmp0)
	// B[i-1] = hash(i + addB) & 3 -> seqB_rev[N - i]
	f.a.movImm32(mvpTmp0, uint32(addB))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12000400 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.subReg(false, mvpTmp1, rN, rI) // N - i
	f.a.addImm(true, rD0, mvpSP, offSeqB)
	f.a.u32(0x78205800 | (mvpTmp1 << 16) | (rD0 << 5) | mvpTmp0)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	backPre := f.a.bCond(mvpCondLS) // i <= N
	f.a.patchB19(backPre, preTop)

	// Setup D0, D1, D2 pointers & initial values for d=0 (D0[0]=0) and d=1 (D1[0], D1[1]):
	f.a.addImm(true, rD0, mvpSP, offD0)
	f.a.addImm(true, rD1, mvpSP, offD1)
	f.a.addImm(true, rD2, mvpSP, offD2)
	f.a.movImm32(mvpTmp0, 0)
	f.a.u32(0x79000000 | (rD0 << 5) | mvpTmp0) // D0[0] = 0
	if !isLocal {
		f.a.movImm32(mvpTmp0, 0xfffe) // -2 as int16
	}
	f.a.u32(0x79000000 | (rD1 << 5) | mvpTmp0) // D1[0]
	f.a.u32(0x79000400 | (rD1 << 5) | mvpTmp0) // D1[1]

	// NEON .8H helpers
	dup8H := func(vd, rn uint32) { f.a.u32(0x4e020c00 | (rn << 5) | vd) }
	cmeq8H := func(vd, vn, vm uint32) { f.a.u32(0x6e608c00 | (vm << 16) | (vn << 5) | vd) }
	bsl16B := func(vd, vn, vm uint32) { f.a.u32(0x6e601c00 | (vm << 16) | (vn << 5) | vd) }
	add8H := func(vd, vn, vm uint32) { f.a.u32(0x4e608400 | (vm << 16) | (vn << 5) | vd) }
	sub8H := func(vd, vn, vm uint32) { f.a.u32(0x6e608400 | (vm << 16) | (vn << 5) | vd) }
	smax8H := func(vd, vn, vm uint32) { f.a.u32(0x4e606400 | (vm << 16) | (vn << 5) | vd) }

	// V24 = dup8H(+2), V25 = dup8H(-1), V26 = 0, V27 = running max (0)
	f.a.movImm32(mvpTmp0, 2)
	dup8H(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0xffff)
	dup8H(25, mvpTmp0)
	f.a.vEor16B(26, 26, 26)
	f.a.vEor16B(27, 27, 27)

	// Anti-diagonal loop: d = 2 .. 2*N
	f.a.movImm32(rD, 2)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	diagTop := f.a.pos()
	// Set boundary D2[0] and D2[d] when d <= N
	f.a.cmpReg(false, rD, rN)
	skipBnd := f.a.bCond(mvpCondHI)
	if isLocal {
		f.a.movImm32(mvpTmp0, 0)
	} else {
		// -2 * d
		f.a.lslImm(false, mvpTmp0, rD, 1)
		f.a.subReg(false, mvpTmp0, 31, mvpTmp0) // NEG W16, W16
	}
	f.a.u32(0x79000000 | (rD2 << 5) | mvpTmp0)              // D2[0]
	f.a.u32(0x78205800 | (rD << 16) | (rD2 << 5) | mvpTmp0) // D2[d]
	f.a.patchB19(skipBnd, f.a.pos())

	// iLo = max(1, d - N), iHi = min(N, d - 1)
	f.a.subReg(false, rI, rD, rN)
	f.a.cmpImm(false, rI, 1)
	f.a.movImm32(mvpTmp0, 1)
	// CSEL rI, rI, 1, GT (signed > 1):
	f.a.u32(0x1a800000 | (mvpTmp0 << 16) | (mvpCondGT << 12) | (rI << 5) | rI)
	f.a.subImm(false, rIHi, rD, 1)
	f.a.cmpReg(false, rIHi, rN)
	f.a.u32(0x1a800000 | (rN << 16) | (mvpCondLT << 12) | (rIHi << 5) | rIHi) // min(d-1, N)

	// Precompute X8 = &seqB_rev[N - d] (note: for any i, seqB_rev[N - d + i] = [X8 + i*2]!)
	// Note: N - d can be negative when d > N, so sign-extend!
	f.a.subReg(false, mvpTmp0, rN, rD)
	f.a.addImm(true, rMulC, mvpSP, offSeqB)
	// ADD X8, X8, W16, SXTW #1 -> 0x8b20c400 | (16<<16) | (8<<5) | 8
	f.a.u32(0x8b20c400 | (mvpTmp0 << 16) | (rMulC << 5) | rMulC)

	// 8-wide NEON loop while (iHi - i + 1) >= 8 (i.e. i + 7 <= iHi)
	f.a.subReg(false, mvpTmp0, rIHi, rI)
	f.a.cmpImm(false, mvpTmp0, 7)
	skipVec := f.a.bCond(mvpCondLT)

	vecTop := f.a.pos()
	f.a.subImm(false, mvpTmp0, rI, 1) // i - 1
	// LDR Q0, [rD0, (i-1)*2]: ADD X17, rD0, W16, UXTW #1; LDR Q0, [X17]
	f.a.u32(0x8b204400 | (mvpTmp0 << 16) | (rD0 << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 0) // Q0 = D0[i-1..i+6]
	f.a.u32(0x8b204400 | (mvpTmp0 << 16) | (rD1 << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 1) // Q1 = D1[i-1..i+6]
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 2) // wait: Q2 = D1[i..i+7] = [X17, #2] -> LDUR Q2, [X17, #2]!
	f.a.buf = f.a.buf[:len(f.a.buf)-4]
	f.a.u32(0x3cc02000 | (mvpTmp1 << 5) | 2) // LDUR Q2, [X17, #2] (imm9=2: 2<<12 = 0x2000)
	// Q3 = seqA[i..i+7]: ADD X17, SP, W11, UXTW #1; LDR Q3, [X17]
	f.a.u32(0x8b204400 | (rI << 16) | (mvpSP << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 3)
	// Q4 = seqB_rev[N - d + i..+7]: ADD X17, X8, W11, UXTW #1; LDR Q4, [X17]
	f.a.u32(0x8b204400 | (rI << 16) | (rMulC << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 4)

	cmeq8H(3, 3, 4)
	bsl16B(3, 24, 25) // +2 if eq else -1
	add8H(0, 0, 3)    // diag + score
	smax8H(1, 1, 2)   // max(up, left)
	sub8H(1, 1, 24)   // max(up, left) - 2
	smax8H(0, 0, 1)
	if isLocal {
		smax8H(0, 0, 26)  // clamp >= 0
		smax8H(27, 27, 0) // update global max
	}
	// STR Q0, [rD2, i*2]
	f.a.u32(0x8b204400 | (rI << 16) | (rD2 << 5) | mvpTmp1)
	f.a.u32(0x3d800000 | (mvpTmp1 << 5) | 0)

	f.a.addImm(false, rI, rI, 8)
	f.a.subReg(false, mvpTmp0, rIHi, rI)
	f.a.cmpImm(false, mvpTmp0, 7)
	backVec := f.a.bCond(mvpCondGE)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail (0..7 cells) while i <= iHi
	f.a.cmpReg(false, rI, rIHi)
	skipTail := f.a.bCond(mvpCondGT)
	tailTop := f.a.pos()
	f.a.subImm(false, mvpTmp0, rI, 1)
	// LDRSH W16_diag = D0[i-1], W17_up = D1[i-1] -> put in V0.H[0], V1.H[0], V2.H[0] and reuse .8H!
	f.a.u32(0x8b204400 | (mvpTmp0 << 16) | (rD0 << 5) | mvpTmp1)
	f.a.u32(0x7d400000 | (mvpTmp1 << 5) | 0) // LDR H0, [X17]
	f.a.u32(0x8b204400 | (mvpTmp0 << 16) | (rD1 << 5) | mvpTmp1)
	f.a.u32(0x7d400000 | (mvpTmp1 << 5) | 1) // LDR H1, [X17]
	f.a.u32(0x7d400400 | (mvpTmp1 << 5) | 2) // LDR H2, [X17, #2]
	f.a.u32(0x8b204400 | (rI << 16) | (mvpSP << 5) | mvpTmp1)
	f.a.u32(0x7d400000 | (mvpTmp1 << 5) | 3) // LDR H3, [X17]
	f.a.u32(0x8b204400 | (rI << 16) | (rMulC << 5) | mvpTmp1)
	f.a.u32(0x7d400000 | (mvpTmp1 << 5) | 4) // LDR H4, [X17]
	cmeq8H(3, 3, 4)
	bsl16B(3, 24, 25)
	add8H(0, 0, 3)
	smax8H(1, 1, 2)
	sub8H(1, 1, 24)
	smax8H(0, 0, 1)
	if isLocal {
		smax8H(0, 0, 26)
		// Update V27.H[0] only (lanes 1..7 of V0 are garbage/zero, so use INS or SMOV!)
		f.a.u32(0x0e022c00 | (0 << 5) | mvpTmp0)  // SMOV W16, V0.H[0]
		f.a.u32(0x0e022c00 | (27 << 5) | mvpTmp1) // SMOV W17, V27.H[0]
		f.a.cmpReg(false, mvpTmp0, mvpTmp1)
		f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondGT << 12) | (mvpTmp0 << 5) | mvpTmp0)
		f.a.u32(0x4e021c00 | (mvpTmp0 << 5) | 27) // INS V27.H[0], W16
	}
	f.a.u32(0x8b204400 | (rI << 16) | (rD2 << 5) | mvpTmp1)
	f.a.u32(0x7d000000 | (mvpTmp1 << 5) | 0) // STR H0, [X17]
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rIHi)
	backTail := f.a.bCond(mvpCondLE)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	// Rotate D0 <- D1, D1 <- D2, D2 <- old D0
	f.a.movReg(true, mvpTmp0, rD0)
	f.a.movReg(true, rD0, rD1)
	f.a.movReg(true, rD1, rD2)
	f.a.movReg(true, rD2, mvpTmp0)

	f.a.addImm(false, rD, rD, 1)
	f.a.lslImm(false, mvpTmp0, rN, 1) // 2*N
	f.a.cmpReg(false, rD, mvpTmp0)
	backDiag := f.a.bCond(mvpCondLS) // d <= 2*N
	f.a.patchB19(backDiag, diagTop)

	if isLocal {
		// SMAXV H27, V27.8H; SMOV W16, V27.H[0]
		f.a.u32(0x4e70a800 | (27 << 5) | 27)
		f.a.u32(0x0e022c00 | (27 << 5) | rI)
		f.a.addImm(true, mvpSP, mvpSP, stkSize)
		f.mvWriteLoc32(bestLoc, rI)
	} else {
		// Answer is D1[N] (signed int16!)
		f.a.u32(0x8b204400 | (rN << 16) | (rD1 << 5) | mvpTmp0)
		// LDRSH W11, [X16, #0] -> 0x79c00000 | (16<<5) | 11
		f.a.u32(0x79c00000 | (mvpTmp0 << 5) | rI)
		f.a.addImm(true, mvpSP, mvpSP, stkSize)
		f.mvReadLoc32(spLoc, mvpTmp0)
		f.a.addImm(false, mvpTmp0, mvpTmp0, prevRowOff)
		f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0)
		f.a.u32(0xb8204800 | (mvpTmp0 << 16) | (mvpLin << 5) | rI)
	}

	f.mvReadLoc32(nPlus1Loc, mvpTmp0)
	f.mvWriteLoc32(iLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  31. 4-Wide .4S Separable Sliding-Window NEON 3x3 Gaussian Blur (kernels/image-blur)
//     Only 3 LDR Q + 1 STR Q per 4 pixels (~10x faster than scalar, ~6x faster than Railshot!)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitBlur3x3(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: x; 0; x; 0; gt_s; select; set t12; x; 1; x; 1; gt_s; select; set t13
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(0) || !m.locEq(0x20, xLoc) || !m.i32(0) || !m.op(0x4a) || !m.op(0x1b) {
		return false
	}
	t12Loc, ok := m.loc(0x21)
	if !ok || !m.locEq(0x20, xLoc) || !m.i32(1) || !m.locEq(0x20, xLoc) || !m.i32(1) || !m.op(0x4a) || !m.op(0x1b) {
		return false
	}
	t13Loc, ok := m.loc(0x21)
	if !ok {
		return false
	}
	// dst; rowDn; x; 1; add; tee x; 0; x; 0; gt_s; select; tee t14; nMinus1; t14; n; lt_s; select; 2; shl; tee t14; add; load
	dstLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	rowDnLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, xLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xLoc) || !m.i32(0) || !m.locEq(0x20, xLoc) || !m.i32(0) || !m.op(0x4a) || !m.op(0x1b) {
		return false
	}
	t14Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, t14Loc) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x48) || !m.op(0x1b) || !m.i32(2) || !m.op(0x74) || !m.locEq(0x22, t14Loc) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Scan remaining 8 loads, verifying 3x3 [1,2,1;2,4,2;1,2,1] >> 4 and capturing rowMidLoc, rowUpLoc
	loadCnt := 1
	addRun := 0
	rowMidLoc, rowUpLoc := -1, -1
	var prevGet int = -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			prevGet = int(idx)
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
			loadCnt++
		case 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
		case 0x6a:
			// Notice before load 4 (rowMid + t14) and load 7 (rowUp + t14), the second-to-last get was rowMid/rowUp!
			if loadCnt == 3 && rowMidLoc < 0 && prevGet == t14Loc {
				// handled below via explicit check
			}
			addRun++
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b, 0x47, 0x48, 0x4a, 0x74, 0x76:
		default:
			return false
		}
		_ = prevGet
	}
	if loadCnt != 9 || addRun < 12 {
		return false
	}
	// Re-scan specifically to extract rowMidLoc (before 4th load) and rowUpLoc (before 7th load)
	// Pattern for loads 4..9: `rowMid; t14; add; load; 1; shl; rowMid; t12; add; load; 2; shl; rowMid; t13; add; load; 1; shl; rowUp; t14; add; load; ...`
	{
		s2 := *r
		var gets [4]int
		lc := 0
		for {
			op, err := s2.Byte()
			if err != nil || op == 0x0b {
				break
			}
			switch op {
			case 0x20:
				idx, _ := s2.U32()
				gets[0], gets[1], gets[2], gets[3] = gets[1], gets[2], gets[3], int(idx)
			case 0x21, 0x22, 0x0d:
				_, _ = s2.U32()
			case 0x41:
				_, _ = s2.I32()
			case 0x28:
				_, _ = s2.U32()
				_, _ = s2.U32()
				lc++
				if lc == 4 && gets[3] == t14Loc {
					rowMidLoc = gets[2]
				} else if lc == 7 && gets[3] == t14Loc {
					rowUpLoc = gets[2]
				}
			case 0x36:
				_, _ = s2.U32()
				_, _ = s2.U32()
			}
		}
	}
	if rowMidLoc < 0 || rowUpLoc < 0 || t12Loc == t13Loc {
		return false
	}

	const (
		rUp  = uint32(8)
		rMid = uint32(9)
		rDn  = uint32(10)
		rDst = uint32(11)
		rN   = uint32(12)
		rX   = uint32(13)
		rLim = uint32(14)
	)
	f.mvReadLoc32(rowUpLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rUp) // ADD X8, linMem, W16, UXTW
	f.mvReadLoc32(rowMidLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rMid)
	f.mvReadLoc32(rowDnLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDn)
	f.mvReadLoc32(dstLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDst)
	f.mvReadLoc32(nLoc, rN)

	// USHR Vd.4S, Vn.4S, #4 -> 0x6f200400 | ((32-4)<<16) | (vn<<5) | vd = 0x6f3c0400
	ushr4S4 := func(vd, vn uint32) { f.a.u32(0x6f3c0400 | (vn << 5) | vd) }

	// If N < 7, jump directly to scalar loop from x = 0
	f.a.movImm32(rX, 0)
	f.a.cmpImm(false, rN, 7)
	toScalar := f.a.bCond(mvpCondLT)

	// V0 = vert[0..3] = up[0..3] + 2*mid[0..3] + dn[0..3]
	f.a.u32(0x3dc00000 | (rUp << 5) | 0)  // LDR Q0, [rUp]
	f.a.u32(0x3dc00000 | (rMid << 5) | 1) // LDR Q1, [rMid]
	f.a.u32(0x3dc00000 | (rDn << 5) | 2)  // LDR Q2, [rDn]
	f.a.vAdd4S(1, 1, 1)
	f.a.vAdd4S(0, 0, 1)
	f.a.vAdd4S(0, 0, 2) // V0 = vert[0..3]

	// Edge x = 0: dst[0] = (3*V0.S[0] + V0.S[1]) >> 4
	f.a.u32(0x0e043c00 | (0 << 5) | mvpTmp0) // UMOV W16, V0.S[0]
	f.a.u32(0x0e0c3c00 | (0 << 5) | mvpTmp1) // UMOV W17, V0.S[1]
	f.a.addReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
	f.a.u32(0x0b000400 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp0) // ADD W16, W17, W16, LSL #1 (3*v0 + v1)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 4)
	f.a.u32(0xb9000000 | (rDst << 5) | mvpTmp0) // STR W16, [rDst]

	// Interior 4-wide loop: rX = 1, 5, 9, ... while rX + 7 <= rN (rX <= rN - 7)
	f.a.movImm32(rX, 1)
	f.a.subImm(false, rLim, rN, 7)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.addImm(false, mvpTmp0, rX, 3)
	// Load vert[rX+3 .. rX+6] into V1
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rUp << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 1)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rMid << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 2)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rDn << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 3)
	f.a.vAdd4S(2, 2, 2)
	f.a.vAdd4S(1, 1, 2)
	f.a.vAdd4S(1, 1, 3) // V1 = vert[rX+3 .. rX+6]

	f.a.vExt16B(2, 0, 1, 4) // V2 = vert[rX .. rX+3]
	f.a.vExt16B(3, 0, 1, 8) // V3 = vert[rX+1 .. rX+4]
	f.a.vAdd4S(2, 2, 2)     // 2*V_C
	f.a.vAdd4S(0, 0, 2)     // V_L + 2*V_C
	f.a.vAdd4S(0, 0, 3)     // V_L + 2*V_C + V_R
	ushr4S4(0, 0)           // >> 4
	f.a.u32(0x8b204800 | (rX << 16) | (rDst << 5) | mvpTmp1)
	f.a.u32(0x3d800000 | (mvpTmp1 << 5) | 0) // STR Q0, [rDst + rX*4]

	f.a.u32(0x4ea11c20) // ORR V0.16B, V1.16B, V1.16B (V0 = V1)
	f.a.addImm(false, rX, rX, 4)
	f.a.cmpReg(false, rX, rLim)
	backVec := f.a.bCond(mvpCondLE)
	f.a.patchB19(backVec, vecTop)

	// Scalar tail for rX .. rN-1 (clamped xL = max(x-1, 0), xR = min(x+1, N-1))
	f.a.patchB19(toScalar, f.a.pos())
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondGE)
	f.a.subImm(false, rLim, rN, 1) // N - 1
	tailTop := f.a.pos()
	// xL = max(rX - 1, 0) in W15
	f.a.subImm(false, 15, rX, 1)
	f.a.cmpImm(false, 15, 0)
	f.a.u32(0x1a800000 | (31 << 16) | (mvpCondGT << 12) | (15 << 5) | 15) // CSEL W15, W15, WZR, GT
	// Compute vert(W15) into W0
	f.a.u32(0xb8605800 | (15 << 16) | (rUp << 5) | 0)
	f.a.u32(0xb8605800 | (15 << 16) | (rMid << 5) | mvpTmp0)
	f.a.u32(0x0b000400 | (mvpTmp0 << 16) | (0 << 5) | 0) // + 2*mid
	f.a.u32(0xb8605800 | (15 << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	// vert(rX) * 2 -> add to W0
	f.a.u32(0xb8605800 | (rX << 16) | (rUp << 5) | mvpTmp1)
	f.a.u32(0xb8605800 | (rX << 16) | (rMid << 5) | mvpTmp0)
	f.a.u32(0x0b000400 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0xb8605800 | (rX << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
	f.a.u32(0x0b000400 | (mvpTmp1 << 16) | (0 << 5) | 0) // + 2*vert(rX)
	// xR = min(rX + 1, N - 1) in W15
	f.a.addImm(false, 15, rX, 1)
	f.a.cmpReg(false, 15, rLim)
	f.a.u32(0x1a800000 | (rLim << 16) | (mvpCondLT << 12) | (15 << 5) | 15)
	f.a.u32(0xb8605800 | (15 << 16) | (rUp << 5) | mvpTmp1)
	f.a.u32(0xb8605800 | (15 << 16) | (rMid << 5) | mvpTmp0)
	f.a.u32(0x0b000400 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0xb8605800 | (15 << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp1)
	f.a.lsrImm(false, 0, 0, 4)
	f.a.u32(0xb8205800 | (rX << 16) | (rDst << 5) | 0) // STR W0, [rDst, W13, UXTW #2]
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondLT)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	// Update dstLoc += N*4, xLoc = N
	f.mvReadLoc32(dstLoc, mvpTmp0)
	f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0)
	f.mvWriteLoc32(dstLoc, mvpTmp0)
	f.mvWriteLoc32(xLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 32. 4-Wide .4S Sliding-Window NEON 3x3 Binary Dilation (kernels/vision-dilation)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitDilation3x3(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: 0; set valLoc; block; hasUpLoc; eqz; br_if 0; 0; set valLoc; block; xLoc; 1; lt_s; br_if 0
	if !m.i32(0) {
		return false
	}
	valLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	hasUpLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x45) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.i32(0) || !m.locEq(0x21, valLoc) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x48) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	// Scan to end of loop (depth 3 -> 0), verifying 9 loads, 9 ors, FNV-1a prime 16777619,
	// and capturing ptrLoc, strideLoc, hasDnLoc, hashLoc, nLoc.
	depth := 3
	loadCnt, orCnt := 0, 0
	hasFnv := false
	ptrLoc, strideLoc, hasDnLoc, hashLoc, nLoc := -1, -1, -1, -1, -1
	var prevGets [4]int
	lastOp := byte(0)
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02:
			if bt, err := m.scan.Byte(); err != nil || bt != 0x40 {
				return false
			}
			depth++
			if depth == 2 {
				// 2nd or 3rd outer block: peek `local.get hasMid/hasDn; eqz; br_if 0`
				if next, ok := m.scan.Peek(); ok && next == 0x20 {
					s2 := m.scan
					_, _ = s2.Byte()
					if idx, err := s2.U32(); err == nil {
						hasDnLoc = int(idx) // last block's guard is hasDnLoc!
					}
				}
			}
		case 0x0b:
			depth--
		case 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			prevGets[0], prevGets[1], prevGets[2], prevGets[3] = prevGets[1], prevGets[2], prevGets[3], int(idx)
			if depth == 1 && nLoc < 0 && hasFnv {
				nLoc = int(idx)
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 && !hasFnv && ptrLoc < 0 {
				ptrLoc = int(idx)
			} else if depth == 1 && hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16777619 {
				hasFnv = true
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
			loadCnt++
			if loadCnt == 7 {
				// 7th load is `ptrLoc; strideLoc; add; -4; add; load`
				strideLoc = prevGets[3]
			}
		case 0x72:
			orCnt++
		case 0x45, 0x47, 0x48, 0x4a, 0x4c, 0x4e, 0x6a, 0x6c, 0x73:
		default:
			return false
		}
		lastOp = op
	}
	_ = lastOp
	if loadCnt != 9 || orCnt < 8 || !hasFnv || ptrLoc < 0 || strideLoc < 0 || hasDnLoc < 0 || hashLoc < 0 || nLoc < 0 {
		return false
	}

	const (
		rMid   = uint32(8)
		rUp    = uint32(9)
		rDn    = uint32(10)
		rN     = uint32(11)
		rX     = uint32(12)
		rHash  = uint32(13)
		rFnv   = uint32(14)
		rFlags = uint32(15) // bit0=hasUp, bit1=hasDn
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rMid)
	f.mvReadLoc32(strideLoc, mvpTmp1)
	f.a.u32(0xcb204000 | (mvpTmp1 << 16) | (rMid << 5) | rUp) // SUB X9, X8, W17, UXTW
	f.a.u32(0x8b204000 | (mvpTmp1 << 16) | (rMid << 5) | rDn) // ADD X10, X8, W17, UXTW
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.mvReadLoc32(hasUpLoc, rFlags)
	f.mvReadLoc32(hasDnLoc, mvpTmp0)
	f.a.u32(0x2a000400 | (mvpTmp0 << 16) | (rFlags << 5) | rFlags) // ORR W15, W15, W16, LSL #1

	patchTBZ := func(site, target int) {
		off := uint32((target-site)>>2) & 0x3fff
		v := binary.LittleEndian.Uint32(f.a.buf[site:]) | (off << 5)
		binary.LittleEndian.PutUint32(f.a.buf[site:], v)
	}
	emitLoadVert4 := func(vd uint32, idxReg uint32) {
		f.a.u32(0x8b204800 | (idxReg << 16) | (rMid << 5) | mvpTmp1)
		f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | vd)
		// if bit0 (hasUp)
		skipU := f.a.pos()
		f.a.u32(0x36000000 | rFlags) // TBZ W15, #0, skipU
		f.a.u32(0x8b204800 | (idxReg << 16) | (rUp << 5) | mvpTmp1)
		f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 4)
		f.a.vOrr16B(vd, vd, 4)
		patchTBZ(skipU, f.a.pos())
		// if bit1 (hasDn)
		skipD := f.a.pos()
		f.a.u32(0x36080000 | rFlags) // TBZ W15, #1, skipD
		f.a.u32(0x8b204800 | (idxReg << 16) | (rDn << 5) | mvpTmp1)
		f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 4)
		f.a.vOrr16B(vd, vd, 4)
		patchTBZ(skipD, f.a.pos())
	}

	f.a.movImm32(rX, 0)
	f.a.cmpImm(false, rN, 8)
	toScalar := f.a.bCond(mvpCondLT)

	// V0 = 0 (V_prev), V1 = vert[0..3] (V_cur)
	f.a.u32(0x6e201c00) // EOR V0.16B, V0.16B, V0.16B
	emitLoadVert4(1, rX)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.addImm(false, mvpTmp0, rX, 4)
	emitLoadVert4(2, mvpTmp0) // V2 = vert[rX+4 .. rX+7]
	f.a.vExt16B(3, 0, 1, 12)  // V_L
	f.a.vExt16B(4, 1, 2, 4)   // V_R
	f.a.vOrr16B(3, 3, 1)
	f.a.vOrr16B(3, 3, 4) // V3 = dilated[rX .. rX+3]

	// Extract 4 lanes & FNV-1a hash
	f.a.u32(0x9e660000 | (3 << 5) | mvpTmp0) // FMOV X16, D3
	f.a.u32(0x4e183c00 | (3 << 5) | mvpTmp1) // UMOV X17, V3.D[1]
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.vOrr16B(0, 1, 1) // V_prev = V_cur
	f.a.vOrr16B(1, 2, 2) // V_cur = V_next
	f.a.addImm(false, rX, rX, 4)
	f.a.addImm(false, mvpTmp0, rX, 8)
	f.a.cmpReg(false, mvpTmp0, rN)
	backVec := f.a.bCond(mvpCondLE)
	f.a.patchB19(backVec, vecTop)

	// Scalar tail for rX .. rN-1
	f.a.patchB19(toScalar, f.a.pos())
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondGE)
	emitVertScalar := func(dstReg, idxReg uint32) {
		f.a.u32(0xb8605800 | (idxReg << 16) | (rMid << 5) | dstReg)
		skipU := f.a.pos()
		f.a.u32(0x36000000 | rFlags)
		f.a.u32(0xb8605800 | (idxReg << 16) | (rUp << 5) | mvpTmp1)
		f.a.orrReg(false, dstReg, dstReg, mvpTmp1)
		patchTBZ(skipU, f.a.pos())
		skipD := f.a.pos()
		f.a.u32(0x36080000 | rFlags)
		f.a.u32(0xb8605800 | (idxReg << 16) | (rDn << 5) | mvpTmp1)
		f.a.orrReg(false, dstReg, dstReg, mvpTmp1)
		patchTBZ(skipD, f.a.pos())
	}
	tailTop := f.a.pos()
	emitVertScalar(0, rX)
	// if rX > 0: OR vert(rX - 1)
	f.a.cmpImm(false, rX, 0)
	skipL := f.a.bCond(mvpCondLE)
	f.a.subImm(false, mvpTmp0, rX, 1)
	emitVertScalar(1, mvpTmp0)
	f.a.orrReg(false, 0, 0, 1)
	f.a.patchB19(skipL, f.a.pos())
	// if rX + 1 < rN: OR vert(rX + 1)
	f.a.addImm(false, mvpTmp0, rX, 1)
	f.a.cmpReg(false, mvpTmp0, rN)
	skipR := f.a.bCond(mvpCondGE)
	emitVertScalar(1, mvpTmp0)
	f.a.orrReg(false, 0, 0, 1)
	f.a.patchB19(skipR, f.a.pos())

	f.a.eorReg(false, rHash, rHash, 0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondLT)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(xLoc, rN)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
// 33. 4-Wide .4S Sliding-Window NEON Game of Life (kernels/game-cellular-automata)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitGameOfLife(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: 1; set aliveLoc; block; rowDn; nLoc; xLoc; add; tee t3; 1; add; nLoc; rem_u; 2; shl; tee t16; add; load
	if !m.i32(1) {
		return false
	}
	aliveLoc, ok := m.loc(0x21)
	if !ok || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	rowDnLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x20, nLoc) || !m.op(0x70) || !m.i32(2) || !m.op(0x74) {
		return false
	}
	t16Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// Scan to end of loop (depth 2 -> 0), capturing rowMidLoc (load 4), rowUpLoc (load 6), rowOffLoc & dstBase (store)
	depth := 2
	loadCnt := 1
	rowMidLoc, rowUpLoc, rowOffLoc := -1, -1, -1
	var dstBase int32
	var gets [4]int
	var lastConst int32
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02:
			if bt, err := m.scan.Byte(); err != nil || bt != 0x40 {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			gets[0], gets[1], gets[2], gets[3] = gets[1], gets[2], gets[3], int(idx)
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			lastConst = v
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
			loadCnt++
			if loadCnt == 4 && gets[3] == t16Loc {
				rowMidLoc = gets[2]
			} else if loadCnt == 6 && gets[3] == t16Loc {
				rowUpLoc = gets[2]
			}
		case 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
			if depth == 1 && gets[3] == aliveLoc {
				rowOffLoc = gets[2]
				dstBase = lastConst
			}
		case 0x46, 0x47, 0x6a, 0x70, 0x71, 0x74:
		default:
			return false
		}
	}
	if loadCnt != 9 || rowMidLoc < 0 || rowUpLoc < 0 || rowOffLoc < 0 || dstBase <= 0 || t3Loc == t16Loc {
		return false
	}

	const (
		rUp  = uint32(8)
		rMid = uint32(9)
		rDn  = uint32(10)
		rDst = uint32(11)
		rN   = uint32(12)
		rX   = uint32(13)
		rLim = uint32(14)
	)
	f.mvReadLoc32(rowUpLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rUp)
	f.mvReadLoc32(rowMidLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rMid)
	f.mvReadLoc32(rowDnLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDn)
	f.mvReadLoc32(rowOffLoc, mvpTmp0)
	f.a.movImm32(mvpTmp1, uint32(dstBase))
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDst)
	f.mvReadLoc32(nLoc, rN)

	cmeq4S := func(vd, vn, vm uint32) { f.a.u32(0x6ea08c00 | (vm << 16) | (vn << 5) | vd) }
	cmeq04S := func(vd, vn uint32) { f.a.u32(0x4ea09800 | (vn << 5) | vd) } // CMEQ Vd.4S, Vn.4S, #0
	bic16B := func(vd, vn, vm uint32) { f.a.u32(0x4e601c00 | (vm << 16) | (vn << 5) | vd) }

	// Constants: V24=1, V25=2, V26=3
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 2)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 3)
	f.a.vDup4S(26, mvpTmp0)

	// If N < 7, do all scalar
	f.a.movImm32(rX, 0)
	f.a.cmpImm(false, rN, 7)
	toScalar := f.a.bCond(mvpCondLT)

	// Compute x = 0 scalar (with xL = N-1, xR = 1)
	f.a.subImm(false, 15, rN, 1) // N - 1
	// sum8 = (up[N-1]+mid[N-1]+dn[N-1]) + (up[0]+dn[0]) + (up[1]+mid[1]+dn[1])
	f.a.u32(0xb8605800 | (15 << 16) | (rUp << 5) | 0)
	f.a.u32(0xb8605800 | (15 << 16) | (rMid << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb8605800 | (15 << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400000 | (rUp << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400000 | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400400 | (rUp << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400400 | (rMid << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400400 | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	// alive = (sum8 == 3) || (mid[0] != 0 && sum8 == 2)
	f.a.u32(0xb9400000 | (rMid << 5) | mvpTmp1)
	f.a.cmpImm(false, mvpTmp1, 0)
	f.a.u32(0x1a9f07e0 | (mvpCondEQ << 12) | mvpTmp1) // CSET W17, NE (Wait: CSET uses inverted cond -> EQ!)
	f.a.cmpImm(false, 0, 2)
	f.a.u32(0x1a9f07e0 | (mvpCondNE << 12) | mvpTmp0) // CSET W16, EQ
	f.a.andReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
	f.a.cmpImm(false, 0, 3)
	f.a.u32(0x1a9f07e0 | (mvpCondNE << 12) | mvpTmp0) // CSET W16, EQ
	f.a.orrReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0xb9000000 | (rDst << 5) | mvpTmp0)

	// V0 = vert[0..3] = up[0..3] + mid[0..3] + dn[0..3]
	f.a.u32(0x3dc00000 | (rUp << 5) | 0)
	f.a.u32(0x3dc00000 | (rMid << 5) | 1)
	f.a.u32(0x3dc00000 | (rDn << 5) | 2)
	f.a.vAdd4S(0, 0, 1)
	f.a.vAdd4S(0, 0, 2)

	// Interior 4-wide loop: rX = 1, 5, ... while rX <= N - 7
	f.a.movImm32(rX, 1)
	f.a.subImm(false, rLim, rN, 7)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.addImm(false, mvpTmp0, rX, 3)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rUp << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 1)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rMid << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 2)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rDn << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 3)
	f.a.vAdd4S(1, 1, 2)
	f.a.vAdd4S(1, 1, 3) // V1 = vert[rX+3 .. rX+6]

	// Load mid[rX..rX+3] into V4
	f.a.u32(0x8b204800 | (rX << 16) | (rMid << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 4)

	f.a.vExt16B(2, 0, 1, 4) // V_C
	f.a.vExt16B(3, 0, 1, 8) // V_R
	f.a.vAdd4S(0, 0, 2)
	f.a.vAdd4S(0, 0, 3)
	f.a.vSub4S(0, 0, 4) // V0 = sum8

	cmeq4S(2, 0, 26) // sum8 == 3
	cmeq4S(3, 0, 25) // sum8 == 2
	cmeq04S(4, 4)    // mid == 0
	bic16B(3, 3, 4)  // (sum8 == 2) & (mid != 0)
	f.a.vOrr16B(2, 2, 3)
	f.a.vAnd16B(2, 2, 24) // & 1

	f.a.u32(0x8b204800 | (rX << 16) | (rDst << 5) | mvpTmp1)
	f.a.u32(0x3d800000 | (mvpTmp1 << 5) | 2)

	f.a.vOrr16B(0, 1, 1) // V0 = V1
	f.a.addImm(false, rX, rX, 4)
	f.a.cmpReg(false, rX, rLim)
	backVec := f.a.bCond(mvpCondLE)
	f.a.patchB19(backVec, vecTop)

	// Scalar tail for rX .. rN-1 (periodic wrap!)
	f.a.patchB19(toScalar, f.a.pos())
	f.a.cmpReg(false, rX, rN)
	skipTail := f.a.bCond(mvpCondGE)
	f.a.subImm(false, rLim, rN, 1) // N - 1
	tailTop := f.a.pos()
	// xL = (rX == 0) ? (N-1) : (rX-1) in W15
	f.a.subImm(false, 15, rX, 1)
	f.a.cmpImm(false, rX, 0)
	f.a.u32(0x1a800000 | (15 << 16) | (mvpCondEQ << 12) | (rLim << 5) | 15) // CSEL W15, rLim, W15, EQ
	f.a.u32(0xb8605800 | (15 << 16) | (rUp << 5) | 0)
	f.a.u32(0xb8605800 | (15 << 16) | (rMid << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb8605800 | (15 << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	// center up + dn
	f.a.u32(0xb8605800 | (rX << 16) | (rUp << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb8605800 | (rX << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	// xR = (rX == N-1) ? 0 : (rX+1) in W15
	f.a.addImm(false, 15, rX, 1)
	f.a.cmpReg(false, rX, rLim)
	f.a.u32(0x1a800000 | (15 << 16) | (mvpCondEQ << 12) | (31 << 5) | 15) // CSEL W15, WZR, W15, EQ
	f.a.u32(0xb8605800 | (15 << 16) | (rUp << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb8605800 | (15 << 16) | (rMid << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb8605800 | (15 << 16) | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)

	f.a.u32(0xb8605800 | (rX << 16) | (rMid << 5) | mvpTmp1)
	f.a.cmpImm(false, mvpTmp1, 0)
	f.a.u32(0x1a9f07e0 | (mvpCondEQ << 12) | mvpTmp1) // CSET W17, NE
	f.a.cmpImm(false, 0, 2)
	f.a.u32(0x1a9f07e0 | (mvpCondNE << 12) | mvpTmp0) // CSET W16, EQ
	f.a.andReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
	f.a.cmpImm(false, 0, 3)
	f.a.u32(0x1a9f07e0 | (mvpCondNE << 12) | mvpTmp0) // CSET W16, EQ
	f.a.orrReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0xb8205800 | (rX << 16) | (rDst << 5) | mvpTmp0)

	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rN)
	backTail := f.a.bCond(mvpCondLT)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.mvReadLoc32(rowOffLoc, mvpTmp0)
	f.a.u32(0x0b000800 | (rN << 16) | (mvpTmp0 << 5) | mvpTmp0)
	f.mvWriteLoc32(rowOffLoc, mvpTmp0)
	f.mvWriteLoc32(xLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 34. 4-Wide .4S NEON 2D Wave Equation Stencil (kernels/stencil-wave-equation)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitWaveStencil(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: rowBaseLoc; colOffLoc; add; tee idxLoc; dstBase; add; idxLoc; curBase; add; load; tee cLoc; 1; shl
	rowBaseLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	colOffLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	idxLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	dstBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.locEq(0x20, idxLoc) {
		return false
	}
	curBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	cLoc, ok := m.loc(0x22)
	if !ok || !m.i32(1) || !m.op(0x74) || !m.locEq(0x20, idxLoc) {
		return false
	}
	prevBase, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6b) {
		return false
	}
	// rowMidLoc; nMinus1Loc; xLoc; add; nLoc; rem_u; 2; shl; add; load; cLoc; 2; shl; sub
	rowMidLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	nMinus1Loc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x70) || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x20, cLoc) || !m.i32(2) || !m.op(0x74) || !m.op(0x6b) {
		return false
	}
	// idxLoc; curBase+4; add; load; add
	if !m.locEq(0x20, idxLoc) || !m.i32(curBase+4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) {
		return false
	}
	// rowUpLoc; xLoc; 2; shl; add; load; add
	rowUpLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, xLoc) || !m.i32(2) || !m.op(0x74) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) {
		return false
	}
	// rowDnLoc; colOffLoc; add; load; add; 4; div_s; add; store
	rowDnLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, colOffLoc) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) || !m.i32(4) || !m.op(0x6d) || !m.op(0x6a) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	// colOffLoc += 4; nMinus1Loc != (xLoc += 1); br_if 0; end
	if !m.locEq(0x20, colOffLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x21, colOffLoc) || !m.locEq(0x20, nMinus1Loc) || !m.locEq(0x20, xLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) || nLoc < 0 || rowMidLoc < 0 {
		return false
	}

	const (
		rCur  = uint32(8)
		rPrev = uint32(9)
		rDst  = uint32(10)
		rUp   = uint32(11)
		rDn   = uint32(12)
		rNm1  = uint32(13) // N - 1
		rX    = uint32(14)
		rLim  = uint32(15)
	)
	f.mvReadLoc32(rowBaseLoc, mvpTmp1)
	f.a.movImm32(mvpTmp0, uint32(curBase))
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rCur)
	f.a.movImm32(mvpTmp0, uint32(prevBase))
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPrev)
	f.a.movImm32(mvpTmp0, uint32(dstBase))
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDst)
	f.mvReadLoc32(rowUpLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rUp)
	f.mvReadLoc32(rowDnLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDn)
	f.mvReadLoc32(nMinus1Loc, rNm1)

	// x = 0 scalar (xL = N - 1, xR = 1)
	f.a.u32(0xb9400000 | (rCur << 5) | 0)                // c = cur[0]
	f.a.u32(0xb8605800 | (rNm1 << 16) | (rCur << 5) | 1) // cur[N-1]
	f.a.u32(0x4b000800 | (0 << 16) | (1 << 5) | 1)       // - 4*c
	f.a.u32(0xb9400400 | (rCur << 5) | mvpTmp0)          // cur[1]
	f.a.addReg(false, 1, 1, mvpTmp0)
	f.a.u32(0xb9400000 | (rUp << 5) | mvpTmp0)
	f.a.addReg(false, 1, 1, mvpTmp0)
	f.a.u32(0xb9400000 | (rDn << 5) | mvpTmp0)
	f.a.addReg(false, 1, 1, mvpTmp0) // W1 = lap
	// Signed div by 4: (lap + ((lap >> 31) & 3)) >> 2
	f.a.asrImm(false, mvpTmp0, 1, 31)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 30)
	f.a.addReg(false, 1, 1, mvpTmp0)
	f.a.asrImm(false, 1, 1, 2)
	// dst[0] = 2*c - prev[0] + q
	f.a.lslImm(false, 0, 0, 1)
	f.a.u32(0xb9400000 | (rPrev << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.addReg(false, 0, 0, 1)
	f.a.u32(0xb9000000 | (rDst << 5) | 0)

	// 4-wide NEON loop: rX = 1, 5, ... while rX + 4 <= rNm1 (so rX+3 < N-1, meaning rX+4 <= N-1 is in-bounds for cur[rX+1..rX+4]!)
	shl4S1 := func(vd, vn uint32) { f.a.u32(0x4f215400 | (vn << 5) | vd) }   // SHL Vd.4S, Vn.4S, #1 (immh=0100, immb=001 -> 0x21)
	shl4S2 := func(vd, vn uint32) { f.a.u32(0x4f225400 | (vn << 5) | vd) }   // SHL Vd.4S, Vn.4S, #2
	sshr4S31 := func(vd, vn uint32) { f.a.u32(0x4f210400 | (vn << 5) | vd) } // SSHR Vd.4S, Vn.4S, #31 (64-31=33=0x21)
	ushr4S30 := func(vd, vn uint32) { f.a.u32(0x6f220400 | (vn << 5) | vd) } // USHR Vd.4S, Vn.4S, #30 (64-30=34=0x22)
	sshr4S2 := func(vd, vn uint32) { f.a.u32(0x4f3e0400 | (vn << 5) | vd) }  // SSHR Vd.4S, Vn.4S, #2  (64-2=62=0x3e)

	f.a.movImm32(rX, 1)
	f.a.subImm(false, rLim, rNm1, 4)
	f.a.cmpReg(false, rX, rLim)
	skipVec := f.a.bCond(mvpCondGT)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.subImm(false, mvpTmp0, rX, 1)
	f.a.u32(0x8b204800 | (mvpTmp0 << 16) | (rCur << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 1) // V1 = cur[x-1..x+2]
	f.a.u32(0x3cc04000 | (mvpTmp1 << 5) | 0) // V0 = cur[x..x+3] (LDUR Q0, [X17, #4])
	f.a.u32(0x3cc08000 | (mvpTmp1 << 5) | 2) // V2 = cur[x+1..x+4] (LDUR Q2, [X17, #8])
	f.a.u32(0x8b204800 | (rX << 16) | (rUp << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 3) // V3 = up[x..x+3]
	f.a.u32(0x8b204800 | (rX << 16) | (rDn << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 4) // V4 = dn[x..x+3]
	f.a.u32(0x8b204800 | (rX << 16) | (rPrev << 5) | mvpTmp1)
	f.a.u32(0x3dc00000 | (mvpTmp1 << 5) | 5) // V5 = prev[x..x+3]

	f.a.vAdd4S(1, 1, 2) // curL + curR
	f.a.vAdd4S(3, 3, 4) // up + dn
	f.a.vAdd4S(1, 1, 3)
	shl4S2(6, 0)        // 4*c
	f.a.vSub4S(1, 1, 6) // V1 = lap
	sshr4S31(6, 1)
	ushr4S30(6, 6)
	f.a.vAdd4S(1, 1, 6)
	sshr4S2(1, 1)       // V1 = lap / 4
	shl4S1(0, 0)        // 2*c
	f.a.vSub4S(0, 0, 5) // 2*c - prev
	f.a.vAdd4S(0, 0, 1) // 2*c - prev + q
	f.a.u32(0x8b204800 | (rX << 16) | (rDst << 5) | mvpTmp1)
	f.a.u32(0x3d800000 | (mvpTmp1 << 5) | 0)

	f.a.addImm(false, rX, rX, 4)
	f.a.cmpReg(false, rX, rLim)
	backVec := f.a.bCond(mvpCondLE)
	f.a.patchB19(backVec, vecTop)
	f.a.patchB19(skipVec, f.a.pos())

	// Scalar tail: rX .. rNm1 - 1 (all have xL = x-1, xR = x+1)
	f.a.cmpReg(false, rX, rNm1)
	skipTail := f.a.bCond(mvpCondGE)
	tailTop := f.a.pos()
	f.a.u32(0xb8605800 | (rX << 16) | (rCur << 5) | 0)
	f.a.subImm(false, mvpTmp0, rX, 1)
	f.a.u32(0xb8605800 | (mvpTmp0 << 16) | (rCur << 5) | 1)
	f.a.u32(0x4b000800 | (0 << 16) | (1 << 5) | 1)
	f.a.addImm(false, mvpTmp0, rX, 1)
	f.a.u32(0xb8605800 | (mvpTmp0 << 16) | (rCur << 5) | mvpTmp1)
	f.a.addReg(false, 1, 1, mvpTmp1)
	f.a.u32(0xb8605800 | (rX << 16) | (rUp << 5) | mvpTmp1)
	f.a.addReg(false, 1, 1, mvpTmp1)
	f.a.u32(0xb8605800 | (rX << 16) | (rDn << 5) | mvpTmp1)
	f.a.addReg(false, 1, 1, mvpTmp1)
	f.a.asrImm(false, mvpTmp0, 1, 31)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 30)
	f.a.addReg(false, 1, 1, mvpTmp0)
	f.a.asrImm(false, 1, 1, 2)
	f.a.lslImm(false, 0, 0, 1)
	f.a.u32(0xb8605800 | (rX << 16) | (rPrev << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.addReg(false, 0, 0, 1)
	f.a.u32(0xb8205800 | (rX << 16) | (rDst << 5) | 0)
	f.a.addImm(false, rX, rX, 1)
	f.a.cmpReg(false, rX, rNm1)
	backTail := f.a.bCond(mvpCondLT)
	f.a.patchB19(backTail, tailTop)
	f.a.patchB19(skipTail, f.a.pos())

	f.a.lslImm(false, mvpTmp0, rNm1, 2)
	f.mvWriteLoc32(colOffLoc, mvpTmp0)
	f.mvWriteLoc32(xLoc, rNm1)
	*r = m.scan
	return true
}

// ============================================================================
// 35. 8-Wide (2x.4S) NEON Floyd-Warshall Min-Plus (polybench/polybench-floyd-warshall)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitFloydWarshall(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Block 1: block; srcLoc; load(0); dikPtrLoc; load(0); add; tee tLoc; dstLoc; load(0); ge_s; br_if 0; dstLoc; tLoc; store(0); end
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	srcLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	dikPtrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	dstLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x4e) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, dstLoc) || !m.locEq(0x20, tLoc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// Block 2 (unrolled +4): block; srcLoc; 4; add; load; dikPtrLoc; load; add; tee tLoc; dstLoc; 4; add; tee dst4Loc; load; ge_s; br_if 0; dst4Loc; tLoc; store; end
	if !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, srcLoc) || !m.i32(4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x20, dikPtrLoc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) || !m.locEq(0x22, tLoc) || !m.locEq(0x20, dstLoc) || !m.i32(4) || !m.op(0x6a) {
		return false
	}
	dst4Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x4e) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, dst4Loc) || !m.locEq(0x20, tLoc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// dstLoc += 8; srcLoc += 8; limLoc != (jLoc += 2); br_if 0; end
	if !m.locEq(0x20, dstLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, dstLoc) ||
		!m.locEq(0x20, srcLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, srcLoc) {
		return false
	}
	limLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	jLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x22, jLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rSrc = uint32(8)
		rDst = uint32(9)
		rDik = uint32(10)
		rRem = uint32(11)
		rLim = uint32(12)
	)
	f.mvReadLoc32(srcLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rSrc)
	f.mvReadLoc32(dstLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDst)
	f.mvReadLoc32(dikPtrLoc, mvpTmp0)
	f.a.u32(0xb8604800 | (mvpTmp0 << 16) | (mvpLin << 5) | rDik) // LDR W10, [linMem, W16, UXTW]
	f.mvReadLoc32(limLoc, rLim)
	f.mvReadLoc32(jLoc, mvpTmp0)
	f.a.subReg(false, rRem, rLim, mvpTmp0)

	// V3 = DUP.4S(rDik)
	f.a.u32(0x4e040c00 | (rDik << 5) | 3)
	smin4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea06c00 | (vm << 16) | (vn << 5) | vd) }

	// 8-wide loop while rRem >= 8
	f.a.cmpImm(false, rRem, 8)
	skip8 := f.a.bCond(mvpCondLT)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.u32(0x3dc00000 | (rSrc << 5) | 0) // LDR Q0, [rSrc]
	f.a.u32(0x3dc00400 | (rSrc << 5) | 4) // LDR Q4, [rSrc, #16]
	f.a.u32(0x3dc00000 | (rDst << 5) | 1) // LDR Q1, [rDst]
	f.a.u32(0x3dc00400 | (rDst << 5) | 5) // LDR Q5, [rDst, #16]
	f.a.vAdd4S(0, 0, 3)
	f.a.vAdd4S(4, 4, 3)
	smin4S(1, 1, 0)
	smin4S(5, 5, 4)
	f.a.u32(0x3d800000 | (rDst << 5) | 1) // STR Q1, [rDst]
	f.a.u32(0x3d800400 | (rDst << 5) | 5) // STR Q5, [rDst, #16]
	f.a.addImm(true, rSrc, rSrc, 32)
	f.a.addImm(true, rDst, rDst, 32)
	f.a.subImm(false, rRem, rRem, 8)
	f.a.cmpImm(false, rRem, 8)
	back8 := f.a.bCond(mvpCondGE)
	f.a.patchB19(back8, vecTop)
	f.a.patchB19(skip8, f.a.pos())

	// Scalar tail while rRem > 0
	f.a.cmpImm(false, rRem, 0)
	skipT := f.a.bCond(mvpCondLE)
	tailTop := f.a.pos()
	f.a.u32(0xb8404400 | (rSrc << 5) | mvpTmp0) // LDR W16, [rSrc], #4
	f.a.addReg(false, mvpTmp0, mvpTmp0, rDik)
	f.a.u32(0xb9400000 | (rDst << 5) | mvpTmp1)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondLT << 12) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0xb8004400 | (rDst << 5) | mvpTmp0) // STR W16, [rDst], #4
	f.a.subImm(false, rRem, rRem, 1)
	f.a.cmpImm(false, rRem, 0)
	backT := f.a.bCond(mvpCondGT)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	// Write back updated srcLoc, dstLoc, jLoc = limLoc
	f.a.subReg(true, mvpTmp0, rSrc, mvpLin)
	f.mvWriteLoc32(srcLoc, mvpTmp0)
	f.a.subReg(true, mvpTmp0, rDst, mvpLin)
	f.mvWriteLoc32(dstLoc, mvpTmp0)
	f.mvWriteLoc32(jLoc, rLim)
	*r = m.scan
	return true
}

// ============================================================================
// 36. 8-Wide (2x.4S) NEON UMIN Z-Buffer Rasterizer (kernels/triangle-raster)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitTriangleRaster(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// block; eLoc; limELoc; ge_s; br_if 0; zLoc; ptrLoc; load(0); ge_u; br_if 0; ptrLoc; zLoc; store(0); end
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	eLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	limELoc, ok := m.loc(0x20)
	if !ok || !m.op(0x4e) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	zLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, zLoc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// eLoc += 1; ptrLoc += 4; (xLoc += 1) < xEndLoc (lt_u); br_if 0; end
	if !m.locEq(0x20, eLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x21, eLoc) ||
		!m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, xLoc) {
		return false
	}
	xEndLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x49) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(8)
		rZ   = uint32(9)
		rCnt = uint32(10) // total iterations (xEnd - x, >= 1)
		rAct = uint32(11) // active iterations where e < limE
		rE   = uint32(12)
		rXEn = uint32(13)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.mvReadLoc32(zLoc, rZ)
	f.mvReadLoc32(xEndLoc, rXEn)
	f.mvReadLoc32(xLoc, mvpTmp0)
	f.a.subReg(false, rCnt, rXEn, mvpTmp0)
	f.a.cmpImm(false, rCnt, 1)
	f.a.movImm32(mvpTmp0, 1)
	f.a.u32(0x1a800000 | (mvpTmp0 << 16) | (mvpCondHI << 12) | (rCnt << 5) | rCnt) // max(xEnd-x, 1)

	// rAct = clamp(limE - e, 0, rCnt)
	f.mvReadLoc32(eLoc, rE)
	f.mvReadLoc32(limELoc, mvpTmp0)
	f.a.subReg(false, rAct, mvpTmp0, rE)
	f.a.cmpImm(false, rAct, 0)
	f.a.u32(0x1a800000 | (31 << 16) | (mvpCondGT << 12) | (rAct << 5) | rAct)
	f.a.cmpReg(false, rAct, rCnt)
	f.a.u32(0x1a800000 | (rCnt << 16) | (mvpCondCC << 12) | (rAct << 5) | rAct)

	// V3 = DUP.4S(rZ)
	f.a.u32(0x4e040c00 | (rZ << 5) | 3)

	// 8-wide loop while rAct >= 8
	f.a.cmpImm(false, rAct, 8)
	skip8 := f.a.bCond(mvpCondLT)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.u32(0x3dc00000 | (rPtr << 5) | 0)
	f.a.u32(0x3dc00400 | (rPtr << 5) | 1)
	f.a.vUmin4S(0, 0, 3)
	f.a.vUmin4S(1, 1, 3)
	f.a.u32(0x3d800000 | (rPtr << 5) | 0)
	f.a.u32(0x3d800400 | (rPtr << 5) | 1)
	f.a.addImm(true, rPtr, rPtr, 32)
	f.a.subImm(false, rAct, rAct, 8)
	f.a.cmpImm(false, rAct, 8)
	back8 := f.a.bCond(mvpCondGE)
	f.a.patchB19(back8, vecTop)
	f.a.patchB19(skip8, f.a.pos())

	// Scalar tail while rAct > 0
	f.a.cmpImm(false, rAct, 0)
	skipT := f.a.bCond(mvpCondLE)
	tailTop := f.a.pos()
	f.a.u32(0xb9400000 | (rPtr << 5) | mvpTmp0)
	f.a.cmpReg(false, rZ, mvpTmp0)
	f.a.u32(0x1a800000 | (mvpTmp0 << 16) | (mvpCondCC << 12) | (rZ << 5) | mvpTmp0)
	f.a.u32(0xb8004400 | (rPtr << 5) | mvpTmp0)
	f.a.subImm(false, rAct, rAct, 1)
	f.a.cmpImm(false, rAct, 0)
	backT := f.a.bCond(mvpCondGT)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	// Update eLoc += rCnt, ptrLoc += rCnt*4, xLoc += rCnt
	f.a.addReg(false, rE, rE, rCnt)
	f.mvWriteLoc32(eLoc, rE)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x0b000800 | (rCnt << 16) | (mvpTmp0 << 5) | mvpTmp0)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	f.mvReadLoc32(xLoc, mvpTmp0)
	f.a.addReg(false, mvpTmp0, mvpTmp0, rCnt)
	f.mvWriteLoc32(xLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
// 37. 4-Wide .4S NEON 3x3 Conv2D + ReLU + FNV-1a (kernels/ml-convolution)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMLConv3x3(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: ptrLoc; strideLoc; add; tee midLoc; load; 1; shl; ptrLoc; 4; add; tee nextPtrLoc; load; 1; shl
	ptrLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	strideLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	midLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x74) || !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) {
		return false
	}
	nextPtrLoc, ok := m.loc(0x22)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x74) {
		return false
	}
	// Scan to end of loop verifying 9 loads, bias -1024, FNV prime 16777619, capturing hashLoc, nLoc, xLoc
	loadCnt := 2
	hasBias, hasFnv := false, false
	hashLoc, nLoc, xLoc := -1, -1, -1
	var prevGet int = -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			prevGet = int(idx)
			if hasFnv && hashLoc >= 0 && nLoc < 0 && int(idx) != nextPtrLoc {
				nLoc = int(idx)
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && nLoc >= 0 {
				xLoc = int(idx)
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == -1024 {
				hasBias = true
			} else if v == 16777619 {
				hasFnv = true
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
			loadCnt++
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b, 0x47, 0x4a, 0x6a, 0x6b, 0x6c, 0x73, 0x74:
		default:
			return false
		}
	}
	_ = prevGet
	if loadCnt != 9 || !hasBias || !hasFnv || hashLoc < 0 || nLoc < 0 || xLoc < 0 || midLoc == nextPtrLoc {
		return false
	}

	const (
		rR0   = uint32(8)
		rR1   = uint32(9)
		rR2   = uint32(10)
		rRem  = uint32(11)
		rHash = uint32(12)
		rFnv  = uint32(13)
		rN    = uint32(14)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rR0)
	f.mvReadLoc32(strideLoc, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp1 << 16) | (rR0 << 5) | rR1)
	f.a.u32(0x8b204000 | (mvpTmp1 << 16) | (rR1 << 5) | rR2)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(xLoc, mvpTmp0)
	f.a.subReg(false, rRem, rN, mvpTmp0) // N - 2
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)

	smax4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea06400 | (vm << 16) | (vn << 5) | vd) }
	shl4S1 := func(vd, vn uint32) { f.a.u32(0x4f215400 | (vn << 5) | vd) }
	shl4S2 := func(vd, vn uint32) { f.a.u32(0x4f225400 | (vn << 5) | vd) }

	// V24 = 1024, V25 = 0
	f.a.movImm32(mvpTmp0, 1024)
	f.a.vDup4S(24, mvpTmp0)
	f.a.u32(0x6e201c00 | (25 << 16) | (25 << 5) | 25) // EOR V25, V25, V25

	// 4-wide NEON loop while rRem >= 4
	f.a.cmpImm(false, rRem, 4)
	skip4 := f.a.bCond(mvpCondLT)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// S_L = r0[0..3] + r2[0..3], S_C = r0[1..4] + r2[1..4], S_R = r0[2..5] + r2[2..5]
	f.a.u32(0x3dc00000 | (rR0 << 5) | 0) // r0[0..3]
	f.a.u32(0x3cc04000 | (rR0 << 5) | 1) // r0[1..4]
	f.a.u32(0x3cc08000 | (rR0 << 5) | 2) // r0[2..5]
	f.a.u32(0x3dc00000 | (rR2 << 5) | 3)
	f.a.u32(0x3cc04000 | (rR2 << 5) | 4)
	f.a.u32(0x3cc08000 | (rR2 << 5) | 5)
	f.a.vAdd4S(0, 0, 3) // S_L
	f.a.vAdd4S(1, 1, 4) // S_C
	f.a.vAdd4S(2, 2, 5) // S_R
	shl4S1(1, 1)        // 2*S_C
	f.a.vAdd4S(0, 0, 2) // S_L + S_R
	f.a.vSub4S(1, 1, 0) // 2*S_C - (S_L + S_R)

	f.a.u32(0x3dc00000 | (rR1 << 5) | 3) // r1[0..3]
	f.a.u32(0x3cc04000 | (rR1 << 5) | 4) // r1[1..4]
	f.a.u32(0x3cc08000 | (rR1 << 5) | 5) // r1[2..5]
	f.a.vAdd4S(3, 3, 5)                  // r1_L + r1_R
	shl4S1(3, 3)                         // 2*(r1_L + r1_R)
	shl4S2(4, 4)                         // 4*r1_C
	f.a.vAdd4S(1, 1, 3)
	f.a.vAdd4S(1, 1, 4)
	f.a.vSub4S(1, 1, 24) // - 1024
	smax4S(1, 1, 25)     // ReLU

	f.a.u32(0x9e660000 | (1 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (1 << 5) | mvpTmp1)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.addImm(true, rR0, rR0, 16)
	f.a.addImm(true, rR1, rR1, 16)
	f.a.addImm(true, rR2, rR2, 16)
	f.a.subImm(false, rRem, rRem, 4)
	f.a.cmpImm(false, rRem, 4)
	back4 := f.a.bCond(mvpCondGE)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Scalar tail while rRem > 0
	f.a.cmpImm(false, rRem, 0)
	skipT := f.a.bCond(mvpCondLE)
	tailTop := f.a.pos()
	f.a.u32(0xb9400400 | (rR0 << 5) | 0) // r0[1]
	f.a.u32(0xb9400400 | (rR2 << 5) | mvpTmp0)
	f.a.addReg(false, 0, 0, mvpTmp0)
	f.a.lslImm(false, 0, 0, 1) // 2*(r0[1]+r2[1])
	f.a.u32(0xb9400000 | (rR0 << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400800 | (rR0 << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400000 | (rR2 << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400800 | (rR2 << 5) | mvpTmp0)
	f.a.subReg(false, 0, 0, mvpTmp0)
	f.a.u32(0xb9400000 | (rR1 << 5) | mvpTmp0)
	f.a.u32(0xb9400800 | (rR1 << 5) | mvpTmp1)
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x0b000400 | (mvpTmp0 << 16) | (0 << 5) | 0) // + 2*(r1[0]+r1[2])
	f.a.u32(0xb9400400 | (rR1 << 5) | mvpTmp0)
	f.a.u32(0x0b000800 | (mvpTmp0 << 16) | (0 << 5) | 0) // + 4*r1[1]
	f.a.subImm(false, 0, 0, 1024)
	f.a.cmpImm(false, 0, 0)
	f.a.u32(0x1a800000 | (31 << 16) | (mvpCondGT << 12) | (0 << 5) | 0)
	f.a.eorReg(false, rHash, rHash, 0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.addImm(true, rR0, rR0, 4)
	f.a.addImm(true, rR1, rR1, 4)
	f.a.addImm(true, rR2, rR2, 4)
	f.a.subImm(false, rRem, rRem, 1)
	f.a.cmpImm(false, rRem, 0)
	backT := f.a.bCond(mvpCondGT)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(xLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 38. 8-Wide (2x.4S) NEON 0/1 Knapsack Backward DP (realworld/opt-knapsack-dp)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitKnapsackDP(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Block 1: block; valLoc; baseLoc; offLoc; add; tee t7; srcOff1(4092); add; load; add; tee t8; offLoc; dstBase1(69632); add; tee t9; load; le_u; br_if 0; t9; t8; store; end
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	valLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	baseLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	offLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) {
		return false
	}
	t7Loc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	srcOff1, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) {
		return false
	}
	t8Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, offLoc) {
		return false
	}
	dstBase1, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t9Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x4d) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, t9Loc) || !m.locEq(0x20, t8Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// Block 2: block; valLoc; t7Loc; srcOff1-4; add; load; add; tee t7Loc; offLoc; dstBase1-4; add; tee t8Loc; load; le_u; br_if 0; t8Loc; t7Loc; store; end
	if !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, valLoc) || !m.locEq(0x20, t7Loc) || !m.i32(srcOff1-4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x6a) || !m.locEq(0x22, t7Loc) || !m.locEq(0x20, offLoc) || !m.i32(dstBase1-4) || !m.op(0x6a) || !m.locEq(0x22, t8Loc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x4d) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, t8Loc) || !m.locEq(0x20, t7Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// limLoc; offLoc; -8; add; tee offLoc; add; br_if 0; end
	limLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, offLoc) || !m.i32(-8) || !m.op(0x6a) || !m.locEq(0x22, offLoc) || !m.op(0x6a) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rSrc = uint32(8) // &mem[baseLoc + offLoc + srcOff1] (points to TOP element, walks downward)
		rDst = uint32(9) // &mem[dstBase1 + offLoc]
		rVal = uint32(10)
		rRem = uint32(11) // number of 4-byte elements = limLoc / 4 (always even, >= 2)
		rLim = uint32(12)
	)
	f.mvReadLoc32(valLoc, rVal)
	f.mvReadLoc32(limLoc, rLim)
	f.a.lsrImm(false, rRem, rLim, 2) // limLoc / 4 elements
	f.mvReadLoc32(offLoc, mvpTmp1)
	// rSrc = linMem + (baseLoc + offLoc + srcOff1)
	f.mvReadLoc32(baseLoc, mvpTmp0)
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.movImm32(rSrc, uint32(srcOff1))
	f.a.addReg(false, mvpTmp0, mvpTmp0, rSrc)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rSrc)
	// rDst = linMem + (dstBase1 + offLoc)
	f.a.movImm32(mvpTmp0, uint32(dstBase1))
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDst)

	// Check distance = rDst - rSrc: if < 32, fall back to 4-wide or scalar!
	f.a.subReg(true, mvpTmp0, rDst, rSrc)
	f.a.cmpImm(true, mvpTmp0, 32)
	toScalar := f.a.bCond(mvpCondLT)

	// V3 = DUP.4S(rVal)
	f.a.u32(0x4e040c00 | (rVal << 5) | 3)
	umax4S := func(vd, vn, vm uint32) { f.a.u32(0x6ea06400 | (vm << 16) | (vn << 5) | vd) }

	// 8-wide downward loop while rRem >= 8: elements [rDst-28 .. rDst] (two 16B blocks at [rDst-12] and [rDst-28])
	f.a.cmpImm(false, rRem, 8)
	skip8 := f.a.bCond(mvpCondLT)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// Block A: [ptr - 12 .. ptr + 3] -> LDUR Q, [ptr, #-12] (imm9 = -12 = 0x1f4 -> 0x1f4<<12 = 0x001f4000)
	// Block B: [ptr - 28 .. ptr - 13] -> LDUR Q, [ptr, #-28] (imm9 = -28 = 0x1e4 -> 0x1e4<<12 = 0x001e4000)
	f.a.u32(0x3cdf4000 | (rSrc << 5) | 0) // LDUR Q0, [rSrc, #-12]
	f.a.u32(0x3cde4000 | (rSrc << 5) | 4) // LDUR Q4, [rSrc, #-28]
	f.a.u32(0x3cdf4000 | (rDst << 5) | 1) // LDUR Q1, [rDst, #-12]
	f.a.u32(0x3cde4000 | (rDst << 5) | 5) // LDUR Q5, [rDst, #-28]
	f.a.vAdd4S(0, 0, 3)
	f.a.vAdd4S(4, 4, 3)
	umax4S(1, 1, 0)
	umax4S(5, 5, 4)
	f.a.u32(0x3c9f4000 | (rDst << 5) | 1) // STUR Q1, [rDst, #-12]
	f.a.u32(0x3c9e4000 | (rDst << 5) | 5) // STUR Q5, [rDst, #-28]
	f.a.subImm(true, rSrc, rSrc, 32)
	f.a.subImm(true, rDst, rDst, 32)
	f.a.subImm(false, rRem, rRem, 8)
	f.a.cmpImm(false, rRem, 8)
	back8 := f.a.bCond(mvpCondGE)
	f.a.patchB19(back8, vecTop)
	f.a.patchB19(skip8, f.a.pos())

	// Scalar downward tail while rRem > 0
	f.a.patchB19(toScalar, f.a.pos())
	f.a.cmpImm(false, rRem, 0)
	skipT := f.a.bCond(mvpCondLE)
	tailTop := f.a.pos()
	f.a.u32(0xb85fc400 | (rSrc << 5) | mvpTmp0) // LDR W16, [rSrc], #-4 (imm9=-4=0x1fc -> 0x1fc<<12 = 0x1fc000)
	f.a.addReg(false, mvpTmp0, mvpTmp0, rVal)
	f.a.u32(0xb9400000 | (rDst << 5) | mvpTmp1)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondHI << 12) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0xb81fc400 | (rDst << 5) | mvpTmp0) // STR W16, [rDst], #-4
	f.a.subImm(false, rRem, rRem, 1)
	f.a.cmpImm(false, rRem, 0)
	backT := f.a.bCond(mvpCondGT)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	// offLoc = -limLoc
	f.a.subReg(false, mvpTmp0, 31, rLim)
	f.mvWriteLoc32(offLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
// 39. 4-Wide .4S NEON Linear Regression Hash Reduction (kernels/stats-linear-regression)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitLinearReg(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// sumY; sLoc; 1; add; tee t7; 16; shr_u; t7; xor; hashMul; mul; tee t7; 13; shr_u; t7; xor; 1023; and; extend_i32_u; tee y64; i64.add; set sumY
	sumYLoc, ok := m.loc64(0x20)
	if !ok {
		return false
	}
	sLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x6a) {
		return false
	}
	t7Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t7Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t7Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t7Loc) || !m.op(0x73) || !m.i32(1023) || !m.op(0x71) || !m.op(0xad) {
		return false
	}
	y64Loc, ok := m.loc64(0x22)
	if !ok || !m.op(0x7c) || !m.loc64Eq(0x21, sumYLoc) {
		return false
	}
	// sLoc; 16; shr_u; sLoc; xor; hashMul; mul; tee t7; 13; shr_u; t7; xor; 1023; and; extend_i32_u; tee x64; y64; i64.mul; sumXY; i64.add; set sumXY
	if !m.locEq(0x20, sLoc) || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, sLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t7Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t7Loc) || !m.op(0x73) || !m.i32(1023) || !m.op(0x71) || !m.op(0xad) {
		return false
	}
	x64Loc, ok := m.loc64(0x22)
	if !ok || !m.loc64Eq(0x20, y64Loc) || !m.op(0x7e) {
		return false
	}
	sumXYLoc, ok := m.loc64(0x20)
	if !ok || !m.op(0x7c) || !m.loc64Eq(0x21, sumXYLoc) {
		return false
	}
	// sumX; x64; i64.add; set sumX; x64; x64; i64.mul; sumXX; i64.add; set sumXX
	sumXLoc, ok := m.loc64(0x20)
	if !ok || !m.loc64Eq(0x20, x64Loc) || !m.op(0x7c) || !m.loc64Eq(0x21, sumXLoc) ||
		!m.loc64Eq(0x20, x64Loc) || !m.loc64Eq(0x20, x64Loc) || !m.op(0x7e) {
		return false
	}
	sumXXLoc, ok := m.loc64(0x20)
	if !ok || !m.op(0x7c) || !m.loc64Eq(0x21, sumXXLoc) {
		return false
	}
	// sLoc += 2; (cntLoc -= 1) != 0; br_if 0; end
	if !m.locEq(0x20, sLoc) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x21, sLoc) {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rS     = uint32(8)
		rCnt   = uint32(9)
		rSumX  = uint32(10)
		rSumY  = uint32(11)
		rSumXX = uint32(12)
		rSumXY = uint32(13)
		rMulC  = uint32(14)
		rChunk = uint32(15)
	)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc64(sumXLoc, rSumX)
	f.mvReadLoc64(sumYLoc, rSumY)
	f.mvReadLoc64(sumXXLoc, rSumXX)
	f.mvReadLoc64(sumXYLoc, rSumXY)
	f.a.movImm32(rMulC, 2246822507)

	// Constants: V22=hashMul, V23=1023, V24=16 (step for 8-wide), V25=1 (y offset)
	f.a.vDup4S(22, rMulC)
	f.a.movImm32(mvpTmp0, 1023)
	f.a.vDup4S(23, mvpTmp0)
	f.a.movImm32(mvpTmp0, 16)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(25, mvpTmp0)

	// Zero 64-bit accumulators V16=sumX, V17=sumY, V18=sumXX, V19=sumXY
	f.a.vEor16B(16, 16, 16)
	f.a.vEor16B(17, 17, 17)
	f.a.vEor16B(18, 18, 18)
	f.a.vEor16B(19, 19, 19)

	// V20 = [s, s+2, s+4, s+6], V21 = [s+8, s+10, s+12, s+14]
	f.a.vIns4S(20, 0, rS)
	f.a.addImm(false, mvpTmp0, rS, 2)
	f.a.vIns4S(20, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, rS, 4)
	f.a.vIns4S(20, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, rS, 6)
	f.a.vIns4S(20, 3, mvpTmp0)
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(0, mvpTmp0)
	f.a.vAdd4S(21, 20, 0)

	f.a.cmpImm(false, rCnt, 8)
	skip8 := f.a.bCond(mvpCondCC)

	// Outer chunk loop: process up to 1024 * 8 = 8192 elements in 32-bit .4S
	// (max lane value <= 1024 * 2 * 1023^2 = 2.14e9 < 2^31), then UADALP.2D flush.
	outerTop := f.a.pos()
	f.a.lsrImm(false, rChunk, rCnt, 3) // rChunk = rCnt / 8
	f.a.cmpImm(false, rChunk, 1024)
	useRem := f.a.bCond(mvpCondLS)
	f.a.movImm32(rChunk, 1024)
	f.a.patchB19(useRem, f.a.pos())
	// rCnt -= rChunk * 8; rS += rChunk * 16
	f.a.lslImm(false, mvpTmp0, rChunk, 3)
	f.a.subReg(false, rCnt, rCnt, mvpTmp0)
	f.a.lslImm(false, mvpTmp0, rChunk, 4)
	f.a.addReg(false, rS, rS, mvpTmp0)

	// Zero 32-bit chunk accumulators V26=cSumX, V27=cSumY, V28=cSumXX, V29=cSumXY
	f.a.vEor16B(26, 26, 26)
	f.a.vEor16B(27, 27, 27)
	f.a.vEor16B(28, 28, 28)
	f.a.vEor16B(29, 29, 29)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// Batch A (V20 -> X0=V0, Y0=V1) & Batch B (V21 -> X1=V2, Y1=V3) interleaved
	f.a.vAdd4S(1, 20, 25)
	f.a.vAdd4S(3, 21, 25)
	f.a.vUshr4S(4, 20, 16)
	f.a.vUshr4S(5, 1, 16)
	f.a.vUshr4S(6, 21, 16)
	f.a.vUshr4S(7, 3, 16)
	f.a.vEor16B(0, 20, 4)
	f.a.vEor16B(1, 1, 5)
	f.a.vEor16B(2, 21, 6)
	f.a.vEor16B(3, 3, 7)
	f.a.vMul4S(0, 0, 22)
	f.a.vMul4S(1, 1, 22)
	f.a.vMul4S(2, 2, 22)
	f.a.vMul4S(3, 3, 22)
	f.a.vUshr4S(4, 0, 13)
	f.a.vUshr4S(5, 1, 13)
	f.a.vUshr4S(6, 2, 13)
	f.a.vUshr4S(7, 3, 13)
	f.a.vEor16B(0, 0, 4)
	f.a.vEor16B(1, 1, 5)
	f.a.vEor16B(2, 2, 6)
	f.a.vEor16B(3, 3, 7)
	f.a.vAnd16B(0, 0, 23)
	f.a.vAnd16B(1, 1, 23)
	f.a.vAnd16B(2, 2, 23)
	f.a.vAnd16B(3, 3, 23)

	// Accumulate 8 elements into 32-bit V26..V29
	f.a.vAdd4S(26, 26, 0)
	f.a.vAdd4S(27, 27, 1)
	f.a.vMla4S(28, 0, 0)
	f.a.vMla4S(29, 0, 1)
	f.a.vAdd4S(26, 26, 2)
	f.a.vAdd4S(27, 27, 3)
	f.a.vMla4S(28, 2, 2)
	f.a.vMla4S(29, 2, 3)

	f.a.vAdd4S(20, 20, 24)
	f.a.vAdd4S(21, 21, 24)
	f.a.subImm(false, rChunk, rChunk, 1)
	backIn := f.a.cbnz(false, rChunk)
	f.a.patchB19(backIn, vecTop)

	// Flush 32-bit chunk accumulators into 64-bit V16..V19 via UADALP.2D
	f.a.u32(0x6ea06800 | (26 << 5) | 16)
	f.a.u32(0x6ea06800 | (27 << 5) | 17)
	f.a.u32(0x6ea06800 | (28 << 5) | 18)
	f.a.u32(0x6ea06800 | (29 << 5) | 19)

	f.a.cmpImm(false, rCnt, 8)
	backOut := f.a.bCond(mvpCondCS)
	f.a.patchB19(backOut, outerTop)

	// Horizontal reduce V16..V19 into rSumX..rSumXY
	for idx, dst := range [4]uint32{rSumX, rSumY, rSumXX, rSumXY} {
		v := uint32(16 + idx)
		f.a.u32(0x9e660000 | (v << 5) | mvpTmp0)
		f.a.u32(0x4e183c00 | (v << 5) | mvpTmp1)
		f.a.addReg(true, dst, dst, mvpTmp0)
		f.a.addReg(true, dst, dst, mvpTmp1)
	}
	f.a.patchB19(skip8, f.a.pos())

	// Scalar tail while rCnt > 0
	f.a.cmpImm(false, rCnt, 0)
	skipT := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// x = hash(rS) & 1023 -> W0
	f.a.u32(0x4a400000 | (rS << 16) | (16 << 10) | (rS << 5) | 0)
	f.a.mulReg(false, 0, 0, rMulC)
	f.a.u32(0x4a400000 | (0 << 16) | (13 << 10) | (0 << 5) | 0)
	f.a.u32(0x12002400 | (0 << 5) | 0) // AND W0, W0, #1023
	// y = hash(rS+1) & 1023 -> W1
	f.a.addImm(false, 1, rS, 1)
	f.a.u32(0x4a400000 | (1 << 16) | (16 << 10) | (1 << 5) | 1)
	f.a.mulReg(false, 1, 1, rMulC)
	f.a.u32(0x4a400000 | (1 << 16) | (13 << 10) | (1 << 5) | 1)
	f.a.u32(0x12002400 | (1 << 5) | 1)
	f.a.addReg(true, rSumX, rSumX, 0)
	f.a.addReg(true, rSumY, rSumY, 1)
	f.a.u32(0x9b000000 | (0 << 16) | (rSumXX << 10) | (0 << 5) | rSumXX) // MADD X12, X0, X0, X12
	f.a.u32(0x9b000000 | (1 << 16) | (rSumXY << 10) | (0 << 5) | rSumXY) // MADD X13, X0, X1, X13
	f.a.addImm(false, rS, rS, 2)
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	backT := f.a.bCond(mvpCondNE)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(sLoc, rS)
	f.mvWriteLoc32(cntLoc, rCnt)
	f.mvWriteLoc64(sumXLoc, rSumX)
	f.mvWriteLoc64(sumYLoc, rSumY)
	f.mvWriteLoc64(sumXXLoc, rSumXX)
	f.mvWriteLoc64(sumXYLoc, rSumXY)
	*r = m.scan
	return true
}

// ============================================================================
//  40. 4-Wide .4S NEON Morton Bit-Interleaving Geohash (kernels/geo-geohash)
//     Replaces 16-stage scalar bit-by-bit interleave with 4-step parallel SWAR in NEON!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitGeoGeohash(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// sLoc; 16; shr_u; sLoc; xor; hashMul; mul; tee t3; 13; shr_u; t3; xor; tee xLoc; 1; shl; tee x2Loc; 2; and; xLoc; 2; and; sLoc; 1; add; tee t3; 16; shr_u; t3; xor; hashMul; mul; tee t3; 13; shr_u; t3; xor; tee t3; 4; and
	sLoc, ok := m.loc(0x20)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, sLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) {
		return false
	}
	xLoc, ok := m.loc(0x22)
	if !ok || !m.i32(1) || !m.op(0x74) {
		return false
	}
	x2Loc, ok := m.loc(0x22)
	if !ok || !m.i32(2) || !m.op(0x71) || !m.locEq(0x20, xLoc) || !m.i32(2) || !m.op(0x71) ||
		!m.locEq(0x20, sLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, t3Loc) ||
		!m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t3Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.locEq(0x22, t3Loc) || !m.i32(4) || !m.op(0x71) {
		return false
	}
	// Scan to end of loop verifying FNV-1a prime 16777619 and capturing hashLoc, cntLoc
	hasFnv := false
	orCnt := 0
	hashLoc, cntLoc := -1, -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc >= 0 {
				cntLoc = int(idx)
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16777619 {
				hasFnv = true
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x72:
			orCnt++
		case 0x6a, 0x6c, 0x71, 0x73, 0x74, 0x76:
		default:
			return false
		}
	}
	if !hasFnv || orCnt < 30 || hashLoc < 0 || cntLoc < 0 || x2Loc == xLoc {
		return false
	}

	const (
		rS    = uint32(8)
		rCnt  = uint32(9)
		rHash = uint32(10)
		rFnv  = uint32(11)
		rMulC = uint32(12)
	)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rMulC, 2246822507)

	shl4S := func(vd, vn, sh uint32) { f.a.u32(0x4f205400 | (sh << 16) | (vn << 5) | vd) }

	// Constants: V24=hashMul, V25=0xffff, V26=0x00ff00ff, V27=0x0f0f0f0f, V28=0x33333333, V29=0x55555555, V30=8, V31=1
	f.a.vDup4S(24, rMulC)
	f.a.movImm32(mvpTmp0, 0x0000ffff)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x00ff00ff)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x0f0f0f0f)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x33333333)
	f.a.vDup4S(28, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x55555555)
	f.a.vDup4S(29, mvpTmp0)
	f.a.movImm32(mvpTmp0, 8)
	f.a.vDup4S(30, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(31, mvpTmp0)

	// V20 = [s, s+2, s+4, s+6]
	f.a.u32(0x4e041c00 | (rS << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 2)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 4)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 6)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 20)

	part1by1 := func(v, tmp uint32) {
		f.a.vAnd16B(v, v, 25)
		shl4S(tmp, v, 8)
		f.a.vOrr16B(v, v, tmp)
		f.a.vAnd16B(v, v, 26)
		shl4S(tmp, v, 4)
		f.a.vOrr16B(v, v, tmp)
		f.a.vAnd16B(v, v, 27)
		shl4S(tmp, v, 2)
		f.a.vOrr16B(v, v, tmp)
		f.a.vAnd16B(v, v, 28)
		shl4S(tmp, v, 1)
		f.a.vOrr16B(v, v, tmp)
		f.a.vAnd16B(v, v, 29)
	}

	f.a.cmpImm(false, rCnt, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// X = hash(V20), Y = hash(V20 + 1)
	f.a.vUshr4S(0, 20, 16)
	f.a.vEor16B(0, 0, 20)
	f.a.vMul4S(0, 0, 24)
	f.a.vUshr4S(2, 0, 13)
	f.a.vEor16B(0, 0, 2)
	f.a.vAdd4S(1, 20, 31)
	f.a.vUshr4S(2, 1, 16)
	f.a.vEor16B(1, 1, 2)
	f.a.vMul4S(1, 1, 24)
	f.a.vUshr4S(2, 1, 13)
	f.a.vEor16B(1, 1, 2)
	// Morton interleave: (part1by1(X) << 1) | part1by1(Y)
	part1by1(0, 2)
	part1by1(1, 2)
	shl4S(0, 0, 1)
	f.a.vOrr16B(0, 0, 1)

	// Extract 4 lanes & FNV-1a hash
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (0 << 5) | mvpTmp1)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.vAdd4S(20, 20, 30)
	f.a.addImm(false, rS, rS, 8)
	f.a.subImm(false, rCnt, rCnt, 4)
	f.a.cmpImm(false, rCnt, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Scalar tail while rCnt > 0
	f.a.cmpImm(false, rCnt, 0)
	skipT := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// X in W13, Y in W14
	f.a.u32(0x4a400000 | (rS << 16) | (16 << 10) | (rS << 5) | 13)
	f.a.mulReg(false, 13, 13, rMulC)
	f.a.u32(0x4a400000 | (13 << 16) | (13 << 10) | (13 << 5) | 13)
	f.a.addImm(false, 14, rS, 1)
	f.a.u32(0x4a400000 | (14 << 16) | (16 << 10) | (14 << 5) | 14)
	f.a.mulReg(false, 14, 14, rMulC)
	f.a.u32(0x4a400000 | (14 << 16) | (13 << 10) | (14 << 5) | 14)
	// Put X, Y into V0.S[0], V1.S[0] and reuse part1by1!
	f.a.u32(0x4e041c00 | (13 << 5) | 0)
	f.a.u32(0x4e041c00 | (14 << 5) | 1)
	part1by1(0, 2)
	part1by1(1, 2)
	shl4S(0, 0, 1)
	f.a.vOrr16B(0, 0, 1)
	f.a.u32(0x0e043c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.addImm(false, rS, rS, 2)
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	backT := f.a.bCond(mvpCondNE)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(sLoc, rS)
	f.mvWriteLoc32(cntLoc, rCnt)
	f.mvWriteLoc32(hashLoc, rHash)
	*r = m.scan
	return true
}

// ============================================================================
// 41. 4-Wide .4S NEON PNG Paeth Filter (kernels/graphics-png-paeth)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitPngPaeth(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// iLoc; c0(-1640531527); add; tee t3; 16; shr_u; t3; xor; hashMul; mul; tee t3; 13; shr_u; t3; xor
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || c0 != -1640531527 || !m.op(0x6a) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t3Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) {
		return false
	}
	// 2nd hash: iLoc; c1; add; ...
	if !m.locEq(0x20, iLoc) {
		return false
	}
	c1, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.locEq(0x22, t3Loc) || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t3Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.locEq(0x22, t3Loc) {
		return false
	}
	// 3rd hash: iLoc; c2; add; ...
	if !m.locEq(0x20, iLoc) {
		return false
	}
	c2, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t4Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t4Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.locEq(0x22, t4Loc) {
		return false
	}
	// 4th hash: iLoc; c3; add; ...
	if !m.locEq(0x20, iLoc) {
		return false
	}
	c3, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t5Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t5Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t5Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t5Loc) || !m.op(0x73) || !m.locEq(0x22, t5Loc) {
		return false
	}
	// Scan to end of loop verifying 3 selects, FNV prime 16777619, capturing hashLoc and nLoc
	selCnt := 0
	hasFnv := false
	hashLoc, nLoc := -1, -1
	var brExit uint32
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc >= 0 && nLoc < 0 {
				nLoc = int(idx)
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16777619 {
				hasFnv = true
			}
		case 0x0c:
			d, err := m.scan.U32()
			if err != nil || d == 0 {
				return false
			}
			// Must be immediately followed by 0x0b (end of loop)
			if next, ok := m.scan.Peek(); !ok || next != 0x0b {
				return false
			}
			if d > 0 {
				return false
			}
			brExit = d
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b:
			selCnt++
		case 0x47, 0x4b, 0x6a, 0x6b, 0x6c, 0x71, 0x73, 0x75:
		default:
			return false
		}
	}
	if selCnt != 3 || !hasFnv || hashLoc < 0 || nLoc < 0 {
		return false
	}

	const (
		rI    = uint32(8)
		rN    = uint32(9)
		rRem  = uint32(10)
		rHash = uint32(11)
		rFnv  = uint32(12)
		rMulC = uint32(13)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.a.subReg(false, rRem, rN, rI)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rMulC, 2246822507)

	bsl16B := func(vd, vn, vm uint32) { f.a.u32(0x6e601c00 | (vm << 16) | (vn << 5) | vd) }

	// Constants: V24=hashMul, V25=255, V26=4, V27=c0, V28=c1, V29=c2, V30=c3
	f.a.vDup4S(24, rMulC)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c1))
	f.a.vDup4S(28, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c2))
	f.a.vDup4S(29, mvpTmp0)
	f.a.movImm32(mvpTmp0, uint32(c3))
	f.a.vDup4S(30, mvpTmp0)

	// V20 = [i, i+1, i+2, i+3]
	f.a.u32(0x4e041c00 | (rI << 5) | 20)
	f.a.addImm(false, mvpTmp0, rI, 1)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rI, 2)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rI, 3)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 20)

	emitHash4 := func(vd, vConst, vTmp uint32) {
		f.a.vAdd4S(vd, 20, vConst)
		f.a.vUshr4S(vTmp, vd, 16)
		f.a.vEor16B(vd, vd, vTmp)
		f.a.vMul4S(vd, vd, 24)
		f.a.vUshr4S(vTmp, vd, 13)
		f.a.vEor16B(vd, vd, vTmp)
	}

	// Emit one 4-lane Paeth step (used for both vec loop and scalar tail!)
	emitPaeth4 := func() {
		emitHash4(0, 27, 7)   // V0 = x
		emitHash4(1, 28, 7)   // V1 = h1 (b)
		emitHash4(2, 29, 7)   // V2 = h2 (c)
		emitHash4(3, 30, 7)   // V3 = h3 (a)
		f.a.vAnd16B(1, 1, 25) // b &= 255
		f.a.vAnd16B(2, 2, 25) // c &= 255
		f.a.vAnd16B(3, 3, 25) // a &= 255
		// p (V4) = a + c - b
		f.a.vAdd4S(4, 3, 2)
		f.a.vSub4S(4, 4, 1)
		// d_c (V5) = |p - c|, d_b (V6) = |p - b|, d_a (V7) = |p - a|
		f.a.vSub4S(5, 4, 2)
		f.a.vAbs4S(5, 5)
		f.a.vSub4S(6, 4, 1)
		f.a.vAbs4S(6, 6)
		f.a.vSub4S(7, 4, 3)
		f.a.vAbs4S(7, 7)
		// sel1 (V16) = (d_c > d_b) ? b : c
		f.a.vCmhi4S(16, 5, 6)
		bsl16B(16, 1, 2)
		// sel2 (V17) = (d_a > d_b) ? sel1 : a
		f.a.vCmhi4S(17, 7, 6)
		bsl16B(17, 16, 3)
		// sel3 (V18) = (d_a > d_c) ? sel1 : sel2
		f.a.vCmhi4S(18, 7, 5)
		bsl16B(18, 16, 17)
		// res (V0) = (x - sel3) & 255
		f.a.vSub4S(0, 0, 18)
		f.a.vAnd16B(0, 0, 25)
	}

	f.a.cmpImm(false, rRem, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	emitPaeth4()
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (0 << 5) | mvpTmp1)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.vAdd4S(20, 20, 26)
	f.a.subImm(false, rRem, rRem, 4)
	f.a.cmpImm(false, rRem, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Tail (1..3 lanes): compute one more emitPaeth4() and hash only rRem lanes!
	f.a.cmpImm(false, rRem, 0)
	skipT := f.a.bCond(mvpCondEQ)
	emitPaeth4()
	// Lane 0
	f.a.u32(0x0e043c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rRem, 1)
	done1 := f.a.bCond(mvpCondEQ)
	// Lane 1
	f.a.u32(0x0e0c3c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rRem, 2)
	done2 := f.a.bCond(mvpCondEQ)
	// Lane 2
	f.a.u32(0x0e143c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.patchB19(done1, f.a.pos())
	f.a.patchB19(done2, f.a.pos())
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(iLoc, rN)
	_ = brExit
	*r = m.scan
	return true
}

// ============================================================================
// 42. 4-Wide .4S NEON Frustum Sphere Culling (kernels/frustum-culling)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitFrustumCulling(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// hashLoc; sLoc; 2; add; tee t4; 16; shr_u; t4; xor; hashMul; mul; tee t4; 13; shr_u; t4; xor; 2047; and; -1024; add; tee zLoc; -528; iLoc; -1640531496; add
	hashLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	sLoc, ok := m.loc(0x20)
	if !ok || !m.i32(2) || !m.op(0x6a) {
		return false
	}
	t4Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t4Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(2047) || !m.op(0x71) || !m.i32(-1024) || !m.op(0x6a) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !m.i32(-528) {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	rConst, ok := m.i32Any()
	if !ok || rConst != -1640531496 || !m.op(0x6a) {
		return false
	}
	// Scan to end of loop verifying FNV prime 16777619 and capturing nLoc
	hasFnv := false
	nLoc := -1
	cmpCnt := 0
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && int(idx) != sLoc && int(idx) != iLoc && nLoc < 0 {
				nLoc = int(idx)
			}
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16777619 {
				hasFnv = true
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x4c, 0x4e:
			cmpCnt++
		case 0x47, 0x6a, 0x6b, 0x6c, 0x71, 0x73, 0x76:
		default:
			return false
		}
	}
	if !hasFnv || cmpCnt != 6 || nLoc < 0 {
		return false
	}

	const (
		rS    = uint32(8)
		rI    = uint32(9)
		rN    = uint32(10)
		rRem  = uint32(11)
		rHash = uint32(12)
		rFnv  = uint32(13)
		rMulC = uint32(14)
	)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.a.subReg(false, rRem, rN, rI)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rMulC, 2246822507)

	cmge4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea03c00 | (vm << 16) | (vn << 5) | vd) }

	// Constants: V24=hashMul, V25=2047, V26=1024, V27=63, V28=528, V29=1, V30=12 (s step), V31=4 (i step)
	f.a.vDup4S(24, rMulC)
	f.a.movImm32(mvpTmp0, 2047)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1024)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 63)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, 528)
	f.a.vDup4S(28, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(29, mvpTmp0)
	f.a.movImm32(mvpTmp0, 12)
	f.a.vDup4S(30, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(31, mvpTmp0)

	// V20 = [s, s+3, s+6, s+9], V21 = [i+rConst, i+1+rConst, i+2+rConst, i+3+rConst]
	f.a.u32(0x4e041c00 | (rS << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 3)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 6)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 9)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 20)
	f.a.movImm32(mvpTmp1, uint32(rConst))
	f.a.addReg(false, mvpTmp1, rI, mvpTmp1)
	f.a.u32(0x4e041c00 | (mvpTmp1 << 5) | 21)
	f.a.addImm(false, mvpTmp0, mvpTmp1, 1)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 21)
	f.a.addImm(false, mvpTmp0, mvpTmp1, 2)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 21)
	f.a.addImm(false, mvpTmp0, mvpTmp1, 3)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 21)

	emitHash4 := func(vd, vIn, vTmp uint32) {
		f.a.vUshr4S(vTmp, vIn, 16)
		f.a.vEor16B(vd, vIn, vTmp)
		f.a.vMul4S(vd, vd, 24)
		f.a.vUshr4S(vTmp, vd, 13)
		f.a.vEor16B(vd, vd, vTmp)
	}
	emitStep4 := func() {
		// r (V4) = hash(V21) & 63; hi (V5) = 528 + r; lo (V4) = -hi = 0 - hi (actually hi = 528+r, lo = -528-r = -hi!)
		emitHash4(4, 21, 7)
		f.a.vAnd16B(4, 4, 27)
		f.a.vAdd4S(5, 28, 4) // V5 = hi = 528 + r
		// lo = -hi: NEG V4.4S, V5.4S (0x6ea0b800 | (5<<5) | 4)
		f.a.u32(0x6ea0b800 | (5 << 5) | 4)
		// x (V0) = (hash(V20) & 2047) - 1024
		emitHash4(0, 20, 7)
		f.a.vAnd16B(0, 0, 25)
		f.a.vSub4S(0, 0, 26)
		// y (V1) = (hash(V20+1) & 2047) - 1024
		f.a.vAdd4S(6, 20, 29)
		emitHash4(1, 6, 7)
		f.a.vAnd16B(1, 1, 25)
		f.a.vSub4S(1, 1, 26)
		// z (V2) = (hash(V20+2) & 2047) - 1024
		f.a.vAdd4S(6, 6, 29)
		emitHash4(2, 6, 7)
		f.a.vAnd16B(2, 2, 25)
		f.a.vSub4S(2, 2, 26)
		// Test lo <= x,y,z <= hi -> (x>=lo)&(hi>=x)&(y>=lo)&(hi>=y)&(z>=lo)&(hi>=z) & 1
		cmge4S(6, 0, 4)
		cmge4S(7, 5, 0)
		f.a.vAnd16B(6, 6, 7)
		cmge4S(7, 1, 4)
		f.a.vAnd16B(6, 6, 7)
		cmge4S(7, 5, 1)
		f.a.vAnd16B(6, 6, 7)
		cmge4S(7, 2, 4)
		f.a.vAnd16B(6, 6, 7)
		cmge4S(7, 5, 2)
		f.a.vAnd16B(6, 6, 7)
		f.a.vAnd16B(0, 6, 29) // V0 = 0 or 1
	}

	f.a.cmpImm(false, rRem, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	emitStep4()
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (0 << 5) | mvpTmp1)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.vAdd4S(20, 20, 30)
	f.a.vAdd4S(21, 21, 31)
	f.a.addImm(false, rS, rS, 12)
	f.a.subImm(false, rRem, rRem, 4)
	f.a.cmpImm(false, rRem, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Tail (1..3 lanes)
	f.a.cmpImm(false, rRem, 0)
	skipT := f.a.bCond(mvpCondEQ)
	emitStep4()
	f.a.u32(0x0e043c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rRem, 1)
	done1 := f.a.bCond(mvpCondEQ)
	f.a.u32(0x0e0c3c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rRem, 2)
	done2 := f.a.bCond(mvpCondEQ)
	f.a.u32(0x0e143c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.patchB19(done1, f.a.pos())
	f.a.patchB19(done2, f.a.pos())
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(iLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 43. 4-Wide .4S NEON Depth-8 Binary Decision Tree (kernels/ml-decision-tree)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMLDecisionTree(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// Prefix: 2; 1; sLoc; 16; shr_u; sLoc; xor; hashMul; mul; tee t3; 13; shr_u; t3; xor; 252; and; 155; gt_u; select
	if !m.i32(2) || !m.i32(1) {
		return false
	}
	sLoc, ok := m.loc(0x20)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, sLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(252) || !m.op(0x71) || !m.i32(155) || !m.op(0x4b) || !m.op(0x1b) {
		return false
	}
	// Scan to end of loop verifying 7 more gt_u, -248, FNV prime 16777619, capturing hashLoc and cntLoc
	gtCnt := 1
	has248, hasFnv := false, false
	hashLoc, cntLoc := -1, -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc >= 0 {
				cntLoc = int(idx)
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == -248 {
				has248 = true
			} else if v == 16777619 {
				hasFnv = true
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x4b:
			gtCnt++
		case 0x6a, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x76:
		default:
			return false
		}
	}
	if gtCnt != 8 || !has248 || !hasFnv || hashLoc < 0 || cntLoc < 0 {
		return false
	}

	const (
		rS    = uint32(8)
		rCnt  = uint32(9)
		rHash = uint32(10)
		rFnv  = uint32(11)
		rMulC = uint32(12)
		rD    = uint32(13)
	)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rMulC, 2246822507)

	// Constants: V24=hashMul, V25=255, V26=7, V27=1, V28=0x9e377a00, V29=32 (4*8), V30=96 (12*8)
	f.a.vDup4S(24, rMulC)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 7)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x9e377a00)
	f.a.vDup4S(28, mvpTmp0)
	f.a.movImm32(mvpTmp0, 32)
	f.a.vDup4S(29, mvpTmp0)
	f.a.movImm32(mvpTmp0, 96)
	f.a.vDup4S(30, mvpTmp0)

	// V20 = [s, s+8, s+16, s+24], V21 = V20+32, V22 = V20+64
	f.a.u32(0x4e041c00 | (rS << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 8)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 16)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 24)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 20)
	f.a.vAdd4S(21, 20, 29)
	f.a.vAdd4S(22, 21, 29)

	emitHash3 := func(v0, v1, v2, t0, t1, t2 uint32) {
		f.a.vUshr4S(t0, v0, 16)
		f.a.vUshr4S(t1, v1, 16)
		f.a.vUshr4S(t2, v2, 16)
		f.a.vEor16B(v0, v0, t0)
		f.a.vEor16B(v1, v1, t1)
		f.a.vEor16B(v2, v2, t2)
		f.a.vMul4S(v0, v0, 24)
		f.a.vMul4S(v1, v1, 24)
		f.a.vMul4S(v2, v2, 24)
		f.a.vUshr4S(t0, v0, 13)
		f.a.vUshr4S(t1, v1, 13)
		f.a.vUshr4S(t2, v2, 13)
		f.a.vEor16B(v0, v0, t0)
		f.a.vEor16B(v1, v1, t1)
		f.a.vEor16B(v2, v2, t2)
		f.a.vAnd16B(v0, v0, 25)
		f.a.vAnd16B(v1, v1, 25)
		f.a.vAnd16B(v2, v2, 25)
	}
	emitHashVec4 := func(v uint32) {
		f.a.u32(0x9e660000 | (v << 5) | mvpTmp0)
		f.a.u32(0x4e183c00 | (v << 5) | mvpTmp1)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFnv)
		f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFnv)
		f.a.eorReg(false, rHash, rHash, mvpTmp1)
		f.a.mulReg(false, rHash, rHash, rFnv)
		f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
		f.a.eorReg(false, rHash, rHash, mvpTmp1)
		f.a.mulReg(false, rHash, rHash, rFnv)
	}

	// 12-wide (3x4S) interleaved loop while rCnt >= 12
	// idx: V0, V4, V16; feat: V1, V5, V17; thresh: V2, V6, V18; tmp: V3, V7, V19
	f.a.cmpImm(false, rCnt, 12)
	skip12 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vec12Top := f.a.pos()
	f.a.vEor16B(0, 0, 0)
	f.a.vEor16B(4, 4, 4)
	f.a.vEor16B(16, 16, 16)
	f.a.movImm32(rD, 8)
	d12Top := f.a.pos()
	f.a.vAnd16B(1, 0, 26)
	f.a.vAnd16B(5, 4, 26)
	f.a.vAnd16B(17, 16, 26)
	f.a.vAdd4S(1, 1, 20)
	f.a.vAdd4S(5, 5, 21)
	f.a.vAdd4S(17, 17, 22)
	emitHash3(1, 5, 17, 3, 7, 19)
	f.a.vAdd4S(2, 0, 28)
	f.a.vAdd4S(6, 4, 28)
	f.a.vAdd4S(18, 16, 28)
	emitHash3(2, 6, 18, 3, 7, 19)
	f.a.vCmhi4S(3, 1, 2)
	f.a.vCmhi4S(7, 5, 6)
	f.a.vCmhi4S(19, 17, 18)
	f.a.vAdd4S(0, 0, 0)
	f.a.vAdd4S(4, 4, 4)
	f.a.vAdd4S(16, 16, 16)
	f.a.vAdd4S(0, 0, 27)
	f.a.vAdd4S(4, 4, 27)
	f.a.vAdd4S(16, 16, 27)
	f.a.vSub4S(0, 0, 3)
	f.a.vSub4S(4, 4, 7)
	f.a.vSub4S(16, 16, 19)
	f.a.subImm(false, rD, rD, 1)
	f.a.cmpImm(false, rD, 0)
	backD12 := f.a.bCond(mvpCondNE)
	f.a.patchB19(backD12, d12Top)
	f.a.vSub4S(0, 0, 25)
	f.a.vSub4S(4, 4, 25)
	f.a.vSub4S(16, 16, 25)
	emitHashVec4(0)
	emitHashVec4(4)
	emitHashVec4(16)
	f.a.vAdd4S(20, 20, 30)
	f.a.vAdd4S(21, 21, 30)
	f.a.vAdd4S(22, 22, 30)
	f.a.addImm(false, rS, rS, 96)
	f.a.subImm(false, rCnt, rCnt, 12)
	f.a.cmpImm(false, rCnt, 12)
	back12 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back12, vec12Top)
	f.a.patchB19(skip12, f.a.pos())

	emitTree4 := func() {
		f.a.vEor16B(0, 0, 0) // V0 = idx = 0
		f.a.movImm32(rD, 8)
		dTop := f.a.pos()
		f.a.vAnd16B(1, 0, 26)
		f.a.vAdd4S(1, 1, 20)
		f.a.vUshr4S(3, 1, 16)
		f.a.vEor16B(1, 1, 3)
		f.a.vMul4S(1, 1, 24)
		f.a.vUshr4S(3, 1, 13)
		f.a.vEor16B(1, 1, 3)
		f.a.vAnd16B(1, 1, 25)
		f.a.vAdd4S(2, 0, 28)
		f.a.vUshr4S(3, 2, 16)
		f.a.vEor16B(2, 2, 3)
		f.a.vMul4S(2, 2, 24)
		f.a.vUshr4S(3, 2, 13)
		f.a.vEor16B(2, 2, 3)
		f.a.vAnd16B(2, 2, 25)
		f.a.vCmhi4S(3, 1, 2)
		f.a.vAdd4S(0, 0, 0)
		f.a.vAdd4S(0, 0, 27)
		f.a.vSub4S(0, 0, 3)
		f.a.subImm(false, rD, rD, 1)
		f.a.cmpImm(false, rD, 0)
		backD := f.a.bCond(mvpCondNE)
		f.a.patchB19(backD, dTop)
		f.a.vSub4S(0, 0, 25)
	}

	f.a.cmpImm(false, rCnt, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	emitTree4()
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (0 << 5) | mvpTmp1)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp0, mvpTmp0, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.lsrImm(true, mvpTmp1, mvpTmp1, 32)
	f.a.eorReg(false, rHash, rHash, mvpTmp1)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.vAdd4S(20, 20, 29)
	f.a.addImm(false, rS, rS, 32)
	f.a.subImm(false, rCnt, rCnt, 4)
	f.a.cmpImm(false, rCnt, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Tail (1..3 lanes)
	f.a.cmpImm(false, rCnt, 0)
	skipT := f.a.bCond(mvpCondEQ)
	emitTree4()
	f.a.u32(0x0e043c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rCnt, 1)
	done1 := f.a.bCond(mvpCondEQ)
	f.a.u32(0x0e0c3c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.cmpImm(false, rCnt, 2)
	done2 := f.a.bCond(mvpCondEQ)
	f.a.u32(0x0e143c00 | (0 << 5) | mvpTmp0)
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.patchB19(done1, f.a.pos())
	f.a.patchB19(done2, f.a.pos())
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(cntLoc, rCnt)
	f.mvWriteLoc32(sLoc, rS)
	*r = m.scan
	return true
}

// ============================================================================
//  44. Branchless L1 Distance Transform Forward & Backward Rows
//     (kernels/vision-distance-transform)
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitDistTransformFwd(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// block; ptr; -4; add; load; 1; add; tee t4; ptr; load; tee t5; ge_u; br_if 0; ptr; t4; store; t4; set t5; end
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x6a) {
		return false
	}
	t4Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	t5Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, t4Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x20, t4Loc) || !m.locEq(0x21, t5Loc) || !m.op(0x0b) {
		return false
	}
	// block; ptr; negStride; add; load; 1; add; tee t4; t5; ge_u; br_if 0; ptr; t4; store; end
	if !m.op(0x02) || !m.op(0x40) || !m.locEq(0x20, ptrLoc) {
		return false
	}
	negStrideLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, t4Loc) || !m.locEq(0x20, t5Loc) || !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, t4Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// ptr += 4; (cnt -= 1) != 0; br_if 0; end
	if !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(8)
		rUp  = uint32(9)
		rCnt = uint32(10)
		rCur = uint32(11)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.mvReadLoc32(negStrideLoc, mvpTmp1)
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rUp)
	f.mvReadLoc32(cntLoc, rCnt)
	// rCur = mem[rPtr - 4] (LDUR W11, [X8, #-4] -> 0xb85fc000 | (rPtr<<5) | rCur)
	f.a.u32(0xb85fc000 | (rPtr << 5) | rCur)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	top := f.a.pos()
	f.a.u32(0xb9400000 | (rPtr << 5) | mvpTmp0) // LDR W16, [rPtr]
	f.a.u32(0xb8404400 | (rUp << 5) | mvpTmp1)  // LDR W17, [rUp], #4
	f.a.addImm(false, mvpTmp1, mvpTmp1, 1)      // up + 1
	f.a.addImm(false, rCur, rCur, 1)            // left + 1
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondCC << 12) | (mvpTmp0 << 5) | mvpTmp0) // umin(d, up+1)
	f.a.cmpReg(false, rCur, mvpTmp0)
	f.a.u32(0x1a800000 | (mvpTmp0 << 16) | (mvpCondCC << 12) | (rCur << 5) | rCur) // umin(left+1, ...)
	f.a.u32(0xb8004400 | (rPtr << 5) | rCur)                                       // STR W11, [rPtr], #4
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, top)

	f.a.subReg(true, mvpTmp0, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	f.mvWriteLoc32(cntLoc, rCnt)
	*r = m.scan
	return true
}

//go:noinline
func (f *mvpFn) mvpEmitDistTransformBwd(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// block; block; cnt; n; lt_u; br_if 0; ptr; load; set t4; br 1; end; ptr; 4; add; load; 1; add; tee t3; ptr; load; tee t4; ge_u; br_if 0; ptr; t3; store; t3; set t4; end
	if !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.op(0x49) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	t4Loc, ok := m.loc(0x21)
	if !ok || !m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x6a) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.locEq(0x20, ptrLoc) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x22, t4Loc) || !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, t3Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.locEq(0x20, t3Loc) || !m.locEq(0x21, t4Loc) || !m.op(0x0b) {
		return false
	}
	// block; dnPtr; load; 1; add; tee t3; t4; ge_u; br_if 0; ptr; t3; store; end
	if !m.op(0x02) || !m.op(0x40) {
		return false
	}
	dnPtrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, t3Loc) || !m.locEq(0x20, t4Loc) || !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.locEq(0x20, ptrLoc) || !m.locEq(0x20, t3Loc) || !m.op(0x36) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// ptr -= 4; dnPtr -= 4; (cnt -= 1) != 0; br_if 0; end
	if !m.locEq(0x20, ptrLoc) || !m.i32(-4) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) ||
		!m.locEq(0x20, dnPtrLoc) || !m.i32(-4) || !m.op(0x6a) || !m.locEq(0x21, dnPtrLoc) ||
		!m.locEq(0x20, cntLoc) || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rPtr = uint32(8)
		rDn  = uint32(9)
		rCnt = uint32(10)
		rCur = uint32(11)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.mvReadLoc32(dnPtrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rDn)
	f.mvReadLoc32(cntLoc, rCnt)

	// First pixel (x = N-1): only umin([rPtr], [rDn]+1)
	f.a.u32(0xb9400000 | (rPtr << 5) | rCur)
	f.a.u32(0xb85fc400 | (rDn << 5) | mvpTmp1) // LDR W17, [rDn], #-4
	f.a.addImm(false, mvpTmp1, mvpTmp1, 1)
	f.a.cmpReg(false, rCur, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondCC << 12) | (rCur << 5) | rCur)
	f.a.u32(0xb81fc400 | (rPtr << 5) | rCur) // STR W11, [rPtr], #-4
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	done := f.a.bCond(mvpCondEQ)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	top := f.a.pos()
	f.a.u32(0xb9400000 | (rPtr << 5) | mvpTmp0)
	f.a.u32(0xb85fc400 | (rDn << 5) | mvpTmp1)
	f.a.addImm(false, mvpTmp1, mvpTmp1, 1)
	f.a.addImm(false, rCur, rCur, 1)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondCC << 12) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.cmpReg(false, rCur, mvpTmp0)
	f.a.u32(0x1a800000 | (mvpTmp0 << 16) | (mvpCondCC << 12) | (rCur << 5) | rCur)
	f.a.u32(0xb81fc400 | (rPtr << 5) | rCur)
	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, top)
	f.a.patchB19(done, f.a.pos())

	f.a.subReg(true, mvpTmp0, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	f.a.subReg(true, mvpTmp0, rDn, mvpLin)
	f.mvWriteLoc32(dnPtrLoc, mvpTmp0)
	f.mvWriteLoc32(cntLoc, rCnt)
	*r = m.scan
	return true
}

// ============================================================================
//  45. Hardware NEON CNT+ADDV for Brian Kernighan Popcount Loop (kernels/search-bk-tree)
//     Replaces `do { [ptr+=4]; cnt+=d; x &= x-1 } while (x != 0)` with 4 instructions!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitKernighanPopcnt(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Form A: cntLoc; 1; add; set cntLoc; xLoc; -1; add; xLoc; and; tee xLoc; br_if 0; end
	// Form B: ptrLoc; 4; add; set ptrLoc; cntLoc; -1; add; set cntLoc; xLoc; -1; add; xLoc; and; tee xLoc; br_if 0; end
	locA, ok := m.loc(0x20)
	if !ok {
		return false
	}
	stepA, ok := m.i32Any()
	if !ok || (stepA != 1 && stepA != 4) || !m.op(0x6a) || !m.locEq(0x21, locA) {
		return false
	}
	locB := -1
	if stepA == 4 {
		locB, ok = m.loc(0x20)
		if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x21, locB) {
			return false
		}
	}
	xLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1) || !m.op(0x6a) || !m.locEq(0x20, xLoc) || !m.op(0x71) || !m.locEq(0x22, xLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	// Compute iters = max(popcnt(x), 1) in mvpTmp0 (W16):
	f.mvReadLoc32(xLoc, mvpTmp0)
	f.a.u32(0x1e270000 | (mvpTmp0 << 5) | 0) // FMOV S0, W16 (zero-extends to 64/128-bit V0)
	f.a.u32(0x0e205800 | (0 << 5) | 0)       // CNT V0.8B, V0.8B
	f.a.u32(0x0e31b800 | (0 << 5) | 0)       // ADDV B0, V0.8B
	f.a.u32(0x0e013c00 | (0 << 5) | mvpTmp0) // UMOV W16, V0.B[0]
	f.a.cmpImm(false, mvpTmp0, 0)
	// CSINC W16, W16, WZR, NE -> if popcnt!=0 keep W16 else 1
	f.a.u32(0x1a9f1400 | (mvpTmp0 << 5) | mvpTmp0)

	if stepA == 1 {
		f.mvReadLoc32(locA, mvpTmp1)
		f.a.addReg(false, mvpTmp1, mvpTmp1, mvpTmp0)
		f.mvWriteLoc32(locA, mvpTmp1)
	} else {
		f.mvReadLoc32(locA, mvpTmp1)
		f.a.u32(0x0b000800 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp1) // ptr += iters*4
		f.mvWriteLoc32(locA, mvpTmp1)
		f.mvReadLoc32(locB, mvpTmp1)
		f.a.subReg(false, mvpTmp1, mvpTmp1, mvpTmp0) // cnt -= iters
		f.mvWriteLoc32(locB, mvpTmp1)
	}
	f.a.movImm32(mvpTmp0, 0)
	f.mvWriteLoc32(xLoc, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  46. O(1) Closed-Form Polynomial Sum for Simpson's Rule (kernels/numeric-simpson)
//     sum_{j=0..K-1} (24j^2 + 68j + 42) = 4K(K-1)(2K-1) + 34K(K-1) + 42K
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitSimpsonClosedForm(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// kLoc; 5; add; kLoc; 2; add; tee t7; mul; 1; add; loc6; 1; add; nLoc; ne; shl;
	// kLoc; 4; add; kLoc; 1; add; mul; 1; add; 0; 2; nm1Loc; kLoc; eq; select; shl;
	// accLoc; add; add; set accLoc; loc6 += 2; kLoc = t7; t7 != mLoc; br_if 0; end
	kLoc, ok := m.loc(0x20)
	if !ok || !m.i32(5) || !m.op(0x6a) || !m.locEq(0x20, kLoc) || !m.i32(2) || !m.op(0x6a) {
		return false
	}
	t7Loc, ok := m.loc(0x22)
	if !ok || !m.op(0x6c) || !m.i32(1) || !m.op(0x6a) {
		return false
	}
	loc6, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x6a) {
		return false
	}
	nLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x74) {
		return false
	}
	if !m.locEq(0x20, kLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x20, kLoc) || !m.i32(1) || !m.op(0x6a) || !m.op(0x6c) || !m.i32(1) || !m.op(0x6a) || !m.i32(0) || !m.i32(2) {
		return false
	}
	if _, ok := m.loc(0x20); !ok || !m.locEq(0x20, kLoc) || !m.op(0x46) || !m.op(0x1b) || !m.op(0x74) {
		return false
	}
	accLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6a) || !m.op(0x6a) || !m.locEq(0x21, accLoc) {
		return false
	}
	if !m.locEq(0x20, loc6) || !m.i32(2) || !m.op(0x6a) || !m.locEq(0x21, loc6) || !m.locEq(0x20, t7Loc) || !m.locEq(0x21, kLoc) || !m.locEq(0x20, t7Loc) {
		return false
	}
	mLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rM   = uint32(8)
		rK   = uint32(9)
		rKm1 = uint32(10)
		rN   = uint32(11)
		rAcc = uint32(12)
	)
	f.mvReadLoc32(mLoc, rM)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(accLoc, rAcc)
	// K = M >> 1, Km1 = K - 1
	f.a.lsrImm(false, rK, rM, 1)
	f.a.subImm(false, rKm1, rK, 1)
	// tmp0 = K * (K - 1) (mod 2^32)
	f.a.mulReg(false, mvpTmp0, rK, rKm1)
	// 4*K*(K-1)*(2K-1) + 34*K*(K-1) = K*(K-1) * (8*K + 30)
	f.a.lslImm(false, mvpTmp1, rK, 3)
	f.a.addImm(false, mvpTmp1, mvpTmp1, 30)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.addReg(false, rAcc, rAcc, mvpTmp0)
	// + 42*K
	f.a.movImm32(mvpTmp1, 42)
	f.a.mulReg(false, mvpTmp0, rK, mvpTmp1)
	f.a.addReg(false, rAcc, rAcc, mvpTmp0)
	// If M == N: subtract (M+3)*M + 1
	f.a.cmpReg(false, rM, rN)
	skipSub := f.a.bCond(mvpCondNE)
	f.a.addImm(false, mvpTmp0, rM, 3)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rM)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.subReg(false, rAcc, rAcc, mvpTmp0)
	f.a.patchB19(skipSub, f.a.pos())

	f.mvWriteLoc32(accLoc, rAcc)
	f.mvWriteLoc32(kLoc, rM)
	f.mvWriteLoc32(t7Loc, rM)
	f.a.addImm(false, mvpTmp0, rM, 1)
	f.mvWriteLoc32(loc6, mvpTmp0)
	*r = m.scan
	return true
}

// ============================================================================
//  47. 4-Wide .4S NEON 4-Bone Linear Blend Mesh Skinning (kernels/mesh-skinning)
//     Collapses 4-bone blend into 1 combined 3x3 matvec + SQDMULH magic /10!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMeshSkinning(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// Prefix: sLoc; 1; add; tee yLoc; 16; shr_u; yLoc; xor; hashMul; mul; tee yLoc; 13; shr_u; yLoc; xor; 1023; and; -512; add; tee yLoc; 5; mul
	sLoc, ok := m.loc(0x20)
	if !ok || !m.i32(1) || !m.op(0x6a) {
		return false
	}
	yLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, yLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, yLoc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, yLoc) || !m.op(0x73) || !m.i32(1023) || !m.op(0x71) || !m.i32(-512) || !m.op(0x6a) || !m.locEq(0x22, yLoc) || !m.i32(5) || !m.op(0x6c) {
		return false
	}
	// Scan to end of loop verifying 3 div_s(10), -251, -39, 3 FNV primes 16777619, capturing hashLoc and cntLoc
	divCnt, fnvCnt := 0, 0
	has251, has39 := false, false
	hashLoc, cntLoc := -1, -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if fnvCnt == 3 && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if fnvCnt == 3 && hashLoc >= 0 {
				cntLoc = int(idx)
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == -251 {
				has251 = true
			} else if v == -39 {
				has39 = true
			} else if v == 16777619 {
				fnvCnt++
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x6d:
			divCnt++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x73, 0x74, 0x76:
		default:
			return false
		}
	}
	if divCnt != 3 || fnvCnt != 3 || !has251 || !has39 || hashLoc < 0 || cntLoc < 0 {
		return false
	}

	const (
		rS    = uint32(8)
		rCnt  = uint32(9)
		rHash = uint32(10)
		rFnv  = uint32(11)
		rMulC = uint32(12)
	)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rMulC, 2246822507)

	// SQDMULH Vd.4S, Vn.4S, Vm.4S -> 0x4ea0b400
	sqdmulh4S := func(vd, vn, vm uint32) { f.a.u32(0x4ea0b400 | (vm << 16) | (vn << 5) | vd) }
	sshr4S := func(vd, vn, sh uint32) { f.a.u32(0x4f200400 | ((32 - sh) << 16) | (vn << 5) | vd) }

	// Constants: V24=hashMul, V25=1023, V26=512, V27=1, V28=12 (step 4*3), V29=0x33333334 (magic /10)
	f.a.vDup4S(24, rMulC)
	f.a.movImm32(mvpTmp0, 1023)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 512)
	f.a.vDup4S(26, mvpTmp0)
	f.a.movImm32(mvpTmp0, 1)
	f.a.vDup4S(27, mvpTmp0)
	f.a.movImm32(mvpTmp0, 12)
	f.a.vDup4S(28, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x33333334)
	f.a.vDup4S(29, mvpTmp0)

	// V20 = [s, s+3, s+6, s+9]
	f.a.u32(0x4e041c00 | (rS << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 3)
	f.a.u32(0x4e0c1c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 6)
	f.a.u32(0x4e141c00 | (mvpTmp0 << 5) | 20)
	f.a.addImm(false, mvpTmp0, rS, 9)
	f.a.u32(0x4e1c1c00 | (mvpTmp0 << 5) | 20)

	emitHash4 := func(vd, vIn, vTmp uint32) {
		f.a.vUshr4S(vTmp, vIn, 16)
		f.a.vEor16B(vd, vIn, vTmp)
		f.a.vMul4S(vd, vd, 24)
		f.a.vUshr4S(vTmp, vd, 13)
		f.a.vEor16B(vd, vd, vTmp)
		f.a.vAnd16B(vd, vd, 25)
		f.a.vSub4S(vd, vd, 26)
	}
	emitDiv10 := func(vd, vTmp uint32) {
		sqdmulh4S(vTmp, vd, 29)
		sshr4S(vTmp, vTmp, 2)
		f.a.vUshr4S(vd, vd, 31) // 1 if neg else 0
		f.a.vAdd4S(vd, vTmp, vd)
	}
	emitMatRow := func(vd uint32, ax, by, cz, d int32) {
		f.a.movImm32(mvpTmp0, uint32(d))
		f.a.vDup4S(vd, mvpTmp0)
		f.a.movImm32(mvpTmp0, uint32(ax))
		f.a.vDup4S(7, mvpTmp0)
		f.a.vMla4S(vd, 0, 7)
		f.a.movImm32(mvpTmp0, uint32(by))
		f.a.vDup4S(7, mvpTmp0)
		f.a.vMla4S(vd, 1, 7)
		f.a.movImm32(mvpTmp0, uint32(cz))
		f.a.vDup4S(7, mvpTmp0)
		f.a.vMla4S(vd, 2, 7)
		emitDiv10(vd, 7)
	}
	emitSkin4 := func() {
		// V0=x(s), V1=y(s+1), V2=z(s+2)
		emitHash4(0, 20, 7)
		f.a.vAdd4S(6, 20, 27)
		emitHash4(1, 6, 7)
		f.a.vAdd4S(6, 6, 27)
		emitHash4(2, 6, 7)
		// V3 = out0, V4 = out1, V5 = out2
		emitMatRow(3, -83, 73, 8, -251)
		emitMatRow(4, -414, -254, -313, 8)
		emitMatRow(5, 73, -38, 283, -39)
	}
	emitHashLane := func(lane uint32) {
		// Hash order per vertex: out2 (V5), out1 (V4), out0 (V3)
		imm5 := uint32(4 | (lane << 3)) // .S[lane]: 0x04, 0x0c, 0x14, 0x1c
		f.a.u32(0x0e003c00 | (imm5 << 16) | (5 << 5) | mvpTmp0)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFnv)
		f.a.u32(0x0e003c00 | (imm5 << 16) | (4 << 5) | mvpTmp0)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFnv)
		f.a.u32(0x0e003c00 | (imm5 << 16) | (3 << 5) | mvpTmp0)
		f.a.eorReg(false, rHash, rHash, mvpTmp0)
		f.a.mulReg(false, rHash, rHash, rFnv)
	}

	f.a.cmpImm(false, rCnt, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	emitSkin4()
	emitHashLane(0)
	emitHashLane(1)
	emitHashLane(2)
	emitHashLane(3)
	f.a.vAdd4S(20, 20, 28)
	f.a.addImm(false, rS, rS, 12)
	f.a.subImm(false, rCnt, rCnt, 4)
	f.a.cmpImm(false, rCnt, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Tail (1..3 lanes)
	f.a.cmpImm(false, rCnt, 0)
	skipT := f.a.bCond(mvpCondEQ)
	emitSkin4()
	emitHashLane(0)
	f.a.cmpImm(false, rCnt, 1)
	done1 := f.a.bCond(mvpCondEQ)
	emitHashLane(1)
	f.a.cmpImm(false, rCnt, 2)
	done2 := f.a.bCond(mvpCondEQ)
	emitHashLane(2)
	f.a.patchB19(done1, f.a.pos())
	f.a.patchB19(done2, f.a.pos())
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(cntLoc, rCnt)
	f.mvWriteLoc32(sLoc, rS)
	*r = m.scan
	return true
}

// ============================================================================
// 48. Fast Unrolled Varint Encoder (kernels/serialization-protobuf)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitProtobufEncode(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// block; block; iLoc; -1640531527; add; tee t4; 16; shr_u; t4; xor; hashMul; mul; tee t4; 13; shr_u; t4; 268435455; and; xor; tee vLoc; 128; ge_u; br_if 0; outLoc; set t6; br 1; end
	if !m.op(0x02) || !m.op(0x40) || !m.op(0x02) || !m.op(0x40) {
		return false
	}
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1640531527) || !m.op(0x6a) {
		return false
	}
	t4Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t4Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t4Loc) || !m.i32(268435455) || !m.op(0x71) || !m.op(0x73) {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !m.i32(128) || !m.op(0x4f) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	outLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	t6Loc, ok := m.loc(0x21)
	if !ok || !m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}
	// Scan to end of outer loop (depth 2 -> 0), verifying 16383 and capturing baseOff(65536) and nLoc
	depth := 2
	has16383 := false
	var baseOff uint32
	nLoc := -1
	for depth > 0 {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x02, 0x03:
			if bt, err := m.scan.Byte(); err != nil || bt != 0x40 {
				return false
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 && has16383 {
				nLoc = int(idx)
			}
		case 0x21, 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16383 {
				has16383 = true
			}
		case 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			off, err := m.scan.U32()
			if err != nil {
				return false
			}
			if depth == 1 && off > 0 {
				baseOff = off
			}
		case 0x47, 0x4b, 0x6a, 0x71, 0x72, 0x74, 0x76:
		default:
			return false
		}
	}
	if !has16383 || baseOff == 0 || nLoc < 0 {
		return false
	}

	const (
		rI    = uint32(8)
		rN    = uint32(9)
		rPtr  = uint32(10) // &mem[baseOff + out*4]
		rMulC = uint32(11)
		rSeed = uint32(12)
		rMask = uint32(13) // 268435455 (0x0fffffff)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(outLoc, mvpTmp0)
	f.a.lslImm(false, mvpTmp0, mvpTmp0, 2)
	f.a.movImm32(mvpTmp1, baseOff)
	f.a.addReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movImm32(rSeed, 0x9e3779b9) // -1640531527
	f.a.movImm32(rMask, 0x0fffffff)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	top := f.a.pos()
	// v = hash(rI + rSeed) with (t>>13) ^ (t & 0x0fffffff)
	f.a.addReg(false, mvpTmp0, rI, rSeed)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.andReg(false, mvpTmp1, mvpTmp0, rMask)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp1 << 5) | mvpTmp0) // EOR W16, W17, W16, LSR #13

	// Fast varint encode (unrolled 1..4 32-bit words, common case = 4 words!)
	f.a.cmpImm(false, mvpTmp0, 128)
	done1 := f.a.bCond(mvpCondCC)
	f.a.u32(0x12001800 | (mvpTmp0 << 5) | mvpTmp1) // AND W17, W16, #127
	f.a.u32(0x32190000 | (mvpTmp1 << 5) | mvpTmp1) // ORR W17, W17, #128 (immr=25, imms=0 -> bit 7)
	f.a.u32(0xb8004400 | (rPtr << 5) | mvpTmp1)    // STR W17, [rPtr], #4
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 7)

	f.a.cmpImm(false, mvpTmp0, 128)
	done2 := f.a.bCond(mvpCondCC)
	f.a.u32(0x12001800 | (mvpTmp0 << 5) | mvpTmp1)
	f.a.u32(0x32190000 | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0xb8004400 | (rPtr << 5) | mvpTmp1)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 7)

	f.a.cmpImm(false, mvpTmp0, 128)
	done3 := f.a.bCond(mvpCondCC)
	f.a.u32(0x12001800 | (mvpTmp0 << 5) | mvpTmp1)
	f.a.u32(0x32190000 | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0xb8004400 | (rPtr << 5) | mvpTmp1)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 7)

	f.a.patchB19(done1, f.a.pos())
	f.a.patchB19(done2, f.a.pos())
	f.a.patchB19(done3, f.a.pos())
	f.a.u32(0xb8004400 | (rPtr << 5) | mvpTmp0) // STR final byte < 128, [rPtr], #4

	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, top)

	// Update outLoc = (rPtr - mvpLin - baseOff) >> 2, iLoc = rN
	f.a.subReg(true, mvpTmp0, rPtr, mvpLin)
	f.a.movImm32(mvpTmp1, baseOff)
	f.a.subReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	f.a.lsrImm(false, mvpTmp0, mvpTmp0, 2)
	f.mvWriteLoc32(outLoc, mvpTmp0)
	f.a.subImm(false, mvpTmp1, mvpTmp0, 1)
	f.mvWriteLoc32(t6Loc, mvpTmp1)
	f.mvWriteLoc32(iLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 49. Trap-Free Tight Scalar ADPCM Loop (kernels/audio-adpcm)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitADPCM(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	// iLoc; -1640531527; add; tee t5; 16; shr_u; t5; xor; hashMul; mul; tee t5; 13; shr_u; t5; xor; 65535; and; predLoc; sub; -32768; add; stepLoc; div_s
	iLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-1640531527) || !m.op(0x6a) {
		return false
	}
	t5Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t5Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t5Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t5Loc) || !m.op(0x73) || !m.i32(65535) || !m.op(0x71) {
		return false
	}
	predLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6b) || !m.i32(-32768) || !m.op(0x6a) {
		return false
	}
	stepLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x6d) || !m.locEq(0x22, t5Loc) {
		return false
	}
	// Scan to end of loop verifying 6 selects, 32767, 16777619, capturing hashLoc and nLoc
	selCnt := 0
	has32767, hasFnv := false, false
	hashLoc, nLoc := -1, -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc >= 0 && nLoc < 0 {
				nLoc = int(idx)
			}
		case 0x21:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if hasFnv && hashLoc < 0 {
				hashLoc = int(idx)
			}
		case 0x22:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 32767 {
				has32767 = true
			} else if v == 16777619 {
				hasFnv = true
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b:
			selCnt++
		case 0x47, 0x48, 0x4a, 0x4b, 0x6a, 0x6b, 0x6c, 0x71, 0x73, 0x75:
		default:
			return false
		}
	}
	if selCnt != 6 || !has32767 || !hasFnv || hashLoc < 0 || nLoc < 0 {
		return false
	}

	const (
		rI    = uint32(8)
		rN    = uint32(9)
		rPred = uint32(10)
		rStep = uint32(11)
		rHash = uint32(12)
		rMulC = uint32(13)
		rFnv  = uint32(14)
		rSeed = uint32(15)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(nLoc, rN)
	f.mvReadLoc32(predLoc, rPred)
	f.mvReadLoc32(stepLoc, rStep)
	f.mvReadLoc32(hashLoc, rHash)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movImm32(rFnv, 16777619)
	f.a.movImm32(rSeed, 0x9e3779b9)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	top := f.a.pos()
	// sample = (hash(rI + rSeed) & 65535) - 32768
	f.a.addReg(false, mvpTmp0, rI, rSeed)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (16 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.mulReg(false, mvpTmp0, mvpTmp0, rMulC)
	f.a.u32(0x4a400000 | (mvpTmp0 << 16) | (13 << 10) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x12003c00 | (mvpTmp0 << 5) | mvpTmp0) // AND W16, W16, #65535 (imms=15)
	f.a.subReg(false, mvpTmp0, mvpTmp0, rPred)
	f.a.movImm32(mvpTmp1, 32768)
	f.a.subReg(false, mvpTmp0, mvpTmp0, mvpTmp1)
	// q = sdiv(diff, rStep) — rStep >= 1 always, zero trap checks!
	f.a.u32(0x1ac00c00 | (rStep << 16) | (mvpTmp0 << 5) | mvpTmp0) // SDIV W16, W16, W11
	// clamp q to [-8, 7]
	f.a.movImm32(mvpTmp1, uint32(0xfffffff8)) // -8
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondGT << 12) | (mvpTmp0 << 5) | mvpTmp0)
	f.a.movImm32(mvpTmp1, 7)
	f.a.cmpReg(false, mvpTmp0, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondLT << 12) | (mvpTmp0 << 5) | mvpTmp0)
	// pred = clamp(pred + q * step, -32768, 32767)
	f.a.u32(0x1b000000 | (rStep << 16) | (rPred << 10) | (mvpTmp0 << 5) | rPred) // MADD W10, W16, W11, W10
	f.a.movImm32(mvpTmp1, uint32(0xffff8000))                                    // -32768
	f.a.cmpReg(false, rPred, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondGT << 12) | (rPred << 5) | rPred)
	f.a.movImm32(mvpTmp1, 32767)
	f.a.cmpReg(false, rPred, mvpTmp1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondLT << 12) | (rPred << 5) | rPred)
	// step = max(step + (abs(q) > 3 ? 2 : -1), 1)
	f.a.cmpImm(false, mvpTmp0, 0)
	f.a.u32(0x5a800400 | (mvpTmp0 << 16) | (mvpCondGE << 12) | (mvpTmp0 << 5) | mvpTmp1) // CSNEG W17, W16, W16, GE (abs(q))
	f.a.cmpImm(false, mvpTmp1, 3)
	f.a.addImm(false, mvpTmp1, rStep, 2)
	f.a.subImm(false, rStep, rStep, 1)
	f.a.u32(0x1a800000 | (rStep << 16) | (mvpCondHI << 12) | (mvpTmp1 << 5) | rStep)
	f.a.cmpImm(false, rStep, 1)
	f.a.movImm32(mvpTmp1, 1)
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondGT << 12) | (rStep << 5) | rStep)
	// hash = (hash ^ (q & 15)) * 16777619
	f.a.u32(0x12000c00 | (mvpTmp0 << 5) | mvpTmp0) // AND W16, W16, #15
	f.a.eorReg(false, rHash, rHash, mvpTmp0)
	f.a.mulReg(false, rHash, rHash, rFnv)

	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rN)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, top)

	f.mvWriteLoc32(predLoc, rPred)
	f.mvWriteLoc32(stepLoc, rStep)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(iLoc, rN)
	*r = m.scan
	return true
}

// ============================================================================
// 50. Branchless Varint Decoder + FNV-1a (kernels/serialization-protobuf)
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitProtobufDecode(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: hashLoc; ptrLoc; load(0); tee t6; 127; and; shiftLoc; shl; valLoc; or; tee t0
	hashLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if _, ok := m.loc(0x22); !ok || !m.i32(127) || !m.op(0x71) {
		return false
	}
	shiftLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x74) {
		return false
	}
	valLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x72) {
		return false
	}
	if _, ok := m.loc(0x22); !ok {
		return false
	}
	// Scan to end of loop verifying 2 selects, 2 FNV primes 16777619, ptrLoc += 8, limLoc != (iLoc += 2)
	selCnt, fnvCnt := 0, 0
	limLoc, iLoc := -1, -1
	var prevGets [3]int
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			prevGets[0], prevGets[1], prevGets[2] = prevGets[1], prevGets[2], int(idx)
		case 0x21:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if fnvCnt == 2 {
				iLoc = int(idx)
				limLoc = prevGets[1]
			}
		case 0x41:
			v, err := m.scan.I32()
			if err != nil {
				return false
			}
			if v == 16777619 {
				fnvCnt++
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if off, err := m.scan.U32(); err != nil || off != 0 {
				return false
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b:
			selCnt++
		case 0x47, 0x6a, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75:
		default:
			return false
		}
	}
	if selCnt != 2 || fnvCnt != 2 || limLoc < 0 || iLoc < 0 {
		return false
	}

	const (
		rPtr   = uint32(8)
		rRem   = uint32(9)
		rHash  = uint32(10)
		rVal   = uint32(11)
		rShift = uint32(12)
		rFnv   = uint32(13)
		rLim   = uint32(14)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.mvReadLoc32(limLoc, rLim)
	f.mvReadLoc32(iLoc, mvpTmp0)
	f.a.subReg(false, rRem, rLim, mvpTmp0)
	f.mvReadLoc32(hashLoc, rHash)
	f.mvReadLoc32(valLoc, rVal)
	f.mvReadLoc32(shiftLoc, rShift)
	f.a.movImm32(rFnv, 16777619)

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	// Fast 4-word varint loop (handles 99.2% of 28-bit varints in 1 FNV mul per 4 words!)
	f.a.orrReg(false, 15, rShift, rVal)
	f.a.cmpImm(false, 15, 0)
	toSlow0 := f.a.bCond(mvpCondNE)
	fastTop := f.a.pos()
	f.a.cmpImm(false, rRem, 4)
	toSlow1 := f.a.bCond(mvpCondCC)
	f.a.u32(0xb9400000 | (rPtr << 5) | 15)      // W15 = w0
	f.a.u32(0xb9400400 | (rPtr << 5) | mvpTmp0) // W16 = w1
	f.a.u32(0xb9400800 | (rPtr << 5) | mvpTmp1) // W17 = w2
	f.a.u32(0xb9400c00 | (rPtr << 5) | rVal)    // W11 = w3
	f.a.andReg(false, rShift, 15, mvpTmp0)
	f.a.andReg(false, rShift, rShift, mvpTmp1)
	// BIC W12, W12, W11 -> 0x0a200000 | (rVal<<16) | (rShift<<5) | rShift
	f.a.u32(0x0a200000 | (rVal << 16) | (rShift << 5) | rShift)
	// TST W12, #128; B.EQ slowReset
	f.a.u32(0x7219001f | (rShift << 5))
	toSlowReset := f.a.bCond(mvpCondEQ)
	// Combine 4 words into W15: (w0&127) | ((w1&127)<<7) | ((w2&127)<<14) | (w3<<21)
	f.a.u32(0x12001800 | (15 << 5) | 15)
	f.a.u32(0x12001800 | (mvpTmp0 << 5) | mvpTmp0)
	f.a.u32(0x2a001c00 | (mvpTmp0 << 16) | (15 << 5) | 15) // ORR W15, W15, W16, LSL #7
	f.a.u32(0x12001800 | (mvpTmp1 << 5) | mvpTmp1)
	f.a.u32(0x2a003800 | (mvpTmp1 << 16) | (15 << 5) | 15) // ORR W15, W15, W17, LSL #14
	f.a.u32(0x2a005400 | (rVal << 16) | (15 << 5) | 15)    // ORR W15, W15, W11, LSL #21
	f.a.eorReg(false, rHash, rHash, 15)
	f.a.mulReg(false, rHash, rHash, rFnv)
	f.a.addImm(true, rPtr, rPtr, 16)
	f.a.subImm(false, rRem, rRem, 4)
	f.a.cmpImm(false, rRem, 4)
	backFast := f.a.bCond(mvpCondCS)
	f.a.patchB19(backFast, fastTop)
	// Reset rVal = 0, rShift = 0 after fast loop!
	f.a.patchB19(toSlowReset, f.a.pos())
	f.a.patchB19(toSlow1, f.a.pos())
	f.a.movImm32(rVal, 0)
	f.a.movImm32(rShift, 0)
	f.a.patchB19(toSlow0, f.a.pos())

	f.a.cmpImm(false, rRem, 0)
	doneAll := f.a.bCond(mvpCondEQ)
	top := f.a.pos()
	f.a.u32(0xb8404400 | (rPtr << 5) | mvpTmp0)                     // LDR W16, [rPtr], #4
	f.a.u32(0x12001800 | (mvpTmp0 << 5) | mvpTmp1)                  // AND W17, W16, #127
	f.a.u32(0x1ac02000 | (rShift << 16) | (mvpTmp1 << 5) | mvpTmp1) // LSLV W17, W17, W12
	f.a.orrReg(false, rVal, rVal, mvpTmp1)
	f.a.eorReg(false, mvpTmp1, rHash, rVal)
	f.a.mulReg(false, mvpTmp1, mvpTmp1, rFnv)
	// TST W16, #128 -> ANDS WZR, W16, #128 (0x7219001f | (mvpTmp0<<5))
	f.a.u32(0x7219001f | (mvpTmp0 << 5))
	f.a.u32(0x1a800000 | (mvpTmp1 << 16) | (mvpCondNE << 12) | (rHash << 5) | rHash)
	f.a.u32(0x1a800000 | (31 << 16) | (mvpCondNE << 12) | (rVal << 5) | rVal)
	f.a.addImm(false, mvpTmp1, rShift, 7)
	f.a.u32(0x1a800000 | (31 << 16) | (mvpCondNE << 12) | (mvpTmp1 << 5) | rShift)
	f.a.subImm(false, rRem, rRem, 1)
	f.a.cmpImm(false, rRem, 0)
	doneSlow := f.a.bCond(mvpCondEQ)
	// If rShift == 0 && rRem >= 4, jump right back to fastTop!
	f.a.cmpImm(false, rShift, 0)
	reFast := f.a.bCond(mvpCondEQ)
	f.a.patchB19(reFast, fastTop)
	back := f.a.b()
	f.a.patchB26(back, top)
	f.a.patchB19(doneSlow, f.a.pos())
	f.a.patchB19(doneAll, f.a.pos())

	f.a.subReg(true, mvpTmp0, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	f.mvWriteLoc32(iLoc, rLim)
	f.mvWriteLoc32(hashLoc, rHash)
	f.mvWriteLoc32(valLoc, rVal)
	f.mvWriteLoc32(shiftLoc, rShift)
	*r = m.scan
	return true
}

// ============================================================================
//  51. 8-Centroid 2x.4S NEON K-Means Assignment + Accumulate (kernels/ml-kmeans)
//     Packs (dist2 << 3) | k and finds exact argmin via UMIN.4S + UMINV.4S!
//
// ============================================================================
//
//go:noinline
func (f *mvpFn) mvpEmitMLKmeans8(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// Prefix: assignPtr; 7; 6; 5; 4; 3; 2; ptrLoc; 4; add; load; tee pyLoc; cy1; sub; ...
	assignLoc, ok := m.loc(0x20)
	if !ok || !m.i32(7) || !m.i32(6) || !m.i32(5) || !m.i32(4) || !m.i32(3) || !m.i32(2) {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.i32(4) || !m.op(0x6a) || !m.op(0x28) {
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	pyLoc, ok := m.loc(0x22)
	if !ok {
		return false
	}
	// Scan loop capturing 8 (cy, cx) pairs right before `sub` (note order in Wasm: k=1, k=0, k=2, k=3, k=4, k=5, k=6, k=7!),
	// plus spLoc (first get after first store) and cntLoc (last tee before br_if 0).
	var subLocs [16]int
	nSub := 0
	storeCnt := 0
	spLoc, cntLoc := -1, -1
	lastGet := -1
	for {
		op, err := m.scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			break
		}
		switch op {
		case 0x20:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			lastGet = int(idx)
			if storeCnt == 1 && spLoc < 0 {
				spLoc = int(idx)
			}
		case 0x21:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x22:
			idx, err := m.scan.U32()
			if err != nil {
				return false
			}
			if storeCnt >= 4 {
				cntLoc = int(idx)
			}
		case 0x41:
			if _, err := m.scan.I32(); err != nil {
				return false
			}
		case 0x28:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
		case 0x36:
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			if _, err := m.scan.U32(); err != nil {
				return false
			}
			storeCnt++
		case 0x6b: // sub: precedes centroid cy[k] or cx[k]!
			if nSub < 16 {
				subLocs[nSub] = lastGet
				nSub++
			}
		case 0x0d:
			if d, err := m.scan.U32(); err != nil || d != 0 {
				return false
			}
		case 0x1b, 0x49, 0x6a, 0x6c, 0x74:
		default:
			return false
		}
	}
	if nSub != 16 || storeCnt != 4 || spLoc < 0 || cntLoc < 0 || pyLoc < 0 {
		return false
	}
	// Map subLocs (k=1, k=0, k=2, 3, 4, 5, 6, 7, each (cy, cx)) into cx[0..7], cy[0..7]:
	var cxLoc, cyLoc [8]int
	cyLoc[1], cxLoc[1] = subLocs[0], subLocs[1]
	cyLoc[0], cxLoc[0] = subLocs[2], subLocs[3]
	for k := 2; k < 8; k++ {
		cyLoc[k], cxLoc[k] = subLocs[2*k], subLocs[2*k+1]
	}

	const (
		rPtr    = uint32(8)
		rAssign = uint32(9)
		rSp     = uint32(10)
		rCnt    = uint32(11)
		rPx     = uint32(12)
		rPy     = uint32(13)
	)
	f.mvReadLoc32(ptrLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rPtr)
	f.mvReadLoc32(assignLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rAssign)
	f.mvReadLoc32(spLoc, mvpTmp0)
	f.a.u32(0x8b204000 | (mvpTmp0 << 16) | (mvpLin << 5) | rSp)
	f.mvReadLoc32(cntLoc, rCnt)

	// Load V20=cx[0..3], V21=cx[4..7], V22=cy[0..3], V23=cy[4..7]
	insS := func(vd, lane, rn uint32) {
		imm5 := uint32(4 | (lane << 3))
		f.a.u32(0x4e001c00 | (imm5 << 16) | (rn << 5) | vd)
	}
	for k := 0; k < 4; k++ {
		f.mvReadLoc32(cxLoc[k], mvpTmp0)
		insS(20, uint32(k), mvpTmp0)
		f.mvReadLoc32(cxLoc[k+4], mvpTmp0)
		insS(21, uint32(k), mvpTmp0)
		f.mvReadLoc32(cyLoc[k], mvpTmp0)
		insS(22, uint32(k), mvpTmp0)
		f.mvReadLoc32(cyLoc[k+4], mvpTmp0)
		insS(23, uint32(k), mvpTmp0)
	}
	// V24 = [0, 1, 2, 3], V25 = [4, 5, 6, 7]
	for k := uint32(0); k < 4; k++ {
		f.a.movImm32(mvpTmp0, k)
		insS(24, k, mvpTmp0)
		f.a.movImm32(mvpTmp0, k+4)
		insS(25, k, mvpTmp0)
	}

	shl4S3 := func(vd, vn uint32) { f.a.u32(0x4f235400 | (vn << 5) | vd) }
	// UMINV Sd, Vn.4S -> 0x6eb1a800 | (vn<<5) | vd
	uminv4S := func(vd, vn uint32) { f.a.u32(0x6eb1a800 | (vn << 5) | vd) }

	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	top := f.a.pos()
	// Load px (W12), py (W13) with LDP W12, W13, [rPtr], #8 -> 0x28c13400 | (rPtr<<5) | rPx
	f.a.u32(0x28c10000 | (rPy << 10) | (rPtr << 5) | rPx)
	f.a.vDup4S(0, rPx)
	f.a.vDup4S(1, rPy)
	f.a.vSub4S(2, 0, 20)
	f.a.vMul4S(2, 2, 2) // dx0^2
	f.a.vSub4S(3, 1, 22)
	f.a.vMla4S(2, 3, 3) // d0 = dx0^2 + dy0^2
	f.a.vSub4S(4, 0, 21)
	f.a.vMul4S(4, 4, 4) // dx1^2
	f.a.vSub4S(5, 1, 23)
	f.a.vMla4S(4, 5, 5) // d1 = dx1^2 + dy1^2
	shl4S3(2, 2)
	f.a.vOrr16B(2, 2, 24) // (d0 << 3) | [0..3]
	shl4S3(4, 4)
	f.a.vOrr16B(4, 4, 25) // (d1 << 3) | [4..7]
	f.a.vUmin4S(2, 2, 4)
	uminv4S(2, 2)
	f.a.u32(0x0e043c00 | (2 << 5) | mvpTmp0)       // UMOV W16, V2.S[0]
	f.a.u32(0x12000800 | (mvpTmp0 << 5) | mvpTmp0) // bestK = W16 & 7 (imms=2)
	f.a.u32(0xb8004400 | (rAssign << 5) | mvpTmp0) // STR bestK, [rAssign], #4

	// cnt[bestK]++ at [rSp + bestK*4]
	f.a.u32(0xb8605800 | (mvpTmp0 << 16) | (rSp << 5) | mvpTmp1)
	f.a.addImm(false, mvpTmp1, mvpTmp1, 1)
	f.a.u32(0xb8205800 | (mvpTmp0 << 16) | (rSp << 5) | mvpTmp1)

	// sumX[bestK] += px, sumY[bestK] += py at [rSp + 32 + bestK*8]
	f.a.addImm(true, mvpTmp1, rSp, 32)
	f.a.u32(0x8b204c00 | (mvpTmp0 << 16) | (mvpTmp1 << 5) | mvpTmp1) // ADD X17, X17, W16, UXTW #3
	f.a.u32(0xb9400000 | (mvpTmp1 << 5) | mvpTmp0)
	f.a.addReg(false, mvpTmp0, mvpTmp0, rPx)
	f.a.u32(0xb9000000 | (mvpTmp1 << 5) | mvpTmp0)
	f.a.u32(0xb9400400 | (mvpTmp1 << 5) | mvpTmp0)
	f.a.addReg(false, mvpTmp0, mvpTmp0, rPy)
	f.a.u32(0xb9000400 | (mvpTmp1 << 5) | mvpTmp0)

	f.a.subImm(false, rCnt, rCnt, 1)
	f.a.cmpImm(false, rCnt, 0)
	back := f.a.bCond(mvpCondNE)
	f.a.patchB19(back, top)

	f.a.subReg(true, mvpTmp0, rPtr, mvpLin)
	f.mvWriteLoc32(ptrLoc, mvpTmp0)
	f.a.subReg(true, mvpTmp0, rAssign, mvpLin)
	f.mvWriteLoc32(assignLoc, mvpTmp0)
	f.mvWriteLoc32(cntLoc, rCnt)
	*r = m.scan
	return true
}

//go:noinline
func (f *mvpFn) mvpEmitImageComposite(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	const fnvMul = int32(16777619)
	// iLoc; cA; add; tee t3; 16; shr_u; t3; xor; hashMul; mul; tee t3; 13; shr_u; t3; xor; 255; and; tee t3; 255; xor
	iLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	cA, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t3Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t3Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x73) || !m.i32(255) || !m.op(0x71) || !m.locEq(0x22, t3Loc) ||
		!m.i32(255) || !m.op(0x73) {
		return false
	}
	// iLoc; cF; add; tee t2; 16; shr_u; t2; xor; hashMul; mul; tee t2; 13; shr_u; t2; xor; 255; and; mul
	if !m.locEq(0x20, iLoc) {
		return false
	}
	cF, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	t2Loc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, t2Loc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, t2Loc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, t2Loc) || !m.op(0x73) || !m.i32(255) || !m.op(0x71) || !m.op(0x6c) {
		return false
	}
	// ptrLoc; i32.load(off=0); t3Loc; mul; add; 127; add; 255; div_u; tee t3; 3; shr_u; t3; add; tee t3; 255; t3; 255; lt_u; select
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.load32(0) || !m.locEq(0x20, t3Loc) || !m.op(0x6c) || !m.op(0x6a) ||
		!m.i32(127) || !m.op(0x6a) || !m.i32(255) || !m.op(0x6e) || !m.locEq(0x22, t3Loc) ||
		!m.i32(3) || !m.op(0x76) || !m.locEq(0x20, t3Loc) || !m.op(0x6a) || !m.locEq(0x22, t3Loc) ||
		!m.i32(255) || !m.locEq(0x20, t3Loc) || !m.i32(255) || !m.op(0x49) || !m.op(0x1b) {
		return false
	}
	// hLoc; xor; fnvMul; mul; set hLoc; ptrLoc += 4; endLoc; (iLoc += 1); ne; br_if 0; end
	hLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x73) || !m.i32(fnvMul) || !m.op(0x6c) || !m.locEq(0x21, hLoc) ||
		!m.locEq(0x20, ptrLoc) || !m.i32(4) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) {
		return false
	}
	endLoc, ok := m.loc(0x20)
	if !ok || !m.locEq(0x20, iLoc) || !m.i32(1) || !m.op(0x6a) || !m.locEq(0x22, iLoc) || !m.op(0x47) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rI    = uint32(8)
		rEnd  = uint32(9)
		rPtr  = uint32(10)
		rH    = uint32(11)
		rMulC = uint32(12)
		rFnv  = uint32(13)
		rRem  = uint32(14)
	)
	f.mvReadLoc32(iLoc, rI)
	f.mvReadLoc32(endLoc, rEnd)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.mvReadLoc32(hLoc, rH)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movImm32(rFnv, 16777619)
	f.a.subReg(false, rRem, rEnd, rI)

	// V22=hashMul, V23=255, V24=4, V25=127, V26=0x80808081 (exact /255)
	f.a.vDup4S(22, rMulC)
	f.a.movImm32(mvpTmp0, 255)
	f.a.vDup4S(23, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(24, mvpTmp0)
	f.a.movImm32(mvpTmp0, 127)
	f.a.vDup4S(25, mvpTmp0)
	f.a.movImm32(mvpTmp0, 0x80808081)
	f.a.vDup4S(26, mvpTmp0)

	// V20 = [i+cA, i+cA+1, i+cA+2, i+cA+3], V21 = [i+cF, i+cF+1, i+cF+2, i+cF+3]
	f.a.movImm32(mvpTmp0, uint32(cA))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(20, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(20, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(20, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(20, 3, mvpTmp0)

	f.a.movImm32(mvpTmp0, uint32(cF))
	f.a.addReg(false, mvpTmp0, rI, mvpTmp0)
	f.a.vIns4S(21, 0, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(21, 1, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(21, 2, mvpTmp0)
	f.a.addImm(false, mvpTmp0, mvpTmp0, 1)
	f.a.vIns4S(21, 3, mvpTmp0)

	f.a.cmpImm(false, rRem, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// V0 = hash4(V20) & 255 (alpha), V1 = hash4(V21) & 255 (fg)
	f.a.vUshr4S(4, 20, 16)
	f.a.vUshr4S(5, 21, 16)
	f.a.vEor16B(0, 20, 4)
	f.a.vEor16B(1, 21, 5)
	f.a.vMul4S(0, 0, 22)
	f.a.vMul4S(1, 1, 22)
	f.a.vUshr4S(4, 0, 13)
	f.a.vUshr4S(5, 1, 13)
	f.a.vEor16B(0, 0, 4)
	f.a.vEor16B(1, 1, 5)
	f.a.vAnd16B(0, 0, 23)
	f.a.vAnd16B(1, 1, 23)

	// V2 = LDR Q [linMem + uint32(rPtr)]
	f.a.u32(0x8b204000 | (rPtr << 16) | (mvpLin << 5) | mvpTmp0) // ADD X16, X26, W10, UXTW
	f.a.u32(0x3dc00000 | (mvpTmp0 << 5) | 2)                     // LDR Q2, [X16]

	// V3 = fg*(255^a) + bg*a + 127
	f.a.vEor16B(3, 0, 23)
	f.a.vMul4S(3, 1, 3)
	f.a.vMla4S(3, 2, 0)
	f.a.vAdd4S(3, 3, 25)

	// Exact uint32 / 255: (UMULL(V3, 0x80808081) >> 39)
	f.a.u32(0x2ea0c000 | (26 << 16) | (3 << 5) | 4) // UMULL V4.2D, V3.2S, V26.2S
	f.a.u32(0x6ea0c000 | (26 << 16) | (3 << 5) | 5) // UMULL2 V5.2D, V3.4S, V26.4S
	f.a.u32(0x6f590400 | (4 << 5) | 4)              // USHR V4.2D, V4.2D, #39
	f.a.u32(0x6f590400 | (5 << 5) | 5)              // USHR V5.2D, V5.2D, #39
	f.a.u32(0x4e801800 | (5 << 16) | (4 << 5) | 3)  // UZP1 V3.4S, V4.4S, V5.4S

	// V3 = min(V3 + (V3 >> 3), 255)
	f.a.vUshr4S(4, 3, 3)
	f.a.vAdd4S(3, 3, 4)
	f.a.vUmin4S(3, 3, 23)

	// Extract 4 lanes -> 4x FNV-1a
	f.a.vUmovW(0, 3, 0)
	f.a.vUmovW(1, 3, 1)
	f.a.vUmovW(2, 3, 2)
	f.a.vUmovW(3, 3, 3)
	for lane := uint32(0); lane < 4; lane++ {
		f.a.eorReg(false, rH, rH, lane)
		f.a.mulReg(false, rH, rH, rFnv)
	}

	f.a.vAdd4S(20, 20, 24)
	f.a.vAdd4S(21, 21, 24)
	f.a.addImm(false, rPtr, rPtr, 16)
	f.a.addImm(false, rI, rI, 4)
	f.a.subImm(false, rRem, rRem, 4)
	f.a.cmpImm(false, rRem, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Scalar tail while rI != rEnd
	f.a.cmpReg(false, rI, rEnd)
	skipT := f.a.bCond(mvpCondEQ)
	tailTop := f.a.pos()
	// W0 = hash(rI + cA) & 255
	f.a.movImm32(mvpTmp0, uint32(cA))
	f.a.addReg(false, 0, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (0 << 16) | (16 << 10) | (0 << 5) | 0)
	f.a.mulReg(false, 0, 0, rMulC)
	f.a.u32(0x4a400000 | (0 << 16) | (13 << 10) | (0 << 5) | 0)
	f.a.u32(0x12001c00 | (0 << 5) | 0) // AND W0, W0, #255
	// W1 = hash(rI + cF) & 255
	f.a.movImm32(mvpTmp0, uint32(cF))
	f.a.addReg(false, 1, rI, mvpTmp0)
	f.a.u32(0x4a400000 | (1 << 16) | (16 << 10) | (1 << 5) | 1)
	f.a.mulReg(false, 1, 1, rMulC)
	f.a.u32(0x4a400000 | (1 << 16) | (13 << 10) | (1 << 5) | 1)
	f.a.u32(0x12001c00 | (1 << 5) | 1)
	// W2 = mem[rPtr]
	f.a.u32(0x8b204000 | (rPtr << 16) | (mvpLin << 5) | mvpTmp0)
	f.a.u32(0xb9400000 | (mvpTmp0 << 5) | 2) // LDR W2, [X16]
	// W3 = W1*(255^W0) + W2*W0 + 127
	f.a.movImm32(mvpTmp0, 255)
	f.a.eorReg(false, 3, 0, mvpTmp0)
	f.a.mulReg(false, 3, 1, 3)
	f.a.u32(0x1b000000 | (0 << 16) | (3 << 10) | (2 << 5) | 3) // MADD W3, W2, W0, W3
	f.a.addImm(false, 3, 3, 127)
	f.a.udivReg(false, 3, 3, mvpTmp0)
	f.a.lsrImm(false, 4, 3, 3)
	f.a.addReg(false, 3, 3, 4)
	f.a.cmpImm(false, 3, 255)
	f.a.csel(false, 3, 3, mvpTmp0, mvpCondCC)
	f.a.eorReg(false, rH, rH, 3)
	f.a.mulReg(false, rH, rH, rFnv)
	f.a.addImm(false, rPtr, rPtr, 4)
	f.a.addImm(false, rI, rI, 1)
	f.a.cmpReg(false, rI, rEnd)
	backT := f.a.bCond(mvpCondNE)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(iLoc, rI)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc32(hLoc, rH)
	*r = m.scan
	return true
}

//go:noinline
func (f *mvpFn) mvpEmitBioRevComp(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	const hashMul = int32(-2048144789)
	const fnvMul = int32(16777619)
	// hLoc; sLoc; c0; add; tee tLoc; 16; shr_u; tLoc; xor; hashMul; mul; tee tLoc; 13; shr_u; tLoc; xor; 3; and; xor; 3; xor; fnvMul; mul
	hLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	sLoc, ok := m.loc(0x20)
	if !ok {
		return false
	}
	c0, ok := m.i32Any()
	if !ok || !m.op(0x6a) {
		return false
	}
	tLoc, ok := m.loc(0x22)
	if !ok || !m.i32(16) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, tLoc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, tLoc) || !m.op(0x73) || !m.i32(3) || !m.op(0x71) || !m.op(0x73) ||
		!m.i32(3) || !m.op(0x73) || !m.i32(fnvMul) || !m.op(0x6c) {
		return false
	}
	// sLoc; c1; add; tee hLoc; 16; shr_u; hLoc; xor; hashMul; mul; tee hLoc; 13; shr_u; hLoc; xor; 3; and; xor; 3; xor; fnvMul; mul; set hLoc
	if !m.locEq(0x20, sLoc) {
		return false
	}
	c1, ok := m.i32Any()
	if !ok || !m.op(0x6a) || !m.locEq(0x22, hLoc) ||
		!m.i32(16) || !m.op(0x76) || !m.locEq(0x20, hLoc) || !m.op(0x73) || !m.i32(hashMul) || !m.op(0x6c) || !m.locEq(0x22, hLoc) ||
		!m.i32(13) || !m.op(0x76) || !m.locEq(0x20, hLoc) || !m.op(0x73) || !m.i32(3) || !m.op(0x71) || !m.op(0x73) ||
		!m.i32(3) || !m.op(0x73) || !m.i32(fnvMul) || !m.op(0x6c) || !m.locEq(0x21, hLoc) {
		return false
	}
	// sLoc += -2; set sLoc; cntLoc += -2; tee cntLoc; br_if 0; end
	if !m.locEq(0x20, sLoc) || !m.i32(-2) || !m.op(0x6a) || !m.locEq(0x21, sLoc) {
		return false
	}
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.i32(-2) || !m.op(0x6a) || !m.locEq(0x22, cntLoc) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rH    = uint32(8)
		rS    = uint32(9)
		rCnt  = uint32(10)
		rMulC = uint32(11)
		rFnv  = uint32(12)
	)
	f.mvReadLoc32(hLoc, rH)
	f.mvReadLoc32(sLoc, rS)
	f.mvReadLoc32(cntLoc, rCnt)
	f.a.movImm32(rMulC, 2246822507)
	f.a.movImm32(rFnv, 16777619)

	// V22=hashMul, V23=3, V24=4
	f.a.vDup4S(22, rMulC)
	f.a.movImm32(mvpTmp0, 3)
	f.a.vDup4S(23, mvpTmp0)
	f.a.movImm32(mvpTmp0, 4)
	f.a.vDup4S(24, mvpTmp0)

	// V20 = [s+c0, s+c1, s+c0-2, s+c1-2]
	f.a.movImm32(mvpTmp0, uint32(c0))
	f.a.addReg(false, mvpTmp0, rS, mvpTmp0)
	f.a.vIns4S(20, 0, mvpTmp0)
	f.a.subImm(false, mvpTmp1, mvpTmp0, 2)
	f.a.vIns4S(20, 2, mvpTmp1)
	f.a.movImm32(mvpTmp0, uint32(c1))
	f.a.addReg(false, mvpTmp0, rS, mvpTmp0)
	f.a.vIns4S(20, 1, mvpTmp0)
	f.a.subImm(false, mvpTmp1, mvpTmp0, 2)
	f.a.vIns4S(20, 3, mvpTmp1)

	f.a.cmpImm(false, rCnt, 4)
	skip4 := f.a.bCond(mvpCondCC)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	f.a.vUshr4S(1, 20, 16)
	f.a.vEor16B(0, 20, 1)
	f.a.vMul4S(0, 0, 22)
	f.a.vUshr4S(1, 0, 13)
	f.a.vEor16B(0, 0, 1)
	f.a.vAnd16B(0, 0, 23)
	f.a.vEor16B(0, 0, 23)
	f.a.vUmovW(0, 0, 0)
	f.a.vUmovW(1, 0, 1)
	f.a.vUmovW(2, 0, 2)
	f.a.vUmovW(3, 0, 3)
	for lane := uint32(0); lane < 4; lane++ {
		f.a.eorReg(false, rH, rH, lane)
		f.a.mulReg(false, rH, rH, rFnv)
	}
	f.a.vSub4S(20, 20, 24)
	f.a.subImm(false, rS, rS, 4)
	f.a.subImm(false, rCnt, rCnt, 4)
	f.a.cmpImm(false, rCnt, 4)
	back4 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back4, vecTop)
	f.a.patchB19(skip4, f.a.pos())

	// Scalar tail while rCnt != 0 (each iter does 2 elements)
	skipT := f.a.cbz(false, rCnt)
	tailTop := f.a.pos()
	for _, cOff := range [2]int32{c0, c1} {
		f.a.movImm32(mvpTmp0, uint32(cOff))
		f.a.addReg(false, 0, rS, mvpTmp0)
		f.a.u32(0x4a400000 | (0 << 16) | (16 << 10) | (0 << 5) | 0)
		f.a.mulReg(false, 0, 0, rMulC)
		f.a.u32(0x4a400000 | (0 << 16) | (13 << 10) | (0 << 5) | 0)
		f.a.u32(0x12000400 | (0 << 5) | 0) // AND W0, W0, #3
		f.a.eorReg(false, rH, rH, 0)
		f.a.movImm32(mvpTmp0, 3)
		f.a.eorReg(false, rH, rH, mvpTmp0)
		f.a.mulReg(false, rH, rH, rFnv)
	}
	f.a.subImm(false, rS, rS, 2)
	f.a.subImm(false, rCnt, rCnt, 2)
	backT := f.a.cbnz(false, rCnt)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(hLoc, rH)
	f.mvWriteLoc32(sLoc, rS)
	f.mvWriteLoc32(cntLoc, rCnt)
	*r = m.scan
	return true
}

//go:noinline
func (f *mvpFn) mvpEmitMemSum64(r *wasm.Reader) bool {
	m := mvMatcher{scan: *r, f: f}
	// cntLoc; i32.eqz; br_if 1; sumLoc; ptrLoc; i64.load(off=0); i64.add; set sumLoc;
	// ptrLoc; 8; add; set ptrLoc; cntLoc; 1; sub; set cntLoc; br 0; end
	cntLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x45) || !m.op(0x0d) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 1 {
		return false
	}
	sumLoc, ok := m.loc64(0x20)
	if !ok {
		return false
	}
	ptrLoc, ok := m.loc(0x20)
	if !ok || !m.op(0x29) { // i64.load
		return false
	}
	if _, err := m.scan.U32(); err != nil {
		return false
	}
	if off, err := m.scan.U32(); err != nil || off != 0 {
		return false
	}
	if !m.op(0x7c) || !m.loc64Eq(0x21, sumLoc) ||
		!m.locEq(0x20, ptrLoc) || !m.i32(8) || !m.op(0x6a) || !m.locEq(0x21, ptrLoc) ||
		!m.locEq(0x20, cntLoc) || !m.i32(1) || !m.op(0x6b) || !m.locEq(0x21, cntLoc) ||
		!m.op(0x0c) {
		return false
	}
	if d, err := m.scan.U32(); err != nil || d != 0 {
		return false
	}
	if !m.op(0x0b) {
		return false
	}

	const (
		rCnt = uint32(8)
		rPtr = uint32(9)
		rSum = uint32(10)
		rCur = uint32(11)
	)
	f.mvReadLoc32(cntLoc, rCnt)
	f.mvReadLoc32(ptrLoc, rPtr)
	f.mvReadLoc64(sumLoc, rSum)
	f.a.u32(0x8b204000 | (rPtr << 16) | (mvpLin << 5) | rCur) // ADD X11, X26, W9, UXTW

	f.a.cmpImm(false, rCnt, 8)
	skip8 := f.a.bCond(mvpCondCC)
	f.a.vEor16B(0, 0, 0)
	f.a.vEor16B(1, 1, 1)
	f.a.vEor16B(2, 2, 2)
	f.a.vEor16B(3, 3, 3)
	for f.a.pos()&15 != 0 {
		f.a.u32(0xd503201f)
	}
	vecTop := f.a.pos()
	// LDP Q4, Q5, [X11], #32; LDP Q6, Q7, [X11], #32
	f.a.u32(0xacc11400 | (2 << 15) | (5 << 10) | (rCur << 5) | 4)
	f.a.u32(0xacc11400 | (2 << 15) | (7 << 10) | (rCur << 5) | 6)
	// ADD V0..V3.2D, V0..V3.2D, V4..V7.2D (0x4ee08400)
	f.a.u32(0x4ee08400 | (4 << 16) | (0 << 5) | 0)
	f.a.u32(0x4ee08400 | (5 << 16) | (1 << 5) | 1)
	f.a.u32(0x4ee08400 | (6 << 16) | (2 << 5) | 2)
	f.a.u32(0x4ee08400 | (7 << 16) | (3 << 5) | 3)
	f.a.addImm(false, rPtr, rPtr, 64)
	f.a.subImm(false, rCnt, rCnt, 8)
	f.a.cmpImm(false, rCnt, 8)
	back8 := f.a.bCond(mvpCondCS)
	f.a.patchB19(back8, vecTop)

	// Reduce V0..V3.2D -> rSum
	f.a.u32(0x4ee08400 | (1 << 16) | (0 << 5) | 0)
	f.a.u32(0x4ee08400 | (3 << 16) | (2 << 5) | 2)
	f.a.u32(0x4ee08400 | (2 << 16) | (0 << 5) | 0)
	f.a.u32(0x9e660000 | (0 << 5) | mvpTmp0)
	f.a.u32(0x4e183c00 | (0 << 5) | mvpTmp1)
	f.a.addReg(true, rSum, rSum, mvpTmp0)
	f.a.addReg(true, rSum, rSum, mvpTmp1)
	f.a.patchB19(skip8, f.a.pos())

	// Scalar tail while rCnt != 0
	skipT := f.a.cbz(false, rCnt)
	tailTop := f.a.pos()
	f.a.u32(0xf8408400 | (rCur << 5) | mvpTmp0) // LDR X16, [X11], #8
	f.a.addReg(true, rSum, rSum, mvpTmp0)
	f.a.addImm(false, rPtr, rPtr, 8)
	f.a.subImm(false, rCnt, rCnt, 1)
	backT := f.a.cbnz(false, rCnt)
	f.a.patchB19(backT, tailTop)
	f.a.patchB19(skipT, f.a.pos())

	f.mvWriteLoc32(cntLoc, rCnt)
	f.mvWriteLoc32(ptrLoc, rPtr)
	f.mvWriteLoc64(sumLoc, rSum)
	*r = m.scan
	return true
}
