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

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

func (f *zT1Fn) opt(option optimization.Option) bool {
	return f.policy.Selection.EnabledResolvedOption(option)
}

func (f *zT1Fn) alignCode(log2 uint8) int {
	if log2 == 0 {
		// Isolated backend primitive tests construct fn directly. Production
		// compilation always supplies a resolved policy.
		log2 = 4
	}
	pad := alignmentPadding(f.a.Len(), log2)
	for range pad / 4 {
		f.a.Nop()
	}
	return pad
}

// scratchState keeps low-level backend tests able to exercise an isolated fn.
// Production compilation always installs the module-owned scratch explicitly.
func (f *zT1Fn) scratchState() *scratch {
	if f.sc == nil {
		f.sc = &scratch{}
	}
	return f.sc
}

func (f *zT1Fn) frameHeaderBytes() int {
	base := frameHdrBytes
	if f.compactFrameHeader {
		base = 0
	}
	return base + f.calleeSaveBytes
}

// prepareCompactGCFrameHeader makes the frontend's collector-local offsets
// consume this function's final local layout. The plan retains local identities
// specifically so this rewrite is allocation-free. Fixed roots belong to the EH
// layout and keep the stable header until those records become layout-relative.
func (f *zT1Fn) prepareCompactGCFrameHeader(plan *shared.GCFrameRootPlan) bool {
	if plan == nil {
		return true
	}
	if !plan.Candidate || plan.HasFixedOffsets() {
		return false
	}
	for _, local := range plan.Locals {
		if int(local.Index) >= f.nLocals {
			return false
		}
	}
	for i := range plan.Locals {
		plan.Locals[i].Offset = uint32(f.localOff(int(plan.Locals[i].Index)))
	}
	return true
}

func (f *zT1Fn) ehFrameBytes() int {
	if f.moduleEH {
		return (f.ehTryCap*ehRecordSlots + f.ehRootCap*ehRootSlots) * 8
	}
	return 0
}

func (f *zT1Fn) spillOff(k int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehFrameBytes() + 8*k)
}

// frameSize is a multiple of 16: AArch64 requires SP 16-byte aligned at all times.
// Unlike amd64 there is no "+8 bias" — a BL writes the return address into LR
// (nothing is pushed), so a call-making function's `STP X29,X30,[SP,#-16]!` keeps
// 16-alignment and `SUB SP,SP,#frameSize` must stay a multiple of 16 to preserve
// it for our own call sites.
func (f *zT1Fn) frameSize() int {
	if f.frameElided {
		return 0
	}
	return align16(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehFrameBytes() + 8*f.maxSpill)
}

func (f *zT1Fn) elideRegisterOnlyFrame() bool {
	if f.scalarSummary.Eligible {
		// Shared register-ABI entry leaves incoming parameters in registers and
		// declared zeros deferred. Loads/stores (including control agreements)
		// mark the frame as used; spill accounting alone cannot prove this.
		if !f.compactFrameHeader || !f.singleRegResult || f.makesCalls || f.calleeSaveBytes != 0 || f.scalarFrameUsed || f.maxSpill != 0 ||
			(!f.preserveCallerPins && !f.opt(optFrameElideRegHomed)) {
			return false
		}
		f.frameElided = true
		f.stats.peep("frame-adjust-elide")
		return true
	}

	voidResult := len(f.ft.Results) == 0
	registerResult := f.singleRegResult || f.directPairResult || voidResult
	if f.moduleEH || !registerResult || f.makesCalls || f.calleeSaveBytes != 0 || f.maxSpill != 0 || len(f.localType) != f.nLocals {
		return false
	}
	// The frame reserves slots for locals and operand spills. A call-free leaf with
	// no operand spills (maxSpill==0) keeps its locals permanently in registers, so
	// none of those slots is ever touched — the SUB/ADD SP pair is dead. Two ways to
	// prove the frame is untouched:
	//   1. preserveCallerPins: no locals beyond params, so no local slots at all.
	//   2. every local is register-homed (reg != regNone) and scalar: the register
	//      allocator never spills a call-free local to its frame slot, so the
	//      reserved slots stay dead even though nLocalSlots > 0.
	// A v128 local is copied through its frame slot in the prologue, so exclude it.
	if !f.preserveCallerPins && !(f.opt(optFrameElideRegHomed) && f.allLocalsRegisterHomed()) {
		return false
	}
	f.frameElided = true
	f.stats.peep("frame-adjust-elide")
	if voidResult {
		f.stats.peep("frame-adjust-elide-void")
	}
	return true
}

func (f *zT1Fn) patchFrameAdjusts() error {
	size := f.frameSize()
	if err := f.validateFrameSize(size); err != nil {
		return err
	}
	addSites := append(f.tailFrameSites, f.addRspAt)
	if f.smallFrameSlot {
		if size > 4095 {
			return errSmallFrameOverflow
		}
		const nop = 0xD503201F
		if size == 0 {
			f.a.PatchU32(f.subRspAt, nop)
			for _, at := range addSites {
				f.a.PatchU32(at, nop)
			}
		} else {
			f.a.PatchU32(f.subRspAt, 0xD10003FF|uint32(size)<<10) // SUB SP,SP,#size
			for _, at := range addSites {
				f.a.PatchU32(at, 0x910003FF|uint32(size)<<10) // ADD SP,SP,#size
			}
			f.stats.peep("small-frame-adjust")
		}
		return nil
	}
	if diagnosticsEnabled && f.stats != nil {
		sites := len(addSites) + 1
		f.stats.NativeSize.FrameAdjustmentBytes += 12 * sites
		if f.opt(optSmallFrame) && size <= 4095 {
			deadPerSite := 8
			if size == 0 {
				deadPerSite = 12
			}
			f.stats.NativeSize.DeadFrameReservationBytes += deadPerSite * sites
		}
	}
	if f.opt(optSmallFrame) && size <= 4095 {
		const nop = 0xD503201F
		if size == 0 {
			f.a.PatchU32(f.subRspAt, nop)
			for _, at := range addSites {
				f.a.PatchU32(at, nop)
			}
		} else {
			f.a.PatchU32(f.subRspAt, 0xD10003FF|uint32(size)<<10) // SUB SP,SP,#size
			for _, at := range addSites {
				f.a.PatchU32(at, 0x910003FF|uint32(size)<<10) // ADD SP,SP,#size
			}
			f.stats.peep("small-frame-adjust")
		}
		for _, at := range append(addSites, f.subRspAt) {
			f.a.PatchU32(at+4, nop)
			f.a.PatchU32(at+8, nop)
		}
		return nil
	}
	f.a.PatchMovImm(f.subRspAt, uint32(size))
	for _, at := range addSites {
		f.a.PatchMovImm(at, uint32(size))
	}
	return nil
}

func (f *zT1Fn) validateFrameSize(size int) error {
	headroom := nativeFrameStackFenceHeadroom(f.makesCalls)
	if size < 0 || size > headroom {
		return fmt.Errorf("arm64: native frame %d bytes exceeds stack-fence headroom %d", size, headroom)
	}
	return nil
}

func (f *zT1Fn) loopInterruptible() bool {
	return f.interruptible && (f.sc == nil || !f.sc.taskDirectCalls)
}

func (f *zT1Fn) localOff(i int) int32 { return int32(f.frameHeaderBytes() + 8*int(f.localSlot[i])) }

// allLocalsRegisterHomed reports whether every local lives in a register for the
// whole activation (never uses its reserved frame slot). Only meaningful for
// call-free functions, where locals never leave their registers.
func (f *zT1Fn) allLocalsRegisterHomed() bool {
	if len(f.locals) < f.nLocals {
		return false
	}
	for i := 0; i < f.nLocals; i++ {
		if f.localType[i] == mtV128 || f.locals[i].reg == regNone {
			return false
		}
	}
	return true
}

func (f *zT1Fn) appendReturnSite(site int) {
	if site < 0 || site&3 != 0 || site/4 >= 1<<26-1 {
		f.setRepresentationLimit(functionRepresentationReturnSite)
		return
	}
	sc := f.scratchState()
	word := rdWord(f.a.B, site)
	wrWord(f.a.B, site, word&0xfc000000|sc.retSiteHead)
	sc.retSiteHead = uint32(site/4 + 1)
}

// derivePinnedGlobals loads each pinned global's cell pointer into its dedicated
// register, once, in the prologue (linMemReg = linMem must already be set). A no-op when
// no globals are pinned. Every later access reads/writes through the register.
func (f *zT1Fn) globalIs64(g int) bool {
	gt, _ := f.globalType(uint32(g))
	return wasm.EqualValType(wasm.GlobalValueType(gt), wasm.I64)
}

// prologue: frameless body — pin linMem in linMemReg (moved from X1 per WARP's
// convention), save FP/LR in call-making functions, reserve the frame with one
// `SUB SP,SP,#frameSize`, stash the results ptr in the SP-relative header, load
// params into their register or slot, zero declared locals.
func (f *zT1Fn) prologue(localScores []uint32) {
	a := f.a
	if f.makesCalls {
		a.StpPre(FP, LR, SP, -16) // save FP/LR frame record (BL clobbers LR)
		a.AddImm64(FP, SP, 0)     // MOV X29, SP — frame pointer for backtraces
	}
	// Frame reserve: a fixed MOVZ/MOVK X16 + `SUB SP,SP,X16` sequence whose two mov
	// immediates are patched with frameSize after the body (the SUB-imm form is only
	// 12 bits, so we materialize the size in the backend scratch X16 — uniform for
	// any frame size). See CONTRACT §4h option 1.
	f.subRspAt = a.Len()
	if f.smallFrameSlot {
		a.SubImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0) // frame size lo 16 bits; patched after body
		a.Movk64(X16, 0, 1) // frame size hi 16 bits
		a.SubSPReg(X16)     // SUB SP, SP, X16
	}
	a.MovReg64(linMemReg, X1) // linMem → linMemReg (pinned for the whole function)
	if f.trapCellReg != regNone {
		f.ld64(f.trapCellReg, linMemReg, -int32(offTrapCellPtr))
	}
	f.st64(SP, frResultsOff, X3) // results ptr (trap cell ptr lives in basedata)
	f.emitCalleeSavePrologue()
	if f.memSizeReg != regNone {
		// Offset-0 entry: establish the module-wide memBytes cache. Direct wasm→wasm
		// register-ABI calls skip this (the caller's value is valid by construction).
		f.loadMemoryCache()
		if f.memLimitReg != regNone {
			f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
		}
	}
	f.emitStackFenceCheck(linMemReg, X16)
	f.emitInterruptCheck(false)
	f.emitPGOEntryCounter()
	f.entryTrapEnd = a.Len()
	if f.cacheImportDispatch {
		f.ld64(X25, linMemReg, -int32(offImportDispatchPtr))
	}
	if f.cacheNativeImportTarget {
		f.ld64(X24, X25, coreruntime.ImportDispatchCodePtrOffset)
		f.a.AddImm64(X24, X24, coreruntime.NativeScalarLeafRegisterEntryOffset)
	}
	// Copy v128 params through V0 before loading any pinned scalar float params.
	// V0 is only a prologue scratch here; keeping these copies first prevents a
	// future pin-pool change from letting a later v128 copy clobber an already-live
	// scalar param register. X0 is the serArgs base (wrapper-ABI arg 0).
	paramOff := int32(0)
	for i, pt := range f.ft.Params {
		if f.localType[i] == mtV128 {
			if pr, _, ok := f.pinReg(i); ok {
				a.VMovdquLoadDisp(pr, X0, paramOff) // pinned v128 param → its V register
			} else {
				a.VMovdquLoadDisp(0, X0, paramOff)
				a.VMovdquStoreDisp(SP, f.localOff(i), 0)
			}
		}
		paramOff += abiValSize(pt)
	}
	x0ParamOff := int32(-1) // a param pinned in X0 must load LAST: X0 is the args base
	x0ParamI32 := false
	pairParams := f.opt(optEntryParamPairs)
	pendingParam := pendingWrapperParamHome{}
	paramOff = 0
	for i, pt := range f.ft.Params {
		if f.localType[i] != mtV128 {
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pr == X0 {
					x0ParamOff = paramOff
					x0ParamI32 = f.canonicalI32Local(i)
				} else if f.canonicalI32Local(i) {
					f.ld32(pr, X0, paramOff)
					f.stats.peep("entry-i32-param-canonicalize")
				} else {
					f.ld64(pr, X0, paramOff) // pinned int param → its GP register
				}
			} else if ok && isFloat {
				a.FLoadDisp(pr, X0, paramOff, f.localType[i] == mtF64) // pinned float param → V reg
			} else if f.canonicalI32Local(i) {
				if pairParams {
					f.flushWrapperParamHome(pendingParam)
					pendingParam = pendingWrapperParamHome{}
				}
				f.ld32(X16, X0, paramOff)
				f.st64(SP, f.localOff(i), X16)
				f.stats.peep("entry-i32-param-canonicalize")
			} else {
				if pairParams {
					pendingParam = f.queueWrapperParamHome(pendingParam, paramOff, f.localOff(i))
				} else {
					// X16 (backend scratch) is the copy temp: X0 is the serArgs base and
					// must stay live for the remaining param loads (amd64 used RAX here,
					// but on arm64 that role register aliases the args base).
					f.ld64(X16, X0, paramOff)
					f.st64(SP, f.localOff(i), X16)
				}
			}
		}
		paramOff += abiValSize(pt)
	}
	if pairParams {
		f.flushWrapperParamHome(pendingParam)
	}
	if x0ParamOff >= 0 {
		if x0ParamI32 {
			f.ld32(X0, X0, x0ParamOff)
			f.stats.peep("entry-i32-param-canonicalize")
		} else {
			f.ld64(X0, X0, x0ParamOff)
		}
	}
	f.zeroDeclaredLocals(localScores)
	f.derivePinnedGlobals()
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
}

func (f *zT1Fn) queueWrapperParamHome(p pendingWrapperParamHome, argOff, localOff int32) pendingWrapperParamHome {
	if p.valid && argOff == p.argOff+8 && localOff == p.localOff+8 && p.argOff <= 504 && p.localOff <= 504 {
		f.a.LdpOffset(X16, X17, X0, p.argOff)
		f.a.StpOffset(X16, X17, SP, p.localOff)
		f.stats.peep("entry-param-pair-wrapper")
		return pendingWrapperParamHome{}
	}
	if p.valid {
		f.ld64(X16, X0, p.argOff)
		f.st64(SP, p.localOff, X16)
	}
	return pendingWrapperParamHome{argOff: argOff, localOff: localOff, valid: true}
}

func (f *zT1Fn) flushWrapperParamHome(p pendingWrapperParamHome) {
	if p.valid {
		f.ld64(X16, X0, p.argOff)
		f.st64(SP, p.localOff, X16)
	}
}

func (f *zT1Fn) queueDeclaredZeroSlot(pending, off int32) int32 {
	if pending >= 0 && off == pending+8 && pending <= 504 {
		f.a.StpOffset(ZR, ZR, SP, pending)
		f.stats.peep("entry-zero-pair")
		return -1
	}
	if pending >= 0 {
		f.st64(SP, pending, ZR)
	}
	return off
}

// epilogue: copy results from their canonical slots to the results buffer, restore
// FP/LR (call-making functions), and return. Every reaching path (fallthrough end,
// return, br to the function label) has already placed the results in slots
// [0, resultN).
func (f *zT1Fn) epilogue() {
	// Every reaching path has already placed results in canonical slots.
	var returnWrites regallocWriteMask
	if regallocCheckEnabled {
		returnWrites = f.checkTerminalWrites()
	}
	a := f.a
	f.storeModuleGlobals(X2)     // Go exit: module-pinned registers → cells
	f.ld64(X1, SP, frResultsOff) // results ptr (X1 is free at the epilogue)
	resSlot := 0
	out := int32(0)
	for _, rt := range f.ft.Results {
		if mtOf(rt) == mtV128 {
			a.VMovdquLoadDisp(0, SP, f.spillOff(resSlot))
			a.VMovdquStoreDisp(X1, out, 0)
			resSlot += 2
		} else {
			f.ld64(X0, SP, f.spillOff(resSlot))
			f.st64(X1, out, X0)
			resSlot++
		}
		out += abiValSize(rt)
	}
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len()
	if f.smallFrameSlot {
		a.AddImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0) // undo the frame; imm patched after body
		a.Movk64(X16, 0, 1)
		a.AddSPReg(X16)
	}
	if f.makesCalls {
		a.LdpPost(FP, LR, SP, 16) // restore FP/LR
	}
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnWrites)
	}
}

func (f *zT1Fn) adapterTailInfo() adapterTailInfo {
	if f.adapterReturnReferenced || f.adapterReturnOff == 0 || f.adapterEndOff <= f.adapterReturnOff {
		return adapterTailInfo{}
	}
	return adapterTailInfo{returnOff: uint32(f.adapterReturnOff), endOff: uint32(f.adapterEndOff)}
}

// fn holds the per-function code-generation state — the port's equivalent of
// WARP's Compiler/backend working set. One is created per compiled function.
type zT1Fn struct {
	privateZeroFillSites    []privateZeroFillSite
	gcHelperUses            uint64
	atomicHelperUses        uint8
	cacheImportDispatch     bool
	sharedNativePins        bool
	cacheNativeImportTarget bool
	nativeImportRouter      int
	requiresLSE             bool // selected optional instructions in this function
	usedARM64Features       shared.ARM64Features
	scalarSummary           shared.ScalarSummary
	filledCopyEnd           uint32
	filledCopyByte          byte
	shiftedALUShortEnd      int
	shiftedALUAddressLocals uint64
	shiftedALUAddress       bool
	coldLarge               bool
	scopedConstWork         uint16
	loopLocalLeaseWork      uint16
	// Physical frame access emitted by the shared lowerer, not logical state.
	scalarFrameUsed bool

	//lint:ignore U1000 debug-only fields; the ordinary placeholder is empty
	regallocFnState
	profileFnState
	a                   *a64.Asm // the (reused) AArch64 encoder
	s                   *stack   // the valent-block operand stack
	sc                  *scratch // module-wide reusable compile scratch
	m                   *wasm.Module
	ft                  *wasm.CompType // this function's signature
	gcTypeLayouts       []codegen.GCTypeLayout
	classifier          wasm.ModuleInstructionClassifier
	traceFuncIdx        uint32
	tracePCBase         uint32
	wasmPC              uint32
	customInstructions  map[uint32]railcore.CustomInstruction
	representationLimit functionRepresentationLimit

	nParams     int
	nLocals     int           // params + declared locals
	localType   []machineType // per-local machine type
	localSlot   []uint32      // per-local frame slot in 8-byte units; v128 occupies two
	nLocalSlots int           // total local frame slots in 8-byte units

	// WARP-style per-local storage metadata. localType remains as the compact
	// type table used by existing lowering; locals holds the assigned register and
	// call-spill state for each local.
	locals               []localDef
	pinnedLocalMask      regMask
	fpinnedLocalMask     regMask
	freserved            regMask // V-registers reserved out of transient/NEON allocation (unused callee-saved D8..D14)
	calleeSavedABI       bool
	calleeSavedGPMask    regMask
	calleeSavedFPMask    regMask
	calleeSavedLocalMask uint64 // locals 0..63 pinned in callee-saved regs (excluding GC frame roots)
	localConstMask       uint64 // locals 0..63 holding known straight-line constant in sc.localConstVal
	calleeSaveGP         regMask
	calleeSaveFP         regMask
	calleeSaveBytes      int
	calleeClobbers       []calleeClobberSummary
	calleeReturnFacts    []analysis.ReturnFact
	lastReturnFact       analysis.ReturnFact
	pinSlotMask          uint64
	hiddenPinSlotMask    uint64
	pinnedLocals         [packedLocStateCapacity]uint32

	// Bounded straight-line local intervals removed (handled by T2/T3).
	intervalLast       []uint32
	intervalControl    bool
	wideReuseScore     []uint32
	streamingReduction bool
	selectGroupEnd     int
	selectGroupSite    int
	selectGroupLocal   int
	localWritten       uint64 // conservative lexical write history for the first 64 locals

	// WARP STACK_REG lazy-spill model for pinned locals in CALL-MAKING functions
	// (usesCalls). locals[i].state tracks whether the live value of pinned local i is
	// in its register (dirty), in both register+slot (clean), or only in its slot.
	// Call-free functions keep locals permanently in registers (locals[].state unused).
	makesCalls bool // physical calls, independent of the local spill policy
	usesCalls  bool
	// controlBaseTypeN partitions the fixed function-result scratch: function
	// results occupy its prefix and open control-frame bases use the remaining tail.
	controlBaseTypeN uint8
	// localFactsEnabled admits assignment-version facts on the current linear
	// path. Structured joins clear them conservatively; facts reuse an
	// otherwise-unused byte in each localDef.
	localFactsEnabled      bool
	localFactEpoch         valueFacts
	localAddressBounds     []uint32
	localAddressAligned8   uint64
	rootAddressLoopScanned bool
	rootLoopRangeLocal     uint8
	rootLoopRangeMinimum   uint32
	rootLoopRangeMaximum   uint32
	// loadDefinedLocals marks the first 64 locals updated by loading through their
	// own prior value. Their explicit W-register address rename is a useful
	// dependency break on Apple ARM cores and is retained by memory lowering.
	loadDefinedLocals uint64
	// canonicalI32Params marks hot i32 parameters whose 64-bit local
	// representation is canonicalized once at entry (and on every assignment).
	// This lets repeated address uses retain an upper-zero fact across control.
	canonicalI32Params uint64
	// memcopyTail4 bounds per-function native expansion for the four-byte
	// dynamic memory-copy tail. The lowering itself remains general within this cap.
	memcopyTail4 bool
	// memcopyQPairs selects paired Q-register loads/stores for the existing
	// dynamic memory-copy loops. Full-range bounds checks precede both forms.
	memcopyQPairs bool
	// floatLiteralPool selects one-instruction PC-relative loads for scalar float
	// constants that cannot use FMOV's immediate encoding. It is bounded to
	// ordinary-sized functions so every LDR literal remains within imm19 range.
	floatLiteralPool bool
	// suppressFloatLiteral is a one-operand lowering guard used for FDIV's
	// denominator, where an extra code-memory dependency is slower than overlapped
	// integer-pipeline materialization on Apple silicon.
	suppressFloatLiteral bool
	// immutableLocalTable proves table 0 is module-owned and immutable.
	// immutablePreparedTable additionally proves every initialized non-null entry
	// is a local ref.func that can use the prepared internal register ABI.
	immutableLocalTable      bool
	immutablePreparedTable   bool
	immutableInternalEntries bool
	immutablePreparedTargets []uint64
	immutablePreparedIndex   *immutablePreparedIndex
	immutableTableType       uint64
	immutableTableTyped      bool
	monomorphicTarget        int

	// preserveCallerPins marks a simple register-ABI leaf whose internal entry
	// promises not to clobber the caller's pinned-local registers.  Direct callers
	// can then keep their hot locals live across the call.
	preserveCallerPins bool

	// Register occupancy: regUser[r] is the ID of the value currently resident in
	// physical register r, or nilNodeID if r is free. Only allocatable GPRs are tracked.
	// AArch64 has 31 GPRs (X0-X30), so the array is sized [32] (versus amd64's [16]).
	regUser [32]nodeID
	// intervalRegLimit is the target/mode-specific regional lease ceiling.
	intervalRegLimit int
	// pinned[r] marks a register temporarily protected from spilling/allocation
	// (e.g. an operand being consumed by the current op).
	pinned regMask

	// Parallel V-register occupancy for float values (Phase 5).
	fregUser         [32]nodeID
	fpinned          regMask
	fconstBacking    [maxPreloadedFloatConsts]floatConstReg
	fconsts          []floatConstReg
	vconsts          []v128ConstReg
	iconsts          [4]intConstReg
	iconstN          uint8
	scopedConstHints scopedLoopConstHints

	maxSpill int // high-water number of operand spill slots used
	// spillFloor temporarily reserves a low spill-slot range while wide-stack
	// canonicalization stages values above both their old homes and destinations.
	spillFloor              int
	subRspAt                int    // byte offset of the prologue's frame-alloc MOVZ (patched with frameSize)
	addRspAt                int    // byte offset of the epilogue's frame-free MOVZ (patched with frameSize)
	tailFrameSites          []int  // tail-transfer frame-free MOVZ sites (patched with frameSize)
	phasePadWords           int    // cold tail padding that preserves following function entry phases
	byteBoundsPhaseWords    uint32 // byte-check removals not yet padded before a generated loop prefix
	affineBoundsLayout      bool   // a shortened affine check prefix can move later loop fetch boundaries
	frameElided             bool   // simple register-only internal entry leaves SP unchanged
	adapterReturnOff        int    // register-ABI wrapper continuation used by cross-tail reuse
	adapterEndOff           int    // end of the wrapper before internal-entry alignment
	adapterReturnReferenced bool   // cross-tail reuse embeds the local return PC; keep that tail local
	trapBodyOff             int    // complete shared trap body start; zero when not emitted
	trapBodyEnd             int    // complete shared trap body end
	entryLocalsInit         int    // register-ABI entry after parameter homes, before local reset
	entryTrapEnd            int    // checks before value-pinned globals are initialized
	guardMode               bool   // elide inline bounds checks; rely on guard-page + SIGSEGV trap
	conditionalBoundsSized  bool   // Avoid changing short, layout-sensitive source bodies.
	boundsFacts             bool   // P6.1 straight-line bounds-check elision enabled (explicit mode)
	interruptible           bool   // emit context-cancellation polls at entries and loop headers
	hasLoop                 bool   // finalizer preserves emission-time loop layout until alignment fragments are relaxable
	loopMemory              bool   // at least one source loop contains a memory operation
	opaqueFragments         bool   // jump-table or plugin bytes require explicit fragment-aware scans
	lazyZero                bool   // defer declared-local zeroing for small call+memory functions
	skipFence               bool   // call-free leaf with a provably small frame: no stack-fence check

	// memSizeReg caches the ordinary linear-memory size in bytes, or the stable
	// backing base for shared memory when shared-memory-base is enabled, in a
	// dedicated register for the whole module (WARP's REGS::memSize=R27, which
	// reserves a register when bounds checks are on). regNone in guard mode or when
	// the module has no memory. wago's ABI keeps the wrapper-arg registers (X0-X3)
	// busy at every call boundary (trap/linMem/results), so X27 is used: it has no
	// fixed role, is AAPCS64 callee-saved, so it is preserved by construction across
	// wasm→wasm calls (reserved out of every pool module-wide), refreshed by
	// memory.grow, and established once at every offset-0 entry (wrapper prologue /
	// reg-ABI adapter — the only ways an activation enters from Go).
	memSizeReg Reg
	// memLimitReg caches memBytes-memLimitExtent in call-free explicit-bounds
	// functions. Exact matching accesses compare their canonical memory32 address
	// directly with this inclusive limit, removing the per-access end-address ADD.
	memLimitReg    Reg
	memLimitExtent int32
	// trapCellReg caches [linMemReg-offTrapCellPtr] in call-free interruptible
	// loops. The pointer is fixed for an activation; calls are excluded because
	// cross-instance entry can replace the active trap cell.
	trapCellReg Reg
	// reserved is the module-wide never-allocatable register set: memSizeReg and
	// the module-pinned global registers.
	reserved regMask
	// singleRegResult: this function uses the register-return ABI with exactly one
	// result. Its exits produce that result directly in the return register — X0
	// (int) or V0 (float) — via the WARP-style target hint, skipping the
	// flush-to-slot-0 + epilogue-reload round trip. resultFloat/resultF64 cache the
	// result's type for that placement.
	singleRegResult  bool
	directPairResult bool // bounded fallthrough-only integer pair, staged before return-register writes
	resultFloat      bool
	resultF64        bool
	regMerge         bool // reconcile single-int-result blocks in mergeReg (phase 2)

	// globalCellReg caches the cell pointer (&global[globalCellIdx]) of the most
	// recently accessed global in a register across a straight-line run, so repeated
	// accesses skip re-deriving that loop-invariant pointer. regNone when not cached;
	// invalidated at every flush (calls + control-flow boundaries). See globals.go.
	globalCellReg Reg
	globalCellIdx uint32

	// Straight-line bounds-check certificates (P6.1). Each entry records a stable
	// local/global address source and its largest checked extent. The fixed set
	// retains independent proofs for interleaved arrays without per-local state.
	boundsCerts       [8]boundsCert
	nextBoundsCert    uint8
	boundsCertsActive bool // may remain true after source-specific invalidation

	// globalReg[g] value-pins hot mutable-int global g in a register for the whole
	// function, sharing the GP pin pool with hot locals (WARP's model). The value is
	// loaded once in the prologue and every access reads/writes the register directly
	// (no per-access memory traffic); dirty values are written back to the cell at the
	// epilogue. In call-making functions the value is spilled to / reloaded from the
	// cell around each internal call for coherence, so only globals accessed in a
	// CALL-FREE loop are pinned there (the spill/reload lands on out-of-loop calls).
	// regNone when g is not pinned. See globals.go / assignPinnedLocals.
	globalReg        []Reg // high bit records a dirty value pin; physical registers are below 32
	globalPinIndices [32]uint32
	nGlobalPins      uint8

	// moduleGlobals is the bounded module-owned set of MODULE-pinned globals. Every
	// function holds each global's live value in the SAME reserved register, making it a
	// whole-module invariant like linMemReg/linMem — register-ABI calls and returns
	// carry no spill/reload for it at all. The cell is synced only at the
	// wasm↔native boundary (offset-0 prologues/epilogues, adapter exit, trap
	// stubs) and around wrapper-ABI calls (whose callee's offset-0 prologue
	// reloads). This is what makes the AssemblyScript shadow-stack pointer
	// (touched in every function) free at call boundaries.
	moduleGlobals         []moduleGlobalPin
	privateGlobalConsts   uint64
	privateStableLocals   uint64
	privateLocalConsts    [4]privateLocalConstant
	privateLocalConstN    uint8
	privateInitializers   [4]privateConstantInitializer
	privateInitializerN   uint8
	guardedNonzeroDivisor nodeID // one immediately guarded div/rem operand; never survives its assignment

	// Control-flow state (Phase 3).
	ctrl                []ctrlFrame // open block/loop/if/try frames; ctrl[0] is the function frame
	ehTryDepth          int         // live reachable try_table records; bounded by ehTryCap
	ehRootCount         int         // fixed exception-root records assigned in this function
	ehTryCap            int         // this function's reserved try_table records (max nesting depth)
	ehRootCap           int         // this function's reserved exception roots (catch_ref clauses)
	branchHints         []wasm.BranchHint
	branchHintLocalDecl uint32
	branchHintUnlikely  bool
	loopSeedSite        int    // label after the latest available loop-entry alignment NOP
	innermostLoop       uint32 // control depth of the nearest loop; zero outside loops
	unreachable         bool   // in dead code after an unconditional branch/trap

	// Call state (Phase 4).
	relocs []callReloc // direct-call (BL) sites to patch at module layout

	// Inlining (Phase 2 of auto-inlining, WAGO_INLINE). inlineTargets maps a
	// callee's GLOBAL function index to its splice info; when a `call` targets one,
	// callOp splices the callee's straight-line body instead of emitting a call.
	// inlineBase maps a spliced callee's global index to the base local index its
	// params+locals occupy in this caller's frame (reserved past f.nLocals, so the
	// prologue's zeroDeclaredLocals never touches them). localBase is added to every
	// local index while a splice runs, remapping the callee's locals onto that base;
	// it is 0 outside a splice.
	// localBase/inlineDepth/inlineRetFrame kept zeroed for remaining T1 guards.
	localBase           int
	inlineDepth         int
	inlineRetFrame      int
	loopLocalParams     loopLocalParamHomes
	inlineTailLoopFrame int

	// importBindings selects imported-call lowering. Production compilation uses
	// Dynamic bindings so each call loads its wrapper target and contexts from the
	// per-instance dispatch table; immediate bindings remain for low-level tests.
	importBindings        []ImportBinding
	stagedTailDescriptors bool
	// adapterBacklink places the adapter backlink below the internal entry; see
	// emitRegABI. Set for modules that may tail-enter descriptors.
	adapterBacklink bool

	// syncHostCalls is set when the module has any returning host import, so every
	// host call in the module uses the synchronous control frame (callHostSync)
	// rather than the async log — the two share offCustomCtx and must not both be
	// live. Computed once per module in zT1CompileFunc.
	syncHostCalls             bool
	dynamicHostFast           bool
	syncHostSlots             int
	gcTypeSubtypingRefTest    bool
	nativeDeadArrayBytes      uint32
	nativeArrayHelper         uint32
	nativeArrayType           uint32
	nativeStructType          uint32
	nativeStructAllocation    uint32
	nativeStructField         uint32
	nativeDeadStructType      uint32
	nativeDeadStructBatchType uint32
	nativeDeadArrayBatchBytes uint32
	gcReducedBounded          bool
	gcDeadBatchLayout         uint64
	gcI31Induction            bool
	gcStructHelpers           bool
	gcDisableLegacyHandleCast bool
	v6NoRefRegABI             bool
	sharedTailAdapterReturn   bool
	sharedTailAdapterShape    int8   // -1 = none, 0=void, 1=gp, 2=f32, 3=f64
	v6NoGC                    bool   // v6-only: function and transitive callees never allocate or enter GC helpers
	v6FuncNoGC                []bool // v6-only: per-local-function transitive no-GC table from sc.v6FuncNoGC
	v6ArrLoopDepth            int
	v6ArrSavedRegMerge        bool
	v6AllocLoopDepth          int
	v6AllocLoopPtrFree        bool
	v6AllocLoopHasHdr         bool
	v6AllocLoopTypeIdx        uint32
	v6ColdBuf                 []byte
	v6ColdStubs               []v6ColdStub
	v6LastPFFallbacks         [6]int
	v6LastPFFallbackN         int
	v6LastPFCold              bool
	v6ForceColdNextPF         bool
	v6StructSetDstReg         Reg
	v6StructSetFused          bool
	v6ArrLocal                int
	v6ArrBaseReg              Reg
	v6ArrLenReg               Reg
	v6ArrLocal2               int
	v6ArrBaseReg2             Reg
	v6ArrLenReg2              Reg
	v6ArrBCEIdxLocal          int
	v6ArrBCE1                 bool
	v6ArrBCE2                 bool
	v6ArrCheckedIdx1          uint64
	v6ArrCheckedIdx2          uint64
	v6PendingArrLen           int16
	v6PendingArrayCopyRef     bool
	v6ArrLenLocal             [64]int16
	v6NonNullLocalMask        uint64
	v6ArrayRefLocalMask       uint64 // locals whose Wasm type is a concrete array reference
	v6HeapRefLocalMask        uint64 // locals whose Wasm type is a concrete struct/array reference (never i31/extern)
	v6NullCheckedLocalMask    uint64
	v6NotI31LocalMask         uint64 // locals provably not i31 (e.g. else-arm of ref.test (ref i31))
	v6NonNullStackID          nodeID // stack value provably non-null (e.g. non-null ref.cast result)
	v6FreshNurseryLocalMask   uint64 // locals provably holding a <=8 KiB nursery object allocated since last safepoint/flush
	v6FreshNurseryStackID     nodeID // stack value provably holding a <=8 KiB nursery object allocated since last safepoint/flush
	v6IfEntryNullChecked      [32]uint64
	v6IfEntryNotI31           [32]uint64
	v6IfEntryStructBase       [32]int
	v6IfThenEndNullChecked    [32]uint64
	v6IfThenUnreachable       [32]bool
	v6IfFalseNonNull          [32]int8
	v6IfFalseNotI31           [32]int8
	v6NonNegMask              uint64
	v6LastCmpDepth            int
	v6LastCmpIdx              int
	v6LastCmpBound            int
	v6IfGuardDepth            int
	v6IfGuardIdx              int
	v6IfGuardBound            int
	v6StructBaseLocal         int // 1-based local index whose decoded 64-bit cage ptr is cached in X15 (0 = none)
	v6LastRefTestNode         nodeID
	v6LastRefTestLocal        int32 // 1-based local index tested by v6LastRefTestNode (0 = none)
	v6LastRefTestHeap         int64
	v6LastRefTestNullable     bool
	v6LastRefTestExact        bool
	v6LastRefTestX15          bool
	v6ProvenTypeLocal         int32 // 1-based local index whose ref.test succeeded on current then-arm (0 = none)
	v6ProvenTypeHeap          int64
	v6ProvenTypeNullable      bool
	v6ProvenTypeExact         bool
	gcArrayHelpers            bool
	gcFrameRoots              *shared.GCFrameRootPlan
	gcCallsiteIndex           int
	gcCallDeadRefMask         uint64 // bit x set => GC-ref local x is dead across the pending direct call
	t1Live                    *shared.T1LocalLiveness
	moduleEH                  bool // reserve the handler register and fixed EH frame area
	compactFrameHeader        bool // register ABI: no wrapper results-pointer header

	// stats collects per-function codegen counters. nil
	// unless the caller requested collection, in which case every counter method
	// is a no-op — the hot compile path is unaffected. See stats.go.
	stats  *CodegenStats
	policy CodegenPolicy

	// calleeHints is the module's already-retained summary table. Direct calls
	// consult its preserves-caller-pins bit instead of retaining a second table.
	calleeHints []funcHints

	// One-entry native frame-store fact. No register is reserved: a bounded
	// native-word scan checks source writes and aliasing before each reuse.
	wideReciprocalBits   uint64
	wideReciprocalEnd    uint32
	wideReciprocalReg    Reg
	wideReciprocalActive bool

	frameForwardEnd       uint32
	frameForwardOff       int32
	frameForwardReg       Reg
	frameForwardLocal     int
	frameForwardLocalLive bool
	frameFwdExtra         [3]frameFwdSlot
	frameFwdNext          uint8
	memLoadCache          [4]memLoadCacheEntry
	memLoadCacheNext      uint8
	smallFrameSlot        bool

	fpFrameForwardEnd uint32
	fpFrameForwardOff int32
	fpFrameForwardReg Reg
	fpFrameForwardF64 bool
	// One-entry linear-memory store forwarding window. The value register is
	// protected in f.pinned until an exact load consumes it or any non-local.get
	// opcode invalidates it; address identity is deliberately limited to a local.
	storeFwd storeForward
	// Keep the extra protected register out of large/high-pressure functions.
	storeForwardOK     bool
	sharedStoreForward bool
	// threadedMemory0 routes shared memory zero through the instance-owned memory
	// directory, leaving linMemReg's negative basedata private to the instance.
	threadedMemory0 bool
	// linearSumLoop encodes the exact reduction's address and accumulator locals;
	// its depth limits the state to the loop whose top test established it.
	linearSumLoop      uint32
	memory0Width       memory64WidthCache
	linearSumLoopDepth uint16
}

func (f *zT1Fn) ehRecordOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + index*ehRecordSlots*8)
}

func (f *zT1Fn) ehRootOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehTryCap*ehRecordSlots*8 + index*ehRootSlots*8)
}

// compilerPanicError reads diagnostic context only after an invariant failed.
// A nil state means setup failed before the current function replaced scratch.
func (f *zT1Fn) compilerPanicError(m *wasm.Module, funcIdx int, recovered any) *railcore.InternalCompilerError {
	index, offset := funcIdx, -1
	if m != nil {
		index += m.ImportedFuncCount()
	}
	if f != nil {
		index = int(f.traceFuncIdx)
		// Valid bodies begin with the local-declaration vector; zero means no
		// instruction location has yet been recorded by the driver.
		if f.wasmPC != 0 {
			offset = int(f.wasmPC)
		}
	}
	return railcore.NewInternalCompilerError("arm64", index, offset, recovered)
}

// pinLeafRegABIIntParams maps integer parameters of a call-free register-ABI
// function onto X0..X7, their incoming locations at the internal entry.  The
// normal local allocator may already have selected a callee-saved pin for the
// parameter; release that pin before installing the argument register.
func (f *zT1Fn) pinLeafRegABIIntParams() {
	gp := 0
	for i := 0; i < f.nParams; i++ {
		if f.localType[i].isFloat() {
			continue
		}
		if gp >= len(intArgRegs) {
			return
		}
		if old := f.locals[i].reg; old != regNone {
			f.pinnedLocalMask = f.pinnedLocalMask.remove(old)
		}
		f.setLocalPin(i, intArgRegs[gp], false)
		gp++
	}
}

func (f *zT1Fn) sharedAdapterInfo() sharedAdapterInfo {
	if f.adapterReturnReferenced || f.adapterReturnOff < 4 || f.adapterEndOff <= f.adapterReturnOff {
		return sharedAdapterInfo{}
	}
	return sharedAdapterInfo{callOff: uint32(f.adapterReturnOff - 4), endOff: uint32(f.adapterEndOff)}
}

func (f *zT1Fn) sharedTrapBodyInfo() sharedTrapBodyInfo {
	if f.trapBodyEnd <= f.trapBodyOff+sharedTrapBodyThunkBytes {
		return sharedTrapBodyInfo{}
	}
	return sharedTrapBodyInfo{off: uint32(f.trapBodyOff), endOff: uint32(f.trapBodyEnd)}
}
