// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_minimal

package plugin

import (
	"context"
	"errors"

	"github.com/wago-org/wago"
)

func RunComponent(context.Context, *wago.RuntimeConfig, []string, []byte) (uint32, error) {
	return 0, errors.New("component commands require a runtime with WASI component providers")
}
