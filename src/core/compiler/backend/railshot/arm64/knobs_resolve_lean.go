// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && tinygo && wago_lean

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/optimization"
)

func ensureOptimizationBindings() *optimization.Bindings { return nil }

func resolveSelection(opts CompileOptions) (optimization.Selection, error) {
	if opts.Selection == optimization.AllEnabledSelection() || (!opts.Selection.Valid() && len(opts.Optimizations) == 0 &&
		opts.OptimizationSnapshot == (OptimizationSnapshot{}) &&
		len(opts.OptimizationDeltas) == 0) {
		return optimization.AllEnabledSelection(), nil
	}
	return optimization.Selection{}, fmt.Errorf("arm64: custom optimization overrides are disabled in wago_lean TinyGo builds")
}
