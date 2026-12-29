// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"fmt"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

func (f *zT1Fn) tracksGCFrameRoots() bool {
	return f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && !f.v6NoGC
}

func (f *zT1Body) gcFrameLocal(index int) bool {
	if index < 0 || f.gcFrameRoots == nil {
		return false
	}
	return f.gcFrameRoots.TracksLocal(uint32(index))
}

func needsGCObjectStub(relocs *callRelocTable) bool {
	for i := 0; i < relocs.functions(); i++ {
		function := relocs.serialFunction(i)
		for _, rl := range function {
			if rl.gcObject {
				return true
			}
		}
	}
	return false
}

// Reduced functions have no native loop or guest call. Publish their segment
// bound after ordinary call-graph resolution: callers of the original looping
// body must not inherit this separate reduced-entry contract.
func mergeGCReducedBounds(ordinary, reduced []uint64) []uint64 {
	if len(ordinary) == 0 {
		return reduced
	}
	for i, bits := range reduced {
		ordinary[i] |= bits
	}
	return ordinary
}

// gcI31Reduction proves a whole unsigned induction sum. The i31 identity is
// immediately consumed; no allocation, trap, call, or externally visible store
// can be removed. Local indexes are inferred, not tied to a particular module.
func (f *zT1Body) gcI31Reduction(code []byte) bool {
	if f.interruptible || f.localBase != 0 || len(f.customInstructions) != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Params[0] != wasm.I32 || f.ft.Results[0] != wasm.I32 {
		return false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return false
		}
	}
	r := wasm.ReaderFrom(code)
	op := func(want byte) bool { b, err := r.Byte(); return err == nil && b == want }
	imm := func(want uint32) bool { x, err := r.U32(); return err == nil && x == want }
	local := func() (uint32, bool) {
		if !op(0x20) {
			return 0, false
		}
		x, err := r.U32()
		return x, err == nil && int(x) < len(f.localType)
	}
	if !op(0x03) || !op(0x40) {
		return false
	}
	acc, ok := local()
	if !ok || acc == 0 {
		return false
	}
	counter, ok := local()
	if !ok || counter == 0 || counter == acc {
		return false
	}
	if !op(0xfb) || !imm(28) || !op(0xfb) || !imm(30) || !op(0x6a) || !op(0x21) || !imm(acc) {
		return false
	}
	x, ok := local()
	if !ok || x != counter || !op(0x41) {
		return false
	}
	step, err := r.I32()
	if err != nil || step != 1 {
		return false
	}
	if !op(0x6a) || !op(0x21) || !imm(counter) {
		return false
	}
	x, ok = local()
	if !ok || x != counter {
		return false
	}
	x, ok = local()
	if !ok || x != 0 {
		return false
	}
	if !op(0x49) || !op(0x0d) || !imm(0) || !op(0x0b) {
		return false
	}
	x, ok = local()
	if !ok || x != acc || !op(0x0b) {
		return false
	}
	_, more := r.Peek()
	return !more
}

// GC helpers share the synchronous parked-host dispatch ABI with amd64. Keep
// these values stable: src/wago dispatches them before ordinary imports.
const (
	gcStructReserveDeadNative  uint32 = 40
	gcStructReserveDeadBatch   uint32 = 42
	gcSATBFlush                uint32 = 44
	gcArrayReserveDeadBatch    uint32 = 43
	gcStructDispatchBit        uint32 = 1 << 30
	gcStructAllocDefault       uint32 = 1
	gcStructGet                uint32 = 2
	gcStructSet                uint32 = 3
	gcStructGetS               uint32 = 4
	gcStructGetU               uint32 = 5
	gcStructRefTest            uint32 = 6
	gcStructTableSet           uint32 = 7
	gcAnyConvertExtern         uint32 = 8
	gcExternConvertAny         uint32 = 9
	gcStructRefCast            uint32 = 10
	gcStructAllocOne           uint32 = 11
	gcStructFinalCastGet       uint32 = 12
	gcStructFinalCastArrayLen  uint32 = 13
	gcFuncRefTest              uint32 = 14
	gcStructReserveDead        uint32 = 15
	gcArrayAllocDefault        uint32 = 16
	gcArrayGet                 uint32 = 17
	gcArrayGetS                uint32 = 18
	gcArrayGetU                uint32 = 19
	gcArraySet                 uint32 = 20
	gcArrayLen                 uint32 = 21
	gcArrayAllocFixed          uint32 = 22
	gcArrayAllocUniform        uint32 = 23
	gcArrayAllocData           uint32 = 24
	gcArrayAllocElem           uint32 = 25
	gcArrayDropElem            uint32 = 26
	gcArrayFill                uint32 = 27
	gcArrayCopy                uint32 = 28
	gcArrayInitData            uint32 = 29
	gcArrayInitElem            uint32 = 30
	gcArrayAllocFixedV128Spill uint32 = 31
	gcArrayAllocDefaultNative  uint32 = 32
	gcArrayAllocUniformNative  uint32 = 33
)

func (f *zT1Body) emitFB(r *wasm.Reader) error {
	if f.stats != nil {
		before := f.a.Len()
		sub, err := r.U32()
		if err != nil {
			return err
		}
		err = f.emitFBInner(sub, r)
		f.recordGCOpcodeBytes(sub, f.a.Len()-before)
		return err
	}
	sub, err := r.U32()
	if err != nil {
		return err
	}
	return f.emitFBInner(sub, r)
}

func (f *zT1Body) emitFBInner(sub uint32, r *wasm.Reader) error {
	if sub >= 6 && sub <= 19 {
		return f.emitGCArray(sub, r)
	}
	if sub == 20 || sub == 21 { // ref.test / ref.test_null
		heap, err := r.S33()
		if err != nil {
			return err
		}
		nullable := sub == 21
		if heap >= 0 {
			top := f.s.back()
			if _, targetIsFunc := f.m.TypeFunc(uint32(heap)); targetIsFunc && top != nil && top.elemKind() == ekValue && top.st.kind == stFuncRef && top.st.aux >= uint32(f.m.ImportedFuncCount()) {
				if actualType, ok := f.m.FuncTypeIndex(top.st.aux); ok {
					f.popValue()
					actual := wasm.Ref(false, wasm.IndexedHeap(actualType), false)
					required := wasm.Ref(nullable, wasm.IndexedHeap(wasm.TypeIdx{Index: uint32(heap)}), false)
					matched := int64(0)
					if f.m.ReferenceTypeSubtype(actual, required) {
						matched = 1
					}
					f.pushValue(storage{kind: stConst, typ: mtI32, cval: matched})
					return nil
				}
			}
		}
		_, targetIsFunc := f.m.TypeFunc(uint32(heap))
		if f.gcTypeSubtypingRefTest && heap >= 0 && targetIsFunc {
			return f.emitDynamicFunctionSubtypeTest(uint32(heap), nullable)
		}
		if heap == -16 || heap == -17 || heap == -13 || heap == -14 { // func, extern, nofunc, noextern
			value := f.materialize(f.popValue())
			switch {
			case heap == -16 || heap == -17:
				if nullable {
					f.a.MovImm32(value, 1)
				} else {
					f.cmpImm(value, 0, true)
					f.a.Cset32(value, condNE)
				}
			case nullable:
				f.cmpImm(value, 0, true)
				f.a.Cset32(value, condE)
			default:
				f.a.MovImm32(value, 0)
			}
			f.pushReg(value, mtI32)
			return nil
		}
		if f.v6TryEmitRefTestDirect(heap, nullable, false) {
			return nil
		}
		if f.gcStructHelpers && (heap == -20 || heap == -15) {
			return f.emitNullI31Reference(sub, heap)
		}
		if !f.gcStructHelpers {
			return fmt.Errorf("arm64: ref.test requires GC helpers")
		}
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
		nullableFlag := int64(0)
		if nullable {
			nullableFlag = 1
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: nullableFlag})
		f.pushValue(storage{kind: stConst, typ: mtI32}) // ref.test does not admit exact heap markers
		anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
		return f.callGCStructHelper(gcStructRefTest, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32})
	}
	if sub == 24 || sub == 25 { // br_on_cast / br_on_cast_fail
		return f.emitGCBranchCast(sub, r)
	}
	if sub == 22 || sub == 23 { // ref.cast / ref.cast_null
		heap, exactTarget, err := readRefHeapTypeImmediate(r)
		if err != nil {
			return err
		}
		f.materializePendingTraps()
		if f.v6TryEmitRefCastDirect(heap, sub == 23, exactTarget) {
			return nil
		}
		if f.gcStructHelpers && heap >= 0 {
			if fused, err := f.tryFuseFinalCastStructGet(uint32(heap), sub == 23, r); fused || err != nil {
				return err
			}
			if fused, err := f.tryFuseFinalCastArrayLen(uint32(heap), sub == 23, r); fused || err != nil {
				return err
			}
		}
		if f.gcTypeSubtypingRefTest && heap >= 0 {
			if _, targetIsFunc := f.m.TypeFunc(uint32(heap)); targetIsFunc {
				value := f.popValue()
				gcRoot := value.st.hasGCRoot()
				ref := f.materialize(value)
				f.emitLocalFunctionSubtypeIdentityCheck(ref, uint32(heap), sub == 23, exactTarget, trapCastFailure)
				f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
				return nil
			}
		}
		if f.gcStructHelpers && (heap == -20 || heap == -15 && sub == 23) {
			return f.emitNullI31Reference(sub, heap)
		}
		if !moduleHasCollectorTypes(f.m) {
			value := f.popValue()
			gcRoot := value.st.hasGCRoot()
			ref := f.materialize(value)
			nullable := sub == 23
			var done int
			if nullable {
				done = f.zeroBranch(ref, true, true)
			} else {
				f.trapIfZero(ref, true, true, trapCastFailure)
			}
			switch heap {
			case -20, -19: // i31, eq
				f.a.TstImm32(ref, 1)
				f.trapIf(condE, trapCastFailure)
			case -15, -21, -22: // none, struct, array: no non-null inhabitant without collector types
				f.trapAlways(trapCastFailure)
			case -18, -16, -17, -23: // any, func, extern, exn: every non-null value of the hierarchy passes
			case -13, -14, -12: // nofunc, noextern, noexn: no non-null inhabitant
				f.trapAlways(trapCastFailure)
			default:
				return fmt.Errorf("arm64: ref.cast heap %d requires a live collector", heap)
			}
			if nullable {
				f.patchBranch19(done, f.a.Len())
			}
			f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
			return nil
		}
		if !f.gcStructHelpers {
			return fmt.Errorf("arm64: ref.cast requires GC helpers")
		}
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
		nullable := int64(0)
		if sub == 23 {
			nullable = 1
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: nullable})
		exact := int64(0)
		if exactTarget {
			exact = 1
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: exact})
		anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
		return f.callGCStructHelper(gcStructRefCast, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{anyref})
	}
	if sub == 26 || sub == 27 {
		if f.gcDisableLegacyHandleCast {
			// Unified v6 WasmRef ABI: anyref and externref share the exact same
			// 32-bit WasmRef encoding inside Wasm; conversion is a zero-insn identity.
			if top := f.s.back(); top != nil {
				top.st.setGCRoot(true)
			}
			f.stats.peep("gc-v6-extern-convert-noop")
			return nil
		}
		if !f.gcStructHelpers {
			return fmt.Errorf("arm64: extern conversion requires GC helpers")
		}
		if sub == 26 {
			return f.callGCStructHelper(gcAnyConvertExtern, []wasm.ValType{wasm.ExternRef}, []wasm.ValType{wasm.AnyRef})
		}
		if next, ok := r.Peek(); ok && next == 0x1a {
			// The result has no observer. Preserve operand traps and effects,
			// then avoid creating a permanently rooted conversion identity.
			f.materializePendingTraps()
			f.dropValue()
			_, _ = r.Byte() // validated immediate drop
			f.stats.peep("gc-dead-extern-convert")
			return nil
		}
		return f.callGCStructHelper(gcExternConvertAny, []wasm.ValType{wasm.AnyRef}, []wasm.ValType{wasm.ExternRef})
	}
	if sub == 28 && f.tryFuseI31RoundTrip(r) {
		return nil
	}
	if sub >= 28 && sub <= 30 {
		if sub == 29 || sub == 30 {
			f.materializePendingTraps()
		}
		value := f.materialize(f.popValue())
		switch sub {
		case 28: // ref.i31
			f.a.LslImm(value, value, 1, true)
			if !f.a.OrrImm32(value, value, 1) {
				panic("arm64: i31 tag immediate is not encodable")
			}
			f.pushReg(value, mtI64).st.setGCRoot(f.tracksGCFrameRoots())
		case 29: // i31.get_s
			f.trapIfZero(value, false, true, trapNullReference)
			f.a.AsrImm(value, value, 1, true)
			f.pushReg(value, mtI32)
		case 30: // i31.get_u
			f.trapIfZero(value, false, true, trapNullReference)
			f.a.LsrImm(value, value, 1, true)
			f.pushReg(value, mtI32)
		}
		return nil
	}
	if !f.gcStructHelpers {
		return fmt.Errorf("arm64: unsupported 0xfb opcode %d without GC struct helpers", sub)
	}
	switch sub {
	case 0: // struct.new
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		st, ok := f.stagedStructType(typeIndex)
		if !ok {
			return fmt.Errorf("arm64: struct.new type %d is unavailable", typeIndex)
		}
		forward, next, forwardOK := f.tryForwardGCConstructorGet(r, typeIndex, st)
		var paramsBuf [16]wasm.ValType
		var params []wasm.ValType
		if len(st.Comp.Fields)+1 <= len(paramsBuf) {
			params = paramsBuf[:0]
		} else {
			params = make([]wasm.ValType, 0, len(st.Comp.Fields)+1)
		}
		for _, field := range st.Comp.Fields {
			valueType := field.Storage().Val()
			if field.Storage().Packed() {
				valueType = wasm.I32
			}
			params = append(params, valueType)
		}
		helper := gcStructAllocOne
		if forwardOK {
			if f.gcDisableLegacyHandleCast {
				for range st.Comp.Fields {
					f.dropValue()
				}
				f.pushForwardedStorage(forward)
				*r = next
				f.stats.peep("gc-v6-constructor-get-elide")
				return nil
			}
			if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok && layout.NativeAlloc && layout.PointerFree {
				// Evaluate every initializer before discarding its payload. The
				// helper reserves only a dead identity and cannot observe it.
				f.flush()
				for range st.Comp.Fields {
					f.dropValue()
				}
				params = params[:0]
				helper = gcStructReserveDeadNative
				f.nativeDeadStructType = typeIndex + 1
			}
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		params = append(params, wasm.I32)
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if helper == gcStructAllocOne {
			f.nativeStructAllocation = typeIndex + 1
		}
		fusedSetLocal := -1
		var fusedSetNext wasm.Reader
		if f.gcDisableLegacyHandleCast && helper == gcStructAllocOne && !forwardOK {
			if nextOp, ok := r.Peek(); ok && nextOp == 0x21 {
				peek := *r
				_, _ = peek.Byte()
				if lidx, err := peek.U32(); err == nil {
					written := int(lidx) + f.localBase
					if written < f.nLocals {
						if pr, isFloat, ok := f.pinReg(written); ok && !isFloat &&
							!maskOf(X14, X16, X17).has(pr) && f.locals[written].state != lsStackReg &&
							!f.v6StackHasLocalBelowN(uint32(written), len(st.Comp.Fields)) {
							fusedSetLocal = written
							fusedSetNext = peek
							f.v6StructSetDstReg = pr
							f.v6StructSetFused = false
						}
					}
				}
			}
		}
		err = f.callGCStructHelper(helper, params, []wasm.ValType{result})
		fused := f.v6StructSetFused
		f.v6StructSetDstReg = regNone
		f.v6StructSetFused = false
		if err != nil {
			return err
		}
		if fused && fusedSetLocal >= 0 {
			*r = fusedSetNext
			f.locals[fusedSetLocal].state = lsReg
			f.invalidateLocalWriteFacts(fusedSetLocal)
			f.setFactsForLocal(fusedSetLocal, 0)
			if fusedSetLocal < 64 {
				if f.v6IfGuardDepth != 0 && (fusedSetLocal == f.v6IfGuardIdx || fusedSetLocal == f.v6IfGuardBound) {
					f.v6IfGuardDepth = 0
				}
				for j := range f.v6ArrLenLocal {
					if f.v6ArrLenLocal[j] == int16(fusedSetLocal)+1 {
						f.v6ArrLenLocal[j] = 0
					}
				}
				f.v6ArrLenLocal[fusedSetLocal] = 0
				f.v6NonNegMask &^= 1 << uint(fusedSetLocal)
				f.localWritten |= 1 << uint(fusedSetLocal)
			}
			f.v6PendingArrLen = 0
			f.v6MarkLocalNullChecked(fusedSetLocal)
			if sz, ok := f.v6StructTotalSize(typeIndex); ok && sz <= 8192 {
				f.v6MarkLocalFreshNursery(fusedSetLocal)
			}
			if f.v6StructBaseLocal == fusedSetLocal+1 {
				f.v6StructBaseLocal = 0
			}
			f.v6ProvenTypeLocal = int32(fusedSetLocal + 1)
			f.v6ProvenTypeHeap = int64(typeIndex)
			f.v6ProvenTypeNullable = false
			f.v6ProvenTypeExact = true
			f.stats.peep("gc-v6-struct-new-local-set-fuse")
			return nil
		}
		if forwardOK {
			f.dropValue()
			f.pushForwardedStorage(forward)
			*r = next
			f.stats.peep("gc-constructor-get-forward")
		} else {
			f.v6MarkTopFreshNurseryStruct(typeIndex)
		}
		return nil
	case 1: // struct.new_default
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		if _, ok := f.stagedStructType(typeIndex); !ok {
			return fmt.Errorf("arm64: struct.new_default type %d is unavailable", typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		f.nativeStructAllocation = typeIndex + 1
		if err := f.callGCStructHelper(gcStructAllocDefault, []wasm.ValType{wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.v6MarkTopFreshNurseryStruct(typeIndex)
		return nil
	case 2, 3, 4:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		fieldIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedStructField(typeIndex, fieldIndex)
		if !ok {
			return fmt.Errorf("arm64: struct.get type %d field %d is unavailable", typeIndex, fieldIndex)
		}
		helper, resultType := uint32(gcStructGet), field.Storage().Val()
		if sub == 3 || sub == 4 {
			if !field.Storage().Packed() {
				return fmt.Errorf("arm64: struct.get_s/u field is not packed")
			}
			resultType = wasm.I32
			if sub == 3 {
				helper = gcStructGetS
			} else {
				helper = gcStructGetU
			}
		} else if field.Storage().Packed() {
			return fmt.Errorf("arm64: plain struct.get cannot access a packed field")
		}
		fusedGetLocal := -1
		fusedGetReg := regNone
		fusedGetTee := false
		var fusedGetNext wasm.Reader
		if f.gcDisableLegacyHandleCast {
			mt := mtOf(resultType)
			if (mt == mtI32 || mt == mtI64) && f.s.back() != nil {
				if nextOp, ok := r.Peek(); ok && (nextOp == 0x21 || nextOp == 0x22) {
					peek := *r
					_, _ = peek.Byte()
					if lidx, err := peek.U32(); err == nil {
						written := int(lidx) + f.localBase
						if written < f.nLocals {
							if pr, isFloat, ok := f.pinReg(written); ok && !isFloat && pr != X15 && !f.v6StackHasLocalBelowTop(uint32(written)) {
								fusedGetLocal = written
								fusedGetReg = pr
								fusedGetTee = nextOp == 0x22
								fusedGetNext = peek
							}
						}
					}
				}
			}
		}
		if f.v6TryEmitStructGetDirect(typeIndex, fieldIndex, sub, resultType, fusedGetReg) {
			if fusedGetLocal >= 0 {
				*r = fusedGetNext
				f.locals[fusedGetLocal].state = lsReg
				f.invalidateLocalWriteFacts(fusedGetLocal)
				var facts valueFacts
				if mtOf(resultType) == mtI32 {
					facts = factUpper32Zero
				}
				f.setFactsForLocal(fusedGetLocal, facts)
				if fusedGetLocal < 64 {
					if f.v6IfGuardDepth != 0 && (fusedGetLocal == f.v6IfGuardIdx || fusedGetLocal == f.v6IfGuardBound) {
						f.v6IfGuardDepth = 0
					}
					for j := range f.v6ArrLenLocal {
						if f.v6ArrLenLocal[j] == int16(fusedGetLocal)+1 {
							f.v6ArrLenLocal[j] = 0
						}
					}
					f.v6ArrLenLocal[fusedGetLocal] = 0
					f.v6NonNegMask &^= 1 << uint(fusedGetLocal)
					f.localWritten |= 1 << uint(fusedGetLocal)
				}
				f.v6PendingArrLen = 0
				if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
					f.v6MarkLocalNullChecked(fusedGetLocal)
				}
				if f.v6StructBaseLocal == fusedGetLocal+1 {
					f.v6StructBaseLocal = 0
				}
				if fusedGetTee {
					st := storage{kind: stLocalReg, reg: fusedGetReg, typ: mtOf(resultType), aux: uint32(fusedGetLocal)}
					if facts != 0 {
						st.setValueFacts(facts)
					}
					if f.gcFrameLocal(fusedGetLocal) {
						st.setGCRoot(true)
					}
					f.pushValue(st)
				}
			}
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
		if helper == gcStructGet {
			f.nativeStructType, f.nativeStructField = typeIndex, fieldIndex
		}
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, wasm.I32}, []wasm.ValType{resultType})
	case 5:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		fieldIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedStructField(typeIndex, fieldIndex)
		if !ok || field.Mut() != wasm.Var {
			return fmt.Errorf("arm64: struct.set type %d field %d is unavailable or immutable", typeIndex, fieldIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if f.v6TryEmitStructSetDirect(typeIndex, fieldIndex) {
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
		f.nativeStructType, f.nativeStructField = typeIndex, fieldIndex
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcStructSet, []wasm.ValType{object, valueType, wasm.I32, wasm.I32}, nil)
	default:
		return fmt.Errorf("arm64: unsupported staged 0xfb opcode %d", sub)
	}
}

func (f *zT1Body) emitGCArray(sub uint32, r *wasm.Reader) error {
	if !f.gcArrayHelpers {
		return fmt.Errorf("arm64: unsupported array opcode %d without GC array helpers", sub)
	}
	switch sub {
	case 6: // array.new
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("arm64: array.new type %d is unavailable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		fill, fuseFill := f.matchGCArrayNewFill(r, typeIndex, field)
		if fuseFill {
			fill.replaceInitializer(f)
		}
		forward, next, forwardOK := f.tryForwardGCArrayConstructorGet(r, typeIndex, field)
		if forwardOK || fuseFill && fill.forwardRead && fill.deadObject {
			f.nativeDeadArrayBytes = f.forwardArrayChargeSize(typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if err := f.callGCStructHelper(gcArrayAllocUniform, []wasm.ValType{valueType, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		if forwardOK {
			f.dropValue()
			f.pushForwardedStorage(forward)
			*r = next
			f.stats.peep("gc-array-constructor-get-forward")
		}
		if fuseFill {
			fill.finish(f, r)
		}
		return nil
	case 7: // array.new_default
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		if _, ok := f.stagedArrayType(typeIndex); !ok {
			return fmt.Errorf("arm64: array.new_default type %d is unavailable", typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcArrayAllocDefault, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{result})
	case 8: // array.new_fixed
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		count, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("arm64: array.new_fixed type %d is unavailable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		valueSlots := funcTypeSlots([]wasm.ValType{valueType})
		if uint64(count)*uint64(valueSlots)+2 > maxSyncHostSlots {
			result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
			return f.callGCArrayFixedSpill(typeIndex, count, result)
		}
		var paramsBuf [16]wasm.ValType
		var params []wasm.ValType
		if int(count)+2 <= len(paramsBuf) {
			params = paramsBuf[:0]
		} else {
			params = make([]wasm.ValType, 0, int(count)+2)
		}
		for i := uint32(0); i < count; i++ {
			params = append(params, valueType)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(count)})
		params = append(params, wasm.I32, wasm.I32)
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if err := f.callGCStructHelper(gcArrayAllocFixed, params, []wasm.ValType{result}); err != nil {
			return err
		}
		f.v6MarkTopFreshNurseryArrayFixed(typeIndex, count)
		return nil
	case 9, 10: // array.new_data / array.new_elem
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		segmentIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("arm64: array constructor type %d is unavailable", typeIndex)
		}
		helper := uint32(gcArrayAllocData)
		if sub == 10 {
			if field.Storage().Val().Kind() != wasm.ValRef {
				return fmt.Errorf("arm64: array.new_elem type %d is not a reference array", typeIndex)
			}
			helper = gcArrayAllocElem
		} else if field.Storage().Val().Kind() == wasm.ValRef {
			return fmt.Errorf("arm64: array.new_data type %d has reference storage", typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(segmentIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{result})
	case 11, 12, 13:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("arm64: array.get type %d is unavailable", typeIndex)
		}
		helper, resultType := uint32(gcArrayGet), field.Storage().Val()
		if sub == 12 || sub == 13 {
			if !field.Storage().Packed() {
				return fmt.Errorf("arm64: array.get_s/u type %d is not packed", typeIndex)
			}
			resultType = wasm.I32
			if sub == 12 {
				helper = gcArrayGetS
			} else {
				helper = gcArrayGetU
			}
		} else if field.Storage().Packed() {
			return fmt.Errorf("arm64: plain array.get cannot access packed storage")
		}
		fusedArrLocal := -1
		fusedArrReg := regNone
		fusedArrTee := false
		var fusedArrNext wasm.Reader
		if f.gcDisableLegacyHandleCast {
			mt := mtOf(resultType)
			if (mt == mtI32 || mt == mtI64) && f.s.back() != nil {
				if nextOp, ok := r.Peek(); ok && (nextOp == 0x21 || nextOp == 0x22) {
					peek := *r
					_, _ = peek.Byte()
					if lidx, err := peek.U32(); err == nil {
						written := int(lidx) + f.localBase
						if written < f.nLocals {
							if pr, isFloat, ok := f.pinReg(written); ok && !isFloat && pr != X15 && !f.v6StackHasLocalBelowTop2(uint32(written)) {
								fusedArrLocal = written
								fusedArrReg = pr
								fusedArrTee = nextOp == 0x22
								fusedArrNext = peek
							}
						}
					}
				}
			}
		}
		if f.v6TryEmitArrayGetDirect(typeIndex, sub, resultType, fusedArrReg) {
			if fusedArrLocal >= 0 {
				*r = fusedArrNext
				f.locals[fusedArrLocal].state = lsReg
				f.invalidateLocalWriteFacts(fusedArrLocal)
				var facts valueFacts
				if mtOf(resultType) == mtI32 {
					facts = factUpper32Zero
				}
				f.setFactsForLocal(fusedArrLocal, facts)
				if fusedArrLocal < 64 {
					if f.v6IfGuardDepth != 0 && (fusedArrLocal == f.v6IfGuardIdx || fusedArrLocal == f.v6IfGuardBound) {
						f.v6IfGuardDepth = 0
					}
					for j := range f.v6ArrLenLocal {
						if f.v6ArrLenLocal[j] == int16(fusedArrLocal)+1 {
							f.v6ArrLenLocal[j] = 0
						}
					}
					f.v6ArrLenLocal[fusedArrLocal] = 0
					f.v6NonNegMask &^= 1 << uint(fusedArrLocal)
					f.localWritten |= 1 << uint(fusedArrLocal)
				}
				f.v6PendingArrLen = 0
				if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
					f.v6MarkLocalNullChecked(fusedArrLocal)
				}
				if f.v6StructBaseLocal == fusedArrLocal+1 {
					f.v6StructBaseLocal = 0
				}
				if fusedArrTee {
					st := storage{kind: stLocalReg, reg: fusedArrReg, typ: mtOf(resultType), aux: uint32(fusedArrLocal)}
					if facts != 0 {
						st.setValueFacts(facts)
					}
					if f.gcFrameLocal(fusedArrLocal) {
						st.setGCRoot(true)
					}
					f.pushValue(st)
				}
			}
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, wasm.I32}, []wasm.ValType{resultType})
	case 14:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var {
			return fmt.Errorf("arm64: array.set type %d is unavailable or immutable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if f.v6TryEmitArraySetDirect(typeIndex) {
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcArraySet, []wasm.ValType{object, wasm.I32, valueType, wasm.I32}, nil)
	case 15:
		if f.v6TryEmitArrayLenDirect() {
			return nil
		}
		object := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapArray), false))
		return f.callGCStructHelper(gcArrayLen, []wasm.ValType{object}, []wasm.ValType{wasm.I32})
	case 16:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var {
			return fmt.Errorf("arm64: array.fill type %d is unavailable or immutable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if f.v6TryEmitArrayFillDirect(typeIndex) {
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcArrayFill, []wasm.ValType{object, wasm.I32, valueType, wasm.I32, wasm.I32}, nil)
	case 17:
		dstType, err := r.U32()
		if err != nil {
			return err
		}
		srcType, err := r.U32()
		if err != nil {
			return err
		}
		dstField, ok := f.stagedArrayType(dstType)
		if !ok || dstField.Mut() != wasm.Var {
			return fmt.Errorf("arm64: array.copy destination is unavailable")
		}
		if _, ok := f.stagedArrayType(srcType); !ok {
			return fmt.Errorf("arm64: array.copy source is unavailable")
		}
		if f.v6TryEmitArrayCopyDirect(dstType, srcType) {
			return nil
		}
		f.v6PendingArrayCopyRef = f.v6IsRefArrayCopy(dstType, srcType)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(dstType)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(srcType)})
		dst := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: dstType}), false))
		src := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: srcType}), false))
		err = f.callGCStructHelper(gcArrayCopy, []wasm.ValType{dst, wasm.I32, src, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil)
		f.v6PendingArrayCopyRef = false
		return err
	case 18, 19:
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		segmentIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var {
			return fmt.Errorf("arm64: array.init type %d is unavailable", typeIndex)
		}
		helper := uint32(gcArrayInitData)
		if sub == 19 {
			helper = gcArrayInitElem
			if field.Storage().Val().Kind() != wasm.ValRef {
				return fmt.Errorf("arm64: array.init_elem requires reference storage")
			}
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(segmentIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil)
	default:
		return fmt.Errorf("arm64: unsupported array opcode %d", sub)
	}
}

func (f *zT1Body) tryFuseFinalCastStructGet(typeIndex uint32, nullable bool, r *wasm.Reader) (bool, error) {
	st, ok := f.stagedStructType(typeIndex)
	if !ok || !st.Final {
		return false, nil
	}
	start := r.Offset()
	op, err := r.Byte()
	if err != nil {
		return false, nil
	}
	if op != 0xfb {
		_ = r.JumpTo(start)
		return false, nil
	}
	sub, err := r.U32()
	if err != nil {
		return false, err
	}
	if sub < 2 || sub > 4 {
		_ = r.JumpTo(start)
		return false, nil
	}
	accessType, err := r.U32()
	if err != nil {
		return false, err
	}
	fieldIndex, err := r.U32()
	if err != nil {
		return false, err
	}
	field, ok := f.stagedStructField(accessType, fieldIndex)
	if !ok || accessType != typeIndex || (sub == 2) == field.Storage().Packed() {
		_ = r.JumpTo(start)
		return false, nil
	}
	resultType := field.Storage().Val()
	if field.Storage().Packed() {
		resultType = wasm.I32
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
	if nullable {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(sub - 2)})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	f.stats.peep("final-cast-struct-get-fuse")
	return true, f.callGCStructHelper(gcStructFinalCastGet, []wasm.ValType{anyref, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{resultType})
}

func (f *zT1Body) tryFuseFinalCastArrayLen(typeIndex uint32, nullable bool, r *wasm.Reader) (bool, error) {
	st, ok := f.stagedArraySubtype(typeIndex)
	if !ok || !st.Final {
		return false, nil
	}
	start := r.Offset()
	op, err := r.Byte()
	if err != nil {
		return false, nil
	}
	if op != 0xfb {
		_ = r.JumpTo(start)
		return false, nil
	}
	sub, err := r.U32()
	if err != nil {
		return false, err
	}
	if sub != 15 {
		_ = r.JumpTo(start)
		return false, nil
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	if nullable {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	f.stats.peep("final-cast-array-len-fuse")
	return true, f.callGCStructHelper(gcStructFinalCastArrayLen, []wasm.ValType{anyref, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32})
}

func (f *zT1Body) emitDynamicFunctionSubtypeTest(targetType uint32, nullable bool) error {
	subtypes, ok := f.m.FunctionSubtypeTypeIndexes(targetType)
	if !ok {
		return fmt.Errorf("arm64: function ref.test target type %d is unavailable", targetType)
	}
	savedLocals := append([]localDef(nil), f.locals...)
	f.flush()
	valueElem := f.s.back()
	if valueElem == f.s.head || valueElem.elemKind() != ekValue || valueElem.st.kind != stSlot {
		return fmt.Errorf("arm64: dynamic function ref.test lost canonical operand")
	}
	value := f.allocReg(0)
	base := f.allocReg(maskOf(value))
	end := f.allocReg(maskOf(value, base))
	quotient := f.allocReg(maskOf(value, base, end))
	remainder := f.allocReg(maskOf(value, base, end, quotient))
	f.ld64(value, SP, f.spillOff(valueElem.st.slotIndex()))
	nullSite := f.zeroBranch(value, true, true)
	f.ld64(base, linMemReg, -int32(offFuncRefDescPtr))
	f.cmpRR(value, base, true)
	unknownSites := []int{f.a.Bcond(condBE)}
	f.a.MovImm64(end, uint64((f.m.ImportedFuncCount()+len(f.m.FuncTypes)+1)*runtime.FuncRefDescBytes))
	f.a.Add64(end, base, end)
	f.cmpRR(value, end, true)
	unknownSites = append(unknownSites, f.a.Bcond(condAE))
	f.a.Sub64(value, value, base)
	f.a.MovImm64(end, runtime.FuncRefDescBytes)
	f.a.Udiv64(quotient, value, end)
	f.a.Msub64(remainder, quotient, end, value)
	unknownSites = append(unknownSites, f.zeroBranch(remainder, true, false))
	f.a.SubImm64(quotient, quotient, 1)
	f.ld64(base, base, runtime.TableEntryCodePtrOffset)
	unknownSites = append(unknownSites, f.zeroBranch(base, true, true))
	f.a.LslImm64(end, quotient, 2)
	f.a.Add64(end, base, end)
	f.ld32(quotient, end, 0)
	trueSites := make([]int, 0, len(subtypes)+1)
	for _, typeIndex := range subtypes {
		f.a.MovImm32(end, int32(typeIndex))
		f.cmpRR(quotient, end, false)
		trueSites = append(trueSites, f.a.Bcond(condE))
	}
	f.a.MovImm32(end, -1)
	f.cmpRR(quotient, end, false)
	unknownSites = append(unknownSites, f.a.Bcond(condE))
	falseSite := f.a.Branch()
	trueLabel := f.a.Len()
	if nullable && !f.a.PatchBranch19(nullSite, trueLabel) {
		return fmt.Errorf("arm64: dynamic function ref.test nullable edge exceeds conditional branch range")
	}
	for _, site := range trueSites {
		if !f.a.PatchBranch19(site, trueLabel) {
			return fmt.Errorf("arm64: dynamic function ref.test subtype set exceeds conditional branch range")
		}
	}
	f.a.MovImm32(quotient, 1)
	classifiedTrue := f.a.Branch()
	falseLabel := f.a.Len()
	if !nullable && !f.a.PatchBranch19(nullSite, falseLabel) {
		return fmt.Errorf("arm64: dynamic function ref.test null edge exceeds conditional branch range")
	}
	if !f.a.PatchBranch26(falseSite, falseLabel) {
		return fmt.Errorf("arm64: dynamic function ref.test false edge exceeds branch range")
	}
	f.a.MovImm32(quotient, 0)
	classifiedFalse := f.a.Branch()
	unknownLabel := f.a.Len()
	for _, site := range unknownSites {
		if !f.a.PatchBranch19(site, unknownLabel) {
			return fmt.Errorf("arm64: dynamic function ref.test unknown edge exceeds conditional branch range")
		}
	}
	f.a.MovImm32(quotient, 2)
	classDone := f.a.Len()
	if !f.a.PatchBranch26(classifiedTrue, classDone) || !f.a.PatchBranch26(classifiedFalse, classDone) {
		return fmt.Errorf("arm64: dynamic function ref.test classifier join exceeds branch range")
	}
	f.release(value)
	f.release(base)
	f.release(end)
	f.release(remainder)
	f.cmpImm(quotient, 2, false)
	known := f.a.Bcond(condNE)
	resultReg := quotient
	f.release(quotient)

	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(targetType)})
	if nullable {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	funcref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	if err := f.callGCStructHelper(gcFuncRefTest, []wasm.ValType{funcref, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}); err != nil {
		return err
	}
	if f.usesCalls {
		for x := 0; x < f.nLocals; x++ {
			local := savedLocals[x]
			if local.reg != regNone && (local.state == lsReg || local.state == lsStackReg) {
				f.loadLocalReg(x, local.reg, local.isFloat)
			}
		}
		f.locals = savedLocals
	}
	f.flush()
	result := f.s.back()
	if result == f.s.head || result.elemKind() != ekValue || result.st.kind != stSlot {
		return fmt.Errorf("arm64: dynamic function ref.test lost canonical result")
	}
	done := f.a.Branch()
	if !f.a.PatchBranch19(known, f.a.Len()) {
		return fmt.Errorf("arm64: dynamic function ref.test known edge exceeds conditional branch range")
	}
	f.st32(SP, f.spillOff(result.st.slotIndex()), resultReg)
	if !f.a.PatchBranch26(done, f.a.Len()) {
		return fmt.Errorf("arm64: dynamic function ref.test result join exceeds branch range")
	}
	return nil
}

func (f *zT1Body) emitLocalFunctionSubtypeIdentityCheck(value Reg, targetType uint32, nullable, exactTarget bool, trapCode uint32) {
	success := make([]int, 0, f.m.ImportedFuncCount()+len(f.m.FuncTypes)+1)
	base := f.allocReg(maskOf(value))
	candidate := f.allocReg(maskOf(value).add(base))
	if nullable {
		success = append(success, f.zeroBranch(value, true, true))
	}
	f.ld64(base, linMemReg, -int32(offFuncRefDescPtr))
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: targetType}), exactTarget)
	total := f.m.ImportedFuncCount() + len(f.m.FuncTypes)
	for functionIndex := 0; functionIndex < total; functionIndex++ {
		sourceType, ok := f.m.FuncTypeIndex(uint32(functionIndex))
		if !ok || !f.m.ReferenceTypeSubtype(wasm.Ref(false, wasm.IndexedHeap(sourceType), false), required) {
			continue
		}
		f.a.MovReg64(candidate, base)
		f.leaDisp(candidate, candidate, int32((functionIndex+1)*runtime.FuncRefDescBytes), true)
		f.cmpRR(value, candidate, true)
		success = append(success, f.a.Bcond(condE))
		if functionIndex < f.m.ImportedFuncCount() {
			f.ld64(candidate, candidate, runtime.TableEntryRefSlotOffset)
			f.cmpRR(value, candidate, true)
			success = append(success, f.a.Bcond(condE))
		}
	}
	f.release(candidate)
	f.release(base)
	f.trapAlways(trapCode)
	done := f.a.Len()
	for _, site := range success {
		f.patchBranch19(site, done)
	}
}

func moduleHasCollectorTypes(m *wasm.Module) bool {
	for i := range m.Types {
		for j := range m.Types[i].SubTypes {
			switch m.Types[i].SubTypes[j].Comp.Kind {
			case wasm.CompStruct, wasm.CompArray:
				return true
			}
		}
	}
	return false
}

func (f *zT1Body) emitGCBranchCast(sub uint32, r *wasm.Reader) error {
	flags, err := r.Byte()
	if err != nil {
		return err
	}
	if flags > 3 {
		return fmt.Errorf("arm64: invalid staged branch-cast flags %d", flags)
	}
	depth, err := r.U32()
	if err != nil {
		return err
	}
	if _, _, err := readRefHeapTypeImmediate(r); err != nil { // validated source reference type
		return err
	}
	target, exactTarget, err := readRefHeapTypeImmediate(r)
	if err != nil {
		return err
	}
	targetIsFunc := false
	if target >= 0 {
		_, targetIsFunc = f.m.TypeFunc(uint32(target))
	}
	isAbsNonAny := target == -16 || target == -17 || target == -13 || target == -14
	if !f.gcStructHelpers && !(f.gcTypeSubtypingRefTest && targetIsFunc) && !isAbsNonAny {
		return fmt.Errorf("arm64: unsupported staged branch cast without GC helpers")
	}
	f.materializePendingTraps()
	original := f.popValue()
	gcRoot := original.st.hasGCRoot()
	value := f.materialize(original)
	copyReg := f.allocReg(maskOf(value))
	f.a.MovReg64(copyReg, value)
	f.pushReg(value, mtI64).st.setGCRoot(gcRoot)
	f.pushReg(copyReg, mtI64).st.setGCRoot(gcRoot)
	if targetIsFunc {
		if exactTarget {
			return fmt.Errorf("arm64: exact function br_on_cast target %d is unsupported", target)
		}
		if !f.gcTypeSubtypingRefTest {
			return fmt.Errorf("arm64: function br_on_cast target %d requires function subtype helper", target)
		}
		if err := f.emitDynamicFunctionSubtypeTest(uint32(target), flags&2 != 0); err != nil {
			return err
		}
		return f.brOnCastResult(depth, sub == 24)
	}
	if isAbsNonAny {
		f.flush()
		ref := f.materialize(f.popValue())
		nullable := flags&2 != 0
		switch {
		case target == -16 || target == -17:
			if nullable {
				f.a.MovImm32(ref, 1)
			} else {
				f.cmpImm(ref, 0, true)
				f.a.Cset32(ref, condNE)
			}
		case nullable:
			f.cmpImm(ref, 0, true)
			f.a.Cset32(ref, condE)
		default:
			f.a.MovImm32(ref, 0)
		}
		f.pushReg(ref, mtI32)
		return f.brOnCastResult(depth, sub == 24)
	}
	if !exactTarget && target >= 0 && !f.gcDisableLegacyHandleCast {
		_, isStruct := f.stagedStructType(uint32(target))
		_, isArray := f.stagedArraySubtype(uint32(target))
		if isStruct || isArray {
			f.emitNativeBranchCastTest(uint32(target), flags&2 != 0)
			return f.brOnCastResult(depth, sub == 24)
		}
	}
	if f.gcDisableLegacyHandleCast && target != -20 && target != -15 {
		// Check if v6TryEmitRefTestDirect can handle this target inline before flushing.
		canInline := target == -18 || target == -19 || target == -21 || target == -22
		if !canInline && target >= 0 && target <= 4095 {
			canInline = f.v6CanInlineConcreteTypeCheck(uint32(target), exactTarget)
		}
		if canInline {
			if f.v6TryEmitRefTestDirect(target, flags&2 != 0, exactTarget) {
				return f.brOnCastResult(depth, sub == 24)
			}
		}
	}
	if target == -20 || target == -15 { // i31 or none
		// Canonicalize the prefix before the match register leaves the stack.
		f.flush()
		ref := f.materialize(f.popValue())
		if target == -20 {
			tag := f.allocReg(maskOf(ref))
			f.a.LsrImm(tag, ref, 32, false)
			f.cmpImm(tag, 0, true)
			f.a.Cset32(tag, condE)
			f.a.And32(tag, tag, ref)
			f.a.AndImm32(tag, tag, 1)
			if flags&2 != 0 {
				f.cmpImm(ref, 0, true)
				f.a.Cset32(ref, condE)
				f.a.Orr32(tag, tag, ref)
			}
			f.release(ref)
			f.pushReg(tag, mtI32)
		} else {
			if flags&2 != 0 {
				f.cmpImm(ref, 0, true)
				f.a.Cset32(ref, condE)
			} else {
				f.a.MovImm32(ref, 0)
			}
			f.pushReg(ref, mtI32)
		}
		return f.brOnCastResult(depth, sub == 24)
	}
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: target})
	nullable := int64(0)
	if flags&2 != 0 {
		nullable = 1
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: nullable})
	exact := int64(0)
	if exactTarget {
		exact = 1
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: exact})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	if err := f.callGCStructHelper(gcStructRefTest, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}); err != nil {
		return err
	}
	return f.brOnCastResult(depth, sub == 24)
}

func (f *zT1Body) callGCStructHelper(helper uint32, params, results []wasm.ValType) error {
	before := f.a.Len()
	defer func() {
		n := f.a.Len() - before
		f.stats.addGCHelperCallBytes(n)
		if arm64GCHelperMayAllocate(helper) {
			f.stats.addGCAllocationBytes(n)
		}
		switch helper {
		case gcStructSet, gcStructTableSet, gcArraySet, gcArrayFill, gcArrayCopy, gcArrayInitData, gcArrayInitElem:
			f.stats.addGCBarrierBytes(n)
		}
	}()
	safepoint := uint32(0)
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && arm64GCHelperMayAllocate(helper) {
		safepoint = f.recordGCFrameSafepoint(len(params))
	}
	dispatchHelper := helper
	if helper == gcArrayAllocUniform || helper == gcArrayAllocDefault {
		top := f.s.back()
		if top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
			if layout, ok := f.gcTypeLayout(uint32(top.st.cval), wasm.CompArray); ok && layout.Type.Final && layout.PointerFree && layout.ElemLayout.DirectAccess && (layout.ElemLayout.Size == 4 || layout.ElemLayout.Size == 8) {
				dispatchHelper = gcArrayAllocDefaultNative
				if helper == gcArrayAllocUniform {
					dispatchHelper = gcArrayAllocUniformNative
				}
			}
		}
	}
	payload, ok := shared.EncodeGCDispatch(dispatchHelper, safepoint)
	if !ok {
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.Exact = false
		}
		payload = dispatchHelper
	}
	if helper == gcArrayGet || helper == gcArrayGetS || helper == gcArrayGetU || helper == gcArraySet || helper == gcArrayFill || helper == gcArrayAllocUniform || helper == gcArrayAllocDefault ||
		helper == gcArrayCopy && params[0] == params[2] {
		top := f.s.back()
		if top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
			f.nativeArrayHelper, f.nativeArrayType = helper, uint32(top.st.cval)
		}
	}
	ft := &wasm.CompType{Kind: wasm.CompFunc, Params: params, Results: results}
	if err := f.callHostSync(int(gcStructDispatchBit|payload), ft); err != nil {
		return err
	}
	f.gcHelperUses |= shared.GCHelperUseBit(dispatchHelper)
	return nil
}

func (f *zT1Body) recordGCFrameSafepoint(paramCount int) uint32 {
	plan := f.gcFrameRoots
	id := plan.SafepointBase + uint32(plan.SafepointCount()+1)
	if id == 0 || id > shared.GCSafepointIDMax {
		plan.Exact = false
		return 0
	}
	roots := f.rootsBottomToTop()
	if paramCount < 0 || paramCount > len(roots) {
		plan.Exact = false
		return id
	}
	siteIndex := plan.SafepointCount()
	if siteIndex >= plan.AllocationMaskCount() {
		plan.Exact = false
		return id
	}
	f.materializeGCFrameLocalsAt(siteIndex, false)
	builder := plan.BeginSafepoint()
	if !plan.AppendLiveLocalOffsets(siteIndex, false, &builder) {
		builder.Abort()
		plan.Exact = false
		return id
	}
	hidden := len(roots) - paramCount
	slot := 0
	for i, rootID := range roots {
		root := f.s.node(rootID)
		if i < hidden && root.elemKind() == ekValue && root.st.hasGCRoot() {
			off := f.spillOff(slot)
			if off < 0 {
				builder.Abort()
				plan.Exact = false
				return id
			}
			builder.AppendOffset(uint32(off))
		}
		slot += rootMachineType(root).stackSlots()
	}
	for _, off := range plan.FixedOffsets() {
		builder.AppendOffset(off + uint32(f.calleeSaveBytes))
	}
	offsets, ok := builder.Offsets()
	if !ok {
		builder.Abort()
		plan.Exact = false
		return id
	}
	sortU32Arm64(offsets)
	if !builder.Commit() {
		builder.Abort()
		plan.Exact = false
		return id
	}
	f.stats.addGCRootMapBytes(8 + len(offsets)*4)
	return id
}

func arm64GCFrameRefType(m *wasm.Module, t wasm.ValType) bool {
	if t.Kind() != wasm.ValRef {
		return false
	}
	heap := t.Ref().Heap()
	switch heap.Kind() {
	case wasm.HeapAbs:
		switch heap.Abs() {
		case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
			return true
		default:
			return false
		}
	case wasm.HeapDefType:
		kind, valid := heap.DefCompKind()
		if !valid {
			return true
		}
		return kind == wasm.CompStruct || kind == wasm.CompArray
	case wasm.HeapTypeIndex:
		index := heap.Type().Index
		for _, group := range m.Types {
			if index < uint32(len(group.SubTypes)) {
				kind := group.SubTypes[index].Comp.Kind
				return kind == wasm.CompStruct || kind == wasm.CompArray
			}
			index -= uint32(len(group.SubTypes))
		}
		return true
	default:
		return true
	}
}

func arm64GCHelperMayAllocate(helper uint32) bool {
	switch helper {
	case gcStructAllocDefault, gcStructAllocOne, gcStructReserveDead, gcStructReserveDeadNative, gcStructReserveDeadBatch, gcArrayReserveDeadBatch,
		gcArrayAllocDefault, gcArrayAllocFixed, gcArrayAllocUniform,
		gcArrayAllocData, gcArrayAllocElem, gcArrayAllocFixedV128Spill:
		return true
	default:
		return false
	}
}

func (f *zT1Body) callGCArrayFixedSpill(typeIndex, count uint32, resultType wasm.ValType) error {
	roots := f.rootsBottomToTop()
	if uint64(count) > uint64(len(roots)) {
		return fmt.Errorf("arm64: array.new_fixed count %d exceeds operand depth %d", count, len(roots))
	}
	first := len(roots) - int(count)
	firstSlot := 0
	for i := 0; i < first; i++ {
		firstSlot += f.s.node(roots[i]).st.typ.stackSlots()
	}
	f.flush()
	ptr := f.allocReg(0)
	f.a.LeaSP(ptr, f.spillOff(firstSlot))
	f.pushReg(ptr, mtI64)
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(count)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	if err := f.callGCStructHelper(gcArrayAllocFixedV128Spill, []wasm.ValType{wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{resultType}); err != nil {
		return err
	}
	resultValue := f.popValue()
	resultIsRoot := resultValue.st.hasGCRoot()
	result := f.materialize(resultValue)
	for i := uint32(0); i < count; i++ {
		f.popValue()
	}
	f.pushReg(result, mtI64).st.setGCRoot(resultIsRoot)
	return nil
}

func stagedStructType(m *wasm.Module, typeIndex uint32) (wasm.SubType, bool) {
	if m == nil {
		return wasm.SubType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub, sub.Comp.Kind == wasm.CompStruct
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.SubType{}, false
}

func stagedArraySubtype(m *wasm.Module, typeIndex uint32) (wasm.SubType, bool) {
	if m == nil {
		return wasm.SubType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub, sub.Comp.Kind == wasm.CompArray
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.SubType{}, false
}

func stagedStructField(m *wasm.Module, typeIndex, fieldIndex uint32) (wasm.FieldType, bool) {
	st, ok := stagedStructType(m, typeIndex)
	if !ok || fieldIndex >= uint32(len(st.Comp.Fields)) {
		return wasm.FieldType{}, false
	}
	return st.Comp.Fields[fieldIndex], true
}

func stagedArrayType(m *wasm.Module, typeIndex uint32) (wasm.FieldType, bool) {
	if m == nil {
		return wasm.FieldType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub.Comp.Array, sub.Comp.Kind == wasm.CompArray
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.FieldType{}, false
}

// arrayAllocationShortcut uses a collector-reserved identity for small scalar
// arrays. The ordinary helper owns all safepoints and replenishes reservations.
// All operands and locals are homed before entering; X2-X7 are caller scratch.
func (f *zT1Body) arrayAllocationShortcut(helper, typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess {
		return -1
	}
	elemSize := layout.ElemLayout.Size
	if elemSize != 4 && elemSize != 8 {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	lengthOff := f.spillOff(argSlot)
	if helper == gcArrayAllocUniform {
		lengthOff = f.spillOff(argSlot + 1)
	}
	f.ld32(X2, SP, lengthOff)
	// Bound generated fill work and avoid all size arithmetic overflow.
	f.cmpImm(X2, 64, false)
	cold(f.a.Bcond(condA))
	shift := uint8(2)
	if elemSize == 8 {
		shift = 3
	}
	f.a.LslImm(X3, X2, shift, true)
	f.a.AddImm32(X3, X3, gc.PayloadOffset+7)
	f.a.AndImm32(X3, X3, ^uint32(7))
	done := f.emitNurseryAllocation(typeIndex, fallback, func() {
		f.st32(X16, 8, X2)
		headerFlags := uint32(gc.FlagPointerFree | gc.FlagTypeFastValid | gc.FlagTypeArray | gc.FlagTypeFinal)
		f.a.MovImm32(X17, int32(headerFlags))
		f.st32(X16, 12, X17)
		f.a.AddImm64(X16, X16, gc.PayloadOffset)
		if helper == gcArrayAllocUniform {
			if elemSize == 4 {
				f.ld32(X17, SP, f.spillOff(argSlot))
			} else {
				f.ld64(X17, SP, f.spillOff(argSlot))
			}
		} else {
			f.a.MovImm32(X17, 0)
		}
		f.emitGCScalarFill(X16, X2, X17, elemSize)
	})
	f.stats.peep("gc-array-allocation-native")
	return done
}

// emitNurseryAllocation consumes one reserved nursery identity. X3 holds the
// object size. initObject receives the header address in X16 and may use X17
// and X2. The size, identity, and bump remain live in X3–X7, X9, and X10
// until publication.
func (f *zT1Body) emitNurseryAllocation(typeIndex uint32, fallback []int, initObject func()) int {
	cold := func(site int) { fallback = append(fallback, site) }
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	cold(f.a.Cbz64(X9))
	f.ld64(X9, X9, gc.NativeInstanceViewCollectorOffset)
	cold(f.a.Cbz64(X9))
	f.ld32(X16, X9, gc.NativeViewNurseryObjectMaxBytesOffset)
	f.cmpRR(X3, X16, false)
	cold(f.a.Bcond(condAE))
	f.ld64(X10, X9, gc.NativeViewStructAllocStateOffset)
	cold(f.a.Cbz64(X10))
	f.ld32(X4, X10, gc.NativeStructAllocCursorOffset)
	f.ld32(X16, X10, gc.NativeStructAllocCountOffset)
	f.cmpImm(X16, gc.NativeStructAllocHandleCapacity, false)
	cold(f.a.Bcond(condA))
	f.cmpRR(X4, X16, false)
	cold(f.a.Bcond(condAE))
	f.a.AddShifted(X17, X10, X4, 2, false)
	f.ld32(X5, X17, gc.NativeStructAllocHandlesOffset)
	f.ld64(X6, X9, gc.NativeViewAllocationCountOffset)
	cold(f.a.Cbz64(X6))
	f.ld32(X7, X10, gc.NativeStructAllocChunkCursorOffset)
	f.a.AddImm32(X7, X7, 7)
	f.a.AndImm32(X7, X7, ^uint32(7))
	f.ld32(X16, X10, gc.NativeStructAllocChunkEndOffset)
	f.cmpRR(X7, X16, false)
	cold(f.a.Bcond(condA))
	f.a.Sub32(X16, X16, X7)
	f.cmpRR(X3, X16, false)
	cold(f.a.Bcond(condA))
	f.ld64(X16, X9, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceNursery*gc.NativeViewSpaceStride+gc.NativeSpaceBaseOffset))
	cold(f.a.Cbz64(X16))
	f.a.Add64(X16, X16, X7) // destination header
	// No fallbacks or safepoints after this point. Publish only initialized data.
	f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	f.ld64(X17, X17, gc.NativeInstanceViewLocalTypesOffset)
	if typeIndex <= 4095 {
		f.ld32(X17, X17, int32(typeIndex*4))
	} else {
		f.a.MovImm64(X11, uint64(typeIndex)*4)
		f.a.Add64(X17, X17, X11)
		f.ld32(X17, X17, 0)
	}
	f.st32(X16, 0, X17)
	f.st32(X16, 4, X3)
	initObject()
	f.ld64(X16, X9, gc.NativeViewHandlesOffset)
	f.a.AddShifted(X16, X16, X5, 4, false)
	f.st32(X16, gc.NativeHandleOffsetOffset, X7)
	f.st32(X16, gc.NativeHandleSizeOffset, X3)
	f.st32(X16, gc.NativeHandleCardSlotOffset, ZR)
	f.a.Add32(X7, X7, X3)
	f.st32(X10, gc.NativeStructAllocChunkCursorOffset, X7)
	f.ld64(X17, X6, 0)
	f.a.AddImm64(X17, X17, 1)
	f.st64(X6, 0, X17)
	f.a.MovImm32(X17, int32(gc.NativeSpaceNursery)<<16)
	f.st32(X16, gc.NativeHandleMetadataOffset, X17)
	f.a.AddImm32(X4, X4, 1)
	f.st32(X10, gc.NativeStructAllocCursorOffset, X4)
	f.a.LslImm(X5, X5, 1, true)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X5)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	return done
}

type gcArrayCopyLoop struct {
	dst, src, index  int
	typeIndex, limit uint32
}

func (f *zT1Body) inspectGCArrayCopyLoop(source *wasm.Reader) (gcArrayCopyLoop, bool) {
	var plan gcArrayCopyLoop
	r := *source
	op := func(want byte) bool { got, err := r.Byte(); return err == nil && got == want }
	u32 := func(want uint32) bool { got, err := r.U32(); return err == nil && got == want }
	local := func(in *int) bool {
		if !op(0x20) {
			return false
		}
		x, err := r.U32()
		if err != nil || uint64(x) >= uint64(len(f.locals)) {
			return false
		}
		*in = int(x)
		return true
	}
	if !local(&plan.dst) || !local(&plan.index) || !local(&plan.src) ||
		plan.dst == plan.index || plan.src == plan.index || f.localType[plan.index] != mtI32 {
		return plan, false
	}
	index := uint32(plan.index)
	getIndex := func() bool { return op(0x20) && u32(index) }
	if !getIndex() || !op(0xfb) || !u32(11) { // array.get
		return plan, false
	}
	typ, err := r.U32()
	if err != nil || !op(0xfb) || !u32(14) || !u32(typ) || // array.set
		!getIndex() || !op(0x41) {
		return plan, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !op(0x6a) || !op(0x21) || !u32(index) || !getIndex() || !op(0x41) {
		return plan, false
	}
	limit, err := r.I32()
	if err != nil || limit < 8 || limit > 256 || !op(0x49) || !op(0x0d) || !u32(0) || !op(0x0b) {
		return plan, false
	}
	layout, ok := f.gcTypeLayout(typ, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess || layout.Type.Comp.Array.Mut() != wasm.Var ||
		layout.Type.Comp.Array.Storage().Val() != wasm.I32 {
		return plan, false
	}
	plan.typeIndex, plan.limit = typ, uint32(limit)
	return plan, true
}

// Copy a bounded, checked prefix of a same-index scalar array copy loop. The
// last iteration always runs through the original loop, preserving its exit
// and local state. Unproven bounds take the original path, including stores
// performed before an out-of-bounds element traps.
func (f *zT1Body) emitGCArrayCopyPrefix(source *wasm.Reader) {
	scratch := maskOf(X9, X10, X16, X17)
	if !f.opt(optLinearIntegerTree) || f.depth() != 0 || f.localBase != 0 || f.moduleEH || f.preserveCallerPins ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.pinnedLocalMask&scratch != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	plan, ok := f.inspectGCArrayCopyLoop(source)
	if !ok || f.localConstZero(plan.dst) || f.localConstZero(plan.src) || f.localConstZero(plan.index) {
		return
	}
	var regs [3]Reg
	for i := range regs {
		regs[i] = f.allocRegOrNone(scratch)
		if regs[i] == regNone {
			return
		}
		scratch = scratch.add(regs[i])
	}
	dst, src, index := regs[0], regs[1], regs[2]
	data := f.allocFReg(0)
	defer f.releaseF(data)

	if f.loopInterruptible() {
		f.emitInterruptCheck(true)
	}
	// Do not mutate pinned-local states after convergeFrameBranchState has
	// recorded the loop entry state: caller-saved pins demoted to lsMem must
	// remain in memory across both the prefix and the loop header.
	readLocal := func(local int, reg Reg) {
		if home, _, pinned := f.pinReg(local); pinned && (f.locals[local].state == lsReg || f.locals[local].state == lsStackReg) {
			f.a.MovReg64(reg, home)
		} else {
			f.ld64(reg, SP, f.localOff(local))
		}
	}
	var fallback [24]int
	n := 0
	cold := func(at int) { fallback[n] = at; n++ }
	readLocal(plan.index, index)
	f.a.MovReg32(index, index)
	last := plan.limit - 1
	f.cmpImm(index, last, false)
	cold(f.a.Bcond(condAE))
	address := func(local int, out Reg) {
		readLocal(local, X16)
		f.resolveExactGCObject(plan.typeIndex, false, cold)
		f.ld32(X17, X10, 8)
		f.cmpImm(X17, plan.limit, false)
		cold(f.a.Bcond(condB))
		f.a.AddImm64(X10, X10, gc.PayloadOffset)
		f.a.AddShifted(out, X10, index, 2, false)
	}
	address(plan.src, src)
	address(plan.dst, dst)
	f.a.MovImm32(X17, int32(last))
	f.a.Sub32(index, X17, index)
	f.cmpImm(index, 4, false)
	tail := f.a.Bcond(condB)
	vectorLoop := f.a.Len()
	f.a.LdrQPost(data, src, 16)
	f.a.StrQPost(dst, 16, data)
	f.a.SubImm32(index, index, 4)
	f.cmpImm(index, 4, false)
	f.patchBranch19(f.a.Bcond(condAE), vectorLoop)
	f.patchBranch19(tail, f.a.Len())
	finish := f.a.Cbz32(index)
	scalarLoop := f.a.Len()
	f.ld32(X16, src, 0)
	f.st32(dst, 0, X16)
	f.a.AddImm64(src, src, 4)
	f.a.AddImm64(dst, dst, 4)
	f.a.SubImm32(index, index, 1)
	f.patchBranch19(f.a.Cbnz32(index), scalarLoop)
	f.patchBranch19(finish, f.a.Len())
	if home, _, pinned := f.pinReg(plan.index); pinned && (f.locals[plan.index].state == lsReg || f.locals[plan.index].state == lsStackReg) {
		f.a.MovReg32(home, X17)
		if f.locals[plan.index].state == lsStackReg {
			f.storeLocalReg(plan.index, home, false)
		}
	} else {
		f.st64(SP, f.localOff(plan.index), X17)
	}
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-copy-loop-prefix")
}

// arrayScalarShortcut accesses pointer-free arrays and reads collector
// references. Reference stores still use the helper's write barrier. Failed
// checks use the existing helper, including its precise traps.
// Operands are read from canonical slots before control-frame marshalling.
func (f *zT1Body) arrayScalarShortcut(helper, typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final ||
		!(layout.PointerFree && layout.ElemLayout.DirectAccess ||
			helper == gcArrayGet && layout.ElemLayout.CollectorRef && layout.ElemLayout.Size == 4) {
		return -1
	}
	size := layout.ElemLayout.Size
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return -1
	}
	if (size == 1 || size == 2) && helper != gcArrayGetS && helper != gcArrayGetU && helper != gcArraySet {
		return -1
	}
	if (size == 4 || size == 8) && helper != gcArrayGet && helper != gcArraySet && helper != gcArrayFill {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	f.exactGCObject(typeIndex, argSlot, false, cold)
	f.ld32(X16, SP, f.spillOff(argSlot+1)) // element index
	f.ld32(X17, X10, 8)                    // array length
	f.cmpRR(X16, X17, false)
	if helper != gcArrayFill {
		cold(f.a.Bcond(condAE))
	} else {
		cold(f.a.Bcond(condA))
		f.a.Sub32(X17, X17, X16)
		f.ld32(X9, SP, f.spillOff(argSlot+3)) // fill length
		f.cmpRR(X9, X17, false)
		cold(f.a.Bcond(condA))
	}
	shift := uint8(0)
	switch size {
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	}
	f.a.AddShifted(X10, X10, X16, shift, false)
	if helper == gcArrayGet || helper == gcArrayGetS || helper == gcArrayGetU {
		switch size {
		case 1:
			if helper == gcArrayGetS {
				f.a.LdrsbImm(X16, X10, gc.PayloadOffset, false)
			} else {
				f.a.Ldrb(X16, X10, gc.PayloadOffset)
			}
		case 2:
			if helper == gcArrayGetS {
				f.a.LdrshImm(X16, X10, gc.PayloadOffset, false)
			} else {
				f.a.Ldrh(X16, X10, gc.PayloadOffset)
			}
		case 4:
			f.ld32(X16, X10, int32(gc.PayloadOffset))
		case 8:
			f.ld64(X16, X10, int32(gc.PayloadOffset))
		}
		f.ld64(X11, linMemReg, -int32(offCustomCtx))
		f.st64(X11, hcResults, X16)
	} else if helper == gcArraySet {
		switch size {
		case 1:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.a.Strb(X16, X10, gc.PayloadOffset)
		case 2:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.a.Strh(X16, X10, gc.PayloadOffset)
		case 4:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.st32(X10, int32(gc.PayloadOffset), X16)
		case 8:
			f.ld64(X16, SP, f.spillOff(argSlot+2))
			f.st64(X10, int32(gc.PayloadOffset), X16)
		}
	} else {
		if size == 4 {
			f.ld32(X16, SP, f.spillOff(argSlot+2))
		} else {
			f.ld64(X16, SP, f.spillOff(argSlot+2))
		}
		f.a.AddImm64(X10, X10, gc.PayloadOffset)
		f.emitGCScalarFill(X10, X9, X16, size)
	}
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-scalar-native")
	return done
}

// exactGCObject leaves the object address in X10 after checking the
// compact handle, storage space and the instance's canonical type identity.
func (f *zT1Body) exactGCObject(typeIndex uint32, argSlot int, nurseryOnly bool, cold func(int)) {
	f.ld64(X16, SP, f.spillOff(argSlot))
	f.resolveExactGCObject(typeIndex, nurseryOnly, cold)
}

func (f *zT1Body) resolveExactGCObject(typeIndex uint32, nurseryOnly bool, cold func(int)) {
	cold(f.a.Cbz64(X16))
	f.a.LsrImm(X17, X16, 32, false)
	cold(f.a.Cbnz64(X17))
	f.a.TstImm64(X16, 1)
	cold(f.a.Bcond(condNE))
	f.a.LsrImm(X16, X16, 1, true)
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	cold(f.a.Cbz64(X9))
	f.ld64(X9, X9, gc.NativeInstanceViewCollectorOffset)
	cold(f.a.Cbz64(X9))
	f.ld32(X17, X9, gc.NativeViewHandleCountOffset)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condAE))
	f.ld64(X10, X9, gc.NativeViewHandlesOffset)
	f.a.AddShifted(X10, X10, X16, 4, false)
	f.ld32(X17, X10, gc.NativeHandleMetadataOffset)
	f.a.LsrImm(X17, X17, 16, true)
	f.a.AndImm32(X17, X17, 255)
	spaceBase := int32(gc.NativeViewSpacesOffset + gc.NativeSpaceNursery*gc.NativeViewSpaceStride + gc.NativeSpaceBaseOffset)
	if nurseryOnly {
		f.cmpImm(X17, uint32(gc.NativeSpaceNursery), false)
		cold(f.a.Bcond(condNE))
	} else {
		f.a.SubImm32(X17, X17, uint32(gc.NativeSpaceNursery))
		f.cmpImm(X17, uint32(gc.NativeSpaceCount-gc.NativeSpaceNursery), false)
		cold(f.a.Bcond(condAE))
		f.a.AddShifted(X9, X9, X17, 4, false) // NativeViewSpaceStride is 16
	}
	f.ld32(X16, X10, gc.NativeHandleOffsetOffset)
	f.ld64(X10, X9, spaceBase)
	f.a.Add64(X10, X10, X16)
	// Resolve the module-local type into this collector's canonical domain.
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	f.ld64(X9, X9, gc.NativeInstanceViewLocalTypesOffset)
	if typeIndex <= 4095 {
		f.ld32(X17, X9, int32(typeIndex*4))
	} else {
		f.a.MovImm64(X17, uint64(typeIndex)*4)
		f.a.Add64(X17, X9, X17)
		f.ld32(X17, X17, 0)
	}
	f.ld32(X16, X10, 0)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condNE))
}

// arrayReferenceStoreShortcut publishes a reference only into a nursery array.
// Throughput GC needs no remembered edge for nursery destinations. Promoted
// arrays, Tiny's incrementally traced space and unsupported values continue
// through the ordinary checked helper and its write barrier.
func (f *zT1Body) arrayReferenceStoreShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.ElemLayout.CollectorRef || layout.ElemLayout.Size != 4 {
		return -1
	}
	heap := layout.Type.Comp.Array.Storage().Val().Ref().Heap()
	if heap.Kind() != wasm.HeapTypeIndex {
		return -1
	}
	child := resolveV6RecTypeIdx(f.m, typeIndex, heap.Type())
	childLayout, ok := f.gcTypeLayout(child, wasm.CompStruct)
	if !ok {
		childLayout, ok = f.gcTypeLayout(child, wasm.CompArray)
	}
	if !ok || !childLayout.Type.Final {
		return -1
	}
	var fallback [17]int
	n := 0
	cold := func(site int) {
		fallback[n] = site
		n++
	}
	f.exactGCObject(typeIndex, argSlot, true, cold)
	f.ld32(X16, SP, f.spillOff(argSlot+1))
	f.ld32(X17, X10, 8)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condAE))
	f.a.AddShifted(X2, X10, X16, 2, false)

	null := -1
	if layout.ElemLayout.Nullable {
		f.ld64(X16, SP, f.spillOff(argSlot+2))
		null = f.a.Cbz64(X16)
	}
	f.exactGCObject(child, argSlot+2, true, cold)
	if null >= 0 {
		f.patchBranch19(null, f.a.Len())
	}
	f.ld32(X16, SP, f.spillOff(argSlot+2))
	f.st32(X2, int32(gc.PayloadOffset), X16)
	done := f.a.Branch()
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-nursery-ref-store")
	return done
}

// arrayScalarCopyShortcut moves a small, checked range between two
// arrays of the same pointer-free type. Copy direction preserves overlapping
// ranges in the same array. Other layouts and larger ranges use the helper.
func (f *zT1Body) arrayScalarCopyShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess {
		return -1
	}
	size := layout.ElemLayout.Size
	if size != 4 && size != 8 {
		return -1
	}
	shift := uint8(2)
	if size == 8 {
		shift = 3
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	f.ld32(X11, SP, f.spillOff(argSlot+4))
	f.cmpImm(X11, 256, false)
	cold(f.a.Bcond(condA))
	address := func(slot int, out Reg) {
		f.exactGCObject(typeIndex, slot, false, cold)
		f.ld32(X16, SP, f.spillOff(slot+1))
		f.ld32(X17, X10, 8)
		f.cmpRR(X16, X17, false)
		cold(f.a.Bcond(condA))
		f.a.Sub32(X17, X17, X16)
		f.cmpRR(X11, X17, false)
		cold(f.a.Bcond(condA))
		f.a.AddShifted(out, X10, X16, shift, false)
		f.a.AddImm64(out, out, gc.PayloadOffset)
	}
	address(argSlot, X2)
	address(argSlot+2, X3)
	empty := f.a.Cbz32(X11)
	f.cmpRR(X2, X3, true)
	backward := f.a.Bcond(condA)
	left := f.allocFReg(0)
	right := f.allocFReg(regMask(0).add(left))
	const packetBytes = 32
	packetElements := packetBytes / size
	copyPackets := func(reverse bool) {
		f.cmpImm(X11, packetElements, false)
		scalar := f.a.Bcond(condB)
		loop := f.a.Len()
		if reverse {
			f.a.SubImm64(X2, X2, packetBytes)
			f.a.SubImm64(X3, X3, packetBytes)
		}
		f.a.LdpQ(left, right, X3, 0)
		f.a.StpQ(left, right, X2, 0)
		if !reverse {
			f.a.AddImm64(X2, X2, packetBytes)
			f.a.AddImm64(X3, X3, packetBytes)
		}
		f.a.SubImm32(X11, X11, packetElements)
		f.cmpImm(X11, packetElements, false)
		f.patchBranch19(f.a.Bcond(condAE), loop)
		f.patchBranch19(scalar, f.a.Len())
	}
	move := func() {
		if size == 4 {
			f.ld32(X16, X3, 0)
			f.st32(X2, 0, X16)
		} else {
			f.ld64(X16, X3, 0)
			f.st64(X2, 0, X16)
		}
	}
	copyPackets(false)
	forwardEmpty := f.a.Cbz32(X11)
	loop := f.a.Len()
	move()
	f.a.AddImm64(X2, X2, size)
	f.a.AddImm64(X3, X3, size)
	f.a.SubImm32(X11, X11, 1)
	f.patchBranch19(f.a.Cbnz32(X11), loop)
	forwardDone := f.a.Branch()

	f.patchBranch19(backward, f.a.Len())
	f.a.AddShifted(X2, X2, X11, shift, false)
	f.a.AddShifted(X3, X3, X11, shift, false)
	copyPackets(true)
	backwardEmpty := f.a.Cbz32(X11)
	loop = f.a.Len()
	f.a.SubImm64(X2, X2, size)
	f.a.SubImm64(X3, X3, size)
	move()
	f.a.SubImm32(X11, X11, 1)
	f.patchBranch19(f.a.Cbnz32(X11), loop)

	f.patchBranch19(empty, f.a.Len())
	f.patchBranch19(forwardEmpty, f.a.Len())
	f.patchBranch19(backwardEmpty, f.a.Len())
	f.patchBranch26(forwardDone, f.a.Len())
	f.releaseF(right)
	f.releaseF(left)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-scalar-copy-native")
	return done
}

func (f *zT1Body) gcArrayFillReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	return shared.MatchGCArrayFillReduction(
		code,
		len(f.localType),
		func(idx uint32) bool { return f.localType[idx] == mtI64 },
		func(idx uint32) bool { return f.localType[idx] == mtI32 },
		f.stagedArraySubtype,
	)
}

// tryForwardGCArrayConstructorGet recognizes an immediately consumed uniform
// numeric array. Only effect-free constant or masked-local indexes are skipped;
// their unsigned upper bound must be below the known constructor length. The
// allocation remains observable, and only re-readable initializer values cross
// its helper/safepoint.
func (f *zT1Body) tryForwardGCArrayConstructorGet(r *wasm.Reader, typeIndex uint32, field wasm.FieldType) (storage, wasm.Reader, bool) {
	fail := func() (storage, wasm.Reader, bool) { return storage{}, wasm.Reader{}, false }
	if field.Storage().Packed() || field.Storage().Val().Kind() != wasm.ValNum {
		return fail()
	}
	length := f.s.back()
	if length == nil || length.elemKind() != ekValue || length.st.kind != stConst || length.st.typ != mtI32 {
		return fail()
	}
	n := uint32(length.st.cval)
	value := f.s.prev(length)
	if value == nil || value.elemKind() != ekValue {
		return fail()
	}
	forward := value.st
	switch forward.kind {
	case stConst:
	case stLocalRef, stLocalReg:
		if f.localDeadAtCallStore(int(forward.aux)) {
			return storage{}, wasm.Reader{}, false
		}
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return fail()
	}
	next, ok := matchGCBoundedArrayGet(r, typeIndex, n)
	if !ok {
		return fail()
	}
	return forward, next, true
}

func matchGCBoundedArrayGet(r *wasm.Reader, typeIndex, count uint32) (wasm.Reader, bool) {
	fail := func() (wasm.Reader, bool) { return wasm.Reader{}, false }
	next := *r
	op, err := next.Byte()
	if err != nil {
		return fail()
	}
	masked := op == 0x20
	if masked {
		if _, err = next.U32(); err != nil {
			return fail()
		}
		op, err = next.Byte()
		if err != nil {
			return fail()
		}
	}
	if op != 0x41 {
		return fail()
	}
	bound, err := next.I32()
	if err != nil || uint32(bound) >= count {
		return fail()
	}
	if masked {
		if op, err = next.Byte(); err != nil || op != 0x71 {
			return fail()
		}
	}
	if op, err = next.Byte(); err != nil || op != 0xfb {
		return fail()
	}
	sub, err := next.U32()
	if err != nil || sub != 11 {
		return fail()
	}
	access, err := next.U32()
	if err != nil || access != typeIndex {
		return fail()
	}
	return next, true
}

func (f *zT1Body) forwardArrayChargeSize(typeIndex uint32) uint32 {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess {
		return 0
	}
	size := layout.ElemLayout.Size
	if size != 4 && size != 8 {
		return 0
	}
	// The forwarding proof has already established a constant, positive length.
	length := uint32(f.s.back().st.cval)
	if length > 64 {
		return 0
	}
	return gc.Align8(gc.PayloadOffset + length*size)
}

// arrayLenShortcut reads a validator-proven arrayref from its canonical slot.
// The checked leaf cannot collect. Null, stale and malformed handles retain
// the original helper and its traps. GC hints already require an LR save and
// call-safe local homes for this function, including when the site is inlined.
func (f *zT1Body) arrayLenShortcut(argSlot int) int {
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.ld64(X16, SP, f.spillOff(argSlot))
	f.a.MovImm32(X11, int32(gc.HeaderSize))
	site := f.a.Bl()
	fallback := f.a.Cbnz64(X17)
	f.ld32(X16, X10, 8)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	f.patchBranch19(fallback, f.a.Len())
	// Prefix compaction moves the call and helper together. Keep their distance
	// so module finalization can retain the helper if the leaf is out of BL range.
	f.relocs = append(f.relocs, callReloc{at: f.compactCallRelocField(site), target: f.compactCallRelocField(f.a.Len() - site), gcObject: true})
	f.stats.peep("gc-array-len-native")
	return done
}

// gcArrayReduction proves the complete unsigned induction sum of immediately
// consumed uniform arrays. The masked index is in bounds, identities cannot
// escape, and allocation is the only remaining effect.
func (f *zT1Body) gcArrayReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, 0, false
		}
	}
	return shared.MatchGCArrayReduction(code, len(f.localType), f.stagedArraySubtype)
}

func (f *zT1Body) emitGCArrayReduction(typeIndex, length uint32) error {
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	f.sc.directPrepared, f.sc.directPreparedLight = false, false
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	count := f.materialize(f.popValue())
	f.cmpImm(count, 0, false)
	f.a.Csinc32(count, count, ZR, condNE)
	f.pushReg(count, mtI32)
	// Two raw slots: count and an exact pair of u32 type index / array length.
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: int64(uint64(typeIndex)<<32 | uint64(length))})
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok && gc.NativeDeadBatchSupported && layout.Type.Final && layout.PointerFree && layout.ElemLayout.DirectAccess && layout.ElemLayout.Size == 4 {
		f.nativeDeadArrayBatchBytes = gc.Align8(gc.PayloadOffset + length*4)
		if f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) {
			f.gcDeadBatchLayout = uint64(f.nativeDeadArrayBatchBytes) | uint64(8)<<32
		}
	}
	if err := f.callGCStructHelper(gcArrayReserveDeadBatch, []wasm.ValType{wasm.I32, wasm.I64}, nil); err != nil {
		return err
	}
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	result := f.materialize(f.popValue())
	f.a.MovReg32(result, result)
	previous := f.allocReg(maskOf(result))
	f.a.SubImm64(previous, result, 1)
	f.a.Mul64(result, result, previous)
	f.release(previous)
	f.a.LsrImm(result, result, 1, false)
	f.a.MovReg32(result, result)
	f.pushReg(result, mtI32)
	f.stats.peep("gc-array-induction-reduction")
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}

// emitNativeBranchCastTest uses the same compact handle checks and immutable
// canonical subtype intervals as AMD64's defined-type test. The original
// reference remains in its rooted stack slot; only the copied operand changes.
func (f *zT1Body) emitNativeBranchCastTest(typeIndex uint32, nullable bool) {
	object := f.popValue()
	f.flush()
	ref := f.materialize(object)
	avoid := maskOf(ref, X16, X17)
	view := f.allocReg(avoid)
	avoid = avoid.union(maskOf(view))
	handle := f.allocReg(avoid)
	avoid = avoid.union(maskOf(handle))
	space := f.allocReg(avoid)
	avoid = avoid.union(maskOf(space))
	target := f.allocReg(avoid)
	avoid = avoid.union(maskOf(target))
	tmp := f.allocReg(avoid)
	var misses [4]int
	n := 0
	miss := func(cond Cond) { misses[n] = f.a.Bcond(cond); n++ }

	// Foreign anyrefs cannot satisfy a defined collector type.
	f.a.LsrImm(tmp, ref, 32, false)
	f.cmpImm(tmp, 0, true)
	miss(condNE)
	nonNull := f.a.Cbnz32(ref)
	if nullable {
		f.a.MovImm32(ref, 1)
	}
	nullDone := f.a.Branch()
	f.patchBranch19(nonNull, f.a.Len())
	f.a.TstImm64(ref, 1)
	miss(condNE) // i31 is not a struct or array

	f.ld64(view, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	f.ld64(target, view, gc.NativeInstanceViewLocalTypesOffset)
	if typeIndex <= 4095 {
		f.ld32(target, target, int32(typeIndex*4))
	} else {
		f.a.MovImm64(tmp, uint64(typeIndex)*4)
		f.a.Add64(target, target, tmp)
		f.ld32(target, target, 0)
	}
	f.ld64(view, view, gc.NativeInstanceViewCollectorOffset)
	f.a.LsrImm(ref, ref, 1, true)
	f.ld32(tmp, view, gc.NativeViewHandleCountOffset)
	f.cmpRR(ref, tmp, false)
	f.trapIf(condAE, trapCastFailure)
	f.ld64(handle, view, gc.NativeViewHandlesOffset)
	f.a.AddShifted(handle, handle, ref, 4, false)
	f.ld32(space, handle, gc.NativeHandleMetadataOffset)
	f.a.LsrImm(space, space, 16, true)
	f.a.AndImm32(space, space, 255)
	f.trapIfZero(space, false, true, trapCastFailure)
	f.cmpImm(space, gc.NativeSpaceCount-1, false)
	f.trapIf(condA, trapCastFailure)
	f.a.AddShifted(space, view, space, 4, false)
	f.a.AddImm64(space, space, gc.NativeViewSpacesOffset)
	f.ld32(tmp, space, gc.NativeSpaceBytesOffset)
	f.ld64(space, space, gc.NativeSpaceBaseOffset)
	f.ld32(ref, handle, gc.NativeHandleOffsetOffset)
	f.cmpRR(ref, tmp, false)
	f.trapIf(condA, trapCastFailure)
	f.a.Sub32(tmp, tmp, ref)
	f.ld32(handle, handle, gc.NativeHandleSizeOffset)
	f.cmpRR(handle, tmp, false)
	f.trapIf(condA, trapCastFailure)
	f.cmpImm(handle, gc.HeaderSize, false)
	f.trapIf(condB, trapCastFailure)
	f.a.Add64(space, space, ref)
	f.ld32(ref, space, 0) // actual canonical type ID

	// required.pre <= actual.pre && actual.post <= required.post.
	f.ld32(tmp, view, gc.NativeViewSubtypeIntervalCountOffset)
	f.cmpRR(ref, tmp, false)
	f.trapIf(condAE, trapCastFailure)
	f.cmpRR(target, tmp, false)
	f.trapIf(condAE, trapCastFailure)
	f.ld64(view, view, gc.NativeViewSubtypeIntervalsOffset)
	f.trapIfZero(view, true, true, trapCastFailure)
	f.a.AddShifted(handle, view, ref, 3, false)
	f.ld64(handle, handle, 0)
	f.a.AddShifted(target, view, target, 3, false)
	f.ld64(target, target, 0)
	f.a.LsrImm(ref, handle, 32, false)
	f.a.LsrImm(tmp, target, 32, false)
	f.cmpRR(ref, tmp, false)
	miss(condB)
	f.cmpRR(handle, target, false)
	miss(condA)
	f.a.MovImm32(ref, 1)
	done := f.a.Branch()
	for _, site := range misses[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.a.MovImm32(ref, 0)
	f.patchBranch26(nullDone, f.a.Len())
	f.patchBranch26(done, f.a.Len())
	for _, reg := range [...]Reg{view, handle, space, target, tmp} {
		f.release(reg)
	}
	f.pushReg(ref, mtI32)
}

// tryForwardGCConstructorGet recognizes an adjacent cast and scalar field read
// from a freshly allocated struct. It returns only constants and direct local
// reads, which can be read again after the allocation helper without retaining
// a register or compiler object snapshot across the call.
func (f *zT1Body) tryForwardGCConstructorGet(r *wasm.Reader, sourceType uint32, source wasm.SubType) (storage, wasm.Reader, bool) {
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return storage{}, wasm.Reader{}, false
	}
	sub, err := next.U32()
	if err != nil {
		return storage{}, wasm.Reader{}, false
	}
	target, exact := int64(sourceType), false
	get := sub
	if sub == 22 || sub == 23 {
		target, exact, err = readRefHeapTypeImmediate(&next)
		if err != nil || target < 0 {
			return storage{}, wasm.Reader{}, false
		}
		if op, err = next.Byte(); err != nil || op != 0xfb {
			return storage{}, wasm.Reader{}, false
		}
		get, err = next.U32()
	}
	if err != nil || get != 2 {
		return storage{}, wasm.Reader{}, false
	}
	accessType, err := next.U32()
	if err != nil {
		return storage{}, wasm.Reader{}, false
	}
	fieldIndex, err := next.U32()
	if err != nil || int(fieldIndex) >= len(source.Comp.Fields) {
		return storage{}, wasm.Reader{}, false
	}
	field, ok := f.stagedStructField(accessType, fieldIndex)
	if !ok || field.Storage().Packed() {
		return storage{}, wasm.Reader{}, false
	}
	scalar := field.Storage().Val().Kind() == wasm.ValNum
	if !scalar {
		return storage{}, wasm.Reader{}, false
	}
	fieldN := len(source.Comp.Fields)
	if fieldN > f.depth() {
		return storage{}, wasm.Reader{}, false
	}
	value := f.s.back()
	for i := fieldN - 1; i > int(fieldIndex); i-- {
		value = f.s.prev(f.s.baseOfValentBlock(value))
	}
	if value.elemKind() != ekValue {
		return storage{}, wasm.Reader{}, false
	}
	forward := value.st
	switch forward.kind {
	case stConst:
	case stLocalRef, stLocalReg:
		if f.localDeadAtCallStore(int(forward.aux)) {
			return storage{}, wasm.Reader{}, false
		}
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return storage{}, wasm.Reader{}, false
	}
	if exact {
		if uint32(target) != sourceType {
			return storage{}, wasm.Reader{}, false
		}
	} else {
		if !f.constructorSubtypeProof(sourceType, uint32(target)) {
			return storage{}, wasm.Reader{}, false
		}
	}
	if !f.constructorSubtypeProof(sourceType, accessType) {
		return storage{}, wasm.Reader{}, false
	}
	return forward, next, true
}

func (f *zT1Body) localDeadAtCallStore(x int) bool {
	if x < 0 || x >= len(f.locals) {
		return false
	}
	if pos, ok := f.deadCallLocalPosition(); ok && x < len(f.intervalLast) {
		if f.intervalLast[x] == 0 || f.intervalLast[x] <= pos {
			return true
		}
	}
	if f.v6IsLocalDeadAtCurPC(x) {
		return true
	}
	return x < 64 && f.gcCallDeadRefMask&(1<<uint(x)) != 0
}

func (f *zT1Body) constructorSubtypeProof(source, target uint32) bool {
	actual := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: source}), false)
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: target}), false)
	return f.m.ReferenceTypeSubtype(actual, required)
}

func (f *zT1Body) pushForwardedStorage(st storage) {
	if st.kind == stLocalRef {
		x := int(st.aux)
		if f.localConstZero(x) {
			if reg, _, ok := f.pinReg(x); ok {
				f.recoverLocal(x)
				f.pushValue(storage{kind: stLocalReg, typ: st.typ, reg: reg, aux: st.aux})
				return
			}
			f.pushValue(zeroStorage(st.typ))
			return
		}
		if reg, _, ok := f.pinReg(x); ok {
			f.recoverLocal(x)
			f.pushValue(storage{kind: stLocalReg, typ: st.typ, reg: reg, aux: st.aux})
			return
		}
	}
	f.pushValue(st)
}

// deadStructShortcut charges the complete object size for a constructor whose
// only consumer is a forwarded scalar read. Caller homes and initializer values
// have already been published. It uses only the host transition's scratch bank.
func (f *zT1Body) deadStructShortcut(typeIndex uint32) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.NativeAlloc || !layout.PointerFree || layout.ObjectSize > 4095 {
		return -1
	}
	return f.deadObjectShortcut(layout.ObjectSize, max(layout.Align, 8))
}

// deadStructBatchShortcut charges a proven-dead batch only when the complete
// charge fits before the next collection boundary. The slow helper retains
// stress, failure injection, OOM, and collection behavior.
func (f *zT1Body) deadStructBatchShortcut(typeIndex uint32, countSlot int) int {
	if !gc.NativeDeadBatchSupported {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.NativeAlloc || !layout.PointerFree || layout.ObjectSize > 4095 {
		return -1
	}
	return f.deadObjectCountShortcut(layout.ObjectSize, max(layout.Align, 8), countSlot)
}

// deadObjectShortcut retains the allocation's byte charge and counters even
// when a proven scalar consumer makes its identity and payload unobservable.
func (f *zT1Body) deadObjectShortcut(size, align uint32) int {
	return f.deadObjectCountShortcut(size, align, -1)
}

func (f *zT1Body) deadObjectCountShortcut(size, align uint32, countSlot int) int {
	if align > 4096 {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	cold(f.a.Cbz64(X9))
	f.ld64(X9, X9, gc.NativeInstanceViewCollectorOffset)
	cold(f.a.Cbz64(X9))
	f.ld32(X16, X9, gc.NativeViewNurseryObjectMaxBytesOffset)
	f.cmpImm(X16, size, false)
	cold(f.a.Bcond(condBE))
	f.ld64(X10, X9, gc.NativeViewStructAllocStateOffset)
	cold(f.a.Cbz64(X10))
	f.ld32(X16, X10, gc.NativeStructAllocCountOffset)
	cold(f.a.Cbz32(X16))
	f.cmpImm(X16, gc.NativeStructAllocHandleCapacity, false)
	cold(f.a.Bcond(condA))
	if countSlot >= 0 {
		// Array reservations may contain unused space. Let the helper cancel
		// those before charging a batch, preserving collection boundaries.
		f.ld32(X17, X10, gc.NativeStructAllocChunkEndOffset)
		cold(f.a.Cbnz32(X17))
	}
	f.ld64(X10, X9, gc.NativeViewNurseryBumpOffset)
	cold(f.a.Cbz64(X10))
	if countSlot >= 0 {
		f.ld32(X16, X10, 0)
		f.a.AddImm64(X16, X16, align-1)
		f.a.AndImm64(X16, X16, ^uint64(align-1))
		f.ld32(X11, SP, f.spillOff(countSlot))
		cold(f.a.Cbz32(X11))
		f.a.SubImm64(X11, X11, 1)
		stride := (size + align - 1) & ^(align - 1)
		f.a.MovImm64(X17, uint64(stride))
		f.a.Mul64(X11, X11, X17)
		f.a.AddImm64(X11, X11, size)
		f.ld32(X17, X9, gc.NativeViewNurseryAllocBytesOffset)
		f.cmpRR(X16, X17, true)
		cold(f.a.Bcond(condA))
		f.a.Sub64(X17, X17, X16)
		f.cmpRR(X11, X17, true)
		cold(f.a.Bcond(condA))
		f.ld64(X9, X9, gc.NativeViewAllocationCountOffset)
		cold(f.a.Cbz64(X9))
		// Every guard precedes the first mutation, and the bounded charge
		// proves the final bump fits in its uint32 field.
		f.a.Add32(X16, X16, X11)
		f.st32(X10, 0, X16)
		f.ld32(X17, SP, f.spillOff(countSlot))
		f.ld64(X16, X9, 0)
		f.a.Add64(X16, X16, X17)
		f.st64(X9, 0, X16)
		f.a.MovReg64(X11, X9)
	} else {
		f.ld32(X16, X10, 0)
		f.a.AddImm32(X16, X16, align-1)
		f.a.AndImm32(X16, X16, ^(align - 1))
		f.ld32(X17, X9, gc.NativeViewNurseryAllocBytesOffset)
		f.cmpRR(X16, X17, false)
		cold(f.a.Bcond(condA))
		f.a.Sub32(X17, X17, X16)
		f.cmpImm(X17, size, false)
		cold(f.a.Bcond(condB))
		f.ld64(X11, X9, gc.NativeViewAllocationCountOffset)
		cold(f.a.Cbz64(X11))
		// No state changes precede the final fallback check.
		f.a.AddImm32(X16, X16, size)
		f.st32(X10, 0, X16)
		f.ld64(X16, X11, 0)
		f.a.AddImm64(X16, X16, 1)
		f.st64(X11, 0, X16)
	}
	// Count is nonzero only for an active reservation. Its publication
	// normalized this counter's cycle; every collection cancels the reservation.
	f.ld32(X16, X11, gc.NativeAllocationDeadObjectsOffset)
	if countSlot >= 0 {
		f.a.Add32(X16, X16, X17)
	} else {
		f.a.AddImm32(X16, X16, 1)
	}
	f.st32(X11, gc.NativeAllocationDeadObjectsOffset, X16)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, ZR)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	if countSlot >= 0 {
		f.stats.peep("gc-native-batch-charge")
	} else {
		f.stats.peep("gc-constructor-native-charge")
	}
	return done
}

func (f *zT1Body) tryFuseI31RoundTrip(r *wasm.Reader) bool {
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	get, err := next.U32()
	if err != nil || (get != 29 && get != 30) {
		return false
	}
	// The tagged intermediate never escapes, so it cannot be null. Keep
	// earlier input traps in order before extracting the low 31 integer bits.
	f.materializePendingTraps()
	value := f.materialize(f.popValue())
	if get == 29 {
		f.a.LslImm(value, value, 1, true)
		f.a.AsrImm(value, value, 1, true)
	} else {
		f.a.AndImm32(value, value, 0x7fffffff)
	}
	f.pushReg(value, mtI32)
	*r = next
	f.stats.peep("i31-roundtrip")
	return true
}

func (f *zT1Body) emitGCI31Reduction() error {
	// Publish after ordinary call-graph finalization, which conservatively sees
	// the original loop. This pure reduction needs no GC helper or extra entry ABI.
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	f.gcI31Induction = f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry)
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	n := f.materialize(f.popValue())
	f.a.MovReg32(n, n)
	correction := f.allocReg(maskOf(n))
	f.a.LslImm(correction, n, 31, true)
	f.a.And32(correction, correction, n)
	previous := f.allocReg(maskOf(n) | maskOf(correction))
	f.a.SubImm64(previous, n, 1)
	f.a.Mul64(n, n, previous)
	f.release(previous)
	f.a.LsrImm(n, n, 1, false)
	// Truncating i to 31 bits subtracts 2^31 once per term in the second
	// period. Modulo 2^32 only the parity matters: flip bit31 iff n has both
	// bit31 and bit0 set. The do-while's n=0 case also returns zero.
	f.a.Eor32(n, n, correction)
	f.release(correction)
	f.pushReg(n, mtI32)
	f.stats.peep("gc-i31-induction-reduction")
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}

func (f *zT1Body) gcTypeLayout(typeIndex uint32, kind wasm.CompTypeKind) (codegen.GCTypeLayout, bool) {
	if int(typeIndex) >= len(f.gcTypeLayouts) {
		return codegen.GCTypeLayout{}, false
	}
	layout := f.gcTypeLayouts[typeIndex]
	return layout, layout.Type != nil && layout.Type.Comp.Kind == kind
}

func (f *zT1Body) stagedStructType(typeIndex uint32) (wasm.SubType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		return *layout.Type, true
	}
	return stagedStructType(f.m, typeIndex)
}

func (f *zT1Body) stagedStructField(typeIndex, fieldIndex uint32) (wasm.FieldType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if int(fieldIndex) >= len(layout.Type.Comp.Fields) {
			return wasm.FieldType{}, false
		}
		return layout.Type.Comp.Fields[fieldIndex], true
	}
	return stagedStructField(f.m, typeIndex, fieldIndex)
}

func (f *zT1Body) stagedArraySubtype(typeIndex uint32) (wasm.SubType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		return *layout.Type, true
	}
	return stagedArraySubtype(f.m, typeIndex)
}

func (f *zT1Body) stagedArrayType(typeIndex uint32) (wasm.FieldType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		return layout.Type.Comp.Array, true
	}
	return stagedArrayType(f.m, typeIndex)
}

// patchGCObjectCall keeps the original helper path when a large module places
// its shared leaf outside BL range. The local fallback skips the status check
// and native load; it does not set LR or require an extra instruction at a site.
func patchGCObjectCall(a *a64.Asm, site, stub int, helperDelta uint32) bool {
	if a.PatchBranch26(site, stub) {
		return true
	}
	if helperDelta == 0 || helperDelta%4 != 0 || site < 0 || site > len(a.B)-4 || uint64(helperDelta) > uint64(len(a.B)-site-4) {
		return false
	}
	binary.LittleEndian.PutUint32(a.B[site:], 0x14000000) // B, preserving the saved caller LR
	return a.PatchBranch26(site, site+int(helperDelta))
}

// emitGCObjectStub appends the module's checked-object leaf. Its internal ABI
// takes a full compact reference in X16 and a required byte extent in W11
// (at least HeaderSize).
// It returns X10=object and X17=0 on success, X17=1 on failure, and clobbers
// X9, X10, X16, X17 and flags. X11 and all other registers are preserved.
// The caller must already have homed caller-saved pins and saved LR. There is
// no call or safepoint here. The validator proves the operand's array kind;
// these checks prove physical access safety, without a dynamic type lookup.
func emitGCObjectStub(code []byte) []byte {
	a := a64.Asm{B: code}
	var fallback [11]int
	n := 0
	cold := func(site int) { fallback[n] = site; n++ }
	cold(a.Cbz64(X16))
	a.LsrImm(X17, X16, 32, false)
	cold(a.Cbnz64(X17))
	a.TstImm64(X16, 1)
	cold(a.Bcond(condNE))
	a.LsrImm(X16, X16, 1, true)
	a.SubImm64(X9, linMemReg, abi.GCNativeViewPtrOffset)
	a.Load64(X9, X9, 0)
	a.Load64(X9, X9, gc.NativeInstanceViewCollectorOffset)
	a.Load32(X17, X9, gc.NativeViewHandleCountOffset)
	a.CmpReg32(X16, X17)
	cold(a.Bcond(condAE))
	a.Load64(X10, X9, gc.NativeViewHandlesOffset)
	a.AddShifted(X10, X10, X16, 4, false)
	a.Load32(X17, X10, gc.NativeHandleMetadataOffset)
	a.LsrImm(X17, X17, 16, true)
	a.AndImm32(X17, X17, 255)
	cold(a.Cbz32(X17))
	a.CmpImm32(X17, gc.NativeSpaceCount-1)
	cold(a.Bcond(condA))
	a.AddImm64(X9, X9, gc.NativeViewSpacesOffset)
	a.AddShifted(X9, X9, X17, 4, false)
	a.Load32(X17, X9, gc.NativeSpaceBytesOffset)
	a.Load32(X16, X10, gc.NativeHandleOffsetOffset)
	a.CmpReg32(X16, X17)
	cold(a.Bcond(condA))
	a.Sub32(X17, X17, X16)
	a.Load32(X16, X10, gc.NativeHandleSizeOffset)
	a.CmpReg32(X16, X17)
	cold(a.Bcond(condA))
	a.CmpReg32(X16, X11)
	cold(a.Bcond(condB))
	a.MovReg32(X17, X16)
	a.Load32(X16, X10, gc.NativeHandleOffsetOffset)
	a.Load64(X9, X9, gc.NativeSpaceBaseOffset)
	a.Add64(X10, X9, X16)
	a.Load32(X16, X10, 4)
	a.CmpReg32(X16, X17)
	cold(a.Bcond(condA))
	a.CmpReg32(X16, X11)
	cold(a.Bcond(condB))
	a.MovImm32(X17, 0)
	a.Ret()
	for _, site := range fallback[:n] {
		// All branches span this fixed, bounded leaf (less than 256 bytes).
		if !a.PatchBranch19(site, a.Len()) {
			panic("arm64: checked-object leaf exceeds conditional branch range")
		}
	}
	a.MovImm32(X17, 1)
	a.Ret()
	return a.B
}

// emitNullI31Reference handles only null and compact i31 words. Objects retain
// the helper's handle validation; high-bit words retain foreign-owner checks.
// Only successful casts bypass Go, so failures need no extra native trap stub.
func (f *zT1Body) emitNullI31Reference(sub uint32, heap int64) error {
	// Both edges need the same stack and pin homes before a conditional call.
	f.flush()
	f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	f.storePinnedGlobals(false)
	slot := f.s.back().st.slotIndex()
	ref := f.allocReg(0)
	tag := f.allocReg(maskOf(ref))
	f.ld64(ref, SP, f.spillOff(slot))
	foreign := -1
	var object int
	if heap == -15 && sub == 23 { // only null can pass a nullable none cast
		object = f.zeroBranch(ref, true, false)
	} else {
		f.a.LsrImm(tag, ref, 32, false)
		foreign = f.zeroBranch(tag, true, false)
		f.a.AndImm32(tag, ref, 1)
		if sub == 22 { // only compact i31 can pass the non-nullable cast
			object = f.zeroBranch(tag, false, true)
		} else {
			i31 := f.zeroBranch(tag, false, false)
			object = f.zeroBranch(ref, true, false)
			f.patchBranch19(i31, f.a.Len())
		}
	}
	if sub < 22 {
		if heap == -15 {
			f.a.MovImm32(tag, 0)
		}
		if sub == 21 {
			f.cmpImm(ref, 0, true)
			f.a.Cset32(ref, condE)
			f.a.Orr32(tag, tag, ref)
		}
		f.a.MovReg32(X0, tag)
	} else if ref != X0 {
		f.a.MovReg64(X0, ref)
	}
	done := f.a.Branch()
	f.release(tag)
	f.release(ref)
	if foreign >= 0 {
		f.patchBranch19(foreign, f.a.Len())
	}
	f.patchBranch19(object, f.a.Len())
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(sub & 1)})
	f.pushValue(storage{kind: stConst, typ: mtI32})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	helper, result := gcStructRefTest, wasm.I32
	if sub >= 22 {
		helper, result = gcStructRefCast, anyref
	}
	if err := f.callGCStructHelper(helper, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
		return err
	}
	output := f.popValue()
	gcRoot := output.st.hasGCRoot()
	value := f.materialize(output)
	if value != X0 {
		if sub < 22 {
			f.a.MovReg32(X0, value)
		} else {
			f.a.MovReg64(X0, value)
		}
	}
	f.release(value)
	f.pushReg(X0, mtOf(result)).st.setGCRoot(gcRoot)
	f.patchBranch26(done, f.a.Len())
	f.stats.peep("gc-null-i31-ref")
	return nil
}

// emitGCScalarFill writes exactly count numeric elements, including unaligned
// subranges. Pair stores cover sixteen bytes; a scalar tail avoids overrun.
// The pointer and count are consumed. No vector registers or barriers are needed.
func (f *zT1Body) emitGCScalarFill(ptr, count, value Reg, size uint32) {
	if size == 4 {
		f.a.OrrShiftedReg(value, value, value, 0, 32, false)
	}
	group := uint32(16) / size
	f.cmpImm(count, group, false)
	tail := f.a.Bcond(condB)
	loop := f.a.Len()
	f.a.StpOffset(value, value, ptr, 0)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.SubImm32(count, count, group)
	f.cmpImm(count, group, false)
	again := f.a.Bcond(condAE)
	f.patchBranch19(again, loop)
	f.patchBranch19(tail, f.a.Len())
	empty := f.a.Cbz32(count)
	loop = f.a.Len()
	if size == 4 {
		f.st32(ptr, 0, value)
	} else {
		f.st64(ptr, 0, value)
	}
	f.a.AddImm64(ptr, ptr, size)
	f.a.SubImm32(count, count, 1)
	again = f.a.Cbnz32(count)
	f.patchBranch19(again, loop)
	f.patchBranch19(empty, f.a.Len())
}

// structScalarShortcut reads numeric and collector-reference fields of final
// structs. Reads need no write barrier. The existing Go helper handles nulls
// and unsupported layouts.
func (f *zT1Body) structScalarShortcut(typeIndex, fieldIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.Type.Final || uint64(fieldIndex) >= uint64(len(layout.FieldLayout)) {
		return -1
	}
	field := layout.FieldLayout[fieldIndex]
	if (!field.DirectAccess && !field.CollectorRef) || (field.Size != 4 && field.Size != 8) {
		return -1
	}
	fieldOff := uint64(gc.PayloadOffset) + uint64(field.Offset)
	if fieldOff%uint64(field.Size) != 0 || fieldOff/uint64(field.Size) > 0xfff {
		return -1
	}
	var fallback [8]int
	n := 0
	f.exactGCObject(typeIndex, argSlot, false, func(site int) {
		fallback[n] = site
		n++
	})
	offset := int32(fieldOff)
	if field.Size == 4 {
		f.ld32(X16, X10, offset)
	} else {
		f.ld64(X16, X10, offset)
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-struct-scalar-native")
	return done
}

// structAllocationShortcut publishes a small numeric struct using the same
// bounded reservation as scalar arrays. Reference fields keep the rooted
// allocator and its write barriers.
func (f *zT1Body) structAllocationShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.Type.Final || !layout.NativeAlloc || !layout.PointerFree ||
		len(layout.FieldLayout) > 8 || layout.Align > 8 {
		return -1
	}
	for _, field := range layout.FieldLayout {
		if !field.DirectAccess || (field.Size != 4 && field.Size != 8) {
			return -1
		}
	}
	f.a.MovImm32(X3, int32(layout.ObjectSize))
	done := f.emitNurseryAllocation(typeIndex, nil, func() {
		f.st32(X16, 8, ZR)
		flags := uint32(gc.FlagPointerFree | gc.FlagTypeFastValid | gc.FlagTypeStruct | gc.FlagTypeFinal)
		f.a.MovImm32(X17, int32(flags))
		f.st32(X16, 12, X17)
		for _, field := range layout.FieldLayout {
			offset := int32(gc.PayloadOffset + field.Offset)
			slot := f.spillOff(argSlot + int(field.Slot))
			if field.Size == 4 {
				f.ld32(X17, SP, slot)
				f.st32(X16, offset, X17)
			} else {
				f.ld64(X17, SP, slot)
				f.st64(X16, offset, X17)
			}
		}
	})
	f.stats.peep("gc-struct-allocation-native")
	return done
}

// gcStructReduction proves a complete, effect-free unsigned induction sum whose
// per-iteration scalar comes from an immediately consumed fresh struct. Only
// allocation remains observable. The narrow whole-function proof excludes
// escaping identities, changed roots, interrupts, traps and intermediate stores.
func (f *zT1Body) gcStructReduction(code []byte) (uint32, bool) {
	if !f.gcStructHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, false
		}
	}
	return shared.MatchGCStructReduction(code, len(f.localType), f.stagedStructType, f.constructorSubtypeProof)
}

func (f *zT1Body) emitGCStructReduction(typeIndex uint32) error {
	// Also cap the wrapper's local initialization work, independent of the
	// reduction's constant-size native body. Allocation work runs in Go.
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	// The bound admits only the checked Go-helper loop. It must never combine
	// with a register-entry capability in low-level compilation without GC layouts.
	f.sc.directPrepared = false
	f.sc.directPreparedLight = false
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) && ok && layout.NativeAlloc && layout.PointerFree && layout.ObjectSize <= 4095 {
		f.gcDeadBatchLayout = uint64(layout.ObjectSize) | uint64(max(layout.Align, 8))<<32
	}

	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	count := f.materialize(f.popValue())
	f.cmpImm(count, 0, false)
	f.a.Csinc32(count, count, ZR, condNE) // this do-while executes once for n=0
	f.pushReg(count, mtI32)
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.nativeDeadStructBatchType = typeIndex + 1
	if err := f.callGCStructHelper(gcStructReserveDeadBatch, []wasm.ValType{wasm.I32, wasm.I32}, nil); err != nil {
		return err
	}
	// Sum 0..n-1 modulo 2^32. Unsigned 64-bit multiplication is exact for the
	// full i32 input domain; n=0 also produces zero after the wrapping subtract.
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	result := f.materialize(f.popValue())
	f.a.MovReg32(result, result)
	previous := f.allocReg(maskOf(result))
	f.a.SubImm64(previous, result, 1)
	f.a.Mul64(result, result, previous)
	f.release(previous)
	f.a.LsrImm(result, result, 1, false)
	f.a.MovReg32(result, result)
	f.pushReg(result, mtI32)
	f.stats.peep("gc-struct-induction-reduction")
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}

func (f *zT1Body) recordGCOpcodeBytes(sub uint32, n int) {
	if n <= 0 || !diagnosticsEnabled || f.stats == nil {
		return
	}
	f.stats.GCCodeBytes.RecordOpcodeBytes(sub, n, true, false)
}
