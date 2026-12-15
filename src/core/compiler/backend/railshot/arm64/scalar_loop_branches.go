// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) scalarLoopFloatLiteral(site int) (uint64, bool, bool) {
	sc := f.scratchState()
	for _, c := range sc.floatPool {
		if c.v128 {
			continue
		}
		for head := c.head; head != 0; {
			s := sc.floatPoolSites[head-1]
			if int(s.off) == site {
				return c.bits, c.f64, true
			}
			head = s.next
		}
	}
	return 0, false, false
}
