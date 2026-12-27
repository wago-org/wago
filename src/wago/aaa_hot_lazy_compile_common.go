// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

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

// isLazy reports whether c uses Railshot v2 on-demand per-function compilation.
func (c *Compiled) isLazy() bool {
	return c.lazyState() != nil
}

// ensureLazyCompiled compiles local function roots (and any uncompiled direct
// callees) on demand into c's contiguous MAP_JIT Arena B.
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

// ensureLazyCompiled1 is the zero-allocation single-root fast path used on hot
// invocation entrypoints.
func (c *Compiled) ensureLazyCompiled1(localIdx int) error {
	if lazy := c.lazyState(); lazy != nil {
		return lazy.ensureCompiled1(localIdx)
	}
	return nil
}

// ensureLazyInitFuncs compiles any local functions needed during Instantiate:
// the module start function (if local) and any local functions placed in tables
// via TableInitFunc or element segments. Modules without start/elements compile
// zero functions at Instantiate time.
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
	for i := range c.extraTables {
		if c.extraTables[i].HasInitFunc && int(c.extraTables[i].InitFunc) >= c.NumImports {
			roots = append(roots, int(c.extraTables[i].InitFunc)-c.NumImports)
		}
	}
	appendElem := func(elems []ElemInit) {
		for i := range elems {
			for _, v := range elems[i].Values {
				if !v.Null && !v.HasGlobal && !v.I31Wrap && len(v.Expr) == 0 && int(v.FuncIndex) >= c.NumImports {
					roots = append(roots, int(v.FuncIndex)-c.NumImports)
				}
			}
		}
	}
	appendElem(c.Elems)
	appendElem(c.passiveElems)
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
