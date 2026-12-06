// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var integerLoadMapEnabled = os.Getenv("WAGO_ARM64_NO_INTEGER_LOAD_MAP") != "1"

const integerLoadMapWorkLimit = 4096

// Integer recipes use the same owned candidate, source-order Q groups, widened
// memory immediates, nontrapping eligibility guards and scalar tail as floats.
func (p *floatMapPlan) valueType() machineType {
	if p.integer {
		return mtI32
	}
	return mapFloatType(p.wide)
}
func (p *floatMapPlan) load(op byte) bool {
	if p.integer {
		return op == 0x28
	}
	return op == 0x2a || op == 0x2b
}
func (p *floatMapPlan) constant(op byte) bool {
	if p.integer {
		return op == 0x41
	}
	return op == 0x43 || op == 0x44
}
func (p *floatMapPlan) binary(op byte) bool {
	if p.integer {
		switch op {
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73:
			return true
		}
		return false
	}
	return op >= 0x92 && op <= 0x95 || op >= 0xa0 && op <= 0xa3
}
