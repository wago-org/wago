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
	"os"
)

var scalarLoopUnrollEnabled = os.Getenv("WAGO_ARM64_NO_SCALAR_LOOP_UNROLL") != "1"

// scalarLoopWord proves a position-independent integer instruction with no
// memory or control effect. It returns the destination, regNone for flag-only/NOP.
func scalarLoopWord(word uint32) (Reg, bool) {
	if word == 0xd503201f {
		return regNone, true
	}
	rd, rn := Reg(word&31), Reg(word>>5&31)
	switch {
	case word&0x1f800000 == 0x11000000: // ADD/SUB immediate;31 can mean SP
		if rn == 31 || rd == 31 && word&(1<<29) == 0 {
			return regNone, false
		}
	case word&0x1f800000 == 0x12000000: // logical immediate; non-flag Rd31 can mean SP
		if rn == 31 || rd == 31 && word&0x60000000 != 0x60000000 {
			return regNone, false
		}
	case word&0x7fe00c00 == 0x1a800000: // CSEL; its condition is not a register field
		if word>>12&15 >= 14 {
			return regNone, false
		}
	case word&0x1f200000 == 0x0b000000: // ADD/SUB shifted register
	case scalarLoopExtendedAdd(word):
		// The extended-register form can use either Rn or Rd as SP.
		if rn == 31 || rd == 31 {
			return regNone, false
		}
	case word&0x1f000000 == 0x0a000000: // logical shifted register, including MOV
	case word&0x1f800000 == 0x12800000: // MOVN/MOVZ/MOVK
	case word&0x7fe0fc00 == 0x1ac00800: // UDIV has no architectural trap; control checks are copied separately
	case word&0x1f000000 == 0x1b000000: // integer multiply/add/subtract
	default:
		return regNone, false
	}
	if rd == 31 {
		return regNone, true
	}
	return rd, true
}

// scalarLoopFloatWord proves position-independent scalar floating-point work.
// FP destinations are not GP registers, so only float-to-integer conversions
// return a destination for the reserved-register check in the graph copier.
func scalarLoopFloatWord(word uint32) (Reg, bool) {
	const (
		threeRegs = uint32(31 | 31<<5 | 31<<16)
		twoRegs   = uint32(31 | 31<<5)
		cmpRegs   = uint32(31<<5 | 31<<16)
		fpImm     = uint32(31 | 0xff<<13)
	)
	switch word &^ threeRegs {
	case 0x1e200800, 0x1e600800, // FMUL S/D
		0x1e201800, 0x1e601800, // FDIV S/D
		0x1e202800, 0x1e602800, // FADD S/D
		0x1e203800, 0x1e603800: // FSUB S/D
		return regNone, true
	}
	switch word &^ twoRegs {
	case 0x1e270000, 0x9e670000, // FMOV GPR -> S/D
		0x4e205800, // CNT Vd.8B
		0x0e31b800: // ADDV Bd,Vn.8B
		return regNone, true
	case 0x1e260000, 0x9e660000: // FMOV S/D -> GPR
		rd := Reg(word & 31)
		if rd == 31 {
			return regNone, true
		}
		return rd, true
	case 0x1e220000, 0x1e620000, 0x9e220000, 0x9e620000, // SCVTF
		0x1e230000, 0x1e630000, 0x9e230000, 0x9e630000, // UCVTF
		0x1e21c000, 0x1e61c000, // FSQRT
		0x1e244000, 0x1e644000, // FRINTN
		0x1e24c000, 0x1e64c000, // FRINTP
		0x1e254000, 0x1e654000, // FRINTM
		0x1e25c000, 0x1e65c000: // FRINTZ
		return regNone, true
	case 0x1e380000, 0x1e780000, 0x9e380000, 0x9e780000, // FCVTZS
		0x1e390000, 0x1e790000, 0x9e390000, 0x9e790000: // FCVTZU
		rd := Reg(word & 31)
		if rd == 31 {
			return regNone, true
		}
		return rd, true
	}
	switch word &^ cmpRegs {
	case 0x1e202000, 0x1e602000: // FCMP S/D
		return regNone, true
	}
	if word&^uint32(31<<5) == 0x1e202008 || word&^uint32(31<<5) == 0x1e602008 { // FCMP S/D, #0.0
		return regNone, true
	}
	switch word &^ fpImm {
	case 0x1e201000, 0x1e601000: // FMOV S/D, immediate
		return regNone, true
	}
	return regNone, false
}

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

// Accept the unshifted extended ADD forms emitted by Railshot. They do
// not change flags, and their register fields match a shifted-register ADD.
func scalarLoopExtendedAdd(word uint32) bool {
	if word&0x7fe01c00 != 0x0b200000 {
		return false
	}
	wide := word>>31 != 0
	switch word >> 13 & 7 {
	case 4, 5: // SXTB, SXTH
		return true
	case 2, 6: // UXTW, SXTW
		return wide
	default:
		return false
	}
}

const scalarLoopFence = 0xd5033bbf // DMB ISH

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
	case word&0x1f800000 == 0x11000000, word&0x1f800000 == 0x12000000:
		return 1 << 5
	case word&0x1f200000 == 0x0b000000, scalarLoopExtendedAdd(word),
		word&0x1f000000 == 0x0a000000, word&0x7fe0fc00 == 0x1ac00800, word&0x7fe00c00 == 0x1a800000:
		return 1<<5 | 1<<16
	case word&0x1f000000 == 0x1b000000:
		return 1<<5 | 1<<10 | 1<<16
	}
	return 0
}

func renameScalarLoopReads(word uint32, from, to Reg) uint32 {
	fields := scalarLoopSources(word)
	for _, shift := range []uint{5, 10, 16} {
		if fields&(1<<shift) != 0 && Reg(word>>shift&31) == from {
			word = word&^(31<<shift) | uint32(to)<<shift
		}
	}
	return word
}

// A four-iteration group retains an exit test after every iteration. A unique
// pinned induction variable advances once per group; intermediate indexes are
// computed from its original value, breaking the serial increment chain.
func (f *fn) unrollScalarLatch(fr *ctrlFrame, cc Cond) bool {
	if !f.opt(optScalarLoopUnroll) || !f.hasLoop || profileEnabled || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || f.policy.CompactNative || f.a.ReserveBranch19 || f.stats != nil && f.stats.RecordSources || fr.paramN != 0 || uint8(cc) >= 14 {
		return false
	}
	start, end := fr.controlSite, f.a.Len()
	if f.loopInterruptible() {
		start += loopInterruptCheckBytes
	}
	if start < 0 || end-start < 8 || end-start > 32 || (end-start)&3 != 0 {
		return false
	}
	var words [8]uint32
	n := (end - start) / 4
	used := regMask(0)
	increment := -1
	counter := regNone
	fenced, vector := false, false
	for i := 0; i < n; i++ {
		word := binary.LittleEndian.Uint32(f.a.B[start+4*i:])
		words[i] = word
		rd, ok := scalarLoopWord(word)
		if !ok {
			rd, ok = scalarLoopFloatWord(word)
		}
		if !ok {
			rd, ok = scalarLoopVectorWord(word)
			vector = vector || ok
		}
		if word == scalarLoopFence {
			ok = true
			fenced = true
		}
		if !ok || rd != regNone && (f.reserved.has(rd) || rd == X18 || rd == X26 || rd == X28 || rd == Reg(29) || rd == Reg(30)) {
			return false
		}
		if rd != regNone {
			used = used.add(rd)
		}
		fields := scalarLoopSources(word)
		for _, shift := range []uint{5, 10, 16} {
			if fields&(1<<shift) != 0 {
				used = used.add(Reg(word >> shift & 31))
			}
		}
		// ADD{W,X} local,local,#1, without NZCV writes or a shifted immediate.
		if word&0x7fc00000 == 0x11000000 && word>>10&0xfff == 1 && rd == Reg(word>>5&31) && rd != regNone && f.pinnedLocalMask.has(rd) {
			if increment != -1 {
				return false
			}
			increment, counter = i, rd
		}
	}
	if increment < 0 || increment == n-1 {
		return false
	}
	for i := 0; i < n; i++ {
		rd, ok := scalarLoopWord(words[i])
		if !ok {
			rd, ok = scalarLoopFloatWord(words[i])
		}
		if !ok {
			rd, _ = scalarLoopVectorWord(words[i])
		}
		if i != increment && rd == counter {
			return false
		}
	}
	last := words[n-1]
	// The final flags come from a genuine comparison of the updated index.
	cmpReg := last&0x7f20001f == 0x6b00001f
	cmpImm := last&0x7f80001f == 0x7100001f
	if !cmpReg && !cmpImm || Reg(last>>5&31) != counter && (!cmpReg || Reg(last>>16&31) != counter) {
		return false
	}
	temporary := regNone
	blocked := used.union(f.reserved).union(f.pinned).union(f.pinnedLocalMask)
	for _, r := range gpAlloc {
		if !blocked.has(r) && f.regUser[r] == nilNodeID {
			temporary = r
			break
		}
	}
	if temporary == regNone {
		return false
	}
	if fenced || vector && f.loopInterruptible() {
		blocked = blocked.add(temporary)
		for _, limit := range gpAlloc {
			if !blocked.has(limit) && f.regUser[limit] == nilNodeID {
				if f.unrollGuardedScalarLatch(start, words[:n], increment, counter, temporary, cc, limit) {
					f.stats.peep("scalar-loop-unroll")
					return true
				}
				break
			}
		}
		if fenced {
			return false
		}
	}
	if start == fr.controlSite && f.unrollGuardedScalarLatch(start, words[:n], increment, counter, temporary, cc, regNone) {
		f.stats.peep("scalar-loop-unroll")
		return true
	}
	// The first body is already emitted. Replace it only after every proof has
	// succeeded; a rejected candidate leaves the original instruction stream.
	f.truncateNativeCode(start)
	var exits [3]int
	for phase := 0; phase < 4; phase++ {
		current := counter
		if phase != 0 {
			current = temporary
		}
		for i := 0; i < n; i++ {
			word := words[i]
			if i == increment {
				current = temporary
				if phase == 3 {
					current = counter
				}
				word = word&^uint32(0xfff<<10|31) | uint32(phase+1)<<10 | uint32(current)
			} else {
				word = renameScalarLoopReads(word, counter, current)
			}
			f.a.B = binary.LittleEndian.AppendUint32(f.a.B, word)
		}
		if phase < 3 {
			exits[phase] = f.a.Bcond(invertCond(cc))
		} else {
			f.patchBranch19(f.a.Bcond(cc), fr.controlSite)
		}
	}
	complete := f.a.Branch()
	for _, exit := range exits {
		f.patchBranch19(exit, f.a.Len())
	}
	// All early exits carry their exact updated index in the free temporary.
	f.a.B = binary.LittleEndian.AppendUint32(f.a.B, 0xaa0003e0|uint32(temporary)<<16|uint32(counter))
	f.patchBranch26(complete, f.a.Len())
	f.stats.peep("scalar-loop-unroll")
	return true
}
