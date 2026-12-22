// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

func (c *Collector) CollectFull(roots RootSet) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	err := c.v6CollectFull(roots)
	c.pruneCheckedAfterCollect()
	return err
}

func (c *Collector) CollectMinor(roots RootSet) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	err := c.v6CollectMinor(roots)
	c.pruneCheckedAfterCollect()
	return err
}

func (c *Collector) Step(roots RootSet) error {
	return c.CollectMinor(roots)
}
