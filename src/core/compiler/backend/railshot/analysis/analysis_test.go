// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package analysis

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestBuildSCCWavesAndGlobalWrites(t *testing.T) {
	// 2 functions:
	//   f0 (leaf): global.set 0 (i32.const 1)
	//   f1 (caller): call 0
	raw := []byte{
		0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: ()->()
		0x03, 0x03, 0x02, 0x00, 0x00, // f0, f1: type 0
		0x06, 0x06, 0x01, 0x7f, 0x01, 0x41, 0x00, 0x0b, // global 0: mut i32 = 0
		0x0a, 0x0d, 0x02,
		0x06, 0x00, 0x41, 0x01, 0x24, 0x00, 0x0b, // f0: i32.const 1; global.set 0; end
		0x04, 0x00, 0x10, 0x00, 0x0b, // f1: call 0; end
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	infos := []SCCFuncInfo{
		{IsWave0Leaf: true},
		{HasDirectCall: true},
	}
	plan := BuildSCCWaves(m, infos, false)
	if len(plan.WaveGroups) != 2 {
		t.Fatalf("expected 2 SCC waves, got %d", len(plan.WaveGroups))
	}
	if plan.FuncWave[0] >= plan.FuncWave[1] {
		t.Fatalf("expected leaf f0 in earlier wave than caller f1: %v", plan.FuncWave)
	}
	if !plan.GlobalWrites[0].Valid || plan.GlobalWrites[0].WrittenGlobals != 1 {
		t.Fatalf("expected f0 WrittenGlobals=1, got %+v", plan.GlobalWrites[0])
	}
	if !plan.GlobalWrites[1].Valid || plan.GlobalWrites[1].WrittenGlobals != 1 {
		t.Fatalf("expected transitive f1 WrittenGlobals=1, got %+v", plan.GlobalWrites[1])
	}
	if !plan.GlobalWrites[0].NoMemWrite || !plan.GlobalWrites[0].NoGCWrite {
		t.Fatalf("expected f0 NoMemWrite=true NoGCWrite=true, got %+v", plan.GlobalWrites[0])
	}
	if !plan.GlobalWrites[1].NoMemWrite || !plan.GlobalWrites[1].NoGCWrite {
		t.Fatalf("expected transitive f1 NoMemWrite=true NoGCWrite=true, got %+v", plan.GlobalWrites[1])
	}
}

func TestBuildSCCWavesTransitiveMemWrite(t *testing.T) {
	// f0 (leaf): i32.store (writes linear memory)
	// f1 (leaf): nop (read-only)
	// f2 (caller): call 0 (transitively writes linear memory)
	// f3 (caller): call 1 (transitively read-only)
	raw := []byte{
		0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: ()->()
		0x03, 0x05, 0x04, 0x00, 0x00, 0x00, 0x00, // f0..f3: type 0
		0x05, 0x03, 0x01, 0x00, 0x01, // memory 0: min 1 page
		0x0a, 0x19, 0x04,
		0x09, 0x00, 0x41, 0x00, 0x41, 0x01, 0x36, 0x02, 0x00, 0x0b, // f0: i32.store 0, 1
		0x03, 0x00, 0x01, 0x0b, // f1: nop
		0x04, 0x00, 0x10, 0x00, 0x0b, // f2: call 0
		0x04, 0x00, 0x10, 0x01, 0x0b, // f3: call 1
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	infos := []SCCFuncInfo{
		{IsWave0Leaf: true},
		{IsWave0Leaf: true},
		{HasDirectCall: true},
		{HasDirectCall: true},
	}
	plan := BuildSCCWaves(m, infos, false)
	if len(plan.WaveGroups) != 2 {
		t.Fatalf("expected 2 SCC waves, got %d", len(plan.WaveGroups))
	}
	if plan.GlobalWrites[0].NoMemWrite {
		t.Fatalf("f0 writes memory, expected NoMemWrite=false")
	}
	if !plan.GlobalWrites[1].NoMemWrite {
		t.Fatalf("f1 is pure nop, expected NoMemWrite=true")
	}
	if plan.GlobalWrites[2].NoMemWrite {
		t.Fatalf("f2 calls f0, expected transitive NoMemWrite=false")
	}
	if !plan.GlobalWrites[3].NoMemWrite {
		t.Fatalf("f3 calls f1, expected transitive NoMemWrite=true")
	}
}

func TestMergeReturnFacts(t *testing.T) {
	a := ReturnFact{Flags: ReturnFactConstI32 | ReturnFactKnownBits | ReturnFactNonNegI32, ConstVal: 4, KnownZero: ^uint64(4), KnownOne: 4}
	b := ReturnFact{Flags: ReturnFactConstI32 | ReturnFactKnownBits | ReturnFactNonNegI32, ConstVal: 6, KnownZero: ^uint64(6), KnownOne: 6}
	m := MergeReturnFacts(a, b)
	if m.Flags&ReturnFactConstI32 != 0 {
		t.Fatalf("different constants must not remain ConstI32")
	}
	if m.Flags&ReturnFactNonNegI32 == 0 {
		t.Fatalf("expected NonNegI32 preserved")
	}
	if m.KnownOne != 4 || m.KnownZero&1 == 0 {
		t.Fatalf("expected bit 2 known-one and bit 0 known-zero, got kz=%#x ko=%#x", m.KnownZero, m.KnownOne)
	}
}
