// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func (v *funcValidator) observeValidatedDynamicCall(f *ValidatedFuncFacts, typeIndex uint32) {
	ft := v.funcTypeFromTypeIdx(TypeIdx{Index: typeIndex})
	if ft == nil {
		return
	}
	for _, typ := range ft.Params {
		switch typ.Kind() {
		case ValRef:
			f.Flags |= ValidatedFuncDynamicReferenceCall
		case ValVec:
			f.Flags |= ValidatedFuncUsesSIMD
		}
	}
	for _, typ := range ft.Results {
		switch typ.Kind() {
		case ValRef:
			f.Flags |= ValidatedFuncDynamicReferenceCall
		case ValVec:
			f.Flags |= ValidatedFuncUsesSIMD
		}
	}
}

func (f *ValidatedFuncFacts) observeValType(typ ValType) {
	switch typ.Kind() {
	case ValVec:
		f.Flags |= ValidatedFuncUsesSIMD
	case ValRef:
		f.Flags |= ValidatedFuncUsesReferenceTypes | ValidatedFuncNeedsDetailedRequirements | ValidatedFuncNeedsDetailedAdmission
	}
}

func (v *funcValidator) observeStructuredDirect(f *ValidatedFuncFacts, op *directOp) {
	if op.blockType.Kind == BlockTypeIndex {
		f.Flags |= ValidatedFuncUsesMultiValue
		if ft := v.funcTypeFromTypeIdx(op.blockType.Type); ft != nil {
			for _, typ := range ft.Params {
				if typ.Kind() == ValVec {
					f.Flags |= ValidatedFuncUsesSIMD
				}
			}
			for _, typ := range ft.Results {
				if typ.Kind() == ValVec {
					f.Flags |= ValidatedFuncUsesSIMD
				}
			}
		}
	}
	switch op.kind {
	case directBlock:
		f.observe(InstrBlock)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directLoop:
		f.observe(InstrLoop)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directIf:
		f.observe(InstrIf)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directTryTable:
		if buildfeatures.ExceptionHandling != 0 {
			f.observe(InstrTryTable)
			if op.blockType.Kind == BlockVal {
				f.observeValType(op.blockType.Val)
			}
		}
	}
}
