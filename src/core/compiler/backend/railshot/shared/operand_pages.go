// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "unsafe"

// OperandChunkMappingEnd returns the active end of a tape chunk inside mapping,
// or zero for an empty chunk or an unrelated heap-backed allocation.
func OperandChunkMappingEnd[T any](mapping []byte, chunk []T) int {
	if len(chunk) == 0 {
		return 0
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(chunk))) - uintptr(unsafe.Pointer(unsafe.SliceData(mapping)))
	if start >= uintptr(len(mapping)) {
		return 0
	}
	return int(start) + len(chunk)*int(unsafe.Sizeof(chunk[0]))
}
