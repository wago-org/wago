// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64

// compilemem-darwin times one public compilation. Its parent measures the
// process peak RSS; guest instantiation and execution are deliberately absent.
package main

import (
	"os"
	"runtime"
	"strconv"
	"time"

	wago "github.com/wago-org/wago"
)

func main() {
	if len(os.Args) != 2 {
		panic("usage: compilemem-darwin module.wasm")
	}
	input, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	config := wago.NewRuntimeConfig().WithFunctionWorkers(1)
	start := time.Now()
	compiled, err := wago.Compile(config, input)
	elapsed := time.Since(start).Nanoseconds()
	if err != nil {
		panic(err)
	}
	_, err = os.Stdout.WriteString(strconv.FormatInt(elapsed, 10) + " " + strconv.Itoa(compiled.CodeSize()) + "\n")
	if err != nil {
		panic(err)
	}
	runtime.KeepAlive(compiled)
	if err = compiled.Close(); err != nil {
		panic(err)
	}
}
