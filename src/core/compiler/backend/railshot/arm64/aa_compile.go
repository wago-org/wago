// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/internal/functionworkers"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"math/bits"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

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

func asmCapForBody(bodyLen int) int {
	// A direct lowering usually emits several native bytes per wasm byte. Reserve
	// enough for small/medium functions to avoid repeated encoder slice growth,
	// but clamp so a huge wasm body cannot force a huge speculative allocation.
	const (
		minAsmCap = 128
		maxAsmCap = 64 << 10
	)
	capHint := 128 + bodyLen*8
	if capHint < minAsmCap {
		return minAsmCap
	}
	if capHint > maxAsmCap {
		return maxAsmCap
	}
	return capHint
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

func (o *compileScratchOwner) prepare(stackCap int) *scratch {
	o.scratch.stack = &o.stack
	o.scratch.asm = &o.asm
	o.scratch.stackCap = stackCap
	return &o.scratch
}

var (
	staticSerialCompileScratch      compileScratchOwner
	staticSerialCompileScratchInUse atomic.Bool
)

func takeSerialCompileScratch() *compileScratchOwner {
	if !staticSerialCompileScratchInUse.Swap(true) {
		return &staticSerialCompileScratch
	}
	if owner := idleSerialCompileScratch.Swap(nil); owner != nil {
		return owner
	}
	return new(compileScratchOwner)
}

func releaseSerialCompileScratch(owner *compileScratchOwner) {
	isStatic := owner == &staticSerialCompileScratch
	if !retainIdleControlStorage {
		*owner = compileScratchOwner{}
		if isStatic {
			staticSerialCompileScratchInUse.Store(false)
		} else {
			idleSerialCompileScratch.CompareAndSwap(nil, owner)
		}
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
	trapSites := owner.scratch.trapSites
	var tmpRoots []nodeID
	var tmpTypes []machineType
	var tmpGCOffsets []uint32
	var localType []machineType
	var localSlot []uint32
	var locals []localDef
	for i := range trapSites {
		if c := cap(trapSites[i]); c > 0 && c <= 64 {
			trapSites[i] = trapSites[i][:0]
		} else {
			trapSites[i] = nil
		}
	}
	if c := cap(owner.scratch.tmpRoots); c > 0 && c <= 128 {
		tmpRoots = owner.scratch.tmpRoots[:0]
	}
	if c := cap(owner.scratch.tmpTypes); c > 0 && c <= 128 {
		tmpTypes = owner.scratch.tmpTypes[:0]
	}
	if c := cap(owner.scratch.tmpGCOffsets); c > 0 && c <= 128 {
		tmpGCOffsets = owner.scratch.tmpGCOffsets[:0]
	}
	if c := cap(owner.scratch.fnState.localType); c > 0 && c <= 128 {
		localType = owner.scratch.fnState.localType[:0]
	}
	if c := cap(owner.scratch.fnState.localSlot); c > 0 && c <= 128 {
		localSlot = owner.scratch.fnState.localSlot[:0]
	}
	if c := cap(owner.scratch.fnState.locals); c > 0 && c <= 128 {
		locals = owner.scratch.fnState.locals[:0]
	}
	if runtime.GOOS == "darwin" {
		// Keep only fixed-size numeric workspaces in the idle owner. Each
		// recognizer resets its plan before inspecting another function.
		// Each entry owns at most maxRetainedEndsBufSites branch offsets.
		endsPool = owner.scratch.endsPool
	}
	if owner.scratch.railIR != nil {
		releaseIRFunc(owner.scratch.railIR)
	}
	*owner = compileScratchOwner{scratch: scratch{
		ctrl:       frames,
		transient:  transient{endsPool: endsPool, tmpRoots: tmpRoots, tmpTypes: tmpTypes, tmpGCOffsets: tmpGCOffsets},
		ctrlMerges: merges,
		trapSites:  trapSites,
		fnState:    zT1Fn{localType: localType, localSlot: localSlot, locals: locals},
	}}
	if isStatic {
		staticSerialCompileScratchInUse.Store(false)
		return
	}
	idleSerialCompileScratch.CompareAndSwap(nil, owner)
}

func (sc *scratch) ensureTargetStack() {
	if sc.stack.first != nil {
		return
	}
	var arena *operandArena
	if sc.mappedOperands {
		arena = newOperandArenaWithLimit(sc.retainedNodeLimit())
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
	if cap(sc.fnState.localType) < capacity {
		sc.fnState.localType = make([]machineType, 0, capacity)
	} else {
		sc.fnState.localType = sc.fnState.localType[:0]
	}
	if cap(sc.fnState.localSlot) < capacity {
		sc.fnState.localSlot = make([]uint32, 0, capacity)
	} else {
		sc.fnState.localSlot = sc.fnState.localSlot[:0]
	}
	if cap(sc.fnState.locals) < capacity {
		sc.fnState.locals = make([]localDef, 0, capacity)
	} else {
		sc.fnState.locals = sc.fnState.locals[:0]
	}
}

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

func expandedStackLowering(opts CompileOptions) bool {
	return len(opts.CustomInstructions) != 0 || opts.GCTypeSubtypingRefTest || opts.GCStructHelpers || opts.GCArrayHelpers
}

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
	clear(sc.ctrlMerges[:len(sc.ctrlMerges)])
	clear(sc.ctrlExtras[:len(sc.ctrlExtras)])
	sc.ctrlExtras = sc.ctrlExtras[:0]
	sc.ctrlExtraFree = 0
	clear(sc.ctrlRoots[:len(sc.ctrlRoots)])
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

var errSmallFrameOverflow = errors.New("arm64: small frame slot overflow")

func nativeFrameStackFenceHeadroom(makesCalls bool) int {
	overhead := shared.MaxNativeInboundCallBytes
	if makesCalls {
		overhead += 16 // FP/LR record is stored before the body-frame fence check.
	}
	return shared.MaxNativeFrameBytes - overhead
}

// CompileModuleWith compiles every local function. ElideBoundsChecks elides the
// inline linear-memory bounds check, relying on a guard-page mapping + SIGSEGV
// handler (the caller must back memory with runtime guard pages).
func CompileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {
	if !opts.ARM64FeaturesSet {
		opts.ARM64Features = shared.ARM64HostFeatures()
	}
	if opts.ARM64Features&^shared.ARM64KnownFeatures != 0 {
		return nil, fmt.Errorf("arm64: unknown CPU feature mask %#x", opts.ARM64Features)
	}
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
	selection, err := resolveSelection(opts)
	if err != nil {
		return nil, fmt.Errorf("arm64: %w", err)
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
	if guardMode {
		// Memory64 modules cannot use 32-bit guard pages and always require explicit
		// 64-bit bounds checks. Disabling guardMode at module level pins memSize in
		// X27 across host adapters and functions, avoiding a basedata load on every
		// Memory64 access and enabling range-checked NEON vectorization.
		if mt0, ok := m.MemoryType(0); ok && mt0.Limits.Addr64 {
			guardMode = false
		}
	}
	// P6.1 elision is on unless disabled per-compile (opts) or globally (env).
	boundsFacts := policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts
	n := len(m.Code)
	workers := 1
	hintWorkers := functionworkers.Resolve(opts.Workers, n, -1)
	entry, internalEntry := shared.ModuleEntries(n)
	importedFuncs := m.ImportedFuncCount()
	nGlobals := m.GlobalCount()
	var hintStart time.Time
	if diagnosticsEnabled && (opts.Stats != nil || explainEnabled) {
		hintStart = time.Now()
	}
	var hintScratch *moduleHintScratch
	if hintWorkers <= 1 && !staticHintScratchInUse.Swap(true) {
		hintScratch = &staticHintScratch
		defer staticHintScratchInUse.Store(false)
	}
	allHints, hintSidecar, globalScores, err := computeModuleHintsWithGrowCallsScratch(m, nGlobals, importedFuncs, hintWorkers, policy, diagnosticsEnabled && (opts.Stats != nil || explainEnabled), opts.GrowCalls, hintScratch)
	if err != nil {
		return nil, fmt.Errorf("arm64: %w", err)
	}
	defer hintSidecar.close()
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
	}
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	tierPlan := planARM64ModuleTiers(m, allHints, hostAdapters, len(hintSidecar.startGlobalConsts) > 0, opts.OptimizationLevel)
	skipRailIR := opts.OptimizationLevel == shared.OptNone || opts.OptimizationLevel == shared.OptFastCompile
	needT1Setup := !railIREnabled || skipRailIR || tierPlan.T1Funcs > 0
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range allHints {
		if tierPlan.Tiers[i] != tierT1 {
			allHints[i].flags.assign(hintPreservesCallerPins, false)
			continue
		}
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
	// Retain enough headroom for dense large images: a 3x estimate forced
	// another allocation and copy of esbuild's entire code buffer.
	codeCap := shared.TaperedModuleCodeCapacity(totalBody, n, 32, 28, 768<<10)
	gcHelpers := opts.GCStructHelpers || opts.GCArrayHelpers
	if gcHelpers && codeCap < 64<<10 {
		gcCap := 128*n + totalBody*10
		if gcCap > codeCap {
			codeCap = min(gcCap, 64<<10)
		}
	}
	moduleTypes := buildModuleTypeCache(m, totalBody)
	mapOperands := opts.MapOperandScratch && shouldMapOperands(totalBody)
	requiresLSE := false
	var usedARM64Features shared.ARM64Features
	if workers <= 1 {
		relocs := newCallRelocTable(n, relocCap)
		defer relocs.close()
		// Keep the serial compiler as a distinct fast path: one reusable scratch,
		// no goroutines, channels, worker metadata, or intermediate arena.
		expandedLowering := expandedStackLowering(opts)
		owner := takeSerialCompileScratch()
		defer releaseSerialCompileScratch(owner)
		stackCap := defaultStackArenaCap
		if needT1Setup {
			stackCap = serialStackArenaCap(m, allHints, expandedLowering)
		}
		sc := owner.prepare(stackCap)
		sc.taskDirectCalls = taskDirectCallModule(m, opts, allHints, immutableTable)
		sc.arm64Features = opts.ARM64Features
		sc.v6GCABI = opts.GCV6ABI
		sc.v6NoRefRegABI = false
		sc.sharedTailAdapterReturn = moduleHasTailTransfer(allHints)
		if sc.v6GCABI && opts.GCFrameRoots != nil {
			sc.v6FuncNoGC, sc.v6FuncReadOnly = computeV6FuncNoGC(m, opts.Codegen.Module.GCTypeLayouts)
		} else {
			sc.v6FuncNoGC = nil
			sc.v6FuncReadOnly = nil
		}
		sc.calleeSavedGP, sc.calleeSavedFP = moduleCalleeSavedMasks(m, opts, policy, allHints, modGlobals, guardMode)
		sc.calleeClobbers = nil
		sc.privateGlobalOwner = hintSidecar.privateGlobalOwner
		sc.globalInitOnlyWriter = hintSidecar.globalInitOnlyWriter
		sc.startGlobalConsts = hintSidecar.startGlobalConsts
		sc.startReachable = hintSidecar.startReachable
		sc.startFuncIdx = hintSidecar.startFuncIdx
		sc.tierPlan = &tierPlan
		sc.optLevel = opts.OptimizationLevel
		sc.skipRailIR = skipRailIR
		defer func() {
			sc.optLevel = shared.OptAuto
			sc.skipRailIR = false
		}()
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
		var fnScratchArena *coreruntime.ScratchArena
		if streamingImage {
			if a, aerr := coreruntime.NewScratchArena(1 << 20); aerr == nil && a != nil {
				fnScratchArena = a
				functionScratch = a.RawBytes()[:0]
			}
		}
		var functionStaging *coreruntime.CodeBuffer
		defer func() {
			if functionStaging != nil {
				_ = functionStaging.Close()
			}
			if fnScratchArena != nil {
				_ = fnScratchArena.Close()
			}
		}()
		pressureNext := shared.PressureThreshold(opts.MemoryPressureAt, codeCap)
		pressureStep := 0
		if opts.MemoryPressureAt == 0 && codeCap >= 8<<20 {
			pressureNext = codeCap / 2
		}
		var waveGroups [][]int
		var funcWave []uint32
		var calleeClobbers []calleeClobberSummary
		var waveClobberOut []calleeClobberSummary
		var calleeReturnFacts []analysis.ReturnFact
		var waveReturnOut []analysis.ReturnFact
		if waveClobberSummaryEnabled && railIREnabled && (tierPlan.T2Funcs > 0 || tierPlan.T3Funcs > 0) && !policy.CompactNative && n > 1 && n <= 2048 && totalBody <= 1024<<10 && opts.GCFrameRoots == nil && !opts.Profile && !opts.SourceMaps && !opts.UnwindMaps {
			waveGroups, funcWave, calleeClobbers = buildModuleSCCWaves(m, allHints, hostAdapters)
			if len(waveGroups) > 1 {
				waveClobberOut = make([]calleeClobberSummary, n)
				if n <= 512 {
					calleeReturnFacts = make([]analysis.ReturnFact, n)
					waveReturnOut = make([]analysis.ReturnFact, n)
				}
			} else {
				waveGroups = nil
			}
		}
		emitFunc := func(i int, recordClobber bool, wave uint32) error {
			var st *CodegenStats
			if diagnosticsEnabled && ms != nil {
				st = &CodegenStats{RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
				ms.Funcs[i] = st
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
							return err
						}
						pad -= n
					}
					streamingImage = codeBuffer.StreamingStaging()
				} else if err := codeBuffer.AppendZeros(pad); err != nil {
					return fmt.Errorf("arm64: grow code image: %w", err)
				}
			}
			code := codeBuffer.Bytes()
			entry[i] = len(code)
			var tail []byte
			if streamingImage {
				bodyLen := len(m.Code[i].BodyBytes)
				if bodyLen >= 48<<10 {
					// Reserve virtual space without retaining a large Go heap buffer
					// between functions. Unusually expansive native output can still
					// grow off the mapping through the assembler's ordinary append.
					reserve := min(bodyLen, 16<<20) * 6
					functionStaging, _ = coreruntime.NewStagingCodeBuffer(reserve)
					if functionStaging != nil {
						if fnScratchArena == nil {
							functionScratch = nil
						}
						tail, err = functionStaging.AppendTail(0)
						if err != nil {
							return fmt.Errorf("arm64: reserve function staging: %w", err)
						}
					}
				}
				if functionStaging == nil {
					need := asmCapForBody(bodyLen)
					if fnScratchArena != nil && need <= cap(functionScratch) {
						tail = functionScratch[:0]
					} else {
						if cap(functionScratch) < need {
							functionScratch = make([]byte, 0, need)
						}
						tail = functionScratch[:0]
					}
				}
			} else {
				asmCap := asmCapForBody(len(m.Code[i].BodyBytes))
				if gcHelpers {
					asmCap = min(max(asmCap, 128+len(m.Code[i].BodyBytes)*8), codeCap)
				}
				tail, err = codeBuffer.AppendTail(asmCap)
				if err != nil {
					return fmt.Errorf("arm64: grow code image: %w", err)
				}
			}
			sc.asm.B = tail
			sc.lastReturnFact = analysis.ReturnFact{}
			hints := hintSidecar.viewAt(allHints[i], i)
			var fnCode []byte
			var rl []callReloc
			var internalOff int
			var err error
			directPreparedLeaf := !hints.flags.has(hintHasLoop|hintTouchesMemory|hintHasCall|hintHasNonDirectCall|hintUsesBulkMem|hintMutatesTable|hintModuleEH|hintModuleSIMD) &&
				len(m.Code[i].BodyBytes) <= 96 && hints.nLocals <= 8 && len(modGlobals) == 0 && len(opts.Codegen.Module.GCTypeLayouts) == 0
			canRailIR := railIREnabled && !sc.skipRailIR && !directPreparedLeaf && !profileEnabled && !opts.Interruptible && !policy.CompactNative && len(opts.CustomInstructions) == 0 && !hints.flags.has(hintPreservesCallerPins)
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
					sc.fnState.requiresLSE = false
					sc.fnState.usedARM64Features = 0
					if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
						m, opts.Codegen.Module.GCTypeLayouts, i, m.Code[i].BodyBytes, ft, hints.nLocals,
						hostAdapters[i], guardMode, opts.Interruptible, modGlobals, &hints,
						gcRoots, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions,
						allHints, immutableTable, policy, sc,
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
				fnCode, rl, internalOff, err = (*zT1Fn)(nil).compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, modGlobals, &hints, immutableTable, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.GCFrameRoots.Function(i), opts.CustomInstructions, st, allHints, policy, sc)
			}
			if err != nil {
				return fmt.Errorf("arm64: function %d: %w", i, err)
			}
			if recordClobber {
				scanCode := fnCode
				if tailBytes := sc.codeTailDataBytes; tailBytes > 0 && len(fnCode)-tailBytes >= internalOff {
					scanCode = fnCode[:len(fnCode)-tailBytes]
				}
				recordClobberSummaryInto(i, scanCode, internalOff, rl, allHints[i], calleeClobbers, waveClobberOut, wave, funcWave)
				if waveReturnOut != nil && sc.lastReturnFact.Flags != 0 {
					waveReturnOut[i] = sc.lastReturnFact
				}
			}
			requiresLSE = requiresLSE || sc.fnState.requiresLSE
			usedARM64Features |= sc.fnState.usedARM64Features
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
				return fmt.Errorf("arm64: module call relocations exceed 32-bit range")
			}
			if streamingImage {
				if err := codeBuffer.AppendStreamed(fnCode); err != nil {
					return fmt.Errorf("arm64: write code image: %w", err)
				}
				if diagnosticsEnabled && ms != nil {
					peak := uint64(cap(fnCode)) + uint64(codeBuffer.StreamingScratchCapacity())
					ms.Compile.EmissionScratchPeak = max(ms.Compile.EmissionScratchPeak, peak)
				}
				streamingImage = codeBuffer.StreamingStaging()
				if functionStaging != nil {
					sc.asm.B = nil
					if err := functionStaging.Close(); err != nil {
						return fmt.Errorf("arm64: release function staging: %w", err)
					}
					functionStaging = nil
				} else if fnScratchArena != nil {
					sc.asm.B = nil
					functionScratch = fnScratchArena.RawBytes()[:0]
				} else {
					functionScratch = retainStreamedFunctionScratch(sc.asm, fnCode)
				}
			} else {
				if !codeBuffer.CommitTail(fnCode) && !codeBuffer.AdoptHeapImage(fnCode) {
					if err := codeBuffer.Append(fnCode); err != nil {
						return fmt.Errorf("arm64: grow code image: %w", err)
					}
				}
				codeBuffer.ReclaimStagingPrefix()
			}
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
			adapterTails == nil && adapters == nil
		if canParallelWave && len(waveGroups) > 2 {
			// Collapse deep SCC chains into 2 waves (leaves -> callers) to maximize
			// multi-core utilization while preserving leaf callee clobber summaries.
			waveGroups = buildTwoWaveGroups(n, allHints)
			if funcWave != nil {
				for w, grp := range waveGroups {
					for _, idx := range grp {
						funcWave[idx] = uint32(w)
					}
				}
			}
		}
		commitParallelWave := func(grp []int, res []parallelCompiledFunc, recordClobber bool, wave uint32) error {
			for pos, i := range grp {
				r := &res[pos]
				if pad := functionStartPadding(len(codeBuffer.Bytes()), len(m.Code[i].BodyBytes), hostAdapters[i], allHints[i], policy); pad != 0 {
					if streamingImage {
						var zero [64]byte
						for pad > 0 {
							n := min(pad, len(zero))
							if err := codeBuffer.AppendStreamed(zero[:n]); err != nil {
								return err
							}
							pad -= n
						}
						streamingImage = codeBuffer.StreamingStaging()
					} else if err := codeBuffer.AppendZeros(pad); err != nil {
						return fmt.Errorf("arm64: grow code image: %w", err)
					}
				}
				code := codeBuffer.Bytes()
				entry[i] = len(code)
				internalEntry[i] = len(code) + r.internalOff
				if recordClobber {
					scanCode := r.code
					if r.codeTailDataBytes > 0 && len(r.code)-r.codeTailDataBytes >= r.internalOff {
						scanCode = r.code[:len(r.code)-r.codeTailDataBytes]
					}
					recordClobberSummaryInto(i, scanCode, r.internalOff, r.relocs, allHints[i], calleeClobbers, waveClobberOut, wave, funcWave)
					if waveReturnOut != nil && r.returnFact.Flags != 0 {
						waveReturnOut[i] = r.returnFact
					}
				}
				requiresLSE = requiresLSE || r.requiresLSE
				usedARM64Features |= r.usedARM64Features
				if r.directPrepared {
					directPrepared = markDirectPrepared(directPrepared, n, i)
				}
				if r.directPreparedLight {
					directPreparedLight = markDirectPrepared(directPreparedLight, n, i)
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
				if !relocs.appendFunction(i, r.relocs) {
					return fmt.Errorf("arm64: module call relocations exceed 32-bit range")
				}
				if streamingImage {
					if err := codeBuffer.AppendStreamed(r.code); err != nil {
						return fmt.Errorf("arm64: write code image: %w", err)
					}
					streamingImage = codeBuffer.StreamingStaging()
				} else {
					if err := codeBuffer.Append(r.code); err != nil {
						return fmt.Errorf("arm64: grow code image: %w", err)
					}
					codeBuffer.ReclaimStagingPrefix()
				}
			}
			return nil
		}
		if len(waveGroups) > 1 {
			for w, grp := range waveGroups {
				if w > 0 {
					sc.calleeClobbers = calleeClobbers
					sc.calleeReturnFacts = calleeReturnFacts
				}
				record := w < len(waveGroups)-1
				if canParallelWave && len(grp) >= 2 {
					res, err := compileWaveParallel(grp, compileWorkers, m, opts, policy, guardMode, boundsFacts, modGlobals, hostAdapters, allHints, hintSidecar, immutableTable, sc)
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
							calleeClobbers[idx] = waveClobberOut[idx]
						}
						if waveReturnOut != nil && waveReturnOut[idx].Flags != 0 {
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
			res, err := compileWaveParallel(allIdx, compileWorkers, m, opts, policy, guardMode, boundsFacts, modGlobals, hostAdapters, allHints, hintSidecar, immutableTable, sc)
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
		if streamingImage {
			if err := codeBuffer.FlushStreaming(); err != nil {
				return nil, fmt.Errorf("arm64: flush code image: %w", err)
			}
			codeBuffer.ReleaseStreamingScratch()
		}
		if fnScratchArena != nil {
			functionScratch = nil
			sc.asm.B = nil
			_ = fnScratchArena.Close()
			fnScratchArena = nil
		}
		sc.tierPlan = nil
		sc.memNoGrowMod = nil
		sc.calleeClobbers = nil
		sc.calleeReturnFacts = nil
		waveClobberOut = nil
		waveReturnOut = nil
		calleeClobbers = nil
		calleeReturnFacts = nil
		hostAdapters = nil
		directPreparedBounded = mergeGCReducedBounds(resolveBoundedPreparedEntries(m, directPreparedBounded, allHints, relocs, immutableTable), gcReducedBounded)
		allHints = nil
		hintSidecar.close()
		hintSidecar = funcHintSidecar{}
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
		if sc.sharedTailAdapterReturn && needsSharedAdapterReturnStubs(&relocs) {
			stubBase := len(codeBuffer.Bytes())
			tail, err := codeBuffer.AppendTail(512)
			if err != nil {
				return nil, fmt.Errorf("arm64: grow shared tail-adapter stubs: %w", err)
			}
			stub, offs := emitSharedTailAdapterReturnStubs(tail, m, modGlobals)
			if !codeBuffer.CommitTail(stub) {
				return nil, fmt.Errorf("arm64: commit shared tail-adapter stubs")
			}
			for s := range 4 {
				relocs.sharedAdapterReturnOff[s] = stubBase + offs[s]
			}
			if opts.GCFrameRoots != nil {
				for i := range m.Code {
					if plan := opts.GCFrameRoots.Function(i); plan != nil && plan.AdapterReturnOffset == 0 {
						if ft, ok := m.LocalFuncType(i); ok {
							if s := sharedTailAdapterShape(ft); s >= 0 && entry[i] < internalEntry[i] {
								plan.AdapterReturnOffset = uint32(relocs.sharedAdapterReturnOff[s] - entry[i])
							}
						}
					}
				}
			}
			moduleOther += len(stub)
		}
		code := codeBuffer.Bytes()
		finalizeModuleNativeSize(ms, len(code), moduleOther, len(codeBuffer.Mapping()))
		if profileEnabled && opts.Profile {
			recordProfileRegions(ms, entry, importedFuncs, len(code), len(code)-moduleOther, moduleOther)
		}
		var fixupStaging *coreruntime.CodeBuffer
		if codeBuffer.BeginStagingFixups() {
			fixupStaging = codeBuffer
		}
		if err := patchCallRelocsReclaimOrder(code, entry, internalEntry, &relocs, fixupStaging, waveGroups, ms); err != nil {
			return nil, err
		}
		relocs.close()
		ms.finalizeCompileResourceStats()
		if diagnosticsEnabled && explainEnabled && ms != nil {
			fmt.Fprint(os.Stderr, ms.String())
		}
		if requiresLSE {
			usedARM64Features |= shared.ARM64LSE
		}
		if opts.DeferCodeMapping && !codeBuffer.IsStaging() {
			code, err = codeBuffer.TakeHeap()
			if err != nil {
				return nil, fmt.Errorf("arm64: transfer heap code image: %w", err)
			}
			return &a64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, RequiredARM64Features: uint32(usedARM64Features), RequiresARM64LSE: requiresLSE, Code: code, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedLight: directPreparedLight, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: immutableTable.local}, nil
		}
		// Keep the pages touched by relocation resident for the first call.
		keepCodeBuffer = true
		return &a64.CompiledModule{GCHelperUses: gcHelperUses, AtomicHelperUses: atomicHelperUses, GCDeadInductionLayouts: gcDeadBatchLayouts, GCI31Inductions: gcI31Inductions, RequiredARM64Features: uint32(usedARM64Features), RequiresARM64LSE: requiresLSE, Code: code, CodeImage: codeBuffer, Entry: entry, InternalEntry: internalEntry, DirectPrepared: directPrepared, DirectPreparedLight: directPreparedLight, DirectPreparedBounded: directPreparedBounded, PreparedIsolatedTables: immutableTable.local}, nil
	}

	panic("arm64: unreachable parallel compilation path")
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

func serialLocalScratchCapacity(allHints []funcHints) int {
	maxLocals := 0
	for i := range allHints {
		// localCount is the complete parameter-plus-declared-local population.
		maxLocals = max(maxLocals, int(allHints[i].localCount))
	}
	return maxLocals
}

func patchCallRelocsReclaim(code []byte, entry, internalEntry []int, relocs *callRelocTable, staging *coreruntime.CodeBuffer, diagnostics ...*ModuleStats) error {
	return patchCallRelocsReclaimOrder(code, entry, internalEntry, relocs, staging, nil, diagnostics...)
}

func patchCallRelocsReclaimOrder(code []byte, entry, internalEntry []int, relocs *callRelocTable, staging *coreruntime.CodeBuffer, waveGroups [][]int, diagnostics ...*ModuleStats) error {
	if len(entry) < relocs.functions() {
		return fmt.Errorf("arm64: relocation entry table has %d functions, want at least %d", len(entry), relocs.functions())
	}
	asm := &a64.Asm{B: code}
	patchOne := func(i int) error {
		base := entry[i]
		functionRelocs := relocs.serialFunction(i)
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
			if rl.sharedAdapterReturn {
				if rl.target >= 4 || !patchSharedAdapterReturnAddr(asm, base+int(rl.at), relocs.sharedAdapterReturnOff[rl.target]) {
					return fmt.Errorf("arm64: invalid shared tail-adapter relocation in function %d", i)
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
	for i := 0; i < relocs.functions(); i++ {
		if err := patchOne(i); err != nil {
			return err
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

type moduleHintScratch struct {
	allHints       []funcHints
	localScores    []uint32
	localLastGets  []uint32
	localEventMeta []uint32
}

var (
	staticHintScratch      moduleHintScratch
	staticHintScratchInUse atomic.Bool
)

func computeModuleHintsWithGrowCalls(m *wasm.Module, nGlobals, importedFuncs, workers int, policy CodegenPolicy, detailedResidency bool, growCalls *shared.GrowCallSummary) ([]funcHints, funcHintSidecar, []int64, error) {
	return computeModuleHintsWithGrowCallsScratch(m, nGlobals, importedFuncs, workers, policy, detailedResidency, growCalls, nil)
}

func computeModuleHintsWithGrowCallsScratch(m *wasm.Module, nGlobals, importedFuncs, workers int, policy CodegenPolicy, detailedResidency bool, growCalls *shared.GrowCallSummary, hs *moduleHintScratch) ([]funcHints, funcHintSidecar, []int64, error) {
	n := len(m.Code)
	var allHints []funcHints
	var hintArena *coreruntime.ScratchArena
	closeArenaOnErr := true
	defer func() {
		if closeArenaOnErr && hintArena != nil {
			_ = hintArena.Close()
		}
	}()
	if hs != nil && n <= 256 {
		if cap(hs.allHints) < n {
			hs.allHints = make([]funcHints, n)
		} else {
			hs.allHints = hs.allHints[:n]
			clear(hs.allHints)
		}
		allHints = hs.allHints
	} else if n >= 512 {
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
		intervalStorage := false
		scoreCount := count
		if largeFastHints {
			scoreCount = 0
		} else if count > maxScoredLocals && !intervalStorage {
			scoreCount = maxScoredLocals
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
	var sharedScoreCount, savedScoreSlots int
	if n >= minSharedZeroScoreFunctions && totalScores >= minSharedZeroScoreSlots && intervalFunctions == 0 {
		sharedScoreCount, savedScoreSlots = sharedZeroLocalScoreCount(m, allHints, totalScores, intervalFunctions)
	}
	shareZeroScores := savedScoreSlots != 0
	scoreStorage := totalScores - savedScoreSlots
	var localScores []uint32
	if hs != nil && scoreStorage <= 2048 {
		if cap(hs.localScores) < scoreStorage {
			hs.localScores = make([]uint32, scoreStorage)
		} else {
			hs.localScores = hs.localScores[:scoreStorage]
			clear(hs.localScores)
		}
		localScores = hs.localScores
	} else {
		localScores = make([]uint32, scoreStorage)
	}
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
	var localLastGets []uint32
	if hs != nil && lastGetCount <= 2048 {
		if cap(hs.localLastGets) < lastGetCount {
			hs.localLastGets = make([]uint32, lastGetCount)
		} else {
			hs.localLastGets = hs.localLastGets[:lastGetCount]
			clear(hs.localLastGets)
		}
		localLastGets = hs.localLastGets
	} else {
		localLastGets = make([]uint32, lastGetCount)
	}
	eventMetaCount := intervalFunctions * 2
	var localEventMeta []uint32
	if hs != nil && eventMetaCount <= 512 {
		if cap(hs.localEventMeta) < eventMetaCount {
			hs.localEventMeta = make([]uint32, eventMetaCount)
		} else {
			hs.localEventMeta = hs.localEventMeta[:eventMetaCount]
			clear(hs.localEventMeta)
		}
		localEventMeta = hs.localEventMeta
	} else {
		localEventMeta = make([]uint32, eventMetaCount)
	}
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
	collectLoopIntConsts := policy.EnabledOption(optLoopIntConst) && !largeFastHints
	collectLoopMemoryBases := policy.EnabledOption(optLoopMemoryBase) && !largeFastHints
	if !largeFastHints && parallelHintScanEligible(m, nGlobals, workers) {
		var parallelEH bool
		var err error
		sparseGlobals, loopIntConsts, intervalRangeAt, parallelEH, err = scanModuleHintsParallel(m, nGlobals, importedFuncs, workers, allHints, localScores, localLastGets, compactLastGets, intervalFunctions, localEventMeta, residencyShadow, eventReserve, detailedResidency, collectLoopIntConsts, collectLoopMemoryBases, sharedScoreCount)
		if err != nil {
			return nil, funcHintSidecar{}, nil, err
		}
		moduleEH = moduleEH || parallelEH
		for _, gh := range sparseGlobals {
			agg[gh.Index] += int64(gh.Score)
		}
	} else {
		if nGlobals > 0 && len(m.Code) > 64 {
			sparseGlobals = make([]shared.GlobalHint, 0, min(len(m.Code), 2048))
		}
		var sparseAccum shared.GlobalHintAccumulator
		eligibilityTracker := newGlobalEligibilityTracker(nGlobals)
		scoreAt := sharedScoreCount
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
			if largeFastHints {
				scoreCount = 0
			}
			sharedScores := shareZeroScores && allHints[i].immediateFreeOps&transientSharedZeroScoreMask != 0
			scoreStart := scoreAt
			if sharedScores {
				scoreStart = 0
			}
			sparseAccum.Reset(nGlobals)
			var hScore []uint32
			if scoreCount > 0 {
				hScore = localScores[scoreStart : scoreStart+scoreCount]
			}
			h := funcHintsWithStorage(hScore)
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
			h.localStart = uint32(scoreStart)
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
			if !sharedScores {
				scoreAt += scoreCount
			}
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
	// Propagate hintHasInlineLoopCall through small loop-called wrappers (e.g.
	// operator/method wrappers calling core runtime helpers like add/mul/cmp).
	// In eager compilation, cap at < 64 functions so large multi-function modules
	// do not pull dozens of cold non-loop helpers out of Level 1.
	if len(allHints) > 1 && len(allHints) < 64 {
		propClassifier := wasm.NewModuleInstructionClassifier(m, true)
		var propImm wasm.InstructionImmediate
		propHop := func(maxCallerBytes, maxCalleeBytes int) {
			var newlyMarked []int
			for i := range allHints {
				if !allHints[i].flags.has(hintHasInlineLoopCall) || !allHints[i].flags.has(hintHasCall) {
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
						if li >= 0 && li < len(allHints) && !allHints[li].flags.has(hintHasInlineLoopCall) {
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
				allHints[li].flags.set(hintHasInlineLoopCall)
			}
		}
		propHop(512, 4096)
		propHop(2048, 512)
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
	propagateCalleePreservesFP(m, allHints)
	if buildfeatures.ExceptionHandling != 0 && moduleEH && !storageModuleEH {
		localScores = compactEHLocalScores(allHints, localScores)
		localLastGets = nil
		localEventMeta = nil
		residencyShadow = nil
		intervalRangeAt = 0
	}
	privateGlobalOwner := computePrivateGlobalOwners(m, nGlobals, allHints, sparseGlobals)
	globalInitOnlyWriter := computeGlobalInitOnlyWriters(m, nGlobals, allHints, sparseGlobals)
	startGlobalConsts, startReachable, startFuncIdx := shared.ComputeStartGlobalConsts(m, globalInitOnlyWriter)
	closeArenaOnErr = false
	return allHints, funcHintSidecar{
		localScore:             localScores,
		localLastGet:           localLastGets,
		localEventMeta:         localEventMeta,
		residencyShadow:        residencyShadow,
		loopIntConsts:          loopIntConsts,
		sparseGlobals:          sparseGlobals,
		privateGlobalOwner:     privateGlobalOwner,
		globalInitOnlyWriter:   globalInitOnlyWriter,
		startGlobalConsts:      startGlobalConsts,
		startReachable:         startReachable,
		startFuncIdx:           startFuncIdx,
		localLastGetRangeCount: uint32(intervalRangeAt / 2),
		arena:                  hintArena,
	}, agg, nil
}

// computePrivateGlobalOwners identifies non-imported, non-exported mutable scalar
// globals referenced by at most one local function in the module. Returns a slice
// indexed by global index: local funcIdx if uniquely owned, -1 if unused, -2 if
// shared across multiple functions, imported, exported, immutable, or non-scalar.
func computePrivateGlobalOwners(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	owner := make([]int32, nGlobals)
	for i := range owner {
		owner[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			owner[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok || !gt.Mutable {
			owner[g] = -2
			continue
		}
		vt := wasm.GlobalValueType(gt)
		if vt.Kind() == wasm.ValRef {
			owner[g] = -2
			continue
		}
		switch mtOf(vt) {
		case mtI32, mtI64, mtF32, mtF64:
		default:
			owner[g] = -2
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			owner[ex.Index.Index] = -2
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || owner[g] == -2 {
				continue
			}
			if owner[g] == -1 {
				owner[g] = int32(fnIdx)
			} else if owner[g] != int32(fnIdx) {
				owner[g] = -2
			}
		}
	}
	return owner
}

// computeGlobalInitOnlyWriters identifies non-imported, non-exported globals
// that are either never written by any global.set (-1) or only written by a
// single uncalled, non-table-referenced local function W (when the module has
// no imported functions that could re-enter W). For every function funcIdx != W,
// such globals are immutable for the entire duration of the call.
func computeGlobalInitOnlyWriters(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	writer := make([]int32, nGlobals)
	for i := range writer {
		writer[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			writer[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok {
			writer[g] = -2
			continue
		}
		if !gt.Mutable {
			writer[g] = -1
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			if gt, ok := m.GlobalTypeByIndex(uint32(ex.Index.Index)); ok && gt.Mutable {
				writer[ex.Index.Index] = -2
			}
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			if !gh.Written {
				continue
			}
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || writer[g] == -2 {
				continue
			}
			if writer[g] == -1 {
				writer[g] = int32(fnIdx)
			} else if writer[g] != int32(fnIdx) {
				writer[g] = -2
			}
		}
	}
	hasCandidate := false
	for g := 0; g < nGlobals; g++ {
		if writer[g] >= 0 {
			hasCandidate = true
			break
		}
	}
	// If the module has imported functions or non-ElemFuncs element segments,
	// we cannot prove an uncalled sole-writer function won't be re-entered;
	// keep only never-written (-1) globals.
	hasImports := m.ImportedFuncCount() > 0
	var inTable []bool
	nonFuncElems := false
	if hasCandidate && !hasImports {
		importedFuncs := m.ImportedFuncCount()
		for _, e := range m.Elements {
			if e.Kind.Kind != wasm.ElemFuncs {
				nonFuncElems = true
				break
			}
			for _, fidx := range e.Kind.Funcs {
				li := int(fidx) - importedFuncs
				if li >= 0 && li < len(allHints) {
					if inTable == nil {
						inTable = make([]bool, len(allHints))
					}
					inTable[li] = true
				}
			}
		}
		if !nonFuncElems {
			cl := wasm.NewModuleInstructionClassifier(m, true)
			exprHasRefFunc := func(e wasm.Expr) bool {
				if shared.BodyHasRefFunc(e.BodyBytes, &cl) {
					return true
				}
				for _, in := range e.Instrs {
					if in.Kind == wasm.InstrRefFunc {
						return true
					}
				}
				return false
			}
			for i := range m.Globals {
				if exprHasRefFunc(m.Globals[i].Init) {
					nonFuncElems = true
					break
				}
			}
			if !nonFuncElems {
				for i := range m.Tables {
					if m.Tables[i].Init != nil && exprHasRefFunc(*m.Tables[i].Init) {
						nonFuncElems = true
						break
					}
				}
			}
			if !nonFuncElems {
				for i := range m.Code {
					if exprHasRefFunc(m.Code[i].Body) || shared.BodyHasRefFunc(m.Code[i].BodyBytes, &cl) {
						nonFuncElems = true
						break
					}
				}
			}
		}
	}
	anyUseful := false
	for g := 0; g < nGlobals; g++ {
		w := writer[g]
		if w >= 0 {
			if hasImports || nonFuncElems || int(w) >= len(allHints) || allHints[w].directCallRefs > 0 || (inTable != nil && inTable[w]) {
				writer[g] = -2
			} else {
				anyUseful = true
			}
		} else if w == -1 {
			if gt, ok := m.GlobalTypeByIndex(uint32(g)); ok && gt.Mutable {
				anyUseful = true
			}
		}
	}
	if !anyUseful {
		return nil
	}
	return writer
}

const (
	minSharedZeroScoreFunctions = 512
	minSharedZeroScoreSlots     = 8192
	maxSharedZeroScoreBodyBytes = 64 << 10
	minSavedZeroScoreSlots      = 4096
	// Used only while assigning hint storage, then replaced by the scan result.
	transientSharedZeroScoreMask = uint16(1 << 10)
)

// sharedZeroLocalScoreCount identifies byte-backed functions that cannot
// touch Wasm locals. Their scores share one immutable zero vector; the other
// functions keep separate dense vectors. Raw immediates resembling local
// opcodes only cause conservative rejection. The byte budget bounds this
// additional proof; unchecked functions keep their ordinary storage.
// Interval regions keep their own score and event ranges and never share.
func sharedZeroLocalScoreCount(m *wasm.Module, hints []funcHints, totalScores, intervalFunctions int) (sharedCount, savedSlots int) {
	if len(m.Code) < minSharedZeroScoreFunctions || totalScores < minSharedZeroScoreSlots || intervalFunctions != 0 {
		return 0, 0
	}
	remaining, sharedSlots := maxSharedZeroScoreBodyBytes, 0
	for i := range m.Code {
		body := m.Code[i].BodyBytes
		if len(body) == 0 {
			continue
		}
		if len(body) > remaining {
			break
		}
		remaining -= len(body)
		if bytes.IndexAny(body, "\x20\x21\x22") >= 0 {
			continue
		}
		count := retainedLocalScoreCount(hints[i])
		if count == 0 {
			continue
		}
		hints[i].immediateFreeOps |= transientSharedZeroScoreMask
		sharedCount = max(sharedCount, count)
		sharedSlots += count
	}
	savedSlots = sharedSlots - sharedCount
	if savedSlots < minSavedZeroScoreSlots {
		for i := range hints {
			hints[i].immediateFreeOps &^= transientSharedZeroScoreMask
		}
		return 0, 0
	}
	return sharedCount, savedSlots
}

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
			hint.preparedIndex = buildImmutablePreparedIndex(m, hint.preparedTargets)
			hint.internalEntries = !shared.LocalFuncRefsMayEscape(m)
			hint.monomorphicTarget = immutableLocalTableTarget(m)
		}
		return hint
	}
	return immutableTableHint{monomorphicTarget: -1}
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

func (sc *scratch) cacheInitialStackChunk() {
	if cap(sc.stack.first) != defaultStackArenaCap {
		return
	}
	sc.resetOperandScratch()
	sc.stack.cacheInitialChunk()
}

func globalRegIsDirty(state Reg) bool {
	return state != regNone && state&globalRegDirty != 0
}

func (c *sharedTrapBodyCluster) reset() { c.n = 0 }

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

func (sc *scratch) finishStackFunction() {
	_, reserved := sc.stack.nodeMemory()
	if reserved > sc.nodeScratchPeak {
		sc.nodeScratchPeak = reserved
	}
	limit := sc.retainedNodeLimit()
	if reserved <= limit {
		return
	}
	sc.resetOperandScratch()
	sc.nodeScratchDiscarded += sc.stack.finishFunctionWithLimit(limit)
}

func (sc *scratch) retainedNodeLimit() uint64 {
	if sc.nodeRetainedLimit != 0 {
		return uint64(sc.nodeRetainedLimit)
	}
	return shared.MaxRetainedStackArenaBytes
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

func directPreparedMarked(bits []uint64, bit int) bool {
	return bit >= 0 && bit>>6 < len(bits) && bits[bit>>6]&(uint64(1)<<uint(bit&63)) != 0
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

type immutablePreparedIndex struct {
	valid      bool
	monoTarget map[uint64]int
	keyTargets map[uint64][]int
	c8         [256]uint32
	c16        map[uint16]uint32
	c32        map[uint32]uint32
}

func buildImmutablePreparedIndex(m *wasm.Module, targets []uint64) *immutablePreparedIndex {
	if len(targets) == 0 {
		return nil
	}
	imported := m.ImportedFuncCount()
	idx := &immutablePreparedIndex{
		valid:      true,
		monoTarget: make(map[uint64]int),
		keyTargets: make(map[uint64][]int),
		c16:        make(map[uint16]uint32),
		c32:        make(map[uint32]uint32),
	}
	for wi, word := range targets {
		for word != 0 {
			bit := bits.TrailingZeros64(word)
			word &= word - 1
			local := wi*64 + bit
			if local >= len(m.Code) {
				continue
			}
			declared, valid := m.FuncTypeIndex(uint32(imported + local))
			if !valid {
				idx.valid = false
				return idx
			}
			candidate, valid := m.StructuralTypeKeyChecked(declared.Index)
			if !valid {
				idx.valid = false
				return idx
			}
			if prev, exists := idx.monoTarget[candidate]; !exists {
				idx.monoTarget[candidate] = local
				idx.c8[candidate&0xff]++
				idx.c16[uint16(candidate)]++
				idx.c32[uint32(candidate)]++
			} else if prev != local {
				idx.monoTarget[candidate] = -1
			}
			idx.keyTargets[candidate] = append(idx.keyTargets[candidate], local)
		}
	}
	return idx
}

// immutablePreparedTableTypePreservesPins proves that every possible non-null
// target accepted by one call_indirect signature uses the caller-pin-preserving
// internal ABI. Targets of other table signatures cannot pass the ordinary
// dynamic type check and therefore do not constrain this call site.
func immutablePreparedTableTypePreservesPins(m *wasm.Module, targets []uint64, idx *immutablePreparedIndex, hints []funcHints, typeIdx uint32) bool {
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
	if idx != nil {
		if !idx.valid {
			return false
		}
		for _, acceptedKey := range accepted {
			for _, target := range idx.keyTargets[acceptedKey] {
				if target < len(hints) && !hints[target].flags.has(hintPreservesCallerPins) {
					return false
				}
			}
		}
		return true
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

func callSafePinPool(pool []Reg) []Reg {
	safe := pool[:0]
	for _, reg := range pool {
		if reg >= X19 && reg <= X25 {
			safe = append(safe, reg)
		}
	}
	return safe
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

func globalRegIsFloat(state Reg) bool { return state != regNone && state&globalRegFloat != 0 }

func abiValSize(t wasm.ValType) int32 {
	if wasm.EqualValType(t, wasm.V128) {
		return 16
	}
	return 8
}

const sharedAdapterTailBranchBytes = 4

type adapterTailInfo struct {
	function  uint32
	returnOff uint32
	endOff    uint32
	group     uint32
}

type adapterTailKey struct {
	hash uint64
	len  int
}

type adapterTailGroup struct {
	templateOff int
	length      int
	count       int
	sharedOff   int
}

func shareAdapterTailsCodeBuffer(codeBuffer *coreruntime.CodeBuffer, entry, internalEntry []int, relocs *callRelocTable, infos []adapterTailInfo, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats) (int, error) {
	oldLen := len(codeBuffer.Bytes())
	groups, infos, sharedBytes := planSharedAdapterTails(codeBuffer.Bytes(), entry, infos)
	if sharedBytes == 0 || !adapterTailIslandInRange(oldLen, sharedBytes) {
		return 0, nil
	}
	if _, err := codeBuffer.AppendSpace(sharedBytes); err != nil {
		return 0, fmt.Errorf("arm64: grow shared adapter tail island: %w", err)
	}
	code := codeBuffer.Bytes()
	newLen, err := compactSharedAdapterTails(code, oldLen, entry, internalEntry, relocs, roots, ms, groups, infos, sharedBytes)
	if err != nil {
		return 0, err
	}
	if err := codeBuffer.Truncate(newLen); err != nil {
		return 0, fmt.Errorf("arm64: truncate shared adapter tails: %w", err)
	}
	return sharedBytes, nil
}

func shareAdapterTails(code []byte, entry, internalEntry []int, relocs *callRelocTable, infos []adapterTailInfo, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats) ([]byte, int, error) {
	oldLen := len(code)
	groups, infos, sharedBytes := planSharedAdapterTails(code, entry, infos)
	if sharedBytes == 0 || !adapterTailIslandInRange(oldLen, sharedBytes) {
		return code, 0, nil
	}
	code = append(code, make([]byte, sharedBytes)...)
	newLen, err := compactSharedAdapterTails(code, oldLen, entry, internalEntry, relocs, roots, ms, groups, infos, sharedBytes)
	if err != nil {
		return nil, 0, err
	}
	return code[:newLen], sharedBytes, nil
}

func adapterTailIslandInRange(codeBytes, sharedBytes int) bool {
	// The island is placed at the end. Conservatively retain local tails once
	// the complete image can span ARM64 B's signed 26-bit word displacement.
	return codeBytes >= 0 && sharedBytes >= 0 && codeBytes <= (1<<27)-sharedBytes
}

func planSharedAdapterTails(code []byte, entry []int, infos []adapterTailInfo) ([]adapterTailGroup, []adapterTailInfo, int) {
	groups := make([]adapterTailGroup, 0, 16)
	byKey := make(map[adapterTailKey][]int, 16)
	for infoIndex := range infos {
		info := &infos[infoIndex]
		info.group = ^uint32(0)
		i := int(info.function)
		if info.returnOff == 0 || info.endOff-info.returnOff <= sharedAdapterTailBranchBytes || i >= len(entry) {
			continue
		}
		start, end := entry[i]+int(info.returnOff), entry[i]+int(info.endOff)
		if start < 0 || end > len(code) || start >= end || start%4 != 0 || end%4 != 0 {
			continue
		}
		tail := code[start:end]
		if !adapterTailPositionIndependent(tail) {
			continue
		}
		key := adapterTailKey{hash: shared.AdapterShapeHash(tail, -1, 0), len: len(tail)}
		group := -1
		for _, candidate := range byKey[key] {
			g := &groups[candidate]
			if bytes.Equal(tail, code[g.templateOff:g.templateOff+g.length]) {
				group = candidate
				break
			}
		}
		if group < 0 {
			group = len(groups)
			groups = append(groups, adapterTailGroup{templateOff: start, length: len(tail)})
			byKey[key] = append(byKey[key], group)
		}
		groups[group].count++
		info.group = uint32(group)
	}

	sharedBytes := 0
	admitted := make([]bool, len(groups))
	for i := range groups {
		g := &groups[i]
		if g.count*g.length <= g.count*sharedAdapterTailBranchBytes+g.length {
			continue
		}
		admitted[i] = true
		g.sharedOff = sharedBytes
		sharedBytes += g.length
	}
	if sharedBytes == 0 {
		return nil, nil, 0
	}
	admittedInfos := infos[:0]
	for _, info := range infos {
		if int(info.group) < len(admitted) && admitted[info.group] {
			admittedInfos = append(admittedInfos, info)
		}
	}
	return groups, admittedInfos, sharedBytes
}

func adapterTailPositionIndependent(tail []byte) bool {
	if len(tail)&3 != 0 {
		return false
	}
	for off := 0; off < len(tail); off += 4 {
		word := rdWord(tail, off)
		if isPCRelativeWord(word) || word&0x3b000000 == 0x18000000 {
			return false
		}
	}
	return true
}

func compactSharedAdapterTails(code []byte, oldLen int, entry, internalEntry []int, relocs *callRelocTable, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats, groups []adapterTailGroup, infos []adapterTailInfo, sharedBytes int) (int, error) {
	// Save one exact template per admitted group in the appended range before
	// compaction overwrites function-local tails.
	for i := range groups {
		g := &groups[i]
		if g.count*g.length <= g.count*sharedAdapterTailBranchBytes+g.length {
			continue
		}
		copy(code[oldLen+g.sharedOff:], code[g.templateOff:g.templateOff+g.length])
	}

	src, dst, removed := 0, 0, 0
	infoIndex := 0
	for i := range entry {
		oldEntry, oldInternal := entry[i], internalEntry[i]
		entry[i] = oldEntry - removed
		var info *adapterTailInfo
		if infoIndex < len(infos) && int(infos[infoIndex].function) == i {
			info = &infos[infoIndex]
			infoIndex++
		}
		sharedTail := info != nil
		if sharedTail {
			branch := oldEntry + int(info.returnOff)
			end := oldEntry + int(info.endOff)
			keepEnd := branch + sharedAdapterTailBranchBytes
			copy(code[dst:], code[src:keepEnd])
			dst += keepEnd - src
			src = end
			deleted := end - keepEnd
			removed += deleted
			functionRelocs := relocs.serialFunction(i)
			for j := range functionRelocs {
				if functionRelocs[j].at >= info.endOff {
					functionRelocs[j].at -= uint32(deleted)
				}
			}
			if roots != nil {
				if plan := roots.Function(i); plan != nil {
					plan.ShiftCallsiteReturnOffsets(info.endOff, uint32(deleted))
				}
			}
			if (diagnosticsEnabled && ms != nil) && i < len(ms.Funcs) && ms.Funcs[i] != nil {
				native := &ms.Funcs[i].NativeSize
				native.TotalBytes -= deleted
				native.HostAdapterBytes -= deleted
				native.HostAdapterTailBytes = sharedAdapterTailBranchBytes
				ms.Funcs[i].CodeBytes -= deleted
				ms.Funcs[i].GCCodeBytes.Total -= deleted
			}
		}
		internalEntry[i] = oldInternal - removed
	}
	copy(code[dst:], code[src:oldLen])
	dst += oldLen - src
	copy(code[dst:], code[oldLen:oldLen+sharedBytes])
	newLen := dst + sharedBytes

	asm := &a64.Asm{B: code[:newLen]}
	for _, info := range infos {
		i := int(info.function)
		target := dst + groups[info.group].sharedOff
		branch := entry[i] + int(info.returnOff)
		asm.PatchU32(branch, 0x14000000)
		if !asm.PatchBranch26(branch, target) {
			return 0, fmt.Errorf("arm64: shared adapter tail branch at %#x to %#x exceeds B range", branch, target)
		}
	}
	for _, info := range infos {
		i := int(info.function)
		returnOff := int(info.returnOff)
		call := entry[i] + returnOff - 4
		asm.PatchU32(call, 0x94000000)
		if !asm.PatchBranch26(call, internalEntry[i]) {
			return 0, fmt.Errorf("arm64: adapter call for function %d exceeds BL range", i)
		}
		if (diagnosticsEnabled && ms != nil) && i < len(ms.Funcs) && ms.Funcs[i] != nil {
			native := &ms.Funcs[i].NativeSize
			native.HostAdapterShapeHash = shared.AdapterShapeHash(code[entry[i]:entry[i]+native.HostAdapterBytes], returnOff-4, 4)
			native.HostAdapterTailShapeHash = shared.AdapterShapeHash(code[entry[i]+returnOff:entry[i]+returnOff+4], -1, 0)
		}
	}
	return newLen, nil
}

// regMergeEnabled turns on WARP-style register reconciliation of single-int-result
// block/if merges instead of the
// flush-to-slot + reload. Default ON (fib_rec −13.7%, json-as serialize −1.5%, no
// regressions; validated against the spec suite + full corpus differential).
// WAGO_REG_MERGE=0 restores the slot path — kept as the reference oracle for A/B.
// regMergeEnabled carries a single scalar block/if result in the target merge
// register across converged edges. WAGO_REG_MERGE=0 is the legacy rollback;
// the architecture-specific name is the public A/B oracle going forward.
var regMergeEnabled = true

var layoutPaddingSkipEnabled = true

// directGoImportEnabled bypasses cross-instance marshaling for bound Go imports
// in bounded numeric functions. The dispatch tag remains an instance decision.
var directGoImportEnabled = true

// uxtwAddEnabled gates folding i64.add(x, i64.extend_i32_u(y)) into a single
// UXTW extended-register add. On by default; WAGO_ARM64_NOUXTW=1 disables it for
// A/B measurement.
var uxtwAddEnabled = true

// valueFactsEnabled carries bounded upper-zero and boolean provenance on Valent
// nodes. WAGO_ARM64_NOPROVENANCE=1 retains the pre-facts path for A/B checks.
var valueFactsEnabled = true

// mergeNextUseEnabled avoids forward-edge local reloads when bounded lookahead
// proves the local is overwritten or dead before its next read. Loop and EH
// targets stay conservative. WAGO_ARM64_NO_MERGE_NEXT_USE=1 restores eager loads.
var mergeNextUseEnabled = true

// countedLoopLatchEnabled folds exact non-interruptible top-tested countdown
// loops onto their decrement flags. WAGO_ARM64_NO_COUNTED_LOOP_LATCH=1 keeps
// the ordinary header-test backedge.
var countedLoopLatchEnabled = true

// callFreeLoopColdExitEnabled moves local-slot reconciliation from a conditional
// exit's hot fall-through into its taken edge when the exited loop cannot call.
// RuntimeConfig optimization selection restores eager edge reconciliation.
var callFreeLoopColdExitEnabled = true

// These two switches isolate the loop-header and nested-region halves of the
// call-free state experiment. They remain separate from cold-edge placement so
// each mechanism can be measured against the same generated control flow.
var callFreeLoopEntryEnabled = true
var callFreeLoopRegionEnabled = true

// localLoopPinsEnabled lets direct same-instance calls inside loops use the
// existing STACK_REG-managed extended pin pool. Imports, indirect calls and
// tables retain the callee-saved-only pool. The switch is an A/B rollback.
var localLoopPinsEnabled = true

// weightedScalarMergeEnabled reserves the canonical merge register in
// call-free functions with loop-hot scalar result joins. It changes only the
// whole-function pin choice; structured-control convergence remains unchanged.
var weightedScalarMergeEnabled = true

// memcopyQPairsEnabled halves the load/store instruction count in the 32- and
// 64-byte dynamic memory.copy loops. WAGO_ARM64_NO_MEMCOPY_QPAIRS=1 restores
// independent Q-register loads/stores for differential testing.
var memcopyQPairsEnabled bool

// sharedAdaptersEnabled lets compact code replace byte-identical register-ABI
// host adapters with eight-byte function-local target thunks plus one cold
// module copy. WAGO_ARM64_NO_SHARED_ADAPTERS=1 retains adapter-tail sharing.
var sharedAdaptersEnabled = true

// smallFrameAdjustEnabled replaces the fixed MOVZ+MOVK+SUB/ADD frame sequences
// with one immediate SP adjustment for the overwhelmingly common <=4095-byte
// frames. The reserved trailing words become NOPs so code offsets stay stable.
// WAGO_ARM64_NOSMALLFRAME=1 restores the wide uniform sequence for A/B checks.
var smallFrameAdjustEnabled = true

// frameElideRegHomed extends frame elision to call-free leaves that keep extra
// locals (beyond params) permanently in registers — the reserved local slots are
// never touched, so the SUB/ADD SP pair is dead. Off restores the old
// preserveCallerPins-only gate for A/B and rollback checks.
var frameElideRegHomed = true

// inlineCallFreeHintsEnabled lets frame/register planning use the post-inline
// fact that no native call remains. Disable only for A/B and rollback checks.
var inlineCallFreeHintsEnabled = true

// immutableLocalTableEnabled specializes call_indirect when the one-pass module
// scan proves table 0 cannot change and every non-null entry is a same-module
// function. WAGO_ARM64_NO_IMMUTABLE_TABLE=1 restores the general home-tag fork.
var immutableLocalTableEnabled = true

// entryParamPairsEnabled packs adjacent wrapper-ABI scalar parameter homes into
// pair loads/stores. Register-ABI entries retain scalar stores: their immediate
// scalar-reload workloads measured slower with STP on current Apple cores.
// The environment switch retains exact scalar lowering for A/B.
var entryParamPairsEnabled = true

// entryZeroPairsEnabled packs adjacent declared-local zero stores into one
// offset STP. The environment switch retains exact single-store lowering for A/B.
var entryZeroPairsEnabled = true

// immutableTableTypeEnabled removes call_indirect's dynamic type check only
// when every possible non-null entry in the immutable local table has one
// proven structural function type.
var immutableTableTypeEnabled = true

// linearStoreForwardEnabled keeps an owned full-width store value across a very
// short, side-effect-free local.get window and forwards an exact same-address
// load. WAGO_ARM64_NOMEMFWD=1 restores the load for A/B and rollback checks.
var linearStoreForwardEnabled = true

// The switches below isolate register-lifetime changes while the ARM64 WIP is
// validated against high-pressure corpus functions. Each disabled path restores
// the immediately preceding code shape; keep them package-init constants so a
// parent/child corpus run can A/B one compiler mechanism per fresh process.
var (
	extendedFPPinsEnabled   = true
	threeOperandSinkEnabled = true
	oldDestRHSSinkEnabled   = true
	callFreeX8PinEnabled    = true
	leafScratchPinsEnabled  = true
	entryArgPinsEnabled     = true
	unaryLocalSinkEnabled   = true
	teeLocalSinkEnabled     = true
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

// transient holds buffers reused across function compilations by one worker.
// Operands and other buffers that can hold Go pointers are cleared before the
// worker retires their backing storage.
type transient struct {
	inlineBasePool map[int]int
	endsPool       [][]uint32
	tmpRoots       []nodeID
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
	loopSetLocals  []uint16
	edgeScratch    []byte
	tmpWideTraffic []uint32
	floatPool      []floatPoolConst
	floatPoolSites []floatPoolSite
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

type deferredArg struct {
	root   nodeID
	target Reg
}

var alignPad [32]byte

const (
	entryScopedFloat uint8 = 1 << iota
	entryLoopCallTarget
)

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
	mappedOperands          bool
	nativeImportFast        bool // isolated guarded variant compilation only
	taskDirectCalls         bool // the local call graph stays in native code
	v6GCABI                 bool
	v6NoRefRegABI           bool
	sharedTailAdapterReturn bool
	v6NoExternRef           int8 // 0 = unknown, 1 = false, 2 = true
	lazyCompile             bool
	tierUpHot               bool
	skipRailIR              bool
	optLevel                shared.OptimizationLevel
	tierCounterAddr         uint64
	tierFuncIdx             int
	tierResumeOff           int
	tierDispatchBranchOff   int
	indirectCallHints       map[uint32]uint32
	arm64Features           shared.ARM64Features
	v6FuncNoGC              []bool
	v6FuncReadOnly          []bool
	calleeSavedGP           regMask
	calleeSavedFP           regMask
	calleeClobbers          []calleeClobberSummary
	calleeReturnFacts       []analysis.ReturnFact
	lastReturnFact          analysis.ReturnFact
	codeTailDataBytes       int // trailing non-instruction data (jump tables + literal pool) excluded from clobber scan
	forceLargeFrame         bool
	attemptStage            compileAttemptStage
	nodeRetainedLimit       uint32 // zero uses the serial worker limit
	scalar                  shared.ScalarState

	privateGlobalOwner    []int32
	globalInitOnlyWriter  []int32
	startGlobalConsts     []shared.StartGlobalConst
	startReachable        []bool
	startFuncIdx          int
	stack                 *stack      // the valent-block operand stack
	stackCap              int         // deferred initial reservation for function-level fallback
	controlCap            int         // target control frames, reserved with the first fallback
	asm                   *a64.Asm    // the AArch64 encoder byte buffer
	fnState               zT1Fn       // per-function compiler state, reused across the module
	bodyReader            wasm.Reader // outer body cursor; inlined bodies have their own readers
	gpPinPool             [24]Reg     // rebuilt before pin assignment
	linearTreePlan        *linearIntegerTree
	compareAndPlan        *compareAndPlan
	railIR                *irFunc
	railLocalTypes        []machineType
	railT2Locals          []irMachineType
	memNoGrowMod          *wasm.Module
	memNoGrow             bool
	tierPlan              *moduleTierPlan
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
	branchTargetOverflow    []uint64   // reusable overflow backing for large functions (capped)
	globalRegCleanLen       int        // prefix of fnState.globalReg already filled with regNone
	t1Live                  shared.T1LocalLiveness
	localConstVal           [64]uint64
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
	return &scratch{stack: stack, asm: &a64.Asm{}, nodeScratchReserved: reserved, nodeScratchPeak: reserved}
}

type compileScratchOwner struct {
	scratch scratch
	stack   stack
	asm     a64.Asm
}

// newCompileScratch defers target operand storage until the first fallback.
func newCompileScratch(stackCap int) *scratch {
	return new(compileScratchOwner).prepare(stackCap)
}

// One idle compiler can retain bounded, cleared control storage. No entry
// in the idle buffers can reference the previous module or its scratch.
const idleControlBufferBytes = 64 << 10

var idleSerialCompileScratch atomic.Pointer[compileScratchOwner]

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

// finishControlFunction drops unusually deep control state after an attempt.
// Each of the four control buffers has a separate share; parallel workers use
// the same division as the operand arena. Active functions may exceed it.
func (sc *scratch) finishControlFunction() {
	limit := int(min(uint64(512<<10), sc.retainedNodeLimit()/4))
	if cap(sc.ctrl)*int(unsafe.Sizeof(ctrlFrame{})) <= limit &&
		cap(sc.ctrlMerges)*int(unsafe.Sizeof(ctrlFrameMerge{})) <= limit &&
		cap(sc.ctrlExtras)*int(unsafe.Sizeof(ctrlFrameMergeExtra{})) <= limit &&
		cap(sc.ctrlRoots)*int(unsafe.Sizeof(ctrlFrameRoots{})) <= limit {
		return
	}
	// Frames retain merge indices for reuse, so discard the linked buffers as a
	// unit rather than leaving indices into a released sidecar.
	if diagnosticsEnabled {
		sc.noteControlScratch()
	}
	sc.controlScratchDiscarded += cap(sc.ctrl)
	sc.controlMergeDiscarded += cap(sc.ctrlMerges)
	sc.controlExtraDiscarded += cap(sc.ctrlExtras)
	sc.controlRootsDiscarded += cap(sc.ctrlRoots)
	sc.ctrl, sc.fnState.ctrl = nil, nil
	sc.ctrlMerges, sc.ctrlExtras, sc.ctrlRoots = nil, nil, nil
	sc.ctrlExtraFree = 0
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
	if sc.railIR != nil {
		releaseIRFunc(sc.railIR)
		sc.railIR = nil
	}
}

// maxScratchFunctionResults bounds owner-local signature lowering storage.
// Signatures above the active bound allocate for that function only.
const maxScratchFunctionResults = shared.FunctionResultScratchCapacity

// workerStackArenaCap avoids multiplying one large function's initial arena by
// every parallel worker. Each worker keeps the established bounded growth path
// and allocates larger chunks only when it actually receives such a function.
func workerStackArenaCap(m *wasm.Module, hints []funcHints, expandedLowering bool) int {
	capHint := serialStackArenaCap(m, hints, expandedLowering)
	if capHint > defaultStackArenaCap {
		return defaultStackArenaCap
	}
	return capHint
}

const maxHintedControlFrames = 64

// maxWorkerInitialControlFrames bounds speculative pointer-rich control backing
// retained by every parallel worker. Deeper functions grow only the worker that
// receives them; append remains the correctness fallback.
const maxWorkerInitialControlFrames = 8

func workerControlFrameCap(m *wasm.Module, hints []funcHints) int {
	capHint := moduleControlFrameCap(m, hints)
	if capHint > maxWorkerInitialControlFrames {
		return maxWorkerInitialControlFrames
	}
	return capHint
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

const (
	maxBoundedPreparedCallDepth = 32
	maxBoundedPreparedWorkBytes = 4 << 10
	// Register-entry candidates retain the tighter 96-byte compile-time cap.
	maxBoundedPreparedBodyBytes = 384
)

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
	// ARM64Features selects optional ISA extensions at compile time. An explicit
	// zero mask selects baseline ARMv8.0 + NEON. ARM64FeaturesSet preserves host
	// auto-detection when direct callers omit the field.
	ARM64Features    shared.ARM64Features
	ARM64FeaturesSet bool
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
	Workers           int
	OptimizationLevel shared.OptimizationLevel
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

	// GCV6ABI selects the v6 WasmGC 32-bit WasmRef cage ABI (SLUICE/DREDGE/BUMP).
	GCV6ABI bool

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

// Keep the full proof workspace out of the ordinary module compiler's stack.
// Only prospective self-tail physical leaves need this state.
func proveSelfTailCallerPins(m *wasm.Module, ft *wasm.CompType, i int, opts *CompileOptions, h funcHints, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, immutableTable immutableTableHint) bool {
	proof := zT1Fn{m: m, ft: ft, traceFuncIdx: uint32(i + m.ImportedFuncCount()), policy: policy, classifier: classifier, interruptible: opts.Interruptible, moduleEH: h.flags.has(hintModuleEH), gcFrameRoots: opts.GCFrameRoots.Function(i), customInstructions: opts.CustomInstructions, immutableLocalTable: immutableTable.local, immutablePreparedTable: immutableTable.preparedLocal, immutableInternalEntries: immutableTable.internalEntries, immutableTableTyped: immutableTable.typed, immutableTableType: immutableTable.typeKey, monomorphicTarget: immutableTable.monomorphicTarget}
	return (&zT1Body{&proof}).onlySelfTailTransfers(m.Code[i].BodyBytes)
}

func patchCallRelocs(code []byte, entry, internalEntry []int, relocs *callRelocTable, diagnostics ...*ModuleStats) error {
	return patchCallRelocsReclaim(code, entry, internalEntry, relocs, nil, diagnostics...)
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

// summarizeHintResidency uses the same bounded event tape and planner for
// serial and parallel scans. Each worker owns its tape; output slots are
// assigned in function order before workers start.
func summarizeHintResidency(tape *shared.LocalEventTape, nLocals int, detailed bool) shared.ResidencyShadowSummary {
	if !detailed {
		return shared.ResidencyShadowSummary{}
	}
	return shared.PlanResidencyTransitionShadow(tape.Events, nLocals, 0, tape.Overflow)
}

const (
	minParallelHintBodyBytes     = 16 << 10
	maxParallelHintGlobalEntries = 1 << 18
)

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

func scanModuleHintsParallel(m *wasm.Module, nGlobals, importedFuncs, workers int, allHints []funcHints, localScores, localLastGets []uint32, compactLastGets bool, intervalFunctions int, localEventMeta []uint32, residencyShadow []shared.ResidencyShadowEntry, eventReserve int, detailedResidency, collectLoopIntConsts, collectLoopMemoryBases bool, sharedScoreCount int) (sparseGlobals []shared.GlobalHint, loopIntConsts []loopIntConstHintEntry, intervalRangeAt int, moduleEH bool, err error) {
	// Assign every worker-owned local range before starting goroutines. globalStart
	// temporarily carries the last-get start and is replaced during flattening.
	scoreAt, intervalAt := sharedScoreCount, intervalFunctions*2
	for i := range allHints {
		h := &allHints[i]
		nLocals := int(h.localCount)
		sharedScores := sharedScoreCount != 0 && h.immediateFreeOps&transientSharedZeroScoreMask != 0
		h.localStart = uint32(scoreAt)
		if sharedScores {
			h.localStart = 0
		}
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
		if !sharedScores {
			scoreAt += retainedLocalScoreCount(*h)
		}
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

func immutableLocalTableType(m *wasm.Module) (uint64, bool) {
	return immutableLocalTableTypeWithPolicy(m, currentCodegenPolicy())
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

// regExhausted is the internal sentinel raised when a lowering step blocks the
// whole register file after every spillable value has been homed.
type regExhausted struct{ class string }

func (e regExhausted) Error() string {
	return fmt.Sprintf("no %s register available after applying the transient register floor", e.class)
}

// Below this count, an optionally inlined call can erase the only relocation
// and ordinary append growth crosses too few size classes to repay a reserve.
const minPreallocatedCallRelocs = 8

// callerPinPreservedReg matches the register reservation installed for a
// preservesCallerPins callee. Keep admission and regalloc checking on this one
// definition so a future ABI change cannot silently widen a cross-call lease.
func callerPinPreservedReg(reg Reg) bool {
	return reg >= X19 && reg <= X25 || reg == X27 || reg >= X8 && reg <= X11 || reg == mergeReg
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

const (
	globalRegDirty Reg = 1 << 7
	globalRegFloat Reg = 1 << 6
)

type pendingWrapperParamHome struct {
	argOff   int32
	localOff int32
	valid    bool
}

func abiValOff(ts []wasm.ValType, idx int) int32 {
	off := int32(0)
	for i := 0; i < idx; i++ {
		off += abiValSize(ts[i])
	}
	return off
}

// ehFrameShape sizes one function's exception records from its body. Modules
// built without body bytes keep the historical fixed reservation.
func ehFrameShape(sc *scratch, body []byte) (shared.EHFrameShape, error) {
	if len(body) == 0 {
		return shared.EHFrameShape{TryRecords: legacyEHTryRecords, RootRecords: legacyEHRootRecords}, nil
	}
	return shared.ScanEHFrameShape(&sc.classifier, body)
}

const sharedAdapterThunkBytes = 8

type sharedAdapterInfo struct {
	function uint32
	callOff  uint32
	endOff   uint32
	group    uint32
}

type sharedAdapterKey struct {
	hash    uint64
	length  int
	callOff int
}

type sharedAdapterGroup struct {
	templateOff int
	length      int
	callOff     int
	count       int
	sharedOff   int
}

func shareAdaptersCodeBuffer(codeBuffer *coreruntime.CodeBuffer, entry, internalEntry []int, relocs *callRelocTable, infos []sharedAdapterInfo, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats) (int, error) {
	oldLen := len(codeBuffer.Bytes())
	groups, infos, sharedBytes := planSharedAdapters(codeBuffer.Bytes(), entry, infos)
	if sharedBytes == 0 || !adapterTailIslandInRange(oldLen, sharedBytes) {
		return 0, nil
	}
	if _, err := codeBuffer.AppendSpace(sharedBytes); err != nil {
		return 0, fmt.Errorf("arm64: grow shared adapter island: %w", err)
	}
	code := codeBuffer.Bytes()
	newLen, err := compactSharedAdapters(code, oldLen, entry, internalEntry, relocs, roots, ms, groups, infos, sharedBytes)
	if err != nil {
		return 0, err
	}
	if err := codeBuffer.Truncate(newLen); err != nil {
		return 0, fmt.Errorf("arm64: truncate shared adapters: %w", err)
	}
	return sharedBytes, nil
}

func shareAdapters(code []byte, entry, internalEntry []int, relocs *callRelocTable, infos []sharedAdapterInfo, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats) ([]byte, int, error) {
	oldLen := len(code)
	groups, infos, sharedBytes := planSharedAdapters(code, entry, infos)
	if sharedBytes == 0 || !adapterTailIslandInRange(oldLen, sharedBytes) {
		return code, 0, nil
	}
	code = append(code, make([]byte, sharedBytes)...)
	newLen, err := compactSharedAdapters(code, oldLen, entry, internalEntry, relocs, roots, ms, groups, infos, sharedBytes)
	if err != nil {
		return nil, 0, err
	}
	return code[:newLen], sharedBytes, nil
}

func planSharedAdapters(code []byte, entry []int, infos []sharedAdapterInfo) ([]sharedAdapterGroup, []sharedAdapterInfo, int) {
	groups := make([]sharedAdapterGroup, 0, 16)
	byKey := make(map[sharedAdapterKey][]int, 16)
	for infoIndex := range infos {
		info := &infos[infoIndex]
		info.group = ^uint32(0)
		i := int(info.function)
		if info.endOff <= sharedAdapterThunkBytes || info.callOff+4 > info.endOff || i >= len(entry) {
			continue
		}
		start, end := entry[i], entry[i]+int(info.endOff)
		callOff := int(info.callOff)
		if start < 0 || end > len(code) || start >= end || start%4 != 0 || end%4 != 0 || !sharedAdapterPositionIndependent(code[start:end], callOff) {
			continue
		}
		adapter := code[start:end]
		key := sharedAdapterKey{hash: shared.AdapterShapeHash(adapter, callOff, 4), length: len(adapter), callOff: callOff}
		group := -1
		for _, candidate := range byKey[key] {
			g := &groups[candidate]
			if equalSharedAdapter(adapter, code[g.templateOff:g.templateOff+g.length], callOff) {
				group = candidate
				break
			}
		}
		if group < 0 {
			group = len(groups)
			groups = append(groups, sharedAdapterGroup{templateOff: start, length: len(adapter), callOff: callOff})
			byKey[key] = append(byKey[key], group)
		}
		groups[group].count++
		info.group = uint32(group)
	}

	sharedBytes := 0
	admitted := make([]bool, len(groups))
	for i := range groups {
		g := &groups[i]
		if g.count*g.length <= g.count*sharedAdapterThunkBytes+g.length {
			continue
		}
		admitted[i] = true
		g.sharedOff = sharedBytes
		sharedBytes += g.length
	}
	if sharedBytes == 0 {
		return nil, nil, 0
	}
	admittedInfos := infos[:0]
	for _, info := range infos {
		if int(info.group) < len(admitted) && admitted[info.group] {
			admittedInfos = append(admittedInfos, info)
		}
	}
	return groups, admittedInfos, sharedBytes
}

func sharedAdapterPositionIndependent(adapter []byte, callOff int) bool {
	if len(adapter)&3 != 0 || callOff < 0 || callOff+4 > len(adapter) || callOff&3 != 0 {
		return false
	}
	for off := 0; off < len(adapter); off += 4 {
		word := binary.LittleEndian.Uint32(adapter[off:])
		if off == callOff {
			if word&0xfc000000 != 0x94000000 { // BL imm26
				return false
			}
			continue
		}
		if isPCRelativeWord(word) || word&0x3b000000 == 0x18000000 {
			return false
		}
	}
	return true
}

func equalSharedAdapter(a, b []byte, callOff int) bool {
	if len(a) != len(b) || callOff < 0 || callOff+4 > len(a) {
		return false
	}
	for i := range a {
		if i >= callOff && i < callOff+4 {
			continue
		}
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func compactSharedAdapters(code []byte, oldLen int, entry, internalEntry []int, relocs *callRelocTable, roots *shared.GCModuleFrameRootPlan, ms *ModuleStats, groups []sharedAdapterGroup, infos []sharedAdapterInfo, sharedBytes int) (int, error) {
	for i := range groups {
		g := &groups[i]
		if g.count*g.length <= g.count*sharedAdapterThunkBytes+g.length {
			continue
		}
		copy(code[oldLen+g.sharedOff:], code[g.templateOff:g.templateOff+g.length])
	}

	src, dst, removed := 0, 0, 0
	infoIndex := 0
	for i := range entry {
		oldEntry, oldInternal := entry[i], internalEntry[i]
		entry[i] = oldEntry - removed
		var info *sharedAdapterInfo
		if infoIndex < len(infos) && int(infos[infoIndex].function) == i {
			info = &infos[infoIndex]
			infoIndex++
		}
		if info != nil {
			copy(code[dst:], code[src:oldEntry])
			dst += oldEntry - src
			for j := 0; j < sharedAdapterThunkBytes; j++ {
				code[dst+j] = 0
			}
			dst += sharedAdapterThunkBytes
			src = oldEntry + int(info.endOff)
			deleted := int(info.endOff) - sharedAdapterThunkBytes
			removed += deleted
			functionRelocs := relocs.serialFunction(i)
			for j := range functionRelocs {
				if functionRelocs[j].at >= info.endOff {
					functionRelocs[j].at -= uint32(deleted)
				}
			}
			if roots != nil {
				if plan := roots.Function(i); plan != nil {
					plan.ShiftCallsiteReturnOffsets(info.endOff, uint32(deleted))
				}
			}
			if (diagnosticsEnabled && ms != nil) && i < len(ms.Funcs) && ms.Funcs[i] != nil {
				native := &ms.Funcs[i].NativeSize
				native.TotalBytes -= deleted
				native.HostAdapterBytes = sharedAdapterThunkBytes
				native.HostAdapterTailBytes = 0
				ms.Funcs[i].CodeBytes -= deleted
				ms.Funcs[i].GCCodeBytes.Total -= deleted
			}
		}
		internalEntry[i] = oldInternal - removed
	}
	copy(code[dst:], code[src:oldLen])
	dst += oldLen - src
	copy(code[dst:], code[oldLen:oldLen+sharedBytes])
	newLen := dst + sharedBytes

	asm := &a64.Asm{B: code[:newLen]}
	for i := range groups {
		g := &groups[i]
		if g.count*g.length <= g.count*sharedAdapterThunkBytes+g.length {
			continue
		}
		sharedAt := dst + g.sharedOff
		asm.PatchU32(sharedAt+g.callOff, 0xd63f0220) // BLR X17
	}
	for _, info := range infos {
		i := int(info.function)
		g := &groups[info.group]
		thunk, sharedAt := entry[i], dst+g.sharedOff
		asm.PatchU32(thunk, 0x10000000|uint32(X17)) // ADR X17, internal entry
		if !asm.PatchAdr(thunk, internalEntry[i]) {
			return 0, fmt.Errorf("arm64: shared adapter thunk for function %d exceeds ADR range", i)
		}
		asm.PatchU32(thunk+4, 0x14000000)
		if !asm.PatchBranch26(thunk+4, sharedAt) {
			return 0, fmt.Errorf("arm64: shared adapter branch for function %d exceeds B range", i)
		}
		if roots != nil {
			if plan := roots.Function(i); plan != nil && plan.AdapterReturnOffset != 0 {
				plan.AdapterReturnOffset = uint32(sharedAt + g.callOff + 4 - entry[i])
			}
		}
		if (diagnosticsEnabled && ms != nil) && i < len(ms.Funcs) && ms.Funcs[i] != nil {
			native := &ms.Funcs[i].NativeSize
			native.HostAdapterShapeHash = shared.AdapterShapeHash(code[thunk:thunk+sharedAdapterThunkBytes], 0, sharedAdapterThunkBytes)
			native.HostAdapterTailShapeHash = 0
		}
	}
	return newLen, nil
}

const (
	sharedTrapBodyThunkBytes = 4
	maxSharedTrapBodyShapes  = 8
)

type sharedTrapBodyInfo struct {
	off    uint32
	endOff uint32
}

type sharedTrapBodyGroup struct {
	target int
	length int
	hash   uint64
}

// sharedTrapBodyCluster owns a bounded catalog for one run beginning at a host
// adapter and continuing through the internal functions before the next one.
// Adapter sharing can only delete bytes before both the retained boundary body
// and every later branch, so their relative displacements remain unchanged.
type sharedTrapBodyCluster struct {
	groups [maxSharedTrapBodyShapes]sharedTrapBodyGroup
	n      uint8
}

// share keeps the first complete body of each exact shape in place and turns
// later function-tail copies into one backward B. The first body is already a
// cold function fragment, so this achieves module reuse without a second code
// image, a whole-module deletion map, or per-function heap storage.
func (c *sharedTrapBodyCluster) share(codeBefore, fnCode []byte, entry int, info sharedTrapBodyInfo, stats *CodegenStats) []byte {
	return c.shareBuffered(codeBefore, fnCode, entry, info, stats, 0, nil)
}

func (c *sharedTrapBodyCluster) shareBuffered(codeBefore, fnCode []byte, entry int, info sharedTrapBodyInfo, stats *CodegenStats, pendingStart int, pending []byte) []byte {
	if info.endOff == 0 || int(info.endOff) != len(fnCode) || int(info.off)+sharedTrapBodyThunkBytes >= len(fnCode) {
		return fnCode
	}
	body := fnCode[info.off:info.endOff]
	if !sharedTrapBodyPositionIndependent(body) {
		return fnCode
	}
	hash := shared.AdapterShapeHash(body, -1, 0)
	for i := 0; i < int(c.n); i++ {
		group := &c.groups[i]
		if group.hash != hash || group.length != len(body) || group.target < 0 || group.target+group.length > len(codeBefore) {
			continue
		}
		previous := codeBefore[group.target : group.target+group.length]
		if group.target >= pendingStart && group.target+group.length <= pendingStart+len(pending) {
			previous = pending[group.target-pendingStart : group.target-pendingStart+group.length]
		}
		if !bytes.Equal(body, previous) {
			continue
		}
		asm := &a64.Asm{B: fnCode}
		asm.PatchU32(int(info.off), 0x14000000)
		if !asm.PatchBranch26(int(info.off), group.target-entry) {
			return fnCode
		}
		deleted := len(body) - sharedTrapBodyThunkBytes
		if diagnosticsEnabled && stats != nil {
			stats.CodeBytes -= deleted
			stats.NativeSize.TotalBytes -= deleted
			stats.NativeSize.InternalFunctionBytes -= deleted
			stats.GCCodeBytes.Total -= deleted
			stats.GCCodeBytes.TrapStub -= deleted
			stats.peep("module-shared-trap-body")
		}
		return fnCode[:int(info.off)+sharedTrapBodyThunkBytes]
	}
	if int(c.n) < len(c.groups) {
		if diagnosticsEnabled && stats != nil {
			stats.NativeSize.SharedTrapBodyBytes = len(body)
		}
		c.groups[c.n] = sharedTrapBodyGroup{target: entry + int(info.off), length: len(body), hash: hash}
		c.n++
	}
	return fnCode
}

func sharedTrapBodyPositionIndependent(body []byte) bool {
	if len(body)&3 != 0 {
		return false
	}
	for off := 0; off < len(body); off += 4 {
		word := binary.LittleEndian.Uint32(body[off:])
		if isPCRelativeWord(word) || word&0x3b000000 == 0x18000000 {
			return false
		}
	}
	return true
}
