#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype conservative vector-recipe facts from an existing loop scan."""
import argparse
import json
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[4])
root = parser.parse_args().root.resolve()
overlay = {}
def edit(name, changes):
    source = root / name
    text = source.read_text()
    for old, new in changes:
        assert text.count(old) == 1, (old, text.count(old))
        text = text.replace(old, new, 1)
    target = Path('/tmp/wago-loop-recipe-' + source.name)
    target.write_text(text)
    overlay[str(source)] = str(target)

path = 'src/core/compiler/backend/railshot/arm64/aaa_hot_control.go'
old = 'func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) (setLocals []uint16, hasCall bool) {'
new = '''type loopRecipeFacts struct { loads, stores uint8; signedShift, complete bool }
func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) ([]uint16, bool) {
    return scanLoopSetLocalsFacts(source, classifier, dst, uses, nil)
}
func scanLoopSetLocalsFacts(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses, facts *loopRecipeFacts) (setLocals []uint16, hasCall bool) {'''
edit(path, [
    (old, new),
    ('\t\tif op >= 0x45 && op <= 0xc4 {\n\t\t\tcontinue',
     '\t\tif op >= 0x45 && op <= 0xc4 {\n            if facts != nil && op == 0x75 { facts.signedShift = true }\n\t\t\tcontinue'),
    ('\t\tif op >= 0x28 && op <= 0x3e {\n\t\t\tif err := classifier.SkipScalarMemoryImmediate(r); err != nil {',
     '''\t\tif op >= 0x28 && op <= 0x3e {
            if facts != nil {
                if op == 0x28 && facts.loads < 6 { facts.loads++ }
                if op == 0x36 && facts.stores < 2 { facts.stores++ }
            }
\t\t\tif err := classifier.SkipScalarMemoryImmediate(r); err != nil {'''),
    ('\t\t\t\treturn\n\t\t\t}\n\t\t\tdepth--\n\t\t}\n\t}\n}\n\nfunc loopInstructionMayCall',
     '\t\t\t\tif facts != nil { facts.complete = true }\n\t\t\t\treturn\n\t\t\t}\n\t\t\tdepth--\n\t\t}\n\t}\n}\n\nfunc loopInstructionMayCall'),
])
path = 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go'
edit(path, [
    ('\twideConstContext := wideScopedLoopConstsEnabled',
     '\tvar recipeFacts loopRecipeFacts\n\twideConstContext := wideScopedLoopConstsEnabled'),
    ('\t\tsetLocals, hasCall := scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)',
     '\t\tsetLocals, hasCall := scanLoopSetLocalsFacts(r, f.classifier, f.scratchState().loopSetLocals, collect, &recipeFacts)'),
    ('\t\t\t\t\tf.emitMinPlusLoop(r)',
     '\t\t\t\t\tif !recipeFacts.complete || recipeFacts.loads >= 6 && recipeFacts.stores >= 2 { f.emitMinPlusLoop(r) }'),
    ('\t\t\t\t\tf.emitAbsReduceLoop(r)',
     '\t\t\t\t\tif !recipeFacts.complete || recipeFacts.signedShift { f.emitAbsReduceLoop(r) }'),
])
Path('/tmp/wago-loop-recipe-overlay.json').write_text(json.dumps({'Replace': overlay}))
