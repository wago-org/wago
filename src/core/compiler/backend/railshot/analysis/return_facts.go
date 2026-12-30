// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package analysis

// ReturnFactFlags describes proven interprocedural return properties of a
// single-result local function, propagated bottom-up along SCC compilation waves.
type ReturnFactFlags uint8

const (
	ReturnFactConstI32      ReturnFactFlags = 1 << iota // always returns ConstVal (i32) when returning normally
	ReturnFactConstI64                                  // always returns ConstVal (i64) when returning normally
	ReturnFactKnownBits                                 // KnownZero / KnownOne masks are sound for the return value
	ReturnFactNonNegI32                                 // sign bit (bit 31) of i32 return is provably 0
	ReturnFactNonNullRef                                // reference return is provably non-null
	ReturnFactConcreteGCRef                             // reference return is provably a non-null heap struct/array (not null, i31, or externref)
	ReturnFactExactGCType                               // reference return is provably of GC type GCTypeIdx (when non-null)
)

// ReturnFact summarizes sound interprocedural facts about a callee's return
// value, collected from earlier SCC waves and consumed by callers in `t2/`.
type ReturnFact struct {
	Flags     ReturnFactFlags
	GCTypeIdx uint32
	ConstVal  uint64
	KnownZero uint64 // bits provably 0 in the return value
	KnownOne  uint64 // bits provably 1 in the return value
}

// MergeReturnFacts meets two return facts from different return paths of the
// same function into their sound intersection.
func MergeReturnFacts(a, b ReturnFact) ReturnFact {
	if a.Flags == 0 || b.Flags == 0 {
		return ReturnFact{}
	}
	var out ReturnFact
	if a.Flags&ReturnFactConstI32 != 0 && b.Flags&ReturnFactConstI32 != 0 && uint32(a.ConstVal) == uint32(b.ConstVal) {
		out.Flags |= ReturnFactConstI32
		out.ConstVal = uint64(uint32(a.ConstVal))
	}
	if a.Flags&ReturnFactConstI64 != 0 && b.Flags&ReturnFactConstI64 != 0 && a.ConstVal == b.ConstVal {
		out.Flags |= ReturnFactConstI64
		out.ConstVal = a.ConstVal
	}
	if a.Flags&ReturnFactKnownBits != 0 && b.Flags&ReturnFactKnownBits != 0 {
		kz := a.KnownZero & b.KnownZero
		ko := a.KnownOne & b.KnownOne
		if kz != 0 || ko != 0 {
			out.Flags |= ReturnFactKnownBits
			out.KnownZero = kz
			out.KnownOne = ko
		}
	}
	if a.Flags&ReturnFactNonNegI32 != 0 && b.Flags&ReturnFactNonNegI32 != 0 {
		out.Flags |= ReturnFactNonNegI32
	}
	if a.Flags&ReturnFactNonNullRef != 0 && b.Flags&ReturnFactNonNullRef != 0 {
		out.Flags |= ReturnFactNonNullRef
	}
	if a.Flags&ReturnFactConcreteGCRef != 0 && b.Flags&ReturnFactConcreteGCRef != 0 {
		out.Flags |= ReturnFactConcreteGCRef
	}
	if a.Flags&ReturnFactExactGCType != 0 && b.Flags&ReturnFactExactGCType != 0 && a.GCTypeIdx == b.GCTypeIdx {
		out.Flags |= ReturnFactExactGCType
		out.GCTypeIdx = a.GCTypeIdx
	}
	return out
}
