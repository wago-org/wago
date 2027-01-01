// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !tinygo

package t2

const (
	slabArenaBytes        = 16 << 20  // 16 MiB virtual reservation (0 RSS until touched)
	slabReclaimThreshold  = 512 << 10 // avoid per-function madvise thrashing on standard Go; ReleaseFunc reclaims at module end
	coreReclaimThreshold  = 512 << 10
	slabUseCoreArena      = true
	maxDenseLivenessWords = 131072
)
