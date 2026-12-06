// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// A successful check of base+extent proves the rounded extent as well when the
// base is 8-aligned: memory32 byte lengths are multiples of the 64 KiB Wasm page.
// This strengthens only the certificate; the original access/check is unchanged.
func (f *fn) alignedAddressExtent(kind uint8, index uint32, extent int32) int32 {
	if kind != 1 || index >= 64 || extent <= 0 || extent > 0x7ffffff8 ||
		f.localAddressAligned8&(uint64(1)<<index) == 0 {
		return extent
	}
	return (extent + 7) &^ 7
}

func (f *fn) localAddressMaximum(e *elem) (uint64, bool) {
	if e == nil || e.elemKind() != ekValue || e.st.typ != mtI32 || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) {
		return 0, false
	}
	if value, ok := f.privateLocalConstant(e.st.aux); ok && value.typ == mtI32 {
		f.stats.peep("private-local-address-bound")
		return uint64(uint32(value.cval)), true
	}
	if _, maximum, ok := f.rootLoopAddressRange(e); ok {
		return maximum, true
	}
	if uint(e.st.aux) >= uint(len(f.localAddressBounds)) {
		return 0, false
	}
	return uint64(f.localAddressBounds[e.st.aux]), true
}

func (f *fn) rootLoopAddressRange(e *elem) (minimum, maximum uint64, ok bool) {
	if e == nil || e.elemKind() != ekValue || e.st.typ != mtI32 || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) ||
		f.rootLoopRangeLocal == 0 || len(f.ctrl) <= 1 || f.ctrl[1].kind != cfLoop || uint(e.st.aux)+1 != uint(f.rootLoopRangeLocal) {
		return 0, 0, false
	}
	return uint64(f.rootLoopRangeMinimum), uint64(f.rootLoopRangeMaximum), true
}
