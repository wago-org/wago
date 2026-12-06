// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package main

import (
	"encoding/hex"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestDuplicateBodyControl(t *testing.T) {
	// Two () -> i32 functions containing the same i32.const 0 expression.
	data, err := hex.DecodeString("0061736d010000000105016000017f03030200000a0b02040041000b040041000b")
	if err != nil {
		t.Fatal(err)
	}
	m, err := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := countDuplicates(m)
	if err != nil {
		t.Fatal(err)
	}
	if got.Functions != 2 || got.BodyBytes != 6 || got.DuplicateFuncs != 1 || got.DuplicateBytes != 3 {
		t.Fatalf("unexpected census: %+v", got)
	}
	// Changing a local declaration makes the bodies unsuitable for this exact
	// cache even though their expression bytes remain equal.
	m.Code[1].Locals.Runs = []wasm.LocalRun{{Count: 1, Type: wasm.I32}}
	got, err = countDuplicates(m)
	if err != nil || got.DuplicateFuncs != 0 {
		t.Fatalf("local declaration change: %+v, %v", got, err)
	}
}
