// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (amd64 || arm64 || riscv64) && !tinygo

package runtime

import (
	"bytes"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReclaimableStagingPreservesBytesAcrossGrowthAndTransfer(t *testing.T) {
	buffer, err := NewReclaimableStagingCodeBuffer(128 << 10)
	if err != nil {
		t.Fatal(err)
	}
	defer buffer.Close()
	if buffer.file == nil {
		t.Skip("executable file staging unavailable")
	}
	contents := bytes.Repeat([]byte{0xe0, 0x03, 0x1f, 0xaa}, 32<<10)
	if err := buffer.Append(contents); err != nil {
		t.Fatal(err)
	}
	buffer.ReclaimStagingPrefix()
	if buffer.file.retired == 0 {
		t.Fatal("committed prefix was not retired")
	}
	// Append from the old mapping while forcing growth. Both views refer to
	// the same file, including pages faulted back in after retirement.
	if err := buffer.Append(buffer.Bytes()); err != nil {
		t.Fatal(err)
	}
	buffer.ReclaimStagingImage()
	fd := buffer.file.fd
	mapping, _, err := buffer.Take()
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(mapping)
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != syscall.EBADF {
		t.Fatalf("staging descriptor remained open after transfer: %v", err)
	}
	want := append(bytes.Clone(contents), contents...)
	if !bytes.Equal(mapping[:len(want)], want) {
		t.Fatal("transferred image differs from emitted bytes")
	}
	if err := syscall.Mprotect(mapping, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		t.Fatal(err)
	}
}
