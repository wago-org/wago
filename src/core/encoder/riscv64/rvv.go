// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package riscv64

// VReg names one of the 32 architectural RVV 1.0 vector registers (v0..v31).
type VReg uint8

const (
	V0 VReg = iota
	V1
	V2
	V3
	V4
	V5
	V6
	V7
	V8
	V9
	V10
	V11
	V12
	V13
	V14
	V15
	V16
	V17
	V18
	V19
	V20
	V21
	V22
	V23
	V24
	V25
	V26
	V27
	V28
	V29
	V30
	V31
)

// SEW encodes the RVV 1.0 selected element width field (vtype[5:3]).
type SEW uint8

const (
	SEW8  SEW = 0
	SEW16 SEW = 1
	SEW32 SEW = 2
	SEW64 SEW = 3
)

// LMUL encodes the RVV 1.0 vector register group multiplier field (vtype[2:0]).
type LMUL uint8

const (
	LMUL1  LMUL = 0
	LMUL2  LMUL = 1
	LMUL4  LMUL = 2
	LMUL8  LMUL = 3
	LMULF8 LMUL = 5
	LMULF4 LMUL = 6
	LMULF2 LMUL = 7
)

// VType builds an 11-bit RVV 1.0 vtypei immediate for Vsetvli.
func VType(sew SEW, lmul LMUL, tailAgnostic, maskAgnostic bool) uint32 {
	v := uint32(sew&0x7)<<3 | uint32(lmul&0x7)
	if tailAgnostic {
		v |= 1 << 6
	}
	if maskAgnostic {
		v |= 1 << 7
	}
	return v
}

func (a *Asm) vregs(regs ...VReg) bool {
	if a.err != nil {
		return false
	}
	for _, r := range regs {
		if r > V31 {
			a.fail("vector register outside v0..v31")
			return false
		}
	}
	return true
}

func rvvLoadStoreWidth(elemBits uint8) (uint32, bool) {
	switch elemBits {
	case 8:
		return 0, true
	case 16:
		return 5, true
	case 32:
		return 6, true
	case 64:
		return 7, true
	default:
		return 0, false
	}
}

// Vsetvli sets vector length vl from AVL in rs1 and vtypei[10:0], writing vl to rd.
func (a *Asm) Vsetvli(rd, rs1 Reg, vtypei uint32) {
	if !a.registers(rd, rs1) {
		return
	}
	if vtypei > 0x7ff {
		a.fail("vsetvli vtypei outside 11-bit immediate")
		return
	}
	if regallocCheckEnabled && len(a.B)&3 == 0 {
		a.regallocDefinition(rd, false)
	}
	a.word(0x57 | uint32(rd)<<7 | 7<<12 | uint32(rs1)<<15 | (vtypei&0x7ff)<<20)
}

// Vle emits an unmasked unit-stride RVV vector load (vle8/16/32/64.v vd, (base)).
func (a *Asm) Vle(vd VReg, base Reg, elemBits uint8) {
	if !a.vregs(vd) || !a.registers(base) {
		return
	}
	w, ok := rvvLoadStoreWidth(elemBits)
	if !ok {
		a.fail("unsupported RVV element width")
		return
	}
	// vm=1 (bit 25), mop=00, lumop=00000, nf=000, opcode=0x07 (LOAD-FP)
	a.word(0x07 | uint32(vd)<<7 | w<<12 | uint32(base)<<15 | 1<<25)
}

// Vse emits an unmasked unit-stride RVV vector store (vse8/16/32/64.v vs3, (base)).
func (a *Asm) Vse(vs3 VReg, base Reg, elemBits uint8) {
	if !a.vregs(vs3) || !a.registers(base) {
		return
	}
	w, ok := rvvLoadStoreWidth(elemBits)
	if !ok {
		a.fail("unsupported RVV element width")
		return
	}
	// vm=1 (bit 25), mop=00, sumop=00000, nf=000, opcode=0x27 (STORE-FP)
	a.word(0x27 | uint32(vs3)<<7 | w<<12 | uint32(base)<<15 | 1<<25)
}

func (a *Asm) opv(funct6, funct3 uint32, vd, vs2, vs1 uint8) {
	a.word(0x57 | uint32(vd)<<7 | funct3<<12 | uint32(vs1)<<15 | uint32(vs2)<<20 | 1<<25 | funct6<<26)
}

func (a *Asm) opvv(funct6, funct3 uint32, vd, vs2, vs1 VReg) {
	if a.vregs(vd, vs2, vs1) {
		a.opv(funct6, funct3, uint8(vd), uint8(vs2), uint8(vs1))
	}
}

// Vector moves & splats (unmasked).
func (a *Asm) VmvVV(vd, vs1 VReg) {
	if a.vregs(vd, vs1) {
		a.opv(0x17, 0, uint8(vd), 0, uint8(vs1))
	}
}

func (a *Asm) VmvVX(vd VReg, rs1 Reg) {
	if a.vregs(vd) && a.registers(rs1) {
		a.opv(0x17, 4, uint8(vd), 0, uint8(rs1))
	}
}

func (a *Asm) VfmvVF(vd VReg, fs1 FReg) {
	if a.vregs(vd) && a.registers(Reg(fs1)) {
		a.opv(0x17, 5, uint8(vd), 0, uint8(fs1))
	}
}

func (a *Asm) VmvXS(rd Reg, vs2 VReg) {
	if a.registers(rd) && a.vregs(vs2) {
		if regallocCheckEnabled && len(a.B)&3 == 0 {
			a.regallocDefinition(rd, false)
		}
		a.opv(0x10, 2, uint8(rd), uint8(vs2), 0)
	}
}

func (a *Asm) VfmvFS(fd FReg, vs2 VReg) {
	if a.registers(Reg(fd)) && a.vregs(vs2) {
		if regallocCheckEnabled && len(a.B)&3 == 0 {
			a.regallocFloatDefinition(fd)
		}
		a.opv(0x10, 1, uint8(fd), uint8(vs2), 0)
	}
}

// Integer vector arithmetic / bitwise / shift (.vv, OPIVV funct3=0).
func (a *Asm) VaddVV(vd, vs2, vs1 VReg)  { a.opvv(0x00, 0, vd, vs2, vs1) }
func (a *Asm) VsubVV(vd, vs2, vs1 VReg)  { a.opvv(0x02, 0, vd, vs2, vs1) }
func (a *Asm) VminuVV(vd, vs2, vs1 VReg) { a.opvv(0x04, 0, vd, vs2, vs1) }
func (a *Asm) VminVV(vd, vs2, vs1 VReg)  { a.opvv(0x05, 0, vd, vs2, vs1) }
func (a *Asm) VmaxuVV(vd, vs2, vs1 VReg) { a.opvv(0x06, 0, vd, vs2, vs1) }
func (a *Asm) VmaxVV(vd, vs2, vs1 VReg)  { a.opvv(0x07, 0, vd, vs2, vs1) }
func (a *Asm) VandVV(vd, vs2, vs1 VReg)  { a.opvv(0x09, 0, vd, vs2, vs1) }
func (a *Asm) VorVV(vd, vs2, vs1 VReg)   { a.opvv(0x0a, 0, vd, vs2, vs1) }
func (a *Asm) VxorVV(vd, vs2, vs1 VReg)  { a.opvv(0x0b, 0, vd, vs2, vs1) }
func (a *Asm) VsllVV(vd, vs2, vs1 VReg)  { a.opvv(0x25, 0, vd, vs2, vs1) }
func (a *Asm) VsrlVV(vd, vs2, vs1 VReg)  { a.opvv(0x28, 0, vd, vs2, vs1) }
func (a *Asm) VsraVV(vd, vs2, vs1 VReg)  { a.opvv(0x29, 0, vd, vs2, vs1) }

// Integer vector multiply and reductions (OPMVV funct3=2).
func (a *Asm) VmulVV(vd, vs2, vs1 VReg)     { a.opvv(0x25, 2, vd, vs2, vs1) }
func (a *Asm) VredsumVS(vd, vs2, vs1 VReg)  { a.opvv(0x00, 2, vd, vs2, vs1) }
func (a *Asm) VredandVS(vd, vs2, vs1 VReg)  { a.opvv(0x01, 2, vd, vs2, vs1) }
func (a *Asm) VredorVS(vd, vs2, vs1 VReg)   { a.opvv(0x02, 2, vd, vs2, vs1) }
func (a *Asm) VredxorVS(vd, vs2, vs1 VReg)  { a.opvv(0x03, 2, vd, vs2, vs1) }
func (a *Asm) VredminuVS(vd, vs2, vs1 VReg) { a.opvv(0x04, 2, vd, vs2, vs1) }
func (a *Asm) VredminVS(vd, vs2, vs1 VReg)  { a.opvv(0x05, 2, vd, vs2, vs1) }
func (a *Asm) VredmaxuVS(vd, vs2, vs1 VReg) { a.opvv(0x06, 2, vd, vs2, vs1) }
func (a *Asm) VredmaxVS(vd, vs2, vs1 VReg)  { a.opvv(0x07, 2, vd, vs2, vs1) }

// Floating-point vector arithmetic and reductions (OPFVV funct3=1).
func (a *Asm) VfaddVV(vd, vs2, vs1 VReg)     { a.opvv(0x00, 1, vd, vs2, vs1) }
func (a *Asm) VfsubVV(vd, vs2, vs1 VReg)     { a.opvv(0x02, 1, vd, vs2, vs1) }
func (a *Asm) VfminVV(vd, vs2, vs1 VReg)     { a.opvv(0x04, 1, vd, vs2, vs1) }
func (a *Asm) VfmaxVV(vd, vs2, vs1 VReg)     { a.opvv(0x06, 1, vd, vs2, vs1) }
func (a *Asm) VfdivVV(vd, vs2, vs1 VReg)     { a.opvv(0x20, 1, vd, vs2, vs1) }
func (a *Asm) VfmulVV(vd, vs2, vs1 VReg)     { a.opvv(0x24, 1, vd, vs2, vs1) }
func (a *Asm) VfmaccVV(vd, vs1, vs2 VReg)    { a.opvv(0x2c, 1, vd, vs2, vs1) }
func (a *Asm) VfredusumVS(vd, vs2, vs1 VReg) { a.opvv(0x01, 1, vd, vs2, vs1) }
func (a *Asm) VfredosumVS(vd, vs2, vs1 VReg) { a.opvv(0x03, 1, vd, vs2, vs1) }
