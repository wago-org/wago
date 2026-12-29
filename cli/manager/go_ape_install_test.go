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

func TestEnsureGoApeInstalledPromptFlow(t *testing.T) {
	origFind := findGoApeTool
	origInstall := installGoApeTool
	origTTY := goApeStdinIsTTY
	origPrompt := promptInstallGoApe
	t.Cleanup(func() {
		findGoApeTool = origFind
		installGoApeTool = origInstall
		goApeStdinIsTTY = origTTY
		promptInstallGoApe = origPrompt
		automation.Reset()
	})

	t.Run("already installed skips prompt", func(t *testing.T) {
		prompted := false
		findGoApeTool = func() (string, bool) { return "/usr/local/bin/go-ape", true }
		promptInstallGoApe = func() bool { prompted = true; return false }
		if err := ensureGoApeInstalled(false); err != nil {
			t.Fatalf("ensureGoApeInstalled: %v", err)
		}
		if prompted {
			t.Fatal("should not prompt when go-ape is already installed")
		}
	})

	t.Run("non-interactive returns install hint without prompting", func(t *testing.T) {
		prompted := false
		findGoApeTool = func() (string, bool) { return "", false }
		goApeStdinIsTTY = func() bool { return false }
		promptInstallGoApe = func() bool { prompted = true; return true }
		err := ensureGoApeInstalled(false)
		if err == nil || !strings.Contains(err.Error(), "go install github.com/JairusSW/go-ape/cmd/go-ape@latest") {
			t.Fatalf("expected install hint error, got: %v", err)
		}
		if prompted {
			t.Fatal("should not prompt when stdin is not a TTY")
		}
	})

	t.Run("interactive decline aborts cleanly", func(t *testing.T) {
		installed := false
		findGoApeTool = func() (string, bool) { return "", false }
		goApeStdinIsTTY = func() bool { return true }
		promptInstallGoApe = func() bool { return false }
		installGoApeTool = func(bool) (string, error) { installed = true; return "", nil }
		err := ensureGoApeInstalled(false)
		if err == nil || !strings.Contains(err.Error(), "go install github.com/JairusSW/go-ape/cmd/go-ape@latest") {
			t.Fatalf("expected decline error with install hint, got: %v", err)
		}
		if installed {
			t.Fatal("should not install when user declines")
		}
	})

	t.Run("interactive accept installs go-ape", func(t *testing.T) {
		installed := false
		findGoApeTool = func() (string, bool) { return "", false }
		goApeStdinIsTTY = func() bool { return true }
		promptInstallGoApe = func() bool { return true }
		installGoApeTool = func(bool) (string, error) { installed = true; return "/tmp/go-ape", nil }
		if err := ensureGoApeInstalled(false); err != nil {
			t.Fatalf("ensureGoApeInstalled accept: %v", err)
		}
		if !installed {
			t.Fatal("expected installGoApeTool to be invoked")
		}
	})

	t.Run("picker defaults to Yes with install command description", func(t *testing.T) {
		p := goApeInstallPicker()
		if got := p.Selected(); got != "yes" {
			t.Fatalf("default picker selection = %q, want yes", got)
		}
		frame := p.Frame()
		for _, want := range []string{"go-ape is required for APE builds. Install it now?", "› ◉ Yes", "○ No", "go install github.com/JairusSW/go-ape/cmd/go-ape@latest"} {
			if !strings.Contains(frame, want) {
				t.Fatalf("picker frame missing %q:\n%s", want, frame)
			}
		}
	})
}
