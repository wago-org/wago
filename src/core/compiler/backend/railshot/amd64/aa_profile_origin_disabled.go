// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !wago_profile

package amd64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

//lint:ignore U1000 zero-state counterpart of the wago_profile compiler fields
type profileFnState struct{}
type profileOrigin struct{}

func (*zT1Fn) recordProfileCodeSite(int, string)         {}
func (*zT1Fn) profileCodeSites() []shared.NativeCodeSite { return nil }

func (*zT1Fn) rememberProfileNode(*elem)                    {}
func (*zT1Fn) enterProfileNode(*elem) profileOrigin         { return profileOrigin{} }
func (*zT1Fn) recordProfileTrap(int)                        {}
func (*zT1Fn) profileTrapOrigin(int) (uint32, uint32, bool) { return 0, 0, false }

func (*zT1Fn) profileEmissionRanges() []shared.NativeSourceRange { return nil }

func (*zT1Fn) switchProfileOrigin(profileOrigin) {}

func (*zT1Fn) enterProfileInline() uint32                      { return 0 }
func (*zT1Fn) leaveProfileInline(uint32)                       {}
func (*zT1Fn) profileTrapCaller(int) uint32                    { return 0 }
func (*zT1Fn) profileInlineFrames() []shared.NativeInlineFrame { return nil }

func (*zT1Fn) enterProfileInstruction() profileOrigin { return profileOrigin{} }
