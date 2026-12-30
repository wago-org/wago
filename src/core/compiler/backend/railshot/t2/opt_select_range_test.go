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

func TestFoldBoolSelectAndMergeBitRanges(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Func 0:
	//   (if (c >= 'A' && c <= 'Z') { 1 } else { c >= 'a' && c <= 'z' }) | (c >= '0' && c <= '9')
	// After ifConvertDiamonds + runLocalCSE + peepholeMergeBitRanges,
	// there should be zero OpSelect nodes and at most two OpI32LeU range tests
	// (merged `((c | 0x20) - 0x61) <=u 25` plus digit check).
	body := []byte{
		0x00, // 0 local decls
		// (c <=u 90) & (c >=u 65)
		0x20, 0x00, 0x41, 0xda, 0x00, 0x4d,
		0x20, 0x00, 0x41, 0xc1, 0x00, 0x4f,
		0x71,
		0x04, 0x7f,
		0x41, 0x01,
		0x05,
		// (c <=u 122) & (c >=u 97)
		0x20, 0x00, 0x41, 0xfa, 0x00, 0x4d,
		0x20, 0x00, 0x41, 0xe1, 0x00, 0x4f,
		0x71,
		0x0b,
		// | ((c <=u 57) & (c >=u 48))
		0x20, 0x00, 0x41, 0x39, 0x4d,
		0x20, 0x00, 0x41, 0x30, 0x4f,
		0x71,
		0x72, // i32.or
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
	selects, leUs, orBit20 := 0, 0, false
	for i := range fn.Nodes {
		nd := &fn.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpSelect {
			selects++
		}
		if nd.Op == OpI32LeU {
			leUs++
		}
		if nd.Op == OpI32Or && nd.Arg1 != NoVal && fn.Nodes[nd.Arg1].Op == OpConstI32 && uint32(fn.Nodes[nd.Arg1].Imm64) == 0x20 {
			orBit20 = true
		}
	}
	if selects != 0 {
		t.Fatalf("expected 0 OpSelect after boolean select lowering, got %d:\n%s", selects, fn.String())
	}
	if leUs > 2 || !orBit20 {
		t.Fatalf("expected merged ASCII letter range ((c|0x20)-0x61)<=25, got leUs=%d orBit20=%v:\n%s", leUs, orBit20, fn.String())
	}
}
