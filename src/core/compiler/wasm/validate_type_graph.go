// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// ValidateTypeGraph validates the recursive type declarations in m. Native
// metadata admission uses this when rebuilding a type graph for structural
// keys. Full Wasm input still requires ValidateModule.
func ValidateTypeGraph(m *Module) error {
	v := moduleValidator{m: m, funcIndex: -1}
	if m == nil {
		return v.err(ErrTypeMismatch, "nil module")
	}
	m.invalidateTypeAnalysisCaches()
	return v.validateTypeGraph()
}
