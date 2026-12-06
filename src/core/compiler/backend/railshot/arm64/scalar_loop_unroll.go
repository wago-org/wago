// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var scalarLoopUnrollEnabled = os.Getenv("WAGO_ARM64_NO_SCALAR_LOOP_UNROLL") != "1"

const scalarLoopFence = 0xd5033bbf // DMB ISH

func renameScalarLoopReads(word uint32, from, to Reg) uint32 {
	fields := scalarLoopSources(word)
	for _, shift := range []uint{5, 10, 16} {
		if fields&(1<<shift) != 0 && Reg(word>>shift&31) == from {
			word = word&^(31<<shift) | uint32(to)<<shift
		}
	}
	return word
}
