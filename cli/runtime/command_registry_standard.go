// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_minimal

package runtime

import (
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/profiling"
	runtimecommands "github.com/wago-org/wago/cli/runtime/commands"
	branchcmd "github.com/wago-org/wago/cli/runtime/commands/branch"
	diagnosecmd "github.com/wago-org/wago/cli/runtime/commands/diagnose"
	explaincmd "github.com/wago-org/wago/cli/runtime/commands/explain"
	modulecmd "github.com/wago-org/wago/cli/runtime/commands/module"
	plugincmd "github.com/wago-org/wago/cli/runtime/commands/plugin"
	runcmd "github.com/wago-org/wago/cli/runtime/commands/run"
	validatecmd "github.com/wago-org/wago/cli/runtime/commands/validate"
)

func buildCommandRegistry() *command.Cmd {
	environment := commandEnvironment{}
	return profiling.Append(runtimecommands.Registry(
		runcmd.Command(environment),
		plugincmd.Command(environment),
		modulecmd.Command(),
		validatecmd.Command(),
		explaincmd.Command(),
		diagnosecmd.RecordCommand(),
		diagnosecmd.DiagnoseCommand(),
		branchcmd.CheckpointCommand(),
		branchcmd.ForkCommand(),
		branchcmd.DiffCommand(),
	))
}
