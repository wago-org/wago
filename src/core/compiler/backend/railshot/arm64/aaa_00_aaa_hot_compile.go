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
	"os"
	"runtime"
	"sort"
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

func (f *fn) opt(option optimization.Option) bool {
	return f.policy.Selection.EnabledResolvedOption(option)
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

// scratchState keeps low-level backend tests able to exercise an isolated fn.
// Production compilation always installs the module-owned scratch explicitly.
func (f *fn) scratchState() *scratch {
	if f.sc == nil {
		f.sc = &scratch{}
	}
	return f.sc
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
	var floatPlan *floatMapPlan
	var wordPlan *integerWordMapPlan
	var pureLanePlan *pureLaneScratch
	var symbolicPlan *symbolicLoopScratch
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
		floatPlan = owner.scratch.floatMapScratch
		wordPlan = owner.scratch.wordMapScratch
		pureLanePlan = owner.scratch.pureLane
		symbolicPlan = owner.scratch.symbolicLoop
	}
	if owner.scratch.railIR != nil {
		releaseIRFunc(owner.scratch.railIR)
	}
	*owner = compileScratchOwner{scratch: scratch{
		ctrl:            frames,
		transient:       transient{endsPool: endsPool, tmpRoots: tmpRoots, tmpTypes: tmpTypes, tmpGCOffsets: tmpGCOffsets},
		ctrlMerges:      merges,
		trapSites:       trapSites,
		fnState:         fn{localType: localType, localSlot: localSlot, locals: locals},
		floatMapScratch: floatPlan,
		wordMapScratch:  wordPlan,
		pureLane:        pureLanePlan,
		symbolicLoop:    symbolicPlan,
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
func serialStackArenaCap(m *wasm.Module, hints []funcHints, inlineTargets inlineTargetTable, expandedLowering bool) int {
	if !inlineTargets.empty() || expandedLowering {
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

func (f *fn) frameHeaderBytes() int {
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

func (f *fn) ehFrameBytes() int {
	if f.moduleEH {
		return (f.ehTryCap*ehRecordSlots + f.ehRootCap*ehRootSlots) * 8
	}
	return 0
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

var errSmallFrameOverflow = errors.New("arm64: small frame slot overflow")

func (f *fn) patchFrameAdjusts() error {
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
	var hintScratch *moduleHintScratch
	if workers <= 1 && !staticHintScratchInUse.Swap(true) {
		hintScratch = &staticHintScratch
		defer staticHintScratchInUse.Store(false)
	}
	allHints, hintSidecar, globalScores, err := computeModuleHintsWithGrowCallsScratch(m, nGlobals, importedFuncs, workers, policy, diagnosticsEnabled && (opts.Stats != nil || explainEnabled), opts.GrowCalls, hintScratch)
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
	inlineTargets := buildInlineTargets(m, allHints, policy, buildfeatures.TailCall != 0 && policy.EnabledOption(optTailLoopInline) && !profileEnabled && !opts.Interruptible && opts.GCFrameRoots == nil && len(opts.CustomInstructions) == 0 && !opts.SourceMaps && !opts.UnwindMaps, opts.GCFrameRoots != nil)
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
		// Keep the serial compiler as a distinct fast path: one reusable scratch,
		// no goroutines, channels, worker metadata, or intermediate arena.
		expandedLowering := expandedStackLowering(opts)
		owner := takeSerialCompileScratch()
		defer releaseSerialCompileScratch(owner)
		sc := owner.prepare(serialStackArenaCap(m, allHints, inlineTargets, expandedLowering))
		sc.taskDirectCalls = taskDirectCallModule(m, opts, allHints, immutableTable)
		sc.arm64Features = opts.ARM64Features
		sc.v6GCABI = opts.GCV6ABI
		sc.v6NoRefRegABI = sc.v6GCABI && moduleHasTailTransfer(allHints)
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
		type serialWave0Result struct {
			valid                 bool
			start, end            int
			internalOff           int
			relocs                []callReloc
			requiresLSE           bool
			usedARM64Features     shared.ARM64Features
			directPrepared        bool
			directPreparedLight   bool
			directPreparedBounded bool
			gcI31Induction        bool
			gcReducedBounded      bool
			gcHelperUses          uint64
			atomicHelperUses      uint8
			gcDeadBatchLayout     uint64
		}
		var wave0Results []serialWave0Result
		var wave0Code []byte
		if waveClobberSummaryEnabled && !policy.CompactNative && n > 1 {
			waveGroups, funcWave, calleeClobbers := buildModuleSCCWaves(m, allHints, hostAdapters, inlineTargets)
			if len(waveGroups) > 1 {
				wave0Results = make([]serialWave0Result, n)
				wave0Code = make([]byte, 0, min(codeCap, 64<<10))
				waveClobberOut := make([]calleeClobberSummary, n)
				// Compile all earlier waves (0..len(waveGroups)-2) in topological order,
				// publishing exact transitive clobber masks after each completed wave
				// (matching compileModuleParallel byte-for-byte).
				for w := 0; w < len(waveGroups)-1; w++ {
					if w > 0 {
						sc.calleeClobbers = calleeClobbers
					}
					for _, i := range waveGroups[w] {
						if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
							continue
						}
						var st *CodegenStats
						if diagnosticsEnabled && ms != nil {
							st = &CodegenStats{RecordSources: profileEnabled && opts.Profile && opts.SourceMaps, FuncIdx: i, Name: funcDisplayName(m, i, importedFuncs)}
							ms.Funcs[i] = st
						}
						need := asmCapForBody(len(m.Code[i].BodyBytes))
						if cap(functionScratch) < need {
							functionScratch = make([]byte, 0, need)
						}
						sc.asm.B = functionScratch[:0]
						hints := hintSidecar.viewAt(allHints[i], i)
						fnCode, rl, internalOff, err := compileFunc(m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts, opts.Interruptible, modGlobals, &hints, immutableTable, opts.ImportBindings, opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest, opts.GCStructHelpers, opts.GCArrayHelpers, opts.GCFrameRoots.Function(i), opts.CustomInstructions, st, inlineTargets, allHints, policy, sc)
						if err != nil {
							return nil, fmt.Errorf("arm64: function %d: %w", i, err)
						}
						scanCode := fnCode
						if tail := sc.codeTailDataBytes; tail > 0 && len(fnCode)-tail >= internalOff {
							scanCode = fnCode[:len(fnCode)-tail]
						}
						recordClobberSummaryInto(i, scanCode, internalOff, rl, allHints[i], calleeClobbers, waveClobberOut, uint32(w), funcWave)
						start := len(wave0Code)
						wave0Code = append(wave0Code, fnCode...)
						var rlCopy []callReloc
						if len(rl) > 0 {
							rlCopy = append([]callReloc(nil), rl...)
						}
						wave0Results[i] = serialWave0Result{
							valid:                 true,
							start:                 start,
							end:                   len(wave0Code),
							internalOff:           internalOff,
							relocs:                rlCopy,
							requiresLSE:           sc.fnState.requiresLSE,
							usedARM64Features:     sc.fnState.usedARM64Features,
							directPrepared:        sc.directPrepared,
							directPreparedLight:   sc.directPreparedLight,
							directPreparedBounded: sc.directPreparedBounded,
							gcI31Induction:        sc.fnState.gcI31Induction,
							gcReducedBounded:      sc.fnState.gcReducedBounded,
							gcHelperUses:          sc.fnState.gcHelperUses,
							atomicHelperUses:      sc.fnState.atomicHelperUses,
							gcDeadBatchLayout:     sc.fnState.gcDeadBatchLayout,
						}
						functionScratch = retainStreamedFunctionScratch(sc.asm, fnCode)
					}
					for _, idx := range waveGroups[w] {
						if waveClobberOut[idx].valid {
							calleeClobbers[idx] = waveClobberOut[idx]
						}
					}
				}
				sc.calleeClobbers = calleeClobbers
			}
		}
		for i := range m.Code {
			if wave0Results != nil && wave0Results[i].valid {
				w0 := &wave0Results[i]
				if pad := functionStartPadding(len(codeBuffer.Bytes()), len(m.Code[i].BodyBytes), hostAdapters[i], allHints[i], policy); pad != 0 {
					if streamingImage {
						var zero [64]byte
						for pad > 0 {
							chunk := min(pad, len(zero))
							if err := codeBuffer.AppendStreamed(zero[:chunk]); err != nil {
								return nil, err
							}
							pad -= chunk
						}
						streamingImage = codeBuffer.StreamingStaging()
					} else if err := codeBuffer.AppendZeros(pad); err != nil {
						return nil, fmt.Errorf("arm64: grow code image: %w", err)
					}
				}
				code := codeBuffer.Bytes()
				entry[i] = len(code)
				internalEntry[i] = len(code) + w0.internalOff
				requiresLSE = requiresLSE || w0.requiresLSE
				usedARM64Features |= w0.usedARM64Features
				if hostAdapters[i] {
					trapBodyCluster.reset()
				}
				if w0.directPrepared {
					directPrepared = markDirectPrepared(directPrepared, n, i)
				}
				if w0.directPreparedLight {
					directPreparedLight = markDirectPrepared(directPreparedLight, n, i)
				}
				gcHelperUses |= w0.gcHelperUses
				atomicHelperUses |= w0.atomicHelperUses
				if w0.gcDeadBatchLayout != 0 {
					if gcDeadBatchLayouts == nil {
						gcDeadBatchLayouts = make([]uint64, n)
					}
					gcDeadBatchLayouts[i] = w0.gcDeadBatchLayout
				}
				if w0.gcI31Induction {
					gcI31Inductions = markDirectPrepared(gcI31Inductions, n, i)
				}
				if w0.gcReducedBounded {
					gcReducedBounded = markDirectPrepared(gcReducedBounded, n, i)
				}
				if w0.directPreparedBounded {
					directPreparedBounded = markDirectPrepared(directPreparedBounded, n, i)
				}
				if !relocs.appendFunction(i, w0.relocs) {
					return nil, fmt.Errorf("arm64: module call relocations exceed 32-bit range")
				}
				fnCode := wave0Code[w0.start:w0.end]
				if streamingImage {
					if err := codeBuffer.AppendStreamed(fnCode); err != nil {
						return nil, fmt.Errorf("arm64: write code image: %w", err)
					}
					streamingImage = codeBuffer.StreamingStaging()
				} else {
					if err := codeBuffer.Append(fnCode); err != nil {
						return nil, fmt.Errorf("arm64: grow code image: %w", err)
					}
					codeBuffer.ReclaimStagingPrefix()
				}
				if !pressureDone && opts.MemoryPressure != nil && len(codeBuffer.Bytes()) >= pressureAt {
					pressureDone = true
					opts.MemoryPressure()
				}
				continue
			}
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
				asmCap := asmCapForBody(len(m.Code[i].BodyBytes))
				if gcHelpers {
					asmCap = min(max(asmCap, 128+len(m.Code[i].BodyBytes)*8), codeCap)
				}
				tail, err = codeBuffer.AppendTail(asmCap)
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
			usedARM64Features |= sc.fnState.usedARM64Features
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

	return compileModuleParallel(m, opts, workers, codeCap, entry, internalEntry, allHints, hintSidecar, immutableTable, modGlobals, hostAdapters, inlineTargets, moduleTypes, policy, ms, guardMode, boundsFacts, importedFuncs, mapOperands)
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

func (f *fn) loopInterruptible() bool {
	return f.interruptible && (f.sc == nil || !f.sc.taskDirectCalls)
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
	if hs != nil && n <= 256 {
		if cap(hs.allHints) < n {
			hs.allHints = make([]funcHints, n)
		} else {
			hs.allHints = hs.allHints[:n]
			clear(hs.allHints)
		}
		allHints = hs.allHints
	} else {
		allHints = make([]funcHints, n)
	}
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
		if count > maxScoredLocals && !intervalStorage {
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
	collectLoopIntConsts := policy.EnabledOption(optLoopIntConst)
	collectLoopMemoryBases := policy.EnabledOption(optLoopMemoryBase)
	if parallelHintScanEligible(m, nGlobals, workers) {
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
			sharedScores := shareZeroScores && allHints[i].immediateFreeOps&transientSharedZeroScoreMask != 0
			scoreStart := scoreAt
			if sharedScores {
				scoreStart = 0
			}
			sparseAccum.Reset(nGlobals)
			h := funcHintsWithStorage(localScores[scoreStart : scoreStart+scoreCount])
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
	// If the module has imported functions or non-ElemFuncs element segments,
	// we cannot prove an uncalled sole-writer function won't be re-entered;
	// keep only never-written (-1) globals.
	hasImports := m.ImportedFuncCount() > 0
	var inTable []bool
	nonFuncElems := false
	if !hasImports {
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
			exprHasRefFunc := func(e wasm.Expr) bool {
				if bytes.IndexByte(e.BodyBytes, 0xd2) >= 0 {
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
					if exprHasRefFunc(m.Code[i].Body) || bytes.IndexByte(m.Code[i].BodyBytes, 0xd2) >= 0 {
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
	sc.forceLargeFrame = false
	code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, inlineTargets, calleeHints, policy, sc)
	var exhausted regExhausted
	if errors.As(err, &exhausted) {
		// A legal expression may still need more transient registers than the
		// pinning estimate reserved. Compile without optional local pins before
		// reporting an internal compiler error to the guest.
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
		code, relocs, internalOff, err = compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, false, inlineTargets, calleeHints, policy, sc)
	}
	if errors.Is(err, errSmallFrameOverflow) {
		sc.forceLargeFrame = true
		defer func() { sc.forceLargeFrame = false }()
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
		if sc.attemptStage == attemptOwnsBuffers {
			sc.finishControlFunction()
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

	if pinLocals && railIREnabled && !sc.skipRailIR {
		sc.fnState.requiresLSE = false
		sc.fnState.usedARM64Features = 0
		if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
			m, gcTypeLayouts, funcIdx, c.BodyBytes, ft, nLocals,
			hostAdapter, guardMode, interruptible, modGlobals, hints,
			gcFrameRoots, gcStructHelpers, gcArrayHelpers, customInstructions,
			inlineTargets, calleeHints, immutableTable, policy, sc,
		); rErr == nil {
			return rCode, rRelocs, rInternal, nil
		}
	}

	sc.reset()
	sc.asm.DenseIdxDisp = true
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
	sc.codeTailDataBytes = 0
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
	f.gcDisableLegacyHandleCast = sc.v6GCABI
	f.v6NoRefRegABI = sc.v6NoRefRegABI
	f.v6NoGC = sc.v6GCABI && funcIdx >= 0 && funcIdx < len(sc.v6FuncNoGC) && sc.v6FuncNoGC[funcIdx]
	if sc.v6GCABI {
		f.v6FuncNoGC = sc.v6FuncNoGC
	}
	f.moduleEH = hints.flags.has(hintModuleEH)
	f.regMerge = policy.EnabledOption(optRegMerge)
	f.globalCellReg, f.memSizeReg, f.memLimitReg, f.trapCellReg = regNone, regNone, regNone, regNone
	f.immutableLocalTable, f.immutablePreparedTable, f.immutableInternalEntries, f.immutableTableType, f.immutableTableTyped = immutableTable.local, immutableTable.preparedLocal, immutableTable.internalEntries, immutableTable.typeKey, immutableTable.typed
	f.immutablePreparedTargets = immutableTable.preparedTargets
	f.immutablePreparedIndex = immutableTable.preparedIndex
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
	sharedBase := f.threadedMemory0 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase)
	if f.gcStructHelpers || f.gcArrayHelpers {
		// Explicit GC paths read the bound from basedata. Internal GC calls
		// can preserve X24 independently of the current memory bound.
		if sharedBase {
			f.memSizeReg = X24
		}
	} else if sharedBase || !guardMode && len(m.Memories) > 0 {
		f.memSizeReg = X27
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
	f.v6NonNullLocalMask = 0
	f.v6ArrayRefLocalMask = 0
	f.v6HeapRefLocalMask = 0
	f.v6NullCheckedLocalMask = 0
	f.v6NotI31LocalMask = 0
	f.v6NonNullStackID = nilNodeID
	f.v6StructBaseLocal = 0
	f.v6LastRefTestNode = nilNodeID
	f.v6LastRefTestLocal = 0
	f.v6LastRefTestX15 = false
	f.v6FreshNurseryLocalMask = 0
	f.v6FreshNurseryStackID = nilNodeID
	f.v6NonNegMask = 0
	f.v6ArrLenLocal = [64]int16{}
	f.v6PendingArrLen = 0
	f.v6LastCmpDepth = 0
	f.v6IfGuardDepth = 0
	f.v6ArrBCEIdxLocal = -1
	f.v6ArrBCE1 = false
	f.v6ArrBCE2 = false
	f.v6AllocLoopDepth = 0
	f.v6AllocLoopPtrFree = false
	f.v6AllocLoopHasHdr = false
	f.v6AllocLoopTypeIdx = 0
	f.v6ColdBuf = f.v6ColdBuf[:0]
	f.v6ColdStubs = f.v6ColdStubs[:0]
	f.v6LastPFFallbackN = 0
	f.v6LastPFCold = false
	f.v6ForceColdNextPF = false
	f.v6StructSetDstReg = regNone
	f.v6StructSetFused = false
	f.v6HasLocalLastGet = false
	i, slots := 0, 0
	isArrayRefValType := func(vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		h := vt.Ref().Heap()
		if h.Kind() == wasm.HeapDefType {
			k, ok := h.DefCompKind()
			return ok && k == wasm.CompArray
		}
		if h.Kind() != wasm.HeapTypeIndex {
			return false
		}
		st, ok := f.m.TypeSubType(h.Type().Index)
		return ok && st.Comp.Kind == wasm.CompArray
	}
	isHeapRefValType := func(vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		h := vt.Ref().Heap()
		if h.Kind() == wasm.HeapAbs {
			return h.Abs() == wasm.HeapStruct || h.Abs() == wasm.HeapArray
		}
		if h.Kind() != wasm.HeapTypeIndex || f.m == nil {
			return false
		}
		st, ok := f.m.TypeSubType(h.Type().Index)
		return ok && (st.Comp.Kind == wasm.CompStruct || st.Comp.Kind == wasm.CompArray)
	}
	for _, param := range ft.Params {
		typ := mtOf(param)
		f.localType[i], f.localSlot[i] = typ, uint32(slots)
		if i < 64 {
			if param.Kind() == wasm.ValRef && !param.Ref().Nullable() {
				f.v6NonNullLocalMask |= 1 << uint(i)
			}
			if isArrayRefValType(param) {
				f.v6ArrayRefLocalMask |= 1 << uint(i)
			}
			if isHeapRefValType(param) {
				f.v6HeapRefLocalMask |= 1 << uint(i)
			}
		}
		slots += typ.stackSlots()
		i++
	}
	for _, run := range c.Locals.Runs {
		typ := mtOf(run.Type)
		nonNull := run.Type.Kind() == wasm.ValRef && !run.Type.Ref().Nullable()
		arrRef := isArrayRefValType(run.Type)
		heapRef := isHeapRefValType(run.Type)
		nonNeg := typ == mtI32
		for k := uint32(0); k < run.Count; k++ {
			f.localType[i], f.localSlot[i] = typ, uint32(slots)
			if i < 64 {
				if nonNull {
					f.v6NonNullLocalMask |= 1 << uint(i)
				}
				if arrRef {
					f.v6ArrayRefLocalMask |= 1 << uint(i)
				}
				if heapRef {
					f.v6HeapRefLocalMask |= 1 << uint(i)
				}
				if nonNeg {
					f.v6NonNegMask |= 1 << uint(i)
				}
			}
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
	if f.v6NoGC && hasCall && !hints.hasTailTransfer() && !f.moduleEH && !v6LeafHasNonGCHelperCall(c.BodyBytes, f.classifier) {
		hasCall = false
	}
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
	pageShift0 := mt0.EffectivePageSizeLog2()
	minMemAtLeast4 := mt0.Limits.Min != 0 && (pageShift0 >= 2 || mt0.Limits.Min >= uint64(4)>>pageShift0)
	if !f.threadedMemory0 && commonBoundsLimitEnabled && hints.bounds4OpCount() >= 2 && f.memSizeReg != regNone && !hasCall && hints.flags.has(hintHasControlFlow) && len(modGlobals) == 0 &&
		minMemAtLeast4 && touchesMemory {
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
	regABI := policy.EnabledOption(optRegABI) && (sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft)) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft)))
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
	f.compactFrameHeader = regABI && !f.moduleEH && (gcFrameRoots == nil || f.nLocalSlots > 0)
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
	f.calleeSavedGPMask = sc.calleeSavedGP
	f.calleeSavedFPMask = sc.calleeSavedFP
	f.calleeSavedABI = sc.calleeSavedGP != 0 || sc.calleeSavedFP != 0
	f.calleeClobbers = sc.calleeClobbers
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
	if f.gcStructHelpers || f.gcArrayHelpers || f.gcDisableLegacyHandleCast {
		// Hard Invariant 1 (X18/X27/X28 untouched) & Section 4.1 pinned GC regs:
		// X19 = CAGE_BASE, X20 = MUTATOR_CTX. Also remove X15 from gpPool so
		// v6 decoded-struct-base caching stays free without aborting later pins (X8/X7/X6).
		for _, r := range [...]Reg{X19, X20, X27} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
		if f.gcDisableLegacyHandleCast && f.gcStructHelpers {
			gpPool = withoutReg(gpPool, X15)
		}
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
	if f.calleeSavedABI && f.calleeSavedGPMask != 0 {
		var reordered [32]Reg
		rn := 0
		if hasCall {
			// Calling functions put all callee-saved GP regs (including X24/X25/X27
			// when available) first so calling loops keep up to 7-8 GP locals call-safe.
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
			// Leaf functions prefer caller-saved GP pins first so they avoid saving
			// and restoring callee-saved registers in their prologue/epilogue.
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
	safeLoopLocalCalls := hasCall && safeColdLocalCalls && hints.flags.has(hintHasLoopCall)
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
	if hasCall && loopLocalPinSites != 0 && m.ImportedFuncCount() == 0 && f.opt(optX8Pin) && !f.reserved.has(X8) {
		gpPool = append(gpPool, X8)
	}
	// v6 WasmGC reserves X19 (CAGE_BASE), X20 (MUTATOR_CTX), and X27 (Go reserved),
	// shrinking the call-making GP pin pool from 10 down to 7 registers. Replenish
	// with X8, X7, X6 as STACK_REG-managed caller-saved pins when the function has
	// no linear memory, no imports, no EH, and <= 6 params so hot loop variables
	// (like VM pc/stack/prog) stay in registers instead of spilling to the stack.
	if f.gcDisableLegacyHandleCast && hasCall && regABI && !touchesMemory && !f.moduleEH && m.ImportedFuncCount() == 0 && f.nParams <= 6 && !hints.flags.has(hintCallsImport) {
		for _, r := range [...]Reg{X8, X7, X6} {
			if f.reserved.has(r) {
				continue
			}
			present := false
			for _, g := range gpPool {
				if g == r {
					present = true
					break
				}
			}
			if !present {
				gpPool = append(gpPool, r)
			}
		}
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
	maxTotalPins := gpPinLimit(f.reserved)
	if f.calleeSavedABI && !hasCall {
		// Leaf functions reserve unused callee-saved regs out of transient
		// allocation after pinning, so transient expressions must always have
		// >= 4 caller-saved GP regs left, while never exceeding maxTotalPins
		// overall (so expression-heavy loops keep enough transient registers).
		maxCallerPins := gpPinLimit(f.reserved.union(f.calleeSavedGPMask))
		var filtered [32]Reg
		fnCount, csUsed := 0, 0
		for _, r := range gpPool {
			if fnCount >= maxTotalPins {
				break
			}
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
	} else if len(gpPool) > maxTotalPins {
		gpPool = gpPool[:maxTotalPins]
	}
	if !pinLocals {
		gpPool = nil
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
	callRegions := hasCall && f.opt(optIntervalCallRegions) && !f.loopInterruptible() && !f.threadedMemory0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil &&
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
	f.assignPinnedLocals(hints.localScore, globalHints, gpPool, hasCall, pinLocals, loopLocalPinSites, int(hints.callRelocSiteCount()), hints.flags.has(hintHasLoopCall))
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
	if (f.preserveCallerPins || (f.v6NoGC && !hasCall && regABI && !f.moduleEH && nLocals == len(ft.Params) && nLocals <= len(intArgRegs))) && !f.scalarSummary.Eligible {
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
	if f.gcDisableLegacyHandleCast && !f.hasLoop && f.usesCalls && !f.moduleEH && f.nLocals > 0 && f.nLocals <= 64 {
		f.computeV6LocalLastGet(c.BodyBytes, hints)
	}
	// A call-free leaf extends the deepest checked stack by exactly one frame; the
	// fence's 256 KiB margin (runtime stackFenceMargin) absorbs that when the frame
	// is provably small. frameSize isn't known until after the body, so bound it:
	// spill slots never exceed the body's operand pushes (< one per body byte).
	f.skipFence = shouldSkipStackFence(hasCall, f.nLocalSlots, len(c.BodyBytes))
	// The return-in-register hint helps compute/call-heavy code (recursion,
	// dispatch) but adds register pressure in the deep, memory-bound call graphs
	// (json-as's TLSF/GC) where it measured as a small regression. Gate it on
	// !touchesMemory so it only fires where it's a win.
	f.singleRegResult = regABI && len(ft.Results) == 1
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
	f.computeCalleeSaveArea(hints, gcTypeLayouts)
	if len(f.intervalLast) != 0 {
		f.intervalRegLimit = f.currentIntervalRegLimit()
	}
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
		for i := range f.gcFrameRoots.Locals {
			idx := int(f.gcFrameRoots.Locals[i].Index)
			if idx >= 0 && idx < f.nLocals {
				f.gcFrameRoots.Locals[i].Offset = uint32(f.localOff(idx))
			}
		}
	}
	f.smallFrameSlot = !sc.forceLargeFrame && !policy.CompactNative && f.opt(optSmallFrame) &&
		f.frameHeaderBytes()+8*f.nLocalSlots+f.ehFrameBytes() <= 3072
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
		if f.opaqueFragments {
			f.threadJumpTables()
		}
		if f.hasLoop {
			f.finalizeNativeLoopConsts(internalOff)
			if f.m != nil && f.m.MemCount() > 0 {
				f.finalizeAffineBoundsLoops(internalOff)
			}
		}
		f.finalizeScalarLoopUnroll(internalOff)
		codeEndBeforePool := f.a.Len()
		if err := f.emitFloatConstPool(); err != nil {
			return nil, nil, 0, err
		}
		if f.sc != nil {
			f.sc.codeTailDataBytes = f.a.Len() - codeEndBeforePool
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
	if f.gcDisableLegacyHandleCast {
		// Load pinned v6 GC registers (X20 = MUTATOR_CTX, X19 = CAGE_BASE) once
		// at function entry; hostCallStub preserves X19/X20 across parked calls.
		f.emitLoadV6GCRegs()
	}
	if err := f.runBody(c); err != nil {
		return nil, nil, 0, err
	}
	f.epilogue()
	if profileEnabled {
		f.collectProfileSources(0)
	}
	f.emitV6ColdStubs()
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
	codeEndBeforePool := f.a.Len()
	if err := f.emitFloatConstPool(); err != nil {
		return nil, nil, 0, err
	}
	if f.sc != nil {
		f.sc.codeTailDataBytes = f.a.Len() - codeEndBeforePool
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

// v6LeafHasNonGCHelperCall reports whether a v6NoGC function body contains any
// real call, memory.grow, bulk-mem/table, atomic, or EH instruction. Because
// computeV6FuncNoGC already proved every 0xfb GC op in a v6NoGC body lowers
// completely inline without helper calls, a false result proves the function
// is a true physical leaf that never clobbers LR.
func v6LeafHasNonGCHelperCall(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.Offset() < len(body) {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		switch op {
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40, 0xfc, 0xfe, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x18, 0x19, 0x1f:
			return true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
	}
	return false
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

func gpPinPoolWithPolicy(pool []Reg, regABI bool, nParams int, callFree bool, policy CodegenPolicy) []Reg {
	pool = append(pool, pinnedLocalRegs...) // X19-X23
	pool = append(pool, X24, X25)
	if callFree && policy.EnabledOption(optX8Pin) {
		pool = append(pool, X8)
		// X8 is neither an internal integer argument (X0-X7) nor a fixed-role
		// backend scratch.
	}
	pool = append(pool, X9, X10, X11)
	pool = append(pool, X15)
	if !callFree {
		pool = append(pool, X27)
	}
	return pool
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

func (f *fn) assignPinnedLocals(scores []uint32, globalHints []shared.GlobalHint, gpPool []Reg, hasCall, pinLocals bool, loopLocalPinSites uint16, callSites int, hasLoopCall bool) {
	if cap(f.locals) < f.nLocals {
		f.locals = make([]localDef, f.nLocals)
	} else {
		f.locals = f.locals[:f.nLocals]
	}
	f.pinSlotMask = 0
	f.hiddenPinSlotMask = 0
	for i := range f.locals {
		facts := valueFacts(0)
		if f.localFactsEnabled && i >= f.nParams && f.localType[i] == mtI32 {
			facts = factUpper32Zero | factBoolean // declared locals start at zero
		}
		f.locals[i] = localDef{reg: regNone, facts: facts, state: lsReg, pinSlot: unpinnedSlot}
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
		scoreLen := len(scores)
		for i := 0; i < f.nLocals; i++ {
			if f.localType[i] == mtI32 || f.localType[i] == mtI64 {
				var score uint32
				if i < scoreLen {
					score = localHotness(scores[i])
				}
				if i < len(f.wideReuseScore) && f.wideReuseScore[i] > score {
					score = f.wideReuseScore[i]
				}
				gpCount = insertGPCandidate(gp, gpCount, gpCand{idx: uint32(i), score: score})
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
		if hasCall && f.nLocals > 64 && (callSites >= 16 || hasLoopCall) && c.score < 4 {
			break
		}
		// Direct same-instance calls preserve the ordinary STACK_REG contract, but
		// each extra caller-saved pin adds publication/reload work at every call.
		// Admit X15 only when its loop-weighted traffic repays that boundary cost;
		// X8 and X27 have a higher threshold because they are opportunistic pins
		// that increase pressure around call setup. This uses the generic hint
		// scores and relocation count, rather than recognizing source shapes.
		if hasCall && loopLocalPinSites != 0 {
			if (gpPool[k] == X8 || gpPool[k] == X15 || gpPool[k] == X27) && !(f.gcDisableLegacyHandleCast && !c.global && c.idx < 64) && !localLoopPinProfitable(gpPool[k], loopLocalPinSites, c.score) {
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
			f.pinnedLocalMask = f.pinnedLocalMask.add(gpPool[k])
		} else {
			f.setLocalPin(idx, gpPool[k], false)
			f.stats.addPinnedLocal()
			if f.nLocals > 64 {
				f.stats.peep("wide-reuse-local-pin")
				if diagnosticsEnabled && f.stats != nil {
					f.stats.peep(fmt.Sprintf("wide-reuse-local-%d", idx))
				}
			}
		}
	}
	// Float and v128 locals share the V pin pool. Call boundaries home vector
	// locals at full width and recover them lazily after the call.
	pinV128 := buildfeatures.SIMD != 0 && f.opt(optV128Pins)
	hotV128Candidates := 0
	if pinLocals {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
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
		// state. Keep a transient V-register floor matching NEON lowering
		// (v128ConstTransientRegReserve = 7), accounting for V8..V14 reserved
		// under calleeSavedABI in call-free leaves.
		maxAllowed := len(fpAllocRegs) - v128ConstTransientRegReserve
		if f.calleeSavedABI {
			maxAllowed -= f.calleeSavedFPMask.count()
		}
		if maxAllowed > len(pinnedFLocalRegs) {
			maxAllowed = len(pinnedFLocalRegs)
		}
		if maxAllowed < callFreePinnedFLocalRegs {
			maxAllowed = callFreePinnedFLocalRegs
		}
		fpPinLimit = maxAllowed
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
	callHeavy := hasCall && (callSites >= 16 || hasLoopCall)
	if callHeavy && fpPinLimit > 16 {
		fpPinLimit = 16
	}
	if !pinLocals {
		fpPinLimit = 0
	}
	var fcStorage [32]uint16 // bounded by the 32-register architectural V file
	if fpPinLimit > len(fcStorage) {
		panic("arm64: FP pin limit exceeds architectural register file")
	}
	fc := fcStorage[:fpPinLimit]
	fcCount := 0
	if fpPinLimit != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i].isFloat() || (pinV128 && f.localType[i] == mtV128) {
				fcCount = insertLocalCandidate(fc, fcCount, uint16(i), scores)
			}
		}
	}
	fpPool := pinnedFLocalRegs
	if f.calleeSavedABI && !hasCall {
		fpPool = pinnedFLocalRegsLeaf
	}
	usedFP := 0
	for k, local := range fc[:fcCount] {
		i := int(local)
		hot := localHotness(scores[i])
		if (deepV128Pins || f.nLocals > 64) && hot == 0 {
			break
		}
		if callHeavy {
			minScore := uint32(4)
			if k >= 8 && (hasLoopCall || f.nLocals > 64) {
				minScore = loopMin
			}
			if hot < minScore {
				break
			}
		}
		reg := fpPool[usedFP]
		if f.calleeSavedABI && f.localType[i] == mtV128 && f.calleeSavedFPMask.has(reg) {
			// Callee-saved FP area saves 64-bit D8..D14; keep 128-bit v128 pins
			// in caller-saved V-registers.
			found := false
			for j := usedFP + 1; j < fpPinLimit; j++ {
				if !f.calleeSavedFPMask.has(fpPool[j]) && !f.fpinnedLocalMask.has(fpPool[j]) {
					reg = fpPool[j]
					found = true
					break
				}
			}
			if !found {
				continue
			}
		} else {
			for usedFP < fpPinLimit && f.fpinnedLocalMask.has(fpPool[usedFP]) {
				usedFP++
			}
			if usedFP >= fpPinLimit {
				break
			}
			reg = fpPool[usedFP]
			usedFP++
		}
		f.setLocalPin(i, reg, true)
		f.stats.addPinnedLocal()
	}
	f.assignPinnedFloatGlobals(globalHints, hasCall, loopMin, usedFP, fpPinLimit)
}

func globalRegValue(state Reg) Reg {
	if state == regNone {
		return regNone
	}
	return state &^ (globalRegDirty | globalRegFloat)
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
		entryInitElision := f.opt(optEntryInitElision)
		gcCandidate := f.tracksGCFrameRoots()
		pendingZero := int32(-1)
		// AArch64 has a zero register (XZR): store it directly, no scratch to clear.
		for i := f.nParams; i < f.nLocals; i++ {
			if entryInitElision && i < 64 && localScores[i]&localScoreEntryInitialized != 0 && (!gcCandidate || !f.gcFrameRoots.TracksLocal(uint32(i)) || !f.gcFrameRoots.Conservative) {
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
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
	if f.gcDisableLegacyHandleCast {
		// Load pinned v6 GC registers (X20 = MUTATOR_CTX, X19 = CAGE_BASE) once
		// at the Go→Wasm adapter entry; internal calls and hostCallStub preserve X19/X20.
		f.emitLoadV6GCRegs()
	}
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
	if f.smallFrameSlot {
		a.SubImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0)
		a.Movk64(X16, 0, 1)
		a.SubSPReg(X16)
	}
	f.emitCalleeSavePrologue()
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
	var fpMovesBuf [8]regMove
	fpMoves := fpMovesBuf[:0]
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			src := fpArgRegs[fp]
			if pr, isFloat, ok := f.pinReg(i); ok && isFloat {
				if pr != src {
					fpMoves = append(fpMoves, regMove{dst: pr, src: src})
				}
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
				if pr == intArgRegs[gp] {
					a.MovReg32(pr, pr)
				} else if pr >= X8 {
					// Pinned locals live in X8..X15/X19..X27 (disjoint from incoming
					// intArgRegs X0..X7), so MOV Wd, Ws both copies and zero-extends
					// in one instruction instead of MOV W0, W0 + MOV Xd, X0.
					a.MovReg32(pr, intArgRegs[gp])
				} else {
					a.MovReg32(intArgRegs[gp], intArgRegs[gp])
					moves = append(moves, regMove{dst: pr, src: intArgRegs[gp]})
				}
				f.stats.peep("entry-i32-param-canonicalize")
			} else if pr != intArgRegs[gp] {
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
	if len(fpMoves) != 0 {
		fpSwapSlot := -1
		fpSwapChains := resolveRegMovesWindow(fpMoves,
			func(dst, src Reg) { a.FmovReg(dst, src, true) },
			func(x, y Reg) {
				if fpSwapSlot < 0 {
					fpSwapSlot = f.allocSpillSlot()
				}
				off := f.spillOff(fpSwapSlot)
				f.fst(SP, off, x, true)
				a.FmovReg(x, y, true)
				f.fld(y, SP, off, true)
			},
			func(r0, r1, r2 Reg) {
				if fpSwapSlot < 0 {
					fpSwapSlot = f.allocSpillSlot()
				}
				off := f.spillOff(fpSwapSlot)
				f.fst(SP, off, r0, true)
				a.FmovReg(r0, r1, true)
				a.FmovReg(r1, r2, true)
				f.fld(r2, SP, off, true)
			})
		f.stats.peepN("machine-swap-chain", fpSwapChains)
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
	if profileEnabled {
		f.collectProfileSources(internalOff)
	}
	f.emitV6ColdStubs()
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
			if f.sc != nil && f.adapterReturnOff != 0 {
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
