// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo

package wasm

import (
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
)

// fastValidateModuleTables stores compact pre-encoded type/function/global
// lookup tables for TinyGo's whole-function fast validator. Under TinyGo,
// serial validations borrow tinygoFastTablesStorage (static global) so zero
// bytes are placed on TinyGo's fixed-size goroutine stacks.
type fastValidateModuleTables struct {
	localBuf      [256]effectValue
	cbuf          [64]uint64
	globalsBuf    [256]uint8
	globalsLen    int
	typeSigBuf    [64]uint64
	typeSigsHeap  []uint64
	typeSigsLen   int
	funcSigBuf    [256]uint64
	funcSigsHeap  []uint64
	funcSigsLen   int
	addrEff       effectValue
	table0FuncRef uint64
	borrowed      bool
}

var tinygoFastTablesPool struct {
	claimed atomic.Bool
	tables  fastValidateModuleTables
	sbuf    [256]effectValue
}

func (t *fastValidateModuleTables) release() {
	t.typeSigsHeap = nil
	t.funcSigsHeap = nil
	if t.borrowed {
		t.borrowed = false
		tinygoFastTablesPool.claimed.Store(false)
	}
}

func acquireFastValidateTables() *fastValidateModuleTables {
	if tinygoFastTablesPool.claimed.CompareAndSwap(false, true) {
		t := &tinygoFastTablesPool.tables
		t.borrowed = true
		return t
	}
	return nil
}

func encodeFastScalarSig(ft *CompType) uint64 {
	if len(ft.Params) > 16 || len(ft.Results) > 1 {
		return 0
	}
	var sig uint64 = (1 << 8) | uint64(len(ft.Params))
	for j, p := range ft.Params {
		pe := scalarLocalEffect(p)
		if pe == effectNone || pe == effectV128 {
			return 0
		}
		sig |= uint64(pe) << (9 + 3*uint(j))
	}
	if len(ft.Results) == 1 {
		re := scalarLocalEffect(ft.Results[0])
		if re == effectNone || re == effectV128 {
			return 0
		}
		sig |= uint64(re) << 5
	}
	return sig
}

func (v *moduleValidator) prepareFastValidateTables(t *fastValidateModuleTables) {
	if t == nil {
		return
	}
	t.addrEff = effectNone
	if properties, ok := v.memoryProperties(0); ok {
		t.addrEff = effectI32
		if properties&externTypeAddr64 != 0 {
			t.addrEff = effectI64
		}
	}
	t.table0FuncRef = 0
	if tt, ok := v.tableType(0); ok && tt.Ref == FuncRef.Ref() && !tt.Limits.Addr64 {
		t.table0FuncRef = 1
	}
	t.globalsLen = 0
	if len(v.importIndexes[ExternGlobal]) == 0 && len(v.m.Globals) <= len(t.globalsBuf) {
		t.globalsLen = len(v.m.Globals)
		for i := range v.m.Globals {
			eff := scalarLocalEffect(v.m.Globals[i].Type.Type)
			var entry uint8
			if eff != effectNone && eff != effectV128 {
				entry = uint8(eff)
				if v.m.Globals[i].Type.Mutable {
					entry |= 8
				}
			}
			t.globalsBuf[i] = entry
		}
	}

	numTypes := len(v.m.Types)
	plainTypes := true
	for i := 0; i < numTypes; i++ {
		if len(v.m.Types[i].SubTypes) != 1 || v.m.Types[i].SubTypes[0].Comp.Kind != CompFunc {
			plainTypes = false
			break
		}
	}
	if !plainTypes {
		t.typeSigsLen = 0
		t.funcSigsLen = 0
		return
	}

	t.typeSigsLen = numTypes
	var typeSigs []uint64
	if numTypes <= len(t.typeSigBuf) {
		typeSigs = t.typeSigBuf[:numTypes]
		t.typeSigsHeap = nil
	} else {
		if cap(t.typeSigsHeap) < numTypes {
			t.typeSigsHeap = make([]uint64, numTypes)
		} else {
			t.typeSigsHeap = t.typeSigsHeap[:numTypes]
		}
		typeSigs = t.typeSigsHeap
	}
	for i := 0; i < numTypes; i++ {
		typeSigs[i] = encodeFastScalarSig(&v.m.Types[i].SubTypes[0].Comp)
	}

	importedFuncIdxs := v.importIndexes[ExternFunc]
	importedFuncs := len(importedFuncIdxs)
	totalFuncs := importedFuncs + len(v.m.FuncTypes)
	t.funcSigsLen = totalFuncs
	var funcSigs []uint64
	if totalFuncs <= len(t.funcSigBuf) {
		funcSigs = t.funcSigBuf[:totalFuncs]
		t.funcSigsHeap = nil
	} else {
		if cap(t.funcSigsHeap) < totalFuncs {
			t.funcSigsHeap = make([]uint64, totalFuncs)
		} else {
			t.funcSigsHeap = t.funcSigsHeap[:totalFuncs]
		}
		funcSigs = t.funcSigsHeap
	}
	for i, impIdx := range importedFuncIdxs {
		ti := int(v.m.Imports[impIdx].Type.FuncType().Index)
		if uint(ti) < uint(numTypes) {
			funcSigs[i] = typeSigs[ti]
		} else {
			funcSigs[i] = 0
		}
	}
	for i, ftIdx := range v.m.FuncTypes {
		ti := int(ftIdx.Index)
		if uint(ti) < uint(numTypes) {
			funcSigs[importedFuncs+i] = typeSigs[ti]
		} else {
			funcSigs[importedFuncs+i] = 0
		}
	}
}

func (v *moduleValidator) tryValidateFuncFast(fn *Func, ft *CompType, scratch *scalarRunScratch, tables *fastValidateModuleTables) (ValidatedFuncFlags, bool) {
	if tables == nil || len(fn.BodyBytes) == 0 || len(ft.Results) > 1 {
		return 0, false
	}
	var resEff effectValue
	var extraFlags ValidatedFuncFlags
	if len(ft.Results) == 1 {
		resEff = scalarLocalEffect(ft.Results[0])
		if resEff == effectNone {
			return 0, false
		}
		if resEff == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
	}
	nParams := len(ft.Params)
	if nParams > len(tables.localBuf) {
		return 0, false
	}
	next := 0
	for _, p := range ft.Params {
		pe := scalarLocalEffect(p)
		if pe == effectNone {
			return 0, false
		}
		if pe == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
		tables.localBuf[next] = pe
		next++
	}
	for _, run := range fn.Locals.Runs {
		if run.Count > uint32(len(tables.localBuf)-next) {
			return 0, false
		}
		re := scalarLocalEffect(run.Type)
		if re == effectNone {
			return 0, false
		}
		if re == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
		end := next + int(run.Count)
		for ; next < end; next++ {
			tables.localBuf[next] = re
		}
	}
	if uint64(next) > uint64(v.limits.MaxFunctionLocals) {
		return 0, false
	}

	var funcSigs []uint64
	if tables.funcSigsLen > 0 {
		if tables.funcSigsHeap != nil {
			funcSigs = tables.funcSigsHeap
		} else {
			funcSigs = tables.funcSigBuf[:tables.funcSigsLen]
		}
	}
	var typeSigs []uint64
	if tables.typeSigsLen > 0 {
		if tables.typeSigsHeap != nil {
			typeSigs = tables.typeSigsHeap
		} else {
			typeSigs = tables.typeSigBuf[:tables.typeSigsLen]
		}
	}

	sbuf := &tinygoFastTablesPool.sbuf
	if scratch != nil {
		sbuf = &scratch.sbuf
	}
	f, ok := validateFuncFastPure(
		fn.BodyBytes,
		&tables.localBuf, next,
		sbuf, &tables.cbuf,
		&tables.globalsBuf, tables.globalsLen,
		funcSigs, typeSigs,
		tables.addrEff, resEff, tables.table0FuncRef != 0,
	)
	if !ok {
		return 0, false
	}
	flags := extraFlags
	if f&1 != 0 {
		flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
	}
	if f&2 != 0 {
		flags |= ValidatedFuncUsesSignExtension
	}
	if f&4 != 0 {
		flags |= ValidatedFuncHasControl
	}
	if f&8 != 0 {
		flags |= ValidatedFuncHasLoop
	}
	if f&16 != 0 {
		flags |= ValidatedFuncTouchesGlobal
	}
	if f&32 != 0 {
		flags |= ValidatedFuncHasDirectCall | ValidatedFuncMayCollect
	}
	if f&64 != 0 {
		flags |= ValidatedFuncUsesMemoryGrow
	}
	if f&128 != 0 {
		flags |= ValidatedFuncUsesSaturatingTrunc
	}
	if f&256 != 0 {
		flags |= ValidatedFuncUsesBulkMemory
	}
	if f&512 != 0 {
		flags |= ValidatedFuncHasIndirectCall | ValidatedFuncTouchesTable | ValidatedFuncMayCollect
	}
	return flags, true
}

// validateFuncFastPure is a single-loop, pointer-indexed whole-function
// validator designed for TinyGo's LLVM backend to compile into tight native
// register code with zero slice bounds checks and zero heap allocations.
func validateFuncFastPure(
	body []byte,
	locals *[256]effectValue, localsLen int,
	sbuf *[256]effectValue, cbuf *[64]uint64,
	globals *[256]uint8, globalsLen int,
	funcSigs []uint64, typeSigs []uint64,
	addrEff effectValue, funcResEff effectValue, table0FuncRef bool,
) (uint64, bool) {
	base := unsafe.Pointer(unsafe.SliceData(body))
	nData := len(body)
	pos := 0
	sp := 0
	relHeight := 0
	csp := 1
	topUnreach := false
	cbuf[0] = uint64(funcResEff) << 19
	var flags uint64

	for pos < nData {
		op := *(*byte)(unsafe.Add(base, pos))
		if topUnreach {
			if op == 0x0b {
				goto opEnd
			}
			if op == 0x05 {
				goto opElse
			}
			return 0, false
		}
		switch scalarOpClass[op] {
		case scalarClsLocalGet:
			if pos+2 > nData {
				return 0, false
			}
			idx := int(*(*byte)(unsafe.Add(base, pos+1)))
			nextPos := pos + 2
			if idx >= 0x80 {
				if pos+3 > nData {
					return 0, false
				}
				b1 := int(*(*byte)(unsafe.Add(base, pos+2)))
				if b1 >= 0x80 {
					return 0, false
				}
				idx = (idx & 0x7f) | (b1 << 7)
				nextPos = pos + 3
			}
			if idx >= localsLen || sp >= 256 {
				return 0, false
			}
			sbuf[uint8(sp)] = locals[uint8(idx)]
			sp++
			pos = nextPos

		case scalarClsLocalSet:
			if pos+2 > nData {
				return 0, false
			}
			idx := int(*(*byte)(unsafe.Add(base, pos+1)))
			nextPos := pos + 2
			if idx >= 0x80 {
				if pos+3 > nData {
					return 0, false
				}
				b1 := int(*(*byte)(unsafe.Add(base, pos+2)))
				if b1 >= 0x80 {
					return 0, false
				}
				idx = (idx & 0x7f) | (b1 << 7)
				nextPos = pos + 3
			}
			if idx >= localsLen || sp <= relHeight || sbuf[uint8(sp-1)] != locals[uint8(idx)] {
				return 0, false
			}
			sp--
			pos = nextPos

		case scalarClsLocalTee:
			if pos+2 > nData {
				return 0, false
			}
			idx := int(*(*byte)(unsafe.Add(base, pos+1)))
			nextPos := pos + 2
			if idx >= 0x80 {
				if pos+3 > nData {
					return 0, false
				}
				b1 := int(*(*byte)(unsafe.Add(base, pos+2)))
				if b1 >= 0x80 {
					return 0, false
				}
				idx = (idx & 0x7f) | (b1 << 7)
				nextPos = pos + 3
			}
			if idx >= localsLen || sp <= relHeight || sbuf[uint8(sp-1)] != locals[uint8(idx)] {
				return 0, false
			}
			pos = nextPos

		case scalarClsConstI32:
			if sp >= 256 || pos+2 > nData {
				return 0, false
			}
			b0 := *(*byte)(unsafe.Add(base, pos+1))
			if b0 < 0x80 {
				sbuf[uint8(sp)] = effectI32
				sp++
				pos += 2
				continue
			}
			nextPos := pos + 2
			for k := 0; k < 3; k++ {
				if nextPos >= nData {
					return 0, false
				}
				bk := *(*byte)(unsafe.Add(base, nextPos))
				nextPos++
				if bk < 0x80 {
					goto constI32OK
				}
			}
			if nextPos >= nData {
				return 0, false
			}
			{
				b4 := *(*byte)(unsafe.Add(base, nextPos))
				nextPos++
				if b4 >= 0x80 || (b4+8)&0x70 != 0 {
					return 0, false
				}
			}
		constI32OK:
			sbuf[uint8(sp)] = effectI32
			sp++
			pos = nextPos

		case scalarClsConstI64:
			if sp >= 256 || pos+2 > nData {
				return 0, false
			}
			b0 := *(*byte)(unsafe.Add(base, pos+1))
			if b0 < 0x80 {
				sbuf[uint8(sp)] = effectI64
				sp++
				pos += 2
				continue
			}
			nextPos := pos + 2
			for k := 0; k < 8; k++ {
				if nextPos >= nData {
					return 0, false
				}
				bk := *(*byte)(unsafe.Add(base, nextPos))
				nextPos++
				if bk < 0x80 {
					goto constI64OK
				}
			}
			if nextPos >= nData {
				return 0, false
			}
			{
				b9 := *(*byte)(unsafe.Add(base, nextPos))
				nextPos++
				if b9 != 0x00 && b9 != 0x7f {
					return 0, false
				}
			}
		constI64OK:
			sbuf[uint8(sp)] = effectI64
			sp++
			pos = nextPos

		case scalarClsBinary:
			if sp-relHeight < 2 {
				return 0, false
			}
			word := scalarNumericTable[op]
			arg := effectValue(word & 7)
			if sbuf[uint8(sp-1)] != arg || sbuf[uint8(sp-2)] != arg {
				return 0, false
			}
			sbuf[uint8(sp-2)] = effectValue((word >> 3) & 7)
			sp--
			pos++

		case scalarClsUnary:
			if sp <= relHeight {
				return 0, false
			}
			word := scalarNumericTable[op]
			if sbuf[uint8(sp-1)] != effectValue(word&7) {
				return 0, false
			}
			sbuf[uint8(sp-1)] = effectValue((word >> 3) & 7)
			if word&256 != 0 {
				flags |= 2
			}
			pos++

		case scalarClsLoad:
			if addrEff == effectNone || pos+3 > nData {
				return 0, false
			}
			entry := memScalarTable[op]
			if *(*byte)(unsafe.Add(base, pos+1)) > entry&3 || sp <= relHeight || sbuf[uint8(sp-1)] != addrEff {
				return 0, false
			}
			nextPos := pos + 3
			if *(*byte)(unsafe.Add(base, pos+2)) >= 0x80 {
				for k := 0; k < 3; k++ {
					if nextPos >= nData {
						return 0, false
					}
					bk := *(*byte)(unsafe.Add(base, nextPos))
					nextPos++
					if bk < 0x80 {
						goto loadOK
					}
				}
				if nextPos >= nData || *(*byte)(unsafe.Add(base, nextPos)) >= 0x10 {
					return 0, false
				}
				nextPos++
			}
		loadOK:
			sbuf[uint8(sp-1)] = effectValue(entry >> 3)
			flags |= 1
			pos = nextPos

		case scalarClsStore:
			if addrEff == effectNone || pos+3 > nData {
				return 0, false
			}
			entry := memScalarTable[op]
			if *(*byte)(unsafe.Add(base, pos+1)) > entry&3 || sp-relHeight < 2 ||
				sbuf[uint8(sp-1)] != effectValue(entry>>3) || sbuf[uint8(sp-2)] != addrEff {
				return 0, false
			}
			nextPos := pos + 3
			if *(*byte)(unsafe.Add(base, pos+2)) >= 0x80 {
				for k := 0; k < 3; k++ {
					if nextPos >= nData {
						return 0, false
					}
					bk := *(*byte)(unsafe.Add(base, nextPos))
					nextPos++
					if bk < 0x80 {
						goto storeOK
					}
				}
				if nextPos >= nData || *(*byte)(unsafe.Add(base, nextPos)) >= 0x10 {
					return 0, false
				}
				nextPos++
			}
		storeOK:
			sp -= 2
			flags |= 1
			pos = nextPos

		case scalarClsBr:
			if pos+2 > nData {
				return 0, false
			}
			depth := int(*(*byte)(unsafe.Add(base, pos+1)))
			if depth >= 0x80 || depth >= csp {
				return 0, false
			}
			tf := cbuf[csp-1-depth]
			if (tf>>16)&7 != 2 {
				if outEff := effectValue((tf >> 19) & 7); outEff != 0 {
					if sp <= relHeight || sbuf[uint8(sp-1)] != outEff {
						return 0, false
					}
				}
			}
			sp = relHeight
			topUnreach = true
			cbuf[csp-1] |= 1 << 22
			flags |= 4
			pos += 2

		case scalarClsBrIf:
			if pos+2 > nData {
				return 0, false
			}
			depth := int(*(*byte)(unsafe.Add(base, pos+1)))
			if depth >= 0x80 || depth >= csp || sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
				return 0, false
			}
			tf := cbuf[csp-1-depth]
			if (tf>>16)&7 != 2 {
				if outEff := effectValue((tf >> 19) & 7); outEff != 0 {
					if sp-1 <= relHeight || sbuf[uint8(sp-2)] != outEff {
						return 0, false
					}
				}
			}
			sp--
			flags |= 4
			pos += 2

		case scalarClsBlock:
			if pos+2 > nData || csp >= 64 {
				return 0, false
			}
			bt := *(*byte)(unsafe.Add(base, pos+1))
			var outEff uint64
			switch bt {
			case 0x40:
				outEff = 0
			case 0x7f:
				outEff = 1
			case 0x7e:
				outEff = 2
			case 0x7d:
				outEff = 3
			case 0x7c:
				outEff = 4
			default:
				return 0, false
			}
			kind := uint64(op - 1)
			if kind == 3 {
				if sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
					return 0, false
				}
				sp--
			} else if kind == 2 {
				flags |= 8
			}
			cbuf[csp] = uint64(sp) | (kind << 16) | (outEff << 19)
			csp++
			relHeight = sp
			topUnreach = false
			flags |= 4
			pos += 2

		case scalarClsElse:
			goto opElse

		case scalarClsEnd:
			goto opEnd

		case scalarClsGlobal:
			if pos+2 > nData {
				return 0, false
			}
			gidx := int(*(*byte)(unsafe.Add(base, pos+1)))
			nextPos := pos + 2
			if gidx >= 0x80 {
				if pos+3 > nData {
					return 0, false
				}
				b1 := int(*(*byte)(unsafe.Add(base, pos+2)))
				if b1 >= 0x80 {
					return 0, false
				}
				gidx = (gidx & 0x7f) | (b1 << 7)
				nextPos = pos + 3
			}
			if gidx >= globalsLen {
				return 0, false
			}
			entry := globals[uint8(gidx)]
			if entry == 0 {
				return 0, false
			}
			eff := effectValue(entry & 7)
			if op == 0x23 {
				if sp >= 256 {
					return 0, false
				}
				sbuf[uint8(sp)] = eff
				sp++
			} else {
				if entry&8 == 0 || sp <= relHeight || sbuf[uint8(sp-1)] != eff {
					return 0, false
				}
				sp--
			}
			flags |= 16
			pos = nextPos

		case scalarClsCall:
			if pos+2 > nData {
				return 0, false
			}
			fidx := int(*(*byte)(unsafe.Add(base, pos+1)))
			nextPos := pos + 2
			if fidx >= 0x80 {
				if pos+3 > nData {
					return 0, false
				}
				b1 := int(*(*byte)(unsafe.Add(base, pos+2)))
				if b1 >= 0x80 {
					return 0, false
				}
				fidx = (fidx & 0x7f) | (b1 << 7)
				nextPos = pos + 3
			}
			if fidx >= len(funcSigs) {
				return 0, false
			}
			sig := funcSigs[fidx]
			if sig == 0 {
				return 0, false
			}
			nP := int(sig & 31)
			if sp-relHeight < nP {
				return 0, false
			}
			pBase := sp - nP
			pBits := sig >> 9
			for j := 0; j < nP; j++ {
				if sbuf[uint8(pBase+j)] != effectValue(pBits&7) {
					return 0, false
				}
				pBits >>= 3
			}
			if res := effectValue((sig >> 5) & 7); res != 0 {
				if pBase >= 256 {
					return 0, false
				}
				sbuf[uint8(pBase)] = res
				sp = pBase + 1
			} else {
				sp = pBase
			}
			flags |= 32
			pos = nextPos

		case scalarClsMisc:
			switch op {
			case 0x01: // nop
				pos++
			case 0x1a: // drop
				if sp <= relHeight {
					return 0, false
				}
				sp--
				pos++
			case 0x1b: // select
				if sp-relHeight < 3 || sbuf[uint8(sp-1)] != effectI32 || sbuf[uint8(sp-2)] != sbuf[uint8(sp-3)] {
					return 0, false
				}
				sp -= 2
				pos++
			case 0x43: // f32.const
				if sp >= 256 || pos+5 > nData {
					return 0, false
				}
				sbuf[uint8(sp)] = effectF32
				sp++
				pos += 5
			case 0x44: // f64.const
				if sp >= 256 || pos+9 > nData {
					return 0, false
				}
				sbuf[uint8(sp)] = effectF64
				sp++
				pos += 9
			case 0x0f: // return
				if outEff := effectValue((cbuf[0] >> 19) & 7); outEff != 0 {
					if sp <= relHeight || sbuf[uint8(sp-1)] != outEff {
						return 0, false
					}
				}
				sp = relHeight
				topUnreach = true
				cbuf[csp-1] |= 1 << 22
				flags |= 4
				pos++
			case 0x00: // unreachable
				sp = relHeight
				topUnreach = true
				cbuf[csp-1] |= 1 << 22
				flags |= 4
				pos++
			case 0x0e: // br_table
				if sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
					return 0, false
				}
				sp--
				nextPos := pos + 1
				if nextPos >= nData {
					return 0, false
				}
				cnt := int(*(*byte)(unsafe.Add(base, nextPos)))
				nextPos++
				if cnt >= 0x80 {
					if nextPos >= nData {
						return 0, false
					}
					b1 := int(*(*byte)(unsafe.Add(base, nextPos)))
					if b1 >= 0x80 {
						return 0, false
					}
					cnt = (cnt & 0x7f) | (b1 << 7)
					nextPos++
				}
				if nextPos >= nData {
					return 0, false
				}
				d0 := int(*(*byte)(unsafe.Add(base, nextPos)))
				nextPos++
				if d0 >= 0x80 || d0 >= csp {
					return 0, false
				}
				tf0 := cbuf[csp-1-d0]
				var wantEff effectValue
				if (tf0>>16)&7 != 2 {
					wantEff = effectValue((tf0 >> 19) & 7)
				}
				for k := 0; k < cnt; k++ {
					if nextPos >= nData {
						return 0, false
					}
					dk := int(*(*byte)(unsafe.Add(base, nextPos)))
					nextPos++
					if dk >= 0x80 || dk >= csp {
						return 0, false
					}
					tfk := cbuf[csp-1-dk]
					var ek effectValue
					if (tfk>>16)&7 != 2 {
						ek = effectValue((tfk >> 19) & 7)
					}
					if ek != wantEff {
						return 0, false
					}
				}
				if wantEff != 0 {
					if sp <= relHeight || sbuf[uint8(sp-1)] != wantEff {
						return 0, false
					}
				}
				sp = relHeight
				topUnreach = true
				cbuf[csp-1] |= 1 << 22
				flags |= 4
				pos = nextPos
			case 0x11: // call_indirect
				if !table0FuncRef {
					return 0, false
				}
				nextPos := pos + 1
				if nextPos >= nData {
					return 0, false
				}
				tidx := int(*(*byte)(unsafe.Add(base, nextPos)))
				nextPos++
				if tidx >= 0x80 {
					if nextPos >= nData {
						return 0, false
					}
					b1 := int(*(*byte)(unsafe.Add(base, nextPos)))
					if b1 >= 0x80 {
						return 0, false
					}
					tidx = (tidx & 0x7f) | (b1 << 7)
					nextPos++
				}
				if nextPos >= nData || *(*byte)(unsafe.Add(base, nextPos)) != 0 {
					return 0, false
				}
				nextPos++
				if sp <= relHeight || sbuf[uint8(sp-1)] != effectI32 {
					return 0, false
				}
				sp--
				if tidx >= len(typeSigs) {
					return 0, false
				}
				sig := typeSigs[tidx]
				if sig == 0 {
					return 0, false
				}
				nP := int(sig & 31)
				if sp-relHeight < nP {
					return 0, false
				}
				pBase := sp - nP
				pBits := sig >> 9
				for j := 0; j < nP; j++ {
					if sbuf[uint8(pBase+j)] != effectValue(pBits&7) {
						return 0, false
					}
					pBits >>= 3
				}
				if res := effectValue((sig >> 5) & 7); res != 0 {
					if pBase >= 256 {
						return 0, false
					}
					sbuf[uint8(pBase)] = res
					sp = pBase + 1
				} else {
					sp = pBase
				}
				flags |= 512
				pos = nextPos
			case 0x3f: // memory.size
				if addrEff == effectNone || pos+2 > nData || *(*byte)(unsafe.Add(base, pos+1)) != 0 || sp >= 256 {
					return 0, false
				}
				sbuf[uint8(sp)] = addrEff
				sp++
				flags |= 1
				pos += 2
			case 0x40: // memory.grow
				if addrEff == effectNone || pos+2 > nData || *(*byte)(unsafe.Add(base, pos+1)) != 0 || sp <= relHeight || sbuf[uint8(sp-1)] != addrEff {
					return 0, false
				}
				flags |= 65
				pos += 2
			case 0xfc:
				if pos+2 > nData {
					return 0, false
				}
				sub := *(*byte)(unsafe.Add(base, pos+1))
				if sub < 8 {
					if buildfeatures.NonTrappingFloatToIntConversion == 0 || sp <= relHeight || sbuf[uint8(sp-1)] != effectValue(3+((sub>>1)&1)) {
						return 0, false
					}
					sbuf[uint8(sp-1)] = effectValue(1 + ((sub >> 2) & 1))
					flags |= 128
					pos += 2
				} else if sub == 10 {
					if buildfeatures.BulkMemoryOperations == 0 || addrEff == effectNone || pos+4 > nData || *(*byte)(unsafe.Add(base, pos+2)) != 0 || *(*byte)(unsafe.Add(base, pos+3)) != 0 ||
						sp-relHeight < 3 || sbuf[uint8(sp-1)] != addrEff || sbuf[uint8(sp-2)] != addrEff || sbuf[uint8(sp-3)] != addrEff {
						return 0, false
					}
					sp -= 3
					flags |= 257
					pos += 4
				} else if sub == 11 {
					if buildfeatures.BulkMemoryOperations == 0 || addrEff == effectNone || pos+3 > nData || *(*byte)(unsafe.Add(base, pos+2)) != 0 ||
						sp-relHeight < 3 || sbuf[uint8(sp-1)] != addrEff || sbuf[uint8(sp-2)] != effectI32 || sbuf[uint8(sp-3)] != addrEff {
						return 0, false
					}
					sp -= 3
					flags |= 257
					pos += 3
				} else {
					return 0, false
				}
			default:
				return 0, false
			}

		default:
			return 0, false
		}
		continue

	opElse:
		{
			tf := cbuf[csp-1]
			if (tf>>16)&7 != 3 || tf&(1<<23) != 0 {
				return 0, false
			}
			if !topUnreach {
				outEff := effectValue((tf >> 19) & 7)
				if outEff == 0 {
					if sp != relHeight {
						return 0, false
					}
				} else if sp != relHeight+1 || sbuf[uint8(relHeight)] != outEff {
					return 0, false
				}
			}
			cbuf[csp-1] = (tf &^ (1 << 22)) | (1 << 23)
			sp = relHeight
			topUnreach = false
			pos++
			continue
		}

	opEnd:
		{
			tf := cbuf[csp-1]
			outEff := effectValue((tf >> 19) & 7)
			if (tf>>16)&7 == 3 && tf&(1<<23) == 0 && outEff != 0 {
				return 0, false
			}
			if !topUnreach {
				if outEff == 0 {
					if sp != relHeight {
						return 0, false
					}
				} else if sp != relHeight+1 || sbuf[uint8(relHeight)] != outEff {
					return 0, false
				}
			} else {
				sp = relHeight
				if outEff != 0 {
					if sp >= 256 {
						return 0, false
					}
					sbuf[uint8(sp)] = outEff
					sp++
				}
			}
			pos++
			csp--
			if csp == 0 {
				if pos != nData {
					return 0, false
				}
				return flags, true
			}
			pf := cbuf[csp-1]
			relHeight = int(pf & 0xffff)
			topUnreach = (pf>>22)&1 != 0
			continue
		}
	}
	return 0, false
}
