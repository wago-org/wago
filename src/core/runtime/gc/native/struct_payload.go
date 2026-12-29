// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
)

func (c *Collector) StructPayloadReadOnly(ref Ref, expected TypeID) ([]byte, error) {
	if err := c.errIfClosed(); err != nil {
		return nil, err
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return nil, err
	}
	if d.Kind != KindStruct {
		return nil, errors.New("gc: ref is not struct")
	}
	if d.ID != expected {
		return nil, fmt.Errorf("gc: struct type mismatch %d != %d", d.ID, expected)
	}
	if len(v6Desc.Fields) == 0 {
		return nil, nil
	}
	startOff := uintptr(v6Desc.Fields[0].Offset)
	endOff := uintptr(v6Desc.Size)
	if startOff >= endOff {
		return nil, nil
	}
	return unsafe.Slice((*byte)(cage.Ptr(addr+startOff)), int(endOff-startOff)), nil
}

// TypeCount reports the immutable descriptor count under the collector lease.
func (c *Collector) TypeCount() uint32 { return uint32(len(c.types)) }
