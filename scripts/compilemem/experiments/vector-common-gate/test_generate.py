#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Check that the temporary vector overlay fails closed on new call sites."""
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parents[3]
NAMES = (
    "aaa_00_aaa_hot_control.go", "aaa_00_aaa_hot_max_sum_loop_emit.go",
    "aaa_00_aaa_hot_dot_loop.go", "aaa_00_aaa_hot_minplus_loop.go",
    "aaa_00_aaa_hot_float_map_loop.go", "aaa_00_aaa_hot_integer_load_map.go",
    "aaa_00_aaa_hot_integer_word_map.go", "aaa_00_aaa_hot_abs_reduce_loop.go",
)


class GenerateTest(unittest.TestCase):
    def test_rejects_second_recipe_call(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            source = root / "src/core/compiler/backend/railshot/arm64"
            source.mkdir(parents=True)
            original = REPO / "src/core/compiler/backend/railshot/arm64"
            for name in NAMES:
                shutil.copy(original / name, source / name)
            command = [sys.executable, str(HERE / "generate.py"), "--out", str(root / "overlay")]
            result = subprocess.run(command, cwd=root, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            other = source / "new_call.go"
            other.write_text("package arm64\nfunc extra(f *fn) { f.emitDotLoop(nil) }\n")
            result = subprocess.run(command, cwd=root, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("expected one production call site", result.stderr)


if __name__ == "__main__":
    unittest.main()
