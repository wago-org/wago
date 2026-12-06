#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Summarize paired, one-call-per-process wasmbench adapter captures."""

import argparse
import json
import math
import random
import statistics
from pathlib import Path


def summarize(capture, manifest_path, expected_pairs):
    if expected_pairs < 1:
        raise ValueError("expected pair count must be positive")
    metadata = json.loads((capture / "metadata.json").read_text())
    if metadata["scenario"] != "first-call" or metadata["samples"] != 1:
        raise ValueError("capture must contain one first-call sample per process")
    if metadata["launches"] != expected_pairs:
        raise ValueError("unexpected launch count")
    expected = json.loads(manifest_path.read_text())
    if isinstance(expected, dict):
        expected = expected["corpus"]
    expected_keys = {(item["id"], item["sha256"]) for item in expected}
    captured = metadata["workloads"]
    actual_keys = {(item["id"], item["sha256"]) for item in captured}
    if len(expected_keys) != len(expected) or len(actual_keys) != len(captured):
        raise ValueError("duplicate workload or artifact identity")
    if len({key[0] for key in expected_keys}) != len(expected_keys):
        raise ValueError("duplicate workload id")
    if actual_keys != expected_keys:
        raise ValueError("capture does not contain the exact manifest cohort")
    binaries = metadata["binaries"]
    if set(binaries) != {"baseline", "candidate"}:
        raise ValueError("capture must identify both binaries")
    for role, binary in binaries.items():
        digest = binary["sha256"]
        if len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
            raise ValueError(f"{role}: invalid binary digest")

    names = {name for name, _ in expected_keys}
    records = {}
    for path in capture.glob("trial-*.json"):
        record = json.loads(path.read_text())
        name, role, pair = record["workload"], record["role"], record["launch"]
        key = (name, role, pair)
        if name not in names or role not in binaries:
            raise ValueError(f"{path}: unknown workload or role")
        if not isinstance(pair, int) or not 0 <= pair < expected_pairs or key in records:
            raise ValueError(f"{path}: invalid or duplicate pair")
        responses = record["responses"]
        if len(responses) != 3 or any(response.get("status") != "ok" for response in responses):
            raise ValueError(f"{path}: failed adapter response")
        samples = responses[1]["samples"]
        if len(samples) != 1 or samples[0].get("warmup") is not False or samples[0].get("verified") is not True:
            raise ValueError(f"{path}: missing, warmed up, or unverified sample")
        sample = samples[0]
        elapsed = sample["elapsed_ns"]
        if sample["operations"] != 1 or not isinstance(elapsed, (int, float)) or not math.isfinite(elapsed) or elapsed <= 0:
            raise ValueError(f"{path}: invalid first-call measurement")
        records[key] = elapsed

    expected_count = len(expected_keys) * expected_pairs * 2
    if len(records) != expected_count:
        raise ValueError(f"expected {expected_count} paired samples, got {len(records)}")
    rng = random.Random(7)
    rows = []
    for name, digest in sorted(expected_keys):
        try:
            baseline = [records[(name, "baseline", i)] for i in range(expected_pairs)]
            candidate = [records[(name, "candidate", i)] for i in range(expected_pairs)]
        except KeyError as error:
            raise ValueError(f"{name}: missing paired sample") from error
        ratios = [math.log(c / b) for b, c in zip(baseline, candidate)]
        bootstrap = sorted(statistics.median(rng.choices(ratios, k=expected_pairs)) for _ in range(2000))
        rows.append({
            "id": name,
            "sha256": digest,
            "baseline_median_ns": statistics.median(baseline),
            "candidate_median_ns": statistics.median(candidate),
            "ratio": math.exp(statistics.median(ratios)),
            "ci95": [math.exp(bootstrap[49]), math.exp(bootstrap[1949])],
        })
    ratios = [row["ratio"] for row in rows]
    if not ratios:
        raise ValueError("empty cohort")
    return {
        "workloads": len(rows),
        "pairs_per_workload": expected_pairs,
        "binaries": binaries,
        "arithmetic_mean_ratio": statistics.mean(ratios),
        "geometric_mean_ratio": math.exp(statistics.mean(map(math.log, ratios))),
        "rows": rows,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("capture", type=Path)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--pairs", type=int, required=True)
    args = parser.parse_args()
    print(json.dumps(summarize(args.capture, args.manifest, args.pairs), indent=2))


if __name__ == "__main__":
    main()
