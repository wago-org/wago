// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var loopLocalLeaseEnabled = os.Getenv("WAGO_ARM64_NO_LOOP_LOCAL_LEASE") != "1"

var temporaryLoopLeaseEnabled = os.Getenv("WAGO_ARM64_NO_TEMP_LOOP_LEASE") != "1"

// A lease belongs to one call-free loop. Classic leases remain flat. Temporary
// leases may cross structured control while publishing local homes only on
// branches that leave the leased region.
type loopLocalLease struct {
	depth     uint32
	count     uint8
	temporary bool
	local     [4]uint16
	reg       [4]Reg
}

const loopLocalLeaseWorkLimit = 4096
