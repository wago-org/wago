// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func (f *fn) preloadTailInlineDivConstants() {
	if f.makesCalls || f.scopedConstHints.loopIntConstCount == 0 {
		return
	}
	h := funcHintView{funcHints: funcHints{flags: f.scopedConstHints.flags}, loopIntConst: f.scopedConstHints.loopIntConst, loopIntConstTypes: f.scopedConstHints.loopIntConstTypes, loopIntConstCount: f.scopedConstHints.loopIntConstCount}
	before := f.iconstN
	f.preloadLoopIntConsts(&h)
	f.stats.peepN("tail-inline-div-const", int(f.iconstN-before))
}
