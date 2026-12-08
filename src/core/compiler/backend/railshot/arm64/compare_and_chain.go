// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var compareAndChainEnabled = os.Getenv("WAGO_ARM64_NO_COMPARE_AND_CHAIN") != "1"

const maxCompareAndLeaves = 16

type compareAndPlan struct {
	leaves [maxCompareAndLeaves]*elem
	n      int
}
