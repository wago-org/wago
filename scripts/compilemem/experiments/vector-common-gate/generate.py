#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate an experimental shared vector-recipe eligibility overlay."""
import argparse
import json
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--out", type=Path, default=Path("/tmp/wago-vector-common-gate"))
args = parser.parse_args()
root = Path("src/core/compiler/backend/railshot/arm64")
out = args.out.resolve()
out.mkdir(parents=True, exist_ok=True)
replacements = {}

# Removing guards from the helpers is safe only while this remains their sole
# production call site. Fail closed if a future edit introduces another one.
recipe_names = ("emitMaxSumLoop", "emitDotLoop", "emitMinPlusLoop", "emitFloatMapLoop",
                "emitIntegerLoadMap", "emitIntegerWordMap", "emitAbsReduceLoop")
for name in recipe_names:
    pattern = re.compile(r"\." + name + r"\s*\(")
    sites = [(path.name, len(pattern.findall(path.read_text()))) for path in root.glob("*.go")
             if not path.name.endswith("_test.go")]
    sites = [(name, count) for name, count in sites if count]
    if sites != [("aaa_00_aaa_hot_control.go", 1)]:
        raise ValueError(f"{name}: expected one production call site, got {sites}")


def edit(name, old, new):
    source = (root / name).resolve()
    text = source.read_text()
    if text.count(old) != 1:
        raise ValueError(f"{name}: expected source shape changed")
    target = out / name
    target.write_text(text.replace(old, new, 1))
    replacements[str(source)] = str(target)


old = '''				if f.loopMemory {
					f.emitMaxSumLoop(r)
					f.emitByteReduceLoop(r)
					f.emitDotLoop(r)
					if !recipeFacts.complete || recipeFacts.loads >= 6 && recipeFacts.stores >= 2 {
						f.emitMinPlusLoop(r)
					}
					f.emitFloatMapLoop(r)
					f.emitIntegerLoadMap(r)
					f.emitIntegerWordMap(r)
					if !recipeFacts.complete || recipeFacts.signedShift {
						f.emitAbsReduceLoop(r)
					}
				}
'''
new = '''				if f.loopMemory {
					vectorRecipes := f.opt(optDotLoopVector) && !f.loopInterruptible() && !f.moduleEH &&
						f.localBase == 0 && len(f.customInstructions) == 0 && !f.memoryAddr64(0) && !f.threadedMemory0
					if vectorRecipes {
						f.emitMaxSumLoop(r)
					}
					f.emitByteReduceLoop(r)
					if vectorRecipes {
						f.emitDotLoop(r)
						if !recipeFacts.complete || recipeFacts.loads >= 6 && recipeFacts.stores >= 2 {
							f.emitMinPlusLoop(r)
						}
						f.emitFloatMapLoop(r)
						f.emitIntegerLoadMap(r)
						f.emitIntegerWordMap(r)
						if !recipeFacts.complete || recipeFacts.signedShift {
							f.emitAbsReduceLoop(r)
						}
					}
				}
'''
edit("aaa_00_aaa_hot_control.go", old, new)
common = "f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || "
for name in ("aaa_00_aaa_hot_max_sum_loop_emit.go", "aaa_00_aaa_hot_minplus_loop.go",
             "aaa_00_aaa_hot_float_map_loop.go", "aaa_00_aaa_hot_integer_load_map.go",
             "aaa_00_aaa_hot_integer_word_map.go", "aaa_00_aaa_hot_abs_reduce_loop.go"):
    source = (root / name).resolve()
    text = source.read_text()
    if text.count("!f.opt(optDotLoopVector) || ") != 1 or text.count(common) != 1 or text.count("f.memoryAddr64(0) || f.threadedMemory0") != 1:
        raise ValueError(f"{name}: recipe guard changed")
    text = text.replace("!f.opt(optDotLoopVector) || ", "", 1)
    text = text.replace(common, "", 1)
    text = text.replace("f.memoryAddr64(0) || f.threadedMemory0", "false", 1)
    target = out / name
    target.write_text(text)
    replacements[str(source)] = str(target)
name = "aaa_00_aaa_hot_dot_loop.go"
source = (root / name).resolve()
text = source.read_text()
old = '''!f.opt(optDotLoopVector) || f.dotLoop != nil || f.usesCalls || f.loopInterruptible() || f.moduleEH ||
		f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 ||
		f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0'''
new = '''f.dotLoop != nil || f.usesCalls || len(f.intervalLast) != 0 || f.depth() != 0'''
if text.count(old) != 1:
    raise ValueError(f"{name}: recipe guard changed")
target = out / name
target.write_text(text.replace(old, new, 1))
replacements[str(source)] = str(target)
(out / "overlay.json").write_text(json.dumps({"Replace": replacements}) + "\n")
