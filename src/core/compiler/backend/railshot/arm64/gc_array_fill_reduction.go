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

func (f *fn) gcArrayFillReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	return shared.MatchGCArrayFillReduction(
		code,
		len(f.localType),
		func(idx uint32) bool { return f.localType[idx] == mtI64 },
		func(idx uint32) bool { return f.localType[idx] == mtI32 },
		f.stagedArraySubtype,
	)
}
