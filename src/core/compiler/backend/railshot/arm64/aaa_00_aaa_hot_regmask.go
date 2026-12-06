// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func maskOf(regs ...Reg) regMask {
	var m regMask
	for _, r := range regs {
		m |= 1 << uint(r)
	}
	return m
}

func (m regMask) has(r Reg) bool { return m&(1<<uint(r)) != 0 }

func (m regMask) add(r Reg) regMask {
	return m | 1<<uint(r)
}

func (m regMask) remove(r Reg) regMask { return m &^ (1 << uint(r)) }

func (m regMask) union(o regMask) regMask {
	return m | o
}
