// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo && (windows || (darwin && (wago_target_tinygo || wago_standalone_no_plugins || wago_no_guardpage)) || (linux && (wago_target_tinygo || wago_standalone_no_plugins)))

package runtime

func (e *Engine) enterNativeInt(code, linMem, a0, a1, a2, a3 uintptr) uintptr {
	return enterNativeInt(code, linMem, a0, a1, a2, a3, e.stackTop)
}

func (e *Engine) enterNativeIntLight(code, linMem, a0, a1, a2, a3 uintptr) uintptr {
	return enterNativeIntLight(code, linMem, a0, a1, a2, a3, e.stackTop)
}
