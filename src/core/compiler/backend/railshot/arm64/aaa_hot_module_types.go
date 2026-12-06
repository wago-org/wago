// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) globalType(index uint32) (wasm.GlobalType, bool) {
	if f.sc != nil && f.sc.moduleTypes.valid {
		if int(index) >= len(f.sc.moduleTypes.globals) {
			return wasm.GlobalType{}, false
		}
		return f.sc.moduleTypes.globals[index], true
	}
	return f.m.GlobalTypeByIndex(index)
}

func (f *fn) functionSignature(index uint32) (*wasm.CompType, bool) {
	if f.sc != nil && f.sc.moduleTypes.valid {
		c := &f.sc.moduleTypes
		if uint64(index) >= uint64(c.funcCount) {
			return f.m.LocalFuncType(int(uint64(index) - uint64(c.funcCount)))
		}
		if c.funcsContiguous {
			return f.m.ImportFuncType(c.funcStart + int(index))
		}
	}
	return f.m.FuncSignature(index)
}
