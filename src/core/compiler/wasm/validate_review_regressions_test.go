// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm_test

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestValidateRejectsWrongCalleeTypeAfterMultiTypeRecGroup(t *testing.T) {
	// Type 0, 1: rec { (func) (func) }
	// Type 2: (func (result i64))
	// Type 3: (func (result i32))
	// f0 has type 3 (result i32) and calls f1 which has type 2 (result i64).
	typeSec := wasmtest.Section(1, []byte{
		3, // 3 rec groups (4 flat types)
		0x4e, 2,
		0x60, 0, 0,
		0x60, 0, 0,
		0x60, 0, 1, 0x7e,
		0x60, 0, 1, 0x7f,
	})
	funcSec := wasmtest.Section(3, []byte{2, 3, 2})
	body0 := []byte{4, 0, 0x10, 0x01, 0x0b} // call 1 (returns i64, expected i32); end
	body1 := []byte{4, 0, 0x42, 0x00, 0x0b} // i64.const 0; end
	codeSec := wasmtest.Section(10, wasmtest.Vec(body0, body1))
	modBytes := wasmtest.Module(typeSec, funcSec, codeSec)

	m, err := wasm.DecodeModuleForValidationWithFeatures(modBytes, wasm.ValidationFeatures{})
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	for _, workers := range []int{1, 2} {
		if err := wasm.ValidateModuleWithWorkers(m, workers); err == nil {
			t.Fatalf("workers=%d: expected validation error for i64->i32 call mismatch, got nil", workers)
		}
	}
}

func TestDecodeModuleForLinkValidationChecksBranchHints(t *testing.T) {
	// Function 0: nop; end. Branch hint at offset 1 (pointing at nop, not br_if/if).
	typeSec := wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 0, 0}))
	funcSec := wasmtest.Section(3, []byte{1, 0})
	// Custom section "metadata.code.branch_hint" before code section:
	// 1 func entry: func 0, 1 hint: offset=1, len=1, value=1
	hintPayload := append([]byte{25}, []byte("metadata.code.branch_hint")...)
	hintPayload = append(hintPayload, 1, 0, 1, 1, 1, 1)
	customSec := wasmtest.Section(0, hintPayload)
	body0 := []byte{3, 0, 0x01, 0x0b} // nop; end
	codeSec := wasmtest.Section(10, wasmtest.Vec(body0))
	modBytes := wasmtest.Module(typeSec, funcSec, customSec, codeSec)

	if _, err := wasm.DecodeModuleForLinkValidation(modBytes, wasm.ValidationFeatures{}); err == nil {
		t.Fatal("expected DecodeModuleForLinkValidation to reject branch hint pointing at nop")
	}
}
