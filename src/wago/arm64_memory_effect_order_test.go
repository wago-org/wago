// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin) && arm64 && !wago_standalone

package wago

import (
	"errors"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// The first load has a statically in-bounds address, but it must still observe
// the preceding store and precede the later store. The parameter load may
// trap; the guest must observe exactly the stores before it when that happens.
func TestARM64MemoryEffectsAcrossBoundsProofAndTrap(t *testing.T) {
	body := []byte{
		1, 1, 0x7f, // one i32 local
		0x41, 0, 0x41, 7, 0x3a, 0, 0, // memory[0] = 7
		0x41, 0, 0x2d, 0, 0, 0x21, 1, // x = memory[0]
		0x41, 0, 0x41, 9, 0x3a, 0, 0, // memory[0] = 9
		0x20, 0, 0x2d, 0, 0, 0x1a, // load argument address; may trap
		0x41, 0, 0x41, 11, 0x3a, 0, 0, // memory[0] = 11
		0x20, 1, 0x0b,
	}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0), wasmtest.ExportEntry("memory", 2, 0))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	modes := []BoundsCheckMode{BoundsChecksExplicit}
	if GuardPageSupported() {
		modes = append(modes, BoundsChecksSignalsBased)
	}
	for _, mode := range modes {
		for _, boundsFacts := range []bool{false, true} {
			cfg := NewRuntimeConfig().WithFunctionWorkers(1).WithBoundsChecks(mode).
				WithOptimization("memory-min-bounds", boundsFacts).WithOptimization("bounds-facts", boundsFacts)
			compiled, err := Compile(cfg, module)
			if err != nil {
				t.Fatal(err)
			}
			instance, err := Instantiate(compiled)
			if err != nil {
				_ = compiled.Close()
				t.Fatal(err)
			}
			memory := instance.Memory().UnsafeBytes()
			for _, address := range []uint64{0, 65535, 65536, 0xffffffff} {
				memory[0] = 0
				result, err := instance.Invoke("run", address)
				if address < uint64(len(memory)) {
					if err != nil || len(result) != 1 || AsI32(result[0]) != 7 || memory[0] != 11 {
						t.Errorf("mode=%d facts=%t address=%d: result=%v err=%v memory=%d", mode, boundsFacts, address, result, err, memory[0])
					}
				} else {
					var trap *TrapError
					if !errors.As(err, &trap) || trap.Code != TrapLinMemOutOfBounds || memory[0] != 9 {
						t.Errorf("mode=%d facts=%t address=%d: trap=%v memory=%d", mode, boundsFacts, address, err, memory[0])
					}
				}
			}
			_ = instance.Close()
			_ = compiled.Close()
		}
	}
}
