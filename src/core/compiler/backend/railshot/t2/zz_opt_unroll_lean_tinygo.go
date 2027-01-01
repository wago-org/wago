// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && wago_lean

package t2

type zColdFunc struct{ *Func }

func (*zColdFunc) unrollSmallInnerLoops(int) bool           { return false }
func (*zColdFunc) unrollCountedLoops() bool                 { return false }
func (*zColdFunc) foldUnrolledConstants() bool              { return false }
func (*zColdFunc) unrollDynamicCountedLoops(int, bool) bool { return false }
func (*zColdFunc) reassociateUnrolledReductions()           {}
func (*zColdFunc) foldFPMinMaxNum() bool                    { return false }
func (*zRareFunc) recognizeLoopIdioms() bool                { return false }
func (*zRareFunc) lowerLoopConstDivRem() bool               { return false }
func (*zRareFunc) markNonTrappingDivs()                     {}
func (*zRareFunc) hoistLoopInvDivRem() bool                 { return false }
