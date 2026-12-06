// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) treeDiscardable(e *elem) bool {
	if e == nil || e.elemKind() == ekSkip || e.elemKind() == ekBlock {
		return false
	}
	if e.elemKind() == ekDeferred {
		arg0, arg1 := f.s.arg0(e), f.s.arg1(e)
		return deferredOpDiscardable(e.deferredOp()) && f.treeDiscardable(arg0) &&
			(arg1 == nil || f.treeDiscardable(arg1))
	}
	if e.st.hasEHRoot() {
		return false
	}
	// In guard mode the deferred load itself is the bounds trap. Explicit mode
	// has already emitted the check, so an unconsumed load is side-effect free.
	return e.st.kind != stMemRef || !f.guardMode
}

// deferredOpDiscardable is deliberately a whitelist: adding a new deferred op
// cannot silently erase a newly introduced trap or side effect.
func deferredOpDiscardable(op wOp) bool {
	return isBinALU(op) || isShift(op) || isCompare(op) || isUnary(op) ||
		isConvert(op) || op == opEqz
}

func (f *fn) discardTree(e *elem) {
	if e.elemKind() == ekDeferred {
		arg0, arg1 := f.s.arg0(e), f.s.arg1(e)
		if arg1 != nil {
			f.discardTree(arg1)
		}
		f.discardTree(arg0)
		f.erase(e)
		return
	}
	switch e.st.kind {
	case stReg:
		if e.st.typ == mtCustom {
			for _, reg := range f.s.elemCold(e).vregs {
				f.releaseF(reg)
			}
		} else if e.st.typ.isXMM() {
			f.releaseF(e.st.reg)
		} else {
			f.release(e.st.reg)
		}
	case stMemRef:
		f.releaseMemRef(e.st)
	}
	f.erase(e)
}
