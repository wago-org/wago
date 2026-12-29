// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_lean && !riscv64

package wago

import (
	"errors"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var errStagedGCTypeSubtypingLean = errors.New("staged gc type-subtyping recognizer disabled in wago_lean")

func stagedGCTypeSubtypingProductPinned([]byte, stagedGCTypeSubtypingProduct) bool {
	return false
}

func stagedGCTypeSubtypingProductShape(*wasm.Module) (stagedGCTypeSubtypingProduct, error) {
	return 0, errStagedGCTypeSubtypingLean
}
