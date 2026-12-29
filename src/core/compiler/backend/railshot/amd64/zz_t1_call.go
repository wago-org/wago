// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/encoder/amd64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"sort"
)

// refreshCachedMemoryBoundAfterExternalCall reestablishes the memory-zero
// bounds cache after a continuation resumes from code outside this compilation
// context. The external code may have grown an aliased memory, and a
// cross-instance continuation must read from the restored caller basedata.
func (f *zT1Body) refreshCachedMemoryBoundAfterExternalCall() {
	if f.memSizeReg != regNone {
		f.loadMemoryCache()
	}
}

// regABIEnabled turns on the register-based internal-call ABI (default on;
// WAGO_Amd64_NOREGABI=1 forces the wrapper ABI everywhere, for A/B measurement).
var regABIEnabled = true

// noStackFence skips the per-entry stack-overflow fence check (A/B measurement).
var noStackFence = false

// noStackReg disables the WARP STACK_REG lazy local model (reverts to spill-all/
// reload-all around calls, no branch reconcile) — A/B measurement.
var noStackReg = false

// Function calls. Internal (wasm→wasm) calls use wago's WasmWrapper ABI: the
// arguments and result slots live in a native-stack buffer at RSP; the callee is
// entered with RDI=args, RSI=linMem, RDX=trap, RCX=results — exactly what the
// prologue expects. Ported from WARP's call lowering but retargeted to wago's
// ABI/runtime (host imports adapt to wago's re-entry model, not WARP's
// synchronous native calls — the no-cgo constraint).

// callReloc records a CallRel32 site whose rel32 must be patched to point at the
// target local function's entry once the module is laid out.
type callReloc struct {
	at           uint32 // byte offset of the rel32 field within this function's code
	target       uint32 // target local-function index (into m.Code)
	internal     bool   // target the callee's register-ABI internal entry (else offset 0)
	gcStub       gcSharedStubKind
	tailEdge     uint8 // optional zero/nonzero edge into a proved frameless local entry
	entryAdvance uint8 // skip the entry poll on a proved local self-call
}

const invalidCallRelocField = ^uint32(0)

func (f *zT1Body) compactCallRelocField(value int) uint32 {
	if value < 0 || uint64(value) >= uint64(invalidCallRelocField) {
		f.setRepresentationLimit(functionRepresentationCallReloc)
		return 0
	}
	return uint32(value)
}

func (f *zT1Body) newCallReloc(at, target int, internal bool) callReloc {
	rl := callReloc{
		at:       f.compactCallRelocField(at),
		target:   f.compactCallRelocField(target),
		internal: internal,
	}
	if internal && f.selfEntryAfterPoll > 0 && target+f.m.ImportedFuncCount() == f.globalIdx {
		rl.entryAdvance = 1 // replaced with the final displacement after relaxation
	}
	return rl
}

func (f *zT1Body) newGCStubCallReloc(at int, stub gcSharedStubKind) callReloc {
	return callReloc{at: f.compactCallRelocField(at), gcStub: stub}
}

// intArgRegs is the integer argument/result register order for the internal
// register-call ABI (our own convention, not the C ABI). RDI is the eighth
// integer argument/result after the wrapper has consumed its args pointer;
// R12-R15 hold pinned locals and RBX holds linMem.
var intArgRegs = []Reg{RAX, RCX, RDX, R8, R9, R10, R11, RDI}
var fpArgRegs = []Reg{0, 1, 2, 3, 4, 5, 6, 7} // XMM0..XMM7; single float result returns in XMM0.

func isIntValType(t wasm.ValType) bool {
	return wasm.EqualValType(t, wasm.I32) || wasm.EqualValType(t, wasm.I64)
}

func isFloatValType(t wasm.ValType) bool {
	return wasm.EqualValType(t, wasm.F32) || wasm.EqualValType(t, wasm.F64)
}

func sigIsIntOnly(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if !isIntValType(t) {
			return false
		}
	}
	for _, t := range ft.Results {
		if !isIntValType(t) {
			return false
		}
	}
	return true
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

// sigFitsDirectCrossTailABI is the bounded direct InstanceExport tail surface.
// The original shape is integer-only with up to two integer results. The first
// mixed-bank extension admits exactly (i32, f64) -> f64; a second exact shape
// admits (f64) -> i32. The fixed nested record restores the one result slot into
// XMM0 or RAX according to the result type. Other float shapes remain gated until
// they receive their own exact ABI proof.
func sigFitsDirectCrossTailABI(ft *wasm.CompType) bool {
	// The cross-instance wrapper still stages at most seven GP parameters.
	gp := 0
	for _, t := range ft.Params {
		if isIntValType(t) {
			gp++
		}
	}
	if gp > 7 {
		return false
	}
	if sigIsIntOnly(ft) || len(ft.Results) == 0 {
		// Parameter banks are staged into the target wrapper's basedata before
		// transfer. Mixed-bank void calls therefore need no result-record shape.
		return true
	}
	if len(ft.Params) == 2 && wasm.EqualValType(ft.Params[0], wasm.I32) && wasm.EqualValType(ft.Params[1], wasm.F64) &&
		len(ft.Results) == 1 && wasm.EqualValType(ft.Results[0], wasm.F64) {
		return true
	}
	return len(ft.Params) == 1 && wasm.EqualValType(ft.Params[0], wasm.F64) &&
		len(ft.Results) == 1 && wasm.EqualValType(ft.Results[0], wasm.I32)
}

// sigFitsRegABI reports whether a signature can use the register ABI: integer-
// and float params are assigned to separate GP/XMM banks; one result returns in
// RAX or XMM0; two results use independent GP/FP banks, and integer-only
// signatures can return up to eight values in RAX/RDX/RCX/R8/R9/R10/R11/RDI;
// float-only signatures can use all eight XMM result registers. Mixed results
// use up to two registers in each bank.
func sigFitsRegABI(ft *wasm.CompType) bool {
	if len(ft.Results) > len(intArgRegs) && !(preparedDirectFloatSupported && len(ft.Results) <= len(fpArgRegs) && sigIsFloatOnly(ft)) ||
		len(ft.Results) > 2 && !registerQuadResultsSupported {
		return false
	}
	if len(ft.Results) > 2 && !sigIsIntOnly(ft) && !(preparedDirectFloatSupported && sigIsFloatOnly(ft)) && !sigHasMixedWideResults(ft) {
		return false
	}
	if len(ft.Results) == 2 && !((isIntValType(ft.Results[0]) && isIntValType(ft.Results[1])) ||
		(preparedDirectFloatSupported &&
			(isIntValType(ft.Results[0]) || isFloatValType(ft.Results[0])) &&
			(isIntValType(ft.Results[1]) || isFloatValType(ft.Results[1])))) {
		return false
	}
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case isIntValType(t):
			gp++
		case isFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(intArgRegs) || fp > len(fpArgRegs) {
		return false
	}
	for _, t := range ft.Results {
		if !isIntValType(t) && !isFloatValType(t) {
			return false
		}
	}
	return true
}

// sigFitsV6RefRegABI reports whether a function signature containing at least
// one WasmRef parameter or result can use the AMD64 GP/XMM register ABI in v6
// WasmGC mode (all WasmRefs passed in GP arg registers).
func sigFitsV6RefRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 {
		return false
	}
	hasRef := false
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case isIntValType(t):
			gp++
		case t.Kind() == wasm.ValRef:
			gp++
			hasRef = true
		case isFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(intArgRegs) || fp > len(fpArgRegs) {
		return false
	}
	if len(ft.Results) == 1 {
		r := ft.Results[0]
		if r.Kind() == wasm.ValRef {
			hasRef = true
		} else if !isIntValType(r) && !isFloatValType(r) {
			return false
		}
	}
	return hasRef
}

func sigIsV6GPOnly(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if !isIntValType(t) && t.Kind() != wasm.ValRef {
			return false
		}
	}
	for _, t := range ft.Results {
		if !isIntValType(t) && t.Kind() != wasm.ValRef {
			return false
		}
	}
	return true
}

func moduleHasTailTransfer(allHints []funcHints) bool {
	for i := range allHints {
		if allHints[i].flags.has(hintHasTailCall) {
			return true
		}
	}
	return false
}

func sharedTailAdapterShape(ft *wasm.CompType) int {
	if ft == nil {
		return -1
	}
	if len(ft.Results) == 0 {
		return 0
	}
	if len(ft.Results) == 1 {
		mt := mtOf(ft.Results[0])
		if mt == mtF32 {
			return 2
		}
		if mt == mtF64 {
			return 3
		}
		return 1
	}
	return -1
}

func sharedTailAdapterStubKind(shape int) gcSharedStubKind {
	switch shape {
	case 0:
		return gcSharedStubTailAdapterReturnVoid
	case 1:
		return gcSharedStubTailAdapterReturnGP
	case 2:
		return gcSharedStubTailAdapterReturnF32
	case 3:
		return gcSharedStubTailAdapterReturnF64
	default:
		return gcSharedStubNone
	}
}

func (f *zT1Fn) emitAdapterReturnAddr(reg Reg) {
	if f.sharedTailAdapterReturn {
		if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
			leaSite := f.a.LeaRipPlaceholder(reg)
			f.relocs = append(f.relocs, callReloc{
				at:     uint32(leaSite),
				gcStub: sharedTailAdapterStubKind(shape),
			})
			return
		}
	}
	leaSite := f.a.LeaRipPlaceholder(reg)
	f.a.PatchRel32(leaSite, f.adapterReturnOff)
	if f.policy.CompactNative {
		f.adapterReturnReferenced = true
	}
}

func appendSharedTailAdapterReturnStubsAMD64(stubCode []byte, stubOffsets [gcSharedStubMax]int, relocs [][]callReloc, m *wasm.Module, modGlobals []moduleGlobalPin) ([]byte, [gcSharedStubMax]int) {
	var used [4]bool
	anyUsed := false
	for i := range relocs {
		for _, rl := range relocs[i] {
			switch rl.gcStub {
			case gcSharedStubTailAdapterReturnVoid:
				used[0], anyUsed = true, true
			case gcSharedStubTailAdapterReturnGP:
				used[1], anyUsed = true, true
			case gcSharedStubTailAdapterReturnF32:
				used[2], anyUsed = true, true
			case gcSharedStubTailAdapterReturnF64:
				used[3], anyUsed = true, true
			}
		}
	}
	if !anyUsed {
		return stubCode, stubOffsets
	}
	if len(stubCode) == 0 {
		for i := range stubOffsets {
			stubOffsets[i] = -1
		}
	}
	a := &amd64.Asm{B: stubCode}
	stubFn := zT1Fn{m: m, a: a, globalCellReg: regNone}
	stubFn.installModuleGlobals(modGlobals)
	for s := range 4 {
		if !used[s] {
			continue
		}
		stubOffsets[sharedTailAdapterStubKind(s)] = a.Len()
		a.Pop(RCX)
		stubFn.storeModuleGlobals(RDX)
		switch s {
		case 1:
			a.Store64(RCX, 0, RAX)
		case 2:
			a.FStoreDisp(RCX, 0, 0, false)
		case 3:
			a.FStoreDisp(RCX, 0, 0, true)
		}
		a.XorSelf32(RAX)
		a.Ret()
	}
	return a.B, stubOffsets
}

func preparedDirectIntSig(ft *wasm.CompType) bool {
	if len(ft.Params) > len(intArgRegs) || len(ft.Results) > len(intArgRegs) || len(ft.Results) > 2 && !registerQuadResultsSupported {
		return false
	}
	for _, typ := range ft.Params {
		if !isIntValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) {
			return false
		}
	}
	return true
}

func preparedDirectFloatSig(ft *wasm.CompType) bool {
	if len(ft.Params) > len(fpArgRegs) || len(ft.Results) > len(fpArgRegs) {
		return false
	}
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

func preparedDirectMixedSig(ft *wasm.CompType) bool {
	if len(ft.Params) > 4 || len(ft.Results) > 4 || len(ft.Results) > 2 && !sigHasMixedWideResults(ft) {
		return false
	}
	for _, typ := range ft.Params {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	return !preparedDirectIntSig(ft) && !preparedDirectFloatSig(ft)
}

// sigFitsReferenceResultRegABI is the staged typed-tail extension of the native
// register ABI. It admits one funcref result in RAX with numeric parameters only.
// The descriptor pointer remains owned by the instance's bounded descriptor arena;
// no GC-managed reference or foreign wrapper result is admitted by this shape.
func sigFitsReferenceResultRegABI(ft *wasm.CompType, m *wasm.Module) bool {
	if len(ft.Results) != 1 || len(ft.Params) > len(intArgRegs)+len(fpArgRegs) {
		return false
	}
	// Match the runtime descriptor's function-reference result ABI. Other
	// references require wrapper bodies so adapters cannot end a live GC chain.
	result := ft.Results[0]
	if result.Kind() != wasm.ValRef {
		return false
	}
	heap := result.Ref().Heap()
	if heap.Kind() == wasm.HeapAbs && heap.Abs() != wasm.HeapFunc && heap.Abs() != wasm.HeapNoFunc {
		return false
	}
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case isIntValType(t):
			gp++
		case isFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > 7 || fp > len(fpArgRegs) {
		return false
	}
	if heap.Kind() == wasm.HeapTypeIndex {
		if m == nil {
			return false
		}
		index := heap.Type().Index
		if heap.Type().Rec {
			// Stored signatures retain group-local indexes. Locate their group
			// without copying or resolving the whole signature.
			base, found := uint32(0), false
			for gi := range m.Types {
				group := &m.Types[gi]
				for si := range group.SubTypes {
					if &group.SubTypes[si].Comp == ft {
						if index >= uint32(len(group.SubTypes)) {
							return false
						}
						index += base
						found = true
						break
					}
				}
				if found {
					break
				}
				base += uint32(len(group.SubTypes))
			}
			if !found {
				return false
			}
		}
		st, ok := m.TypeSubType(index)
		if !ok || st.Comp.Kind != wasm.CompFunc {
			return false
		}
	} else if kind, ok := heap.DefCompKind(); heap.Kind() != wasm.HeapAbs && (!ok || kind != wasm.CompFunc) {
		return false
	}
	return true
}

// sigFitsGeneralRegABI classifies signatures that can stay entirely in the
// physical register ABI. It accepts integer, floating-point and reference
// values. Ownership and GC-domain checks remain separate from this mechanical
// predicate.
func sigFitsGeneralRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 2 {
		return false
	}
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		switch {
		case isIntValType(typ), typ.Kind() == wasm.ValRef:
			gp++
		case isFloatValType(typ):
			fp++
		default:
			return false
		}
	}
	if gp > 7 || fp > len(fpArgRegs) {
		return false
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) && !isFloatValType(typ) && typ.Kind() != wasm.ValRef {
			return false
		}
	}
	if len(ft.Results) == 2 {
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				return false
			}
		}
	}
	return true
}

// sigFitsTypedReferenceRegABI retains the tail-call predicate name used by the
// typed-reference ABI paths. Its register classification is general.
func sigFitsTypedReferenceRegABI(ft *wasm.CompType) bool {
	return sigFitsGeneralRegABI(ft)
}

func tailResultABICompatible(a, b []wasm.ValType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if wasm.EqualValType(a[i], b[i]) {
			continue
		}
		// Validation already proved reference-result covariance. Native tail
		// transfer only needs the common one-slot descriptor-pointer ABI here.
		if a[i].Kind() != wasm.ValRef || b[i].Kind() != wasm.ValRef {
			return false
		}
	}
	return true
}

// selectedInlineTarget removed: T2/T3 handles all inlining.

func (f *zT1Body) callOp(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("call: unknown function %d", idx)
	}
	declaredType := ft
	imported := f.importedFunctionCount()
	if int(idx) < imported && f.customInstructions != nil {
		if custom, ok := f.customInstructions[idx]; ok && (pluginAMD64Lowering(custom) != nil || len(custom.Nodes) != 0) {
			// Native lowering replaces the source call without a return address.
			// Consume its mask so later calls retain their source-site liveness.
			f.consumeGCFrameCallsite()
			return f.finishProvedGCCallResultCast(r, declaredType, f.emitCustomInstruction(custom, ft))
		}
	}
	// A forwarding body replaces one source call with one real destination call.
	// Its equal signature keeps the existing caller liveness mask applicable.
	if len(f.gcTypeLayouts) != 0 && !f.coldLarge {
		for hop := 0; hop < 4; hop++ {
			target, targetType, ok := f.gcForwardCallTarget(idx, ft)
			if !ok {
				break
			}
			idx, ft = target, targetType
			f.stats.peep("gc-forward-call")
		}
	}
	if int(idx) < imported {
		if f.importBindings != nil && int(idx) < len(f.importBindings) && (f.importBindings[idx].Dynamic || f.importBindings[idx].CrossInstance) {
			return f.finishProvedGCCallResultCast(r, declaredType, f.emitDynamicHostOrCrossInstance(f.importBindings[idx], ft))
		}
		// A module with any returning host import uses the synchronous control
		// frame for ALL its host calls, so the async log and the control frame
		// never both occupy offCustomCtx. Otherwise void imports keep the cheaper
		// async log-and-replay path.
		if f.syncHostCalls || len(ft.Results) != 0 {
			return f.finishProvedGCCallResultCast(r, declaredType, f.callHostSync(int(idx), ft)) // synchronous re-entry
		}
		return f.finishProvedGCCallResultCast(r, declaredType, f.callHost(int(idx), ft)) // void: async log-and-replay
	}
	// `call f; local.set x` fusion: an int-only register-ABI call whose single
	// int result feeds a pinned local moves RAX straight into the local's
	// register — no intermediate result register, no separate set lowering.
	hint := -1
	if f.opt(optRegABI) && ((sigFitsRegABI(ft) && sigIsIntOnly(ft)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft) && sigIsV6GPOnly(ft))) && len(ft.Results) == 1 {
		r2 := *r // peek past the call without committing
		if b, err := r2.Byte(); err == nil && b == 0x21 {
			if x, err := r2.U32(); err == nil {
				if pr, isFloat, ok := f.pinReg(int(x)); ok && !isFloat && pr != regNone {
					// All operand-stack refs to x are flushed to slots by the call
					// sequence itself, so skipping setLocal's realizeLocalRefs is safe.
					f.stats.peep("call-localset-fuse")
					hint = int(x)
					if err := r.JumpTo(r2.Offset()); err != nil {
						return err
					}
				}
			}
		}
	}
	// Resolve trapping roots before register staging visits the arguments.
	f.materializeTrapsBefore(f.s.head)
	return f.finishProvedGCCallResultCast(r, declaredType, f.callInternal(int(idx)-imported, ft, hint))
}

func (f *zT1Body) emitCustomInstruction(custom CustomInstruction, ft *wasm.CompType) error {
	if lowering := pluginAMD64Lowering(custom); lowering != nil {
		return f.emitPluginAMD64(lowering, custom.InputWidths, custom.ResultWidth, len(ft.Results), custom.CustomInputs, custom.CustomOutput)
	}
	if len(ft.Results) != 1 || !wasm.EqualValType(ft.Results[0], wasm.I32) {
		return fmt.Errorf("custom instruction %d must return one i32", f.globalIdx)
	}
	// Snapshot physical arguments into stable frame slots. Recipes are expression
	// DAGs, not a postfix-only macro: an input may be reused, reordered, or omitted.
	// Keeping the original argument nodes on the operand stack reserves the slots
	// until the result has been fully materialized.
	var args []*elem
	var argSlots []int
	if !custom.StackCompatible {
		roots := f.rootsBottomToTop()
		if len(roots) < len(ft.Params) {
			return fmt.Errorf("custom instruction %d has %d stack argument(s), want %d", f.globalIdx, len(roots), len(ft.Params))
		}
		// Snapshotting an argument can trap before an earlier deferred stack
		// value. Resolve pending traps in bytecode order before visiting arguments.
		f.materializePendingTraps()
		args = append([]*elem(nil), roots[len(roots)-len(ft.Params):]...)
		argSlots = make([]int, len(args))
		for i, arg := range args {
			f.materialize(arg)
			f.spill(arg)
			argSlots[i] = arg.st.slotIndex()
		}
	}

	maskTop := func(width int32) {
		if width >= 32 {
			return
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64((uint64(1) << uint(width)) - 1)})
		f.pushBinOp(opAnd, mtI32)
	}
	signExtendTop := func(width int32) {
		if width >= 32 {
			return
		}
		shift := int64(32 - width)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: shift})
		f.pushBinOp(opShl, mtI32)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: shift})
		f.pushBinOp(opShrS, mtI32)
	}
	var emit func(int) error
	emit = func(id int) error {
		if id < 0 || id >= len(custom.Nodes) {
			return fmt.Errorf("custom instruction node %d out of range", id)
		}
		n := custom.Nodes[id]
		switch n.Op {
		case CustomInstructionInput:
			if custom.StackCompatible {
				return nil // physical parameters already occupy the operand stack
			}
			if n.Input < 0 || n.Input >= len(argSlots) {
				return fmt.Errorf("custom instruction input %d out of range", n.Input)
			}
			f.pushValue(storage{kind: stSlot, typ: mtI32, aux: uint32(argSlots[n.Input])})
			maskTop(n.Width)
			return nil
		case CustomInstructionConst:
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(n.Const)})
			return nil
		case CustomInstructionNot:
			if err := emit(n.A); err != nil {
				return err
			}
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: -1})
			f.pushBinOp(opXor, mtI32)
			maskTop(n.Width)
		case CustomInstructionIsZero:
			if err := emit(n.A); err != nil {
				return err
			}
			f.pushUnOp(opEqz, mtI32)
		case CustomInstructionSelect:
			if err := emit(n.A); err != nil {
				return err
			}
			if err := emit(n.B); err != nil {
				return err
			}
			if err := emit(n.C); err != nil {
				return err
			}
			f.emitSelect()
			maskTop(n.Width)
		default:
			if err := emit(n.A); err != nil {
				return err
			}
			operandWidth := custom.Nodes[n.A].Width
			signed := n.Op == CustomInstructionShrS || n.Op == CustomInstructionLtS || n.Op == CustomInstructionLeS || n.Op == CustomInstructionGtS || n.Op == CustomInstructionGeS
			if signed {
				signExtendTop(operandWidth)
			}
			if err := emit(n.B); err != nil {
				return err
			}
			if signed && n.Op != CustomInstructionShrS {
				signExtendTop(operandWidth)
			}
			if n.Op == CustomInstructionShl || n.Op == CustomInstructionShrU || n.Op == CustomInstructionShrS {
				if operandWidth < 32 {
					f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(operandWidth)})
					f.pushBinOp(opRemU, mtI32)
				}
			}
			var op wOp
			switch n.Op {
			case CustomInstructionAdd:
				op = opAdd
			case CustomInstructionSub:
				op = opSub
			case CustomInstructionMul:
				op = opMul
			case CustomInstructionAnd:
				op = opAnd
			case CustomInstructionOr:
				op = opOr
			case CustomInstructionXor:
				op = opXor
			case CustomInstructionShl:
				op = opShl
			case CustomInstructionShrU:
				op = opShrU
			case CustomInstructionShrS:
				op = opShrS
			case CustomInstructionEq:
				op = opEq
			case CustomInstructionNe:
				op = opNe
			case CustomInstructionLtU:
				op = opLtU
			case CustomInstructionLtS:
				op = opLtS
			case CustomInstructionLeU:
				op = opLeU
			case CustomInstructionLeS:
				op = opLeS
			case CustomInstructionGtU:
				op = opGtU
			case CustomInstructionGtS:
				op = opGtS
			case CustomInstructionGeU:
				op = opGeU
			case CustomInstructionGeS:
				op = opGeS
			default:
				return fmt.Errorf("unsupported custom instruction operation %d", n.Op)
			}
			f.pushBinOp(op, mtI32)
			if !isCompare(op) {
				maskTop(n.Width)
			}
		}
		return nil
	}
	if err := emit(custom.Output); err != nil {
		return err
	}
	if custom.StackCompatible && custom.Nodes[custom.Output].Op == CustomInstructionInput && custom.ResultWidth < 32 {
		// The mask can materialize its argument at the deferred-depth limit.
		f.materializeTrapsBefore(f.s.back())
		// A bare input retains its physical i32 bits; normalize the logical result.
		maskTop(custom.ResultWidth)
	}
	if !custom.StackCompatible {
		// Keep the result node (and its register ownership) on the stack while
		// removing the argument snapshots below it. Copying detached storage
		// into a new node leaves regUser pointing at the old result.
		result := f.s.back()
		if result.isDeferred() {
			f.condense(result, regNone)
		}
		for _, arg := range args {
			f.erase(arg)
		}
	}
	f.stats.call("custom")
	return nil
}

// returnCall lowers the bounded direct-tail-call milestone. A validated local
// target whose caller and callee fit the internal register ABI reuses the current
// activation: arguments are staged in the callee's GP/XMM banks, the current
// frame is released, and control jumps (rather than calls) to the callee's
// internal entry. A host import executes through the ordinary bounded host-call
// bridge and immediately returns from the current function; cross-instance imports
// remain explicit backend rejections. The public tail-call feature gate stays disabled.
func (f *zT1Body) returnCall(r *wasm.Reader) error {
	// Tail transfer discards the operand prefix; preserve its traps first.
	f.materializePendingTraps()
	idx, err := r.U32()
	if err != nil {
		return err
	}
	return f.returnCallIndex(idx)
}

func (f *zT1Body) returnCallIndex(idx uint32) error {
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("return_call: unknown function %d", idx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call: target %d result shape differs from caller", idx)
	}
	if f.selfTailLoop && idx == f.traceFuncIdx {
		f.emitSelfTailLoop()
		return nil
	}
	imported := f.importedFunctionCount()
	if int(idx) < imported {
		if custom, ok := f.customInstructions[idx]; ok && (pluginAMD64Lowering(custom) != nil || tailInstructionRecipeEligible(custom)) {
			// Custom bundles have no ordinary Wasm return-carrier conversion.
			// Their registered host shim is native-only, so it is not a fallback.
			if custom.CustomOutput != nil {
				return fmt.Errorf("return_call: custom output cannot cross a function boundary")
			}
			if err := f.emitCustomInstruction(custom, ft); err != nil {
				return err
			}
			// The existing stack-compatible input recipe retains the physical
			// i32 word. Canonicalize its narrow logical result on this new path.
			if pluginAMD64Lowering(custom) == nil && custom.StackCompatible && custom.ResultWidth < 32 && custom.Nodes[custom.Output].Op == CustomInstructionInput {
				f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64((uint64(1) << uint(custom.ResultWidth)) - 1)})
				f.pushBinOp(opAnd, mtI32)
			}
			return f.opReturn()
		}
		if f.importBindings != nil && int(idx) < len(f.importBindings) {
			binding := f.importBindings[idx]
			if binding.Dynamic && sigFitsRegABI(f.ft) && sigFitsRegABI(ft) && sigFitsDirectCrossTailABI(ft) {
				if binding.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
					return fmt.Errorf("return_call: import dispatch index %d overflows displacement", binding.ImportIndex)
				}
				f.stats.call("tail-direct-dispatch")
				f.emitTailDynamicImportJump(ft, binding)
				f.unreachable = true
				return nil
			}
			if binding.CrossInstance {
				if !sigFitsRegABI(f.ft) || !sigFitsRegABI(ft) || !sigFitsDirectCrossTailABI(ft) {
					return fmt.Errorf("return_call: imported target %d requires unsupported cross-instance tail ABI", idx)
				}
				f.stats.call("tail-direct-cross")
				f.emitTailCrossDirectJump(ft, binding)
				f.unreachable = true
				return nil
			}
		}
		var err error
		if f.syncHostCalls || len(ft.Results) != 0 {
			err = f.callHostSync(int(idx), ft)
		} else {
			err = f.callHost(int(idx), ft)
		}
		if err != nil {
			return err
		}
		return f.opReturn()
	}
	callerRegisterABI := sigFitsRegABI(f.ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(f.ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(f.ft))
	targetRegisterABI := sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft))
	if f.opt(optRegABI) && callerRegisterABI && targetRegisterABI {
		f.stats.call("tail-direct")
		if f.tryThreadLocalIntegerTail(ft, int(idx)-imported) {
			return nil
		}
		f.emitTailRegisterJump(ft, func() {
			site := f.a.JmpPlaceholder()
			f.relocs = append(f.relocs, f.newCallReloc(site, int(idx)-imported, true))
		})
		f.unreachable = true
		return nil
	}
	if !f.opt(optRegABI) || !callerRegisterABI || len(ft.Results) == 0 {
		if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
			return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
		}
		f.stats.call("tail-direct-wrapper")
		f.emitTailWrapperJump(ft, int(idx)-imported)
		f.unreachable = true
		return nil
	}
	if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
		return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
	}
	if len(ft.Results) > 2 {
		return fmt.Errorf("return_call: register-ABI caller cannot tail-enter wrapper target %d with %d results", idx, len(ft.Results))
	}
	f.stats.call("tail-direct-register-wrapper")
	f.emitTailRegisterToWrapperJump(ft, func() {
		site := f.a.JmpPlaceholder()
		f.relocs = append(f.relocs, f.newCallReloc(site, int(idx)-imported, false))
	})
	f.unreachable = true
	return nil
}

// emitTailWrapperJump marshals arguments into the fixed basedata tail bank,
// preserves the current wrapper's result destination, releases the current
// frame, and jumps to the target's offset-0 entry. The bank is per instance and
// reused by every step, so wrapper-only recursion remains allocation- and stack-
// bounded. This local same-instance path deliberately does not perform a context
// switch; imported targets remain fail-closed.
func (f *zT1Body) emitTailWrapperJump(ft *wasm.CompType, target int) {
	f.emitTailWrapperJumpVia(ft, func() {
		site := f.a.JmpPlaceholder()
		f.relocs = append(f.relocs, f.newCallReloc(site, target, false))
	})
}

// emitTailCrossDirectJump transfers a direct imported tail to its retained
// producer without using a funcref descriptor or the typed-tail scratch words.
// The link-time binding supplies immutable wrapper/home addresses. Root adapters
// discard their own continuation; nested register-ABI callers receive a fixed
// four-word return record whose local trampoline restores the caller context and
// either up to two integer results or one float result. No frame or record
// accumulates with repeated tails.
// emitTailDynamicImportJump tail-enters the wrapper selected by this instance's
// import dispatch entry. The same path handles retained InstanceExports and host
// thunks: both expose the wrapper ABI, while the target/caller context pointers
// make same-memory rebinding explicit. A nested register-ABI caller receives one
// fixed context/result record, so repeated cross-instance tails do not accumulate
// native frames.
func (f *zT1Body) emitTailDynamicImportJump(ft *wasm.CompType, b ImportBinding) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	// Stage wrapper arguments before loading the dispatch tuple; the staging loop
	// uses RAX as scratch while the tuple must survive until the final jump.
	f.a.Load64(R8, RBX, -offImportDispatchPtr)
	disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
	f.a.Load64(R11, R8, disp+runtime.ImportDispatchHomeLinMemOffset)
	f.a.Load64(R10, R8, disp+runtime.ImportDispatchTargetContextOffset)
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(R11, R10)
	f.a.MovReg64(RDI, R11)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	f.storeTailBankArgs(ft, srcSlot)
	f.a.Load64(R9, R8, disp+runtime.ImportDispatchCodePtrOffset)
	f.a.Load64(R8, R8, disp+runtime.ImportDispatchCallerContextOffset)
	f.a.AluRI(4, R8, -int32(runtime.ImportDispatchCallerTagMask)-1, true) // strip binding tags before using the context

	f.emitTailFrameRelease()

	f.a.Load64(RAX, RSP, 0)
	f.emitAdapterReturnAddr(RDX)
	f.a.Cmp64(RAX, RDX)
	nested := f.a.JccPlaceholder(condNE)
	f.a.Load64(RCX, RSP, 8)

	copyControl := func() {
		f.a.Load64(RAX, RBX, -offTrapReentry)
		f.a.Store64(R11, -offTrapReentry, RAX)
		f.a.Load64(RAX, RBX, -offStackFence)
		f.a.Store64(R11, -offStackFence, RAX)
		f.a.Load64(RAX, RBX, -offTrapCellPtr)
		f.a.Store64(R11, -offTrapCellPtr, RAX)
	}
	copyControl()
	f.a.MovReg64(RSI, R11)
	f.a.AddRsp(16)
	f.a.JmpReg(R9)

	f.a.PatchRel32(nested, f.a.Len())
	// [trampoline, caller linmem, caller context, results..., pad]. Preserves
	// wrapper-entry 16-byte stack alignment; after RET pops trampoline, adding
	// frameBytes-8 reaches the original caller return address.
	resSlots := len(ft.Results)
	if resSlots < 2 {
		resSlots = 2
	}
	csOff := 24 + resSlots*8
	frameBytes := int32((csOff + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
	f.a.SubRsp(frameBytes)
	trampolineSite := f.a.LeaRipPlaceholder(RAX)
	f.a.Store64(RSP, 0, RAX)
	f.a.Store64(RSP, 8, RBX)
	f.a.Store64(RSP, 16, R8)
	f.emitTailTrampolineCalleeSave(int32(csOff))
	f.a.LeaDisp(RCX, RSP, 24)
	copyControl()
	f.a.MovReg64(RSI, R11)
	f.a.JmpReg(R9)

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-8))
	}
	f.a.PatchRel32(trampolineSite, trampoline)
	f.a.Load64(RBX, RSP, 0)
	f.a.Load64(R10, RSP, 8)
	f.copyInstanceContext(RBX, R10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.emitTailTrampolineLoadResults(ft, 16)
	f.emitTailTrampolineCalleeRestore(int32(csOff - 8))
	f.a.AddRsp(frameBytes - 8)
	f.a.Ret()
}

func (f *zT1Body) emitTailTrampolineLoadResults(ft *wasm.CompType, baseDisp int32) {
	gpRegs := [...]Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI}
	gp, fp := 0, 0
	for i, typ := range ft.Results {
		off := baseDisp + int32(i*8)
		if mtOf(typ).isFloat() {
			f.a.FLoadDisp(Reg(fp), RSP, off, mtOf(typ) == mtF64)
			fp++
		} else {
			f.a.Load64(gpRegs[gp], RSP, off)
			gp++
		}
	}
}

func (f *zT1Body) emitTailCrossDirectJump(ft *wasm.CompType, b ImportBinding) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.MovImm64(R11, b.CalleeLinMem)
	f.a.MovReg64(RDI, R11)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	f.storeTailBankArgs(ft, srcSlot)

	f.emitTailFrameRelease()

	f.a.Load64(RAX, RSP, 0)
	f.emitAdapterReturnAddr(RDX)
	f.a.Cmp64(RAX, RDX)
	nested := f.a.JccPlaceholder(condNE)
	f.a.Load64(RCX, RSP, 8)

	copyControl := func() {
		f.a.Load64(RAX, RBX, -offTrapReentry)
		f.a.Store64(R11, -offTrapReentry, RAX)
		f.a.Load64(RAX, RBX, -offStackFence)
		f.a.Store64(R11, -offStackFence, RAX)
		f.a.Load64(RAX, RBX, -offTrapCellPtr)
		f.a.Store64(R11, -offTrapCellPtr, RAX)
	}
	copyControl()
	f.a.MovImm64(RAX, b.CalleeEntry)
	f.a.MovReg64(RSI, R11)
	f.a.AddRsp(16)
	f.a.JmpReg(RAX)

	f.a.PatchRel32(nested, f.a.Len())
	resSlots := len(ft.Results)
	if resSlots < 2 {
		resSlots = 2
	}
	csOff := 16 + resSlots*8
	frameBytes := int32((csOff + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
	f.a.SubRsp(frameBytes)
	trampolineSite := f.a.LeaRipPlaceholder(RAX)
	f.a.Store64(RSP, 0, RAX)
	f.a.Store64(RSP, 8, RBX)
	f.emitTailTrampolineCalleeSave(int32(csOff))
	f.a.LeaDisp(RCX, RSP, 16)
	copyControl()
	f.a.MovImm64(RAX, b.CalleeEntry)
	f.a.MovReg64(RSI, R11)
	f.a.JmpReg(RAX)

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-8))
	}
	f.a.PatchRel32(trampolineSite, trampoline)
	f.a.Load64(RBX, RSP, 0)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.emitTailTrampolineLoadResults(ft, 8)
	f.emitTailTrampolineCalleeRestore(int32(csOff - 8))
	f.a.AddRsp(frameBytes - 8)
	f.a.Ret()
}

func (f *zT1Body) emitTailWrapperJumpVia(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.MovReg64(RDI, RBX)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	dstSlot := 0
	for _, param := range ft.Params {
		n := mtOf(param).stackSlots()
		for slot := 0; slot < n; slot++ {
			f.a.Load64(RAX, RSP, f.spillOff(srcSlot+slot))
			f.a.Store64(RDI, int32((dstSlot+slot)*8), RAX)
		}
		dstSlot += n
		srcSlot += mtOf(param).stackSlots()
	}
	f.a.Load64(RCX, RSP, frResultsOff)
	f.a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
	f.a.MovReg64(RSI, RBX)
	f.emitTailFrameRelease()
	emitJump()
}

// emitTailRegisterToWrapperJump tail-enters a result-bearing wrapper-ABI
// target from a register-ABI caller, which has no results buffer of its own.
// When this function was entered through its own adapter, the adapter's
// record is discarded and the target writes the adapter's results buffer
// directly, keeping repeated tails stack-bounded. Otherwise a fixed record
// [trampoline, result0, result1, pad] receives the wrapper results and the
// trampoline returns them in the register-ABI result registers.
func (f *zT1Body) emitTailRegisterToWrapperJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.MovReg64(RDI, RBX)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	dstSlot := 0
	for _, param := range ft.Params {
		n := mtOf(param).stackSlots()
		for slot := 0; slot < n; slot++ {
			f.a.Load64(RAX, RSP, f.spillOff(srcSlot+slot))
			f.a.Store64(RDI, int32((dstSlot+slot)*8), RAX)
		}
		dstSlot += n
		srcSlot += mtOf(param).stackSlots()
	}
	f.a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
	f.a.MovReg64(RSI, RBX)
	f.emitTailFrameRelease()

	if f.adapterReturnOff != 0 || (f.sharedTailAdapterReturn && sharedTailAdapterShape(f.ft) >= 0) {
		// [RSP] is our return address; [RSP+8] is the results buffer the adapter
		// pushed before calling the internal entry.
		f.a.Load64(RAX, RSP, 0)
		f.emitAdapterReturnAddr(R8)
		f.a.Cmp64(RAX, R8)
		nested := f.a.JccPlaceholder(condNE)
		f.a.Load64(RCX, RSP, 8)
		f.a.AddRsp(16)
		emitJump()
		f.a.PatchRel32(nested, f.a.Len())
	}
	// RSP is congruent to 8 mod 16 here, as at any function entry; a 32-byte
	// record keeps the wrapper entry's alignment identical to a call.
	f.a.SubRsp(32)
	trampolineSite := f.a.LeaRipPlaceholder(RAX)
	f.a.Store64(RSP, 0, RAX)
	f.a.LeaDisp(RCX, RSP, 8)
	emitJump()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), 24)
	}
	f.a.PatchRel32(trampolineSite, trampoline)
	// The wrapper's RET popped the trampoline slot: results are at [RSP].
	f.deriveModuleGlobals()
	f.refreshCachedMemoryBoundAfterExternalCall()
	gp, fp := 0, 0
	for i, t := range ft.Results {
		if isFloatValType(t) {
			f.a.FLoadDisp(Reg(fp), RSP, int32(i*8), wasm.EqualValType(t, wasm.F64))
			fp++
		} else {
			f.a.Load64([]Reg{RAX, RDX}[gp], RSP, int32(i*8))
			gp++
		}
	}
	f.a.AddRsp(24)
	f.a.Ret()
}

type tailDeferredArg struct {
	target Reg
	root   *elem
	float  bool
}

// loadCallLocalInt selects the local's exact width so packed adjacent i32 homes
// cannot leak into an argument's upper half.
func (f *zT1Body) loadCallLocalInt(dst Reg, st storage) {
	f.loadFrameInt(dst, f.localAddr(st.index()), st.typ)
}

// emitTailFrameRelease discards this function's exception handlers and
// releases its native frame before a tail transfer. Every tail path must use
// it: a handler record left installed would route a later exception from the
// tail target into this already-released frame.
func (f *zT1Body) emitTailFrameRelease() {
	f.discardEHHandlersForTail()
	f.emitCalleeRestoreEpilogue()
	frameSite := f.a.Len() + 3
	f.a.AddRsp(0)
	f.sc.tailFrameSites = append(f.sc.tailFrameSites, frameSite)
}

// discardEHHandlersForTail removes every handler owned by the current function.
// The outermost live record always occupies slot zero and retains the handler that
// was active at function entry. True tail transfer discards the current frame, so
// its dynamic try scopes must not catch exceptions from the tail target.
func (f *zT1Body) discardEHHandlersForTail() {
	if f.ehTryDepth != 0 {
		f.a.Load64(RBP, RSP, f.ehRecordOff(0)+ehPrevOff)
	}
}

func registerCallArgNeedsCapture(root *elem) bool {
	return root.isDeferred() || (root.isValue() && (root.st.kind == stReg || root.st.kind == stLocalReg || root.st.kind == stGlobReg || root.st.kind == stMemRef || root.st.kind == stSlot))
}

// materializeCallExpressions finishes calculations before recording argument
// locations. Fixed-register instructions may spill RCX/RAX/RDX even when those
// registers are pinned. Recording a move before a later shift or divide would
// retain the displaced argument's stale register instead of its new spill slot.
// Include the operand prefix: flushBelow must not evaluate such an instruction
// after the call's argument move list has been frozen.
func (f *zT1Body) materializeCallExpressions(roots []*elem) {
	for _, root := range roots {
		if root.isDeferred() || root.isValue() && root.st.kind == stMemRef {
			f.materializeByType(root)
		}
	}
}

// emitTailRegisterJump stages a register-ABI callee's arguments without
// preserving any caller locals or operand values: a tail call has no continuation.
// It then releases the current frame and emits the supplied direct/indirect jump.
func (f *zT1Body) emitTailRegisterJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	f.storePinnedGlobals(false)

	var roots [16]*elem // sigFitsRegABI caps params at 8 GP + 8 FP
	cur := f.s.back()
	for i := p - 1; i >= 0; i-- {
		roots[i] = cur
		if i > 0 {
			cur = f.s.prev(f.s.baseOfValentBlock(cur))
		}
	}

	f.materializeCallExpressions(roots[:p])

	var gpMoves [8]regMove
	var fpMoves [8]regMove
	var deferred [16]tailDeferredArg
	gpN, fpN, deferredN := 0, 0, 0
	gp, fp := 0, 0
	for i, typ := range ft.Params {
		mt := mtOf(typ)
		root := roots[i]
		resident := registerCallArgNeedsCapture(root)
		if mt.isFloat() {
			target := fpArgRegs[fp]
			if resident {
				src := f.materializeF(root)
				f.fpinned = f.fpinned.add(src)
				fpMoves[fpN] = regMove{dst: target, src: src}
				fpN++
			} else {
				deferred[deferredN] = tailDeferredArg{target: target, root: root, float: true}
				deferredN++
			}
			fp++
			continue
		}
		target := intArgRegs[gp]
		if resident {
			src := f.materialize(root)
			f.pinned = f.pinned.add(src)
			gpMoves[gpN] = regMove{dst: target, src: src}
			gpN++
		} else {
			deferred[deferredN] = tailDeferredArg{target: target, root: root}
			deferredN++
		}
		gp++
	}

	for _, move := range gpMoves[:gpN] {
		f.pinned = f.pinned.remove(move.src)
	}
	var checkGPMoves func()
	if regallocCheckEnabled {
		checkGPMoves = f.checkBeginRegMoves(gpMoves[:gpN], false)
		defer checkGPMoves()
	}
	resolveRegMovesWindow(gpMoves[:gpN], func(dst, src Reg) { f.a.MovReg64(dst, src) }, func(x, y Reg) { f.a.Xchg64(x, y) })
	if regallocCheckEnabled {
		checkGPMoves()
	}
	for _, move := range fpMoves[:fpN] {
		f.fpinned = f.fpinned.remove(move.src)
	}
	fpSwapSlot := -1
	var checkFPMoves func()
	if regallocCheckEnabled {
		checkFPMoves = f.checkBeginRegMoves(fpMoves[:fpN], true)
		defer checkFPMoves()
	}
	resolveRegMovesWindow(fpMoves[:fpN],
		func(dst, src Reg) { f.a.FMov(dst, src, true) },
		func(x, y Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.a.FStoreDisp(RSP, off, x, true)
			f.a.FMov(x, y, true)
			f.a.FLoadDisp(y, RSP, off, true)
		})
	if regallocCheckEnabled {
		checkFPMoves()
	}
	// Register moves establish the integer ABI homes. Deferred float literals
	// can still need a GPR when literal-pool loads are disabled; their scratch
	// allocation must not reuse an already staged argument (including RDI).
	argumentPins := f.pinned
	for _, target := range intArgRegs[:gp] {
		f.pinned = f.pinned.add(target)
	}
	for _, arg := range deferred[:deferredN] {
		if arg.float {
			switch arg.root.st.kind {
			case stConst:
				f.loadFConst(arg.target, arg.root.st)
			case stSlot:
				f.a.FLoadDisp(arg.target, RSP, f.spillOff(arg.root.st.slotIndex()), arg.root.st.typ == mtF64)
			case stLocalRef:
				f.loadFrameFloat(arg.target, f.localAddr(arg.root.st.index()), arg.root.st.typ == mtF64)
			}
			continue
		}
		switch arg.root.st.kind {
		case stConst:
			f.loadConst(arg.target, arg.root.st)
		case stSlot:
			f.a.Load64(arg.target, RSP, f.spillOff(arg.root.st.slotIndex()))
		case stLocalRef:
			f.loadCallLocalInt(arg.target, arg.root.st)
		}
	}

	f.pinned = argumentPins
	f.invalidateGlobalsCache()
	f.invalidateBoundsCert()
	f.emitTailFrameRelease()
	emitJump()
}

// callHost lowers a call to a VOID imported (host) function. Native wasm code
// cannot call back into Go without cgo, so the call is LOGGED to an in-memory
// buffer (at [linMem-offCustomCtx]) and replayed on the Go stack after the wasm
// function returns. Fire-and-forget: no result. Returning imports take the
// synchronous re-entry path instead (callHostSync). The caller (emitCall) routes
// by result arity, so ft here always has zero results.
func (f *zT1Body) callHost(importIdx int, ft *wasm.CompType) error {
	f.invalidateGCResolvedObject()
	f.stats.call(callKindHost)
	p := len(ft.Params)
	f.flush()
	d := f.depth()
	if p > 0 {
		first := f.s.back()
		for i := 1; i < p; i++ {
			first = f.s.prev(first)
		}
		f.a.Load32(RAX, RSP, f.spillOff(first.st.slotIndex()))
	} else {
		f.a.XorSelf32(RAX)
	}
	// Scratch entirely in RAX/RCX/RDX/R8: a host call clobbers no wasm register
	// state, so pinned locals (which may live in RDI/RSI) stay untouched.
	f.a.Load64(R8, RBX, -offCustomCtx) // R8 = host-call log
	f.a.Load32(RCX, R8, 0)             // count
	f.a.LeaScaled(RDX, R8, RCX, 3, 8)  // entry = log + count*8 + 8
	f.a.StoreImm32Mem(RDX, 0, int32(importIdx))
	f.a.Store32(RDX, 4, RAX)
	f.unitAdjust(RCX, false, true) // count++
	f.a.Store32(R8, 0, RCX)
	f.setDepth(d - p)
	return nil
}

// moduleUsesSyncHostCalls reports whether the module has any returning host
// import (a function import with results, not bound cross-instance). Such a
// module routes ALL host calls through the synchronous control frame, so the
// async host-call log and the control frame never both occupy offCustomCtx.
func moduleUsesSyncHostCalls(m *wasm.Module, bindings []ImportBinding) bool {
	imported := m.ImportedFuncCount()
	for i := 0; i < imported; i++ {
		if bindings != nil && i < len(bindings) && bindings[i].CrossInstance {
			continue
		}
		if ft, ok := m.FuncSignature(uint32(i)); ok && (len(ft.Results) != 0 || funcTypeUsesV128(ft)) {
			return true
		}
	}
	return false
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

func (f *zT1Body) gcFramePrefixRoots(roots []*elem, n int) []bool {
	if n <= 0 {
		return nil
	}
	flags := f.tmpGCRoots2[:0]
	for _, root := range roots[:n] {
		flags = append(flags, root.isValue() && root.st.hasGCRoot())
	}
	f.tmpGCRoots2 = flags
	return flags
}

// callHostSync lowers a call to a RETURNING imported (host) function via the
// synchronous re-entry protocol (see src/core/runtime/hostcall_amd64.go). The p
// params are marshaled into the off-heap control frame (at [linMem-offCustomCtx]);
// `call [ctrl+hcTrampoline]` runs the shared hostCallStub, which saves the wasm
// register state and unwinds to Go; Go runs the host function, writes the
// results, and resumes here; the rN results are read out of the control frame
// onto the operand stack.
//
// hostCallStub saves and resumeNative restores the callee-saved registers
// (RBX/RBP/R12..R15), but the extended local-pin pool also uses caller-saved
// R9..R11. Pinned locals are therefore homed before the transition and, under
// the old non-STACK_REG model, restored after it. Value-pinned and module-pinned
// globals are also synced around the call: the host may read or write the
// instance's globals through their cells.
func (f *zT1Body) callHostSync(importIdx int, ft *wasm.CompType) error {
	f.invalidateGCResolvedObject()
	f.stats.call(callKindHostSync)
	if buildfeatures.Threads != 0 && uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 {
		f.atomicHelperUses |= shared.AtomicHelperBridgeUses(uint32(importIdx)&^shared.AtomicWaitDispatchBit, ft.Params)
	}
	// Blocking waits use the complete host frame and GC callsite maps. Other
	// atomic helpers retain the compact internal transition.
	atomicWait := uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 &&
		(uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait32 || uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait64)
	internalGC := uint32(importIdx)&gcStructDispatchBit != 0 || uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 && !atomicWait
	nativeStructType := f.nativeStructAllocType
	nativeStructDead := f.nativeStructAllocDead
	nativeStructVirtual := f.nativeStructAllocVirtual
	nativeArray := f.nativeArrayAlloc
	v6StructType := f.v6StructType
	v6StructField := f.v6StructField
	v6ArrayType := f.v6ArrayType
	f.nativeStructAllocType = 0
	f.nativeStructAllocDead = false
	f.nativeStructAllocVirtual = false
	f.nativeStructDirectUsed = false
	f.nativeArrayAlloc = gcArrayAllocStubSite{}
	f.v6StructType = 0
	f.v6StructField = 0
	f.v6ArrayType = 0
	p, rN := len(ft.Params), len(ft.Results)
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
	}
	paramSlots := funcTypeSlots(ft.Params)
	resultSlots := funcTypeSlots(ft.Results)
	internalGCHelper := uint32(importIdx)&gcStructDispatchBit != 0
	slotLimit := maxSyncHostSlots
	if internalGCHelper {
		slotLimit = f.syncHostSlots
	}
	wide := internalGCHelper && (paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots)
	// The shared native allocation stubs publish their fast-path result in the
	// inline frame. Keep them for small helpers in a wide-capacity module, but a
	// call that actually uses the extension must take the checked Go helper path.
	if wide {
		nativeStructType = 0
		nativeArray = gcArrayAllocStubSite{}
	}
	if paramSlots > slotLimit || resultSlots > slotLimit {
		return fmt.Errorf("host import %d uses %d param slot(s), %d result slot(s); synchronous host frame supports at most %d slots in each direction", importIdx, paramSlots, resultSlots, slotLimit)
	}

	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.tmpTypes[:0]
	slotOf := f.tmpStackSlots[:0]
	slotTop := 0
	for _, root := range roots {
		typ := root.st.typ
		if root.isDeferred() && root.valueType() != mtNone {
			typ = root.valueType()
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.tmpTypes = types
	f.tmpStackSlots = slotOf
	// Dynamic wait mismatch can use any declared shared memory. Notify keeps
	// its existing compact admission; other notify forms are already native
	// after marshaling through notifyEmptyShortcut.
	atomicFast := d >= p && (atomicWait && (p == 4 || p == 5) ||
		f.threadedMemory0 && !f.memoryAddr64(0) && notifyFast && p == 3)
	atomicIndex, atomicOffset := uint32(0), uint64(0)
	if atomicFast {
		offsetSlot := d - 1
		if atomicWait && p == 5 {
			index := roots[d-1].st
			atomicFast = index.kind == stConst && uint64(index.cval) <= 0xffffffff
			atomicIndex = uint32(index.cval)
			offsetSlot--
		}
		offset := roots[offsetSlot].st
		atomicOffset = uint64(offset.cval)
		atomicFast = atomicFast && offset.kind == stConst && f.memoryShared(atomicIndex) &&
			(atomicWait || atomicOffset <= 0xffffffff)
	}
	growFast := uint32(importIdx) == shared.AtomicWaitDispatchBit|shared.AtomicHelperMemoryGrow &&
		(p == 1 || p == 2) && roots[d-p].st.kind != stConst
	growIndex := uint32(0)
	if growFast && p == 2 {
		index := roots[d-1].st
		growFast = index.kind == stConst
		growIndex = uint32(index.cval)
	}
	belowTypes := f.tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)

	f.flush() // operands to canonical slot-width slots
	if buildfeatures.GC != 0 && nativeStructType != 0 && nativeGCStructDirectSlotsEnabled && !nativeStructVirtual {
		if localStates, ok := f.snapshotLocalStates(); ok {
			f.nativeStructDirectUsed = true
			return f.callNativeStructDirectSlots(importIdx, ft, nativeStructType-1, nativeStructDead, paramSlots, resultSlots, slotOf, d, p, belowTypes, belowGCRoots, localStates)
		}
	}
	f.storePinnedGlobals(false) // coherence/preservation for value-pinned caller-saved globals
	if !internalGC {
		// Arbitrary host code may read or mutate module-global cells. Internal GC
		// helpers cannot; their module-pinned registers are callee-saved across the
		// parked transition, so avoid a redundant cell round trip at every GC op.
		f.storeModuleGlobals(RAX)
	}

	atomicDone := -1
	if buildfeatures.Threads != 0 && (atomicFast || growFast) {
		f.materializeGCFrameRootLocalsForCall(importIdx)
		f.spillAllLocalsForCall()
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

	// Marshal params into the control frame as wrapper-ABI slots. A v128 occupies
	// two adjacent little-endian uint64 slots, exactly like Invoke and cross-
	// instance wrapper calls.
	f.a.Load64(R8, RBX, -offCustomCtx) // R8 = control frame
	argsOffset, resultsOffset := int32(hcArgs), int32(hcResults)
	if wide {
		f.a.LeaDisp(R8, R8, hcWideBase)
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
			f.mov128LoadDisp(x, RSP, f.spillOff(argSlot))
			f.mov128StoreDisp(R8, argsOffset+int32(ctrlSlot)*8, x)
			f.releaseF(x)
		} else if mt.is64() {
			f.a.Load64(RAX, RSP, f.spillOff(argSlot))
			f.a.Store64(R8, argsOffset+int32(ctrlSlot)*8, RAX)
		} else {
			f.a.Load32(RAX, RSP, f.spillOff(argSlot)) // zero-extends into RAX
			f.a.Store64(R8, argsOffset+int32(ctrlSlot)*8, RAX)
		}
		argSlot += mt.stackSlots()
		ctrlSlot += mt.stackSlots()
	}
	// The parked-Go transition restores callee-saved GPRs, but System V XMM
	// registers are caller-saved. Exact GC frame-root publication also requires
	// lazy-zero reference locals to have concrete frame slots before RSP is
	// published. Then store every dirty pinned local and mark it for lazy reload.
	if !atomicFast && !growFast {
		f.materializeGCFrameRootLocalsForCall(importIdx)
		f.spillAllLocalsForCall()
	}
	nativeAllocDone := -1
	if buildfeatures.GC != 0 && f.gcV6ABI && internalGCHelper && !wide {
		helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
		switch helperID {
		case gcStructAllocOne:
			if v6StructType != 0 {
				nativeAllocDone = f.v6StructAllocShortcut(v6StructType - 1)
			}
		case gcStructAllocDefault:
			if v6StructType != 0 {
				nativeAllocDone = f.v6StructAllocDefaultShortcut(v6StructType - 1)
			}
		case gcArrayAllocDefault:
			if v6ArrayType != 0 {
				nativeAllocDone = f.v6ArrayAllocDefaultShortcut(v6ArrayType - 1)
			}
		case gcArrayAllocUniform:
			if v6ArrayType != 0 {
				nativeAllocDone = f.v6ArrayAllocUniformShortcut(v6ArrayType - 1)
			}
		case gcStructSet:
			if v6StructType != 0 {
				nativeAllocDone = f.v6StructSetShortcut(v6StructType-1, v6StructField)
			}
		case gcArraySet:
			if v6ArrayType != 0 {
				nativeAllocDone = f.v6ArraySetShortcut(v6ArrayType - 1)
			}
		}
	} else if buildfeatures.GC != 0 && nativeStructType != 0 {
		typeIndex := nativeStructType - 1
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if nativeGCStructInlineEnabled && !nativeStructVirtual {
			f.emitNativeStructAllocStub(typeIndex, nativeStructDead, true)
		} else {
			site := f.a.CallRel32()
			f.sc.gcStructAllocStubSites = append(f.sc.gcStructAllocStubSites, gcStructAllocStubSite{typeIndex: typeIndex, dead: nativeStructDead, site: site})
		}
		f.stats.call("gcnative")
		nativeAllocDone = f.a.JccPlaceholder(condNE) // stub returns ZF=0 on success
	} else if buildfeatures.GC != 0 && nativeArray.mode != gcArrayNativeNone {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.CallRel32()
		nativeArray.site = site
		f.sc.gcArrayAllocStubSites = append(f.sc.gcArrayAllocStubSites, nativeArray)
		f.stats.call("gcnativearray")
		nativeAllocDone = f.a.JccPlaceholder(condNE)
	}
	if buildfeatures.GC != 0 && !f.gcV6ABI && gcSharedStubsEnabled && uint32(importIdx) == gcStructDispatchBit|gcArrayLen {
		nativeAllocDone = f.arrayLenShortcut()
	}
	if wide {
		f.a.Load64(R8, RBX, -offCustomCtx)
	}
	f.a.StoreImm32Mem(R8, hcImportIdx, int32(importIdx))
	// hcNArgs packs param slots (low 16) and result slots (high 16) so the Go
	// re-entry loop copies back only the real result count. Both fit uint16.
	f.a.StoreImm32Mem(R8, hcNArgs, int32(paramSlots|resultSlots<<16))

	notifyDone := -1
	if notifyFast && !atomicFast {
		notifyDone = f.notifyEmptyShortcut(notifyIndex)
	}
	// Park at the host call. Like the wrapper path, no post-call trap check: a
	// trap unwinds the whole native tree in one jump (it never returns here).
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	if internalGC {
		f.storeModuleGlobals(RAX)
	}
	f.a.CallMem(R8, hcTrampoline)
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(uint32(len(f.a.B)), 0, rootOffsets)
	}
	if f.gcV6ABI {
		f.emitV6LoadPinnedRegs(RAX)
	}
	if notifyDone >= 0 {
		f.a.PatchRel32(notifyDone, f.a.Len())
	}
	if nativeAllocDone >= 0 {
		f.a.PatchRel32(nativeAllocDone, f.a.Len())
	}
	if atomicDone >= 0 {
		f.a.PatchRel32(atomicDone, f.a.Len())
	}
	f.reloadAllLocalsForCall() // old model: restore caller-saved and callee-saved local pins

	if !internalGC {
		f.deriveModuleGlobals() // arbitrary host code may have written global cells
	}
	f.derivePinnedGlobals()
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)

	// Read results out of the control frame onto the operand stack, honoring
	// slot-width result layout for v128 and mixed scalar/vector signatures.
	f.a.Load64(R8, RBX, -offCustomCtx) // reload ctrl (clobbered by the round trip)
	if wide {
		f.a.LeaDisp(R8, R8, hcWideBase)
	}
	// Stream large tuples to canonical slots rather than exhausting the result
	// registers or overwriting the control-frame base during allocation.
	if rN > 2 {
		finalTypes := append([]machineType(nil), belowTypes...)
		finalRoots := append([]bool(nil), belowGCRoots...)
		slot := slotsOfTypes(belowTypes)
		ctrlSlot := 0
		for _, typ := range ft.Results {
			mt := mtOf(typ)
			if mt.isV128() {
				reg := f.allocFReg(0)
				f.mov128LoadDisp(reg, R8, resultsOffset+int32(ctrlSlot)*8)
				f.mov128StoreDisp(RSP, f.spillOff(slot), reg)
				f.releaseF(reg)
			} else {
				f.a.Load64(RAX, R8, resultsOffset+int32(ctrlSlot)*8)
				if mt.is64() {
					f.a.Store64(RSP, f.spillOff(slot), RAX)
				} else {
					f.a.Store32(RSP, f.spillOff(slot), RAX)
				}
			}
			slot += mt.stackSlots()
			ctrlSlot += mt.stackSlots()
			finalTypes = append(finalTypes, mt)
			finalRoots = append(finalRoots, gcFrameRefType(f.m, typ))
		}
		f.setDepthTypesWithGCRoots(finalTypes, finalRoots)
		f.refreshCachedMemoryBoundAfterExternalCall()
		return nil
	}
	ctrlWasPinned := f.pinned.has(R8)
	f.pinned = f.pinned.add(R8)
	res := f.tmpRegs[:0]
	if cap(res) < rN {
		res = make([]Reg, 0, rN)
	}
	res = res[:rN]
	f.tmpRegs = res
	resTypes := f.tmpTypes[:0]
	if cap(resTypes) < rN {
		resTypes = make([]machineType, 0, rN)
	}
	resTypes = resTypes[:rN]
	f.tmpTypes = resTypes
	ctrlSlot = 0
	for j := 0; j < rN; j++ {
		rt := mtOf(ft.Results[j])
		resTypes[j] = rt
		switch {
		case rt.isV128():
			res[j] = f.allocFReg(0)
			f.mov128LoadDisp(res[j], R8, resultsOffset+int32(ctrlSlot)*8)
			f.fpinned = f.fpinned.add(res[j]) // keep across the remaining loads
		case rt.isFloat():
			tmp := f.allocReg(0)
			f.a.Load64(tmp, R8, resultsOffset+int32(ctrlSlot)*8)
			res[j] = f.allocFReg(0)
			f.a.MovGprToXmm(res[j], tmp, true)
			f.release(tmp)
			f.fpinned = f.fpinned.add(res[j])
		default:
			res[j] = f.allocReg(0)
			f.a.Load64(res[j], R8, resultsOffset+int32(ctrlSlot)*8)
			f.pinned = f.pinned.add(res[j]) // keep across the remaining loads
		}
		ctrlSlot += rt.stackSlots()
	}
	if !ctrlWasPinned {
		f.pinned = f.pinned.remove(R8)
	}
	for j := 0; j < rN; j++ {
		var value *elem
		switch rt := resTypes[j]; {
		case rt.isV128():
			f.fpinned = f.fpinned.remove(res[j])
			value = f.pushVReg(res[j])
		case rt.isFloat():
			f.fpinned = f.fpinned.remove(res[j])
			value = f.pushFReg(res[j], rt)
		default:
			f.pinned = f.pinned.remove(res[j])
			value = f.pushReg(res[j], rt)
		}
		f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[j]))
	}
	// Arbitrary host code can synchronously re-enter this instance and grow its
	// memory. Reload after reconstructing the operand stack so the continuation
	// cannot retain the parked activation's pre-call size.
	f.refreshCachedMemoryBoundAfterExternalCall()
	return nil
}

// callNativeStructDirectSlots keeps the ordinary allocation path entirely in
// generated code. Constructor fields stay in canonical operand slots until the
// native reservation succeeds or the cold Go-helper fallback marshals them.
func (f *zT1Body) callNativeStructDirectSlots(importIdx int, ft *wasm.CompType, typeIndex uint32, dead bool, paramSlots, resultSlots int, slotOf []uint32, depth, paramCount int, belowTypes []machineType, belowGCRoots []bool, localStates localStateSnapshot) error {
	if len(ft.Results) != 1 || paramCount == 0 {
		return fmt.Errorf("native struct helper has %d parameter(s), %d result(s)", paramCount, len(ft.Results))
	}
	argSlot := int(slotOf[depth-paramCount])
	resultSlot := argSlot
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.emitNativeStructAllocSlots(typeIndex, dead, argSlot, resultSlot)
	f.stats.call("gcnative")
	nativeDone := f.a.JccPlaceholder(condNE)

	// The native reservation failed. Publish the state that the parked Go
	// helper may inspect, then use the existing synchronous control frame.
	f.storePinnedGlobals(false)
	f.a.Load64(R8, RBX, -offCustomCtx)
	argSlotCursor, ctrlSlot := argSlot, 0
	for i := 0; i < paramCount; i++ {
		mt := mtOf(ft.Params[i])
		if mt.isV128() {
			x := f.allocFReg(0)
			f.mov128LoadDisp(x, RSP, f.spillOff(argSlotCursor))
			f.mov128StoreDisp(R8, hcArgs+int32(ctrlSlot)*8, x)
			f.releaseF(x)
		} else if mt.is64() {
			f.a.Load64(RAX, RSP, f.spillOff(argSlotCursor))
			f.a.Store64(R8, hcArgs+int32(ctrlSlot)*8, RAX)
		} else {
			f.a.Load32(RAX, RSP, f.spillOff(argSlotCursor))
			f.a.Store64(R8, hcArgs+int32(ctrlSlot)*8, RAX)
		}
		argSlotCursor += mt.stackSlots()
		ctrlSlot += mt.stackSlots()
	}
	f.materializeGCFrameRootLocalsForCall(importIdx)
	f.spillAllLocalsForCall()
	f.a.StoreImm32Mem(R8, hcImportIdx, int32(importIdx))
	f.a.StoreImm32Mem(R8, hcNArgs, int32(paramSlots|resultSlots<<16))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.storeModuleGlobals(RAX)
	f.a.CallMem(R8, hcTrampoline)
	f.a.Load64(R8, RBX, -offCustomCtx)
	f.a.Load64(RAX, R8, hcResults)
	f.a.Store64(RSP, f.spillOff(resultSlot), RAX)

	// The success path retained these registers. Restore the same physical
	// state after the rare helper call so both branches share one compiler state.
	f.derivePinnedGlobals()
	for _, local := range f.pinnedLocals {
		switch localStates[local] {
		case lsReg, lsStackReg:
			f.loadLocalReg(local, f.locals[local].reg, f.locals[local].isFloat)
		}
	}
	f.restoreLocalStates(localStates)
	f.a.PatchRel32(nativeDone, f.a.Len())

	finalTypes := f.tmpTypes[:0]
	finalTypes = append(finalTypes, belowTypes...)
	finalTypes = append(finalTypes, mtOf(ft.Results[0]))
	f.tmpTypes = finalTypes
	finalRoots := f.tmpGCRoots[:0]
	finalRoots = append(finalRoots, belowGCRoots...)
	finalRoots = append(finalRoots, gcFrameRefType(f.m, ft.Results[0]))
	f.tmpGCRoots = finalRoots
	f.setDepthTypesWithGCRoots(finalTypes, finalRoots)
	return nil
}

// HostIndirectThunk returns standalone machine code that logs a deferred host
// event for importIdx and returns. It is entered with the wrapper ABI (RSI =
// linMem, RDI = args buffer), appends (importIdx, first-arg-i32) to the host-call
// log at [linMem-offCustomCtx] exactly like callHost, and returns void, so the
// normal post-invoke replay delivers the event. Emitted per host funcref into
// a per-instance mapping; the same code is instance-independent (it reads the log
// pointer from RSI at run time).
func HostIndirectThunk(importIdx uint32) []byte {
	a := &amd64.Asm{}
	a.Load32(RAX, RDI, 0)            // RAX = first arg (i32; a harmless slot read for 0-param funcs)
	a.Load64(R8, RSI, -offCustomCtx) // R8 = host-call log (RSI = linMem in the wrapper ABI)
	a.Load32(RCX, R8, 0)             // count
	a.AluRI(cmpDigit, RCX, runtime.HostCallLogEntries, false)
	full := a.JccPlaceholder(condAE)
	a.LeaScaled(RDX, R8, RCX, 3, 8) // entry = log + count*8 + 8
	a.StoreImm32Mem(RDX, 0, int32(importIdx))
	a.Store32(RDX, 4, RAX)    // arg
	a.AluRI(0, RCX, 1, false) // count++
	a.Store32(R8, 0, RCX)
	a.Ret()
	a.PatchRel32(full, a.Len())
	a.Load64(R8, RSI, -offTrapCellPtr)
	a.StoreImm32Mem(R8, 0, int32(runtime.TrapHostEventOverflow))
	a.Load64(RSP, RSI, -offTrapStackReentry)
	a.Ret()
	return a.B
}

// HostIndirectSyncThunk returns standalone machine code for a sync-mode host
// import reached through call_indirect. It is entered with the wrapper ABI
// (RDI=args, RCX=results, RSI=home linMem). Unlike HostIndirectThunk, it must not
// touch the async host log at offCustomCtx; sync-mode instances store the
// host-call control frame there. The thunk marshals raw uint64 wrapper slots into
// the control frame, parks via hostCallStub, then copies result slots back into
// the wrapper results buffer before returning to the wasm caller.
func HostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, true)
}

// HostIndirectOwnedSyncThunk emits an explicitly owned host-funcref thunk. It
// uses the active caller's control frame rather than the descriptor's home frame,
// allowing the retained thunk to park through whichever same-store instance
// invoked the public token. The Runtime/store dispatcher resolves importIdx to
// the exact HostFuncRef owner.
func HostIndirectOwnedSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, false)
}

func hostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int, useHome bool) []byte {
	a := &amd64.Asm{}
	// The host-call round trip preserves only callee-saved registers recorded by
	// hostCallStub. Save the caller's RBX (active linMem) and the wrapper result
	// pointer across the park/resume. Ordinary per-instance imports switch RBX to
	// their home context; explicitly owned imports keep the active caller context.
	a.Push(RBX)
	a.Push(RCX)
	if useHome {
		a.MovReg64(RBX, RSI)
	}
	a.Load64(R8, RBX, -offCustomCtx) // R8 = sync host-call control frame
	wide := paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots
	argBase := R8
	argOffset := int32(hcArgs)
	if wide {
		argBase = R9
		argOffset = 0
		a.MovReg64(R9, R8)
		a.LeaDisp(R9, R9, hcWideBase+hcWideArgs)
	}
	for i := 0; i < paramSlots; i++ {
		a.Load64(RAX, RDI, int32(i*8))
		a.Store64(argBase, argOffset+int32(i*8), RAX)
	}
	a.StoreImm32Mem(R8, hcImportIdx, int32(importIdx))
	a.StoreImm32Mem(R8, hcNArgs, int32(paramSlots|resultSlots<<16)) // low16 params, high16 results
	a.CallMem(R8, hcTrampoline)

	// resumeNative returns here with RSP pointing at the saved RCX, and with RBX
	// restored to the context saved by hostCallStub. Reload the control frame
	// (caller-saved registers were clobbered), restore the result pointer, copy
	// result slots, then restore the caller's original RBX and return.
	a.Load64(R8, RBX, -offCustomCtx)
	a.Pop(RCX)
	resultBase := R8
	resultOffset := int32(hcResults)
	if wide {
		resultBase = R9
		resultOffset = 0
		a.Load32(R9, R8, hcWideBase+4)
		a.LeaScaled(R9, R8, R9, 3, hcWideBase+hcWideArgs)
	}
	for i := 0; i < resultSlots; i++ {
		a.Load64(RAX, resultBase, resultOffset+int32(i*8))
		a.Store64(RCX, int32(i*8), RAX)
	}
	// Descriptor-driven proper tails to Runtime-owned GC host thunks retain the
	// caller's return address and therefore consume integer results through the
	// register ABI. Keep the wrapper result stores above and additionally publish
	// the first two slots in RAX/RDX; ordinary wrapper callers ignore them.
	if resultSlots > 0 {
		a.Load64(RAX, resultBase, resultOffset)
	}
	if resultSlots > 1 {
		a.Load64(RDX, resultBase, resultOffset+8)
	}
	a.Pop(RBX)
	a.Ret()
	return a.B
}

// Basedata scratch offsets (negative from the linMem base), matching the runtime
// and backend/railshot/amd64: a scratch cell to carry the indirect code pointer across the
// flush, and the indirect-call table descriptor pointer.
const (
	offTrapReentry = 24 // handler-jump re-entry SP (set per native entry)
	offCustomCtx   = 40 // host-call log pointer / sync host-call control frame
	offSpillRegion = 48 // 8B scratch
	offStackFence  = 72 // low stack bound for the fence check
	offTablePtr    = 80 // table descriptor pointer
	// offTrapCellPtr (== abi.TrapCellPtrOffset) is defined in memory.go.
)

// Control-frame field offsets for the synchronous host-call protocol. A
// returning host import needs no async log, so it reuses the customCtx slot
// (offCustomCtx) for its control frame. These MUST match
// src/core/runtime/hostcall_amd64.go (hcSavedRSP..hcResults, maxHostArity=64).
const (
	hcTrampoline           = 56  // u64: hostCallStub address (published per-instance by CallWithHost)
	hcImportIdx            = 64  // u32: native -> Go
	hcNArgs                = 68  // u32: low 16 bits = param slots, high 16 bits = result slots
	hcArgs                 = 72  // [64]u64: native -> Go
	hcResults              = 584 // [64]u64: Go -> native (== hcArgs + 64*8)
	hcWideBase             = hcResults + maxSyncHostSlots*8
	hcWideArgs       int32 = 8  // extension magic/capacity header
	maxSyncHostSlots       = 64 // must match runtime.MaxHostArity / maxHostArity
)

var instanceContextOffsets = [...]int32{
	offCustomCtx,
	offTablePtr,
	offFuncRefDescPtr,
	offPassiveElemPtr,
	offGlobalsPtr,
	offPassiveDataPtr,
	offTableDirPtr,
	offMemoryDirPtr,
	offImportDispatchPtr,
}

func (f *zT1Body) copyInstanceContext(dst, src Reg) {
	for i, off := range instanceContextOffsets {
		f.a.Load64(RAX, src, int32(i*8))
		f.a.Store64(dst, -off, RAX)
	}
	// Exception tag identities follow the callee instance, not shared Memory.
	// This cell is immediately outside the wrapper tail bank so context and all
	// staged arguments remain valid together during wrapper entry.
	f.a.Load64(RAX, src, runtime.InstanceContextEHTagDirOffset)
	f.a.Store64(dst, -int32(abi.EHTagDirPtrOffset), RAX)
	f.a.Load64(RAX, src, runtime.InstanceContextGCNativeViewOffset)
	f.a.Store64(dst, -int32(abi.GCNativeViewPtrOffset), RAX)
}

func (f *zT1Body) cacheNativeImportTarget(regABI bool, imports []ImportBinding) bool {
	// The TinyGo task scheduler's entry thunk preserves R15. The bounded
	// host-segment proof excludes local calls, arbitrary dispatch, and effects
	// that could require R15 for another module role.
	if !runtime.NativeScalarLeafSupported || runtime.NativeCancellationSchedulerAvailable() ||
		!regABI || !f.hasLoop || !f.dynamicHostFast || !f.opt(optNativeLeafHost) || profileEnabled ||
		f.m.ImportedFuncCount() != 1 || len(imports) != 1 || !imports[0].Dynamic || imports[0].ImportIndex != 0 ||
		f.m.MemCount() != 0 || f.m.GlobalCount() != 0 || len(f.customInstructions) != 0 ||
		f.gcFrameRoots != nil {
		return false
	}
	ft, ok := f.m.ImportFuncType(0)
	return ok && len(ft.Params) >= 1 && len(ft.Params) <= 2 && len(ft.Results) == 1 &&
		ft.Results[0] == wasm.I32 && ft.Params[0] == wasm.I32 && (len(ft.Params) == 1 || ft.Params[1] == wasm.I32)
}

func (f *zT1Body) emitCacheNativeImportTarget() {
	f.a.Load64(RSI, RBX, -offImportDispatchPtr)
	f.a.Load64(R15, RSI, runtime.ImportDispatchCallerContextOffset)
	f.a.TestImm8(R15, byte(runtime.ImportDispatchCallerNativeLeafTag))
	native := f.a.JccPlaceholder(condNE)
	f.a.Xor32(R15, R15)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(native, f.a.Len())
	f.a.Load64(R15, RSI, runtime.ImportDispatchCodePtrOffset)
	f.a.PatchRel32(done, f.a.Len())
}

// A bound ordinary Go thunk can use its known control-frame ABI directly.
// The instance's tagged dispatch word proves this is not a same-context Wasm
// target. Both alternatives join with canonical operands and homed locals.
func (f *zT1Body) emitDynamicHostOrCrossInstance(b ImportBinding, ft *wasm.CompType) error {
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
	rootFlags := gcRootFlags(roots)
	f.flush()
	locals := append([]localDef(nil), f.locals...)
	if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
		return fmt.Errorf("import dispatch index overflows displacement")
	}
	disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
	cached := -1
	if f.nativeImportTargetCached {
		f.a.TestSelf(R15, true)
		cached = f.a.JccPlaceholder(condNE)
	}
	f.a.Load64(RAX, RBX, -offImportDispatchPtr)
	leaf := -1
	p := len(ft.Params)
	if cached < 0 && !runtime.NativeCancellationSchedulerAvailable() &&
		runtime.NativeScalarLeafSupported && f.opt(optNativeLeafHost) &&
		p >= 1 && p <= 2 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 &&
		ft.Params[0] == wasm.I32 && (p == 1 || ft.Params[1] == wasm.I32) {
		f.a.TestImm8Mem(RAX, disp+runtime.ImportDispatchCallerContextOffset, byte(runtime.ImportDispatchCallerNativeLeafTag))
		leaf = f.a.JccPlaceholder(condNE)
	}
	f.a.Load64(RDX, RAX, disp+runtime.ImportDispatchCallerContextOffset)
	if leaf >= 0 {
		f.a.TestImm8(RDX, byte(runtime.ImportDispatchCallerGoHostTag))
	} else {
		f.a.TestImm(RDX, uint32(runtime.ImportDispatchCallerGoHostTag), true)
	}
	slow := f.a.JccPlaceholder(condE)
	// The verified AMD64 wrapper also leaves its zero-extended i32 in RAX.
	// Only the fallback paths need to load the canonical slot at the join.
	registerResult := leaf >= 0 && f.usesCalls && !regallocCheckEnabled
	resultSlot := 0
	if registerResult {
		resultSlot = slotsOfTypes(types[:len(types)-p])
	}
	if err := f.callHostSync(int(b.ImportIndex), ft); err != nil {
		return err
	}
	f.flush()
	resultTypes := append([]machineType(nil), f.logicalTypes(f.rootsBottomToTop())...)
	resultFlags := gcRootFlags(f.rootsBottomToTop())
	fastLocals := append([]localDef(nil), f.locals...)
	if registerResult {
		f.a.Load32(RAX, RSP, f.spillOff(resultSlot))
	}
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(slow, f.a.Len())
	copy(f.locals, locals)
	f.setDepthTypesWithGCRoots(types, rootFlags)
	if err := f.emitCrossInstanceCall(b, ft); err != nil {
		return err
	}
	f.flush()
	for i := range f.locals {
		if f.locals[i].state != fastLocals[i].state {
			return fmt.Errorf("direct Go import local-state join differs at local %d", i)
		}
	}
	if registerResult {
		f.a.Load32(RAX, RSP, f.spillOff(resultSlot))
	}
	if cached >= 0 || leaf >= 0 {
		crossDone := f.a.JmpPlaceholder()
		if cached >= 0 {
			f.a.PatchRel32(cached, f.a.Len())
		} else {
			f.a.PatchRel32(leaf, f.a.Len())
		}
		copy(f.locals, locals)
		f.setDepthTypesWithGCRoots(types, rootFlags)
		f.spillLocalsForCall()
		argSlot := slotsOfTypes(types[:len(types)-len(ft.Params)])
		// The verified leaf reads every argument before storing its result.
		// Reuse the first consumed slot, the canonical home at the join.
		f.a.LeaRsp(RDI, f.spillOff(argSlot))
		f.a.MovReg64(RCX, RDI)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if cached >= 0 {
			f.a.CallReg(R15)
		} else {
			f.a.CallMem(RAX, disp+runtime.ImportDispatchCodePtrOffset)
		}
		f.reloadLocalsForCall()
		for i := range f.locals {
			if f.locals[i].state != fastLocals[i].state {
				return fmt.Errorf("cached native import local-state join differs at local %d", i)
			}
		}
		f.a.PatchRel32(crossDone, f.a.Len())
	}
	f.a.PatchRel32(done, f.a.Len())
	f.setDepthTypesWithGCRoots(resultTypes, resultFlags)
	if registerResult {
		result := f.s.back()
		f.occupy(result, RAX)
		result.st.setValueFacts(factUpper32Zero)
	}
	return nil
}

// emitCrossInstanceCall lowers a call to an imported function that is bound to
// another instance's function (cross-instance linking). Unlike a host import
// (which logs and returns void), this is a real native call into the callee
// instance, staying on the same foreign stack. The callee's offset-0 entry
// re-establishes ITS module context from RSI=linMem (RBX, memSize R15, module
// globals R12-R14), so the caller's whole-module-invariant registers are
// preserved across the call by push/pop; the three per-execution control words
// (trap re-entry, stack fence, trap cell) are copied caller→callee so a trap in
// the callee unwinds to this execution's enterNative. Production code loads the
// callee entry, home memory, and target/caller contexts from the import dispatch
// cell; the immediate form remains only for focused backend callers.
func (f *zT1Body) emitCrossInstanceCall(b ImportBinding, ft *wasm.CompType) error {
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
	}
	kind := callKindCrossInstance
	if b.Dynamic {
		kind = callKindImportDispatch
	}
	f.stats.call(kind)
	p := len(ft.Params)

	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.tmpTypes[:0]
	slotOf := f.tmpStackSlots[:0]
	slotTop := 0
	for _, root := range roots {
		typ := root.st.typ
		if root.isDeferred() && root.valueType() != mtNone {
			typ = root.valueType()
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.tmpTypes = types
	f.tmpStackSlots = slotOf
	belowTypes := f.tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := funcTypeSlots(ft.Results)

	f.flushWrapper()
	f.storePinnedGlobals(false) // value-pinned globals → cells (reloaded after; callee can't touch B's cells)

	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.spillAllLocalsForCall()
	f.storeModuleGlobals(RAX) // cross-instance boundary: shared globals must be cell-coherent

	// Args/results buffers as absolute pointers (survive the pushes below).
	f.a.LeaRsp(RDI, argOff)                 // args = &first arg slot
	f.a.LeaRsp(RCX, f.spillOff(resultSlot)) // results = &slot-width top

	// Only a runtime-verified register leaf can retain this instance context.
	// Locals and operands already follow the ordinary wrapper call contract;
	// the leaf wrapper preserves RBX and never touches RBP/R12-R15 or FP state.
	nativeLeaf := -1
	if runtime.NativeScalarLeafSupported && f.opt(optNativeLeafHost) && b.Dynamic && !recordRoots && p >= 1 && p <= 2 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 && ft.Params[0] == wasm.I32 && (p == 1 || ft.Params[1] == wasm.I32) {
		if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
			return fmt.Errorf("import dispatch index %d overflows displacement", b.ImportIndex)
		}
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.a.Load64(RAX, RBX, -offImportDispatchPtr)
		f.a.Load64(R9, RAX, disp+runtime.ImportDispatchCallerContextOffset)
		f.a.TestImm(R9, uint32(runtime.ImportDispatchCallerNativeLeafTag), true)
		nativeLeaf = f.a.JccPlaceholder(condNE)
	}

	// Preserve the caller's module-invariant registers (RBX=linMem, R15=memSize,
	// R12-R14=module globals) plus one sixth word (6 pushes = 16-aligned → the
	// callee's offset-0 entry sees RSP ≡ 8 mod 16 after the CALL, as it expects).
	// Exact EH calls use that word for RBP while carrying the active handler in
	// the live RBP register; ordinary calls use a disposable alignment pad.
	f.a.Push(RBX)
	f.a.Push(R12)
	f.a.Push(R13)
	f.a.Push(R14)
	f.a.Push(R15)
	if b.EHTransfer {
		f.a.Push(RBP)
	} else {
		f.a.Push(RAX) // alignment pad
	}

	if b.Dynamic {
		if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
			return fmt.Errorf("import dispatch index %d overflows displacement", b.ImportIndex)
		}
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.a.Load64(RAX, RBX, -offImportDispatchPtr)
		f.a.Load64(RSI, RAX, disp+runtime.ImportDispatchHomeLinMemOffset)     // wrapper-ABI arg 1
		f.a.Load64(R10, RAX, disp+runtime.ImportDispatchTargetContextOffset)  // target context
		f.a.Load64(R9, RAX, disp+runtime.ImportDispatchCallerContextOffset)   // caller context
		f.a.AluRI(4, R9, -int32(runtime.ImportDispatchCallerTagMask)-1, true) // strip binding tags
		f.a.Load64(R11, RAX, disp+runtime.ImportDispatchCodePtrOffset)        // wrapper entry
		f.a.Push(R9)
		f.a.Push(R10) // alignment pad + preserves the caller-context pair
		f.copyInstanceContext(RSI, R10)
	} else {
		f.a.MovImm64(RSI, b.CalleeLinMem) // callee linMem base (wrapper-ABI arg 1)
	}
	// Copy the per-execution control words caller(RBX)→callee(RSI).
	f.a.Load64(RAX, RBX, -offTrapReentry)
	f.a.Store64(RSI, -offTrapReentry, RAX)
	f.a.Load64(RAX, RBX, -offStackFence)
	f.a.Store64(RSI, -offStackFence, RAX)
	f.a.Load64(RAX, RBX, -offTrapCellPtr)
	f.a.Store64(RSI, -offTrapCellPtr, RAX)

	stackAdjust := uint32(6 * 8)
	if b.Dynamic {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.CallReg(R11)
		stackAdjust += 2 * 8
	} else {
		f.a.MovImm64(RAX, b.CalleeEntry)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.CallReg(RAX)
	}
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(uint32(len(f.a.B)), stackAdjust, rootOffsets)
	}

	if b.Dynamic {
		f.a.Pop(R10) // alignment pad
		f.a.Pop(R9)  // caller context
	}
	if b.EHTransfer {
		f.a.Pop(RBP)
	} else {
		f.a.Pop(RAX) // alignment pad
	}
	f.a.Pop(R15)
	f.a.Pop(R14)
	f.a.Pop(R13)
	f.a.Pop(R12)
	f.a.Pop(RBX)
	if b.Dynamic {
		f.copyInstanceContext(RBX, R9)
	}
	// A dynamic target may be arbitrary host code that synchronously re-enters
	// this caller and grows its memory. R15 was saved before that call, so reload
	// from the restored caller context instead of reviving the stale bound.
	f.refreshCachedMemoryBoundAfterExternalCall()
	if nativeLeaf >= 0 {
		done := f.a.JmpPlaceholder()
		f.a.PatchRel32(nativeLeaf, f.a.Len())
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.a.Load64(R11, RAX, disp+runtime.ImportDispatchCodePtrOffset)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.CallReg(R11)
		f.a.PatchRel32(done, f.a.Len())
	}

	f.reloadAllLocalsForCall() // non-STACK_REG model only
	f.deriveModuleGlobals()    // cross-instance callee may have written shared global cells
	f.derivePinnedGlobals()    // reload value-pinned globals from B's cells

	// Pop the args and publish results without imposing a physical-register
	// arity limit on legal multi-value signatures.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
	return nil
}

func (f *zT1Body) finishWrapperResultsWithRoots(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	const maxRegisterResults = 12
	if len(results) > maxRegisterResults || !f.wrapperResultsFitRegisters(results) {
		f.adoptWideWrapperResults(belowTypes, belowGCRoots, resultSlot, results)
		return
	}

	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	resultN := len(results)
	regs := f.tmpRegs[:0]
	if cap(regs) < resultN {
		regs = make([]Reg, 0, resultN)
	}
	regs = regs[:resultN]
	f.tmpRegs = regs
	types := f.tmpTypes[:0]
	if cap(types) < resultN {
		types = make([]machineType, 0, resultN)
	}
	types = types[:resultN]
	f.tmpTypes = types
	resultSlotCursor := resultSlot
	for i, result := range results {
		typ := mtOf(result)
		types[i] = typ
		switch {
		case typ.isV128():
			regs[i] = f.allocFReg(0)
			f.mov128LoadDisp(regs[i], RSP, f.spillOff(resultSlotCursor))
			f.fpinned = f.fpinned.add(regs[i])
		case typ.isFloat():
			tmp := f.allocReg(0)
			f.a.Load64(tmp, RSP, f.spillOff(resultSlotCursor))
			regs[i] = f.allocFReg(0)
			f.a.MovGprToXmm(regs[i], tmp, true)
			f.release(tmp)
			f.fpinned = f.fpinned.add(regs[i])
		default:
			regs[i] = f.allocReg(0)
			f.a.Load64(regs[i], RSP, f.spillOff(resultSlotCursor))
			f.pinned = f.pinned.add(regs[i])
		}
		resultSlotCursor += typ.stackSlots()
	}
	for i, typ := range types {
		var value *elem
		switch {
		case typ.isV128():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushVReg(regs[i])
		case typ.isFloat():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushFReg(regs[i], typ)
		default:
			f.pinned = f.pinned.remove(regs[i])
			value = f.pushReg(regs[i], typ)
		}
		f.setStackGCRoot(value, gcFrameRefType(f.m, results[i]))
	}
}

// wrapperResultsFitRegisters checks the non-spillable pressure created while
// publishing wrapper results at once. Wide result sets remain in canonical
// slots instead of exhausting the physical register files.
func (f *zT1Body) wrapperResultsFitRegisters(results []wasm.ValType) bool {
	gpNeed, fpNeed := 0, 0
	needsFloatTmp := false
	for _, result := range results {
		typ := mtOf(result)
		switch {
		case typ.isV128():
			fpNeed++
		case typ.isFloat():
			fpNeed++
			needsFloatTmp = true
		default:
			gpNeed++
		}
	}
	if needsFloatTmp {
		gpNeed++
	}
	gpBlock := f.pinnedLocalMask.union(f.reserved)
	gpAvail := 0
	for _, r := range gpAlloc {
		if !gpBlock.has(r) {
			gpAvail++
		}
	}
	fpBlock := f.fpinnedLocalMask.union(f.fconstMask()).union(f.v128ConstMask())
	fpAvail := 0
	for r := Reg(0); r < 16; r++ {
		if !fpBlock.has(r) {
			fpAvail++
		}
	}
	return gpNeed <= gpAvail && fpNeed <= fpAvail
}

func (f *zT1Body) adoptWideWrapperResults(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	dstSlot := 0
	for _, typ := range belowTypes {
		dstSlot += typ.stackSlots()
	}
	f.moveSlots(resultSlot, dstSlot, funcTypeSlots(results))

	types := f.tmpTypes[:0]
	if need := len(belowTypes) + len(results); cap(types) < need {
		types = make([]machineType, 0, need)
	}
	types = append(types, belowTypes...)
	for _, result := range results {
		types = append(types, mtOf(result))
	}
	f.tmpTypes = types
	if len(belowGCRoots) == 0 {
		f.setDepthTypes(types)
		return
	}
	gcRoots := f.tmpGCRoots[:0]
	gcRoots = append(gcRoots, belowGCRoots...)
	for _, result := range results {
		gcRoots = append(gcRoots, gcFrameRefType(f.m, result))
	}
	f.tmpGCRoots = gcRoots
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// callInternal lowers a direct call to another local function. Admitted numeric
// and reference signatures use registers; other signatures use wrapper buffers.
func (f *zT1Body) callInternal(localIdx int, ft *wasm.CompType, resHint int) error {
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
	}
	relocBase := len(f.relocs)
	finishRoots := func() {
		if !recordRoots {
			return
		}
		if len(f.relocs) != relocBase+1 {
			f.gcFrameRoots.Exact = false
			return
		}
		f.gcFrameRoots.RecordCallsite(uint32(f.relocs[relocBase].at+4), 0, rootOffsets)
	}
	if f.opt(optRegABI) && (sigFitsRegABI(ft) || f.directReferenceRegABI(localIdx, ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft))) {
		if sigIsIntOnly(ft) || (f.gcV6ABI && sigIsV6GPOnly(ft)) {
			f.stats.call(callKindRegisterABI)
			f.emitRegisterCall(localIdx, ft, resHint)
		} else {
			f.stats.call(callKindMixed)
			f.emitMixedRegisterCall(localIdx, ft)
		}
		finishRoots()
		return nil
	}
	f.stats.call(callKindWrapper)
	f.emitWrapperCall(ft, func() {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.CallRel32()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, false))
	})
	finishRoots()
	return nil
}

// Advance the source mask when lowering eliminates a source call.
func (f *zT1Body) consumeGCFrameCallsite() {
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

func (f *zT1Body) prepareGCFrameCallsite(paramCount int) ([]uint32, bool) {
	if buildfeatures.GC == 0 {
		return nil, false
	}
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return nil, false
	}
	siteIndex := f.gcCallsiteIndex
	f.gcCallsiteIndex++
	if siteIndex >= plan.CallMaskCount() {
		plan.Exact = false
		return nil, false
	}
	roots := f.rootsBottomToTop()
	if paramCount < 0 || paramCount > len(roots) {
		plan.Exact = false
		return nil, false
	}
	f.materializeGCFrameLocalsAt(siteIndex, true)
	offsets := f.tmpGCOffsets[:0]
	defer func() {
		if uint64(cap(offsets))*4 <= shared.MaxRetainedGCCallsiteOffsetBytes {
			f.tmpGCOffsets = offsets[:0]
		} else {
			f.tmpGCOffsets = nil
		}
	}()
	if !plan.VisitLiveLocals(siteIndex, true, func(root int) {
		offsets = append(offsets, plan.Locals[root].Offset)
	}) {
		plan.Exact = false
		return nil, false
	}
	hidden := len(roots) - paramCount
	slot := 0
	for i, root := range roots {
		if i < hidden && root.isValue() && root.st.hasGCRoot() {
			off := f.spillOff(slot)
			if off < 0 {
				plan.Exact = false
				return nil, false
			}
			offsets = append(offsets, uint32(off))
		}
		slot += rootMachineType(root).stackSlots()
	}
	for _, off := range plan.FixedOffsets() {
		offsets = append(offsets, off+uint32(f.calleeSaveBytes))
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	return offsets, true
}

// emitRegisterCall lowers an internal call to a register-ABI function: the top p
// operands become the argument registers (via a parallel move), the callee is
// entered at its internal entry, and the single result is taken from RAX.
// resHint >= 0 fuses a following `local.set resHint`: RAX moves straight into
// the pinned local's register instead of an allocated result register.
func (f *zT1Body) emitRegisterCall(localIdx int, ft *wasm.CompType, resHint int) {
	f.emitRegisterCallVia(ft, resHint, localIdx, regNone)
}

// emitRegisterCallVia emits either a direct internal rel32 call (localIdx >= 0)
// or an indirect register call. Explicit operands avoid a closure per wasm call.
func (f *zT1Body) emitRegisterCallVia(ft *wasm.CompType, resHint int, localIdx int, indirect Reg) uint32 {
	p, rN := len(ft.Params), len(ft.Results)
	callTarget, callTargetSpilled := f.preserveIndirectCallTarget(indirect, p)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.tmpTypes2[:0], allTypes[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)
	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call (scratch is free here)

	f.materializeCallExpressions(allRoots)

	// Identify the p argument roots (top of stack), deepest first.
	argRoots := f.tmpRoots[:0]
	if cap(argRoots) < p {
		argRoots = make([]*elem, 0, p)
	}
	argRoots = argRoots[:p]
	f.tmpRoots = argRoots
	f.tmpRootsWritten = max(f.tmpRootsWritten, len(argRoots))
	cur := f.s.back()
	for i := p - 1; i >= 0; i-- {
		argRoots[i] = cur
		if i > 0 {
			cur = f.s.prev(f.s.baseOfValentBlock(cur))
		}
	}

	// Register-resident args (deferred/reg/pinned-local) are materialized into
	// owned, pinned registers now (protected from the flush below); const/memory
	// args are loaded straight into their target register afterward.
	moves := f.tmpMoves[:0]
	deferred := f.tmpDeferred[:0]
	for i := 0; i < p; i++ {
		root := argRoots[i]
		if registerCallArgNeedsCapture(root) {
			// A slot-backed argument may occupy a slot that flushBelow reuses for
			// a value beneath the arguments. Capture it before that flush instead of
			// reloading overwritten data afterward.
			reg := f.materialize(root) // stMemRef → emits the deferred load into its addr reg
			f.pinned = f.pinned.add(reg)
			moves = append(moves, regMove{dst: intArgRegs[i], src: reg})
		} else {
			deferred = append(deferred, deferredArg{target: intArgRegs[i], root: root})
		}
	}
	if p > 0 {
		f.flushBelow(argRoots[0]) // operands below the args → canonical slots
	} else {
		f.flush()
	}
	// Store dirty pinned locals BEFORE the argument staging: a pinned local may
	// live in an argument register (R9-R11 for 5+-arg calls) or in RDI/RSI
	// (clobbered by the linMem/trap setup below), not just in a callee-clobbered
	// register. Their values were already copied out above where an argument reads
	// them. Lazy reload on the next read — WARP's STACK_REG model.
	f.spillLocalsForCall()

	// Unpin the owned source registers, then resolve the parallel move into targets.
	for _, m := range moves {
		f.pinned = f.pinned.remove(m.src)
	}
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves, false)
		defer checkMoves()
	}
	resolveRegMovesWindow(moves, func(dst, src Reg) { f.a.MovReg64(dst, src) }, func(x, y Reg) { f.a.Xchg64(x, y) })
	if regallocCheckEnabled {
		checkMoves()
	}
	f.tmpMoves = moves[:0]
	for _, da := range deferred {
		switch da.root.st.kind {
		case stConst:
			f.loadConst(da.target, da.root.st)
		case stSlot:
			f.a.Load64(da.target, RSP, f.spillOff(da.root.st.slotIndex()))
		case stLocalRef:
			f.loadCallLocalInt(da.target, da.root.st)
		}
	}
	f.tmpDeferred = deferred[:0]
	f.tmpDeferredWritten = max(f.tmpDeferredWritten, len(deferred))

	// Consume the args while preserving collector identity for every value below
	// the arguments. Those canonical slots remain live across the native call.
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)

	// No environment passing: RBX (linMem) is a whole-module invariant and the
	// trap cell pointer lives in basedata — the callee inherits both (WARP model).
	var returnOffset uint32
	if localIdx >= 0 {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.CallRel32()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if callTargetSpilled {
			f.a.CallMem(RBX, -int32(offSpillRegion))
		} else {
			f.a.CallReg(callTarget)
		}
		if callTarget != regNone && callTarget != indirect {
			f.pinned = f.pinned.remove(callTarget)
			f.release(callTarget)
		}
		returnOffset = uint32(len(f.a.B))
	}

	// Capture the result(s) out of the return registers before the reload
	// sequence below reuses RAX/RDX as scratch. Single int → RAX; two ints →
	// RAX/RDX (mirrors arm64's X0/X1 pair return).
	resReg := regNone
	if rN == 1 && resHint < 0 {
		resReg = f.allocReg(maskOf(RAX))
		f.a.MovReg64(resReg, RAX)
		f.pinned = f.pinned.add(resReg)
	}
	var pairRes [2]Reg
	if rN == 2 && isIntValType(ft.Results[0]) {
		pairRes[0] = f.allocReg(maskOf(RAX, RDX))
		f.pinned = f.pinned.add(pairRes[0])
		f.a.MovReg64(pairRes[0], RAX)
		pairRes[1] = f.allocReg(maskOf(RAX, RDX))
		f.a.MovReg64(pairRes[1], RDX)
		f.pinned = f.pinned.add(pairRes[1])
	}
	var quadRes [8]Reg
	var quadSlot [8]int
	if registerQuadResultsSupported && rN == 8 {
		// Eight return registers leave too few free GPRs to capture every value
		// across pinned-local reloads. Reserve canonical operand slots instead.
		base := f.allocSpillSlots(rN)
		for i, src := range []Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI} {
			f.a.Store64(RSP, f.spillOff(base+i), src)
			value := f.pushValue(storage{kind: stSlot, typ: mtOf(ft.Results[i]), aux: uint32(base + i)})
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	} else if registerQuadResultsSupported && rN > 2 {
		// Module-pinned globals, cached constants and pinned locals can leave
		// fewer free GPRs than results; capture the remainder in distinct spill
		// slots (allocSpillSlots(1) would alias until results are pushed to f.s).
		nextSpillSlot := -1
		for i, src := range []Reg{RAX, RDX, RCX, R8, R9, R10, R11}[:rN] {
			quadRes[i] = f.allocRegOrNone(maskOf(RAX, RDX, RCX, R8, R9, R10, R11))
			if quadRes[i] == regNone {
				if nextSpillSlot < 0 {
					nextSpillSlot = f.allocSpillSlots(rN)
				}
				quadSlot[i] = nextSpillSlot
				nextSpillSlot++
				f.a.Store64(RSP, f.spillOff(quadSlot[i]), src)
				continue
			}
			f.a.MovReg64(quadRes[i], src)
			f.pinned = f.pinned.add(quadRes[i])
		}
	}
	f.reloadLocalsForCall() // non-STACK_REG model only
	f.derivePinnedGlobals() // reload value-pinned globals: the callee may have changed the shared cell
	// No post-call trap check: a callee trap jumps straight back to enterNative
	// via emitTrap's handler-jump, so control never returns here with *trap set.

	if rN == 1 && resHint >= 0 {
		// Fused `local.set`: the result lands directly in the pinned local's
		// register — after any eager post-call reload, which would otherwise
		// overwrite it with the stale slot value.
		pr, _, _ := f.pinReg(resHint)
		f.moveInt(pr, RAX, mtOf(ft.Results[0]))
		f.markLocalDirty(resHint)
	}

	if rN == 1 && resHint < 0 {
		f.pinned = f.pinned.remove(resReg)
		value := f.pushReg(resReg, mtOf(ft.Results[0]))
		f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[0]))
	}
	if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		for i := range 2 {
			value := f.pushFReg(Reg(i), mtOf(ft.Results[i]))
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	} else if rN == 2 {
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			value := f.pushReg(reg, mtOf(ft.Results[i]))
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	}
	if registerQuadResultsSupported && rN > 2 && rN < 8 {
		for i, reg := range quadRes[:rN] {
			var value *elem
			if reg == regNone {
				value = f.pushValue(storage{kind: stSlot, typ: mtOf(ft.Results[i]), aux: uint32(quadSlot[i])})
			} else {
				f.pinned = f.pinned.remove(reg)
				value = f.pushReg(reg, mtOf(ft.Results[i]))
			}
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	}
	return returnOffset
}

// preserveIndirectCallTarget keeps an indirect native-call target live through
// argument staging. Stack canonicalization clears the compiler's pinned mask,
// so even a target outside the fixed argument registers must be re-pinned here.
// A target inside an argument register is first moved to a safe register.
func (f *zT1Body) preserveIndirectCallTarget(indirect Reg, paramCount int) (Reg, bool) {
	if indirect == regNone {
		return indirect, false
	}
	argRegs := maskOf(intArgRegs[:paramCount]...)
	if !argRegs.has(indirect) {
		f.pinned = f.pinned.add(indirect)
		return indirect, false
	}
	target := f.allocRegOrNone(argRegs)
	if target == regNone {
		// Every non-argument register can be reserved by persistent module state.
		// The instance scratch cell survives argument staging and is already the
		// canonical home for wrapper-call targets, so call through it directly.
		f.a.Store64(RBX, -int32(offSpillRegion), indirect)
		return regNone, true
	}
	f.a.MovReg64(target, indirect)
	f.pinned = f.pinned.add(target)
	return target, false
}

// emitMixedRegisterCall uses the register ABI for signatures containing floats.
// GP and FP arguments are staged independently as parallel moves, so values that
// are already resident in registers do not round-trip through canonical slots
// (mirrors arm64's mixed staging). Only const/slot args are loaded from memory.
func (f *zT1Body) emitMixedRegisterCall(localIdx int, ft *wasm.CompType) {
	f.emitMixedRegisterCallVia(ft, localIdx, regNone)
}

func (f *zT1Body) emitMixedRegisterCallVia(ft *wasm.CompType, localIdx int, indirect Reg) uint32 {
	p, rN := len(ft.Params), len(ft.Results)
	gpCount := 0
	for _, t := range ft.Params {
		if !mtOf(t).isFloat() {
			gpCount++
		}
	}
	callTarget, callTargetSpilled := f.preserveIndirectCallTarget(indirect, gpCount)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.tmpTypes2[:0], allTypes[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)

	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call

	f.materializeCallExpressions(allRoots)

	// Identify the p argument roots (top of stack), deepest first.
	argRoots := f.tmpRoots[:0]
	if cap(argRoots) < p {
		argRoots = make([]*elem, 0, p)
	}
	argRoots = argRoots[:p]
	f.tmpRoots = argRoots
	f.tmpRootsWritten = max(f.tmpRootsWritten, len(argRoots))
	cur := f.s.back()
	for i := p - 1; i >= 0; i-- {
		argRoots[i] = cur
		if i > 0 {
			cur = f.s.prev(f.s.baseOfValentBlock(cur))
		}
	}

	// Register-resident args are materialized into owned, pinned registers now
	// (per bank), so the flush below cannot spill them; const/slot/local-ref args
	// are deferred and loaded straight into their target register afterward.
	var gpMoveBuf [8]regMove
	var fpMoveBuf [8]regMove
	var deferredBuf [16]deferredMixedArg
	gpMoves, fpMoves := gpMoveBuf[:0], fpMoveBuf[:0]
	deferred := deferredBuf[:0]
	gp, fp := 0, 0
	for i, t := range ft.Params {
		mt := mtOf(t)
		root := argRoots[i]
		regResident := registerCallArgNeedsCapture(root)
		if mt.isFloat() {
			target := fpArgRegs[fp]
			if regResident {
				reg := f.materializeF(root)
				f.fpinned = f.fpinned.add(reg)
				fpMoves = append(fpMoves, regMove{dst: target, src: reg})
				f.stats.peep("mixed-call-reg-arg")
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: root, float: true})
			}
			fp++
		} else {
			target := intArgRegs[gp]
			if regResident {
				reg := f.materialize(root) // stMemRef → emits the deferred load into its addr reg
				f.pinned = f.pinned.add(reg)
				gpMoves = append(gpMoves, regMove{dst: target, src: reg})
				f.stats.peep("mixed-call-reg-arg")
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: root})
			}
			gp++
		}
	}
	if p > 0 {
		f.flushBelow(argRoots[0]) // operands below the args → canonical slots
	} else {
		f.flush()
	}
	// Store dirty pinned locals AFTER their values were copied out above (an arg may
	// read a pinned local); a mixed callee may clobber every caller pin.
	f.spillLocalsForCall()

	// Resolve each bank's parallel move independently. GP swaps use XCHG; XMM has no
	// swap, so a cyclic FP move goes through one reused spill slot (like arm64).
	for _, m := range gpMoves {
		f.pinned = f.pinned.remove(m.src)
	}
	var checkGPMoves func()
	if regallocCheckEnabled {
		checkGPMoves = f.checkBeginRegMoves(gpMoves, false)
		defer checkGPMoves()
	}
	resolveRegMovesWindow(gpMoves, func(dst, src Reg) { f.a.MovReg64(dst, src) }, func(x, y Reg) { f.a.Xchg64(x, y) })
	if regallocCheckEnabled {
		checkGPMoves()
	}
	for _, m := range fpMoves {
		f.fpinned = f.fpinned.remove(m.src)
	}
	fpSwapSlot := -1
	var checkFPMoves func()
	if regallocCheckEnabled {
		checkFPMoves = f.checkBeginRegMoves(fpMoves, true)
		defer checkFPMoves()
	}
	resolveRegMovesWindow(fpMoves,
		func(dst, src Reg) { f.a.FMov(dst, src, true) },
		func(x, y Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.a.FStoreDisp(RSP, off, x, true)
			f.a.FMov(x, y, true)
			f.a.FLoadDisp(y, RSP, off, true)
		})
	if regallocCheckEnabled {
		checkFPMoves()
	}
	// Register moves establish the integer ABI homes. Deferred float literals
	// can still need a GPR when literal-pool loads are disabled; their scratch
	// allocation must not reuse an already staged argument (including RDI).
	argumentPins := f.pinned
	for _, target := range intArgRegs[:gp] {
		f.pinned = f.pinned.add(target)
	}
	for _, da := range deferred {
		if da.float {
			switch da.root.st.kind {
			case stConst:
				f.loadFConst(da.target, da.root.st)
			case stSlot:
				f.a.FLoadDisp(da.target, RSP, f.spillOff(da.root.st.slotIndex()), da.root.st.typ == mtF64)
			case stLocalRef:
				f.loadFrameFloat(da.target, f.localAddr(da.root.st.index()), da.root.st.typ == mtF64)
			}
			continue
		}
		switch da.root.st.kind {
		case stConst:
			f.loadConst(da.target, da.root.st)
		case stSlot:
			f.a.Load64(da.target, RSP, f.spillOff(da.root.st.slotIndex()))
		case stLocalRef:
			f.loadCallLocalInt(da.target, da.root.st)
		}
	}
	f.pinned = argumentPins

	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)

	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	var returnOffset uint32
	if indirect == regNone {
		site := f.a.CallRel32()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if callTargetSpilled {
			f.a.CallMem(RBX, -int32(offSpillRegion))
		} else {
			f.a.CallReg(callTarget)
		}
		if callTarget != regNone && callTarget != indirect {
			f.pinned = f.pinned.remove(callTarget)
			f.release(callTarget)
		}
		returnOffset = uint32(len(f.a.B))
	}

	// Capture integer results out of RAX/RDX before the reload below reuses them as
	// scratch. A float result stays in XMM0 (never a pin target, so reload-safe).
	resReg := regNone
	if rN == 1 && !mtOf(ft.Results[0]).isFloat() {
		resReg = f.allocReg(maskOf(RAX))
		f.a.MovReg64(resReg, RAX)
		f.pinned = f.pinned.add(resReg)
	}
	var pairRes [2]Reg
	mixedPair := preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) != isFloatValType(ft.Results[1])
	if mixedPair {
		pairRes[0] = f.allocReg(maskOf(RAX))
		f.a.MovReg64(pairRes[0], RAX)
		f.pinned = f.pinned.add(pairRes[0])
	} else if rN == 2 && isIntValType(ft.Results[0]) {
		pairRes[0] = f.allocReg(maskOf(RAX, RDX))
		f.pinned = f.pinned.add(pairRes[0])
		f.a.MovReg64(pairRes[0], RAX)
		pairRes[1] = f.allocReg(maskOf(RAX, RDX))
		f.a.MovReg64(pairRes[1], RDX)
		f.pinned = f.pinned.add(pairRes[1])
	}
	var mixedWideInts [2]Reg
	if sigHasMixedWideResults(ft) {
		gp := 0
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				continue
			}
			reg := f.allocReg(maskOf(RAX, RDX))
			f.a.MovReg64(reg, []Reg{RAX, RDX}[gp])
			f.pinned = f.pinned.add(reg)
			mixedWideInts[gp] = reg
			gp++
		}
	}
	f.reloadLocalsForCall() // non-STACK_REG model only
	f.derivePinnedGlobals() // reload value-pinned globals: the callee may have changed the shared cell

	if rN == 1 {
		rt := mtOf(ft.Results[0])
		var value *elem
		if rt.isFloat() {
			value = f.pushFReg(0, rt) // XMM0
		} else {
			f.pinned = f.pinned.remove(resReg)
			value = f.pushReg(resReg, rt)
		}
		f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[0]))
	}
	if mixedPair {
		for _, typ := range ft.Results {
			var value *elem
			if isFloatValType(typ) {
				value = f.pushFReg(0, mtOf(typ))
			} else {
				f.pinned = f.pinned.remove(pairRes[0])
				value = f.pushReg(pairRes[0], mtOf(typ))
			}
			f.setStackGCRoot(value, gcFrameRefType(f.m, typ))
		}
	} else if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		for i := range 2 {
			value := f.pushFReg(Reg(i), mtOf(ft.Results[i]))
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	} else if rN == 2 {
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			value := f.pushReg(reg, mtOf(ft.Results[i]))
			f.setStackGCRoot(value, gcFrameRefType(f.m, ft.Results[i]))
		}
	}
	if sigHasMixedWideResults(ft) {
		gp, fp := 0, 0
		for _, typ := range ft.Results {
			var value *elem
			if isFloatValType(typ) {
				value = f.pushFReg(Reg(fp), mtOf(typ))
				fp++
			} else {
				reg := mixedWideInts[gp]
				f.pinned = f.pinned.remove(reg)
				value = f.pushReg(reg, mtOf(typ))
				gp++
			}
			f.setStackGCRoot(value, gcFrameRefType(f.m, typ))
		}
	} else if preparedDirectFloatSupported && rN > 2 {
		for i, typ := range ft.Results {
			value := f.pushFReg(Reg(i), mtOf(typ))
			f.setStackGCRoot(value, gcFrameRefType(f.m, typ))
		}
	}
	return returnOffset
}

// callRef invokes the descriptor-pointer funcref on top of the operand stack.
// The immediate type supplies the expected canonical signature. Local int-only
// descriptors may carry a tagged internal register-ABI entry; every other
// descriptor uses the existing wrapper/cross-instance context path shared with
// call_indirect.
func (f *zT1Body) descriptorEntryKind(home Reg, avoid regMask) Reg {
	kind := f.allocReg(avoid)
	f.a.MovReg64(kind, home)
	f.a.ShiftImm(5, kind, abi.FuncRefEntryTagShift, true)
	return kind
}

func (f *zT1Body) stripDescriptorHomeTags(home Reg) {
	f.a.ShiftImm(4, home, 3, true)
	f.a.ShiftImm(5, home, 3, true)
}

// validateWrapperDescriptor rejects invalid/multi-tagged descriptors and checks
// that the tagged wrapper ownership agrees with its home pointer. Host thunks
// and local wrappers must stay in the caller instance; cross-instance wrappers
// must name a different retained instance.
func (f *zT1Body) validateWrapperDescriptor(kind, home Reg) {
	// Valid wrapper tags are the contiguous values host=0, local=1, cross=2.
	// Local wrapper descriptors may leave their producer through a retained
	// table/token, so the home-aware call path (not the tag alone) decides whether
	// a context switch is required. Values 3..7 are invalid or internal.
	f.a.AluRI(cmpDigit, kind, int32(abi.FuncRefCrossInstanceTagValue), true)
	f.trapIf(condA, trapTailUnsupported)
}

func (f *zT1Body) checkCallType(entry Reg, offset int32, key uint64, typeIdx uint32, avoid regMask) {
	got := f.allocReg(avoid)
	f.a.Load64(got, entry, offset)
	want := f.allocReg(avoid.add(got))
	f.a.MovImm64(want, key)
	f.a.Cmp64(got, want)
	var matches []int
	if target, ok := f.m.TypeSubType(typeIdx); ok && !target.Final {
		subtypes, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtype := range subtypes {
			candidate, valid := f.m.StructuralTypeKeyChecked(subtype)
			if !valid || candidate == key {
				continue
			}
			matches = append(matches, f.a.JccPlaceholder(condE))
			f.a.MovImm64(want, candidate)
			f.a.Cmp64(got, want)
		}
	}
	f.release(want)
	f.release(got)
	f.trapIf(condNE, trapIndirectSig)
	for _, match := range matches {
		f.a.PatchRel32(match, f.a.Len())
	}
}

func (f *zT1Body) callRef(r *wasm.Reader) error {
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
	}
	f.pinned = f.pinned.add(ref)
	f.a.TestSelf(ref, true)
	f.trapIf(condE, trapIndirectOOB)

	code := f.allocReg(0)
	f.a.Load64(code, ref, runtime.TableEntryCodePtrOffset)
	f.a.TestSelf(code, true)
	f.trapIf(condE, trapIndirectOOB)
	f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	home := f.allocReg(maskOf(ref, code))
	f.a.Load64(home, ref, runtime.TableEntryHomeLinMemOffset)
	targetContext := f.allocReg(maskOf(ref, code, home))
	f.a.Load64(targetContext, ref, runtime.FuncRefContextOffset)
	f.a.TestSelf(targetContext, true)
	f.trapIf(condE, trapIndirectOOB)
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	v6RegCall := f.gcV6ABI && sigFitsV6RefRegABI(ft)
	targetRegABI := f.opt(optRegABI) && ((sigFitsRegABI(ft) && (sigIsIntOnly(ft) || len(ft.Results) <= 1)) || (f.stagedTailDescriptors && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft, f.m))) || v6RegCall)
	if targetRegABI {
		// A tagged descriptor points at a same-instance internal entry. Untagged
		// descriptors name wrapper entries and retain their real home linMem.
		roots := f.rootsBottomToTop()
		types := make([]machineType, len(roots))
		for i, root := range roots {
			types[i] = root.st.typ
			if root.isDeferred() && root.valueType() != mtNone {
				types[i] = root.valueType()
			}
		}
		rootGCRoots := f.gcFramePrefixRoots(roots, len(roots))
		f.pinned = f.pinned.add(code).add(home).add(targetContext)
		f.flush()
		savedLocals := append([]localDef(nil), f.locals...)
		kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
		f.a.AluRI(cmpDigit, kind, int32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.JccPlaceholder(condNE)
		f.stripDescriptorHomeTags(home)
		f.a.Cmp64(home, RBX)
		wrapperForeign := f.a.JccPlaceholder(condNE)
		f.pinned = f.pinned.remove(home).remove(targetContext)
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(ft, -1, code)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		fastLocals := append([]localDef(nil), f.locals...)
		done := f.a.JmpPlaceholder()

		f.a.PatchRel32(wrapper, f.a.Len())
		f.a.PatchRel32(wrapperForeign, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, rootGCRoots)
		f.pinned = f.pinned.add(code).add(home).add(targetContext)
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kind, home)
		f.release(kind)
		f.a.Store64(RBX, -int32(offSpillRegion), code)
		f.pinned = f.pinned.remove(code).remove(home).remove(targetContext)
		f.release(code)
		sameReturn, crossReturn := f.emitIndirectCallHomeAware(ft, home, targetContext)
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(sameReturn, 0, rootOffsets)
			f.gcFrameRoots.RecordCallsite(crossReturn, 64, rootOffsets)
		}
		f.reconcileWrapperCallLocals(fastLocals)
		f.a.PatchRel32(done, f.a.Len())
		return nil
	}

	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.a.Store64(RBX, -int32(offSpillRegion), code)
	f.release(code)
	sameReturn, crossReturn := f.emitIndirectCallHomeAware(ft, home, targetContext)
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(sameReturn, 0, rootOffsets)
		f.gcFrameRoots.RecordCallsite(crossReturn, 64, rootOffsets)
	}
	return nil
}

// returnCallRef tail-jumps through a typed funcref descriptor. Same-instance
// internal descriptors keep the register-ABI path. Local, host, and retained
// cross-instance wrappers use one bounded descriptor-driven transfer. GC-bearing
// signatures additionally require the immutable target and caller descriptors to
// name the exact same collector domain before the caller frame is discarded.
func funcTypeCarriesGCRefs(m *wasm.Module, ft *wasm.CompType) bool {
	if ft == nil {
		return false
	}
	for _, t := range ft.Params {
		if gcFrameRefType(m, t) {
			return true
		}
	}
	for _, t := range ft.Results {
		if gcFrameRefType(m, t) {
			return true
		}
	}
	return false
}

func (f *zT1Body) returnCallRef(r *wasm.Reader) error {
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	return f.returnCallRefType(typeIdx, "tail-ref")
}

func (f *zT1Body) returnCallRefType(typeIdx uint32, stat string) error {
	// The target null/type checks are later observable traps.
	f.materializePendingTraps()
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: bad type %d", typeIdx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call_ref: type %d result shape differs from caller", typeIdx)
	}
	callerRegABI := f.opt(optRegABI) && (sigFitsRegABI(f.ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(f.ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(f.ft)))
	targetRegABI := f.opt(optRegABI) && (sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsTypedReferenceRegABI(ft)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft)))
	// Wrapper-kind targets always receive their arguments in the tail bank.
	if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
		return fmt.Errorf("return_call_ref: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
	}
	f.stats.call(stat)
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: type %d exceeds bounded native identity", typeIdx)
	}

	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	f.a.TestSelf(ref, true)
	f.trapIf(condE, trapIndirectOOB)
	code := f.allocReg(0)
	f.a.Load64(code, ref, runtime.TableEntryCodePtrOffset)
	f.a.TestSelf(code, true)
	f.trapIf(condE, trapIndirectOOB)
	f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	home := f.allocReg(maskOf(ref, code))
	f.a.Load64(home, ref, runtime.TableEntryHomeLinMemOffset)
	targetContext := f.allocReg(maskOf(ref, code, home))
	f.a.Load64(targetContext, ref, runtime.FuncRefContextOffset)
	f.a.TestSelf(targetContext, true)
	f.trapIf(condE, trapTailUnsupported)
	if funcTypeCarriesGCRefs(f.m, ft) {
		targetDomain := f.allocReg(maskOf(ref, code, home, targetContext))
		f.a.Load64(targetDomain, targetContext, runtime.InstanceContextGCDomainOffset)
		f.a.TestSelf(targetDomain, true)
		f.trapIf(condE, trapTailUnsupported)
		callerDesc := f.allocReg(maskOf(ref, code, home, targetContext, targetDomain))
		f.a.Load64(callerDesc, RBX, -int32(offFuncRefDescPtr))
		f.a.TestSelf(callerDesc, true)
		f.trapIf(condE, trapTailUnsupported)
		f.a.Load64(callerDesc, callerDesc, runtime.FuncRefContextOffset)
		f.a.Load64(callerDesc, callerDesc, runtime.InstanceContextGCDomainOffset)
		f.a.Cmp64(targetDomain, callerDesc)
		f.release(callerDesc)
		f.release(targetDomain)
		f.trapIf(condNE, trapTailUnsupported)
	}
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	// Preserve descriptor code, home, and context in the caller's process-
	// serialized native-context scratch. Keeping this outside basedata avoids
	// aliasing EH tag metadata or wrapper-tail arguments.
	tailContext := f.allocReg(maskOf(code, home, targetContext))
	f.a.Load64(tailContext, RBX, -int32(offFuncRefDescPtr))
	f.a.Load64(tailContext, tailContext, runtime.FuncRefContextOffset)
	f.a.Store64(tailContext, runtime.InstanceContextTailCodeOffset, code)
	f.a.Store64(tailContext, runtime.InstanceContextTailHomeOffset, home)
	f.a.Store64(tailContext, runtime.InstanceContextTailTargetCtxOffset, targetContext)
	f.release(tailContext)
	f.release(code)
	f.release(home)
	f.release(targetContext)

	roots := f.rootsBottomToTop()
	types := make([]machineType, len(roots))
	for i, root := range roots {
		types[i] = rootMachineType(root)
	}
	savedLocals := append([]localDef(nil), f.locals...)
	// Both descriptor branches need the same canonical argument image. Flush once
	// before the runtime tag fork so a wrapper branch never inherits slot-only
	// compiler state from code that the machine skipped in the internal branch.
	f.flush()

	// Decode the complete three-bit kind, never one bit at a time: multi-tagged
	// descriptors are invalid and must not inherit the ABI of the first set bit.
	f.a.Load64(RAX, RBX, -int32(offFuncRefDescPtr))
	f.a.Load64(RAX, RAX, runtime.FuncRefContextOffset)
	f.a.Load64(RAX, RAX, runtime.InstanceContextTailHomeOffset)
	f.a.MovReg64(RDX, RAX)
	f.a.ShiftImm(5, RDX, abi.FuncRefEntryTagShift, true)
	f.stripDescriptorHomeTags(RAX)
	// Internal descriptors exist only for register-ABI signatures; for any other
	// type an internal tag is malformed and traps with the wrapper-kind check.
	if targetRegABI {
		f.a.AluRI(cmpDigit, RDX, int32(abi.FuncRefInternalTagValue), true)
		notInternal := f.a.JccPlaceholder(condNE)
		f.a.Cmp64(RAX, RBX)
		f.trapIf(condNE, trapTailUnsupported)
		if callerRegABI {
			f.emitTailRegisterJump(ft, func() {
				f.a.Load64(RSI, RBX, -int32(offFuncRefDescPtr))
				f.a.Load64(RSI, RSI, runtime.FuncRefContextOffset)
				f.a.Load64(RSI, RSI, runtime.InstanceContextTailCodeOffset)
				f.a.JmpReg(RSI)
			})
		} else {
			f.emitTailWrapperToAdapterJump(ft)
		}

		f.a.PatchRel32(notInternal, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypes(types)
	}

	// Wrapper kinds host=0, local=1, and cross-instance=2 all share the
	// descriptor-driven wrapper transfer. Values 3..7 are malformed or internal
	// descriptors that failed the branch above.
	f.a.AluRI(cmpDigit, RDX, int32(abi.FuncRefCrossInstanceTagValue), true)
	f.trapIf(condA, trapTailUnsupported)
	if !callerRegABI {
		f.emitTailWrapperCallerDescriptorJump(ft)
		f.unreachable = true
		return nil
	}
	if funcTypeCarriesGCRefs(f.m, ft) {
		// Runtime-owned GC host thunks use the active caller context and can
		// discard this frame without the cross-instance restoration record.
		f.a.TestSelf(RDX, true)
		notHost := f.a.JccPlaceholder(condNE)
		f.emitTailHostWrapperJump(ft)

		f.a.PatchRel32(notHost, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypes(types)
	}
	f.emitTailCrossWrapperJump(ft)

	f.unreachable = true
	return nil
}

// storeTailBankArgs copies arguments from the canonical source slot into the
// wrapper bank at RDI. A v128 takes two slots.
func (f *zT1Body) storeTailBankArgs(ft *wasm.CompType, srcSlot int) {
	dstSlot := 0
	for _, param := range ft.Params {
		n := mtOf(param).stackSlots()
		for slot := 0; slot < n; slot++ {
			f.a.Load64(RAX, RSP, f.spillOff(srcSlot+slot))
			f.a.Store64(RDI, int32((dstSlot+slot)*8), RAX)
		}
		dstSlot += n
		srcSlot += n
	}
}

// emitTailWrapperToAdapterJump tail-enters the internal descriptor target
// staged in the caller context from a wrapper-ABI caller. The target's
// register-ABI internal entry would return in registers to a caller that
// expects a results buffer, so the transfer instead enters the target's offset-0
// adapter, found through the backlink below the internal entry, exactly like a
// direct wrapper-to-register return_call. The adapter's record is discarded by
// the target's own later tails, so mixed tail loops stay stack-bounded.
func (f *zT1Body) emitTailWrapperToAdapterJump(ft *wasm.CompType) {
	f.emitTailWrapperJumpVia(ft, func() {
		f.a.Load64(RAX, RBX, -int32(offFuncRefDescPtr))
		f.a.Load64(RAX, RAX, runtime.FuncRefContextOffset)
		f.a.Load64(RAX, RAX, runtime.InstanceContextTailCodeOffset)
		f.a.Load32(R8, RAX, -4)
		f.a.AluRR(0x29, RAX, R8, true) // internal entry - backlink = adapter
		f.a.JmpReg(RAX)
	})
}

// emitTailWrapperCallerDescriptorJump transfers a wrapper-ABI activation to the
// wrapper-kind descriptor target staged in the caller context. The target
// writes this activation's results buffer. A same-instance target (local
// wrapper or host thunk) returns straight to our caller. A foreign target
// returns through one fixed record, [trampoline, caller linmem, caller context,
// pad], whose trampoline restores the caller's instance registers as a non-tail
// cross-instance call would, since our caller may be same-instance code that
// relies on them.
func (f *zT1Body) emitTailWrapperCallerDescriptorJump(ft *wasm.CompType) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.Load64(R8, RBX, -int32(offFuncRefDescPtr))
	f.a.Load64(R8, R8, runtime.FuncRefContextOffset) // caller context + tail scratch
	f.a.Load64(R11, R8, runtime.InstanceContextTailHomeOffset)
	if f.calleeSavedABI {
		f.a.MovReg64(R9, R11)
	}
	f.stripDescriptorHomeTags(R11)
	f.a.MovReg64(RDI, R11)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	f.storeTailBankArgs(ft, srcSlot)
	f.a.Load64(RCX, RSP, frResultsOff)
	f.emitTailFrameRelease()

	f.a.Cmp64(R11, RBX)
	foreign := f.a.JccPlaceholder(condNE)
	hostTramp := -1
	if f.calleeSavedABI {
		f.a.ShiftImm(5, R9, abi.FuncRefEntryTagShift, true)
		f.a.TestSelf(R9, true)
		hostTramp = f.a.JccPlaceholder(condE)
	}
	f.a.MovReg64(RSI, RBX)
	f.a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
	f.a.Load64(RAX, R8, runtime.InstanceContextTailCodeOffset)
	f.a.JmpReg(RAX)

	if hostTramp >= 0 {
		f.a.PatchRel32(hostTramp, f.a.Len())
		hostFrameBytes := int32((16 + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
		f.a.SubRsp(hostFrameBytes)
		hostSite := f.a.LeaRipPlaceholder(R9)
		f.a.Store64(RSP, 0, R9)
		f.a.Store64(RSP, 8, RBX)
		f.emitTailTrampolineCalleeSave(16)
		f.a.MovReg64(RSI, RBX)
		f.a.Load64(RDX, RBX, -int32(abi.TrapCellPtrOffset))
		f.a.Load64(RAX, R8, runtime.InstanceContextTailCodeOffset)
		f.a.JmpReg(RAX)

		hostRet := f.a.Len()
		f.a.PatchRel32(hostSite, hostRet)
		f.a.Load64(RBX, RSP, 0)
		f.refreshCachedMemoryBoundAfterExternalCall()
		f.deriveModuleGlobals()
		f.emitTailTrampolineCalleeRestore(8)
		f.a.AddRsp(hostFrameBytes - 8)
		f.a.Ret()
	}

	f.a.PatchRel32(foreign, f.a.Len())
	f.a.Load64(R10, R8, runtime.InstanceContextTailTargetCtxOffset)
	f.copyInstanceContext(R11, R10)
	f.a.Load64(RDX, RBX, -offTrapReentry)
	f.a.Store64(R11, -offTrapReentry, RDX)
	f.a.Load64(RDX, RBX, -offStackFence)
	f.a.Store64(R11, -offStackFence, RDX)
	f.a.Load64(RDX, RBX, -offTrapCellPtr)
	f.a.Store64(R11, -offTrapCellPtr, RDX)
	// RSP is congruent to 8 mod 16 after the frame release, as at any function
	// entry; the record keeps the wrapper entry's alignment of a call.
	foreignFrameBytes := int32((24 + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
	f.a.SubRsp(foreignFrameBytes)
	trampolineSite := f.a.LeaRipPlaceholder(R9)
	f.a.Store64(RSP, 0, R9)
	f.a.Store64(RSP, 8, RBX)
	f.a.Store64(RSP, 16, R8)
	f.emitTailTrampolineCalleeSave(24)
	f.a.MovReg64(RSI, R11)
	f.a.Load64(RAX, R8, runtime.InstanceContextTailCodeOffset) // copyInstanceContext clobbers RAX
	f.a.JmpReg(RAX)

	trampoline := f.a.Len()
	f.a.PatchRel32(trampolineSite, trampoline)
	// The foreign wrapper's RET popped the trampoline slot.
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(foreignFrameBytes-8))
	}
	f.a.Load64(RBX, RSP, 0)
	f.a.Load64(R10, RSP, 8)
	f.copyInstanceContext(RBX, R10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.emitTailTrampolineCalleeRestore(16)
	f.a.AddRsp(foreignFrameBytes - 8)
	f.a.Ret()
}

// emitTailHostWrapperJump transfers a proper tail to a Runtime-owned host thunk.
// The current frame is discarded but its caller return address is retained, so
// the thunk's register result returns directly to the root adapter or nested
// caller. Arguments and the wrapper result scratch use the fixed basedata bank.
func (f *zT1Body) emitTailHostWrapperJump(ft *wasm.CompType) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.MovReg64(RDI, RBX)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	f.storeTailBankArgs(ft, srcSlot)
	f.a.MovReg64(RSI, RBX)
	f.a.Load64(R11, RBX, -int32(offFuncRefDescPtr))
	f.a.Load64(R11, R11, runtime.FuncRefContextOffset)
	f.a.Load64(R11, R11, runtime.InstanceContextTailCodeOffset)
	f.emitTailFrameRelease()

	// Register-ABI callers have no frResultsOff slot; distinguish the root
	// wrapper adapter (saved results pointer at [RSP+8]) from a nested
	// register-ABI caller (needs a stack result buffer + return trampoline).
	f.a.Load64(RAX, RSP, 0)
	f.emitAdapterReturnAddr(RDX)
	f.a.Cmp64(RAX, RDX)
	nested := f.a.JccPlaceholder(condNE)
	f.a.Load64(RCX, RSP, 8)
	f.a.AddRsp(16)
	f.a.JmpReg(R11)

	f.a.PatchRel32(nested, f.a.Len())
	resSlots := len(ft.Results)
	if resSlots < 2 {
		resSlots = 2
	}
	csOff := 16 + resSlots*8
	frameBytes := int32((csOff + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
	f.a.SubRsp(frameBytes)
	trampolineSite := f.a.LeaRipPlaceholder(RAX)
	f.a.Store64(RSP, 0, RAX)
	f.a.Store64(RSP, 8, RBX)
	f.emitTailTrampolineCalleeSave(int32(csOff))
	f.a.LeaDisp(RCX, RSP, 16)
	f.a.JmpReg(R11)

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-8))
	}
	f.a.PatchRel32(trampolineSite, trampoline)
	f.a.Load64(RBX, RSP, 0)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.emitTailTrampolineLoadResults(ft, 8)
	f.emitTailTrampolineCalleeRestore(int32(csOff - 8))
	f.a.AddRsp(frameBytes - 8)
	f.a.Ret()
}

// emitTailCrossWrapperJump transfers a register-ABI activation to a retained
// foreign offset-0 wrapper without retaining the current activation. A root
// adapter drops its own [return-to-adapter, saved-results] words. A nested
// internal caller replaces the released frame with one fixed 48-byte record:
// [trampoline, caller linmem, caller context, result0, result1, pad], followed by
// the caller's existing return address. Repeated foreign tail transfers reuse the
// target wrappers and this one non-tail caller record rather than accumulating
// native frames.
func (f *zT1Body) emitTailCrossWrapperJump(ft *wasm.CompType) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(RDX)

	f.a.Load64(R8, RBX, -int32(offFuncRefDescPtr))
	f.a.Load64(R8, R8, runtime.FuncRefContextOffset) // caller context + tail scratch
	f.a.Load64(R11, R8, runtime.InstanceContextTailHomeOffset)
	f.a.ShiftImm(4, R11, 3, true)
	f.a.ShiftImm(5, R11, 3, true)
	f.a.Load64(R10, R8, runtime.InstanceContextTailTargetCtxOffset)
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(R11, R10)
	f.a.MovReg64(RDI, R11)
	f.a.LeaDisp(RDI, RDI, -int32(abi.TailArgsOffset))
	f.storeTailBankArgs(ft, srcSlot)

	f.emitTailFrameRelease()

	// The function's own adapter return identifies a wrapper/root context. Any
	// other return address is an internal register-ABI caller in this module; it
	// receives the fixed context record emitted below.
	f.a.Load64(RAX, RSP, 0)
	f.emitAdapterReturnAddr(RDX)
	f.a.Cmp64(RAX, RDX)
	nested := f.a.JccPlaceholder(condNE)
	f.a.Load64(RCX, RSP, 8)

	// With the target pointer context already published ahead of argument staging,
	// copy this execution's trap/fence words exactly like a non-tail cross-instance
	// call before entering the target wrapper ABI.
	copyControl := func() {
		f.a.Load64(RAX, RBX, -offTrapReentry)
		f.a.Store64(R11, -offTrapReentry, RAX)
		f.a.Load64(RAX, RBX, -offStackFence)
		f.a.Store64(R11, -offStackFence, RAX)
		f.a.Load64(RAX, RBX, -offTrapCellPtr)
		f.a.Store64(R11, -offTrapCellPtr, RAX)
	}
	copyControl()
	f.a.Load64(RAX, R8, runtime.InstanceContextTailCodeOffset)
	f.a.MovReg64(RSI, R11)
	f.a.AddRsp(16) // discard return-to-adapter and its saved results pointer
	f.a.JmpReg(RAX)

	f.a.PatchRel32(nested, f.a.Len())
	resSlots := len(ft.Results)
	if resSlots < 2 {
		resSlots = 2
	}
	csOff := 24 + resSlots*8
	frameBytes := int32((csOff + f.tailTrampolineCalleeSaveBytes() + 15) &^ 15)
	f.a.SubRsp(frameBytes)
	trampolineSite := f.a.LeaRipPlaceholder(RAX)
	f.a.Store64(RSP, 0, RAX)
	f.a.Store64(RSP, 8, RBX)
	f.a.Store64(RSP, 16, R8)
	f.emitTailTrampolineCalleeSave(int32(csOff))
	f.a.LeaDisp(RCX, RSP, 24)
	copyControl()
	f.a.Load64(RAX, R8, runtime.InstanceContextTailCodeOffset)
	f.a.MovReg64(RSI, R11)
	f.a.JmpReg(RAX)

	// The foreign wrapper stores results into the record and returns here. Restore
	// the caller's module context before its ordinary post-call continuation runs.
	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-8))
	}
	f.a.PatchRel32(trampolineSite, trampoline)
	f.a.Load64(RBX, RSP, 0)
	f.a.Load64(R10, RSP, 8)
	f.copyInstanceContext(RBX, R10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.emitTailTrampolineLoadResults(ft, 16)
	f.emitTailTrampolineCalleeRestore(int32(csOff - 8))
	f.a.AddRsp(frameBytes - 8)
	f.a.Ret()
}

// returnCallIndirect lowers the bounded indirect-tail milestone for a proven
// private immutable local funcref table. The proof is table-specific and ensures
// every non-null entry is a same-module internal register-ABI target, so after
// bounds/null/canonical-signature checks the current frame can be released and
// the entry jumped to directly. Mutable/imported/exported tables and wrapper-only
// signatures remain explicit backend rejections.
func (f *zT1Body) returnCallIndirect(r *wasm.Reader) error {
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
	if index := f.s.back(); index != nil && index.isValue() && index.st.kind == stConst && index.st.typ == mtI32 {
		if target, ok := f.constantPrivateTailTarget(typeIdx, tableIdx, uint64(uint32(index.st.cval))); ok {
			f.erase(index)
			f.stats.peep("tail-constant-private-table")
			return f.returnCallIndex(uint32(target))
		}
	}
	callerRegisterTail := sigFitsRegABI(f.ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(f.ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(f.ft))
	targetRegisterTail := sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft))
	registerTail := callerRegisterTail && targetRegisterTail
	wrapperTail := !callerRegisterTail && funcTypeSlots(ft.Params) <= abi.TailArgsSlots
	// A register-ABI caller can enter a local wrapper target through the
	// register-to-wrapper trampoline, which returns up to two results.
	registerToWrapperTail := f.opt(optRegABI) && callerRegisterTail && !targetRegisterTail &&
		funcTypeSlots(ft.Params) <= abi.TailArgsSlots && len(ft.Results) <= 2
	if !registerTail && !wrapperTail && !registerToWrapperTail {
		return fmt.Errorf("return_call_indirect: caller or type %d requires unsupported indirect tail ABI", typeIdx)
	}
	tableHint, immutableTable := f.immutableTable(tableIdx)
	if f.stagedTailDescriptors && f.importBindings != nil && (!immutableTable || !tableHint.internalEntries) {
		idxReg := f.materialize(f.popValue())
		f.canonicalizeTableOperand(idxReg, tableIdx)
		f.pinned = f.pinned.add(idxReg)
		tbl := f.allocReg(0)
		f.loadTableDescriptor(tbl, tableIdx)
		f.pinned = f.pinned.add(tbl)
		ln := f.allocReg(0)
		f.a.Load32(ln, tbl, 0)
		f.a.AluRR(0x39, idxReg, ln, f.tableAddr64(tableIdx))
		f.release(ln)
		f.trapIf(condAE, trapIndirectOOB)
		f.a.ShiftImm(4, idxReg, 5, true)
		f.a.AluRR(0x01, idxReg, tbl, true)
		f.a.Load64(idxReg, idxReg, 8+runtime.TableEntryRefSlotOffset)
		f.pinned = f.pinned.remove(tbl)
		f.release(tbl)
		f.pinned = f.pinned.remove(idxReg)
		f.pushReg(idxReg, mtI64)
		return f.returnCallRefType(typeIdx, "tail-indirect")
	}
	if !immutableTable {
		return fmt.Errorf("return_call_indirect: table %d is not a private immutable local funcref table", tableIdx)
	}
	f.stats.call("tail-indirect")
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_indirect: type %d exceeds bounded native identity", typeIdx)
	}

	idxReg := f.materialize(f.popValue())
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)
	ln := f.allocReg(0)
	f.a.Load32(ln, tbl, 0)
	f.a.AluRR(0x39, idxReg, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB)

	f.a.ShiftImm(4, idxReg, 5, true)
	f.a.AluRR(0x01, idxReg, tbl, true)
	f.pinned = f.pinned.remove(tbl)
	f.release(tbl)
	code := f.allocReg(0)
	f.a.Load64(code, idxReg, 8)
	f.a.TestSelf(code, true)
	f.trapIf(condE, trapIndirectOOB)
	if tableHint.typed && tableHint.typeKey == canon {
		f.stats.peep("immutable-table-type-check-elide")
	} else {
		f.checkCallType(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code))
	}
	home := f.allocReg(maskOf(idxReg, code))
	f.a.Load64(home, idxReg, 8+runtime.TableEntryHomeLinMemOffset)
	kind := f.descriptorEntryKind(home, maskOf(idxReg, code, home))
	f.stripDescriptorHomeTags(home)
	if registerTail {
		f.a.AluRI(cmpDigit, kind, int32(abi.FuncRefInternalTagValue), true)
	} else {
		f.a.AluRI(cmpDigit, kind, int32(abi.FuncRefLocalWrapperTagValue), true)
	}
	f.trapIf(condNE, trapTailUnsupported)
	f.a.Cmp64(home, RBX)
	f.trapIf(condNE, trapTailUnsupported)
	f.release(kind)
	f.release(home)
	f.pinned = f.pinned.remove(idxReg)
	f.release(idxReg)

	// The basedata scratch survives frame teardown and is not an argument bank.
	// Reload after staging avoids reserving an argument register for the indirect
	// code pointer. Register tails jump to internal entries; wrapper tails marshal
	// through the fixed per-instance argument bank and jump to offset-0 entries.
	f.a.Store64(RBX, -int32(offSpillRegion), code)
	f.release(code)
	if registerTail {
		f.emitTailRegisterJump(ft, func() {
			f.a.Load64(RSI, RBX, -int32(offSpillRegion))
			f.a.JmpReg(RSI)
		})
	} else if registerToWrapperTail {
		f.emitTailRegisterToWrapperJump(ft, func() {
			f.a.Load64(RAX, RBX, -int32(offSpillRegion))
			f.a.JmpReg(RAX)
		})
	} else {
		f.emitTailWrapperJumpVia(ft, func() {
			f.a.Load64(RAX, RBX, -int32(offSpillRegion))
			f.a.JmpReg(RAX)
		})
	}
	f.unreachable = true
	return nil
}

// callIndirect lowers call_indirect: bounds-check the table index, verify the
// entry's canonical type key, reject a null entry, then call the entry's code
// pointer via the wrapper ABI. Table layout matches the runtime (32-byte entries;
// +8 code ptr, +16 type key) with the descriptor pointer at [linMem-offTablePtr].
func (f *zT1Body) callIndirect(r *wasm.Reader) error {
	f.stats.call(callKindIndirect)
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
		return fmt.Errorf("call_indirect: bad type %d", typeIdx)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("call_indirect: type %d exceeds bounded native identity", typeIdx)
	}
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return fmt.Errorf("call_indirect: bad table %d", tableIdx)
	}
	table64 := tt.Limits.Addr64

	f.materializePendingTraps()
	idxReg := f.materialize(f.popValue()) // table32 uses i32; table64 uses full i64
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
	}
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)

	ln := f.allocReg(0)
	f.a.Load32(ln, tbl, 0) // bounded table length; the 32-bit load zero-extends for table64
	f.a.AluRR(0x39, idxReg, ln, table64)
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB) // idx >= length → cold stub

	// 64-bit pointer arithmetic: entry address = tbl + idx*32 (TableEntryBytes).
	f.a.ShiftImm(4, idxReg, 5, true)   // idx *= 32
	f.a.AluRR(0x01, idxReg, tbl, true) // idx += tbl
	f.pinned = f.pinned.remove(tbl)
	f.release(tbl)

	// Entry fields (folding the 8-byte descriptor header): +8 code, +16 type key,
	// +24 home linMem. Check null (uninitialized element) BEFORE the signature so a
	// zero-initialized entry traps as an empty slot, not a type mismatch.
	code := f.allocReg(0)
	f.a.Load64(code, idxReg, 8) // entry code ptr (offset-0 entry)
	f.a.TestSelf(code, true)
	f.trapIf(condE, trapIndirectOOB) // null entry

	tableHint, immutableTable := f.immutableTable(tableIdx)
	if f.gcTypeSubtypingRefTest {
		f.pinned = f.pinned.add(code)
		identity := f.allocReg(maskOf(idxReg, code))
		f.a.Load64(identity, idxReg, 8+runtime.TableEntryRefSlotOffset)
		f.emitLocalFunctionSubtypeIdentityCheck(identity, typeIdx, false, false, trapIndirectSig)
		f.release(identity)
		f.pinned = f.pinned.remove(code)
	} else if immutableTable && tableHint.typed && tableHint.typeKey == canon {
		// A uniformly-typed immutable table cannot hold a mismatched signature.
		f.stats.peep("immutable-table-type-check-elide")
	} else {
		f.checkCallType(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code))
	}

	// With one private local immutable table and no function imports, every non-null
	// entry is necessarily a same-module internal entry. Skip loading its home
	// pointer, testing the internal-entry tag, and emitting the wrapper/cross-instance
	// fork; the OOB/null/type checks above are still required and remain on the hot
	// path. A monomorphic table (single target) collapses to a direct call.
	v6RegCall := f.gcV6ABI && sigFitsV6RefRegABI(ft)
	directRegisterCall := sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m))
	descriptorRegisterCall := f.opt(optRegABI) && ((sigFitsRegABI(ft) && (sigIsIntOnly(ft) || len(ft.Results) <= 1)) || (f.stagedTailDescriptors && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft, f.m))) || v6RegCall)
	if immutableTable && f.opt(optRegABI) && tableHint.monomorphicTarget >= 0 && directRegisterCall {
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
		f.release(code)
		f.stats.peep("monomorphic-call-indirect")
		var returnOffset uint32
		if sigIsIntOnly(ft) {
			returnOffset = f.emitRegisterCallVia(ft, -1, tableHint.monomorphicTarget, regNone)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(ft, tableHint.monomorphicTarget, regNone)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		return nil
	}
	// Ordinary local integer descriptors may publish either FuncRefEntryInternal
	// or FuncRefEntryLocalWrapper (when local funcrefs may escape through exports
	// or globals). Always dispatch through descriptorRegisterCall below so both
	// internal fast-path entries and local wrapper entries work without trapping.
	_ = immutableTable

	home := f.allocReg(maskOf(idxReg, code))
	f.a.Load64(home, idxReg, 24) // entry home linMem base
	if descriptorRegisterCall {
		// Local function descriptors may point directly at the internal register-
		// ABI entry and tag bit 63 of homeLinMem. Split that fast path before the
		// wrapper/cross-instance lowering and defer canonical/context loads into
		// the cold wrapper arm.
		roots := f.rootsBottomToTop()
		types := f.tmpCallTypes[:0]
		for _, root := range roots {
			t := root.st.typ
			if root.isDeferred() && root.valueType() != mtNone {
				t = root.valueType()
			}
			types = append(types, t)
		}
		f.tmpCallTypes = types
		rootGCRoots := f.gcFramePrefixRoots(roots, len(roots))
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		f.flush()
		// flush() clears f.pinned via setDepthTypesWithGCRoots; restore pins for
		// the live descriptor registers used below.
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		savedLocals := append(f.tmpSavedLocals[:0], f.locals...)
		f.tmpSavedLocals = savedLocals
		kind := f.descriptorEntryKind(home, maskOf(code, home, idxReg))
		f.a.AluRI(cmpDigit, kind, int32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.JccPlaceholder(condNE)
		f.a.MovReg64(kind, home)
		f.stripDescriptorHomeTags(kind)
		f.a.Cmp64(kind, RBX)
		wrapperForeign := f.a.JccPlaceholder(condNE)
		f.release(kind)
		f.pinned = f.pinned.remove(home).remove(idxReg)
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(ft, -1, code)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		fastLocals := append(f.tmpFastLocals[:0], f.locals...)
		f.tmpFastLocals = fastLocals
		done := f.a.JmpPlaceholder()

		f.a.PatchRel32(wrapper, f.a.Len())
		f.a.PatchRel32(wrapperForeign, f.a.Len())
		f.locals = append(f.locals[:0], savedLocals...)
		f.setDepthTypesWithGCRoots(types, rootGCRoots)
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		targetContext := idxReg
		f.a.Load64(targetContext, targetContext, 32)
		f.a.TestSelf(targetContext, true)
		f.trapIf(condE, trapIndirectOOB)
		f.a.Load64(targetContext, targetContext, runtime.FuncRefContextOffset)
		f.a.TestSelf(targetContext, true)
		f.trapIf(condE, trapIndirectOOB)
		f.a.Store64(RBX, -int32(offSpillRegion), code)
		f.pinned = f.pinned.remove(code)
		f.release(code)
		kindW := f.descriptorEntryKind(home, maskOf(home, targetContext))
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kindW, home)
		f.release(kindW)
		f.pinned = f.pinned.remove(home).remove(targetContext)
		sameReturn, crossReturn := f.emitIndirectCallHomeAware(ft, home, targetContext)
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(sameReturn, 0, rootOffsets)
			f.gcFrameRoots.RecordCallsite(crossReturn, 64, rootOffsets)
		}
		f.reconcileWrapperCallLocals(fastLocals)
		f.a.PatchRel32(done, f.a.Len())
		return nil
	}
	canonical := f.allocReg(maskOf(idxReg, code, home))
	f.a.Load64(canonical, idxReg, 32) // canonical descriptor pointer
	f.a.TestSelf(canonical, true)
	f.trapIf(condE, trapIndirectOOB)
	targetContext := f.allocReg(maskOf(idxReg, code, home, canonical))
	f.a.Load64(targetContext, canonical, runtime.FuncRefContextOffset)
	f.a.TestSelf(targetContext, true)
	f.trapIf(condE, trapIndirectOOB)
	f.release(canonical)
	f.pinned = f.pinned.remove(idxReg)
	f.release(idxReg)

	// Stash the code ptr in linMem scratch so it survives the call staging.
	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.a.Store64(RBX, -int32(offSpillRegion), code)
	f.release(code)

	sameReturn, crossReturn := f.emitIndirectCallHomeAware(ft, home, targetContext)
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(sameReturn, 0, rootOffsets)
		f.gcFrameRoots.RecordCallsite(crossReturn, 64, rootOffsets)
	}
	return nil
}

// emitIndirectCallHomeAware makes the indirect call to the code ptr stashed at
// [linMem-offSpillRegion], running the funcref in its home instance's context.
// homeReg holds the entry's home linMem base and targetContextReg identifies its
// owning instance. Matching caller/target contexts take the plain frameless
// wrapper path, even when memory aliases are possible. Otherwise preserve the caller's
// whole-module-invariant registers (RBX, R12-R15), copy the per-execution control
// words caller→callee, and enter the callee's offset-0 entry with RSI = its linMem
// (the same context-swap as emitCrossInstanceCall, selected at run time).
func (f *zT1Body) emitIndirectCallHomeAware(ft *wasm.CompType, homeReg, targetContextReg Reg) (sameReturn, crossReturn uint32) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.tmpTypes[:0]
	slotOf := f.tmpStackSlots[:0]
	slotTop := 0
	for _, root := range roots {
		typ := root.st.typ
		if root.isDeferred() && root.valueType() != mtNone {
			typ = root.valueType()
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.tmpTypes = types
	f.tmpStackSlots = slotOf
	belowTypes := f.tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	// Stash the home linear-memory and target-context pointers above the results.
	// The frame is stable during the frameless call, so both survive arg staging
	// and the cross-instance path's RSP changes. Reserve the whole scratch range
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
	f.a.Store64(RSP, f.spillOff(homeSlot), homeReg)
	f.a.Store64(RSP, f.spillOff(targetContextSlot), targetContextReg)
	f.release(homeReg)
	f.release(targetContextReg)

	oldSpillFloor := f.spillFloor
	if scratchEnd > f.spillFloor {
		f.spillFloor = scratchEnd
	}
	f.flushWrapper() // args → canonical slot-width slots
	f.spillFloor = oldSpillFloor
	f.storePinnedGlobals(false)      // value-pinned globals → cells
	f.storeModuleGlobals(RAX)        // same-instance callee's offset-0 prologue reloads from cells
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.spillAllLocalsForCall()
	f.a.LeaRsp(RDI, argOff)                 // args = &first arg slot
	f.a.LeaRsp(RCX, f.spillOff(resultSlot)) // results = &slot top

	f.a.Load64(R11, RSP, f.spillOff(homeSlot))          // target home linMem
	f.a.Load64(R10, RSP, f.spillOff(targetContextSlot)) // target instance context
	f.a.Load64(R9, RBX, -offFuncRefDescPtr)
	f.a.Load64(R9, R9, runtime.FuncRefContextOffset) // caller instance context
	f.a.Cmp64(R10, R9)
	jne := f.a.JccPlaceholder(condNE)
	// Same instance: RSI = caller linMem, call the entry directly.
	f.a.MovReg64(RSI, RBX)
	if regallocCheckEnabled {
		// A same-instance callee still clobbers immutable register caches.
		f.checkCallClobber()
	}
	f.a.CallMem(RBX, -int32(offSpillRegion))
	sameReturn = uint32(len(f.a.B))
	jdone := f.a.JmpPlaceholder()
	// Cross-instance: preserve the caller's invariants (+ one alignment pad), copy
	// the control words caller→callee, enter with RSI = callee linMem, then restore.
	f.a.PatchRel32(jne, f.a.Len())
	f.a.Push(RBX)
	f.a.Push(R12)
	f.a.Push(R13)
	f.a.Push(R14)
	f.a.Push(R15)
	f.a.Push(RAX) // alignment pad
	f.a.Push(R9)
	f.a.Push(R10) // alignment pad + preserves the caller-context pair
	f.copyInstanceContext(R11, R10)
	f.a.Load64(RAX, RBX, -offTrapReentry)
	f.a.Store64(R11, -offTrapReentry, RAX)
	f.a.Load64(RAX, RBX, -offStackFence)
	f.a.Store64(R11, -offStackFence, RAX)
	f.a.Load64(RAX, RBX, -offTrapCellPtr)
	f.a.Store64(R11, -offTrapCellPtr, RAX)
	f.a.MovReg64(RSI, R11)
	if regallocCheckEnabled {
		// This runtime arm has its own call boundary; preserving the caller's
		// instance registers does not preserve immutable value caches.
		f.checkCallClobber()
	}
	f.a.CallMem(RBX, -int32(offSpillRegion)) // RBX unchanged by the pushes
	crossReturn = uint32(len(f.a.B))
	f.a.Pop(R10)
	f.a.Pop(R9)
	f.a.Pop(RAX)
	f.a.Pop(R15)
	f.a.Pop(R14)
	f.a.Pop(R13)
	f.a.Pop(R12)
	f.a.Pop(RBX)
	f.copyInstanceContext(RBX, R9)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals() // cross-instance callee may have written shared global cells
	f.a.PatchRel32(jdone, f.a.Len())

	f.reloadAllLocalsForCall()
	f.derivePinnedGlobals()

	// Pop the args and publish results without imposing a physical-register
	// arity limit on legal multi-value signatures.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
	return sameReturn, crossReturn
}

// emitWrapperCall sets up the wrapper ABI registers (RDI=args, RCX=results,
// RSI=linMem, RDX=trap), runs emitCall, and loads the results back onto the
// operand stack. Frameless: the wrapper argument and result buffers are the
// operand SPILL SLOTS themselves — after the flush, the p arguments already sit
// contiguously and in order at their canonical spill slots (exactly the wrapper
// ABI layout the callee's prologue reads), and the results land in free slots
// just above the current operand slot top. So there is no separate native-stack
// buffer and no transient SubRsp/AddRsp — RSP stays put for the whole call.
func (f *zT1Body) emitWrapperCall(ft *wasm.CompType, emitCall func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.tmpTypes[:0]
	slotOf := f.tmpStackSlots[:0]
	slotTop := 0
	for _, root := range roots {
		typ := root.st.typ
		if root.isDeferred() && root.valueType() != mtNone {
			typ = root.valueType()
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.tmpTypes = types
	f.tmpStackSlots = slotOf
	belowTypes := f.tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	f.flushWrapper()            // all operands to canonical slots; args start at slotOf[d-p]
	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call
	f.storeModuleGlobals(RAX)   // wrapper callee's offset-0 prologue reloads from the cells

	// Reserve result slots above the full slot-width operand area, including v128 args.
	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	// Store dirty pinned locals BEFORE the call-setup writes below: a pinned
	// local may live in RDI/RSI (clobbered by the setup itself), not just in a
	// callee-clobbered register. Lazy reload on the next read — WARP's STACK_REG.
	f.spillAllLocalsForCall()
	f.a.LeaRsp(RDI, argOff)                 // args = &first arg slot
	f.a.LeaRsp(RCX, f.spillOff(resultSlot)) // results = &slot top
	f.a.MovReg64(RSI, RBX)                  // linMem (kept in RBX); trap ptr lives in basedata
	emitCall()

	// No post-call trap check: a callee trap unwinds the whole native call tree
	// in one jump (emitTrap's handler-jump back to enterNative), so control never
	// returns here with *trap set.
	f.reloadAllLocalsForCall() // non-STACK_REG model only
	f.derivePinnedGlobals()    // reload value-pinned globals: the callee may have changed the shared cell

	// Pop the args and publish results without imposing a physical-register
	// arity limit on legal multi-value signatures.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
}

// Compute the argument prefix before flush reuses the operand-root scratch.
func tailArgumentStartSlot(roots []*elem, params int) int {
	slot := 0
	for _, root := range roots[:len(roots)-params] {
		slot += rootMachineType(root).stackSlots()
	}
	return slot
}

var directReferenceABIEnabled = true

// directReferenceRegABI admits only ordinary local reference calls. Dynamic
// calls and functions that own source tails retain wrapper bodies. EH modules
// keep their existing entry/return contracts. Wrapper adapters terminate native root scans, so only
// private direct-only targets may acquire a new internal entry. A reference pair
// needs a separate result-capture proof.
func (f *zT1Fn) directReferenceRegABI(localIdx int, ft *wasm.CompType) bool {
	if !(buildfeatures.ReferenceTypes != 0 && f.opt(optDirectReferenceABI)) || f.moduleEH ||
		localIdx < 0 || localIdx >= len(f.referenceWrapperTargets) || f.referenceWrapperTargets[localIdx] ||
		!sigFitsDirectReferenceRegABI(ft) {
		return false
	}
	return true
}

func sigFitsDirectReferenceRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 || !sigFitsTypedReferenceRegABI(ft) {
		return false
	}
	for _, typ := range ft.Params {
		if typ.Kind() == wasm.ValRef {
			return true
		}
	}
	return len(ft.Results) == 1 && ft.Results[0].Kind() == wasm.ValRef
}

// Keep source reachability separate from emitted adapters. Compact adapter and
// trap-body sharing must see every actual adapter as a layout boundary.
func directReferenceHostAdapters(m *wasm.Module, hints []funcHints, policy CodegenPolicy, wrappers []bool) []bool {
	if !policy.EnabledOption(optRegABI) || !(buildfeatures.ReferenceTypes != 0 && policy.EnabledOption(optDirectReferenceABI)) {
		return wrappers
	}
	emitted := wrappers
	copied := false
	for i, reachable := range wrappers {
		if reachable || hints[i].flags.has(hintModuleEH) {
			continue
		}
		ft, ok := m.LocalFuncType(i)
		if !ok || !sigFitsDirectReferenceRegABI(ft) {
			continue
		}
		if !copied {
			emitted = append([]bool(nil), wrappers...)
			copied = true
		}
		emitted[i] = true
	}
	return emitted
}

// Globals. Each instance holds a globals slot-array pointer in basedata at
// [linMem - GlobalsPtrOffset]; entry x is an 8-byte pointer to global x's cell.
// Scalar globals use an 8-byte cell (i32/f32 in the low half); v128 globals use
// a 16-byte cell. Matches src/core/encoder/amd64's layout against this runtime.

// globalCellPtr returns a register holding &global[x]'s cell (the pointer at
// [[RBX-GlobalsPtrOffset] + x*8]), caching it across a straight-line run. Both the
// array base and each cell pointer are loop-invariant, so a hot global reloads
// neither after its first access: the value load/store then reads/writes [cellReg]
// directly. Single-entry — a different global evicts the previous one. The pinned
// register is allocated clear of the div/shift fixed-role registers RAX/RCX/RDX
// (clobbered without consulting the operand model). Invalidated at every flush, so
// it never spans a call or control-flow boundary; the pointer never changes, so
// re-deriving it after a boundary is always correct.
func (f *zT1Body) globalCellPtr(x uint32) Reg {
	if f.globalCellReg != regNone && f.globalCellIdx == x {
		return f.globalCellReg
	}
	f.invalidateGlobalsCache() // evict a stale cell for a different global
	r := f.allocReg(maskOf(RAX, RCX, RDX))
	f.a.Load64(r, RBX, -int32(abi.GlobalsPtrOffset)) // r = slot array (base), used transiently
	if directOff, ok := irLocalGlobalCellOffset(f.m, x); ok {
		f.a.LeaDisp(r, r, directOff) // r = &global[x] (inline cell, no 2nd load!)
	} else {
		f.a.Load64(r, r, int32(x*8)) // r = &global[x]
	}
	f.pinned = f.pinned.add(r)
	f.globalCellReg, f.globalCellIdx = r, x
	if regallocCheckEnabled {
		checkGlobalCell(f.zT1Fn)
	}
	return r
}

// invalidateGlobalsCache drops the cached global cell pointer (unpins its
// register). Called from flush, so the cache never spans a call/control boundary.
func (f *zT1Fn) invalidateGlobalsCache() {
	if f.globalCellReg != regNone {
		f.pinned = f.pinned.remove(f.globalCellReg)
		f.globalCellReg = regNone
		if regallocCheckEnabled {
			checkGlobalCell(f)
		}
	}
}

// pinnedGlobalValueReg returns the register holding global x's live value, when x
// is value-pinned (a hot mutable int global in a call-free function). See
// assignPinnedLocals / loadPinnedGlobals / storePinnedGlobals.
func (f *zT1Body) pinnedGlobalValueReg(x uint32) (Reg, bool) {
	if int(x) < len(f.globalReg) {
		if reg := globalRegValue(f.globalReg[x]); reg != regNone {
			return reg, true
		}
	}
	return regNone, false
}

func (f *zT1Body) globalGet(r *wasm.Reader) error {
	x, err := r.U32()
	if err != nil {
		return err
	}
	return f.globalGetIndex(x)
}

func (f *zT1Body) globalGetIndex(x uint32) error {
	gt, ok := f.globalType(x)
	if !ok {
		return fmt.Errorf("amd64: unknown global %d", x)
	}
	gtv := wasm.GlobalValueType(gt)
	// Value-pinned (int) global: the current value already lives in a register.
	// Push a borrowed reference (WARP liftToRegInPlace) — no copy, no memory access
	// at all — kept sound by realize-on-set (realizeGlobalRefs) and by flush/
	// flushBelow materializing it before a call or control-flow boundary.
	if reg, ok := f.pinnedGlobalValueReg(x); ok {
		typ := mtI32
		if wasm.EqualValType(gtv, wasm.I64) {
			typ = mtI64
		}
		f.pushValue(storage{kind: stGlobReg, typ: typ, reg: reg, aux: x})
		return nil
	}
	cell := f.globalCellPtr(x) // cached, pinned — read the value into a separate reg
	switch {
	case wasm.EqualValType(gtv, wasm.I64) || gtv.Kind() == wasm.ValRef:
		dst := f.allocReg(maskOf(cell))
		f.a.Load64(dst, cell, 0)
		value := f.pushReg(dst, mtI64)
		f.setStackGCRoot(value, gcFrameRefType(f.m, gtv))
	case wasm.EqualValType(gtv, wasm.I32):
		dst := f.allocReg(maskOf(cell))
		f.a.Load32(dst, cell, 0) // low half of the 8-byte cell
		f.pushReg(dst, mtI32)
	case wasm.EqualValType(gtv, wasm.F32) || wasm.EqualValType(gtv, wasm.F64):
		f64 := wasm.EqualValType(gtv, wasm.F64)
		xmm := f.allocFReg(0)
		f.a.FLoadDisp(xmm, cell, 0, f64)
		f.pushFReg(xmm, mtOf2(f64))
	case wasm.EqualValType(gtv, wasm.V128):
		xmm := f.allocFReg(0)
		f.mov128LoadDisp(xmm, cell, 0)
		f.pushVReg(xmm)
	default:
		return fmt.Errorf("amd64: global.get type %s not yet supported (global %d)", gtv, x)
	}
	return nil
}

// realizeGlobalRefs forces any pending operand-stack references to value-pinned
// global x into registers before x's register is overwritten, mirroring
// realizeLocalRefs. skipFrom (non-nil) marks the base of the value-being-set's
// valent block for an in-place self-update (`global.set $x (binop (global.get
// $x) …)`): refs to x inside that block are consumed directly into x's register
// by condenseInto, so realizing them here would force a wasteful copy-out +
// copy-back. Refs BELOW it still need x's pre-set value and are realized.
func (f *zT1Body) realizeGlobalRefs(x uint32, skipFrom *elem) {
	for e := f.s.next(f.s.head); e != f.s.head; {
		if e == skipFrom {
			break
		}
		next := f.s.next(e)
		switch {
		case e.isValue() && e.st.kind == stGlobReg && e.st.aux == x:
			f.materialize(e)
		case e.isDeferred() && f.s.subtreeRefsGlobal(e, x):
			f.condense(e, regNone)
		}
		e = next
	}
}

// subtreeRefsGlobal reports whether the valent block rooted at e reads
// value-pinned global x.
func (s *stack) subtreeRefsGlobal(e *elem, x uint32) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return e.st.kind == stGlobReg && e.st.aux == x
	}
	if e.isDeferred() {
		return s.subtreeRefsGlobal(s.child0(e), x) || s.subtreeRefsGlobal(s.child1(e), x)
	}
	return false
}

func (f *zT1Body) globalSet(r *wasm.Reader) error {
	x, err := r.U32()
	if err != nil {
		return err
	}
	return f.globalSetIndex(x)
}

func (f *zT1Body) globalSetIndex(x uint32) error {
	f.invalidateBoundsCertFor(2, x)
	gt, ok := f.globalType(x)
	if !ok {
		return fmt.Errorf("amd64: unknown global %d", x)
	}
	f.materializePendingTraps()
	gtv := wasm.GlobalValueType(gt)
	if wasm.EqualValType(gtv, wasm.V128) {
		xmm := f.materializeV128(f.popValue())
		f.fpinned = f.fpinned.add(xmm)
		cell := f.globalCellPtr(x) // cached, pinned
		f.mov128StoreDisp(cell, 0, xmm)
		f.fpinned = f.fpinned.remove(xmm)
		f.releaseF(xmm)
		return nil
	}
	if wasm.EqualValType(gtv, wasm.F32) || wasm.EqualValType(gtv, wasm.F64) {
		f64 := wasm.EqualValType(gtv, wasm.F64)
		xmm := f.materializeF(f.popValue())
		f.fpinned = f.fpinned.add(xmm)
		cell := f.globalCellPtr(x) // cached, pinned
		f.a.FStoreDisp(cell, 0, xmm, f64)
		f.fpinned = f.fpinned.remove(xmm)
		f.releaseF(xmm)
		return nil
	}
	// Value-pinned (int) global: compute the new value straight into its register
	// (no memory write here — the coherent write-back to the cell happens once at the
	// function epilogue, since value-pinning is only used in call-free functions).
	if reg, ok := f.pinnedGlobalValueReg(x); ok {
		e := f.s.back()
		// In-place self-update `global.set $x (binop (global.get $x) …)`: let
		// condenseInto consume the top expression straight into x's register instead
		// of pre-copying its (global.get $x) operand (mirrors setLocal's skipFrom).
		var skipFrom *elem
		if e != nil && e.isDeferred() && isBinALU(e.deferredOp()) {
			skipFrom = f.s.baseOfValentBlock(e)
		}
		f.realizeGlobalRefs(x, skipFrom)
		f.condenseInto(e, reg)
		f.release(reg)
		f.erase(e)
		f.globalReg[x] |= globalRegDirty
		return nil
	}
	rg := f.materialize(f.popValue())
	f.pinned = f.pinned.add(rg)
	cell := f.globalCellPtr(x) // cached, pinned (rg excluded)
	switch {
	case wasm.EqualValType(gtv, wasm.I64) || gtv.Kind() == wasm.ValRef:
		if f.gcV6ABI && v6ValTypeNeedsGlobalBarrier(f.m, gtv) {
			f.emitV6GlobalSetBarrier(cell)
		}
		f.a.Store64(cell, 0, rg)
	case wasm.EqualValType(gtv, wasm.I32):
		f.a.Store32(cell, 0, rg)
	default:
		f.pinned = f.pinned.remove(rg)
		f.release(rg)
		return fmt.Errorf("amd64: global.set type %s not yet supported (global %d)", gtv, x)
	}
	f.pinned = f.pinned.remove(rg)
	f.release(rg)
	return nil
}

const (
	maxTailInstructionRecipeNodes = 128
	maxTailInstructionRecipeWork  = 256
	maxTailInstructionRecipeDepth = 32
)

// tailInstructionRecipeEligible bounds newly native imported tail recipes. The
// ordinary AMD64 call path keeps its existing admission. This limits the tree
// emitted from a recipe DAG. Shared parents can otherwise multiply a small
// recipe into large code.
// Prepared nodes are topological; fixed arrays keep this check allocation-free.
func tailInstructionRecipeEligible(custom railcore.CustomInstruction) bool {
	if len(custom.Nodes) == 0 || len(custom.Nodes) > maxTailInstructionRecipeNodes || custom.Output < 0 || custom.Output >= len(custom.Nodes) {
		return false
	}
	var work [maxTailInstructionRecipeNodes]uint16
	var depth [maxTailInstructionRecipeNodes]uint8
	for id, node := range custom.Nodes {
		count, height := uint32(1), uint8(1)
		var children [3]int
		n := 0
		switch node.Op {
		case railcore.CustomInstructionInput, railcore.CustomInstructionConst:
		case railcore.CustomInstructionNot, railcore.CustomInstructionIsZero:
			children[0], n = node.A, 1
		case railcore.CustomInstructionSelect:
			children, n = [3]int{node.A, node.B, node.C}, 3
		default:
			if node.Op < railcore.CustomInstructionAdd || node.Op > railcore.CustomInstructionGeS {
				return false
			}
			children[0], children[1], n = node.A, node.B, 2
		}
		for _, child := range children[:n] {
			if child < 0 || child >= id {
				return false
			}
			count += uint32(work[child])
			if depth[child]+1 > height {
				height = depth[child] + 1
			}
		}
		if count > maxTailInstructionRecipeWork || height > maxTailInstructionRecipeDepth {
			return false
		}
		work[id], depth[id] = uint16(count), height
	}
	return true
}

func combinedAMD64Requirements(features shared.AMD64Features, bmi2 bool, bitCount uint8) uint32 {
	features |= shared.AMD64BitCountRequirements(bitCount)
	if bmi2 {
		features |= shared.AMD64BMI2
	}
	return uint32(features)
}

func (f *zT1Body) markGCReference(e *elem) {
	if e != nil && e.isValue() {
		e.st.setGCRoot(true)
		if f.s != nil && e.st.hasLogicalRoot() {
			f.s.hasGCRoots = true
		}
	}
}

func (f *zT1Body) markTopGCReference() { f.markGCReference(f.s.back()) }

func (f *zT1Body) setStackGCRoot(e *elem, root bool) {
	if e == nil {
		return
	}
	e.st.setGCRoot(root)
	if root && e.isValue() && e.st.hasLogicalRoot() && f.s != nil {
		f.s.hasGCRoots = true
	}
}

// Stack values that alias mutable module state (locals/globals) are realized
// before that state is overwritten by scanning the operand stack directly
// (realizeLocalRefs in driver.go, realizeGlobalRefs in globals.go). Those scans
// are the only consumers, and they read each elem's storage, not any auxiliary
// index — so no separate occurrence map is kept. The stack is shallow, so the
// scan is cheap; a per-key map only added hashing + linked-list maintenance on
// every push/pop/replace with no reader on the other side.

func (f *zT1Fn) replaceStorage(e *elem, st storage) {
	f.s.forgetSpill(e)
	f.s.canonicalSlots = false
	// Replacements move the same semantic value between registers, locals, and
	// spills. Preserve collector-root identity; raw resolved addresses live in
	// separate function state and are never copied here.
	st.setGCRoot(st.hasGCRoot() || e.st.hasGCRoot())
	st.setLogicalRoot(e.st.hasLogicalRoot())
	if st.hasGCRoot() && st.hasLogicalRoot() {
		f.s.hasGCRoots = true
	}
	if st.typ == mtCustom {
		st.cval = e.st.cval
	}
	e.st = st
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
	if e.prev != 0 && e.next != 0 {
		if st.kind == stMemRef {
			// A replacement can introduce a guard-backed load inside the
			// previously checked prefix. Appended values need no reset.
			f.s.pendingPrefix = nil
		}
		f.s.recordStorageEffects(st)
		f.s.noteSpill(st)
	}
}

func (f *zT1Body) pushValue(st storage) *elem {
	e := f.s.pushValue(st)
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources && st.kind == stMemRef {
		f.rememberProfileNode(e)
	}
	return e
}

func (f *zT1Body) erase(e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	f.s.clearElemCold(e)
	f.s.erase(e)
}

const (
	offFuncRefDescPtr    = abi.FuncRefDescPtrOffset
	offPassiveElemPtr    = abi.PassiveElemPtrOffset
	offTableDirPtr       = abi.TableDirPtrOffset
	offImportDispatchPtr = abi.ImportDispatchPtrOffset
	offGlobalsPtr        = abi.GlobalsPtrOffset
)

func readSingleTableIndex(r *wasm.Reader) (uint32, error) {
	return r.U32()
}

func readTablePairIndexes(r *wasm.Reader) (uint32, uint32, error) {
	idx0, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	idx1, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	return idx0, idx1, nil
}

func (f *zT1Fn) loadTableDescriptor(dst Reg, tableIdx uint32) {
	if tableIdx == 0 {
		f.a.Load64(dst, RBX, -int32(offTablePtr))
		return
	}
	f.a.Load64(dst, RBX, -int32(offTableDirPtr))
	f.a.Load64(dst, dst, int32(tableIdx*8))
}

func (f *zT1Body) tableEntryAddr(dst, tbl Reg) {
	f.a.ShiftImm(4, dst, 5, true)
	f.a.Add64(dst, tbl)
	f.a.LeaDisp(dst, dst, 8)
}

// tableIsExternref retains its historical name but reports every exact staged
// 8-byte compact-reference table. Externref tokens, i31 immediates, and the
// hash-pinned anyref/i31 table product share the scalar entry path; funcref
// descriptors remain 32 bytes.
func (f *zT1Body) tableIsExternref(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	heap := tt.Ref.Heap()
	if heap.Kind() == wasm.HeapTypeIndex {
		sub, ok := f.stagedGCType(heap.Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() {
		return wasm.EqualValType(wasm.RefVal(tt.Ref), wasm.ExternRef)
	}
	if heap.Kind() != wasm.HeapAbs {
		return false
	}
	switch heap.Abs() {
	case wasm.HeapExtern, wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
		return true
	case wasm.HeapNoExtern, wasm.HeapExn, wasm.HeapNoExn:
		// The runtime allocates and initializes these tables with 8-byte
		// entries (elemEntryBytes); a 32-byte descriptor stride would write
		// past the table storage.
		return true
	default:
		return false
	}
}

// tableIsCompactNonGCRef reports the compact exception and nullexternref
// tables, which never take the GC object helper paths.
func (f *zT1Body) tableIsCompactNonGCRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok || tt.Ref.Exact() || tt.Ref.Heap().Kind() != wasm.HeapAbs {
		return false
	}
	switch tt.Ref.Heap().Abs() {
	case wasm.HeapNoExtern, wasm.HeapExn, wasm.HeapNoExn:
		return true
	default:
		return false
	}
}

func (f *zT1Body) tableIsGCObjectRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	heap := tt.Ref.Heap()
	if heap.Kind() == wasm.HeapTypeIndex {
		sub, ok := f.stagedGCType(heap.Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() {
		return false
	}
	if heap.Kind() != wasm.HeapAbs {
		return false
	}
	switch heap.Abs() {
	case wasm.HeapAny, wasm.HeapEq, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
		return true
	default:
		return false
	}
}

func (f *zT1Body) tableAddr64(tableIdx uint32) bool {
	if buildfeatures.Table64 == 0 {
		return false
	}
	tt, ok := f.m.TableType(tableIdx)
	return ok && tt.Limits.Addr64
}

// canonicalizeTableOperand establishes the consuming-side table32 invariant:
// every logical i32 is zero-extended before native-width address arithmetic,
// scaling, comparisons, or loop counts. Producers (notably host result slots)
// are allowed to leave arbitrary bits above bit 31.
func (f *zT1Body) canonicalizeTableOperand(reg Reg, tableIdx uint32) {
	if !f.tableAddr64(tableIdx) {
		f.a.MovRegReg32(reg, reg)
	}
}

func (f *zT1Body) typedTableEntryAddr(dst, tbl Reg, tableIdx uint32) {
	if !f.tableIsExternref(tableIdx) {
		f.tableEntryAddr(dst, tbl)
		return
	}
	f.a.ShiftImm(4, dst, 3, true)
	f.a.Add64(dst, tbl)
	f.a.LeaDisp(dst, dst, 8)
}

// entryStrideShift is the log2 of the per-entry byte stride: externref entries
// are 8 bytes (shift 3), funcref descriptor entries are 32 bytes (shift 5).
func entryStrideShift(externref bool) byte {
	if externref {
		return 3
	}
	return 5
}

func (f *zT1Body) entryArrayAddr(dst, base Reg, externref bool) {
	f.a.ShiftImm(4, dst, entryStrideShift(externref), true)
	f.a.Add64(dst, base)
}

func (f *zT1Body) tableSize(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.a.Load32(tbl, tbl, 0)
	if f.tableAddr64(tableIdx) {
		f.pushReg(tbl, mtI64)
	} else {
		f.pushReg(tbl, mtI32)
	}
	return nil
}

func (f *zT1Body) tableInit(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2)) // dst table offset
	f.a.Load64(RSI, RSP, f.spillOff(topSlot-1)) // src element offset (i32)
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))   // n entries (i32)
	// Element-segment source and length operands are i32 even when the
	// destination is table64. Canonicalize them before full-width arithmetic so
	// stale high register bits cannot widen the segment range.
	f.a.MovRegReg32(RSI, RSI)
	f.a.MovRegReg32(RCX, RCX)

	f.loadTableDescriptor(R8, tableIdx)
	f.a.Load32(RAX, R8, 0)
	if f.tableAddr64(tableIdx) {
		f.a.MovReg64(RDX, RDI)
		f.a.Add64(RDX, RCX)
		f.trapIf(condB, trapIndirectOOB)
		f.a.Cmp64(RDX, RAX)
		f.trapIf(condA, trapIndirectOOB)
	} else {
		f.a.MovRegReg32(RDI, RDI)
		f.a.LeaScaled(RDX, RDI, RCX, 0, 0)
		f.trapTableUnlessLE(RDX, RAX)
	}
	// The destination entry stride is fixed by the table's type, and validation
	// requires the element segment's type to be a subtype of the table's (same
	// reference family, so identical entry size). Keying the source stride and
	// byte count on the table too keeps all three consistent; deriving them from
	// the segment instead misclassifies bottom types (e.g. a noextern segment
	// into an externref table) and writes 32-byte strides into an 8-byte table.
	externref := f.tableIsExternref(tableIdx)
	f.typedTableEntryAddr(RDI, R8, tableIdx)

	disp := int32(elemIdx) * runtime.PassiveElemDescBytes
	f.a.Load64(R8, RBX, -int32(offPassiveElemPtr))
	f.a.Load32(RAX, R8, disp+8)
	f.a.LeaScaled(RDX, RSI, RCX, 0, 0)
	f.trapTableUnlessLE(RDX, RAX)
	f.a.Load64(R8, R8, disp)
	f.entryArrayAddr(RSI, R8, externref)
	f.a.ShiftImm(4, RCX, entryStrideShift(externref), true)
	if f.gcV6ABI && externref {
		f.emitV6TableBulkBarrier(RDI, RCX, true)
	}
	f.a.RepMovsb()
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) elemDrop(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	// Only segment zero can own the staged checked-element roots.
	if f.gcArrayHelpers && elemIdx == 0 {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(elemIdx)})
		return f.callGCStructHelper(gcArrayDropElem, []wasm.ValType{wasm.I32}, nil)
	}
	f.materializePendingLoads()
	f.flush()
	disp := int32(elemIdx)*runtime.PassiveElemDescBytes + 8
	f.a.Load64(R8, RBX, -int32(offPassiveElemPtr))
	f.a.StoreImm32Mem(R8, disp, 0)
	return nil
}

func (f *zT1Body) tableCopy(r *wasm.Reader) error {
	dstTableIdx, srcTableIdx, err := readTablePairIndexes(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2))
	f.a.Load64(RSI, RSP, f.spillOff(topSlot-1))
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))
	dst64, src64 := f.tableAddr64(dstTableIdx), f.tableAddr64(srcTableIdx)
	if !dst64 {
		f.a.MovRegReg32(RDI, RDI)
	}
	if !src64 {
		f.a.MovRegReg32(RSI, RSI)
	}
	// Core 3 types table.copy length at the minimum address width. It is i64
	// only when both tables are table64; mixed and table32 forms must discard
	// stale high bits before bounds arithmetic.
	if !dst64 || !src64 {
		f.a.MovRegReg32(RCX, RCX)
	}
	f.loadTableDescriptor(R8, dstTableIdx)
	f.a.Load32(RAX, R8, 0)
	if dst64 {
		f.a.MovReg64(RDX, RDI)
		f.a.Add64(RDX, RCX)
		f.trapIf(condB, trapIndirectOOB)
		f.a.Cmp64(RDX, RAX)
		f.trapIf(condA, trapIndirectOOB)
	} else {
		f.a.LeaScaled(RDX, RDI, RCX, 0, 0)
		f.trapTableUnlessLE(RDX, RAX)
	}
	// The destination descriptor is dead once its entry address is formed.
	// Reuse R8 for the source; R9 may still hold a live pinned local.
	f.typedTableEntryAddr(RDI, R8, dstTableIdx)
	f.loadTableDescriptor(R8, srcTableIdx)
	f.a.Load32(RAX, R8, 0)
	if src64 {
		f.a.MovReg64(RDX, RSI)
		f.a.Add64(RDX, RCX)
		f.trapIf(condB, trapIndirectOOB)
		f.a.Cmp64(RDX, RAX)
		f.trapIf(condA, trapIndirectOOB)
	} else {
		f.a.LeaScaled(RDX, RSI, RCX, 0, 0)
		f.trapTableUnlessLE(RDX, RAX)
	}
	externref := f.tableIsExternref(dstTableIdx)
	f.typedTableEntryAddr(RSI, R8, srcTableIdx)
	f.a.ShiftImm(4, RCX, entryStrideShift(externref), true)
	if f.gcV6ABI && externref {
		f.emitV6TableBulkBarrier(RDI, RCX, true)
	}
	f.a.Cmp64(RDI, RSI)
	fwd := f.a.JccPlaceholder(condBE)
	f.a.LeaScaled(RDX, RSI, RCX, 0, 0)
	f.a.Cmp64(RDI, RDX)
	fwdDisjoint := f.a.JccPlaceholder(condAE)
	f.a.LeaScaled(RDI, RDI, RCX, 0, -1)
	f.a.LeaScaled(RSI, RSI, RCX, 0, -1)
	f.a.Std()
	f.a.RepMovsb()
	f.a.Cld()
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(fwd, f.a.Len())
	f.a.PatchRel32(fwdDisjoint, f.a.Len())
	f.a.RepMovsb()
	f.a.PatchRel32(done, f.a.Len())
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) tableFill(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableFill(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	vec := f.allocFReg(0)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2))
	f.a.Load64(RAX, RSP, f.spillOff(topSlot-1))
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))
	f.canonicalizeTableOperand(RDI, tableIdx)
	f.canonicalizeTableOperand(RCX, tableIdx)
	f.loadTableDescriptor(R8, tableIdx)
	f.a.Load32(RDX, R8, 0)
	if f.tableAddr64(tableIdx) {
		// table64 start and length are full u64 operands. Check addition carry
		// before comparing the exact end against the bounded current length.
		f.a.MovReg64(RSI, RDI)
		f.a.Add64(RSI, RCX)
		f.trapIf(condB, trapIndirectOOB)
		f.a.Cmp64(RSI, RDX)
		f.trapIf(condA, trapIndirectOOB)
	} else {
		f.a.LeaScaled(RDI, RDI, RCX, 0, 0)
		f.trapTableUnlessLE(RDI, RDX)
	}
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2))
	f.canonicalizeTableOperand(RDI, tableIdx)
	f.tableEntryAddr(RDI, R8)
	// snapshotFuncrefDescriptor uses the register allocator internally. Keep the
	// fixed destination/count registers live across it so descriptor snapshotting
	// cannot clobber the table.fill loop operands.
	f.pinned = f.pinned.add(RDI).add(RCX)
	f.snapshotFuncrefDescriptor(RAX, valSlot)
	f.fillTableEntries(RDI, RCX, valSlot, vec)
	f.pinned = f.pinned.remove(RCX).remove(RDI)
	f.releaseF(vec)
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) externrefTableFill(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2))
	f.a.Load64(RAX, RSP, f.spillOff(topSlot-1))
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))
	f.canonicalizeTableOperand(RDI, tableIdx)
	f.canonicalizeTableOperand(RCX, tableIdx)
	f.loadTableDescriptor(R8, tableIdx)
	f.a.Load32(RDX, R8, 0)
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(RSI, RDI)
		f.a.Add64(RSI, RCX)
		f.trapIf(condB, trapIndirectOOB)
		f.a.Cmp64(RSI, RDX)
		f.trapIf(condA, trapIndirectOOB)
	} else {
		f.a.MovRegReg32(RDI, RDI)
		f.a.MovRegReg32(RCX, RCX)
		f.a.LeaScaled(RSI, RDI, RCX, 0, 0)
		f.trapTableUnlessLE(RSI, RDX)
	}
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2))
	if !addr64 {
		f.a.MovRegReg32(RDI, RDI)
	}
	f.typedTableEntryAddr(RDI, R8, tableIdx)
	if f.gcV6ABI {
		f.emitV6TableBulkBarrier(RDI, RCX, false)
	}
	f.fillExternrefEntries(RDI, RCX, RAX)
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) tableGrow(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableGrow(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	vec := f.allocFReg(0)
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	// Snapshot the descriptor and allocate scratch registers before any
	// conditional branch so spills/relinquishments run unconditionally.
	f.snapshotFuncrefDescriptor(ref, valSlot)
	f.pinned = f.pinned.remove(ref)
	f.release(ref)
	tbl := f.allocReg(maskOf(delta))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(tbl))
	f.a.Load32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(tbl).add(old))
	max := f.allocReg(maskOf(delta).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Add64(nw, delta)
	} else {
		f.a.MovRegReg32(nw, old)
		f.a.Add32(nw, delta)
	}
	failOverflow := f.a.JccPlaceholder(condB)
	f.a.Load32(max, tbl, 4)
	if addr64 {
		f.a.Cmp64(nw, max)
	} else {
		f.a.Cmp32(nw, max)
	}
	failMax := f.a.JccPlaceholder(condA)
	// table.grow keeps the descriptor pointer, old length, and new length live
	// across the fill loop. Reuse max as dst so no register allocation occurs
	// after failOverflow/failMax.
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	dst := max
	f.a.MovRegReg32(dst, old)
	f.tableEntryAddr(dst, tbl)
	f.fillTableEntries(dst, delta, valSlot, vec)
	f.a.Store32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(failOverflow, f.a.Len())
	f.a.PatchRel32(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm32(old, -1)
	}
	f.a.PatchRel32(done, f.a.Len())
	f.releaseF(vec)
	f.pinned = f.pinned.remove(delta)
	f.release(delta)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *zT1Body) externrefTableGrow(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	tbl := f.allocReg(maskOf(delta).add(ref))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(ref).add(tbl))
	f.a.Load32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old))
	max := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Add64(nw, delta)
	} else {
		f.a.MovRegReg32(nw, old)
		f.a.Add32(nw, delta)
	}
	failOverflow := f.a.JccPlaceholder(condB)
	f.a.Load32(max, tbl, 4)
	if addr64 {
		f.a.Cmp64(nw, max)
	} else {
		f.a.Cmp32(nw, max)
	}
	failMax := f.a.JccPlaceholder(condA)
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	dst := max
	f.a.MovRegReg32(dst, old)
	f.typedTableEntryAddr(dst, tbl, tableIdx)
	if f.gcV6ABI {
		f.emitV6MarkDirtyGlobals()
	}
	f.fillExternrefEntries(dst, delta, ref)
	f.a.Store32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(failOverflow, f.a.Len())
	f.a.PatchRel32(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm32(old, -1)
	}
	f.a.PatchRel32(done, f.a.Len())
	f.pinned = f.pinned.remove(delta).remove(ref)
	f.release(delta)
	f.release(ref)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *zT1Body) tableGet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	slot := f.allocReg(0)
	if f.tableIsExternref(tableIdx) {
		f.a.Load64(slot, entry, 0)
	} else {
		f.a.Load64(slot, entry, runtime.TableEntryRefSlotOffset)
	}
	f.pinned = f.pinned.remove(entry)
	f.release(entry)
	f.release(tbl)
	value := f.pushReg(slot, mtI64)
	// A table read can remain live after the table stops retaining its object.
	if table, ok := f.m.TableType(tableIdx); ok {
		f.setStackGCRoot(value, gcFrameRefType(f.m, wasm.RefVal(table.Ref)))
	}
	return nil
}

func (f *zT1Body) tableSet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	if f.gcStructHelpers && f.tableIsGCObjectRef(tableIdx) {
		tt, ok := f.m.TableType(tableIdx)
		if !ok {
			return fmt.Errorf("amd64: GC table.set table %d type is unavailable", tableIdx)
		}
		indexType := wasm.I32
		if tt.Limits.Addr64 {
			indexType = wasm.I64
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(tableIdx)})
		return f.callGCStructHelper(gcStructTableSet, []wasm.ValType{indexType, wasm.RefVal(tt.Ref), wasm.I32}, nil)
	}
	ref, _ := f.avoidRCXForDeferredBelow(f.materialize(f.popValue()), true)
	f.pinned = f.pinned.add(ref)
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	if f.tableIsExternref(tableIdx) {
		if f.gcV6ABI {
			f.emitV6GlobalSetBarrier(entry)
		}
		f.a.Store64(entry, 0, ref)
	} else {
		f.copyFuncrefToEntry(ref, entry)
	}
	f.pinned = f.pinned.remove(entry)
	f.pinned = f.pinned.remove(ref)
	f.release(entry)
	f.release(tbl)
	f.release(ref)
	return nil
}

func (f *zT1Body) refNull(r *wasm.Reader) error {
	heap, _, err := readRefHeapTypeImmediate(r)
	if err != nil {
		return err
	}
	value := f.pushValue(storage{kind: stConst, typ: mtI64, cval: 0})
	gcReference := false
	if heap >= 0 {
		if target, ok := f.stagedGCType(uint32(heap)); ok {
			switch target.Comp.Kind {
			case wasm.CompStruct, wasm.CompArray:
				gcReference = true
			}
		}
	} else {
		switch wasm.AbsHeapType(byte(heap) & 0x7f) {
		case wasm.HeapStruct, wasm.HeapArray, wasm.HeapI31:
			gcReference = true
		case wasm.HeapAny, wasm.HeapEq, wasm.HeapNone:
			gcReference = true
		}
	}
	if gcReference {
		f.markGCReference(value)
	}
	return nil
}

// Funcref values are descriptor pointers (0 = null, non-zero = immutable
// descriptor for a function). Using a globally meaningful handle lets funcrefs
// round-trip through imported/shared tables: table.get returns the producing
// instance's descriptor pointer and table.set/fill/grow copy that descriptor
// back without reinterpreting it in the current instance's function index space.
func (f *zT1Body) refFunc(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	if f.gcTypeSubtypingRefTest {
		f.pushValue(storage{kind: stFuncRef, typ: mtI64, aux: idx})
		return nil
	}
	ref := f.allocReg(0)
	f.a.Load64(ref, RBX, -int32(offFuncRefDescPtr))
	f.a.TestSelf(ref, true)
	f.trapIf(condE, trapIndirectOOB)
	f.a.LeaDisp(ref, ref, int32((idx+1)*runtime.FuncRefDescBytes))
	f.pushReg(ref, mtI64)
	return nil
}

func (f *zT1Body) refIsNull() {
	ref := f.materialize(f.popValue())
	f.a.TestSelf(ref, true)
	f.a.SetccReg(condE, ref)
	f.pushReg(ref, mtI32)
}

func (f *zT1Body) refEq() {
	right := f.materialize(f.popValue())
	f.pinned = f.pinned.add(right)
	left := f.materialize(f.popValue())
	f.cmpRR(left, right, true)
	f.pinned = f.pinned.remove(right)
	f.release(right)
	f.a.SetccReg(condE, left)
	f.pushReg(left, mtI32)
}

func (f *zT1Body) refAsNonNull() {
	f.materializePendingTraps()
	value := f.popValue()
	gcRoot := value.st.hasGCRoot()
	ref := f.materialize(value)
	f.a.TestSelf(ref, true)
	f.trapIf(condE, trapNullReference)
	result := f.pushReg(ref, mtI64)
	f.setStackGCRoot(result, gcRoot)
}

func (f *zT1Body) snapshotFuncrefDescriptor(ref Reg, slot int) {
	f.a.TestSelf(ref, true)
	null := f.a.JccPlaceholder(condE)
	tmp := f.allocReg(maskOf(ref))
	f.a.Load64(tmp, ref, runtime.TableEntryCodePtrOffset)
	f.a.TestSelf(tmp, true)
	f.trapIf(condE, trapIndirectOOB)
	f.a.Store64(RSP, f.spillOff(slot), tmp)
	for i, off := 1, int32(8); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.a.Load64(tmp, ref, off)
		f.a.Store64(RSP, f.spillOff(slot+i), tmp)
	}
	f.release(tmp)
	ready := f.a.JmpPlaceholder()
	f.a.PatchRel32(null, f.a.Len())
	f.a.XorSelf32(ref)
	for i := 0; i < runtime.TableEntryBytes/8; i++ {
		f.a.Store64(RSP, f.spillOff(slot+i), ref)
	}
	f.a.PatchRel32(ready, f.a.Len())
}

func (f *zT1Body) fillTableEntries(dst, count Reg, slot int, vec Reg) {
	tmp := f.allocReg(maskOf(dst).add(count))
	f.a.TestSelf(count, true)
	done := f.a.JccPlaceholder(condE)
	finished := -1
	if f.cpuHas(shared.AMD64AVX) {
		f.a.AluRI(cmpDigit, count, 8, false)
		scalar := f.a.JccPlaceholder(condB)
		// Snapshot the 32-byte descriptor once. Reloading four words from the spill
		// slot for every table element adds unnecessary stack traffic to large fills.
		f.a.YMovdquLoadDisp(vec, RSP, f.spillOff(slot))
		vectorLoop := f.a.Len()
		f.a.YMovdquStoreDisp(dst, 0, vec)
		f.a.LeaDisp(dst, dst, runtime.TableEntryBytes)
		f.unitAdjust(count, true, false)
		f.a.PatchRel32(f.a.JccPlaceholder(condNE), vectorLoop)
		f.a.VZeroUpper()
		finished = f.a.JmpPlaceholder()
		f.a.PatchRel32(scalar, f.a.Len())
	}
	scalarLoop := f.a.Len()
	for i, off := 0, int32(0); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.a.Load64(tmp, RSP, f.spillOff(slot+i))
		f.a.Store64(dst, off, tmp)
	}
	f.a.LeaDisp(dst, dst, runtime.TableEntryBytes)
	f.unitAdjust(count, true, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), scalarLoop)
	if finished >= 0 {
		f.a.PatchRel32(finished, f.a.Len())
	}
	f.a.PatchRel32(done, f.a.Len())
	f.release(tmp)
}

func (f *zT1Body) fillExternrefEntries(dst, count, ref Reg) {
	f.a.TestSelf(count, true)
	done := f.a.JccPlaceholder(condE)
	loop := f.a.Len()
	f.a.Store64(dst, 0, ref)
	f.a.LeaDisp(dst, dst, 8)
	f.unitAdjust(count, true, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)
	f.a.PatchRel32(done, f.a.Len())
}

func (f *zT1Body) copyFuncrefToEntry(ref, entry Reg) {
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.snapshotFuncrefDescriptor(ref, valSlot)
	tmp := f.allocReg(maskOf(ref).add(entry))
	for i, off := 0, int32(0); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.a.Load64(tmp, RSP, f.spillOff(valSlot+i))
		f.a.Store64(entry, off, tmp)
	}
	f.release(tmp)
}

func (f *zT1Body) checkedTableEntryAddr(idxReg Reg, tableIdx uint32) (entry Reg, table Reg) {
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)
	ln := f.allocReg(0)
	f.a.Load32(ln, tbl, 0)
	f.a.AluRR(0x39, idxReg, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapTableOOB)
	f.typedTableEntryAddr(idxReg, tbl, tableIdx)
	f.pinned = f.pinned.remove(tbl)
	f.pinned = f.pinned.remove(idxReg)
	return idxReg, tbl
}

func readRefHeapTypeImmediate(r *wasm.Reader) (heap int64, exact bool, err error) {
	if b, ok := r.Peek(); ok && b == 0x62 { // exact indexed heap prefix
		_, _ = r.Byte()
		exact = true
	}
	heap, err = r.S33()
	if err != nil {
		return 0, false, err
	}
	if exact && heap < 0 {
		return 0, false, fmt.Errorf("amd64: exact reference heap type %d is not indexed", heap)
	}
	return heap, exact, nil
}

func (f *zT1Body) privateMonomorphicTailTarget(typ, table uint32) (int, bool) {
	hint, immutable := f.immutableTable(table)
	if !(buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop)) || !f.opt(optRegABI) || profileEnabled || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 ||
		table != 0 || !immutable || !hint.typed || hint.monomorphicTarget < 0 || len(f.m.Tables) != 1 || f.m.ImportedFuncCount() != 0 ||
		f.m.Tables[0].Init != nil || f.m.Tables[0].Type.Limits.Addr64 {
		return 0, false
	}
	ft, ok := f.m.TypeFunc(typ)
	if !ok || !sigFitsRegABI(ft) || !sigIsIntOnly(ft) {
		return 0, false
	}
	key, ok := f.m.StructuralTypeKeyChecked(typ)
	if !ok || key != hint.typeKey {
		return 0, false
	}
	return hint.monomorphicTarget, true
}

func (f *zT1Body) constantPrivateTailTarget(typ, table uint32, slot uint64) (int, bool) {
	target, ok := f.privateMonomorphicTailTarget(typ, table)
	if !ok {
		return 0, false
	}
	return shared.ConstantPrivateTailTarget(f.m, target, slot)
}

const (
	tailEdgeZero32 uint8 = 1 + iota
	tailEdgeNonzero32
	tailEdgeZero64
	tailEdgeNonzero64
)

const tailReuseArgumentFlags uint8 = 1 << 7

// Thread only an exact frameless, single-integer-parameter entry. Matching at
// the known internal-entry boundary avoids recognizing instruction-like bytes
// in immediates. All skipped instructions are an empty frame adjustment, the
// RAX->R9 parameter home, and the same zero test emitted at the transfer site.
// Any other layout retains the ordinary internal entry for both edges.
func localTailEntryTarget(code []byte, start, end int, edge uint8) int {
	fallback := start
	if edge < tailEdgeZero32 || edge > tailEdgeNonzero64 || start < 0 || end > len(code) || end-start < 19 {
		return fallback
	}
	header := code[start : start+19]
	if !bytes.Equal(header[:7], []byte{0x48, 0x81, 0xec, 0, 0, 0, 0}) {
		return fallback
	}
	moveRex, testRex := byte(0x41), byte(0x45)
	if edge >= tailEdgeZero64 {
		moveRex, testRex = 0x49, 0x4d
	}
	if header[7] != moveRex || header[8] != 0x89 || header[9] != 0xc1 || header[10] != testRex || header[11] != 0x85 || header[12] != 0xc9 || header[13] != 0x0f || header[14] != 0x84 && header[14] != 0x85 {
		return fallback
	}
	fallthroughPC := start + 19
	taken := fallthroughPC + int(int32(binary.LittleEndian.Uint32(header[15:19])))
	if taken <= fallthroughPC || taken >= end {
		return fallback
	}
	nonzero := edge == tailEdgeNonzero32 || edge == tailEdgeNonzero64
	if (header[14] == 0x85) == nonzero {
		return taken
	}
	return fallthroughPC
}

func (f *zT1Body) tryThreadLocalIntegerTail(ft *wasm.CompType, target int) bool {
	if !f.localTailLeaf || f.compactNative() || !f.opt(optBranchFold) || f.nParams != 1 || len(ft.Params) != 1 || !wasm.EqualValType(f.ft.Params[0], ft.Params[0]) {
		return false
	}
	home, floating, pinned := f.pinReg(0)
	if !pinned || floating || home != R9 {
		return false
	}
	assignment := f.a.Len()
	f.setLocal(nil, 0, false)
	wide := f.localType[0] == mtI64
	reuse := selfTailAssignmentSetsZero(f.a.B[assignment:], R9, wide)
	// Keep the ordinary ABI argument available when the callee layout declines
	// threading. A discarded prefix may still own RAX in the compiler's state.
	f.spillIfUsed(RAX)
	f.moveInt(RAX, R9, f.localType[0])
	f.emitTailFrameRelease()
	f.a.TestSelf(R9, wide)
	nonzero, zero := tailEdgeNonzero32, tailEdgeZero32
	if wide {
		nonzero, zero = tailEdgeNonzero64, tailEdgeZero64
	}
	if reuse {
		nonzero |= tailReuseArgumentFlags
	}
	emit := func(site int, edge uint8) {
		reloc := f.newCallReloc(site, target, true)
		reloc.tailEdge = edge
		f.relocs = append(f.relocs, reloc)
	}
	emit(f.a.JccPlaceholder(condNE), nonzero)
	emit(f.a.JmpPlaceholder(), zero)
	f.unreachable = true
	f.stats.peep("tail-local-entry-thread")
	return true
}

// Frame size is known only after emission. If this frame is empty, the last
// argument ADD/SUB flags survive the ABI MOV and replace the repeated TEST.
// Pack both terminal branches into the vacated adjustment/test range and keep
// unreachable padding after the unconditional branch. Other labels and loop
// alignment retain their offsets; only these two relocations move.
func rewriteZeroTailFlagPacket(code []byte, nonzero, zero *callReloc) (int, bool) {
	wide := nonzero.tailEdge == tailEdgeNonzero64
	if nonzero.tailEdge != tailEdgeNonzero32 && !wide || !nonzero.internal || !zero.internal || nonzero.target != zero.target || nonzero.gcStub != gcSharedStubNone || zero.gcStub != gcSharedStubNone {
		return 0, false
	}
	wantZero := tailEdgeZero32
	if wide {
		wantZero = tailEdgeZero64
	}
	start, end := int(nonzero.at)-12, int(zero.at)+4
	if zero.tailEdge != wantZero || int(zero.at) != int(nonzero.at)+5 || start < 0 || end > len(code) || end-start != 21 {
		return 0, false
	}
	packet := code[start:end]
	rex := byte(0x45)
	if wide {
		rex = 0x4d
	}
	if !bytes.Equal(packet[:7], []byte{0x48, 0x81, 0xc4, 0, 0, 0, 0}) || packet[7] != rex || packet[8] != 0x85 || packet[9] != 0xc9 || packet[10] != 0x0f || packet[11] != 0x85 || packet[16] != 0xe9 {
		return 0, false
	}
	copy(packet, packet[10:])
	for i := 11; i < len(packet); i++ {
		packet[i] = 0x90
	}
	nonzero.at -= 10
	zero.at -= 10
	return start + 3, true
}

func (f *zT1Body) finishLocalTailArgumentFlags(frameBytes uint32) {
	for i := range f.relocs {
		if f.relocs[i].tailEdge&tailReuseArgumentFlags == 0 {
			continue
		}
		f.relocs[i].tailEdge &^= tailReuseArgumentFlags
		if frameBytes != 0 || !f.localTailLeaf || f.compactNative() || i+1 >= len(f.relocs) {
			continue
		}
		frameSite := int(f.relocs[i].at) - 9
		for j, site := range f.sc.tailFrameSites {
			if site != frameSite {
				continue
			}
			if _, ok := rewriteZeroTailFlagPacket(f.a.B, &f.relocs[i], &f.relocs[i+1]); ok {
				copy(f.sc.tailFrameSites[j:], f.sc.tailFrameSites[j+1:])
				f.sc.tailFrameSites = f.sc.tailFrameSites[:len(f.sc.tailFrameSites)-1]
				if f.stats != nil {
					f.stats.NativeSize.FrameAdjustmentBytes -= 7
					f.stats.NativeSize.DeadFrameReservationBytes -= 7
					f.stats.NativeSize.BranchFoldHoleBytes += 10
				}
				f.stats.peep("tail-local-zero-frame-flags")
			}
			break
		}
	}
}

// Decode one bounded, read-only register CMP/TEST at a known instruction
// boundary. Memory operands and unknown prefixes retain ordinary loop entry.
// zeroReg identifies only a plain register-zero test, for exact ZF reuse.
func selfTailEntryCompare(code []byte) (size int, zeroReg Reg, wide, ok bool) {
	p, rex := 0, byte(0)
	if len(code) != 0 && code[0]&0xf0 == 0x40 {
		rex, p = code[0], 1
	}
	if len(code) < p+2 {
		return 0, regNone, false, false
	}
	op, modrm := code[p], code[p+1]
	if modrm&0xc0 != 0xc0 {
		return 0, regNone, false, false
	}
	wide = rex&8 != 0
	rm := Reg(modrm&7 | (rex&1)<<3)
	reg := Reg(modrm>>3&7 | (rex>>2&1)<<3)
	zeroReg = regNone
	switch op {
	case 0x85, 0x39, 0x3b: // TEST r,r; CMP r,r
		if op == 0x85 && rm == reg {
			zeroReg = rm
		}
		return p + 2, zeroReg, wide, true
	case 0x81, 0x83: // CMP r,imm
		if modrm&0x38 != 0x38 {
			return 0, regNone, false, false
		}
		n := 4
		if op == 0x83 {
			n = 1
		}
		if len(code) < p+2+n {
			return 0, regNone, false, false
		}
		zero := true
		for _, b := range code[p+2 : p+2+n] {
			zero = zero && b == 0
		}
		if zero {
			zeroReg = rm
		}
		return p + 2 + n, zeroReg, wide, true
	}
	return 0, regNone, false, false
}

// The complete last-assignment range must be one ADD/SUB-immediate writing
// the tested register at the same width. Never match a byte suffix: a MOV's
// immediate could contain bytes resembling an arithmetic instruction.
func selfTailAssignmentSetsZero(code []byte, reg Reg, wide bool) bool {
	if reg == regNone {
		return false
	}
	p, rex := 0, byte(0)
	if len(code) != 0 && code[0]&0xf0 == 0x40 {
		rex, p = code[0], 1
	}
	if len(code) < p+3 || (rex&8 != 0) != wide {
		return false
	}
	op, modrm := code[p], code[p+1]
	if modrm&0xc0 != 0xc0 || Reg(modrm&7|(rex&1)<<3) != reg {
		return false
	}
	group := modrm >> 3 & 7
	if group != 0 && group != 5 {
		return false
	}
	if op == 0x83 {
		return len(code) == p+3
	}
	return op == 0x81 && len(code) == p+6
}

func (f *zT1Body) threadSelfTailEntryTest(lastAssignment int) bool {
	if f.nLocals != f.nParams {
		return false
	}
	return f.threadSelfTailEntryTestAt(f.selfTailEntry, lastAssignment)
}

func (f *zT1Body) threadSelfTailEntryTestAt(entry, lastAssignment int) bool {
	if !f.opt(optBranchFold) {
		return false
	}
	end := f.a.Len()
	if entry < 0 || entry >= end {
		return false
	}
	size, zeroReg, wide, ok := selfTailEntryCompare(f.a.B[entry:])
	branch := entry + size
	if !ok || branch+6 > end || f.a.B[branch] != 0x0f || f.a.B[branch+1]&0xf0 != 0x80 {
		return false
	}
	cc := Cond(f.a.B[branch+1] & 15)
	cold := branch + 6
	hot := cold + int(int32(binary.LittleEndian.Uint32(f.a.B[branch+2:branch+6])))
	if hot <= cold || hot >= end {
		return false
	}
	reuse := false
	if (cc == condE || cc == condNE) && lastAssignment >= hot && lastAssignment < end {
		reuse = selfTailAssignmentSetsZero(f.a.B[lastAssignment:end], zeroReg, wide)
	}
	if reuse {
		f.stats.peep("tail-self-test-flags")
	} else {
		f.a.EmitBytes(f.a.B[entry:branch])
	}
	f.a.PatchRel32(f.a.JccPlaceholder(cc), hot)
	f.a.PatchRel32(f.a.JmpPlaceholder(), cold)
	f.stats.peep("tail-self-entry-test")
	return true
}

var tailSelfLoopEnabled = true

// This physical-leaf proof is deliberately limited to helper-free integer
// bodies. Source self calls remain logically unbounded even though no native
// call or frame growth remains. Unknown instructions keep ordinary tail entry.
func (f *zT1Body) onlySelfTailTransfers(body []byte) bool {
	return f.integerTailTransfers(body, true)
}

func (f *zT1Body) onlyLocalTailTransfers(body []byte) bool {
	return f.integerTailTransfers(body, false)
}

func (f *zT1Body) integerTailTransfers(body []byte, selfOnly bool) bool {
	if !(buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop)) || !f.opt(optRegABI) || profileEnabled || f.interruptible || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || !sigFitsRegABI(f.ft) || !sigIsIntOnly(f.ft) || len(f.ft.Results) > 1 {
		return false
	}
	for _, run := range f.m.Code[int(f.traceFuncIdx)-f.importedFunctionCount()].Locals.Runs {
		if !wasm.EqualValType(run.Type, wasm.I32) && !wasm.EqualValType(run.Type, wasm.I64) {
			return false
		}
	}
	r := wasm.ReaderFrom(body)
	found := false
	previousConst, slot := false, uint64(0)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		constant := previousConst
		previousConst = false
		if op == 0x41 {
			v, err := r.I32()
			if err != nil {
				return false
			}
			previousConst, slot = true, uint64(uint32(v))
			continue
		}
		if op == 0x13 {
			typ, err := r.U32()
			if err != nil {
				return false
			}
			table, err := r.U32()
			if err != nil || !constant {
				return false
			}
			target, ok := f.constantPrivateTailTarget(typ, table, slot)
			if !ok || target != int(f.traceFuncIdx) {
				return false
			}
			found = true
			continue
		}
		if op == 0x12 {
			index, err := r.U32()
			if err != nil || selfOnly && index != f.traceFuncIdx || int(index) < f.importedFunctionCount() {
				return false
			}
			ft, ok := f.functionSignature(index)
			if !ok || !sigFitsRegABI(ft) || !sigIsIntOnly(ft) || !tailResultABICompatible(f.ft.Results, ft.Results) {
				return false
			}
			found = true
			continue
		}
		ordinary := op <= 0x05 || op >= 0x0b && op <= 0x0f ||
			op >= 0x1a && op <= 0x1c || op >= 0x20 && op <= 0x22 ||
			op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x5a ||
			op >= 0x67 && op <= 0x8a || op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4
		if !ordinary || f.classifier.SkipImmediate(&r, op) != nil {
			return false
		}
	}
	return found
}

func (f *zT1Body) emitSelfTailLoop() {
	// setLocal realizes every older read before overwriting a parameter. Reverse
	// assignment therefore preserves simultaneous arguments and register cycles.
	lastAssignment := -1
	for i := f.nParams - 1; i >= 0; i-- {
		root := f.s.back()
		if root != nil && root.isValue() && root.st.kind == stLocalReg && root.st.index() == i {
			f.erase(root)
			continue
		}
		if i == 0 {
			lastAssignment = f.a.Len()
		}
		f.setLocal(nil, i, false)
	}
	// Evaluating an earlier argument can relinquish a pin already assigned to
	// a later parameter. Both tail edges bypass parameter homing at entry.
	f.restoreCallFreePins()
	if !f.threadSelfTailEntryTest(lastAssignment) {
		f.a.PatchRel32(f.a.JmpPlaceholder(), f.selfTailEntry)
	}
	f.hasLoop = true
	if f.sc != nil {
		f.sc.directPreparedBounded = false
	}
	f.invalidateGlobalsCache()
	f.invalidateBoundsCert()
	f.unreachable = true
	f.stats.peep("tail-self-loop")
}
