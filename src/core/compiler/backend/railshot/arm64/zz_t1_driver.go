// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"errors"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
	"sync/atomic"
	"unsafe"
)

// body walks the function's expression bytecode once, driving the operand stack:
// leaves (const, local.get) push lazily, binary ops push deferred nodes, and
// sinks (local.set, drop, return) condense. This is the port of WARP's
// Frontend.cpp parseCodeSection opcode switch. Phase 0 covers the integer const/
// local/ALU subset needed to prove the pipeline end-to-end.
func (f *zT1Body) body(code []byte) error {
	// Check necessary shape/helper conditions before entering cold recognizers.
	if len(code) >= 2 && code[0] == 0x03 && code[1] == 0x40 {
		if plan, ok := f.planAffineSum(code[2:]); ok {
			return f.emitAffineSum(plan, false)
		}
		if buildfeatures.GC != 0 && f.gcI31Reduction(code) {
			return f.emitGCI31Reduction()
		}
	}
	if len(code) >= 2 && code[0] == 0x20 && code[1] == 0 {
		if plan, ok := f.planAffineTailSum(code); ok {
			return f.emitAffineSum(plan, true)
		}
	}
	if buildfeatures.GC != 0 && f.gcStructHelpers {
		if typeIndex, ok := f.gcStructReduction(code); ok {
			return f.emitGCStructReduction(typeIndex)
		}
	}
	if buildfeatures.GC != 0 && f.gcArrayHelpers {
		if typeIndex, length, ok := f.gcArrayReduction(code); ok {
			return f.emitGCArrayReduction(typeIndex, length)
		}
		if typeIndex, length, ok := f.gcArrayFillReduction(code); ok {
			return f.emitGCArrayReduction(typeIndex, length)
		}
	}
	sc := f.scratchState()
	sc.bodyReader = wasm.ReaderFrom(code)
	return f.bodyLoop(&sc.bodyReader, 0)
}

// bodyLoop drives the opcode switch until the control stack shrinks to minCtrl.
// The function body runs with minCtrl=0 (until the function frame's end). An
// inlined callee with control flow runs with minCtrl = the depth just below its
// synthetic frame, so its terminating `end` (which pops that frame) ends the loop
// and returns control to the caller's body.
func (f *zT1Body) bodyLoop(r *wasm.Reader, minCtrl int) error {
	// Each recursive inline reader keeps its own position in the sorted hints.
	remainingHints := f.branchHints
	for len(f.ctrl) > minCtrl {
		if minCtrl == 0 && f.s != nil && f.s.rewindPending {
			f.rewindOperandsAtBoundary()
		}
		if f.selectGroupEnd != 0 {
			f.wideReciprocalEnd = 0
			f.finishSelectGroup(r.Offset())
		}
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return err
		}
		if op != 0x21 {
			f.v6PendingArrLen = 0
		}
		f.branchHintUnlikely = false
		if op == 0x0d {
			off := f.branchHintLocalDecl + uint32(r.Offset()-1)
			for len(remainingHints) > 0 && remainingHints[0].Offset < off {
				remainingHints = remainingHints[1:]
			}
			if len(remainingHints) > 0 && remainingHints[0].Offset == off {
				f.branchHintUnlikely = !remainingHints[0].Likely
			}
		}
		var previous profileOrigin
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			previous = f.enterProfileInstruction()
		}

		frameForwardSafe := frameForwardOpcode(op)
		f.wideReciprocalActive = frameForwardSafe && op != 0x20
		if !frameForwardSafe {
			// An if consumes a condition already captured before the control
			// boundary. Let that condition use the native-word forwarding proof;
			// the proof is still cleared after lowering this opcode. Any emitted
			// branch, call, frame store, or carrier write invalidates it first.
			keepForConsumer := op == 0x04 || op == 0x0f || (op == 0x0b && len(f.ctrl) == 1)
			if !keepForConsumer {
				f.clearFrameForward()
				f.clearMemLoadCache()
				f.fpFrameForwardEnd = 0
			}
			f.frameForwardLocalLive = false
			f.wideReciprocalEnd = 0
		}
		if !f.coldLarge {
			f.prepareStoreForward(op)
		}
		if (op <= 0x15 && op != 0x04) || op == 0x1f {
			f.v6StructBaseLocal = 0
			f.v6LastRefTestX15 = false
		}
		switch op {
		case 0x00: // unreachable
			if !f.unreachable {
				// Preserve Wasm evaluation order: deferred operations preceding
				// unreachable may trap first (for example integer div/rem).
				f.flush()
				f.trapAlways(trapUnreachable)
				f.unreachable = true
			}
		case 0x01: // nop
		case 0x02, 0x03, 0x04: // block / loop / if
			err = f.opBlock(r, op)
		case 0x1f: // try_table
			if buildfeatures.ExceptionHandling != 0 {
				err = f.opTryTable(r)
			} else {
				err = fmt.Errorf("arm64: try_table is disabled in this build")
			}
		case 0x05: // else
			err = f.opElse()
		case 0x0b: // end
			err = f.opEnd(r)
		case 0x0c, 0x0d: // br / br_if
			err = f.opBr(r, op == 0x0d)
		case 0x0e: // br_table
			err = f.opBrTable(r)
		case 0x0f: // return
			err = f.opReturn()
		default:
			if f.unreachable {
				err = f.classifier.SkipImmediate(r, op)
			} else {
				err = f.emitPlainStep(r, op, true)
			}
		}
		f.wideReciprocalActive = false
		if !frameForwardSafe {
			f.clearFrameForward()
			f.clearMemLoadCache()
			f.fpFrameForwardEnd, f.wideReciprocalEnd = 0, 0
		}
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.switchProfileOrigin(previous)
		}

		if err != nil {
			return err
		}
		if !f.coldLarge && !f.usesCalls && (op == 0x1b || op == 0x22) {
			f.beginSelectGroup(r)
		}
	}
	if f.representationLimit != functionRepresentationOK {
		return f.representationError()
	}
	return nil
}

func (f *zT1Body) emitIntegerValue(operation shared.IntOp, wide bool) {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	if operation == shared.IntEqz || operation >= shared.IntClz && operation <= shared.IntPopcnt {
		f.pushUnOp(wOp(operation), typ)
	} else {
		f.pushBinOp(wOp(operation), typ)
	}
}

// A run of pure, immediate-free integer instructions uses the original
// function bytes as its tape. Only the cursor advances. Each emitted value
// sees its distinct semantic position, and the first instruction that can
// change control or has effects remains with the general driver.
func (f *zT1Body) completeIntegerRun(r *wasm.Reader) {
	if profileEnabled || regallocCheckEnabled || f.selectGroupEnd != 0 ||
		f.streamingReduction || f.storeFwd.valid || f.unreachable {
		return
	}
	for {
		op, ok := r.Peek()
		if !ok {
			return
		}
		operation, wide := shared.DecodePureIntegerOpcode(op)
		if operation == shared.IntNone {
			return
		}
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		_, _ = r.Byte()
		// Pure integer opcodes preserve the frame-forwarding region.
		f.wideReciprocalActive = true
		f.emitIntegerValue(operation, wide)
	}
}

func (f *zT1Body) emitPlainStep(r *wasm.Reader, op byte, allowRun bool) error {
	if op <= 0x15 || op == 0x1f {
		f.v6StructBaseLocal = 0
		f.v6LastRefTestX15 = false
	}
	switch op {
	case 0x08: // throw
		if buildfeatures.ExceptionHandling == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.opThrow(r)
	case 0x0a: // throw_ref
		if buildfeatures.ExceptionHandling == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.opThrowRef()
	case 0x10: // call
		f.localConstMask = 0
		return f.callOp(r)
	case 0x11: // call_indirect
		f.localConstMask = 0
		return f.callIndirect(r)
	case 0x12: // return_call
		if buildfeatures.TailCall == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.returnCall(r)
	case 0x13: // return_call_indirect
		if buildfeatures.TailCall == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.returnCallIndirect(r)
	case 0x14: // call_ref
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.localConstMask = 0
		return f.callRef(r)
	case 0x15: // return_call_ref
		if buildfeatures.TailCall == 0 || buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.returnCallRef(r)

	case 0x1a: // drop
		f.dropValue()
	case 0x1b: // select
		if !f.coldLarge {
			if next, ok := r.Peek(); ok && (next == 0x6b || next == 0x7d) {
				if done, err := f.trySelectSubtract(r); done || err != nil {
					return err
				}
			}
			if done, err := f.trySelectLocalSet(r); done || err != nil {
				f.localConstMask = 0
				return err
			}
		}
		f.emitSelect()
	case 0x1c: // select t (typed) — consume the declared result types
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		if err := wasm.SkipInstructionImmediate(r, op); err != nil {
			return err
		}
		if next, ok := r.Peek(); ok && (next == 0x6b || next == 0x7d) {
			if done, err := f.trySelectSubtract(r); done || err != nil {
				return err
			}
		}
		if done, err := f.trySelectLocalSet(r); done || err != nil {
			f.localConstMask = 0
			return err
		}
		f.emitSelect()

	case 0x41: // i32.const
		v, err := r.I32()
		if err != nil {
			return err
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(v)})
	case 0x42: // i64.const
		v, err := r.I64()
		if err != nil {
			return err
		}
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: v})

	case 0x20: // local.get
		x32, err := r.U32()
		if err != nil {
			return err
		}
		x := uint32(int(x32) + f.localBase) // localBase remaps an inlined callee's locals; 0 otherwise
		if !f.coldLarge && f.opt(optCountedLoopLatch) && !f.loopInterruptible() && (!f.usesCalls || f.inCallFreeLoop()) && len(f.ctrl) >= 2 && f.s.back() == nil {
			if done, err := f.tryCountedLoopLatch(r, int(x)); done || err != nil {
				return err
			}
		}
		var value *elem
		if uint(x) < 64 && f.localConstMask&(uint64(1)<<uint(x)) != 0 && f.sc != nil {
			value = f.pushValue(storage{kind: stConst, typ: f.localType[x], cval: int64(f.sc.localConstVal[x])})
			f.stats.peep("local-const-fwd")
		} else if f.localConstZero(int(x)) {
			if pr, _, ok := f.pinReg(int(x)); ok {
				f.recoverLocal(int(x)) // materialize the lazy zero into the pinned register
				value = f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: x})
			} else {
				value = f.pushValue(zeroStorage(f.localType[x]))
			}
		} else if pr, _, ok := f.pinReg(int(x)); ok {
			f.recoverLocal(int(x)) // reload lazily if it was spilled around a call
			value = f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: x})
		} else {
			value = f.pushValue(storage{kind: stLocalRef, typ: f.localType[x], aux: x})
		}
		value.st.setGCRoot(f.gcFrameLocal(int(x)))
		f.applyFactsForLocal(value, int(x))
	case 0x21, 0x22: // local.set / local.tee
		x, err := r.U32()
		if err != nil {
			return err
		}
		written := int(x) + f.localBase
		topHadNonNull := false
		if f.gcDisableLegacyHandleCast {
			if top := f.s.back(); top != nil && top.elemKind() == ekValue {
				topID := f.s.id(top)
				if f.v6NonNullStackID != nilNodeID && topID == f.v6NonNullStackID {
					topHadNonNull = true
				} else if (top.st.kind == stLocalReg || top.st.kind == stLocalRef) && f.v6IsLocalNonNull(int(top.st.aux)) {
					topHadNonNull = true
				}
			}
		}
		if written+1 == f.v6StructBaseLocal {
			f.v6StructBaseLocal = 0
		}
		if f.gcDisableLegacyHandleCast && written >= 0 && written < 64 {
			if f.v6IfGuardDepth != 0 && (written == f.v6IfGuardIdx || written == f.v6IfGuardBound) {
				f.v6IfGuardDepth = 0
			}
			for j := range f.v6ArrLenLocal {
				if f.v6ArrLenLocal[j] == int16(written)+1 {
					f.v6ArrLenLocal[j] = 0
				}
			}
			if op == 0x21 && f.v6PendingArrLen > 0 && len(f.ctrl) == 1 {
				f.v6ArrLenLocal[written] = f.v6PendingArrLen
			} else {
				f.v6ArrLenLocal[written] = 0
			}
			f.v6PendingArrLen = 0
			if len(f.ctrl) == 1 {
				if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst && int32(top.st.cval) >= 0 {
					f.v6NonNegMask |= 1 << uint(written)
				} else {
					f.v6NonNegMask &^= 1 << uint(written)
				}
			} else {
				f.v6NonNegMask &^= 1 << uint(written)
			}
		} else {
			f.v6PendingArrLen = 0
		}
		if written >= 0 && written < 64 {
			f.localWritten |= 1 << written
		}
		isConstSet := false
		var constSetVal int64
		if uint(written) < 64 && f.sc != nil && !f.gcFrameLocal(written) && uint(written) < uint(len(f.localType)) {
			if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
				if typ := f.localType[written]; top.st.typ == typ && (typ == mtI32 || typ == mtI64) {
					isConstSet = true
					constSetVal = top.st.cval
				}
			}
		}
		if op == 0x21 && !f.gcDisableLegacyHandleCast && len(f.intervalLast) == 0 && f.inlineDepth == 0 &&
			uint(written) < uint(len(f.localType)) && (f.localType[written] == mtI32 || f.localType[written] == mtF32 || f.localType[written] == mtF64) {
			look := *r
			if next, ok := look.Peek(); ok && next == 0x20 {
				_, _ = look.Byte()
				if got, err := look.U32(); err == nil && got == x {
					f.setLocal(r, written, true)
					if isConstSet {
						f.localConstMask |= uint64(1) << uint(written)
						f.sc.localConstVal[written] = uint64(constSetVal)
					}
					if err := r.JumpTo(look.Offset()); err != nil {
						return err
					}
					f.stats.peep("local-set-get-tee")
					break
				}
			}
		}
		if op == 0x22 {
			// Specialized tee rewrites bypass setLocal. Invalidate first; a failed
			// match falls through and installs the exact source fact below.
			f.setFactsForLocal(int(x)+f.localBase, 0)
			if next, ok := r.Peek(); ok && next == 0x0d {
				if done, err := f.tryTeeCompareBrIf(r, int(x)+f.localBase); done || err != nil {
					return err
				}
			}
		}
		f.setLocal(r, int(x)+f.localBase, op == 0x22) // localBase remaps an inlined callee's locals; 0 otherwise
		if isConstSet {
			f.localConstMask |= uint64(1) << uint(written)
			f.sc.localConstVal[written] = uint64(constSetVal)
		}
		if f.gcDisableLegacyHandleCast && topHadNonNull && written >= 0 && written < 64 {
			f.v6MarkLocalNullChecked(written)
		}
	case 0x23: // global.get
		return f.globalGet(r)
	case 0x24: // global.set
		return f.globalSet(r)
	case 0x25: // table.get
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.tableGet(r)
	case 0x26: // table.set
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.tableSet(r)

	// Integer comparisons and arithmetic share their decoded source semantics.
	case 0x45, 0x50, 0x67, 0x68, 0x69, 0x79, 0x7a, 0x7b:
		operation, wide := shared.DecodeIntegerOpcode(op)
		f.emitIntegerValue(operation, wide)
		if allowRun {
			f.completeIntegerRun(r)
		}
	case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x51, 0x52,
		0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x6a, 0x6b, 0x6c, 0x6d,
		0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x7c,
		0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88,
		0x89, 0x8a:
		v6CmpMatch := false
		if f.gcDisableLegacyHandleCast && (op == 0x48 || op == 0x49 || op == 0x4a || op == 0x4b) {
			rhs := f.s.back()
			if rhs != nil && rhs.prev != nilNodeID {
				lhs := f.s.node(rhs.prev)
				if lhs != nil && rhs.elemKind() == ekValue && lhs.elemKind() == ekValue &&
					(rhs.st.kind == stLocalRef || rhs.st.kind == stLocalReg) &&
					(lhs.st.kind == stLocalRef || lhs.st.kind == stLocalReg) &&
					rhs.st.aux < 64 && lhs.st.aux < 64 {
					if op == 0x48 || op == 0x49 { // lhs < rhs
						f.v6LastCmpIdx = int(lhs.st.aux)
						f.v6LastCmpBound = int(rhs.st.aux)
					} else { // lhs > rhs  =>  rhs < lhs
						f.v6LastCmpIdx = int(rhs.st.aux)
						f.v6LastCmpBound = int(lhs.st.aux)
					}
					v6CmpMatch = true
				}
			}
		}
		if op == 0x6d && f.opt(optBoundedQuotient) && f.tryBoundedSignedQuotient(r) {
			break
		}
		operation, wide := shared.DecodeIntegerOpcode(op)
		f.emitIntegerValue(operation, wide)
		if v6CmpMatch {
			if top := f.s.back(); top != nil {
				f.v6LastCmpDepth = int(f.s.id(top)) + 1
			}
		}
		if allowRun && (operation < shared.IntDivU || operation > shared.IntRemS) {
			f.completeIntegerRun(r)
		}

	case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33,
		0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
		return f.emitScalarMemory(r, op)

	// linear memory: size / grow
	case 0x3f:
		if err := f.memorySize(r); err != nil {
			return err
		}
	case 0x40:
		if err := f.memoryGrow(r); err != nil {
			return err
		}

	// width conversions / sign extensions
	case 0xa7: // i32.wrap_i64
		f.pushUnOp(opWrap, mtI32)
	case 0xac: // i64.extend_i32_s
		f.pushUnOp(opSExt32, mtI64)
	case 0xad: // i64.extend_i32_u
		f.pushUnOp(opZExt32, mtI64)
	case 0xc0: // i32.extend8_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt8, mtI32)
	case 0xc1: // i32.extend16_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt16, mtI32)
	case 0xc2: // i64.extend8_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt8, mtI64)
	case 0xc3: // i64.extend16_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt16, mtI64)
	case 0xc4: // i64.extend32_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt32, mtI64)

	// --- floating point ---
	case 0x43: // f32.const
		bits, err := r.LEU32()
		if err != nil {
			return err
		}
		f.fconst(uint64(bits), mtF32)
	case 0x44: // f64.const
		bits, err := r.LEU64()
		if err != nil {
			return err
		}
		f.fconst(bits, mtF64)

	case 0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66:
		f64 := op >= 0x61
		if f64 {
			op -= 6
		}
		f.fcmpNext(r, floatCompareOps[op-0x5b], f64)
	case 0x8b, 0x8c, 0x8d, 0x8e, 0x8f, 0x90, 0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98,
		0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f, 0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6:
		return f.emitFloatArithmetic(r, op)

	case 0xa8, 0xa9, 0xaa, 0xab, 0xae, 0xaf, 0xb0, 0xb1:
		dstWide := op >= 0xae
		if dstWide {
			op -= 6
		}
		kind := op - 0xa8
		f.f2iTrunc(dstWide, kind&2 != 0, kind&1 == 0)
	case 0xb2, 0xb3, 0xb4, 0xb5, 0xb7, 0xb8, 0xb9, 0xba:
		dstWide := op >= 0xb7
		if dstWide {
			op -= 5
		}
		kind := op - 0xb2
		if kind&1 == 0 {
			f.i2f(dstWide, kind&2 != 0)
		} else {
			if !dstWide || kind&2 != 0 || !f.tryFoldUnsignedSqrtSquare(r) && !f.tryExactUnsignedScale(r) {
				f.i2fU(r, dstWide, kind&2 != 0)
			}
		}
	case 0xb6:
		f.fdemote()
	case 0xbb:
		f.fpromote()
	case 0xbc, 0xbd:
		f.reinterpretFloatToInt(op == 0xbd)
	case 0xbe, 0xbf:
		f.reinterpretIntToFloat(op == 0xbf)

	case 0xd0: // ref.null
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.refNull(r)
	case 0xd1: // ref.is_null
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opEqz, mtI64)
	case 0xd2: // ref.func
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.refFunc(r)
	case 0xd3: // ref.eq
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.refEq()
	case 0xd4: // ref.as_non_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		f.refAsNonNull(r)
	case 0xd5: // br_on_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.brOnNull(r)
	case 0xd6: // br_on_non_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.brOnNonNull(r)
	case 0xfb: // GC
		if buildfeatures.GC == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFB(r)
	case 0xfc: // misc (multi-byte) opcodes
		if buildfeatures.BulkMemoryOperations|buildfeatures.ReferenceTypes|buildfeatures.NonTrappingFloatToIntConversion|buildfeatures.WideArithmetic == 0 {
			return fmt.Errorf("0xFC opcode family is disabled in this build")
		}
		return f.emitFC(r)
	case 0xfd: // SIMD
		if buildfeatures.SIMD == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFD(r)
	case 0xfe: // threads and atomics
		if buildfeatures.Threads == 0 {
			return fmt.Errorf("arm64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFE(r)

	default:
		return fmt.Errorf("arm64: unsupported opcode 0x%02x", op)
	}
	return nil
}

func (f *zT1Body) emitScalarMemory(r *wasm.Reader, op byte) error {
	encoding := scalarMemoryOps[op-0x28]
	wide := encoding&scalarMemWide != 0
	store := op >= 0x36
	if encoding&scalarMemFloat != 0 {
		if store {
			return f.fstore(r, wide)
		}
		return f.fload(r, wide)
	}
	size := int(encoding & scalarMemSize)
	if store {
		return f.memStore(r, size)
	}
	return f.memLoad(r, size, encoding&scalarMemSigned != 0, wide)
}

// trySelectLocalSet fuses an integer select immediately followed by local.set or
// local.tee into the pinned destination register. Select is otherwise an eager
// sink, so setLocal cannot pass its destination hint backward and the ordinary
// path emits a final result-to-local move. A tee leaves a borrowed reference to
// that destination on the operand stack. All three operands are realized before
// CSEL starts the destination's new lifetime, preserving local.get-at-read-time.
func (f *zT1Body) trySelectLocalSet(r *wasm.Reader) (bool, error) {
	save := r.Offset()
	op, ok := r.Peek()
	if !ok || (op != 0x21 && op != 0x22) {
		return false, nil
	}
	tee := op == 0x22
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	x32, err := r.U32()
	if err != nil {
		return false, err
	}
	x := int(x32) + f.localBase
	dest, isFloat, pinned := f.pinReg(x)
	if !pinned || x < 0 || x >= len(f.localType) || f.localType[x].isV128() {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}

	cond := f.s.back()
	if cond == nil {
		_ = r.JumpTo(save)
		return false, nil
	}
	b := f.s.prev(f.s.baseOfValentBlock(cond))
	if b == f.s.head {
		_ = r.JumpTo(save)
		return false, nil
	}
	a := f.s.prev(f.s.baseOfValentBlock(b))
	if a == f.s.head {
		_ = r.JumpTo(save)
		return false, nil
	}
	at, bt := rootMachineType(a), rootMachineType(b)
	if at.isV128() || bt.isV128() {
		_ = r.JumpTo(save)
		return false, nil
	}
	if isFloat {
		if !at.isFloat() && !bt.isFloat() {
			_ = r.JumpTo(save)
			return false, nil
		}
		// Preserve local.tee followed by local.get so tryFoldNewtonSqrt can match.
		if tee {
			if next, ok := r.Peek(); ok && next == 0x20 {
				_ = r.JumpTo(save)
				return false, nil
			}
		}
		f.invalidateLocalWriteFacts(x)
		f.setFactsForLocal(x, 0)
		f.realizeLocalRefs(x, f.s.baseOfValentBlock(a))
		f64 := f.localType[x] == mtF64
		if isFusableCondition(cond) {
			aKey := makeFloatSelectOperandKey(a)
			bKey := makeFloatSelectOperandKey(b)
			savedFPinned := f.fpinned
			aX, aOwned := f.operandRegF(a)
			f.fpinned = f.fpinned.add(aX)
			bX, bOwned := f.operandRegF(b)
			f.fpinned = f.fpinned.add(bX)
			var cc Cond
			invert := false
			cmpNode := cond
			if f.opt(optSTFlags) {
				for cmpNode.deferredOp() == opEqz && isFusableCompare(f.s.arg0(cmpNode)) {
					inner := f.s.arg0(cmpNode)
					f.erase(cmpNode)
					f.stats.peep("eqz-fold")
					cmpNode = inner
					invert = !invert
				}
			}
			if isFloatCompare(cmpNode.deferredOp()) {
				cc = f.emitFloatCompareFlagsWithKnown(cmpNode, aKey, aX, bKey, bX)
				f.erase(cmpNode)
				f.stats.peep("float-branch-fuse")
				if invert {
					cc = invertCond(cc)
				}
			} else {
				cc = f.condenseToFlags(cmpNode)
				if invert {
					cc = invertCond(cc)
				}
			}
			f.a.Fcsel(dest, aX, bX, cc, f64)
			f.fpinned = savedFPinned
			if aOwned {
				f.releaseF(aX)
			}
			if bOwned && (!aOwned || bX != aX) {
				f.releaseF(bX)
			}
			f.erase(b)
			f.erase(a)
		} else {
			condVal := f.popValue()
			condReg, condOwned := f.materializeRead(condVal)
			savedPinned := f.pinned
			f.pinned = f.pinned.add(condReg)
			bVal := f.popValue()
			aVal := f.popValue()
			savedFPinned := f.fpinned
			aX, aOwned := f.operandRegF(aVal)
			f.fpinned = f.fpinned.add(aX)
			bX, bOwned := f.operandRegF(bVal)
			f.fpinned = f.fpinned.add(bX)
			f.a.CmpImm32(condReg, 0)
			f.a.Fcsel(dest, bX, aX, condE, f64)
			f.fpinned = savedFPinned
			f.pinned = savedPinned
			if aOwned {
				f.releaseF(aX)
			}
			if bOwned && (!aOwned || bX != aX) {
				f.releaseF(bX)
			}
			if condOwned {
				f.release(condReg)
			}
		}
		f.markLocalDirty(x)
		if tee {
			f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: dest, aux: uint32(x)})
			f.stats.peep("select-float-local-tee-sink")
		}
		f.stats.peep("select-float-local-sink")
		return true, nil
	}
	if at.isFloat() || bt.isFloat() {
		_ = r.JumpTo(save)
		return false, nil
	}

	f.invalidateLocalWriteFacts(x)
	f.setFactsForLocal(x, 0)
	// Refs below the select still require x's old value; refs in its three
	// operand blocks are consumed before the final CSEL overwrites dest.
	f.realizeLocalRefs(x, f.s.baseOfValentBlock(a))
	w := at.is64() || bt.is64()
	if f.tryPureSelectSinkGuard(a, b, cond, x, dest, w) {
	} else if isFusableCondition(cond) {
		savedPinned := f.pinned
		constA, constB := storage{kind: stReg}, storage{kind: stReg}
		if f.opt(optSelectSourceRead) {
			if a.elemKind() == ekValue {
				constA = a.st
			}
			if b.elemKind() == ekValue {
				constB = b.st
			}
		}
		aReg, ownA := f.selectSinkRead(a)
		f.pinned = f.pinned.add(aReg)
		bReg, ownB := f.selectSinkRead(b)
		f.pinned = f.pinned.add(bReg)
		savedConsts := f.iconstN
		if f.opt(optSelectSourceRead) {
			f.selectSinkPublishConst(constA, aReg)
			f.selectSinkPublishConst(constB, bReg)
		}
		cc := f.condenseToFlags(cond)
		f.iconstN = savedConsts
		f.a.Csel(dest, bReg, aReg, invertCond(cc), w)
		if !ownA || !ownB {
			f.stats.peep("select-source-read")
		}
		f.pinned = savedPinned
		if ownA {
			f.release(aReg)
		}
		if ownB && (!ownA || bReg != aReg) {
			f.release(bReg)
		}
		f.erase(b)
		f.erase(a)
	} else if f.opt(optSelectLocalRead) {
		f.emitIntegerSelectLocalRead(a, b, cond, dest, f.localType[x].is64())
	} else {
		condVal := f.popValue()
		condReg := f.materialize(condVal)
		f.pinned = f.pinned.add(condReg)
		bVal := f.popValue()
		bReg := f.materialize(bVal)
		f.pinned = f.pinned.add(bReg)
		aVal := f.popValue()
		aReg := f.materialize(aVal)
		f.a.CmpImm32(condReg, 0)
		f.a.Csel(dest, bReg, aReg, condE, w)
		f.pinned = f.pinned.remove(condReg).remove(bReg)
		f.release(condReg)
		f.release(bReg)
		f.release(aReg)
	}
	f.markLocalDirty(x)
	if tee {
		result := f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: dest, aux: uint32(x)})
		result.st.setGCRoot(f.gcFrameLocal(x))
		f.stats.peep("select-local-tee-sink")
	}
	f.stats.peep("select-local-sink")
	return true, nil
}

// popValue removes the top valent block from the stack as a concrete value,
// condensing a deferred node first. The returned elem's storage is live.
func (f *zT1Body) popValue() *elem {
	e := f.s.back()
	id := f.s.id(e)
	if f.v6FreshNurseryStackID != nilNodeID && id == f.v6FreshNurseryStackID {
		f.v6FreshNurseryStackID = nilNodeID
	}
	if f.v6NonNullStackID != nilNodeID && id == f.v6NonNullStackID {
		f.v6NonNullStackID = nilNodeID
	}
	if f.v6LastRefTestLocal != 0 && id == f.v6LastRefTestNode {
		f.v6LastRefTestNode = nilNodeID
		f.v6LastRefTestLocal = 0
		f.v6LastRefTestX15 = false
	}
	if f.v6LastCmpDepth != 0 && f.v6LastCmpDepth == int(id)+1 {
		f.v6LastCmpDepth = 0
	}
	if e.isDeferred() {
		f.condense(e, regNone)
	}
	// A regional home is a lease, not a permanent local register. Once this
	// value leaves the operand stack, eviction can no longer see its borrowed
	// reference. Give detached values an owned register before removing them.
	// A detached deferred load keeps its address live until its consumer emits.
	if regallocCheckEnabled && e.st.kind == stMemRef {
		f.s.erase(e)
		return e
	}
	f.erase(e)
	return e
}

// setLocal stores the top-of-stack value into local x. For local.tee the value
// stays on the stack. Phase 0 keeps locals frame-resident (no register hint yet);
// register-resident locals (WARP's recoverLocalToReg) come with the fuller
// allocator.
// realizeLocalRefs forces any pending operand-stack references to local x into
// registers before x is overwritten, preserving wasm's semantics that a
// local.get reads the value at get-time (WARP recoverLocalToReg). A lazy
// stLocalRef is loaded; a deferred node whose subtree reads x is condensed.
func (f *zT1Body) realizeLocalRefs(x int, skipFrom *elem) {
	// skipFrom (non-nil) marks the base of the value-being-set's valent block for
	// an in-place self-update (`local.set $x (binop (local.get $x) …)`): refs to x
	// inside that block are consumed directly into x's register by condenseInto, so
	// realizing them here would force the wasteful copy-out + copy-back. Refs BELOW
	// it still need x's pre-set value and are realized.
	canSnapshot := !f.makesCalls && !f.moduleEH && len(f.customInstructions) == 0
	for e := f.s.next(f.s.head); e != f.s.head; {
		if e == skipFrom {
			break
		}
		next := f.s.next(e)
		if canSnapshot && e.elemKind() == ekValue && e.st.kind == stLocalReg && e.st.aux == uint32(x) && (e.st.typ == mtI32 || e.st.typ == mtI64) {
			if square := f.snapshotLocalSquare(e, x); square != nil {
				e = f.s.next(square)
				continue
			}
			if captured := f.snapshotLocalShiftedBinary(e, x); captured != nil {
				e = f.s.next(captured)
				continue
			}
		}
		switch {
		case e.elemKind() == ekValue && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux == uint32(x):
			f.materializeByType(e)
		case e.elemKind() == ekValue && e.st.kind == stMemRef && (e.st.memBorrow() == x || e.st.memAliasLocal() == x):
			// A deferred load derived from x must execute before x is overwritten.
			// memBorrow covers an in-place pinned address; memAliasLocal also covers
			// the owned zero-extension copy used for wasm i32 addresses.
			f.materializeByType(e)
		case e.elemKind() == ekDeferred && subtreeRefsLocal(f.s, e, x):
			f.condense(e, regNone)
		}
		e = next
	}
}

// subtreeRefsLocal reports whether the valent block rooted at e reads local x.
func subtreeRefsLocal(s *stack, e *elem, x int) bool {
	if e == nil {
		return false
	}
	if e.elemKind() == ekValue {
		return (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux == uint32(x)
	}
	if e.elemKind() == ekDeferred {
		return subtreeRefsLocal(s, s.arg0(e), x) || subtreeRefsLocal(s, s.arg1(e), x)
	}
	return false
}

func (f *zT1Body) setLocal(reader *wasm.Reader, x int, tee bool) {
	f.invalidateLocalWriteFacts(x)
	e := f.s.back()
	if e != nil && e.elemKind() == ekValue && e.st.typ == mtCustom {
		panic("custom value cannot be stored in a Wasm local")
	}
	if e != nil && e.isDeferred() {
		f.stats.addLocalSetDeferred()
	}
	// Capture the semantic result before condensing or moving it. Every assignment
	// replaces the current straight-line version of the local.
	assignedFacts := e.st.valueFacts()
	srcNonNull := f.gcDisableLegacyHandleCast && e != nil && e.elemKind() == ekValue &&
		(e.st.kind == stLocalRef || e.st.kind == stLocalReg) && f.v6IsLocalNonNull(int(e.st.aux))
	srcFreshNursery := f.gcDisableLegacyHandleCast && f.v6NodeIsFreshNursery(e)
	if f.privateInitializerN != 0 {
		f.rememberPrivateLocalConstant(x, reader)
	}
	f.setFactsForLocal(x, assignedFacts)
	if srcNonNull {
		f.v6MarkLocalNullChecked(x)
	}
	if srcFreshNursery {
		f.v6MarkLocalFreshNursery(x)
		f.v6MarkLocalNullChecked(x)
	}
	// In-place self-update `local.set $x (binop (local.get $x) …)`: let condenseInto
	// consume the top expression straight into x's register instead of pre-copying
	// its (local.get $x) operand. condenseBinary handles an operand aliasing dest.
	var skipFrom *elem
	if e != nil && e.isDeferred() {
		binarySink := (isBinALU(e.deferredOp()) || isShift(e.deferredOp())) && (!tee || f.opt(optTeeSink))
		unarySink := (isUnary(e.deferredOp()) || isConvert(e.deferredOp())) && f.opt(optUnarySink) && (!tee || f.opt(optTeeSink))
		divSink := f.inlineTailLoopFrame != 0 && f.opt(optBorrowedDivRem) && isDivRem(e.deferredOp()) && f.canBorrowDivRemOperands(e)
		if binarySink || unarySink || divSink {
			skipFrom = f.s.baseOfValentBlock(e)
		}
	}
	if e != nil && e.elemKind() == ekValue && e.st.kind == stMemRef &&
		(e.st.typ == mtI32 || e.st.typ == mtI64) && f.opt(optUnarySink) && (!tee || f.opt(optTeeSink)) &&
		(e.st.memBorrow() == x || e.st.memAliasLocal() == x) {
		// A load reads its complete effective address before writing its result.
		// Let condenseInto load directly into the assigned pin, including when
		// that pin carries the old address. Earlier stack reads are still
		// realized below this root before the local is overwritten.
		skipFrom = e
		f.stats.peep("local-memory-sink")
	}

	f.realizeLocalRefs(x, skipFrom)
	defer f.invalidateMemLoadKey(uint32(x))
	pr, isFloat, pinned := f.pinReg(x)
	if pinned && !isFloat {
		if f.localType[x] == mtI32 && f.canonicalI32Local(x) &&
			e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stReg || e.st.kind == stGlobReg) {
			src := e.st.reg
			if src != pr || !assignedFacts.has(factUpper32Zero) {
				f.a.MovReg32(pr, src) // single instruction: copy + zero-extend upper 32 bits
				f.stats.peep("local-i32-mov32")
			}
			if e.st.kind == stReg && src != pr {
				f.release(src)
			}
			f.markLocalDirty(x)
			if tee {
				f.replaceStorage(e, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
			} else {
				f.erase(e)
			}
			return
		}
		// Register-pinned local: compute/load directly into the local's register.
		// condenseInto may temporarily mark pr as an owned result for deferred
		// expressions; clear that ownership because pinned-local registers are not
		// allocator scratch registers.
		addressScope := f.shiftedALUAddress
		f.shiftedALUAddress = addressScope || f.localBase == 0 && uint(x) < 64 && f.shiftedALUAddressLocals&(uint64(1)<<uint(x)) != 0
		// The destination is a hard reservation until the assignment commits.
		// Nested lowering may clear expression-local pins, so keep this lease
		// in f.reserved so interval-region eviction cannot reclaim pr mid-tree.
		savedReserved := f.reserved
		f.reserved = f.reserved.add(pr)
		f.condenseInto(e, pr)
		f.reserved = savedReserved
		f.shiftedALUAddress = addressScope
		f.canonicalizeI32LocalAssignment(x, pr, assignedFacts)
		f.release(pr)
		f.markLocalDirty(x) // value now lives (only) in the register
		if tee {
			f.replaceStorage(e, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)}) // borrowed ref stays
		} else {
			f.erase(e)
		}
		return
	}
	if pinned && f.localType[x] == mtV128 {
		// Register-pinned v128 local: move the value into its V register (full 128
		// bits). A pinned-local source is moved directly; anything else is
		// materialized first (materializeV128 never returns the pin, so the move is
		// always to a distinct register).
		if e.elemKind() == ekValue && e.st.kind == stLocalReg {
			if e.st.reg != pr {
				f.a.NeonMov16b(pr, e.st.reg)
			}
		} else {
			xmm := f.materializeV128(e)
			if xmm != pr {
				f.a.NeonMov16b(pr, xmm)
			}
			f.releaseF(xmm)
		}
		f.markLocalDirty(x)
		if tee {
			f.replaceStorage(e, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
		} else {
			f.erase(e)
		}
		return
	}
	if pinned && isFloat {
		// Register-pinned float local: move the value into its V register.
		f64 := f.localType[x] == mtF64
		if e.elemKind() == ekValue && e.st.kind == stLocalReg {
			if e.st.reg != pr {
				f.a.FmovReg(pr, e.st.reg, f64) // borrowed float local → direct move
			}
		} else if f.opt(optFloatMemoryBorrow) && e.elemKind() == ekValue && e.st.kind == stMemRef {
			// The address is an integer carrier. Existing local-reference realization
			// has preserved the destination's old value; load directly into its pin.
			f.loadFMemRef(pr, e)
			f.releaseMemRef(e.st)
			f.occupyF(e, pr)
			f.releaseF(pr)
			f.stats.peep("float-load-local-sink")
		} else {
			xmm := f.materializeF(e)
			if xmm != pr {
				f.a.FmovReg(pr, xmm, f64)
			}
			f.releaseF(xmm)
		}
		f.markLocalDirty(x)
		if tee {
			f.replaceStorage(e, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
		} else {
			f.erase(e)
		}
		return
	}
	if f.localType[x] == mtV128 {
		xmm := f.materializeV128(e)
		f.stV128(SP, f.localOff(x), xmm) // helper hides the scaled-offset fallback (§6.1)
		f.locals[x].state = lsMem
		if !tee {
			f.erase(e)
			f.releaseF(xmm)
		}
		return
	}
	if f.localType[x].isFloat() {
		xmm := f.materializeF(e)
		f64 := f.localType[x] == mtF64
		f.stF(SP, f.localOff(x), xmm, f64) // helper hides the scaled-offset fallback (§6.1)
		if !f.coldLarge {
			f.rememberFPFrameStore(x, xmm, f64)
		}
		f.locals[x].state = lsMem
		if !tee {
			f.erase(e)
			f.releaseF(xmm)
		}
		return
	}
	if e.isDeferred() {
		f.condense(e, regNone)
	}
	r := f.materialize(e)
	f.canonicalizeI32LocalAssignment(x, r, assignedFacts)
	f.st64(SP, f.localOff(x), r) // helper hides the scaled-offset fallback (§6.1)
	if !f.coldLarge {
		f.rememberFrameStore(x, r)
	}
	f.locals[x].state = lsMem
	if !tee {
		f.erase(e)
		f.release(r)
	}
}

func operandArenaChunk(arena *operandArena, capacity int) []elem {
	if arena != nil {
		const nodeBytes = int(unsafe.Sizeof(elem{}))
		if capacity <= (len(arena.mapping)-arena.used)/nodeBytes {
			start := arena.used
			arena.used += capacity * nodeBytes
			nodes := unsafe.Slice((*elem)(unsafe.Pointer(&arena.mapping[start])), capacity)
			return nodes[:0:capacity]
		}
	}
	return make([]elem, 0, capacity)
}

func (s *stack) nodeMemory() (used, reserved uint64) {
	for i, count := 0, s.chunkCount(); i < count; i++ {
		chunk := *s.chunk(i)
		reserved += uint64(cap(chunk))
		if i <= int(s.cur) {
			used += uint64(len(chunk))
		}
	}
	size := uint64(unsafe.Sizeof(elem{}))
	coldSize := uint64(unsafe.Sizeof(elemCold{}))
	return used*size + uint64(len(s.coldValues()))*coldSize,
		reserved*size + uint64(cap(s.coldValues()))*coldSize
}

func (t machineType) is64() bool { return t == mtI64 || t == mtF64 }

func (t machineType) isFloat() bool { return t == mtF32 || t == mtF64 }

func (t machineType) isV128() bool { return t == mtV128 }

// isXMM reports whether the value lives in the SIMD/FP register file (V0–V31 on
// arm64 — the analog of x86's XMM registers). Name kept per the port contract's
// type/method-name-parity rule so the sibling emit files read like the originals.
func (t machineType) isXMM() bool { return t.isFloat() || t.isV128() || t == mtCustom }

func (t machineType) stackSlots() int {
	if t == mtV128 {
		return 2
	}
	return 1
}

// memRefStorage builds the storage for a deferred integer load: the bounds check
// has already run and `ea` holds the effective address, but the load (LDR) is
// deferred to the consuming op. On arm64 there are no memory operands to fold the
// load into, but deferring still lets the consumer pick the destination register
// and elide dead loads (WARP liftToRegInPlace). borrow >= 0 marks ea as local
// `borrow`'s pinned register read in place: consumers must not write or release
// it, and a local.set of that local materializes the load first (realizeLocalRefs).
func memRefStorage(ea Reg, disp int32, size int, signed, wide bool, borrow, aliasLocal int) storage {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	sidx := size
	if signed {
		sidx |= 0x100
	}
	if aliasLocal >= 0 {
		sidx |= (aliasLocal + 1) << 10
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(sidx))}
}

func (st storage) memDisp() int32 { return int32(st.aux) }

func (st storage) index() int { return int(st.aux) }

func (st storage) memFlags() uint32 { return shared.MemoryOperandFlags(st.cval) }

func (st storage) memSize() int { return int(st.memFlags() & 0xff) }

func (st storage) memSigned() bool { return st.memFlags()&0x100 != 0 }

func (st storage) memUXTW() bool { return st.memFlags()&0x200 != 0 }

func (st storage) memAliasLocal() int { return int(st.memFlags()>>10) - 1 }

// The low metadata bits describe values; bit 5 is available on operand
// storage (localDef uses its own separate epoch bits). It records only the
// bounds proof for a deferred memory read, never the absence of a memory effect.
const memBoundsProvenMeta = uint8(1 << 5)

func (st *storage) markMemBoundsProven() { st.meta |= memBoundsProvenMeta }

// sourceMemoryAccess is valid for an stMemRef, which currently always refers
// to the unshared memory-zero path. Indexed/shared accesses are emitted eagerly.
func (st storage) sourceMemoryAccess() shared.SourceMemoryAccess {
	access := shared.SourceMemoryAccess{RelativeOffset: int64(st.memDisp()), Width: uint8(st.memSize()),
		Effects: shared.SourceMemoryRead | shared.SourceMayTrap, Traps: shared.SourceBoundsTrap}
	if st.meta&memBoundsProvenMeta != 0 {
		access = access.WithProvenBounds()
	}
	return access
}

// memBorrow returns the local whose pinned register serves as this deferred
// load's address, or -1 when the address register is owned.
func (st storage) memBorrow() int { return shared.MemoryOperandBorrow(st.cval) }

func (e *elem) elemKind() elemKind { return elemKind(e.st.meta >> elemKindShift) }

func (e *elem) setElemKind(kind elemKind) {
	e.st.meta = e.st.meta&^elemKindMask | uint8(kind)<<elemKindShift
}

func (e *elem) deferredOp() wOp { return wOp(e.st.aux) }

func (e *elem) deferredDepth() int16 { return int16(e.st.aux >> 8) }

// deferredEffectBits records the operation's own effects, not its children's.
// Unknown future operations fail closed instead of becoming silently pure.
func deferredEffectBits(op wOp) uint32 {
	if isDivRem(op) {
		return deferredMayTrap
	}
	switch op {
	case opAdd, opSub, opAnd, opOr, opXor, opShl, opShrU, opShrS, opRotl, opRotr, opMul,
		opClz, opCtz, opPopcnt, opWrap, opSExt32, opZExt32, opSExt8, opSExt16,
		opEq, opNe, opLtS, opLtU, opGtS, opGtU, opLeS, opLeU, opGeS, opGeU, opEqz,
		opFEq, opFNe, opFLt, opFGt, opFLe, opFGe:
		return 0
	}
	return deferredUnknown
}

func (e *elem) deferredSourceEffects() shared.SourceEffects {
	if e.st.aux&deferredUnknown != 0 {
		return shared.SourceUnknown
	}
	if e.st.aux&deferredMayTrap != 0 {
		return shared.SourceMayTrap
	}
	return 0
}

// deferredStorage initializes a freshly allocated operand node in one value.
func deferredStorage(op wOp, typ machineType, left, right nodeID, depth int16, facts valueFacts) storage {
	return storage{
		cval: shared.PackOperandPair(left, right),
		aux:  uint32(op) | uint32(uint16(depth))<<8 | deferredEffectBits(op),
		typ:  typ,
		meta: uint8(ekDeferred)<<elemKindShift | uint8(facts&valueFactMask),
	}
}

func (e *elem) child0ID() nodeID { return nodeID(uint32(uint64(e.st.cval))) }

func (e *elem) child1ID() nodeID { return nodeID(uint32(uint64(e.st.cval) >> 32)) }

// deferDepthOf is the subtree height contributed by an operand: its deferDepth
// when deferred, else 0 (a concrete value is a leaf).
func deferDepthOf(e *elem) int16 {
	if e != nil && e.elemKind() == ekDeferred {
		return e.deferredDepth()
	}
	return 0
}

// isDeferred reports whether e is an un-emitted operation.
func (e *elem) isDeferred() bool { return e.elemKind() == ekDeferred }

func (s *stack) chunkCount() int {
	if s.first == nil {
		return 0
	}
	if s.sidecar == nil {
		return 1
	}
	return 1 + len(s.sidecar.overflow)
}

func (s *stack) chunk(index int) *[]elem {
	if index == 0 {
		return &s.first
	}
	return &s.sidecar.overflow[index-1]
}

func (s *stack) mappedArena() *operandArena {
	if s.sidecar == nil {
		return nil
	}
	return s.sidecar.arena
}

func (s *stack) coldValues() []elemCold {
	if s.sidecar == nil {
		return nil
	}
	return s.sidecar.cold
}

func (s *stack) initWithArena(capHint int, arena *operandArena) {
	capHint = min(max(capHint, minStackArenaCap), shared.MaxOperandSlots)
	var first []elem
	if capHint == defaultStackArenaCap && arena == nil {
		if cached := idleInitialStackChunk.Swap(nil); cached != nil {
			first = cached[:0]
		}
	}
	if first == nil {
		first = operandArenaChunk(arena, capHint)
	}
	next, geometric := stackArenaGrowthCaps(capHint)
	*s = stack{
		first:            first,
		nextChunkCap:     uint16(next),
		nextGeometricCap: uint16(geometric),
	}
	if arena != nil {
		s.sidecar = &stackSidecar{arena: arena}
	}
	s.initSentinel()
}

// cacheInitialChunk ends this stack's ownership before publishing its buffer.
// Call only after the compiler has finished and severed pending node references.
func (s *stack) cacheInitialChunk() {
	if s.mappedArena() != nil || cap(s.first) != defaultStackArenaCap {
		return
	}
	chunk := (*initialStackChunk)(s.first[:defaultStackArenaCap])
	s.first = nil
	s.head = nil
	idleInitialStackChunk.CompareAndSwap(nil, chunk)
}

func stackArenaGrowthCaps(firstCap int) (next, geometric int) {
	if firstCap < defaultStackArenaCap {
		// Fill to the next power-of-two total, then double the total.
		// A one-node underestimate must not triple retained small arenas.
		total := minStackArenaCap
		for total <= firstCap {
			total *= 2
		}
		return total - firstCap, total
	}
	total, geometric := defaultStackArenaCap, defaultStackArenaCap*2
	for total < firstCap {
		total += geometric
		if geometric < maxStackChunkCap {
			geometric *= 2
			if geometric > maxStackChunkCap {
				geometric = maxStackChunkCap
			}
		}
	}
	if remainder := total - firstCap; remainder > 0 {
		return remainder, geometric
	}
	next = geometric
	if geometric < maxStackChunkCap {
		geometric *= 2
		if geometric > maxStackChunkCap {
			geometric = maxStackChunkCap
		}
	}
	return next, geometric
}

func (s *stack) initSentinel() {
	s.cur = 0
	s.first = append(s.first[:0], elem{})
	s.head = &s.first[0]
	s.head.prev, s.head.next = sentinelNodeID, sentinelNodeID
	s.freeHead = nilNodeID
	s.pendingDeferred = 0
	s.maxPending = 0
	s.rewindPending = false
}

func (s *stack) elemCold(e *elem) *elemCold {
	if e.st.typ != mtCustom || e.st.cval == 0 {
		return nil
	}
	return &s.sidecar.cold[e.st.cval-1]
}

func (s *stack) clearElemCold(e *elem) {
	if cold := s.elemCold(e); cold != nil {
		*cold = elemCold{}
	}
}

func stackArenaCapForBody(bodyLen, nLocals int) int {
	// Most node-producing opcodes are one byte, while locals, constants, calls,
	// memory operations, and prefixed instructions also carry immediates. One
	// node per two body bytes is a cheap corpus-backed estimate that avoids the
	// former per-opcode predictor. Stable chunk growth preserves correctness when
	// an unusually dense function exceeds it.
	nodes := bodyLen / 2
	return nodes + nLocals/4 + 1
}

func (s *stack) node(id nodeID) *elem {
	// Coordinate zero wraps outside the first chunk, which also keeps
	// overflow IDs off the fast path. The sentinel is the first element.
	index := int(id - 1)
	if index < len(s.first) {
		return &s.first[index]
	}
	return s.overflowNode(id)
}

// id resolves a tape node back to its coordinate even when the node has
// been detached from the schedule. Register owners use coordinates because
// the tape itself owns the backing storage.
func (s *stack) id(node *elem) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	address := uintptr(unsafe.Pointer(node))
	offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(s.first)))
	if offset < uintptr(len(s.first))*nodeBytes {
		return nodeID(offset/nodeBytes + 1)
	}
	return s.overflowID(address)
}

func (s *stack) prev(e *elem) *elem { return s.node(e.prev) }

func (s *stack) next(e *elem) *elem { return s.node(e.next) }

func (s *stack) arg0(e *elem) *elem { return s.node(e.child0ID()) }

func (s *stack) arg1(e *elem) *elem { return s.node(e.child1ID()) }

// alloc returns a stable ID and fresh zeroed node from the arena.
func (s *stack) alloc() (nodeID, *elem) {
	if s.freeHead != nilNodeID {
		id := s.freeHead
		e := s.node(id)
		s.freeHead = e.prev
		*e = elem{}
		return id, e
	}
	chunk := s.chunk(int(s.cur))
	if len(*chunk) == cap(*chunk) {
		chunk = s.grow()
	}
	*chunk = append(*chunk, elem{})
	slot := len(*chunk) - 1
	id := shared.NewOperandID(int(s.cur), slot)
	return id, &(*chunk)[slot]
}

// recycle makes an already-unlinked node available to the next allocation.
// IDs, unlike pointers, remain stable when an arena slot is reused. Callers
// must not retain a reference to e after this point.
func (s *stack) recycle(id nodeID, e *elem) {
	e.prev, e.next = s.freeHead, nilNodeID
	s.freeHead = id
}

// push appends e as the new top of the stack and returns it.
func (s *stack) push(id nodeID, e *elem) *elem {
	lastID := s.head.prev
	last := s.node(lastID)
	e.prev, e.next = lastID, sentinelNodeID
	last.next, s.head.prev = id, id
	if e.isDeferred() {
		if s.pendingDeferred == maxPendingNodes {
			panic("arm64: pending operand packet exceeds hard node limit")
		}
		s.pendingDeferred++
		if s.pendingDeferred > s.maxPending {
			s.maxPending = s.pendingDeferred
		}
	}
	return e
}

// pushValue pushes a concrete value with the given storage.
func (s *stack) pushValue(st storage) *elem {
	// Constants materialize through W-register writes. Record the proof only
	// for concrete values, not deferred nodes that share this storage payload.
	if st.kind == stConst && st.typ == mtI32 {
		st.setValueFacts(st.valueFacts() | factUpper32Zero)
	}
	id, e := s.alloc()
	e.st = st
	e.setElemKind(ekValue)
	return s.push(id, e)
}

// back returns the top element, or nil when empty.
func (s *stack) back() *elem {
	if s.head.prev == sentinelNodeID {
		return nil
	}
	return s.node(s.head.prev)
}

// erase unlinks e from the physical list (used when a node is condensed away or
// consumed). It does not touch parent/sibling links.
func (s *stack) erase(e *elem) {
	if e.isDeferred() {
		s.removePendingDeferred()
	}
	s.prev(e).next, s.next(e).prev = e.next, e.prev
	e.prev, e.next = nilNodeID, nilNodeID
	// The current instruction can still hold detached nodes. Request a rewind
	// only after it returns to the top-level driver and checks ownership.
	if !profileEnabled && !regallocCheckEnabled && s.cur != 0 && s.head.next == sentinelNodeID {
		s.rewindPending = true
	}
}

func (s *stack) removePendingDeferred() {
	if s.pendingDeferred == 0 {
		panic("arm64: pending operand packet accounting underflow")
	}
	s.pendingDeferred--
}

func (f *zT1Body) boundPendingPacket() {
	for f.s.pendingDeferred >= defaultPendingNodes {
		root := f.s.oldestDeferredRoot()
		if root == nil {
			panic("arm64: pending operand packet has no deferred root")
		}
		before := f.s.pendingDeferred
		f.materialize(root)
		if f.s.pendingDeferred >= before {
			panic("arm64: pending operand packet did not make progress")
		}
		f.stats.peep("pending-packet-cap")
	}
}

// baseOfValentBlock walks the left spine of the valent block rooted at `root`
// down to its deepest leaf — the physical bottom of the block. Mirrors WARP's
// findBaseOfValentBlock.
func (s *stack) baseOfValentBlock(root *elem) *elem {
	top := root
	for top.isDeferred() {
		top = s.arg0(top)
	}
	return top
}

// pushBinOp pushes a deferred binary operation over the top two valent blocks:
// the right operand is the current top block, the left is the block below it.
// Guard-mode div/rem resolves pending traps now; other ops wait for a sink.
func (f *zT1Body) pushBinOp(op wOp, typ machineType) {
	rightID := f.s.head.prev
	right := f.s.node(rightID)
	leftID := f.s.baseOfValentBlock(right).prev
	left := f.s.node(leftID)
	// Constant-fold when both operands are constants (WARP tryConstantPropagation).
	if right.elemKind() == ekValue && right.st.kind == stConst &&
		left.elemKind() == ekValue && left.st.kind == stConst {
		if foldable(op) {
			f.stats.peep("const-fold")
			v := foldBin(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.erase(left)
			f.pushValue(storage{kind: stConst, typ: typ, cval: v})
			return
		}
		if isCompare(op) {
			// typ carries the operand width; a compare's result is always i32.
			f.stats.peep("const-fold")
			v := foldCompare(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.erase(left)
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: v})
			return
		}
	}
	// One-constant algebraic simplification + strength reduction (P4): identities
	// collapse without emitting a node; expensive ops rewrite to cheaper ones.
	if right.elemKind() == ekValue && right.st.kind == stConst {
		if op2, done := f.simplifyConstRHS(op, typ, left, right); done {
			f.stats.peep("alu-identity")
			return
		} else if op2 != op {
			f.stats.peep("strength-reduce")
			op = op2 // strength-reduced (mul 2ⁿ → shl, div_u 2ⁿ → shr_u, rem_u 2ⁿ → and)
		}
	}
	if f.simplifySameOperand(op, typ, left, right) {
		f.stats.peep("same-operand")
		return
	}
	// Cap deferred-tree height: condense the deeper operand now if deferring this
	// op would push the subtree past maxDeferDepth, so the tree condense() later
	// walks never pins more registers than the file holds. Rare on real code
	// (shallow trees), essential for pathological chains.
	if deferDepthOf(left) >= maxDeferDepth {
		f.materialize(left)
	}
	if deferDepthOf(right) >= maxDeferDepth {
		f.materialize(right)
	}
	f.boundPendingPacket()
	id, node := f.s.alloc()
	facts := valueFacts(0)
	if f.opt(optValueFacts) {
		facts = deferredResultFacts(op, typ)
	}
	node.st = deferredStorage(op, typ, leftID, rightID, 1+max16(deferDepthOf(left), deferDepthOf(right)), facts)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	f.s.push(id, node)
	if f.guardMode && isDivRem(op) {
		// A later guard-backed load can execute when its address is evicted.
		// Emit this mandatory trap before such a load becomes a spill candidate.
		f.materializePendingTraps()
	}
}

func max16(a, b int16) int16 {
	if a > b {
		return a
	}
	return b
}

// simplifyConstRHS applies algebraic identities and strength reduction for a
// constant right operand. Returns (newOp, true) when fully handled (identity
// collapsed or constant result pushed), or (possibly rewritten op, false) when a
// deferred node should still be created. The right elem's cval may be rewritten
// (shift count / mask) alongside an op rewrite.
func (f *zT1Body) simplifyConstRHS(op wOp, typ machineType, left, right *elem) (wOp, bool) {
	w := typ.is64()
	c := right.st.cval
	cu := uint64(c)
	ones := ^uint64(0)
	shiftMask := int64(63)
	if !w {
		cu = uint64(uint32(c))
		ones = uint64(^uint32(0))
		shiftMask = 31
	}
	dropRight := func() (wOp, bool) { f.erase(right); return op, true }
	switch op {
	case opAdd, opSub, opOr, opXor:
		if cu == 0 {
			return dropRight() // x±0, x|0, x^0 → x
		}
	case opShl, opShrU, opShrS, opRotl, opRotr:
		if c&shiftMask == 0 {
			return dropRight() // shift/rotate by 0 (mod width) → x
		}
	case opAnd:
		if cu == ones {
			return dropRight() // x & ~0 → x
		}
		if cu == 0 && f.discardSimple(left) {
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true // x & 0 → 0
		}
	case opMul:
		switch {
		case cu == 1:
			return dropRight() // x*1 → x
		case cu == 0 && f.discardSimple(left):
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true // x*0 → 0
		case cu != 0 && cu&(cu-1) == 0: // x * 2ⁿ → x << n
			right.st.cval = int64(log2u(cu))
			return opShl, false
		}
	case opDivU:
		switch {
		case cu == 1:
			return dropRight() // x/1 → x
		case cu != 0 && cu&(cu-1) == 0: // x /ᵤ 2ⁿ → x >>ᵤ n
			right.st.cval = int64(log2u(cu))
			return opShrU, false
		}
	case opRemU:
		switch {
		case cu == 1 && f.discardSimple(left): // x %ᵤ 1 → 0
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true
		case cu != 0 && cu&(cu-1) == 0: // x %ᵤ 2ⁿ → x & (2ⁿ-1)
			right.st.cval = int64(cu - 1)
			return opAnd, false
		}
	}
	return op, false
}

// simplifySameOperand handles `local.get x; local.get x; <op>` — both operands
// reading the same local (borrowed or lazy): sub/xor → 0, and/or → x.
func (f *zT1Body) simplifySameOperand(op wOp, typ machineType, left, right *elem) bool {
	if left.elemKind() != ekValue || right.elemKind() != ekValue {
		return false
	}
	sameLocal := (left.st.kind == stLocalRef || left.st.kind == stLocalReg) &&
		left.st.kind == right.st.kind && left.st.aux == right.st.aux
	if !sameLocal {
		return false
	}
	switch op {
	case opSub, opXor:
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: typ})
		return true
	case opAnd, opOr:
		f.erase(right) // x stays
		return true
	case opEq, opLeS, opLeU, opGeS, opGeU:
		// x==x, x<=x, x>=x → 1 (integer compares only; floats go through fp.go).
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
		return true
	case opNe, opLtS, opLtU, opGtS, opGtU:
		// x!=x, x<x, x>x → 0.
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: mtI32})
		return true
	}
	return false
}

// pushUnOp pushes a deferred unary operation over the top valent block (clz/ctz/
// popcnt/eqz). typ carries the operand width; compare-style results become i32
// when condensed.
func (f *zT1Body) pushUnOp(op wOp, typ machineType) {
	operandID := f.s.head.prev
	operand := f.s.node(operandID)
	// Constant-fold clz/ctz/popcnt/eqz and the width conversions over a constant.
	if operand.elemKind() == ekValue && operand.st.kind == stConst {
		if v, rtyp, ok := foldUnaryConst(op, operand.st.cval, typ); ok {
			f.stats.peep("const-fold")
			f.erase(operand)
			f.pushValue(storage{kind: stConst, typ: rtyp, cval: v})
			return
		}
	}
	if deferDepthOf(operand) >= maxDeferDepth {
		f.materialize(operand) // cap deferred-tree height (see pushBinOp)
	}
	f.boundPendingPacket()
	id, node := f.s.alloc()
	facts := valueFacts(0)
	if f.opt(optValueFacts) {
		facts = deferredResultFacts(op, typ)
	}
	node.st = deferredStorage(op, typ, operandID, nilNodeID, 1+deferDepthOf(operand), facts)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	f.s.push(id, node)
}

// tryTeeCompareBrIf recognizes `compare; local.tee $x; br_if L`. The normal
// lowering materializes the compare with CSET, then br_if compares that boolean
// against zero. AArch64 can retain NZCV across the CSET: emit CMP; CSET $x;
// B.cond directly. This is deliberately one-deep and only covers a pinned i32
// local, so the existing local and branch paths remain the fallback oracle.
func (f *zT1Body) tryTeeCompareBrIf(r *wasm.Reader, x int) (bool, error) {
	if !f.opt(optSTFlags) || f.unreachable || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	if _, isFloat, ok := f.pinReg(x); !ok || isFloat {
		return false, nil
	}
	top := f.s.back()
	if !isFusableCompare(top) {
		return false, nil
	}
	op, ok := r.Peek()
	if !ok || op != 0x0d { // br_if
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	idx, err := r.U32()
	if err != nil {
		return false, err
	}
	f.invalidateLocalWriteFacts(x)
	if err := f.brIfFusedSet(top, idx, x); err != nil {
		return false, err
	}
	f.stats.addLocalSetDeferred()
	f.stats.peep("cmp-tee-branch-fuse")
	return true, nil
}

// emitFC dispatches the 0xFC-prefixed opcodes: saturating truncation and bulk
// memory ops.
func (f *zT1Body) emitFC(r *wasm.Reader) error {
	sub, err := r.U32()
	if err != nil {
		return err
	}
	switch sub {
	case 0:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, false, true)
	case 1:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, false, false)
	case 2:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, false, true)
	case 3:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, false, false)
	case 4:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, true, true)
	case 5:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, true, false)
	case 6:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, true, true)
	case 7:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, true, false)
	case 8: // memory.init
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryInit(r)
	case 9: // data.drop
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.dataDrop(r)
	case 10: // memory.copy
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryCopy(r)
	case 11: // memory.fill
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryFill(r)
	case 12: // table.init
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableInit(r)
	case 13: // elem.drop
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.elemDrop(r)
	case 14: // table.copy
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableCopy(r)
	case 15: // table.grow
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableGrow(r)
	case 16: // table.size
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableSize(r)
	case 17: // table.fill
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableFill(r)
	case 19, 20, 21, 22:
		if buildfeatures.WideArithmetic == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		f.wideArithmetic(sub)
	default:
		return fmt.Errorf("arm64: unsupported 0xFC opcode %d", sub)
	}
	return nil
}

// emitSelect lowers `select`: result = cond != 0 ? a : b, where the operand
// stack holds a, then b, then cond on top. Lowered to compare + CSEL (if cond == 0,
// move b into a). Materialized eagerly (select is a sink for its operands).
func (f *zT1Body) emitSelect() {
	// Preserve WebAssembly left-to-right trap evaluation order (a, then b, then cond).
	if condRoot := f.s.back(); condRoot != f.s.head {
		if bRoot := f.s.prev(f.s.baseOfValentBlock(condRoot)); bRoot != f.s.head {
			if aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot)); aRoot != f.s.head {
				aTraps := f.treeMayTrap(aRoot)
				bTraps := f.treeMayTrap(bRoot)
				cTraps := f.treeMayTrap(condRoot)
				if aTraps && (bTraps || cTraps) {
					f.materializeByType(aRoot)
				}
				if bTraps && cTraps {
					f.materializeByType(bRoot)
				}
			}
		}
	}
	// Flags-select: when the condition is a deferred relational/eqz compare and both
	// branches are integers, emit the compare's CMP and a CSEL on its flags directly
	// — skipping the Cset + TEST that materializing the boolean costs. The compare is
	// condensed last (right before the CSEL), so its NZCV flags are live.
	if top := f.s.back(); isFusableCondition(top) && !top.st.typ.isFloat() && f.trySelectOnFlags(top) {
		return
	}
	zeroRegArm := false
	if f.opt(optSelectSourceRead) {
		condRoot := f.s.back()
		bRoot := f.s.prev(f.s.baseOfValentBlock(condRoot))
		if bRoot != f.s.head {
			aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot))
			zeroRegArm = aRoot != f.s.head && bRoot.elemKind() == ekValue && bRoot.st.kind == stConst && bRoot.st.cval == 0 &&
				aRoot.elemKind() == ekValue && (aRoot.st.kind == stLocalReg || aRoot.st.kind == stGlobReg)
		}
	}
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	cond := f.popValue()
	condReg := f.materialize(cond) // condition is i32
	f.pinned = f.pinned.add(condReg)
	b := f.popValue()
	a := f.popValue()
	gcRoot := (a.elemKind() == ekValue && a.st.hasGCRoot()) || (b.elemKind() == ekValue && b.st.hasGCRoot())

	// V registers have no CSEL fold worth branching around here, so for the
	// value-copy cases we branch: skip the copy when cond != 0 (keep a). Scalar
	// floats use scalar FMOV; v128 uses a full-vector copy. Integer operands use CSEL.
	aV128 := a.elemKind() == ekValue && a.st.typ.isV128()
	bV128 := b.elemKind() == ekValue && b.st.typ.isV128()
	if aV128 || bV128 {
		aX := f.materializeV128(a)
		f.fpinned = f.fpinned.add(aX)
		bX := f.materializeV128(b)
		f.spillFloor = oldFloor
		f.pinned = f.pinned.remove(condReg)
		skip := f.a.Cbnz32(condReg) // cond != 0 → keep a (CBNZ fuses test+branch)
		f.a.NeonMov16b(aX, bX)      // cond == 0 → a = b (all 128 bits)
		f.patchBranch19(skip, f.a.Len())
		f.fpinned = f.fpinned.remove(aX)
		f.releaseF(bX)
		f.release(condReg)
		f.pushVReg(aX)
		return
	}

	aFloat := a.elemKind() == ekValue && a.st.typ.isFloat()
	bFloat := b.elemKind() == ekValue && b.st.typ.isFloat()
	if aFloat || bFloat {
		typ := a.st.typ
		if !typ.isFloat() {
			typ = b.st.typ
		}
		f64 := typ == mtF64
		aX, aOwned := f.operandRegF(a)
		f.fpinned = f.fpinned.add(aX)
		bX, bOwned := f.operandRegF(b)
		f.spillFloor = oldFloor
		f.fpinned = f.fpinned.add(bX)
		f.pinned = f.pinned.remove(condReg)
		dest := aX
		if !aOwned {
			if bOwned {
				dest = bX
			} else {
				dest = f.allocFReg(0)
			}
		}
		f.stats.peep("select-fcsel")
		f.a.CmpImm32(condReg, 0)
		f.a.Fcsel(dest, bX, aX, condE, f64) // cond == 0 → dest = b (branchless)
		f.fpinned = f.fpinned.remove(aX)
		f.fpinned = f.fpinned.remove(bX)
		if aOwned && aX != dest {
			f.releaseF(aX)
		}
		if bOwned && bX != dest {
			f.releaseF(bX)
		}
		f.release(condReg)
		f.pushFReg(dest, typ)
		return
	}

	w := (a.elemKind() == ekValue && a.st.typ.is64()) || (b.elemKind() == ekValue && b.st.typ.is64())
	bReg, ownB := ZR, false
	if !zeroRegArm {
		bReg, ownB = f.materialize(b), true
	}
	f.pinned = f.pinned.add(bReg)
	aReg := f.materialize(a)
	f.spillFloor = oldFloor
	f.stats.peep("select-cmov")
	if zeroRegArm {
		f.stats.peep("select-source-read")
	}
	f.a.CmpImm32(condReg, 0)             // test cond (sets NZCV; plain ADD/SUB do not)
	f.a.Csel(aReg, bReg, aReg, condE, w) // cond == 0 → a = b (both sources explicit)
	f.pinned = f.pinned.remove(condReg)
	f.pinned = f.pinned.remove(bReg)
	f.release(condReg)
	if ownB {
		f.release(bReg)
	}
	f.pushReg(aReg, mtI32OrWide(w)).st.setGCRoot(gcRoot)
}

func mtI32OrWide(wide bool) machineType {
	if wide {
		return mtI64
	}
	return mtI32
}

// trySelectOnFlags lowers `select` on the flags of a fusable compare condition
// (cond, the top operand). It materializes the nonzero integer branches into
// owned registers, emits the compare's CMP (which sets NZCV last), and CSELs — no
// Cset/TEST. Returns false (leaving the operand stack untouched) when the branches
// are not both integer (floats/v128 have no CSEL here) or the block shape is
// unexpected, so the caller falls back to the materialized-boolean path.
func (f *zT1Body) trySelectOnFlags(cond *elem) bool {
	bRoot := f.s.prev(f.s.baseOfValentBlock(cond))
	if bRoot == f.s.head {
		return false
	}
	aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot))
	if aRoot == f.s.head {
		return false
	}
	at, bt := rootMachineType(aRoot), rootMachineType(bRoot)
	if at.isV128() || bt.isV128() {
		return false
	}
	if at.isFloat() || bt.isFloat() {
		return f.emitFloatSelectOnFlags(aRoot, bRoot, cond, at, bt)
	}
	w := at.is64() || bt.is64()
	gcRoot := (aRoot.elemKind() == ekValue && aRoot.st.hasGCRoot()) || (bRoot.elemKind() == ekValue && bRoot.st.hasGCRoot())
	if !gcRoot && (f.trySelectConstBitOnFlags(aRoot, bRoot, cond, w) || f.trySelectUnaryLocalOnFlags(aRoot, bRoot, cond, w)) {
		return true
	}

	// Borrow pinned local/global/ZR sources directly when optSelectSourceRead is
	// enabled, avoiding redundant MOV copies before CSEL. Pin both sources across
	// condensing the compare condition.
	savedPinned := f.pinned
	aReg, ownA := f.selectSinkRead(aRoot)
	if aReg != ZR {
		f.pinned = f.pinned.add(aReg)
	}
	bReg, ownB := f.selectSinkRead(bRoot)
	if bReg != ZR {
		f.pinned = f.pinned.add(bReg)
	}
	cc := f.condenseToFlags(cond) // emits the CMP (last flag-affecting insn), consumes cond
	dest := regNone
	if ownA && aReg != ZR {
		dest = aReg
	} else if ownB && bReg != ZR {
		dest = bReg
	} else {
		dest = f.allocReg(0)
	}
	f.stats.peep("select-flags")
	f.a.Csel(dest, bReg, aReg, invertCond(cc), w) // cond false → dest = b (both sources explicit)
	if !ownA || !ownB {
		f.stats.peep("select-source-read")
	}
	f.pinned = savedPinned
	if ownA && aReg != ZR && aReg != dest {
		f.release(aReg)
	}
	if ownB && bReg != ZR && bReg != dest && (!ownA || bReg != aReg) {
		f.release(bReg)
	}
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushReg(dest, mtI32OrWide(w)).st.setGCRoot(gcRoot)
	return true
}

type floatSelectOperandKey struct {
	valid bool
	kind  storageKind
	typ   machineType
	aux   uint32
	cval  int64
}

func makeFloatSelectOperandKey(e *elem) floatSelectOperandKey {
	if e == nil || e.elemKind() != ekValue {
		return floatSelectOperandKey{}
	}
	switch e.st.kind {
	case stLocalRef, stLocalReg:
		return floatSelectOperandKey{valid: true, kind: stLocalRef, typ: e.st.typ, aux: e.st.aux}
	case stConst:
		return floatSelectOperandKey{valid: true, kind: stConst, typ: e.st.typ, cval: e.st.cval}
	default:
		return floatSelectOperandKey{}
	}
}

func (f *zT1Body) emitFloatSelectOnFlags(aRoot, bRoot, cond *elem, at, bt machineType) bool {
	typ := at
	if !typ.isFloat() {
		typ = bt
	}
	f64 := typ == mtF64
	aKey := makeFloatSelectOperandKey(aRoot)
	bKey := makeFloatSelectOperandKey(bRoot)
	aX, aOwned := f.operandRegF(aRoot)
	f.fpinned = f.fpinned.add(aX)
	bX, bOwned := f.operandRegF(bRoot)
	f.fpinned = f.fpinned.add(bX)

	// Deduplicate float compare operands that match aRoot or bRoot (e.g.
	// select(a, b, f32.gt(a, b)) or select(const, a, f32.gt(a, const))),
	// avoiding duplicate stack or literal-pool loads.
	var cc Cond
	invert := false
	cmpNode := cond
	if f.opt(optSTFlags) {
		for cmpNode.deferredOp() == opEqz && isFusableCompare(f.s.arg0(cmpNode)) {
			inner := f.s.arg0(cmpNode)
			f.erase(cmpNode)
			f.stats.peep("eqz-fold")
			cmpNode = inner
			invert = !invert
		}
	}
	if isFloatCompare(cmpNode.deferredOp()) {
		cc = f.emitFloatCompareFlagsWithKnown(cmpNode, aKey, aX, bKey, bX)
		f.erase(cmpNode)
		f.stats.peep("float-branch-fuse")
		if invert {
			cc = invertCond(cc)
		}
	} else {
		cc = f.condenseToFlags(cmpNode)
		if invert {
			cc = invertCond(cc)
		}
	}

	dest := aX
	if !aOwned {
		if bOwned {
			dest = bX
		} else {
			dest = f.allocFReg(0)
		}
	}
	f.stats.peep("select-flags-fcsel")
	f.a.Fcsel(dest, aX, bX, cc, f64) // cond true -> a, cond false -> b (branchless)
	f.fpinned = f.fpinned.remove(aX)
	f.fpinned = f.fpinned.remove(bX)
	if aOwned && aX != dest {
		f.releaseF(aX)
	}
	if bOwned && bX != dest {
		f.releaseF(bX)
	}
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushFReg(dest, typ)
	return true
}

func (f *zT1Body) trySelectConstBitOnFlags(aRoot, bRoot, cond *elem, w bool) bool {
	if aRoot.elemKind() != ekValue || bRoot.elemKind() != ekValue ||
		aRoot.st.kind != stConst || bRoot.st.kind != stConst {
		return false
	}
	av, bv := aRoot.st.cval, bRoot.st.cval
	if !w {
		av, bv = int64(int32(av)), int64(int32(bv))
	}
	if !((av == 1 && bv == 0) || (av == 0 && bv == 1) || (av == -1 && bv == 0) || (av == 0 && bv == -1)) {
		return false
	}
	cc := f.condenseToFlags(cond)
	dest := f.allocReg(0)
	switch {
	case av == 1 && bv == 0:
		f.a.Csinc(dest, ZR, ZR, invertCond(cc), w)
	case av == 0 && bv == 1:
		f.a.Csinc(dest, ZR, ZR, cc, w)
	case av == -1 && bv == 0:
		f.a.Csinv(dest, ZR, ZR, invertCond(cc), w)
	case av == 0 && bv == -1:
		f.a.Csinv(dest, ZR, ZR, cc, w)
	}
	f.stats.peep("select-flags-csinc-csinv")
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushReg(dest, mtI32OrWide(w))
	return true
}

func (f *zT1Body) trySelectUnaryLocalOnFlags(aRoot, bRoot, cond *elem, w bool) bool {
	locElem, negMode, incMode, ok := f.matchSelectUnaryLocal(aRoot, bRoot, w)
	if !ok {
		return false
	}
	srcReg := f.materialize(locElem)
	f.pinned = f.pinned.add(srcReg)
	cc := f.condenseToFlags(cond)
	f.pinned = f.pinned.remove(srcReg)
	switch {
	case negMode == 1: // cond ? x : -x
		f.a.Csneg(srcReg, srcReg, srcReg, cc, w)
	case negMode == -1: // cond ? -x : x
		f.a.Csneg(srcReg, srcReg, srcReg, invertCond(cc), w)
	case incMode == 1: // cond ? x : x+1
		f.a.Csinc(srcReg, srcReg, srcReg, cc, w)
	case incMode == -1: // cond ? x+1 : x
		f.a.Csinc(srcReg, srcReg, srcReg, invertCond(cc), w)
	}
	f.stats.peep("select-flags-csneg-csinc")
	if bRoot.isDeferred() {
		f.consumeBlockBelow(bRoot)
	}
	f.erase(bRoot)
	if aRoot.isDeferred() {
		f.consumeBlockBelow(aRoot)
	}
	f.erase(aRoot)
	f.pushReg(srcReg, mtI32OrWide(w))
	return true
}

func sameLocalValue(a, b *elem) bool {
	if a == nil || b == nil || a.elemKind() != ekValue || b.elemKind() != ekValue {
		return false
	}
	ak, bk := a.st.kind, b.st.kind
	if (ak != stLocalReg && ak != stLocalRef) || (bk != stLocalReg && bk != stLocalRef) {
		return false
	}
	return a.st.aux == b.st.aux && a.st.typ == b.st.typ
}

// matchSelectUnaryLocal recognizes select(x, 0-x, cond), select(0-x, x, cond),
// select(x, x+1, cond), and select(x+1, x, cond) for a local x so trySelectOnFlags
// can emit a single CSNEG or CSINC without materializing the derived arm.
func (f *zT1Body) matchSelectUnaryLocal(aRoot, bRoot *elem, w bool) (loc *elem, negMode, incMode int, ok bool) {
	wantType := mtI32OrWide(w)
	checkNeg := func(plain, derived *elem) bool {
		if !derived.isDeferred() || derived.deferredOp() != opSub || derived.st.typ != wantType {
			return false
		}
		lhs, rhs := f.s.arg0(derived), f.s.arg1(derived)
		return lhs != nil && lhs.elemKind() == ekValue && lhs.st.kind == stConst && lhs.st.cval == 0 && sameLocalValue(plain, rhs)
	}
	checkInc := func(plain, derived *elem) bool {
		if !derived.isDeferred() || derived.deferredOp() != opAdd || derived.st.typ != wantType {
			return false
		}
		lhs, rhs := f.s.arg0(derived), f.s.arg1(derived)
		if lhs != nil && lhs.elemKind() == ekValue && lhs.st.kind == stConst && lhs.st.cval == 1 && sameLocalValue(plain, rhs) {
			return true
		}
		return rhs != nil && rhs.elemKind() == ekValue && rhs.st.kind == stConst && rhs.st.cval == 1 && sameLocalValue(plain, lhs)
	}
	switch {
	case checkNeg(aRoot, bRoot):
		return aRoot, 1, 0, true
	case checkNeg(bRoot, aRoot):
		return bRoot, -1, 0, true
	case checkInc(aRoot, bRoot):
		return aRoot, 0, 1, true
	case checkInc(bRoot, aRoot):
		return bRoot, 0, -1, true
	default:
		return nil, 0, 0, false
	}
}

// dropValue removes the top value while preserving every observable Wasm side
// effect. A non-trapping deferred expression has produced no machine code yet,
// so discard its complete value tree instead of condensing a result that is
// immediately dead. Trapping integer div/rem and guard-backed deferred loads
// still materialize through the ordinary path in original evaluation order.
func (f *zT1Body) dropValue() {
	e := f.s.back()
	if e.isDeferred() && f.treeDiscardable(e) {
		f.discardTree(e)
		f.stats.peep("pure-drop")
		return
	}
	e = f.popValue()
	f.releaseDroppedValue(e)
}

func (f *zT1Body) releaseDroppedValue(e *elem) {
	if e.st.hasEHRoot() {
		root, owned := f.materializeRead(e)
		// A catch-ref target is also reached by fallthrough with a null
		// exnref, which owns no root record to clear.
		skip := f.a.Cbz64(root)
		for off := int32(0); off < ehRootSlots*8; off += 8 {
			f.st64(root, off, ZR)
		}
		f.patchBranch19(skip, f.a.Len())
		if owned {
			f.release(root)
		}
		f.stats.peep("eh-root-clear")
		return
	}
	switch e.st.kind {
	case stReg:
		if e.st.typ == mtCustom {
			for _, reg := range f.s.elemCold(e).vregs {
				f.releaseF(reg)
			}
		} else if e.st.typ.isXMM() {
			f.releaseF(e.st.reg)
		} else {
			f.release(e.st.reg)
		}
	case stFPSpill:
		f.releaseF(e.st.reg)
	case stMemRef:
		// In guard-page mode the load itself is the OOB trap, so a dropped load
		// must still be emitted; with explicit checks the bounds check already ran.
		if f.guardMode {
			if e.st.typ.isFloat() {
				x := f.allocFReg(0)
				f.loadFMemRef(x, e)
				f.releaseF(x)
			} else {
				r := f.memRefValue(e) // never write a borrowed address register
				f.release(r)
			}
		}
		if regallocCheckEnabled {
			f.checkConsumeMemRef(e)
		}
		f.releaseMemRef(e.st)
	}
}

func (st storage) slotIndex() int { return int(st.aux) }

func (st storage) withMemUXTW() storage {
	st.cval |= 0x200 << 32
	return st
}

func (e *elem) setChildren(arg0, arg1 nodeID) {
	e.st.cval = shared.PackOperandPair(arg0, arg1)
}

// reset rewinds the stack to empty for reuse by the next function in a module
// compile, preserving the arena's backing capacity so the common case allocates
// nothing per function. The prior function's nodes are dead by the time this is
// called (its code is already emitted). alloc rezeroes every reused chunk slot,
// so no stale fields survive.
func (s *stack) reset() {
	if s.sidecar != nil {
		clear(s.sidecar.cold[:cap(s.sidecar.cold)])
		s.sidecar.cold = s.sidecar.cold[:0]
	}
	s.initSentinel()
}

func (s *stack) overflowNode(id nodeID) *elem {
	if id <= sentinelNodeID {
		return nil
	}
	return &s.sidecar.overflow[id.Chunk()-1][id.Slot()]
}

// grow advances to an empty overflow chunk, retaining existing node addresses.
func (s *stack) grow() *[]elem {
	if s.cur == shared.MaxOperandChunk {
		panic("arm64: operand arena exceeds compact chunk domain")
	}
	if s.sidecar == nil {
		s.sidecar = &stackSidecar{}
	}
	index := int(s.cur)
	if index == len(s.sidecar.overflow) {
		s.sidecar.overflow = append(s.sidecar.overflow, operandArenaChunk(s.sidecar.arena, int(s.nextChunkCap)))
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap = min(s.nextGeometricCap*2, maxStackChunkCap)
		}
	}
	s.cur++
	// The driver attempts reclamation after the current instruction returns.
	if !profileEnabled && !regallocCheckEnabled {
		s.rewindPending = true
	}
	chunk := &s.sidecar.overflow[index]
	*chunk = (*chunk)[:0]
	return chunk
}

func log2u(v uint64) int {
	n := 0
	for v > 1 {
		v >>= 1
		n++
	}
	return n
}

func (f *zT1Fn) setRepresentationLimit(limit functionRepresentationLimit) {
	if f.representationLimit == functionRepresentationOK {
		f.representationLimit = limit
	}
}

var errNativeBranchRange = errors.New("arm64: native branch displacement exceeds instruction range")

func (f *zT1Body) representationError() error {
	var field string
	switch f.representationLimit {
	case functionRepresentationReturnSite:
		field = "return-site branch chain"
	case functionRepresentationFrameEnd:
		field = "forward control-end offset"
	case functionRepresentationCallReloc:
		field = "call relocation"
	case functionRepresentationBranchRange:
		return errNativeBranchRange
	case functionRepresentationADRRange:
		return fmt.Errorf("arm64: native PC-relative address exceeds instruction range")
	default:
		field = "unknown field"
	}
	return fmt.Errorf("arm64: function %s exceeds compact representation limit", field)
}

// emitPlain lowers a single non-control opcode (leaves, arithmetic, memory,
// conversions). Called only when reachable; dead code is skipped by the body loop.
func (f *zT1Body) emitPlain(r *wasm.Reader, op byte) error {
	return f.emitPlainStep(r, op, false)
}

const (
	scalarMemSize   = 15
	scalarMemSigned = 1 << 4
	scalarMemWide   = 1 << 5
	scalarMemFloat  = 1 << 6
)

// Scalar loads and stores form one dense Wasm opcode range. Keep the
// per-opcode operand encoding in a byte and share the native dispatch.
var scalarMemoryOps = [...]byte{
	4,                                   // i32.load
	8 | scalarMemWide,                   // i64.load
	4 | scalarMemFloat,                  // f32.load
	8 | scalarMemFloat | scalarMemWide,  // f64.load
	1 | scalarMemSigned,                 // i32.load8_s
	1,                                   // i32.load8_u
	2 | scalarMemSigned,                 // i32.load16_s
	2,                                   // i32.load16_u
	1 | scalarMemSigned | scalarMemWide, // i64.load8_s
	1 | scalarMemWide,                   // i64.load8_u
	2 | scalarMemSigned | scalarMemWide, // i64.load16_s
	2 | scalarMemWide,                   // i64.load16_u
	4 | scalarMemSigned | scalarMemWide, // i64.load32_s
	4 | scalarMemWide,                   // i64.load32_u
	4,                                   // i32.store
	8,                                   // i64.store
	4 | scalarMemFloat,                  // f32.store
	8 | scalarMemFloat | scalarMemWide,  // f64.store
	1,                                   // i32.store8
	2,                                   // i32.store16
	1,                                   // i64.store8
	2,                                   // i64.store16
	4,                                   // i64.store32
}

var floatCompareOps = [...]wOp{opEq, opNe, opLtS, opGtS, opLeS, opGeS}

// f32 and f64 encode the same ordered arithmetic families. Dispatch once
// with the operand width so both use the same fusion and plain lowering.
func (f *zT1Body) emitFloatArithmetic(r *wasm.Reader, op byte) error {
	f64 := op >= 0x99
	if f64 {
		op -= 0x99 - 0x8b
	}
	switch op {
	case 0x8b, 0x8c: // abs, neg
		neg := op == 0x8c
		if done, err := f.tryFsignLocalSet(r, f64, neg); done || err != nil {
			return err
		}
		f.fsign(f64, neg)
	case 0x8d:
		if f64 || !f.tryRoundedF32ToU32(r, roundCeil) {
			f.fround(f64, roundCeil)
		}
	case 0x8e:
		if f64 || !f.tryRoundedF32ToU32(r, roundFloor) {
			f.fround(f64, roundFloor)
		}
	case 0x8f:
		if f64 || !f.tryRoundedF32ToU32(r, roundTrunc) {
			f.fround(f64, roundTrunc)
		}
	case 0x90:
		if f64 || !f.tryRoundedF32ToU32(r, roundNearest) {
			f.fround(f64, roundNearest)
		}
	case 0x91:
		f.fsqrt(f64)
	case 0x92, 0x93, 0x94, 0x95:
		var emit func(Reg, Reg, Reg, bool)
		switch op {
		case 0x92:
			emit = f.a.Fadd
		case 0x93:
			emit = f.a.Fsub
		case 0x94:
			emit = f.a.Fmul
		case 0x95:
			emit = f.a.Fdiv
		}
		if done, err := f.tryFbinLocalSet(r, emit, f64); done || err != nil {
			return err
		}
		f.fbin(emit, 0, f64, op != 0x95)
	case 0x96, 0x97: // min, max
		max := op == 0x97
		if done, err := f.tryFminmaxLocalSet(r, f64, max); done || err != nil {
			return err
		}
		f.fminmax(f64, max)
	case 0x98:
		f.fcopysign(f64)
	}
	return nil
}

// tryFbinLocalSet peeps `local.set/tee $x (fbin (local.get $x) …)` where $x is a
// register-pinned float local, sinking the NEON scalar arithmetic straight into
// the local's V register. Unlike amd64 there is no SSE memory-operand byte
// (§4a — arm64 has no memory operands), so the memOp parameter is dropped: vop is
// the NEON scalar op (`f.a.Fadd`/`Fsub`/`Fmul`/`Fdiv`).
func (f *zT1Body) tryFbinLocalSet(r *wasm.Reader, vop func(dst, s1, s2 Reg, f64 bool), f64 bool) (bool, error) {
	if op, ok := r.Peek(); ok && op == 0x24 {
		return f.tryFbinGlobalSet(r, vop, f64)
	}
	save := r.Offset()
	op, ok := r.Peek()
	if !ok || (op != 0x21 && op != 0x22) {
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	x32, err := r.U32()
	if err != nil {
		return false, err
	}
	x := int(x32) + f.localBase
	pr, isFloat, pinned := f.pinReg(x)
	if !pinned || !isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtOf2(f64) {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	f.invalidateLocalWriteFacts(x)
	right := f.s.back()
	if right == nil {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	left := f.s.prev(f.s.baseOfValentBlock(right))
	f.realizeLocalRefs(x, left)
	f.fbinInto(pr, vop, 0, f64)
	f.markLocalDirty(x)
	f.stats.peep("float-local-sink")
	if op == 0x22 {
		f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
	}
	return true, nil
}

// Scalar operations can write a pinned local directly. Realize older
// references before the write, while leaving the current inputs available to
// read in place, including when an input aliases the destination.
func (f *zT1Body) tryFminmaxLocalSet(r *wasm.Reader, f64, isMax bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 2, func(dst Reg) {
		f.fminmaxInto(dst, f64, isMax)
		f.stats.peep("float-minmax-local-sink")
	})
}

func (f *zT1Body) tryFsignLocalSet(r *wasm.Reader, f64, neg bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 1, func(dst Reg) {
		f.fsignInto(dst, f64, neg)
		f.stats.peep("float-sign-local-sink")
	})
}

func (f *zT1Body) tryFscalarLocalSet(r *wasm.Reader, f64 bool, arity int, emit func(Reg)) (bool, error) {
	save := r.Offset()
	op, ok := r.Peek()
	if !ok || (op != 0x21 && op != 0x22) {
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	x32, err := r.U32()
	if err != nil {
		return false, err
	}
	x := int(x32) + f.localBase
	pr, isFloat, pinned := f.pinReg(x)
	if !pinned || !isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtOf2(f64) {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	first := f.s.back()
	if first == nil {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	if arity == 2 {
		first = f.s.prev(f.s.baseOfValentBlock(first))
	}
	f.invalidateLocalWriteFacts(x)
	f.realizeLocalRefs(x, first)
	emit(pr)
	f.markLocalDirty(x)
	result := f.s.back()
	if op == 0x22 {
		f.replaceStorage(result, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
	} else {
		f.erase(result)
	}
	return true, nil
}

func (f *zT1Body) treeMayTrap(e *elem) bool {
	return !f.treeDiscardable(e)
}

func (f *zT1Body) treeDiscardable(e *elem) bool {
	if e == nil || e.elemKind() == ekSkip || e.elemKind() == ekBlock {
		return false
	}
	if e.elemKind() == ekDeferred {
		arg0, arg1 := f.s.arg0(e), f.s.arg1(e)
		return deferredOpDiscardable(e.deferredOp()) && f.treeDiscardable(arg0) &&
			(arg1 == nil || f.treeDiscardable(arg1))
	}
	if e.st.hasEHRoot() {
		return false
	}
	// An unconsumed read can be discarded only after its bounds trap has been
	// discharged. The descriptor still retains the memory effect after proof.
	return e.st.kind != stMemRef || e.st.sourceMemoryAccess().Effects&shared.SourceMayTrap == 0
}

// deferredOpDiscardable is deliberately a whitelist: adding a new deferred op
// cannot silently erase a newly introduced trap or side effect.
func deferredOpDiscardable(op wOp) bool {
	return isBinALU(op) || isShift(op) || isCompare(op) || isUnary(op) ||
		isConvert(op) || op == opEqz
}

func (f *zT1Body) discardTree(e *elem) {
	if e.elemKind() == ekDeferred {
		arg0, arg1 := f.s.arg0(e), f.s.arg1(e)
		if arg1 != nil {
			f.discardTree(arg1)
		}
		f.discardTree(arg0)
		f.erase(e)
		return
	}
	switch e.st.kind {
	case stReg:
		if e.st.typ == mtCustom {
			for _, reg := range f.s.elemCold(e).vregs {
				f.releaseF(reg)
			}
		} else if e.st.typ.isXMM() {
			f.releaseF(e.st.reg)
		} else {
			f.release(e.st.reg)
		}
	case stMemRef:
		f.releaseMemRef(e.st)
	}
	f.erase(e)
}

// operandArena supplies stable storage for pointer-free operand nodes. The
// plugin values that can carry Go pointers still live in the Go-owned stack sidecar.
type operandArena struct {
	mapping []byte
	used    int
}

// activeOperandMappingEnd returns the exclusive end of the used mapped
// nodes, ignoring heap-backed overflow chunks and inactive retained chunks.
func (s *stack) activeOperandMappingEnd() int {
	arena := s.mappedArena()
	if arena == nil {
		return 0
	}
	end := 0
	for i := 0; i <= int(s.cur); i++ {
		end = max(end, shared.OperandChunkMappingEnd(arena.mapping, *s.chunk(i)))
	}
	return end
}

const nativeTrapSiteCapacity = shared.MaxRetainedStackArenaBytes / int(unsafe.Sizeof(trapSite{}))

func (arena *operandArena) trapSiteStorage() []trapSite {
	const recordBytes = int(unsafe.Sizeof(trapSite{}))
	return unsafe.Slice((*trapSite)(unsafe.Pointer(unsafe.SliceData(arena.mapping))), len(arena.mapping)/recordBytes)
}

// The operand stack and its element model — ported from WARP's Stack /
// StackElement / StackType / VariableStorage (warp/src/core/compiler/common/).
//
// The stack is the compiler's working state: a list of not-yet-emitted operands
// and deferred operations ("valent blocks"). The schedule links and deferred
// tree edges use stable arena IDs. Moving through the schedule leaves the
// records in place, including when the arena grows.
//
// A binary op like `i32.add` pushes a deferred-action node ON TOP of its two
// operand sub-trees; the operands stay on the stack and become the node's
// children (wired via parent/sibling). So a whole expression sits on the stack in
// postfix order with its root (the action node) on top, emitting no machine code
// until a "sink" forces it to condense.
//
// The operand store and its peephole transformations do not emit machine
// code. The emitter lowers the resulting values and deferred operations.

// machineType is the lowered value type (WARP's MachineType).
type machineType uint8

const (
	mtNone machineType = iota
	mtI32
	mtI64
	mtF32
	mtF64
	mtV128
	mtCustom
)

// storageKind is where a variable's value currently lives (WARP's VariableStorage
// location discriminant).
type storageKind uint8

const (
	stInvalid   storageKind = iota
	stConst                 // an immediate; cval holds the value/bits
	stFuncRef               // exact staged local ref.func provenance; aux = function index
	stReg                   // a physical register the value OWNS; reg holds it
	stSlot                  // a frame stack slot; aux holds the SP-relative slot index
	stFPSpill               // a GP value spilled into an unused FP register; reg holds V reg
	stLocalRef              // a frame-resident local read (lazy); aux = local index
	stLocalReg              // a register-pinned local read (borrowed); reg = pinned reg, aux = local
	stGlobalRef             // a reference to a wasm global; aux = global index
	stGlobReg               // a value-pinned global read (borrowed); reg = pinned reg, aux = global
	stMemRef                // a bounds-checked but not-yet-loaded memory value (deferred load):
	//	reg = effective-address register, aux = static disp
)

func fmemRefStorage(ea Reg, disp int32, f64 bool, borrow, aliasLocal int) storage {
	typ := mtF32
	size := 4
	if f64 {
		typ = mtF64
		size = 8
	}
	if aliasLocal >= 0 {
		size |= (aliasLocal + 1) << 10
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(size))}
}

// storage is the pointer-free payload of an operand tape record. Ordinary
// values use cval for constant bits and aux for a local, global, function or
// spill-slot index. Memory references use cval for address flags and borrowed
// local ownership and aux for the displacement. Custom values use cval for a
// one-based sidecar index while keeping aux available for the spill slot.
type storage struct {
	cval int64
	aux  uint32
	kind storageKind
	typ  machineType
	reg  Reg
	meta uint8 // semantic value facts and root-state bits
}

// elemCold contains state used only by custom plugin values. Keeping it out of
// storage removes a pointer and slice header from every ordinary operand node.
type elemCold struct {
	custom *coreplugins.CustomType
	vregs  []Reg
}

// elemKind tags a stack node.
type elemKind uint8

const (
	ekValue    elemKind = iota // a concrete value (const / reg / slot / local-or-global ref) — storage is live
	ekDeferred                 // an un-emitted operation with operand children
	ekBlock                    // structural control frame (block/loop/if)
	ekSkip                     // tombstone: condensed-away node, skipped in traversal
)

// elem is one node on the operand stack: a value, a deferred operation, or a
// control-frame marker. Deferred nodes carry their opcode and operand links.
type elem struct {
	// st is the variant payload. Concrete values use it as storage. Deferred
	// nodes reuse cval for two child IDs and aux for opcode plus tree depth;
	// those fields are otherwise dead for the variant. typ and the low metadata
	// bits retain their ordinary value meaning in both variants.
	st storage

	// Intrusive doubly-linked list (physical stack order).
	prev, next nodeID
}

const (
	elemKindShift = 6
	elemKindMask  = uint8(0x3 << elemKindShift)
	// Deferred nodes use the high byte of aux for their own source effects.
	// Child effects remain on their own nodes in physical Wasm order.
	deferredMayTrap     = uint32(1 << 24)
	deferredUnknown     = uint32(1 << 25)
	deferredEffectsMask = deferredMayTrap | deferredUnknown
)

func (e *elem) setDeferredOp(op wOp) {
	e.st.aux = e.st.aux&^0xff | uint32(op)
	if e.isDeferred() {
		e.st.aux = e.st.aux&^deferredEffectsMask | deferredEffectBits(op)
	}
}

func (e *elem) setDeferredDepth(depth int16) {
	e.st.aux = e.st.aux&0xff000000 | uint32(e.deferredOp()) | uint32(uint16(depth))<<8
}

type nodeID = shared.OperandID

const (
	nilNodeID      nodeID = 0
	sentinelNodeID        = shared.FirstOperandID
)

// maxDeferDepth caps deferred-tree height. condense() pins up to one register per
// level, so an unbounded left-spine (e.g. a long chain of variable shifts or
// adds) exhausts the register file. When a new node would exceed this, the deeper
// operand is condensed now, breaking the chain into register-sized segments. Set
// well under the neutral-register count so the segment always fits in one pass.
const maxDeferDepth = 6

const (
	defaultPendingNodes = 32
	maxPendingNodes     = 64
)

// stack is the operand stack: a sentinel-terminated doubly-linked list with a
// bump arena of elems (never freed mid-function; that matches single-pass usage
// and keeps temporary *elem views stable). Sub-default hints fill to a
// power-of-two total before doubling.
// At or above 256, growth fills to the next legacy cumulative boundary before
// resuming geometric chunks, so an underestimate cannot regress legacy retention.
type stack struct {
	first            []elem
	sidecar          *stackSidecar
	head             *elem
	freeHead         nodeID
	cur              uint16
	nextChunkCap     uint16
	nextGeometricCap uint16
	pendingDeferred  uint8
	maxPending       uint8
	rewindPending    bool
}

// stackSidecar holds overflow chunks, mapped arena ownership, and plugin values.
type stackSidecar struct {
	overflow [][]elem
	arena    *operandArena
	cold     []elemCold
}

const (
	defaultStackArenaCap = 256
	minStackArenaCap     = 16
	maxStackChunkCap     = 8192
)

type initialStackChunk [defaultStackArenaCap]elem

// One pointer-free chunk bounds idle retention independently of module size and
// compiler concurrency. Every slot is cleared by alloc before its next use.
var idleInitialStackChunk atomic.Pointer[initialStackChunk]

func newStack() *stack { return newStackWithCap(defaultStackArenaCap) }

func newStackWithCap(capHint int) *stack {
	s := &stack{}
	s.initWithCap(capHint)
	return s
}

// initWithCap initializes an empty stack without replacing its address. The
// function compiler may already hold an alias when fallback first needs it.
func (s *stack) initWithCap(capHint int) {
	s.initWithArena(capHint, nil)
}

func (s *stack) setElemCold(e *elem, custom *coreplugins.CustomType, vregs []Reg) {
	if e.st.cval == 0 {
		if s.sidecar == nil {
			s.sidecar = &stackSidecar{}
		}
		s.sidecar.cold = append(s.sidecar.cold, elemCold{})
		e.st.cval = int64(len(s.sidecar.cold))
	}
	*s.elemCold(e) = elemCold{custom: custom, vregs: vregs}
}

// finishFunction releases the suffix above the fixed worker-retention budget.
// The caller invokes it only after the function is complete and has severed
// scratch-owned node references. Keeping every chunk within the byte budget
// makes reuse independent of function ordering; giant overflow is ephemeral.
func (s *stack) finishFunction() (discarded uint64) {
	return s.finishFunctionWithLimit(shared.MaxRetainedStackArenaBytes)
}

func (s *stack) finishFunctionWithLimit(limit uint64) (discarded uint64) {
	elemBytes := uint64(unsafe.Sizeof(elem{}))
	retained, keep := uint64(0), 0
	count := s.chunkCount()
	for i := 0; i < count; i++ {
		chunkBytes := uint64(cap(*s.chunk(i))) * elemBytes
		if i != 0 && (retained >= limit || chunkBytes > limit-retained) {
			break
		}
		retained += chunkBytes
		keep = i + 1
	}
	if keep == count {
		return 0
	}
	for i := 0; i < keep; i++ {
		chunk := *s.chunk(i)
		clear(chunk[:cap(chunk)])
	}
	for i := keep - 1; i < len(s.sidecar.overflow); i++ {
		discarded += uint64(cap(s.sidecar.overflow[i])) * elemBytes
		s.sidecar.overflow[i] = nil
	}
	s.sidecar.overflow = s.sidecar.overflow[:keep-1]
	if arena := s.mappedArena(); arena != nil {
		end := 0
		for i := 0; i < keep; i++ {
			chunk := *s.chunk(i)
			end = max(end, shared.OperandChunkMappingEnd(arena.mapping, chunk[:cap(chunk)]))
		}
		arena.used = end
	}
	s.resetGrowthCaps()
	s.initSentinel()
	return discarded
}

func (s *stack) resetGrowthCaps() {
	next, geometric := stackArenaGrowthCaps(cap(s.first))
	s.nextChunkCap, s.nextGeometricCap = uint16(next), uint16(geometric)
	for i, count := 1, s.chunkCount(); i < count; i++ {
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
	}
}

func (s *stack) overflowID(address uintptr) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	for i := int(s.cur); i > 0; i-- {
		chunk := s.sidecar.overflow[i-1]
		offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(chunk)))
		if offset < uintptr(len(chunk))*nodeBytes {
			return shared.NewOperandID(i, int(offset/nodeBytes))
		}
	}
	panic("arm64: register owner outside the operand tape")
}

func (s *stack) oldestDeferredRoot() *elem {
	var oldest *elem
	for root := s.back(); root != nil; {
		if root.isDeferred() {
			oldest = root
		}
		root = s.prev(s.baseOfValentBlock(root))
		if root == s.head {
			break
		}
	}
	return oldest
}

// --- deferred-tree navigation (WARP: getFirstOperand / findBaseOfValentBlock) ---

// discardSimple erases a left operand whose value is no longer needed (x*0,
// x&0) — only for simple, resource-light elems: a deferred tree or a pending
// memRef keeps its node (the simplification is skipped) rather than growing a
// full recursive release path for a rare case.
func (f *zT1Body) discardSimple(left *elem) bool {
	if left.elemKind() != ekValue {
		return false
	}
	switch left.st.kind {
	case stConst, stLocalRef, stLocalReg, stGlobReg, stSlot:
		f.erase(left)
		return true
	case stReg:
		f.release(left.st.reg)
		f.erase(left)
		return true
	}
	return false
}
