// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"sync/atomic"
	"unsafe"
)

// PreparePreparedIntTrap gives direct prepared entries the same stale-trap
// reset as the ordinary wrapper entry. The zero fast path avoids rewriting the
// cold source payload on successful calls; a concurrent interruption remains
// visible to the generated entry poll.
func PreparePreparedIntTrap(trap []byte) {
	if len(trap) < 4 || atomic.LoadUint32((*uint32)(unsafe.Pointer(&trap[0]))) == 0 {
		return
	}
	clearTrapUnlessInterrupted(trap)
}
