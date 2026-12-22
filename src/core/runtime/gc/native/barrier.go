// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "errors"

var errRange = errors.New("gc: index out of range")

type SlotKind uint8

const (
	SlotGlobal SlotKind = iota + 1
	SlotTable
	SlotFrame
)

func (c *Collector) WriteBarrierObject(parent Ref, child Ref) {}

func (c *Collector) WriteBarrierRoot(child Ref) {
	if c.v6 != nil {
		c.v6MarkDirtyIfNursery(child)
	}
}

func (c *Collector) WriteBarrierSlot(kind SlotKind, index uint32, child Ref) {
	if c.v6 != nil {
		c.v6MarkDirtyIfNursery(child)
	}
}

func (c *Collector) CardMarkArray(array Ref, elementIndex uint32) {
	if c.v6 != nil {
		c.v6CardMarkArray(array, elementIndex)
	}
}

func (c *Collector) BulkWriteBarrier(dst Ref, start, length uint32) {}

func (c *Collector) PostBulkWriteBarrier(dst Ref, start, length uint32) {}

func (c *Collector) RememberedCount() int { return 0 }

func (c *Collector) CardCount() int { return 0 }

func (c *Collector) ForcePromote(r Ref) error {
	return c.errIfClosed()
}
