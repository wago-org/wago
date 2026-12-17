// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone && (arm64 || amd64)

package wago

import (
	"testing"

	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestDirectLazyPreparedIsolatedTablesRespectsOptimizationSelection(t *testing.T) {
	// Module with local unexported funcref table 0 and one active element segment.
	typeSec := wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 0, 1, 0x7f}))
	funcSec := wasmtest.Section(3, []byte{1, 0})
	tableSec := wasmtest.Section(4, []byte{1, 0x70, 0x00, 1})
	expSec := wasmtest.Section(7, []byte{1, 3, 'r', 'u', 'n', 0x00, 0})
	elemSec := wasmtest.Section(9, []byte{1, 0x00, 0x41, 0x00, 0x0b, 1, 0})
	body := []byte{4, 0, 0x41, 42, 0x0b}
	codeSec := wasmtest.Section(10, wasmtest.Vec(body))
	modBytes := wasmtest.Module(typeSec, funcSec, tableSec, expSec, elemSec, codeSec)

	cfgEnabled := NewRuntimeConfig().WithFunctionWorkers(1)
	cEnabled, err := CompileWithConfig(cfgEnabled, modBytes)
	if err != nil {
		t.Fatalf("compile enabled: %v", err)
	}
	defer cEnabled.Close()
	if !cEnabled.preparedIsolatedTables {
		t.Fatal("expected preparedIsolatedTables=true with default optimizations")
	}

	cfgDisabled := NewRuntimeConfig().WithFunctionWorkers(1).WithOptimization("immutable-table", false)
	cDisabled, err := CompileWithConfig(cfgDisabled, modBytes)
	if err != nil {
		t.Fatalf("compile disabled: %v", err)
	}
	defer cDisabled.Close()
	if cDisabled.preparedIsolatedTables {
		t.Fatal("expected preparedIsolatedTables=false when immutable-table optimization is disabled")
	}
	inst, err := Instantiate(cDisabled)
	if err != nil {
		t.Fatalf("instantiate disabled: %v", err)
	}
	defer inst.Close()
	res, err := inst.Invoke("run")
	if err != nil || len(res) != 1 || res[0] != 42 {
		t.Fatalf("invoke disabled: got %v, %v", res, err)
	}
}
