// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "github.com/wago-org/wago/src/core/compiler/wasm"

// LazyCompileDispatchBit tags parked host-control frames issued by immutable
// lazy-compilation stubs. It is disjoint from hostFuncRefDispatchBit (1<<31),
// gcStructDispatchBit (1<<30), and AtomicWaitDispatchBit (1<<29).
const LazyCompileDispatchBit uint32 = 1 << 28

// TierUpDispatchBit tags parked host-control frames issued by T1 hot-function
// tier-up stubs to promote a function (and its hot direct callees) to T3.
const TierUpDispatchBit uint32 = 1 << 27

// LazyFrontierConfig bounds how much of the call graph starting from exported
// functions (or a newly invoked lazy root) is compiled eagerly in one batch.
type LazyFrontierConfig struct {
	// MaxBranchDepth prunes direct call edges whose cumulative conditional-branch
	// depth from a root exceeds this limit.
	MaxBranchDepth int
	// MaxCallDepth prunes direct call edges deeper than this many call hops from
	// a root.
	MaxCallDepth int
	// MaxBatchBytes bounds non-root callee body bytes compiled in a single batch.
	// Seed roots (e.g. exported functions) are always included regardless of cap.
	MaxBatchBytes int
}

// DefaultLazyInitialConfig returns the Compile-time eager frontier policy for
// lazy modules: compile all exported functions (plus local start) and a decent
// slice of their direct callees, pruning deep cold branches.
func DefaultLazyInitialConfig(totalBodyBytes int) LazyFrontierConfig {
	maxBytes := 256 << 10
	if half := totalBodyBytes / 2; half > maxBytes {
		maxBytes = half
	}
	return LazyFrontierConfig{
		MaxBranchDepth: 6,
		MaxCallDepth:   8,
		MaxBatchBytes:  maxBytes,
	}
}

// DefaultLazyOnDemandConfig returns the on-demand batch policy when a deferred
// function is invoked at runtime: compile the target plus its immediate shallow
// callees to avoid cascading stub trips on hot cold-path helpers.
func DefaultLazyOnDemandConfig() LazyFrontierConfig {
	return LazyFrontierConfig{
		MaxBranchDepth: 3,
		MaxCallDepth:   4,
		MaxBatchBytes:  64 << 10,
	}
}

// ExportAndStartLocalRoots returns the deduplicated local function indices of
// all exported local functions (plus the module's local start function, if any).
func ExportAndStartLocalRoots(m *wasm.Module) []int {
	if m == nil || len(m.Code) == 0 {
		return nil
	}
	n := len(m.Code)
	imported := m.ImportedFuncCount()
	seen := make([]bool, n)
	roots := make([]int, 0, len(m.Exports)+1)
	add := func(localIdx int) {
		if localIdx >= 0 && localIdx < n && !seen[localIdx] {
			seen[localIdx] = true
			roots = append(roots, localIdx)
		}
	}
	if m.Start != nil && int(*m.Start) >= imported {
		add(int(*m.Start) - imported)
	}
	for i := range m.Exports {
		ex := m.Exports[i]
		if ex.Index.Kind == wasm.ExternFunc && int(ex.Index.Index) >= imported {
			add(int(ex.Index.Index) - imported)
		}
	}
	return roots
}

// CollectLazyFrontier performs a branch-depth-ordered BFS from roots and
// returns the uncompiled local function indices to compile in this batch.
//
// Seed roots are always included (if not already compiled). Direct callees
// (`call` / `return_call`) are admitted when their cumulative conditional-branch
// depth from a root is <= cfg.MaxBranchDepth, call-hop depth <= cfg.MaxCallDepth,
// and the batch stays within cfg.MaxBatchBytes.
func CollectLazyFrontier(
	m *wasm.Module,
	analysis *wasm.ValidatedModuleAnalysis,
	classifier *wasm.ModuleInstructionClassifier,
	roots []int,
	isCompiled func(localIdx int) bool,
	cfg LazyFrontierConfig,
) []int {
	if m == nil || len(m.Code) == 0 || len(roots) == 0 {
		return nil
	}
	n := len(m.Code)
	imported := m.ImportedFuncCount()
	if cfg.MaxBranchDepth < 0 {
		cfg.MaxBranchDepth = 0
	}
	if cfg.MaxCallDepth < 0 {
		cfg.MaxCallDepth = 0
	}
	const directCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasTailCall
	hasAnalysis := analysis != nil && analysis.ValidFor(m)

	type item struct {
		idx         int
		branchDepth int
		callDepth   int
		isRoot      bool
	}

	// Bucket queue indexed by branchDepth (0..MaxBranchDepth) so shallow-branch
	// callees are always admitted before deeper branches hit MaxBatchBytes.
	buckets := make([][]item, cfg.MaxBranchDepth+1)
	bestBranch := make([]int, n)
	for i := range bestBranch {
		bestBranch[i] = cfg.MaxBranchDepth + 1
	}
	selected := make([]bool, n)
	batch := make([]int, 0, len(roots)*2+8)
	batchBytes := 0

	push := func(localIdx, bDepth, cDepth int, isRoot bool) {
		if localIdx < 0 || localIdx >= n {
			return
		}
		if isCompiled != nil && isCompiled(localIdx) {
			return
		}
		if bDepth > cfg.MaxBranchDepth || (!isRoot && cDepth > cfg.MaxCallDepth) {
			return
		}
		if bDepth >= bestBranch[localIdx] {
			return
		}
		bestBranch[localIdx] = bDepth
		buckets[bDepth] = append(buckets[bDepth], item{
			idx:         localIdx,
			branchDepth: bDepth,
			callDepth:   cDepth,
			isRoot:      isRoot,
		})
	}

	for _, r := range roots {
		push(r, 0, 0, true)
	}

	type frameKind uint8
	const (
		frameBlock frameKind = iota
		frameLoop
		frameIf
	)
	type ctrlFrame struct {
		kind        frameKind
		seqBranches int
	}
	var stack [64]ctrlFrame
	var dynStack []ctrlFrame
	var imm wasm.InstructionImmediate

	for bDepth := 0; bDepth <= cfg.MaxBranchDepth; bDepth++ {
		for qi := 0; qi < len(buckets[bDepth]); qi++ {
			cur := buckets[bDepth][qi]
			if selected[cur.idx] || cur.branchDepth != bestBranch[cur.idx] {
				continue
			}
			bodyLen := len(m.Code[cur.idx].BodyBytes)
			if !cur.isRoot && cfg.MaxBatchBytes > 0 && batchBytes+bodyLen > cfg.MaxBatchBytes && len(batch) > len(roots) {
				continue
			}
			selected[cur.idx] = true
			batch = append(batch, cur.idx)
			batchBytes += bodyLen

			if cur.callDepth >= cfg.MaxCallDepth {
				continue
			}
			if hasAnalysis && analysis.Func(cur.idx).Flags&directCallMask == 0 {
				continue
			}
			body := m.Code[cur.idx].BodyBytes
			if len(body) == 0 {
				continue
			}
			r := wasm.NewReader(body)
			depth := 0
			ifDepth := 0
			topSeqBranches := 0
			dynStack = dynStack[:0]

			pushFrame := func(k frameKind) {
				f := ctrlFrame{kind: k}
				if depth < len(stack) {
					stack[depth] = f
				} else {
					dynStack = append(dynStack, f)
				}
				depth++
				if k == frameIf {
					ifDepth++
				}
			}
			frameAt := func(d int) *ctrlFrame {
				if d < len(stack) {
					return &stack[d]
				}
				return &dynStack[d-len(stack)]
			}
			popFrame := func() {
				if depth == 0 {
					return
				}
				depth--
				var k frameKind
				if depth < len(stack) {
					k = stack[depth].kind
				} else {
					k = dynStack[len(dynStack)-1].kind
					dynStack = dynStack[:len(dynStack)-1]
				}
				if k == frameIf && ifDepth > 0 {
					ifDepth--
				}
			}
			curSeqBranches := func() int {
				if depth == 0 {
					return topSeqBranches
				}
				return frameAt(depth - 1).seqBranches
			}
			incSeqBranches := func() {
				if depth == 0 {
					if topSeqBranches < 4 {
						topSeqBranches++
					}
					return
				}
				fr := frameAt(depth - 1)
				if fr.seqBranches < 4 {
					fr.seqBranches++
				}
			}

			for r.HasNext() {
				op, err := r.Byte()
				if err != nil {
					break
				}
				if op == 0x0b { // end
					popFrame()
					continue
				}
				if op == 0x05 { // else: reset sequential branch counter for else arm
					if depth > 0 {
						frameAt(depth - 1).seqBranches = 0
					}
					continue
				}
				imm = wasm.InstructionImmediate{}
				if classifier.ClassifyInto(r, op, &imm) != nil {
					break
				}
				switch imm.Kind {
				case wasm.InstrIf:
					pushFrame(frameIf)
				case wasm.InstrLoop:
					pushFrame(frameLoop)
				case wasm.InstrBlock, wasm.InstrTryTable:
					pushFrame(frameBlock)
				case wasm.InstrBrIf, wasm.InstrBrOnNull, wasm.InstrBrOnNonNull, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
					// A br_if targeting an enclosing loop header is a loop backedge,
					// not a cold guard guarding subsequent calls.
					isLoopBackedge := false
					lbl := int(imm.Index)
					if lbl >= 0 && lbl < depth && frameAt(depth-1-lbl).kind == frameLoop {
						isLoopBackedge = true
					}
					if !isLoopBackedge {
						incSeqBranches()
					}
				case wasm.InstrBrTable:
					incSeqBranches()
				case wasm.InstrCall, wasm.InstrReturnCall:
					gIdx := int(imm.Index)
					if gIdx >= imported {
						edgeCost := ifDepth + curSeqBranches()
						push(gIdx-imported, cur.branchDepth+edgeCost, cur.callDepth+1, false)
					}
				}
			}
		}
	}
	return batch
}
