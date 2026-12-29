// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo))

package runtime

import (
	"syscall"
	"unsafe"
)

const linuxPMDPageBytes = 2 << 20

func preferSmallLinearPages(mem []byte, initialBytes int) {
	// Keep the initially sparse prefix on base pages. A growing memory can
	// still use huge pages beyond this window.
	if initialBytes <= linuxPMDPageBytes && len(mem) >= linuxPMDPageBytes {
		preferBasePages(mem[:linuxPMDPageBytes])
	}
}

func preferSmallStackPages(mem []byte) {
	// Native stacks grow downward. A shallow invocation should not commit a
	// huge page at the top of a mostly untouched reservation.
	if len(mem) >= linuxPMDPageBytes {
		preferBasePages(mem[len(mem)-linuxPMDPageBytes:])
	}
}

func preferSmallCodePages(mem []byte) {
	if len(mem) >= linuxPMDPageBytes {
		preferBasePages(mem)
	}
}

func preferBasePages(mem []byte) {
	if syscall.Getpagesize() != 4096 {
		return
	}
	// Older kernels and policies that reject the advice can use the mapping
	// with their ordinary backing strategy.
	_, _, _ = syscall.Syscall(syscall.SYS_MADVISE, uintptr(unsafe.Pointer(unsafe.SliceData(mem))),
		uintptr(len(mem)), syscall.MADV_NOHUGEPAGE)
}

// Reuse normally preserves a reservation's previous advice. At the boundary
// size, always use the same policy as a new reservation.
func prepareReusedLinearPages(mem []byte, initialBytes int) {
	if initialBytes == linuxPMDPageBytes && len(mem) > linuxPMDPageBytes {
		preferBasePages(mem[:linuxPMDPageBytes])
	}
}

// reclaimSmallLinearPages clears only committed base pages of a moderately
// sized private mapping. This keeps the working set warm for the next
// instance without faulting in pages the previous instance left untouched.
func reclaimSmallLinearPages(mem []byte) bool {
	const page = 4096
	// A full clear keeps two Wasm pages warm for the next invocation.
	// Its rounded extent includes the basedata prefix.
	const warmBytes = (basedataSize + 2*65536 + page - 1) &^ (page - 1)
	if len(mem) <= warmBytes || syscall.Getpagesize() != page {
		return false
	}
	var vector [jobMemoryReclaimThreshold / page]byte
	present := vector[:len(mem)/page]
	return linearPageResidency(mem, present) && reclaimSparsePageRuns(mem, present)
}

// reclaimSparseLinearPages retains at most 64 KiB of working pages. The
// caller owns the entire rounded mapping and has stopped guest execution.
func reclaimSparseLinearPages(mem []byte, logicalBytes int) bool {
	const page, maxResident = 4096, 16
	const pages = linuxPMDPageBytes/page + 1
	midSize := logicalBytes > jobMemoryReclaimThreshold && logicalBytes < linuxPMDPageBytes
	if (!midSize && logicalBytes != linuxPMDPageBytes) || syscall.Getpagesize() != page ||
		len(mem) != roundUpPage(basedataSize+logicalBytes) {
		return false
	}
	var vector [pages]byte
	present := vector[:len(mem)/page]
	if !linearPageResidency(mem, present) {
		return false
	}
	count := 0
	// Keep the highest resident pages of a grown reservation. Reclaim
	// the other runs so a large previous instance cannot fill the cache.
	for index := len(present) - 1; index >= 0; index-- {
		if present[index]&1 == 0 {
			continue
		}
		count++
		if count > maxResident {
			if !midSize {
				return false
			}
			present[index] = 0
		}
	}
	return count != 0 && reclaimSparsePageRuns(mem, present)
}

func linearPageResidency(mem, present []byte) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_MINCORE,
		uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem)),
		uintptr(unsafe.Pointer(unsafe.SliceData(present))))
	return errno == 0
}

func reclaimSparsePageRuns(mem, present []byte) bool {
	const page = 4096
	for start := 0; start < len(present); {
		resident := present[start]&1 != 0
		end := start + 1
		for end < len(present) && (present[end]&1 != 0) == resident {
			end++
		}
		part := mem[start*page : end*page]
		if resident {
			clear(part)
		} else if err := madviseDontNeed(part); err != nil {
			// Nonresident pages can hold swapped data. Fall back to a
			// whole-range reset if any gap could not be reclaimed.
			return false
		}
		start = end
	}
	return true
}
