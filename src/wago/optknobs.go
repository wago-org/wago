// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/optimization"
)

var optKnobMutated atomic.Bool

// Optimization metadata and selection defaults. Public sense is always
// On == optimization enabled.

// OptKnobInfo describes one compiler optimization knob.
type OptKnobInfo = optimization.Info

// OptKnobs returns every optimization knob and its current state, in a stable
// order suitable for building a CLI flag surface.
func OptKnobs() []OptKnobInfo { return railshotOptKnobs() }

// OptimizationInfosForArch returns the registered optimization surface for a
// target architecture. Unlike OptKnobs, On reports the built-in default because
// a cross-target backend is not active in this process. Entries whose proposal
// was disabled at build time retain their names and defaults with no description.
func OptimizationInfosForArch(arch string) []OptKnobInfo {
	return optimization.InfosForArch(arch)
}

// OptimizationInfos returns every registered optimization once, including
// target-specific entries used by standalone cross-compilation.
// Disabled proposals retain their portable names and defaults.
func OptimizationInfos() []OptKnobInfo {
	return optimization.Infos()
}

// SetOptKnob changes the active backend's process default.
// Deprecated: use RuntimeConfig.WithOptimization for runtime-local selection.
func SetOptKnob(name string, on bool) bool {
	optKnobMutated.Store(true)
	return railshotSetOptKnob(name, on)
}
