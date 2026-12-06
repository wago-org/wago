// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) conditionalBoundsEligible() bool {
	// A task-scheduler module that stays in native code still polls on
	// entry, but its branch fallthroughs run without loop polls.
	return f.opt(optConditionalBounds) && f.conditionalBoundsSized && f.boundsFacts && !f.moduleEH && !f.threadedMemory0 && !f.loopInterruptible() && len(f.customInstructions) == 0
}

func (f *fn) conditionalBoundsSnapshot(setLocal int) [8]boundsCert {
	saved := f.boundsCerts
	for i := range saved {
		if saved[i].kind != 1 || int(saved[i].idx) == setLocal {
			saved[i] = boundsCert{}
		}
	}
	return saved
}

func (f *fn) restoreConditionalBounds(saved [8]boundsCert) {
	for _, c := range saved {
		if c.kind != 0 {
			f.boundsCertUpdate(c.kind, c.idx, c.extent)
		}
	}
}
