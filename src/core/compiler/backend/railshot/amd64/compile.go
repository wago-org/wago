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
	"errors"
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/encoder/amd64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// regMergeEnabled turns on WARP-style register reconciliation of single-int-result
// block/if merges instead of the
// flush-to-slot + reload. Default ON (fib_rec −13.7%, json-as serialize −1.5%, no
// regressions; validated against the spec suite + full corpus differential).
// WAGO_REG_MERGE=0 restores the slot path — kept as the reference oracle for A/B.
var regMergeEnabled = true

// Binding-time Go classification permits direct control-frame calls in bounded numeric functions.
var nativeLeafHostEnabled = true

var directGoImportEnabled = true

// Lend R11 to guarded call-making local pins. The second lease below can
// also use R10; call capture and spill contracts still apply.
// WAGO_AMD64_GUARD_CALL_PIN=0 restores the previous pin pool for comparison.
var guardCallPinEnabled = true

// A second lease for numeric guarded callers keeps the existing local homes
// first, then offers R10. GC, EH, and custom lowering retain their current
// scratch contracts. Set WAGO_AMD64_SECOND_CALL_PIN=0 for comparison.
var guardSecondCallPinEnabled = true

// Keep the guarded R9 local lease conservative around bulk memory, table
// mutation, and inlined callees with unpropagated scratch uses.
var guardThirdCallPinEnabled = true

func thirdCallPinEligible(flags funcHintFlags, inlineCallees int) bool {
	return inlineCallees == 0 && !flags.has(hintUsesBulkMem|hintMutatesTable)
}

// A small pin budget leaves transient capacity in loop functions with many
// locals. Keep the default on the native qualification platform.
var wideLocalPinsEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_NO_WIDE_LOCAL_PINS") != "1"

// Float transport keeps the existing path: direct FP edges regressed NanoSVG.
var directIntBranchMergeEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_NO_DIRECT_INT_BRANCH_MERGE") != "1"

const maxWideLocalPinsLocals = 256

// deadGCNewEnabled removes bounded GC constructor trees whose result is dropped.
// Struct and fixed-array trees disappear directly; dynamic/default/data/element
// arrays retain a nonallocating preflight helper so size, segment, and initializer
// traps remain ordered. WAGO_AMD64_NO_DEAD_GC_NEW=1 keeps every allocation helper
// for differential A/B testing.
var deadGCNewEnabled bool

// nativeGCStructAllocEnabled consumes collector-reserved handle runs and nursery
// chunks for admitted struct and array constructors. Rooted Go helpers remain the
// collection/refill path. Keep one differential kill switch for qualification.
var nativeGCStructAllocEnabled bool

// Keep array-register comparisons in one executable so Go code placement is
// identical on both sides. This switch changes compilation, not generated checks.
var nativeGCArrayScratchEnabled bool

// Struct allocation is hot enough to spend code bytes on a site-local fast
// path. The switch keeps shared-stub and inline measurements in one executable.
var nativeGCStructInlineEnabled bool

// Native struct allocation consumes canonical operand slots directly. Only a
// failed reservation prepares the synchronous Go-helper frame. The switch keeps
// the former eager marshaling path available for differential qualification.
var nativeGCStructDirectSlotsEnabled bool

// gcSharedStubsEnabled moves the common noncollecting compact-handle resolver
// into one module-owned leaf stub. The local call edge retains exact trap/source
// attribution. WAGO_AMD64_NO_GC_SHARED_STUBS=1 restores fully inline resolution
// for differential qualification and low-site-count crossover measurement.
var gcSharedStubsEnabled bool

// sharedAdaptersEnabled lets compact code replace byte-identical register-ABI
// host adapters with compact function-local target thunks plus one cold
// module copy. WAGO_AMD64_NO_SHARED_ADAPTERS=1 retains adapter-tail sharing.
var sharedAdaptersEnabled = true

// stackDeltaAdapterThunkEnabled pushes an internal-entry delta before jumping
// to the shared adapter. Its fixed prefix consumes that delta and restores the
// original host stack before running the existing adapter body.
// The kill switch restores the former LEA/JMP thunk byte for byte.
var stackDeltaAdapterThunkEnabled = true

// gcResolveReuseEnabled retains one resolved object address only across a
// compiler-proven straight-line, safepoint-free region. The compact local remains
// the root and stable identity. WAGO_AMD64_NO_GC_RESOLVE_REUSE=1 disables reuse.
var gcResolveReuseEnabled bool

// immutableLocalTableEnabled specializes call_indirect when the one-pass module
// scan proves table 0 is a private, never-mutated table of same-module functions
// (no home/tag fork, and a monomorphic table becomes a direct call). Default ON;
// WAGO_AMD64_NO_IMMUTABLE_TABLE=1 restores the general indirect path for A/B.
var immutableLocalTableEnabled = true

// immutableTableTypeEnabled removes call_indirect's dynamic type check only when
// the immutable table is uniformly typed. Default ON; WAGO_AMD64_NO_IMMUTABLE_TABLE_TYPE=1
// keeps the type check for A/B.
var immutableTableTypeEnabled = true

// linearStoreForwardEnabled keeps an owned full-width store value in a register
// across a very short window (local.get leaves + the exact matching load) so an
// immediately re-read linear-memory slot forwards the value instead of reloading
// it. Default ON; WAGO_AMD64_NOMEMFWD=1 disables it for A/B.
var linearStoreForwardEnabled = true

// unaryLocalSinkEnabled / teeLocalSinkEnabled extend in-place local-result
// sinking (`local.set $x (op (local.get $x) …)` computed straight into x's
// register, no pre-copy) beyond the plain binary-ALU case: unary/convert result
// producers, and the `local.tee` form. Default ON; WAGO_AMD64_NOUNARYSINK /
// WAGO_AMD64_NOTEESINK disable them for A/B. Mirrors arm64.
var (
	unaryLocalSinkEnabled = true
	teeLocalSinkEnabled   = true
)

// entryArgPinsEnabled lets a call-free reg-ABI leaf pin hot locals in the free
// incoming-arg registers (R9-R11 past the param count). Default ON;
// WAGO_AMD64_NO_ENTRY_ARG_PINS=1 disables it for A/B.
var entryArgPinsEnabled = true

// inlineCallFreeHintsEnabled lets a function whose every direct call is inlined be
// planned as call-free (aggressive pins, no STACK_REG spill model), since inline
// targets are call-free leaves. Default ON; WAGO_AMD64_NO_INLINE_CALLFREE=1
// disables it for A/B.
var inlineCallFreeHintsEnabled = true

// extendedFPPinsEnabled lets a function use the WARP-sized float-local pin pool
// beyond baseFPPins. Default ON; WAGO_AMD64_NO_EXTFPPINS=1 caps at baseFPPins.
var extendedFPPinsEnabled = true

// vexFloatMemEnabled folds a scalar float memory operand into a non-destructive
// AVX operation, avoiding the legacy source-to-scratch copy for borrowed locals.
// Default ON; WAGO_AMD64_NO_VEX_FLOAT_MEM=1 restores the two-operand sequence.
var vexFloatMemEnabled = true

// multiBoundsCertEnabled keeps independent straight-line bounds proofs for a
// small set of address sources. Default ON; WAGO_AMD64_SINGLE_BOUNDS_CERT=1
// restores the original one-entry certificate for A/B.
var multiBoundsCertEnabled = true

// v128LocalPinsEnabled keeps hot v128 locals in an XMM register for the whole
// function instead of reloading them from the frame slot on every SIMD op — the
// amd64 analog of arm64's v128 local pins. Confined to call-free functions: every
// XMM is caller-saved on System V, so a wasm->wasm call would clobber the pin.
// Default ON; WAGO_AMD64_NO_V128_PINS=1 restores the spill-per-op path for A/B.
var v128LocalPinsEnabled bool

// v128ConstCacheEnabled reserves an XMM register for each repeated v128.const
// value in a call-free function and materializes it once at entry, so a loop over
// a constant operand (the isa_simd reductions, bitselect masks, …) copies it from
// a register instead of rebuilding the 128-bit immediate every iteration. It also
// selects RIP-relative literals for implicit scalar-float sign/magnitude masks.
// The amd64 analog of arm64 preloadV128Consts. Default ON;
// WAGO_AMD64_NO_V128_CONST_CACHE=1 disables both uses for A/B.
var v128ConstCacheEnabled = true

// treeOrderEnabled lets commutative, non-trapping Valent trees choose which
// child is evaluated first from a bounded register-need estimate. It adds no
// per-node state: maxDeferDepth bounds the recursive inspection.
var treeOrderEnabled = true

// associativeTreeEnabled covers small, trap-free associative trees as one
// accumulator instead of materializing their internal binary nodes.
var associativeTreeEnabled = true

// Addition trees flatten only at higher estimated register pressure; zero
// retains balanced lowering for paired measurements.
var associativeAddTreeEnabled = true

// intervalRegionPinsEnabled reuses GP registers across integer local lifetimes
// in bounded, call-free straight-line functions. Unlike whole-function hot-local
// pins, the regional cache is pressure-spillable and returns a register at the
// local's final get. WAGO_AMD64_INTERVAL_REGIONS=0 keeps the old whole-function
// pin allocator as an A/B and correctness oracle.
var intervalRegionPinsEnabled = true

// Reconcile a small regional local cache at calls and control boundaries.
// WAGO_AMD64_INTERVAL_CONTROL=0 retains the previous whole-function pins.
var intervalControlEnabled = true

// Call-free regional functions reconcile dedicated pins to register homes.
var callFreeRegMergesEnabled = true

// intervalNextUseEnabled builds a compact per-local event tape for bounded
// straight-line regions, letting eviction choose the farthest next access and
// discard values killed by a later definition. RuntimeConfig optimization
// selection retains the former static-hotness victim policy as an oracle.
var intervalNextUseEnabled = true

// intervalScratchLeaseEnabled lets straight-line integer regions with at most
// one result borrow RDX when the hint scan proves that no div/rem instruction
// needs the architectural pair. Ordinary expression pressure can still evict
// the cache.
var intervalScratchLeaseEnabled = true

// intervalR8LeaseEnabled lends the last fixed-scratch GPR to regional integer
// locals only when module and function facts exclude every lowering with an
// implicit R8 role. WAGO_AMD64_NO_INTERVAL_R8_LEASE=1 keeps R8 reserved.
var intervalR8LeaseEnabled = true

var shiftOwnedDestinationEnabled = true

// countedLoopLatchEnabled folds exact non-interruptible top-tested countdown
// loops onto their decrement flags. WAGO_AMD64_NO_COUNTED_LOOP_LATCH=1 keeps
// the ordinary header-test backedge.
var countedLoopLatchEnabled = true

// linearSumLoopEnabled hoists one exact bounds proof and unrolls recognized
// scalar i64 memory reductions across four native accumulators. RuntimeConfig
// selection retains the ordinary counted-loop lowering as an oracle.
var linearSumLoopEnabled = true

// callFreeLoopColdExitEnabled defers pinned-local reconciliation from a loop's
// hot conditional fall-through to its taken exit when a complete scan proves
// the loop cannot call, grow memory, or enter a helper.
var callFreeLoopColdExitEnabled = true

// intervalI64WeightEnabled prices a packed full-width local reload above an i32
// reload when regional pressure chooses an eviction victim. The relative score
// changes only cache residency; canonical frame values remain authoritative.
// WAGO_AMD64_NO_INTERVAL_I64_WEIGHT=1 restores equal-width scoring for A/B.
var intervalI64WeightEnabled = true

// memory32AddrZExtElimEnabled avoids a redundant self-move when the storage
// form feeding a memory32 access already guarantees a zero upper half. Default
// ON; WAGO_AMD64_NO_ADDR_ZEXT_ELIM=1 disables it for A/B.
var memory32AddrZExtElimEnabled = true

// canonicalI32CarriersEnabled canonicalizes call-free i32 pinned-local ingress
// and consumes regional pins and spill slots in their canonical 32-bit form,
// avoiding repeated memory32 cleanup.
// Default ON; WAGO_AMD64_NO_CANONICAL_I32=1 disables it for A/B.
var canonicalI32CarriersEnabled = true

// valueFactsEnabled carries bounded upper-zero and boolean provenance on Valent
// nodes. WAGO_AMD64_NOPROVENANCE=1 retains the pre-facts path for A/B checks.
var valueFactsEnabled = true

// Captured address proofs are enabled by default; zero provides an A/B control.
var capturedBoundsEnabled = true

// bmi2RorxEnabled uses BMI2's non-destructive immediate rotate. It is off in
// the low-level backend default and selected by the public runtime only after
// host CPUID confirms BMI2.
var bmi2RorxEnabled bool

// smallFrameElideEnabled drops the frame entirely (frameSize 0, so `sub/add rsp`
// adjust nothing) for a register-homed call-free reg-ABI leaf whose frame slots
// are never touched. Default ON; WAGO_AMD64_NO_FRAME_ELIDE=1 disables it for A/B.
var smallFrameElideEnabled = true

// storeForward is the one-entry linear store→load forwarding window: a store's
// value register kept live for an immediately-following load of the same local
// address, offset, and full width.
type storeForward struct {
	valid  bool
	reg    Reg
	typ    machineType
	local  int
	offset uint32
	size   int
}

// mergeReg is the canonical register a single-int-result block's value is
// reconciled into at every edge (fall-through, br, br_if, br_table) so the merge
// needs no slot round trip. Register merges are disabled when RBP holds a
// pinned local/global.
const mergeReg = RBP

// mergeFReg is mergeReg's float counterpart: the canonical XMM a single-float-
// result block/if is reconciled into. XMM11 can also hold an extended float-local
// pin, so register merges are disabled while either merge register is pinned.
const mergeFReg Reg = 11

type functionRepresentationLimit uint8

const (
	functionRepresentationOK functionRepresentationLimit = iota
	functionRepresentationReturnSite
	functionRepresentationFrameEnd
	functionRepresentationCallReloc
)

// fn holds the per-function code-generation state — the port's equivalent of
// WARP's Compiler/backend working set. One is created per compiled function.
type fn struct {
	gcHelperUses      uint64
	atomicHelperUses  uint8
	byteReduceLoop    *byteReduceState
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

	// Bounded straight-line local intervals. A non-regNone intervalReg entry marks
	// an eligible local; locals[x].reg is populated only while its cached value is
	// live. Physical registers are selected and reclaimed dynamically.
	intervalReg       []Reg
	intervalLast      []uint32
	intervalScore     []uint32
	intervalEvents    []intervalLocalEvent
	intervalHead      []uint32
	intervalOwner     [16]int
	intervalRegLimit  int
	intervalActive    int
	intervalNext      bool
	intervalI64Weight bool
	intervalScratch   bool
	intervalR8        bool
	intervalRSI       bool
	intervalControl   bool
	moduleHasSIMD     bool
	localWritten      uint64 // conservative lexical write history for the first 64 locals
	loopLocalParams   loopLocalParamHomes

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

	// Inlining (Phase 2 of auto-inlining, WAGO_INLINE). inlineTargets maps a
	// callee's GLOBAL function index to its splice info; when a `call` targets one,
	// callOp splices the callee's straight-line body instead of emitting a call.
	// inlineBase maps a spliced callee's global index to the base local index its
	// params+locals occupy in this caller's frame (reserved past f.nLocals, so the
	// prologue's zeroDeclaredLocals never touches them). localBase is added to every
	// local index while a splice runs, remapping the callee's locals onto that base;
	// it is 0 outside a splice.
	inlineTargets           inlineTargetTable
	inlineTailLoopFrame     int
	inlineTailExpandBytes   uint16
	inlineTailCopyBytes     uint16
	inlineTailExpandDepth   uint8
	inlineTailSourceFrame   int
	inlineTailArgumentStart int
	inlineTailConstants     *inlineTailConstants
	inlineTailCompare       inlineTailCompare
	inlineTailRoot          uint32
	inlineTailPartner       uint32
	inlineBase              map[int]int
	localBase               int
	inlineDepth             int
	inlineForward           [4]uint32 // read-only pair parameters mapped to original caller locals
	inlineForwardN          uint32
	// inlineRetFrame is the f.ctrl index of the synthetic block frame standing in
	// for an inlined control-flow callee's function boundary: `return` inside the
	// callee branches to it (not the real function frame). 0 when not inside such a
	// splice (the synthetic frame is always at index >= 1, above ctrl[0]=cfFunc).
	inlineRetFrame int

	// importBindings selects imported-call lowering. Production compilation uses
	// Dynamic bindings so each call loads its wrapper target and contexts from the
	// per-instance dispatch table; immediate bindings remain for low-level tests.
	importBindings []ImportBinding

	// syncHostCalls is set when the module has any returning host import, so every
	// host call in the module uses the synchronous control frame (callHostSync)
	// rather than the async log — the two share offCustomCtx and must not both be
	// live. Computed once per module in compileFunc.
	syncHostCalls            bool
	dynamicHostFast          bool
	nativeImportTargetCached bool
	syncHostSlots            int  // symmetric control-frame capacity; >64 selects the wide extension
	gcTypeSubtypingRefTest   bool // typed function tests/casts resolve exact declared type identity after dynamic loads
	gcStructHelpers          bool // exact staged numeric struct ops use the same parked Go re-entry frame
	gcArrayHelpers           bool // exact staged numeric array ops use the same parked Go re-entry frame
	gcV6ABI                  bool // v6 WasmGC cage+MutatorCtx inline ABI (R12=CAGE_BASE, R13=MUTATOR_CTX)
	v6StructType             uint32
	v6StructField            uint32
	v6ArrayType              uint32
	gcFrameRoots             *shared.GCFrameRootPlan
	gcCallsiteIndex          int
	compactFrameHeader       bool // register ABI: no wrapper results-pointer header
	calleeSavedABI           bool
	calleeSavedGPMask        regMask
	calleeSavedFPMask        regMask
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

func (f *fn) opt(option optimization.Option) bool {
	return f.policy.EnabledResolvedOption(option)
}

type transient struct {
	lsPool            [][]locState
	lsPoolBytes       int
	inlineBasePool    map[int]int
	endsPool          [][]uint32
	tmpRoots          []*elem
	tmpTypes          []machineType
	tmpTypes2         []machineType
	tmpCallTypes      []machineType
	tmpSavedLocals    []localDef
	tmpFastLocals     []localDef
	tmpGCRoots        []bool
	tmpGCRoots2       []bool
	tmpGCOffsets      []uint32
	tmpFlushTypes     []machineType
	tmpRegs           []Reg
	tmpStackSlots     []uint32 // operand slot prefixes; successful native frames fit uint32 exactly
	tmpMoves          []regMove
	tmpLabels         []uint32
	tmpDeferred       []deferredArg
	tmpBelow          []*elem
	tmpIntervalReg    []Reg
	tmpIntervalEvents []intervalLocalEvent
	tmpIntervalIndex  []uint32
	v128Pool          []poolConst // reusable 4/8/16-byte trailing rip-relative constants
	poolSites         []poolSite  // flat intrusive site lists; no per-constant allocation
	literalWords      []uint64    // packed compaction island plan; reusable per worker

	// High-water marks include stale slots past slice length. Only writes since
	// the last recycling checkpoint need clearing; unused capacity stays clean.
	tmpRootsWritten    int
	tmpBelowWritten    int
	tmpDeferredWritten int
}

// gpCand is a hot int local or global competing for a GP pin register, ranked by
// loop-weighted access score. See assignPinnedLocals.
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

// Insert into the caller's fixed backing and return its new active length.
func insertGPCandidate(top []gpCand, candidate gpCand, limit int) int {
	position := len(top)
	for i := range top {
		if gpCandBefore(candidate, top[i]) {
			position = i
			break
		}
	}
	if position >= limit {
		return len(top)
	}
	if len(top) < limit {
		top = top[:len(top)+1]
	}
	copy(top[position+1:], top[position:len(top)-1])
	top[position] = candidate
	return len(top)
}

func insertLocalCandidate(top []uint16, candidate uint16, scores []uint32, limit int) int {
	position := len(top)
	candidateScore := localHotness(scores[candidate])
	for i, local := range top {
		score := localHotness(scores[local])
		if candidateScore > score || candidateScore == score && candidate < local {
			position = i
			break
		}
	}
	if position >= limit {
		return len(top)
	}
	if len(top) < limit {
		top = top[:len(top)+1]
	}
	copy(top[position+1:], top[position:len(top)-1])
	top[position] = candidate
	return len(top)
}

// deferredArg is a call argument (const/slot/localRef) staged into its target
// register after the parallel register-move resolves. See emitRegisterCallVia.
type deferredArg struct {
	target Reg
	root   *elem
}

type deferredMixedArg struct {
	target Reg
	root   *elem
	float  bool
}

// alignPad is a shared zero source for inter-function alignment padding,
// appended via alignPad[:pad] to avoid allocating a temporary per function.
var alignPad [64]byte

func align16(n int) int { return (n + 15) &^ 15 }

const (
	layoutHostAdapter uint8 = 1 << iota
	layoutHasLoop
	layoutHasCall
	layoutCallsSelf
	layoutDirectPrepared
	layoutDirectPreparedBounded
	layoutOmitted
	layoutHasTailCall
)

func boolFlag(on bool, flag uint8) uint8 {
	if on {
		return flag
	}
	return 0
}

func functionStartPadding(off, bodyBytes int, hostAdapter bool, hints funcHints, policy CodegenPolicy) int {
	flags := boolFlag(hostAdapter, layoutHostAdapter) | boolFlag(hints.flags.has(hintHasLoop), layoutHasLoop) |
		boolFlag(hints.flags.has(hintHasCall), layoutHasCall) | boolFlag(hints.flags.has(hintCallsSelf), layoutCallsSelf) | boolFlag(hints.flags.has(hintHasTailCall), layoutHasTailCall)
	return functionStartPaddingFlags(off, bodyBytes, flags, policy)
}

func functionStartPaddingFlags(off, bodyBytes int, flags uint8, policy CodegenPolicy) int {
	// Compact loop alignment is function-relative. Match the function's base
	// alignment so peeled entries retain their cache-line placement in the module image.
	if !policy.CompactNative && policy.FunctionAlignLog2 >= 4 && policy.EnabledOption(optCompactLoopAlign32) && flags&(layoutHasLoop|layoutHasTailCall) != 0 && bodyBytes <= 64 {
		return (-off) & 63
	}
	optional := (-off) & 15
	if optional == 0 || policy.FunctionAlignLog2 < 4 {
		return 0
	}
	if flags&layoutHostAdapter != 0 {
		return optional
	}
	if flags&(layoutHasLoop|layoutHasCall|layoutCallsSelf) == 0 && bodyBytes < 256 {
		return 0
	}
	if optional <= min(15, bodyBytes/16) {
		return optional
	}
	return 0
}

func internalEntryShouldAlign(currentOff, bodyBytes int, policy CodegenPolicy) bool {
	pad := (-currentOff) & 15
	if pad == 0 || policy.InternalAlignLog2 < 4 {
		return false
	}
	return pad <= min(15, bodyBytes/16)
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

func asmTailCapacityAMD64(bodyLen int, policy CodegenPolicy) int {
	capacity := asmCapForBody(bodyLen)
	if compactNativePolicy(policy) {
		capacity += amd64.Rel32ScratchSize(finalizerRel32Limit(policy))
	}
	if symbolicLocalSlotPackingPolicy(policy) {
		capacity += amd64.LocalRefScratchSize(maxAMD64LocalRefSites)
	}
	return capacity
}

func moduleCodeCapacityAMD64(bodyBytes, functions int, policy CodegenPolicy) int {
	largeExpansionEighths := 37
	if policy.CompactNative {
		largeExpansionEighths = 25
	}
	return shared.TaperedModuleCodeCapacity(bodyBytes, functions, 40, largeExpansionEighths, 1<<20)
}

// scratch bundles the per-function compile buffers reused across all functions in
// one module compile. Every field is pure scratch that never outlives a
// function's compile — the emitted code is copied into the module buffer before
// the next function runs — so reset-and-reuse replaces per-function allocation.
// Compile is sequential, so a single scratch is shared safely.
type gcStructAllocStubSite struct {
	typeIndex uint32
	dead      bool
	site      int
}

type gcArrayAllocMode uint8

const (
	gcArrayNativeNone gcArrayAllocMode = iota
	gcArrayNativeDefault
	gcArrayNativeUniform
	gcArrayNativeFixed
)

type gcArrayAllocStubSite struct {
	typeIndex uint32
	count     uint32
	site      int
	mode      gcArrayAllocMode
	dynamic   bool
	large     bool
}

type jumpTableFragmentKind uint8

const (
	jumpTableFragmentIDs jumpTableFragmentKind = iota + 1
	jumpTableFragmentDeltas
)

// jumpTableFragment classifies the data bytes embedded between dispatch code
// and case stubs. The finalizer never decodes them as instructions; delta
// tables are explicitly remapped when surrounding code shrinks.
type jumpTableFragment struct {
	start uint32
	end   uint32
	kind  jumpTableFragmentKind
}

func (f *fn) recordJumpTableFragment(start, end int, kind jumpTableFragmentKind) {
	sc := f.scratchState()
	if start < 0 || end < start || uint64(end) > uint64(^uint32(0)) {
		sc.fragmentOverflow = true
		return
	}
	sc.jumpTableFragments = append(sc.jumpTableFragments, jumpTableFragment{start: uint32(start), end: uint32(end), kind: kind})
}

type scratch struct {
	scalar shared.ScalarState

	amd64Features         shared.AMD64Features
	usedAMD64Features     shared.AMD64Features
	stack                 *stack // the valent-block operand stack
	globalRegCleanLen     int    // prefix of fnState.globalReg already filled with regNone
	t1Live                shared.T1LocalLiveness
	localConstVal         [64]uint64
	stackCap              int  // deferred initial reservation for function-level fallback
	mappedOperands        bool // amortize mapping setup across a nontrivial module
	taskDirectCalls       bool // local direct calls cannot yield to a TinyGo task
	lazyCompile           bool // on-demand compilation of invoked functions only
	v6GCABI               bool // cached WAGO_GC_PROFILE != "" per module compile
	skipRailIR            bool
	railIR                *irFunc
	tierPlan              *moduleTierPlan
	calleeSavedGP         regMask
	calleeSavedFP         regMask
	calleeClobbers        []irCalleeClobber
	calleeReturnFacts     []analysis.ReturnFact
	lastReturnFact        analysis.ReturnFact
	privateGlobalOwner    []int32
	globalInitOnlyWriter  []int32
	startGlobalConsts     []shared.StartGlobalConst
	startReachable        []bool
	startFuncIdx          int
	lastRailIRClobber     irCalleeClobber
	controlCap            int        // target control frames, reserved with the first fallback
	asm                   *amd64.Asm // the x86-64 encoder byte buffer
	directPrepared        bool
	directPreparedBounded bool
	rel32TailBound        bool // Rel32Sites uses the current function buffer's uncommitted tail
	localRefTailBound     bool // localRefs uses caller-owned compiler-arena tail scratch
	fragmentOverflow      bool
	policy                CodegenPolicy
	classifier            wasm.ModuleInstructionClassifier
	bodyReader            wasm.Reader // only the outer body uses this cursor
	moduleTypes           moduleTypeCache
	integerReduction      *integerReductionPlan
	fnState               fn // per-function compiler state, reused across the module
	attemptActive         bool
	relocs                []callReloc

	// Per-function jump-site accumulators. Held here (not on fn) so their backing
	// arrays are retained and reused across every function in the module instead of
	// being reallocated per function; reset() only rewinds their lengths. trapSites
	// is indexed by trap code (a small dense enum), replacing a per-function map.
	retSiteHead             uint32 // displacement offset+1; links live in unresolved rel32 fields
	tailFrameSites          []int  // AddRsp imm32 sites emitted before tail jumps
	brFoldSites             []int
	gcArrayLenStubSites     []int
	gcFinalCastStubSites    []int
	gcTrustedCastFailSites  []int
	gcDefinedTestStubSites  []int
	gcArrayRefGetSites      []int
	gcCastArrayGetSites     [5][]int
	gcTrustedCastGetSites   [5][]int
	gcStructRefGetStubSites []int
	gcStructRefSetStubSites []int
	gcArrayRefSetStubSites  []int
	gcStructAllocStubSites  []gcStructAllocStubSite
	gcArrayAllocStubSites   []gcArrayAllocStubSite
	trapSites               [trapMax + 1][]trapSite
	ctrl                    []ctrlFrame // control-frame stack backing; reused across functions
	ctrlMerges              []ctrlFrameMerge
	ctrlMergeTouched        int // high-water slot exposed for mutation since the last reset
	ctrlRoots               []ctrlFrameRoots
	functionResultTypeArena [maxScratchFunctionResults]machineType
	gpPinPoolStorage        [16]Reg
	gpPinCandidates         [32]gpCand
	fpPinCandidates         [32]uint16
	pinnedLocals            []int // pinned-local index backing; reused across functions
	brTableStubAt           []int // duplicate-heavy jump-table target positions by control depth
	jumpTableFragments      []jumpTableFragment
	localRefs               amd64.LocalRefRecorder
	offsetMap               shared.WideOffsetMap
	nodeScratchReserved     uint64
	nodeScratchPeak         uint64
	nodeScratchDiscarded    uint64
	controlScratchReserved  int
	controlScratchPeak      int
	controlScratchDiscarded int
	controlMergePeak        uint32
	controlMergeDiscarded   uint32
	controlRootPeak         uint32
	controlRootDiscarded    uint32
	transient
}

// scratchState keeps low-level backend tests able to exercise an isolated fn.
// Production compilation always installs the module-owned scratch explicitly.
func (f *fn) scratchState() *scratch {
	if f.sc == nil {
		f.sc = &scratch{}
	}
	return f.sc
}

type trapSite struct {
	branch   uint32
	function uint32
	pc       uint32
}

func newScratch() *scratch {
	return newScratchWithStackCap(defaultStackArenaCap)
}

func newScratchWithStackCap(stackCap int) *scratch {
	stack := newStackWithCap(stackCap)
	_, reserved := stack.nodeMemory()
	return &scratch{stack: stack, asm: &amd64.Asm{}, nodeScratchReserved: reserved, nodeScratchPeak: reserved}
}

// newCompileScratch defers target operand storage until the first fallback.
// The empty stack object remains available to diagnostics and worker teardown.
func newCompileScratch(stackCap int) *scratch {
	return &scratch{stack: &stack{}, stackCap: stackCap, asm: &amd64.Asm{}}
}

type compileScratchOwner struct {
	scratch scratch
	stack   stack
	asm     amd64.Asm
}

var (
	idleSerialCompileScratch        atomic.Pointer[compileScratchOwner]
	staticSerialCompileScratch      compileScratchOwner
	staticSerialCompileScratchInUse atomic.Bool
)

func (o *compileScratchOwner) prepare(stackCap int) *scratch {
	o.scratch.stack = &o.stack
	o.scratch.asm = &o.asm
	o.scratch.stackCap = stackCap
	return &o.scratch
}

func takeSerialCompileScratch() *compileScratchOwner {
	if staticSerialCompileScratchInUse.CompareAndSwap(false, true) {
		return &staticSerialCompileScratch
	}
	if owner := idleSerialCompileScratch.Swap(nil); owner != nil {
		return owner
	}
	return new(compileScratchOwner)
}

func releaseSerialCompileScratch(owner *compileScratchOwner) {
	if owner == nil {
		return
	}
	if owner.scratch.railIR != nil {
		releaseIRFunc(owner.scratch.railIR)
		owner.scratch.railIR = nil
	}
	closeOperandArena(owner.stack.arena)
	const idleControlBufferBytes = 16 << 10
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
	*owner = compileScratchOwner{scratch: scratch{
		ctrl:       frames,
		ctrlMerges: merges,
	}}
	if owner == &staticSerialCompileScratch {
		staticSerialCompileScratchInUse.Store(false)
		return
	}
	idleSerialCompileScratch.CompareAndSwap(nil, owner)
}

func (sc *scratch) ensureTargetStack() {
	if len(sc.stack.chunks) != 0 {
		return
	}
	if sc.mappedOperands {
		sc.stack.arena = newOperandArena()
	}
	sc.stack.initWithCap(sc.stackCap)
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
	if len(sc.stack.chunks) == 0 {
		sc.controlCap = capacity
		return
	}
	sc.ctrl = make([]ctrlFrame, 0, capacity)
	sc.controlScratchReserved = capacity
	sc.controlScratchPeak = capacity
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
	if capacity := uint32(cap(sc.ctrlMerges)); capacity > sc.controlMergePeak {
		sc.controlMergePeak = capacity
	}
	if capacity := uint32(cap(sc.ctrlRoots)); capacity > sc.controlRootPeak {
		sc.controlRootPeak = capacity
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
		sc.controlMergeDiscarded += uint32(capacity)
	}
	if capacity := cap(sc.ctrlRoots); capacity != 0 {
		clear(sc.ctrlRoots[:capacity])
		sc.ctrlRoots = nil
		sc.controlRootDiscarded += uint32(capacity)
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

func expandedStackLowering(opts CompileOptions, policy CodegenPolicy) bool {
	return len(opts.CustomInstructions) != 0 || opts.GCTypeSubtypingRefTest || opts.GCStructHelpers || opts.GCArrayHelpers
}

const maxHintedControlFrames = 64

// maxWorkerInitialControlFrames bounds speculative pointer-rich control backing
// retained by every parallel worker. Deeper functions grow only the worker that
// receives them; append remains the correctness fallback.
const maxWorkerInitialControlFrames = 8

// A live control frame can own entry and branch snapshots. Branch tables can
// need thousands of tiny snapshots, so bound their pointer-rich headers and
// payload independently instead of forcing repeated allocation behind a small
// entry-count limit. Explicit slice growth keeps the backing at or below the
// header ceiling, so the two limits retain at most 224 KiB per worker.
const (
	maxRetainedLocStateBufs  = 4096
	maxRetainedLocStateBytes = 128 << 10
)

// Forward-edge overflow starts only at a frame's third site. Keep enough small
// buffers for ordinary worker depth, but never retain a many-branch outlier.
const (
	maxRetainedEndsBufs     = maxWorkerInitialControlFrames
	maxRetainedEndsBufSites = 256
)

// moduleControlFrameCap sizes the serial compiler's reusable control stack from
// the same one-pass bytecode hints. Parallel workers grow independently so one
// deeply nested function does not multiply its pointer-rich backing by every
// worker. Zero preserves lazy allocation for straight-line, incomplete,
// or AST-only modules; deeply nested modules use a bounded initial capacity.
// Append remains the correctness fallback.
func moduleControlFrameCap(m *wasm.Module, hints []funcHints) int {
	if len(hints) != len(m.Code) {
		return 0
	}
	maxDepth := 0
	for i := range hints {
		if depth := int(hints[i].maxControlDepth); depth > maxDepth {
			maxDepth = depth
		}
	}
	if maxDepth == 0 {
		return 0
	}
	return min(maxDepth+1, maxHintedControlFrames) // includes the implicit function frame
}

func workerControlFrameCap(m *wasm.Module, hints []funcHints) int {
	capHint := moduleControlFrameCap(m, hints)
	if capHint > maxWorkerInitialControlFrames {
		return maxWorkerInitialControlFrames
	}
	return capHint
}

func (sc *scratch) reset() {
	sc.usedAMD64Features = 0
	if len(sc.stack.chunks) != 0 {
		sc.stack.reset()
	}
	sc.asm.B = sc.asm.B[:0]
	sc.asm.UsesBMI2 = false
	sc.asm.BitCountState &= 0x07
	sc.asm.LocalRefs = nil
	if compactNativePolicy(sc.policy) {
		sc.asm.ResetRel32Recorder(finalizerRel32Limit(sc.policy))
	} else {
		sc.asm.ResetRel32Recorder(0)
	}
	sc.directPrepared = false
	sc.directPreparedBounded = false
	sc.retSiteHead = 0
	sc.tailFrameSites = sc.tailFrameSites[:0]
	sc.brFoldSites = sc.brFoldSites[:0]
	sc.jumpTableFragments = sc.jumpTableFragments[:0]
	sc.fragmentOverflow = false
	sc.gcArrayLenStubSites = sc.gcArrayLenStubSites[:0]
	sc.gcFinalCastStubSites = sc.gcFinalCastStubSites[:0]
	sc.gcTrustedCastFailSites = sc.gcTrustedCastFailSites[:0]
	sc.gcDefinedTestStubSites = sc.gcDefinedTestStubSites[:0]
	sc.gcArrayRefGetSites = sc.gcArrayRefGetSites[:0]
	for i := range sc.gcCastArrayGetSites {
		sc.gcCastArrayGetSites[i] = sc.gcCastArrayGetSites[i][:0]
		sc.gcTrustedCastGetSites[i] = sc.gcTrustedCastGetSites[i][:0]
	}
	sc.gcStructRefGetStubSites = sc.gcStructRefGetStubSites[:0]
	sc.gcStructRefSetStubSites = sc.gcStructRefSetStubSites[:0]
	sc.gcArrayRefSetStubSites = sc.gcArrayRefSetStubSites[:0]
	sc.gcStructAllocStubSites = sc.gcStructAllocStubSites[:0]
	sc.gcArrayAllocStubSites = sc.gcArrayAllocStubSites[:0]
	sc.ctrl = sc.ctrl[:0]
	// Every mutable sidecar access records its high-water slot. Slots beyond
	// this prefix were cleared by an earlier reset and have not been touched.
	// A single deeply nested function must not make every later reset clear
	// the module's maximum retained sidecar capacity.
	clear(sc.ctrlMerges[:sc.ctrlMergeTouched])
	clear(sc.ctrlRoots[:min(sc.ctrlMergeTouched, cap(sc.ctrlRoots))])
	sc.ctrlMergeTouched = 0
	sc.ctrlRoots = sc.ctrlRoots[:0]
	for i := range sc.trapSites {
		sc.trapSites[i] = sc.trapSites[i][:0]
	}
}

// clearNodeReferences severs scratch-owned links into operand-arena chunks before
// finishFunction drops over-budget chunk headers. Pointer-bearing slice backings are
// scanned to capacity by Go, so clearing only their current length would retain
// nodes from an earlier giant function.
func (sc *scratch) clearNodeReferences() {
	clear(sc.fnState.regUser[:])
	clear(sc.fnState.fregUser[:])
	clear(sc.transient.tmpRoots[:cap(sc.transient.tmpRoots)])
	clear(sc.transient.tmpBelow[:cap(sc.transient.tmpBelow)])
	clear(sc.transient.tmpDeferred[:cap(sc.transient.tmpDeferred)])
}

func (sc *scratch) finishStackFunction() {
	_, reserved := sc.stack.nodeMemory()
	if reserved > sc.nodeScratchPeak {
		sc.nodeScratchPeak = reserved
	}
	if reserved <= shared.MaxRetainedStackArenaBytes {
		return
	}
	sc.clearNodeReferences()
	sc.nodeScratchDiscarded += sc.stack.finishFunction()
}

// finishStackWorker releases every pointer-rich node chunk after a parallel
// worker's final function. The join needs only worker code/literal arenas and
// scalar feature flags; operand nodes cannot be reused again.
func (sc *scratch) finishStackWorker() {
	sc.scalar.FinishWorker()

	sc.clearNodeReferences()
	_, retained := sc.stack.nodeMemory()
	sc.nodeScratchDiscarded += retained
	clear(sc.stack.cold[:cap(sc.stack.cold)])
	sc.stack.cold = nil
	sc.stack.chunks = nil
	sc.stack.activeChunk = nil
	sc.stack.head = nil
	sc.stack.pendingPrefix, sc.stack.pendingPrefixLoads = nil, false
	sc.stack.cur = 0
	if sc.railIR != nil {
		releaseIRFunc(sc.railIR)
		sc.railIR = nil
	}
	closeOperandArena(sc.stack.arena)
}

// workerState owns every mutable buffer used by one parallel compiler worker.
// arena is append-only until all workers join. Results retain offsets into it,
// never slices, because a later append may reallocate the arena.
type workerState struct {
	gcHelperUses       uint64
	atomicHelperUses   uint8
	gcDeadBatchLayouts map[int]uint64
	gcI31Inductions    map[int]bool
	scratch            *scratch
	scratchStats       shared.WorkerScratchStats
	arena              []byte
	relocs             []callReloc
	literals           []uint64
	usesBMI2           bool
	usesBitCount       uint8
	usedAMD64Features  shared.AMD64Features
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
	internalOff      uint32
	bodyBytes        uint32
	literalStart     uint32
	literalEnd       uint32
	adapterOff       uint32 // shared-adapter displacement or adapter-tail return offset
	adapterEnd       uint32
	trapBody         sharedTrapBodyInfoAMD64
	layoutFlags      uint8
	gcReducedBounded bool // uses existing tail padding in the compact result record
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

func retainResolvedPreparedCallers(direct, bounded []uint64, hints []funcHints) []uint64 {
	for i := range hints {
		if hints[i].hasNonDirectCall() && !directPreparedMarked(bounded, i) && directPreparedMarked(direct, i) {
			direct[i>>6] &^= uint64(1) << uint(i&63)
		}
	}
	return direct
}

const (
	maxBoundedPreparedCallDepth = 32
	maxBoundedPreparedWorkBytes = 4 << 10
	// Register-entry candidates retain the tighter 96-byte compile-time cap.
	maxBoundedPreparedBodyBytes = 384
)

// resolveBoundedPreparedEntries admits only acyclic, statically bounded local
// call graphs. Starting at proven leaves makes recursive SCCs fail closed. A
// dynamic call is accepted only when every table is private and immutable and
// every possible table target has already been admitted independently.
func resolveBoundedPreparedEntries(m *wasm.Module, candidates []uint64, hints []funcHints, relocs [][]callReloc, tables []immutableTableHint) []uint64 {
	if len(candidates) == 0 {
		return nil
	}
	n := len(m.Code)
	var tableTargets []uint64
	var tableTargetsOK bool
	for i := range hints {
		if directPreparedMarked(candidates, i) && hints[i].hasNonDirectCall() {
			tableTargets, tableTargetsOK = immutablePreparedTableTargets(m, tables)
			break
		}
	}

	safe := make([]uint64, len(candidates))
	work := make([]uint16, n)
	depth := make([]uint8, n)
	for changed := true; changed; {
		changed = false
		tableTargetsSafe, maxTargetWork, maxTargetDepth := boundedPreparedTableSummary(tableTargets, safe, work, depth, n, tableTargetsOK)
		for i := 0; i < n; i++ {
			if !directPreparedMarked(candidates, i) || directPreparedMarked(safe, i) || i >= len(hints) {
				continue
			}
			h := hints[i]
			if h.hasUnsupportedDynamicCall() || h.flags.has(hintHasLoop|hintHasTailCall) {
				continue
			}
			bodyBytes := len(m.Code[i].BodyBytes)
			if bodyBytes == 0 || bodyBytes > maxBoundedPreparedBodyBytes {
				continue
			}
			candidateWork, candidateDepth := bodyBytes, 1
			admit := true
			if i >= len(relocs) {
				continue
			}
			for _, rl := range relocs[i] {
				target := int(rl.target)
				if rl.gcStub != gcSharedStubNone || rl.target == invalidCallRelocField || target >= n || !directPreparedMarked(safe, target) {
					admit = false
					break
				}
				candidateWork += int(work[target])
				candidateDepth = max(candidateDepth, int(depth[target])+1)
			}
			if !admit {
				continue
			}
			if h.hasNonDirectCall() {
				if !tableTargetsSafe {
					continue
				}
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

func boundedPreparedTableSummary(targets, safe []uint64, work []uint16, depth []uint8, n int, proved bool) (bool, int, int) {
	if !proved {
		return false, 0, 0
	}
	maxWork, maxDepth := 0, 0
	for wordIndex, targetWord := range targets {
		if wordIndex >= len(safe) || targetWord&^safe[wordIndex] != 0 {
			return false, 0, 0
		}
		for targetWord != 0 {
			bit := bits.TrailingZeros64(targetWord)
			target := wordIndex*64 + bit
			if target >= n {
				return false, 0, 0
			}
			maxWork = max(maxWork, int(work[target]))
			maxDepth = max(maxDepth, int(depth[target]))
			targetWord &^= uint64(1) << uint(bit)
		}
	}
	return true, maxWork, maxDepth
}

func immutablePreparedTableTargets(m *wasm.Module, tables []immutableTableHint) ([]uint64, bool) {
	if len(tables) == 0 || len(tables) != m.TableCount() {
		return nil, false
	}
	for i := range tables {
		if !tables[i].local {
			return nil, false
		}
	}
	targets := make([]uint64, (len(m.Code)+63)/64)
	addExpr := func(expr wasm.Expr) bool {
		e, err := wasm.ParseElementExpr(expr)
		if err != nil {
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
	for i := range m.Tables {
		if m.Tables[i].Init != nil && !addExpr(*m.Tables[i].Init) {
			return nil, false
		}
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue
		}
		if int(e.Mode.Table) >= len(tables) {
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

func countHostAdaptersAMD64(adapters []bool) int {
	n := 0
	for _, adapter := range adapters {
		if adapter {
			n++
		}
	}
	return n
}

// Frameless layout (WARP-style, RSP-relative). RBP is NOT a frame pointer — it is
// a general allocatable register — so the frame is a single `sub rsp,frameSize`
// with everything addressed at non-negative offsets from RSP, which stays put for
// the whole body (wrapper-call arg/result buffers reuse spill slots, so no
// transient SubRsp/AddRsp). Layout, low→high address from RSP:
//
//	[rsp+0] (spare) · [rsp+8] results ptr · locals · spill slots
//
// The trap cell pointer is NOT frame state: it lives in basedata
// ([linMem-offTrapCellPtr], installed once per entry by the runtime) since only
// the cold trap path reads it.
const (
	frameHdrBytes = shared.AMD64FrameHeaderBytes // spare + results ptr (keeps locals 16-aligned)
	frResultsOff  = 8                            // results buffer pointer
)

func (f *fn) frameHeaderBytes() int {
	base := frameHdrBytes
	if f.compactFrameHeader {
		base = 0
	}
	return base + f.calleeSaveBytes
}

// prepareCompactGCFrameHeader remaps the frontend's collector-local identities
// through the final local-slot layout without allocating another table. EH fixed
// roots and malformed plans retain the established wrapper header.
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

const (
	// Accepted native frames are bounded below 256 KiB. Keep ample offset
	// headroom while using the remaining byte for the finalizer's 255-site cap.
	localSlotOffsetMask uint32 = 1<<24 - 1
	localSlotRefShift          = 24
)

func (f *fn) localOff(i int) int32 {
	return int32(f.frameHeaderBytes() + int(f.localSlot[i]&localSlotOffsetMask))
}
func (f *fn) localAddr(i int) int32 {
	off := f.localOff(i)
	if f.a.LocalRefs != nil {
		slot := f.localSlot[i]
		count := uint8(slot >> localSlotRefShift)
		if count == ^uint8(0) {
			// The finalizer records at most 255 sites. A further reference
			// cannot participate in an exact rewrite, so conservatively
			// disable local-slot packing for this function.
			f.a.LocalRefs.Overflow = true
		} else {
			count++
			f.localSlot[i] = uint32(count)<<localSlotRefShift | slot&localSlotOffsetMask
		}
		f.a.LocalRefs.Mark(uint32(i))
	}
	if diagnosticsEnabled && f.stats != nil {
		f.stats.Encoding.RecordLocalFrameAddress(off)
	}
	return off
}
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

func (f *fn) immutableTable(tableIdx uint32) (immutableTableHint, bool) {
	if int(tableIdx) >= len(f.immutableTables) || !f.immutableTables[tableIdx].local {
		return immutableTableHint{}, false
	}
	return f.immutableTables[tableIdx], true
}

// frameSize is biased to ≡ 8 (mod 16): the function is entered with RSP ≡ 8
// (mod 16) after the trampoline's CALL and there is no frame-pointer push to
// re-align, so `sub rsp,frameSize` must land the body on a 16-aligned RSP to keep
// our own call sites correctly aligned.
func (f *fn) frameSize() int {
	if f.frameElided {
		return 0 // frame never touched (all locals register-homed, no spills, no calls)
	}
	return align16(f.frameHeaderBytes()+8*f.nLocalSlots+f.ehFrameBytes()+8*f.maxSpill) + 8
}

// elideRegisterOnlyFrame drops the whole frame for a register-homed call-free
// reg-ABI leaf. Its frame reserves a header (unused by the register-returning
// internal entry) plus a slot per local and operand spill; when the function
// never spills (maxSpill==0) and every scalar local lives permanently in a
// register, none of those slots is ever addressed, so `sub/add rsp` adjust dead
// space. Being call-free, the 16-byte-alignment the frame provided for call sites
// is moot, so frameSize can go to 0 and the pair becomes `sub/add rsp,0`. Called
// after the body (maxSpill final); returns whether it elided.
func (f *fn) elideRegisterOnlyFrame() bool {
	voidResult := len(f.ft.Results) == 0
	registerResult := f.singleRegResult || voidResult
	if !f.opt(optFrameElide) || !registerResult || f.moduleEH || f.makesCalls || f.usesCalls || f.calleeSaveBytes != 0 || f.pinRelinquished || f.moduleGlobalRegionalLease != regNone || f.maxSpill != 0 || len(f.localType) != f.nLocals {
		return false
	}
	if !f.allLocalsRegisterHomed() {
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
// whole activation (never uses its reserved frame slot). The caller must exclude
// calls and relinquished pins, which can use local slots. A v128 local is
// copied through its frame slot in the prologue, so it disqualifies elision.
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

// ImportBinding is shared by both Railshot architectures.
type ImportBinding = shared.ImportBinding

// CompileOptions configures direct wasm-to-amd64 compilation.
type CompileOptions struct {
	SourceMaps bool
	UnwindMaps bool
	// Profile records finalized code regions without changing emitted bytes. Requires Stats.
	Profile bool
	// AMD64Features selects optional instructions at compile time. An explicit
	// zero mask selects SSE2. AMD64FeaturesSet preserves the historical modern
	// selection for direct backend callers that omit the option; the public
	// runtime always supplies detected capabilities (or the baseline build tier).
	AMD64Features    shared.AMD64Features
	AMD64FeaturesSet bool
	// BitCountFeatures selects optional scalar instructions; zero emits baseline code.
	BitCountFeatures uint8
	// Optimizations is the complete selection for this compilation. nil uses the
	// backend's environment-derived process defaults.
	Optimizations map[string]bool
	// OptimizationSnapshot identifies Optimizations as a snapshot of the backend
	// process defaults. OptimizationDeltas contains only public-runtime overrides
	// layered on that snapshot. A matching revision avoids reinstalling the full
	// selection while retaining the same compile lock and snapshot semantics.
	OptimizationSnapshot OptimizationSnapshot
	OptimizationDeltas   map[string]bool
	// CompactNative enables the internal bounded native-compaction path. It is
	// intended for measurements and rollout validation, not as a profile.
	CompactNative bool

	// Workers forces the maximum number of per-function compiler workers.
	// Values <= 1 retain the exact serial fast path. Values > 1 are capped by
	// runtime.GOMAXPROCS(0) and the module's local-function count.
	Workers int
	// DeferCodeMapping defers executable code mapping until the first instance.
	DeferCodeMapping bool
	// MapDeferredCode permits non-executable staging with an owning runtime.
	MapDeferredCode bool

	// ElideBoundsChecks omits inline linear-memory bounds checks, relying on
	// a guard-page mapping + SIGSEGV handler (see runtime/sigtrap_linux_amd64.go).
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
	// and loop headers. A watcher writes TrapInterrupted to the invocation trap
	// cell; the poll observes it and takes the cold trap path, unwinding the whole
	// native call tree so a running wasm loop is cancelled within one iteration.
	Interruptible bool

	// MemoryPressure is called once after retained native output reaches
	// MemoryPressureAt bytes. With a zero threshold it runs at seven-eighths of
	// the reserved output capacity. Public compilation uses that late checkpoint
	// for large modules to reclaim dead per-function state without changing global
	// GC configuration. A nil callback disables it.
	MemoryPressureAt int
	MemoryPressure   func()

	// GCTypeSubtypingRefTest admits typed function ref.test/ref.cast lowering.
	// Direct ref.func values fold statically; dynamically loaded descriptors use
	// exact per-function type IDs with a cold full-metadata fallback. It is compile-only.
	GCTypeSubtypingRefTest bool

	// GCStructHelpers admits only the exact staged collector-backed struct helper
	// products selected by src/wago. It is compile-only and never serialized.
	GCStructHelpers bool

	// GCArrayHelpers independently admits exact staged collector-backed array
	// helper products selected by src/wago. It is compile-only and never serialized.
	GCArrayHelpers bool

	// GCV6ABI selects the v6 WasmGC 32-bit WasmRef cage ABI (SLUICE/DREDGE/BUMP).
	GCV6ABI bool

	// GCFrameRoots is the optional exact single-frame GC root-publication plan.
	// The backend verifies allocating helper stack shape and records final frame
	// size. It is absent for ordinary modules and unsupported products.
	GCFrameRoots *shared.GCModuleFrameRootPlan

	// Codegen carries injectable runtime/heap dependencies for broader WasmGC
	// lowering. The exact staged numeric-struct helper path is selected separately
	// by GCStructHelpers; future general lowering must consume this HeapABI rather
	// than hard-coding a collector policy into the backend.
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

	// CustomInstructions contains validated recipes keyed by imported function
	// index. Unsupported recipes remain ordinary host calls.
	CustomInstructions map[uint32]CustomInstruction
}

type CustomInstructionOp = railcore.CustomInstructionOp
type CustomInstructionNode = railcore.CustomInstructionNode
type CustomInstruction = railcore.CustomInstruction

const (
	CustomInstructionInput  = railcore.CustomInstructionInput
	CustomInstructionConst  = railcore.CustomInstructionConst
	CustomInstructionAdd    = railcore.CustomInstructionAdd
	CustomInstructionSub    = railcore.CustomInstructionSub
	CustomInstructionMul    = railcore.CustomInstructionMul
	CustomInstructionAnd    = railcore.CustomInstructionAnd
	CustomInstructionOr     = railcore.CustomInstructionOr
	CustomInstructionXor    = railcore.CustomInstructionXor
	CustomInstructionShl    = railcore.CustomInstructionShl
	CustomInstructionShrU   = railcore.CustomInstructionShrU
	CustomInstructionShrS   = railcore.CustomInstructionShrS
	CustomInstructionEq     = railcore.CustomInstructionEq
	CustomInstructionNe     = railcore.CustomInstructionNe
	CustomInstructionLtU    = railcore.CustomInstructionLtU
	CustomInstructionLtS    = railcore.CustomInstructionLtS
	CustomInstructionLeU    = railcore.CustomInstructionLeU
	CustomInstructionLeS    = railcore.CustomInstructionLeS
	CustomInstructionGtU    = railcore.CustomInstructionGtU
	CustomInstructionGtS    = railcore.CustomInstructionGtS
	CustomInstructionGeU    = railcore.CustomInstructionGeU
	CustomInstructionGeS    = railcore.CustomInstructionGeS
	CustomInstructionNot    = railcore.CustomInstructionNot
	CustomInstructionIsZero = railcore.CustomInstructionIsZero
	CustomInstructionSelect = railcore.CustomInstructionSelect
)

// DirectBackend adapts the direct wasm-to-amd64 compiler to the shared
// backend-neutral codegen.Backend shape used by heap/GC lowering work.
type DirectBackend struct{}

var _ codegen.Backend[*wasm.Module] = DirectBackend{}

func (DirectBackend) Name() string { return "amd64-direct" }

func (DirectBackend) CompileModule(m *wasm.Module, opts codegen.Options) (*codegen.Object, error) {
	cm, err := CompileModuleWith(m, CompileOptions{Codegen: opts})
	if err != nil {
		return nil, err
	}
	return &codegen.Object{Code: cm.Code, Entry: cm.Entry}, nil
}

// CompileModule compiles every local function into one executable blob with
// per-function entry offsets — the same shape src/core/encoder/amd64 produces, so
// src/wago consumes it unchanged. Phase 0: straight-line integer functions.
// CompileModule compiles with inline bounds checks (the safe default).
func CompileModule(m *wasm.Module) (*amd64.CompiledModule, error) {
	return CompileModuleWith(m, CompileOptions{})
}

// CompileModuleWith compiles every local function. ElideBoundsChecks elides the
// inline linear-memory bounds check, relying on a guard-page mapping + SIGSEGV
// handler (the caller must back memory with runtime guard pages).
func CompileModuleWith(m *wasm.Module, opts CompileOptions) (*amd64.CompiledModule, error) {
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
		return nil, fmt.Errorf("amd64: profiling requires a ModuleStats destination")
	}
	var compiled *amd64.CompiledModule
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

// taskDirectCallModule admits backedge poll elision in task-scheduled modules
// whose entire local call graph stays in native code. Function entry polls
// remain in place for pending interrupts. Bulk operations on a single private
// memory lower to native code and do not enter Go.
func taskDirectCallModule(m *wasm.Module, opts CompileOptions, hints []funcHints) bool {
	if !opts.Interruptible || coreruntime.NativeCancellationSchedulerAvailable() ||
		m.ImportedFuncCount() != 0 || m.TableCount() != 0 || m.MemCount() > 1 ||
		opts.SyncHostCalls || opts.GCTypeSubtypingRefTest || opts.GCFrameRoots != nil || len(opts.Codegen.Module.GCTypeLayouts) != 0 ||
		len(opts.CustomInstructions) != 0 {
		return false
	}
	if memory, ok := m.MemoryType(0); ok && memory.Shared {
		return false
	}
	for _, hint := range hints {
		if hint.hasNonDirectCall() || hint.hasUnsupportedDynamicCall() ||
			hint.flags.has(hintMutatesTable|hintModuleEH) {
			return false
		}
	}
	return true
}

func compileModuleWith(m *wasm.Module, opts CompileOptions) (*amd64.CompiledModule, error) {
	if buildfeatures.GC != 0 {
		if err := validateGCBodyViews(m, opts.Codegen.Module.GCBodyViews); err != nil {
			return nil, err
		}
	} else if len(opts.Codegen.Module.GCBodyViews) != 0 {
		return nil, fmt.Errorf("amd64: GC body views require GC support")
	}
	if !opts.AMD64FeaturesSet {
		opts.AMD64Features = shared.AMD64ModernBaseline | shared.AMD64BMI2
	}
	if opts.AMD64Features&^shared.AMD64KnownFeatures != 0 {
		return nil, fmt.Errorf("amd64: unknown CPU features")
	}
	opts.AMD64Features = opts.AMD64Features.Normalize()
	// Bit-count selection already has fallback coverage; do not allow the old
	// selection field to override an explicitly restricted capability profile.
	if opts.AMD64FeaturesSet {
		var allowed uint8
		if opts.AMD64Features.Has(shared.AMD64BMI1) {
			allowed |= shared.BitCountTZCNT
		}
		if opts.AMD64Features.Has(shared.AMD64LZCNT) {
			allowed |= shared.BitCountLZCNT
		}
		if opts.AMD64Features.Has(shared.AMD64POPCNT) {
			allowed |= shared.BitCountPOPCNT
		}
		opts.BitCountFeatures &= allowed
	}

	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	if opts.SyncHostSlots < coreruntime.MaxHostArity || opts.SyncHostSlots > coreruntime.MaxSyncHostSlots {
		return nil, fmt.Errorf("amd64: synchronous host slot capacity %d is outside %d..%d", opts.SyncHostSlots, coreruntime.MaxHostArity, coreruntime.MaxSyncHostSlots)
	}
	// This is a module invariant. Resolve it once rather than rescanning imports
	// for every function.
	opts.SyncHostCalls = opts.SyncHostCalls || opts.GCStructHelpers || opts.GCArrayHelpers || moduleUsesSyncHostCalls(m, opts.ImportBindings)
	selection, err := resolveSelection(opts)
	if err != nil {
		return nil, fmt.Errorf("amd64: %w", err)
	}
	policy := shared.DefaultCodegenPolicy(selection)
	if !nativeCompactionDisabled && opts.CompactNative {
		policy = shared.CompactCodegenPolicy(selection)
	}
	guardMode := opts.ElideBoundsChecks
	// P6.1 elision is on unless disabled per-compile (opts) or globally (env).
	boundsFacts := policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts
	n := len(m.Code)
	workers := shared.ResolveWorkers(opts.Workers, n, runtime.GOMAXPROCS(0))
	relocs := make([][]callReloc, n)
	var literalWords []uint64
	var literalOffsets []uint32
	if moduleLiteralIsland(policy) {
		literalOffsets = make([]uint32, n+1)
	}
	entry, internalEntry := shared.ModuleEntries(n)
	importedFuncs := m.ImportedFuncCount()
	nGlobals := m.GlobalCount()
	var hintStart time.Time
	if diagnosticsEnabled && (opts.Stats != nil || explainEnabled) {
		hintStart = time.Now()
	}
	allHints, hintSidecar, globalScores, err := computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, workers, opts.Codegen.Module.GCTypeLayouts, opts.GCStructHelpers, policy, diagnosticsEnabled && (opts.Stats != nil || explainEnabled), true)
	if err != nil {
		return nil, fmt.Errorf("amd64: %w", err)
	}
	relocCap := 0
	moduleHasSIMD := false
	for i := range allHints {
		relocCap += int(allHints[i].callRelocSiteCount())
		moduleHasSIMD = moduleHasSIMD || allHints[i].flags.has(hintHasSIMD)
	}

	if relocCap < minPreallocatedCallRelocs {
		relocCap = 0
	}
	var hintNanos uint64
	if diagnosticsEnabled && !hintStart.IsZero() {
		hintNanos = uint64(time.Since(hintStart))
	}
	immutableTables := computeImmutableTableHints(m, allHints, policy)
	resolverSites := 0
	for i := range allHints {
		resolverSites += int(allHints[i].gcResolverSiteCount())
	}
	// A one-entry address certificate can collapse repeated candidates to one
	// real resolution. Single-function reuse starts inline and switches to the
	// shared resolver only if lowering reaches a second real site; this keeps the
	// low-site crossover without compiling the function twice.
	deferSingleFuncGCResolver := buildfeatures.GC != 0 && gcSharedStubsEnabled && gcResolveReuseEnabled && n == 1 && resolverSites >= 2
	useSharedGCResolver := buildfeatures.GC != 0 && gcSharedStubsEnabled && resolverSites >= 2 && !deferSingleFuncGCResolver
	for i := range allHints {
		allHints[i].flags.assign(hintGCSharedResolver, useSharedGCResolver)
	}
	if deferSingleFuncGCResolver {
		allHints[0].flags.set(hintGCDeferredResolver)
	}
	var modGlobals []moduleGlobalPin
	if !opts.GCStructHelpers && !opts.GCArrayHelpers && !opts.GCV6ABI {
		modGlobals = pickModuleGlobals(m, nGlobals, globalScores)
	}
	hostAdapters, err := shared.HostAdapterSet(m)
	if err != nil {
		return nil, fmt.Errorf("amd64: host adapter analysis: %w", err)
	}
	// A wrapper-ABI caller tail-enters its target's offset-0 entry with the
	// wrapper calling convention (arguments in the basedata tail bank). A
	// direct-only register-ABI target has no such entry: its offset 0 is the
	// internal body, which would read arguments from registers and return
	// without storing module-pinned globals. Give every return_call target the
	// adapter that implements the wrapper entry.
	for i := range hostAdapters {
		if allHints[i].tailWrapperRequired() {
			hostAdapters[i] = true
		}
	}
	if len(opts.CustomInstructions) != 0 {
		// Custom lowerings may publish function identities through extension-owned
		// state. Until that interface reports exact addressability, fail closed.
		for i := range hostAdapters {
			hostAdapters[i] = true
		}
	}
	referenceWrapperTargets := hostAdapters
	hostAdapters = directReferenceHostAdapters(m, allHints, policy, referenceWrapperTargets)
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
		// A stats sink is reusable across compiles. Reset the complete module-level
		// attribution, including optional analyses that may be unavailable for the
		// next module, before installing this compile's deterministic destinations.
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
	inlineTargets := buildInlineTargets(m, allHints, policy, buildfeatures.TailCall != 0 && policy.EnabledOption(optTailLoopInline) && !profileEnabled && !opts.Interruptible && opts.GCFrameRoots == nil && len(opts.CustomInstructions) == 0 && !opts.SourceMaps && !opts.UnwindMaps, opts.GCFrameRoots != nil)
	if opts.GCFrameRoots != nil {
		restrictGCNumericInlineTargets(m, &inlineTargets)
	}
	// GC frame-root plans permit only the numeric targets retained above;
	// call hints remain useful for those targets.
	requiresBMI2 := false
	var requiresBitCount uint8
	var usedAMD64Features shared.AMD64Features
	// Pre-size the module code buffer to roughly the final machine-code size
	// (lowering emits ~4-5 native bytes per wasm body byte, matching asmCapForBody).
	// Without this the buffer grows geometrically, and each reallocation copies the
	// whole accumulated code — on a 16 MB module that churns hundreds of MB of
	// garbage. Under-estimating only costs a tail append; it is never incorrect.
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	codeCap := moduleCodeCapacityAMD64(totalBody, n, policy)
	moduleTypes := buildModuleTypeCache(m, totalBody)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	// Serial compilation writes directly into a demand-paged RW image. Only
	// emitted pages become resident; the public owner seals the same image at
	// first activation. Parallel compilation retains its worker arenas and join.
	if workers <= 1 {
		// Keep the serial compiler as a distinct fast path: one reusable scratch,
		// no goroutines, channels, atomics, worker metadata, or intermediate arena.
		expandedLowering := expandedStackLowering(opts, policy)
		owner := takeSerialCompileScratch()
		defer releaseSerialCompileScratch(owner)
		sc := owner.prepare(serialStackArenaCap(m, allHints, inlineTargets, expandedLowering))
		sc.mappedOperands = shouldMapOperands(totalBody)
		sc.taskDirectCalls = taskDirectCallModule(m, opts, allHints)
		sc.v6GCABI = opts.GCV6ABI
		sc.calleeSavedGP, sc.calleeSavedFP = moduleCalleeSavedMasks(m, opts, policy, allHints, modGlobals, guardMode)
		sc.calleeClobbers = buildAMD64CalleeClobbers(m, allHints, sc.calleeSavedGP)
		sc.privateGlobalOwner = hintSidecar.privateGlobalOwner
		sc.globalInitOnlyWriter = hintSidecar.globalInitOnlyWriter
		sc.startGlobalConsts = hintSidecar.startGlobalConsts
		sc.startReachable = hintSidecar.startReachable
		sc.startFuncIdx = hintSidecar.startFuncIdx
		tierPlan := planAMD64ModuleTiers(m, allHints, hostAdapters, len(hintSidecar.startGlobalConsts) > 0)
		sc.tierPlan = &tierPlan
		sc.amd64Features = opts.AMD64Features
		sc.asm.BitCountState = opts.BitCountFeatures & 0x07
		sc.policy = policy
		sc.classifier = classifier
		sc.moduleTypes = moduleTypes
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
			return nil, fmt.Errorf("amd64: allocate code image: %w", err)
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
		pressureAt := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
		var directPrepared, directPreparedBounded, gcReducedBounded, gcI31Inductions []uint64
		gcHelperUses := shared.GCHelperUsesKnown
		var atomicHelperUses uint8
		var gcDeadBatchLayouts []uint64
		var adapterTails []adapterTailInfo
		var adapters []sharedAdapterInfo
		if policy.CompactNative {
			if policy.EnabledOption(optSharedAdapters) {
				adapters = make([]sharedAdapterInfo, 0, countHostAdaptersAMD64(hostAdapters))
			} else {
				adapterTails = make([]adapterTailInfo, 0, countHostAdaptersAMD64(hostAdapters))
			}
		}
		var trapBodyCluster sharedTrapBodyClusterAMD64
		relocArena := make([]callReloc, 0, relocCap)
		var hints funcHintView
		var waveGroups [][]int
		var funcWave []uint32
		var callsImport []bool
		var waveClobberOut []irCalleeClobber
		var calleeReturnFacts []analysis.ReturnFact
		var waveReturnOut []analysis.ReturnFact
		if waveClobberSummaryEnabledAMD64 && !policy.CompactNative && literalOffsets == nil && n > 1 && n <= 512 && opts.GCFrameRoots == nil && !opts.Profile && !opts.SourceMaps && !opts.UnwindMaps {
			var initClobbers []irCalleeClobber
			waveGroups, funcWave, callsImport, initClobbers = buildModuleSCCWavesAMD64(m, allHints, hostAdapters, inlineTargets)
			if len(waveGroups) > 1 {
				if sc.calleeClobbers == nil {
					sc.calleeClobbers = make([]irCalleeClobber, n)
				}
				for idx := range initClobbers {
					if initClobbers[idx].GlobalsValid && !sc.calleeClobbers[idx].GlobalsValid {
						sc.calleeClobbers[idx].WrittenGlobals = initClobbers[idx].WrittenGlobals
						sc.calleeClobbers[idx].WritesHighGlobal = initClobbers[idx].WritesHighGlobal
						sc.calleeClobbers[idx].GlobalsValid = true
					}
				}
				waveClobberOut = make([]irCalleeClobber, n)
				calleeReturnFacts = make([]analysis.ReturnFact, n)
				waveReturnOut = make([]analysis.ReturnFact, n)
			} else {
				waveGroups = nil
			}
		}
		emitFunc := func(i int, recordClobber bool, myWave uint32) error {
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = &CodegenStats{RecordAdapterUnwind: profileEnabled && opts.Profile && opts.UnwindMaps, RecordUnwind: profileEnabled && opts.Profile && opts.UnwindMaps, RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
				ms.Funcs[i] = st
			}
			if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
				st.peep("inline-dead-body")
				if literalOffsets != nil {
					literalOffsets[i+1] = uint32(len(literalWords))
				}
				return nil
			}
			// Align and reserve before lowering so the assembler can emit straight
			// into the module-owned image. If an unusually large function outgrows
			// the mapping tail, CommitTail rejects the detached slice and Append
			// preserves the old capacity-underestimate fallback.
			if pad := functionStartPadding(len(codeBuffer.Bytes()), len(m.Code[i].BodyBytes), hostAdapters[i], allHints[i], policy); pad != 0 {
				if err := codeBuffer.AppendZeros(pad); err != nil {
					return fmt.Errorf("amd64: grow code image: %w", err)
				}
			}
			code := codeBuffer.Bytes()
			entry[i] = len(code)
			tailCap := asmTailCapacityAMD64(len(m.Code[i].BodyBytes), policy)
			tail, err := codeBuffer.AppendTail(tailCap)
			if err != nil {
				return fmt.Errorf("amd64: grow code image: %w", err)
			}
			sc.asm.B = tail
			sc.asm.Rel32Sites = nil
			sc.rel32TailBound = false
			sc.localRefs.Sites = nil
			sc.localRefTailBound = false
			sc.lastReturnFact = analysis.ReturnFact{}
			hints = hintSidecar.viewAt(allHints[i], i)
			fnCode, rl, internalOff, err := compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, moduleHasSIMD, modGlobals, &hints, immutableTables, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions, opts.GCFrameRoots.Function(i), st, inlineTargets, sc, referenceWrapperTargets, opts.Codegen.Module.GCBodyViews)
			if err != nil {
				return fmt.Errorf("amd64: function %d: %w", i, err)
			}
			if recordClobber {
				recordAMD64ClobberSummaryInto(i, rl, allHints[i], callsImport[i], sc.lastRailIRClobber, sc.calleeSavedGP, sc.calleeSavedFP, sc.calleeClobbers, waveClobberOut, myWave, funcWave)
				if sc.lastReturnFact.Flags != 0 {
					waveReturnOut[i] = sc.lastReturnFact
				}
			}
			requiresBMI2 = requiresBMI2 || sc.asm.UsesBMI2
			requiresBitCount |= sc.asm.BitCountState >> 4
			usedAMD64Features |= sc.usedAMD64Features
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
			if sc.directPrepared {
				directPrepared = markDirectPrepared(directPrepared, n, i)
			}

			gcHelperUses |= sc.fnState.gcHelperUses
			atomicHelperUses |= sc.fnState.atomicHelperUses
			if gcInductionReductionsEnabled && sc.fnState.gcDeadBatchLayout != 0 {
				if gcDeadBatchLayouts == nil {
					gcDeadBatchLayouts = make([]uint64, n)
				}
				gcDeadBatchLayouts[i] = sc.fnState.gcDeadBatchLayout
			}
			if gcInductionReductionsEnabled && sc.fnState.gcI31Induction {
				gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
			}
			if gcInductionReductionsEnabled && sc.fnState.gcReducedBounded {
				gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
			}
			if sc.directPreparedBounded {
				directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
			}
			relocStart := len(relocArena)
			relocArena = append(relocArena, rl...)
			relocs[i] = relocArena[relocStart:]
			if literalOffsets != nil {
				literalWords = append(literalWords, sc.fnState.literalWords...)
				if uint64(len(literalWords)) > math.MaxUint32 {
					return fmt.Errorf("amd64: module literal metadata exceeds uint32")
				}
				literalOffsets[i+1] = uint32(len(literalWords))
			}
			if policy.EnabledOption(optSharedTrapBody) && policy.CompactNative {
				fnCode = trapBodyCluster.shareFunction(hostAdapters[i], codeBuffer.Bytes(), fnCode, entry[i], sc.fnState.sharedTrapBodyInfoAMD64(), st)
			}
			if !codeBuffer.CommitTail(fnCode) {
				if err := codeBuffer.Append(fnCode); err != nil {
					return fmt.Errorf("amd64: grow code image: %w", err)
				}
			}
			codeBuffer.ReclaimStagingPrefix()
			if !pressureDone && opts.MemoryPressure != nil && len(codeBuffer.Bytes()) >= pressureAt {
				pressureDone = true
				opts.MemoryPressure()
			}
			return nil
		}
		if len(waveGroups) > 1 {
			for w, grp := range waveGroups {
				if w > 0 {
					sc.calleeReturnFacts = calleeReturnFacts
				}
				record := w < len(waveGroups)-1
				for _, i := range grp {
					if err := emitFunc(i, record, uint32(w)); err != nil {
						return nil, err
					}
				}
				if record {
					for _, idx := range grp {
						if waveClobberOut[idx].Valid {
							sc.calleeClobbers[idx] = waveClobberOut[idx]
						}
						if waveReturnOut[idx].Flags != 0 {
							calleeReturnFacts[idx] = waveReturnOut[idx]
						}
					}
				}
			}
		} else {
			for i := range m.Code {
				if err := emitFunc(i, false, 0); err != nil {
					return nil, err
				}
			}
		}
		sharedAdapterBytes := 0
		if adapters != nil {
			sharedAdapterBytes, err = shareAdaptersCodeBufferAMD64(codeBuffer, entry, internalEntry, relocs, literalWords, literalOffsets, adapters, opts.GCFrameRoots, ms)
			if err != nil {
				return nil, err
			}
		} else if adapterTails != nil {
			sharedAdapterBytes, err = shareAdapterTailsCodeBufferAMD64(codeBuffer, entry, internalEntry, relocs, literalWords, literalOffsets, adapterTails, opts.GCFrameRoots, ms)
			if err != nil {
				return nil, err
			}
		}
		if err := finalizeOmittedInlineEntriesAMD64(entry, internalEntry, relocs, hostAdapters, inlineTargets); err != nil {
			return nil, err
		}
		functionsEnd := len(codeBuffer.Bytes()) - sharedAdapterBytes
		literalCode, moduleLiterals := buildModuleLiteralIsland(literalWords, literalOffsets)
		literalBase := -1
		if len(literalCode) != 0 {
			literalBase = len(codeBuffer.Bytes())
			if err := codeBuffer.Append(literalCode); err != nil {
				return nil, fmt.Errorf("amd64: append literal island: %w", err)
			}
		}
		// Append one module-owned cold leaf island after every function, then patch
		// ordinary calls and shared-stub calls in one deterministic pass.
		var stubCode []byte
		var stubOffsets [gcSharedStubMax]int
		if buildfeatures.GC != 0 {
			stubCode, stubOffsets = buildModuleGCSharedStubs(relocs)
		}
		stubBase := -1
		if len(stubCode) != 0 {
			if pad := (16 - len(codeBuffer.Bytes())%16) % 16; pad != 0 {
				if err := codeBuffer.AppendZeros(pad); err != nil {
					return nil, fmt.Errorf("amd64: grow GC stub island: %w", err)
				}
			}
			stubBase = len(codeBuffer.Bytes())
			if err := codeBuffer.Append(stubCode); err != nil {
				return nil, fmt.Errorf("amd64: append GC stub island: %w", err)
			}
			if diagnosticsEnabled && ms != nil {
				ms.GCSharedStubBytes = len(stubCode)
				ms.GCSharedStubs = countGCSharedStubBodies(stubOffsets)
				ms.GCSharedStubCallSites = countGCSharedStubRelocs(relocs)
			}
		}
		code := codeBuffer.Bytes()
		mappedBytes := 0
		if !opts.DeferCodeMapping {
			mappedBytes = len(codeBuffer.Mapping())
		}
		finalizeModuleNativeSizeAMD64(ms, len(code), functionsEnd, len(literalCode), mappedBytes)
		if profileEnabled && opts.Profile {
			recordProfileRegions(ms, entry, importedFuncs, len(code), functionsEnd, sharedAdapterBytes, literalBase, len(literalCode), stubBase, len(stubCode))
		}
		if err := patchModuleRelocs(code, entry, internalEntry, relocs, stubBase, stubOffsets); err != nil {
			return nil, err
		}
		if err := patchModuleLiteralRelocs(code, entry, literalWords, literalOffsets, literalBase, moduleLiterals); err != nil {
			return nil, err
		}
		directPreparedBounded = resolveBoundedPreparedEntries(m, directPreparedBounded, allHints, relocs, immutableTables)
		if gcInductionReductionsEnabled {
			directPreparedBounded = mergeGCReducedBounds(directPreparedBounded, gcReducedBounded)
		}
		directPrepared = retainResolvedPreparedCallers(directPrepared, directPreparedBounded, allHints)
		ms.setNodeScratchStats(sc)
		ms.finalizeCompileResourceStats()
		if diagnosticsEnabled && explainEnabled && ms != nil {
			fmt.Fprint(os.Stderr, ms.String())
		}
		compiled := &amd64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, Code: code, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: allTablesPreparedIsolated(immutableTables), RequiredAMD64Features: combinedAMD64Requirements(usedAMD64Features, requiresBMI2, requiresBitCount), RequiresBMI2: requiresBMI2, RequiresBitCount: requiresBitCount, RequiresAVX2: usedAMD64Features.Has(shared.AMD64AVX2), RequiresAVX512: usedAMD64Features.Has(shared.AMD64AVX512)}
		if !opts.DeferCodeMapping || codeBuffer.IsStaging() {
			keepCodeBuffer = true
			compiled.CodeImage = codeBuffer
		}
		return compiled, nil
	}

	return compileModuleParallel(m, opts, workers, codeCap, totalBody, entry, internalEntry, relocs, literalOffsets, allHints, hintSidecar, immutableTables, modGlobals, hostAdapters, referenceWrapperTargets, inlineTargets, moduleTypes, policy, ms, guardMode, boundsFacts, moduleHasSIMD, importedFuncs)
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
func compileModuleParallel(m *wasm.Module, opts CompileOptions, workers, codeCap, totalBody int, entry, internalEntry []int, relocs [][]callReloc, literalOffsets []uint32, allHints []funcHints, hintSidecar funcHintSidecar, immutableTables []immutableTableHint, modGlobals []moduleGlobalPin, hostAdapters, referenceWrapperTargets []bool, inlineTargets inlineTargetTable, moduleTypes moduleTypeCache, policy CodegenPolicy, ms *ModuleStats, guardMode, boundsFacts, moduleHasSIMD bool, importedFuncs int) (*amd64.CompiledModule, error) {
	n := len(m.Code)
	// Parallel codegen starts only after every module-wide decision is complete.
	// Each function has a deterministic stats destination, and each worker owns all
	// mutable compiler state plus an append-only arena for completed function code.
	if diagnosticsEnabled && ms != nil {
		for i := range m.Code {
			ms.Funcs[i] = &CodegenStats{RecordAdapterUnwind: profileEnabled && opts.Profile && opts.UnwindMaps, RecordUnwind: profileEnabled && opts.Profile && opts.UnwindMaps, RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
		}
	}
	states := make([]workerState, workers)
	arenaCap := (codeCap + workers - 1) / workers
	if symbolicLocalSlotPackingPolicy(policy) {
		arenaCap += amd64.LocalRefScratchSize(maxAMD64LocalRefSites)
	}
	expandedLowering := expandedStackLowering(opts, policy)
	stackCap := workerStackArenaCap(m, allHints, inlineTargets, expandedLowering)
	ctrlCap := workerControlFrameCap(m, allHints)
	localCap := parallelLocalScratchCapacity(allHints, inlineTargets, hostAdapters)
	pressureAt := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	taskDirectCalls := taskDirectCallModule(m, opts, allHints)
	v6GCABI := opts.GCV6ABI
	calleeSavedGP, calleeSavedFP := moduleCalleeSavedMasks(m, opts, policy, allHints, modGlobals, guardMode)
	calleeClobbers := buildAMD64CalleeClobbers(m, allHints, calleeSavedGP)
	var waveGroups [][]int
	var funcWave []uint32
	var callsImport []bool
	if waveClobberSummaryEnabledAMD64 && !policy.CompactNative {
		var initClobbers []irCalleeClobber
		waveGroups, funcWave, callsImport, initClobbers = buildModuleSCCWavesAMD64(m, allHints, hostAdapters, inlineTargets)
		if len(waveGroups) > 1 && calleeClobbers == nil {
			calleeClobbers = make([]irCalleeClobber, n)
		}
		for i := range initClobbers {
			if initClobbers[i].GlobalsValid && !calleeClobbers[i].GlobalsValid {
				calleeClobbers[i].WrittenGlobals = initClobbers[i].WrittenGlobals
				calleeClobbers[i].WritesHighGlobal = initClobbers[i].WritesHighGlobal
				calleeClobbers[i].GlobalsValid = true
			}
		}
	}
	var waveClobberOut []irCalleeClobber
	if len(waveGroups) > 1 {
		waveClobberOut = make([]irCalleeClobber, n)
	}
	var pressureBytes atomic.Int64
	tierPlan := planAMD64ModuleTiers(m, allHints, hostAdapters, len(hintSidecar.startGlobalConsts) > 0)
	var pressureOnce sync.Once
	for i := range states {
		states[i] = workerState{scratch: newCompileScratch(stackCap), arena: make([]byte, 0, arenaCap)}
		states[i].scratch.mappedOperands = shouldMapOperands(totalBody)
		states[i].scratch.taskDirectCalls = taskDirectCalls
		states[i].scratch.v6GCABI = v6GCABI
		states[i].scratch.calleeSavedGP = calleeSavedGP
		states[i].scratch.calleeSavedFP = calleeSavedFP
		states[i].scratch.calleeClobbers = calleeClobbers
		states[i].scratch.privateGlobalOwner = hintSidecar.privateGlobalOwner
		states[i].scratch.globalInitOnlyWriter = hintSidecar.globalInitOnlyWriter
		states[i].scratch.startGlobalConsts = hintSidecar.startGlobalConsts
		states[i].scratch.startReachable = hintSidecar.startReachable
		states[i].scratch.startFuncIdx = hintSidecar.startFuncIdx
		states[i].scratch.tierPlan = &tierPlan
		if regallocCheckEnabled {
			shared.PrepareSourceWorker(&states[i].scratch.scalar, i, workers)
		}
		states[i].scratch.amd64Features = opts.AMD64Features
		states[i].scratch.asm.BitCountState = opts.BitCountFeatures & 0x07
		states[i].scratch.policy = policy
		states[i].scratch.classifier = classifier
		states[i].scratch.moduleTypes = moduleTypes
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
	if regallocCheckEnabled {
		srcCtx := codegen.SourceContextFor(opts.Codegen, m)
		for workerID := range states {
			shared.SetSourceContext(&states[workerID].scratch.scalar, srcCtx)
		}
	}
	// Capture the shared context once; each worker still owns its scratch.
	runWaveWorker := func(workerID int, indices []int, recordClobber bool, myWave uint32) {
		ws := &states[workerID]
		for {
			pos := int(work.next.Add(1) - 1)
			var i int
			if indices != nil {
				if pos >= len(indices) {
					return
				}
				i = indices[pos]
			} else {
				if pos >= n {
					return
				}
				i = pos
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
			arenaTail := ws.arena[len(ws.arena):cap(ws.arena)]
			ws.scratch.rel32TailBound = false
			ws.scratch.localRefTailBound = false
			if compactNativePolicy(policy) {
				ws.scratch.asm.Rel32Sites = nil
				n := amd64.Rel32ScratchSize(finalizerRel32Limit(policy))
				if len(arenaTail) >= n && ws.scratch.asm.BindRel32Storage(arenaTail[:n], finalizerRel32Limit(policy)) {
					ws.scratch.rel32TailBound = true
					arenaTail = arenaTail[n:]
				}
			}
			if symbolicLocalSlotPackingPolicy(policy) {
				ws.scratch.localRefs.Sites = nil
				n := amd64.LocalRefScratchSize(maxAMD64LocalRefSites)
				if len(arenaTail) >= n && ws.scratch.localRefs.BindStorage(arenaTail[:n], maxAMD64LocalRefSites) {
					ws.scratch.localRefTailBound = true
				}
			}
			hints := hintSidecar.viewAt(allHints[i], i)
			fnCode, rl, internalOff, err := compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, moduleHasSIMD, modGlobals, &hints, immutableTables, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions, opts.GCFrameRoots.Function(i), st, inlineTargets, ws.scratch, referenceWrapperTargets, opts.Codegen.Module.GCBodyViews)
			if err != nil {
				work.failures.Record(i, err)
				continue
			}
			if recordClobber {
				recordAMD64ClobberSummaryInto(i, rl, allHints[i], callsImport[i], ws.scratch.lastRailIRClobber, calleeSavedGP, calleeSavedFP, calleeClobbers, waveClobberOut, myWave, funcWave)
			}
			start := len(ws.arena)
			compactStart, compactEnd, codeOK := compactFuncResultRange(start, len(fnCode))
			literalStart := len(ws.literals)
			compactLiteralStart, compactLiteralEnd, literalOK := compactFuncResultRange(literalStart, len(ws.scratch.fnState.literalWords))
			bodyBytes, bodyOK := compactFuncResultValue(len(m.Code[i].BodyBytes))
			compactInternalOff, internalOK := compactFuncResultValue(internalOff)
			if !codeOK || !literalOK || !bodyOK || !internalOK {
				work.failures.Record(i, fmt.Errorf("amd64: parallel function metadata exceeds 32-bit range"))
				continue
			}
			relocStart := len(ws.relocs)
			compactRelocStart, compactRelocEnd, relocOK := compactFuncResultRange(relocStart, len(rl))
			if !relocOK {
				work.failures.Record(i, fmt.Errorf("amd64: parallel worker relocations exceed 32-bit range"))
				continue
			}
			ws.relocs = append(ws.relocs, rl...)
			ws.usesBMI2 = ws.usesBMI2 || ws.scratch.asm.UsesBMI2
			ws.usesBitCount |= ws.scratch.asm.BitCountState >> 4
			ws.usedAMD64Features |= ws.scratch.usedAMD64Features
			ws.arena = append(ws.arena, fnCode...)
			flags := boolFlag(hostAdapters[i], layoutHostAdapter) | boolFlag(hints.flags.has(hintHasLoop), layoutHasLoop) |
				boolFlag(hints.flags.has(hintHasCall), layoutHasCall) | boolFlag(hints.flags.has(hintCallsSelf), layoutCallsSelf) | boolFlag(hints.flags.has(hintHasTailCall), layoutHasTailCall) |
				boolFlag(ws.scratch.directPrepared, layoutDirectPrepared) | boolFlag(ws.scratch.directPreparedBounded, layoutDirectPreparedBounded)
			ws.literals = append(ws.literals, ws.scratch.fnState.literalWords...)

			if gcInductionReductionsEnabled && ws.scratch.fnState.gcI31Induction {
				if ws.gcI31Inductions == nil {
					ws.gcI31Inductions = make(map[int]bool)
				}
				ws.gcI31Inductions[i] = true
			}
			if layout := ws.scratch.fnState.gcDeadBatchLayout; gcInductionReductionsEnabled && layout != 0 {
				if ws.gcDeadBatchLayouts == nil {
					ws.gcDeadBatchLayouts = make(map[int]uint64)
				}
				ws.gcDeadBatchLayouts[i] = layout
			}
			result := funcResult{gcReducedBounded: gcInductionReductionsEnabled && ws.scratch.fnState.gcReducedBounded, worker: uint32(workerID), start: compactStart, end: compactEnd, relocStart: compactRelocStart, relocEnd: compactRelocEnd, internalOff: compactInternalOff, bodyBytes: bodyBytes, layoutFlags: flags, literalStart: compactLiteralStart, literalEnd: compactLiteralEnd}
			if policy.CompactNative {
				if policy.EnabledOption(optSharedAdapters) {
					info := ws.scratch.fnState.sharedAdapterInfo()
					result.adapterOff, result.adapterEnd = info.dispOff, info.endOff
				} else {
					info := ws.scratch.fnState.adapterTailInfo()
					result.adapterOff, result.adapterEnd = info.returnOff, info.endOff
				}
				if policy.EnabledOption(optSharedTrapBody) {
					result.trapBody = ws.scratch.fnState.sharedTrapBodyInfoAMD64()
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
	runWave := func(indices []int, recordClobber bool, myWave uint32) {
		work.next.Store(0)
		var wg sync.WaitGroup
		wg.Add(workers)
		for workerID := range states {
			go func(id int) {
				defer wg.Done()
				runWaveWorker(id, indices, recordClobber, myWave)
			}(workerID)
		}
		wg.Wait()
	}
	if len(waveGroups) > 1 {
		for w, grp := range waveGroups {
			if len(grp) == 0 {
				continue
			}
			if w > 0 {
				for workerID := range states {
					states[workerID].scratch.calleeClobbers = calleeClobbers
				}
			}
			record := w < len(waveGroups)-1
			runWave(grp, record, uint32(w))
			if record {
				for _, idx := range grp {
					if waveClobberOut[idx].Valid {
						calleeClobbers[idx] = waveClobberOut[idx]
					}
				}
			}
		}
	} else {
		runWave(nil, false, 0)
	}
	for workerID := range states {
		ws := &states[workerID]
		ws.scratch.finishControlWorker()
		ws.scratch.finishStackWorker()
		ws.scratchStats = workerScratchStats(ws.scratch)
		ws.scratch = nil
	}

	// Error selection is by function index, never by wall-clock completion order.
	if i, err := work.failures.Result(); err != nil {
		return nil, fmt.Errorf("amd64: function %d: %w", i, err)
	}

	// Join in original function order so layout, alignment, entry metadata, and
	// relocation patching are byte-for-byte identical to the serial compiler.
	if !policy.CompactNative {
		// Worker bodies are complete. Do not reserve the original Wasm expansion
		// estimate a second time when it substantially exceeds native output.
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
	var literalWords []uint64
	var directPrepared, directPreparedBounded, gcReducedBounded, gcI31Inductions []uint64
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
			adapters = make([]sharedAdapterInfo, 0, countHostAdaptersAMD64(hostAdapters))
		} else {
			adapterTails = make([]adapterTailInfo, 0, countHostAdaptersAMD64(hostAdapters))
		}
	}
	var trapBodyCluster sharedTrapBodyClusterAMD64
	for i := range results {
		r := &results[i]
		if r.layoutFlags&layoutOmitted != 0 {
			if literalOffsets != nil {
				literalOffsets[i+1] = uint32(len(literalWords))
			}
			continue
		}
		if pad := functionStartPaddingFlags(len(code), int(r.bodyBytes), r.layoutFlags, policy); pad != 0 {
			code = append(code, alignPad[:pad]...)
		}
		entry[i] = len(code)
		internalEntry[i] = len(code) + int(r.internalOff)
		if r.layoutFlags&layoutDirectPrepared != 0 {
			directPrepared = markDirectPrepared(directPrepared, n, i)
		}

		if layout := states[r.worker].gcDeadBatchLayouts[i]; gcInductionReductionsEnabled && layout != 0 {
			if gcDeadBatchLayouts == nil {
				gcDeadBatchLayouts = make([]uint64, n)
			}
			gcDeadBatchLayouts[i] = layout
		}
		if gcInductionReductionsEnabled && states[r.worker].gcI31Inductions[i] {
			gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
		}
		if gcInductionReductionsEnabled && r.gcReducedBounded {
			gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
		}
		if r.layoutFlags&layoutDirectPreparedBounded != 0 {
			directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
		}
		if adapterTails != nil && r.adapterOff != 0 {
			adapterTails = append(adapterTails, adapterTailInfo{function: uint32(i), returnOff: r.adapterOff, endOff: r.adapterEnd})
		}
		if adapters != nil && r.adapterEnd != 0 {
			adapters = append(adapters, sharedAdapterInfo{function: uint32(i), dispOff: r.adapterOff, endOff: r.adapterEnd})
		}
		if literalOffsets != nil {
			literalWords = append(literalWords, states[int(r.worker)].literals[int(r.literalStart):int(r.literalEnd)]...)
			if uint64(len(literalWords)) > math.MaxUint32 {
				return nil, fmt.Errorf("amd64: module literal metadata exceeds uint32")
			}
			literalOffsets[i+1] = uint32(len(literalWords))
		}
		fnCode := states[int(r.worker)].arena[int(r.start):int(r.end)]
		relocs[i] = states[int(r.worker)].relocs[int(r.relocStart):int(r.relocEnd)]
		if policy.EnabledOption(optSharedTrapBody) && policy.CompactNative {
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = ms.Funcs[i]
			}
			fnCode = trapBodyCluster.shareFunction(r.layoutFlags&layoutHostAdapter != 0, code, fnCode, entry[i], r.trapBody, st)
		}
		code = append(code, fnCode...)
	}
	sharedAdapterBytes := 0
	if adapters != nil {
		var err error
		code, sharedAdapterBytes, err = shareAdaptersAMD64(code, entry, internalEntry, relocs, literalWords, literalOffsets, adapters, opts.GCFrameRoots, ms)
		if err != nil {
			return nil, err
		}
	} else if adapterTails != nil {
		var err error
		code, sharedAdapterBytes, err = shareAdapterTailsAMD64(code, entry, internalEntry, relocs, literalWords, literalOffsets, adapterTails, opts.GCFrameRoots, ms)
		if err != nil {
			return nil, err
		}
	}
	if err := finalizeOmittedInlineEntriesAMD64(entry, internalEntry, relocs, hostAdapters, inlineTargets); err != nil {
		return nil, err
	}
	functionsEnd := len(code) - sharedAdapterBytes
	literalCode, moduleLiterals := buildModuleLiteralIsland(literalWords, literalOffsets)
	literalBase := -1
	if len(literalCode) != 0 {
		literalBase = len(code)
		code = append(code, literalCode...)
	}
	var stubCode []byte
	var stubOffsets [gcSharedStubMax]int
	if buildfeatures.GC != 0 {
		stubCode, stubOffsets = buildModuleGCSharedStubs(relocs)
	}
	stubBase := -1
	if len(stubCode) != 0 {
		if pad := (16 - len(code)%16) % 16; pad != 0 {
			code = append(code, alignPad[:pad]...)
		}
		stubBase = len(code)
		code = append(code, stubCode...)
		if diagnosticsEnabled && ms != nil {
			ms.GCSharedStubBytes = len(stubCode)
			ms.GCSharedStubs = countGCSharedStubBodies(stubOffsets)
			ms.GCSharedStubCallSites = countGCSharedStubRelocs(relocs)
		}
	}
	if err := patchModuleRelocs(code, entry, internalEntry, relocs, stubBase, stubOffsets); err != nil {
		return nil, err
	}
	if err := patchModuleLiteralRelocs(code, entry, literalWords, literalOffsets, literalBase, moduleLiterals); err != nil {
		return nil, err
	}
	directPreparedBounded = resolveBoundedPreparedEntries(m, directPreparedBounded, allHints, relocs, immutableTables)
	if gcInductionReductionsEnabled {
		directPreparedBounded = mergeGCReducedBounds(directPreparedBounded, gcReducedBounded)
	}
	directPrepared = retainResolvedPreparedCallers(directPrepared, directPreparedBounded, allHints)
	finalizeModuleNativeSizeAMD64(ms, len(code), functionsEnd, len(literalCode), 0)
	if profileEnabled && opts.Profile {
		recordProfileRegions(ms, entry, importedFuncs, len(code), functionsEnd, sharedAdapterBytes, literalBase, len(literalCode), stubBase, len(stubCode))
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
	requiresBMI2 := false
	var requiresBitCount uint8
	var usedAMD64Features shared.AMD64Features
	for i := range states {
		requiresBMI2 = requiresBMI2 || states[i].usesBMI2
		requiresBitCount |= states[i].usesBitCount
		usedAMD64Features |= states[i].usedAMD64Features
	}
	return &amd64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, Code: code, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: allTablesPreparedIsolated(immutableTables), RequiredAMD64Features: combinedAMD64Requirements(usedAMD64Features, requiresBMI2, requiresBitCount), RequiresBMI2: requiresBMI2, RequiresBitCount: requiresBitCount, RequiresAVX2: usedAMD64Features.Has(shared.AMD64AVX2), RequiresAVX512: usedAMD64Features.Has(shared.AMD64AVX512)}, nil
}

func allTablesPreparedIsolated(tables []immutableTableHint) bool {
	if len(tables) == 0 {
		return false
	}
	for i := range tables {
		if !tables[i].local {
			return false
		}
	}
	return true
}

func countGCSharedStubRelocs(relocs [][]callReloc) int {
	count := 0
	for i := range relocs {
		for _, reloc := range relocs[i] {
			if reloc.gcStub != gcSharedStubNone {
				count++
			}
		}
	}
	return count
}

func finalizeOmittedInlineEntriesAMD64(entry, internalEntry []int, relocs [][]callReloc, hostAdapters []bool, targets inlineTargetTable) error {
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
		return fmt.Errorf("amd64: every local function was marked as an omitted inline body")
	}
	for caller := range relocs {
		for _, rl := range relocs[caller] {
			target := int(rl.target)
			if rl.gcStub == gcSharedStubNone && rl.target != invalidCallRelocField && target < len(entry) && targets.omitStandaloneBody(target, hostAdapters[target]) {
				return fmt.Errorf("amd64: function %d retains relocation to omitted inline body %d", caller, rl.target)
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

func patchModuleRelocs(code []byte, entry, internalEntry []int, relocs [][]callReloc, stubBase int, stubOffsets [gcSharedStubMax]int) error {
	if len(entry) < len(relocs) {
		return fmt.Errorf("amd64: relocation entry table has %d functions, want at least %d", len(entry), len(relocs))
	}
	for i := range relocs {
		base := entry[i]
		if base < 0 || base > len(code) {
			return fmt.Errorf("amd64: invalid function %d entry %#x for %d-byte code image", i, base, len(code))
		}
		for _, rl := range relocs[i] {
			if rl.at == invalidCallRelocField || base > len(code)-4 || uint64(rl.at) > uint64(len(code)-base-4) {
				return fmt.Errorf("amd64: invalid relocation site %#x in function %d for %d-byte code image", rl.at, i, len(code))
			}
			site := base + int(rl.at)
			target := 0
			if rl.gcStub != gcSharedStubNone {
				if stubBase < 0 || stubBase > len(code) || rl.gcStub >= gcSharedStubMax || stubOffsets[rl.gcStub] < 0 || stubOffsets[rl.gcStub] > len(code)-stubBase {
					return fmt.Errorf("amd64: missing shared GC stub %d for function %d", rl.gcStub, i)
				}
				target = stubBase + stubOffsets[rl.gcStub]
			} else {
				targetIndex := int(rl.target)
				if rl.target == invalidCallRelocField || targetIndex >= len(entry) {
					return fmt.Errorf("amd64: invalid call relocation target %d for function %d", rl.target, i)
				}
				target = entry[targetIndex]
				if rl.internal {
					if targetIndex >= len(internalEntry) {
						return fmt.Errorf("amd64: missing internal entry for call relocation target %d in function %d", rl.target, i)
					}
					target = internalEntry[targetIndex] + int(rl.entryAdvance)
				}
				if target < 0 || target > len(code) {
					return fmt.Errorf("amd64: invalid call relocation target entry %#x for function %d", target, i)
				}
				if buildfeatures.TailCall != 0 && rl.internal && rl.tailEdge != 0 {
					end := len(code)
					if targetIndex+1 < len(entry) {
						end = entry[targetIndex+1]
					}
					target = localTailEntryTarget(code, target, end, rl.tailEdge)
				}
			}
			delta := int64(target) - int64(site+4)
			if delta < math.MinInt32 || delta > math.MaxInt32 {
				return fmt.Errorf("amd64: relocation from %#x to %#x exceeds rel32 range", site, target)
			}
			binary.LittleEndian.PutUint32(code[site:], uint32(int32(delta)))
		}
	}
	return nil
}

func finalizeModuleNativeSizeAMD64(ms *ModuleStats, codeLen, functionsEnd, moduleLiteralBytes, mappedBytes int) {
	if !diagnosticsEnabled || ms == nil {
		return
	}
	var native shared.NativeSizeReport
	var encoding amd64.EncodingStats
	native.TotalBytes = codeLen
	for _, fn := range ms.Funcs {
		if fn != nil {
			native.AddFunction(fn.NativeSize)
			encoding.Add(fn.Encoding)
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
	if native.LiteralPoolBytes != 0 {
		keys := make(map[literalKey]struct{}) // stats-only; ordinary compilation has nil ms
		for _, fn := range ms.Funcs {
			if fn == nil {
				continue
			}
			for _, key := range fn.literalKeys {
				keys[key] = struct{}{}
			}
		}
		for key := range keys {
			native.LiteralPoolUniqueBytes += int(key.size)
		}
		native.LiteralPoolDuplicateBytes = native.LiteralPoolBytes - native.LiteralPoolUniqueBytes
	}
	native.FunctionAlignmentBytes = functionsEnd - native.FunctionBytes
	if native.FunctionAlignmentBytes < 0 {
		native.FunctionAlignmentBytes = 0
	}
	native.ModuleOtherBytes = codeLen - functionsEnd
	if moduleLiteralBytes != 0 {
		native.LiteralPoolBytes = moduleLiteralBytes
		native.LiteralPoolUniqueBytes = moduleLiteralBytes
		native.LiteralPoolDuplicateBytes = 0
	}
	ms.NativeSize = native
	ms.Encoding = encoding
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
// allocator, like RBX (linMem) and R15 (memSize). Up to K of these are spent per
// module, chosen adaptively by pickModuleGlobals: the first is cheap, each extra
// one demands a much hotter global (it steals a pinned-local register from every
// function module-wide).
var moduleGlobalRegs = []Reg{R14, R13, R12}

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
func computeModuleHints(m *wasm.Module, nGlobals, importedFuncs int, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithPolicy(m, nGlobals, importedFuncs, gcTypeLayouts, gcStructHelpers, currentCodegenPolicy(), false)
}

func computeModuleHintsWithPolicy(m *wasm.Module, nGlobals, importedFuncs int, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, policy CodegenPolicy, detailedResidency bool) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, 1, gcTypeLayouts, gcStructHelpers, policy, detailedResidency, true)
}

func computeModuleHintsWithWorkersPolicy(m *wasm.Module, nGlobals, importedFuncs, workers int, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, policy CodegenPolicy) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, workers, gcTypeLayouts, gcStructHelpers, policy, false, true)
}

func computeModuleHintsWithWorkersResidencyPolicy(m *wasm.Module, nGlobals, importedFuncs, workers int, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, policy CodegenPolicy, detailedResidency, collectInlineCalls bool) ([]funcHints, funcHintSidecar, []int64, error) {
	n := len(m.Code)
	allHints := make([]funcHints, n)
	totalScores := 0
	intervalLocals := 0
	intervalFunctions := 0
	eventReserve := 0
	moduleHasTailCall := false
	moduleEH := m.TagCount() != 0
	storageModuleEH := moduleEH
	inlineHintBodyBytes := 0
	for i := range m.Code {
		if inlineHintBodyBytes < 64<<10 {
			inlineHintBodyBytes += min(64<<10, len(m.Code[i].BodyBytes))
		}
		ft, ok := m.LocalFuncType(i)
		if !ok {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: unknown function type", i)
		}
		count, err := countLocals(ft.Params, m.Code[i].Locals)
		if err != nil {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: %w", i, err)
		}
		intervalStorage := intervalRegionHintStorageEligible(policy.EnabledOption(optIntervalRegionPins), len(m.Code[i].BodyBytes), count, storageModuleEH)
		wideScores := policy.EnabledOption(optWideLocalPins) && count > 64 && count <= maxWideLocalPinsLocals && !storageModuleEH && len(gcTypeLayouts) == 0
		scoreCount := count
		if count > maxScoredLocals && !intervalStorage && !wideScores {
			scoreCount = maxScoredLocals
		}
		if scoreCount > int(^uint(0)>>1)-totalScores {
			return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint locals overflow")
		}
		allHints[i].localCount = uint16(count)
		allHints[i].setWideLocalScores(wideScores)
		allHints[i].flags.assign(hintIntervalRegionStorage, intervalStorage)
		totalScores += scoreCount
		if intervalStorage {
			if count > int(^uint(0)>>1)-intervalLocals {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint interval locals overflow")
			}
			intervalLocals += count
			intervalFunctions++
			if detailedResidency {
				eventReserve = max(eventReserve, min(shared.LocalEventInitialCapacity, len(m.Code[i].BodyBytes)/2))
			}
		}
	}
	if uint64(totalScores) > uint64(^uint32(0)) || uint64(intervalLocals) > uint64(^uint32(0)) {
		return nil, funcHintSidecar{}, nil, fmt.Errorf("function hint local sidecar exceeds 32-bit index capacity")
	}
	localScores := make([]uint32, totalScores)
	localLastGets := make([]uint32, intervalLocals)
	localEventMeta := make([]uint32, intervalFunctions*2)
	var residencyShadow []shared.ResidencyShadowEntry
	if detailedResidency {
		residencyShadow = make([]shared.ResidencyShadowEntry, intervalFunctions)
	}
	var sparseGlobals []shared.GlobalHint
	var loopIntConsts []loopIntConstHintEntry
	var inlineCaller *inlineCallerHints
	collectLoopIntConsts := policy.EnabledOption(optWideLoopIntConst)
	var agg []int64
	if nGlobals > 0 && n > 0 {
		agg = make([]int64, nGlobals)
	}
	memory64 := false
	if mt, ok := m.MemoryType(0); ok {
		memory64 = mt.Limits.Addr64
	}
	if !collectLoopIntConsts && parallelHintScanEligible(m, nGlobals, workers) {
		var parallelTail, parallelEH bool
		var err error
		sparseGlobals, parallelTail, parallelEH, err = scanModuleHintsParallel(m, nGlobals, importedFuncs, workers, memory64, gcTypeLayouts, gcStructHelpers, allHints, localScores, localLastGets, localEventMeta, residencyShadow, eventReserve, detailedResidency)
		if err != nil {
			return nil, funcHintSidecar{}, nil, err
		}
		moduleHasTailCall = moduleHasTailCall || parallelTail
		moduleEH = moduleEH || parallelEH
		for _, gh := range sparseGlobals {
			agg[gh.Index] += int64(gh.Score)
		}
	} else {
		if collectInlineCalls && policy.EnabledOption(optInline) && inlineHintBodyBytes >= 64<<10 {
			inlineCaller = newInlineCallerHints(n)
		}
		var sparseAccum shared.GlobalHintAccumulator
		var scanner byteBodyScanner
		eligibilityTracker := newGlobalEligibilityTracker(nGlobals)
		scoreAt := 0
		intervalAt := 0
		classifier := wasm.NewModuleInstructionClassifier(m, true)
		var localEvents shared.LocalEventTape
		if detailedResidency {
			localEvents.Events = make([]shared.LocalEvent, 0, eventReserve)
		}
		intervalEventAt := 0
		for i := range m.Code {
			nLocals := int(allHints[i].localCount)
			intervalStorage := allHints[i].flags.has(hintIntervalRegionStorage)
			scoreCount := retainedLocalScoreCount(allHints[i])
			sparseAccum.Reset(nGlobals)
			h := funcHintsWithStorage(localScores[scoreAt : scoreAt+scoreCount])
			h.nLocals = nLocals
			h.localCount = uint16(nLocals)
			h.setWideLocalScores(allHints[i].hasWideLocalScores())
			h.localStart = uint32(scoreAt)
			if intervalStorage {
				h.localLastGet = localLastGets[intervalAt : intervalAt+nLocals]
				if nLocals != 0 {
					h.lastGetStartPlus1 = uint32(intervalAt) + 1
				}
				intervalAt += nLocals
			}
			if intervalStorage {
				if detailedResidency {
					localEvents.Reset(shared.LocalEventLimit)
				} else {
					localEvents.ResetCountOnly(shared.LocalEventLimit)
				}
				h.localEvents = &localEvents
			}
			if len(m.Code[i].BodyBytes) != 0 && inlineCaller.begin() {
				h.inlineCaller = inlineCaller
			}
			h.inlineCallSites = allHints[i].inlineCallSites
			var err error
			var loopBits [2]int64
			var loopCount uint8
			h, loopBits, loopCount, err = scanner.scanFuncBodyWithLoopIntConsts(m.Code[i], nLocals, nGlobals, uint32(importedFuncs+i), h, &eligibilityTracker, memory64, m, &classifier, gcTypeLayouts, gcStructHelpers, allHints, importedFuncs, &sparseAccum, collectLoopIntConsts)
			if err != nil {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: %w", i, err)
			}
			if h.inlineCaller != nil {
				inlineCaller.finish(i)
			}
			h.inlineCallSites = allHints[i].inlineCallSites
			if intervalStorage {
				h.setLocalEventSummary(localEvents.Count(), localEvents.Overflow)
				localEventMeta[intervalEventAt*2] = h.localStart
				localEventMeta[intervalEventAt*2+1] = h.localEventMeta
				if detailedResidency {
					residencyShadow[intervalEventAt] = shared.ResidencyShadowEntry{LocalStart: h.localStart, Summary: summarizeHintResidency(&localEvents, nLocals)}
				}
				intervalEventAt++
			}
			h.flags.assign(hintIntervalRegionStorage, intervalStorage)
			if loopCount != 0 {
				loopIntConsts = append(loopIntConsts, loopIntConstHintEntry{function: uint32(i), bits: loopBits, count: loopCount})
			}
			scoreAt += scoreCount
			allHints[i] = h.funcHints
			moduleHasTailCall = moduleHasTailCall || h.flags.has(hintHasTailCall)
			moduleEH = moduleEH || h.flags.has(hintModuleEH)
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
	}
	// Propagate calledInLoop through small loop-called wrappers (e.g.
	// operator/method wrappers calling core runtime helpers like add/mul/cmp).
	// In eager compilation, cap at < 64 functions so large multi-function modules
	// do not pull dozens of cold non-loop helpers out of Level 1.
	if len(allHints) > 1 && len(allHints) < 64 {
		propClassifier := wasm.NewModuleInstructionClassifier(m, true)
		var propImm wasm.InstructionImmediate
		propHop := func(maxCallerBytes, maxCalleeBytes int) {
			var newlyMarked []int
			for i := range allHints {
				if !allHints[i].calledInLoop() || !allHints[i].flags.has(hintHasCall) {
					continue
				}
				body := m.Code[i].BodyBytes
				if len(body) == 0 || len(body) > maxCallerBytes || bytes.IndexByte(body, 0x10) < 0 {
					continue
				}
				r := wasm.NewReader(body)
				for r.HasNext() {
					op, err := r.Byte()
					if err != nil {
						break
					}
					if op == 0x10 {
						idx, err := r.U32()
						if err != nil {
							break
						}
						li := int(idx) - importedFuncs
						if li >= 0 && li < len(allHints) && !allHints[li].calledInLoop() {
							if maxCalleeBytes <= 0 || len(m.Code[li].BodyBytes) <= maxCalleeBytes {
								newlyMarked = append(newlyMarked, li)
							}
						}
						continue
					}
					if propClassifier.ClassifyInto(r, op, &propImm) != nil {
						break
					}
				}
			}
			for _, li := range newlyMarked {
				allHints[li].inlineCallSites |= 0x40
			}
		}
		propHop(512, 4096)
		propHop(2048, 512)
	}
	for i := range allHints {
		// Preserve only source tails that could otherwise gain the reference ABI.
		// Numeric and unsupported signatures retain their existing adapter policy.
		if !moduleEH && policy.EnabledOption(optRegABI) && (buildfeatures.ReferenceTypes != 0 && policy.EnabledOption(optDirectReferenceABI)) && allHints[i].flags.has(hintHasTailCall) {
			if ft, ok := m.LocalFuncType(i); ok && sigFitsDirectReferenceRegABI(ft) {
				allHints[i].inlineCallSites |= 0x80
			}
		}
		allHints[i].flags.assign(hintHasTailCall, moduleHasTailCall)
		allHints[i].flags.assign(hintModuleEH, moduleEH)
	}
	if buildfeatures.ExceptionHandling != 0 && moduleEH && !storageModuleEH {
		localScores = compactEHLocalScores(allHints, localScores)
		localLastGets = nil
		localEventMeta = nil
		residencyShadow = nil
	}
	if inlineCaller != nil && inlineCaller.disabled {
		inlineCaller = nil
	}
	privateGlobalOwner := computePrivateGlobalOwners(m, nGlobals, allHints, sparseGlobals)
	globalInitOnlyWriter := computeGlobalInitOnlyWriters(m, nGlobals, allHints, sparseGlobals)
	startGlobalConsts, startReachable, startFuncIdx := shared.ComputeStartGlobalConsts(m, globalInitOnlyWriter)
	return allHints, funcHintSidecar{inlineCaller: inlineCaller, localScore: localScores, localLastGet: localLastGets, localEventMeta: localEventMeta, sparseGlobals: sparseGlobals, residencyShadow: residencyShadow, loopIntConsts: loopIntConsts, privateGlobalOwner: privateGlobalOwner, globalInitOnlyWriter: globalInitOnlyWriter, startGlobalConsts: startGlobalConsts, startReachable: startReachable, startFuncIdx: startFuncIdx}, agg, nil
}

// summarizeHintResidency uses the same bounded event tape and planner for
// serial and parallel scans. Each worker owns its tape; output slots are
// assigned in function order before workers start.
func summarizeHintResidency(tape *shared.LocalEventTape, nLocals int) shared.ResidencyShadowSummary {
	return shared.PlanResidencyTransitionShadow(tape.Events, nLocals, maxIntervalRegionRegs, tape.Overflow)
}

const (
	minParallelHintBodyBytes     = 16 << 10
	maxParallelHintGlobalEntries = 1 << 18
)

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
	inline atomic.Uint32
	loop   atomic.Bool
	tail   atomic.Bool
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

func scanModuleHintsParallel(m *wasm.Module, nGlobals, importedFuncs, workers int, memory64 bool, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, allHints []funcHints, localScores, localLastGets []uint32, localEventMeta []uint32, residencyShadow []shared.ResidencyShadowEntry, eventReserve int, detailedResidency bool) (sparseGlobals []shared.GlobalHint, moduleHasTailCall, moduleEH bool, err error) {
	scoreAt, intervalAt := 0, 0
	for i := range allHints {
		h := &allHints[i]
		nLocals := int(h.localCount)
		h.localStart = uint32(scoreAt)
		if h.flags.has(hintIntervalRegionStorage) {
			if nLocals != 0 {
				h.lastGetStartPlus1 = uint32(intervalAt) + 1
			}
			intervalAt += nLocals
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
			h.setWideLocalScores(base.hasWideLocalScores())
			h.localStart = base.localStart
			h.lastGetStartPlus1 = base.lastGetStartPlus1
			h.flags.assign(hintIntervalRegionStorage, base.flags.has(hintIntervalRegionStorage))
			if base.lastGetStartPlus1 != 0 {
				lastGetStart := int(base.lastGetStartPlus1 - 1)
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
			h, scanErr := scanBodyBytesIntoMemory64WithModuleCalls(m.Code[i].BodyBytes, nLocals, nGlobals, uint32(importedFuncs+i), h, &state.elig, memory64, m, &state.classifier, gcTypeLayouts, gcStructHelpers, nil, calleeHints, importedFuncs, &state.globals)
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
					residencyShadow[event] = shared.ResidencyShadowEntry{LocalStart: h.localStart, Summary: summarizeHintResidency(&state.localEvents, nLocals)}
				}
			}
			allHints[i] = h.funcHints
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
		return nil, false, false, err
	}

	var totalGlobals uint64
	for i := range owners {
		totalGlobals += uint64(allHints[i].globalCount)
		if totalGlobals > uint64(^uint32(0)) || totalGlobals > uint64(^uint(0)>>1)/uint64(unsafe.Sizeof(shared.GlobalHint{})) {
			return nil, false, false, fmt.Errorf("function hint global sidecar exceeds 32-bit index capacity")
		}
	}
	// One destination allocation; use the serial accumulator's capacity contract.
	globalCapacity := shared.GlobalHintCapacity(int(totalGlobals))
	if uint64(globalCapacity) > uint64(^uint(0)>>1)/uint64(unsafe.Sizeof(shared.GlobalHint{})) {
		return nil, false, false, fmt.Errorf("function hint global sidecar exceeds addressable byte capacity")
	}
	if totalGlobals != 0 {
		sparseGlobals = make([]shared.GlobalHint, 0, globalCapacity)
	}
	for i := range allHints {
		r := owners[i]
		start := allHints[i].globalStart
		count := allHints[i].globalCount
		stateGlobals := states[r.worker].retained[start : start+count]
		allHints[i].globalStart = uint32(len(sparseGlobals))
		allHints[i].globalCount = uint32(len(stateGlobals))
		sparseGlobals = append(sparseGlobals, stateGlobals...)
		moduleHasTailCall = moduleHasTailCall || allHints[i].flags.has(hintHasTailCall)
		moduleEH = moduleEH || allHints[i].flags.has(hintModuleEH)
	}
	for i := range allHints {
		calls := &calleeHints[i]
		count := uint8(min(calls.inline.Load(), uint32(0x3f)))
		if calls.loop.Load() {
			count |= 0x40
		}
		if calls.tail.Load() {
			count |= 0x80
		}
		allHints[i].inlineCallSites = count
	}
	return sparseGlobals, moduleHasTailCall, moduleEH, nil
}

// compactEHLocalScores drops interval-only storage when a tagless try_table or
// throw makes the module-wide EH requirement visible during the fused body
// scan. This rare-path copy avoids adding a second body pass to ordinary
// modules while allowing the oversized transient backing to be collected.
func compactEHLocalScores(allHints []funcHints, scores []uint32) []uint32 {
	total := 0
	for i := range allHints {
		allHints[i].flags.assign(hintIntervalRegionStorage, false)
		allHints[i].setWideLocalScores(false)
		total += retainedLocalScoreCount(allHints[i])
		allHints[i].lastGetStartPlus1 = 0
	}
	if total == len(scores) {
		return scores
	}
	compact := make([]uint32, total)
	at := 0
	for i := range allHints {
		count := retainedLocalScoreCount(allHints[i])
		start := int(allHints[i].localStart)
		copy(compact[at:at+count], scores[start:start+count])
		allHints[i].localStart = uint32(at)
		at += count
	}
	return compact
}

// computeImmutableTableHints derives module-owned immutable-table proofs after
// the function scans have established whether any body mutates a table. The
// result is shared by all function compilations rather than copied into every
// retained function summary.
const (
	immutableTypeBlocked uint8 = 1 << iota
	immutableTypeSeen
)

func computeImmutableTableHints(m *wasm.Module, hints []funcHints, policy CodegenPolicy) []immutableTableHint {
	var out []immutableTableHint
	if m.TableCount() != 0 {
		out = make([]immutableTableHint, m.TableCount())
	}
	if !policy.EnabledOption(optImmutableTable) || m.ImportedTableCount() != 0 {
		return out
	}
	for _, h := range hints {
		if h.flags.has(hintMutatesTable) {
			return out
		}
	}
	imported := m.ImportedFuncCount()
	check := func(idx wasm.FuncIdx) bool { return int(idx) >= imported && int(idx)-imported < len(m.Code) }
	for i := range m.Tables {
		h := &out[i]
		h.local = true
		h.monomorphicTarget = -1
		if !policy.EnabledOption(optImmutableTableType) {
			h.proofState |= immutableTypeBlocked
		}
		if init := m.Tables[i].Init; init != nil {
			h.proofState |= immutableTypeBlocked
			ee, err := wasm.ParseElementExpr(*init)
			if err != nil || ee.HasGlobal || (!ee.Null && !check(wasm.FuncIdx(ee.FuncIndex))) {
				h.local = false
				continue
			}
			if !ee.Null {
				h.monomorphicTarget = int(ee.FuncIndex) - imported
			}
		}
	}
	for _, e := range m.Exports {
		if e.Index.Kind == wasm.ExternTable && int(e.Index.Index) < len(out) {
			out[e.Index.Index].local = false
		}
	}
	for _, e := range m.Elements {
		if e.Mode.Kind != wasm.ElemActive || int(e.Mode.Table) >= len(out) {
			continue
		}
		h := &out[e.Mode.Table]
		if !h.local {
			continue
		}
		if e.Kind.Kind != wasm.ElemFuncs {
			h.proofState |= immutableTypeBlocked
			h.monomorphicTarget = -2
			for _, expr := range e.Kind.Exprs {
				ee, err := wasm.ParseElementExpr(expr)
				if err != nil || ee.HasGlobal || (!ee.Null && !check(wasm.FuncIdx(ee.FuncIndex))) {
					h.local = false
					break
				}
			}
			continue
		}
		for _, idx := range e.Kind.Funcs {
			if !check(idx) {
				h.local = false
				break
			}
			target := int(idx) - imported
			if h.monomorphicTarget == -1 {
				h.monomorphicTarget = target
			} else if h.monomorphicTarget != target {
				h.monomorphicTarget = -2
			}
			if h.proofState&immutableTypeBlocked == 0 {
				ti, ok := m.FuncTypeIndex(uint32(idx))
				if !ok {
					h.proofState |= immutableTypeBlocked
					continue
				}
				if h.proofState&immutableTypeSeen != 0 && h.lastType == ti.Index {
					continue
				}
				key, ok := m.StructuralTypeKeyChecked(ti.Index)
				if !ok {
					h.proofState |= immutableTypeBlocked
					continue
				}
				if h.proofState&immutableTypeSeen == 0 {
					h.typeKey = key
					h.proofState |= immutableTypeSeen
				} else if key != h.typeKey {
					h.proofState |= immutableTypeBlocked
				}
				h.lastType = ti.Index
			}
		}
	}
	mayEscape := shared.LocalFuncRefsMayEscape(m)
	for i := range out {
		h := &out[i]
		if !h.local {
			*h = immutableTableHint{}
			continue
		}
		h.internalEntries = !mayEscape
		h.typed = h.proofState&immutableTypeBlocked == 0 && h.proofState&immutableTypeSeen != 0
		if !h.typed {
			h.typeKey = 0
		}
		if h.monomorphicTarget < 0 {
			h.monomorphicTarget = -1
		}
		h.proofState, h.lastType = 0, 0
	}
	return out
}

// immutableLocalTableTarget returns the sole local function stored in tableIdx,
// or -1 when entries may name different functions (or use expression forms the
// narrow specialization does not prove). The immutable-table preconditions are
// checked by computeImmutableTableHints before this helper is used.
func immutableLocalTableTarget(m *wasm.Module, tableIdx uint32) int {
	target := -1
	// A table initializer prefills every slot with its default element, so that
	// target is also a possible non-null entry (active elements below override
	// individual slots). Fold it into the monomorphic set; a non-ref.func/-ref.null
	// initializer we cannot prove disqualifies the direct-call specialization.
	if int(tableIdx) < len(m.Tables) && m.Tables[tableIdx].Init != nil {
		ee, err := wasm.ParseElementExpr(*m.Tables[tableIdx].Init)
		if err != nil {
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
		if uint32(e.Mode.Table) != tableIdx {
			continue
		}
		if e.Kind.Kind != wasm.ElemFuncs {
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

func moduleExportsTable(m *wasm.Module, tableIdx uint32) bool {
	for i := range m.Exports {
		if m.Exports[i].Index.Kind == wasm.ExternTable && uint32(m.Exports[i].Index.Index) == tableIdx {
			return true
		}
	}
	return false
}

// immutableLocalTableEntries proves that every statically installed non-null
// entry in tableIdx names a local function. With no table mutation/import/export,
// no host or cross-instance descriptor can subsequently enter the table.
func immutableLocalTableEntries(m *wasm.Module, tableIdx uint32) bool {
	if int(tableIdx) >= len(m.Tables) {
		return false
	}
	if init := m.Tables[tableIdx].Init; init != nil {
		ee, err := wasm.ParseElementExpr(*init)
		if err != nil || ee.HasGlobal || (!ee.Null && int(ee.FuncIndex) < m.ImportedFuncCount()) {
			return false
		}
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive || uint32(e.Mode.Table) != tableIdx {
			continue
		}
		switch e.Kind.Kind {
		case wasm.ElemFuncs:
			for _, idx := range e.Kind.Funcs {
				if int(idx) < m.ImportedFuncCount() || int(idx)-m.ImportedFuncCount() >= len(m.Code) {
					return false
				}
			}
		default:
			for _, expr := range e.Kind.Exprs {
				ee, err := wasm.ParseElementExpr(expr)
				if err != nil || ee.HasGlobal || (!ee.Null && (int(ee.FuncIndex) < m.ImportedFuncCount() || int(ee.FuncIndex)-m.ImportedFuncCount() >= len(m.Code))) {
					return false
				}
			}
		}
	}
	return true
}

// immutableLocalTableType returns the shared structural type key of every entry
// in tableIdx (and true) when the whole immutable table is uniformly typed, so
// the indirect-call type check can be elided. Returns (0, false) otherwise.
func immutableLocalTableType(m *wasm.Module, tableIdx uint32) (uint64, bool) {
	return immutableLocalTableTypeWithPolicy(m, tableIdx, currentCodegenPolicy())
}

func immutableLocalTableTypeWithPolicy(m *wasm.Module, tableIdx uint32, policy CodegenPolicy) (uint64, bool) {
	if !policy.EnabledOption(optImmutableTableType) || int(tableIdx) >= len(m.Tables) || m.Tables[tableIdx].Init != nil {
		return 0, false
	}
	var want uint64
	var lastType uint32
	found := false
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue // cannot reach the table without table.init, already excluded
		}
		if uint32(e.Mode.Table) != tableIdx {
			continue
		}
		if e.Kind.Kind != wasm.ElemFuncs {
			return 0, false
		}
		for _, idx := range e.Kind.Funcs {
			typeIdx, ok := m.FuncTypeIndex(uint32(idx))
			if !ok {
				return 0, false
			}
			if found && typeIdx.Index == lastType {
				continue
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
			lastType = typeIdx.Index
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
	minScore := 3 * loopWeight(1)
	// A global must clear extraBar (much higher than minScore) to justify a
	// SECOND or THIRD module-wide register: each extra reservation removes a
	// pinned-local register from every function, so it only pays off for a global
	// accessed dramatically more than a typical hot local. Empirically this pins
	// json-as's burst globals (g2/g4/g25 = 4603/1350/737 → K=3) while keeping
	// blake-as at K=1 (its 2nd/3rd globals score only ~125/98).
	extraBar := 50 * loopWeight(1)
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
	// On AMD64 only 4 callee-saved GP registers exist (R12..R15); pinning at most
	// 1 module global by default (typically the shadow stack pointer) preserves 3
	// callee-saved GP registers for hot functions and reduces spilling across the
	// module. WAGO_PIN_GLOBAL_K still allows overriding (0..len(moduleGlobalRegs)).
	limit := 1
	if len(moduleGlobalRegs) < limit {
		limit = len(moduleGlobalRegs)
	}
	if pinGlobalK >= 0 {
		limit = pinGlobalK
		if limit > len(moduleGlobalRegs) {
			limit = len(moduleGlobalRegs)
		}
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
// whole register file even after spillable values and optional pins are homed.
type regExhausted struct{ class string }

func (e regExhausted) Error() string {
	return fmt.Sprintf("no %s register available after spilling optional pins", e.class)
}

// Below this count, optional inlining can erase the only relocation and an
// eager arena reserve crosses too few target size classes to repay itself.
const minPreallocatedCallRelocs = 8

// compileFunc compiles one function exactly once. Optional local pins are
// pressure-spillable inside the attempt, so emitted work is never discarded.
func compileFunc(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTables []immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, custom map[uint32]CustomInstruction, gcFrameRoots *shared.GCFrameRootPlan, stats *CodegenStats, inlineTargets inlineTargetTable, sc *scratch, wrapperTargets []bool, bodyViews ...map[uint32]codegen.GCBodyView) (code []byte, relocs []callReloc, internalOff int, err error) {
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
	if sc != nil {
		sc.lastRailIRClobber = irCalleeClobber{}
	}
	moduleEH := hints.flags.has(hintModuleEH)
	pinLocals := !moduleEH
	if !pinLocals {
		// The bounded EH handler restores an older native frame directly. Keep
		// locals/globals canonical in memory until handler-state convergence is
		// generalized to pinned registers.
		modGlobals = nil
	}
	code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD, modGlobals, hints, immutableTables, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH, custom, gcFrameRoots, stats, pinLocals, inlineTargets, sc, wrapperTargets, bodyViews...)
	var exhausted regExhausted
	if pinLocals && errors.As(err, &exhausted) {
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
		if sc != nil {
			sc.lastRailIRClobber = irCalleeClobber{}
		}
		code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD, modGlobals, hints, immutableTables, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH, custom, gcFrameRoots, stats, false, inlineTargets, sc, wrapperTargets, bodyViews...)
	}
	if len(sc.stack.chunks) > 1 {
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
	return railcore.NewInternalCompilerError("amd64", index, offset, recovered)
}

// Finish the active attempt even if lowering panics. Until the active
// function takes ownership of the scratch, its state may still be stale.
func (sc *scratch) finishCompileAttempt(m *wasm.Module, index int, err *error) {
	var state *fn
	if sc.attemptActive {
		state = &sc.fnState
		sc.attemptActive = false
		sc.ctrl = state.ctrl
		sc.transient = state.transient
		sc.relocs = state.relocs
		sc.bodyReader = wasm.Reader{}
		if regallocCheckEnabled {
			state.checkEndLifetimes()
		}
	}
	if recovered := recover(); recovered != nil {
		if os.Getenv("WAGO_DEBUG_PANIC") == "1" {
			panic(recovered)
		}
		*err = state.compilerPanicError(m, index, recovered)
	}
}

func compileFuncAttempt(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTables []immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH bool, custom map[uint32]CustomInstruction, gcFrameRoots *shared.GCFrameRootPlan, stats *CodegenStats, pinLocals bool, inlineTargets inlineTargetTable, sc *scratch, wrapperTargets []bool, bodyViews ...map[uint32]codegen.GCBodyView) (code []byte, relocs []callReloc, internalOff int, err error) {
	sc.attemptActive = false
	defer sc.finishCompileAttempt(m, funcIdx, &err)

	ft, ok := m.LocalFuncType(funcIdx)
	if !ok {
		return nil, nil, 0, fmt.Errorf("unknown function type")
	}
	c := &m.Code[funcIdx]
	// Module hint construction already validated and counted the parameters and
	// local runs. Reuse that result.
	nLocals := hints.nLocals

	if pinLocals && railIREnabled && !sc.skipRailIR {
		if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
			m, funcIdx, c.BodyBytes, ft, nLocals,
			hostAdapter, guardMode, interruptible, modGlobals, hints,
			gcFrameRoots, gcStructHelpers, gcArrayHelpers, custom,
			inlineTargets, immutableTables, sc,
		); rErr == nil {
			return rCode, rRelocs, rInternal, nil
		}
	}

	sc.reset()
	if diagnosticsEnabled && stats != nil {
		sc.asm.EncodingStats = &stats.Encoding
	} else {
		sc.asm.EncodingStats = nil
	}
	sc.asm.Grow(asmCapForBody(len(c.BodyBytes)))
	if compactNativePolicy(sc.policy) {
		if hints.flags.has(hintHasLoop) && !loopCompactionEnabled || hints.flags.has(hintHasJumpTableData) && !jumpTableCompactionEnabled || len(custom) != 0 {
			// These are finalizer exclusions known before emission. Avoid
			// recording sites only to take identity.
			sc.asm.ResetRel32Recorder(0)
		} else if !sc.rel32TailBound && sc.asm.BindRel32Tail(finalizerRel32Limit(sc.policy)) {
			sc.rel32TailBound = true
		}
	}
	if symbolicLocalSlotPackingPolicy(sc.policy) && !sc.localRefTailBound && sc.asm.BindLocalRefTail(&sc.localRefs, maxAMD64LocalRefSites) {
		sc.localRefTailBound = true
	}
	globalIdx := m.ImportedFuncCount() + funcIdx
	f := &sc.fnState
	policy := sc.policy
	if !policy.Valid() {
		policy = currentCodegenPolicy()
	}
	sc.asm.CompactAccumulatorImmediates = compactAccumulatorImmediatePolicy(policy)
	localType, localSlot, locals, globalReg := f.localType, f.localSlot, f.locals, f.globalReg
	for _, g := range f.globalPinIndices[:f.nGlobalPins] {
		if int(g) < len(globalReg) {
			globalReg[g] = regNone
		}
	}
	mt0, _ := m.MemoryType(0)
	bmi2Rorx := policy.EnabledOption(optBMI2Rorx)
	if optsFeatures := sc.amd64Features; !optsFeatures.Has(shared.AMD64BMI2) {
		bmi2Rorx = false
	}
	// Preserve reusable buffers before zeroing in place. A whole populated fn
	// literal forces a large Go stack temporary for the self-referential slice
	// fields, even though the compiler state itself is already worker-owned.
	gcLocalTypes := f.gcLocalTypes
	*f = fn{}
	f.a, f.s, f.sc, f.m, f.ft, f.localRuns = sc.asm, sc.stack, sc, m, ft, c.Locals.Runs
	f.gcTypeLayouts, f.transient = gcTypeLayouts, sc.transient
	if len(bodyViews) > 0 {
		f.gcBodyViews = bodyViews[0]
	}
	f.globalIdx, f.traceFuncIdx, f.tracePCBase = globalIdx, uint32(globalIdx), c.LocalDeclBytes
	f.customInstructions = custom
	f.nParams, f.nLocals = len(ft.Params), nLocals
	f.localType, f.gcLocalTypes, f.localSlot, f.locals = localType, gcLocalTypes, localSlot, locals
	f.globalReg = globalReg[:0]
	f.guardMode, f.boundsFacts, f.interruptible = guardMode, boundsFacts, interruptible
	// With a single scheduler thread, cancellation cannot begin while a body
	// that never yields is running. Its prologue still checks pending traps.
	f.pollBeforeBodyOnly = interruptible && !coreruntime.NativeCancellationSchedulerAvailable() &&
		hints.flags.has(hintHasLoop) && !hints.flags.has(hintMutatesTable|hintModuleEH) &&
		(sc.taskDirectCalls || !hints.flags.has(hintHasCall|hintUsesBulkMem)) &&
		m.ImportedFuncCount() == 0 && m.MemCount() <= 1 && !mt0.Shared &&
		len(custom) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil && !syncHostCalls
	f.regMerge = policy.EnabledOption(optRegMerge) && !moduleEH
	f.globalCellReg, f.memSizeReg, f.moduleGlobalRegionalLease = regNone, regNone, regNone
	f.immutableTables, f.importBindings = immutableTables, importBindings
	f.stagedTailDescriptors = hints.flags.has(hintHasTailCall)
	f.stats, f.policy, f.gcFrameRoots = stats, policy, gcFrameRoots
	f.gcV6ABI = sc.v6GCABI
	f.calleeSavedGPMask = sc.calleeSavedGP
	f.calleeSavedFPMask = sc.calleeSavedFP
	f.calleeSavedABI = sc.calleeSavedGP != 0
	f.moduleEH, f.threadedMemory0 = moduleEH, mt0.Shared
	f.hasLoop, f.moduleHasSIMD = hints.flags.has(hintHasLoop), moduleHasSIMD
	f.compactLoopAlign32 = policy.EnabledOption(optCompactLoopAlign32) && len(c.BodyBytes) <= 64
	f.bmi2Rorx = bmi2Rorx
	f.gcSharedResolver, f.gcDeferResolver = hints.flags.has(hintGCSharedResolver), hints.flags.has(hintGCDeferredResolver)
	f.classifier = sc.classifier
	f.referenceWrapperTargets = wrapperTargets
	// Transfer pointer scratch ownership to the active function. Cached slice
	// headers must not keep detached backings alive when these buffers grow.
	sc.transient.tmpRoots = nil
	sc.transient.tmpBelow = nil
	sc.transient.tmpDeferred = nil
	sc.transient.tmpRootsWritten = 0
	sc.transient.tmpBelowWritten = 0
	sc.transient.tmpDeferredWritten = 0
	sc.attemptActive = true
	if f.nParams >= 64 {
		f.localWritten = ^uint64(0)
	} else if f.nParams != 0 {
		f.localWritten = 1<<f.nParams - 1
	}
	f.relocs = sc.relocs[:0]
	if count := int(hints.callRelocSiteCount()); count >= minPreallocatedCallRelocs && cap(f.relocs) < count {
		f.relocs = make([]callReloc, 0, count)
	}
	f.v128Pool = f.v128Pool[:0]
	f.poolSites = f.poolSites[:0]
	f.literalWords = f.literalWords[:0]
	if buildfeatures.ExceptionHandling != 0 && moduleEH {
		shape, err := ehFrameShape(sc, c.BodyBytes)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("function %d: %w", funcIdx, err)
		}
		f.ehTryCap, f.ehRootCap = shape.TryRecords, shape.RootRecords
	}
	f.syncHostCalls = syncHostCalls
	// These instruction classes always fail the scalar CFG proof. The existing
	// hint pass has already found them, so do not build and clear a proof graph
	// merely to reject an ordinary memory/SIMD/table-mutating body.
	hostCFGEligible := !hints.flags.has(hintTouchesMemory | hintHasSIMD | hintMutatesTable)
	f.dynamicHostFast = hostCFGEligible && f.opt(optDirectGoHostImport) && syncHostCalls && !f.moduleEH && shared.BoundedHostSegments(c.BodyBytes, uint32(m.ImportedFuncCount()))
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
	f.gcStructHelpers = gcStructHelpers
	f.gcArrayHelpers = gcArrayHelpers
	if f.threadedMemory0 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) || !guardMode && len(m.Memories) > 0 {
		f.memSizeReg = R15 // explicit bounds: R15 = memBytes for the whole module
	}
	if cap(f.localType) < nLocals {
		f.localType = make([]machineType, nLocals)
	} else {
		f.localType = f.localType[:nLocals]
	}
	// A dead local can still supply a live operand-stack reference. Preserve
	// its declared reference type independently of the compacted frame roots.
	f.gcLocalTypes = f.gcLocalTypes[:0]
	if gcFrameRoots != nil {
		words := (nLocals + 63) / 64
		if cap(f.gcLocalTypes) < words {
			f.gcLocalTypes = make([]uint64, words)
		} else {
			f.gcLocalTypes = f.gcLocalTypes[:words]
			clear(f.gcLocalTypes)
		}
	}
	isGCType := func(typ wasm.ValType) bool {
		if gcFrameRoots == nil || typ.Kind() != wasm.ValRef {
			return false
		}
		heap := typ.Ref().Heap()
		if heap.Kind() == wasm.HeapTypeIndex {
			index := heap.Type().Index
			if int(index) < len(gcTypeLayouts) && gcTypeLayouts[index].Type != nil {
				kind := gcTypeLayouts[index].Type.Comp.Kind
				return kind == wasm.CompStruct || kind == wasm.CompArray
			}
		}
		return gcFrameRefType(m, typ)
	}
	i := 0
	for _, p := range ft.Params {
		if isGCType(p) {
			f.gcLocalTypes[i/64] |= uint64(1) << uint(i%64)
		}
		f.localType[i] = mtOf(p)
		i++
	}
	for _, run := range c.Locals.Runs {
		gcRef := isGCType(run.Type)
		for k := 0; k < int(run.Count); k++ {
			if gcRef {
				f.gcLocalTypes[i/64] |= uint64(1) << uint(i%64)
			}
			f.localType[i] = mtOf(run.Type)
			i++
		}
	}

	if cap(f.localSlot) < nLocals {
		f.localSlot = make([]uint32, nLocals)
	} else {
		f.localSlot = f.localSlot[:nLocals]
	}
	// Call-free integer kernels benefit from a denser frame: two i32
	// locals share one 8-byte slot. Besides halving their footprint, this keeps
	// more RSP-relative accesses in x86's compact disp8 encoding. Structured
	// control flow uses the same typed local load/store helpers and is safe to
	// admit. Call argument staging selects local load width from the value type;
	// inline-only scratch locals remain naturally word-sized beyond the packed
	// caller region. EH/GC layouts remain deliberately boring. Tiny functions stay
	// on the old layout because their locals are normally register-homed and do not
	// repay a second layout mode.
	i32Locals := 0
	for _, mt := range f.localType {
		if mt == mtI32 {
			i32Locals++
		}
	}
	compactI32Frame := f.opt(optCompactI32Frame) && !moduleEH && gcFrameRoots == nil && i32Locals >= 2
	if compactI32Frame {
		f.stats.peep("compact-i32-frame")
	}
	localBytes := 0
	for i, mt := range f.localType {
		// Validation caps a function at 65,535 locals, so its pre-inline local
		// area fits exactly in the packed offset. Synthetic locals are checked
		// together below before code generation consumes any home.
		if compactI32Frame && mt == mtI32 {
			f.localSlot[i] = uint32(localBytes)
			localBytes += 4
			continue
		}
		localBytes = (localBytes + 7) &^ 7
		f.localSlot[i] = uint32(localBytes)
		localBytes += 8 * mt.stackSlots()
	}
	f.nLocalSlots = (localBytes + 7) / 8
	hasCall := hints.flags.has(hintHasCall)
	touchesMemory := hints.flags.has(hintTouchesMemory)
	if buildfeatures.TailCall != 0 && hasCall && !touchesMemory && hints.globalCount == 0 && nLocals <= 8 && len(c.BodyBytes) <= 256 && f.onlyLocalTailTransfers(c.BodyBytes) {
		f.localTailLeaf, hasCall = true, false
		if f.onlySelfTailTransfers(c.BodyBytes) {
			f.selfTailLoop, f.hasLoop = true, true
			f.stats.peep("tail-self-leaf")
		} else {
			f.stats.peep("tail-local-leaf")
		}
	}
	// Auto-inlining: collect the callees this caller will splice (before the pin
	// setup below, which the plan can influence). A spliced memory-touching callee
	// runs its linear-memory ops in THIS caller's frame, so fold it into
	// touchesMemory — otherwise the guard-page pin exclusion (which drops R9/R10/R11
	// from the pool for a memory-touching call-making function) would be skipped for
	// a caller whose own body never touched memory.
	var inlinePlan inlineCallerPlan
	if hasCall {
		var known bool
		inlinePlan, known = hints.inlineCaller.plan(hints.inlineCallerIndex, inlineTargets)
		if !known {
			inlinePlan = buildInlineCallerPlan(c, inlineTargets)
		}
	}
	inlinedCallees := inlinePlan.callees
	boundedSpecializedInline := inlinePlan.allCallsInline && len(inlinedCallees) != 0
	for _, target := range inlinedCallees {
		boundedSpecializedInline = boundedSpecializedInline && target.isI32AddConst()
	}
	if inlinePlanTouchesMemory(inlinedCallees) {
		touchesMemory = true
	}
	// Call-free hint propagation through inlining: when every direct call gets
	// spliced away (and inline targets are call-free leaves, so they add no call of
	// their own), the caller makes no native call after inlining. Plan its pins and
	// frame as a call-free function — aggressive pins, STACK_REG spill model off.
	// Exact-GC callers keep their source call classification: the caller plan
	// counts Wasm calls, while collecting GC helpers also need its call policy.
	if f.opt(optInlineCallFree) && hasCall && inlinePlan.allCallsInline && gcFrameRoots == nil {
		hasCall = false
		f.stats.peep("all-calls-inlined")
	}
	directReferenceABI := f.opt(optRegABI) && f.directReferenceRegABI(funcIdx, ft)
	regABI := f.opt(optRegABI) && (directReferenceABI || sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m)))
	if directReferenceABI && !hostAdapter {
		return nil, nil, 0, fmt.Errorf("amd64: direct reference target %d has no wrapper adapter", funcIdx)
	}
	if !f.threadedMemory0 && f.opt(optMemSizeRegionalLease) && f.memSizeReg != regNone && pinLocals && regABI &&
		hints.flags.has(hintIntervalRegionStorage) && !hasCall &&
		!hints.flags.has(hintHasControlFlow|hintUsesBulkMem) && len(inlinedCallees) == 0 {
		f.memSizeReg = regNone
		f.memSizeRegionalLease = true
		f.stats.peep("memsize-regional-lease")
	}
	f.moduleGlobalRegionalLease = selectModuleGlobalRegionalLease(
		f.opt(optModuleGlobalRegionLease), touchesMemory, pinLocals, regABI,
		hasCall, len(inlinedCallees), hints.flags, modGlobals, hints.sparseGlobals,
	)
	if f.moduleGlobalRegionalLease != regNone {
		f.moduleGlobalRegionalLeaseSlot = uint32(f.nLocalSlots)
		f.nLocalSlots++
		f.stats.peep("module-global-regional-lease")
	}
	// Ordinary register-ABI bodies never consume frResultsOff: adapters preserve
	// RCX below the internal frame and direct calls return in registers. Retain the
	// established header for tail transfer, EH, and GC-frame paths whose auxiliary
	// offset protocols still refer to that fixed layout.
	f.compactFrameHeader = regABI && !hints.flags.has(hintHasTailCall) && !moduleEH
	if f.compactFrameHeader && !f.prepareCompactGCFrameHeader(gcFrameRoots) {
		f.compactFrameHeader = false
	}
	if f.compactFrameHeader {
		f.stats.peep("frame-header-elide")
	}
	hasInlineTailLoop := false
	for _, t := range inlinedCallees {
		if t.tailLoop() {
			hasInlineTailLoop = true
			f.hasLoop = true
		}
	}
	if !f.localTailLeaf && !hasInlineTailLoop {
		f.scalarSummary = f.admitScalar(c)
	}
	if f.scalarSummary.Eligible {
		pinLocals = false
	} else {
		sc.ensureTargetStack()
	}
	gpPool := gpPinPool(sc.gpPinPoolStorage[:0], regABI, f.nParams, !hasCall, f.opt(optEntryArgPins))
	if f.cacheNativeImportTarget(regABI, importBindings) {
		f.nativeImportTargetCached = true
		gpPool = withoutReg(gpPool, R15)
		f.reserved = f.reserved.add(R15)
	}
	if compactLowPinEnabled && f.policy.CompactNative && !hasCall && !hints.flags.has(hintHasControlFlow) {
		preferPinReg(gpPool, RBP)
	}
	// Tiny prepared integer leaves can use a slimmer host trampoline when their
	// generated code is constrained to caller-saved GPRs. Reserve every Go
	// callee-saved allocatable register up front; RBX remains the explicit linMem
	// input. The body/local bounds keep any spill tradeoff away from larger code.
	// Register preservation is independent of scheduler admission. Keep this
	// allocation constraint when bounded entry is disabled; the finalizer drops
	// the direct-entry proof without changing the guest body.
	nativeHostDirect := hostCFGEligible && coreruntime.NativeScalarLeafSupported && f.opt(optNativeLeafHost) && m.ImportedFuncCount() == 1 && shared.BoundedNativeHostBody(c.BodyBytes, 1)
	directPrepared := !hasInlineTailLoop && !hasInlineTupleLoop(inlinedCallees) && f.opt(optPreparedDirectEntry) && regABI && (preparedDirectIntSig(ft) || preparedDirectFloatSupported && (preparedDirectFloatSig(ft) || preparedDirectMixedSig(ft))) && (!hasCall || hints.hasNonDirectCall() || nativeHostDirect) && !touchesMemory && len(modGlobals) == 0 && !moduleEH && (!hints.hasUnsupportedDynamicCall() || nativeHostDirect) &&
		(!hasCall || len(gcTypeLayouts) == 0 && !gcTypeSubtypingRefTest && !gcStructHelpers && !gcArrayHelpers && gcFrameRoots == nil) &&
		((m.ImportedFuncCount() == 0 && (m.MemCount() == 0 || !hasCall)) || nativeHostDirect) && len(c.BodyBytes) <= 96 && nLocals <= 8
	if directPrepared {
		for _, r := range [...]Reg{RBP, R12, R13, R14, R15} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
	}
	if moduleEH {
		// Staged EH carries the active handler in RBP. Keep it a module-wide
		// invariant across local and exact cross-instance calls rather than sharing
		// a mutable basedata slot between concurrent executions.
		gpPool = withoutReg(gpPool, RBP)
		f.reserved = f.reserved.add(RBP)
	}
	if f.gcV6ABI || gcStructHelpers || gcArrayHelpers {
		// Hard Invariant 1 (R14/g untouched) & Section 4.1 pinned GC regs:
		// R12 = CAGE_BASE, R13 = MUTATOR_CTX.
		for _, r := range [...]Reg{R12, R13, R14} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
	}
	if f.memSizeReg != regNone {
		gpPool = withoutReg(gpPool, f.memSizeReg) // R15 is the module-wide memBytes cache
		f.reserved = f.reserved.add(f.memSizeReg)
	} else if guardMode && hasCall && touchesMemory {
		// Guarded callers need transient capacity for address construction and
		// argument staging. Start from the historical pool without R9/R10, then
		// offer the qualified leases below under their fixed-scratch contracts.
		gpPool = withoutReg(withoutReg(gpPool, R9), R10)
		if !guardCallPinEnabled {
			gpPool = withoutReg(gpPool, R11)
		} else if guardSecondCallPinEnabled && (!regABI || f.nParams <= 4) &&
			!moduleEH && len(custom) == 0 && len(gcTypeLayouts) == 0 && !gcTypeSubtypingRefTest &&
			!gcStructHelpers && !gcArrayHelpers && gcFrameRoots == nil {
			// Preserve current homes, then offer a second argument-register pin.
			// Ordinary calls spill local homes before staging fixed R10 uses;
			// GC, EH, and custom lowering have separate scratch contracts.
			gpPool = append(gpPool, R10)
			// Inline callees do not propagate their scratch flags into the
			// caller hints. Keep R9 outside this conservative lease.
			if guardThirdCallPinEnabled && thirdCallPinEligible(hints.flags, len(inlinedCallees)) {
				gpPool = append(gpPool, R9)
			}
		}
	}
	for _, mg := range modGlobals {
		if mg.reg == f.moduleGlobalRegionalLease {
			continue
		}
		gpPool = withoutReg(gpPool, mg.reg) // module-pinned global registers
		f.reserved = f.reserved.add(mg.reg)
	}
	if f.calleeSavedABI && f.calleeSavedGPMask != 0 {
		var reordered [16]Reg
		rn := 0
		if hasCall {
			for _, r := range gpPool {
				if f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
			for _, r := range gpPool {
				if !f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
		} else {
			for _, r := range gpPool {
				if !f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
			for _, r := range gpPool {
				if f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
		}
		gpPool = append(gpPool[:0], reordered[:rn]...)
	}
	// Preserve the established pin budget for ordinary functions. Deep variable-
	// shift trees reserve a wider transient floor because every active local is
	// commonly borrowed by the tree; all other functions can relinquish a pin
	// lazily at the exact exhaustion point.
	maxPins := len(gpAlloc) - numScratchGP
	if f.memSizeReg != regNone {
		maxPins--
	}
	if hasCall && touchesMemory && !guardMode && maxPins > 4 {
		// Explicit bounds checks need two transient registers around memory-heavy
		// call staging in addition to x86's fixed scratch floor. With five or more
		// local pins, ripgrep's stable small-sort silently corrupted a pinned value
		// before a memcmp call and eventually cycled dlmalloc's free tree.
		maxPins = 4
	}
	if hints.hasDeepVariableShift() {
		maxPins = gpPinLimit(f.reserved, 9)
	}
	if f.calleeSavedABI && !hasCall {
		maxCallerPins := gpPinLimit(f.reserved.union(f.calleeSavedGPMask), numScratchGP)
		var filtered [16]Reg
		fnCount, csUsed := 0, 0
		for _, r := range gpPool {
			if f.calleeSavedGPMask.has(r) {
				filtered[fnCount] = r
				fnCount++
			} else if csUsed < maxCallerPins {
				filtered[fnCount] = r
				fnCount++
				csUsed++
			}
		}
		gpPool = append(gpPool[:0], filtered[:fnCount]...)
	}
	if len(gpPool) > maxPins {
		gpPool = gpPool[:maxPins]
	}
	if !pinLocals {
		gpPool = nil
	} else if nLocals > 64 {
		if hasCall && touchesMemory && !guardMode {
			gpPool = nil
		} else if len(gpPool) > 2 {
			// x86-64 has 16 GP registers; wide-local functions cap GP pins at 2
			// to preserve the transient floor while still allowing full XMM FP pins.
			gpPool = gpPool[:2]
		}
	}
	// Hot mutable-int globals share the GP pin pool with locals, holding their VALUE
	// in the register (WARP's model). In call-free functions any loop-accessed global
	// qualifies; in call-making functions only globals accessed inside a CALL-FREE
	// loop do — the spill/reload keeping the cell coherent then lands on the sparse
	// out-of-loop calls, not per iteration. Non-eligible globals use the per-run
	// cell-pointer cache (globalCellPtr).
	var globalHints []shared.GlobalHint
	if regABI {
		globalHints = hints.sparseGlobals
	}
	f.installModuleGlobals(modGlobals)
	// Deeper FP local pinning extends the float pin pool past XMM12-15 into the
	// WARP-sized pool (see pinnedFLocalRegs). Call-making functions use the existing
	// pinned-local spill/reload state machine to preserve these caller-saved regs.
	fpPinLimit := baseFPPins
	if f.opt(optExtendedFPPins) {
		fpPinLimit = len(pinnedFLocalRegs)
	}
	if !pinLocals {
		fpPinLimit = 0
	}
	f.vectorRegion.enabled = vectorRegionsEnabled && pinLocals && regABI &&
		!moduleEH && len(gcTypeLayouts) == 0 && len(custom) == 0 && len(inlinedCallees) == 0 &&
		hints.flags.has(hintHasSIMD) && (!hints.flags.has(hintUsesBulkMem) || vectorRegionsBroaderEnabled) &&
		(f.nLocals >= 16 || vectorRegionsBroaderEnabled && f.nLocals >= 8) && f.nLocals <= 256 && len(c.BodyBytes) >= 128 && len(c.BodyBytes) <= 16<<10
	if f.vectorRegion.enabled && fpPinLimit > 8 {
		fpPinLimit = 8
	}
	f.noteResidencyEvents(hints)
	intervalControl := f.opt(optIntervalControl) && !f.moduleHasSIMD && len(f.customInstructions) == 0 &&
		(hasCall || hints.flags.has(hintHasControlFlow|hintUsesBulkMem))
	intervalEligible := pinLocals && nLocals <= 64 && regABI && !f.localTailLeaf && len(inlinedCallees) == 0 &&
		((!hasCall && !hints.flags.has(hintHasControlFlow|hintUsesBulkMem)) || intervalControl)
	f.intervalControl = intervalControl
	if f.bmi2Rorx && intervalEligible && denseRotateRegionalBody(c.BodyBytes, hints, f.localType, sc.classifier) {
		f.bmi2Rorx = false
		f.stats.peep("dense-rotate-legacy")
	}
	intervalRegion := intervalEligible && f.prepareIntervalRegion(c.BodyBytes, hints)
	f.intervalControl = intervalControl && intervalRegion
	if intervalRegion && !intervalControl {
		gpPool = nil // regional GP assignments supersede whole-function GP pins
	}
	f.assignPinnedLocals(hints.localScore, globalHints, gpPool, fpPinLimit, hasCall, pinLocals && buildfeatures.SIMD != 0 && f.opt(optV128Pins) && !hasCall)
	if diagnosticsEnabled && guardCallPinEnabled && guardMode && hasCall && touchesMemory && f.memSizeReg == regNone {
		for _, x := range f.pinnedLocals {
			if !f.locals[x].isFloat && f.locals[x].reg == R11 {
				f.stats.peep("guard-call-pin")
			}
			if guardSecondCallPinEnabled && !f.locals[x].isFloat && f.locals[x].reg == R10 {
				f.stats.peep("second-call-pin")
			}
			if guardThirdCallPinEnabled && !f.locals[x].isFloat && f.locals[x].reg == R9 {
				f.stats.peep("third-call-pin")
			}
		}
	}
	if regABI && !hasCall && f.nParams > 4 {
		for i := range f.locals {
			if r := f.locals[i].reg; r == R9 || r == R10 || r == R11 {
				f.stats.peep("entry-arg-local-pin") // hot local kept in a free incoming-arg register
			}
		}
	}
	if f.pinnedLocalMask.has(mergeReg) || f.fpinnedLocalMask.has(mergeFReg) {
		f.regMerge = false // A merge register already holds a pinned local/global.
	}
	if f.regMerge && !f.selfTailLoop && hints.flags.has(hintCallsSelf) && len(c.BodyBytes) <= 64 &&
		!touchesMemory && hints.globalCount == 0 && !hints.flags.has(hintHasLoop) &&
		len(ft.Results) == 1 && isIntValType(ft.Results[0]) {
		// In small, pure integer recursion the callee also uses the canonical
		// merge register. Let its branch results converge through the stack.
		f.regMerge = false
		f.stats.peep("recursive-stack-merge")
	}
	// STACK_REG (lazy pinned-local spill) for every call-making function,
	// including memory-touching ones: dirty-only stores before a call, lazy reload
	// on the next read (WARP's model). #68 disabled this for memory functions as a
	// workaround; the actual root cause was the opElse merge edge skipping
	// reconcileLocals (fixed in control.go, TestExecIfElseLocalMerge).
	f.makesCalls = hasCall
	// Regional caches can force dedicated pins into memory even without a call.
	// Use the existing edge contracts to restore those pins at loop headers and
	// joins. The eager call-free model assumes they never leave their registers.
	f.usesCalls = hasCall && f.opt(optStackReg) || f.intervalControl || f.vectorRegion.enabled
	// A call-free leaf extends the deepest checked stack by exactly one frame; the
	// fence's 256 KiB margin (runtime stackFenceMargin) absorbs that when the frame
	// is provably small. frameSize isn't known until after the body, so bound it:
	// spill slots never exceed the body's operand pushes (< one per body byte).
	f.skipFence = shouldSkipStackFence(hasCall, f.nLocalSlots, len(c.BodyBytes))
	// The return-in-register hint helps compute/call-heavy code (recursion,
	// dispatch) but adds register pressure in the deep, memory-bound call graphs
	// (json-as's TLSF/GC) where it measured as a small regression. Gate it on
	// !touchesMemory so it only fires where it's a win.
	f.singleRegResult = regABI && !touchesMemory && len(ft.Results) == 1 && !moduleEH
	if f.singleRegResult {
		rt := mtOf(ft.Results[0])
		f.resultFloat = rt.isFloat()
		f.resultF64 = rt == mtF64
	}
	f.lazyZero = hints.flags.has(hintCallsSelf) && touchesMemory && len(c.BodyBytes) <= 192 && nLocals-len(ft.Params) <= 8
	f.storeForwardOK = f.opt(optStoreForward) && len(c.BodyBytes) <= 256 && nLocals <= 8

	// Auto-inlining: reserve each spliced callee's locals past f.nLocals (after all
	// nLocals-dependent setup above, so zeroDeclaredLocals/skipFence/lazyZero see the
	// caller's own locals only). Extends the frame's local arrays with unpinned
	// scratch; the splice at each call site binds/zeroes them.
	f.reserveInlineLocals(inlinedCallees, inlineTargets)
	f.computeCalleeSaveArea(hints, gcTypeLayouts)
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
		for i := range f.gcFrameRoots.Locals {
			idx := int(f.gcFrameRoots.Locals[i].Index)
			if idx >= 0 && idx < f.nLocals {
				f.gcFrameRoots.Locals[i].Offset = uint32(f.localOff(idx))
			}
		}
	}
	if uint64(f.nLocalSlots)*8 > uint64(localSlotOffsetMask) {
		return nil, nil, 0, fmt.Errorf("amd64: local frame %d bytes exceeds packed offset range %d", 8*f.nLocalSlots, localSlotOffsetMask)
	}
	if symbolicLocalSlotPackingPolicy(policy) && sc.localRefTailBound && !moduleEH && gcFrameRoots == nil &&
		len(inlinedCallees) == 0 && sc.localRefs.Reset(f.nLocals, maxAMD64LocalRefSites) {
		sc.asm.LocalRefs = &sc.localRefs
	}

	if profileEnabled && f.stats != nil && f.stats.RecordUnwind {
		// Only the two fixed frame adjustments may change RSP in this subset.
		// Direct local calls use the fixed frame; other lowerings are rejected
		// after emission. GC/plugin paths need separate recovery rules.
		f.stats.UnwindHasCalls = hasCall
		f.stats.RecordUnwind = !moduleEH && len(custom) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil && len(inlinedCallees) == 0 && !hints.flags.has(hintHasTailCall|hintUsesBulkMem|hintMutatesTable|hintHasJumpTableData|hintGCSharedResolver|hintGCDeferredResolver)
	}

	if regallocCheckEnabled {
		checkSourceBegin(f, hostAdapter || !regABI)
	}

	if regABI {
		// The prepared trampoline establishes RBX, and every admitted function was
		// compiled without the unsaved R12-R15 set. The module finalizer below
		// separately proves that a bounded candidate can only reach independently
		// admitted local functions or private immutable-table targets.
		sc.directPrepared = directPrepared
		sc.directPreparedBounded = directPrepared && !f.hasLoop &&
			!hints.flags.has(hintUsesBulkMem|hintMutatesTable|hintHasTailCall) &&
			(len(inlinedCallees) == 0 || boundedSpecializedInline) && len(custom) == 0 && f.opt(optPreparedBoundedEntry)
		internalOff, err := f.emitRegABI(c, hostAdapter, hints.flags.has(hintHasFloatConst), hints.flags.has(hintHasSIMD), hints.localScore, hints)
		if err != nil {
			return nil, nil, 0, err
		}
		f.emitV128ConstPool()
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
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.FrameBytes = uint32(f.frameSize())
			gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
			if f.gcCallsiteIndex != gcFrameRoots.CallMaskCount() {
				gcFrameRoots.Exact = false
			}
		}
		return f.a.B, f.relocs, internalOff, nil
	}

	// The ordinary wrapper can also stay on the Go P for a small, call-free
	// scalar leaf. Its adapter has bounded argument/result copies; the module
	// finalizer applies the same body-work proof used by register entries.
	sc.directPreparedBounded = !regABI && f.opt(optPreparedBoundedEntry) && sigIsIntOnly(ft) &&
		len(ft.Params) <= 128 && len(ft.Results) <= 128 && nLocals <= 128 &&
		len(c.BodyBytes) != 0 && len(c.BodyBytes) <= maxBoundedPreparedBodyBytes && !f.hasLoop &&
		!hints.flags.has(hintHasCall|hintUsesBulkMem|hintMutatesTable|hintHasTailCall) &&
		!touchesMemory && len(modGlobals) == 0 && !moduleEH && len(custom) == 0 &&
		len(gcTypeLayouts) == 0 && gcFrameRoots == nil && len(inlinedCallees) == 0
	f.prologue(hints.localScore)
	if hints.flags.has(hintHasFloatConst) {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (hints.flags.has(hintHasSIMD)) {
		f.preloadV128Consts(c.BodyBytes)
	}
	f.preloadLoopIntConsts(hints)
	if err := f.runBody(c); err != nil {
		return nil, nil, 0, err
	}
	f.epilogue()
	if buildfeatures.GC != 0 {
		f.emitNativeGCStubs()
	}
	if profileEnabled {
		f.collectProfileSources(0)
	}
	f.emitTrapStubs()
	f.finalizeBranchFolds()
	if err := f.patchFrameSize(); err != nil {
		return nil, nil, 0, err
	}
	f.emitV128ConstPool() // trailing rip-relative pool for v128 constants (after all code)
	if _, err := f.finalizeNativeCode(0); err != nil {
		return nil, nil, 0, err
	}
	f.finalizeStats(len(f.a.B))
	if gcFrameRoots != nil && gcFrameRoots.Candidate {
		gcFrameRoots.FrameBytes = uint32(f.frameSize())
		gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
		if f.gcCallsiteIndex != gcFrameRoots.CallMaskCount() {
			gcFrameRoots.Exact = false
		}
	}
	return f.a.B, f.relocs, 0, nil
}

// These filters skip compiler work without changing native selection. Keep
// defaults on the platform with paired native qualification; zero is rollback.
var rotateByteFilterEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_ROTATE_BYTE_FILTER") != "0"
var lazyIntervalBorrowsEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_LAZY_INTERVAL_BORROWS") != "0"

// denseRotateBody identifies only large, unrolled rotate-heavy functions where
// RORX's three-byte VEX prefix becomes a measured instruction-fetch liability.
// The module-aware classifier keeps proposal immediates synchronized; malformed
// input fails closed to the ordinary BMI2 selection and is rejected later by
// normal lowering.
func denseRotateBody(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	// An opcode must occur as a byte in the body. Immediate bytes may cause a
	// false positive in this count, which still goes through exact decoding.
	if rotateByteFilterEnabled &&
		bytes.Count(body, []byte{0x77})+bytes.Count(body, []byte{0x78})+
			bytes.Count(body, []byte{0x89})+bytes.Count(body, []byte{0x8a}) < denseRorxOpCrossover {
		return false
	}
	r := wasm.ReaderFrom(body)
	rotates := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x77, 0x78, 0x89, 0x8a: // i32/i64 rotl/rotr
			rotates++
			if rotates >= denseRorxOpCrossover {
				return true
			}
		}
		if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			continue
		}
		if err := classifier.SkipImmediate(&r, op); err != nil {
			return false
		}
	}
	return false
}

// denseRotateRegionalBody limits the code-density trade to high-pressure
// functions that will use the regional local allocator. RORX's extra destination
// is valuable in ordinary pinned-local code, while regional allocation already
// moves values independently and benefits from the shorter legacy rotates.
func denseRotateRegionalBody(body []byte, hints *funcHintView, localTypes []machineType, classifier wasm.ModuleInstructionClassifier) bool {
	if len(body) < denseRorxBodyCrossover ||
		!hints.flags.has(hintIntervalRegionStorage) ||
		len(hints.localScore) != len(localTypes) || len(hints.localLastGet) != len(localTypes) {
		return false
	}
	hotLocals := 0
	for i, mt := range localTypes {
		if (mt == mtI32 || mt == mtI64) && hints.localLastGet[i] != 0 && localHotness(hints.localScore[i]) >= 2 {
			hotLocals++
		}
	}
	return hotLocals >= minIntervalRegionLocals && denseRotateBody(body, classifier)
}

func compactAccumulatorImmediatePolicy(policy CodegenPolicy) bool {
	return policy.CompactNative && policy.EnabledOption(optAccumulatorImmediate)
}

func symbolicLocalSlotPackingPolicy(policy CodegenPolicy) bool {
	return compactNativePolicy(policy) && policy.EnabledOption(optLocalSlotOrder)
}

// packLocalSlots uses exact emitted local-home references after the forward
// lowering. It only swaps equal-type homes: a low home with zero references and
// a referenced disp32 home. The moved-out local has no machine references to
// expand, so every changed site is a monotonic disp32 -> disp8/disp0 shrink.
func (f *fn) packLocalSlots(siteBudget int) int {
	r := f.a.LocalRefs
	if f.gcFrameRoots != nil || r == nil || r.Overflow || r.Pending || siteBudget <= 0 || int(r.Locals) != f.nLocals {
		return 0
	}

	swaps := 0
	for donor := 0; donor < f.nLocals && siteBudget != 0; donor++ {
		// A v128 home can emit multiple machine references from one localAddr
		// call (for example, two scalar stores during zeroing). Until the
		// recorder attaches identity to each actual memory operand, keep this
		// one-call/one-site proof limited to single-slot values.
		if f.localType[donor].stackSlots() != 1 || f.localRefCount(donor) != 0 || f.localOff(donor) > 127 {
			continue
		}
		best, bestCount := -1, uint32(0)
		for local := range f.nLocals {
			count := f.localRefCount(local)
			if int(count) > siteBudget || count <= bestCount || f.localType[local].stackSlots() != 1 ||
				f.localType[local] != f.localType[donor] || f.localOff(local) <= 127 {
				continue
			}
			recorded := uint32(0)
			for _, site := range r.Sites {
				if int(site.Local) == local {
					recorded++
				}
			}
			if recorded != count {
				continue
			}
			best, bestCount = local, count
		}
		if best < 0 {
			continue
		}
		donorSlot, bestSlot := f.localSlot[donor], f.localSlot[best]
		f.localSlot[donor] = donorSlot&^localSlotOffsetMask | bestSlot&localSlotOffsetMask
		f.localSlot[best] = bestSlot&^localSlotOffsetMask | donorSlot&localSlotOffsetMask
		siteBudget -= int(bestCount)
		swaps++
	}
	if swaps != 0 {
		f.stats.peep("local-slot-order")
	}
	return swaps
}

func (f *fn) localRefCount(local int) uint32 { return f.localSlot[local] >> localSlotRefShift }

// finalizeStats fills the per-function size counters from final compiler state
// (no-op when collection is off). Per-event counters are incremented at their
// emission sites during the body.
func (f *fn) finalizeStats(codeLen int) {
	s := f.stats
	if !diagnosticsEnabled || s == nil {
		return
	}
	s.Rel32Sites = f.a.Rel32Count
	s.Rel32Recorded = len(f.a.Rel32Sites)
	s.Rel32Overflow = f.a.Rel32Overflow
	s.CodeBytes = codeLen
	s.NativeSize.TotalBytes = codeLen
	s.NativeSize.InternalFunctionBytes = codeLen - s.NativeSize.HostAdapterBytes - s.NativeSize.AdapterToInternalPaddingBytes
	s.GCCodeBytes.Total = codeLen
	s.FrameBytes = f.frameSize()
	s.MaxSpillSlots = f.maxSpill
}

// runBody opens the function control frame, lowers the body, and patches every
// return/br-to-function site to the (current) epilogue position.
func (f *fn) runBody(c *wasm.Func) error {
	if f.scalarSummary.Eligible {
		f.ctrl = f.sc.ctrl[:0]
		return f.scalarBody()
	}

	sc := f.scratchState()
	resultTypes := lowerFunctionResultTypes(sc, f.ft.Results)
	if len(resultTypes) <= len(sc.functionResultTypeArena) {
		f.controlBaseTypeN = uint8(len(resultTypes))
	}
	// Seed the control-frame stack from scratch's retained backing so its
	// (large-struct) array is reused across functions rather than regrown to peak
	// nesting depth for every one; sc.ctrl is written back below to keep the cap.
	f.ctrl = append(sc.ctrl[:0], ctrlFrame{kind: cfFunc, resultN: len(resultTypes), branchN: uint32(len(resultTypes)), types: resultTypes})
	if err := f.body(c.BodyBytes); err != nil {
		return err
	}
	f.patchReturnSites()
	return nil
}

func (f *fn) appendReturnSite(site int) {
	if site < 0 || uint64(site) >= uint64(^uint32(0)) || site+4 > len(f.a.B) {
		f.setRepresentationLimit(functionRepresentationReturnSite)
		return
	}
	sc := f.scratchState()
	binary.LittleEndian.PutUint32(f.a.B[site:site+4], sc.retSiteHead)
	sc.retSiteHead = uint32(site + 1)
}

func (f *fn) patchReturnSites() {
	sc := f.scratchState()
	for head := sc.retSiteHead; head != 0; {
		site := int(head - 1)
		head = binary.LittleEndian.Uint32(f.a.B[site : site+4])
		f.a.PatchRel32(site, f.a.Len())
	}
}

// assignPinnedLocals dedicates registers to the hottest integer locals (by the
// hotness scores). Locals with a zero score (the DecodeModule BodyBytes path or
// unused) are ordered by index, so byte-backed bodies fall back to first-N
// pinning.
// gpPinPool returns the registers available to hold pinned integer locals, in
// priority order (hottest local gets the first). The base is R12-R15; call-making
// functions also pin the arg-staging registers R9/R10/R11 and the block-merge
// register RBP, all spill-managed around calls by the STACK_REG model.
//
// RDI/RSI are deliberately NOT pinned. A call's linMem/trap setup clobbers them
// (RDI is an eighth argument register, but is not safe for a pinned local), and
// in a register-heavy function that both touches memory (which reserves R15,
// pushing pins onto RDI/RSI) and makes multi-arg calls, having a pinned local live
// in RDI/RSI on top of the arg-register pins over-subscribed the file: the call's
// arg-staging + setup ran out of free scratch and silently corrupted a pinned
// local's value. The observable repro is sqlite's tokenizer — every SQL keyword
// misreads as an identifier ("near \"SELECT\": syntax error"). Excluding RDI/RSI
// removes the hazard; R9/R10/R11 pins
// (which the STACK_REG spill/reload does handle) stay. See TestSyncSQLiteQuery.
//
// R9/R10/R11 are still excluded in reg-ABI functions with >4 params (the internal
// entry's incoming args would collide with the prologue's arg→pinned moves). RBP
// costs the block-merge register (the caller drops regMerge). RAX/RCX/RDX/R8 always
// stay free here for operand evaluation and the x86 fixed-role ops (div/shift/return);
// callHost's scratch also lives there. reserveInlineLocals may separately lease R8
// to a private tail local after excluding every fixed R8 role.
func gpPinPool(pool []Reg, regABI bool, nParams int, callFree, entryArgPins bool) []Reg {
	pool = append(pool, pinnedLocalRegs...) // R12-R15
	if !regABI || nParams <= 4 {
		pool = append(pool, R9, R10, R11)
	} else if callFree && entryArgPins {
		// Entry-argument pinning (ledger ARM64→AMD64): a call-free reg-ABI leaf
		// never clobbers its caller-saved argument registers (no calls), so the
		// incoming-arg registers past the parameter count are free to hold hot pins.
		// Only R9/R10/R11 qualify — RAX/RCX/RDX carry fixed x86 roles (mul/div/shift)
		// and R8 doubles as bulk-memory scratch. Using total nParams as the index is
		// conservative for mixed GP/FP signatures (it may add fewer than are actually
		// free, never a register that carries a parameter — no arg-homing cycle).
		for i := nParams; i < len(intArgRegs); i++ {
			if r := intArgRegs[i]; r == R9 || r == R10 || r == R11 {
				pool = append(pool, r)
			}
		}
	}
	return append(pool, RBP)
}

// gpPinLimit leaves the requested target-derived transient floor after every
// module role has been removed. Function and workload identity are deliberately
// absent: callers choose the floor from lowering obligations observed by the
// existing body scan.
func gpPinLimit(reserved regMask, minTransientGP int) int {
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

func preferPinReg(pool []Reg, preferred Reg) {
	for i, r := range pool {
		if r != preferred || i == 0 {
			continue
		}
		copy(pool[1:i+1], pool[:i])
		pool[0] = preferred
		return
	}
}

func (f *fn) assignPinnedLocals(scores []uint32, globalHints []shared.GlobalHint, gpPool []Reg, fpPinLimit int, hasCall, pinV128 bool) {
	if cap(f.locals) < f.nLocals {
		f.locals = make([]localDef, f.nLocals)
	} else {
		f.locals = f.locals[:f.nLocals]
	}
	for i := range f.locals {
		f.locals[i] = localDef{reg: regNone, typ: f.localType[i], state: lsReg}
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
	if len(gpPool) > len(f.sc.gpPinCandidates) {
		panic("amd64: GP pin pool exceeds architectural register file")
	}
	gp := f.sc.gpPinCandidates[:0]
	if len(gpPool) != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i] == mtI32 || f.localType[i] == mtI64 {
				n := insertGPCandidate(gp, gpCand{idx: uint32(i), score: localHotness(scores[i])}, len(gpPool))
				gp = gp[:n]
			}
		}
	}
	loopMin := uint32(loopWeight(1))
	for _, gh := range globalHints {
		g := int(gh.Index)
		if gh.Score < loopMin || f.isModuleGlobal(g) || hasCall && !gh.Eligible {
			continue
		}
		gt, ok := f.globalType(gh.Index)
		if !ok || !gt.Mutable || !isIntValType(wasm.GlobalValueType(gt)) {
			continue
		}
		n := insertGPCandidate(gp, gpCand{global: true, idx: uint32(g), score: gh.Score}, len(gpPool))
		gp = gp[:n]
	}
	for k, c := range gp {
		if k >= len(gpPool) {
			break
		}
		// The extended pool slots (beyond the R12-R15 base) only take locals that
		// are actually used (score > 0): pinning a cold local there costs prologue
		// and call-spill traffic for nothing. Zero-score candidates still fill the
		// base slots so byte-backed decoded bodies keep the first-N fallback.
		if (k >= len(pinnedLocalRegs) || f.nLocals > 64) && c.score == 0 {
			break
		}
		idx := int(c.idx)
		if c.global {
			f.globalReg[idx] = gpPool[k]
			f.recordGlobalPin(uint32(idx))
			f.stats.addPinnedGlobalValue()
		} else {
			f.locals[idx].reg = gpPool[k]
			f.stats.addPinnedLocal()
			if gpPool[k] == RBP && k == 0 && compactLowPinEnabled && f.policy.CompactNative {
				f.stats.peep("compact-low-local-pin")
			}
		}
		f.pinnedLocalMask = f.pinnedLocalMask.add(gpPool[k])
	}
	// Float locals use the separate XMM pin pool. Call-free functions also pin hot
	// v128 locals here (same pool, full 128-bit): every XMM is caller-saved, so a
	// v128 pin is confined to the call-free class (pinV128).
	if fpPinLimit > len(pinnedFLocalRegs) {
		fpPinLimit = len(pinnedFLocalRegs)
	}
	if fpPinLimit > len(f.sc.fpPinCandidates) {
		panic("amd64: FP pin limit exceeds architectural register file")
	}
	fc := f.sc.fpPinCandidates[:0]
	if fpPinLimit != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i].isFloat() || (pinV128 && f.localType[i] == mtV128) {
				n := insertLocalCandidate(fc, uint16(i), scores, fpPinLimit)
				fc = fc[:n]
			}
		}
	}
	fpPinRegs := pinnedFLocalRegs
	if f.calleeSavedABI && !hasCall && f.calleeSavedFPMask != 0 {
		// Leaf functions prefer caller-saved XMM registers first to avoid prologue saves.
		fpPinRegs = []Reg{8, 9, 10, 7, 6, 5, 4, 11, 12, 13, 14, 15}
	}
	for k, local := range fc {
		if k >= fpPinLimit {
			break
		}
		if f.nLocals > 64 && localHotness(scores[int(local)]) == 0 {
			break
		}
		if hasCall && f.nLocals > 64 && localHotness(scores[int(local)]) < 4 {
			break
		}
		i := int(local)
		reg := fpPinRegs[k]
		if reg < 12 {
			f.stats.peep("deep-fp-local-pin") // extended XMM8-10/XMM4-7 pin
		}
		f.locals[i].reg = reg
		f.locals[i].isFloat = true
		f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
		f.stats.addPinnedLocal()
	}
	// Record the pinned-local index list so the per-edge/per-call state loops
	// iterate only pinned locals rather than scanning every local (the pin set is
	// fixed for the rest of the function). Backed by scratch so it is not
	// reallocated per function.
	f.pinnedLocals = f.sc.pinnedLocals[:0]
	for x := range f.locals {
		if f.locals[x].reg != regNone {
			f.pinnedLocals = append(f.pinnedLocals, x)
		}
	}
	f.sc.pinnedLocals = f.pinnedLocals
}

// derivePinnedGlobals loads each pinned global's cell pointer into its dedicated
// register, once, in the prologue (RBX = linMem must already be set). A no-op when
// no globals are pinned. Every later access reads/writes through the register.
func (f *fn) globalIs64(g int) bool {
	gt, _ := f.globalType(uint32(g))
	return wasm.EqualValType(wasm.GlobalValueType(gt), wasm.I64)
}

const globalRegDirty Reg = 1 << 7

func globalRegValue(state Reg) Reg {
	if state == regNone {
		return regNone
	}
	return state &^ globalRegDirty
}

func globalRegIsDirty(state Reg) bool {
	return state != regNone && state&globalRegDirty != 0
}

func (f *fn) initGlobalRegs(n int) {
	f.nGlobalPins = 0
	if cap(f.globalReg) < n {
		f.globalReg = make([]Reg, n)
		for i := range f.globalReg {
			f.globalReg[i] = regNone
		}
		if f.sc != nil {
			f.sc.globalRegCleanLen = n
		}
		return
	}
	f.globalReg = f.globalReg[:n]
	clean := 0
	if f.sc != nil {
		clean = f.sc.globalRegCleanLen
	}
	if clean < n {
		for i := clean; i < n; i++ {
			f.globalReg[i] = regNone
		}
		if f.sc != nil {
			f.sc.globalRegCleanLen = n
		}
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
		f.recordGlobalPin(p.global)
	}
}

// recordGlobalPin preserves the dense array's emission order without scanning
// unpinned globals at every call, return, trap, and GC helper. There can be at
// most one global value per physical GP register. Reinstalling a pin is harmless.
func (f *fn) recordGlobalPin(global uint32) {
	n := int(f.nGlobalPins)
	at := 0
	for at < n && f.globalPinIndices[at] < global {
		at++
	}
	if at < n && f.globalPinIndices[at] == global {
		return
	}
	if n == len(f.globalPinIndices) {
		panic("amd64: global pins exceed physical registers")
	}
	copy(f.globalPinIndices[at+1:n+1], f.globalPinIndices[at:n])
	f.globalPinIndices[at] = global
	f.nGlobalPins++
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
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || !f.isModuleGlobal(g) {
			continue
		}
		f.a.Load64(reg, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(reg, reg, int32(g*8))
		if f.globalIs64(g) {
			f.a.Load64(reg, reg, 0)
		} else {
			f.a.Load32(reg, reg, 0)
		}
	}
}

func (f *fn) storeModuleGlobals(scratch Reg) {
	f.storeGlobalPins(scratch, false)
}

// Trap exits also persist dirty function-local value pins. The caller supplies
// a terminal-path scratch register; allocator state need not match a trap site.
func (f *fn) storeGlobalPins(scratch Reg, valuePins bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || (!f.isModuleGlobal(g) && (!valuePins || !globalRegIsDirty(state))) {
			continue
		}
		f.a.Load64(scratch, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(scratch, scratch, int32(g*8))
		if f.globalIs64(g) {
			f.a.Store64(scratch, 0, reg)
		} else {
			f.a.Store32(scratch, 0, reg)
		}
	}
}

// derivePinnedGlobals loads each value-pinned global's current value into its
// register from memory (base → &cell → value, reusing the register for the chain).
// Used in the prologue and to reload after a call (the callee may have changed the
// shared global). A no-op when no globals are pinned.
func (f *fn) derivePinnedGlobals() {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) {
			continue
		}
		f.a.Load64(reg, RBX, -int32(abi.GlobalsPtrOffset)) // globals array base
		f.a.Load64(reg, reg, int32(g*8))                   // &cell[g]
		if f.globalIs64(g) {
			f.a.Load64(reg, reg, 0)
		} else {
			f.a.Load32(reg, reg, 0) // i32: low half, zero-extended
		}
	}
}

// storePinnedGlobals writes value-pinned globals' registers back to their memory
// cells. dirtyOnly (epilogue) writes only the globals this function actually set;
// the call path (dirtyOnly=false) writes all of them before a call so the callee
// observes the current value. Avoids RAX (the int result register) for the
// cell-address scratch.
func (f *fn) storePinnedGlobals(dirtyOnly bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) || (dirtyOnly && !globalRegIsDirty(state)) {
			continue
		}
		t := f.allocReg(maskOf(reg, RAX))
		f.a.Load64(t, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(t, t, int32(g*8))
		if f.globalIs64(g) {
			f.a.Store64(t, 0, reg)
		} else {
			f.a.Store32(t, 0, reg)
		}
		f.release(t)
	}
}

// prologue: frameless — one `sub rsp,frameSize` (no frame-pointer push), pin
// linMem in RBX (moved from RSI per WARP's convention), stash trap/results in the
// RSP-relative header, load params into their register or slot, zero declared
// locals.
func (f *fn) prologue(localScores []uint32) {
	a := f.a
	f.subRspAt = len(a.B) + 3 // SubRsp opcode is 3 bytes (48 81 EC), then imm32
	a.SubRsp(0)               // frame; imm32 patched after body
	f.emitCalleeSavePrologue()
	a.MovReg64(RBX, RSI)              // linMem → RBX (pinned for the whole function)
	a.Store64(RSP, frResultsOff, RCX) // results ptr (trap cell ptr lives in basedata)
	if f.gcV6ABI {
		f.emitV6LoadPinnedRegs(RAX)
	}
	if f.memSizeReg != regNone {
		// Offset-0 entry: establish the module-wide memBytes cache. Direct wasm→wasm
		// register-ABI calls skip this (the caller's value is valid by construction).
		f.loadMemoryCache()
	}
	f.emitStackFenceCheck(RBX, RAX)
	f.emitInterruptCheck(RAX) // RAX still free: params load below
	f.entryTrapEnd = a.Len()
	// Copy v128 params through XMM0 before loading any pinned scalar float params.
	// XMM0 is only a prologue scratch here; keeping these copies first prevents a
	// future pin-pool change from letting a later v128 copy clobber an already-live
	// scalar param register.
	paramOff := int32(0)
	for i, pt := range f.ft.Params {
		if f.localType[i] == mtV128 {
			if pr, _, ok := f.pinReg(i); ok {
				f.mov128LoadDisp(pr, RDI, paramOff) // pinned v128 param → its XMM register
			} else {
				f.mov128LoadDisp(0, RDI, paramOff)
				f.storeFrameVector(f.localAddr(i), 0)
			}
		}
		paramOff += abiValSize(pt)
	}
	rdiParamOff := int32(-1) // a param pinned in RDI must load LAST: RDI is the args base
	rdiParamType := mtI64
	paramOff = 0
	for i, pt := range f.ft.Params {
		if f.localType[i] != mtV128 {
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pr == RDI {
					rdiParamOff = paramOff
					rdiParamType = f.localType[i]
				} else {
					if f.opt(optCanonicalI32) && f.localType[i] == mtI32 {
						a.Load32(pr, RDI, paramOff)
					} else {
						a.Load64(pr, RDI, paramOff)
					}
				}
			} else if ok && isFloat {
				a.FLoadDisp(pr, RDI, paramOff, f.localType[i] == mtF64) // pinned float param → XMM
			} else {
				a.Load64(RAX, RDI, paramOff)
				f.storeFrameInt(f.localAddr(i), RAX, f.localType[i])
			}
		}
		paramOff += abiValSize(pt)
	}
	if rdiParamOff >= 0 {
		if f.opt(optCanonicalI32) && rdiParamType == mtI32 {
			a.Load32(RDI, RDI, rdiParamOff)
		} else {
			a.Load64(RDI, RDI, rdiParamOff)
		}
	}
	f.zeroDeclaredLocals(localScores)
	f.derivePinnedGlobals()
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
}

// zeroDeclaredLocals initializes non-parameter locals. Most functions keep the
// old eager zeroing path; small call+memory functions use WARP-style lazy zero,
// where reads materialize zero on demand and control-flow reconciliation stores it
// to the frame before paths diverge when required.
func (f *fn) zeroDeclaredLocals(localScores []uint32) {
	if buildfeatures.ExceptionHandling != 0 {
		f.zeroEHGCRootLanes()
	}
	if f.scalarSummary.Eligible {
		// Shared locals start as zero constants. Its control agreements store
		// every dirty local before borrowing a frame home. Admission excludes
		// GC, EH and effects; extending it requires revisiting this invariant.
		return
	}
	if f.nLocals <= f.nParams {
		return
	}
	if !f.lazyZero {
		entryInitElision := f.gcFrameRoots == nil || !f.gcFrameRoots.Candidate
		a := f.a
		a.XorSelf32(RAX)
		for i := f.nParams; i < f.nLocals; i++ {
			if entryInitElision && i < 64 && (localScores[i]&localScoreEntryInitialized != 0 || (f.t1Live != nil && f.t1Live.IsDeadAtEntry(i))) {
				continue
			}
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				a.XorSelf32(pr)
			} else if ok && isFloat {
				a.SseRR(0x66, 0x57, pr, pr, false) // xorpd pr,pr -> 0.0
			} else if f.localType[i] == mtV128 {
				a.Store64(RSP, f.localAddr(i), RAX)
				a.Store64(RSP, f.localAddr(i)+8, RAX)
			} else {
				f.storeFrameInt(f.localAddr(i), RAX, f.localType[i])
			}
		}
		return
	}
	for i := f.nParams; i < f.nLocals; i++ {
		f.markDeclaredLocalZero(i)
	}
}

// zeroEHGCRootLanes clears the GC lanes of every exception root slot at entry.
// Those lanes are fixed collector roots at every safepoint of the frame, before
// any try_table has initialized its slot.
func (f *fn) zeroEHGCRootLanes() {
	if f.ehRootCap == 0 || f.gcFrameRoots == nil || !f.gcFrameRoots.HasFixedOffsets() {
		return
	}
	f.a.XorSelf32(RAX)
	for root := 0; root < f.ehRootCap; root++ {
		for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
			f.a.Store64(RSP, f.ehRootOff(root)+8+int32(lane)*8, RAX)
		}
	}
}

// emitStackFenceCheck traps (StackFence → "call stack exhausted") when RSP has
// dropped below the fence stored at [linMem-72], turning unbounded recursion into
// a clean trap instead of a fault. A zero fence disables the check (RSP > 0).
func (f *fn) emitStackFenceCheck(linMemReg, scratch Reg) {
	if !f.opt(optStackFence) || f.skipFence {
		return
	}
	f.a.Load64(scratch, linMemReg, -72)
	f.a.Cmp64(RSP, scratch)
	f.trapIf(condB, trapStackFence) // RSP below the fence → cold stub
}

// emitRegABI emits a register-ABI function as [host adapter | internal entry].
// The adapter at offset 0 keeps the wrapper ABI working for exports/host calls;
// the internal entry takes args in GP/XMM registers and returns numeric results
// in independent GP/FP banks.
// Returns the internal entry's offset within the function's code.
func (f *fn) emitRegABI(c *wasm.Func, hostAdapter, hasFloatConst, hasSIMD bool, localScores []uint32, hints *funcHintView) (int, error) {
	a := f.a
	np, rN := f.nParams, len(f.ft.Results)

	// Host→internal adapter (offset 0): in RDI=serArgs, RSI=linMem, RDX=trap,
	// RCX=results; loads args into registers, calls the internal entry, stores the
	// single register result.
	var adapterCall int
	gp, fp := 0, 0
	if hostAdapter {
		a.MovReg64(RBX, RSI) // linMem → RBX: the module-wide invariant the internal entry inherits
		if f.gcV6ABI {
			f.emitV6LoadPinnedRegs(RAX)
		}
		if f.memSizeReg != regNone {
			// Offset-0 entry (from Go, or an indirect call): establish the module-wide
			// memBytes cache before the internal entry runs (which relies on it).
			f.loadMemoryCache()
		}
		f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
		a.Push(RCX)             // results ptr (also keeps RSP 16-aligned at the internal call)
		if profileEnabled && f.stats != nil && f.stats.RecordAdapterUnwind {
			f.stats.unwindAdapterPushEnd = a.Len()
		}
		gp, fp = 0, 0
		rdiArgOff := int32(-1)
		for i := 0; i < np; i++ {
			mt := f.localType[i]
			if mt.isFloat() {
				a.FLoadDisp(fpArgRegs[fp], RDI, int32(8*i), mt == mtF64)
				fp++
			} else if intArgRegs[gp] == RDI {
				rdiArgOff = int32(8 * i)
				gp++
			} else {
				a.Load64(intArgRegs[gp], RDI, int32(8*i))
				gp++
			}
		}
		if rdiArgOff >= 0 {
			a.Load64(RDI, RDI, rdiArgOff)
		}
		adapterCall = a.CallRel32()
		f.adapterReturnOff = adapterCall + 4
		if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
			a.Pop(RCX)
			for i, typ := range f.ft.Results {
				a.FStoreDisp(RCX, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else if registerQuadResultsSupported && rN > 2 {
			// RCX is result 2; for eight results RDI is result 7 too.
			resultPtr := RDI
			if rN == 8 {
				resultPtr = RSI
			}
			a.Pop(resultPtr)
			gp, fp := 0, 0
			for i, typ := range f.ft.Results {
				if mtOf(typ).isFloat() {
					a.FStoreDisp(resultPtr, int32(i*8), Reg(fp), mtOf(typ) == mtF64)
					fp++
				} else {
					a.Store64(resultPtr, int32(i*8), []Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI}[gp])
					gp++
				}
			}
		} else {
			a.Pop(RCX) // results
		}
		if preparedDirectFloatSupported && rN == 2 && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FStoreDisp(RCX, 0, 0, mtOf(f.ft.Results[0]) == mtF64)
			a.Store64(RCX, 8, RAX)
		} else if preparedDirectFloatSupported && rN == 2 && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			a.Store64(RCX, 0, RAX)
			a.FStoreDisp(RCX, 8, 0, mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && rN == 2 && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FStoreDisp(RCX, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else if rN == 2 {
			// Two-int register return in RAX/RDX. Store both to the results buffer
			// BEFORE storeModuleGlobals, which uses RDX as scratch.
			a.Store64(RCX, 0, RAX)
			a.Store64(RCX, 8, RDX)
		}
		f.storeModuleGlobals(RDX) // Go exit: module-pinned registers → cells (RAX/RDX hold the result)
		if rN == 1 {
			rt := mtOf(f.ft.Results[0])
			if rt.isFloat() {
				a.FStoreDisp(RCX, 0, 0, rt == mtF64) // XMM0
			} else {
				a.Store64(RCX, 0, RAX)
			}
		}
		a.Ret()
		f.adapterEndOff = a.Len()
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterBytes = a.Len()
		}
	}

	// Internal entry (frameless): RBX (linMem) is inherited from the caller —
	// every wasm function keeps it pinned, and the adapter establishes it at the
	// Go boundary — and the trap cell pointer lives in basedata, so the entry
	// carries no environment setup at all (WARP's model). Args in GP/XMM regs.
	if hostAdapter {
		beforeAlign := a.Len()
		align := internalEntryShouldAlign(a.Len(), len(c.BodyBytes), f.policy)
		if f.stagedTailDescriptors {
			// Tail-call modules place a 4-byte backlink directly below the internal
			// entry: its distance from this function's offset-0 adapter. An internal
			// funcref descriptor names only the internal entry, and a wrapper-ABI
			// caller tail-enters such a target through the adapter (see
			// emitTailWrapperToAdapterJump). The adapter ends in RET, so the
			// backlink and its padding are never executed.
			pad := 0
			if align {
				pad = (-(a.Len() + 4)) & 15
			}
			var link [4]byte
			binary.LittleEndian.PutUint32(link[:], uint32(a.Len()+pad+4))
			for range pad {
				a.EmitBytes([]byte{0xcc})
			}
			a.EmitBytes(link[:])
		} else if align {
			a.Align16()
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.AdapterToInternalPaddingBytes = a.Len() - beforeAlign
		}
	}
	internalOff := a.Len()
	splitPoll := f.sc.taskDirectCalls && hints.flags.has(hintCallsSelf) &&
		!hints.flags.has(hintHasTailCall) && f.m.GlobalCount() == 0 && !profileEnabled
	if splitPoll {
		f.emitInterruptCheck(RSI)
		// Keep the recursive path at the same offset within each 64-byte window.
		for range (internalOff - a.Len()) & 63 {
			a.EmitBytes([]byte{0x90})
		}
		f.selfEntryAfterPoll = a.Len()
	}
	f.subRspAt = a.Len() + 3
	a.SubRsp(0)
	f.emitCalleeSavePrologue()
	if f.moduleGlobalRegionalLease != regNone {
		a.Store64(RSP, f.moduleGlobalRegionalLeaseOff(), f.moduleGlobalRegionalLease)
	}
	f.emitStackFenceCheck(RBX, RSI)
	if !splitPoll {
		f.emitInterruptCheck(RSI) // RSI is not an int-arg reg: free before args are homed
	}
	f.entryTrapEnd = a.Len()
	if f.nativeImportTargetCached {
		f.emitCacheNativeImportTarget()
	}
	gp, fp = 0, 0
	if len(f.intervalReg) != 0 && !f.intervalControl {
		// Home all incoming integer parameters so the regional cache can claim and
		// release any parameter lazily without preserving argument-register cycles.
		for i := 0; i < np; i++ {
			mt := f.localType[i]
			if mt.isFloat() {
				fp++
				continue
			}
			f.storeFrameInt(f.localAddr(i), intArgRegs[gp], mt)
			gp++
		}
		gp, fp = 0, 0
	}
	type fpParamMove struct {
		src  Reg
		dst  Reg
		is64 bool
	}
	var fpMoves [8]fpParamMove
	nFPMoves := 0
	var fpWritten regMask
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			src := fpArgRegs[fp]
			if pr, isFloat, ok := f.pinReg(i); ok && isFloat {
				if pr != src {
					fpMoves[nFPMoves] = fpParamMove{src: src, dst: pr, is64: mt == mtF64}
					nFPMoves++
				} else {
					fpWritten = fpWritten.add(pr)
				}
			} else {
				f.storeFrameFloat(f.localAddr(i), src, mt == mtF64)
			}
			fp++
		} else if len(f.intervalReg) != 0 && !f.intervalControl {
			// Already homed; the regional cache loads it on first use.
		} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
			f.moveInt(pr, intArgRegs[gp], mt)
		} else {
			f.storeFrameInt(f.localAddr(i), intArgRegs[gp], mt)
		}
		if !mt.isFloat() {
			gp++
		}
	}
	// Resolve pinned FP param register moves in parallel so assigning XMM4..XMM7
	// as extended FP local pins cannot clobber incoming fpArgRegs[4..7].
	for nFPMoves > 0 {
		progressed := false
		for i := 0; i < nFPMoves; {
			dst := fpMoves[i].dst
			blocked := false
			for j := 0; j < nFPMoves; j++ {
				if j != i && fpMoves[j].src == dst {
					blocked = true
					break
				}
			}
			if blocked {
				i++
				continue
			}
			a.FMov(dst, fpMoves[i].src, fpMoves[i].is64)
			fpWritten = fpWritten.add(dst)
			fpMoves[i] = fpMoves[nFPMoves-1]
			nFPMoves--
			progressed = true
		}
		if !progressed {
			// All remaining moves form disjoint cycles among fpArgRegs (XMM0..XMM7).
			var busy regMask
			busy = fpWritten
			for j := 0; j < nFPMoves; j++ {
				busy = busy.add(fpMoves[j].src).add(fpMoves[j].dst)
			}
			if f.calleeSavedABI {
				busy = busy.union(f.calleeSavedFPMask &^ f.calleeSaveFP)
			}
			scratch := regNone
			for r := Reg(0); r < 16; r++ {
				if !busy.has(r) {
					scratch = r
					break
				}
			}
			a.FMov(scratch, fpMoves[0].src, true)
			fpMoves[0].src = scratch
		}
	}
	f.selfTailEntry = f.a.Len()
	f.zeroDeclaredLocals(localScores)
	if hasFloatConst {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (hasSIMD) {
		f.preloadV128Consts(c.BodyBytes)
	}
	f.derivePinnedGlobals()
	f.preloadLoopIntConsts(hints)
	if err := f.runBody(c); err != nil {
		return 0, err
	}
	// Results are canonical now; this terminal return cannot use body caches.
	// Attempt cleanup owns observer restoration if epilogue emission panics.
	var returnGPWrites regallocWriteMask
	if regallocCheckEnabled {
		returnGPWrites = f.checkTerminalWrites()
	}
	f.storePinnedGlobals(true) // write dirty value-pinned globals back to their cells (all returns land here)
	if rN == 1 && !f.singleRegResult {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FLoadDisp(0, RSP, f.spillOff(0), rt == mtF64) // result -> XMM0
		} else {
			a.Load64(RAX, RSP, f.spillOff(0)) // result -> RAX
		}
	}
	if rN == 2 {
		// Both results converged to slots 0,1. singleRegResult is
		// reserved for one-result functions.
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FLoadDisp(0, RSP, f.spillOff(0), mtOf(f.ft.Results[0]) == mtF64)
			a.Load64(RAX, RSP, f.spillOff(1))
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			a.Load64(RAX, RSP, f.spillOff(0))
			a.FLoadDisp(0, RSP, f.spillOff(1), mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FLoadDisp(Reg(i), RSP, f.spillOff(i), mtOf(typ) == mtF64)
			}
		} else {
			a.Load64(RAX, RSP, f.spillOff(0))
			a.Load64(RDX, RSP, f.spillOff(1))
		}
	}
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FLoadDisp(Reg(i), RSP, f.spillOff(i), mtOf(typ) == mtF64)
		}
	} else if registerQuadResultsSupported && rN > 2 {
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FLoadDisp(Reg(fp), RSP, f.spillOff(i), mtOf(typ) == mtF64)
				fp++
			} else {
				a.Load64([]Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI}[gp], RSP, f.spillOff(i))
				gp++
			}
		}
	}
	// singleRegResult: every exit already produced the result in RAX/XMM0.
	// No trap-slot protocol on return: the runtime zeroes the trap cell before
	// entry, and a trap never returns through here (handler-jump).
	if f.memSizeRegionalLease {
		a.Load64(R15, RBX, -bdCurBytes)
	}
	f.restoreModuleGlobalRegionalLease()
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len() + 3
	a.AddRsp(0) // undo the frame; imm32 patched after body
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnGPWrites)
	}
	if buildfeatures.GC != 0 {
		f.emitNativeGCStubs()
	}
	if profileEnabled {
		f.collectProfileSources(internalOff)
	}
	f.emitTrapStubs()
	f.finalizeBranchFolds()

	f.elideRegisterOnlyFrame() // register-homed call-free leaf → frameSize 0
	if err := f.patchFrameSize(); err != nil {
		return 0, err
	}
	if hostAdapter {
		a.PatchRel32(adapterCall, internalOff)
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterShapeHash = shared.AdapterShapeHash(f.a.B[:f.stats.NativeSize.HostAdapterBytes], adapterCall, 4)
			f.stats.NativeSize.HostAdapterTailBytes = f.stats.NativeSize.HostAdapterBytes - f.adapterReturnOff
			f.stats.NativeSize.HostAdapterTailShapeHash = shared.AdapterShapeHash(f.a.B[f.adapterReturnOff:f.stats.NativeSize.HostAdapterBytes], -1, 0)
		}
	}
	return internalOff, nil
}

func sparseGlobalHintContains(hints []shared.GlobalHint, global uint32) bool {
	for _, hint := range hints {
		if hint.Index == global {
			return true
		}
	}
	return false
}

func selectModuleGlobalRegionalLease(enabled, touchesMemory, pinLocals, regABI, hasCall bool, inlinedCallees int, flags funcHintFlags, pins []moduleGlobalPin, globals []shared.GlobalHint) Reg {
	if !enabled || !touchesMemory || !pinLocals || !regABI || hasCall || inlinedCallees != 0 ||
		!flags.has(hintIntervalRegionStorage) || flags.has(hintHasControlFlow|hintUsesBulkMem) {
		return regNone
	}
	for _, pin := range pins {
		if !sparseGlobalHintContains(globals, pin.global) {
			return pin.reg
		}
	}
	return regNone
}

func (f *fn) restoreModuleGlobalRegionalLease() {
	if f.moduleGlobalRegionalLease != regNone {
		f.a.Load64(f.moduleGlobalRegionalLease, RSP, f.moduleGlobalRegionalLeaseOff())
	}
}

func (f *fn) moduleGlobalRegionalLeaseOff() int32 {
	return int32(f.frameHeaderBytes()) + int32(8*f.moduleGlobalRegionalLeaseSlot)
}

func (f *fn) patchFrameSize() error {
	frameBytes := f.frameSize()
	if !shared.NativeFrameFitsStackFence(frameBytes, shared.MaxNativeInboundCallBytes) {
		return fmt.Errorf("amd64: native frame %d bytes exceeds stack-fence headroom %d", frameBytes, shared.MaxNativeFrameBytes-shared.MaxNativeInboundCallBytes)
	}
	size := uint32(frameBytes)
	if diagnosticsEnabled && f.stats != nil {
		sites := len(f.sc.tailFrameSites) + 2
		f.stats.NativeSize.FrameAdjustmentBytes += 7 * sites
		deadPerSite := 0
		if size == 0 {
			deadPerSite = 7
		} else if size <= 127 {
			deadPerSite = 3
		}
		f.stats.NativeSize.DeadFrameReservationBytes += deadPerSite * sites
	}
	f.a.PatchU32(f.subRspAt, size)
	f.a.PatchU32(f.addRspAt, size)
	for _, site := range f.sc.tailFrameSites {
		f.a.PatchU32(site, size)
	}
	if buildfeatures.TailCall != 0 {
		f.finishLocalTailArgumentFlags(size)
	}
	return nil
}

// epilogue: copy results from their canonical slots to the results buffer, clear
// the trap slot, and return. Every reaching path (fallthrough end, return, br to
// the function label) has already placed the results in slots [0, resultN).
func (f *fn) epilogue() {
	// On panic, compileFuncAttempt retires the abandoned function's observer.
	var returnGPWrites regallocWriteMask
	if regallocCheckEnabled {
		returnGPWrites = f.checkTerminalWrites()
	}
	a := f.a
	f.storeModuleGlobals(RDX)        // Go exit: module-pinned registers → cells
	a.Load64(RDI, RSP, frResultsOff) // results ptr
	resSlot := 0
	out := int32(0)
	for _, rt := range f.ft.Results {
		if mtOf(rt) == mtV128 {
			f.mov128LoadDisp(0, RSP, f.spillOff(resSlot))
			f.mov128StoreDisp(RDI, out, 0)
			resSlot += 2
		} else {
			a.Load64(RAX, RSP, f.spillOff(resSlot))
			a.Store64(RDI, out, RAX)
			resSlot++
		}
		out += abiValSize(rt)
	}
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len() + 3
	a.AddRsp(0) // undo the frame; imm32 patched after body
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnGPWrites)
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
