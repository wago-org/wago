// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !race && !tinygo

package cage

// atomicOrUint64 atomically performs *addr |= mask and returns the previous value.
//
//go:noescape
func atomicOrUint64(addr *uint64, mask uint64) uint64

// atomicOrUint64Void atomically performs *addr |= mask.
//
//go:noescape
func atomicOrUint64Void(addr *uint64, mask uint64)
