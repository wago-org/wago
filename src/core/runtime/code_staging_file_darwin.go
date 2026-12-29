// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo

package runtime

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const codeStagingFileSupported = true
const codeStagingLargeDarwin = true

type codeStagingFile struct {
	file    *os.File
	retired int
}

func newCodeStagingFile(capacity int) (*codeStagingFile, []byte) {
	if capacity < 2<<20 {
		return nil, nil
	}
	file, err := os.CreateTemp("", "wago-code-*")
	if err != nil {
		return nil, nil
	}
	if err = os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, nil
	}
	staging := &codeStagingFile{file: file}
	mem, err := staging.mapCode(capacity)
	if err != nil {
		staging.close()
		return nil, nil
	}
	return staging, mem
}

func (f *codeStagingFile) mapCode(capacity int) ([]byte, error) {
	page := syscall.Getpagesize()
	if capacity < 0 || capacity > int(^uint(0)>>1)-(page-1) {
		return nil, syscall.EINVAL
	}
	length := (max(1, capacity) + page - 1) &^ (page - 1)
	if err := f.file.Truncate(int64(length)); err != nil {
		return nil, err
	}
	mem, err := syscall.Mmap(int(f.file.Fd()), 0, length, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err == nil {
		f.retired = 0
	}
	return mem, err
}

func (f *codeStagingFile) reclaimPrefix(mem []byte, used int) {
	const keep = 32 << 10
	end := max(0, min(used, len(mem))-keep) & -syscall.Getpagesize()
	if end-f.retired >= 256<<10 && unix.Msync(mem[f.retired:end], unix.MS_ASYNC|unix.MS_INVALIDATE) == nil {
		f.retired = end
	}
}

func (*codeStagingFile) reclaimImage(mem []byte, used int) {
	end := used & -syscall.Getpagesize()
	if end > 0 {
		_ = unix.Msync(mem[:end], unix.MS_ASYNC|unix.MS_INVALIDATE)
	}
}

func (f *codeStagingFile) close() { _ = f.file.Close() }

func (f *codeStagingFile) resetReclaim() { f.retired = 0 }

func (f *codeStagingFile) writeAt(data []byte, offset int64) (int, error) {
	return f.file.WriteAt(data, offset)
}

func (f *codeStagingFile) duplicateFile() (*os.File, error) {
	fd, err := syscall.Dup(int(f.file.Fd()))
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "wago-code"), nil
}
