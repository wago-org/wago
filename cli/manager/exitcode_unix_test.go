// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build unix

package manager

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestRunnerExitCodeChildSignalHelper(t *testing.T) {
	if os.Getenv("WAGO_TEST_RUNNER_SIGNAL") != "SIGTERM" {
		return
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {}
}

func TestRunnerExitCodeReportsSignalAs128PlusSignal(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestRunnerExitCodeChildSignalHelper$")
	cmd.Env = append(os.Environ(), "WAGO_TEST_RUNNER_SIGNAL=SIGTERM")
	err = cmd.Run()
	if err == nil {
		t.Fatal("expected signaled child to fail")
	}
	code, ok := runnerExitCodeForTest(commandEnvironment{}, err)
	want := 128 + int(syscall.SIGTERM)
	if !ok || code != want {
		t.Fatalf("runnerExitCode = (%d, %v), want (%d, true)", code, ok, want)
	}
}
