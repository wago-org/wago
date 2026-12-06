// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func (f *fn) preloadScopedLoopConsts(fr *ctrlFrame, callsPreservePins bool) {
	uses := uint8(fr.flags >> 12)
	fr.flags &^= ctrlFlags(15 << 12)
	if uses == 0 || (!fr.has(ctrlLoopCallFree) && !callsPreservePins) || f.scopedConstHints.loopIntConstCount == 0 {
		return
	}
	h := funcHintView{}
	// The loop scan rejects every fixed-scratch helper within this lease.
	h.flags = f.scopedConstHints.flags &^ hintUsesBulkMem
	for i := 0; i < int(f.scopedConstHints.loopIntConstCount); i++ {
		if uses&(1<<i) != 0 {
			j := h.loopIntConstCount
			h.loopIntConst[j] = f.scopedConstHints.loopIntConst[i]
			h.loopIntConstTypes |= (f.scopedConstHints.loopIntConstTypes >> (2 * i) & 3) << (2 * j)
			h.loopIntConstCount++
		}
	}
	base := f.iconstN
	f.reserveLoopIntConsts(&h, true, callsPreservePins)
	if f.iconstN != base {
		fr.flags |= ctrlLoopConstScope | ctrlFlags(base)<<12
		f.stats.peep("scoped-loop-int-const")
	}
}
