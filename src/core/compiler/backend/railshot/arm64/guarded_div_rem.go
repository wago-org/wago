// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var guardedDivRemEnabled = true

func (f *fn) emitGuardedDivRem(r *wasm.Reader, branchEnd int, ends [4]int) (bool, error) {
	if err := f.opBr(r, true); err != nil {
		return true, err
	}
	if r.Offset() != branchEnd {
		return true, fmt.Errorf("arm64: guarded branch advanced beyond proved source")
	}
	f.branchHintUnlikely = false
	// local.get instructions cannot write b, call a helper or introduce a label.
	for i := 0; i < 2; i++ {
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return true, err
		}
		f.prepareStoreForward(op)
		if err := f.emitPlain(r, op); err != nil {
			return true, err
		}
		if r.Offset() != ends[i] {
			return true, fmt.Errorf("arm64: guarded div/rem advanced beyond proved source")
		}
	}
	previous := f.guardedNonzeroDivisor
	f.guardedNonzeroDivisor = f.s.head.prev
	defer func() { f.guardedNonzeroDivisor = previous }()
	// Keep the proof scoped to the exact divisor operand while its immediate
	// arithmetic and assignment use the normal lowering/allocation machinery.
	for i := 2; i < 4; i++ {
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return true, err
		}
		f.prepareStoreForward(op)
		if err := f.emitPlain(r, op); err != nil {
			return true, err
		}
		if r.Offset() != ends[i] {
			return true, fmt.Errorf("arm64: guarded div/rem advanced beyond proved source")
		}
	}
	return true, nil
}
