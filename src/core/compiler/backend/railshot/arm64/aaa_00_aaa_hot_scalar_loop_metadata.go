// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func (f *fn) newScalarLoopMetadataBudget() scalarLoopMetadataBudget {
	return scalarLoopMetadataBudget{remaining: scalarLoopMetadataLimit, stats: f.stats}
}

func (b *scalarLoopMetadataBudget) take(n int) bool {
	if n > b.remaining {
		b.stats.peep("scalar-loop-metadata-limit")
		return false
	}
	b.remaining -= n
	return true
}
