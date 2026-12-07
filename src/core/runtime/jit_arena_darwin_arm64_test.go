// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo

package runtime

import (
	"encoding/binary"
	"sync"
	"testing"
	"unsafe"
)

func TestJITArenaIncrementalPublishAndExecute(t *testing.T) {
	arena, err := NewJITArena(64 << 10)
	if err != nil {
		t.Fatalf("NewJITArena: %v", err)
	}
	defer func() {
		if err := arena.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	// Before any Publish, 0 slabs should be mapped (0 RX RSS).
	if arena.SlabCount() != 0 || arena.UsedBytes() != 0 {
		t.Fatalf("expected 0 slabs / 0 bytes initially, got %d / %d", arena.SlabCount(), arena.UsedBytes())
	}

	// Publish function 1: MOVZ X0, #42; RET
	fn1 := make([]byte, 8)
	binary.LittleEndian.PutUint32(fn1[0:4], 0xD2800540) // mov x0, #42
	binary.LittleEndian.PutUint32(fn1[4:8], 0xD65F03C0) // ret
	addr1, err := arena.PublishBytes(fn1, 16)
	if err != nil {
		t.Fatalf("PublishBytes fn1: %v", err)
	}

	// Prepare a tiny foreign stack and dummy linMem base for enterNativeIntRaw.
	stackBuf := make([]byte, 64<<10)
	stackTop := (uintptr(unsafe.Pointer(&stackBuf[0])) + uintptr(len(stackBuf))) &^ 15
	linMemBuf := make([]byte, 4096)
	linMem := uintptr(unsafe.Pointer(&linMemBuf[1024]))

	if got := enterNativeIntRaw(addr1, linMem, 0, 0, 0, 0, stackTop); got != 42 {
		t.Fatalf("fn1 returned %d, want 42", got)
	}

	// Incrementally publish function 2 into the SAME MAP_JIT slab while fn1 is live:
	// ADD X0, X0, X1; RET
	addr2, n, err := arena.Emit(8, 16, func(dst []byte) (int, error) {
		binary.LittleEndian.PutUint32(dst[0:4], 0x8B010000) // add x0, x0, x1
		binary.LittleEndian.PutUint32(dst[4:8], 0xD65F03C0) // ret
		return 8, nil
	})
	if err != nil || n != 8 {
		t.Fatalf("Emit fn2: n=%d err=%v", n, err)
	}
	if arena.SlabCount() != 1 {
		t.Fatalf("expected 1 slab for incremental publish, got %d", arena.SlabCount())
	}

	if got := enterNativeIntRaw(addr2, linMem, 19, 23, 0, 0, stackTop); got != 42 {
		t.Fatalf("fn2(19, 23) returned %d, want 42", got)
	}
	if got := enterNativeIntRaw(addr1, linMem, 0, 0, 0, 0, stackTop); got != 42 {
		t.Fatalf("fn1 after fn2 publish returned %d, want 42", got)
	}

	// Concurrent execution of fn1 while publishing fn3..fn10 into the same slab.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sBuf := make([]byte, 64<<10)
		sTop := (uintptr(unsafe.Pointer(&sBuf[0])) + uintptr(len(sBuf))) &^ 15
		lBuf := make([]byte, 4096)
		lMem := uintptr(unsafe.Pointer(&lBuf[1024]))
		for i := 0; i < 200; i++ {
			if got := enterNativeIntRaw(addr1, lMem, 0, 0, 0, 0, sTop); got != 42 {
				t.Errorf("concurrent fn1 returned %d, want 42", got)
				return
			}
		}
	}()
	for k := uint32(1); k <= 8; k++ {
		val := k * 7
		code := make([]byte, 8)
		binary.LittleEndian.PutUint32(code[0:4], 0xD2800000|(val<<5)) // mov x0, #val
		binary.LittleEndian.PutUint32(code[4:8], 0xD65F03C0)          // ret
		addrK, err := arena.PublishBytes(code, 16)
		if err != nil {
			t.Fatalf("PublishBytes fn%d: %v", k, err)
		}
		if got := enterNativeIntRaw(addrK, linMem, 0, 0, 0, 0, stackTop); got != uintptr(val) {
			t.Fatalf("fn%d returned %d, want %d", k, got, val)
		}
	}
	wg.Wait()
}
