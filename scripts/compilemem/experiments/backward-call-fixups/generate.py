#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype resolving earlier local calls during serial function emission."""
import json
from pathlib import Path
import sys

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
text = source.read_text()
anchor = '''			if !relocs.appendFunction(i, rl) {'''
assert text.count(anchor) == 1
text = text.replace(anchor, '''			if !policy.CompactNative && !sc.directPreparedBounded && !streamingImage {
				rl = patchEarlierCalls(fnCode, i, entry, internalEntry, hostAdapters, inlineTargets, rl)
			}
''' + anchor, 1)
anchor = '''// taskDirectCallModule proves that the task scheduler cannot run another Go'''
assert text.count(anchor) == 1
helper = '''// patchEarlierCalls is an experimental serial-only early-fixup pass.
// Retain tails, helper calls, omitted bodies, invalid fields, and unpatchable
// displacements for the original module finalizer and its existing errors.
func patchEarlierCalls(code []byte, caller int, entry, internal []int, adapters []bool, targets inlineTargetTable, relocs []callReloc) []callReloc {
	if len(relocs) == 0 { return relocs }
	asm := &a64.Asm{B: code}
	out := relocs[:0]
	for _, rl := range relocs {
		target := int(rl.target)
		if !rl.gcObject && !rl.tail && rl.target != invalidCallRelocField &&
			target < caller && target < len(entry) && target < len(internal) && target < len(adapters) &&
			!targets.omitStandaloneBody(target, adapters[target]) &&
			rl.at != invalidCallRelocField && len(code) >= 4 && uint64(rl.at) <= uint64(len(code)-4) {
			to := entry[target]
			if rl.internal { to = internal[target] }
			if to >= 0 && to < entry[caller] && asm.PatchBranch26(int(rl.at), to-entry[caller]) {
				continue
			}
		}
		out = append(out, rl)
	}
	return out
}

'''
text = text.replace(anchor, helper + anchor, 1)
half = '--half-capacity' in sys.argv
if half:
    old = '''		relocs := newCallRelocTable(n, relocCap)'''
    new = '''		capacity := relocCap
		if !policy.CompactNative { capacity /= 2 }
		relocs := newCallRelocTable(n, capacity)'''
    assert text.count(old) == 1
    text = text.replace(old, new, 1)
suffix = '-half' if half else ''
out = Path('/tmp/wago-backward-call-fixups' + suffix + '-compile.go')
out.write_text(text)
Path('/tmp/wago-backward-call-fixups' + suffix + '-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
