// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import "runtime"

// allocationBudget preserves Go's escape-analysis limits while guarding the
// allocation counts measured on main with TinyGo 0.43.0.
func allocationBudget(goLimit, tinyGoLimit float64) float64 {
	if runtime.Compiler == "tinygo" {
		return tinyGoLimit
	}
	return goLimit
}

func allocationBudgetByArch(goLimit, tinyGoARM64, tinyGoAMD64 float64) float64 {
	if runtime.GOARCH == "amd64" {
		return allocationBudget(goLimit, tinyGoAMD64)
	}
	return allocationBudget(goLimit, tinyGoARM64)
}
