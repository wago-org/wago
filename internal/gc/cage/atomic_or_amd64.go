// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !race && !tinygo

package cage

import "sync/atomic"

// atomicOrUint64Void atomically performs *addr |= mask using LOCK ORQ.
//
//go:noescape
func atomicOrUint64Void(addr *uint64, mask uint64)

// atomicOrUint64 atomically performs *addr |= mask and returns the previous value.
func atomicOrUint64(addr *uint64, mask uint64) uint64 {
	for {
		old := atomic.LoadUint64(addr)
		if old&mask == mask {
			return old
		}
		if atomic.CompareAndSwapUint64(addr, old, old|mask) {
			return old
		}
	}
}
