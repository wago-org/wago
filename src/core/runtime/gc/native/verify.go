// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

func (c *Collector) Verify(roots RootSet) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	return c.v6Verify(roots)
}
