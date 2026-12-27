// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package main

import (
	"runtime"
	"strings"
	"testing"
)

func TestExplainBytesValidatesBeforeCompile(t *testing.T) {
	// Structurally decodable module whose single function declares () -> i32
	// with an empty body (stack underflow, invalid per WebAssembly validation).
	invalid := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x05, 0x01, 0x60, 0x00, 0x01, 0x7f, // type 0: () -> i32
		0x03, 0x02, 0x01, 0x00, // func 0: type 0
		0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b, // code 0: end (missing i32 result)
	}
	_, err := explainBytes(invalid, false, false)
	if err == nil || !strings.HasPrefix(err.Error(), "validate:") {
		t.Fatalf("explainBytes(invalid) error = %v, want validate error", err)
	}

	// Minimal valid module: () -> i32 returning 42.
	valid := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x05, 0x01, 0x60, 0x00, 0x01, 0x7f,
		0x03, 0x02, 0x01, 0x00,
		0x0a, 0x06, 0x01, 0x04, 0x00, 0x41, 0x2a, 0x0b,
	}
	_, err = explainBytes(valid, false, false)
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if err != nil && !strings.Contains(err.Error(), "wago_codegenstats") {
			t.Fatalf("explainBytes(valid) unexpected error: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "does not support architecture") {
		t.Fatalf("explainBytes(valid) on %s error = %v, want unsupported architecture error", runtime.GOARCH, err)
	}
}
