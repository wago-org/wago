// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo

package t2

const (
	slabArenaBytes        = 4 << 20  // 4 MiB virtual reservation on TinyGo (lower kernel page-table footprint)
	slabReclaimThreshold  = 16 << 10 // aggressively return physical pages to OS on TinyGo
	coreReclaimThreshold  = 1        // reclaim any touched coreArena sub-region (each sub-region is a full OS page)
	slabUseCoreArena      = true
	maxDenseLivenessWords = 8192 // cap liveIn+liveOut to 128 KiB on TinyGo (saves 264 KiB peak TmpSlab)
)
