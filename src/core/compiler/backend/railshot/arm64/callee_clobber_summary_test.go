// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestArm64ScanClobbers(t *testing.T) {
	var a a64.Asm
	a.Add64(X0, X1, X2)          // writes X0
	a.Fadd(0, 1, 2, true)        // writes V0
	a.Fadd(16, 0, 1, false)      // writes V16
	a.Fcmp(0, 1, true)           // writes NZCV only
	a.FmovToGpr(X9, 16, false)   // writes X9
	a.FmovFromGpr(17, X9, false) // writes V17
	a.Ret()

	gp, fp := arm64ScanClobbers(a.B)
	wantGP := regMask((1 << X0) | (1 << X9))
	wantFP := regMask((1 << 0) | (1 << 16) | (1 << 17))
	if gp != wantGP {
		t.Fatalf("gp clobber = 0x%x, want 0x%x", gp, wantGP)
	}
	if fp != wantFP {
		t.Fatalf("fp clobber = 0x%x, want 0x%x", fp, wantFP)
	}
}
