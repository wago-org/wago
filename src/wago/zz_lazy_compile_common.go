// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && (arm64 || amd64) && !wago_standalone && !wago_standalone_generator && (!tinygo || !wago_minimal)

package wago

func (c *Compiled) lazyState() *compiledLazyState {
	if c == nil {
		return nil
	}
	if indexes := c.loadCompileIndexes(); indexes != nil {
		return indexes.lazy
	}
	return nil
}

// isLazy reports whether c uses toggleable branch-bounded lazy compilation.
func (c *Compiled) isLazy() bool {
	s := c.lazyState()
	return s != nil && s.isLazyOnly()
}

// isTierUp reports whether c uses eager T1 + hot-function T3 tier-up.
func (c *Compiled) isTierUp() bool {
	s := c.lazyState()
	return s != nil && s.isTierUp()
}

// usesJITArena reports whether c's native code lives in a contiguous JITArena
// (either lazy compilation or eager T1 + hot-function tier-up) rather than c.code.
func (c *Compiled) usesJITArena() bool {
	return c.lazyState() != nil
}

// hasLazyStubs reports whether c has deferred functions behind immutable
// lazy-compilation dispatch stubs that may park via the sync host-control frame.
func (c *Compiled) hasLazyStubs() bool {
	lazy := c.lazyState()
	return lazy != nil && lazy.hasDeferredStubs()
}

func (c *Compiled) ensureLazyCompiled(roots ...int) error {
	if len(roots) == 0 {
		return nil
	}
	lazy := c.lazyState()
	if lazy == nil {
		return nil
	}
	return lazy.ensureCompiled(roots...)
}

func (c *Compiled) ensureLazyCompiled1(localIdx int) error {
	if lazy := c.lazyState(); lazy != nil {
		return lazy.ensureCompiled1(localIdx)
	}
	return nil
}

// ensureLazyInitFuncs ensures the start function (if local) and TableInitFunc
// (if local) are compiled before Instantiate executes them. Table element
// targets remain deferred behind immutable stubs until actually invoked.
func (c *Compiled) ensureLazyInitFuncs() error {
	if !c.isLazy() {
		return nil
	}
	var roots []int
	if c.HasStart && !c.StartIsImport {
		roots = append(roots, c.StartLocalFunc)
	}
	if c.HasTableInitFunc && int(c.TableInitFunc) >= c.NumImports {
		roots = append(roots, int(c.TableInitFunc)-c.NumImports)
	}
	if len(roots) == 0 {
		return nil
	}
	return c.ensureLazyCompiled(roots...)
}

// LazyCompiledFunctions returns the number of local functions compiled so far
// for a lazy module (or len(Funcs) for an eager module).
func (c *Compiled) LazyCompiledFunctions() int {
	if c == nil {
		return 0
	}
	if lazy := c.lazyState(); lazy != nil {
		return lazy.compiledCount()
	}
	return len(c.Funcs)
}
