// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build riscv64 && !tinygo

package cage

// StoreStoreFence emits FENCE W, W on riscv64 (Section 5.7).
//
//go:noescape
func StoreStoreFence()
