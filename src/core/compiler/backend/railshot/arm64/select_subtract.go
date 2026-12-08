// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var selectSubtractEnabled = os.Getenv("WAGO_ARM64_NO_SELECT_SUBTRACT") != "1"

func isSelectLocal(e *elem) bool {
	return e != nil && e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stLocalRef) && !e.st.hasGCRoot()
}

func sameSelectLocal(a, b *elem) bool {
	return isSelectLocal(a) && isSelectLocal(b) && a.st.typ == b.st.typ && a.st.aux == b.st.aux
}

func reverseSelectCompare(cc Cond) Cond {
	switch cc {
	case condL:
		return condG
	case condG:
		return condL
	case condLE:
		return condGE
	case condGE:
		return condLE
	case condB:
		return condA
	case condA:
		return condB
	case condBE:
		return condAE
	case condAE:
		return condBE
	}
	return cc // EQ/NE are symmetric.
}
