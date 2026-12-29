// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !windows

package installer

import (
	"path/filepath"
	"testing"
)

func TestUnixAddPathQuotesFishAndNushellAndRejectsNewlines(t *testing.T) {
	rc := filepath.Join(t.TempDir(), "rc")
	if _, err := addPath("/tmp/bad\ndir", rc, "zsh"); err == nil {
		t.Fatal("addPath accepted newline in binDir")
	}
	if _, err := addPath("/tmp/bad\rdir", rc, "fish"); err == nil {
		t.Fatal("addPath accepted carriage return in binDir")
	}
	if got, want := pathCommandLine("fish", `/tmp/o'ne\two`), `fish_add_path --path '/tmp/o\'ne\\two'`; got != want {
		t.Fatalf("fish path line = %q, want %q", got, want)
	}
	if got, want := pathCommandLine("nu", `/tmp/o'ne\two`), `$env.PATH = ($env.PATH | prepend "/tmp/o'ne\\two")`; got != want {
		t.Fatalf("nu path line (with single quote) = %q, want %q", got, want)
	}
	if got, want := pathCommandLine("nu", `/tmp/plain`), `$env.PATH = ($env.PATH | prepend '/tmp/plain')`; got != want {
		t.Fatalf("nu path line (plain) = %q, want %q", got, want)
	}
}
