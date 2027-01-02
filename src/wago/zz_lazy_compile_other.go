// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !((darwin || linux) && (arm64 || amd64) && !wago_standalone && !wago_standalone_generator && (!tinygo || !wago_minimal))

package wago

import "github.com/wago-org/wago/src/core/compiler/wasm"

const lazyCompilationSupported = false
const tierUpCompilationSupported = false

type compiledLazyState struct{}

func newCompiledLazyState(*wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	return nil, nil
}
func newCompiledTierUpState(*wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis) (*compiledLazyState, error) {
	return nil, nil
}
func initDeferredCompiledLazyState(*compiledLazyState, *wasm.Module, railshotCompileOptions, *wasm.ValidatedModuleAnalysis, []int) (*compiledLazyState, error) {
	return nil, nil
}

func (*compiledLazyState) isLazyOnly() bool             { return false }
func (*compiledLazyState) isTierUp() bool               { return false }
func (*compiledLazyState) hasDeferredStubs() bool       { return false }
func (*compiledLazyState) preparedIsolatedTables() bool { return false }

func (*compiledLazyState) compactCode([]byte)               {}
func (*compiledLazyState) trimAfterMetadata(*wasm.Module)   {}
func (*compiledLazyState) entrySlices() ([]int, []int)      { return nil, nil }
func (*compiledLazyState) reserveBase() (uintptr, error)    { return 0, nil }
func (*compiledLazyState) publishedSpan() ([]byte, uintptr) { return nil, 0 }
func (*compiledLazyState) usedBytes() int                   { return 0 }
func (*compiledLazyState) isCompiled(int) bool              { return false }
func (*compiledLazyState) ensureCompiled(...int) error      { return nil }
func (*compiledLazyState) ensureCompiled1(int) error        { return nil }
func (*compiledLazyState) ensureCompiledStart(int) error    { return nil }
func (*compiledLazyState) tierUpFunc(int) (uintptr, error)  { return 0, nil }
func (*compiledLazyState) compiledCount() int               { return 0 }
func (*compiledLazyState) close() error                     { return nil }

func (c *Compiled) lazyState() *compiledLazyState   { return nil }
func (c *Compiled) isLazy() bool                    { return false }
func (c *Compiled) isTierUp() bool                  { return false }
func (c *Compiled) usesJITArena() bool              { return false }
func (c *Compiled) hasLazyStubs() bool              { return false }
func (c *Compiled) ensureLazyCompiled(...int) error { return nil }
func (c *Compiled) ensureLazyCompiled1(int) error   { return nil }
func (c *Compiled) ensureLazyInitFuncs() error      { return nil }

// LazyCompiledFunctions returns the number of compiled local functions for c.
func (c *Compiled) LazyCompiledFunctions() int {
	if c == nil {
		return 0
	}
	return len(c.Funcs)
}
