// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func (f *fn) replaceStorage(e *elem, st storage) {
	// Replacements move the same semantic value between registers, locals, and
	// spills. Preserve collector-root identity and semantic provenance unless a
	// producer explicitly marks a newly-created value.
	st.setGCRoot(st.hasGCRoot() || e.st.hasGCRoot())
	st.setValueFacts(st.valueFacts() | e.st.valueFacts())
	if st.typ == mtCustom && e.st.typ == mtCustom {
		st.cval = e.st.cval
	}
	e.st = st
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
}

func (f *fn) pushValue(st storage) *elem {
	e := f.s.pushValue(st)
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources && st.kind == stMemRef {
		f.rememberProfileNode(e)
	}
	return e
}

func (f *fn) erase(e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	f.s.clearElemCold(e)
	f.s.erase(e)
}
