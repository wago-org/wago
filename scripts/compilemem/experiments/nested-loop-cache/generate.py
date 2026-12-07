#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Create an experimental ARM64 nested-loop scan overlay."""
import argparse
import json
from pathlib import Path
parser = argparse.ArgumentParser()
parser.add_argument("--fast", action="store_true", help="disable shadow rescans for performance measurement")
args = parser.parse_args()
root = Path(__file__).resolve().parents[4]
files = {}
def read(path):
    p = root / path
    return p, p.read_text()
def emit(p, s):
    out = Path('/tmp/wago-nested-' + p.name)
    out.write_text(s)
    files[str(p)] = str(out)
def replace(s, a, b):
    assert s.count(a) == 1, (a, s.count(a))
    return s.replace(a, b, 1)

p,s=read('src/core/compiler/backend/railshot/arm64/compile.go')
s=replace(s,'type scratch struct {','type scratch struct {\n    nestedLoopCache *nestedLoopCache')
emit(p,s)
p,s=read('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go')
s=replace(s,'func (sc *scratch) reset() {','func (sc *scratch) reset() {\n    if sc.nestedLoopCache != nil { sc.nestedLoopCache.n = 0 }')
emit(p,s)
p,s=read('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go')
a='\t\tsetLocals, hasCall := scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)'
b='''        var setLocals []uint16
        var hasCall bool
        if f.inlineDepth == 0 && f.localBase == 0 && f.conditionalBoundsSized && f.nLocals <= 64 {
            sc := f.scratchState()
            if sc.nestedLoopCache == nil { sc.nestedLoopCache = new(nestedLoopCache) }
            setLocals, hasCall = scanNestedCached(r, f.classifier, sc.loopSetLocals, collect, sc.nestedLoopCache)
        } else {
            setLocals, hasCall = scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)
        }'''
s=replace(s,a,b)
emit(p,s)
p,s=read('src/core/compiler/backend/railshot/arm64/aaa_hot_control.go')
a='func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) (setLocals []uint16, hasCall bool) {'
b='''func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) ([]uint16, bool) {
    return scanLoopSetLocalsImpl(source, classifier, dst, uses, nil)
}
func scanLoopSetLocalsImpl(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses, cache *nestedLoopCache) (setLocals []uint16, hasCall bool) {'''
s=replace(s,a,b)
a='\tdepth := 0\n\tvar lowLocals uint64'
b='''\tdepth := 0
    var collector *nestedLoopCollector
    var collectorStore nestedLoopCollector
    if cache != nil && (uses == nil || uses.work == nil) {
        collector = &collectorStore
        collector.cache = cache
        if uses != nil { collector.hints = uses.hints }
    }
\tvar lowLocals uint64'''
s=replace(s,a,b)
a='''\t\t\tif op != 0x20 {
\t\t\t\tif index < 64 {'''
b='''\t\t\tif op != 0x20 {
                collector.local(index)
\t\t\t\tif index < 64 {'''
s=replace(s,a,b)
a='''\t\tcase 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40:
\t\t\tif uses != nil'''
b='''\t\tcase 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40:
            collector.invalidate()
\t\t\tif uses != nil'''
s=replace(s,a,b)
a='''\t\tif uses != nil && (op == 0x41 || op == 0x42) {
\t\t\timm = wasm.InstructionImmediate{}'''
b='''\t\tif uses != nil && (op == 0x41 || op == 0x42) {
            collector.constant(op, r)
\t\t\timm = wasm.InstructionImmediate{}'''
s=replace(s,a,b)
a='''\t\tif uses != nil && (usesBulkScratch(imm.Kind)'''
b='''        if op != 0x02 && op != 0x03 && op != 0x04 && op != 0x1f && op != 0x0b && op != 0x41 && op != 0x42 { collector.invalidate() }
\t\tif uses != nil && (usesBulkScratch(imm.Kind)'''
s=replace(s,a,b)
a='''\t\tcase 0x02, 0x03, 0x04, 0x1f:
\t\t\tdepth++
\t\tcase 0x0b:
\t\t\tif depth == 0 {'''
b='''\t\tcase 0x02, 0x03, 0x04, 0x1f:
\t\t\tdepth++
            if op == 0x03 { collector.begin(depth, r.Offset()) }
\t\tcase 0x0b:
            collector.end(depth)
\t\t\tif depth == 0 {'''
s=replace(s,a,b)
cache_source = (Path(__file__).parent/'cache.go.txt').read_text()
if args.fast:
    a = cache_source.index('            var shadowUses *scopedLoopConstUses')
    b = cache_source.index('            if uses != nil { uses.mask, uses.blocked', a)
    cache_source = cache_source[:a] + cache_source[b:]
    a = cache_source.index('            if expectedCall || !slices.Equal')
    b = cache_source.index('            return dst, false', a)
    cache_source = cache_source[:a] + cache_source[b:]
s += '\n' + cache_source
emit(p,s)
Path('/tmp/wago-nested-overlay.json').write_text(json.dumps({'Replace':files}))
