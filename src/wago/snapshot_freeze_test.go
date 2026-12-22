// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	goruntime "runtime"
	"sync"
	"testing"
)

func TestHardwareDirtyPageTracking(t *testing.T) {
	if !GuardPageSupported() {
		t.Skip("guard-page bounds mode not supported on this platform")
	}
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(4)) // 256 KiB
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	if err := inst.EnableDirtyTracking(); err != nil {
		t.Fatalf("EnableDirtyTracking: %v", err)
	}
	defer inst.DisableDirtyTracking()

	// Pure reads must NOT dirty any pages!
	if out, err := inst.Invoke("read_mem", I32(0)); err != nil || AsI32(out[0]) != 0x12345678 {
		t.Fatalf("read_mem(0) = %v, %v", out, err)
	}
	if _, err := inst.Invoke("read_mem", I32(2*65536)); err != nil {
		t.Fatalf("read_mem(128K): %v", err)
	}
	pages, ps, tracked := inst.DirtyPages()
	if !tracked || ps == 0 {
		t.Fatalf("expected hardware dirty tracking active, got tracked=%v ps=%d", tracked, ps)
	}
	if len(pages) != 0 {
		t.Fatalf("expected 0 dirty pages after reads only, got %v", pages)
	}

	// Write to exactly two distinct host pages (page 1 and page 5).
	p1Off := int32(1*ps + 16)
	p5Off := int32(5*ps + 32)
	if _, err := inst.Invoke("write_mem", I32(p1Off), I32(0x11223344)); err != nil {
		t.Fatalf("write_mem(p1): %v", err)
	}
	if _, err := inst.Invoke("write_mem", I32(p5Off), I32(0x55667788)); err != nil {
		t.Fatalf("write_mem(p5): %v", err)
	}
	pages, _, _ = inst.DirtyPages()
	if len(pages) != 2 || pages[0] != 1 || pages[1] != 5 {
		t.Fatalf("DirtyPages() = %v, want [1 5]", pages)
	}

	// ClearDirtyPages re-arms only the dirty pages; next write to page 0 reports only [0].
	if err := inst.ClearDirtyPages(); err != nil {
		t.Fatalf("ClearDirtyPages: %v", err)
	}
	if _, err := inst.Invoke("write_mem", I32(64), I32(0x19aabbcc)); err != nil {
		t.Fatalf("write_mem(p0): %v", err)
	}
	pages, _, _ = inst.DirtyPages()
	if len(pages) != 1 || pages[0] != 0 {
		t.Fatalf("DirtyPages() after clear = %v, want [0]", pages)
	}

	// Verify reads still return exact written values.
	if out, err := inst.Invoke("read_mem", I32(p1Off)); err != nil || AsI32(out[0]) != 0x11223344 {
		t.Fatalf("readback p1 = %v, %v", out, err)
	}
	if out, err := inst.Invoke("read_mem", I32(p5Off)); err != nil || AsI32(out[0]) != 0x55667788 {
		t.Fatalf("readback p5 = %v, %v", out, err)
	}
}

func TestIncrementalDeltaAndBranching(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(64)) // 4 MiB
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	parent, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()

	// Populate 4 MiB base heap.
	mem := parent.Memory().UnsafeBytes()
	for off := 0; off < len(mem); off += 4096 {
		binary.LittleEndian.PutUint32(mem[off:], uint32(0xA0000000+off))
	}

	baseSnap, err := parent.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer baseSnap.Close()

	// Fork worker, enable hardware dirty tracking, and modify ONLY 2 pages + global + table.
	worker, err := baseSnap.Fork(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()

	hwEnabled := worker.EnableDirtyTracking() == nil
	if _, err := worker.Invoke("write_mem", I32(64), I32(0x5eadbeef)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Invoke("write_mem", I32(2<<20+128), I32(0x6eedface)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Invoke("set_g0", I32(777)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}

	delta, err := baseSnap.Diff(worker)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	dst := delta.Stats()
	if dst.DirtyPageCount != 2 {
		t.Fatalf("DirtyPageCount = %d, want 2 (hwTracked=%v)", dst.DirtyPageCount, dst.HardwareTracked)
	}
	if hwEnabled && !dst.HardwareTracked {
		t.Fatalf("expected HardwareTracked=true when EnableDirtyTracking succeeded")
	}

	// Round-trip delta through binary serialization (should be tiny compared to 4 MiB!).
	deltaBytes, err := delta.MarshalBinary()
	if err != nil {
		t.Fatalf("delta.MarshalBinary: %v", err)
	}
	if len(deltaBytes) > 40<<10 {
		t.Fatalf("serialized 2-page delta unexpectedly large: %d bytes", len(deltaBytes))
	}
	decodedDelta, err := UnmarshalSnapshotDelta(deltaBytes)
	if err != nil {
		t.Fatalf("UnmarshalSnapshotDelta: %v", err)
	}

	// Layer delta onto baseSnap -> new CoW branch snapshot!
	branchSnap, err := baseSnap.WithDelta(decodedDelta)
	if err != nil {
		t.Fatalf("WithDelta: %v", err)
	}
	defer branchSnap.Close()

	// Fork from branchSnap -> sees delta changes.
	branchChild, err := branchSnap.Fork(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer branchChild.Close()

	if out, err := branchChild.Invoke("read_mem", I32(64)); err != nil || AsI32(out[0]) != 0x5eadbeef {
		t.Fatalf("branchChild mem[64] = %v, %v", out, err)
	}
	if out, err := branchChild.Invoke("read_mem", I32(2<<20+128)); err != nil || AsI32(out[0]) != 0x6eedface {
		t.Fatalf("branchChild mem[2M+128] = %v, %v", out, err)
	}
	if out, err := branchChild.Invoke("get_g0"); err != nil || AsI32(out[0]) != 777 {
		t.Fatalf("branchChild g0 = %v, %v", out, err)
	}
	if out, err := branchChild.Invoke("call_tbl", I32(0)); err != nil || AsI32(out[0]) != 222 {
		t.Fatalf("branchChild call_tbl(0) = %v, %v; want 222", out, err)
	}

	// Original baseSnap is completely untouched!
	baseChild, err := baseSnap.Fork(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer baseChild.Close()
	if out, err := baseChild.Invoke("get_g0"); err != nil || AsI32(out[0]) != 100 {
		t.Fatalf("baseChild g0 = %v, %v; want 100", out, err)
	}
	if out, err := baseChild.Invoke("call_tbl", I32(0)); err != nil || AsI32(out[0]) != 111 {
		t.Fatalf("baseChild call_tbl(0) = %v, %v; want 111", out, err)
	}
	t.Logf("PASS: 4 MiB heap -> 2-page incremental delta serialized to %d bytes (hwTracked=%v)", len(deltaBytes), dst.HardwareTracked)
}

func TestSnapshotFreezeAndThawSparse(t *testing.T) {
	rt1 := NewRuntime()
	defer rt1.Close()

	wasmBytes := buildSnapshotStateModule(64) // 4 MiB sparse heap
	mod1, err := rt1.Compile(wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer mod1.Close()

	inst1, err := rt1.Instantiate(context.Background(), mod1)
	if err != nil {
		t.Fatal(err)
	}
	defer inst1.Close()

	// Write only 2 sparse pages in the 4 MiB heap + mutate globals + swap table.
	if _, err := inst1.Invoke("write_mem", I32(2<<20+40), I32(0x13572468)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst1.Invoke("set_g0", I32(12345)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst1.Invoke("set_g1", I64(0x1122334455667788)); err != nil {
		t.Fatal(err)
	}
	if _, err := inst1.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}

	snap1, err := inst1.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap1.Close()

	frozen, err := snap1.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	// Sparse zero-page elision: 4 MiB heap with 2 non-zero 4 KiB pages should freeze to ~8.5 KiB!
	if len(frozen) > 16<<10 {
		t.Fatalf("frozen sparse 4 MiB snapshot too large: %d bytes (expected < 16 KiB)", len(frozen))
	}

	// Verify CRC32 detects corruption.
	corrupt := append([]byte(nil), frozen...)
	corrupt[len(corrupt)/2] ^= 0xff
	if _, err := UnmarshalSnapshot(mod1, corrupt); err == nil {
		t.Fatal("expected checksum error on corrupted frozen snapshot")
	}

	// Thaw into a completely separate Runtime!
	rt2 := NewRuntime()
	defer rt2.Close()
	mod2, err := rt2.Compile(wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer mod2.Close()

	thawed, err := UnmarshalSnapshot(mod2, frozen)
	if err != nil {
		t.Fatalf("UnmarshalSnapshot: %v", err)
	}
	defer thawed.Close()

	if goruntime.Compiler != "tinygo" && (goruntime.GOOS == "linux" || goruntime.GOOS == "darwin") && !thawed.Stats().CoWBacked {
		t.Fatalf("expected thawed snapshot to be kernel CoW-backed on %s", goruntime.GOOS)
	}

	inst2, err := thawed.Fork(context.Background())
	if err != nil {
		t.Fatalf("thawed.Fork: %v", err)
	}
	defer inst2.Close()

	if out, err := inst2.Invoke("read_mem", I32(0)); err != nil || AsI32(out[0]) != 0x12345678 {
		t.Fatalf("thawed mem[0] = %v, %v", out, err)
	}
	if out, err := inst2.Invoke("read_mem", I32(2<<20+40)); err != nil || AsI32(out[0]) != 0x13572468 {
		t.Fatalf("thawed mem[2M+40] = %v, %v", out, err)
	}
	if out, err := inst2.Invoke("get_g0"); err != nil || AsI32(out[0]) != 12345 {
		t.Fatalf("thawed g0 = %v, %v", out, err)
	}
	if out, err := inst2.Invoke("get_g1"); err != nil || AsI64(out[0]) != 0x1122334455667788 {
		t.Fatalf("thawed g1 = %v, %v", out, err)
	}
	if out, err := inst2.Invoke("call_tbl", I32(0)); err != nil || AsI32(out[0]) != 222 {
		t.Fatalf("thawed call_tbl(0) = %v, %v; want 222", out, err)
	}
	t.Logf("PASS: 4 MiB sparse snapshot froze to %d bytes and thawed into fresh Runtime with CoW=%v", len(frozen), thawed.Stats().CoWBacked)
}

func TestUnmarshalSnapshotRejectsCorruptAndTruncated(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(1))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	// Empty and short inputs.
	for _, bad := range [][]byte{nil, {}, {1, 2, 3}, make([]byte, 16)} {
		if _, err := UnmarshalSnapshot(mod, bad); err == nil {
			t.Fatalf("expected error for malformed snapshot len=%d", len(bad))
		}
	}
	// Valid CRC32 over truncated chunk payload must fail cleanly without OOM or silent short read.
	var payload bytes.Buffer
	payload.Write(snapshotBinaryMagic[:])
	_ = binary.Write(&payload, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&payload, binary.LittleEndian, uint32(1))     // memCount = 1
	_ = binary.Write(&payload, binary.LittleEndian, uint32(65536)) // curBytes = 64 KiB
	_ = binary.Write(&payload, binary.LittleEndian, uint32(16))    // maxPages = 16
	_ = binary.Write(&payload, binary.LittleEndian, uint32(1))     // chunkCount = 1
	_ = binary.Write(&payload, binary.LittleEndian, uint32(0))     // off = 0
	_ = binary.Write(&payload, binary.LittleEndian, uint32(4096))  // clen = 4096 (missing!)
	sum := crc32.ChecksumIEEE(payload.Bytes())
	_ = binary.Write(&payload, binary.LittleEndian, sum)
	if _, err := UnmarshalSnapshot(mod, payload.Bytes()); err == nil {
		t.Fatalf("expected error for truncated chunk with valid CRC32")
	}
}

func TestSnapshotPoolConcurrent(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildSnapshotStateModule(4))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	base, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := base.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_ = base.Close()
	defer snap.Close()

	pool := NewSnapshotPool(snap, 8)
	defer pool.Close()

	const workers = 16
	const iters = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				inst, err := pool.Acquire(context.Background())
				if err != nil {
					t.Errorf("Acquire: %v", err)
					return
				}
				// Must always start at clean snapshot state (g0=100, mem[0]=0x12345678).
				if out, err := inst.Invoke("get_g0"); err != nil || AsI32(out[0]) != 100 {
					t.Errorf("worker %d iter %d dirty g0 = %v, %v", w, i, out, err)
				}
				if out, err := inst.Invoke("read_mem", I32(0)); err != nil || AsI32(out[0]) != 0x12345678 {
					t.Errorf("worker %d iter %d dirty mem[0] = %v, %v", w, i, out, err)
				}
				// Mutate heavily before releasing back to pool.
				_, _ = inst.Invoke("set_g0", I32(int32(w*1000+i)))
				_, _ = inst.Invoke("write_mem", I32(0), I32(int32(w*1000+i)))
				if err := pool.Release(inst); err != nil {
					t.Errorf("Release: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkSnapshotPool4MiB(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(64)) // 4 MiB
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

	pool := NewSnapshotPool(snap, 4)
	defer pool.Close()

	// Warm 1 instance.
	warm, err := pool.Acquire(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	_ = pool.Release(warm)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		inst, err := pool.Acquire(context.Background())
		if err != nil {
			b.Fatal(err)
		}
		if _, err := inst.Invoke("write_mem", I32(64), I32(int32(i))); err != nil {
			b.Fatal(err)
		}
		if err := pool.Release(inst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSnapshotRestore4MiBReadOnlyDirtyTracked(b *testing.B) {
	if !GuardPageSupported() {
		b.Skip("guard-page bounds mode not supported")
	}
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSnapshotStateModule(64)) // 4 MiB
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
	if err := worker.EnableDirtyTracking(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := worker.Invoke("read_mem", I32(64)); err != nil {
			b.Fatal(err)
		}
		if err := worker.Restore(snap); err != nil {
			b.Fatal(err)
		}
	}
}
