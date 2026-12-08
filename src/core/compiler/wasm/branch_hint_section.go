// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

const branchHintSectionName = "metadata.code.branch_hint"

// DecodeBranchHintMetadata decodes one metadata.code.branch_hint payload with
// the caller's metadata allocation limit. It is intended for compilers that
// accept hand-built Module values and therefore must reconcile the raw custom
// section with the decoded semantic view.
func DecodeBranchHintMetadata(payload []byte, limits DecodeLimits) ([]FuncBranchHints, error) {
	return decodeBranchHintSectionWithBudget(payload, newDecodeBudget(limits))
}

// decodeBranchHintSectionWithBudget decodes the branch-hint code-metadata payload. The
// section name has already been consumed. Target validation needs the code
// section, so it is deliberately performed by validateBranchHints afterwards.
func decodeBranchHintSectionWithBudget(payload []byte, budget *decodeBudget) ([]FuncBranchHints, error) {
	r := &reader{data: payload, budget: budget}
	funcs, err := readMetadataVec(r, func(r *reader) (FuncBranchHints, error) {
		funcIndex, err := r.u32()
		if err != nil {
			return FuncBranchHints{}, err
		}
		hints, err := readMetadataVec(r, func(r *reader) (BranchHint, error) {
			offset, err := r.u32()
			if err != nil {
				return BranchHint{}, err
			}
			size, err := r.u32()
			if err != nil {
				return BranchHint{}, err
			}
			if size != 1 {
				return BranchHint{}, &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
			}
			direction, err := r.byte()
			if err != nil {
				return BranchHint{}, err
			}
			if direction > 1 {
				return BranchHint{}, &DecodeError{Code: ErrInvalidSection, Offset: r.off() - 1}
			}
			return BranchHint{Offset: offset, Likely: direction == 1}, nil
		})
		if err != nil {
			return FuncBranchHints{}, err
		}
		return FuncBranchHints{FuncIndex: funcIndex, Hints: hints}, nil
	})
	if err != nil {
		return nil, err
	}
	if r.has() {
		return nil, &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
	}
	for i := 1; i < len(funcs); i++ {
		if funcs[i].FuncIndex <= funcs[i-1].FuncIndex {
			return nil, &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
		}
	}
	for i := range funcs {
		for j := 1; j < len(funcs[i].Hints); j++ {
			if funcs[i].Hints[j].Offset <= funcs[i].Hints[j-1].Offset {
				return nil, &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
			}
		}
	}
	return funcs, nil
}

// ValidateBranchHints checks the semantic branch targets in a decoded or
// hand-built module. Byte-backed decoding already calls the same validator.
func ValidateBranchHints(m *Module) error { return validateBranchHints(m) }
