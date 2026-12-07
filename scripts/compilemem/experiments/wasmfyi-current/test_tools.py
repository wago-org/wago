#!/usr/bin/env python3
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


if __name__ == "__main__":
    unittest.main()
