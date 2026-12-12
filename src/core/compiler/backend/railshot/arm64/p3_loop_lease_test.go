// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestP3MultiPhaseLoopLeaseGPAndFP(t *testing.T) {
	// Type 0: (i32) -> (f32)
	typeSec := []byte{1, 0x60, 1, 0x7f, 1, 0x7d}
	funcSec := []byte{1, 0}

	// 1 i32 param (0 = n), 24 i32 locals (1..24), 24 f32 locals (25..48).
	// Phase 1 loop uses i32 locals 1..10 (repeatedly so they win whole-function GP pins)
	// and f32 locals 25..40 (winning all 15 call-free FP pins).
	// Phase 2 loop uses DISJOINT unpinned i32 locals 15..20 and f32 locals 41..46!
	// With P3, phase 2 leases its unpinned GP & FP locals into free caller-saved regs,
	// achieving 0 SP loads/stores in phase 2's hot loop!
	var body []byte

	// Phase 1: heavily touch locals 1..10 and 25..40 inside a loop so they win function-wide pins.
	body = append(body, 0x03, 0x40) // loop 1
	for i := 1; i <= 10; i++ {
		body = append(body, 0x20, byte(i), 0x41, 0x01, 0x6a, 0x21, byte(i))
		body = append(body, 0x20, byte(i), 0x41, 0x01, 0x6a, 0x21, byte(i))
	}
	for i := 25; i <= 40; i++ {
		body = append(body, 0x20, byte(i), 0x43)
		body = encodeF32(body, 0x3f800000) // 1.0
		body = append(body, 0x92, 0x21, byte(i))
		body = append(body, 0x20, byte(i), 0x43)
		body = encodeF32(body, 0x3f800000)
		body = append(body, 0x92, 0x21, byte(i))
	}
	body = append(body, 0x20, 1, 0x20, 0, 0x48, 0x0d, 0x00) // i1 < n; br_if 0
	body = append(body, 0x0b)                               // end loop 1

	// Phase 2: disjoint unpinned GP locals (15..20) and FP locals (41..46)
	body = append(body, 0x03, 0x40) // loop 2
	for i := 16; i <= 20; i++ {
		body = append(body, 0x20, byte(i), 0x20, 15, 0x6a, 0x21, byte(i))
	}
	for i := 41; i <= 46; i++ {
		body = append(body, 0x20, byte(i), 0x43)
		body = encodeF32(body, 0x3f000000) // 0.5
		body = append(body, 0x92, 0x21, byte(i))
	}
	body = append(body, 0x20, 15, 0x41, 0x01, 0x6a, 0x22, 15) // local 15++
	body = append(body, 0x20, 0, 0x48, 0x0d, 0x00)            // < n; br_if 0
	body = append(body, 0x0b)                                 // end loop 2

	// Return sum of phase 2 FP locals
	body = append(body, 0x20, 41)
	for i := 42; i <= 46; i++ {
		body = append(body, 0x20, byte(i), 0x92)
	}
	body = append(body, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 1)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{24, 0x7f}, {24, 0x7d}}, body)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModule(m)
	if err != nil {
		t.Fatalf("CompileModule failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}

	// Find the tightest back-branch loop (phase 2 is much smaller than phase 1!)
	start := cm.Entry[0]
	end := len(cm.Code)
	loopStart, loopEnd, ok := findTightestBackBranchLoop(cm.Code, start, end)
	if !ok {
		t.Fatalf("failed to find phase 2 loop in [%d, %d)", start, end)
	}
	spMemOps := 0
	for off := loopStart; off <= loopEnd; off += 4 {
		if isSPStackLoadOrStore(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			spMemOps++
		}
	}
	if spMemOps != 0 {
		t.Fatalf("phase 2 loop [%d..%d]: expected 0 SP loads/stores (all 6 GP + 6 FP leased), got %d",
			loopStart, loopEnd, spMemOps)
	}
}
