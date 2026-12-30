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

func TestKnownMaxU64Bounds(t *testing.T) {
	// Type 0: (i64) -> (i64)
	// Func 0: return 4096 + ((x & 0x3FF) << 2)
	// Max value = 4096 + (1023 << 2) = 4096 + 4092 = 8188.
	body := []byte{
		0x00,
		0x42, 0x80, 0x20, // i64.const 4096
		0x20, 0x00, // local.get 0
		0x42, 0xff, 0x07, // i64.const 1023 (0x3ff)
		0x83,       // i64.and
		0x42, 0x02, // i64.const 2
		0x86, // i64.shl
		0x7c, // i64.add
		0x0b,
	}
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7e, 0x01, 0x7e,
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
		LocalTypes: []MachineType{MtI64},
		Body:       m.Code[0].BodyBytes,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	retVal := fn.Blocks[0].Nodes[len(fn.Blocks[0].Nodes)-1]
	got, ok := fn.KnownMaxU64(retVal, 6)
	if !ok || got != 8188 {
		t.Fatalf("KnownMaxU64 = (%d, %v), want (8188, true)\n%s", got, ok, fn.String())
	}
}
