// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone && !wago_standalone_generator

package wago

import (
	"github.com/wago-org/wago/src/core/compiler/frontend"
	wruntime "github.com/wago-org/wago/src/core/runtime"
)

func compileWithFrontendFeaturesAndInstructions(cfg *RuntimeConfig, wasmBytes []byte, features frontend.Features, instructions pluginInstructions) (*Compiled, error) {
	railshotConfigureFrontendTable64(&features)
	if cfg.maxModuleBytes != 0 && uint64(len(wasmBytes)) > cfg.maxModuleBytes {
		return nil, &wruntime.ResourceLimitError{
			Resource:  "module bytes",
			Scope:     "compile",
			Requested: uint64(len(wasmBytes)),
			Limit:     cfg.maxModuleBytes,
		}
	}
	return compileWithFrontendFeaturesAndInstructionsFull(cfg, wasmBytes, features, instructions)
}
