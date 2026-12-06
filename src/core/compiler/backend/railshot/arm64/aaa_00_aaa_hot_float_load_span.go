// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// Only an already-proved current base may lend its certificate to base+delta.
// Without that proof an out-of-bounds base can wrap into valid memory, so the
// ordinary effective-address check and unkeyed result must remain intact.
func (f *fn) affineMemoryBoundsSource(e *elem) (kind uint8, idx, bias uint32) {
	if !floatLoadSpanEnabled || !f.boundsFacts || f.guardMode || f.threadedMemory0 || e == nil || !e.isDeferred() || e.st.typ != mtI32 || e.deferredOp() != opAdd {
		return
	}
	a, b := f.s.arg0(e), f.s.arg1(e)
	if a.elemKind() == ekValue && a.st.kind == stConst {
		a, b = b, a
	}
	if b.elemKind() != ekValue || b.st.kind != stConst || b.st.cval <= 0 || b.st.cval > 1<<20 || a.elemKind() != ekValue {
		return
	}
	k, x := boundsSource(a.st)
	d := uint32(b.st.cval)
	if k == 0 || !f.addressOffsetCannotWrap(d) || !f.boundsCertCovers(k, x, 1) {
		return
	}
	f.stats.peep("affine-memory-bounds-source")
	return k, x, d
}
