// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Run with the patched TinyGo ARM64 SDK to exercise task stacks across GC.
package main

import (
	"runtime"
)

type payload struct {
	first int
	last  int
}

//go:noinline
func park(n int, ready chan<- int, resume <-chan struct{}, result chan<- int) {
	p := &payload{first: n, last: n * 17}
	var scratch [48 << 10]byte
	for i := range scratch {
		scratch[i] = byte(i ^ n)
	}
	ready <- n
	<-resume
	sum := 0
	for i, value := range scratch {
		if value != byte(i^n) {
			panic("saved stack bytes changed")
		}
		sum += int(value)
	}
	result <- sum + p.first + p.last
}

//go:noinline
func reuse(n int, result chan<- int) {
	var scratch [48 << 10]byte
	for _, value := range scratch {
		if value != 0 {
			panic("reused stack was not cleared")
		}
	}
	result <- n
}

//go:noinline
func newTaskPayload(n int, ready chan<- int, resume <-chan struct{}, result chan<- int) {
	p := new(payload)
	p.first = n
	p.last = n ^ 0x1234
	checkTaskPayload(p, ready, resume, result)
}

//go:noinline
func checkTaskPayload(p *payload, ready chan<- int, resume <-chan struct{}, result chan<- int) {
	ready <- p.first
	<-resume
	result <- p.first + p.last
}

//go:noinline
func checkActiveRoot(n int) {
	size := 2000 + n
	allocation := make([]byte, size)
	allocation[0], allocation[size-1] = 0x51, 0x79
	runtime.GC()
	for i := 0; i < 128; i++ {
		grow := make([]byte, size+i)
		grow[0], grow[len(grow)-1] = byte(i), byte(i+1)
		runtime.KeepAlive(grow)
	}
	if len(allocation) != size || allocation[0] != 0x51 || allocation[size-1] != 0x79 {
		panic("lost a root on the active stack")
	}
}

func main() {
	ready := make(chan int)
	resume := make(chan struct{})
	result := make(chan int)
	const tasks = 6
	const iterations = 50
	const scratchSum = (48 << 10) / 256 * 32640
	for batch := range iterations {
		checkActiveRoot(batch)
		for i := range tasks {
			go park(i+batch, ready, resume, result)
		}
		want := 0
		for range tasks {
			want += scratchSum + 18*<-ready
		}
		runtime.GC()
		for range tasks {
			resume <- struct{}{}
		}
		for range tasks {
			want -= <-result
		}
		if want != 0 {
			panic("saved stack values changed")
		}
		runtime.GC()
		go reuse(batch, result)
		if <-result != batch {
			panic("task reuse failed")
		}
		go newTaskPayload(batch, ready, resume, result)
		if <-ready != batch {
			panic("bad parked task")
		}
		runtime.GC()
		resume <- struct{}{}
		if <-result != batch+(batch^0x1234) {
			panic("lost a parked task root")
		}
	}
	println("task reuse and active and parked roots verified")
}
