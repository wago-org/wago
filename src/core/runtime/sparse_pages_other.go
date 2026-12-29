// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !linux || (!amd64 && !arm64 && !(riscv64 && !tinygo && !wago_target_tinygo))

package runtime

func preferSmallLinearPages([]byte, int) {}
func preferSmallStackPages([]byte)       {}
func preferSmallCodePages([]byte)        {}

func prepareReusedLinearPages([]byte, int) {}

func reclaimSmallLinearPages([]byte) bool { return false }

func reclaimSparseLinearPages([]byte, int) bool { return false }
