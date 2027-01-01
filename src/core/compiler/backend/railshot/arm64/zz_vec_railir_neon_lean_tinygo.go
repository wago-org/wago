// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && tinygo && wago_lean

package arm64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"

type zColdNeon struct{}
type zColdVecEmit struct{ *zColdEmitter }

func (zColdNeon) isNeonConstFillLoop(*t2.Func, uint16) bool       { return false }
func (zColdNeon) isNeonIndexedCopyLoop(*t2.Func, uint16) bool     { return false }
func (zColdNeon) isNeonReduceDAGLoop(*t2.Func, uint16) bool       { return false }
func (zColdNeon) isNeonMapLoop(*t2.Func, uint16) bool             { return false }
func (zColdNeon) isNeonArrayVectorizable(*t2.Func, uint16) bool   { return false }
func (zColdNeon) isNeonOuterF64MatvecInner(*t2.Func, uint16) bool { return false }
func (*zColdVecEmit) tryEmitNeonConstFillPreLoop(uint16) int      { return -1 }
func (*zColdVecEmit) tryEmitNeonIndexedCopyPreLoop(uint16) int    { return -1 }
func (*zColdVecEmit) tryEmitNeonReduceDAGPreLoop(uint16) int      { return -1 }
func (*zColdVecEmit) tryEmitNeonMapPreLoop(uint16) int            { return -1 }
func (*zColdVecEmit) tryEmitNeonArrayPreLoop(uint16) int          { return -1 }
func (*zColdVecEmit) tryEmitNeonOuterF64MatvecPreLoop(uint16) int { return -1 }
func (*zColdEmitter) tryEmitNeonMultiWordCopyPreLoop(uint16) int  { return -1 }
func (*zColdEmitter) tryEmitNeonScalarFallbackPreLoop(uint16) int { return -1 }
