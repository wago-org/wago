// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

type splatLane struct {
	constant  byte
	extract   uint32
	lanes     byte
	vectorOps [4]uint32
	scalarOps [4]byte
}

var splatLanes = [...]splatLane{
	{0x41, 27, 4, [4]uint32{174, 177, 181}, [4]byte{0x6a, 0x6b, 0x6c}},            // i32x4
	{0x42, 29, 2, [4]uint32{206, 209, 213}, [4]byte{0x7c, 0x7d, 0x7e}},            // i64x2
	{0x43, 31, 4, [4]uint32{228, 229, 230, 231}, [4]byte{0x92, 0x93, 0x94, 0x95}}, // f32x4
	{0x44, 33, 2, [4]uint32{240, 241, 242, 243}, [4]byte{0xa0, 0xa1, 0xa2, 0xa3}}, // f64x2
}

// tryReduceSplatLanes keeps a splat and subsequent uniform-lane arithmetic
// scalar when only one lane is read. Only constants, local reads and scalar
// conversions feed new splats, and every vector operation is lane-wise.
func (f *fn) tryReduceSplatLanes(r *wasm.Reader, splat uint32) (bool, error) {
	if !f.opt(optSIMDSuperopt) || splat < 17 || splat > 20 || len(f.customInstructions) != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false, nil
	}
	lane := splatLanes[splat-17]
	type operation struct {
		opcode byte
		imm    int
	}
	var operations [32]operation
	look := *r
	depth := 1 // the scalar operand of the initial splat is already on the stack
	n := 0
	for range 16 {
		op, err := look.Byte()
		if err != nil {
			return false, nil
		}
		if op == lane.constant || op == 0x20 {
			imm := look.Offset()
			if err := wasm.SkipInstructionImmediate(&look, op); err != nil {
				return false, nil
			}
			prefix, err := look.Byte()
			var conversion byte
			if op == 0x20 && len(f.intervalLast) != 0 {
				return false, nil
			}
			if err == nil && op == 0x20 &&
				(splat == 19 && (prefix >= 0xb2 && prefix <= 0xb6 || prefix == 0xbe) ||
					splat == 20 && (prefix >= 0xb7 && prefix <= 0xbb || prefix == 0xbf)) {
				conversion = prefix
				prefix, err = look.Byte()
			}
			if err != nil || prefix != 0xfd {
				return false, nil
			}
			sub, err := look.U32()
			if err != nil || sub != splat {
				return false, nil
			}
			operations[n] = operation{opcode: op, imm: imm}
			n++
			if conversion != 0 {
				operations[n] = operation{opcode: conversion}
				n++
			}
			depth++
			continue
		}
		if op != 0xfd {
			return false, nil
		}
		sub, err := look.U32()
		if err != nil {
			return false, nil
		}
		if sub == lane.extract {
			index, err := look.Byte()
			if err != nil || index >= lane.lanes || depth != 1 {
				return false, nil
			}
			for _, planned := range operations[:n] {
				arg := wasm.ReaderFrom(nil)
				if planned.imm != 0 {
					arg = *r
					if err := arg.JumpTo(planned.imm); err != nil {
						return true, err
					}
				}
				if err := f.emitPlain(&arg, planned.opcode); err != nil {
					return true, err
				}
			}
			*r = look
			f.stats.peep("scalar-splat-lane")
			return true, nil
		}
		if scalar := scalarSplatUnary(splat, sub); scalar != 0 && depth >= 1 {
			operations[n] = operation{opcode: scalar}
			n++
			continue
		}
		if depth >= 3 && n >= 2 && operations[n-1].opcode == lane.constant {
			switch {
			case (splat == 17 && sub == 267 || splat == 18 && sub == 268) && operations[n-2].opcode == lane.constant:
				mask := *r
				if err := mask.JumpTo(operations[n-1].imm); err != nil {
					return false, nil
				}
				var value int64
				if splat == 17 {
					var v int32
					v, err = mask.I32()
					value = int64(v)
				} else {
					value, err = mask.I64()
				}
				if err != nil || (value != 0 && value != -1) {
					return false, nil
				}
				second := operations[n-2]
				n -= 2
				if value == 0 {
					operations[n] = operation{opcode: 0x1a} // drop the first operand, preserving any trap
					operations[n+1] = second
					n += 2
				}
				depth -= 2
				continue
			case splat == 19 && sub == 261 || splat == 20 && sub == 263:
				// Keep the vector implementation's separate product rounding.
				addend := operations[n-1]
				operations[n-1] = operation{opcode: lane.scalarOps[2]}
				operations[n] = addend
				operations[n+1] = operation{opcode: lane.scalarOps[0]}
				n += 2
				depth -= 2
				continue
			}
		}
		if depth < 2 {
			return false, nil
		}
		operations[n] = operation{}
		for i, vectorOp := range lane.vectorOps {
			if vectorOp != 0 && sub == vectorOp {
				operations[n].opcode = lane.scalarOps[i]
				break
			}
		}
		if operations[n].opcode == 0 {
			return false, nil
		}
		n++
		depth--
	}
	return false, nil
}

func scalarSplatUnary(splat, op uint32) byte {
	switch {
	case splat == 19 && (op == 224 || op == 225): // f32x4.abs/neg
		return byte(0x8b + op - 224)
	case splat == 20 && (op == 236 || op == 237): // f64x2.abs/neg
		return byte(0x99 + op - 236)
	case splat == 19 && op == 227:
		return 0x91 // f32.sqrt
	case splat == 20 && op == 239:
		return 0x9f // f64.sqrt
	default:
		return 0
	}
}
