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

// Regression test for arm64 GP register exhaustion in single-pass lowering
// (e.g. Interruptible=true, where RailIR is bypassed and calleeSavedABI leaves
// only the 4-register transient GP floor in leaf functions). Pre-allocating and
// pinning an empty destination register in condenseBinary/condenseShift before
// lowering the left operand starved nested deferred compare/shift chains.
func TestInterruptibleNestedDeferredNoRegExhaust(t *testing.T) {
	// Type 0: (i32, i32, i32, i32) -> i64
	typeSec := []byte{1, 0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7e}
	funcSec := []byte{1, 0}
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 0}

	var body []byte
	// Touch 16 locals inside a loop so assignPinnedLocals fills the caller-saved
	// GP pin pool and reserves unused callee-saved GP regs.
	body = append(body,
		0x03, 0x40, // loop
	)
	for i := 4; i < 20; i++ {
		body = append(body,
			0x20, byte(i), // local.get i
			0x41, 0x01, // i32.const 1
			0x6a,          // i32.add
			0x21, byte(i), // local.set i
		)
	}
	// Deeply nested deferred expression combining binary, shifted-reg ALU,
	// constant shift, i64.extend_i32_u, and comparison with a non-pinned local
	// (spilled/slot operand) under tight transient GP pressure:
	//   (((local4_64 + (((i64.extend_i32_u(local18 < local19) << 2) + (local5_64 << 3)) ^ local6_64)) + local7_64) + local8_64)
	body = append(body,
		0x20, 4, 0xad, // i64.extend_i32_u(local 4)
		// inner deferred binary: ((extend(local18 < local19) << 2) + (extend(local5) << 3)) ^ extend(local6)
		0x20, 18, 0x20, 19, 0x49, // i32.lt_u
		0xad,       // i64.extend_i32_u
		0x42, 0x02, // i64.const 2
		0x86,          // i64.shl
		0x20, 5, 0xad, // i64.extend_i32_u(local 5)
		0x42, 0x03, 0x86, // i64.shl 3
		0x7c,          // i64.add (tryShiftedRegisterALU)
		0x20, 6, 0xad, // i64.extend_i32_u(local 6)
		0x85,          // i64.xor
		0x7c,          // i64.add
		0x20, 7, 0xad, // i64.extend_i32_u(local 7)
		0x7c,     // i64.add
		0x21, 20, // local.set 20 (i64)
		0x20, 0, 0x41, 0x01, 0x6b, 0x22, 0, // local.tee 0 = local 0 - 1
		0x0d, 0x00, // br_if 0
		0x0b,     // end loop
		0x20, 20, // local.get 20
		0x0b, // end func
	)

	// Locals: 16 i32 (locals 4..19) + 1 i64 (local 20)
	var fb []byte
	fb = append(fb, 2, 16, 0x7f, 1, 0x7e)
	fb = append(fb, body...)
	var codeSec []byte
	codeSec = append(codeSec, 1)
	codeSec = encodeU32(codeSec, uint32(len(fb)))
	codeSec = append(codeSec, fb...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(7, exportSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	if _, err := CompileModuleWith(m, CompileOptions{Interruptible: true}); err != nil {
		t.Fatalf("CompileModuleWith(Interruptible=true): %v", err)
	}
}
