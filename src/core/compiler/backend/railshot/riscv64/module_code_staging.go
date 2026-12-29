// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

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

// borrowFunctionCode gives the encoder a writable tail at the aligned
// function entry. Plugins may retain their encoder, so they keep independent
// working storage. The code limit is checked again against the actual length.
func (s *functionEmissionScratch) borrowFunctionCode(staging *coreruntime.CodeBuffer, padding, bodyBytes, remaining int, custom bool) error {
	if custom || remaining < 0 {
		return nil
	}
	if padding != 0 {
		if err := staging.Append(moduleCodePadding[:padding]); err != nil {
			return err
		}
	}
	reserve := min(remaining, max(256, min(bodyBytes, remaining/24)*24))
	tail, err := staging.AppendTail(reserve)
	if err != nil {
		return err
	}
	s.savedCode, s.code = s.code, tail
	s.borrowedCode = true
	return nil
}

func (s *functionEmissionScratch) commitFunctionCode(staging *coreruntime.CodeBuffer, image, code []byte, padding int) ([]byte, error) {
	if s.borrowedCode {
		s.code, s.savedCode = s.savedCode, nil
		s.borrowedCode = false
		if staging.CommitTail(code) {
			staging.ReclaimStagingPrefix()
			return staging.Bytes(), nil
		}
		// The encoder can outgrow its estimate. Padding was committed before
		// emission, and the detached function bytes still need to be appended.
		padding = 0
	}
	next, err := appendModuleCode(staging, image, code, padding)
	if err != nil {
		return nil, err
	}
	if staging != nil {
		staging.ReclaimStagingPrefix()
	}
	s.code = retainFunctionCodeScratch(s.code, code)
	return next, nil
}
