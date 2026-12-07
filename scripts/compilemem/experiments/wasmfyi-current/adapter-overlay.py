#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Build a wasmbench source overlay for this corpus's first-call comparison."""
import argparse
import json
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("adapter", type=pathlib.Path, help="wasmbench adapters/wago directory")
parser.add_argument("out", type=pathlib.Path)
args = parser.parse_args()
source = (args.adapter / "main.go").resolve()
text = source.read_text()
old_setup = '''\tif r.Scenario != "compile" {
\t\tif e := a.setup(); e != nil {
\t\t\treturn nil, e
\t\t}
\t}
'''
new_setup = '''\tif r.Scenario == "first-call" {
\t\tif e := a.compilePrepared(); e != nil {
\t\t\treturn nil, e
\t\t}
\t} else if r.Scenario != "compile" {
\t\tif e := a.setup(); e != nil {
\t\t\treturn nil, e
\t\t}
\t}
'''
old_import = '\timports.HostFunc("wasmbench", "identity", func(v int32) int32 { return v })\n'
new_import = old_import + '\timports.HostFunc("env", "host_add", func(a, b int32) int32 { return a + b })\n'
if text.count(old_setup) != 1 or text.count(old_import) != 1:
    raise ValueError("adapter does not match expected source version")
args.out.mkdir(parents=True, exist_ok=True)
replacement = (args.out / "main.go").resolve()
replacement.write_text(text.replace(old_setup, new_setup, 1).replace(old_import, new_import, 1))
(args.out / "overlay.json").write_text(json.dumps({"Replace": {str(source): str(replacement)}}) + "\n")
