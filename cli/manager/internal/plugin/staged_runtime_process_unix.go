// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux || darwin

package plugin

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
)

// runBoundStagedRuntime is defense in depth behind the platform process-creation
// restriction: the private group still makes cancellation atomic while never
// signaling a PID/PGID after Wait has reaped the child.
func runBoundStagedRuntime(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var (
		mu     sync.Mutex
		reaped bool
	)
	command.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		if reaped {
			return os.ErrProcessDone
		}
		return killStagedRuntimeGroup(command)
	}
	if err := command.Start(); err != nil {
		return err
	}
	err := command.Wait()
	mu.Lock()
	reaped = true
	mu.Unlock()
	return err
}

func killStagedRuntimeGroup(command *exec.Cmd) error {
	if command.Process == nil {
		// Start failures have no process group to reap; preserve the original
		// exec error instead of panicking while performing defensive cleanup.
		return os.ErrProcessDone
	}
	err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	// On Darwin, signaling a process group whose leader is already a zombie
	// can return EPERM instead of ESRCH.
	if runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM) {
		return os.ErrProcessDone
	}
	return err
}
