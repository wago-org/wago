// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && amd64 && !wago_standalone && !wago_standalone_generator && (!tinygo || !wago_minimal)

package wago

import (
	"fmt"
	"sync"
	"sync/atomic"

	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/amd64"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const lazyCompilationSupported = true

type compiledLazyState struct {
	compilerPtr atomic.Pointer[railshot.LazyCompiler]
	mu          sync.Mutex
	m           *wasm.Module
	opts        railshotCompileOptions
	analysis    *wasm.ValidatedModuleAnalysis
	entry       []int
	internal    []int
	isolatedTbl bool
	closed      bool
}

func newCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	features, ok := cachedAMD64CPUFeatures()
	if !ok {
		return nil, fmt.Errorf("amd64: CPU capability detection failed")
	}
	if !hostSupportsBMI2() {
		features &^= shared.AMD64BMI2
	}
	if !opts.AMD64FeaturesSet {
		opts.AMD64FeaturesSet = true
		opts.AMD64Features = selectedAMD64CompileFeatures(features)
	}
	lc, err := railshot.NewLazyCompiler(m, opts, analysis)
	if err != nil || lc == nil {
		return nil, err
	}
	entry, internal := lc.EntrySlices()
	s := &compiledLazyState{
		entry:       entry,
		internal:    internal,
		isolatedTbl: lc.PreparedIsolatedTables(),
	}
	s.compilerPtr.Store(lc)
	return s, nil
}

func initDeferredCompiledLazyState(dst *compiledLazyState, m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, isolatedTbl bool, entryBuf []int) *compiledLazyState {
	n := len(m.Code)
	var entries []int
	if 2*n <= len(entryBuf) {
		entries = entryBuf[:2*n]
	} else {
		entries = make([]int, 2*n)
	}
	*dst = compiledLazyState{
		m:           m,
		opts:        opts,
		analysis:    analysis,
		entry:       entries[:n:n],
		internal:    entries[n : 2*n : 2*n],
		isolatedTbl: isolatedTbl,
	}
	return dst
}

func newDeferredCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, isolatedTbl bool) *compiledLazyState {
	return initDeferredCompiledLazyState(new(compiledLazyState), m, opts, analysis, isolatedTbl, nil)
}

//go:noinline
func (s *compiledLazyState) ensureCompiler() (*railshot.LazyCompiler, error) {
	if s == nil {
		return nil, nil
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if lc := s.compilerPtr.Load(); lc != nil {
		return lc, nil
	}
	if s.closed {
		return nil, fmt.Errorf("amd64: lazy compiler closed")
	}
	features, ok := cachedAMD64CPUFeatures()
	if !ok {
		return nil, fmt.Errorf("amd64: CPU capability detection failed")
	}
	if !hostSupportsBMI2() {
		features &^= shared.AMD64BMI2
	}
	opts := s.opts
	if !opts.AMD64FeaturesSet {
		opts.AMD64FeaturesSet = true
		opts.AMD64Features = selectedAMD64CompileFeatures(features)
	}
	lc, err := railshot.NewLazyCompilerWithEntries(s.m, opts, s.analysis, s.entry, s.internal)
	if err != nil {
		return nil, err
	}
	s.m = nil
	s.analysis = nil
	s.compilerPtr.Store(lc)
	return lc, nil
}

func (s *compiledLazyState) preparedIsolatedTables() bool {
	return s != nil && s.isolatedTbl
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
	return s.entry, s.internal
}

func (s *compiledLazyState) reserveBase() (uintptr, error) {
	lc, err := s.ensureCompiler()
	if err != nil || lc == nil {
		return 0, err
	}
	return lc.ReserveBase()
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
	lc, err := s.ensureCompiler()
	if err != nil || lc == nil {
		return err
	}
	_, err = lc.EnsureReachable(roots...)
	return err
}

func (s *compiledLazyState) ensureCompiled1(localIdx int) error {
	if s == nil {
		return nil
	}
	if lc := s.compilerPtr.Load(); lc != nil {
		if lc.IsCompiled(localIdx) {
			return nil
		}
		_, err := lc.EnsureReachable(localIdx)
		return err
	}
	lc, err := s.ensureCompiler()
	if err != nil || lc == nil {
		return err
	}
	_, err = lc.EnsureReachable(localIdx)
	return err
}

func (s *compiledLazyState) ensureCompiledStart(localIdx int) error {
	if s == nil {
		return nil
	}
	lc, err := s.ensureCompiler()
	if err != nil || lc == nil {
		return err
	}
	if lc.IsCompiled(localIdx) {
		return nil
	}
	_, err = lc.EnsureReachableStart(localIdx)
	return err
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
	s.mu.Lock()
	s.closed = true
	s.m = nil
	s.analysis = nil
	lc := s.compilerPtr.Swap(nil)
	s.mu.Unlock()
	if lc == nil {
		return nil
	}
	return lc.Close()
}
