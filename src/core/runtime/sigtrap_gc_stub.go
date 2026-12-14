// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !((darwin && arm64 && !tinygo && !wago_target_tinygo) || (linux && amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (wago_guardpage && ((linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && (amd64 || arm64)))))

package runtime

// RegisterGCGuardCage is a no-op when signal-based guard-page traps are not built.
func RegisterGCGuardCage(uintptr) error { return nil }

// UnregisterGCGuardCage is a no-op when signal-based guard-page traps are not built.
func UnregisterGCGuardCage(uintptr) {}
