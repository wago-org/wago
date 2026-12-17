// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !((darwin && (arm64 || amd64) && (!tinygo || !wago_minimal)) || (linux && (((arm64 || amd64) && (!tinygo || !wago_minimal)) || (riscv64 && !tinygo && !wago_target_tinygo)))) || wago_standalone || wago_standalone_generator

package wago

import "github.com/wago-org/wago/src/core/compiler/wasm"

const lazyCompilationSupported = false

type compiledLazyState struct{}

func newCompiledLazyState(*wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	return nil, nil
}
func initDeferredCompiledLazyState(*compiledLazyState, *wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis, bool, []int) *compiledLazyState {
	return nil
}

func newDeferredCompiledLazyState(*wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis, bool) *compiledLazyState {
	return nil
}

func (*compiledLazyState) preparedIsolatedTables() bool { return false }

func (*compiledLazyState) compactCode([]byte)             {}
func (*compiledLazyState) trimAfterMetadata(*wasm.Module) {}
func (*compiledLazyState) entrySlices() ([]int, []int)    { return nil, nil }
func (*compiledLazyState) reserveBase() (uintptr, error)  { return 0, nil }
func (*compiledLazyState) usedBytes() int                 { return 0 }
func (*compiledLazyState) ensureCompiled(...int) error    { return nil }
func (*compiledLazyState) ensureCompiled1(int) error      { return nil }
func (*compiledLazyState) ensureCompiledStart(int) error  { return nil }
func (*compiledLazyState) compiledCount() int             { return 0 }
func (*compiledLazyState) close() error                   { return nil }
