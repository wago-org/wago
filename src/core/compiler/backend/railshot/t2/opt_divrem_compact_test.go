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

func TestLowerSingleConstDivRemInCompactNonLoopFunc(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Func 0: return x % 10 (single constant rem_u in a compact non-loop helper)
	body := []byte{
		0x00,
		0x20, 0x00, // local.get 0
		0x41, 0x0a, // i32.const 10
		0x70, // i32.rem_u
		0x0b,
	}
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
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
		Target:     &TargetAMD64,
		Module:     m,
		FuncIdx:    0,
		FuncType:   ft,
		LocalTypes: []MachineType{MtI32},
		Body:       m.Code[0].BodyBytes,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if _, err := fn.OptimizeIR(&OptimizeConfig{
		Module:       m,
		FuncIdx:      0,
		BodyLen:      len(m.Code[0].BodyBytes),
		GuardMode:    true,
		SmallModule:  true,
		VerifyPasses: true,
	}); err != nil {
		t.Fatalf("OptimizeIR: %v", err)
	}
	for i := range fn.Nodes {
		nd := &fn.Nodes[i]
		if !nd.Dead && nd.Op == OpI32RemU {
			t.Fatalf("expected single constant i32.rem_u in compact non-loop T3 func to lower to multiply-high:\n%s", fn.String())
		}
	}
}
