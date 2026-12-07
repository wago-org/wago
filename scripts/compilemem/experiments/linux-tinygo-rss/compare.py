#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Compare TinyGo public compiles with a small Linux wait4 launcher."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


p = argparse.ArgumentParser(description=__doc__)
p.add_argument('--baseline', required=True, type=Path)
p.add_argument('--candidate', required=True, type=Path)
p.add_argument('--baseline-revision', required=True)
p.add_argument('--candidate-revision', required=True)
p.add_argument('--launcher', required=True, type=Path)
p.add_argument('--manifest', required=True, type=Path)
p.add_argument('--root', type=Path, default=Path.cwd())
p.add_argument('--output', required=True, type=Path)
p.add_argument('--pairs', type=int, default=15)
p.add_argument('--reverse-order', action='store_true', help='reverse the initial variant order for a repeat')
p.add_argument('--baseline-godebug', help='override GODEBUG for baseline launches')
p.add_argument('--candidate-godebug', help='override GODEBUG for candidate launches')
a = p.parse_args()
if a.pairs < 1:
    p.error('pairs must be positive')
workloads = json.loads(a.manifest.read_text())
binaries = {'baseline': a.baseline.resolve(), 'candidate': a.candidate.resolve()}
binary_hashes = {key: sha(path) for key, path in binaries.items()}
revisions = {'baseline': a.baseline_revision, 'candidate': a.candidate_revision}
manifest_hash = sha(a.manifest)
launcher = a.launcher.resolve()
env = dict(os.environ, GOMAXPROCS='1')
env.pop('WAGO_RSS_PARENT_MIB', None)
with a.output.open('x') as output:
    for index, work in enumerate(workloads):
        path = (a.root / work['artifact']).resolve()
        if sha(path) != work['sha256']:
            raise ValueError('artifact hash mismatch: ' + work['id'])
        for pair in range(a.pairs):
            order = ('baseline', 'candidate') if ((index + pair) % 2 == 0) != a.reverse_order else ('candidate', 'baseline')
            for variant in order:
                variant_env = env.copy()
                godebug = a.baseline_godebug if variant == 'baseline' else a.candidate_godebug
                if godebug is not None:
                    variant_env['GODEBUG'] = godebug
                result = subprocess.run([str(launcher), str(binaries[variant]), str(path)],
                                        env=variant_env, capture_output=True, text=True, check=True, timeout=120)
                fields = result.stdout.split()
                if len(fields) != 6:
                    raise ValueError((work['id'], variant, result.stdout, result.stderr))
                ns, rss, before, after, size, wait_peak = map(int, fields)
                if min(ns, rss, before, after, wait_peak) <= 0:
                    raise ValueError('invalid measurement: ' + work['id'])
                row = {'id': work['id'], 'sha256': work['sha256'], 'pair': pair,
                       'variant': variant, 'revision': revisions[variant],
                       'godebug': variant_env.get('GODEBUG', ''),
                       'binary_sha256': binary_hashes[variant], 'manifest_sha256': manifest_hash,
                       'compile_ns': ns, 'native_bytes': size,
                       'peak_rss_bytes': max(before, after, wait_peak) * 1024,
                       'preclose_vm_hwm_bytes': before * 1024,
                       'postclose_vm_hwm_bytes': after * 1024,
                       'launcher_wait4_peak_bytes': wait_peak * 1024}
                output.write(json.dumps(row) + '\n')
                output.flush()
