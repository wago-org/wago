// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// decodeARM64Word reads the i-th 32-bit instruction from asm buffer b.
func decodeARM64Word(b []byte, idx int) uint32 {
	o := idx * 4
	return uint32(b[o]) | uint32(b[o+1])<<8 | uint32(b[o+2])<<16 | uint32(b[o+3])<<24
}

// execMiniARM64 interprets the small subset of ARM64 instructions emitted by
// emitParallelMoves (MOV W/X, BFI, LSR, MOVZ/MOVK) on a 32-register state to
// prove exact end-to-end semantics of parallel moves including Tier C lo32/hi32.
func execMiniARM64(t *testing.T, code []byte, regs *[32]uint64) {
	t.Helper()
	if len(code)%4 != 0 {
		t.Fatalf("code len %d not multiple of 4", len(code))
	}
	readReg := func(r uint32) uint64 {
		if r == 31 {
			return 0
		}
		return regs[r]
	}
	writeReg := func(r uint32, v uint64) {
		if r != 31 {
			regs[r] = v
		}
	}
	for i := 0; i < len(code)/4; i++ {
		w := decodeARM64Word(code, i)
		rd := w & 0x1f
		rn := (w >> 5) & 0x1f
		rm := (w >> 16) & 0x1f
		switch {
		// ORR Xd, XZR, Xm (MOV Xd, Xm): 0xAA0003E0
		case (w & 0xFFE0FFE0) == 0xAA0003E0:
			writeReg(rd, readReg(rm))
		// ORR Wd, WZR, Wm (MOV Wd, Wm): 0x2A0003E0
		case (w & 0xFFE0FFE0) == 0x2A0003E0:
			writeReg(rd, uint64(uint32(readReg(rm))))
		// BFM Xd, Xn, #immr, #imms (BFI 64-bit): 0xB3400000
		case (w & 0xFFC00000) == 0xB3400000:
			immr := (w >> 16) & 0x3f
			imms := (w >> 10) & 0x3f
			dst := readReg(rd)
			src := readReg(rn)
			if immr == 0 && imms == 31 {
				// BFI Xd, Xn, #0, #32 -> replace bits 0..31, preserve bits 32..63
				writeReg(rd, (dst&0xFFFF_FFFF_0000_0000)|(src&0xFFFF_FFFF))
			} else if immr == 32 && imms == 31 {
				// BFI Xd, Xn, #32, #32 -> replace bits 32..63, preserve bits 0..31
				writeReg(rd, (dst&0xFFFF_FFFF)|((src&0xFFFF_FFFF)<<32))
			} else {
				t.Fatalf("unsupported BFM encoding %#08x (immr=%d imms=%d)", w, immr, imms)
			}
		// UBFM Xd, Xn, #immr, #imms (LSR Xd, Xn, #32): 0xD3400000
		case (w & 0xFFC00000) == 0xD3400000:
			immr := (w >> 16) & 0x3f
			imms := (w >> 10) & 0x3f
			if imms == 63 {
				writeReg(rd, readReg(rn)>>immr)
			} else {
				t.Fatalf("unsupported UBFM encoding %#08x (immr=%d imms=%d)", w, immr, imms)
			}
		default:
			t.Fatalf("unsupported instruction %#08x at word %d", w, i)
		}
	}
}

func TestEmitParallelMovesTierCLo32RegOverlap(t *testing.T) {
	runMoves := func(t *testing.T, moves []irParMove, init [32]uint64) [32]uint64 {
		t.Helper()
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		var f zT1Fn
		f.a = &a64.Asm{}
		e := &irEmitter{f: &f, ir: ir}
		e.emitParallelMoves(moves, false)
		regs := init
		execMiniARM64(t, f.a.B, &regs)
		return regs
	}

	t.Run("ordered_lo32_dst_must_wait_for_reg_src", func(t *testing.T) {
		// Move 0: X5.lo32 <- X6 (protected Phi destination on X5, where X5.hi32 is live!)
		// Move 1: X7      <- X5 (reads X5's old low 32 bits as plain irLocReg!)
		// Move 1 MUST execute before Move 0, otherwise X5.lo32 is overwritten before X7 reads it.
		var init [32]uint64
		init[5] = 0xAAAA_BBBB_1111_2222
		init[6] = 0x0000_0000_3333_4444
		init[7] = 0x9999_9999_9999_9999
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocLo32, reg: X5, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocReg, reg: X7, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI32},
			},
		}
		got := runMoves(t, moves, init)
		wantX5 := uint64(0xAAAA_BBBB_3333_4444)
		wantX7 := uint64(0x0000_0000_1111_2222)
		if got[5] != wantX5 {
			t.Fatalf("X5 = %#016x, want %#016x", got[5], wantX5)
		}
		if got[7] != wantX7 {
			t.Fatalf("X7 = %#016x, want %#016x", got[7], wantX7)
		}
	})

	t.Run("cycle_lo32_and_reg", func(t *testing.T) {
		// Swap X5.lo32 <-> X6 (where X5.hi32 must be preserved!).
		var init [32]uint64
		init[5] = 0xDEAD_BEEF_1111_2222
		init[6] = 0x0000_0000_3333_4444
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocLo32, reg: X5, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI32},
			},
		}
		got := runMoves(t, moves, init)
		wantX5 := uint64(0xDEAD_BEEF_3333_4444)
		wantX6 := uint64(0x0000_0000_1111_2222)
		if got[5] != wantX5 {
			t.Fatalf("X5 = %#016x, want %#016x", got[5], wantX5)
		}
		if got[6] != wantX6 {
			t.Fatalf("X6 = %#016x, want %#016x", got[6], wantX6)
		}
	})

	t.Run("cycle_reg_dst_and_hi32_src", func(t *testing.T) {
		// Move 0: X5 <- X6 (plain irLocReg write zeroes X5.hi32)
		// Move 1: X6 <- X5.hi32 (reads X5's old upper 32 bits)
		var init [32]uint64
		init[5] = 0xCAFE_BABE_1111_2222
		init[6] = 0x0000_0000_5555_6666
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32},
				src: irMoveLoc{kind: irLocHi32, reg: X5, typ: mtI32},
			},
		}
		got := runMoves(t, moves, init)
		wantX5 := uint64(0x0000_0000_5555_6666)
		wantX6 := uint64(0x0000_0000_CAFE_BABE)
		if got[5] != wantX5 {
			t.Fatalf("X5 = %#016x, want %#016x", got[5], wantX5)
		}
		if got[6] != wantX6 {
			t.Fatalf("X6 = %#016x, want %#016x", got[6], wantX6)
		}
	})

	t.Run("swap_lo32_and_hi32_same_reg", func(t *testing.T) {
		// Move 0: X5.lo32 <- X5.hi32
		// Move 1: X5.hi32 <- X5 (reads X5.lo32)
		var init [32]uint64
		init[5] = 0xAAAA_BBBB_1111_2222
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocLo32, reg: X5, typ: mtI32},
				src: irMoveLoc{kind: irLocHi32, reg: X5, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocHi32, reg: X5, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI32},
			},
		}
		got := runMoves(t, moves, init)
		wantX5 := uint64(0x1111_2222_AAAA_BBBB)
		if got[5] != wantX5 {
			t.Fatalf("X5 = %#016x, want %#016x", got[5], wantX5)
		}
	})
}
