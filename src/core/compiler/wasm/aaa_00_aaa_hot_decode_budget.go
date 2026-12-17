// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"fmt"
	"unsafe"
)

func DefaultDecodeLimits() DecodeLimits {
	return DecodeLimits{MaxTypes: 100000, MaxMetadataBytes: 256 << 20}
}

func initDecodeBudget(b *decodeBudget, limits DecodeLimits) {
	defaults := DefaultDecodeLimits()
	if limits.MaxTypes == 0 {
		limits.MaxTypes = defaults.MaxTypes
	}
	if limits.MaxMetadataBytes == 0 {
		limits.MaxMetadataBytes = defaults.MaxMetadataBytes
	}
	b.remaining = limits.MaxMetadataBytes
	b.limits = limits
}

func newDecodeBudget(limits DecodeLimits) *decodeBudget {
	b := new(decodeBudget)
	initDecodeBudget(b, limits)
	return b
}

func (r *reader) reserve(count, width uint64) error {
	if r.budget == nil {
		r.budget = newDecodeBudget(DecodeLimits{})
	}
	if width != 0 && count > r.budget.remaining/width {
		return fmt.Errorf("wasm decode metadata exceeds allocation limit %d at offset %d", r.budget.limits.MaxMetadataBytes, r.off())
	}
	r.budget.remaining -= count * width
	return nil
}

func reserveDecodedSlice[T any](r *reader, n uint32) error {
	var value T
	// Include old growth buffers, pointer sidecars and allocator rounding.
	return r.reserve(uint64(n), uint64(unsafe.Sizeof(value))*8+16)
}

// reserveMetadataStorage covers one exact-capacity allocation, including
// allocator size-class rounding. Unlike growing AST vectors, it needs no
// allowance for old growth buffers.
func reserveMetadataStorage[T any](r *reader, n uint32) error {
	var value T
	if n == 0 {
		return nil
	}
	if err := r.reserve(uint64(n), uint64(unsafe.Sizeof(value))); err != nil {
		return err
	}
	// Small allocations round to size classes; large ones round to pages.
	return r.reserve(1, min(uint64(n)*uint64(unsafe.Sizeof(value)), 8192))
}

func (r *reader) reserveType() error {
	if r.budget == nil {
		r.budget = newDecodeBudget(DecodeLimits{})
	}
	if r.budget.types >= r.budget.limits.MaxTypes {
		return fmt.Errorf("wasm decode type count exceeds limit %d", r.budget.limits.MaxTypes)
	}
	r.budget.types++
	return nil
}

// decodeTypeSection packs implicit singleton groups into lazily allocated slabs.
// Explicit recursive groups retain their own contiguous subtype vectors.
func decodeTypeSection(r *reader) ([]RecType, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if r.budget == nil {
		r.budget = newDecodeBudget(DecodeLimits{})
	}
	if uint64(n) > r.budget.limits.MaxTypes {
		return nil, fmt.Errorf("wasm decode recursive group count exceeds limit %d", r.budget.limits.MaxTypes)
	}
	if uint64(n) > uint64(r.left()) {
		return nil, &DecodeError{Code: ErrIndexOutOfBounds, Offset: r.off()}
	}
	if err := reserveMetadataStorage[RecType](r, n); err != nil {
		return nil, err
	}
	groups := make([]RecType, n)
	var singletons []SubType
	used, nextSlab := 0, 16
	for i := range groups {
		if b, ok := r.peek(); ok && b == 0x4e {
			groups[i], err = decodeRecType(r)
		} else {
			if used == len(singletons) {
				count := min(nextSlab, len(groups)-i)
				if err := reserveMetadataStorage[SubType](r, uint32(count)); err != nil {
					return nil, err
				}
				singletons = make([]SubType, count)
				used = 0
				nextSlab = min(nextSlab*2, 1024)
			}
			singletons[used], err = decodeSubType(r)
			groups[i].SubTypes = singletons[used : used+1 : used+1]
			used++
		}
		if err != nil {
			return nil, err
		}
	}
	return groups, nil
}
