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
	"github.com/wago-org/wago/internal/functionworkers"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/encoder/amd64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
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
var deadGCNewEnabled = true

// nativeGCStructAllocEnabled consumes collector-reserved handle runs and nursery
// chunks for admitted struct and array constructors. Rooted Go helpers remain the
// collection/refill path. Keep one differential kill switch for qualification.
var nativeGCStructAllocEnabled = true

// Keep array-register comparisons in one executable so Go code placement is
// identical on both sides. This switch changes compilation, not generated checks.
var nativeGCArrayScratchEnabled = true

// Struct allocation is hot enough to spend code bytes on a site-local fast
// path. The switch keeps shared-stub and inline measurements in one executable.
var nativeGCStructInlineEnabled = true

// Native struct allocation consumes canonical operand slots directly. Only a
// failed reservation prepares the synchronous Go-helper frame. The switch keeps
// the former eager marshaling path available for differential qualification.
var nativeGCStructDirectSlotsEnabled = true

// gcSharedStubsEnabled moves the common noncollecting compact-handle resolver
// into one module-owned leaf stub. The local call edge retains exact trap/source
// attribution. WAGO_AMD64_NO_GC_SHARED_STUBS=1 restores fully inline resolution
// for differential qualification and low-site-count crossover measurement.
var gcSharedStubsEnabled = true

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
var gcResolveReuseEnabled = true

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
var v128LocalPinsEnabled = true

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

func (f *zT1Fn) opt(option optimization.Option) bool {
	if f.coldLarge && option != (optimization.Option{}) && (option == optValueFacts || option == optCountedLoopLatch || option == optCompactLoopAlign32 || option == optBMI2Rorx || option == optRegMerge) {
		return false
	}
	return f.policy.EnabledResolvedOption(option)
}

type transient struct {
	lsPool         [][]locState
	lsPoolBytes    int
	inlineBasePool map[int]int
	endsPool       [][]uint32
	tmpRoots       []*elem
	tmpTypes       []machineType
	tmpTypes2      []machineType
	tmpCallTypes   []machineType
	tmpSavedLocals []localDef
	tmpFastLocals  []localDef
	tmpGCRoots     []bool
	tmpGCRoots2    []bool
	tmpGCOffsets   []uint32
	tmpFlushTypes  []machineType
	tmpRegs        []Reg
	tmpStackSlots  []uint32 // operand slot prefixes; successful native frames fit uint32 exactly
	tmpMoves       []regMove
	tmpLabels      []uint32
	tmpDeferred    []deferredArg
	tmpBelow       []*elem
	v128Pool       []poolConst // reusable 4/8/16-byte trailing rip-relative constants
	poolSites      []poolSite  // flat intrusive site lists; no per-constant allocation
	literalWords   []uint64    // packed compaction island plan; reusable per worker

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

func (f *zT1Fn) recordJumpTableFragment(start, end int, kind jumpTableFragmentKind) {
	sc := f.scratchState()
	if start < 0 || end < start || uint64(end) > uint64(^uint32(0)) {
		sc.fragmentOverflow = true
		return
	}
	sc.jumpTableFragments = append(sc.jumpTableFragments, jumpTableFragment{start: uint32(start), end: uint32(end), kind: kind})
}

type scratch struct {
	scalar shared.ScalarState

	amd64Features           shared.AMD64Features
	usedAMD64Features       shared.AMD64Features
	stack                   *stack // the valent-block operand stack
	globalRegCleanLen       int    // prefix of fnState.globalReg already filled with regNone
	t1Live                  shared.T1LocalLiveness
	localConstVal           [64]uint64
	stackCap                int  // deferred initial reservation for function-level fallback
	mappedOperands          bool // amortize mapping setup across a nontrivial module
	taskDirectCalls         bool // local direct calls cannot yield to a TinyGo task
	lazyCompile             bool // on-demand compilation of invoked functions only
	optLevel                shared.OptimizationLevel
	v6GCABI                 bool // cached WAGO_GC_PROFILE != "" per module compile
	sharedTailAdapterReturn bool
	v6NoExternRef           int8 // 0 = unknown, 1 = false, 2 = true
	v6FuncNoGC              []bool
	v6FuncReadOnly          []bool
	skipRailIR              bool
	railIR                  *irFunc
	railLocalTypes          []machineType
	railT2Locals            []irMachineType
	tierPlan                *moduleTierPlan
	calleeSavedGP           regMask
	calleeSavedFP           regMask
	calleeSaveFP16          bool
	calleeClobbers          []irCalleeClobber
	calleeReturnFacts       []analysis.ReturnFact
	lastReturnFact          analysis.ReturnFact
	privateGlobalOwner      []int32
	globalInitOnlyWriter    []int32
	startGlobalConsts       []shared.StartGlobalConst
	startReachable          []bool
	startFuncIdx            int
	lastRailIRClobber       irCalleeClobber
	controlCap              int        // target control frames, reserved with the first fallback
	asm                     *amd64.Asm // the x86-64 encoder byte buffer
	directPrepared          bool
	directPreparedBounded   bool
	rel32TailBound          bool // Rel32Sites uses the current function buffer's uncommitted tail
	localRefTailBound       bool // localRefs uses caller-owned compiler-arena tail scratch
	fragmentOverflow        bool
	policy                  CodegenPolicy
	classifier              wasm.ModuleInstructionClassifier
	bodyReader              wasm.Reader // only the outer body uses this cursor
	moduleTypes             moduleTypeCache
	memNoGrowMod            *wasm.Module
	memNoGrow               bool
	fnState                 zT1Fn // per-function compiler state, reused across the module
	attemptActive           bool
	relocs                  []callReloc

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
func (f *zT1Fn) scratchState() *scratch {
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
func serialStackArenaCap(m *wasm.Module, hints []funcHints, expandedLowering bool) int {
	if expandedLowering {
		return defaultStackArenaCap
	}
	return moduleStackArenaCap(m, hints)
}

func workerStackArenaCap(m *wasm.Module, hints []funcHints, expandedLowering bool) int {
	capHint := serialStackArenaCap(m, hints, expandedLowering)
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

func (f *zT1Fn) frameHeaderBytes() int {
	base := frameHdrBytes
	if f.compactFrameHeader {
		base = 0
	}
	return base + f.calleeSaveBytes
}

// prepareCompactGCFrameHeader remaps the frontend's collector-local identities
// through the final local-slot layout without allocating another table. EH fixed
// roots and malformed plans retain the established wrapper header.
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

const (
	// Accepted native frames are bounded below 256 KiB. Keep ample offset
	// headroom while using the remaining byte for the finalizer's 255-site cap.
	localSlotOffsetMask uint32 = 1<<24 - 1
	localSlotRefShift          = 24
)

func (f *zT1Fn) localOff(i int) int32 {
	return int32(f.frameHeaderBytes() + int(f.localSlot[i]&localSlotOffsetMask))
}
func (f *zT1Fn) localAddr(i int) int32 {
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
func (f *zT1Fn) ehFrameBytes() int {
	if f.moduleEH {
		return (f.ehTryCap*ehRecordSlots + f.ehRootCap*ehRootSlots) * 8
	}
	return 0
}
func (f *zT1Fn) ehRecordOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + index*ehRecordSlots*8)
}
func (f *zT1Fn) ehRootOff(index int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehTryCap*ehRecordSlots*8 + index*ehRootSlots*8)
}
func (f *zT1Fn) spillOff(k int) int32 {
	return int32(f.frameHeaderBytes() + 8*f.nLocalSlots + f.ehFrameBytes() + 8*k)
}

func (f *zT1Fn) immutableTable(tableIdx uint32) (immutableTableHint, bool) {
	if int(tableIdx) >= len(f.immutableTables) || !f.immutableTables[tableIdx].local {
		return immutableTableHint{}, false
	}
	return f.immutableTables[tableIdx], true
}

// frameSize is biased to ≡ 8 (mod 16): the function is entered with RSP ≡ 8
// (mod 16) after the trampoline's CALL and there is no frame-pointer push to
// re-align, so `sub rsp,frameSize` must land the body on a 16-aligned RSP to keep
// our own call sites correctly aligned.
func (f *zT1Fn) frameSize() int {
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
func (f *zT1Fn) elideRegisterOnlyFrame() bool {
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
	Workers           int
	OptimizationLevel shared.OptimizationLevel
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
	workers := 1
	hintWorkers := functionworkers.Resolve(opts.Workers, n, -1)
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
	allHints, hintSidecar, globalScores, err := computeModuleHintsWithWorkersResidencyPolicy(m, nGlobals, importedFuncs, hintWorkers, opts.Codegen.Module.GCTypeLayouts, opts.GCStructHelpers, policy, diagnosticsEnabled && (opts.Stats != nil || explainEnabled), true)
	if err != nil {
		return nil, fmt.Errorf("amd64: %w", err)
	}
	defer hintSidecar.close()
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
	}
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	requiresBMI2 := false
	var requiresBitCount uint8
	var usedAMD64Features shared.AMD64Features
	// Pre-size the module code buffer to roughly the final machine-code size
	// (lowering emits ~4-5 native bytes per wasm body byte, matching asmCapForBody).
	// Without this the buffer grows geometrically, and each reallocation copies the
	// whole accumulated code — on a 16 MB module that churns hundreds of MB of
	// garbage. Under-estimating only costs a tail append; it is never incorrect.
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
		sc := owner.prepare(serialStackArenaCap(m, allHints, expandedLowering))
		sc.mappedOperands = shouldMapOperands(totalBody)
		sc.taskDirectCalls = taskDirectCallModule(m, opts, allHints)
		sc.v6GCABI = opts.GCV6ABI
		sc.sharedTailAdapterReturn = moduleHasTailTransfer(allHints)
		sc.v6NoExternRef = 0
		if sc.v6GCABI && opts.GCFrameRoots != nil {
			sc.v6FuncNoGC, sc.v6FuncReadOnly = shared.ComputeV6FuncNoGC(m, opts.Codegen.Module.GCTypeLayouts)
		} else {
			sc.v6FuncNoGC = nil
			sc.v6FuncReadOnly = nil
		}
		sc.calleeSavedGP, sc.calleeSavedFP, sc.calleeSaveFP16 = moduleCalleeSavedMasks(m, opts, policy, allHints, modGlobals, guardMode)
		sc.calleeClobbers = buildAMD64CalleeClobbers(m, allHints, sc.calleeSavedGP)
		sc.privateGlobalOwner = hintSidecar.privateGlobalOwner
		sc.globalInitOnlyWriter = hintSidecar.globalInitOnlyWriter
		sc.startGlobalConsts = hintSidecar.startGlobalConsts
		sc.startReachable = hintSidecar.startReachable
		sc.startFuncIdx = hintSidecar.startFuncIdx
		tierPlan := planAMD64ModuleTiers(m, allHints, hostAdapters, len(hintSidecar.startGlobalConsts) > 0, opts.OptimizationLevel)
		needT1Setup := !railIREnabled || opts.OptimizationLevel == shared.OptNone || opts.OptimizationLevel == shared.OptFastCompile || tierPlan.T1Funcs > 0
		sc.optLevel = opts.OptimizationLevel
		sc.tierPlan = &tierPlan
		sc.amd64Features = opts.AMD64Features
		sc.asm.BitCountState = opts.BitCountFeatures & 0x07
		sc.policy = policy
		sc.classifier = classifier
		sc.moduleTypes = moduleTypes
		if needT1Setup {
			sc.reserveLocalScratch(serialLocalScratchCapacity(allHints))
			if ctrlCap := moduleControlFrameCap(m, allHints); ctrlCap != 0 {
				sc.reserveControlFrames(ctrlCap)
			}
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
		pressureNext := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
		pressureStep := 0
		if opts.MemoryPressureAt == 0 && codeCap >= 6<<20 {
			pressureStep = codeCap / 3
			pressureNext = pressureStep
		}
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
		var relocArena []callReloc
		var relocScratch *coreruntime.ScratchArena
		if relocCap >= 2048 {
			dataCap := relocCap*2 + 65536
			dataBytes := dataCap * int(unsafe.Sizeof(callReloc{}))
			if a, err := coreruntime.NewScratchArena(dataBytes + 4096); err == nil && a != nil {
				if db := a.AllocAligned(dataBytes, int(unsafe.Alignof(callReloc{}))); len(db) == dataBytes {
					relocArena = unsafe.Slice((*callReloc)(unsafe.Pointer(&db[0])), dataCap)[:0]
					relocScratch = a
				} else {
					_ = a.Close()
				}
			}
		}
		if relocScratch == nil {
			relocArena = make([]callReloc, 0, relocCap)
		} else {
			defer func() {
				relocs = nil
				relocArena = nil
				_ = relocScratch.Close()
			}()
		}
		var hints funcHintView
		var waveGroups [][]int
		var funcWave []uint32
		var callsImport []bool
		var waveClobberOut []irCalleeClobber
		var calleeReturnFacts []analysis.ReturnFact
		var waveReturnOut []analysis.ReturnFact
		if waveClobberSummaryEnabledAMD64 && !policy.CompactNative && literalOffsets == nil && n > 1 && n <= 512 && opts.GCFrameRoots == nil && !opts.Profile && !opts.SourceMaps && !opts.UnwindMaps {
			var initClobbers []irCalleeClobber
			waveGroups, funcWave, callsImport, initClobbers = buildModuleSCCWavesAMD64(m, allHints, hostAdapters)
			if len(waveGroups) > 1 {
				if sc.calleeClobbers == nil {
					sc.calleeClobbers = make([]irCalleeClobber, n)
				}
				for idx := range initClobbers {
					if initClobbers[idx].GlobalsValid && !sc.calleeClobbers[idx].GlobalsValid {
						sc.calleeClobbers[idx].WrittenGlobals = initClobbers[idx].WrittenGlobals
						sc.calleeClobbers[idx].WritesHighGlobal = initClobbers[idx].WritesHighGlobal
						sc.calleeClobbers[idx].NoMemWrite = initClobbers[idx].NoMemWrite
						sc.calleeClobbers[idx].NoGCWrite = initClobbers[idx].NoGCWrite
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
			var fnCode []byte
			var rl []callReloc
			var internalOff int
			directPreparedLeaf := !hints.flags.has(hintHasLoop|hintTouchesMemory|hintHasCall|hintUsesBulkMem|hintMutatesTable|hintHasTailCall|hintModuleEH|hintHasSIMD) &&
				len(m.Code[i].BodyBytes) <= 96 && hints.nLocals <= 8 && len(modGlobals) == 0 && len(opts.Codegen.Module.GCTypeLayouts) == 0
			canRailIR := railIREnabled && !sc.skipRailIR && !directPreparedLeaf && !hints.flags.has(hintModuleEH) && !profileEnabled && !opts.Interruptible && !policy.CompactNative && len(opts.CustomInstructions) == 0
			compiledRailIR := false
			if canRailIR {
				if ft, ok := m.LocalFuncType(i); ok {
					gcRoots := opts.GCFrameRoots.Function(i)
					if gcRoots != nil && gcRoots.Candidate {
						gcRoots.Exact = true
						gcRoots.ResetSafepoints()
						gcRoots.ResetCallsites()
						gcRoots.FrameBytes = 0
						gcRoots.AdapterReturnOffset = 0
					}
					sc.lastRailIRClobber = irCalleeClobber{}
					if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
						m, opts.Codegen.Module.GCTypeLayouts, i, m.Code[i].BodyBytes, ft, hints.nLocals,
						hostAdapters[i], guardMode, opts.Interruptible, modGlobals, &hints,
						gcRoots, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions,
						immutableTables, referenceWrapperTargets, sc,
					); rErr == nil {
						fnCode, rl, internalOff = rCode, rRelocs, rInternal
						if diagnosticsEnabled && st != nil {
							st.FunctionAttempts++
						}
						compiledRailIR = true
					}
				}
			}
			if !compiledRailIR {
				fnCode, rl, internalOff, err = (*zT1Fn)(nil).compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, moduleHasSIMD, modGlobals, &hints, immutableTables, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions, opts.GCFrameRoots.Function(i), st, sc, referenceWrapperTargets, opts.Codegen.Module.GCBodyViews)
			}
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
			if adapters != nil && !sc.sharedTailAdapterReturn {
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
			if !pressureDone && opts.MemoryPressure != nil && len(codeBuffer.Bytes()) >= pressureNext {
				opts.MemoryPressure()
				if pressureStep > 0 {
					pressureNext += pressureStep
					if pressureNext > codeCap {
						pressureDone = true
					}
				} else {
					pressureDone = true
				}
			}
			return nil
		}
		compileWorkers := functionworkers.Resolve(opts.Workers, n, totalBody)
		canParallelWave := compileWorkers > 1 && totalBody >= 16<<10 && !profileEnabled && !regallocCheckEnabled &&
			opts.Stats == nil && !policy.CompactNative && len(opts.CustomInstructions) == 0 && opts.GCFrameRoots == nil &&
			literalOffsets == nil
		if canParallelWave && len(waveGroups) > 2 {
			waveGroups = buildTwoWaveGroups(n, allHints)
			if funcWave != nil {
				for w, grp := range waveGroups {
					for _, idx := range grp {
						funcWave[idx] = uint32(w)
					}
				}
			}
		}
		commitParallelWave := func(grp []int, res []parallelCompiledFunc, recordClobber bool, myWave uint32) error {
			for pos, i := range grp {
				r := &res[pos]
				if pad := functionStartPadding(len(codeBuffer.Bytes()), len(m.Code[i].BodyBytes), hostAdapters[i], allHints[i], policy); pad != 0 {
					if err := codeBuffer.AppendZeros(pad); err != nil {
						return fmt.Errorf("amd64: grow code image: %w", err)
					}
				}
				code := codeBuffer.Bytes()
				entry[i] = len(code)
				internalEntry[i] = len(code) + r.internalOff
				if recordClobber {
					recordAMD64ClobberSummaryInto(i, r.relocs, allHints[i], callsImport[i], r.lastRailIRClobber, sc.calleeSavedGP, sc.calleeSavedFP, sc.calleeClobbers, waveClobberOut, myWave, funcWave)
					if r.returnFact.Flags != 0 {
						waveReturnOut[i] = r.returnFact
					}
				}
				requiresBMI2 = requiresBMI2 || r.requiresBMI2
				requiresBitCount |= r.requiresBitCount
				usedAMD64Features |= r.usedAMD64Features
				if r.directPrepared {
					directPrepared = markDirectPrepared(directPrepared, n, i)
				}
				if r.directPreparedBounded {
					directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
				}
				gcHelperUses |= r.gcHelperUses
				atomicHelperUses |= r.atomicHelperUses
				if r.gcDeadBatchLayout != 0 {
					if gcDeadBatchLayouts == nil {
						gcDeadBatchLayouts = make([]uint64, n)
					}
					gcDeadBatchLayouts[i] = r.gcDeadBatchLayout
				}
				if r.gcI31Induction {
					gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
				}
				if r.gcReducedBounded {
					gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
				}
				relocs[i] = r.relocs
				if err := codeBuffer.Append(r.code); err != nil {
					return fmt.Errorf("amd64: grow code image: %w", err)
				}
			}
			return nil
		}
		if len(waveGroups) > 1 {
			for w, grp := range waveGroups {
				if w > 0 {
					sc.calleeReturnFacts = calleeReturnFacts
				}
				record := w < len(waveGroups)-1
				if canParallelWave && len(grp) >= 2 {
					res, err := compileWaveParallel(grp, compileWorkers, m, opts, policy, guardMode, boundsFacts, moduleHasSIMD, modGlobals, hostAdapters, allHints, hintSidecar, immutableTables, referenceWrapperTargets, sc)
					if err != nil {
						return nil, err
					}
					if err := commitParallelWave(grp, res, record, uint32(w)); err != nil {
						return nil, err
					}
				} else {
					for _, i := range grp {
						if err := emitFunc(i, record, uint32(w)); err != nil {
							return nil, err
						}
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
		} else if canParallelWave && n >= 2 {
			allIdx := make([]int, n)
			for i := range allIdx {
				allIdx[i] = i
			}
			res, err := compileWaveParallel(allIdx, compileWorkers, m, opts, policy, guardMode, boundsFacts, moduleHasSIMD, modGlobals, hostAdapters, allHints, hintSidecar, immutableTables, referenceWrapperTargets, sc)
			if err != nil {
				return nil, err
			}
			if err := commitParallelWave(allIdx, res, false, 0); err != nil {
				return nil, err
			}
		} else {
			for i := range m.Code {
				if err := emitFunc(i, false, 0); err != nil {
					return nil, err
				}
			}
		}
		sc.tierPlan = nil
		sc.optLevel = shared.OptAuto
		sc.memNoGrowMod = nil
		sc.calleeClobbers = nil
		sc.calleeReturnFacts = nil
		waveClobberOut = nil
		waveReturnOut = nil
		calleeReturnFacts = nil
		hintSidecar.localScore = nil
		hintSidecar.localLastGet = nil
		hintSidecar.localEventMeta = nil
		hintSidecar.sparseGlobals = nil
		hintSidecar.residencyShadow = nil
		hintSidecar.loopIntConsts = nil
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
		if sc.sharedTailAdapterReturn {
			stubCode, stubOffsets = appendSharedTailAdapterReturnStubsAMD64(stubCode, stubOffsets, relocs, m, modGlobals)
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
			if sc.sharedTailAdapterReturn && opts.GCFrameRoots != nil {
				for i := range m.Code {
					if plan := opts.GCFrameRoots.Function(i); plan != nil && plan.AdapterReturnOffset == 0 {
						if ft, ok := m.LocalFuncType(i); ok {
							if s := sharedTailAdapterShape(ft); s >= 0 && entry[i] < internalEntry[i] {
								kind := sharedTailAdapterStubKind(s)
								if stubOffsets[kind] >= 0 {
									plan.AdapterReturnOffset = uint32(stubBase + stubOffsets[kind] - entry[i])
								}
							}
						}
					}
				}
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
		var fixupStaging *coreruntime.CodeBuffer
		if codeBuffer.BeginStagingFixups() {
			fixupStaging = codeBuffer
		}
		if err := patchModuleRelocsReclaimOrder(code, entry, internalEntry, relocs, stubBase, stubOffsets, fixupStaging, waveGroups); err != nil {
			return nil, err
		}
		if err := patchModuleLiteralRelocs(code, entry, literalWords, literalOffsets, literalBase, moduleLiterals); err != nil {
			return nil, err
		}
		if fixupStaging != nil {
			fixupStaging.ReclaimStagingImage()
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

	panic("amd64: unreachable parallel compilation path")
}

func serialLocalScratchCapacity(allHints []funcHints) int {
	maxLocals := 0
	for i := range allHints {
		// localCount is the complete parameter-plus-declared-local population.
		maxLocals = max(maxLocals, int(allHints[i].localCount))
	}
	return maxLocals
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

func patchModuleRelocs(code []byte, entry, internalEntry []int, relocs [][]callReloc, stubBase int, stubOffsets [gcSharedStubMax]int) error {
	return patchModuleRelocsReclaimOrder(code, entry, internalEntry, relocs, stubBase, stubOffsets, nil, nil)
}

func patchModuleRelocsReclaimOrder(code []byte, entry, internalEntry []int, relocs [][]callReloc, stubBase int, stubOffsets [gcSharedStubMax]int, staging *coreruntime.CodeBuffer, waveGroups [][]int) error {
	if len(entry) < len(relocs) {
		return fmt.Errorf("amd64: relocation entry table has %d functions, want at least %d", len(entry), len(relocs))
	}
	patchOne := func(i int) error {
		base := entry[i]
		if base < 0 || base > len(code) {
			return fmt.Errorf("amd64: invalid function %d entry %#x for %d-byte code image", i, base, len(code))
		}
		if staging != nil && len(relocs[i]) != 0 {
			staging.ReclaimStagingFixups(base)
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
		return nil
	}
	if len(waveGroups) > 1 {
		for _, grp := range waveGroups {
			for _, i := range grp {
				if err := patchOne(i); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i := range relocs {
		if err := patchOne(i); err != nil {
			return err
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
	var allHints []funcHints
	var hintArena *coreruntime.ScratchArena
	closeArenaOnErr := true
	defer func() {
		if closeArenaOnErr && hintArena != nil {
			_ = hintArena.Close()
		}
	}()
	if n >= 512 {
		hintsBytes := n * int(unsafe.Sizeof(funcHints{}))
		if a, err := coreruntime.NewScratchArena(hintsBytes + 4096); err == nil && a != nil {
			if hb := a.AllocAlignedZeroed(hintsBytes, int(unsafe.Alignof(funcHints{}))); len(hb) == hintsBytes {
				allHints = unsafe.Slice((*funcHints)(unsafe.Pointer(&hb[0])), n)
				hintArena = a
			} else {
				_ = a.Close()
			}
		}
	}
	if allHints == nil {
		allHints = make([]funcHints, n)
	}
	totalBodyBytes := 0
	for i := range m.Code {
		totalBodyBytes += len(m.Code[i].BodyBytes)
	}
	largeFastHints := !detailedResidency && totalBodyBytes > 512<<10 && n > 128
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
		intervalStorage := false
		wideScores := !largeFastHints && policy.EnabledOption(optWideLocalPins) && count > 64 && count <= maxWideLocalPinsLocals && !storageModuleEH && len(gcTypeLayouts) == 0
		scoreCount := count
		if largeFastHints {
			scoreCount = 0
		} else if count > maxScoredLocals && !intervalStorage && !wideScores {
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
	collectLoopIntConsts := policy.EnabledOption(optWideLoopIntConst) && !largeFastHints
	var agg []int64
	if nGlobals > 0 && n > 0 {
		agg = make([]int64, nGlobals)
	}
	memory64 := false
	if mt, ok := m.MemoryType(0); ok {
		memory64 = mt.Limits.Addr64
	}
	if !collectLoopIntConsts && !largeFastHints && parallelHintScanEligible(m, nGlobals, workers) {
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
			if largeFastHints {
				scoreCount = 0
			}
			sparseAccum.Reset(nGlobals)
			var hScore []uint32
			if scoreCount > 0 {
				hScore = localScores[scoreAt : scoreAt+scoreCount]
			}
			h := funcHintsWithStorage(hScore)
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
			h.inlineCallSites = allHints[i].inlineCallSites
			var err error
			var loopBits [2]int64
			var loopCount uint8
			h, loopBits, loopCount, err = scanner.scanFuncBodyWithLoopIntConsts(m.Code[i], nLocals, nGlobals, uint32(importedFuncs+i), h, &eligibilityTracker, memory64, m, &classifier, gcTypeLayouts, gcStructHelpers, allHints, importedFuncs, &sparseAccum, collectLoopIntConsts)
			if err != nil {
				return nil, funcHintSidecar{}, nil, fmt.Errorf("function %d hints: %w", i, err)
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
		if allHints[i].flags.has(hintHasTailCall) {
			allHints[i].immediateFreeOps |= funcTailCallHintMask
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
	privateGlobalOwner := computePrivateGlobalOwners(m, nGlobals, allHints, sparseGlobals)
	globalInitOnlyWriter := computeGlobalInitOnlyWriters(m, nGlobals, allHints, sparseGlobals)
	startGlobalConsts, startReachable, startFuncIdx := shared.ComputeStartGlobalConsts(m, globalInitOnlyWriter)
	closeArenaOnErr = false
	return allHints, funcHintSidecar{localScore: localScores, localLastGet: localLastGets, localEventMeta: localEventMeta, sparseGlobals: sparseGlobals, residencyShadow: residencyShadow, loopIntConsts: loopIntConsts, privateGlobalOwner: privateGlobalOwner, globalInitOnlyWriter: globalInitOnlyWriter, startGlobalConsts: startGlobalConsts, startReachable: startReachable, startFuncIdx: startFuncIdx, arena: hintArena}, agg, nil
}

// summarizeHintResidency uses the same bounded event tape and planner for
// serial and parallel scans. Each worker owns its tape; output slots are
// assigned in function order before workers start.
func summarizeHintResidency(tape *shared.LocalEventTape, nLocals int) shared.ResidencyShadowSummary {
	return shared.PlanResidencyTransitionShadow(tape.Events, nLocals, 0, tape.Overflow)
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
