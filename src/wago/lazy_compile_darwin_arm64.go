// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_standalone && !wago_standalone_generator

package wago

import (
	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/arm64"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	wruntime "github.com/wago-org/wago/src/core/runtime"
)

const lazyCompilationSupported = true

type compiledLazyState struct {
	compiler *railshot.LazyCompiler
	coldSlab *wruntime.ColdSlab
}

func newCompiledLazyState(m *wasm.Module, opts railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	// Defer sidetable and codegen work strictly to functions that are actually
	// invoked so Compile() allocates O(1) compiler scratch and zero dead-function
	// metadata.
	lc, err := railshot.NewLazyCompiler(m, opts, nil, analysis)
	if err != nil {
		return nil, err
	}
	return &compiledLazyState{
		compiler: lc,
	}, nil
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
	if s == nil {
		return nil
	}
	var firstErr error
	if s.compiler != nil {
		if err := s.compiler.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.compiler = nil
	}
	if s.coldSlab != nil {
		if err := s.coldSlab.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.coldSlab = nil
	}
	return firstErr
}
