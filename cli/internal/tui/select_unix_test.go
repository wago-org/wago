// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !windows

package tui

import (
	"os"
	"testing"
)

func TestIsTerminalFDRejectsDevNullAndPipe(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if isTerminalFD(devNull.Fd()) {
		t.Fatal("/dev/null was misclassified as an interactive terminal")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminalFD(r.Fd()) {
		t.Fatal("pipe was misclassified as an interactive terminal")
	}
}
