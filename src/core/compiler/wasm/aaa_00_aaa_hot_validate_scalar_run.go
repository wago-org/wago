// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// scalarRunScratch holds reusable per-worker stack buffers for stepScalarRun
// so neither sbuf nor localBuf is zeroed on every function or fallback bounce.
type scalarRunScratch struct {
	sbuf     [256]effectValue
	localBuf [128]effectValue
	addrEff  effectValue
	hasAddr  bool
}

const (
	scalarClsSlow uint8 = iota
	scalarClsLocalGet
	scalarClsLocalSet
	scalarClsLocalTee
	scalarClsConstI32
	scalarClsConstI64
	scalarClsBinary
	scalarClsUnary
	scalarClsLoad
	scalarClsStore
	scalarClsBr
	scalarClsBrIf
	scalarClsEnd
	scalarClsBlock
	scalarClsElse
	scalarClsGlobal
	scalarClsCall
	scalarClsMisc
)

var (
	scalarOpClass      [256]uint8
	scalarNumericTable [256]uint16
	memScalarTable     [256]uint8
	scalarResultI32    = []ValType{I32}
	scalarResultI64    = []ValType{I64}
	scalarResultF32    = []ValType{F32}
	scalarResultF64    = []ValType{F64}
)

func init() {
	scalarOpClass[0x00] = scalarClsMisc
	scalarOpClass[0x01] = scalarClsMisc
	scalarOpClass[0x02] = scalarClsBlock
	scalarOpClass[0x03] = scalarClsBlock
	scalarOpClass[0x04] = scalarClsBlock
	scalarOpClass[0x05] = scalarClsElse
	scalarOpClass[0x0b] = scalarClsEnd
	scalarOpClass[0x0c] = scalarClsBr
	scalarOpClass[0x0d] = scalarClsBrIf
	scalarOpClass[0x0e] = scalarClsMisc
	scalarOpClass[0x0f] = scalarClsMisc
	scalarOpClass[0x10] = scalarClsCall
	scalarOpClass[0x11] = scalarClsMisc
	scalarOpClass[0x1a] = scalarClsMisc
	scalarOpClass[0x1b] = scalarClsMisc
	scalarOpClass[0x20] = scalarClsLocalGet
	scalarOpClass[0x21] = scalarClsLocalSet
	scalarOpClass[0x22] = scalarClsLocalTee
	scalarOpClass[0x23] = scalarClsGlobal
	scalarOpClass[0x24] = scalarClsGlobal
	for op := 0x28; op <= 0x35; op++ {
		scalarOpClass[op] = scalarClsLoad
	}
	for op := 0x36; op <= 0x3e; op++ {
		scalarOpClass[op] = scalarClsStore
	}
	scalarOpClass[0x3f] = scalarClsMisc
	scalarOpClass[0x40] = scalarClsMisc
	scalarOpClass[0xfc] = scalarClsMisc
	memScalarTable[0x28] = 2 | uint8(effectI32)<<3 // i32.load
	memScalarTable[0x29] = 3 | uint8(effectI64)<<3 // i64.load
	memScalarTable[0x2a] = 2 | uint8(effectF32)<<3 // f32.load
	memScalarTable[0x2b] = 3 | uint8(effectF64)<<3 // f64.load
	memScalarTable[0x2c] = 0 | uint8(effectI32)<<3 // i32.load8_s
	memScalarTable[0x2d] = 0 | uint8(effectI32)<<3 // i32.load8_u
	memScalarTable[0x2e] = 1 | uint8(effectI32)<<3 // i32.load16_s
	memScalarTable[0x2f] = 1 | uint8(effectI32)<<3 // i32.load16_u
	memScalarTable[0x30] = 0 | uint8(effectI64)<<3 // i64.load8_s
	memScalarTable[0x31] = 0 | uint8(effectI64)<<3 // i64.load8_u
	memScalarTable[0x32] = 1 | uint8(effectI64)<<3 // i64.load16_s
	memScalarTable[0x33] = 1 | uint8(effectI64)<<3 // i64.load16_u
	memScalarTable[0x34] = 2 | uint8(effectI64)<<3 // i64.load32_s
	memScalarTable[0x35] = 2 | uint8(effectI64)<<3 // i64.load32_u
	memScalarTable[0x36] = 2 | uint8(effectI32)<<3 // i32.store
	memScalarTable[0x37] = 3 | uint8(effectI64)<<3 // i64.store
	memScalarTable[0x38] = 2 | uint8(effectF32)<<3 // f32.store
	memScalarTable[0x39] = 3 | uint8(effectF64)<<3 // f64.store
	memScalarTable[0x3a] = 0 | uint8(effectI32)<<3 // i32.store8
	memScalarTable[0x3b] = 1 | uint8(effectI32)<<3 // i32.store16
	memScalarTable[0x3c] = 0 | uint8(effectI64)<<3 // i64.store8
	memScalarTable[0x3d] = 1 | uint8(effectI64)<<3 // i64.store16
	memScalarTable[0x3e] = 2 | uint8(effectI64)<<3 // i64.store32
	scalarOpClass[0x41] = scalarClsConstI32
	scalarOpClass[0x42] = scalarClsConstI64
	scalarOpClass[0x43] = scalarClsMisc
	scalarOpClass[0x44] = scalarClsMisc
	for op := 0x45; op <= lastDirectNumericOpcode; op++ {
		idx := op - 0x45
		word := uint16(validatedScalarEffects[idx*2]) | uint16(validatedScalarEffects[idx*2+1])<<8
		scalarNumericTable[op] = word
		operands := word >> 6 & 3
		if operands == 2 {
			scalarOpClass[op] = scalarClsBinary
		} else if operands == 1 {
			scalarOpClass[op] = scalarClsUnary
		}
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
	switch typ.lo {
	case i32ValueBits:
		return effectI32
	case i64ValueBits:
		return effectI64
	case f32ValueBits:
		return effectF32
	case f64ValueBits:
		return effectF64
	case v128ValueBits:
		return effectV128
	}
	return effectNone
}

// stepScalarRun consumes scalar instructions and simple control transfers whose
// immediates and types it can prove directly using a compact 1-byte operand
// stack. Leave the first other instruction unconsumed so the general validator
// handles polymorphism and errors.
func (v *funcValidator) stepScalarRun(r *reader, locals []effectValue, addressVal ValType, facts *ValidatedFuncFacts) {
	var sbuf [256]effectValue
	v.stepScalarRunInner(r, locals, scalarLocalEffect(addressVal), facts, &sbuf, false)
}

func (v *funcValidator) stepScalarRunWithBuf(r *reader, locals []effectValue, address effectValue, facts *ValidatedFuncFacts, sbuf *[256]effectValue) {
	v.stepScalarRunInner(r, locals, address, facts, sbuf, true)
}

func (v *funcValidator) stepScalarRunInner(r *reader, locals []effectValue, address effectValue, facts *ValidatedFuncFacts, sbuf *[256]effectValue, allowResultBlocks bool) {
	data := r.data
	position := r.pos
	nData := len(data)
	if position >= nData {
		return
	}
	baseHeight := v.top().height
	sp := len(v.vals) - baseHeight
	if sp < 0 || sp >= 256 {
		return
	}
	for i := 0; i < sp; i++ {
		sbuf[uint8(i)] = scalarLocalEffect(v.vals[baseHeight+i].t)
	}
	relHeight := 0
	var flags ValidatedFuncFlags
	nLocals := len(locals)
	if nLocals > 128 {
		nLocals = 128
	}
run:
	for position < nData {
		opcode := data[position]
		switch scalarOpClass[opcode] {
		case scalarClsLocalGet:
			if position+1 >= nData {
				break run
			}
			idx := int(data[position+1])
			if idx >= nLocals || sp >= 256 {
				break run
			}
			effect := locals[idx]
			if effect == effectNone {
				break run
			}
			if effect == effectV128 {
				flags |= ValidatedFuncUsesSIMD
			}
			sbuf[uint8(sp)] = effect
			sp++
			position += 2
		case scalarClsLocalSet:
			if position+1 >= nData {
				break run
			}
			idx := int(data[position+1])
			if idx >= nLocals {
				break run
			}
			effect := locals[idx]
			if effect == effectNone || sp <= relHeight || sbuf[uint8(sp-1)] != effect {
				break run
			}
			if effect == effectV128 {
				flags |= ValidatedFuncUsesSIMD
			}
			sp--
			position += 2
		case scalarClsLocalTee:
			if position+1 >= nData {
				break run
			}
			idx := int(data[position+1])
			if idx >= nLocals {
				break run
			}
			effect := locals[idx]
			if effect == effectNone || sp <= relHeight || sbuf[uint8(sp-1)] != effect {
				break run
			}
			if effect == effectV128 {
				flags |= ValidatedFuncUsesSIMD
			}
			position += 2
		case scalarClsConstI32:
			if sp >= 256 || position+1 >= nData {
				break run
			}
			if data[position+1] < 0x80 {
				sbuf[uint8(sp)] = effectI32
				sp++
				position += 2
				continue
			}
			immediateEnd := shortScalarLEB(data, position+1)
			if immediateEnd == 0 {
				break run
			}
			sbuf[uint8(sp)] = effectI32
			sp++
			position = immediateEnd
		case scalarClsConstI64:
			if sp >= 256 || position+1 >= nData {
				break run
			}
			if data[position+1] < 0x80 {
				sbuf[uint8(sp)] = effectI64
				sp++
				position += 2
				continue
			}
			immediateEnd := shortScalarLEB(data, position+1)
			if immediateEnd == 0 {
				break run
			}
			sbuf[uint8(sp)] = effectI64
			sp++
			position = immediateEnd
		case scalarClsBinary:
			word := scalarNumericTable[opcode]
			inEff := effectValue(word & 7)
			if sp-relHeight < 2 || sbuf[uint8(sp-1)] != inEff || sbuf[uint8(sp-2)] != inEff {
				break run
			}
			sp--
			sbuf[uint8(sp-1)] = effectValue(word >> 3 & 7)
			position++
		case scalarClsUnary:
			word := scalarNumericTable[opcode]
			if sp <= relHeight || sbuf[uint8(sp-1)] != effectValue(word&7) {
				break run
			}
			sbuf[uint8(sp-1)] = effectValue(word >> 3 & 7)
			flags |= ValidatedFuncFlags(word>>8) * ValidatedFuncUsesSignExtension
			position++
		case scalarClsLoad:
			if address == effectNone || position+2 >= nData {
				break run
			}
			entry := memScalarTable[opcode]
			if data[position+1] > entry&3 || sp <= relHeight || sbuf[uint8(sp-1)] != address {
				break run
			}
			if data[position+2] < 0x80 {
				sbuf[uint8(sp-1)] = effectValue(entry >> 3)
				flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
				position += 3
				continue
			}
			immediateEnd := shortScalarLEB(data, position+2)
			if immediateEnd == 0 {
				break run
			}
			sbuf[uint8(sp-1)] = effectValue(entry >> 3)
			flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
			position = immediateEnd
		case scalarClsStore:
			if address == effectNone || position+2 >= nData {
				break run
			}
			entry := memScalarTable[opcode]
			if data[position+1] > entry&3 || sp-relHeight < 2 || sbuf[uint8(sp-1)] != effectValue(entry>>3) || sbuf[uint8(sp-2)] != address {
				break run
			}
			if data[position+2] < 0x80 {
				sp -= 2
				flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
				position += 3
				continue
			}
			immediateEnd := shortScalarLEB(data, position+2)
			if immediateEnd == 0 {
				break run
			}
			sp -= 2
			flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
			position = immediateEnd
		case scalarClsBr:
			if position+1 >= nData || data[position+1] >= 128 || int(data[position+1]) >= len(v.ctrls) {
				break run
			}
			target := &v.ctrls[len(v.ctrls)-1-int(data[position+1])]
			label := target.out
			if target.kind == ctrlLoop {
				label = target.in
			}
			if len(label) != 0 {
				if !allowResultBlocks || len(label) != 1 {
					break run
				}
				want := scalarLocalEffect(label[0])
				if want == effectNone || sp <= relHeight || sbuf[uint8(sp-1)] != want {
					break run
				}
			}
			sp = relHeight
			v.ctrls[len(v.ctrls)-1].unreachable = true
			flags |= ValidatedFuncHasControl
			position += 2
		case scalarClsBrIf:
			if position+1 >= nData || data[position+1] >= 128 || int(data[position+1]) >= len(v.ctrls) {
				break run
			}
			target := &v.ctrls[len(v.ctrls)-1-int(data[position+1])]
			label := target.out
			if target.kind == ctrlLoop {
				label = target.in
			}
			if len(label) == 0 {
				if sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
					break run
				}
			} else if allowResultBlocks && len(label) == 1 {
				want := scalarLocalEffect(label[0])
				if want == effectNone || sp-relHeight < 2 || sbuf[uint8(sp-1)] != effectI32 || sbuf[uint8(sp-2)] != want {
					break run
				}
			} else {
				break run
			}
			sp--
			flags |= ValidatedFuncHasControl
			position += 2
		case scalarClsEnd:
			if len(v.ctrls) <= 1 {
				if !allowResultBlocks || len(v.ctrls) != 1 || position+1 != nData {
					break run
				}
				top := &v.ctrls[0]
				if len(top.out) == 0 {
					if sp != relHeight {
						break run
					}
				} else if len(top.out) == 1 && !top.unreachable {
					want := scalarLocalEffect(top.out[0])
					if want == effectNone || sp != relHeight+1 || sbuf[uint8(sp-1)] != want {
						break run
					}
				} else {
					break run
				}
				if len(v.localInitLog) != top.initHeight {
					v.restoreLocalInitialization(top.initHeight)
				}
				v.ctrls = v.ctrls[:0]
				sp = 0
				position++
				break run
			}
			top := &v.ctrls[len(v.ctrls)-1]
			if len(top.out) == 0 {
				if (top.kind == ctrlIf && !top.ifSeenElse && len(top.in) != 0) || sp != relHeight {
					break run
				}
			} else if allowResultBlocks && len(top.out) == 1 && !top.unreachable {
				if top.kind == ctrlIf && !top.ifSeenElse {
					break run
				}
				want := scalarLocalEffect(top.out[0])
				if want == effectNone || sp != relHeight+1 || sbuf[uint8(sp-1)] != want {
					break run
				}
			} else {
				break run
			}
			if top.kind != ctrlBlock && top.kind != ctrlLoop {
				if top.kind != ctrlIf || (top.ifSeenElse && baseHeight+sp != top.ifThenHeight) {
					break run
				}
			}
			parentHeight := v.ctrls[len(v.ctrls)-2].height
			if parentHeight < baseHeight {
				break run
			}
			if len(v.localInitLog) != top.initHeight {
				v.restoreLocalInitialization(top.initHeight)
			}
			v.ctrls = v.ctrls[:len(v.ctrls)-1]
			relHeight = parentHeight - baseHeight
			position++
		case scalarClsBlock:
			if position+1 >= nData || len(v.ctrls) >= maxInstructionNestingDepth {
				break run
			}
			var out []ValType
			bt := data[position+1]
			if bt != 0x40 {
				if !allowResultBlocks {
					break run
				}
				switch bt {
				case 0x7f:
					out = scalarResultI32
				case 0x7e:
					out = scalarResultI64
				case 0x7d:
					out = scalarResultF32
				case 0x7c:
					out = scalarResultF64
				default:
					break run
				}
			}
			kind := ctrlBlock
			if opcode == 0x03 {
				kind = ctrlLoop
				flags |= ValidatedFuncHasLoop
			} else if opcode == 0x04 {
				if sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
					break run
				}
				sp--
				kind = ctrlIf
			}
			v.ctrls = append(v.ctrls, ctrlFrame{
				kind:       kind,
				out:        out,
				height:     baseHeight + sp,
				initHeight: len(v.localInitLog),
			})
			relHeight = sp
			flags |= ValidatedFuncHasControl
			position += 2
		case scalarClsElse:
			top := &v.ctrls[len(v.ctrls)-1]
			if top.kind != ctrlIf || top.ifSeenElse || len(top.in) != 0 {
				break run
			}
			if len(top.out) == 0 {
				if sp != relHeight {
					break run
				}
			} else if allowResultBlocks && len(top.out) == 1 && !top.unreachable {
				want := scalarLocalEffect(top.out[0])
				if want == effectNone || sp != relHeight+1 || sbuf[uint8(sp-1)] != want {
					break run
				}
			} else {
				break run
			}
			top.ifSeenElse = true
			top.ifThenHeight = baseHeight + sp
			top.unreachable = false
			sp = relHeight
			if len(v.localInitLog) != top.initHeight {
				v.restoreLocalInitialization(top.initHeight)
			}
			position++
		case scalarClsGlobal:
			if v.moduleValidator == nil || position+1 >= nData || len(v.importIndexes[ExternGlobal]) != 0 {
				break run
			}
			idx := int(data[position+1])
			if idx >= 128 || idx >= len(v.m.Globals) {
				break run
			}
			g := &v.m.Globals[idx]
			eff := scalarLocalEffect(g.Type.Type)
			if eff == effectNone {
				break run
			}
			if opcode == 0x23 {
				if sp >= 256 {
					break run
				}
				sbuf[uint8(sp)] = eff
				sp++
			} else {
				if !g.Type.Mutable || sp <= relHeight || sbuf[uint8(sp-1)] != eff {
					break run
				}
				sp--
			}
			if eff == effectV128 {
				flags |= ValidatedFuncUsesSIMD
			}
			flags |= ValidatedFuncTouchesGlobal
			position += 2
		case scalarClsCall:
			if v.moduleValidator == nil || position+1 >= nData {
				break run
			}
			b0 := data[position+1]
			var fidx uint32
			nextPos := position + 2
			if b0 < 0x80 {
				fidx = uint32(b0)
			} else if position+2 < nData && data[position+2] < 0x80 {
				fidx = uint32(b0&0x7f) | uint32(data[position+2])<<7
				nextPos = position + 3
			} else {
				break run
			}
			var ft *CompType
			if v.plainFunctionTypes && len(v.importIndexes[ExternFunc]) == 0 && int(fidx) < len(v.m.FuncTypes) {
				ti := v.m.FuncTypes[fidx]
				if !ti.Rec && int(ti.Index) < len(v.m.Types) {
					ft = &v.m.Types[ti.Index].SubTypes[0].Comp
				}
			}
			if ft == nil {
				var ok bool
				ft, ok = v.funcType(fidx)
				if !ok {
					break run
				}
			}
			np, nr := len(ft.Params), len(ft.Results)
			if sp-relHeight < np || sp-np+nr > 256 {
				break run
			}
			pBase := sp - np
			callSIMD := false
			for i, p := range ft.Params {
				pe := scalarLocalEffect(p)
				if pe == effectNone || sbuf[uint8(pBase+i)] != pe {
					break run
				}
				if pe == effectV128 {
					callSIMD = true
				}
			}
			if nr == 1 {
				re := scalarLocalEffect(ft.Results[0])
				if re == effectNone {
					break run
				}
				if re == effectV128 {
					callSIMD = true
				}
				sbuf[uint8(pBase)] = re
				sp = pBase + 1
			} else if nr == 0 {
				sp = pBase
			} else {
				for _, res := range ft.Results {
					re := scalarLocalEffect(res)
					if re == effectNone {
						break run
					}
					if re == effectV128 {
						callSIMD = true
					}
				}
				for i, res := range ft.Results {
					sbuf[uint8(pBase+i)] = scalarLocalEffect(res)
				}
				sp = pBase + nr
			}
			if callSIMD {
				flags |= ValidatedFuncUsesSIMD
			}
			flags |= ValidatedFuncHasDirectCall | ValidatedFuncMayCollect
			position = nextPos
		case scalarClsMisc:
			switch opcode {
			case 0x00: // unreachable
				sp = relHeight
				v.ctrls[len(v.ctrls)-1].unreachable = true
				flags |= ValidatedFuncHasControl
				position++
			case 0x01:
				position++
			case 0x0f: // return
				out := v.ctrls[0].out
				if len(out) == 0 {
					sp = relHeight
					v.ctrls[len(v.ctrls)-1].unreachable = true
					flags |= ValidatedFuncHasControl
					position++
				} else if allowResultBlocks && len(out) == 1 {
					want := scalarLocalEffect(out[0])
					if want == effectNone || sp <= relHeight || sbuf[uint8(sp-1)] != want {
						break run
					}
					sp = relHeight
					v.ctrls[len(v.ctrls)-1].unreachable = true
					flags |= ValidatedFuncHasControl
					position++
				} else {
					break run
				}
			case 0x1a:
				if sp <= relHeight || sbuf[uint8(sp-1)] == effectNone {
					break run
				}
				sp--
				position++
			case 0x1b:
				if sp-relHeight < 3 || sbuf[uint8(sp-1)] != effectI32 || sbuf[uint8(sp-2)] == effectNone || sbuf[uint8(sp-2)] != sbuf[uint8(sp-3)] {
					break run
				}
				sp -= 2
				position++
			case 0x43:
				if position+5 > nData || sp >= 256 {
					break run
				}
				sbuf[uint8(sp)] = effectF32
				sp++
				position += 5
			case 0x44:
				if position+9 > nData || sp >= 256 {
					break run
				}
				sbuf[uint8(sp)] = effectF64
				sp++
				position += 9
			default:
				break run
			}
		default:
			break run
		}
	}
	r.pos = position
	need := baseHeight + sp
	if cap(v.vals) < need {
		grown := make([]val, need, max(need*2, 16))
		copy(grown, v.vals[:min(len(v.vals), need)])
		v.vals = grown
	} else {
		v.vals = v.vals[:need]
	}
	for i := 0; i < sp; i++ {
		if eff := sbuf[uint8(i)]; eff != effectNone {
			v.vals[baseHeight+i] = val{t: effectValTypes[eff]}
		}
	}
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
