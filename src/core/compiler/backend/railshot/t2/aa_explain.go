// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"fmt"
	"math/bits"
	goruntime "runtime"
	"strings"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// FuncExplain holds structured compiler telemetry for a single local Wasm
// function, produced on demand by ExplainModule with zero cost on normal
// compilation paths.
type FuncExplain struct {
	LocalIndex        int      `json:"local_index"`
	FuncIndex         int      `json:"func_index"`
	Name              string   `json:"name,omitempty"`
	BodyBytes         int      `json:"body_bytes"`
	Locals            int      `json:"locals"`
	CallSites         int      `json:"call_sites"`
	Score             int      `json:"score"`
	Flags             []string `json:"flags,omitempty"`
	SelectedTier      string   `json:"selected_tier"`
	T3Decision        string   `json:"t3_decision"`
	T2Decision        string   `json:"t2_decision"`
	T1Decision        string   `json:"t1_decision"`
	SSAAnalyzed       bool     `json:"ssa_analyzed,omitempty"`
	SSAFallback       string   `json:"ssa_fallback,omitempty"`
	SSABlocks         int      `json:"ssa_blocks,omitempty"`
	SSANodes          int      `json:"ssa_nodes,omitempty"`
	SSAPhis           int      `json:"ssa_phis,omitempty"`
	SpillsGP          int      `json:"spills_gp,omitempty"`
	SpillsFP          int      `json:"spills_fp,omitempty"`
	MemOps            int      `json:"mem_ops,omitempty"`
	MemHostBaseFolded int      `json:"mem_host_base_folded,omitempty"`
	UsedCalleeSavedGP int      `json:"used_callee_saved_gp,omitempty"`
	UsedCalleeSavedFP int      `json:"used_callee_saved_fp,omitempty"`
}

// ModuleExplain summarizes Railshot tier routing and optional SSA/regalloc
// diagnostics across a WebAssembly module.
type ModuleExplain struct {
	Arch           string        `json:"arch"`
	ReplayOnly     bool          `json:"replay_only"`
	SmallModule    bool          `json:"small_module"`
	TotalFuncs     int           `json:"total_funcs"`
	TotalCodeBytes int           `json:"total_code_bytes"`
	T3Funcs        int           `json:"t3_funcs"`
	T2Funcs        int           `json:"t2_funcs"`
	T1Funcs        int           `json:"t1_funcs"`
	T3Bytes        int           `json:"t3_bytes"`
	T2Bytes        int           `json:"t2_bytes"`
	T1Bytes        int           `json:"t1_bytes"`
	Functions      []FuncExplain `json:"functions"`
}

// ExplainOptions configures ExplainModule.
type ExplainOptions struct {
	Arch       Arch           // Target architecture (defaults to host arch)
	ReplayOnly bool           // Only replay tier-routing decisions; skip SSA build/opt/regalloc
	FilterFunc string         // Optional export/name or numeric index filter (empty = all)
	FuncNames  map[int]string // Optional debug function names (global func index -> name)
}

// ExplainModule inspects a decoded Wasm module and returns structured
// tier-routing decisions (and, unless ReplayOnly is set, SSA/regalloc telemetry
// for each matched T2/T3 function).
func ExplainModule(m *wasm.Module, opts ExplainOptions) (*ModuleExplain, error) {
	if m == nil {
		return nil, fmt.Errorf("t2: explain nil module")
	}
	arch := opts.Arch
	if arch == 0 {
		switch goruntime.GOARCH {
		case "amd64":
			arch = ArchAMD64
		case "riscv64":
			arch = ArchRISCV64
		default:
			arch = ArchARM64
		}
	}
	var tgt *Target
	switch arch {
	case ArchAMD64:
		tgt = &TargetAMD64
	case ArchRISCV64:
		tgt = &TargetRISCV64
	default:
		tgt = &TargetARM64
	}

	n := len(m.Code)
	nImp := m.ImportedFuncCount()
	names := collectModuleFuncNames(m, opts.FuncNames)
	infos := scanModuleRouteInfos(m)
	if n > 96 {
		MarkExportHot(m, infos)
	}
	plan := PlanModuleTiers(infos, false)

	out := &ModuleExplain{
		Arch:           arch.String(),
		ReplayOnly:     opts.ReplayOnly,
		SmallModule:    plan.SmallModule,
		TotalFuncs:     n,
		TotalCodeBytes: plan.TotalCodeBytes,
		T3Funcs:        plan.T3Funcs,
		T2Funcs:        plan.T2Funcs,
		T1Funcs:        plan.T1Funcs,
		T3Bytes:        plan.T3Bytes,
		T2Bytes:        plan.T2Bytes,
		T1Bytes:        plan.T1Bytes,
		Functions:      make([]FuncExplain, 0, n),
	}

	filter := strings.TrimSpace(opts.FilterFunc)
	for i := 0; i < n; i++ {
		globalIdx := nImp + i
		name := names[globalIdx]
		if filter != "" && !matchesFuncFilter(filter, i, globalIdx, name) {
			continue
		}
		in := &infos[i]
		tier := plan.Tiers[i]
		t3Dec, t2Dec, t1Dec := explainTierReasons(in, tier, plan.SmallModule, plan.TotalCodeBytes)
		fe := FuncExplain{
			LocalIndex:   i,
			FuncIndex:    globalIdx,
			Name:         name,
			BodyBytes:    int(in.BodyLen),
			Locals:       int(in.NLocals),
			CallSites:    int(in.CallSites),
			Score:        int(scoreLargeModuleFunc(in)),
			Flags:        formatRouteFlags(in.Flags),
			SelectedTier: tier.String(),
			T3Decision:   t3Dec,
			T2Decision:   t2Dec,
			T1Decision:   t1Dec,
		}
		if !opts.ReplayOnly && (tier == TierT2 || tier == TierT3) {
			populateSSAExplain(&fe, m, i, tgt, tier == TierT2, plan.SmallModule)
		}
		out.Functions = append(out.Functions, fe)
	}
	return out, nil
}

func populateSSAExplain(fe *FuncExplain, m *wasm.Module, localIdx int, tgt *Target, fastTier, smallMod bool) {
	ft, ok := m.LocalFuncType(localIdx)
	if !ok {
		fe.SSAFallback = "missing function type"
		return
	}
	var localTypes []MachineType
	for _, pt := range ft.Params {
		localTypes = append(localTypes, MachineTypeOf(pt))
	}
	for _, lr := range m.Code[localIdx].Locals.Runs {
		mt := MachineTypeOf(lr.Type)
		for c := uint32(0); c < lr.Count; c++ {
			localTypes = append(localTypes, mt)
		}
	}
	body := m.Code[localIdx].BodyBytes
	f, err := Build(&BuildConfig{
		Target:        tgt,
		Module:        m,
		FuncIdx:       localIdx,
		FuncType:      ft,
		LocalTypes:    localTypes,
		Body:          body,
		AllowInline:   !fastTier,
		FastTier:      fastTier,
		RegABIEnabled: true,
		InHotCaller:   true,
	})
	if err != nil {
		fe.SSAFallback = err.Error()
		return
	}
	cfg := &OptimizeConfig{
		Module:        m,
		FuncIdx:       localIdx,
		BodyLen:       len(body),
		GuardMode:     true,
		FastTier:      fastTier,
		SmallModule:   smallMod,
		AllowFullSIMD: true,
	}
	switch tgt.Arch {
	case ArchAMD64:
		cfg.CalleeSavedGP = RegMask(1<<12 | 1<<13 | 1<<14 | 1<<15)
		cfg.CalleeSavedABI = true
	case ArchARM64:
		cfg.CalleeSavedGP = RegMask(1<<19 | 1<<20 | 1<<21 | 1<<22 | 1<<23 | 1<<24 | 1<<25 | 1<<26)
		cfg.CalleeSavedABI = true
	}
	if err := f.Optimize(cfg); err != nil {
		fe.SSAFallback = err.Error()
		return
	}
	fe.SSAAnalyzed = true
	fe.SSABlocks = len(f.RPO)
	liveNodes := 0
	memOps := 0
	hostFolded := 0
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			liveNodes++
			if nd.Op == OpLoad || nd.Op == OpStore {
				memOps++
				if nd.Sub&(MemHostBaseFlag|MemConstBaseFlag) != 0 {
					hostFolded++
				}
			}
		}
	}
	fe.SSANodes = liveNodes
	fe.SSAPhis = len(f.Phis)
	fe.SpillsGP = int(f.NumSpillGP)
	fe.SpillsFP = int(f.NumSpillFP)
	fe.MemOps = memOps
	fe.MemHostBaseFolded = hostFolded
	fe.UsedCalleeSavedGP = bits.OnesCount32(uint32(f.UsedCSGP))
	fe.UsedCalleeSavedFP = bits.OnesCount32(uint32(f.UsedCSFP))
}

func scanModuleRouteInfos(m *wasm.Module) []FuncRouteInfo {
	n := len(m.Code)
	nImp := m.ImportedFuncCount()
	infos := make([]FuncRouteInfo, n)
	calledInLoop := make([]bool, n)

	for i := 0; i < n; i++ {
		body := m.Code[i].BodyBytes
		bl := len(body)
		nLocals := 0
		if ft, ok := m.LocalFuncType(i); ok {
			nLocals += len(ft.Params)
		}
		for _, lr := range m.Code[i].Locals.Runs {
			nLocals += int(lr.Count)
		}
		var rf FuncRouteFlags
		if bl > 81920 || nLocals > MaxLocals {
			rf |= RouteDisqualified
		}
		r := wasm.NewReader(body)
		loopDepth := 0
		maxLoopDepth := 0
		immFree := 0
		callSites := 0
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				break
			}
			switch op {
			case 0x02, 0x04: // block, if
				rf |= RouteHasControlFlow
			case 0x03: // loop
				rf |= RouteHasLoop | RouteHasControlFlow
				loopDepth++
				if loopDepth > maxLoopDepth {
					maxLoopDepth = loopDepth
				}
			case 0x0b: // end
				if loopDepth > 0 {
					loopDepth--
				}
			case 0x06, 0x07, 0x08, 0x09, 0x18, 0x19, 0x1f: // EH ops
				rf |= RouteDisqualified
			case 0x10, 0x12: // call, return_call
				rf |= RouteHasCall
				callSites++
				fidx, err := r.U32()
				if err != nil {
					break
				}
				li := int(fidx) - nImp
				if li < 0 {
					rf |= RouteCallsImport
				} else if li == i {
					rf |= RouteCallsSelf
				} else if li < n && loopDepth > 0 {
					calledInLoop[li] = true
				}
				continue
			case 0x11, 0x14, 0x15: // call_indirect, call_ref, return_call_ref
				rf |= RouteHasCall | RouteHasNonDirectCall
				callSites++
			case 0xfd:
				rf |= RouteHasSIMD
			default:
				if op >= 0x28 && op <= 0x3e && loopDepth > 0 {
					rf |= RouteHasLoopMem
				}
				if op == 0x43 || op == 0x44 || (op >= 0x8b && op <= 0xa6) {
					rf |= RouteHasFloat
				}
				if op >= 0x45 && op <= 0xc4 {
					immFree++
				}
			}
			if err := wasm.SkipInstructionImmediate(r, op); err != nil {
				break
			}
		}
		if maxLoopDepth >= 2 {
			rf |= RouteNestedLoop
		}
		infos[i] = FuncRouteInfo{
			BodyLen:    uint32(bl),
			NLocals:    ClampU16(nLocals),
			ImmFreeOps: ClampU16(immFree),
			CallSites:  ClampU16(callSites),
			Flags:      rf,
		}
	}
	for i := 0; i < n; i++ {
		if calledInLoop[i] {
			infos[i].Flags |= RouteCalledInLoop
		}
	}
	return infos
}

func explainTierReasons(in *FuncRouteInfo, tier Tier, smallMod bool, totalBytes int) (t3, t2, t1 string) {
	if in.has(RouteDisqualified) {
		return "rejected · disqualified (EH / body > 80 KiB / locals > 1024)",
			"rejected · disqualified",
			"selected"
	}
	bl := int(in.BodyLen)
	switch tier {
	case TierT3:
		return "selected", "skipped · T3 selected", "skipped · T3 selected"
	case TierT2:
		if bl > 49152 {
			return "rejected · body > 48 KiB T3 limit", "selected · fast linear-time SSA", "skipped · T2 selected"
		}
		if !smallMod && bl > 24576 {
			return "rejected · body > 24 KiB large-module T3 limit", "selected", "skipped · T2 selected"
		}
		return "rejected · T3 budget or eligibility threshold", "selected", "skipped · T2 selected"
	default:
		if smallMod && !in.has(RouteHasLoop) && !in.has(RouteExportRoot) && !in.has(RouteCallsSelf) {
			return "rejected · cold loopless helper", "rejected · cold loopless helper", "selected"
		}
		if bl > 49152 && !in.has(RouteHasLoop) {
			return "rejected · body > 48 KiB", "rejected · loopless > 48 KiB", "selected"
		}
		if totalBytes >= 256<<10 && scoreLargeModuleFunc(in) < routerMinLargeScore {
			return fmt.Sprintf("rejected · score %d < %d", scoreLargeModuleFunc(in), routerMinLargeScore),
				fmt.Sprintf("rejected · score %d < %d", scoreLargeModuleFunc(in), routerMinLargeScore),
				"selected"
		}
		return "rejected · T3 budget exhausted", "rejected · T2 budget or size limit", "selected"
	}
}

func formatRouteFlags(rf FuncRouteFlags) []string {
	var out []string
	check := func(f FuncRouteFlags, name string) {
		if rf&f != 0 {
			out = append(out, name)
		}
	}
	check(RouteExportRoot, "export-root")
	check(RouteExportHot, "export-hot")
	check(RouteHasLoop, "loop")
	check(RouteNestedLoop, "nested-loop")
	check(RouteHasLoopMem, "loop-mem")
	check(RouteHasCall, "call")
	check(RouteHasNonDirectCall, "indirect-call")
	check(RouteCallsImport, "calls-import")
	check(RouteCallsSelf, "recursive")
	check(RouteCalledInLoop, "called-in-loop")
	check(RouteHasSIMD, "simd")
	check(RouteHasFloat, "float")
	check(RouteDisqualified, "disqualified")
	return out
}

func collectModuleFuncNames(m *wasm.Module, extra map[int]string) map[int]string {
	names := make(map[int]string, len(extra)+len(m.Exports))
	for idx, name := range extra {
		if name != "" {
			names[idx] = name
		}
	}
	for _, exp := range m.Exports {
		if exp.Index.Kind == wasm.ExternFunc && exp.Name != "" {
			names[int(exp.Index.Index)] = exp.Name
		}
	}
	return names
}

func matchesFuncFilter(filter string, localIdx, globalIdx int, name string) bool {
	if name == filter {
		return true
	}
	if fmt.Sprintf("%d", localIdx) == filter || fmt.Sprintf("%d", globalIdx) == filter {
		return true
	}
	if name != "" && strings.Contains(name, filter) {
		return true
	}
	return false
}
