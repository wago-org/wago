// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func intervalRegionHintStorageEligible(enabled bool, bodyLen, nLocals int, moduleEH bool) bool {
	return enabled && !moduleEH &&
		bodyLen >= minIntervalRegionBody && bodyLen <= maxIntervalRegionBody &&
		nLocals >= minIntervalRegionLocals && nLocals <= maxIntervalRegionLocals
}

func (f *fn) noteResidencyEvents(hints *funcHintView) {
	if !diagnosticsEnabled || f.stats == nil {
		return
	}
	f.stats.Residency.Events = hints.localEventCount()
	f.stats.Residency.Shadow = hints.residencyShadow
	if hints.localEventOverflowed() {
		f.stats.Residency.EventOverflows = 1
	}
}
