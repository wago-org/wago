#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Compare exact wasm.fyi contracts using its unmodified NDJSON adapter."""
import argparse
import hashlib
import json
import os
import pathlib
import select
import subprocess
import time

parser = argparse.ArgumentParser()
parser.add_argument("--corpus", type=pathlib.Path, required=True)
parser.add_argument("--baseline", type=pathlib.Path, required=True)
parser.add_argument("--candidate", type=pathlib.Path, required=True)
parser.add_argument("--output", type=pathlib.Path, required=True)
parser.add_argument("--pairs", type=int, default=12)
parser.add_argument("--samples", type=int, default=1)
args = parser.parse_args()
if args.pairs < 1 or args.samples < 1:
    parser.error("--pairs and --samples must be positive")
source = (args.corpus / "source-manifest.json").read_bytes()
recorded = pathlib.Path(__file__).with_name("source-manifest.json").read_bytes()
if source != recorded:
    raise ValueError("source manifest does not match recorded snapshot")
manifest = json.loads(source)
compile_manifest = json.loads((args.corpus / "manifest.json").read_text())
paths = {v["id"]: v for v in compile_manifest}
if len(paths) != manifest["count"]:
    raise ValueError("compile manifest count mismatch")
for w in manifest["workloads"]:
    p = paths[w["id"]]
    if p["sha256"] != w["sha256"] or hashlib.sha256(pathlib.Path(p["artifact"]).read_bytes()).hexdigest() != w["sha256"]:
        raise ValueError(f"artifact mismatch: {w['id']}")


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


binaries = {"baseline": args.baseline.resolve(), "candidate": args.candidate.resolve()}
metadata = {"source_manifest_sha256": hashlib.sha256(source).hexdigest(), "pairs": args.pairs, "samples": args.samples,
            "runner_sha256": digest(pathlib.Path(__file__).resolve()),
            "binaries": {k: {"path": str(v), "sha256": digest(v)} for k, v in binaries.items()}}


def trial(role, w):
    proc = subprocess.Popen([str(binaries[role])], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, text=True, bufsize=1,
                            env=dict(os.environ, GOMAXPROCS="1"))
    def send(request):
        proc.stdin.write(json.dumps(request) + "\n")
        proc.stdin.flush()
        if not select.select([proc.stdout], [], [], 60)[0]:
            raise TimeoutError(f"{role}: {w['id']}: {request['op']}")
        response = json.loads(proc.stdout.readline())
        if not response.get("ok"):
            raise RuntimeError((role, w["id"], request, response))
        return response
    try:
        start = time.monotonic_ns()
        compiled = send({"op": "compile", "path": paths[w["id"]]["artifact"]})
        instance = send({"op": "instantiate", "module_id": compiled["module_id"], "imports": w["imports"]})
        result = send({"op": "call", "instance_id": instance["instance_id"], "export": w["export"],
                       "args": w["args"], "samples": args.samples, "warmup": 0, "repeat": 1})
        if [str(v) for v in result["results"]] != w["expected"]:
            raise ValueError((role, w["id"], result["results"], w["expected"]))
        elapsed = time.monotonic_ns() - start
        samples = result["samples_ns"]
        if len(samples) != args.samples or any(v < 0 for v in samples) or samples[0] != result["first_ns"]:
            raise ValueError((role, w["id"], "invalid sample list", samples))
        # Match wasm.fyi's lifecycle estimate when multiple calls were sampled:
        # subtract later call durations and do not go below the timed phases.
        elapsed = max(elapsed - sum(samples[1:]),
                      compiled["time_ns"] + instance["time_ns"] + result["first_ns"])
        send({"op": "quit"})
        if proc.wait(timeout=60) != 0:
            raise RuntimeError((role, w["id"], "adapter failed on exit"))
        return {"role": role, "id": w["id"], "sha256": w["sha256"],
                "e2e_ns": elapsed, "compile_ns": compiled["time_ns"],
                "instantiate_ns": instance["time_ns"], "first_call_ns": result["first_ns"],
                "samples_ns": samples, "expected": w["expected"], "results": result["results"]}
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        proc.stdin.close()
        proc.stdout.close()


with args.output.open("x") as out:
    out.write(json.dumps({"metadata": metadata}) + "\n")
    out.flush()
    for index, workload in enumerate(manifest["workloads"]):
        for pair in range(args.pairs):
            order = ("baseline", "candidate") if (index + pair) % 2 == 0 else ("candidate", "baseline")
            for role in order:
                row = trial(role, workload)
                row["pair"] = pair
                out.write(json.dumps(row) + "\n")
                out.flush()
        print(f"{index + 1}/{len(manifest['workloads'])} {workload['id']}", flush=True)
