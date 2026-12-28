"""Run with PyYAML and kubectl on PATH. Does not access the cluster or registry."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import yaml

DEPLOY = Path(__file__).absolute().parents[1]
ROOT = DEPLOY.parent
sys.path.insert(0, str(DEPLOY / "release"))
import common
import traffic


class Loader(yaml.SafeLoader):
    def construct_mapping(self, node, deep=False):
        result = super().construct_mapping(node, deep)
        if len(result) != len(node.value):
            raise ValueError(f"Duplicate key near line {node.start_mark.line + 1}")
        return result


def load(text):
    return list(yaml.load_all(text, Loader=Loader))


def render(name):
    raw = subprocess.check_output(["kubectl", "kustomize", str(DEPLOY / name)], encoding="utf8")
    result = {}
    for obj in load(raw):
        meta = obj["metadata"]
        key = meta.get("namespace"), obj["kind"], meta["name"]
        if key in result:
            raise ValueError("Duplicate object " + str(key))
        result[key] = obj
    return result


class DeployTests(unittest.TestCase):
    def test_yaml_and_auxiliary_kustomizations(self):
        for file in sorted(DEPLOY.rglob("*.yaml")):
            with self.subTest(path=file):
                for doc in load(file.read_text(encoding="utf8")):
                    self.assertIn("apiVersion", doc)
                    self.assertIn("kind", doc)
        for name in ["base", "jobs", "backup", "observability", "overlays/local-dev"]:
            self.assertTrue(render(name))
        for file in (ROOT / ".github/workflows").glob("*.yml"):
            self.assertIn("jobs", load(file.read_text(encoding="utf8"))[0])

    def test_backup_isolation(self):
        objects = render("backup")
        base = objects[None, "CronJob", "backup-basebackup"]
        self.assertTrue(base["spec"]["suspend"])
        self.assertEqual(base["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]["command"][-3:],
                         ["/app/archive.py", "backup", "base"])
        self.assertIn('run("pg_verifybackup",', (DEPLOY / "backup/archive.py").read_text())
        jobs = load((DEPLOY / "backup/restore-check.yaml").read_text(encoding="utf8"))
        self.assertEqual(len(jobs), 3)
        for job in jobs:
            container = job["spec"]["template"]["spec"]["containers"][0]
            self.assertTrue(container["securityContext"]["readOnlyRootFilesystem"])
            self.assertTrue(next(m for m in container["volumeMounts"] if m["name"]=="vault")["readOnly"])
            self.assertNotIn("postgres.data.svc", json.dumps(job))
            self.assertEqual(job["spec"]["backoffLimit"], 0)
        self.assertIn("postgres-restore.data.svc", json.dumps(jobs))
        self.assertIn("nats-restore.data.svc", json.dumps(jobs))

    def test_workload_contracts(self):
        for profile, zones in [("single-zone-nm", "a"), ("multi-zone", "ab"), ("failover-a-to-b", "ab")]:
            resources = render("overlays/" + profile)
            for zone in zones:
                ns = "mcmods-" + zone
                with self.subTest(profile=profile, zone=zone):
                    def get(kind, name):
                        return resources[ns, kind, name]
                    cfg = get("ConfigMap", "backend-config")["data"]
                    self.assertEqual(cfg["DB_SCHEMA_MODE"], "verify")
                    self.assertEqual(cfg["APP_ZONE"], "zone-" + zone)
                    self.assertEqual(cfg["REDIS_RATE_LIMIT_FAIL_CLOSED"], "true")
                    self.assertTrue(all(isinstance(v, str) for v in cfg.values()))
                    self.assertFalse(any(k.endswith(("PASSWORD", "SECRET", "API_KEY")) for k in cfg))
                    self.assertNotIn((ns, "Service", "worker"), resources)
                    peak = 0
                    for role in ["api", "worker", "edge", "web"]:
                        workload = get("Deployment", role)["spec"]
                        pod = workload["template"]["spec"]
                        labels = workload["template"]["metadata"]["labels"]
                        self.assertEqual(labels["mcmods.cn/lan"], "zone-" + zone)
                        self.assertEqual(workload["selector"]["matchLabels"], labels)
                        self.assertEqual(pod["nodeSelector"]["mcmods.cn/lan"], labels["mcmods.cn/lan"])
                        self.assertEqual(pod["topologySpreadConstraints"][0]["labelSelector"]["matchLabels"], labels)
                        self.assertFalse(pod["automountServiceAccountToken"])
                        self.assertTrue(pod["securityContext"]["runAsNonRoot"])
                        self.assertEqual(workload["strategy"]["rollingUpdate"], {"maxUnavailable": 0, "maxSurge": 1})
                        container = pod["containers"][0]
                        self.assertTrue(container["securityContext"]["readOnlyRootFilesystem"])
                        self.assertIn("ephemeral-storage", container["resources"]["limits"])
                        self.assertIn("preStop", container["lifecycle"])
                        self.assertIn("startupProbe", container)
                        self.assertIn("livenessProbe", container)
                        self.assertIn("readinessProbe", container)
                        budget = get("PodDisruptionBudget", role)["spec"]
                        self.assertEqual(budget["selector"]["matchLabels"], labels)
                        self.assertEqual(budget["maxUnavailable"], 1)
                        self.assertNotIn("minAvailable", budget)
                        if role != "edge":
                            if len(zones) > 1:
                                hpa = get("HorizontalPodAutoscaler", role)["spec"]
                                self.assertNotIn("replicas", workload)
                                self.assertGreaterEqual(hpa["minReplicas"], 1)
                                self.assertIn("scaleDown", hpa["behavior"])
                                maximum = hpa["maxReplicas"]
                            else:
                                maximum = workload["replicas"]
                            if role != "web":
                                peak += maximum * 2 + 1
                                self.assertIn({"name": "APP_ROLE", "value": role}, container["env"])
                                self.assertEqual(container["readinessProbe"]["httpGet"]["path"], "/ready")
                                self.assertEqual([x["secretRef"]["name"] for x in container["envFrom"] if "secretRef" in x],
                                                 ["backend-common", "backend-search-" + role])
                        for name in ([role] if role != "worker" else []) + ([role+"-metrics"] if role in ("worker", "api") else []):
                            svc = get("Service", name)["spec"]
                            self.assertEqual(svc["selector"], labels)
                            self.assertEqual(svc["internalTrafficPolicy"], "Cluster")
                            self.assertTrue(all(p["targetPort"] in {x["name"] for x in container["ports"]} for p in svc["ports"]))
                    self.assertGreaterEqual(int(cfg["DB_PEAK_INSTANCES"]), peak * len(zones))
                    self.assertLessEqual(int(cfg["DB_PEAK_INSTANCES"]) * (int(cfg["DB_MAX_CONNS"]) +
                        int(cfg["ACTIVITY_DB_MAX_CONNS"])) + int(cfg["DB_OTHER_CONNS"]) +
                        int(cfg["DB_MAINTENANCE_MAX_CONNS"]), int(cfg["DB_CONNECTION_BUDGET"]))
                    targets = [ref for r in get("HTTPRoute", "site")["spec"]["rules"] for ref in r["backendRefs"]]
                    for ref in targets:
                        self.assertEqual(ref.get("namespace", ns), "mcmods-b" if profile.startswith("failover") else ns)
                    for (scope, kind, _), obj in resources.items():
                        if scope == ns and kind == "NetworkPolicy":
                            self.assertNotIn("zone-" + ("b" if zone == "a" else "a"), json.dumps(obj))
                    nginx = get("ConfigMap", "edge-config")["data"]["nginx.conf"]
                    for text in ("proxy_next_upstream off", "proxy_buffering off", "Retry-After", "proxy_set_header X-Forwarded-For $remote_addr"):
                        self.assertIn(text, nginx)

    def test_jobs_and_gate(self):
        jobs = render("jobs")
        for (_, kind, name), job in jobs.items():
            self.assertEqual(kind, "Job")
            self.assertEqual(job["spec"]["backoffLimit"], 0)
            c = job["spec"]["template"]["spec"]["containers"][0]
            self.assertIn({"secretRef": {"name": "backend-" + name}}, c["envFrom"])
            if name == "db-verify":
                self.assertIn("-verify", c["args"])
            self.assertEqual(c["image"], common.IMAGES["api"] + ":release-required")
        pins = {name: repo + "@sha256:" + "a"*64 for name, repo in common.IMAGES.items()}
        pins.update(**common.compiled(), maintenance=common.IMAGES["api"]+"-maintenance@sha256:"+"f"*64, commit="1"*40, webCommit="2"*40)
        with tempfile.TemporaryDirectory() as directory:
            release = Path(directory) / "pins.json"
            release.write_text(json.dumps(pins), encoding="utf8")
            for file in ["rollout", "rollback", "check-schema", "verify-images"]:
                argv = [sys.executable, "-B", str(DEPLOY / "release" / (file + ".py")), str(release)]
                if file != "verify-images":
                    argv.extend(["--context", "offline", "--environment", "multi-zone"])
                if file == "rollback":
                    self.assertNotEqual(subprocess.run(argv, capture_output=True).returncode, 0)
                else:
                    subprocess.check_output(argv)
            for bad in ({"generation": common.GENERATION - 1}, {"commit": ""}, {"api": "backend:latest"}):
                with self.assertRaises(SystemExit):
                    common.pins(pins | bad)

    def test_traffic_requires_recent_approval(self):
        proof = dict(context="approved", direction="failover", issuedAt=900, domain="mcmods.cn",
                     fenceReceipt="id", capacityReport="id", latencyReport="id", restorePoint="id",
                     approval="id", sharedDataDomain=True, singleWriterVerified=True, capacityPassed=True,
                     latencyPassed=True, reconciliationPassed=True)
        traffic.validate(proof, "approved", "failover", 1000)
        for change in [{"context": "different"}, {"direction": "failback"}, {"singleWriterVerified": False},
                       {"issuedAt": 1001}, {"issuedAt": 699}, {"capacityReport": ""}, {"sharedDataDomain": False}]:
            with self.assertRaises(SystemExit):
                traffic.validate(proof | change, "approved", "failover", 1000)
        subprocess.check_output([sys.executable, "-B", str(DEPLOY / "release/traffic.py"), "maintenance",
                                 "--context", "offline", "--environment", "single-zone-nm"])

    def test_lab(self):
        output = subprocess.check_output([sys.executable, "-B", str(ROOT / "local-lab/lab.py"), "render"])
        items = json.loads(output)["items"]
        for source in (ROOT / "local-lab").glob("*.py"):
            compile(source.read_bytes(), str(source), "exec")
        subprocess.check_output([sys.executable, "-B", str(ROOT / "local-lab/chaos.py"), "--help"])
        apps = {x["metadata"]["name"]: x for x in items if x["kind"] == "Deployment"}
        self.assertGreaterEqual(apps["api"]["spec"]["replicas"], 2)
        self.assertGreaterEqual(apps["worker"]["spec"]["replicas"], 1)
        self.assertFalse(any(x["kind"] == "Secret" for x in items))
        self.assertFalse(any(x["kind"] == "Service" and x["metadata"]["name"] == "worker" for x in items))
