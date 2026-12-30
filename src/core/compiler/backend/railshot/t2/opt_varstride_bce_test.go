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

func TestElimLoopBoundsChecksVarStride(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// param 0 = n (limit), local 1 = i, local 2 = sum
	// loop:
	//   if (i <s n) {
	//     if (i <s 0) unreachable
	//     sum += i
	//     if (i + 1 <s n && (i & 1) == 0) {
	//       if (i + 1 <s 0) unreachable
	//       i = i + 1
	//     }
	//     i = i + 1
	//     br loop
	//   }
	// return sum
	body := []byte{
		0x01, 0x02, 0x7f, // 2 i32 locals (1=i, 2=sum)
		0x03, 0x40, // loop
		0x20, 0x01, 0x20, 0x00, 0x48, // i <s n
		0x04, 0x40, // if
		// bounds check 1: if (i <s 0) unreachable
		0x20, 0x01, 0x41, 0x00, 0x48,
		0x04, 0x40, 0x00, 0x0b,
		// sum += i
		0x20, 0x02, 0x20, 0x01, 0x6a, 0x21, 0x02,
		// if (i + 1 <s n) { if ((i & 1) == 0) { if (i + 1 <s 0) unreachable; i = i + 1 } }
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x20, 0x00, 0x48,
		0x04, 0x40,
		0x20, 0x01, 0x41, 0x01, 0x71, 0x45,
		0x04, 0x40,
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x41, 0x00, 0x48,
		0x04, 0x40, 0x00, 0x0b,
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x21, 0x01,
		0x0b,
		0x0b,
		// i = i + 1; br loop
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x21, 0x01,
		0x0c, 0x01,
		0x0b, // end if
		0x0b, // end loop
		0x20, 0x02,
		0x0b, // end func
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
		LocalTypes: []MachineType{MtI32, MtI32, MtI32},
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
	traps := 0
	for _, bid := range fn.RPO {
		if fn.Blocks[bid].Term == TermTrap {
			traps++
		}
	}
	if traps != 0 {
		t.Fatalf("expected 0 trap blocks after variable-stride BCE, got %d:\n%s", traps, fn.String())
	}
}
