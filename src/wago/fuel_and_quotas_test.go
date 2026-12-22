// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildFuelTestModule exports:
//   - loop_n(n i32) -> i32  (loops n times, returns n)
//   - trap_unreachable()    (executes unreachable directly)
//   - grow_mem(pages i32) -> i32
func buildFuelTestModule() []byte {
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
		wasmtest.FuncType(nil, nil),
	))
	funcSec := wasmtest.Section(3, wasmtest.Vec(
		wasmtest.ULEB(0), // loop_n
		wasmtest.ULEB(1), // trap_unreachable
		wasmtest.ULEB(0), // grow_mem
	))
	memSec := wasmtest.Section(5, wasmtest.Vec([]byte{0x01, 0x01, 0x08})) // 1..8 pages
	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("loop_n", 0, 0),
		wasmtest.ExportEntry("trap_unreachable", 0, 1),
		wasmtest.ExportEntry("grow_mem", 0, 2),
	))

	// fn 0: loop_n(n): i=0; loop { i++; br_if 0 (i < n) }; return i
	loopBody := []byte{
		0x01, 0x01, 0x7f, // 1 local i32 (local 1 = i)
		0x03, 0x40, // loop
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01, // i = i + 1
		0x20, 0x00, 0x48, 0x0d, 0x00, // br_if 0 (i < n)
		0x0b,       // end loop
		0x20, 0x01, // return i
		0x0b,
	}
	trapBody := []byte{0x00, 0x00, 0x0b}                   // unreachable
	growBody := []byte{0x00, 0x20, 0x00, 0x40, 0x00, 0x0b} // memory.grow

	wrap := func(b []byte) []byte { return append(wasmtest.ULEB(uint32(len(b))), b...) }
	codeSec := wasmtest.Section(10, wasmtest.Vec(wrap(loopBody), wrap(trapBody), wrap(growBody)))
	return wasmtest.Module(typeSec, funcSec, memSec, exportSec, codeSec)
}

func TestDeterministicFuelMetering(t *testing.T) {
	cfg := NewRuntimeConfig().WithFuelMetering(true)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	mod, err := rt.Compile(buildFuelTestModule())
	if err != nil {
		t.Fatalf("compile with fuel: %v", err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer inst.Close()

	// Exact fuel: 1 (entry) + 10 (loop iterations) = 11 units -> succeeds with 0 remaining!
	if err := inst.SetFuel(11); err != nil {
		t.Fatalf("SetFuel: %v", err)
	}
	out, err := inst.Invoke("loop_n", I32(10))
	if err != nil {
		t.Fatalf("loop_n(10) with 11 fuel failed: %v", err)
	}
	if AsI32(out[0]) != 10 {
		t.Fatalf("loop_n(10) = %d, want 10", AsI32(out[0]))
	}
	rem, ok := inst.RemainingFuel()
	if !ok || rem != 0 {
		t.Fatalf("RemainingFuel = (%d, %v), want (0, true)", rem, ok)
	}

	// 1 unit short (10 fuel for 11 needed) -> MUST return ErrOutOfFuel!
	if err := inst.SetFuel(10); err != nil {
		t.Fatal(err)
	}
	_, err = inst.Invoke("loop_n", I32(10))
	if !errors.Is(err, ErrOutOfFuel) {
		t.Fatalf("loop_n(10) with 10 fuel err = %v, want ErrOutOfFuel", err)
	}
	rem, _ = inst.RemainingFuel()
	if rem != 0 {
		t.Fatalf("RemainingFuel after ErrOutOfFuel = %d, want 0", rem)
	}

	// Refueling via AddFuel resumes normal execution!
	newBal, err := inst.AddFuel(100)
	if err != nil || newBal != 100 {
		t.Fatalf("AddFuel(100) = (%d, %v), want (100, nil)", newBal, err)
	}
	if out, err := inst.Invoke("loop_n", I32(5)); err != nil || AsI32(out[0]) != 5 {
		t.Fatalf("post-refuel loop_n(5) = %v, %v", out, err)
	}
	rem, _ = inst.RemainingFuel()
	if rem != 94 { // 100 - (1 entry + 5 loop) = 94
		t.Fatalf("RemainingFuel = %d, want 94", rem)
	}

	// Genuine guest unreachable with remaining fuel > 0 MUST NOT be misclassified as ErrOutOfFuel!
	_, err = inst.Invoke("trap_unreachable")
	if errors.Is(err, ErrOutOfFuel) {
		t.Fatalf("guest unreachable misclassified as ErrOutOfFuel: %v", err)
	}
	var trapErr *TrapError
	if !errors.As(err, &trapErr) || trapErr.Code != TrapUnreachable {
		t.Fatalf("guest unreachable err = %v, want TrapUnreachable", err)
	}
}

func TestAggregateMemoryAccountingAcrossInstancesAndGrow(t *testing.T) {
	cfg := NewRuntimeConfig().WithMaxAggregateMemoryBytes(2 << 20) // 2 MiB runtime cap
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	mod, err := rt.Compile(buildFuelTestModule())
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	in1, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	in2, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}

	// Materialize both instances by invoking a call.
	_, _ = in1.Invoke("loop_n", I32(1))
	_, _ = in2.Invoke("loop_n", I32(1))

	st := rt.AggregateMemoryStats()
	if st.LiveInstances != 2 || st.LinearMemoryBytes != 2*65536 || st.LimitBytes != 2<<20 {
		t.Fatalf("initial AggregateMemoryStats = %+v", st)
	}

	// Dynamically grow in1 by 3 pages -> aggregate memory increases by 192 KiB!
	if out, err := in1.Invoke("grow_mem", I32(3)); err != nil || AsI32(out[0]) != 1 {
		t.Fatalf("grow_mem(3) = %v, %v", out, err)
	}
	st2 := rt.AggregateMemoryStats()
	if st2.LinearMemoryBytes != 5*65536 {
		t.Fatalf("post-grow LinearMemoryBytes = %d, want %d", st2.LinearMemoryBytes, 5*65536)
	}

	// Closing in1 drops aggregate memory back down to in2's 1 page (64 KiB).
	_ = in1.Close()
	st3 := rt.AggregateMemoryStats()
	if st3.LiveInstances != 1 || st3.LinearMemoryBytes != 65536 {
		t.Fatalf("post-close AggregateMemoryStats = %+v", st3)
	}
	_ = in2.Close()
}

func TestFuelInstrumentationPreservesSIMDWithLoopByte(t *testing.T) {
	// v128.const with 0x03 (loop opcode byte!) inside its 16-byte immediate,
	// followed by i32x4.extract_lane 0 -> must return 0x03030303 without corrupting bytecode.
	typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
	exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("simd_val", 0, 0)))
	body := []byte{
		0x00,       // 0 locals
		0xfd, 0x0c, // v128.const
		0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03,
		0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03,
		0xfd, 0x1b, 0x00, // i32x4.extract_lane 0
		0x0b,
	}
	codeSec := wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...)))
	raw := wasmtest.Module(typeSec, funcSec, exportSec, codeSec)

	cfg := NewRuntimeConfig().WithFuelMetering(true)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()
	mod, err := rt.Compile(raw)
	if err != nil {
		t.Fatalf("compile SIMD with fuel: %v", err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	out, rem, err := inst.RunWithFuel(10, "simd_val")
	if err != nil {
		t.Fatalf("RunWithFuel(simd_val): %v", err)
	}
	if AsI32(out[0]) != 0x03030303 || rem != 9 {
		t.Fatalf("simd_val = (%#x, rem=%d), want (0x03030303, 9)", AsI32(out[0]), rem)
	}
}

func TestAggregateMemoryStatsConcurrentCloseRace(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildFuelTestModule())
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = rt.AggregateMemoryStats()
			}
		}
	}()
	for i := 0; i < 16; i++ {
		inst, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = inst.Invoke("loop_n", I32(1))
		_ = inst.Close()
	}
	close(stop)
	wg.Wait()
}

func BenchmarkFuelSetAndInvoke(b *testing.B) {
	cfg := NewRuntimeConfig().WithFuelMetering(true)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()
	mod, err := rt.Compile(buildFuelTestModule())
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := inst.SetFuel(1000); err != nil {
			b.Fatal(err)
		}
		if _, err := inst.Invoke("loop_n", I32(100)); err != nil {
			b.Fatal(err)
		}
		_, _ = inst.RemainingFuel()
	}
}

func BenchmarkFuelInstrument(b *testing.B) {
	raw := buildFuelTestModule()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := instrumentWasmFuel(raw); err != nil {
			b.Fatal(err)
		}
	}
}
