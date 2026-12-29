// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo

package wago

import goruntime "runtime"

// maybeTinyGoCompileGC runs a targeted GC cycle during compilation of medium/large
// modules under TinyGo once large transient structures (decoded function bodies,
// validation scratch, or post-metadata module state) have been released, so TinyGo's
// heap reuses freed blocks instead of doubling its OS RSS before freezing *Compiled.
func maybeTinyGoCompileGC(wasmBytesLen int) {
	if wasmBytesLen >= 64<<10 {
		goruntime.GC()
	}
}
