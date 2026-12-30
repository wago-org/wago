// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package codeimage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCacheFileRoundTripAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.wago")

	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	code := bytes.Repeat([]byte{0x90, 0xC3, 0x1F, 0x20}, 256)
	want := &CacheEntry{
		Key:                   key,
		Code:                  code,
		Entry:                 []int{0, 64, 128},
		InternalEntry:         []int{16, 80, 144},
		DirectPrepared:        []uint64{0x1, 0x2},
		DirectPreparedLight:   []uint64{0x3},
		DirectPreparedBounded: []uint64{0x4},
		PreparedIsolatedTab:   true,
		RequiredAMD64Features: 0x1234,
		RequiredARM64Features: 0x5678,
		RequiresARM64LSE:      true,
		GCHelperUses:          0x99,
		AtomicHelperUses:      0x03,
	}
	if err := WriteCacheFile(path, want); err != nil {
		t.Fatalf("WriteCacheFile: %v", err)
	}
	pageSize := int64(os.Getpagesize())
	if want.CodeOffset%pageSize != 0 {
		t.Fatalf("CodeOffset %d is not page-aligned (pageSize=%d)", want.CodeOffset, pageSize)
	}

	got, f, err := ReadCacheFile(path, key)
	if err != nil {
		t.Fatalf("ReadCacheFile: %v", err)
	}
	_ = f.Close()

	if !bytes.Equal(got.Code, code) {
		t.Fatalf("code bytes mismatch")
	}
	if got.CodeDigest != want.CodeDigest || got.CodeOffset != want.CodeOffset {
		t.Fatalf("digest/offset mismatch")
	}
	if len(got.Entry) != 3 || got.Entry[1] != 64 || got.InternalEntry[2] != 144 {
		t.Fatalf("entry tables mismatch: %v / %v", got.Entry, got.InternalEntry)
	}
	if !got.PreparedIsolatedTab || !got.RequiresARM64LSE || got.RequiredAMD64Features != 0x1234 || got.RequiredARM64Features != 0x5678 {
		t.Fatalf("flags/features mismatch: %+v", got)
	}

	// Wrong key must be rejected.
	badKey := key
	badKey[0] ^= 0xFF
	if _, _, err := ReadCacheFile(path, badKey); err == nil {
		t.Fatalf("expected error on key mismatch")
	}

	// Tampering with a single byte in the code payload must fail IntegrityDigest verification.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw[got.CodeOffset+5] ^= 0x01
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, _, err := ReadCacheFile(path, key); err == nil {
		t.Fatalf("expected integrity digest failure after tampering")
	}
}
