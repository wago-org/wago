// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"fmt"
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

const (
	rvMemBaseReg = enc.X26
	rvMemSizeReg = enc.X27
	rvFPScratch0 = enc.F30
	rvFPScratch1 = enc.F31
)

var (
	t2RV64Enabled = os.Getenv("WAGO_RV64_T2") != "0"
	t2RVVEnabled  = os.Getenv("WAGO_RV64_RVV") == "1"
	t2RV64Zba     = os.Getenv("WAGO_RV64_ZBA") == "1"
	t2RV64Zbb     = os.Getenv("WAGO_RV64_ZBB") == "1"
)

type t2RV64Patch struct {
	site   int
	target uint16
}

type t2RV64Emitter struct {
	target
	ir              *t2.Func
	m               *wasm.Module
	ft              *wasm.CompType
	elideBounds     bool
	rvv             bool
	zba             bool
	zbb             bool
	usesMem         bool
	nParams         int
	spillBaseOff    int32 // SP offset of spill slot 0
	fpSpillBaseOff  int32 // SP offset of FP spill slot 0
	gapBaseOff      int32 // SP offset of gap slot 0
	csBaseOff       int32 // SP offset of saved callee-saved registers
	savedCSGP       []enc.Reg
	savedCSFP       []enc.FReg
	blockPos        []int
	patches         []t2RV64Patch
	traps           []integerTrap
	retSites        []int
	rvvLoopsEmitted int
}

// t2RV64SupportsFunc returns true iff every live IR node and terminator in f
// is supported by the thin RV64GC (+ RVV 1.0) T2/T3 emitter. Any unsupported
// op cleanly falls back to the L1 riscv64 backend.
func t2RV64SupportsFunc(f *t2.Func) bool {
	if f == nil || len(f.RPO) == 0 || f.HasAnyCall {
		return false
	}
	if f.ResultType == t2.MtV128 {
		return false
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		switch b.Term {
		case t2.TermJump, t2.TermBranch, t2.TermBrTable, t2.TermReturn, t2.TermTrap:
			if b.TermOvf {
				return false
			}
		default:
			return false
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Typ == t2.MtV128 || nd.IsGCRef {
				return false
			}
			switch nd.Op {
			case t2.OpNop, t2.OpParam, t2.OpPhi, t2.OpCopy,
				t2.OpHostBase, t2.OpHostConstBase,
				t2.OpSpillGap, t2.OpReloadGap,
				t2.OpConstI32, t2.OpConstI64, t2.OpConstF32, t2.OpConstF64,
				t2.OpI32Eqz, t2.OpI64Eqz,
				t2.OpI32Clz, t2.OpI32Ctz, t2.OpI32Popcnt,
				t2.OpI64Clz, t2.OpI64Ctz, t2.OpI64Popcnt,
				t2.OpI32Add, t2.OpI32Sub, t2.OpI32Mul,
				t2.OpI32DivS, t2.OpI32DivU, t2.OpI32RemS, t2.OpI32RemU,
				t2.OpI32And, t2.OpI32Or, t2.OpI32Xor,
				t2.OpI32Shl, t2.OpI32ShrS, t2.OpI32ShrU, t2.OpI32Rotl, t2.OpI32Rotr,
				t2.OpI64Add, t2.OpI64Sub, t2.OpI64Mul,
				t2.OpI64DivS, t2.OpI64DivU, t2.OpI64RemS, t2.OpI64RemU,
				t2.OpI64And, t2.OpI64Or, t2.OpI64Xor,
				t2.OpI64Shl, t2.OpI64ShrS, t2.OpI64ShrU, t2.OpI64Rotl, t2.OpI64Rotr,
				t2.OpI32Eq, t2.OpI32Ne, t2.OpI32LtS, t2.OpI32LtU, t2.OpI32GtS, t2.OpI32GtU, t2.OpI32LeS, t2.OpI32LeU, t2.OpI32GeS, t2.OpI32GeU,
				t2.OpI64Eq, t2.OpI64Ne, t2.OpI64LtS, t2.OpI64LtU, t2.OpI64GtS, t2.OpI64GtU, t2.OpI64LeS, t2.OpI64LeU, t2.OpI64GeS, t2.OpI64GeU,
				t2.OpF32Abs, t2.OpF32Neg, t2.OpF32Sqrt,
				t2.OpF64Abs, t2.OpF64Neg, t2.OpF64Sqrt,
				t2.OpF32Add, t2.OpF32Sub, t2.OpF32Mul, t2.OpF32Div, t2.OpF32Copysign, t2.OpF32Min, t2.OpF32Max,
				t2.OpF64Add, t2.OpF64Sub, t2.OpF64Mul, t2.OpF64Div, t2.OpF64Copysign, t2.OpF64Min, t2.OpF64Max,
				t2.OpI32Bswap, t2.OpI64Bswap, t2.OpMemSize,
				t2.OpF32Eq, t2.OpF32Ne, t2.OpF32Lt, t2.OpF32Gt, t2.OpF32Le, t2.OpF32Ge,
				t2.OpF64Eq, t2.OpF64Ne, t2.OpF64Lt, t2.OpF64Gt, t2.OpF64Le, t2.OpF64Ge,
				t2.OpI32WrapI64, t2.OpI64ExtendI32S, t2.OpI64ExtendI32U,
				t2.OpI32Extend8S, t2.OpI32Extend16S, t2.OpI64Extend8S, t2.OpI64Extend16S, t2.OpI64Extend32S,
				t2.OpF32ConvertI32S, t2.OpF32ConvertI32U, t2.OpF32ConvertI64S, t2.OpF32ConvertI64U, t2.OpF32DemoteF64,
				t2.OpF64ConvertI32S, t2.OpF64ConvertI32U, t2.OpF64ConvertI64S, t2.OpF64ConvertI64U, t2.OpF64PromoteF32,
				t2.OpI32ReinterpretF32, t2.OpI64ReinterpretF64, t2.OpF32ReinterpretI32, t2.OpF64ReinterpretI64,
				t2.OpSelect:
			case t2.OpLoad, t2.OpStore:
				if nd.MemScale() > 3 {
					return false
				}
				mk := nd.MemKind()
				if mk > t2.MemI32U {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// tryCompileT2RV64 attempts to compile a Wasm function through the shared
// railshot/t2 SSA core targeting TargetRISCV64 (+ optional RVV 1.0 VecPlan).
// Returns ok=false for ineligible functions so the caller seamlessly falls back
// to L1 lowering.
func tryCompileT2RV64(
	m *wasm.Module,
	funcIdx int,
	fn *wasm.Func,
	ft *wasm.CompType,
	mode emissionMode,
	fastTier bool,
	rvv bool,
) ([]byte, FunctionInfo, bool, error) {
	if !t2RV64Enabled || m == nil || fn == nil || ft == nil {
		return nil, FunctionInfo{}, false, nil
	}
	if mode.interruptible || mode.exceptionModule != nil || mode.gcRootedScalar ||
		mode.referenceCalls || mode.customInstructions != nil || mode.localTailCalls ||
		mode.threadedMemory || mode.referenceFunctions || mode.foreignTableCalls ||
		profileEnabled || len(ft.Results) > 1 {
		return nil, FunctionInfo{}, false, nil
	}
	if len(m.Memories) > 0 && (m.Memories[0].Limits.Addr64 || m.Memories[0].Shared) {
		return nil, FunctionInfo{}, false, nil
	}
	localTypes := make([]t2.MachineType, 0, len(ft.Params)+16)
	widths := make([]bool, 0, len(ft.Params)+16)
	for _, p := range ft.Params {
		if p == wasm.V128 || p.Kind() == wasm.ValRef {
			return nil, FunctionInfo{}, false, nil
		}
		localTypes = append(localTypes, t2.MachineTypeOf(p))
		widths = append(widths, scalarWide(p))
	}
	for _, run := range fn.Locals.Runs {
		if run.Type == wasm.V128 || run.Type.Kind() == wasm.ValRef {
			return nil, FunctionInfo{}, false, nil
		}
		for i := uint32(0); i < run.Count; i++ {
			localTypes = append(localTypes, t2.MachineTypeOf(run.Type))
			widths = append(widths, scalarWide(run.Type))
		}
	}
	if len(localTypes) > t2.MaxLocals {
		return nil, FunctionInfo{}, false, nil
	}

	ir, err := t2.Build(&t2.BuildConfig{
		Target:     &t2.TargetRISCV64,
		Module:     m,
		FuncIdx:    funcIdx,
		FuncType:   ft,
		LocalTypes: localTypes,
		Body:       fn.BodyBytes,
	})
	if err != nil {
		return nil, FunctionInfo{}, false, nil
	}
	defer t2.ReleaseFunc(ir)

	if !t2RV64SupportsFunc(ir) {
		return nil, FunctionInfo{}, false, nil
	}
	if err := ir.Optimize(&t2.OptimizeConfig{
		Module:      m,
		FuncIdx:     funcIdx,
		BodyLen:     len(fn.BodyBytes),
		GuardMode:   mode.elideBounds,
		FastTier:    fastTier,
		SmallModule: true,
	}); err != nil {
		return nil, FunctionInfo{}, false, nil
	}
	if !t2RV64SupportsFunc(ir) {
		return nil, FunctionInfo{}, false, nil
	}

	code, info, err := emitT2RV64Function(m, ft, ir, widths, mode, rvv)
	if err != nil {
		return nil, FunctionInfo{}, false, err
	}
	return code, info, true, nil
}

func emitT2RV64Function(
	m *wasm.Module,
	ft *wasm.CompType,
	ir *t2.Func,
	paramWidths []bool,
	mode emissionMode,
	rvv bool,
) ([]byte, FunctionInfo, error) {
	nParams := len(ft.Params)
	usesMem := ir.OpFlags&t2.FlagMem != 0 && len(m.Memories) > 0

	var savedCSGP []enc.Reg
	for _, r := range t2.TargetRISCV64.Regs.GPCalleeOrder {
		if ir.UsedCSGP.Has(r) {
			savedCSGP = append(savedCSGP, enc.Reg(r))
		}
	}
	if usesMem {
		savedCSGP = append(savedCSGP, rvMemBaseReg, rvMemSizeReg)
	}
	var savedCSFP []enc.FReg
	for _, r := range t2.TargetRISCV64.Regs.FPCalleeOrder {
		if ir.UsedCSFP.Has(r) {
			savedCSFP = append(savedCSFP, enc.FReg(r))
		}
	}

	totalSpillSlots := ir.NumSpillGP + ir.NumSpillFP + ir.NumGapSlots + len(savedCSGP) + len(savedCSFP)
	e := t2RV64Emitter{
		target: target{
			nlocals: nParams,
			header:  callFrameHeader,
			mode:    mode,
		},
		ir:             ir,
		m:              m,
		ft:             ft,
		elideBounds:    mode.elideBounds,
		rvv:            rvv,
		zba:            t2RV64Zba,
		zbb:            t2RV64Zbb,
		usesMem:        usesMem,
		nParams:        nParams,
		spillBaseOff:   int32(callFrameHeader + 8*nParams),
		fpSpillBaseOff: int32(callFrameHeader + 8*(nParams+ir.NumSpillGP)),
		gapBaseOff:     int32(callFrameHeader + 8*(nParams+ir.NumSpillGP+ir.NumSpillFP)),
		csBaseOff:      int32(callFrameHeader + 8*(nParams+ir.NumSpillGP+ir.NumSpillFP+ir.NumGapSlots)),
		savedCSGP:      savedCSGP,
		savedCSFP:      savedCSFP,
		blockPos:       make([]int, len(ir.Blocks)),
	}
	for i := range e.blockPos {
		e.blockPos[i] = -1
	}

	// Prologue: save callee-saved GP/FP regs and load linear memory base/size once.
	for i, r := range savedCSGP {
		e.Store(e.csBaseOff+int32(i*8), uint8(r), true)
	}
	fpSaveBase := e.csBaseOff + int32(len(savedCSGP)*8)
	for i, fr := range savedCSFP {
		base, off := e.addressAt(enc.SP, fpSaveBase+int32(i*8), enc.Scratch1)
		e.a.Fsd(fr, base, off)
	}
	if usesMem {
		if mode.production {
			e.a.Addi(rvMemBaseReg, enc.X25, 0)
			e.a.Ld(rvMemSizeReg, enc.X25, -abi.ActualLinMemByteSize64Offset)
		} else {
			e.a.Ld(enc.Scratch0, enc.X24, 0)
			e.a.Ld(rvMemBaseReg, enc.Scratch0, 0)
			e.a.Ld(rvMemSizeReg, enc.Scratch0, 8)
		}
	}

	// Emit blocks in RPO order.
	for rpoIdx, bid := range ir.RPO {
		e.blockPos[bid] = e.a.Len()
		b := &ir.Blocks[bid]

		// Optional RVV 1.0 VecPlan fast path before scalar loop body.
		if e.rvv && b.HasVecPlan && usesMem {
			if vp := ir.VecPlanFor(bid); vp != nil {
				switch vp.Kind {
				case t2.VecCopy:
					e.emitRVVCopyLoop(bid, vp.Copy)
				case t2.VecFill:
					e.emitRVVFillLoop(bid, vp.Fill)
				}
			}
		}

		for _, nid := range b.Nodes {
			nd := &ir.Nodes[nid]
			if nd.Dead || nd.Remat || nd.Op == t2.OpNop || nd.Op == t2.OpPhi {
				continue
			}
			e.emitNode(nid, nd)
			if e.err != nil {
				return nil, FunctionInfo{}, e.err
			}
		}

		nextBid := t2.NoBlock
		if rpoIdx+1 < len(ir.RPO) {
			nextBid = ir.RPO[rpoIdx+1]
		}
		e.emitTerm(bid, b, nextBid)
		if e.err != nil {
			return nil, FunctionInfo{}, e.err
		}
	}

	// Patch inter-block jumps/branches.
	for _, p := range e.patches {
		tgt := e.blockPos[p.target]
		if tgt < 0 {
			return nil, FunctionInfo{}, fmt.Errorf("rv64/t2: unresolved block %d", p.target)
		}
		if err := e.a.PatchLong(p.site, int64(tgt)); err != nil {
			return nil, FunctionInfo{}, err
		}
	}

	// Emit trap stubs (restore callee-saved regs before unwinding).
	var exits []int
	if mode.production {
		for _, tr := range e.traps {
			if err := e.a.PatchLong(tr.site, int64(e.a.Len())); err != nil {
				return nil, FunctionInfo{}, err
			}
			e.restoreCalleeSaved()
			e.emitProductionTrap(productionTrapCode(tr.code), tr.sourcePC)
		}
	} else {
		for code := TrapUnreachable; code <= TrapMemoryBounds; code++ {
			pos := e.a.Len()
			used := false
			for _, tr := range e.traps {
				if tr.code == code {
					if err := e.a.PatchLong(tr.site, int64(pos)); err != nil {
						return nil, FunctionInfo{}, err
					}
					used = true
				}
			}
			if used {
				e.restoreCalleeSaved()
				e.a.Ld(enc.X12, enc.SP, 24)
				e.Constant(5, int64(code), false)
				e.a.Sw(enc.X5, enc.X12, 0)
				e.Constant(10, 0, true)
				exits = append(exits, e.a.JumpLong(false))
			}
		}
	}

	// Normal return landing pad: restore callee-saved regs and fall into frame epilogue.
	retPad := e.a.Len()
	for _, site := range e.retSites {
		if err := e.a.PatchLong(site, int64(retPad)); err != nil {
			return nil, FunctionInfo{}, err
		}
	}
	e.restoreCalleeSaved()
	e.Constant(10, 1, true)
	for _, site := range exits {
		if err := e.a.PatchLong(site, int64(e.a.Len())); err != nil {
			return nil, FunctionInfo{}, err
		}
	}
	if e.err != nil {
		return nil, FunctionInfo{}, e.err
	}
	if e.a.Err() != nil {
		return nil, FunctionInfo{}, e.a.Err()
	}

	info := FunctionInfo{
		Params:           nParams,
		Results:          len(ft.Results),
		SpillSlots:       totalSpillSlots,
		Result64:         len(ft.Results) == 1 && scalarWide(ft.Results[0]),
		FrameHeaderBytes: callFrameHeader,
		mode:             mode,
	}
	contextOffset := -1
	if usesMem && !mode.production {
		contextOffset = -8
	}
	return frameOwnedFunction(e.a.B, paramWidths[:nParams], nParams, totalSpillSlots, false, contextOffset, info, nil)
}

func (e *t2RV64Emitter) restoreCalleeSaved() {
	for i, r := range e.savedCSGP {
		e.Load(uint8(r), e.csBaseOff+int32(i*8), true)
	}
	fpSaveBase := e.csBaseOff + int32(len(e.savedCSGP)*8)
	for i, fr := range e.savedCSFP {
		base, off := e.addressAt(enc.SP, fpSaveBase+int32(i*8), enc.Scratch1)
		e.a.Fld(fr, base, off)
	}
}

func (e *t2RV64Emitter) gpSpillOff(slot int16) int32 { return e.spillBaseOff + int32(slot)*8 }
func (e *t2RV64Emitter) fpSpillOff(slot int16) int32 { return e.fpSpillBaseOff + int32(slot)*8 }
func (e *t2RV64Emitter) gapOff(slot uint32) int32    { return e.gapBaseOff + int32(slot)*8 }

func (e *t2RV64Emitter) loadValGP(vid uint16, dst enc.Reg) enc.Reg {
	nd := &e.ir.Nodes[vid]
	if nd.Remat {
		switch nd.Op {
		case t2.OpConstI32:
			e.a.Constant32(dst, uint32(nd.Imm64))
			return dst
		case t2.OpConstI64:
			e.a.Constant64(dst, int64(nd.Imm64))
			return dst
		}
	}
	if nd.PhysReg != t2.RegNone {
		r := enc.Reg(nd.PhysReg)
		if r != dst {
			e.a.Addi(dst, r, 0)
		}
		return dst
	}
	e.Load(uint8(dst), e.gpSpillOff(nd.HomeSlot), nd.Typ != t2.MtI32)
	return dst
}

func (e *t2RV64Emitter) readValGP(vid uint16, scratch enc.Reg) enc.Reg {
	nd := &e.ir.Nodes[vid]
	if !nd.Remat && nd.PhysReg != t2.RegNone {
		return enc.Reg(nd.PhysReg)
	}
	return e.loadValGP(vid, scratch)
}

func (e *t2RV64Emitter) storeNodeGP(nd *t2.Node, src enc.Reg) {
	if nd.Typ == t2.MtI32 {
		e.a.ZeroExtend32(src, src)
	}
	if nd.PhysReg != t2.RegNone {
		dst := enc.Reg(nd.PhysReg)
		if dst != src {
			e.a.Addi(dst, src, 0)
		}
		if nd.HomeSlot != t2.NoSlot {
			e.Store(e.gpSpillOff(nd.HomeSlot), uint8(dst), nd.Typ != t2.MtI32)
		}
		return
	}
	if nd.HomeSlot != t2.NoSlot {
		e.Store(e.gpSpillOff(nd.HomeSlot), uint8(src), nd.Typ != t2.MtI32)
	}
}

func (e *t2RV64Emitter) readValFP(vid uint16, scratch enc.FReg) enc.FReg {
	nd := &e.ir.Nodes[vid]
	if nd.Remat {
		switch nd.Op {
		case t2.OpConstF32:
			e.a.Constant32(enc.Scratch0, uint32(nd.Imm64))
			e.a.FmvWX(scratch, enc.Scratch0)
			return scratch
		case t2.OpConstF64:
			e.a.Constant64(enc.Scratch0, int64(nd.Imm64))
			e.a.FmvDX(scratch, enc.Scratch0)
			return scratch
		}
	}
	if nd.PhysReg != t2.RegNone {
		return enc.FReg(nd.PhysReg)
	}
	base, off := e.addressAt(enc.SP, e.fpSpillOff(nd.HomeSlot), enc.Scratch1)
	if nd.Typ == t2.MtF32 {
		e.a.Flw(scratch, base, off)
	} else {
		e.a.Fld(scratch, base, off)
	}
	return scratch
}

func (e *t2RV64Emitter) storeNodeFP(nd *t2.Node, src enc.FReg) {
	if nd.PhysReg != t2.RegNone {
		dst := enc.FReg(nd.PhysReg)
		if dst != src {
			if nd.Typ == t2.MtF32 {
				e.a.FsgnjS(dst, src, src)
			} else {
				e.a.FsgnjD(dst, src, src)
			}
		}
		if nd.HomeSlot != t2.NoSlot {
			base, off := e.addressAt(enc.SP, e.fpSpillOff(nd.HomeSlot), enc.Scratch1)
			if nd.Typ == t2.MtF32 {
				e.a.Fsw(dst, base, off)
			} else {
				e.a.Fsd(dst, base, off)
			}
		}
		return
	}
	if nd.HomeSlot != t2.NoSlot {
		base, off := e.addressAt(enc.SP, e.fpSpillOff(nd.HomeSlot), enc.Scratch1)
		if nd.Typ == t2.MtF32 {
			e.a.Fsw(src, base, off)
		} else {
			e.a.Fsd(src, base, off)
		}
	}
}

func (e *t2RV64Emitter) destGP(nd *t2.Node) enc.Reg {
	if nd.PhysReg != t2.RegNone {
		return enc.Reg(nd.PhysReg)
	}
	return enc.Scratch0
}

func (e *t2RV64Emitter) destFP(nd *t2.Node) enc.FReg {
	if nd.PhysReg != t2.RegNone {
		return enc.FReg(nd.PhysReg)
	}
	return rvFPScratch0
}

func (e *t2RV64Emitter) addTrap(code, site int) {
	e.traps = append(e.traps, integerTrap{site: site, code: code})
}

func (e *t2RV64Emitter) emitNode(_ uint16, nd *t2.Node) {
	switch nd.Op {
	case t2.OpParam:
		pOff := int32(callFrameHeader + int(nd.Imm32)*8)
		if nd.Typ.IsFloat() {
			dst := e.destFP(nd)
			base, off := e.addressAt(enc.SP, pOff, enc.Scratch1)
			if nd.Typ == t2.MtF32 {
				e.a.Flw(dst, base, off)
			} else {
				e.a.Fld(dst, base, off)
			}
			e.storeNodeFP(nd, dst)
		} else {
			dst := e.destGP(nd)
			e.Load(uint8(dst), pOff, nd.Typ != t2.MtI32)
			e.storeNodeGP(nd, dst)
		}

	case t2.OpCopy:
		if nd.Typ.IsFloat() {
			src := e.readValFP(nd.Arg0, rvFPScratch0)
			e.storeNodeFP(nd, src)
		} else {
			src := e.readValGP(nd.Arg0, enc.Scratch0)
			e.storeNodeGP(nd, src)
		}

	case t2.OpSpillGap:
		if nd.Typ.IsFloat() {
			src := e.readValFP(nd.Arg0, rvFPScratch0)
			base, off := e.addressAt(enc.SP, e.gapOff(nd.Imm32), enc.Scratch1)
			if nd.Typ == t2.MtF32 {
				e.a.Fsw(src, base, off)
			} else {
				e.a.Fsd(src, base, off)
			}
		} else {
			src := e.readValGP(nd.Arg0, enc.Scratch0)
			e.Store(e.gapOff(nd.Imm32), uint8(src), nd.Typ != t2.MtI32)
		}

	case t2.OpReloadGap:
		if nd.Typ.IsFloat() {
			dst := e.destFP(nd)
			base, off := e.addressAt(enc.SP, e.gapOff(nd.Imm32), enc.Scratch1)
			if nd.Typ == t2.MtF32 {
				e.a.Flw(dst, base, off)
			} else {
				e.a.Fld(dst, base, off)
			}
			e.storeNodeFP(nd, dst)
		} else {
			dst := e.destGP(nd)
			e.Load(uint8(dst), e.gapOff(nd.Imm32), nd.Typ != t2.MtI32)
			e.storeNodeGP(nd, dst)
		}

	case t2.OpConstI32:
		dst := e.destGP(nd)
		e.a.Constant32(dst, uint32(nd.Imm64))
		e.storeNodeGP(nd, dst)

	case t2.OpConstI64:
		dst := e.destGP(nd)
		e.a.Constant64(dst, int64(nd.Imm64))
		e.storeNodeGP(nd, dst)

	case t2.OpConstF32:
		dst := e.destFP(nd)
		e.a.Constant32(enc.Scratch0, uint32(nd.Imm64))
		e.a.FmvWX(dst, enc.Scratch0)
		e.storeNodeFP(nd, dst)

	case t2.OpConstF64:
		dst := e.destFP(nd)
		e.a.Constant64(enc.Scratch0, int64(nd.Imm64))
		e.a.FmvDX(dst, enc.Scratch0)
		e.storeNodeFP(nd, dst)

	case t2.OpHostBase:
		idx := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		e.a.ZeroExtend32(enc.Scratch0, idx)
		e.a.Add(dst, rvMemBaseReg, enc.Scratch0)
		e.storeNodeGP(nd, dst)

	case t2.OpHostConstBase:
		dst := e.destGP(nd)
		if nd.Imm32 == 0 {
			e.a.Addi(dst, rvMemBaseReg, 0)
		} else {
			e.a.Constant64(enc.Scratch0, int64(uint64(nd.Imm32)))
			e.a.Add(dst, rvMemBaseReg, enc.Scratch0)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpI32Eqz, t2.OpI64Eqz:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		if nd.Op == t2.OpI32Eqz {
			e.a.ZeroExtend32(enc.Scratch0, src)
			e.a.Sltiu(dst, enc.Scratch0, 1)
		} else {
			e.a.Sltiu(dst, src, 1)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpI32Add, t2.OpI32Sub, t2.OpI32Mul,
		t2.OpI32And, t2.OpI32Or, t2.OpI32Xor,
		t2.OpI32Shl, t2.OpI32ShrS, t2.OpI32ShrU,
		t2.OpI64Add, t2.OpI64Sub, t2.OpI64Mul,
		t2.OpI64And, t2.OpI64Or, t2.OpI64Xor,
		t2.OpI64Shl, t2.OpI64ShrS, t2.OpI64ShrU:
		lhs := e.readValGP(nd.Arg0, enc.Scratch0)
		rhs := e.readValGP(nd.Arg1, enc.Scratch1)
		dst := e.destGP(nd)
		switch nd.Op {
		case t2.OpI32Add:
			e.a.Addw(dst, lhs, rhs)
		case t2.OpI32Sub:
			e.a.Subw(dst, lhs, rhs)
		case t2.OpI32Mul:
			e.a.Mulw(dst, lhs, rhs)
		case t2.OpI32And:
			e.a.And(dst, lhs, rhs)
		case t2.OpI32Or:
			e.a.Or(dst, lhs, rhs)
		case t2.OpI32Xor:
			e.a.Xor(dst, lhs, rhs)
		case t2.OpI32Shl:
			e.a.Sllw(dst, lhs, rhs)
		case t2.OpI32ShrS:
			e.a.Sraw(dst, lhs, rhs)
		case t2.OpI32ShrU:
			e.a.Srlw(dst, lhs, rhs)
		case t2.OpI64Add:
			e.a.Add(dst, lhs, rhs)
		case t2.OpI64Sub:
			e.a.Sub(dst, lhs, rhs)
		case t2.OpI64Mul:
			e.a.Mul(dst, lhs, rhs)
		case t2.OpI64And:
			e.a.And(dst, lhs, rhs)
		case t2.OpI64Or:
			e.a.Or(dst, lhs, rhs)
		case t2.OpI64Xor:
			e.a.Xor(dst, lhs, rhs)
		case t2.OpI64Shl:
			e.a.Sll(dst, lhs, rhs)
		case t2.OpI64ShrS:
			e.a.Sra(dst, lhs, rhs)
		case t2.OpI64ShrU:
			e.a.Srl(dst, lhs, rhs)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpI32Rotl, t2.OpI32Rotr, t2.OpI64Rotl, t2.OpI64Rotr:
		lhs := e.readValGP(nd.Arg0, enc.Scratch0)
		if lhs != enc.Scratch0 {
			e.a.Addi(enc.Scratch0, lhs, 0)
		}
		rhs := e.readValGP(nd.Arg1, enc.Scratch1)
		dst := e.destGP(nd)
		if e.zbb {
			switch nd.Op {
			case t2.OpI32Rotl:
				e.a.Rolw(dst, enc.Scratch0, rhs)
			case t2.OpI32Rotr:
				e.a.Rorw(dst, enc.Scratch0, rhs)
			case t2.OpI64Rotl:
				e.a.Rol(dst, enc.Scratch0, rhs)
			case t2.OpI64Rotr:
				e.a.Ror(dst, enc.Scratch0, rhs)
			}
			e.storeNodeGP(nd, dst)
			return
		}
		if nd.Op == t2.OpI32Rotl || nd.Op == t2.OpI32Rotr {
			e.a.Subw(enc.Scratch1, enc.Zero, rhs)
			if nd.Op == t2.OpI32Rotl {
				e.a.Srlw(enc.Scratch1, enc.Scratch0, enc.Scratch1)
				e.a.Sllw(dst, enc.Scratch0, rhs)
			} else {
				e.a.Sllw(enc.Scratch1, enc.Scratch0, enc.Scratch1)
				e.a.Srlw(dst, enc.Scratch0, rhs)
			}
		} else {
			e.a.Sub(enc.Scratch1, enc.Zero, rhs)
			if nd.Op == t2.OpI64Rotl {
				e.a.Srl(enc.Scratch1, enc.Scratch0, enc.Scratch1)
				e.a.Sll(dst, enc.Scratch0, rhs)
			} else {
				e.a.Sll(enc.Scratch1, enc.Scratch0, enc.Scratch1)
				e.a.Srl(dst, enc.Scratch0, rhs)
			}
		}
		e.a.Or(dst, dst, enc.Scratch1)
		e.storeNodeGP(nd, dst)

	case t2.OpI32DivS, t2.OpI32DivU, t2.OpI32RemS, t2.OpI32RemU,
		t2.OpI64DivS, t2.OpI64DivU, t2.OpI64RemS, t2.OpI64RemU:
		e.emitDivRem(nd)

	case t2.OpI32Clz, t2.OpI32Ctz, t2.OpI32Popcnt,
		t2.OpI64Clz, t2.OpI64Ctz, t2.OpI64Popcnt:
		e.emitBitCount(nd)

	case t2.OpI32Eq, t2.OpI32Ne, t2.OpI32LtS, t2.OpI32LtU, t2.OpI32GtS, t2.OpI32GtU, t2.OpI32LeS, t2.OpI32LeU, t2.OpI32GeS, t2.OpI32GeU,
		t2.OpI64Eq, t2.OpI64Ne, t2.OpI64LtS, t2.OpI64LtU, t2.OpI64GtS, t2.OpI64GtU, t2.OpI64LeS, t2.OpI64LeU, t2.OpI64GeS, t2.OpI64GeU:
		e.emitIntCmp(nd)

	case t2.OpI32WrapI64, t2.OpI64ExtendI32U:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		if e.zba {
			e.a.AddUW(dst, src, enc.Zero)
		} else {
			e.a.ZeroExtend32(dst, src)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpI64ExtendI32S, t2.OpI64Extend32S:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		e.a.Addiw(dst, src, 0)
		e.storeNodeGP(nd, dst)

	case t2.OpI32Extend8S, t2.OpI64Extend8S:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		if e.zbb {
			e.a.SextB(dst, src)
		} else {
			e.a.Slli(dst, src, 56)
			e.a.Srai(dst, dst, 56)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpI32Extend16S, t2.OpI64Extend16S:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		if e.zbb {
			e.a.SextH(dst, src)
		} else {
			e.a.Slli(dst, src, 48)
			e.a.Srai(dst, dst, 48)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpF32Abs, t2.OpF32Neg, t2.OpF32Sqrt,
		t2.OpF64Abs, t2.OpF64Neg, t2.OpF64Sqrt:
		src := e.readValFP(nd.Arg0, rvFPScratch0)
		dst := e.destFP(nd)
		switch nd.Op {
		case t2.OpF32Abs:
			e.a.FsgnjxS(dst, src, src)
		case t2.OpF32Neg:
			e.a.FsgnjnS(dst, src, src)
		case t2.OpF32Sqrt:
			e.a.FsqrtS(dst, src, enc.RNE)
		case t2.OpF64Abs:
			e.a.FsgnjxD(dst, src, src)
		case t2.OpF64Neg:
			e.a.FsgnjnD(dst, src, src)
		case t2.OpF64Sqrt:
			e.a.FsqrtD(dst, src, enc.RNE)
		}
		e.storeNodeFP(nd, dst)

	case t2.OpF32Add, t2.OpF32Sub, t2.OpF32Mul, t2.OpF32Div, t2.OpF32Copysign,
		t2.OpF64Add, t2.OpF64Sub, t2.OpF64Mul, t2.OpF64Div, t2.OpF64Copysign:
		lhs := e.readValFP(nd.Arg0, rvFPScratch0)
		rhs := e.readValFP(nd.Arg1, rvFPScratch1)
		dst := e.destFP(nd)
		switch nd.Op {
		case t2.OpF32Add:
			e.a.FaddS(dst, lhs, rhs, enc.RNE)
		case t2.OpF32Sub:
			e.a.FsubS(dst, lhs, rhs, enc.RNE)
		case t2.OpF32Mul:
			e.a.FmulS(dst, lhs, rhs, enc.RNE)
		case t2.OpF32Div:
			e.a.FdivS(dst, lhs, rhs, enc.RNE)
		case t2.OpF32Copysign:
			e.a.FsgnjS(dst, lhs, rhs)
		case t2.OpF64Add:
			e.a.FaddD(dst, lhs, rhs, enc.RNE)
		case t2.OpF64Sub:
			e.a.FsubD(dst, lhs, rhs, enc.RNE)
		case t2.OpF64Mul:
			e.a.FmulD(dst, lhs, rhs, enc.RNE)
		case t2.OpF64Div:
			e.a.FdivD(dst, lhs, rhs, enc.RNE)
		case t2.OpF64Copysign:
			e.a.FsgnjD(dst, lhs, rhs)
		}
		e.storeNodeFP(nd, dst)

	case t2.OpF32Eq, t2.OpF32Ne, t2.OpF32Lt, t2.OpF32Gt, t2.OpF32Le, t2.OpF32Ge,
		t2.OpF64Eq, t2.OpF64Ne, t2.OpF64Lt, t2.OpF64Gt, t2.OpF64Le, t2.OpF64Ge:
		lhs := e.readValFP(nd.Arg0, rvFPScratch0)
		rhs := e.readValFP(nd.Arg1, rvFPScratch1)
		dst := e.destGP(nd)
		switch nd.Op {
		case t2.OpF32Eq:
			e.a.FeqS(dst, lhs, rhs)
		case t2.OpF32Ne:
			e.a.FeqS(dst, lhs, rhs)
			e.a.Xori(dst, dst, 1)
		case t2.OpF32Lt:
			e.a.FltS(dst, lhs, rhs)
		case t2.OpF32Gt:
			e.a.FltS(dst, rhs, lhs)
		case t2.OpF32Le:
			e.a.FleS(dst, lhs, rhs)
		case t2.OpF32Ge:
			e.a.FleS(dst, rhs, lhs)
		case t2.OpF64Eq:
			e.a.FeqD(dst, lhs, rhs)
		case t2.OpF64Ne:
			e.a.FeqD(dst, lhs, rhs)
			e.a.Xori(dst, dst, 1)
		case t2.OpF64Lt:
			e.a.FltD(dst, lhs, rhs)
		case t2.OpF64Gt:
			e.a.FltD(dst, rhs, lhs)
		case t2.OpF64Le:
			e.a.FleD(dst, lhs, rhs)
		case t2.OpF64Ge:
			e.a.FleD(dst, rhs, lhs)
		}
		e.storeNodeGP(nd, dst)

	case t2.OpF32ConvertI32S, t2.OpF32ConvertI32U, t2.OpF32ConvertI64S, t2.OpF32ConvertI64U,
		t2.OpF64ConvertI32S, t2.OpF64ConvertI32U, t2.OpF64ConvertI64S, t2.OpF64ConvertI64U:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destFP(nd)
		switch nd.Op {
		case t2.OpF32ConvertI32S:
			e.a.FcvtSW(dst, src, enc.RNE)
		case t2.OpF32ConvertI32U:
			e.a.FcvtSWu(dst, src, enc.RNE)
		case t2.OpF32ConvertI64S:
			e.a.FcvtSL(dst, src, enc.RNE)
		case t2.OpF32ConvertI64U:
			e.a.FcvtSLu(dst, src, enc.RNE)
		case t2.OpF64ConvertI32S:
			e.a.FcvtDW(dst, src, enc.RNE)
		case t2.OpF64ConvertI32U:
			e.a.FcvtDWu(dst, src, enc.RNE)
		case t2.OpF64ConvertI64S:
			e.a.FcvtDL(dst, src, enc.RNE)
		case t2.OpF64ConvertI64U:
			e.a.FcvtDLu(dst, src, enc.RNE)
		}
		e.storeNodeFP(nd, dst)

	case t2.OpF32DemoteF64:
		src := e.readValFP(nd.Arg0, rvFPScratch0)
		dst := e.destFP(nd)
		e.a.FcvtSD(dst, src, enc.RNE)
		e.storeNodeFP(nd, dst)

	case t2.OpF64PromoteF32:
		src := e.readValFP(nd.Arg0, rvFPScratch0)
		dst := e.destFP(nd)
		e.a.FcvtDS(dst, src, enc.RNE)
		e.storeNodeFP(nd, dst)

	case t2.OpI32ReinterpretF32:
		src := e.readValFP(nd.Arg0, rvFPScratch0)
		dst := e.destGP(nd)
		e.a.FmvXW(dst, src)
		e.storeNodeGP(nd, dst)

	case t2.OpI64ReinterpretF64:
		src := e.readValFP(nd.Arg0, rvFPScratch0)
		dst := e.destGP(nd)
		e.a.FmvXD(dst, src)
		e.storeNodeGP(nd, dst)

	case t2.OpF32ReinterpretI32:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destFP(nd)
		e.a.FmvWX(dst, src)
		e.storeNodeFP(nd, dst)

	case t2.OpF64ReinterpretI64:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destFP(nd)
		e.a.FmvDX(dst, src)
		e.storeNodeFP(nd, dst)

	case t2.OpSelect:
		cond := e.readValGP(nd.Arg2, enc.Scratch1)
		e.a.ZeroExtend32(enc.Scratch1, cond)
		if nd.Typ.IsFloat() {
			dst := e.destFP(nd)
			tVal := e.readValFP(nd.Arg0, rvFPScratch0)
			if dst != tVal {
				if nd.Typ == t2.MtF32 {
					e.a.FsgnjS(dst, tVal, tVal)
				} else {
					e.a.FsgnjD(dst, tVal, tVal)
				}
			}
			skip := e.a.Len()
			e.a.Branch(enc.NE, enc.Scratch1, enc.Zero, 0)
			fVal := e.readValFP(nd.Arg1, rvFPScratch1)
			if dst != fVal {
				if nd.Typ == t2.MtF32 {
					e.a.FsgnjS(dst, fVal, fVal)
				} else {
					e.a.FsgnjD(dst, fVal, fVal)
				}
			}
			if err := e.a.PatchBranch(skip, e.a.Len()); err != nil {
				e.err = err
			}
			e.storeNodeFP(nd, dst)
		} else {
			dst := e.destGP(nd)
			tVal := e.readValGP(nd.Arg0, enc.Scratch0)
			if dst != tVal {
				e.a.Addi(dst, tVal, 0)
			}
			skip := e.a.Len()
			e.a.Branch(enc.NE, enc.Scratch1, enc.Zero, 0)
			fVal := e.readValGP(nd.Arg1, enc.Scratch0)
			if dst != fVal {
				e.a.Addi(dst, fVal, 0)
			}
			if err := e.a.PatchBranch(skip, e.a.Len()); err != nil {
				e.err = err
			}
			e.storeNodeGP(nd, dst)
		}

	case t2.OpI32Bswap, t2.OpI64Bswap:
		src := e.readValGP(nd.Arg0, enc.Scratch0)
		dst := e.destGP(nd)
		if e.zbb {
			e.a.Rev8(dst, src)
			if nd.Op == t2.OpI32Bswap {
				e.a.Srli(dst, dst, 32)
			}
		} else {
			// Software byte-swap fallback on base RV64GC.
			if src != enc.Scratch0 {
				e.a.Addi(enc.Scratch0, src, 0)
			}
			if nd.Op == t2.OpI32Bswap {
				e.a.Slli(dst, enc.Scratch0, 24)
				e.a.Srli(enc.Scratch1, enc.Scratch0, 8)
				e.a.Andi(enc.Scratch1, enc.Scratch1, 0xff)
				e.a.Slli(enc.Scratch1, enc.Scratch1, 16)
				e.a.Or(dst, dst, enc.Scratch1)
				e.a.Srli(enc.Scratch1, enc.Scratch0, 16)
				e.a.Andi(enc.Scratch1, enc.Scratch1, 0xff)
				e.a.Slli(enc.Scratch1, enc.Scratch1, 8)
				e.a.Or(dst, dst, enc.Scratch1)
				e.a.Srli(enc.Scratch1, enc.Scratch0, 24)
				e.a.Andi(enc.Scratch1, enc.Scratch1, 0xff)
				e.a.Or(dst, dst, enc.Scratch1)
				e.a.ZeroExtend32(dst, dst)
			} else {
				e.a.Addi(dst, enc.Zero, 0)
				for b := 0; b < 8; b++ {
					e.a.Srli(enc.Scratch1, enc.Scratch0, uint8(b*8))
					e.a.Andi(enc.Scratch1, enc.Scratch1, 0xff)
					if shift := uint8((7 - b) * 8); shift > 0 {
						e.a.Slli(enc.Scratch1, enc.Scratch1, shift)
					}
					e.a.Or(dst, dst, enc.Scratch1)
				}
			}
		}
		e.storeNodeGP(nd, dst)

	case t2.OpMemSize:
		dst := e.destGP(nd)
		shift := uint8(16)
		if e.m != nil {
			if mt, ok := e.m.MemoryType(0); ok {
				shift = uint8(mt.EffectivePageSizeLog2())
			}
		}
		e.a.Srli(dst, rvMemSizeReg, shift)
		e.storeNodeGP(nd, dst)

	case t2.OpF32Min, t2.OpF32Max, t2.OpF64Min, t2.OpF64Max:
		lhs := e.readValFP(nd.Arg0, rvFPScratch0)
		rhs := e.readValFP(nd.Arg1, rvFPScratch1)
		if lhs == rhs {
			dst := e.destFP(nd)
			if nd.Op == t2.OpF32Min || nd.Op == t2.OpF32Max {
				e.a.FminS(dst, lhs, lhs)
			} else {
				e.a.FminD(dst, lhs, lhs)
			}
			e.storeNodeFP(nd, dst)
			return
		}
		dst := e.destFP(nd)
		is32 := nd.Op == t2.OpF32Min || nd.Op == t2.OpF32Max
		// Save NaN check before overwriting dst (which may alias lhs or rhs).
		if is32 {
			e.a.FeqS(enc.Scratch0, lhs, lhs)
			e.a.FeqS(enc.Scratch1, rhs, rhs)
		} else {
			e.a.FeqD(enc.Scratch0, lhs, lhs)
			e.a.FeqD(enc.Scratch1, rhs, rhs)
		}
		e.a.And(enc.Scratch0, enc.Scratch0, enc.Scratch1)
		isNan := e.a.Len()
		e.a.Branch(enc.EQ, enc.Scratch0, enc.Zero, 0)
		switch nd.Op {
		case t2.OpF32Min:
			e.a.FminS(dst, lhs, rhs)
		case t2.OpF32Max:
			e.a.FmaxS(dst, lhs, rhs)
		case t2.OpF64Min:
			e.a.FminD(dst, lhs, rhs)
		case t2.OpF64Max:
			e.a.FmaxD(dst, lhs, rhs)
		}
		done := e.a.Len()
		e.a.Branch(enc.EQ, enc.Zero, enc.Zero, 0)
		if err := e.a.PatchBranch(isNan, e.a.Len()); err != nil {
			e.err = err
		}
		// Wasm requires NaN propagation if either operand is NaN: fadd(lhs, rhs) yields qNaN.
		if is32 {
			e.a.FaddS(dst, lhs, rhs, enc.RNE)
		} else {
			e.a.FaddD(dst, lhs, rhs, enc.RNE)
		}
		if err := e.a.PatchBranch(done, e.a.Len()); err != nil {
			e.err = err
		}
		e.storeNodeFP(nd, dst)

	case t2.OpLoad:
		e.emitLoad(nd)

	case t2.OpStore:
		e.emitStore(nd)

	default:
		e.err = fmt.Errorf("rv64/t2: unsupported op %d", nd.Op)
	}
}

func (e *t2RV64Emitter) emitDivRem(nd *t2.Node) {
	is64 := nd.Op >= t2.OpI64DivS
	isSigned := nd.Op == t2.OpI32DivS || nd.Op == t2.OpI64DivS || nd.Op == t2.OpI32RemS || nd.Op == t2.OpI64RemS
	isDiv := nd.Op == t2.OpI32DivS || nd.Op == t2.OpI32DivU || nd.Op == t2.OpI64DivS || nd.Op == t2.OpI64DivU
	lhs := e.readValGP(nd.Arg0, enc.Scratch0)
	if lhs != enc.Scratch0 {
		e.a.Addi(enc.Scratch0, lhs, 0)
	}
	rhs := e.readValGP(nd.Arg1, enc.Scratch1)
	if !is64 && isSigned {
		e.a.Addiw(enc.Scratch0, enc.Scratch0, 0)
		e.a.Addiw(enc.Scratch1, rhs, 0)
		rhs = enc.Scratch1
	} else if !is64 {
		e.a.ZeroExtend32(enc.Scratch0, enc.Scratch0)
		e.a.ZeroExtend32(enc.Scratch1, rhs)
		rhs = enc.Scratch1
	} else if rhs != enc.Scratch1 {
		e.a.Addi(enc.Scratch1, rhs, 0)
		rhs = enc.Scratch1
	}
	if !nd.DivSafe() {
		e.addTrap(TrapDivideByZero, e.a.BranchLong(enc.EQ, rhs, enc.Zero))
		if isSigned && isDiv {
			// Check lhs == INT_MIN && rhs == -1 -> TrapIntegerOverflow.
			// Use a temporary register or test (rhs == -1) first.
			e.a.Addi(enc.Scratch1, rhs, 1)
			skip := e.a.Len()
			e.a.Branch(enc.NE, enc.Scratch1, enc.Zero, 0)
			if is64 {
				e.a.Constant64(enc.Scratch1, -1<<63)
			} else {
				e.a.Constant64(enc.Scratch1, -1<<31)
			}
			e.addTrap(TrapIntegerOverflow, e.a.BranchLong(enc.EQ, enc.Scratch0, enc.Scratch1))
			if err := e.a.PatchBranch(skip, e.a.Len()); err != nil {
				e.err = err
			}
			// Reload rhs=-1 if we fell through; actually rhs was only -1 on the
			// branch that wasn't skipped, so restore Scratch1 = rhs cleanly:
			rhs = e.readValGP(nd.Arg1, enc.Scratch1)
			if !is64 {
				e.a.Addiw(enc.Scratch1, rhs, 0)
				rhs = enc.Scratch1
			}
		}
	}
	dst := e.destGP(nd)
	switch nd.Op {
	case t2.OpI32DivS:
		e.a.Divw(dst, enc.Scratch0, rhs)
	case t2.OpI32DivU:
		e.a.Divuw(dst, enc.Scratch0, rhs)
	case t2.OpI32RemS:
		e.a.Remw(dst, enc.Scratch0, rhs)
	case t2.OpI32RemU:
		e.a.Remuw(dst, enc.Scratch0, rhs)
	case t2.OpI64DivS:
		e.a.Div(dst, enc.Scratch0, rhs)
	case t2.OpI64DivU:
		e.a.Divu(dst, enc.Scratch0, rhs)
	case t2.OpI64RemS:
		e.a.Rem(dst, enc.Scratch0, rhs)
	case t2.OpI64RemU:
		e.a.Remu(dst, enc.Scratch0, rhs)
	}
	e.storeNodeGP(nd, dst)
}

func (e *t2RV64Emitter) emitBitCount(nd *t2.Node) {
	src := e.readValGP(nd.Arg0, enc.Scratch0)
	dst := e.destGP(nd)
	if e.zbb {
		switch nd.Op {
		case t2.OpI32Clz:
			e.a.Clzw(dst, src)
		case t2.OpI64Clz:
			e.a.Clz(dst, src)
		case t2.OpI32Ctz:
			e.a.Ctzw(dst, src)
		case t2.OpI64Ctz:
			e.a.Ctz(dst, src)
		case t2.OpI32Popcnt:
			e.a.Cpopw(dst, src)
		case t2.OpI64Popcnt:
			e.a.Cpop(dst, src)
		}
		e.storeNodeGP(nd, dst)
		return
	}
	if src != enc.Scratch0 {
		e.a.Addi(enc.Scratch0, src, 0)
	}
	is64 := nd.Op >= t2.OpI64Clz
	if !is64 {
		e.a.ZeroExtend32(enc.Scratch0, enc.Scratch0)
	}
	switch nd.Op {
	case t2.OpI32Popcnt, t2.OpI64Popcnt:
		// Simple loop over set bits using Brian Kernighan's algorithm: x &= x-1.
		e.a.Addi(dst, enc.Zero, 0)
		done := e.a.Len()
		e.a.Branch(enc.EQ, enc.Scratch0, enc.Zero, 0)
		loop := e.a.Len()
		e.a.Addi(enc.Scratch1, enc.Scratch0, -1)
		e.a.And(enc.Scratch0, enc.Scratch0, enc.Scratch1)
		e.a.Addi(dst, dst, 1)
		e.a.Branch(enc.NE, enc.Scratch0, enc.Zero, int32(loop-e.a.Len()))
		if err := e.a.PatchBranch(done, e.a.Len()); err != nil {
			e.err = err
		}
	case t2.OpI32Ctz, t2.OpI64Ctz:
		width := int32(32)
		if is64 {
			width = 64
		}
		e.a.Addi(dst, enc.Zero, width)
		done := e.a.Len()
		e.a.Branch(enc.EQ, enc.Scratch0, enc.Zero, 0)
		e.a.Addi(dst, enc.Zero, 0)
		loop := e.a.Len()
		e.a.Andi(enc.Scratch1, enc.Scratch0, 1)
		exit := e.a.Len()
		e.a.Branch(enc.NE, enc.Scratch1, enc.Zero, 0)
		e.a.Srli(enc.Scratch0, enc.Scratch0, 1)
		e.a.Addi(dst, dst, 1)
		e.a.Branch(enc.NE, enc.Scratch0, enc.Zero, int32(loop-e.a.Len()))
		if err := e.a.PatchBranch(exit, e.a.Len()); err != nil {
			e.err = err
		}
		if err := e.a.PatchBranch(done, e.a.Len()); err != nil {
			e.err = err
		}
	case t2.OpI32Clz, t2.OpI64Clz:
		width := int32(32)
		if is64 {
			width = 64
		} else {
			e.a.Slli(enc.Scratch0, enc.Scratch0, 32)
		}
		e.a.Addi(dst, enc.Zero, width)
		done := e.a.Len()
		e.a.Branch(enc.EQ, enc.Scratch0, enc.Zero, 0)
		e.a.Addi(dst, enc.Zero, 0)
		loop := e.a.Len()
		exit := e.a.Len()
		e.a.Branch(enc.LT, enc.Scratch0, enc.Zero, 0) // sign bit set => done
		e.a.Slli(enc.Scratch0, enc.Scratch0, 1)
		e.a.Addi(dst, dst, 1)
		e.a.Branch(enc.NE, enc.Scratch0, enc.Zero, int32(loop-e.a.Len()))
		if err := e.a.PatchBranch(exit, e.a.Len()); err != nil {
			e.err = err
		}
		if err := e.a.PatchBranch(done, e.a.Len()); err != nil {
			e.err = err
		}
	}
	e.storeNodeGP(nd, dst)
}

func (e *t2RV64Emitter) emitIntCmp(nd *t2.Node) {
	is64 := nd.Op >= t2.OpI64Eq
	signed := nd.Op == t2.OpI32LtS || nd.Op == t2.OpI32GtS || nd.Op == t2.OpI32LeS || nd.Op == t2.OpI32GeS ||
		nd.Op == t2.OpI64LtS || nd.Op == t2.OpI64GtS || nd.Op == t2.OpI64LeS || nd.Op == t2.OpI64GeS
	lhs := e.readValGP(nd.Arg0, enc.Scratch0)
	rhs := e.readValGP(nd.Arg1, enc.Scratch1)
	if !is64 {
		if signed {
			e.a.Addiw(enc.Scratch0, lhs, 0)
			e.a.Addiw(enc.Scratch1, rhs, 0)
		} else {
			e.a.ZeroExtend32(enc.Scratch0, lhs)
			e.a.ZeroExtend32(enc.Scratch1, rhs)
		}
		lhs, rhs = enc.Scratch0, enc.Scratch1
	}
	dst := e.destGP(nd)
	switch nd.Op {
	case t2.OpI32Eq, t2.OpI64Eq:
		e.a.Xor(dst, lhs, rhs)
		e.a.Sltiu(dst, dst, 1)
	case t2.OpI32Ne, t2.OpI64Ne:
		e.a.Xor(dst, lhs, rhs)
		e.a.Sltu(dst, enc.Zero, dst)
	case t2.OpI32LtS, t2.OpI64LtS:
		e.a.Slt(dst, lhs, rhs)
	case t2.OpI32LtU, t2.OpI64LtU:
		e.a.Sltu(dst, lhs, rhs)
	case t2.OpI32GtS, t2.OpI64GtS:
		e.a.Slt(dst, rhs, lhs)
	case t2.OpI32GtU, t2.OpI64GtU:
		e.a.Sltu(dst, rhs, lhs)
	case t2.OpI32LeS, t2.OpI64LeS:
		e.a.Slt(dst, rhs, lhs)
		e.a.Xori(dst, dst, 1)
	case t2.OpI32LeU, t2.OpI64LeU:
		e.a.Sltu(dst, rhs, lhs)
		e.a.Xori(dst, dst, 1)
	case t2.OpI32GeS, t2.OpI64GeS:
		e.a.Slt(dst, lhs, rhs)
		e.a.Xori(dst, dst, 1)
	case t2.OpI32GeU, t2.OpI64GeU:
		e.a.Sltu(dst, lhs, rhs)
		e.a.Xori(dst, dst, 1)
	}
	e.storeNodeGP(nd, dst)
}

// resolveMemAddr computes effective host address into (baseReg, disp12),
// emitting exact explicit memory bounds checks when !e.elideBounds.
func (e *t2RV64Emitter) resolveMemAddr(nd *t2.Node, accessBytes int) (enc.Reg, int32) {
	if nd.Sub&t2.MemHostBaseFlag != 0 {
		base := e.readValGP(nd.Arg0, enc.Scratch0)
		return e.addressAt(base, int32(nd.Imm32), enc.Scratch0)
	}
	if nd.Sub&t2.MemConstBaseFlag != 0 {
		idx := e.readValGP(nd.Arg0, enc.Scratch0)
		e.a.ZeroExtend32(enc.Scratch0, idx)
		cbase := e.readValGP(nd.Arg2, enc.Scratch1)
		e.a.Add(enc.Scratch0, cbase, enc.Scratch0)
		return enc.Scratch0, 0
	}
	// Ordinary guest i32 address in Arg0 + uint64(Imm32).
	idx := e.readValGP(nd.Arg0, enc.Scratch0)
	if scale := nd.MemScale(); scale > 0 {
		// Scaled guest address: base (Arg0) + (index (Arg2) << scale).
		// Note: Arg0 holds base, Arg2 holds scaled index.
		base := idx
		if base != enc.Scratch0 {
			e.a.Addi(enc.Scratch0, base, 0)
		}
		sidx := e.readValGP(nd.Arg2, enc.Scratch1)
		if e.zba {
			switch scale {
			case 1:
				e.a.Sh1add(enc.Scratch0, sidx, enc.Scratch0)
			case 2:
				e.a.Sh2add(enc.Scratch0, sidx, enc.Scratch0)
			case 3:
				e.a.Sh3add(enc.Scratch0, sidx, enc.Scratch0)
			}
		} else {
			e.a.Slli(enc.Scratch1, sidx, uint8(scale))
			e.a.Add(enc.Scratch0, enc.Scratch0, enc.Scratch1)
		}
		idx = enc.Scratch0
	}
	if e.elideBounds && nd.Imm32 <= 2047 {
		if e.zba {
			e.a.AddUW(enc.Scratch0, idx, rvMemBaseReg)
		} else {
			e.a.ZeroExtend32(enc.Scratch0, idx)
			e.a.Add(enc.Scratch0, rvMemBaseReg, enc.Scratch0)
		}
		return enc.Scratch0, int32(nd.Imm32)
	}
	if e.zba {
		e.a.AddUW(enc.Scratch0, idx, enc.Zero)
	} else {
		e.a.ZeroExtend32(enc.Scratch0, idx)
	}
	if nd.Imm32 != 0 {
		e.a.Constant64(enc.Scratch1, int64(uint64(nd.Imm32)))
		e.a.Add(enc.Scratch0, enc.Scratch0, enc.Scratch1)
	}
	if !e.elideBounds {
		// end = ea + accessBytes; trap if end < ea (overflow) || memSize < end.
		e.a.Addi(enc.Scratch1, enc.Scratch0, int32(accessBytes))
		// Note: BranchLong clobbers Scratch1! Keep end in Scratch0 or check directly:
		// ea <= memSize - accessBytes (after checking memSize >= accessBytes).
		// Simpler: check ea + accessBytes > memSize using Scratch0 (ea) without
		// clobbering Scratch0: since accessBytes <= 8, compute end in Scratch0,
		// check end > memSize -> trap, then subtract accessBytes before adding memBase!
		e.a.Addi(enc.Scratch0, enc.Scratch0, int32(accessBytes))
		e.addTrap(TrapMemoryBounds, e.a.BranchLong(enc.LTU, rvMemSizeReg, enc.Scratch0))
		e.a.Addi(enc.Scratch0, enc.Scratch0, -int32(accessBytes))
	}
	e.a.Add(enc.Scratch0, rvMemBaseReg, enc.Scratch0)
	return enc.Scratch0, 0
}

func (e *t2RV64Emitter) emitLoad(nd *t2.Node) {
	mk := nd.MemKind()
	sz := t2.MemSizeBytes(mk)
	base, off := e.resolveMemAddr(nd, sz)
	switch mk {
	case t2.MemF32:
		dst := e.destFP(nd)
		e.a.Flw(dst, base, off)
		e.storeNodeFP(nd, dst)
	case t2.MemF64:
		dst := e.destFP(nd)
		e.a.Fld(dst, base, off)
		e.storeNodeFP(nd, dst)
	default:
		dst := e.destGP(nd)
		switch mk {
		case t2.MemI8S:
			e.a.Lb(dst, base, off)
		case t2.MemI8U:
			e.a.Lbu(dst, base, off)
		case t2.MemI16S:
			e.a.Lh(dst, base, off)
		case t2.MemI16U:
			e.a.Lhu(dst, base, off)
		case t2.MemI32:
			e.a.Lwu(dst, base, off)
		case t2.MemI32S:
			e.a.Lw(dst, base, off)
		case t2.MemI32U:
			e.a.Lwu(dst, base, off)
		case t2.MemI64:
			e.a.Ld(dst, base, off)
		}
		e.storeNodeGP(nd, dst)
	}
}

func (e *t2RV64Emitter) emitStore(nd *t2.Node) {
	mk := nd.MemKind()
	sz := t2.MemSizeBytes(mk)
	base, off := e.resolveMemAddr(nd, sz)
	switch mk {
	case t2.MemF32:
		val := e.readValFP(nd.Arg1, rvFPScratch0)
		e.a.Fsw(val, base, off)
	case t2.MemF64:
		val := e.readValFP(nd.Arg1, rvFPScratch0)
		e.a.Fsd(val, base, off)
	default:
		val := e.readValGP(nd.Arg1, enc.Scratch1)
		switch mk {
		case t2.MemI8S, t2.MemI8U:
			e.a.Sb(val, base, off)
		case t2.MemI16S, t2.MemI16U:
			e.a.Sh(val, base, off)
		case t2.MemI32, t2.MemI32S, t2.MemI32U:
			e.a.Sw(val, base, off)
		case t2.MemI64:
			e.a.Sd(val, base, off)
		}
	}
}

// emitEdgePhiMoves resolves parallel phi moves along edge (predBid -> succBid)
// using shared.ResolveRegMoves for cycle-safe register-to-register transfers.
func (e *t2RV64Emitter) emitEdgePhiMoves(predBid, succBid uint16) {
	sb := &e.ir.Blocks[succBid]
	type regPair struct {
		dst, src uint8
	}
	var gpMoves []regPair
	var fpMoves []regPair
	type spillCopy struct {
		src uint16
		dst *t2.Node
	}
	var gpMem []spillCopy
	var fpMem []spillCopy

	for _, nid := range sb.Nodes {
		nd := &e.ir.Nodes[nid]
		if nd.Dead || nd.Op != t2.OpPhi {
			continue
		}
		pd := e.ir.Phis[nd.Arg0]
		srcID := t2.NoVal
		for i := uint16(0); i < pd.InCount; i++ {
			in := e.ir.PhiInputs[pd.InStart+uint32(i)]
			if in.Pred == predBid {
				srcID = in.Val
				break
			}
		}
		if srcID == t2.NoVal || srcID == nid {
			continue
		}
		srcNd := &e.ir.Nodes[srcID]
		if nd.Typ.IsFloat() {
			if nd.PhysReg != t2.RegNone && !srcNd.Remat && srcNd.PhysReg != t2.RegNone {
				if nd.PhysReg != srcNd.PhysReg {
					fpMoves = append(fpMoves, regPair{dst: uint8(nd.PhysReg), src: uint8(srcNd.PhysReg)})
				}
				if nd.HomeSlot != t2.NoSlot {
					fpMem = append(fpMem, spillCopy{src: nid, dst: nd})
				}
			} else {
				fpMem = append(fpMem, spillCopy{src: srcID, dst: nd})
			}
		} else {
			if nd.PhysReg != t2.RegNone && !srcNd.Remat && srcNd.PhysReg != t2.RegNone {
				if nd.PhysReg != srcNd.PhysReg {
					gpMoves = append(gpMoves, regPair{dst: uint8(nd.PhysReg), src: uint8(srcNd.PhysReg)})
				}
				if nd.HomeSlot != t2.NoSlot {
					gpMem = append(gpMem, spillCopy{src: nid, dst: nd})
				}
			} else {
				gpMem = append(gpMem, spillCopy{src: srcID, dst: nd})
			}
		}
	}

	if len(gpMoves) > 0 {
		shared.ResolveRegMoves(len(gpMoves),
			func(i int) (uint8, uint8) { return gpMoves[i].dst, gpMoves[i].src },
			func(dst, src uint8) { e.a.Addi(enc.Reg(dst), enc.Reg(src), 0) },
			func(a, b uint8) {
				e.a.Addi(enc.Scratch0, enc.Reg(a), 0)
				e.a.Addi(enc.Reg(a), enc.Reg(b), 0)
				e.a.Addi(enc.Reg(b), enc.Scratch0, 0)
			},
		)
	}
	for _, mc := range gpMem {
		r := e.readValGP(mc.src, enc.Scratch0)
		e.storeNodeGP(mc.dst, r)
	}
	if len(fpMoves) > 0 {
		shared.ResolveRegMoves(len(fpMoves),
			func(i int) (uint8, uint8) { return fpMoves[i].dst, fpMoves[i].src },
			func(dst, src uint8) { e.a.FsgnjD(enc.FReg(dst), enc.FReg(src), enc.FReg(src)) },
			func(a, b uint8) {
				e.a.FsgnjD(rvFPScratch0, enc.FReg(a), enc.FReg(a))
				e.a.FsgnjD(enc.FReg(a), enc.FReg(b), enc.FReg(b))
				e.a.FsgnjD(enc.FReg(b), rvFPScratch0, rvFPScratch0)
			},
		)
	}
	for _, mc := range fpMem {
		r := e.readValFP(mc.src, rvFPScratch0)
		e.storeNodeFP(mc.dst, r)
	}
}

func (e *t2RV64Emitter) jumpTo(target uint16) {
	e.patches = append(e.patches, t2RV64Patch{site: e.a.JumpLong(false), target: target})
}

func (e *t2RV64Emitter) emitTerm(bid uint16, b *t2.Block, nextBid uint16) {
	switch b.Term {
	case t2.TermJump:
		e.emitEdgePhiMoves(bid, b.Succ0)
		if b.Succ0 != nextBid {
			e.jumpTo(b.Succ0)
		}

	case t2.TermBranch:
		cond := e.readValGP(b.TermCond, enc.Scratch0)
		e.a.ZeroExtend32(enc.Scratch0, cond)
		// Branch to false-edge thunk if cond == 0, else execute true-edge phi moves & jump.
		toFalse := e.a.BranchLong(enc.EQ, enc.Scratch0, enc.Zero)
		e.emitEdgePhiMoves(bid, b.Succ0)
		e.jumpTo(b.Succ0)
		if err := e.a.PatchLong(toFalse, int64(e.a.Len())); err != nil {
			e.err = err
		}
		e.emitEdgePhiMoves(bid, b.Succ1)
		if b.Succ1 != nextBid {
			e.jumpTo(b.Succ1)
		}

	case t2.TermBrTable:
		idx := e.readValGP(b.TermCond, enc.Scratch0)
		e.a.ZeroExtend32(enc.Scratch0, idx)
		for i := uint32(0); i < b.TableCount; i++ {
			target := e.ir.TableTargets[b.TableStart+i]
			e.a.Constant64(enc.Scratch1, int64(i))
			skip := e.a.BranchLong(enc.NE, enc.Scratch0, enc.Scratch1)
			e.emitEdgePhiMoves(bid, target)
			e.jumpTo(target)
			if err := e.a.PatchLong(skip, int64(e.a.Len())); err != nil {
				e.err = err
			}
		}
		e.emitEdgePhiMoves(bid, b.Succ0)
		if b.Succ0 != nextBid {
			e.jumpTo(b.Succ0)
		}

	case t2.TermReturn:
		if b.TermCond != t2.NoVal && len(e.ft.Results) == 1 {
			e.a.Ld(enc.Scratch1, enc.SP, 8) // saved result arena ptr
			resNd := &e.ir.Nodes[b.TermCond]
			if resNd.Typ.IsFloat() {
				fr := e.readValFP(b.TermCond, rvFPScratch0)
				if resNd.Typ == t2.MtF32 {
					e.a.Fsw(fr, enc.Scratch1, 0)
				} else {
					e.a.Fsd(fr, enc.Scratch1, 0)
				}
			} else {
				gr := e.readValGP(b.TermCond, enc.Scratch0)
				if resNd.Typ == t2.MtI32 {
					e.a.ZeroExtend32(enc.Scratch0, gr)
					e.a.Sd(enc.Scratch0, enc.Scratch1, 0)
				} else {
					e.a.Sd(gr, enc.Scratch1, 0)
				}
			}
		}
		e.retSites = append(e.retSites, e.a.JumpLong(false))

	case t2.TermTrap:
		e.addTrap(TrapUnreachable, e.a.JumpLong(false))
	}
}
