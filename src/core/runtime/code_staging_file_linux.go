// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((amd64 || arm64) && !tinygo) || (riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const codeStagingFileSupported = true
const codeStagingLargeDarwin = false

type codeStagingFile struct {
	fd      int
	retired int
}

func newCodeStagingFile(capacity int) (*codeStagingFile, []byte) {
	fd, err := unix.MemfdCreate("wago-code", unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if err == syscall.EINVAL {
		// Kernels predating MFD_EXEC have the original implicit exec policy.
		fd, err = unix.MemfdCreate("wago-code", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, nil
	}
	file := &codeStagingFile{fd: fd}
	mem, err := file.mapCode(capacity)
	if err != nil {
		file.close()
		return nil, nil
	}
	// Verify the mapping policy while all pages are still empty. Future
	// owners can seal these pages without relying on an exec-policy fallback.
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err == nil {
		if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_WRITE); err == nil {
			return file, mem
		}
	}
	_ = syscall.Munmap(mem)
	file.close()
	return nil, nil
}

func (f *codeStagingFile) mapCode(capacity int) ([]byte, error) {
	page := syscall.Getpagesize()
	if capacity < 0 || capacity > int(^uint(0)>>1)-(page-1) {
		return nil, syscall.EINVAL
	}
	length := (max(1, capacity) + page - 1) &^ (page - 1)
	if err := syscall.Ftruncate(f.fd, int64(length)); err != nil {
		return nil, err
	}
	mem, err := syscall.Mmap(f.fd, 0, length, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err == nil {
		f.retired = 0
	}
	return mem, err
}

func (f *codeStagingFile) reclaimPrefix(mem []byte, used int) {
	const keep = 32 << 10
	page := syscall.Getpagesize()
	end := max(0, used-keep) & -page
	if end-f.retired >= 64<<10 && syscall.Madvise(mem[f.retired:end], syscall.MADV_DONTNEED) == nil {
		f.retired = end
	}
}

func (*codeStagingFile) reclaimImage(mem []byte, used int) {
	end := used & -syscall.Getpagesize()
	if end > 0 {
		_ = syscall.Madvise(mem[:end], syscall.MADV_DONTNEED)
	}
}

func (f *codeStagingFile) close() {
	_ = syscall.Close(f.fd)
}

func (f *codeStagingFile) resetReclaim() { f.retired = 0 }

func (*codeStagingFile) writeAt([]byte, int64) (int, error) { return 0, syscall.EINVAL }

func (*codeStagingFile) duplicateFile() (*os.File, error) { return nil, nil }
