# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Run one packed adapter as a child using a wasmbench prepare message."""
import argparse
import json
import os
from pathlib import Path
import subprocess

from configure import process_environment
from request import encode


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bounded-memory", action="store_true", help="select guard pages for a single bounded 32-bit memory without imports")
    parser.add_argument("adapter", type=Path)
    parser.add_argument("prepare", type=Path)
    parser.add_argument("scenario", choices=("validate", "compile", "instantiate", "first-call", "steady"))
    parser.add_argument("--artifact", type=Path, help="local copy of the module named by the prepare request")
    args = parser.parse_args()
    with args.prepare.open() as source:
        message = json.loads(source.readline())
    module = (args.artifact or Path(message["prepare"]["artifact"])).resolve()
    env = os.environ.copy()
    if args.scenario == "validate":
        env.update(GOMAXPROCS="1", GODEBUG="disablethp=1")
    else:
        env.update(process_environment(module, bounded_memory=args.bounded_memory))
    child = subprocess.run(
        [args.adapter.resolve(), args.scenario],
        input=encode(message, module),
        env=env,
    )
    return child.returncode if child.returncode >= 0 else 128 - child.returncode


if __name__ == "__main__":
    raise SystemExit(main())
