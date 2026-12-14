// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package imports defines wago module imports.
package imports

import (
	"context"
	"fmt"
	"strings"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/ui"
	runtimemodule "github.com/wago-org/wago/cli/runtime/internal/module"
)

func Command() *command.Cmd {
	return &command.Cmd{
		Name: "imports", Summary: "list a module's imports (resolved vs plugins)", Args: "<file>",
		Automation: command.JSONOutput,
		Run:        run,
	}
}

func run(c *command.Ctx) {
	rt, mod := runtimemodule.Compile(c.One("<file>"))
	defer func() { _ = rt.CloseContext(context.Background()) }()
	defer mod.Close()
	imports := mod.Imports()
	if automation.JSON() {
		type report struct {
			Module     string   `json:"module"`
			Name       string   `json:"name"`
			Kind       string   `json:"kind"`
			Index      int      `json:"index"`
			Params     []string `json:"params,omitempty"`
			Results    []string `json:"results,omitempty"`
			Capability string   `json:"capability,omitempty"`
			Docs       string   `json:"docs,omitempty"`
			Provided   bool     `json:"provided"`
		}
		reports := make([]report, 0, len(imports))
		for _, spec := range imports {
			current := report{Module: spec.Module, Name: spec.Name, Kind: spec.Kind.String(), Index: spec.Index, Docs: spec.Docs, Provided: spec.Provided}
			for _, valueType := range spec.Params {
				current.Params = append(current.Params, valueType.String())
			}
			for _, valueType := range spec.Results {
				current.Results = append(current.Results, valueType.String())
			}
			if spec.HasCapability {
				current.Capability = string(spec.Capability)
			}
			reports = append(reports, current)
		}
		ui.PrintJSON(reports)
		return
	}
	if len(imports) == 0 {
		fmt.Println(ui.Dim("module has no imports"))
		return
	}
	fmt.Printf("%s\n", ui.Bold("imports:"))
	for _, spec := range imports {
		mark := ui.Red("unresolved")
		if spec.Provided {
			mark = ui.Cyan("provided")
		}
		line := fmt.Sprintf("  %s  %s  %s", spec.Key(), ui.Dim(spec.Kind.String()), mark)
		if spec.Kind == wago.ImportFunc && (len(spec.Params) > 0 || len(spec.Results) > 0) {
			line += "  " + ui.Dim(signature(spec.Params, spec.Results))
		}
		if spec.HasCapability {
			line += "  " + ui.Dim("["+string(spec.Capability)+"]")
		}
		fmt.Println(line)
	}
}

func signature(params, results []wago.ValType) string {
	ps := make([]string, len(params))
	for i, p := range params {
		ps[i] = p.String()
	}
	sig := "(" + strings.Join(ps, ", ") + ")"
	if len(results) == 0 {
		return sig
	}
	rs := make([]string, len(results))
	for i, result := range results {
		rs[i] = result.String()
	}
	return sig + " -> " + strings.Join(rs, ", ")
}
