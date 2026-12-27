// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (windows && (amd64 || arm64)) || ((linux || darwin) && (amd64 || arm64) && tinygo)

package runtime

import (
	"fmt"
	"sync"
)

// CoWMemoryBacking holds an immutable linear-memory snapshot image using a
// portable byte-slice backing on platforms without Unix MAP_PRIVATE CoW.
type CoWMemoryBacking struct {
	mu       sync.RWMutex
	data     []byte
	size     int
	maxPages uint32
	closed   bool
}

func NewCoWMemoryBacking(src []byte, maxPages uint32) (*CoWMemoryBacking, error) {
	buf := make([]byte, len(src))
	copy(buf, src)
	return &CoWMemoryBacking{
		data:     buf,
		size:     len(src),
		maxPages: maxPages,
	}, nil
}

func (b *CoWMemoryBacking) Size() int        { return b.size }
func (b *CoWMemoryBacking) MaxPages() uint32 { return b.maxPages }
func (b *CoWMemoryBacking) CoWBacked() bool  { return false }

func (b *CoWMemoryBacking) Close() error {
	b.mu.Lock()
	b.closed = true
	b.data = nil
	b.mu.Unlock()
	return nil
}

func (b *CoWMemoryBacking) ReadBytes() ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return nil, fmt.Errorf("runtime: CoW snapshot backing is closed")
	}
	out := make([]byte, b.size)
	copy(out, b.data)
	return out, nil
}

func (j *JobMemory) ApplyCoWBacking(b *CoWMemoryBacking) error {
	if j == nil || b == nil {
		return fmt.Errorf("runtime: nil JobMemory or CoWMemoryBacking")
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return fmt.Errorf("runtime: CoW snapshot backing is closed")
	}
	snapBytes := b.size
	if snapBytes > j.linLen {
		return fmt.Errorf("runtime: snapshot size %d exceeds JobMemory capacity %d", snapBytes, j.linLen)
	}
	oldUsed := j.curBytes()
	if snapBytes > 0 {
		copy(j.mem[j.linOff:j.linOff+snapBytes], b.data)
	}
	if oldUsed > snapBytes && oldUsed <= j.linLen {
		clear(j.mem[j.linOff+snapBytes : j.linOff+oldUsed])
	}
	j.putU32(offActualLinMemByteSize, uint32(snapBytes))
	j.putU64(offActualLinMemByteSize64, uint64(snapBytes))
	j.putU32(offLinMemWasmSize, uint32(uint64(snapBytes)>>j.PageSizeLog2()))
	j.putU32(offMaxLinMemPages, b.maxPages)
	return nil
}
