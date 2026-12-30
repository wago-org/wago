// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !linux

package runtime

import "errors"

// ErrFileCodeMapUnsupported is returned on platforms that do not support direct
// file-backed PROT_READ|PROT_EXEC mappings (e.g. macOS W^X MAP_JIT, Windows).
var ErrFileCodeMapUnsupported = errors.New("file-backed executable code mapping unsupported on this platform")

// MapFileCode returns ErrFileCodeMapUnsupported on non-Linux platforms so
// callers cleanly fall back to MapCode.
func MapFileCode(fd int, offset int64, length int) ([]byte, uintptr, error) {
	return nil, 0, ErrFileCodeMapUnsupported
}
