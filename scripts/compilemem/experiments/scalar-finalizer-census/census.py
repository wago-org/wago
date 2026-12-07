#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count finalizer byte changes for straight-line scalar functions."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

manifest, probe, output = map(Path, sys.argv[1:])
rows = []
for work in json.loads(manifest.read_text()):
    p = Path(work['artifact'])
    if not p.is_absolute():
        p = manifest.parent / p
    if hashlib.sha256(p.read_bytes()).hexdigest() != work['sha256']:
        raise ValueError(f"artifact hash mismatch: {work['id']}")
    run = subprocess.run([str(probe), str(p)], check=True, capture_output=True,
                         text=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    events = []
    for line in run.stderr.splitlines():
        parts = line.split()
        if parts and parts[0] == 'WAGO_SCALAR_FINALIZER':
            if len(parts) != 9:
                raise ValueError(line)
            events.append({'func': int(parts[1]), 'nodes': int(parts[2]),
                           'params': int(parts[3]), 'locals': int(parts[4]),
                           'adapter': parts[5] == 'true', 'frame_elided': parts[6] == 'true',
                           'bytes': int(parts[7]), 'changed': parts[8] == 'true'})
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'events': events})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(), 'results': rows}, f, indent=2)
    f.write('\n')
events = [e for row in rows for e in row['events']]
print(len(rows), 'workloads;', len(events), 'straight-line scalar functions;',
      sum(e['changed'] for e in events), 'changed by peepholes;',
      sum(bool(row['events']) for row in rows), 'workloads with scalar functions')
