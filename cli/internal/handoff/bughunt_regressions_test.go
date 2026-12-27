// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package handoff

import (
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
)

func TestRuntimeCommandsParallelDoesNotSwallowHelpOrJSON(t *testing.T) {
	t.Cleanup(automation.Reset)
	root := &command.Cmd{Name: "wago", Children: RuntimeCommands()}
	run := root.Child("run")
	if !command.InvocationWantsHelp(run, []string{"-p", "--help"}) {
		t.Fatal("run -p --help was swallowed by -p")
	}
	validate := root.Child("validate")
	if !command.InvocationWantsHelp(validate, []string{"-p", "--help"}) {
		t.Fatal("validate -p --help was swallowed by -p")
	}
	automation.Reset()
	command.ConfigureAutomation(validate, []string{"-p", "--json", "mod.wasm"})
	if !automation.JSON() {
		t.Fatal("validate -p --json let -p swallow --json")
	}
}
