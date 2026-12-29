// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	"math/bits"
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type gcLiveFlow uint8

const (
	gcLiveNext gcLiveFlow = iota
	gcLiveIf
	gcLiveElse
	gcLiveBr
	gcLiveBrIf
	gcLiveBrTable
	gcLiveStop
)

const noGCLiveIndex = ^uint32(0)

const maxGCFrameLivenessArenaBytes = 64 << 20

const maxGCFrameBranchTargets = maxGCFrameLivenessArenaBytes / 4

const maxGCFrameLivenessWorkWords = maxGCFrameLivenessArenaBytes / 8

// The graph admission product bounds one sweep. This second limit also caps
// repeated convergence work across cyclic control flow; exhaustion rejects the
// exact root plan instead of publishing a partial fixed point.
const maxGCFrameLivenessCumulativeWork = maxGCFrameLivenessWorkWords * 8

// Both native backends compute exact local liveness for functions without EH.
// The historical conservative limits remain available for admission comparisons.
// A root-free collecting function has no retention cost and always uses the
// cheap site-counting path.
// Fixed EH payload roots are accounted independently and remain always live.
const (
	gcFrameConservativeLocalLimit    = 4
	gcFrameConservativeRootByteLimit = 512
	gcFrameSparseRootCountThreshold  = 1024
)

func gcFramePreferConservativeMasks(localRoots, bodyBytes int) bool {
	if localRoots < 0 || bodyBytes < 0 {
		return false
	}
	if localRoots == 0 {
		return true
	}
	return localRoots <= gcFrameConservativeLocalLimit && bodyBytes <= gcFrameConservativeRootByteLimit/localRoots
}

func gcFrameLivenessArenaFits(nodes, words int) bool {
	return nodes >= 0 && words > 0 && (nodes == 0 || words <= maxGCFrameLivenessArenaBytes/8/nodes)
}

func gcFrameLivenessWorkFits(nodes, branchEdges, words int) bool {
	units := nodes + branchEdges
	return nodes >= 0 && branchEdges >= 0 && units >= nodes && words > 0 &&
		(units == 0 || words <= maxGCFrameLivenessWorkWords/units)
}

// The predecessor directory supports change-driven backwards propagation.
// It stores one source index per CFG edge plus CSR offsets, a reusable queue,
// and one queued flag per node.
func gcFramePredecessorArenaFits(nodes, edges int) bool {
	if nodes < 0 || edges < 0 || nodes > (maxGCFrameLivenessArenaBytes-4)/9 {
		return false
	}
	remaining := maxGCFrameLivenessArenaBytes - 4 - 9*nodes
	return edges <= remaining/4
}

type gcLiveNode struct {
	use, def   uint32 // tracked-root indexes, or noGCLiveIndex
	index      uint32 // control frame, branch frame, or br_table target-arena start
	indexN     uint32 // br_table target count
	succ       [2]uint32
	flow       gcLiveFlow
	succN      uint8
	allocation bool
	nativeCall bool
	reachable  bool
}

func (n *gcLiveNode) addSucc(index int) {
	if n.succN >= uint8(len(n.succ)) || index < 0 || uint64(index) > uint64(^uint32(0)) {
		panic("GC liveness node has invalid fixed successor")
	}
	n.succ[n.succN] = uint32(index)
	n.succN++
}

type gcLiveFrame struct {
	loop     bool
	header   int
	elseNode int
	endNode  int
}

type gcFrameLiveMasks struct {
	words        []uint64 // site-major: allocation sites, then native calls
	rootIndexes  []uint32 // nil is identity; otherwise each bit maps to an input local index
	allocationN  int
	callN        int
	wordsPerSite int
}

// gcFrameLivenessScratch owns temporary graph and dataflow arenas. A root-plan
// builder processes functions serially and can reuse one scratch value. Final
// mask words and root indexes are not stored here because plans retain them.
type gcFrameLivenessScratch struct {
	rootByLocalIndex map[uint32]uint32
	rootToLiveIndex  map[uint32]uint32
	usedRootBits     []uint64
	frames           []gcLiveFrame
	stack            []int
	nodes            []gcLiveNode
	branchTargets    []uint32
	work             []int
	liveIn           []uint64
	predOffsets      []uint32
	predCursor       []uint32
	predSources      []uint32
	queued           []bool
}

var gcFrameLivenessScratchSlot atomic.Pointer[gcFrameLivenessScratch]

func acquireGCFrameLivenessScratch() *gcFrameLivenessScratch {
	if s := gcFrameLivenessScratchSlot.Swap(nil); s != nil {
		return s
	}
	return new(gcFrameLivenessScratch)
}

func releaseGCFrameLivenessScratch(s *gcFrameLivenessScratch) {
	if s == nil {
		return
	}
	// Drop oversized slices so giant modules do not pin memory in the pool.
	const maxNodes = 4096
	const maxWords = 8192
	if cap(s.nodes) > maxNodes {
		s.nodes = nil
	}
	if cap(s.frames) > 512 {
		s.frames = nil
	}
	if cap(s.stack) > 512 {
		s.stack = nil
	}
	if cap(s.branchTargets) > 1024 {
		s.branchTargets = nil
	}
	if cap(s.work) > maxNodes {
		s.work = nil
	}
	if cap(s.liveIn) > maxWords {
		s.liveIn = nil
	}
	if cap(s.predOffsets) > maxNodes {
		s.predOffsets = nil
	}
	if cap(s.predCursor) > maxNodes {
		s.predCursor = nil
	}
	if cap(s.predSources) > maxWords {
		s.predSources = nil
	}
	if cap(s.queued) > maxNodes {
		s.queued = nil
	}
	if cap(s.usedRootBits) > 64 {
		s.usedRootBits = nil
	}
	if len(s.rootByLocalIndex) > 128 {
		s.rootByLocalIndex = nil
	} else {
		clear(s.rootByLocalIndex)
	}
	if len(s.rootToLiveIndex) > 128 {
		s.rootToLiveIndex = nil
	} else {
		clear(s.rootToLiveIndex)
	}
	gcFrameLivenessScratchSlot.Store(s)
}

func gcFrameScratchEmpty[T any](storage *[]T, capacity int) []T {
	if cap(*storage) < capacity {
		*storage = make([]T, 0, capacity)
	} else {
		*storage = (*storage)[:0]
	}
	return *storage
}

func gcFrameScratchZeroed[T any](storage *[]T, length int) []T {
	if cap(*storage) < length {
		*storage = make([]T, length)
	} else {
		*storage = (*storage)[:length]
		clear(*storage)
	}
	return *storage
}

func gcFrameLiveMaskArenaFits(allocationN, callN, wordsPerSite int) bool {
	if allocationN < 0 || callN < 0 || wordsPerSite <= 0 || allocationN > int(^uint(0)>>1)-callN {
		return false
	}
	sites := allocationN + callN
	return sites == 0 || wordsPerSite <= maxGCFrameLivenessArenaBytes/8/sites
}

func newGCFrameLiveMasks(allocationN, callN, wordsPerSite int) gcFrameLiveMasks {
	if !gcFrameLiveMaskArenaFits(allocationN, callN, wordsPerSite) {
		return gcFrameLiveMasks{}
	}
	return gcFrameLiveMasks{
		words:        make([]uint64, (allocationN+callN)*wordsPerSite),
		allocationN:  allocationN,
		callN:        callN,
		wordsPerSite: wordsPerSite,
	}
}

func (m gcFrameLiveMasks) site(site int) []uint64 {
	start := site * m.wordsPerSite
	return m.words[start : start+m.wordsPerSite]
}

// gcFrameCompactLiveLocals removes collector locals that are dead at every
// collecting site and returns the maximum population live at any one site.
// Masks remain site-major and exact; the returned local slice preserves its
// original frame order.
// Keep this large compile-time helper out of newGCFrameRootPlan. TinyGo's size
// optimizer otherwise inlines it and grows the minimal runtime substantially.
//
//go:noinline
func gcFrameCompactLiveLocalsArena(locals []shared.GCFrameLocal, masks gcFrameLiveMasks) ([]shared.GCFrameLocal, gcFrameLiveMasks, int, error) {
	rootCount := len(locals)
	if masks.rootIndexes != nil {
		rootCount = len(masks.rootIndexes)
		previous := -1
		for _, local := range masks.rootIndexes {
			if int(local) >= len(locals) || int(local) <= previous {
				return nil, gcFrameLiveMasks{}, 0, fmt.Errorf("GC local liveness root index %d is invalid or unordered", local)
			}
			previous = int(local)
		}
	}
	wordCount := (rootCount + 63) / 64
	if wordCount == 0 {
		wordCount = 1
	}
	totalSites := masks.allocationN + masks.callN
	if masks.wordsPerSite != wordCount || len(masks.words) != totalSites*wordCount {
		return nil, gcFrameLiveMasks{}, 0, fmt.Errorf("GC local liveness mask arena has %d words at width %d, want %d at width %d", len(masks.words), masks.wordsPerSite, totalSites*wordCount, wordCount)
	}
	union := make([]uint64, wordCount)
	maximum := 0
	for site := 0; site < totalSites; site++ {
		live := 0
		for word, value := range masks.site(site) {
			union[word] |= value
			live += bits.OnesCount64(value)
		}
		if live > maximum {
			maximum = live
		}
	}
	// Every set bit in a site belongs to the union. Retain a direct old-to-new
	// mapping so reconstruction visits arena words and live bits rather than
	// rescanning the complete retained union at every site.
	remap := make([]uint32, rootCount)
	kept := 0
	compactedLocals := make([]shared.GCFrameLocal, 0, rootCount)
	for root := 0; root < rootCount; root++ {
		if union[root/64]&(uint64(1)<<uint(root%64)) != 0 {
			remap[root] = uint32(kept)
			local := root
			if masks.rootIndexes != nil {
				local = int(masks.rootIndexes[root])
			}
			compactedLocals = append(compactedLocals, locals[local])
			kept++
		}
	}
	newWordCount := (kept + 63) / 64
	if newWordCount == 0 {
		newWordCount = 1
	}
	compactedMasks := masks
	if newWordCount != wordCount || kept != rootCount {
		if !gcFrameLiveMaskArenaFits(masks.allocationN, masks.callN, newWordCount) {
			return nil, gcFrameLiveMasks{}, 0, fmt.Errorf("compacted GC local liveness mask arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
		}
		compactedMasks = newGCFrameLiveMasks(masks.allocationN, masks.callN, newWordCount)
	}
	compactedMasks.rootIndexes = nil
	for site := 0; site < totalSites; site++ {
		oldWords := masks.site(site)
		var newLow uint64
		for word := 0; word < wordCount; word++ {
			value := oldWords[word]
			for value != 0 {
				bit := bits.TrailingZeros64(value)
				value &= value - 1
				oldRoot := word*64 + bit
				if oldRoot >= len(remap) { // Ignore unused padding bits in the final word.
					continue
				}
				root := int(remap[oldRoot])
				if root < 64 {
					newLow |= uint64(1) << uint(root)
				} else {
					compactedMasks.site(site)[root/64] |= uint64(1) << uint(root%64)
				}
			}
		}
		compactedMasks.site(site)[0] = newLow
	}
	return compactedLocals, compactedMasks, maximum, nil
}

// gcFrameLocalLiveness computes architecture-independent exact backwards local
// liveness over the validated structured Wasm CFG. Every site occupies one or
// more words in a single pointer-free site-major arena.
// Small functions retain the one-word dataflow path; larger functions use one
// bounded nodes-by-words arena rather than per-node heap bitsets. The tracked
// population may exceed the final per-site root limit; compaction and admission
// apply that limit after this exact analysis.
func gcFrameLocalLivenessArena(body []byte, locals []shared.GCFrameLocal) (gcFrameLiveMasks, error) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	return gcFrameLocalLivenessArenaWithClassifier(body, locals, &classifier)
}

func gcFrameLocalLivenessArenaWithClassifier(body []byte, locals []shared.GCFrameLocal, classifier *wasm.ModuleInstructionClassifier) (gcFrameLiveMasks, error) {
	return gcFrameLocalLivenessArenaWithScratch(body, locals, classifier, nil)
}

func gcFrameLocalLivenessArenaWithScratch(body []byte, locals []shared.GCFrameLocal, classifier *wasm.ModuleInstructionClassifier, scratch *gcFrameLivenessScratch) (gcFrameLiveMasks, error) {
	if len(locals) > shared.GCFrameTrackedLocalLimit {
		return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness tracks %d locals, limit %d", len(locals), shared.GCFrameTrackedLocalLimit)
	}
	if scratch == nil {
		scratch = new(gcFrameLivenessScratch)
	}
	var rootByLocalArr [64]uint32
	useSmallRootArr := true
	for _, local := range locals {
		if local.Index >= uint32(len(rootByLocalArr)) {
			useSmallRootArr = false
			break
		}
	}
	var rootByLocalIndex map[uint32]uint32
	if useSmallRootArr {
		for i := range rootByLocalArr {
			rootByLocalArr[i] = noGCLiveIndex
		}
		for i, local := range locals {
			rootByLocalArr[local.Index] = uint32(i)
		}
	} else {
		rootByLocalIndex = scratch.rootByLocalIndex
		if rootByLocalIndex == nil {
			rootByLocalIndex = make(map[uint32]uint32, len(locals))
			scratch.rootByLocalIndex = rootByLocalIndex
		} else {
			clear(rootByLocalIndex)
		}
		for i, local := range locals {
			rootByLocalIndex[local.Index] = uint32(i)
		}
	}
	var usedRootBits []uint64
	usedRootCount := len(locals)
	if len(locals) > gcFrameSparseRootCountThreshold {
		usedRootBits = gcFrameScratchZeroed(&scratch.usedRootBits, (len(locals)+63)/64)
		usedRootCount = 0
	}

	r := wasm.NewReader(body)
	frames := gcFrameScratchEmpty(&scratch.frames, 1)
	frames = append(frames, gcLiveFrame{header: -1, elseNode: -1, endNode: -1})
	stack := gcFrameScratchEmpty(&scratch.stack, 1)
	stack = append(stack, 0)
	nodes := gcFrameScratchEmpty(&scratch.nodes, len(body)/2+1)
	branchTargets := gcFrameScratchEmpty(&scratch.branchTargets, 0)
	work := gcFrameScratchEmpty(&scratch.work, 1)
	defer func() {
		scratch.frames = frames
		scratch.stack = stack
		scratch.nodes = nodes
		scratch.branchTargets = branchTargets
		scratch.work = work
	}()
	allocationN, nativeCallN := 0, 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return gcFrameLiveMasks{}, err
		}
		node := gcLiveNode{flow: gcLiveNext, use: noGCLiveIndex, def: noGCLiveIndex, index: noGCLiveIndex}
		var imm wasm.InstructionImmediate
		if op == 0x0e { // br_table keeps every target, unlike the cheap classifier.
			n, err := r.U32()
			if err != nil {
				return gcFrameLiveMasks{}, err
			}
			count := uint64(n) + 1 // the vector plus its default target
			if count > uint64(^uint32(0)) || uint64(len(branchTargets))+count > uint64(^uint32(0)) {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness br_table target count exceeds implementation limit")
			}
			if count > uint64(maxGCFrameBranchTargets) || uint64(len(branchTargets))+count > uint64(maxGCFrameBranchTargets) {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness br_table target arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
			}
			node.flow = gcLiveBrTable
			node.index = uint32(len(branchTargets))
			node.indexN = uint32(count)
			for i := uint64(0); i < count; i++ {
				depth, err := r.U32()
				if err != nil {
					return gcFrameLiveMasks{}, err
				}
				target, ok := gcLiveBranchFrame(stack, depth)
				if !ok {
					return gcFrameLiveMasks{}, fmt.Errorf("GC liveness br_table depth %d is out of range", depth)
				}
				branchTargets = append(branchTargets, uint32(target))
			}
			imm.Kind = wasm.InstrBrTable
		} else if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return gcFrameLiveMasks{}, err
		}

		switch imm.Kind {
		case wasm.InstrLocalGet:
			if useSmallRootArr {
				if imm.Index < uint32(len(rootByLocalArr)) {
					node.use = rootByLocalArr[imm.Index]
				}
			} else if bit, ok := rootByLocalIndex[imm.Index]; ok {
				node.use = bit
			}
		case wasm.InstrLocalSet, wasm.InstrLocalTee:
			if useSmallRootArr {
				if imm.Index < uint32(len(rootByLocalArr)) {
					node.def = rootByLocalArr[imm.Index]
				}
			} else if bit, ok := rootByLocalIndex[imm.Index]; ok {
				node.def = bit
			}
		}
		node.nativeCall = gcFrameNativeCall(imm.Kind)
		keep := node.use != noGCLiveIndex || node.def != noGCLiveIndex || node.nativeCall || node.flow == gcLiveBrTable
		if gcFrameInstructionMayAllocate(op, imm) {
			node.allocation = true
			keep = true
		}

		nodeIndex := len(nodes)
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			keep = true
			frames = append(frames, gcLiveFrame{loop: op == 0x03, header: nodeIndex, elseNode: -1, endNode: -1})
			node.index = uint32(len(frames) - 1)
			stack = append(stack, int(node.index))
			if op == 0x04 {
				node.flow = gcLiveIf
			}
		case 0x05: // else
			keep = true
			if len(stack) <= 1 {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness else without if")
			}
			top := stack[len(stack)-1]
			frames[top].elseNode = nodeIndex
			node.index, node.flow = uint32(top), gcLiveElse
		case 0x0b: // end
			keep = true
			if len(stack) == 0 {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness end without frame")
			}
			top := stack[len(stack)-1]
			frames[top].endNode = nodeIndex
			stack = stack[:len(stack)-1]
		case 0x0c: // br
			keep = true
			target, ok := gcLiveBranchFrame(stack, imm.Index)
			if !ok {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness br depth %d is out of range", imm.Index)
			}
			node.flow, node.index = gcLiveBr, uint32(target)
		case 0x0d: // br_if
			keep = true
			target, ok := gcLiveBranchFrame(stack, imm.Index)
			if !ok {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness br_if depth %d is out of range", imm.Index)
			}
			node.flow, node.index = gcLiveBrIf, uint32(target)
		case 0x00, 0x0f: // unreachable, return
			keep = true
			node.flow = gcLiveStop
		}
		switch imm.Kind {
		case wasm.InstrBrOnNull, wasm.InstrBrOnNonNull, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
			keep = true
			target, ok := gcLiveBranchFrame(stack, imm.Index)
			if !ok {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness reference branch depth %d is out of range", imm.Index)
			}
			node.flow, node.index = gcLiveBrIf, uint32(target)
		case wasm.InstrThrow, wasm.InstrThrowRef, wasm.InstrReturnCall, wasm.InstrReturnCallIndirect, wasm.InstrReturnCallRef:
			keep = true
			node.flow = gcLiveStop
		}
		if !keep {
			continue
		}
		if node.nativeCall {
			nativeCallN++
		}
		if node.allocation {
			allocationN++
		}
		nodes = append(nodes, node)
	}
	if len(stack) != 0 || len(nodes) == 0 || frames[0].endNode < 0 {
		return gcFrameLiveMasks{}, fmt.Errorf("GC liveness body has unterminated control frames")
	}

	resolveTarget := func(frameIndex int) (int, bool, error) {
		if frameIndex < 0 || frameIndex >= len(frames) || frames[frameIndex].endNode < 0 {
			return 0, false, fmt.Errorf("GC liveness branch frame %d is unresolved", frameIndex)
		}
		target := frames[frameIndex].endNode + 1
		if frames[frameIndex].loop {
			target = frames[frameIndex].header + 1
		}
		return target, target < len(nodes), nil
	}
	branchEdgeN := 0
	for i := range nodes {
		next := i + 1
		addNext := func() {
			if next < len(nodes) {
				nodes[i].addSucc(next)
			}
		}
		addTarget := func(frameIndex int) error {
			target, ok, err := resolveTarget(frameIndex)
			if err != nil {
				return err
			}
			if ok {
				nodes[i].addSucc(target)
			}
			return nil
		}
		switch nodes[i].flow {
		case gcLiveNext:
			addNext()
		case gcLiveIf:
			addNext()
			frame := frames[int(nodes[i].index)]
			if frame.elseNode >= 0 {
				nodes[i].addSucc(frame.elseNode + 1)
			} else if frame.endNode+1 < len(nodes) {
				nodes[i].addSucc(frame.endNode + 1)
			}
		case gcLiveElse:
			frame := frames[int(nodes[i].index)]
			if frame.endNode+1 < len(nodes) {
				nodes[i].addSucc(frame.endNode + 1)
			}
		case gcLiveBr:
			if err := addTarget(int(nodes[i].index)); err != nil {
				return gcFrameLiveMasks{}, err
			}
		case gcLiveBrIf:
			addNext()
			if err := addTarget(int(nodes[i].index)); err != nil {
				return gcFrameLiveMasks{}, err
			}
		case gcLiveBrTable:
			start := int(nodes[i].index)
			end := start + int(nodes[i].indexN)
			targets := branchTargets[start:end]
			succN := 0
			for _, frameIndex := range targets {
				target, ok, err := resolveTarget(int(frameIndex))
				if err != nil {
					return gcFrameLiveMasks{}, err
				}
				if ok {
					targets[succN] = uint32(target)
					succN++
				}
			}
			// The liveness equation unions successors, so duplicate destinations
			// carry no information. Compact them once before bitmap dataflow to
			// keep repeated br_table labels from multiplying work by local width.
			targets = targets[:succN]
			for a := 1; a < len(targets); a++ {
				x := targets[a]
				b := a - 1
				for b >= 0 && targets[b] > x {
					targets[b+1] = targets[b]
					b--
				}
				targets[b+1] = x
			}
			if len(targets) > 1 {
				w := 1
				for a := 1; a < len(targets); a++ {
					if targets[a] != targets[w-1] {
						targets[w] = targets[a]
						w++
					}
				}
				targets = targets[:w]
			}
			nodes[i].indexN = uint32(len(targets))
			branchEdgeN += len(targets)
		case gcLiveStop:
		}
	}
	work = append(work, 0)
	for len(work) != 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		if i < 0 || i >= len(nodes) || nodes[i].reachable {
			continue
		}
		nodes[i].reachable = true
		if nodes[i].use != noGCLiveIndex && len(usedRootBits) != 0 {
			root := int(nodes[i].use)
			mask := uint64(1) << uint(root%64)
			if usedRootBits[root/64]&mask == 0 {
				usedRootCount++
				usedRootBits[root/64] |= mask
			}
		}
		for j := uint8(0); j < nodes[i].succN; j++ {
			work = append(work, int(nodes[i].succ[j]))
		}
		if nodes[i].indexN != 0 {
			start := int(nodes[i].index)
			for _, succ := range branchTargets[start : start+int(nodes[i].indexN)] {
				work = append(work, int(succ))
			}
		}
	}
	allocationN, nativeCallN, sweepNodeUnits := 0, 0, 0
	for i := range nodes {
		if nodes[i].reachable {
			sweepNodeUnits += 1 + int(nodes[i].succN) + int(nodes[i].indexN)
			if nodes[i].allocation {
				allocationN++
			}
			if nodes[i].nativeCall {
				nativeCallN++
			}
		}
	}
	analysisRootCount := len(locals)
	var rootIndexes []uint32
	if len(usedRootBits) != 0 && usedRootCount != len(locals) {
		usedRoots := make([]uint32, 0, usedRootCount)
		for word, value := range usedRootBits {
			for value != 0 {
				bit := bits.TrailingZeros64(value)
				value &= value - 1
				usedRoots = append(usedRoots, uint32(word*64+bit))
			}
		}
		rootToLiveIndex := scratch.rootToLiveIndex
		if rootToLiveIndex == nil {
			rootToLiveIndex = make(map[uint32]uint32, len(usedRoots))
			scratch.rootToLiveIndex = rootToLiveIndex
		} else {
			clear(rootToLiveIndex)
		}
		for index, root := range usedRoots {
			rootToLiveIndex[root] = uint32(index)
		}
		for i := range nodes {
			if !nodes[i].reachable {
				nodes[i].use, nodes[i].def = noGCLiveIndex, noGCLiveIndex
				continue
			}
			if nodes[i].use != noGCLiveIndex {
				nodes[i].use = rootToLiveIndex[nodes[i].use]
			}
			if nodes[i].def != noGCLiveIndex {
				if index, ok := rootToLiveIndex[nodes[i].def]; ok {
					nodes[i].def = index
				} else {
					nodes[i].def = noGCLiveIndex
				}
			}
		}
		rootIndexes = usedRoots
		analysisRootCount = usedRootCount
	}
	wordCount := (analysisRootCount + 63) / 64
	if wordCount == 0 {
		wordCount = 1
	}
	if !gcFrameLivenessArenaFits(len(nodes), wordCount) {
		return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
	}
	if !gcFrameLivenessWorkFits(len(nodes), branchEdgeN, wordCount) {
		return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness graph exceeds %d bitmap-word implementation limit", maxGCFrameLivenessWorkWords)
	}
	if sweepNodeUnits > maxGCFrameLivenessCumulativeWork/wordCount {
		return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness convergence exceeds %d bitmap-word operations", maxGCFrameLivenessCumulativeWork)
	}
	liveIn := gcFrameScratchZeroed(&scratch.liveIn, len(nodes)*wordCount)
	cumulativeWork := 0
	sweepWork := sweepNodeUnits * wordCount
	changed := true
	// Reverse-order sweeps are cheaper for the common case and usually converge
	// quickly on structured Wasm. Bound that shortcut to four passes; graphs that
	// need more propagation switch to a predecessor worklist instead of paying
	// for another whole-graph sweep.
	for sweep := 0; sweep < 4 && changed; sweep++ {
		if cumulativeWork > maxGCFrameLivenessCumulativeWork-sweepWork {
			return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness convergence exceeds %d bitmap-word operations", maxGCFrameLivenessCumulativeWork)
		}
		cumulativeWork += sweepWork
		changed = false
		for i := len(nodes) - 1; i >= 0; i-- {
			if !nodes[i].reachable {
				continue
			}
			base := i * wordCount
			for word := 0; word < wordCount; word++ {
				var in uint64
				for j := uint8(0); j < nodes[i].succN; j++ {
					in |= liveIn[int(nodes[i].succ[j])*wordCount+word]
				}
				if nodes[i].indexN != 0 {
					start := int(nodes[i].index)
					for _, succ := range branchTargets[start : start+int(nodes[i].indexN)] {
						in |= liveIn[int(succ)*wordCount+word]
					}
				}
				if nodes[i].def != noGCLiveIndex && int(nodes[i].def/64) == word {
					in &^= uint64(1) << uint(nodes[i].def%64)
				}
				if nodes[i].use != noGCLiveIndex && int(nodes[i].use/64) == word {
					in |= uint64(1) << uint(nodes[i].use%64)
				}
				if in != liveIn[base+word] {
					liveIn[base+word] = in
					changed = true
				}
			}
		}
	}
	if changed {
		transfer := func(i int) bool {
			base := i * wordCount
			changed := false
			for word := 0; word < wordCount; word++ {
				var in uint64
				for j := uint8(0); j < nodes[i].succN; j++ {
					in |= liveIn[int(nodes[i].succ[j])*wordCount+word]
				}
				if nodes[i].indexN != 0 {
					start := int(nodes[i].index)
					for _, succ := range branchTargets[start : start+int(nodes[i].indexN)] {
						in |= liveIn[int(succ)*wordCount+word]
					}
				}
				if nodes[i].def != noGCLiveIndex && int(nodes[i].def/64) == word {
					in &^= uint64(1) << uint(nodes[i].def%64)
				}
				if nodes[i].use != noGCLiveIndex && int(nodes[i].use/64) == word {
					in |= uint64(1) << uint(nodes[i].use%64)
				}
				if in != liveIn[base+word] {
					liveIn[base+word] = in
					changed = true
				}
			}
			return changed
		}
		edgeCount := 0
		for i := range nodes {
			if nodes[i].reachable {
				edgeCount += int(nodes[i].succN) + int(nodes[i].indexN)
			}
		}
		if edgeCount < 0 || !gcFramePredecessorArenaFits(len(nodes), edgeCount) {
			return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness predecessor arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
		}
		predOffsets := gcFrameScratchZeroed(&scratch.predOffsets, len(nodes)+1)
		predCursor := gcFrameScratchZeroed(&scratch.predCursor, len(nodes))
		countPredecessor := func(target uint32) error {
			if int(target) >= len(nodes) || !nodes[target].reachable {
				return fmt.Errorf("GC liveness predecessor target %d is invalid or unreachable", target)
			}
			if predCursor[target] == ^uint32(0) {
				return fmt.Errorf("GC liveness predecessor count exceeds implementation limit")
			}
			predCursor[target]++
			return nil
		}
		for source := range nodes {
			if !nodes[source].reachable {
				continue
			}
			for j := uint8(0); j < nodes[source].succN; j++ {
				if err := countPredecessor(nodes[source].succ[j]); err != nil {
					return gcFrameLiveMasks{}, err
				}
			}
			if nodes[source].indexN != 0 {
				start := int(nodes[source].index)
				for _, target := range branchTargets[start : start+int(nodes[source].indexN)] {
					if err := countPredecessor(target); err != nil {
						return gcFrameLiveMasks{}, err
					}
				}
			}
		}
		var totalPredecessors uint64
		for i, count := range predCursor {
			if totalPredecessors > uint64(^uint32(0))-uint64(count) {
				return gcFrameLiveMasks{}, fmt.Errorf("GC liveness predecessor arena exceeds implementation limit")
			}
			predOffsets[i] = uint32(totalPredecessors)
			totalPredecessors += uint64(count)
		}
		predOffsets[len(nodes)] = uint32(totalPredecessors)
		if totalPredecessors != uint64(edgeCount) {
			return gcFrameLiveMasks{}, fmt.Errorf("GC liveness predecessor count %d does not match CFG edge count %d", totalPredecessors, edgeCount)
		}
		copy(predCursor, predOffsets[:len(nodes)])
		predSources := gcFrameScratchZeroed(&scratch.predSources, edgeCount)
		appendPredecessor := func(source int, target uint32) error {
			position := predCursor[target]
			if position >= predOffsets[target+1] {
				return fmt.Errorf("GC liveness predecessor directory overflow at target %d", target)
			}
			predSources[position] = uint32(source)
			predCursor[target]++
			return nil
		}
		for source := range nodes {
			if !nodes[source].reachable {
				continue
			}
			for j := uint8(0); j < nodes[source].succN; j++ {
				if err := appendPredecessor(source, nodes[source].succ[j]); err != nil {
					return gcFrameLiveMasks{}, err
				}
			}
			if nodes[source].indexN != 0 {
				start := int(nodes[source].index)
				for _, target := range branchTargets[start : start+int(nodes[source].indexN)] {
					if err := appendPredecessor(source, target); err != nil {
						return gcFrameLiveMasks{}, err
					}
				}
			}
		}
		// The cursor arena is no longer needed for the predecessor CSR, so reuse
		// it as a bounded ring queue instead of allocating a second node slice.
		queue := predCursor
		queued := gcFrameScratchZeroed(&scratch.queued, len(nodes))
		queueHead, queueTail, queueCount := 0, 0, 0
		push := func(index uint32) bool {
			if queued[index] {
				return true
			}
			if queueCount == len(queue) {
				return false
			}
			queue[queueTail] = index
			queueTail++
			if queueTail == len(queue) {
				queueTail = 0
			}
			queueCount++
			queued[index] = true
			return true
		}
		for i := len(nodes) - 1; i >= 0; i-- {
			if nodes[i].reachable && !push(uint32(i)) {
				return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness work queue overflow")
			}
		}
		for queueCount != 0 {
			i := int(queue[queueHead])
			queueHead++
			if queueHead == len(queue) {
				queueHead = 0
			}
			queueCount--
			queued[i] = false
			predecessorCount := int(predOffsets[i+1] - predOffsets[i])
			successorCount := int(nodes[i].succN) + int(nodes[i].indexN)
			work := wordCount*(1+successorCount) + predecessorCount
			if work < 0 || cumulativeWork > maxGCFrameLivenessCumulativeWork-work {
				return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness convergence exceeds %d bitmap-word operations", maxGCFrameLivenessCumulativeWork)
			}
			cumulativeWork += work
			if transfer(i) {
				for predecessor := predOffsets[i]; predecessor < predOffsets[i+1]; predecessor++ {
					if !push(predSources[predecessor]) {
						return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness work queue overflow")
					}
				}
			}
		}
	}
	if !gcFrameLiveMaskArenaFits(allocationN, nativeCallN, wordCount) {
		return gcFrameLiveMasks{}, fmt.Errorf("GC local liveness mask arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
	}
	masks := newGCFrameLiveMasks(allocationN, nativeCallN, wordCount)
	masks.rootIndexes = rootIndexes
	allocationIndex, callIndex := 0, 0
	for i := range nodes {
		if !nodes[i].reachable {
			continue
		}
		words := liveIn[i*wordCount : (i+1)*wordCount]
		if nodes[i].allocation {
			copy(masks.site(allocationIndex), words)
			allocationIndex++
		}
		if nodes[i].nativeCall {
			copy(masks.site(allocationN+callIndex), words)
			callIndex++
		}
	}
	return masks, nil
}

func gcFrameBodyMayCollect(body []byte) bool {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	return gcFrameBodyMayCollectWithClassifier(body, &classifier)
}

// A wait can park the native activation while other agents collect. Keep its
// source mask even when a constant-zero timeout removes the native transition.
func gcFrameNativeCall(kind wasm.InstrKind) bool {
	return kind == wasm.InstrCall || kind == wasm.InstrCallIndirect || kind == wasm.InstrCallRef || kind == wasm.InstrMemoryAtomicWait32 || kind == wasm.InstrMemoryAtomicWait64
}

func gcFrameBodyMayCollectWithClassifier(body []byte, classifier *wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		var imm wasm.InstructionImmediate
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
		switch imm.Kind {
		case wasm.InstrCall, wasm.InstrCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCall, wasm.InstrReturnCallIndirect, wasm.InstrReturnCallRef, wasm.InstrMemoryAtomicWait32, wasm.InstrMemoryAtomicWait64:
			return true
		}
		if gcFrameInstructionMayAllocate(op, imm) {
			return true
		}
	}
	return false
}

func gcFrameInstructionMayAllocate(op byte, imm wasm.InstructionImmediate) bool {
	if op != 0xfb {
		return false
	}
	switch imm.Subopcode {
	case 0, 1, 6, 7, 8, 9, 10:
		return true
	case 26, 27:
		return compiledArchitecture == 4 // compact extern wrappers and shells
	default:
		return false
	}
}

func gcFrameBodyMayAllocateWithClassifier(body []byte, classifier *wasm.ModuleInstructionClassifier, typedModule ...*wasm.Module) bool {
	var m *wasm.Module
	if compiledArchitecture == 4 && len(typedModule) != 0 {
		m = typedModule[0]
	}
	r := wasm.NewReader(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		var imm wasm.InstructionImmediate
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
		if gcFrameInstructionMayAllocate(op, imm) || wasm.OpaqueStorageMutation(m, imm.Kind, imm.Index, imm.Index2) {
			return true
		}
	}
	return false
}

func gcFrameAllLiveMasksArena(body []byte, localRoots int) (gcFrameLiveMasks, error) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	return gcFrameAllLiveMasksArenaWithClassifier(body, localRoots, &classifier)
}

// gcFrameFastCountConservativeSites counts allocation and native-call safepoints
// in a single direct byte walk without per-instruction ModuleInstructionClassifier
// dispatch, falling back (ok=false) on complex prefixes (0xFC/0xFD/0xFE/EH/br_table).
func gcFrameFastCountConservativeSites(body []byte) (allocationN, callN int, ok bool) {
	i, n := 0, len(body)
	for i < n {
		op := body[i]
		i++
		var stepOK bool
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if: blocktype may be 0x63/0x64 <heaptype>
			if i, stepOK = fastSkipBlockType(body, i); !stepOK {
				return 0, 0, false
			}
		case 0xD0: // ref.null <heaptype>
			if i, stepOK = fastSkipHeapType(body, i); !stepOK {
				return 0, 0, false
			}
		case 0x0C, 0x0D, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x3F, 0x40, 0x41, 0x42, 0xD2, 0xD5, 0xD6:
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
		case 0x10, 0x14: // call, call_ref
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
			callN++
		case 0x11: // call_indirect
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
			callN++
		case 0x12, 0x15: // return_call, return_call_ref
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
		case 0x13: // return_call_indirect
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
			if i, stepOK = fastSkipLEB(body, i); !stepOK {
				return 0, 0, false
			}
		case 0x43: // f32.const
			i += 4
			if i > n {
				return 0, 0, false
			}
		case 0x44: // f64.const
			i += 8
			if i > n {
				return 0, 0, false
			}
		case 0xFB: // GC prefix
			var sub uint32
			if sub, i, stepOK = fastReadU32(body, i); !stepOK {
				return 0, 0, false
			}
			switch sub {
			case 0, 1, 6, 7: // struct.new*, array.new, array.new_default
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
				allocationN++
			case 8, 9, 10: // array.new_fixed, array.new_data, array.new_elem
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
				allocationN++
			case 2, 3, 4, 5, 17, 18, 19: // struct.get*, struct.set, array.copy, array.init_data, array.init_elem
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
			case 11, 12, 13, 14, 16: // array.get*, array.set, array.fill
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
			case 20, 21, 22, 23: // ref.test*, ref.cast* <heaptype>
				if i, stepOK = fastSkipHeapType(body, i); !stepOK {
					return 0, 0, false
				}
			case 15, 26, 27, 28, 29, 30: // array.len, extern/any convert, i31
			default:
				return 0, 0, false
			}
		case 0x00, 0x01, 0x05, 0x0B, 0x0F, 0x1A, 0x1B, 0xD1, 0xD3, 0xD4:
			// zero-immediate control/stack/ref ops
		default:
			if op >= 0x45 && op <= 0xC4 {
				// zero-immediate numeric ops
			} else if op >= 0x28 && op <= 0x3E {
				var flags uint32
				if flags, i, stepOK = fastReadU32(body, i); !stepOK {
					return 0, 0, false
				}
				if flags&0x40 != 0 {
					if i, stepOK = fastSkipLEB(body, i); !stepOK {
						return 0, 0, false
					}
				}
				if i, stepOK = fastSkipLEB(body, i); !stepOK {
					return 0, 0, false
				}
			} else {
				return 0, 0, false
			}
		}
	}
	return allocationN, callN, true
}

func gcFrameAllLiveMasksArenaWithClassifier(body []byte, localRoots int, classifier *wasm.ModuleInstructionClassifier, typedModule ...*wasm.Module) (gcFrameLiveMasks, error) {
	var m *wasm.Module
	if len(typedModule) != 0 {
		m = typedModule[0]
	}
	if localRoots < 0 || localRoots > shared.GCFrameTrackedLocalLimit {
		return gcFrameLiveMasks{}, fmt.Errorf("GC conservative liveness tracks %d locals, representation limit %d", localRoots, shared.GCFrameTrackedLocalLimit)
	}
	wordCount := (localRoots + 63) / 64
	if wordCount == 0 {
		wordCount = 1
	}
	var stackWord [1]uint64
	var words []uint64
	if wordCount == 1 {
		words = stackWord[:]
	} else {
		words = make([]uint64, wordCount)
	}
	for i := range words {
		words[i] = ^uint64(0)
	}
	if remain := uint(localRoots % 64); remain != 0 {
		words[len(words)-1] = uint64(1)<<remain - 1
	} else if localRoots == 0 {
		words[0] = 0
	}
	countSites := func() (allocationN, callN int, err error) {
		if m == nil && compiledArchitecture != 4 {
			if aN, cN, ok := gcFrameFastCountConservativeSites(body); ok {
				return aN, cN, nil
			}
		}
		r := wasm.NewReader(body)
		for r.HasNext() {
			op, readErr := r.Byte()
			if readErr != nil {
				return 0, 0, readErr
			}
			var imm wasm.InstructionImmediate
			if readErr := classifier.ClassifyInto(r, op, &imm); readErr != nil {
				return 0, 0, readErr
			}
			if op == 0xfb {
				if gcFrameInstructionMayAllocate(op, imm) {
					allocationN++
				}
			}
			if wasm.OpaqueStorageMutation(m, imm.Kind, imm.Index, imm.Index2) {
				allocationN++
			}
			if gcFrameNativeCall(imm.Kind) {
				callN++
			}
		}
		return allocationN, callN, nil
	}
	allocationN, callN, err := countSites()
	if err != nil {
		return gcFrameLiveMasks{}, err
	}
	if !gcFrameLiveMaskArenaFits(allocationN, callN, wordCount) {
		return gcFrameLiveMasks{}, fmt.Errorf("GC conservative liveness mask arena exceeds %d-byte implementation limit", maxGCFrameLivenessArenaBytes)
	}
	masks := newGCFrameLiveMasks(allocationN, callN, wordCount)
	if wordCount == 1 {
		w0 := words[0]
		for i := range masks.words {
			masks.words[i] = w0
		}
	} else {
		totalSites := allocationN + callN
		for site := 0; site < totalSites; site++ {
			copy(masks.site(site), words)
		}
	}
	return masks, nil
}

func gcLiveBranchFrame(stack []int, depth uint32) (int, bool) {
	if uint64(depth) >= uint64(len(stack)) {
		return 0, false
	}
	return stack[len(stack)-1-int(depth)], true
}

// Conservative masks scan every byte-stream site. Terminating transfers can
// leave valid but unreachable calls or allocations after structured control.
// Use CFG reachability for those bodies so masks match native emission.
func gcFrameNeedsReachableMasks(body []byte, classifier *wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
		switch op {
		case 0x00, 0x0c, 0x0e, 0x0f, 0x12, 0x13, 0x15:
			return true
		}
	}
	return false
}
