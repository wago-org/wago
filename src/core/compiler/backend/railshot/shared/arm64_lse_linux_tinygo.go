// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && linux && tinygo

package shared

import (
	"encoding/binary"
	"io"
	"os"
)

var arm64LSEAvailable = func() bool {
	auxv, err := os.Open("/proc/self/auxv")
	if err != nil {
		return false
	}
	defer auxv.Close()
	return arm64AuxvSupportsLSE(auxv)
}()

func arm64AuxvSupportsLSE(auxv io.Reader) bool {
	const (
		atNull       = 0
		atHWCAP      = 16
		hwcapAtomics = 1 << 8
	)
	var entry [16]byte
	for {
		if _, err := io.ReadFull(auxv, entry[:]); err != nil {
			return false
		}
		switch binary.LittleEndian.Uint64(entry[:8]) {
		case atNull:
			return false
		case atHWCAP:
			return binary.LittleEndian.Uint64(entry[8:])&hwcapAtomics != 0
		}
	}
}

// ARM64SupportsLSE reports native acquire/release single-instruction atomics.
func ARM64SupportsLSE() bool { return arm64LSEAvailable }

// ARM64SupportsPMULL reports native 64x64->128 polynomial multiply (PMULL).
func ARM64SupportsPMULL() bool { return false }
