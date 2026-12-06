// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// The two addresses have the same width, pure expression, memory, and offset.
// The store's successful bounds check also covers the immediately following load.
func (f *fn) inspectRepeatedStoredLoad(source *wasm.Reader, address *elem, memoryIndex uint32, off uint64, size int) (int, byte) {
	r := *source
	start, budget := r.Offset(), 32
	if !f.matchRepeatedAddress(&r, address, f.memoryAddr64(memoryIndex), &budget) || r.Offset()-start > 256 {
		return 0, 0
	}
	op, err := r.Byte()
	if err != nil || !(size == 4 && op == 0x28 ||
		size == 1 && (op == 0x2c || op == 0x2d) ||
		size == 2 && (op == 0x2e || op == 0x2f)) {
		return 0, 0
	}
	index, offset, err := f.readMemArg(&r)
	if err != nil || index != memoryIndex || offset != off {
		return 0, 0
	}
	return r.Offset(), op
}
