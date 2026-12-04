// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

// detachControlIntervalAddresses preserves a deferred load's address when its
// regional local lease must end. Executing that load while realizing references
// to a local can overtake an older trapping expression on the operand stack.
func (f *fn) detachControlIntervalAddresses() regMask {
	var borrowed *elem
	loads := 0
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if !e.isValue() || e.st.kind != stMemRef {
			continue
		}
		loads++
		if x := e.st.memBorrow(); x >= 0 && f.intervalOwner[e.st.reg] == x {
			borrowed = e
		}
	}
	if borrowed == nil {
		return 0
	}
	// With multiple pending loads, allocating a new carrier could force a later
	// load to free a register. Reconcile the stack in source order instead.
	if loads != 1 {
		f.stats.peep("interval-address-flush")
		f.flush()
		return 0
	}
	src := borrowed.st.reg
	// Fixed-role operations can spill their mandatory registers regardless of
	// reservations. Keep the carrier away from divide and shift operands.
	dst := f.allocRegOrNone(maskOf(src, RAX, RDX, RCX))
	if dst == regNone {
		f.stats.peep("interval-address-flush")
		f.flush()
		return 0
	}
	f.moveInt(dst, src, mtI64)
	borrowed.st.reg = dst
	borrowed.st.cval &= ^int64(0xffffffff) // Clear the borrow and keep the load flags.
	if regallocCheckEnabled {
		f.checkTrackMemRef(borrowed)
	}
	f.regUser[dst] = borrowed
	f.stats.peep("interval-address-detach")
	return maskOf(dst)
}
