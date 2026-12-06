// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Globals. Each instance holds a globals slot-array pointer in basedata at
// [linMem - GlobalsPtrOffset]; entry x is an 8-byte pointer to global x's cell.
// Scalar globals use an 8-byte cell (i32/f32 in the low half); v128 globals use
// a 16-byte cell. Matches src/core/encoder/arm64's layout against this runtime.

// subtreeRefsGlobal reports whether the valent block rooted at e reads
// value-pinned global x.
func subtreeRefsGlobal(s *stack, e *elem, x uint32) bool {
	if e == nil {
		return false
	}
	if e.elemKind() == ekValue {
		return e.st.kind == stGlobReg && e.st.aux == x
	}
	if e.elemKind() == ekDeferred {
		return subtreeRefsGlobal(s, s.arg0(e), x) || subtreeRefsGlobal(s, s.arg1(e), x)
	}
	return false
}
