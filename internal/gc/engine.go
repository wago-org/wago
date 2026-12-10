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
	"time"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// Engine owns one 16 GiB virtual address cage, one canonical TypeRegistry,
// and (lazily started only when an IMMIX-GT Store is created) one worker pool.
// EPOCH-only Engines spawn zero background goroutines (Section 3.7).
type Engine struct {
	Cage     *cage.Cage
	Registry *types.Registry
	Config   Config

	nextStoreID atomic.Uint32

	// Worker pool for IMMIX-GT (started lazily on first IMMIX-GT Store).
	poolOnce sync.Once
	workCh   chan *Store
	stopCh   chan struct{}
	workerWG sync.WaitGroup

	mu     sync.Mutex
	stores map[uint32]*Store
	closed bool
}

// NewEngine creates a new GC Engine with a fresh 16 GiB virtual cage and
// canonical TypeRegistry. Zero background goroutines are started until an
// IMMIX-GT Store is created.
func NewEngine(cfg Config) (*Engine, error) {
	cfg = cfg.Normalize()
	c, err := cage.New()
	if err != nil {
		return nil, err
	}
	return &Engine{
		Cage:     c,
		Registry: types.NewRegistry(),
		Config:   cfg,
		stopCh:   make(chan struct{}),
		stores:   make(map[uint32]*Store),
	}, nil
}

// ensureWorkerPool starts the Engine worker pool (default max(1, GOMAXPROCS/4)
// plain goroutines) and periodic decay ticker once for IMMIX-GT.
func (e *Engine) ensureWorkerPool() {
	e.poolOnce.Do(func() {
		n := e.Config.WorkerCount
		if n < 1 {
			n = 1
		}
		e.workCh = make(chan *Store, 256)
		for i := 0; i < n; i++ {
			e.workerWG.Add(1)
			go e.workerLoop()
		}
		// Decay driver goroutine for IMMIX-GT warm pools.
		e.workerWG.Add(1)
		go e.decayLoop()
	})
}

func (e *Engine) workerLoop() {
	defer e.workerWG.Done()
	for {
		select {
		case <-e.stopCh:
			return
		case s := <-e.workCh:
			if s != nil {
				s.runConcurrentCycle()
			}
		}
	}
}

func (e *Engine) decayLoop() {
	defer e.workerWG.Done()
	interval := e.Config.DecayWindow / 2
	if interval < 25*time.Millisecond {
		interval = 25 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopCh:
			return
		case now := <-ticker.C:
			e.mu.Lock()
			stores := make([]*Store, 0, len(e.stores))
			for _, s := range e.stores {
				if s.cfg.Mode == ModeImmixGT {
					stores = append(stores, s)
				}
			}
			e.mu.Unlock()
			nowNano := now.UnixNano()
			for _, s := range stores {
				s.tryDecayWarmPool(nowNano)
			}
		}
	}
}

// enqueueCycle submits a Store to the Engine worker pool for concurrent marking.
// At most one worker serves a given Store's cycle (guarded by s.workerScheduled).
func (e *Engine) enqueueCycle(s *Store) {
	if !s.workerScheduled.CompareAndSwap(false, true) {
		return
	}
	e.enqueueCycleAlreadyScheduled(s)
}

func (e *Engine) enqueueCycleAlreadyScheduled(s *Store) {
	select {
	case e.workCh <- s:
	case <-e.stopCh:
		s.workerScheduled.Store(false)
	}
}

// Close shuts down the Engine worker pool (if started), closes all remaining
// Stores, and unmaps the 16 GiB virtual cage.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	close(e.stopCh)
	stores := make([]*Store, 0, len(e.stores))
	for _, s := range e.stores {
		stores = append(stores, s)
	}
	e.stores = nil
	e.mu.Unlock()

	e.workerWG.Wait()
	for _, s := range stores {
		s.closeInternal()
	}
	return e.Cage.Close()
}

// NewStore creates a new Store sub-allocated from e.Cage with the given config.
func (e *Engine) NewStore(cfg Config) (*Store, error) {
	cfg = cfg.Normalize()
	if cfg.Mode == ModeImmixGT {
		e.ensureWorkerPool()
	}
	id := e.nextStoreID.Add(1)
	s := newStore(e, id, cfg)
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		s.closeInternal()
		return nil, cage.ErrCageExhausted
	}
	e.stores[id] = s
	e.mu.Unlock()
	return s, nil
}
