// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// SP-relative (and general base+disp) load/store helpers the port references as
// f.ld64/ld32/st64/st32. disp is a signed byte offset: a non-negative,
// size-aligned, imm12-scalable offset uses the scaled LDR/STR form; a small
// signed offset uses LDUR/STUR. Larger negative loads within the add/sub
// immediate range materialize the address in the destination register; stores
// must materialize an address explicitly so they cannot clobber a live source.
// Large SP-relative offsets also need an address register when EH frames grow
// beyond the scaled load/store immediate range.

// Float spill load/store helpers (fld/fst/stF) — scalar S/D via the encoder's
// FLoadDisp/FStoreDisp (scaled-imm or address-materialized fallback).
func (f *fn) fld(rt, base Reg, disp int32, f64 bool) {
	if base == SP && f.fpFrameForwardEnd != 0 && f.fpFrameForwardOff == disp && f.fpFrameForwardF64 == f64 && f.forwardFPFrameLoad(rt, disp, f64) {
		return
	}
	f.a.FLoadDisp(rt, base, disp, f64)
	if base == SP {
		f.rememberFPFrameLoad(rt, disp, f64)
	}
}
func (f *fn) fst(base Reg, disp int32, rt Reg, f64 bool) {
	if base == SP {
		f.fpFrameForwardEnd = 0
	}
	f.a.FStoreDisp(base, disp, rt, f64)
}
func (f *fn) stF(base Reg, disp int32, rt Reg, f64 bool) {
	if base == SP {
		f.fpFrameForwardEnd = 0
	}
	f.a.FStoreDisp(base, disp, rt, f64)
}
