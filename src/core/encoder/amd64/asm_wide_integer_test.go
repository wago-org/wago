// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"testing"
)

// Encodings independently checked with GNU as and objdump on AMD64.
func TestWideIntegerSLPEncodings(t *testing.T) {
	for _, tc := range []struct {
		emit func(*Asm)
		want []byte
	}{
		{func(a *Asm) { a.YBroadcastDLoadDisp(13, RSP, 0) }, []byte{0xc4, 0x62, 0x7d, 0x58, 0x2c, 0x24}},
		{func(a *Asm) { a.YBroadcastDLoadIdx(8, R12, R9, 32) }, []byte{0xc4, 0x02, 0x7d, 0x58, 0x44, 0x0c, 0x20}},
		{func(a *Asm) { a.YPshufd(9, 10, 0xb1) }, []byte{0xc4, 0x41, 0x7d, 0x70, 0xca, 0xb1}},
		{func(a *Asm) { a.YExtractI128(11, 12, 1) }, []byte{0xc4, 0x43, 0x7d, 0x39, 0xe3, 0x01}},
		{func(a *Asm) { a.YExtractI128(0, 0, 1) }, []byte{0xc4, 0xe3, 0x7d, 0x39, 0xc0, 0x01}},
		{func(a *Asm) { a.VMovGprToXmm(0, RAX, false) }, []byte{0xc4, 0xe1, 0x79, 0x6e, 0xc0}},
		{func(a *Asm) { a.VMovGprToXmm(12, RAX, true) }, []byte{0xc4, 0x61, 0xf9, 0x6e, 0xe0}},
		{func(a *Asm) { a.YPbroadcastd(10, 10) }, []byte{0xc4, 0x42, 0x7d, 0x58, 0xd2}},
		{func(a *Asm) { a.YPbroadcastq(7, 7) }, []byte{0xc4, 0xe2, 0x7d, 0x59, 0xff}},
		{func(a *Asm) { a.YPmovzxbd(12, 12) }, []byte{0xc4, 0x42, 0x7d, 0x31, 0xe4}},
		{func(a *Asm) { a.YPblendvb(6, 6, 4, 12) }, []byte{0xc4, 0xe3, 0x4d, 0x4c, 0xf4, 0xc0}},
		{func(a *Asm) { a.YPblendd(15, 15, 14, 0xAA) }, []byte{0xc4, 0x43, 0x05, 0x02, 0xfe, 0xaa}},
	} {
		var a Asm
		tc.emit(&a)
		if !bytes.Equal(a.B, tc.want) {
			t.Fatalf("got %x want %x", a.B, tc.want)
		}
	}
}
