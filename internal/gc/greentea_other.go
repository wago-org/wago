// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (!arm64 && !amd64) || tinygo

package gc

import "github.com/wago-org/wago/internal/gc/cage"

func computeTodoSIMD(todo, mark, scanned *[cage.BitmapWords]uint64) uint64 {
	return computeTodoPureGo(todo, mark, scanned)
}
