// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/nativeabi"
)

// BuildExceptionRootMaps describes reference payloads copied into each
// function's exception root slots.
func BuildExceptionRootMaps(m *wasm.Module) ([]nativeabi.FunctionRootMap, error) {
	return shared.BuildExceptionRootMaps(m, shared.EHRootMapConfig{
		FrameHdrBytes:    frameHdrBytes,
		EHRecordSlots:    ehRecordSlots,
		EHRootSlots:      ehRootSlots,
		EHMaxPayload:     ehMaxPayloadWords,
		LegacyTryRecords: legacyEHTryRecords,
		LegacyRootRecs:   legacyEHRootRecords,
		LocalSlots: func(ft *wasm.CompType, locals wasm.Locals) (int, error) {
			return countLocals(ft.Params, locals)
		},
	})
}
