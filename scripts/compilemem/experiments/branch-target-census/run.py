#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Collect branch patch-wrapper coverage; this is not a timing benchmark."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess

parser = argparse.ArgumentParser()
parser.add_argument("manifest", type=Path)
parser.add_argument("binary", type=Path)
parser.add_argument("output", type=Path)
args = parser.parse_args()
rows = json.loads(args.manifest.read_text())
with args.output.open("x") as output:
    for row in rows:
        artifact = Path(row["artifact"])
        if hashlib.sha256(artifact.read_bytes()).hexdigest() != row["sha256"]:
            raise ValueError(f"artifact hash mismatch: {row['id']}")
        result = subprocess.run([str(args.binary.resolve()), str(artifact)], capture_output=True, text=True, check=True)
        counts = []
        for line in result.stderr.splitlines():
            if line.startswith("WAGO_BRANCH_CENSUS "):
                size, branches, covered, mismatched, b, bl, cond, cb, tb, encoder, encoder_wrong, eb, ebl, ec, ecb, etb = map(int, line.split()[1:])
                if branches != covered + mismatched + b + bl + cond + cb + tb:
                    raise ValueError(f"unclassified branch in {row['id']}")
                if branches != encoder + encoder_wrong + eb + ebl + ec + ecb + etb:
                    raise ValueError(f"unclassified encoder branch in {row['id']}")
                counts.append({"bytes": size, "branches": branches, "covered": covered, "mismatched": mismatched,
                               "missing": {"b": b, "bl": bl, "conditional": cond, "compare": cb, "test": tb},
                               "encoder_covered": encoder, "encoder_mismatched": encoder_wrong,
                               "encoder_missing": {"b": eb, "bl": ebl, "conditional": ec, "compare": ecb, "test": etb}})
        output.write(json.dumps({"id": row["id"], "sha256": row["sha256"], "functions": counts}) + "\n")
