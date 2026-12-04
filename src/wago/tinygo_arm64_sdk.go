// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && (darwin || linux) && arm64 && scheduler.tasks && (gc.conservative || gc.precise)

package wago

import "runtime"

// Referencing the SDK's symbol rejects unpatched builds at compile time.
func init() { runtime.WagoARM64TaskRuntime() }
