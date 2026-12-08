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
	"sync"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Compact pure-MVP ARM64 baseline compiler tier.
//
// Placed at the very start of package arm64 (aaa_00_00_a_*) so that scalar
// pure-MVP workloads compile in ~3-4 16 KiB __text pages without faulting
// Railshot's ~1 MiB optimizing/vectorizing pipeline into RSS. Workloads with
// vectorizable loops, indirect calls, imports, or post-MVP features fall
// through seamlessly to the full Railshot optimizing tier.

// mvpAsm is a minimal self-contained AArch64 instruction emitter.
type mvpAsm struct {
	buf []byte
}

//go:noinline
func (a *mvpAsm) pos() int { return len(a.buf) }

//go:noinline
func (a *mvpAsm) u32(w uint32) {
	a.buf = append(a.buf, byte(w), byte(w>>8), byte(w>>16), byte(w>>24))
}

//go:noinline
func (a *mvpAsm) put32(off int, w uint32) {
	binary.LittleEndian.PutUint32(a.buf[off:off+4], w)
}

//go:noinline
func (a *mvpAsm) sf(is64 bool) uint32 {
	if is64 {
		return 1 << 31
	}
	return 0
}

//go:noinline
func (a *mvpAsm) movReg(is64 bool, rd, rm uint32) {
	if rd == rm && is64 {
		return
	}
	// ORR rd, xzr, rm
	a.u32(a.sf(is64) | 0x2a0003e0 | (rm << 16) | rd)
}

//go:noinline
func (a *mvpAsm) movSP(rd, rn uint32) {
	// ADD rd, rn, #0 (works with SP=31)
	a.u32(0x91000000 | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) movImm32(rd uint32, v uint32) {
	lo := v & 0xffff
	hi := v >> 16
	if hi == 0 {
		a.u32(0x52800000 | (lo << 5) | rd) // MOVZ Wd, #lo
		return
	}
	if hi == 0xffff {
		a.u32(0x12800000 | ((^v & 0xffff) << 5) | rd) // MOVN Wd, #~lo
		return
	}
	a.u32(0x52800000 | (lo << 5) | rd) // MOVZ Wd, #lo
	a.u32(0x72a00000 | (hi << 5) | rd) // MOVK Wd, #hi, LSL #16
}

//go:noinline
func (a *mvpAsm) movImm64(rd uint32, v uint64) {
	if v <= 0xffff {
		a.u32(0xd2800000 | (uint32(v) << 5) | rd) // MOVZ Xd, #v
		return
	}
	if ^v <= 0xffff {
		a.u32(0x92800000 | (uint32(^v) << 5) | rd) // MOVN Xd, #^v
		return
	}
	first := true
	for shift := uint32(0); shift < 4; shift++ {
		part := uint32((v >> (shift * 16)) & 0xffff)
		if part == 0 && (!first || shift < 3) {
			continue
		}
		if first {
			a.u32(0xd2800000 | (shift << 21) | (part << 5) | rd) // MOVZ
			first = false
		} else {
			a.u32(0xf2800000 | (shift << 21) | (part << 5) | rd) // MOVK
		}
	}
	if first {
		a.u32(0xd2800000 | rd)
	}
}

//go:noinline
func (a *mvpAsm) addImm(is64 bool, rd, rn, imm12 uint32) {
	a.u32(a.sf(is64) | 0x11000000 | ((imm12 & 0xfff) << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) subImm(is64 bool, rd, rn, imm12 uint32) {
	a.u32(a.sf(is64) | 0x51000000 | ((imm12 & 0xfff) << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) addImm12Sh12(is64 bool, rd, rn, imm12 uint32) {
	// ADD rd, rn, #imm12, LSL #12
	a.u32(a.sf(is64) | 0x11400000 | ((imm12 & 0xfff) << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) subImm12Sh12(is64 bool, rd, rn, imm12 uint32) {
	// SUB rd, rn, #imm12, LSL #12
	a.u32(a.sf(is64) | 0x51400000 | ((imm12 & 0xfff) << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) cmpImm(is64 bool, rn, imm12 uint32) {
	// SUBS XZR, rn, #imm12
	a.u32(a.sf(is64) | 0x7100001f | ((imm12 & 0xfff) << 10) | (rn << 5))
}

//go:noinline
func (a *mvpAsm) cmnImm(is64 bool, rn, imm12 uint32) {
	// ADDS XZR, rn, #imm12
	a.u32(a.sf(is64) | 0x3100001f | ((imm12 & 0xfff) << 10) | (rn << 5))
}

//go:noinline
func (a *mvpAsm) addReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x0b000000 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) subReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x4b000000 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) cmpReg(is64 bool, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x6b00001f | (rm << 16) | (rn << 5))
}

//go:noinline
func (a *mvpAsm) andReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x0a000000 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) orrReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x2a000000 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) eorReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x4a000000 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) mulReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x1b007c00 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) msubReg(is64 bool, rd, rn, rm, ra uint32) {
	a.u32(a.sf(is64) | 0x1b008000 | (rm << 16) | (ra << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) sdivReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x1ac00c00 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) udivReg(is64 bool, rd, rn, rm uint32) {
	a.u32(a.sf(is64) | 0x1ac00800 | (rm << 16) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) shiftReg(is64 bool, op2 uint32, rd, rn, rm uint32) {
	// LSLV=0, LSRV=1, ASRV=2, RORV=3
	a.u32(a.sf(is64) | 0x1ac02000 | (rm << 16) | (op2 << 10) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) lslImm(is64 bool, rd, rn, sh uint32) {
	if is64 {
		sh &= 63
		if sh == 0 {
			a.movReg(true, rd, rn)
			return
		}
		immr := (64 - sh) & 63
		imms := 63 - sh
		a.u32(0xd3400000 | (immr << 16) | (imms << 10) | (rn << 5) | rd)
	} else {
		sh &= 31
		if sh == 0 {
			a.movReg(false, rd, rn)
			return
		}
		immr := (32 - sh) & 31
		imms := 31 - sh
		a.u32(0x53000000 | (immr << 16) | (imms << 10) | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) lsrImm(is64 bool, rd, rn, sh uint32) {
	if is64 {
		sh &= 63
		a.u32(0xd340fc00 | (sh << 16) | (rn << 5) | rd)
	} else {
		sh &= 31
		a.u32(0x53007c00 | (sh << 16) | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) asrImm(is64 bool, rd, rn, sh uint32) {
	if is64 {
		sh &= 63
		a.u32(0x9340fc00 | (sh << 16) | (rn << 5) | rd)
	} else {
		sh &= 31
		a.u32(0x13007c00 | (sh << 16) | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) rorImm(is64 bool, rd, rn, sh uint32) {
	if is64 {
		sh &= 63
		a.u32(0x93c00000 | (rn << 16) | (sh << 10) | (rn << 5) | rd)
	} else {
		sh &= 31
		a.u32(0x13800000 | (rn << 16) | (sh << 10) | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) clz(is64 bool, rd, rn uint32) {
	a.u32(a.sf(is64) | 0x5ac01000 | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) rbit(is64 bool, rd, rn uint32) {
	a.u32(a.sf(is64) | 0x5ac00000 | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) cset(rd, cond uint32) {
	// CSINC Wd, WZR, WZR, invert(cond)
	a.u32(0x1a9f07e0 | ((cond ^ 1) << 12) | rd)
}

//go:noinline
func (a *mvpAsm) csel(is64 bool, rd, rn, rm, cond uint32) {
	a.u32(a.sf(is64) | 0x1a800000 | (rm << 16) | (cond << 12) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) sxtb(is64 bool, rd, rn uint32) {
	if is64 {
		a.u32(0x93401c00 | (rn << 5) | rd)
	} else {
		a.u32(0x13001c00 | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) sxth(is64 bool, rd, rn uint32) {
	if is64 {
		a.u32(0x93403c00 | (rn << 5) | rd)
	} else {
		a.u32(0x13003c00 | (rn << 5) | rd)
	}
}

//go:noinline
func (a *mvpAsm) sxtw(rd, rn uint32) {
	a.u32(0x93407c00 | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) uxtw(rd, rn uint32) {
	// ORR Wd, WZR, Wn (zero-extends to 64-bit)
	a.u32(0x2a0003e0 | (rn << 16) | rd)
}

// Memory loads/stores
//
//go:noinline
func (a *mvpAsm) ldrUImm(is64 bool, rt, rn, off uint32) {
	if is64 {
		a.u32(0xf9400000 | (((off >> 3) & 0xfff) << 10) | (rn << 5) | rt)
	} else {
		a.u32(0xb9400000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | rt)
	}
}

//go:noinline
func (a *mvpAsm) strUImm(is64 bool, rt, rn, off uint32) {
	if is64 {
		a.u32(0xf9000000 | (((off >> 3) & 0xfff) << 10) | (rn << 5) | rt)
	} else {
		a.u32(0xb9000000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | rt)
	}
}

//go:noinline
func (a *mvpAsm) ldur(is64 bool, rt, rn uint32, simm9 int32) {
	if is64 {
		a.u32(0xf8400000 | ((uint32(simm9) & 0x1ff) << 12) | (rn << 5) | rt)
	} else {
		a.u32(0xb8400000 | ((uint32(simm9) & 0x1ff) << 12) | (rn << 5) | rt)
	}
}

//go:noinline
func (a *mvpAsm) fldrUImm(is64 bool, vt, rn, off uint32) {
	if is64 {
		a.u32(0xfd400000 | (((off >> 3) & 0xfff) << 10) | (rn << 5) | vt)
	} else {
		a.u32(0xbd400000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | vt)
	}
}

//go:noinline
func (a *mvpAsm) fstrUImm(is64 bool, vt, rn, off uint32) {
	if is64 {
		a.u32(0xfd000000 | (((off >> 3) & 0xfff) << 10) | (rn << 5) | vt)
	} else {
		a.u32(0xbd000000 | (((off >> 2) & 0xfff) << 10) | (rn << 5) | vt)
	}
}

//go:noinline
func (a *mvpAsm) stpPre(r1, r2, rn uint32, simm7 int32) {
	a.u32(0xa9800000 | ((uint32(simm7>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

//go:noinline
func (a *mvpAsm) ldpPost(r1, r2, rn uint32, simm7 int32) {
	a.u32(0xa8c00000 | ((uint32(simm7>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

//go:noinline
func (a *mvpAsm) stpOff(r1, r2, rn uint32, off int32) {
	a.u32(0xa9000000 | ((uint32(off>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

//go:noinline
func (a *mvpAsm) ldpOff(r1, r2, rn uint32, off int32) {
	a.u32(0xa9400000 | ((uint32(off>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

//go:noinline
func (a *mvpAsm) fstpOff(r1, r2, rn uint32, off int32) {
	a.u32(0x6d000000 | ((uint32(off>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

//go:noinline
func (a *mvpAsm) fldpOff(r1, r2, rn uint32, off int32) {
	a.u32(0x6d400000 | ((uint32(off>>3) & 0x7f) << 15) | (r2 << 10) | (rn << 5) | r1)
}

// ADD Xd, Xn, Wm, UXTW
//
//go:noinline
func (a *mvpAsm) addUXTW(rd, rn, rm uint32) {
	a.u32(0x8b204000 | (rm << 16) | (rn << 5) | rd)
}

// Branches
//
//go:noinline
func (a *mvpAsm) b() int {
	off := a.pos()
	a.u32(0x14000000)
	return off
}

//go:noinline
func (a *mvpAsm) bl() int {
	off := a.pos()
	a.u32(0x94000000)
	return off
}

//go:noinline
func (a *mvpAsm) bCond(cond uint32) int {
	off := a.pos()
	a.u32(0x54000000 | (cond & 0xf))
	return off
}

//go:noinline
func (a *mvpAsm) cbz(is64 bool, rt uint32) int {
	off := a.pos()
	a.u32(a.sf(is64) | 0x34000000 | rt)
	return off
}

//go:noinline
func (a *mvpAsm) cbnz(is64 bool, rt uint32) int {
	off := a.pos()
	a.u32(a.sf(is64) | 0x35000000 | rt)
	return off
}

//go:noinline
func (a *mvpAsm) ret() { a.u32(0xd65f03c0) }

//go:noinline
func (a *mvpAsm) patchB26(site, target int) {
	d := (target - site) >> 2
	w := binary.LittleEndian.Uint32(a.buf[site : site+4])
	a.put32(site, (w&0xfc000000)|(uint32(d)&0x03ffffff))
}

//go:noinline
func (a *mvpAsm) patchB19(site, target int) {
	d := (target - site) >> 2
	w := binary.LittleEndian.Uint32(a.buf[site : site+4])
	a.put32(site, (w&0xff00001f)|((uint32(d)&0x7ffff)<<5))
}

// Float instructions (is64: ftype 1=D, 0=S)
//
//go:noinline
func (a *mvpAsm) ftype(is64 bool) uint32 {
	if is64 {
		return 1 << 22
	}
	return 0
}

//go:noinline
func (a *mvpAsm) fmovReg(is64 bool, rd, rn uint32) {
	if rd == rn {
		return
	}
	a.u32(0x1e204000 | a.ftype(is64) | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) fmovFromGP(is64 bool, vd, rn uint32) {
	a.u32(a.sf(is64) | 0x1e270000 | a.ftype(is64) | (rn << 5) | vd)
}

//go:noinline
func (a *mvpAsm) fmovToGP(is64 bool, rd, vn uint32) {
	a.u32(a.sf(is64) | 0x1e260000 | a.ftype(is64) | (vn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) fbin(is64 bool, opBits, rd, rn, rm uint32) {
	a.u32(0x1e200800 | a.ftype(is64) | (rm << 16) | opBits | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) funary(is64 bool, opBits, rd, rn uint32) {
	a.u32(0x1e204000 | a.ftype(is64) | opBits | (rn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) fcmp(is64 bool, rn, rm uint32) {
	a.u32(0x1e202000 | a.ftype(is64) | (rm << 16) | (rn << 5))
}

//go:noinline
func (a *mvpAsm) fcsel(is64 bool, rd, rn, rm, cond uint32) {
	a.u32(0x1e200c00 | a.ftype(is64) | (rm << 16) | (cond << 12) | (rn << 5) | rd)
}

const (
	mvI32 uint8 = 1
	mvI64 uint8 = 2
	mvF32 uint8 = 3
	mvF64 uint8 = 4
)
const (
	mvpCondEQ uint32 = 0
	mvpCondNE uint32 = 1
	mvpCondCS uint32 = 2 // unsigned >= (HS)
	mvpCondCC uint32 = 3 // unsigned <  (LO)
	mvpCondMI uint32 = 4 // < 0 / FP LT
	mvpCondPL uint32 = 5 // >= 0
	mvpCondVS uint32 = 6 // unordered
	mvpCondVC uint32 = 7 // ordered
	mvpCondHI uint32 = 8 // unsigned >
	mvpCondLS uint32 = 9 // unsigned <=
	mvpCondGE uint32 = 10
	mvpCondLT uint32 = 11
	mvpCondGT uint32 = 12
	mvpCondLE uint32 = 13
)

const (
	mvpTmp0 uint32 = 16 // X16 (IP0)
	mvpTmp1 uint32 = 17 // X17 (IP1)
	mvpLin  uint32 = 26 // X26 (linMemReg)
	mvpSP   uint32 = 31
	mvpZR   uint32 = 31
	mvpLR   uint32 = 30
	mvpFT0  uint32 = 30 // D30 FP scratch
	mvpFT1  uint32 = 31 // D31 FP scratch
)

type mvpLocalInfo struct {
	typ    uint8
	pinned bool
	reg    uint8
	off    uint16 // stack offset from SP if !pinned
}

type mvpFn struct {
	m       *wasm.Module
	a       mvpAsm
	locals  [128]mvpLocalInfo
	nLocals int
	failed  bool
}

var (
	mvpFnStaticMu sync.Mutex
	mvpFnStatic   mvpFn
)
