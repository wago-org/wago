// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) occupyF(e *elem, r Reg) {
	if regallocCheckEnabled {
		f.checkOccupy(e, r, true)
	}

	f.fregUser[r] = f.s.id(e)
	if e.isDeferred() {
		f.s.removePendingDeferred()
	}
	e.st.kind, e.st.reg = stReg, r
	e.setElemKind(ekValue)
}

func (f *fn) releaseF(r Reg) {
	if r != regNone {
		f.fregUser[r] = nilNodeID
	}
}
