// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package shared contains small, architecture-neutral building blocks used by
// Railshot backends. Instruction selection, registers, ABI details, and native
// encoding remain in the architecture packages.
package shared

// MaxNativeFrameBytes matches the execution stack's fence margin. Inbound
// cross-instance wrappers reserve 64 bytes and the target's offset-0 adapter
// reserves another 16 bytes before entering the target body, so the generated
// frame must leave both inside the checked headroom.
const (
	MaxNativeFrameBytes       = 256 << 10
	MaxNativeInboundCallBytes = 64 + 16

	// MaxInitialStackArenaCapacity bounds speculative operand-node storage in one
	// serial compiler scratch. Larger functions use stable fallback chunks.
	MaxInitialStackArenaCapacity = 2048

	// MaxRetainedStackArenaBytes bounds reusable operand-node backing per compiler
	// worker. ARM64 divides this budget among parallel workers in a module.
	// Functions may grow past it for correctness, but the excess is released at
	// the function boundary rather than becoming worker high-water.
	MaxRetainedStackArenaBytes = 1 << 20

	// MaxRetainedGCCallsiteOffsetBytes bounds the reusable temporary root-offset
	// vector per compiler worker. An unusually wide callsite may grow past it for
	// correctness, but that backing is released after the callsite is recorded.
	MaxRetainedGCCallsiteOffsetBytes = 32 << 10
)

// NativeFrameFitsStackFence reports whether a body frame plus fixed entry
// overhead fits inside the already-checked stack-fence headroom.
func NativeFrameFitsStackFence(frameBytes, entryOverhead int) bool {
	return frameBytes >= 0 && entryOverhead >= 0 && entryOverhead <= MaxNativeFrameBytes && frameBytes <= MaxNativeFrameBytes-entryOverhead
}

// StackArenaCapacity estimates operand nodes for one function. An opcode-based
// hint avoids reserving nodes for immediate bytes while bounded slack covers
// operations such as multi-value calls whose lowering may allocate more than one
// node per opcode. A body-size floor keeps malformed or incomplete hints from
// causing allocation cliffs.
func StackArenaCapacity(bodyLen, nLocals, nodeHint int) int {
	legacy := bodyLen + nLocals/4 + 1
	if nodeHint <= 0 {
		return legacy
	}
	precise := nodeHint + nodeHint/2 + nLocals/4 + 1
	if floor := bodyLen/4 + nLocals/4 + 1; precise < floor {
		precise = floor
	}
	if precise > legacy {
		precise = legacy
	}
	return precise
}

// ModuleCodeCapacity estimates the final native image capacity. Expansion is an
// architecture-specific upper estimate of native bytes per Wasm body byte;
// per-function headroom covers alignment and adapters.
func ModuleCodeCapacity(bodyBytes, functions, expansion int) int {
	const maxInt = int(^uint(0) >> 1)
	if bodyBytes < 0 || functions < 0 || expansion <= 0 || functions > (maxInt-64)/16 {
		return 0
	}
	overhead := functions*16 + 64
	if bodyBytes > (maxInt-overhead)/expansion {
		return 0
	}
	return bodyBytes*expansion + overhead
}

// JoinedModuleCodeCapacity tightens a non-compact parallel join's speculative
// allocation once native body sizes are known. Keep alignment space per function
// and a small allowance for module tails. This is only an allocation hint: append
// must still grow for any larger output. Invalid or overflowing hints retain the
// old estimate, and a tighter hint never increases the initial allocation.
func JoinedModuleCodeCapacity(estimate, emittedBytes, functions int) int {
	const maxInt = int(^uint(0) >> 1)
	const tailAllowance = 4096
	if emittedBytes < 0 || functions < 0 || functions > (maxInt-tailAllowance)/16 {
		return estimate
	}
	overhead := functions*16 + tailAllowance
	if emittedBytes > maxInt-overhead {
		return estimate
	}
	return min(estimate, emittedBytes+overhead)
}

// TaperedModuleCodeCapacity keeps the conservative small-module expansion while
// capping how much of that headroom a large module can retain. Expansion values
// are expressed in eighths (32 == 4x, 40 == 5x), avoiding floating point in the
// compiler and allowing architecture-specific measured ratios.
func TaperedModuleCodeCapacity(bodyBytes, functions, smallEighths, largeEighths, maxHeadroom int) int {
	const maxInt = int(^uint(0) >> 1)
	if bodyBytes < 0 || functions < 0 || largeEighths <= 0 || smallEighths < largeEighths || maxHeadroom < 0 || functions > (maxInt-64)/16 {
		return 0
	}
	overhead := functions*16 + 64
	body := uint64(bodyBytes)
	if body > (^uint64(0)-7)/uint64(smallEighths) {
		return 0
	}
	base := (body*uint64(largeEighths) + 7) / 8
	headroom := (body*uint64(smallEighths-largeEighths) + 7) / 8
	if headroom > uint64(maxHeadroom) {
		headroom = uint64(maxHeadroom)
	}
	total := base + headroom + uint64(overhead)
	if total > uint64(maxInt) {
		return 0
	}
	return int(total)
}
