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
	maxLoopLeaseGP    = 10
	maxLoopLeaseFP    = 12
	maxLoopLeaseTotal = maxLoopLeaseGP + maxLoopLeaseFP
)

// A lease belongs to one call-free loop. Leases may cross structured control
// while publishing local homes only on branches that leave the leased region.
// Use-gap lending (lentOuter[i] != noLentOuter) allows an inner loop to borrow
// the physical register of an outer whole-function pin unused inside the loop.
const noLentOuter uint16 = 0xFFFF

const maxLoopLeaseDepth = 4

type loopLocalLease struct {
	depth          uint32
	count          uint8
	temporary      bool
	hasCall        bool
	hasEarlyExit   bool
	callClobGP     regMask
	callClobFP     regMask
	usedPinsMask   uint64 // bitmask of pinSlot indices accessed inside this loop
	local          [maxLoopLeaseTotal]uint16
	reg            [maxLoopLeaseTotal]Reg
	isFloat        [maxLoopLeaseTotal]bool
	written        [maxLoopLeaseTotal]bool
	lentOuter      [maxLoopLeaseTotal]uint16 // outer local index whose reg was lent, or noLentOuter
	lentOuterState [maxLoopLeaseTotal]locState
}

const loopLocalLeaseWorkLimit = 65535
