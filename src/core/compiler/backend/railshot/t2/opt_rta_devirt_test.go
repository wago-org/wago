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

func TestCollectDeclaredLocalFuncRefs(t *testing.T) {
	// 3 local functions of the same type ()->(), only f1 is declared in a
	// declarative element segment and f2 is exported; f0 is never referenced.
	m := &wasm.Module{
		Code: make([]wasm.Func, 3),
		Elements: []wasm.Elem{
			{
				Mode: wasm.ElemMode{Kind: wasm.ElemDeclarative},
				Kind: wasm.ElemKind{
					Kind:  wasm.ElemFuncs,
					Funcs: []wasm.FuncIdx{1},
				},
			},
		},
		Exports: []wasm.Export{
			{Name: "run", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 2}},
		},
	}
	decl := collectDeclaredLocalFuncRefs(m)
	if len(decl) != 3 {
		t.Fatalf("expected len 3, got %d", len(decl))
	}
	if decl[0] {
		t.Fatal("f0 was not declared in elem/global/export and must be false")
	}
	if !decl[1] {
		t.Fatal("f1 was declared in elem segment and must be true")
	}
	if !decl[2] {
		t.Fatal("f2 was exported and must be true")
	}
}
