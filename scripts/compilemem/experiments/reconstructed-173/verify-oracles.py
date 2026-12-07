#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Verify complete paired adapter receipts without dividing by elapsed time."""
import argparse
import json
from pathlib import Path

HERE = Path(__file__).resolve().parent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('capture', type=Path, help='directory containing runner metadata and trial receipts')
    args = parser.parse_args()
    manifest = json.loads((HERE / 'manifest.json').read_text())['workloads']
    expected = {row['id']: row['artifact_sha256'] for row in manifest}
    metadata = json.loads((args.capture / 'metadata.json').read_text())
    actual = {row['id']: row['sha256'] for row in metadata['workloads']}
    if len(expected) != len(manifest) or actual != expected or len(actual) != len(metadata['workloads']):
        raise SystemExit('capture workload IDs or artifact hashes differ from the recorded cohort')
    launches, sample_count = metadata['launches'], metadata['samples']
    found = set()
    zero_durations = 0
    for path in args.capture.glob('trial-*.json'):
        trial = json.loads(path.read_text())
        key = (trial['workload'], trial['launch'], trial['role'])
        if key in found or key[0] not in expected or key[1] not in range(launches) or key[2] not in ('baseline', 'candidate'):
            raise SystemExit(f'unexpected or duplicate receipt: {path}')
        found.add(key)
        responses = trial['responses']
        if len(responses) != 3 or any(response.get('status') != 'ok' for response in responses):
            raise SystemExit(f'failed adapter response: {path}')
        samples = responses[1].get('samples', [])
        measured = [sample for sample in samples if not sample.get('warmup')]
        if len(measured) != sample_count or any(not sample.get('verified') for sample in samples):
            raise SystemExit(f'missing or unverified samples: {path}')
        zero_durations += sum(sample.get('elapsed_ns') == 0 for sample in measured)
    expected_count = len(expected) * launches * 2
    if len(found) != expected_count:
        raise SystemExit(f'incomplete receipts: found {len(found)}, expected {expected_count}')
    print(f'verified {len(expected)} contracts, {launches} paired launches, '
          f'{sample_count} measured samples per launch; {zero_durations} zero-duration samples')


if __name__ == '__main__':
    main()
