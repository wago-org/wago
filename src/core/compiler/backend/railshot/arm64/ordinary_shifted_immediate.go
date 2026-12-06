// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var ordinaryShiftedImmediateEnabled = os.Getenv("WAGO_ARM64_NO_ORDINARY_SHIFTED_IMMEDIATE") != "1" && os.Getenv("WAGO_ARM64_EXPERIMENT_ORDINARY_SHIFTED_IMMEDIATE") != "0"

var shiftedALUComparePaddingEnabled = os.Getenv("WAGO_ARM64_NO_SHIFTED_ALU_COMPARE_PADDING") != "1"

var shiftedALUImmediateEnabled = os.Getenv("WAGO_ARM64_NO_SHIFTED_ALU_IMMEDIATE") != "1"

// Prefer scarce immutable leases for constants without an immediate form.
var shiftedImmediateHintFilterEnabled = os.Getenv("WAGO_ARM64_NO_SHIFTED_IMMEDIATE_HINT_FILTER") != "1"
