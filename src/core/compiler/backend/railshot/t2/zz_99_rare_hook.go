// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import "github.com/wago-org/wago/src/core/compiler/wasm"

const t2LeanTinyGo = false

type ultraColdPassID uint8

const (
	ultraPeepholeSIMDBitmask ultraColdPassID = iota
	ultraLowerTwoTargetBrTables
	ultraDeReloopConstBrTable
	ultraV6LoopFreeCSE
	ultraElimGCV6BoundsChecks
	ultraPromoteLoopStructFields
	ultraScalarReplaceGCV6Structs
	ultraForwardGCV6StructLoads
	ultraElideFreshGCWriteBarriers
	ultraHoistMem64LoopBounds
)

type rarePassID uint8

const (
	rarePeepholePrefixXor rarePassID = iota
	rareElimLoopBoundsChecks
	rareUnswitchInvariantLoopBranches
	rareVersionCountedLoopTrapGuards
	rareDupTinyLoopLatches
	rareSplitColdTrapOrBranches
	rareSplitCallFreeLoopExits
	rareSplitOuterLoopGaps
	rareUnrollPredicatedBitScanLoops
)

type coldBuildOp uint8

const (
	coldBuildConstV128Zero coldBuildOp = iota
	coldBuildCallRef
	coldBuildReturnCallRef
	coldBuildTableGet
	coldBuildTableSet
	coldBuildV6GCOp
	coldBuildSIMD
)

// Package-level hooks initialized in init() so TinyGo on ELF emits rare MVP
// passes and ultra-cold GC/SIMD/Mem64/BrTable passes as separate cold islands.
var (
	rarePassHook  func(f *Func, id rarePassID, flag bool) bool
	ultraColdHook func(f *Func, id ultraColdPassID) bool
	rareCSEGC     func(f *Func, domIn, domOut []int32)
	coldBuildHook func(b *irBuilder, op coldBuildOp, r *wasm.Reader) (uint16, error)
)

func init() {
	rarePassHook = dispatchRarePass
	ultraColdHook = dispatchUltraColdPass
	rareCSEGC = dispatchRareCSEGC
	coldBuildHook = dispatchColdBuild
}

//go:noinline
func dispatchRareCSEGC(f *Func, domIn, domOut []int32) {
	(&zRareFunc{f}).cseDominatedGCV6Metadata(domIn, domOut)
}

//go:noinline
func dispatchColdBuild(b *irBuilder, op coldBuildOp, r *wasm.Reader) (uint16, error) {
	zb := &zColdBuilder{b}
	switch op {
	case coldBuildConstV128Zero:
		return zb.addConstV128(0, 0)
	case coldBuildCallRef:
		return 0, zb.lowerCallRef(r)
	case coldBuildReturnCallRef:
		return 0, zb.lowerReturnCallRef(r)
	case coldBuildTableGet:
		return 0, zb.lowerTableGet(r)
	case coldBuildTableSet:
		return 0, zb.lowerTableSet(r)
	case coldBuildV6GCOp:
		return 0, zb.lowerV6GCOp(r)
	case coldBuildSIMD:
		return 0, zb.lowerSIMD(r)
	}
	return 0, ErrFallback
}

//go:noinline
func dispatchUltraColdPass(f *Func, id ultraColdPassID) bool {
	zr := &zRareFunc{f}
	switch id {
	case ultraPeepholeSIMDBitmask:
		zr.PeepholeSIMDBitmask()
	case ultraLowerTwoTargetBrTables:
		return zr.lowerTwoTargetBrTables()
	case ultraDeReloopConstBrTable:
		return zr.deReloopConstBrTable()
	case ultraV6LoopFreeCSE:
		zr.runV6LoopFreeCSE()
	case ultraElimGCV6BoundsChecks:
		zr.elimGCV6BoundsChecks()
	case ultraPromoteLoopStructFields:
		zr.promoteLoopStructFields()
	case ultraScalarReplaceGCV6Structs:
		changed := false
		for iter := 0; iter < 3; iter++ {
			if !zr.scalarReplaceNonEscapingStructs() {
				break
			}
			changed = true
		}
		return changed
	case ultraForwardGCV6StructLoads:
		return zr.forwardGCV6StructLoads()
	case ultraElideFreshGCWriteBarriers:
		return zr.elideFreshGCWriteBarriers()
	case ultraHoistMem64LoopBounds:
		return zr.hoistMem64LoopBounds()
	}
	return false
}

//go:noinline
func dispatchRarePass(f *Func, id rarePassID, flag bool) bool {
	zr := &zRareFunc{f}
	switch id {
	case rarePeepholePrefixXor:
		zr.peepholePrefixXor(flag)
	case rareElimLoopBoundsChecks:
		return zr.elimLoopBoundsChecks()
	case rareUnswitchInvariantLoopBranches:
		return zr.unswitchInvariantLoopBranches()
	case rareVersionCountedLoopTrapGuards:
		return zr.versionCountedLoopTrapGuards()
	case rareDupTinyLoopLatches:
		zr.dupTinyLoopLatches()
	case rareSplitColdTrapOrBranches:
		return zr.splitColdTrapOrBranches()
	case rareSplitCallFreeLoopExits:
		zr.splitCallFreeLoopExits()
	case rareSplitOuterLoopGaps:
		zr.splitOuterLoopGaps()
	case rareUnrollPredicatedBitScanLoops:
		return (&zColdFunc{f}).unrollPredicatedBitScanLoops([]int{2, 4})
	}
	return false
}
