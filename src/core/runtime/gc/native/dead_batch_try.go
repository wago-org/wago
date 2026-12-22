// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

type PreparedDeadAllocationBatch struct {
	ObjectBytes uint32
	Alignment   uint32
}

func (c *Collector) PrepareDeadAllocationBatch(size, alignment uint32) PreparedDeadAllocationBatch {
	return PreparedDeadAllocationBatch{ObjectBytes: size, Alignment: alignment}
}

func (c *Collector) TryReserveDeadAllocationBatch(count, size, alignment uint32) bool {
	return false
}

func (p PreparedDeadAllocationBatch) TryReserve(count uint32) bool {
	return false
}
