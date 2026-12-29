// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && ((darwin && arm64) || (linux && (amd64 || arm64)))

package wago

// On TinyGo native targets without finalizer-backed staging, emit directly into
// demand-paged off-heap mmap code buffers instead of staging a duplicate copy on
// TinyGo's non-shrinking heap.
const deferCodeMappingDefault = false
