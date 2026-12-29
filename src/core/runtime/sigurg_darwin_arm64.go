// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins && !wago_no_guardpage

package runtime

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// Variables read by sigurg_darwin_arm64.s.
//
//lint:ignore U1000 referenced from assembly
var (
	sigurgOldHandler  uintptr
	sigurgYieldLandPC uintptr
	sigurgInstalled   atomic.Bool
	sigurgInstallMu   sync.Mutex
	sigurgInstallErr  error
	sigurgOldAction   darwinSigaction
	sigurgOurAction   darwinSigaction
	sigurgTestOldAct  darwinSigaction
	sigurgTestOldHdlr uintptr
	sigurgTestMu      sync.Mutex
)

// asyncPreemptCapable checks whether Go asynchronous preemption via SIGURG
// appears enabled. Reading GODEBUG alone is not authoritative if changed after
// startup, so we also check for asyncpreemptoff=1 and gccheckmark=1 and keep
// capability selection explicit before entering unbounded P-retaining code.
func asyncPreemptCapableDarwin() bool {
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

// InstallSigurgYieldHandler chains Wago's SIGURG yield adapter ahead of Go's
// existing SIGURG signal handler. Go's original handler is always invoked
// exactly once per delivered SIGURG so Go's preemption accounting
// (m.preemptGen, m.signalPending, Darwin pendingPreemptSignals) and
// os/signal.Notify remain intact.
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

	var old darwinSigaction
	if errno := sigaction(syscall.SIGURG, nil, &old); errno != 0 {
		sigurgInstallErr = fmt.Errorf("read SIGURG handler: %w", errno)
		return sigurgInstallErr
	}
	if old.Handler <= 1 {
		sigurgInstallErr = fmt.Errorf("install SIGURG handler: previous disposition %#x is not chainable", old.Handler)
		return sigurgInstallErr
	}

	sigurgYieldLandPC = addrDarwinNativeInterruptTrap()
	atomic.StoreUintptr(&sigurgOldHandler, old.Handler)
	sigurgOldAction = old

	act := darwinSigaction{
		Handler: addrSigurgYieldHandler(),
		Mask:    old.Mask,
		Flags:   old.Flags | darwinSASigInfo | darwinSAOnStack | darwinSARestart,
	}
	sigurgOurAction = act
	if errno := sigaction(syscall.SIGURG, &act, nil); errno != 0 {
		atomic.StoreUintptr(&sigurgOldHandler, 0)
		sigurgInstallErr = fmt.Errorf("install SIGURG handler: %w", errno)
		return sigurgInstallErr
	}
	sigurgInstalled.Store(true)
	return nil
}

// installTestYieldSignal installs a test-only SIGUSR2 handler that runs the
// exact same mcontext64 full-context capture and landing redirection without
// invoking Go's SIGURG preemption accounting. Used by Milestone 1 tests to
// stress-test capture/resume at high frequency independently of Go's SIGURG.
func installTestYieldSignal() (func(), error) {
	sigurgTestMu.Lock()
	defer sigurgTestMu.Unlock()
	if err := ensureResumeTrigger(); err != nil {
		return nil, err
	}
	sigurgYieldLandPC = addrDarwinNativeInterruptTrap()
	var old darwinSigaction
	if errno := sigaction(syscall.SIGUSR2, nil, &old); errno != 0 {
		return nil, fmt.Errorf("read SIGUSR2 handler: %w", errno)
	}
	atomic.StoreUintptr(&sigurgTestOldHdlr, old.Handler)
	sigurgTestOldAct = old
	act := darwinSigaction{
		Handler: addrSigusr2TestYieldHandler(),
		Mask:    0,
		Flags:   darwinSASigInfo | darwinSAOnStack | darwinSARestart,
	}
	if errno := sigaction(syscall.SIGUSR2, &act, nil); errno != 0 {
		atomic.StoreUintptr(&sigurgTestOldHdlr, 0)
		return nil, fmt.Errorf("install SIGUSR2 test handler: %w", errno)
	}
	return func() {
		sigurgTestMu.Lock()
		defer sigurgTestMu.Unlock()
		var cur darwinSigaction
		if sigaction(syscall.SIGUSR2, nil, &cur) == 0 && cur.Handler == act.Handler {
			_ = sigaction(syscall.SIGUSR2, &sigurgTestOldAct, nil)
		}
		atomic.StoreUintptr(&sigurgTestOldHdlr, 0)
	}, nil
}

// Assembly entry points in sigurg_darwin_arm64.s.
func sigurgYieldHandler()
func addrSigurgYieldHandler() uintptr
func sigusr2TestYieldHandler()
func addrSigusr2TestYieldHandler() uintptr
