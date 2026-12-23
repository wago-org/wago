// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

func (c *Collector) NewArrayDataWithRoots(typeID TypeID, length uint32, data []byte, source uint32, roots RootSet) (Ref, error) {
	return c.v6NewArrayDataWithRoots(typeID, length, data, source, roots)
}
