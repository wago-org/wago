#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Materialize the recorded reconstruction from explicitly supplied artifact roots."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil

HERE = Path(__file__).resolve().parent


def digest(path):
    h = hashlib.sha256()
    with path.open('rb') as stream:
        for chunk in iter(lambda: stream.read(128 * 1024), b''):
            h.update(chunk)
    return h.hexdigest()


def workload_digest(workload):
    without_path = {key: value for key, value in workload.items() if key != 'artifact'}
    data = json.dumps(without_path, sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()
    return hashlib.sha256(data).hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--artifact-dir', action='append', type=Path, required=True,
                        help='directory containing SHA256.wasm files; repeat as needed')
    parser.add_argument('--out', required=True, type=Path, help='new or empty output directory')
    args = parser.parse_args()
    output = args.out.resolve()
    if output.exists() and any(output.iterdir()):
        raise SystemExit(f'output directory is not empty: {output}')
    recorded = json.loads((HERE / 'manifest.json').read_text())['workloads']
    workloads = json.loads((HERE / 'workloads.json').read_text())
    expected = {row['id']: row for row in recorded}
    if len(expected) != len(recorded) or len(workloads) != len(expected):
        raise SystemExit('duplicate or missing workload in recorded data')
    sources = {}
    seen = set()
    for row in workloads:
        name, sha = row['id'], row['sha256']
        entry = expected.get(name)
        if name in seen or entry is None or entry['artifact_sha256'] != sha:
            raise SystemExit(f'invalid recorded workload: {name}')
        seen.add(name)
        if workload_digest(row) != entry['workload_without_artifact_sha256']:
            raise SystemExit(f'workload fingerprint mismatch: {name}')
        if sha in sources:
            continue
        candidates = (directory / (sha + '.wasm') for directory in args.artifact_dir)
        source = next((candidate for candidate in candidates if candidate.is_file() and digest(candidate) == sha), None)
        if source is None:
            raise SystemExit(f'missing hash-verified artifact for {name}: {sha}')
        sources[sha] = source
    if seen != set(expected):
        raise SystemExit('recorded IDs do not match')
    artifacts = output / 'artifacts'
    artifacts.mkdir(parents=True, exist_ok=True)
    for sha, source in sources.items():
        destination = artifacts / (sha + '.wasm')
        shutil.copyfile(source, destination)
        if digest(destination) != sha:
            raise SystemExit(f'artifact changed while copying: {source}')
    manifest = []
    for row in workloads:
        row['artifact'] = str(artifacts / (row['sha256'] + '.wasm'))
        manifest.append({'id': row['id'], 'artifact': row['artifact'], 'sha256': row['sha256']})
    (output / 'workloads.json').write_text(json.dumps(workloads, indent=2, ensure_ascii=False) + '\n')
    (output / 'manifest.json').write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + '\n')
    print(f'materialized {len(workloads)} contracts and {len(sources)} distinct artifacts in {output}')


if __name__ == '__main__':
    main()
