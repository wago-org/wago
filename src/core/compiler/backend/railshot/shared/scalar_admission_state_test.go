// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestScalarAdmissionRejectsContinuationAfterUnsupportedInstruction(t *testing.T) {
	code := []byte{0x41, 1, 0x6d, 0x0b}
	ft := &wasm.CompType{Results: []wasm.ValType{wasm.I32}}
	a := newScalarAdmission(code, ft, 0, [2]bool{})
	if !a.step(scalarInstruction{opcode: 0x41, immediate: 1}, 2) {
		t.Fatal("constant rejected")
	}
	if a.step(scalarInstruction{opcode: 0x6d}, 3) {
		t.Fatal("trapping division accepted")
	}
	if a.step(scalarInstruction{opcode: 0x0b}, 4) || a.finish(4).Eligible {
		t.Fatal("rejected admission resumed")
	}
}
