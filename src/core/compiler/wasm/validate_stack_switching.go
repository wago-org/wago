// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

// DecodeExprBytes decodes raw expression bytecode (including its terminating
// end opcode) into an AST Expr for execution or inspection.
func DecodeExprBytes(body []byte) (Expr, error) {
	return decodeExprWithMemargWidths(newReader(body), 0, memargWidths{})
}

func skipOnClausesBytes(r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	for i := uint32(0); i < n; i++ {
		kind, err := r.byte()
		if err != nil {
			return err
		}
		switch OnClauseKind(kind) {
		case OnLabel:
			if _, err := r.u32(); err != nil {
				return err
			}
			if _, err := r.u32(); err != nil {
				return err
			}
		case OnSwitch:
			if _, err := r.u32(); err != nil {
				return err
			}
		default:
			return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
		}
	}
	return nil
}

func (v *funcValidator) stackValSubtype(a, b ValType) bool {
	if a == b {
		return true
	}
	if a.Kind() == ValRef && b.Kind() == ValRef {
		return v.refSubtype(a.Ref(), b.Ref())
	}
	return false
}

func (v *funcValidator) contTypeFromIdx(idx TypeIdx) (*CompType, *CompType, error) {
	ct, ok := v.compTypeFromTypeIdx(idx)
	if !ok || ct.Kind != CompCont {
		return nil, nil, v.verr(ErrTypeMismatch, "expected continuation type")
	}
	ft := v.funcTypeFromTypeIdx(ct.ContFuncTypeIdx())
	if ft == nil {
		return nil, nil, v.verr(ErrUnknownType, "continuation function type")
	}
	return ct, ft, nil
}

func (v *funcValidator) stepStackSwitching(in *Instruction) error {
	if buildfeatures.StackSwitching == 0 || !v.features.StackSwitching {
		return v.verr(ErrUnsupportedFeature, "stack-switching is disabled")
	}
	switch in.Kind {
	case InstrContNew:
		ct, _, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(ct.ContFuncTypeIdx()), false))); err != nil {
			return err
		}
		v.push(RefVal(Ref(false, IndexedHeap(TypeIdx{Index: in.Index}), false)))
		return nil

	case InstrContBind:
		_, ft1, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		_, ft2, err := v.contTypeFromIdx(TypeIdx{Index: in.Index2})
		if err != nil {
			return err
		}
		if len(ft1.Params) < len(ft2.Params) || len(ft1.Results) != len(ft2.Results) {
			return v.verr(ErrTypeMismatch, "cont.bind type mismatch")
		}
		boundCount := len(ft1.Params) - len(ft2.Params)
		for i := range ft2.Params {
			if !v.stackValSubtype(ft2.Params[i], ft1.Params[boundCount+i]) {
				return v.verr(ErrTypeMismatch, "cont.bind remaining param mismatch")
			}
		}
		for i := range ft1.Results {
			if !v.stackValSubtype(ft1.Results[i], ft2.Results[i]) {
				return v.verr(ErrTypeMismatch, "cont.bind result mismatch")
			}
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))); err != nil {
			return err
		}
		if err := v.popAll(ft1.Params[:boundCount]); err != nil {
			return err
		}
		v.push(RefVal(Ref(false, IndexedHeap(TypeIdx{Index: in.Index2}), false)))
		return nil

	case InstrSuspend:
		tagFT, ok := v.tagFuncType(in.Index)
		if !ok {
			return v.verr(ErrUnknownTag, "suspend tag")
		}
		if err := v.popAll(tagFT.Params); err != nil {
			return err
		}
		v.pushAll(tagFT.Results)
		return nil

	case InstrResume:
		_, ft, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		if err := v.validateOnClauses(in.OnClauses(), ft.Results); err != nil {
			return err
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))); err != nil {
			return err
		}
		if err := v.popAll(ft.Params); err != nil {
			return err
		}
		v.pushAll(ft.Results)
		return nil

	case InstrResumeThrow:
		_, ft, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		exnFT, ok := v.tagFuncType(in.Index2)
		if !ok {
			return v.verr(ErrUnknownTag, "resume_throw tag")
		}
		if len(exnFT.Results) != 0 {
			return v.verr(ErrTypeMismatch, "resume_throw tag must have empty results")
		}
		if err := v.validateOnClauses(in.OnClauses(), ft.Results); err != nil {
			return err
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))); err != nil {
			return err
		}
		if err := v.popAll(exnFT.Params); err != nil {
			return err
		}
		v.pushAll(ft.Results)
		return nil

	case InstrResumeThrowRef:
		_, ft, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		if err := v.validateOnClauses(in.OnClauses(), ft.Results); err != nil {
			return err
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))); err != nil {
			return err
		}
		if err := v.popExpect(RefVal(AbsRef(HeapExn))); err != nil {
			return err
		}
		v.pushAll(ft.Results)
		return nil

	case InstrSwitch:
		_, targetFT, err := v.contTypeFromIdx(TypeIdx{Index: in.Index})
		if err != nil {
			return err
		}
		tagFT, ok := v.tagFuncType(in.Index2)
		if !ok {
			return v.verr(ErrUnknownTag, "switch tag")
		}
		if len(tagFT.Params) != 0 {
			return v.verr(ErrTypeMismatch, "switch tag must have empty params")
		}
		if len(targetFT.Params) == 0 {
			return v.verr(ErrTypeMismatch, "switch target continuation must accept return continuation")
		}
		lastParam := targetFT.Params[len(targetFT.Params)-1]
		if lastParam.Kind() != ValRef || lastParam.Ref().Heap().Kind() != HeapTypeIndex {
			return v.verr(ErrTypeMismatch, "switch target last param must be continuation ref")
		}
		_, curContFT, err := v.contTypeFromIdx(lastParam.Ref().Heap().Type())
		if err != nil {
			return err
		}
		if len(targetFT.Results) != len(tagFT.Results) {
			return v.verr(ErrTypeMismatch, "switch target result count mismatch")
		}
		for i := range targetFT.Results {
			if !v.stackValSubtype(targetFT.Results[i], tagFT.Results[i]) {
				return v.verr(ErrTypeMismatch, "switch target result mismatch")
			}
		}
		if len(curContFT.Results) != len(tagFT.Results) {
			return v.verr(ErrTypeMismatch, "switch return continuation result count mismatch")
		}
		for i := range tagFT.Results {
			if !v.stackValSubtype(tagFT.Results[i], curContFT.Results[i]) {
				return v.verr(ErrTypeMismatch, "switch return continuation result mismatch")
			}
		}
		if err := v.popExpect(RefVal(Ref(true, IndexedHeap(TypeIdx{Index: in.Index}), false))); err != nil {
			return err
		}
		if err := v.popAll(targetFT.Params[:len(targetFT.Params)-1]); err != nil {
			return err
		}
		v.pushAll(curContFT.Params)
		return nil

	default:
		return v.verr(ErrTypeMismatch, "unknown stack switching instruction")
	}
}

func (v *funcValidator) validateOnClauses(clauses []OnClause, contResults []ValType) error {
	for _, cl := range clauses {
		tagFT, ok := v.tagFuncType(cl.Tag)
		if !ok {
			return v.verr(ErrUnknownTag, "on clause tag")
		}
		switch cl.Kind {
		case OnSwitch:
			if len(tagFT.Params) != 0 {
				return v.verr(ErrTypeMismatch, "on switch tag must have empty params")
			}
			if len(tagFT.Results) != len(contResults) {
				return v.verr(ErrTypeMismatch, "on switch tag result count mismatch")
			}
			for i := range contResults {
				if !v.stackValSubtype(contResults[i], tagFT.Results[i]) || !v.stackValSubtype(tagFT.Results[i], contResults[i]) {
					return v.verr(ErrTypeMismatch, "on switch tag result mismatch")
				}
			}
		case OnLabel:
			labelTypes, err := v.label(cl.Label)
			if err != nil {
				return err
			}
			if len(labelTypes) != len(tagFT.Params)+1 {
				return v.verr(ErrTypeMismatch, "on clause label arity mismatch")
			}
			for i := range tagFT.Params {
				if !v.stackValSubtype(tagFT.Params[i], labelTypes[i]) {
					return v.verr(ErrTypeMismatch, "on clause tag param mismatch")
				}
			}
			contParam := labelTypes[len(tagFT.Params)]
			if contParam.Kind() != ValRef || contParam.Ref().Heap().Kind() != HeapTypeIndex {
				return v.verr(ErrTypeMismatch, "on clause label final type must be continuation ref")
			}
			_, kFT, err := v.contTypeFromIdx(contParam.Ref().Heap().Type())
			if err != nil {
				return err
			}
			if len(kFT.Params) != len(tagFT.Results) || len(kFT.Results) != len(contResults) {
				return v.verr(ErrTypeMismatch, "on clause continuation signature mismatch")
			}
			for i := range tagFT.Results {
				if !v.stackValSubtype(kFT.Params[i], tagFT.Results[i]) {
					return v.verr(ErrTypeMismatch, "on clause continuation param mismatch")
				}
			}
			for i := range contResults {
				if !v.stackValSubtype(contResults[i], kFT.Results[i]) {
					return v.verr(ErrTypeMismatch, "on clause continuation result mismatch")
				}
			}
		default:
			return v.verr(ErrTypeMismatch, "unknown on clause kind")
		}
	}
	return nil
}
