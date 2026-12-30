// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux

package runtime

import (
	"errors"
	"syscall"
)

// ErrFileCodeMapUnsupported is returned on platforms that do not support direct
// file-backed PROT_READ|PROT_EXEC mappings.
var ErrFileCodeMapUnsupported = errors.New("file-backed executable code mapping unsupported on this platform")

// MapFileCode maps a page-aligned region of an open file descriptor directly
// into read-execute memory (PROT_READ|PROT_EXEC, MAP_PRIVATE) for zero-copy
// precompiled code loading and shared clean OS pages.
func MapFileCode(fd int, offset int64, length int) (mem []byte, entry uintptr, err error) {
	if length <= 0 || offset < 0 {
		return nil, 0, errors.New("map file code: invalid offset or length")
	}
	mem, err = syscall.Mmap(fd, offset, length, syscall.PROT_READ|syscall.PROT_EXEC, syscall.MAP_PRIVATE)
	if err != nil {
		return nil, 0, err
	}
	if err = registerExecutableCode(mem); err != nil {
		mem, err = rollbackCodeMapping(mem, err, Unmap)
		return mem, 0, err
	}
	return mem, slicePtr(mem), nil
}
