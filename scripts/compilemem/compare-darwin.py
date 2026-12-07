#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect alternating fresh-process Darwin compile time and peak RSS."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time


def digest(path):
    sha = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(128 * 1024), b""):
            sha.update(block)
    return sha.hexdigest()


parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--baseline", required=True, type=Path)
parser.add_argument("--candidate", required=True, type=Path)
parser.add_argument("--baseline-revision", required=True, help="declared full source commit for baseline")
parser.add_argument("--candidate-revision", required=True, help="declared full source commit for candidate")
parser.add_argument("--manifest", required=True, type=Path,
                    help="JSON array of id, artifact (or path), and sha256")
parser.add_argument("--root", type=Path, default=Path.cwd())
parser.add_argument("--output", required=True, type=Path)
parser.add_argument("--pairs", type=int, default=15)
args = parser.parse_args()
if sys.platform != "darwin" or args.pairs < 1:
    parser.error("Darwin and a positive pair count are required")
rows = json.loads(args.manifest.read_text())
if isinstance(rows, dict):
    rows = rows["corpus"]
for row in rows:
    row["input"] = str((args.root / row.get("artifact", row.get("path"))).resolve())
    if digest(Path(row["input"])) != row["sha256"]:
        raise SystemExit(f"input hash mismatch: {row['id']}")
images = {name: getattr(args, name).resolve() for name in ("baseline", "candidate")}
image_hashes = {name: digest(path) for name, path in images.items()}
revisions = {name: getattr(args, name + "_revision") for name in images}
manifest_hash = digest(args.manifest)
env = dict(os.environ, GOMAXPROCS="1")
with args.output.open("x") as output:
    for row in rows:
        for pair in range(args.pairs):
            order = ("baseline", "candidate") if pair % 2 == 0 else ("candidate", "baseline")
            for variant in order:
                wall_start = time.perf_counter_ns()
                result = subprocess.run(
                    ["/usr/bin/time", "-l", str(images[variant]), row["input"]],
                    env=env, check=True, capture_output=True, text=True,
                )
                process_wall_ns = time.perf_counter_ns() - wall_start
                match = re.search(r"(\d+)\s+maximum resident set size", result.stderr)
                if match is None:
                    raise SystemExit(f"missing peak RSS for {row['id']}: {result.stderr}")
                compile_ns, native_bytes = map(int, result.stdout.split())
                sample = {
                    "id": row["id"], "sha256": row["sha256"], "pair": pair,
                    "variant": variant, "revision": revisions[variant],
                    "binary_sha256": image_hashes[variant], "manifest_sha256": manifest_hash,
                    "compile_ns": compile_ns,
                    "process_wall_ns": process_wall_ns,
                    "native_bytes": native_bytes, "peak_rss_bytes": int(match.group(1)),
                }
                output.write(json.dumps(sample) + "\n")
                output.flush()
