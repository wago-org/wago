// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) ldst(store bool, size int, rt, base Reg, disp int32) {
	switch {
	case disp >= 0 && disp%int32(size) == 0 && disp/int32(size) <= 0xFFF:
		off := uint32(disp)
		switch {
		case store && size == 8:
			f.a.Store64(rt, base, off)
		case store:
			f.a.Store32(rt, base, off)
		case size == 8:
			f.a.Load64(rt, base, off)
		default:
			f.a.Load32(rt, base, off)
		}
	case disp >= -256 && disp < 256:
		switch {
		case store && size == 8:
			f.a.Stur64(rt, base, disp)
		case store:
			f.a.Stur32(rt, base, disp)
		case size == 8:
			f.a.Ldur64(rt, base, disp)
		default:
			f.a.Ldur32(rt, base, disp)
		}
	case !store && disp < -256 && disp >= -0xfff:
		f.a.SubImm64(rt, base, uint32(-disp))
		if size == 8 {
			f.a.Load64(rt, rt, 0)
		} else {
			f.a.Load32(rt, rt, 0)
		}
	case disp >= 0:
		addr := rt
		remaining := uint32(disp)
		if store {
			addr = X16
			if rt == X16 || (base == X16 && base != SP) {
				// X17 can hold an exception root or indirect call target here.
				// Preserve it across the address calculation without enlarging
				// the function's permanent frame.
				f.a.SubSP64(16)
				previous := f.a.ObserveRegalloc(nil)
				f.a.Store64(X17, SP, 0)
				f.a.ObserveRegalloc(previous)
				addr = X17
				if base == SP {
					remaining += 16
				}
			}
		}
		from := base
		for remaining >= 0x1000 {
			step := remaining &^ uint32(0xfff)
			if step > 0xfff000 {
				step = 0xfff000
			}
			f.a.AddImm64LSL12(addr, from, step)
			remaining -= step
			from = addr
		}
		if remaining != 0 {
			f.a.AddImm64(addr, from, remaining)
		}
		switch {
		case store && size == 8:
			f.a.Store64(rt, addr, 0)
		case store:
			f.a.Store32(rt, addr, 0)
		case size == 8:
			f.a.Load64(rt, addr, 0)
		default:
			f.a.Load32(rt, addr, 0)
		}
		if base == SP {
			if store {
				f.a.ObserveFrameStore(rt, disp, size)
			} else {
				f.a.ObserveFrameLoad(rt, disp, size)
			}
		}
		if store && addr == X17 {
			previous := f.a.ObserveRegalloc(nil)
			f.a.Load64(X17, SP, 0)
			f.a.ObserveRegalloc(previous)
			f.a.AddSP64(16)
		}
	default:
		panic("arm64 ldst: byte offset out of range for a single load/store")
	}
}

func (f *fn) ld64(rt, base Reg, disp int32) {
	if base == SP && f.forwardFrameLoad(rt, disp) {
		return
	}
	if uint32(disp) <= 0xfff*8 && disp&7 == 0 {
		f.a.Load64(rt, base, uint32(disp))
		if base == SP {
			f.rememberFrameLoad(disp, rt)
		}
		return
	}
	f.ldst(false, 8, rt, base, disp)
	if base == SP {
		f.rememberFrameLoad(disp, rt)
	}
}

func (f *fn) st64(base Reg, disp int32, rt Reg) {
	if base == SP {
		f.invalidateFrameForwardOff(disp)
	}
	if uint32(disp) <= 0xfff*8 && disp&7 == 0 {
		f.a.Store64(rt, base, uint32(disp))
		return
	}
	f.ldst(true, 8, rt, base, disp)
}

func (f *fn) st32(base Reg, disp int32, rt Reg) {
	if base == SP {
		f.invalidateFrameForwardOff(disp)
		f.invalidateFrameForwardOff(disp &^ 7)
	}
	if uint32(disp) <= 0xfff*4 && disp&3 == 0 {
		f.a.Store32(rt, base, uint32(disp))
		return
	}
	f.ldst(true, 4, rt, base, disp)
}
