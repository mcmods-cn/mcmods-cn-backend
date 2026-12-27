"""Offline coverage of the production evidence and operator gates."""
from pathlib import Path
import unittest

ROOT = Path(__file__).resolve().parents[2]


class RuntimeEvidence(unittest.TestCase):
    def test_replay_evidence_survives_archival(self):
        sql = (ROOT/"internal/auditdiag/review_results.go").read_text(encoding="utf8")
        self.assertIn("outbox_archive archived using(event_id)", sql)
        self.assertEqual(sql.count("coalesce(archived.payload,intent.payload)"),3)

    def test_recovery_and_worker_alarms(self):
        rules = (ROOT/"deploy/observability/rules.yaml").read_text(encoding="utf8")
        for value in ("mcmods_global_search_quarantined", "mcmods_global_reward_exceptions",
                      "mcmods_db_worker_acquired / mcmods_db_worker_max", "mcmods_global_unconsumed_seconds",
                      "kube_cronjob_spec_suspend", "absent(mcmods_verified_recovery_set_seconds)",
                      "backup-basebackup", "backup-vault", "mcmods_queue_delivery_ready"):
            self.assertIn(value, rules)

    def test_no_ddl_in_traffic_or_restore_approval_side_effects(self):
        traffic = (ROOT/"deploy/release/traffic.py").read_text(encoding="utf8")
        self.assertIn('archive["traffic"][args.mode]', traffic)
        self.assertIn('proof["sourceGenerations"]', traffic)
        self.assertNotIn('cluster.job(', traffic)

    def test_operator_runtime_contracts(self):
        guide = (ROOT/"deploy/README.md").read_text(encoding="utf8")
        for value in ("metrics_lease", "4096", "{realtime}", "{presence}", "{unread}", "--resume-evidence",
                      "VERIFIED_RECOVERY_SET_SHA256", "SOURCE_UNVERSIONED", "--recovery-set"):
            self.assertIn(value, guide)
        for old in ("RESTORE_STAMP", "EXPECTED_MANIFEST_SHA256", "整个数据域同槽"):
            self.assertNotIn(old, guide)
