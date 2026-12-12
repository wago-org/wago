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

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestScanLeafWrittenGlobalsExact(t *testing.T) {
	// Build a minimal module with 3 mutable i32 globals and 3 functions:
	//   f0: no global.set (only global.get 0)
	//   f1: global.set 2
	//   f2: global.set 0 and global.set 1
	typeSec := []byte{1, 0x60, 0, 0}
	funcSec := []byte{3, 0, 0, 0}
	globSec := []byte{
		3,
		0x7f, 0x01, 0x41, 0x00, 0x0b,
		0x7f, 0x01, 0x41, 0x00, 0x0b,
		0x7f, 0x01, 0x41, 0x00, 0x0b,
	}
	body0 := wasmFuncBody(nil, []byte{0x23, 0x00, 0x1a, 0x0b})
	body1 := wasmFuncBody(nil, []byte{0x41, 0x07, 0x24, 0x02, 0x0b})
	body2 := wasmFuncBody(nil, []byte{0x41, 0x01, 0x24, 0x00, 0x41, 0x02, 0x24, 0x01, 0x0b})
	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, body0...)
	codeSec = append(codeSec, body1...)
	codeSec = append(codeSec, body2...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(6, globSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("DecodeModule failed: %v", err)
	}
	cls := wasm.NewModuleInstructionClassifier(m, true)

	w0, h0, ok0 := scanLeafWrittenGlobals(m.Code[0].BodyBytes, &cls)
	if !ok0 || w0 != 0 || h0 {
		t.Fatalf("f0: got (0x%x, %v, %v), want (0x0, false, true)", w0, h0, ok0)
	}
	w1, h1, ok1 := scanLeafWrittenGlobals(m.Code[1].BodyBytes, &cls)
	if !ok1 || w1 != (1<<2) || h1 {
		t.Fatalf("f1: got (0x%x, %v, %v), want (0x4, false, true)", w1, h1, ok1)
	}
	w2, h2, ok2 := scanLeafWrittenGlobals(m.Code[2].BodyBytes, &cls)
	if !ok2 || w2 != (1<<0|1<<1) || h2 {
		t.Fatalf("f2: got (0x%x, %v, %v), want (0x3, false, true)", w2, h2, ok2)
	}
}
