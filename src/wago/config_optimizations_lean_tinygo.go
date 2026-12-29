// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && wago_lean && (!wago_standalone || !wago_standalone_no_plugins)

package wago

import (
	"fmt"
	"runtime"

	"github.com/wago-org/wago/src/core/compiler/optimization"
)

type railshotOptimizationSelection = optimization.Selection

func (c *RuntimeConfig) initializeOptimizationDefaults() {
	c.optimizations = nil
	c.optimizationSnapshot = railshotOptimizationSnapshot{}
	c.optimizationDeltas = nil
	c.defaultSelection = optimization.AllEnabledSelection()
}

func (c *RuntimeConfig) validateOptimizations() error {
	if c.trustedOptimizations || len(c.optimizations) == 0 {
		return nil
	}
	return fmt.Errorf("wago: custom %s optimization overrides are disabled in wago_lean TinyGo builds", runtime.GOARCH)
}

func defaultOptimizationSnapshot(_ bool) (map[string]bool, railshotOptimizationSnapshot, map[string]bool, optimization.Selection) {
	return nil, railshotOptimizationSnapshot{}, nil, optimization.AllEnabledSelection()
}
