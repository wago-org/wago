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
	"sort"
	"sync"
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type parallelCompiledFunc struct {
	code                  []byte
	relocs                []callReloc
	internalOff           int
	codeTailDataBytes     int
	requiresLSE           bool
	usedARM64Features     shared.ARM64Features
	directPrepared        bool
	directPreparedLight   bool
	directPreparedBounded bool
	gcHelperUses          uint64
	atomicHelperUses      uint8
	gcDeadBatchLayout     uint64
	gcI31Induction        bool
	gcReducedBounded      bool
	returnFact            analysis.ReturnFact
	err                   error
}

var parallelScratchPool = sync.Pool{
	New: func() any {
		return new(compileScratchOwner)
	},
}

// buildTwoWaveGroups collapses deep SCC wave chains into at most 2 parallel
// waves: wave 0 = all leaf functions (no calls, preserving 90%+ of callee
// clobber / return-fact wins), wave 1 = all remaining functions. This eliminates
// dozens of sequential wave barriers on large modules.
func buildTwoWaveGroups(n int, allHints []funcHints) [][]int {
	leaves := make([]int, 0, n/2)
	callers := make([]int, 0, n/2)
	for i := 0; i < n; i++ {
		if !allHints[i].flags.has(hintHasCall | hintHasNonDirectCall) {
			leaves = append(leaves, i)
		} else {
			callers = append(callers, i)
		}
	}
	if len(leaves) == 0 {
		return [][]int{callers}
	}
	if len(callers) == 0 {
		return [][]int{leaves}
	}
	return [][]int{leaves, callers}
}

// compileWaveParallel compiles an independent wave of local functions across
// workerCount goroutines using Longest-Processing-Time (LPT) scheduling and
// per-worker scratch arenas, returning results in the exact deterministic order
// of funcs.
func compileWaveParallel(
	funcs []int,
	workerCount int,
	m *wasm.Module,
	opts CompileOptions,
	policy CodegenPolicy,
	guardMode bool,
	boundsFacts bool,
	modGlobals []moduleGlobalPin,
	hostAdapters []bool,
	allHints []funcHints,
	hintSidecar funcHintSidecar,
	immutableTable immutableTableHint,
	templateSC *scratch,
) ([]parallelCompiledFunc, error) {
	n := len(funcs)
	out := make([]parallelCompiledFunc, n)
	wCount := workerCount
	if wCount > n {
		wCount = n
	}
	if wCount < 2 {
		wCount = 2
	}

	// Longest-Processing-Time (LPT) order: schedule the largest functions first
	// so heavy T3/T2 bodies start at t=0 and don't become tail stragglers.
	order := make([]int, n)
	for p := range order {
		order[p] = p
	}
	if n > wCount {
		sort.Slice(order, func(a, b int) bool {
			la := len(m.Code[funcs[order[a]]].BodyBytes)
			lb := len(m.Code[funcs[order[b]]].BodyBytes)
			if la != lb {
				return la > lb
			}
			return order[a] < order[b]
		})
	}

	var next atomic.Int32
	var firstErr atomic.Pointer[error]
	var wg sync.WaitGroup
	wg.Add(wCount)
	for w := 0; w < wCount; w++ {
		go func() {
			defer wg.Done()
			owner := parallelScratchPool.Get().(*compileScratchOwner)
			defer parallelScratchPool.Put(owner)

			wsc := owner.prepare(defaultStackArenaCap)
			wsc.taskDirectCalls = templateSC.taskDirectCalls
			wsc.arm64Features = templateSC.arm64Features
			wsc.v6GCABI = templateSC.v6GCABI
			wsc.v6NoRefRegABI = templateSC.v6NoRefRegABI
			wsc.sharedTailAdapterReturn = templateSC.sharedTailAdapterReturn
			wsc.v6FuncNoGC = templateSC.v6FuncNoGC
			wsc.v6FuncReadOnly = templateSC.v6FuncReadOnly
			wsc.calleeSavedGP = templateSC.calleeSavedGP
			wsc.calleeSavedFP = templateSC.calleeSavedFP
			wsc.calleeClobbers = templateSC.calleeClobbers
			wsc.calleeReturnFacts = templateSC.calleeReturnFacts
			wsc.privateGlobalOwner = templateSC.privateGlobalOwner
			wsc.globalInitOnlyWriter = templateSC.globalInitOnlyWriter
			wsc.startGlobalConsts = templateSC.startGlobalConsts
			wsc.startReachable = templateSC.startReachable
			wsc.startFuncIdx = templateSC.startFuncIdx
			wsc.tierPlan = templateSC.tierPlan
			wsc.optLevel = templateSC.optLevel
			wsc.skipRailIR = templateSC.skipRailIR
			wsc.memNoGrowMod = templateSC.memNoGrowMod
			wsc.classifier = templateSC.classifier
			wsc.moduleTypes = templateSC.moduleTypes
			wsc.hostSegmentProofs = templateSC.hostSegmentProofs
			defer func() {
				wsc.tierPlan = nil
				wsc.optLevel = shared.OptAuto
				wsc.skipRailIR = false
				wsc.memNoGrowMod = nil
				wsc.calleeClobbers = nil
				wsc.calleeReturnFacts = nil
				wsc.v6FuncNoGC = nil
				wsc.v6FuncReadOnly = nil
				wsc.privateGlobalOwner = nil
				wsc.globalInitOnlyWriter = nil
				wsc.startGlobalConsts = nil
				wsc.startReachable = nil
				wsc.hostSegmentProofs = nil
			}()

			// Reusable per-worker emission buffer to avoid per-function over-allocation.
			var asmBuf []byte
			for {
				if firstErr.Load() != nil {
					return
				}
				slot := int(next.Add(1) - 1)
				if slot >= n {
					return
				}
				pos := order[slot]
				i := funcs[pos]
				hints := hintSidecar.viewAt(allHints[i], i)
				needCap := asmCapForBody(len(m.Code[i].BodyBytes))
				if cap(asmBuf) < needCap {
					asmBuf = make([]byte, 0, needCap)
				}
				wsc.asm.B = asmBuf[:0]
				wsc.lastReturnFact = analysis.ReturnFact{}
				wsc.codeTailDataBytes = 0

				var fnCode []byte
				var rl []callReloc
				var internalOff int
				var err error

				directPreparedLeaf := !hints.flags.has(hintHasLoop|hintTouchesMemory|hintHasCall|hintHasNonDirectCall|hintUsesBulkMem|hintMutatesTable|hintModuleEH|hintModuleSIMD) &&
					len(m.Code[i].BodyBytes) <= 96 && hints.nLocals <= 8 && len(modGlobals) == 0 && len(opts.Codegen.Module.GCTypeLayouts) == 0
				canRailIR := railIREnabled && !wsc.skipRailIR && !directPreparedLeaf && !profileEnabled && !opts.Interruptible && !policy.CompactNative && len(opts.CustomInstructions) == 0 && !hints.flags.has(hintPreservesCallerPins)
				compiledRailIR := false
				if canRailIR {
					if ft, ok := m.LocalFuncType(i); ok {
						wsc.fnState.requiresLSE = false
						wsc.fnState.usedARM64Features = 0
						if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
							m, opts.Codegen.Module.GCTypeLayouts, i, m.Code[i].BodyBytes, ft, hints.nLocals,
							hostAdapters[i], guardMode, opts.Interruptible, modGlobals, &hints,
							nil, opts.GCStructHelpers, opts.GCArrayHelpers, opts.CustomInstructions,
							allHints, immutableTable, policy, wsc,
						); rErr == nil {
							fnCode, rl, internalOff = rCode, rRelocs, rInternal
							compiledRailIR = true
						}
					}
				}
				if !compiledRailIR {
					fnCode, rl, internalOff, err = (*zT1Fn)(nil).compileFunc(
						m, opts.Codegen.Module.GCTypeLayouts, i, hostAdapters[i], guardMode, boundsFacts,
						opts.Interruptible, modGlobals, &hints, immutableTable, opts.ImportBindings,
						opts.SyncHostCalls, opts.SyncHostSlots, opts.GCTypeSubtypingRefTest,
						opts.GCStructHelpers, opts.GCArrayHelpers, nil, opts.CustomInstructions,
						nil, allHints, policy, wsc,
					)
				}
				if err != nil {
					wrapped := fmt.Errorf("arm64: function %d: %w", i, err)
					out[pos].err = wrapped
					firstErr.CompareAndSwap(nil, &wrapped)
					return
				}
				// Copy exact emitted bytes out of reusable asmBuf so next iteration can reuse it.
				codeCopy := make([]byte, len(fnCode))
				copy(codeCopy, fnCode)
				if cap(fnCode) > cap(asmBuf) {
					asmBuf = fnCode[:0]
				}
				var rlCopy []callReloc
				if len(rl) > 0 {
					rlCopy = append([]callReloc(nil), rl...)
				}
				out[pos] = parallelCompiledFunc{
					code:                  codeCopy,
					relocs:                rlCopy,
					internalOff:           internalOff,
					codeTailDataBytes:     wsc.codeTailDataBytes,
					requiresLSE:           wsc.fnState.requiresLSE,
					usedARM64Features:     wsc.fnState.usedARM64Features,
					directPrepared:        wsc.directPrepared,
					directPreparedLight:   wsc.directPreparedLight,
					directPreparedBounded: wsc.directPreparedBounded,
					gcHelperUses:          wsc.fnState.gcHelperUses,
					atomicHelperUses:      wsc.fnState.atomicHelperUses,
					gcDeadBatchLayout:     wsc.fnState.gcDeadBatchLayout,
					gcI31Induction:        wsc.fnState.gcI31Induction,
					gcReducedBounded:      wsc.fnState.gcReducedBounded,
					returnFact:            wsc.lastReturnFact,
				}
			}
		}()
	}
	wg.Wait()
	if ep := firstErr.Load(); ep != nil {
		return nil, *ep
	}
	return out, nil
}
