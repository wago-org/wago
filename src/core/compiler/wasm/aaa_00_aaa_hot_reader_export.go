// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func NewReader(bytecode []byte) *Reader { return &Reader{data: bytecode} }

// ReaderFrom returns a cursor value for allocation-sensitive callers that keep
// it on their own stack. NewReader remains convenient when an immediate pointer
// is required by a decoder helper.
func ReaderFrom(bytecode []byte) Reader { return Reader{data: bytecode} }

func (r *Reader) Offset() int { return r.pos }

func (r *Reader) BytesLeft() int { return len(r.data) - r.pos }

func (r *Reader) HasNext() bool { return r.BytesLeft() > 0 }

// JumpTo moves the cursor to an absolute position in [0, len].
func (r *Reader) JumpTo(pos int) error {
	if pos < 0 || pos > len(r.data) {
		return readerError(ErrIndexOutOfBounds, r.pos)
	}
	r.pos = pos
	return nil
}

func (r *Reader) Step(count int) error { return r.JumpTo(r.pos + count) }

func (r *Reader) Byte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, readerError(ErrIndexOutOfBounds, r.pos)
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *Reader) leb128(signedInt bool, maxBits uint32) (uint64, error) {
	var result uint64
	var bitsWritten uint32
	var b byte = 0xFF
	for uint32(b)&0x80 != 0 {
		var err error
		b, err = r.Byte()
		if err != nil {
			return 0, err
		}
		if bitsWritten >= maxBits {
			return 0, readerError(ErrMalformedLEB, r.pos)
		}
		lowByte := uint32(b) & 0x7F
		result |= uint64(lowByte) << uint64(bitsWritten)
		bitsWritten += 7
		if bitsWritten > maxBits {
			over := bitsWritten - maxBits
			bitMask := (uint32(0xFF) << ((6 - over) + 1)) & 0x7F
			if signedInt && (uint32(b)&(1<<(6-over))) != 0 {
				if uint32(b)&bitMask != bitMask {
					return 0, readerError(ErrMalformedLEB, r.pos)
				}
			} else if uint32(b)&bitMask != 0 {
				return 0, readerError(ErrMalformedLEB, r.pos)
			}
		}
	}
	if signedInt && (uint32(b)&0x40) != 0 && bitsWritten < 64 {
		result |= ^uint64(0) << bitsWritten
	}
	return result, nil
}

func (r *Reader) U32() (uint32, error) {
	if r.pos < len(r.data) {
		if b := r.data[r.pos]; b < 0x80 {
			r.pos++
			return uint32(b), nil
		}
	}
	v, err := r.leb128(false, 32)
	return uint32(v), err
}

func (r *Reader) S33() (int64, error) { v, err := r.leb128(true, 33); return int64(v), err }

func (r *Reader) I32() (int32, error) {
	if r.pos < len(r.data) {
		if b := r.data[r.pos]; b < 0x80 {
			r.pos++
			value := int32(b)
			if b&0x40 != 0 {
				value |= ^int32(0x7f)
			}
			return value, nil
		}
	}
	v, err := r.leb128(true, 32)
	return int32(uint32(v)), err
}

func (r *Reader) Peek() (byte, bool) {
	if r.pos >= len(r.data) {
		return 0, false
	}
	return r.data[r.pos], true
}

func (r *Reader) Bytes(n int) ([]byte, error) {
	if n < 0 || n > len(r.data)-r.pos {
		return nil, readerError(ErrIndexOutOfBounds, r.pos)
	}
	old := r.pos
	r.pos += n
	return r.data[old:r.pos], nil
}
