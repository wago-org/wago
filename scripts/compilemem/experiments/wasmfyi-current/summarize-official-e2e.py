#!/usr/bin/env python3
"""Verify complete paired wasm.fyi adapter receipts and summarize phases."""
import argparse
import hashlib
import json
import math
import pathlib
import statistics

parser = argparse.ArgumentParser()
parser.add_argument("capture", type=pathlib.Path)
args = parser.parse_args()
lines = args.capture.read_text().splitlines()
meta = json.loads(lines[0])["metadata"]
raw = pathlib.Path(__file__).with_name("source-manifest.json").read_bytes()
if hashlib.sha256(raw).hexdigest() != meta["source_manifest_sha256"]:
    raise ValueError("capture references another corpus snapshot")
manifest = json.loads(raw)
expected = {v["id"]: v for v in manifest["workloads"]}
if len(expected) != manifest["count"]:
    raise ValueError("duplicate or missing corpus contracts")
records = {}
for line in lines[1:]:
    r = json.loads(line)
    key = (r["id"], r["pair"], r["role"])
    if key in records or r["id"] not in expected or r["pair"] not in range(meta["pairs"]) or r["role"] not in ("baseline", "candidate"):
        raise ValueError(f"unexpected or duplicate receipt: {key}")
    w = expected[r["id"]]
    if r["sha256"] != w["sha256"] or r["expected"] != w["expected"] or [str(v) for v in r["results"]] != w["expected"]:
        raise ValueError(f"oracle mismatch: {key}")
    if r["e2e_ns"] <= 0 or any(r[k] < 0 for k in ("compile_ns", "instantiate_ns", "first_call_ns")):
        raise ValueError(f"invalid duration: {key}")
    records[key] = r
if len(records) != len(expected) * meta["pairs"] * 2:
    raise ValueError(f"incomplete receipts: {len(records)}")
rows = []
for ident in expected:
    times = {role: [records[(ident, pair, role)]["e2e_ns"] for pair in range(meta["pairs"])]
             for role in ("baseline", "candidate")}
    ratios = [math.log(times["candidate"][i] / times["baseline"][i]) for i in range(meta["pairs"])]
    rows.append({"id": ident, "ratio": math.exp(statistics.median(ratios)),
                 "baseline_median_ns": statistics.median(times["baseline"]),
                 "candidate_median_ns": statistics.median(times["candidate"])})
ratios = [r["ratio"] for r in rows]
print(json.dumps({"workloads": len(rows), "pairs": meta["pairs"], "all_verified": True,
                  "geometric_mean_ratio": math.exp(statistics.mean(map(math.log, ratios))),
                  "arithmetic_mean_ratio": statistics.mean(ratios),
                  "baseline_mean_median_ns": statistics.mean(r["baseline_median_ns"] for r in rows),
                  "candidate_mean_median_ns": statistics.mean(r["candidate_median_ns"] for r in rows),
                  "rows": rows}, indent=2))
