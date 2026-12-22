// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

func (c *Collector) ReserveDeadStructAllocations(typeID TypeID, count uint32, roots RootSet) error {
	return c.ReserveDeadStructAllocationsWithPoll(typeID, count, roots, nil)
}

func (c *Collector) ReserveDeadStructAllocationsWithPoll(typeID TypeID, count uint32, roots RootSet, poll func()) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	for i := uint32(0); i < count; i++ {
		if poll != nil && i&1023 == 0 {
			poll()
		}
		if _, err := c.v6NewStruct(typeID, nil, false, roots); err != nil {
			return err
		}
	}
	return nil
}
