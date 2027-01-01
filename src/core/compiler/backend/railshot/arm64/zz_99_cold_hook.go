// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// Non-inlined cold dispatchers keep zColdEmitter, zColdVecEmit, and zColdNeon
// separated from the hot scalar ARM64 emitter without running init() at startup.

//go:noinline
func coldVecEmitHook(e *irEmitter, kind uint8, bid uint16) int {
	ce := &zColdEmitter{e}
	ve := &zColdVecEmit{ce}
	switch kind {
	case 0:
		return ve.tryEmitNeonConstFillPreLoop(bid)
	case 1:
		return ve.tryEmitNeonIndexedCopyPreLoop(bid)
	case 2:
		return ve.tryEmitNeonReduceDAGPreLoop(bid)
	case 3:
		return ve.tryEmitNeonMapPreLoop(bid)
	case 4:
		return ve.tryEmitNeonArrayPreLoop(bid)
	case 5:
		return ce.tryEmitNeonMultiWordCopyPreLoop(bid)
	case 6:
		return ce.tryEmitNeonScalarFallbackPreLoop(bid)
	case 7:
		return ve.tryEmitNeonOuterF64MatvecPreLoop(bid)
	}
	return -1
}

//go:noinline
func coldVecMatchDAGHook(f *t2.Func, hdrID uint16) bool {
	return (zColdNeon{}).isNeonReduceDAGLoop(f, hdrID)
}

//go:noinline
func dispatchColdVecMatch(f *t2.Func, hdrID uint16, hasLoad, hasStore bool) bool {
	var zn zColdNeon
	if hasStore && zn.isNeonConstFillLoop(f, hdrID) {
		return true
	}
	if hasLoad && hasStore && zn.isNeonIndexedCopyLoop(f, hdrID) {
		return true
	}
	if hasLoad && !hasStore && len(f.Blocks[hdrID].Phis) >= 2 && coldVecMatchDAGHook(f, hdrID) {
		return true
	}
	if hasStore && zn.isNeonMapLoop(f, hdrID) {
		return true
	}
	if zn.isNeonArrayVectorizable(f, hdrID) {
		return true
	}
	return zn.isNeonOuterF64MatvecInner(f, hdrID)
}

//go:noinline
func dispatchColdVecPreLoop(e *irEmitter, bid uint16, hasLoad, hasStore bool) int {
	ir := e.ir
	var zn zColdNeon
	vecRejected := ir.Blocks[bid].VecMatchState == 1
	if !e.f.guardMode {
		if vecRejected {
			return -1
		}
		if hasLoad && !hasStore && len(ir.Blocks[bid].Phis) >= 2 && coldVecMatchDAGHook(ir, bid) {
			if off := coldVecEmitHook(e, 2, bid); off >= 0 {
				return off
			}
		}
		if hasStore && zn.isNeonMapLoop(ir, bid) {
			return coldVecEmitHook(e, 3, bid)
		}
		return -1
	}
	if hasLoad && hasStore {
		// Multi-word copy requires >= 2 loads and >= 2 stores in loop body.
		nL, nS := 0, 0
		hb := &ir.Blocks[bid]
		scanLS := func(b *irBlock) {
			for _, nid := range b.Nodes {
				nd := &ir.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == t2.OpLoad {
					nL++
				} else if nd.Op == t2.OpStore {
					nS++
				}
			}
		}
		scanLS(hb)
		if hb.Succ0 != bid && hb.Succ1 != bid {
			if hb.Succ0 != railIRNoBlock && len(ir.Blocks[hb.Succ0].Preds) == 1 && ir.Blocks[hb.Succ0].Succ0 == bid {
				scanLS(&ir.Blocks[hb.Succ0])
			} else if hb.Succ1 != railIRNoBlock && len(ir.Blocks[hb.Succ1].Preds) == 1 && ir.Blocks[hb.Succ1].Succ0 == bid {
				scanLS(&ir.Blocks[hb.Succ1])
			}
		}
		if nL >= 2 && nS >= 2 {
			if off := coldVecEmitHook(e, 5, bid); off >= 0 {
				return off
			}
		}
		if !vecRejected && zn.isNeonIndexedCopyLoop(ir, bid) {
			if off := coldVecEmitHook(e, 1, bid); off >= 0 {
				return off
			}
		}
	}
	if !vecRejected {
		if hasStore && zn.isNeonConstFillLoop(ir, bid) {
			if off := coldVecEmitHook(e, 0, bid); off >= 0 {
				return off
			}
		}
		if hasLoad && !hasStore && len(ir.Blocks[bid].Phis) >= 2 && coldVecMatchDAGHook(ir, bid) {
			if off := coldVecEmitHook(e, 2, bid); off >= 0 {
				return off
			}
		}
		if hasStore && zn.isNeonMapLoop(ir, bid) {
			if off := coldVecEmitHook(e, 3, bid); off >= 0 {
				return off
			}
		}
		if zn.isNeonArrayVectorizable(ir, bid) {
			if off := coldVecEmitHook(e, 4, bid); off >= 0 {
				return off
			}
		}
	}
	if hasLoad {
		b := &ir.Blocks[bid]
		if ir.OpFlags&t2.FlagFloat != 0 && b.IsLoopHdr && b.Term == irTermJump && len(b.Preds) == 2 && len(b.Nodes) <= 16 {
			if off := coldVecEmitHook(e, 7, bid); off >= 0 {
				return off
			}
		}
		if b.IsLoopHdr && b.Term == irTermBranch && len(b.Preds) == 2 && (b.Succ0 == bid) != (b.Succ1 == bid) && len(b.Nodes) > 0 && len(b.Nodes) <= 24 {
			return coldVecEmitHook(e, 6, bid)
		}
	}
	return -1
}

//go:noinline
func coldEmitNodeHook(e *irEmitter, nid uint16, nd *irNode) {
	(&zColdEmitter{e}).emitNodeCold(nid, nd)
}

//go:noinline
func coldEmitV128OpHook(e *irEmitter, kind uint8, nid uint16, nd *irNode) {
	ce := &zColdEmitter{e}
	switch kind {
	case 0:
		ce.emitConstV128(nd)
	case 1:
		ce.emitV128Unary(nid, nd)
	case 2:
		ce.emitV128Binary(nd)
	case 3:
		ce.emitV128Ternary(nd)
	}
}

//go:noinline
func coldEmitV128BitsHook(e *irEmitter, dst Reg, lo, hi uint64) {
	(&zColdEmitter{e}).emitV128ConstBits(dst, lo, hi)
}

//go:noinline
func coldEmitV128CondHook(e *irEmitter, nid uint16) a64.Cond {
	return (&zColdEmitter{e}).emitV128CondToFlags(nid)
}

//go:noinline
func coldEmitV128LoadHook(e *irEmitter, nd *irNode, sub uint8, base Reg, disp int32, useIdx bool, idxReg Reg) {
	(&zColdEmitter{e}).emitV128Load(nd, sub, base, disp, useIdx, idxReg)
}

//go:noinline
func coldEmitV128StHook(e *irEmitter, nd *irNode, base Reg, disp int32, useIdx bool, idxReg Reg) {
	(&zColdEmitter{e}).emitV128Store(nd, base, disp, useIdx, idxReg)
}

//go:noinline
func coldRecordGCHook(e *irEmitter, blk uint16, pos int32, saveGP regMask) {
	(&zColdEmitter{e}).recordGCCallsite(blk, pos, saveGP)
}

//go:noinline
func coldEmitV6StubsHook(e *irEmitter) error {
	ce := &zColdEmitter{e}
	if err := ce.emitV6RefBarrierStubs(); err != nil {
		return err
	}
	if err := ce.emitV6StructAllocStubs(); err != nil {
		return err
	}
	return ce.emitV6ArrayAllocStubs()
}
