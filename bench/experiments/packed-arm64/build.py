# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Build the Linux ARM64 corpus adapter with the profile's Go linker."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from zipfile import ZipFile

profile = Path(__file__).resolve().parent

def patched_files(label, source, work, inputs):
    patchroot = work/label
    patchroot.mkdir()
    for name, digest in inputs.items():
        original = source/name
        if digest is None:
            if original.exists():
                raise ValueError(f"Expected a new source file: {name}")
            continue
        content = original.read_bytes()
        if hashlib.sha256(content).hexdigest() != digest:
            raise ValueError(f"Source mismatch: {name}")
        local = patchroot/name
        local.parent.mkdir(parents=True,exist_ok=True)
        local.write_bytes(content)
    subprocess.run(["git","apply","--whitespace=nowarn",profile/(label+".patch")],cwd=patchroot,check=True)
    overlay = work/(label+".json")
    overlay.write_text(json.dumps({"Replace":{str(source/n):str(patchroot/n) for n in inputs}}))
    return overlay

def source_fingerprint(repo):
    paths = subprocess.check_output(
        ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard",
         "--", "src", ":(top,glob)*.go", "go.mod", "go.sum"], cwd=repo
    )
    digest = hashlib.sha256()
    for name in sorted(set(paths.split(b"\0")) - {b""}):
        digest.update(name + b"\0")
        digest.update(hashlib.sha256((repo / os.fsdecode(name)).read_bytes()).digest())
    return digest.hexdigest()

def build(repo, harness, output, work, bounded_memory=False):
    inputs = json.loads((profile/"inputs.json").read_text())
    if source_fingerprint(repo) != inputs["wago_source_sha256"]:
        raise ValueError("Wago source mismatch. Refit the page plan for the changed source.")
    if harness is None:
        harness = work / "harness-source"
        with ZipFile(profile / "wasmbench-sources.zip") as archive:
            for name in inputs["harness"]:
                path = harness / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(archive.read(name))
    observed={"go.mod","go.sum"}
    for package in ("protocol","collectors"):
        observed.update(str(p.relative_to(harness)) for p in (harness/package).glob("*.go") if not p.name.endswith("_test.go"))
    if observed!=set(inputs["harness"]):
        raise ValueError("The wasmbench protocol or collector source set changed")
    for name, expected in inputs["harness"].items():
        if hashlib.sha256((harness/name).read_bytes()).hexdigest()!=expected:
            raise ValueError(f"wasmbench source mismatch: {name}")
    env = dict(os.environ, GOTOOLCHAIN="go1.27.4", GOWORK="off", CGO_ENABLED="0", GOMAXPROCS="1", GOFLAGS="")
    goroot = Path(subprocess.check_output(["go","env","GOROOT"],env=env,text=True).strip())
    go = goroot/"bin/go"
    env.update(GOTOOLCHAIN="local",GOROOT=str(goroot))
    link_overlay = patched_files("linker",goroot,work,inputs["linker"])
    subprocess.run([go,"build","-p","1","-trimpath","-overlay",link_overlay,"-o",work/"link","cmd/link"],
                   cwd=goroot/"src",env=dict(env,GOMODCACHE=str(work/"tool-modcache")),check=True)
    wrapper=work/"toolexec"
    wrapper.write_text('#!/bin/sh\ncase "$1" in */link) shift; exec "$(dirname "$0")/link" "$@";; esac\nexec "$@"\n')
    wrapper.chmod(0o755)
    wago_sources = dict(inputs["wago"])
    if bounded_memory:
        wago_sources.update(inputs["bounded_wago"])
    source_overlay = patched_files("wago", repo, work, wago_sources)
    if bounded_memory:
        subprocess.run(["git", "apply", profile / "bounded-compiler.patch"], cwd=work / "wago", check=True)
    adapter=work/"adapter"
    shutil.copytree(profile/"adapter",adapter)
    # Resolve dependencies through a stable relative replace path, including
    # in the Go build information embedded in the Linux executable.
    for name, source in [("wago",repo),("wasmbench",harness)]:
        (work/("dep-"+name)).symlink_to(source,target_is_directory=True)
    with (adapter/"go.mod").open("a") as mod:
        mod.write("replace github.com/wago-org/wago => ../dep-wago\nreplace github.com/wasmbench/wasmbench => ../dep-wasmbench\n")
    # go maps overlays by their lexical source names when a local replace
    # resolves through a symlink. Accept both names for the same source.
    ol=json.loads(source_overlay.read_text())
    ol["Replace"].update({str(work/"dep-wago"/name):str(work/"wago"/name) for name in wago_sources})
    if bounded_memory:
        # Stage the allocator collector alone so unrelated profiling packages
        # do not run their initializers in every core reactor process.
        collector = adapter / "heapwindow"
        collector.mkdir()
        shutil.copyfile(harness / "collectors/go_memory.go", collector / "go_memory.go")
        command = Path("protocol/command.go")
        staged = work / command
        staged.parent.mkdir()
        shutil.copyfile(harness / command, staged)
        subprocess.run(["git", "apply", profile / "bounded-startup.patch"], cwd=work, check=True)
        for root in (harness, work / "dep-wasmbench"):
            ol["Replace"][str(root / command)] = str(staged)
    source_overlay.write_text(json.dumps(ol))
    env.update(GOOS="linux",GOARCH="arm64",GOARM64="v8.0",
               WAGO_LINK_TEXT_PROFILE=str(profile/"text.tsv"),WAGO_LINK_TYPE_PROFILE=str(profile/"type.tsv"),
               WAGO_LINK_PCTAB_PROFILE=str(profile/"pctab.tsv"),WAGO_LINK_FUNCTION_PROFILE=str(profile/"functions.txt"),
               WAGO_LINK_RODATA_PROFILE=str(profile/"rodata.tsv"),WAGO_LINK_RODATA_MAP=str(work/"rodata-map.tsv"))
    tags = ["-tags=wago_guardpage"] if bounded_memory else []
    subprocess.run([go,"build",*tags,"-p","1","-trimpath","-mod=mod","-overlay",source_overlay,
                    "-toolexec",wrapper,"-ldflags","-randlayout=1 -wago-metadata-layout=2 -buildid=wago-json-tail-source",
                    "-o",work/"adapter.elf","."],cwd=adapter,env=env,check=True)
    shutil.copy2(work/"adapter.elf",output)

if __name__ == "__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", type=Path, default=profile.parents[2], help="Wago checkout")
    parser.add_argument("--harness", type=Path, help="use matching local wasmbench sources")
    product = parser.add_mutually_exclusive_group()
    product.add_argument("--validator", action="store_true", help="build the standalone decode-and-validate executable")
    product.add_argument("--raw", action="store_true", help="leave the ELF unsealed for fitting a new plan")
    product.add_argument("--bounded-memory", action="store_true", help="build the adapter with guard-page bounds support")
    parser.add_argument("output",type=Path)
    args=parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="wago-profile-") as workspace:
        harness = args.harness.resolve() if args.harness else None
        work = Path(workspace).resolve()
        output = args.output.resolve()
        if args.validator:
            raw = work / "validator.elf"
            env = dict(os.environ, GOTOOLCHAIN="go1.27.4", GOOS="linux", GOARCH="arm64",
                       CGO_ENABLED="0", GOWORK="off", GOFLAGS="")
            subprocess.run(["go", "build", "-p", "1", "-trimpath", "-o", raw,
                            profile / "validator/main.go"], cwd=args.repo, env=env, check=True)
            subprocess.run([sys.executable, profile / "entry.py", raw, output, "--read-only"], check=True)
        elif args.raw:
            build(args.repo.resolve(), harness, output, work)
        else:
            from seal import seal
            raw = work / "linked.elf"
            build(args.repo.resolve(), harness, raw, work, bounded_memory=args.bounded_memory)
            plan = "guarded-page-plan" if args.bounded_memory else "page-plan"
            seal(raw, profile / plan, output)
