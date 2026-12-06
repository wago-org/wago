// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// DecodeLimits bounds type count and aggregate metadata reservations before
// allocation. Reservations include vector growth and temporary decode state.
// Zero fields select the defaults. Input body/data bytes remain borrowed.
type DecodeLimits struct {
	MaxTypes         uint64
	MaxMetadataBytes uint64
}

type decodeBudget struct {
	remaining uint64
	types     uint64
	limits    DecodeLimits
}

// All structured metadata entries consume at least one encoded byte. Allocate
// their complete checked vector once instead of retaining growth buffers.
func readMetadataVec[T any](r *reader, fn func(*reader) (T, error)) ([]T, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.left()) {
		return nil, &DecodeError{Code: ErrIndexOutOfBounds, Offset: r.off()}
	}
	if err := reserveMetadataStorage[T](r, n); err != nil {
		return nil, err
	}
	out := make([]T, n)
	for i := range out {
		out[i], err = fn(r)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
