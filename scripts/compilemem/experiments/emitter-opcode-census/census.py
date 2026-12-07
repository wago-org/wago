#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect instrumentation receipts from one serial compile per artifact."""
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
    run = subprocess.run([str(probe), str(path)], check=True, capture_output=True,
                         text=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    counts = {}
    for line in run.stderr.splitlines():
        fields = line.split()
        if fields and fields[0] == 'WAGO_EMITTER_OP':
            if len(fields) != 3 or fields[1] in counts:
                raise ValueError(line)
            counts[fields[1]] = int(fields[2])
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'opcodes': counts})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(), 'results': rows}, f, indent=2)
    f.write('\n')
print(len(rows), 'workloads;', sum(sum(r['opcodes'].values()) for r in rows), 'ordinary driver visits')
