// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

type scalarRunEffect struct {
	flags         ValidatedFuncFlags
	input, output effectValue
	operands      uint8
}

var scalarRunNumeric [256]scalarRunEffect

func initScalarRunNumeric() {
	for opcode := 0x45; opcode <= 0xc4; opcode++ {
		kind := immediateFreeOpcode(byte(opcode))
		effect := opEffects[kind]
		entry := scalarRunEffect{input: effect.a, output: effect.a, operands: 1}
		switch effect.cat {
		case effBinary:
			entry.operands = 2
		case effCompare:
			entry.operands = 2
			entry.output = effectI32
		case effTest:
			entry.output = effectI32
		case effConv:
			entry.output = effect.b
		case effUnary:
		default:
			continue
		}
		var facts ValidatedFuncFacts
		facts.observeSlow(kind)
		entry.flags = facts.Flags
		scalarRunNumeric[opcode] = entry
	}
}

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

// stepScalarRun consumes straight-line instructions whose immediates and
// operand types it can prove directly. Leave the first other instruction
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
			effect := opEffects[kind]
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
			// Fold their flags without reading the lazily built analysis table.
			flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
			position = immediateEnd
		case opcode >= 0x45 && opcode <= 0xc4:
			effect := scalarRunNumeric[opcode]
			operands := int(effect.operands)
			n := len(vals)
			input := effect.input.valType()
			if operands == 0 || n-height < operands || vals[n-1].t != input ||
				(operands == 2 && vals[n-2].t != input) {
				break run
			}
			result := n - operands
			vals = vals[:result+1]
			vals[result] = val{t: effect.output.valType()}
			flags |= effect.flags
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
