// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "errors"

func (c *Collector) validateStoredRef(r Ref, nullable bool) error {
	if r.IsNull() {
		if !nullable {
			return errors.New("gc: null reference in non-nullable slot")
		}
		return nil
	}
	if r.IsI31() || c.V6IsExternValRef(r) {
		return nil
	}
	if !r.IsObj() {
		return errors.New("gc: invalid object ref")
	}
	if c.v6 != nil {
		if _, _, _, err := c.v6LookupDesc(r); err != nil {
			return err
		}
		return nil
	}
	return errors.New("gc: invalid object ref")
}
