// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package module supports runtime-owned module inspection commands.
package module

import (
	"context"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/ui"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
	runtimeplugin "github.com/wago-org/wago/cli/runtime/internal/plugin"
)

func Compile(file string) (*wago.Runtime, *wago.Module) {
	rt := wago.NewRuntime()
	if set := runtimeplugin.PluginSet(); len(set.Selections) != 0 {
		if err := rt.LoadPlugins(context.Background(), set); err != nil {
			_ = rt.CloseContext(context.Background())
			ui.Fatal("plugins: %v", err)
		}
	}
	src, err := modulefile.Read(file)
	if err != nil {
		_ = rt.CloseContext(context.Background())
		ui.Fatal("%v", err)
	}
	mod, err := rt.Compile(src)
	if err != nil {
		_ = rt.CloseContext(context.Background())
		ui.Fatal("compile: %v", err)
	}
	return rt, mod
}
