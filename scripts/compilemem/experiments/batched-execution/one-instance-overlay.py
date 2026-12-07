#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate a temporary wasmbench overlay for one-instance first-call runs."""
import argparse
import json
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("adapter", type=pathlib.Path, help="wasmbench adapters/wago directory")
parser.add_argument("out", type=pathlib.Path, help="new or empty overlay directory")
args = parser.parse_args()
source = (args.adapter / "main.go").resolve()
args.out.mkdir(parents=True, exist_ok=True)
text = source.read_text()
old = '''\tif r.Scenario != "compile" {
\t\tif e := a.setup(); e != nil {
\t\t\treturn nil, e
\t\t}
\t}
'''
new = '''\tif r.Scenario == "first-call" {
\t\tif e := a.compilePrepared(); e != nil {
\t\t\treturn nil, e
\t\t}
\t} else if r.Scenario != "compile" {
\t\tif e := a.setup(); e != nil {
\t\t\treturn nil, e
\t\t}
\t}
'''
if text.count(old) != 1:
    raise ValueError("adapter setup does not match the expected version")
replacement = (args.out / "main.go").resolve()
replacement.write_text(text.replace(old, new, 1))
(args.out / "overlay.json").write_text(json.dumps({"Replace": {str(source): str(replacement)}}) + "\n")
