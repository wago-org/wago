#!/usr/bin/env python3
"""Generate inverse-cold-time weights from a paired compile capture."""
import argparse
import collections
import hashlib
import json
import statistics
from pathlib import Path

p = argparse.ArgumentParser()
p.add_argument('--manifest', type=Path, required=True)
p.add_argument('--capture', type=Path, required=True)
p.add_argument('--output', type=Path, required=True)
a = p.parse_args()
rows = json.loads(a.manifest.read_text())
times = collections.defaultdict(list)
for line in a.capture.read_text().splitlines():
    sample = json.loads(line)
    if sample['variant'] == 'baseline':
        times[sample['id']].append(sample['compile_ns'])
with a.output.open('x') as out:
    for row in rows:
        artifact = Path(row['artifact']).resolve()
        if hashlib.sha256(artifact.read_bytes()).hexdigest() != row['sha256']:
            raise ValueError('artifact hash mismatch: ' + row['id'])
        if not times[row['id']]:
            raise ValueError('missing baseline samples: ' + row['id'])
        count = max(1, min(100, round(10_000_000 / statistics.median(times[row['id']]))))
        out.write(f'{count}\t{artifact}\n')
