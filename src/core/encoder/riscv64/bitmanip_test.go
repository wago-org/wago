// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package riscv64

import (
	"encoding/binary"
	"testing"
)

func TestBitmanipZbaZbbEncodings(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		// Zba: rd=x10, rs1=x11, rs2=x12
		{"add.uw", func(a *Asm) { a.AddUW(X10, X11, X12) }, 0x08c5853b},
		{"sh1add", func(a *Asm) { a.Sh1add(X10, X11, X12) }, 0x20c5a533},
		{"sh2add", func(a *Asm) { a.Sh2add(X10, X11, X12) }, 0x20c5c533},
		{"sh3add", func(a *Asm) { a.Sh3add(X10, X11, X12) }, 0x20c5e533},
		// Zbb unary: rd=x10, rs1=x11
		{"clz", func(a *Asm) { a.Clz(X10, X11) }, 0x60059513},
		{"clzw", func(a *Asm) { a.Clzw(X10, X11) }, 0x6005951b},
		{"ctz", func(a *Asm) { a.Ctz(X10, X11) }, 0x60159513},
		{"ctzw", func(a *Asm) { a.Ctzw(X10, X11) }, 0x6015951b},
		{"cpop", func(a *Asm) { a.Cpop(X10, X11) }, 0x60259513},
		{"cpopw", func(a *Asm) { a.Cpopw(X10, X11) }, 0x6025951b},
		{"sext.b", func(a *Asm) { a.SextB(X10, X11) }, 0x60459513},
		{"sext.h", func(a *Asm) { a.SextH(X10, X11) }, 0x60559513},
		{"rev8", func(a *Asm) { a.Rev8(X10, X11) }, 0x6b85d513},
		// Zbb binary: rd=x10, rs1=x11, rs2=x12
		{"rol", func(a *Asm) { a.Rol(X10, X11, X12) }, 0x60c59533},
		{"rolw", func(a *Asm) { a.Rolw(X10, X11, X12) }, 0x60c5953b},
		{"ror", func(a *Asm) { a.Ror(X10, X11, X12) }, 0x60c5d533},
		{"rorw", func(a *Asm) { a.Rorw(X10, X11, X12) }, 0x60c5d53b},
		{"min", func(a *Asm) { a.Min(X10, X11, X12) }, 0x0ac5c533},
		{"minu", func(a *Asm) { a.Minu(X10, X11, X12) }, 0x0ac5d533},
		{"max", func(a *Asm) { a.Max(X10, X11, X12) }, 0x0ac5e533},
		{"maxu", func(a *Asm) { a.Maxu(X10, X11, X12) }, 0x0ac5f533},
	}
	for _, tc := range cases {
		var a Asm
		tc.emit(&a)
		if a.Err() != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, a.Err())
		}
		if len(a.B) != 4 {
			t.Fatalf("%s: expected 4 bytes, got %d", tc.name, len(a.B))
		}
		got := binary.LittleEndian.Uint32(a.B)
		if got != tc.want {
			t.Errorf("%s: got 0x%08x, want 0x%08x", tc.name, got, tc.want)
		}
	}
}
