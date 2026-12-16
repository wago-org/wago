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

type compiledLazyState struct {
	compiler *railshot.LazyCompiler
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
	return &compiledLazyState{compiler: lc}, nil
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
	// Release module sections already extracted into *Compiled metadata so
	// lazy compilation does not pin duplicate Go-heap slices.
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
