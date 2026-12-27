// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !((darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (linux && amd64 && (wago_guardpage || (!tinygo && !wago_target_tinygo && !wago_no_guardpage))) || (wago_guardpage && ((linux && arm64) || (darwin && ((arm64 && tinygo) || (amd64 && !tinygo && !wago_target_tinygo))) || (windows && (amd64 || arm64)))))

package runtime

// GCGuardPageSupported reports whether this build installs the signal handler
// that converts 64 KiB GC null-guard-page faults into TrapNullReference.
const GCGuardPageSupported = false

// RegisterGCGuardCage is a no-op when signal-based guard-page traps are not built.
func RegisterGCGuardCage(uintptr) error { return nil }

// UnregisterGCGuardCage is a no-op when signal-based guard-page traps are not built.
func UnregisterGCGuardCage(uintptr) {}
