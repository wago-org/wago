// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package amd64

// SSE/scalar-float encoders. XMM registers reuse Reg indices 0..15.

func sdPrefix(f64 bool) byte {
	if f64 {
		return 0xF2
	}
	return 0xF3
}

func (a *Asm) sseRR(prefix, op byte, reg, rm Reg, w bool) {
	a.sseMapRR(sseFormat(prefix, 0, w), op, reg, rm)
}

func (a *Asm) sseRRI(format uint32, op byte, reg, rm Reg, imm byte) {
	a.sseMapRR(format, op, reg, rm)
	a.emit(imm)
}

// SseRR exposes the raw two-operand SSE reg,reg encoder for op bytes without a
// dedicated helper (e.g. orps/andps/xorps used by float min/max/neg/copysign).
func (a *Asm) SseRR(prefix, op byte, reg, rm Reg, w bool) { a.sseRR(prefix, op, reg, rm, w) }

// SseMapRR encodes a legacy SSE register instruction. opcodeMap is zero for
// the 0F map, or 0x38/0x3A for the corresponding three-byte opcode map.
func (a *Asm) SseMapRR(prefix, opcodeMap, op byte, reg, rm Reg) {
	a.sseMapRR(sseFormat(prefix, opcodeMap, false), op, reg, rm)
}

// sseFormat packs the mandatory prefix, opcode map and REX.W. Keeping
// the shared register encoders within six parameters avoids stack arguments
// in TinyGo, including the immediate form.
func sseFormat(prefix, opcodeMap byte, w bool) uint32 {
	format := uint32(prefix) | uint32(opcodeMap)<<8
	if w {
		format |= 1 << 16
	}
	return format
}

//go:noinline
func (a *Asm) sseMapRR(format uint32, op byte, reg, rm Reg) {
	// Only covered move opcodes establish transfers; arithmetic remains trusted.
	if regallocCheckEnabled {
		if byte(format>>8) == 0 && (op == 0x28 || op == 0x6f) {
			a.regallocCopy(reg, rm, true, 16)
		}
	}
	if regallocCheckEnabled {
		a.regallocGPSSE(byte(format), byte(format>>8), op, reg, rm, false)
		a.regallocFPSSE(byte(format), byte(format>>8), op, reg, rm, false)
		regallocScalarFP(a, byte(format), byte(format>>8), op, reg, 0, false)
	}

	prefix, opcodeMap, w := byte(format), byte(format>>8), format&(1<<16) != 0
	if prefix != 0 {
		a.emit(prefix)
	}
	if w || reg >= 8 || rm >= 8 {
		a.emit(a.rex(w, reg >= 8, false, rm >= 8))
	}
	code := [4]byte{0x0F, opcodeMap, op, 0xC0 | byte(reg&7)<<3 | byte(rm&7)}
	start := 0
	if opcodeMap == 0 {
		start = 1
		code[1] = 0x0F
	}
	a.emit(code[start:]...)
}

func (a *Asm) SseMapRRI(prefix, opcodeMap, op byte, reg, rm Reg, imm byte) {
	a.sseRRI(sseFormat(prefix, opcodeMap, false), op, reg, rm, imm)
}

func (a *Asm) FAdd(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x58, dst, src, false) }
func (a *Asm) FSub(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x5C, dst, src, false) }
func (a *Asm) FMul(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x59, dst, src, false) }
func (a *Asm) FDiv(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x5E, dst, src, false) }
func (a *Asm) FMin(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x5D, dst, src, false) }
func (a *Asm) FMax(dst, src Reg, f64 bool)  { a.sseRR(sdPrefix(f64), 0x5F, dst, src, false) }
func (a *Asm) FSqrt(dst, src Reg, f64 bool) { a.sseRR(sdPrefix(f64), 0x51, dst, src, false) }

func (a *Asm) FMov(dst, src Reg, f64 bool) {
	if regallocCheckEnabled {
		a.regallocCopy(dst, src, true, regallocWidth(f64))
	}
	a.sseRR(sdPrefix(f64), 0x10, dst, src, false)
}

// --- VEX 3-operand (AVX) forms -------------------------------------------------
//
// The non-destructive `dst = op(src1, src2)` encoding lets a float op read both
// operands directly and write a distinct destination, avoiding the movsd-to-scratch
// that legacy 2-operand SSE needs to preserve an operand. Callers select these
// forms only when AVX and its OS register state are available. Always use the
// 3-byte VEX form (0xC4) so instruction layout stays stable across register choices.

// vexPP is the VEX pp field for scalar F2 (f64) / F3 (f32) ops.
func vexPP(f64 bool) byte {
	if f64 {
		return 0b11 // F2
	}
	return 0b10 // F3
}

const (
	vexMap0F   byte = 0b00001
	vexMap0F38 byte = 0b00010
	vexMap0F3A byte = 0b00011
)

// vex3RRR emits a 3-byte-VEX 0F-map op in 3-operand register form: reg=dst,
// vvvv=src1, rm=src2. pp selects the implied legacy prefix (0=none,1=66,2=F3,3=F2).
func (a *Asm) vex3RRR(pp, op byte, dst, src1, src2 Reg) {
	a.vex3RRRMap(vexMap0F, pp, op, dst, src1, src2)
}

// vex3RRRMap emits a 3-byte VEX.128 register form: reg=dst, vvvv=src1,
// rm=src2. opcodeMap is the VEX m-mmmm field (1=0F, 2=0F38, 3=0F3A).
// pp selects the implied legacy prefix (0=none, 1=66, 2=F3, 3=F2). W=0 and L=0
// are fixed because wago's SIMD baseline uses 128-bit XMM encodings here.
func (a *Asm) vex3RRRMap(opcodeMap, pp, op byte, dst, src1, src2 Reg) {
	a.vex3RRRMapL(opcodeMap, pp, op, dst, src1, src2, 0)
}

func (a *Asm) vex3RRRMapL(opcodeMap, pp, op byte, dst, src1, src2 Reg, l byte) {
	a.vexRR(vexFormat(opcodeMap, pp, l, false), op, dst, src1, src2)
}

// vexFormat holds the fixed bits of VEX bytes 1 and 2. Register fields are
// filled by the shared encoder. The compact value keeps calls in registers.
func vexFormat(opcodeMap, pp, l byte, w bool) uint16 {
	byte2 := pp&3 | (l&1)<<2
	if w {
		byte2 |= 0x80
	}
	return uint16(opcodeMap&0x1f) | uint16(byte2)<<8
}

//go:noinline
func (a *Asm) vexRR(format uint16, op byte, dst, src1, src2 Reg) {
	if regallocCheckEnabled {
		a.regallocGPVEX(byte(format)&0x1f, byte(format>>8)&3, op, dst, src2, false)
		a.regallocFPVEX(byte(format)&0x1f, byte(format>>8)&3, op, dst, src1, src2, false)
		regallocVexScalarFP(a, byte(format)&0x1f, byte(format>>8)&3, op, dst, src1, byte(format>>10)&1)
	}

	rBit, bBit := byte(1), byte(1)
	if dst >= 8 {
		rBit = 0
	}
	if src2 >= 8 {
		bBit = 0
	}
	vvvv := (^byte(src1)) & 0x0f
	byte2 := vvvv<<3 | byte(format>>8)
	byte1 := rBit<<7 | 1<<6 | bBit<<5 | byte(format)
	a.emit(0xc4, byte1, byte2, op, 0xc0|byte(dst&7)<<3|byte(src2&7))
}

func (a *Asm) vex3RRIMap(opcodeMap, pp, op byte, dst, src1, src2 Reg, imm byte) {
	a.vex3RRIMapL(opcodeMap, pp, op, dst, src1, src2, imm, 0)
}

func (a *Asm) vex3RRIMapL(opcodeMap, pp, op byte, dst, src1, src2 Reg, imm, l byte) {
	a.vex3RRRMapL(opcodeMap, pp, op, dst, src1, src2, l)
	a.emit(imm)
}

// vex3RRReserved emits a VEX.128 register form whose vvvv field is reserved and
// must be 1111b (for example vpmovmskb). reg selects ModRM.reg; rm selects
// ModRM.r/m.
func (a *Asm) vex3RRReserved(opcodeMap, pp, op byte, reg, rm Reg) {
	a.vex3RRReservedL(opcodeMap, pp, op, reg, rm, 0)
}

func (a *Asm) vex3RRReservedL(opcodeMap, pp, op byte, reg, rm Reg, l byte) {
	a.vex3RRReservedWL(opcodeMap, pp, op, reg, rm, false, l)
}

// vex3RRReservedWL is the reserved-vvvv VEX register form with an explicit W
// bit. Most SIMD instructions use W=0; BMI2's scalar RORX uses W to select the
// 32- or 64-bit operand width.
func (a *Asm) vex3RRReservedWL(opcodeMap, pp, op byte, reg, rm Reg, w bool, l byte) {
	// A logical source register of zero encodes the reserved vvvv=1111 field.
	a.vexRR(vexFormat(opcodeMap, pp, l, w), op, reg, 0, rm)
}

// Rorx emits BMI2 RORX dst,src,imm. Unlike legacy ROR it is non-destructive,
// which lets the compiler rotate a borrowed/local value without first copying
// it into the destination register.
func (a *Asm) Rorx(dst, src Reg, count byte, w bool) {
	a.UsesBMI2 = true
	a.vex3RRReservedWL(vexMap0F3A, 0b11, 0xF0, dst, src, w, 0)
	a.emit(count)
}

// Shlx emits BMI2 SHLX dst, src, cnt (non-destructive variable left shift, no RCX/EFLAGS).
func (a *Asm) Shlx(dst, src, cnt Reg, w bool) {
	a.UsesBMI2 = true
	a.vexRR(vexFormat(vexMap0F38, 0b01, 0, w), 0xF7, dst, cnt, src)
}

// Sarx emits BMI2 SARX dst, src, cnt (non-destructive variable arithmetic right shift, no RCX/EFLAGS).
func (a *Asm) Sarx(dst, src, cnt Reg, w bool) {
	a.UsesBMI2 = true
	a.vexRR(vexFormat(vexMap0F38, 0b10, 0, w), 0xF7, dst, cnt, src)
}

// Shrx emits BMI2 SHRX dst, src, cnt (non-destructive variable logical right shift, no RCX/EFLAGS).
func (a *Asm) Shrx(dst, src, cnt Reg, w bool) {
	a.UsesBMI2 = true
	a.vexRR(vexFormat(vexMap0F38, 0b11, 0, w), 0xF7, dst, cnt, src)
}

// Andn emits BMI1 ANDN dst, src1, src2 (dst = ~src1 & src2, non-destructive 3-op).
func (a *Asm) Andn(dst, src1, src2 Reg, w bool) {
	a.vexRR(vexFormat(vexMap0F38, 0, 0, w), 0xF2, dst, src1, src2)
}

func (a *Asm) vexBMI1VM(sub byte, dst, src Reg, w bool) {
	if regallocCheckEnabled {
		a.regallocGPWrite(regallocGPRegMask(dst))
	}
	bBit := byte(1)
	if src >= 8 {
		bBit = 0
	}
	wBit := byte(0)
	if w {
		wBit = 1
	}
	vvvv := (^byte(dst)) & 0x0f
	a.emit(0xc4, 0xc0|bBit<<5|vexMap0F38, wBit<<7|vvvv<<3, 0xF3, 0xc0|sub<<3|byte(src&7))
}

// Blsr emits BMI1 BLSR dst, src (dst = src & (src - 1), clears lowest set bit, sets ZF).
func (a *Asm) Blsr(dst, src Reg, w bool) {
	a.vexBMI1VM(1, dst, src, w)
}

// Blsmsk emits BMI1 BLSMSK dst, src (dst = src ^ (src - 1)).
func (a *Asm) Blsmsk(dst, src Reg, w bool) {
	a.vexBMI1VM(2, dst, src, w)
}

// Blsi emits BMI1 BLSI dst, src (dst = src & -src, isolates lowest set bit, sets ZF).
func (a *Asm) Blsi(dst, src Reg, w bool) {
	a.vexBMI1VM(3, dst, src, w)
}

func (a *Asm) vex3MemPrefixL(opcodeMap, pp byte, reg Reg, src1 Reg, hasSrc1 bool, base Reg, index Reg, indexed bool, l byte) {
	rBit, xBit, bBit := byte(1), byte(1), byte(1) // inverted REX.R / REX.X / REX.B
	if reg >= 8 {
		rBit = 0
	}
	if indexed && index >= 8 {
		xBit = 0
	}
	if base >= 8 {
		bBit = 0
	}
	vvvv := byte(0x0F) // reserved vvvv=1111 for two-operand VEX memory moves
	if hasSrc1 {
		vvvv = (^byte(src1)) & 0x0F
	}
	byte2 := (vvvv << 3) | ((l & 1) << 2) | (pp & 0x03) // W=0
	byte1 := (rBit << 7) | (xBit << 6) | (bBit << 5) | (opcodeMap & 0x1F)
	a.emit(0xC4, byte1, byte2)
}

func (a *Asm) vex3MemDisp(opcodeMap, pp, op byte, reg Reg, src1 Reg, hasSrc1 bool, base Reg, disp int32) {
	a.vex3MemDispL(opcodeMap, pp, op, reg, src1, hasSrc1, base, disp, 0)
}

func (a *Asm) vex3MemDispL(opcodeMap, pp, op byte, reg Reg, src1 Reg, hasSrc1 bool, base Reg, disp int32, l byte) {
	if regallocCheckEnabled {
		a.regallocGPVEX(opcodeMap, pp, op, reg, 0, true)
		a.regallocFPVEX(opcodeMap, pp, op, reg, src1, 0, true)
		left := src1
		if !hasSrc1 {
			left = 0
		}
		regallocVexScalarFP(a, opcodeMap, pp, op, reg, left, l)
	}

	a.vex3MemPrefixL(opcodeMap, pp, reg, src1, hasSrc1, base, 0, false, l)
	a.emit(op)
	a.baseAddr(byte(reg), base, disp)
}

func (a *Asm) vex3MemIdx(opcodeMap, pp, op byte, reg Reg, src1 Reg, hasSrc1 bool, base, index Reg, disp int32) {
	a.vex3MemIdxL(opcodeMap, pp, op, reg, src1, hasSrc1, base, index, disp, 0)
}

func (a *Asm) vex3MemIdxL(opcodeMap, pp, op byte, reg Reg, src1 Reg, hasSrc1 bool, base, index Reg, disp int32, l byte) {
	a.vex3MemIdxScaledL(opcodeMap, pp, op, reg, src1, hasSrc1, base, index, 0, disp, l)
}

func (a *Asm) vex3MemIdxScaledL(opcodeMap, pp, op byte, reg Reg, src1 Reg, hasSrc1 bool, base, index Reg, scale byte, disp int32, l byte) {
	if regallocCheckEnabled {
		a.regallocGPVEX(opcodeMap, pp, op, reg, 0, true)
		a.regallocFPVEX(opcodeMap, pp, op, reg, src1, 0, true)
		left := src1
		if !hasSrc1 {
			left = 0
		}
		regallocVexScalarFP(a, opcodeMap, pp, op, reg, left, l)
	}

	a.vex3MemPrefixL(opcodeMap, pp, reg, src1, hasSrc1, base, index, true, l)
	a.emit(op)
	a.sibAddrScaled(reg, base, index, scale, disp)
}

func (a *Asm) vex3MemRipPlaceholder(opcodeMap, pp, op byte, reg, src1 Reg) int {
	if regallocCheckEnabled {
		a.regallocGPVEX(opcodeMap, pp, op, reg, 0, true)
		a.regallocFPVEX(opcodeMap, pp, op, reg, src1, 0, true)
		regallocVexScalarFP(a, opcodeMap, pp, op, reg, src1, 0)
	}

	a.vex3MemPrefixL(opcodeMap, pp, reg, src1, true, RAX, 0, false, 0)
	a.emit(op, ((byte(reg)&7)<<3)|0x05) // mod=00, r/m=101: RIP + disp32
	a.recordRipAddress()
	off := a.Len()
	a.imm32(0)
	return off
}

// Scalar float arithmetic, 3-operand: dst = src1 <op> src2.
func (a *Asm) VFAdd(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x58, dst, s1, s2) }
func (a *Asm) VFSub(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x5C, dst, s1, s2) }
func (a *Asm) VFMul(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x59, dst, s1, s2) }
func (a *Asm) VFDiv(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x5E, dst, s1, s2) }
func (a *Asm) VFMin(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x5D, dst, s1, s2) }
func (a *Asm) VFMax(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(vexPP(f64), 0x5F, dst, s1, s2) }
func (a *Asm) VFCmpS(dst, s1, s2 Reg, f64 bool, imm byte) {
	a.vex3RRIMap(vexMap0F, vexPP(f64), 0xC2, dst, s1, s2, imm)
}
func (a *Asm) VBlendV(dst, sFalse, sTrue, mask Reg, f64 bool) {
	op := byte(0x4A) // VBLENDVPS
	if f64 {
		op = 0x4B // VBLENDVPD
	}
	a.vex3RRIMap(vexMap0F3A, 0b01, op, dst, sFalse, sTrue, byte(mask)<<4)
}
func (a *Asm) VMovaps(dst, src Reg)       { a.vex3RRReserved(vexMap0F, 0b00, 0x28, dst, src) }
func (a *Asm) VUcomis(x, y Reg, f64 bool) { a.vex3RRReserved(vexMap0F, packedPP(f64), 0x2E, x, y) }
func (a *Asm) VRound(dst, src Reg, f64 bool, mode byte) {
	op := byte(0x0A) // VROUNDSS
	if f64 {
		op = 0x0B // VROUNDSD
	}
	a.vex3RRIMap(vexMap0F3A, 0b01, op, dst, src, src, mode)
}
func (a *Asm) VCvtss2sd(dst, s1, s2 Reg) { a.vex3RRR(0b10, 0x5A, dst, s1, s2) }
func (a *Asm) VCvtsd2ss(dst, s1, s2 Reg) { a.vex3RRR(0b11, 0x5A, dst, s1, s2) }
func (a *Asm) VCvtsi2f(dst, s1, gpr Reg, f64, w bool) {
	a.vexRR(vexFormat(vexMap0F, vexPP(f64), 0, w), 0x2A, dst, s1, gpr)
}

// VFMAdd231SD computes dst = s1*s2 + dst with one rounding.
func (a *Asm) VFMAdd231SD(dst, s1, s2 Reg) {
	a.vexRR(vexFormat(vexMap0F38, 1, 0, true), 0xb9, dst, s1, s2)
	if regallocCheckEnabled {
		a.regallocKillFP(dst)
	}
}

// VFMAdd231Packed computes packed f32x4/f64x2 dst = s1*s2 + dst with one rounding.
func (a *Asm) VFMAdd231Packed(dst, s1, s2 Reg, f64 bool) {
	a.vexRR(vexFormat(vexMap0F38, 1, 0, f64), 0xb8, dst, s1, s2)
	if regallocCheckEnabled {
		a.regallocKillFP(dst)
	}
}

// VFNMAdd231Packed computes packed f32x4/f64x2 dst = -(s1*s2) + dst with one rounding.
func (a *Asm) VFNMAdd231Packed(dst, s1, s2 Reg, f64 bool) {
	a.vexRR(vexFormat(vexMap0F38, 1, 0, f64), 0xbc, dst, s1, s2)
	if regallocCheckEnabled {
		a.regallocKillFP(dst)
	}
}

// VFMemIdx emits scalar AVX arithmetic with a folded indexed memory operand:
// dst = src1 <op> [base+index+disp].
func (a *Asm) VFMemIdx(op byte, dst, src1, base, index Reg, disp int32, f64 bool) {
	a.vex3MemIdx(vexMap0F, vexPP(f64), op, dst, src1, true, base, index, disp)
}

// VFMemIdxScaled emits scalar AVX arithmetic with a scaled indexed memory operand:
// dst = src1 <op> [base+index*(1<<scale)+disp].
func (a *Asm) VFMemIdxScaled(op byte, dst, src1, base, index Reg, scale byte, disp int32, f64 bool) {
	a.vex3MemIdxScaledL(vexMap0F, vexPP(f64), op, dst, src1, true, base, index, scale, disp, 0)
}

// VFMemDisp emits scalar AVX arithmetic with a folded base+disp memory operand:
// dst = src1 <op> [base+disp].
func (a *Asm) VFMemDisp(op byte, dst, src1, base Reg, disp int32, f64 bool) {
	a.vex3MemDisp(vexMap0F, vexPP(f64), op, dst, src1, true, base, disp)
}

// VMovsRipPlaceholder emits VEX VMOVSS/VMOVSD dst, [rip+disp32] and returns the disp32 offset.
func (a *Asm) VMovsRipPlaceholder(dst Reg, f64 bool) int {
	return a.vex3MemRipPlaceholder(vexMap0F, vexPP(f64), 0x10, dst, 0)
}

// VFMemRipPlaceholder emits scalar AVX arithmetic with a RIP-relative constant operand:
// dst = src1 <op> [rip+disp32], returning the disp32 offset.
func (a *Asm) VFMemRipPlaceholder(op byte, dst, src1 Reg, f64 bool) int {
	return a.vex3MemRipPlaceholder(vexMap0F, vexPP(f64), op, dst, src1)
}

// VUcomiRipPlaceholder emits VUCOMISS/VUCOMISD src1, [rip+disp32], returning the disp32 offset.
func (a *Asm) VUcomiRipPlaceholder(src1 Reg, f64 bool) int {
	return a.vex3MemRipPlaceholder(vexMap0F, packedPP(f64), 0x2E, src1, 0)
}

// VFPackedMemIdx emits VEX.128 packed arithmetic with an indexed memory operand.
func (a *Asm) VFPackedMemIdx(op byte, dst, src1, base, index Reg, disp int32, f64 bool) {
	a.vex3MemIdx(vexMap0F, packedPP(f64), op, dst, src1, true, base, index, disp)
}

func packedPP(f64 bool) byte {
	if f64 {
		return 0b01 // 66 = packed double
	}
	return 0b00 // packed single has no implied prefix
}

// Packed float arithmetic, VEX.128 3-operand: dst = src1 <op> src2.
func (a *Asm) VFPackedAdd(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x58, dst, s1, s2) }
func (a *Asm) VFPackedSub(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x5C, dst, s1, s2) }
func (a *Asm) VFPackedMul(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x59, dst, s1, s2) }
func (a *Asm) VFPackedDiv(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x5E, dst, s1, s2) }
func (a *Asm) VFPackedMin(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x5D, dst, s1, s2) }
func (a *Asm) VFPackedMax(dst, s1, s2 Reg, f64 bool) { a.vex3RRR(packedPP(f64), 0x5F, dst, s1, s2) }
func (a *Asm) VFPackedSqrt(dst, src Reg, f64 bool) {
	a.vex3RRReserved(vexMap0F, packedPP(f64), 0x51, dst, src)
}

// VFRoundPacked emits VROUNDPS/VROUNDPD (SSE4.1 through VEX.128) with a raw
// x86 rounding-mode immediate. Wasm rounding semantics stay in the backend.
func (a *Asm) VFRoundPacked(dst, src Reg, f64 bool, imm byte) {
	op := byte(0x08) // vroundps
	if f64 {
		op = 0x09 // vroundpd
	}
	a.vex3RRReserved(vexMap0F3A, 0b01, op, dst, src)
	a.emit(imm)
}

// Vcvttps2dq emits VCVTTPS2DQ (packed single-precision float to signed dword,
// truncating). Wasm relaxation and saturation semantics stay in the backend.
func (a *Asm) Vcvttps2dq(dst, src Reg) { a.vex3RRReserved(vexMap0F, 0b10, 0x5B, dst, src) }

// Vcvttpd2dq emits VCVTTPD2DQ (packed double-precision float to signed dword,
// truncating). Wasm relaxation and saturation semantics stay in the backend.
func (a *Asm) Vcvttpd2dq(dst, src Reg) { a.vex3RRReserved(vexMap0F, 0b01, 0xE6, dst, src) }

// VFCmpPacked emits VCMPS/PD with a raw x86 predicate immediate. It is kept
// predicate-agnostic so the backend owns Wasm comparison semantics.
func (a *Asm) VFCmpPacked(dst, s1, s2 Reg, f64 bool, imm byte) {
	a.vex3RRIMap(vexMap0F, packedPP(f64), 0xC2, dst, s1, s2, imm)
}

// VFCmpScalar compares only the low scalar lane, copying upper lanes from s1.
// The raw predicate immediate leaves language comparison semantics to the caller.
func (a *Asm) VFCmpScalar(dst, s1, s2 Reg, f64 bool, imm byte) {
	pp := byte(2)
	if f64 {
		pp = 3
	}
	a.vex3RRIMap(vexMap0F, pp, 0xC2, dst, s1, s2, imm)
}

// VSseRRR is the 3-operand form of SseRR (for the packed-logical ops andps/pd,
// orps/pd, xorps/pd used by neg/abs/copysign): dst = src1 <op> src2. pp is the
// legacy prefix code (0 = none = ps, 1 = 66 = pd).
func (a *Asm) VSseRRR(pp, op byte, dst, s1, s2 Reg) { a.vex3RRR(pp, op, dst, s1, s2) }

// Packed 128-bit lane shuffle/insert/extract helpers used by Wasm SIMD lowering.
// They expose x86 instructions only; lane validity and Wasm semantics stay in the
// backend. These legacy SSE/SSE4.1 encodings are within wago's linux/amd64 SIMD
// baseline and avoid AVX2 broadcast requirements.
func (a *Asm) Pshufd(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0, false), 0x70, dst, src, imm)
}
func (a *Asm) Pshuflw(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0xF2, 0, false), 0x70, dst, src, imm)
}
func (a *Asm) Punpcklqdq(dst, src Reg) { a.sseRR(0x66, 0x6C, dst, src, false) }
func (a *Asm) Pinsrb(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, false), 0x20, dst, src, imm)
}
func (a *Asm) Pinsrw(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0, false), 0xC4, dst, src, imm)
}
func (a *Asm) Pinsrd(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, false), 0x22, dst, src, imm)
}
func (a *Asm) Pinsrq(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, true), 0x22, dst, src, imm)
}
func (a *Asm) Pextrb(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, false), 0x14, src, dst, imm)
}
func (a *Asm) Pextrw(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0, false), 0xC5, dst, src, imm)
}
func (a *Asm) Pextrd(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, false), 0x16, src, dst, imm)
}
func (a *Asm) Pextrq(dst, src Reg, imm byte) {
	a.sseRRI(sseFormat(0x66, 0x3a, true), 0x16, src, dst, imm)
}
func (a *Asm) Pmovmskb(dst, src Reg) {
	a.sseRR(0x66, 0xD7, dst, src, false)
}

// Packed 128-bit integer SIMD VEX helpers. These expose x86 instructions used by
// Wasm SIMD lowering while keeping Wasm-specific semantics in the backend.
func (a *Asm) VMovdquLoadDisp(dst, base Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocLoad(dst, base, disp, true, 16)
	}

	a.vex3MemDisp(vexMap0F, 0b10, 0x6F, dst, 0, false, base, disp)
}
func (a *Asm) VMovdquStoreDisp(base Reg, disp int32, src Reg) {
	if regallocCheckEnabled {
		a.regallocStore(base, disp, src, true, 16)
	}

	a.vex3MemDisp(vexMap0F, 0b10, 0x7F, src, 0, false, base, disp)
}
func (a *Asm) VMovdquLoadIdx(dst, base, index Reg, disp int32) {
	if regallocCheckEnabled {
		a.regallocKillFP(dst)
	}
	a.vex3MemIdx(vexMap0F, 0b10, 0x6F, dst, 0, false, base, index, disp)
}
func (a *Asm) VMovdquStoreIdx(base, index, src Reg, disp int32) {
	a.vex3MemIdx(vexMap0F, 0b10, 0x7F, src, 0, false, base, index, disp)
}
func (a *Asm) VMovqStoreIdx(base, index, src Reg, disp int32) {
	a.vex3MemIdx(vexMap0F, 0b01, 0xD6, src, 0, false, base, index, disp)
}
func (a *Asm) VPackusdw(dst, s1, s2 Reg) {
	a.vex3RRRMap(vexMap0F38, 0b01, 0x2B, dst, s1, s2)
}
func (a *Asm) VPackuswb(dst, s1, s2 Reg) {
	a.vex3RRRMap(vexMap0F, 0b01, 0x67, dst, s1, s2)
}
func (a *Asm) VMovdqu(dst, src Reg) {
	if regallocCheckEnabled {
		a.regallocCopy(dst, src, true, 16)
	}

	a.vex3RRReserved(vexMap0F, 0b10, 0x6F, dst, src)
}

// YMM/AVX2 forms used by Wago's experimental v256 lowering. Register numbers
// are shared with the XMM namespace; VEX.L=1 selects the 256-bit operation.
func (a *Asm) YMovdquLoadDisp(dst, base Reg, disp int32) {
	a.vex3MemDispL(vexMap0F, 0b10, 0x6F, dst, 0, false, base, disp, 1)
}
func (a *Asm) YMovdquStoreDisp(base Reg, disp int32, src Reg) {
	a.vex3MemDispL(vexMap0F, 0b10, 0x7F, src, 0, false, base, disp, 1)
}
func (a *Asm) YMovdquLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F, 0b10, 0x6F, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YMovdquStoreIdx(base, index, src Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F, 0b10, 0x7F, src, 0, false, base, index, disp, 1)
}
func (a *Asm) YPmovzxbdLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 0b01, 0x31, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YPmovsxbdLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 0b01, 0x21, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YPmovzxwdLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 0b01, 0x33, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YPmovsxwdLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 0b01, 0x23, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YCvtdq2pdLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F, 0b10, 0xE6, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YCvtdq2psLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F, 0b00, 0x5B, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YMovdqu(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F, 0b10, 0x6F, dst, src, 1)
}

// YBroadcastD reads exactly one 32-bit word and broadcasts it to eight lanes.
func (a *Asm) YBroadcastDLoadDisp(dst, base Reg, disp int32) {
	a.vex3MemDispL(vexMap0F38, 1, 0x58, dst, 0, false, base, disp, 1)
}
func (a *Asm) YBroadcastDLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 1, 0x58, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) VMovGprToXmm(dst, src Reg, is64 bool) {
	a.vex3RRReservedWL(vexMap0F, 0b01, 0x6E, dst, src, is64, 0)
}
func (a *Asm) YPbroadcastd(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F38, 0b01, 0x58, dst, src, 1)
}
func (a *Asm) YPbroadcastq(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F38, 0b01, 0x59, dst, src, 1)
}
func (a *Asm) YPmovzxbd(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F38, 0b01, 0x31, dst, src, 1)
}
func (a *Asm) YPblendvb(dst, srcFalse, srcTrue, mask Reg) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x4C, dst, srcFalse, srcTrue, byte(mask&15)<<4, 1)
}
func (a *Asm) YPblendd(dst, src1, src2 Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x02, dst, src1, src2, imm, 1)
}
func (a *Asm) VPshufd(dst, src Reg, imm byte) {
	a.vex3RRReservedL(vexMap0F, 1, 0x70, dst, src, 0)
	a.emit(imm)
}
func (a *Asm) YPshufd(dst, src Reg, imm byte) {
	a.vex3RRReservedL(vexMap0F, 1, 0x70, dst, src, 1)
	a.emit(imm)
}
func (a *Asm) YExtractI128(dst, src Reg, lane byte) {
	a.vex3RRReservedL(vexMap0F3A, 1, 0x39, src, dst, 1)
	a.emit(lane)
}

func (a *Asm) YPaddb(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xFC, d, x, y, 1) }
func (a *Asm) YPsubb(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xF8, d, x, y, 1) }
func (a *Asm) YPaddw(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xFD, d, x, y, 1) }
func (a *Asm) YPsubw(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xF9, d, x, y, 1) }
func (a *Asm) YPmullw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 0b01, 0xD5, d, x, y, 1) }
func (a *Asm) YPaddd(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xFE, d, x, y, 1) }
func (a *Asm) YPsubd(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xFA, d, x, y, 1) }
func (a *Asm) YPmulld(d, x, y Reg) { a.vex3RRRMapL(vexMap0F38, 0b01, 0x40, d, x, y, 1) }
func (a *Asm) YPaddq(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xD4, d, x, y, 1) }
func (a *Asm) YPsubq(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xFB, d, x, y, 1) }
func (a *Asm) YPand(d, x, y Reg)   { a.vex3RRRMapL(vexMap0F, 0b01, 0xDB, d, x, y, 1) }
func (a *Asm) YPandn(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 0b01, 0xDF, d, x, y, 1) }
func (a *Asm) YPor(d, x, y Reg)    { a.vex3RRRMapL(vexMap0F, 0b01, 0xEB, d, x, y, 1) }
func (a *Asm) YPxor(d, x, y Reg)   { a.vex3RRRMapL(vexMap0F, 0b01, 0xEF, d, x, y, 1) }
func (a *Asm) YPcmpeqb(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F, 0b01, 0x74, d, x, y, 1)
}
func (a *Asm) YPmovmskb(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F, 0b01, 0xD7, dst, src, 1)
}
func (a *Asm) YMovmskps(dst, src Reg) {
	a.vex3RRReservedL(vexMap0F, 0b00, 0x50, dst, src, 1)
}
func (a *Asm) YInsertI128(dst, src256, src128 Reg, lane byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x38, dst, src256, src128, lane, 1)
}
func (a *Asm) YFPackedAdd(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x58, d, x, y, 1)
}
func (a *Asm) YFPackedSub(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x5C, d, x, y, 1)
}
func (a *Asm) YFPackedMul(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x59, d, x, y, 1)
}
func (a *Asm) YFPackedDiv(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x5E, d, x, y, 1)
}
func (a *Asm) YFPackedMin(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x5D, d, x, y, 1)
}
func (a *Asm) YFPackedMax(d, x, y Reg, f64 bool) {
	a.vex3RRRMapL(vexMap0F, packedPP(f64), 0x5F, d, x, y, 1)
}
func (a *Asm) YFPackedSqrt(d, x Reg, f64 bool) {
	a.vex3RRReservedL(vexMap0F, packedPP(f64), 0x51, d, x, 1)
}
func (a *Asm) YFRoundPacked(d, x Reg, f64 bool, mode byte) {
	op := byte(0x08)
	if f64 {
		op = 0x09
	}
	a.vex3RRReservedL(vexMap0F3A, 1, op, d, x, 1)
	a.emit(mode)
}
func (a *Asm) YFCmpPacked(d, x, y Reg, f64 bool, pred byte) {
	a.vex3RRIMapL(vexMap0F, packedPP(f64), 0xC2, d, x, y, pred, 1)
}
func (a *Asm) YSseRRR(pp, op byte, d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F, pp, op, d, x, y, 1)
}

func (a *Asm) YPaddsb(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 1, 0xEC, d, x, y, 1) }
func (a *Asm) YPaddusb(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xDC, d, x, y, 1) }
func (a *Asm) YPaddsw(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 1, 0xED, d, x, y, 1) }
func (a *Asm) YPaddusw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xDD, d, x, y, 1) }
func (a *Asm) YPsubsb(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 1, 0xE8, d, x, y, 1) }
func (a *Asm) YPsubusb(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xD8, d, x, y, 1) }
func (a *Asm) YPsubsw(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 1, 0xE9, d, x, y, 1) }
func (a *Asm) YPsubusw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xD9, d, x, y, 1) }
func (a *Asm) YPcmpeqw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0x75, d, x, y, 1) }
func (a *Asm) YPcmpeqd(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0x76, d, x, y, 1) }
func (a *Asm) YPcmpeqq(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x29, d, x, y, 1)
}
func (a *Asm) YPcmpgtb(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0x64, d, x, y, 1) }
func (a *Asm) YPcmpgtw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0x65, d, x, y, 1) }
func (a *Asm) YPcmpgtd(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0x66, d, x, y, 1) }
func (a *Asm) YPcmpgtq(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x37, d, x, y, 1)
}
func (a *Asm) YPabsb(d, x Reg) { a.vex3RRReservedL(vexMap0F38, 1, 0x1C, d, x, 1) }
func (a *Asm) YPabsw(d, x Reg) { a.vex3RRReservedL(vexMap0F38, 1, 0x1D, d, x, 1) }
func (a *Asm) YPabsd(d, x Reg) { a.vex3RRReservedL(vexMap0F38, 1, 0x1E, d, x, 1) }
func (a *Asm) YPmovsxdq(d, x Reg) {
	a.vex3RRReservedL(vexMap0F38, 1, 0x25, d, x, 1)
}
func (a *Asm) YPshufb(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x00, d, x, y, 1)
}
func (a *Asm) YPhaddw(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x01, d, x, y, 1)
}
func (a *Asm) YPhaddd(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x02, d, x, y, 1)
}
func (a *Asm) YPmulhrsw(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x0B, d, x, y, 1)
}
func (a *Asm) YPmaddwd(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xF5, d, x, y, 1) }
func (a *Asm) YPmuludq(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xF4, d, x, y, 1) }
func (a *Asm) YPmuldq(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F38, 1, 0x28, d, x, y, 1) }
func (a *Asm) YPminsb(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x38, d, x, y, 1)
}
func (a *Asm) YPminub(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xDA, d, x, y, 1) }
func (a *Asm) YPmaxsb(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3C, d, x, y, 1)
}
func (a *Asm) YPmaxub(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xDE, d, x, y, 1) }
func (a *Asm) YPavgb(d, x, y Reg)  { a.vex3RRRMapL(vexMap0F, 1, 0xE0, d, x, y, 1) }
func (a *Asm) YPminsw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xEA, d, x, y, 1) }
func (a *Asm) YPminuw(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3A, d, x, y, 1)
}
func (a *Asm) YPmaxsw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xEE, d, x, y, 1) }
func (a *Asm) YPmaxuw(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3E, d, x, y, 1)
}
func (a *Asm) YPavgw(d, x, y Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xE3, d, x, y, 1) }
func (a *Asm) YPminsd(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x39, d, x, y, 1)
}
func (a *Asm) YPminud(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3B, d, x, y, 1)
}
func (a *Asm) YPmaxsd(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3D, d, x, y, 1)
}
func (a *Asm) YPmaxud(d, x, y Reg) {
	a.vex3RRRMapL(vexMap0F38, 1, 0x3F, d, x, y, 1)
}
func (a *Asm) YPsllw(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xF1, d, x, count, 1) }
func (a *Asm) YPsrlw(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xD1, d, x, count, 1) }
func (a *Asm) YPsraw(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xE1, d, x, count, 1) }
func (a *Asm) YPslld(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xF2, d, x, count, 1) }
func (a *Asm) YPsrld(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xD2, d, x, count, 1) }
func (a *Asm) YPsrad(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xE2, d, x, count, 1) }
func (a *Asm) YPsllq(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xF3, d, x, count, 1) }
func (a *Asm) YPsrlq(d, x, count Reg) { a.vex3RRRMapL(vexMap0F, 1, 0xD3, d, x, count, 1) }

// VZeroUpper avoids the AVX-to-legacy-SSE transition penalty at ABI boundaries.
func (a *Asm) VZeroUpper() { a.emit(0xC5, 0xF8, 0x77) }

func (a *Asm) VPaddb(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xFC, dst, s1, s2) }
func (a *Asm) VPaddw(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xFD, dst, s1, s2) }
func (a *Asm) VPaddd(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xFE, dst, s1, s2) }
func (a *Asm) VPaddq(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xD4, dst, s1, s2) }
func (a *Asm) VPaddsb(dst, s1, s2 Reg)  { a.vex3RRR(0b01, 0xEC, dst, s1, s2) }
func (a *Asm) VPaddusb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xDC, dst, s1, s2) }
func (a *Asm) VPaddsw(dst, s1, s2 Reg)  { a.vex3RRR(0b01, 0xED, dst, s1, s2) }
func (a *Asm) VPaddusw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xDD, dst, s1, s2) }
func (a *Asm) VPsubb(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xF8, dst, s1, s2) }
func (a *Asm) VPsubw(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xF9, dst, s1, s2) }
func (a *Asm) VPsubd(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xFA, dst, s1, s2) }
func (a *Asm) VPsubq(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xFB, dst, s1, s2) }
func (a *Asm) VPsubsb(dst, s1, s2 Reg)  { a.vex3RRR(0b01, 0xE8, dst, s1, s2) }
func (a *Asm) VPsubusb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xD8, dst, s1, s2) }
func (a *Asm) VPsubsw(dst, s1, s2 Reg)  { a.vex3RRR(0b01, 0xE9, dst, s1, s2) }
func (a *Asm) VPsubusw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xD9, dst, s1, s2) }
func (a *Asm) VPand(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xDB, dst, s1, s2) }
func (a *Asm) VPandn(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xDF, dst, s1, s2) }
func (a *Asm) VPor(dst, s1, s2 Reg)     { a.vex3RRR(0b01, 0xEB, dst, s1, s2) }
func (a *Asm) VPxor(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xEF, dst, s1, s2) }
func (a *Asm) VAndps(dst, s1, s2 Reg)   { a.vex3RRR(0b00, 0x54, dst, s1, s2) }
func (a *Asm) VAndpd(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0x54, dst, s1, s2) }
func (a *Asm) VXorps(dst, s1, s2 Reg)   { a.vex3RRR(0b00, 0x57, dst, s1, s2) }
func (a *Asm) VXorpd(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0x57, dst, s1, s2) }
func (a *Asm) VPcmpeqb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x74, dst, s1, s2) }
func (a *Asm) VPcmpeqw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x75, dst, s1, s2) }
func (a *Asm) VPcmpeqd(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x76, dst, s1, s2) }
func (a *Asm) VPcmpeqq(dst, s1, s2 Reg) { a.vex3RRRMap(vexMap0F38, 0b01, 0x29, dst, s1, s2) }
func (a *Asm) VPcmpgtb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x64, dst, s1, s2) }
func (a *Asm) VPcmpgtw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x65, dst, s1, s2) }
func (a *Asm) VPcmpgtd(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x66, dst, s1, s2) }
func (a *Asm) VPmovmskb(dst, src Reg)   { a.vex3RRReserved(vexMap0F, 0b01, 0xD7, dst, src) }
func (a *Asm) VPtest(a1, a2 Reg)        { a.vex3RRReserved(vexMap0F38, 0b01, 0x17, a1, a2) }
func (a *Asm) VPabsb(dst, src Reg)      { a.vex3RRReserved(vexMap0F38, 0b01, 0x1C, dst, src) }
func (a *Asm) VPabsw(dst, src Reg)      { a.vex3RRReserved(vexMap0F38, 0b01, 0x1D, dst, src) }
func (a *Asm) VPabsd(dst, src Reg)      { a.vex3RRReserved(vexMap0F38, 0b01, 0x1E, dst, src) }

// VPsllw/VPsrlw/VPsraw emit variable-count packed 16-bit lane shifts. They are
// x86 helpers only; Wasm count masking stays in the backend.
func (a *Asm) VPsllw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xF1, dst, s1, s2) }
func (a *Asm) VPsrlw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xD1, dst, s1, s2) }
func (a *Asm) VPsraw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xE1, dst, s1, s2) }

// VPslld/VPsrld/VPsrad emit variable-count packed 32-bit lane shifts. They are
// x86 helpers only; Wasm count masking stays in the backend.
func (a *Asm) VPslld(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xF2, dst, s1, s2) }
func (a *Asm) VPsrld(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xD2, dst, s1, s2) }
func (a *Asm) VPsrad(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xE2, dst, s1, s2) }

// VPsllq/VPsrlq emit variable-count packed 64-bit lane logical shifts. They are
// x86 helpers only; Wasm count masking stays in the backend.
func (a *Asm) VPsllq(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xF3, dst, s1, s2) }
func (a *Asm) VPsrlq(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xD3, dst, s1, s2) }

// VPsrlwImm emits the immediate logical right shift of packed 16-bit lanes.
// This is an x86 helper only; Wasm lane-count semantics stay in the backend.
func (a *Asm) VPsrlwImm(dst, src Reg, imm byte) {
	a.vexShiftWordImm(2, dst, src, imm)
}

// VPsrawImm emits the immediate arithmetic right shift of packed 16-bit lanes.
// This is an x86 helper only; Wasm lane-count semantics stay in the backend.
func (a *Asm) VPsrawImm(dst, src Reg, imm byte) {
	a.vexShiftWordImm(4, dst, src, imm)
}

// VPsradImm emits the immediate arithmetic right shift of packed 32-bit lanes.
// This is an x86 helper only; Wasm lane-count semantics stay in the backend.
func (a *Asm) VPsradImm(dst, src Reg, imm byte) {
	a.vexShiftDwordImm(4, dst, src, imm)
}

// VPsrldImm emits the immediate logical right shift of packed 32-bit lanes.
// This is an x86 helper only; Wasm lane-count semantics stay in the backend.
func (a *Asm) VPsrldImm(dst, src Reg, imm byte) {
	a.vexShiftDwordImm(2, dst, src, imm)
}

// VPsrlqImm emits the immediate logical right shift of packed 64-bit lanes.
// This is an x86 helper only; Wasm lane-count semantics stay in the backend.
func (a *Asm) VPsrlqImm(dst, src Reg, imm byte) {
	a.vexShiftQwordImm(2, dst, src, imm)
}

func (a *Asm) vexShiftQwordImm(ext byte, dst, src Reg, imm byte) {
	a.vexShiftQwordImmL(ext, dst, src, imm, 0)
}

func (a *Asm) vexShiftQwordImmL(ext byte, dst, src Reg, imm, l byte) {
	a.vexShiftImmL(0x73, ext, dst, src, imm, l)
}

func (a *Asm) vexShiftWordImm(ext byte, dst, src Reg, imm byte) {
	a.vexShiftWordImmL(ext, dst, src, imm, 0)
}

func (a *Asm) vexShiftWordImmL(ext byte, dst, src Reg, imm, l byte) {
	a.vexShiftImmL(0x71, ext, dst, src, imm, l)
}

func (a *Asm) vexShiftDwordImm(ext byte, dst, src Reg, imm byte) {
	a.vexShiftDwordImmL(ext, dst, src, imm, 0)
}

func (a *Asm) vexShiftDwordImmL(ext byte, dst, src Reg, imm, l byte) {
	a.vexShiftImmL(0x72, ext, dst, src, imm, l)
}

func (a *Asm) vexShiftImmL(op, ext byte, dst, src Reg, imm, l byte) {
	if regallocCheckEnabled {
		a.regallocFPShift(op, ext, dst)
	}
	vvvv := (^byte(dst)) & 0x0F
	byte2 := (vvvv << 3) | ((l & 1) << 2) | 0b01
	modrm := byte(0xC0 | ((ext & 7) << 3) | byte(src&7))
	bBit := byte(1)
	if src >= 8 {
		bBit = 0
	}
	byte1 := byte(0xC0) | bBit<<5 | vexMap0F // R̄=1, X̄=1, W=0
	a.emit(0xC4, byte1, byte2, op, modrm, imm)
}

func (a *Asm) YPsrldImm(dst, src Reg, imm byte) { a.vexShiftDwordImmL(2, dst, src, imm, 1) }
func (a *Asm) YPslldImm(dst, src Reg, imm byte) { a.vexShiftDwordImmL(6, dst, src, imm, 1) }
func (a *Asm) YPsradImm(dst, src Reg, imm byte) { a.vexShiftDwordImmL(4, dst, src, imm, 1) }
func (a *Asm) YPsrlqImm(dst, src Reg, imm byte) { a.vexShiftQwordImmL(2, dst, src, imm, 1) }
func (a *Asm) YPsllqImm(dst, src Reg, imm byte) { a.vexShiftQwordImmL(6, dst, src, imm, 1) }
func (a *Asm) YPsrlwImm(dst, src Reg, imm byte) { a.vexShiftWordImmL(2, dst, src, imm, 1) }
func (a *Asm) VPsadbw(d, x, y Reg)              { a.vex3RRRMapL(vexMap0F, 1, 0xF6, d, x, y, 0) }
func (a *Asm) YPsadbw(d, x, y Reg)              { a.vex3RRRMapL(vexMap0F, 1, 0xF6, d, x, y, 1) }
func (a *Asm) VMovdToGpr(gpr, xmm Reg)          { a.vex3RRReservedL(vexMap0F, 1, 0x7E, xmm, gpr, 0) }
func (a *Asm) VMovXmmToGpr(gpr, xmm Reg, is64 bool) {
	a.vex3RRReservedWL(vexMap0F, 1, 0x7E, xmm, gpr, is64, 0)
}
func (a *Asm) VInsertps(dst, s1, s2 Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x21, dst, s1, s2, imm, 0)
}
func (a *Asm) VMovlhps(dst, s1, s2 Reg) {
	a.vex3RRRMapL(vexMap0F, 0b00, 0x16, dst, s1, s2, 0)
}
func (a *Asm) VMovsdReg(dst, s1, s2 Reg) {
	a.vex3RRRMapL(vexMap0F, 0b11, 0x10, dst, s1, s2, 0)
}
func (a *Asm) VPinsrb(dst, s1, gpr Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x20, dst, s1, gpr, imm, 0)
}
func (a *Asm) VPinsrw(dst, s1, gpr Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F, 0b01, 0xC4, dst, s1, gpr, imm, 0)
}
func (a *Asm) VPinsrd(dst, s1, gpr Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x22, dst, s1, gpr, imm, 0)
}
func (a *Asm) VPinsrq(dst, s1, gpr Reg, imm byte) {
	a.vexRR(vexFormat(vexMap0F3A, 0b01, 0, true), 0x22, dst, s1, gpr)
	a.emit(imm)
}
func (a *Asm) VPextrb(gpr, src Reg, imm byte) {
	a.vex3RRReservedWL(vexMap0F3A, 0b01, 0x14, src, gpr, false, 0)
	a.emit(imm)
}
func (a *Asm) VPextrw(gpr, src Reg, imm byte) {
	a.vex3RRReservedWL(vexMap0F, 0b01, 0xC5, gpr, src, false, 0)
	a.emit(imm)
}
func (a *Asm) VPextrd(gpr, src Reg, imm byte) {
	a.vex3RRReservedWL(vexMap0F3A, 0b01, 0x16, src, gpr, false, 0)
	a.emit(imm)
}
func (a *Asm) VPextrq(gpr, src Reg, imm byte) {
	a.vex3RRReservedWL(vexMap0F3A, 0b01, 0x16, src, gpr, true, 0)
	a.emit(imm)
}
func (a *Asm) VMovdquRipPlaceholder(dst Reg) int {
	if regallocCheckEnabled {
		a.regallocFPWrite(regallocFPRegMask(dst))
	}
	a.vex3MemPrefixL(vexMap0F, 0b10, dst, 0, false, RAX, 0, false, 0)
	a.emit(0x6F, ((byte(dst)&7)<<3)|0x05)
	a.recordRipAddress()
	off := a.Len()
	a.imm32(0)
	return off
}
func (a *Asm) VexMapMemDisp(opcodeMap, pp, op byte, dst, left, base Reg, disp int32) {
	m := byte(vexMap0F)
	if opcodeMap == 0x38 {
		m = vexMap0F38
	} else if opcodeMap == 0x3a {
		m = vexMap0F3A
	}
	a.vex3MemDisp(m, pp, op, dst, left, true, base, disp)
}
func (a *Asm) VexMapMemIdxScaled(opcodeMap, pp, op byte, dst, left, base, index Reg, scale byte, disp int32) {
	m := byte(vexMap0F)
	if opcodeMap == 0x38 {
		m = vexMap0F38
	} else if opcodeMap == 0x3a {
		m = vexMap0F3A
	}
	a.vex3MemIdxScaledL(m, pp, op, dst, left, true, base, index, scale, disp, 0)
}
func (a *Asm) VexMapMemRipPlaceholder(opcodeMap, pp, op byte, dst, left Reg) int {
	m := byte(vexMap0F)
	if opcodeMap == 0x38 {
		m = vexMap0F38
	} else if opcodeMap == 0x3a {
		m = vexMap0F3A
	}
	return a.vex3MemRipPlaceholder(m, pp, op, dst, left)
}

func (a *Asm) VPadddMemDisp(dst, s1, base Reg, disp int32) {
	a.vex3MemDisp(vexMap0F, 0b01, 0xFE, dst, s1, true, base, disp)
}

func (a *Asm) VPandMemDisp(dst, s1, base Reg, disp int32) {
	a.vex3MemDisp(vexMap0F, 0b01, 0xDB, dst, s1, true, base, disp)
}

func (a *Asm) VPorMemDisp(dst, s1, base Reg, disp int32) {
	a.vex3MemDisp(vexMap0F, 0b01, 0xEB, dst, s1, true, base, disp)
}

func (a *Asm) VPxorMemDisp(dst, s1, base Reg, disp int32) {
	a.vex3MemDisp(vexMap0F, 0b01, 0xEF, dst, s1, true, base, disp)
}

func (a *Asm) VPshufb(dst, s1, s2 Reg) { a.vex3RRRMap(vexMap0F38, 0b01, 0x00, dst, s1, s2) }
func (a *Asm) VPshufbRipPlaceholder(dst, s1 Reg) int {
	return a.vex3MemRipPlaceholder(vexMap0F38, 0b01, 0x00, dst, s1)
}
func (a *Asm) VPhaddw(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x01, dst, s1, s2) }
func (a *Asm) VPhaddd(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x02, dst, s1, s2) }
func (a *Asm) VPmulhrsw(dst, s1, s2 Reg)  { a.vex3RRRMap(vexMap0F38, 0b01, 0x0B, dst, s1, s2) }
func (a *Asm) VPunpcklbw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x60, dst, s1, s2) }
func (a *Asm) VPunpcklwd(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x61, dst, s1, s2) }
func (a *Asm) VPunpckldq(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x62, dst, s1, s2) }
func (a *Asm) VPunpckhbw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x68, dst, s1, s2) }
func (a *Asm) VPunpckhwd(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x69, dst, s1, s2) }
func (a *Asm) VPunpckhdq(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x6A, dst, s1, s2) }
func (a *Asm) VPpacksswb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x63, dst, s1, s2) }
func (a *Asm) VPpackssdw(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x6B, dst, s1, s2) }
func (a *Asm) VPpackuswb(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0x67, dst, s1, s2) }
func (a *Asm) VPpackusdw(dst, s1, s2 Reg) { a.vex3RRRMap(vexMap0F38, 0b01, 0x2B, dst, s1, s2) }
func (a *Asm) VPmaddwd(dst, s1, s2 Reg)   { a.vex3RRR(0b01, 0xF5, dst, s1, s2) }
func (a *Asm) VPmullw(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xD5, dst, s1, s2) }
func (a *Asm) VPminsb(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x38, dst, s1, s2) }
func (a *Asm) VPminub(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xDA, dst, s1, s2) }
func (a *Asm) VPmaxsb(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3C, dst, s1, s2) }
func (a *Asm) VPmaxub(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xDE, dst, s1, s2) }
func (a *Asm) VPavgb(dst, s1, s2 Reg)     { a.vex3RRR(0b01, 0xE0, dst, s1, s2) }
func (a *Asm) VPminsw(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xEA, dst, s1, s2) }
func (a *Asm) VPminuw(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3A, dst, s1, s2) }
func (a *Asm) VPmaxsw(dst, s1, s2 Reg)    { a.vex3RRR(0b01, 0xEE, dst, s1, s2) }
func (a *Asm) VPmaxuw(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3E, dst, s1, s2) }
func (a *Asm) VPavgw(dst, s1, s2 Reg)     { a.vex3RRR(0b01, 0xE3, dst, s1, s2) }
func (a *Asm) VPminsd(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x39, dst, s1, s2) }
func (a *Asm) VPminud(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3B, dst, s1, s2) }
func (a *Asm) VPmaxsd(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3D, dst, s1, s2) }
func (a *Asm) VPmaxud(dst, s1, s2 Reg)    { a.vex3RRRMap(vexMap0F38, 0b01, 0x3F, dst, s1, s2) }
func (a *Asm) VPshufbMemIdx(dst, s1, base, index Reg, disp int32) {
	a.vex3MemIdx(vexMap0F38, 0b01, 0x00, dst, s1, true, base, index, disp)
}
func (a *Asm) VPmulld(dst, s1, s2 Reg)  { a.vex3RRRMap(vexMap0F38, 0b01, 0x40, dst, s1, s2) }
func (a *Asm) VPmuldq(dst, s1, s2 Reg)  { a.vex3RRRMap(vexMap0F38, 0b01, 0x28, dst, s1, s2) }
func (a *Asm) VPmuludq(dst, s1, s2 Reg) { a.vex3RRR(0b01, 0xF4, dst, s1, s2) }
func (a *Asm) VPblendw(dst, s1, s2 Reg, imm byte) {
	a.vex3RRIMap(vexMap0F3A, 0b01, 0x0E, dst, s1, s2, imm)
}

// VPAlignr shifts the concatenated left:right bytes right by imm bytes.
func (a *Asm) VPAlignr(dst, left, right Reg, imm byte) {
	a.vex3RRIMap(vexMap0F3A, 0b01, 0x0F, dst, left, right, imm)
}

// YPAlignr performs per-128-bit-lane byte shift right on concatenated left:right (256-bit AVX2).
func (a *Asm) YPAlignr(dst, left, right Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x0F, dst, left, right, imm, 1)
}

// YPerm2I128 permutes 128-bit lanes from src1 and src2 according to imm (256-bit AVX2).
func (a *Asm) YPerm2I128(dst, src1, src2 Reg, imm byte) {
	a.vex3RRIMapL(vexMap0F3A, 0b01, 0x46, dst, src1, src2, imm, 1)
}

// Round emits ROUNDSS/ROUNDSD (SSE4.1): dst = round(src) using rounding-mode
// imm8 (bits 0-1 select nearest/floor/ceil/trunc; bit 3 suppresses precision).
func (a *Asm) Round(dst, src Reg, f64 bool, mode byte) {
	op := byte(0x0a)
	if f64 {
		op = 0x0b
	}
	a.SseMapRRI(0x66, 0x3a, op, dst, src, mode)
}

func (a *Asm) Ucomis(dst, src Reg, f64 bool) {
	var p byte
	if f64 {
		p = 0x66
	}
	a.sseRR(p, 0x2E, dst, src, false)
}

func (a *Asm) Cvtss2sd(dst, src Reg) { a.sseRR(0xF3, 0x5A, dst, src, false) }
func (a *Asm) Cvtsd2ss(dst, src Reg) { a.sseRR(0xF2, 0x5A, dst, src, false) }

func (a *Asm) Cvtsi2f(xmm, gpr Reg, f64, w bool) { a.sseRR(sdPrefix(f64), 0x2A, xmm, gpr, w) }

func (a *Asm) Cvttf2si(gpr, xmm Reg, f64, w bool) { a.sseRR(sdPrefix(f64), 0x2C, gpr, xmm, w) }

func (a *Asm) MovGprToXmm(xmm, gpr Reg, w bool) {
	if regallocCheckEnabled {
		a.regallocCrossCopy(xmm, gpr, true, regallocWidth(w))
	}
	a.sseRR(0x66, 0x6E, xmm, gpr, w)
}

func (a *Asm) MovXmmToGpr(gpr, xmm Reg, w bool) {
	if regallocCheckEnabled {
		a.regallocCrossCopy(gpr, xmm, false, regallocWidth(w))
	}
	a.sseRR(0x66, 0x7E, xmm, gpr, w)
}

func (a *Asm) fmemDisp(op byte, xmm, base Reg, disp int32, f64 bool) {
	// Only covered move opcodes establish transfers; arithmetic remains trusted.
	if regallocCheckEnabled {
		switch op {
		case 0x10:
			a.regallocLoad(xmm, base, disp, true, regallocWidth(f64))
		case 0x11:
			a.regallocStore(base, disp, xmm, true, regallocWidth(f64))
		case 0x6f:
			a.regallocLoad(xmm, base, disp, true, 16)
		case 0x7f:
			a.regallocStore(base, disp, xmm, true, 16)
		}
	}
	if regallocCheckEnabled {
		a.regallocGPSSE(sdPrefix(f64), 0, op, xmm, 0, true)
		a.regallocFPSSE(sdPrefix(f64), 0, op, xmm, 0, true)
		regallocScalarFP(a, sdPrefix(f64), 0, op, xmm, 0, false)
	}

	a.emit(sdPrefix(f64))
	if xmm >= 8 || base >= 8 {
		a.emit(a.rex(false, xmm >= 8, false, base >= 8))
	}
	a.emit(0x0F, op)
	a.baseAddr(byte(xmm), base, disp)
}

func (a *Asm) FLoadDisp(xmm, base Reg, disp int32, f64 bool) { a.fmemDisp(0x10, xmm, base, disp, f64) }
func (a *Asm) FStoreDisp(base Reg, disp int32, xmm Reg, f64 bool) {
	a.fmemDisp(0x11, xmm, base, disp, f64)
}
func (a *Asm) FMemDisp(op byte, xmm, base Reg, disp int32, f64 bool) {
	a.fmemDisp(op, xmm, base, disp, f64)
}

func (a *Asm) fmemIdx(op byte, xmm, base, index Reg, disp int32, f64 bool) {
	a.fmemIdxScaled(op, xmm, base, index, 0, disp, f64)
}

func (a *Asm) fmemIdxScaled(op byte, xmm, base, index Reg, scale byte, disp int32, f64 bool) {
	if regallocCheckEnabled {
		a.regallocGPSSE(sdPrefix(f64), 0, op, xmm, 0, true)
		a.regallocFPSSE(sdPrefix(f64), 0, op, xmm, 0, true)
		regallocScalarFP(a, sdPrefix(f64), 0, op, xmm, 0, false)
	}

	a.emit(sdPrefix(f64))
	if xmm >= 8 || index >= 8 || base >= 8 {
		a.emit(a.rex(false, xmm >= 8, index >= 8, base >= 8))
	}
	a.emit(0x0F, op)
	a.sibAddrScaled(xmm, base, index, scale, disp)
}

func (a *Asm) FLoadIdx(xmm, base, index Reg, disp int32, f64 bool) {
	a.FLoadIdxScaled(xmm, base, index, 0, disp, f64)
}

func (a *Asm) FLoadIdxScaled(xmm, base, index Reg, scale byte, disp int32, f64 bool) {
	if regallocCheckEnabled {
		a.regallocKillFP(xmm)
	}
	a.fmemIdxScaled(0x10, xmm, base, index, scale, disp, f64)
}
func (a *Asm) FStoreIdx(base, index, xmm Reg, disp int32, f64 bool) {
	a.fmemIdxScaled(0x11, xmm, base, index, 0, disp, f64)
}
func (a *Asm) FStoreIdxScaled(base, index, xmm Reg, scale byte, disp int32, f64 bool) {
	a.fmemIdxScaled(0x11, xmm, base, index, scale, disp, f64)
}

// SseIdx emits a raw SSE reg, [base+index+disp] instruction. It is used for
// scalar float ALU memory folds (addss/addsd/etc.) and packed logical/min/max
// forms where the caller chooses the exact legacy prefix.
func (a *Asm) SseIdx(prefix, op byte, xmm, base, index Reg, disp int32) {
	a.SseIdxScaled(prefix, op, xmm, base, index, 0, disp)
}

func (a *Asm) SseIdxScaled(prefix, op byte, xmm, base, index Reg, scale byte, disp int32) {
	if regallocCheckEnabled {
		a.regallocGPSSE(prefix, 0, op, xmm, 0, true)
		a.regallocFPSSE(prefix, 0, op, xmm, 0, true)
		regallocScalarFP(a, prefix, 0, op, xmm, 0, false)
		if prefix == 0xf3 && op == 0x6f {
			// An indexed address is not a proven frame slot, even with RSP.
			a.regallocKillFP(xmm)
		}
	}

	if prefix != 0 {
		a.emit(prefix)
	}
	if xmm >= 8 || index >= 8 || base >= 8 {
		a.emit(a.rex(false, xmm >= 8, index >= 8, base >= 8))
	}
	a.emit(0x0F, op)
	a.sibAddrScaled(xmm, base, index, scale, disp)
}

// Legacy SSE2 unaligned vector moves. Unlike the V-prefixed forms these do
// not require AVX or OS YMM state.
func (a *Asm) MovdquLoadDisp(dst, base Reg, disp int32) {
	a.fmemDisp(0x6f, dst, base, disp, false)
}
func (a *Asm) MovdquStoreDisp(base Reg, disp int32, src Reg) {
	a.fmemDisp(0x7f, src, base, disp, false)
}
func (a *Asm) MovdquLoadIdx(dst, base, index Reg, disp int32) {
	a.SseIdx(0xf3, 0x6f, dst, base, index, disp)
}
func (a *Asm) MovdquLoadIdxScaled(dst, base, index Reg, scale byte, disp int32) {
	a.SseIdxScaled(0xf3, 0x6f, dst, base, index, scale, disp)
}
func (a *Asm) MovdquStoreIdx(base, index, src Reg, disp int32) {
	a.SseIdx(0xf3, 0x7f, src, base, index, disp)
}
func (a *Asm) MovdquStoreIdxScaled(base, index, src Reg, scale byte, disp int32) {
	a.SseIdxScaled(0xf3, 0x7f, src, base, index, scale, disp)
}

// VexMapRRR encodes a VEX.128 three-register instruction. opcodeMap is zero
// for 0F, or 0x38/0x3A for the corresponding three-byte map; pp is the VEX
// mandatory-prefix field. CPU feature selection belongs to the caller.
func (a *Asm) VexMapRRR(opcodeMap, pp, op byte, dst, left, right Reg) {
	m := byte(vexMap0F)
	if opcodeMap == 0x38 {
		m = vexMap0F38
	} else if opcodeMap == 0x3a {
		m = vexMap0F3A
	}
	a.vex3RRRMap(m, pp, op, dst, left, right)
}

// VexShiftImm encodes a VEX.128 packed immediate shift with its raw opcode
// and ModRM extension (2: logical right, 4: arithmetic right, 6: left).
func (a *Asm) VexShiftImm(op, ext byte, dst, src Reg, imm byte) {
	a.vexShiftImmL(op, ext, dst, src, imm, 0)
}

// VexMapRR encodes a VEX.128 register instruction with reserved vvvv.
// opcodeMap is zero for 0F, or 0x38/0x3A for those opcode maps.
func (a *Asm) VexMapRR(opcodeMap, pp, op byte, dst, src Reg) {
	// Only covered move opcodes establish transfers; arithmetic remains trusted.
	if regallocCheckEnabled {
		if opcodeMap == 0 && (op == 0x28 || op == 0x6f) {
			a.regallocCopy(dst, src, true, 16)
		}
	}

	m := byte(vexMap0F)
	if opcodeMap == 0x38 {
		m = vexMap0F38
	} else if opcodeMap == 0x3a {
		m = vexMap0F3A
	}
	a.vex3RRReserved(m, pp, op, dst, src)
}

// VSseMemDisp encodes a VEX.128 three-operand instruction in the 0F map
// with a base+displacement memory source.
func (a *Asm) VSseMemDisp(pp, op byte, dst, left, base Reg, disp int32) {
	a.vex3MemDisp(vexMap0F, pp, op, dst, left, true, base, disp)
}

// MovdquDisp emits legacy MOVDQU with a base+displacement memory operand.
// op is 0x6F for loads and 0x7F for stores; xmm is the ModRM register field.
func (a *Asm) MovdquDisp(op byte, xmm, base Reg, disp int32) {
	a.fmemDisp(op, xmm, base, disp, false)
}

// VMovdquDisp is the VEX.128 form of MovdquDisp.
func (a *Asm) VMovdquDisp(op byte, xmm, base Reg, disp int32) {
	if regallocCheckEnabled {
		if op == 0x6f {
			a.regallocLoad(xmm, base, disp, true, 16)
		} else if op == 0x7f {
			a.regallocStore(base, disp, xmm, true, 16)
		}
	}

	a.vex3MemDisp(vexMap0F, 2, op, xmm, 0, false, base, disp)
}

// VMovdquIdx is the VEX.128 form with a base+index+displacement operand.
// op is 0x6F for loads and 0x7F for stores.
func (a *Asm) VMovdquIdx(op byte, xmm, base, index Reg, disp int32) {
	if regallocCheckEnabled && op == 0x6f {
		a.regallocKillFP(xmm)
	}
	a.vex3MemIdx(vexMap0F, 2, op, xmm, 0, false, base, index, disp)
}

// FAluDisp emits legacy scalar SSE arithmetic with a base-displacement source.
func (a *Asm) FAluDisp(op byte, dst, base Reg, disp int32, f64 bool) {
	a.fmemDisp(op, dst, base, disp, f64)
}

// YInsertF128 is AVX's floating-domain insertion, requiring no AVX2.
func (a *Asm) YInsertF128(dst, src256, src128 Reg, lane byte) {
	a.vex3RRIMapL(vexMap0F3A, 1, 0x18, dst, src256, src128, lane, 1)
}

func (a *Asm) YFPackedMemIdx(op byte, dst, src1, base, index Reg, disp int32, f64 bool) {
	a.vex3MemIdxL(vexMap0F, packedPP(f64), op, dst, src1, true, base, index, disp, 1)
}

// YPMaskMovDLoadIdx emits VPMASKMOVD ymmDst, ymmMask, [base+index+disp] (AVX2).
// Loads 32-bit lanes where bit 31 of ymmMask is 1, zeros 0-mask lanes, and suppresses
// memory faults on 0-mask lanes.
func (a *Asm) YPMaskMovDLoadIdx(dst, mask, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 1, 0x8C, dst, mask, true, base, index, disp, 1)
}

// YBroadcastSD memory forms read exactly eight bytes and require only AVX.
// Register-source VBROADCASTSD requires AVX2 and is deliberately not used.
func (a *Asm) YBroadcastSDLoadDisp(dst, base Reg, disp int32) {
	a.vex3MemDispL(vexMap0F38, 1, 0x19, dst, 0, false, base, disp, 1)
}
func (a *Asm) YBroadcastSDLoadIdx(dst, base, index Reg, disp int32) {
	a.vex3MemIdxL(vexMap0F38, 1, 0x19, dst, 0, false, base, index, disp, 1)
}
func (a *Asm) YBroadcastSDRipPlaceholder(dst Reg) int {
	if regallocCheckEnabled {
		a.regallocFPWrite(regallocFPRegMask(dst))
	}
	a.vex3MemPrefixL(vexMap0F38, 1, dst, 0, false, RAX, 0, false, 1)
	a.emit(0x19, ((byte(dst)&7)<<3)|0x05)
	a.recordRipAddress()
	off := a.Len()
	a.imm32(0)
	return off
}
