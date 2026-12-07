#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect native loop-constant census rows from a one-worker probe."""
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
    events = []
    for line in result.stderr.splitlines():
        parts = line.split()
        if len(parts) == 4 and parts[0] == 'WAGO_NATIVE_CONST':
            events.append({'bytes': int(parts[1]), 'movks': int(parts[2]), 'candidate': parts[3] == 'true'})
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'events': events})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(),
               'results': rows}, f, indent=2)
    f.write('\n')
events = [event for row in rows for event in row['events']]
print(len(rows), 'workloads;', len(events), 'eligible attempts;',
      sum(e['movks'] == 0 for e in events), 'without MOVK;',
      sum(e['candidate'] for e in events), 'candidates')
