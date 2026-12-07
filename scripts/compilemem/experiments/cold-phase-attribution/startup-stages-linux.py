#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Capture Linux fresh-process peak RSS at public compile boundaries."""

import argparse
import hashlib
import json
import os
import subprocess
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--launcher", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--pairs", type=int, default=9)
    args = parser.parse_args()
    if args.pairs < 1:
        parser.error("pairs must be positive")
    rows = json.loads(args.manifest.read_text())
    phases = ("init", "input", "config", "compile")
    image = args.binary.resolve()
    image_hash = hashlib.sha256(image.read_bytes()).hexdigest()
    env = dict(os.environ, GOMAXPROCS="1")
    env.pop("WAGO_RSS_PARENT_MIB", None)
    with args.output.open("x") as out:
        for i, row in enumerate(rows):
            artifact = Path(row["artifact"]).resolve()
            if hashlib.sha256(artifact.read_bytes()).hexdigest() != row["sha256"]:
                raise ValueError("artifact hash mismatch: " + row["id"])
            for pair in range(args.pairs):
                shift = (i + pair) % len(phases)
                for phase in phases[shift:] + phases[:shift]:
                    result = subprocess.run(
                        [str(args.launcher), str(image), str(artifact)],
                        env=dict(env, WAGO_STARTUP_PHASE=phase),
                        capture_output=True, text=True, check=True, timeout=60,
                    )
                    values = result.stdout.split()
                    if len(values) != 3:
                        raise ValueError("unexpected launcher output: " + result.stdout)
                    out.write(json.dumps({
                        "id": row["id"], "sha256": row["sha256"],
                        "binary_sha256": image_hash, "phase": phase,
                        "pair": pair, "rss": int(values[2]) * 1024,
                        "native_bytes": int(values[1]),
                    }) + "\n")
                    out.flush()


if __name__ == "__main__":
    main()
