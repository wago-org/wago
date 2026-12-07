#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Recreate the temporary validator/hint experiment without editing the checkout."""
import argparse
import json
from pathlib import Path
import shutil
import subprocess

parser = argparse.ArgumentParser()
parser.add_argument("--root", type=Path, required=True)
parser.add_argument("--out", type=Path, required=True)
args = parser.parse_args()
root = args.root.resolve()
out = args.out.resolve()
if out.exists() and any(out.iterdir()):
    raise SystemExit(f"output directory is not empty: {out}")
out.mkdir(parents=True, exist_ok=True)
patch = Path(__file__).with_name("prototype.patch").resolve()
files = []
for line in patch.read_text().splitlines():
    if not line.startswith("+++ b/"):
        continue
    relative = Path(line[6:])
    if relative.is_absolute() or ".." in relative.parts:
        raise SystemExit(f"invalid patch path: {relative}")
    files.append(relative)
    source = root / relative
    target = out / relative
    target.parent.mkdir(parents=True, exist_ok=True)
    if source.exists():
        shutil.copyfile(source, target)
subprocess.run(["patch", "-p1", "-d", str(out), "-i", str(patch)], check=True)
replacements = {str(root / p): str(out / p) for p in files}
overlay = out / "overlay.json"
overlay.write_text(json.dumps({"Replace": replacements}, indent=2) + "\n")
print(overlay)
