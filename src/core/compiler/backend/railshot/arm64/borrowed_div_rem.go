// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var borrowedDivRemEnabled = os.Getenv("WAGO_ARM64_NO_BORROWED_DIV_REM") != "1" &&
	os.Getenv("WAGO_ARM64_EXPERIMENT_BORROWED_DIV_REM") != "0"

// A caller-provided result register must be honored even when it aliases a
// borrowed source. Move that source into owned storage before reading the next
// operand; condenseInto relies on the requested destination being written.
func (f *fn) readDivRemOperand(e *elem, dest Reg) (Reg, bool) {
	// The inlined tail sink consumes all sources before publishing its result.
	// SDIV/UDIV and MSUB read their operands before writing an aliased target.
	if f.inlineTailLoopFrame != 0 {
		return f.materializeRead(e)
	}
	r, owned := f.materializeRead(e)
	if r != dest {
		return r, owned
	}
	copy := f.allocReg(maskOf(r))
	f.a.MovReg64(copy, r)
	if owned {
		f.release(r)
	}
	f.occupy(e, copy)
	return copy, true
}
