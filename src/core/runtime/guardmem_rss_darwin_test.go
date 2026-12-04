// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && wago_guardpage && !tinygo

package runtime

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// Run alone in a fresh process so another test's high-water mark cannot hide
// pages faulted in by releasing an otherwise sparse guest memory.
func TestGuardedSparseReleasePeakRSS(t *testing.T) {
	const child = "WAGO_TEST_SPARSE_RELEASE_RSS"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGuardedSparseReleasePeakRSS$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	const size = 64 << 20
	j, err := NewJobMemoryGuarded(size, size)
	if err != nil {
		t.Fatal(err)
	}
	// Only three physical pages need backing, regardless of logical size.
	for _, off := range []int{0, size / 2, size - 1} {
		j.LinearMemory()[off] = 0xab
	}
	var before, after syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &before); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseJobMemory(j); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &after); err != nil {
		t.Fatal(err)
	}
	t.Logf("peak RSS before release %d, after %d, growth %d bytes", before.Maxrss, after.Maxrss, after.Maxrss-before.Maxrss)
	if growth := after.Maxrss - before.Maxrss; growth > 8<<20 {
		t.Fatalf("sparse release raised peak RSS by %d bytes; want <= 8 MiB", growth)
	}
	reused, err := AcquireJobMemoryGuarded(size, size)
	if err != nil {
		t.Fatal(err)
	}
	defer reused.Close()
	if reused != j {
		t.Fatal("reservation was not reused")
	}
	for _, off := range []int{0, size / 2, size - 1} {
		if got := reused.LinearMemory()[off]; got != 0 {
			t.Fatalf("byte %d = %#x after reuse", off, got)
		}
	}
}
