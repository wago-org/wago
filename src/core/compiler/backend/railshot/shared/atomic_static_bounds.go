// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "github.com/wago-org/wago/src/core/compiler/wasm"

// ProvenAtomicAddress checks a constant memory32 access against the declared
// minimum, which is guaranteed at instantiation and cannot shrink. This avoids
// relying on a size snapshot that another agent may change through growth.
func ProvenAtomicAddress(mt wasm.MemType, address uint32, offset uint64, size int) (uint64, bool) {
	shift := mt.EffectivePageSizeLog2()
	if mt.Limits.Addr64 || shift > 32 || mt.Limits.Min > uint64(1)<<(32-shift) || size <= 0 || size&(size-1) != 0 {
		return 0, false
	}
	ea := uint64(address) + offset
	minimum := mt.Limits.Min << shift
	if ea < offset || minimum < uint64(size) || ea > minimum-uint64(size) || ea&uint64(size-1) != 0 {
		return 0, false
	}
	return ea, true
}
