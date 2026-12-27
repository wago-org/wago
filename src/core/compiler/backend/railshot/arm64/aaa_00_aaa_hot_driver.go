// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// body walks the function's expression bytecode once, driving the operand stack:
// leaves (const, local.get) push lazily, binary ops push deferred nodes, and
// sinks (local.set, drop, return) condense. This is the port of WARP's
// Frontend.cpp parseCodeSection opcode switch. Phase 0 covers the integer const/
// local/ALU subset needed to prove the pipeline end-to-end.
func (f *fn) body(code []byte) error {
	// Check necessary shape/helper conditions before entering cold recognizers.
	if len(code) >= 2 && code[0] == 0x03 && code[1] == 0x40 {
		if plan, ok := f.planAffineSum(code[2:]); ok {
			return f.emitAffineSum(plan, false)
		}
		if buildfeatures.GC != 0 && f.gcArrayHelpers {
			if plan, ok := f.planGCArraySum(code[2:]); ok {
				f.emitGCArraySum(plan)
			}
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
func (f *fn) bodyLoop(r *wasm.Reader, minCtrl int) error {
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
		if f.streamingReduction && f.s.head.prev == sentinelNodeID {
			f.wideReciprocalEnd = 0
			if done, err := f.tryStreamReduction(r); done || err != nil {
				if err != nil {
					return err
				}
				continue
			}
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

		if f.intervalControl && intervalRegionBoundary(op, f.intervalCalls) {
			if !f.clearIntervalCondition(op) {
				f.clearIntervalControlRegion()
			}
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
		f.prepareStoreForward(op)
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
			var guarded bool
			if op == 0x0d {
				guarded, err = f.tryGuardedDivRem(r)
			}
			if !guarded && err == nil {
				err = f.opBr(r, op == 0x0d)
			}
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
		if !f.usesCalls && (op == 0x1b || op == 0x22) {
			f.beginSelectGroup(r)
		}
	}
	if f.representationLimit != functionRepresentationOK {
		return f.representationError()
	}
	return nil
}

func (f *fn) emitIntegerValue(operation shared.IntOp, wide bool) {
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
func (f *fn) completeIntegerRun(r *wasm.Reader) {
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

func (f *fn) emitPlainStep(r *wasm.Reader, op byte, allowRun bool) error {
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
		forwarded := x32 < f.inlineForwardN
		if forwarded {
			x = f.inlineForward[x32]
		}
		if !forwarded && f.opt(optCountedLoopLatch) && !f.loopInterruptible() && (!f.usesCalls || f.inCallFreeLoop()) && len(f.ctrl) >= 2 && f.s.back() == nil {
			if done, err := f.tryCountedLoopLatch(r, int(x)); done || err != nil {
				return err
			}
		}
		var value *elem
		if !forwarded && len(f.intervalLast) != 0 {
			f.activateIntervalLocal(int(x), r.Offset(), true)
			if reg, ok := f.takeFinalIntervalGet(int(x), r.Offset()); ok {
				value = f.pushReg(reg, f.localType[x])
				value.st.setGCRoot(f.gcFrameLocal(int(x)))
				f.applyFactsForLocal(value, int(x))
				break
			}
		}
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
				if done, err := f.tryArithmeticTeeBranch(r, int(x)+f.localBase); done || err != nil {
					return err
				}
				if done, err := f.tryTeeCompareBrIf(r, int(x)+f.localBase); done || err != nil {
					return err
				}
			} else if ok && next == 0x20 {
				if f.tryFoldNewtonSqrt(r, int(x)+f.localBase) {
					return nil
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

func (f *fn) emitScalarMemory(r *wasm.Reader, op byte) error {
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
func (f *fn) trySelectLocalSet(r *wasm.Reader) (bool, error) {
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
func (f *fn) popValue() *elem {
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
	if len(f.intervalLast) != 0 && e.elemKind() == ekValue {
		x := -1
		switch e.st.kind {
		case stLocalReg:
			x = e.st.index()
		case stMemRef:
			x = e.st.memBorrow()
		}
		if x >= 0 && x < len(f.locals) {
			reg := f.locals[x].reg
			if reg != regNone && f.intervalOwner[reg] == x {
				f.materializeByType(e)
			}
		}
	}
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
func (f *fn) realizeLocalRefs(x int, skipFrom *elem) {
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

func (f *fn) setLocal(reader *wasm.Reader, x int, tee bool) {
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
	if reader != nil && len(f.intervalLast) != 0 {
		f.activateIntervalLocal(x, reader.Offset(), false)
	}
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
		f.rememberFPFrameStore(x, xmm, f64)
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
	f.rememberFrameStore(x, r)
	f.locals[x].state = lsMem
	if !tee {
		f.erase(e)
		f.release(r)
	}
}
