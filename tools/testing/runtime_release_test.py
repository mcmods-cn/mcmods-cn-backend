"""Regression tests for operator artifacts produced by the release workflow."""
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "deploy/release"))
import common
import maintenance


class MaintenanceDrill(unittest.TestCase):
    def test_distinct_runs_and_matching_terminal_uids(self):
        backend = dict(maintenance=common.IMAGES["api"]+"-maintenance@sha256:"+"a"*64)
        with patch.object(maintenance, "verify_maintenance", return_value=backend["maintenance"]):
            runs = [maintenance.render(backend, True, "b"*64) for _ in range(2)]
        names = {job["metadata"]["name"] for plan in runs for job in plan["items"]}
        self.assertEqual(len(names), 6)
        for plan in runs:
            for job in plan["items"]:
                self.assertEqual(job["spec"]["ttlSecondsAfterFinished"], 86400)
                self.assertEqual(job["metadata"]["annotations"]["mcmods.cn/recovery-set"], "b"*64)
        wrong = {"metadata":{"uid":"some-other-uid"}, "status":{"conditions":[{"type":"Complete","status":"True"}]}}
        started = {"metadata":{"name":"current","uid":"new"}}
        with patch.object(maintenance, "call", side_effect=[json.dumps(started), json.dumps(wrong)]), self.assertRaises(SystemExit):
            maintenance.drill(runs[0], "fake", "lab")

    def test_compiled_binaries_and_restricted_native_smoke(self):
        script = (ROOT / "deploy/release/smoke-image.sh").read_text()
        for value in ("worker api", "shutdown_complete=true", "backup streams", "restore streams",
                      "restore pg", "smoke_objects.py", "65532:65532", "RESTORE_SET_SHA256"):
            self.assertIn(value, script)
        workflow = (ROOT / ".github/workflows/release-container.yml").read_text()
        self.assertIn("cmp amd64/schema.json arm64/schema.json", workflow)
        self.assertIn("subject-path: release/backend.json", workflow)
