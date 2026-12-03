import ast
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest


AUDIT = pathlib.Path(__file__).resolve().parent


class IndependentAcceptanceTests(unittest.TestCase):
    def test_failed_observation_never_issues_a_receipt(self):
        observer = AUDIT / "final-game" / "observe.py"
        for flags in ([], ["-O"]):
            with self.subTest(flags=flags), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                runtime = root / "runtime.json"
                runtime.write_text(json.dumps({
                    "owner": "mcmods-final-game-journey",
                    "state": "READY",
                    "sampleSha256": "different-sample",
                }))
                evidence = root / "evidence"
                result = subprocess.run(
                    [sys.executable, "-B", "-S", *flags, str(observer), str(runtime),
                     str(root / "browser-journey.json"), str(evidence)],
                    capture_output=True, text=True, timeout=10,
                )
                self.assertNotEqual(result.returncode, 0)
                report_path = evidence / "acceptance.json"
                self.assertTrue(report_path.is_file(), result.stderr)
                report = json.loads(report_path.read_text())
                self.assertEqual(report["status"], "FAIL")
                self.assertEqual([row["result"] for row in report["checks"]], ["FAIL"])
                self.assertFalse((root / "terminal-acceptance.json").exists())

    def test_all_standalone_evidence_checks_survive_optimization(self):
        drivers = [AUDIT / "final-game" / "observe.py",
                   *(AUDIT / "recipe-catalog").glob("diagnose*.py")]
        for driver in drivers:
            with self.subTest(driver=driver.name):
                tree = ast.parse(driver.read_text(encoding="utf-8"))
                self.assertFalse(any(isinstance(node, ast.Assert) for node in ast.walk(tree)))
