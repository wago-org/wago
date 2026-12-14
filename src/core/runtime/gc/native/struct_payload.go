// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "fmt"

// StructPayloadReadOnly returns a borrowed immutable struct payload. The caller
// must prevent collection and relocation until the view is no longer used.
// Writes through this view are forbidden: reference writes need barriers.
func (c *Collector) StructPayloadReadOnly(ref Ref, expected TypeID) ([]byte, error) {
	if c.v6 != nil {
		return nil, fmt.Errorf("gc: StructPayloadReadOnly is unsupported on cage collector")
	}
	d, err := c.refDesc(ref)
	if err != nil {
		return nil, err
	}
	if d.Kind != KindStruct || d.ID != expected {
		return nil, fmt.Errorf("gc: unexpected struct payload type")
	}
	object := c.bytes(ref)
	if uint64(PayloadOffset)+uint64(d.Size) > uint64(len(object)) {
		return nil, fmt.Errorf("gc: truncated struct payload")
	}
	return object[PayloadOffset : PayloadOffset+d.Size : PayloadOffset+d.Size], nil
}

// TypeCount reports the immutable descriptor count under the collector lease.
func (c *Collector) TypeCount() uint32 { return uint32(len(c.types)) }
