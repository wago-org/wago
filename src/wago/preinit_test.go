// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSnapshotSaveAndLoadFile(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	wasmBytes := buildSnapshotStateModule(8) // 512 KiB
	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("write_mem", I32(128<<10+16), I32(0x2468ace0)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("set_g0", I32(4242)); err != nil {
		t.Fatal(err)
	}
	snap, err := inst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_ = inst.Close()

	snapPath := filepath.Join(t.TempDir(), "state.wags")
	if err := snap.SaveFile(snapPath); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	_ = snap.Close()

	loaded, err := LoadSnapshotFile(mod, snapPath)
	if err != nil {
		t.Fatalf("LoadSnapshotFile: %v", err)
	}
	defer loaded.Close()

	child, err := loaded.Fork(context.Background())
	if err != nil {
		t.Fatalf("loaded.Fork: %v", err)
	}
	defer child.Close()

	if out, err := child.Invoke("read_mem", I32(128<<10+16)); err != nil || AsI32(out[0]) != 0x2468ace0 {
		t.Fatalf("loaded mem = %v, %v", out, err)
	}
	if out, err := child.Invoke("get_g0"); err != nil || AsI32(out[0]) != 4242 {
		t.Fatalf("loaded g0 = %v, %v", out, err)
	}
}

func TestPreinitBakesPostStartStateAndRemovesStart(t *testing.T) {
	orig := buildSnapshotStateModule(2)

	// Preinit runs _start (which adds 100 to g0 and writes 0x12345678 to mem[0])
	// and bakes those effects directly into a new .wasm with _start removed.
	preinited, err := Preinit(orig, "")
	if err != nil {
		t.Fatalf("Preinit: %v", err)
	}

	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(preinited)
	if err != nil {
		t.Fatalf("compile preinited: %v", err)
	}
	defer mod.Close()

	if mod.Compiled().HasStart {
		t.Fatal("expected preinited module to have HasStart == false")
	}

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate preinited: %v", err)
	}
	defer inst.Close()

	// Post-start state is immediately present without running _start!
	if out, err := inst.Invoke("get_g0"); err != nil || AsI32(out[0]) != 100 {
		t.Fatalf("preinited get_g0 = %v, %v; want 100", out, err)
	}
	if out, err := inst.Invoke("read_mem", I32(0)); err != nil || AsI32(out[0]) != 0x12345678 {
		t.Fatalf("preinited mem[0] = %v, %v; want 0x12345678", out, err)
	}
}
