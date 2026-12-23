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
	"strings"
	"sync"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildThreadsGuardTestModule builds a Wasm module with either an imported or
// defined memory (shared or unshared) and exports:
//   - load32(addr) -> i32
//   - load64(addr) -> i64
//   - store32(addr, val)
//   - atomic_load32(addr) -> i32
//   - atomic_store32(addr, val)
//   - atomic_add32(addr, delta) -> i32
//   - atomic_cmpxchg32(addr, expected, replacement) -> i32
//   - grow(delta) -> i32
//   - size() -> i32
func buildThreadsGuardTestModule(imported, shared bool, minPages, maxPages uint32) []byte {
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),                      // 0: (i32) -> i32
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I64}),                      // 1: (i32) -> i64
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, nil),                                 // 2: (i32, i32) -> ()
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}),            // 3: (i32, i32) -> i32
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}),  // 4: (i32, i32, i32) -> i32
		wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),                                           // 5: () -> i32
	))

	flags := byte(0x01) // hasMax
	if shared {
		flags = 0x03 // shared | hasMax
	}
	var sections [][]byte
	sections = append(sections, typeSec)

	if imported {
		memImp := append(wasmtest.Name("env"), wasmtest.Name("memory")...)
		memImp = append(memImp, 0x02, flags)
		memImp = append(memImp, wasmtest.ULEB(minPages)...)
		memImp = append(memImp, wasmtest.ULEB(maxPages)...)
		sections = append(sections, wasmtest.Section(2, wasmtest.Vec(memImp)))
	}

	funcSec := wasmtest.Section(3, wasmtest.Vec(
		wasmtest.ULEB(0), // 0: load32
		wasmtest.ULEB(1), // 1: load64
		wasmtest.ULEB(2), // 2: store32
		wasmtest.ULEB(0), // 3: atomic_load32
		wasmtest.ULEB(2), // 4: atomic_store32
		wasmtest.ULEB(3), // 5: atomic_add32
		wasmtest.ULEB(4), // 6: atomic_cmpxchg32
		wasmtest.ULEB(0), // 7: grow
		wasmtest.ULEB(5), // 8: size
	))
	sections = append(sections, funcSec)

	if !imported {
		memDef := append([]byte{flags}, wasmtest.ULEB(minPages)...)
		memDef = append(memDef, wasmtest.ULEB(maxPages)...)
		sections = append(sections, wasmtest.Section(5, wasmtest.Vec(memDef)))
	}

	exportEntries := [][]byte{
		wasmtest.ExportEntry("load32", 0, 0),
		wasmtest.ExportEntry("load64", 0, 1),
		wasmtest.ExportEntry("store32", 0, 2),
		wasmtest.ExportEntry("atomic_load32", 0, 3),
		wasmtest.ExportEntry("atomic_store32", 0, 4),
		wasmtest.ExportEntry("atomic_add32", 0, 5),
		wasmtest.ExportEntry("atomic_cmpxchg32", 0, 6),
		wasmtest.ExportEntry("grow", 0, 7),
		wasmtest.ExportEntry("size", 0, 8),
	}
	if !imported {
		exportEntries = append(exportEntries, wasmtest.ExportEntry("memory", 2, 0))
	}
	sections = append(sections, wasmtest.Section(7, wasmtest.Vec(exportEntries...)))

	wrap := func(b []byte) []byte { return append(wasmtest.ULEB(uint32(len(b))), b...) }
	bodies := [][]byte{
		// 0: load32
		wrap([]byte{0x00, 0x20, 0x00, 0x28, 0x02, 0x00, 0x0b}),
		// 1: load64
		wrap([]byte{0x00, 0x20, 0x00, 0x29, 0x03, 0x00, 0x0b}),
		// 2: store32
		wrap([]byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00, 0x0b}),
		// 3: i32.atomic.load align=2 offset=0
		wrap([]byte{0x00, 0x20, 0x00, 0xfe, 0x10, 0x02, 0x00, 0x0b}),
		// 4: i32.atomic.store align=2 offset=0
		wrap([]byte{0x00, 0x20, 0x00, 0x20, 0x01, 0xfe, 0x17, 0x02, 0x00, 0x0b}),
		// 5: i32.atomic.rmw.add align=2 offset=0
		wrap([]byte{0x00, 0x20, 0x00, 0x20, 0x01, 0xfe, 0x1e, 0x02, 0x00, 0x0b}),
		// 6: i32.atomic.rmw.cmpxchg align=2 offset=0
		wrap([]byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0xfe, 0x48, 0x02, 0x00, 0x0b}),
		// 7: memory.grow 0
		wrap([]byte{0x00, 0x20, 0x00, 0x40, 0x00, 0x0b}),
		// 8: memory.size 0
		wrap([]byte{0x00, 0x3f, 0x00, 0x0b}),
	}
	sections = append(sections, wasmtest.Section(10, wasmtest.Vec(bodies...)))
	return wasmtest.Module(sections...)
}

func assertOOBTrap(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected out-of-bounds trap, got nil", label)
	}
	var trap *TrapError
	if !errors.As(err, &trap) || !strings.Contains(strings.ToLower(err.Error()), "out of bounds") {
		t.Fatalf("%s: expected TrapError out of bounds, got %T: %v", label, err, err)
	}
}

func assertUnalignedAtomicTrap(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected unaligned atomic trap, got nil", label)
	}
	var trap *TrapError
	if !errors.As(err, &trap) || !strings.Contains(strings.ToLower(err.Error()), "unaligned") {
		t.Fatalf("%s: expected TrapError unaligned atomic, got %T: %v", label, err, err)
	}
}

func TestThreadsGuardPageDefinedAndImportedSharedMemory(t *testing.T) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		t.Skip("threads not supported on this platform")
	}
	if !GuardPageSupported() {
		t.Skip("guard pages not supported on this platform")
	}

	cfg := NewRuntimeConfig().WithBoundsChecks(BoundsChecksSignalsBased)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	for _, tc := range []struct {
		name     string
		imported bool
		shared   bool
	}{
		{"defined-shared", false, true},
		{"imported-shared", true, true},
		{"defined-unshared-with-atomics", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod, err := cfg.Compile(buildThreadsGuardTestModule(tc.imported, tc.shared, 1, 4))
			if err != nil {
				t.Fatalf("compile (%s): %v", tc.name, err)
			}
			defer mod.Close()

			if mod.boundsMode != BoundsChecksSignalsBased {
				t.Fatalf("expected BoundsChecksSignalsBased, got %v", mod.boundsMode)
			}

			var opts []any
			var sharedMem *Memory
			if tc.imported {
				sharedMem, err = NewSharedMemory(1, 4)
				if err != nil {
					t.Fatalf("NewSharedMemory: %v", err)
				}
				defer sharedMem.Close()
				if base, length := sharedMem.jm.ReserveRange(); base == 0 || length == 0 {
					t.Fatalf("expected guarded reservation for NewSharedMemory")
				}
				opts = append(opts, NewImports().Memory("env", "memory", sharedMem))
			}

			inst, err := Instantiate(mod, opts...)
			if err != nil {
				t.Fatalf("instantiate: %v", err)
			}
			defer inst.Close()

			// In-bounds normal & atomic ops.
			if _, err := inst.Invoke("store32", I32(0), I32(42)); err != nil {
				t.Fatalf("store32(0, 42): %v", err)
			}
			res, err := inst.Invoke("load32", I32(0))
			if err != nil || uint32(res[0]) != 42 {
				t.Fatalf("load32(0) = %v, %v; want 42", res, err)
			}
			res, err = inst.Invoke("atomic_add32", I32(0), I32(8))
			if err != nil || uint32(res[0]) != 42 {
				t.Fatalf("atomic_add32(0, 8) = %v, %v; want old=42", res, err)
			}
			res, err = inst.Invoke("atomic_cmpxchg32", I32(0), I32(50), I32(99))
			if err != nil || uint32(res[0]) != 50 {
				t.Fatalf("atomic_cmpxchg32(0, 50, 99) = %v, %v; want old=50", res, err)
			}
			res, err = inst.Invoke("atomic_load32", I32(0))
			if err != nil || uint32(res[0]) != 99 {
				t.Fatalf("atomic_load32(0) = %v, %v; want 99", res, err)
			}

			// Out-of-bounds traps via hardware guard page.
			const page = int32(65536)
			_, err = inst.Invoke("load32", I32(page))
			assertOOBTrap(t, err, "load32(page)")
			_, err = inst.Invoke("load64", I32(page-4))
			assertOOBTrap(t, err, "load64(page-4 straddle)")
			_, err = inst.Invoke("store32", I32(page), I32(1))
			assertOOBTrap(t, err, "store32(page)")
			_, err = inst.Invoke("atomic_load32", I32(page))
			assertOOBTrap(t, err, "atomic_load32(page)")
			_, err = inst.Invoke("atomic_store32", I32(page+4096), I32(1))
			assertOOBTrap(t, err, "atomic_store32(page+4096)")
			_, err = inst.Invoke("atomic_add32", I32(0x7FFFF000), I32(1))
			assertOOBTrap(t, err, "atomic_add32(0x7FFFF000)")
			_, err = inst.Invoke("atomic_cmpxchg32", uint64(0xFFFFFFFC), I32(0), I32(1))
			assertOOBTrap(t, err, "atomic_cmpxchg32(0xFFFFFFFC)")

			// Unaligned atomic traps (in-bounds and out-of-bounds).
			_, err = inst.Invoke("atomic_load32", I32(1))
			assertUnalignedAtomicTrap(t, err, "atomic_load32(1)")
			_, err = inst.Invoke("atomic_add32", I32(2), I32(1))
			assertUnalignedAtomicTrap(t, err, "atomic_add32(2)")
			_, err = inst.Invoke("atomic_load32", I32(page+1))
			assertUnalignedAtomicTrap(t, err, "atomic_load32(page+1)")

			// Grow from 1 -> 2 pages and verify previously-OOB address now works.
			res, err = inst.Invoke("grow", I32(1))
			if err != nil || uint32(res[0]) != 1 {
				t.Fatalf("grow(1) = %v, %v; want old=1", res, err)
			}
			if _, err := inst.Invoke("atomic_store32", I32(page), uint64(0xCAFEBABE)); err != nil {
				t.Fatalf("atomic_store32(page) after grow: %v", err)
			}
			res, err = inst.Invoke("load32", I32(page))
			if err != nil || uint32(res[0]) != 0xCAFEBABE {
				t.Fatalf("load32(page) after grow = %v, %v; want 0xCAFEBABE", res, err)
			}
			// Page 2 is still OOB.
			_, err = inst.Invoke("atomic_load32", I32(2*page))
			assertOOBTrap(t, err, "atomic_load32(2*page)")
		})
	}
}

func TestThreadsGuardPageConcurrentTrapsAndGrow(t *testing.T) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		t.Skip("threads not supported on this platform")
	}
	if !GuardPageSupported() {
		t.Skip("guard pages not supported on this platform")
	}

	cfg := NewRuntimeConfig().WithBoundsChecks(BoundsChecksSignalsBased)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	wasmBytes := buildThreadsGuardTestModule(true, true, 1, 8)
	mod, err := cfg.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer mod.Close()
	rtMod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("rt.Compile: %v", err)
	}
	defer rtMod.Close()

	mem, err := NewSharedMemory(1, 8)
	if err != nil {
		t.Fatalf("NewSharedMemory: %v", err)
	}
	defer mem.Close()

	const (
		validWorkers = 16
		trapWorkers  = 16
		iters        = 200
	)
	var wg sync.WaitGroup
	errCh := make(chan error, validWorkers+trapWorkers+1)

	// Valid workers: concurrently atomic_add32 at offset 0 and normal load32.
	for w := 0; w < validWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			inst, err := Instantiate(mod, NewImports().Memory("env", "memory", mem))
			if err != nil {
				errCh <- err
				return
			}
			defer inst.Close()
			for i := 0; i < iters; i++ {
				if _, err := inst.Invoke("atomic_add32", I32(0), I32(1)); err != nil {
					errCh <- err
					return
				}
				if i == iters/2 && id < 4 {
					// Concurrent grow from 4 workers (1 -> 5 pages).
					if _, err := inst.Invoke("grow", I32(1)); err != nil {
						errCh <- err
						return
					}
				}
			}
		}(w)
	}

	// Trap workers: concurrently fault on the shared guard region (8*65536 is always OOB).
	const alwaysOOB = int32(8 * 65536)
	for w := 0; w < trapWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			inst, err := Instantiate(mod, NewImports().Memory("env", "memory", mem))
			if err != nil {
				errCh <- err
				return
			}
			defer inst.Close()
			for i := 0; i < 40; i++ {
				op := "load32"
				if (id+i)%3 == 1 {
					op = "atomic_load32"
				} else if (id+i)%3 == 2 {
					op = "atomic_add32"
				}
				var callErr error
				if op == "atomic_add32" {
					_, callErr = inst.Invoke(op, I32(alwaysOOB+int32(id*4)), I32(1))
				} else {
					_, callErr = inst.Invoke(op, I32(alwaysOOB+int32(id*4)))
				}
				var trap *TrapError
				if callErr == nil || !errors.As(callErr, &trap) || !strings.Contains(strings.ToLower(callErr.Error()), "out of bounds") {
					errCh <- errors.New("expected OOB trap on shared guard region")
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Verify exact atomic counter sum and grown page visibility across threads.
	got := binary.LittleEndian.Uint32(mem.UnsafeBytes()[:4])
	want := uint32(validWorkers * iters)
	if got != want {
		t.Fatalf("atomic counter = %d, want %d", got, want)
	}
	if pages := mem.jm.CurrentPages(); pages != 5 {
		t.Fatalf("grown pages = %d, want 5", pages)
	}

	// Verify green-thread Spawn works with guarded shared memory and sees grown page 4.
	th, err := rtMod.Spawn(context.Background(), "atomic_store32", []uint64{I32(4 * 65536), I32(0x12345678)}, WithImports(NewImports().Memory("env", "memory", mem)))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := th.Join(); err != nil {
		t.Fatalf("Join: %v", err)
	}
	th2, err := rtMod.Spawn(context.Background(), "load32", []uint64{I32(4 * 65536)}, WithImports(NewImports().Memory("env", "memory", mem)))
	if err != nil {
		t.Fatalf("Spawn2: %v", err)
	}
	res, err := th2.Join()
	if err != nil || uint32(res[0]) != 0x12345678 {
		t.Fatalf("Join2 load32(4*65536) = %v, %v; want 0x12345678", res, err)
	}
}
