// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// validateBranchHints checks that every hint names a defined function and an
// exact instruction boundary. Per the WebAssembly branch-hinting specification,
// hints on valid instruction boundaries other than if/br_if (e.g. br, throw,
// return_call emitted by optimizers or custom WAT annotations) are advisory and
// ignored rather than rejecting the module.
func validateBranchHints(m *Module) error {
	if len(m.BranchHints) == 0 {
		return nil
	}
	imported := m.ImportedFuncCount()
	classifier := NewModuleInstructionClassifier(m, true)
	keptFuncs := m.BranchHints[:0]
	for _, funcs := range m.BranchHints {
		if funcs.FuncIndex < uint32(imported) {
			return &DecodeError{Code: ErrInvalidSection}
		}
		localIndex := int(funcs.FuncIndex) - imported
		if localIndex < 0 || localIndex >= len(m.Code) {
			return &DecodeError{Code: ErrInvalidSection}
		}
		fn := m.Code[localIndex]
		r := NewReader(fn.BodyBytes)
		var imm InstructionImmediate
		keptHints := funcs.Hints[:0]
		for _, hint := range funcs.Hints {
			want := int(hint.Offset) - int(fn.LocalDeclBytes)
			if want < 0 {
				return &DecodeError{Code: ErrInvalidSection}
			}
			for r.Offset() < want {
				op, err := r.Byte()
				if err != nil {
					return &DecodeError{Code: ErrInvalidSection}
				}
				if err := classifier.ClassifyInto(r, op, &imm); err != nil {
					return &DecodeError{Code: ErrInvalidSection}
				}
			}
			if r.Offset() != want {
				return &DecodeError{Code: ErrInvalidSection}
			}
			op, err := r.Byte()
			if err != nil {
				return &DecodeError{Code: ErrInvalidSection}
			}
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				return &DecodeError{Code: ErrInvalidSection}
			}
			if op == 0x04 || op == 0x0d {
				keptHints = append(keptHints, hint)
			}
		}
		if len(keptHints) > 0 {
			funcs.Hints = keptHints
			keptFuncs = append(keptFuncs, funcs)
		}
	}
	m.BranchHints = keptFuncs
	return nil
}
