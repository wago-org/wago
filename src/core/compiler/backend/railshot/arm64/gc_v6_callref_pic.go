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

// tryEmitV6CallRefPIC emits a zero-spill polymorphic inline cache (PIC) for
// `call_ref typeIdx` when all module functions of structurally equivalent type
// are small pure leaf expressions (<= 4 targets, <= 16 ops, no calls/branches).
//
// On arm64, each local funcref descriptor sits at `funcRefDescBase + (idx+1)*40`,
// so dispatch is a single `SUB + CMP` per candidate with zero stack flush, zero
// register spill/reload, and zero indirect branch.
func (f *fn) tryEmitV6CallRefPIC(typeIdx uint32, ft *wasm.CompType, canon uint64) bool {
	if !f.gcDisableLegacyHandleCast || len(ft.Results) != 1 || len(ft.Params) == 0 || len(ft.Params) > 3 {
		return false
	}
	resMT := mtOf(ft.Results[0])
	if resMT != mtI32 && resMT != mtI64 {
		return false
	}
	for _, pt := range ft.Params {
		pmt := mtOf(pt)
		if pmt != mtI32 && pmt != mtI64 {
			return false
		}
	}
	// Closed-world check: no imported functions/tables/globals and no exported
	// function taking a funcref/table-injected parameter that could supply a
	// foreign funcref of this signature.
	if f.m.ImportedFuncCount() != 0 || f.m.ImportedTableCount() != 0 || f.m.ImportedGlobalCount() != 0 {
		return false
	}
	for _, exp := range f.m.Exports {
		if exp.Index.Kind != wasm.ExternFunc {
			continue
		}
		eIdx := int(exp.Index.Index)
		if eIdx >= len(f.m.FuncTypes) {
			continue
		}
		if eft, ok := f.m.TypeFunc(f.m.FuncTypes[eIdx].Index); ok {
			for _, pt := range eft.Params {
				if pt.Kind() == wasm.ValRef {
					return false
				}
			}
		}
	}

	// Collect all local functions whose signature structurally matches `canon`.
	var cands [4]v6PICCand
	nCands := 0
	for localIdx, fTypeIdx := range f.m.FuncTypes {
		k, ok := f.m.StructuralTypeKeyChecked(fTypeIdx.Index)
		if !ok || k != canon {
			continue
		}
		if nCands >= len(cands) || localIdx >= len(f.m.Code) {
			return false
		}
		code := &f.m.Code[localIdx]
		if len(code.Locals.Runs) != 0 {
			return false
		}
		insts, ok := f.parseV6PICLeafBody(code.BodyBytes, len(ft.Params))
		if !ok {
			return false
		}
		cands[nCands] = v6PICCand{
			globalIdx: uint32(localIdx),
			insts:     insts,
		}
		nCands++
	}
	if nCands == 0 {
		return false
	}

	// Allocate registers for ref, params, and result without flushing the stack!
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

	var doneBranches [4]int
	nDone := 0
	for ci := 0; ci < nCands; ci++ {
		c := &cands[ci]
		wantOff := uint64(c.globalIdx+1) * uint64(runtime.FuncRefDescBytes)
		f.a.MovImm64(X16, wantOff)
		f.cmpRR(baseReg, X16, true)
		nextBranch := f.a.Bcond(condNE)

		if !f.emitV6PICLeafBody(c.insts, argRegs[:pCount], resReg) {
			// Should not happen since parseV6PICLeafBody validated every op.
			f.trapAlways(trapIndirectOOB)
		}
		if ci < nCands-1 {
			doneBranches[nDone] = f.a.Branch()
			nDone++
		} else {
			doneBranches[nDone] = f.a.Branch()
			nDone++
		}
		f.patchBranch19(nextBranch, f.a.Len())
	}
	// Miss path: unreachable for valid closed-world funcrefs; trap cleanly.
	f.trapAlways(trapIndirectOOB)

	donePC := f.a.Len()
	for i := 0; i < nDone; i++ {
		f.patchBranch26(doneBranches[i], donePC)
	}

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
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, // i32 add,sub,mul,and,or,xor,shl
			0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85: // i64 add,sub,mul,and,or,xor
			if depth < 2 {
				return nil, false
			}
			out[n] = v6PICInst{op: op}
			n++
			depth--
		case 0xfb: // GC prefix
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
			if !ok || off >= 65536 || (kind != v6types.StorageI32 && kind != v6types.StorageI64) {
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

func (f *fn) emitV6PICLeafBody(insts []v6PICInst, argRegs []Reg, resReg Reg) bool {
	// Tiny expression stack of depth <= 4 using scratch GP regs.
	var stk [4]Reg
	var stkOwned [4]bool
	sp := 0
	pop := func() (Reg, bool) {
		sp--
		return stk[sp], stkOwned[sp]
	}
	releaseIf := func(r Reg, owned bool) {
		if owned {
			f.pinned = f.pinned.remove(r)
			f.release(r)
		}
	}
	allocTmp := func() Reg {
		r := f.allocReg(0)
		f.pinned = f.pinned.add(r)
		return r
	}
	for idx, ins := range insts {
		isLast := idx == len(insts)-1
		switch ins.op {
		case 0x20: // local.get
			r := argRegs[ins.imm1]
			if isLast {
				f.a.MovReg64(resReg, r)
				stk[sp], stkOwned[sp] = resReg, false
			} else {
				stk[sp], stkOwned[sp] = r, false
			}
			sp++
		case 0x41: // i32.const
			dst := resReg
			owned := false
			if !isLast {
				dst = allocTmp()
				owned = true
			}
			f.a.MovImm32(dst, int32(ins.sval))
			stk[sp], stkOwned[sp] = dst, owned
			sp++
		case 0x42: // i64.const
			dst := resReg
			owned := false
			if !isLast {
				dst = allocTmp()
				owned = true
			}
			f.a.MovImm64(dst, uint64(ins.sval))
			stk[sp], stkOwned[sp] = dst, owned
			sp++
		case 0xfb: // struct.get (offset < 64 KiB -> guard page handles null!)
			ref, refOwned := pop()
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
			f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
			if kind == v6types.StorageI64 {
				f.ld64(dst, X16, int32(off))
			} else {
				f.ld32(dst, X16, int32(off))
			}
			releaseIf(ref, refOwned)
			stk[sp], stkOwned[sp] = dst, owned
			sp++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74,
			0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85:
			rhs, rhsOwned := pop()
			lhs, lhsOwned := pop()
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
			}
			releaseIf(lhs, lhsOwned)
			releaseIf(rhs, rhsOwned)
			stk[sp], stkOwned[sp] = dst, owned
			sp++
		}
	}
	if sp == 1 && stk[0] != resReg {
		f.a.MovReg64(resReg, stk[0])
		releaseIf(stk[0], stkOwned[0])
	}
	return true
}
