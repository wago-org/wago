#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Verify exact wasm.fyi contract identity and paired adapter receipts."""
import argparse
import hashlib
import json
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("corpus", type=pathlib.Path, help="materialized corpus directory")
parser.add_argument("capture", type=pathlib.Path)
args = parser.parse_args()
raw = (args.corpus / "source-manifest.json").read_bytes()
if hashlib.sha256(raw).hexdigest() != (args.corpus / "source-manifest.sha256").read_text().strip():
    raise ValueError("source manifest hash mismatch")
if raw != pathlib.Path(__file__).with_name("source-manifest.json").read_bytes():
    raise ValueError("source manifest differs from the recorded snapshot")
source = json.loads(raw)
expected = {v["id"]: v for v in source["workloads"]}
metadata = json.loads((args.capture / "metadata.json").read_text())
actual = {v["id"]: v for v in metadata["workloads"]}
if len(expected) != source["count"] or len(actual) != len(metadata["workloads"]) or set(actual) != set(expected):
    raise ValueError("contract inventory mismatch")
for ident, entry in expected.items():
    w = actual[ident]
    artifact = pathlib.Path(w["artifact"])
    if hashlib.sha256(artifact.read_bytes()).hexdigest() != entry["sha256"]:
        raise ValueError(f"artifact mismatch: {ident}")
    if (w["sha256"] != entry["sha256"] or w["abi"] != "core" or
        w["features"] != ["mvp"] or w["reset"] != "fresh_instance_per_sample" or
        w["export"] != entry["export"] or
        w["args"] != [str(v) for v in entry["args"]] or
        w["oracle"] != {"kind": "exact_u64", "expected": entry["expected"]} or
        w.get("host_profile", "") != ("identity-v1" if entry["imports"] == "host_bench" else "")):
        raise ValueError(f"contract mismatch: {ident}")
found = set()
zeros = 0
for path in args.capture.glob("trial-*.json"):
    record = json.loads(path.read_text())
    key = (record["workload"], record["launch"], record["role"])
    if key in found or key[0] not in expected or key[1] not in range(metadata["launches"]) or key[2] not in ("baseline", "candidate"):
        raise ValueError(f"unexpected or duplicate receipt: {path}")
    found.add(key)
    responses = record["responses"]
    if len(responses) != 3 or any(r.get("status") != "ok" for r in responses):
        raise ValueError(f"failed response: {path}")
    samples = responses[1]["samples"]
    measured = [s for s in samples if not s["warmup"]]
    if len(measured) != metadata["samples"] or any(not s["verified"] for s in samples):
        raise ValueError(f"missing or unverified samples: {path}")
    zeros += sum(s["elapsed_ns"] == 0 for s in measured)
if len(found) != len(expected) * metadata["launches"] * 2:
    raise ValueError(f"incomplete receipts: {len(found)}")
print(f"verified {len(expected)} exact contracts, {metadata['launches']} paired launches; {zeros} zero-duration samples")
