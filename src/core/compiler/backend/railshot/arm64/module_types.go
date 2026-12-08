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

// Optional compilation scratch must not grow without a fixed byte budget.
const maxModuleTypeCacheBytes = 1 << 20

// moduleTypeCache avoids repeatedly walking imports to resolve indexed memories
// and globals while compiling large modules. Tiny modules keep direct lookups so
// the cache never adds allocations to their fast path.
type moduleTypeCache struct {
	funcCount       int
	funcStart       int
	memories        []wasm.MemType
	globals         []wasm.GlobalType
	funcsContiguous bool
	valid           bool
}
