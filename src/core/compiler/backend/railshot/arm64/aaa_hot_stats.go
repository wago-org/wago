// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (s *CodegenStats) addFlushBelowRoot(deferred bool) {
	if diagnosticsEnabled && s != nil {
		s.FlushBelowRoots++
		if deferred {
			s.FlushBelowDeferred++
		}
	}
}

func (s *CodegenStats) addCallFlush() {
	if diagnosticsEnabled && s != nil {
		s.CallFlushes++
	}
}

func (s *CodegenStats) addReload() {
	if diagnosticsEnabled && s != nil {
		s.Reloads++
	}
}

func (s *CodegenStats) addBoundsCheck() {
	if diagnosticsEnabled && s != nil {
		s.BoundsChecks++
	}
}

func (s *CodegenStats) addBoundsElidable() {
	if diagnosticsEnabled && s != nil {
		s.BoundsChecksElidable++
	}
}

func (s *CodegenStats) addGCSpillReloadBytes(n int) {
	if diagnosticsEnabled && s != nil && n > 0 {
		s.GCCodeBytes.SpillReload += n
	}
}

// call records one call lowering of the given kind.
func (s *CodegenStats) call(kind string) {
	if !diagnosticsEnabled || s == nil {
		return
	}
	if s.Calls == nil {
		s.Calls = make(map[string]int)
	}
	s.Calls[kind]++
}
