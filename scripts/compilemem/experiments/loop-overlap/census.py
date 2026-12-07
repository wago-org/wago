#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Measure source-byte overlap among completed loop scans in each function attempt."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess

p = argparse.ArgumentParser(description=__doc__)
p.add_argument('manifest', type=Path)
p.add_argument('probe', type=Path)
p.add_argument('output', type=Path)
a = p.parse_args()
rows = json.loads(a.manifest.read_text())
results = []
for row in rows:
    path = Path(row['artifact'])
    if not path.is_absolute():
        path = a.manifest.parent / path
    if hashlib.sha256(path.read_bytes()).hexdigest() != row['sha256']:
        raise ValueError(f"artifact hash mismatch: {row['id']}")
    result = subprocess.run([str(a.probe), str(path)], capture_output=True, text=True,
                            check=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    attempt = 0
    owner = None
    groups = {}
    scans = []
    for line in result.stderr.splitlines():
        parts = line.split()
        if not parts:
            continue
        if parts[0] == 'WAGO_LOOP_ATTEMPT':
            attempt += 1
            owner = None
        elif parts[0] == 'WAGO_LOOP_OWNER':
            owner = (attempt, *parts[1:])
        elif parts[0] == 'WAGO_LOOP_SPAN':
            if owner is None or len(parts) != 5:
                raise ValueError(f"invalid trace for {row['id']}: {line}")
            start, end = map(int, parts[1:3])
            completed, constants = parts[3:]
            if start > end or completed not in ('true', 'false') or constants not in ('true', 'false'):
                raise ValueError(f"invalid span for {row['id']}: {line}")
            scans.append({'start': start, 'end': end, 'complete': completed == 'true',
                          'constants': constants == 'true', 'owner': owner})
            if completed == 'true':
                groups.setdefault(owner, []).append((start, end))
            owner = None
    total = sum(x['end'] - x['start'] for x in scans if x['complete'])
    unique = 0
    for spans in groups.values():
        last = -1
        for start, end in sorted(spans):
            unique += max(0, end - max(start, last))
            last = max(last, end)
    results.append({'id': row['id'], 'sha256': row['sha256'], 'attempts': attempt,
                    'scans': len(scans), 'completed': sum(x['complete'] for x in scans),
                    'constant_scans': sum(x['complete'] and x['constants'] for x in scans),
                    'complete_bytes_visited': total, 'complete_unique_bytes': unique,
                    'overlap_bytes': total - unique})
receipt = {'manifest_sha256': hashlib.sha256(a.manifest.read_bytes()).hexdigest(),
           'probe_sha256': hashlib.sha256(a.probe.read_bytes()).hexdigest(), 'results': results}
with a.output.open('x') as f:
    json.dump(receipt, f, indent=2)
    f.write('\n')
print(f"{len(results)} workloads; {sum(x['scans'] for x in results)} scans; "
      f"{sum(x['overlap_bytes'] for x in results)} overlapping source-byte visits")
