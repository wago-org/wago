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
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/internal/functionworkers"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// regMergeEnabled turns on WARP-style register reconciliation of single-int-result
// block/if merges instead of the
// flush-to-slot + reload. Default ON (fib_rec −13.7%, json-as serialize −1.5%, no
// regressions; validated against the spec suite + full corpus differential).
// WAGO_REG_MERGE=0 restores the slot path — kept as the reference oracle for A/B.
// regMergeEnabled carries a single scalar block/if result in the target merge
// register across converged edges. WAGO_REG_MERGE=0 is the legacy rollback;
// the architecture-specific name is the public A/B oracle going forward.
var regMergeEnabled = os.Getenv("WAGO_ARM64_NO_REG_MERGE") != "1" && os.Getenv("WAGO_REG_MERGE") != "0"

var layoutPaddingSkipEnabled = os.Getenv("WAGO_ARM64_NO_LAYOUT_PADDING_SKIP") != "1"

// directGoImportEnabled bypasses cross-instance marshaling for bound Go imports
// in bounded numeric functions. The dispatch tag remains an instance decision.
var directGoImportEnabled = os.Getenv("WAGO_ARM64_NO_DIRECT_GO_IMPORT") != "1"

// uxtwAddEnabled gates folding i64.add(x, i64.extend_i32_u(y)) into a single
// UXTW extended-register add. On by default; WAGO_ARM64_NOUXTW=1 disables it for
// A/B measurement.
var uxtwAddEnabled = os.Getenv("WAGO_ARM64_NOUXTW") != "1"

// valueFactsEnabled carries bounded upper-zero and boolean provenance on Valent
// nodes. WAGO_ARM64_NOPROVENANCE=1 retains the pre-facts path for A/B checks.
var valueFactsEnabled = os.Getenv("WAGO_ARM64_NOPROVENANCE") != "1"

// mergeNextUseEnabled avoids forward-edge local reloads when bounded lookahead
// proves the local is overwritten or dead before its next read. Loop and EH
// targets stay conservative. WAGO_ARM64_NO_MERGE_NEXT_USE=1 restores eager loads.
var mergeNextUseEnabled = os.Getenv("WAGO_ARM64_NO_MERGE_NEXT_USE") != "1"

// countedLoopLatchEnabled folds exact non-interruptible top-tested countdown
// loops onto their decrement flags. WAGO_ARM64_NO_COUNTED_LOOP_LATCH=1 keeps
// the ordinary header-test backedge.
var countedLoopLatchEnabled = os.Getenv("WAGO_ARM64_NO_COUNTED_LOOP_LATCH") != "1"

// callFreeLoopColdExitEnabled moves local-slot reconciliation from a conditional
// exit's hot fall-through into its taken edge when the exited loop cannot call.
// RuntimeConfig optimization selection restores eager edge reconciliation.
var callFreeLoopColdExitEnabled = os.Getenv("WAGO_ARM64_NO_CALLFREE_LOOP_COLD_EXIT") != "1"

// These two switches isolate the loop-header and nested-region halves of the
// call-free state experiment. They remain separate from cold-edge placement so
// each mechanism can be measured against the same generated control flow.
var callFreeLoopEntryEnabled = os.Getenv("WAGO_ARM64_NO_CALLFREE_LOOP_ENTRY") != "1"
var callFreeLoopRegionEnabled = os.Getenv("WAGO_ARM64_NO_CALLFREE_LOOP_REGION") != "1"

// localLoopPinsEnabled lets direct same-instance calls inside loops use the
// existing STACK_REG-managed extended pin pool. Imports, indirect calls and
// tables retain the callee-saved-only pool. The switch is an A/B rollback.
var localLoopPinsEnabled = os.Getenv("WAGO_ARM64_NO_LOCAL_LOOP_PINS") != "1"

// weightedScalarMergeEnabled reserves the canonical merge register in
// call-free functions with loop-hot scalar result joins. It changes only the
// whole-function pin choice; structured-control convergence remains unchanged.
var weightedScalarMergeEnabled = os.Getenv("WAGO_ARM64_NO_WEIGHTED_SCALAR_MERGE") != "1"

// memcopyQPairsEnabled halves the load/store instruction count in the 32- and
// 64-byte dynamic memory.copy loops. WAGO_ARM64_NO_MEMCOPY_QPAIRS=1 restores
// independent Q-register loads/stores for differential testing.
var memcopyQPairsEnabled bool

// sharedAdaptersEnabled lets compact code replace byte-identical register-ABI
// host adapters with eight-byte function-local target thunks plus one cold
// module copy. WAGO_ARM64_NO_SHARED_ADAPTERS=1 retains adapter-tail sharing.
var sharedAdaptersEnabled = os.Getenv("WAGO_ARM64_NO_SHARED_ADAPTERS") != "1"

// smallFrameAdjustEnabled replaces the fixed MOVZ+MOVK+SUB/ADD frame sequences
// with one immediate SP adjustment for the overwhelmingly common <=4095-byte
// frames. The reserved trailing words become NOPs so code offsets stay stable.
// WAGO_ARM64_NOSMALLFRAME=1 restores the wide uniform sequence for A/B checks.
var smallFrameAdjustEnabled = os.Getenv("WAGO_ARM64_NOSMALLFRAME") != "1"

// frameElideRegHomed extends frame elision to call-free leaves that keep extra
// locals (beyond params) permanently in registers — the reserved local slots are
// never touched, so the SUB/ADD SP pair is dead. Off restores the old
// preserveCallerPins-only gate for A/B and rollback checks.
var frameElideRegHomed = os.Getenv("WAGO_ARM64_NO_FRAME_ELIDE_REGHOMED") != "1"

// inlineCallFreeHintsEnabled lets frame/register planning use the post-inline
// fact that no native call remains. Disable only for A/B and rollback checks.
var inlineCallFreeHintsEnabled = os.Getenv("WAGO_ARM64_NO_INLINE_CALLFREE") != "1"

// immutableLocalTableEnabled specializes call_indirect when the one-pass module
// scan proves table 0 cannot change and every non-null entry is a same-module
// function. WAGO_ARM64_NO_IMMUTABLE_TABLE=1 restores the general home-tag fork.
var immutableLocalTableEnabled = os.Getenv("WAGO_ARM64_NO_IMMUTABLE_TABLE") != "1"

// entryParamPairsEnabled packs adjacent wrapper-ABI scalar parameter homes into
// pair loads/stores. Register-ABI entries retain scalar stores: their immediate
// scalar-reload workloads measured slower with STP on current Apple cores.
// The environment switch retains exact scalar lowering for A/B.
var entryParamPairsEnabled = os.Getenv("WAGO_ARM64_NO_ENTRY_PARAM_PAIRS") != "1"

// entryZeroPairsEnabled packs adjacent declared-local zero stores into one
// offset STP. The environment switch retains exact single-store lowering for A/B.
var entryZeroPairsEnabled = os.Getenv("WAGO_ARM64_NO_ENTRY_ZERO_PAIRS") != "1"

// immutableTableTypeEnabled removes call_indirect's dynamic type check only
// when every possible non-null entry in the immutable local table has one
// proven structural function type.
var immutableTableTypeEnabled = os.Getenv("WAGO_ARM64_NO_IMMUTABLE_TABLE_TYPE") != "1"

// linearStoreForwardEnabled keeps an owned full-width store value across a very
// short, side-effect-free local.get window and forwards an exact same-address
// load. WAGO_ARM64_NOMEMFWD=1 restores the load for A/B and rollback checks.
var linearStoreForwardEnabled = os.Getenv("WAGO_ARM64_NOMEMFWD") != "1"

// The switches below isolate register-lifetime changes while the ARM64 WIP is
// validated against high-pressure corpus functions. Each disabled path restores
// the immediately preceding code shape; keep them package-init constants so a
// parent/child corpus run can A/B one compiler mechanism per fresh process.
var (
	extendedFPPinsEnabled   = os.Getenv("WAGO_ARM64_NO_EXTFPPINS") != "1"
	threeOperandSinkEnabled = os.Getenv("WAGO_ARM64_NO3OPSINK") != "1"
	oldDestRHSSinkEnabled   = os.Getenv("WAGO_ARM64_NO_OLDDEST_RHS") != "1"
	callFreeX8PinEnabled    = os.Getenv("WAGO_ARM64_NO_X8PIN") != "1"
	leafScratchPinsEnabled  = os.Getenv("WAGO_ARM64_NO_LEAF_SCRATCH_PINS") != "1"
	entryArgPinsEnabled     = os.Getenv("WAGO_ARM64_NO_ENTRY_ARG_PINS") != "1"
	unaryLocalSinkEnabled   = os.Getenv("WAGO_ARM64_NOUNARYSINK") != "1"
	teeLocalSinkEnabled     = os.Getenv("WAGO_ARM64_NOTEESINK") != "1"
	// v128LocalPinsEnabled caches hot v128 locals in NEON V registers for the whole
	// function, exactly like the scalar-float pin pool. Calls spill and lazily
	// restore the full 128 bits through the existing local-state machinery; the
	// AAPCS64 callee-saved low half alone is not sufficient for a vector local.
	v128LocalPinsEnabled bool
)

// mergeReg is the canonical register a single-int-result block's value is
// reconciled into at every edge (fall-through, br, br_if, br_table) so the merge
// needs no slot round trip. X15 is a plain allocatable GPR (frameless backend),
// not a pinned-local (X19-X23) or fixed-role scratch — the arm64 analog of amd64's
// RBP merge register.
const mergeReg = X15

// mergeFReg is mergeReg's float counterpart: the canonical V register a single-
// float-result block/if is reconciled into. V15 is a freely-allocatable float
// temp, not a pinned-float-local (V8-V14).
const mergeFReg Reg = 15

type functionRepresentationLimit uint8

const (
	functionRepresentationOK functionRepresentationLimit = iota
	functionRepresentationReturnSite
	functionRepresentationFrameEnd
	functionRepresentationCallReloc
	functionRepresentationBranchRange
	functionRepresentationADRRange
)

// fn holds the per-function code-generation state — the port's equivalent of
// WARP's Compiler/backend working set. One is created per compiled function.
type fn struct {
	privateZeroFillSites    []privateZeroFillSite
	gcHelperUses            uint64
	atomicHelperUses        uint8
	cacheImportDispatch     bool
	sharedNativePins        bool
	cacheNativeImportTarget bool
	nativeImportRouter      int
	requiresLSE             bool // selected optional instructions in this function
	scalarSummary           shared.ScalarSummary
	dotLoop                 *dotLoopState
	byteReduceLoop          *byteReduceState
	filledCopyEnd           uint32
	filledCopyByte          byte
	popcountLoopWork        uint16
	shiftedALUShortEnd      int
	shiftedALUAddressLocals uint64
	shiftedALUAddress       bool
	floatMapScatterWork     uint16
	scopedConstWork         uint16
	loopLocalLeaseWork      uint16
	integerWordMapWork      uint16
	integerLoadMapWork      uint16
	maxSumWork              uint16
	pureReduce              *pureReduceJoin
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
	locals           []localDef
	pinnedLocalMask  regMask
	fpinnedLocalMask regMask

	// Bounded straight-line local intervals. A nonzero last-get offset plus the
	// score marks eligibility; locals[x].reg exists only while the cache is live.
	intervalLast       []uint32
	intervalScore      []uint32
	intervalEvents     []intervalLocalEvent
	intervalHead       []uint32
	intervalOwner      [32]int
	intervalActive     int
	intervalCalls      bool
	intervalControl    bool
	intervalNext       bool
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
	immutablePreparedTargets []uint64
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
	globalReg []Reg // high bit records a dirty value pin; physical registers are below 32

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
	inlineTargets inlineTargetTable
	inlineBase    map[int]int
	localBase     int
	inlineDepth   int
	// Read-only pair splices can read an original caller local directly. The
	// emitted stack references retain its original index, so setLocal preserves
	// their get-time values before any subsequent caller mutation.
	inlineForward           [4]uint32
	inlineForwardN          uint32
	loopLocalParams         loopLocalParamHomes
	loopLocalLease          loopLocalLease
	inlineTailLoopFrame     int // index+1 of synthetic self-tail loop while inlining
	inlineWriteVersions     [5]uint32
	inlineNonzeroPredicates [8]uint32
	// inlineRetFrame is the f.ctrl index of the synthetic block frame standing in
	// for an inlined control-flow callee's function boundary: `return` inside the
	// callee branches to it (not the real function frame). 0 when not inside such a
	// splice (the synthetic frame is always at index >= 1, above ctrl[0]=cfFunc).
	inlineRetFrame int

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
	// live. Computed once per module in compileFunc.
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
	gcArrayHelpers            bool
	gcFrameRoots              *shared.GCFrameRootPlan
	gcCallsiteIndex           int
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

func (f *fn) opt(option optimization.Option) bool {
	return f.policy.Selection.EnabledResolvedOption(option)
}

// transient holds buffers reused across function compilations by one worker.
// Operands and other buffers that can hold Go pointers are cleared before the
// worker retires their backing storage.
type transient struct {
	inlineBasePool    map[int]int
	endsPool          [][]uint32
	tmpRoots          []nodeID
	tmpTypes          []machineType
	tmpTypes2         []machineType
	tmpGCRoots        []bool
	tmpGCRoots2       []bool
	tmpGCOffsets      []uint32
	tmpFlushTypes     []machineType
	tmpRegs           []Reg
	tmpStackSlots     []uint32 // operand slot prefixes; successful native frames fit uint32 exactly
	tmpMoves          []regMove
	tmpLabels         []uint32
	tmpDeferred       []deferredArg
	loopSetLocals     []uint16
	edgeScratch       []byte
	tmpIntervalEvents []intervalLocalEvent
	tmpIntervalIndex  []uint32
	tmpWideTraffic    []uint32
	floatPool         []floatPoolConst
	floatPoolSites    []floatPoolSite
}

type storeForward struct {
	valid  bool
	reg    Reg
	typ    machineType
	local  int
	offset uint64
	size   int
}

type gpCand struct {
	score  uint32
	idx    uint32
	global bool
}

func gpCandBefore(a, b gpCand) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.global != b.global {
		return !a.global // tie: prefer a local value over a global pointer
	}
	return a.idx < b.idx
}

func insertGPCandidate(storage []gpCand, count int, candidate gpCand) int {
	top := storage[:count]
	position := len(top)
	for i := range top {
		if gpCandBefore(candidate, top[i]) {
			position = i
			break
		}
	}
	if position == len(storage) {
		return count
	}
	if count < len(storage) {
		count++
	}
	copy(storage[position+1:count], storage[position:count-1])
	storage[position] = candidate
	return count
}

func insertLocalCandidate(storage []uint16, count int, candidate uint16, scores []uint32) int {
	top := storage[:count]
	position := len(top)
	candidateScore := localHotness(scores[candidate])
	for i, local := range top {
		score := localHotness(scores[local])
		if candidateScore > score || candidateScore == score && candidate < local {
			position = i
			break
		}
	}
	if position == len(storage) {
		return count
	}
	if count < len(storage) {
		count++
	}
	copy(storage[position+1:count], storage[position:count-1])
	storage[position] = candidate
	return count
}

type deferredArg struct {
	root   nodeID
	target Reg
}

var alignPad [32]byte

func align16(n int) int { return (n + 15) &^ 15 }

func alignmentPadding(off int, log2 uint8) int {
	if log2 < 2 {
		log2 = 2
	}
	align := 1 << log2
	return (-off) & (align - 1)
}

// functionStartPadding makes optional entry alignment a policy-owned, costed
// choice. Ordinary code keeps addressable entries aligned and admits statically hot
// or large bodies when their Wasm size or loop call sites amortize the padding.
func functionStartPadding(off, bodyBytes int, hostAdapter bool, hints funcHints, policy CodegenPolicy) int {
	flags := boolFlag(hostAdapter, layoutHostAdapter) | boolFlag(hints.flags.has(hintHasLoop), layoutHasLoop) | boolFlag(hints.flags.has(hintHasCall), layoutHasCall) | boolFlag(hints.flags.has(hintCallsSelf), layoutCallsSelf)
	return functionStartPaddingFlags(off, bodyBytes, flags, functionExtraLayout(hints, policy), policy)
}

const (
	entryScopedFloat uint8 = 1 << iota
	entryLoopCallTarget
)

func functionExtraLayout(hints funcHints, policy CodegenPolicy) uint8 {
	return boolFlag(scopedFloatFunctionLayout(hints, policy), entryScopedFloat) |
		boolFlag(hints.flags.has(hintHasInlineLoopCall), entryLoopCallTarget)
}

func scopedFloatFunctionLayout(hints funcHints, policy CodegenPolicy) bool {
	return scopedLoopFloatConstsEnabled && !policy.CompactNative && policy.EnabledOption(optScopedLoopFloatConst) &&
		hints.localCount <= pollFreeLoopPhaseMaxLocals &&
		hints.flags.has(hintHasLoop) && hints.flags.has(hintHasCall) && hints.flags.has(hintHasFloatConst) &&
		!hints.flags.has(hintModuleEH)
}

func boolFlag(on bool, flag uint8) uint8 {
	if on {
		return flag
	}
	return 0
}

func functionStartPaddingFlags(off, bodyBytes int, flags, extra uint8, policy CodegenPolicy) int {
	mandatory := alignmentPadding(off, 2)
	if extra&entryScopedFloat != 0 {
		return alignmentPadding(off, 5)
	}
	optional := alignmentPadding(off, policy.FunctionAlignLog2)
	if optional == mandatory || policy.FunctionAlignLog2 <= 2 {
		return mandatory
	}
	if flags&layoutHostAdapter != 0 {
		return optional
	}
	// A direct call inside a loop amortizes up to 12 bytes of padding even for a
	// tiny leaf. Its entry must not depend on the preceding function's size.
	if extra&entryLoopCallTarget != 0 && optional <= 12 {
		return optional
	}
	if flags&(layoutHasLoop|layoutHasCall|layoutCallsSelf) == 0 && bodyBytes < 256 {
		return mandatory
	}
	budget := min(12, bodyBytes/16)
	if optional <= budget {
		return optional
	}
	return mandatory
}

func (f *fn) alignCode(log2 uint8) int {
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

func asmCapForBody(bodyLen int) int {
	// A direct lowering usually emits several native bytes per wasm byte. Reserve
	// enough for small/medium functions to avoid repeated encoder slice growth,
	// but clamp so a huge wasm body cannot force a huge speculative allocation.
	const (
		minAsmCap = 128
		maxAsmCap = 64 << 10
	)
	capHint := 64 + bodyLen*4
	if capHint < minAsmCap {
		return minAsmCap
	}
	if capHint > maxAsmCap {
		return maxAsmCap
	}
	return capHint
}

type compileAttemptStage uint8

const (
	attemptStarting compileAttemptStage = iota
	attemptHasFunction
	attemptOwnsBuffers
)

// scratch bundles the per-function compile buffers reused across all functions in
// one module compile. Every field is pure scratch that never outlives a
// function's compile — the emitted code is copied into the module buffer before
// the next function runs — so reset-and-reuse replaces per-function allocation.
// Compile is sequential, so a single scratch is shared safely.
type scratch struct {
	mappedOperands   bool
	nativeImportFast bool // isolated guarded variant compilation only
	taskDirectCalls  bool // the local call graph stays in native code
	attemptStage     compileAttemptStage
	scalar           shared.ScalarState

	stack                 *stack      // the valent-block operand stack
	stackCap              int         // deferred initial reservation for function-level fallback
	controlCap            int         // target control frames, reserved with the first fallback
	asm                   *a64.Asm    // the AArch64 encoder byte buffer
	fnState               fn          // per-function compiler state, reused across the module
	bodyReader            wasm.Reader // outer body cursor; inlined bodies have their own readers
	gpPinPool             [24]Reg     // rebuilt before pin assignment
	floatMapScratch       *floatMapPlan
	wordMapScratch        *integerWordMapPlan
	symbolicLoop          *symbolicLoopScratch
	linearTreePlan        *linearIntegerTree
	compareAndPlan        *compareAndPlan
	classifier            wasm.ModuleInstructionClassifier
	moduleTypes           moduleTypeCache
	hostSegmentProofs     *shared.HostSegmentProofs
	directPrepared        bool
	directPreparedLight   bool
	directPreparedBounded bool
	relocs                []callReloc

	retSiteHead             uint32 // word index+1; links live in unresolved B immediates
	ctrl                    []ctrlFrame
	ctrlMerges              []ctrlFrameMerge
	ctrlExtras              []ctrlFrameMergeExtra
	ctrlExtraFree           uint32
	ctrlRoots               []ctrlFrameRoots
	functionResultTypeArena [maxScratchFunctionResults]machineType
	trapSites               [trapAtomicUnaligned + 1][]trapSite
	trapArena               *operandArena
	branchTargets           []uint64
	branchTargetInline      [64]uint64 // one bit per instruction; covers 16 KiB of native code
	repeatedStoreOrigins    [64]uint64 // bounded Wasm-store origin bits for one candidate function
	repeatedStoreOriginsSet bool
	repeatedStoreOriginsN   uint16       // conservative admission count; rollback may overcount
	finalizerMarkers        map[int]bool // validation-only inventory
	brTableStubAt           []int        // duplicate-heavy jump-table target positions by control depth
	finalFragments          []finalizerFragment
	reuseData               []reuseDataRange
	noIndexedReuse          bool
	compaction              *compactionSites
	deadHoleN               uint8
	branchNextN             uint8
	singleBitTestN          uint8
	deadHoleOverflow        bool
	fragmentOverflow        bool
	hasBranchTargets        bool
	hasPCRelative           bool
	nodeScratchReserved     uint64
	nodeScratchPeak         uint64
	nodeScratchDiscarded    uint64
	controlScratchReserved  int
	controlScratchPeak      int
	controlScratchDiscarded int
	controlMergePeak        int
	controlMergeDiscarded   int
	controlExtraPeak        int
	controlExtraDiscarded   int
	controlRootsPeak        int
	controlRootsDiscarded   int
	adapterTemplate         adapterTemplateCache
	// adapterBacklink caches, for this scratch's single module, whether any
	// function has a dynamic call (call_ref/return_call_ref and friends).
	adapterBacklinkKnown bool
	adapterBacklink      bool
	transient
}

// compactionSites keeps optional size-changing rewrites out of the normal
// compiler worker's object. Counts in scratch reset the arrays for reuse.
type compactionSites struct {
	deadHoles  [maxFinalizerDeletions]int
	branches   [maxFinalizerDeletions]int
	singleBits [maxFinalizerDeletions]singleBitTestSite
	deletions  [maxFinalizerDeletions]shared.DeletedRange
	offsets    shared.OffsetMap
}

func (sc *scratch) compactionStorage() *compactionSites {
	if sc.compaction == nil {
		sc.compaction = new(compactionSites)
	}
	return sc.compaction
}

// moduleNeedsAdapterBacklink reports whether functions of this module carry the
// adapter backlink: only a module with return_call_ref can tail-enter an
// internal descriptor from a wrapper-ABI caller. The dynamic-call hint bit is a
// cheap superset; without hints the backlink is emitted.
func (sc *scratch) moduleNeedsAdapterBacklink(calleeHints []funcHints) bool {
	if sc == nil || calleeHints == nil {
		return true
	}
	if !sc.adapterBacklinkKnown {
		for i := range calleeHints {
			if calleeHints[i].hasUnsupportedDynamicCall() {
				sc.adapterBacklink = true
				break
			}
		}
		sc.adapterBacklinkKnown = true
	}
	return sc.adapterBacklink
}

const maxCachedAdapterBytes = 256

// Repeated adapters start with one inline entry. Modules alternating among
// several signatures promote to a bounded worker-local table. Each slot still
// requires a repeated immutable type/register key before copying its template.
// Unique types allocate no per-signature backing or parameter/result copies.
type adapterTemplateCache struct {
	adapterTemplateEntry
	ways   *[16]adapterTemplateEntry
	misses uint8
}

func adapterTemplateSlot(ft *wasm.CompType) uintptr {
	p := uintptr(unsafe.Pointer(ft))
	return ((p >> 4) ^ (p >> 9)) & 15
}

func (c *adapterTemplateCache) lookup(ft *wasm.CompType, memSize Reg) ([]byte, int, int, bool) {
	if c.ways != nil {
		return c.ways[adapterTemplateSlot(ft)].lookup(ft, memSize)
	}
	return c.adapterTemplateEntry.lookup(ft, memSize)
}

func (c *adapterTemplateCache) observe(ft *wasm.CompType, memSize Reg, code []byte, returnOff, endOff int) {
	if c.ways != nil {
		c.ways[adapterTemplateSlot(ft)].observe(ft, memSize, code, returnOff, endOff)
		return
	}
	if c.candidate == ft && c.candidateMemSize == memSize && (c.typ != ft || c.memSize != memSize) {
		c.misses++
	}
	c.adapterTemplateEntry.observe(ft, memSize, code, returnOff, endOff)
	if c.misses == 8 {
		c.ways = new([16]adapterTemplateEntry)
		if c.n != 0 {
			c.ways[adapterTemplateSlot(c.typ)] = c.adapterTemplateEntry
		}
	}
}

type adapterTemplateEntry struct {
	candidate        *wasm.CompType
	typ              *wasm.CompType
	n                uint16
	returnOff        uint16
	endOff           uint16
	candidateMemSize Reg
	memSize          Reg
	code             [maxCachedAdapterBytes]byte
}

func (c *adapterTemplateEntry) lookup(ft *wasm.CompType, memSize Reg) (code []byte, returnOff, endOff int, ok bool) {
	if c.typ != ft || c.memSize != memSize || c.n == 0 {
		return nil, 0, 0, false
	}
	return c.code[:c.n], int(c.returnOff), int(c.endOff), true
}

func (c *adapterTemplateEntry) observe(ft *wasm.CompType, memSize Reg, code []byte, returnOff, endOff int) {
	if len(code) > len(c.code) || returnOff <= 4 || returnOff > len(code) || endOff > len(code) {
		c.candidate = nil
		return
	}
	if c.candidate != ft || c.candidateMemSize != memSize {
		c.candidate = ft
		c.candidateMemSize = memSize
		return
	}
	copy(c.code[:], code)
	c.typ = ft
	c.memSize = memSize
	c.n = uint16(len(code))
	c.returnOff = uint16(returnOff)
	c.endOff = uint16(endOff)
}

type trapSite struct {
	branch   uint32
	function uint32
	pc       uint32
}

// scratchState keeps low-level backend tests able to exercise an isolated fn.
// Production compilation always installs the module-owned scratch explicitly.
func (f *fn) scratchState() *scratch {
	if f.sc == nil {
		f.sc = &scratch{}
	}
	return f.sc
}

func newScratch() *scratch {
	return newScratchWithStackCap(defaultStackArenaCap)
}

func newScratchWithStackCap(stackCap int) *scratch {
	stack := newStackWithCap(stackCap)
	_, reserved := stack.nodeMemory()
	return &scratch{stack: stack, asm: &a64.Asm{}, nodeScratchReserved: reserved, nodeScratchPeak: reserved}
}

type compileScratchOwner struct {
	scratch scratch
	stack   stack
	asm     a64.Asm
}

func (o *compileScratchOwner) prepare(stackCap int) *scratch {
	o.scratch.stack = &o.stack
	o.scratch.asm = &o.asm
	o.scratch.stackCap = stackCap
	return &o.scratch
}

// newCompileScratch defers target operand storage until the first fallback.
func newCompileScratch(stackCap int) *scratch {
	return new(compileScratchOwner).prepare(stackCap)
}

// One idle compiler can retain bounded, cleared control storage. No entry
// in the idle buffers can reference the previous module or its scratch.
const idleControlBufferBytes = 64 << 10

var idleSerialCompileScratch atomic.Pointer[compileScratchOwner]

func takeSerialCompileScratch() *compileScratchOwner {
	if owner := idleSerialCompileScratch.Swap(nil); owner != nil {
		return owner
	}
	return new(compileScratchOwner)
}

func releaseSerialCompileScratch(owner *compileScratchOwner) {
	if !retainIdleControlStorage {
		*owner = compileScratchOwner{}
		idleSerialCompileScratch.CompareAndSwap(nil, owner)
		return
	}
	var frames []ctrlFrame
	var merges []ctrlFrameMerge
	if capacity := cap(owner.scratch.ctrl); capacity <= idleControlBufferBytes/int(unsafe.Sizeof(ctrlFrame{})) {
		frames = owner.scratch.ctrl[:0]
		clear(frames[:capacity])
	}
	if capacity := cap(owner.scratch.ctrlMerges); capacity <= idleControlBufferBytes/int(unsafe.Sizeof(ctrlFrameMerge{})) {
		merges = owner.scratch.ctrlMerges[:0]
		clear(merges[:capacity])
	}
	var endsPool [][]uint32
	var floatPlan *floatMapPlan
	var wordPlan *integerWordMapPlan
	var symbolicPlan *symbolicLoopScratch
	if runtime.GOOS == "darwin" {
		// Keep only fixed-size numeric workspaces in the idle owner. Each
		// recognizer resets its plan before inspecting another function.
		// Each entry owns at most maxRetainedEndsBufSites branch offsets.
		endsPool = owner.scratch.endsPool
		floatPlan = owner.scratch.floatMapScratch
		wordPlan = owner.scratch.wordMapScratch
		symbolicPlan = owner.scratch.symbolicLoop
	}
	*owner = compileScratchOwner{scratch: scratch{
		ctrl:            frames,
		transient:       transient{endsPool: endsPool},
		ctrlMerges:      merges,
		floatMapScratch: floatPlan,
		wordMapScratch:  wordPlan,
		symbolicLoop:    symbolicPlan,
	}}
	idleSerialCompileScratch.CompareAndSwap(nil, owner)
}

func (sc *scratch) ensureTargetStack() {
	if sc.stack.first != nil {
		return
	}
	var arena *operandArena
	if sc.mappedOperands {
		arena = newOperandArena()
	}
	sc.stack.initWithArena(sc.stackCap, arena)
	_, reserved := sc.stack.nodeMemory()
	sc.nodeScratchReserved = reserved
	sc.nodeScratchPeak = reserved
	sc.reserveControlFrames(sc.controlCap)
	sc.controlCap = 0
}

func (sc *scratch) reserveControlFrames(capacity int) {
	if capacity <= 0 {
		return
	}
	if sc.stack.first == nil {
		sc.controlCap = capacity
		return
	}
	if !retainIdleControlStorage || cap(sc.ctrl) < capacity {
		sc.ctrl = make([]ctrlFrame, 0, capacity)
	}
	sc.controlScratchReserved = cap(sc.ctrl)
	sc.controlScratchPeak = cap(sc.ctrl)
}

func (sc *scratch) reserveLocalScratch(capacity int) {
	if capacity <= 0 {
		return
	}
	sc.fnState.localType = make([]machineType, 0, capacity)
	sc.fnState.localSlot = make([]uint32, 0, capacity)
	sc.fnState.locals = make([]localDef, 0, capacity)
}

func (sc *scratch) noteControlScratch() {
	if capacity := cap(sc.ctrl); capacity > sc.controlScratchPeak {
		sc.controlScratchPeak = capacity
	}
	if capacity := cap(sc.ctrlMerges); capacity > sc.controlMergePeak {
		sc.controlMergePeak = capacity
	}
	if capacity := cap(sc.ctrlExtras); capacity > sc.controlExtraPeak {
		sc.controlExtraPeak = capacity
	}
	if capacity := cap(sc.ctrlRoots); capacity > sc.controlRootsPeak {
		sc.controlRootsPeak = capacity
	}
}

// finishControlWorker releases pointer-rich control frames before the parallel
// join allocates the final module image. No later phase reuses worker scratch.
func (sc *scratch) finishControlWorker() {
	if capacity := cap(sc.ctrl); capacity != 0 {
		clear(sc.ctrl[:capacity])
		sc.ctrl = nil
		sc.controlScratchDiscarded += capacity
	}
	if capacity := cap(sc.ctrlMerges); capacity != 0 {
		clear(sc.ctrlMerges[:capacity])
		sc.ctrlMerges = nil
		sc.controlMergeDiscarded += capacity
	}
	clear(sc.ctrlExtras[:cap(sc.ctrlExtras)])
	sc.controlExtraDiscarded += cap(sc.ctrlExtras)
	sc.ctrlExtras = nil
	sc.ctrlExtraFree = 0
	if capacity := cap(sc.ctrlRoots); capacity != 0 {
		clear(sc.ctrlRoots[:capacity])
		sc.ctrlRoots = nil
		sc.controlRootsDiscarded += capacity
	}
}

// maxScratchFunctionResults bounds owner-local signature lowering storage.
// Signatures above the active bound allocate for that function only.
const maxScratchFunctionResults = shared.FunctionResultScratchCapacity

// moduleStackArenaCap chooses the first operand-stack chunk reused across the
// serial module compile. Half the body bytes plus a density/local allowance
// estimates small functions. The saturated immediate-free count occupies header
// padding and is collected in the existing scan, without resolving more types.
// Larger modules keep the established 256-node geometric arena.
func moduleStackArenaCap(m *wasm.Module, hints []funcHints) int {
	if len(hints) != len(m.Code) || moduleHasMultiValueResults(m) {
		return defaultStackArenaCap
	}
	capHint := minStackArenaCap
	for i := range hints {
		fnCap := stackArenaCapForBody(len(m.Code[i].BodyBytes), int(hints[i].localCount)) + int(hints[i].immediateFreeOpCount())/2
		if fnCap >= defaultStackArenaCap {
			return defaultStackArenaCap
		}
		if fnCap > capHint {
			capHint = fnCap
		}
	}
	return capHint
}

func moduleHasMultiValueResults(m *wasm.Module) bool {
	for i := range m.Types {
		for j := range m.Types[i].SubTypes {
			ct := &m.Types[i].SubTypes[j].Comp
			if ct.Kind == wasm.CompFunc && len(ct.Results) > 1 {
				return true
			}
		}
	}
	return false
}

// serialStackArenaCap keeps the legacy growth path when lowering may expand one
// scanned instruction into uncounted nodes. This applies to spliced inline
// bodies, extension-owned custom recipes, and GC helper argument construction.
func serialStackArenaCap(m *wasm.Module, hints []funcHints, inlineTargets inlineTargetTable, expandedLowering bool) int {
	if !inlineTargets.empty() || expandedLowering {
		return defaultStackArenaCap
	}
	return moduleStackArenaCap(m, hints)
}

// workerStackArenaCap avoids multiplying one large function's initial arena by
// every parallel worker. Each worker keeps the established bounded growth path
// and allocates larger chunks only when it actually receives such a function.
func workerStackArenaCap(m *wasm.Module, hints []funcHints, inlineTargets inlineTargetTable, expandedLowering bool) int {
	capHint := serialStackArenaCap(m, hints, inlineTargets, expandedLowering)
	if capHint > defaultStackArenaCap {
		return defaultStackArenaCap
	}
	return capHint
}

func expandedStackLowering(opts CompileOptions) bool {
	return len(opts.CustomInstructions) != 0 || opts.GCTypeSubtypingRefTest || opts.GCStructHelpers || opts.GCArrayHelpers
}

const maxHintedControlFrames = 64

// maxWorkerInitialControlFrames bounds speculative pointer-rich control backing
// retained by every parallel worker. Deeper functions grow only the worker that
// receives them; append remains the correctness fallback.
const maxWorkerInitialControlFrames = 8

// moduleControlFrameCap sizes the serial compiler's reusable control stack from
// the same one-pass bytecode hints. Zero preserves lazy allocation for
// straight-line, incomplete, AST-only, or unusually deep modules.
func moduleControlFrameCap(m *wasm.Module, hints []funcHints) int {
	if len(hints) != len(m.Code) {
		return 0
	}
	maxDepth := 0
	for i := range hints {
		if depth := hints[i].controlDepth(); depth > maxDepth {
			maxDepth = depth
		}
	}
	if maxDepth == 0 || maxDepth >= maxHintedControlFrames {
		return 0
	}
	return maxDepth + 1 // implicit function frame
}

func workerControlFrameCap(m *wasm.Module, hints []funcHints) int {
	capHint := moduleControlFrameCap(m, hints)
	if capHint > maxWorkerInitialControlFrames {
		return maxWorkerInitialControlFrames
	}
	return capHint
}

func (sc *scratch) reset() {
	// A recovered lowering failure can leave one of the plans borrowed.
	// No previous attempt's operand references are valid in the new attempt.
	if sc.linearTreePlan != nil && sc.linearTreePlan.f != nil {
		*sc.linearTreePlan = linearIntegerTree{}
	}
	if sc.compareAndPlan != nil && sc.compareAndPlan.n != 0 {
		*sc.compareAndPlan = compareAndPlan{}
	}
	sc.repeatedStoreOriginsN = 0
	if sc.repeatedStoreOriginsSet {
		clear(sc.repeatedStoreOrigins[:])
		sc.repeatedStoreOriginsSet = false
	}
	if sc.stack.first != nil {
		sc.stack.reset()
	}
	sc.asm.B = sc.asm.B[:0]
	sc.asm.LogicalMoveImmediates = 0
	sc.asm.CompactMoveImmediates32 = 0
	sc.asm.SingleNegativeMoves32 = 0
	sc.asm.IndexedBaseReuses = 0
	sc.asm.ResetIndexedReuse()
	sc.reuseData = sc.reuseData[:0]
	sc.asm.DominatedIndexedCandidates = 0
	sc.directPrepared = false
	sc.directPreparedLight = false
	sc.directPreparedBounded = false
	sc.retSiteHead = 0
	sc.ctrl = sc.ctrl[:0]
	sc.transient.loopSetLocals = sc.transient.loopSetLocals[:0]
	clear(sc.ctrlMerges[:cap(sc.ctrlMerges)])
	clear(sc.ctrlExtras[:cap(sc.ctrlExtras)])
	sc.ctrlExtras = sc.ctrlExtras[:0]
	sc.ctrlExtraFree = 0
	clear(sc.ctrlRoots[:cap(sc.ctrlRoots)])
	sc.ctrlRoots = sc.ctrlRoots[:0]
	for i := range sc.trapSites {
		sc.trapSites[i] = sc.trapSites[i][:0]
	}
	sc.branchTargets = nil
	clear(sc.finalizerMarkers)
	sc.finalFragments = sc.finalFragments[:0]
	sc.fragmentOverflow = false
	sc.deadHoleN = 0
	sc.branchNextN = 0
	sc.singleBitTestN = 0
	sc.deadHoleOverflow = false
	sc.hasBranchTargets = false
	sc.hasPCRelative = false
}

// resetOperandScratch drops scratch-owned tape IDs before a worker rewinds or
// releases its tape. The pointer-free buffers retain capacity for reuse.
func (sc *scratch) resetOperandScratch() {
	clear(sc.fnState.regUser[:])
	clear(sc.fnState.fregUser[:])
	sc.fnState.guardedNonzeroDivisor = nilNodeID
	sc.transient.tmpRoots = sc.transient.tmpRoots[:0]
	sc.transient.tmpDeferred = sc.transient.tmpDeferred[:0]
}

func (sc *scratch) finishStackFunction() {
	_, reserved := sc.stack.nodeMemory()
	if reserved > sc.nodeScratchPeak {
		sc.nodeScratchPeak = reserved
	}
	if reserved <= shared.MaxRetainedStackArenaBytes {
		return
	}
	sc.resetOperandScratch()
	sc.nodeScratchDiscarded += sc.stack.finishFunction()
}

func (sc *scratch) cacheInitialStackChunk() {
	if cap(sc.stack.first) != defaultStackArenaCap {
		return
	}
	sc.resetOperandScratch()
	sc.stack.cacheInitialChunk()
}

// finishStackWorker releases worker-owned node chunks after emission. Module
// finalization needs only the emitted code and metadata.
// A process may retain one pointer-free 6 KiB initial chunk; worker-retained
// resource counters exclude that fixed cache.
func (sc *scratch) finishStackWorker() {
	sc.scalar.FinishWorker()

	sc.resetOperandScratch()
	_, retained := sc.stack.nodeMemory()
	sc.nodeScratchDiscarded += retained
	clear(sc.stack.coldValues()[:cap(sc.stack.coldValues())])
	sc.stack.cacheInitialChunk()
	sc.stack.first = nil
	sc.stack.head = nil
	sc.stack.cur = 0
	sc.stack.mappedArena().close()
	sc.stack.sidecar = nil
	if sc.trapArena != nil {
		sc.trapSites[trapMemOOB] = nil
		sc.trapArena.close()
		sc.trapArena = nil
	}
}

// workerState owns every mutable buffer used by one parallel compiler worker.
// arena is append-only until all workers join. Results retain offsets into it,
// never slices, because a later append may reallocate the arena.
type workerState struct {
	gcHelperUses     uint64
	atomicHelperUses uint8
	// Sparse capabilities avoid enlarging every parallel function result.
	gcDeadBatchLayouts map[int]uint64
	gcI31Inductions    map[int]bool
	scratch            *scratch
	scratchStats       shared.WorkerScratchStats
	arena              []byte
	staging            *coreruntime.CodeBuffer
	relocs             []callReloc
}

// funcResult is one independently compiled local function. worker/start/end
// identify its owned bytes after the worker pool joins. relocStart/relocEnd name
// the function's records in its worker's append-only relocation arena.
type funcResult struct {
	worker           uint32
	start            uint32
	end              uint32
	relocStart       uint32
	relocEnd         uint32
	bodyBytes        uint32
	internalOff      uint32
	adapterOff       uint32 // shared-adapter call or adapter-tail return offset
	adapterEnd       uint32
	trapBody         sharedTrapBodyInfo
	requiresLSE      bool
	layoutFlags      uint8
	extraLayout      uint8
	gcReducedBounded bool
}

func compactFuncResultRange(start, size int) (uint32, uint32, bool) {
	if start < 0 || size < 0 {
		return 0, 0, false
	}
	end := uint64(start) + uint64(size)
	if end > uint64(^uint32(0)) {
		return 0, 0, false
	}
	return uint32(start), uint32(end), true
}

func compactFuncResultValue(value int) (uint32, bool) {
	if value < 0 || uint64(value) > uint64(^uint32(0)) {
		return 0, false
	}
	return uint32(value), true
}

const (
	layoutHostAdapter uint8 = 1 << iota
	layoutHasLoop
	layoutHasCall
	layoutCallsSelf
	layoutDirectPrepared
	layoutDirectPreparedLight
	layoutDirectPreparedBounded
	layoutOmitted
)

func markDirectPrepared(bits []uint64, n, bit int) []uint64 {
	if bits == nil {
		bits = make([]uint64, (n+63)/64)
	}
	bits[bit>>6] |= uint64(1) << uint(bit&63)
	return bits
}

func directPreparedMarked(bits []uint64, bit int) bool {
	return bit >= 0 && bit>>6 < len(bits) && bits[bit>>6]&(uint64(1)<<uint(bit&63)) != 0
}

const (
	maxBoundedPreparedCallDepth = 32
	maxBoundedPreparedWorkBytes = 4 << 10
	// Register-entry candidates retain the tighter 96-byte compile-time cap.
	maxBoundedPreparedBodyBytes = 384
)

// resolveBoundedPreparedEntries is a bounded module-finalization step over the
// call relocations already recorded by direct lowering. Starting from proven
// leaves makes recursive SCCs fail closed. Work and depth caps ensure a large
// acyclic call graph cannot retain a P for an arbitrarily long interval.
func resolveBoundedPreparedEntries(m *wasm.Module, candidates []uint64, hints []funcHints, relocs callRelocTable, table immutableTableHint) []uint64 {
	if len(candidates) == 0 {
		return nil
	}
	n := len(m.Code)
	var tableTargets []uint64
	var tableTargetsOK bool
	for i := range hints {
		if directPreparedMarked(candidates, i) && hints[i].flags.has(hintHasNonDirectCall) {
			tableTargets, tableTargetsOK = immutablePreparedTableTargets(m, table)
			break
		}
	}

	safe := make([]uint64, len(candidates))
	work := make([]uint16, n)
	depth := make([]uint8, n)
	for changed := true; changed; {
		changed = false
		for i := 0; i < n; i++ {
			if !directPreparedMarked(candidates, i) || directPreparedMarked(safe, i) || i >= len(hints) {
				continue
			}
			h := hints[i]
			if h.hasUnsupportedDynamicCall() || h.flags.has(hintHasLoop) {
				continue
			}
			bodyBytes := len(m.Code[i].BodyBytes)
			if bodyBytes == 0 || bodyBytes > maxBoundedPreparedBodyBytes {
				continue
			}
			candidateWork, candidateDepth := bodyBytes, 1
			functionRelocs := relocs.serialFunction(i)
			if relocs.results != nil {
				functionRelocs = relocs.parallelFunction(i)
			}
			admit := true
			for _, rl := range functionRelocs {
				target := int(rl.target)
				if rl.target == invalidCallRelocField || target >= n || !directPreparedMarked(safe, target) {
					admit = false
					break
				}
				candidateWork += int(work[target])
				candidateDepth = max(candidateDepth, int(depth[target])+1)
			}
			if !admit {
				continue
			}
			if h.flags.has(hintHasNonDirectCall) {
				if !tableTargetsOK {
					continue
				}
				maxTargetWork, maxTargetDepth := 0, 0
				for target := 0; target < n; target++ {
					if !directPreparedMarked(tableTargets, target) {
						continue
					}
					if !directPreparedMarked(safe, target) {
						admit = false
						break
					}
					maxTargetWork = max(maxTargetWork, int(work[target]))
					maxTargetDepth = max(maxTargetDepth, int(depth[target]))
				}
				if !admit {
					continue
				}
				// Each call_indirect opcode consumes at least two body bytes.
				// Multiplying by this conservative maximum call-site count keeps
				// the work proof valid without retaining another scan counter.
				candidateWork += maxTargetWork * (bodyBytes / 2)
				candidateDepth = max(candidateDepth, maxTargetDepth+1)
			}
			if candidateWork > maxBoundedPreparedWorkBytes || candidateDepth > maxBoundedPreparedCallDepth {
				continue
			}
			safe[i>>6] |= uint64(1) << uint(i&63)
			work[i] = uint16(candidateWork)
			depth[i] = uint8(candidateDepth)
			changed = true
		}
	}
	return safe
}

func immutablePreparedTableTargets(m *wasm.Module, table immutableTableHint) ([]uint64, bool) {
	if !table.local || len(m.Tables) != 1 {
		return nil, false
	}
	targets := make([]uint64, (len(m.Code)+63)/64)
	addExpr := func(expr wasm.Expr) bool {
		e, err := wasm.ParseElementExpr(expr)
		if err != nil || e.HasGlobal {
			return false
		}
		if e.Null {
			return true
		}
		local := int(e.FuncIndex) - m.ImportedFuncCount()
		if local < 0 || local >= len(m.Code) {
			return false
		}
		targets[local>>6] |= uint64(1) << uint(local&63)
		return true
	}
	if m.Tables[0].Init != nil && !addExpr(*m.Tables[0].Init) {
		return nil, false
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue
		}
		if e.Mode.Table != 0 {
			return nil, false
		}
		switch e.Kind.Kind {
		case wasm.ElemFuncs:
			for _, idx := range e.Kind.Funcs {
				local := int(idx) - m.ImportedFuncCount()
				if local < 0 || local >= len(m.Code) {
					return nil, false
				}
				targets[local>>6] |= uint64(1) << uint(local&63)
			}
		case wasm.ElemFuncExprs, wasm.ElemTypedExprs:
			for _, expr := range e.Kind.Exprs {
				if !addExpr(expr) {
					return nil, false
				}
			}
		default:
			return nil, false
		}
	}
	return targets, true
}

// immutablePreparedTableTypePreservesPins proves that every possible non-null
// target accepted by one call_indirect signature uses the caller-pin-preserving
// internal ABI. Targets of other table signatures cannot pass the ordinary
// dynamic type check and therefore do not constrain this call site.
func immutablePreparedTableTypePreservesPins(m *wasm.Module, targets []uint64, hints []funcHints, typeIdx uint32) bool {
	if targets == nil {
		return false
	}
	key, ok := m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return false
	}
	accepted := []uint64{key}
	if target, subtype := m.TypeSubType(typeIdx); subtype && !target.Final {
		subtypes, _ := m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtypeIdx := range subtypes {
			if candidate, valid := m.StructuralTypeKeyChecked(subtypeIdx); valid && candidate != key {
				accepted = append(accepted, candidate)
			}
		}
	}
	for target := range hints {
		if !directPreparedMarked(targets, target) {
			continue
		}
		declared, valid := m.FuncTypeIndex(uint32(m.ImportedFuncCount() + target))
		if !valid {
			return false
		}
		candidate, valid := m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return false
		}
		for _, acceptedKey := range accepted {
			if candidate == acceptedKey && !hints[target].flags.has(hintPreservesCallerPins) {
				return false
			}
		}
	}
	return true
}

func countHostAdapters(adapters []bool) int {
	n := 0
	for _, adapter := range adapters {
		if adapter {
			n++
		}
	}
	return n
}

// Frameless layout (WARP-style, SP-relative). X29/FP is only a frame-record anchor
// in call-making functions (backtraces) — locals/spills are addressed at
// non-negative offsets from SP, which stays put for the whole body (wrapper-call
// arg/result buffers reuse spill slots, so no transient SUB/ADD SP). Layout,
// low→high address from SP:
//
//	[sp+0] (spare) · [sp+8] results ptr · locals · spill slots
//
// The trap cell pointer is NOT frame state: it lives in basedata
// ([linMem-offTrapCellPtr], installed once per entry by the runtime) since only
// the cold trap path reads it.
const (
	frameHdrBytes = 16 // spare + results ptr (keeps locals 16-aligned)
	frResultsOff  = 8  // results buffer pointer
)

func (f *fn) frameHeaderBytes() int {
	if f.compactFrameHeader {
		return 0
	}
	return frameHdrBytes
}

// prepareCompactGCFrameHeader makes the frontend's collector-local offsets
// consume this function's final local layout. The plan retains local identities
// specifically so this rewrite is allocation-free. Fixed roots belong to the EH
// layout and keep the stable header until those records become layout-relative.
func (f *fn) prepareCompactGCFrameHeader(plan *shared.GCFrameRootPlan) bool {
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

func (f *fn) localOff(i int) int32 { return int32(f.frameHeaderBytes() + 8*int(f.localSlot[i])) }
func (f *fn) ehFrameBytes() int {
	if f.moduleEH {
		return (f.ehTryCap*ehRecordSlots + f.ehRootCap*ehRootSlots) * 8
	}
	return 0
}
func (f *fn) ehRecordOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + index*ehRecordSlots*8)
}
func (f *fn) ehRootOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehTryCap*ehRecordSlots*8 + index*ehRootSlots*8)
}
func (f *fn) spillOff(k int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehFrameBytes() + 8*k)
}

// frameSize is a multiple of 16: AArch64 requires SP 16-byte aligned at all times.
// Unlike amd64 there is no "+8 bias" — a BL writes the return address into LR
// (nothing is pushed), so a call-making function's `STP X29,X30,[SP,#-16]!` keeps
// 16-alignment and `SUB SP,SP,#frameSize` must stay a multiple of 16 to preserve
// it for our own call sites.
func (f *fn) frameSize() int {
	if f.frameElided {
		return 0
	}
	return align16(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehFrameBytes() + 8*f.maxSpill)
}

func (f *fn) elideRegisterOnlyFrame() bool {
	if f.scalarSummary.Eligible {
		// Shared register-ABI entry leaves incoming parameters in registers and
		// declared zeros deferred. Loads/stores (including control agreements)
		// mark the frame as used; spill accounting alone cannot prove this.
		if !f.compactFrameHeader || !f.singleRegResult || f.makesCalls || f.scalarFrameUsed || f.maxSpill != 0 ||
			(!f.preserveCallerPins && !f.opt(optFrameElideRegHomed)) {
			return false
		}
		f.frameElided = true
		f.stats.peep("frame-adjust-elide")
		return true
	}

	voidResult := len(f.ft.Results) == 0
	registerResult := f.singleRegResult || f.directPairResult || voidResult
	if f.moduleEH || !registerResult || f.makesCalls || f.maxSpill != 0 || len(f.localType) != f.nLocals {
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

// allLocalsRegisterHomed reports whether every local lives in a register for the
// whole activation (never uses its reserved frame slot). Only meaningful for
// call-free functions, where locals never leave their registers.
func (f *fn) allLocalsRegisterHomed() bool {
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

func (f *fn) patchFrameAdjusts() error {
	size := f.frameSize()
	if err := f.validateFrameSize(size); err != nil {
		return err
	}
	addSites := append(f.tailFrameSites, f.addRspAt)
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

func (f *fn) validateFrameSize(size int) error {
	headroom := nativeFrameStackFenceHeadroom(f.makesCalls)
	if size < 0 || size > headroom {
		return fmt.Errorf("arm64: native frame %d bytes exceeds stack-fence headroom %d", size, headroom)
	}
	return nil
}

func nativeFrameStackFenceHeadroom(makesCalls bool) int {
	overhead := shared.MaxNativeInboundCallBytes
	if makesCalls {
		overhead += 16 // FP/LR record is stored before the body-frame fence check.
	}
	return shared.MaxNativeFrameBytes - overhead
}

// ImportBinding is shared by both Railshot architectures.
type ImportBinding = shared.ImportBinding

// CompileOptions configures direct wasm-to-arm64 compilation.
type CompileOptions struct {
	// HostSegmentProofs is an optional compile-scoped cache shared with the
	// frontend after compilation. The module must remain immutable.
	HostSegmentProofs *shared.HostSegmentProofs
	// GrowCallCapacity receives a bounded estimate for the frontend's
	// conditional memory-grow call analysis, collected by the existing scan.
	GrowCallCapacity *int
	// GrowCalls optionally shares direct-call edges collected during serial
	// hints with the frontend's conditional memory-grow analysis.
	GrowCalls  *shared.GrowCallSummary
	SourceMaps bool
	UnwindMaps bool
	// Profile records finalized code regions without changing emitted bytes. Requires Stats.
	Profile          bool
	BitCountFeatures uint8 // unused on arm64; keeps the public compile contract uniform
	// Optimizations is the complete selection for this compilation. nil uses the
	// backend's environment-derived process defaults.
	Optimizations map[string]bool
	// OptimizationSnapshot identifies Optimizations as a snapshot of the backend
	// process defaults. OptimizationDeltas contains only public-runtime overrides
	// layered on that snapshot. A matching revision avoids reinstalling the full
	// selection while retaining the same compile lock and snapshot semantics.
	OptimizationSnapshot OptimizationSnapshot
	OptimizationDeltas   map[string]bool
	// Selection is a captured policy from this backend. When present, the
	// caller must have already applied all desired name-based overrides.
	Selection optimization.Selection
	// CompactNative enables the internal bounded native-compaction path. It is
	// intended for measurements and rollout validation, not as a profile.
	CompactNative bool

	// Workers forces the maximum number of per-function compiler workers.
	// Values <= 1 retain the exact serial fast path. Values > 1 are capped by
	// the scheduler's available parallelism and the module's local-function count.
	Workers int
	// DeferCodeMapping retains native bytes on the Go heap until the first
	// instance needs executable code. Public compilation uses this to avoid an
	// executable mapping for modules that are cached, serialized, or discarded.
	DeferCodeMapping bool
	// MapDeferredCode opts into non-executable serial staging. The caller owns
	// the returned CodeImage and must activate or close it when finished.
	MapDeferredCode bool
	// MapOperandScratch gives the compiler worker a native arena for its
	// pointer-free operand nodes. Platform hooks own and release the mapping.
	MapOperandScratch bool

	// ElideBoundsChecks omits inline linear-memory bounds checks, relying on
	// a guard-page mapping + SIGSEGV handler (see runtime/sigtrap_linux_arm64.go).
	// EXPERIMENTAL: only sound when the memory is backed by runtime guard pages.
	ElideBoundsChecks bool

	// NoBoundsFacts disables P6.1 straight-line bounds-check elision (explicit
	// mode only; guard mode elides everything anyway). The WAGO_NO_BOUNDS_FACTS=1
	// env var forces the same globally; this is the per-compile override.
	NoBoundsFacts bool

	// ImportBindings selects imported-function lowering by Wasm import index.
	// Dynamic bindings produce binding-independent code backed by the instance
	// dispatch table. nil retains the low-level legacy host-import path.
	ImportBindings []ImportBinding

	// SyncHostCalls forces host imports through the synchronous host-call control
	// frame even if their wasm signatures are void/scalar. This is required for
	// non-legacy host bindings (HostFunc and reflected Go functions), which the
	// async log replay path cannot dispatch.
	SyncHostCalls bool
	// SyncHostSlots selects a checked symmetric control-frame capacity. Zero keeps
	// the 64-slot inline layout. Production derives wider values from GC helpers.
	SyncHostSlots int

	// Interruptible emits context-cancellation polls at native function entries
	// and loop headers. Public wago compilation enables it; low-level backend
	// callers may leave it off for the smallest standalone code.
	Interruptible bool

	// MemoryPressure is called once after retained native output reaches
	// MemoryPressureAt bytes. With a zero threshold it runs at seven-eighths of
	// the reserved output capacity. Public compilation uses that late checkpoint
	// for large modules to reclaim dead per-function state without changing global
	// GC configuration. A nil callback disables it.
	MemoryPressureAt int
	MemoryPressure   func()

	// GCTypeSubtypingRefTest admits typed function subtype tests and casts.
	// Direct ref.func values fold statically; dynamically loaded descriptors use
	// exact per-function type IDs with a cold full-metadata fallback.
	GCTypeSubtypingRefTest bool

	// GCStructHelpers admits collector-backed struct helper lowering through the
	// synchronous parked-host ABI.
	GCStructHelpers bool

	// GCArrayHelpers independently admits collector-backed array helper lowering.
	GCArrayHelpers bool

	// GCFrameRoots carries exact arm64 local/hidden-spill safepoints and caller
	// maps for direct, host, foreign, monomorphic-indirect, and local call_ref
	// boundaries. Tail/EH and polymorphic/foreign reference calls remain fail-closed.
	GCFrameRoots *shared.GCModuleFrameRootPlan

	// Codegen carries injectable runtime/heap dependencies for future WasmGC
	// lowering. The current direct backend does not lower WasmGC opcodes yet, but
	// threading the option here lets that work use the same HeapABI as the IR
	// backend instead of hard-coding allocator or collector choices.
	Codegen codegen.Options

	// Stats, when non-nil, collects per-function codegen counters into it (the
	// codegen dashboard). Requires wago_codegenstats or wago_profile.
	// Independent of WAGO_EXPLAIN, which prints the same dump
	// to stderr. nil = no collection, zero overhead.
	Stats *ModuleStats
	// CollectInlineReport enables the additional whole-module analysis used by
	// the human-facing inline report. It is intentionally separate from Stats so
	// ordinary timing and resource collection does not add another body walk.
	CollectInlineReport bool

	// CustomInstructions contains validated scalar recipes and native plugin
	// lowerings keyed by the exact imported function index.
	CustomInstructions map[uint32]railcore.CustomInstruction
}

// DirectBackend adapts the direct wasm-to-arm64 compiler to the shared
// backend-neutral codegen.Backend shape used by heap/GC lowering work.
type DirectBackend struct{}

var _ codegen.Backend[*wasm.Module] = DirectBackend{}

func (DirectBackend) Name() string { return "arm64-direct" }

func (DirectBackend) CompileModule(m *wasm.Module, opts codegen.Options) (*codegen.Object, error) {
	cm, err := CompileModuleWith(m, CompileOptions{Codegen: opts})
	if err != nil {
		return nil, err
	}
	return &codegen.Object{Code: cm.Code, Entry: cm.Entry}, nil
}

// CompileModule compiles every local function into one executable blob with
// per-function entry offsets — the same shape src/core/encoder/arm64 produces, so
// src/wago consumes it unchanged. Phase 0: straight-line integer functions.
// CompileModule compiles with inline bounds checks (the safe default).
func CompileModule(m *wasm.Module) (*a64.CompiledModule, error) {
	return CompileModuleWith(m, CompileOptions{})
}

// CompileModuleWith compiles every local function. ElideBoundsChecks elides the
// inline linear-memory bounds check, relying on a guard-page mapping + SIGSEGV
// handler (the caller must back memory with runtime guard pages).
func CompileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {
	if !diagnosticsEnabled && (opts.Stats != nil || opts.CollectInlineReport) {
		return nil, fmt.Errorf("compiler diagnostics require -tags=wago_codegenstats or wago_profile")
	}
	if opts.UnwindMaps && !opts.Profile {
		return nil, fmt.Errorf("unwind maps require profiling")
	}
	if opts.SourceMaps && !opts.Profile {
		return nil, fmt.Errorf("source maps require profiling")
	}
	if opts.Profile && !profileEnabled {
		return nil, fmt.Errorf("profiling requires a build with -tags=wago_profile")
	}
	if opts.Profile && opts.Stats == nil {
		return nil, fmt.Errorf("arm64: profiling requires a ModuleStats destination")
	}
	var compiled *a64.CompiledModule
	var err error
	if codegen.SourceChecks {
		compiled, err = compileSourceModuleWith(m, opts)
	} else {
		compiled, err = compileModuleWith(m, opts)
	}
	runtime.KeepAlive(m)
	runtime.KeepAlive(opts)
	return compiled, err
}

func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	if opts.SyncHostSlots < coreruntime.MaxHostArity || opts.SyncHostSlots > coreruntime.MaxSyncHostSlots {
		return nil, fmt.Errorf("arm64: synchronous host slot capacity %d is outside %d..%d", opts.SyncHostSlots, coreruntime.MaxHostArity, coreruntime.MaxSyncHostSlots)
	}
	// This is a module invariant. Resolve it once rather than rescanning imports
	// for every function.
	opts.SyncHostCalls = opts.SyncHostCalls || opts.GCStructHelpers || opts.GCArrayHelpers || moduleUsesSyncHostCalls(m, opts.ImportBindings)
	selection := opts.Selection
	if !optimizationBindings.Owns(selection) {
		var err error
		selection, err = optimizationBindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
		if err != nil {
			return nil, fmt.Errorf("arm64: %w", err)
		}
	}
	policy := shared.DefaultCodegenPolicy(selection)
	if !nativeCompactionDisabled && opts.CompactNative {
		policy = shared.CompactCodegenPolicy(selection)
	}
	if policy.FunctionAlignLog2 < 2 {
		policy.FunctionAlignLog2 = 2
	}
	if policy.InternalAlignLog2 < 2 {
		policy.InternalAlignLog2 = 2
	}
	if policy.LoopAlignLog2 < 2 {
		policy.LoopAlignLog2 = 2
	}
	guardMode := opts.ElideBoundsChecks
	// P6.1 elision is on unless disabled per-compile (opts) or globally (env).
	boundsFacts := policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts
	n := len(m.Code)
	workers := shared.ResolveWorkers(opts.Workers, n, functionworkers.Limit())
	entry, internalEntry := shared.ModuleEntries(n)
	importedFuncs := m.ImportedFuncCount()
	nGlobals := m.GlobalCount()
	var hintStart time.Time
	if diagnosticsEnabled && (opts.Stats != nil || explainEnabled) {
		hintStart = time.Now()
	}
	allHints, hintSidecar, globalScores, err := computeModuleHintsWithGrowCalls(m, nGlobals, importedFuncs, workers, policy, diagnosticsEnabled && (opts.Stats != nil || explainEnabled), opts.GrowCalls)
	if err != nil {
		return nil, fmt.Errorf("arm64: %w", err)
	}
	relocCap := 0
	for i := range allHints {
		relocCap += int(allHints[i].callRelocSiteCount())
	}
	if opts.GrowCallCapacity != nil {
		// The count saturates per function; the consumer can still grow on an
		// underestimate. Bound transient storage for very large modules.
		*opts.GrowCallCapacity = min(relocCap, 1<<20)
	}
	if relocCap < minPreallocatedCallRelocs {
		relocCap = 0
	}
	var hintNanos uint64
	if diagnosticsEnabled && !hintStart.IsZero() {
		hintNanos = uint64(time.Since(hintStart))
	}
	immutableTable := computeImmutableTableHint(m, allHints, policy)
	modGlobals := pickModuleGlobals(m, nGlobals, globalScores)
	hostAdapters, err := shared.HostAdapterSet(m)
	if err != nil {
		return nil, fmt.Errorf("arm64: host adapter analysis: %w", err)
	}
	// A wrapper-ABI caller tail-enters a register-ABI target through its
	// offset-zero adapter. When that target tails back to a wrapper, it discards
	// the adapter record, so mixed register/wrapper tail cycles stay stack
	// bounded. directCallRefs counts call and return_call references and
	// inlineCallSites only calls; a saturated count conservatively keeps one.
	for i := range hostAdapters {
		if refs := allHints[i].directCallRefs; refs == ^uint8(0) || uint16(refs) > allHints[i].inlineCallSites {
			hostAdapters[i] = true
		}
	}
	if policy.EnabledOption(optRegABI) {
		// A wrapper-ABI caller can tail-enter any exact-funcref result target.
		// Retain offset-zero adapters for this staged register-ABI class so mixed
		// wide-caller/narrow-target tails still write through the caller's X3
		// destination instead of returning an unconsumed X0 value.
		for i := range m.Code {
			ft, ok := m.FuncSignature(uint32(importedFuncs + i))
			if ok && sigFitsReferenceResultRegABI(ft) {
				hostAdapters[i] = true
			}
		}
	}
	if len(opts.CustomInstructions) != 0 {
		for i := range hostAdapters {
			hostAdapters[i] = true
		}
	}
	// Stats collection is opt-in: an explicit sink (opts.Stats) or WAGO_EXPLAIN=1.
	// nil ms => st stays nil in the loop => zero-overhead counter no-ops.
	var ms *ModuleStats
	if diagnosticsEnabled && opts.Stats != nil {
		ms = opts.Stats
	} else if diagnosticsEnabled && explainEnabled {
		ms = &ModuleStats{}
	}
	if diagnosticsEnabled && ms != nil {
		hintHeaderBytes, hintSidecarBytes := funcHintStorageBytes(allHints, hintSidecar)
		hintSidecarBytes += opts.GrowCalls.ScratchBytes()
		*ms = ModuleStats{
			Funcs:            make([]*CodegenStats, n),
			ModuleGlobalPins: moduleGlobalPinInfos(modGlobals),
			Compile: shared.CompileResourceStats{
				HintHeaderBytes:  hintHeaderBytes,
				HintSidecarBytes: hintSidecarBytes,
			},
		}
		ms.Compile.StageNanos[shared.CompileStageHints] = hintNanos
		if diagnosticsEnabled && (opts.CollectInlineReport || explainEnabled) {
			// Inline-candidate detection is report-only. Failure to analyze is
			// non-fatal because it never changes code generation.
			if rep, ierr := analyzeInlineCandidates(m, policy); ierr == nil {
				ms.Inline = rep
			}
		}
	}
	// Compile scratch reused across every function in the module. The operand
	// stack arena and the occurrence-tracking refs map are per-function scratch
	// that never outlives a function's compile, so resetting them (rather than
	// allocating fresh per function) removes the largest compile allocations.
	// Compile is sequential, so sharing one scratch is safe.
	// Auto-inlining (WAGO_INLINE): the straight-line leaf callees to splice at their
	// call sites, keyed by global func index. Empty when inlining is disabled.
	inlineTargets := buildInlineTargets(m, allHints, policy, buildfeatures.TailCall != 0 && policy.EnabledOption(optTailLoopInline) && !profileEnabled && !opts.Interruptible && opts.GCFrameRoots == nil && len(opts.CustomInstructions) == 0 && !opts.SourceMaps && !opts.UnwindMaps)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range allHints {
		ft, ok := m.LocalFuncType(i)
		if ok {
			allHints[i].flags.assign(hintPreservesCallerPins, preservesCallerPins(ft, int(allHints[i].localCount), allHints[i]))
			// A self-tail physical leaf uses the same pin-preserving ABI as an
			// ordinary leaf. Publish that fact to callers without erasing its
			// logical calls/loops from scheduling and work-bound analysis.
			if buildfeatures.TailCall != 0 && !allHints[i].flags.has(hintPreservesCallerPins) && allHints[i].hasTailTransfer() {
				h := allHints[i]
				h.flags.assign(hintHasCall, false)
				if preservesCallerPins(ft, int(h.localCount), h) {
					allHints[i].flags.assign(hintPreservesCallerPins, proveSelfTailCallerPins(m, ft, i, &opts, h, policy, classifier, immutableTable))
				}
			}
		}
	}
	// AArch64 lowering is close to four native bytes per Wasm opcode plus
	// adapters/alignment. Reserve once so large modules do not repeatedly copy the
	// accumulated native image as it grows.
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	// Retain enough headroom for dense large images: a 3x estimate forced
	// another allocation and copy of esbuild's entire code buffer.
	codeCap := shared.TaperedModuleCodeCapacity(totalBody, n, 32, 28, 768<<10)
	moduleTypes := buildModuleTypeCache(m, totalBody)
	mapOperands := opts.MapOperandScratch && shouldMapOperands(totalBody)
	requiresLSE := false
	if workers <= 1 {
		relocs := newCallRelocTable(n, relocCap)
		// Keep the serial compiler as a distinct fast path: one reusable scratch,
		// no goroutines, channels, worker metadata, or intermediate arena.
		expandedLowering := expandedStackLowering(opts)
		owner := takeSerialCompileScratch()
		defer releaseSerialCompileScratch(owner)
		sc := owner.prepare(serialStackArenaCap(m, allHints, inlineTargets, expandedLowering))
		sc.taskDirectCalls = taskDirectCallModule(m, opts, allHints, immutableTable)
		sc.mappedOperands = mapOperands
		releaseStack := sc.mappedOperands
		if releaseStack {
			defer func() {
				if releaseStack {
					sc.finishStackWorker()
				}
			}()
		} else if sc.stackCap == defaultStackArenaCap {
			defer sc.cacheInitialStackChunk()
		}
		sc.classifier = classifier
		sc.moduleTypes = moduleTypes
		sc.hostSegmentProofs = opts.HostSegmentProofs
		sc.reserveLocalScratch(serialLocalScratchCapacity(allHints, inlineTargets, hostAdapters))
		if ctrlCap := moduleControlFrameCap(m, allHints); ctrlCap != 0 {
			sc.reserveControlFrames(ctrlCap)
		}
		var codeBuffer *coreruntime.CodeBuffer
		var err error
		if opts.DeferCodeMapping {
			codeBuffer, err = coreruntime.NewDeferredCompilerCodeBuffer(codeCap, totalBody, n, opts.MapDeferredCode)
		} else {
			codeBuffer, err = coreruntime.NewCodeBuffer(codeCap)
		}
		if err != nil {
			return nil, fmt.Errorf("arm64: allocate code image: %w", err)
		}
		keepCodeBuffer := false
		defer func() {
			if !keepCodeBuffer {
				_ = codeBuffer.Close()
			}
		}()
		if regallocCheckEnabled {
			shared.SetSourceWorkerContext(&sc.scalar, codegen.SourceContextFor(opts.Codegen, m), 0, 1)
		}
		pressureDone := false
		var directPrepared, directPreparedLight, directPreparedBounded, gcReducedBounded, gcI31Inductions []uint64
		gcHelperUses := shared.GCHelperUsesKnown
		var atomicHelperUses uint8
		var gcDeadBatchLayouts []uint64
		var adapterTails []adapterTailInfo
		var adapters []sharedAdapterInfo
		if policy.CompactNative {
			if policy.EnabledOption(optSharedAdapters) {
				adapters = make([]sharedAdapterInfo, 0, countHostAdapters(hostAdapters))
			} else {
				adapterTails = make([]adapterTailInfo, 0, countHostAdapters(hostAdapters))
			}
		}
		var trapBodyCluster sharedTrapBodyCluster
		streamingImage := codeBuffer.StreamingStaging()
		var functionScratch []byte
		var functionStaging *coreruntime.CodeBuffer
		defer func() {
			if functionStaging != nil {
				_ = functionStaging.Close()
			}
		}()
		pressureAt := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
		for i := range m.Code {
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = &CodegenStats{RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
				ms.Funcs[i] = st
			}
			if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
				st.peep("inline-dead-body")
				if !relocs.appendFunction(i, nil) {
					return nil, fmt.Errorf("arm64: module call relocations exceed 32-bit range")
				}
				continue
			}
			// Align and reserve before lowering so the assembler can emit straight
			// into the module-owned image. If an unusually large function outgrows
			// the mapping tail, CommitTail rejects the detached slice and Append
			// preserves the old capacity-underestimate fallback.
			if pad := functionStartPadding(len(codeBuffer.Bytes()), len(m.Code[i].BodyBytes), hostAdapters[i], allHints[i], policy); pad != 0 {
				if streamingImage {
					var zero [64]byte
					for pad > 0 {
						n := min(pad, len(zero))
						if err := codeBuffer.AppendStreamed(zero[:n]); err != nil {
							return nil, err
						}
						pad -= n
					}
					streamingImage = codeBuffer.StreamingStaging()
				} else if err := codeBuffer.AppendZeros(pad); err != nil {
					return nil, fmt.Errorf("arm64: grow code image: %w", err)
				}
			}
			code := codeBuffer.Bytes()
			entry[i] = len(code)
			var tail []byte
			if streamingImage {
				bodyLen := len(m.Code[i].BodyBytes)
				if bodyLen >= 512<<10 {
					// Reserve virtual space without retaining a large Go heap buffer
					// between functions. Unusually expansive native output can still
					// grow off the mapping through the assembler's ordinary append.
					reserve := min(bodyLen, 16<<20) * 4
					functionStaging, _ = coreruntime.NewStagingCodeBuffer(reserve)
					if functionStaging != nil {
						functionScratch = nil
						tail, err = functionStaging.AppendTail(0)
						if err != nil {
							return nil, fmt.Errorf("arm64: reserve function staging: %w", err)
						}
					}
				}
				if functionStaging == nil {
					need := asmCapForBody(bodyLen)
					if cap(functionScratch) < need {
						functionScratch = make([]byte, 0, need)
					}
					tail = functionScratch[:0]
				}
			} else {
				tail, err = codeBuffer.AppendTail(asmCapForBody(len(m.Code[i].BodyBytes)))
				if err != nil {
					return nil, fmt.Errorf("arm64: grow code image: %w", err)
				}
			}
			sc.asm.B = tail
			hints := hintSidecar.viewAt(allHints[i], i)
			fnCode, rl, internalOff, err := compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, modGlobals, &hints, immutableTable, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.GCFrameRoots.Function(i), opts.CustomInstructions, st, inlineTargets, allHints, policy, sc)
			if err != nil {
				return nil, fmt.Errorf("arm64: function %d: %w", i, err)
			}
			requiresLSE = requiresLSE || sc.fnState.requiresLSE
			internalEntry[i] = len(code) + internalOff
			if adapterTails != nil && sc.fnState.adapterReturnOff != 0 {
				if info := sc.fnState.adapterTailInfo(); info.returnOff != 0 {
					info.function = uint32(i)
					adapterTails = append(adapterTails, info)
				}
			}
			if adapters != nil {
				if info := sc.fnState.sharedAdapterInfo(); info.endOff != 0 {
					info.function = uint32(i)
					adapters = append(adapters, info)
				}
			}
			if hostAdapters[i] {
				trapBodyCluster.reset()
			}
			if policy.EnabledOption(optSharedTrapBody) && policy.CompactNative {
				pendingStart, pending := codeBuffer.PendingStaging()
				fnCode = trapBodyCluster.shareBuffered(codeBuffer.Bytes(), fnCode, entry[i], sc.fnState.sharedTrapBodyInfo(), st, pendingStart, pending)
			}
			if sc.directPrepared {
				directPrepared = markDirectPrepared(directPrepared, n, i)
			}
			if sc.directPreparedLight {
				directPreparedLight = markDirectPrepared(directPreparedLight, n, i)
			}
			gcHelperUses |= sc.fnState.gcHelperUses
			atomicHelperUses |= sc.fnState.atomicHelperUses
			if sc.fnState.gcDeadBatchLayout != 0 {
				if gcDeadBatchLayouts == nil {
					gcDeadBatchLayouts = make([]uint64, n)
				}
				gcDeadBatchLayouts[i] = sc.fnState.gcDeadBatchLayout
			}
			if sc.fnState.gcI31Induction {
				gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
			}
			if sc.fnState.gcReducedBounded {
				gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
			}
			if sc.directPreparedBounded {
				directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
			}
			if !relocs.appendFunction(i, rl) {
				return nil, fmt.Errorf("arm64: module call relocations exceed 32-bit range")
			}
			if streamingImage {
				if err := codeBuffer.AppendStreamed(fnCode); err != nil {
					return nil, fmt.Errorf("arm64: write code image: %w", err)
				}
				if diagnosticsEnabled && ms != nil {
					peak := uint64(cap(fnCode)) + uint64(codeBuffer.StreamingScratchCapacity())
					ms.Compile.EmissionScratchPeak = max(ms.Compile.EmissionScratchPeak, peak)
				}
				streamingImage = codeBuffer.StreamingStaging()
				if functionStaging != nil {
					sc.asm.B = nil
					functionScratch = nil
					if err := functionStaging.Close(); err != nil {
						return nil, fmt.Errorf("arm64: release function staging: %w", err)
					}
					functionStaging = nil
				} else {
					functionScratch = retainStreamedFunctionScratch(sc.asm, fnCode)
				}
			} else {
				if !codeBuffer.CommitTail(fnCode) && !codeBuffer.AdoptHeapImage(fnCode) {
					if err := codeBuffer.Append(fnCode); err != nil {
						return nil, fmt.Errorf("arm64: grow code image: %w", err)
					}
				}
				codeBuffer.ReclaimStagingPrefix()
			}
			if !pressureDone && opts.MemoryPressure != nil && len(codeBuffer.Bytes()) >= pressureAt {
				pressureDone = true
				opts.MemoryPressure()
			}
		}
		if streamingImage {
			if err := codeBuffer.FlushStreaming(); err != nil {
				return nil, fmt.Errorf("arm64: flush code image: %w", err)
			}
		}
		ms.setNodeScratchStats(sc)
		if releaseStack {
			releaseStack = false
			sc.finishStackWorker()
		}
		moduleOther := 0
		if adapters != nil {
			var sharedBytes int
			sharedBytes, err = shareAdaptersCodeBuffer(codeBuffer, entry, internalEntry, &relocs, adapters, opts.GCFrameRoots, ms)
			if err != nil {
				return nil, err
			}
			moduleOther += sharedBytes
		} else if adapterTails != nil {
			var sharedBytes int
			sharedBytes, err = shareAdapterTailsCodeBuffer(codeBuffer, entry, internalEntry, &relocs, adapterTails, opts.GCFrameRoots, ms)
			if err != nil {
				return nil, err
			}
			moduleOther += sharedBytes
		}
		if buildfeatures.GC != 0 && needsGCObjectStub(&relocs) {
			relocs.gcObjectEntry = len(codeBuffer.Bytes())
			tail, err := codeBuffer.AppendTail(256)
			if err != nil {
				return nil, fmt.Errorf("arm64: grow checked-object leaf: %w", err)
			}
			stub := emitGCObjectStub(tail)
			if !codeBuffer.CommitTail(stub) {
				return nil, fmt.Errorf("arm64: commit checked-object leaf")
			}
			moduleOther += len(stub)
		}
		code := codeBuffer.Bytes()
		if err := finalizeOmittedInlineEntries(entry, internalEntry, &relocs, hostAdapters, inlineTargets); err != nil {
			return nil, err
		}
		finalizeModuleNativeSize(ms, len(code), moduleOther, len(codeBuffer.Mapping()))
		if profileEnabled && opts.Profile {
			recordProfileRegions(ms, entry, importedFuncs, len(code), len(code)-moduleOther, moduleOther)
		}
		var fixupStaging *coreruntime.CodeBuffer
		if codeBuffer.BeginStagingFixups() {
			fixupStaging = codeBuffer
		}
		if err := patchCallRelocsReclaim(code, entry, internalEntry, &relocs, fixupStaging, ms); err != nil {
			return nil, err
		}
		directPreparedBounded = mergeGCReducedBounds(resolveBoundedPreparedEntries(m, directPreparedBounded, allHints, relocs, immutableTable), gcReducedBounded)
		ms.finalizeCompileResourceStats()
		if diagnosticsEnabled && explainEnabled && ms != nil {
			fmt.Fprint(os.Stderr, ms.String())
		}
		if opts.DeferCodeMapping && !codeBuffer.IsStaging() {
			code, err = codeBuffer.TakeHeap()
			if err != nil {
				return nil, fmt.Errorf("arm64: transfer heap code image: %w", err)
			}
			return &a64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, RequiresARM64LSE: requiresLSE, Code: code, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedLight: directPreparedLight, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: immutableTable.local}, nil
		}
		// Keep the pages touched by relocation resident for the first call.
		keepCodeBuffer = true
		return &a64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, RequiresARM64LSE: requiresLSE, Code: code, CodeImage: codeBuffer, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedLight: directPreparedLight, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: immutableTable.local}, nil
	}

	return compileModuleParallel(m, opts, workers, codeCap, entry, internalEntry, allHints, hintSidecar, immutableTable, modGlobals, hostAdapters, inlineTargets, moduleTypes, policy, ms, guardMode, boundsFacts, importedFuncs, mapOperands)
}

// retainStreamedFunctionScratch bounds the buffer held between streamed
// functions. The assembler also aliases the output and must release an
// oversized backing before the next function allocates its buffer.
func retainStreamedFunctionScratch(asm *a64.Asm, code []byte) []byte {
	if cap(code) <= 2<<20 {
		return code[:0]
	}
	asm.B = nil
	return nil
}

// taskDirectCallModule proves that the task scheduler cannot run another Go
// activation while the guest is in this module. Entry polls still observe
// interrupts that were pending when the caller entered native code.
func taskDirectCallModule(m *wasm.Module, opts CompileOptions, hints []funcHints, table immutableTableHint) bool {
	if !opts.Interruptible || coreruntime.NativeCancellationSchedulerAvailable() ||
		profileEnabled || opts.SourceMaps || opts.UnwindMaps ||
		m.ImportedFuncCount() != 0 || m.MemCount() > 1 ||
		opts.SyncHostCalls || opts.GCTypeSubtypingRefTest || opts.GCStructHelpers || opts.GCArrayHelpers ||
		opts.GCFrameRoots != nil || len(opts.Codegen.Module.GCTypeLayouts) != 0 || len(opts.CustomInstructions) != 0 {
		return false
	}
	if memory, ok := m.MemoryType(0); ok && memory.Shared {
		return false
	}
	return taskModuleCallsStayNative(m, hints, table)
}

func taskModuleCallsStayNative(m *wasm.Module, hints []funcHints, table immutableTableHint) bool {
	hasTable := m.TableCount() != 0
	for _, hint := range hints {
		if hint.flags.has(hintMutatesTable|hintModuleEH) || hint.hasUnsupportedDynamicCall() ||
			!hasTable && hint.flags.has(hintHasNonDirectCall) {
			return false
		}
	}
	if hasTable {
		// The only remaining dynamic calls are table calls. Prove that every
		// possible target of the private immutable table belongs to this module.
		_, local := immutablePreparedTableTargets(m, table)
		return local
	}
	return true
}

func (f *fn) loopInterruptible() bool {
	return f.interruptible && (f.sc == nil || !f.sc.taskDirectCalls)
}

// Keep the full proof workspace out of the ordinary module compiler's stack.
// Only prospective self-tail physical leaves need this state.
func proveSelfTailCallerPins(m *wasm.Module, ft *wasm.CompType, i int, opts *CompileOptions, h funcHints, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, immutableTable immutableTableHint) bool {
	proof := fn{m: m, ft: ft, traceFuncIdx: uint32(i + m.ImportedFuncCount()), policy: policy, classifier: classifier, interruptible: opts.Interruptible, moduleEH: h.flags.has(hintModuleEH), gcFrameRoots: opts.GCFrameRoots.Function(i), customInstructions: opts.CustomInstructions, immutableLocalTable: immutableTable.local, immutablePreparedTable: immutableTable.preparedLocal, immutableTableTyped: immutableTable.typed, immutableTableType: immutableTable.typeKey, monomorphicTarget: immutableTable.monomorphicTarget}
	return proof.onlySelfTailTransfers(m.Code[i].BodyBytes)
}

// Parallel workers reserve only the small common local range. A rare large
// function must not multiply its full scratch size by the worker count.
// All local arrays retain their existing growth path beyond this capacity.
func parallelLocalScratchCapacity(allHints []funcHints, inlineTargets inlineTargetTable, hostAdapters []bool) int {
	return min(64, serialLocalScratchCapacity(allHints, inlineTargets, hostAdapters))
}

func serialLocalScratchCapacity(allHints []funcHints, inlineTargets inlineTargetTable, hostAdapters []bool) int {
	maxLocals := 0
	for i := range allHints {
		if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
			continue
		}
		// localCount is the complete parameter-plus-declared-local population.
		maxLocals = max(maxLocals, int(allHints[i].localCount))
	}
	return maxLocals
}

// compileModuleParallel is split from CompileModuleWith so the goroutine closure
// and its captured state cannot escape into or add allocations to the serial path.
func compileModuleParallel(m *wasm.Module, opts CompileOptions, workers, codeCap int, entry, internalEntry []int, allHints []funcHints, hintSidecar funcHintSidecar, immutableTable immutableTableHint, modGlobals []moduleGlobalPin, hostAdapters []bool, inlineTargets inlineTargetTable, moduleTypes moduleTypeCache, policy CodegenPolicy, ms *ModuleStats, guardMode, boundsFacts bool, importedFuncs int, mappedOperands bool) (*a64.CompiledModule, error) {
	requiresLSE := false
	n := len(m.Code)
	if diagnosticsEnabled && ms != nil {
		for i := range m.Code {
			ms.Funcs[i] = &CodegenStats{RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
		}
	}
	states := make([]workerState, workers)
	arenaCap := (codeCap + workers - 1) / workers
	// TinyGo's conservative collector scans native bytes held on the heap.
	// Worker mappings contain only temporary, non-executable code.
	mapWorkerCode := runtime.Compiler == "tinygo" && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && arenaCap >= 64<<10
	if mapWorkerCode {
		defer func() {
			for i := range states {
				if staging := states[i].staging; staging != nil {
					_ = staging.Close()
				}
			}
		}()
	}
	expandedLowering := expandedStackLowering(opts)
	stackCap := workerStackArenaCap(m, allHints, inlineTargets, expandedLowering)
	ctrlCap := workerControlFrameCap(m, allHints)
	localCap := parallelLocalScratchCapacity(allHints, inlineTargets, hostAdapters)
	pressureAt := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	var pressureBytes atomic.Int64
	var pressureOnce sync.Once
	taskDirectCalls := taskDirectCallModule(m, opts, allHints, immutableTable)
	for i := range states {
		states[i].scratch = newCompileScratch(stackCap)
		if mapWorkerCode {
			states[i].staging, _ = coreruntime.NewStagingCodeBuffer(arenaCap)
		}
		if states[i].staging == nil {
			states[i].arena = make([]byte, 0, arenaCap)
		}
		states[i].scratch.mappedOperands = mappedOperands
		if regallocCheckEnabled {
			shared.PrepareSourceWorker(&states[i].scratch.scalar, i, workers)
		}
		states[i].scratch.classifier = classifier
		states[i].scratch.taskDirectCalls = taskDirectCalls
		states[i].scratch.moduleTypes = moduleTypes
		states[i].scratch.hostSegmentProofs = opts.HostSegmentProofs
		states[i].scratch.reserveLocalScratch(localCap)
		if ctrlCap != 0 {
			states[i].scratch.reserveControlFrames(ctrlCap)
		}
	}
	results := make([]funcResult, n)
	var work struct {
		next     atomic.Int64
		failures shared.LowestIndexError
	}
	work.failures.Reset(n)
	var wg sync.WaitGroup
	wg.Add(workers)
	// Capture the shared context once; each worker still owns its scratch.
	runWorker := func(workerID int) {
		defer wg.Done()
		ws := &states[workerID]
		defer func() {
			ws.scratch.finishControlWorker()
			ws.scratch.finishStackWorker()
			ws.scratchStats = workerScratchStats(ws.scratch)
			ws.scratch = nil
		}()
		if regallocCheckEnabled {
			shared.SetSourceContext(&ws.scratch.scalar, codegen.SourceContextFor(opts.Codegen, m))
		}
		for {
			i := int(work.next.Add(1) - 1)
			if i >= n {
				return
			}
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = ms.Funcs[i]
			}
			if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
				st.peep("inline-dead-body")
				results[i] = funcResult{layoutFlags: layoutOmitted}
				continue
			}
			layoutFlags := boolFlag(hostAdapters[i], layoutHostAdapter) | boolFlag(allHints[i].flags.has(hintHasLoop), layoutHasLoop) | boolFlag(allHints[i].flags.has(hintHasCall), layoutHasCall) | boolFlag(allHints[i].flags.has(hintCallsSelf), layoutCallsSelf)
			if mapWorkerCode && ws.staging != nil {
				tail, err := ws.staging.AppendTail(asmCapForBody(len(m.Code[i].BodyBytes)))
				if err != nil {
					work.failures.Record(i, err)
					return
				}
				ws.scratch.asm.B = tail
			}
			hints := hintSidecar.viewAt(allHints[i], i)
			fnCode, rl, internalOff, err := compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, modGlobals, &hints, immutableTable, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.GCFrameRoots.Function(i), opts.CustomInstructions, st, inlineTargets, allHints, policy, ws.scratch)
			if err != nil {
				work.failures.Record(i, err)
				continue
			}
			start := len(ws.arena)
			compactStart, compactEnd, ok := compactFuncResultRange(start, len(fnCode))
			if !ok {
				work.failures.Record(i, fmt.Errorf("arm64: parallel worker code exceeds 4 GiB"))
				continue
			}
			bodyBytes, bodyOK := compactFuncResultValue(len(m.Code[i].BodyBytes))
			compactInternalOff, internalOK := compactFuncResultValue(internalOff)
			if !bodyOK || !internalOK {
				work.failures.Record(i, fmt.Errorf("arm64: parallel function metadata exceeds 32-bit range"))
				continue
			}
			relocStart := len(ws.relocs)
			compactRelocStart, compactRelocEnd, relocOK := compactFuncResultRange(relocStart, len(rl))
			if !relocOK {
				work.failures.Record(i, fmt.Errorf("arm64: parallel worker relocations exceed 32-bit range"))
				continue
			}
			ws.relocs = append(ws.relocs, rl...)
			layoutFlags |= boolFlag(ws.scratch.directPrepared, layoutDirectPrepared)
			layoutFlags |= boolFlag(ws.scratch.directPreparedLight, layoutDirectPreparedLight)
			layoutFlags |= boolFlag(ws.scratch.directPreparedBounded, layoutDirectPreparedBounded)
			if !mapWorkerCode || ws.staging == nil {
				ws.arena = append(ws.arena, fnCode...)
			} else {
				if !ws.staging.CommitTail(fnCode) {
					if err := ws.staging.Append(fnCode); err != nil {
						work.failures.Record(i, err)
						return
					}
				}
				ws.arena = ws.staging.Bytes()
			}
			if ws.scratch.fnState.gcI31Induction {
				if ws.gcI31Inductions == nil {
					ws.gcI31Inductions = make(map[int]bool)
				}
				ws.gcI31Inductions[i] = true
			}
			if layout := ws.scratch.fnState.gcDeadBatchLayout; layout != 0 {
				if ws.gcDeadBatchLayouts == nil {
					ws.gcDeadBatchLayouts = make(map[int]uint64)
				}
				ws.gcDeadBatchLayouts[i] = layout
			}
			result := funcResult{gcReducedBounded: ws.scratch.fnState.gcReducedBounded, requiresLSE: ws.scratch.fnState.requiresLSE, worker: uint32(workerID), start: compactStart, end: compactEnd, relocStart: compactRelocStart, relocEnd: compactRelocEnd, bodyBytes: bodyBytes, layoutFlags: layoutFlags, internalOff: compactInternalOff, extraLayout: functionExtraLayout(allHints[i], policy)}
			if policy.CompactNative {
				if policy.EnabledOption(optSharedAdapters) {
					info := ws.scratch.fnState.sharedAdapterInfo()
					result.adapterOff, result.adapterEnd = info.callOff, info.endOff
				} else {
					info := ws.scratch.fnState.adapterTailInfo()
					result.adapterOff, result.adapterEnd = info.returnOff, info.endOff
				}
				if policy.EnabledOption(optSharedTrapBody) {
					result.trapBody = ws.scratch.fnState.sharedTrapBodyInfo()
				}
			}
			results[i] = result
			ws.gcHelperUses |= ws.scratch.fnState.gcHelperUses
			ws.atomicHelperUses |= ws.scratch.fnState.atomicHelperUses
			if opts.MemoryPressure != nil && pressureBytes.Add(int64(len(fnCode))) >= int64(pressureAt) {
				pressureOnce.Do(opts.MemoryPressure)
			}
		}
	}
	if workers == 1 {
		runWorker(0)
	} else {
		for workerID := range states {
			go runWorker(workerID)
		}
	}
	wg.Wait()
	if i, err := work.failures.Result(); err != nil {
		return nil, fmt.Errorf("arm64: function %d: %w", i, err)
	}
	relocs := parallelCallRelocTable(results, states)

	if !policy.CompactNative {
		// Worker bodies are complete. Compact adapter sharing keeps its old
		// estimate because it temporarily appends an island before compaction.
		joinedBytes := 0
		for i := range states {
			if len(states[i].arena) > int(^uint(0)>>1)-joinedBytes {
				joinedBytes = int(^uint(0) >> 1)
				break
			}
			joinedBytes += len(states[i].arena)
		}
		codeCap = shared.JoinedModuleCodeCapacity(codeCap, joinedBytes, n)
	}
	code := make([]byte, 0, codeCap)
	var directPrepared, directPreparedLight, directPreparedBounded, gcReducedBounded, gcI31Inductions []uint64
	gcHelperUses := shared.GCHelperUsesKnown
	var atomicHelperUses uint8
	for i := range states {
		gcHelperUses |= states[i].gcHelperUses
		atomicHelperUses |= states[i].atomicHelperUses
	}
	var gcDeadBatchLayouts []uint64
	var adapterTails []adapterTailInfo
	var adapters []sharedAdapterInfo
	if policy.CompactNative {
		if policy.EnabledOption(optSharedAdapters) {
			adapters = make([]sharedAdapterInfo, 0, countHostAdapters(hostAdapters))
		} else {
			adapterTails = make([]adapterTailInfo, 0, countHostAdapters(hostAdapters))
		}
	}
	var trapBodyCluster sharedTrapBodyCluster
	for i := range results {
		r := &results[i]
		requiresLSE = requiresLSE || r.requiresLSE
		if r.layoutFlags&layoutOmitted != 0 {
			continue
		}
		if pad := functionStartPaddingFlags(len(code), int(r.bodyBytes), r.layoutFlags, r.extraLayout, policy); pad != 0 {
			code = append(code, alignPad[:pad]...)
		}
		entry[i] = len(code)
		internalEntry[i] = len(code) + int(r.internalOff)
		if r.layoutFlags&layoutDirectPrepared != 0 {
			directPrepared = markDirectPrepared(directPrepared, n, i)
		}
		if r.layoutFlags&layoutDirectPreparedLight != 0 {
			directPreparedLight = markDirectPrepared(directPreparedLight, n, i)
		}
		if layout := states[r.worker].gcDeadBatchLayouts[i]; layout != 0 {
			if gcDeadBatchLayouts == nil {
				gcDeadBatchLayouts = make([]uint64, n)
			}
			gcDeadBatchLayouts[i] = layout
		}
		if states[r.worker].gcI31Inductions[i] {
			gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
		}
		if r.gcReducedBounded {
			gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
		}
		if r.layoutFlags&layoutDirectPreparedBounded != 0 {
			directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
		}
		if adapterTails != nil && r.adapterOff != 0 {
			adapterTails = append(adapterTails, adapterTailInfo{function: uint32(i), returnOff: r.adapterOff, endOff: r.adapterEnd})
		}
		if adapters != nil && r.adapterEnd != 0 {
			adapters = append(adapters, sharedAdapterInfo{function: uint32(i), callOff: r.adapterOff, endOff: r.adapterEnd})
		}
		fnCode := states[int(r.worker)].arena[int(r.start):int(r.end)]
		if r.layoutFlags&layoutHostAdapter != 0 {
			trapBodyCluster.reset()
		}
		if policy.EnabledOption(optSharedTrapBody) && policy.CompactNative {
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = ms.Funcs[i]
			}
			fnCode = trapBodyCluster.share(code, fnCode, entry[i], r.trapBody, st)
		}
		code = append(code, fnCode...)
	}
	moduleOther := 0
	if adapters != nil {
		var err error
		var sharedBytes int
		code, sharedBytes, err = shareAdapters(code, entry, internalEntry, &relocs, adapters, opts.GCFrameRoots, ms)
		if err != nil {
			return nil, err
		}
		moduleOther += sharedBytes
	} else if adapterTails != nil {
		var err error
		var sharedBytes int
		code, sharedBytes, err = shareAdapterTails(code, entry, internalEntry, &relocs, adapterTails, opts.GCFrameRoots, ms)
		if err != nil {
			return nil, err
		}
		moduleOther += sharedBytes
	}
	if buildfeatures.GC != 0 && needsGCObjectStub(&relocs) {
		relocs.gcObjectEntry = len(code)
		code = emitGCObjectStub(code)
		moduleOther += len(code) - relocs.gcObjectEntry
	}
	if err := finalizeOmittedInlineEntries(entry, internalEntry, &relocs, hostAdapters, inlineTargets); err != nil {
		return nil, err
	}
	if err := patchCallRelocs(code, entry, internalEntry, &relocs, ms); err != nil {
		return nil, err
	}
	directPreparedBounded = mergeGCReducedBounds(resolveBoundedPreparedEntries(m, directPreparedBounded, allHints, relocs, immutableTable), gcReducedBounded)
	finalizeModuleNativeSize(ms, len(code), moduleOther, 0)
	if profileEnabled && opts.Profile {
		recordProfileRegions(ms, entry, importedFuncs, len(code), len(code)-moduleOther, moduleOther)
	}
	if diagnosticsEnabled && ms != nil {
		for i := range states {
			ms.Compile.AddWorkerScratch(states[i].scratchStats)
		}
	}
	ms.finalizeCompileResourceStats()
	if diagnosticsEnabled && explainEnabled && ms != nil {
		fmt.Fprint(os.Stderr, ms.String())
	}
	return &a64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, RequiresARM64LSE: requiresLSE, Code: code, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedLight: directPreparedLight, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: immutableTable.local}, nil
}

// finalizeOmittedInlineEntries closes the module-layout seam for standalone
// bodies proved unreachable by compact inlining. Any surviving relocation fails
// closed. Entry metadata remains structurally valid by aliasing omitted logical
// functions to one retained internal entry; the proof guarantees it is never
// observed by Wasm or the host.
func finalizeOmittedInlineEntries(entry, internalEntry []int, relocs *callRelocTable, hostAdapters []bool, targets inlineTargetTable) error {
	// Ordinary layouts have no omitted body and need no relocation proof walk.
	hasOmitted := false
	if inlineDeadBodyEnabled && targets.data != nil {
		for i := range targets.data.targets {
			if targets.data.targets[i].omitStandalone {
				hasOmitted = true
				break
			}
		}
	}
	if !hasOmitted {
		return nil
	}
	if len(entry) == 0 {
		return nil
	}
	anchor := -1
	for i := range entry {
		if !targets.omitStandaloneBody(i, hostAdapters[i]) {
			anchor = i
			break
		}
	}
	if anchor < 0 {
		return fmt.Errorf("arm64: every local function was marked as an omitted inline body")
	}
	for caller := 0; caller < relocs.functions(); caller++ {
		functionRelocs := relocs.serialFunction(caller)
		if relocs.results != nil {
			functionRelocs = relocs.parallelFunction(caller)
		}
		for _, rl := range functionRelocs {
			if rl.gcObject {
				continue
			}
			target := int(rl.target)
			if rl.target != invalidCallRelocField && target < len(entry) && targets.omitStandaloneBody(target, hostAdapters[target]) {
				return fmt.Errorf("arm64: function %d retains relocation to omitted inline body %d", caller, rl.target)
			}
		}
	}
	alias := internalEntry[anchor]
	for i := range entry {
		if targets.omitStandaloneBody(i, hostAdapters[i]) {
			entry[i], internalEntry[i] = alias, alias
		}
	}
	return nil
}

func patchCallRelocs(code []byte, entry, internalEntry []int, relocs *callRelocTable, diagnostics ...*ModuleStats) error {
	return patchCallRelocsReclaim(code, entry, internalEntry, relocs, nil, diagnostics...)
}

func patchCallRelocsReclaim(code []byte, entry, internalEntry []int, relocs *callRelocTable, staging *coreruntime.CodeBuffer, diagnostics ...*ModuleStats) error {
	if len(entry) < relocs.functions() {
		return fmt.Errorf("arm64: relocation entry table has %d functions, want at least %d", len(entry), relocs.functions())
	}
	asm := &a64.Asm{B: code}
	for i := 0; i < relocs.functions(); i++ {
		base := entry[i]
		functionRelocs := relocs.serialFunction(i)
		if relocs.results != nil {
			functionRelocs = relocs.parallelFunction(i)
		}
		if staging != nil && len(functionRelocs) != 0 {
			staging.ReclaimStagingFixups(base)
		}
		for _, rl := range functionRelocs {
			if rl.at == invalidCallRelocField || base < 0 || base > len(code)-4 || uint64(rl.at) > uint64(len(code)-base-4) {
				return fmt.Errorf("arm64: invalid relocation site %#x in function %d for %d-byte code image", rl.at, i, len(code))
			}
			if rl.gcObject {
				if relocs.gcObjectEntry <= 0 || relocs.gcObjectEntry >= len(code) || !patchGCObjectCall(asm, base+int(rl.at), relocs.gcObjectEntry, rl.target) {
					return fmt.Errorf("arm64: invalid checked-object leaf relocation in function %d", i)
				}
				continue
			}
			targetIndex := int(rl.target)
			if rl.target == invalidCallRelocField || targetIndex >= len(entry) {
				return fmt.Errorf("arm64: invalid call relocation target %d for function %d", rl.target, i)
			}
			site := base + int(rl.at)
			target := entry[targetIndex]
			if rl.internal {
				if targetIndex >= len(internalEntry) {
					return fmt.Errorf("arm64: missing internal entry for call relocation target %d in function %d", rl.target, i)
				}
				target = internalEntry[targetIndex]
			}
			if !asm.PatchBranch26(site, target) {
				return fmt.Errorf("arm64 direct call relocation from function %d at %#x to function %d at %#x exceeds BL range", i, site, rl.target, target)
			}
			if buildfeatures.TailCall != 0 && rl.tail && rl.internal && rl.at >= 12 && threadTailEntryTest(code, site, target) && diagnosticsEnabled && len(diagnostics) > 0 && diagnostics[0] != nil {
				ms := diagnostics[0]
				if i < len(ms.Funcs) && ms.Funcs[i] != nil {
					ms.Funcs[i].NativeSize.FrameAdjustmentBytes -= 8
					ms.Funcs[i].NativeSize.DeadFrameReservationBytes -= 8
					ms.Funcs[i].peep("tail-local-entry-test")
				}
				if ms.NativeSize.TotalBytes != 0 {
					ms.NativeSize.FrameAdjustmentBytes -= 8
					ms.NativeSize.DeadFrameReservationBytes -= 8
				}
			}
		}
	}
	return nil
}

func finalizeModuleNativeSize(ms *ModuleStats, codeLen, moduleOther, mappedBytes int) {
	if !diagnosticsEnabled || ms == nil {
		return
	}
	var native shared.NativeSizeReport
	native.TotalBytes = codeLen
	for _, fn := range ms.Funcs {
		if fn != nil {
			native.AddFunction(fn.NativeSize)
		}
	}
	type adapterShape struct {
		hash  uint64
		bytes int
	}
	shapes := make(map[adapterShape]struct{}) // stats-only
	for _, fn := range ms.Funcs {
		if fn == nil || fn.NativeSize.HostAdapterBytes == 0 {
			continue
		}
		native.HostAdapterCount++
		shape := adapterShape{fn.NativeSize.HostAdapterShapeHash, fn.NativeSize.HostAdapterBytes}
		if _, ok := shapes[shape]; ok {
			continue
		}
		shapes[shape] = struct{}{}
		native.HostAdapterUniqueBytes += shape.bytes
	}
	native.HostAdapterShapeCount = len(shapes)
	native.HostAdapterDuplicateBytes = native.HostAdapterBytes - native.HostAdapterUniqueBytes
	tailShapes := make(map[adapterShape]struct{}) // stats-only
	tailBytes := 0
	for _, fn := range ms.Funcs {
		if fn == nil || fn.NativeSize.HostAdapterTailBytes == 0 {
			continue
		}
		tailBytes += fn.NativeSize.HostAdapterTailBytes
		shape := adapterShape{fn.NativeSize.HostAdapterTailShapeHash, fn.NativeSize.HostAdapterTailBytes}
		if _, ok := tailShapes[shape]; ok {
			continue
		}
		tailShapes[shape] = struct{}{}
		native.HostAdapterTailUniqueBytes += shape.bytes
	}
	native.HostAdapterTailShapeCount = len(tailShapes)
	native.HostAdapterTailDuplicateBytes = tailBytes - native.HostAdapterTailUniqueBytes
	native.ModuleOtherBytes = moduleOther
	native.FunctionAlignmentBytes = codeLen - native.FunctionBytes - moduleOther
	if native.FunctionAlignmentBytes < 0 {
		native.ModuleOtherBytes = native.FunctionAlignmentBytes
		native.FunctionAlignmentBytes = 0
	}
	ms.NativeSize = native
	ms.NativeSize.SetExecutableMapping(codeLen, mappedBytes)
}

// moduleGlobalPinInfos converts the internal module-global pin assignments to the
// display form used by ModuleStats (register names instead of Reg values).
func moduleGlobalPinInfos(pins []moduleGlobalPin) []ModuleGlobalPinInfo {
	if len(pins) == 0 {
		return nil
	}
	out := make([]ModuleGlobalPinInfo, len(pins))
	for i, p := range pins {
		out[i] = ModuleGlobalPinInfo{Global: p.global, Reg: regName(p.reg)}
	}
	return out
}

// moduleGlobalPin is a module-wide global→register assignment (WARP's model).
type moduleGlobalPin struct {
	global uint32
	reg    Reg
}

// moduleGlobalRegs are the registers reserved for module-pinned globals, in
// assignment order. They are carved out of every function's pin pool and the
// allocator, like linMemReg (linMem) and X27 (memSize). Up to K of these are spent
// per module, chosen adaptively by pickModuleGlobals: the first is cheap, each
// extra one demands a much hotter global (it steals a pinned-local register from
// every function module-wide). X26 is unavailable because arm64 keeps linMem there
// to avoid clobbering Go's X28/g register while native code is running.
var moduleGlobalRegs = []Reg{X25, X24, X23}

// pickModuleGlobals aggregates loop-weighted global hotness across the whole
// module and assigns the top mutable int globals a module-wide register. The
// bar (an aggregate score of one loop-level use in several functions) keeps the
// reservation from costing pin-pool registers on modules that barely touch
// globals.
// computeModuleHints scans every function body ONCE, returning per-function hints
// plus the module-wide aggregated global scores. The scan uses one reusable dense
// accumulator and retains only the globals each function actually touches. This
// avoids both a second body pass and a functions-by-globals retained matrix. The
// standalone computeModuleGlobalScores is retained as the parity oracle in tests.
func computeModuleHints(m *wasm.Module, nGlobals, importedFuncs int) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithPolicy(m, nGlobals, importedFuncs, currentCodegenPolicy(), false)
}

func computeModuleHintsWithPolicy(m *wasm.Module, nGlobals, importedFuncs int, policy CodegenPolicy, detailedResidency bool) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, 1, policy, detailedResidency)
}

func computeModuleHintsWithWorkersPolicy(m *wasm.Module, nGlobals, importedFuncs, workers int, policy CodegenPolicy) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, workers, policy, false)
}

func computeModuleHintsWithWorkersResidencyPolicy(m *wasm.Module, nGlobals, importedFuncs, workers int, policy CodegenPolicy, detailedResidency bool) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithGrowCalls(m, nGlobals, importedFuncs, workers, policy, detailedResidency, nil)
}

func computeModuleHintsWithGrowCalls(m *wasm.Module, nGlobals, importedFuncs, workers int, policy CodegenPolicy, detailedResidency bool, growCalls *shared.GrowCallSummary) ([]funcHints, funcHintSidecar, []int64, error) {
	n := len(m.Code)
	allHints := make([]funcHints, n)
	totalScores := 0
	intervalLocals := 0
	intervalFunctions := 0
	eventReserve := 0
	moduleEH := m.TagCount() != 0
	storageModuleEH := moduleEH
	for i := range m.Code {
		ft, ok := m.LocalFuncType(i)
		if !ok {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: unknown function type", i)
		}
		count, err := countLocals(ft.Params, m.Code[i].Locals)
		if err != nil {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: %w", i, err)
		}
		intervalStorage := intervalRegionHintStorageEligible(policy.EnabledOption(optIntervalRegionPins), len(m.Code[i].BodyBytes), count, storageModuleEH)
		scoreCount := count
		if count > 64 && !intervalStorage {
			scoreCount = 64
		}
		if scoreCount > int(^uint(0)>>1)-totalScores {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint locals overflow")
		}
		allHints[i].localCount = uint16(count)
		allHints[i].flags.assign(hintIntervalRegionStorage, intervalStorage)
		totalScores += scoreCount
		if intervalStorage {
			if count > int(^uint(0)>>1)-intervalLocals {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint interval locals overflow")
			}
			intervalLocals += count
			intervalFunctions++
			eventReserve = max(eventReserve, min(shared.LocalEventInitialCapacity, len(m.Code[i].BodyBytes)/2))
		}
	}
	if uint64(totalScores) > uint64(^uint32(0)) || uint64(intervalLocals) > uint64(^uint32(0)) {
		return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint local sidecar exceeds 32-bit index capacity")
	}
	localScores := make([]uint32, totalScores)
	// Dense storage needs no per-function index. Use sparse ranges only when
	// their index plus eligible-local payload is strictly smaller, so this
	// representation cannot increase retained last-get bytes on modules where
	// most functions qualify for interval regions.
	denseLastGets := uint64(totalScores) * 4
	sparseLastGets := uint64(intervalLocals)*4 + uint64(intervalFunctions)*8
	compactLastGets := sparseLastGets < denseLastGets
	lastGetCount := totalScores
	if compactLastGets {
		lastGetCount = intervalLocals + intervalFunctions*2
	}
	localLastGets := make([]uint32, lastGetCount)
	localEventMeta := make([]uint32, intervalFunctions*2)
	var residencyShadow []shared.ResidencyShadowEntry
	if detailedResidency {
		residencyShadow = make([]shared.ResidencyShadowEntry, intervalFunctions)
	}
	var sparseGlobals []shared.GlobalHint
	var loopIntConsts []loopIntConstHintEntry
	var agg []int64
	if nGlobals > 0 && n > 0 {
		agg = make([]int64, nGlobals)
	}
	intervalRangeAt := 0
	collectLoopIntConsts := policy.EnabledOption(optLoopIntConst)
	collectLoopMemoryBases := policy.EnabledOption(optLoopMemoryBase)
	if parallelHintScanEligible(m, nGlobals, workers) {
		var parallelEH bool
		var err error
		sparseGlobals, loopIntConsts, intervalRangeAt, parallelEH, err = scanModuleHintsParallel(m, nGlobals, importedFuncs, workers, allHints, localScores, localLastGets, compactLastGets, intervalFunctions, localEventMeta, residencyShadow, eventReserve, detailedResidency, collectLoopIntConsts, collectLoopMemoryBases)
		if err != nil {
			return nil, funcHintSidecar{}, nil, err
		}
		moduleEH = moduleEH || parallelEH
		for _, gh := range sparseGlobals {
			agg[gh.Index] += int64(gh.Score)
		}
	} else {
		var sparseAccum shared.GlobalHintAccumulator
		eligibilityTracker := newGlobalEligibilityTracker(nGlobals)
		scoreAt := 0
		intervalAt := intervalFunctions * 2
		classifier := wasm.NewModuleInstructionClassifier(m, true)
		var localEvents shared.LocalEventTape
		if detailedResidency {
			localEvents.Events = make([]shared.LocalEvent, 0, eventReserve)
		}
		intervalEventAt := 0
		var scanner byteBodyScanner
		scanner.growCalls = growCalls
		completeGrowCalls := growCalls != nil
		for i := range m.Code {
			if len(m.Code[i].BodyBytes) == 0 {
				completeGrowCalls = false
			}
			nLocals := int(allHints[i].localCount)
			intervalStorage := allHints[i].flags.has(hintIntervalRegionStorage)
			scoreCount := retainedLocalScoreCount(allHints[i])
			sparseAccum.Reset(nGlobals)
			h := funcHintsWithStorage(localScores[scoreAt : scoreAt+scoreCount])
			if compactLastGets {
				if intervalStorage {
					h.localLastGet = localLastGets[intervalAt : intervalAt+nLocals]
					localLastGets[intervalRangeAt] = uint32(scoreAt)
					localLastGets[intervalRangeAt+1] = uint32(intervalAt)
					intervalRangeAt += 2
					intervalAt += nLocals
				}
			} else {
				if intervalStorage {
					h.localLastGet = localLastGets[scoreAt : scoreAt+nLocals]
				}
			}
			h.nLocals = nLocals
			h.localCount = uint16(nLocals)
			h.localStart = uint32(scoreAt)
			if intervalStorage {
				if detailedResidency {
					localEvents.Reset(shared.LocalEventLimit)
				} else {
					localEvents.ResetCountOnly(shared.LocalEventLimit)
				}
				h.localEvents = &localEvents
			}
			h.inlineCallSites = allHints[i].inlineCallSites
			h.directCallRefs = allHints[i].directCallRefs
			h.flags.assign(hintHasInlineLoopCall, allHints[i].flags.has(hintHasInlineLoopCall))
			var err error
			h, err = scanner.scanFuncBodyIntoModule(m.Code[i], nLocals, nGlobals, uint32(importedFuncs+i), m.BranchHintsForFunc(uint32(importedFuncs+i)), h, &eligibilityTracker, m, &classifier, allHints, importedFuncs, &sparseAccum, collectLoopIntConsts, collectLoopMemoryBases)
			if err != nil {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: %w", i, err)
			}
			h.inlineCallSites = allHints[i].inlineCallSites
			h.directCallRefs = allHints[i].directCallRefs
			h.flags.assign(hintHasInlineLoopCall, allHints[i].flags.has(hintHasInlineLoopCall))
			if intervalStorage {
				h.setLocalEventSummary(localEvents.Count(), localEvents.Overflow)
				localEventMeta[intervalEventAt*2] = h.localStart
				localEventMeta[intervalEventAt*2+1] = h.localEventMeta
				if detailedResidency {
					residencyShadow[intervalEventAt] = shared.ResidencyShadowEntry{LocalStart: h.localStart, Summary: summarizeHintResidency(&localEvents, nLocals, detailedResidency)}
				}
				intervalEventAt++
			}
			h.flags.assign(hintIntervalRegionStorage, intervalStorage)
			if h.loopIntConstCount != 0 {
				loopIntConsts = append(loopIntConsts, loopIntConstHintEntry{function: uint32(i), bits: h.loopIntConst, types: h.loopIntConstTypes, count: h.loopIntConstCount})
			}
			scoreAt += scoreCount
			moduleEH = moduleEH || h.flags.has(hintModuleEH)
			allHints[i] = h.funcHints
			start := len(sparseGlobals)
			sparseGlobals = sparseAccum.AppendTo(sparseGlobals)
			if uint64(len(sparseGlobals)) > uint64(^uint32(0)) {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint global sidecar exceeds 32-bit index capacity")
			}
			allHints[i].globalStart = uint32(start)
			allHints[i].globalCount = uint32(len(sparseGlobals) - start)
			for _, gh := range sparseGlobals[start:] {
				agg[gh.Index] += int64(gh.Score)
			}
		}
		if completeGrowCalls {
			growCalls.Finish(m)
		}
	}
	moduleSIMD := false
	for i := range allHints {
		moduleSIMD = moduleSIMD || allHints[i].flags.has(hintModuleSIMD)
	}
	if moduleEH || moduleSIMD {
		for i := range allHints {
			allHints[i].flags.assign(hintModuleEH, moduleEH)
			allHints[i].flags.assign(hintModuleSIMD, moduleSIMD)
		}
	}
	if buildfeatures.ExceptionHandling != 0 && moduleEH && !storageModuleEH {
		localScores = compactEHLocalScores(allHints, localScores)
		localLastGets = nil
		localEventMeta = nil
		residencyShadow = nil
		intervalRangeAt = 0
	}
	return allHints, funcHintSidecar{
		localScore:             localScores,
		localLastGet:           localLastGets,
		localEventMeta:         localEventMeta,
		residencyShadow:        residencyShadow,
		loopIntConsts:          loopIntConsts,
		sparseGlobals:          sparseGlobals,
		localLastGetRangeCount: uint32(intervalRangeAt / 2),
	}, agg, nil
}

// summarizeHintResidency uses the same bounded event tape and planner for
// serial and parallel scans. Each worker owns its tape; output slots are
// assigned in function order before workers start.
func summarizeHintResidency(tape *shared.LocalEventTape, nLocals int, detailed bool) shared.ResidencyShadowSummary {
	if !detailed {
		return shared.ResidencyShadowSummary{}
	}
	return shared.PlanResidencyTransitionShadow(tape.Events, nLocals, maxIntervalRegionRegs, tape.Overflow)
}

const (
	minParallelHintBodyBytes     = 16 << 10
	maxParallelHintGlobalEntries = 1 << 18
)

// parallelHintScanEligible bounds the extra dense global scratch retained by
// workers and leaves tiny or programmatically constructed modules on the
// allocation-minimal serial path.
func parallelHintScanEligible(m *wasm.Module, nGlobals, workers int) bool {
	if workers <= 1 || len(m.Code) < workers*2 || uint64(nGlobals)*uint64(workers) > maxParallelHintGlobalEntries {
		return false
	}
	bodyBytes := 0
	for i := range m.Code {
		if len(m.Code[i].BodyBytes) == 0 {
			return false
		}
		bodyBytes += len(m.Code[i].BodyBytes)
	}
	return bodyBytes >= minParallelHintBodyBytes
}

type parallelCalleeHints struct {
	direct atomic.Uint32
	inline atomic.Uint32
	loop   atomic.Bool
}

// Global offsets use each function's existing hint fields until flattening.
// Only the worker and event-sidecar owner need separate temporary storage.
type parallelHintOwner struct {
	worker uint32
	event  uint32
}

type parallelHintWorker struct {
	elig            globalEligibilityTracker
	globals         shared.GlobalHintAccumulator
	retained        []shared.GlobalHint
	classifier      wasm.ModuleInstructionClassifier
	localEvents     shared.LocalEventTape
	frameScratch    [4]globalEligibilityFrame
	globalScratch   [8]uint32
	retainedScratch [8]shared.GlobalHint
	loopIntConsts   []loopIntConstHintEntry
	loopIntConstAt  int
}

// The caller has already bounded workers * nGlobals with
// maxParallelHintGlobalEntries. Dense storage is one module-owned allocation;
// each worker gets exclusive, capacity-bounded slices and small scope scratch.
func newParallelHintWorkers(m *wasm.Module, nGlobals, workers int) []parallelHintWorker {
	states := make([]parallelHintWorker, workers)
	words := make([]uint32, 3*nGlobals*workers)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range states {
		state := &states[i]
		start := i * 3 * nGlobals
		state.elig.marks = words[start : start+nGlobals : start+nGlobals]
		state.elig.frames = state.frameScratch[:0]
		state.retained = state.retainedScratch[:0]
		state.elig.globals = state.globalScratch[:0]
		state.globals.ResetWithScratch(nGlobals, words[start+nGlobals:start+3*nGlobals:start+3*nGlobals])
		state.classifier = classifier
	}
	return states
}

func scanModuleHintsParallel(m *wasm.Module, nGlobals, importedFuncs, workers int, allHints []funcHints, localScores, localLastGets []uint32, compactLastGets bool, intervalFunctions int, localEventMeta []uint32, residencyShadow []shared.ResidencyShadowEntry, eventReserve int, detailedResidency, collectLoopIntConsts, collectLoopMemoryBases bool) (sparseGlobals []shared.GlobalHint, loopIntConsts []loopIntConstHintEntry, intervalRangeAt int, moduleEH bool, err error) {
	// Assign every worker-owned local range before starting goroutines. globalStart
	// temporarily carries the last-get start and is replaced during flattening.
	scoreAt, intervalAt := 0, intervalFunctions*2
	for i := range allHints {
		h := &allHints[i]
		nLocals := int(h.localCount)
		h.localStart = uint32(scoreAt)
		if h.flags.has(hintIntervalRegionStorage) {
			lastGetAt := scoreAt
			if compactLastGets {
				lastGetAt = intervalAt
				localLastGets[intervalRangeAt] = uint32(scoreAt)
				localLastGets[intervalRangeAt+1] = uint32(intervalAt)
				intervalRangeAt += 2
				intervalAt += nLocals
			}
			h.globalStart = uint32(lastGetAt)
		}
		scoreAt += retainedLocalScoreCount(*h)
	}

	states := newParallelHintWorkers(m, nGlobals, workers)
	calleeHints := make([]parallelCalleeHints, len(allHints))
	owners := make([]parallelHintOwner, len(allHints))
	eventAt := uint32(0)
	for i := range allHints {
		if allHints[i].flags.has(hintIntervalRegionStorage) {
			owners[i].event = eventAt
			eventAt++
		}
	}
	var next atomic.Int64
	var failures shared.LowestIndexError
	failures.Reset(len(allHints))
	var wg sync.WaitGroup
	wg.Add(workers)
	// Capture the shared context once; each worker still owns its scratch.
	runWorker := func(workerID int) {
		defer wg.Done()
		state := &states[workerID]
		var scanner byteBodyScanner
		for {
			i := int(next.Add(1) - 1)
			if i >= len(allHints) || !failures.ShouldStart(i) {
				return
			}
			base := allHints[i]
			nLocals := int(base.localCount)
			localStart := int(base.localStart)
			h := funcHintsWithStorage(localScores[localStart : localStart+retainedLocalScoreCount(base)])
			h.nLocals = nLocals
			h.localCount = base.localCount
			h.localStart = base.localStart
			h.flags.assign(hintIntervalRegionStorage, base.flags.has(hintIntervalRegionStorage))
			if base.flags.has(hintIntervalRegionStorage) {
				lastGetStart := int(base.globalStart)
				h.localLastGet = localLastGets[lastGetStart : lastGetStart+nLocals]
			}
			if base.flags.has(hintIntervalRegionStorage) {
				if detailedResidency && state.localEvents.Events == nil {
					state.localEvents.Events = make([]shared.LocalEvent, 0, eventReserve)
				}
				if detailedResidency {
					state.localEvents.Reset(shared.LocalEventLimit)
				} else {
					state.localEvents.ResetCountOnly(shared.LocalEventLimit)
				}
				h.localEvents = &state.localEvents
			}
			state.globals.Reset(nGlobals)
			h, scanErr := scanner.scanBodyBytesIntoModule(m.Code[i].BodyBytes, m.Code[i].LocalDeclBytes, nLocals, nGlobals, uint32(importedFuncs+i), m.BranchHintsForFunc(uint32(importedFuncs+i)), h, &state.elig, m, &state.classifier, nil, calleeHints, importedFuncs, &state.globals, collectLoopIntConsts, collectLoopMemoryBases)
			if scanErr != nil {
				failures.Record(i, fmt.Errorf("function %d hints: %w", i, scanErr))
				continue
			}
			h.flags.assign(hintIntervalRegionStorage, base.flags.has(hintIntervalRegionStorage))
			if base.flags.has(hintIntervalRegionStorage) {
				event := int(owners[i].event)
				h.setLocalEventSummary(state.localEvents.Count(), state.localEvents.Overflow)
				localEventMeta[event*2] = h.localStart
				localEventMeta[event*2+1] = h.localEventMeta
				if detailedResidency {
					residencyShadow[event] = shared.ResidencyShadowEntry{LocalStart: h.localStart, Summary: summarizeHintResidency(&state.localEvents, nLocals, detailedResidency)}
				}
			}
			allHints[i] = h.funcHints
			if h.loopIntConstCount != 0 {
				state.loopIntConsts = append(state.loopIntConsts, loopIntConstHintEntry{function: uint32(i), bits: h.loopIntConst, types: h.loopIntConstTypes, count: h.loopIntConstCount})
			}
			start := len(state.retained)
			state.retained = state.globals.AppendTo(state.retained)
			if uint64(len(state.retained)) > uint64(^uint32(0)) {
				failures.Record(i, fmt.Errorf("function %d hints: worker global sidecar exceeds 32-bit index capacity", i))
				continue
			}
			allHints[i].globalStart = uint32(start)
			allHints[i].globalCount = uint32(len(state.retained) - start)
			owners[i].worker = uint32(workerID)
		}
	}
	for workerID := range states {
		go runWorker(workerID)
	}
	wg.Wait()
	if _, err := failures.Result(); err != nil {
		return nil, nil, 0, false, err
	}

	var totalGlobals uint64
	for i := range owners {
		totalGlobals += uint64(allHints[i].globalCount)
		if totalGlobals > uint64(^uint32(0)) || totalGlobals > uint64(^uint(0)>>1)/uint64(unsafe.Sizeof(shared.GlobalHint{})) {
			return nil, nil, 0, false, fmt.Errorf("function hint global sidecar exceeds 32-bit index capacity")
		}
	}
	// One destination allocation; use the serial accumulator's capacity contract.
	globalCapacity := shared.GlobalHintCapacity(int(totalGlobals))
	if uint64(globalCapacity) > uint64(^uint(0)>>1)/uint64(unsafe.Sizeof(shared.GlobalHint{})) {
		return nil, nil, 0, false, fmt.Errorf("function hint global sidecar exceeds addressable byte capacity")
	}
	if totalGlobals != 0 {
		sparseGlobals = make([]shared.GlobalHint, 0, globalCapacity)
	}
	for i := range allHints {
		r := owners[i]
		// A worker claims function indexes in increasing order. Merge its sparse
		// constants in module order, with the same append capacity as serial.
		state := &states[r.worker]
		if allHints[i].hasLoopIntConsts() {
			loopIntConsts = append(loopIntConsts, state.loopIntConsts[state.loopIntConstAt])
			state.loopIntConstAt++
		}
		start := allHints[i].globalStart
		count := allHints[i].globalCount
		stateGlobals := states[r.worker].retained[start : start+count]
		allHints[i].globalStart = uint32(len(sparseGlobals))
		allHints[i].globalCount = uint32(len(stateGlobals))
		sparseGlobals = append(sparseGlobals, stateGlobals...)
		moduleEH = moduleEH || allHints[i].flags.has(hintModuleEH)
	}
	for i := range allHints {
		calls := &calleeHints[i]
		allHints[i].directCallRefs = uint8(min(calls.direct.Load(), uint32(^uint8(0))))
		allHints[i].inlineCallSites = uint16(min(calls.inline.Load(), uint32(^uint16(0))))
		allHints[i].flags.assign(hintHasInlineLoopCall, calls.loop.Load())
	}
	return sparseGlobals, loopIntConsts, intervalRangeAt, moduleEH, nil
}

// compactEHLocalScores drops interval-only storage when a tagless try_table or
// throw makes the module-wide EH requirement visible during the fused body
// scan. This rare-path copy avoids adding a second body pass to ordinary
// modules while allowing the oversized transient backing to be collected.
func compactEHLocalScores(allHints []funcHints, scores []uint32) []uint32 {
	total := 0
	for i := range allHints {
		total += min(int(allHints[i].localCount), 64)
		allHints[i].flags.assign(hintIntervalRegionStorage, false)
	}
	if total == len(scores) {
		return scores
	}
	compact := make([]uint32, total)
	at := 0
	for i := range allHints {
		count := min(int(allHints[i].localCount), 64)
		start := int(allHints[i].localStart)
		copy(compact[at:at+count], scores[start:start+count])
		allHints[i].localStart = uint32(at)
		at += count
	}
	return compact
}

// computeImmutableTableHint derives the module-owned table proof after the
// function scans have established whether any body mutates table zero.
func computeImmutableTableHint(m *wasm.Module, allHints []funcHints, policy CodegenPolicy) immutableTableHint {
	immutableLocalTable := policy.EnabledOption(optImmutableTable) &&
		m.ImportedTableCount() == 0 && len(m.Tables) == 1 && !moduleExportsTable(m)
	if immutableLocalTable {
		for i := range allHints {
			if allHints[i].flags.has(hintMutatesTable) {
				immutableLocalTable = false
				break
			}
		}
	}
	if immutableLocalTable {
		tableType, tableTyped := immutableLocalTableTypeWithPolicy(m, policy)
		hint := immutableTableHint{
			local:             true,
			typeKey:           tableType,
			typed:             tableTyped,
			monomorphicTarget: -1,
		}
		hint.preparedTargets, hint.preparedLocal = immutablePreparedTableTargets(m, hint)
		if hint.preparedLocal {
			hint.monomorphicTarget = immutableLocalTableTarget(m)
		}
		return hint
	}
	return immutableTableHint{monomorphicTarget: -1}
}

// immutableLocalTableTarget returns the sole local function stored in table 0,
// or -1 when entries may name different functions (or use expression forms the
// narrow specialization does not prove). The immutable-table preconditions are
// checked by computeImmutableTableHint before this helper is used.
func immutableLocalTableTarget(m *wasm.Module) int {
	target := -1
	// A table initializer prefills every slot with its default element, so that
	// target is also a possible non-null entry (active elements below override
	// individual slots). Fold it into the monomorphic set; a non-ref.func/-ref.null
	// initializer we cannot prove disqualifies the direct-call specialization.
	if len(m.Tables) == 1 && m.Tables[0].Init != nil {
		ee, err := wasm.ParseElementExpr(*m.Tables[0].Init)
		if err != nil || ee.HasGlobal {
			return -1
		}
		if !ee.Null {
			local := int(ee.FuncIndex) - m.ImportedFuncCount()
			if local < 0 || local >= len(m.Code) {
				return -1
			}
			target = local
		}
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue
		}
		if e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
			return -1
		}
		for _, idx := range e.Kind.Funcs {
			local := int(idx) - m.ImportedFuncCount()
			if local < 0 || local >= len(m.Code) {
				return -1
			}
			if target < 0 {
				target = local
			} else if target != local {
				return -1
			}
		}
	}
	return target
}

func moduleExportsTable(m *wasm.Module) bool {
	for i := range m.Exports {
		if m.Exports[i].Index.Kind == wasm.ExternTable {
			return true
		}
	}
	return false
}

func immutableLocalTableType(m *wasm.Module) (uint64, bool) {
	return immutableLocalTableTypeWithPolicy(m, currentCodegenPolicy())
}

func immutableLocalTableTypeWithPolicy(m *wasm.Module, policy CodegenPolicy) (uint64, bool) {
	if !policy.EnabledOption(optImmutableTableType) || len(m.Tables) != 1 || m.Tables[0].Init != nil {
		return 0, false
	}
	var want uint64
	found := false
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue // cannot reach the table without table.init, already excluded
		}
		if e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
			return 0, false
		}
		for _, idx := range e.Kind.Funcs {
			typeIdx, ok := m.FuncTypeIndex(uint32(idx))
			if !ok {
				return 0, false
			}
			key, ok := m.StructuralTypeKeyChecked(typeIdx.Index)
			if !ok {
				return 0, false
			}
			if !found {
				want, found = key, true
			} else if key != want {
				return 0, false
			}
		}
	}
	return want, found
}

func computeModuleGlobalScores(m *wasm.Module, nGlobals int) ([]int64, error) {
	if nGlobals == 0 || len(m.Code) == 0 {
		return nil, nil
	}
	agg := make([]int64, nGlobals)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		if err := scanFuncGlobalScores(m, &classifier, m.Code[i], nGlobals, func(g uint32, score int64) {
			agg[g] += score
		}); err != nil {
			return nil, fmt.Errorf("function %d global scores: %w", i, err)
		}
	}
	return agg, nil
}

func pickModuleGlobals(m *wasm.Module, nGlobals int, agg []int64) []moduleGlobalPin {
	if nGlobals == 0 || len(m.Code) == 0 {
		return nil
	}
	type cand struct {
		g     int
		score int64
	}
	var cs []cand
	// A module pin is an ABI-wide reservation, not a function-local choice: every
	// function must preserve the register even when it never reads that global.
	// Demand enough aggregate reuse to amortize that opportunity cost for the
	// FIRST pin as well as later pins. Empirically this retains json-as's burst
	// globals (g2/g4/g25 = 4603/1350/737 -> K=3), while rejecting blake-as's
	// modest g11/g10/g8 candidates (133/125/98), where K=1 displaced a hot local
	// and made the compression loop about 5% slower.
	extraBar := 50 * loopWeight(1)
	minScore := extraBar
	for g := 0; g < nGlobals && g < len(agg); g++ {
		if agg[g] < minScore {
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok || !gt.Mutable || !isIntValType(wasm.GlobalValueType(gt)) {
			continue
		}
		cs = append(cs, cand{g, agg[g]})
	}
	sort.SliceStable(cs, func(a, b int) bool { return cs[a].score > cs[b].score })
	if diagnosticsEnabled && debugModGlobals {
		fmt.Fprint(os.Stderr, "wago: module-global candidates:")
		for _, c := range cs {
			fmt.Fprintf(os.Stderr, " g%d=%d", c.g, c.score)
		}
		fmt.Fprintln(os.Stderr)
	}
	// K = number of module-wide registers to spend. auto (pinGlobalK<0) applies the
	// extraBar gate for the 2nd/3rd; WAGO_PIN_GLOBAL_K forces a fixed cap (0..3),
	// bypassing the gate — for A/B measuring the adaptive choice.
	limit := len(moduleGlobalRegs)
	if pinGlobalK >= 0 && pinGlobalK < limit {
		limit = pinGlobalK
	}
	var pins []moduleGlobalPin
	for k, c := range cs {
		if k >= limit {
			break
		}
		if pinGlobalK < 0 && k >= 1 && c.score < extraBar {
			break // auto: cs is score-descending, so no later candidate clears the bar
		}
		pins = append(pins, moduleGlobalPin{global: uint32(c.g), reg: moduleGlobalRegs[k]})
	}
	if diagnosticsEnabled && debugModGlobals {
		fmt.Fprintf(os.Stderr, "wago: module-pinned globals (K=%d):", len(pins))
		for _, p := range pins {
			fmt.Fprintf(os.Stderr, " g%d→%s", p.global, regName(p.reg))
		}
		fmt.Fprintln(os.Stderr)
	}
	return pins
}

// regExhausted is the internal sentinel raised when a lowering step blocks the
// whole register file after every spillable value has been homed.
type regExhausted struct{ class string }

func (e regExhausted) Error() string {
	return fmt.Sprintf("no %s register available after applying the transient register floor", e.class)
}

// Below this count, an optionally inlined call can erase the only relocation
// and ordinary append growth crosses too few size classes to repay a reserve.
const minPreallocatedCallRelocs = 8

// compileFunc emits the ordinary body and an optional guarded native-import
// variant. Its target-derived transient register floor prevents optional
// whole-function pins from forcing a register-pressure retry.
func compileFunc(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTable immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, gcFrameRoots *shared.GCFrameRootPlan, customInstructions map[uint32]railcore.CustomInstruction, stats *CodegenStats, inlineTargets inlineTargetTable, calleeHints []funcHints, policy CodegenPolicy, sc *scratch) (code []byte, relocs []callReloc, internalOff int, err error) {
	var compileStart time.Time
	if diagnosticsEnabled && stats != nil {
		stats.FunctionAttempts++
		compileStart = time.Now()
		defer func() { stats.CompileNanos += uint64(time.Since(compileStart)) }()
	}
	if gcFrameRoots != nil && gcFrameRoots.Candidate {
		gcFrameRoots.Exact = true
		gcFrameRoots.ResetSafepoints()
		gcFrameRoots.ResetCallsites()
		gcFrameRoots.FrameBytes = 0
		gcFrameRoots.AdapterReturnOffset = 0
	}
	sc.asm.ReserveBranch19 = false
	code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, inlineTargets, calleeHints, policy, sc)
	if errors.Is(err, errIndexedReuseTarget) {
		// An omitted X16 address computation turned out to be a branch target.
		// Recompile once without indexed-base reuse; keep it off for any
		// branch-range retry of this function as well.
		sc.noIndexedReuse = true
		defer func() { sc.noIndexedReuse = false }()
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, inlineTargets, calleeHints, policy, sc)
	}
	if errors.Is(err, errNativeBranchRange) {
		// Retry once with expansion slots. The ordinary pass keeps small
		// functions byte-for-byte unchanged; only failing functions pay for
		// the extra slots and second compilation.
		sc.asm.ReserveBranch19 = true
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, inlineTargets, calleeHints, policy, sc)
	}
	if err == nil && sc.fnState.nativeImportRouter > 0 {
		router := sc.fnState.nativeImportRouter
		if len(relocs) == 0 {
			fastScratch := newScratchWithStackCap(32)
			fastScratch.nativeImportFast = true
			fastScratch.classifier = sc.classifier
			fastScratch.moduleTypes = sc.moduleTypes
			var variantStats *CodegenStats
			if diagnosticsEnabled && stats != nil {
				variantStats = &CodegenStats{}
				stats.FunctionAttempts++
			}
			fastCode, fastRelocs, fastInternal, fastErr := compileFuncAttempt(m, gcTypeLayouts, funcIdx, false, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, nil, customInstructions, variantStats, true, inlineTargets, calleeHints, policy, fastScratch)
			if errors.Is(fastErr, errIndexedReuseTarget) {
				fastScratch.noIndexedReuse = true
				fastCode, fastRelocs, fastInternal, fastErr = compileFuncAttempt(m, gcTypeLayouts, funcIdx, false, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, nil, customInstructions, variantStats, true, inlineTargets, calleeHints, policy, fastScratch)
			}
			if fastErr == nil && len(fastRelocs) == 0 {
				oldLen := len(code)
				padding := alignmentPadding(oldLen, 4)
				combined := append(code, make([]byte, padding)...)
				combined = append(combined, fastCode...)
				combinedAsm := &a64.Asm{B: combined}
				if combinedAsm.PatchBranch19(router, oldLen+padding+fastInternal) {
					router = -1
					code = combined
					sc.asm.B = combined
					if diagnosticsEnabled && stats != nil {
						extra := len(combined) - oldLen
						stats.CodeBytes += extra
						stats.NativeSize.TotalBytes += extra
						stats.NativeSize.InternalFunctionBytes += extra
						stats.NativeSize.FrameAdjustmentBytes += variantStats.NativeSize.FrameAdjustmentBytes
						stats.NativeSize.DeadFrameReservationBytes += variantStats.NativeSize.DeadFrameReservationBytes
						stats.NativeSize.BranchFoldHoleBytes += variantStats.NativeSize.BranchFoldHoleBytes
						stats.NativeSize.StoreLoadNopBytes += variantStats.NativeSize.StoreLoadNopBytes
						stats.NativeSize.SharedTrapBodyBytes = 0
						stats.NativeSize.LiteralPoolBytes = 0
						stats.GCCodeBytes.Add(variantStats.GCCodeBytes)
						stats.GCCodeBytes.Total += padding
						stats.peep("native-import-guarded-variant")
					}
				}
			}
		}
		if router >= 0 {
			// The self-edge preserved the unresolved router during
			// finalization. Fill its displacement once, either to the fast
			// entry above or to the ordinary body immediately after it.
			asm := &a64.Asm{B: code}
			if !asm.PatchBranch19(router, router+4) {
				return nil, nil, 0, fmt.Errorf("native import router range")
			}
		}
	}

	if sc.stack.chunkCount() > 1 {
		sc.finishStackFunction()
	}
	if diagnosticsEnabled && stats != nil {
		sc.noteControlScratch()
	}
	return
}

// compilerPanicError reads diagnostic context only after an invariant failed.
// A nil state means setup failed before the current function replaced scratch.
func (f *fn) compilerPanicError(m *wasm.Module, funcIdx int, recovered any) *railcore.InternalCompilerError {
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

// finishCompileAttempt reads compiler state only after the current function has
// initialized it. Passing the unwind inputs directly avoids capturing mutable
// locals on every native function compile.
func (sc *scratch) finishCompileAttempt(m *wasm.Module, funcIdx int, err *error) {
	var state *fn
	if sc != nil && sc.attemptStage != attemptStarting {
		state = &sc.fnState
		sc.bodyReader = wasm.Reader{}
		if sc.attemptStage == attemptOwnsBuffers {
			sc.ctrl, sc.relocs = state.ctrl, state.relocs
		}
		if regallocCheckEnabled {
			state.checkEndLifetimes()
		}
	}
	if recovered := recover(); recovered != nil {
		if os.Getenv("WAGO_DEBUG_PANIC") == "1" {
			panic(recovered)
		}
		*err = state.compilerPanicError(m, funcIdx, recovered)
	}
}

func compileFuncAttempt(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTable immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, gcFrameRoots *shared.GCFrameRootPlan, customInstructions map[uint32]railcore.CustomInstruction, stats *CodegenStats, pinLocals bool, inlineTargets inlineTargetTable, calleeHints []funcHints, policy CodegenPolicy, sc *scratch) (code []byte, relocs []callReloc, internalOff int, err error) {
	defer sc.finishCompileAttempt(m, funcIdx, &err)
	if sc != nil {
		sc.attemptStage = attemptStarting
	}

	ft, ok := m.LocalFuncType(funcIdx)
	if !ok {
		return nil, nil, 0, fmt.Errorf("unknown function type")
	}
	c := &m.Code[funcIdx]
	// Module hint construction already validated and counted the parameters and
	// local runs. Reuse that result.
	nLocals := hints.nLocals

	sc.reset()
	sc.asm.DenseIdxDisp = hints.memOpCount() >= 8
	// The encoder accepts only a tiny straight-line window whose instructions
	// preserve the base, index, and X16. Branches and unknown words terminate the
	// proof, so check-elided code can use the same local reuse safely.
	sc.asm.ReuseIndexedBase = policy.EnabledOption(optIndexedBaseReuse) && !sc.noIndexedReuse
	// Repeated execution can repay the encoder's bitmask-matching work even
	// when whole-function native compaction is disabled.
	sc.asm.DisableLogicalMoveImmediate = !logicalMoveImmediateEnabled ||
		(!policy.CompactNative && !hints.flags.has(hintHasLoop))
	sc.asm.AllowSingleNegativeMove32 = policy.EnabledOption(optSingleNegativeMove32)
	sc.asm.DisableCompactMoveImmediate32 = !compactMoveImmediate32Enabled ||
		!policy.CompactNative
	sc.asm.Grow(asmCapForBody(len(c.BodyBytes)))
	globalIdx := m.ImportedFuncCount() + funcIdx
	f := &sc.fnState
	localType, localSlot, locals, globalReg := f.localType, f.localSlot, f.locals, f.globalReg
	mt0, _ := m.MemoryType(0)
	boundedMemcopy := len(c.BodyBytes) <= 4096 && hints.memOpCount() <= 128
	// Initialize worker-owned state in place. A populated fn literal retains
	// a large Go stack temporary even though the destination already exists.
	*f = fn{}
	f.a, f.s, f.sc, f.m, f.ft = sc.asm, sc.stack, sc, m, ft
	f.gcTypeLayouts, f.classifier = gcTypeLayouts, sc.classifier
	f.traceFuncIdx, f.tracePCBase = uint32(globalIdx), c.LocalDeclBytes
	f.customInstructions = customInstructions
	f.nParams, f.nLocals = len(ft.Params), nLocals
	f.localType, f.localSlot, f.locals = localType, localSlot, locals
	f.globalReg = globalReg[:0]
	f.guardMode, f.boundsFacts = guardMode, boundsFacts
	f.conditionalBoundsSized = len(c.BodyBytes) >= 1024
	f.interruptible = interruptible
	f.hasLoop = hints.flags.has(hintHasLoop)
	f.loopMemory = hints.hasLoopMemory()
	f.gcStructHelpers, f.gcArrayHelpers, f.gcFrameRoots = gcStructHelpers, gcArrayHelpers, gcFrameRoots
	f.moduleEH = hints.flags.has(hintModuleEH)
	f.regMerge = policy.EnabledOption(optRegMerge)
	f.globalCellReg, f.memSizeReg, f.memLimitReg, f.trapCellReg = regNone, regNone, regNone, regNone
	f.immutableLocalTable, f.immutablePreparedTable, f.immutableTableType, f.immutableTableTyped = immutableTable.local, immutableTable.preparedLocal, immutableTable.typeKey, immutableTable.typed
	f.immutablePreparedTargets = immutableTable.preparedTargets
	f.monomorphicTarget = immutableTable.monomorphicTarget
	f.importBindings = importBindings
	f.stagedTailDescriptors = true
	f.stats, f.policy = stats, policy
	f.branchHints = m.BranchHintsForFunc(uint32(globalIdx))
	f.branchHintLocalDecl = c.LocalDeclBytes
	f.calleeHints = calleeHints
	f.threadedMemory0 = mt0.Shared
	f.localFactsEnabled = policy.EnabledOption(optValueFacts)
	f.loadDefinedLocals = loadDefinedLocalMaskForHints(hints)
	f.shiftedALUAddressLocals = reusedAddressLocalMaskForHints(hints)
	f.memcopyTail4 = buildfeatures.BulkMemoryOperations != 0 && policy.EnabledOption(optMemcopyTail4) && boundedMemcopy
	f.memcopyQPairs = buildfeatures.BulkMemoryOperations != 0 && policy.EnabledOption(optMemcopyQPairs) && boundedMemcopy
	f.floatLiteralPool = policy.EnabledOption(optFPLiteralPool) && len(c.BodyBytes) <= 16<<10
	sc.attemptStage = attemptHasFunction
	// Private facts require a source global reference; the existing sparse
	// inventory is complete even when global register pinning is disabled.
	if len(m.Code) == 1 && hints.globalCount != 0 {
		f.privateGlobalConsts, f.privateStableLocals = f.provePrivateConstants()
	}
	f.adapterBacklink = sc.moduleNeedsAdapterBacklink(calleeHints)
	if f.nParams >= 64 {
		f.localWritten = ^uint64(0)
	} else if f.nParams != 0 {
		f.localWritten = 1<<f.nParams - 1
	}
	// Relocations are transient until the module owner copies them into its flat
	// arena. Reuse one function buffer instead of allocating one backing per
	// caller; larger decoded call counts can still reserve the exact target-cost
	// threshold without retaining one buffer per function.
	f.relocs = sc.relocs[:0]
	sc.floatPool = sc.floatPool[:0]
	sc.floatPoolSites = sc.floatPoolSites[:0]
	callRelocSites := hints.callRelocSiteCount()
	if callRelocSites >= minPreallocatedCallRelocs && cap(f.relocs) < int(callRelocSites) {
		f.relocs = make([]callReloc, 0, callRelocSites)
	}
	sc.attemptStage = attemptOwnsBuffers
	if buildfeatures.ExceptionHandling != 0 && f.moduleEH {
		shape, err := ehFrameShape(sc, c.BodyBytes)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("function %d: %w", funcIdx, err)
		}
		f.ehTryCap, f.ehRootCap = shape.TryRecords, shape.RootRecords
	}
	f.storeForwardOK = policy.EnabledOption(optStoreForward) && len(c.BodyBytes) <= 256 && nLocals <= 8
	if f.storeForwardOK && !profileEnabled && !f.guardMode && m.ImportedMemCount() == 0 && len(m.Memories) == 1 {
		mem := m.Memories[0]
		f.sharedStoreForward = mem.Shared && !mem.Limits.Addr64 && mem.Limits.HasMax && mem.Limits.Min == mem.Limits.Max && os.Getenv("WAGO_ARM64_SHARED_STORE_FORWARD") != "0"
	}
	f.syncHostCalls = syncHostCalls
	// Both host-call lowering and loop-local pinning may need this same CFG
	// proof. Keep it function-local and compute it only if a consumer needs it.
	var hostSegmentsKnown, hostSegments bool
	boundedHostSegments := func() bool {
		if !hostSegmentsKnown {
			hostSegments = sc.hostSegmentProofs.Bounded(m, funcIdx, false)
			hostSegmentsKnown = true
		}
		return hostSegments
	}
	// This proof is consumed only by direct imported calls. A leaf or a body
	// touching memory cannot use it; reject those from the existing hints before
	// allocating a CFG for every small function in a large module.
	f.dynamicHostFast = f.opt(optDirectGoHostImport) && syncHostCalls && !f.moduleEH && hints.flags.has(hintHasCall) && !hints.flags.has(hintTouchesMemory) && m.ImportedFuncCount() != 0 && boundedHostSegments()
	for _, typ := range ft.Params {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	for _, typ := range ft.Results {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	for _, run := range c.Locals.Runs {
		if run.Type.Kind() != wasm.ValNum || mtOf(run.Type) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	f.syncHostSlots = syncHostSlots
	f.gcTypeSubtypingRefTest = gcTypeSubtypingRefTest
	if f.threadedMemory0 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) || !guardMode && len(m.Memories) > 0 {
		f.memSizeReg = X27 // explicit bounds: X27 = memBytes for the whole module
	}
	if cap(f.localType) < nLocals {
		f.localType = make([]machineType, nLocals)
	} else {
		f.localType = f.localType[:nLocals]
	}
	if cap(f.localSlot) < nLocals {
		f.localSlot = make([]uint32, nLocals)
	} else {
		f.localSlot = f.localSlot[:nLocals]
	}
	// Validation caps a function at 65,535 locals, so even an all-v128
	// local area fits exactly in uint32 slots. Construct the type and home
	// tables together, converting each declared-local run only once.
	i, slots := 0, 0
	for _, param := range ft.Params {
		typ := mtOf(param)
		f.localType[i], f.localSlot[i] = typ, uint32(slots)
		slots += typ.stackSlots()
		i++
	}
	for _, run := range c.Locals.Runs {
		typ := mtOf(run.Type)
		for k := uint32(0); k < run.Count; k++ {
			f.localType[i], f.localSlot[i] = typ, uint32(slots)
			slots += typ.stackSlots()
			i++
		}
	}
	f.nLocalSlots = slots
	// Guard mode relies on the protected linear-memory mapping instead of
	// explicit minimum-memory checks, so the local-address proof has no
	// consumer. Avoid a redundant full-body walk on the ordinary Darwin path.
	if !guardMode && hints.flags.has(hintTouchesMemory) {
		f.prepareLocalAddressBounds(c.BodyBytes)
	}
	// Integer pointer loops with calls keep canonical loaded addresses in their
	// producer registers. Floating-point functions retain the load rename policy;
	// unknown upper bits still require canonicalization.
	if f.hasLoop && f.loadDefinedLocals != 0 && hints.flags.has(hintHasCall) {
		integerLocals := true
		for _, typ := range f.localType {
			if typ != mtI32 && typ != mtI64 {
				integerLocals = false
				break
			}
		}
		if integerLocals {
			f.loadDefinedLocals = 0
		}
	}
	f.canonicalI32Params = canonicalI32ParamMask(hints, f.localType, f.nParams, f.opt(optValueFacts))
	hasCall := hints.flags.has(hintHasCall)
	localTailLeaf := buildfeatures.TailCall != 0 && hasCall && hints.hasTailTransfer() && f.onlyLocalTailTransfers(c.BodyBytes)
	if localTailLeaf {
		hasCall = false
		if hints.flags.has(hintCallsSelf | hintHasNonDirectCall) {
			f.hasLoop = true // removed self relocations must remain logically unbounded
		}
		f.stats.peep("tail-local-leaf")
	}
	touchesMemory := hints.flags.has(hintTouchesMemory)
	// A private prepared entry establishes X26 and preserves the full Go
	// callee-saved set, so small integer functions need not be leaves. Keep host
	// imports on the adapter unless the native-host candidate below is proven;
	// memory-touching functions, module-pinned globals and EH retain the adapter. A module-level memory alone is harmless when this function's
	// bounded scan proves that its body never reads, writes, or grows memory.
	// A native-host candidate has a register entry, but its runtime admission
	// still requires the module-wide work proof and a proven native import.
	directPrepared := policy.EnabledOption(optPreparedDirectEntry) && policy.EnabledOption(optRegABI) && (preparedDirectIntSig(ft) || preparedDirectFloatSupported && (preparedDirectFloatSig(ft) || preparedDirectMixedSig(ft))) && !touchesMemory && len(modGlobals) == 0 && !hints.flags.has(hintModuleEH) && len(c.BodyBytes) <= 96 && nLocals <= 8 &&
		((m.ImportedFuncCount() == 0 && (m.MemCount() == 0 || !hasCall)) ||
			policy.EnabledOption(optNativeLeafHost) && policy.EnabledOption(optPreparedBoundedEntry) && m.ImportedFuncCount() == 1 && sc.hostSegmentProofs.Bounded(m, funcIdx, true))
	// Auto-inlining: collect the callees this caller will splice (before the pin
	// setup below, which the plan can influence). A spliced memory-touching callee
	// runs its linear-memory ops in THIS caller's frame, so fold it into
	// touchesMemory — otherwise the guard-page pin exclusion (which drops X9/X10/X11
	// from the pool for a memory-touching call-making function) would be skipped for
	// a caller whose own body never touched memory.
	var inlinedCallees []*inlineTarget
	allCallsInlined := false
	if hasCall {
		proveAll := policy.EnabledOption(optInlineCallFree) && !hints.flags.has(hintHasNonDirectCall)
		inlinedCallees, allCallsInlined = planInlinedCallees(c, inlineTargets, proveAll)
	}
	// Expanded tuple leaves depend on a call-free private register frame. Retain
	// their calls if another source call or runtime helper remains in this caller.
	if !allCallsInlined {
		kept := inlinedCallees[:0]
		for _, callee := range inlinedCallees {
			if !callee.tupleControl {
				kept = append(kept, callee)
			}
		}
		inlinedCallees = kept
	}
	// Inlined helpers execute in the caller's register frame. Reuse the existing
	// callee hints before constructing any pin pool; the module's original hints
	// remain unchanged, and no retained inline-target state is needed.
	planningHints := *hints
	for _, callee := range inlinedCallees {
		planningHints.flags |= calleeHints[callee.globalIdx-m.ImportedFuncCount()].flags & (hintUsesBulkMem | hintHasLoop | hintHasControlFlow)
	}
	hints = &planningHints
	f.hasLoop = hints.flags.has(hintHasLoop)
	f.streamingReduction = f.opt(optStreamReduce) && hints.hasStreamingReduction()
	// Inlining direct Wasm calls cannot remove GC/table/atomic runtime helpers.
	if allCallsInlined {
		hasCall = false
		f.stats.peep("all-calls-inlined")
	}
	if !f.threadedMemory0 && commonBoundsLimitEnabled && hints.bounds4OpCount() >= 2 && f.memSizeReg != regNone && !hasCall && hints.flags.has(hintHasControlFlow) && len(modGlobals) == 0 &&
		mt0.Limits.Min != 0 && touchesMemory {
		f.memLimitReg, f.memLimitExtent = X25, 4
		f.reserved = f.reserved.add(f.memLimitReg)
		f.stats.peep("common-bounds-limit")
		f.stats.peepN("common-bounds-limit-candidate", int(hints.bounds4OpCount()))
	}
	if inlinePlanTouchesMemory(inlinedCallees) {
		touchesMemory = true
	}
	effectiveHints := *hints
	effectiveHints.flags.assign(hintHasCall, hasCall)
	// The module bit records the original body classification for callers. This
	// function may additionally become a leaf after all of its calls inline, so
	// classify its effective post-inline hints here as before.
	f.preserveCallerPins = preservesCallerPins(ft, nLocals, effectiveHints.funcHints)
	for _, target := range inlinedCallees {
		if target.tailLoop() {
			f.preserveCallerPins = false
			f.hasLoop = true
			break
		}
	}
	if f.preserveCallerPins {
		// Keep this leaf out of every register a direct caller may use for a
		// pinned local or merge value. Its parameters stay in X0..X7 below; all
		// temporary work uses the ordinary caller-clobbered allocation set.
		for _, r := range pinnedLocalRegs {
			f.reserved = f.reserved.add(r)
		}
		for _, r := range [...]Reg{X24, X25, X27} {
			f.reserved = f.reserved.add(r)
		}
		for _, r := range [...]Reg{X8, X9, X10, X11, mergeReg} {
			f.reserved = f.reserved.add(r)
		}
	}
	regABI := policy.EnabledOption(optRegABI) && (sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft)))
	// A proven scalar straight-line regional leaf does not use backend scratch X17 on
	// its successful path. Cache memBytes there so X27 can hold one more hot local
	// without adding a load at every check. Trap stubs may overwrite X17 only on
	// their terminal path. Calls, control, tables, and bulk helpers retain X27.
	if !f.threadedMemory0 && f.opt(optLeafScratchMemSize) && f.memSizeReg != regNone && regABI && !hasCall && !hints.flags.has(hintHasControlFlow) &&
		!hints.flags.has(hintUsesBulkMem) && len(inlinedCallees) == 0 && len(m.Tables) == 0 &&
		intervalRegionHintStorageEligible(f.opt(optIntervalRegionPins), len(c.BodyBytes), nLocals, f.moduleEH) && f.leafScratchMemorySafe(c.BodyBytes) {
		f.memSizeReg = X17
		f.stats.peep("interval-region-scratch-memsize")
	}
	// Only wrapper-ABI code reads frResultsOff. Register-ABI adapters preserve X3
	// below the internal frame, while direct internal and tail paths return in
	// registers. EH and GC frame plans retain the established fixed layout until
	// their independently generated offset tables become header-relative.
	f.compactFrameHeader = regABI && !f.moduleEH
	if f.compactFrameHeader && !f.prepareCompactGCFrameHeader(gcFrameRoots) {
		f.compactFrameHeader = false
	}
	if f.compactFrameHeader {
		f.stats.peep("frame-header-elide")
	}
	// The original body scan already saw effects and loops that the scalar
	// tape cannot represent. There is no need to decode those bodies again.
	if !hints.flags.has(hintHasCall | hintHasLoop | hintTouchesMemory | hintHasFloatConst | hintUsesBulkMem | hintMutatesTable) {
		f.scalarSummary = f.admitScalar(c)
	}
	if f.scalarSummary.Eligible {
		pinLocals = false
	} else {
		sc.ensureTargetStack()
	}
	gpPool := gpPinPoolWithPolicy(sc.gpPinPool[:0], regABI, f.nParams, !hasCall, policy)
	if f.memLimitReg != regNone {
		gpPool = withoutReg(gpPool, f.memLimitReg)
	}
	if f.moduleEH {
		// X22 carries the active handler across every local call in an
		// exception-enabled module. Cross-instance call paths save it explicitly.
		gpPool = withoutReg(gpPool, ehReg)
		f.reserved = f.reserved.add(ehReg)
	}
	if policy.EnabledOption(optLeafScratchPins) && !hasCall {
		// Keep the conservative loop exclusion and reserve X12-X14 for memory,
		// table and segment helpers (including inlined helpers). Scalar leaves
		// retain all three extra candidates.
		if !hints.flags.has(hintHasLoop | hintUsesBulkMem) {
			gpPool = append(gpPool, X12, X13)
		}
		if !hints.flags.has(hintUsesBulkMem) && len(m.Tables) == 0 {
			gpPool = append(gpPool, X14)
		}
	}
	if policy.EnabledOption(optEntryArgPins) && regABI && !hasCall {
		gpPool = append(gpPool, X2, X3, X4, X5, X6, X7)
	}
	// The inline bulk-memory helpers use X9/X10/X11 as fixed dst/src/count
	// registers after canonicalizing the operand stack. They do not participate in
	// the general allocator, so assigning a local to one of those registers would
	// let bulk memory/table helpers silently overwrite live local state (fannkuch's dynamic
	// memory.copy turned its permutation loop into an infinite loop). The pre-scan
	// records this lowering class; reserve only the colliding helper registers
	// and retain the rest of the call-free pin pool.
	if hints.flags.has(hintUsesBulkMem) {
		gpPool = withoutReg(withoutReg(withoutReg(gpPool, X9), X10), X11)
	}
	// A call-free function can execute loop-nested scalar result joins far more
	// often than it enters or exits. Keep the canonical merge register available
	// in that class instead of spending it on one additional whole-function
	// local; this removes a spill/reload pair from each single-result join edge.
	if f.opt(optWeightedScalarMerge) && f.regMerge && !hasCall && hints.hasHotScalarMerge() {
		gpPool = withoutReg(gpPool, mergeReg)
		f.stats.peep("weighted-reg-merge")
	}
	// Memory-touching call-makers with imports or tables retain only the native
	// callee-saved pin block. Host/cross-instance/indirect setup has a wider
	// caller-clobbered surface, but X19-X25 survive those boundaries and the
	// STACK_REG model still publishes dirty values before calls. Keeping this
	// narrow block also lets hot loops remain resident when a cold import follows
	// them, matching the safe AMD64 treatment of its callee-saved pin set.
	loopLocalPinSites := uint16(0)
	safeColdLocalCalls := f.opt(optColdCallLocalPins) && !hints.flags.has(hintHasNonDirectCall|hintCallsImport) &&
		(!hints.flags.has(hintHasLoopCall) || localLoopPinsEnabled)
	safeLoopLocalCalls := safeColdLocalCalls && hints.flags.has(hintHasLoopCall)
	safeMemoryCallPins := ((hints.flags.has(hintCallsSelf) && m.ImportedFuncCount() == 0) || safeColdLocalCalls) && len(m.Tables) == 0
	if safeLoopLocalCalls && safeMemoryCallPins && !(hints.flags.has(hintCallsSelf) && m.ImportedFuncCount() == 0) {
		loopLocalPinSites = hints.callRelocSiteCount()
	}
	// An ordinary direct same-instance call publishes dirty locals before argument
	// staging; a pin-preserving leaf reserves X8 above. X8 is therefore available
	// as one more STACK_REG-managed local between proven local calls. Keep it out
	// of modules with imports and the ordinary call-making pool: imports, indirect
	// calls, tables and unproven sites have wider fixed-register surfaces. The
	// assignment gate below charges every known boundary before using it.
	if loopLocalPinSites != 0 && m.ImportedFuncCount() == 0 && f.opt(optX8Pin) && !f.reserved.has(X8) {
		gpPool = append(gpPool, X8)
	}
	if touchesMemory && hasCall && !safeMemoryCallPins {
		gpPool = callSafePinPool(gpPool)
	}
	if f.memSizeReg != regNone {
		gpPool = withoutReg(gpPool, f.memSizeReg) // X27 is the module-wide memBytes cache
		f.reserved = f.reserved.add(f.memSizeReg)
	} else if guardMode && hasCall && touchesMemory {
		// Don't pin locals to the call-scratch registers X9/X10/X11 in a
		// memory-touching, call-making function under guard-page bounds. Guard mode
		// elides the inline bounds-check code, which shifts the register liveness
		// around a call's argument staging + linMem/trap setup; a pinned local in a
		// call-scratch register is meant to be spill-managed by the STACK_REG model,
		// but in that guard-page window the staging runs out of free scratch and
		// silently corrupts the pinned value (the #144/sqlite-tokenizer register-
		// pressure class — the same one that motivated excluding the wrapper-arg
		// registers). Explicit bounds keep the check code that preserves these
		// registers here, so this is guard-page-specific. Pinning is a pure speed
		// optimization, so excluding these registers only for this class is always
		// correct. Excluding X27 instead is NOT a fix: it pushes a pin onto
		// X9/X10/X11 for other modules and reintroduces the bug.
		gpPool = withoutReg(withoutReg(withoutReg(gpPool, X9), X10), X11)
	}
	// Cache immutable instance dispatch metadata in an otherwise
	// unused callee-saved register. Admit only import-only scalar call graphs.
	fixedShared := !guardMode && len(m.Memories) == 1 && mt0.Shared && !mt0.Limits.Addr64 && mt0.Limits.HasMax && mt0.Limits.Min == mt0.Limits.Max
	nativeLeaf := f.opt(optNativeLeafHost)
	fixedSharedGo := false
	if fixedShared && m.ImportedFuncCount() == 1 && f.opt(optDirectGoHostImport) && os.Getenv("WAGO_ARM64_FIXED_SHARED_GOCALL") != "0" {
		if sig, ok := m.ImportFuncType(0); ok {
			fixedSharedGo = len(sig.Params) == 1 && sig.Params[0] == wasm.I32 && len(sig.Results) == 1 && sig.Results[0] == wasm.I32
		}
	}
	if (nativeLeaf || fixedSharedGo) && syncHostCalls && hints.flags.has(hintCallsImport) && hints.flags.has(hintHasLoopCall) && !hints.flags.has(hintHasNonDirectCall|hintModuleEH) && len(modGlobals) == 0 && m.GlobalCount() == 0 && len(customInstructions) == 0 && len(gcTypeLayouts) == 0 && len(inlinedCallees) == 0 {
		proof := boundedHostSegments()
		if !proof && fixedShared {
			proof, _ = shared.BoundedFixedSharedHostSegments(c.BodyBytes, uint32(m.ImportedFuncCount()), 0)
		}
		used := 0
		for _, score := range hints.localScore {
			if score > 0 {
				used++
			}
		}
		remainingPins := 0
		for _, reg := range gpPool {
			if reg >= X19 && reg <= X24 {
				remainingPins++
			}
		}
		dynamic := false
		for _, binding := range importBindings {
			if binding.Dynamic {
				dynamic = true
				break
			}
		}
		if proof && dynamic && used <= remainingPins && !f.reserved.has(X25) {
			f.cacheImportDispatch = true
			f.sharedNativePins = f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_NATIVE_PINS") != "0"
			gpPool = withoutReg(gpPool, X25)
			f.reserved = f.reserved.add(X25)
			f.stats.peep("import-dispatch-cache")
			if nativeLeaf && used < remainingPins && !f.reserved.has(X24) && (len(m.Memories) == 0 || f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_IMPORT_VARIANT") != "0") && regABI && os.Getenv("WAGO_ARM64_NATIVE_IMPORT_VARIANT") != "0" && os.Getenv("WAGO_ARM64_NATIVE_IMPORT_TARGET_CACHE") != "0" && nativeI32ImportAliases(m) && f.nativeImportVariantEligible(c.BodyBytes) {
				f.cacheNativeImportTarget = true
				gpPool = withoutReg(gpPool, X24)
				f.reserved = f.reserved.add(X24)
				f.stats.peep("native-import-target-cache")
			}
		}
	}
	for _, mg := range modGlobals {
		gpPool = withoutReg(gpPool, mg.reg) // module-pinned global registers
		f.reserved = f.reserved.add(mg.reg)
	}
	// Leave enough unreserved registers for the widest ordinary lowering step:
	// three protected inputs/temporaries plus one result. This is a target-derived
	// bound over the allocatable file after module roles are removed, not a
	// workload heuristic. The allocator may still use these registers normally;
	// whole-function pins alone cannot consume them.
	maxPins := gpPinLimit(f.reserved)
	if len(gpPool) > maxPins {
		gpPool = gpPool[:maxPins]
	}
	// Wide local tables begin canonical so their many borrowed values cannot consume
	// the target-derived transient floor. There is no failed-attempt retry.
	if !pinLocals {
		gpPool = nil
	} else if nLocals > 64 {
		if !hasCall && hints.flags.has(hintIntervalRegionStorage) && len(hints.localScore) == nLocals && f.opt(optWideReusePins) {
			if len(gpPool) > 4 {
				gpPool = gpPool[:4]
			}
		} else {
			gpPool = nil
		}
	}
	// Hot mutable-int globals share the GP pin pool with locals, holding their VALUE
	// in the register (WARP's model). In call-free functions any loop-accessed global
	// qualifies; in call-making functions only globals accessed inside a CALL-FREE
	// loop do — the spill/reload keeping the cell coherent then lands on the sparse
	// out-of-loop calls, not per iteration. Non-eligible globals use the per-run
	// cell-pointer cache (globalCellPtr).
	var globalHints []shared.GlobalHint
	// A small scalar wrapper is bounded even when its signature exceeds the
	// register ABI. The ordinary adapter only copies a capped number of slots;
	// the finalizer checks the body-work proof before publishing this bit.
	sc.directPreparedBounded = !regABI && f.opt(optPreparedBoundedEntry) && sigIsIntOnly(ft) &&
		len(ft.Params) <= 128 && len(ft.Results) <= 128 && nLocals <= 128 &&
		len(c.BodyBytes) != 0 && len(c.BodyBytes) <= maxBoundedPreparedBodyBytes && !f.hasLoop &&
		!hints.flags.has(hintHasCall|hintUsesBulkMem|hintMutatesTable) &&
		!touchesMemory && len(modGlobals) == 0 && !hints.flags.has(hintModuleEH) &&
		len(customInstructions) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil &&
		len(inlinedCallees) == 0
	if regABI {
		sc.directPrepared = directPrepared
		sc.directPreparedLight = directPrepared && f.preserveCallerPins && f.opt(optPreparedLightEntry)
		// Scheduler retention and register preservation are independent proofs.
		// This is the byte-backed, loop-free candidate set; module finalization
		// admits only acyclic bounded callees. Calls removed by inlining have no
		// relocation for the finalizer to charge, while bulk/table mutations may
		// lower to guest-counted native loops, so both classes fail closed here.
		// preserveCallerPins independently selects the smaller register-save thunk.
		sc.directPreparedBounded = directPrepared && len(c.BodyBytes) != 0 && !f.hasLoop &&
			!hints.flags.has(hintUsesBulkMem|hintMutatesTable) && len(inlinedCallees) == 0 &&
			len(customInstructions) == 0 && f.opt(optPreparedBoundedEntry)
		globalHints = hints.sparseGlobals
	}
	f.installModuleGlobals(modGlobals)
	f.noteResidencyEvents(hints)
	callRegions := hasCall && f.opt(optIntervalCallRegions) && !f.interruptible && !f.threadedMemory0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil &&
		!hints.flags.has(hintModuleSIMD|hintModuleEH|hintMutatesTable) && len(m.Tables) == 0 && len(customInstructions) == 0
	intervalRegion := !localTailLeaf && pinLocals && regABI && (!hasCall || callRegions) && (!hints.flags.has(hintHasControlFlow) || intervalControlsEnabled && !hints.flags.has(hintModuleSIMD) && len(m.Tables) == 0 && len(customInstructions) == 0) &&
		(!hints.flags.has(hintUsesBulkMem|hintMutatesTable) || callRegions) && len(inlinedCallees) == 0 && f.prepareIntervalRegion(c.BodyBytes, hints)
	if intervalRegion && callRegions {
		f.stats.peep("interval-call-regions")
	}
	if intervalRegion {
		if !f.intervalControl {
			gpPool = nil // straight-line regional assignments supersede whole-function GP pins
		}
		if f.intervalControl {
			f.regMerge = false
		}
	}
	if intervalRegion && loopLocalPinSites != 0 {
		// The bounded interval allocator already leases locals around call regions.
		// Do not consume its transient registers with a second, whole-function
		// extension of the pin pool.
		gpPool = callSafePinPool(gpPool)
		loopLocalPinSites = 0
		f.stats.peep("interval-loop-pins-deferred")
	}
	f.assignPinnedLocals(hints.localScore, globalHints, gpPool, hasCall, pinLocals, loopLocalPinSites)
	if f.intervalControl {
		f.intervalRegLimit = f.currentIntervalRegLimit()
	}
	if f.opt(optLoopTrapCell) && f.loopInterruptible() && f.hasLoop && !hasCall && !f.preserveCallerPins {
		// Prefer X27 when explicit bounds do not own it. Otherwise spend only an
		// extended local-pin register that residency left unused; the poll cache
		// must never evict a hot local merely to save one metadata load.
		if candidate := selectLoopTrapCellReg(f.memSizeReg, f.reserved, f.pinnedLocalMask); candidate != regNone {
			f.trapCellReg = candidate
			f.reserved = f.reserved.add(candidate)
			f.stats.peep("loop-trap-cell")
		}
	}
	for i := range f.locals {
		if r := f.locals[i].reg; r >= X2 && r <= X7 {
			f.stats.peep("entry-arg-local-pin")
		}
	}
	// A call-free register-ABI leaf can keep its integer parameters in the
	// incoming argument registers.  Unlike the normal X19..X23 local pins, those
	// registers are caller-clobbered, so this leaves the caller's pinned locals
	// intact across a hot direct call.  It also removes the otherwise redundant
	// internal-entry arg-to-local moves.  This is deliberately leaf-only: a
	// callee that itself makes a call must retain the normal callee-saved local
	// model for its own call boundaries.
	if f.preserveCallerPins && !f.scalarSummary.Eligible {
		f.pinLeafRegABIIntParams()
	}
	if f.pinnedLocalMask.has(mergeReg) {
		f.regMerge = false // X15 now holds a pinned local/global, so it can't be the merge register
	}
	// STACK_REG (lazy pinned-local spill) for every call-making function,
	// including memory-touching ones: dirty-only stores before a call, lazy reload
	// on the next read (WARP's model). #68 disabled this for memory functions as a
	// workaround; the actual root cause was the opElse merge edge skipping
	// reconcileLocals (fixed in control.go, TestExecIfElseLocalMerge).
	f.makesCalls = hasCall
	f.scopedConstHints.flags = hints.flags
	if f.opt(optScopedLoopIntConst) && hasCall && hints.loopIntConstCount != 0 {
		f.scopedConstHints = scopedConstHintsFrom(hints)
	}
	f.usesCalls = hasCall && policy.EnabledOption(optStackReg)
	// A call-free leaf extends the deepest checked stack by exactly one frame; the
	// fence's 256 KiB margin (runtime stackFenceMargin) absorbs that when the frame
	// is provably small. frameSize isn't known until after the body, so bound it:
	// spill slots never exceed the body's operand pushes (< one per body byte).
	f.skipFence = shouldSkipStackFence(hasCall, f.nLocalSlots, len(c.BodyBytes))
	// The return-in-register hint helps compute/call-heavy code (recursion,
	// dispatch) but adds register pressure in the deep, memory-bound call graphs
	// (json-as's TLSF/GC) where it measured as a small regression. Gate it on
	// !touchesMemory so it only fires where it's a win.
	f.singleRegResult = regABI && !touchesMemory && len(ft.Results) == 1
	f.directPairResult = regABI && !policy.CompactNative && !touchesMemory && hints.globalCount == 0 && f.directIntegerPairCandidate(c)
	if f.singleRegResult {
		rt := mtOf(ft.Results[0])
		f.resultFloat = rt.isFloat()
		f.resultF64 = rt == mtF64
	}
	f.lazyZero = !localTailLeaf && hints.flags.has(hintCallsSelf) && touchesMemory && len(c.BodyBytes) <= 192 && nLocals-len(ft.Params) <= 8

	// Auto-inlining: reserve each spliced callee's locals past f.nLocals (after all
	// nLocals-dependent setup above, so zeroDeclaredLocals/skipFence/lazyZero see the
	// caller's own locals only). Extends the frame's local arrays with private
	// scratch, optionally pinned for bounded pairs; each splice binds/zeroes it.
	f.reserveInlineLocals(inlinedCallees, inlineTargets)
	for _, target := range inlinedCallees {
		if target.tailLoop() {
			f.noteTailInlineDivConstants(c.BodyBytes)
			break
		}
	}
	// Reject an already-oversized locals/header frame before emitting any
	// SP-relative homes whose architecture encoding has a smaller displacement.
	// Operand spills can only grow this frame and remain checked after lowering.
	if err := f.validateFrameSize(f.frameSize()); err != nil {
		return nil, nil, 0, err
	}

	if regallocCheckEnabled {
		checkSourceBegin(f, hostAdapter || !regABI)
	}

	if regABI {
		internalOff, err := f.emitRegABI(c, hostAdapter, hints.localScore, hints.flags.has(hintHasFloatConst), hints)
		if err != nil {
			return nil, nil, 0, err
		}
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.FrameBytes = uint32(f.frameSize())
			if f.gcCallsiteIndex != f.gcFrameRoots.CallMaskCount() {
				f.gcFrameRoots.Exact = false
			}
		}
		if err := f.finalizePeepholes(internalOff); err != nil {
			return nil, nil, 0, err
		}
		f.finalizeNativeLoopConsts(internalOff)
		f.finalizeAffineBoundsLoops(internalOff)
		f.finalizeScalarLoopUnroll(internalOff)
		if err := f.emitFloatConstPool(); err != nil {
			return nil, nil, 0, err
		}
		if regallocCheckEnabled {
			checkSourceFinishEmission(f)
		}
		internalOff, err = f.finalizeNativeCode(internalOff)
		if err != nil {
			return nil, nil, 0, err
		}
		if regallocCheckEnabled {
			checkSourceVerify(f)
		}
		f.finalizeStats(len(f.a.B))
		return f.a.B, f.relocs, internalOff, nil
	}

	f.prologue(hints.localScore)
	f.preloadLoopIntConsts(hints)
	if buildfeatures.TailCall != 0 {
		f.preloadTailInlineDivConstants()
	}
	if hints.flags.has(hintHasFloatConst) {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (hints.hasVectorConstCandidates()) {
		f.preloadV128Consts(c.BodyBytes)
	}
	if err := f.runBody(c); err != nil {
		return nil, nil, 0, err
	}
	f.epilogue()
	if profileEnabled {
		f.collectProfileSources(0)
	}
	f.emitTrapStubs()
	f.emitPrivateZeroFillStubs()
	f.emitPhasePadding()
	if err := f.patchFrameAdjusts(); err != nil {
		return nil, nil, 0, err
	}
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.FrameBytes = uint32(f.frameSize())
		if f.gcCallsiteIndex != f.gcFrameRoots.CallMaskCount() {
			f.gcFrameRoots.Exact = false
		}
	}
	if err := f.finalizePeepholes(); err != nil {
		return nil, nil, 0, err
	}
	f.finalizeNativeLoopConsts()
	f.finalizeAffineBoundsLoops()
	f.finalizeScalarLoopUnroll()
	if err := f.emitFloatConstPool(); err != nil {
		return nil, nil, 0, err
	}
	if _, err := f.finalizeNativeCode(0); err != nil {
		return nil, nil, 0, err
	}
	f.finalizeStats(len(f.a.B))
	return f.a.B, f.relocs, 0, nil
}

// preservesCallerPins identifies the deliberately narrow internal-call ABI
// variant used for hot, simple leaves. Such a function has no declared locals,
// calls, memory access, or global access; its integer parameters can stay in the
// incoming argument registers while every caller-pinned register is reserved.
// Consequently it cannot observe or modify caller state outside X0..X7/X16/X17.
func preservesCallerPins(ft *wasm.CompType, nLocals int, h funcHints) bool {
	if !sigFitsRegABI(ft) || !sigIsIntOnly(ft) || nLocals != len(ft.Params) || h.flags.has(hintHasCall|hintTouchesMemory|hintUsesBulkMem) {
		return false
	}
	if h.globalCount != 0 {
		return false
	}
	return true
}

// callerPinPreservedReg matches the register reservation installed for a
// preservesCallerPins callee. Keep admission and regalloc checking on this one
// definition so a future ABI change cannot silently widen a cross-call lease.
func callerPinPreservedReg(reg Reg) bool {
	return reg >= X19 && reg <= X25 || reg == X27 || reg >= X8 && reg <= X11 || reg == mergeReg
}

// finalizeStats fills the per-function size counters from final compiler state
// (no-op when collection is off). Per-event counters are incremented at their
// emission sites during the body.
func (f *fn) finalizeStats(codeLen int) {
	s := f.stats
	if !diagnosticsEnabled || s == nil {
		return
	}
	s.CodeBytes = codeLen
	s.NativeSize.TotalBytes = codeLen
	s.NativeSize.InternalFunctionBytes = codeLen - s.NativeSize.HostAdapterBytes - s.NativeSize.AdapterToInternalPaddingBytes
	s.GCCodeBytes.Total = codeLen
	s.peepN("logical-move-immediate", f.a.LogicalMoveImmediates)
	s.peepN("compact-move-immediate32", f.a.CompactMoveImmediates32)
	s.peepN("single-negative-move32", f.a.SingleNegativeMoves32)
	s.peepN("indexed-base-reuse", f.a.IndexedBaseReuses)
	s.FrameBytes = f.frameSize()
	s.MaxSpillSlots = f.maxSpill
	s.MaxPendingNodes = int(f.s.maxPending)
}

// runBody opens the function control frame, lowers the body, and patches every
// return/br-to-function site to the current epilogue position.
func (f *fn) runBody(c *wasm.Func) error {
	f.innermostLoop = 0
	if f.scalarSummary.Eligible {
		f.ctrl = f.sc.ctrl[:0]
		return f.scalarBody()
	}

	sc := f.scratchState()
	resultTypes := lowerFunctionResultTypes(sc, f.ft.Results)
	if len(resultTypes) <= len(sc.functionResultTypeArena) {
		f.controlBaseTypeN = uint8(len(resultTypes))
	}
	f.ctrl = append(sc.ctrl[:0], ctrlFrame{kind: cfFunc, resultN: len(resultTypes), branchN: uint32(len(resultTypes)), types: resultTypes})
	if err := f.body(c.BodyBytes); err != nil {
		return err
	}
	f.patchReturnSites()
	return nil
}

func (f *fn) appendReturnSite(site int) {
	if site < 0 || site&3 != 0 || site/4 >= 1<<26-1 {
		f.setRepresentationLimit(functionRepresentationReturnSite)
		return
	}
	sc := f.scratchState()
	word := rdWord(f.a.B, site)
	wrWord(f.a.B, site, word&0xfc000000|sc.retSiteHead)
	sc.retSiteHead = uint32(site/4 + 1)
}

func (f *fn) patchReturnSites() {
	sc := f.scratchState()
	for head := sc.retSiteHead; head != 0; {
		site := int(head-1) * 4
		word := rdWord(f.a.B, site)
		head = word & 0x03ffffff
		wrWord(f.a.B, site, word&0xfc000000)
		f.patchBranch26(site, f.a.Len())
	}
}

// assignPinnedLocals dedicates registers to the hottest integer locals (by the
// hotness scores). Locals with a zero score (the DecodeModule BodyBytes path or
// unused) are ordered by index, so byte-backed bodies fall back to first-N
// pinning.
// gpPinPool returns the registers available to hold pinned integer locals, in
// priority order (hottest local gets the first). The base is X19-X25; these are
// callee-saved across the native entry boundary, module-global pins are removed
// before assignment, and call-making functions use the STACK_REG spill/lazy-load
// model when a Wasm callee may reuse them. Call-free functions may additionally
// use X8.
//
// The wrapper-arg registers (X0-X3) are deliberately NOT pinned. A call's
// linMem/trap/results setup clobbers them (they are not the reg-ABI internal-entry
// arg registers — intArgRegs is X0-X7, but pins never land there anyway), and in a
// register-heavy function that both touches memory (which reserves X27, pushing
// pins onto the extended pool) and makes multi-arg calls, having a pinned local
// live in a call-clobbered register on top of the arg-register pins over-subscribed
// the file: the call's arg-staging + setup ran out of free scratch and silently
// corrupted a pinned local's value. The observable repro is sqlite's tokenizer —
// every SQL keyword misreads as an identifier ("near \"SELECT\": syntax error").
// Restricting pins to the callee-saved block plus the STACK_REG-managed
// X9/X10/X11 removes the hazard. See TestSyncSQLiteQuery.
//
// X9/X10/X11 are still excluded in reg-ABI functions with >4 params (the internal
// entry's incoming args would collide with the prologue's arg→pinned moves). X15
// costs the block-merge register (the caller drops regMerge). X1/X0 always stay
// free for operand evaluation and the return register; callHost's scratch also
// lives in the caller-saved temporaries.
func gpPinPool(pool []Reg, regABI bool, nParams int, callFree bool) []Reg {
	return gpPinPoolWithPolicy(pool, regABI, nParams, callFree, currentCodegenPolicy())
}

func gpPinPoolWithPolicy(pool []Reg, regABI bool, nParams int, callFree bool, policy CodegenPolicy) []Reg {
	pool = append(pool, pinnedLocalRegs...) // X19-X23
	pool = append(pool, X24, X25)
	if callFree && policy.EnabledOption(optX8Pin) {
		pool = append(pool, X8)
		// X8 is neither an internal integer argument (X0-X7) nor a fixed-role
		// backend scratch.
	}
	if !regABI || nParams <= 4 {
		pool = append(pool, X9, X10, X11)
	}
	pool = append(pool, X15)
	if !callFree {
		pool = append(pool, X27)
	}
	return pool
}

func callSafePinPool(pool []Reg) []Reg {
	safe := pool[:0]
	for _, reg := range pool {
		if reg >= X19 && reg <= X25 {
			safe = append(safe, reg)
		}
	}
	return safe
}

const (
	localLoopPinCallCost     = uint32(14)
	localLoopLastPinCallCost = uint32(40)
	localLoopLastPinMinScore = uint32(200)
)

func localLoopPinThreshold(reg Reg, callSites uint16) uint32 {
	if callSites == 0 {
		return 0
	}
	if reg == X8 || reg == X27 {
		return max(uint32(callSites)*localLoopLastPinCallCost, localLoopLastPinMinScore)
	}
	return uint32(callSites) * localLoopPinCallCost
}

func localLoopPinProfitable(reg Reg, callSites uint16, score uint32) bool {
	return score > localLoopPinThreshold(reg, callSites)
}

// gpPinLimit leaves enough of the target's unreserved allocatable file for the
// widest ordinary lowering step: three protected inputs/temporaries plus one
// result. Whole-function pins are optional; transient lowering must not retry a
// function merely because module roles made the physical file smaller.
func gpPinLimit(reserved regMask) int {
	const minTransientGP = 4
	available := 0
	for _, r := range gpAlloc {
		if !reserved.has(r) {
			available++
		}
	}
	if available <= minTransientGP {
		return 0
	}
	return available - minTransientGP
}

func selectLoopTrapCellReg(memSize Reg, reserved, pinned regMask) Reg {
	for _, candidate := range [...]Reg{X27, X25, X24} {
		withCandidate := reserved.add(candidate)
		if candidate == memSize || reserved.has(candidate) || pinned.has(candidate) ||
			pinned.count() > gpPinLimit(withCandidate) {
			continue
		}
		return candidate
	}
	return regNone
}

// withoutReg returns pool with r removed (order preserved).
func withoutReg(pool []Reg, r Reg) []Reg {
	out := pool[:0]
	for _, p := range pool {
		if p != r {
			out = append(out, p)
		}
	}
	return out
}

func (f *fn) assignPinnedLocals(scores []uint32, globalHints []shared.GlobalHint, gpPool []Reg, hasCall, pinLocals bool, loopLocalPinSites uint16) {
	if cap(f.locals) < f.nLocals {
		f.locals = make([]localDef, f.nLocals)
	} else {
		f.locals = f.locals[:f.nLocals]
	}
	for i := range f.locals {
		facts := valueFacts(0)
		if f.localFactsEnabled && i >= f.nParams && f.localType[i] == mtI32 {
			facts = factUpper32Zero | factBoolean // declared locals start at zero
		}
		f.locals[i] = localDef{reg: regNone, facts: facts, state: lsReg}
	}
	// Module-pinned globals (installModuleGlobals) already occupy globalReg
	// entries; keep them and size for whichever view is larger.
	if len(f.globalReg) < f.m.GlobalCount() {
		f.initGlobalRegs(f.m.GlobalCount())
	}
	// The GP pin pool is shared by hot INT locals and hot globals, both holding their
	// VALUE in the register (WARP's model). A global is a candidate only when it is a
	// mutable int accessed inside a loop (score >= one loop level): WARP pins only int
	// globals as values, and the loop gate ensures the per-iteration memory traffic it
	// removes outweighs the one-time prologue load + epilogue write-back.
	var gpStorage [32]gpCand // no target can dedicate more than its physical register file
	if len(gpPool) > len(gpStorage) {
		panic("arm64: GP pin pool exceeds architectural register file")
	}
	gp := gpStorage[:len(gpPool)]
	gpCount := 0
	if len(gpPool) != 0 {
		if f.nLocals > 64 {
			for i := 0; i < f.nLocals && i < 256; i++ {
				if (f.localType[i] == mtI32 || f.localType[i] == mtI64) && i < len(f.wideReuseScore) && f.wideReuseScore[i] != 0 {
					gpCount = insertGPCandidate(gp, gpCount, gpCand{idx: uint32(i), score: f.wideReuseScore[i]})
				}
			}
		} else {
			for i := 0; i < f.nLocals; i++ {
				if f.localType[i] == mtI32 || f.localType[i] == mtI64 {
					gpCount = insertGPCandidate(gp, gpCount, gpCand{idx: uint32(i), score: localHotness(scores[i])})
				}
			}
		}
	}
	loopMin := uint32(loopWeight(1))
	// Wide-table reservations are limited to the analyzed locals.
	for _, gh := range globalHints {
		if f.nLocals > 64 {
			continue
		}
		g := int(gh.Index)
		if gh.Score < loopMin || f.isModuleGlobal(g) || hasCall && !gh.Eligible {
			continue
		}
		gt, ok := f.globalType(gh.Index)
		if !ok || !gt.Mutable || !isIntValType(wasm.GlobalValueType(gt)) {
			continue
		}
		gpCount = insertGPCandidate(gp, gpCount, gpCand{global: true, idx: uint32(g), score: gh.Score})
	}
	for k, c := range gp[:gpCount] {
		// The extended pool slots (beyond the X19-X23 base) only take locals that
		// are actually used (score > 0): pinning a cold local there costs prologue
		// and call-spill traffic for nothing. Zero-score candidates still fill the
		// base slots so byte-backed decoded bodies keep the first-N fallback.
		if (k >= len(pinnedLocalRegs) || f.nLocals > 64) && c.score == 0 {
			break
		}
		// Direct same-instance calls preserve the ordinary STACK_REG contract, but
		// each extra caller-saved pin adds publication/reload work at every call.
		// Admit X15 only when its loop-weighted traffic repays that boundary cost;
		// X8 and X27 have a higher threshold because they are opportunistic pins
		// that increase pressure around call setup. This uses the generic hint
		// scores and relocation count, rather than recognizing source shapes.
		if loopLocalPinSites != 0 {
			if (gpPool[k] == X8 || gpPool[k] == X15 || gpPool[k] == X27) && !localLoopPinProfitable(gpPool[k], loopLocalPinSites, c.score) {
				break
			}
		}
		// X27 is the last, opportunistic call-making pin. Spending it adds one
		// more entry home and call-boundary state transition, so require enough
		// loop-weighted traffic to repay that fixed cost. Twenty loop-level local
		// references (20*loopWeight(1)) separates dense kernels from marginal
		// residents without changing the established X19-X25/X15 assignments.
		if gpPool[k] == X27 && hasCall && c.score < 200 {
			break
		}
		if gpPool[k] == X27 {
			f.stats.peep("cold-call-x27-pin")
		}
		if gpPool[k] == X8 {
			f.stats.peep("direct-call-x8-pin")
		}
		idx := int(c.idx)
		if c.global {
			f.globalReg[idx] = gpPool[k]
			f.stats.addPinnedGlobalValue()
		} else {
			f.locals[idx].reg = gpPool[k]
			f.stats.addPinnedLocal()
			if f.nLocals > 64 {
				f.stats.peep("wide-reuse-local-pin")
				if diagnosticsEnabled && f.stats != nil {
					f.stats.peep(fmt.Sprintf("wide-reuse-local-%d", idx))
				}
			}
		}
		f.pinnedLocalMask = f.pinnedLocalMask.add(gpPool[k])
	}
	// Float and v128 locals share the V pin pool. Call boundaries home vector
	// locals at full width and recover them lazily after the call.
	pinV128 := buildfeatures.SIMD != 0 && f.opt(optV128Pins)
	hotV128Candidates := 0
	if pinLocals && f.nLocals <= 64 {
		for i := 0; i < f.nLocals; i++ {
			if pinV128 && f.localType[i] == mtV128 && localHotness(scores[i]) > 0 {
				hotV128Candidates++
			}
		}
	}
	fpPinLimit := len(pinnedFLocalRegs)
	deepV128Pins := false
	if !f.opt(optExtendedFPPins) && fpPinLimit > basePinnedFLocalRegs {
		fpPinLimit = basePinnedFLocalRegs
	} else if !hasCall && hotV128Candidates >= 24 {
		// Wide vector kernels have short expression trees but large named v128
		// state. Keeping that state resident is worth the smaller transient pool;
		// scalar-float kernels retain the measured 15-pin cap below.
		fpPinLimit = len(pinnedFLocalRegs)
		deepV128Pins = true
		f.stats.peep("deep-v128-local-pins")
	} else if !hasCall && fpPinLimit > callFreePinnedFLocalRegs {
		// Call-free numeric loops still need room for wide expression trees. Past
		// this point nbody loses more to transient-register pressure than it gains
		// from another local pin. Call-making raytrace has sparse call sites and a
		// much larger live-local set, so its existing STACK_REG path profitably uses
		// the full pool.
		fpPinLimit = callFreePinnedFLocalRegs
	} else if hasCall && fpPinLimit > 27 {
		fpPinLimit = 27
	}
	if !pinLocals || f.nLocals > 64 {
		// Keep very wide signatures canonical so optional V-register pins cannot
		// consume the transient register floor.
		fpPinLimit = 0
	}
	var fcStorage [32]uint16 // bounded by the 32-register architectural V file
	if fpPinLimit > len(fcStorage) {
		panic("arm64: FP pin limit exceeds architectural register file")
	}
	fc := fcStorage[:fpPinLimit]
	fcCount := 0
	if fpPinLimit != 0 {
		for i := 0; i < f.nLocals; i++ {
			if f.localType[i].isFloat() || (pinV128 && f.localType[i] == mtV128) {
				fcCount = insertLocalCandidate(fc, fcCount, uint16(i), scores)
			}
		}
	}
	usedFP := 0
	for k, local := range fc[:fcCount] {
		i := int(local)
		if deepV128Pins && localHotness(scores[i]) == 0 {
			break
		}
		f.locals[i].reg = pinnedFLocalRegs[k]
		f.locals[i].isFloat = true
		f.fpinnedLocalMask = f.fpinnedLocalMask.add(pinnedFLocalRegs[k])
		f.stats.addPinnedLocal()
		usedFP++
	}
	f.assignPinnedFloatGlobals(globalHints, hasCall, loopMin, usedFP, fpPinLimit)
}

// pinLeafRegABIIntParams maps integer parameters of a call-free register-ABI
// function onto X0..X7, their incoming locations at the internal entry.  The
// normal local allocator may already have selected a callee-saved pin for the
// parameter; release that pin before installing the argument register.
func (f *fn) pinLeafRegABIIntParams() {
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
		f.locals[i].reg = intArgRegs[gp]
		f.pinnedLocalMask = f.pinnedLocalMask.add(intArgRegs[gp])
		gp++
	}
}

// derivePinnedGlobals loads each pinned global's cell pointer into its dedicated
// register, once, in the prologue (linMemReg = linMem must already be set). A no-op when
// no globals are pinned. Every later access reads/writes through the register.
func (f *fn) globalIs64(g int) bool {
	gt, _ := f.globalType(uint32(g))
	return wasm.EqualValType(wasm.GlobalValueType(gt), wasm.I64)
}

const (
	globalRegDirty Reg = 1 << 7
	globalRegFloat Reg = 1 << 6
)

func globalRegIsFloat(state Reg) bool { return state != regNone && state&globalRegFloat != 0 }

func globalRegValue(state Reg) Reg {
	if state == regNone {
		return regNone
	}
	return state &^ (globalRegDirty | globalRegFloat)
}

func globalRegIsDirty(state Reg) bool {
	return state != regNone && state&globalRegDirty != 0
}

func (f *fn) initGlobalRegs(n int) {
	if cap(f.globalReg) < n {
		f.globalReg = make([]Reg, n)
	} else {
		f.globalReg = f.globalReg[:n]
	}
	for i := range f.globalReg {
		f.globalReg[i] = regNone
	}
}

// installModuleGlobals records the module-wide global→register pins on this
// function (every function in the module shares the same assignment).
func (f *fn) installModuleGlobals(pins []moduleGlobalPin) {
	if len(pins) == 0 {
		return
	}
	nG := f.m.GlobalCount()
	if len(f.globalReg) < nG {
		f.initGlobalRegs(nG)
	}
	f.moduleGlobals = pins
	for _, p := range pins {
		f.globalReg[p.global] = p.reg
	}
}

func (f *fn) isModuleGlobal(g int) bool {
	for _, p := range f.moduleGlobals {
		if int(p.global) == g {
			return true
		}
	}
	return false
}

// deriveModuleGlobals / storeModuleGlobals sync the module-pinned globals with
// their cells at wasm↔native boundaries (offset-0 prologues and epilogues, the
// adapter's Go exit, trap stubs) and before wrapper-ABI calls (whose callee's
// offset-0 prologue reloads). Register-ABI calls and returns carry nothing.
// scratch must be a register safe to clobber at the call site.
func (f *fn) deriveModuleGlobals() {
	for g, state := range f.globalReg {
		reg := globalRegValue(state)
		if reg == regNone || !f.isModuleGlobal(g) {
			continue
		}
		f.ld64(reg, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(reg, reg, int32(g*8))
		if f.globalIs64(g) {
			f.ld64(reg, reg, 0)
		} else {
			f.ld32(reg, reg, 0)
		}
	}
}

func (f *fn) storeModuleGlobals(scratch Reg) {
	f.storeGlobalPins(scratch, false)
}

// Trap exits also persist dirty function-local value pins using a fixed scratch.
func (f *fn) storeGlobalPins(scratch Reg, valuePins bool) {
	for g, state := range f.globalReg {
		reg := globalRegValue(state)
		if reg == regNone || (!f.isModuleGlobal(g) && (!valuePins || !globalRegIsDirty(state))) {
			continue
		}
		f.ld64(scratch, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(scratch, scratch, int32(g*8))
		f.storePinnedGlobalValue(g, state, scratch)
	}
}

// derivePinnedGlobals loads each value-pinned global's current value into its
// register from memory (base → &cell → value, reusing the register for the chain).
// Used in the prologue and to reload after a call (the callee may have changed the
// shared global). A no-op when no globals are pinned.
func (f *fn) derivePinnedGlobals() {
	f.derivePinnedGlobalsIn(^regMask(0))
}

// derivePinnedGlobalsIn reloads only globals assigned to registers in regs.
// Fixed-register sequences use it to restore their narrow scratch bank without
// touching unrelated value pins.
func (f *fn) derivePinnedGlobalsIn(regs regMask) {
	for g, state := range f.globalReg {
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) {
			continue
		}
		if globalRegIsFloat(state) {
			// Narrow masks describe GP clobbers, not the overlapping V-register bank.
			if regs != ^regMask(0) {
				continue
			}
			cell := f.allocReg(maskOf(X0))
			f.ld64(cell, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(cell, cell, int32(g*8))
			gt, _ := f.globalType(uint32(g))
			f.a.LdrF(reg, cell, 0, wasm.EqualValType(wasm.GlobalValueType(gt), wasm.F64))
			f.release(cell)
		} else {
			if !regs.has(reg) {
				continue
			}
			f.ld64(reg, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(reg, reg, int32(g*8))
			if f.globalIs64(g) {
				f.ld64(reg, reg, 0)
			} else {
				f.ld32(reg, reg, 0)
			}
		}
	}
}

// storePinnedGlobals writes value-pinned globals' registers back to their memory
// cells. dirtyOnly (epilogue) writes only the globals this function actually set;
// the call path (dirtyOnly=false) writes all of them before a call so the callee
// observes the current value. Avoids X0 (the int result register) for the
// cell-address scratch.
func (f *fn) storePinnedGlobals(dirtyOnly bool) {
	f.storePinnedGlobalsIn(^regMask(0), dirtyOnly)
}

// storePinnedGlobalsIn writes only globals assigned to registers in regs.
func (f *fn) storePinnedGlobalsIn(regs regMask, dirtyOnly bool) {
	for g, state := range f.globalReg {
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) || (globalRegIsFloat(state) && regs != ^regMask(0)) || (!globalRegIsFloat(state) && !regs.has(reg)) || (dirtyOnly && !globalRegIsDirty(state)) {
			continue
		}
		t := f.allocReg(maskOf(reg, X0))
		f.ld64(t, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(t, t, int32(g*8))
		f.storePinnedGlobalValue(g, state, t)
		f.release(t)
	}
}

// prologue: frameless body — pin linMem in linMemReg (moved from X1 per WARP's
// convention), save FP/LR in call-making functions, reserve the frame with one
// `SUB SP,SP,#frameSize`, stash the results ptr in the SP-relative header, load
// params into their register or slot, zero declared locals.
func (f *fn) prologue(localScores []uint32) {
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
	a.Movz64(X16, 0, 0)       // frame size lo 16 bits; patched after body
	a.Movk64(X16, 0, 1)       // frame size hi 16 bits
	a.SubSPReg(X16)           // SUB SP, SP, X16
	a.MovReg64(linMemReg, X1) // linMem → linMemReg (pinned for the whole function)
	if f.trapCellReg != regNone {
		f.ld64(f.trapCellReg, linMemReg, -int32(offTrapCellPtr))
	}
	f.st64(SP, frResultsOff, X3) // results ptr (trap cell ptr lives in basedata)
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

type pendingWrapperParamHome struct {
	argOff   int32
	localOff int32
	valid    bool
}

func (f *fn) queueWrapperParamHome(p pendingWrapperParamHome, argOff, localOff int32) pendingWrapperParamHome {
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

func (f *fn) flushWrapperParamHome(p pendingWrapperParamHome) {
	if p.valid {
		f.ld64(X16, X0, p.argOff)
		f.st64(SP, p.localOff, X16)
	}
}

// zeroDeclaredLocals initializes non-parameter locals. Most functions keep the
// old eager zeroing path; small call+memory functions use WARP-style lazy zero,
// where reads materialize zero on demand and control-flow reconciliation stores it
// to the frame before paths diverge when required.
func (f *fn) zeroDeclaredLocals(localScores []uint32) {
	if f.scalarSummary.Eligible {
		// ScalarState owns zero values and establishes homes only when needed.
		return
	}
	if buildfeatures.ExceptionHandling != 0 {
		f.zeroEHGCRootLanes()
	}
	if f.nLocals <= f.nParams {
		return
	}
	if !f.lazyZero {
		a := f.a
		pairZeros := f.opt(optEntryZeroPairs)
		entryInitElision := f.opt(optEntryInitElision) && (f.gcFrameRoots == nil || !f.gcFrameRoots.Candidate)
		pendingZero := int32(-1)
		// AArch64 has a zero register (XZR): store it directly, no scratch to clear.
		for i := f.nParams; i < f.nLocals; i++ {
			if entryInitElision && i < 64 && localScores[i]&localScoreEntryInitialized != 0 {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				f.stats.peep("entry-init-elide")
				continue
			}
			if pr, _, ok := f.pinReg(i); ok && f.localType[i] == mtV128 {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.NeonEor16b(pr, pr, pr) // zero the whole 128-bit pin register
			} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.MovImm64(pr, 0)
			} else if ok && isFloat {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.FmovFromGpr(pr, ZR, false) // fmov d,xzr → 0.0
			} else if f.localType[i] == mtV128 {
				if pairZeros {
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i))
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i)+8)
				} else {
					f.st64(SP, f.localOff(i), ZR)
					f.st64(SP, f.localOff(i)+8, ZR)
				}
			} else {
				if pairZeros {
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i))
				} else {
					f.st64(SP, f.localOff(i), ZR)
				}
			}
		}
		if pairZeros {
			f.flushDeclaredZeroSlot(pendingZero)
		}
		return
	}
	for i := f.nParams; i < f.nLocals; i++ {
		f.markDeclaredLocalZero(i)
	}
}

func (f *fn) queueDeclaredZeroSlot(pending, off int32) int32 {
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

func (f *fn) flushDeclaredZeroSlot(pending int32) int32 {
	if pending >= 0 {
		f.st64(SP, pending, ZR)
	}
	return -1
}

// emitStackFenceCheck traps (StackFence → "call stack exhausted") when SP has
// dropped below the fence stored at [linMem-72], turning unbounded recursion into
// a clean trap instead of a fault. A zero fence disables the check (SP > 0).
func (f *fn) emitStackFenceCheck(linMemReg, scratch Reg) {
	if !f.opt(optStackFence) || f.skipFence {
		return
	}
	f.ld64(scratch, linMemReg, -72)
	f.a.CmpSP64(scratch)            // CMP SP, scratch (SP-in-Rn extended-register form)
	f.trapIf(condB, trapStackFence) // SP below the fence → cold stub
}

// emitHostAdapter emits the wrapper-to-register ABI bridge and returns the BL
// site that will be patched to the internal entry after the function body.
func (f *fn) emitHostAdapter(np, rN int) int {
	a := f.a
	a.MovReg64(linMemReg, X1) // linMem → linMemReg: the module-wide invariant the internal entry inherits
	if f.memSizeReg != regNone {
		// Offset-0 entry (from Go, or an indirect call): establish the module-wide
		// memBytes cache before the internal entry runs (which relies on it).
		f.loadMemoryCache()
	}
	f.deriveModuleGlobals()   // offset-0 entry: cells → module-pinned registers
	a.StpPre(LR, X3, SP, -16) // save LR (BL clobbers it) + results ptr; keeps SP 16-aligned
	gp, fp := 0, 0
	x0ArgOff := int32(-1) // the arg targeting X0 aliases the serArgs base: load it LAST
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			a.FLoadDisp(fpArgRegs[fp], X0, int32(8*i), mt == mtF64)
			fp++
		} else {
			if intArgRegs[gp] == X0 {
				x0ArgOff = int32(8 * i)
			} else {
				f.ld64(intArgRegs[gp], X0, int32(8*i))
			}
			gp++
		}
	}
	if x0ArgOff >= 0 {
		f.ld64(X0, X0, x0ArgOff)
	}
	adapterCall := a.Bl()
	f.adapterReturnOff = adapterCall + 4
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.AdapterReturnOffset = uint32(adapterCall + 4)
	}
	if registerQuadResultsSupported && rN > 2 && !sigIsFloatOnly(f.ft) {
		// X3 may be result 3; restore the results pointer into X8 instead.
		a.LdpPost(LR, X8, SP, 16)
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FStoreDisp(X8, int32(i*8), Reg(fp), mtOf(typ) == mtF64)
				fp++
			} else {
				f.st64(X8, int32(i*8), []Reg{X0, X1, X2, X3, X4, X5, X6, X7}[gp])
				gp++
			}
		}
	} else {
		a.LdpPost(LR, X3, SP, 16) // restore LR + results ptr
	}
	f.storeModuleGlobals(X2) // Go exit: module-pinned registers → cells
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FStoreDisp(X3, int32(i*8), Reg(i), mtOf(typ) == mtF64)
		}
	}
	if rN == 1 {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FStoreDisp(X3, 0, 0, rt == mtF64)
		} else {
			f.st64(X3, 0, X0)
		}
	} else if rN == 2 {
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FStoreDisp(X3, 0, 0, mtOf(f.ft.Results[0]) == mtF64)
			f.st64(X3, 8, X0)
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			f.st64(X3, 0, X0)
			a.FStoreDisp(X3, 8, 0, mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FStoreDisp(X3, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else {
			f.st64(X3, 0, X0)
			f.st64(X3, 8, X1)
		}
	}
	a.Ret()
	f.adapterEndOff = a.Len()
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.HostAdapterBytes = a.Len()
	}
	return adapterCall
}

// emitRegABI emits a register-ABI function as [host adapter | internal entry].
// The adapter at offset 0 keeps the wrapper ABI working for exports/host calls;
// the internal entry takes args in GP/V registers and returns numeric results
// in independent GP/FP banks.
// Returns the internal entry's offset within the function's code.
func (f *fn) emitRegABI(c *wasm.Func, hostAdapter bool, localScores []uint32, hasFloatConst bool, intConstHints *funcHintView) (int, error) {
	a := f.a
	np, rN := f.nParams, len(f.ft.Results)

	// Host→internal adapter (offset 0): in X0=serArgs, X1=linMem, X2=trap,
	// X3=results; loads args into registers, calls the internal entry, stores the
	// register results.
	gp, fp := 0, 0
	var adapterCall int
	cachedAdapter := false
	if hostAdapter {
		if f.sc != nil {
			if template, returnOff, endOff, ok := f.sc.adapterTemplate.lookup(f.ft, f.memSizeReg); ok {
				a.B = append(a.B, template...)
				f.adapterReturnOff = returnOff
				f.adapterEndOff = endOff
				adapterCall = returnOff - 4
				cachedAdapter = true
				if f.gcFrameRoots != nil {
					f.gcFrameRoots.AdapterReturnOffset = uint32(returnOff)
				}
				if diagnosticsEnabled && f.stats != nil {
					f.stats.NativeSize.HostAdapterBytes = endOff
					f.stats.NativeSize.AdapterToInternalPaddingBytes = len(template) - endOff
				}
			}
		}
		if !cachedAdapter {
			adapterCall = f.emitHostAdapter(np, rN)
		}
	}

	// Internal entry (frameless): linMemReg (linMem) is inherited from the caller —
	// every wasm function keeps it pinned, and the adapter establishes it at the
	// Go boundary — and the trap cell pointer lives in basedata, so the entry
	// carries no environment setup at all (WARP's model). Args in GP/V regs.
	if hostAdapter && !cachedAdapter {
		beforeAlign := a.Len()
		if f.adapterBacklink {
			// A 4-byte backlink directly below the internal entry holds its
			// distance from this function's offset-0 adapter. An internal funcref
			// descriptor names only the internal entry; a wrapper-ABI caller
			// tail-enters such a target through the adapter (see
			// emitTailWrapperToAdapterJump). The adapter ends in RET, so the word
			// is never executed, and cached adapter templates carry it along.
			log2 := f.policy.InternalAlignLog2
			if log2 == 0 {
				log2 = 4
			}
			for range alignmentPadding(a.Len()+4, log2) / 4 {
				a.Nop()
			}
			a.B = binary.LittleEndian.AppendUint32(a.B, uint32(a.Len()+4))
		} else {
			f.alignCode(f.policy.InternalAlignLog2)
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.AdapterToInternalPaddingBytes = a.Len() - beforeAlign
		}
	}
	internalOff := a.Len()
	f.beginNativeImportVariant()
	recurrence, recurrenceEntry := f.additiveRecurrence(c), -1
	if recurrence.cutoff != 0 {
		recurrenceEntry = a.Branch()
		f.recordPCRelative(recurrenceEntry)
	}
	if f.makesCalls {
		a.StpPre(FP, LR, SP, -16) // save FP/LR frame record (BL clobbers LR)
		a.AddImm64(FP, SP, 0)     // MOV X29, SP
	}
	f.subRspAt = a.Len()
	a.Movz64(X16, 0, 0)
	a.Movk64(X16, 0, 1)
	a.SubSPReg(X16)
	// X16 (backend scratch) is the fence scratch: the reg-ABI args occupy X0-X7 at
	// entry, so an arg register cannot double as scratch here (amd64 used RSI, which
	// is not one of its arg registers).
	f.emitStackFenceCheck(linMemReg, X16)
	if f.trapCellReg != regNone {
		f.ld64(f.trapCellReg, linMemReg, -int32(offTrapCellPtr))
	}
	f.emitInterruptCheck(false)
	f.entryTrapEnd = a.Len()
	if f.cacheImportDispatch {
		f.ld64(X25, linMemReg, -int32(offImportDispatchPtr))
	}
	if f.cacheNativeImportTarget {
		f.ld64(X24, X25, coreruntime.ImportDispatchCodePtrOffset)
		f.a.AddImm64(X24, X24, coreruntime.NativeScalarLeafRegisterEntryOffset)
	}
	gp, fp = 0, 0
	moves := f.scratchState().tmpMoves[:0]
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			src := fpArgRegs[fp]
			if pr, isFloat, ok := f.pinReg(i); ok && isFloat {
				a.FMov(pr, src, mt == mtF64)
			} else {
				a.FStoreDisp(SP, f.localOff(i), src, mt == mtF64)
			}
			fp++
		} else if f.scalarSummary.Eligible {
			// Transfer the untouched incoming register to shared ownership. There
			// is no valid frame copy until the shared state explicitly stores one.
			if f.canonicalI32Local(i) {
				a.MovReg32(intArgRegs[gp], intArgRegs[gp])
				f.stats.peep("entry-i32-param-canonicalize")
			}
		} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
			if f.canonicalI32Local(i) {
				a.MovReg32(intArgRegs[gp], intArgRegs[gp])
				f.stats.peep("entry-i32-param-canonicalize")
			}
			if pr != intArgRegs[gp] {
				moves = append(moves, regMove{dst: pr, src: intArgRegs[gp]})
			}
		} else {
			if f.canonicalI32Local(i) {
				a.MovReg32(intArgRegs[gp], intArgRegs[gp])
				f.stats.peep("entry-i32-param-canonicalize")
			}
			f.st64(SP, f.localOff(i), intArgRegs[gp])
		}
		if !mt.isFloat() {
			gp++
		}
	}
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves, false)
		defer checkMoves()
	}
	swapChains := f.emitGPParallelMoves(moves)
	if regallocCheckEnabled {
		checkMoves()
	}
	f.stats.peepN("machine-swap-chain", swapChains)
	f.scratchState().tmpMoves = moves[:0]
	f.entryLocalsInit = a.Len()
	f.zeroDeclaredLocals(localScores)
	if hasFloatConst {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (intConstHints.hasVectorConstCandidates()) {
		f.preloadV128Consts(c.BodyBytes)
	}
	f.derivePinnedGlobals()
	f.preloadLoopIntConsts(intConstHints)
	if buildfeatures.TailCall != 0 {
		f.preloadTailInlineDivConstants()
	}
	if f.memSizeReg == X17 {
		// X17 is caller-clobbered backend scratch, so establish this leaf-local
		// cache after entry setup and immediately before the body that consumes it.
		f.ld64(X17, linMemReg, -bdCurBytes)
	}
	if f.memLimitReg != regNone {
		// The register-ABI internal entry can be reached directly from another Wasm
		// function, so derive the function-local adjusted limit here rather than in
		// the host adapter alone.
		f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
	}
	if err := f.runBody(c); err != nil {
		return 0, err
	}
	// Body results are canonical; terminal reloads may reuse cache registers.
	// Attempt cleanup owns observer restoration if return emission panics.
	var returnWrites regallocWriteMask
	if regallocCheckEnabled {
		returnWrites = f.checkTerminalWrites()
	}
	f.storePinnedGlobals(true) // write dirty value-pinned globals back to their cells (all returns land here)
	if rN == 1 && !f.singleRegResult {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FLoadDisp(0, SP, f.spillOff(0), rt == mtF64) // result -> V0
		} else {
			f.ld64(X0, SP, f.spillOff(0)) // result -> X0
		}
	} else if rN == 2 && !f.directPairResult {
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FLoadDisp(0, SP, f.spillOff(0), mtOf(f.ft.Results[0]) == mtF64)
			f.ld64(X0, SP, f.spillOff(1))
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			f.ld64(X0, SP, f.spillOff(0))
			a.FLoadDisp(0, SP, f.spillOff(1), mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FLoadDisp(Reg(i), SP, f.spillOff(i), mtOf(typ) == mtF64)
			}
		} else {
			f.ld64(X0, SP, f.spillOff(0))
			f.ld64(X1, SP, f.spillOff(1))
		}
	}
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FLoadDisp(Reg(i), SP, f.spillOff(i), mtOf(typ) == mtF64)
		}
	} else if registerQuadResultsSupported && rN > 2 {
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FLoadDisp(Reg(fp), SP, f.spillOff(i), mtOf(typ) == mtF64)
				fp++
			} else {
				f.ld64([]Reg{X0, X1, X2, X3, X4, X5, X6, X7}[gp], SP, f.spillOff(i))
				gp++
			}
		}
	}
	// singleRegResult: every exit already produced the result in X0/V0.
	// No trap-slot protocol on return: the runtime zeroes the trap cell before
	// entry, and a trap never returns through here (handler-jump).
	if f.memSizeReg == X17 {
		// Regional leaves can reuse X27. Restore the module bound for direct
		// callers, including when this leaf grew an alias of primary memory.
		f.ld64(X27, linMemReg, -bdCurBytes)
	}
	f.addRspAt = a.Len()
	a.Movz64(X16, 0, 0) // undo the frame; imm patched after body
	a.Movk64(X16, 0, 1)
	a.AddSPReg(X16)
	if f.makesCalls {
		a.LdpPost(FP, LR, SP, 16) // restore FP/LR
	}
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnWrites)
	}
	if profileEnabled {
		f.collectProfileSources(internalOff)
	}
	f.emitTrapStubs()
	f.emitPrivateZeroFillStubs()
	f.emitPhasePadding()

	f.elideRegisterOnlyFrame()
	if err := f.patchFrameAdjusts(); err != nil {
		return 0, err
	}
	if recurrenceEntry >= 0 {
		f.emitAdditiveRecurrence(recurrence, recurrenceEntry)
	}
	if hostAdapter {
		if !cachedAdapter {
			f.patchBranch26(adapterCall, internalOff)
			if f.sc != nil {
				f.sc.adapterTemplate.observe(f.ft, f.memSizeReg, f.a.B[:internalOff], f.adapterReturnOff, f.adapterEndOff)
			}
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterShapeHash = shared.AdapterShapeHash(f.a.B[:f.stats.NativeSize.HostAdapterBytes], adapterCall, 4)
			f.stats.NativeSize.HostAdapterTailBytes = f.stats.NativeSize.HostAdapterBytes - f.adapterReturnOff
			f.stats.NativeSize.HostAdapterTailShapeHash = shared.AdapterShapeHash(f.a.B[f.adapterReturnOff:f.stats.NativeSize.HostAdapterBytes], -1, 0)
		}
	}
	return internalOff, nil
}

func (f *fn) emitPhasePadding() {
	words := f.phasePadWords
	// Preserve downstream fetch alignment while avoiding a long run of NOPs
	// on the entry path. No control-flow target exists inside this padding.
	if words >= 8 && f.opt(optLayoutPaddingSkip) {
		branch := f.a.Branch()
		for range words - 1 {
			f.a.Nop()
		}
		f.patchBranch26(branch, f.a.Len())
	} else {
		for range words {
			f.a.Nop()
		}
	}
	f.phasePadWords = 0
	f.byteBoundsPhaseWords = 0
}

// epilogue: copy results from their canonical slots to the results buffer, restore
// FP/LR (call-making functions), and return. Every reaching path (fallthrough end,
// return, br to the function label) has already placed the results in slots
// [0, resultN).
func (f *fn) epilogue() {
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
	f.addRspAt = a.Len()
	a.Movz64(X16, 0, 0) // undo the frame; imm patched after body
	a.Movk64(X16, 0, 1)
	a.AddSPReg(X16)
	if f.makesCalls {
		a.LdpPost(FP, LR, SP, 16) // restore FP/LR
	}
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnWrites)
	}
}

func abiValOff(ts []wasm.ValType, idx int) int32 {
	off := int32(0)
	for i := 0; i < idx; i++ {
		off += abiValSize(ts[i])
	}
	return off
}

func abiValSize(t wasm.ValType) int32 {
	if wasm.EqualValType(t, wasm.V128) {
		return 16
	}
	return 8
}

func mtOf(t wasm.ValType) machineType {
	switch {
	case wasm.EqualValType(t, wasm.I32):
		return mtI32
	case wasm.EqualValType(t, wasm.I64):
		return mtI64
	case wasm.EqualValType(t, wasm.F32):
		return mtF32
	case wasm.EqualValType(t, wasm.F64):
		return mtF64
	case wasm.EqualValType(t, wasm.V128):
		return mtV128
	case t.Kind() == wasm.ValRef:
		return mtI64
	}
	return mtNone
}

func countLocals(params []wasm.ValType, locals wasm.Locals) (int, error) {
	n := len(params)
	for _, run := range locals.Runs {
		n += int(run.Count)
	}
	return n, nil
}

// ehFrameShape sizes one function's exception records from its body. Modules
// built without body bytes keep the historical fixed reservation.
func ehFrameShape(sc *scratch, body []byte) (shared.EHFrameShape, error) {
	if len(body) == 0 {
		return shared.EHFrameShape{TryRecords: legacyEHTryRecords, RootRecords: legacyEHRootRecords}, nil
	}
	return shared.ScanEHFrameShape(&sc.classifier, body)
}

// zeroEHGCRootLanes clears the GC lanes of every exception root slot at entry.
// Those lanes are fixed collector roots at every safepoint of the frame, before
// any try_table has initialized its slot.
func (f *fn) zeroEHGCRootLanes() {
	if f.ehRootCap == 0 || f.gcFrameRoots == nil || !f.gcFrameRoots.HasFixedOffsets() {
		return
	}
	for root := 0; root < f.ehRootCap; root++ {
		for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
			f.st64(SP, f.ehRootOff(root)+8+int32(lane)*8, ZR)
		}
	}
}
