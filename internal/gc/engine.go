// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

type parallelJob struct {
	fn    func(workerIdx, totalWorkers int)
	total int
	ready atomic.Uint32
	wg    sync.WaitGroup
}

type helperDispatch struct {
	job *parallelJob
	idx int
}

// Engine owns one 16 GiB virtual address cage, one canonical TypeRegistry,
// and (lazily started only when an DREDGE Store is created) one worker pool.
// EPOCH-only Engines spawn zero background goroutines (Section 3.7).
type Engine struct {
	Cage     *cage.Cage
	Registry *types.Registry
	Config   Config

	nextStoreID atomic.Uint32

	// Worker pool for DREDGE (started lazily on first DREDGE Store).
	poolOnce     sync.Once
	workCh       chan *Store
	helperCh     chan helperDispatch // unbuffered persistent helper pool for intra-Store parallelism
	activeCycles atomic.Int32        // number of Stores currently in runConcurrentCycle
	stopCh       chan struct{}
	workerWG     sync.WaitGroup

	mu     sync.Mutex
	stores map[uint32]*Store
	closed bool
}

// NewEngine creates a new GC Engine with a fresh 16 GiB virtual cage and
// canonical TypeRegistry. Zero background goroutines are started until an
// DREDGE Store is created.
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
// plain goroutines) and periodic decay ticker once for DREDGE.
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
		if n > 1 {
			e.helperCh = make(chan helperDispatch)
			for i := 1; i < n; i++ {
				e.workerWG.Add(1)
				go e.helperLoop()
			}
		}
		// Decay driver goroutine for DREDGE warm pools.
		e.workerWG.Add(1)
		go e.decayLoop()
	})
}

func (e *Engine) helperLoop() {
	defer e.workerWG.Done()
	for {
		select {
		case <-e.stopCh:
			return
		case d := <-e.helperCh:
			job := d.job
			if job != nil {
				for spin := 0; job.ready.Load() == 0; spin++ {
					if spin >= 64 {
						runtime.Gosched()
					}
				}
				job.fn(d.idx, job.total)
				job.wg.Done()
			}
		}
	}
}

// storeParallelBudget returns the adaptive intra-Store worker budget so a
// single Store gets all WorkerCount workers while many concurrently collecting
// Stores share the pool without oversubscribing CPU cores or contending on helperCh.
func (e *Engine) storeParallelBudget() int {
	w := e.Config.WorkerCount
	if w <= 1 {
		return 1
	}
	active := int(e.activeCycles.Load())
	if active <= 1 {
		return w
	}
	b := w / active
	if b < 1 {
		return 1
	}
	return b
}

// runParallel dispatches fn(workerIdx, totalWorkers) across the caller (worker 0)
// plus up to maxWorkers-1 idle persistent Engine helper goroutines with zero
// per-worker closure allocations and zero deadlock risk when saturated.
func (e *Engine) runParallel(maxWorkers int, setup func(totalWorkers int), fn func(workerIdx, totalWorkers int)) {
	if maxWorkers <= 1 || e.helperCh == nil {
		if setup != nil {
			setup(1)
		}
		fn(0, 1)
		return
	}
	var job parallelJob
	job.fn = fn
	dispatched := 0
	for w := 1; w < maxWorkers; w++ {
		job.wg.Add(1)
		select {
		case e.helperCh <- helperDispatch{job: &job, idx: w}:
			dispatched++
		default:
			job.wg.Done()
			goto launch
		}
	}
launch:
	job.total = 1 + dispatched
	if setup != nil {
		setup(job.total)
	}
	job.ready.Store(1)
	fn(0, job.total)
	job.wg.Wait()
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
				if s.cfg.Mode == ModeDredge {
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
	// Drain any stores still queued in workCh whose workers exited on stopCh,
	// and clear workerScheduled so Store.closeInternal never waits forever.
	for {
		select {
		case s := <-e.workCh:
			if s != nil {
				s.workerScheduled.Store(false)
			}
		default:
			goto drained
		}
	}
drained:
	for _, s := range stores {
		s.workerScheduled.Store(false)
		s.closeInternal()
	}
	return e.Cage.Close()
}

// NewStore creates a new Store sub-allocated from e.Cage with the given config.
func (e *Engine) NewStore(cfg Config) (*Store, error) {
	cfg = cfg.Normalize()
	if cfg.Mode == ModeDredge {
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
