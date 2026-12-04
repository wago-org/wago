// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && arm64 && !tinygo && wago_standalone_generator && !wago_standalone

package wago

import (
	"bytes"
	"testing"

	"github.com/wago-org/wago/internal/standalonegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestStandaloneGenerationOmitsCompilerMappingOwners(t *testing.T) {
	body := append(bytes.Repeat([]byte{0x01}, 2048), 0x41, 0x2a, 0x0b)
	funcs, codes := make([][]byte, 32), make([][]byte, 32)
	for i := range funcs {
		funcs[i] = wasmtest.ULEB(0)
		codes[i] = wasmtest.Code(body)
	}
	payload := bytes.Repeat([]byte{'M'}, minLargeActiveDataBytes/minLargeActiveDataSegments)
	segments := make([][]byte, minLargeActiveDataSegments)
	for i := range segments {
		segment := append([]byte{0, 0x41}, wasmtest.SLEB32(int32(i*len(payload)))...)
		segment = append(segment, 0x0b)
		segment = append(segment, wasmtest.ULEB(uint32(len(payload)))...)
		segments[i] = append(segment, payload...)
	}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(funcs...)),
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 3})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(codes...)),
		wasmtest.Section(11, wasmtest.Vec(segments...)),
	)
	config := NewRuntimeConfig().WithFunctionWorkers(1)
	compiled, err := CompileWithConfig(config, module)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := compiled.Close(); err != nil {
			t.Error(err)
		}
	})
	if len(compiled.stagingCodeMapping()) == 0 {
		t.Fatal("fixture did not use native code staging")
	}
	data := compiled.executionView().compactData
	if data == nil || data.arena == nil {
		t.Fatal("fixture did not use an arena for compact active data")
	}
	source, err := standalonegen.Generate(compiled, "StandaloneCompiled")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"codeStaging:", "arena:", "nativePayloadSize:"} {
		if bytes.Contains(source, []byte(field)) {
			t.Errorf("standalone source carries compiler-owned field %q", field)
		}
	}
	if !bytes.Contains(source, []byte("code:")) || !bytes.Contains(source, payload) {
		t.Fatal("standalone source did not preserve code and data")
	}
}
