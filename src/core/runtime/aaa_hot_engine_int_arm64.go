// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo && (linux || darwin || windows)

package runtime

// EnterPreparedIntPreboundContextBounded reads immutable entry state from call
// while keeping per-invocation arguments in the Go ABI frame.
func (*Engine) EnterPreparedIntPreboundContextBounded(call *PreparedIntCall, a0, a1, a2, a3 uint64) uint64 {
	return uint64(enterNativeIntPreboundContextRaw(call, uintptr(a0), uintptr(a1), uintptr(a2), uintptr(a3)))
}

func (*Engine) EnterPreparedIntPreboundContextBounded1(call *PreparedIntCall, a0 uint64) uint64 {
	return uint64(enterNativeIntPrebound1Raw(call, uintptr(a0)))
}

func (*Engine) EnterPreparedIntLeaf1(code uintptr, a0 uint64) uint64 {
	return uint64(enterNativeIntLeaf1Raw(code, uintptr(a0)))
}

func PreparedIntTrapCode(trap []byte) TrapCode {
	if len(trap) < 4 {
		return TrapNone
	}
	return TrapCode(loadTrap(trap))
}
