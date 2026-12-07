#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Measure two proven-stateless call contracts with batched adapter calls."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import select
import statistics
import subprocess

parser = argparse.ArgumentParser()
parser.add_argument("--corpus", type=Path, required=True)
parser.add_argument("--baseline", type=Path, required=True)
parser.add_argument("--candidate", type=Path, required=True)
parser.add_argument("--output", type=Path, required=True)
parser.add_argument("--pairs", type=int, default=30)
parser.add_argument("--repeat", type=int, default=1000)
args = parser.parse_args()
if args.pairs < 1 or args.repeat < 1:
    parser.error("pairs and repeat must be positive")

# The verified artifacts are pure addition functions: they have no mutable
# state, memory or imports, so repeated calls do not change the contract.
contracts = {
    "micro/tiny-add": "b1db87bef75ea124f339b6331951ae1406581add804b44f6b6ccf696d0c3674a",
    "calls/host-to-wasm": "9b489a26d411cd0829c5607dd4946a4fa87807800dd2c3b98f82997e22aab4a5",
}
source = (args.corpus / "source-manifest.json").read_bytes()
if source != Path(__file__).with_name("source-manifest.json").read_bytes():
    raise ValueError("source manifest does not match recorded snapshot")
manifest = {w["id"]: w for w in json.loads(source)["workloads"]}
paths = {w["id"]: w for w in json.loads((args.corpus / "manifest.json").read_text())}
for name, digest in contracts.items():
    if manifest[name]["sha256"] != digest or hashlib.sha256(Path(paths[name]["artifact"]).read_bytes()).hexdigest() != digest:
        raise ValueError(f"artifact mismatch: {name}")
images = {"baseline": args.baseline.resolve(), "candidate": args.candidate.resolve()}


def trial(role, name):
    proc = subprocess.Popen([str(images[role])], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, text=True, bufsize=1,
                            env=dict(os.environ, GOMAXPROCS="1"))

    def send(request):
        proc.stdin.write(json.dumps(request) + "\n")
        proc.stdin.flush()
        if not select.select([proc.stdout], [], [], 60)[0]:
            raise TimeoutError((role, name, request["op"]))
        response = json.loads(proc.stdout.readline())
        if not response.get("ok"):
            raise RuntimeError((role, name, request, response))
        return response

    try:
        w = manifest[name]
        compiled = send({"op": "compile", "path": paths[name]["artifact"]})
        instance = send({"op": "instantiate", "module_id": compiled["module_id"], "imports": w["imports"]})
        result = send({"op": "call", "instance_id": instance["instance_id"], "export": w["export"],
                       "args": w["args"], "warmup": 3, "samples": 10, "repeat": args.repeat})
        if [str(v) for v in result["results"]] != w["expected"] or len(result["samples_ns"]) != 10:
            raise ValueError((role, name, result))
        samples = result["samples_ns"]
        if any(sample <= 0 for sample in samples):
            raise ValueError((role, name, "unresolved timer", samples))
        send({"op": "quit"})
        if proc.wait(timeout=60):
            raise RuntimeError((role, name, "adapter exit"))
        return samples
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        proc.stdin.close()
        proc.stdout.close()


with args.output.open("x") as out:
    out.write(json.dumps({"metadata": {"pairs": args.pairs, "repeat": args.repeat,
        "source_sha256": hashlib.sha256(source).hexdigest(),
        "images": {k: hashlib.sha256(v.read_bytes()).hexdigest() for k, v in images.items()}}}) + "\n")
    for index, name in enumerate(contracts):
        for pair in range(args.pairs):
            order = ("baseline", "candidate") if (index + pair) % 2 == 0 else ("candidate", "baseline")
            for role in order:
                samples = trial(role, name)
                out.write(json.dumps({"id": name, "pair": pair, "role": role, "samples_ns": samples,
                                      "median_ns_per_call": statistics.median(samples[1:]) / args.repeat}) + "\n")
                out.flush()
