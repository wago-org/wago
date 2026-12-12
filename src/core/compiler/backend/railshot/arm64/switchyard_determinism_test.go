// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// TestSwitchyardCompileDeterminism verifies that Workers=1 and Workers=4
// produce byte-identical native code across multi-wave RailIR + L1 modules
// (catching map-iteration non-determinism, serial/parallel wave clobber drift,
// and unreset assembler flags between functions).
func TestSwitchyardCompileDeterminism(t *testing.T) {
	u32 := func(dst []byte, v uint32) []byte {
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				dst = append(dst, b|0x80)
			} else {
				return append(dst, b)
			}
		}
	}
	sec := func(id byte, payload []byte) []byte {
		out := []byte{id}
		out = u32(out, uint32(len(payload)))
		return append(out, payload...)
	}
	fnBody := func(nLoc uint32, code []byte) []byte {
		var b []byte
		if nLoc > 0 {
			b = append(b, 1)
			b = u32(b, nLoc)
			b = append(b, 0x7f)
		} else {
			b = append(b, 0)
		}
		b = append(b, code...)
		var out []byte
		out = u32(out, uint32(len(b)))
		return append(out, b...)
	}

	// Build an 8-function multi-wave module mixing loop-free L1 functions
	// (which set DisableLogicalMoveImmediate=true) and RailIR loop functions
	// with calls and 0xFFFFFFFF constants.
	typeSec := []byte{1, 0x60, 2, 0x7f, 0x7f, 1, 0x7f}
	funcSec := []byte{8, 0, 0, 0, 0, 0, 0, 0, 0}
	memSec := []byte{1, 0x00, 1}
	expSec := []byte{1, 4, 'm', 'a', 'i', 'n', 0x00, 7}

	// Wave 0 acyclic leaf (L1, DisableLogicalMoveImmediate=true)
	acyclic := fnBody(2, []byte{
		0x20, 0, 0x20, 1, 0x6a, 0x41, 0x7f, 0x73, 0x0b,
	})
	// Loop caller invoking earlier functions + large constant 0xFFFFFFFF
	makeLoopCaller := func(callees ...byte) []byte {
		var c []byte
		c = append(c, 0x02, 0x40, 0x03, 0x40)
		c = append(c, 0x20, 2, 0x20, 0, 0x4e, 0x0d, 1)
		for _, cal := range callees {
			c = append(c, 0x20, 1, 0x20, 2, 0x10, cal, 0x20, 3, 0x6a, 0x21, 3)
		}
		// Pad body >= 200B with memory loads + bitwise ops so RailIR admits it
		for k := 0; k < 10; k++ {
			c = append(c, 0x20, 3, 0x20, 2, 0x41, 2, 0x74, 0x28, 2, byte(k*4), 0x73, 0x21, 3)
			c = append(c, 0x20, 3, 0x41, 0x7f, 0x73, 0x20, 1, 0x71, 0x21, 3)
		}
		c = append(c, 0x20, 2, 0x41, 1, 0x6a, 0x21, 2, 0x0c, 0, 0x0b, 0x0b)
		c = append(c, 0x20, 3, 0x0b)
		return fnBody(4, c)
	}

	var codePayload []byte
	codePayload = append(codePayload, 8)
	codePayload = append(codePayload, acyclic...)
	codePayload = append(codePayload, acyclic...)
	codePayload = append(codePayload, makeLoopCaller(0, 1)...)
	codePayload = append(codePayload, makeLoopCaller(0, 1)...)
	codePayload = append(codePayload, makeLoopCaller(2, 3)...)
	codePayload = append(codePayload, makeLoopCaller(2, 3)...)
	codePayload = append(codePayload, makeLoopCaller(4, 5)...)
	codePayload = append(codePayload, makeLoopCaller(4, 5, 6)...)

	var mod []byte
	mod = append(mod, 0x00, 'a', 's', 'm', 1, 0, 0, 0)
	mod = append(mod, sec(1, typeSec)...)
	mod = append(mod, sec(3, funcSec)...)
	mod = append(mod, sec(5, memSec)...)
	mod = append(mod, sec(7, expSec)...)
	mod = append(mod, sec(10, codePayload)...)

	compileWith := func(workers int) []byte {
		m, err := wasm.DecodeModule(mod)
		if err != nil {
			t.Fatalf("DecodeModule: %v", err)
		}
		res, err := CompileModuleWith(m, CompileOptions{Workers: workers, ElideBoundsChecks: true})
		if err != nil {
			t.Fatalf("CompileModuleWith(workers=%d): %v", workers, err)
		}
		return res.Code
	}

	ref := compileWith(1)
	for iter := 0; iter < 8; iter++ {
		got := compileWith(4)
		if !bytes.Equal(ref, got) {
			t.Fatalf("iter %d: Workers=4 output (%d B) differs from Workers=1 (%d B)", iter, len(got), len(ref))
		}
	}
}
