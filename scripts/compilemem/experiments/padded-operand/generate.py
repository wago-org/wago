#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate an experimental 32-byte operand-node overlay."""
import json
from pathlib import Path

stack = Path("src/core/compiler/backend/railshot/arm64/stack.go").resolve()
facts = Path("src/core/compiler/backend/railshot/arm64/facts_arm64_test.go").resolve()
stack_test = Path("src/core/compiler/backend/railshot/arm64/stack_arm64_test.go").resolve()
source = stack.read_text()
test = facts.read_text()
cache_test = stack_test.read_text()
anchor = "\tprev, next nodeID\n"
size = "unsafe.Sizeof(elem{}), uintptr(24)"
cache_size = "unsafe.Sizeof(initialStackChunk{}); got != 6<<10"
if source.count(anchor) != 1 or test.count(size) != 1 or cache_test.count(cache_size) != 1:
    raise ValueError("operand layout changed; rederive this experiment")
out_source = Path("/tmp/wago-padded-operand-stack.go")
out_test = Path("/tmp/wago-padded-operand-facts-test.go")
out_cache_test = Path("/tmp/wago-padded-operand-stack-test.go")
out_source.write_text(source.replace(anchor, anchor + "\t_ uint64 // experimental padding\n", 1))
out_test.write_text(test.replace(size, "unsafe.Sizeof(elem{}), uintptr(32)", 1))
out_cache_test.write_text(cache_test.replace(cache_size, "unsafe.Sizeof(initialStackChunk{}); got != 8<<10", 1))
base = {str(stack): str(out_source)}
Path("/tmp/wago-padded-operand-overlay.json").write_text(json.dumps({"Replace": base}))
base[str(facts)] = str(out_test)
base[str(stack_test)] = str(out_cache_test)
Path("/tmp/wago-padded-operand-tests-overlay.json").write_text(json.dumps({"Replace": base}))
