// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestIsNoreturnFuncLockedSoundness(t *testing.T) {
	cases := []struct {
		name string
		body []byte
		want bool
	}{
		{"local_get_0_end", []byte{0x20, 0x00, 0x0b}, false},
		{"i32_const_0_end", []byte{0x41, 0x00, 0x0b}, false},
		{"call_0_end", []byte{0x10, 0x00, 0x0b}, false},
		{"br_on_null_outer", []byte{0x20, 0x00, 0xd5, 0x00, 0x1a, 0x00, 0x0b}, false},
		{"br_on_non_null_outer", []byte{0x20, 0x00, 0xd6, 0x00, 0x00, 0x0b}, false},
		{"try_table_then_unreachable", []byte{0x1f, 0x40, 0x00, 0x0b, 0x00, 0x0b}, false},
		{"block_br_outer_then_unreachable", []byte{0x02, 0x40, 0x0c, 0x01, 0x0b, 0x00, 0x0b}, false},
		{"return_then_unreachable", []byte{0x0f, 0x00, 0x0b}, false},
		{"nop_then_unreachable", []byte{0x01, 0x00, 0x0b}, true},
		{"block_inner_br_then_unreachable", []byte{0x02, 0x40, 0x0c, 0x00, 0x0b, 0x00, 0x0b}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lc := &LazyCompiler{
				m: &wasm.Module{
					Code: []wasm.Func{{BodyBytes: tc.body}},
				},
			}
			if got := lc.isNoreturnFuncLocked(0); got != tc.want {
				t.Fatalf("isNoreturnFuncLocked(%x) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

func TestStartOnlySkipSetLockedSoundness(t *testing.T) {
	t.Run("over_256_funcs_never_skips", func(t *testing.T) {
		code := make([]wasm.Func, 257)
		for i := range code {
			code[i] = wasm.Func{BodyBytes: []byte{0x0b}}
		}
		lc := &LazyCompiler{
			m: &wasm.Module{
				Code: code,
			},
		}
		if skip := lc.startOnlySkipSetLocked(0, []int{0}); skip != nil {
			t.Fatalf("expected nil skip set for >256 funcs, got %v", skip)
		}
	})

	t.Run("ref_func_from_export_not_skipped", func(t *testing.T) {
		// f0: start calls f1
		// f1: helper (also referenced by export f2 via ref.func 1)
		// f2: export doing ref.func 1; drop; end
		lc := &LazyCompiler{
			m: &wasm.Module{
				Code: []wasm.Func{
					{BodyBytes: []byte{0x10, 0x01, 0x0b}},
					{BodyBytes: []byte{0x0b}},
					{BodyBytes: []byte{0xd2, 0x01, 0x1a, 0x0b}},
				},
				Exports: []wasm.Export{
					{Name: "run", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 2}},
				},
			},
		}
		skip := lc.startOnlySkipSetLocked(0, []int{0, 1})
		if skip == nil || !skip[0] {
			t.Fatalf("expected start f0 to be skipped, got %v", skip)
		}
		if skip[1] {
			t.Fatalf("expected ref.func target f1 NOT to be skipped, got %v", skip)
		}
	})

	t.Run("table_entry_not_skipped_without_call_indirect", func(t *testing.T) {
		// f0: start calls f1; f1 is in table element segment; f2 is export with no call_indirect.
		lc := &LazyCompiler{
			m: &wasm.Module{
				Code: []wasm.Func{
					{BodyBytes: []byte{0x10, 0x01, 0x0b}},
					{BodyBytes: []byte{0x0b}},
					{BodyBytes: []byte{0x0b}},
				},
				Exports: []wasm.Export{
					{Name: "run", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 2}},
				},
				Elements: []wasm.Elem{
					{Kind: wasm.ElemKind{Kind: wasm.ElemFuncs, Funcs: []wasm.FuncIdx{1}}},
				},
			},
		}
		skip := lc.startOnlySkipSetLocked(0, []int{0, 1})
		if skip == nil || !skip[0] {
			t.Fatalf("expected start f0 to be skipped, got %v", skip)
		}
		if skip[1] {
			t.Fatalf("expected table entry f1 NOT to be skipped, got %v", skip)
		}
	})

	t.Run("exported_start_not_skipped", func(t *testing.T) {
		lc := &LazyCompiler{
			m: &wasm.Module{
				Code: []wasm.Func{{BodyBytes: []byte{0x0b}}},
				Exports: []wasm.Export{
					{Name: "init", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}},
				},
			},
		}
		if skip := lc.startOnlySkipSetLocked(0, []int{0}); skip != nil {
			t.Fatalf("expected exported start NOT to be skipped, got %v", skip)
		}
	})
}
