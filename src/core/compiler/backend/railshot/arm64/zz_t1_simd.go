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
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func (f *zT1Body) matchRepeatedAddress(r *wasm.Reader, e *elem, wide bool, budget *int) bool {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	if e == nil || *budget <= 0 || e.st.typ != typ {
		return false
	}
	*budget--
	if e.elemKind() == ekValue {
		switch e.st.kind {
		case stLocalRef, stLocalReg:
			op, err := r.Byte()
			if err != nil || op != 0x20 {
				return false
			}
			local, err := r.U32()
			return err == nil && uint64(local)+uint64(f.localBase) == uint64(e.st.aux)
		case stConst:
			op, err := r.Byte()
			if err != nil {
				return false
			}
			if wide {
				if op != 0x42 {
					return false
				}
				v, err := r.I64()
				return err == nil && v == e.st.cval
			}
			if op != 0x41 {
				return false
			}
			v, err := r.I32()
			return err == nil && uint32(v) == uint32(e.st.cval)
		}
		return false
	}
	if e.elemKind() != ekDeferred {
		return false
	}
	if wide && (e.deferredOp() == opZExt32 || e.deferredOp() == opSExt32) {
		if !f.matchRepeatedAddress(r, f.s.arg0(e), false, budget) {
			return false
		}
		op, err := r.Byte()
		return err == nil && (op == 0xad && e.deferredOp() == opZExt32 ||
			op == 0xac && e.deferredOp() == opSExt32)
	}
	switch e.deferredOp() {
	case opAdd, opSub, opMul, opAnd, opOr, opXor, opShl, opShrU, opShrS:
	default:
		return false
	}
	if !f.matchRepeatedAddress(r, f.s.arg0(e), wide, budget) || !f.matchRepeatedAddress(r, f.s.arg1(e), wide, budget) {
		return false
	}
	op, err := r.Byte()
	if err != nil {
		return false
	}
	observed, width, ok := shared.ScalarOpcode(op)
	return ok && width == wide && observed == shared.IntOp(e.deferredOp())
}

func (f *zT1Fn) v128ConstMask() regMask {
	var m regMask
	for _, c := range f.vconsts {
		m = m.add(c.reg)
	}
	return m
}

// This file is the arm64 (NEON) twin of amd64/simd.go. The neutral operand-stack
// / register-allocation / pin machinery ports verbatim; only the leaf encoder
// calls change from SSE/AVX (VP*/VSse*/VF*) to their NEON equivalents on the a64
// encoder. A few SSE-idiom sequences intentionally keep a different arm64 shape:
// NEON has direct TBL/CNT/BSL/widen/narrow/conversion ops, and packed fixups are
// used where one NEON instruction alone does not preserve WebAssembly edge
// semantics.
//
// `a64` import is used indirectly through Reg/Cond aliases declared in cc.go; the
// blank reference below keeps the import live if no direct symbol is used here.
var _ = a64.X0

func (f *zT1Body) materializeV128(e *elem) Reg {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.isDeferred() {
		panic("arm64: deferred v128 op not supported")
	}
	switch e.st.kind {
	case stReg:
		return e.st.reg
	case stConst:
		if e.st.typ == mtV128 && e.st.cval == 0 {
			x := f.allocFReg(0)
			f.a.NeonEor16b(x, x, x)
			f.occupyF(e, x)
			return x
		}
	case stSlot:
		oldFloor := f.spillFloor
		if end := e.st.slotIndex() + 2; end > f.spillFloor {
			f.spillFloor = end
		}
		x := f.allocFReg(0)
		f.spillFloor = oldFloor
		before := f.a.Len()
		f.a.LdrQ(x, SP, f.spillOff(e.st.slotIndex()))
		if profileEnabled {
			f.recordProfileCodeSite(before, "vector-reload")
		}
		f.occupyF(e, x)
		return x
	case stLocalRef:
		x := f.allocFReg(0)
		f.a.LdrQ(x, SP, f.localOff(e.st.index()))
		f.occupyF(e, x)
		return x
	case stLocalReg:
		// Pinned v128 local: the live value is in the V register (the slot may be
		// stale). Copy into an owned scratch so a destructive op on the result cannot
		// corrupt the local — mirrors the scalar-float materializeF stLocalReg copy.
		x := f.allocFReg(0)
		f.a.NeonMov16b(x, e.st.reg)
		f.occupyF(e, x)
		return x
	}
	panic("arm64: cannot materialize v128 storage")
}

// operandRegV128 returns a register holding e's value for READ-ONLY use as a NEON
// source operand (never written, so it need not be a private copy). A pinned v128
// local is used directly and must not be released (owned=false); everything else is
// materialized into an owned scratch the caller releases. This avoids the
// register-to-register copy materializeV128 emits for a pinned local when the value
// is only being read.
func (f *zT1Body) operandRegV128(e *elem) (reg Reg, owned bool) {
	if e.elemKind() == ekValue && e.st.kind == stLocalReg {
		return e.st.reg, false
	}
	return f.materializeV128(e), true
}

func (f *zT1Body) pushVReg(r Reg) *elem {
	e := f.pushValue(storage{kind: stReg, typ: mtV128, reg: r})
	f.fregUser[r] = f.s.head.prev
	return e
}

func (f *zT1Fn) stV128(base Reg, disp int32, rt Reg) {
	f.a.StrQ(base, disp, rt)
}

type v128ConstReg struct {
	lo, hi uint64
	reg    Reg
}

const (
	maxV128Consts                = 4
	v128ConstTransientRegReserve = 7
)

func (f *zT1Body) v128ConstCached(lo, hi uint64) (Reg, bool) {
	for _, c := range f.vconsts {
		if c.lo == lo && c.hi == hi {
			return c.reg, true
		}
	}
	return regNone, false
}

// v128ConstReg returns a fresh owned V register holding the 128-bit constant.
func (f *zT1Body) v128ConstReg(lo, hi uint64) Reg {
	x := f.allocFReg(0)
	if c, ok := f.v128ConstCached(lo, hi); ok {
		f.a.NeonMov16b(x, c)
		f.stats.peep("v128-const-cache-hit")
		return x
	}
	if lo == 0 && hi == 0 {
		f.a.NeonEor16b(x, x, x)
		return x
	}
	f.buildV128Const(x, lo, hi)
	return x
}

func (f *zT1Body) pinnedV128LocalCount() int {
	n := 0
	for i := range f.locals {
		if i >= len(f.localType) {
			break
		}
		if f.locals[i].reg != regNone && f.localType[i] == mtV128 {
			n++
		}
	}
	return n
}

// preloadV128Consts reserves up to four non-zero vector constants in call-free
// functions. Besides explicit v128.const values, a repeated rotate-by-8 shuffle
// contributes its TBL index vector. Requiring two static shuffles keeps a lone
// straight-line operation on the cheaper USHR+SLI path; dense kernels amortize
// the cached index at every dynamic invocation. Vector-local pressure narrows
// the cache rather than disabling reuse entirely.
func (f *zT1Body) preloadV128Consts(code []byte) {
	if !(buildfeatures.SIMD != 0 && f.opt(optV128ConstCache)) || f.makesCalls || f.syncHostCalls {
		return
	}
	limit := maxV128Consts
	if f.pinnedV128LocalCount() >= 2 {
		limit = 2
	}
	// Generic widening sequences can require seven simultaneous vector
	// temporaries. Persistent float constants and pinned locals occupy the same
	// physical pool, so narrow the cache before it removes that scratch floor.
	if available := len(fpAllocRegs) - f.fpinnedLocalMask.count() - f.freserved.count() - len(f.fconsts) - v128ConstTransientRegReserve; limit > available {
		limit = available
	}
	if limit <= 0 {
		return
	}
	var cand [8]struct {
		lo, hi uint64
		n      int
	}
	nCand := 0
	rotate8N := 0
	addCand := func(lo, hi uint64) {
		if lo == 0 && hi == 0 {
			return
		}
		for i := 0; i < nCand; i++ {
			if cand[i].lo == lo && cand[i].hi == hi {
				cand[i].n++
				return
			}
		}
		if nCand < len(cand) {
			cand[nCand].lo, cand[nCand].hi, cand[nCand].n = lo, hi, 1
			nCand++
		}
	}
	r := wasm.NewReader(code)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		if op != 0xfd {
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			continue
		}
		afterPrefix := r.Offset()
		sub, err := r.U32()
		if err != nil {
			return
		}
		switch sub {
		case 12:
			lo, err := r.LEU64()
			if err != nil {
				return
			}
			hi, err := r.LEU64()
			if err != nil {
				return
			}
			addCand(lo, hi)
			continue
		case 13:
			b, err := r.Bytes(16)
			if err != nil {
				return
			}
			var lanes [16]byte
			copy(lanes[:], b)
			if lanes == i8x16Rotate8 {
				rotate8N++
			}
			_, ext := i8x16ExtOffset(lanes)
			optimized := ext || lanes == i8x16Rotate16 || lanes == i8x16Rotate8 ||
				lanes == i8x16Zip1D || lanes == i8x16Zip2D || lanes == i8x16Zip1S || lanes == i8x16Zip2S
			if !optimized {
				var aMask, bMask [16]byte
				for i := range aMask {
					aMask[i], bMask[i] = 0x80, 0x80
				}
				for i, lane := range lanes {
					if lane < 16 {
						aMask[i] = lane
					} else {
						bMask[i] = lane - 16
					}
				}
				lo, hi := v128MaskBits(aMask)
				addCand(lo, hi)
				lo, hi = v128MaskBits(bMask)
				addCand(lo, hi)
			}
			continue
		}
		if err := r.JumpTo(afterPrefix); err != nil {
			return
		}
		if err := f.classifier.SkipImmediate(r, op); err != nil {
			return
		}
	}
	if rotate8N >= 2 {
		lo, hi := v128MaskBits(i8x16Rotate8)
		for range rotate8N {
			addCand(lo, hi)
		}
	}
	for i := 1; i < nCand; i++ {
		for j := i; j > 0 && cand[j].n > cand[j-1].n; j-- {
			cand[j], cand[j-1] = cand[j-1], cand[j]
		}
	}
	for i := 0; i < nCand && len(f.vconsts) < limit; i++ {
		x := f.allocFReg(0)
		f.buildV128Const(x, cand[i].lo, cand[i].hi)
		f.vconsts = append(f.vconsts, v128ConstReg{lo: cand[i].lo, hi: cand[i].hi, reg: x})
		if regallocCheckEnabled {
			f.checkImmutable(x, true, 16)
		}
		f.stats.peep("v128-const-cache")
	}
}

// buildV128Const materializes the 128-bit constant (lo,hi) into V register x.
// Byte splats use a single NEON immediate. Wider splats use one scalar
// materialization plus DUP, preserving the exact bits of the constant.
func (f *zT1Body) buildV128Const(x Reg, lo, hi uint64) {
	v, laneBytes := v128Splat(lo, hi)
	if laneBytes == 1 {
		f.a.NeonMoviB(x, uint8(v))
		f.stats.peep("v128-const-splat")
		return
	}
	if laneBytes == 2 {
		h := uint16(v)
		switch {
		case h&0xFF00 == 0:
			f.a.NeonMoviH(x, uint8(h), false)
			f.stats.peep("v128-const-splat")
			return
		case h&0x00FF == 0:
			f.a.NeonMoviH(x, uint8(h>>8), true)
			f.stats.peep("v128-const-splat")
			return
		case (^h)&0xFF00 == 0:
			f.a.NeonMvniH(x, uint8(^h), false)
			f.stats.peep("v128-const-splat")
			return
		case (^h)&0x00FF == 0:
			f.a.NeonMvniH(x, uint8((^h)>>8), true)
			f.stats.peep("v128-const-splat")
			return
		}
	}
	if f.floatLiteralPool && !f.suppressFloatLiteral {
		f.recordV128Literal(lo, hi, f.a.LdrLiteralQ(x))
		return
	}
	t := f.allocReg(0)
	if laneBytes != 0 {
		f.a.MovImm64(t, v)
		switch laneBytes {
		case 2:
			f.a.NeonDupGprH(x, t)
		case 4:
			f.a.NeonDupGprS(x, t)
		case 8:
			f.a.NeonDupGprD(x, t)
		}
		f.release(t)
		f.stats.peep("v128-const-splat")
		return
	}
	f.a.MovImm64(t, lo)
	f.a.FmovFromGpr(x, t, true) // FMOV Dn,Xt zeroes the high 64 bits.
	if hi != 0 {
		f.a.MovImm64(t, hi)
		f.a.NeonInsD(x, t, 1)
	}
	f.release(t)
}

// v128Splat returns the scalar lane value and smallest lane width whose
// replication produces (lo,hi). Smallest-first is intentional: a byte splat
// uses the cheapest scalar immediate even though it is also a half/word/dword
// splat.
func v128Splat(lo, hi uint64) (value uint64, laneBytes int) {
	b := lo & 0xff
	if lo == b*0x0101010101010101 && hi == lo {
		return b, 1
	}
	h := lo & 0xffff
	if lo == h*0x0001000100010001 && hi == lo {
		return h, 2
	}
	w := lo & 0xffffffff
	if lo == w|w<<32 && hi == lo {
		return w, 4
	}
	if hi == lo {
		return lo, 8
	}
	return 0, 0
}

func (f *zT1Body) v128Const(lo, hi uint64) {
	f.pushVReg(f.v128ConstReg(lo, hi))
}

func (f *zT1Body) v128UnaryNot(r *wasm.Reader) error { return f.v128Unary(r, f.a.NeonNot16b) }

func (f *zT1Body) v128IntegerNeg(r *wasm.Reader, op func(dst, src Reg)) error {
	return f.v128Unary(r, op)
}

func (f *zT1Body) v128IntegerAbs(r *wasm.Reader, op func(dst, src Reg)) error {
	return f.v128Unary(r, op)
}

func (f *zT1Body) v128FloatRound(r *wasm.Reader, f64 bool, mode byte) error {
	return f.v128Unary(r, func(dst, src Reg) { f.a.NeonFrint(dst, src, f64, mode) })
}

func (f *zT1Body) i8x16Popcnt(r *wasm.Reader) error { return f.v128Unary(r, f.a.NeonCntB) }

func v128MaskBits(b [16]byte) (uint64, uint64) {
	return binary.LittleEndian.Uint64(b[0:8]), binary.LittleEndian.Uint64(b[8:16])
}

func (f *zT1Body) i8x16Swizzle() {
	// result[i] = (idx[i] < 16) ? src[idx[i]] : 0 is exactly TBL Vd.16b,{Vn.16b},Vm.16b
	// (a single-register table; out-of-range indices produce 0). Both operands are
	// read-only, so use them in place — a pinned v128 local needs no owned copy — and
	// write into a fresh destination.
	idxElem := f.popValue()
	srcElem := f.popValue()
	src, srcOwned := f.operandRegV128(srcElem)
	f.fpinned = f.fpinned.add(src)
	idx, idxOwned := f.operandRegV128(idxElem)
	f.fpinned = f.fpinned.add(idx)
	dst := f.allocFReg(maskOf(src, idx))
	f.a.NeonTbl(dst, src, idx)
	f.fpinned = f.fpinned.remove(src).remove(idx)
	if idxOwned {
		f.releaseF(idx)
	}
	if srcOwned {
		f.releaseF(src)
	}
	f.pushVReg(dst)
}

var (
	i8x16Rotate16 = [16]byte{2, 3, 0, 1, 6, 7, 4, 5, 10, 11, 8, 9, 14, 15, 12, 13}
	i8x16Rotate8  = [16]byte{1, 2, 3, 0, 5, 6, 7, 4, 9, 10, 11, 8, 13, 14, 15, 12}
	i8x16Zip1D    = [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23}
	i8x16Zip2D    = [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 24, 25, 26, 27, 28, 29, 30, 31}
	i8x16Zip1S    = [16]byte{0, 1, 2, 3, 16, 17, 18, 19, 4, 5, 6, 7, 20, 21, 22, 23}
	i8x16Zip2S    = [16]byte{8, 9, 10, 11, 24, 25, 26, 27, 12, 13, 14, 15, 28, 29, 30, 31}
)

// i8x16ExtOffset recognizes a contiguous 16-byte window crossing the two Wasm
// shuffle operands. AArch64 EXT implements exactly concat(a,b)[offset:offset+16]
// for offsets 1..15.
func i8x16ExtOffset(lanes [16]byte) (byte, bool) {
	offset := lanes[0]
	if offset == 0 || offset >= 16 {
		return 0, false
	}
	for i, lane := range lanes {
		if lane != offset+byte(i) {
			return 0, false
		}
	}
	return offset, true
}

func (f *zT1Body) i8x16Shuffle(r *wasm.Reader, lanes [16]byte) error {
	extOffset, isExt := i8x16ExtOffset(lanes)

	// Contiguous cross-input windows are a single EXT rather than two mask
	// constants, two TBLs, and an ORR.
	if isExt {
		bElem := f.popValue()
		aElem := f.popValue()
		xa, aOwned := f.operandRegV128(aElem)
		f.fpinned = f.fpinned.add(xa)
		xb, bOwned := f.operandRegV128(bElem)
		f.fpinned = f.fpinned.add(xb)
		dst := xa
		if !aOwned {
			if bOwned {
				dst = xb
			} else {
				dst = f.allocFReg(maskOf(xa, xb))
			}
		}
		f.a.NeonExt16b(dst, xa, xb, extOffset)
		f.fpinned = f.fpinned.remove(xa).remove(xb)
		if bOwned && dst != xb {
			f.releaseF(xb)
		}
		if aOwned && dst != xa {
			f.releaseF(xa)
		}
		f.stats.peep("simd-shuffle-ext")
		f.pushVReg(dst)
		return nil
	}

	// AssemblyScript spells BLAKE's per-i32 rotate-right-by-16 and -8 as
	// one-input byte shuffles. Lower those masks directly: REV32.8H swaps the
	// halfwords in every i32 lane. When either shuffle immediately replaces the
	// same pinned local, REV32 or a cached-index TBL safely updates that register
	// in place. Other rotate-by-8 shapes use USHR+SLI.
	// The second wasm operand is unselected by both masks, so only its consumed
	// owned register (if any) needs releasing.
	if lanes == i8x16Rotate16 || lanes == i8x16Rotate8 {
		bElem := f.popValue()
		if bElem.st.kind == stReg {
			f.releaseF(bElem.st.reg)
		}
		aElem := f.popValue()
		src, owned := f.operandRegV128(aElem)
		f.fpinned = f.fpinned.add(src)
		if !owned && aElem.st.kind == stLocalReg {
			mask, canUpdate := regNone, lanes == i8x16Rotate16
			if lanes == i8x16Rotate8 {
				lo, hi := v128MaskBits(lanes)
				mask, canUpdate = f.v128ConstCached(lo, hi)
			}
			if canUpdate {
				r2 := *r
				if op, err := r2.Byte(); err == nil && (op == 0x21 || op == 0x22) { // local.set/local.tee
					if local, err := r2.U32(); err == nil {
						x := int(local) + f.localBase
						if x >= 0 && x < len(f.locals) && f.localType[x] == mtV128 &&
							aElem.st.aux == uint32(x) && f.locals[x].reg == src {
							if err := r.JumpTo(r2.Offset()); err != nil {
								return err
							}
							f.realizeLocalRefs(x, nil)
							if lanes == i8x16Rotate16 {
								f.a.NeonRev32H(src, src)
							} else {
								f.a.NeonTbl(src, src, mask)
							}
							f.fpinned = f.fpinned.remove(src)
							f.markLocalDirty(x)
							if op == 0x22 {
								f.pushValue(storage{kind: stLocalReg, typ: mtV128, reg: src, aux: uint32(x)})
							}
							if lanes == i8x16Rotate16 {
								f.stats.peep("simd-shuffle-rotr16-inplace")
							} else {
								f.stats.peep("simd-shuffle-rotr8-tbl-inplace")
							}
							return nil
						}
					}
				}
			}
		}
		dst := f.allocFReg(maskOf(src))
		if lanes == i8x16Rotate16 {
			f.a.NeonRev32H(dst, src)
		} else {
			f.a.NeonUshrS(dst, src, 8)
			f.a.NeonSliS(dst, src, 24)
		}
		f.fpinned = f.fpinned.remove(src)
		if owned {
			f.releaseF(src)
		}
		f.stats.peep("simd-shuffle-rotr")
		f.pushVReg(dst)
		return nil
	}

	// BLAKE's message schedule also uses the four canonical ZIP masks. They map
	// directly to ZIP1/ZIP2 at 64- or 32-bit lane widths.
	if lanes == i8x16Zip1D || lanes == i8x16Zip2D || lanes == i8x16Zip1S || lanes == i8x16Zip2S {
		bElem := f.popValue()
		aElem := f.popValue()
		xa, aOwned := f.operandRegV128(aElem)
		f.fpinned = f.fpinned.add(xa)
		xb, bOwned := f.operandRegV128(bElem)
		f.fpinned = f.fpinned.add(xb)
		dst := f.allocFReg(maskOf(xa, xb))
		switch lanes {
		case i8x16Zip1D:
			f.a.NeonZip1D(dst, xa, xb)
		case i8x16Zip2D:
			f.a.NeonZip2D(dst, xa, xb)
		case i8x16Zip1S:
			f.a.NeonZip1S(dst, xa, xb)
		case i8x16Zip2S:
			f.a.NeonZip2S(dst, xa, xb)
		}
		f.fpinned = f.fpinned.remove(xa).remove(xb)
		if bOwned {
			f.releaseF(xb)
		}
		if aOwned {
			f.releaseF(xa)
		}
		f.stats.peep("simd-shuffle-zip")
		f.pushVReg(dst)
		return nil
	}

	var aMask, bMask [16]byte
	for i := range aMask {
		aMask[i], bMask[i] = 0x80, 0x80
	}
	for i, lane := range lanes {
		if lane < 16 {
			aMask[i] = lane
		} else {
			bMask[i] = lane - 16
		}
	}

	bElem := f.popValue()
	aElem := f.popValue()
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)

	lo, hi := v128MaskBits(aMask)
	ma := f.v128ConstReg(lo, hi)
	f.fpinned = f.fpinned.add(ma)
	lo, hi = v128MaskBits(bMask)
	mb := f.v128ConstReg(lo, hi)

	f.a.NeonTbl(xa, xa, ma)
	f.fpinned = f.fpinned.remove(ma)
	f.releaseF(ma)
	f.a.NeonTbl(xb, xb, mb)
	f.releaseF(mb)
	f.fpinned = f.fpinned.remove(xa).remove(xb)
	f.a.NeonOrr16b(xa, xa, xb)
	f.releaseF(xb)
	f.pushVReg(xa)
	return nil
}

// v128Bin lowers a two-operand v128 op, reading both operands in place and
// reusing an owned operand register for the result when possible. If both
// operands are borrowed pinned locals, NEON's three-register form needs only a
// fresh destination and does not copy either source first.
func (f *zT1Body) v128Bin(r *wasm.Reader, op func(dst, s1, s2 Reg)) error {
	if !(buildfeatures.SIMD != 0 && f.opt(optV128DirectResults)) {
		b := f.popValue()
		a := f.popValue()
		xa := f.materializeV128(a)
		f.fpinned = f.fpinned.add(xa)
		xb, bOwned := f.operandRegV128(b)
		f.fpinned = f.fpinned.remove(xa)
		op(xa, xa, xb)
		if bOwned {
			f.releaseF(xb)
		}
		f.pushVReg(xa)
		return nil
	}
	b := f.popValue()
	a := f.popValue()
	s1, o1 := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(s1)
	s2, o2 := f.operandRegV128(b)
	f.fpinned = f.fpinned.add(s2)
	if x, dst, tee, ok := f.takeV128LocalSink(r); ok {
		f.realizeLocalRefs(x, nil)
		op(dst, s1, s2)
		f.fpinned = f.fpinned.remove(s1).remove(s2)
		if o1 && dst != s1 {
			f.releaseF(s1)
		}
		if o2 && dst != s2 {
			f.releaseF(s2)
		}
		f.markLocalDirty(x)
		if tee {
			f.pushValue(storage{kind: stLocalReg, typ: mtV128, reg: dst, aux: uint32(x)})
		}
		f.stats.peep("v128-local-sink")
		return nil
	}
	dst := s1
	if !o1 {
		f.stats.peep("v128-direct-result")
		if o2 {
			dst = s2
		} else {
			dst = f.allocFReg(maskOf(s1, s2))
		}
	}
	op(dst, s1, s2)
	f.fpinned = f.fpinned.remove(s1).remove(s2)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
	f.pushVReg(dst)
	return nil
}

func (f *zT1Body) takeV128LocalSink(r *wasm.Reader) (x int, reg Reg, tee, ok bool) {
	r2 := *r
	op, err := r2.Byte()
	if err != nil || (op != 0x21 && op != 0x22) { // local.set/local.tee
		return 0, regNone, false, false
	}
	local, err := r2.U32()
	if err != nil {
		return 0, regNone, false, false
	}
	x = int(local) + f.localBase
	if x < 0 || x >= len(f.locals) || f.localType[x] != mtV128 || f.locals[x].reg == regNone {
		return 0, regNone, false, false
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return 0, regNone, false, false
	}
	return x, f.locals[x].reg, op == 0x22, true
}

// v128BinDirect selects any owned input as the destination of a three-register
// NEON operation. Borrowed locals remain read-only; when both inputs are
// borrowed, only the result register is allocated. swap changes semantic input
// order without introducing a copy, and invert applies a full-width boolean
// complement after the operation.
func (f *zT1Body) v128BinDirect(op func(dst, s1, s2 Reg), swap, invert bool) {
	b := f.popValue()
	a := f.popValue()
	s1, o1 := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(s1)
	s2, o2 := f.operandRegV128(b)
	f.fpinned = f.fpinned.add(s2)
	dst := s1
	if !o1 {
		f.stats.peep("v128-direct-result")
		if o2 {
			dst = s2
		} else {
			dst = f.allocFReg(maskOf(s1, s2))
		}
	}
	if swap {
		op(dst, s2, s1)
	} else {
		op(dst, s1, s2)
	}
	if invert {
		f.a.NeonNot16b(dst, dst)
	}
	f.fpinned = f.fpinned.remove(s1).remove(s2)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
	f.pushVReg(dst)
}

// v128Unary lowers a single-instruction unary v128 op (op(dst, src)).
func (f *zT1Body) v128Unary(r *wasm.Reader, op func(dst, src Reg)) error {
	dst, src := f.v128UnaryResult()
	op(dst, src)
	f.pushVReg(dst)
	return nil
}

func (f *zT1Body) v128UnaryResult() (dst, src Reg) {
	a := f.popValue()
	if !(buildfeatures.SIMD != 0 && f.opt(optV128DirectResults)) {
		x := f.materializeV128(a)
		return x, x
	}
	src, owned := f.operandRegV128(a)
	dst = src
	if !owned {
		f.stats.peep("v128-direct-result")
		f.fpinned = f.fpinned.add(src)
		dst = f.allocFReg(maskOf(src))
		f.fpinned = f.fpinned.remove(src)
	}
	return dst, src
}

func (f *zT1Body) v128NarrowI16x8ToI8x16(r *wasm.Reader, signed bool) error {
	sqxtn, sqxtn2 := f.a.NeonSqxtnBfromH, f.a.NeonSqxtn2BfromH
	if !signed {
		sqxtn, sqxtn2 = f.a.NeonSqxtunBfromH, f.a.NeonSqxtun2BfromH
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	sqxtn(xa, xa)
	sqxtn2(xa, xb)
	f.fpinned = f.fpinned.remove(xa)
	f.releaseF(xb)
	f.pushVReg(xa)
	return nil
}

func (f *zT1Body) v128NarrowI32x4ToI16x8(r *wasm.Reader, signed bool) error {
	sqxtn, sqxtn2 := f.a.NeonSqxtnHfromS, f.a.NeonSqxtn2HfromS
	if !signed {
		sqxtn, sqxtn2 = f.a.NeonSqxtunHfromS, f.a.NeonSqxtun2HfromS
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	sqxtn(xa, xa)
	sqxtn2(xa, xb)
	f.fpinned = f.fpinned.remove(xa)
	f.releaseF(xb)
	f.pushVReg(xa)
	return nil
}

// v128FloatMinMax uses AArch64's IEEE-propagating FMIN/FMAX directly. Unlike
// x86 MINPS/MAXPS, these instructions return NaN when either operand is NaN and
// select -0 for min / +0 for max, exactly the deterministic parts of Wasm's
// semantics. Wasm permits any quiet arithmetic NaN payload, so canonicalizing
// every NaN lane in software only adds latency.
func (f *zT1Body) v128FloatMinMax(r *wasm.Reader, f64, isMax bool) error {
	if isMax {
		return f.v128Bin(r, func(dst, s1, s2 Reg) { f.a.NeonFmax(dst, s1, s2, f64) })
	}
	return f.v128Bin(r, func(dst, s1, s2 Reg) { f.a.NeonFmin(dst, s1, s2, f64) })
}

func (f *zT1Body) v128FloatPMinMax(r *wasm.Reader, f64, isMax bool) error {
	bElem := f.popValue()
	aElem := f.popValue()
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)

	// Pseudo-min/max chooses b only when it is strictly smaller/larger than a.
	// Ordered FCMP is false for either NaN, so a also wins equal, signed-zero,
	// first-NaN, and second-NaN lanes exactly as required.
	mask := f.allocFReg(maskOf(xa, xb))
	if isMax {
		f.a.NeonFcmp(mask, xb, xa, f64, vfcmpGtOQ)
	} else {
		f.a.NeonFcmp(mask, xb, xa, f64, vfcmpLtOQ)
	}
	f.a.NeonBsl16b(mask, xb, xa)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	f.releaseF(xa)
	f.releaseF(xb)
	f.pushVReg(mask)
	return nil
}

func (f *zT1Body) v128Bitselect() {
	maskElem := f.popValue()
	bElem := f.popValue()
	aElem := f.popValue()
	mask := f.materializeV128(maskElem)
	f.fpinned = f.fpinned.add(mask)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)
	xa := f.materializeV128(aElem)
	f.a.NeonBsl16b(mask, xa, xb)
	f.fpinned = f.fpinned.remove(mask).remove(xb)
	f.releaseF(xb)
	f.releaseF(xa)
	f.pushVReg(mask)
}

func (f *zT1Body) v128RelaxedMadd(f64, neg bool) {
	cElem := f.popValue()
	bElem := f.popValue()
	aElem := f.popValue()
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)
	xc := f.materializeV128(cElem)

	if neg {
		f.a.NeonFmls(xc, xa, xb, f64) // relaxed_nmadd: c - (a * b) via fused NEON FMLS
	} else {
		f.a.NeonFmla(xc, xa, xb, f64) // relaxed_madd: c + (a * b) via fused NEON FMLA
	}
	f.fpinned = f.fpinned.remove(xb)
	f.releaseF(xb)
	f.fpinned = f.fpinned.remove(xa)
	f.releaseF(xa)
	f.pushVReg(xc)
}

// v128I32x4TruncSat is a unary v128 op (one v128 in, one v128 out): for f32
// sources a single FCVTZ{S,U}; for f64 sources FCVTZ{S,U}.2D to saturating i64
// lanes followed by a saturating narrow to the two low i32 lanes (clearing the
// high half). FCVTZ supplies Wasm's required NaN->0 and int-min/max overflow
// saturation.
func (f *zT1Body) v128I32x4TruncSat(r *wasm.Reader, f64src, signed bool) error {
	var op func(dst, src Reg)
	switch {
	case !f64src && signed:
		op = f.a.NeonFcvtzsSfromS
	case !f64src:
		op = f.a.NeonFcvtzuSfromS
	case signed:
		op = func(dst, src Reg) { f.a.NeonFcvtzsDfromD(dst, src); f.a.NeonSqxtnSfromD(dst, dst) }
	default:
		op = func(dst, src Reg) { f.a.NeonFcvtzuDfromD(dst, src); f.a.NeonUqxtnSfromD(dst, dst) }
	}
	return f.v128Unary(r, op)
}

// v128DemoteF64x2Zero is unary: FCVTN.2S narrows the two f64 lanes into the two
// low f32 lanes and clears the high 64 bits (lanes 2,3 = +0), matching
// demote_f64x2_zero. It reads src before writing dst, so it sinks through the
// unary path; no explicit zeroing of the high half is needed because the .2S
// destination form clears bits[127:64].
func (f *zT1Body) v128DemoteF64x2Zero(r *wasm.Reader) error {
	return f.v128Unary(r, f.a.NeonFcvtnSfromD)
}

// v128PromoteLowF32x4 is unary: FCVTL.2D widens the two low f32 lanes to two f64
// lanes. Reads src before writing dst; sinks through the unary path.
func (f *zT1Body) v128PromoteLowF32x4(r *wasm.Reader) error {
	return f.v128Unary(r, f.a.NeonFcvtlDfromS)
}

// v128I32x4ConvertToFloat is unary: for f32 a single SCVTF/UCVTF; for f64 a
// widen (SXTL/UXTL of the two low i32 lanes) followed by SCVTF/UCVTF.2D. Reads
// src before the first write, so it sinks through the unary path.
func (f *zT1Body) v128I32x4ConvertToFloat(r *wasm.Reader, f64dst, signed bool) error {
	var op func(dst, src Reg)
	switch {
	case !f64dst && signed:
		op = f.a.NeonScvtfSfromS
	case !f64dst:
		op = f.a.NeonUcvtfSfromS
	case signed:
		op = func(dst, src Reg) { f.a.NeonSxtlDfromS(dst, src); f.a.NeonScvtfDfromD(dst, dst) }
	default:
		op = func(dst, src Reg) { f.a.NeonUxtlDfromS(dst, src); f.a.NeonUcvtfDfromD(dst, dst) }
	}
	return f.v128Unary(r, op)
}

func (f *zT1Body) v128Shift(r *wasm.Reader, op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), countMask int32, laneSize int, right, rotateRight bool) error {
	if !(buildfeatures.SIMD != 0 && f.opt(optV128DirectResults)) {
		return f.v128ShiftLegacy(op, opImm, countMask, laneSize, right)
	}
	countElem := f.popValue()
	if countElem.st.kind == stConst {
		value := f.popValue()
		shift := uint8(countElem.st.cval & int64(countMask))
		if rotateRight && shift != 0 && f.tryI32x4RotateRight(r, value, shift) {
			return nil
		}
		src, owned := f.operandRegV128(value)
		dst := src
		if shift != 0 {
			if !owned {
				f.stats.peep("v128-direct-result")
				f.fpinned = f.fpinned.add(src)
				dst = f.allocFReg(maskOf(src))
				f.fpinned = f.fpinned.remove(src)
			}
			opImm(dst, src, shift)
		} else if !owned {
			dst = f.allocFReg(maskOf(src))
			f.a.NeonMov16b(dst, src)
		}
		f.stats.peep("simd-shift-imm")
		f.pushVReg(dst)
		return nil
	}
	count := f.materialize(countElem)
	f.andImm(count, int64(countMask), false) // Wasm shifts use count modulo lane width.
	if right {
		f.a.Sub64(count, ZR, count) // NEON USHL/SSHL use negative counts for right shifts.
	}

	value := f.popValue()
	src, owned := f.operandRegV128(value)
	f.fpinned = f.fpinned.add(src)
	countX := f.v128SplatScalar(count, laneSize)
	f.release(count)
	f.fpinned = f.fpinned.add(countX)
	dst := src
	if !owned {
		f.stats.peep("v128-direct-result")
		dst = f.allocFReg(maskOf(src, countX))
	}
	op(dst, src, countX)
	f.fpinned = f.fpinned.remove(src).remove(countX)
	f.releaseF(countX)
	f.pushVReg(dst)
	return nil
}

// tryI32x4RotateRight recognizes the canonical Wasm spelling of a packed
// rotate-right over one local:
//
//	local.get x; i32.const n; i32x4.shr_u
//	local.get x; i32.const (32-n); i32x4.shl; v128.or
//
// NEON's shift-and-insert form lowers this to USHR+SLI, eliminating the second
// full shift and the ORR. The reader is advanced only after the complete pattern
// and the identical local source have been validated.
func (f *zT1Body) tryI32x4RotateRight(r *wasm.Reader, value *elem, shift uint8) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) || shift >= 32 || value.elemKind() != ekValue ||
		(value.st.kind != stLocalRef && value.st.kind != stLocalReg) {
		return false
	}

	r2 := *r
	op, err := r2.Byte()
	if err != nil || op != 0x20 { // local.get
		return false
	}
	x, err := r2.U32()
	if err != nil || uint32(int(x)+f.localBase) != value.st.aux {
		return false
	}
	op, err = r2.Byte()
	if err != nil || op != 0x41 { // i32.const
		return false
	}
	left, err := r2.I32()
	if err != nil || uint8(left&31) != 32-shift {
		return false
	}
	if !matchNextSIMDOp(&r2, 171) || !matchNextSIMDOp(&r2, 80) { // i32x4.shl; v128.or
		return false
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return false
	}

	src, owned := f.operandRegV128(value)
	f.fpinned = f.fpinned.add(src)
	dst := f.allocFReg(maskOf(src))
	f.fpinned = f.fpinned.remove(src)
	f.a.NeonUshrS(dst, src, shift)
	f.a.NeonSliS(dst, src, 32-shift)
	if owned {
		f.releaseF(src)
	}
	f.pushVReg(dst)
	f.stats.peep("simd-rotr-i32x4")
	return true
}

func (f *zT1Body) v128ShiftLegacy(op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), countMask int32, laneSize int, right bool) error {
	countElem := f.popValue()
	if countElem.st.kind == stConst {
		value := f.popValue()
		x := f.materializeV128(value)
		if shift := uint8(countElem.st.cval & int64(countMask)); shift != 0 {
			opImm(x, x, shift)
		}
		f.stats.peep("simd-shift-imm")
		f.pushVReg(x)
		return nil
	}
	count := f.materialize(countElem)
	f.andImm(count, int64(countMask), false)
	if right {
		f.a.Sub64(count, ZR, count)
	}
	value := f.popValue()
	x := f.materializeV128(value)
	f.fpinned = f.fpinned.add(x)
	countX := f.v128SplatScalar(count, laneSize)
	f.release(count)
	op(x, x, countX)
	f.releaseF(countX)
	f.fpinned = f.fpinned.remove(x)
	f.pushVReg(x)
	return nil
}
func (f *zT1Body) i8x16Shift(r *wasm.Reader, op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), right bool) error {
	return f.v128Shift(r, op, opImm, 7, 1, right, false)
}

func (f *zT1Body) i16x8Shift(r *wasm.Reader, op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), right bool) error {
	return f.v128Shift(r, op, opImm, 15, 2, right, false)
}

func (f *zT1Body) i32x4Shift(r *wasm.Reader, op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), right, rotateRight bool) error {
	return f.v128Shift(r, op, opImm, 31, 4, right, rotateRight)
}

func (f *zT1Body) i64x2Shift(r *wasm.Reader, op func(dst, s1, s2 Reg), opImm func(dst, src Reg, shift uint8), right bool) error {
	return f.v128Shift(r, op, opImm, 63, 8, right, false)
}

// i64x2.shr_s uses the same packed SSHL path as every other vector shift: SSHL.2D
// with a negated, splatted count performs an arithmetic (sign-replicating) 64-bit
// lane shift-right (see v128Shift / dispatch case 204). No lane-by-lane GPR
// round-trip is needed — SSHL.2D exists on the base NEON profile.

func (f *zT1Body) i64x2Abs(r *wasm.Reader) error { return f.v128Unary(r, f.a.NeonAbsD) }

// i64x2Mul: NEON has no MUL.2D, so use the standard widening recombine (LLVM/V8
// sequence) entirely in the vector unit — no GPR round-trips. For each 64-bit lane
// with a = aHi·2^32+aLo, b = bHi·2^32+bLo (aLo/bLo the low 32 bits), the product
// mod 2^64 is aLo·bLo + ((aLo·bHi + aHi·bLo) << 32); the aHi·bHi·2^64 term vanishes.
//
//	t = rev64(b)·a  (32-bit lanes)   -> low32(aLo·bHi), low32(aHi·bLo) per half
//	t = uaddlp(t)                    -> (aLo·bHi + aHi·bLo) widened per 64-bit lane
//	t = t << 32
//	t += xtn(a) · xtn(b)             -> UMLAL of the packed low-32 halves (aLo·bLo)
//
// Truncating the cross products to 32 bits before summing is exact: only the low
// 32 bits of the cross sum survive the <<32 mod 2^64.
func (f *zT1Body) i64x2Mul(r *wasm.Reader) error {
	out := f.allocFReg(0)
	f.i64x2MulInto(out)
	f.pushVReg(out)
	return nil
}

// i64x2MulInto computes the 64-bit lane products into dst. The high cross-product
// term (t = (aLo·bHi + aHi·bLo) << 32) is formed in a temporary, the low product
// (aLo·bLo) widened into another, and the two are summed into dst LAST — so dst is
// written only after both sources are dead, making the write safe even when dst
// aliases a source register (the `local.set $a (mul $a $b)` accumulator). Splitting
// the closing UMLAL into UMULL + ADD.2d (vs accumulating in place) is what frees the
// destination, letting the result sink into the pinned local with no extra copy.
func (f *zT1Body) i64x2MulInto(dst Reg) {
	b := f.popValue()
	a := f.popValue()
	xa, oa := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb, ob := f.operandRegV128(b)
	f.fpinned = f.fpinned.add(xb)

	t := f.allocFReg(maskOf(xa, xb))
	f.fpinned = f.fpinned.add(t)
	f.a.NeonRev64S(t, xb)
	f.a.NeonMulS(t, t, xa)
	f.a.NeonUaddlpDfromS(t, t)
	f.a.NeonShlD(t, t, 32) // t = (aLo·bHi + aHi·bLo) << 32

	aLo := f.allocFReg(maskOf(xa, xb, t))
	bLo := f.allocFReg(maskOf(xa, xb, t, aLo))
	f.a.NeonXtnSfromD(aLo, xa) // last use of xa
	f.a.NeonXtnSfromD(bLo, xb) // last use of xb
	// UMULL reads both low halves before writing its destination. Reuse aLo
	// after that last input read so pinned vector kernels need one less scratch.
	f.a.NeonUmullDfromS(aLo, aLo, bLo) // aLo = widened low product
	f.releaseF(bLo)
	f.fpinned = f.fpinned.remove(t)
	f.a.NeonAddD(dst, t, aLo) // dst written last; reads only t and aLo
	f.releaseF(aLo)
	f.releaseF(t)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	if ob {
		f.releaseF(xb)
	}
	if oa {
		f.releaseF(xa)
	}
}

func (f *zT1Body) i16x8ExtendI8x16(r *wasm.Reader, signed, high bool) error {
	var op func(dst, src Reg)
	switch {
	case signed && high:
		op = f.a.NeonSxtl2HfromB
	case signed:
		op = f.a.NeonSxtlHfromB
	case high:
		op = f.a.NeonUxtl2HfromB
	default:
		op = f.a.NeonUxtlHfromB
	}
	return f.v128Unary(r, op)
}

func (f *zT1Body) i16x8ExtaddPairwiseI8x16(r *wasm.Reader, signed bool) error {
	if signed {
		return f.v128Unary(r, f.a.NeonSaddlpHfromB)
	}
	return f.v128Unary(r, f.a.NeonUaddlpHfromB)
}

// i16x8ExtmulI8x16 is a single widening-multiply op (SMULL/UMULL for the low
// lanes, SMULL2/UMULL2 for the high lanes): one NEON instruction reading both
// sources' relevant halves before writing dst.
func (f *zT1Body) i16x8ExtmulI8x16(r *wasm.Reader, signed, high bool) error {
	var op func(dst, s1, s2 Reg)
	switch {
	case signed && high:
		op = f.a.NeonSmull2HfromB
	case signed:
		op = f.a.NeonSmullHfromB
	case high:
		op = f.a.NeonUmull2HfromB
	default:
		op = f.a.NeonUmullHfromB
	}
	return f.v128Bin(r, op)
}

func (f *zT1Body) i32x4ExtendI16x8(r *wasm.Reader, signed, high bool) error {
	var op func(dst, src Reg)
	switch {
	case signed && high:
		op = f.a.NeonSxtl2SfromH
	case signed:
		op = f.a.NeonSxtlSfromH
	case high:
		op = f.a.NeonUxtl2SfromH
	default:
		op = f.a.NeonUxtlSfromH
	}
	return f.v128Unary(r, op)
}

// i32x4ExtmulI16x8 is the 16->32 widening-multiply twin of i16x8ExtmulI8x16; see
// that function for the aliasing/sink rationale.
func (f *zT1Body) i32x4ExtmulI16x8(r *wasm.Reader, signed, high bool) error {
	var op func(dst, s1, s2 Reg)
	switch {
	case signed && high:
		op = f.a.NeonSmull2SfromH
	case signed:
		op = f.a.NeonSmullSfromH
	case high:
		op = f.a.NeonUmull2SfromH
	default:
		op = f.a.NeonUmullSfromH
	}
	return f.v128Bin(r, op)
}

func (f *zT1Body) i32x4ExtaddPairwiseI16x8(r *wasm.Reader, signed bool) error {
	if signed {
		return f.v128Unary(r, f.a.NeonSaddlpSfromH)
	}
	return f.v128Unary(r, f.a.NeonUaddlpSfromH)
}

func (f *zT1Body) i64x2ExtendI32x4(r *wasm.Reader, signed, high bool) error {
	var op func(dst, src Reg)
	switch {
	case signed && high:
		op = f.a.NeonSxtl2DfromS
	case signed:
		op = f.a.NeonSxtlDfromS
	case high:
		op = f.a.NeonUxtl2DfromS
	default:
		op = f.a.NeonUxtlDfromS
	}
	return f.v128Unary(r, op)
}

func (f *zT1Body) i64x2ExtmulI32x4(signed, high bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	switch {
	case signed && high:
		f.a.NeonSmull2DfromS(xa, xa, xb)
	case signed:
		f.a.NeonSmullDfromS(xa, xa, xb)
	case high:
		f.a.NeonUmull2DfromS(xa, xa, xb)
	default:
		f.a.NeonUmullDfromS(xa, xa, xb)
	}
	f.releaseF(xb)
	f.pushVReg(xa)
}

// relaxedDotI8x16I7x16 returns eight signed, saturating pair sums. Widening
// multiplies preserve every i8 product, SADDLP forms exact i32 pair sums, and
// SQXTN performs the same i16 saturation as the former scalar clamp loop.
func (f *zT1Body) relaxedDotI8x16I7x16() Reg {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)
	lo := f.allocFReg(maskOf(xa, xb))

	f.a.NeonSmullHfromB(lo, xa, xb)
	f.a.NeonSmull2HfromB(xa, xa, xb)
	f.a.NeonSaddlpSfromH(lo, lo)
	f.a.NeonSaddlpSfromH(xa, xa)
	f.a.NeonSqxtnHfromS(lo, lo)
	f.a.NeonSqxtn2HfromS(lo, xa)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	f.releaseF(xb)
	f.releaseF(xa)
	return lo
}

func (f *zT1Body) i16x8RelaxedDotI8x16I7x16S() {
	f.pushVReg(f.relaxedDotI8x16I7x16())
}

func (f *zT1Body) i32x4RelaxedDotI8x16I7x16AddS() {
	cElem := f.popValue()
	xc := f.materializeV128(cElem)
	f.fpinned = f.fpinned.add(xc)
	out := f.relaxedDotI8x16I7x16()
	f.a.NeonSaddlpSfromH(out, out)
	f.a.NeonAddS(out, out, xc)
	f.fpinned = f.fpinned.remove(xc)
	f.releaseF(xc)
	f.pushVReg(out)
}

func (f *zT1Body) i32x4DotI16x8S(r *wasm.Reader) error {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)
	out := f.allocFReg(maskOf(xa, xb))
	f.a.NeonSmullSfromH(out, xa, xb)
	f.a.NeonSmull2SfromH(xa, xa, xb)
	f.a.NeonAddpS(out, out, xa)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	f.releaseF(xb)
	f.releaseF(xa)
	f.pushVReg(out)
	return nil
}

// i16x8Q15mulrSatS lowers directly to a single SQRDMULH. AArch64's saturating
// rounding doubling multiply-high computes signed_saturate((a*b + 0x4000) >> 15)
// with an infinite-precision intermediate, so the doubling of INT16_MIN*INT16_MIN
// saturates to 0x7fff exactly as Wasm requires (unlike x86 PMULHRSW, which wraps
// to 0x8000 — the very reason the relaxed variant exists). No software fixup for
// the overflow lane is needed; the earlier CMEQ/AND/ANDN/ORR dance was redundant.
func (f *zT1Body) i16x8Q15mulrSatS(r *wasm.Reader) error {
	return f.v128Bin(r, func(dst, s1, s2 Reg) { f.a.NeonSqrdmulhH(dst, s1, s2) })
}

// v128BinNot lowers `ne` = not(eq): the compare op, then a full-width NOT.
func (f *zT1Body) v128BinNot(r *wasm.Reader, op func(dst, s1, s2 Reg)) error {
	if buildfeatures.SIMD != 0 && f.opt(optV128DirectResults) {
		f.v128BinDirect(op, false, true)
		return nil
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	op(xa, xa, xb)
	f.releaseF(xb)
	f.a.NeonNot16b(xa, xa)
	f.pushVReg(xa)
	return nil
}

func (f *zT1Body) v128SignedCmp(r *wasm.Reader, op func(dst, s1, s2 Reg), swap, invert bool) error {
	if buildfeatures.SIMD != 0 && f.opt(optV128DirectResults) {
		f.v128BinDirect(op, swap, invert)
		return nil
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	if swap {
		op(xa, xb, xa)
	} else {
		op(xa, xa, xb)
	}
	f.releaseF(xb)
	if invert {
		f.a.NeonNot16b(xa, xa)
	}
	f.pushVReg(xa)
	return nil
}

func (f *zT1Body) v128UnsignedCmp(r *wasm.Reader, op func(dst, s1, s2 Reg), swap bool) error {
	if buildfeatures.SIMD != 0 && f.opt(optV128DirectResults) {
		f.v128BinDirect(op, swap, false)
		return nil
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	if swap {
		op(xa, xb, xa)
	} else {
		op(xa, xa, xb)
	}
	f.releaseF(xb)
	f.pushVReg(xa)
	return nil
}

func (f *zT1Body) i64x2SignedCmp(r *wasm.Reader, cc Cond) error {
	var op func(dst, s1, s2 Reg)
	var swap bool
	switch cc {
	case condL:
		op, swap = f.a.NeonCmgtD, true
	case condG:
		op, swap = f.a.NeonCmgtD, false
	case condLE:
		op, swap = f.a.NeonCmgeD, true
	case condGE:
		op, swap = f.a.NeonCmgeD, false
	default:
		panic("arm64: unsupported i64x2 signed compare")
	}
	if buildfeatures.SIMD != 0 && f.opt(optV128DirectResults) {
		f.v128BinDirect(op, swap, false)
		return nil
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	if swap {
		op(xa, xb, xa)
	} else {
		op(xa, xa, xb)
	}
	f.fpinned = f.fpinned.remove(xb)
	f.releaseF(xb)
	f.pushVReg(xa)
	return nil
}

// Float-compare predicates. On arm64 NeonFcmp maps ordered comparisons to the
// FCMEQ/FCMGT/FCMGE family (plus operand swap for lt/le). NaN lanes compare
// false for ordered predicates; ne is implemented as inverted eq so unordered
// lanes become true.
const (
	vfcmpEqOQ  = 0x00 // ordered, quiet: false for NaN lanes
	vfcmpNeqUQ = 0x04 // unordered or not-equal, quiet: true for NaN lanes
	vfcmpLtOQ  = 0x11 // ordered, quiet
	vfcmpLeOQ  = 0x12 // ordered, quiet
	vfcmpGeOQ  = 0x1d // ordered, quiet
	vfcmpGtOQ  = 0x1e // ordered, quiet
)

func (f *zT1Body) v128FCmp(r *wasm.Reader, f64 bool, pred byte) error {
	if pred == vfcmpNeqUQ {
		return f.v128BinNot(r, func(dst, s1, s2 Reg) { f.a.NeonFcmp(dst, s1, s2, f64, vfcmpEqOQ) })
	}
	return f.v128Bin(r, func(dst, s1, s2 Reg) { f.a.NeonFcmp(dst, s1, s2, f64, pred) })
}

// v128Movemask extracts each byte lane's sign bit into the matching bit of an
// i32 result. After a packed shift, each 64-bit half contains eight one-bit
// bytes. Multiplication by this bit-gather constant moves those bits into the
// high byte, avoiding sixteen UMOV/shift/OR lane sequences.
func (f *zT1Body) v128MovemaskReg(x Reg) Reg {
	r := f.allocReg(0)
	hi := f.allocReg(maskOf(r))
	magic := f.allocReg(maskOf(r, hi))
	f.a.NeonUshrB(x, x, 7)
	f.a.FmovToGpr(r, x, true)
	f.a.NeonUmovD(hi, x, 1)
	f.a.MovImm64(magic, 0x0102040810204080)
	f.a.Mul64(r, r, magic)
	f.a.Mul64(hi, hi, magic)
	f.a.LsrImm(r, r, 56, false)
	f.a.LsrImm(hi, hi, 56, false)
	f.a.LslImm(hi, hi, 8, true)
	f.a.Orr32(r, r, hi)
	f.release(magic)
	f.release(hi)
	return r
}

func (f *zT1Body) v128Movemask() Reg {
	v := f.popValue()
	x := f.materializeV128(v)
	r := f.v128MovemaskReg(x)
	f.releaseF(x)
	return r
}

func (f *zT1Body) v128AnyTrue() {
	v := f.popValue()
	x := f.materializeV128(v)
	f.a.NeonUmaxvB(x, x)
	r := f.allocReg(0)
	f.a.NeonUmovB(r, x, 0)
	f.releaseF(x)
	f.a.CmpImm32(r, 0)
	f.a.Cset32(r, condNE)
	f.pushReg(r, mtI32)
}

// tryV128AndAnyTrue selects the exact adjacent `(a & b) != 0` sequence. The
// reduction reuses an owned operand where possible and never exposes the
// intermediate vector to the operand stack.
func matchNextSIMDOp(r *wasm.Reader, want uint32) bool {
	save := r.Offset()
	prefix, err := r.Byte()
	if err != nil || prefix != 0xfd {
		_ = r.JumpTo(save)
		return false
	}
	sub, err := r.U32()
	if err != nil || sub != want {
		_ = r.JumpTo(save)
		return false
	}
	return true
}

func (f *zT1Body) tryV128AndAnyTrue(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) || !matchNextSIMDOp(r, 83) {
		return false
	}
	b := f.popValue()
	a := f.popValue()
	sa, oa := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(sa)
	sb, ob := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(sa)
	resultVec := sa
	if !oa {
		if ob {
			resultVec = sb
		} else {
			resultVec = f.allocFReg(maskOf(sa, sb))
		}
	}
	f.a.NeonAnd16b(resultVec, sa, sb)
	f.a.NeonUmaxvB(resultVec, resultVec)
	result := f.allocReg(0)
	f.a.NeonUmovB(result, resultVec, 0)
	f.a.CmpImm32(result, 0)
	f.a.Cset32(result, condNE)
	if oa && resultVec != sa {
		f.releaseF(sa)
	}
	if ob && resultVec != sb {
		f.releaseF(sb)
	}
	if resultVec != sa && resultVec != sb {
		f.releaseF(resultVec)
	} else if resultVec == sa && oa {
		f.releaseF(sa)
	} else if resultVec == sb && ob {
		f.releaseF(sb)
	}
	f.pushReg(result, mtI32)
	f.stats.peep("simd-and-anytrue")
	return true
}

// tryV128NotAnd selects `a & ~b` from adjacent v128.not + v128.and and lowers
// it to NEON BIC. Sources may alias the chosen destination: the three-register
// instruction reads both before writing it.
func (f *zT1Body) tryV128NotAnd(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) || !matchNextSIMDOp(r, 78) {
		return false
	}
	b := f.popValue()
	a := f.popValue()
	sa, oa := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(sa)
	sb, ob := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(sa)
	dst := sa
	if !oa {
		if ob {
			dst = sb
		} else {
			dst = f.allocFReg(maskOf(sa, sb))
		}
	}
	f.a.NeonAndn16b(dst, sa, sb)
	if oa && dst != sa {
		f.releaseF(sa)
	}
	if ob && dst != sb {
		f.releaseF(sb)
	}
	f.pushVReg(dst)
	f.stats.peep("simd-not-and")
	return true
}

func (f *zT1Body) v128AllTrue(cmpEqZero func(dst, s1, s2 Reg)) {
	v := f.popValue()
	x := f.materializeV128(v)
	z := f.allocFReg(maskOf(x))
	f.a.NeonEor16b(z, z, z)
	cmpEqZero(x, x, z) // lanes are all-ones only where the original lane was zero.
	f.releaseF(z)
	f.a.NeonUmaxvB(x, x)
	r := f.allocReg(0)
	f.a.NeonUmovB(r, x, 0)
	f.releaseF(x)
	f.a.CmpImm32(r, 0)
	f.a.Cset32(r, condE)
	f.pushReg(r, mtI32)
}

// v128AllTrueMin lowers all_true for the 8/16/32-bit lane widths that UMINV
// supports: every lane is non-zero iff the unsigned horizontal minimum lane is
// non-zero. This is a single reduce + move + test, replacing the
// zero-compare + EOR + UMAXV sequence.
func (f *zT1Body) v128AllTrueMin(uminv func(dst, src Reg)) {
	v := f.popValue()
	x := f.materializeV128(v)
	uminv(x, x) // low lane holds the min; the reduction zeroes the upper bits.
	r := f.allocReg(0)
	f.a.FmovToGpr(r, x, false)
	f.releaseF(x)
	f.a.CmpImm32(r, 0)
	f.a.Cset32(r, condNE)
	f.pushReg(r, mtI32)
}

func (f *zT1Body) i8x16AllTrue() { f.v128AllTrueMin(f.a.NeonUminvB) }

func (f *zT1Body) i16x8AllTrue() { f.v128AllTrueMin(f.a.NeonUminvH) }

func (f *zT1Body) i32x4AllTrue() { f.v128AllTrueMin(f.a.NeonUminvS) }

// i64x2AllTrue reports whether both 64-bit lanes are non-zero. UMINV.2d does not
// exist, so it compares each lane to zero (CMEQ.2d gives an all-ones lane exactly
// where the source lane was zero), then folds the two 64-bit lanes into a GPR and
// tests for zero. Unlike the generic v128AllTrue (CMEQ + UMAXV.16b + UMOV.B), this
// uses a single cross-lane extract (UMOV lane 1) plus an FMOV of lane 0 — the
// NEON cross-lane reduction port, not raw instruction count, is the M4 bottleneck
// for this loop, and halving the cross-lane ops brings it to parity.
func (f *zT1Body) i64x2AllTrue() {
	v := f.popValue()
	x := f.materializeV128(v)
	r := f.allocReg(0)
	hi := f.allocReg(maskOf(r))
	f.a.FmovToGpr(r, x, true) // lane 0 → r
	f.a.NeonUmovD(hi, x, 1)   // lane 1 → hi
	f.releaseF(x)
	// all_true iff both lanes non-zero. The two lane tests are kept independent
	// (parallel CMP/CSET, then AND) rather than fused via CCMP: on M4 the two
	// extractions already sit on the critical path, and a CCMP chain would only
	// serialize the second compare behind the first.
	f.a.CmpImm64(r, 0)
	f.a.Cset32(r, condNE)
	f.a.CmpImm64(hi, 0)
	f.a.Cset32(hi, condNE)
	f.a.And32(r, r, hi)
	f.release(hi)
	f.pushReg(r, mtI32)
}

func (f *zT1Body) i8x16Bitmask() {
	r := f.v128Movemask()
	f.pushReg(r, mtI32)
}

// tryI8x16BitmaskNonZero selects the exact adjacent
// `i8x16.bitmask; i32.const 0; i32.ne` sequence. A full movemask is unnecessary
// when only its zero-ness is observed: shifting each byte's sign bit into bit 0
// and reducing with UMAXV produces the final 0/1 boolean directly.
func (f *zT1Body) tryI8x16BitmaskNonZero(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) {
		return false
	}
	save := r.Offset()
	op, err := r.Byte()
	if err != nil || op != 0x41 { // i32.const
		_ = r.JumpTo(save)
		return false
	}
	zero, err := r.I32()
	if err != nil || zero != 0 {
		_ = r.JumpTo(save)
		return false
	}
	op, err = r.Byte()
	if err != nil || op != 0x47 { // i32.ne
		_ = r.JumpTo(save)
		return false
	}

	v := f.popValue()
	src, owned := f.operandRegV128(v)
	x := src
	if !owned {
		x = f.allocFReg(maskOf(src))
	}
	f.a.NeonUshrB(x, src, 7)
	f.a.NeonUmaxvB(x, x)
	result := f.allocReg(0)
	f.a.NeonUmovB(result, x, 0)
	f.releaseF(x)
	f.pushReg(result, mtI32)
	f.stats.peep("simd-bitmask-nonzero")
	return true
}

// tryI8x16BitmaskPopcnt selects `i8x16.bitmask; i32.popcnt`. The population
// count is the number of byte lanes with their sign bit set, so shift those
// bits to 0/1 and sum all sixteen lanes directly instead of materializing a
// scalar bitmask only to feed it back through the scalar popcnt sequence.
func (f *zT1Body) tryI8x16BitmaskPopcnt(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) {
		return false
	}
	save := r.Offset()
	op, err := r.Byte()
	if err != nil || op != 0x69 { // i32.popcnt
		_ = r.JumpTo(save)
		return false
	}

	v := f.popValue()
	src, owned := f.operandRegV128(v)
	x := src
	if !owned {
		x = f.allocFReg(maskOf(src))
	}
	f.a.NeonUshrB(x, src, 7)
	f.a.NeonAddvB(x, x)
	result := f.allocReg(0)
	f.a.NeonUmovB(result, x, 0)
	f.releaseF(x)
	f.pushReg(result, mtI32)
	f.stats.peep("simd-bitmask-popcnt")
	return true
}

// v128MaskReg materializes a 128-bit constant into a fresh V register without
// clobbering the caller's live operand(s) named in avoid.
func (f *zT1Body) v128MaskReg(lo, hi uint64, avoid regMask) Reg {
	m := f.allocFReg(avoid)
	t := f.allocReg(0)
	f.a.MovImm64(t, lo)
	f.a.FmovFromGpr(m, t, true) // FMOV Dn,Xt zeroes the high 64 bits.
	f.a.MovImm64(t, hi)
	f.a.NeonInsD(m, t, 1)
	f.release(t)
	return m
}

// bitmaskAddv lowers bitmask for the 16/32-bit lane widths. A signed shift by
// (laneBits-1) broadcasts each lane's sign bit to an all-ones/zero lane, ANDing
// with a per-lane power-of-two weight leaves a distinct bit per set lane, and a
// horizontal ADDV sums those disjoint bits into the packed mask.
func (f *zT1Body) bitmaskAddv(lo, hi uint64, sshr func(dst, n Reg, shift uint8), shift uint8, addv func(dst, src Reg)) {
	v := f.popValue()
	x := f.materializeV128(v)
	mask := f.v128MaskReg(lo, hi, maskOf(x))
	sshr(x, x, shift)
	f.a.NeonAnd16b(x, x, mask)
	f.releaseF(mask)
	addv(x, x)
	r := f.allocReg(0)
	f.a.FmovToGpr(r, x, false)
	f.releaseF(x)
	f.pushReg(r, mtI32)
}

func (f *zT1Body) i16x8Bitmask() {
	// Per-lane weights {1,2,4,8,16,32,64,128} as eight i16 lanes.
	f.bitmaskAddv(0x0008000400020001, 0x0080004000200010, f.a.NeonSshrH, 15, f.a.NeonAddvH)
}

func (f *zT1Body) i32x4Bitmask() {
	// Per-lane weights {1,2,4,8} as four i32 lanes.
	f.bitmaskAddv(0x0000000200000001, 0x0000000800000004, f.a.NeonSshrS, 31, f.a.NeonAddvS)
}

func (f *zT1Body) i64x2Bitmask() {
	// Only two lanes: shift each sign bit down to bit 0, then place lane 1 at bit 1.
	v := f.popValue()
	x := f.materializeV128(v)
	f.a.NeonUshrD(x, x, 63) // each 64-bit lane -> 0 or 1
	r := f.allocReg(0)
	hi := f.allocReg(maskOf(r))
	f.a.FmovToGpr(r, x, true) // lane 0 -> bit 0
	f.a.NeonUmovD(hi, x, 1)   // lane 1 -> 0/1
	f.releaseF(x)
	f.a.LslImm(hi, hi, 1, true) // -> bit 1
	f.a.Orr32(r, r, hi)
	f.release(hi)
	f.pushReg(r, mtI32)
}

func (f *zT1Body) v128SplatScalar(r Reg, size int) Reg {
	x := f.allocFReg(0)
	switch size {
	case 1:
		f.a.NeonDupGprB(x, r)
	case 2:
		f.a.NeonDupGprH(x, r)
	case 4:
		f.a.NeonDupGprS(x, r)
	case 8:
		f.a.NeonDupGprD(x, r)
	default:
		panic("arm64: invalid scalar splat width")
	}
	return x
}

func (f *zT1Body) v128Splat(kind uint32) {
	s := f.popValue()
	switch kind {
	case 15: // i8x16.splat
		if s.st.kind == stConst {
			x := f.allocFReg(0)
			f.a.NeonMoviB(x, uint8(s.st.cval))
			f.pushVReg(x)
			return
		}
		r, owned := f.materializeRead(s)
		x := f.v128SplatScalar(r, 1)
		if owned {
			f.release(r)
		}
		f.pushVReg(x)
	case 16: // i16x8.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 2)
		f.release(r)
		f.pushVReg(x)
	case 17: // i32x4.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 4)
		f.release(r)
		f.pushVReg(x)
	case 18: // i64x2.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 8)
		f.release(r)
		f.pushVReg(x)
	case 19: // f32x4.splat
		x := f.materializeF(s)
		f.a.NeonDupS(x, x)
		f.pushVReg(x)
	case 20: // f64x2.splat
		x := f.materializeF(s)
		f.a.NeonDupD(x, x)
		f.pushVReg(x)
	}
}

func (f *zT1Body) v128ExtractLane(kind uint32, lane byte) {
	v := f.popValue()
	x := f.materializeV128(v)
	switch kind {
	case 21, 22: // i8x16.extract_lane_s/u
		r := f.allocReg(0)
		f.a.NeonUmovB(r, x, lane)
		if kind == 21 {
			f.a.Sxtb(r, r, false)
		}
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 24, 25: // i16x8.extract_lane_s/u
		r := f.allocReg(0)
		f.a.NeonUmovH(r, x, lane)
		if kind == 24 {
			f.a.Sxth(r, r, false)
		}
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 27: // i32x4.extract_lane
		r := f.allocReg(0)
		f.a.NeonUmovS(r, x, lane)
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 29: // i64x2.extract_lane
		r := f.allocReg(0)
		f.a.NeonUmovD(r, x, lane)
		f.releaseF(x)
		f.pushReg(r, mtI64)
	case 31: // f32x4.extract_lane
		if lane != 0 {
			f.a.NeonDupLaneS(x, x, lane)
		}
		f.pushFReg(x, mtF32)
	case 33: // f64x2.extract_lane
		if lane != 0 {
			f.a.NeonDupLaneD(x, x, lane)
		}
		f.pushFReg(x, mtF64)
	}
}

func (f *zT1Body) v128ReplaceLane(kind uint32, lane byte) {
	s := f.popValue()
	v := f.popValue()
	x := f.materializeV128(v)
	switch kind {
	case 23: // i8x16.replace_lane
		r := f.materialize(s)
		f.a.NeonInsB(x, r, lane)
		f.release(r)
	case 26: // i16x8.replace_lane
		r := f.materialize(s)
		f.a.NeonInsH(x, r, lane)
		f.release(r)
	case 28: // i32x4.replace_lane
		r := f.materialize(s)
		f.a.NeonInsS(x, r, lane)
		f.release(r)
	case 30: // i64x2.replace_lane
		r := f.materialize(s)
		f.a.NeonInsD(x, r, lane)
		f.release(r)
	case 32: // f32x4.replace_lane
		f.fpinned = f.fpinned.add(x)
		sx := f.materializeF(s)
		f.fpinned = f.fpinned.remove(x)
		f.a.NeonInsLaneS(x, lane, sx)
		f.releaseF(sx)
	case 34: // f64x2.replace_lane
		f.fpinned = f.fpinned.add(x)
		sx := f.materializeF(s)
		f.fpinned = f.fpinned.remove(x)
		f.a.NeonInsLaneD(x, lane, sx)
		f.releaseF(sx)
	}
	f.pushVReg(x)
}

func (f *zT1Body) v128Load(r *wasm.Reader) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	if handled, err := f.trySIMDLoadExtract(r, memoryIndex, off); handled || err != nil {
		return err
	}

	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, 16)
	x := f.allocFReg(0)
	f.a.LdrQIdx(x, base, ea, disp)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	f.pushVReg(x)
	return nil
}

func (f *zT1Body) v128LoadExtend(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, 8)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, 8, false, true)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	x := f.allocFReg(0)
	f.a.FmovFromGpr(x, t, true)
	f.release(t)

	switch sub {
	case 1: // v128.load8x8_s
		f.a.NeonSxtlHfromB(x, x)
	case 2: // v128.load8x8_u
		f.a.NeonUxtlHfromB(x, x)
	case 3: // v128.load16x4_s
		f.a.NeonSxtlSfromH(x, x)
	case 4: // v128.load16x4_u
		f.a.NeonUxtlSfromH(x, x)
	case 5: // v128.load32x2_s
		f.a.NeonSxtlDfromS(x, x)
	case 6: // v128.load32x2_u
		f.a.NeonUxtlDfromS(x, x)
	default:
		panic("arm64: invalid SIMD load-extend opcode")
	}
	f.pushVReg(x)
	return nil
}

func simdLoadSplatSize(sub uint32) int {
	switch sub {
	case 7:
		return 1
	case 8:
		return 2
	case 9:
		return 4
	case 10:
		return 8
	}
	panic("arm64: invalid SIMD load-splat opcode")
}

func (f *zT1Body) v128LoadSplat(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := simdLoadSplatSize(sub)
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	x := f.v128SplatScalar(t, size)
	f.release(t)
	f.pushVReg(x)
	return nil
}

func simdLoadZeroSize(sub uint32) int {
	switch sub {
	case 92:
		return 4
	case 93:
		return 8
	}
	panic("arm64: invalid SIMD load-zero opcode")
}

func (f *zT1Body) v128LoadZero(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := simdLoadZeroSize(sub)
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	x := f.allocFReg(0)
	f.a.FmovFromGpr(x, t, size == 8) // FMOV S/D zeroes the rest of the vector.
	f.release(t)
	f.pushVReg(x)
	return nil
}

func (f *zT1Body) v128Store(r *wasm.Reader) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	addrLocal, addrOK := localAddressKey(f.s.back())
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
	}
	load, reuseAddress := f.inspectSIMDStoreLoadAddress(r, memoryIndex, off)
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, 16)
	f.pinned = f.pinned.add(ea)
	if !f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, 16)
	}
	f.a.StrQIdx(base, ea, x, disp)
	f.fpinned = f.fpinned.remove(x)
	f.releaseF(x)
	var loadErr error
	if reuseAddress {
		loadErr = f.emitSIMDStoreLoadAddress(r, load, base, ea, disp)
	}
	f.pinned = f.pinned.remove(ea)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	return loadErr
}

func simdLaneMemSize(sub uint32) int {
	switch sub {
	case 84, 88:
		return 1
	case 85, 89:
		return 2
	case 86, 90:
		return 4
	case 87, 91:
		return 8
	}
	panic("arm64: invalid SIMD lane memory opcode")
}

func (f *zT1Body) v128LoadLane(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	lane, err := r.Byte()
	if err != nil {
		return err
	}
	size := simdLaneMemSize(sub)

	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	f.fpinned = f.fpinned.remove(x)
	switch size {
	case 1:
		f.a.NeonInsB(x, t, lane)
	case 2:
		f.a.NeonInsH(x, t, lane)
	case 4:
		f.a.NeonInsS(x, t, lane)
	case 8:
		f.a.NeonInsD(x, t, lane)
	}
	f.release(t)
	f.pushVReg(x)
	return nil
}

func (f *zT1Body) v128StoreLane(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	lane, err := r.Byte()
	if err != nil {
		return err
	}
	size := simdLaneMemSize(sub)

	f.materializePendingTraps()
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	addrLocal, addrOK := localAddressKey(f.s.back())
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
	}
	base, ea, releaseBase, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, size)
	f.pinned = f.pinned.add(ea)
	if !f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, size)
	}
	t := f.allocReg(maskOf(base, ea))
	switch size {
	case 1:
		f.a.NeonUmovB(t, x, lane)
	case 2:
		f.a.NeonUmovH(t, x, lane)
	case 4:
		f.a.NeonUmovS(t, x, lane)
	case 8:
		f.a.NeonUmovD(t, x, lane)
	}
	f.a.StoreIdx(base, ea, t, disp, size)
	f.release(t)
	f.pinned = f.pinned.remove(ea)
	f.fpinned = f.fpinned.remove(x)
	if releaseBase {
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
	f.releaseF(x)
	return nil
}

func (f *zT1Body) emitFD(r *wasm.Reader) error {
	sub, err := r.U32()
	if err != nil {
		return err
	}
	if sub >= 256 && buildfeatures.RelaxedSIMD == 0 {
		return fmt.Errorf("relaxed-simd is disabled in this build")
	}
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	defer func() { f.spillFloor = oldFloor }()
	if sub < uint32(len(simdRecipes)) {
		if recipe := simdRecipes[sub]; recipe != 0 {
			return f.emitSIMDRecipe(r, recipe)
		}
	}
	switch sub {
	case 0: // v128.load
		return f.v128Load(r)
	case 1, 2, 3, 4, 5, 6: // v128.load{8x8,16x4,32x2}_{s,u}
		return f.v128LoadExtend(r, sub)
	case 7, 8, 9, 10: // v128.load{8,16,32,64}_splat
		return f.v128LoadSplat(r, sub)
	case 11: // v128.store
		return f.v128Store(r)
	case 92, 93: // v128.load{32,64}_zero
		return f.v128LoadZero(r, sub)
	case 84, 85, 86, 87: // v128.load{8,16,32,64}_lane
		return f.v128LoadLane(r, sub)
	case 88, 89, 90, 91: // v128.store{8,16,32,64}_lane
		return f.v128StoreLane(r, sub)
	case 12: // v128.const
		var b [16]byte
		for i := range b {
			v, err := r.Byte()
			if err != nil {
				return err
			}
			b[i] = v
		}
		f.v128Const(binary.LittleEndian.Uint64(b[0:8]), binary.LittleEndian.Uint64(b[8:16]))
	case 13: // i8x16.shuffle
		var lanes [16]byte
		for i := range lanes {
			lane, err := r.Byte()
			if err != nil {
				return err
			}
			if lane >= 32 {
				return fmt.Errorf("arm64: invalid i8x16.shuffle lane %d", lane)
			}
			lanes[i] = lane
		}
		return f.i8x16Shuffle(r, lanes)
	case 14: // i8x16.swizzle
		f.i8x16Swizzle()
	case 261: // f32x4.relaxed_madd: deterministic FMUL + FADD choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(false, false)
	case 262: // f32x4.relaxed_nmadd: deterministic FMUL then subtract from addend.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(false, true)
	case 263: // f64x2.relaxed_madd: deterministic FMUL + FADD choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(true, false)
	case 264: // f64x2.relaxed_nmadd: deterministic FMUL then subtract from addend.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(true, true)
	case 265, 266, 267, 268: // relaxed_laneselect: deterministic bitselect choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bitselect()
	case 274: // i16x8.relaxed_dot_i8x16_i7x16_s: deterministic signed scalar dot with i16 saturation.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.i16x8RelaxedDotI8x16I7x16S()
	case 275: // i32x4.relaxed_dot_i8x16_i7x16_add_s: deterministic signed scalar dot-add.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.i32x4RelaxedDotI8x16I7x16AddS()
	case 15, 16, 17, 18, 19, 20: // splat
		if reduced, err := f.tryReduceSplatLanes(r, sub); reduced || err != nil {
			return err
		}
		f.v128Splat(sub)
	case 21, 22, 24, 25, 27, 29, 31, 33: // extract_lane
		lane, err := r.Byte()
		if err != nil {
			return err
		}
		f.v128ExtractLane(sub, lane)
	case 23, 26, 28, 30, 32, 34: // replace_lane
		lane, err := r.Byte()
		if err != nil {
			return err
		}
		f.v128ReplaceLane(sub, lane)
	case 65: // f32x4.eq
		return f.v128FCmp(r, false, vfcmpEqOQ)
	case 66: // f32x4.ne
		return f.v128FCmp(r, false, vfcmpNeqUQ)
	case 67: // f32x4.lt
		return f.v128FCmp(r, false, vfcmpLtOQ)
	case 68: // f32x4.gt
		return f.v128FCmp(r, false, vfcmpGtOQ)
	case 69: // f32x4.le
		return f.v128FCmp(r, false, vfcmpLeOQ)
	case 70: // f32x4.ge
		return f.v128FCmp(r, false, vfcmpGeOQ)
	case 71: // f64x2.eq
		return f.v128FCmp(r, true, vfcmpEqOQ)
	case 72: // f64x2.ne
		return f.v128FCmp(r, true, vfcmpNeqUQ)
	case 73: // f64x2.lt
		return f.v128FCmp(r, true, vfcmpLtOQ)
	case 74: // f64x2.gt
		return f.v128FCmp(r, true, vfcmpGtOQ)
	case 75: // f64x2.le
		return f.v128FCmp(r, true, vfcmpLeOQ)
	case 76: // f64x2.ge
		return f.v128FCmp(r, true, vfcmpGeOQ)
	case 101: // i8x16.narrow_i16x8_s
		return f.v128NarrowI16x8ToI8x16(r, true)
	case 102: // i8x16.narrow_i16x8_u
		return f.v128NarrowI16x8ToI8x16(r, false)
	case 107: // i8x16.shl
		return f.i8x16Shift(r, f.a.NeonUshlB, f.a.NeonShlB, false)
	case 108: // i8x16.shr_s
		return f.i8x16Shift(r, f.a.NeonSshrvB, f.a.NeonSshrB, true)
	case 109: // i8x16.shr_u
		return f.i8x16Shift(r, f.a.NeonUshrvB, f.a.NeonUshrB, true)
	case 130: // i16x8.q15mulr_sat_s
		return f.i16x8Q15mulrSatS(r)
	case 133: // i16x8.narrow_i32x4_s
		return f.v128NarrowI32x4ToI16x8(r, true)
	case 134: // i16x8.narrow_i32x4_u
		return f.v128NarrowI32x4ToI16x8(r, false)
	case 139: // i16x8.shl
		return f.i16x8Shift(r, f.a.NeonUshlH, f.a.NeonShlH, false)
	case 140: // i16x8.shr_s
		return f.i16x8Shift(r, f.a.NeonSshrvH, f.a.NeonSshrH, true)
	case 141: // i16x8.shr_u
		return f.i16x8Shift(r, f.a.NeonUshrvH, f.a.NeonUshrH, true)
	case 171: // i32x4.shl
		return f.i32x4Shift(r, f.a.NeonUshlS, f.a.NeonShlS, false, false)
	case 172: // i32x4.shr_s
		return f.i32x4Shift(r, f.a.NeonSshrvS, f.a.NeonSshrS, true, false)
	case 173: // i32x4.shr_u
		return f.i32x4Shift(r, f.a.NeonUshrvS, f.a.NeonUshrS, true, true)
	case 203: // i64x2.shl
		return f.i64x2Shift(r, f.a.NeonUshlD, f.a.NeonShlD, false)
	case 204: // i64x2.shr_s
		return f.i64x2Shift(r, f.a.NeonSshrvD, f.a.NeonSshrD, true)
	case 205: // i64x2.shr_u
		return f.i64x2Shift(r, f.a.NeonUshrvD, f.a.NeonUshrD, true)
	case 186: // i32x4.dot_i16x8_s
		return f.i32x4DotI16x8S(r)
	case 213: // i64x2.mul
		return f.i64x2Mul(r)
	case 220: // i64x2.extmul_low_i32x4_s
		f.i64x2ExtmulI32x4(true, false)
	case 221: // i64x2.extmul_high_i32x4_s
		f.i64x2ExtmulI32x4(true, true)
	case 222: // i64x2.extmul_low_i32x4_u
		f.i64x2ExtmulI32x4(false, false)
	case 223: // i64x2.extmul_high_i32x4_u
		f.i64x2ExtmulI32x4(false, true)
	case 216: // i64x2.lt_s
		return f.i64x2SignedCmp(r, condL)
	case 217: // i64x2.gt_s
		return f.i64x2SignedCmp(r, condG)
	case 218: // i64x2.le_s
		return f.i64x2SignedCmp(r, condLE)
	case 219: // i64x2.ge_s
		return f.i64x2SignedCmp(r, condGE)
	case 232: // f32x4.min
		return f.v128FloatMinMax(r, false, false)
	case 233: // f32x4.max
		return f.v128FloatMinMax(r, false, true)
	case 234: // f32x4.pmin: deterministic pseudo-min with first operand winning equal/NaN-second lanes.
		return f.v128FloatPMinMax(r, false, false)
	case 235: // f32x4.pmax: deterministic pseudo-max with first operand winning equal/NaN-second lanes.
		return f.v128FloatPMinMax(r, false, true)
	case 244: // f64x2.min
		return f.v128FloatMinMax(r, true, false)
	case 245: // f64x2.max
		return f.v128FloatMinMax(r, true, true)
	case 246: // f64x2.pmin: deterministic pseudo-min with first operand winning equal/NaN-second lanes.
		return f.v128FloatPMinMax(r, true, false)
	case 247: // f64x2.pmax: deterministic pseudo-max with first operand winning equal/NaN-second lanes.
		return f.v128FloatPMinMax(r, true, true)
	case 83: // v128.any_true
		f.v128AnyTrue()
	case 99: // i8x16.all_true
		f.i8x16AllTrue()
	case 100: // i8x16.bitmask
		if f.tryI8x16BitmaskPopcnt(r) {
			break
		}
		if f.tryI8x16BitmaskNonZero(r) {
			break
		}
		f.i8x16Bitmask()
	case 131: // i16x8.all_true
		f.i16x8AllTrue()
	case 132: // i16x8.bitmask
		f.i16x8Bitmask()
	case 163: // i32x4.all_true
		f.i32x4AllTrue()
	case 164: // i32x4.bitmask
		f.i32x4Bitmask()
	case 195: // i64x2.all_true
		f.i64x2AllTrue()
	case 196: // i64x2.bitmask
		f.i64x2Bitmask()
	case 77: // v128.not
		if f.tryV128NotAnd(r) {
			break
		}
		return f.v128UnaryNot(r)
	case 78: // v128.and
		if f.tryV128AndAnyTrue(r) {
			break
		}
		return f.v128Bin(r, f.a.NeonAnd16b)
	case 82: // v128.bitselect: (a & mask) | (b & ~mask)
		f.v128Bitselect()
	default:
		return fmt.Errorf("arm64: unsupported 0xFD opcode %d", sub)
	}
	return nil
}

// SIMD recipes hold register-free machine words. The first word uses its unused
// destination field for mode flags. A conversion can emit a second word whose
// input is the destination of the first.
const (
	simdRecipeUnary   = 1
	simdRecipeBinary  = 2
	simdRecipeCompare = 4
	simdRecipeSwap    = 8
	simdRecipeInvert  = 16
)

var simdRecipes = [...]uint64{
	35:  0x6e208c00 | simdRecipeBinary,                                        // i8x16.eq
	36:  0x6e208c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeInvert, // i8x16.ne
	37:  0x4e203400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i8x16.lt_s
	38:  0x6e203400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i8x16.lt_u
	39:  0x4e203400 | simdRecipeBinary,                                        // i8x16.gt_s
	40:  0x6e203400 | simdRecipeBinary | simdRecipeCompare,                    // i8x16.gt_u
	41:  0x4e203c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i8x16.le_s
	42:  0x6e203c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i8x16.le_u
	43:  0x4e203c00 | simdRecipeBinary | simdRecipeCompare,                    // i8x16.ge_s
	44:  0x6e203c00 | simdRecipeBinary | simdRecipeCompare,                    // i8x16.ge_u
	45:  0x6e608c00 | simdRecipeBinary,                                        // i16x8.eq
	46:  0x6e608c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeInvert, // i16x8.ne
	47:  0x4e603400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i16x8.lt_s
	48:  0x6e603400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i16x8.lt_u
	49:  0x4e603400 | simdRecipeBinary,                                        // i16x8.gt_s
	50:  0x6e603400 | simdRecipeBinary | simdRecipeCompare,                    // i16x8.gt_u
	51:  0x4e603c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i16x8.le_s
	52:  0x6e603c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i16x8.le_u
	53:  0x4e603c00 | simdRecipeBinary | simdRecipeCompare,                    // i16x8.ge_s
	54:  0x6e603c00 | simdRecipeBinary | simdRecipeCompare,                    // i16x8.ge_u
	55:  0x6ea08c00 | simdRecipeBinary,                                        // i32x4.eq
	56:  0x6ea08c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeInvert, // i32x4.ne
	57:  0x4ea03400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i32x4.lt_s
	58:  0x6ea03400 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i32x4.lt_u
	59:  0x4ea03400 | simdRecipeBinary,                                        // i32x4.gt_s
	60:  0x6ea03400 | simdRecipeBinary | simdRecipeCompare,                    // i32x4.gt_u
	61:  0x4ea03c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i32x4.le_s
	62:  0x6ea03c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeSwap,   // i32x4.le_u
	63:  0x4ea03c00 | simdRecipeBinary | simdRecipeCompare,                    // i32x4.ge_s
	64:  0x6ea03c00 | simdRecipeBinary | simdRecipeCompare,                    // i32x4.ge_u
	79:  0x4e601c00 | simdRecipeBinary,                                        // v128.andnot (a &^ b)
	80:  0x4ea01c00 | simdRecipeBinary,                                        // v128.or
	81:  0x6e201c00 | simdRecipeBinary,                                        // v128.xor
	94:  0x0e616800 | simdRecipeUnary,                                         // f32x4.demote_f64x2_zero
	95:  0x0e617800 | simdRecipeUnary,                                         // f64x2.promote_low_f32x4
	96:  0x4e20b800 | simdRecipeUnary,                                         // i8x16.abs
	97:  0x6e20b800 | simdRecipeUnary,                                         // i8x16.neg
	98:  0x4e205800 | simdRecipeUnary,                                         // i8x16.popcnt
	103: 0x4ea18800 | simdRecipeUnary,                                         // f32x4.ceil
	104: 0x4e219800 | simdRecipeUnary,                                         // f32x4.floor
	105: 0x4ea19800 | simdRecipeUnary,                                         // f32x4.trunc
	106: 0x4e218800 | simdRecipeUnary,                                         // f32x4.nearest
	110: 0x4e208400 | simdRecipeBinary,                                        // i8x16.add
	111: 0x4e200c00 | simdRecipeBinary,                                        // i8x16.add_sat_s
	112: 0x6e200c00 | simdRecipeBinary,                                        // i8x16.add_sat_u
	113: 0x6e208400 | simdRecipeBinary,                                        // i8x16.sub
	114: 0x4e202c00 | simdRecipeBinary,                                        // i8x16.sub_sat_s
	115: 0x6e202c00 | simdRecipeBinary,                                        // i8x16.sub_sat_u
	116: 0x4ee18800 | simdRecipeUnary,                                         // f64x2.ceil
	117: 0x4e619800 | simdRecipeUnary,                                         // f64x2.floor
	118: 0x4e206c00 | simdRecipeBinary,                                        // i8x16.min_s
	119: 0x6e206c00 | simdRecipeBinary,                                        // i8x16.min_u
	120: 0x4e206400 | simdRecipeBinary,                                        // i8x16.max_s
	121: 0x6e206400 | simdRecipeBinary,                                        // i8x16.max_u
	122: 0x4ee19800 | simdRecipeUnary,                                         // f64x2.trunc
	123: 0x6e201400 | simdRecipeBinary,                                        // i8x16.avgr_u
	124: 0x4e202800 | simdRecipeUnary,                                         // i16x8.extadd_pairwise_i8x16_s
	125: 0x6e202800 | simdRecipeUnary,                                         // i16x8.extadd_pairwise_i8x16_u
	126: 0x4e602800 | simdRecipeUnary,                                         // i32x4.extadd_pairwise_i16x8_s
	127: 0x6e602800 | simdRecipeUnary,                                         // i32x4.extadd_pairwise_i16x8_u
	128: 0x4e60b800 | simdRecipeUnary,                                         // i16x8.abs
	129: 0x6e60b800 | simdRecipeUnary,                                         // i16x8.neg
	135: 0x0f08a400 | simdRecipeUnary,                                         // i16x8.extend_low_i8x16_s
	136: 0x4f08a400 | simdRecipeUnary,                                         // i16x8.extend_high_i8x16_s
	137: 0x2f08a400 | simdRecipeUnary,                                         // i16x8.extend_low_i8x16_u
	138: 0x6f08a400 | simdRecipeUnary,                                         // i16x8.extend_high_i8x16_u
	142: 0x4e608400 | simdRecipeBinary,                                        // i16x8.add
	143: 0x4e600c00 | simdRecipeBinary,                                        // i16x8.add_sat_s
	144: 0x6e600c00 | simdRecipeBinary,                                        // i16x8.add_sat_u
	145: 0x6e608400 | simdRecipeBinary,                                        // i16x8.sub
	146: 0x4e602c00 | simdRecipeBinary,                                        // i16x8.sub_sat_s
	147: 0x6e602c00 | simdRecipeBinary,                                        // i16x8.sub_sat_u
	148: 0x4e618800 | simdRecipeUnary,                                         // f64x2.nearest
	149: 0x4e609c00 | simdRecipeBinary,                                        // i16x8.mul
	150: 0x4e606c00 | simdRecipeBinary,                                        // i16x8.min_s
	151: 0x6e606c00 | simdRecipeBinary,                                        // i16x8.min_u
	152: 0x4e606400 | simdRecipeBinary,                                        // i16x8.max_s
	153: 0x6e606400 | simdRecipeBinary,                                        // i16x8.max_u
	155: 0x6e601400 | simdRecipeBinary,                                        // i16x8.avgr_u
	156: 0x0e20c000 | simdRecipeBinary,                                        // i16x8.extmul_low_i8x16_s
	157: 0x4e20c000 | simdRecipeBinary,                                        // i16x8.extmul_high_i8x16_s
	158: 0x2e20c000 | simdRecipeBinary,                                        // i16x8.extmul_low_i8x16_u
	159: 0x6e20c000 | simdRecipeBinary,                                        // i16x8.extmul_high_i8x16_u
	160: 0x4ea0b800 | simdRecipeUnary,                                         // i32x4.abs
	161: 0x6ea0b800 | simdRecipeUnary,                                         // i32x4.neg
	167: 0x0f10a400 | simdRecipeUnary,                                         // i32x4.extend_low_i16x8_s
	168: 0x4f10a400 | simdRecipeUnary,                                         // i32x4.extend_high_i16x8_s
	169: 0x2f10a400 | simdRecipeUnary,                                         // i32x4.extend_low_i16x8_u
	170: 0x6f10a400 | simdRecipeUnary,                                         // i32x4.extend_high_i16x8_u
	174: 0x4ea08400 | simdRecipeBinary,                                        // i32x4.add
	177: 0x6ea08400 | simdRecipeBinary,                                        // i32x4.sub
	181: 0x4ea09c00 | simdRecipeBinary,                                        // i32x4.mul
	182: 0x4ea06c00 | simdRecipeBinary,                                        // i32x4.min_s
	183: 0x6ea06c00 | simdRecipeBinary,                                        // i32x4.min_u
	184: 0x4ea06400 | simdRecipeBinary,                                        // i32x4.max_s
	185: 0x6ea06400 | simdRecipeBinary,                                        // i32x4.max_u
	188: 0x0e60c000 | simdRecipeBinary,                                        // i32x4.extmul_low_i16x8_s
	189: 0x4e60c000 | simdRecipeBinary,                                        // i32x4.extmul_high_i16x8_s
	190: 0x2e60c000 | simdRecipeBinary,                                        // i32x4.extmul_low_i16x8_u
	191: 0x6e60c000 | simdRecipeBinary,                                        // i32x4.extmul_high_i16x8_u
	192: 0x4ee0b800 | simdRecipeUnary,                                         // i64x2.abs
	193: 0x6ee0b800 | simdRecipeUnary,                                         // i64x2.neg
	199: 0x0f20a400 | simdRecipeUnary,                                         // i64x2.extend_low_i32x4_s
	200: 0x4f20a400 | simdRecipeUnary,                                         // i64x2.extend_high_i32x4_s
	201: 0x2f20a400 | simdRecipeUnary,                                         // i64x2.extend_low_i32x4_u
	202: 0x6f20a400 | simdRecipeUnary,                                         // i64x2.extend_high_i32x4_u
	206: 0x4ee08400 | simdRecipeBinary,                                        // i64x2.add
	209: 0x6ee08400 | simdRecipeBinary,                                        // i64x2.sub
	214: 0x6ee08c00 | simdRecipeBinary,                                        // i64x2.eq
	215: 0x6ee08c00 | simdRecipeBinary | simdRecipeCompare | simdRecipeInvert, // i64x2.ne
	224: 0x4ea0f800 | simdRecipeUnary,                                         // f32x4.abs
	225: 0x6ea0f800 | simdRecipeUnary,                                         // f32x4.neg
	227: 0x6ea1f800 | simdRecipeUnary,                                         // f32x4.sqrt
	228: 0x4e20d400 | simdRecipeBinary,                                        // f32x4.add
	229: 0x4ea0d400 | simdRecipeBinary,                                        // f32x4.sub
	230: 0x6e20dc00 | simdRecipeBinary,                                        // f32x4.mul
	231: 0x6e20fc00 | simdRecipeBinary,                                        // f32x4.div
	236: 0x4ee0f800 | simdRecipeUnary,                                         // f64x2.abs
	237: 0x6ee0f800 | simdRecipeUnary,                                         // f64x2.neg
	239: 0x6ee1f800 | simdRecipeUnary,                                         // f64x2.sqrt
	240: 0x4e60d400 | simdRecipeBinary,                                        // f64x2.add
	241: 0x4ee0d400 | simdRecipeBinary,                                        // f64x2.sub
	242: 0x6e60dc00 | simdRecipeBinary,                                        // f64x2.mul
	243: 0x6e60fc00 | simdRecipeBinary,                                        // f64x2.div
	248: 0x4ea1b800 | simdRecipeUnary,                                         // i32x4.trunc_sat_f32x4_s
	249: 0x6ea1b800 | simdRecipeUnary,                                         // i32x4.trunc_sat_f32x4_u
	250: 0x4e21d800 | simdRecipeUnary,                                         // f32x4.convert_i32x4_s
	251: 0x6e21d800 | simdRecipeUnary,                                         // f32x4.convert_i32x4_u
	252: 0x4ee1b800 | simdRecipeUnary | 0x0ea14800<<32,                        // i32x4.trunc_sat_f64x2_s_zero
	253: 0x6ee1b800 | simdRecipeUnary | 0x2ea14800<<32,                        // i32x4.trunc_sat_f64x2_u_zero
	254: 0x0f20a400 | simdRecipeUnary | 0x4e61d800<<32,                        // f64x2.convert_low_i32x4_s
	255: 0x2f20a400 | simdRecipeUnary | 0x6e61d800<<32,                        // f64x2.convert_low_i32x4_u
	256: 0x4e000000 | simdRecipeBinary,                                        // i8x16.relaxed_swizzle: deterministic raw TBL semantics.
	257: 0x4ea1b800 | simdRecipeUnary,                                         // i32x4.relaxed_trunc_f32x4_s: conservative saturating choice.
	258: 0x6ea1b800 | simdRecipeUnary,                                         // i32x4.relaxed_trunc_f32x4_u: conservative saturating choice.
	259: 0x4ee1b800 | simdRecipeUnary | 0x0ea14800<<32,                        // i32x4.relaxed_trunc_f64x2_s_zero: conservative saturating choice.
	260: 0x6ee1b800 | simdRecipeUnary | 0x2ea14800<<32,                        // i32x4.relaxed_trunc_f64x2_u_zero: conservative saturating choice.
	269: 0x4ea0f400 | simdRecipeBinary,                                        // f32x4.relaxed_min: deterministic native FMIN choice.
	270: 0x4e20f400 | simdRecipeBinary,                                        // f32x4.relaxed_max: deterministic native FMAX choice.
	271: 0x4ee0f400 | simdRecipeBinary,                                        // f64x2.relaxed_min: deterministic native FMIN choice.
	272: 0x4e60f400 | simdRecipeBinary,                                        // f64x2.relaxed_max: deterministic native FMAX choice.
	273: 0x6e60b400 | simdRecipeBinary,                                        // i16x8.relaxed_q15mulr_s: deterministic raw SQRDMULH choice.
}

func (f *zT1Body) emitSIMDRecipe(r *wasm.Reader, recipe uint64) error {
	word := uint32(recipe) &^ 31
	if recipe&simdRecipeUnary != 0 {
		dst, src := f.v128UnaryResult()
		f.a.NeonRecipe(word, dst, src, 0)
		if follow := uint32(recipe >> 32); follow != 0 {
			f.a.NeonRecipe(follow, dst, dst, 0)
		}
		f.pushVReg(dst)
		return nil
	}
	emit := func(dst, lhs, rhs Reg) {
		f.a.NeonRecipe(word, dst, lhs, rhs)
	}
	if recipe&simdRecipeCompare != 0 {
		return f.v128SignedCmp(r, emit, recipe&simdRecipeSwap != 0, recipe&simdRecipeInvert != 0)
	}
	return f.v128Bin(r, emit)
}

func (f *zT1Body) andImm(reg Reg, imm int64, w bool) {
	var ok bool
	if w {
		ok = f.a.AndImm64(reg, reg, uint64(imm))
	} else {
		ok = f.a.AndImm32(reg, reg, uint32(imm))
	}
	if ok {
		return
	}
	t := f.allocReg(maskOf(reg))
	f.a.MovImm64(t, uint64(imm))
	f.aluRR(opAnd, reg, t, w)
	f.release(t)
}

var simdLoadExtractEnabled = true

func (f *zT1Body) trySIMDLoadExtract(r *wasm.Reader, memoryIndex uint32, off uint64) (bool, error) {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDLoadExtract)) {
		return false, nil
	}
	p, ok := shared.InspectSIMDLoadExtract(r)
	if !ok {
		return false, nil
	}
	if err := r.JumpTo(p.End); err != nil {
		return false, err
	}
	// Hardware guard faults on the narrowed lane cannot stand in for the original
	// vector span. Force the full access check before issuing the scalar read.
	guard := f.guardMode
	f.guardMode = false
	base, ea, baseOwned, eaOwned, _, disp := f.memAddrAt(memoryIndex, off, 16)
	f.guardMode = guard
	if p.Float {
		out := f.allocFReg(0)
		f.a.LdrFIdx(out, base, ea, disp+p.Offset, p.Size == 8)
		if baseOwned {
			f.release(base)
		}
		if eaOwned {
			f.release(ea)
		}
		typ := mtF32
		if p.Size == 8 {
			typ = mtF64
		}
		f.pushFReg(out, typ)
	} else {
		out := f.allocReg(maskOf(base).add(ea))
		f.a.LoadIdx(out, base, ea, disp+p.Offset, p.Size, p.Signed, p.Size == 8)
		if baseOwned {
			f.release(base)
		}
		if eaOwned {
			f.release(ea)
		}
		typ := mtI32
		if p.Size == 8 {
			typ = mtI64
		}
		f.pushReg(out, typ)
	}
	f.stats.peep("simd-load-extract")
	return true, nil
}

type splatLane struct {
	constant  byte
	extract   uint32
	lanes     byte
	vectorOps [4]uint32
	scalarOps [4]byte
}

var splatLanes = [...]splatLane{
	{0x41, 27, 4, [4]uint32{174, 177, 181}, [4]byte{0x6a, 0x6b, 0x6c}},            // i32x4
	{0x42, 29, 2, [4]uint32{206, 209, 213}, [4]byte{0x7c, 0x7d, 0x7e}},            // i64x2
	{0x43, 31, 4, [4]uint32{228, 229, 230, 231}, [4]byte{0x92, 0x93, 0x94, 0x95}}, // f32x4
	{0x44, 33, 2, [4]uint32{240, 241, 242, 243}, [4]byte{0xa0, 0xa1, 0xa2, 0xa3}}, // f64x2
}

// tryReduceSplatLanes keeps a splat and subsequent uniform-lane arithmetic
// scalar when only one lane is read. Only constants, local reads and scalar
// conversions feed new splats, and every vector operation is lane-wise.
func (f *zT1Body) tryReduceSplatLanes(r *wasm.Reader, splat uint32) (bool, error) {
	if !f.opt(optSIMDSuperopt) || splat < 17 || splat > 20 || len(f.customInstructions) != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false, nil
	}
	lane := splatLanes[splat-17]
	type operation struct {
		opcode byte
		imm    int
	}
	var operations [32]operation
	look := *r
	depth := 1 // the scalar operand of the initial splat is already on the stack
	n := 0
	for range 16 {
		op, err := look.Byte()
		if err != nil {
			return false, nil
		}
		if op == lane.constant || op == 0x20 {
			imm := look.Offset()
			if err := wasm.SkipInstructionImmediate(&look, op); err != nil {
				return false, nil
			}
			prefix, err := look.Byte()
			var conversion byte
			if op == 0x20 && len(f.intervalLast) != 0 {
				return false, nil
			}
			if err == nil && op == 0x20 &&
				(splat == 19 && (prefix >= 0xb2 && prefix <= 0xb6 || prefix == 0xbe) ||
					splat == 20 && (prefix >= 0xb7 && prefix <= 0xbb || prefix == 0xbf)) {
				conversion = prefix
				prefix, err = look.Byte()
			}
			if err != nil || prefix != 0xfd {
				return false, nil
			}
			sub, err := look.U32()
			if err != nil || sub != splat {
				return false, nil
			}
			operations[n] = operation{opcode: op, imm: imm}
			n++
			if conversion != 0 {
				operations[n] = operation{opcode: conversion}
				n++
			}
			depth++
			continue
		}
		if op != 0xfd {
			return false, nil
		}
		sub, err := look.U32()
		if err != nil {
			return false, nil
		}
		if sub == lane.extract {
			index, err := look.Byte()
			if err != nil || index >= lane.lanes || depth != 1 {
				return false, nil
			}
			for _, planned := range operations[:n] {
				arg := wasm.ReaderFrom(nil)
				if planned.imm != 0 {
					arg = *r
					if err := arg.JumpTo(planned.imm); err != nil {
						return true, err
					}
				}
				if err := f.emitPlain(&arg, planned.opcode); err != nil {
					return true, err
				}
			}
			*r = look
			f.stats.peep("scalar-splat-lane")
			return true, nil
		}
		if scalar := scalarSplatUnary(splat, sub); scalar != 0 && depth >= 1 {
			operations[n] = operation{opcode: scalar}
			n++
			continue
		}
		if depth >= 3 && n >= 2 && operations[n-1].opcode == lane.constant {
			switch {
			case (splat == 17 && sub == 267 || splat == 18 && sub == 268) && operations[n-2].opcode == lane.constant:
				mask := *r
				if err := mask.JumpTo(operations[n-1].imm); err != nil {
					return false, nil
				}
				var value int64
				if splat == 17 {
					var v int32
					v, err = mask.I32()
					value = int64(v)
				} else {
					value, err = mask.I64()
				}
				if err != nil || (value != 0 && value != -1) {
					return false, nil
				}
				second := operations[n-2]
				n -= 2
				if value == 0 {
					operations[n] = operation{opcode: 0x1a} // drop the first operand, preserving any trap
					operations[n+1] = second
					n += 2
				}
				depth -= 2
				continue
			case splat == 19 && sub == 261 || splat == 20 && sub == 263:
				// Keep the vector implementation's separate product rounding.
				addend := operations[n-1]
				operations[n-1] = operation{opcode: lane.scalarOps[2]}
				operations[n] = addend
				operations[n+1] = operation{opcode: lane.scalarOps[0]}
				n += 2
				depth -= 2
				continue
			}
		}
		if depth < 2 {
			return false, nil
		}
		operations[n] = operation{}
		for i, vectorOp := range lane.vectorOps {
			if vectorOp != 0 && sub == vectorOp {
				operations[n].opcode = lane.scalarOps[i]
				break
			}
		}
		if operations[n].opcode == 0 {
			return false, nil
		}
		n++
		depth--
	}
	return false, nil
}

func scalarSplatUnary(splat, op uint32) byte {
	switch {
	case splat == 19 && (op == 224 || op == 225): // f32x4.abs/neg
		return byte(0x8b + op - 224)
	case splat == 20 && (op == 236 || op == 237): // f64x2.abs/neg
		return byte(0x99 + op - 236)
	case splat == 19 && op == 227:
		return 0x91 // f32.sqrt
	case splat == 20 && op == 239:
		return 0x9f // f64.sqrt
	default:
		return 0
	}
}

var simdStoreLoadAddressEnabled = true

type simdStoreLoadAddress struct {
	End, LoadPC int
	Extract     shared.SIMDLoadExtract
	Narrow      bool
}

// Match only an identical pure expression over unchanged locals. No operation
// between the store and load can observe memory, write locals, call or trap.
// The original tree is evaluated normally once; the actual load is retained.
func (f *zT1Body) inspectSIMDStoreLoadAddress(source *wasm.Reader, memoryIndex uint32, off uint64) (simdStoreLoadAddress, bool) {
	var p simdStoreLoadAddress
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDStoreLoadAddress)) || f.guardMode || len(f.customInstructions) != 0 {
		return p, false
	}
	r := *source
	start := r.Offset()
	budget := 32
	if !f.matchRepeatedAddress(&r, f.s.back(), f.memoryAddr64(memoryIndex), &budget) || r.Offset()-start > 256 {
		return p, false
	}
	p.LoadPC = r.Offset()
	op, err := r.Byte()
	if err != nil || op != 0xfd {
		return p, false
	}
	sub, err := r.U32()
	if err != nil || sub != 0 {
		return p, false
	}
	index, offset, err := f.readMemArg(&r)
	if err != nil || index != memoryIndex || offset != off {
		return p, false
	}
	p.End = r.Offset()
	if buildfeatures.SIMD != 0 && f.opt(optSIMDLoadExtract) {
		if extract, ok := shared.InspectSIMDLoadExtract(&r); ok {
			p.Narrow = true
			p.Extract = extract
			p.End = extract.End
		}
	}
	return p, true
}

// A successful vector store has already checked this same full 16-byte span.
// Linear memories cannot shrink, and these expressions contain no calls or
// growth, so the same address/base remains valid for the following real read.
func (f *zT1Body) emitSIMDStoreLoadAddress(r *wasm.Reader, p simdStoreLoadAddress, base, ea Reg, disp int32) error {
	if err := r.JumpTo(p.End); err != nil {
		return err
	}
	addedPins := maskOf(base, ea) &^ f.pinned
	f.pinned = f.pinned.add(base).add(ea)
	defer func() { f.pinned &^= addedPins }()
	oldPC := f.wasmPC
	f.wasmPC = f.tracePCBase + uint32(p.LoadPC)
	defer func() { f.wasmPC = oldPC }()
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileInstruction()
		defer func() { f.switchProfileOrigin(previous) }()
	}
	if !p.Narrow {
		out := f.allocFReg(0)
		f.a.LdrQIdx(out, base, ea, disp)
		f.pushVReg(out)
	} else if p.Extract.Float {
		out := f.allocFReg(0)
		f.a.LdrFIdx(out, base, ea, disp+p.Extract.Offset, p.Extract.Size == 8)
		typ := mtF32
		if p.Extract.Size == 8 {
			typ = mtF64
		}
		f.pushFReg(out, typ)
	} else {
		out := f.allocReg(maskOf(base).add(ea))
		f.a.LoadIdx(out, base, ea, disp+p.Extract.Offset, p.Extract.Size, p.Extract.Signed, p.Extract.Size == 8)
		typ := mtI32
		if p.Extract.Size == 8 {
			typ = mtI64
		}
		f.pushReg(out, typ)
	}
	if p.Narrow {
		f.stats.peep("simd-load-extract")
	}
	f.stats.peep("simd-store-load-address")
	return nil
}
