// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// GCNativeCodeBytes attributes emitted code to stable WasmGC families. Fields
// are diagnostic and may overlap when one sequence serves multiple purposes;
// TotalBytes remains the authoritative emitted function size.
type GCNativeCodeBytes struct {
	Total            int
	Allocation       int
	HandleResolution int
	TypeCast         int
	NullCheck        int
	BoundsCheck      int
	Barrier          int
	SpillReload      int
	HelperCall       int
	SharedStub       int
	TrapStub         int
	RootMap          int
}

func (s *GCNativeCodeBytes) Add(other GCNativeCodeBytes) {
	if s == nil {
		return
	}
	s.Total += other.Total
	s.Allocation += other.Allocation
	s.HandleResolution += other.HandleResolution
	s.TypeCast += other.TypeCast
	s.NullCheck += other.NullCheck
	s.BoundsCheck += other.BoundsCheck
	s.Barrier += other.Barrier
	s.SpillReload += other.SpillReload
	s.HelperCall += other.HelperCall
	s.SharedStub += other.SharedStub
	s.TrapStub += other.TrapStub
	s.RootMap += other.RootMap
}

// RecordOpcodeBytes attributes emitted code bytes for WasmGC 0xFB sub-opcode sub.
// When barrierFromSub is true, barrier bytes are inferred from sub; otherwise
// explicitBarrier controls whether barrier bytes are recorded.
func (s *GCNativeCodeBytes) RecordOpcodeBytes(sub uint32, n int, barrierFromSub, explicitBarrier bool) {
	if s == nil || n <= 0 {
		return
	}
	switch sub {
	case 0, 1, 6, 7, 8, 9, 10:
		s.Allocation += n
	}
	switch sub {
	case 2, 3, 4, 5, 11, 12, 13, 14, 15, 16, 17, 18, 19:
		s.HandleResolution += n
	}
	switch sub {
	case 20, 21, 22, 23, 24, 25:
		s.TypeCast += n
	}
	switch sub {
	case 20, 21, 22, 23, 24, 25, 29, 30:
		s.NullCheck += n
	}
	switch sub {
	case 11, 12, 13, 14, 16, 17, 18, 19:
		s.BoundsCheck += n
	}
	if barrierFromSub {
		switch sub {
		case 5, 14, 16, 17, 18, 19:
			s.Barrier += n
		}
	} else if explicitBarrier {
		s.Barrier += n
	}
}
