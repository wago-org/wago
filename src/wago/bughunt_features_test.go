// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// ============================================================================
// 1. [THREADS-1,2] & [WAGO-LINK-5,9] / [WAGO4-12]: memory_wait.go & memory.go
// ============================================================================

func TestBugHuntFeaturesMemoryWaitPendingAndMapCleanup(t *testing.T) {
	mem, err := NewSharedMemory(1, 2)
	if err != nil {
		t.Fatalf("NewSharedMemory: %v", err)
	}
	defer mem.Close()

	s := mem.state.Load()
	if s == nil {
		t.Fatal("expected non-nil memoryState")
	}

	// Stress concurrent waits and notifies across distinct shards so that an
	// exiting waiter on shard A can never clear SharedNotifyPending while a
	// waiter on shard B is still active.
	const numWaiters = 16
	var wg sync.WaitGroup
	started := make(chan int, numWaiters)
	errCh := make(chan error, numWaiters)
	for i := 0; i < numWaiters; i++ {
		off := uint64(i * 4) // distinct shards
		wg.Add(1)
		go func(idx int, offset uint64) {
			defer wg.Done()
			started <- idx
			res, werr := mem.wait32(context.Background(), nil, offset, 0, int64(2*time.Second))
			if werr != nil {
				errCh <- werr
				return
			}
			if res != memoryWaitNotified {
				errCh <- errors.New("waiter timed out or mismatched instead of being notified")
			}
		}(i, off)
	}
	for i := 0; i < numWaiters; i++ {
		<-started
	}

	// Also churn rapid mismatch/timeout waits on another shard while real waiters
	// are parked; SharedNotifyPending must stay 1 until all waiters drain.
	var churnWG sync.WaitGroup
	stopChurn := make(chan struct{})
	churnWG.Add(1)
	go func() {
		defer churnWG.Done()
		for {
			select {
			case <-stopChurn:
				return
			default:
				_, _ = mem.wait32(context.Background(), nil, 256, 1, 0)
			}
		}
	}()

	// Wait until all 16 waiters are parked, then notify each one.
	deadline := time.Now().Add(2 * time.Second)
	for {
		wt := s.waiters.Load()
		if wt != nil && wt.active.Load() >= numWaiters {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for waiters to park")
		}
		time.Sleep(time.Millisecond)
	}

	if atomicNotifyPendingForImage && s.jm.Load().SharedNotifyPending() == 0 {
		t.Fatal("SharedNotifyPending cleared to 0 while waiters were active")
	}

	for i := 0; i < numWaiters; i++ {
		off := uint64(i * 4)
		for {
			n, nerr := mem.notify(off, 1)
			if nerr != nil {
				t.Fatalf("notify(%d): %v", off, nerr)
			}
			if n == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	close(stopChurn)
	churnWG.Wait()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("waiter error: %v", err)
	}

	// Verify empty shard.byOffset entries were deleted (no map leak).
	wt := s.waiters.Load()
	for i := range wt.shards {
		wt.shards[i].mu.Lock()
		n := len(wt.shards[i].byOffset)
		wt.shards[i].mu.Unlock()
		if n != 0 {
			t.Fatalf("shard %d leaked %d empty byOffset entries", i, n)
		}
	}
	if atomicNotifyPendingForImage && s.jm.Load().SharedNotifyPending() != 0 {
		t.Fatalf("SharedNotifyPending = %d after all waiters drained, want 0", s.jm.Load().SharedNotifyPending())
	}
}

func TestBugHuntFeaturesMemoryValidateLimitsAndMaxOverflow(t *testing.T) {
	// 1. Failed validateLimits must not poison NewSharedMemory's sharedness.
	mem, err := NewSharedMemory(1, 2)
	if err != nil {
		t.Fatalf("NewSharedMemory: %v", err)
	}
	defer mem.Close()

	// Attempt an unshared import that fails min-pages check (min=5 > actualMin=1).
	if err := mem.validateLimits(5, 10, true, false, false, 16); err == nil {
		t.Fatal("expected validateLimits failure for min=5 > 1")
	}
	// Attempt an unshared import that fails addr64 check.
	if err := mem.validateLimits(1, 2, true, true, false, 16); err == nil {
		t.Fatal("expected validateLimits failure for addr64 mismatch")
	}
	// A subsequent valid shared import MUST still succeed!
	if err := mem.validateLimits(1, 2, true, false, true, 16); err != nil {
		t.Fatalf("valid shared import rejected after failed unshared validation: %v", err)
	}

	// 2. setDeclaredLimits(^uint64(0), true) must not overflow maximum+1 to 0.
	st := &memoryState{}
	st.set(memoryStateAddr64, true)
	st.setDeclaredLimits(^uint64(0), true)
	gotMax, hasMax := st.declaredLimits()
	if !hasMax || gotMax != ^uint64(0) {
		t.Fatalf("declaredLimits() = (%#x, %v), want (^uint64(0), true)", gotMax, hasMax)
	}

	// 3. Concurrent Memory.PageSize() racing with Close() under -race.
	m2, err := NewMemoryWithPageSize(64, 128, 1)
	if err != nil {
		t.Fatalf("NewMemoryWithPageSize: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			ps := m2.PageSize()
			if ps != 1 && ps != 65536 {
				t.Errorf("unexpected PageSize %d", ps)
				return
			}
		}
	}()
	_ = m2.Close()
	wg.Wait()
}

// ============================================================================
// 2. [DIRTY-1]: Host writes while hardware dirty-page tracking is enabled
// ============================================================================

func TestBugHuntFeaturesDirtyTrackingHostWrite(t *testing.T) {
	if !GuardPageSupported() {
		t.Skip("guard-page bounds mode not supported on this platform")
	}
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
	defer inst.Close()

	baseSnap, err := inst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer baseSnap.Close()

	if err := inst.EnableDirtyTracking(); err != nil {
		t.Fatalf("EnableDirtyTracking: %v", err)
	}
	defer inst.DisableDirtyTracking()

	// Host writes onto PROT_READ pages must not SIGSEGV!
	if !inst.WriteUint32Le(64, 0x13572468) {
		t.Fatal("WriteUint32Le failed")
	}
	if !inst.Write(4096+16, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatal("Write failed")
	}
	if v, ok := inst.ReadUint32Le(64); !ok || v != 0x13572468 {
		t.Fatalf("ReadUint32Le(64) = (%#x, %v), want (0x13572468, true)", v, ok)
	}
	delta, err := baseSnap.Diff(inst)
	if err != nil {
		t.Fatalf("Diff after host write: %v", err)
	}
	if delta.Stats().DirtyPageCount < 2 {
		t.Fatalf("DirtyPageCount = %d, want >= 2", delta.Stats().DirtyPageCount)
	}
}

// ============================================================================
// 3. [SNAPSHOT-1], [DYN2-2,3], [DYN3-10], [WAGO-2], [WAGO4-2,10,11,14]
// ============================================================================

func TestBugHuntFeaturesSnapshotMalformedBoundsAndShortReads(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(1))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	seal := func(payload []byte) []byte {
		out := append([]byte(nil), payload...)
		var sum [4]byte
		binary.LittleEndian.PutUint32(sum[:], crc32.ChecksumIEEE(payload))
		return append(out, sum[:]...)
	}

	// Huge memCount in delta must fail cleanly (no OOM).
	var d1 bytes.Buffer
	d1.Write(deltaBinaryMagic[:])
	_ = binary.Write(&d1, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&d1, binary.LittleEndian, uint32(0x7fffffff))
	if _, err := UnmarshalSnapshotDelta(seal(d1.Bytes())); err == nil {
		t.Fatal("expected error for huge delta memCount")
	}

	// Huge pageCount in delta must fail cleanly (no OOM).
	var d2 bytes.Buffer
	d2.Write(deltaBinaryMagic[:])
	_ = binary.Write(&d2, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&d2, binary.LittleEndian, uint32(1))          // memCount
	_ = binary.Write(&d2, binary.LittleEndian, uint32(65536))      // curBytes
	_ = binary.Write(&d2, binary.LittleEndian, uint32(1))          // maxPages
	_ = binary.Write(&d2, binary.LittleEndian, uint32(4096))       // pageSize
	_ = binary.Write(&d2, binary.LittleEndian, uint32(0x7fffffff)) // pageCount
	if _, err := UnmarshalSnapshotDelta(seal(d2.Bytes())); err == nil {
		t.Fatal("expected error for huge delta pageCount")
	}

	// Truncated delta page payload must fail (no silent short r.Read).
	var d3 bytes.Buffer
	d3.Write(deltaBinaryMagic[:])
	_ = binary.Write(&d3, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&d3, binary.LittleEndian, uint32(1))     // memCount
	_ = binary.Write(&d3, binary.LittleEndian, uint32(65536)) // curBytes
	_ = binary.Write(&d3, binary.LittleEndian, uint32(1))     // maxPages
	_ = binary.Write(&d3, binary.LittleEndian, uint32(4096))  // pageSize
	_ = binary.Write(&d3, binary.LittleEndian, uint32(1))     // pageCount
	_ = binary.Write(&d3, binary.LittleEndian, uint32(0))     // off
	_ = binary.Write(&d3, binary.LittleEndian, uint32(100))   // plen=100, only 2 bytes follow
	d3.Write([]byte{1, 2})
	if _, err := UnmarshalSnapshotDelta(seal(d3.Bytes())); err == nil {
		t.Fatal("expected error for truncated delta page data")
	}

	// Snapshot with stride==0 table must fail cleanly in UnmarshalSnapshot.
	var s1 bytes.Buffer
	s1.Write(snapshotBinaryMagic[:])
	_ = binary.Write(&s1, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&s1, binary.LittleEndian, uint32(1))     // memCount
	_ = binary.Write(&s1, binary.LittleEndian, uint32(65536)) // curBytes
	_ = binary.Write(&s1, binary.LittleEndian, uint32(1))     // maxPages
	_ = binary.Write(&s1, binary.LittleEndian, uint32(0))     // chunkCount
	_ = binary.Write(&s1, binary.LittleEndian, uint32(0))     // globals
	_ = binary.Write(&s1, binary.LittleEndian, uint32(1))     // 1 table
	_ = binary.Write(&s1, binary.LittleEndian, uint32(0))     // index
	_ = binary.Write(&s1, binary.LittleEndian, uint32(1))     // size
	_ = binary.Write(&s1, binary.LittleEndian, uint32(0))     // stride = 0!
	s1.WriteByte(0)
	_ = binary.Write(&s1, binary.LittleEndian, uint32(0))
	if _, err := UnmarshalSnapshot(mod, seal(s1.Bytes())); err == nil {
		t.Fatal("expected error for stride==0 table in UnmarshalSnapshot")
	}

	// Direct Restore with stride==0 must return error instead of div-by-zero panic.
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	snap, err := inst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	snap.tables = []snapshotTable{{index: 0, size: 1, stride: 0, isFunc: true}}
	if err := inst.Restore(snap); err == nil {
		t.Fatal("expected error restoring table with stride==0")
	}
}

func TestBugHuntFeaturesSnapshotFuncRefGlobalAndPassiveElem(t *testing.T) {
	// Module with:
	// - func 0: f10() -> 10
	// - func 1: f20() -> 20
	// - global 0: (mut funcref) = ref.func 0
	// - table 0: 2 funcref
	// - elem 0: passive funcref [func 0, func 1]
	// - exports:
	//   - set_g_f20(): global.set 0 (ref.func 1)
	//   - call_g() -> i32: table.set 0 (0, global.get 0); call_indirect 0 (0)
	//   - init_from_elem(): table.init 0 0 (dst=0, src=0, len=2)
	//   - drop_elem(): elem.drop 0
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}), // type 0: () -> i32
		wasmtest.FuncType(nil, nil),                      // type 1: () -> ()
	))
	funcSec := wasmtest.Section(3, wasmtest.Vec(
		wasmtest.ULEB(0), // func 0: f10
		wasmtest.ULEB(0), // func 1: f20
		wasmtest.ULEB(1), // func 2: set_g_f20
		wasmtest.ULEB(0), // func 3: call_g
		wasmtest.ULEB(1), // func 4: init_from_elem
		wasmtest.ULEB(1), // func 5: drop_elem
	))
	tableSec := wasmtest.Section(4, wasmtest.Vec([]byte{0x70, 0x00, 0x02})) // funcref, min 2
	// global 0: funcref (0x70), mut (0x01), ref.func 0 (0xd2 0x00), end (0x0b)
	globalSec := wasmtest.Section(6, wasmtest.Vec([]byte{0x70, 0x01, 0xd2, 0x00, 0x0b}))
	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("set_g_f20", 0, 2),
		wasmtest.ExportEntry("call_g", 0, 3),
		wasmtest.ExportEntry("init_from_elem", 0, 4),
		wasmtest.ExportEntry("drop_elem", 0, 5),
	))
	// elem 0: passive (0x01), elemkind 0x00 (funcref), vec(func 0, func 1)
	elemSec := wasmtest.Section(9, wasmtest.Vec([]byte{0x01, 0x00, 0x02, 0x00, 0x01}))
	codeSec := wasmtest.Section(10, wasmtest.Vec(
		wasmtest.Code([]byte{0x41, 10, 0x0b}),                                                         // f10
		wasmtest.Code([]byte{0x41, 20, 0x0b}),                                                         // f20
		wasmtest.Code([]byte{0xd2, 0x01, 0x24, 0x00, 0x0b}),                                           // set_g_f20
		wasmtest.Code([]byte{0x41, 0x00, 0x23, 0x00, 0x26, 0x00, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b}), // call_g
		wasmtest.Code([]byte{0x41, 0x00, 0x41, 0x00, 0x41, 0x02, 0xfc, 12, 0x00, 0x00, 0x0b}),         // init_from_elem
		wasmtest.Code([]byte{0xfc, 13, 0x00, 0x0b}),                                                   // drop_elem
	))
	wasmBytes := wasmtest.Module(typeSec, funcSec, tableSec, globalSec, exportSec, elemSec, codeSec)

	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer mod.Close()

	orig, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if _, err := orig.Invoke("set_g_f20"); err != nil {
		t.Fatalf("set_g_f20: %v", err)
	}
	// Snapshot with g0 = f20 and passive elem 0 STILL ALIVE.
	snapAlive, err := orig.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot(alive): %v", err)
	}
	defer snapAlive.Close()

	// Drop passive elem 0, verify table.init now traps, and take delta + snapshot.
	if _, err := orig.Invoke("drop_elem"); err != nil {
		t.Fatalf("drop_elem: %v", err)
	}
	if _, err := orig.Invoke("init_from_elem"); err == nil {
		t.Fatal("expected table.init trap after elem.drop")
	}
	deltaDropped, err := snapAlive.Diff(orig)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	snapDropped, err := snapAlive.WithDelta(deltaDropped)
	if err != nil {
		t.Fatalf("WithDelta: %v", err)
	}
	defer snapDropped.Close()

	// Restore orig back to snapAlive -> passive elem 0 must be usable again!
	if err := orig.Restore(snapAlive); err != nil {
		t.Fatalf("Restore(snapAlive): %v", err)
	}
	if _, err := orig.Invoke("init_from_elem"); err != nil {
		t.Fatalf("table.init after Restore(snapAlive) failed: %v", err)
	}

	// Freeze snapAlive, close orig completely (invalidating orig's off-heap
	// funcRefDescs!), thaw, and Fork -> funcref global MUST still call f20!
	frozen, err := snapAlive.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	if err := orig.Close(); err != nil {
		t.Fatalf("orig.Close: %v", err)
	}

	thawed, err := UnmarshalSnapshot(mod, frozen)
	if err != nil {
		t.Fatalf("UnmarshalSnapshot: %v", err)
	}
	defer thawed.Close()

	child, err := thawed.Fork(context.Background())
	if err != nil {
		t.Fatalf("thawed.Fork: %v", err)
	}
	defer child.Close()

	out, err := child.Invoke("call_g")
	if err != nil || len(out) != 1 || AsI32(out[0]) != 20 {
		t.Fatalf("call_g on thawed fork = (%v, %v), want 20", out, err)
	}
	// Diff on a thawed snapshot must also succeed (executionView compatibility).
	if _, err := thawed.Diff(child); err != nil {
		t.Fatalf("thawed.Diff(child): %v", err)
	}
	// Fork from snapDropped (elem dropped via Diff+WithDelta) -> table.init must trap!
	droppedChild, err := snapDropped.Fork(context.Background())
	if err != nil {
		t.Fatalf("snapDropped.Fork: %v", err)
	}
	defer droppedChild.Close()
	if _, err := droppedChild.Invoke("init_from_elem"); err == nil {
		t.Fatal("expected table.init trap on snapDropped fork")
	}
}

func TestBugHuntFeaturesSnapshotForkAdmissionPoolPanicAndWithDeltaImports(t *testing.T) {
	// 1. Fork must enforce Runtime WithInstanceLimits(maxInstances).
	cfg := NewRuntimeConfig().WithInstanceLimits(2, 0)
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(1))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	in1, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer in1.Close()

	snap, err := in1.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()

	in2, err := snap.Fork(context.Background())
	if err != nil {
		t.Fatalf("first Fork within limit=2 failed: %v", err)
	}
	defer in2.Close()

	// Third live instance must be rejected by Runtime admission!
	if in3, err := snap.Fork(context.Background()); err == nil {
		_ = in3.Close()
		t.Fatal("expected Fork to fail when Runtime maxInstances=2 is reached")
	}

	// 2. SnapshotPool.Run must release instance on callback panic (no leak!).
	_ = in2.Close()
	pool := NewSnapshotPool(snap, 1)
	defer pool.Close()

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from SnapshotPool.Run")
			}
		}()
		_ = pool.Run(context.Background(), func(in *Instance) error {
			panic("boom")
		})
	}()
	// Because the panicked instance was released back to the pool, we can still
	// Run again without exceeding maxInstances=2!
	if err := pool.Run(context.Background(), func(in *Instance) error {
		_, err := in.Invoke("get_g0")
		return err
	}); err != nil {
		t.Fatalf("SnapshotPool.Run after panic failed (instance leaked): %v", err)
	}

	// 3. WithDelta must preserve rawImports from a thawed snapshot.
	imp := NewImports()
	imp.HostFunc("env", "ping", func(hc HostCall) { hc.ResultSlots()[0] = I32(77) })
	impEntry := append(append(wasmtest.Name("env"), wasmtest.Name("ping")...), 0x00, 0x00)
	impModBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(2, wasmtest.Vec(impEntry)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x01})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("call_ping", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x10, 0x00, 0x0b}))),
	)
	rt2 := NewRuntime()
	defer rt2.Close()
	impMod, err := rt2.Compile(impModBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer impMod.Close()
	impInst, err := rt2.Instantiate(context.Background(), impMod, WithImports(imp))
	if err != nil {
		t.Fatal(err)
	}
	defer impInst.Close()
	s0, err := impInst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer s0.Close()
	blob, err := s0.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	thawed, err := UnmarshalSnapshot(impMod, blob, WithImports(imp))
	if err != nil {
		t.Fatal(err)
	}
	defer thawed.Close()
	d, err := thawed.Diff(impInst)
	if err != nil {
		t.Fatal(err)
	}
	layered, err := thawed.WithDelta(d)
	if err != nil {
		t.Fatal(err)
	}
	defer layered.Close()
	child, err := layered.Fork(context.Background())
	if err != nil {
		t.Fatalf("layered.Fork lost rawImports: %v", err)
	}
	defer child.Close()
	out, err := child.Invoke("call_ping")
	if err != nil || len(out) != 1 || AsI32(out[0]) != 77 {
		t.Fatalf("call_ping = (%v, %v), want 77", out, err)
	}
}

// ============================================================================
// 4. [SNAPSHOT-2] / [WAGO-PREP-7] / [DYN3-4,5]: preinit.go
// ============================================================================

func TestBugHuntFeaturesPreinitCustomPageSizeAndPassiveData(t *testing.T) {
	// 1. Custom 1-byte page-size memory (flags=0x09, min=64, max=128, log2=0).
	customPageMod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, nil),
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x09, 64, 0x80, 0x01, 0x00})), // hasMax|hasPageSize, min=64, max=128, log2=0
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("init", 0, 0),
			wasmtest.ExportEntry("read", 0, 1),
			wasmtest.ExportEntry("mem", 2, 0),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			// init: i32.store(offset=16, val=0x44332211)
			wasmtest.Code([]byte{0x41, 16, 0x41, 0x91, 0xc4, 0xcc, 0xa1, 0x04, 0x36, 0x02, 0x00, 0x0b}),
			// read: i32.load(offset=16)
			wasmtest.Code([]byte{0x41, 16, 0x28, 0x02, 0x00, 0x0b}),
		)),
	)
	preBytes, err := Preinit(customPageMod, "init")
	if err != nil {
		t.Fatalf("Preinit custom page size: %v", err)
	}
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(preBytes)
	if err != nil {
		t.Fatalf("compile preinit custom page size: %v", err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate preinit custom page size: %v", err)
	}
	defer inst.Close()
	if ps := inst.Memory().PageSize(); ps != 1 {
		t.Fatalf("PageSize() after Preinit = %d, want 1", ps)
	}
	out, err := inst.Invoke("read")
	if err != nil || len(out) != 1 || AsI32(out[0]) != 0x44332211 {
		t.Fatalf("read after Preinit = (%v, %v), want 0x44332211", out, err)
	}

	// 2. Module with DataCount(12) + active segment 0 + passive segment 1:
	// memory.init 1 must still work at index 1 after Preinit!
	dataCountMod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, nil),
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0), wasmtest.ULEB(1))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x01})),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("init", 0, 0),
			wasmtest.ExportEntry("copy_passive", 0, 1),
			wasmtest.ExportEntry("read_at_100", 0, 2),
		)),
		wasmtest.Section(12, wasmtest.ULEB(2)), // DataCount = 2
		wasmtest.Section(10, wasmtest.Vec(
			wasmtest.Code([]byte{0x41, 0x00, 0x41, 0x2a, 0x36, 0x02, 0x00, 0x0b}),                         // init: mem[0] = 42
			wasmtest.Code([]byte{0x41, 0xe4, 0x00, 0x41, 0x00, 0x41, 0x04, 0xfc, 0x08, 0x01, 0x00, 0x0b}), // memory.init seg=1, mem=0 -> dst=100, src=0, len=4
			wasmtest.Code([]byte{0x41, 0xe4, 0x00, 0x28, 0x02, 0x00, 0x0b}),                               // i32.load(100)
		)),
		wasmtest.Section(11, wasmtest.Vec(
			[]byte{0x00, 0x41, 0x08, 0x0b, 0x04, 1, 2, 3, 4}, // seg 0: active
			[]byte{0x01, 0x04, 0x78, 0x56, 0x34, 0x12},       // seg 1: passive = 0x12345678
		)),
	)
	preDC, err := Preinit(dataCountMod, "init")
	if err != nil {
		t.Fatalf("Preinit with DataCount + passive segment: %v", err)
	}
	modDC, err := rt.Compile(preDC)
	if err != nil {
		t.Fatalf("compile preinit DataCount module: %v", err)
	}
	defer modDC.Close()
	instDC, err := rt.Instantiate(context.Background(), modDC)
	if err != nil {
		t.Fatalf("instantiate preinit DataCount module: %v", err)
	}
	defer instDC.Close()
	if _, err := instDC.Invoke("copy_passive"); err != nil {
		t.Fatalf("copy_passive after Preinit: %v", err)
	}
	outDC, err := instDC.Invoke("read_at_100")
	if err != nil || len(outDC) != 1 || AsI32(outDC[0]) != 0x12345678 {
		t.Fatalf("read_at_100 = (%v, %v), want 0x12345678", outDC, err)
	}
}

// ============================================================================
// 5. [WAGO3-9]: codec.go custom page sizes & PageSizeLog2 >= 64 guard
// ============================================================================

func TestBugHuntFeaturesCodecCustomPageSize(t *testing.T) {
	c1 := &Compiled{
		HasMemory:       true,
		MemMinPages:     64,
		MemMaxPages:     128,
		MemHasMax:       true,
		MemHasPageSize:  true,
		MemPageSizeLog2: 0,
	}
	c2 := &Compiled{
		HasMemory:       true,
		MemMinPages:     64,
		MemMaxPages:     128,
		MemHasMax:       true,
		MemHasPageSize:  true,
		MemPageSizeLog2: 16,
	}
	b1, err := compiledMetadataBytes(c1, false)
	if err != nil {
		t.Fatalf("compiledMetadataBytes(c1): %v", err)
	}
	b2, err := compiledMetadataBytes(c2, false)
	if err != nil {
		t.Fatalf("compiledMetadataBytes(c2): %v", err)
	}
	if bytes.Equal(b1, b2) {
		t.Fatal("compiledMetadataBytes did not distinguish MemPageSizeLog2 0 vs 16")
	}

	// MemPageSizeLog2 >= 64 must return error instead of panicking.
	bad := &Compiled{
		HasMemory:       true,
		MemMinPages:     1,
		MemHasPageSize:  true,
		MemPageSizeLog2: 64,
	}
	if _, err := compiledMetadataBytes(bad, false); err == nil {
		t.Fatal("expected error for MemPageSizeLog2 == 64")
	}
}

// ============================================================================
// 6. [STACKSWITCH-1,2,3] / [DYN3-7,8,9]: stack_switching.go
// ============================================================================

func TestBugHuntFeaturesStackSwitchingFixes(t *testing.T) {
	// 1. Branching with extra operand stack values underneath + cont.bind order
	//    + cont.bind on started continuation + call_indirect signature mismatch.
	// Types:
	//   0: func (i32, i32, i32) -> (i32)  (worker3: returns a*100 + b*10 + c)
	//   1: cont 0                         (cont (i32, i32, i32) -> (i32))
	//   2: func (i32, i32) -> (i32)       (after binding 1 arg)
	//   3: cont 2                         (cont (i32, i32) -> (i32))
	//   4: func (i32) -> (i32)            (after binding 2 args)
	//   5: cont 4                         (cont (i32) -> (i32))
	//   6: func () -> (i32)               (test exports)
	//   7: func () -> (i32, i32)          (wrong sig for call_indirect)
	//   8: func () -> (i32, ref 3)        (block type for on $t)
	//   9: func (i32) -> (i32, i32)       (tag $t: suspend(i32) -> (i32, i32))
	typeSec := wasmtest.Section(1, []byte{
		10,
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 0
		0x5d, 0, // type 1: cont 0
		0x60, 2, 0x7f, 0x7f, 1, 0x7f, // type 2
		0x5d, 2, // type 3: cont 2
		0x60, 1, 0x7f, 1, 0x7f, // type 4
		0x5d, 4, // type 5: cont 4
		0x60, 0, 1, 0x7f, // type 6: () -> i32
		0x60, 0, 2, 0x7f, 0x7f, // type 7: () -> (i32, i32)
		0x60, 0, 2, 0x7f, 0x64, 3, // type 8: () -> (i32, ref 3)
		0x60, 1, 0x7f, 2, 0x7f, 0x7f, // type 9: tag (i32) -> (i32, i32)
	})
	// Funcs:
	//   0: worker3 (type 0)
	//   1: test_br_arity (type 6)
	//   2: test_bind_order (type 6)
	//   3: worker_suspend (type 4)
	//   4: test_bind_started (type 6)
	//   5: test_bad_indirect (type 6)
	funcSec := wasmtest.Section(3, []byte{6, 0, 6, 6, 4, 6, 6})
	tableSec := wasmtest.Section(4, []byte{1, 0x70, 0x00, 1}) // funcref table of size 1
	tagSec := wasmtest.Section(13, []byte{1, 0x00, 9})        // tag 0 = type 9
	expSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("test_br_arity", 0, 1),
		wasmtest.ExportEntry("test_bind_order", 0, 2),
		wasmtest.ExportEntry("test_bind_started", 0, 4),
		wasmtest.ExportEntry("test_bad_indirect", 0, 5),
	))
	// Elem 0: active table 0 offset 0 = [func 1 (type 6: ()->i32)]
	// Elem 1: declarative [func 0, func 3]
	elemSec := wasmtest.Section(9, []byte{
		2,
		0x00, 0x41, 0x00, 0x0b, 1, 1, // active: table[0] = func 1
		0x03, 0x00, 2, 0, 3, // declarative: func 0, func 3
	})

	// func 0: worker3(a, b, c) = a*100 + b*10 + c
	worker3Body := wasmtest.Code([]byte{
		0x20, 0, 0x41, 0xe4, 0x00, 0x6c, // a * 100
		0x20, 1, 0x41, 10, 0x6c, 0x6a, // + b * 10
		0x20, 2, 0x6a, // + c
		0x0b,
	})
	// func 1: test_br_arity() -> i32:
	//   i32.const 10
	//   (block (result i32) (i32.const 999) (i32.const 5) (br 0))
	//   i32.add  --> must equal 15 (not stack-corrupted by 10 or 999!)
	brArityBody := wasmtest.Code([]byte{
		0x41, 10,
		0x02, 0x7f, // block (result i32)
		0x41, 0xe7, 0x07, // 999 (extra value underneath!)
		0x41, 5,
		0x0c, 0, // br 0 -> must only carry top 1 value (5)
		0x0b,
		0x6a, // 10 + 5 = 15
		0x0b,
	})
	// func 2: test_bind_order() -> i32:
	//   k0 = cont.new 1 (ref.func 0)          ; expects (a, b, c)
	//   k1 = cont.bind 1 3 (i32.const 1, k0)  ; binds a=1
	//   k2 = cont.bind 3 5 (i32.const 2, k1)  ; binds b=2
	//   resume 5 (i32.const 3, k2)            ; passes c=3 -> 1*100 + 2*10 + 3 = 123
	bindOrderBody := wasmtest.Code([]byte{
		0x41, 3, // c = 3 (for resume)
		0x41, 2, // b = 2 (for 2nd cont.bind)
		0x41, 1, // a = 1 (for 1st cont.bind)
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0xe1, 1, 3, // cont.bind 1 -> 3 (binds 1)
		0xe1, 3, 5, // cont.bind 3 -> 5 (binds 2)
		0xe3, 5, 0, // resume 5 (0 handlers)
		0x0b,
	})
	// func 3: worker_suspend(init: i32) -> i32:
	//   (x, y) = suspend $t(init)
	//   return x*10 + y
	workerSuspBody := wasmtest.Code([]byte{
		0x20, 0, // init
		0xe2, 0, // suspend tag 0 -> pushes (x, y)
		0x21, 1, // local.set 1 = y
		0x41, 10, 0x6c, // x * 10
		0x20, 1, 0x6a, // + y
		0x0b,
	})
	workerSuspCode := append([]byte{1, 1, 0x7f}, workerSuspBody[2:]...) // 1 extra i32 local (skip length + 0-locals byte)
	workerSuspCode = append(wasmtest.ULEB(uint32(len(workerSuspCode))), workerSuspCode...)

	// func 4: test_bind_started() -> i32:
	//   k = cont.new 5 (ref.func 3)
	//   block $on (result i32 (ref 3))
	//     resume 5 (i32.const 7, k) (on 0 $on)
	//     return
	//   end
	//   ; stack: [7, k_susp : (ref 3)]
	//   local.set 0 (k_susp); drop 7
	//   k_bound = cont.bind 3 5 (i32.const 4, k_susp) ; binds x=4 onto STARTED cont!
	//   resume 5 (i32.const 9, k_bound)               ; passes y=9 -> 4*10 + 9 = 49
	bindStartedBody := []byte{
		1, 1, 0x63, 3, // 1 local of (ref null 3)
		0x02, 8, // block (type 8: () -> (i32, ref 3))
		0x41, 7,
		0xd2, 3,
		0xe0, 5,
		0xe3, 5, 1, 0x00, 0, 0, // resume 5 (on tag=0 label=0)
		0x0f,    // return
		0x0b,    // end block
		0x21, 0, // local.set 0 = k_susp
		0x1a,    // drop yielded 7
		0x41, 9, // y = 9
		0x41, 4, // x = 4 (bound!)
		0x20, 0, // k_susp
		0xe1, 3, 5, // cont.bind 3 -> 5
		0xe3, 5, 0, // resume 5 -> must receive (4, 9) and return 49!
		0x0b,
	}
	bindStartedCode := append(wasmtest.ULEB(uint32(len(bindStartedBody))), bindStartedBody...)

	// func 5: test_bad_indirect() -> i32:
	//   calls table[0] (which is ()->i32) using type 7 (()->(i32,i32)) -> must trap!
	badIndirectBody := wasmtest.Code([]byte{
		0x41, 0, // elemIdx = 0
		0x11, 7, 0, // call_indirect type=7 table=0
		0x1a, // drop one i32
		0x0b,
	})

	codeSec := wasmtest.Section(10, wasmtest.Vec(
		worker3Body,
		brArityBody,
		bindOrderBody,
		workerSuspCode,
		bindStartedCode,
		badIndirectBody,
	))
	wasmBytes := wasmtest.Module(typeSec, funcSec, tableSec, tagSec, expSec, elemSec, codeSec)

	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("compile stack switching module: %v", err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate stack switching module: %v", err)
	}

	if out, err := inst.Invoke("test_br_arity"); err != nil || len(out) != 1 || AsI32(out[0]) != 15 {
		t.Fatalf("test_br_arity = (%v, %v), want 15", out, err)
	}
	if out, err := inst.Invoke("test_bind_order"); err != nil || len(out) != 1 || AsI32(out[0]) != 123 {
		t.Fatalf("test_bind_order = (%v, %v), want 123 (a=1,b=2,c=3)", out, err)
	}
	if out, err := inst.Invoke("test_bind_started"); err != nil || len(out) != 1 || AsI32(out[0]) != 49 {
		t.Fatalf("test_bind_started = (%v, %v), want 49 (x=4,y=9)", out, err)
	}
	if _, err := inst.Invoke("test_bad_indirect"); err == nil || !strings.Contains(err.Error(), "indirect call type mismatch") {
		t.Fatalf("test_bad_indirect = %v, want indirect call type mismatch trap", err)
	}
	// Wrong argument count must return error.
	if _, err := inst.Invoke("test_br_arity", I32(1)); err == nil {
		t.Fatal("expected error when invoking stack-switching export with extra arg")
	}
	// Completed continuations must have been evicted from in.conts (no leak).
	inst.stackSwitching.contMu.Lock()
	remainingConts := len(inst.stackSwitching.conts)
	inst.stackSwitching.contMu.Unlock()
	if remainingConts != 0 {
		t.Fatalf("stackSwitchingInstance.conts leaked %d entries", remainingConts)
	}
	// Post-close invoke must return clean error (no nil-map panic).
	_ = inst.Close()
	if _, err := inst.Invoke("test_bind_order"); err == nil {
		t.Fatal("expected error invoking closed stack-switching instance")
	}
}

// ============================================================================
// 7. [FUEL-1,2] / [DYN2-4] / [DYN3-6] & [API-1]: fuel.go & aggregate_memory.go
// ============================================================================

func TestBugHuntFeaturesFuelConfigImmutabilityConcurrencyAndBytecode(t *testing.T) {
	// 1. RuntimeConfig immutability & nil receiver safety.
	base := NewRuntimeConfig()
	withFuel := base.WithFuelMetering(true)
	if base.FuelMetering() {
		t.Fatal("WithFuelMetering mutated base RuntimeConfig in-place")
	}
	if !withFuel.FuelMetering() {
		t.Fatal("WithFuelMetering(true) did not enable fuel metering on cloned config")
	}
	if (*RuntimeConfig)(nil).WithFuelMetering(true).FuelMetering() != true {
		t.Fatal("nil RuntimeConfig.WithFuelMetering(true) failed")
	}

	withAgg := base.WithMaxAggregateMemoryBytes(1 << 20)
	if base.instanceLimits != nil && base.instanceLimits.maxMemoryBytes != 0 {
		t.Fatal("WithMaxAggregateMemoryBytes mutated base RuntimeConfig in-place")
	}
	if withAgg.instanceLimits == nil || withAgg.instanceLimits.maxMemoryBytes != 1<<20 {
		t.Fatal("WithMaxAggregateMemoryBytes did not set limit on cloned config")
	}
	if (*RuntimeConfig)(nil).WithMaxAggregateMemoryBytes(4096).instanceLimits.maxMemoryBytes != 4096 {
		t.Fatal("nil RuntimeConfig.WithMaxAggregateMemoryBytes failed")
	}

	// 2. Module with Tag section (13), try_table (0x1f), existing "__wago_fuel"
	//    export, and a loop -> must instrument cleanly, maintain valid section
	//    ordering, avoid export collision, and exhaust fuel with ErrOutOfFuel!
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		wasmtest.FuncType(nil, nil),
		wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
	))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1), wasmtest.ULEB(0)))
	tagSec := wasmtest.Section(13, wasmtest.Vec([]byte{0x00, 0x00})) // tag 0: () -> ()
	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("spin", 0, 0),
		wasmtest.ExportEntry("__wago_fuel", 0, 1), // collides with default fuel export name!
	))
	// func 0 (spin): try_table (void) (catch 0 0) { loop { ... } }
	spinBody := wasmtest.Code([]byte{
		0x02, 0x40, // block
		0x1f, 0x40, 0x01, 0x00, 0x00, 0x00, // try_table (void) (catch tag=0 label=0)
		0x03, 0x40, // loop
		0x20, 0x00, // local.get 0
		0x45,       // i32.eqz
		0x0d, 0x02, // br_if 2 (exit outer block)
		0x20, 0x00, 0x41, 0x01, 0x6b, 0x21, 0x00, // n--
		0x0c, 0x00, // br 0 (loop)
		0x0b, // end loop
		0x0b, // end try_table
		0x0b, // end block
		0x20, 0x00,
		0x0b,
	})
	noopBody := wasmtest.Code([]byte{0x0b})
	codeSec := wasmtest.Section(10, wasmtest.Vec(spinBody, noopBody))
	wasmBytes := wasmtest.Module(typeSec, funcSec, tagSec, exportSec, codeSec)

	// Verify fuel instrumentation preserves valid Tag section ordering and
	// decodes+validates cleanly on all targets (even where EH execution is off).
	instBytes, err := instrumentWasmFuel(wasmBytes)
	if err != nil {
		t.Fatalf("instrumentWasmFuel(Tag+try_table+collision): %v", err)
	}
	decodedInst, err := wasm.DecodeModule(instBytes)
	if err != nil {
		t.Fatalf("DecodeModule(instrumented Tag+try_table): %v", err)
	}
	if err := wasm.ValidateModule(decodedInst); err != nil {
		t.Fatalf("ValidateModule(instrumented Tag+try_table): %v", err)
	}

	// If EH execution is unavailable on this target (e.g. darwin/amd64), execute
	// the fuel runtime tests against an equivalent non-EH loop + collision module.
	runWasm := wasmBytes
	if NewRuntimeConfig().WithCoreFeatures(CoreFeatureExceptionHandling).Validate() != nil {
		noEHSpinBody := wasmtest.Code([]byte{
			0x02, 0x40, // block
			0x03, 0x40, // loop
			0x20, 0x00, // local.get 0
			0x45,       // i32.eqz
			0x0d, 0x01, // br_if 1 (exit block)
			0x20, 0x00, 0x41, 0x01, 0x6b, 0x21, 0x00, // n--
			0x0c, 0x00, // br 0 (loop)
			0x0b, // end loop
			0x0b, // end block
			0x20, 0x00,
			0x0b,
		})
		runWasm = wasmtest.Module(typeSec, funcSec, exportSec, wasmtest.Section(10, wasmtest.Vec(noEHSpinBody, noopBody)))
	}

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithFuelMetering(true)))
	defer rt.Close()
	mod, err := rt.Compile(runWasm)
	if err != nil {
		t.Fatalf("compile fuel-metered loop+collision module: %v", err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer inst.Close()

	// Should succeed with plenty of fuel.
	if out, rem, err := inst.RunWithFuel(50, "spin", I32(5)); err != nil || len(out) != 1 || AsI32(out[0]) != 0 || rem >= 50 {
		t.Fatalf("RunWithFuel(50, 5) = (%v, rem=%d, err=%v)", out, rem, err)
	}
	// Should trap with ErrOutOfFuel when budget is too small.
	if _, _, err := inst.RunWithFuel(3, "spin", I32(100)); !errors.Is(err, ErrOutOfFuel) {
		t.Fatalf("RunWithFuel(3, 100) err = %v, want ErrOutOfFuel", err)
	}

	// 3. Truncated select t* (0x1c) must return error without panic.
	if _, err := instrumentFuncBody([]byte{0x00, 0x1c, 0x05, 0x7f}, 0); err == nil {
		t.Fatal("expected error on truncated select t*")
	}

	// 4. Custom-page-size memory import (flags & 0x08) + typed-ref global import
	//    in countImportedGlobals must parse cleanly.
	var impBuf bytes.Buffer
	fuelAppendULEB32(&impBuf, 2)
	// Import 0: memory with flags=0x09 (hasMax|hasPageSize), min=1, max=2, log2=0
	impBuf.Write([]byte{1, 'e', 1, 'm', 0x02, 0x09, 1, 2, 0})
	// Import 1: global with typed ref (0x63, 0x70 = ref null func), mut=0
	impBuf.Write([]byte{1, 'e', 1, 'g', 0x03, 0x63, 0x70, 0x00})
	if n, err := countImportedGlobals(impBuf.Bytes()); err != nil || n != 1 {
		t.Fatalf("countImportedGlobals = (%d, %v), want (1, nil)", n, err)
	}

	// 5. Concurrent SetFuel / AddFuel / RemainingFuel / Close under -race.
	inst2, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_ = inst2.SetFuel(100)
				_, _ = inst2.AddFuel(10)
				_, _ = inst2.RemainingFuel()
			}
		}()
	}
	time.Sleep(time.Millisecond)
	_ = inst2.Close()
	wg.Wait()
}

// ============================================================================
// 8. [PERF-1] & [PROF-DWARF-1,3,4]: perf_support.go & dwarf_symbols.go
// ============================================================================

func TestBugHuntFeaturesPerfAndDWARFFixes(t *testing.T) {
	// 1. EmitPerfMap after mod.Close() while an instance is still live must NOT
	//    underflow cc.refs or unmap executable code!
	rt := NewRuntime()
	defer rt.Close()
	typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
	exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("val", 0, 0)))
	codeSec := wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x41, 42, 0x0b})))
	mod, err := rt.Compile(wasmtest.Module(typeSec, funcSec, exportSec, codeSec))
	if err != nil {
		t.Fatal(err)
	}
	c := mod.Compiled()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	// EmitPerfMap while open must preserve refcount; calling Close afterwards and
	// invoking inst must still work cleanly!
	mapPath := filepath.Join(t.TempDir(), "perf.map")
	if err := c.EmitPerfMap(mapPath); err != nil {
		t.Fatalf("EmitPerfMap: %v", err)
	}
	_ = mod.Close()
	_ = c.Close()
	// Live instance must still execute without UAF/SIGSEGV!
	out, err := inst.Invoke("val")
	if err != nil || len(out) != 1 || AsI32(out[0]) != 42 {
		t.Fatalf("Invoke after EmitPerfMap+Close = (%v, %v), want 42", out, err)
	}

	// 2. Multi-function DWARF: perfSymbols must use each function's code-section
	//    PC offset (not funcIdx) AND line==0 must not bleed previous file/line!
	abbrev := []byte{
		0x01, 0x11, 0x00, 0x10, 0x17, 0x00, 0x00, 0x00,
	}
	var ib bytes.Buffer
	cuBody := []byte{0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x01, 0x00, 0x00, 0x00, 0x00}
	_ = binary.Write(&ib, binary.LittleEndian, uint32(len(cuBody)))
	ib.Write(cuBody)
	info := ib.Bytes()

	// Line program:
	//   pc=0  -> src/f0.rs:10
	//   pc=10 -> line=0 (synthetic barrier — MUST NOT bleed src/f0.rs:10!)
	//   pc=20 -> src/f1.rs:99
	//   pc=80 -> EndSequence
	var hdr bytes.Buffer
	hdr.Write([]byte{1, 1, 1, byte(0xfb), 14, 13, 0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1, 0})
	hdr.WriteString("src/f0.rs")
	hdr.Write([]byte{0, 0, 0, 0})
	hdr.WriteString("src/f1.rs")
	hdr.Write([]byte{0, 0, 0, 0})
	hdr.WriteByte(0)

	var prog bytes.Buffer
	prog.Write([]byte{0x00, 0x05, 0x02, 0x00, 0x00, 0x00, 0x00}) // set_address 0
	prog.Write([]byte{0x03, 9})                                  // advance_line +9 -> line=10
	prog.WriteByte(0x01)                                         // copy (pc=0, f0.rs:10)
	prog.Write([]byte{0x02, 10})                                 // advance_pc +10 -> pc=10
	prog.Write([]byte{0x03, 0x76})                               // advance_line -10 -> line=0!
	prog.WriteByte(0x01)                                         // copy (pc=10, line=0)
	prog.Write([]byte{0x02, 10})                                 // advance_pc +10 -> pc=20
	prog.Write([]byte{0x04, 2})                                  // set_file 2 (src/f1.rs)
	prog.Write([]byte{0x03, 0xe3, 0x00})                         // advance_line +99 -> line=99
	prog.WriteByte(0x01)                                         // copy (pc=20, f1.rs:99)
	prog.Write([]byte{0x02, 60})                                 // advance_pc +60 -> pc=80
	prog.Write([]byte{0x00, 0x01, 0x01})                         // end_sequence

	var lb bytes.Buffer
	_ = binary.Write(&lb, binary.LittleEndian, uint32(2+4+hdr.Len()+prog.Len()))
	_ = binary.Write(&lb, binary.LittleEndian, uint16(4))
	_ = binary.Write(&lb, binary.LittleEndian, uint32(hdr.Len()))
	lb.Write(hdr.Bytes())
	lb.Write(prog.Bytes())

	// Build a 2-function module where func 0 is padded with nops so func 1 starts past pc=20!
	f0Ops := make([]byte, 0, 24)
	for i := 0; i < 20; i++ {
		f0Ops = append(f0Ops, 0x01) // nop
	}
	f0Ops = append(f0Ops, 0x41, 1, 0x0b)
	f1Ops := []byte{0x41, 2, 0x0b}
	multiDwarfMod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("f0", 0, 0),
			wasmtest.ExportEntry("f1", 0, 1),
		)),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(f0Ops), wasmtest.Code(f1Ops))),
		customSection(".debug_abbrev", abbrev),
		customSection(".debug_info", info),
		customSection(".debug_line", lb.Bytes()),
	)

	mod2, err := rt.Compile(multiDwarfMod)
	if err != nil {
		t.Fatalf("compile multi-func DWARF: %v", err)
	}
	defer mod2.Close()

	// Verify line==0 barrier at pc=12 does NOT bleed src/f0.rs:10!
	if file, line, _, ok := mod2.LookupSourceLocation(12); ok {
		t.Fatalf("LookupSourceLocation(12) bled (%s:%d), want ok=false across line==0 barrier", file, line)
	}
	if file, line, _, ok := mod2.LookupSourceLocation(25); !ok || file != "src/f1.rs" || line != 99 {
		t.Fatalf("LookupSourceLocation(25) = (%q, %d, %v), want (src/f1.rs, 99, true)", file, line, ok)
	}

	// Verify perfSymbols maps wasm::f1 to src/f1.rs:99 (NOT src/f0.rs:10 from funcIdx=1!).
	syms, err := mod2.Compiled().perfSymbols()
	if err != nil {
		t.Fatalf("perfSymbols: %v", err)
	}
	foundF1 := false
	for _, sym := range syms {
		if sym.Name == "wasm::f1" {
			foundF1 = true
			if len(sym.DebugLines) != 1 || sym.DebugLines[0].File != "src/f1.rs" || sym.DebugLines[0].Line != 99 {
				t.Fatalf("wasm::f1 DebugLines = %+v, want src/f1.rs:99", sym.DebugLines)
			}
		}
	}
	if !foundF1 {
		t.Fatal("perfSymbols did not contain wasm::f1")
	}

	// 3. Crafted 32-bit overflowing ULEB32 section size must not panic.
	badWasm := append([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}, []byte(".debug_")...)
	badWasm = append(badWasm, 0x00, 0xff, 0xff, 0xff, 0xff, 0x0f) // custom section size = 0xffffffff
	if ds := extractDWARFSections(badWasm); ds != nil {
		t.Fatalf("expected nil DWARF sections for truncated overflowing ULEB32")
	}

	// 4. Dropping a DWARF module without calling Close() must not pin *Compiled
	//    in dwarfRegistry (finalizer unregisters it on GC).
	dwarfMu.RLock()
	beforeCount := len(dwarfRegistry)
	dwarfMu.RUnlock()

	done := make(chan error, 1)
	go func() {
		m, err := rt.Compile(buildDWARFTrappingModule("src/ephemeral.rs", 7))
		if err != nil {
			done <- err
			return
		}
		if _, _, _, ok := m.LookupSourceLocation(0); !ok {
			done <- errors.New("expected lookup hit before GC")
			return
		}
		// Instantiate and close once so lazy prealloc state is consumed,
		// then drop m without calling m.Close() or c.Close().
		in, err := rt.Instantiate(context.Background(), m)
		if err != nil {
			done <- err
			return
		}
		_ = in.Close()
		done <- nil
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if goruntime.Compiler == "tinygo" {
		return
	}

	// Trigger GC + finalizer cycles until the ephemeral entry disappears.
	cleaned := false
	for i := 0; i < 40; i++ {
		goruntime.GC()
		time.Sleep(5 * time.Millisecond)
		dwarfMu.RLock()
		cur := len(dwarfRegistry)
		dwarfMu.RUnlock()
		if cur <= beforeCount {
			cleaned = true
			break
		}
	}
	if !cleaned {
		t.Fatalf("dwarfRegistry retained unreachable *Compiled after GC (before=%d)", beforeCount)
	}
}
