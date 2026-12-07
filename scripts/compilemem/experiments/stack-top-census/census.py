#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect stack back reuse counters from one serial compile per input."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

manifest, probe, output = map(Path, sys.argv[1:])
rows = []
for work in json.loads(manifest.read_text()):
    path = Path(work['artifact'])
    if not path.is_absolute():
        path = manifest.parent / path
    if hashlib.sha256(path.read_bytes()).hexdigest() != work['sha256']:
        raise ValueError(f"artifact hash mismatch: {work['id']}")
    p = subprocess.run([str(probe), str(path)], capture_output=True, text=True,
                       check=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    matches = [line.split() for line in p.stderr.splitlines() if line.startswith('WAGO_STACK_BACK ')]
    if len(matches) != 1 or len(matches[0]) != 4:
        raise ValueError(f"{work['id']}: invalid trace {matches}")
    total, nonempty, same = map(int, matches[0][1:])
    if not 0 <= same <= nonempty <= total:
        raise ValueError(f"{work['id']}: invalid counts")
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'total': total,
                 'nonempty': nonempty, 'same': same})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(), 'results': rows}, f, indent=2)
    f.write('\n')
print(len(rows), 'workloads;', sum(r['total'] for r in rows), 'back calls;',
      sum(r['nonempty'] for r in rows), 'nonempty;', sum(r['same'] for r in rows), 'same as previous nonempty')
