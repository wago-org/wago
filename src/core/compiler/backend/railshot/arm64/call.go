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
	"math/bits"
	"os"

	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// refreshCachedMemoryBoundAfterExternalCall reestablishes the memory-zero
// bounds cache after a continuation resumes from code outside this compilation
// context. The external code may have grown an aliased memory, and a
// cross-instance continuation must read from the restored caller basedata.
func (f *fn) refreshCachedMemoryBoundAfterExternalCall() {
	if f.memSizeReg != regNone {
		f.loadMemoryCache()
	}
}

var tailSelfLoopEnabled = true

// regABIEnabled turns on the register-based internal-call ABI (default on;
// WAGO_ARM64_NOREGABI=1 forces the wrapper ABI everywhere, for A/B measurement).
var borrowedRegisterArgsEnabled = true

var regABIEnabled = true

// noStackFence skips the per-entry stack-overflow fence check (A/B measurement).
var noStackFence = false

// noStackReg disables the WARP STACK_REG lazy local model (reverts to spill-all/
// reload-all around calls, no branch reconcile) — A/B measurement.
var noStackReg = false

// Function calls. Internal (wasm→wasm) calls use wago's WasmWrapper ABI: the
// arguments and result slots live in a native-stack buffer at SP; the callee is
// entered with X0=args, X1=linMem, X2=trap, X3=results — exactly what the
// prologue expects. Ported from WARP's call lowering but retargeted to wago's
// ABI/runtime (host imports adapt to wago's re-entry model, not WARP's
// synchronous native calls — the no-cgo constraint).

// callReloc records a Bl (BL) site whose imm26 must be patched to point at the
// target local function's entry once the module is laid out.
type callReloc struct {
	at       uint32 // byte offset of the BL instruction within this function's code
	target   uint32 // target function index; gcObject uses the positive helper-fallback byte delta
	internal bool   // target the callee's register-ABI internal entry (else offset 0)
	gcObject bool   // target the module checked-object leaf (not a local function)
	tail     bool   // integer proper-tail transfer eligible for entry-test threading
}

// callRelocTable stores every module relocation in source-function order. One
// pointer-free offset per function replaces a retained slice header per
// function; function slices are reconstructed only while finalizing the module.
type callRelocTable struct {
	offsets       []uint32
	data          []callReloc
	next          uint32
	results       []funcResult
	states        []workerState
	gcObjectEntry int // appended checked-object leaf; zero if not emitted
}

func parallelCallRelocTable(results []funcResult, states []workerState) callRelocTable {
	return callRelocTable{results: results, states: states}
}

func (t callRelocTable) parallelFunction(index int) []callReloc {
	if index < 0 || index >= len(t.results) {
		return nil
	}
	r := t.results[index]
	if r.layoutFlags&layoutOmitted != 0 || int(r.worker) >= len(t.states) {
		return nil
	}
	return t.states[int(r.worker)].relocs[int(r.relocStart):int(r.relocEnd)]
}

const invalidCallRelocField = ^uint32(0)

// intArgRegs is the integer argument/result register order for the internal
// register-call ABI (our own convention, not the C ABI). X0/X1 carry args/linMem;
// X19-X23 hold pinned locals; linMemReg holds linMem. The single result returns in X0
// (AAPCS64 return register, also arg 0).
var intArgRegs = []Reg{X0, X1, X2, X3, X4, X5, X6, X7}
var fpArgRegs = []Reg{0, 1, 2, 3, 4, 5, 6, 7} // V0..V7; single float result returns in V0.

func isFloatValType(t wasm.ValType) bool {
	return wasm.EqualValType(t, wasm.F32) || wasm.EqualValType(t, wasm.F64)
}

func sigIsFloatOnly(ft *wasm.CompType) bool {
	for _, typ := range ft.Params {
		if !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isFloatValType(typ) {
			return false
		}
	}
	return true
}

// sigHasMixedWideResults is the two-GP/two-FP register result shape also used
// by the bounded mixed prepared bridge. Results may interleave in Wasm order.
func sigHasMixedWideResults(ft *wasm.CompType) bool {
	if !preparedDirectFloatSupported || len(ft.Results) < 3 || len(ft.Results) > 4 {
		return false
	}
	gp, fp := 0, 0
	for _, typ := range ft.Results {
		switch {
		case isIntValType(typ):
			gp++
		case isFloatValType(typ):
			fp++
		default:
			return false
		}
	}
	return gp > 0 && fp > 0 && gp <= 2 && fp <= 2
}

func moduleHasTailTransfer(allHints []funcHints) bool {
	for i := range allHints {
		if allHints[i].hasTailTransfer() {
			return true
		}
	}
	return false
}

func (f *fn) funcUsesTailRegisterABI(ft *wasm.CompType) bool {
	return stagedTailRegisterABI(ft, f.stagedTailDescriptors) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft))
}

func (f *fn) tailCallerUsesRegisterABI() bool {
	return f.opt(optRegABI) && f.funcUsesTailRegisterABI(f.ft)
}

func tailResultABICompatible(a, b []wasm.ValType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// Validation has already proved result subtyping. Native tail transfer only
		// needs the same physical register/slot class; all references are one i64
		// descriptor word even when their heap type or nullability differs.
		if mtOf(a[i]) != mtOf(b[i]) {
			return false
		}
	}
	return true
}

func sigFitsDirectCrossTailABI(ft *wasm.CompType) bool {
	return sigFitsRegABI(ft) && len(ft.Results) <= 2
}

// returnCall lowers local proper-tail calls. Register-ABI targets receive their
// arguments directly in X/V registers; wider signatures use the fixed basedata
// tail bank and jump to the target wrapper. Both paths release the current native
// frame before branching, so recursive tail chains remain stack bounded.
func (f *fn) returnCall(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	// A sole argument trap can stay attached to its destination-directed
	// expression. Discarded prefixes and competing traps keep source order.
	if f.canDeferInlineTailTrap(idx) {
		f.stats.peep("inline-tail-deferred-trap")
	} else {
		f.materializePendingTraps()
	}
	return f.returnCallIndex(idx)
}

func (f *fn) returnCallIndex(idx uint32) error {
	if f.inlineTailLoopFrame != 0 && idx == f.traceFuncIdx {
		target := f.inlineTargets.target(int(idx))
		if target == nil || !target.tailLoop() {
			return fmt.Errorf("missing inline tail target")
		}
		for i := target.paramCount() - 1; i >= 0; i-- {
			root := f.s.back()
			if root != nil && root.elemKind() == ekValue && root.st.kind == stLocalReg && root.st.index() == f.localBase+i {
				f.erase(root)
				f.stats.peep("inline-tail-identity-arg")
				continue
			}
			f.setLocal(nil, f.localBase+i, false)
		}
		f.zeroTailInlineLocals(target, f.localBase)
		f.branchToInlineTailLoop(f.inlineTailLoopFrame - 1)
		f.unreachable = true
		f.stats.peep("inline-tail-loop")
		return nil
	}
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("return_call: unknown function %d", idx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call: target %d result shape differs from caller", idx)
	}
	imported := f.importedFunctionCount()
	if int(idx) < imported {
		if custom, ok := f.customInstructions[idx]; ok && (pluginARM64Lowering(custom) != nil || instructionRecipeEligible(custom)) {
			// Custom bundles have no ordinary Wasm return-carrier conversion.
			// Their registered host shim is native-only, so it is not a fallback.
			if custom.CustomOutput != nil {
				return fmt.Errorf("return_call: custom output cannot cross a function boundary")
			}
			if err := f.emitCustomInstruction(custom, ft); err != nil {
				return err
			}
			return f.opReturn()
		}
		if f.importBindings != nil && int(idx) < len(f.importBindings) {
			binding := f.importBindings[idx]
			if binding.Dynamic || binding.CrossInstance {
				if !sigFitsDirectCrossTailABI(f.ft) || !sigFitsDirectCrossTailABI(ft) {
					return fmt.Errorf("return_call: imported target %d requires unsupported cross-instance tail ABI", idx)
				}
				return f.emitTailDynamicImportJump(ft, binding)
			}
		}
		var callErr error
		if f.syncHostCalls || len(ft.Results) != 0 {
			callErr = f.callHostSync(int(idx), ft)
		} else {
			callErr = f.callHost(int(idx), ft)
		}
		if callErr != nil {
			return callErr
		}
		return f.opReturn()
	}
	f.stats.call("tail-direct")
	target := int(idx) - imported
	callerRegisterABI := f.funcUsesTailRegisterABI(f.ft)
	targetRegisterABI := f.funcUsesTailRegisterABI(ft)
	if f.opt(optRegABI) && targetRegisterABI {
		jump := func() {
			site := f.a.Branch()
			rl := f.newCallReloc(site, target, true)
			rl.tail = f.canReuseSelfTailFrame() && sigIsIntOnly(ft)
			f.relocs = append(f.relocs, rl)
		}
		if callerRegisterABI {
			if int(idx) == int(f.traceFuncIdx) && f.canReuseSelfTailFrame() {
				// This native backedge no longer has a call relocation. Keep the
				// logical recursion visible to scheduler-bound finalization.
				f.hasLoop = true
				if f.sc != nil {
					f.sc.directPreparedBounded = false
				}
				entry := f.entryTrapEnd
				localEntry := f.selfTailLocalEntry()
				if localEntry != 0 {
					entry = localEntry
				}
				f.emitTailIntegerRegisterArgs(ft, localEntry != 0, func() {
					if f.threadSelfTailEntryTest(entry) {
						return
					}
					site := f.a.Branch()
					if !f.a.PatchBranch26(site, entry) {
						panic("arm64 self-tail backedge is out of range")
					}
				})
				f.stats.peep("tail-self-loop")
			} else if f.canReuseSelfTailFrame() && sigIsIntOnly(ft) {
				f.emitTailIntegerRegisterArgs(ft, false, func() { f.emitTailFrameRelease(); jump() })
			} else {
				f.emitTailRegisterJump(ft, jump)
			}
		} else {
			// Every return_call target has an offset-zero adapter, so a wrapper
			// caller enters it with the wrapper ABI and its own results buffer.
			// Unlike a trampoline record, the adapter record is discarded when
			// the target tails back to a wrapper, keeping tail cycles bounded.
			if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
				return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
			}
			f.emitTailWrapperJump(ft, func() {
				site := f.a.Branch()
				f.relocs = append(f.relocs, f.newCallReloc(site, target, false))
			})
		}
	} else {
		if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
			return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
		}
		f.emitTailWrapperJump(ft, func() {
			site := f.a.Branch()
			f.relocs = append(f.relocs, f.newCallReloc(site, target, false))
		})
	}
	f.unreachable = true
	return nil
}

func (f *fn) discardEHHandlersForTail() {
	if f.ehTryDepth != 0 {
		// A tail transfer discards every record in this frame. Use the shared
		// large-frame-safe restore instead of addressing record zero from SP.
		f.restorePreviousEHHandler(f.ehRecordOff(0))
	}
}

func (f *fn) emitTailFrameRelease() {
	f.discardEHHandlersForTail()
	f.emitCalleeRestoreEpilogue()
	at := f.a.Len()
	f.tailFrameSites = append(f.tailFrameSites, at)
	if f.smallFrameSlot {
		f.a.AddImm64(SP, SP, 0)
	} else {
		f.a.Movz64(X16, 0, 0)
		f.a.Movk64(X16, 0, 1)
		f.a.AddSPReg(X16)
	}
	if f.makesCalls {
		f.a.LdpPost(FP, LR, SP, 16)
	}
}

// canReuseSelfTailFrame admits the original non-GC register-ABI frame only.
// Re-entry starts before parameter setup and declared-local initialization.
// Interruptible/profiled functions retain their ordinary entry checks and maps.
func (f *fn) canReuseSelfTailFrame() bool {
	return buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop) && f.entryTrapEnd != 0 && f.localBase == 0 &&
		!f.loopInterruptible() && !profileEnabled && !f.moduleEH && f.gcFrameRoots == nil &&
		len(f.customInstructions) == 0 && len(f.intervalLast) == 0 && !f.lazyZero &&
		!f.scalarSummary.Eligible && sigIsIntOnly(f.ft)
}

func (f *fn) emitTailRegisterJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail call operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		slot := srcSlot
		mt := mtOf(typ)
		if mt.isFloat() {
			f.fld(fpArgRegs[fp], SP, f.spillOff(slot), mt == mtF64)
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, f.spillOff(slot))
			gp++
		}
		srcSlot += mt.stackSlots()
	}
	f.emitTailFrameRelease()
	emitJump()
}

func (f *fn) emitTailWrapperToRegisterJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail wrapper-to-register operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		slot := srcSlot
		mt := mtOf(typ)
		if mt.isFloat() {
			f.fld(fpArgRegs[fp], SP, f.spillOff(slot), mt == mtF64)
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, f.spillOff(slot))
			gp++
		}
		srcSlot += mt.stackSlots()
	}
	f.ld64(X12, SP, frResultsOff)
	f.emitTailFrameRelease()
	f.a.SubSP64(32)
	f.st64(SP, 8, X12)
	f.st64(SP, 24, LR)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	emitJump()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), 16)
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(X9, SP, 8)
	f.emitTailTrampolineStoreResults(ft, X9)
	// The register-ABI target returns module pins in registers, but this
	// trampoline returns in place of the wrapper-ABI caller's epilogue, whose
	// callers expect coherent cells.
	f.storeModuleGlobals(X16)
	f.ld64(LR, SP, 24)
	f.a.AddSP64(32)
	f.a.Ret()
}

func tailRegABIResultBytes(ft *wasm.CompType) int {
	slots := 0
	for _, typ := range ft.Results {
		slots += mtOf(typ).stackSlots()
	}
	bytes := (slots*8 + 15) &^ 15
	if bytes < 16 {
		bytes = 16
	}
	return bytes
}

func (f *fn) emitTailTrampolineStoreResults(ft *wasm.CompType, ptrReg Reg) {
	gp, fp, slot := 0, 0, 0
	for _, typ := range ft.Results {
		if isFloatValType(typ) {
			f.a.FStoreDisp(ptrReg, int32(slot*8), fpArgRegs[fp], wasm.EqualValType(typ, wasm.F64))
			fp++
		} else {
			f.st64(ptrReg, int32(slot*8), intArgRegs[gp])
			gp++
		}
		slot += mtOf(typ).stackSlots()
	}
}

func (f *fn) emitTailTrampolineLoadResults(ft *wasm.CompType, baseOff int32) {
	gp, fp, slot := 0, 0, 0
	for _, typ := range ft.Results {
		if isFloatValType(typ) {
			f.fld(fpArgRegs[fp], SP, baseOff+int32(slot*8), wasm.EqualValType(typ, wasm.F64))
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, baseOff+int32(slot*8))
			gp++
		}
		slot += mtOf(typ).stackSlots()
	}
}

// emitTailWrapperToAdapterJump tail-enters the internal descriptor target in
// X17 from a wrapper-ABI caller. Its register-ABI internal entry would return in
// registers to a caller that expects a results buffer, so the transfer enters
// the target's offset-0 adapter instead, found through the backlink word below
// the internal entry, exactly like a direct wrapper-to-register return_call.
// The target's own later tails discard the adapter's record, so mixed
// register/wrapper tail loops stay stack-bounded.
func (f *fn) emitTailWrapperToAdapterJump(ft *wasm.CompType) {
	f.emitTailWrapperJump(ft, func() {
		f.ld32(X16, X17, -4)
		f.a.Sub64(X17, X17, X16)
		f.a.Br(X17)
	})
}

func (f *fn) emitTailWrapperJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail wrapper operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	f.a.MovReg64(X0, linMemReg)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}
	f.ld64(X2, linMemReg, -int32(abi.TrapCellPtrOffset))
	f.a.MovReg64(X1, linMemReg)
	if !f.tailCallerUsesRegisterABI() {
		f.ld64(X3, SP, frResultsOff)
		f.emitTailFrameRelease()
		emitJump()
		return
	}

	f.emitTailFrameRelease()
	adapterPC := f.a.Adr(X16)
	f.recordPCRelative(adapterPC)
	f.patchAdr(adapterPC, f.adapterReturnOff)
	if f.policy.CompactNative {
		f.adapterReturnReferenced = true
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	emitJump()

	f.patchBranch19(nested, f.a.Len())
	resBytes := tailRegABIResultBytes(ft)
	frameBytes := resBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 0)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	emitJump()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.emitTailTrampolineLoadResults(ft, 0)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
}

// emitTailDynamicImportJump transfers a register-ABI tail call through the
// runtime import-dispatch tuple. A target wrapper entered from another wrapper
// reuses that wrapper's LR/result record; a direct internal caller receives one
// fixed trampoline record that restores its instance context and result
// registers. Repeated cross-instance tails therefore do not accumulate frames.
func (f *fn) emitTailDynamicImportJump(ft *wasm.CompType, b ImportBinding) error {
	if b.Dynamic && b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
		return fmt.Errorf("return_call: import dispatch index %d overflows displacement", b.ImportIndex)
	}
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 cross-tail operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)

	if b.Dynamic {
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.ld64(X16, linMemReg, -int32(offImportDispatchPtr))
		f.ld64(X10, X16, disp+runtime.ImportDispatchHomeLinMemOffset)
		f.ld64(X11, X16, disp+runtime.ImportDispatchTargetContextOffset)
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		f.a.AndImm64(X12, X12, ^runtime.ImportDispatchCallerTagMask)
	} else {
		f.a.MovImm64(X10, b.CalleeLinMem)
		f.a.MovImm64(X17, b.CalleeEntry)
		f.ld64(X12, linMemReg, -int32(offFuncRefDescPtr))
		f.ld64(X12, X12, runtime.FuncRefContextOffset)
		f.ld64(X11, X10, -int32(offFuncRefDescPtr))
		f.ld64(X11, X11, runtime.FuncRefContextOffset)
	}
	for _, reg := range []Reg{X10, X11, X12, X17} {
		f.pinned = f.pinned.add(reg)
	}
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(X0, X10)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}
	for _, reg := range []Reg{X10, X11, X12, X17} {
		f.pinned = f.pinned.remove(reg)
	}
	f.emitTailFrameRelease()

	transfer := func() {
		f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
		f.st64(X10, -int32(offTrapHandlerPtr), X9)
		f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
		f.st64(X10, -int32(offTrapStackReentry), X9)
		f.ld64(X9, linMemReg, -int32(offStackFence))
		f.st64(X10, -int32(offStackFence), X9)
		f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
		f.st64(X10, -int32(offTrapCellPtr), X9)
		f.a.MovReg64(X0, X10)
		f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
		f.a.MovReg64(X1, X10)
		f.ld64(X2, X10, -int32(offTrapCellPtr))
		f.a.Br(X17)
	}

	// A register-ABI function entered through its own wrapper can discard the
	// wrapper record as well, preserving the outer LR/results destination.
	adapterPC := f.a.Adr(X16)
	f.recordPCRelative(adapterPC)
	f.patchAdr(adapterPC, f.adapterReturnOff)
	if f.policy.CompactNative {
		f.adapterReturnReferenced = true
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	transfer()

	f.patchBranch19(nested, f.a.Len())
	// [caller linMem, caller context, results..., callee-saved..., pad, LR].
	csBytes := int(f.calleeSavedFullBytes())
	resBytes := tailRegABIResultBytes(ft)
	csOff := 16 + resBytes
	frameBytes := csOff + csBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, 0, linMemReg)
	f.st64(SP, 8, X12)
	if csBytes != 0 {
		f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 16)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	transfer()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.ld64(X10, SP, 0)
	f.ld64(X11, SP, 8)
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(linMemReg, X10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()
	if csBytes != 0 {
		f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.emitTailTrampolineLoadResults(ft, 16)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
	f.unreachable = true
	return nil
}

func arm64FuncTypeCarriesGCRefs(m *wasm.Module, ft *wasm.CompType) bool {
	if ft == nil {
		return false
	}
	for _, typ := range ft.Params {
		if arm64GCFrameRefType(m, typ) {
			return true
		}
	}
	for _, typ := range ft.Results {
		if arm64GCFrameRefType(m, typ) {
			return true
		}
	}
	return false
}

func (f *fn) returnCallRef(r *wasm.Reader) error {
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	return f.returnCallRefType(typeIdx, false)
}

func (f *fn) returnCallRefType(typeIdx uint32, checkSig bool) error {
	// The target null/type checks are later observable traps.
	f.materializePendingTraps()
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: bad type %d", typeIdx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call_ref: type %d result shape differs from caller", typeIdx)
	}
	callerRegABI := f.funcUsesTailRegisterABI(f.ft)
	targetRegABI := f.funcUsesTailRegisterABI(ft)
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: type %d exceeds bounded native identity", typeIdx)
	}
	refValue := f.popValue()
	if refValue.elemKind() == ekValue && refValue.st.kind == stFuncRef && refValue.st.aux < uint32(f.importedFunctionCount()) {
		importIndex := refValue.st.index()
		if f.importBindings != nil && importIndex < len(f.importBindings) {
			binding := f.importBindings[importIndex]
			if binding.Dynamic || binding.CrossInstance {
				if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
					return fmt.Errorf("return_call_ref: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
				}
				f.stats.call("tail-ref-foreign")
				return f.emitTailDynamicImportJump(ft, binding)
			}
		}
		var callErr error
		if f.syncHostCalls || len(ft.Results) != 0 {
			callErr = f.callHostSync(importIndex, ft)
		} else {
			callErr = f.callHost(importIndex, ft)
		}
		if callErr != nil {
			return callErr
		}
		return f.opReturn()
	}

	if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
		return fmt.Errorf("return_call_ref: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
	}
	ref := f.materialize(refValue)
	f.pinned = f.pinned.add(ref)
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	code := f.allocReg(0)
	f.ld64(code, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	// Per the Wasm typed-function-references / WasmGC spec, call_ref is statically
	// typed by validation and only traps on null funcref; skip the redundant dynamic
	// signature-hash check under v6 GC ABI unless delegated from return_call_indirect.
	if checkSig || !f.gcDisableLegacyHandleCast {
		f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	}
	home := f.allocReg(maskOf(ref, code))
	f.ld64(home, ref, runtime.TableEntryHomeLinMemOffset)
	targetContext := f.allocReg(maskOf(ref, code, home))
	f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapTailUnsupported)
	if arm64FuncTypeCarriesGCRefs(f.m, ft) {
		targetDomain := f.allocReg(maskOf(ref, code, home, targetContext))
		f.ld64(targetDomain, targetContext, runtime.InstanceContextGCDomainOffset)
		f.trapIfZero(targetDomain, true, true, trapTailUnsupported)
		callerDesc := f.allocReg(maskOf(ref, code, home, targetContext, targetDomain))
		f.ld64(callerDesc, linMemReg, -int32(offFuncRefDescPtr))
		f.trapIfZero(callerDesc, true, true, trapTailUnsupported)
		f.ld64(callerDesc, callerDesc, runtime.FuncRefContextOffset)
		f.ld64(callerDesc, callerDesc, runtime.InstanceContextGCDomainOffset)
		f.cmpRR(targetDomain, callerDesc, true)
		f.release(callerDesc)
		f.release(targetDomain)
		f.trapIf(condNE, trapTailUnsupported)
	}
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	roots := f.rootsBottomToTop()
	types := make([]machineType, len(roots))
	gcRoots := f.gcRootFlags(roots)
	for i, id := range roots {
		root := f.s.node(id)
		types[i] = rootMachineType(root)
	}
	f.pinned = f.pinned.add(code).add(home).add(targetContext)
	f.flush()
	savedLocals := append([]localDef(nil), f.locals...)
	// Move (code, home, targetContext) into (X17, X10, X11) without clobbering
	// aliases before extracting kind directly into X13 and stripping home tags.
	// X17 is outside gpAlloc so moving code first cannot clobber home or
	// targetContext.
	f.a.MovReg64(X17, code)
	switch {
	case home == X11 && targetContext == X10:
		f.a.MovReg64(X16, home)
		f.a.MovReg64(X11, targetContext)
		f.a.MovReg64(X10, X16)
	case targetContext == X10:
		f.a.MovReg64(X11, targetContext)
		if home != X10 {
			f.a.MovReg64(X10, home)
		}
	default:
		if home != X10 {
			f.a.MovReg64(X10, home)
		}
		if targetContext != X11 {
			f.a.MovReg64(X11, targetContext)
		}
	}
	f.a.LsrImm(X13, X10, abi.FuncRefEntryTagShift, false)
	f.stripDescriptorHomeTags(X10)
	f.pinned = f.pinned.remove(code).remove(home).remove(targetContext)
	f.release(code)
	f.release(home)
	f.release(targetContext)

	if f.opt(optRegABI) && targetRegABI {
		f.cmpImm(X13, uint32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.Bcond(condNE)
		f.cmpRR(X10, linMemReg, true)
		f.trapIf(condNE, trapTailUnsupported)
		if callerRegABI {
			f.emitTailRegisterJump(ft, func() { f.a.Br(X17) })
		} else {
			f.emitTailWrapperToAdapterJump(ft)
		}

		f.patchBranch19(wrapper, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
	}
	f.validateWrapperDescriptor(X13, X10)
	if arm64FuncTypeCarriesGCRefs(f.m, ft) {
		// Runtime-owned GC host thunks use the active caller context and can
		// reuse the ordinary wrapper-tail result pointer without a restoration
		// record. Ordinary host descriptors fail the domain check above.
		f.cmpImm(X13, uint32(abi.FuncRefHostThunkTagValue), true)
		notHost := f.a.Bcond(condNE)
		f.emitTailWrapperJump(ft, func() { f.a.Br(X17) })

		f.patchBranch19(notHost, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
	}
	f.emitTailDescriptorWrapperJump(ft)
	f.unreachable = true
	return nil
}

// emitTailDescriptorWrapperJump transfers the current activation through the
// descriptor target held in X17(code), X10(home linmem), and X11(context). It
// uses one fixed nested return record and therefore remains stack-bounded across
// arbitrary mutable-table and imported-reference tail chains.
func (f *fn) emitTailDescriptorWrapperJump(ft *wasm.CompType) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)

	f.ld64(X12, linMemReg, -int32(offFuncRefDescPtr))
	f.ld64(X12, X12, runtime.FuncRefContextOffset)
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(X0, X10)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}

	transfer := func() {
		f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
		f.st64(X10, -int32(offTrapHandlerPtr), X9)
		f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
		f.st64(X10, -int32(offTrapStackReentry), X9)
		f.ld64(X9, linMemReg, -int32(offStackFence))
		f.st64(X10, -int32(offStackFence), X9)
		f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
		f.st64(X10, -int32(offTrapCellPtr), X9)
		f.a.MovReg64(X0, X10)
		f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
		f.a.MovReg64(X1, X10)
		f.ld64(X2, X10, -int32(offTrapCellPtr))
		f.a.Br(X17)
	}

	// A wrapper-ABI caller has no adapter record below its frame. Preserve its
	// original result destination from the frame header and tail-enter the target
	// wrapper directly. Register-ABI callers still need the run-time adapter/direct
	// distinction below because only adapter entry carries an outer X3 record.
	if !f.tailCallerUsesRegisterABI() {
		f.ld64(X3, SP, frResultsOff)
		f.emitTailFrameRelease()
		f.cmpRR(X10, linMemReg, true)
		foreign := f.a.Bcond(condNE)
		transfer()

		// A foreign target would return to our caller with its instance state
		// installed, and our caller may be same-instance code that relies on its
		// own. One fixed record [LR, caller linmem, caller context, pad] returns
		// through a trampoline that restores it, like a non-tail cross-instance
		// call; the target still writes our caller's results buffer.
		f.patchBranch19(foreign, f.a.Len())
		csBytes := f.calleeSavedFullBytes()
		f.a.SubSP64(uint32(32 + csBytes))
		f.st64(SP, 0, linMemReg)
		f.st64(SP, 8, X12)
		if csBytes != 0 {
			f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, 16)
		}
		f.st64(SP, int32(24+csBytes), LR)
		trampolineADR := f.a.Adr(LR)
		f.recordPCRelative(trampolineADR)
		transfer()

		trampoline := f.a.Len()
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(16+csBytes))
		}
		f.a.PatchAdr(trampolineADR, trampoline)
		f.ld64(LR, SP, int32(24+csBytes))
		f.ld64(X10, SP, 0)
		f.ld64(X11, SP, 8)
		f.copyInstanceContext(X10, X11)
		f.a.MovReg64(linMemReg, X10)
		f.refreshCachedMemoryBoundAfterExternalCall()
		f.deriveModuleGlobals()
		f.derivePinnedGlobals()
		if csBytes != 0 {
			f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, 16)
		}
		f.a.AddSP64(uint32(32 + csBytes))
		f.a.Ret()
		return
	}

	f.emitTailFrameRelease()
	adapterPC := f.a.Adr(X16)
	f.recordPCRelative(adapterPC)
	f.patchAdr(adapterPC, f.adapterReturnOff)
	if f.policy.CompactNative {
		f.adapterReturnReferenced = true
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	transfer()

	f.patchBranch19(nested, f.a.Len())
	csBytes := int(f.calleeSavedFullBytes())
	resBytes := tailRegABIResultBytes(ft)
	csOff := 16 + resBytes
	frameBytes := csOff + csBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, 0, linMemReg)
	f.st64(SP, 8, X12)
	if csBytes != 0 {
		f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 16)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	transfer()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.ld64(X10, SP, 0)
	f.ld64(X11, SP, 8)
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(linMemReg, X10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()
	if csBytes != 0 {
		f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.emitTailTrampolineLoadResults(ft, 16)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
}

func (f *fn) returnCallIndirect(r *wasm.Reader) error {
	// Earlier operand traps precede table checks as well as callee effects.
	f.materializePendingTraps()
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_indirect: bad type %d", typeIdx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call_indirect: type %d result shape differs from caller", typeIdx)
	}
	if index := f.s.back(); index != nil && index.elemKind() == ekValue && index.st.kind == stConst && index.st.typ == mtI32 {
		if target, ok := f.constantPrivateTailTarget(typeIdx, tableIdx, uint64(uint32(index.st.cval))); ok {
			f.erase(index)
			f.stats.peep("tail-constant-private-table")
			return f.returnCallIndex(uint32(target))
		}
	}
	callerRegisterTail := f.opt(optRegABI) && f.funcUsesTailRegisterABI(f.ft)
	targetRegisterTail := f.opt(optRegABI) && f.funcUsesTailRegisterABI(ft)
	if !targetRegisterTail && funcTypeSlots(ft.Params) > abi.TailArgsSlots {
		return fmt.Errorf("return_call_indirect: type %d requires %d wrapper argument slots, limit %d", typeIdx, funcTypeSlots(ft.Params), abi.TailArgsSlots)
	}
	if f.stagedTailDescriptors && f.importBindings != nil {
		idx := f.materialize(f.popValue())
		f.canonicalizeTableOperand(idx, tableIdx)
		f.pinned = f.pinned.add(idx)
		tbl := f.allocReg(0)
		f.loadTableDescriptor(tbl, tableIdx)
		ln := f.allocReg(maskOf(tbl))
		f.ld32(ln, tbl, 0)
		f.cmpRR(idx, ln, f.tableAddr64(tableIdx))
		f.release(ln)
		f.trapIf(condAE, trapIndirectOOB)
		f.a.LslImm64(idx, idx, 5)
		f.a.Add64(idx, idx, tbl)
		f.ld64(idx, idx, 8+runtime.TableEntryRefSlotOffset)
		f.release(tbl)
		f.pinned = f.pinned.remove(idx)
		f.pushReg(idx, mtI64)
		return f.returnCallRefType(typeIdx, true)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_indirect: type %d exceeds bounded native identity", typeIdx)
	}
	idx := f.materialize(f.popValue())
	f.canonicalizeTableOperand(idx, tableIdx)
	f.pinned = f.pinned.add(idx)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	ln := f.allocReg(maskOf(tbl))
	f.ld32(ln, tbl, 0)
	f.cmpRR(idx, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB)
	f.a.LslImm64(idx, idx, 5)
	f.a.Add64(idx, idx, tbl)
	f.release(tbl)
	code := f.allocReg(maskOf(idx))
	f.ld64(code, idx, 8)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	if !f.immutableTableTyped || f.immutableTableType != canon {
		f.checkCallType(idx, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idx, code))
	}
	home := f.allocReg(maskOf(idx, code))
	f.ld64(home, idx, 8+runtime.TableEntryHomeLinMemOffset)
	kind := f.descriptorEntryKind(home, maskOf(idx, code, home))
	f.stripDescriptorHomeTags(home)
	f.cmpRR(home, linMemReg, true)
	f.trapIf(condNE, trapTailUnsupported)
	wantKind := uint32(abi.FuncRefLocalWrapperTagValue)
	if targetRegisterTail {
		wantKind = uint32(abi.FuncRefInternalTagValue)
	}
	f.cmpImm(kind, wantKind, true)
	f.trapIf(condNE, trapTailUnsupported)
	f.release(kind)
	f.release(home)
	f.pinned = f.pinned.remove(idx)
	f.release(idx)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)
	jump := func() {
		f.ld64(X16, linMemReg, -int32(offSpillRegion))
		f.a.Br(X16)
	}
	if targetRegisterTail {
		if callerRegisterTail {
			f.emitTailRegisterJump(ft, jump)
		} else {
			f.emitTailWrapperToRegisterJump(ft, jump)
		}
	} else {
		if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
			return fmt.Errorf("return_call_indirect: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
		}
		f.emitTailWrapperJump(ft, jump)
	}
	f.unreachable = true
	return nil
}

func (f *fn) emitCustomInstruction(custom railcore.CustomInstruction, ft *wasm.CompType) error {
	if pluginARM64Lowering(custom) == nil {
		return f.emitInstructionRecipe(custom, ft)
	}
	start := f.a.Len()
	err := f.emitPluginARM64(pluginARM64Lowering(custom), custom.InputWidths, custom.ResultWidth, len(ft.Results), custom.CustomInputs, custom.CustomOutput)
	if err == nil {
		f.recordOpaquePlugin(start, f.a.Len())
	}
	return err
}

// inCallSiteLoop reports whether the current call site is nested in a Wasm loop.
func (f *fn) inCallSiteLoop() bool {
	for i := len(f.ctrl) - 1; i >= 0; i-- {
		if f.ctrl[i].kind == cfLoop {
			return true
		}
	}
	return false
}

// callHost lowers a call to a VOID imported (host) function. Native wasm code
// cannot call back into Go without cgo, so the call is LOGGED to an in-memory
// buffer (at [linMem-offCustomCtx]) and replayed on the Go stack after the wasm
// function returns. Fire-and-forget: no result. Returning imports take the
// synchronous re-entry path instead (callHostSync). The caller (emitCall) routes
// by result arity, so ft here always has zero results.
func (f *fn) callHost(importIdx int, ft *wasm.CompType) error {
	f.stats.call(callKindHost)
	p := len(ft.Params)
	types, argSlot := f.flushSuffix(p)
	// The logger does not leave native execution; only its fixed X9-X11 scratch
	// bank needs preservation. Locals and value-pinned globals share that extended
	// pin bank, so home both before reusing it without evicting unrelated GP/FP pins.
	hostLogScratch := maskOf(X9, X10, X11)
	f.spillLocalsForClobbers(hostLogScratch, 0)
	f.storePinnedGlobalsIn(hostLogScratch, false)
	if p > 0 {
		f.ld32(X0, SP, f.spillOff(argSlot)) // first param
	} else {
		f.a.MovImm64(X0, 0) // zero (no flag side effect on arm64)
	}
	// The extended pin bank has already been homed, so X0/X9/X10/X11 are free
	// for the async host-log sequence below.
	f.ld64(X11, linMemReg, -int32(offCustomCtx)) // X11 = host-call log
	f.ld32(X9, X11, 0)                           // count
	f.a.AddShifted(X10, X11, X9, 3, false)       // entry = log + count*8
	f.leaDisp(X10, X10, 8, true)                 // + 8 header
	f.a.MovImm64(X16, uint64(uint32(importIdx)))
	f.st32(X10, 0, X16)
	f.st32(X10, 4, X0)
	f.a.AddImm32(X9, X9, 1) // count++
	f.st32(X11, 0, X9)
	f.dropFlushedSuffix(types, p)
	f.derivePinnedGlobalsIn(hostLogScratch)
	// The legacy non-STACK_REG model restores the selected local pins eagerly.
	// STACK_REG leaves them memory-resident and recovers each on its next read.
	f.reloadLocalsForClobbers(hostLogScratch, 0)
	return nil
}

func funcTypeUsesV128(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if wasm.EqualValType(t, wasm.V128) {
			return true
		}
	}
	for _, t := range ft.Results {
		if wasm.EqualValType(t, wasm.V128) {
			return true
		}
	}
	return false
}

func funcTypeSlots(ts []wasm.ValType) int {
	n := 0
	for _, t := range ts {
		n += mtOf(t).stackSlots()
	}
	return n
}

func (f *fn) syncHostAddress(base Reg, disp int32, size int) (Reg, int32) {
	if disp >= 0 && disp%int32(size) == 0 && disp/int32(size) <= 0xfff {
		return base, disp
	}
	f.a.MovImm64(X16, uint64(uint32(disp)))
	f.a.Add64(X16, base, X16)
	return X16, 0
}

func (f *fn) syncHostStore64(base Reg, disp int32, src Reg) {
	addr, off := f.syncHostAddress(base, disp, 8)
	f.st64(addr, off, src)
}

func (f *fn) syncHostLoad64(dst, base Reg, disp int32) {
	addr, off := f.syncHostAddress(base, disp, 8)
	f.ld64(dst, addr, off)
}

func (f *fn) syncHostStoreV128(base Reg, disp int32, src Reg) {
	addr, off := f.syncHostAddress(base, disp, 16)
	f.a.VMovdquStoreDisp(addr, off, src)
}

func (f *fn) syncHostLoadV128(dst, base Reg, disp int32) {
	addr, off := f.syncHostAddress(base, disp, 16)
	f.a.VMovdquLoadDisp(dst, addr, off)
}

// callHostSync lowers a call to a RETURNING imported (host) function via the
// synchronous re-entry protocol (see src/core/runtime/hostcall_arm64.go). The p
// params are marshaled into the off-heap control frame (at [linMem-offCustomCtx]);
// `blr [ctrl+hcTrampoline]` runs the shared hostCallStub, which saves the wasm
// register state and unwinds to Go; Go runs the host function, writes the
// results, and resumes here; the rN results are read out of the control frame
// onto the operand stack.
//
// hostCallStub saves and resumeNative restores the callee-saved registers
// (X19..linMemReg, low 64 bits of V8..V15), but the extended local-pin pool also
// uses caller-saved X8..X11 and vector values may occupy the full 128 bits.
// Pinned locals are therefore homed before the transition and restored under the
// old non-STACK_REG model. Value-pinned and module-pinned globals are also synced
// around the call: the host may read or write the instance's globals through
// their cells.
func (f *fn) callHostSync(importIdx int, ft *wasm.CompType) error {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	nativeDeadStructType := f.nativeDeadStructType
	f.nativeDeadStructType = 0
	nativeDeadArrayBatchBytes := f.nativeDeadArrayBatchBytes
	f.nativeDeadArrayBatchBytes = 0
	nativeDeadStructBatchType := f.nativeDeadStructBatchType
	f.nativeDeadStructBatchType = 0
	nativeStructAllocation := f.nativeStructAllocation
	f.nativeStructAllocation = 0
	nativeArrayHelper, nativeArrayType := f.nativeArrayHelper, f.nativeArrayType
	f.nativeArrayHelper = 0
	nativeDeadArrayBytes := f.nativeDeadArrayBytes
	f.nativeDeadArrayBytes = 0
	f.stats.call(callKindHostSync)
	if buildfeatures.Threads != 0 && uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 {
		f.atomicHelperUses |= shared.AtomicHelperBridgeUses(uint32(importIdx)&^shared.AtomicWaitDispatchBit, ft.Params)
	}
	// Blocking waits use the complete host frame and GC callsite maps. Other
	// atomic helpers retain the compact internal transition.
	atomicWait := uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 &&
		(uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait32 || uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait64)
	internalGC := uint32(importIdx)&gcStructDispatchBit != 0 || uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 && !atomicWait
	p := len(ft.Params)
	notifyIndex := uint32(0)
	notifyFast := uint32(importIdx) == shared.AtomicWaitDispatchBit|shared.AtomicHelperNotify && buildfeatures.Threads != 0 && f.opt(optAtomicNotifyEmpty) && (p == 3 || p == 4)
	if notifyFast && p == 4 {
		top := f.s.back()
		if top.st.kind != stConst {
			notifyFast = false
		} else {
			notifyIndex = uint32(top.st.cval)
		}
	}

	var rootOffsets []uint32
	recordRoots := false
	if buildfeatures.GC != 0 && !internalGC {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(p)
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	paramSlots := funcTypeSlots(ft.Params)
	resultSlots := funcTypeSlots(ft.Results)
	internalGCHelper := uint32(importIdx)&gcStructDispatchBit != 0
	slotLimit := maxSyncHostSlots
	if internalGCHelper {
		slotLimit = f.syncHostSlots
	}
	wide := internalGCHelper && (paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots)
	if paramSlots > slotLimit || resultSlots > slotLimit {
		return fmt.Errorf("host import %d uses %d param slot(s), %d result slot(s); synchronous host frame supports at most %d slots in each direction", importIdx, paramSlots, resultSlots, slotLimit)
	}

	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	// Dynamic wait mismatch can use any declared shared memory. Notify keeps
	// its existing compact admission; other notify forms are already native
	// after marshaling through notifyEmptyShortcut.
	atomicFast := d >= p && (atomicWait && (p == 4 || p == 5) ||
		f.threadedMemory0 && !f.memoryAddr64(0) && notifyFast && p == 3)
	atomicIndex, atomicOffset := uint32(0), uint64(0)
	if atomicFast {
		offsetSlot := d - 1
		if atomicWait && p == 5 {
			index := f.s.node(roots[d-1]).st
			atomicFast = index.kind == stConst && uint64(index.cval) <= 0xffffffff
			atomicIndex = uint32(index.cval)
			offsetSlot--
		}
		offset := f.s.node(roots[offsetSlot]).st
		atomicOffset = uint64(offset.cval)
		atomicFast = atomicFast && offset.kind == stConst && f.memoryShared(atomicIndex) &&
			(atomicWait || atomicOffset <= 0xffffffff)
	}
	growFast := uint32(importIdx) == shared.AtomicWaitDispatchBit|shared.AtomicHelperMemoryGrow &&
		(p == 1 || p == 2) && f.s.node(roots[d-p]).st.kind != stConst
	growIndex := uint32(0)
	if growFast && p == 2 {
		index := f.s.node(roots[d-1]).st
		growFast = index.kind == stConst
		growIndex = uint32(index.cval)
	}
	// Keep the helper when the selected directory entry exceeds scaled LDR64.
	growFast = growFast && uint64(growIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset <= 0xfff*8
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)

	hostGPClobbers, hostFPClobbers := ^regMask(0), ^regMask(0)
	preserveHostGPPins := f.dynamicHostFast && f.cacheImportDispatch &&
		f.m.ImportedFuncCount() == 1 && importIdx == 0 && f.fpinnedLocalMask == 0 &&
		len(ft.Params) == 1 && ft.Params[0] == wasm.I32 &&
		len(ft.Results) == 1 && ft.Results[0] == wasm.I32
	if preserveHostGPPins {
		preserve := hostCallPreservedGP
		if f.tracksGCFrameRoots() {
			for x := 0; x < f.nLocals; x++ {
				if f.gcFrameLocal(x) {
					if reg, isFloat, ok := f.pinReg(x); ok && !isFloat {
						preserve = preserve.remove(reg)
					}
				}
			}
		}
		hostGPClobbers &^= preserve
	} else if internalGC && f.gcDisableLegacyHandleCast && f.tracksGCFrameRoots() {
		// Preserve non-GC integer locals in callee-saved registers across v6 GC
		// helpers, but ALWAYS spill GC-reference locals so gcHelperRoots sees
		// live references in their frame slots and can patch relocated pointers.
		preserve := hostCallPreservedGP
		for x := 0; x < f.nLocals; x++ {
			if f.gcFrameLocal(x) {
				if reg, isFloat, ok := f.pinReg(x); ok && !isFloat {
					preserve = preserve.remove(reg)
				}
			}
		}
		hostGPClobbers &^= preserve
	}

	// Zero-flush v6 struct.new / struct.set fast path: preserves operand-stack
	// values below the arguments (stConst, stSlot, stLocalRef, stLocalReg, and
	// non-scratch GP stReg) AND keeps pinned locals in registers on the fast
	// path! On the rare slow path (overflow/poll/null/SATB-full), f.flush() and
	// spillLocalsForClobbers home everything for exact GC root scanning, then
	// reload any clobbered below-regs and pinned locals before merging at done.
	// Record pending array-length local for dominating array.new_default / array.new
	// (used by v6 static loop bounds-check elision when immediately stored via local.set).
	f.v6PendingArrLen = 0
	if buildfeatures.GC != 0 && internalGC && f.gcDisableLegacyHandleCast && len(f.ctrl) == 1 && d >= p &&
		(nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform) {
		lenNodeIdx := d - 2 // args: [len, typeIdx] or [initVal, len, typeIdx]
		if lenNodeIdx >= 0 && lenNodeIdx < len(roots) {
			st := f.s.node(roots[lenNodeIdx]).st
			if (st.kind == stLocalRef || st.kind == stLocalReg) && st.aux < 64 {
				f.v6PendingArrLen = int16(st.aux) + 1
			}
		}
	}

	preFlushGCDone := -1
	preFlushDstReg := X0
	v6FusedSet := false
	var savedNullChecked uint64
	savedStructBase := 0
	f.v6LastPFCold = false
	f.v6LastPFFallbackN = 0
	var savedBelowBuf [8]storage
	var savedBelowSlotsBuf [8]uint32
	var savedLocalStatesBuf [64]locState
	var savedBelow []storage
	var savedBelowSlots []uint32
	var savedLocalStates []locState
	if buildfeatures.GC != 0 && internalGC && f.gcDisableLegacyHandleCast && !wide && d >= p && f.pinned == 0 && f.fpinned == 0 {
		helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
		canPreFlush := (nativeStructAllocation != 0 && helperID == gcStructAllocOne && d >= p && p > 1 && p-1 <= 16) ||
			(nativeStructAllocation != 0 && helperID == gcStructAllocDefault && d >= p && p == 1 && len(ft.Results) == 1) ||
			(nativeArrayHelper == gcArrayAllocDefault && d >= p && p == 2 && len(ft.Results) == 1) ||
			(nativeArrayHelper == gcArrayAllocUniform && d >= p && p == 3 && len(ft.Results) == 1) ||
			(helperID == gcArrayAllocFixed && d >= p && p >= 2 && p-2 <= 16 && len(ft.Results) == 1) ||
			(helperID == gcStructSet && p == 4 && len(ft.Results) == 0) ||
			(helperID == gcArraySet && p == 4 && len(ft.Results) == 0) ||
			((helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) && d >= p && p == 1 && len(ft.Results) == 1)
		if canPreFlush {
			pfScratchMask := regMask(1)<<X12 | regMask(1)<<X13 | regMask(1)<<X14 | regMask(1)<<X16 | regMask(1)<<X17
			if helperID == gcAnyConvertExtern || helperID == gcExternConvertAny {
				pfScratchMask = regMask(1)<<X16 | regMask(1)<<X17
			} else if helperID == gcStructAllocOne || helperID == gcStructAllocDefault || nativeArrayHelper == gcArrayAllocDefault || helperID == gcArrayAllocFixed || helperID == gcStructSet || helperID == gcArraySet {
				pfScratchMask = regMask(1)<<X14 | regMask(1)<<X16 | regMask(1)<<X17
			}
			belowOK := f.pinnedLocalMask.union(f.reserved)&pfScratchMask == 0
			if belowOK {
				// Materialize any deferred expression nodes (e.g. i32.and, i32.shl,
				// i32.add) or deferred memory loads on the value stack into GP/FP
				// registers outside pfScratchMask so pre-flush shortcuts don't miss
				// and fall back to full f.flush() spills.
				f.pinned = pfScratchMask
				for i := 0; i < d; i++ {
					node := f.s.node(roots[i])
					if node.st.typ.isV128() {
						continue
					}
					if node.elemKind() == ekDeferred || node.st.kind == stMemRef {
						f.materializeByType(node)
					} else if node.elemKind() == ekValue && node.st.kind == stReg &&
						(node.st.typ == mtI32 || node.st.typ == mtI64) && pfScratchMask.has(node.st.reg) {
						if dst := f.allocRegOrNone(pfScratchMask); dst != regNone {
							old := node.st.reg
							f.a.MovReg64(dst, old)
							f.regUser[old] = nilNodeID
							f.regUser[dst] = roots[i]
							node.st.reg = dst
						}
					}
				}
				f.pinned = 0
			}
			var belowRegMask regMask
			var canonSlot uint32
			mayAlloc := arm64GCHelperMayAllocate(helperID) || arm64GCHelperMayAllocate(nativeArrayHelper)
			for i := 0; i < d-p; i++ {
				node := f.s.node(roots[i])
				if node.elemKind() != ekValue {
					belowOK = false
					break
				}
				st := node.st
				switch st.kind {
				case stConst:
				case stSlot:
					if st.aux != canonSlot {
						belowOK = false
					}
				case stLocalRef, stLocalReg, stGlobalRef:
					// Allocating slow paths flush below-args to spill slots (and relocate
					// those spill slots, not a dead local's home slot), so restorePreFlushStack
					// must not re-materialize a GC root from an un-relocated local/global ref.
					if mayAlloc && st.hasGCRoot() {
						belowOK = false
					}
				case stReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						// Pre-flush shortcuts never touch FP registers.
					} else if (st.typ != mtI32 && st.typ != mtI64) || pfScratchMask.has(st.reg) {
						belowOK = false
					} else {
						belowRegMask = belowRegMask.add(st.reg)
					}
				default:
					belowOK = false
				}
				if st.typ.isV128() {
					canonSlot += 2
				} else {
					canonSlot++
				}
				if !belowOK {
					break
				}
			}
			// Pick a result register for struct.new that does not collide with
			// any stReg value below it or any pinned/reserved register.
			if belowOK && (helperID == gcStructAllocOne || helperID == gcStructAllocDefault || nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform || helperID == gcArrayAllocFixed || helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) {
				if helperID == gcStructAllocOne && f.v6StructSetDstReg != regNone && d == p && !pfScratchMask.has(f.v6StructSetDstReg) {
					preFlushDstReg = f.v6StructSetDstReg
					v6FusedSet = true
				} else {
					blocked := belowRegMask.union(f.pinnedLocalMask).union(f.reserved).union(pfScratchMask)
					found := false
					for _, cand := range [...]Reg{X0, X1, X2, X3, X4, X5, X6, X7, X8, X9, X12, X13} {
						if !blocked.has(cand) {
							preFlushDstReg = cand
							found = true
							break
						}
					}
					if !found {
						belowOK = false
					}
				}
			}
			extractPFArg := func(id nodeID) (v6StructPreFlushArg, bool) {
				node := f.s.node(id)
				if node.elemKind() != ekValue {
					return v6StructPreFlushArg{}, false
				}
				st := node.st
				switch st.kind {
				case stConst:
					return v6StructPreFlushArg{kind: 0, constVal: uint64(st.cval)}, true
				case stLocalReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						return v6StructPreFlushArg{kind: 5, reg: st.reg}, true
					}
					if st.typ != mtI32 && st.typ != mtI64 {
						return v6StructPreFlushArg{}, false
					}
					nn := st.aux < 64 && (f.v6NonNullLocalMask|f.v6NullCheckedLocalMask)&(1<<st.aux) != 0
					return v6StructPreFlushArg{kind: 1, reg: st.reg, nonNull: nn, localIdx: int(st.aux) + 1}, true
				case stReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						return v6StructPreFlushArg{kind: 5, reg: st.reg}, true
					}
					if (st.typ != mtI32 && st.typ != mtI64) || pfScratchMask.has(st.reg) {
						return v6StructPreFlushArg{}, false
					}
					nn := f.v6NonNullStackID != nilNodeID && id == f.v6NonNullStackID
					return v6StructPreFlushArg{kind: 1, reg: st.reg, nonNull: nn}, true
				case stSlot:
					if st.typ != mtI32 && st.typ != mtI64 && st.typ != mtF32 && st.typ != mtF64 {
						return v6StructPreFlushArg{}, false
					}
					return v6StructPreFlushArg{kind: 2, slot: int(st.aux)}, true
				case stLocalRef:
					if st.typ != mtI32 && st.typ != mtI64 && st.typ != mtF32 && st.typ != mtF64 {
						return v6StructPreFlushArg{}, false
					}
					nn := st.aux < 64 && (f.v6NonNullLocalMask|f.v6NullCheckedLocalMask)&(1<<st.aux) != 0
					return v6StructPreFlushArg{kind: 3, slot: int(st.aux), nonNull: nn, localIdx: int(st.aux) + 1}, true
				case stGlobalRef:
					if (st.typ != mtI32 && st.typ != mtI64) || st.aux > 4095 {
						return v6StructPreFlushArg{}, false
					}
					return v6StructPreFlushArg{kind: 4, slot: int(st.aux)}, true
				default:
					return v6StructPreFlushArg{}, false
				}
			}
			if belowOK && helperID == gcStructAllocOne {
				var pfArgs [16]v6StructPreFlushArg
				nFields := p - 1
				okAll := true
				for i := 0; i < nFields; i++ {
					a, ok := extractPFArg(roots[d-p+i])
					if !ok {
						okAll = false
						break
					}
					pfArgs[i] = a
				}
				if okAll {
					preFlushGCDone = f.v6StructAllocPreFlushShortcut(nativeStructAllocation-1, pfArgs[:nFields], preFlushDstReg)
				}
			} else if belowOK && helperID == gcStructAllocDefault {
				preFlushGCDone = f.v6StructAllocDefaultPreFlushShortcut(nativeStructAllocation-1, preFlushDstReg)
			} else if belowOK && nativeArrayHelper == gcArrayAllocDefault {
				lenArg, ok1 := extractPFArg(roots[d-2])
				if ok1 {
					preFlushGCDone = f.v6ArrayAllocDefaultPreFlushShortcut(nativeArrayType, lenArg, preFlushDstReg)
				}
			} else if belowOK && nativeArrayHelper == gcArrayAllocUniform {
				initArg, ok1 := extractPFArg(roots[d-3])
				lenArg, ok2 := extractPFArg(roots[d-2])
				if ok1 && ok2 {
					preFlushGCDone = f.v6ArrayAllocUniformPreFlushShortcut(nativeArrayType, initArg, lenArg, preFlushDstReg)
				}
			} else if belowOK && helperID == gcArrayAllocFixed && f.s.node(roots[d-2]).st.kind == stConst && f.s.node(roots[d-1]).st.kind == stConst {
				arrType := uint32(f.s.node(roots[d-2]).st.cval)
				nElems := p - 2
				var pfArgs [16]v6StructPreFlushArg
				okAll := true
				for i := 0; i < nElems; i++ {
					a, ok := extractPFArg(roots[d-p+i])
					if !ok {
						okAll = false
						break
					}
					pfArgs[i] = a
				}
				if okAll {
					preFlushGCDone = f.v6ArrayAllocFixedPreFlushShortcut(arrType, pfArgs[:nElems], preFlushDstReg)
				}
			} else if belowOK && helperID == gcStructSet {
				refArg, ok1 := extractPFArg(roots[d-4])
				valArg, ok2 := extractPFArg(roots[d-3])
				if ok1 && ok2 {
					preFlushGCDone = f.v6StructSetPreFlushShortcut(f.nativeStructType, f.nativeStructField, refArg, valArg)
				}
			} else if belowOK && (helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) {
				refArg, ok1 := extractPFArg(roots[d-1])
				if ok1 {
					preFlushGCDone = f.v6AnyConvertExternPreFlushShortcut(refArg, preFlushDstReg)
				}
			} else if belowOK && helperID == gcArraySet && f.s.node(roots[d-1]).st.kind == stConst {
				typeIndex := uint32(f.s.node(roots[d-1]).st.cval)
				refArg, ok1 := extractPFArg(roots[d-4])
				idxArg, ok2 := extractPFArg(roots[d-3])
				valArg, ok3 := extractPFArg(roots[d-2])
				if ok1 && ok2 && ok3 {
					preFlushGCDone = f.v6ArraySetPreFlushShortcut(typeIndex, refArg, idxArg, valArg)
				}
			}
			if preFlushGCDone >= 0 {
				savedNullChecked = f.v6NullCheckedLocalMask
				if helperID == gcStructSet && f.v6StructBaseLocal > 0 && f.v6StructBaseLocal-1 < f.nLocals {
					if d := f.locals[f.v6StructBaseLocal-1]; d.reg != regNone && (d.state == lsReg || d.state == lsStackReg) {
						savedStructBase = f.v6StructBaseLocal
					}
				}
				nBelow := d - p
				if nBelow <= len(savedBelowBuf) {
					savedBelow = savedBelowBuf[:nBelow]
					savedBelowSlots = savedBelowSlotsBuf[:nBelow]
				} else {
					savedBelow = make([]storage, nBelow)
					savedBelowSlots = make([]uint32, nBelow)
				}
				for i := 0; i < nBelow; i++ {
					savedBelow[i] = f.s.node(roots[i]).st
					savedBelowSlots[i] = slotOf[i]
				}
				if f.nLocals > 0 {
					if f.nLocals <= len(savedLocalStatesBuf) {
						savedLocalStates = savedLocalStatesBuf[:f.nLocals]
					} else {
						savedLocalStates = make([]locState, f.nLocals)
					}
					for x := 0; x < f.nLocals; x++ {
						savedLocalStates[x] = f.locals[x].state
					}
				}
			}
		}
	}

	// Capture pre-flush argument hints (constants & preserved pinned GP locals)
	// for v6 inline struct.new so the fast path avoids SP store-to-load stalls.
	var v6ArgHintsBuf [8]v6StructArgHint
	var v6ArgHints []v6StructArgHint
	if preFlushGCDone < 0 && buildfeatures.GC != 0 && nativeStructAllocation != 0 && f.gcDisableLegacyHandleCast && d >= p && p > 1 && p-1 <= len(v6ArgHintsBuf) {
		nFields := p - 1
		v6ArgHints = v6ArgHintsBuf[:nFields]
		for i := 0; i < nFields; i++ {
			st := f.s.node(roots[d-p+i]).st
			h := v6StructArgHint{pinReg: regNone}
			if st.kind == stConst {
				h.isConst = true
				h.constVal = uint64(st.cval)
			} else if st.kind == stLocalReg && hostCallPreservedGP.has(st.reg) && (st.typ == mtI32 || st.typ == mtI64) {
				h.pinReg = st.reg
			}
			v6ArgHints[i] = h
		}
	}

	pfColdActive := preFlushGCDone >= 0 && f.v6LastPFCold
	var pfMainBuf []byte
	pfStubOff := 0
	pfResumePC := 0
	pfColdRetOff := -1
	pfFloatSiteStart := 0
	if pfColdActive {
		pfResumePC = f.a.Len()
		pfMainBuf = f.a.B
		f.clearFrameForward()
		f.fpFrameForwardEnd = 0
		f.a.B = f.v6ColdBuf
		pfStubOff = f.a.Len()
		pfFloatSiteStart = len(f.scratchState().floatPoolSites)
	}

	f.flushV6HoistedAllocPtr()
	f.flush() // operands to canonical slot-width slots
	f.spillLocalsForClobbers(hostGPClobbers, hostFPClobbers)
	if regallocCheckEnabled {
		f.checkHostSyncHomes(hostGPClobbers, hostFPClobbers)
	}
	f.storePinnedGlobals(false) // coherence/preservation for value-pinned caller-saved globals
	if !internalGC {
		// Internal GC helpers cannot observe or mutate numeric module-global cells,
		// and their module-pinned registers are preserved by the parked transition.
		f.storeModuleGlobals(X9)
	}

	atomicDone := -1
	if buildfeatures.Threads != 0 && (atomicFast || growFast) {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if growFast {
			atomicDone = f.emitSharedMemoryGrowZeroFastPath(int(slotOf[d-p]), growIndex)
		} else {
			atomicDone = f.emitAtomicWaitFastPath(uint32(importIdx)&^shared.AtomicWaitDispatchBit, int(slotOf[d-p]), atomicIndex, atomicOffset)
		}
		if notifyFast {
			f.stats.peep("atomic-notify-empty")
		}
	}

	gcDone := -1
	v6DirectX0 := false
	if buildfeatures.GC != 0 {
		if nativeDeadArrayBatchBytes != 0 && !wide {
			gcDone = f.deadObjectCountShortcut(nativeDeadArrayBatchBytes, 8, int(slotOf[d-p]))
		}
		if nativeDeadStructBatchType != 0 && !wide {
			gcDone = f.deadStructBatchShortcut(nativeDeadStructBatchType-1, int(slotOf[d-p]))
		}
		if nativeDeadStructType != 0 && !wide {
			gcDone = f.deadStructShortcut(nativeDeadStructType - 1)
		}

		if preFlushGCDone < 0 && nativeArrayHelper != 0 && !wide {
			if f.gcDisableLegacyHandleCast {
				if nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform {
					gcDone = f.v6ArrayAllocShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
					v6DirectX0 = gcDone >= 0
				} else if nativeArrayHelper == gcArrayGet {
					gcDone = f.v6ArrayGetShortcut(nativeArrayType, int(slotOf[d-p]))
				} else if nativeArrayHelper == gcArraySet {
					gcDone = f.v6ArraySetShortcut(nativeArrayType, int(slotOf[d-p]))
				}
			} else if nativeDeadArrayBytes != 0 {
				gcDone = f.deadObjectShortcut(nativeDeadArrayBytes, 8)
			} else if nativeArrayHelper == gcArrayCopy {
				gcDone = f.arrayScalarCopyShortcut(nativeArrayType, int(slotOf[d-p]))
			} else if nativeArrayHelper == gcArrayAllocUniform || nativeArrayHelper == gcArrayAllocDefault {
				gcDone = f.arrayAllocationShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
			} else {
				gcDone = f.arrayScalarShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
				if gcDone < 0 && nativeArrayHelper == gcArraySet {
					gcDone = f.arrayReferenceStoreShortcut(nativeArrayType, int(slotOf[d-p]))
				}
			}
		}

		if preFlushGCDone < 0 && nativeStructAllocation != 0 && !wide {
			helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
			if f.gcDisableLegacyHandleCast {
				if helperID == gcStructAllocDefault {
					gcDone = f.v6StructAllocDefaultShortcut(nativeStructAllocation - 1)
					v6DirectX0 = gcDone >= 0
				} else if helperID == gcStructAllocOne {
					gcDone = f.v6StructAllocOneShortcut(nativeStructAllocation-1, int(slotOf[d-p]), v6ArgHints)
					v6DirectX0 = gcDone >= 0
				}
			} else if helperID == gcStructAllocOne {
				gcDone = f.structAllocationShortcut(nativeStructAllocation-1, int(slotOf[d-p]))
			}
		}

		if preFlushGCDone < 0 && gcDone < 0 && uint32(importIdx)&gcStructDispatchBit != 0 && !wide {
			helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
			switch helperID {
			case gcStructGet:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6StructGetShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				} else {
					gcDone = f.structScalarShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				}
			case gcStructSet:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6StructSetShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				}
			case gcArrayLen:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6ArrayLenShortcut(int(slotOf[d-p]))
				} else {
					gcDone = f.arrayLenShortcut(int(slotOf[d-p]))
				}
			case gcArrayCopy:
				if f.gcDisableLegacyHandleCast && f.v6PendingArrayCopyRef {
					gcDone = f.v6ArrayCopyRefShortcut(int(slotOf[d-p]))
				}
			}
		}
	}

	// Marshal params into the control frame as wrapper-ABI slots. A v128 occupies
	// two adjacent little-endian uint64 slots, exactly like Invoke and cross-
	// instance wrapper calls.
	f.ld64(X11, linMemReg, -int32(offCustomCtx)) // X11 = control frame
	argsOffset, resultsOffset := int32(hcArgs), int32(hcResults)
	if wide {
		f.a.AddImm64(X11, X11, hcWideBase)
		argsOffset = hcWideArgs
		resultsOffset = hcWideArgs + int32(f.syncHostSlots)*8
	}
	argSlot, ctrlSlot := 0, 0
	if p > 0 {
		argSlot = int(slotOf[d-p])
	}
	for i := 0; i < p; i++ {
		mt := mtOf(ft.Params[i])
		if mt.isV128() {
			x := f.allocFReg(0)
			f.a.VMovdquLoadDisp(x, SP, f.spillOff(argSlot))
			f.syncHostStoreV128(X11, argsOffset+int32(ctrlSlot)*8, x)
			f.releaseF(x)
		} else if mt.is64() {
			f.ld64(X9, SP, f.spillOff(argSlot))
			f.syncHostStore64(X11, argsOffset+int32(ctrlSlot)*8, X9)
		} else {
			f.ld32(X9, SP, f.spillOff(argSlot)) // zero-extends into X9
			f.syncHostStore64(X11, argsOffset+int32(ctrlSlot)*8, X9)
		}
		argSlot += mt.stackSlots()
		ctrlSlot += mt.stackSlots()
	}
	if wide {
		f.ld64(X11, linMemReg, -int32(offCustomCtx))
	}
	f.a.MovImm64(X16, uint64(uint32(importIdx)))
	f.st32(X11, hcImportIdx, X16)
	// hcNArgs packs param slots (low 16) and result slots (high 16) so the Go
	// re-entry loop copies back only the real result count. Both fit uint16.
	f.a.MovImm64(X16, uint64(uint32(paramSlots)|uint32(resultSlots)<<16))
	f.st32(X11, hcNArgs, X16)

	notifyDone := -1
	if notifyFast && !atomicFast {
		notifyDone = f.notifyEmptyShortcut(notifyIndex)
	}
	// Park at the host call. Like the wrapper path, no post-call trap check: a
	// trap unwinds the whole native tree in one jump (it never returns here).
	f.ld64(X16, X11, hcTrampoline)
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		if pfColdActive {
			pfColdRetOff = f.a.Len()
		} else {
			f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 0, rootOffsets)
		}
	}
	restorePreFlushSlow := func() {
		// Slow-path-only restore before merging with preFlushGCDone:
		// 1. Reload any stReg values below the arguments (getting relocated GC refs).
		for i, st := range savedBelow {
			if st.kind == stReg {
				if st.typ == mtF64 || st.typ == mtF32 {
					f.a.FLoadDisp(st.reg, SP, f.spillOff(int(savedBelowSlots[i])), st.typ == mtF64)
				} else if st.typ == mtI64 {
					f.ld64(st.reg, SP, f.spillOff(int(savedBelowSlots[i])))
				} else {
					f.ld32(st.reg, SP, f.spillOff(int(savedBelowSlots[i])))
				}
			}
		}
		// 2. Reload any pinned locals that were in registers before preFlushGCDone
		//    and clobbered by the slow path so both paths match the pre-call register state.
		if len(savedLocalStates) == f.nLocals {
			for x := 0; x < f.nLocals; x++ {
				if (savedLocalStates[x] == lsReg || savedLocalStates[x] == lsStackReg) && f.locals[x].state == lsMem {
					if reg, isFloat, ok := f.pinReg(x); ok {
						f.loadLocalReg(x, reg, isFloat)
						f.locals[x].state = savedLocalStates[x]
					}
				}
			}
		}
		// 3. Reload loop-hoisted AllocPtr/AllocLimit if active.
		f.reloadV6HoistedAllocPtr()
	}
	restorePreFlushStack := func() {
		f.v6NullCheckedLocalMask = savedNullChecked
		f.s.head.prev, f.s.head.next = sentinelNodeID, sentinelNodeID
		clear(f.regUser[:])
		clear(f.fregUser[:])
		f.pinned = 0
		f.fpinned = 0
		f.s.rewindPending = f.s.cur != 0
		for _, st := range savedBelow {
			if st.kind == stReg {
				if st.typ == mtF32 || st.typ == mtF64 {
					f.pushFReg(st.reg, st.typ)
				} else {
					e := f.pushReg(st.reg, st.typ)
					e.st.setGCRoot(st.hasGCRoot())
				}
			} else {
				f.pushValue(st)
			}
		}
	}
	if (v6DirectX0 || preFlushGCDone >= 0) && len(ft.Results) == 1 {
		// Slow path only: load WasmRef result into dstReg from [ctrl + hcResults].
		dstReg := X0
		if preFlushGCDone >= 0 {
			dstReg = preFlushDstReg
		}
		fusedPF := v6FusedSet && preFlushGCDone >= 0
		if !fusedPF {
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.syncHostLoad64(dstReg, X11, resultsOffset)
		}
		if gcDone >= 0 {
			f.patchBranch26(gcDone, f.a.Len())
		}
		f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
		f.derivePinnedGlobals()
		if preFlushGCDone >= 0 {
			restorePreFlushSlow()
			if fusedPF {
				// Load result into pinned local reg AFTER restorePreFlushSlow so the
				// local reload does not clobber the newly allocated WasmRef.
				// Use scratch X16 (never X11, which may hold a reloaded pinned local!).
				f.ld64(X16, linMemReg, -int32(offCustomCtx))
				f.syncHostLoad64(dstReg, X16, resultsOffset)
			}
			if pfColdActive {
				backBranch := f.a.Branch()
				f.v6ColdBuf = f.a.B
				f.clearFrameForward()
				f.fpFrameForwardEnd = 0
				f.a.B = pfMainBuf
				f.recordV6ColdStub(pfStubOff, backBranch, pfResumePC, recordRoots, pfColdRetOff, rootOffsets, pfFloatSiteStart, len(f.scratchState().floatPoolSites))
			} else {
				f.patchBranch26(preFlushGCDone, f.a.Len())
			}
			restorePreFlushStack()
		} else {
			f.reloadV6HoistedAllocPtr()
			f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
		}
		if fusedPF {
			f.v6StructSetFused = true
			return nil
		}
		value := f.pushReg(dstReg, mtOf(ft.Results[0]))
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]))
		return nil
	}
	if gcDone >= 0 {
		f.patchBranch26(gcDone, f.a.Len())
	}
	if notifyDone >= 0 {
		f.patchBranch26(notifyDone, f.a.Len())
	}
	if atomicDone >= 0 {
		f.patchBranch26(atomicDone, f.a.Len())
	}
	if preFlushGCDone >= 0 && len(ft.Results) == 0 {
		f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
		f.derivePinnedGlobals()
		restorePreFlushSlow()
		if savedStructBase > 0 {
			f.a.AddShifted(X15, gcCageBaseReg, f.locals[savedStructBase-1].reg, 2, false)
		}
		if pfColdActive {
			backBranch := f.a.Branch()
			f.v6ColdBuf = f.a.B
			f.clearFrameForward()
			f.fpFrameForwardEnd = 0
			f.a.B = pfMainBuf
			f.recordV6ColdStub(pfStubOff, backBranch, pfResumePC, recordRoots, pfColdRetOff, rootOffsets, pfFloatSiteStart, len(f.scratchState().floatPoolSites))
		} else {
			f.patchBranch26(preFlushGCDone, f.a.Len())
		}
		restorePreFlushStack()
		if savedStructBase > 0 {
			f.v6StructBaseLocal = savedStructBase
		}
		return nil
	}
	f.reloadV6HoistedAllocPtr()
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)

	// Publish each result immediately so later loads can spill it to the existing
	// operand frame. Pin only the control pointer, never the whole result set.
	// setDepthTypesWithGCRoots clears transient pins, so reserve X11 after it.
	savedPins := f.pinned
	f.pinned = f.pinned.add(X11)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	if wide {
		f.a.AddImm64(X11, X11, hcWideBase)
	}
	ctrlSlot = 0
	for _, result := range ft.Results {
		rt := mtOf(result)
		var value *elem
		switch {
		case rt.isV128():
			r := f.allocFReg(0)
			f.syncHostLoadV128(r, X11, resultsOffset+int32(ctrlSlot)*8)
			value = f.pushVReg(r)
		case rt.isFloat():
			tmp := f.allocReg(0)
			f.syncHostLoad64(tmp, X11, resultsOffset+int32(ctrlSlot)*8)
			r := f.allocFReg(0)
			f.a.FmovFromGpr(r, tmp, true)
			f.release(tmp)
			value = f.pushFReg(r, rt)
		default:
			r := f.allocReg(0)
			f.syncHostLoad64(r, X11, resultsOffset+int32(ctrlSlot)*8)
			value = f.pushReg(r, rt)
		}
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, result))
		ctrlSlot += rt.stackSlots()
	}
	f.pinned = savedPins
	// A restored local or value-pinned global can occupy X11. Restore these
	// only after the final control-frame load. Their registers remain reserved
	// from result allocation throughout the reconstruction.
	f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
	if !internalGC {
		f.deriveModuleGlobals()
	}
	f.derivePinnedGlobals()
	// Arbitrary host code can synchronously re-enter this instance and grow its
	// memory. Reload after reconstructing the operand stack so the continuation
	// cannot retain the parked activation's pre-call size.
	f.refreshCachedMemoryBoundAfterExternalCall()
	return nil
}

// HostIndirectThunk returns standalone machine code that logs a deferred host
// event for importIdx and returns. It is entered with the wrapper ABI (X1 =
// linMem, X0 = args buffer), appends (importIdx, first-arg-i32) to the host-call
// log at [linMem-offCustomCtx] exactly like callHost, and returns void, so the
// normal post-invoke replay delivers the event. Emitted per host funcref into
// a per-instance mapping; the same code is instance-independent (it reads the log
// pointer from X1 at run time).
func HostIndirectThunk(importIdx uint32) []byte {
	// Preserve the ordinary encoding; module functions opt into logical MOVs
	// through their policy.
	a := &a64.Asm{DisableLogicalMoveImmediate: true}
	a.Load32(X9, X0, 0)               // X9 = first arg (i32; a harmless slot read for 0-param funcs)
	a.SubImm64(X10, X1, offCustomCtx) // X10 = &host-call log (X1 = linMem in the wrapper ABI)
	a.Load64(X10, X10, 0)
	a.Load32(X11, X10, 0) // count
	a.CmpImm32LSL12(X11, runtime.HostCallLogEntries)
	full := a.Bcond(condAE)
	a.AddShifted(X12, X10, X11, 3, false) // entry = log + count*8
	a.AddImm64(X12, X12, 8)               // + 8 header
	a.MovImm64(X16, uint64(uint32(importIdx)))
	a.Store32(X16, X12, 0)
	a.Store32(X9, X12, 4)   // arg
	a.AddImm32(X11, X11, 1) // count++
	a.Store32(X11, X10, 0)
	a.Ret()
	if !a.PatchBranch19(full, a.Len()) {
		panic("arm64: fixed host thunk branch exceeds instruction range")
	}
	a.SubImm64(X10, X1, offTrapCellPtr)
	a.Load64(X10, X10, 0)
	a.MovImm64(X16, uint64(runtime.TrapHostEventOverflow))
	a.Store32(X16, X10, 0)
	a.SubImm64(X10, X1, offTrapStackReentry)
	a.Load64(X10, X10, 0)
	a.SubImm64(X11, X1, offTrapHandlerPtr)
	a.Load64(LR, X11, 0)
	a.AddImm64(SP, X10, 0)
	a.Ret()
	return a.B
}

// HostIndirectSyncThunk returns standalone machine code for a sync-mode host
// import reached through call_indirect. It is entered with the wrapper ABI
// (X0=args, X3=results, X1=home linMem). Unlike HostIndirectThunk, it must not
// touch the async host log at offCustomCtx; sync-mode instances store the
// host-call control frame there. The thunk marshals raw uint64 wrapper slots into
// the control frame, parks via hostCallStub, then copies result slots back into
// the wrapper results buffer before returning to the wasm caller.
func HostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, true)
}

// HostIndirectOwnedSyncThunk uses the active caller's control frame so an
// explicitly owned host funcref can be invoked from another same-store instance.
func HostIndirectOwnedSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, false)
}

// emitHostThunkTransfers rebases each cursor at the 32 KiB scaled-offset
// boundary. This keeps every LDR/STR encodable without materializing a large
// address for each remaining slot.
func emitHostThunkTransfers(a *a64.Asm, value, loadBase, storeBase Reg, loadOffset, storeOffset uint32, slots int) {
	const offsetWindow = uint32(0x1000 * 8)
	for range slots {
		if loadOffset >= offsetWindow {
			a.AddImm64LSL12(loadBase, loadBase, offsetWindow)
			loadOffset -= offsetWindow
		}
		if storeOffset >= offsetWindow {
			a.AddImm64LSL12(storeBase, storeBase, offsetWindow)
			storeOffset -= offsetWindow
		}
		if !a.Load64(value, loadBase, loadOffset) {
			panic("arm64: host thunk load offset out of range")
		}
		if !a.Store64(value, storeBase, storeOffset) {
			panic("arm64: host thunk store offset out of range")
		}
		loadOffset += 8
		storeOffset += 8
	}
}

func hostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int, useHome bool) []byte {
	// Preserve the ordinary encoding; module functions opt into logical MOVs
	// through their policy.
	a := &a64.Asm{DisableLogicalMoveImmediate: true}
	// The host-call round trip preserves only callee-saved registers recorded by
	// hostCallStub. Save the caller's linMemReg (active linMem), the wrapper result
	// pointer, and this thunk's incoming LR across the park/resume; set linMemReg to the
	// funcref's home linMem so the shared hostCallStub reads the correct basedata
	// control cells.
	a.StpPre(linMemReg, X3, SP, -32) // [SP]=linMemReg, [SP+8]=X3, [SP+16]=LR
	a.Store64(LR, SP, 16)
	if useHome {
		a.MovReg64(linMemReg, X1)
	}
	a.SubImm64(X10, linMemReg, offCustomCtx)
	a.Load64(X10, X10, 0) // X10 = sync host-call control frame
	wide := paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots
	argBase := X10
	argOffset := uint32(hcArgs)
	if wide {
		argBase = X11
		argOffset = 0
		a.AddImm64(X11, X10, uint32(hcWideBase+hcWideArgs))
	}
	emitHostThunkTransfers(a, X9, X0, argBase, 0, argOffset, paramSlots)
	a.MovImm64(X16, uint64(uint32(importIdx)))
	a.Store32(X16, X10, hcImportIdx)
	a.MovImm64(X16, uint64(uint32(paramSlots)|uint32(resultSlots)<<16)) // low16 params, high16 results
	a.Store32(X16, X10, hcNArgs)
	a.Load64(X16, X10, hcTrampoline)
	a.Blr(X16)

	// resumeNative returns here with linMemReg restored to the home linMem saved by
	// hostCallStub. Reload the control frame (caller-saved registers were
	// clobbered), restore the result pointer from the saved slot, copy result
	// slots, then restore the caller's original linMemReg (and balance SP) and return.
	a.SubImm64(X10, linMemReg, offCustomCtx)
	a.Load64(X10, X10, 0)
	a.Load64(X3, SP, 8) // reload the wrapper results pointer from the saved slot
	resultBase := X10
	resultOffset := uint32(hcResults)
	if wide {
		resultBase = X11
		resultOffset = 0
		a.Load32(X11, X10, uint32(hcWideBase+4))
		a.AddShifted(X11, X10, X11, 3, false)
		a.AddImm64(X11, X11, uint32(hcWideBase+hcWideArgs))
	}
	emitHostThunkTransfers(a, X9, resultBase, X3, resultOffset, 0, resultSlots)
	a.Load64(LR, SP, 16)
	a.LdpPost(linMemReg, X3, SP, 32) // restore caller linMemReg (X3 reload is harmless), SP += 32
	a.Ret()
	return a.B
}

// Basedata scratch offsets (negative from the linMem base), matching the runtime
// and backend/railshot/arm64: a scratch cell to carry the indirect code pointer
// across the flush, and the indirect-call table descriptor pointer.
const (
	offCustomCtx    = 40 // host-call log pointer / sync host-call control frame
	offSpillRegion  = 48 // 8B scratch
	offStackFence   = 72 // low stack bound for the fence check
	offTablePtr     = 80 // table descriptor pointer
	offMemoryDirPtr = abi.MemoryDirPtrOffset
	// offTrapHandlerPtr (32), offTrapStackReentry (24), and offTrapCellPtr
	// (== abi.TrapCellPtrOffset) are defined in memory.go.
)

// Control-frame field offsets for the synchronous host-call protocol. A
// returning host import needs no async log, so it reuses the customCtx slot
// (offCustomCtx) for its control frame. These MUST match
// src/core/runtime/hostcall_arm64.go (hcSavedSP..hcResults, maxHostArity=64).
const (
	hcTrampoline           = 176 // u64: hostCallStub address (published per-instance by CallWithHost)
	hcImportIdx            = 184 // u32: native -> Go
	hcNArgs                = 188 // u32: low 16 bits = param slots, high 16 bits = result slots
	hcArgs                 = 192 // [64]u64: native -> Go
	hcResults              = 704 // [64]u64: Go -> native (== hcArgs + 64*8)
	hcWideBase             = hcResults + maxSyncHostSlots*8
	hcWideArgs       int32 = 8
	maxSyncHostSlots       = 64 // must match runtime.MaxHostArity / maxHostArity
)

// copyInstanceContext runs only at flushed cross-instance transfer boundaries;
// X8 and X9 are therefore free call-clobbered scratch registers. The GC native
// view lives 280 bytes below linMem, outside STUR's signed 9-bit range, so form
// that destination address explicitly without clobbering the live dispatch
// pointer in X16 or target entry in X17.
func (f *fn) copyInstanceContext(dst, src Reg) {
	// The source descriptor is contiguous. Pair its loads, and pair the two
	// destination runs whose basedata cells are contiguous as well. The register
	// order in the first STP is reversed because basedata grows toward lower
	// addresses from dst.
	f.ld64(X9, src, 0)
	f.st64(dst, -offCustomCtx, X9)
	f.a.LdpOffset(X8, X9, src, 8)
	f.a.StpOffset(X9, X8, dst, -int32(offFuncRefDescPtr))
	f.a.LdpOffset(X8, X9, src, 24)
	f.a.StpOffset(X8, X9, dst, -int32(offPassiveElemPtr))
	f.a.LdpOffset(X8, X9, src, 40)
	f.st64(dst, -int32(offPassiveDataPtr), X8)
	f.st64(dst, -int32(offTableDirPtr), X9)
	f.a.LdpOffset(X8, X9, src, 56)
	f.st64(dst, -int32(offMemoryDirPtr), X8)
	f.st64(dst, -int32(offImportDispatchPtr), X9)
	// Exception tag identities follow the callee instance, not shared Memory.
	// This cell is immediately outside the wrapper tail bank so context and all
	// staged arguments remain valid together during wrapper entry.
	f.ld64(X9, src, runtime.InstanceContextEHTagDirOffset)
	f.st64(dst, -int32(abi.EHTagDirPtrOffset), X9)
	f.ld64(X9, src, runtime.InstanceContextGCNativeViewOffset)
	f.a.SubImm64(X8, dst, uint32(abi.GCNativeViewPtrOffset))
	f.a.Store64(X9, X8, 0)
}

// A bound ordinary Go thunk can use its known control-frame ABI directly.
// The instance's tagged dispatch word proves this is not a same-context Wasm
// target. Both alternatives join with canonical operands and homed locals.
func (f *fn) emitDynamicHostOrCrossInstance(b ImportBinding, ft *wasm.CompType) error {
	if !b.Dynamic || !f.dynamicHostFast || f.gcFrameRoots != nil && f.gcFrameRoots.Candidate || funcTypeSlots(ft.Params) > maxSyncHostSlots || funcTypeSlots(ft.Results) > maxSyncHostSlots {
		return f.emitCrossInstanceCall(b, ft)
	}
	for _, typ := range ft.Params {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			return f.emitCrossInstanceCall(b, ft)
		}
	}
	for _, typ := range ft.Results {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			return f.emitCrossInstanceCall(b, ft)
		}
	}
	roots := f.rootsBottomToTop()
	types := append([]machineType(nil), f.logicalTypes(roots)...)
	rootFlags := f.gcRootFlags(roots)
	if f.emitGuardedNativeImportCall(ft, roots, types) {
		f.stats.call(callKindImportDispatch)
		return nil
	}
	f.flush()

	locals := append([]localDef(nil), f.locals...)
	if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
		return fmt.Errorf("import dispatch index overflows displacement")
	}
	disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
	f.loadImportDispatchBase(X16)
	f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
	nativeEarly := f.nativeLeafContextShortcut(b, ft, false) && f.m.ImportedFuncCount() > 1 && f.m.GlobalCount() == 0 && f.usesCalls && !f.pinnedLocalMask.has(X16) && !f.pinnedLocalMask.has(X17)
	nativeBranch := -1
	if nativeEarly {
		f.a.AndImm64(X17, X12, runtime.ImportDispatchCallerNativeLeafTag)
		nativeBranch = f.a.Cbnz64(X17)
	}
	f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerGoHostTag)
	slow := f.a.Cbz64(X12)
	if err := f.callHostSync(int(b.ImportIndex), ft); err != nil {
		return err
	}
	if f.preserveNativeImportLocals(f.nativeLeafContextShortcut(b, ft, false)) {
		var saved packedLocStates
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			saved.set(slot, locals[x].state)
		}
		f.restoreNativeLeafPreservedLocals(saved)
	}
	f.flush()
	resultTypes := append([]machineType(nil), f.logicalTypes(f.rootsBottomToTop())...)
	resultFlags := f.gcRootFlags(f.rootsBottomToTop())
	fastLocals := append([]localDef(nil), f.locals...)
	done := f.a.Branch()
	f.patchBranch19(slow, f.a.Len())
	copy(f.locals, locals)
	f.setDepthTypesWithGCRoots(types, rootFlags)
	if err := f.emitCrossInstanceCall(b, ft); err != nil {
		return err
	}
	f.flush()
	for i := range f.locals {
		state := fastLocals[i].state
		if f.locals[i].state == state {
			continue
		}
		reg, fp, ok := f.pinReg(i)
		if !ok || state != lsReg && state != lsStackReg {
			return fmt.Errorf("direct Go import local-state join differs at local %d", i)
		}
		// The cold cross-instance branch published every local before its
		// arbitrary callee. Reconstruct only the register states retained by the
		// direct host branch so the join does not add work to the hot path.
		f.loadLocalReg(i, reg, fp)
		f.locals[i].state = state
	}
	if nativeBranch >= 0 {
		crossDone := f.a.Branch()
		f.patchBranch19(nativeBranch, f.a.Len())
		copy(f.locals, locals)
		f.setDepthTypesWithGCRoots(types, rootFlags)
		// This branch is an already-verified native leaf. Load its target
		// before local stores and large SP-address calculations use X16.
		target := X17
		if f.cacheNativeImportTarget {
			target = X24
		} else {
			f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		}
		f.spillLocalsForClobbers((1<<18)-1, 0)
		argSlot := slotsOfTypes(types[:len(types)-len(ft.Params)])
		f.ld32(X0, SP, f.spillOff(argSlot))
		if len(ft.Params) == 2 {
			f.ld32(X1, SP, f.spillOff(argSlot+1))
		}
		if !f.cacheNativeImportTarget {
			f.a.AddImm64(X17, X17, runtime.NativeScalarLeafRegisterEntryOffset)
		}
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.stats.call(callKindImportDispatch)
		f.a.Blr(target)
		f.st64(SP, f.spillOff(argSlot), X0)
		for i := range f.locals {
			if f.locals[i].state != fastLocals[i].state {
				return fmt.Errorf("native import local-state join differs at local %d", i)
			}
		}
		f.patchBranch26(crossDone, f.a.Len())
	}
	f.patchBranch26(done, f.a.Len())
	f.setDepthTypesWithGCRoots(resultTypes, resultFlags)
	return nil
}

// emitGuardedNativeImportCall is reachable only inside the entry-guarded body.
// Its immutable native tag excludes Go/foreign dispatch for every import alias.
// This emitter canonicalizes older values; native leaves preserve their pins.
func (f *fn) emitGuardedNativeImportCall(ft *wasm.CompType, roots []nodeID, types []machineType) bool {
	if !f.cacheNativeImportTarget || f.sc == nil || !f.sc.nativeImportFast {
		return false
	}
	p := len(ft.Params)
	argSlot := slotsOfTypes(types[:len(types)-p])
	directArg := f.threadedMemory0 && p == 1 && f.pinned == 0 && len(f.intervalLast) == 0 && f.pinnedLocalMask&((1<<18)-1) == 0 && f.nativeSharedArgPrefixSafe(roots) && os.Getenv("WAGO_ARM64_SHARED_IMPORT_ARG_REG") != "0"
	var arg Reg
	var owned bool
	savedPinned := f.pinned
	if directArg {
		arg, owned = f.materializeRead(f.popValue())
		f.pinned = f.pinned.add(arg)
	}
	f.flush()
	f.spillLocalsForClobbers((1<<18)-1, 0)
	if directArg {
		f.a.MovReg32(X0, arg)
		f.pinned = savedPinned
		if owned {
			f.release(arg)
		}
		f.stats.peep("shared-native-register-argument")
	} else {
		f.ld32(X0, SP, f.spillOff(argSlot))
		if p == 2 {
			f.ld32(X1, SP, f.spillOff(argSlot+1))
		}
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X24)
	if f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_IMPORT_RESULT_REG") != "0" {
		// The guarded native body cannot enter Go; X0 is the live i32 result.
		f.setDepthTypesWithGCRoots(types[:len(types)-p], nil)
		f.pushReg(X0, mtI32)
		f.stats.peep("shared-native-register-result")
	} else {
		if need := argSlot + 1; need > f.maxSpill {
			f.maxSpill = need
		}
		f.st64(SP, f.spillOff(argSlot), X0)
		f.setDepthTypesWithGCRoots(append(types[:len(types)-p], mtI32), nil)
	}
	return true
}

func (f *fn) nativeLeafContextShortcut(b ImportBinding, ft *wasm.CompType, recordRoots bool) bool {
	p := len(ft.Params)
	contextShortcut := len(f.m.Imports) > 1 || len(f.m.Memories) > 0 || len(f.m.Globals) > 0 || len(f.m.Tables) > 0
	return contextShortcut && b.Dynamic && !recordRoots && p >= 1 && p <= 2 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 && ft.Params[0] == wasm.I32 && (p == 1 || ft.Params[1] == wasm.I32)
}

func (f *fn) restoreNativeLeafPreservedLocals(saved packedLocStates) {
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		if !d.isFloat && d.reg < 18 {
			continue
		}
		st := saved.get(slot)
		if st == lsReg || st == lsStackReg {
			f.loadLocalReg(x, d.reg, d.isFloat)
		}
		f.locals[x].state = st
	}
}

// emitCrossInstanceCall lowers a call to an imported function that is bound to
// another instance's function (cross-instance linking). Unlike a host import
// (which logs and returns void), this is a real native call into the callee
// instance, staying on the same foreign stack. The callee's offset-0 entry
// re-establishes ITS module context from X1=linMem (linMemReg, memSize X27, module
// globals X23-X25), so the caller's whole-module-invariant registers are
// preserved across the call by STP/LDP; the three per-execution control words
// (trap re-entry, stack fence, trap cell) are copied caller→callee so a trap in
// the callee unwinds to this execution's enterNative. Production code loads the
// callee entry, home memory, and target/caller contexts from the import dispatch
// cell; the immediate form remains only for focused backend callers.
func (f *fn) emitCrossInstanceCall(b ImportBinding, ft *wasm.CompType) error {
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	kind := callKindCrossInstance
	if b.Dynamic {
		kind = callKindImportDispatch
	}
	f.stats.call(kind)
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := funcTypeSlots(ft.Results)

	if f.emitGuardedNativeImportCall(ft, roots, types) {
		return nil
	}
	f.flush()
	f.storePinnedGlobals(false) // value-pinned globals → cells (reloaded after; callee can't touch B's cells)

	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	nativeCandidate := f.nativeLeafContextShortcut(b, ft, recordRoots)
	var nativeLocals packedLocStates
	// Import aliases and proven fixed shared loops preserve native callee-saved
	// pins. Every dynamic alternative joins with this same saved local state.
	preserveNativeLocals := f.preserveNativeImportLocals(nativeCandidate)
	if preserveNativeLocals {
		// Native leaf validation excludes every FP instruction and GP registers
		// X18 and above. Home only the local pins its wrapper can overwrite.
		f.spillLocalsForClobbers((1<<18)-1, 0)
		nativeLocals, _ = f.snapshotLocalStates()
	} else {
		f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	}
	f.storeModuleGlobals(X9) // cross-instance boundary: shared globals must be cell-coherent

	// Only a runtime-verified native leaf may bypass context publication. Its
	// wrapper ABI and caller-clobbered register set stay unchanged. Operands
	// are homed above; proven preserved local pins can remain in registers.
	nativeLeaf := -1
	goDirect := -1
	directSharedGo := f.opt(optDirectGoHostImport) && f.cacheImportDispatch && f.threadedMemory0 && f.m.ImportedFuncCount() == 1 && !recordRoots && len(ft.Params) == 1 && ft.Params[0] == wasm.I32 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 && os.Getenv("WAGO_ARM64_FIXED_SHARED_GOCALL") != "0"
	// A single-import resource-free module retains its lean existing wrapper
	// route: the extra dispatch branch regresses short dependent callback loops.
	// Stateful modules and import aliases amortize this branch against context
	// publication, while keeping the same native-leaf contract.
	if nativeCandidate {
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.loadImportDispatchBase(X16)
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		if directSharedGo {
			f.a.AndImm64(X17, X12, runtime.ImportDispatchCallerNativeLeafTag)
			nativeLeaf = f.a.Cbnz64(X17)
			f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerGoHostTag)
			goDirect = f.a.Cbnz64(X12)
		} else {
			f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerNativeLeafTag)
			nativeLeaf = f.a.Cbnz64(X12)
		}
	}
	// Only wrapper calls need buffer pointers. The native register branch
	// skips this setup and loads its canonical i32 arguments directly.
	f.a.LeaSP(X0, argOff)
	f.a.LeaSP(X3, f.spillOff(resultSlot))
	if preserveNativeLocals {
		f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	}

	// Preserve the caller's module-invariant registers (linMemReg=linMem, X27=memSize,
	// X23-X25=module globals), and X22=the active EH record (3 STP pairs =
	// 48 bytes, so SP stays 16-aligned). An exception-enabled callee inherits X22;
	// a non-EH callee may use it as a local pin, so restore it on normal return.
	f.a.StpPre(linMemReg, X24, SP, -16)
	f.a.StpPre(X25, X23, SP, -16)
	f.a.StpPre(X27, ehReg, SP, -16)

	sameContext := -1
	if b.Dynamic {
		if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
			return fmt.Errorf("import dispatch index %d overflows displacement", b.ImportIndex)
		}
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.loadImportDispatchBase(X16)
		f.ld64(X1, X16, disp+runtime.ImportDispatchHomeLinMemOffset)     // wrapper-ABI arg 1
		f.ld64(X10, X16, disp+runtime.ImportDispatchTargetContextOffset) // target context
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)       // wrapper entry
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		f.a.AndImm64(X12, X12, ^runtime.ImportDispatchCallerTagMask)
		// Ordinary host imports target this exact instance context. Its basedata
		// is already installed, so publish neither a context image nor identical
		// trap words. Equal linear memory alone is insufficient for aliased
		// instances: their context identities must also match.
		f.cmpRR(X1, linMemReg, true)
		differentHome := f.a.Bcond(condNE)
		f.cmpRR(X10, X12, true)
		differentContext := f.a.Bcond(condNE)
		f.a.StpPre(ZR, X17, SP, -16) // zero caller context means no switch occurred
		sameContext = f.a.Branch()
		f.patchBranch19(differentHome, f.a.Len())
		f.patchBranch19(differentContext, f.a.Len())
		f.copyInstanceContext(X1, X10)
		f.a.StpPre(X12, X17, SP, -16)
		// The forward branch skips the per-execution control-word copies below.

	} else {
		f.a.MovImm64(X1, b.CalleeLinMem) // callee linMem base (wrapper-ABI arg 1)
	}
	// Copy the per-execution control words caller(linMemReg)→callee(X1).
	f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
	f.st64(X1, -int32(offTrapHandlerPtr), X9)
	f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
	f.st64(X1, -int32(offTrapStackReentry), X9)
	f.ld64(X9, linMemReg, -int32(offStackFence))
	f.st64(X1, -int32(offStackFence), X9)
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
	f.st64(X1, -int32(offTrapCellPtr), X9)

	if sameContext >= 0 {
		f.patchBranch26(sameContext, f.a.Len())
	}

	if b.Dynamic {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X17)
	} else {
		f.a.MovImm64(X9, b.CalleeEntry)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X9)
	}
	if recordRoots {
		stackAdjust := uint32(48)
		if b.Dynamic {
			stackAdjust = 64
		}
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), stackAdjust, rootOffsets)
	}

	if b.Dynamic {
		f.a.LdpPost(X16, X17, SP, 16) // caller context + saved target
	}
	f.a.LdpPost(X27, ehReg, SP, 16)
	f.a.LdpPost(X25, X23, SP, 16)
	f.a.LdpPost(linMemReg, X24, SP, 16)
	if b.Dynamic {
		unchanged := f.a.Cbz64(X16)
		f.copyInstanceContext(linMemReg, X16)
		f.patchBranch19(unchanged, f.a.Len())
	}
	// A dynamic target may be arbitrary host code that synchronously re-enters
	// this caller and grows its memory. Reload from the restored caller context
	// before its continuation resumes.
	f.refreshCachedMemoryBoundAfterExternalCall()
	if preserveNativeLocals {
		// The ordinary branch may clobber every pin. Restore its original
		// register state before joining the native branch, where those values
		// never left their registers. Dirty slots remain conservatively dirty.
		f.restoreNativeLeafPreservedLocals(nativeLocals)
	}
	if nativeLeaf >= 0 {
		done := f.a.Branch()
		goDone := -1
		if goDirect >= 0 {
			f.patchBranch19(goDirect, f.a.Len())
			// The host bridge already saves these integer pins. FP pins and
			// registers outside its saved bank use the normal local homes.
			homePins := preserveNativeLocals && (f.pinnedLocalMask&^hostCallPreservedGP != 0 || f.fpinnedLocalMask != 0)
			if homePins {
				f.spillLocalsForCall()
			}
			// The fixed shared import-only proof excludes helper/foreign guest
			// calls and GC roots. The runtime Go-host tag selects ordinary
			// rooted Go dispatch, with unchanged parked ownership and traps.
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.ld32(X9, SP, argOff)
			f.syncHostStore64(X11, hcArgs, X9)
			// The bridge validates the index and both slot counts as one word.
			const slots = 1 | 1<<16
			f.a.MovImm64(X16, uint64(b.ImportIndex)|uint64(slots)<<32)
			f.st64(X11, hcImportIdx, X16)
			f.ld64(X16, X11, hcTrampoline)
			if regallocCheckEnabled {
				f.checkCallClobber()
			}
			f.a.Blr(X16)
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.syncHostLoad64(X9, X11, hcResults)
			f.st64(SP, f.spillOff(resultSlot), X9)
			// The bridge preserves X27. A fixed shared memory retains its
			// backing and size even if the Go callback re-enters the guest.
			if memory, ok := f.m.MemoryType(0); !ok || !memory.Limits.HasMax || memory.Limits.Min != memory.Limits.Max {
				f.refreshCachedMemoryBoundAfterExternalCall()
			}
			if homePins {
				f.restoreNativeLeafPreservedLocals(nativeLocals)
			}
			f.stats.peep("fixed-shared-direct-go")
			goDone = f.a.Branch()
		}
		f.patchBranch19(nativeLeaf, f.a.Len())
		// Reload the cell target after the tag test. Native leaves keep this
		// instance's basedata and cached memory bound intact.
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		f.ld32(X0, SP, argOff)
		if p == 2 {
			f.ld32(X1, SP, argOff+8)
		}
		f.a.AddImm64(X17, X17, runtime.NativeScalarLeafRegisterEntryOffset)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X17)
		f.st64(SP, f.spillOff(resultSlot), X0)
		f.patchBranch26(done, f.a.Len())
		if goDone >= 0 {
			f.patchBranch26(goDone, f.a.Len())
		}
	}

	f.reloadLocalsForCall() // non-STACK_REG model only
	f.deriveModuleGlobals() // cross-instance callee may have written shared global cells
	f.derivePinnedGlobals() // reload value-pinned globals from B's cells

	// Pop the arguments and publish the wrapper results without imposing a
	// physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
	return nil
}

// consumeGCFrameCallsite advances the source-level call-liveness stream for a
// local call removed by inlining. The splice is a leaf and cannot suspend, so it
// needs no native return-PC map, but later real calls must still use their own
// source call masks.
func (f *fn) consumeGCFrameCallsite() {
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return
	}
	if f.gcCallsiteIndex >= plan.CallMaskCount() {
		plan.Exact = false
		return
	}
	f.gcCallsiteIndex++
}

// emitMixedRegisterCall uses the register ABI for signatures containing floats.
// GP and FP arguments are staged independently as parallel moves, so values that
// are already resident in registers do not round-trip through canonical slots.
func (f *fn) emitMixedRegisterCall(localIdx int, ft *wasm.CompType) {
	f.emitMixedRegisterCallVia(localIdx, regNone, ft)
}

// When every overlapping source is a complete prefix root at or below its own
// destination, copy backwards directly to canonical homes. Each write then lies
// above all earlier sources; no temporary spill range or second copy is needed.
func (f *fn) canonicalizeFlushSpills(slot int, roots []nodeID) {
	limit := slot
	for i := len(roots) - 1; i >= 0; i-- {
		root := f.s.node(roots[i])
		width := rootMachineType(root).stackSlots()
		slot -= width
		if root.elemKind() != ekValue || root.st.kind != stSlot {
			continue
		}
		from := root.st.slotIndex()
		if from >= limit || from == slot {
			continue
		}
		// Copy both halves backwards when a vector overlaps its new home.
		for j := width - 1; j >= 0; j-- {
			f.ld64(X16, SP, f.spillOff(from+j))
			f.st64(SP, f.spillOff(slot+j), X16)
		}
		root.st.aux = uint32(slot)
	}
}

func (f *fn) emitMixedRegisterCallVia(localIdx int, indirect Reg, ft *wasm.CompType) uint32 {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	if indirect != regNone {
		// GP argument staging owns X0-X7. Preserve a descriptor target selected in
		// that bank before parallel moves and deferred loads overwrite it.
		f.a.MovReg64(X17, indirect)
		indirect = X17
	}
	p, rN := len(ft.Params), len(ft.Results)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.scratchState().tmpTypes2[:0], allTypes[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	// Existing and new spills must stay above slots written by flushBelow.
	oldSpillFloor := f.spillFloor
	belowSlots := 0
	for _, typ := range belowTypes {
		belowSlots += typ.stackSlots()
	}
	if belowSlots > f.spillFloor {
		f.spillFloor = belowSlots
	}
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)

	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call
	// Materializing arguments preserves these roots and does not reuse tmpRoots.
	argRoots := allRoots[d-p:]
	type deferredMixedArg struct {
		root   nodeID
		target Reg
		float  bool
	}
	var gpBuf, fpBuf [8]regMove
	var deferredBuf [16]deferredMixedArg
	gpMoves, fpMoves := gpBuf[:0], fpBuf[:0]
	deferred := deferredBuf[:0]
	var gpPinnedArgs, fpPinnedArgs regMask
	var gpArgResMask, fpArgResMask regMask
	gp, fp := 0, 0
	for i, t := range ft.Params {
		mt := mtOf(t)
		root := f.s.node(argRoots[i])
		if mt.isFloat() {
			target := fpArgRegs[fp]
			fpArgResMask = fpArgResMask.add(target)
			if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
				// Borrow pinned float local/global directly into the parallel move
				// without copying into a temporary V register (pin until moves emit).
				f.fpinned = f.fpinned.add(root.st.reg)
				fpPinnedArgs = fpPinnedArgs.add(root.st.reg)
				fpMoves = append(fpMoves, regMove{dst: target, src: root.st.reg})
				f.stats.peep("mixed-call-reg-arg")
			} else if root.isDeferred() || (root.elemKind() == ekValue && (root.st.kind == stReg || root.st.kind == stMemRef)) {
				reg := f.materializeF(root)
				// Keep one V register for later arguments and the below-call flush.
				// Reload overflow arguments after the parallel register moves.
				if uint32(f.blockedFRegs(maskOf(reg))) == ^uint32(0) {
					f.spillF(root)
					deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i], float: true})
				} else {
					f.fpinned = f.fpinned.add(reg)
					fpPinnedArgs = fpPinnedArgs.add(reg)
					fpMoves = append(fpMoves, regMove{dst: target, src: reg})
					f.stats.peep("mixed-call-reg-arg")
				}
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i], float: true})
			}
			fp++
		} else {
			target := intArgRegs[gp]
			gpArgResMask = gpArgResMask.add(target)
			if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
				// Borrow pinned GP local/global directly into the parallel move
				// without copying into a temporary GP register (pin until moves emit).
				f.pinned = f.pinned.add(root.st.reg)
				gpPinnedArgs = gpPinnedArgs.add(root.st.reg)
				gpMoves = append(gpMoves, regMove{dst: target, src: root.st.reg})
				f.stats.peep("mixed-call-reg-arg")
			} else if root.isDeferred() || (root.elemKind() == ekValue && (root.st.kind == stReg || root.st.kind == stMemRef)) {
				reg := f.materialize(root)
				f.pinned = f.pinned.add(reg)
				gpPinnedArgs = gpPinnedArgs.add(reg)
				gpMoves = append(gpMoves, regMove{dst: target, src: reg})
				f.stats.peep("mixed-call-reg-arg")
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i]})
			}
			gp++
		}
	}
	{
		gpRes, fpRes := 0, 0
		for _, rt := range ft.Results {
			if isFloatValType(rt) {
				if fpRes < len(fpArgRegs) {
					fpArgResMask = fpArgResMask.add(fpArgRegs[fpRes])
					fpRes++
				}
			} else {
				if gpRes < len(intArgRegs) {
					gpArgResMask = gpArgResMask.add(intArgRegs[gpRes])
					gpRes++
				}
			}
		}
	}
	var skipBelowMask uint64
	var preservedBelow [8]storage
	if p > 0 {
		if !f.tracksGCFrameRoots() && f.ehTryDepth == 0 {
			nBelow := d - p
			if nBelow > len(preservedBelow) {
				nBelow = len(preservedBelow)
			}
			for i := 0; i < nBelow; i++ {
				br := f.s.node(allRoots[i])
				if br.elemKind() != ekValue {
					continue
				}
				if br.st.kind == stConst && br.st.typ != mtV128 {
					skipBelowMask |= uint64(1) << uint(i)
					preservedBelow[i] = br.st
					continue
				}
				if br.st.kind == stLocalReg && br.st.typ != mtV128 {
					locIdx := int(br.st.aux)
					if locIdx < len(f.locals) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(locIdx))) {
						d := f.locals[locIdx]
						preserved := f.calleeSavedABI && f.isCalleeSavedLocalIndex(locIdx)
						if !preserved && localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].valid && d.reg != regNone {
							if d.isFloat {
								preserved = !f.calleeClobbers[localIdx].fp.has(d.reg) && !fpArgResMask.has(d.reg)
							} else {
								preserved = !f.calleeClobbers[localIdx].gp.has(d.reg) && !gpArgResMask.has(d.reg)
							}
						}
						if preserved {
							skipBelowMask |= uint64(1) << uint(i)
							preservedBelow[i] = br.st
						}
					}
				}
			}
		}
		f.stats.addCallFlush()
		f.flushBelowSkipping(f.s.node(argRoots[0]), skipBelowMask)
	} else {
		f.stageFlushSpills(belowSlots, allRoots[:d-p])
		f.stats.addCallFlush()
		f.flush()
	}
	// Save dirty locals before register moves or deferred local-home loads.
	reloadGP, reloadFP := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		reloadGP &^= f.calleeSavedGPMask
		reloadFP &^= f.calleeSavedFPMask
	}
	if localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].valid {
		f.publishCalleeSavedLocalsForEH()
		gpClobbers := f.calleeClobbers[localIdx].gp | gpArgResMask
		fpClobbers := f.calleeClobbers[localIdx].fp | fpArgResMask
		if f.calleeSavedABI {
			gpClobbers &^= f.calleeSavedGPMask
			fpClobbers &^= f.calleeSavedFPMask
		}
		reloadGP, reloadFP = gpClobbers, fpClobbers
		f.spillLocalsForClobbers(gpClobbers, fpClobbers)
		f.stats.peep("call-wave-clobber-mask")
	} else if localIdx >= 0 && f.directCalleePreservesFP(localIdx) {
		f.publishCalleeSavedLocalsForEH()
		gpClobbers := ^regMask(0)
		if f.calleeSavedABI {
			gpClobbers &^= f.calleeSavedGPMask
		}
		reloadGP, reloadFP = gpClobbers, regMask(0xff)|fpArgResMask
		f.spillLocalsForClobbers(reloadGP, reloadFP)
		f.stats.peep("call-preserve-fp-pins")
	} else {
		f.spillLocalsForCall()
	}
	f.pinned = f.pinned &^ gpPinnedArgs
	var checkGPMoves func()
	if regallocCheckEnabled {
		checkGPMoves = f.checkBeginRegMoves(gpMoves, false)
		defer checkGPMoves()
	}
	gpSwapChains := f.emitGPParallelMoves(gpMoves)
	if regallocCheckEnabled {
		checkGPMoves()
	}
	f.stats.peepN("machine-swap-chain", gpSwapChains)
	f.fpinned = f.fpinned &^ fpPinnedArgs
	fpSwapSlot := -1
	var checkFPMoves func()
	if regallocCheckEnabled {
		checkFPMoves = f.checkBeginRegMoves(fpMoves, true)
		defer checkFPMoves()
	}
	fpSwapChains := resolveRegMovesWindow(fpMoves,
		func(dst, src Reg) { f.a.FmovReg(dst, src, true) },
		func(x, y Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.fst(SP, off, x, true)
			f.a.FmovReg(x, y, true)
			f.fld(y, SP, off, true)
		},
		func(a, b, c Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.fst(SP, off, a, true)
			f.a.FmovReg(a, b, true)
			f.a.FmovReg(b, c, true)
			f.fld(c, SP, off, true)
		})
	if regallocCheckEnabled {
		checkFPMoves()
	}
	f.stats.peepN("machine-swap-chain", fpSwapChains)
	for _, da := range deferred {
		root := f.s.node(da.root)
		if da.float {
			switch root.st.kind {
			case stConst:
				if root.st.typ == mtF64 {
					f.a.MovImm64(X16, uint64(root.st.cval))
					f.a.FmovFromGpr(da.target, X16, true)
				} else {
					f.a.MovImm32(X16, int32(uint32(root.st.cval)))
					f.a.FmovFromGpr(da.target, X16, false)
				}
			case stSlot:
				// Scalar FP operand spill slots are eight bytes, including f32.
				f.fld(da.target, SP, f.spillOff(root.st.slotIndex()), true)
			case stLocalRef, stLocalReg:
				f.fld(da.target, SP, f.localOff(root.st.index()), root.st.typ == mtF64)
			}
			continue
		}
		switch root.st.kind {
		case stConst:
			f.loadConst(da.target, root.st)
		case stSlot:
			f.ld64(da.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(da.target, SP, f.localOff(root.st.index()))
		}
	}
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	if skipBelowMask != 0 {
		i := 0
		for e := f.s.next(f.s.head); e != f.s.head && i < len(preservedBelow); e = f.s.next(e) {
			if skipBelowMask&(uint64(1)<<uint(i)) != 0 {
				e.st = preservedBelow[i]
			}
			i++
		}
	}
	// Standalone emitter fixtures can omit a physical caller frame record.
	lrSlot := -1
	if !f.makesCalls {
		lrSlot = f.allocSpillSlot()
		f.st64(SP, f.spillOff(lrSlot), LR)
	}
	f.spillFloor = oldSpillFloor

	var returnOffset uint32
	if localIdx >= 0 {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(indirect)
		returnOffset = uint32(f.a.Len())
	}
	mixedPair := preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) != isFloatValType(ft.Results[1])
	mixedIntReg := regNone
	if mixedPair {
		mixedIntReg = f.allocReg(maskOf(X0))
		f.a.MovReg64(mixedIntReg, X0)
		f.pinned = f.pinned.add(mixedIntReg)
	}
	mixedWideInts := [2]Reg{regNone, regNone}
	if sigHasMixedWideResults(ft) {
		gp := 0
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				continue
			}
			reg := f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(reg, []Reg{X0, X1}[gp])
			f.pinned = f.pinned.add(reg)
			mixedWideInts[gp] = reg
			gp++
		}
	}
	if lrSlot >= 0 {
		f.ld64(LR, SP, f.spillOff(lrSlot))
	}
	f.reloadLocalsForClobbers(reloadGP, reloadFP) // non-STACK_REG model only
	f.derivePinnedGlobals()                       // reload value-pinned globals: the callee may have changed the shared cell

	if rN == 1 {
		rt := mtOf(ft.Results[0])
		if rt.isFloat() {
			f.pushFReg(0, rt) // V0
		} else {
			resReg := f.allocReg(maskOf(X0))
			f.a.MovReg64(resReg, X0)
			e := f.pushReg(resReg, rt)
			if f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]) {
				e.st.setGCRoot(true)
			}
		}
	}
	if mixedPair {
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				f.pushFReg(0, mtOf(typ))
			} else {
				f.pinned = f.pinned.remove(mixedIntReg)
				f.pushReg(mixedIntReg, mtOf(typ))
			}
		}
	} else if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		f.pushFReg(0, mtOf(ft.Results[0]))
		f.pushFReg(1, mtOf(ft.Results[1]))
	} else if rN == 2 {
		// Two-int register return (X0/X1): a mixed sig has float params but may
		// still return two integers, e.g. (f64,i64,i64)->(i64,i64).
		var pairRes [2]Reg
		pairRes[0] = f.allocReg(maskOf(X0, X1))
		f.pinned = f.pinned.add(pairRes[0])
		f.a.MovReg64(pairRes[0], X0)
		pairRes[1] = f.allocReg(maskOf(X0, X1))
		f.a.MovReg64(pairRes[1], X1)
		f.pinned = f.pinned.add(pairRes[1])
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	if sigHasMixedWideResults(ft) {
		gp, fp := 0, 0
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				f.pushFReg(Reg(fp), mtOf(typ))
				fp++
			} else {
				reg := mixedWideInts[gp]
				f.pinned = f.pinned.remove(reg)
				f.pushReg(reg, mtOf(typ))
				gp++
			}
		}
	} else if preparedDirectFloatSupported && rN > 2 {
		for i, typ := range ft.Results {
			f.pushFReg(Reg(i), mtOf(typ))
		}
	}
	return returnOffset
}

func (f *fn) descriptorEntryKind(home Reg, avoid regMask) Reg {
	kind := f.allocReg(avoid)
	f.a.LsrImm(kind, home, abi.FuncRefEntryTagShift, false)
	return kind
}

func (f *fn) stripDescriptorHomeTags(home Reg) {
	f.a.AndImm64(home, home, ^uint64(abi.FuncRefHomeTagMask))
}

func (f *fn) validateWrapperDescriptor(kind, home Reg) {
	// Valid wrapper tags are host=0, local=1, and cross=2. A retained local
	// wrapper may appear in another instance; home-aware dispatch decides whether
	// to switch contexts.
	f.cmpImm(kind, uint32(abi.FuncRefCrossInstanceTagValue), true)
	f.trapIf(condA, trapIndirectSig)
}

func (f *fn) checkCallType(entry Reg, offset int32, key uint64, typeIdx uint32, avoid regMask) {
	got := f.allocReg(avoid)
	f.ld64(got, entry, offset)
	want := f.allocReg(avoid.add(got))
	f.a.MovImm64(want, key)
	f.cmpRR(got, want, true)
	var matches []int
	if target, ok := f.m.TypeSubType(typeIdx); ok && !target.Final {
		subtypes, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtype := range subtypes {
			candidate, valid := f.m.StructuralTypeKeyChecked(subtype)
			if !valid || candidate == key {
				continue
			}
			matches = append(matches, f.a.Bcond(condE))
			f.a.MovImm64(want, candidate)
			f.cmpRR(got, want, true)
		}
	}
	f.release(want)
	f.release(got)
	f.trapIf(condNE, trapIndirectSig)
	for _, match := range matches {
		f.patchBranch19(match, f.a.Len())
	}
}

// moduleHasOnlyLocalFuncRefs reports whether no foreign reference (funcref or
// host externref/anyref) can ever enter this module via imports or exports
// (no imported funcs/tables/globals, no exported function taking a reference
// parameter, no exported mutable reference global, and no exported reference table).
func (f *fn) moduleHasOnlyLocalFuncRefs() bool {
	if f.m.ImportedFuncCount() != 0 || f.m.ImportedTableCount() != 0 || f.m.ImportedGlobalCount() != 0 {
		return false
	}
	for _, exp := range f.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternFunc:
			eIdx := int(exp.Index.Index)
			if eIdx >= len(f.m.FuncTypes) {
				continue
			}
			if eft, ok := f.m.TypeFunc(f.m.FuncTypes[eIdx].Index); ok {
				for _, pt := range eft.Params {
					if pt.Kind() == wasm.ValRef {
						return false
					}
				}
			}
		case wasm.ExternGlobal:
			gIdx := int(exp.Index.Index)
			if gIdx < len(f.m.Globals) {
				gt := f.m.Globals[gIdx].Type
				if gt.Mutable && gt.Type.Kind() == wasm.ValRef {
					return false
				}
			}
		case wasm.ExternTable:
			return false
		}
	}
	return true
}

// moduleFuncrefsStrictlyInternal reports whether every local funcref descriptor
// with a regABI signature is guaranteed to use FuncRefEntryInternal (matching
// instantiate.go's !localFuncrefsMayEscape && eager compile invariant).
func (f *fn) moduleFuncrefsStrictlyInternal() bool {
	if f.sc == nil || f.sc.lazyCompile || !f.gcDisableLegacyHandleCast || len(f.m.Tables) != 0 || f.gcStructHelpers || f.gcArrayHelpers || f.moduleEH || len(f.m.Tags) != 0 || f.m.ImportedTagCount() != 0 || !f.moduleHasOnlyLocalFuncRefs() {
		return false
	}
	for _, exp := range f.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternGlobal:
			gIdx := int(exp.Index.Index)
			if gIdx < len(f.m.Globals) && f.m.Globals[gIdx].Type.Type.Kind() == wasm.ValRef {
				return false
			}
		case wasm.ExternFunc:
			eIdx := int(exp.Index.Index)
			if eIdx < len(f.m.FuncTypes) {
				if eft, ok := f.m.TypeFunc(f.m.FuncTypes[eIdx].Index); ok {
					for _, rt := range eft.Results {
						if rt.Kind() == wasm.ValRef {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func (f *fn) allLocalFunctionsOfTypePreservePins(typeIdx uint32) bool {
	if len(f.calleeHints) == 0 {
		return false
	}
	key, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return false
	}
	accepted := []uint64{key}
	if target, subtype := f.m.TypeSubType(typeIdx); subtype && !target.Final {
		subtypes, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtypeIdx := range subtypes {
			if candidate, valid := f.m.StructuralTypeKeyChecked(subtypeIdx); valid && candidate != key {
				accepted = append(accepted, candidate)
			}
		}
	}
	impN := f.m.ImportedFuncCount()
	for target := range f.calleeHints {
		declared, valid := f.m.FuncTypeIndex(uint32(impN + target))
		if !valid {
			return false
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return false
		}
		for _, acceptedKey := range accepted {
			if candidate == acceptedKey && !f.calleeHints[target].flags.has(hintPreservesCallerPins) {
				return false
			}
		}
	}
	return true
}

func (f *fn) callRef(r *wasm.Reader) error {
	f.stats.call("ref")
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("call_ref: bad type %d", typeIdx)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("call_ref: type %d exceeds bounded native identity", typeIdx)
	}

	f.materializePendingTraps()
	ref := f.materialize(f.popValue())
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	f.pinned = f.pinned.add(ref)
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	code := f.allocReg(0)
	f.ld64(code, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	// Per the Wasm typed-function-references / WasmGC spec, call_ref is statically
	// typed by validation and only traps on null funcref; skip the redundant dynamic
	// signature-hash check under v6 GC ABI.
	if !f.gcDisableLegacyHandleCast {
		f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	}
	v6RegCall := f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft)
	// Eager self-contained v6 module fast path: every non-null funcref with a
	// regABI signature is statically guaranteed to be FuncRefEntryInternal
	// (no lazy stubs, no escaping funcrefs), so skip home load and wrapper diamond.
	if !f.moduleEH && f.opt(optRegABI) && len(ft.Results) <= 2 &&
		(sigFitsRegABI(ft) || v6RegCall) && f.moduleFuncrefsStrictlyInternal() {
		f.pinned = f.pinned.remove(ref)
		f.release(ref)
		f.pinned = f.pinned.add(code)
		f.stats.peep("local-only-call-ref")
		preservesPins := f.ehTryDepth == 0 && !recordRoots && f.fpinnedLocalMask == 0 && f.pinnedLocalMask&regMask(0xff) == 0 && f.allLocalFunctionsOfTypePreservePins(typeIdx)
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, preservesPins, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		return nil
	}
	home := f.allocReg(maskOf(ref, code))
	f.ld64(home, ref, runtime.TableEntryHomeLinMemOffset)

	if (f.opt(optRegABI) && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft))) || v6RegCall {
		roots := f.rootsBottomToTop()
		types := make([]machineType, len(roots))
		var gcRoots []bool
		if f.tracksGCFrameRoots() {
			gcRoots = f.gcRootFlags(roots)
		}
		var preservedArgRegs [8]Reg
		pCount := len(ft.Params)
		canForwardArgs := false
		for i, id := range roots {
			root := f.s.node(id)
			types[i] = rootMachineType(root)
			if canForwardArgs && i >= len(roots)-pCount {
				if root.elemKind() == ekValue && root.st.kind == stLocalReg &&
					hostCallPreservedGP.has(root.st.reg) && (root.st.typ == mtI32 || root.st.typ == mtI64) {
					preservedArgRegs[i-(len(roots)-pCount)] = root.st.reg
				}
			}
		}
		f.pinned = f.pinned.add(code).add(home)
		f.flush()
		savedLocals := append([]localDef(nil), f.locals...)
		kind := f.descriptorEntryKind(home, maskOf(ref, code, home))
		f.cmpImm(kind, uint32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.Bcond(condNE)
		// Defense in depth: verify the internal descriptor's home matches this instance.
		f.a.AndImm64(X16, home, ^uint64(abi.FuncRefHomeTagMask))
		f.cmpRR(X16, linMemReg, true)
		wrapperForeign := f.a.Bcond(condNE)
		f.pinned = f.pinned.remove(ref).remove(home)
		f.release(ref)
		f.release(home)
		f.release(kind)
		// Forward preserved-register args directly on the internal call_ref fast
		// path to avoid a store-to-load stall against the stack slot just written
		// by f.flush() (needed only on the cold cross-instance wrapper path).
		if canForwardArgs {
			flushedRoots := f.rootsBottomToTop()
			if len(flushedRoots) >= pCount {
				for i := 0; i < pCount; i++ {
					if reg := preservedArgRegs[i]; reg != regNone && reg != code {
						n := f.s.node(flushedRoots[len(flushedRoots)-pCount+i])
						n.st.kind = stLocalReg
						n.st.reg = reg
					}
				}
			}
		}
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, false, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		fastLocals := append([]localDef(nil), f.locals...)
		done := f.a.Branch()

		f.patchBranch19(wrapper, f.a.Len())
		f.patchBranch19(wrapperForeign, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
		targetContext := f.allocReg(maskOf(ref, code, home, kind))
		f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.release(ref)
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kind, home)
		f.release(kind)
		f.st64(linMemReg, -int32(offSpillRegion), code)
		f.release(code)
		f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
		f.reconcileWrapperCallLocals(fastLocals)
		f.patchBranch26(done, f.a.Len())
		return nil
	}

	targetContext := f.allocReg(maskOf(ref, code, home))
	f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)
	f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
	return nil
}

// emitIndirectCallHomeAware makes the indirect call to the code ptr stashed at
// [linMem-offSpillRegion], running the funcref in its home instance's context.
// homeReg holds the entry's home linMem base and targetContextReg identifies its
// owning instance. Matching caller/target contexts take the plain frameless
// wrapper path, even when memory aliases are possible. Otherwise preserve the caller's
// whole-module-invariant registers (linMemReg, X23-X25, X27), copy the per-execution control
// words caller→callee, and enter the callee's offset-0 entry with X1 = its linMem
// (the same context-swap as emitCrossInstanceCall, selected at run time).
func (f *fn) emitIndirectCallHomeAware(ft *wasm.CompType, homeReg, targetContextReg Reg, rootOffsets []uint32, recordRoots bool) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	// Stash the home linear-memory and target-context pointers above the results.
	// The frame is stable during the frameless call, so both survive arg staging
	// and the cross-instance path's SP changes. Reserve the whole scratch range
	// through spillFloor while flushing: maxSpill sizes the frame, but curSpillSlot
	// deliberately does not treat that high-water mark as live storage. In
	// particular, flushWideStack stages above the current operand extent and would
	// otherwise overwrite these manually written slots.
	homeSlot := resultSlot + resultSlots
	targetContextSlot := homeSlot + 1
	scratchEnd := targetContextSlot + 1
	if scratchEnd > f.maxSpill {
		f.maxSpill = scratchEnd
	}
	f.st64(SP, f.spillOff(homeSlot), homeReg)
	f.st64(SP, f.spillOff(targetContextSlot), targetContextReg)
	f.release(homeReg)
	f.release(targetContextReg)

	oldSpillFloor := f.spillFloor
	if scratchEnd > f.spillFloor {
		f.spillFloor = scratchEnd
	}
	f.flush() // args → canonical slot-width slots
	f.spillFloor = oldSpillFloor
	// Wrapper descriptor calls may enter a host import or foreign-instance
	// function that does not preserve this module's internal callee-saved ABI.
	f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	f.storePinnedGlobals(false) // value-pinned globals → cells
	f.storeModuleGlobals(X9)         // same-instance callee's offset-0 prologue reloads from cells
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.a.LeaSP(X0, argOff)                 // args = &first arg slot
	f.a.LeaSP(X3, f.spillOff(resultSlot)) // results = &slot top

	f.ld64(X11, SP, f.spillOff(homeSlot))          // target home linMem
	f.ld64(X12, SP, f.spillOff(targetContextSlot)) // target instance context
	f.ld64(X13, linMemReg, -int32(offFuncRefDescPtr))
	f.ld64(X13, X13, runtime.FuncRefContextOffset) // caller instance context
	f.cmpRR(X12, X13, true)
	jne := f.a.Bcond(condNE)
	// Same instance: establish the complete wrapper ABI and call directly.
	f.a.MovReg64(X1, linMemReg)
	f.ld64(X2, linMemReg, -int32(offTrapCellPtr))
	f.ld64(X16, linMemReg, -int32(offSpillRegion))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 0, rootOffsets)
	}
	jdone := f.a.Branch()
	// Cross-instance: preserve the caller's invariants (+ one alignment pad), copy
	// the control words caller→callee, enter with X1 = callee linMem, then restore.
	f.patchBranch19(jne, f.a.Len()) // the false edge is a B.cond (imm19)
	f.a.StpPre(linMemReg, X24, SP, -16)
	f.a.StpPre(X25, X23, SP, -16)
	f.a.StpPre(X27, ehReg, SP, -16)
	f.a.StpPre(X13, X12, SP, -16)
	f.copyInstanceContext(X11, X12)
	f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
	f.st64(X11, -int32(offTrapHandlerPtr), X9)
	f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
	f.st64(X11, -int32(offTrapStackReentry), X9)
	f.ld64(X9, linMemReg, -int32(offStackFence))
	f.st64(X11, -int32(offStackFence), X9)
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
	f.st64(X11, -int32(offTrapCellPtr), X9)
	f.a.MovReg64(X1, X11)
	f.ld64(X2, X11, -int32(offTrapCellPtr))
	f.ld64(X16, linMemReg, -int32(offSpillRegion)) // linMemReg unchanged by the pushes
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		// Four 16-byte records preserve caller invariants while the foreign
		// wrapper runs. Frame walking adds this adjustment to recover the
		// caller's stable post-prologue SP.
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 64, rootOffsets)
	}
	f.a.LdpPost(X13, X12, SP, 16)
	f.a.LdpPost(X27, ehReg, SP, 16)
	f.a.LdpPost(X25, X23, SP, 16)
	f.a.LdpPost(linMemReg, X24, SP, 16)
	f.copyInstanceContext(linMemReg, X13)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()           // cross-instance callee may have written shared global cells
	f.patchBranch26(jdone, f.a.Len()) // fr.jdone is an unconditional B (imm26)
	f.clearFrameForward()
	f.clearMemLoadCache()

	f.reloadLocalsForClobbers(^regMask(0), ^regMask(0))
	f.derivePinnedGlobals()

	// Publish the wrapper results without imposing a physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
}

// finishWrapperResults removes consumed arguments and publishes wrapper-ABI
// results on the operand stack. Common narrow signatures retain the established
// register-resident path. Very wide signatures stay in canonical slots so legal
// multi-value calls are not limited by the physical register file.
func (f *fn) finishWrapperResults(belowTypes []machineType, resultSlot int, results []wasm.ValType) {
	f.finishWrapperResultsWithRoots(belowTypes, nil, resultSlot, results)
}

func (f *fn) adoptWideWrapperResults(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	dstSlot := 0
	for _, typ := range belowTypes {
		dstSlot += typ.stackSlots()
	}
	resultSlots := funcTypeSlots(results)
	f.moveSlots(resultSlot, dstSlot, resultSlots)

	types := f.scratchState().tmpTypes[:0]
	if need := len(belowTypes) + len(results); cap(types) < need {
		types = make([]machineType, 0, need)
	}
	types = append(types, belowTypes...)
	for _, result := range results {
		types = append(types, mtOf(result))
	}
	f.scratchState().tmpTypes = types
	if !f.tracksGCFrameRoots() {
		f.setDepthTypes(types)
		return
	}
	gcRoots := f.scratchState().tmpGCRoots[:0]
	gcRoots = append(gcRoots, belowGCRoots...)
	for _, result := range results {
		gcRoots = append(gcRoots, arm64GCFrameRefType(f.m, result))
	}
	f.scratchState().tmpGCRoots = gcRoots
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// loadImportDispatchBase uses the function-local cache only for the import-only
// call graph whose entry establishes it.
func (f *fn) loadImportDispatchBase(dst Reg) {
	if f.cacheImportDispatch {
		f.a.MovReg64(dst, X25)
	} else {
		f.ld64(dst, linMemReg, -int32(offImportDispatchPtr))
	}
}

// nativeI32ImportAliases admits identical scalar imports or one scalar import in a shared-memory
// module, whose body must also pass nativeImportVariantEligible. A
// runtime native-leaf tag still guards entry to the specialized body.
func nativeI32ImportAliases(m *wasm.Module) bool {
	if len(m.Imports) < 2 && !(len(m.Imports) == 1 && len(m.Memories) == 1 && m.Memories[0].Shared) {
		return false
	}
	first := m.Imports[0]
	if first.Type.Kind != wasm.ExternFunc {
		return false
	}
	ft, ok := m.ImportFuncType(0)
	if !ok || len(ft.Params) < 1 || len(ft.Params) > 2 || len(ft.Results) != 1 || ft.Results[0] != wasm.I32 {
		return false
	}
	for _, param := range ft.Params {
		if param != wasm.I32 {
			return false
		}
	}
	for _, imp := range m.Imports[1:] {
		if imp.Module != first.Module || imp.Name != first.Name || imp.Type != first.Type {
			return false
		}
	}
	return true
}

func (f *fn) nativeImportVariantEligible(body []byte) bool {
	if len(f.m.Memories) != 0 {
		mt := f.m.Memories[0]
		if f.guardMode || len(f.m.Memories) != 1 || !mt.Shared || mt.Limits.Addr64 || !mt.Limits.HasMax || mt.Limits.Min != mt.Limits.Max {
			return false
		}
		if bounded, _ := shared.BoundedFixedSharedHostSegments(body, uint32(f.m.ImportedFuncCount()), 0); !bounded {
			return false
		}
	}
	if profileEnabled || len(body) > 384 || len(f.m.Tables) != 0 || len(f.m.Tags) != 0 || f.gcFrameRoots != nil && f.gcFrameRoots.Candidate || len(f.ft.Params) != 1 || f.ft.Params[0] != wasm.I32 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || len(f.importBindings) != f.m.ImportedFuncCount() {
		return false
	}
	for i, binding := range f.importBindings {
		if !binding.Dynamic || binding.ImportIndex != uint32(i) {
			return false
		}
	}
	return nativeImportIntegerBody(f, body)
}

func nativeImportIntegerBody(f *fn, body []byte) bool {
	for _, typ := range f.localType {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		var imm wasm.InstructionImmediate
		if wasm.ClassifyInstructionImmediateInto(&r, op, &imm) != nil {
			return false
		}
		switch {
		case op == 0 || op == 1 || op >= 2 && op <= 5 || op >= 0x0b && op <= 0x10 || op == 0x1a || op == 0x1b || op >= 0x20 && op <= 0x22:
		case op == 0x28 || op == 0x29 || op >= 0x2c && op <= 0x37 || op >= 0x3a && op <= 0x3e:
			if len(f.m.Memories) != 1 || !f.threadedMemory0 {
				return false
			}
		case op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x5a || op >= 0x67 && op <= 0x8a || op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4:
		default:
			return false
		}
	}
	return true
}

// The ordinary and integer host park/resume bridges both save X19–X27.
const hostCallPreservedGP regMask = (1 << (X27 + 1)) - (1 << X19)

// Snapshot the choice once at function setup so all dynamic import alternatives
// agree on their local-state join. A clobbering branch homes live pins.
func (f *fn) preserveNativeImportLocals(nativeCandidate bool) bool {
	return nativeCandidate && f.usesCalls && (f.m.ImportedFuncCount() > 1 || f.sharedNativePins)
}

// Keep source trap/load order and reject overlapping noncanonical homes.
func (f *fn) nativeSharedArgPrefixSafe(roots []nodeID) bool {
	const params = 1
	if params < 1 || params > 2 || len(roots) < params || len(roots) > len(intArgRegs) {
		return false
	}
	for i, id := range roots[:len(roots)-params] {
		root := f.s.node(id)
		plain := root.st.kind == stLocalReg || root.st.kind == stConst || root.st.kind == stSlot && root.st.slotIndex() == i
		if root.elemKind() != ekValue || !plain || root.st.typ != mtI32 && root.st.typ != mtI64 {
			return false
		}
	}
	for i, id := range roots[len(roots)-params:] {
		root := f.s.node(id)
		if root.elemKind() == ekValue && root.st.kind == stSlot && root.st.slotIndex() != len(roots)-params+i {
			return false
		}
	}
	return true
}

// Compute the argument prefix before flush reuses the operand-root scratch.
func (f *fn) tailArgumentStartSlot(roots []nodeID, params int) int {
	prefix := roots[:len(roots)-params]
	// Every operand occupies one slot; v128 occupies one additional slot.
	slot := len(prefix)
	for _, id := range prefix {
		root := f.s.node(id)
		if rootMachineType(root) == mtV128 {
			slot++
		}
	}
	return slot
}
