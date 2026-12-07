#!/usr/bin/env python3
"""Instrument coverage of native branches by the two backend patch wrappers."""
import json
from pathlib import Path

root = Path("src/core/compiler/backend/railshot/arm64").resolve()
out = Path("/tmp/wago-branch-target-census")
out.mkdir(exist_ok=True)
replacements = {}


def edit(name, old, new):
    source = root / name
    text = source.read_text()
    if text.count(old) != 1:
        raise ValueError(f"{name}: expected source shape changed")
    target = out / name
    target.write_text(text.replace(old, new, 1))
    replacements[str(source)] = str(target)


edit("compile.go", "type fn struct {", "type fn struct {\n\tbranchCensus map[int]int")
for name in ("patchBranch19", "patchBranch26"):
    source = root / "aaa_00_aaa_hot_branch_patch.go"
    text = Path(replacements.get(str(source), source)).read_text()
    old = f"func (f *fn) {name}(site, target int) {{\n"
    new = old + '''\tif f.branchCensus == nil {
        f.branchCensus = make(map[int]int)
    }
    f.branchCensus[site] = target
'''
    if text.count(old) != 1:
        raise ValueError(f"{name}: expected source shape changed")
    target = out / source.name
    target.write_text(text.replace(old, new, 1))
    replacements[str(source)] = str(target)

source = root / "aaa_00_aaa_hot_peephole.go"
text = source.read_text()
anchor = "func (f *fn) finalizePeepholes(entryOffsets ...int) error {\n"
if text.count(anchor) != 1:
    raise ValueError("finalizer source shape changed")
text = text.replace('import (\n', 'import (\n\t"fmt"\n\t"os"\n', 1)
probe = '''\tif !f.opaqueFragments {
        total, matched, wrong := 0, 0, 0
        var missing [5]int
        for at := 0; at+4 <= len(f.a.B); at += 4 {
            word := rdWord(f.a.B, at)
            target, ok := branchTarget(at, word)
            if !ok || target < 0 || target >= len(f.a.B) { continue }
            total++
            if recorded, ok := f.branchCensus[at]; ok {
                if target == recorded { matched++ } else { wrong++ }
            } else {
                switch {
                case word & 0xfc000000 == 0x14000000: missing[0]++
                case word & 0xfc000000 == 0x94000000: missing[1]++
                case word & 0xff000010 == 0x54000000: missing[2]++
                case word & 0x7e000000 == 0x34000000: missing[3]++
                case word & 0x7e000000 == 0x36000000: missing[4]++
                }
            }
        }
        fmt.Fprintf(os.Stderr, "WAGO_BRANCH_CENSUS %d %d %d %d %d %d %d %d %d\\n", len(f.a.B), total, matched, wrong, missing[0], missing[1], missing[2], missing[3], missing[4])
    }
'''
text = text.replace(anchor, anchor + probe, 1)
target = out / source.name
target.write_text(text)
replacements[str(source)] = str(target)
(out / "overlay.json").write_text(json.dumps({"Replace": replacements}))
