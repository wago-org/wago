// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (linux && amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (wago_guardpage && (((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)))

package wago

// guardPageBuilt enables signal-backed bounds checks on supported built-in or
// explicitly tagged targets.
const guardPageBuilt = true
