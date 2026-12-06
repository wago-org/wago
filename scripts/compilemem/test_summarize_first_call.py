# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import importlib.util
import json
import math
import tempfile
import unittest
from pathlib import Path


spec = importlib.util.spec_from_file_location(
    "summarize_first_call", Path(__file__).with_name("summarize-first-call.py")
)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class FirstCallSummaryTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.manifest = self.root / "manifest.json"
        self.manifest.write_text(json.dumps([{"id": "test/a", "sha256": "a" * 64}]))
        metadata = {
            "scenario": "first-call", "samples": 1, "launches": 2,
            "workloads": [{"id": "test/a", "sha256": "a" * 64}],
            "binaries": {"baseline": {"sha256": "b" * 64}, "candidate": {"sha256": "c" * 64}},
        }
        (self.root / "metadata.json").write_text(json.dumps(metadata))
        for pair, (baseline, candidate) in enumerate([(10, 20), (100, 50)]):
            for role, elapsed in [("baseline", baseline), ("candidate", candidate)]:
                self.write_trial(pair, role, elapsed)

    def write_trial(self, pair, role, elapsed, verified=True):
        trial = {
            "workload": "test/a", "role": role, "launch": pair,
            "responses": [
                {"status": "ok"},
                {"status": "ok", "samples": [{"warmup": False, "verified": verified,
                                                 "elapsed_ns": elapsed, "operations": 1}]},
                {"status": "ok"},
            ],
        }
        (self.root / f"trial-{pair}-{role}.json").write_text(json.dumps(trial))

    def test_paired_log_median_avoids_arithmetic_ratio_bias(self):
        result = module.summarize(self.root, self.manifest, 2)
        self.assertAlmostEqual(result["geometric_mean_ratio"], 1.0)
        self.assertAlmostEqual(result["arithmetic_mean_ratio"], 1.0)
        self.assertTrue(math.isfinite(result["rows"][0]["ci95"][0]))

    def test_rejects_missing_and_unverified_samples(self):
        (self.root / "trial-1-candidate.json").unlink()
        with self.assertRaisesRegex(ValueError, "expected 4 paired samples"):
            module.summarize(self.root, self.manifest, 2)
        self.write_trial(1, "candidate", 50, verified=False)
        with self.assertRaisesRegex(ValueError, "unverified"):
            module.summarize(self.root, self.manifest, 2)

    def test_rejects_hidden_warmup(self):
        path = self.root / "trial-0-baseline.json"
        record = json.loads(path.read_text())
        warmup = dict(record["responses"][1]["samples"][0], warmup=True)
        record["responses"][1]["samples"].insert(0, warmup)
        path.write_text(json.dumps(record))
        with self.assertRaisesRegex(ValueError, "warmed up"):
            module.summarize(self.root, self.manifest, 2)

    def test_rejects_mismatched_cohort_and_mixed_call_modes(self):
        self.manifest.write_text(json.dumps([{"id": "test/a", "sha256": "d" * 64}]))
        with self.assertRaisesRegex(ValueError, "exact manifest"):
            module.summarize(self.root, self.manifest, 2)
        self.manifest.write_text(json.dumps([{"id": "test/a", "sha256": "a" * 64}]))
        path = self.root / "metadata.json"
        metadata = json.loads(path.read_text())
        metadata["samples"] = 9
        path.write_text(json.dumps(metadata))
        with self.assertRaisesRegex(ValueError, "one first-call"):
            module.summarize(self.root, self.manifest, 2)


if __name__ == "__main__":
    unittest.main()
