#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Summarize a complete paired capture produced by compare-darwin.py."""

import argparse
import hashlib
import json
import math
import statistics
from collections import defaultdict
from pathlib import Path


def summarize(path, manifest_path, expected_pairs):
    if expected_pairs < 1:
        raise ValueError("expected pair count must be positive")
    records = defaultdict(lambda: defaultdict(dict))
    provenance = {}
    manifest = None
    has_process_wall = None
    with path.open() as source:
        for line_number, line in enumerate(source, 1):
            row = json.loads(line)
            variant = row["variant"]
            if variant not in ("baseline", "candidate"):
                raise ValueError(f"line {line_number}: unknown variant {variant!r}")
            identity = (row["revision"], row["binary_sha256"])
            if variant in provenance and provenance[variant] != identity:
                raise ValueError(f"line {line_number}: inconsistent {variant} binary")
            provenance[variant] = identity
            if manifest is not None and manifest != row["manifest_sha256"]:
                raise ValueError(f"line {line_number}: inconsistent manifest")
            manifest = row["manifest_sha256"]
            key = (row["id"], row["sha256"])
            pair = row["pair"]
            if pair in records[key][variant]:
                raise ValueError(f"line {line_number}: duplicate {variant} pair {pair}")
            if row["compile_ns"] <= 0 or row["peak_rss_bytes"] <= 0:
                raise ValueError(f"line {line_number}: nonpositive measurement")
            row_has_wall = "process_wall_ns" in row
            if has_process_wall is None:
                has_process_wall = row_has_wall
            elif has_process_wall != row_has_wall:
                raise ValueError(f"line {line_number}: inconsistent process wall measurements")
            if row_has_wall and row["process_wall_ns"] <= 0:
                raise ValueError(f"line {line_number}: nonpositive process wall measurement")
            records[key][variant][pair] = row
    if not records or set(provenance) != {"baseline", "candidate"}:
        raise ValueError("capture must contain both variants")
    if len({key[0] for key in records}) != len(records):
        raise ValueError("one workload id has multiple input hashes")
    manifest_bytes = manifest_path.read_bytes()
    if hashlib.sha256(manifest_bytes).hexdigest() != manifest:
        raise ValueError("manifest hash does not match capture")
    expected = json.loads(manifest_bytes)
    if isinstance(expected, dict):
        expected = expected["corpus"]
    expected_keys = {(row["id"], row["sha256"]) for row in expected}
    if len(expected_keys) != len(expected) or set(records) != expected_keys:
        raise ValueError("capture does not contain the exact manifest cohort")

    workloads = []
    pair_ids = set(range(expected_pairs))
    for (name, digest), variants in sorted(records.items()):
        if set(variants) != {"baseline", "candidate"}:
            raise ValueError(f"{name}: missing variant")
        baseline, candidate = variants["baseline"], variants["candidate"]
        if not baseline or set(baseline) != set(candidate):
            raise ValueError(f"{name}: unmatched pairs")
        if set(baseline) != pair_ids:
            raise ValueError(f"{name}: incomplete or unexpected pair IDs")
        for variant in ("baseline", "candidate"):
            if len({row["native_bytes"] for row in variants[variant].values()}) != 1:
                raise ValueError(f"{name}: inconsistent {variant} native size")
        measurements = {}
        metrics = ["compile_ns", "peak_rss_bytes", "native_bytes"]
        if has_process_wall:
            metrics.append("process_wall_ns")
        for metric in metrics:
            measurements[metric] = {
                variant: statistics.median(row[metric] for row in variants[variant].values())
                for variant in ("baseline", "candidate")
            }
        measurements["id"] = name
        measurements["sha256"] = digest
        workloads.append(measurements)

    result = {"manifest_sha256": manifest, "provenance": provenance,
              "workloads": len(workloads), "pairs_per_workload": len(pair_ids)}
    aggregate_metrics = ["compile_ns", "peak_rss_bytes"]
    if has_process_wall:
        aggregate_metrics.append("process_wall_ns")
    for metric in aggregate_metrics:
        baseline = [w[metric]["baseline"] for w in workloads]
        candidate = [w[metric]["candidate"] for w in workloads]
        ratios = [c / b for b, c in zip(baseline, candidate)]
        result[metric] = {
            "baseline_mean": statistics.mean(baseline),
            "candidate_mean": statistics.mean(candidate),
            "baseline_median": statistics.median(baseline),
            "candidate_median": statistics.median(candidate),
            "geometric_mean_ratio": math.exp(statistics.mean(map(math.log, ratios))),
            "arithmetic_mean_ratio": statistics.mean(ratios),
            "slowest_ratios": sorted(
                ({"id": w["id"], "ratio": ratio} for w, ratio in zip(workloads, ratios)),
                key=lambda item: item["ratio"], reverse=True,
            )[:10],
        }
    result["native_size_mismatches"] = [
        {"id": w["id"], **w["native_bytes"]}
        for w in workloads if w["native_bytes"]["baseline"] != w["native_bytes"]["candidate"]
    ]
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("capture", type=Path)
    parser.add_argument("--manifest", required=True, type=Path)
    parser.add_argument("--pairs", required=True, type=int, help="expected number of pairs per workload")
    args = parser.parse_args()
    print(json.dumps(summarize(args.capture, args.manifest, args.pairs), indent=2))
