// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

var loopLocalLeaseEnabled = true

var temporaryLoopLeaseEnabled = true

const (
	maxLoopLeaseGP    = 8
	maxLoopLeaseFP    = 8
	maxLoopLeaseTotal = maxLoopLeaseGP + maxLoopLeaseFP
)

// A lease belongs to one call-free loop. Leases may cross structured control
// while publishing local homes only on branches that leave the leased region.
type loopLocalLease struct {
	depth     uint32
	count     uint8
	temporary bool
	local     [maxLoopLeaseTotal]uint16
	reg       [maxLoopLeaseTotal]Reg
	isFloat   [maxLoopLeaseTotal]bool
}

const loopLocalLeaseWorkLimit = 4096
