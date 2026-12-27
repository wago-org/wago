// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

// Unix's syscall mapper owns the original slice until Munmap succeeds.
func closeOwnedMapping(mem *[]byte, base, size uintptr) error {
	if base != 0 {
		old := *mem
		*mem = nil
		err := munmapRange(base, size)
		if err != nil {
			*mem = old
		}
		return err
	}
	err := munmap(*mem)
	if err == nil {
		*mem = nil
	}
	return err
}
