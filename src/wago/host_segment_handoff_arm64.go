// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !wago_standalone

package wago

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func railshotHostSegmentProofs(m *wasm.Module, options *railshotCompileOptions) *shared.HostSegmentProofs {
	// Giant modules retain the existing on-demand scanner instead of growing
	// cross-function scratch without a bound.
	if len(m.Code) > 1<<20 {
		return nil
	}
	proofs := shared.NewHostSegmentProofs(m)
	options.HostSegmentProofs = proofs
	return proofs
}

func railshotGrowCallCapacity(options *railshotCompileOptions, capacity *int) {
	options.GrowCallCapacity = capacity
}

func railshotGrowCallSummary(m *wasm.Module, options *railshotCompileOptions) *shared.GrowCallSummary {
	summary := shared.NewGrowCallSummary(m)
	options.GrowCalls = summary
	return summary
}
