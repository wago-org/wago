// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && wago_lean

package t2

import "github.com/wago-org/wago/src/core/compiler/wasm"

const t2LeanTinyGo = true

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

func rarePassHook(*Func, rarePassID, bool) bool { return false }
func ultraColdHook(*Func, ultraColdPassID) bool { return false }
func rareCSEGC(*Func, []int32, []int32)         {}

//go:noinline
func coldBuildHook(b *irBuilder, op coldBuildOp, r *wasm.Reader) (uint16, error) {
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
