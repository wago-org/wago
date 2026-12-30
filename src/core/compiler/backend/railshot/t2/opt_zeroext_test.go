// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestElimRedundantZeroExtDivRemAndSymAnd(t *testing.T) {
	// Type 0: (i32) -> (i64)
	// Func 0: return i64.extend_i32_s(0x7FFF & x) + i64.extend_i32_s(x %u 100)
	// Both operands are provably non-negative 32-bit zero-extended values, so
	// elimRedundantZeroExt should eliminate both OpI64ExtendI32S nodes.
	body := []byte{
		0x00,
		0x41, 0xff, 0xff, 0x01, // i32.const 0x7FFF (const on LHS!)
		0x20, 0x00, // local.get 0
		0x71, // i32.and
		0xac, // i64.extend_i32_s
		0x20, 0x00,
		0x41, 0xe4, 0x00, // i32.const 100
		0x70, // i32.rem_u
		0xac, // i64.extend_i32_s
		0x7c, // i64.add
		0x0b,
	}
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7e,
		0x03, 0x02, 0x01, 0x00,
		0x0a, byte(len(body) + 2), 0x01, byte(len(body)),
	}
	raw = append(raw, body...)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	ft, ok := m.LocalFuncType(0)
	if !ok {
		t.Fatalf("missing func type")
	}
	fn, err := Build(&BuildConfig{
		Target:     &TargetARM64,
		Module:     m,
		FuncIdx:    0,
		FuncType:   ft,
		LocalTypes: []MachineType{MtI32},
		Body:       m.Code[0].BodyBytes,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	fn.ComputeRPO()
	fn.elimRedundantZeroExt()
	fn.runDCE()
	for i := range fn.Nodes {
		nd := &fn.Nodes[i]
		if !nd.Dead && nd.Op == OpI64ExtendI32S {
			t.Fatalf("expected both OpI64ExtendI32S to be elided:\n%s", fn.String())
		}
	}
}
