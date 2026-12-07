#!/usr/bin/env python3
"""Generate an experimental 32-byte operand-node overlay."""
import json
from pathlib import Path

stack = Path("src/core/compiler/backend/railshot/arm64/stack.go").resolve()
facts = Path("src/core/compiler/backend/railshot/arm64/facts_arm64_test.go").resolve()
source = stack.read_text()
test = facts.read_text()
anchor = "\tprev, next nodeID\n"
size = "unsafe.Sizeof(elem{}), uintptr(24)"
if source.count(anchor) != 1 or test.count(size) != 1:
    raise ValueError("operand layout changed; rederive this experiment")
out_source = Path("/tmp/wago-padded-operand-stack.go")
out_test = Path("/tmp/wago-padded-operand-facts-test.go")
out_source.write_text(source.replace(anchor, anchor + "\t_ uint64 // experimental padding\n", 1))
out_test.write_text(test.replace(size, "unsafe.Sizeof(elem{}), uintptr(32)", 1))
base = {str(stack): str(out_source)}
Path("/tmp/wago-padded-operand-overlay.json").write_text(json.dumps({"Replace": base}))
base[str(facts)] = str(out_test)
Path("/tmp/wago-padded-operand-tests-overlay.json").write_text(json.dumps({"Replace": base}))
