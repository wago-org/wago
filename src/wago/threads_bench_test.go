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
	"sync"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildThreadsFutexModule builds a shared-memory Wasm module exporting:
//   - atomic_inc(addr i32) -> i32  (i32.atomic.rmw.add addr 1)
//   - wait32(addr i32, expected i32, timeout i64) -> i32
//   - notify(addr i32, count i32) -> i32
func buildThreadsFutexModule(minPages, maxPages uint32) []byte {
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32, wasm.I64}, []wasm.ValType{wasm.I32}),
		wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}),
	))
	// Import env.memory shared min..max
	memImp := append(wasmtest.Name("env"), wasmtest.Name("memory")...)
	memImp = append(memImp, 0x02, 0x03) // kind=memory, flags=shared|hasMax
	memImp = append(memImp, wasmtest.ULEB(minPages)...)
	memImp = append(memImp, wasmtest.ULEB(maxPages)...)
	importSec := wasmtest.Section(2, wasmtest.Vec(memImp))

	funcSec := wasmtest.Section(3, wasmtest.Vec(
		wasmtest.ULEB(0), // atomic_inc
		wasmtest.ULEB(1), // wait32
		wasmtest.ULEB(2), // notify
	))
	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("atomic_inc", 0, 0),
		wasmtest.ExportEntry("wait32", 0, 1),
		wasmtest.ExportEntry("notify", 0, 2),
	))

	// fn 0: i32.atomic.rmw.add align=2 offset=0
	incBody := []byte{
		0x00,
		0x20, 0x00, // local.get 0 (addr)
		0x41, 0x01, // i32.const 1
		0xfe, 0x1e, 0x02, 0x00, // i32.atomic.rmw.add align=2 offset=0
		0x0b,
	}
	// fn 1: memory.atomic.wait32 align=2 offset=0
	waitBody := []byte{
		0x00,
		0x20, 0x00, // addr
		0x20, 0x01, // expected
		0x20, 0x02, // timeout
		0xfe, 0x01, 0x02, 0x00, // memory.atomic.wait32 align=2 offset=0
		0x0b,
	}
	// fn 2: memory.atomic.notify align=2 offset=0
	notifyBody := []byte{
		0x00,
		0x20, 0x00, // addr
		0x20, 0x01, // count
		0xfe, 0x00, 0x02, 0x00, // memory.atomic.notify align=2 offset=0
		0x0b,
	}
	wrap := func(b []byte) []byte { return append(wasmtest.ULEB(uint32(len(b))), b...) }
	codeSec := wasmtest.Section(10, wasmtest.Vec(wrap(incBody), wrap(waitBody), wrap(notifyBody)))
	return wasmtest.Module(typeSec, importSec, funcSec, exportSec, codeSec)
}

func BenchmarkThreadsWaitNotifyPingPong(b *testing.B) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		b.Skip("threads not supported on this platform")
	}
	cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3 | CoreFeatureThreads).WithBoundsChecks(BoundsChecksExplicit)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()
	mod, err := rt.Compile(buildThreadsFutexModule(1, 4))
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	mem, err := NewSharedMemory(1, 4)
	if err != nil {
		b.Fatal(err)
	}
	defer mem.Close()
	imps := NewImports().Memory("env", "memory", mem)
	inWait, err := rt.Instantiate(context.Background(), mod, WithImports(imps))
	if err != nil {
		b.Fatal(err)
	}
	defer inWait.Close()
	inNotify, err := rt.Instantiate(context.Background(), mod, WithImports(imps))
	if err != nil {
		b.Fatal(err)
	}
	defer inNotify.Close()

	// Benchmark non-blocking wait (not-equal fast path) + empty notify.
	binary.LittleEndian.PutUint32(mem.UnsafeBytes()[0:4], 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := inWait.Invoke("wait32", I32(0), I32(0), I64(0)); err != nil {
			b.Fatal(err)
		}
		if _, err := inNotify.Invoke("notify", I32(0), I32(1)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkThreadsBlockingWaitNotify(b *testing.B) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		b.Skip("threads not supported on this platform")
	}
	cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3 | CoreFeatureThreads).WithBoundsChecks(BoundsChecksExplicit)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()
	mod, err := rt.Compile(buildThreadsFutexModule(1, 4))
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	mem, err := NewSharedMemory(1, 4)
	if err != nil {
		b.Fatal(err)
	}
	defer mem.Close()
	imps := NewImports().Memory("env", "memory", mem)
	inWait, err := rt.Instantiate(context.Background(), mod, WithImports(imps))
	if err != nil {
		b.Fatal(err)
	}
	defer inWait.Close()
	inNotify, err := rt.Instantiate(context.Background(), mod, WithImports(imps))
	if err != nil {
		b.Fatal(err)
	}
	defer inNotify.Close()

	// Alternating blocking wait32 + notify across 2 goroutines.
	ready := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-ready:
				for {
					out, err := inNotify.Invoke("notify", I32(0), I32(1))
					if err != nil {
						return
					}
					if AsI32(out[0]) == 1 {
						break
					}
				}
				done <- struct{}{}
			}
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ready <- struct{}{}
		if _, err := inWait.Invoke("wait32", I32(0), I32(0), I64(-1)); err != nil {
			b.Fatal(err)
		}
		<-done
	}
	b.StopTimer()
	close(stop)
	wg.Wait()
}

func TestThreadsDefaultEnabledAndGreenThreadFleet(t *testing.T) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		t.Skip("threads not supported on this platform")
	}
	// Default NewRuntime() MUST enable Threads out of the box while keeping
	// guard-page bounds checks intact for non-threaded modules!
	rt := NewRuntime()
	defer rt.Close()
	if !rt.cfg.CoreFeatures().IsEnabled(CoreFeatureThreads) {
		t.Fatalf("expected CoreFeatureThreads enabled by default")
	}
	if GuardPageSupported() && rt.cfg.BoundsChecks() != BoundsChecksSignalsBased {
		t.Fatalf("expected default BoundsChecksSignalsBased preserved, got %v", rt.cfg.BoundsChecks())
	}

	mod, err := rt.Compile(buildThreadsFutexModule(1, 4))
	if err != nil {
		t.Fatalf("default runtime compile threaded module: %v", err)
	}
	defer mod.Close()

	mem, err := NewSharedMemory(1, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	// Spawn 128 lightweight green Wasm threads concurrently sharing mem!
	const workers = 128
	threads := make([]*Thread, workers)
	for i := 0; i < workers; i++ {
		imps := NewImports().Memory("env", "memory", mem)
		th, err := mod.Spawn(context.Background(), "atomic_inc", []uint64{I32(0)}, WithImports(imps))
		if err != nil {
			t.Fatalf("Spawn worker %d: %v", i, err)
		}
		threads[i] = th
	}
	for i, th := range threads {
		if _, err := th.Join(); err != nil {
			t.Fatalf("Join worker %d: %v", i, err)
		}
	}
	got := binary.LittleEndian.Uint32(mem.UnsafeBytes()[0:4])
	if got != workers {
		t.Fatalf("shared atomic counter = %d, want %d", got, workers)
	}
	t.Logf("PASS: default runtime spawned %d concurrent green Wasm threads -> atomic counter = %d", workers, got)
}
