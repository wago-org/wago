// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (!arm64 && !riscv64) || tinygo

package cage

import "sync/atomic"

var compilerBarrierSink atomic.Uint32

// StoreStoreFence acts as a compiler barrier on TSO architectures (amd64)
// and a release barrier on fallback architectures.
//
//go:noinline
func StoreStoreFence() {
	// On amd64 (TSO), stores are never reordered with stores in hardware;
	// a non-inlined function call / atomic store prevents compiler reordering.
	compilerBarrierSink.Store(0)
}
