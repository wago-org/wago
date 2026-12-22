// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "fmt"

func (c *Collector) StructPayloadReadOnly(ref Ref, expected TypeID) ([]byte, error) {
	return nil, fmt.Errorf("gc: StructPayloadReadOnly is unsupported on cage collector")
}

// TypeCount reports the immutable descriptor count under the collector lease.
func (c *Collector) TypeCount() uint32 { return uint32(len(c.types)) }
