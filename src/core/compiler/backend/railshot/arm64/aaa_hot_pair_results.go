// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) directIntegerPairCandidate(c *wasm.Func) bool {
	if profileEnabled || f.interruptible || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || f.makesCalls || len(f.ft.Results) != 2 || !sigIsIntOnly(f.ft) || f.nLocals > 8 || len(c.BodyBytes) > 64 {
		return false
	}
	for _, run := range c.Locals.Runs {
		if run.Type != wasm.I32 && run.Type != wasm.I64 {
			return false
		}
	}
	// Every normal exit is the final function end; explicit returns, branches,
	// calls, loops and conditional control retain canonical result slots.
	return shared.IsStraightLineBlock(wasm.NewReader(c.BodyBytes), &f.classifier)
}
