// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo

package t2

import (
	goruntime "runtime"
	"sync/atomic"
)

var tinygoAllocBudget atomic.Int64

// maybeCollectTinyGo triggers periodic GC sweeps under TinyGo builds so
// short-lived per-function compiler slices are reclaimed before TinyGo's
// precise/conservative heap doubles its OS footprint.
func maybeCollectTinyGo(bodyBytes int) {
	if bodyBytes <= 0 {
		return
	}
	if tinygoAllocBudget.Add(int64(bodyBytes)) >= 8<<10 {
		tinygoAllocBudget.Store(0)
		goruntime.GC()
	}
}

func forceCollectTinyGo() {
	tinygoAllocBudget.Store(0)
	goruntime.GC()
}
