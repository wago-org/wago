// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package manager

import (
	"strings"
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
)

func TestEnsureGapeInstalledPromptFlow(t *testing.T) {
	origFind := findGapeTool
	origInstall := installGapeTool
	origTTY := gapeStdinIsTTY
	origPrompt := promptInstallGape
	t.Cleanup(func() {
		findGapeTool = origFind
		installGapeTool = origInstall
		gapeStdinIsTTY = origTTY
		promptInstallGape = origPrompt
		automation.Reset()
	})

	t.Run("already installed skips prompt", func(t *testing.T) {
		prompted := false
		findGapeTool = func() (string, bool) { return "/usr/local/bin/gape", true }
		promptInstallGape = func() bool { prompted = true; return false }
		if err := ensureGapeInstalled(false); err != nil {
			t.Fatalf("ensureGapeInstalled: %v", err)
		}
		if prompted {
			t.Fatal("should not prompt when gape is already installed")
		}
	})

	t.Run("non-interactive returns install hint without prompting", func(t *testing.T) {
		prompted := false
		findGapeTool = func() (string, bool) { return "", false }
		gapeStdinIsTTY = func() bool { return false }
		promptInstallGape = func() bool { prompted = true; return true }
		err := ensureGapeInstalled(false)
		if err == nil || !strings.Contains(err.Error(), "go install github.com/JairusSW/gape/cmd/gape@latest") {
			t.Fatalf("expected install hint error, got: %v", err)
		}
		if prompted {
			t.Fatal("should not prompt when stdin is not a TTY")
		}
	})

	t.Run("interactive decline aborts cleanly", func(t *testing.T) {
		installed := false
		findGapeTool = func() (string, bool) { return "", false }
		gapeStdinIsTTY = func() bool { return true }
		promptInstallGape = func() bool { return false }
		installGapeTool = func(bool) (string, error) { installed = true; return "", nil }
		err := ensureGapeInstalled(false)
		if err == nil || !strings.Contains(err.Error(), "go install github.com/JairusSW/gape/cmd/gape@latest") {
			t.Fatalf("expected decline error with install hint, got: %v", err)
		}
		if installed {
			t.Fatal("should not install when user declines")
		}
	})

	t.Run("interactive accept installs gape", func(t *testing.T) {
		installed := false
		findGapeTool = func() (string, bool) { return "", false }
		gapeStdinIsTTY = func() bool { return true }
		promptInstallGape = func() bool { return true }
		installGapeTool = func(bool) (string, error) { installed = true; return "/tmp/gape", nil }
		if err := ensureGapeInstalled(false); err != nil {
			t.Fatalf("ensureGapeInstalled accept: %v", err)
		}
		if !installed {
			t.Fatal("expected installGapeTool to be invoked")
		}
	})

	t.Run("picker defaults to Yes with install command description", func(t *testing.T) {
		p := gapeInstallPicker()
		if got := p.Selected(); got != "yes" {
			t.Fatalf("default picker selection = %q, want yes", got)
		}
		frame := p.Frame()
		for _, want := range []string{"gape is required for APE builds. Install it now?", "› ◉ Yes", "○ No", "go install github.com/JairusSW/gape/cmd/gape@latest"} {
			if !strings.Contains(frame, want) {
				t.Fatalf("picker frame missing %q:\n%s", want, frame)
			}
		}
	})
}
