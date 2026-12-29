// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux

package watchsupervisor

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestIsProcGoneHandlesENOENTAndESRCH(t *testing.T) {
	if !isProcGone(os.ErrNotExist) {
		t.Fatal("isProcGone(os.ErrNotExist) = false")
	}
	if !isProcGone(fmt.Errorf("read children: %w", syscall.ESRCH)) {
		t.Fatal("isProcGone(wrapped ESRCH) = false")
	}
	if isProcGone(syscall.EACCES) {
		t.Fatal("isProcGone(EACCES) = true")
	}
}
