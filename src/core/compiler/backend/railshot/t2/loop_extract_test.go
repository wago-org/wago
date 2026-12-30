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

func TestExtractHotLoopsAndSynthesizeT3(t *testing.T) {
	// Inner loop:
	//   loop (0x40)
	//     local.get 5; local.get 3; i32.add; local.set 5
	//     local.get 3; i32.const 1; i32.sub; local.tee 3; br_if 0
	//   end
	innerLoop := []byte{
		0x03, 0x40,
		0x20, 0x05, 0x20, 0x03, 0x6a, 0x21, 0x05,
		0x20, 0x03, 0x41, 0x01, 0x6b, 0x22, 0x03, 0x0d, 0x00,
		0x0b,
	}
	// Wrap inside a larger body with leading/trailing nops and an ineligible call loop.
	callLoop := []byte{
		0x03, 0x40,
		0x10, 0x00, // call 0 -> disqualifies extraction
		0x20, 0x03, 0x41, 0x01, 0x6b, 0x22, 0x03, 0x0d, 0x00,
		0x0b,
	}
	body := make([]byte, 0, 256)
	for i := 0; i < 64; i++ {
		body = append(body, 0x01) // nop padding
	}
	loopStart := len(body)
	body = append(body, innerLoop...)
	loopEnd := len(body)
	body = append(body, callLoop...)
	body = append(body, 0x0b) // func end

	m := &wasm.Module{}
	localTypes := []MachineType{MtI32, MtI32, MtI32, MtI32, MtI32, MtI32}

	loops := ExtractHotLoops(m, body, localTypes)
	if len(loops) != 1 {
		t.Fatalf("expected exactly 1 extractable loop (call loop excluded), got %d", len(loops))
	}
	el := loops[0]
	if el.StartOff != loopStart || el.EndOff != loopEnd {
		t.Fatalf("expected loop [%d,%d), got [%d,%d)", loopStart, loopEnd, el.StartOff, el.EndOff)
	}
	if len(el.TouchedLocals) != 2 || el.TouchedLocals[0] != 3 || el.TouchedLocals[1] != 5 {
		t.Fatalf("expected TouchedLocals=[3,5], got %v", el.TouchedLocals)
	}
	if el.WrittenMask != 0b11 {
		t.Fatalf("expected WrittenMask=0b11, got %b", el.WrittenMask)
	}

	synthBody, synthTypes, ok := SynthesizeLoopBody(m, body, localTypes, el)
	if !ok {
		t.Fatal("SynthesizeLoopBody failed")
	}
	if len(synthTypes) != 2 {
		t.Fatalf("expected 2 remapped locals, got %d", len(synthTypes))
	}

	ft := &wasm.CompType{
		Kind:   wasm.CompFunc,
		Params: []wasm.ValType{wasm.I32, wasm.I32},
	}
	fn, err := Build(&BuildConfig{
		Target:     &TargetARM64,
		Module:     m,
		FuncIdx:    0,
		FuncType:   ft,
		LocalTypes: synthTypes,
		Body:       synthBody,
	})
	if err != nil {
		t.Fatalf("t2.Build on synthesized micro-kernel failed: %v", err)
	}
	defer ReleaseFunc(fn)
	if err := fn.Optimize(&OptimizeConfig{
		Module:       m,
		FuncIdx:      0,
		BodyLen:      len(synthBody),
		GuardMode:    true,
		SmallModule:  true,
		VerifyPasses: true,
	}); err != nil {
		t.Fatalf("t2.Optimize on synthesized micro-kernel failed: %v", err)
	}
}
