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

var floatLoadSpanEnabled = true

// A successful base access proves base < memoryBytes. A declared memory32
// maximum below 4GiB then gives a fixed amount of headroom for a positive
// wrapping i32 address addition. No assumption about the runtime input is used.
func (f *fn) addressOffsetCannotWrap(delta uint32) bool {
	if delta == 0 || delta > 1<<20 || f.localBase != 0 {
		return false
	}
	m, ok := f.memoryType(0)
	if !ok || m.Shared || m.Limits.Addr64 || !m.Limits.HasMax {
		return false
	}
	pageSize := m.PageSize()
	return m.Limits.Max <= (1<<32)/pageSize && m.Limits.Max*pageSize+uint64(delta) <= 1<<32
}

// Consume only the optional const/add part of a copied-reader load address.
// The caller charges both skipped operations and leaves the load to its normal
// decoder. Rejection never changes the reader.
func (f *fn) peekPositiveLoadOffset(r *wasm.Reader) (uint32, bool) {
	p := *r
	op, e := p.Byte()
	if e != nil || op != 0x41 {
		return 0, false
	}
	d, e := p.I32()
	if e != nil || d <= 0 || !f.addressOffsetCannotWrap(uint32(d)) {
		return 0, false
	}
	op, e = p.Byte()
	if e != nil || op != 0x6a {
		return 0, false
	}
	op, ok := p.Peek()
	if !ok || op < 0x28 || op > 0x35 {
		return 0, false
	}
	*r = p
	return uint32(d), true
}
