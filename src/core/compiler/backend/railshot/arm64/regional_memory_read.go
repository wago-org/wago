// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

var regionalMemoryReadEnabled = true

// Detached regional references ordinarily need snapshots because eviction can
// no longer find them on the operand stack. An immediate memory address instead
// lends its register only for memAddr, pinned until lowering finishes. A load
// then publishes a tracked memRef; a store pins the returned address immediately.
func (f *fn) popRegionalMemoryAddress() (*elem, bool) {
	e := f.s.back()
	if e != nil && e.elemKind() == ekValue && e.st.kind == stLocalReg {
		x, reg := e.st.index(), e.st.reg
		if x >= 0 && x < len(f.locals) && reg != regNone && int(reg) < len(f.intervalOwner) && f.locals[x].reg == reg && f.intervalOwner[reg] == x {
			f.pinned = f.pinned.add(reg)
			f.erase(e)
			f.stats.peep("regional-memory-read")
			return e, true
		}
	}
	return f.popValue(), false
}
