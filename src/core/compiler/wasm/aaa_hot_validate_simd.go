// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func simdOpEffect(kind InstrKind) simdEffect {
	if buildfeatures.SIMD != 0 {
		if index := kind - InstrV128Load; index < InstrKind(len(simdEffects)) {
			return simdEffects[index]
		}
		if buildfeatures.RelaxedSIMD != 0 {
			if index := kind - InstrI8x16RelaxedSwizzle; index < InstrKind(len(relaxedSIMDEffects)) {
				return relaxedSIMDEffects[index]
			}
		}
	}
	return simdEffect{}
}

func ensureSIMDEffects() {
	if buildfeatures.SIMD != 0 {
		simdEffectsOnce.Do(fillSIMDEffects)
	}
}

func fillSIMDEffects() {
	for _, effect := range simdLoads {
		simdEffects[effect.kind-InstrV128Load] = simdEffect{cat: simdEffLoad, align: effect.align}
	}
	simdEffects[InstrV128Store-InstrV128Load] = simdEffect{cat: simdEffStore}
	for _, effect := range simdMemLane {
		cat := simdEffMemLoadLane
		if effect.kind >= InstrV128Store8Lane && effect.kind <= InstrV128Store64Lane {
			cat = simdEffMemStoreLane
		}
		simdEffects[effect.kind-InstrV128Load] = simdEffect{cat: cat, align: effect.align}
	}
	for _, effect := range simdSplat {
		simdEffects[effect.kind-InstrV128Load] = simdEffect{cat: simdEffSplat, scalar: effect.scalar}
	}
	for _, effect := range simdExtract {
		simdEffects[effect.kind-InstrV128Load] = simdEffect{cat: simdEffExtract, scalar: effect.scalar}
	}
	for _, effect := range simdReplace {
		simdEffects[effect.kind-InstrV128Load] = simdEffect{cat: simdEffReplace, scalar: effect.scalar}
	}
	for _, kind := range simdShift {
		simdEffects[kind-InstrV128Load] = simdEffect{cat: simdEffShift}
	}
	for _, kind := range simdUnary {
		simdEffects[kind-InstrV128Load] = simdEffect{cat: simdEffUnary}
	}
	simdEffects[InstrI8x16Swizzle-InstrV128Load] = simdEffect{cat: simdEffBinary}
	for _, kind := range simdBinary {
		if simdEffects[kind-InstrV128Load].cat == simdEffShift {
			continue
		}
		simdEffects[kind-InstrV128Load] = simdEffect{cat: simdEffBinary}
	}
	for _, k := range [...]InstrKind{
		InstrV128AnyTrue,
		InstrI8x16AllTrue, InstrI16x8AllTrue, InstrI32x4AllTrue, InstrI64x2AllTrue,
		InstrI8x16Bitmask, InstrI16x8Bitmask, InstrI32x4Bitmask, InstrI64x2Bitmask,
	} {
		simdEffects[k-InstrV128Load] = simdEffect{cat: simdPopV128PushI32}
	}
	simdEffects[InstrV128Bitselect-InstrV128Load] = simdEffect{cat: simdBitselect}
	simdEffects[InstrV128Const-InstrV128Load] = simdEffect{cat: simdConst}
	for _, lane := range simdLaneLimits {
		effect := simdEffects[lane.kind-InstrV128Load]
		effect.laneLimit = lane.limit
		simdEffects[lane.kind-InstrV128Load] = effect
	}
}
