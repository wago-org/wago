// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package buildfeatures

import "testing"

func TestCustomMatchesFullFeatureMask(t *testing.T) {
	const allBits = BulkMemoryOperationsBit |
		MultiValueBit |
		MutableGlobalBit |
		NonTrappingFloatToIntConversionBit |
		ReferenceTypesBit |
		SignExtensionOpsBit |
		SIMDBit |
		ExtendedConstBit |
		TailCallBit |
		ExtendedConstExpressionsBit |
		TypedFunctionReferencesBit |
		GCBit |
		ExceptionHandlingBit |
		MultiMemoryBit |
		Memory64Bit |
		Table64Bit |
		ThreadsBit |
		CompactImportsBit |
		WideArithmeticBit |
		RelaxedSIMDBit |
		CustomPageSizesBit |
		StackSwitchingBit

	if want := (StackSwitchingBit << 1) - 1; allBits != want {
		t.Fatalf("allBits = %#x, want %#x", allBits, want)
	}
	if wantCustom := Enabled != allBits; Custom != wantCustom {
		t.Fatalf("Custom = %v, want %v (Enabled=%#x allBits=%#x)", Custom, wantCustom, Enabled, allBits)
	}
}
