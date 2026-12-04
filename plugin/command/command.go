// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package command defines a plugin contract for Component Model commands.
package command

import (
	"context"

	"github.com/wago-org/wago/plugin"
)

// Runner identifies and executes a supported Component Model command world.
type Runner interface {
	// Matches inspects component metadata without running guest code.
	Matches(wasm []byte) (bool, error)
	// Run returns the guest exit status or an error if execution trapped.
	RunCommand(ctx context.Context, wasm []byte) (uint32, error)
}

// PrioritizedRunner may prefer a command world when a component exports
// multiple versions. An ordinary Runner has priority zero.
type PrioritizedRunner interface {
	Runner
	CommandPriority() int
}

// Contract is consumed by the Wago CLI when running a component binary.
var Contract = plugin.NewContract[Runner]("github.com/wago-org/wago/component-command", 1)
