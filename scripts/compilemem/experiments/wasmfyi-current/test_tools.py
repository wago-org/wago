#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Exercise corpus identity and receipt verification with a tiny fixture."""
import hashlib
import json
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent


class CorpusToolsTest(unittest.TestCase):
    def test_materialize_and_verify_reject_mutation(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            scripts = root / "scripts"
            source = root / "corpus"
            scripts.mkdir()
            (source / "wasm").mkdir(parents=True)
            for name in ("materialize.py", "verify-oracles.py"):
                shutil.copy(HERE / name, scripts / name)
            artifact = b"\x00asm\x01\x00\x00\x00"
            (source / "wasm" / "test.wasm").write_bytes(artifact)
            contract = {"id": "test/call", "family": "test", "abi": "core",
                        "imports": "host_bench", "wasm": "wasm/test.wasm",
                        "bytes": len(artifact), "sha256": hashlib.sha256(artifact).hexdigest(),
                        "export": "run", "args": [4], "expected": ["9"]}
            raw = json.dumps({"schema": 2, "count": 1, "workloads": [contract]}).encode()
            (source / "manifest.json").write_bytes(raw)
            (scripts / "source-manifest.json").write_bytes(raw)
            staged = root / "staged"
            result = subprocess.run([sys.executable, str(scripts / "materialize.py"), str(source), str(staged)], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            workload = json.loads((staged / "workloads.json").read_text())[0]
            self.assertEqual(workload["host_profile"], "identity-v1")
            self.assertEqual(workload["args"], ["4"])
            capture = root / "capture"
            capture.mkdir()
            (capture / "metadata.json").write_text(json.dumps({"workloads": [workload], "launches": 1, "samples": 1}))
            responses = [{"status": "ok"}, {"status": "ok", "samples": [
                {"warmup": False, "verified": True, "elapsed_ns": 1}]}, {"status": "ok"}]
            for role in ("baseline", "candidate"):
                receipt = {"workload": contract["id"], "launch": 0, "role": role, "responses": responses}
                (capture / f"trial-test_call-00-{role}.json").write_text(json.dumps(receipt))
            command = [sys.executable, str(scripts / "verify-oracles.py"), str(staged), str(capture)]
            self.assertEqual(subprocess.run(command, capture_output=True).returncode, 0)
            workload["oracle"]["expected"] = ["10"]
            (capture / "metadata.json").write_text(json.dumps({"workloads": [workload], "launches": 1, "samples": 1}))
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
            workload["oracle"]["expected"] = ["9"]
            (capture / "metadata.json").write_text(json.dumps({"workloads": [workload], "launches": 1, "samples": 1}))
            pathlib.Path(workload["artifact"]).write_bytes(b"corrupt")
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)



    def test_opcode_census_skips_immediate_bytes(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            # The immediate 0x20 is not a local.get. The later sequence is real.
            body = bytes([0, 0x41, 0x20, 0x1a, 0x20, 0, 0x41, 7, 0x6a, 0x1a, 0x0b])
            section = bytes([1, len(body)]) + body
            artifact = b"\x00asm\x01\x00\x00\x00" + bytes([10, len(section)]) + section
            path = root / "fixture.wasm"
            path.write_bytes(artifact)
            manifest = root / "manifest.json"
            manifest.write_text(json.dumps([{"id": "fixture", "artifact": str(path),
                                              "sha256": hashlib.sha256(artifact).hexdigest()}]))
            run = subprocess.run([sys.executable, str(HERE / "opcode-census.py"), str(manifest)],
                                 capture_output=True, text=True)
            self.assertEqual(run.returncode, 0, run.stderr)
            self.assertIn("local.get / one-byte i32.const / i32.add 1", run.stdout)
            path.write_bytes(artifact + b"x")
            self.assertNotEqual(subprocess.run([sys.executable, str(HERE / "opcode-census.py"), str(manifest)],
                                               capture_output=True).returncode, 0)


    def test_official_lifecycle_requires_complete_receipts(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            for name in ("official-e2e.py", "summarize-official-e2e.py"):
                shutil.copy(HERE / name, root / name)
            artifact = b"\x00asm\x01\x00\x00\x00"
            path = root / "test.wasm"
            path.write_bytes(artifact)
            digest = hashlib.sha256(artifact).hexdigest()
            contract = {"id": "test/run", "sha256": digest, "imports": "none",
                        "export": "run", "args": [], "expected": ["9"]}
            manifest = {"count": 1, "workloads": [contract]}
            raw = json.dumps(manifest).encode()
            (root / "source-manifest.json").write_bytes(raw)
            (root / "manifest.json").write_text(json.dumps([
                {"id": contract["id"], "sha256": digest, "artifact": str(path)}]))
            adapter = root / "adapter.py"
            adapter.write_text("""#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    op = req['op']
    response = {'ok': True}
    if op == 'compile': response.update(module_id='m', time_ns=1)
    if op == 'instantiate': response.update(instance_id='i', time_ns=1)
    if op == 'call': response.update(results=['9'], first_ns=1, samples_ns=[1] * req['samples'])
    print(json.dumps(response), flush=True)
    if op == 'quit': break
""")
            adapter.chmod(0o755)
            output = root / "capture.jsonl"
            run = [sys.executable, str(root / "official-e2e.py"), "--corpus", str(root),
                   "--baseline", str(adapter), "--candidate", str(adapter),
                   "--output", str(output), "--pairs", "2", "--samples", "3"]
            result = subprocess.run(run, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            summarize = [sys.executable, str(root / "summarize-official-e2e.py"), str(output)]
            result = subprocess.run(summarize, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout)["workloads"], 1)
            lines = output.read_text().splitlines()
            output.write_text("\n".join(lines[:-1]) + "\n")
            self.assertNotEqual(subprocess.run(summarize, capture_output=True).returncode, 0)


if __name__ == "__main__":
    unittest.main()
