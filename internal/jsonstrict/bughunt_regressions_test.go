// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package jsonstrict

import "testing"

func TestValidateTypedJSONRecognizesLiteralDashFieldTag(t *testing.T) {
	type payload struct {
		//lint:ignore SA5008 intentionally tests encoding/json literal "-" field name tag
		Dash    string `json:"-,"`
		Ignored string `json:"-"`
	}
	// Duplicate "-" keys must be detected because json:"-," names the field "-".
	if err := ValidateTypedJSON([]byte(`{"-":"a","-":"b"}`), payload{}); err == nil {
		t.Fatal("ValidateTypedJSON failed to detect duplicate key for json:\"-,\")")
	}
	// Single "-" key with valid value must be accepted.
	if err := ValidateTypedJSON([]byte(`{"-":"ok"}`), payload{}); err != nil {
		t.Fatalf("ValidateTypedJSON rejected valid json:\"-,\" field: %v", err)
	}
}
