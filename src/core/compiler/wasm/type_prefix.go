// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// DecodeRecTypePrefix decodes one WebAssembly 3.0 recursive type from the
// beginning of data and returns its encoded width. Component-model core module
// types reuse this grammar, so exposing the prefix form keeps their type
// identity aligned with core module decoding without requiring a synthetic
// module or a second type parser.
func DecodeRecTypePrefix(data []byte) (RecType, int, error) {
	r := newReader(data)
	t, err := decodeRecType(r)
	return t, r.off(), err
}

// DecodeExternTypePrefix decodes one core WebAssembly external type from the
// beginning of data and returns its encoded width.
func DecodeExternTypePrefix(data []byte) (ExternType, int, error) {
	r := newReader(data)
	t, err := decodeExternType(r)
	return t, r.off(), err
}
