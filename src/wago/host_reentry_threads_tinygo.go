// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && scheduler.threads

package wago

// Allow multiple stack segments while keeping the existing eight slots for
// collector activation state, including the initial call.
const maxHostReentryDepth = 7
const hostReentryFixedThreadStacks = true
