// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && riscv64 && !tinygo && !wago_target_tinygo && !wago_standalone && !wago_standalone_generator

package wago

import (
	"sync/atomic"

	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/riscv64"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const lazyCompilationSupported = true

type compiledLazyState struct {
	compilerPtr atomic.Pointer[railshot.LazyCompiler]
}

func newCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	opts.Interruptible = true
	opts.ForeignTableCalls = true
	opts.InvocationContext = true
	lc, err := railshot.NewLazyCompiler(m, opts, analysis)
	if err != nil || lc == nil {
		return nil, err
	}
	s := &compiledLazyState{}
	s.compilerPtr.Store(lc)
	return s, nil
}

func initDeferredCompiledLazyState(_ *compiledLazyState, m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, _ []int) (*compiledLazyState, error) {
	return newCompiledLazyState(m, opts, analysis)
}

func (s *compiledLazyState) preparedIsolatedTables() bool {
	if s == nil {
		return false
	}
	lc := s.compilerPtr.Load()
	return lc != nil && lc.PreparedIsolatedTables()
}

func (s *compiledLazyState) compactCode(wasmBytes []byte) {
	if s == nil {
		return
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		lc.CompactCode(wasmBytes)
	}
}

func (s *compiledLazyState) trimAfterMetadata(m *wasm.Module) {
	if s == nil || m == nil {
		return
	}
	m.Data = nil
	m.Customs = nil
	m.NameSec = nil
	m.RawNameSecPayload = nil
}

func (s *compiledLazyState) entrySlices() (entry, internal []int) {
	if s == nil {
		return nil, nil
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc.EntrySlices()
	}
	return nil, nil
}

func (s *compiledLazyState) reserveBase() (uintptr, error) {
	if s == nil {
		return 0, nil
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc.ReserveBase()
	}
	return 0, nil
}

func (s *compiledLazyState) publishedSpan() ([]byte, uintptr) {
	if s == nil {
		return nil, 0
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc.PublishedSpan()
	}
	return nil, 0
}

func (s *compiledLazyState) usedBytes() int {
	if s == nil {
		return 0
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc.UsedBytes()
	}
	return 0
}

func (s *compiledLazyState) ensureCompiled(roots ...int) error {
	if s == nil || len(roots) == 0 {
		return nil
	}
	lc := s.compilerPtr.Load()
	if lc == nil {
		return nil
	}
	_, err := lc.EnsureReachable(roots...)
	return err
}

func (s *compiledLazyState) ensureCompiled1(localIdx int) error {
	if s == nil {
		return nil
	}
	lc := s.compilerPtr.Load()
	if lc == nil || lc.IsCompiled(localIdx) {
		return nil
	}
	_, err := lc.EnsureReachable(localIdx)
	return err
}

func (s *compiledLazyState) ensureCompiledStart(localIdx int) error {
	return s.ensureCompiled1(localIdx)
}

func (s *compiledLazyState) isCompiled(localIdx int) bool {
	if s == nil {
		return false
	}
	lc := s.compilerPtr.Load()
	return lc != nil && lc.IsCompiled(localIdx)
}

func (s *compiledLazyState) compiledCount() int {
	if s == nil {
		return 0
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc.CompiledCount()
	}
	return 0
}

func (s *compiledLazyState) close() error {
	if s == nil {
		return nil
	}
	lc := s.compilerPtr.Swap(nil)
	if lc == nil {
		return nil
	}
	return lc.Close()
}
