// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"os"
	"runtime"
	"unsafe"
)

// Preserve an independent stack copy of a pinned-local tee for an immediate
// predicate. Set WAGO_AMD64_TEE_SLOT_PREDICATE=0 to compare the original path.
var teeSlotPredicateEnabled = true

// body walks the function's expression bytecode once, driving the operand stack:
// leaves (const, local.get) push lazily, binary ops push deferred nodes, and
// sinks (local.set, drop, return) condense. This is the port of WARP's
// Frontend.cpp parseCodeSection opcode switch. Phase 0 covers the integer const/
// local/ALU subset needed to prove the pipeline end-to-end.
func (f *zT1Body) body(code []byte) error {
	if !f.coldLarge && buildfeatures.GC != 0 && gcInductionReductionsEnabled && f.nParams == 1 && !f.interruptible && f.localBase == 0 && len(f.customInstructions) == 0 {
		if f.gcI31Reduction(code) {
			return f.emitGCI31Reduction()
		}
		if typ, ok := f.gcStructReduction(code); ok {
			return f.emitGCStructReduction(typ)
		}
		if typ, length, ok := f.gcArrayReduction(code); ok {
			return f.emitGCArrayReduction(typ, length)
		}
		if typ, length, ok := f.gcArrayFillReduction(code); ok {
			return f.emitGCArrayReduction(typ, length)
		}
	}
	f.sc.bodyReader = wasm.ReaderFrom(code)
	return f.bodyLoop(&f.sc.bodyReader, 0)
}

func (f *zT1Body) setRepresentationLimit(limit functionRepresentationLimit) {
	if f.representationLimit == functionRepresentationOK {
		f.representationLimit = limit
	}
}

func (f *zT1Body) representationError() error {
	var field string
	switch f.representationLimit {
	case functionRepresentationReturnSite:
		field = "return-site branch chain"
	case functionRepresentationFrameEnd:
		field = "forward control-end offset"
	case functionRepresentationCallReloc:
		field = "call relocation"
	default:
		field = "unknown field"
	}
	return fmt.Errorf("amd64: function %s exceeds compact representation limit", field)
}

// bodyLoop drives the opcode switch until the control stack shrinks to minCtrl.
// The function body runs with minCtrl=0 (until the function frame's end). An
// inlined callee with control flow runs with minCtrl = the depth just below its
// synthetic frame, so its terminating `end` (which pops that frame) ends the loop
// and returns control to the caller's body.
func (f *zT1Body) bodyLoop(r *wasm.Reader, minCtrl int) error {
	for len(f.ctrl) > minCtrl {
		if !profileEnabled && minCtrl == 0 && !f.unreachable &&
			(f.s.rewindPending || f.s.logicalDepth == 0 && (f.s.cur != 0 || len(f.s.chunks[0]) >= defaultStackArenaCap)) {
			f.rewindOperandArena()
		}
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return err
		}
		if regallocCheckEnabled {
			checkNativeSourceBefore(f.zT1Fn, r.Offset()-1, op)
		}
		var previous profileOrigin
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			previous = f.enterProfileInstruction()
		}

		if !f.coldLarge || f.storeFwd.valid || f.gcResolved.valid || f.gcSubtypeProofN&gcFreshStructFactMode != 0 || f.gcLocalTypeFacts.n != 0 || f.gcPendingReference.valid() {
			if f.vectorRegion.enabled {
				f.vectorRegionBoundary(op)
			}
			if f.storeFwd.valid {
				f.prepareStoreForward(op)
			}
			if f.gcResolved.valid {
				if op == 0x04 {
					f.prepareGCPureIf(r, op, minCtrl)
				}
				f.prepareGCResolvedObject(op)
			}
			if f.gcSubtypeProofN&gcFreshStructFactMode != 0 {
				f.prepareGCFreshStructFact(op)
			}
			if f.gcLocalTypeFactsEnabled() && (f.gcPendingReference.valid() || f.gcLocalTypeFacts.n != 0) {
				f.prepareGCLocalTypeFacts(op)
			}
		}
		switch op {
		case 0x00: // unreachable
			if !f.unreachable {
				// Deferred operations before unreachable have already executed in
				// Wasm evaluation order and may trap (notably div/rem). Materialize
				// them before emitting the explicit unreachable trap; otherwise the
				// later trap incorrectly masks an earlier one.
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
				err = fmt.Errorf("amd64: try_table is disabled in this build")
			}
		case 0x05: // else
			err = f.opElse()
		case 0x0b: // end
			skipGCIfAllocationCast := len(f.ctrl) != 0 && f.ctrl[len(f.ctrl)-1].has(ctrlGCIfAllocationCast)
			err = f.opEnd()
			if err == nil && skipGCIfAllocationCast {
				if !consumeProvedGCIfAllocationCast(r) {
					err = fmt.Errorf("amd64: proved if-allocation cast changed before consumption")
				} else {
					f.stats.peep("gc-if-allocation-cast-elide")
				}
			}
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
				err = f.emitPlain(r, op)
			}
		}
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.switchProfileOrigin(previous)
		}

		if err != nil {
			return err
		}
		if regallocCheckEnabled {
			checkNativeSourceAfter(f.zT1Fn, r.Offset())
		}
	}
	if f.representationLimit != functionRepresentationOK {
		return f.representationError()
	}
	return nil
}

// Rewind only between top-level bytecode instructions. Live operands must
// already have canonical frame homes, and control frames that retain a tape
// pointer must keep their original record addresses.
func (f *zT1Body) rewindOperandArena() {
	s := f.s
	pending := s.rewindPending
	s.rewindPending = false
	if s.logicalDepth == 0 {
		if f.nonzeroCtrlHeights != 0 {
			return
		}
	} else {
		if !pending || !s.canonicalSlots || len(s.cold) != 0 || s.logicalDepth > 32 {
			return
		}
		for i := range f.ctrl {
			if f.ctrl[i].has(ctrlColdBaseTypes | ctrlIfDeferredPrefix) {
				return
			}
		}
	}
	for _, user := range f.regUser {
		if user != nil {
			return
		}
	}
	for _, user := range f.fregUser {
		if user != nil {
			return
		}
	}
	var frame [32]storage
	count := 0
	for node := s.next(s.head); node != s.head; node = s.next(node) {
		if count == len(frame) || !node.isValue() || node.st.kind != stSlot {
			return
		}
		frame[count] = node.st
		count++
	}
	if _, reserved := s.nodeMemory(); reserved > f.sc.nodeScratchPeak {
		f.sc.nodeScratchPeak = reserved
	}
	// Slots beyond these high-water marks have already been cleared.
	clear(f.tmpRoots[:f.tmpRootsWritten])
	clear(f.tmpBelow[:f.tmpBelowWritten])
	clear(f.tmpDeferred[:f.tmpDeferredWritten])
	f.tmpRootsWritten, f.tmpBelowWritten, f.tmpDeferredWritten = 0, 0, 0
	f.stats.peep("operand-arena-recycle")

	previousEnd := s.activeOperandMappingEnd()
	s.reset()
	for _, value := range frame[:count] {
		f.pushValue(value)
	}
	s.canonicalSlots = true
	if previousEnd != 0 {
		shared.ReleaseUnusedOperandPages(s.arena.Mapping(), s.activeOperandMappingEnd(), previousEnd)
	}
}

// Dense Wasm integer opcode families select the same lowering operations for
// both widths. Small tables share the lowering call sites and handler code.

// emitPlain lowers a single non-control opcode (leaves, arithmetic, memory,
// conversions). Called only when reachable; dead code is skipped by the body loop.
func (f *zT1Body) emitPlain(r *wasm.Reader, op byte) error {
	switch op {
	case 0x08: // throw
		if buildfeatures.ExceptionHandling == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.opThrow(r)
	case 0x0a: // throw_ref
		if buildfeatures.ExceptionHandling == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.opThrowRef()
	case 0x10: // call
		f.invalidateGCMutableLoadFacts()
		return f.callOp(r)
	case 0x11: // call_indirect
		f.invalidateGCMutableLoadFacts()
		return f.callIndirect(r)
	case 0x12: // return_call
		if buildfeatures.TailCall == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.invalidateGCResolvedObject()
		return f.returnCall(r)
	case 0x13: // return_call_indirect
		if buildfeatures.TailCall == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.invalidateGCResolvedObject()
		return f.returnCallIndirect(r)
	case 0x14: // call_ref
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.invalidateGCMutableLoadFacts()
		return f.callRef(r)
	case 0x15: // return_call_ref
		if buildfeatures.TailCall == 0 || buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.invalidateGCResolvedObject()
		return f.returnCallRef(r)

	case 0x1a: // drop
		f.dropValue()
	case 0x1b: // select
		if !f.coldLarge {
			if done, err := f.trySelectLocalSink(r); done || err != nil {
				return err
			}
		}
		f.emitSelect()
	case 0x1c: // select t (typed) — consume the declared result types
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		if err := wasm.SkipInstructionImmediate(r, op); err != nil {
			return err
		}
		f.emitSelect()

	case 0x41: // i32.const
		v, err := r.I32()
		if err != nil {
			return err
		}
		if !skipDroppedLiteral(r) {
			f.s.pushIntegerConstant(mtI32, int64(v))
		}
	case 0x42: // i64.const
		v, err := r.I64()
		if err != nil {
			return err
		}
		if !skipDroppedLiteral(r) {
			f.s.pushIntegerConstant(mtI64, v)
		}

	case 0x20: // local.get
		x32, err := r.U32()
		if err != nil {
			return err
		}
		x := uint32(int(x32) + f.localBase) // localBase remaps an inlined callee's locals; 0 otherwise
		if regallocCheckEnabled {
			checkNativeSourceGet(f.zT1Fn, x)
		}
		if !f.coldLarge && f.opt(optCountedLoopLatch) && (!f.interruptible || f.pollBeforeBodyOnly || f.linearSumLoopDepth == uint16(len(f.ctrl))) && !f.usesCalls && len(f.ctrl) >= 2 && f.depth() == 0 {
			if done, err := f.tryCountedLoopLatch(r, int(x)); done || err != nil {
				return err
			}
		}
		if buildfeatures.SIMD != 0 && f.localType[x] == mtV128 {
			immediateSIMD := false
			if next, ok := r.Peek(); ok && next == 0xfd {
				probe := *r
				_, _ = probe.Byte()
				if sub, err := probe.U32(); err == nil {
					// Exclude v128 producers (loads, const, splat, load_lane, load_zero)
					// that push a new v128 without consuming the forwarded top-of-stack.
					isProducer := sub <= 10 || sub == 12 || (sub >= 15 && sub <= 20) || (sub >= 84 && sub <= 87) || sub == 92 || sub == 93
					immediateSIMD = !isProducer
				}
			}
			if f.forwardV128Local(int(x), immediateSIMD) {
				break
			}
		}
		f.pushPlainLocalGet(x)
		if fact, ok := f.loadGCLocalTypeFact(int(x)); ok {
			f.gcPendingReference = fact
		}
	case 0x21, 0x22: // local.set / local.tee
		x, err := r.U32()
		if err != nil {
			return err
		}
		written := int(x) + f.localBase
		if written >= 0 && written < 64 {
			f.localWritten |= 1 << written
		}
		// An adjacent get of the same i32 local has tee's stack
		// effect. Keep the value available to its consumer without generating a
		// second local read. i64 is excluded because reference locals share its
		// machine type and their gets publish exact GC-root metadata. Regional
		// locals retain their event-driven lifetime.
		isConstSet := false
		var constSetVal int64
		if uint(written) < 64 && f.sc != nil && !f.gcFrameLocal(written) && uint(written) < uint(len(f.localType)) {
			if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
				if typ := f.localType[written]; top.st.typ == typ && (typ == mtI32 || typ == mtI64) {
					isConstSet = true
					constSetVal = top.st.cval
				}
			}
		}
		if op == 0x21 && setGetTeeFoldEnabled &&
			(f.localType[written] == mtI32 || f.localType[written] == mtF32 || f.localType[written] == mtF64) {
			look := *r
			if next, ok := look.Peek(); ok && next == 0x20 {
				_, _ = look.Byte()
				if got, err := look.U32(); err == nil && got == x {
					fact := f.gcPendingReference
					f.setLocal(r, written, true)
					if isConstSet {
						f.localConstMask |= uint64(1) << uint(written)
						f.sc.localConstVal[written] = uint64(constSetVal)
					}
					f.storeGCLocalTypeFact(written, fact)
					if err := r.JumpTo(look.Offset()); err != nil {
						return err
					}
					f.stats.peep("local-set-get-tee")
					break
				}
			}
		}
		fact := f.gcPendingReference
		f.setLocal(r, written, op == 0x22) // localBase remaps an inlined callee's locals; 0 otherwise
		if isConstSet {
			f.localConstMask |= uint64(1) << uint(written)
			f.sc.localConstVal[written] = uint64(constSetVal)
		}
		f.storeGCLocalTypeFact(written, fact)
		if op == 0x21 {
			f.gcPendingReference = gcReferenceTypeFact{}
		}
		if op == 0x22 {
			f.tryByteSwapAfterTee(r, written)
		}
	case 0x23: // global.get
		return f.globalGet(r)
	case 0x24: // global.set
		return f.globalSet(r)
	case 0x25: // table.get
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.tableGet(r)
	case 0x26: // table.set
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.tableSet(r)

	// Integer comparisons and arithmetic share their decoded source semantics.
	case 0x45, 0x50, 0x67, 0x68, 0x69, 0x79, 0x7a, 0x7b:
		operation, wide := shared.DecodeIntegerOpcode(op)
		typ := mtI32
		if wide {
			typ = mtI64
		}
		f.pushUnOp(wOp(operation), typ)
	case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x51, 0x52,
		0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x6a, 0x6b, 0x6c, 0x6d,
		0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x7c,
		0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88,
		0x89, 0x8a:
		operation, wide := shared.DecodeIntegerOpcode(op)
		typ := mtI32
		if wide {
			typ = mtI64
		}
		f.pushBinOp(wOp(operation), typ)

	// linear memory: loads
	case 0x28: // i32.load
		if err := f.memLoad(r, 4, false, false); err != nil {
			return err
		}
	case 0x29: // i64.load
		if err := f.memLoad(r, 8, false, true); err != nil {
			return err
		}
	case 0x2c: // i32.load8_s
		if err := f.memLoad(r, 1, true, false); err != nil {
			return err
		}
	case 0x2d: // i32.load8_u
		if err := f.memLoad(r, 1, false, false); err != nil {
			return err
		}
	case 0x2e: // i32.load16_s
		if err := f.memLoad(r, 2, true, false); err != nil {
			return err
		}
	case 0x2f: // i32.load16_u
		if err := f.memLoad(r, 2, false, false); err != nil {
			return err
		}
	case 0x30: // i64.load8_s
		if err := f.memLoad(r, 1, true, true); err != nil {
			return err
		}
	case 0x31: // i64.load8_u
		if err := f.memLoad(r, 1, false, true); err != nil {
			return err
		}
	case 0x32: // i64.load16_s
		if err := f.memLoad(r, 2, true, true); err != nil {
			return err
		}
	case 0x33: // i64.load16_u
		if err := f.memLoad(r, 2, false, true); err != nil {
			return err
		}
	case 0x34: // i64.load32_s
		if err := f.memLoad(r, 4, true, true); err != nil {
			return err
		}
	case 0x35: // i64.load32_u
		if err := f.memLoad(r, 4, false, true); err != nil {
			return err
		}

	// linear memory: stores
	case 0x36: // i32.store
		if err := f.memStore(r, 4); err != nil {
			return err
		}
	case 0x37: // i64.store
		if err := f.memStore(r, 8); err != nil {
			return err
		}
	case 0x3a: // i32.store8
		if err := f.memStore(r, 1); err != nil {
			return err
		}
	case 0x3b: // i32.store16
		if err := f.memStore(r, 2); err != nil {
			return err
		}
	case 0x3c: // i64.store8
		if err := f.memStore(r, 1); err != nil {
			return err
		}
	case 0x3d: // i64.store16
		if err := f.memStore(r, 2); err != nil {
			return err
		}
	case 0x3e: // i64.store32
		if err := f.memStore(r, 4); err != nil {
			return err
		}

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
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt8, mtI32)
	case 0xc1: // i32.extend16_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt16, mtI32)
	case 0xc2: // i64.extend8_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt8, mtI64)
	case 0xc3: // i64.extend16_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt16, mtI64)
	case 0xc4: // i64.extend32_s
		if buildfeatures.SignExtensionOps == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.pushUnOp(opSExt32, mtI64)

	// --- floating point ---
	case 0x43: // f32.const
		bits, err := r.LEU32()
		if err != nil {
			return err
		}
		if !skipDroppedLiteral(r) {
			f.fconst(uint64(bits), mtF32)
		}
	case 0x44: // f64.const
		bits, err := r.LEU64()
		if err != nil {
			return err
		}
		if !skipDroppedLiteral(r) {
			f.fconst(bits, mtF64)
		}

	case 0x2a: // f32.load
		return f.fload(r, false)
	case 0x2b: // f64.load
		return f.fload(r, true)
	case 0x38: // f32.store
		return f.fstore(r, false)
	case 0x39: // f64.store
		return f.fstore(r, true)

	// f32 comparisons
	case 0x5b:
		f.fcmpNext(r, opEq, false)
	case 0x5c:
		f.fcmpNext(r, opNe, false)
	case 0x5d:
		f.fcmpNext(r, opLtS, false)
	case 0x5e:
		f.fcmpNext(r, opGtS, false)
	case 0x5f:
		f.fcmpNext(r, opLeS, false)
	case 0x60:
		f.fcmpNext(r, opGeS, false)
	// f64 comparisons
	case 0x61:
		f.fcmpNext(r, opEq, true)
	case 0x62:
		f.fcmpNext(r, opNe, true)
	case 0x63:
		f.fcmpNext(r, opLtS, true)
	case 0x64:
		f.fcmpNext(r, opGtS, true)
	case 0x65:
		f.fcmpNext(r, opLeS, true)
	case 0x66:
		f.fcmpNext(r, opGeS, true)

	// f32 unary/binary
	case 0x8b:
		if done, err := f.tryFsignLocalSet(r, false, false); done || err != nil {
			return err
		}
		f.fabs(false)
	case 0x8c:
		if done, err := f.tryFsignLocalSet(r, false, true); done || err != nil {
			return err
		}
		f.fneg(false)
	case 0x8d:
		f.fround(false, roundCeil)
	case 0x8e:
		f.fround(false, roundFloor)
	case 0x8f:
		f.fround(false, roundTrunc)
	case 0x90:
		f.fround(false, roundNearest)
	case 0x91:
		f.fsqrt(false)
	case 0x92:
		if done, err := f.tryFbinLocalSet(r, 0x58, false); done || err != nil {
			return err
		}
		f.fbin(0x58, false)
	case 0x93:
		if done, err := f.tryFbinLocalSet(r, 0x5C, false); done || err != nil {
			return err
		}
		f.fbin(0x5C, false)
	case 0x94:
		if done, err := f.tryFbinLocalSet(r, 0x59, false); done || err != nil {
			return err
		}
		f.fbin(0x59, false)
	case 0x95:
		if done, err := f.tryFbinLocalSet(r, 0x5E, false); done || err != nil {
			return err
		}
		f.fbin(0x5E, false)
	case 0x96:
		f.fminmax(false, false)
	case 0x97:
		f.fminmax(false, true)
	case 0x98:
		if done, err := f.tryFcopysignLocalSet(r, false); done || err != nil {
			return err
		}
		f.fcopysign(false)
	// f64 unary/binary
	case 0x99:
		if done, err := f.tryFsignLocalSet(r, true, false); done || err != nil {
			return err
		}
		f.fabs(true)
	case 0x9a:
		if done, err := f.tryFsignLocalSet(r, true, true); done || err != nil {
			return err
		}
		f.fneg(true)
	case 0x9b:
		f.fround(true, roundCeil)
	case 0x9c:
		f.fround(true, roundFloor)
	case 0x9d:
		f.fround(true, roundTrunc)
	case 0x9e:
		f.fround(true, roundNearest)
	case 0x9f:
		f.fsqrt(true)
	case 0xa0:
		if done, err := f.tryFbinLocalSet(r, 0x58, true); done || err != nil {
			return err
		}
		f.fbin(0x58, true)
	case 0xa1:
		if done, err := f.tryFbinLocalSet(r, 0x5C, true); done || err != nil {
			return err
		}
		f.fbin(0x5C, true)
	case 0xa2:
		if done, err := f.tryFbinLocalSet(r, 0x59, true); done || err != nil {
			return err
		}
		f.fbin(0x59, true)
	case 0xa3:
		if done, err := f.tryFbinLocalSet(r, 0x5E, true); done || err != nil {
			return err
		}
		f.fbin(0x5E, true)
	case 0xa4:
		f.fminmax(true, false)
	case 0xa5:
		f.fminmax(true, true)
	case 0xa6:
		if done, err := f.tryFcopysignLocalSet(r, true); done || err != nil {
			return err
		}
		f.fcopysign(true)

	// float→int truncation (trapping)
	case 0xa8:
		f.f2iTrunc(false, false, true) // i32.trunc_f32_s
	case 0xa9:
		f.f2iTrunc(false, false, false) // i32.trunc_f32_u
	case 0xaa:
		f.f2iTrunc(false, true, true) // i32.trunc_f64_s
	case 0xab:
		f.f2iTrunc(false, true, false) // i32.trunc_f64_u
	case 0xae:
		f.f2iTrunc(true, false, true) // i64.trunc_f32_s
	case 0xaf:
		f.f2iTrunc(true, false, false) // i64.trunc_f32_u
	case 0xb0:
		f.f2iTrunc(true, true, true) // i64.trunc_f64_s
	case 0xb1:
		f.f2iTrunc(true, true, false) // i64.trunc_f64_u

	// int→float conversion
	case 0xb2:
		f.i2f(false, false) // f32.convert_i32_s
	case 0xb3:
		f.i2fU(false, false) // f32.convert_i32_u
	case 0xb4:
		f.i2f(false, true) // f32.convert_i64_s
	case 0xb5:
		f.i2fU(false, true) // f32.convert_i64_u
	case 0xb6:
		f.fdemote() // f32.demote_f64
	case 0xb7:
		f.i2f(true, false) // f64.convert_i32_s
	case 0xb8:
		f.i2fU(true, false) // f64.convert_i32_u
	case 0xb9:
		f.i2f(true, true) // f64.convert_i64_s
	case 0xba:
		f.i2fU(true, true) // f64.convert_i64_u
	case 0xbb:
		f.fpromote() // f64.promote_f32

	// reinterpret
	case 0xbc:
		f.reinterpretFloatToInt(false) // i32.reinterpret_f32
	case 0xbd:
		f.reinterpretFloatToInt(true) // i64.reinterpret_f64
	case 0xbe:
		f.reinterpretIntToFloat(false) // f32.reinterpret_i32
	case 0xbf:
		f.reinterpretIntToFloat(true) // f64.reinterpret_i64

	case 0xd0: // ref.null
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.refNull(r)
	case 0xd1: // ref.is_null
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.refIsNull()
	case 0xd2: // ref.func
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.refFunc(r)
	case 0xd3: // ref.eq
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.refEq()
	case 0xd4: // ref.as_non_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		f.refAsNonNull()
	case 0xd5: // br_on_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.brOnNull(r)
	case 0xd6: // br_on_non_null
		if buildfeatures.TypedFunctionReferences == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.brOnNonNull(r)
	case 0xfb: // GC/reference proposal opcodes
		if buildfeatures.GC == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFB(r)
	case 0xfc: // misc (multi-byte) opcodes
		if buildfeatures.BulkMemoryOperations|buildfeatures.ReferenceTypes|buildfeatures.NonTrappingFloatToIntConversion|buildfeatures.WideArithmetic == 0 {
			return fmt.Errorf("0xFC opcode family is disabled in this build")
		}
		return f.emitFC(r)
	case 0xfd: // SIMD
		if buildfeatures.SIMD == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFD(r)
	case 0xfe: // threads and atomics
		if buildfeatures.Threads == 0 {
			return fmt.Errorf("amd64: opcode 0x%02x is disabled in this build", op)
		}
		return f.emitFE(r)

	default:
		return fmt.Errorf("amd64: unsupported opcode 0x%02x", op)
	}
	return nil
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
		return fmt.Errorf("amd64: unsupported 0xFC opcode %d", sub)
	}
	return nil
}

// popValue removes the top valent block from the stack as a concrete value,
// condensing a deferred node first. The returned elem's storage is live.
func (f *zT1Body) popValue() *elem {
	e := f.s.back()
	if e.isDeferred() {
		f.condense(e, regNone)
	}
	// A detached deferred load keeps its address live until its consumer emits.
	if regallocCheckEnabled && e.st.kind == stMemRef {
		f.s.erase(e)
		return e
	}
	f.erase(e)
	return e
}

func (f *zT1Body) tryFbinLocalSet(r *wasm.Reader, memOp byte, f64 bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 2, func(dst Reg) { f.fbinInto(dst, memOp, f64) }, "float-local-sink")
}

func (f *zT1Body) tryFsignLocalSet(r *wasm.Reader, f64, neg bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 1, func(dst Reg) {
		if neg {
			f.fsignInto(dst, 0x57, fSignMask64, fSignMask32, f64)
		} else {
			f.fsignInto(dst, 0x54, fMagMask64, fMagMask32, f64)
		}
	}, "float-sign-local-sink")
}

func (f *zT1Body) tryFcopysignLocalSet(r *wasm.Reader, f64 bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 2, func(dst Reg) { f.fcopysignInto(dst, f64) }, "float-copysign-local-sink")
}

// Realize old references before overwriting the local, leaving the current
// scalar inputs available to read in place even when they alias the destination.
func (f *zT1Body) tryFscalarLocalSet(r *wasm.Reader, f64 bool, arity int, emit func(Reg), stat string) (bool, error) {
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
	f.invalidateBoundsCertFor(1, uint32(x))
	right := f.s.back()
	if right == nil {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	left := right
	if arity == 2 {
		left = f.s.prev(f.s.baseOfValentBlock(right))
	}
	f.realizeLocalRefs(x, left)
	f.evictRelinquishedFReg(pr)
	emit(pr)
	f.markLocalDirty(x)
	f.stats.peep(stat)
	if op == 0x22 {
		f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
	}
	return true, nil
}

var selectLocalSinkEnabled = true

// trySelectLocalSink coalesces a conditional assignment into its pinned local
// when one alternative is the local's current value. Both alternatives and the
// predicate are still evaluated before the local changes.
func (f *zT1Body) trySelectLocalSink(r *wasm.Reader) (bool, error) {
	if !selectLocalSinkEnabled || profileEnabled {
		return false, nil
	}
	op, ok := r.Peek()
	if !ok || op != 0x21 && op != 0x22 {
		return false, nil
	}
	look := *r
	_, _ = look.Byte()
	idx, err := look.U32()
	if err != nil {
		return false, nil
	}
	x := int(idx) + f.localBase
	pr, isFloat, pinned := f.pinReg(x)
	if !pinned || isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 || pr == RAX || pr == RDX || pr == RCX {
		return false, nil
	}
	cond := f.s.back()
	if !isFusableCompare(cond) || cond.valueType().isFloat() {
		return false, nil
	}
	b := f.s.prev(f.s.baseOfValentBlock(cond))
	if b == f.s.head {
		return false, nil
	}
	a := f.s.prev(f.s.baseOfValentBlock(b))
	if a == f.s.head || rootMachineType(a) != mtI32 || rootMachineType(b) != mtI32 || a.st.hasGCRoot() || b.st.hasGCRoot() {
		return false, nil
	}
	isTarget := func(e *elem) bool {
		return e.isValue() && e.st.kind == stLocalReg && e.st.aux == uint32(x) && e.st.reg == pr
	}
	if isTarget(a) == isTarget(b) {
		return false, nil
	}
	// Only coalesce when the predicate already depends on the destination.
	// Otherwise the conditional move introduces a new dependency on its old
	// value, which can lengthen an independent chain of conditional updates.
	if (cond.child0ID() == 0 || !isTarget(f.s.child0(cond))) && (cond.child1ID() == 0 || !isTarget(f.s.child1(cond))) {
		return false, nil
	}
	// An immediate still needs a temporary register for CMOV. Leave it to the
	// ordinary selector, which can choose the register holding the alternative.
	other := b
	useTrue := false
	if isTarget(b) {
		other, useTrue = a, true
	}
	if other.isValue() && other.st.kind == stConst {
		return false, nil
	}
	// Prefer coalescing an actual comparison of the two alternatives. This
	// retains the ordinary lowering for independent conditional assignments.
	sameValue := func(x, y *elem) bool {
		if x == nil || y == nil || !x.isValue() || !y.isValue() {
			return false
		}
		switch x.st.kind {
		case stLocalReg, stLocalRef:
			return (y.st.kind == stLocalReg || y.st.kind == stLocalRef) && x.st.aux == y.st.aux
		case stReg:
			return y.st.kind == stReg && x.st.reg == y.st.reg
		}
		return false
	}
	if !sameValue(other, f.s.child0(cond)) && !sameValue(other, f.s.child1(cond)) {
		return false, nil
	}
	// Select already has to resolve earlier traps before lowering its condition.
	// Preserve any older borrowed references to x before overwriting its home.
	f.materializeTrapsBefore(cond)
	f.realizeLocalRefs(x, f.s.baseOfValentBlock(a))
	savedReserved, savedPinned := f.reserved, f.pinned
	f.reserved = f.reserved.add(pr)
	f.pinned = f.pinned.add(pr)
	otherReg, owned := f.materializeSelectReadBranch(other, mtI32)
	if !owned {
		f.reserved = f.reserved.add(otherReg)
	}
	f.pinned = f.pinned.add(otherReg)
	cc := f.condenseToFlags(cond)
	if !useTrue {
		cc = invertCond(cc)
	}
	f.a.Cmovcc(cc, pr, otherReg, false)
	f.pinned, f.reserved = savedPinned, savedReserved
	if owned {
		f.release(otherReg)
	}
	f.erase(b)
	f.erase(a)
	f.pushReg(pr, mtI32)
	*r = look
	if x < 64 {
		f.localWritten |= 1 << uint(x)
	}
	f.setLocal(r, x, op == 0x22)
	f.stats.peep("select-local-sink")
	return true, nil
}

// emitSelect lowers `select`: result = cond != 0 ? a : b, where the operand
// stack holds a, then b, then cond on top. Lowered to test + cmove (if cond == 0,
// move b into a). Materialized eagerly (select is a sink for its operands).
func (f *zT1Body) emitSelect() {
	// Wasm evaluates a, b, and cond in that order, including the unselected
	// branch. Force earlier traps before either select path evaluates cond;
	// otherwise a condition's divide-by-zero can hide a branch's overflow.
	f.materializeTrapsBefore(f.s.back())
	if f.tryPureExpensiveSelect() {
		return
	}
	// Comparisons and constant masks can feed CMOV directly. Emit their CMP
	// or TEST after both alternatives, keeping its flags live for the select.
	if top := f.s.back(); (isFusableCompare(top) && !top.valueType().isFloat() || f.s.isMaskedI32Condition(top)) && f.trySelectOnFlags(top) {
		return
	}
	// Keep all operands linked until their deferred work is complete. Div/rem
	// reclaim RAX/RDX and shifts/rotates reclaim RCX even if allocator pins are
	// set, updating the displaced elem to stSlot. A cached register number is
	// then stale. Linking also keeps that slot visible to curSpillSlot, so later
	// spills cannot overwrite it before the operand is reloaded.
	cond := f.s.back()
	b := f.s.prev(f.s.baseOfValentBlock(cond))
	a := f.s.prev(f.s.baseOfValentBlock(b))
	at, bt := rootMachineType(a), rootMachineType(b)
	gcRoot := a.st.hasGCRoot() || b.st.hasGCRoot()
	// A read-only condition in a stable local register can be tested directly.
	// Reserve it while branch expressions are realized, just like a borrowed
	// CMOV source; fixed-role registers can be reclaimed by those expressions.
	savedReserved, savedPinned := f.reserved, f.pinned
	// Keep the extra reservation for a select whose first arm still needs
	// expression lowering; simple alternatives are cheaper to materialize
	// through the ordinary path without extending a pinned register's lifetime.
	borrowCond := selectConditionBorrowEnabled && selectReadBorrowEnabled && a.isDeferred() && !at.isFloat() && !bt.isFloat() && !at.isV128() && !bt.isV128() && selectReadBorrowable(cond)
	if borrowCond {
		f.reserved = f.reserved.add(cond.st.reg)
		f.pinned = f.pinned.add(cond.st.reg)
		f.stats.peep("select-condition-read-borrow")
	} else {
		f.materialize(cond) // Resolve the condition; recover its register later.
	}

	// XMM operands have no cmov, so branch. Scalar floats use scalar moves;
	// v128 uses a full-vector copy. Integer operands use cmov.
	aV128 := at.isV128()
	bV128 := bt.isV128()
	if aV128 || bV128 {
		aX := f.materializeV128(a)
		f.fpinned = f.fpinned.add(aX)
		bX := f.materializeV128(b)
		// Condition recovery may allocate a GP register by realizing a pending
		// load into XMM. Protect both vectors from that XMM allocation.
		f.fpinned = f.fpinned.add(bX)
		condReg := f.materialize(cond)
		f.a.TestSelf(condReg, false)
		skip := f.a.JccPlaceholder(condNE) // cond != 0 → keep a
		f.mov128(aX, bX)                   // cond == 0 → a = b (all 128 bits)
		f.a.PatchRel32(skip, f.a.Len())
		f.fpinned = f.fpinned.remove(aX)
		f.fpinned = f.fpinned.remove(bX)
		f.releaseF(bX)
		f.release(condReg)
		f.erase(cond)
		f.erase(b)
		f.erase(a)
		f.pushVReg(aX)
		return
	}

	aFloat := at.isFloat()
	bFloat := bt.isFloat()
	if aFloat || bFloat {
		typ := at
		if !typ.isFloat() {
			typ = bt
		}
		f64 := typ == mtF64
		aX := f.materializeF(a)
		f.fpinned = f.fpinned.add(aX)
		bX := f.materializeF(b)
		// As for v128, condition recovery can allocate XMM scratch for a load.
		f.fpinned = f.fpinned.add(bX)
		condReg := f.materialize(cond)
		f.a.TestSelf(condReg, false)
		skip := f.a.JccPlaceholder(condNE) // cond != 0 → keep a
		f.a.FMov(aX, bX, f64)              // cond == 0 → a = b
		f.a.PatchRel32(skip, f.a.Len())
		f.fpinned = f.fpinned.remove(aX)
		f.fpinned = f.fpinned.remove(bX)
		f.releaseF(bX)
		f.release(condReg)
		f.erase(cond)
		f.erase(b)
		f.erase(a)
		f.pushFReg(aX, typ)
		return
	}

	w := at.is64() || bt.is64()
	// Finish both branch trees before caching registers: a can reclaim b's or
	// cond's register. The second materialize(b) reloads a displaced b; cond is
	// recovered last. At that point only plain values remain, so allocator pins
	// protect a and b while a reload obtains the condition's final register.
	bReg, bOwned := regNone, true
	if selectCmovReadBorrowEnabled && selectReadBorrowEnabled && selectReadBorrowable(b) {
		bReg, bOwned = f.materializeSelectReadBranch(b, bt)
		// Reserve the borrowed arm before a's deferred work can reclaim its
		// register. Fixed-role registers are excluded from this admission.
		f.reserved = f.reserved.add(bReg)
		f.pinned = f.pinned.add(bReg)
		f.stats.peep("select-cmov-read-borrow")
	} else {
		f.materialize(b)
	}
	aReg := f.materialize(a)
	f.pinned = f.pinned.add(aReg)
	if bOwned {
		bReg = f.materialize(b)
	}
	f.pinned = f.pinned.add(bReg)
	condReg := cond.st.reg
	if !borrowCond {
		condReg = f.materialize(cond)
	}
	f.stats.peep("select-cmov")
	f.a.TestSelf(condReg, false)
	f.a.Cmovcc(condE, aReg, bReg, w) // cond == 0 → a = b
	f.pinned = savedPinned
	f.reserved = savedReserved
	if !borrowCond {
		f.release(condReg)
	}
	if bOwned {
		f.release(bReg)
	}
	f.erase(cond)
	f.erase(b)
	f.erase(a)
	result := f.pushReg(aReg, mtI32OrWide(w))
	f.setStackGCRoot(result, gcRoot)
}

func mtI32OrWide(wide bool) machineType {
	if wide {
		return mtI64
	}
	return mtI32
}

// trySelectOnFlags lowers `select` on the CMP/TEST flags of a fused condition
// (cond, the top operand). It owns the result register and may borrow the
// alternative, emits the compare's CMP (which sets the flags last), and CMOVs —
// no SETcc/TEST. Returns false (leaving the operand stack untouched) when the
// branches are not both integer (floats/v128 have no CMOV) or the block shape is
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
	if at.isFloat() || at.isV128() || bt.isFloat() || bt.isV128() {
		return false
	}
	w := at.is64() || bt.is64()
	gcRoot := (aRoot.isValue() && aRoot.st.hasGCRoot()) || (bRoot.isValue() && bRoot.st.hasGCRoot())
	// Specialize constant {0, 1} / {1, 0} / {0, -1} / {-1, 0} arms into
	// SETcc (+ optional NEG), eliminating two constant materializations + CMOV.
	if !gcRoot && aRoot.isValue() && bRoot.isValue() && aRoot.st.kind == stConst && bRoot.st.kind == stConst {
		av, bv := aRoot.st.cval, bRoot.st.cval
		if !w {
			av = int64(int32(av))
			bv = int64(int32(bv))
		}
		var invert, negate, matched bool
		switch {
		case av == 1 && bv == 0:
			matched = true
		case av == 0 && bv == 1:
			matched = true
			invert = true
		case av == -1 && bv == 0:
			matched = true
			negate = true
		case av == 0 && bv == -1:
			matched = true
			invert = true
			negate = true
		}
		if matched {
			fixedGP := regMask(0).add(RAX).add(RDX).add(RCX)
			if dst := f.allocRegOrNone(fixedGP); dst != regNone {
				savedReserved := f.reserved
				f.reserved = f.reserved.add(dst)
				f.pinned = f.pinned.add(dst)
				masked := f.s.isMaskedI32Condition(cond)
				cc := f.condenseToFlags(cond)
				if invert {
					cc = invertCond(cc)
				}
				f.a.SetccReg(cc, dst)
				if negate {
					f.a.Neg(dst, w)
				}
				f.pinned = f.pinned.remove(dst)
				f.reserved = savedReserved
				if masked {
					f.stats.peep("select-mask-flags")
				}
				f.stats.peep("select-flags")
				f.stats.peep("select-flags-const")
				f.erase(bRoot)
				f.erase(aRoot)
				f.pushReg(dst, mtI32OrWide(w))
				return true
			}
		}
	}
	// Prepare both branches BEFORE the compare: their loads
	// clobber flags harmlessly (the CMP comes after and sets them cleanly). Keep them
	// out of x86's fixed-role registers: nested div/rem and shifts reclaim RAX/RDX/RCX
	// even when ordinary allocator pins are set, so caching one of those register
	// numbers across condenseToFlags would make the CMOV read a clobbered value.
	aReg := f.materializeSelectBranch(aRoot, at)
	f.pinned = f.pinned.add(aReg)
	savedReserved := f.reserved
	bReg, bOwned := f.materializeSelectReadBranch(bRoot, bt)
	if !bOwned {
		f.reserved = f.reserved.add(bReg)
	}
	f.pinned = f.pinned.add(bReg)
	masked := f.s.isMaskedI32Condition(cond)
	cc := f.condenseToFlags(cond) // emits CMP/TEST last and consumes the condition
	if masked {
		f.stats.peep("select-mask-flags")
	}
	f.stats.peep("select-flags")
	f.a.Cmovcc(invertCond(cc), aReg, bReg, w) // cond false → a = b
	f.pinned = f.pinned.remove(aReg)
	f.pinned = f.pinned.remove(bReg)
	f.reserved = savedReserved
	if bOwned {
		f.release(bReg)
	}
	f.erase(bRoot)
	f.erase(aRoot)
	result := f.pushReg(aReg, mtI32OrWide(w))
	f.setStackGCRoot(result, gcRoot)
	return true
}

// Default only on the platform qualified with native corpus measurements.
var selectReadBorrowEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_SELECT_READ_BORROW") != "0"

var selectConditionBorrowEnabled = true

// Keep ordinary CMOV borrowing independently reversible during qualification.
var selectCmovReadBorrowEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_SELECT_CMOV_READ_BORROW") != "0"

func selectReadBorrowable(e *elem) bool {
	return e.isValue() && (e.st.kind == stLocalReg || e.st.kind == stGlobReg) &&
		e.st.reg != RAX && e.st.reg != RDX && e.st.reg != RCX
}

// CMOV reads its alternative without modifying it. A borrowed source must
// survive predicate lowering, including nested fixed-register operations.
func (f *zT1Body) materializeSelectReadBranch(e *elem, typ machineType) (Reg, bool) {
	if selectReadBorrowEnabled && selectReadBorrowable(e) {
		f.stats.peep("select-read-borrow")
		return e.st.reg, false
	}
	return f.materializeSelectBranch(e, typ), true
}

func (f *zT1Body) materializeSelectBranch(e *elem, typ machineType) Reg {
	r := f.materialize(e)
	if r != RAX && r != RDX && r != RCX {
		return r
	}
	safe := f.allocReg(maskOf(RAX, RDX, RCX))
	f.moveInt(safe, r, typ)
	f.release(r)
	f.occupy(e, safe)
	return safe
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
	if f.s.pendingEffects&pendingLocalRef == 0 {
		return
	}
	// skipFrom (non-nil) marks the base of the value-being-set's valent block for
	// an in-place self-update (`local.set $x (binop (local.get $x) …)`): refs to x
	// inside that block are consumed directly into x's register by condenseInto, so
	// realizing them here would force the wasteful copy-out + copy-back. Refs BELOW
	// it still need x's pre-set value and are realized.
	for e := f.s.next(f.s.head); e != f.s.head; {
		if e == skipFrom {
			break
		}
		next := f.s.next(e)
		switch {
		case e.isValue() && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux == uint32(x):
			// Capturing an i32 local emits a 32-bit load or move. Its owned
			// copy has a zero upper half even if the original local is later
			// overwritten, so retain that fact with the captured value.
			cleanI32 := e.st.typ == mtI32
			var extent int32
			if capturedBoundsEnabled && cleanI32 && f.boundsFacts && !f.guardMode {
				extent = f.boundsCertExtent(1, uint32(x))
			}
			f.materializeByType(e)
			// This register is a snapshot of the pre-assignment value, not a
			// continuing alias of the local. Do not let a later GC access reuse a
			// raw-address certificate for the local's newly assigned value.
			if e.isValue() && e.st.kind == stReg {
				e.st.aux = 0
			}
			if extent > 0 && e.st.kind == stReg {
				e.st.cval = int64(extent)
				e.st.meta |= uint8(storageCapturedBounds)
			}
			if cleanI32 {
				e.st.setValueFacts(e.st.valueFacts() | factUpper32Zero)
			}
		case e.isValue() && e.st.kind == stMemRef && e.st.memBorrow() == x:
			// A deferred load addressing through x's pinned register: emit it
			// before x is overwritten.
			f.materializeByType(e)
		case e.isDeferred() && f.s.subtreeRefsLocal(e, x):
			f.condense(e, regNone)
		}
		e = next
	}
}

// subtreeRefsLocal reports whether the valent block rooted at e reads local x.
func (s *stack) subtreeRefsLocal(e *elem, x int) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux == uint32(x)
	}
	if e.isDeferred() {
		return s.subtreeRefsLocal(s.child0(e), x) || s.subtreeRefsLocal(s.child1(e), x)
	}
	return false
}

func (f *zT1Body) v128TeeOverwritten(r *wasm.Reader, x int) bool {
	save := r.Offset()
	defer func() { _ = r.JumpTo(save) }()
	readLocal := func(op byte) bool {
		got, err := r.Byte()
		if err != nil || got != op {
			return false
		}
		idx, err := r.U32()
		return err == nil && int(idx)+f.localBase == x
	}
	readSIMD := func(want uint32) bool {
		prefix, err := r.Byte()
		if err != nil || prefix != 0xfd {
			return false
		}
		sub, err := r.U32()
		return err == nil && sub == want
	}
	readOverwrite := func() bool {
		op, err := r.Byte()
		if err != nil || (op != 0x21 && op != 0x22) {
			return false
		}
		idx, err := r.U32()
		return err == nil && int(idx)+f.localBase == x
	}

	// (local.tee $x v); i32.const k; i32x4.shr_u;
	// local.get $x; i32.const (32-k); i32x4.shl; v128.or; local.set/tee $x
	if op, err := r.Byte(); err == nil && op == 0x41 {
		right, e1 := r.I32()
		if e1 == nil && readSIMD(173) && readLocal(0x20) {
			if op, e2 := r.Byte(); e2 == nil && op == 0x41 {
				left, e3 := r.I32()
				if e3 == nil && (left&31) == ((32-(right&31))&31) &&
					readSIMD(171) && readSIMD(80) && readOverwrite() {
					return true
				}
			}
		}
	}
	_ = r.JumpTo(save)

	// (local.tee $x v); local.get $x; i8x16.shuffle <lanes>;
	// local.set/tee $x
	if !readLocal(0x20) || !readSIMD(13) {
		return false
	}
	if _, err := r.Bytes(16); err != nil {
		return false
	}
	return readOverwrite()
}

func (f *zT1Body) setLocal(reader *wasm.Reader, x int, tee bool) {
	// Capture the bound before materialization destroys a masked index tree.
	var bound uint64 = ^uint64(0)
	if teeMinimumRangeEnabled && tee && reader != nil && f.localType[x] == mtI32 && !f.guardMode &&
		!f.moduleEH && f.localBase == 0 && f.gcFrameRoots == nil && len(f.customInstructions) == 0 {
		if op, ok := reader.Peek(); ok && op == 0x28 {
			bound, _ = f.s.unsignedAddressMaximum(f.s.back(), false, 32)
		}
	}
	f.setLocalValue(reader, x, tee)
	if bound <= 65535 {
		f.minBoundLocal, f.minBoundMaximum = uint32(x)+1, uint32(bound)
	}
}

func (f *zT1Body) setLocalValue(reader *wasm.Reader, x int, tee bool) {
	if len(f.gcTypeLayouts) != 0 {
		f.invalidateGCLocalTypeFact(x)
		if f.gcSubtypeProofN&gcFreshStructFactMode != 0 {
			f.bindOrInvalidateGCFreshStructLocal(x)
		}
		f.invalidateGCLoadFactsForLocal(x)
	}
	if regallocCheckEnabled {
		checkNativeSourceSet(f.zT1Fn, x, tee, f.s.back())
	}
	if f.moduleHasSIMD {
		f.clearV128LocalAliases(x)
	}
	e := f.s.back()
	// Once an exception reference escapes into a local, dropping the operand
	// alias must not clear the shared exception record. The local can rethrow
	// it later, and its payload must remain rooted across collections.
	if e != nil && e.isValue() {
		e.st.setEHRoot(false)
	}
	if e != nil && e.isValue() && e.st.typ == mtCustom {
		panic("custom value cannot be stored in a Wasm local")
	}
	if buildfeatures.GC != 0 && !tee && f.gcBodyViews != nil && gcPrivateSinkDropEnabled && f.certifiedUnreadGCSink(x) {
		f.dropValue()
		f.stats.peep("gc-private-sink-drop")
		return
	}
	// A deferred load can borrow x's pinned register as its address. Condensing
	// another child directly into x first would destroy that address. Materialize
	// the complete value into ordinary allocator storage before considering the
	// in-place local sink.
	if !(f.coldLarge && f.guardMode) && e != nil && e.isDeferred() && f.s.subtreeBorrowsLocalAddress(e, x) {
		f.condense(e, regNone)
	}
	// In-place self-update `local.set $x (op (local.get $x) …)`: let condenseInto
	// consume the top expression straight into x's register instead of pre-copying
	// its (local.get $x) operand. The condense paths (binary, shift, unary, convert)
	// read their source before writing dest, so an operand aliasing dest is safe.
	// Shifts join the binary case; unary/convert and the tee form are gated (arm64).
	var skipFrom *elem
	if e != nil && e.isDeferred() {
		binarySink := (isBinALU(e.deferredOp()) || isShift(e.deferredOp())) && (!tee || f.opt(optTeeSink))
		unarySink := (isUnary(e.deferredOp()) || isConvert(e.deferredOp())) && f.opt(optUnarySink) && (!tee || f.opt(optTeeSink))
		if binarySink || unarySink {
			skipFrom = f.s.baseOfValentBlock(e)
		}
	}
	f.realizeLocalRefs(x, skipFrom)
	f.invalidateBoundsCertFor(1, uint32(x))
	pr, isFloat, pinned := f.pinReg(x)
	if pinned && !isFloat {
		// Register-pinned local: compute/load directly into the local's register.
		// condenseInto may temporarily mark pr as an owned result for deferred
		// expressions; clear that ownership because pinned-local registers are not
		// allocator scratch registers.
		if f.pinRelinquished && f.regUser[pr] != nil {
			f.spillIfUsed(pr)
		}
		// A stack-backed tee already has a valid independent copy. A following
		// branch canonicalizes its predicate, so retaining that copy avoids
		// writing the just-loaded value back to its original slot.
		keepSlot := false
		var originalSlot storage
		if teeSlotPredicateEnabled && tee && reader != nil && e.isValue() && e.st.kind == stSlot && e.st.typ == mtI32 && !e.st.hasGCRoot() {
			if op, ok := reader.Peek(); ok && (op == 0x04 || op == 0x0d) {
				keepSlot, originalSlot = true, e.st
			}
		}
		// The destination is a hard reservation until the assignment commits.
		// Nested lowering may clear its temporary pin mask, so keep this lease
		// separate from those expression-local pins.
		savedReserved := f.reserved
		f.reserved = f.reserved.add(pr)
		f.condenseInto(e, pr)
		f.reserved = savedReserved
		f.release(pr)
		f.markLocalDirty(x) // value now lives (only) in the register
		if tee {
			if keepSlot {
				f.replaceStorage(e, originalSlot)
				f.stats.peep("tee-slot-predicate")
			} else {
				f.replaceStorage(e, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)}) // borrowed ref stays
			}
		} else {
			f.erase(e)
		}
		return
	}
	if f.vectorRegion.enabled && f.localType[x] == mtV128 && f.locals[x].reg == regNone &&
		f.vectorRegionWillRead(reader, x) {
		if f.cacheVectorLocal(e, x, tee) {
			return
		}
	}
	if pinned && f.localType[x] == mtV128 {
		// Register-pinned v128 local: 128-bit move into its XMM register (the
		// scalar FMov below would drop the upper 64 bits).
		facts := e.st.valueFacts()
		f.evictRelinquishedFReg(pr)
		if e.isValue() && e.st.kind == stLocalReg {
			if e.st.reg != pr {
				f.mov128(pr, e.st.reg) // borrowed v128 local → direct move
			}
		} else {
			xmm := f.materializeV128(e)
			if xmm != pr {
				f.mov128(pr, xmm)
			}
			f.releaseF(xmm)
		}
		f.markLocalDirty(x)
		if tee {
			f.replaceStorage(e, storage{kind: stLocalReg, typ: mtV128, reg: pr, aux: uint32(x), meta: uint8(facts)})
		} else {
			f.erase(e)
		}
		return
	}
	if pinned && isFloat {
		// Register-pinned float local: move the value into its XMM register.
		f.evictRelinquishedFReg(pr)
		f64 := f.localType[x] == mtF64
		switch {
		case e.isValue() && e.st.kind == stLocalRef:
			f.loadFrameFloat(pr, f.localAddr(e.st.index()), f64)
			f.stats.peep("float-local-load-sink")
		case e.isValue() && e.st.kind == stSlot:
			f.a.FLoadDisp(pr, RSP, f.spillOff(e.st.slotIndex()), true)
			f.stats.peep("float-local-load-sink")
		case e.isValue() && e.st.kind == stMemRef:
			f.loadFMemRef(pr, e)
			f.releaseMemRef(e.st)
			f.stats.peep("float-local-load-sink")
		case e.isValue() && e.st.kind == stConst:
			if cached, ok := f.floatConstReg(e.st); ok {
				f.a.FMov(pr, cached, f64)
			} else {
				f.loadFConst(pr, e.st)
			}
			f.stats.peep("float-local-const-sink")
		case e.isValue() && e.st.kind == stLocalReg:
			if e.st.reg != pr {
				f.a.FMov(pr, e.st.reg, f64) // borrowed float local → direct move
			}
		default:
			xmm := f.materializeF(e)
			if xmm != pr {
				f.a.FMov(pr, xmm, f64)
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
		elideStore := tee && f.v128TeeOverwritten(reader, x)
		if !elideStore {
			f.storeFrameVector(f.localAddr(x), xmm)
		} else {
			f.stats.peep("simd-tee-store-elide")
		}
		f.locals[x].state = lsMem
		if !tee {
			f.erase(e)
			f.releaseF(xmm)
		} else {
			// The tee result still owns xmm and aliases the just-stored local.
			// Short SIMD peepholes use this to recognize a following local.get
			// without promoting the local to a dedicated pin.
			e.st.cval = int64(x + 1)
		}
		return
	}
	if f.localType[x].isFloat() {
		xmm := f.materializeF(e)
		f.storeFrameFloat(f.localAddr(x), xmm, f.localType[x] == mtF64)
		f.locals[x].state = lsMem
		if !tee {
			f.erase(e)
			f.releaseF(xmm)
		}
		return
	}
	if !tee && f.a.LocalRefs == nil && e.isValue() && e.st.kind == stConst && f.localType[x] == mtI32 {
		f.a.StoreImm32Mem(RSP, f.localAddr(x), int32(e.st.cval))
		f.locals[x].state = lsMem
		f.erase(e)
		return
	}
	if e.isDeferred() {
		f.condense(e, regNone)
	}
	r := f.materialize(e)
	f.storeFrameInt(f.localAddr(x), r, f.localType[x])
	f.locals[x].state = lsMem
	if !tee {
		f.erase(e)
		f.release(r)
	}
}

// skipDroppedLiteral folds an adjacent numeric literal/drop after decoding the
// literal's immediate. The pair cannot trap and leaves stack layout and GC roots
// unchanged, so it needs neither an arena node nor a second opcode dispatch.
func skipDroppedLiteral(r *wasm.Reader) bool {
	if op, ok := r.Peek(); ok && op == 0x1a {
		_, _ = r.Byte() // Peek established that this byte is available.
		return true
	}
	return false
}

// pushPlainLocalGet shares ordinary local reads with proved bulk expressions.
func (f *zT1Body) pushPlainLocalGet(x uint32) {
	var value *elem
	if x < 64 && f.localConstMask&(uint64(1)<<x) != 0 && f.sc != nil {
		value = f.pushValue(storage{kind: stConst, typ: f.localType[x], cval: int64(f.sc.localConstVal[x])})
		f.stats.peep("local-const-fwd")
	} else if f.localConstZero(int(x)) {
		if pr, _, ok := f.pinReg(int(x)); ok {
			f.recoverLocal(int(x)) // materialize the lazy zero into the pinned register
			value = f.s.pushLocalRead(stLocalReg, f.localType[x], pr, x)
		} else {
			value = f.pushValue(zeroStorage(f.localType[x]))
		}
	} else if pr, _, ok := f.pinReg(int(x)); ok {
		f.recoverLocal(int(x)) // reload lazily if it was spilled around a call
		value = f.s.pushLocalRead(stLocalReg, f.localType[x], pr, x)
	} else {
		value = f.s.pushLocalRead(stLocalRef, f.localType[x], 0, x)
	}
	f.setStackGCRoot(value, f.gcFrameLocal(int(x)))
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

func (f *zT1Body) treeDiscardable(e *elem) bool {
	if e == nil {
		return false
	}
	if e.isDeferred() {
		return deferredOpDiscardable(e.deferredOp()) && f.treeDiscardable(f.s.child0(e)) &&
			(e.child1ID() == 0 || f.treeDiscardable(f.s.child1(e)))
	}
	if e.st.hasEHRoot() {
		return false
	}
	// In guard mode the deferred load itself is the bounds trap. Explicit mode
	// has already emitted the check, so an unconsumed load is side-effect free.
	return e.st.kind != stMemRef || !f.guardMode
}

// deferredOpDiscardable is deliberately a whitelist: adding a new deferred op
// cannot silently erase a newly introduced trap or side effect.
func deferredOpDiscardable(op wOp) bool {
	return isBinALU(op) || isShift(op) || isCompare(op) || isUnary(op) ||
		isConvert(op) || op == opEqz
}

func (f *zT1Body) discardTree(e *elem) {
	if e.isDeferred() {
		if e.child1ID() != 0 {
			f.discardTree(f.s.child1(e))
		}
		f.discardTree(f.s.child0(e))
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

func (f *zT1Body) releaseDroppedValue(e *elem) {
	if e.st.hasEHRoot() {
		root, owned := f.materializeRead(e)
		// A catch-ref target is also reached by fallthrough with a null
		// exnref, which owns no root record to clear.
		f.a.TestSelf(root, true)
		skip := f.a.JccPlaceholder(condE)
		zero := f.allocReg(maskOf(root))
		f.a.XorSelf32(zero)
		for off := int32(0); off < ehRootSlots*8; off += 8 {
			f.a.Store64(root, off, zero)
		}
		f.a.PatchRel32(skip, f.a.Len())
		f.release(zero)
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
	case stMemRef:
		// In guard-page mode the load itself is the OOB trap, so a dropped load
		// must still be emitted; with explicit checks the bounds check already ran.
		if f.guardMode {
			if e.st.typ.isFloat() {
				x := f.allocFReg(0)
				f.loadFMemRef(x, e)
				f.releaseF(x)
			} else {
				r := f.memRefValue(e, 0) // never write a borrowed address register
				f.release(r)
			}
		}
		if regallocCheckEnabled {
			f.checkConsumeMemRef(e)
		}
		f.releaseMemRef(e.st)
	}
}

// operandArena owns stable RW storage for operand nodes. Nodes contain only
// scalar storage and coordinates into the worker-owned operand tape;
// plugin-owned Go values remain in stack.cold, which is scanned normally.
type operandArena = coreruntime.CodeBuffer

func shouldMapOperands(bodyBytes int) bool {
	// Large bodies can grow their tape outside the Go heap.
	return bodyBytes >= 8<<10
}

func closeOperandArena(arena *operandArena) {
	if err := arena.Close(); err != nil && runtime.Compiler == "tinygo" {
		// Scratch normally closes before leaving its worker. Keep the fallback
		// for a failed unmap without starting TinyGo's finalizer task on success.
		setOperandArenaFinalizer(arena, finalizeOperandArena)
	}
}

func finalizeOperandArena(arena *operandArena) { _ = arena.Close() }

func operandArenaChunk(a *operandArena, capacity int) []elem {
	if a != nil {
		bytes := capacity * int(unsafe.Sizeof(elem{}))
		// Keep allocated chunks in place for the life of the worker.
		if bytes <= len(a.Mapping())-len(a.Bytes()) {
			storage, err := a.AppendSpace(bytes)
			if err == nil {
				return unsafe.Slice((*elem)(unsafe.Pointer(unsafe.SliceData(storage))), capacity)[:0:capacity]
			}
		}
	}
	return make([]elem, 0, capacity)
}

// activeOperandMappingEnd ignores heap-backed overflow and unused chunk tails.
func (s *stack) activeOperandMappingEnd() int {
	if s.arena == nil {
		return 0
	}
	mapping := s.arena.Mapping()
	end := 0
	for _, chunk := range s.chunks[:s.cur+1] {
		end = max(end, shared.OperandChunkMappingEnd(mapping, chunk))
	}
	return end
}

// Disable for paired code-generation and performance comparisons.
var repeatedLocalEarly = true

func (s *stack) treeUsesBorrowedLocal(e *elem, kind storageKind, idx uint32) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return e.st.kind == kind && e.st.aux == idx
	}
	return e.isDeferred() && (s.treeUsesBorrowedLocal(s.child0(e), kind, idx) || s.treeUsesBorrowedLocal(s.child1(e), kind, idx))
}

// Look only at a short portion of the pending stack. Another deferred root can
// compete with this tree for registers; constants and already-placed values do
// not justify materializing this expression early on their own.
func (f *zT1Body) hasNearbyDeferredRoot(node *elem) bool {
	for e, n := f.s.prev(f.s.baseOfValentBlock(node)), 0; e != f.s.head && n < 16; e, n = f.s.prev(e), n+1 {
		if e.st.hasLogicalRoot() && e.isDeferred() {
			return true
		}
	}
	return false
}

func (s *stack) nodeMemory() (used, reserved uint64) {
	for i := range s.chunks {
		reserved += uint64(cap(s.chunks[i]))
		if i <= int(s.cur) {
			used += uint64(len(s.chunks[i]))
		}
	}
	size := uint64(unsafe.Sizeof(elem{}))
	coldSize := uint64(unsafe.Sizeof(elemCold{}))
	return used*size + uint64(len(s.cold))*coldSize,
		reserved*size + uint64(cap(s.cold))*coldSize
}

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

func (t machineType) is64() bool    { return t == mtI64 || t == mtF64 }
func (t machineType) isFloat() bool { return t == mtF32 || t == mtF64 }
func (t machineType) isV128() bool  { return t == mtV128 }
func (t machineType) isXMM() bool   { return t.isFloat() || t.isV128() || t == mtCustom }
func (t machineType) stackSlots() int {
	if t == mtV128 {
		return 2
	}
	return 1
}

// storageKind is where a variable's value currently lives (WARP's VariableStorage
// location discriminant).
type storageKind uint8

const (
	stInvalid   storageKind = iota
	stConst                 // an immediate; cval holds the value/bits
	stFuncRef               // exact staged local ref.func provenance; aux = function index
	stReg                   // a physical register the value OWNS; reg holds it
	stSlot                  // a frame stack slot; aux holds the RSP-relative slot index
	stLocalRef              // a frame-resident local read (lazy); aux = local index
	stLocalReg              // a register-pinned local read (borrowed); reg = pinned reg, aux = local
	stGlobalRef             // a reference to a wasm global; aux = global index
	stGlobReg               // a value-pinned global read (borrowed); reg = pinned reg, aux = global
	stMemRef                // a bounds-checked but not-yet-loaded memory value (deferred load):
	//	reg = effective-address register, aux = static disp, cval holds flags and local ownership
)

// memRefStorage builds the storage for a deferred integer load: the bounds check
// has already run and `ea` holds the effective address, but the mov is deferred
// so it can be folded as an r/m operand into a consuming op. borrow >= 0 marks
// ea as local `borrow`'s pinned register read in place (WARP liftToRegInPlace):
// consumers must not write or release it, and a local.set of that local
// materializes the load first (realizeLocalRefs).
func memRefStorage(ea Reg, disp int32, size int, signed, wide bool, borrow int) storage {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	sidx := size
	if signed {
		sidx |= 0x100
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(sidx))}
}

func fmemRefStorage(ea Reg, disp int32, f64 bool, borrow int) storage {
	typ := mtF32
	size := 4
	if f64 {
		typ = mtF64
		size = 8
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(size))}
}

func (st storage) memDisp() int32  { return int32(st.aux) }
func (st storage) slotIndex() int  { return int(st.aux) }
func (st storage) index() int      { return int(st.aux) }
func (st storage) memSize() int    { return int(shared.MemoryOperandFlags(st.cval) & 0xff) }
func (st storage) memSigned() bool { return shared.MemoryOperandFlags(st.cval)&0x100 != 0 }

// memBorrow returns the local whose pinned register serves as this deferred
// load's address, or -1 when the address register is owned.
func (st storage) memBorrow() int { return shared.MemoryOperandBorrow(st.cval) }

// memRefFoldable reports whether a deferred load can be folded directly as an
// ALU/CMP r/m operand of the given width — only full-width loads (no sub-width
// sign/zero extension) matching the op width.
func memRefFoldable(st storage, w bool) bool {
	return (w && st.memSize() == 8) || (!w && st.memSize() == 4)
}

// storage is the pointer-free payload of a tape record. Aux holds the
// storage index, displacement, provenance marker or deferred operation labels.
// The second word of data lives in cval, whose interpretation follows the
// storage kind and machine type.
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
)

// The operand stack stores live values and deferred operations in stable chunks.
// Tape coordinates link each operand into the physical stack. Deferred trees
// occupy contiguous ranges in postfix order until they emit machine code.
//
// elem is one node on the operand stack: a value, a deferred operation, or a
// control-frame marker. Deferred nodes carry their opcode and operand links.
type elem struct {
	// st is the variant payload. Concrete values use it as storage. Deferred
	// nodes reuse aux for their opcode, depth, and register-need labels, and
	// cval for their two operand links.
	st storage

	// Intrusive doubly-linked list (physical stack order).
	prev, next nodeID
}

type nodeID = shared.OperandID

const sentinelNodeID = shared.FirstOperandID

const deferredStorageKind storageKind = 1 << 6

func (e *elem) elemKind() elemKind {
	if e.st.kind == deferredStorageKind {
		return ekDeferred
	}
	return ekValue
}
func (e *elem) setElemKind(kind elemKind) {
	if kind == ekDeferred {
		e.st.kind = deferredStorageKind
		return
	}
	e.st.kind = stInvalid
}

func (e *elem) isValue() bool { return e.st.kind != deferredStorageKind }

func (e *elem) child0ID() nodeID {
	if e.isValue() {
		return 0
	}
	left, _ := shared.UnpackOperandPair(e.st.cval)
	return left
}

func (e *elem) child1ID() nodeID {
	if e.isValue() {
		return 0
	}
	_, right := shared.UnpackOperandPair(e.st.cval)
	return right
}

func (e *elem) setChildren(left, right nodeID) {
	e.st.cval = shared.PackOperandPair(left, right)
}

func (e *elem) deferredOp() wOp { return wOp(e.st.aux) }
func (e *elem) setDeferredOp(op wOp) {
	e.st.aux = e.st.aux&^0xff | uint32(op)
}

// deferredDepth is the deferred-subtree height. registerNeed is its bounded
// Sethi-Ullman label. Both fit in a byte: depth is capped at maxDeferDepth and
// register demand cannot exceed that height plus one.
func (e *elem) deferredDepth() int16 { return int16(uint8(e.st.aux >> 8)) }
func (e *elem) setDeferredDepth(depth int16) {
	e.st.aux = e.st.aux&^0xff00 | uint32(uint8(depth))<<8
}
func (e *elem) registerNeed() int16 { return int16(uint8(e.st.aux >> 16)) }
func (e *elem) setRegisterNeed(need int16) {
	e.st.aux = e.st.aux&^0xff0000 | uint32(uint8(need))<<16
}

func (e *elem) valueType() machineType { return e.st.typ }
func (e *elem) setValueType(typ machineType) {
	e.st.typ = typ
}

// deferDepthOf is the subtree height contributed by an operand: its deferDepth
// when deferred, else 0 (a concrete value is a leaf).
func deferDepthOf(e *elem) int16 {
	if e != nil && e.isDeferred() {
		return e.deferredDepth()
	}
	return 0
}

// maxDeferDepth caps deferred-tree height. condense() pins up to one register per
// level, so an unbounded left-spine (e.g. a long chain of variable shifts or
// adds) exhausts the register file. When a new node would exceed this, the deeper
// operand is condensed now, breaking the chain into register-sized segments. Set
// well under the neutral-register count so the segment always fits in one pass.
const maxDeferDepth = 6

// isDeferred reports whether e is an un-emitted operation.
func (e *elem) isDeferred() bool { return e.st.kind == deferredStorageKind }

// stack is the operand stack: a sentinel-terminated doubly-linked list backed by
// a chunked bump arena of elems. Each chunk is a fixed-capacity []elem that is
// never reallocated once created, so every *elem handed out stays valid for the
// live range of each node even as the arena grows without bound. Growth fills to
// a power-of-two total before doubling, then extends by capped chunks. reset()
// reuses every chunk
// across the module compile up to a fixed byte ceiling, so ordinary recurring
// demand allocates once while giant-function overflow remains ephemeral. Nodes
// can be reused at proven-empty top-level reader checkpoints; other node
// pointers remain stable until the function finishes.
type stack struct {
	arena              *operandArena
	first              []elem // full capacity of chunks[0] for single-index node/id fast path
	chunks             [][]elem
	activeChunk        *[]elem // points into chunks; refreshed after header-array growth
	cold               []elemCold
	head               *elem
	cur                uint32
	logicalDepth       uint32
	canonicalSlots     bool
	hasGCRoots         bool
	nextChunkCap       uint16
	nextGeometricCap   uint16
	spillExtentValid   bool
	pendingEffects     uint8
	pendingPrefixLoads bool
	rewindPending      bool
	spillExtent        uint32
	spilledPrefix      *elem
	// Last node of a prefix checked by a full pending-effect barrier.
	pendingPrefix *elem
}

const (
	defaultStackArenaCap = 256  // first chunk capacity
	minStackArenaCap     = 16   // floor for an explicitly-sized first chunk
	maxStackChunkCap     = 8192 // ceiling on geometric chunk growth
)

func newStack() *stack { return newStackWithCap(defaultStackArenaCap) }

func newStackWithCap(capHint int) *stack {
	s := &stack{}
	s.initWithCap(capHint)
	return s
}

// initWithCap initializes an empty stack without replacing its address. The
// function compiler may already hold an alias when fallback first needs it.
func (s *stack) initWithCap(capHint int) {
	capHint = min(max(capHint, minStackArenaCap), shared.MaxOperandSlots)
	next, geometric := stackArenaGrowthCaps(capHint)
	arena := s.arena
	*s = stack{
		arena:            arena,
		chunks:           [][]elem{operandArenaChunk(arena, capHint)},
		nextChunkCap:     uint16(next),
		nextGeometricCap: uint16(geometric),
	}
	s.initSentinel()
}

func stackArenaGrowthCaps(firstCap int) (next, geometric int) {
	// Fill to the next geometric total before doubling it. Once chunks
	// reach their maximum size, extend the total by that fixed size.
	total := minStackArenaCap
	for total <= firstCap {
		total += min(total, maxStackChunkCap)
	}
	return total - firstCap, min(total, maxStackChunkCap)
}

// initSentinel rewinds to the first chunk and installs the sentinel node.
func (s *stack) initSentinel() {
	s.cur = 0
	chunk := &s.chunks[0]
	s.first = (*chunk)[:cap(*chunk)]
	s.activeChunk = chunk
	*chunk = append((*chunk)[:0], elem{})
	s.head = &(*chunk)[0]
	s.head.prev, s.head.next = sentinelNodeID, sentinelNodeID
	s.logicalDepth = 0
	s.canonicalSlots = true
	s.hasGCRoots = false
	s.pendingEffects = 0
	s.pendingPrefix, s.pendingPrefixLoads = nil, false
	s.spillExtent, s.spillExtentValid, s.spilledPrefix = 0, true, nil
	s.rewindPending = false
}

// reset rewinds the stack to empty for reuse by the next function in a module
// compile, retaining every chunk's backing array so the common case allocates
// nothing per function. The prior function's nodes are dead by the time this is
// called (its code is already emitted). Clear each used chunk once on reuse;
// the remaining capacity is already zero, so alloc need not clear every node.
func (s *stack) reset() {
	clear(s.chunks[0])
	clear(s.cold[:cap(s.cold)])
	s.cold = s.cold[:0]
	s.initSentinel()
}

func (s *stack) elemCold(e *elem) *elemCold {
	if e.st.typ != mtCustom || e.st.cval == 0 {
		return nil
	}
	return &s.cold[e.st.cval-1]
}

func (s *stack) setElemCold(e *elem, custom *coreplugins.CustomType, vregs []Reg) {
	if e.st.cval == 0 {
		s.cold = append(s.cold, elemCold{})
		e.st.cval = int64(len(s.cold))
	}
	*s.elemCold(e) = elemCold{custom: custom, vregs: vregs}
}

func (s *stack) clearElemCold(e *elem) {
	if cold := s.elemCold(e); cold != nil {
		*cold = elemCold{}
	}
}

// finishFunction releases the suffix above the fixed worker-retention budget.
// The caller invokes it only after the function is complete and has severed
// scratch-owned node references. Keeping every chunk within the byte budget
// makes reuse independent of function ordering; giant overflow is ephemeral.
func (s *stack) finishFunction() (discarded uint64) {
	elemBytes := uint64(unsafe.Sizeof(elem{}))
	retained, keep := uint64(0), 0
	for i := range s.chunks {
		chunkBytes := uint64(cap(s.chunks[i])) * elemBytes
		if i != 0 && (retained >= shared.MaxRetainedStackArenaBytes || chunkBytes > shared.MaxRetainedStackArenaBytes-retained) {
			break
		}
		retained += chunkBytes
		keep = i + 1
	}
	if keep == len(s.chunks) {
		return 0
	}
	for i := 0; i < keep; i++ {
		clear(s.chunks[i][:cap(s.chunks[i])])
	}
	for i := keep; i < len(s.chunks); i++ {
		discarded += uint64(cap(s.chunks[i])) * elemBytes
		s.chunks[i] = nil
	}
	s.chunks = s.chunks[:keep]
	s.resetGrowthCaps()
	s.initSentinel()
	return discarded
}

func (s *stack) resetGrowthCaps() {
	next, geometric := stackArenaGrowthCaps(cap(s.chunks[0]))
	s.nextChunkCap, s.nextGeometricCap = uint16(next), uint16(geometric)
	for range s.chunks[1:] {
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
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

// alloc returns a fresh zeroed node from the arena. The returned pointer is
// stable for the life of the function: chunks are never reallocated, and when the
// current chunk is full alloc advances to (or grows) the next one rather than
// growing the current backing array in place.
func (s *stack) alloc() *elem {
	if e := s.tryAlloc(); e != nil {
		return e
	}
	return s.allocNextChunk()
}

// tryAlloc keeps ordinary allocation inlineable. A full chunk returns nil
// without changing state; callers enter allocNextChunk only on that slow path.
func (s *stack) tryAlloc() *elem {
	chunk := s.activeChunk
	n := len(*chunk)
	if n < cap(*chunk) {
		// Index the full capacity under the existing n < cap proof before
		// publishing the longer used prefix. Both operations remain checked Go.
		e := &(*chunk)[:cap(*chunk)][n]
		*chunk = (*chunk)[:n+1]
		return e
	}
	return nil
}

// Keep growth and clearing of reused chunks off the per-operand path.
//
//go:noinline
func (s *stack) allocNextChunk() *elem {
	if s.cur == shared.MaxOperandChunk {
		panic("amd64: operand tape capacity exceeded")
	}
	s.cur++
	if int(s.cur) == len(s.chunks) {
		s.chunks = append(s.chunks, operandArenaChunk(s.arena, int(s.nextChunkCap)))
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
	} else {
		clear(s.chunks[s.cur])
	}
	chunk := &s.chunks[s.cur]
	s.activeChunk = chunk
	*chunk = (*chunk)[:1]
	return &(*chunk)[0]
}

func (s *stack) node(id nodeID) *elem {
	index := int(id - 1)
	if index < len(s.first) {
		return &s.first[index]
	}
	return s.overflowNode(id)
}

func (s *stack) overflowNode(id nodeID) *elem {
	if id == 0 {
		return nil
	}
	return &s.chunks[id.Chunk()][id.Slot()]
}

func (s *stack) id(e *elem) nodeID {
	if e == nil {
		return 0
	}
	const nodeBytes = unsafe.Sizeof(elem{})
	address := uintptr(unsafe.Pointer(e))
	if offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(s.first))); offset < uintptr(len(s.first))*nodeBytes {
		return nodeID(offset/nodeBytes + 1)
	}
	return s.overflowID(address)
}

//go:noinline
func (s *stack) overflowID(address uintptr) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	for i := 1; i <= int(s.cur); i++ {
		chunk := s.chunks[i]
		offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(chunk)))
		if offset < uintptr(len(chunk))*nodeBytes {
			return shared.NewOperandID(i, int(offset/nodeBytes))
		}
	}
	panic("amd64: node outside operand tape")
}

func (s *stack) prev(e *elem) *elem   { return s.node(e.prev) }
func (s *stack) next(e *elem) *elem   { return s.node(e.next) }
func (s *stack) child0(e *elem) *elem { return s.node(e.child0ID()) }
func (s *stack) child1(e *elem) *elem { return s.node(e.child1ID()) }

// push appends e as the new top of the stack and returns it.
func (s *stack) push(e *elem) *elem {
	return s.link(e, s.id(e))
}

// pushAllocated appends the most recently allocated tape record.
func (s *stack) pushAllocated(e *elem) *elem {
	return s.link(e, shared.NewOperandID(int(s.cur), len(*s.activeChunk)-1))
}

func (s *stack) link(e *elem, id nodeID) *elem {
	last := s.prev(s.head)
	e.prev, e.next = s.head.prev, sentinelNodeID
	last.next, s.head.prev = id, id
	return e
}

// pushValue pushes a concrete value with the given storage.
func (s *stack) pushValue(st storage) *elem {
	s.canonicalSlots = false
	if st.hasGCRoot() {
		s.hasGCRoots = true
	}
	st.setLogicalRoot(true)
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.setElemKind(ekValue)
	e.st = st
	s.noteSpill(st)
	s.recordStorageEffects(st)
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushIntegerConstant initializes a scalar literal in its zeroed arena node.
// Logical depth and canonical-slot invalidation match pushValue. Numeric
// constants cannot introduce a collector root.
func (s *stack) pushIntegerConstant(typ machineType, value int64) *elem {
	s.canonicalSlots = false
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.st.kind = stConst
	e.st.typ = typ
	e.st.cval = value
	e.st.meta = uint8(storageLogicalRoot)
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushLocalRead initializes a local.get directly in its zeroed arena node.
// Both local storage kinds carry a pending local read and cannot introduce a
// spill. The caller marks reference roots after constructing the local value.
func (s *stack) pushLocalRead(kind storageKind, typ machineType, reg Reg, index uint32) *elem {
	s.canonicalSlots = false
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.st.kind = kind
	e.st.typ = typ
	e.st.reg = reg
	e.st.aux = index
	e.st.meta = uint8(storageLogicalRoot)
	s.pendingEffects |= pendingLocalRef
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushDeferred replaces one or two logical operands with their deferred
// expression node. The physical operand nodes remain linked as the expression
// tree, while the logical depth changes only by the arity reduction.
func (s *stack) pushDeferred(e *elem) *elem {
	if isDivRem(e.deferredOp()) {
		s.pendingEffects |= pendingTrap
	}
	s.canonicalSlots = false
	arity := 1
	if e.child1ID() != 0 {
		arity = 2
	}
	if e.child0ID() == 0 || int(s.logicalDepth) < arity {
		panic("amd64: deferred node has invalid logical operands")
	}
	left, right := s.child0(e), s.child1(e)
	if !left.st.hasLogicalRoot() || (right != nil && !right.st.hasLogicalRoot()) {
		panic("amd64: deferred node operands are not stack roots")
	}
	left.st.setLogicalRoot(false)
	if right != nil {
		right.st.setLogicalRoot(false)
	}
	e.st.setLogicalRoot(true)
	if arity == 2 {
		s.logicalDepth--
	}
	return s.push(e)
}

// back returns the top element, or nil when empty.
func (s *stack) back() *elem {
	if s.head.prev == sentinelNodeID {
		return nil
	}
	return s.prev(s.head)
}

// erase unlinks e from the physical list (used when a node is condensed away or
// consumed). It does not touch parent/sibling links.
func (s *stack) erase(e *elem) {
	if s.pendingPrefix == e {
		s.pendingPrefix = s.prev(e)
	}
	s.forgetSpill(e)
	s.canonicalSlots = false
	if e.st.hasLogicalRoot() {
		e.st.setLogicalRoot(false)
		if s.logicalDepth == 0 {
			panic("amd64: negative logical operand depth")
		}
		s.logicalDepth--
	}
	s.prev(e).next, s.next(e).prev = e.next, e.prev
	e.prev, e.next = 0, 0
	if s.head.next == sentinelNodeID {
		s.pendingEffects &^= pendingLocalRef
	}
}

// exposeLogicalRoot restores a deferred operand that an optimization peeled
// from a wrapper without changing the logical stack depth.
func (s *stack) exposeLogicalRoot(e *elem) {
	s.canonicalSlots = false
	if e == nil || e.st.hasLogicalRoot() {
		panic("amd64: invalid logical operand root exposure")
	}
	e.st.setLogicalRoot(true)
	s.logicalDepth++
}

// --- deferred-tree navigation (WARP: getFirstOperand / findBaseOfValentBlock) ---

// baseOfValentBlock walks the left spine of the valent block rooted at `root`
// down to its deepest leaf — the physical bottom of the block. Mirrors WARP's
// findBaseOfValentBlock.
func (s *stack) baseOfValentBlock(root *elem) *elem {
	top := root
	for top.isDeferred() {
		top = s.child0(top)
	}
	return top
}

// pushBinOp pushes a deferred binary operation over the top two valent blocks:
// the right operand is the current top block, the left is the block below it.
// Guard-mode div/rem resolves pending traps now; other ops wait for a sink.
func (f *zT1Body) pushBinOp(op wOp, typ machineType) {
	right := f.s.back()
	left := f.s.prev(f.s.baseOfValentBlock(right))
	// Constant-fold when both operands are constants (WARP tryConstantPropagation).
	if right.isValue() && right.st.kind == stConst &&
		left.isValue() && left.st.kind == stConst {
		if foldable(op) {
			f.stats.peep("const-fold")
			v := foldBin(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			// The left operand is already the remaining logical root. Reuse it
			// instead of erasing, allocating, and republishing the same position.
			f.s.clearElemCold(left)
			f.replaceStorage(left, storage{kind: stConst, typ: typ, cval: v})
			return
		}
		if isCompare(op) {
			// typ carries the operand width; a compare's result is always i32.
			f.stats.peep("const-fold")
			v := foldCompare(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.s.clearElemCold(left)
			f.replaceStorage(left, storage{kind: stConst, typ: mtI32, cval: v})
			return
		}
	}
	// One-constant algebraic simplification + strength reduction (P4): identities
	// collapse without emitting a node; expensive ops rewrite to cheaper ones.
	if right.isValue() && right.st.kind == stConst {
		if op2, done := f.simplifyConstRHS(op, typ, left, right); done {
			f.stats.peep("alu-identity")
			return
		} else if op2 != op {
			f.stats.peep("strength-reduce")
			op = op2 // strength-reduced (mul 2ⁿ → shl, div_u 2ⁿ → shr_u, rem_u 2ⁿ → and)
		}
	}
	// Only matching local leaves can simplify. Reject other storage here so
	// deferred trees and ordinary RHS operands avoid entering the cold helper.
	if !f.coldLarge && (left.st.kind == stLocalRef || left.st.kind == stLocalReg) &&
		left.st.kind == right.st.kind && left.st.aux == right.st.aux &&
		f.simplifySameOperand(op, typ, left, right) {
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
	node := f.s.tryAlloc()
	if node == nil {
		node = f.s.allocNextChunk()
	}
	node.setElemKind(ekDeferred)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	node.setDeferredOp(op)
	node.setValueType(typ)
	if f.opt(optValueFacts) {
		node.st.setValueFacts(deferredResultFacts(op, typ))
	}
	node.setChildren(f.s.id(left), f.s.id(right))
	f.s.labelDeferredNode(node)
	f.s.pushDeferred(node)
	// A repeated borrowed local keeps intermediate values live until a larger
	// pending expression is eventually consumed. Under stack pressure, finish
	// this pure arithmetic tree now so the allocator can release those values.
	// Materialize earlier trapping roots first to preserve source trap order.
	if !f.coldLarge && repeatedLocalEarly && (op == opAdd || op == opSub || op == opMul) && f.s.logicalDepth >= 2 && left.isDeferred() && right.isValue() &&
		(right.st.kind == stLocalReg || right.st.kind == stLocalRef) &&
		f.hasNearbyDeferredRoot(node) && f.s.treeUsesBorrowedLocal(left, right.st.kind, right.st.aux) && f.s.treeReorderSafe(node) {
		f.materializeTrapsBefore(node)
		f.materialize(node)
		f.stats.peep("repeated-local-early")
	}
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
	if !left.isValue() || !right.isValue() {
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

// discardSimple erases a left operand whose value is no longer needed (x*0,
// x&0) — only for simple, resource-light elems: a deferred tree or a pending
// memRef keeps its node (the simplification is skipped) rather than growing a
// full recursive release path for a rare case.
func (f *zT1Body) discardSimple(left *elem) bool {
	if !left.isValue() {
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

func log2u(v uint64) int {
	n := 0
	for v > 1 {
		v >>= 1
		n++
	}
	return n
}

// pushUnOp pushes a deferred unary operation over the top valent block (clz/ctz/
// popcnt/eqz). typ carries the operand width; compare-style results become i32
// when condensed.
func (f *zT1Body) pushUnOp(op wOp, typ machineType) {
	operand := f.s.back()
	// Constant-fold clz/ctz/popcnt/eqz and the width conversions over a constant.
	if operand.isValue() && operand.st.kind == stConst {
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
	node := f.s.tryAlloc()
	if node == nil {
		node = f.s.allocNextChunk()
	}
	node.setElemKind(ekDeferred)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	node.setDeferredOp(op)
	node.setValueType(typ)
	if f.opt(optValueFacts) {
		node.st.setValueFacts(deferredResultFacts(op, typ))
	}
	node.setChildren(f.s.id(operand), 0)
	f.s.labelDeferredNode(node)
	f.s.pushDeferred(node)
}

// Slot extent excludes spillFloor, which belongs to the current flush only.
func (s *stack) noteSpill(st storage) {
	if st.kind == stSlot && s.spillExtentValid {
		end := st.slotIndex() + st.typ.stackSlots()
		if uint64(end) > uint64(^uint32(0)) {
			s.spillExtentValid = false
			return
		}
		if uint32(end) > s.spillExtent {
			s.spillExtent = uint32(end)
		}
	}
}

func (s *stack) forgetSpill(e *elem) {
	if e.prev == 0 || e.next == 0 || !e.isValue() || e.st.kind != stSlot {
		return
	}
	if e.st.slotIndex()+e.st.typ.stackSlots() == int(s.spillExtent) {
		s.spillExtentValid = false
	}
	// A previously skipped slot may now become a register-resident value.
	s.spilledPrefix = nil
}

// Skip only a contiguous slot prefix, retaining the existing deepest-victim policy.
func (s *stack) firstUnspilled() *elem {
	last := s.spilledPrefix
	if last == nil {
		last = s.head
	}
	e := s.next(last)
	for e != s.head && e.isValue() && e.st.kind == stSlot {
		last, e = e, s.next(e)
	}
	s.spilledPrefix = last
	return e
}

const (
	pendingTrap uint8 = 1 << iota
	pendingLoad
	pendingLocalRef
)

// Summaries may be stale positives after a discard, never stale negatives.
func (s *stack) recordStorageEffects(st storage) {
	if st.kind == stMemRef {
		s.pendingEffects |= pendingLoad
	}
	if st.kind == stLocalRef || st.kind == stLocalReg || st.kind == stMemRef && st.memBorrow() >= 0 {
		s.pendingEffects |= pendingLocalRef
	}
}
