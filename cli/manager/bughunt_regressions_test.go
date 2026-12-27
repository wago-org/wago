// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package manager

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/project"
)

func TestCommandFromSpecNormalizesParallelFlag(t *testing.T) {
	t.Cleanup(automation.Reset)
	spec := command.CommandSpec{
		Name: "validate",
		Flags: []command.FlagSpec{
			{Name: "parallel", Short: "p", Type: "value", Value: "[workers]"},
			{Name: "json", Short: "j", Type: "boolean", Summary: "emit machine-readable JSON"},
		},
	}
	cmd := commandFromSpec(spec)
	if !command.InvocationWantsHelp(cmd, []string{"-p", "--help"}) {
		t.Fatal("commandFromSpec validate let -p swallow --help")
	}
	automation.Reset()
	command.ConfigureAutomation(cmd, []string{"-p", "--json", "mod.wasm"})
	if !automation.JSON() {
		t.Fatal("commandFromSpec validate let -p swallow --json")
	}
}

func TestResolvePluginUpdateScopeRejectsLocalWithoutManifest(t *testing.T) {
	localDir := t.TempDir()
	globalDir := t.TempDir()
	if _, _, _, err := resolvePluginUpdateScope(false, true, localDir, globalDir); err == nil {
		t.Fatal("resolvePluginUpdateScope accepted --local when no local wago.json exists")
	}
	// Auto scope falls back to global when no local manifest exists.
	useGlobal, useLocal, source, err := resolvePluginUpdateScope(false, false, localDir, globalDir)
	if err != nil || !useGlobal || useLocal || source != globalDir {
		t.Fatalf("auto scope without local manifest = (%v, %v, %q, %v)", useGlobal, useLocal, source, err)
	}
	// With local wago.json present, --local succeeds.
	if err := os.WriteFile(filepath.Join(localDir, project.File), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	useGlobal, useLocal, source, err = resolvePluginUpdateScope(false, true, localDir, globalDir)
	if err != nil || useGlobal || !useLocal || source != localDir {
		t.Fatalf("--local with manifest = (%v, %v, %q, %v)", useGlobal, useLocal, source, err)
	}
}
