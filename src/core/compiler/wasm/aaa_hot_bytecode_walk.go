// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func (c ModuleInstructionClassifier) SkipScalarMemoryImmediate(r *Reader) error {
	// Most memory accesses have an implicit memory index and one-byte offset.
	// This encoding has the same extent for both 32- and 64-bit memories.
	if r.pos+1 < len(r.data) && r.data[r.pos] < 64 && r.data[r.pos+1] < 0x80 {
		r.pos += 2
		return nil
	}
	internal := reader{data: r.data, pos: r.pos}
	err := skipScalarMemoryImmediate(&internal, c.widths, c.multiMemory)
	r.pos = internal.pos
	return err
}
