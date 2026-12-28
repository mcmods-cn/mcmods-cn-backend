"""Exercise the real multi-zone render and writer against a stateful kubectl double."""
import contextlib
import runpy
import subprocess
import yaml
import copy
import hashlib
import io
import json
from pathlib import Path
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).absolute().parents[1] / "release"))
import common
import traffic
import maintenance
import baseline
from package import package


class Fake(common.Cluster):
    def __init__(self):
        release = {name: repo + "@sha256:" + "a"*64 for name, repo in common.IMAGES.items()}
        release.update(**baseline.compiled(), maintenance=common.IMAGES["api"]+"-maintenance@sha256:"+"f"*64, commit="1"*40, webCommit="2"*40)
        super().__init__(SimpleNamespace(context="test", environment="multi-zone"), common.pins(release))
        self.calls, self.live, self.version, self.replayed = [], {}, {}, set()
        self.fail, self.lose = None, False
        self.locked = "idle"
        self.state = {}
        self.endpoints = {}
        self.proof = {}
        for ns in self.zones:
            self.live[ns, "configmap/database-identity"] = dict(immutable=True, data=dict(id="db",generation="181"))
            self.live[ns, "httproute/site"] = dict(metadata=dict(resourceVersion="1",generation=5, namespace=ns),
                spec=dict(rules=[dict(backendRefs=[dict(name="edge", port=8082)])]),
                status=dict(parents=[dict(parentRef=dict(name="public", sectionName="https"),
                    conditions=[dict(type=k, status="True", observedGeneration=5) for k in ("Accepted","ResolvedRefs")])]))

    def secret_version(self, ns, name):
        return [name + "-uid", self.version.get((ns, name), "1")]

    def get(self, ns, kind):
        if kind == "namespace/kube-system":
            return dict(metadata=dict(uid="cluster"))
        if kind == "configmap/mcmods-release-lock":
            return dict(data=self.state | dict(owner=self.locked))
        if ns == "mcmods-approvals":
            return dict(immutable=True, data=dict(sha256=common.digest(self.proof)))
        if "/" in kind:
            return copy.deepcopy(self.live[ns, kind])
        return self.live.get((ns, kind), dict(items=[]))

    def k(self, ns, *cmd, resource=None):
        if cmd[0] == "get":
            if cmd[1] == "endpointslices":
                return json.dumps(self.endpoints[ns,cmd[3].split("=")[1]])
            return json.dumps(self.get(ns,cmd[1]))
        if cmd[0] == "replace":
            self.state = resource["data"].copy()
            self.locked = resource["data"]["owner"]
            return ""
        if cmd[:2] == ("create","configmap"):
            common.require(cmd[2] not in self.replayed, "Replayed")
            self.replayed.add(cmd[2])
            return ""
        if cmd[:2] == ("delete", "--raw"):
            self.calls.append((False, ns, "DeleteGrant", "a-to-b"))
            self.live.pop((ns, "referencegrant/a-to-b"), None)
            return ""
        if cmd[0] == "rollout":
            return ""
        obj = copy.deepcopy(resource)
        name, kind = obj["metadata"]["name"], obj["kind"]
        dry = "--dry-run=server" in cmd
        self.calls.append((dry,ns,kind,name))
        if self.fail == (dry,ns,kind):
            raise RuntimeError("simulated failure")
        if dry:
            return ""
        if self.lose:
            self.locked = "other"
        obj["metadata"].update(uid="uid-"+name,resourceVersion="1",generation=4)
        key = ns,kind.lower()+"/"+name
        if kind == "HorizontalPodAutoscaler":
            obj["status"] = dict(conditions=[dict(type="ScalingActive",status="True")])
        if kind == "Job":
            common.require(key not in self.live, "Job replay")
            obj["status"] = dict(conditions=[dict(type="Complete",status="True")])
        if kind == "Deployment":
            n = obj["spec"].setdefault("replicas", 8)
            obj["status"] = dict(observedGeneration=4, replicas=n, readyReplicas=n, availableReplicas=n, updatedReplicas=n)
            pods = self.live.setdefault((ns,"pods"),dict(items=[]))["items"]
            eps = []
            for i in range(n):
                p = copy.deepcopy(obj["spec"]["template"])
                uid = f"{name}-{i}"
                p["metadata"].update(uid=uid,name=uid)
                ip = f"10.0.0.{len(pods)+1}"
                p["status"] = dict(podIPs=[dict(ip=ip)],conditions=[dict(type="Ready",status="True")])
                pods.append(p)
                eps.append(dict(targetRef=dict(uid=uid,kind="Pod",name=uid),addresses=[ip],conditions=dict(ready=True)))
            self.endpoints[ns,"worker-metrics" if name=="worker" else name] = dict(items=[dict(endpoints=eps)])
        self.live[key] = obj
        return json.dumps(obj)


class Release(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        c = Fake()
        cls.plan = c.resources(c.plan())

    def setUp(self):
        self.c = Fake()
        self.records = copy.deepcopy(self.plan)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "archive.json"
        quiet = contextlib.redirect_stdout(io.StringIO())
        quiet.__enter__()
        self.addCleanup(quiet.__exit__, None, None, None)

    def test_resume_seeds_each_zero_target_before_hpa(self):
        c = self.c
        now = int(time.time())
        minimum = {(x["metadata"]["namespace"],x["metadata"]["name"]):x["spec"]["minReplicas"]
                   for x in self.records if x["kind"]=="HorizontalPodAutoscaler"}
        zero = {ns+"/"+r: "uid-"+r for ns in c.zones for r in ("worker","api")}
        for ns in c.zones:
            c.live[ns,"deployments"] = {"items":[dict(metadata=dict(name=r,uid="uid-"+r),spec=dict(replicas=0))
                                                  for r in ("api","worker")]}
        c.proof = dict(clusterUID="cluster",context=c.context,zones=c.zones,changeId="reopen",issuedAt=now,
                       expiresAt=now+240,token="5"*32,deployments=zero,target=c.release["api"],writersAuthorized=True)
        c.resume = self.path
        c.resume.write_text(json.dumps(c.proof))
        seen = {}
        original = c.k

        def run(ns,*cmd,resource=None):
            if cmd[0]=="scale":
                role=cmd[1].split("/")[1]
                self.assertIn("--current-replicas=0",cmd)
                self.assertIn("--resource-version=1",cmd)
                self.assertEqual(sum(k=="Job" and not dry for dry,_,k,_ in c.calls),4)
                self.assertEqual(c.replayed, {"used-"+"5"*32})
                seen[ns,role]=int(cmd[-1].split("=")[1])
                self.assertEqual(seen[ns,role],minimum[ns,role])
                c.live[ns,cmd[1]]["spec"]["replicas"]=8
                return ""
            if cmd[0]=="apply" and "--dry-run=server" not in cmd:
                role=resource["metadata"]["name"]
                if ns+"/"+role in zero:
                    if resource["kind"]=="HorizontalPodAutoscaler":
                        self.assertIn((ns,role),seen)
                    if resource["kind"]=="Deployment":
                        result=original(ns,*cmd,resource=resource)
                        c.live[ns,"deployment/"+role]["spec"]["replicas"]=0
                        return result
            return original(ns,*cmd,resource=resource)

        with patch.object(c,"k",side_effect=run):
            c.deploy(self.records)
        self.assertEqual(len(seen),4)

    def test_packaged_plan_rejects_changed_host_before_jobs(self):
        c=self.c
        plans=common.variants(self.records,c.zones)
        c.release["planSHA256"]=common.plan_digest(self.records,plans)
        c.verify_plan(self.records)
        plans["restore"][0]["spec"]["hostnames"]=["other.invalid"]
        with self.assertRaisesRegex(SystemExit, "changed since packaging"):
            c.deploy(self.records)
        self.assertFalse(c.calls)

    def test_inventory_uid_and_retirement_preconditions(self):
        c=self.c
        c.deploy(self.records)
        key="mcmods-b/networkpolicy/backend"
        old=json.loads(c.state["inventory"])
        with self.assertRaisesRegex(SystemExit,"Ownership drift"):
            c.retirements({key:"replaced"},{})
        item,=c.retirements({key:old[key]}, {})
        with patch.object(c,"guard"),patch.object(c,"k") as calls:
            c.retire(item)
        self.assertEqual(calls.call_args_list[0].kwargs["resource"]["preconditions"],{"uid":old[key]})
        self.assertIn("/networkpolicies/backend",calls.call_args_list[0].args[3])

    def test_all_zones_first_and_preserve_every_route(self):
        c = self.c
        c.live["mcmods-a","httproute/site"]["spec"]["rules"][0]["backendRefs"] = [
            dict(name="edge",port=8081,namespace="mcmods-b")]
        c.bindings = {"mcmods-a":{"backend-common":"backend-common-v7"}}
        c.deploy(self.records,destination=self.path)
        first = next(i for i, x in enumerate(c.calls) if not x[0])
        self.assertEqual({ns for _,ns,kind,_ in c.calls[:first] if kind=="Deployment"},set(c.zones))
        jobs = [i for i,x in enumerate(c.calls) if not x[0] and x[2]=="Job"]
        self.assertEqual(len(jobs),4)
        self.assertLess(max(jobs),next(i for i,x in enumerate(c.calls) if not x[0] and x[2]=="Deployment"))
        sha = hashlib.sha256(self.path.read_bytes()).hexdigest()
        archive = common.read_archive(self.path,sha,c)
        self.assertIn("mcmods-a/backend-common-v7",archive["secrets"])
        c.bindings = {}
        c.deploy(archive["records"],archive)
        self.assertFalse(any(x[2]=="HTTPRoute" for x in c.calls))
        self.assertEqual(c.locked,"idle")
        with self.assertRaises(SystemExit):
            common.read_archive(self.path,"0"*64,c)
        c.version["mcmods-a","backend-common-v7"] = "2"
        with self.assertRaises(SystemExit):
            c.deploy(archive["records"],archive)

    def test_zone_b_preflight_and_verifier_failure(self):
        for fail in ((True,"mcmods-b","Deployment"),(True,"mcmods-b","Job"),(False,"mcmods-b","Job")):
            c = Fake()
            c.fail = fail
            with self.assertRaises(RuntimeError):
                c.deploy(copy.deepcopy(self.plan))
            writes = [x[2] for x in c.calls if not x[0]]
            if fail[0]:
                self.assertEqual(writes,[])
            self.assertNotIn("Deployment",writes)
            self.assertNotIn("HTTPRoute",writes)
            self.assertTrue(set(writes)<= {"ConfigMap","Job"})
            self.assertTrue(all(name.startswith("backend-config-") for dry,_,kind,name in c.calls if not dry and kind=="ConfigMap"))

    def test_lost_lock_or_config_drift_stops_writes(self):
        self.c.lose = True
        with self.assertRaisesRegex(SystemExit,"lock lost"):
            self.c.deploy(self.records)
        self.assertEqual(self.c.locked,"other")
        self.assertEqual(sum(not x[0] for x in self.c.calls),1)
        with self.assertRaisesRegex(SystemExit,"locked"):
            with self.c.lock():
                self.fail()
        c = Fake()
        c.deploy(copy.deepcopy(self.plan))
        c.live[next(k for k in c.live if k[0]=="mcmods-b" and k[1].startswith("configmap/backend-config-"))]["data"]["APP_ZONE"]="wrong"
        with self.assertRaisesRegex(SystemExit,"ConfigMap drift"):
            c.check_configs()

    def test_role_hash_and_game_port_boundary(self):
        def hashes(c):
            c.inspect(copy.deepcopy(self.plan))
            return {(x["metadata"]["namespace"],x["metadata"]["name"]):
                    x["spec"]["template"]["metadata"]["annotations"]["mcmods.cn/config-sha256"]
                    for x in c.records if x["kind"]=="Deployment"}
        before = hashes(self.c)
        self.c.version["mcmods-b","backend-search-worker"]="20"
        after = hashes(self.c)
        self.assertEqual([k for k in before if before[k]!=after[k]],[("mcmods-b","worker")])
        policy = next(x for x in self.records if x["kind"]=="NetworkPolicy" and x["metadata"]["name"]=="backend")
        for rule in policy["spec"]["egress"]:
            if rule["ports"][0]["port"] == 25565:
                rule["to"][0]["ipBlock"]["except"].remove("169.254.0.0/16")
        with self.assertRaisesRegex(SystemExit,"public-only"):
            self.c.inspect(self.records)

    def test_freeze_approval_replay_and_controllers(self):
        c = self.c
        c.secrets = {"mcmods-a/backend-db-initialize":["backend-db-initialize-uid","1"]}
        now = int(time.time())
        valid = dict(clusterUID="cluster",zones=c.zones,changeId="change",context="test",target=c.release["api"],
            definition=c.release["definition"],sourceGeneration=181,databaseId="db",fenceReceipt="receipt",writeAccessRevoked=True,postgresBackup="pg",walPosition="1",
            objectVersions="v",streamBackup="s",keyVersion="k",restoreDrill="passed",approval="ticket",
            issuedAt=now,expiresAt=now+240,token="1"*32,jobSecrets=c.secrets)
        def attempt(**overrides):
            c.proof = valid | overrides
            self.path.write_text(json.dumps(c.proof))
            c.frozen(self.path)
        with c.lock():
            for delta in [dict(issuedAt=1),dict(clusterUID="other"),dict(databaseId="other"),
                          dict(writeAccessRevoked=False),dict(jobSecrets={}),dict(expiresAt=now-1)]:
                with self.assertRaises(SystemExit):
                    attempt(**delta)
            for kind,spec in [("deployments",dict(replicas=1)),("jobs",{}),("cronjobs",{}),
                              ("hpa",dict(scaleTargetRef=dict(name="worker"))),("pods",{})]:
                key = "mcmods-b",kind
                c.live[key]=dict(items=[dict(metadata=dict(name="worker"),spec=spec)])
                with self.assertRaisesRegex(SystemExit,"writer"):
                    attempt()
                del c.live[key]
            route = c.live["mcmods-b","httproute/site"]
            route["metadata"]["generation"]+=1
            with self.assertRaisesRegex(SystemExit,"not accepted"):
                attempt()
            route["metadata"]["generation"]-=1
            attempt()
            with self.assertRaisesRegex(SystemExit,"Replayed"):
                attempt()

    def test_capacity_rejects_old_generation_and_wrong_pods(self):
        c, ns = self.c,"mcmods-b"
        c.deploy(self.records)
        traffic.capacity(c,ns,c.archive())
        dep = c.live[ns,"deployment/api"]
        for key in ("updatedReplicas","observedGeneration","availableReplicas"):
            dep["status"][key]-=1
            with self.assertRaises(SystemExit):
                traffic.capacity(c,ns,c.archive())
            dep["status"][key]+=1
        ep = c.endpoints[ns,"api"]["items"][0]["endpoints"][0]
        for delta in (dict(addresses=["192.0.2.1"]),dict(conditions=dict(ready=False)),dict(targetRef=dict(uid="wrong"))):
            with patch.dict(ep,delta), self.assertRaises(SystemExit):
                traffic.capacity(c,ns,c.archive())

    def test_gateway_read_only_and_no_redirect(self):
        with patch.object(traffic.http.client,"HTTPSConnection") as connect:
            response = connect.return_value.getresponse.return_value
            response.status=200
            response.getheader.side_effect=lambda key,*args: "application/json" if key=="Content-Type" else "mcmods-b"
            response.read.return_value=b'{"data":{"versions":[]}}'
            traffic.gateway_probe(self.c,"mcmods-b","mcmods.cn")
            response.status=302
            with self.assertRaises(SystemExit):
                traffic.gateway_probe(self.c,"mcmods-b","mcmods.cn")

    def test_maintenance_requires_attestation_and_two_platforms(self):
        ref = common.IMAGES["api"]+"-maintenance@sha256:"+"f"*64
        artifact = dict(**baseline.compiled(),api=self.c.release["api"],maintenance=ref,commit="a"*40)
        with self.assertRaises(SystemExit):
            maintenance.render(artifact|dict(maintenance="tool:latest"))
        platforms = dict(manifests=[dict(platform=dict(os="linux",architecture=x)) for x in ("amd64","arm64")])
        with patch.object(common,"call",side_effect=["","",json.dumps(platforms)]*2) as calls:
            for restore in [True,False]:
                doc = json.dumps(maintenance.render(artifact,restore,"a"*64))
                self.assertNotIn("release-required",doc)
                self.assertEqual(doc.count(ref),3 if restore else 4)
            self.assertIn("--source-digest",calls.call_args_list[0].args)
        with patch.object(common,"call",side_effect=["","",'{"manifests":[]}']), self.assertRaises(SystemExit):
            maintenance.render(artifact)

    def test_approved_restore_probes_every_zone_before_mutating_routes(self):
        c = self.c
        c.deploy(self.records,destination=self.path)
        args = SimpleNamespace(context=c.context,environment="multi-zone",mode="restore",archive=self.path,
                               execute=True,journal=self.path.parent/"traffic.jsonl",evidence=self.path.parent/"proof")
        now = int(time.time())
        c.proof = dict(context=c.context,direction="restore",clusterUID="cluster",changeId="change",zones=c.zones,
                       sourceGenerations=dict.fromkeys(c.zones,5),
                       trafficSHA256=common.digest(["restore",c.archive()["traffic"]["restore"]]),
                       archiveSHA256=hashlib.sha256(self.path.read_bytes()).hexdigest(),approval="external",
                       issuedAt=now,expiresAt=now+240,token="a"*32,domain="mcmods.cn",fenceReceipt="fenced",
                       restorePoint="point",capacityReport="c",latencyReport="l",sharedDataDomain=True,
                       singleWriterVerified=True,capacityPassed=True,latencyPassed=True,reconciliationPassed=True)
        args.evidence.write_text(json.dumps(c.proof))
        c.calls.clear()
        with patch.object(traffic,"Cluster",return_value=c),patch.object(c,"check_route"),patch.object(traffic,"gateway_probe") as probe:
            probe.side_effect=[None,SystemExit("B probe failed")]
            with self.assertRaisesRegex(SystemExit,"B probe"):
                traffic.switch(args)
            self.assertFalse(any(not dry for dry, *_ in c.calls))
            self.assertNotEqual(c.locked,"idle")
            self.assertFalse(c.replayed)
            c.locked="idle"  # external owner reconciled the failed attempt
            probe.side_effect=None
            traffic.switch(args)
            self.assertEqual([(ns,kind) for dry,ns,kind,_ in c.calls if not dry],
                             [("mcmods-a","HTTPRoute"),("mcmods-b","HTTPRoute")])
            self.assertEqual(c.replayed,{"used-"+"a"*32})

            # Only A moves, after its grant is installed. Revoke the grant
            # only once A is back on local services with a fresh approval.
            before_b = c.get("mcmods-b", "httproute/site")
            for action, token, target, expected in (
                ("failover", "b"*32, "mcmods-b", [("mcmods-b", "ReferenceGrant"), ("mcmods-a", "HTTPRoute")]),
                ("failback", "c"*32, "mcmods-a", [("mcmods-a", "HTTPRoute"), ("mcmods-b", "DeleteGrant")]),
            ):
                args.mode = action
                c.calls.clear()
                probe.reset_mock()
                with self.assertRaises(SystemExit):
                    traffic.switch(args)
                self.assertFalse(c.calls)
                c.proof.update(direction=action, token=token,sourceGenerations=dict.fromkeys(c.zones,4),
                               trafficSHA256=common.digest([action,c.archive()["traffic"][action]]))
                args.evidence.write_text(json.dumps(c.proof))
                traffic.switch(args)
                probe.assert_any_call(c, target, "mcmods.cn", "mcmods-a")
                self.assertEqual([(ns,kind) for dry,ns,kind,_ in c.calls if not dry], expected)
                rules = c.get("mcmods-a", "httproute/site")["spec"]["rules"]
                self.assertTrue(rules)
                for rule in rules:
                    self.assertEqual([ref.get("namespace", "mcmods-a") for ref in rule["backendRefs"]], [target])
                self.assertEqual(c.get("mcmods-b", "httproute/site"), before_b)
                self.assertIn("used-" + token, c.replayed)
            self.assertNotIn(("mcmods-b", "referencegrant/a-to-b"), c.live)

    def test_read_only_rotation_report_detects_retiring_writer_and_outstanding_keys(self):
        c = self.c
        c.deploy(self.records)
        report = runpy.run_path(str(common.ROOT/"release/review-release.py"))["review"]
        deps=dict(clusterUID="cluster",secretVersions=c.secrets,changeId="change",observedAt=int(time.time()),
                  oldSessions=0,delegations=0,challenges=0,forms=0,rateLimits=0,fingerprints=0,
                  permanentRestrictions=0,previousCiphertexts=0,externalWriters=0)
        c.calls.clear()
        self.assertEqual(report(c,c.archive(),None,deps),[])
        c.live["mcmods-b","pods"]["items"][0]["metadata"]["deletionTimestamp"]="now"
        blocked=report(c,c.archive(),None,deps | dict(permanentRestrictions=2))
        self.assertTrue(any("Undrained" in x for x in blocked))
        self.assertIn("permanentRestrictions=2",blocked)
        self.assertFalse(c.calls)

    def test_package_and_database_baseline(self):
        baseline.check()
        self.assertIn(common.GENERATION-1,baseline.SOURCES)
        backend,front=self.c.release,dict(commit="f"*40,image=self.c.release["web"],deploymentId="build",
                                          publicConfig="c"*64,staticManifest="d"*64)
        self.assertEqual(package(backend,front)["webCommit"],front["commit"])
        for drift in ({"generation":baseline.GENERATION-1},{"definition":"0"*64},{"maintenance":"tag"}):
            with self.assertRaises(SystemExit):
                package(backend|drift,front)
        with self.assertRaises(SystemExit):
            package(backend,front|dict(publicConfig=""))
        with patch.object(baseline,"ROOT",self.path.parent),patch.object(baseline,"DOCS",[self.path.name]):
            self.path.write_text("generation 0 (upgrade from 1)")
            with self.assertRaises(SystemExit):
                baseline.check()
            baseline.check(update=True)
            self.assertEqual(self.path.read_text(),baseline.BASELINE)

    def test_release_permissions_deadline_and_measurements(self):
        root=common.ROOT.parent
        workflow=yaml.safe_load((root/".github/workflows/release-container.yml").read_text())
        self.assertTrue(all(item=="read" for item in workflow["permissions"].values()))
        jobs=workflow["jobs"]
        self.assertNotIn("packages",jobs["gates"].get("permissions",{}))
        gate=jobs["gates"]["steps"][0]["run"]
        self.assertEqual(gate.count("deadline="),1)
        self.assertIn('for workflow in "',gate)
        self.assertIn('--commit "$GITHUB_SHA"',gate)
        self.assertIn("run list",gate)
        for name in ("native","publish"):
            self.assertEqual(jobs[name]["permissions"]["packages"],"write")
        build=json.dumps(jobs["native"])
        for key in ("GITHUB_REF_PROTECTED","--cache-from","--cache-to","cold warm","$ARCH"):
            self.assertIn(key,build)

    def test_stream_alerts_and_distinct_sse_target(self):
        raw=(common.ROOT/"observability/rules.yaml").read_text()
        for name in ("stream","dlq_stream"):
            self.assertIn("mcmods_global_"+name+"_sample_up == 1",raw)
            self.assertIn("mcmods_global_"+name+"_last_success_seconds < 45",raw)
        for key in ("oss_deletion_dead","oss_rehome_dead","oss_multipart_dead","search_oldest_seconds"):
            self.assertIn("mcmods_global_"+key,raw)
        doc=yaml.safe_load((common.ROOT/"observability/dashboard.yaml").read_text())
        panels=json.loads(doc["data"]["mcmods.json"])["panels"]
        age=next(p for p in panels if p["title"]=="Global snapshot age")
        self.assertIn(" > 0",age["targets"][0]["expr"])
        self.assertEqual(age["fieldConfig"]["defaults"]["unit"],"s")
        self.assertEqual(age["fieldConfig"]["defaults"]["noValue"],"No sample")
        for x in self.records:
            if x["kind"]=="HorizontalPodAutoscaler" and x["metadata"]["name"]=="api":
                metrics={m["pods"]["metric"]["name"]:m["pods"]["target"]["averageValue"]
                         for m in x["spec"]["metrics"] if m["type"]=="Pods"}
                self.assertEqual(metrics,dict(mcmods_http_short_in_flight="30",mcmods_sse_connections="500"))


class ImageSmokeTest(unittest.TestCase):
    def test_readiness_deadline_precedes_initialization(self):
        git_bash = Path("C:/Program Files/Git/bin/bash.exe")
        shell = str(git_bash) if sys.platform == "win32" and git_bash.exists() else "bash"
        prefix = r"""
sleep() { :; }
openssl() { echo "dummy"; }
docker() {
  case "$1 $2" in
    "image inspect") echo "amd64 65532:65532" ;;
    "exec "*) echo "probe"; test "$attempt" = "$ready_on" ;;
    "inspect --format") echo "safe-state" ;;
    "run --rm") echo "first-image-check"; return 29 ;;
    "network rm") echo "cleanup" >&2 ;;
  esac
}
"""
        script = (common.ROOT / "release/smoke-image.sh").read_text(encoding="utf8")
        for ready_on in (60, 61):
            with self.subTest(ready_on=ready_on):
                result = subprocess.run([shell, "-s", "--", "fixture", "amd64"],
                                        input=prefix + f"ready_on={ready_on}\n" + script,
                                        capture_output=True, text=True, timeout=15)
                self.assertEqual(result.stdout.splitlines().count("probe"), 60, result.stderr)
                self.assertIn("cleanup", result.stderr)
                if ready_on == 60:
                    self.assertEqual(result.returncode, 29, result.stderr)
                    self.assertIn("first-image-check", result.stdout)
                    self.assertNotIn("timed out", result.stderr)
                else:
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn("timed out after 60 attempts", result.stderr)
                    self.assertIn("safe-state", result.stderr)
                    self.assertNotIn("first-image-check", result.stdout)
                    self.assertNotIn("dummy", result.stderr)
