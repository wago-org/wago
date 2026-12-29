// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && wago_runtime_no_plugins

package arm64

import (
	"errors"

	plugincodegen "github.com/wago-org/wago/codegen/arm64"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

func pluginARM64Lowering(coreplugins.Instruction) *plugincodegen.Lowering { return nil }

func (f *zT1Body) emitPluginARM64(*plugincodegen.Lowering, []int32, int32, int, []coreplugins.CustomType, *coreplugins.CustomType) error {
	return errors.New("arm64: plugin lowering disabled")
}
