// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/encoder/amd64"
)

// fn holds the per-function code-generation state — the port's equivalent of
// WARP's Compiler/backend working set. One is created per compiled function.
type zT1Fn struct {
	gcHelperUses      uint64
	atomicHelperUses  uint8
	filledCopyEnd     uint32
	filledCopyByte    byte
	gcReducedBounded  bool
	gcDeadBatchLayout uint64
	gcI31Induction    bool
	scalarSummary     shared.ScalarSummary

	//lint:ignore U1000 debug-only fields; the ordinary placeholder is empty
	regallocFnState
	//lint:ignore U1000 fields are used only by wago_profile builds; the ordinary placeholder is empty
	profileFnState
	a             *amd64.Asm // the (reused) x86-64 encoder
	s             *stack     // the valent-block operand stack
	m             *wasm.Module
	ft            *wasm.CompType // this function's signature
	localRuns     []wasm.LocalRun
	gcTypeLayouts []codegen.GCTypeLayout
	gcBodyViews   map[uint32]codegen.GCBodyView
	transient
	globalIdx           int
	traceFuncIdx        uint32
	tracePCBase         uint32
	wasmPC              uint32
	customInstructions  map[uint32]CustomInstruction
	representationLimit functionRepresentationLimit

	nParams             int
	nLocals             int           // params + declared locals
	localType           []machineType // per-local machine type
	gcLocalTypes        []uint64      // collector reference types, independent of local liveness
	localSlot           []uint32      // low 24 bits: byte offset; high 8 bits: bounded local-reference count
	gcOpcodeBarrier     bool          // current 0xfb opcode emits real barrier work
	gcResolved          gcResolvedObject
	gcSharedResolver    bool
	gcDeferResolver     bool
	gcDynamicCopySites  uint8 // bounded native-copy expansion within this function
	gcPureIfSites       uint8 // bounded raw-address preservation attempts
	gcPureIfEndPC       uint32
	gcHandleResolutions int
	gcSubtypeProofs     [4]gcSubtypeProof
	gcSubtypeProofN     uint8
	gcGuardSites        uint8 // bounded prefix-match attempts; shares existing padding
	gcLocalTypeFacts    gcLocalTypeFacts
	gcPendingReference  gcReferenceTypeFact
	nLocalSlots         int // total local frame slots in 8-byte units

	// WARP-style per-local storage metadata. localType remains as the compact
	// type table used by existing lowering; locals holds the assigned register and
	// call-spill state for each local.
	vectorRegion     vectorRegionState
	locals           []localDef
	pinnedLocals     []int // indices of register-pinned locals; a simple loop may exchange up to two pins
	pinnedLocalMask  regMask
	fpinnedLocalMask regMask
	pinRelinquished  bool // a dedicated local register may temporarily have an allocator owner

	// WARP STACK_REG lazy-spill model for call-making or regional functions
	// (usesCalls). locals[i].state tracks whether the live value of pinned local i is
	// in its register (dirty), in both register+slot (clean), or only in its slot.
	// Call-free functions also track pressure spills, restoring pins at edges.
	makesCalls                 bool // physical calls, independent of the local spill policy
	usesCalls                  bool
	usesWide                   bool
	callFreeLoopLookaheadBytes int
	callFreeLoopDepth          int
	// controlBaseTypeN partitions the fixed function-result scratch: function
	// results occupy its prefix and open control-frame bases use the remaining tail.
	controlBaseTypeN uint8
	classifier       wasm.ModuleInstructionClassifier
	moduleEH         bool
	// Number of commutative self-update spill opportunities seen in this function.
	// The first keeps the conservative form; repeated pressure selects the denser
	// register form without perturbing one-off sites in otherwise cold functions.

	// Bounded straight-line local intervals removed (handled by T2/T3).
	intervalControl bool
	moduleHasSIMD   bool
	localWritten    uint64 // conservative lexical write history for the first 64 locals
	loopLocalParams loopLocalParamHomes

	// Register occupancy: regUser[r] is the value elem currently resident in
	// physical register r, or nil if r is free. Only allocatable GPRs are tracked.
	regUser [16]*elem
	iconsts [2]intConstReg
	iconstN uint8
	// pinned[r] marks a register temporarily protected from spilling/allocation
	// (e.g. an operand being consumed by the current op).
	pinned regMask

	// Parallel XMM-register occupancy for float values (Phase 5).
	fregUser       [16]*elem
	fpinned        regMask
	fconsts        []floatConstReg
	funcFConstBase int
	vconsts        []v128ConstReg // repeated v128.const values cached in reserved XMM regs

	maxSpill int // high-water number of operand spill slots used
	// spillFloor reserves canonical destinations while pending values are
	// materialized, and the staging range used for existing overlapping homes.
	spillFloor              int
	subRspAt                int    // byte offset of the prologue's SubRsp imm32 (patched with frameSize)
	addRspAt                int    // byte offset of the epilogue's AddRsp imm32 (patched with frameSize)
	adapterReturnOff        int    // offset immediately after this function's root adapter CALL
	adapterEndOff           int    // end of the wrapper before internal-entry alignment
	adapterReturnReferenced bool   // cross-tail reuse embeds the local return PC; keep that tail local
	trapBodyOff             int    // complete shared trap body start; zero when not emitted
	trapBodyEnd             int    // complete shared trap body end before any literal pool
	entryTrapEnd            int    // checks before value-pinned globals are initialized
	guardMode               bool   // elide inline bounds checks; rely on guard-page + SIGSEGV trap
	boundsFacts             bool   // P6.1 straight-line bounds-check elision enabled (explicit mode)
	interruptible           bool   // emit context-cancellation polls at entries and loop headers
	selfEntryAfterPoll      int    // private entry for recursive calls in a non-yielding task
	pollBeforeBodyOnly      bool   // a non-yielding TinyGo task checks for pending interruption in the prologue
	lazyZero                bool   // defer declared-local zeroing for small call+memory functions
	skipFence               bool   // call-free leaf with a provably small frame: no stack-fence check
	frameElided             bool   // register-homed call-free reg-ABI leaf: frameSize is 0 (see elideRegisterOnlyFrame)
	threadedMemory0         bool   // route shared memory zero through the private instance directory
	hasLoop                 bool   // retain loop alignment until it becomes a relaxable fragment
	selfTailLoop            bool   // helper-free integer self tails retain this activation
	localTailLeaf           bool   // helper-free local integer tails make no native calls
	selfTailEntry           int    // re-entry after parameters, before declared-local initialization
	compactLoopAlign32      bool   // small bodies use a full 32-byte loop fetch block
	bmi2Rorx                bool   // use non-destructive rotates below the dense-code crossover
	linearSumLoop           uint32 // packed +1 address/accumulator locals for one exact active loop
	linearSumLoopDepth      uint16 // control depth owning linearSumLoop; zero when inactive
	lastLoopPollStart       int    // loop backward target for the most recent loop-header poll
	lastLoopPollEnd         int    // first code offset after that poll
	canonicalI32Uses        uint8  // saturated eligible uses; first two retain conservative code
	hasJumpTableData        bool   // typed embedded data is remapped, but branches retain fixed widths

	// A bounded tee value stays valid until its local changes or control merges.
	// The one-based local index makes zero the empty state.
	minBoundLocal   uint32
	minBoundMaximum uint32

	// memSizeReg caches the ordinary linear-memory size in bytes, or the stable
	// backing base for shared memory when shared-memory-base is enabled, in a
	// dedicated register for the whole module (WARP's REGS::memSize, which reserves
	// RSI when bounds checks are on). regNone in guard mode or when the module has
	// no memory. wago's ABI keeps RSI busy at every call boundary (trap/linMem), so
	// R15 is used instead: it has no fixed role, so it is preserved by construction
	// across wasm→wasm calls (reserved out of every pool module-wide), refreshed by
	// memory.grow, and established once at every offset-0 entry (wrapper prologue /
	// reg-ABI adapter — the only ways an activation enters from Go).
	memSizeReg Reg
	// memSizeRegionalLease means R15 is available to the straight-line regional
	// local cache. The function does not grow memory or call, so each bounds check
	// may read the stable size from basedata; reload R15 before the internal return
	// to preserve the module register ABI.
	memSizeRegionalLease bool
	// reserved is the module-wide never-allocatable register set: memSizeReg and
	// the module-pinned global registers.
	reserved regMask
	// singleRegResult: this function uses the register-return ABI with exactly one
	// result. Its exits produce that result directly in the return register — RAX
	// (int) or XMM0 (float) — via the WARP-style target hint, skipping the
	// flush-to-slot-0 + epilogue-reload round trip. resultFloat/resultF64 cache the
	// result's type for that placement.
	singleRegResult bool
	resultFloat     bool
	resultF64       bool
	regMerge        bool // reconcile single-result blocks in mergeReg/mergeFReg

	// call_indirect immutable-local-table specialization (see computeModuleHints).
	// Each admitted table has a finite proof that every non-null entry targets this
	// module, so no home/tag fork is needed; uniform type and monomorphic target
	// facts remain table-specific.
	immutableTables         []immutableTableHint
	stagedTailDescriptors   bool
	sharedTailAdapterReturn bool
	referenceWrapperTargets []bool

	// One-entry linear-memory store forwarding window. The value register is
	// protected in f.pinned until an exact load consumes it or any non-local.get
	// opcode invalidates it; address identity is deliberately limited to a local.
	storeFwd storeForward
	// Keep the extra protected register out of large/high-pressure functions.
	storeForwardOK bool

	// globalCellReg caches the cell pointer (&global[globalCellIdx]) of the most
	// recently accessed global in a register across a straight-line run, so repeated
	// accesses skip re-deriving that loop-invariant pointer. regNone when not cached;
	// invalidated at every flush (calls + control-flow boundaries). See globals.go.
	globalCellReg Reg
	globalCellIdx uint32

	// Straight-line bounds-check certificates (P6.1). Each entry records a stable
	// local/global address source and the largest checked extent. Keeping a small
	// set instead of one entry lets interleaved accesses to a few arrays reuse
	// their independent proofs without growing state with the function's locals.
	boundsCerts       [8]boundsCert
	boundsScanWork    uint32 // total decoded straight-line bounds lookahead
	nextBoundsCert    uint8
	boundsCertSources uint64 // conservative source filter; zero proves the set is empty

	// globalReg[g] value-pins hot mutable-int global g in a register for the whole
	// function, sharing the GP pin pool with hot locals (WARP's model). The value is
	// loaded once in the prologue and every access reads/writes the register directly
	// (no per-access memory traffic); dirty values are written back to the cell at the
	// epilogue. In call-making functions the value is spilled to / reloaded from the
	// cell around each internal call for coherence, so only globals accessed in a
	// CALL-FREE loop are pinned there (the spill/reload lands on out-of-loop calls).
	// regNone when g is not pinned. See globals.go / assignPinnedLocals.
	globalReg []Reg // high bit records a dirty value pin; physical registers are below 16
	t1Live    *shared.T1LocalLiveness
	// Keep synchronization work bounded by physical pins, in global-index order.
	globalPinIndices [16]uint32
	nGlobalPins      uint8

	// moduleGlobals is the bounded module-owned set of MODULE-pinned globals. Every
	// function holds each global's live value in the SAME reserved register, making it a
	// whole-module invariant like RBX/linMem — register-ABI calls and returns
	// carry no spill/reload for it at all. The cell is synced only at the
	// wasm↔native boundary (offset-0 prologues/epilogues, adapter exit, trap
	// stubs) and around wrapper-ABI calls (whose callee's offset-0 prologue
	// reloads). This is what makes the AssemblyScript shadow-stack pointer
	// (touched in every function) free at call boundaries.
	moduleGlobals []moduleGlobalPin
	// moduleGlobalRegionalLease is a module-global register which this function
	// proves it never reads or writes. Its incoming value is saved in a dedicated
	// frame slot outside the canonical operand/result area while the bounded
	// regional cache borrows the register, then restored on every return/trap.
	moduleGlobalRegionalLease     Reg
	moduleGlobalRegionalLeaseSlot uint32

	// Control-flow state (Phase 3).
	nonzeroCtrlHeights int         // active frames retaining an operand prefix or deferred if recipe
	ctrl               []ctrlFrame // open block/loop/if/try frames; ctrl[0] is the function frame
	unreachable        bool        // in dead code after an unconditional branch/trap
	ehTryDepth         int         // live reachable try_table records; bounded by ehTryCap
	ehRootCount        int         // compile-time assigned fixed exception roots; bounded by ehRootCap
	ehTryCap           int         // this function's reserved try_table records (max nesting depth)
	ehRootCap          int         // this function's reserved exception roots (catch_ref clauses)

	// sc holds per-function scratch whose backing is reused across the module:
	// The intrusive return chain, brFoldSites and trapSites live there so each
	// function rewinds their state (sc.reset) rather than reallocating. See scratch.
	sc *scratch

	// Call state (Phase 4).
	relocs []callReloc // CallRel32 sites to patch at module layout

	// localBase/inlineDepth/inlineRetFrame kept zeroed for remaining T1 guards.
	localBase      int
	inlineDepth    int
	inlineRetFrame int

	// importBindings selects imported-call lowering. Production compilation uses
	// Dynamic bindings so each call loads its wrapper target and contexts from the
	// per-instance dispatch table; immediate bindings remain for low-level tests.
	importBindings []ImportBinding

	// syncHostCalls is set when the module has any returning host import, so every
	// host call in the module uses the synchronous control frame (callHostSync)
	// rather than the async log — the two share offCustomCtx and must not both be
	// live. Computed once per module in zT1CompileFunc.
	syncHostCalls            bool
	dynamicHostFast          bool
	nativeImportTargetCached bool
	syncHostSlots            int  // symmetric control-frame capacity; >64 selects the wide extension
	gcTypeSubtypingRefTest   bool // typed function tests/casts resolve exact declared type identity after dynamic loads
	gcStructHelpers          bool // exact staged numeric struct ops use the same parked Go re-entry frame
	gcArrayHelpers           bool // exact staged numeric array ops use the same parked Go re-entry frame
	gcV6ABI                  bool // v6 WasmGC cage+MutatorCtx inline ABI (R12=CAGE_BASE, R13=MUTATOR_CTX)
	coldLarge                bool
	v6StructType             uint32
	v6StructField            uint32
	v6ArrayType              uint32
	gcFrameRoots             *shared.GCFrameRootPlan
	gcCallsiteIndex          int
	compactFrameHeader       bool // register ABI: no wrapper results-pointer header
	calleeSavedABI           bool
	calleeSavedGPMask        regMask
	calleeSavedFPMask        regMask
	calleeSaveFP16           bool
	calleeSavedLocalMask     uint64 // locals 0..63 pinned in callee-saved regs (excluding GC frame roots)
	localConstMask           uint64 // locals 0..63 holding known straight-line constant in sc.localConstVal
	calleeSaveGP             regMask
	calleeSaveFP             regMask
	freserved                regMask
	calleeSaveBytes          int
	nativeStructAllocType    uint32 // type index + 1 for the next gcStructAllocOne call
	nativeStructAllocVirtual bool
	nativeStructAllocDead    bool // next native struct allocation may omit unreachable scalar payload stores
	nativeStructDirectUsed   bool // preceding struct helper retained pinned registers
	nativeArrayAlloc         gcArrayAllocStubSite

	// stats collects per-function codegen counters. nil
	// unless the caller requested collection, in which case every counter method
	// is a no-op — the hot compile path is unaffected. See stats.go.
	stats  *CodegenStats
	policy CodegenPolicy
}
