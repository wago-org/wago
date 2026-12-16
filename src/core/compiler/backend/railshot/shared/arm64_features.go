// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "strings"

// ARM64Features is an immutable compile-time selection of optional AArch64 ISA
// extensions. ARMv8.0-A and NEON (ASIMD) are architectural and need no bit.
type ARM64Features uint32

const (
	ARM64LSE ARM64Features = 1 << iota
	ARM64PMULL
)

const ARM64KnownFeatures = ARM64LSE | ARM64PMULL

func (f ARM64Features) Has(required ARM64Features) bool { return f&required == required }

// Normalize drops unknown feature bits.
func (f ARM64Features) Normalize() ARM64Features { return f & ARM64KnownFeatures }

// String formats enabled optional ARM64 feature bits for diagnostics.
func (f ARM64Features) String() string {
	if f == 0 {
		return "armv8.0"
	}
	var names []string
	if f.Has(ARM64LSE) {
		names = append(names, "lse")
	}
	if f.Has(ARM64PMULL) {
		names = append(names, "pmull")
	}
	return strings.Join(names, ",")
}

// ARM64HostFeatures reports the optional ARM64 ISA extensions supported by the
// current host CPU.
func ARM64HostFeatures() (f ARM64Features) {
	if ARM64SupportsLSE() {
		f |= ARM64LSE
	}
	if ARM64SupportsPMULL() {
		f |= ARM64PMULL
	}
	return f
}
