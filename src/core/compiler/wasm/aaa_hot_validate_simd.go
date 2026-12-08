// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func simdOpEffect(kind InstrKind) simdEffect {
	if buildfeatures.SIMD != 0 {
		ensureSIMDEffects()
		if index := kind - InstrV128Load; index < InstrKind(len(simdEffects)) {
			return simdEffects[index]
		}
		if buildfeatures.RelaxedSIMD != 0 {
			if index := kind - InstrI8x16RelaxedSwizzle; index < InstrKind(len(relaxedSIMDEffects)) {
				return relaxedSIMDEffects[index]
			}
		}
	}
	return simdEffect{}
}
