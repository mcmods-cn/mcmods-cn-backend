import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import isolated_environment as owned
import live_acceptance_v2 as live


class Lifecycle(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()

    def test_shared_runs_exclude_teardown_and_scope_writers(self):
        with owned.lifecycle_lock(self.root,shared=True),owned.lifecycle_lock(self.root,shared=True):
            with self.assertRaises(RuntimeError),owned.lifecycle_lock(self.root):
                self.fail()
        with owned.lifecycle_lock(self.root):
            for shared in (False,True):
                with self.assertRaises(RuntimeError),owned.lifecycle_lock(self.root,shared=shared):
                    self.fail()

    def test_child_excludes_shell_topology_and_secrets(self):
        with patch.dict(os.environ,REDIS_MODE="cluster",REDIS_TLS_ENABLED="true",REDIS_SENTINEL_PASSWORD="foreign",
                        DATABASE_URL="foreign",PGHOST="foreign",NATS_URL="foreign",TYPESENSE_API_KEY="foreign"):
            env=owned.child_environment(dict(DATABASE_URL="fixture"))
        self.assertEqual(env["REDIS_MODE"],"standalone")
        self.assertEqual(env["REDIS_TLS_ENABLED"],"false")
        self.assertEqual(env["DATABASE_URL"],"fixture")
        self.assertNotIn("foreign",env.values())

    def test_copy_browser_drift_and_substituted_binary(self):
        fe,copy,scope = [self.root/n for n in ("fe","copy","scope")]
        for path in (fe/"browser-tests",copy/"node_modules",scope):
            path.mkdir(parents=True)
        test="browser-tests/live-backend.mts"
        (fe/test).write_text("source")
        with patch.multiple(live,FE=fe,COPY=copy,SCOPE=scope),patch.object(live,"source_files",return_value={}):
            expected=live.frontend_sync()
            self.assertIn(test,expected)
            (copy/test).write_text("changed")
            self.assertEqual(live.frontend_drift(fe,expected),[])
            self.assertEqual(live.frontend_drift(copy,expected),[test])
            source=scope/"backend-source.json"
            source.write_text("{}")
            binary=scope/"backend-current"
            binary.write_text("original")
            (scope/"build-receipt.json").write_text(json.dumps(dict(source=live.fingerprint(source),
                                                               binary=live.fingerprint(binary))))
            self.assertEqual(live.checked_binary(),str(binary))
            binary.write_text("replacement")
            with self.assertRaises(RuntimeError):
                live.checked_binary()

    def test_standalone_cleanup_needs_only_state_scope_and_exclusive_lease(self):
        state,scope = self.root/"state",self.root/"scope"
        state.mkdir()
        scope.mkdir()
        argv=["live", "--scope",str(scope),"--state",str(state),"cleanup"]
        mask = os.umask(0o077)
        self.addCleanup(os.umask,mask)
        with patch.object(sys,"argv",argv),patch.object(live,"guarded_parent",return_value=({},{})),patch.object(live,"cleanup") as clean:
            with owned.lifecycle_lock(scope),self.assertRaises(RuntimeError):
                live.main()
            clean.assert_not_called()
            self.assertEqual(live.main(),0)
            clean.assert_called_once_with()
