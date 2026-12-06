// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

// SIMDSourceClass describes the Wasm memory behavior of a decoded SIMD
// subopcode. It says nothing about native clobbers or safepoints.
type SIMDSourceClass uint8

const (
	SIMDSourceUnknown SIMDSourceClass = iota
	SIMDSourcePure
	SIMDSourceLoad
	SIMDSourceStore
)

// SIMDSubopcodeSourceClass uses the decoder's own instruction tables so
// reserved subopcodes and disabled feature families remain conservative.
// A memory class describes its direction only; a caller still needs its
// decoded memory index, range and trap proof before reordering an access.
func SIMDSubopcodeSourceClass(sub uint32) SIMDSourceClass {
	if buildfeatures.SIMD == 0 {
		return SIMDSourceUnknown
	}
	if sub == 12 || sub == 13 {
		return SIMDSourcePure
	}
	if _, ok := lookupSIMDNoImmediate(sub); ok {
		return SIMDSourcePure
	}
	if _, ok := lookupPrefixKind(fdLane[:], sub); ok {
		return SIMDSourcePure
	}
	if _, ok := lookupPrefixKind(fdMem[:], sub); ok {
		switch sub {
		case 11, 88, 89, 90, 91:
			return SIMDSourceStore
		default:
			return SIMDSourceLoad
		}
	}
	return SIMDSourceUnknown
}
