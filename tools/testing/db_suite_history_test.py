"""Sharding history must come from complete, non-overlapping runs."""
from pathlib import Path
import tempfile
import unittest

from db_suite.history import update


class HistoryTest(unittest.TestCase):
    def test_history_ignores_nested_fixture_but_requires_outer_success(self):
        prefix = ("DB_SUITE result=pass test=example.org/probe/TestAlpha seconds=0\n"
                  "DB_SUITE discovered=1 selected=1 started=1 passed=1 skipped=0 failed=0 batches=1 failed_batches=0\n"
                  "DB_SUITE result=pass test=mcmods-cn-backend/p/TestOne seconds=2.4\n")
        summary = "DB_SUITE discovered=5 selected=2 started=2 passed=1 skipped=1 failed=0 batches=2 failed_batches=0\n"
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "suite.log"
            log.write_text(prefix + summary, encoding="utf8")
            self.assertEqual(update([log]), {"mcmods-cn-backend/p/TestOne": 2.4})
            with self.assertRaises(ValueError):
                update([log, log])
            for bad in (summary.replace("failed_batches=0", "failed_batches=1"),
                        summary.replace("passed=1", "passed=2"), summary.replace("started=2", "started=1")):
                log.write_text(prefix + bad, encoding="utf8")
                with self.assertRaises(ValueError):
                    update([log])
