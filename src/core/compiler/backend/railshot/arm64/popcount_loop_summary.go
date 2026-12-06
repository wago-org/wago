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

var popcountLoopSummaryEnabled = os.Getenv("WAGO_ARM64_NO_POPCOUNT_LOOP_SUMMARY") != "1"

const popcountLoopWorkLimit = 16384

const (
	popcountLoopCells = 8
	popcountLoopStack = 4
)

type popcountLoopCell struct {
	index   uint32
	delta   uint32
	written bool
	pop     bool
}

type popcountLoopPlan struct {
	cells [popcountLoopCells]popcountLoopCell
	n     int
	pop   int
	end   int
}

type popcountLoopValue struct {
	kind uint8
	cell int
	bias uint32
}

const (
	popcountValueConst = iota
	popcountValueAffine
	popcountValueNext
)

func (f *fn) readPopcountLoopLocal(index int, target Reg) {
	if f.localConstZero(index) {
		f.a.MovImm32(target, 0)
	} else if reg, _, pinned := f.pinReg(index); pinned {
		f.recoverLocal(index)
		if reg != target {
			f.a.MovReg32(target, reg)
		}
	} else {
		f.ld32(target, SP, f.localOff(index))
	}
}
