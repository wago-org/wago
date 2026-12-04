// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && scheduler.threads

package wago

import (
	"runtime"
	"sync"
)

type hostStackCall func() ([]uint64, error)

// runtimeHostStack holds one reusable fixed-size stack. Calls that arrive
// while it is occupied use a fresh stack so a nested callback cannot wait
// for a stack held by its own invocation.
type runtimeHostStack struct {
	mu     sync.Mutex
	worker *hostStackWorker
	busy   bool
	closed bool
}

type hostStackWorker struct {
	call   chan hostStackCall
	result chan hostStackResult
	done   chan struct{}
}

type hostStackResult struct {
	values    []uint64
	err       error
	panicData any
	returned  bool
}

func (in *Instance) invokeOnHostStack(call hostStackCall) ([]uint64, error) {
	if in != nil && in.rt != nil {
		if result, ok := in.rt.hostStack.tryCall(call); ok {
			if result.panicData != nil {
				panic(result.panicData)
			}
			if !result.returned {
				runtime.Goexit()
			}
			return result.values, result.err
		}
	}
	return invokeOnFreshHostStack(call)
}

func (s *runtimeHostStack) tryCall(call hostStackCall) (hostStackResult, bool) {
	s.mu.Lock()
	if s.closed || s.busy {
		s.mu.Unlock()
		return hostStackResult{}, false
	}
	if s.worker == nil {
		w := &hostStackWorker{
			call:   make(chan hostStackCall, 1),
			result: make(chan hostStackResult),
			done:   make(chan struct{}),
		}
		s.worker = w
		go w.run()
	}
	w := s.worker
	s.busy = true
	w.call <- call
	s.mu.Unlock()

	var result hostStackResult
	exited := false
	select {
	case result = <-w.result:
	case <-w.done:
		// Goexit unwinds the job and terminates the worker. Propagate it
		// after clearing the slot so a later call can start another worker.
		exited = true
	}
	s.mu.Lock()
	if exited {
		s.worker = nil
	}
	s.busy = false
	s.mu.Unlock()
	if exited {
		runtime.Goexit()
	}
	return result, true
}

func (w *hostStackWorker) run() {
	defer close(w.done)
	for call := range w.call {
		w.result <- runHostStackCall(call)
	}
}

func runHostStackCall(call hostStackCall) (result hostStackResult) {
	defer func() { result.panicData = recover() }()
	result.values, result.err = call()
	result.returned = true
	return result
}

func (s *runtimeHostStack) close() {
	s.mu.Lock()
	s.closed = true
	w := s.worker
	s.worker = nil
	if w != nil {
		close(w.call)
	}
	s.mu.Unlock()
	if w != nil {
		<-w.done
	}
}
