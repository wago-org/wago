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

func TestInlineConstBulkMemCopyAndFill(t *testing.T) {
	// Type 0: (i32, i32) -> ()
	// Func 0: memory.fill(dst, 0xAB, 24); memory.copy(dst, src, 16)
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x06, 0x01, 0x60, 0x02, 0x7f, 0x7f, 0x00,
		0x03, 0x02, 0x01, 0x00,
		0x05, 0x03, 0x01, 0x00, 0x01, // memory min=1
		0x0a, 0x18, 0x01, 0x16, 0x00,
		0x20, 0x00, 0x41, 0xab, 0x01, 0x41, 0x18, 0xfc, 0x0b, 0x00,
		0x20, 0x00, 0x20, 0x01, 0x41, 0x10, 0xfc, 0x0a, 0x00, 0x00,
		0x0b,
	}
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
		LocalTypes: []MachineType{MtI32, MtI32},
		Body:       m.Code[0].BodyBytes,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	fn.ComputeRPO()
	if !fn.inlineConstBulkMem(&OptimizeConfig{GuardMode: true, Module: m}) {
		t.Fatalf("expected inlineConstBulkMem to transform constant bulk mem ops")
	}
	loads, stores := 0, 0
	for i := range fn.Nodes {
		nd := &fn.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpMemCopy || nd.Op == OpMemFill {
			t.Fatalf("expected const bulk mem ops to inline, found %v", nd.Op)
		}
		if nd.Op == OpLoad {
			loads++
		}
		if nd.Op == OpStore {
			stores++
		}
	}
	// 24B fill = 3 i64 stores; 16B copy = 2 i64 loads + 2 i64 stores.
	if loads != 2 || stores != 5 {
		t.Fatalf("expected 2 loads and 5 stores, got loads=%d stores=%d", loads, stores)
	}
}
