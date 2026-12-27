// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) && !(darwin && ((arm64 && ((!tinygo && !wago_target_tinygo && !wago_no_guardpage) || (tinygo && wago_guardpage))) || (amd64 && wago_guardpage && !tinygo && !wago_target_tinygo))) && !(linux && ((wago_guardpage && (amd64 || arm64)) || (amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage))) && !(windows && (amd64 || arm64) && wago_guardpage)

package runtime

func growGuardedHostView(*JobMemory, int) error { return nil }
