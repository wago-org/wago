// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"fmt"
	"os"
	goruntime "runtime"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// Tier selects which compilation tier compiles a local Wasm function.
type Tier uint8

const (
	TierT1 Tier = iota // Valent Blocks single-pass native backend
	TierT2             // Fast linear-time T2 SSA (skips heavy GVN/unroll/deep LICM)
	TierT3             // Full optimizing T3 SSA (full LICM, unroll, VecPlan, divrem, remat)
)

func (t Tier) String() string {
	switch t {
	case TierT1:
		return "T1"
	case TierT2:
		return "T2"
	case TierT3:
		return "T3"
	default:
		return "unknown"
	}
}

// FuncRouteFlags packs per-function routing predicates into 16 bits.
type FuncRouteFlags uint16

const (
	RouteHasLoop FuncRouteFlags = 1 << iota
	RouteHasLoopMem
	RouteHasCall
	RouteHasNonDirectCall
	RouteCallsImport
	RouteCallsSelf
	RouteCalledInLoop
	RouteHasSIMD
	RouteHasFloat
	RouteHasControlFlow
	RouteHostAdapter
	RouteExportHot
	RouteExportRoot
	RouteHotLeaf
	RouteDisqualified
	RouteNestedLoop
)

// FuncRouteInfo carries the already-scanned per-function hints consumed by
// PlanModuleTiers with zero extra bytecode passes. Packed to 12 bytes to keep
// large-module routing overhead minimal.
type FuncRouteInfo struct {
	BodyLen    uint32
	ImmFreeOps uint16
	NLocals    uint16
	CallSites  uint16
	Flags      FuncRouteFlags
}

func (in *FuncRouteInfo) has(f FuncRouteFlags) bool { return in.Flags&f != 0 }

func ClampU16(v int) uint16 {
	if v <= 0 {
		return 0
	}
	if v > 0xffff {
		return 0xffff
	}
	return uint16(v)
}

// MarkExportHot marks local functions reachable within a small direct-call hop
// depth from each module export, using a fair per-export visit cap so one large
// initialization export cannot starve other exported entry kernels. Allows large
// multi-MB AOT modules to prioritize user entry kernels ahead of cold library
// loops without raising the SSA byte budget. Runs in O(visited bytes) (< 0.2ms).
func MarkExportHot(m *wasm.Module, infos []FuncRouteInfo) {
	if m == nil || len(infos) == 0 {
		return
	}
	n := len(infos)
	nImp := m.ImportedFuncCount()
	const maxPerExportCap = 2560
	const minPerExportCap = 48
	maxDepth := uint8(12)
	totalCap := 768
	numFuncExports := 0
	for _, exp := range m.Exports {
		if exp.Index.Kind != wasm.ExternFunc {
			continue
		}
		root := int(exp.Index.Index) - nImp
		if root >= 0 && root < n && len(m.Code[root].BodyBytes) >= 24 {
			numFuncExports++
		}
	}
	if numFuncExports == 0 {
		for _, exp := range m.Exports {
			if exp.Index.Kind == wasm.ExternFunc {
				numFuncExports++
			}
		}
	}
	if numFuncExports == 0 {
		return
	}
	if numFuncExports <= 4 {
		maxDepth = 16
		totalCap = 2560
	} else if numFuncExports <= 16 {
		maxDepth = 16
		totalCap = 1024
	}
	perExportCap := totalCap / numFuncExports
	if perExportCap < minPerExportCap {
		perExportCap = minPerExportCap
	} else if perExportCap > maxPerExportCap {
		perExportCap = maxPerExportCap
	}
	perExportRoots := 64 / numFuncExports
	if perExportRoots < 3 {
		perExportRoots = 3
	} else if perExportRoots > 24 {
		perExportRoots = 24
	}
	type qItem struct {
		idx   int
		depth uint8
	}
	var queue [maxPerExportCap]qItem
	totalVisited := 0
	for _, exp := range m.Exports {
		if exp.Index.Kind != wasm.ExternFunc || totalVisited >= totalCap {
			continue
		}
		root := int(exp.Index.Index) - nImp
		if root >= 0 && root < n && !infos[root].has(RouteExportHot) {
			infos[root].Flags |= RouteExportHot | RouteExportRoot
			totalVisited++
		}
	}
	for _, exp := range m.Exports {
		if exp.Index.Kind != wasm.ExternFunc || totalVisited >= totalCap {
			continue
		}
		root := int(exp.Index.Index) - nImp
		if root < 0 || root >= n {
			continue
		}
		queue[0] = qItem{idx: root, depth: 0}
		head, tail := 0, 1
		expRoots := 0
		for head < tail {
			cur := queue[head]
			head++
			if cur.depth >= maxDepth {
				continue
			}
			body := m.Code[cur.idx].BodyBytes
			if len(body) > 32768 {
				continue
			}
			r := wasm.NewReader(body)
			for r.HasNext() {
				op, err := r.Byte()
				if err != nil {
					break
				}
				if op == 0x10 || op == 0x12 || op == 0xd2 { // call / return_call / ref.func
					fidx, err := r.U32()
					if err != nil {
						break
					}
					li := int(fidx) - nImp
					if li >= 0 && li < n && !infos[li].has(RouteExportHot) && tail < perExportCap && totalVisited < totalCap {
						infos[li].Flags |= RouteExportHot
						// Do not burn BFS depth hops across tiny <= 24B wrapper thunks
						// (common in .NET AOT, Go, Rust export shims).
						nextDepth := cur.depth
						if len(body) > 24 {
							nextDepth++
						}
						rootMaxDepth := uint8(3)
						if numFuncExports <= 4 {
							rootMaxDepth = 5
						}
						if nextDepth <= rootMaxDepth && infos[li].has(RouteHasLoop) && expRoots < perExportRoots {
							infos[li].Flags |= RouteExportRoot
							expRoots++
						}
						totalVisited++
						queue[tail] = qItem{idx: li, depth: nextDepth}
						tail++
					}
					continue
				}
				if err := wasm.SkipInstructionImmediate(r, op); err != nil {
					break
				}
			}
		}
	}
}

// NewRouteInfos allocates a FuncRouteInfo slice of length n. For large modules
// (n > 512) it uses a temporary off-heap ScratchArena so the transient routing
// arrays never grow Go's heap or RSS. Callers must Close() the returned arena
// (if non-nil) after PlanModuleTiersWithScratch returns.
func NewRouteInfos(n int) ([]FuncRouteInfo, *coreruntime.ScratchArena) {
	if n <= 0 {
		return nil, nil
	}
	if n > 512 {
		// Reserve enough for infos (12B*n) + scores (1B*n) + order (4B*n) + alignment.
		need := n*20 + 4096
		if a, err := coreruntime.NewScratchArena(need); err == nil && a != nil {
			infoBytes := n * int(unsafe.Sizeof(FuncRouteInfo{}))
			if buf := a.AllocAlignedZeroed(infoBytes, int(unsafe.Alignof(FuncRouteInfo{}))); len(buf) == infoBytes {
				return unsafe.Slice((*FuncRouteInfo)(unsafe.Pointer(&buf[0])), n), a
			}
			_ = a.Close()
		}
	}
	return make([]FuncRouteInfo, n), nil
}

// ModuleTierPlan holds deterministic per-function tier assignments and exact
// function/byte split telemetry for a module.
type ModuleTierPlan struct {
	Tiers          []Tier
	exportHotBits  []uint64
	exportRootBits []uint64
	SmallModule    bool
	TotalCodeBytes int
	T1Funcs        int
	T2Funcs        int
	T3Funcs        int
	T1Bytes        int
	T2Bytes        int
	T3Bytes        int
}

func (p *ModuleTierPlan) IsExportHot(i int) bool {
	if p == nil || i < 0 {
		return false
	}
	w := i >> 6
	return w < len(p.exportHotBits) && p.exportHotBits[w]&(uint64(1)<<uint(i&63)) != 0
}

func (p *ModuleTierPlan) IsExportRoot(i int) bool {
	if p == nil || i < 0 {
		return false
	}
	w := i >> 6
	return w < len(p.exportRootBits) && p.exportRootBits[w]&(uint64(1)<<uint(i&63)) != 0
}

const (
	routerSmallModuleBytes = 64 << 10  // <= 64 KiB total Wasm body bytes -> generous T3 admission
	routerSmallModuleFuncs = 96        // <= 96 local functions -> generous T3 admission
	routerMaxT3BudgetBytes = 192 << 10 // cap full T3 SSA bytes on multi-MB AOT apps
	routerMaxT2BudgetBytes = 128 << 10 // cap fast T2 SSA bytes on multi-MB AOT apps
	routerMinLargeScore    = 22        // minimum inner-loop compute-density score for large modules
)

var logTierStats = os.Getenv("WAGO_TIER_STATS") == "1"

// PlanModuleTiers computes a deterministic O(N) T1/T2/T3 routing plan from
// per-function scan summaries.
//
// Small/medium modules (<= 512 KiB code or <= 128 functions) receive generous
// T3 admission so compute kernels, hot callers, and VM dispatch loops never
// suffer eager-vs-lazy steady-state regressions.
//
// Large multi-MB modules score candidate functions by inner-loop compute
// density (compactness, call sparsity, memory/FP/SIMD intensity) and allocate
// deterministic T3 and T2 byte budgets in O(N) via 64-bucket counting sort,
// routing cold dispatch/error/glue functions directly to T1 Valent Blocks.
func PlanModuleTiers(infos []FuncRouteInfo, forceAll bool) ModuleTierPlan {
	return PlanModuleTiersWithScratch(infos, forceAll, nil)
}

func PlanModuleTiersWithScratch(infos []FuncRouteInfo, forceAll bool, scratch *coreruntime.ScratchArena) ModuleTierPlan {
	n := len(infos)
	plan := ModuleTierPlan{
		Tiers: make([]Tier, n),
	}
	if n == 0 {
		return plan
	}
	totalBytes := 0
	nExportRoots := 0
	for i := range infos {
		totalBytes += int(infos[i].BodyLen)
		if infos[i].has(RouteExportRoot) {
			nExportRoots++
		}
	}
	plan.TotalCodeBytes = totalBytes

	if forceAll {
		plan.SmallModule = true
		for i := range infos {
			bl := int(infos[i].BodyLen)
			if infos[i].has(RouteDisqualified) {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += bl
			} else {
				plan.Tiers[i] = TierT3
				plan.T3Funcs++
				plan.T3Bytes += bl
			}
		}
		if logTierStats {
			plan.logStats()
		}
		return plan
	}

	smallModule := totalBytes <= routerSmallModuleBytes || n <= routerSmallModuleFuncs
	plan.SmallModule = smallModule

	if smallModule {
		for i := range infos {
			in := &infos[i]
			bl := int(in.BodyLen)
			if in.has(RouteDisqualified) {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += bl
				continue
			}
			// In larger small-modules (> 64 KiB, e.g. Rust/C codecs & parsers),
			// keep all compact loop functions, export roots, and loop-called helpers
			// on T3, while routing cold loopless helpers to T1/T2 and huge call-heavy
			// loop functions to fast O(N) T2.
			// In larger small-modules (> 64 KiB, n > 128 where MarkExportHot ran),
			// functions unreachable from exports (cold panic/fmt/drop/vtable glue)
			// go straight to T1 (or lean T2 if nested loop); loopless non-export
			// non-loop-called helpers > 256B go to T1/T2; all export-reachable
			// loops & hot helpers stay at full T3.
			if totalBytes > 8<<10 && n >= 16 && !in.has(RouteHasLoop) && !in.has(RouteExportRoot) && !in.has(RouteCallsSelf) && (!in.has(RouteCalledInLoop) || bl <= 96) {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += bl
				continue
			}
			if bl > 49152 {
				if in.has(RouteHasLoop) && !t2LeanTinyGo {
					plan.Tiers[i] = TierT2
					plan.T2Funcs++
					plan.T2Bytes += bl
				} else {
					plan.Tiers[i] = TierT1
					plan.T1Funcs++
					plan.T1Bytes += bl
				}
				continue
			}
			plan.Tiers[i] = TierT3
			plan.T3Funcs++
			plan.T3Bytes += bl
		}
		if logTierStats {
			plan.logStats()
		}
		return plan
	}

	// Large multi-function module: score functions by inner-loop compute density
	// and assign T3 / T2 byte budgets in deterministic O(N) bucket order.
	// Medium-large modules (512 KiB .. 2 MiB, e.g. Go binaries with runtime
	// glue) get a slightly wider SSA budget so user kernels stay on T3, while
	// multi-MB AOT apps (clang, esbuild, dotnet) remain tightly capped.
	maxT3 := 128 << 10
	maxT2 := 48 << 10
	t3Div := 12
	t2Div := 20
	if totalBytes >= 700<<10 && totalBytes <= 4500<<10 && n >= 2000 {
		// Medium managed-AOT modules (0.7..4.5 MiB with >= 2000 funcs: Go, Haskell, .NET AOT):
		// keep hot compute kernels on T3/T2 while staying bounded on compact C apps
		// like sqlite3 (< 2000 funcs) and multi-MB apps like ruby (>4.5 MiB), esbuild, and clang.
		maxT3 = 512 << 10
		maxT2 = 384 << 10
		t3Div = 3
		t2Div = 5
	} else if totalBytes < 256<<10 {
		// Medium-small modules (64 KiB .. 256 KiB with > 96 funcs, e.g. Rust/C
		// parsers, DSP/FFT, & codecs): give hot compute, automaton, and parser
		// loops generous T3 headroom so trait/indirect-dispatched hot kernels
		// never fall out of T3, and match the 80 KiB fast-T2 loop cap on standard
		// Go so splitting an unrelated helper at n=96->97 does not drop a 48-80 KiB
		// primary loop from T2 to T1.
		maxT3 = 96 << 10
		maxT2 = 48 << 10
		t3Div = 2
		t2Div = 5
		if !t2LeanTinyGo {
			maxT2 = 80 << 10
			t2Div = 2
			if goruntime.GOARCH == "arm64" {
				maxT3 = 128 << 10
				t3Div = 1
			}
		}
	} else if totalBytes < 1024<<10 {
		// Sub-1 MiB modules (256 KiB .. 1024 KiB): keep hot compute loops on T3,
		// lean T2 on remaining loops, and T1 on cold glue.
		if goruntime.GOARCH == "arm64" && !t2LeanTinyGo {
			maxT3 = 192 << 10
			maxT2 = 160 << 10
			t3Div = 4
			t2Div = 4
		} else {
			maxT3 = 112 << 10
			maxT2 = 128 << 10
			t3Div = 8
			t2Div = 6
		}
	} else if totalBytes <= 2500<<10 {
		if nExportRoots > 0 && nExportRoots <= 4 {
			// Single-entry 1..2.5 MiB app/kernel (e.g. WasmGC/Rust/Zig/Go binary):
			// allow a wider T3 budget while keeping multi-export C libraries like
			// sqlite3 (60+ exports) tightly capped.
			if goruntime.GOARCH == "arm64" && !t2LeanTinyGo {
				maxT3 = 384 << 10
				maxT2 = 192 << 10
				t3Div = 3
				t2Div = 6
			} else {
				maxT3 = 256 << 10
				maxT2 = 128 << 10
				t3Div = 4
				t2Div = 8
			}
		} else {
			// Compact C/C++/GC libraries (e.g. sqlite3 ~1.2 MiB, < 2000 funcs): keep T3 focused
			// on the hottest compute loops while keeping compile latency and RSS tight.
			if goruntime.GOARCH == "arm64" && !t2LeanTinyGo {
				maxT3 = 192 << 10
				maxT2 = 112 << 10
				t3Div = 8
				t2Div = 14
			} else {
				maxT3 = 144 << 10
				maxT2 = 80 << 10
				t3Div = 10
				t2Div = 18
			}
		}
	} else if totalBytes > 8<<20 {
		maxT3 = 96 << 10
		maxT2 = 48 << 10
	}
	t3Budget := totalBytes / t3Div
	if t3Budget > maxT3 {
		t3Budget = maxT3
	}
	t2Budget := totalBytes / t2Div
	if t2Budget > maxT2 {
		t2Budget = maxT2
	}

	var bucketCount [128]int
	var scores []int8
	if scratch != nil {
		if sb := scratch.AllocAlignedZeroed(n, 1); len(sb) == n {
			scores = unsafe.Slice((*int8)(unsafe.Pointer(&sb[0])), n)
		}
	}
	if scores == nil {
		scores = make([]int8, n)
	}
	nWords := (n + 63) >> 6
	exportHotBits := make([]uint64, nWords)
	exportRootBits := make([]uint64, nWords)
	nCand := 0
	for i := range infos {
		if infos[i].has(RouteExportHot) {
			exportHotBits[i>>6] |= uint64(1) << uint(i&63)
		}
		if infos[i].has(RouteExportRoot) {
			exportRootBits[i>>6] |= uint64(1) << uint(i&63)
		}
		sc := scoreLargeModuleFunc(&infos[i])
		if totalBytes < 256<<10 && sc < routerMinLargeScore && !infos[i].has(RouteDisqualified) &&
			((infos[i].has(RouteHasLoop) && (infos[i].BodyLen <= 49152 || (!t2LeanTinyGo && infos[i].BodyLen <= 81920))) ||
				(infos[i].has(RouteExportHot|RouteCalledInLoop) && infos[i].BodyLen <= 24576)) {
			sc = routerMinLargeScore
		}
		scores[i] = sc
		if sc >= routerMinLargeScore {
			bucketCount[sc]++
			nCand++
		}
	}
	plan.exportHotBits = exportHotBits
	plan.exportRootBits = exportRootBits

	if nCand > 0 {
		var bucketOff [128]int
		off := 0
		for b := 127; b >= routerMinLargeScore; b-- {
			bucketOff[b] = off
			off += bucketCount[b]
		}
		var order []uint32
		if scratch != nil {
			obBytes := nCand * 4
			if ob := scratch.AllocAligned(obBytes, 4); len(ob) == obBytes {
				order = unsafe.Slice((*uint32)(unsafe.Pointer(&ob[0])), nCand)
			}
		}
		if order == nil {
			order = make([]uint32, nCand)
		}
		for i, sc := range scores {
			if sc >= routerMinLargeScore {
				order[bucketOff[sc]] = uint32(i)
				bucketOff[sc]++
			}
		}

		t3Used := 0
		t2Used := 0
		admit := func(pass int) {
			for _, idx32 := range order {
				idx := int(idx32)
				if plan.Tiers[idx] != TierT1 {
					continue
				}
				in := &infos[idx]
				sc := scores[idx]
				switch pass {
				case 0:
					if !in.has(RouteExportRoot) {
						continue
					}
				case 1:
					// Export-reachable nested loops dominate execution time even when
					// they contain cold panic/bounds/GC calls; prioritize them ahead
					// of single-loop helpers.
					if !in.has(RouteExportHot) || !in.has(RouteNestedLoop) {
						continue
					}
				case 2:
					// Compute-dense, call-sparse export-reachable single loops.
					if !in.has(RouteExportHot) || sc < 54 {
						continue
					}
				case 3:
					// High-density nested compute loops, pure call-free compute loops,
					// or call-sparse FP/SIMD compute loops reachable via indirect /
					// vtable / delegate / closure dispatch (e.g. .NET AOT, Haskell,
					// Go, Rust) run ahead of low-score single-loop export glue.
					if !((in.has(RouteNestedLoop) && sc >= 54) ||
						(!in.has(RouteHasCall|RouteHasNonDirectCall) && in.has(RouteHasLoop) && sc >= 56) ||
						(in.has(RouteHasLoop) && in.has(RouteHasSIMD|RouteHasFloat) && !in.has(RouteHasNonDirectCall) && int(in.CallSites)*128 < int(in.BodyLen) && sc >= 54)) {
						continue
					}
				case 4:
					if !in.has(RouteExportHot) {
						continue
					}
				default:
					if in.has(RouteExportHot) {
						continue
					}
				}
				bl := int(in.BodyLen)
				// Very large functions belong at most in T2 Fast (or T1 if >24 KiB).
				t3Eligible := pass <= 3 && ((in.has(RouteExportHot) && bl <= 24576) ||
					(in.has(RouteNestedLoop) && bl <= 24576 && sc >= 48) ||
					(bl <= 14336 && sc >= 36 && (!in.has(RouteHasCall) || bl <= 4096 || int(in.CallSites)*64 < bl)))
				if pass == 4 && in.has(RouteHasLoop) && bl <= 16384 {
					t3Eligible = true
				}
				if pass == 5 && in.has(RouteHasLoop) && ((bl <= 16384 && sc >= 46) || (totalBytes < 256<<10 && bl <= 49152 && sc >= 22)) {
					t3Eligible = true
				}
				t3Limit := t3Budget
				if in.has(RouteExportHot) && totalBytes <= 1024<<10 {
					floor := 96 << 10
					if t3Limit < floor {
						t3Limit = floor
					}
				}
				if t3Eligible && t3Used+bl <= t3Limit {
					plan.Tiers[idx] = TierT3
					t3Used += bl
				} else if (pass <= 4 || totalBytes < 256<<10 || in.has(RouteHasLoop)) && t2Used+bl <= t2Budget && (bl <= 12288 || (in.has(RouteNestedLoop) && bl <= 24576) || (goruntime.GOARCH == "arm64" && !t2LeanTinyGo && in.has(RouteHasLoop) && bl <= 24576) || (totalBytes < 256<<10 && (bl <= 49152 || (!t2LeanTinyGo && in.has(RouteHasLoop) && bl <= 81920)))) {
					plan.Tiers[idx] = TierT2
					t2Used += bl
				}
				// Else remains TierT1.
			}
		}
		admit(0)
		admit(1)
		admit(2)
		admit(3)
		admit(4)
		admit(5)
	}

	for i := range infos {
		bl := int(infos[i].BodyLen)
		switch plan.Tiers[i] {
		case TierT3:
			plan.T3Funcs++
			plan.T3Bytes += bl
		case TierT2:
			plan.T2Funcs++
			plan.T2Bytes += bl
		default:
			plan.T1Funcs++
			plan.T1Bytes += bl
		}
	}
	if logTierStats {
		plan.logStats()
	}
	return plan
}

func scoreLargeModuleFunc(in *FuncRouteInfo) int8 {
	bl := int(in.BodyLen)
	if in.has(RouteDisqualified) || bl > 32768 {
		return 0
	}
	if !in.has(RouteHasLoop) {
		if in.has(RouteCallsImport) && !in.has(RouteExportHot) {
			return 0
		}
		// Acyclic helpers in large modules: only promote hot loop callees,
		// export-hot entry kernels, or recursive kernels with enough body to
		// benefit from SSA regalloc.
		if !(in.has(RouteCalledInLoop|RouteCallsSelf|RouteExportHot) || (in.has(RouteHostAdapter) && bl >= 512)) {
			return 0
		}
		maxAcyclic := 4096
		if !t2LeanTinyGo && in.has(RouteCalledInLoop) {
			maxAcyclic = 16384
		}
		if bl < 24 || bl > maxAcyclic {
			return 0
		}
		sc := 20
		if in.has(RouteExportHot) {
			sc += 20
		}
		if in.has(RouteCalledInLoop) {
			sc += 10
		}
		if in.has(RouteCallsSelf) {
			sc += 8
		}
		if !in.has(RouteHasCall | RouteHasNonDirectCall) {
			sc += 8
		} else if int(in.CallSites)*24 >= bl {
			sc -= 16
		}
		if in.has(RouteHasSIMD | RouteHasFloat) {
			sc += 6
		}
		if sc < 0 {
			return 0
		}
		if sc > 63 {
			return 63
		}
		return int8(sc)
	}

	// Loop-containing function: prioritize nested, compute-dense, call-sparse
	// loops using a 0..127 score range so high-value compute kernels never
	// saturate into the same bucket as runtime/dispatch glue.
	sc := 24
	callHeavy := int(in.CallSites)*20 >= bl
	if !in.has(RouteHasCall | RouteHasNonDirectCall) {
		sc += 26
	} else if !in.has(RouteHasNonDirectCall) && int(in.CallSites)*256 < bl {
		sc += 24
	} else if int(in.CallSites)*64 < bl || (in.has(RouteNestedLoop) && int(in.CallSites)*48 < bl) {
		sc += 12
	} else if callHeavy {
		// Call-heavy dispatcher / error-handling loop (e.g. Go/LLVM/.NET runtime glue).
		sc -= 20
	}
	if in.has(RouteExportHot) {
		if !callHeavy {
			sc += 14
		} else if bl <= 8192 {
			sc += 8
		}
	}
	if in.has(RouteHasLoopMem) {
		sc += 6
	}
	if in.has(RouteNestedLoop) && !callHeavy {
		sc += 24
	}
	if in.has(RouteHasSIMD | RouteHasFloat) {
		sc += 10
	}
	if in.has(RouteCalledInLoop | RouteCallsSelf) {
		sc += 6
	}
	if bl >= 64 && bl <= 2048 {
		sc += 4
	}
	if int(in.ImmFreeOps)*4 >= bl {
		sc += 4
	}
	if bl > 4096 && !in.has(RouteExportHot) && !(in.has(RouteNestedLoop) && !in.has(RouteHasNonDirectCall) && int(in.CallSites)*48 < bl) && (in.has(RouteHasNonDirectCall) || int(in.CallSites)*128 >= bl) {
		sc -= 8
	}
	if bl > 8192 && !in.has(RouteExportHot) && !in.has(RouteNestedLoop) {
		sc -= 10
	}
	if in.has(RouteHasNonDirectCall) && bl > 2048 {
		sc -= 8
	}
	if sc < 0 {
		return 0
	}
	if sc > 127 {
		return 127
	}
	return int8(sc)
}

func (p *ModuleTierPlan) logStats() {
	tot := p.TotalCodeBytes
	if tot == 0 {
		tot = 1
	}
	fmt.Fprintf(os.Stderr,
		"TIER_SPLIT small=%v funcs=%d(T1=%d T2=%d T3=%d) bytes=%d(T1=%.1f%% T2=%.1f%% T3=%.1f%%)\n",
		p.SmallModule, len(p.Tiers), p.T1Funcs, p.T2Funcs, p.T3Funcs, p.TotalCodeBytes,
		100*float64(p.T1Bytes)/float64(tot),
		100*float64(p.T2Bytes)/float64(tot),
		100*float64(p.T3Bytes)/float64(tot),
	)
}
