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

var arm64AuxvFeatures = func() (lse, pmull bool) {
	auxv, err := os.Open("/proc/self/auxv")
	if err != nil {
		return false, false
	}
	defer auxv.Close()
	return arm64AuxvCPUFeatures(auxv)
}

var arm64LSEAvailable, arm64PMULLAvailable = arm64AuxvFeatures()

func arm64AuxvCPUFeatures(auxv io.Reader) (lse, pmull bool) {
	const (
		atNull       = 0
		atHWCAP      = 16
		hwcapPMULL   = 1 << 4
		hwcapAtomics = 1 << 8
	)
	var entry [16]byte
	for {
		if _, err := io.ReadFull(auxv, entry[:]); err != nil {
			return false, false
		}
		switch binary.LittleEndian.Uint64(entry[:8]) {
		case atNull:
			return false, false
		case atHWCAP:
			hwcap := binary.LittleEndian.Uint64(entry[8:])
			return hwcap&hwcapAtomics != 0, hwcap&hwcapPMULL != 0
		}
	}
}

func arm64AuxvSupportsLSE(auxv io.Reader) bool {
	lse, _ := arm64AuxvCPUFeatures(auxv)
	return lse
}

// ARM64SupportsLSE reports native acquire/release single-instruction atomics.
func ARM64SupportsLSE() bool { return arm64LSEAvailable }

// ARM64SupportsPMULL reports native 64x64->128 polynomial multiply (PMULL).
func ARM64SupportsPMULL() bool { return arm64PMULLAvailable }
