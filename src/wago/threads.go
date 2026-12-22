// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"fmt"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// Thread represents a lightweight green Wasm thread running an exported
// function on its own isolated Instance (sharing any imported SharedMemory)
// inside a Go goroutine multiplexed onto GOMAXPROCS OS threads via Wago's
// P-retaining scheduler.
//
// Idle/waiting threads park in the Go runtime scheduler with zero OS threads
// consumed and release their demand-paged native stack back to the Engine cache
// immediately upon exit.
type Thread struct {
	done    chan struct{}
	cancel  context.CancelFunc
	results []uint64
	err     error
}

// Done returns a channel that is closed when the Wasm thread exits.
func (t *Thread) Done() <-chan struct{} {
	if t == nil {
		return nil
	}
	return t.done
}

// Cancel requests cancellation of a running or blocked Wasm thread.
func (t *Thread) Cancel() {
	if t != nil && t.cancel != nil {
		t.cancel()
	}
}

// Join blocks until the Wasm thread finishes and returns its result values and
// any error.
func (t *Thread) Join() ([]uint64, error) {
	if t == nil {
		return nil, fmt.Errorf("wago: join nil thread")
	}
	<-t.done
	return t.results, t.err
}

// Spawn launches a lightweight green Wasm thread running export(args...) on a
// fresh Instance of mod (typically sharing a SharedMemory via WithImports).
//
// Spawn uses a compact demand-paged native stack (MinNativeStackBytes) unless
// the RuntimeConfig specifies a smaller/custom stack, and automatically closes
// the worker instance and recycles its Engine when the thread exits.
func (rt *Runtime) Spawn(ctx context.Context, mod *Module, export string, args []uint64, opts ...InstantiateOption) (*Thread, error) {
	if rt == nil {
		return nil, fmt.Errorf("wago: spawn on nil runtime")
	}
	if mod == nil {
		return nil, fmt.Errorf("wago: spawn on nil module")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		tctx   = ctx
		cancel context.CancelFunc
	)
	if ctx.Done() != nil {
		tctx, cancel = context.WithCancel(ctx)
	}
	// Use a lightweight copy of args so caller can reuse its slice immediately.
	var callArgs []uint64
	if len(args) > 0 {
		callArgs = make([]uint64, len(args))
		copy(callArgs, args)
	}
	inst, err := rt.instantiateForThread(tctx, mod, opts...)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	th := &Thread{
		done: make(chan struct{}),
		cancel: func() {
			if cancel != nil {
				cancel()
			}
			_ = inst.Close()
		},
	}
	go func() {
		defer close(th.done)
		if cancel != nil {
			defer cancel()
		}
		defer func() { _ = inst.Close() }()
		var (
			out     []uint64
			callErr error
		)
		if tctx.Done() != nil {
			out, callErr = inst.InvokeContext(tctx, export, callArgs...)
		} else {
			out, callErr = inst.Invoke(export, callArgs...)
		}
		if len(out) > 0 {
			res := make([]uint64, len(out))
			copy(res, out)
			th.results = res
		}
		th.err = callErr
	}()
	return th, nil
}

// Spawn launches a lightweight green Wasm thread on m's owning Runtime.
func (m *Module) Spawn(ctx context.Context, export string, args []uint64, opts ...InstantiateOption) (*Thread, error) {
	if m == nil || m.rt == nil {
		return nil, fmt.Errorf("wago: spawn requires a Runtime-owned module")
	}
	return m.rt.Spawn(ctx, m, export, args, opts...)
}

func (rt *Runtime) instantiateForThread(ctx context.Context, mod *Module, opts ...InstantiateOption) (*Instance, error) {
	// Default lightweight native stack (512 KiB virtual, ~4-16 KiB demand-paged RSS)
	// for green threads when the runtime did not explicitly configure a stack size.
	rt.mu.Lock()
	cfg := rt.cfg
	rt.mu.Unlock()
	if cfg != nil && cfg.nativeStackBytes == 0 {
		// Instantiate directly with MinNativeStackBytes without mutating rt.cfg.
		inst, err := rt.Instantiate(ctx, mod, append([]InstantiateOption{withThreadNativeStackBytes(coreruntime.MinNativeStackBytes)}, opts...)...)
		return inst, err
	}
	return rt.Instantiate(ctx, mod, opts...)
}

func withThreadNativeStackBytes(bytes uint64) InstantiateOption {
	return func(cfg *instantiateConfig) {
		cfg.nativeStackBytes = bytes
	}
}
