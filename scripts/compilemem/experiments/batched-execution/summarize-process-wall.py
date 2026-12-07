#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Summarize paired adapter process wall time, including verification overhead."""
import argparse
import json
import math
import pathlib
import statistics

parser = argparse.ArgumentParser()
parser.add_argument("capture", type=pathlib.Path)
args = parser.parse_args()
meta = json.loads((args.capture / "metadata.json").read_text())
if meta["scenario"] != "first-call" or meta["samples"] != 1:
    raise ValueError("process lifecycle summary requires one first-call sample per launch")
rows = []
for workload in meta["workloads"]:
    name = workload["id"]
    safe = name.replace("/", "_")
    paired = []
    baseline, candidate = [], []
    for launch in range(meta["launches"]):
        roles = []
        for role in ("baseline", "candidate"):
            path = args.capture / f"trial-{safe}-{launch:02d}-{role}.json"
            record = json.loads(path.read_text())
            if record["role"] != role or record["workload"] != name or record["launch"] != launch:
                raise ValueError(f"{path}: receipt identity mismatch")
            samples = record["responses"][1]["samples"]
            if len(samples) != 1 or not samples[0]["verified"] or samples[0]["operations"] != 1:
                raise ValueError(f"{path}: unverified first call")
            value = record["process_wall_ns"]
            if not isinstance(value, int) or value <= 0:
                raise ValueError(f"{path}: invalid wall time")
            roles.append(value)
        baseline.append(roles[0])
        candidate.append(roles[1])
        paired.append(math.log(roles[1] / roles[0]))
    rows.append({"workload": name, "baseline_median_ns": statistics.median(baseline),
                 "candidate_median_ns": statistics.median(candidate),
                 "ratio": math.exp(statistics.median(paired))})
ratios = [r["ratio"] for r in rows]
print(json.dumps({"workloads": len(rows), "launches": meta["launches"],
                  "geometric_mean_ratio": math.exp(statistics.mean(map(math.log, ratios))),
                  "arithmetic_mean_ratio": statistics.mean(ratios),
                  "baseline_mean_median_ns": statistics.mean(r["baseline_median_ns"] for r in rows),
                  "candidate_mean_median_ns": statistics.mean(r["candidate_median_ns"] for r in rows),
                  "rows": rows}, indent=2))
