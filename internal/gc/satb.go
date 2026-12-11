// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/types"
)

const (
	// satbChunkCap is the number of 32-bit WasmRef entries in one SATB chunk.
	satbChunkCap = 256
	// satbRingCap is the capacity of the wait-free SPSC ring (power of 2).
	satbRingCap  = 128
	satbRingMask = satbRingCap - 1
)

// satbChunk holds logged oldVal WasmRefs written while MarkActive == 1.
type satbChunk struct {
	buf [satbChunkCap]types.WasmRef
	len int
}

func (c *satbChunk) startPtr() uintptr {
	return uintptr(unsafe.Pointer(&c.buf[0]))
}

func (c *satbChunk) endPtr() uintptr {
	return uintptr(unsafe.Pointer(&c.buf[0])) + uintptr(satbChunkCap)*unsafe.Sizeof(types.WasmRef(0))
}

// satbQueue is a wait-free SPSC chunk ring (mutator pushes, marker pops) with
// an overflow slice fallback if the mutator outruns the ring capacity.
type satbQueue struct {
	ring [satbRingCap]*satbChunk
	head atomic.Uint64 // consumer (marker) index
	tail atomic.Uint64 // producer (mutator) index

	// overflow and pool are protected by poolMu only on the rare path when
	// the ring is full or when recycling drained chunks.
	poolMu   sync.Mutex
	overflow []*satbChunk
	pool     []*satbChunk
}

func (q *satbQueue) getChunk() *satbChunk {
	q.poolMu.Lock()
	if n := len(q.pool); n > 0 {
		ch := q.pool[n-1]
		q.pool = q.pool[:n-1]
		q.poolMu.Unlock()
		ch.len = 0
		return ch
	}
	q.poolMu.Unlock()
	return &satbChunk{}
}

func (q *satbQueue) putChunk(ch *satbChunk) {
	if ch == nil {
		return
	}
	ch.len = 0
	q.poolMu.Lock()
	if len(q.pool) < 64 {
		q.pool = append(q.pool, ch)
	}
	q.poolMu.Unlock()
}

// push publishes a filled SATB chunk from the mutator with release semantics.
func (q *satbQueue) push(ch *satbChunk) {
	if ch == nil || ch.len == 0 {
		if ch != nil {
			q.putChunk(ch)
		}
		return
	}
	t := q.tail.Load()
	h := q.head.Load()
	if t-h < satbRingCap {
		q.ring[t&satbRingMask] = ch
		q.tail.Store(t + 1) // release
		return
	}
	// Ring full: spill to overflow list under lock.
	q.poolMu.Lock()
	q.overflow = append(q.overflow, ch)
	q.poolMu.Unlock()
}

// pop dequeues a filled SATB chunk for the marker with acquire semantics.
func (q *satbQueue) pop() *satbChunk {
	h := q.head.Load()
	t := q.tail.Load() // acquire
	if h < t {
		ch := q.ring[h&satbRingMask]
		q.ring[h&satbRingMask] = nil
		q.head.Store(h + 1)
		return ch
	}
	q.poolMu.Lock()
	if len(q.overflow) > 0 {
		ch := q.overflow[0]
		q.overflow[0] = nil
		q.overflow = q.overflow[1:]
		q.poolMu.Unlock()
		return ch
	}
	q.poolMu.Unlock()
	return nil
}

// empty reports whether no queued SATB chunks remain.
func (q *satbQueue) empty() bool {
	if q.head.Load() < q.tail.Load() {
		return false
	}
	q.poolMu.Lock()
	empty := len(q.overflow) == 0
	q.poolMu.Unlock()
	return empty
}
