// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// memRefValue emits a deferred load and returns an OWNED register holding the
// value (the address register is reused when owned; a borrowed pinned-local
// address loads into a fresh register). The caller releases the result.
func (f *fn) memRefValue(e *elem) Reg {
	return f.memRefValueAvoid(e, 0)
}

func (f *fn) memRefValueAvoid(e *elem, avoid regMask) Reg {
	st := e.st
	dst := st.reg
	if st.memBorrow() >= 0 {
		dst = f.allocReg(avoid.add(st.reg))
	}
	f.loadMemRef(dst, e)
	return dst
}

// materializePendingLoads resolves deferred loads before a memory write and
// preserves any intervening div/rem traps in bytecode order.
func (f *fn) materializePendingLoads() {
	f.materializePendingEffects(true)
}
