// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Immutable leases exist inside proven call-free loops or across the narrower
// immutable-table call path whose targets reserve every call-safe lease register.
// The process default is opt-in; the per-compilation policy owns each selected state.
var wideScopedLoopConstsEnabled = os.Getenv("WAGO_ARM64_NO_WIDE_SCOPED_CONST") != "1"

var scopedLoopConstsEnabled = os.Getenv("WAGO_ARM64_EXPERIMENT_SCOPED_LOOP_CONST") != "0"

// Keep only the lease metadata in compiler scratch state. A pointer
// to the full function hint view can make scan-local views escape even when the
// optimization is disabled in a particular compilation.
type scopedLoopConstHints struct {
	loopIntConst      [4]int64
	flags             funcHintFlags
	loopIntConstTypes uint8
	loopIntConstCount uint8
}

type scopedLoopConstUses struct {
	hints             *scopedLoopConstHints
	mask              uint8
	blocked           bool
	work              *uint16
	callProof         *fn
	callsPreservePins bool
}

func (u *scopedLoopConstUses) note(op byte, source *wasm.Reader) {
	immediate := *source
	_, _ = u.consume(op, &immediate)
}

const scopedLoopConstWorkLimit = 4096
