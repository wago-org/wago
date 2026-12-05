// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage

package wago

import (
	"testing"
	"unsafe"

	wruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

func TestGuardBuildExplicitPreparedErrorClearsExceptionHandler(t *testing.T) {
	jm, err := wruntime.NewJobMemory(65536)
	if err != nil {
		t.Fatal(err)
	}
	defer jm.Close()
	cell := (*uint64)(unsafe.Add(unsafe.Pointer(&jm.LinearMemory()[0]), -int(abi.EHHandlerPtrOffset)))
	*cell = 1234
	c := &Compiled{boundsMode: BoundsChecksExplicit}
	// A short trap buffer causes CallPrepared to fail before native entry.
	if err := callNative(c, nil, jm, false, 0, nil, nil, nil); err == nil {
		t.Fatal("expected an incomplete trap buffer error")
	}
	if *cell != 0 {
		t.Fatalf("exception handler after error = %d, want zero", *cell)
	}
}
