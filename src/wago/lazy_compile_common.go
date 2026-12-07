// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

// isLazy reports whether c uses Railshot v2 on-demand per-function compilation.
func (c *Compiled) isLazy() bool {
	if c == nil {
		return false
	}
	cc := c.loadCodeCache()
	return cc != nil && cc.lazy != nil
}

// ensureLazyCompiled compiles local function roots (and any uncompiled direct
// callees) on demand into c's contiguous MAP_JIT Arena B.
func (c *Compiled) ensureLazyCompiled(roots ...int) error {
	if c == nil || len(roots) == 0 {
		return nil
	}
	cc := c.loadCodeCache()
	if cc == nil || cc.lazy == nil {
		return nil
	}
	return cc.lazy.ensureCompiled(roots...)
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
	cc := c.loadCodeCache()
	if cc != nil && cc.lazy != nil {
		return cc.lazy.compiledCount()
	}
	return len(c.Funcs)
}
