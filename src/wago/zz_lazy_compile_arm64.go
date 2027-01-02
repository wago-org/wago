// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && arm64 && !wago_standalone && !wago_standalone_generator && (!tinygo || !wago_minimal)

package wago

import (
	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/arm64"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const lazyCompilationSupported = true
const tierUpCompilationSupported = true

type compiledLazyState struct {
	lc *railshot.LazyCompiler
	tc *railshot.TierUpCompiler
}

func newCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	if !opts.ARM64FeaturesSet {
		opts.ARM64FeaturesSet = true
		opts.ARM64Features = selectedARM64CompileFeatures(shared.ARM64HostFeatures())
	}
	lc, err := railshot.NewLazyCompiler(m, opts, analysis)
	if err != nil {
		return nil, err
	}
	return &compiledLazyState{lc: lc}, nil
}

func newCompiledTierUpState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	if !opts.ARM64FeaturesSet {
		opts.ARM64FeaturesSet = true
		opts.ARM64Features = selectedARM64CompileFeatures(shared.ARM64HostFeatures())
	}
	tc, err := railshot.NewTierUpCompiler(m, opts, analysis)
	if err != nil {
		return nil, err
	}
	return &compiledLazyState{tc: tc}, nil
}

func initDeferredCompiledLazyState(*compiledLazyState, *wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis, []int) (*compiledLazyState, error) {
	return nil, nil
}

func (s *compiledLazyState) isLazyOnly() bool { return s != nil && s.lc != nil }
func (s *compiledLazyState) isTierUp() bool   { return s != nil && s.tc != nil }
func (s *compiledLazyState) hasDeferredStubs() bool {
	if s == nil {
		return false
	}
	if s.tc != nil {
		return s.tc.HasTierUpStubs()
	}
	return s.lc != nil && s.lc.HasDeferredStubs()
}
func (s *compiledLazyState) preparedIsolatedTables() bool {
	if s == nil {
		return false
	}
	if s.tc != nil {
		return s.tc.PreparedIsolatedTables()
	}
	return s.lc != nil && s.lc.PreparedIsolatedTables()
}
func (s *compiledLazyState) compactCode([]byte)             {}
func (s *compiledLazyState) trimAfterMetadata(*wasm.Module) {}
func (s *compiledLazyState) entrySlices() ([]int, []int) {
	if s == nil {
		return nil, nil
	}
	if s.tc != nil {
		return s.tc.EntrySlices()
	}
	if s.lc == nil {
		return nil, nil
	}
	return s.lc.EntrySlices()
}
func (s *compiledLazyState) reserveBase() (uintptr, error) {
	if s == nil {
		return 0, nil
	}
	if s.tc != nil {
		return s.tc.ReserveBase()
	}
	if s.lc == nil {
		return 0, nil
	}
	return s.lc.ReserveBase()
}
func (s *compiledLazyState) publishedSpan() ([]byte, uintptr) {
	if s == nil {
		return nil, 0
	}
	if s.tc != nil {
		return nil, s.tc.Base()
	}
	if s.lc == nil {
		return nil, 0
	}
	return nil, s.lc.Base()
}
func (s *compiledLazyState) usedBytes() int {
	if s == nil {
		return 0
	}
	if s.tc != nil {
		return s.tc.UsedBytes()
	}
	if s.lc == nil {
		return 0
	}
	return s.lc.UsedBytes()
}
func (s *compiledLazyState) isCompiled(localIdx int) bool {
	if s == nil {
		return false
	}
	if s.tc != nil {
		return true
	}
	return s.lc != nil && s.lc.IsCompiled(localIdx)
}
func (s *compiledLazyState) ensureCompiled(roots ...int) error {
	if s == nil || s.lc == nil {
		return nil
	}
	return s.lc.EnsureCompiled(roots...)
}
func (s *compiledLazyState) ensureCompiled1(localIdx int) error {
	if s == nil || s.lc == nil {
		return nil
	}
	return s.lc.EnsureCompiled1(localIdx)
}
func (s *compiledLazyState) ensureCompiledStart(startLocalIdx int) error {
	return s.ensureCompiled1(startLocalIdx)
}
func (s *compiledLazyState) tierUpFunc(localIdx int) (uintptr, error) {
	if s == nil || s.tc == nil {
		return 0, nil
	}
	return s.tc.TierUpFunc(localIdx)
}
func (s *compiledLazyState) compiledCount() int {
	if s == nil {
		return 0
	}
	if s.tc != nil {
		return s.tc.CompiledCount()
	}
	if s.lc == nil {
		return 0
	}
	return s.lc.CompiledCount()
}
func (s *compiledLazyState) close() error {
	if s == nil {
		return nil
	}
	if s.tc != nil {
		return s.tc.Close()
	}
	if s.lc == nil {
		return nil
	}
	return s.lc.Close()
}
