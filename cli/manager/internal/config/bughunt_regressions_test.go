// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestZshCompletionHonorsZDOTDIRAndFallsBackToFilesOnEmptyCandidates(t *testing.T) {
	zdotdir := t.TempDir()
	t.Setenv("ZDOTDIR", zdotdir)
	rc, err := shellRC("zsh")
	if err != nil {
		t.Fatal(err)
	}
	wantRC := filepath.Join(zdotdir, ".zshrc")
	if rc != wantRC {
		t.Fatalf("shellRC(zsh) = %q, want %q", rc, wantRC)
	}

	script, err := Completion("zsh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "if [[ -n $output ]]") {
		t.Fatalf("zsh completion missing non-empty output check:\n%s", script)
	}

	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	// Put a stub wago binary that emits empty completion output first on PATH
	// because zsh uses `command wago`, which bypasses shell functions.
	stubDir := t.TempDir()
	stubWago := filepath.Join(stubDir, "wago")
	if err := os.WriteFile(stubWago, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	testScript := `
compinit() { :; }
compdef() { :; }
compadd() { print -r -- "COMPADD:$*"; }
_files() { print -r -- "FALLBACK_FILES"; }
` + script + `
words=(wago run "")
_wago
`
	cmd := exec.Command(zsh, "-f", "-c", testScript)
	cmd.Env = append(os.Environ(), "PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("zsh execution failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "FALLBACK_FILES" {
		t.Fatalf("empty zsh completion output = %q, want FALLBACK_FILES", got)
	}
}
