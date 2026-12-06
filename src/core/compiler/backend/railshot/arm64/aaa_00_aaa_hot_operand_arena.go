// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

import (
	"unsafe"
)

func operandArenaChunk(arena *operandArena, capacity int) []elem {
	if arena != nil {
		const nodeBytes = int(unsafe.Sizeof(elem{}))
		if capacity <= (len(arena.mapping)-arena.used)/nodeBytes {
			start := arena.used
			arena.used += capacity * nodeBytes
			nodes := unsafe.Slice((*elem)(unsafe.Pointer(&arena.mapping[start])), capacity)
			return nodes[:0:capacity]
		}
	}
	return make([]elem, 0, capacity)
}
