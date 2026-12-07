#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Capture fresh-process Darwin peak RSS at successive startup boundaries."""
import argparse
import hashlib
import json
import os
import re
import subprocess
from pathlib import Path

p = argparse.ArgumentParser()
p.add_argument('--manifest', type=Path, required=True)
p.add_argument('--binary', type=Path, required=True)
p.add_argument('--output', type=Path, required=True)
p.add_argument('--pairs', type=int, default=9)
a = p.parse_args()
if a.pairs < 1:
    p.error('pairs must be positive')
rows = json.loads(a.manifest.read_text())
phases = ('init', 'input', 'config', 'compile')
image = a.binary.resolve()
image_hash = hashlib.sha256(image.read_bytes()).hexdigest()
with a.output.open('x') as out:
    for i, row in enumerate(rows):
        artifact = Path(row['artifact']).resolve()
        if hashlib.sha256(artifact.read_bytes()).hexdigest() != row['sha256']:
            raise ValueError('artifact hash mismatch: ' + row['id'])
        for pair in range(a.pairs):
            shift = (i + pair) % len(phases)
            for phase in phases[shift:] + phases[:shift]:
                result = subprocess.run(
                    ['/usr/bin/time', '-l', str(image), str(artifact)],
                    env=dict(os.environ, GOMAXPROCS='1', WAGO_STARTUP_PHASE=phase),
                    capture_output=True, text=True, check=True, timeout=60,
                )
                match = re.search(r'(\d+)\s+maximum resident set size', result.stderr)
                if not match:
                    raise ValueError(result.stderr)
                out.write(json.dumps({'id': row['id'], 'sha256': row['sha256'],
                                      'binary_sha256': image_hash, 'phase': phase,
                                      'pair': pair, 'rss': int(match.group(1)),
                                      'output': result.stdout.strip()}) + '\n')
                out.flush()
