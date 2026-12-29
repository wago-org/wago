// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import "github.com/wago-org/wago/src/core/compiler/optimization"

func ensureOptimizationBindings() *optimization.Bindings {
	optimizationBindingsOnce.Do(initOptimizationBindings)
	return optimizationBindings
}

func resolveSelection(opts CompileOptions) (optimization.Selection, error) {
	if opts.Selection == optimization.AllEnabledSelection() || (!opts.Selection.Valid() && len(opts.Optimizations) == 0 &&
		opts.OptimizationSnapshot == (OptimizationSnapshot{}) &&
		len(opts.OptimizationDeltas) == 0 &&
		!optBindingsInitialized.Load() && !hasWagoEnv) {
		return optimization.AllEnabledSelection(), nil
	}
	bindings := ensureOptimizationBindings()
	if bindings.Owns(opts.Selection) {
		return opts.Selection, nil
	}
	return bindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
}
