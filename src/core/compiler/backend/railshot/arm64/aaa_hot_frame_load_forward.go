// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) rememberFrameStore(local int, reg Reg) {
	f.frameForwardEnd = 0
	f.frameForwardLocalLive = false
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || (f.localType[local] != mtI32 && f.localType[local] != mtI64) || reg == SP || f.a.Len() < 4 {
		return
	}
	source, offset, wide, ok := spStoreImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && wide && source == reg && int32(offset) == f.localOff(local) {
		f.frameForwardEnd, f.frameForwardOff, f.frameForwardReg = uint32(f.a.Len()), int32(offset), reg
		f.frameForwardLocal, f.frameForwardLocalLive = local, true
	}
}

func (f *fn) frameForwardSource(offset int32) (Reg, bool) {
	if f.frameForwardEnd == 0 || f.frameForwardOff != offset || !f.opt(optStoreLoadFwd) {
		return regNone, false
	}
	start, end := int(f.frameForwardEnd), f.a.Len()
	if end < start || end-start > 48 {
		f.frameForwardEnd = 0
		return regNone, false
	}
	source := f.frameForwardReg
	for pc := start; pc < end; pc += 4 {
		writes, ok := frameForwardWord(rdWord(f.a.B, pc))
		if !ok || writes&(uint32(1)<<source|uint32(1)<<linMemReg) != 0 {
			f.frameForwardEnd = 0
			return regNone, false
		}
	}
	return source, true
}

func (f *fn) forwardFrameLoad(dst Reg, offset int32) bool {
	source, ok := f.frameForwardSource(offset)
	if !ok {
		return false
	}
	if dst != source {
		f.a.MovReg64(dst, source)
	}
	f.stats.peep("frame-load-forward")
	return true
}

func frameForwardWord(w uint32) (uint32, bool) {
	// Plain scalar unsigned-offset loads may read frame homes. Stores to SP
	// decline, including another width/overlapping slot. Other stores must
	// have the pinned linear-memory base; arbitrary native pointers may alias
	// the frame. No writeback admitted.
	if w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 && w>>22&3 <= 1 {
		if w&(1<<22) != 0 {
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		return 0, w>>5&31 == uint32(linMemReg)
	}
	// The only admitted register-offset store has the pinned linear-memory base.
	// Linear memory cannot alias a native frame. Exclude atomics and writeback.
	if w&0x3fe00c00 == 0x38200800 && w>>5&31 == uint32(linMemReg) {
		return 0, true
	}
	x, ok := guardedIntegerWord(w)
	return x.writes, ok
}

func spFPStoreImm(w uint32) (rt Reg, offset uint32, f64 bool, ok bool) {
	if (w>>5)&31 != 31 {
		return 0, 0, false, false
	}
	switch w & 0xffc00000 {
	case 0xbd000000: // STR St, [SP, #imm12*4]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 2, false, true
	case 0xfd000000: // STR Dt, [SP, #imm12*8]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 3, true, true
	}
	return 0, 0, false, false
}

func spFPLoadImm(w uint32) (rt Reg, offset uint32, f64 bool, ok bool) {
	if (w>>5)&31 != 31 {
		return 0, 0, false, false
	}
	switch w & 0xffc00000 {
	case 0xbd400000: // LDR St, [SP, #imm12*4]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 2, false, true
	case 0xfd400000: // LDR Dt, [SP, #imm12*8]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 3, true, true
	}
	return 0, 0, false, false
}

func (f *fn) rememberFPFrameStore(local int, reg Reg, f64 bool) {
	f.fpFrameForwardEnd = 0
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || f.a.Len() < 4 {
		return
	}
	source, offset, is64, ok := spFPStoreImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && is64 == f64 && source == reg && int32(offset) == f.localOff(local) {
		f.fpFrameForwardEnd = uint32(f.a.Len())
		f.fpFrameForwardOff = int32(offset)
		f.fpFrameForwardReg = reg
		f.fpFrameForwardF64 = f64
	}
}

func (f *fn) rememberFPFrameLoad(reg Reg, disp int32, f64 bool) {
	f.fpFrameForwardEnd = 0
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || f.a.Len() < 4 {
		return
	}
	rt, offset, is64, ok := spFPLoadImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && is64 == f64 && rt == reg && int32(offset) == disp {
		f.fpFrameForwardEnd = uint32(f.a.Len())
		f.fpFrameForwardOff = int32(offset)
		f.fpFrameForwardReg = reg
		f.fpFrameForwardF64 = f64
	}
}

func (f *fn) fpFrameForwardSource(offset int32, f64 bool) (Reg, bool) {
	if f.fpFrameForwardEnd == 0 || f.fpFrameForwardOff != offset || f.fpFrameForwardF64 != f64 || !f.opt(optStoreLoadFwd) {
		return regNone, false
	}
	start, end := int(f.fpFrameForwardEnd), f.a.Len()
	if end < start || end-start > 48 {
		f.fpFrameForwardEnd = 0
		return regNone, false
	}
	source := f.fpFrameForwardReg
	for pc := start; pc < end; pc += 4 {
		fpWrites, ok := fpFrameForwardWord(rdWord(f.a.B, pc))
		if !ok || fpWrites&(uint32(1)<<source) != 0 {
			f.fpFrameForwardEnd = 0
			return regNone, false
		}
	}
	return source, true
}

func (f *fn) forwardFPFrameLoad(dst Reg, offset int32, f64 bool) bool {
	source, ok := f.fpFrameForwardSource(offset, f64)
	if !ok {
		return false
	}
	if dst != source {
		f.a.FmovReg(dst, source, f64)
	}
	f.stats.peep("fp-frame-load-forward")
	return true
}

func fpFrameForwardWord(w uint32) (uint32, bool) {
	// Plain scalar GP unsigned-offset loads/stores and pure GP ALU ops write no FP regs.
	// Reject any store whose base is not linMemReg (could alias SP).
	if w&0x3b000000 == 0x39000000 && w>>22&3 <= 1 {
		isLoad := w&(1<<22) != 0
		isFP := w&(1<<26) != 0
		if isLoad {
			if isFP {
				return uint32(1) << (w & 31), true
			}
			return 0, true
		}
		// Store: only linear-memory base is safe against aliasing SP.
		return 0, w>>5&31 == uint32(linMemReg)
	}
	// Register-offset store to linMemReg writes no FP regs and cannot alias SP.
	if w&0x3fe00c00 == 0x38200800 && w>>5&31 == uint32(linMemReg) {
		return 0, true
	}
	// Scalar FP data-processing instructions: bits [28:24] == 0b11110 (0x1e).
	// Exclude bit 31 == 1 and bit 29 == 1; all standard scalar FP ops have bits [31:24] == 0x1e.
	if w&0xff000000 == 0x1e000000 {
		// FCMP / FCMPE (bits [21:10] pattern: bit 21==1, bits [13:10]==0b1000) writes NZCV only.
		if w&0x00203c00 == 0x00202000 && w&0x00000007 == 0 {
			return 0, true
		}
		// Other scalar FP ops (FMOV, FADD, FSUB, FMUL, FDIV, FABS, FNEG, FSQRT, FCSEL, FCVT)
		// write Rd (bits [4:0]) — unless it is an FP-to-GP move/convert (bits [20:16] / op).
		// Marking Rd as written in FP is conservatively safe even for FP-to-GP ops.
		return uint32(1) << (w & 31), true
	}
	if _, ok := guardedIntegerWord(w); ok {
		return 0, true
	}
	return 0, false
}
