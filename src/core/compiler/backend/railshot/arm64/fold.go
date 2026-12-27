// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

func foldBin(op wOp, a, b int64, w bool) int64 { return shared.FoldBin(shared.IntOp(op), a, b, w) }
func foldable(op wOp) bool                     { return shared.Foldable(shared.IntOp(op)) }
func foldCompare(op wOp, a, b int64, w bool) int64 {
	return shared.FoldCompare(shared.IntOp(op), a, b, w)
}

func foldUnaryConst(op wOp, a int64, typ machineType) (int64, machineType, bool) {
	v, wide, ok := shared.FoldUnaryConst(shared.IntOp(op), a, typ.is64())
	if !ok {
		return 0, mtI32, false
	}
	if wide {
		return v, mtI64, true
	}
	return v, mtI32, true
}
