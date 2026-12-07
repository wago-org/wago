#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate an ARM64 loop-weight lookup experiment."""
import json
from pathlib import Path

source = Path("src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_hints.go").resolve()
text = source.read_text()
old = '''func loopWeight(depth int) int64 {
	if depth > maxLoopWeightDepth {
		depth = maxLoopWeightDepth
	}
	w := int64(1)
	for i := 0; i < depth; i++ {
		w *= loopWeightFactor
	}
	return w
}'''
new = '''var loopWeights = [...]int64{1, loopWeightFactor, loopWeightFactor * loopWeightFactor,
	loopWeightFactor * loopWeightFactor * loopWeightFactor,
	loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor,
	loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor,
	loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor * loopWeightFactor}

func loopWeight(depth int) int64 {
	if depth <= 0 {
		return 1
	}
	if depth >= maxLoopWeightDepth {
		depth = maxLoopWeightDepth
	}
	return loopWeights[depth]
}'''
if text.count(old) != 1 or "maxLoopWeightDepth  = 6" not in Path("src/core/compiler/backend/railshot/arm64/hints.go").read_text():
    raise ValueError("loop weight implementation changed; rederive experiment")
target = Path("/tmp/wago-loop-weight-table-hints.go")
target.write_text(text.replace(old, new, 1))
Path("/tmp/wago-loop-weight-table-overlay.json").write_text(json.dumps({"Replace": {str(source): str(target)}}))
test_source = Path("src/core/compiler/backend/railshot/arm64/hints_arm64_test.go").resolve()
test_target = Path("/tmp/wago-loop-weight-table-hints-test.go")
test_target.write_text(test_source.read_text() + '''
func TestLoopWeightTableBoundaries(t *testing.T) {
	for _, tc := range []struct{ depth int; want int64 }{
		{-2, 1}, {-1, 1}, {0, 1}, {1, 10}, {2, 100}, {3, 1000},
		{4, 10000}, {5, 100000}, {6, 1000000}, {7, 1000000}, {20000, 1000000},
	} {
		if got := loopWeight(tc.depth); got != tc.want {
			t.Fatalf("loopWeight(%d) = %d, want %d", tc.depth, got, tc.want)
		}
	}
}
''')
Path("/tmp/wago-loop-weight-table-tests-overlay.json").write_text(json.dumps({
    "Replace": {str(source): str(target), str(test_source): str(test_target)}}))
