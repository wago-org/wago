// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import coreruntime "github.com/wago-org/wago/src/core/runtime"

func newModuleCodeStaging(bodyBytes, codeLimit int) *coreruntime.CodeBuffer {
	if bodyBytes < 64<<10 || codeLimit < 256<<10 {
		return nil
	}
	// Reserve virtual space only. Large code is faulted in as it is written,
	// and the estimate never exceeds the configured native image budget.
	capacity := min(bodyBytes, codeLimit/16) * 16
	buffer, err := coreruntime.NewReclaimableStagingCodeBuffer(capacity)
	if err != nil {
		return nil
	}
	return buffer
}

var moduleCodePadding = [...]byte{0x13, 0, 0, 0, 0x13, 0, 0, 0, 0x13, 0, 0, 0}

// appendModuleCode keeps offsets identical for ordinary heap images and
// deferred mappings. The staging buffer owns its growth and relocations use
// the new image returned by each append.
func appendModuleCode(staging *coreruntime.CodeBuffer, image, code []byte, padding int) ([]byte, error) {
	pad := moduleCodePadding[:padding]
	if staging == nil {
		return append(append(image, pad...), code...), nil
	}
	if padding != 0 {
		if err := staging.Append(pad); err != nil {
			return nil, err
		}
	}
	if err := staging.Append(code); err != nil {
		return nil, err
	}
	return staging.Bytes(), nil
}
