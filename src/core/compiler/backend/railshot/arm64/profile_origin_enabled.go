// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && wago_profile

package arm64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

// Origins live beside existing deferred nodes only in profiling builds.
// Neither node payloads nor emitted runtime trap payloads change.
type profileOrigin struct {
	function, pc, caller uint32
	valid                bool
	node                 bool
}
type profileFnState struct {
	sites        shared.CodeSites
	inlineParent uint32
	inlineFrames []shared.NativeInlineFrame
	nodes        map[*elem]profileOrigin
	traps        map[int]profileOrigin
	trapBranches []int
	active       profileOrigin
	emission     shared.SourceEmission
}

func (f *zT1Fn) rememberProfileNode(node *elem) {
	if f.nodes == nil {
		f.nodes = make(map[*elem]profileOrigin)
	}
	f.nodes[node] = profileOrigin{function: f.traceFuncIdx, pc: f.wasmPC, caller: f.inlineParent, valid: true, node: true}
}
func (f *zT1Fn) enterProfileNode(node *elem) profileOrigin {
	previous := f.active
	f.switchProfileOrigin(f.nodes[node])
	return previous
}
func (f *zT1Fn) recordProfileTrap(branch int) {
	origin := f.active
	if !origin.valid || !origin.node {
		if f.inlineParent == 0 {
			return
		}
		origin = profileOrigin{function: f.traceFuncIdx, pc: f.wasmPC, caller: f.inlineParent, valid: true}
	}
	if f.traps == nil {
		f.traps = make(map[int]profileOrigin)
	}
	f.traps[branch] = origin
	f.trapBranches = append(f.trapBranches, branch)
}
func (f *zT1Fn) profileTrapOrigin(branch int) (uint32, uint32, bool) {
	origin, ok := f.traps[branch]
	return origin.function, origin.pc, ok && origin.valid
}

func (f *zT1Fn) switchProfileOrigin(origin profileOrigin) {
	f.emission.Switch(f.a.Len(), shared.EmissionOrigin{Function: origin.function, PC: origin.pc, InlineParent: origin.caller, Valid: origin.valid})
	f.active = origin
}
func (f *zT1Fn) rewindProfileEmission(at int) {
	f.sites.Rewind(at)
	f.emission.Rewind(at)
	for len(f.trapBranches) > 0 && f.trapBranches[len(f.trapBranches)-1] >= at {
		delete(f.traps, f.trapBranches[len(f.trapBranches)-1])
		f.trapBranches = f.trapBranches[:len(f.trapBranches)-1]
	}
}
func (f *zT1Fn) profileEmissionRanges() []shared.NativeSourceRange { return f.emission.Ranges() }

func (f *zT1Fn) recordProfileCodeSite(start int, kind string) {
	if f.stats != nil && f.stats.RecordSources {
		f.sites.Add(start, f.a.Len(), kind)
	}
}
func (f *zT1Fn) profileCodeSites() []shared.NativeCodeSite { return f.sites.Ranges() }

func (f *zT1Fn) enterProfileInline() uint32 {
	previous := f.inlineParent
	f.inlineFrames = append(f.inlineFrames, shared.NativeInlineFrame{Function: f.traceFuncIdx, WasmOffset: f.wasmPC, Parent: previous})
	f.inlineParent = uint32(len(f.inlineFrames))
	return previous
}
func (f *zT1Fn) leaveProfileInline(previous uint32)              { f.inlineParent = previous }
func (f *zT1Fn) profileTrapCaller(branch int) uint32             { return f.traps[branch].caller }
func (f *zT1Fn) profileInlineFrames() []shared.NativeInlineFrame { return f.inlineFrames }

func (f *zT1Fn) enterProfileInstruction() profileOrigin {
	previous := f.active
	f.switchProfileOrigin(profileOrigin{function: f.traceFuncIdx, pc: f.wasmPC, caller: f.inlineParent, valid: true})
	return previous
}
