// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

// The owner supplies live cells of the declared width;
// aliased entries are reloaded on every access, across calls and mutations.
// Scalar stores replace exactly eight bytes; V128 stores replace both halves.
func (f *integerEmitter) swarGlobal(index uint32, class swarClass, store bool) {
	f.productionGlobalCell(index)
	if store {
		f.a.Sd(enc.X5, enc.X28, 0)
		if class == swarV128 {
			f.a.Sd(enc.X6, enc.X28, 8)
		}
		return
	}
	if class.narrow() {
		f.a.Lwu(enc.X5, enc.X28, 0)
	} else {
		f.a.Ld(enc.X5, enc.X28, 0)
	}
	if class == swarV128 {
		f.a.Ld(enc.X6, enc.X28, 8)
	} else {
		f.a.Addi(enc.X6, enc.Zero, 0)
	}
}
