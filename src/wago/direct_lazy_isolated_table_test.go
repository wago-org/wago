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

func TestDirectLazyBundleRecordsSnapshotBytesAndSyncMode(t *testing.T) {
	// Direct-lazy module with local funcref table 0 and active element segment.
	typeSec := wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 0, 1, 0x7f}))
	funcSec := wasmtest.Section(3, []byte{1, 0})
	tableSec := wasmtest.Section(4, []byte{1, 0x70, 0x00, 1})
	expSec := wasmtest.Section(7, []byte{1, 3, 'r', 'u', 'n', 0x00, 0})
	elemSec := wasmtest.Section(9, []byte{1, 0x00, 0x41, 0x00, 0x0b, 1, 0})
	body := []byte{4, 0, 0x41, 7, 0x0b}
	codeSec := wasmtest.Section(10, wasmtest.Vec(body))
	modBytes := wasmtest.Module(typeSec, funcSec, tableSec, expSec, elemSec, codeSec)

	c, err := CompileWithConfig(NewRuntimeConfig().WithFunctionWorkers(1), modBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer c.Close()

	memo := c.loadValidateMemo()
	if memo == nil || memo.snapshotBytes == 0 {
		t.Fatalf("expected non-zero memo.snapshotBytes on direct-lazy bundle, got %v", memo)
	}
	if _, err := c.freezeExecution(1); err == nil {
		t.Fatal("expected freezeExecution(1) to reject direct-lazy bundle exceeding 1-byte metadata limit")
	}
	snap := memo.executionView()
	wantSync := syncHostControlForImage && snap.needsPublicFuncrefHostReentry()
	if memo.fastLazySyncMode != wantSync {
		t.Fatalf("fastLazySyncMode=%v, want %v", memo.fastLazySyncMode, wantSync)
	}
}

func TestDirectLazyNonBundleReleasesOriginalCompactArena(t *testing.T) {
	// Direct-lazy module with 8 active data segments totaling 128 KiB.
	const segCount = 8
	const segSize = 16 << 10
	typeSec := wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 0, 1, 0x7f}))
	funcSec := wasmtest.Section(3, []byte{1, 0})
	memSec := wasmtest.Section(5, []byte{1, 0x00, 4}) // 4 pages = 256 KiB
	expSec := wasmtest.Section(7, []byte{1, 4, 'r', 'e', 'a', 'd', 0x00, 0})
	body := []byte{7, 0, 0x41, 0x00, 0x2d, 0x00, 0x00, 0x0b} // i32.load8_u (i32.const 0)
	codeSec := wasmtest.Section(10, wasmtest.Vec(body))

	segs := make([][]byte, segCount)
	for i := range segs {
		off := uint32(i * segSize)
		seg := append([]byte{0x00, 0x41}, wasmtest.SLEB32(int32(off))...)
		seg = append(seg, 0x0b, 0x80, 0x80, 0x01) // end; uleb128(16384)
		payload := make([]byte, segSize)
		payload[0] = byte(0xA0 + i)
		seg = append(seg, payload...)
		segs[i] = seg
	}
	dataSec := wasmtest.Section(11, wasmtest.Vec(segs...))
	modBytes := wasmtest.Module(typeSec, funcSec, memSec, expSec, codeSec, dataSec)

	// Setting a metadata limit forces the non-bundle publishCompilerCompiled path.
	cfg := NewRuntimeConfig().WithFunctionWorkers(1).WithMaxCompiledMetadataBytes(16 << 20)
	c, err := CompileWithConfig(cfg, modBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer c.Close()

	if c.compactData != nil {
		t.Fatal("expected original c.compactData to be released after non-bundle publication")
	}
	inst, err := Instantiate(c)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer inst.Close()
	res, err := inst.Invoke("read")
	if err != nil || len(res) != 1 || res[0] != 0xA0 {
		t.Fatalf("invoke read: got %v, %v", res, err)
	}
}
