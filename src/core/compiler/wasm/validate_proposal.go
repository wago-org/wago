// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

func (v *funcValidator) stepCallRef(in Instruction) error {
	ft := v.funcTypeFromTypeIdx(TypeIdx{Index: in.Index})
	if ft == nil {
		return v.verr(ErrUnknownType, "call_ref")
	}
	callee, err := v.pop()
	if err != nil {
		return err
	}
	wantTyped := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))
	if !callee.unknown() && !v.subtype(callee.t, wantTyped) {
		// call_ref requires a reference to the selected function type. Nullable
		// typed references remain valid and trap dynamically when null; abstract
		// funcref has no exact callable signature.
		return v.verr(ErrTypeMismatch, "call_ref callee")
	}
	if err := v.popAll(ft.Params); err != nil {
		return err
	}
	if buildfeatures.TailCall != 0 && in.Kind == InstrReturnCallRef {
		if !v.matchValTypes(ft.Results, v.ctrls[0].out) {
			return v.verr(ErrTypeMismatch, "return_call_ref")
		}
		v.unreachable()
	} else {
		v.pushAll(ft.Results)
	}
	return nil
}
