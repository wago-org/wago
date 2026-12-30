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

func TestCallIndirectClosedTableInlinePIC(t *testing.T) {
	// Module with an immutable 3-slot funcref table containing 2 functions of
	// signature (i32) -> i32 (slot 0: x+10, slot 2: x*3) and slot 1 uninitialized.
	// f2(x, idx) dispatches call_indirect with dynamic idx.
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: type 0 = (i32)->(i32), type 1 = (i32,i32)->(i32)
		0x01, 0x0c, 0x02,
		0x60, 0x01, 0x7f, 0x01, 0x7f,
		0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f,
		// Function section: f0:t0, f1:t0, f2:t1
		0x03, 0x04, 0x03, 0x00, 0x00, 0x01,
		// Table section: 1 funcref table, min=3, max=3
		0x04, 0x05, 0x01, 0x70, 0x01, 0x03, 0x03,
		// Element section: 2 active segments (slot 0 -> f0, slot 2 -> f1)
		0x09, 0x0d, 0x02,
		0x00, 0x41, 0x00, 0x0b, 0x01, 0x00,
		0x00, 0x41, 0x02, 0x0b, 0x01, 0x01,
		// Code section:
		// f0: 0 locals, local.get 0, i32.const 10, i32.add, end (7 bytes)
		// f1: 0 locals, local.get 0, i32.const 3, i32.mul, end (7 bytes)
		// f2: 0 locals, loop (i32) { local.get 0, local.get 1, call_indirect 0 0 } end (12 bytes)
		0x0a, 0x1e, 0x03,
		0x07, 0x00, 0x20, 0x00, 0x41, 0x0a, 0x6a, 0x0b,
		0x07, 0x00, 0x20, 0x00, 0x41, 0x03, 0x6c, 0x0b,
		0x0c, 0x00, 0x03, 0x7f, 0x20, 0x00, 0x20, 0x01, 0x11, 0x00, 0x00, 0x0b, 0x0b,
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("wasm.DecodeModule: %v", err)
	}
	ft, ok := m.LocalFuncType(2)
	if !ok {
		t.Fatalf("missing func type for 2")
	}
	fn, err := Build(&BuildConfig{
		Target:        &TargetARM64,
		Module:        m,
		FuncIdx:       2,
		FuncType:      ft,
		LocalTypes:    []MachineType{MtI32, MtI32},
		Body:          m.Code[2].BodyBytes,
		AllowInline:   true,
		RegABIEnabled: true,
		ImmutableTable: ImmutableTableHint{
			Local:           true,
			InternalEntries: true,
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	hasAdd, hasMul, indirectCount := false, false, 0
	for i := range fn.Nodes {
		nd := &fn.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpI32Add {
			hasAdd = true
		}
		if nd.Op == OpI32Mul {
			hasMul = true
		}
		if nd.Op == OpCallIndirect {
			indirectCount++
		}
	}
	if !hasAdd || !hasMul {
		t.Fatalf("expected both compact table targets (add and mul) to be inlined into PIC arms (hasAdd=%v hasMul=%v)", hasAdd, hasMul)
	}
	if indirectCount != 1 {
		t.Fatalf("expected exactly 1 cold fallback OpCallIndirect for spec-exact trap messages, got %d", indirectCount)
	}
}
