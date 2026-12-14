// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"encoding/binary"
)

// scalarRunLocals expands a small, already-validated local directory. Reference
// locals are left to the general validator, which tracks their initialization.
func (v *funcValidator) scalarRunLocals(storage []effectValue) []effectValue {
	next := min(len(storage), len(v.localParams))
	for i, typ := range v.localParams[:next] {
		storage[i] = scalarLocalEffect(typ)
	}
	for _, run := range v.localRuns {
		end := min(next+int(run.Count), len(storage))
		effect := scalarLocalEffect(run.Type)
		for ; next < end; next++ {
			storage[next] = effect
		}
		if next == len(storage) {
			break
		}
	}
	return storage
}

func scalarLocalEffect(typ ValType) effectValue {
	switch typ.Kind() {
	case ValNum:
		return effectI32 + effectValue(NumI32-typ.Num())
	case ValVec:
		return effectV128
	}
	return effectNone
}

// stepScalarRun consumes scalar instructions and simple control transfers whose
// immediates and types it can prove directly. Leave the first other instruction
// unconsumed so the general validator handles polymorphism and errors.
func (v *funcValidator) stepScalarRun(r *reader, locals []effectValue, address ValType, facts *ValidatedFuncFacts) {
	data := r.data
	position := r.pos
	vals := v.vals
	height := v.top().height
	var flags ValidatedFuncFlags
run:
	for position < len(data) {
		opcode := data[position]
		switch {
		case opcode >= 0x20 && opcode <= 0x22:
			if position+1 >= len(data) {
				break run
			}
			idx := int(data[position+1])
			if idx >= len(locals) {
				break run
			}
			effect := locals[idx]
			if effect == effectNone {
				break run
			}
			typ := effect.valType()
			switch opcode {
			case 0x20:
				vals = append(vals, val{t: typ})
			case 0x21, 0x22:
				n := len(vals)
				if n <= height || vals[n-1].t != typ {
					break run
				}
				if opcode == 0x21 {
					vals = vals[:n-1]
				}
			}
			position += 2
		case opcode >= 0x02 && opcode <= 0x04:
			if len(data)-position < 2 || data[position+1] != 0x40 || len(v.ctrls) >= maxInstructionNestingDepth {
				break run
			}
			kind, instruction := ctrlBlock, InstrBlock
			if opcode == 0x03 {
				kind, instruction = ctrlLoop, InstrLoop
			} else if opcode == 0x04 {
				if len(vals) <= height || vals[len(vals)-1].t != I32 {
					break run
				}
				vals = vals[:len(vals)-1]
				kind, instruction = ctrlIf, InstrIf
			}
			v.vals = vals
			v.pushCtrl(kind, nil, nil) // An empty signature has no inputs to pop.
			height = len(vals)
			if facts != nil {
				facts.observe(instruction)
			}
			position += 2
		case opcode == 0x0b:
			// Leave the function end and result-producing frames to directEnd.
			top := v.top()
			if len(v.ctrls) <= 1 || (top.kind != ctrlBlock && top.kind != ctrlLoop) || len(top.out) != 0 || len(vals) != height {
				break run
			}
			v.restoreLocalInitialization(top.initHeight)
			v.ctrls = v.ctrls[:len(v.ctrls)-1]
			height = v.top().height
			position++
		case opcode == 0x0c || opcode == 0x0d:
			if len(data)-position < 2 || data[position+1] >= 128 || int(data[position+1]) >= len(v.ctrls) {
				break run
			}
			label, _ := v.label(uint32(data[position+1]))
			if len(label) != 0 {
				break run
			}
			instruction := InstrBr
			if opcode == 0x0d {
				if len(vals) <= height || vals[len(vals)-1].t != I32 {
					break run
				}
				vals = vals[:len(vals)-1]
				instruction = InstrBrIf
			} else {
				v.vals = vals
				v.unreachable()
				vals = v.vals
			}
			if facts != nil {
				facts.observe(instruction)
			}
			position += 2
		case opcode == 0x1a:
			if len(vals) <= height {
				break run
			}
			vals = vals[:len(vals)-1]
			position++
		case opcode == 0x41 || opcode == 0x42:
			immediateEnd := shortScalarLEB(data, position+1)
			if immediateEnd == 0 {
				break run
			}
			typ := I32
			if opcode == 0x42 {
				typ = I64
			}
			vals = append(vals, val{t: typ})
			position = immediateEnd
		case opcode >= 0x28 && opcode <= 0x3e:
			if address == (ValType{}) || position+2 >= len(data) {
				break run
			}
			kind := memOpcodeKind[opcode]
			effect := opEffectFor(kind)
			if data[position+1] > effect.align {
				break run
			}
			immediateEnd := shortScalarLEB(data, position+2)
			if immediateEnd == 0 {
				break run
			}
			n := len(vals)
			typ := effect.a.valType()
			if effect.cat == effLoad {
				if n <= height || vals[n-1].t != address {
					break run
				}
				vals[n-1] = val{t: typ}
			} else {
				if n-height < 2 || vals[n-1].t != typ || vals[n-2].t != address {
					break run
				}
				vals = vals[:n-2]
			}
			// Short scalar memory operands are ordinary memory accesses.
			// Fold their flags without reading the instruction table.
			flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
			position = immediateEnd
		case opcode >= 0x45 && opcode <= lastDirectNumericOpcode:
			offset := int(opcode-0x45) * 2
			word := binary.LittleEndian.Uint16([]byte(validatedScalarEffects)[offset : offset+2])
			operands := int(word >> 6 & 3)
			n := len(vals)
			input := effectValue(word & 7).valType()
			if operands == 0 || n-height < operands || vals[n-1].t != input ||
				(operands == 2 && vals[n-2].t != input) {
				break run
			}
			result := n - operands
			vals = vals[:result+1]
			vals[result] = val{t: effectValue(word >> 3 & 7).valType()}
			flags |= ValidatedFuncFlags(word>>8) * ValidatedFuncUsesSignExtension
			position++
		default:
			break run
		}
	}
	r.pos = position
	v.vals = vals
	if facts != nil {
		facts.Flags |= flags
	}
}

// Every signed or unsigned LEB that terminates within four bytes fits the
// validator's 32- and 64-bit operands. Longer forms use the checked reader.
func shortScalarLEB(data []byte, offset int) int {
	if offset >= len(data) {
		return 0
	}
	if data[offset] < 0x80 {
		return offset + 1
	}
	for i, end := offset+1, min(len(data), offset+4); i < end; i++ {
		if data[i] < 0x80 {
			return i + 1
		}
	}
	return 0
}
