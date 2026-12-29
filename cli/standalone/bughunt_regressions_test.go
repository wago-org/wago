// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"strings"
	"testing"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestStandaloneRejectsNonEmptyStartSignature(t *testing.T) {
	// _start with signature (i32) -> () must be rejected just like wago run.
	modBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, nil))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("_start", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x0b}))),
	)
	rt := wago.NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(modBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	_, _, _, _, err = invocationArguments(mod.Compiled(), "", []string{"program"})
	if err == nil || !strings.Contains(err.Error(), "_start must have signature () -> ()") {
		t.Fatalf("invocationArguments(_start (i32)->()) = %v, want signature error", err)
	}
}
