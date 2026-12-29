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

func (*zT1Fn) checkObserveGPWrites()      {}
func (*zT1Fn) checkTrackMemRef(*elem)     {}
func (*zT1Fn) checkConsumeMemRef(*elem)   {}
func (*zT1Fn) checkZeroExtendMemAddr(Reg) {}

func (*zT1Fn) checkBeginFlush([]nodeID) bool               { return false }
func (*zT1Fn) checkBeginFlushMasked([]nodeID, uint64) bool { return false }
func (*zT1Fn) checkEndFlush()                              {}
func (*zT1Fn) checkUse(*elem)                              {}
func (*zT1Fn) checkOccupy(*elem, Reg, bool)                {}
func (*zT1Fn) checkBeginSlots(int, int, int) func()        { return nil }
func (*zT1Fn) checkImmutable(Reg, bool, int)               {}
func (*zT1Fn) checkCallClobber()                           {}
func (*zT1Fn) checkCallClobberPreservingPins()             {}
func checkSize(machineType) int                            { return 0 }

func (*zT1Fn) checkBeginRegMoves([]regMove, bool) func() { return nil }

func (*zT1Fn) checkInputs(*elem) {}

func (*zT1Fn) checkHostSyncHomes(regMask, regMask) {}
func (*zT1Fn) checkEndLifetimes()                  {}

// Ordinary trap scopes must not capture a diagnostic mask in a defer.
type regallocWriteMask struct{}

func (*zT1Fn) checkTerminalWrites() regallocWriteMask { return regallocWriteMask{} }
func (*zT1Fn) checkRestoreWrites(regallocWriteMask)   {}

func (*zT1Fn) checkReleaseImmutableGP(Reg) {}

func (*zT1Fn) checkReleaseImmutableFP(Reg) {}

// Ordinary input scopes retain no masks or argument setup.
type regallocReadMask struct{}

func checkProtectRead(*zT1Fn, Reg, bool, bool) regallocReadMask { return regallocReadMask{} }
func checkRestoreRead(*zT1Fn, regallocReadMask)                 {}
func checkGlobalCell(*zT1Fn)                                    {}
func (*zT1Fn) checkPauseSaveRestore(body func())                { body() }
