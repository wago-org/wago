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

func buildExplainTestModule(t *testing.T) *wasm.Module {
	t.Helper()
	// Valid Wasm binary with two exported functions:
	//   func 0 "sum_loop" (param i32) (result i32)  -- loop accumulating 0..n
	//   func 1 "add"      (param i32 i32) (result i32)
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: 2 types
		0x01, 0x0c, 0x02,
		0x60, 0x01, 0x7f, 0x01, 0x7f, // type 0: (i32) -> i32
		0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f, // type 1: (i32, i32) -> i32
		// Function section: 2 funcs (type 0, type 1)
		0x03, 0x03, 0x02, 0x00, 0x01,
		// Export section: "sum_loop" -> func 0, "add" -> func 1
		0x07, 0x12, 0x02,
		0x08, 's', 'u', 'm', '_', 'l', 'o', 'o', 'p', 0x00, 0x00,
		0x03, 'a', 'd', 'd', 0x00, 0x01,
		// Code section: 2 bodies
		0x0a, 0x2b, 0x02,
		// Body 0 (33 bytes): 1 local group (1 x i32), loop body
		0x21, 0x01, 0x01, 0x7f,
		0x02, 0x40, // block
		0x03, 0x40, //   loop
		0x20, 0x00, //     local.get 0
		0x45,       //     i32.eqz
		0x0d, 0x01, //     br_if 1
		0x20, 0x01, //     local.get 1
		0x20, 0x00, //     local.get 0
		0x6a,       //     i32.add
		0x21, 0x01, //     local.set 1
		0x20, 0x00, //     local.get 0
		0x41, 0x01, //     i32.const 1
		0x6b,       //     i32.sub
		0x21, 0x00, //     local.set 0
		0x0c, 0x00, //     br 0
		0x0b,       //   end
		0x0b,       // end
		0x20, 0x01, // local.get 1
		0x0b, // end
		// Body 1 (7 bytes): 0 locals, local.get 0, local.get 1, i32.add, end
		0x07, 0x00, 0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b,
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	return m
}

func TestExplainModuleReplayAndFull(t *testing.T) {
	m := buildExplainTestModule(t)

	// Replay-only mode across all supported architectures.
	for _, arch := range []Arch{ArchARM64, ArchAMD64, ArchRISCV64} {
		rep, err := ExplainModule(m, ExplainOptions{Arch: arch, ReplayOnly: true})
		if err != nil {
			t.Fatalf("ExplainModule(%v, replay): %v", arch, err)
		}
		if rep.TotalFuncs != 2 {
			t.Fatalf("arch=%v TotalFuncs = %d, want 2", arch, rep.TotalFuncs)
		}
		if rep.T3Funcs+rep.T2Funcs+rep.T1Funcs != rep.TotalFuncs {
			t.Fatalf("arch=%v tier sum mismatch: T3=%d T2=%d T1=%d total=%d",
				arch, rep.T3Funcs, rep.T2Funcs, rep.T1Funcs, rep.TotalFuncs)
		}
		if len(rep.Functions) != 2 {
			t.Fatalf("arch=%v Functions = %d, want 2", arch, len(rep.Functions))
		}
		for _, fn := range rep.Functions {
			if fn.SSAAnalyzed {
				t.Fatalf("arch=%v fn %d unexpectedly ran SSA in replay mode", arch, fn.FuncIndex)
			}
			if fn.SelectedTier == "" || fn.T1Decision == "" || fn.T2Decision == "" || fn.T3Decision == "" {
				t.Fatalf("arch=%v fn %d missing routing decisions: %+v", arch, fn.FuncIndex, fn)
			}
		}
	}

	// Full SSA/regalloc analysis on ARM64 and AMD64.
	for _, arch := range []Arch{ArchARM64, ArchAMD64} {
		rep, err := ExplainModule(m, ExplainOptions{Arch: arch, ReplayOnly: false})
		if err != nil {
			t.Fatalf("ExplainModule(%v, full): %v", arch, err)
		}
		if len(rep.Functions) != 2 {
			t.Fatalf("arch=%v Functions = %d, want 2", arch, len(rep.Functions))
		}
		loopFn := rep.Functions[0]
		if loopFn.Name != "sum_loop" {
			t.Fatalf("arch=%v fn 0 name = %q, want sum_loop", arch, loopFn.Name)
		}
		if loopFn.SelectedTier != "T1" && !loopFn.SSAAnalyzed {
			t.Fatalf("arch=%v sum_loop tier=%s expected SSAAnalyzed=true", arch, loopFn.SelectedTier)
		}
		if loopFn.SSAAnalyzed && (loopFn.SSABlocks == 0 || loopFn.SSANodes == 0) {
			t.Fatalf("arch=%v sum_loop expected non-zero SSA blocks/nodes: %+v", arch, loopFn)
		}
	}

	// Function name and index filters.
	byName, err := ExplainModule(m, ExplainOptions{Arch: ArchARM64, FilterFunc: "sum_loop"})
	if err != nil {
		t.Fatalf("ExplainModule(filter name): %v", err)
	}
	if len(byName.Functions) != 1 || byName.Functions[0].Name != "sum_loop" {
		t.Fatalf("filter by name got %+v", byName.Functions)
	}
	byIdx, err := ExplainModule(m, ExplainOptions{Arch: ArchARM64, FilterFunc: "1"})
	if err != nil {
		t.Fatalf("ExplainModule(filter idx): %v", err)
	}
	if len(byIdx.Functions) != 1 || byIdx.Functions[0].FuncIndex != 1 {
		t.Fatalf("filter by idx got %+v", byIdx.Functions)
	}
}
