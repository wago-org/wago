// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) emitMaxSumBody(source *wasm.Reader) {
	p, ok := f.inspectMaxSumLoop(source)
	if !ok {
		return
	}
	f.stats.peep("max-sum-recognized")
	f.emitMaxSumPlan(&p)
}
