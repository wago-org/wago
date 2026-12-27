// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func (f *fn) privateMonomorphicTailTarget(typ, table uint32) (int, bool) {
	hint, immutable := f.immutableTable(table)
	if !(buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop)) || !f.opt(optRegABI) || profileEnabled || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 ||
		table != 0 || !immutable || !hint.typed || hint.monomorphicTarget < 0 || len(f.m.Tables) != 1 || f.m.ImportedFuncCount() != 0 ||
		f.m.Tables[0].Init != nil || f.m.Tables[0].Type.Limits.Addr64 {
		return 0, false
	}
	ft, ok := f.m.TypeFunc(typ)
	if !ok || !sigFitsRegABI(ft) || !sigIsIntOnly(ft) {
		return 0, false
	}
	key, ok := f.m.StructuralTypeKeyChecked(typ)
	if !ok || key != hint.typeKey {
		return 0, false
	}
	return hint.monomorphicTarget, true
}

func (f *fn) constantPrivateTailTarget(typ, table uint32, slot uint64) (int, bool) {
	target, ok := f.privateMonomorphicTailTarget(typ, table)
	if !ok {
		return 0, false
	}
	return shared.ConstantPrivateTailTarget(f.m, target, slot)
}
