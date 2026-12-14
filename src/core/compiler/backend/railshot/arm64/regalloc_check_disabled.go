// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !wago_regalloccheck

package arm64

// Guard each hook with this constant so ordinary builds erase argument setup too.
const regallocCheckEnabled = false

// First in fn so the empty ordinary-build state does not change its layout.
type regallocFnState struct{}

func (*fn) checkObserveGPWrites()      {}
func (*fn) checkTrackMemRef(*elem)     {}
func (*fn) checkConsumeMemRef(*elem)   {}
func (*fn) checkZeroExtendMemAddr(Reg) {}

func (*fn) checkBeginFlush([]nodeID) bool               { return false }
func (*fn) checkBeginFlushMasked([]nodeID, uint64) bool { return false }
func (*fn) checkEndFlush()                              {}
func (*fn) checkUse(*elem)                              {}
func (*fn) checkOccupy(*elem, Reg, bool)                {}
func (*fn) checkBeginSlots(int, int, int) func()        { return nil }
func (*fn) checkImmutable(Reg, bool, int)               {}
func (*fn) checkCallClobber()                           {}
func (*fn) checkCallClobberPreservingPins()             {}
func checkSize(machineType) int                         { return 0 }

func (*fn) checkBeginRegMoves([]regMove, bool) func() { return nil }

func (*fn) checkInputs(*elem) {}

func (*fn) checkHostSyncHomes(regMask, regMask) {}
func (*fn) checkEndLifetimes()                  {}

// Ordinary trap scopes must not capture a diagnostic mask in a defer.
type regallocWriteMask struct{}

func (*fn) checkTerminalWrites() regallocWriteMask { return regallocWriteMask{} }
func (*fn) checkRestoreWrites(regallocWriteMask)   {}

func (*fn) checkReleaseImmutableGP(Reg) {}

func (*fn) checkReleaseImmutableFP(Reg) {}

// Ordinary input scopes retain no masks or argument setup.
type regallocReadMask struct{}

func checkProtectRead(*fn, Reg, bool, bool) regallocReadMask { return regallocReadMask{} }
func checkRestoreRead(*fn, regallocReadMask)                 {}
func checkGlobalCell(*fn)                                    {}
func (*fn) checkPauseSaveRestore(body func())                { body() }
