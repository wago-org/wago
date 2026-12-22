// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64) && !tinygo && !wago_target_tinygo

package runtime

// Variables read by sigtrap_{amd64,arm64}.s and resume_sigsegv_linux_{amd64,arm64}.s.
// Kept outside the !wago_standalone_no_plugins files so guardSigHandler links
// cleanly even when the SIGURG scheduler is omitted.
//
//lint:ignore U1000 referenced from assembly
var (
	resumeTriggerPage uintptr
	resumeTriggerPC   uintptr
)

// resumeTriggerInstallHook is populated by guard-page builds to install
// guardSigHandler (which handles resumeTriggerPage inline), or falls back to
// the minimal standalone SIGSEGV resume handler in explicit-bounds builds.
var resumeTriggerInstallHook func() error
