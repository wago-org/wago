#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Run the shadow-comparison overlay against hash-verified inputs."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

manifest, probe, output = map(Path, sys.argv[1:])
results = []
for row in json.loads(manifest.read_text()):
    path = Path(row['artifact'])
    if not path.is_absolute():
        path = manifest.parent / path
    if hashlib.sha256(path.read_bytes()).hexdigest() != row['sha256']:
        raise ValueError(f"artifact hash mismatch: {row['id']}")
    run = subprocess.run([str(probe), str(path)], check=True, capture_output=True,
                         text=True, env=dict(os.environ, GOMAXPROCS='1'), timeout=120)
    hits = sum(line.startswith('WAGO_NESTED_HIT ') for line in run.stderr.splitlines())
    results.append({'id': row['id'], 'sha256': row['sha256'], 'hits': hits})
receipt = {'manifest_sha256': hashlib.sha256(manifest.read_bytes()).hexdigest(),
           'probe_sha256': hashlib.sha256(probe.read_bytes()).hexdigest(), 'results': results}
with output.open('x') as f:
    json.dump(receipt, f, indent=2)
    f.write('\n')
print(f"{len(results)} workloads, {sum(x['hits'] for x in results)} hits, "
      f"{sum(x['hits'] > 0 for x in results)} workloads with hits")
