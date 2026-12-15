// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"fmt"
)

// emitFloatConstPool appends deduplicated scalar constants after the terminating
// code and patches every LDR literal site. The pool is opaque to the native
// finalizer, which still remaps each PC-relative load when it compacts code.
func (f *fn) emitFloatConstPool() error {
	if len(f.scratchState().floatPool) == 0 {
		return nil
	}
	poolStart := f.a.Len()
	hasV128 := false
	for _, c := range f.scratchState().floatPool {
		if c.v128 {
			hasV128 = true
			break
		}
	}
	if hasV128 {
		for f.a.Len()&15 != 0 {
			f.a.B = append(f.a.B, 0, 0, 0, 0)
		}
		for _, c := range f.scratchState().floatPool {
			if !c.v128 {
				continue
			}
			off := f.a.Len()
			var raw [16]byte
			binary.LittleEndian.PutUint64(raw[0:8], c.bits)
			binary.LittleEndian.PutUint64(raw[8:16], c.hiBits)
			f.a.B = append(f.a.B, raw[:]...)
			for head := c.head; head != 0; {
				s := f.scratchState().floatPoolSites[head-1]
				if !f.a.PatchLiteral19(int(s.off), off) {
					return fmt.Errorf("arm64: v128 literal at %d is out of range from load at %d", off, s.off)
				}
				head = s.next
			}
		}
	}
	if f.a.Len()&7 != 0 {
		f.a.B = append(f.a.B, 0, 0, 0, 0)
	}
	for _, c := range f.scratchState().floatPool {
		if c.v128 {
			continue
		}
		off := f.a.Len()
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], c.bits)
		size := 4
		if c.f64 {
			size = 8
		}
		f.a.B = append(f.a.B, raw[:size]...)
		for head := c.head; head != 0; {
			s := f.scratchState().floatPoolSites[head-1]
			if !f.a.PatchLiteral19(int(s.off), off) {
				return fmt.Errorf("arm64: float literal at %d is out of range from load at %d", off, s.off)
			}
			head = s.next
		}
	}
	f.recordOpaqueData(poolStart, f.a.Len())
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.LiteralPoolBytes += f.a.Len() - poolStart
	}
	f.scratchState().floatPool = f.scratchState().floatPool[:0]
	f.scratchState().floatPoolSites = f.scratchState().floatPoolSites[:0]
	return nil
}
