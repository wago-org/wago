// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && riscv64 && !tinygo && !wago_target_tinygo && !wago_standalone && !wago_standalone_generator

package wago

import (
	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/riscv64"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const lazyCompilationSupported = true

type compiledLazyState struct {
	compiler *railshot.LazyCompiler
}

func newCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	opts.Interruptible = true
	opts.ForeignTableCalls = true
	opts.InvocationContext = true
	lc, err := railshot.NewLazyCompiler(m, opts, analysis)
	if err != nil || lc == nil {
		return nil, err
	}
	return &compiledLazyState{compiler: lc}, nil
}

func initDeferredCompiledLazyState(_ *compiledLazyState, m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, isolatedTbl bool, _ []int) *compiledLazyState {
	return newDeferredCompiledLazyState(m, opts, analysis, isolatedTbl)
}

func newDeferredCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, _ bool) *compiledLazyState {
	s, _ := newCompiledLazyState(m, opts, analysis)
	return s
}

func (s *compiledLazyState) preparedIsolatedTables() bool {
	return s != nil && s.compiler != nil && s.compiler.PreparedIsolatedTables()
}

func (s *compiledLazyState) compactCode(wasmBytes []byte) {
	if s == nil || s.compiler == nil {
		return
	}
	s.compiler.CompactCode(wasmBytes)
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
	if s == nil || s.compiler == nil {
		return nil, nil
	}
	return s.compiler.EntrySlices()
}

func (s *compiledLazyState) reserveBase() (uintptr, error) {
	if s == nil || s.compiler == nil {
		return 0, nil
	}
	return s.compiler.ReserveBase()
}

func (s *compiledLazyState) publishedSpan() ([]byte, uintptr) {
	if s == nil || s.compiler == nil {
		return nil, 0
	}
	return s.compiler.PublishedSpan()
}

func (s *compiledLazyState) usedBytes() int {
	if s == nil || s.compiler == nil {
		return 0
	}
	return s.compiler.UsedBytes()
}

func (s *compiledLazyState) ensureCompiled(roots ...int) error {
	if s == nil || s.compiler == nil || len(roots) == 0 {
		return nil
	}
	_, err := s.compiler.EnsureReachable(roots...)
	return err
}

func (s *compiledLazyState) ensureCompiled1(localIdx int) error {
	if s == nil || s.compiler == nil || s.compiler.IsCompiled(localIdx) {
		return nil
	}
	_, err := s.compiler.EnsureReachable(localIdx)
	return err
}

func (s *compiledLazyState) ensureCompiledStart(localIdx int) error {
	return s.ensureCompiled1(localIdx)
}

func (s *compiledLazyState) isCompiled(localIdx int) bool {
	if s == nil || s.compiler == nil {
		return false
	}
	return s.compiler.IsCompiled(localIdx)
}

func (s *compiledLazyState) compiledCount() int {
	if s == nil || s.compiler == nil {
		return 0
	}
	return s.compiler.CompiledCount()
}

func (s *compiledLazyState) close() error {
	if s == nil || s.compiler == nil {
		return nil
	}
	err := s.compiler.Close()
	s.compiler = nil
	return err
}
