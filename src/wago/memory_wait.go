// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

const (
	memoryWaitNotified uint32 = iota
	memoryWaitNotEqual
	memoryWaitTimedOut
)

var errMemoryWaitClosed = errors.New("wago: shared memory closed while waiting")

const memoryWaitShards = 64

type memoryWaitShard struct {
	mu       sync.Mutex
	byOffset map[uint64]*memoryWaitQueue
	_pad     [40]byte // avoid false sharing between adjacent futex shards
}

type memoryWaitTable struct {
	active    atomic.Int32
	pendingMu sync.Mutex
	shards    [memoryWaitShards]memoryWaitShard
}

func (wt *memoryWaitTable) incActive(jm *coreruntime.JobMemory) {
	if !atomicNotifyPendingForImage || jm == nil {
		wt.active.Add(1)
		return
	}
	wt.pendingMu.Lock()
	wt.active.Add(1)
	jm.SetSharedNotifyPending(true)
	wt.pendingMu.Unlock()
}

func (wt *memoryWaitTable) decActive(s *memoryState, jm *coreruntime.JobMemory) {
	if !atomicNotifyPendingForImage || jm == nil {
		wt.active.Add(-1)
		return
	}
	wt.pendingMu.Lock()
	if wt.active.Add(-1) == 0 {
		jm.SetSharedNotifyPending(s.closed.Load())
	}
	wt.pendingMu.Unlock()
}

type memoryWaitQueue struct {
	head *memoryWaiter
	tail *memoryWaiter
}

type memoryWaiter struct {
	result chan error
	queue  *memoryWaitQueue
	prev   *memoryWaiter
	next   *memoryWaiter
	offset uint64
}

var memoryWaiterPool = sync.Pool{
	New: func() any {
		return &memoryWaiter{result: make(chan error, 1)}
	},
}

func acquireMemoryWaiter(offset uint64) *memoryWaiter {
	w := memoryWaiterPool.Get().(*memoryWaiter)
	w.offset = offset
	w.queue = nil
	w.prev = nil
	w.next = nil
	return w
}

func releaseMemoryWaiter(w *memoryWaiter) {
	if w == nil {
		return
	}
	w.queue = nil
	w.prev = nil
	w.next = nil
	memoryWaiterPool.Put(w)
}

func memoryWaitShardIndex(offset uint64) uint64 {
	// Spread 4-byte and 8-byte aligned futex addresses across 64 independent shards.
	x := offset >> 2
	return (x ^ (x >> 6)) & (memoryWaitShards - 1)
}

func (s *memoryState) ensureWaitTable() *memoryWaitTable {
	if wt := s.waiters.Load(); wt != nil {
		return wt
	}
	wt := &memoryWaitTable{}
	if s.waiters.CompareAndSwap(nil, wt) {
		return wt
	}
	return s.waiters.Load()
}

func (m *Memory) wait32(ctx context.Context, closeCh <-chan struct{}, offset uint64, expected uint32, timeout int64) (uint32, error) {
	return m.wait(ctx, closeCh, offset, uint64(expected), timeout, 4)
}

func (m *Memory) wait64(ctx context.Context, closeCh <-chan struct{}, offset uint64, expected uint64, timeout int64) (uint32, error) {
	return m.wait(ctx, closeCh, offset, expected, timeout, 8)
}

func (m *Memory) wait(ctx context.Context, closeCh <-chan struct{}, offset, expected uint64, timeout int64, size uint64) (uint32, error) {
	if standaloneBareImage {
		switch {
		case atomicWait32RuntimeBuilt && !atomicWait64RuntimeBuilt:
			size = 4
		case atomicWait64RuntimeBuilt && !atomicWait32RuntimeBuilt:
			size = 8
		}
	}
	if m == nil {
		return 0, errMemoryWaitClosed
	}
	if offset&(size-1) != 0 {
		return 0, &TrapError{Code: TrapAtomicUnaligned}
	}
	s := m.state.Load()
	if s == nil {
		return 0, &TrapError{Code: TrapExpectedSharedMemory}
	}
	if !s.wasmShared.Load() {
		return 0, &TrapError{Code: TrapExpectedSharedMemory}
	}

	wt := s.ensureWaitTable()
	shard := &wt.shards[memoryWaitShardIndex(offset)]

	shard.mu.Lock()
	if s.closed.Load() {
		shard.mu.Unlock()
		return 0, errMemoryWaitClosed
	}
	jm := s.jm.Load()
	if jm == nil {
		shard.mu.Unlock()
		return 0, errMemoryWaitClosed
	}
	b := jm.HostBytes()
	if offset > uint64(len(b)) || size > uint64(len(b))-offset {
		shard.mu.Unlock()
		return 0, &TrapError{Code: TrapLinMemOutOfBounds}
	}

	// Publish pending BEFORE comparing the value so any concurrent native
	// store+notify observes pending==true and serializes on shard.mu.
	wt.incActive(jm)
	p := unsafe.Pointer(&b[offset])
	var actual uint64
	if size == 4 {
		actual = uint64(atomic.LoadUint32((*uint32)(p)))
	} else {
		actual = atomic.LoadUint64((*uint64)(p))
	}
	if actual != expected {
		wt.decActive(s, jm)
		shard.mu.Unlock()
		return memoryWaitNotEqual, nil
	}
	if timeout == 0 {
		wt.decActive(s, jm)
		shard.mu.Unlock()
		return memoryWaitTimedOut, nil
	}

	// Enqueue pooled waiter into this offset's FIFO queue.
	w := acquireMemoryWaiter(offset)
	if shard.byOffset == nil {
		shard.byOffset = make(map[uint64]*memoryWaitQueue, 4)
	}
	q := shard.byOffset[offset]
	if q == nil {
		q = &memoryWaitQueue{}
		shard.byOffset[offset] = q
	}
	w.queue = q
	w.prev = q.tail
	if q.tail == nil {
		q.head = w
	} else {
		q.tail.next = w
	}
	q.tail = w
	shard.mu.Unlock()

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	if timeout < 0 {
		select {
		case err := <-w.result:
			releaseMemoryWaiter(w)
			return memoryWaitNotified, err
		case <-closeCh:
			return m.cancelWait(s, wt, shard, w, errAtomicWaitInstanceClosed)
		case <-ctxDone:
			return m.cancelWait(s, wt, shard, w, context.Cause(ctx))
		}
	}
	timer := time.NewTimer(time.Duration(timeout))
	select {
	case err := <-w.result:
		timer.Stop()
		releaseMemoryWaiter(w)
		return memoryWaitNotified, err
	case <-timer.C:
		return m.cancelWait(s, wt, shard, w, nil)
	case <-closeCh:
		timer.Stop()
		return m.cancelWait(s, wt, shard, w, errAtomicWaitInstanceClosed)
	case <-ctxDone:
		timer.Stop()
		return m.cancelWait(s, wt, shard, w, context.Cause(ctx))
	}
}

func (m *Memory) cancelWait(s *memoryState, wt *memoryWaitTable, shard *memoryWaitShard, w *memoryWaiter, cancelErr error) (uint32, error) {
	shard.mu.Lock()
	removed := unlinkMemoryWaiterLocked(s, wt, shard, w, s.jm.Load())
	shard.mu.Unlock()
	if removed {
		releaseMemoryWaiter(w)
		if cancelErr != nil {
			return 0, cancelErr
		}
		return memoryWaitTimedOut, nil
	}
	err := <-w.result
	releaseMemoryWaiter(w)
	return memoryWaitNotified, err
}

func unlinkMemoryWaiterLocked(s *memoryState, wt *memoryWaitTable, shard *memoryWaitShard, w *memoryWaiter, backing *coreruntime.JobMemory) bool {
	if w.queue == nil {
		return false
	}
	q := w.queue
	if w.prev == nil {
		q.head = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		q.tail = w.prev
	} else {
		w.next.prev = w.prev
	}
	if q.head == nil {
		delete(shard.byOffset, w.offset)
	}
	w.queue, w.prev, w.next = nil, nil, nil
	wt.decActive(s, backing)
	return true
}

func (m *Memory) notify(offset uint64, count uint32) (uint32, error) {
	if m == nil {
		return 0, errMemoryWaitClosed
	}
	if offset&3 != 0 {
		return 0, &TrapError{Code: TrapAtomicUnaligned}
	}
	s := m.state.Load()
	if s == nil {
		jm := m.jm
		if jm == nil {
			return 0, errMemoryWaitClosed
		}
		b := jm.HostBytes()
		if offset > uint64(len(b)) || 4 > uint64(len(b))-offset {
			return 0, &TrapError{Code: TrapLinMemOutOfBounds}
		}
		return 0, nil
	}

	// Fast lock-free path when no waiters exist on this shared memory.
	wt := s.waiters.Load()
	if !s.closed.Load() && (wt == nil || wt.active.Load() == 0) {
		jm := s.jm.Load()
		if jm == nil || s.closed.Load() {
			return 0, errMemoryWaitClosed
		}
		b := jm.HostBytes()
		if offset > uint64(len(b)) || 4 > uint64(len(b))-offset {
			return 0, &TrapError{Code: TrapLinMemOutOfBounds}
		}
		if !memoryWaitQueuesForImage || !s.wasmShared.Load() || count == 0 {
			return 0, nil
		}
		// Re-check wt.active after bounds check to catch a concurrent wait.
		if wt = s.waiters.Load(); wt == nil || wt.active.Load() == 0 {
			return 0, nil
		}
	}

	if wt == nil {
		if s.closed.Load() {
			return 0, errMemoryWaitClosed
		}
		return 0, nil
	}

	shard := &wt.shards[memoryWaitShardIndex(offset)]
	shard.mu.Lock()
	if s.closed.Load() {
		shard.mu.Unlock()
		return 0, errMemoryWaitClosed
	}
	jm := s.jm.Load()
	if jm == nil {
		shard.mu.Unlock()
		return 0, errMemoryWaitClosed
	}
	b := jm.HostBytes()
	if offset > uint64(len(b)) || 4 > uint64(len(b))-offset {
		shard.mu.Unlock()
		return 0, &TrapError{Code: TrapLinMemOutOfBounds}
	}
	if !memoryWaitQueuesForImage || !s.wasmShared.Load() || count == 0 {
		shard.mu.Unlock()
		return 0, nil
	}
	q := shard.byOffset[offset]
	if q == nil || q.head == nil {
		shard.mu.Unlock()
		return 0, nil
	}

	// Pop up to count waiters under shard.mu, then wake outside the lock.
	var inline [8]*memoryWaiter
	var woken []*memoryWaiter
	var notified uint32
	for notified < count && q.head != nil {
		w := q.head
		unlinkMemoryWaiterLocked(s, wt, shard, w, jm)
		if notified < uint32(len(inline)) {
			inline[notified] = w
		} else {
			if woken == nil {
				woken = make([]*memoryWaiter, 0, 16)
				woken = append(woken, inline[:]...)
			}
			woken = append(woken, w)
		}
		notified++
	}
	shard.mu.Unlock()

	if woken != nil {
		for _, w := range woken {
			w.result <- nil
		}
	} else {
		for i := uint32(0); i < notified; i++ {
			inline[i].result <- nil
		}
	}
	return notified, nil
}

func (s *memoryState) closeWaitersLocked(backing *coreruntime.JobMemory) {
	wt := s.waiters.Load()
	if wt == nil {
		return
	}
	for i := range wt.shards {
		shard := &wt.shards[i]
		shard.mu.Lock()
		for _, q := range shard.byOffset {
			for q.head != nil {
				w := q.head
				unlinkMemoryWaiterLocked(s, wt, shard, w, backing)
				w.result <- errMemoryWaitClosed
			}
		}
		shard.mu.Unlock()
	}
}
