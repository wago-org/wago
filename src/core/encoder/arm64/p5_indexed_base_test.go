// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "testing"

func TestP5IndexedBaseReuseFPAndUXTW(t *testing.T) {
	// Consecutive float field loads with intervening FADD must reuse X16 = X26 + X20.
	a := Asm{DenseIdxDisp: true, ReuseIndexedBase: true}
	a.LdrFIdx(0, X26, X20, 4, false)
	a.LdrFIdx(1, X26, X20, 8, false)
	a.Fadd(0, 0, 1, false)
	a.LdrFIdx(2, X26, X20, 12, false)
	a.Fadd(0, 0, 2, false)
	a.StrFIdx(X26, X20, 0, 16, false)
	if a.IndexedBaseReuses != 3 {
		t.Fatalf("FP struct field reuse = %d hits, want 3 (total bytes=%d)", a.IndexedBaseReuses, len(a.B))
	}
	// 1 ADD + 3 LDR + 2 FADD + 1 STR = 7 instructions = 28 bytes (instead of 10 = 40 bytes)
	if len(a.B) != 28 {
		t.Fatalf("FP struct field code size = %d bytes, want 28", len(a.B))
	}

	// UXTW indexed base reuse across consecutive GP/FP field loads.
	u := Asm{DenseIdxDisp: true, ReuseIndexedBase: true}
	u.LoadIdxUXTW(X0, X26, X21, 4, 4, false, false)
	u.LoadIdxUXTW(X1, X26, X21, 8, 4, false, false)
	u.Add32(X0, X0, X1)
	u.LdrFIdxUXTW(0, X26, X21, 12, false)
	u.StrFIdxUXTW(X26, X21, 0, 16, false)
	if u.IndexedBaseReuses != 3 {
		t.Fatalf("UXTW struct field reuse = %d hits, want 3 (total bytes=%d)", u.IndexedBaseReuses, len(u.B))
	}
	// 1 ADD UXTW + 2 LDR + 1 ADD32 + 1 FLDR + 1 FSTR = 6 instructions = 24 bytes
	if len(u.B) != 24 {
		t.Fatalf("UXTW struct field code size = %d bytes, want 24", len(u.B))
	}
}
