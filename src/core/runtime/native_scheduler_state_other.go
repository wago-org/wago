// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)) && !(((darwin && arm64 && !wago_no_guardpage) || (linux && (amd64 || arm64))) && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins)

package runtime

const engineActivationReserveBytes = 0

func (e *Engine) registerNativeActivation()   {}
func (e *Engine) unregisterNativeActivation() {}

func (e *Engine) enterNative(code, serArgs, linMem, trap, results uintptr) {
	enterNative(code, serArgs, linMem, trap, results, e.stackTop)
}

func (e *Engine) resumeNative(ctrl, stackTop uintptr) {
	resumeNative(ctrl, stackTop)
}
