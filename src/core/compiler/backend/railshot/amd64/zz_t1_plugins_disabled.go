// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && wago_runtime_no_plugins

package amd64

import (
	"errors"

	plugincodegen "github.com/wago-org/wago/codegen/amd64"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

func pluginAMD64Lowering(coreplugins.Instruction) *plugincodegen.Lowering { return nil }

func (f *zT1Body) emitPluginAMD64(*plugincodegen.Lowering, []int32, int32, int, []coreplugins.CustomType, *coreplugins.CustomType) error {
	return errors.New("amd64: plugin lowering disabled")
}
