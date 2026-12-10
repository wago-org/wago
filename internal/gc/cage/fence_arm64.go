// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo

package cage

// StoreStoreFence emits DMB ISHST on arm64 (Section 5.7) to order chunk map
// publication before any pointer into the freshly claimed chunk is written.
//
//go:noescape
func StoreStoreFence()
