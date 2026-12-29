// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package plugin owns the strict plugin graph, review, build, and invocation
// boundary for the Wago manager.
package plugin

import (
	"context"
	"strings"

	"github.com/wago-org/wago/cli/internal/project"
	pluginbuild "github.com/wago-org/wago/cli/manager/internal/plugin/build"
)

type AddRequest struct {
	Context         context.Context
	Modules         []string
	Global, Local   bool
	Force, Verbose  bool
	Authorities     []string
	GrantAll        bool
	DenyAll         bool
	AcceptContracts bool
	Scopes          map[string]map[string]project.AuthorityScope
}

type MutationRequest struct {
	Context         context.Context
	Name            string
	Global, Local   bool
	Force           bool
	Verbose         bool
	Authorities     []string
	GrantAll        bool
	DenyAll         bool
	AcceptContracts bool
	Scopes          map[string]map[string]project.AuthorityScope
}

type StandaloneInputs struct{ Build pluginbuild.Input }

var configuredManagerVersion = "0.0.0"

func ConfigureManagerVersion(version string) {
	if version != "" {
		configuredManagerVersion = version
	}
}

func managerVersion() string { return configuredManagerVersion }

func Add(request AddRequest) {
	pkgAddMany(request.Modules, pkgOpts{
		ctx: request.Context, global: mustMutationScope(request.Global, request.Local), force: request.Force, verbose: request.Verbose,
		authorities: request.Authorities, grantAll: request.GrantAll, denyAll: request.DenyAll, acceptContracts: request.AcceptContracts,
		scopes: request.Scopes,
	})
}

func Remove(request MutationRequest) {
	pkgRemove(strings.TrimSpace(request.Name), pkgOpts{
		ctx: request.Context, global: mustMutationScope(request.Global, request.Local),
		acceptContracts: request.AcceptContracts,
	})
}

func Grant(request MutationRequest) {
	pkgGrant(request.Context, request.Name, mustMutationScope(request.Global, request.Local), request.Authorities, request.GrantAll, request.DenyAll, request.Scopes)
}

func Update(request MutationRequest) {
	pkgUpdate(strings.TrimSpace(request.Name), pkgOpts{
		ctx: request.Context, global: mustMutationScope(request.Global, request.Local), force: request.Force, verbose: request.Verbose,
		authorities: request.Authorities, grantAll: request.GrantAll, denyAll: request.DenyAll,
		acceptContracts: request.AcceptContracts, scopes: request.Scopes,
	})
}

func CheckOutdated(request MaintenanceRequest)  { Outdated(request) }
func ShowTree(request MaintenanceRequest)       { Tree(request) }
func RebuildRuntime(request MaintenanceRequest) { Rebuild(request) }

func mustMutationScope(global, local bool) bool {
	useGlobal, err := project.MutationGlobal(global, local)
	if err != nil {
		fatal("plugin: %v", err)
	}
	return useGlobal
}

func RuntimeBinary() (string, bool, error) { return pluginRuntimeBinary() }

func PrepareStandalone(buildDir string, verbose bool) (StandaloneInputs, error) {
	environment, err := resolvePluginEnvironment()
	if err != nil {
		return StandaloneInputs{}, err
	}
	if environment.scope == "bare" || len(environment.dependencies) == 0 {
		return StandaloneInputs{Build: pluginbuild.Input{}}, pluginbuild.EnsureModule(buildDir)
	}
	var input pluginbuild.Input
	err = withPluginRuntimeLock(context.Background(), environment.manifestDir, func(mutation *project.Mutation) error {
		manifest, err := mutation.ReadManifest()
		if err != nil {
			return err
		}
		requirements, err := project.RequirementsFromManifest(manifest)
		if err != nil {
			return err
		}
		if len(requirements) == 0 {
			return pluginbuild.EnsureModule(buildDir)
		}
		lock, err := mutation.ReadLock()
		if err != nil {
			return err
		}
		if err := project.ValidateLockedResolution(requirements, lock); err != nil {
			return err
		}
		built, err := pluginbuild.InputFromLock(lock)
		if err != nil {
			return err
		}
		if err := pluginbuild.RejectLockedSourceReplacements(buildDir, built.Sources); err != nil {
			return err
		}
		if err := pluginbuild.EnsureModule(buildDir); err != nil {
			return err
		}
		if err := pluginbuild.RejectLockedSourceReplacements(buildDir, built.Sources); err != nil {
			return err
		}
		for _, source := range built.Sources {
			if err := pluginbuild.Get(buildDir, source.Module+"@"+source.Version, verbose); err != nil {
				return err
			}
		}
		if err := pluginbuild.RunGo(buildDir, verbose, "mod", "verify"); err != nil {
			return err
		}
		if err := verifySourceChecksums(buildDir, built.Sources); err != nil {
			return err
		}
		input = built
		return nil
	})
	if err != nil {
		return StandaloneInputs{}, err
	}
	return StandaloneInputs{Build: input}, nil
}

func Select(global, local, bare bool) error { return project.SelectScope(global, local, bare) }

func plural(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}
