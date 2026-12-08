// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !arm64 || wago_standalone

package wago

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func railshotHostSegmentProofs(*wasm.Module, *railshotCompileOptions) *shared.HostSegmentProofs {
	return nil
}

func railshotGrowCallCapacity(*railshotCompileOptions, *int) {}

func railshotGrowCallSummary(*wasm.Module, *railshotCompileOptions) *shared.GrowCallSummary {
	return nil
}
