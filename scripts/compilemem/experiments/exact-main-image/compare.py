#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Compare native code image hashes from identical callers built at two revisions."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess


def sha256(path):
    h = hashlib.sha256()
    with path.open('rb') as f:
        for data in iter(lambda: f.read(1 << 20), b''):
            h.update(data)
    return h.hexdigest()


p = argparse.ArgumentParser(description=__doc__)
p.add_argument('--manifest', action='append', required=True, type=Path)
p.add_argument('--baseline-default', required=True, type=Path)
p.add_argument('--baseline-explicit', required=True, type=Path)
p.add_argument('--candidate-default', required=True, type=Path)
p.add_argument('--candidate-explicit', required=True, type=Path)
p.add_argument('--output', required=True, type=Path)
a = p.parse_args()
binaries = {'baseline': {'default': a.baseline_default, 'explicit': a.baseline_explicit},
            'candidate': {'default': a.candidate_default, 'explicit': a.candidate_explicit}}
results = []
for manifest in a.manifest:
    for row in json.loads(manifest.read_text()):
        artifact = Path(row['artifact'])
        if not artifact.is_absolute():
            artifact = manifest.parent / artifact
        if sha256(artifact) != row['sha256']:
            raise ValueError(f"artifact hash mismatch: {row['id']}")
        for mode in ('default', 'explicit'):
            values = {}
            for variant in ('baseline', 'candidate'):
                result = subprocess.run([str(binaries[variant][mode]), str(artifact)],
                                        check=True, capture_output=True, text=True, timeout=120)
                digest, size = result.stdout.split()
                values[variant] = {'sha256': digest, 'size': int(size)}
            results.append({'id': row['id'], 'artifact_sha256': row['sha256'],
                            'bounds': mode, **values,
                            'equal': values['baseline'] == values['candidate']})
receipt = {'manifests': {str(m): sha256(m) for m in a.manifest},
           'binaries': {variant: {mode: sha256(path) for mode, path in modes.items()}
                        for variant, modes in binaries.items()}, 'results': results}
with a.output.open('x') as f:
    json.dump(receipt, f, indent=2)
    f.write('\n')
failures = sum(not row['equal'] for row in results)
print(f'{len(results)} comparisons; {failures} mismatches')
if failures:
    raise SystemExit(1)
