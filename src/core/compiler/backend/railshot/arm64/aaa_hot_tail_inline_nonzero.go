// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Local facts from a control edge are scoped by both the open if and the local's
// write version. Tokens saturate, and deeper controls simply retain the checks.
func (f *fn) inlineNonzeroPredicate(node *elem) uint32 {
	if f.inlineTailLoopFrame == 0 || !f.opt(optValueFacts) || node == nil {
		return 0
	}
	nonzeroThen := true
	if node.isDeferred() && node.deferredOp() == opEqz {
		node = f.s.arg0(node)
		nonzeroThen = false
	}
	if node == nil || node.elemKind() != ekValue || (node.st.kind != stLocalReg && node.st.kind != stLocalRef) {
		return 0
	}
	local := node.st.index()
	index := local - f.localBase
	if index < 0 || index >= len(f.inlineWriteVersions) || local >= len(f.localType) || node.st.typ != f.localType[local] {
		return 0
	}
	version := f.inlineWriteVersions[index]
	if version >= inlineWriteVersionLimit {
		return 0
	}
	value := version<<4 | uint32(index+1)<<1
	if nonzeroThen {
		value |= 1
	}
	return value
}
