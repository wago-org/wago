#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect serial call relocation directions on hash-verified inputs."""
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
    events, functions = [], {}
    for line in result.stderr.splitlines():
        p = line.split()
        if len(p) == 6 and p[0] == 'WAGO_CALL_RELOC':
            events.append({'caller': int(p[1]), 'target': int(p[2]),
                           'internal': p[3] == 'true', 'gc': p[4] == 'true', 'tail': p[5] == 'true'})
        elif len(p) == 5 and p[0] == 'WAGO_CALL_FN':
            functions[int(p[1])] = {'bounded': p[2] == 'true', 'compact': p[3] == 'true', 'streaming': p[4] == 'true'}
    rows.append({'id': work['id'], 'sha256': work['sha256'], 'events': events, 'functions': functions})
with output.open('x') as f:
    json.dump({'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
               'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(),
               'results': rows}, f, indent=2)
    f.write('\n')
events = [e for r in rows for e in r['events']]
back = [e for e in events if not e['gc'] and not e['tail'] and e['target'] < e['caller']]
print(len(rows), 'workloads;', len(events), 'relocations;', len(back), 'backward non-tail calls')
print('workloads with candidates:', sum(any(not e['gc'] and not e['tail'] and e['target'] < e['caller'] for e in r['events']) for r in rows))
eligible = [(row, e) for row in rows for e in row['events']
            if not e['gc'] and not e['tail'] and e['target'] < e['caller']
            and e['caller'] in row['functions']
            and not any(row['functions'][e['caller']].values())]
print('backward calls excluding bounded, compact and streaming:', len(eligible),
      'in', len({row['id'] for row, _ in eligible}), 'workloads')
