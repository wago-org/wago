// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) inspectAbsReduceLoop(source *wasm.Reader) (shared.AbsReducePlan, bool) {
	if f.nLocals > 32 {
		return shared.AbsReducePlan{}, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return shared.AbsReducePlan{}, false
		}
	}
	return shared.InspectAbsReduceLoop(source, f.nLocals, f.classifier)
}

func (f *fn) emitAbsReduceLoop(source *wasm.Reader) {
	if !f.opt(optDotLoopVector) || f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.memoryAddr64(0) || f.threadedMemory0 {
		return
	}
	p, ok := f.inspectAbsReduceLoop(source)
	if !ok {
		return
	}
	f.emitProvedAbsReduceLoop(source, p)
}
