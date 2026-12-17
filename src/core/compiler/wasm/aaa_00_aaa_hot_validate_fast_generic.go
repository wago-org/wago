// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !arm64 && !amd64 && !tinygo

package wasm

type fastValidateModuleTables struct {
	addrEff effectValue
	ready   bool
}

func (t *fastValidateModuleTables) release() {}

func acquireFastValidateTables() *fastValidateModuleTables { return nil }

func (v *moduleValidator) prepareFastValidateTables(t *fastValidateModuleTables) {
	if properties, ok := v.memoryProperties(0); ok {
		t.addrEff = effectI32
		if properties&externTypeAddr64 != 0 {
			t.addrEff = effectI64
		}
	}
	t.ready = true
}

func (v *moduleValidator) tryValidateFuncFast(*Func, *CompType, *scalarRunScratch, *fastValidateModuleTables) (ValidatedFuncFlags, bool) {
	return 0, false
}
