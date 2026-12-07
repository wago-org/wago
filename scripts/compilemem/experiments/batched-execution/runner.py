#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import argparse
import hashlib
import json
import math
import os
import pathlib
import random
import statistics
import subprocess
import time


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def percentile(values, q):
    values = sorted(values)
    return values[round((len(values) - 1) * q)]


parser = argparse.ArgumentParser()
parser.add_argument("--root", type=pathlib.Path, required=True)
parser.add_argument("--out", type=pathlib.Path, required=True)
parser.add_argument("--scenario", choices=("steady", "compile", "first-call"), required=True)
parser.add_argument("--launches", type=int, default=16)
parser.add_argument("--samples", type=int, default=15)
parser.add_argument("--operations", type=int, default=1)
parser.add_argument("--stateless-only", action="store_true")
parser.add_argument("--calibration-summary", type=pathlib.Path)
parser.add_argument("--target-sample-ns", type=int, default=100_000)
parser.add_argument("--baseline-env", action="append", default=[])
parser.add_argument("--candidate-env", action="append", default=[])
parser.add_argument("--workload", action="append", default=[])
parser.add_argument("--baseline-binary", type=pathlib.Path)
parser.add_argument("--candidate-binary", type=pathlib.Path)
args = parser.parse_args()
if args.operations < 1:
    parser.error("--operations must be positive")
if args.target_sample_ns < 1:
    parser.error("--target-sample-ns must be positive")


def parse_env(items):
    result = {}
    for item in items:
        key, separator, value = item.partition("=")
        if not separator or not key:
            raise ValueError("environment override must be KEY=VALUE: " + item)
        result[key] = value
    return result


role_env = {
    "baseline": parse_env(args.baseline_env),
    "candidate": parse_env(args.candidate_env),
}

root = args.root.resolve()
out = args.out.resolve()
workloads = json.loads((root / "workloads.json").read_text())
if args.stateless_only:
    workloads = [w for w in workloads if w.get("reset") == "stateless" and not w.get("vectors")]
if args.workload:
    selected = set(args.workload)
    workloads = [workload for workload in workloads if workload["id"] in selected]
    missing = selected.difference(workload["id"] for workload in workloads)
    if missing:
        raise ValueError("unknown workloads: " + ", ".join(sorted(missing)))
if args.operations > 1 and (args.scenario != "steady" or any(w.get("reset") != "stateless" or w.get("vectors") for w in workloads)):
    raise ValueError("batched execution requires stateless non-vector workloads")
calibration = {}
if args.calibration_summary:
    if args.scenario != "steady" or any(w.get("reset") != "stateless" or w.get("vectors") for w in workloads):
        raise ValueError("calibrated batching requires stateless non-vector workloads")
    calibration = {
        row["workload"]: row["baseline_mean_ns"]
        for row in json.loads(args.calibration_summary.read_text())["rows"]
    }
for workload in workloads:
    estimate = calibration.get(workload["id"])
    workload["batch_operations"] = (
        min(args.operations, max(1, math.ceil(args.target_sample_ns / estimate)))
        if estimate is not None and estimate > 0 else args.operations
    )
binaries = {
    "baseline": (args.baseline_binary or root / "adapter-baseline").resolve(),
    "candidate": (args.candidate_binary or root / "adapter-candidate").resolve(),
}
for workload in workloads:
    workload["artifact"] = str(root / "artifacts" / (workload["sha256"] + ".wasm"))


def audit(label):
    data = {"label": label, "time": time.time()}
    for name, command in (
        ("processes", ["ps", "-eo", "pid,ppid,%cpu,%mem,etime,command"]),
        ("load", ["uptime"]),
    ):
        result = subprocess.run(command, text=True, capture_output=True)
        data[name] = {
            "returncode": result.returncode,
            "stdout": result.stdout,
            "stderr": result.stderr,
        }
    (out / ("audit-" + label + ".json")).write_text(json.dumps(data, indent=2) + "\n")


def trial(role, workload, launch):
    warmup = 3 if args.scenario == "steady" else 0
    operations = workload["batch_operations"]
    requests = [
        {
            "version": 1,
            "id": 1,
            "method": "prepare",
            "prepare": {
                "artifact": workload["artifact"],
                "artifact_sha256": workload["sha256"],
                "workload": workload,
                "profile": "timing",
            },
        },
        {
            "version": 1,
            "id": 2,
            "method": "run",
            "run": {
                "scenario": args.scenario,
                "samples": args.samples,
                "operations": operations,
                "warmup": warmup,
            },
        },
        {"version": 1, "id": 3, "method": "close"},
    ]
    wall_start = time.monotonic_ns()
    result = subprocess.run(
        ["/usr/bin/time", "-l", str(binaries[role])],
        input="".join(json.dumps(request) + "\n" for request in requests),
        text=True,
        capture_output=True,
        env=dict(os.environ, GOMAXPROCS="1", **role_env[role]),
        timeout=60,
    )
    process_wall_ns = time.monotonic_ns() - wall_start
    responses = [json.loads(line) for line in result.stdout.splitlines()]
    if result.returncode or len(responses) != 3 or any(response["status"] != "ok" for response in responses):
        raise RuntimeError((role, workload["id"], launch, result.returncode, result.stderr, responses))
    samples = [sample for sample in responses[1]["samples"] if not sample["warmup"]]
    if len(samples) != args.samples or not all(sample["verified"] and sample["operations"] == operations for sample in samples):
        raise RuntimeError((role, workload["id"], launch, samples))
    values = [sample["elapsed_ns"] / sample["operations"] for sample in samples]
    record = {
        "role": role,
        "workload": workload["id"],
        "launch": launch,
        "process_wall_ns": process_wall_ns,
        "mean_ns": statistics.mean(values),
        "median_ns": statistics.median(values),
        "responses": responses,
        "max_rss_bytes": int(next(line.strip().split()[0] for line in result.stderr.splitlines() if "maximum resident set size" in line)),
        "stderr": result.stderr,
    }
    safe = workload["id"].replace("/", "_")
    (out / f"trial-{safe}-{launch:02d}-{role}.json").write_text(json.dumps(record, indent=2) + "\n")
    return record


out.mkdir(exist_ok=False)
(out / "metadata.json").write_text(
    json.dumps(
        {
            "schema": 1,
            "scenario": args.scenario,
            "launches": args.launches,
            "samples": args.samples,
            "calibration_summary": str(args.calibration_summary) if args.calibration_summary else None,
            "calibration_sha256": digest(args.calibration_summary) if args.calibration_summary else None,
            "target_sample_ns": args.target_sample_ns,
            "role_env": role_env,
            "workloads": workloads,
            "binaries": {
                role: {"path": str(path), "sha256": digest(path)}
                for role, path in binaries.items()
            },
        },
        indent=2,
    )
    + "\n"
)
audit("start")
records = []
for workload_index, workload in enumerate(workloads):
    for launch in range(args.launches):
        order = ("baseline", "candidate") if (launch + workload_index) % 2 == 0 else ("candidate", "baseline")
        for role in order:
            record = trial(role, workload, launch)
            records.append(record)
        print(f"{workload['id']} {launch + 1:02d}/{args.launches}", flush=True)
audit("end")

rows = []
rng = random.Random(16112026)
for workload in workloads:
    selected_records = [record for record in records if record["workload"] == workload["id"]]
    by_role = {
        role: [
            record["mean_ns"]
            for record in selected_records if record["role"] == role
        ]
        for role in binaries
    }
    zeros = {
        role: sum(
            sample["elapsed_ns"] == 0
            for record in selected_records if record["role"] == role
            for sample in record["responses"][1]["samples"] if not sample["warmup"]
        )
        for role in binaries
    }
    # A zero-duration sample is below the timer's resolution. Do not silently
    # exclude it or manufacture a ratio from the remaining measurements.
    if any(zeros.values()):
        rows.append({
            "workload": workload["id"],
            "baseline_mean_ns": statistics.mean(by_role["baseline"]),
            "candidate_mean_ns": statistics.mean(by_role["candidate"]),
            "candidate_over_baseline": None,
            "ci95": None,
            "candidate_wins": None,
            "paired_ratios": [],
            "zero_duration_samples": zeros,
        })
        continue
    paired = [
        by_role["candidate"][index] / by_role["baseline"][index]
        for index in range(args.launches)
    ]
    bootstrap = []
    for _ in range(10000):
        sample = [paired[rng.randrange(args.launches)] for _ in range(args.launches)]
        bootstrap.append(statistics.mean(sample))
    rows.append(
        {
            "workload": workload["id"],
            "baseline_mean_ns": statistics.mean(by_role["baseline"]),
            "candidate_mean_ns": statistics.mean(by_role["candidate"]),
            "candidate_over_baseline": statistics.mean(paired),
            "ci95": [percentile(bootstrap, 0.025), percentile(bootstrap, 0.975)],
            "candidate_wins": sum(ratio < 1 for ratio in paired),
            "paired_ratios": paired,
            "zero_duration_samples": zeros,
        }
    )
summary = {"all_verified": True, "rows": rows}
(out / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
print(json.dumps(summary, indent=2))
