# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest


path = Path(__file__).with_name("summarize-darwin.py")
spec = importlib.util.spec_from_file_location("summarize_darwin", path)
summary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(summary)


class ProcessWallSummaryTest(unittest.TestCase):
    def capture(self, directory, walls):
        manifest = directory / "manifest.json"
        manifest.write_text(json.dumps([{"id": "one", "sha256": "input"}]))
        digest = hashlib.sha256(manifest.read_bytes()).hexdigest()
        rows = []
        for variant, wall in zip(("baseline", "candidate"), walls):
            row = {
                "id": "one", "sha256": "input", "variant": variant, "pair": 0,
                "revision": variant, "binary_sha256": variant, "manifest_sha256": digest,
                "compile_ns": 100, "peak_rss_bytes": 200, "native_bytes": 4,
            }
            if wall is not None:
                row["process_wall_ns"] = wall
            rows.append(row)
        capture = directory / "capture.jsonl"
        capture.write_text("".join(json.dumps(row) + "\n" for row in rows))
        return capture, manifest

    def test_old_captures_still_summarize(self):
        with tempfile.TemporaryDirectory() as temp:
            capture, manifest = self.capture(Path(temp), (None, None))
            self.assertNotIn("process_wall_ns", summary.summarize(capture, manifest, 1))

    def test_wall_ratios_and_incomplete_capture(self):
        with tempfile.TemporaryDirectory() as temp:
            capture, manifest = self.capture(Path(temp), (1000, 1200))
            result = summary.summarize(capture, manifest, 1)
            self.assertAlmostEqual(result["process_wall_ns"]["geometric_mean_ratio"], 1.2)
            capture, manifest = self.capture(Path(temp), (1000, None))
            with self.assertRaisesRegex(ValueError, "inconsistent process wall"):
                summary.summarize(capture, manifest, 1)


if __name__ == "__main__":
    unittest.main()
