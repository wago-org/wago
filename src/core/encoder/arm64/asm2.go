// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package arm64

import "os"

var shiftedAddressDispEnabled = os.Getenv("WAGO_ARM64_NO_SHIFTED_ADDRESS_DISP") != "1"

var foldIdxDispEnabled = os.Getenv("WAGO_ARM64_NO_FOLD_IDX_DISP") != "1"

// Port batch: integer data-processing methods the railshot arm64 backend needs
// beyond the base set in asm.go. Base opcode words are verified against clang +
// llvm-objdump goldens in asm2_test.go. By convention here `w bool` selects the
// 32-bit W-form (w == true) vs the 64-bit X-form, matching the port's cheatsheet.

// wbase picks the 32-bit (w) or 64-bit base opcode.
func wbase(w bool, base32, base64 uint32) uint32 {
	if w {
		return base32
	}
	return base64
}

// RegShift selects the modifier on AArch64 shifted-register ALU operands.
// ADD/SUB admit LSL/LSR/ASR; logical operations additionally admit ROR.
type RegShift uint8

const (
	RegShiftLSL RegShift = iota
	RegShiftLSR
	RegShiftASR
	RegShiftROR
)

// shiftedReg emits the common shifted-register fields. The caller supplies an
// operation base whose shift field is bits 23:22 and whose imm6 is bits 15:10.
func (a *Asm) shiftedReg(base32, base64 uint32, rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.word(wbase(w, base32, base64) | uint32(kind&3)<<22 | r(rm)<<16 |
		(uint32(shift)&0x3F)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// AddShifted is retained for existing LSL-only users.
func (a *Asm) AddShifted(rd, rn, rm Reg, shift uint8, w bool) {
	a.AddShiftedReg(rd, rn, rm, RegShiftLSL, shift, w)
}

func (a *Asm) AddShiftedReg(rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	if !w && rd == X16 && rn != X16 && rm != X16 && rn != ZR && rm != ZR && kind == RegShiftLSL && shift == 0 && a.DominatedIndexedCandidates != ^uint16(0) {
		a.DominatedIndexedCandidates++
	}
	a.shiftedReg(0x0B000000, 0x8B000000, rd, rn, rm, kind, shift, w)
}

func (a *Asm) SubShiftedReg(rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.shiftedReg(0x4B000000, 0xCB000000, rd, rn, rm, kind, shift, w)
}

func (a *Asm) CmpShiftedReg(rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.shiftedReg(0x6B000000, 0xEB000000, XZR, rn, rm, kind, shift, w)
}

func (a *Asm) AndShiftedReg(rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.shiftedReg(0x0A000000, 0x8A000000, rd, rn, rm, kind, shift, w)
}

func (a *Asm) OrrShiftedReg(rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.shiftedReg(0x2A000000, 0xAA000000, rd, rn, rm, kind, shift, w)
}

func (a *Asm) EorShiftedReg(rd, rn, rm Reg, kind RegShift, shift uint8, w bool) {
	a.shiftedReg(0x4A000000, 0xCA000000, rd, rn, rm, kind, shift, w)
}

// Inverted logical register operations fold a bitwise complement of Rm.
func (a *Asm) BicReg(rd, rn, rm Reg, w bool) {
	a.shiftedReg(0x0A200000, 0x8A200000, rd, rn, rm, RegShiftLSL, 0, w)
}
func (a *Asm) OrnReg(rd, rn, rm Reg, w bool) {
	a.shiftedReg(0x2A200000, 0xAA200000, rd, rn, rm, RegShiftLSL, 0, w)
}
func (a *Asm) EonReg(rd, rn, rm Reg, w bool) {
	a.shiftedReg(0x4A200000, 0xCA200000, rd, rn, rm, RegShiftLSL, 0, w)
}

// TstNotReg tests rn & ~rm without retaining the bitmask result.
func (a *Asm) TstNotReg(rn, rm Reg, w bool) {
	a.shiftedReg(0x6A200000, 0xEA200000, ZR, rn, rm, RegShiftLSL, 0, w)
}

// AddExtUXTW is ADD Xd, Xn, Wm, UXTW — the 64-bit extended-register add that
// zero-extends Rm's low 32 bits before adding. It folds `i64.extend_i32_u(y)`
// into an add without a separate zero-extend. option=UXTW(010), imm3=0.
func (a *Asm) AddExtUXTW(rd, rn, rm Reg) {
	a.word(0x8B204000 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
}

// AddExtSXTW is ADD Xd, Xn, Wm, SXTW — 64-bit add with sign-extended 32-bit Rm.
func (a *Asm) AddExtSXTW(rd, rn, rm Reg) {
	a.word(0x8B20C000 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
}

// SubExtUXTW is SUB Xd, Xn, Wm, UXTW — 64-bit sub with zero-extended 32-bit Rm.
func (a *Asm) SubExtUXTW(rd, rn, rm Reg) {
	a.word(0xCB204000 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
}

// SubExtSXTW is SUB Xd, Xn, Wm, SXTW — 64-bit sub with sign-extended 32-bit Rm.
func (a *Asm) SubExtSXTW(rd, rn, rm Reg) {
	a.word(0xCB20C000 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
}

// CmpExtSXTW is CMP Xn, Wm, SXTW (SUBS XZR, Xn, Wm, SXTW) — compares 64-bit Xn
// against sign-extended 32-bit Wm. option=SXTW(110), imm3=0.
func (a *Asm) CmpExtSXTW(rn, rm Reg) {
	a.word(0xEB20C01F | r(rm)<<16 | r(rn)<<5)
}

// CmpExtUXTW is CMP Xn, Wm, UXTW (SUBS XZR, Xn, Wm, UXTW) — compares 64-bit Xn
// against zero-extended 32-bit Wm. option=UXTW(010), imm3=0.
func (a *Asm) CmpExtUXTW(rn, rm Reg) {
	a.word(0xEB20401F | r(rm)<<16 | r(rn)<<5)
}

// AddExtSigned adds a sign-extended byte, halfword or word.
func (a *Asm) AddExtSigned(rd, rn, rm Reg, bits uint8, wide bool) {
	var option uint32
	switch bits {
	case 8:
		option = 4 // SXTB
	case 16:
		option = 5 // SXTH
	case 32:
		option = 6 // SXTW
	default:
		panic("arm64: invalid signed add extension")
	}
	op := uint32(0x0B200000)
	if wide {
		op |= 1 << 31
	}
	a.word(op | r(rm)<<16 | option<<13 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
}

// AddExtUXTWShift adds a zero-extended W operand shifted by 0..4 bits.
func (a *Asm) AddExtUXTWShift(rd, rn, rm Reg, shift uint8) bool {
	if shift > 4 {
		return false
	}
	a.word(0x8B204000 | uint32(shift)<<10 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, true))
	}
	return true
}

// Adds32 is 32-bit flag-setting ADD (Adds64 is in asm.go).
func (a *Asm) Adds32(rd, rn, rm Reg) {
	a.word(0x2B000000 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Sign-extends (SBFM aliases).
func (a *Asm) Sxtw(rd, rn Reg) {
	a.word(0x93407C00 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Sxtb(rd, rn Reg, w bool) {
	a.word(wbase(w, 0x13001C00, 0x93401C00) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Sxth(rd, rn Reg, w bool) {
	a.word(wbase(w, 0x13003C00, 0x93403C00) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// bfm emits a UBFM/SBFM-family instruction with the given immr/imms.
func (a *Asm) bfm(base32, base64 uint32, rd, rn Reg, immr, imms uint32, w bool) {
	a.word(wbase(w, base32, base64) | (immr&0x3F)<<16 | (imms&0x3F)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Bitfield emits UBFM or SBFM with bounded rotation and end-bit fields.
// The width argument follows the existing immediate-shift convention.
func (a *Asm) Bitfield(rd, rn Reg, immr, imms uint8, signed, is32 bool) {
	if signed {
		a.bfm(0x13000000, 0x93400000, rd, rn, uint32(immr), uint32(imms), is32)
	} else {
		a.bfm(0x53000000, 0xD3400000, rd, rn, uint32(immr), uint32(imms), is32)
	}
}

// LslImm / LsrImm / AsrImm are the immediate shifts (UBFM/SBFM aliases).
func (a *Asm) LslImm(rd, rn Reg, sh uint8, w bool) {
	width := uint32(64)
	if w {
		width = 32
	}
	s := uint32(sh)
	if s >= width {
		panic("arm64: shift amount out of range")
	}
	a.bfm(0x53000000, 0xD3400000, rd, rn, (width-s)&(width-1), width-1-s, w)
}
func (a *Asm) LsrImm(rd, rn Reg, sh uint8, w bool) {
	width := uint32(64)
	if w {
		width = 32
	}
	if uint32(sh) >= width {
		panic("arm64: shift amount out of range")
	}
	a.bfm(0x53000000, 0xD3400000, rd, rn, uint32(sh), width-1, w)
}
func (a *Asm) AsrImm(rd, rn Reg, sh uint8, w bool) {
	width := uint32(64)
	if w {
		width = 32
	}
	if uint32(sh) >= width {
		panic("arm64: shift amount out of range")
	}
	a.bfm(0x13000000, 0x93400000, rd, rn, uint32(sh), width-1, w)
}
func (a *Asm) LslImm64(rd, rn Reg, sh uint8) { a.LslImm(rd, rn, sh, false) }
func (a *Asm) LsrImm32(rd, rn Reg, sh uint8) { a.LsrImm(rd, rn, sh, true) }
func (a *Asm) AsrImm64(rd, rn Reg, sh uint8) { a.AsrImm(rd, rn, sh, false) }
func (a *Asm) Ubfx(rd, rn Reg, lsb, width uint8, w bool) {
	a.bfm(0x53000000, 0xD3400000, rd, rn, uint32(lsb), uint32(lsb+width-1), w)
}

func (a *Asm) Sbfx(rd, rn Reg, lsb, width uint8, w bool) {
	a.bfm(0x13000000, 0x93400000, rd, rn, uint32(lsb), uint32(lsb+width-1), w)
}

// Bfi64 emits BFI Xd, Xn, #lsb, #width (64-bit BFM alias: inserts low `width`
// bits of Xn into bits [lsb, lsb+width-1] of Xd, preserving all other bits).
func (a *Asm) Bfi64(rd, rn Reg, lsb, width uint8) {
	immr := (64 - uint32(lsb)) & 63
	imms := uint32(width - 1)
	a.bfm(0x33000000, 0xB3400000, rd, rn, immr, imms, false)
}

func (a *Asm) LdrsbImm(rt, rn Reg, off uint32, wide bool) {
	base := uint32(0x39C00000)
	if wide {
		base = 0x39800000
	}
	a.word(base | (off&0xFFF)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

func (a *Asm) LdrshImm(rt, rn Reg, off uint32, wide bool) {
	base := uint32(0x79C00000)
	if wide {
		base = 0x79800000
	}
	a.word(base | ((off>>1)&0xFFF)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

func (a *Asm) LdrswImm(rt, rn Reg, off uint32) {
	a.word(0xB9800000 | ((off>>2)&0xFFF)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

// RorImm is ROR rd, rn, #sh, encoded as EXTR rd, rn, rn, #sh.
func (a *Asm) RorImm(rd, rn Reg, sh uint8, w bool) {
	width := uint8(64)
	if w {
		width = 32
	}
	if sh >= width {
		panic("arm64: rotate amount out of range")
	}
	a.word(wbase(w, 0x13800000, 0x93C00000) | r(rn)<<16 | (uint32(sh)&0x3F)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Extr is EXTR rd, rn, rm, #sh = ((rn << (W - sh)) | (rm >> sh)).
func (a *Asm) Extr(rd, rn, rm Reg, sh uint8, w bool) {
	width := uint8(64)
	if w {
		width = 32
	}
	if sh >= width {
		panic("arm64: extract amount out of range")
	}
	a.word(wbase(w, 0x13800000, 0x93C00000) | r(rm)<<16 | (uint32(sh)&0x3F)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Variable rotate right.
func (a *Asm) Rorv32(rd, rn, rm Reg) {
	a.word(0x1AC02C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Rorv64(rd, rn, rm Reg) {
	a.word(0x9AC02C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Clz / Rbit (ctz is RBIT then CLZ).
func (a *Asm) Clz(rd, rn Reg, w bool) {
	a.word(wbase(w, 0x5AC01000, 0xDAC01000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Rbit(rd, rn Reg, w bool) {
	a.word(wbase(w, 0x5AC00000, 0xDAC00000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Rev(rd, rn Reg, w bool) {
	a.word(wbase(w, 0x5AC00800, 0xDAC00C00) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Divide + multiply-subtract (remainder = Rn - (Rn/Rm)*Rm via div then Msub).
func (a *Asm) Sdiv32(rd, rn, rm Reg) {
	a.word(0x1AC00C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Sdiv64(rd, rn, rm Reg) {
	a.word(0x9AC00C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Udiv32(rd, rn, rm Reg) {
	a.word(0x1AC00800 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Udiv64(rd, rn, rm Reg) {
	a.word(0x9AC00800 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Msub32(rd, rn, rm, ra Reg) {
	a.word(0x1B008000 | r(rm)<<16 | r(ra)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Msub64(rd, rn, rm, ra Reg) {
	a.word(0x9B008000 | r(rm)<<16 | r(ra)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// CMN (ADDS to XZR) with immediate — compare against a negative value.
func (a *Asm) CmnImm32(rn Reg, imm uint32) { a.word(0x3100001F | (imm&0xFFF)<<10 | r(rn)<<5) }
func (a *Asm) CmnImm64(rn Reg, imm uint32) { a.word(0xB100001F | (imm&0xFFF)<<10 | r(rn)<<5) }

// High/long multiplies for magic-number division.
func (a *Asm) Smulh(rd, rn, rm Reg) {
	a.word(0x9B407C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Umulh(rd, rn, rm Reg) {
	a.word(0x9BC07C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Smull multiplies Wn and Wm into Xd.
func (a *Asm) Smull(rd, rn, rm Reg) {
	a.word(0x9B207C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) Umull(rd, rn, rm Reg) {
	a.word(0x9BA07C00 | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Smaddl computes Xd = Xa + SignExtend(Wn) * SignExtend(Wm).
func (a *Asm) Smaddl(rd, rn, rm, ra Reg) {
	a.word(0x9B200000 | r(rm)<<16 | r(ra)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Umaddl computes Xd = Xa + ZeroExtend(Wn) * ZeroExtend(Wm).
func (a *Asm) Umaddl(rd, rn, rm, ra Reg) {
	a.word(0x9BA00000 | r(rm)<<16 | r(ra)<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Csel32 is the 32-bit conditional select (Csel64 is in asm.go).
func (a *Asm) Csel32(rd, rn, rm Reg, c Cond) {
	a.word(0x1A800000 | r(rm)<<16 | uint32(c)<<12 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// 32-bit logical immediates (return false when val is not an encodable bitmask).
func (a *Asm) AndImm32(rd, rn Reg, val uint32) bool { return a.logicalImm32(0x12000000, rd, rn, val) }
func (a *Asm) OrrImm32(rd, rn Reg, val uint32) bool { return a.logicalImm32(0x32000000, rd, rn, val) }
func (a *Asm) EorImm32(rd, rn Reg, val uint32) bool { return a.logicalImm32(0x52000000, rd, rn, val) }
func (a *Asm) TstImm32(rn Reg, val uint32) bool     { return a.logicalImm32(0x7200001F, ZR, rn, val) }

// LogicalImmediate32/64 report whether val has AArch64's repeated rotated-mask
// shape. Compiler pre-scans use these pure predicates to avoid reserving a
// constant register for a value the eventual ALU instruction can encode itself.
func LogicalImmediate32(val uint32) bool {
	n, _, _, ok := encodeLogicalImm(uint64(val), false)
	return ok && n == 0
}

func LogicalImmediate64(val uint64) bool {
	_, _, _, ok := encodeLogicalImm(val, true)
	return ok
}

func (a *Asm) logicalImm32(base uint32, rd, rn Reg, val uint32) bool {
	n, immr, imms, ok := encodeLogicalImm(uint64(val), false)
	if !ok || n != 0 { // the 32-bit form has no N bit
		return false
	}
	a.word(base | immr<<16 | imms<<10 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		// ANDS discards register 31; AND/ORR/EOR immediates write SP.
		a.regallocGPWrites(regallocGPMask(rd, base&(3<<29) != 3<<29))
	}
	return true
}

// --- Scalar floating-point (S = single, D = double; V-register numbering) ---

func fbase(f64 bool, baseS, baseD uint32) uint32 {
	if f64 {
		return baseD
	}
	return baseS
}

// Fcsel copies one scalar source according to the integer condition flags.
func (a *Asm) Fcsel(rd, rn, rm Reg, cond Cond, f64 bool) {
	a.word(fbase(f64, 0x1E200C00, 0x1E600C00) | r(rm)<<16 | uint32(cond)<<12 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}

func (a *Asm) Fadd(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E202800, 0x1E602800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fsub(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E203800, 0x1E603800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fmul(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E200800, 0x1E600800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fnmul(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E208800, 0x1E608800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fdiv(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E201800, 0x1E601800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fsqrt(rd, rn Reg, f64 bool) {
	a.word(fbase(f64, 0x1E21C000, 0x1E61C000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fmin(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E205800, 0x1E605800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fmax(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E204800, 0x1E604800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fminnm(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E207800, 0x1E607800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) Fmaxnm(rd, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E206800, 0x1E606800) | r(rm)<<16 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}

// FmovReg copies V→V; FmovFromGpr copies GPR→V (also +0.0 from XZR/WZR);
// FmovToGpr copies V→GPR (reinterpret bits).
func (a *Asm) FmovReg(rd, rn Reg, f64 bool) {
	if regallocCheckEnabled {
		a.regallocCopy(rd, rn, true, regallocWidth(f64))
	}

	a.word(fbase(f64, 0x1E204000, 0x1E604000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rd))
	}

}
func (a *Asm) FmovFromGpr(rd, rn Reg, f64 bool) {
	if regallocCheckEnabled {
		a.regallocCrossCopy(rd, rn, true, regallocWidth(f64))
	}
	a.word(fbase(f64, 0x1E270000, 0x9E670000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rd))
	}

}

// FmovImm emits FMOV Sd/Dd, #imm from the architecture's exact eight-bit
// floating-point immediate encoding. Callers are responsible for admitting only
// values representable by VFPExpandImm.
func (a *Asm) FmovImm(rd Reg, imm8 uint8, f64 bool) {
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
	a.word(fbase(f64, 0x1E201000, 0x1E601000) | uint32(imm8)<<13 | r(rd))
}
func (a *Asm) FmovToGpr(rd, rn Reg, f64 bool) {
	if regallocCheckEnabled {
		a.regallocCrossCopy(rd, rn, false, regallocWidth(f64))
	}
	a.word(fbase(f64, 0x1E260000, 0x9E660000) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Fcmp sets NZCV from Rn ? Rm.
func (a *Asm) Fcmp(rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0x1E202000, 0x1E602000) | r(rm)<<16 | r(rn)<<5)
}

// FcmpZero sets NZCV from Rn ? 0.0 using the dedicated floating-point zero
// encoding. It avoids materializing a zero in another V register.
func (a *Asm) FcmpZero(rn Reg, f64 bool) {
	a.word(fbase(f64, 0x1E202008, 0x1E602008) | r(rn)<<5)
}

// Frint rounds to integral: mode 'n' (nearest), 'm' (floor), 'p' (ceil), 'z' (trunc).
func (a *Asm) Frint(rd, rn Reg, f64 bool, mode byte) {
	var s, d uint32
	switch mode {
	case 'n':
		s, d = 0x1E244000, 0x1E644000
	case 'm':
		s, d = 0x1E254000, 0x1E654000
	case 'p':
		s, d = 0x1E24C000, 0x1E64C000
	case 'z':
		s, d = 0x1E25C000, 0x1E65C000
	default:
		panic("Frint: bad mode")
	}
	a.word(fbase(f64, s, d) | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}

// Fcvtzs converts float→signed int (round toward zero). f64src selects the source
// precision, dstWide selects an X (64-bit) vs W (32-bit) destination.
func (a *Asm) Fcvtzs(rd, rn Reg, f64src, dstWide bool) {
	base := uint32(0x1E380000)
	if dstWide {
		base |= 0x80000000
	}
	if f64src {
		base |= 0x00400000
	}
	a.word(base | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Fcvtzu converts float to unsigned integer, rounding toward zero with
// saturation. NaNs and negative values become zero.
func (a *Asm) Fcvtzu(rd, rn Reg, f64src, dstWide bool) {
	base := uint32(0x1E390000)
	if dstWide {
		base |= 0x80000000
	}
	if f64src {
		base |= 0x00400000
	}
	a.word(base | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Scvtf converts signed int→float. f64 selects dest precision, srcWide selects an
// X (64-bit) vs W (32-bit) source.
func (a *Asm) Scvtf(rd, rn Reg, f64, srcWide bool) {
	base := uint32(0x1E220000)
	if f64 {
		base |= 0x00400000
	}
	if srcWide {
		base |= 0x80000000
	}
	a.word(base | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}

// Ucvtf converts unsigned int→float. f64 selects destination precision and
// srcWide selects an X (64-bit) rather than W (32-bit) source.
func (a *Asm) Ucvtf(rd, rn Reg, f64, srcWide bool) {
	base := uint32(0x1E230000)
	if f64 {
		base |= 0x00400000
	}
	if srcWide {
		base |= 0x80000000
	}
	a.word(base | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
}
func (a *Asm) CvtI2F(rd, rn Reg, f64, srcWide bool) { a.Scvtf(rd, rn, f64, srcWide) }

func (a *Asm) FcvtS2D(rd, rn Reg) {
	a.word(0x1E22C000 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
} // promote single→double
func (a *Asm) FcvtD2S(rd, rn Reg) {
	a.word(0x1E624000 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocKillFP(rd)
	}
} // demote double→single

// --- Stack-pointer register forms (SP must use the extended-register encoding) ---

// SubSPReg emits SUB SP, SP, Xm.
func (a *Asm) SubSPReg(rm Reg) {
	a.word(0xCB2063FF | r(rm)<<16)
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(SP, true))
	}
}

// AddSPReg emits ADD SP, SP, Xm.
func (a *Asm) AddSPReg(rm Reg) {
	a.word(0x8B2063FF | r(rm)<<16)
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(SP, true))
	}
}
func (a *Asm) CmpSP64(rm Reg) { a.word(0xEB2063FF | r(rm)<<16) } // CMP SP, Xm (stack fence)

// --- Branch-with-link, ADR, and patch helpers ---

// Bl emits BL with a zero displacement, returning its byte offset (patch with
// PatchBranch26 at module layout — same imm26 field as B).
func (a *Asm) Bl() int {
	at := a.Len()
	a.word(0x94000000)
	if regallocCheckEnabled {
		a.regallocGPWrites(^uint32(0))
		regallocCall(a)
	}
	return at
}

// Adr emits ADR rd with a zero PC-relative displacement, returning its byte
// offset (patch with PatchAdr). Range ±1 MiB.
func (a *Asm) Adr(rd Reg) int {
	at := len(a.B)
	a.word(0x10000000 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
	return at
}

// PatchAdr fills the split immlo:immhi (21-bit signed) of an ADR at byte offset
// `at` to address byte offset `target`. Returns false if out of ±1 MiB range.
func (a *Asm) PatchAdr(at, target int) bool {
	d := target - at
	if d < -(1<<20) || d >= (1<<20) {
		return false
	}
	imm := uint32(d) & 0x1FFFFF
	a.patchWord(at, (imm&3)<<29|((imm>>2)&0x7FFFF)<<5)
	a.NoteBranchTarget(target)
	return true
}

// PatchU32 overwrites the raw 32-bit little-endian word at byte offset `at` (used
// for br_table jump-table data entries, which are data, not instructions).
func (a *Asm) PatchU32(at int, val uint32) {
	a.B[at] = byte(val)
	a.B[at+1] = byte(val >> 8)
	a.B[at+2] = byte(val >> 16)
	a.B[at+3] = byte(val >> 24)
}

// PatchMovImm rewrites the imm16 fields of a reserved MOVZ/MOVK pair (at `at` and
// `at`+4) with the low and high halfwords of val — used to backpatch the frame
// size into a prologue placeholder.
func (a *Asm) PatchMovImm(at int, val uint32) {
	set := func(pos int, imm16 uint32) {
		w := a.wordAt(pos)&^(0xFFFF<<5) | (imm16&0xFFFF)<<5
		a.B[pos] = byte(w)
		a.B[pos+1] = byte(w >> 8)
		a.B[pos+2] = byte(w >> 16)
		a.B[pos+3] = byte(w >> 24)
	}
	set(at, val&0xFFFF)
	set(at+4, (val>>16)&0xFFFF)
}

// --- Loads / stores: register-offset (byte offset, unscaled — for linMem) ---

func sizeField(size int) uint32 {
	switch size {
	case 2:
		return 1 << 30
	case 4:
		return 2 << 30
	case 8:
		return 3 << 30
	}
	return 0 // size 1
}

// LdrIdx loads rt = [rn + rm] (rm is a byte offset, no scaling). size is 1/2/4/8;
// signed sign-extends a sub-word load, with wideDest selecting an X (64-bit) vs W
// destination for the sign-extended value.
func (a *Asm) LdrIdx(rt, rn, rm Reg, size int, signed, wideDest bool) {
	opc := uint32(1) // load, zero-extend
	if signed {
		opc = 3 // sign-extend to 32
		if wideDest {
			opc = 2 // sign-extend to 64
		}
	}
	a.word(0x38206800 | sizeField(size) | opc<<22 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

// LdrIdxUXTW loads rt = [rn + uint32(rm)] (rm is a byte offset, no scaling).
// It is the memory-address counterpart of AddExtUXTW: the register-offset
// encoding performs the zero extension without a separate MOV Wm, Wm.
func (a *Asm) LdrIdxUXTW(rt, rn, rm Reg, size int, signed, wideDest bool) {
	opc := uint32(1) // load, zero-extend
	if signed {
		opc = 3 // sign-extend to 32
		if wideDest {
			opc = 2 // sign-extend to 64
		}
	}
	a.word(0x38204800 | sizeField(size) | opc<<22 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

// LdrswIdxUXTWShift2 loads sign-extended 32-bit word rt = int64(*(int32*)(rn + uint64(uint32(rm))<<2)).
func (a *Asm) LdrswIdxUXTWShift2(rt, rn, rm Reg) {
	a.word(0xB8A05800 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

// StrIdx stores the low `size` bytes of rt to [rn + rm] (unscaled byte offset).
func (a *Asm) StrIdx(rt, rn, rm Reg, size int) {
	a.word(0x38206800 | sizeField(size) | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// StrIdxUXTW stores the low `size` bytes of rt to [rn + uint32(rm)] (unscaled byte offset).
func (a *Asm) StrIdxUXTW(rt, rn, rm Reg, size int) {
	a.word(0x38204800 | sizeField(size) | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// LdrIdxUXTWScaled loads rt = [rn + uint32(rm)*size] in a single ARM64
// scaled zero-extended register-offset instruction (S=1, option=UXTW).
func (a *Asm) LdrIdxUXTWScaled(rt, rn, rm Reg, size int, signed, wideDest bool) {
	opc := uint32(1) // load, zero-extend
	if signed {
		opc = 3 // sign-extend to 32
		if wideDest {
			opc = 2 // sign-extend to 64
		}
	}
	a.word(0x38205800 | sizeField(size) | opc<<22 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

// StrIdxUXTWScaled stores the low `size` bytes of rt to [rn + uint32(rm)*size]
// in a single ARM64 scaled zero-extended register-offset instruction (S=1, option=UXTW).
func (a *Asm) StrIdxUXTWScaled(rt, rn, rm Reg, size int) {
	a.word(0x38205800 | sizeField(size) | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// FLdrIdxUXTW loads scalar f32/f64 rt = [rn + uint32(rm)] (unscaled byte offset).
func (a *Asm) FLdrIdxUXTW(rt, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0xBC604800, 0xFC604800) | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}

// FLdrIdxUXTWScaled loads scalar f32/f64 rt = [rn + uint32(rm)<<2/3] (scaled element index).
func (a *Asm) FLdrIdxUXTWScaled(rt, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0xBC605800, 0xFC605800) | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}

// FStrIdxUXTW stores scalar f32/f64 rt to [rn + uint32(rm)] (unscaled byte offset).
func (a *Asm) FStrIdxUXTW(rt, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0xBC204800, 0xFC204800) | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// FStrIdxUXTWScaled stores scalar f32/f64 rt to [rn + uint32(rm)<<2/3] (scaled element index).
func (a *Asm) FStrIdxUXTWScaled(rt, rn, rm Reg, f64 bool) {
	a.word(fbase(f64, 0xBC205800, 0xFC205800) | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// --- Loads / stores: scalar-FP + vector scaled-immediate offset ---

func (a *Asm) ldStrScaled(base uint32, shift uint, rt, rn Reg, off uint32) bool {
	s := off >> shift
	if s<<shift != off || s > 0xFFF {
		return false
	}
	a.word(base | s<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		if base&(1<<26|1<<22) == 1<<26|1<<22 {
			a.regallocFPWrites(uint32(1) << r(rt))
		}
		if loadStoreMayWriteGPR(base) {
			a.regallocGPWrites(regallocGPMask(rt, false))
		}
	}
	return true
}

func (a *Asm) LdrS(dst, base Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocLoad(dst, base, disp, true, 4)
	}

	if !a.ldStrScaled(0xBD400000, 2, dst, base, uint32(disp)) {
		panic("LdrS: bad offset")
	}
}
func (a *Asm) LdrD(dst, base Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocLoad(dst, base, disp, true, 8)
	}

	if !a.ldStrScaled(0xFD400000, 3, dst, base, uint32(disp)) {
		panic("LdrD: bad offset")
	}
}
func (a *Asm) StrS(base Reg, disp int32, src Reg) {
	if regallocCheckEnabled {
		a.regallocStore(base, disp, src, true, 4)
	}

	if !a.ldStrScaled(0xBD000000, 2, src, base, uint32(disp)) {
		panic("StrS: bad offset")
	}
}
func (a *Asm) StrD(base Reg, disp int32, src Reg) {
	if regallocCheckEnabled {
		a.regallocStore(base, disp, src, true, 8)
	}

	if !a.ldStrScaled(0xFD000000, 3, src, base, uint32(disp)) {
		panic("StrD: bad offset")
	}
}

// baseDispImmediate forms dst = base + signed disp when one ADD/SUB fits.
func (a *Asm) baseDispImmediate(dst, base Reg, disp int32) bool {
	magnitude := int64(disp)
	op := uint32(0x91000000)
	if magnitude < 0 {
		magnitude = -magnitude
		op = 0xD1000000
	}
	if magnitude <= 0xfff {
		a.addSubImm(op, dst, base, uint32(magnitude))
		return true
	}
	if magnitude&0xfff == 0 && magnitude>>12 <= 0xfff {
		a.addSubImmLSL12(op, dst, base, uint32(magnitude))
		return true
	}
	return false
}

// materializeBaseDisp forms dst = base + signed disp. X17 is needed only
// when X16 already holds the base. Extended-register ADD/SUB also accepts SP.
func (a *Asm) materializeBaseDisp(dst, base Reg, disp int32) {
	if a.baseDispImmediate(dst, base, disp) {
		return
	}
	scratch := X16
	if base == X16 {
		scratch = X17
	}
	magnitude := int64(disp)
	op := uint32(0x8B206000) // ADD dst, base, scratch, UXTX #0
	if magnitude < 0 {
		magnitude = -magnitude
		op = 0xCB206000
	}
	a.MovImm64(scratch, uint64(magnitude))
	a.word(op | r(scratch)<<16 | r(base)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(dst, true))
	}
}

// LdrQ / StrQ are 128-bit spill load/store with a signed byte displacement,
// matching the backend's amd64-legacy call shape (dst,base,disp)/(base,disp,src).
// Report the requested frame transfer once across addressing fallbacks; scratch
// address computation is not separately modeled as a value transfer.
func (a *Asm) LdrQ(dst, base Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocLoad(dst, base, disp, true, 16)
	}

	if a.ldStrScaled(0x3DC00000, 4, dst, base, uint32(disp)) {
		return
	}
	if disp >= -256 && disp <= 255 {
		a.word(0x3CC00000 | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

		return
	}
	if a.baseDispImmediate(X16, base, disp) {
		a.ldStrScaled(0x3DC00000, 4, dst, X16, 0)
		return
	}
	a.ldStrQIndexed(0x3CE06800, dst, base, disp)
}
func (a *Asm) StrQ(base Reg, disp int32, src Reg) {
	if regallocCheckEnabled {
		a.regallocStore(base, disp, src, true, 16)
	}

	if a.ldStrScaled(0x3D800000, 4, src, base, uint32(disp)) {
		return
	}
	if disp >= -256 && disp <= 255 {
		a.word(0x3C800000 | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(src))
		return
	}
	if a.baseDispImmediate(X16, base, disp) {
		a.ldStrScaled(0x3D800000, 4, src, X16, 0)
		return
	}
	a.ldStrQIndexed(0x3CA06800, src, base, disp)
}

// LdrQPost loads from base, then adds a signed byte displacement to base.
func (a *Asm) LdrQPost(dst, base Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocLoad(dst, base, 0, true, 16)
		a.regallocGPWrites(regallocGPMask(base, true))
	}
	a.ldStrQPost(0x3CC00400, dst, base, disp)
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// StrQPost stores to base, then adds a signed byte displacement to base.
func (a *Asm) StrQPost(base Reg, disp int32, src Reg) {
	if regallocCheckEnabled {
		a.regallocStore(base, 0, src, true, 16)
		a.regallocGPWrites(regallocGPMask(base, true))
	}
	a.ldStrQPost(0x3C800400, src, base, disp)
}

func (a *Asm) ldStrQPost(op uint32, rt, base Reg, disp int32) {
	if disp < -256 || disp > 255 {
		panic("arm64: Q-register post-index displacement out of range")
	}
	a.word(op | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(rt))
}

func (a *Asm) ldStrQIndexed(indexed uint32, rt, base Reg, disp int32) {
	scratch := X16
	if base == X16 {
		scratch = X17
	}
	a.MovImm64(scratch, uint64(int64(disp)))
	a.word(indexed | r(scratch)<<16 | r(base)<<5 | r(rt))
	if regallocCheckEnabled && indexed&(1<<22) != 0 {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}

// LdpQ / StpQ load or store two adjacent 128-bit SIMD registers without
// modifying the base. off is a signed byte offset, aligned to 16 bytes, in
// [-1024, 1008]. Keep the explicit validation here: silently truncating the
// scaled imm7 would turn a compiler mistake into a wrong-address access.
func (a *Asm) LdpQ(rt, rt2, rn Reg, off int32) { a.pairQ(0xAD400000, rt, rt2, rn, off) }
func (a *Asm) StpQ(rt, rt2, rn Reg, off int32) { a.pairQ(0xAD000000, rt, rt2, rn, off) }

// Dup2D broadcasts 64-bit GP register rn into both 64-bit lanes of 128-bit SIMD register vd.
func (a *Asm) Dup2D(vd, rn Reg) {
	a.word(0x4E080C00 | r(rn)<<5 | r(vd))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(vd))
	}
}

func (a *Asm) LdnpQ(rt, rt2, rn Reg, off int32) { a.pairQ(0xAC400000, rt, rt2, rn, off) }
func (a *Asm) StnpQ(rt, rt2, rn Reg, off int32) { a.pairQ(0xAC000000, rt, rt2, rn, off) }

func (a *Asm) pairQ(base uint32, rt, rt2, rn Reg, off int32) {
	if off < -1024 || off > 1008 || off&15 != 0 {
		panic("arm64: Q-register pair offset out of range or unaligned")
	}
	a.word(base | uint32((off/16)&0x7f)<<15 | r(rt2)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled && base&(1<<22) != 0 {
		a.regallocFPWrites(uint32(1)<<r(rt) | uint32(1)<<r(rt2))
	}
}

// LdpD / StpD load or store two adjacent 64-bit FP (D) registers without
// modifying the base. off is a signed byte offset, aligned to 8 bytes, in [-512, 504].
func (a *Asm) LdpD(rt, rt2, rn Reg, off int32) { a.pairD(0x6D400000, rt, rt2, rn, off) }
func (a *Asm) StpD(rt, rt2, rn Reg, off int32) { a.pairD(0x6D000000, rt, rt2, rn, off) }

func (a *Asm) pairD(base uint32, rt, rt2, rn Reg, off int32) {
	if off < -512 || off > 504 || off&7 != 0 {
		panic("arm64: D-register pair offset out of range or unaligned")
	}
	a.word(base | uint32((off/8)&0x7f)<<15 | r(rt2)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled && base&(1<<22) != 0 {
		a.regallocFPWrites(uint32(1)<<r(rt) | uint32(1)<<r(rt2))
	}
}

// LdpS / StpS load or store two adjacent 32-bit FP (S) registers without
// modifying the base. off is a signed byte offset, aligned to 4 bytes, in [-256, 252].
func (a *Asm) LdpS(rt, rt2, rn Reg, off int32) { a.pairS(0x2D400000, rt, rt2, rn, off) }
func (a *Asm) StpS(rt, rt2, rn Reg, off int32) { a.pairS(0x2D000000, rt, rt2, rn, off) }

func (a *Asm) pairS(base uint32, rt, rt2, rn Reg, off int32) {
	if off < -256 || off > 252 || off&3 != 0 {
		panic("arm64: S-register pair offset out of range or unaligned")
	}
	a.word(base | uint32((off/4)&0x7f)<<15 | r(rt2)<<10 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled && base&(1<<22) != 0 {
		a.regallocFPWrites(uint32(1)<<r(rt) | uint32(1)<<r(rt2))
	}
}

// LoadIdx / StoreIdx / StoreImmIdx are the base+index(+disp) linear-memory
// accessors the port calls with the amd64 shape. AArch64 has no base+index+disp
// form, so a nonzero displacement is folded by computing the effective address
// `base + index + disp` into the reserved scratch X16 (IP0, never an operand
// register per CONTRACT §2), then doing a plain [X16] access.

func (a *Asm) addDispX16(disp int32) {
	switch {
	case disp == 0:
	case disp > 0 && disp <= 0xFFF:
		a.AddImm64(X16, X16, uint32(disp))
	case disp < 0 && disp >= -0xFFF:
		a.SubImm64(X16, X16, uint32(-disp))
	case shiftedAddressDispEnabled && disp > 0 && disp&0xfff == 0 && uint32(disp) <= 0xfff000:
		a.AddImm64LSL12(X16, X16, uint32(disp))
	case shiftedAddressDispEnabled && disp < 0 && disp&0xfff == 0 && -int64(disp) <= 0xfff000:
		a.SubImm64LSL12(X16, X16, uint32(-int64(disp)))
	default:
		a.MovImm64(X17, uint64(int64(disp)))
		a.AddShifted(X16, X16, X17, 0, false)
	}
}

func (a *Asm) ldurUnscaled(op uint32, dst, base Reg, disp int32, isFP bool) bool {
	if disp < -256 || disp > 255 {
		return false
	}
	a.word(op | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(dst))
	if regallocCheckEnabled {
		if isFP {
			a.regallocFPWrites(uint32(1) << r(dst))
		} else {
			a.regallocGPWrites(regallocGPMask(dst, false))
		}
	}
	return true
}

func (a *Asm) sturUnscaled(op uint32, src, base Reg, disp int32) bool {
	if disp < -256 || disp > 255 {
		return false
	}
	a.word(op | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(src))
	return true
}

func (a *Asm) loadDisp(dst, base Reg, disp int32, size int, signed, wideDest bool) bool {
	if disp < 0 {
		return false
	}
	off := uint32(disp)
	if !signed {
		switch size {
		case 1:
			return a.Ldrb(dst, base, off)
		case 2:
			if a.Ldrh(dst, base, off) {
				return true
			}
			return a.ldurUnscaled(0x78400000, dst, base, disp, false)
		case 4:
			if a.Load32(dst, base, off) {
				return true
			}
			return a.ldurUnscaled(0xB8400000, dst, base, disp, false)
		case 8:
			if a.Load64(dst, base, off) {
				return true
			}
			return a.ldurUnscaled(0xF8400000, dst, base, disp, false)
		}
	}
	var op uint32
	switch size {
	case 1:
		if wideDest {
			op = 0x39800000 // LDRSB Xt
		} else {
			op = 0x39C00000 // LDRSB Wt
		}
	case 2:
		if wideDest {
			op = 0x79800000 // LDRSH Xt
		} else {
			op = 0x79C00000 // LDRSH Wt
		}
	case 4:
		if wideDest {
			op = 0xB9800000 // LDRSW Xt
		} else {
			if a.Load32(dst, base, off) {
				return true
			}
			return a.ldurUnscaled(0xB8400000, dst, base, disp, false)
		}
	default:
		return false
	}
	shift := uint(0)
	for 1<<shift < size {
		shift++
	}
	if a.ldStrScaled(op, shift, dst, base, off) {
		return true
	}
	return a.ldurUnscaled(op&^uint32(1<<24), dst, base, disp, false)
}

func (a *Asm) storeDisp(src, base Reg, disp int32, size int) bool {
	if disp < 0 {
		return false
	}
	off := uint32(disp)
	switch size {
	case 1:
		return a.Strb(src, base, off)
	case 2:
		if a.Strh(src, base, off) {
			return true
		}
		return a.sturUnscaled(0x78000000, src, base, disp)
	case 4:
		if a.Store32(src, base, off) {
			return true
		}
		return a.sturUnscaled(0xB8000000, src, base, disp)
	case 8:
		if a.Store64(src, base, off) {
			return true
		}
		return a.sturUnscaled(0xF8000000, src, base, disp)
	}
	return false
}

// Probe without emitting the value: a failed fold must not materialize a
// constant that displacement setup immediately overwrites in X17.
func canStoreDisp(disp int32, size int) bool {
	switch size {
	case 1, 2, 4, 8:
		if disp >= 0 && uint32(disp)&uint32(size-1) == 0 && uint32(disp) <= 0xfff*uint32(size) {
			return true
		}
		return disp >= 0 && disp <= 255
	default:
		return false
	}
}

func (a *Asm) LoadIdx(dst, base, index Reg, disp int32, size int, signed, wideDest bool) {
	if disp == 0 {
		a.LdrIdx(dst, base, index, size, signed, wideDest)
		return
	}
	if a.reuseIndexedAddress(base, index, disp) {
		a.LdrIdx(dst, X16, XZR, size, signed, wideDest)
		return
	}
	reused := foldIdxDispEnabled && (a.reuseIndexedBase(base, index) || a.reuseIndexedBaseStablePhase(base, index))
	if foldIdxDispEnabled && (a.DenseIdxDisp || reused) {
		if !reused {
			a.AddShifted(X16, base, index, 0, false)
		}
		if a.loadDisp(dst, X16, disp, size, signed, wideDest) {
			return
		}
	} else {
		a.AddShifted(X16, base, index, 0, false)
	}
	if shiftedAddressDispEnabled && disp > 0xfff && uint32(disp) <= 0xffffff &&
		(size == 1 || size == 2 || size == 4 || size == 8 && !signed) && disp%int32(size) == 0 {
		a.AddImm64LSL12(X16, X16, uint32(disp)&^uint32(0xfff))
		if !a.loadDisp(dst, X16, disp&0xfff, size, signed, wideDest) {
			panic("arm64: split load offset not encodable")
		}
		return
	}
	a.addDispX16(disp)
	a.LdrIdx(dst, X16, XZR, size, signed, wideDest)
}

// LoadIdxUXTW is LoadIdx for a memory32 byte index whose upper register half is
// not known canonical. The address extension is folded into either the load or
// the one address ADD instead of being emitted as a separate W-register move.
func (a *Asm) LoadIdxUXTW(dst, base, index Reg, disp int32, size int, signed, wideDest bool) {
	if disp == 0 {
		a.LdrIdxUXTW(dst, base, index, size, signed, wideDest)
		return
	}
	reused := foldIdxDispEnabled && a.reuseIndexedBaseUXTW(base, index)
	if !reused {
		a.AddExtUXTW(X16, base, index)
	}
	if a.loadDisp(dst, X16, disp, size, signed, wideDest) {
		return
	}
	a.addDispX16(disp)
	a.LdrIdx(dst, X16, XZR, size, signed, wideDest)
}

// LoadPairIdx loads two adjacent full-width integer values from base+index+disp.
// It returns false when disp cannot be represented by the scaled pair immediate.
func (a *Asm) LoadPairIdx(dst, dst2, base, index Reg, disp int32, size int) bool {
	if size != 4 && size != 8 || disp < 0 || disp%int32(size) != 0 || disp/int32(size) > 63 {
		return false
	}
	a.AddShifted(X16, base, index, 0, false)
	if size == 4 {
		a.LdpOffset32(dst, dst2, X16, disp)
	} else {
		a.LdpOffset(dst, dst2, X16, disp)
	}
	return true
}
func (a *Asm) StoreIdx(base, index, src Reg, disp int32, size int) {
	if disp == 0 {
		a.StrIdx(src, base, index, size)
		return
	}
	if a.reuseIndexedAddress(base, index, disp) {
		a.StrIdx(src, X16, XZR, size)
		return
	}
	if foldIdxDispEnabled && a.DenseIdxDisp {
		if !a.reuseIndexedBase(base, index) && !a.reuseIndexedBaseStablePhase(base, index) {
			a.AddShifted(X16, base, index, 0, false)
		}
		if a.storeDisp(src, X16, disp, size) {
			return
		}
	} else {
		a.AddShifted(X16, base, index, 0, false)
	}
	if shiftedAddressDispEnabled && disp > 0xfff && uint32(disp) <= 0xffffff &&
		(size == 1 || size == 2 || size == 4 || size == 8) && disp%int32(size) == 0 {
		a.AddImm64LSL12(X16, X16, uint32(disp)&^uint32(0xfff))
		if !a.storeDisp(src, X16, disp&0xfff, size) {
			panic("arm64: split store offset not encodable")
		}
		return
	}
	a.addDispX16(disp)
	a.StrIdx(src, X16, XZR, size)
}

// reuseIndexedBase proves that the immediately preceding memory access left
// X16 holding this exact base+index value. The accepted sequence is deliberately
// tiny: ADD X16,base,index followed by one non-writeback unsigned-immediate
// load/store through X16. Loads must not replace either address input. No branch,
// call, unknown instruction, local-version reasoning, or multi-word search is
// involved, so omitting the duplicate ADD cannot reuse stale address state.
func (a *Asm) reuseIndexedBase(base, index Reg) bool {
	if !a.ReuseIndexedBase || len(a.B) < 8 {
		return false
	}
	add := a.wordAt(len(a.B) - 8)
	wantAdd := uint32(0x8B000000) | uint32(index&31)<<16 | uint32(base&31)<<5 | uint32(X16)
	if add != wantAdd {
		return false
	}
	mem := a.wordAt(len(a.B) - 4)
	// Unsigned-immediate (0x39000000) and unscaled LDUR/STUR (0x38000000, no writeback)
	// integer and SIMD/FP accesses never write their base register back.
	isScaled := mem&0x3B000000 == 0x39000000
	isUnscaled := mem&0x3B200C00 == 0x38000000
	if (!isScaled && !isUnscaled) || Reg(mem>>5&31) != X16 {
		return false
	}
	if loadStoreMayWriteGPR(mem) {
		dst := Reg(mem & 31)
		if dst == X16 || dst == base || dst == index {
			return false
		}
	}
	if !a.admitIndexedReuse(len(a.B) - 8) {
		return false
	}
	a.IndexedBaseReuses++
	return true
}

// reuseIndexedBaseStablePhase recognizes the same address across a tiny
// straight-line window. The redundant ADD is omitted: branch relocations are
// resolved after emission, so later instruction addresses may move safely.
func (a *Asm) reuseIndexedBaseStablePhase(base, index Reg) bool {
	if !a.ReuseIndexedBase || len(a.B) < 12 {
		return false
	}
	wantAdd := uint32(0x8B000000) | uint32(index&31)<<16 | uint32(base&31)<<5 | uint32(X16)
	wantCanonical := uint32(0x2A000000) | uint32(index&31)<<16 | uint32(XZR)<<5 | uint32(index&31)
	sawCanonical := false
	for words := 1; words <= 8 && words*4 <= len(a.B); words++ {
		instruction := a.wordAt(len(a.B) - words*4)
		if instruction == wantAdd {
			start := len(a.B) - words*4
			if sawCanonical {
				before := len(a.B) - (words+1)*4
				if before < 0 || a.wordAt(before) != wantCanonical {
					return false
				}
				start = before
			}
			if !a.admitIndexedReuse(start) {
				return false
			}
			a.IndexedBaseReuses++
			return true
		}
		if instruction == wantCanonical {
			sawCanonical = true
			continue
		}
		if !preservesIndexedBase(instruction, base, index) {
			return false
		}
	}
	return false
}

// reuseIndexedBaseUXTW proves that X16 still holds base + uint32(index) from a
// recent ADD X16, base, index, UXTW within the same straight-line window.
func (a *Asm) reuseIndexedBaseUXTW(base, index Reg) bool {
	if !a.ReuseIndexedBase || len(a.B) < 8 || base == X16 || index == X16 || base == ZR || index == ZR {
		return false
	}
	wantAdd := uint32(0x8B204000) | uint32(index&31)<<16 | uint32(base&31)<<5 | uint32(X16)
	for words := 1; words <= 8 && words*4 <= len(a.B); words++ {
		instruction := a.wordAt(len(a.B) - words*4)
		if instruction == wantAdd {
			if !a.admitIndexedReuse(len(a.B) - words*4) {
				return false
			}
			a.IndexedBaseReuses++
			return true
		}
		if !preservesIndexedBase(instruction, base, index) {
			return false
		}
	}
	return false
}

// reuseIndexedAddress proves that X16 still holds the exact
// base+index+disp address produced by a nearby access. This complements the
// base-only proof above: once a large displacement has been added to X16, an
// identical later access can use that full address directly. The proof accepts
// one architectural add/sub-immediate displacement, the access which consumed
// it, and at most one independent integer result between the two accesses.
func (a *Asm) reuseIndexedAddress(base, index Reg, disp int32) bool {
	if !a.ReuseIndexedBase || len(a.B) < 12 || base == X16 || index == X16 || base == ZR || index == ZR {
		return false
	}
	wantDisp, ok := indexedAddressDispWord(disp)
	if !ok {
		return false
	}
	wantAdd := uint32(0x8B000000) | uint32(index&31)<<16 | uint32(base&31)<<5 | uint32(X16)
	pos := len(a.B) - 4
	if dst, ok := gpResultDestination(a.wordAt(pos)); ok {
		if dst == X16 || dst == base || dst == index || pos < 4 {
			return false
		}
		pos -= 4
	}
	if !indexedAddressMemoryPreserves(a.wordAt(pos), base, index) || pos < 8 ||
		a.wordAt(pos-4) != wantDisp || a.wordAt(pos-8) != wantAdd {
		return false
	}
	if !a.admitIndexedReuse(pos - 8) {
		return false
	}
	a.IndexedBaseReuses++
	return true
}

func indexedAddressMemoryPreserves(instruction uint32, base, index Reg) bool {
	unsignedImmediate := instruction&0x3B000000 == 0x39000000 && Reg(instruction>>5&31) == X16
	registerOffset := instruction&0x3B20FC00 == 0x38206800 && Reg(instruction>>5&31) == X16
	if !unsignedImmediate && !registerOffset {
		return false
	}
	if !loadStoreMayWriteGPR(instruction) {
		return true
	}
	dst := Reg(instruction & 31)
	return dst != X16 && dst != base && dst != index
}

func indexedAddressDispWord(disp int32) (uint32, bool) {
	base := uint32(0x91000000) // ADD X16,X16,#imm
	magnitude := int64(disp)
	if magnitude < 0 {
		base = 0xD1000000 // SUB X16,X16,#imm
		magnitude = -magnitude
	}
	var immediate uint32
	switch {
	case magnitude > 0 && magnitude <= 0xfff:
		immediate = uint32(magnitude) << 10
	case magnitude > 0 && magnitude&0xfff == 0 && magnitude <= 0xfff000:
		immediate = 1<<22 | uint32(magnitude>>12)<<10
	default:
		return 0, false
	}
	return base | immediate | uint32(X16)<<5 | uint32(X16), true
}

// loadStoreMayWriteGPR applies only to the non-writeback unsigned-immediate
// and register-offset classes recognized below. With V=0, opc=00 is a store,
// 01 is a zero-extending load, and 10/11 are sign-extending loads. With V=1,
// Rt names a SIMD/FP register, never an address GPR (even STR Q has opc=10).
// PRFM (V=0, size=11, opc=10), which we do not emit, is conservatively treated
// as a possible write. This is a clobber check, not a general load decoder.
func loadStoreMayWriteGPR(instruction uint32) bool {
	return instruction&(1<<26) == 0 && instruction&(3<<22) != 0
}

// gpResultDestination recognizes integer instruction families which write only
// their Rd GPR (apart from architectural flags). Keeping this fact shared by
// the short emission-time and whole-function address proofs prevents one from
// accepting an instruction that needlessly terminates the other.
func gpResultDestination(instruction uint32) (Reg, bool) {
	writesRd := instruction&0x1F000000 == 0x0A000000 || // logical register
		instruction&0x1F000000 == 0x0B000000 || // add/sub register
		instruction&0x1F000000 == 0x11000000 || // add/sub immediate
		instruction&0x1F800000 == 0x12000000 || // logical immediate
		instruction&0x1F800000 == 0x12800000 || // move wide
		instruction&0x1F800000 == 0x13000000 || // bitfield/extract
		instruction&0x1F000000 == 0x1B000000 || // multiply-add/subtract
		instruction&0x1FE00000 == 0x1AC00000 || // two-source data processing
		instruction&0x5FE00000 == 0x5AC00000 || // one-source data processing
		instruction&0x1FE00000 == 0x1A800000 // conditional select
	return Reg(instruction & 31), writesRd
}

func preservesIndexedBase(instruction uint32, base, index Reg) bool {
	writesAddress := func(dst Reg) bool {
		return dst == X16 || dst == base || dst == index
	}
	if instruction&0x3B000000 == 0x39000000 || instruction&0x3B200C00 == 0x38000000 {
		return !loadStoreMayWriteGPR(instruction) || !writesAddress(Reg(instruction&31))
	}
	if instruction&0x3B20FC00 == 0x38206800 {
		return !loadStoreMayWriteGPR(instruction) || !writesAddress(Reg(instruction&31))
	}
	if dst, ok := gpResultDestination(instruction); ok {
		return !writesAddress(dst)
	}
	// Scalar FP-to-FP data-processing ops (FADD/FSUB/FMUL/FDIV/FCMP/FCSEL/FMOV/FMADD)
	// never write any GPR and therefore preserve X16, base, and index.
	if instruction&0xff000000 == 0x1e000000 && instruction&0x0020fc00 != 0x00200000 {
		return true
	}
	if instruction&0xff000000 == 0x1f000000 {
		return true
	}
	return false
}
func (a *Asm) StoreImmIdx(base, index Reg, disp, val int32, size int) {
	// The store value lives in X17 (a nonzero immediate); XZR when zero. X17 is
	// also the scratch register addDispX16 uses to fold a large displacement, so
	// the value must be materialized *after* any X17-clobbering address math —
	// otherwise the store writes the displacement instead of val.
	immSrc := func() Reg {
		if val == 0 {
			return XZR
		}
		if a.AllowSingleNegativeMove32 && size <= 4 && val < 0 && val >= -65536 {
			a.MovImm32(X17, val)
		} else if size == 8 {
			a.MovImm64(X17, uint64(int64(val)))
		} else {
			a.MovImm64(X17, uint64(uint32(val)))
		}
		return X17
	}
	if disp == 0 {
		a.StrIdx(immSrc(), base, index, size)
		return
	}
	a.AddShifted(X16, base, index, 0, false)
	if foldIdxDispEnabled && a.DenseIdxDisp && canStoreDisp(disp, size) {
		// Check the scaled offset before materializing the value. A rejected
		// store would leave a dead X17 load before the fallback address math.
		if a.storeDisp(immSrc(), X16, disp, size) {
			return
		}
	}
	a.addDispX16(disp) // clobbers X17
	a.StrIdx(immSrc(), X16, XZR, size)
}

// FMov is the amd64-legacy alias for a scalar V→V move.
func (a *Asm) FMov(rd, rn Reg, f64 bool) { a.FmovReg(rd, rn, f64) }

// --- Loads / stores: scalar-FP + vector register-offset (unscaled) ---

func (a *Asm) LdrFIdx(dst, base, index Reg, disp int32, f64 bool) {
	if disp == 0 {
		a.word(fbase(f64, 0xBC606800, 0xFC606800) | r(index)<<16 | r(base)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && (a.reuseIndexedBase(base, index) || a.reuseIndexedBaseStablePhase(base, index))
	if !reused {
		a.AddShifted(X16, base, index, 0, false)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp {
		shift := uint(2)
		if f64 {
			shift = 3
		}
		if disp >= 0 && a.ldStrScaled(fbase(f64, 0xBD400000, 0xFD400000), shift, dst, X16, uint32(disp)) {
			return
		}
		if disp >= 0 && a.ldurUnscaled(fbase(f64, 0xBC400000, 0xFC400000), dst, X16, disp, true) {
			return
		}
	}
	a.addDispX16(disp)
	a.word(fbase(f64, 0xBC606800, 0xFC606800) | r(XZR)<<16 | r(X16)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) StrFIdx(base, index, src Reg, disp int32, f64 bool) {
	if disp == 0 {
		a.word(fbase(f64, 0xBC206800, 0xFC206800) | r(index)<<16 | r(base)<<5 | r(src))
		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && (a.reuseIndexedBase(base, index) || a.reuseIndexedBaseStablePhase(base, index))
	if !reused {
		a.AddShifted(X16, base, index, 0, false)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp {
		shift := uint(2)
		if f64 {
			shift = 3
		}
		if disp >= 0 && a.ldStrScaled(fbase(f64, 0xBD000000, 0xFD000000), shift, src, X16, uint32(disp)) {
			return
		}
		if disp >= 0 && a.sturUnscaled(fbase(f64, 0xBC000000, 0xFC000000), src, X16, disp) {
			return
		}
	}
	a.addDispX16(disp)
	a.word(fbase(f64, 0xBC206800, 0xFC206800) | r(XZR)<<16 | r(X16)<<5 | r(src))
}

// StoreIdxUXTW is StoreIdx for a memory32 byte index whose upper register half
// is not known canonical, folding UXTW into the store or address ADD.
func (a *Asm) StoreIdxUXTW(base, index, src Reg, disp int32, size int) {
	if disp == 0 {
		a.StrIdxUXTW(src, base, index, size)
		return
	}
	reused := foldIdxDispEnabled && a.reuseIndexedBaseUXTW(base, index)
	if !reused {
		a.AddExtUXTW(X16, base, index)
	}
	if a.storeDisp(src, X16, disp, size) {
		return
	}
	a.addDispX16(disp)
	a.StrIdx(src, X16, XZR, size)
}

// LdrFIdxUXTW is LdrFIdx for a memory32 byte index whose upper register half
// is not known canonical, folding UXTW into the load or address ADD.
func (a *Asm) LdrFIdxUXTW(dst, base, index Reg, disp int32, f64 bool) {
	if disp == 0 {
		a.FLdrIdxUXTW(dst, base, index, f64)
		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && a.reuseIndexedBaseUXTW(base, index)
	if !reused {
		a.AddExtUXTW(X16, base, index)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp {
		shift := uint(2)
		if f64 {
			shift = 3
		}
		if disp >= 0 && a.ldStrScaled(fbase(f64, 0xBD400000, 0xFD400000), shift, dst, X16, uint32(disp)) {
			return
		}
		if disp >= 0 && a.ldurUnscaled(fbase(f64, 0xBC400000, 0xFC400000), dst, X16, disp, true) {
			return
		}
	}
	a.addDispX16(disp)
	a.word(fbase(f64, 0xBC606800, 0xFC606800) | r(XZR)<<16 | r(X16)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// StrFIdxUXTW is StrFIdx for a memory32 byte index whose upper register half
// is not known canonical, folding UXTW into the store or address ADD.
func (a *Asm) StrFIdxUXTW(base, index, src Reg, disp int32, f64 bool) {
	if disp == 0 {
		a.FStrIdxUXTW(src, base, index, f64)
		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && a.reuseIndexedBaseUXTW(base, index)
	if !reused {
		a.AddExtUXTW(X16, base, index)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp {
		shift := uint(2)
		if f64 {
			shift = 3
		}
		if disp >= 0 && a.ldStrScaled(fbase(f64, 0xBD000000, 0xFD000000), shift, src, X16, uint32(disp)) {
			return
		}
		if disp >= 0 && a.sturUnscaled(fbase(f64, 0xBC000000, 0xFC000000), src, X16, disp) {
			return
		}
	}
	a.addDispX16(disp)
	a.word(fbase(f64, 0xBC206800, 0xFC206800) | r(XZR)<<16 | r(X16)<<5 | r(src))
}

func (a *Asm) LdrQIdx(rt, rn, rm Reg, disp int32) {
	if disp == 0 {
		a.word(0x3CE06800 | r(rm)<<16 | r(rn)<<5 | r(rt))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(rt))
		}

		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && (a.reuseIndexedBase(rn, rm) || a.reuseIndexedBaseStablePhase(rn, rm))
	if !reused {
		a.AddShifted(X16, rn, rm, 0, false)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp && disp >= 0 && a.ldStrScaled(0x3DC00000, 4, rt, X16, uint32(disp)) {
		return
	}
	a.addDispX16(disp)
	a.word(0x3CE06800 | r(XZR)<<16 | r(X16)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}

}
func (a *Asm) StrQIdx(rn, rm, rt Reg, disp int32) {
	if disp == 0 {
		a.word(0x3CA06800 | r(rm)<<16 | r(rn)<<5 | r(rt))
		return
	}
	reused := foldIdxDispEnabled && a.DenseIdxDisp && (a.reuseIndexedBase(rn, rm) || a.reuseIndexedBaseStablePhase(rn, rm))
	if !reused {
		a.AddShifted(X16, rn, rm, 0, false)
	}
	if foldIdxDispEnabled && a.DenseIdxDisp && disp >= 0 && a.ldStrScaled(0x3D800000, 4, rt, X16, uint32(disp)) {
		return
	}
	a.addDispX16(disp)
	a.word(0x3CA06800 | r(XZR)<<16 | r(X16)<<5 | r(rt))
}

func (a *Asm) LdrQIdxUXTW(rt, rn, rm Reg) {
	a.word(0x3CE04800 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}
func (a *Asm) LdrQIdxUXTWScaled(rt, rn, rm Reg) {
	a.word(0x3CE05800 | r(rm)<<16 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}
func (a *Asm) StrQIdxUXTW(rt, rn, rm Reg) {
	a.word(0x3CA04800 | r(rm)<<16 | r(rn)<<5 | r(rt))
}
func (a *Asm) StrQIdxUXTWScaled(rt, rn, rm Reg) {
	a.word(0x3CA05800 | r(rm)<<16 | r(rn)<<5 | r(rt))
}

// LeaSP computes rd = SP + signed off; large offsets can clobber X16.
func (a *Asm) LeaSP(rd Reg, off int32) {
	a.materializeBaseDisp(rd, SP, off)
}

// Grow reserves room for n more bytes without changing the emitted length.
func (a *Asm) Grow(n int) {
	if n <= 0 || cap(a.B)-len(a.B) >= n {
		return
	}
	b := make([]byte, len(a.B), len(a.B)+n)
	copy(b, a.B)
	a.B = b
}

// FLoadDisp / FStoreDisp are amd64-legacy names for scalar-FP spill load/store;
// on arm64 they emit LDR/STR St/Dt with a scaled-imm offset, falling back to
// LDUR/STUR or address materialization in X16 for out-of-range displacements.
func (a *Asm) FLoadDisp(rt, base Reg, disp int32, f64 bool) {
	if regallocCheckEnabled {
		size := 4
		if f64 {
			size = 8
		}
		a.regallocLoad(rt, base, disp, true, size)
	}
	scaledOp, unscaledOp, shift := uint32(0xBD400000), uint32(0xBC400000), uint(2)
	if f64 {
		scaledOp, unscaledOp, shift = 0xFD400000, 0xFC400000, 3
	}
	if a.ldStrScaled(scaledOp, shift, rt, base, uint32(disp)) {
		return
	}
	if disp >= -256 && disp <= 255 {
		a.word(unscaledOp | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(rt))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(rt))
		}
		return
	}
	a.materializeBaseDisp(X16, base, disp)
	a.ldStrScaled(scaledOp, shift, rt, X16, 0)
}
func (a *Asm) FStoreDisp(base Reg, disp int32, rt Reg, f64 bool) {
	if regallocCheckEnabled {
		size := 4
		if f64 {
			size = 8
		}
		a.regallocStore(base, disp, rt, true, size)
	}
	scaledOp, unscaledOp, shift := uint32(0xBD000000), uint32(0xBC000000), uint(2)
	if f64 {
		scaledOp, unscaledOp, shift = 0xFD000000, 0xFC000000, 3
	}
	if a.ldStrScaled(scaledOp, shift, rt, base, uint32(disp)) {
		return
	}
	if disp >= -256 && disp <= 255 {
		a.word(unscaledOp | (uint32(disp)&0x1ff)<<12 | r(base)<<5 | r(rt))
		return
	}
	a.materializeBaseDisp(X16, base, disp)
	a.ldStrScaled(scaledOp, shift, rt, X16, 0)
}

// --- Unscaled signed-offset loads/stores (LDUR/STUR, off in -256..255) ---

func (a *Asm) Ldur64(rt, rn Reg, off int32) {
	if regallocCheckEnabled {
		a.regallocLoad(rt, rn, off, false, 8)
	}

	a.word(0xF8400000 | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}
func (a *Asm) Ldur32(rt, rn Reg, off int32) {
	if regallocCheckEnabled {
		a.regallocLoad(rt, rn, off, false, 4)
	}

	a.word(0xB8400000 | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}
func (a *Asm) Stur64(rt, rn Reg, off int32) {
	if regallocCheckEnabled {
		a.regallocStore(rn, off, rt, false, 8)
	}

	a.word(0xF8000000 | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
}
func (a *Asm) Stur32(rt, rn Reg, off int32) {
	if regallocCheckEnabled {
		a.regallocStore(rn, off, rt, false, 4)
	}

	a.word(0xB8000000 | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
}

// --- Post-indexed immediate loads/stores (off in -256..255): [rn], #off ---

func (a *Asm) LdrPost(rt, rn Reg, off int32, size int, signed, wide bool) {
	if off < -256 || off > 255 {
		panic("arm64: LdrPost displacement out of range")
	}
	if regallocCheckEnabled {
		a.regallocLoad(rt, rn, 0, false, size)
		a.regallocGPWrites(regallocGPMask(rn, true))
	}
	var op uint32
	switch size {
	case 1:
		if !signed {
			op = 0x38400400
		} else if wide {
			op = 0x38800400
		} else {
			op = 0x38C00400
		}
	case 2:
		if !signed {
			op = 0x78400400
		} else if wide {
			op = 0x78800400
		} else {
			op = 0x78C00400
		}
	case 4:
		if signed && wide {
			op = 0xB8800400
		} else {
			op = 0xB8400400
		}
	case 8:
		op = 0xF8400400
	default:
		panic("arm64: invalid LdrPost size")
	}
	a.word(op | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rt, false))
	}
}

func (a *Asm) StrPost(rn Reg, off int32, rt Reg, size int) {
	if off < -256 || off > 255 {
		panic("arm64: StrPost displacement out of range")
	}
	if regallocCheckEnabled {
		a.regallocStore(rn, 0, rt, false, size)
		a.regallocGPWrites(regallocGPMask(rn, true))
	}
	var op uint32
	switch size {
	case 1:
		op = 0x38000400
	case 2:
		op = 0x78000400
	case 4:
		op = 0xB8000400
	case 8:
		op = 0xF8000400
	default:
		panic("arm64: invalid StrPost size")
	}
	a.word(op | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
}

func (a *Asm) FLdrPost(rt, rn Reg, off int32, f64 bool) {
	if off < -256 || off > 255 {
		panic("arm64: FLdrPost displacement out of range")
	}
	sz := 4
	op := uint32(0xBC400400)
	if f64 {
		sz = 8
		op = 0xFC400400
	}
	if regallocCheckEnabled {
		a.regallocLoad(rt, rn, 0, true, sz)
		a.regallocGPWrites(regallocGPMask(rn, true))
	}
	a.word(op | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(rt))
	}
}

func (a *Asm) FStrPost(rn Reg, off int32, rt Reg, f64 bool) {
	if off < -256 || off > 255 {
		panic("arm64: FStrPost displacement out of range")
	}
	sz := 4
	op := uint32(0xBC000400)
	if f64 {
		sz = 8
		op = 0xFC000400
	}
	if regallocCheckEnabled {
		a.regallocStore(rn, 0, rt, true, sz)
		a.regallocGPWrites(regallocGPMask(rn, true))
	}
	a.word(op | (uint32(off)&0x1FF)<<12 | r(rn)<<5 | r(rt))
}

// Nop is the canonical A64 no-op.
func (a *Asm) Nop() { a.word(0xD503201F) }

// ReadDCZID reads the EL0 zeroing permission and cache-block size descriptor.
func (a *Asm) ReadDCZID(dst Reg) {
	a.word(0xD53B00E0 | r(dst))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(dst, false))
	}
}

// ZeroCacheLine requires a permitted DC ZVA block fully inside validated memory.
func (a *Asm) ZeroCacheLine(address Reg) { a.word(0xD50B7420 | r(address)) }

// Nop4 emits four canonical no-ops with one slice-capacity check. Loop-header
// phase padding uses this exact fixed-width run for every admitted poll-free
// loop, so keeping it as one encoder operation avoids four append checks in a
// hot compilation path.
func (a *Asm) Nop4() {
	a.B = append(a.B,
		0x1f, 0x20, 0x03, 0xd5,
		0x1f, 0x20, 0x03, 0xd5,
		0x1f, 0x20, 0x03, 0xd5,
		0x1f, 0x20, 0x03, 0xd5,
	)
}

// Align16 pads the buffer to a 16-byte boundary with NOPs (A64 insns are 4 bytes,
// so the buffer length is always a multiple of 4).
func (a *Asm) Align16() {
	for len(a.B)%16 != 0 {
		a.Nop()
	}
}

// VMovdquLoadDisp / VMovdquStoreDisp are amd64-legacy names the port kept for
// 128-bit spill/restore; on arm64 they are LDR/STR Qt with a scaled-imm offset.
func (a *Asm) VMovdquLoadDisp(dst, base Reg, disp int32)      { a.LdrQ(dst, base, disp) }
func (a *Asm) VMovdquStoreDisp(base Reg, disp int32, src Reg) { a.StrQ(base, disp, src) }

// Csel is the backend width-parameterized conditional select (wide == true →
// 64-bit), matching the width convention used by integer lowering helpers.
func (a *Asm) Csel(rd, rn, rm Reg, c Cond, wide bool) {
	if wide {
		a.Csel64(rd, rn, rm, c)
	} else {
		a.Csel32(rd, rn, rm, c)
	}
}

// Csinc is Rd = cond ? Rn : Rm+1.
func (a *Asm) Csinc(rd, rn, rm Reg, c Cond, wide bool) {
	a.word(wbase(!wide, 0x1A800400, 0x9A800400) | r(rm)<<16 | uint32(c)<<12 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Csinv is Rd = cond ? Rn : ~Rm.
func (a *Asm) Csinv(rd, rn, rm Reg, c Cond, wide bool) {
	a.word(wbase(!wide, 0x5A800000, 0xDA800000) | r(rm)<<16 | uint32(c)<<12 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// Csneg is Rd = cond ? Rn : -Rm.
func (a *Asm) Csneg(rd, rn, rm Reg, c Cond, wide bool) {
	a.word(wbase(!wide, 0x5A800400, 0xDA800400) | r(rm)<<16 | uint32(c)<<12 | r(rn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

// TbzTo emits TBZ rt, #bit, (deltaWords*4) for a known imm14 displacement (-8192..8191).
func (a *Asm) TbzTo(rt Reg, bit uint8, deltaWords int32) {
	b5 := uint32(bit>>5) & 1
	b40 := uint32(bit) & 0x1F
	a.word((b5 << 31) | 0x36000000 | (b40 << 19) | ((uint32(deltaWords) & 0x3FFF) << 5) | r(rt))
}

// TbnzTo emits TBNZ rt, #bit, (deltaWords*4) for a known imm14 displacement (-8192..8191).
func (a *Asm) TbnzTo(rt Reg, bit uint8, deltaWords int32) {
	b5 := uint32(bit>>5) & 1
	b40 := uint32(bit) & 0x1F
	a.word((b5 << 31) | 0x37000000 | (b40 << 19) | ((uint32(deltaWords) & 0x3FFF) << 5) | r(rt))
}

// PatchBranch14 patches a TBZ/TBNZ instruction at byte offset site to jump to
// target. Returns false without modifying bytes if target is unaligned or the
// word displacement is outside [-8192, 8191].
func (a *Asm) PatchBranch14(site, target int) bool {
	diff := target - site
	if diff&3 != 0 {
		return false
	}
	delta := diff / 4
	if delta < -(1<<13) || delta >= (1<<13) {
		return false
	}
	w := (a.wordAt(site) &^ (0x3FFF << 5)) | ((uint32(delta) & 0x3FFF) << 5)
	a.putWord(site, w)
	a.NoteBranchTarget(target)
	return true
}

// NeonMov16b copies a full 128-bit vector: MOV Vd.16b, Vn.16b (ORR Vd,Vn,Vn).
func (a *Asm) NeonMov16b(dst, src Reg) {
	if regallocCheckEnabled {
		a.regallocCopy(dst, src, true, 16)
	}

	a.word(0x4EA01C00 | r(src)<<16 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}

// Cnt8b / Addv8b are the scalar popcnt reduction pieces. The same CNT encoding
// is also the full-vector i8x16.popcnt lowering.
func (a *Asm) Cnt8b(dst, src Reg) {
	a.word(0x4E205800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonCntB(dst, src Reg) { a.Cnt8b(dst, src) }
func (a *Asm) Addv8b(dst, src Reg) {
	a.word(0x0E31B800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAddvB(dst, src Reg) {
	a.word(0x4E31B800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUmaxvB(dst, src Reg) {
	a.word(0x6E30A800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// Horizontal unsigned-min (UMINV) and full-width add (ADDV) reductions across a
// 128-bit vector. UMINV feeds all_true (a lane is zero iff the min lane is
// zero); ADDV feeds bitmask, where every lane has been ANDed to a distinct
// power-of-two weight so the horizontal sum is exactly the sign-bit mask.
func (a *Asm) NeonUminvB(dst, src Reg) {
	a.word(0x6E31A800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // UMINV b, Vn.16b
func (a *Asm) NeonUminvH(dst, src Reg) {
	a.word(0x6E71A800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // UMINV h, Vn.8h
func (a *Asm) NeonUminvS(dst, src Reg) {
	a.word(0x6EB1A800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // UMINV s, Vn.4s
func (a *Asm) NeonAddvH(dst, src Reg) {
	a.word(0x4E71B800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // ADDV h, Vn.8h
func (a *Asm) NeonAddvS(dst, src Reg) {
	a.word(0x4EB1B800 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // ADDV s, Vn.4s
func (a *Asm) NeonBsl16b(dst, n, m Reg) {
	a.word(0x6E601C00 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// --- NEON 16-byte logical ops (float sign-bit manipulation) + float spill aliases ---

func (a *Asm) And16b(dst, n, m Reg) {
	a.word(0x4E201C00 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) Orr16b(dst, n, m Reg) {
	a.word(0x4EA01C00 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) Eor16b(dst, n, m Reg) {
	a.word(0x6E201C00 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAnd16b(dst, n, m Reg) { a.And16b(dst, n, m) }
func (a *Asm) NeonOrr16b(dst, n, m Reg) { a.Orr16b(dst, n, m) }
func (a *Asm) NeonEor16b(dst, n, m Reg) { a.Eor16b(dst, n, m) }
func (a *Asm) NeonNot16b(dst, n Reg) {
	a.word(0x6E205800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAndn16b(dst, n, m Reg) {
	a.word(0x4E601C00 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
	// BIC Vd.16b,Vn.16b,Vm.16b
}

func neonSize(bytes int) uint32 {
	switch bytes {
	case 1:
		return 0
	case 2:
		return 1
	case 4:
		return 2
	case 8:
		return 3
	default:
		panic("arm64: bad NEON lane size")
	}
}

func (a *Asm) neon3(base uint32, bytes int, dst, n, m Reg) {
	a.word(base | neonSize(bytes)<<22 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}

func (a *Asm) NeonAddB(dst, n, m Reg)  { a.neon3(0x4E208400, 1, dst, n, m) }
func (a *Asm) NeonAddH(dst, n, m Reg)  { a.neon3(0x4E208400, 2, dst, n, m) }
func (a *Asm) NeonAddS(dst, n, m Reg)  { a.neon3(0x4E208400, 4, dst, n, m) }
func (a *Asm) NeonAddpS(dst, n, m Reg) { a.neon3(0x4E20BC00, 4, dst, n, m) }
func (a *Asm) NeonAddD(dst, n, m Reg)  { a.neon3(0x4E208400, 8, dst, n, m) }
func (a *Asm) NeonSubB(dst, n, m Reg)  { a.neon3(0x6E208400, 1, dst, n, m) }
func (a *Asm) NeonSubH(dst, n, m Reg)  { a.neon3(0x6E208400, 2, dst, n, m) }
func (a *Asm) NeonSubS(dst, n, m Reg)  { a.neon3(0x6E208400, 4, dst, n, m) }
func (a *Asm) NeonSubD(dst, n, m Reg)  { a.neon3(0x6E208400, 8, dst, n, m) }

func (a *Asm) NeonAddpB(dst, n, m Reg)  { a.neon3(0x4E20BC00, 1, dst, n, m) }
func (a *Asm) NeonAddpH(dst, n, m Reg)  { a.neon3(0x4E20BC00, 2, dst, n, m) }
func (a *Asm) NeonUmaxpS(dst, n, m Reg) { a.neon3(0x6E20A400, 4, dst, n, m) }

// NeonPmull1Q encodes `PMULL Vd.1Q, Vn.1D, Vm.1D` (64x64->128 carryless polynomial multiply, FEAT_PMULL).
func (a *Asm) NeonPmull1Q(dst, n, m Reg) { a.neon3(0x0E20E000, 8, dst, n, m) }

func (a *Asm) NeonSqaddB(dst, n, m Reg) { a.neon3(0x4E200C00, 1, dst, n, m) }
func (a *Asm) NeonSqaddH(dst, n, m Reg) { a.neon3(0x4E200C00, 2, dst, n, m) }
func (a *Asm) NeonUqaddB(dst, n, m Reg) { a.neon3(0x6E200C00, 1, dst, n, m) }
func (a *Asm) NeonUqaddH(dst, n, m Reg) { a.neon3(0x6E200C00, 2, dst, n, m) }
func (a *Asm) NeonSqsubB(dst, n, m Reg) { a.neon3(0x4E202C00, 1, dst, n, m) }
func (a *Asm) NeonSqsubH(dst, n, m Reg) { a.neon3(0x4E202C00, 2, dst, n, m) }
func (a *Asm) NeonUqsubB(dst, n, m Reg) { a.neon3(0x6E202C00, 1, dst, n, m) }
func (a *Asm) NeonUqsubH(dst, n, m Reg) { a.neon3(0x6E202C00, 2, dst, n, m) }

func (a *Asm) NeonCmeqB(dst, n, m Reg) { a.neon3(0x6E208C00, 1, dst, n, m) }
func (a *Asm) NeonCmeqH(dst, n, m Reg) { a.neon3(0x6E208C00, 2, dst, n, m) }
func (a *Asm) NeonCmeqS(dst, n, m Reg) { a.neon3(0x6E208C00, 4, dst, n, m) }
func (a *Asm) NeonCmeqD(dst, n, m Reg) { a.neon3(0x6E208C00, 8, dst, n, m) }
func (a *Asm) NeonCmeqZero(dst, n Reg, bytes int) {
	a.word(0x4E209800 | neonSize(bytes)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonCmgtB(dst, n, m Reg) { a.neon3(0x4E203400, 1, dst, n, m) }
func (a *Asm) NeonCmgtH(dst, n, m Reg) { a.neon3(0x4E203400, 2, dst, n, m) }
func (a *Asm) NeonCmgtS(dst, n, m Reg) { a.neon3(0x4E203400, 4, dst, n, m) }
func (a *Asm) NeonCmgtD(dst, n, m Reg) { a.neon3(0x4E203400, 8, dst, n, m) }
func (a *Asm) NeonCmgeB(dst, n, m Reg) { a.neon3(0x4E203C00, 1, dst, n, m) }
func (a *Asm) NeonCmgeH(dst, n, m Reg) { a.neon3(0x4E203C00, 2, dst, n, m) }
func (a *Asm) NeonCmgeS(dst, n, m Reg) { a.neon3(0x4E203C00, 4, dst, n, m) }
func (a *Asm) NeonCmgeD(dst, n, m Reg) { a.neon3(0x4E203C00, 8, dst, n, m) }
func (a *Asm) NeonCmhiB(dst, n, m Reg) { a.neon3(0x6E203400, 1, dst, n, m) }
func (a *Asm) NeonCmhiH(dst, n, m Reg) { a.neon3(0x6E203400, 2, dst, n, m) }
func (a *Asm) NeonCmhiS(dst, n, m Reg) { a.neon3(0x6E203400, 4, dst, n, m) }
func (a *Asm) NeonCmhsB(dst, n, m Reg) { a.neon3(0x6E203C00, 1, dst, n, m) }
func (a *Asm) NeonCmhsH(dst, n, m Reg) { a.neon3(0x6E203C00, 2, dst, n, m) }
func (a *Asm) NeonCmhsS(dst, n, m Reg) { a.neon3(0x6E203C00, 4, dst, n, m) }

func (a *Asm) NeonSminB(dst, n, m Reg) { a.neon3(0x4E206C00, 1, dst, n, m) }
func (a *Asm) NeonSminH(dst, n, m Reg) { a.neon3(0x4E206C00, 2, dst, n, m) }
func (a *Asm) NeonSminS(dst, n, m Reg) { a.neon3(0x4E206C00, 4, dst, n, m) }
func (a *Asm) NeonUminB(dst, n, m Reg) { a.neon3(0x6E206C00, 1, dst, n, m) }
func (a *Asm) NeonUminH(dst, n, m Reg) { a.neon3(0x6E206C00, 2, dst, n, m) }
func (a *Asm) NeonUminS(dst, n, m Reg) { a.neon3(0x6E206C00, 4, dst, n, m) }
func (a *Asm) NeonSmaxB(dst, n, m Reg) { a.neon3(0x4E206400, 1, dst, n, m) }
func (a *Asm) NeonSmaxH(dst, n, m Reg) { a.neon3(0x4E206400, 2, dst, n, m) }
func (a *Asm) NeonSmaxS(dst, n, m Reg) { a.neon3(0x4E206400, 4, dst, n, m) }
func (a *Asm) NeonUmaxB(dst, n, m Reg) { a.neon3(0x6E206400, 1, dst, n, m) }
func (a *Asm) NeonUmaxH(dst, n, m Reg) { a.neon3(0x6E206400, 2, dst, n, m) }
func (a *Asm) NeonUmaxS(dst, n, m Reg) { a.neon3(0x6E206400, 4, dst, n, m) }

func (a *Asm) NeonUrhaddB(dst, n, m Reg)   { a.neon3(0x6E201400, 1, dst, n, m) }
func (a *Asm) NeonUrhaddH(dst, n, m Reg)   { a.neon3(0x6E201400, 2, dst, n, m) }
func (a *Asm) NeonMulH(dst, n, m Reg)      { a.neon3(0x4E209C00, 2, dst, n, m) }
func (a *Asm) NeonMulS(dst, n, m Reg)      { a.neon3(0x4E209C00, 4, dst, n, m) }
func (a *Asm) NeonMlaS(dst, n, m Reg)      { a.neon3(0x4E209400, 4, dst, n, m) }
func (a *Asm) NeonSqdmulhS(dst, n, m Reg)  { a.neon3(0x4E20B400, 4, dst, n, m) }
func (a *Asm) NeonSqrdmulhH(dst, n, m Reg) { a.neon3(0x6E20B400, 2, dst, n, m) }
func (a *Asm) NeonHaddH(dst, n, m Reg)     { a.neon3(0x4E20BC00, 2, dst, n, m) }
func (a *Asm) NeonHaddS(dst, n, m Reg)     { a.neon3(0x4E20BC00, 4, dst, n, m) }
func (a *Asm) NeonSaddlpHfromB(dst, n Reg) {
	a.word(0x4E202800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUaddlpHfromB(dst, n Reg) {
	a.word(0x6E202800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSaddlpSfromH(dst, n Reg) {
	a.word(0x4E602800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUaddlpSfromH(dst, n Reg) {
	a.word(0x6E602800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtlHfromB(dst, n Reg) {
	a.word(0x0F08A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtl2HfromB(dst, n Reg) {
	a.word(0x4F08A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtlHfromB(dst, n Reg) {
	a.word(0x2F08A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtl2HfromB(dst, n Reg) {
	a.word(0x6F08A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtlSfromH(dst, n Reg) {
	a.word(0x0F10A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtl2SfromH(dst, n Reg) {
	a.word(0x4F10A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtlSfromH(dst, n Reg) {
	a.word(0x2F10A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtl2SfromH(dst, n Reg) {
	a.word(0x6F10A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtlDfromS(dst, n Reg) {
	a.word(0x0F20A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSxtl2DfromS(dst, n Reg) {
	a.word(0x4F20A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtlDfromS(dst, n Reg) {
	a.word(0x2F20A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUxtl2DfromS(dst, n Reg) {
	a.word(0x6F20A400 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMaddwd is a deprecated legacy stub that encodes MUL Vd.8H, Vn.8H, Vm.8H
// (not widening PMADDWD). For i32x4.dot_i16x8_s, use NeonSmullSfromH/
// NeonSmull2SfromH followed by NeonAddpS.
func (a *Asm) NeonMaddwd(dst, n, m Reg) { a.neon3(0x4E209C00, 2, dst, n, m) }
func (a *Asm) NeonSmullHfromB(dst, n, m Reg) {
	a.word(0x0E20C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmull2HfromB(dst, n, m Reg) {
	a.word(0x4E20C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmullHfromB(dst, n, m Reg) {
	a.word(0x2E20C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmull2HfromB(dst, n, m Reg) {
	a.word(0x6E20C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmullSfromH(dst, n, m Reg) {
	a.word(0x0E60C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmull2SfromH(dst, n, m Reg) {
	a.word(0x4E60C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmullSfromH(dst, n, m Reg) {
	a.word(0x2E60C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmull2SfromH(dst, n, m Reg) {
	a.word(0x6E60C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmullDfromS(dst, n, m Reg) {
	a.word(0x0EA0C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmull2DfromS(dst, n, m Reg) {
	a.word(0x4EA0C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmullDfromS(dst, n, m Reg) {
	a.word(0x2EA0C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmull2DfromS(dst, n, m Reg) {
	a.word(0x6EA0C000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSmullDQ(dst, n, m Reg) { a.neon3(0x0E20C000, 4, dst, n, m) }
func (a *Asm) NeonUmullDQ(dst, n, m Reg) { a.neon3(0x2E20C000, 4, dst, n, m) }
func (a *Asm) NeonSqxtnBfromH(dst, n Reg) {
	a.word(0x0E214800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtn2BfromH(dst, n Reg) {
	a.word(0x4E214800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtunBfromH(dst, n Reg) {
	a.word(0x2E212800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtun2BfromH(dst, n Reg) {
	a.word(0x6E212800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtnHfromS(dst, n Reg) {
	a.word(0x0E614800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtn2HfromS(dst, n Reg) {
	a.word(0x4E614800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtunHfromS(dst, n Reg) {
	a.word(0x2E612800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtun2HfromS(dst, n Reg) {
	a.word(0x6E612800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonSqxtnSfromD(dst, n Reg) {
	a.word(0x0EA14800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUqxtnSfromD(dst, n Reg) {
	a.word(0x2EA14800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

func (a *Asm) NeonAbsB(dst, n Reg) {
	a.word(0x4E20B800 | neonSize(1)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAbsH(dst, n Reg) {
	a.word(0x4E20B800 | neonSize(2)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAbsS(dst, n Reg) {
	a.word(0x4E20B800 | neonSize(4)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonAbsD(dst, n Reg) {
	a.word(0x4E20B800 | neonSize(8)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUabd16b(dst, n, m Reg) { // UABD Vd.16B, Vn.16B, Vm.16B
	a.word(0x6E207400 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUaddlv16b(dst, n Reg) { // UADDLV Hd, Vn.16B
	a.word(0x6E303800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonNegB(dst, n Reg) {
	a.word(0x6E20B800 | neonSize(1)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonNegH(dst, n Reg) {
	a.word(0x6E20B800 | neonSize(2)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonNegS(dst, n Reg) {
	a.word(0x6E20B800 | neonSize(4)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonNegD(dst, n Reg) {
	a.word(0x6E20B800 | neonSize(8)<<22 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

func (a *Asm) NeonUshlB(dst, n, m Reg)  { a.neon3(0x6E204400, 1, dst, n, m) }
func (a *Asm) NeonUshlH(dst, n, m Reg)  { a.neon3(0x6E204400, 2, dst, n, m) }
func (a *Asm) NeonUshlS(dst, n, m Reg)  { a.neon3(0x6E204400, 4, dst, n, m) }
func (a *Asm) NeonUshlD(dst, n, m Reg)  { a.neon3(0x6E204400, 8, dst, n, m) }
func (a *Asm) NeonSshrvB(dst, n, m Reg) { a.neon3(0x4E204400, 1, dst, n, m) }
func (a *Asm) NeonSshrvH(dst, n, m Reg) { a.neon3(0x4E204400, 2, dst, n, m) }
func (a *Asm) NeonSshrvS(dst, n, m Reg) { a.neon3(0x4E204400, 4, dst, n, m) }
func (a *Asm) NeonUshrvB(dst, n, m Reg) { a.neon3(0x6E204400, 1, dst, n, m) }
func (a *Asm) NeonUshrvH(dst, n, m Reg) { a.neon3(0x6E204400, 2, dst, n, m) }
func (a *Asm) NeonUshrvS(dst, n, m Reg) { a.neon3(0x6E204400, 4, dst, n, m) }
func (a *Asm) NeonUshrvD(dst, n, m Reg) { a.neon3(0x6E204400, 8, dst, n, m) }
func (a *Asm) NeonSshrvD(dst, n, m Reg) { a.neon3(0x4E204400, 8, dst, n, m) } // SSHL.2D (negate count for asr)

// Helpers for the i64x2.mul widening recombine (NEON has no MUL.2D).
func (a *Asm) NeonRev64S(dst, n Reg) {
	a.word(0x4EA00800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // REV64 Vd.4S,Vn.4S
func (a *Asm) NeonXtnBfromH(dst, n Reg) {
	a.word(0x0E212800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // XTN Vd.8B,Vn.8H
func (a *Asm) NeonXtnHfromS(dst, n Reg) {
	a.word(0x0E612800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // XTN Vd.4H,Vn.4S
func (a *Asm) NeonXtn2HfromS(dst, n Reg) {
	a.word(0x4E612800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // XTN2 Vd.8H,Vn.4S
func (a *Asm) NeonXtnSfromD(dst, n Reg) {
	a.word(0x0EA12800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // XTN Vd.2S,Vn.2D
func (a *Asm) NeonXtn2SfromD(dst, n Reg) {
	a.word(0x4EA12800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // XTN2 Vd.4S,Vn.2D
func (a *Asm) NeonUaddlpDfromS(dst, n Reg) {
	a.word(0x6EA02800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
} // UADDLP Vd.2D,Vn.4S
// NeonUadalpDfromS widens unsigned adjacent i32 pairs, then adds each
// full-precision pair sum to its modular i64 accumulator lane.
func (a *Asm) NeonUadalpDfromS(dst, n Reg) {
	a.word(0x6EA06800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonSadalpDfromS widens signed adjacent i32 pairs, then adds each
// full-precision pair sum to its modular i64 accumulator lane.
func (a *Asm) NeonSadalpDfromS(dst, n Reg) {
	a.word(0x4EA06800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) neonLeftShift(bytes int, dst, n Reg, shift uint8) {
	_ = neonSize(bytes)
	esize := uint32(bytes * 8)
	if uint32(shift) >= esize {
		panic("arm64: NEON left shift amount out of range")
	}
	imm := esize + uint32(shift)
	a.word(0x4F005400 | (imm&0x7F)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonShlB(dst, n Reg, shift uint8) { a.neonLeftShift(1, dst, n, shift) }
func (a *Asm) NeonShlH(dst, n Reg, shift uint8) { a.neonLeftShift(2, dst, n, shift) }
func (a *Asm) NeonShlS(dst, n Reg, shift uint8) { a.neonLeftShift(4, dst, n, shift) }
func (a *Asm) NeonShlD(dst, n Reg, shift uint8) { a.neonLeftShift(8, dst, n, shift) }
func (a *Asm) NeonSliS(dst, n Reg, shift uint8) {
	if shift >= 32 {
		panic("arm64: NEON shift-left-and-insert amount out of range")
	}
	imm := 32 + uint32(shift)
	a.word(0x6F005400 | (imm&0x7F)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmlalDfromS(dst, n, m Reg) { // UMLAL Vd.2D,Vn.2S,Vm.2S (Vd += widen(n)*widen(m))
	a.word(0x2EA08000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmlal2DfromS(dst, n, m Reg) { // UMLAL2 Vd.2D,Vn.4S,Vm.4S (Vd += widen_hi(n)*widen_hi(m))
	a.word(0x6EA08000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}

func (a *Asm) neonRightShift(base uint32, bytes int, dst, n Reg, shift uint8) {
	_ = neonSize(bytes)
	esize := uint32(bytes * 8)
	if shift == 0 || uint32(shift) > esize {
		panic("arm64: NEON right shift amount out of range")
	}
	imm := 2*esize - uint32(shift)
	a.word(base | (imm&0x7F)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonSshrB(dst, n Reg, shift uint8) { a.neonRightShift(0x4F000400, 1, dst, n, shift) }
func (a *Asm) NeonSshrH(dst, n Reg, shift uint8) { a.neonRightShift(0x4F000400, 2, dst, n, shift) }
func (a *Asm) NeonSshrS(dst, n Reg, shift uint8) { a.neonRightShift(0x4F000400, 4, dst, n, shift) }
func (a *Asm) NeonSshrD(dst, n Reg, shift uint8) { a.neonRightShift(0x4F000400, 8, dst, n, shift) }
func (a *Asm) NeonUshrB(dst, n Reg, shift uint8) { a.neonRightShift(0x6F000400, 1, dst, n, shift) }
func (a *Asm) NeonUshrH(dst, n Reg, shift uint8) { a.neonRightShift(0x6F000400, 2, dst, n, shift) }
func (a *Asm) NeonUshrS(dst, n Reg, shift uint8) { a.neonRightShift(0x6F000400, 4, dst, n, shift) }
func (a *Asm) NeonUshrD(dst, n Reg, shift uint8) { a.neonRightShift(0x6F000400, 8, dst, n, shift) }
func (a *Asm) NeonRev32H(dst, n Reg) {
	a.word(0x6E600800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

func (a *Asm) NeonZip1B(dst, n, m Reg) { a.neon3(0x4E003800, 1, dst, n, m) }
func (a *Asm) NeonUzp1B(dst, n, m Reg) { a.neon3(0x4E001800, 1, dst, n, m) }
func (a *Asm) NeonUzp2B(dst, n, m Reg) { a.neon3(0x4E005800, 1, dst, n, m) }
func (a *Asm) NeonUzp1H(dst, n, m Reg) { a.neon3(0x4E001800, 2, dst, n, m) }
func (a *Asm) NeonUzp2H(dst, n, m Reg) { a.neon3(0x4E005800, 2, dst, n, m) }
func (a *Asm) NeonUzp1S(dst, n, m Reg) { a.neon3(0x4E001800, 4, dst, n, m) }
func (a *Asm) NeonUzp2S(dst, n, m Reg) { a.neon3(0x4E005800, 4, dst, n, m) }
func (a *Asm) NeonTrn1B(dst, n, m Reg) { a.neon3(0x4E002800, 1, dst, n, m) }
func (a *Asm) NeonTrn2B(dst, n, m Reg) { a.neon3(0x4E006800, 1, dst, n, m) }
func (a *Asm) NeonTrn1H(dst, n, m Reg) { a.neon3(0x4E002800, 2, dst, n, m) }
func (a *Asm) NeonTrn2H(dst, n, m Reg) { a.neon3(0x4E006800, 2, dst, n, m) }
func (a *Asm) NeonTrn1S(dst, n, m Reg) { a.neon3(0x4E002800, 4, dst, n, m) }
func (a *Asm) NeonTrn2S(dst, n, m Reg) { a.neon3(0x4E006800, 4, dst, n, m) }
func (a *Asm) NeonZip1H(dst, n, m Reg) { a.neon3(0x4E003800, 2, dst, n, m) }
func (a *Asm) NeonZip1S(dst, n, m Reg) { a.neon3(0x4E003800, 4, dst, n, m) }
func (a *Asm) NeonZip1D(dst, n, m Reg) { a.neon3(0x4E003800, 8, dst, n, m) }
func (a *Asm) NeonZip2B(dst, n, m Reg) { a.neon3(0x4E007800, 1, dst, n, m) }
func (a *Asm) NeonZip2H(dst, n, m Reg) { a.neon3(0x4E007800, 2, dst, n, m) }
func (a *Asm) NeonZip2S(dst, n, m Reg) { a.neon3(0x4E007800, 4, dst, n, m) }
func (a *Asm) NeonZip2D(dst, n, m Reg) { a.neon3(0x4E007800, 8, dst, n, m) }

func neonImm5(bytes int, lane byte) uint32 {
	sz := neonSize(bytes)
	if int(lane) >= 16/bytes {
		panic("arm64: NEON lane index out of range")
	}
	return (uint32(lane) << uint(sz+1)) | (1 << sz)
}
func (a *Asm) NeonInsB(dst, rn Reg, lane byte) {
	a.word(0x4E001C00 | neonImm5(1, lane)<<16 | r(rn)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonInsH(dst, rn Reg, lane byte) {
	a.word(0x4E001C00 | neonImm5(2, lane)<<16 | r(rn)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonInsS(dst, rn Reg, lane byte) {
	a.word(0x4E001C00 | neonImm5(4, lane)<<16 | r(rn)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonInsD(dst, rn Reg, lane byte) {
	a.word(0x4E001C00 | neonImm5(8, lane)<<16 | r(rn)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonUmovB(rd, vn Reg, lane byte) {
	a.word(0x0E003C00 | neonImm5(1, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) NeonSmovB(rd, vn Reg, lane byte) {
	a.word(0x0E002C00 | neonImm5(1, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) NeonUmovH(rd, vn Reg, lane byte) {
	a.word(0x0E003C00 | neonImm5(2, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) NeonSmovH(rd, vn Reg, lane byte) {
	a.word(0x0E002C00 | neonImm5(2, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) NeonUmovS(rd, vn Reg, lane byte) {
	a.word(0x0E003C00 | neonImm5(4, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}
func (a *Asm) NeonUmovD(rd, vn Reg, lane byte) {
	a.word(0x4E003C00 | neonImm5(8, lane)<<16 | r(vn)<<5 | r(rd))
	if regallocCheckEnabled {
		a.regallocGPWrites(regallocGPMask(rd, false))
	}
}

func (a *Asm) NeonDupB(dst, src Reg) {
	a.word(0x4E010400 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupH(dst, src Reg) {
	a.word(0x4E020400 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupS(dst, src Reg) {
	a.word(0x4E040400 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupD(dst, src Reg) {
	a.word(0x4E080400 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupGprB(dst, src Reg) {
	a.word(0x4E010C00 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupGprH(dst, src Reg) {
	a.word(0x4E020C00 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupGprS(dst, src Reg) {
	a.word(0x4E040C00 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonDupGprD(dst, src Reg) {
	a.word(0x4E080C00 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMoviB broadcasts an eight-bit immediate to all sixteen byte lanes.
func (a *Asm) NeonMoviB(dst Reg, imm uint8) {
	a.word(0x4F00E400 | uint32(imm&0xe0)<<11 | uint32(imm&0x1f)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMoviH broadcasts an 8-bit immediate (optionally shifted left by 8) to all eight 16-bit lanes.
func (a *Asm) NeonMoviH(dst Reg, imm uint8, lsl8 bool) {
	base := uint32(0x4F008400)
	if lsl8 {
		base = 0x4F00A400
	}
	a.word(base | uint32(imm&0xe0)<<11 | uint32(imm&0x1f)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMvniH broadcasts the bitwise NOT of an 8-bit immediate (optionally shifted left by 8) to all eight 16-bit lanes.
func (a *Asm) NeonMvniH(dst Reg, imm uint8, lsl8 bool) {
	base := uint32(0x6F008400)
	if lsl8 {
		base = 0x6F00A400
	}
	a.word(base | uint32(imm&0xe0)<<11 | uint32(imm&0x1f)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMoviS broadcasts an 8-bit immediate shifted left by shiftBytes*8 (0,8,16,24) to all four 32-bit lanes.
func (a *Asm) NeonMoviS(dst Reg, imm uint8, shiftBytes uint8) {
	a.word(0x4F000400 | uint32(shiftBytes&3)<<13 | uint32(imm&0xe0)<<11 | uint32(imm&0x1f)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

// NeonMvniS broadcasts the bitwise NOT of an 8-bit immediate shifted left by shiftBytes*8 to all four 32-bit lanes.
func (a *Asm) NeonMvniS(dst Reg, imm uint8, shiftBytes uint8) {
	a.word(0x6F000400 | uint32(shiftBytes&3)<<13 | uint32(imm&0xe0)<<11 | uint32(imm&0x1f)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}

func (a *Asm) NeonDupLaneS(dst, src Reg, lane byte) {
	a.word(0x4E000400 | neonImm5(4, lane)<<16 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonDupLaneD(dst, src Reg, lane byte) {
	a.word(0x4E000400 | neonImm5(8, lane)<<16 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonInsLaneS(dst Reg, lane byte, src Reg) {
	a.word(0x6E000400 | neonImm5(4, lane)<<16 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonInsLaneSFrom(dst Reg, lane byte, src Reg, srcLane byte) {
	a.word(0x6E000400 | neonImm5(4, lane)<<16 | uint32(srcLane&3)<<13 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonInsLaneD(dst Reg, lane byte, src Reg) {
	a.word(0x6E000400 | neonImm5(8, lane)<<16 | r(src)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonTbl(dst, table, idx Reg) {
	a.word(0x4E000000 | r(idx)<<16 | r(table)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
	// TBL Vd.16b,{Vn.16b},Vm.16b
}
func (a *Asm) NeonExt16b(dst, lo, hi Reg, offset byte) {
	a.word(0x6E000000 | r(hi)<<16 | (uint32(offset)&15)<<11 | r(lo)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonPshufS(dst, src Reg, imm byte) {
	if imm == 0xe4 {
		if r(dst) != r(src) {
			a.NeonMov16b(dst, src)
		}
		return
	}
	first := imm & 3
	if r(dst) == r(src) {
		if imm != first*0x55 {
			panic("NeonPshufS needs a separate source; use NeonPshufSWithScratch")
		}
		a.NeonDupLaneS(dst, src, first)
		return
	}
	a.NeonDupLaneS(dst, src, first)
	for lane := byte(1); lane < 4; lane++ {
		selected := (imm >> (2 * lane)) & 3
		if selected != first {
			a.NeonInsLaneSFrom(dst, lane, src, selected)
		}
	}
}

// NeonPshufSWithScratch permits an in-place shuffle without clobbering source lanes.
// The caller owns scratch, whose encoded register must differ from dst and src.
func (a *Asm) NeonPshufSWithScratch(dst, src, scratch Reg, imm byte) {
	if r(scratch) == r(dst) || r(scratch) == r(src) {
		panic("NeonPshufS scratch overlaps an operand")
	}
	if r(dst) == r(src) {
		a.NeonMov16b(scratch, src)
		src = scratch
	}
	a.NeonPshufS(dst, src, imm)
}

// NeonMovemaskB extracts the high bit of each byte into a 16-bit mask.
// X16 and X17 are the encoder's reserved scratch registers.
func (a *Asm) NeonMovemaskB(dst, src Reg) {
	if r(dst) == r(X16) || r(dst) == r(X17) {
		panic("NeonMovemaskB destination overlaps scratch")
	}
	a.FmovToGpr(dst, src, true)
	a.NeonUmovD(X16, src, 1)
	a.AndImm64(dst, dst, 0x8080808080808080)
	a.AndImm64(X16, X16, 0x8080808080808080)
	a.MovImm64(X17, 0x0002040810204081)
	a.Mul64(dst, dst, X17)
	a.Mul64(X16, X16, X17)
	a.LsrImm(dst, dst, 56, false)
	a.LsrImm(X16, X16, 56, false)
	a.LslImm(X16, X16, 8, true)
	a.Orr32(dst, dst, X16)
}

func (a *Asm) NeonFadd(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4E20D400, 0x4E60D400) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFsub(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4EA0D400, 0x4EE0D400) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFmul(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x6E20DC00, 0x6E60DC00) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}

// NeonFmulElemS encodes FMUL Vd.4S, Vn.4S, Vm.S[0].
func (a *Asm) NeonFmulElemS(dst, n, m Reg) {
	a.word(0x4F809000 | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFmla(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4E20CC00, 0x4E60CC00) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFmls(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4EA0CC00, 0x4EE0CC00) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFdiv(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x6E20FC00, 0x6E60FC00) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFmax(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4E20F400, 0x4E60F400) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFmin(dst, n, m Reg, f64 bool) {
	a.word(fbase(f64, 0x4EA0F400, 0x4EE0F400) | r(m)<<16 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFabs(dst, n Reg, f64 bool) {
	a.word(fbase(f64, 0x4EA0F800, 0x4EE0F800) | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFneg(dst, n Reg, f64 bool) {
	a.word(fbase(f64, 0x6EA0F800, 0x6EE0F800) | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFsqrt(dst, n Reg, f64 bool) {
	a.word(fbase(f64, 0x6EA1F800, 0x6EE1F800) | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}

}
func (a *Asm) NeonFcvtnSfromD(dst, n Reg) {
	a.word(0x0E616800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFcvtlDfromS(dst, n Reg) {
	a.word(0x0E617800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonScvtfSfromS(dst, n Reg) {
	a.word(0x4E21D800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUcvtfSfromS(dst, n Reg) {
	a.word(0x6E21D800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonScvtfDfromD(dst, n Reg) {
	a.word(0x4E61D800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonUcvtfDfromD(dst, n Reg) {
	a.word(0x6E61D800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFcvtzsSfromS(dst, n Reg) {
	a.word(0x4EA1B800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFcvtzuSfromS(dst, n Reg) {
	a.word(0x6EA1B800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFcvtzsDfromD(dst, n Reg) {
	a.word(0x4EE1B800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFcvtzuDfromD(dst, n Reg) {
	a.word(0x6EE1B800 | r(n)<<5 | r(dst))
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
func (a *Asm) NeonFrint(dst, n Reg, f64 bool, mode byte) {
	switch mode {
	case 'n':
		a.word(fbase(f64, 0x4E218800, 0x4E618800) | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 'm':
		a.word(fbase(f64, 0x4E219800, 0x4E619800) | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 'p':
		a.word(fbase(f64, 0x4EA18800, 0x4EE18800) | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 'z':
		a.word(fbase(f64, 0x4EA19800, 0x4EE19800) | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	default:
		panic("arm64: invalid neon frint mode")
	}
}
func (a *Asm) NeonFcmp(dst, n, m Reg, f64 bool, pred byte) {
	switch pred {
	case 0x00: // eq
		a.word(fbase(f64, 0x4E20E400, 0x4E60E400) | r(m)<<16 | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 0x11: // lt
		a.word(fbase(f64, 0x6EA0E400, 0x6EE0E400) | r(n)<<16 | r(m)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 0x12: // le
		a.word(fbase(f64, 0x6E20E400, 0x6E60E400) | r(n)<<16 | r(m)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 0x1d: // ge
		a.word(fbase(f64, 0x6E20E400, 0x6E60E400) | r(m)<<16 | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	case 0x1e: // gt
		a.word(fbase(f64, 0x6EA0E400, 0x6EE0E400) | r(m)<<16 | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	default:
		// neq/unordered placeholder: invert eq with all-ones mask using dst as temp.
		a.word(fbase(f64, 0x4E20E400, 0x4E60E400) | r(m)<<16 | r(n)<<5 | r(dst))
		if regallocCheckEnabled {
			a.regallocFPWrites(uint32(1) << r(dst))
		}

	}
}

// LdrF / StrF load/store a scalar float spill slot (always the 64-bit D form —
// the frame slot is 8 bytes; an f32 lives in the low 32).
func (a *Asm) LdrF(rt, base Reg, disp int32, f64 bool) {
	if f64 {
		a.LdrD(rt, base, disp)
	} else {
		a.LdrS(rt, base, disp)
	}
}
func (a *Asm) StrF(base Reg, disp int32, rt Reg, f64 bool) {
	if f64 {
		a.StrD(base, disp, rt)
	} else {
		a.StrS(base, disp, rt)
	}
}

// MovImm32 materializes a 32-bit constant into the low half of rd (upper zero).
func (a *Asm) MovImm32(rd Reg, val int32) {
	u := uint32(val)
	if a.DisableCompactMoveImmediate32 {
		if a.AllowSingleNegativeMove32 && u >= 0xffff0000 {
			a.Movn32(rd, ^uint16(u), 0)
			a.SingleNegativeMoves32++
			return
		}
		a.MovImm64(rd, uint64(u))
		return
	}
	if u <= 0xffff {
		shift := uint32(0)
		if u == 0 {
			shift = 1 // Preserve the existing zero encoding.
		}
		a.Movz32(rd, uint16(u), shift)
		return
	}
	if u > 0xffff0000 {
		a.Movn32(rd, uint16(^u), 0)
		a.CompactMoveImmediates32++
		return
	}
	lo, hi := uint16(u), uint16(u>>16)
	zeros, ones := 0, 0
	for _, h := range [...]uint16{lo, hi} {
		if h == 0 {
			zeros++
		} else if h == 0xffff {
			ones++
		}
	}
	zWords, nWords := 2-zeros, 2-ones
	if zWords == 0 {
		zWords = 1
	}
	if nWords == 0 {
		nWords = 1
	}
	wideWords := min(zWords, nWords)
	if wideWords > 1 && !a.DisableLogicalMoveImmediate && a.OrrImm32(rd, XZR, u) {
		a.LogicalMoveImmediates++
		return
	}
	if nWords < zWords {
		if lo != 0xffff {
			a.Movn32(rd, ^lo, 0)
			if hi != 0xffff {
				a.Movk32(rd, hi, 1)
			}
		} else if hi != 0xffff {
			a.Movn32(rd, ^hi, 1)
		} else {
			a.Movn32(rd, 0, 0)
		}
		a.CompactMoveImmediates32++
	} else {
		if lo != 0 {
			a.Movz32(rd, lo, 0)
			if hi != 0 {
				a.Movk32(rd, hi, 1)
			}
		} else {
			a.Movz32(rd, hi, 1)
		}
	}
}

// NeonRecipe inserts registers into a vector recipe. For two-register forms
// the third register is zero, leaving that instruction's fixed bits intact.
func (a *Asm) NeonRecipe(word uint32, dst, n, m Reg) {
	a.word(word | r(dst) | r(n)<<5 | r(m)<<16)
	if regallocCheckEnabled {
		a.regallocFPWrites(uint32(1) << r(dst))
	}
}
