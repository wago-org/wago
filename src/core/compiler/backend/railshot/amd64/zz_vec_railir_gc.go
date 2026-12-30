// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"math/bits"

	v6gc "github.com/wago-org/wago/internal/gc"
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type irHdrStub struct {
	jzOff     int
	retOff    int
	dst       Reg
	typeIndex uint32
}

type irStructAllocStub struct {
	brCtx      int
	brLimit    int
	brHdr      int
	resumeOff  int
	typeIdx    uint32
	pos        int32
	blk        uint16
	dstReg     Reg
	dstSlot    int16
	zeroFields bool
}

type irArrayAllocStub struct {
	brDirect    int
	brCtx       int
	brLen       int
	brLimit     int
	brHdr       int
	resumeOff   int
	typeIdx     uint32
	pos         int32
	blk         uint16
	dstReg      Reg
	dstSlot     int16
	lenIsConst  bool
	lenConst    uint32
	lenReg      Reg
	lenSlot     int16
	hasInit     bool
	initIsConst bool
	initIsFloat bool
	initConst   uint64
	initReg     Reg
	initSlot    int16
}

type irRefBarrierStub struct {
	branchAt  int
	resumeOff int
	baseID    uint16
	valID     uint16
	disp      int32
	size      int
}

var coldSaveGPRegsAMD64 = [...]Reg{RAX, RCX, RDX, RSI, RDI, RBP, R8, R9, R10, R11, R14, R15}

func coldGPRegOffAMD64(r Reg) int32 {
	for i, gr := range coldSaveGPRegsAMD64 {
		if gr == r {
			return int32(i) * 8
		}
	}
	return -1
}

const coldSaveBytesAMD64 = 12*8 + 16*16 // 88B GP (+8B pad to 96B) + 256B XMM0..15 = 352B (16B aligned)

func sigFitsV6WrapperABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 4 || len(ft.Params) > 256 {
		return false
	}
	for _, pt := range ft.Params {
		if !t2.IsIntValType(pt) && !t2.IsFloatValType(pt) && pt.Kind() != wasm.ValRef {
			return false
		}
	}
	for _, rt := range ft.Results {
		if !t2.IsIntValType(rt) && !t2.IsFloatValType(rt) && rt.Kind() != wasm.ValRef {
			return false
		}
	}
	return true
}

type zColdEmitter struct{ *irEmitter }

func (e *zColdEmitter) emitV6LoadExpectedHeaderInline(dst Reg, typeIndex uint32) {
	a := e.f.a
	if typeIndex < v6gc.CtxInlineHeaderCount {
		a.Load32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		a.TestSelf(dst, false)
		jzOff := a.JccPlaceholder(condE)
		e.hdrStubs = append(e.hdrStubs, irHdrStub{
			jzOff:     jzOff,
			retOff:    a.Len(),
			dst:       dst,
			typeIndex: typeIndex,
		})
		return
	}
	a.Load64(dst, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		a.Load32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		a.Load64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
		a.Load32(dst, dst, int32(typeIndex*4))
	}
}

func (e *zColdEmitter) emitV6HdrStubs() {
	a := e.f.a
	for i := range e.hdrStubs {
		hs := &e.hdrStubs[i]
		a.PatchRel32(hs.jzOff, a.Len())
		a.Load64(hs.dst, RBX, -int32(abi.GCNativeViewPtrOffset))
		a.Load32(hs.dst, hs.dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+hs.typeIndex*4))
		a.JmpBack(hs.retOff)
	}
}

func (e *zColdEmitter) emitGCV6Op(nd *irNode) {
	a := e.f.a
	loadGCRefIdx := func(refID uint16) Reg {
		rRef := e.loadGP(refID, RAX)
		rn := &e.ir.Nodes[refID]
		if rn.Op == irGCV6StructAlloc || rn.Op == irGCV6ArrayAlloc {
			return rRef
		}
		e.raxVal = railIRNoVal
		a.MovRegReg32(RAX, rRef)
		return RAX
	}
	switch nd.Op {
	case irGCV6Decode:
		rIdx := loadGCRefIdx(nd.Arg0)
		d := e.destGP(nd, RAX)
		a.LeaScaled(d, gcCageBaseReg, rIdx, 2, 0)
		e.commitGP(nd, d)

	case irGCV6AsNonNull:
		rRef := e.loadGP(nd.Arg0, RAX)
		if nd.Sub == 0 {
			a.TestSelf(rRef, true)
			e.f.trapIf(condE, trapNullReference)
		}
		d := e.destGP(nd, RAX)
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		e.commitGP(nd, d)

	case irGCV6ArrayLen:
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irGCV6Decode {
			rIdx := loadGCRefIdx(e.ir.Nodes[nd.Arg0].Arg0)
			d := e.destGP(nd, RAX)
			a.LoadIdxScaled(d, gcCageBaseReg, rIdx, 2, v6types.ArrayLengthOffset, 4, false, false)
			e.commitGP(nd, d)
			return
		}
		rAddr := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		a.Load32(d, rAddr, v6types.ArrayLengthOffset)
		e.commitGP(nd, d)

	case irGCV6BoundsCheck:
		e.zfVal, e.zfSignValid = railIRNoVal, false
		e.cmpFlagVal = railIRNoVal
		if idxNd := &e.ir.Nodes[nd.Arg0]; idxNd.Op == irConstI32 {
			c := uint32(idxNd.Imm64)
			if c == 0 {
				rLen := e.loadGP(nd.Arg1, RDX)
				a.TestSelf(rLen, false)
				e.f.trapIf(condE, trapCastFailure)
				return
			}
			if c <= 0x7FFF_FFFF {
				rLen := e.loadGP(nd.Arg1, RDX)
				a.AluRI(7, rLen, int32(c), false)
				e.f.trapIf(condBE, trapCastFailure)
				return
			}
		}
		rIdx := e.loadGP(nd.Arg0, RAX)
		rLen := e.loadGP(nd.Arg1, RDX)
		a.Cmp32(rIdx, rLen)
		e.f.trapIf(condAE, trapCastFailure)

	case irGCV6StructGet:
		sub := nd.Sub &^ irMemFlagMask
		size := irMemSizeBytes(sub)
		disp := int32(nd.Imm32)
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irGCV6Decode {
			rIdx := loadGCRefIdx(e.ir.Nodes[nd.Arg0].Arg0)
			if sub == irMemF32 || sub == irMemF64 {
				d := e.destFP(nd, 0)
				a.FLoadIdxScaled(d, gcCageBaseReg, rIdx, 2, disp, sub == irMemF64)
				e.commitFP(nd, d)
				return
			}
			signed, wide := irMemSignedWide(sub)
			d := e.destGP(nd, RAX)
			a.LoadIdxScaled(d, gcCageBaseReg, rIdx, 2, disp, size, signed, wide)
			e.commitGP(nd, d)
			return
		}
		base := e.loadGP(nd.Arg0, RAX)
		if sub == irMemF32 || sub == irMemF64 {
			d := e.destFP(nd, 0)
			a.FLoadDisp(d, base, disp, sub == irMemF64)
			e.commitFP(nd, d)
			return
		}
		signed, wide := irMemSignedWide(sub)
		d := e.destGP(nd, RAX)
		if !signed && size == 4 {
			a.Load32(d, base, disp)
		} else if !signed && size == 8 {
			a.Load64(d, base, disp)
		} else {
			a.LoadIdx(d, base, RSP, disp, size, signed, wide)
		}
		e.commitGP(nd, d)

	case irGCV6StructSet:
		sub := nd.Sub &^ irMemFlagMask
		size := irMemSizeBytes(sub)
		disp := int32(nd.Imm32)
		if nd.Sub&irMemRefBarrierFlag != 0 {
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.xmm0Val = railIRNoVal
			isNonHeap := isNonHeapGCRefStore(e.ir, nd.Arg1)
			barrierOff := int32(v6gc.CtxOffBarrierFlags)
			if isNonHeap {
				barrierOff = int32(v6gc.CtxOffMarkActive)
			}
			a.CmpImm32Mem(gcMutatorCtxReg, barrierOff, 0)
			brAt := a.JccPlaceholder(condNE)
			base := e.loadGP(nd.Arg0, RAX)
			v := e.loadGP(nd.Arg1, RDX)
			if size == 4 {
				a.Store32(base, disp, v)
			} else {
				a.Store64(base, disp, v)
			}
			e.refBarrierStubs = append(e.refBarrierStubs, irRefBarrierStub{
				branchAt:  brAt,
				resumeOff: a.Len(),
				baseID:    nd.Arg0,
				valID:     nd.Arg1,
				disp:      disp,
				size:      size,
			})
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.xmm0Val = railIRNoVal
			return
		}
		if int(nd.Arg0) < len(e.fused) && e.fused[nd.Arg0] && e.ir.Nodes[nd.Arg0].Op == irGCV6Decode {
			if sub == irMemF32 || sub == irMemF64 {
				v := e.loadFP(nd.Arg1, 0)
				rIdx := loadGCRefIdx(e.ir.Nodes[nd.Arg0].Arg0)
				a.FStoreIdxScaled(gcCageBaseReg, rIdx, v, 2, disp, sub == irMemF64)
				return
			}
			rIdx := loadGCRefIdx(e.ir.Nodes[nd.Arg0].Arg0)
			v := e.loadGP(nd.Arg1, RDX)
			a.StoreIdxScaled(gcCageBaseReg, rIdx, v, 2, disp, size)
			return
		}
		if sub == irMemF32 || sub == irMemF64 {
			v := e.loadFP(nd.Arg1, 0)
			base := e.loadGP(nd.Arg0, RAX)
			a.FStoreDisp(base, disp, v, sub == irMemF64)
			return
		}
		base := e.loadGP(nd.Arg0, RAX)
		v := e.loadGP(nd.Arg1, RDX)
		if size == 4 {
			a.Store32(base, disp, v)
		} else if size == 8 {
			a.Store64(base, disp, v)
		} else {
			a.StoreIdx(base, RSP, v, disp, size)
		}

	case irGCV6StructAlloc:
		e.emitGCV6StructAlloc(nd)

	case irGCV6ArrayAlloc:
		e.emitGCV6ArrayAlloc(nd)

	case irGCV6ArrayLoad:
		sub := nd.Sub &^ irMemFlagMask
		size := irMemSizeBytes(sub)
		var scale uint8
		switch size {
		case 2:
			scale = 1
		case 4:
			scale = 2
		case 8:
			scale = 3
		}
		base := e.loadGP(nd.Arg0, RAX)
		idxNd := &e.ir.Nodes[nd.Arg1]
		if idxNd.Op == irConstI32 {
			disp64 := uint64(uint32(idxNd.Imm64)) << scale
			if disp64 <= 0x7FFF_FFFF {
				disp := int32(disp64)
				if sub == irMemF32 || sub == irMemF64 {
					d := e.destFP(nd, 0)
					a.FLoadDisp(d, base, disp, sub == irMemF64)
					e.commitFP(nd, d)
					return
				}
				signed, wide := irMemSignedWide(sub)
				d := e.destGP(nd, RAX)
				if !signed && size == 4 {
					a.Load32(d, base, disp)
				} else if !signed && size == 8 {
					a.Load64(d, base, disp)
				} else {
					a.LoadIdx(d, base, RSP, disp, size, signed, wide)
				}
				e.commitGP(nd, d)
				return
			}
		}
		rIdx := e.loadGP(nd.Arg1, RDX)
		idxReg := rIdx
		idxOp := idxNd.Op
		if idxOp == irParam || idxOp == irPhi || idxOp == irGlobalGet || idxOp == irCall || idxOp == irCallIndirect || idxOp == irCopy || idxOp == irI32Smulh || idxOp == irSelect {
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			a.MovRegReg32(RDX, rIdx)
			idxReg = RDX
		}
		if sub == irMemF32 || sub == irMemF64 {
			d := e.destFP(nd, 0)
			a.FLoadIdxScaled(d, base, idxReg, scale, 0, sub == irMemF64)
			e.commitFP(nd, d)
			return
		}
		signed, wide := irMemSignedWide(sub)
		d := e.destGP(nd, RAX)
		a.LoadIdxScaled(d, base, idxReg, scale, 0, size, signed, wide)
		e.commitGP(nd, d)

	case irGCV6ElemAddr:
		base := e.loadGP(nd.Arg0, RAX)
		idxNd := &e.ir.Nodes[nd.Arg1]
		if idxNd.Op == irConstI32 {
			disp64 := uint64(uint32(idxNd.Imm64)) << nd.Sub
			if disp64 <= 0x7FFF_FFFF {
				d := e.destGP(nd, RAX)
				if disp64 == 0 {
					if d != base {
						a.MovReg64(d, base)
					}
				} else {
					a.LeaDisp(d, base, int32(disp64))
				}
				e.commitGP(nd, d)
				return
			}
		}
		rIdx := e.loadGP(nd.Arg1, RDX)
		idxReg := rIdx
		idxOp := idxNd.Op
		if idxOp == irParam || idxOp == irPhi || idxOp == irGlobalGet || idxOp == irCall || idxOp == irCallIndirect || idxOp == irCopy || idxOp == irI32Smulh || idxOp == irSelect {
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			a.MovRegReg32(RDX, rIdx)
			idxReg = RDX
		}
		d := e.destGP(nd, RAX)
		a.LeaScaled(d, base, idxReg, nd.Sub, 0)
		e.commitGP(nd, d)

	case irGCV6RefFunc:
		d := e.destGP(nd, RAX)
		a.Load64(d, RBX, -int32(offFuncRefDescPtr))
		a.TestSelf(d, true)
		e.f.trapIf(condE, trapIndirectOOB)
		off := int32((nd.Imm32 + 1) * runtime.FuncRefDescBytes)
		a.LeaDisp(d, d, off)
		e.commitGP(nd, d)

	case irGCV6TypeHeader:
		d := e.destGP(nd, RAX)
		e.emitV6LoadExpectedHeaderInline(d, nd.Imm32)
		e.commitGP(nd, d)

	case irGCV6RefTest:
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		rRef := e.loadGP(nd.Arg0, RAX)
		d := e.destGP(nd, RAX)
		if rRef != RAX {
			a.MovReg64(RAX, rRef)
		}
		nullable := nd.Sub&1 != 0
		nonFinal := nd.Sub&2 != 0
		depth := int32((nd.Sub >> 2) & 15)
		skipTagChecks := nd.Sub&64 != 0
		skipNullCheck := nd.Sub&128 != 0
		typeIdx := nd.Imm32
		isNull := -1
		if !skipNullCheck {
			a.TestSelf(RAX, true)
			isNull = a.JccPlaceholder(condE)
		}
		skipI31Check := skipTagChecks || (!nonFinal && nd.Sub&4 != 0)
		skipExternCheck := skipTagChecks || (!nonFinal && nd.Sub&8 != 0)
		failI31, failExt := -1, -1
		if !skipI31Check {
			a.TestImm(RAX, 1, false)
			failI31 = a.JccPlaceholder(condNE)
		}
		if !skipExternCheck {
			a.MovRegReg32(RDX, RAX)
			a.ShiftImm(5, RDX, 28, false)
			a.AluRI(7, RDX, 15, false)
			failExt = a.JccPlaceholder(condAE)
		}
		a.MovRegReg32(RAX, RAX)
		a.LoadIdxScaled(RAX, gcCageBaseReg, RAX, 2, 0, 4, false, false)
		e.emitV6LoadExpectedHeaderInline(RDX, typeIdx)
		a.Cmp32(RAX, RDX)
		var done int
		doneFail := -1
		if !nonFinal {
			a.SetccReg8(condE, d)
			a.Movzx8(d, d, false)
			if isNull < 0 && failI31 < 0 && failExt < 0 {
				e.commitGP(nd, d)
				return
			}
			done = a.JmpPlaceholder()
		} else {
			exactHit := a.JccPlaceholder(condE)
			a.ShiftImm(5, RAX, 8, false)
			a.Load64(RDX, RBX, -int32(abi.GCNativeViewPtrOffset))
			a.AluRM(0x3B, RAX, RDX, gc.NativeInstanceViewV6SuperDisplayLenOffset, false)
			failOOB := a.JccPlaceholder(condAE)
			a.Load64(RDX, RDX, gc.NativeInstanceViewV6SuperDisplayOffset)
			a.ShiftImm(4, RAX, 6, true)
			a.Add64(RDX, RAX)
			a.Load32(RAX, RDX, depth*4)
			e.emitV6LoadExpectedHeaderInline(RDX, typeIdx)
			a.ShiftImm(5, RDX, 8, false)
			a.Cmp32(RAX, RDX)
			a.SetccReg8(condE, d)
			a.Movzx8(d, d, false)
			doneSub := a.JmpPlaceholder()
			a.PatchRel32(exactHit, a.Len())
			a.MovImm32(d, 1)
			done = a.JmpPlaceholder()
			a.PatchRel32(failOOB, a.Len())
			a.XorSelf32(d)
			doneOOB := a.JmpPlaceholder()
			if failI31 >= 0 || failExt >= 0 || (isNull >= 0 && !nullable) {
				failLbl := a.Len()
				if failI31 >= 0 {
					a.PatchRel32(failI31, failLbl)
				}
				if failExt >= 0 {
					a.PatchRel32(failExt, failLbl)
				}
				if isNull >= 0 && !nullable {
					a.PatchRel32(isNull, failLbl)
				}
				a.XorSelf32(d)
				if isNull >= 0 && nullable {
					doneFail = a.JmpPlaceholder()
				}
			}
			if isNull >= 0 && nullable {
				a.PatchRel32(isNull, a.Len())
				a.MovImm32(d, 1)
			}
			end := a.Len()
			a.PatchRel32(doneSub, end)
			a.PatchRel32(done, end)
			a.PatchRel32(doneOOB, end)
			if doneFail >= 0 {
				a.PatchRel32(doneFail, end)
			}
			e.commitGP(nd, d)
			return
		}
		if failI31 >= 0 || failExt >= 0 || (isNull >= 0 && !nullable) {
			failLbl := a.Len()
			if failI31 >= 0 {
				a.PatchRel32(failI31, failLbl)
			}
			if failExt >= 0 {
				a.PatchRel32(failExt, failLbl)
			}
			if isNull >= 0 && !nullable {
				a.PatchRel32(isNull, failLbl)
			}
			a.XorSelf32(d)
			if isNull >= 0 && nullable {
				doneFail = a.JmpPlaceholder()
			}
		}
		if isNull >= 0 && nullable {
			a.PatchRel32(isNull, a.Len())
			a.MovImm32(d, 1)
		}
		end := a.Len()
		a.PatchRel32(done, end)
		if doneFail >= 0 {
			a.PatchRel32(doneFail, end)
		}
		e.commitGP(nd, d)

	case irGCV6RefCast:
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		rRef := e.loadGP(nd.Arg0, RAX)
		spilledDst := nd.PhysReg == t2.RegNone
		d := e.destGP(nd, RAX)
		nullable := nd.Sub&1 != 0
		nonFinal := nd.Sub&2 != 0
		depth := int32((nd.Sub >> 2) & 15)
		skipTagChecks := nd.Sub&64 != 0
		skipNullCheck := nd.Sub&128 != 0
		typeIdx := nd.Imm32
		var rExp Reg = regNone
		if !nonFinal && nd.Arg1 != railIRNoVal {
			if e.ir.Nodes[nd.Arg1].PhysReg != t2.RegNone && Reg(e.ir.Nodes[nd.Arg1].PhysReg) != d {
				rExp = Reg(e.ir.Nodes[nd.Arg1].PhysReg)
			}
		}
		if d != rRef {
			a.MovReg64(d, rRef)
		}
		if spilledDst {
			// Save candidate ref into HomeSlot now before RAX/RDX/RCX checks
			// clobber RAX; if cast traps, frame is discarded.
			e.commitGP(nd, d)
		}
		passNull := -1
		if !skipNullCheck {
			a.TestSelf(d, true)
			if nullable {
				passNull = a.JccPlaceholder(condE)
			} else {
				e.f.trapIf(condE, trapCastFailure)
			}
		}
		skipI31Check := skipTagChecks || (!nonFinal && nd.Sub&4 != 0)
		skipExternCheck := skipTagChecks || (!nonFinal && nd.Sub&8 != 0)
		if !skipI31Check {
			a.TestImm(d, 1, false)
			e.f.trapIf(condNE, trapCastFailure)
		}
		if !skipExternCheck {
			a.MovRegReg32(RDX, d)
			a.ShiftImm(5, RDX, 28, false)
			a.AluRI(7, RDX, 15, false)
			e.f.trapIf(condAE, trapCastFailure)
		}
		a.MovRegReg32(RAX, d)
		a.LeaScaled(RAX, gcCageBaseReg, RAX, 2, 0)
		a.Load32(RAX, RAX, 0)
		if rExp != regNone {
			a.Cmp32(RAX, rExp)
		} else {
			e.emitV6LoadExpectedHeaderInline(RDX, typeIdx)
			a.Cmp32(RAX, RDX)
		}
		if !nonFinal {
			e.f.trapIf(condNE, trapCastFailure)
		} else {
			exactHit := a.JccPlaceholder(condE)
			a.ShiftImm(5, RAX, 8, false)
			a.Load64(RDX, RBX, -int32(abi.GCNativeViewPtrOffset))
			a.AluRM(0x3B, RAX, RDX, gc.NativeInstanceViewV6SuperDisplayLenOffset, false)
			e.f.trapIf(condAE, trapCastFailure)
			a.Load64(RDX, RDX, gc.NativeInstanceViewV6SuperDisplayOffset)
			a.ShiftImm(4, RAX, 6, true)
			a.Add64(RDX, RAX)
			a.Load32(RAX, RDX, depth*4)
			e.emitV6LoadExpectedHeaderInline(RDX, typeIdx)
			a.ShiftImm(5, RDX, 8, false)
			a.Cmp32(RAX, RDX)
			e.f.trapIf(condNE, trapCastFailure)
			a.PatchRel32(exactHit, a.Len())
		}
		if passNull >= 0 {
			a.PatchRel32(passNull, a.Len())
		}
		if !spilledDst {
			e.commitGP(nd, d)
		} else {
			e.raxVal = railIRNoVal
		}
	}
}

func (e *zColdEmitter) emitV6LoadAllocHeaderInline(dst Reg, typeIndex uint32) {
	a := e.f.a
	if typeIndex < v6gc.CtxInlineHeaderCount {
		a.Load32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		return
	}
	a.Load64(dst, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		a.Load32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		a.Load64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
		a.Load32(dst, dst, int32(typeIndex*4))
	}
}

func (e *zColdEmitter) emitGCV6StructAlloc(nd *irNode) {
	a := e.f.a
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.rdxGlobalsValid = false
	e.xmm0Val = railIRNoVal
	typeIdx := nd.Imm32
	objSize := uint32(nd.Imm64)
	zeroFields := nd.Sub&1 != 0
	ptrFree := nd.Sub&2 != 0
	allocPtrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	a.TestSelf(gcMutatorCtxReg, true)
	brCtx := a.JccPlaceholder(condE)
	var brHdr int
	if typeIdx < v6gc.CtxInlineHeaderCount {
		a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIdx*4), 0)
		brHdr = a.JccPlaceholder(condE)
	} else {
		e.emitV6LoadAllocHeaderInline(RAX, typeIdx)
		a.TestSelf(RAX, false)
		brHdr = a.JccPlaceholder(condE)
	}
	a.Load64(RAX, gcMutatorCtxReg, allocPtrOff)
	a.LeaDisp(RDX, RAX, int32(objSize))
	a.AluRM(0x3B, RDX, gcMutatorCtxReg, allocPtrOff+8, true)
	brLimit := a.JccPlaceholder(condA)
	a.Store64(gcMutatorCtxReg, allocPtrOff, RDX)
	e.emitV6LoadAllocHeaderInline(RDX, typeIdx)
	a.Store32(RAX, 0, RDX)
	if zeroFields && objSize > 4 {
		a.XorSelf32(RDX)
		a.Store32(RAX, 4, RDX)
		for zoff := uint32(8); zoff < objSize; zoff += 8 {
			a.Store64(RAX, int32(zoff), RDX)
		}
	}
	a.AluRR(0x29, RAX, gcCageBaseReg, true) // RAX = objAddr - CAGE_BASE
	a.ShiftImm(5, RAX, 2, true)             // RAX >>= 2
	d := e.destGP(nd, RAX)
	if d != RAX {
		a.MovReg64(d, RAX)
	}
	e.commitGP(nd, d)
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.rdxGlobalsValid = false
	e.xmm0Val = railIRNoVal
	e.structAllocStubs = append(e.structAllocStubs, irStructAllocStub{
		brCtx:      brCtx,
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

func (e *zColdEmitter) emitGCV6ArrayAlloc(nd *irNode) {
	a := e.f.a
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.rdxGlobalsValid = false
	e.xmm0Val = railIRNoVal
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
	if lenNd.Op.IsConst() && (!hasInit || !initNd.Typ.IsFloat()) {
		initIsZero := zeroElems || (hasInit && initNd.Op.IsConst() && initNd.Imm64 == 0)
		nElems := uint32(lenNd.Imm64)
		objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
		if objSize <= 256 {
			allocPtrOff := int32(v6gc.CtxOffAllocPtr)
			if ptrFree {
				allocPtrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
			}
			a.TestSelf(gcMutatorCtxReg, true)
			brCtx := a.JccPlaceholder(condE)
			var brHdr int
			if typeIdx < v6gc.CtxInlineHeaderCount {
				a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIdx*4), 0)
				brHdr = a.JccPlaceholder(condE)
			} else {
				e.emitV6LoadAllocHeaderInline(RAX, typeIdx)
				a.TestSelf(RAX, false)
				brHdr = a.JccPlaceholder(condE)
			}
			a.Load64(RAX, gcMutatorCtxReg, allocPtrOff)
			a.LeaDisp(RDX, RAX, int32(objSize))
			a.AluRM(0x3B, RDX, gcMutatorCtxReg, allocPtrOff+8, true)
			brLimit := a.JccPlaceholder(condA)
			a.Store64(gcMutatorCtxReg, allocPtrOff, RDX)
			e.emitV6LoadAllocHeaderInline(RDX, typeIdx)
			a.Store32(RAX, 0, RDX)
			a.StoreImm32Mem(RAX, 4, int32(nElems))
			if initIsZero && objSize > 8 {
				a.XorSelf32(RDX)
				for zoff := uint32(8); zoff < uint32(objSize); zoff += 8 {
					a.Store64(RAX, int32(zoff), RDX)
				}
			} else if hasInit && nElems > 0 {
				var valR Reg
				if initNd.Op.IsConst() {
					a.MovImm64(RDX, initNd.Imm64)
					valR = RDX
				} else if initNd.PhysReg != t2.RegNone {
					valR = Reg(initNd.PhysReg)
				} else {
					a.LoadRsp64(RDX, e.spillOff(initNd.HomeSlot))
					valR = RDX
				}
				for ei := uint32(0); ei < nElems; ei++ {
					off := int32(8 + ei*elemSize)
					switch elemSize {
					case 1:
						a.StoreIdx(RAX, RSP, valR, off, 1)
					case 2:
						a.StoreIdx(RAX, RSP, valR, off, 2)
					case 4:
						a.Store32(RAX, off, valR)
					case 8:
						a.Store64(RAX, off, valR)
					}
				}
			}
			a.AluRR(0x29, RAX, gcCageBaseReg, true)
			a.ShiftImm(5, RAX, 2, true)
			d := e.destGP(nd, RAX)
			if d != RAX {
				a.MovReg64(d, RAX)
			}
			e.commitGP(nd, d)
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.xmm0Val = railIRNoVal
			st := irArrayAllocStub{
				brDirect:   -1,
				brCtx:      brCtx,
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
	// (mirrors ARM64/T1 8 KiB nursery limit; uses scratch RAX, RDX, RCX, XMM0, and dst reg d).
	initIsFloat := hasInit && initNd.Typ.IsFloat()
	initIsZeroConst := hasInit && !initIsFloat && initNd.Op.IsConst() && initNd.Imm64 == 0
	initNeedsRCX := hasInit && !zeroElems && !initIsZeroConst && !initIsFloat &&
		(initNd.Op.IsConst() || initNd.PhysReg == t2.RegNone || (nd.PhysReg != t2.RegNone && initNd.PhysReg == nd.PhysReg))
	canFastInit := !hasInit || (initNd.Typ != t2.MtV128 &&
		(initIsZeroConst ||
			initIsFloat ||
			initNd.Op.IsConst() ||
			initNd.PhysReg != t2.RegNone ||
			initNd.HomeSlot != railIRNoSlot))
	canFastDst := nd.PhysReg != t2.RegNone || !initNeedsRCX
	canFastLen := lenNd.Op.IsConst() || lenNd.PhysReg != t2.RegNone || lenNd.HomeSlot != railIRNoSlot
	elemSizeOK := elemSize == 1 || elemSize == 2 || elemSize == 4 || elemSize == 8 || (elemSize == 16 && zeroElems)
	if canFastDst && canFastLen && canFastInit && elemSizeOK {
		maxLen := uint32((8192 - 8) / elemSize)
		if !lenNd.Op.IsConst() || uint32(lenNd.Imm64) <= maxLen {
			d := RCX
			if nd.PhysReg != t2.RegNone {
				d = Reg(nd.PhysReg)
			}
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
			a.TestSelf(gcMutatorCtxReg, true)
			brCtx := a.JccPlaceholder(condE)
			brLen := -1
			if !lenNd.Op.IsConst() {
				if lenNd.PhysReg != t2.RegNone {
					a.AluRI(7, Reg(lenNd.PhysReg), int32(maxLen), false)
				} else {
					a.LoadRsp32(RDX, e.spillOff(lenNd.HomeSlot))
					a.AluRI(7, RDX, int32(maxLen), false)
				}
				brLen = a.JccPlaceholder(condA)
			}
			var brHdr int
			if typeIdx < v6gc.CtxInlineHeaderCount {
				a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIdx*4), 0)
				brHdr = a.JccPlaceholder(condE)
			} else {
				e.emitV6LoadAllocHeaderInline(RAX, typeIdx)
				a.TestSelf(RAX, false)
				brHdr = a.JccPlaceholder(condE)
			}
			// Compute objSize = Align8(8 + len*elemSize) in RDX.
			if lenNd.Op.IsConst() {
				objSize := (8 + uint64(uint32(lenNd.Imm64))*uint64(elemSize) + 7) &^ 7
				a.MovImm32(RDX, int32(objSize))
			} else {
				if lenNd.PhysReg != t2.RegNone {
					a.MovRegReg32(RDX, Reg(lenNd.PhysReg))
				}
				// Note: when lenNd is spilled, RDX already holds uint32(len) from the maxLen check above.
				if shift > 0 {
					a.ShiftImm(4, RDX, shift, true)
				}
				a.AluRI(0, RDX, 15, true)
				a.AluRI(4, RDX, -8, true)
			}
			// RAX = AllocPtr, RDX = newPtr = AllocPtr + objSize; check newPtr <= AllocLimit.
			a.Load64(RAX, gcMutatorCtxReg, allocPtrOff)
			a.Add64(RDX, RAX)
			a.AluRM(0x3B, RDX, gcMutatorCtxReg, allocPtrOff+8, true)
			brLimit := a.JccPlaceholder(condA)
			// Allocation guaranteed to succeed; save init into RCX before clobbering d
			// (d may alias initNd.PhysReg when initNd dies at this array.new).
			a.Store64(gcMutatorCtxReg, allocPtrOff, RDX)
			if initNeedsRCX {
				if initNd.Op.IsConst() {
					a.MovImm64(RCX, initNd.Imm64)
				} else if initNd.PhysReg != t2.RegNone {
					a.MovReg64(RCX, Reg(initNd.PhysReg))
				} else {
					a.LoadRsp64(RCX, e.spillOff(initNd.HomeSlot))
				}
			}
			if lenNd.Op.IsConst() {
				a.StoreImm32Mem(RAX, 4, int32(uint32(lenNd.Imm64)))
			} else if lenNd.PhysReg != t2.RegNone {
				a.Store32(RAX, 4, Reg(lenNd.PhysReg))
			} else {
				a.LoadRsp32(d, e.spillOff(lenNd.HomeSlot))
				a.Store32(RAX, 4, d)
			}
			e.emitV6LoadAllocHeaderInline(d, typeIdx)
			a.Store32(RAX, 0, d)
			if zeroElems || hasInit {
				a.LeaDisp(d, RAX, 8)
				a.Cmp64(d, RDX)
				brDone := a.JccPlaceholder(condAE)
				if zeroElems || initIsZeroConst {
					e.loadImmFP(0, 0, true)
					a.AluRI(5, RDX, 16, true) // RDX = end - 16
					a.Cmp64(d, RDX)
					brSkip16 := a.JccPlaceholder(condA)
					loop16 := a.Len()
					if e.f.cpuHas(shared.AMD64AVX) {
						a.VMovdquStoreDisp(d, 0, 0)
					} else {
						a.MovdquStoreDisp(d, 0, 0)
					}
					a.AluRI(0, d, 16, true)
					a.Cmp64(d, RDX)
					a.PatchRel32(a.JccPlaceholder(condBE), loop16)
					a.PatchRel32(brSkip16, a.Len())
					a.AluRI(0, RDX, 16, true) // restore RDX = end
					a.Cmp64(d, RDX)
					brTail := a.JccPlaceholder(condAE)
					a.FStoreDisp(d, 0, 0, true)
					a.PatchRel32(brTail, a.Len())
				} else if initIsFloat {
					valF := e.loadFP(nd.Arg1, 0)
					loopTop := a.Len()
					a.FStoreDisp(d, 0, valF, elemSize == 8)
					a.AluRI(0, d, int32(elemSize), true)
					a.Cmp64(d, RDX)
					a.PatchRel32(a.JccPlaceholder(condB), loopTop)
				} else {
					valR := Reg(initNd.PhysReg)
					if initNeedsRCX {
						valR = RCX
					}
					loopTop := a.Len()
					switch elemSize {
					case 1:
						a.StoreIdx(d, RSP, valR, 0, 1)
					case 2:
						a.StoreIdx(d, RSP, valR, 0, 2)
					case 4:
						a.Store32(d, 0, valR)
					case 8:
						a.Store64(d, 0, valR)
					}
					a.AluRI(0, d, int32(elemSize), true)
					a.Cmp64(d, RDX)
					a.PatchRel32(a.JccPlaceholder(condB), loopTop)
				}
				a.PatchRel32(brDone, a.Len())
			}
			a.AluRR(0x29, RAX, gcCageBaseReg, true)
			a.ShiftImm(5, RAX, 2, true)
			dst := e.destGP(nd, RAX)
			if dst != RAX {
				a.MovReg64(dst, RAX)
			}
			e.commitGP(nd, dst)
			e.raxVal = railIRNoVal
			e.rdxVal = railIRNoVal
			e.rdxGlobalsValid = false
			e.xmm0Val = railIRNoVal
			st := irArrayAllocStub{
				brDirect:   -1,
				brCtx:      brCtx,
				brLen:      brLen,
				brLimit:    brLimit,
				brHdr:      brHdr,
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
			return
		}
	}
	brDirect := a.JmpPlaceholder()
	st := irArrayAllocStub{
		brDirect:   brDirect,
		brCtx:      -1,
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

func (e *zColdEmitter) recordGCCallsite(blk uint16, pos int32, saveGP regMask) {
	if !e.ir.HasGCAlloc || e.f.gcFrameRoots == nil || !e.f.gcFrameRoots.Candidate {
		return
	}
	var callRegMap [16]int32
	for i := range callRegMap {
		callRegMap[i] = -1
	}
	k := int32(0)
	for m := saveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros64(uint64(m)))
		if int(r) < len(callRegMap) {
			callRegMap[r] = e.callSaveBase + k*8
		}
		k++
	}
	roots := e.ir.CollectGCRootsAtPos(blk, pos, callRegMap[:], e.fused, e.spillOff)
	e.f.gcFrameRoots.RecordCallsite(uint32(e.f.a.Len()), 0, roots)
}

func (e *zColdEmitter) emitColdSaveAllAMD64() {
	a := e.f.a
	for i, r := range coldSaveGPRegsAMD64 {
		a.StoreRsp64(e.coldSaveBase+int32(i)*8, r)
	}
	for x := Reg(0); x < 16; x++ {
		a.MovdquStoreDisp(RSP, e.coldSaveBase+96+int32(x)*16, x)
	}
}

func (e *zColdEmitter) emitColdRestoreAllAMD64() {
	a := e.f.a
	for x := Reg(0); x < 16; x++ {
		a.MovdquLoadDisp(x, RSP, e.coldSaveBase+96+int32(x)*16)
	}
	for i, r := range coldSaveGPRegsAMD64 {
		a.LoadRsp64(r, e.coldSaveBase+int32(i)*8)
	}
}

func (e *zColdEmitter) emitV6StructAllocStubs() error {
	if len(e.structAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	var coldRegMap [16]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for i, r := range coldSaveGPRegsAMD64 {
		coldRegMap[r] = e.coldSaveBase + int32(i)*8
	}
	for i := range e.structAllocStubs {
		st := &e.structAllocStubs[i]
		stubStart := a.Len()
		a.PatchRel32(st.brCtx, stubStart)
		a.PatchRel32(st.brLimit, stubStart)
		a.PatchRel32(st.brHdr, stubStart)
		e.emitColdSaveAllAMD64()
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.ir.CollectGCRootsAtPos(st.blk, st.pos, coldRegMap[:], e.fused, e.spillOff)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := uint32(gcStructReserveDead)
		if st.zeroFields {
			helper = gcStructAllocDefault
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		a.Load64(R8, RBX, -int32(offCustomCtx))
		a.MovImm64(RAX, uint64(st.typeIdx))
		a.Store64(R8, hcArgs, RAX)
		a.StoreImm32Mem(R8, hcImportIdx, int32(gcStructDispatchBit|payload))
		a.StoreImm32Mem(R8, hcNArgs, int32(1|(1<<16)))
		a.CallMem(R8, hcTrampoline)
		e.f.emitV6LoadPinnedRegs(RAX)
		a.Load64(R8, RBX, -int32(offCustomCtx))
		a.Load64(RAX, R8, hcResults)
		if st.dstReg != regNone {
			a.StoreRsp64(e.coldSaveBase+coldGPRegOffAMD64(st.dstReg), RAX)
		} else if st.dstSlot != railIRNoSlot {
			a.StoreRsp64(e.spillOff(st.dstSlot), RAX)
		}
		e.emitColdRestoreAllAMD64()
		a.JmpBack(st.resumeOff)
	}
	return nil
}

func (e *zColdEmitter) emitV6ArrayAllocStubs() error {
	if len(e.arrayAllocStubs) == 0 {
		return nil
	}
	a := e.f.a
	var coldRegMap [16]int32
	for i := range coldRegMap {
		coldRegMap[i] = -1
	}
	for i, r := range coldSaveGPRegsAMD64 {
		coldRegMap[r] = e.coldSaveBase + int32(i)*8
	}
	for i := range e.arrayAllocStubs {
		st := &e.arrayAllocStubs[i]
		stubStart := a.Len()
		if st.brDirect >= 0 {
			a.PatchRel32(st.brDirect, stubStart)
		} else {
			a.PatchRel32(st.brCtx, stubStart)
			if st.brLen >= 0 {
				a.PatchRel32(st.brLen, stubStart)
			}
			a.PatchRel32(st.brLimit, stubStart)
			a.PatchRel32(st.brHdr, stubStart)
		}
		e.emitColdSaveAllAMD64()
		safepoint := uint32(0)
		if e.f.gcFrameRoots != nil && e.f.gcFrameRoots.Candidate {
			roots := e.ir.CollectGCRootsAtPos(st.blk, st.pos, coldRegMap[:], e.fused, e.spillOff)
			id := e.f.gcFrameRoots.SafepointBase + uint32(e.f.gcFrameRoots.SafepointCount()+1)
			if id == 0 || id > shared.GCSafepointIDMax || !e.f.gcFrameRoots.AppendSafepoint(roots) {
				return errRailIRFallback
			}
			safepoint = id
		}
		helper := uint32(gcArrayAllocDefault)
		if st.hasInit {
			helper = gcArrayAllocUniform
		}
		payload, ok := shared.EncodeGCDispatch(helper, safepoint)
		if !ok {
			return errRailIRFallback
		}
		e.f.gcHelperUses |= shared.GCHelperUseBit(helper)
		a.Load64(R8, RBX, -int32(offCustomCtx))
		argOff := int32(hcArgs)
		if st.hasInit {
			if st.initIsConst {
				a.MovImm64(RAX, st.initConst)
			} else if st.initIsFloat {
				if st.initReg != regNone {
					a.LoadRsp64(RAX, e.coldSaveBase+96+int32(st.initReg)*16)
				} else if st.initSlot != railIRNoSlot {
					a.LoadRsp64(RAX, e.spillOff(st.initSlot))
				} else {
					return errRailIRFallback
				}
			} else if st.initReg != regNone {
				a.LoadRsp64(RAX, e.coldSaveBase+coldGPRegOffAMD64(st.initReg))
			} else if st.initSlot != railIRNoSlot {
				a.LoadRsp64(RAX, e.spillOff(st.initSlot))
			} else {
				return errRailIRFallback
			}
			a.Store64(R8, argOff, RAX)
			argOff += 8
		}
		if st.lenIsConst {
			a.MovImm64(RAX, uint64(st.lenConst))
		} else if st.lenReg != regNone {
			a.LoadRsp32(RAX, e.coldSaveBase+coldGPRegOffAMD64(st.lenReg))
		} else if st.lenSlot != railIRNoSlot {
			a.LoadRsp32(RAX, e.spillOff(st.lenSlot))
		} else {
			return errRailIRFallback
		}
		a.Store64(R8, argOff, RAX)
		argOff += 8
		a.MovImm64(RAX, uint64(st.typeIdx))
		a.Store64(R8, argOff, RAX)
		a.StoreImm32Mem(R8, hcImportIdx, int32(gcStructDispatchBit|payload))
		nArgs := uint32(2)
		if st.hasInit {
			nArgs = 3
		}
		a.StoreImm32Mem(R8, hcNArgs, int32(nArgs|(1<<16)))
		a.CallMem(R8, hcTrampoline)
		e.f.emitV6LoadPinnedRegs(RAX)
		a.Load64(R8, RBX, -int32(offCustomCtx))
		a.Load64(RAX, R8, hcResults)
		if st.dstReg != regNone {
			a.StoreRsp64(e.coldSaveBase+coldGPRegOffAMD64(st.dstReg), RAX)
		} else if st.dstSlot != railIRNoSlot {
			a.StoreRsp64(e.spillOff(st.dstSlot), RAX)
		}
		e.emitColdRestoreAllAMD64()
		a.JmpBack(st.resumeOff)
	}
	return nil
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

func (e *zColdEmitter) emitV6RefBarrierStubs() {
	if len(e.refBarrierStubs) == 0 {
		return
	}
	a := e.f.a
	for i := range e.refBarrierStubs {
		st := &e.refBarrierStubs[i]
		a.PatchRel32(st.branchAt, a.Len())
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		isNonHeap := isNonHeapGCRefStore(e.ir, st.valID)
		skipSATB := -1
		if !isNonHeap {
			a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive), 0)
			skipSATB = a.JccPlaceholder(condE)
		}
		// Log old 32-bit ref at [base + disp] into SATB buffer (uses RAX/RDX only; preserves RCX).
		a.Load64(RAX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		a.TestSelf(RAX, true)
		needFlushZero := a.JccPlaceholder(condE)
		a.AluRM(0x3B, RAX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd), true)
		hasRoom := a.JccPlaceholder(condB)
		a.PatchRel32(needFlushZero, a.Len())
		e.f.emitV6SATBFlushAllRegs()
		a.Load64(RAX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		a.TestSelf(RAX, true)
		skipStillNoBuf := a.JccPlaceholder(condE)
		a.AluRM(0x3B, RAX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd), true)
		skipStillFull := a.JccPlaceholder(condAE)
		a.PatchRel32(hasRoom, a.Len())
		rBase := e.loadGP(st.baseID, RDX)
		a.Load32(RDX, rBase, st.disp)
		a.Store32(RAX, 0, RDX)
		a.AluRI(0, RAX, 4, true)
		a.Store64(gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur), RAX)
		satbDone := a.Len()
		a.PatchRel32(skipStillNoBuf, satbDone)
		a.PatchRel32(skipStillFull, satbDone)
		if skipSATB >= 0 {
			a.PatchRel32(skipSATB, satbDone)
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		// Store new value to [base + disp].
		base := e.loadGP(st.baseID, RAX)
		v := e.loadGP(st.valID, RDX)
		if st.size == 4 {
			a.Store32(base, st.disp, v)
		} else {
			a.Store64(base, st.disp, v)
		}
		if !isNonHeap {
			// Compute slotAddr = base + disp in RAX and mark card table.
			if st.disp != 0 {
				a.LeaDisp(RAX, base, st.disp)
			} else if base != RAX {
				a.MovReg64(RAX, base)
			}
			e.f.v6EmitCardMark(RAX, RDX)
		}
		a.JmpBack(st.resumeOff)
	}
}

//go:noinline
func (e *zColdEmitter) emitNodeCold(nid uint16, nd *irNode) {
	a := e.f.a
	switch nd.Op {
	case irTableGet:
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		rIdx := e.loadGP(nd.Arg0, RAX)
		a.MovRegReg32(RAX, rIdx)
		e.f.loadTableDescriptor(RDX, nd.Imm32)
		a.AluRM(0x3B, RAX, RDX, 0, false)
		e.f.trapIf(condAE, trapTableOOB)
		if nd.Sub&4 != 0 {
			a.ShiftImm(4, RAX, 5, true)
			a.Add64(RDX, RAX)
			d := e.destGP(nd, RAX)
			a.Load64(d, RDX, 8+runtime.TableEntryRefSlotOffset)
			e.commitGP(nd, d)
		} else {
			d := e.destGP(nd, RAX)
			a.LoadIdxScaled(d, RDX, RAX, 3, 8, 8, false, true)
			e.commitGP(nd, d)
		}

	case irTableSet:
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		e.rdxGlobalsValid = false
		rIdx := e.loadGP(nd.Arg0, RAX)
		a.MovRegReg32(RAX, rIdx)
		e.f.loadTableDescriptor(RDX, nd.Imm32)
		a.AluRM(0x3B, RAX, RDX, 0, false)
		e.f.trapIf(condAE, trapTableOOB)
		if nd.Sub&4 != 0 {
			e.xmm0Val = railIRNoVal
			e.xmm1Val = railIRNoVal
			e.xmm1Mask = 0
			a.ShiftImm(4, RAX, 5, true)
			a.Add64(RDX, RAX)
			a.LeaDisp(RDX, RDX, 8)
			rVal := e.loadGP(nd.Arg1, RAX)
			a.TestSelf(rVal, true)
			nullBr := a.JccPlaceholder(condE)
			a.MovdquLoadDisp(0, rVal, 0)
			a.MovdquLoadDisp(1, rVal, 16)
			a.Load64(RAX, rVal, runtime.TableEntryCodePtrOffset)
			a.TestSelf(RAX, true)
			e.f.trapIf(condE, trapIndirectOOB)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.MovdquStoreDisp(RDX, 16, 1)
			doneBr := a.JmpPlaceholder()
			a.PatchRel32(nullBr, a.Len())
			a.XorSelf32(RAX)
			a.Store64(RDX, 0, RAX)
			a.Store64(RDX, 8, RAX)
			a.Store64(RDX, 16, RAX)
			a.Store64(RDX, 24, RAX)
			a.PatchRel32(doneBr, a.Len())
			return
		}
		a.LeaScaled(RDX, RDX, RAX, 3, 8)
		if nd.Sub&2 != 0 {
			a.MovReg64(R11, RDX)
			e.f.emitV6GlobalSetBarrier(R11)
			rVal := e.loadGP(nd.Arg1, RAX)
			a.Store64(R11, 0, rVal)
			return
		}
		rVal := e.loadGP(nd.Arg1, RAX)
		a.Store64(RDX, 0, rVal)

	case irMemGrow:
		rDelta := e.loadGP(nd.Arg0, RDX)
		a.Load32(RAX, RBX, -int32(bdCurPages))
		var zeroDelta, failOverflow, failMax, failPolicy int
		if e.ir.MemAddr64 {
			a.TestSelf(rDelta, true)
			zeroDelta = a.JccPlaceholder(condE)
			a.MovReg64(RCX, RAX)
			a.Add64(RCX, rDelta)
			failOverflow = a.JccPlaceholder(condB)
			a.Load32(RDX, RBX, -int32(bdMaxPages))
			a.Cmp64(RCX, RDX)
			failMax = a.JccPlaceholder(condA)
		} else {
			a.TestSelf(rDelta, false)
			zeroDelta = a.JccPlaceholder(condE)
			a.MovRegReg32(RCX, RAX)
			a.Add32(RCX, rDelta)
			failOverflow = a.JccPlaceholder(condB)
			a.Load32(RDX, RBX, -int32(bdMaxPages))
			a.Cmp32(RCX, RDX)
			failMax = a.JccPlaceholder(condA)
		}
		a.Load64(RDX, RBX, -int32(offMemoryDirPtr))
		a.TestSelf(RDX, true)
		noPolicyDir := a.JccPlaceholder(condE)
		a.Load32(RDX, RDX, abi.MemoryDirPolicyMaxPagesOffset)
		a.TestSelf(RDX, false)
		noPolicy := a.JccPlaceholder(condE)
		if e.ir.MemAddr64 {
			a.Cmp64(RCX, RDX)
		} else {
			a.Cmp32(RCX, RDX)
		}
		failPolicy = a.JccPlaceholder(condA)
		policyDone := a.Len()
		a.PatchRel32(noPolicyDir, policyDone)
		a.PatchRel32(noPolicy, policyDone)
		a.Store32(RBX, -int32(bdCurPages), RCX)
		a.MovRegReg32(RDX, RCX)
		if pageLog := e.f.memoryPageSizeLog2(0); pageLog != 0 {
			a.ShiftImm(4, RDX, pageLog, true)
		}
		a.Store64(RBX, -int32(bdCurBytes), RDX)
		a.Store32(RBX, -8, RDX)
		if e.f.memSizeReg != regNone {
			a.MovReg64(e.f.memSizeReg, RDX)
		}
		done := a.JmpPlaceholder()
		failOff := a.Len()
		a.PatchRel32(failOverflow, failOff)
		a.PatchRel32(failMax, failOff)
		a.PatchRel32(failPolicy, failOff)
		if e.ir.MemAddr64 {
			a.MovImm64(RAX, ^uint64(0))
		} else {
			a.MovImm32(RAX, -1)
		}
		endOff := a.Len()
		a.PatchRel32(zeroDelta, endOff)
		a.PatchRel32(done, endOff)
		d := e.destGP(nd, RAX)
		if d != RAX {
			if e.ir.MemAddr64 {
				a.MovReg64(d, RAX)
			} else {
				a.MovRegReg32(d, RAX)
			}
		}
		e.commitGP(nd, d)

	case irConstV128:
		if nd.Remat {
			return
		}
		e.emitConstV128(nd)
		return

	case irV128Unary:
		e.emitV128Unary(nid, nd)
		return

	case irV128Binary:
		e.emitV128Binary(nd)
		return

	case irV128Ternary:
		e.emitV128Ternary(nd)
		return

	case irMemCopy:
		e.emitMemCopy(nd)

	case irMemFill:
		e.emitMemFill(nd)

	case irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6BoundsCheck,
		irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6ElemAddr,
		irGCV6StructAlloc, irGCV6ArrayAlloc,
		irGCV6RefTest, irGCV6RefCast, irGCV6TypeHeader, irGCV6RefFunc:
		e.emitGCV6Op(nd)
	}
}

func (e *zColdEmitter) emitMemCopy(nd *irNode) {
	a := e.f.a
	// Fast path: small constant length (<= 32B) unrolled straight-line with
	// load-all-before-store-all overlap safety and zero pushes/branches.
	if cntNd := &e.ir.Nodes[nd.Arg2]; (!e.ir.MemAddr64 && cntNd.Op == irConstI32) || (e.ir.MemAddr64 && cntNd.Op == irConstI64 && cntNd.Imm64 <= 32) {
		n := uint32(cntNd.Imm64)
		if n <= 32 {
			a.Load64(RCX, RBX, -int32(bdCurBytes))
			if n > 0 {
				a.AluRI(5, RCX, int32(n), true)
				e.f.trapIf(condB, trapMemOOB)
			}
			rDst := e.loadGP(nd.Arg0, RAX)
			if e.ir.MemAddr64 {
				a.MovReg64(RAX, rDst)
			} else {
				a.MovRegReg32(RAX, rDst)
			}
			e.raxVal = railIRNoVal
			a.AluRR(0x39, RAX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			rSrc := e.loadGP(nd.Arg1, RDX)
			if e.ir.MemAddr64 {
				a.MovReg64(RDX, rSrc)
			} else {
				a.MovRegReg32(RDX, rSrc)
			}
			e.rdxVal = railIRNoVal
			a.AluRR(0x39, RDX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			ni := int32(n)
			switch {
			case n == 1:
				a.LoadIdx(RCX, RBX, RDX, 0, 1, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 1)
			case n == 2:
				a.LoadIdx(RCX, RBX, RDX, 0, 2, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 2)
			case n == 3:
				a.LoadIdx(RCX, RBX, RDX, 0, 2, false, false)
				a.MovGprToXmm(0, RCX, false)
				a.LoadIdx(RCX, RBX, RDX, 2, 1, false, false)
				a.StoreIdx(RBX, RAX, RCX, 2, 1)
				a.MovXmmToGpr(RCX, 0, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 2)
			case n == 4:
				a.LoadIdx(RCX, RBX, RDX, 0, 4, false, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 4)
			case n < 8:
				a.LoadIdx(RCX, RBX, RDX, 0, 4, false, false)
				a.MovGprToXmm(0, RCX, false)
				a.LoadIdx(RCX, RBX, RDX, ni-4, 4, false, false)
				a.StoreIdx(RBX, RAX, RCX, ni-4, 4)
				a.MovXmmToGpr(RCX, 0, false)
				a.StoreIdx(RBX, RAX, RCX, 0, 4)
			case n == 8:
				a.LoadIdx(RCX, RBX, RDX, 0, 8, false, true)
				a.StoreIdx(RBX, RAX, RCX, 0, 8)
			case n < 16:
				a.LoadIdx(RCX, RBX, RDX, 0, 8, false, true)
				a.MovGprToXmm(0, RCX, true)
				a.LoadIdx(RCX, RBX, RDX, ni-8, 8, false, true)
				a.StoreIdx(RBX, RAX, RCX, ni-8, 8)
				a.MovXmmToGpr(RCX, 0, true)
				a.StoreIdx(RBX, RAX, RCX, 0, 8)
			case n == 16:
				a.MovdquLoadIdx(0, RBX, RDX, 0)
				a.MovdquStoreIdx(RBX, RAX, 0, 0)
			default: // 17..32
				a.MovdquLoadIdx(0, RBX, RDX, 0)
				a.MovdquLoadIdx(1, RBX, RDX, ni-16)
				a.MovdquStoreIdx(RBX, RAX, 0, 0)
				a.MovdquStoreIdx(RBX, RAX, 1, ni-16)
			}
			return
		}
	}

	// Exact Wasm 3.0 bounds check (including count == 0) before touching RSP/RDI/RSI.
	rCnt := e.loadGP(nd.Arg2, RCX)
	if e.ir.MemAddr64 {
		a.MovReg64(RCX, rCnt)
	} else {
		a.MovRegReg32(RCX, rCnt) // zero-extends 32-bit count into RCX
	}
	a.Load64(RAX, RBX, -int32(bdCurBytes))
	e.raxVal = railIRNoVal
	a.AluRR(0x29, RAX, RCX, true) // RAX = memBytes - count
	e.f.trapIf(condB, trapMemOOB)
	rDst := e.loadGP(nd.Arg0, RDX)
	if e.ir.MemAddr64 {
		a.MovReg64(RDX, rDst)
	} else {
		a.MovRegReg32(RDX, rDst)
	}
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true) // dst > memBytes - count
	e.f.trapIf(condA, trapMemOOB)
	rSrc := e.loadGP(nd.Arg1, RDX)
	if e.ir.MemAddr64 {
		a.MovReg64(RDX, rSrc)
	} else {
		a.MovRegReg32(RDX, rSrc)
	}
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true) // src > memBytes - count
	e.f.trapIf(condA, trapMemOOB)

	a.TestSelf(RCX, true)
	doneZero := a.JccPlaceholder(condE)

	// Load dst -> RAX, src -> RDX (both zero-extended u32 or full u64; RAX/RCX/RDX are unallocated).
	rDst2 := e.loadGP(nd.Arg0, RAX)
	if e.ir.MemAddr64 {
		a.MovReg64(RAX, rDst2)
	} else {
		a.MovRegReg32(RAX, rDst2)
	}
	e.raxVal = railIRNoVal
	rSrc2 := e.loadGP(nd.Arg1, RDX)
	if e.ir.MemAddr64 {
		a.MovReg64(RDX, rSrc2)
	} else {
		a.MovRegReg32(RDX, rSrc2)
	}

	a.Push(RDI)
	a.Push(RSI)
	a.MovReg64(RDI, RAX)
	a.AluRR(0x01, RDI, RBX, true) // RDI = &mem[dst]
	a.MovReg64(RSI, RDX)
	a.AluRR(0x01, RSI, RBX, true) // RSI = &mem[src]

	a.AluRR(0x29, RAX, RDX, true) // RAX = dst - src
	doneSame := a.JccPlaceholder(condE)
	a.AluRR(0x39, RAX, RCX, true) // (uint64)(dst - src) < count iff src < dst < src+count
	bwdBr := a.JccPlaceholder(condB)

	// Forward copy (DF=0 by ABI).
	a.RepMovsb()
	fwdDone := a.JmpPlaceholder()

	// Backward copy (src < dst < src + count): 8B loop, 1B tail.
	a.PatchRel32(bwdBr, a.Len())
	back8 := a.Len()
	a.AluRI(7, RCX, 8, true)
	back8Done := a.JccPlaceholder(condB)
	a.LoadIdx(RAX, RSI, RCX, -8, 8, false, true)
	a.StoreIdx(RDI, RCX, RAX, -8, 8)
	a.AluRI(5, RCX, 8, true)
	a.JmpBack(back8)
	a.PatchRel32(back8Done, a.Len())

	back1 := a.Len()
	a.TestSelf(RCX, true)
	bwdDone := a.JccPlaceholder(condE)
	a.LoadIdx(RAX, RSI, RCX, -1, 1, false, false)
	a.StoreIdx(RDI, RCX, RAX, -1, 1)
	a.AluRI(5, RCX, 1, true)
	a.JmpBack(back1)

	popPC := a.Len()
	a.PatchRel32(doneSame, popPC)
	a.PatchRel32(fwdDone, popPC)
	a.PatchRel32(bwdDone, popPC)
	a.Pop(RSI)
	a.Pop(RDI)
	a.PatchRel32(doneZero, a.Len())
}

func (e *zColdEmitter) emitMemFill(nd *irNode) {
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	a := e.f.a
	// Fast path: small constant length (<= 32B) unrolled straight-line.
	if cntNd := &e.ir.Nodes[nd.Arg2]; (!e.ir.MemAddr64 && cntNd.Op == irConstI32) || (e.ir.MemAddr64 && cntNd.Op == irConstI64 && cntNd.Imm64 <= 32) {
		n := uint32(cntNd.Imm64)
		if n <= 32 {
			a.Load64(RCX, RBX, -int32(bdCurBytes))
			if n > 0 {
				a.AluRI(5, RCX, int32(n), true)
				e.f.trapIf(condB, trapMemOOB)
			}
			rDst := e.loadGP(nd.Arg0, RDX)
			if e.ir.MemAddr64 {
				a.MovReg64(RDX, rDst)
			} else {
				a.MovRegReg32(RDX, rDst)
			}
			a.AluRR(0x39, RDX, RCX, true)
			e.f.trapIf(condA, trapMemOOB)
			if n == 0 {
				return
			}
			if valNd := &e.ir.Nodes[nd.Arg1]; valNd.Op == irConstI32 {
				b := uint8(valNd.Imm64)
				if b == 0 {
					a.AluRR(0x31, RAX, RAX, false) // XOR EAX, EAX
				} else {
					a.MovImm64(RAX, uint64(b)*0x0101010101010101)
				}
			} else {
				rVal := e.loadGP(nd.Arg1, RAX)
				a.MovRegReg32(RAX, rVal)
				a.AluRI(4, RAX, 0xFF, false)
				a.MovImm64(RCX, 0x0101010101010101)
				a.IMul(RAX, RCX, true)
			}
			ni := int32(n)
			switch {
			case n == 1:
				a.StoreIdx(RBX, RDX, RAX, 0, 1)
			case n == 2:
				a.StoreIdx(RBX, RDX, RAX, 0, 2)
			case n == 3:
				a.StoreIdx(RBX, RDX, RAX, 0, 2)
				a.StoreIdx(RBX, RDX, RAX, 2, 1)
			case n == 4:
				a.StoreIdx(RBX, RDX, RAX, 0, 4)
			case n < 8:
				a.StoreIdx(RBX, RDX, RAX, 0, 4)
				a.StoreIdx(RBX, RDX, RAX, ni-4, 4)
			case n == 8:
				a.StoreIdx(RBX, RDX, RAX, 0, 8)
			case n < 16:
				a.StoreIdx(RBX, RDX, RAX, 0, 8)
				a.StoreIdx(RBX, RDX, RAX, ni-8, 8)
			default: // 16..32
				off := int32(0)
				for ; off+8 <= ni; off += 8 {
					a.StoreIdx(RBX, RDX, RAX, off, 8)
				}
				if off < ni {
					a.StoreIdx(RBX, RDX, RAX, ni-8, 8)
				}
			}
			return
		}
	}

	// Exact Wasm 3.0 bounds check (including count == 0) before touching RSP/RDI.
	rCnt := e.loadGP(nd.Arg2, RCX)
	if e.ir.MemAddr64 {
		a.MovReg64(RCX, rCnt)
	} else {
		a.MovRegReg32(RCX, rCnt)
	}
	a.Load64(RAX, RBX, -int32(bdCurBytes))
	e.raxVal = railIRNoVal
	a.AluRR(0x29, RAX, RCX, true)
	e.f.trapIf(condB, trapMemOOB)
	rDst := e.loadGP(nd.Arg0, RDX)
	if e.ir.MemAddr64 {
		a.MovReg64(RDX, rDst)
	} else {
		a.MovRegReg32(RDX, rDst)
	}
	e.rdxVal = railIRNoVal
	a.AluRR(0x39, RDX, RAX, true)
	e.f.trapIf(condA, trapMemOOB)

	a.TestSelf(RCX, true)
	doneZero := a.JccPlaceholder(condE)

	// RDX already holds zero-extended dst; load val into RAX (AL = fill byte).
	rVal := e.loadGP(nd.Arg1, RAX)
	a.MovRegReg32(RAX, rVal)
	a.Push(RDI)
	a.MovReg64(RDI, RDX)
	a.AluRR(0x01, RDI, RBX, true) // RDI = &mem[dst]
	a.RepStosb()
	a.Pop(RDI)
	a.PatchRel32(doneZero, a.Len())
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
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	e.rdxGlobalsValid = false
	e.xmm0Val = railIRNoVal
	a.TestSelf(RBP, true)
	noHandler := a.JccPlaceholder(condE)
	if len(e.modGlobals) > 0 {
		a.Load64(RDX, RBX, -int32(offGlobalsPtr))
		for _, mg := range e.modGlobals {
			if directOff, ok := irLocalGlobalCellOffset(e.f.m, mg.global); ok {
				a.Store64(RDX, directOff, mg.reg)
			} else {
				a.Load64(RAX, RDX, int32(mg.global)*8)
				a.Store64(RAX, 0, mg.reg)
			}
		}
	}
	a.Load64(RAX, RBX, -int32(offEHTagDirPtr))
	a.Load64(RAX, RAX, int32(tag*8))
	a.Store64(RBP, ehTagOff, RAX)
	var gcLanes uint32
	for i, typ := range ft.Params {
		argID := e.ir.ExtraArgs[nd.Arg0+uint16(i)]
		lane := shared.EHPayloadLane(e.f.m, typ, i)
		gcLanes |= 1 << lane
		mt := t2.MachineTypeOf(typ)
		if mt == t2.MtF32 || mt == t2.MtF64 {
			rFP := e.loadFP(argID, 0)
			a.MovXmmToGpr(RAX, rFP, mt == t2.MtF64)
			a.Store64(RBP, ehPayloadOff(lane), RAX)
		} else {
			rGP := e.loadGP(argID, RAX)
			if mt == t2.MtI32 {
				a.MovRegReg32(RAX, rGP)
				rGP = RAX
			}
			a.Store64(RBP, ehPayloadOff(lane), rGP)
		}
	}
	a.XorSelf32(RAX)
	for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
		if gcLanes&(1<<lane) == 0 {
			a.Store64(RBP, ehPayloadOff(lane), RAX)
		}
	}
	a.Load64(RSP, RBP, ehSavedRSPOff)
	a.Load64(RAX, RBP, ehTargetOff)
	a.JmpReg(RAX)
	a.PatchRel32(noHandler, a.Len())
	e.f.trapAlways(trapUnhandledException)
}
