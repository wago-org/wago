#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Stage an exact wasm.fyi manifest for the Wago compile/adapter probes."""
import argparse
import hashlib
import json
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("corpus", type=pathlib.Path)
parser.add_argument("out", type=pathlib.Path)
args = parser.parse_args()
source = args.corpus.resolve()
out = args.out.resolve()
raw = (source / "manifest.json").read_bytes()
recorded = pathlib.Path(__file__).with_name("source-manifest.json").read_bytes()
if hashlib.sha256(raw).digest() != hashlib.sha256(recorded).digest():
    raise ValueError("source manifest differs from the recorded snapshot")
manifest = json.loads(raw)
if manifest.get("schema") != 2 or len(manifest["workloads"]) != manifest["count"]:
    raise ValueError("unsupported or incomplete corpus manifest")
out.mkdir(parents=True, exist_ok=False)
(out / "artifacts").mkdir()
(out / "source-manifest.json").write_bytes(raw)
records, workloads = [], []
seen = set()
for entry in manifest["workloads"]:
    ident = entry["id"]
    if ident in seen or entry["abi"] != "core" or entry["imports"] not in ("none", "host_bench"):
        raise ValueError(f"unsupported or duplicate contract: {ident}")
    seen.add(ident)
    artifact = (source / entry["wasm"]).resolve()
    if not artifact.is_relative_to(source):
        raise ValueError(f"artifact outside corpus: {ident}")
    data = artifact.read_bytes()
    digest = hashlib.sha256(data).hexdigest()
    if digest != entry["sha256"] or len(data) != entry["bytes"]:
        raise ValueError(f"artifact hash or length mismatch: {ident}")
    target = out / "artifacts" / (digest + ".wasm")
    if not target.exists():
        target.write_bytes(data)
    records.append({"id": ident, "sha256": digest, "artifact": str(target)})
    workload = {
        "schema": 1, "id": ident, "family": entry["family"],
        "artifact": str(target), "sha256": digest, "abi": "core", "features": ["mvp"],
        "export": entry["export"], "args": [str(v) for v in entry["args"]],
        "reset": "fresh_instance_per_sample",
        "oracle": {"kind": "exact_u64", "expected": entry["expected"]},
    }
    if entry["imports"] == "host_bench":
        workload["host_profile"] = "identity-v1"
    workloads.append(workload)
(out / "manifest.json").write_text(json.dumps(records, indent=2) + "\n")
(out / "workloads.json").write_text(json.dumps(workloads, indent=2) + "\n")
(out / "source-manifest.sha256").write_text(hashlib.sha256(raw).hexdigest() + "\n")
print(f"staged {len(records)} contracts from sha256 {hashlib.sha256(raw).hexdigest()}")
