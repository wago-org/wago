#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect one-worker flush counters for a hash-verified corpus."""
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
        raise ValueError('artifact hash mismatch: ' + work['id'])
    result = subprocess.run([str(probe), str(path)], capture_output=True, text=True,
                            check=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    records = [line.split() for line in result.stderr.splitlines() if line.startswith('WAGO_EMPTY_FLUSH ')]
    if len(records) != 1 or len(records[0]) != 3:
        raise ValueError((work['id'], records))
    empty, other = map(int, records[0][1:])
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'empty': empty, 'other': other})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(),
               'results': rows}, f, indent=2)
    f.write('\n')
print(len(rows), 'workloads;', sum(r['empty'] for r in rows), 'empty flushes;',
      sum(r['other'] for r in rows), 'nonempty flushes')
