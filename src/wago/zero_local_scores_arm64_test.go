// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !wago_standalone

package wago

import (
	"bytes"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestSharedZeroScoresPublicExecution(t *testing.T) {
	const count = 512
	// Half the functions return a constant; the others read a zero local.
	// The padding makes the parallel hint scanner eligible without enabling
	// interval-region storage.
	body := append([]byte{1, 64, 0x7f}, bytes.Repeat([]byte{0x01}, 39)...)
	constantBody := append(append([]byte{}, body...), 0x41, 42, 0x0b)
	localBody := append(append([]byte{}, body...), 0x20, 0, 0x0b)
	constantCode := append(wasmtest.ULEB(uint32(len(constantBody))), constantBody...)
	localCode := append(wasmtest.ULEB(uint32(len(localBody))), localBody...)
	types, bodies := make([][]byte, count), make([][]byte, count)
	for i := range types {
		types[i], bodies[i] = wasmtest.ULEB(0), constantCode
		if i >= count/2 {
			bodies[i] = localCode
		}
	}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(types...)),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("first", 0, 0), wasmtest.ExportEntry("last", 0, count-1))),
		wasmtest.Section(10, wasmtest.Vec(bodies...)),
	)
	for _, workers := range []int{1, 4} {
		compiled, err := Compile(NewRuntimeConfig().WithFunctionWorkers(workers), module)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := Instantiate(compiled)
		if err != nil {
			_ = compiled.Close()
			t.Fatal(err)
		}
		for _, name := range []string{"first", "last"} {
			got, err := instance.Invoke(name)
			want := int32(42)
			if name == "last" {
				want = 0
			}
			if err != nil || len(got) != 1 || AsI32(got[0]) != want {
				t.Errorf("workers=%d export=%s: got %v, %v", workers, name, got, err)
			}
		}
		_ = instance.Close()
		_ = compiled.Close()
	}
}
