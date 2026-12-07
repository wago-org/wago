#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Compare validation plus restricted hint collection in fresh processes."""
import argparse
import hashlib
import json
import math
import os
import statistics
import subprocess

parser = argparse.ArgumentParser()
parser.add_argument("--binary", required=True)
parser.add_argument("--manifest", required=True)
parser.add_argument("--output", required=True)
parser.add_argument("--pairs", type=int, default=15)
args = parser.parse_args()
if args.pairs < 1:
    parser.error("--pairs must be positive")
rows = json.load(open(args.manifest))
results = []
ratios = []
env = dict(os.environ, GOMAXPROCS="1")
for row in rows:
    path = row["artifact"]
    with open(path, "rb") as artifact:
        if hashlib.sha256(artifact.read()).hexdigest() != row["sha256"]:
            raise ValueError("artifact hash mismatch: " + row["id"])
    samples = {"baseline": [], "stream": []}
    for pair in range(args.pairs):
        order = ("baseline", "stream") if pair % 2 == 0 else ("stream", "baseline")
        for mode in order:
            run = subprocess.run([args.binary, mode, path], capture_output=True,
                                 text=True, check=True, env=env, timeout=120)
            samples[mode].append(int(run.stdout.strip()))
    ratio = statistics.median(samples["stream"]) / statistics.median(samples["baseline"])
    ratios.append(ratio)
    results.append({"id": row["id"], "sha256": row["sha256"],
                    "samples_ns": samples, "ratio": ratio})
with open(args.output, "w") as output:
    json.dump(results, output, indent=2)
print("workloads", len(results), "pairs", args.pairs,
      "geometric", math.exp(statistics.mean(map(math.log, ratios))),
      "arithmetic", statistics.mean(ratios))
