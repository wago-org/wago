// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
)

type v6PICInst struct {
	op   byte
	sub  uint32
	imm1 uint32
	imm2 uint32
	sval int64
}

type v6PICCand struct {
	globalIdx uint32
	insts     []v6PICInst
}

// collectV6PICCands gathers all local functions structurally matching `canon`
// when every such function is a small pure leaf expression (<= 8 targets,
// <= 16 ops, no locals/calls/branches) and the module is closed-world.
func (f *fn) collectV6PICCands(typeIdx uint32, ft *wasm.CompType, canon uint64) ([8]v6PICCand, int, bool) {
	var cands [8]v6PICCand
	if len(ft.Results) != 1 || len(ft.Params) == 0 || len(ft.Params) > 3 {
		return cands, 0, false
	}
	resMT := mtOf(ft.Results[0])
	if resMT != mtI32 && resMT != mtI64 {
		return cands, 0, false
	}
	for _, pt := range ft.Params {
		pmt := mtOf(pt)
		if pmt != mtI32 && pmt != mtI64 {
			return cands, 0, false
		}
	}
	// If typeIdx is non-final and has subtypes, bail so we never misclassify a
	// subtype funcref on the miss path.
	if st, ok := f.m.TypeSubType(typeIdx); ok && !st.Final {
		if subs, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx); len(subs) > 0 {
			return cands, 0, false
		}
	}
	// Closed-world check: no imported functions/tables/globals and no exported
	// function taking a ref parameter that could supply a foreign funcref.
	if !f.moduleHasOnlyLocalFuncRefs() {
		return cands, 0, false
	}

	// Collect the set of local functions that can ever be referenced as a funcref
	// (by Wasm validation, every `ref.func x` in code must be declared in an
	// element segment, global initializer, or table initializer). Functions that
	// are never referenced as funcrefs (such as the exported driver `run`) cannot
	// be targets of `call_indirect` or `call_ref`.
	nFuncs := len(f.m.FuncTypes)
	refFuncs := make([]bool, nFuncs)
	markExprRefFuncs := func(e wasm.Expr) bool {
		if len(e.BodyBytes) == 0 && len(e.Instrs) == 0 {
			return true
		}
		if len(e.Instrs) != 0 {
			for _, in := range e.Instrs {
				if in.Kind == wasm.InstrRefFunc {
					idx := int(in.Index)
					if idx >= 0 && idx < nFuncs {
						refFuncs[idx] = true
					}
				}
			}
			return true
		}
		sr := wasm.NewReader(e.BodyBytes)
		for sr.HasNext() {
			op, err := sr.Byte()
			if err != nil {
				return false
			}
			switch op {
			case 0x0b: // end
				return true
			case 0xd2: // ref.func
				idx, err := sr.U32()
				if err != nil {
					return false
				}
				if int(idx) < nFuncs {
					refFuncs[idx] = true
				}
			case 0xd0: // ref.null heaptype
				if _, err := sr.I64(); err != nil {
					return false
				}
			case 0x23: // global.get
				if _, err := sr.U32(); err != nil {
					return false
				}
			case 0x41: // i32.const
				if _, err := sr.I32(); err != nil {
					return false
				}
			case 0x42: // i64.const
				if _, err := sr.I64(); err != nil {
					return false
				}
			case 0x43: // f32.const
				if _, err := sr.Bytes(4); err != nil {
					return false
				}
			case 0x44: // f64.const
				if _, err := sr.Bytes(8); err != nil {
					return false
				}
			case 0x6a, 0x6b, 0x6c, 0x7c, 0x7d, 0x7e: // i32/i64 add,sub,mul
			case 0xfb:
				sub, err := sr.U32()
				if err != nil {
					return false
				}
				switch sub {
				case 0, 1, 6, 7: // struct.new, struct.new_default, array.new, array.new_default
					if _, err := sr.U32(); err != nil {
						return false
					}
				case 8: // array.new_fixed typeIdx count
					if _, err := sr.U32(); err != nil {
						return false
					}
					if _, err := sr.U32(); err != nil {
						return false
					}
				case 26, 27, 28: // any.convert_extern, extern.convert_any, ref.i31
				default:
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	allReferenced := false
	for _, el := range f.m.Elements {
		if el.Kind.Kind == wasm.ElemFuncs {
			for _, fi := range el.Kind.Funcs {
				if int(fi) < nFuncs {
					refFuncs[fi] = true
				}
			}
		} else {
			for _, ex := range el.Kind.Exprs {
				if !markExprRefFuncs(ex) {
					allReferenced = true
					break
				}
			}
		}
		if allReferenced {
			break
		}
	}
	if !allReferenced {
		for _, g := range f.m.Globals {
			if !markExprRefFuncs(g.Init) {
				allReferenced = true
				break
			}
		}
	}
	if !allReferenced {
		for _, t := range f.m.Tables {
			if t.Init != nil && !markExprRefFuncs(*t.Init) {
				allReferenced = true
				break
			}
		}
	}
	if !allReferenced {
		// In the Wasm spec, exported functions are implicitly in C.refs and may
		// be referenced by `ref.func` in code bodies without an elem/global/table decl.
		for _, exp := range f.m.Exports {
			if exp.Index.Kind == wasm.ExternFunc && int(exp.Index.Index) < nFuncs {
				refFuncs[exp.Index.Index] = true
			}
		}
	}

	nCands := 0
	for localIdx, fTypeIdx := range f.m.FuncTypes {
		if !allReferenced && !refFuncs[localIdx] {
			continue
		}
		k, ok := f.m.StructuralTypeKeyChecked(fTypeIdx.Index)
		if !ok || k != canon {
			continue
		}
		if nCands >= len(cands) || localIdx >= len(f.m.Code) {
			return cands, 0, false
		}
		code := &f.m.Code[localIdx]
		if len(code.Locals.Runs) != 0 {
			return cands, 0, false
		}
		insts, ok := f.parseV6PICLeafBody(code.BodyBytes, len(ft.Params))
		if !ok {
			return cands, 0, false
		}
		cands[nCands] = v6PICCand{
			globalIdx: uint32(localIdx),
			insts:     insts,
		}
		nCands++
	}
	if nCands == 0 {
		return cands, 0, false
	}
	return cands, nCands, true
}

func (f *fn) emitV6PICDispatch(cands []v6PICCand, baseReg Reg, argRegs []Reg, resReg Reg, missTrap uint32) {
	// Pre-allocate all temporary GP registers UNCONDITIONALLY BEFORE the branch
	// chain so no candidate branch can emit a conditional spill/eviction that
	// corrupts sibling branches' register/local state.
	var scratch [4]Reg
	for i := range scratch {
		scratch[i] = f.allocReg(0)
		f.pinned = f.pinned.add(scratch[i])
	}
	defer func() {
		for i := len(scratch) - 1; i >= 0; i-- {
			f.pinned = f.pinned.remove(scratch[i])
			f.release(scratch[i])
		}
	}()

	var doneBranches [8]int
	nDone := 0
	for ci := range cands {
		c := &cands[ci]
		wantOff := uint64(c.globalIdx+1) * uint64(runtime.FuncRefDescBytes)
		if wantOff <= 0xFFF {
			f.a.CmpImm64(baseReg, uint32(wantOff))
		} else {
			f.a.MovImm64(X16, wantOff)
			f.cmpRR(baseReg, X16, true)
		}
		nextBranch := f.a.Bcond(condNE)

		if !f.emitV6PICLeafBody(c.insts, argRegs, resReg, scratch[:]) {
			f.trapAlways(missTrap)
		}
		doneBranches[nDone] = f.a.Branch()
		nDone++
		f.patchBranch19(nextBranch, f.a.Len())
	}
	f.trapAlways(missTrap)

	donePC := f.a.Len()
	for i := 0; i < nDone; i++ {
		f.patchBranch26(doneBranches[i], donePC)
	}
}

// tryEmitV6CallRefPIC emits a zero-spill polymorphic inline cache (PIC) for
// `call_ref typeIdx` when all module functions of structurally equivalent type
// are small pure leaf expressions (<= 8 targets, <= 16 ops, no calls/branches).
func (f *fn) tryEmitV6CallRefPIC(typeIdx uint32, ft *wasm.CompType, canon uint64) bool {
	cands, nCands, ok := f.collectV6PICCands(typeIdx, ft, canon)
	if !ok {
		return false
	}
	resMT := mtOf(ft.Results[0])
	pCount := len(ft.Params)
	var argRegs [3]Reg
	var argOwned [3]bool
	f.materializePendingTraps()
	refReg := f.materialize(f.popValue())
	f.pinned = f.pinned.add(refReg)
	for i := pCount - 1; i >= 0; i-- {
		r, owned := f.materializeRead(f.popValue())
		argRegs[i] = r
		argOwned[i] = owned
		f.pinned = f.pinned.add(r)
	}
	resReg := f.allocReg(0)
	f.pinned = f.pinned.add(resReg)
	baseReg := f.allocReg(0)
	f.pinned = f.pinned.add(baseReg)

	// Guard against null funcref and compute delta = ref - funcRefDescBase.
	f.trapIfZero(refReg, true, true, trapIndirectOOB)
	f.ld64(baseReg, linMemReg, -int32(offFuncRefDescPtr))
	f.a.Sub64(baseReg, refReg, baseReg)

	f.emitV6PICDispatch(cands[:nCands], baseReg, argRegs[:pCount], resReg, trapIndirectOOB)

	f.pinned = f.pinned.remove(baseReg)
	f.release(baseReg)
	for i := 0; i < pCount; i++ {
		f.pinned = f.pinned.remove(argRegs[i])
		if argOwned[i] {
			f.release(argRegs[i])
		}
	}
	f.pinned = f.pinned.remove(refReg)
	f.release(refReg)
	f.pinned = f.pinned.remove(resReg)
	f.pushReg(resReg, resMT)
	f.stats.peep("gc-v6-call-ref-pic")
	return true
}

// tryEmitV6CallIndirectPIC emits the same zero-spill inline PIC for closed-world
// `call_indirect typeIdx tableIdx` sites whose matching local functions are all
// small pure leaf expressions. Each table entry stores its canonical funcref
// descriptor address at `+8 + TableEntryRefSlotOffset`, so dispatch avoids
// indirect branches, callee frames, and register spills completely.
func (f *fn) tryEmitV6CallIndirectPIC(typeIdx, tableIdx uint32, ft *wasm.CompType, canon uint64) bool {
	cands, nCands, ok := f.collectV6PICCands(typeIdx, ft, canon)
	if !ok {
		return false
	}
	resMT := mtOf(ft.Results[0])
	pCount := len(ft.Params)
	var argRegs [3]Reg
	var argOwned [3]bool
	f.materializePendingTraps()
	idxReg := f.materialize(f.popValue())
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	for i := pCount - 1; i >= 0; i-- {
		r, owned := f.materializeRead(f.popValue())
		argRegs[i] = r
		argOwned[i] = owned
		f.pinned = f.pinned.add(r)
	}
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)
	ln := f.allocReg(0)
	f.ld32(ln, tbl, 0)
	f.cmpRR(idxReg, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB)

	// entry = tbl + (idx << 5); refSlot = [entry + 8 + TableEntryRefSlotOffset]
	f.a.AddShifted(idxReg, tbl, idxReg, 5, false)
	f.pinned = f.pinned.remove(tbl)
	f.release(tbl)

	refReg := idxReg
	f.ld64(refReg, idxReg, 8+runtime.TableEntryRefSlotOffset)
	f.trapIfZero(refReg, true, true, trapIndirectOOB)

	resReg := f.allocReg(0)
	f.pinned = f.pinned.add(resReg)
	baseReg := f.allocReg(0)
	f.pinned = f.pinned.add(baseReg)

	f.ld64(baseReg, linMemReg, -int32(offFuncRefDescPtr))
	f.a.Sub64(baseReg, refReg, baseReg)

	f.emitV6PICDispatch(cands[:nCands], baseReg, argRegs[:pCount], resReg, trapIndirectSig)

	f.pinned = f.pinned.remove(baseReg)
	f.release(baseReg)
	for i := 0; i < pCount; i++ {
		f.pinned = f.pinned.remove(argRegs[i])
		if argOwned[i] {
			f.release(argRegs[i])
		}
	}
	f.pinned = f.pinned.remove(refReg)
	f.release(refReg)
	f.pinned = f.pinned.remove(resReg)
	f.pushReg(resReg, resMT)
	f.stats.peep("gc-v6-call-indirect-pic")
	return true
}

func (f *fn) parseV6PICLeafBody(body []byte, nParams int) ([]v6PICInst, bool) {
	sr := wasm.NewReader(body)
	var out [16]v6PICInst
	n := 0
	depth := 0
	for sr.HasNext() {
		op, err := sr.Byte()
		if err != nil {
			return nil, false
		}
		if op == 0x0b { // end
			break
		}
		if n >= len(out) {
			return nil, false
		}
		switch op {
		case 0x20: // local.get
			idx, err := sr.U32()
			if err != nil || int(idx) >= nParams {
				return nil, false
			}
			out[n] = v6PICInst{op: op, imm1: idx}
			n++
			depth++
		case 0x41: // i32.const
			v, err := sr.I32()
			if err != nil {
				return nil, false
			}
			out[n] = v6PICInst{op: op, sval: int64(v)}
			n++
			depth++
		case 0x42: // i64.const
			v, err := sr.I64()
			if err != nil {
				return nil, false
			}
			out[n] = v6PICInst{op: op, sval: v}
			n++
			depth++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, // i32 add,sub,mul,and,or,xor,shl,shr_s,shr_u
			0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88: // i64 add,sub,mul,and,or,xor,shl,shr_s,shr_u
			if depth < 2 {
				return nil, false
			}
			out[n] = v6PICInst{op: op}
			n++
			depth--
		case 0xfb: // GC prefix
			if !f.gcDisableLegacyHandleCast {
				return nil, false
			}
			sub, err := sr.U32()
			if err != nil || sub != 0x02 { // struct.get only
				return nil, false
			}
			tidx, err := sr.U32()
			if err != nil {
				return nil, false
			}
			fidx, err := sr.U32()
			if err != nil {
				return nil, false
			}
			if depth < 1 {
				return nil, false
			}
			off, kind, ok := f.v6StructFieldOffset(tidx, fidx)
			if !ok {
				return nil, false
			}
			// Ensure offset is directly encodable by a single ARM64 LDR W/X imm12.
			if kind == v6types.StorageI32 {
				if off > 0xfff*4 || off%4 != 0 {
					return nil, false
				}
			} else if kind == v6types.StorageI64 {
				if off > 0xfff*8 || off%8 != 0 {
					return nil, false
				}
			} else {
				return nil, false
			}
			out[n] = v6PICInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
			n++
		default:
			return nil, false
		}
		if depth > 4 {
			return nil, false
		}
	}
	if n == 0 || depth != 1 {
		return nil, false
	}
	res := make([]v6PICInst, n)
	copy(res, out[:n])
	return res, true
}

func (f *fn) emitV6PICLeafBody(insts []v6PICInst, argRegs []Reg, resReg Reg, scratch []Reg) bool {
	// Tiny expression stack of depth <= 4 tracking both registers and deferred constants.
	var stk [4]Reg
	var stkOwned [4]bool
	var stkIsConst [4]bool
	var stkConst [4]int64
	sp := 0
	var usedScratch uint8
	releaseIf := func(r Reg, owned bool) {
		if !owned {
			return
		}
		for i, sr := range scratch {
			if sr == r {
				usedScratch &^= 1 << uint(i)
				return
			}
		}
	}
	allocTmp := func() Reg {
		for i, sr := range scratch {
			if usedScratch&(1<<uint(i)) == 0 {
				usedScratch |= 1 << uint(i)
				return sr
			}
		}
		panic("v6 PIC leaf exceeded 4 pre-allocated scratch regs")
	}
	popReg := func(wide bool) (Reg, bool) {
		sp--
		if stkIsConst[sp] {
			r := allocTmp()
			if wide {
				f.a.MovImm64(r, uint64(stkConst[sp]))
			} else {
				f.a.MovImm32(r, int32(stkConst[sp]))
			}
			return r, true
		}
		return stk[sp], stkOwned[sp]
	}
	for idx, ins := range insts {
		isLast := idx == len(insts)-1
		switch ins.op {
		case 0x20: // local.get
			r := argRegs[ins.imm1]
			stkIsConst[sp] = false
			if isLast {
				f.a.MovReg64(resReg, r)
				stk[sp], stkOwned[sp] = resReg, false
			} else {
				stk[sp], stkOwned[sp] = r, false
			}
			sp++
		case 0x41: // i32.const
			if isLast {
				f.a.MovImm32(resReg, int32(ins.sval))
				stk[sp], stkOwned[sp], stkIsConst[sp] = resReg, false, false
			} else {
				stkIsConst[sp], stkConst[sp] = true, ins.sval
			}
			sp++
		case 0x42: // i64.const
			if isLast {
				f.a.MovImm64(resReg, uint64(ins.sval))
				stk[sp], stkOwned[sp], stkIsConst[sp] = resReg, false, false
			} else {
				stkIsConst[sp], stkConst[sp] = true, ins.sval
			}
			sp++
		case 0xfb: // struct.get (offset < 64 KiB -> guard page handles null!)
			ref, refOwned := popReg(true)
			off, kind, _ := f.v6StructFieldOffset(ins.imm1, ins.imm2)
			dst := resReg
			owned := false
			if !isLast {
				if refOwned {
					dst, owned = ref, true
					refOwned = false
				} else {
					dst = allocTmp()
					owned = true
				}
			}
			if !f.guardMode {
				f.trapIfZero(ref, true, true, trapNullReference)
			}
			f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
			if kind == v6types.StorageI64 {
				f.ld64(dst, X16, int32(off))
			} else {
				f.ld32(dst, X16, int32(off))
			}
			releaseIf(ref, refOwned)
			stk[sp], stkOwned[sp], stkIsConst[sp] = dst, owned, false
			sp++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76,
			0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88:
			wide := ins.op >= 0x7c
			// Immediate fast path when RHS is a small constant (eliminates mov + reg op!).
			if stkIsConst[sp-1] && !wide {
				cv := stkConst[sp-1]
				if (ins.op == 0x6a || ins.op == 0x6b) && cv >= 0 && cv <= 4095 {
					sp--
					lhs, lhsOwned := popReg(false)
					dst := resReg
					owned := false
					if !isLast {
						if lhsOwned {
							dst, owned = lhs, true
							lhsOwned = false
						} else {
							dst = allocTmp()
							owned = true
						}
					}
					if ins.op == 0x6a {
						f.a.AddImm32(dst, lhs, uint32(cv))
					} else {
						f.a.SubImm32(dst, lhs, uint32(cv))
					}
					releaseIf(lhs, lhsOwned)
					stk[sp], stkOwned[sp], stkIsConst[sp] = dst, owned, false
					sp++
					continue
				}
				if ins.op == 0x74 || ins.op == 0x75 || ins.op == 0x76 {
					sh := uint8(cv & 31)
					sp--
					lhs, lhsOwned := popReg(false)
					dst := resReg
					owned := false
					if !isLast {
						if lhsOwned {
							dst, owned = lhs, true
							lhsOwned = false
						} else {
							dst = allocTmp()
							owned = true
						}
					}
					switch ins.op {
					case 0x74:
						f.a.LslImm(dst, lhs, sh, true)
					case 0x75:
						f.a.AsrImm(dst, lhs, sh, true)
					case 0x76:
						f.a.LsrImm(dst, lhs, sh, true)
					}
					releaseIf(lhs, lhsOwned)
					stk[sp], stkOwned[sp], stkIsConst[sp] = dst, owned, false
					sp++
					continue
				}
			}
			rhs, rhsOwned := popReg(wide)
			lhs, lhsOwned := popReg(wide)
			dst := resReg
			owned := false
			if !isLast {
				if lhsOwned {
					dst, owned = lhs, true
					lhsOwned = false
				} else if rhsOwned {
					dst, owned = rhs, true
					rhsOwned = false
				} else {
					dst = allocTmp()
					owned = true
				}
			}
			switch ins.op {
			case 0x6a:
				f.a.Add32(dst, lhs, rhs)
			case 0x6b:
				f.a.Sub32(dst, lhs, rhs)
			case 0x6c:
				f.a.Mul32(dst, lhs, rhs)
			case 0x71:
				f.a.And32(dst, lhs, rhs)
			case 0x72:
				f.a.Orr32(dst, lhs, rhs)
			case 0x73:
				f.a.Eor32(dst, lhs, rhs)
			case 0x74:
				f.a.Lslv32(dst, lhs, rhs)
			case 0x75:
				f.a.Asrv32(dst, lhs, rhs)
			case 0x76:
				f.a.Lsrv32(dst, lhs, rhs)
			case 0x7c:
				f.a.Add64(dst, lhs, rhs)
			case 0x7d:
				f.a.Sub64(dst, lhs, rhs)
			case 0x7e:
				f.a.Mul64(dst, lhs, rhs)
			case 0x83:
				f.a.And64(dst, lhs, rhs)
			case 0x84:
				f.a.Orr64(dst, lhs, rhs)
			case 0x85:
				f.a.Eor64(dst, lhs, rhs)
			case 0x86:
				f.a.Lslv64(dst, lhs, rhs)
			case 0x87:
				f.a.Asrv64(dst, lhs, rhs)
			case 0x88:
				f.a.Lsrv64(dst, lhs, rhs)
			}
			releaseIf(lhs, lhsOwned)
			releaseIf(rhs, rhsOwned)
			stk[sp], stkOwned[sp], stkIsConst[sp] = dst, owned, false
			sp++
		}
	}
	if sp == 1 {
		if stkIsConst[0] {
			f.a.MovImm64(resReg, uint64(stkConst[0]))
		} else if stk[0] != resReg {
			f.a.MovReg64(resReg, stk[0])
			releaseIf(stk[0], stkOwned[0])
		}
	}
	return true
}
