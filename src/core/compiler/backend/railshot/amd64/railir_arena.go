// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	goruntime "runtime"
	"sync"
	"unsafe"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

const irScratchArenaBytes = 16 << 20 // 16 MiB virtual reservation (0 RSS until touched)

type irArenaPair struct {
	main *coreruntime.ScratchArena
	tmp  *coreruntime.ScratchArena
}

var irArenaPool struct {
	mu    sync.Mutex
	pairs []irArenaPair
}

func irArenaPoolMax() int {
	n := goruntime.GOMAXPROCS(0)
	if n < 4 {
		return 4
	}
	if n > 32 {
		return 32
	}
	return n
}

func acquireIRPair() (main, tmp *coreruntime.ScratchArena) {
	irArenaPool.mu.Lock()
	if n := len(irArenaPool.pairs); n > 0 {
		p := irArenaPool.pairs[n-1]
		irArenaPool.pairs[n-1] = irArenaPair{}
		irArenaPool.pairs = irArenaPool.pairs[:n-1]
		main, tmp = p.main, p.tmp
	}
	irArenaPool.mu.Unlock()
	if main != nil {
		main.Reset()
	} else {
		main, _ = coreruntime.NewScratchArena(irScratchArenaBytes)
	}
	if tmp != nil {
		tmp.Reset()
	} else {
		tmp, _ = coreruntime.NewScratchArena(irScratchArenaBytes)
	}
	return main, tmp
}

func releaseIRPair(main, tmp *coreruntime.ScratchArena) {
	reclaim := func(a *coreruntime.ScratchArena) {
		if a == nil {
			return
		}
		if a.HighWater() >= 2<<20 {
			a.Reclaim()
		} else {
			a.Reset()
		}
	}
	reclaim(main)
	reclaim(tmp)
	if main != nil && tmp != nil {
		maxKeep := irArenaPoolMax()
		irArenaPool.mu.Lock()
		if len(irArenaPool.pairs) < maxKeep {
			irArenaPool.pairs = append(irArenaPool.pairs, irArenaPair{main: main, tmp: tmp})
			irArenaPool.mu.Unlock()
			return
		}
		irArenaPool.mu.Unlock()
	}
	if main != nil {
		_ = main.Close()
	}
	if tmp != nil {
		_ = tmp.Close()
	}
}

// irArenaMake allocates a zeroed slice of n pointer-free T elements from the
// off-heap ScratchArena, falling back to the Go heap if the arena is exhausted.
func irArenaMake[T any](a *coreruntime.ScratchArena, n int) []T {
	if n <= 0 {
		return nil
	}
	var zero T
	elemSize := int(unsafe.Sizeof(zero))
	align := int(unsafe.Alignof(zero))
	if a != nil && elemSize > 0 && n <= (1<<30)/elemSize {
		if buf := a.AllocAlignedZeroed(n*elemSize, align); buf != nil {
			return unsafe.Slice((*T)(unsafe.Pointer(&buf[0])), n)
		}
	}
	return make([]T, n)
}

// irArenaMakeNoZero allocates an unzeroed slice of n pointer-free T elements
// from the off-heap ScratchArena. Callers must overwrite elements before reading.
func irArenaMakeNoZero[T any](a *coreruntime.ScratchArena, n int) []T {
	if n <= 0 {
		return nil
	}
	var zero T
	elemSize := int(unsafe.Sizeof(zero))
	align := int(unsafe.Alignof(zero))
	if a != nil && elemSize > 0 && n <= (1<<30)/elemSize {
		if buf := a.AllocAligned(n*elemSize, align); buf != nil {
			return unsafe.Slice((*T)(unsafe.Pointer(&buf[0])), n)
		}
	}
	return make([]T, n)
}

// irArenaCap allocates a length-0 slice with capacity capN of pointer-free T
// elements from the off-heap ScratchArena.
func irArenaCap[T any](a *coreruntime.ScratchArena, capN int) []T {
	if capN <= 0 {
		return nil
	}
	return irArenaMakeNoZero[T](a, capN)[:0]
}
