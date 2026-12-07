#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Check that the experimental overlay rejects changed driver shapes."""
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parents[3]


class GenerateTest(unittest.TestCase):
    def test_rejects_changed_driver(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            target = root / "src/core/compiler/backend/railshot/arm64"
            target.mkdir(parents=True)
            original = REPO / "src/core/compiler/backend/railshot/arm64"
            for name in ("aaa_00_aaa_hot_driver.go", "stack_arm64_test.go"):
                shutil.copy(original / name, target / name)
            command = [sys.executable, str(HERE / "generate.py"), "--out", str(root / "overlay")]
            result = subprocess.run(command, cwd=root, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            driver = target / "aaa_00_aaa_hot_driver.go"
            source = driver.read_text().replace("func (f *fn) emitPlainStep(", "func (f *fn) changedEmitPlainStep(", 1)
            driver.write_text(source)
            result = subprocess.run(command, cwd=root, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("driver source no longer matches", result.stderr)


if __name__ == "__main__":
    unittest.main()
