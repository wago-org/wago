#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Measure physical peak RSS from one tracefs recording of a fresh exec."""

import argparse
from collections import Counter
import json
from pathlib import Path
import re


_EVENT = re.compile(
    r"^\s*\S+-(?P<tid>\d+)\s+(?:\(\s*(?P<tgid>\d+|-+)\)\s+)?"
    r"\[(?P<cpu>\d+)\].*?\s+\d+\.\d+: (?P<kind>\w+): (?P<body>.*)$"
)
_EXEC = re.compile(r"filename=(.*) pid=(\d+) old_pid=\d+")
_RSS = re.compile(r"mm_id=(\d+) curr=([01]) type=(\w+) size=(\d+)B")
_HEADER = re.compile(r"entries-in-buffer/entries-written:\s*(\d+)/(\d+)")
_RSS_TYPES = {
    "MM_FILEPAGES": "file",
    "MM_ANONPAGES": "anon",
    "MM_SHMEMPAGES": "shmem",
}


def measure_peak(trace, pid, executable):
    """Return the largest summed resident-page count for the exec's address space."""
    headers = _HEADER.findall(trace)
    if len(headers) != 1 or headers[0][0] != headers[0][1]:
        raise ValueError("trace must contain one complete, lossless ring-buffer recording")

    matched_exec = False
    exec_cpu = None
    event_count = 0
    rows = []
    identities = set()
    pid = str(pid)
    for line in trace.splitlines():
        event = _EVENT.fullmatch(line)
        if event is None:
            continue
        event_count += 1
        if event["kind"] == "sched_process_exec":
            exec_event = _EXEC.fullmatch(event["body"])
            if not exec_event or exec_event[2] != pid:
                continue
            if exec_event[1] != executable or matched_exec:
                raise ValueError("unexpected or repeated exec for the target PID")
            matched_exec = True
            exec_cpu = event["cpu"]
        elif event["kind"] == "rss_stat":
            rss_event = _RSS.fullmatch(event["body"])
            if rss_event is None:
                raise ValueError("invalid rss_stat event")
            identity, current, kind, size = rss_event.groups()
            if matched_exec and current == "1" and pid in (event["tid"], event["tgid"]):
                identities.add(identity)
            if kind in _RSS_TYPES:
                rows.append((identity, event["cpu"], _RSS_TYPES[kind], int(size)))

    if event_count != int(headers[0][0]):
        raise ValueError("the number of recorded events does not match the trace header")
    if not matched_exec or len(identities) != 1:
        raise ValueError("expected one address space after the target exec")
    identity, = identities
    sizes = dict.fromkeys(_RSS_TYPES.values(), 0)
    event_counts = Counter()
    peak = 0
    peak_components = None
    # The new address space can receive pages before sched_process_exec.
    # Replay those events after identifying it by the verified exec and PID.
    for row_identity, cpu, kind, size in rows:
        if row_identity != identity:
            continue
        if cpu != exec_cpu:
            raise ValueError("the exec's RSS events span more than one CPU")
        sizes[kind] = size
        event_counts[kind] += 1
        total = sum(sizes.values())
        if total > peak:
            peak = total
            peak_components = sizes.copy()
    if peak_components is None or min(event_counts[kind] for kind in ("file", "anon")) == 0:
        raise ValueError("the exec's resident-page history is incomplete")
    return {
        "peak_bytes": peak,
        "components_at_peak_bytes": peak_components,
        "rss_events": sum(event_counts.values()),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("trace", type=Path)
    parser.add_argument("--pid", type=int, required=True)
    parser.add_argument("--executable", required=True)
    args = parser.parse_args()
    try:
        peak = measure_peak(args.trace.read_text(), args.pid, args.executable)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(peak))


if __name__ == "__main__":
    main()
