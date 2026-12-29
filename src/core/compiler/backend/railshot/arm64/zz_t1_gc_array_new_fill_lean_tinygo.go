// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && tinygo && wago_lean

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// Keep separate checked constructors and fills in the lean TinyGo profile.
// Other profiles retain the lookahead fusion and its local-storage proof.
type gcArrayNewFillPlan struct {
	forwardRead bool
	deadObject  bool
}

func (f *zT1Body) matchGCArrayNewFill(*wasm.Reader, uint32, wasm.FieldType) (gcArrayNewFillPlan, bool) {
	return gcArrayNewFillPlan{}, false
}
func (*gcArrayNewFillPlan) replaceInitializer(*zT1Body)  {}
func (gcArrayNewFillPlan) finish(*zT1Body, *wasm.Reader) {}
