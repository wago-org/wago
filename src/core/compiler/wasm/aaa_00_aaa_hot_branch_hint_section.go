// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors


package wasm

// validateBranchHints checks that every hint names a defined function and an
// actual if or br_if opcode. The byte-backed decoder has already checked every
// instruction immediate, but this walk gives the metadata its required exact
// instruction-boundary check.
func validateBranchHints(m *Module) error {
	if len(m.BranchHints) == 0 {
		return nil
	}
	imported := m.ImportedFuncCount()
	classifier := NewModuleInstructionClassifier(m, true)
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
			if op != 0x04 && op != 0x0d {
				return &DecodeError{Code: ErrInvalidSection}
			}
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				return &DecodeError{Code: ErrInvalidSection}
			}
		}
	}
	return nil
}
