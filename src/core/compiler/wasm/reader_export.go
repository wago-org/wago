// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "encoding/binary"

// Reader is a bounds-checked cursor over encoded wasm bytecode. It is used by
// the amd64 backend after the wasm frontend has decoded, validated, and
// re-serialized the supported instruction subset for single-pass codegen.
type Reader struct {
	data []byte
	pos  int
}

// SkipU32N consumes n u32 LEB immediates.
func (r *Reader) SkipU32N(n uint32) error {
	for i := uint32(0); i < n; i++ {
		if _, err := r.U32(); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reader) LEU32() (uint32, error) {
	old := r.pos
	if err := r.Step(4); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(r.data[old:]), nil
}

func (r *Reader) LEU64() (uint64, error) {
	old := r.pos
	if err := r.Step(8); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(r.data[old:]), nil
}

func (r *Reader) U64() (uint64, error) { return r.leb128(false, 64) }

// BlockType consumes a complete block type, including typed reference results.
func (r *Reader) BlockType() (BlockType, error) {
	internal := reader{data: r.data, pos: r.pos}
	block, err := decodeBlockType(&internal)
	r.pos = internal.pos
	return block, err
}

// RefHeapType consumes a reference heap-type immediate, including the optional
// exact marker used before indexed heap types.
func (r *Reader) RefHeapType() (exact bool, heap int64, err error) {
	if b, ok := r.Peek(); ok && b == 0x62 {
		_, _ = r.Byte()
		exact = true
	}
	heap, err = r.S33()
	return
}
