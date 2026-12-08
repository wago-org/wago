// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"encoding/binary"
)

type reader struct {
	data   []byte
	pos    int
	budget *decodeBudget
}

func newReader(data []byte) *reader { return &reader{data: data} }

func (r *reader) le64() (uint64, error) {
	b, err := r.bytes(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (r *reader) u33() (uint64, error) { return r.leb(false, 33) }
func (r *reader) u64() (uint64, error) { return r.leb(false, 64) }
func (r *reader) s33() (int64, error)  { v, err := r.leb(true, 33); return int64(v), err }

func (r *reader) i64() (int64, error) {
	if r.pos < len(r.data) {
		if b := r.data[r.pos]; b < 0x80 {
			r.pos++
			value := int64(b)
			if b&0x40 != 0 {
				value |= ^int64(0x7f)
			}
			return value, nil
		}
	}
	v, err := r.leb(true, 64)
	return int64(v), err
}
