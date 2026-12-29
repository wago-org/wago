// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package command

import (
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
)

func TestInvocationWantsHelpHandlesLeadingAutomationFlags(t *testing.T) {
	module := &Cmd{
		Name: "module",
		Children: []*Cmd{
			{Name: "exports", Automation: JSONOutput},
		},
	}
	if !InvocationWantsHelp(module, []string{"--json", "exports", "--help"}) {
		t.Fatal("InvocationWantsHelp failed with leading --json before subcommand")
	}
	if !InvocationWantsHelp(module, []string{"-j", "--no-input", "exports", "-h"}) {
		t.Fatal("InvocationWantsHelp failed with multiple leading automation flags")
	}
	if InvocationWantsHelp(module, []string{"--json", "exports", "mod.wasm"}) {
		t.Fatal("InvocationWantsHelp falsely reported help for normal invocation")
	}
}

func TestConfigureAutomationRunsNormalizeBeforeScanningFlags(t *testing.T) {
	t.Cleanup(automation.Reset)
	automation.Reset()
	cmd := &Cmd{
		Name:       "validate",
		Automation: JSONOutput,
		Flags:      []Flag{{Name: "parallel", Short: "p", Arg: "[workers]"}},
		Normalize: func(args []string) ([]string, error) {
			out := make([]string, 0, len(args))
			for _, arg := range args {
				if arg == "-p" {
					out = append(out, "--parallel=auto")
					continue
				}
				out = append(out, arg)
			}
			return out, nil
		},
	}
	ConfigureAutomation(cmd, []string{"-p", "--json", "mod.wasm"})
	if !automation.JSON() {
		t.Fatal("ConfigureAutomation let -p swallow --json")
	}
}
