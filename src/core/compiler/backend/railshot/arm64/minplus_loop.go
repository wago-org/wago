// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Recognize two contiguous i32 signed-min updates with one invariant memory
// operand. The fixed-size scan admits no other memory or control effects.
type minPlusPlan struct {
	counter, dst, src, pivot int
	limit                    uint32
	scalarReloadPivot        bool
}
