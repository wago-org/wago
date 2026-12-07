#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect scalar admission's first unsupported opcode for serial compiles."""
import collections
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

manifest, probe, output = map(Path, sys.argv[1:])
rows = []
total = collections.Counter()
hints = collections.Counter()
for work in json.loads(manifest.read_text()):
    path = Path(work['artifact'])
    if not path.is_absolute():
        path = manifest.parent / path
    if hashlib.sha256(path.read_bytes()).hexdigest() != work['sha256']:
        raise ValueError('artifact hash mismatch: ' + work['id'])
    result = subprocess.run([str(probe), str(path)], capture_output=True, text=True,
                            check=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    counts = {}
    hint_counts = {}
    for line in result.stderr.splitlines():
        parts = line.split()
        if len(parts) == 3 and parts[0] == 'WAGO_SCALAR_REJECT':
            op, n = map(int, parts[1:])
            if op in counts:
                raise ValueError('multiple reports for ' + work['id'])
            counts[op] = n
            total[op] += n
        elif len(parts) == 3 and parts[0] == 'WAGO_SCALAR_HINT':
            mask, n = map(int, parts[1:])
            if mask in hint_counts:
                raise ValueError('multiple hint reports for ' + work['id'])
            hint_counts[mask] = n
            hints[mask] += n
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'counts': counts, 'hints': hint_counts})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(),
               'results': rows}, f, indent=2)
    f.write('\n')
print('workloads:', len(rows), 'rejections:', sum(total.values()))
print('most common:', [(hex(op), count) for op, count in total.most_common(20)])
print('hint masks:', hints.most_common())
