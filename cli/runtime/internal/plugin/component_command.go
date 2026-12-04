// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_minimal

package plugin

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/wago-org/wago"
	wagoplugin "github.com/wago-org/wago/plugin"
	"github.com/wago-org/wago/plugin/command"
)

const componentCLIID = "github.com/wago-org/wago/cli-component-command"

type componentCommandConsumer struct {
	ref *wagoplugin.ManyRef[command.Runner]
}

func (c *componentCommandConsumer) Register(reg *wago.Registrar) error {
	var err error
	c.ref, err = wagoplugin.Many(reg, command.Contract)
	return err
}

// RunComponent loads the selected providers, leases their command contract,
// and invokes the single provider that owns this component's command world.
func RunComponent(ctx context.Context, config *wago.RuntimeConfig, args []string, wasm []byte) (code uint32, err error) {
	set := PluginSet()
	spec := command.Contract.Spec()
	selected := make(map[string]bool, len(set.Selections))
	for _, selection := range set.Selections {
		selected[selection.ID] = true
	}
	var owners []string
	for _, provider := range set.Providers {
		if !selected[provider.Definition.ID] {
			continue
		}
		for _, provided := range provider.Definition.Provides {
			if provided == spec {
				owners = append(owners, provider.Definition.ID)
				break
			}
		}
	}
	if len(owners) == 0 {
		return 0, fmt.Errorf("no installed plugin runs components; add a WASI Preview 2 or Preview 3 provider")
	}
	sort.Strings(owners)

	consumer := new(componentCommandConsumer)
	definition := wago.PluginDefinition{
		ID: componentCLIID, Name: "Wago CLI component command", Version: "1.0.0",
		Provenance: wago.PluginProvenance{
			License: "MPL-2.0", Repository: "https://github.com/wago-org/wago",
			Authors: []string{"The Wago authors"},
		},
		Consumes: []wago.ContractRequirement{{ID: spec.ID, Major: spec.Major, Mode: wago.ContractMany}},
	}
	digest, err := wago.DefinitionDigest(definition)
	if err != nil {
		return 0, err
	}
	set.Providers = append(set.Providers, wago.PluginProvider{
		Definition: definition,
		New:        func() wago.Plugin { return consumer },
	})
	set.Selections = append(set.Selections, wago.PluginSelection{
		ID: componentCLIID, DefinitionDigest: digest, Direct: true,
		Contracts: []wago.ContractBinding{{ID: spec.ID, Major: spec.Major, Providers: owners}},
	})
	rt := wago.NewRuntime(wago.WithRuntimeConfig(config), wago.WithGuestArguments(args))
	defer func() { err = errors.Join(err, rt.CloseContext(context.Background())) }()
	if err := rt.LoadPlugins(ctx, set); err != nil {
		return 0, err
	}
	err = consumer.ref.With(func(runners []command.Runner) error {
		var selected command.Runner
		priority, ambiguous := 0, false
		for _, runner := range runners {
			matches, err := runner.Matches(wasm)
			if err != nil {
				return err
			}
			if !matches {
				continue
			}
			rank := 0
			if preferred, ok := runner.(command.PrioritizedRunner); ok {
				rank = preferred.CommandPriority()
			}
			if selected == nil || rank > priority {
				selected, priority, ambiguous = runner, rank, false
			} else if rank == priority {
				ambiguous = true
			}
		}
		if ambiguous {
			return fmt.Errorf("multiple installed plugins match the component command world")
		}
		if selected == nil {
			return fmt.Errorf("no installed plugin matches the component command world")
		}
		var err error
		code, err = selected.RunCommand(ctx, wasm)
		return err
	})
	return code, err
}
