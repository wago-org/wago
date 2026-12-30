// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"

// Package-level hooks initialized in init() so TinyGo on ELF emits zColdEmitter,
// zColdVecEmit, and zColdSIMD as one contiguous cold island separated from
// the hot scalar AMD64 emitter and module driver.
var (
	coldVecEmitHook      func(e *irEmitter, kind uint8, bid uint16) int
	coldEmitNodeHook     func(e *irEmitter, nid uint16, nd *irNode)
	coldEmitThrowHook    func(e *irEmitter, nd *irNode)
	coldEmitV128BitsHook func(e *irEmitter, dst Reg, lo, hi uint64)
	coldEmitV128LoadHook func(e *irEmitter, nd *irNode, sub uint8, base, idx Reg, scale byte, disp int32, hasIdx bool)
	coldRecordGCHook     func(e *irEmitter, blk uint16, pos int32, saveGP regMask)
	coldEmitV6StubsHook  func(e *irEmitter) error
	coldEmitV6BarrierHk  func(e *irEmitter)
)

func init() {
	coldVecEmitHook = dispatchColdVecEmit
	coldEmitNodeHook = dispatchColdEmitNode
	coldEmitThrowHook = dispatchColdEmitThrow
	coldEmitV128BitsHook = dispatchColdEmitV128Bits
	coldEmitV128LoadHook = dispatchColdEmitV128Load
	coldRecordGCHook = dispatchColdRecordGC
	coldEmitV6StubsHook = dispatchColdEmitV6Stubs
	coldEmitV6BarrierHk = dispatchColdEmitV6Barriers
}

//go:noinline
func dispatchColdVecEmit(e *irEmitter, kind uint8, bid uint16) int {
	ve := &zColdVecEmit{&zColdEmitter{e}}
	switch kind {
	case 0:
		return ve.tryEmitSIMDConstFillPreLoop(bid)
	case 1:
		return ve.tryEmitSIMDCopyPreLoop(bid)
	case 2:
		return ve.tryEmitSIMDReduceDAGPreLoop(bid)
	case 3:
		return ve.tryEmitSIMDMapPreLoop(bid)
	case 4:
		return ve.tryEmitSIMDArrayPreLoop(bid)
	}
	return -1
}

//go:noinline
func dispatchColdVecMatch(f *t2.Func, hdrID uint16, hasLoad, hasStore bool) bool {
	var zs zColdSIMD
	if hasStore && zs.isSIMDConstFillLoop(f, hdrID) {
		return true
	}
	if hasLoad && hasStore && zs.isSIMDCopyLoop(f, hdrID) {
		return true
	}
	if hasLoad && zs.isSIMDReduceDAGLoop(f, hdrID) {
		return true
	}
	if hasStore && zs.isSIMDMapLoop(f, hdrID) {
		return true
	}
	return zs.isSIMDArrayVectorizable(f, hdrID)
}

//go:noinline
func dispatchColdVecPreLoop(e *irEmitter, bid uint16, hasLoad, hasStore bool) int {
	ir := e.ir
	if int(bid) < len(ir.Blocks) && ir.Blocks[bid].VecMatchState == 1 {
		return -1
	}
	var zs zColdSIMD
	scalarOff := -1
	if hasStore && zs.isSIMDConstFillLoop(ir, bid) {
		scalarOff = coldVecEmitHook(e, 0, bid)
	}
	if scalarOff < 0 && hasLoad && hasStore && zs.isSIMDCopyLoop(ir, bid) {
		scalarOff = coldVecEmitHook(e, 1, bid)
	}
	if scalarOff < 0 && hasLoad && zs.isSIMDReduceDAGLoop(ir, bid) {
		scalarOff = coldVecEmitHook(e, 2, bid)
	}
	if scalarOff < 0 && hasStore && zs.isSIMDMapLoop(ir, bid) {
		scalarOff = coldVecEmitHook(e, 3, bid)
	}
	if scalarOff < 0 && zs.isSIMDArrayVectorizable(ir, bid) {
		scalarOff = coldVecEmitHook(e, 4, bid)
	}
	return scalarOff
}

//go:noinline
func dispatchColdEmitNode(e *irEmitter, nid uint16, nd *irNode) {
	(&zColdEmitter{e}).emitNodeCold(nid, nd)
}

//go:noinline
func dispatchColdEmitThrow(e *irEmitter, nd *irNode) {
	(&zColdEmitter{e}).emitThrow(nd)
}

//go:noinline
func dispatchColdEmitV128Bits(e *irEmitter, dst Reg, lo, hi uint64) {
	(&zColdEmitter{e}).emitV128ConstBits(dst, lo, hi)
}

//go:noinline
func dispatchColdEmitV128Load(e *irEmitter, nd *irNode, sub uint8, base, idx Reg, scale byte, disp int32, hasIdx bool) {
	(&zColdEmitter{e}).emitV128Load(nd, sub, base, idx, scale, disp, hasIdx)
}

//go:noinline
func dispatchColdRecordGC(e *irEmitter, blk uint16, pos int32, saveGP regMask) {
	(&zColdEmitter{e}).recordGCCallsite(blk, pos, saveGP)
}

//go:noinline
func dispatchColdEmitV6Stubs(e *irEmitter) error {
	ce := &zColdEmitter{e}
	ce.emitV6HdrStubs()
	if err := ce.emitV6StructAllocStubs(); err != nil {
		return err
	}
	return ce.emitV6ArrayAllocStubs()
}

//go:noinline
func dispatchColdEmitV6Barriers(e *irEmitter) {
	(&zColdEmitter{e}).emitV6RefBarrierStubs()
}
