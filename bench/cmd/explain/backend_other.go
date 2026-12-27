// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !amd64 && !arm64

package main

import (
	"fmt"
	"runtime"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func compileExplain(*wasm.Module, bool, bool) (string, error) {
	return "", fmt.Errorf("explain does not support architecture %s", runtime.GOARCH)
}
