// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"encoding/binary"
	"errors"
	goruntime "runtime"
	"sync"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildSnapshotStateModule builds a Wasm module with:
//   - memory 0: min=1, max=8 pages
//   - mutable i32 global 0 (init 0)
//   - mutable i64 global 1 (init 0)
//   - funcref table 0 (size 2, initialized with [fn_a, fn_b])
//   - start function: increments global 0 by 100 and writes 0xCAFEBABE at mem[0]
//   - exports:
//     read_mem(addr i32) -> i32
//     write_mem(addr i32, val i32)
//     grow_mem(pages i32) -> i32
//     mem_size() -> i32
//     get_g0() -> i32
//     set_g0(v i32)
//     get_g1() -> i64
//     set_g1(v i64)
//     call_tbl(idx i32) -> i32
//     swap_tbl()
func buildSnapshotStateModule(initialPages uint32) []byte {
	// Type 0: () -> ()
	// Type 1: (i32) -> (i32)
	// Type 2: (i32, i32) -> ()
	// Type 3: () -> (i32)
	// Type 4: (i32) -> ()
	// Type 5: () -> (i64)
	// Type 6: (i64) -> ()
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType(nil, nil),
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, nil),
		wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, nil),
		wasmtest.FuncType(nil, []wasm.ValType{wasm.I64}),
		wasmtest.FuncType([]wasm.ValType{wasm.I64}, nil),
	))

	// Functions:
	//  0: start        () -> ()
	//  1: read_mem     (i32) -> (i32)
	//  2: write_mem    (i32, i32) -> ()
	//  3: grow_mem     (i32) -> (i32)
	//  4: mem_size     () -> (i32)
	//  5: get_g0       () -> (i32)
	//  6: set_g0       (i32) -> ()
	//  7: get_g1       () -> (i64)
	//  8: set_g1       (i64) -> ()
	//  9: fn_a         () -> (i32)  returns 111
	// 10: fn_b         () -> (i32)  returns 222
	// 11: call_tbl     (i32) -> (i32)
	// 12: swap_tbl     () -> ()
	funcSec := wasmtest.Section(3, wasmtest.Vec(
		wasmtest.ULEB(0),
		wasmtest.ULEB(1),
		wasmtest.ULEB(2),
		wasmtest.ULEB(1),
		wasmtest.ULEB(3),
		wasmtest.ULEB(3),
		wasmtest.ULEB(4),
		wasmtest.ULEB(5),
		wasmtest.ULEB(6),
		wasmtest.ULEB(3),
		wasmtest.ULEB(3),
		wasmtest.ULEB(1),
		wasmtest.ULEB(0),
	))

	// Table 0: funcref, min=2, max=4
	tableSec := wasmtest.Section(4, wasmtest.Vec([]byte{0x70, 0x01, 0x02, 0x04}))

	// Memory 0: min=initialPages, max=max(initialPages+8, 16)
	maxPages := initialPages + 8
	if maxPages < 16 {
		maxPages = 16
	}
	memEntry := append([]byte{0x01}, wasmtest.ULEB(initialPages)...)
	memEntry = append(memEntry, wasmtest.ULEB(maxPages)...)
	memSec := wasmtest.Section(5, wasmtest.Vec(memEntry))

	// Globals: g0 = mut i32 (0), g1 = mut i64 (0)
	globalSec := wasmtest.Section(6, wasmtest.Vec(
		[]byte{0x7f, 0x01, 0x41, 0x00, 0x0b},
		[]byte{0x7e, 0x01, 0x42, 0x00, 0x0b},
	))

	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("memory", 2, 0),
		wasmtest.ExportEntry("read_mem", 0, 1),
		wasmtest.ExportEntry("write_mem", 0, 2),
		wasmtest.ExportEntry("grow_mem", 0, 3),
		wasmtest.ExportEntry("mem_size", 0, 4),
		wasmtest.ExportEntry("get_g0", 0, 5),
		wasmtest.ExportEntry("set_g0", 0, 6),
		wasmtest.ExportEntry("get_g1", 0, 7),
		wasmtest.ExportEntry("set_g1", 0, 8),
		wasmtest.ExportEntry("call_tbl", 0, 11),
		wasmtest.ExportEntry("swap_tbl", 0, 12),
	))

	startSec := wasmtest.Section(8, wasmtest.ULEB(0))

	// Elem section: table 0, offset 0, funcs [9, 10]
	elemSec := wasmtest.Section(9, wasmtest.Vec([]byte{
		0x00, 0x41, 0x00, 0x0b, 0x02, 0x09, 0x0a,
	}))

	wrapBody := func(code []byte) []byte {
		full := append([]byte{0x00}, code...)
		full = append(full, 0x0b)
		return append(wasmtest.ULEB(uint32(len(full))), full...)
	}

	// fn 0: start -> g0 = g0 + 100; i32.store(0, 0x12345678)
	startBody := []byte{
		0x23, 0x00, // global.get 0
		0x41, 0xe4, 0x00, // i32.const 100
		0x6a,       // i32.add
		0x24, 0x00, // global.set 0
		0x41, 0x00, // i32.const 0
		0x41, 0xf8, 0xac, 0xd1, 0x91, 0x01, // i32.const 0x12345678
		0x36, 0x02, 0x00, // i32.store align=4 offset=0
	}
	// fn 1: read_mem(addr) -> i32.load(addr)
	readMemBody := []byte{0x20, 0x00, 0x28, 0x02, 0x00}
	// fn 2: write_mem(addr, val) -> i32.store(addr, val)
	writeMemBody := []byte{0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00}
	// fn 3: grow_mem(pages) -> memory.grow(pages)
	growMemBody := []byte{0x20, 0x00, 0x40, 0x00}
	// fn 4: mem_size() -> memory.size
	memSizeBody := []byte{0x3f, 0x00}
	// fn 5: get_g0
	getG0Body := []byte{0x23, 0x00}
	// fn 6: set_g0
	setG0Body := []byte{0x20, 0x00, 0x24, 0x00}
	// fn 7: get_g1
	getG1Body := []byte{0x23, 0x01}
	// fn 8: set_g1
	setG1Body := []byte{0x20, 0x00, 0x24, 0x01}
	// fn 9: fn_a -> 111
	fnABody := []byte{0x41, 0xef, 0x00}
	// fn 10: fn_b -> 222
	fnBBody := []byte{0x41, 0xde, 0x01}
	// fn 11: call_tbl(idx) -> call_indirect type=3 table=0
	callTblBody := []byte{0x20, 0x00, 0x11, 0x03, 0x00}
	// fn 12: swap_tbl() -> t[0], t[1] = t[1], t[0]
	swapTblBody := []byte{
		0x01, 0x01, 0x70, // 1 local of funcref (local 0)
		0x41, 0x00, 0x25, 0x00, 0x21, 0x00, // local0 = table.get 0 (0)
		0x41, 0x00, 0x41, 0x01, 0x25, 0x00, 0x26, 0x00, // table.set 0 (0, table.get 0 (1))
		0x41, 0x01, 0x20, 0x00, 0x26, 0x00, // table.set 0 (1, local0)
		0x0b,
	}
	swapTblWrapped := append(wasmtest.ULEB(uint32(len(swapTblBody))), swapTblBody...)

	codeSec := wasmtest.Section(10, wasmtest.Vec(
		wrapBody(startBody),
		wrapBody(readMemBody),
		wrapBody(writeMemBody),
		wrapBody(growMemBody),
		wrapBody(memSizeBody),
		wrapBody(getG0Body),
		wrapBody(setG0Body),
		wrapBody(getG1Body),
		wrapBody(setG1Body),
		wrapBody(fnABody),
		wrapBody(fnBBody),
		wrapBody(callTblBody),
		swapTblWrapped,
	))

	return wasmtest.Module(typeSec, funcSec, tableSec, memSec, globalSec, exportSec, startSec, elemSec, codeSec)
}

func TestInstanceSnapshotForkAndIsolation(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(2))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer mod.Close()

	parent, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer parent.Close()

	// Verify start ran once (g0=100, mem[0]=0x12345678).
	out, err := parent.Invoke("get_g0")
	if err != nil || AsI32(out[0]) != 100 {
		t.Fatalf("initial get_g0 = %v, %v; want 100", out, err)
	}

	// Mutate memory across multiple pages, globals, and table before snapshotting.
	if _, err := parent.Invoke("write_mem", I32(4), I32(0x42424242)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("write_mem", I32(65536+16), I32(0x77777777)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("set_g0", I32(555)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("set_g1", I64(0x0102030405060708)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}

	snap, err := parent.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	defer snap.Close()

	stats := snap.Stats()
	if stats.MemoryCount != 1 || stats.TotalMemoryBytes != 2*65536 || stats.GlobalCount != 2 || stats.TableCount != 1 {
		t.Fatalf("unexpected snapshot stats: %+v", stats)
	}
	if goruntime.Compiler != "tinygo" && (goruntime.GOOS == "linux" || goruntime.GOOS == "darwin") && !stats.CoWBacked {
		t.Fatalf("expected OS CoW backing on %s, got CoWBacked=false", goruntime.GOOS)
	}

	// Mutate parent AFTER snapshot — must not affect snapshot or forks!
	if _, err := parent.Invoke("write_mem", I32(4), I32(0x11111111)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("set_g0", I32(999)); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}

	// Concurrently fork 16 isolated children and mutate each independently.
	const numForks = 16
	var wg sync.WaitGroup
	wg.Add(numForks)
	for id := 0; id < numForks; id++ {
		id := id
		go func() {
			defer wg.Done()
			child, err := snap.Fork(context.Background())
			if err != nil {
				t.Errorf("fork %d: %v", id, err)
				return
			}
			defer child.Close()

			// Verify snapshot state (and that _start did NOT re-run: g0 is 555, not 655).
			if out, err := child.Invoke("get_g0"); err != nil || AsI32(out[0]) != 555 {
				t.Errorf("fork %d get_g0 = %v, %v; want 555", id, out, err)
			}
			if out, err := child.Invoke("get_g1"); err != nil || AsI64(out[0]) != 0x0102030405060708 {
				t.Errorf("fork %d get_g1 = %v, %v", id, out, err)
			}
			if out, err := child.Invoke("read_mem", I32(0)); err != nil || AsI32(out[0]) != 0x12345678 {
				t.Errorf("fork %d mem[0] = %v, %v", id, out, err)
			}
			if out, err := child.Invoke("read_mem", I32(4)); err != nil || AsI32(out[0]) != 0x42424242 {
				t.Errorf("fork %d mem[4] = %v, %v", id, out, err)
			}
			if out, err := child.Invoke("read_mem", I32(65536+16)); err != nil || AsI32(out[0]) != 0x77777777 {
				t.Errorf("fork %d mem[65552] = %v, %v", id, out, err)
			}
			// Table was swapped before snapshot, so slot 0 -> fn_b (222), slot 1 -> fn_a (111).
			if out, err := child.Invoke("call_tbl", I32(0)); err != nil || AsI32(out[0]) != 222 {
				t.Errorf("fork %d call_tbl(0) = %v, %v; want 222", id, out, err)
			}
			if out, err := child.Invoke("call_tbl", I32(1)); err != nil || AsI32(out[0]) != 111 {
				t.Errorf("fork %d call_tbl(1) = %v, %v; want 111", id, out, err)
			}

			// Mutate child's own CoW pages and globals.
			tag := int32(0x10000 + id)
			if _, err := child.Invoke("write_mem", I32(4), I32(tag)); err != nil {
				t.Errorf("fork %d write_mem: %v", id, err)
			}
			if _, err := child.Invoke("set_g0", I32(tag)); err != nil {
				t.Errorf("fork %d set_g0: %v", id, err)
			}
			if out, err := child.Invoke("read_mem", I32(4)); err != nil || AsI32(out[0]) != tag {
				t.Errorf("fork %d readback mem[4] = %v, %v; want %d", id, out, err, tag)
			}
		}()
	}
	wg.Wait()

	// Verify parent's post-snapshot mutations were untouched by forks.
	if out, err := parent.Invoke("read_mem", I32(4)); err != nil || AsI32(out[0]) != 0x11111111 {
		t.Fatalf("parent mem[4] corrupted: %v, %v", out, err)
	}
}

func TestInstanceRestoreShrinksGrownMemoryAndReGuardsOOB(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(1))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	if _, err := inst.Invoke("write_mem", I32(128), I32(0x55aa55aa)); err != nil {
		t.Fatal(err)
	}
	snap, err := inst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()

	// Grow memory from 1 page -> 4 pages and dirty both page 0 and page 3.
	if out, err := inst.Invoke("grow_mem", I32(3)); err != nil || AsI32(out[0]) != 1 {
		t.Fatalf("grow_mem = %v, %v; want 1", out, err)
	}
	if _, err := inst.Invoke("write_mem", I32(128), I32(0x0badf00d)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("write_mem", I32(3*65536+64), I32(0x13371337)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("set_g0", I32(42)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}

	// Restore in place!
	if err := inst.Restore(snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if out, err := inst.Invoke("mem_size"); err != nil || AsI32(out[0]) != 1 {
		t.Fatalf("mem_size after Restore = %v, %v; want 1", out, err)
	}
	if out, err := inst.Invoke("read_mem", I32(128)); err != nil || AsI32(out[0]) != 0x55aa55aa {
		t.Fatalf("mem[128] after Restore = %v, %v; want 0x55aa55aa", out, err)
	}
	if out, err := inst.Invoke("get_g0"); err != nil || AsI32(out[0]) != 100 {
		t.Fatalf("g0 after Restore = %v, %v; want 100", out, err)
	}
	if out, err := inst.Invoke("call_tbl", I32(0)); err != nil || AsI32(out[0]) != 111 {
		t.Fatalf("call_tbl(0) after Restore = %v, %v; want 111", out, err)
	}

	// Accessing previously-grown page 3 MUST trap with out-of-bounds!
	_, err = inst.Invoke("read_mem", I32(3*65536+64))
	var trapErr *TrapError
	if !errors.As(err, &trapErr) || trapErr.Code != TrapLinMemOutOfBounds {
		t.Fatalf("read_mem(page 3) after Restore = %v; want TrapLinMemOutOfBounds", err)
	}
}

func TestForkSurvivesSnapshotClose(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(2))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Invoke("write_mem", I32(8), I32(0x31415926)); err != nil {
		t.Fatal(err)
	}
	snap, err := inst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_ = inst.Close()

	child, err := snap.Fork(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()

	// Close snapshot while child is still alive and running.
	if err := snap.Close(); err != nil {
		t.Fatalf("snap.Close: %v", err)
	}

	if out, err := child.Invoke("read_mem", I32(8)); err != nil || AsI32(out[0]) != 0x31415926 {
		t.Fatalf("child read_mem after snap.Close = %v, %v", out, err)
	}
	if _, err := child.Invoke("write_mem", I32(8), I32(0x27182818)); err != nil {
		t.Fatalf("child write_mem after snap.Close: %v", err)
	}
	if out, err := child.Invoke("read_mem", I32(8)); err != nil || AsI32(out[0]) != 0x27182818 {
		t.Fatalf("child readback after snap.Close = %v, %v", out, err)
	}
}

func BenchmarkSnapshotFork4MiB(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(64)) // 64 pages = 4 MiB
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	parent, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		b.Fatal(err)
	}
	defer parent.Close()
	// Populate all 4 MiB of linear memory so pages are genuinely resident.
	mem := parent.Memory().UnsafeBytes()
	for off := 0; off < len(mem); off += 4096 {
		binary.LittleEndian.PutUint32(mem[off:], uint32(off+1))
	}
	snap, err := parent.Snapshot()
	if err != nil {
		b.Fatal(err)
	}
	defer snap.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		child, err := snap.Fork(context.Background())
		if err != nil {
			b.Fatal(err)
		}
		if _, err := child.Invoke("write_mem", I32(64), I32(int32(i))); err != nil {
			b.Fatal(err)
		}
		_ = child.Close()
	}
}

func BenchmarkSnapshotRestore4MiB(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(64)) // 64 pages = 4 MiB
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	parent, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		b.Fatal(err)
	}
	defer parent.Close()
	mem := parent.Memory().UnsafeBytes()
	for off := 0; off < len(mem); off += 4096 {
		binary.LittleEndian.PutUint32(mem[off:], uint32(off+1))
	}
	snap, err := parent.Snapshot()
	if err != nil {
		b.Fatal(err)
	}
	defer snap.Close()

	worker, err := snap.Fork(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	defer worker.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := worker.Invoke("write_mem", I32(64), I32(int32(i))); err != nil {
			b.Fatal(err)
		}
		if err := worker.Restore(snap); err != nil {
			b.Fatal(err)
		}
	}
}
