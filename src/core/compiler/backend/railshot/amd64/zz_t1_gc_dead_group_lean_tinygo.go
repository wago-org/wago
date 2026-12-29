// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && tinygo && wago_lean

package amd64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// The lean TinyGo release keeps individual checked dead allocations to limit
// compiler code size. Other builds retain the grouped native charge.
func (f *zT1Body) tryDeadGCDefaultGroup(*wasm.Reader, uint32) (bool, error) {
	return false, nil
}
