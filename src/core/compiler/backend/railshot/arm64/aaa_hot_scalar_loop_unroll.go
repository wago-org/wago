// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// scalarLoopVectorWord accepts register-only vector operations while
// distinguishing vector register fields from general-purpose register fields.
func scalarLoopVectorWord(word uint32) (Reg, bool) {
	const twoRegs = uint32(31 | 31<<5)
	const threeRegs = twoRegs | 31<<16
	switch word &^ twoRegs {
	case 0x4e010c00, 0x4e020c00, 0x4e040c00, 0x4e080c00: // DUP from general-purpose register
		return regNone, true
	}
	switch word &^ (threeRegs | 1<<22) {
	case 0x4e200c00, 0x6e200c00, 0x4e202c00, 0x6e202c00: // SQADD, UQADD, SQSUB, UQSUB, B/H
		return regNone, true
	}
	if word&^uint32(twoRegs|7<<16) == 0x4f00e400 { // MOVI Vd.16B, #imm
		return regNone, true
	}
	lane := word >> 16 & 31
	shape := word &^ threeRegs
	if shape == 0x0e003c00 && lane&7 != 0 || shape == 0x4e003c00 && lane&15 == 8 { // UMOV to W/X
		rd := Reg(word & 31)
		if rd == 31 {
			return regNone, true
		}
		return rd, true
	}
	return regNone, false
}

// scalarLoopSources identifies only the register fields of a proved word.
// Immediate bits must never be rewritten as if they named registers.
func scalarLoopSources(word uint32) uint32 {
	switch word &^ uint32(31|31<<5) {
	case 0x4e010c00, 0x4e020c00, 0x4e040c00, 0x4e080c00, // DUP GPR -> SIMD
		0x1e270000, 0x9e670000, // FMOV GPR -> S/D
		0x1e220000, 0x1e620000, 0x9e220000, 0x9e620000, // SCVTF
		0x1e230000, 0x1e630000, 0x9e230000, 0x9e630000: // UCVTF
		return 1 << 5
	}
	switch {
	case word&0x1f800000 == 0x11000000, word&0x1f800000 == 0x12000000,
		word&0x1f800000 == 0x13000000 && (word>>29)&3 != 1:
		return 1 << 5
	case word&0x1f200000 == 0x0b000000, scalarLoopExtendedAdd(word),
		word&0x1f000000 == 0x0a000000, word&0x7fe0fc00 == 0x1ac00800, word&0x7fe00c00 == 0x1a800000:
		return 1<<5 | 1<<16
	case word&0x1f000000 == 0x1b000000:
		return 1<<5 | 1<<10 | 1<<16
	}
	return 0
}
