// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && (arm64 || amd64) && tinygo

package runtime

import (
	goruntime "runtime"
	"unsafe"
)

//export madvise
func libcMadvise(address unsafe.Pointer, length uintptr, advice int32) int32

func madviseDontNeed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if goruntime.GOARCH == "amd64" {
		// MADV_ZERO reports success under Rosetta but leaves Intel pages intact.
		clear(b)
		return nil
	}
	const madvZero = 11
	if libcMadvise(unsafe.Pointer(unsafe.SliceData(b)), uintptr(len(b)), madvZero) != 0 {
		// Preserve zero-on-reuse when Darwin rejects MADV_ZERO after a fork.
		clear(b)
	}
	return nil
}

func madviseFreeReusable(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	const madvFreeReusable = 7
	_ = libcMadvise(unsafe.Pointer(unsafe.SliceData(b)), uintptr(len(b)), madvFreeReusable)
	return nil
}
