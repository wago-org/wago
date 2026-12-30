// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	v6gc "github.com/wago-org/wago/internal/gc"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type zColdEmitter struct{ *irEmitter }

//go:noinline
func (e *zColdEmitter) emitNodeCold(nid uint16, nd *irNode) {
	a := e.f.a
	switch nd.Op {
	case irTableGet:
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberFlags()
		rIdx := e.loadGP(nd.Arg0, X1)
		a.MovReg32(X1, rIdx)
		e.f.loadTableDescriptor(X16, nd.Imm32)
		e.f.ld32(X17, X16, 0)
		a.CmpReg64(X1, X17)
		e.f.trapIf(condAE, trapTableOOB)
		if nd.Sub&4 != 0 {
			a.AddShifted(X16, X16, X1, 5, false)
			d := e.destGP(nd, X1)
			e.f.ld64(d, X16, 8+runtime.TableEntryRefSlotOffset)
			e.commitGP(nd, d)
		} else {
			a.AddShifted(X16, X16, X1, 3, false)
			d := e.destGP(nd, X1)
			e.f.ld64(d, X16, 8)
			e.commitGP(nd, d)
		}

	case irTableSet:
		e.clobberX16()
		e.clobberScratchGP()
		e.clobberFlags()
		rIdx := e.loadGP(nd.Arg0, X1)
		a.MovReg32(X1, rIdx)
		e.f.loadTableDescriptor(X16, nd.Imm32)
		e.f.ld32(X17, X16, 0)
		a.CmpReg64(X1, X17)
		e.f.trapIf(condAE, trapTableOOB)
		if nd.Sub&4 != 0 {
			a.AddShifted(X1, X16, X1, 5, false)
			e.f.leaDisp(X1, X1, 8, true)
			rVal := e.loadGP(nd.Arg1, X16)
			nullBr := a.Cbz64(rVal)
			e.f.ld64(X17, rVal, runtime.TableEntryCodePtrOffset)
			e.f.trapIfZero(X17, true, true, trapIndirectOOB)
			e.f.st64(X1, 0, X17)
			e.f.ld64(X17, rVal, 8)
			e.f.st64(X1, 8, X17)
			e.f.ld64(X17, rVal, 16)
			e.f.st64(X1, 16, X17)
			e.f.ld64(X17, rVal, 24)
			e.f.st64(X1, 24, X17)
			doneBr := a.Branch()
			e.f.patchBranch19(nullBr, a.Len())
			a.StpOffset(a64.XZR, a64.XZR, X1, 0)
			a.StpOffset(a64.XZR, a64.XZR, X1, 16)
			e.f.patchBranch26(doneBr, a.Len())
			e.clobberX16()
			e.clobberScratchGP()
			return
		}
		a.AddShifted(X1, X16, X1, 3, false)
		e.f.leaDisp(X1, X1, 8, true)
		if nd.Sub&2 != 0 {
			e.f.emitV6GlobalSetBarrier(X1)
		}
		vNd := &e.ir.Nodes[nd.Arg1]
		var rVal Reg
		if vNd.Op.IsConst() && vNd.Imm64 == 0 {
			rVal = a64.XZR
		} else {
			rVal = e.loadGP(nd.Arg1, X16)
		}
		e.f.st64(X1, 0, rVal)
		e.clobberX16()
		e.clobberScratchGP()

	case irMemGrow:
		e.clobberX16()
		e.clobberFlags()
		rDelta := e.loadGP(nd.Arg0, X0)
		e.clobberScratchGP()
		e.f.ld32(X1, linMemReg, -int32(bdCurPages))
		var zeroDelta, failOverflow, failMax, failPolicy int
		if e.ir.MemAddr64 {
			zeroDelta = a.Cbz64(rDelta)
			a.Adds64(X16, X1, rDelta)
			failOverflow = a.Bcond(a64.CondCS)
			e.f.ld32(X17, linMemReg, -int32(bdMaxPages))
			a.CmpReg64(X16, X17)
			failMax = a.Bcond(a64.CondHI)
		} else {
			zeroDelta = a.Cbz32(rDelta)
			a.Adds32(X16, X1, rDelta)
			failOverflow = a.Bcond(a64.CondCS)
			e.f.ld32(X17, linMemReg, -int32(bdMaxPages))
			a.CmpReg32(X16, X17)
			failMax = a.Bcond(a64.CondHI)
		}
		e.f.ld64(X17, linMemReg, -int32(offMemoryDirPtr))
		noPolicyDir := a.Cbz64(X17)
		e.f.ld32(X17, X17, abi.MemoryDirPolicyMaxPagesOffset)
		noPolicy := a.Cbz32(X17)
		if e.ir.MemAddr64 {
			a.CmpReg64(X16, X17)
		} else {
			a.CmpReg32(X16, X17)
		}
		failPolicy = a.Bcond(a64.CondHI)
		policyDone := a.Len()
		e.f.patchBranch19(noPolicyDir, policyDone)
		e.f.patchBranch19(noPolicy, policyDone)
		e.f.st32(linMemReg, -int32(bdCurPages), X16)
		if pageLog := e.f.memoryPageSizeLog2(0); pageLog != 0 {
			a.LslImm64(X16, X16, pageLog)
		}
		a.SubImm64(X17, linMemReg, uint32(bdCurBytes))
		a.Store64(X16, X17, 0)
		e.f.st32(linMemReg, -8, X16)
		if e.f.memSizeReg != regNone {
			a.MovReg64(e.f.memSizeReg, X16)
		}
		done := a.Branch()
		failOff := a.Len()
		e.f.patchBranch19(failOverflow, failOff)
		e.f.patchBranch19(failMax, failOff)
		e.f.patchBranch19(failPolicy, failOff)
		if e.ir.MemAddr64 {
			a.MovImm64(X1, ^uint64(0))
		} else {
			a.MovImm32(X1, -1)
		}
		endOff := a.Len()
		e.f.patchBranch19(zeroDelta, endOff)
		e.f.patchBranch26(done, endOff)
		d := e.destGP(nd, X1)
		if d != X1 {
			if e.ir.MemAddr64 {
				a.MovReg64(d, X1)
			} else {
				a.MovReg32(d, X1)
			}
		}
		e.commitGP(nd, d)

	case irMemCopy:
		e.emitMemCopy(nd)

	case irMemFill:
		e.emitMemFill(nd)

	case irThrow:
		e.emitThrow(nd)

	case irGCV6Decode:
		d := e.destGP(nd, X1)
		if e.x16DecodeVal != railIRNoVal && e.x16DecodeVal == nd.Arg0 {
			a.MovReg64(d, X16)
		} else {
			rRef := e.loadGP(nd.Arg0, X16)
			a.AddShifted(d, gcCageBaseReg, rRef, 2, false)
		}
		e.commitGP(nd, d)

	case irGCV6AsNonNull:
		rRef := e.loadGP(nd.Arg0, X16)
		if nd.Sub == 0 {
			e.f.trapIfZero(rRef, true, true, trapNullReference)
		}
		d := e.destGP(nd, X1)
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		e.commitGP(nd, d)

	case irGCV6ArrayLen:
		rAddr := e.loadGCV6Base(nd.Arg0)
		d := e.destGP(nd, X1)
		e.f.ld32(d, rAddr, 4)
		e.commitGP(nd, d)

	case irGCV6BoundsCheck:
		e.clobberFlags()
		if idxNd := &e.ir.Nodes[nd.Arg0]; idxNd.Op == irConstI32 {
			c := uint32(idxNd.Imm64)
			if c <= 4095 {
				rLen := e.loadGP(nd.Arg1, X17)
				e.f.a.CmpImm32(rLen, c)
				e.f.trapIf(condBE, trapCastFailure)
				return
			}
		}
		rIdx := e.loadGP(nd.Arg0, X16)
		rLen := e.loadGP(nd.Arg1, X17)
		e.f.cmpRR(rIdx, rLen, false)
		e.f.trapIf(condAE, trapCastFailure)

	case irGCV6StructGet:
		e.emitGCV6StructGet(nd)

	case irGCV6StructSet:
		e.emitGCV6StructSet(nd)

	case irGCV6ArrayLoad:
		e.emitGCV6ArrayLoad(nd)

	case irGCV6ElemAddr:
		e.emitGCV6ElemAddr(nd)

	case irGCV6StructAlloc:
		e.emitGCV6StructAlloc(nid, nd)

	case irGCV6ArrayAlloc:
		e.emitGCV6ArrayAlloc(nid, nd)

	case irGCV6RefFunc:
		d := e.destGP(nd, X1)
		e.f.ld64(d, linMemReg, -int32(offFuncRefDescPtr))
		e.f.trapIfZero(d, true, true, trapIndirectOOB)
		off := int32((nd.Imm32 + 1) * runtime.FuncRefDescBytes)
		if off > 4095 || off < 0 {
			e.clobberX16()
		}
		e.f.leaDisp(d, d, off, true)
		e.commitGP(nd, d)

	case irGCV6TypeHeader:
		e.clobberFlags()
		d := e.destGP(nd, X1)
		e.emitV6LoadExpectedHeaderInline(d, nd.Imm32)
		e.commitGP(nd, d)

	case irGCV6RefTest:
		e.clobberFlags()
		rRef := e.loadGP(nd.Arg0, X16)
		d := e.destGP(nd, X1)
		e.clobberX16()
		e.clobberScratchGP()
		nullable := nd.Sub&1 != 0
		nonFinal := nd.Sub&2 != 0
		depth := int32((nd.Sub >> 2) & 15)
		skipTagChecks := nd.Sub&64 != 0
		skipNullCheck := nd.Sub&128 != 0
		typeIdx := nd.Imm32
		if d == rRef {
			a.MovReg64(X16, rRef)
			rRef = X16
		}
		isNull := -1
		if !skipNullCheck {
			isNull = a.Cbz64(rRef)
		}
		skipI31Check := skipTagChecks || (!nonFinal && nd.Sub&4 != 0)
		skipExternCheck := skipTagChecks || (!nonFinal && nd.Sub&8 != 0)
		failI31, failExt := -1, -1
		if !skipI31Check {
			a.TstImm32(rRef, 1)
			failI31 = a.Bcond(a64.CondNE)
		}
		if !skipExternCheck {
			a.LsrImm(X17, rRef, 28, false)
			a.CmpImm64(X17, 15)
			failExt = a.Bcond(condAE)
		}
		a.AddShifted(X16, gcCageBaseReg, rRef, 2, false)
		e.f.ld32(X16, X16, 0)
		e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
		e.f.cmpRR(X16, X17, false)
		var done int
		if !nonFinal {
			a.Cset32(d, a64.CondEQ)
			if isNull < 0 && failI31 < 0 && failExt < 0 {
				e.commitGP(nd, d)
				break
			}
			done = a.Branch()
		} else {
			exactHit := a.Bcond(a64.CondEQ)
			a.LsrImm(X16, X16, 8, false)
			e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
			e.f.ld64(X17, X17, 0)
			e.f.ld32(d, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
			e.f.cmpRR(X16, d, false)
			failOOB := a.Bcond(condAE)
			e.f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
			a.AddShifted(X17, X17, X16, 6, false)
			e.f.ld32(X16, X17, depth*4)
			e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
			a.LsrImm(X17, X17, 8, false)
			e.f.cmpRR(X16, X17, false)
			a.Cset32(d, a64.CondEQ)
			doneSub := a.Branch()
			a.PatchBranch19(exactHit, a.Len())
			a.MovImm32(d, 1)
			done = a.Branch()
			a.PatchBranch19(failOOB, a.Len())
			a.MovImm32(d, 0)
			doneOOB := a.Branch()
			doneFail := -1
			if failI31 >= 0 || failExt >= 0 || (isNull >= 0 && !nullable) {
				failLbl := a.Len()
				if failI31 >= 0 {
					a.PatchBranch19(failI31, failLbl)
				}
				if failExt >= 0 {
					a.PatchBranch19(failExt, failLbl)
				}
				if isNull >= 0 && !nullable {
					a.PatchBranch19(isNull, failLbl)
				}
				a.MovImm32(d, 0)
				if isNull >= 0 && nullable {
					doneFail = a.Branch()
				}
			}
			if isNull >= 0 && nullable {
				a.PatchBranch19(isNull, a.Len())
				a.MovImm32(d, 1)
			}
			end := a.Len()
			a.PatchBranch26(done, end)
			a.PatchBranch26(doneSub, end)
			a.PatchBranch26(doneOOB, end)
			if doneFail >= 0 {
				a.PatchBranch26(doneFail, end)
			}
			e.commitGP(nd, d)
			break
		}

		doneFail := -1
		if failI31 >= 0 || failExt >= 0 || (isNull >= 0 && !nullable) {
			failLbl := a.Len()
			if failI31 >= 0 {
				a.PatchBranch19(failI31, failLbl)
			}
			if failExt >= 0 {
				a.PatchBranch19(failExt, failLbl)
			}
			if isNull >= 0 && !nullable {
				a.PatchBranch19(isNull, failLbl)
			}
			a.MovImm32(d, 0)
			if isNull >= 0 && nullable {
				doneFail = a.Branch()
			}
		}
		if isNull >= 0 && nullable {
			a.PatchBranch19(isNull, a.Len())
			a.MovImm32(d, 1)
		}
		end := a.Len()
		a.PatchBranch26(done, end)
		if doneFail >= 0 {
			a.PatchBranch26(doneFail, end)
		}
		e.commitGP(nd, d)

	case irGCV6RefCast:
		e.clobberFlags()
		rRef := e.loadGP(nd.Arg0, X16)
		d := e.destGP(nd, X1)
		e.clobberX16()
		e.clobberScratchGP()
		nullable := nd.Sub&1 != 0
		nonFinal := nd.Sub&2 != 0
		depth := int32((nd.Sub >> 2) & 15)
		skipTagChecks := nd.Sub&64 != 0
		skipNullCheck := nd.Sub&128 != 0
		typeIdx := nd.Imm32
		var rExp Reg = regNone
		if !nonFinal && nd.Arg1 != railIRNoVal {
			rExp = e.loadGP(nd.Arg1, X17)
			if rExp == d && d != rRef {
				a.MovReg32(X17, rExp)
				rExp = X17
			}
		}
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		passNull := -1
		if !skipNullCheck {
			if nullable {
				passNull = a.Cbz64(d)
			} else {
				e.f.trapIfZero(d, true, true, trapCastFailure)
			}
		}
		skipI31Check := skipTagChecks || (!nonFinal && nd.Sub&4 != 0)
		skipExternCheck := skipTagChecks || (!nonFinal && nd.Sub&8 != 0)
		if !skipI31Check {
			a.TstImm32(d, 1)
			e.f.trapIf(a64.CondNE, trapCastFailure)
		}
		if !skipExternCheck {
			a.LsrImm(X16, d, 28, false)
			a.CmpImm64(X16, 15)
			e.f.trapIf(condAE, trapCastFailure)
		}
		a.AddShifted(X16, gcCageBaseReg, d, 2, false)
		if !nonFinal && rExp != regNone && rExp != X16 && rExp != X17 {
			e.f.ld32(X17, X16, 0)
			e.f.cmpRR(X17, rExp, false)
			e.f.trapIf(a64.CondNE, trapCastFailure)
			if passNull < 0 {
				e.x16DecodeVal = nid
			}
		} else {
			e.f.ld32(X16, X16, 0)
			if rExp != regNone {
				e.f.cmpRR(X16, rExp, false)
			} else {
				e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
				e.f.cmpRR(X16, X17, false)
			}
			if !nonFinal {
				e.f.trapIf(a64.CondNE, trapCastFailure)
			} else {
				exactHit := a.Bcond(a64.CondEQ)
				a.LsrImm(X16, X16, 8, false)
				e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
				e.f.ld64(X17, X17, 0)
				e.f.ld32(X17, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
				e.f.cmpRR(X16, X17, false)
				e.f.trapIf(condAE, trapCastFailure)
				e.f.a.SubImm64(X17, linMemReg, uint32(abi.GCNativeViewPtrOffset))
				e.f.ld64(X17, X17, 0)
				e.f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
				a.AddShifted(X17, X17, X16, 6, false)
				e.f.ld32(X16, X17, depth*4)
				e.emitV6LoadExpectedHeaderInline(X17, typeIdx)
				a.LsrImm(X17, X17, 8, false)
				e.f.cmpRR(X16, X17, false)
				e.f.trapIf(a64.CondNE, trapCastFailure)
				a.PatchBranch19(exactHit, a.Len())
			}
		}
		if passNull >= 0 {
			a.PatchBranch19(passNull, a.Len())
		}
		e.commitGP(nd, d)
	}
}

func (e *zColdEmitter) emitV6LoadExpectedHeaderInline(dst Reg, typeIndex uint32) {
	if typeIndex < v6gc.CtxInlineHeaderCount {
		e.f.ld32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		cbzOff := e.f.a.Cbz32(dst)
		e.hdrStubs = append(e.hdrStubs, irHdrStub{
			cbzOff:    cbzOff,
			retOff:    e.f.a.Len(),
			dst:       dst,
			typeIndex: typeIndex,
		})
		return
	}
	e.f.a.SubImm64(dst, linMemReg, uint32(abi.GCNativeViewPtrOffset))
	e.f.ld64(dst, dst, 0)
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		e.f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		e.f.ld64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
		off := uint64(typeIndex) * 4
		for off > 16380 {
			chunk := off &^ uint64(0xFFF)
			if chunk > 0xFFF000 {
				chunk = 0xFFF000
			}
			e.f.a.AddImm64LSL12(dst, dst, uint32(chunk))
			off -= chunk
		}
		e.f.ld32(dst, dst, int32(off))
	}
}

func (e *zColdEmitter) loadGCV6Base(arg0 uint16) Reg {
	if int(arg0) < len(e.fused) && e.fused[arg0] && e.ir.Nodes[arg0].Op == irGCV6Decode {
		refID := e.ir.Nodes[arg0].Arg0
		if e.x16DecodeVal != railIRNoVal && e.x16DecodeVal == refID {
			return X16
		}
		rRef := e.loadGP(refID, X16)
		e.clobberX16()
		e.f.a.AddShifted(X16, gcCageBaseReg, rRef, 2, false)
		e.x16DecodeVal = refID
		return X16
	}
	return e.loadGP(arg0, X16)
}

func (e *zColdEmitter) emitGCV6StructGet(nd *irNode) {
	a := e.f.a
	sub := nd.Sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	disp := int32(nd.Imm32)
	base := e.loadGCV6Base(nd.Arg0)
	signed, wide := irMemSignedWide(sub)
	needsUnscaled := size > 1 && disp%int32(size) != 0
	canUseUnscaled := !signed && (size == 4 || size == 8) && sub != irMemF32 && sub != irMemF64 && disp >= -256 && disp <= 255
	if disp < 0 || disp > 4095*int32(size) || (needsUnscaled && !canUseUnscaled) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(nd.Imm32))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		a.FLoadDisp(d, base, disp, f64)
		e.commitFP(nd, d)
		return
	}
	d := e.destGP(nd, X1)
	if signed {
		switch size {
		case 1:
			a.LdrsbImm(d, base, uint32(disp), wide)
		case 2:
			a.LdrshImm(d, base, uint32(disp), wide)
		default:
			a.LdrswImm(d, base, uint32(disp))
		}
	} else {
		switch size {
		case 1:
			a.Ldrb(d, base, uint32(disp))
		case 2:
			a.Ldrh(d, base, uint32(disp))
		case 4:
			if disp%4 != 0 {
				a.Ldur32(d, base, disp)
			} else {
				a.Load32(d, base, uint32(disp))
			}
		default:
			if disp%8 != 0 {
				a.Ldur64(d, base, disp)
			} else {
				a.Load64(d, base, uint32(disp))
			}
		}
	}
	e.commitGP(nd, d)
}

func isNonHeapGCRefStore(ir *irFunc, valID uint16) bool {
	if valID == railIRNoVal || int(valID) >= len(ir.Nodes) {
		return false
	}
	vn := &ir.Nodes[valID]
	if vn.Op.IsConst() {
		return vn.Imm64 == 0 || vn.Imm64&1 != 0
	}
	if vn.Op == irI64ExtendI32U && vn.Arg0 != railIRNoVal && int(vn.Arg0) < len(ir.Nodes) {
		inner := &ir.Nodes[vn.Arg0]
		if inner.Op == irI32Or {
			if (inner.Arg1 != railIRNoVal && ir.Nodes[inner.Arg1].Op == irConstI32 && ir.Nodes[inner.Arg1].Imm64&1 != 0) ||
				(inner.Arg0 != railIRNoVal && ir.Nodes[inner.Arg0].Op == irConstI32 && ir.Nodes[inner.Arg0].Imm64&1 != 0) {
				return true
			}
		}
	}
	if vn.Op == irI64Or {
		if (vn.Arg1 != railIRNoVal && ir.Nodes[vn.Arg1].Op == irConstI64 && ir.Nodes[vn.Arg1].Imm64&1 != 0) ||
			(vn.Arg0 != railIRNoVal && ir.Nodes[vn.Arg0].Op == irConstI64 && ir.Nodes[vn.Arg0].Imm64&1 != 0) {
			return true
		}
	}
	return false
}

func (e *zColdEmitter) emitGCV6StructSet(nd *irNode) {
	a := e.f.a
	sub := nd.Sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	needsBarrier := nd.Sub&irMemRefBarrierFlag != 0
	if needsBarrier {
		e.clobberFlags()
		e.clobberX16()
		isNonHeap := isNonHeapGCRefStore(e.ir, nd.Arg1)
		if isNonHeap {
			// Storing ref.null or i31 (tagged immediate) can never create an
			// old->young heap edge; only MarkActive (SATB oldVal logging) needs
			// the cold barrier stub.
			e.f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
		} else {
			e.f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffBarrierFlags)
		}
		brAt := a.Cbnz32(X16)
		fusedIdx := nd.Imm32 == 0 && int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irGCV6ElemAddr
		var stubBase, stubIdx uint16 = nd.Arg0, railIRNoVal
		if fusedIdx {
			pn := &e.ir.Nodes[nd.Arg0]
			stubBase, stubIdx = pn.Arg0, pn.Arg1
			e.emitGCV6RefStoreIndexed(pn.Arg0, pn.Arg1, nd.Arg1)
		} else {
			e.emitGCV6RefStoreDisp(nd.Arg0, int32(nd.Imm32), nd.Arg1)
		}
		e.refBarrierStubs = append(e.refBarrierStubs, irRefBarrierStub{
			branchAt:  brAt,
			resumeOff: a.Len(),
			baseID:    stubBase,
			idxID:     stubIdx,
			valID:     nd.Arg1,
			disp:      int32(nd.Imm32),
		})
		// Cold barrier stub clobbers X16/X17 before branching back to resumeOff.
		e.clobberX16()
		e.clobberScratchGP()
		return
	}
	if nd.Imm32 == 0 && int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irGCV6ElemAddr {
		pn := &e.ir.Nodes[nd.Arg0]
		if sub == irMemF32 || sub == irMemF64 {
			base := e.loadGP(pn.Arg0, X16)
			idxReg := e.loadGP(pn.Arg1, X17)
			v := e.loadFP(nd.Arg1, 15)
			a.FStrIdxUXTWScaled(v, base, idxReg, sub == irMemF64)
			return
		}
		scratchCount := 0
		allocScratch := func() Reg {
			scratchCount++
			if scratchCount == 1 {
				return X16
			}
			return X17
		}
		loadReg := func(id uint16) Reg {
			if r := e.ir.Nodes[id].PhysReg; r != t2.RegNone {
				return Reg(r)
			}
			return e.loadGP(id, allocScratch())
		}
		base := loadReg(pn.Arg0)
		idxReg := loadReg(pn.Arg1)
		if vn := &e.ir.Nodes[nd.Arg1]; vn.Op.IsConst() && vn.Imm64 == 0 {
			a.StrIdxUXTWScaled(a64.XZR, base, idxReg, size)
		} else if vn.PhysReg != t2.RegNone || scratchCount < 2 {
			v := loadReg(nd.Arg1)
			a.StrIdxUXTWScaled(v, base, idxReg, size)
		} else {
			// All 3 operands are spilled/const and both X16/X17 are occupied:
			// fold base + uxtw(idxReg)<<shift into X16 to free X17 for val.
			a.AddExtUXTWShift(X16, base, idxReg, pn.Sub)
			e.clobberX16()
			e.clobberScratchGP()
			v := e.loadGP(nd.Arg1, X17)
			switch size {
			case 1:
				a.Strb(v, X16, 0)
			case 2:
				a.Strh(v, X16, 0)
			case 4:
				a.Store32(v, X16, 0)
			default:
				a.Store64(v, X16, 0)
			}
		}
		return
	}
	disp := int32(nd.Imm32)
	base := e.loadGCV6Base(nd.Arg0)
	needsUnscaled := size > 1 && disp%int32(size) != 0
	canUseUnscaled := (size == 4 || size == 8) && sub != irMemF32 && sub != irMemF64 && disp >= -256 && disp <= 255
	if disp < 0 || disp > 4095*int32(size) || (needsUnscaled && !canUseUnscaled) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(nd.Imm32))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		v := e.loadFP(nd.Arg1, 15)
		a.FStoreDisp(base, disp, v, f64)
		return
	}
	var v Reg
	if vn := &e.ir.Nodes[nd.Arg1]; vn.Op.IsConst() && vn.Imm64 == 0 {
		v = a64.XZR
	} else {
		v = e.loadGP(nd.Arg1, X17)
	}
	switch size {
	case 1:
		a.Strb(v, base, uint32(disp))
	case 2:
		a.Strh(v, base, uint32(disp))
	case 4:
		if disp%4 != 0 {
			a.Stur32(v, base, disp)
		} else {
			a.Store32(v, base, uint32(disp))
		}
	default:
		if disp%8 != 0 {
			a.Stur64(v, base, disp)
		} else {
			a.Store64(v, base, uint32(disp))
		}
	}
}

func (e *zColdEmitter) emitGCV6RefStoreIndexed(baseID, idxID, valID uint16) {
	a := e.f.a
	scratchCount := 0
	allocScratch := func() Reg {
		scratchCount++
		if scratchCount == 1 {
			return X16
		}
		return X17
	}
	loadReg := func(id uint16) Reg {
		if r := e.ir.Nodes[id].PhysReg; r != t2.RegNone {
			return Reg(r)
		}
		return e.loadGP(id, allocScratch())
	}
	base := loadReg(baseID)
	idxReg := loadReg(idxID)
	if vn := &e.ir.Nodes[valID]; vn.Op.IsConst() && vn.Imm64 == 0 {
		a.StrIdxUXTWScaled(a64.XZR, base, idxReg, 4)
	} else if vn.PhysReg != t2.RegNone || scratchCount < 2 {
		v := loadReg(valID)
		a.StrIdxUXTWScaled(v, base, idxReg, 4)
	} else {
		// All 3 operands need scratch regs: fold base + uxtw(idxReg)<<2 into X16 to free X17.
		a.AddExtUXTWShift(X16, base, idxReg, 2)
		e.clobberX16()
		e.clobberScratchGP()
		v := e.loadGP(valID, X17)
		a.Store32(v, X16, 0)
	}
}

func (e *zColdEmitter) emitGCV6RefStoreDisp(baseID uint16, disp int32, valID uint16) {
	a := e.f.a
	base := e.loadGP(baseID, X16)
	if disp < 0 || disp > 4095*4 || (disp%4 != 0 && (disp < -256 || disp > 255)) {
		e.clobberX16()
		if disp >= 0 && disp <= 4095 {
			a.AddImm64(X16, base, uint32(disp))
		} else {
			e.clobberScratchGP()
			a.MovImm64(X17, uint64(disp))
			a.Add64(X16, base, X17)
		}
		base = X16
		disp = 0
	}
	var v Reg
	if vn := &e.ir.Nodes[valID]; vn.Op.IsConst() && vn.Imm64 == 0 {
		v = a64.XZR
	} else {
		v = e.loadGP(valID, X17)
	}
	if disp%4 != 0 {
		a.Stur32(v, base, disp)
	} else {
		a.Store32(v, base, uint32(disp))
	}
}

func coldGPRegOff(r Reg) int32 {
	if r <= X15 {
		return int32(r) * 8
	}
	if r >= X21 && r <= X25 {
		return 128 + int32(r-X21)*8
	}
	return -1
}

func (e *zColdEmitter) emitV6LoadAllocHeader(dst Reg, typeIndex uint32) {
	if typeIndex < v6gc.CtxInlineHeaderCount {
		e.f.ld32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		return
	}
	// Do NOT use e.f.ld64(dst, linMemReg, -280): negative offsets < -256 clobber X16!
	e.f.a.SubImm64(dst, linMemReg, uint32(abi.GCNativeViewPtrOffset))
	e.f.ld64(dst, dst, 0)
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		e.f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		return
	}
	e.f.ld64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
	off := uint64(typeIndex) * 4
	for off > 16380 {
		chunk := off &^ uint64(0xFFF)
		if chunk > 0xFFF000 {
			chunk = 0xFFF000
		}
		e.f.a.AddImm64LSL12(dst, dst, uint32(chunk))
		off -= chunk
	}
	e.f.ld32(dst, dst, int32(off))
}

func (e *zColdEmitter) emitGCV6StructAlloc(nid uint16, nd *irNode) {
	a := e.f.a
	e.clobberFlags()
	e.clobberX16()
	e.clobberScratchGP()
	typeIdx := nd.Imm32
	objSize := uint32(nd.Imm64)
	zeroFields := nd.Sub&1 != 0
	ptrFree := nd.Sub&2 != 0
	allocPtrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	// Use two separate 8-byte LDRs instead of a 16-byte LDP so a tight
	// allocation loop's 8-byte STR to AllocPtr forwards in 1 cycle on Apple
	// Silicon without a partial-overlap LDP store-forwarding stall.
	e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
	e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
	var brLimit, brHdr int
	d := e.destGP(nd, X1)
	if nd.PhysReg != t2.RegNone {
		// Compute newPtr in d (dead before this def), keeping objAddr in X16.
		a.AddImm64(d, X16, objSize)
		e.f.cmpRR(d, X17, true)
		brLimit = a.Bcond(condA)
		e.emitV6LoadAllocHeader(X17, typeIdx)
		brHdr = a.Cbz32(X17)
		e.f.st64(gcMutatorCtxReg, allocPtrOff, d)
		e.f.st32(X16, 0, X17)
	} else {
		a.AddImm64(X16, X16, objSize)
		e.f.cmpRR(X16, X17, true)
		brLimit = a.Bcond(condA)
		e.emitV6LoadAllocHeader(X17, typeIdx)
		brHdr = a.Cbz32(X17)
		e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
		a.SubImm64(X16, X16, objSize)
		e.f.st32(X16, 0, X17)
	}
	if zeroFields && objSize > 4 {
		e.f.st32(X16, 4, a64.XZR)
		for zoff := uint32(8); zoff < objSize; zoff += 8 {
			if zoff+8 < objSize && zoff <= 504 {
				a.StpOffset(a64.XZR, a64.XZR, X16, int32(zoff))
				zoff += 8
			} else {
				e.f.st64(X16, int32(zoff), a64.XZR)
			}
		}
	}
	a.Sub64(d, X16, gcCageBaseReg)
	a.LsrImm(d, d, 2, false)
	e.commitGP(nd, d)
	// Cold alloc stub writes spilled results to homeSlot without populating X1/X17.
	e.clobberScratchGP()
	e.x16DecodeVal = nid
	e.structAllocStubs = append(e.structAllocStubs, irStructAllocStub{
		brLimit:    brLimit,
		brHdr:      brHdr,
		resumeOff:  a.Len(),
		typeIdx:    typeIdx,
		pos:        nd.Pos,
		blk:        nd.Block,
		dstReg:     Reg(nd.PhysReg),
		dstSlot:    nd.HomeSlot,
		zeroFields: zeroFields,
	})
}

func (e *zColdEmitter) emitGCV6ArrayAlloc(nid uint16, nd *irNode) {
	a := e.f.a
	e.clobberFlags()
	e.clobberX16()
	e.clobberScratchGP()
	typeIdx := nd.Imm32
	elemSize := uint32(nd.Imm64)
	zeroElems := nd.Sub&1 != 0
	ptrFree := nd.Sub&2 != 0
	hasInit := nd.Sub&4 != 0
	lenNd := &e.ir.Nodes[nd.Arg0]
	var initNd *irNode
	if hasInit {
		initNd = &e.ir.Nodes[nd.Arg1]
	}
	if lenNd.Op.IsConst() && (!hasInit || initNd.Typ != t2.MtV128) {
		initIsZero := zeroElems || (hasInit && initNd.Op.IsConst() && initNd.Imm64 == 0)
		nElems := uint32(lenNd.Imm64)
		objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
		if objSize <= 256 {
			allocPtrOff := int32(v6gc.CtxOffAllocPtr)
			if ptrFree {
				allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
			}
			e.clobberScratchGP()
			e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
			e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
			var brLimit, brHdr int
			d := e.destGP(nd, X1)
			// Only use d as a scratch for newPtr when d does not alias initNd.physReg.
			canUseD := nd.PhysReg != t2.RegNone && (!hasInit || initIsZero || initNd.Op.IsConst() || initNd.Typ.IsFloat() || initNd.PhysReg != nd.PhysReg)
			if canUseD {
				a.AddImm64(d, X16, uint32(objSize))
				e.f.cmpRR(d, X17, true)
				brLimit = a.Bcond(condA)
				e.emitV6LoadAllocHeader(X17, typeIdx)
				brHdr = a.Cbz32(X17)
				e.f.st64(gcMutatorCtxReg, allocPtrOff, d)
				e.f.st32(X16, 0, X17)
			} else {
				a.AddImm64(X16, X16, uint32(objSize))
				e.f.cmpRR(X16, X17, true)
				brLimit = a.Bcond(condA)
				e.emitV6LoadAllocHeader(X17, typeIdx)
				brHdr = a.Cbz32(X17)
				e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
				a.SubImm64(X16, X16, uint32(objSize))
				e.f.st32(X16, 0, X17)
			}
			if nElems == 0 {
				e.f.st32(X16, 4, a64.XZR)
			} else {
				a.MovImm64(X17, uint64(nElems))
				e.f.st32(X16, 4, X17)
			}
			if initIsZero && objSize > 8 {
				for zoff := uint32(8); zoff < uint32(objSize); zoff += 8 {
					if zoff+8 < uint32(objSize) && zoff <= 504 {
						a.StpOffset(a64.XZR, a64.XZR, X16, int32(zoff))
						zoff += 8
					} else {
						e.f.st64(X16, int32(zoff), a64.XZR)
					}
				}
			} else if hasInit && nElems > 0 {
				var valR Reg
				if initNd.Op.IsConst() {
					a.MovImm64(X17, initNd.Imm64)
					valR = X17
				} else if initNd.Typ.IsFloat() {
					fr := e.loadFP(nd.Arg1, 1)
					a.FmovToGpr(X17, fr, initNd.Typ == t2.MtF64)
					valR = X17
				} else {
					valR = e.loadGP(nd.Arg1, X17)
				}
				if elemSize == 4 && nElems >= 2 {
					// Replicate 32-bit value into both halves of X17 and store 2/4 elems per store.
					e.clobberScratchGP()
					a.MovReg32(X17, valR)
					a.OrrShiftedReg(X17, X17, X17, a64.RegShiftLSL, 32, false)
					ei := uint32(0)
					for ; ei+4 <= nElems; ei += 4 {
						a.StpOffset(X17, X17, X16, int32(8+ei*4))
					}
					for ; ei+2 <= nElems; ei += 2 {
						e.f.st64(X16, int32(8+ei*4), X17)
					}
					if ei < nElems {
						a.Store32(X17, X16, 8+ei*4)
					}
				} else if elemSize == 8 && nElems >= 2 {
					ei := uint32(0)
					for ; ei+2 <= nElems; ei += 2 {
						a.StpOffset(valR, valR, X16, int32(8+ei*8))
					}
					if ei < nElems {
						a.Store64(valR, X16, 8+ei*8)
					}
				} else {
					for ei := uint32(0); ei < nElems; ei++ {
						off := 8 + ei*elemSize
						switch elemSize {
						case 1:
							a.Strb(valR, X16, off)
						case 2:
							a.Strh(valR, X16, off)
						case 4:
							a.Store32(valR, X16, off)
						case 8:
							a.Store64(valR, X16, off)
						}
					}
				}
			}
			a.Sub64(d, X16, gcCageBaseReg)
			a.LsrImm(d, d, 2, false)
			e.commitGP(nd, d)
			e.clobberScratchGP()
			e.x16DecodeVal = nid
			st := irArrayAllocStub{
				brDirect:   -1,
				brLen:      -1,
				brLimit:    brLimit,
				brHdr:      brHdr,
				resumeOff:  a.Len(),
				typeIdx:    typeIdx,
				pos:        nd.Pos,
				blk:        nd.Block,
				dstReg:     Reg(nd.PhysReg),
				dstSlot:    nd.HomeSlot,
				lenIsConst: true,
				lenConst:   nElems,
				hasInit:    hasInit,
			}
			if hasInit {
				st.initIsConst = initNd.Op.IsConst()
				st.initIsFloat = initNd.Typ.IsFloat()
				st.initConst = initNd.Imm64
				st.initReg = Reg(initNd.PhysReg)
				st.initSlot = initNd.HomeSlot
			}
			e.arrayAllocStubs = append(e.arrayAllocStubs, st)
			return
		}
	}
	// Dynamic or medium constant (<= 8 KiB) inline nursery bump-alloc fast path
	// (matches T1 v6ArrayAllocShortcut's 8 KiB nursery limit and handles spilled
	// destination, constant/spilled/aliased init values, and constant/spilled length).
	initNeedsX1 := hasInit && !zeroElems && !(initNd.Op.IsConst() && initNd.Imm64 == 0) && !initNd.Typ.IsFloat() &&
		(initNd.Op.IsConst() || initNd.PhysReg == t2.RegNone || (nd.PhysReg != t2.RegNone && initNd.PhysReg == nd.PhysReg))
	canFastInit := !hasInit || (initNd.Typ != t2.MtV128 &&
		((initNd.Op.IsConst() && initNd.Imm64 == 0) ||
			initNd.Typ.IsFloat() ||
			(!initNeedsX1) ||
			(nd.PhysReg != t2.RegNone && (initNd.Op.IsConst() || initNd.PhysReg != t2.RegNone || initNd.HomeSlot != railIRNoSlot))))
	canFastLen := lenNd.Op.IsConst() || lenNd.PhysReg != t2.RegNone || (nd.PhysReg != t2.RegNone && lenNd.HomeSlot != railIRNoSlot)
	elemSizeOK := elemSize == 1 || elemSize == 2 || elemSize == 4 || elemSize == 8 || (elemSize == 16 && zeroElems)
	if canFastInit && canFastLen && elemSizeOK {
		emitFillLoop := func(d Reg) {
			if initNd.Typ.IsFloat() {
				valF := e.loadFP(nd.Arg1, 1)
				loopTop := a.Len()
				if elemSize == 4 {
					a.StrS(d, 0, valF)
				} else {
					a.StrD(d, 0, valF)
				}
				a.AddImm64(d, d, elemSize)
				e.f.cmpRR(d, X16, true)
				brLoop := a.Bcond(condB)
				a.PatchBranch19(brLoop, loopTop)
				return
			}
			var valR Reg
			if initNeedsX1 {
				if initNd.Op.IsConst() {
					a.MovImm64(X1, initNd.Imm64)
				} else if initNd.PhysReg == t2.RegNone {
					e.f.ld64(X1, SP, e.spillOff(initNd.HomeSlot))
				}
				// Note: when initNd.PhysReg != RegNone, Reg(initNd.PhysReg) == d and
				// was already saved into X1 before d was overwritten.
				valR = X1
			} else {
				valR = Reg(initNd.PhysReg)
			}
			loopTop := a.Len()
			switch elemSize {
			case 1:
				a.Strb(valR, d, 0)
			case 2:
				a.Strh(valR, d, 0)
			case 4:
				a.Store32(valR, d, 0)
			case 8:
				a.Store64(valR, d, 0)
			}
			a.AddImm64(d, d, elemSize)
			e.f.cmpRR(d, X16, true)
			brLoop := a.Bcond(condB)
			a.PatchBranch19(brLoop, loopTop)
		}
		maxLen := uint32((8192 - 8) / elemSize)
		if !lenNd.Op.IsConst() || uint32(lenNd.Imm64) <= maxLen {
			d := e.destGP(nd, X1)
			allocPtrOff := int32(v6gc.CtxOffAllocPtr)
			if ptrFree {
				allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
			}
			var shift uint8
			switch elemSize {
			case 2:
				shift = 1
			case 4:
				shift = 2
			case 8:
				shift = 3
			case 16:
				shift = 4
			}
			var lenR Reg
			brLen := -1
			if lenNd.Op.IsConst() {
				// Constant length > 256B and <= 8 KiB: no runtime length check needed.
				nElems := uint32(lenNd.Imm64)
				objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
				e.clobberScratchGP()
				e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
				e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
				a.Sub64(X17, X17, X16) // remaining = AllocLimit - AllocPtr
				a.MovImm64(X16, objSize)
				e.f.cmpRR(X16, X17, true)
				brLimit := a.Bcond(condA)
				e.emitV6LoadAllocHeader(X17, typeIdx)
				brHdr := a.Cbz32(X17)
				e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff) // X17 = objAddr
				a.Add64(X16, X17, X16)                      // X16 = newPtr
				if initNeedsX1 && !initNd.Op.IsConst() && initNd.PhysReg != t2.RegNone && Reg(initNd.PhysReg) == d {
					a.MovReg64(X1, d)
				}
				a.MovImm64(d, uint64(nElems))
				e.f.st32(X17, 4, d) // obj.len = nElems
				e.emitV6LoadAllocHeader(d, typeIdx)
				e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
				e.f.st32(X17, 0, d) // obj.header = hdr
				if zeroElems || hasInit {
					a.AddImm64(d, X17, 8) // d = cur = objAddr + 8
					e.f.cmpRR(d, X16, true)
					brDone := a.Bcond(condAE)
					if zeroElems || (hasInit && initNd.Op.IsConst() && initNd.Imm64 == 0) {
						// Fast 16B paired-zero fill loop (8B tail if odd 8B count).
						if objSize >= 24 {
							a.SubImm64(X16, X16, 16)
							e.f.cmpRR(d, X16, true)
							brSkipPair := a.Bcond(condA)
							pairTop := a.Len()
							a.StpOffset(a64.XZR, a64.XZR, d, 0)
							a.AddImm64(d, d, 16)
							e.f.cmpRR(d, X16, true)
							brPair := a.Bcond(condBE)
							a.PatchBranch19(brPair, pairTop)
							a.PatchBranch19(brSkipPair, a.Len())
							a.AddImm64(X16, X16, 16)
						}
						e.f.cmpRR(d, X16, true)
						brTailDone := a.Bcond(condAE)
						e.f.st64(d, 0, a64.XZR)
						a.PatchBranch19(brTailDone, a.Len())
					} else {
						emitFillLoop(d)
					}
					a.PatchBranch19(brDone, a.Len())
				}
				a.MovReg64(X16, X17)
				a.Sub64(d, X16, gcCageBaseReg)
				a.LsrImm(d, d, 2, false)
				e.commitGP(nd, d)
				e.clobberScratchGP()
				e.x16DecodeVal = nid
				st := irArrayAllocStub{
					brDirect:   -1,
					brLen:      -1,
					brLimit:    brLimit,
					brHdr:      brHdr,
					resumeOff:  a.Len(),
					typeIdx:    typeIdx,
					pos:        nd.Pos,
					blk:        nd.Block,
					dstReg:     Reg(nd.PhysReg),
					dstSlot:    nd.HomeSlot,
					lenIsConst: true,
					lenConst:   nElems,
					hasInit:    hasInit,
				}
				if hasInit {
					st.initIsConst = initNd.Op.IsConst()
					st.initIsFloat = initNd.Typ.IsFloat()
					st.initConst = initNd.Imm64
					st.initReg = Reg(initNd.PhysReg)
					st.initSlot = initNd.HomeSlot
				}
				e.arrayAllocStubs = append(e.arrayAllocStubs, st)
				return
			}
			if lenNd.PhysReg != t2.RegNone {
				lenR = Reg(lenNd.PhysReg)
			} else {
				// nd.PhysReg != RegNone is guaranteed here, so d != X1 and X1 is safe scratch.
				lenR = X1
				e.f.ld32(X1, SP, e.spillOff(lenNd.HomeSlot))
			}
			if maxLen <= 4095 {
				a.CmpImm32(lenR, maxLen)
			} else {
				a.MovImm64(X16, uint64(maxLen))
				e.f.cmpRR(lenR, X16, false)
			}
			brLen = a.Bcond(condA)
			e.clobberScratchGP()
			e.f.ld64(X16, gcMutatorCtxReg, allocPtrOff)
			e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff+8)
			a.Sub64(X17, X17, X16) // remaining = AllocLimit - AllocPtr
			if shift == 0 {
				a.MovReg32(X16, lenR)
			} else {
				a.LslImm(X16, lenR, shift, false)
			}
			a.AddImm64(X16, X16, 15)
			a.AndImm64(X16, X16, ^uint64(7)) // X16 = objSize (8..8192)
			e.f.cmpRR(X16, X17, true)
			brLimit := a.Bcond(condA)
			e.emitV6LoadAllocHeader(X17, typeIdx)
			brHdr := a.Cbz32(X17)
			// Allocation is now guaranteed to succeed; safe to overwrite lenR (even if lenR == d).
			e.f.ld64(X17, gcMutatorCtxReg, allocPtrOff) // X17 = objAddr
			a.Add64(X16, X17, X16)                      // X16 = newPtr
			e.f.st32(X17, 4, lenR)                      // obj.len = len (lenR now dead!)
			if initNeedsX1 && !initNd.Op.IsConst() && initNd.PhysReg != t2.RegNone && Reg(initNd.PhysReg) == d {
				a.MovReg64(X1, d)
			}
			e.emitV6LoadAllocHeader(d, typeIdx)
			e.f.st64(gcMutatorCtxReg, allocPtrOff, X16)
			e.f.st32(X17, 0, d) // obj.header = hdr
			if zeroElems || hasInit {
				a.AddImm64(d, X17, 8) // d = cur = objAddr + 8
				e.f.cmpRR(d, X16, true)
				brDone := a.Bcond(condAE)
				if zeroElems || (hasInit && initNd.Op.IsConst() && initNd.Imm64 == 0) {
					// Fast 16B paired-zero fill loop (8B tail if odd 8B count).
					a.SubImm64(X16, X16, 16)
					e.f.cmpRR(d, X16, true)
					brSkipPair := a.Bcond(condA)
					pairTop := a.Len()
					a.StpOffset(a64.XZR, a64.XZR, d, 0)
					a.AddImm64(d, d, 16)
					e.f.cmpRR(d, X16, true)
					brPair := a.Bcond(condBE)
					a.PatchBranch19(brPair, pairTop)
					a.PatchBranch19(brSkipPair, a.Len())
					a.AddImm64(X16, X16, 16)
					e.f.cmpRR(d, X16, true)
					brTailDone := a.Bcond(condAE)
					e.f.st64(d, 0, a64.XZR)
					a.PatchBranch19(brTailDone, a.Len())
				} else {
					emitFillLoop(d)
				}
				a.PatchBranch19(brDone, a.Len())
			}
			a.MovReg64(X16, X17) // X16 = objAddr for x16DecodeVal
			a.Sub64(d, X16, gcCageBaseReg)
			a.LsrImm(d, d, 2, false)
			e.commitGP(nd, d)
			e.clobberScratchGP()
			e.x16DecodeVal = nid
			st := irArrayAllocStub{
				brDirect:  -1,
				brLen:     brLen,
				brLimit:   brLimit,
				brHdr:     brHdr,
				resumeOff: a.Len(),
				typeIdx:   typeIdx,
				pos:       nd.Pos,
				blk:       nd.Block,
				dstReg:    Reg(nd.PhysReg),
				dstSlot:   nd.HomeSlot,
				lenReg:    Reg(lenNd.PhysReg),
				lenSlot:   lenNd.HomeSlot,
				hasInit:   hasInit,
			}
			if hasInit {
				st.initIsConst = initNd.Op.IsConst()
				st.initIsFloat = initNd.Typ.IsFloat()
				st.initConst = initNd.Imm64
				st.initReg = Reg(initNd.PhysReg)
				st.initSlot = initNd.HomeSlot
			}
			e.arrayAllocStubs = append(e.arrayAllocStubs, st)
			return
		}
	}
	// Dynamic, uniform non-zero, or large (> 256B) array allocation: branch directly to cold stub.
	brDirect := a.Branch()
	st := irArrayAllocStub{
		brDirect:   brDirect,
		brLen:      -1,
		brLimit:    -1,
		brHdr:      -1,
		resumeOff:  a.Len(),
		typeIdx:    typeIdx,
		pos:        nd.Pos,
		blk:        nd.Block,
		dstReg:     Reg(nd.PhysReg),
		dstSlot:    nd.HomeSlot,
		lenIsConst: lenNd.Op.IsConst(),
		lenConst:   uint32(lenNd.Imm64),
		lenReg:     Reg(lenNd.PhysReg),
		lenSlot:    lenNd.HomeSlot,
		hasInit:    hasInit,
	}
	if hasInit {
		st.initIsConst = initNd.Op.IsConst()
		st.initIsFloat = initNd.Typ.IsFloat()
		st.initConst = initNd.Imm64
		st.initReg = Reg(initNd.PhysReg)
		st.initSlot = initNd.HomeSlot
	}
	e.arrayAllocStubs = append(e.arrayAllocStubs, st)
}

func (e *zColdEmitter) collectGCRootsAtPos(blk uint16, pos int32, regToOff *[32]int32) []uint32 {
	return e.ir.CollectGCRootsAtPos(blk, pos, regToOff[:], e.fused, e.spillOff)
}

func (e *zColdEmitter) recordGCCallsite(blk uint16, pos int32, saveGP regMask) {
	if !e.ir.HasGCAlloc || e.f.gcFrameRoots == nil || !e.f.gcFrameRoots.Candidate {
		return
	}
	var callRegMap [32]int32
	for i := range callRegMap {
		callRegMap[i] = -1
	}
	k := int32(0)
	for m := saveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		callRegMap[r] = e.callSaveBase + k*8
		k++
	}
	roots := e.collectGCRootsAtPos(blk, pos, &callRegMap)
	e.f.gcFrameRoots.RecordCallsite(uint32(e.f.a.Len()), 0, roots)
}

func (e *irEmitter) coldSaveUsesFullQ() bool {
	if e.ir.HasV128 {
		return true
	}
	for _, ah := range e.ir.AltHomes {
		if ah.Kind == irAltFPLane32 || ah.Kind == irAltFPLane64 {
			return true
		}
	}
	return false
}

func (e *zColdEmitter) emitV6StructAllocStubs() error {
	if len(e.structAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()
	lrSaveOff := e.coldSaveBase + 360
	if fullQ {
		lrSaveOff = e.coldSaveBase + 688
	}
	var coldRegMap [32]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for r := X0; r <= X15; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for r := X21; r <= X25; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	if len(e.structAllocStubs) >= 2 {
		// Emit one shared per-function save/call/restore helper (SP and FP are
		// untouched so GC safepoint unwinding sees the exact function frame),
		// shrinking each struct.new cold stub from ~120 instructions to 6!
		helperOff := a.Len()
		e.f.st64(SP, lrSaveOff, LR)
		for r := X0; r <= X15; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		for r := X21; r <= X25; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.StrQ(SP, e.coldSaveBase+176+int32(vr)*16, vr)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+168+int32(vr)*8, vr, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+232+int32(vr-16)*8, vr, true)
			}
		}
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.st64(X11, hcArgs, X16)
		e.f.st32(X11, hcImportIdx, X17)
		a.MovImm64(X16, uint64(1|(1<<16)))
		e.f.st32(X11, hcNArgs, X16)
		e.f.ld64(X16, X11, hcTrampoline)
		a.Blr(X16)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.ld64(X17, X11, hcResults)
		a.AddShifted(X16, gcCageBaseReg, X17, 2, false)
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.LdrQ(vr, SP, e.coldSaveBase+176+int32(vr)*16)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+168+int32(vr)*8, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+232+int32(vr-16)*8, true)
			}
		}
		for r := X21; r <= X25; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		for r := X0; r <= X15; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		e.f.ld64(LR, SP, lrSaveOff)
		a.Ret()

		for i := range e.structAllocStubs {
			st := &e.structAllocStubs[i]
			stubStart := a.Len()
			if !a.PatchBranch19(st.brLimit, stubStart) || !a.PatchBranch19(st.brHdr, stubStart) {
				return errRailIRFallback
			}
			safepoint := uint32(0)
			if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
				roots := e.collectGCRootsAtPos(st.blk, st.pos, &coldRegMap)
				id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
				if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
					return errRailIRFallback
				}
				safepoint = id
			}
			helper := gcStructReserveDead
			if st.zeroFields {
				helper = gcStructAllocDefault
			}
			payload, ok := shared.EncodeGCDispatch(helper, safepoint)
			if !ok {
				return errRailIRFallback
			}
			e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
			a.MovImm64(X16, uint64(st.typeIdx))
			a.MovImm64(X17, uint64(gcStructDispatchBit|payload))
			blHelper := a.Bl()
			if !a.PatchBranch26(blHelper, helperOff) {
				return errRailIRFallback
			}
			if st.dstReg != regNone {
				a.MovReg64(st.dstReg, X17)
			} else if st.dstSlot != railIRNoSlot {
				e.f.st64(SP, e.spillOff(st.dstSlot), X17)
			}
			retBr := a.Branch()
			if !a.PatchBranch26(retBr, st.resumeOff) {
				return errRailIRFallback
			}
		}
		return nil
	}
	for i := range e.structAllocStubs {
		st := &e.structAllocStubs[i]
		stubStart := a.Len()
		if !a.PatchBranch19(st.brLimit, stubStart) || !a.PatchBranch19(st.brHdr, stubStart) {
			return errRailIRFallback
		}
		// Save all live GP (X0..X15, X21..X25) and FP/SIMD regs into coldSaveBase.
		for r := X0; r <= X15; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		for r := X21; r <= X25; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.StrQ(SP, e.coldSaveBase+176+int32(vr)*16, vr)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+168+int32(vr)*8, vr, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+232+int32(vr-16)*8, vr, true)
			}
		}
		// Call gcStructAllocDefault (struct.new_default) or gcStructReserveDead
		// (struct.new, which skips defaultability checks and initializes all
		// fields immediately on return) via the synchronous host bridge.
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.collectGCRootsAtPos(st.blk, st.pos, &coldRegMap)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := gcStructReserveDead
		if st.zeroFields {
			helper = gcStructAllocDefault
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		a.MovImm64(X16, uint64(st.typeIdx))
		e.f.st64(X11, hcArgs, X16)
		a.MovImm64(X16, uint64(gcStructDispatchBit|payload))
		e.f.st32(X11, hcImportIdx, X16)
		a.MovImm64(X16, uint64(1|(1<<16)))
		e.f.st32(X11, hcNArgs, X16)
		e.f.ld64(X16, X11, hcTrampoline)
		a.Blr(X16)
		// Load allocated WasmRef result into destination slot/register save slot.
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.ld64(X0, X11, hcResults)
		if st.dstReg != regNone {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(st.dstReg), X0)
		} else if st.dstSlot != railIRNoSlot {
			e.f.st64(SP, e.spillOff(st.dstSlot), X0)
		}
		// Reload all FP and GP regs (getting relocated WasmRefs if GC ran!),
		// and populate X16 with Decode(newRef) so an immediately following
		// irGCV6Decode can reuse X16 on both fast and cold paths.
		a.AddShifted(X16, gcCageBaseReg, X0, 2, false)
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.LdrQ(vr, SP, e.coldSaveBase+176+int32(vr)*16)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+168+int32(vr)*8, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+232+int32(vr-16)*8, true)
			}
		}
		for r := X21; r <= X25; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		for r := X0; r <= X15; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

func (e *zColdEmitter) emitV6ArrayAllocStubs() error {
	if len(e.arrayAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()
	var coldRegMap [32]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for r := X0; r <= X15; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for r := X21; r <= X25; r++ {
		coldRegMap[r] = e.coldSaveBase + coldGPRegOff(r)
	}
	for i := range e.arrayAllocStubs {
		st := &e.arrayAllocStubs[i]
		stubStart := a.Len()
		if st.brDirect >= 0 {
			if !a.PatchBranch26(st.brDirect, stubStart) {
				return errRailIRFallback
			}
		} else {
			if st.brLen >= 0 && !a.PatchBranch19(st.brLen, stubStart) {
				return errRailIRFallback
			}
			if !a.PatchBranch19(st.brLimit, stubStart) || !a.PatchBranch19(st.brHdr, stubStart) {
				return errRailIRFallback
			}
		}
		for r := X0; r <= X15; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		for r := X21; r <= X25; r++ {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(r), r)
		}
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.StrQ(SP, e.coldSaveBase+176+int32(vr)*16, vr)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+168+int32(vr)*8, vr, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FStoreDisp(SP, e.coldSaveBase+232+int32(vr-16)*8, vr, true)
			}
		}
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.collectGCRootsAtPos(st.blk, st.pos, &coldRegMap)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := gcArrayAllocDefault
		if st.hasInit {
			helper = gcArrayAllocUniform
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		argOff := int32(hcArgs)
		if st.hasInit {
			if st.initIsConst {
				a.MovImm64(X16, st.initConst)
			} else if st.initIsFloat {
				if st.initReg != regNone {
					if fullQ {
						e.f.ld64(X16, SP, e.coldSaveBase+176+int32(st.initReg)*16)
					} else {
						if st.initReg >= 8 {
							return errRailIRFallback
						}
						e.f.ld64(X16, SP, e.coldSaveBase+168+int32(st.initReg)*8)
					}
				} else if st.initSlot != railIRNoSlot {
					e.f.ld64(X16, SP, e.spillOff(st.initSlot))
				} else {
					return errRailIRFallback
				}
			} else if st.initReg != regNone {
				e.f.ld64(X16, SP, e.coldSaveBase+coldGPRegOff(st.initReg))
			} else if st.initSlot != railIRNoSlot {
				e.f.ld64(X16, SP, e.spillOff(st.initSlot))
			} else {
				return errRailIRFallback
			}
			e.f.st64(X11, argOff, X16)
			argOff += 8
		}
		if st.lenIsConst {
			a.MovImm64(X16, uint64(st.lenConst))
		} else if st.lenReg != regNone {
			e.f.ld32(X16, SP, e.coldSaveBase+coldGPRegOff(st.lenReg))
		} else if st.lenSlot != railIRNoSlot {
			e.f.ld32(X16, SP, e.spillOff(st.lenSlot))
		} else {
			return errRailIRFallback
		}
		e.f.st64(X11, argOff, X16)
		argOff += 8
		a.MovImm64(X16, uint64(st.typeIdx))
		e.f.st64(X11, argOff, X16)
		a.MovImm64(X16, uint64(gcStructDispatchBit|payload))
		e.f.st32(X11, hcImportIdx, X16)
		nArgs := uint64(2)
		if st.hasInit {
			nArgs = 3
		}
		a.MovImm64(X16, nArgs|(1<<16))
		e.f.st32(X11, hcNArgs, X16)
		e.f.ld64(X16, X11, hcTrampoline)
		a.Blr(X16)
		e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
		e.f.ld64(X0, X11, hcResults)
		if st.dstReg != regNone {
			e.f.st64(SP, e.coldSaveBase+coldGPRegOff(st.dstReg), X0)
		} else if st.dstSlot != railIRNoSlot {
			e.f.st64(SP, e.spillOff(st.dstSlot), X0)
		}
		a.AddShifted(X16, gcCageBaseReg, X0, 2, false)
		if fullQ {
			for vr := Reg(0); vr < 32; vr++ {
				a.LdrQ(vr, SP, e.coldSaveBase+176+int32(vr)*16)
			}
		} else {
			for vr := Reg(0); vr < 8; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+168+int32(vr)*8, true)
			}
			for vr := Reg(16); vr < 32; vr++ {
				a.FLoadDisp(vr, SP, e.coldSaveBase+232+int32(vr-16)*8, true)
			}
		}
		for r := X21; r <= X25; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		for r := X0; r <= X15; r++ {
			e.f.ld64(r, SP, e.coldSaveBase+coldGPRegOff(r))
		}
		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

// emitV6RefBarrierStubs emits out-of-line Yuasa SATB + dual-bit card-mark
// write-barrier stubs for traced-ref irGCV6StructSet nodes, plus a single
// shared satbFlushStub calling gcSATBFlush when the local SATB buffer is full.
func (e *zColdEmitter) emitV6RefBarrierStubs() error {
	if len(e.refBarrierStubs) == 0 {
		return nil
	}
	a := e.f.a
	e.clobberX16()
	fullQ := e.coldSaveUsesFullQ()

	// Emit shared satbFlushStub first so every cold stub can BL to it.
	// Preserves all live RailIR GP (X0..X15, X29, X30) and FP/SIMD regs;
	// hcTrampoline preserves ARM64 callee-saved GP regs (X19..X28).
	flushStubOff := a.Len()
	flushFrame := uint32(336)
	if fullQ {
		flushFrame = 656 // 144 + 32*16
	}
	a.SubImm64(SP, SP, flushFrame)
	a.StpOffset(X0, X1, SP, 0)
	a.StpOffset(X2, X3, SP, 16)
	a.StpOffset(X4, X5, SP, 32)
	a.StpOffset(X6, X7, SP, 48)
	a.StpOffset(X8, X9, SP, 64)
	a.StpOffset(X10, X11, SP, 80)
	a.StpOffset(X12, X13, SP, 96)
	a.StpOffset(X14, X15, SP, 112)
	a.StpOffset(a64.FP, a64.LR, SP, 128)
	if fullQ {
		for vr := Reg(0); vr < 32; vr++ {
			a.StrQ(SP, 144+int32(vr)*16, vr)
		}
	} else {
		for vr := Reg(0); vr < 8; vr++ {
			a.FStoreDisp(SP, 144+int32(vr)*8, vr, true)
		}
		for vr := Reg(16); vr < 32; vr++ {
			a.FStoreDisp(SP, 208+int32(vr-16)*8, vr, true)
		}
	}
	e.f.ld64(X11, linMemReg, -int32(offCustomCtx))
	a.MovImm64(X16, uint64(gcStructDispatchBit|gcSATBFlush))
	e.f.st32(X11, hcImportIdx, X16)
	e.f.st32(X11, hcNArgs, a64.XZR)
	e.f.ld64(X16, X11, hcTrampoline)
	a.Blr(X16)
	if fullQ {
		for vr := Reg(0); vr < 32; vr++ {
			a.LdrQ(vr, SP, 144+int32(vr)*16)
		}
	} else {
		for vr := Reg(0); vr < 8; vr++ {
			a.FLoadDisp(vr, SP, 144+int32(vr)*8, true)
		}
		for vr := Reg(16); vr < 32; vr++ {
			a.FLoadDisp(vr, SP, 208+int32(vr-16)*8, true)
		}
	}
	a.LdpOffset(X0, X1, SP, 0)
	a.LdpOffset(X2, X3, SP, 16)
	a.LdpOffset(X4, X5, SP, 32)
	a.LdpOffset(X6, X7, SP, 48)
	a.LdpOffset(X8, X9, SP, 64)
	a.LdpOffset(X10, X11, SP, 80)
	a.LdpOffset(X12, X13, SP, 96)
	a.LdpOffset(X14, X15, SP, 112)
	a.LdpOffset(a64.FP, a64.LR, SP, 128)
	a.AddImm64(SP, SP, flushFrame)
	a.Ret()

	for i := range e.refBarrierStubs {
		st := &e.refBarrierStubs[i]
		e.clobberX16()
		e.clobberScratchGP()
		if !a.PatchBranch19(st.branchAt, a.Len()) {
			return errRailIRFallback
		}
		// X16 holds BarrierFlags (bit 1 = MarkActive) or MarkActive (bit 0 = 1) when isNonHeap.
		isNonHeap := isNonHeapGCRefStore(e.ir, st.valID)
		var skipSATB int
		if !isNonHeap {
			a.TstImm32(X16, 2)
			skipSATB = a.Bcond(a64.CondEQ)
		} else {
			skipSATB = -1
		}
		a.LdpOffset(X16, X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		e.f.cmpRR(X16, X17, true)
		hasRoom := a.Bcond(condB)
		blSite := a.Bl()
		if !a.PatchBranch26(blSite, flushStubOff) {
			return errRailIRFallback
		}
		a.PatchBranch19(hasRoom, a.Len())
		e.clobberX16()
		e.clobberScratchGP()
		// Load oldVal into X17 (X16 is free as scratch for slotAddr computation).
		if st.idxID != railIRNoVal {
			rBase := e.loadGP(st.baseID, X16)
			rIdx := e.loadGP(st.idxID, X17)
			a.LdrIdxUXTWScaled(X17, rBase, rIdx, 4, false, false)
		} else {
			rBase := e.loadGP(st.baseID, X16)
			disp := st.disp
			if disp < 0 || disp > 4095*4 || (disp%4 != 0 && (disp < -256 || disp > 255)) {
				if disp >= 0 && disp <= 4095 {
					a.AddImm64(X16, rBase, uint32(disp))
				} else {
					a.MovImm64(X17, uint64(disp))
					a.Add64(X16, rBase, X17)
				}
				rBase = X16
				disp = 0
			}
			e.f.ld32(X17, rBase, disp)
		}
		e.f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		e.f.st32(X16, 0, X17)
		a.AddImm64(X16, X16, 4)
		e.f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)

		if skipSATB >= 0 {
			a.PatchBranch19(skipSATB, a.Len())
		}
		// Both paths arrive here with unknown X16/X17 contents.
		e.clobberX16()
		e.clobberScratchGP()
		// Store newVal to slot.
		if st.idxID != railIRNoVal {
			e.emitGCV6RefStoreIndexed(st.baseID, st.idxID, st.valID)
			if !isNonHeap {
				e.clobberX16()
				e.clobberScratchGP()
				// Compute slotAddr = base + uint32(idx)*4 into X16.
				rBase := e.loadGP(st.baseID, X16)
				rIdx := e.loadGP(st.idxID, X17)
				a.MovReg32(X17, rIdx)
				a.AddShifted(X16, rBase, X17, 2, false)
			}
		} else {
			e.emitGCV6RefStoreDisp(st.baseID, st.disp, st.valID)
			if !isNonHeap {
				e.clobberX16()
				e.clobberScratchGP()
				rBase := e.loadGP(st.baseID, X16)
				if st.disp == 0 {
					if rBase != X16 {
						a.MovReg64(X16, rBase)
					}
				} else if st.disp >= 0 && st.disp <= 4095 {
					a.AddImm64(X16, rBase, uint32(st.disp))
				} else {
					a.MovImm64(X17, uint64(st.disp))
					a.Add64(X16, rBase, X17)
				}
			}
		}
		if !isNonHeap {
			// Dual-bit card mark: cardTable[(slotAddr - CAGE_BASE) >> 9] = 0x03.
			a.Sub64(X16, X16, gcCageBaseReg)
			a.LsrImm(X16, X16, 9, false)
			e.f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffCardTableBase))
			a.Add64(X16, X17, X16)
			a.MovImm32(X17, 3)
			a.Strb(X17, X16, 0)
		}
		e.clobberX16()
		e.clobberScratchGP()

		retBr := a.Branch()
		if !a.PatchBranch26(retBr, st.resumeOff) {
			return errRailIRFallback
		}
	}
	return nil
}

func (e *zColdEmitter) emitGCV6ArrayLoad(nd *irNode) {
	a := e.f.a
	sub := nd.Sub &^ irMemFlagMask
	size := irMemSizeBytes(sub)
	base := e.loadGP(nd.Arg0, X16)
	if idxNd := &e.ir.Nodes[nd.Arg1]; idxNd.Op == irConstI32 {
		disp64 := uint64(uint32(idxNd.Imm64)) * uint64(size)
		if disp64 <= 0x7FFF_FFFF && irArm64OffEncodable(sub, uint32(disp64)) {
			disp := int32(disp64)
			if sub == irMemF32 || sub == irMemF64 {
				d := e.destFP(nd, 1)
				a.FLoadDisp(d, base, disp, sub == irMemF64)
				e.commitFP(nd, d)
				return
			}
			signed, wide := irMemSignedWide(sub)
			d := e.destGP(nd, X1)
			if signed {
				switch size {
				case 1:
					a.LdrsbImm(d, base, uint32(disp), wide)
				case 2:
					a.LdrshImm(d, base, uint32(disp), wide)
				default:
					a.LdrswImm(d, base, uint32(disp))
				}
			} else {
				switch size {
				case 1:
					a.Ldrb(d, base, uint32(disp))
				case 2:
					a.Ldrh(d, base, uint32(disp))
				case 4:
					a.Load32(d, base, uint32(disp))
				default:
					a.Load64(d, base, uint32(disp))
				}
			}
			e.commitGP(nd, d)
			return
		}
	}
	idxReg := e.loadGP(nd.Arg1, X17)
	if sub == irMemF32 || sub == irMemF64 {
		f64 := sub == irMemF64
		d := e.destFP(nd, 1)
		a.FLdrIdxUXTWScaled(d, base, idxReg, f64)
		e.commitFP(nd, d)
		return
	}
	signed, wide := irMemSignedWide(sub)
	d := e.destGP(nd, X1)
	a.LdrIdxUXTWScaled(d, base, idxReg, size, signed, wide)
	e.commitGP(nd, d)
}

func (e *zColdEmitter) emitGCV6ElemAddr(nd *irNode) {
	a := e.f.a
	base := e.loadGP(nd.Arg0, X16)
	if idxNd := &e.ir.Nodes[nd.Arg1]; idxNd.Op == irConstI32 {
		disp64 := uint64(uint32(idxNd.Imm64)) << nd.Sub
		if disp64 == 0 {
			d := e.destGP(nd, X1)
			if d != base {
				a.MovReg64(d, base)
			}
			e.commitGP(nd, d)
			return
		}
		if disp64 <= 4095 {
			d := e.destGP(nd, X1)
			a.AddImm64(d, base, uint32(disp64))
			e.commitGP(nd, d)
			return
		}
	}
	idxReg := e.loadGP(nd.Arg1, X17)
	d := e.destGP(nd, X1)
	if !a.AddExtUXTWShift(d, base, idxReg, nd.Sub) {
		e.clobberScratchGP()
		a.MovReg32(X17, idxReg) // zero-extend i32 index to 64-bit
		a.AddShifted(d, base, X17, nd.Sub, false)
	}
	e.commitGP(nd, d)
}

func (e *zColdEmitter) emitMemCopy(nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	defer e.clobberX16()
	defer e.clobberScratchGP()
	defer e.clobberScratchFP()
	a := e.f.a
	rDst := e.loadGP(nd.Arg0, X0)
	if e.ir.MemAddr64 {
		a.MovReg64(X0, rDst)
	} else {
		a.MovReg32(X0, rDst)
	}
	rSrc := e.loadGP(nd.Arg1, X1)
	if e.ir.MemAddr64 {
		a.MovReg64(X1, rSrc)
	} else {
		a.MovReg32(X1, rSrc)
	}

	// Fast path: small constant length (<= 64B) unrolled straight-line with
	// load-all-before-store-all overlap safety and zero loop branches.
	if cntNd := &e.ir.Nodes[nd.Arg2]; (!e.ir.MemAddr64 && cntNd.Op == irConstI32) || (e.ir.MemAddr64 && cntNd.Op == irConstI64 && cntNd.Imm64 <= 64) {
		n := uint32(cntNd.Imm64)
		if n <= 64 {
			e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
			if n > 0 {
				a.SubsImm64(X17, X17, n)
				e.f.trapIf(condB, trapMemOOB)
			}
			e.f.cmpRR(X0, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			e.f.cmpRR(X1, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			a.Add64(X0, X0, linMemReg)
			a.Add64(X1, X1, linMemReg)
			ni := int32(n)
			switch {
			case n == 1:
				a.Ldrb(X17, X1, 0)
				a.Strb(X17, X0, 0)
			case n == 2:
				a.Ldrh(X17, X1, 0)
				a.Strh(X17, X0, 0)
			case n == 3:
				a.Ldrh(X16, X1, 0)
				a.Ldrb(X17, X1, 2)
				a.Strh(X16, X0, 0)
				a.Strb(X17, X0, 2)
			case n == 4:
				a.Load32(X17, X1, 0)
				a.Store32(X17, X0, 0)
			case n < 8:
				a.Ldur32(X16, X1, 0)
				a.Ldur32(X17, X1, ni-4)
				a.Stur32(X16, X0, 0)
				a.Stur32(X17, X0, ni-4)
			case n == 8:
				a.Load64(X17, X1, 0)
				a.Store64(X17, X0, 0)
			case n < 16:
				a.Ldur64(X16, X1, 0)
				a.Ldur64(X17, X1, ni-8)
				a.Stur64(X16, X0, 0)
				a.Stur64(X17, X0, ni-8)
			case n == 16:
				a.LdrQ(0, X1, 0)
				a.StrQ(X0, 0, 0)
			case n < 32:
				a.LdrQ(0, X1, 0)
				a.LdrQ(1, X1, ni-16)
				a.StrQ(X0, 0, 0)
				a.StrQ(X0, ni-16, 1)
			case n == 32:
				a.LdpQ(0, 1, X1, 0)
				a.StpQ(0, 1, X0, 0)
			case n <= 48:
				a.LdpQ(0, 1, X1, 0)
				a.LdrQ(31, X1, ni-16)
				a.StpQ(0, 1, X0, 0)
				a.StrQ(X0, ni-16, 31)
			default: // 49..64
				a.LdpQ(0, 1, X1, 0)
				a.LdrQ(31, X1, 32)
				a.Ldur64(X16, X1, ni-16)
				a.Ldur64(X17, X1, ni-8)
				a.StpQ(0, 1, X0, 0)
				a.StrQ(X0, 32, 31)
				a.Stur64(X16, X0, ni-16)
				a.Stur64(X17, X0, ni-8)
			}
			return
		}
	}

	rCnt := e.loadGP(nd.Arg2, X16)
	if e.ir.MemAddr64 {
		a.MovReg64(X16, rCnt)
	} else {
		a.MovReg32(X16, rCnt)
	}

	// Exact Wasm 3.0 bounds check (including count == 0):
	// memBytes - count >= 0 && dst <= memBytes - count && src <= memBytes - count.
	e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
	a.Subs64(X17, X17, X16)
	e.f.trapIf(condB, trapMemOOB)
	e.f.cmpRR(X0, X17, true)
	e.f.trapIf(condA, trapMemOOB)
	e.f.cmpRR(X1, X17, true)
	e.f.trapIf(condA, trapMemOOB)

	doneZero := a.Cbz64(X16)
	a.Add64(X0, X0, linMemReg)
	a.Add64(X1, X1, linMemReg)

	// Fast path for small/medium copies (<= 64B): load-all-before-store-all
	// overlapping chunks are 100% overlap-safe in both directions with zero loops.
	a.CmpImm64(X16, 64)
	gt64 := a.Bcond(condA)

	a.CmpImm64(X16, 32)
	le32 := a.Bcond(condBE)
	// 33..64B: two 32B Q-pairs overlapping.
	a.LdpQ(0, 1, X1, 0)
	a.Add64(X17, X1, X16)
	a.LdpQ(15, 31, X17, -32)
	a.StpQ(0, 1, X0, 0)
	a.Add64(X17, X0, X16)
	a.StpQ(15, 31, X17, -32)
	done33 := a.Branch()

	e.f.patchBranch19(le32, a.Len())
	a.CmpImm64(X16, 16)
	lt16 := a.Bcond(condB)
	// 16..32B: two 16B Q vectors overlapping.
	a.LdrQ(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.LdrQ(1, X17, -16)
	a.StrQ(X0, 0, 0)
	a.Add64(X17, X0, X16)
	a.StrQ(X17, -16, 1)
	done16 := a.Branch()

	e.f.patchBranch19(lt16, a.Len())
	a.CmpImm64(X16, 8)
	lt8 := a.Bcond(condB)
	// 8..15B: two 8B loads/stores overlapping.
	a.LdrD(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.Ldur64(X17, X17, -8)
	a.StrD(X0, 0, 0)
	a.Add64(X1, X0, X16)
	a.Stur64(X17, X1, -8)
	done8 := a.Branch()

	e.f.patchBranch19(lt8, a.Len())
	a.CmpImm64(X16, 4)
	lt4 := a.Bcond(condB)
	// 4..7B: two 4B loads/stores overlapping.
	a.LdrS(0, X1, 0)
	a.Add64(X17, X1, X16)
	a.Ldur32(X17, X17, -4)
	a.StrS(X0, 0, 0)
	a.Add64(X1, X0, X16)
	a.Stur32(X17, X1, -4)
	done4 := a.Branch()

	e.f.patchBranch19(lt4, a.Len())
	a.CmpImm64(X16, 2)
	lt2 := a.Bcond(condB)
	// 2..3B: halfword + trailing byte, load-all before store-all.
	a.SubImm64(X16, X16, 1)
	a.Ldrh(X17, X1, 0)
	a.Add64(X1, X1, X16)
	a.Ldrb(X1, X1, 0)
	a.Strh(X17, X0, 0)
	a.Add64(X0, X0, X16)
	a.Strb(X1, X0, 0)
	done2 := a.Branch()

	e.f.patchBranch19(lt2, a.Len())
	// 1B.
	a.Ldrb(X17, X1, 0)
	a.Strb(X17, X0, 0)
	done1 := a.Branch()

	// Large copies (> 64B): check dst == src and overlap direction.
	e.f.patchBranch19(gt64, a.Len())
	a.Sub64(X17, X0, X1)
	doneSame := a.Cbz64(X17)
	e.f.cmpRR(X17, X16, true) // (uint64)(dst - src) < count iff src < dst < src+count
	bwdBr := a.Bcond(condB)

	// Forward copy (> 64B): software-pipelined 32B-aligned loop with branchless
	// overlapping 32B tail (matching platform memmove).
	// - Disjoint & >= 16 KiB: LDNP + STNP (streaming, avoids L1/L2 write-allocate).
	// - Disjoint & < 16 KiB:  LDNP + STP  (keeps destination warm without polluting L1 with source).
	// - Forward overlap (dst < src < dst+count): LDP + STP (safe even for src == dst+1 because
	//   q15,q31 and q0,q1 are preloaded ahead of the store, and x1 >= dst+33 > dst+32).
	emitFwdPipelined := func(ntLoad, ntStore bool) int {
		load32 := func(qA, qB Reg, base Reg, off int32) {
			if ntLoad {
				a.LdnpQ(qA, qB, base, off)
			} else {
				a.LdpQ(qA, qB, base, off)
			}
		}
		store32 := func(qA, qB Reg, base Reg, off int32) {
			if ntStore {
				a.StnpQ(qA, qB, base, off)
			} else {
				a.StpQ(qA, qB, base, off)
			}
		}
		load32(15, 31, X1, 0)
		a.AndImm64(X17, X0, 31)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 32) // advance = 32 - (dst & 31) in [1..32]
		a.Add64(X1, X1, X17)
		load32(0, 1, X1, 0)
		a.AddImm64(X1, X1, 32)
		store32(15, 31, X0, 0)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 65 - 32 = 33
		a.SubsImm64(X16, X16, 64)
		skipLoop := a.Bcond(condBE) // R <= 64 -> X16 in [-31..0]
		loopTop := a.Len()
		store32(0, 1, X0, 0)
		a.AddImm64(X0, X0, 32)
		load32(0, 1, X1, 0)
		a.AddImm64(X1, X1, 32)
		a.SubsImm64(X16, X16, 32)
		e.f.patchBranch19(a.Bcond(condA), loopTop)
		e.f.patchBranch19(skipLoop, a.Len())
		a.Add64(X1, X1, X16)
		load32(15, 31, X1, 0)
		store32(0, 1, X0, 0)
		a.Add64(X0, X0, X16)
		store32(15, 31, X0, 32)
		return a.Branch()
	}

	// Forward copy (> 64B):
	// - Disjoint & >= 256 KiB: 128B-aligned software-pipelined LDNP + STNP (streaming DRAM bandwidth).
	// - Disjoint & 320B..<256 KiB: 128B-aligned software-pipelined LDP + STP (full L1/L2 cache bandwidth,
	//   avoiding non-temporal L2 eviction on cache-resident buffers).
	// - Small disjoint (65..319B) or forward overlap (dst < src < dst+count): 32B-aligned cached LDP + STP.
	emitFwd128 := func(nt bool) int {
		load32 := func(qA, qB Reg, base Reg, off int32) {
			if nt {
				a.LdnpQ(qA, qB, base, off)
			} else {
				a.LdpQ(qA, qB, base, off)
			}
		}
		store32 := func(qA, qB Reg, base Reg, off int32) {
			if nt {
				a.StnpQ(qA, qB, base, off)
			} else {
				a.StpQ(qA, qB, base, off)
			}
		}
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		a.AndImm64(X17, X0, 127)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 128) // advance = 128 - (dst & 127) in [1..128]
		a.Add64(X1, X1, X17)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 320 - 128 = 192
		// Preload first 64B chunk into (q0, q1, q15, q31); X1 advances to src_cur + 64.
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		a.AddImm64(X1, X1, 64)
		a.SubsImm64(X16, X16, 192)
		skip128 := a.Bcond(condBE) // R == 192 -> X16 == 0, drain + 128B tail covers all 192B
		loop128 := a.Len()
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		a.AddImm64(X0, X0, 128)
		a.AddImm64(X1, X1, 128)
		a.SubsImm64(X16, X16, 128)
		e.f.patchBranch19(a.Bcond(condA), loop128) // b.hi: R > 192
		e.f.patchBranch19(skip128, a.Len())
		// Drain preloaded 64B and cover remaining 1..128B with an overlapping 128B tail:
		// X1+X16 = src_end - 128, X0+X16+64 = dst_end - 128.
		store32(0, 1, X0, 0)
		store32(15, 31, X0, 32)
		a.Add64(X1, X1, X16)
		a.Add64(X0, X0, X16)
		load32(0, 1, X1, 0)
		load32(15, 31, X1, 32)
		store32(0, 1, X0, 64)
		store32(15, 31, X0, 96)
		load32(0, 1, X1, 64)
		load32(15, 31, X1, 96)
		store32(0, 1, X0, 128)
		store32(15, 31, X0, 160)
		return a.Branch()
	}

	// Streaming 128B-ahead software-pipelined cache-line copy (>= 256 KiB, disjoint):
	// Temporarily save q2..q5 on SP (64B) so we keep 128B preloaded ahead of stores
	// (2x the prefetch distance of the 4-reg tier) while issuing aligned 128B STNP lines.
	emitFwd128NT := func() int {
		a.SubImm64(SP, SP, 64)
		a.StpQ(2, 3, SP, 0)
		a.StpQ(4, 5, SP, 32)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AndImm64(X17, X0, 127)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 128) // advance = 128 - (dst & 127) in [1..128]
		a.Add64(X1, X1, X17)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17) // remaining R >= 256 KiB - 128
		// Preload full 128B ahead into (q0..q3, q4,q5,q15,q31); X1 advances by 128.
		// Main loop is 256B-unrolled (2x 128B aligned STNP cache lines per iter)
		// to halve pointer/branch overhead on multi-megabyte streaming copies.
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.AddImm64(X1, X1, 128)
		a.SubsImm64(X16, X16, 384)
		loop256 := a.Len()
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 128)
		a.StnpQ(2, 3, X0, 160)
		a.LdnpQ(0, 1, X1, 128)
		a.LdnpQ(2, 3, X1, 160)
		a.StnpQ(4, 5, X0, 192)
		a.StnpQ(15, 31, X0, 224)
		a.LdnpQ(4, 5, X1, 192)
		a.LdnpQ(15, 31, X1, 224)
		a.AddImm64(X0, X0, 256)
		a.AddImm64(X1, X1, 256)
		a.SubsImm64(X16, X16, 256)
		e.f.patchBranch19(a.Bcond(condA), loop256)
		// Drain preloaded 128B to [X0..X0+127]; remaining R_tail = X16 + 256 in [1..256].
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AddImm64(X0, X0, 128)
		a.AddImm64(X16, X16, 128)
		a.CmpImm64(X16, 0)
		skipTail128 := a.Bcond(condLE) // signed <= 0 iff R_tail <= 128
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.AddImm64(X1, X1, 128)
		a.AddImm64(X0, X0, 128)
		a.SubImm64(X16, X16, 128)
		e.f.patchBranch19(skipTail128, a.Len())
		// Final overlapping 128B tail: X16 in [-127..0] -> X1+X16 = src_end-128, X0+X16 = dst_end-128.
		a.Add64(X1, X1, X16)
		a.Add64(X0, X0, X16)
		a.LdnpQ(0, 1, X1, 0)
		a.LdnpQ(2, 3, X1, 32)
		a.LdnpQ(4, 5, X1, 64)
		a.LdnpQ(15, 31, X1, 96)
		a.StnpQ(0, 1, X0, 0)
		a.StnpQ(2, 3, X0, 32)
		a.StnpQ(4, 5, X0, 64)
		a.StnpQ(15, 31, X0, 96)
		a.LdpQ(2, 3, SP, 0)
		a.LdpQ(4, 5, SP, 32)
		a.AddImm64(SP, SP, 64)
		return a.Branch()
	}

	a.Sub64(X17, X1, X0)
	e.f.cmpRR(X17, X16, true) // unsigned (src - dst) < count iff dst < src < dst+count
	fwdOverlapBr := a.Bcond(condB)

	a.CmpImm64(X16, 320)
	fwdSmallBr := a.Bcond(condB)

	a.CmpImm64LSL12(X16, 0x40000) // 256 KiB
	fwdMedDisjointBr := a.Bcond(condB)

	doneFwdNT := emitFwd128NT()

	e.f.patchBranch19(fwdMedDisjointBr, a.Len())
	doneFwdDisjoint := emitFwd128(false)

	e.f.patchBranch19(fwdSmallBr, a.Len())
	e.f.patchBranch19(fwdOverlapBr, a.Len())
	fwdEnd := emitFwdPipelined(false, false)

	// Backward copy (> 64B, src < dst < src + count): 64B Q-pair loop, bit-tested tail.
	e.f.patchBranch19(bwdBr, a.Len())
	a.Add64(X0, X0, X16)
	a.Add64(X1, X1, X16)
	bwd64 := a.Len()
	a.SubImm64(X1, X1, 64)
	a.SubImm64(X0, X0, 64)
	// Load full 64B before storing any byte so even dst-src == 1 is exact.
	a.LdpQ(0, 1, X1, 0)
	a.LdpQ(15, 31, X1, 32)
	a.StpQ(15, 31, X0, 32)
	a.StpQ(0, 1, X0, 0)
	a.SubImm64(X16, X16, 64)
	a.CmpImm64(X16, 64)
	e.f.patchBranch19(a.Bcond(condAE), bwd64)

	a.TstImm64(X16, 32)
	skipB32 := a.Bcond(condE)
	a.SubImm64(X1, X1, 32)
	a.SubImm64(X0, X0, 32)
	a.LdpQ(0, 1, X1, 0)
	a.StpQ(0, 1, X0, 0)
	e.f.patchBranch19(skipB32, a.Len())

	a.TstImm64(X16, 16)
	skipB16 := a.Bcond(condE)
	a.SubImm64(X1, X1, 16)
	a.SubImm64(X0, X0, 16)
	a.LdrQ(0, X1, 0)
	a.StrQ(X0, 0, 0)
	e.f.patchBranch19(skipB16, a.Len())

	a.TstImm64(X16, 8)
	skipB8 := a.Bcond(condE)
	a.SubImm64(X1, X1, 8)
	a.SubImm64(X0, X0, 8)
	a.Load64(X17, X1, 0)
	a.Store64(X17, X0, 0)
	e.f.patchBranch19(skipB8, a.Len())

	a.TstImm64(X16, 4)
	skipB4 := a.Bcond(condE)
	a.SubImm64(X1, X1, 4)
	a.SubImm64(X0, X0, 4)
	a.Load32(X17, X1, 0)
	a.Store32(X17, X0, 0)
	e.f.patchBranch19(skipB4, a.Len())

	a.TstImm64(X16, 2)
	skipB2 := a.Bcond(condE)
	a.SubImm64(X1, X1, 2)
	a.SubImm64(X0, X0, 2)
	a.Ldrh(X17, X1, 0)
	a.Strh(X17, X0, 0)
	e.f.patchBranch19(skipB2, a.Len())

	a.TstImm64(X16, 1)
	skipB1 := a.Bcond(condE)
	a.SubImm64(X1, X1, 1)
	a.SubImm64(X0, X0, 1)
	a.Ldrb(X17, X1, 0)
	a.Strb(X17, X0, 0)
	e.f.patchBranch19(skipB1, a.Len())

	endPC := a.Len()
	e.f.patchBranch19(doneZero, endPC)
	e.f.patchBranch26(done33, endPC)
	e.f.patchBranch26(done16, endPC)
	e.f.patchBranch26(done8, endPC)
	e.f.patchBranch26(done4, endPC)
	e.f.patchBranch26(done2, endPC)
	e.f.patchBranch26(done1, endPC)
	e.f.patchBranch19(doneSame, endPC)
	e.f.patchBranch26(doneFwdNT, endPC)
	e.f.patchBranch26(doneFwdDisjoint, endPC)
	e.f.patchBranch26(fwdEnd, endPC)
}

func (e *zColdEmitter) emitMemFill(nd *irNode) {
	e.clobberX16()
	e.clobberFlags()
	e.clobberScratchGP()
	e.clobberScratchFP()
	defer e.clobberX16()
	defer e.clobberScratchGP()
	defer e.clobberScratchFP()
	a := e.f.a
	rDst := e.loadGP(nd.Arg0, X0)
	if e.ir.MemAddr64 {
		a.MovReg64(X0, rDst)
	} else {
		a.MovReg32(X0, rDst)
	}

	valNd := &e.ir.Nodes[nd.Arg1]
	isConstVal := valNd.Op == irConstI32
	var constByte uint8
	if isConstVal {
		constByte = uint8(valNd.Imm64)
	}
	prepFillReg := func() Reg {
		if isConstVal {
			if constByte == 0 {
				return a64.XZR
			}
			a.MovImm64(X1, uint64(constByte)*0x0101010101010101)
			return X1
		}
		rVal := e.loadGP(nd.Arg1, X1)
		a.AndImm32(X1, rVal, 0xFF)
		a.MovImm64(X17, 0x0101010101010101)
		a.Mul64(X1, X1, X17)
		return X1
	}

	// Fast path: small constant length (<= 64B) unrolled straight-line.
	if cntNd := &e.ir.Nodes[nd.Arg2]; (!e.ir.MemAddr64 && cntNd.Op == irConstI32) || (e.ir.MemAddr64 && cntNd.Op == irConstI64 && cntNd.Imm64 <= 64) {
		n := uint32(cntNd.Imm64)
		if n <= 64 {
			e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
			if n > 0 {
				a.SubsImm64(X17, X17, n)
				e.f.trapIf(condB, trapMemOOB)
			}
			e.f.cmpRR(X0, X17, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			fillReg := prepFillReg()
			a.Add64(X0, X0, linMemReg)
			ni := int32(n)
			switch {
			case n == 1:
				a.Strb(fillReg, X0, 0)
			case n == 2:
				a.Strh(fillReg, X0, 0)
			case n == 3:
				a.Strh(fillReg, X0, 0)
				a.Strb(fillReg, X0, 2)
			case n == 4:
				a.Store32(fillReg, X0, 0)
			case n < 8:
				a.Stur32(fillReg, X0, 0)
				a.Stur32(fillReg, X0, ni-4)
			case n == 8:
				a.Store64(fillReg, X0, 0)
			case n < 16:
				a.Stur64(fillReg, X0, 0)
				a.Stur64(fillReg, X0, ni-8)
			default: // 16..64
				off := int32(0)
				for ; off+16 <= ni; off += 16 {
					a.StpOffset(fillReg, fillReg, X0, off)
				}
				rem := ni - off
				if rem > 8 {
					a.Stur64(fillReg, X0, ni-16)
					a.Stur64(fillReg, X0, ni-8)
				} else if rem > 0 {
					a.Stur64(fillReg, X0, ni-8)
				}
			}
			return
		}
	}

	rCnt := e.loadGP(nd.Arg2, X16)
	if e.ir.MemAddr64 {
		a.MovReg64(X16, rCnt)
	} else {
		a.MovReg32(X16, rCnt)
	}

	// Exact Wasm 3.0 bounds check (including count == 0).
	e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
	a.Subs64(X17, X17, X16)
	e.f.trapIf(condB, trapMemOOB)
	e.f.cmpRR(X0, X17, true)
	e.f.trapIf(condA, trapMemOOB)

	doneZero := a.Cbz64(X16)
	fillReg := prepFillReg()
	if isConstVal {
		a.NeonMoviB(0, constByte)
	} else {
		a.NeonDupGprB(0, fillReg)
	}
	a.Add64(X0, X0, linMemReg)

	// Small/medium fills (< 64B): branchless overlapping stores.
	a.CmpImm64(X16, 64)
	ge64 := a.Bcond(condAE)

	a.CmpImm64(X16, 32)
	lt32 := a.Bcond(condB)
	a.StpQ(0, 0, X0, 0)
	a.Add64(X17, X0, X16)
	a.StpQ(0, 0, X17, -32)
	doneF32 := a.Branch()

	e.f.patchBranch19(lt32, a.Len())
	a.CmpImm64(X16, 16)
	lt16 := a.Bcond(condB)
	a.StrQ(X0, 0, 0)
	a.Add64(X17, X0, X16)
	a.StrQ(X17, -16, 0)
	doneF16 := a.Branch()

	e.f.patchBranch19(lt16, a.Len())
	a.CmpImm64(X16, 8)
	lt8 := a.Bcond(condB)
	a.Store64(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.Stur64(fillReg, X17, -8)
	doneF8 := a.Branch()

	e.f.patchBranch19(lt8, a.Len())
	a.CmpImm64(X16, 4)
	lt4 := a.Bcond(condB)
	a.Store32(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.Stur32(fillReg, X17, -4)
	doneF4 := a.Branch()

	e.f.patchBranch19(lt4, a.Len())
	a.CmpImm64(X16, 2)
	lt2 := a.Bcond(condB)
	a.Strh(fillReg, X0, 0)
	a.Add64(X17, X0, X16)
	a.SubImm64(X17, X17, 1)
	a.Strb(fillReg, X17, 0)
	doneF2 := a.Branch()

	e.f.patchBranch19(lt2, a.Len())
	a.Strb(fillReg, X0, 0)
	doneF1 := a.Branch()

	// Large fills (>= 64B): DC ZVA for >= 32 KiB zero fills (matching platform bzero,
	// avoiding MRS DCZID_EL0 and cache eviction on < 32 KiB allocations), non-temporal
	// STNP for >= 32 KiB non-zero fills, and 64B-aligned STP loop for 64B..32 KiB.
	e.f.patchBranch19(ge64, a.Len())
	var doneZVA, doneNTFill int
	hasDoneZVA := false
	hasDoneNTFill := false
	if isConstVal && constByte == 0 {
		// X1 is free when fillReg == XZR; use it for DC ZVA block size (64 or 128).
		// Use >= 128 KiB threshold so L1-resident scratch buffers stay cached.
		a.CmpImm64LSL12(X16, 0x20000)
		skipZVA := a.Bcond(condB)
		a.ReadDCZID(X17)
		a.AndImm32(X17, X17, 31)
		a.SubImm32(X17, X17, 4)
		a.CmpImm32(X17, 1)
		unsupZVA := a.Bcond(condA)
		a.MovImm64(X1, 64)
		a.Lslv64(X1, X1, X17)
		// Non-temporal 128B prefix covers up to the next 64B or 128B ZVA block boundary.
		for off := int32(0); off < 128; off += 32 {
			a.StnpQ(0, 0, X0, off)
		}
		a.SubImm64(X17, X1, 1)
		a.And64(X17, X0, X17)
		a.Sub64(X17, X1, X17) // advance in [1..zvaSize]
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17)
		// Bottom-tested 4-instruction DC ZVA loop (1 branch per cache line).
		a.Subs64(X16, X16, X1)
		skipZVALoop := a.Bcond(condB)
		zvaLoop := a.Len()
		a.ZeroCacheLine(X0)
		a.Add64(X0, X0, X1)
		a.Subs64(X16, X16, X1)
		e.f.patchBranch19(a.Bcond(condAE), zvaLoop)
		e.f.patchBranch19(skipZVALoop, a.Len())
		a.Add64(X16, X16, X1)
		// Remaining X16 < zvaSize <= 128; original count >= 32768 >= 128, so an
		// overlapping 128B STNP tail at [end-128, end) finishes branchlessly.
		a.Add64(X0, X0, X16)
		a.StnpQ(0, 0, X0, -128)
		a.StnpQ(0, 0, X0, -96)
		a.StnpQ(0, 0, X0, -64)
		a.StnpQ(0, 0, X0, -32)
		doneZVA = a.Branch()
		hasDoneZVA = true
		e.f.patchBranch19(skipZVA, a.Len())
		e.f.patchBranch19(unsupZVA, a.Len())
	} else {
		// Non-zero fill >= 128 KiB: 64B-aligned non-temporal STNP loop.
		a.CmpImm64LSL12(X16, 0x20000)
		skipNTFill := a.Bcond(condB)
		a.StnpQ(0, 0, X0, 0)
		a.StnpQ(0, 0, X0, 32)
		a.AndImm64(X17, X0, 63)
		a.Sub64(X17, a64.XZR, X17)
		a.AddImm64(X17, X17, 64)
		a.Add64(X0, X0, X17)
		a.Sub64(X16, X16, X17)
		a.SubsImm64(X16, X16, 64)
		skipNTLoop := a.Bcond(condB)
		ntFillLoop := a.Len()
		a.StnpQ(0, 0, X0, 0)
		a.StnpQ(0, 0, X0, 32)
		a.AddImm64(X0, X0, 64)
		a.SubsImm64(X16, X16, 64)
		e.f.patchBranch19(a.Bcond(condAE), ntFillLoop)
		e.f.patchBranch19(skipNTLoop, a.Len())
		a.AddImm64(X16, X16, 64)
		a.Add64(X0, X0, X16)
		a.StnpQ(0, 0, X0, -64)
		a.StnpQ(0, 0, X0, -32)
		doneNTFill = a.Branch()
		hasDoneNTFill = true
		e.f.patchBranch19(skipNTFill, a.Len())
	}

	// Cached fill (64B .. <32 KiB): align dst to 64B, stream 64B per iteration, then
	// cover the tail with a single branchless overlapping 64B store.
	a.StpQ(0, 0, X0, 0)
	a.StpQ(0, 0, X0, 32)
	a.AndImm64(X17, X0, 63)
	a.Sub64(X17, a64.XZR, X17)
	a.AddImm64(X17, X17, 64) // advance = 64 - (dst & 63) in [1..64]
	a.Add64(X0, X0, X17)
	a.Sub64(X16, X16, X17)
	a.SubsImm64(X16, X16, 64)
	skipF64 := a.Bcond(condB)
	fill64 := a.Len()
	a.StpQ(0, 0, X0, 0)
	a.StpQ(0, 0, X0, 32)
	a.AddImm64(X0, X0, 64)
	a.SubsImm64(X16, X16, 64)
	e.f.patchBranch19(a.Bcond(condAE), fill64)
	e.f.patchBranch19(skipF64, a.Len())
	a.AddImm64(X16, X16, 64)

	// Final overlapping 64B store covers [end-64, end) since original count >= 64.
	a.Add64(X0, X0, X16)
	a.StpQ(0, 0, X0, -64)
	a.StpQ(0, 0, X0, -32)

	endPC := a.Len()
	if hasDoneZVA {
		e.f.patchBranch26(doneZVA, endPC)
	}
	if hasDoneNTFill {
		e.f.patchBranch26(doneNTFill, endPC)
	}
	e.f.patchBranch19(doneZero, endPC)
	e.f.patchBranch26(doneF32, endPC)
	e.f.patchBranch26(doneF16, endPC)
	e.f.patchBranch26(doneF8, endPC)
	e.f.patchBranch26(doneF4, endPC)
	e.f.patchBranch26(doneF2, endPC)
	e.f.patchBranch26(doneF1, endPC)
}

func (e *zColdEmitter) emitThrow(nd *irNode) {
	a := e.f.a
	tag := nd.Imm32
	tagType, ok := moduleTagType(e.f.m, tag)
	if !ok {
		e.f.trapAlways(trapUnhandledException)
		return
	}
	var ft wasm.CompType
	if !e.f.m.ResolveTypeFunc(tagType.Type.Index, &ft) {
		e.f.trapAlways(trapUnhandledException)
		return
	}
	e.clobberX16()
	e.clobberFlags()
	noHandler := a.Cbz64(ehReg)
	if len(e.modGlobals) > 0 {
		e.f.storeGlobalPins(X16, true)
	}
	e.f.ld64(X16, linMemReg, -int32(offEHTagDirPtr))
	if tag <= 4095 {
		e.f.ld64(X16, X16, int32(tag*8))
	} else {
		a.MovImm64(X17, uint64(tag)*8)
		a.Add64(X16, X16, X17)
		e.f.ld64(X16, X16, 0)
	}
	e.f.st64(ehReg, ehTagOff, X16)
	var gcLanes uint32
	for i, typ := range ft.Params {
		argID := e.ir.ExtraArgs[nd.Arg0+uint16(i)]
		lane := shared.EHPayloadLane(e.f.m, typ, i)
		gcLanes |= 1 << lane
		mt := t2.MachineTypeOf(typ)
		if mt == t2.MtF32 || mt == t2.MtF64 {
			rFP := e.loadFP(argID, 15)
			a.FmovToGpr(X16, rFP, mt == t2.MtF64)
			e.f.st64(ehReg, ehPayloadOff(lane), X16)
		} else {
			rGP := e.loadGP(argID, X16)
			if mt == t2.MtI32 {
				a.MovReg32(X16, rGP)
				rGP = X16
			}
			e.f.st64(ehReg, ehPayloadOff(lane), rGP)
		}
	}
	for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
		if gcLanes&(1<<lane) == 0 {
			e.f.st64(ehReg, ehPayloadOff(lane), ZR)
		}
	}
	e.f.ld64(X17, ehReg, ehSavedSPOff)
	e.f.ld64(X16, ehReg, ehTargetOff)
	a.AddImm64(SP, X17, 0)
	a.Br(X16)
	e.f.patchBranch19(noHandler, a.Len())
	e.f.trapAlways(trapUnhandledException)
}
