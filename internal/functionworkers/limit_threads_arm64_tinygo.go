// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && scheduler.threads && arm64

package functionworkers

import "runtime"

// Limit returns the CPU count for TinyGo's threads scheduler. TinyGo reports
// GOMAXPROCS as one even though goroutines run on separate native threads.
func Limit() int { return runtime.NumCPU() }
