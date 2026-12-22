// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

package runtime

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// Variables read by sigurg_linux_amd64.s.
//
//lint:ignore U1000 referenced from assembly
var (
	sigurgOldHandler     uintptr
	sigurgYieldLandPC    uintptr
	sigurgInstalled      atomic.Bool
	sigurgInstallMu      sync.Mutex
	sigurgInstallErr     error
	sigurgOldAction      interruptSigaction
	sigurgOurAction      interruptSigaction
	sigurgTestOldAct     interruptSigaction
	sigurgTestOldHdlr    uintptr
	sigurgTestMu         sync.Mutex
	resumeSegvOldHandler uintptr
	resumeSegvInstalled  atomic.Bool
	resumeSegvMu         sync.Mutex
)

const linuxSA_RESTART = 0x10000000

func asyncPreemptCapableLinux() bool {
	if gd := os.Getenv("GODEBUG"); gd != "" {
		for _, part := range strings.Split(gd, ",") {
			part = strings.TrimSpace(part)
			if part == "asyncpreemptoff=1" || part == "gccheckmark=1" {
				return false
			}
		}
	}
	return true
}

func installStandaloneResumeSegvHandler() error {
	if resumeSegvInstalled.Load() {
		return nil
	}
	resumeSegvMu.Lock()
	defer resumeSegvMu.Unlock()
	if resumeSegvInstalled.Load() {
		return nil
	}
	var old interruptSigaction
	if err := interruptRTSigaction(uintptr(syscall.SIGSEGV), nil, &old); err != nil {
		return fmt.Errorf("read SIGSEGV handler: %w", err)
	}
	if old.handler <= 1 {
		return fmt.Errorf("install resume SIGSEGV handler: previous disposition %#x is not chainable", old.handler)
	}
	atomic.StoreUintptr(&resumeSegvOldHandler, old.handler)
	act := old
	act.handler = addrResumeSegvHandler()
	act.flags |= interruptSA_SIGINFO | interruptSA_ONSTACK
	configureInterruptSigaction(&act)
	if err := interruptRTSigaction(uintptr(syscall.SIGSEGV), &act, nil); err != nil {
		atomic.StoreUintptr(&resumeSegvOldHandler, 0)
		return fmt.Errorf("install resume SIGSEGV handler: %w", err)
	}
	resumeSegvInstalled.Store(true)
	return nil
}

// InstallSigurgYieldHandler chains Wago's SIGURG yield adapter ahead of Go's
// existing SIGURG signal handler. Go's original handler is always invoked
// exactly once per delivered SIGURG so Go's preemption accounting
// (m.preemptGen, m.signalPending) and os/signal.Notify remain intact.
func InstallSigurgYieldHandler() error {
	if sigurgInstalled.Load() {
		return nil
	}
	sigurgInstallMu.Lock()
	defer sigurgInstallMu.Unlock()
	if sigurgInstalled.Load() {
		return nil
	}
	if err := ensureResumeTrigger(); err != nil {
		sigurgInstallErr = err
		return err
	}

	var old interruptSigaction
	if err := interruptRTSigaction(uintptr(syscall.SIGURG), nil, &old); err != nil {
		sigurgInstallErr = fmt.Errorf("read SIGURG handler: %w", err)
		return sigurgInstallErr
	}
	if old.handler <= 1 {
		sigurgInstallErr = fmt.Errorf("install SIGURG handler: previous disposition %#x is not chainable", old.handler)
		return sigurgInstallErr
	}

	sigurgYieldLandPC = addrNativeInterruptTrap()
	atomic.StoreUintptr(&sigurgOldHandler, old.handler)
	sigurgOldAction = old

	act := old
	act.handler = addrSigurgYieldHandler()
	act.flags |= interruptSA_SIGINFO | interruptSA_ONSTACK | linuxSA_RESTART
	configureInterruptSigaction(&act)
	sigurgOurAction = act
	if err := interruptRTSigaction(uintptr(syscall.SIGURG), &act, nil); err != nil {
		atomic.StoreUintptr(&sigurgOldHandler, 0)
		sigurgInstallErr = fmt.Errorf("install SIGURG handler: %w", err)
		return sigurgInstallErr
	}
	sigurgInstalled.Store(true)
	return nil
}

// installTestYieldSignal installs a test-only SIGUSR2 handler that runs the
// exact same full-context capture and landing redirection without invoking
// Go's SIGURG preemption accounting.
func installTestYieldSignal() (func(), error) {
	sigurgTestMu.Lock()
	defer sigurgTestMu.Unlock()
	if err := ensureResumeTrigger(); err != nil {
		return nil, err
	}
	sigurgYieldLandPC = addrNativeInterruptTrap()
	var old interruptSigaction
	if err := interruptRTSigaction(uintptr(syscall.SIGUSR2), nil, &old); err != nil {
		return nil, fmt.Errorf("read SIGUSR2 handler: %w", err)
	}
	atomic.StoreUintptr(&sigurgTestOldHdlr, old.handler)
	sigurgTestOldAct = old
	act := interruptSigaction{
		handler: addrSigusr2TestYieldHandler(),
		flags:   interruptSA_SIGINFO | interruptSA_ONSTACK | linuxSA_RESTART,
	}
	configureInterruptSigaction(&act)
	if err := interruptRTSigaction(uintptr(syscall.SIGUSR2), &act, nil); err != nil {
		atomic.StoreUintptr(&sigurgTestOldHdlr, 0)
		return nil, fmt.Errorf("install SIGUSR2 test handler: %w", err)
	}
	return func() {
		sigurgTestMu.Lock()
		defer sigurgTestMu.Unlock()
		var cur interruptSigaction
		if interruptRTSigaction(uintptr(syscall.SIGUSR2), nil, &cur) == nil && cur.handler == act.handler {
			_ = interruptRTSigaction(uintptr(syscall.SIGUSR2), &sigurgTestOldAct, nil)
		}
		atomic.StoreUintptr(&sigurgTestOldHdlr, 0)
	}, nil
}

// Assembly entry points in sigurg_linux_amd64.s.
func sigurgYieldHandler()
func addrSigurgYieldHandler() uintptr
func sigusr2TestYieldHandler()
func addrSigusr2TestYieldHandler() uintptr
func resumeSegvHandler()
func addrResumeSegvHandler() uintptr
