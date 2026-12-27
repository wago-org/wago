// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && (amd64 || arm64) && !tinygo

package runtime

import (
	"syscall"
	_ "unsafe"
)

// syscall6 enters a dynamically imported libSystem function through the Go
// runtime's foreign-call boundary. Darwin guard faults and cold Mach-thread
// interruption share this declaration.
//
//go:uintptrescapes
//go:linkname syscall6 syscall.syscall6
func syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// rawSyscall6 calls a libSystem function without entersyscall/exitsyscall, so
// the calling goroutine keeps its P. Use it only for short calls that must not
// wait for the scheduler, such as while another thread is Mach-suspended.
//
//go:uintptrescapes
//go:linkname rawSyscall6 syscall.rawSyscall6
func rawSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)
