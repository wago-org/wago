// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_minimal

package runtime

import "testing"

// Regression test for [RT-7]: Emit and PublishBatchAtOffset must restore
// pthread_jit_write_protect_np(1) and unlock thread if writeFn panics.
func TestJITArenaPanicRestoresWriteProtect(t *testing.T) {
	a, err := NewJITArena(65536)
	if err != nil {
		t.Fatalf("NewJITArena: %v", err)
	}
	defer a.Close()

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _, _ = a.Emit(16, 4, func([]byte) (int, error) {
			panic("boom emit")
		})
	}()
	if !panicked {
		t.Fatalf("expected Emit panic")
	}

	panicked = false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _, _ = a.PublishBatchAtOffset(16, 4, func([]byte, int) (int, error) {
			panic("boom batch")
		})
	}()
	if !panicked {
		t.Fatalf("expected PublishBatchAtOffset panic")
	}

	// Subsequent Emit must succeed cleanly without deadlock or W^X fault.
	addr, n, err := a.Emit(4, 4, func(dst []byte) (int, error) {
		// ARM64 RET instruction (0xd65f03c0)
		dst[0], dst[1], dst[2], dst[3] = 0xc0, 0x03, 0x5f, 0xd6
		return 4, nil
	})
	if err != nil || addr == 0 || n != 4 {
		t.Fatalf("post-panic Emit failed: addr=%#x n=%d err=%v", addr, n, err)
	}
}
