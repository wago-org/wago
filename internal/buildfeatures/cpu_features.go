// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package buildfeatures

const (
	CPUSSEBit = 1 << iota
	CPUBitCountBit
	CPUBMIBit
	CPUAVXBit
	CPUFMABit
	CPUAVX2Bit
	CPUAVX512Bit
	CPULSEBit
	CPUPMULLBit
)

// CPUEnabled is the compile-time ceiling of optional CPU feature families.
// Build tags wago_cpu_baseline, wago_amd64_sse2 (amd64), or wago_no_cpu_<name>
// clear the corresponding bits.
const CPUEnabled = CPUSSE |
	CPUBitCount |
	CPUBMI |
	CPUAVX |
	CPUFMA |
	CPUAVX2 |
	CPUAVX512 |
	CPULSE |
	CPUPMULL
