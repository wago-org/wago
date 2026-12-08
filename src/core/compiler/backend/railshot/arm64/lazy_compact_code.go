// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type compactLazyFunc struct {
	bodyOff        uint32
	bodyLen        uint32
	localDeclBytes uint32
}

// compactLazyCode replaces pointer-rich m.Code ([]wasm.Func + LocalRuns) with a
// pointer-free 12-byte-per-function span table backed by the module's raw Wasm
// bytes, cutting post-compile retained heap and GC pointer scanning on large
// modules while materializing locals on demand strictly for compiled batches.
type compactLazyCode struct {
	source []byte
	spans  []compactLazyFunc
}

func (c *compactLazyCode) compact(m *wasm.Module, numFuncs int, wasmBytes []byte) {
	if c.spans != nil || m == nil || len(m.Code) < 256 || len(m.Code) != numFuncs ||
		len(wasmBytes) == 0 || uint64(len(wasmBytes)) > uint64(^uint32(0)) {
		return
	}
	basePtr := uintptr(unsafe.Pointer(unsafe.SliceData(wasmBytes)))
	totalLen := uintptr(len(wasmBytes))
	spans := make([]compactLazyFunc, numFuncs)
	for i := range m.Code {
		body := m.Code[i].BodyBytes
		decl := m.Code[i].LocalDeclBytes
		if len(body) == 0 {
			return
		}
		off := uintptr(unsafe.Pointer(unsafe.SliceData(body))) - basePtr
		if off > totalLen || uintptr(len(body)) > totalLen-off || uintptr(decl) > off {
			return
		}
		spans[i] = compactLazyFunc{
			bodyOff:        uint32(off),
			bodyLen:        uint32(len(body)),
			localDeclBytes: decl,
		}
	}
	c.spans = spans
	c.source = wasmBytes
	m.Code = nil
}

func (c *compactLazyCode) bodyBytes(m *wasm.Module, fIdx int) []byte {
	if c.spans != nil {
		s := c.spans[fIdx]
		return c.source[s.bodyOff : s.bodyOff+s.bodyLen]
	}
	return m.Code[fIdx].BodyBytes
}

func (c *compactLazyCode) ensureCodeSlice(m *wasm.Module, numFuncs int) {
	if c.spans != nil && m.Code == nil {
		m.Code = make([]wasm.Func, numFuncs)
	}
}

func (c *compactLazyCode) materializeBatch(m *wasm.Module, numFuncs int, batch []int) error {
	if c.spans == nil {
		return nil
	}
	c.ensureCodeSlice(m, numFuncs)
	for _, fIdx := range batch {
		if len(m.Code[fIdx].BodyBytes) != 0 {
			continue
		}
		s := c.spans[fIdx]
		locals, err := wasm.DecodeLocals(c.source[s.bodyOff-s.localDeclBytes : s.bodyOff])
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d locals: %w", fIdx, err)
		}
		m.Code[fIdx] = wasm.Func{
			Locals:         locals,
			LocalDeclBytes: s.localDeclBytes,
			BodyBytes:      c.source[s.bodyOff : s.bodyOff+s.bodyLen],
		}
	}
	return nil
}
