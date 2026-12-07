// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package runtime

import (
	"fmt"
	"unsafe"
)

// ColdSlab stores immutable, pointer-free cold metadata (control-flow
// sidetables, trap tables, unwind deltas, GC stackmaps) in an off-heap mapping
// separate from hot runtime dispatch structures. Unfaulted pages consume 0 RSS,
// and the Go GC never scans the slab.
type ColdSlab struct {
	arena *ScratchArena
	n     int
}

// NewColdSlab allocates an off-heap cold metadata slab from data.
// Returns nil, nil when data is empty.
func NewColdSlab(data []byte) (*ColdSlab, error) {
	if len(data) == 0 {
		return nil, nil
	}
	a, err := NewScratchArena(len(data))
	if err != nil {
		return nil, fmt.Errorf("jit: cold slab: %w", err)
	}
	dst := a.AllocAligned(len(data), 8)
	copy(dst, data)
	return &ColdSlab{arena: a, n: len(data)}, nil
}

// Bytes returns a read-only view of the slab contents.
func (s *ColdSlab) Bytes() []byte {
	if s == nil || s.arena == nil || s.n == 0 {
		return nil
	}
	return s.arena.mem[:s.n:s.n]
}

// Addr returns the base address of the slab, or 0 if empty.
func (s *ColdSlab) Addr() uintptr {
	b := s.Bytes()
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

// Len returns the byte length of the stored metadata.
func (s *ColdSlab) Len() int {
	if s == nil {
		return 0
	}
	return s.n
}

// Close releases the off-heap cold slab.
func (s *ColdSlab) Close() error {
	if s == nil || s.arena == nil {
		return nil
	}
	a := s.arena
	s.arena = nil
	s.n = 0
	return a.Close()
}
