"""Render a release and talk only to the operator-selected Kubernetes context."""
import argparse
import contextlib
import hashlib
import ipaddress
import copy
import json
from pathlib import Path
import re
import secrets
import subprocess
import time
import yaml
from baseline import GENERATION, SOURCES, compiled
import tempfile

ROOT = Path(__file__).absolute().parents[1]
ROLES = ("worker", "api", "web", "edge")
IMAGES = {"api": "ghcr.io/mcmods-cn/mcmods-cn-backend",
          "web": "ghcr.io/mcmods-cn/mcmods-cn-frontend"}


def require(condition, message):
    if not condition:
        raise SystemExit(message)


def schema_evidence(backend):
    require(all(backend.get(k) == v for k, v in compiled().items()), "Unmatched compiled schema evidence")
    require(re.fullmatch(re.escape(IMAGES["api"]) + r"-maintenance@sha256:[0-9a-f]{64}",
                         backend.get("maintenance") or ""), "Missing maintenance pin")


def verify_evidence(backend):
    schema_evidence(backend)
    evidence = {k: backend[k] for k in ("api", "maintenance", "commit", "generation", "definition")}
    with tempfile.TemporaryDirectory() as folder:
        path = Path(folder) / "backend.json"
        path.write_bytes((json.dumps(evidence, sort_keys=True, separators=(",", ":")) + "\n").encode())
        call("gh", "attestation", "verify", str(path), "--repo", repo_name("api"),
             "--signer-workflow", repo_name("api") + "/.github/workflows/release-container.yml",
             "--source-digest", backend["commit"])


def pins(release):
    schema_evidence(release)
    require(release.get("generation") == GENERATION, "Incompatible generation. Restore a matched snapshot first.")
    for key, repo in IMAGES.items():
        require(re.fullmatch(re.escape(repo) + r"@sha256:[0-9a-f]{64}", release.get(key, "")),
                "Expected an immutable " + key + " image")
    for key in ("commit", "webCommit"):
        require(re.fullmatch("[0-9a-f]{40}", release.get(key, "")), "Missing commit pin " + key)
    return release


def arguments(description, schema=False, images=False):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("release", type=Path)
    if images:
        parser.add_argument("--registry", action="store_true", help="Check remote indexes and platform revision labels")
    else:
        parser.add_argument("--context", required=True)
        parser.add_argument("--environment", choices=["single-zone-nm", "multi-zone"], required=True)
        parser.add_argument("--execute", action="store_true", help="Apply after preflight. Default is a local plan.")
        parser.add_argument("--resume-evidence", type=Path, help="Approved resumption from zero")
        parser.add_argument("--archive", type=Path, help="Exclusive release archive path for rollout")
        parser.add_argument("--archive-sha256", help="Trusted digest of the rollback archive")
        parser.add_argument("--bindings", type=Path, help="Per-namespace immutable versioned Secret names")
        parser.add_argument("--journal", type=Path, help="Append-only local execution receipt")
        if schema:
            parser.add_argument("--initialize", action="store_true", help="Install or upgrade once during a write freeze")
            parser.add_argument("--freeze-evidence", type=Path)
    args = parser.parse_args()
    document = json.loads(args.release.read_text(encoding="utf8"))
    return args, pins(document.get("pins", document))


def repo_name(name):
    return IMAGES[name].removeprefix("ghcr.io/")


def verify_maintenance(backend):
    verify_evidence(backend)
    ref = backend["maintenance"]
    require(re.fullmatch(re.escape(IMAGES["api"]) + r"-maintenance@sha256:[0-9a-f]{64}", ref)
            and re.fullmatch(r"[0-9a-f]{40}", backend["commit"]), "Missing maintenance digest or commit")
    call("gh", "attestation", "verify", "oci://" + ref, "--repo", repo_name("api"),
         "--signer-workflow", repo_name("api") + "/.github/workflows/release-container.yml",
         "--source-digest", backend["commit"])
    index = json.loads(call("docker", "buildx", "imagetools", "inspect", "--raw", ref))
    require(sorted(m["platform"]["architecture"] for m in index["manifests"]
                   if m.get("platform", {}).get("os") == "linux") == ["amd64", "arm64"], "Missing platform")
    return ref


def verify_registry(release):
    verify_evidence(release)
    for name in IMAGES:
        ref = release[name]
        call("gh", "attestation", "verify", "oci://" + ref, "--repo", repo_name(name),
             "--signer-workflow", repo_name(name) + "/.github/workflows/release-container.yml",
             "--source-digest", release["commit" if name == "api" else "webCommit"])
        index = json.loads(subprocess.check_output(["docker", "buildx", "imagetools", "inspect", "--raw", ref]))
        platforms = {entry.get("platform", {}).get("architecture"): entry["digest"]
                     for entry in index["manifests"] if entry.get("platform", {}).get("os") == "linux"}
        require({"amd64", "arm64"} <= platforms.keys(), "Missing Linux platform")
        for arch in ("amd64", "arm64"):
            image = IMAGES[name] + "@" + platforms[arch]
            config = json.loads(subprocess.check_output(
                ["docker", "buildx", "imagetools", "inspect", "--format", "{{json .Image}}", image]))
            expected = release["commit" if name == "api" else "webCommit"]
            require(config["config"]["Labels"]["org.opencontainers.image.revision"] == expected,
                    "Image commit mismatch for " + name + "/" + arch)


def call(*cmd, stdin=None):
    return subprocess.run(cmd, input=stdin, text=True, encoding="utf8", check=True,
                          stdout=subprocess.PIPE, timeout=750).stdout


class Cluster:
    def __init__(self, args, release):
        self.context = args.context
        self.zones = ["mcmods-a"] + (["mcmods-b"] if args.environment == "multi-zone" else [])
        self.overlay = ROOT / "overlays" / args.environment
        self.release = release
        self.resume = getattr(args, "resume_evidence", None)
        self.owner = None
        self.traffic = None
        self.inventory = {}
        self.journal = getattr(args, "journal", None)
        self.bindings = json.loads(args.bindings.read_text(encoding="utf8")) if getattr(args, "bindings", None) else {}
        self.secrets = {}
        self.jobs = {}
        self.records = []

    def k(self, ns, *cmd, resource=None):
        return call("kubectl", "--context", self.context, "-n", ns, *cmd,
                    stdin=json.dumps(resource) if resource is not None else None)

    def get(self, ns, kind):
        return json.loads(self.k(ns, "get", kind, "-o", "json"))

    def record(self, ns, obj, state):
        m = obj["metadata"]
        receipt = dict(namespace=ns, kind=obj["kind"], name=m["name"], uid=m["uid"],
                       version=m["resourceVersion"], state=state, at=int(time.time()), owner=self.owner)
        print(json.dumps(receipt))
        if self.journal:
            with self.journal.open("a", encoding="utf8") as f:
                f.write(json.dumps(receipt) + "\n")

    def guard(self):
        require(self.owner and self.get(self.zones[0], "configmap/mcmods-release-lock")["data"]["owner"] == self.owner,
                "Release lock lost")

    @contextlib.contextmanager
    def lock(self):
        ns, key = self.zones[0], "mcmods-release-lock"
        lock = json.loads(self.k(ns, "get", "configmap/" + key, "--ignore-not-found", "-o", "json") or "null")
        self.owner = secrets.token_hex(16)
        if lock:
            require(lock["data"]["owner"] == "idle", "Cluster is locked")
            lock["data"]["owner"] = self.owner
            self.k(ns, "replace", "-f", "-", resource=lock)
        else:
            self.k(ns, "create", "configmap", key, "--from-literal=owner=" + self.owner)
        try:
            self.guard()
            yield
            current = self.get(ns, "configmap/" + key)
            require(current["data"]["owner"] == self.owner, "Release lock lost")
            current["data"]["owner"] = "idle"
            self.k(ns, "replace", "-f", "-", resource=current)
        except BaseException:
            print("Stopped. Reconcile job UIDs, writer state and snapshots before releasing the lock.")
            raise
        finally:
            self.owner = None

    def job_plan(self, ns, name):
        source = (ROOT / "jobs" / (name + ".yaml")).read_text(encoding="utf8")
        source = source.replace(IMAGES["api"] + ":release-required", self.release["api"])
        job = yaml.safe_load(source.replace("mcmods.cn/lan: zone-a", "mcmods.cn/lan: zone-" + ns[-1]))
        job["metadata"].update(namespace=ns, name=name + "-" + secrets.token_hex(5))
        self.bind(ns, job)
        return job

    def job(self, ns, name):
        job = copy.deepcopy(self.jobs.get(ns + "/" + name) or self.job_plan(ns, name))
        job["metadata"]["name"] = name + "-" + secrets.token_hex(5)
        if name == "db-initialize":
            job["spec"]["template"]["spec"]["containers"][0]["args"].extend(
                ["-source-generation", str(self.source_generation)])
        self.recheck()
        require(job["spec"]["template"]["spec"]["containers"][0]["image"] == self.release["api"], "Unpinned job")
        self.guard()
        created = json.loads(self.k(ns, "create", "-o", "json", "-f", "-", resource=job))
        self.record(ns, created, "started")
        target = "job/" + created["metadata"]["name"]
        end = time.monotonic() + job["spec"]["activeDeadlineSeconds"] + 90
        while time.monotonic() < end:
            self.guard()
            item = self.get(ns, target)
            require(item["metadata"]["uid"] == created["metadata"]["uid"], "Job replaced")
            states = {c["type"] for c in item.get("status", {}).get("conditions", []) if c["status"] == "True"}
            require(not states.intersection({"Failed", "FailureTarget"}), "Failed " + ns + "/" + target)
            if "Complete" in states:
                self.record(ns, item, "complete")
                return
            time.sleep(3)
        raise SystemExit("Unknown Job outcome " + target)

    def verify_plan(self, records):
        # Bind render output, job sources and both traffic directions to packaging.
        plans = variants(records, self.zones)
        expected = self.release.get("planSHA256")
        require(expected and expected == plan_digest(records, plans), "Release bundle changed since packaging")
        self.traffic = plans

    def plan(self):
        raw = call("kubectl", "kustomize", str(self.overlay))
        for key, repo in IMAGES.items():
            require(repo + ":release-required" in raw, "Missing image " + key)
            raw = raw.replace(repo + ":release-required", self.release[key])
        require(":release-required" not in raw, "Unresolved image")
        return raw

    def resources(self, raw):
        records = list(yaml.safe_load_all(raw))
        require(records and {x["metadata"]["namespace"] for x in records} == set(self.zones), "Unexpected namespace")
        for item in records:
            if identity(item).endswith("/configmap/edge-config"):
                zone = item["metadata"]["namespace"]
                conf = item["data"]["nginx.conf"]
                require(conf.count("listen 8081;") == 1, "Unexpected edge listener")
                item["data"]["nginx.conf"] = conf.replace("listen 8081;",
                    f"listen 8081;\n    proxy_hide_header X-Mcmods-Probe-Zone;\n    add_header X-Mcmods-Probe-Zone {zone} always;")
        return records

    def identity(self):
        return self.get(self.zones[0], "namespace/kube-system")["metadata"]["uid"]

    def receipt(self, proof, purpose):
        token = proof.get("token", "")
        require(re.fullmatch("[a-f0-9]{32}", token), "Invalid operation token")
        # This namespace is writable only by the external approval/fencing authority.
        receipt = self.get("mcmods-approvals", "configmap/" + purpose + "-" + token)
        now = time.time()
        require(receipt.get("immutable") is True and receipt["data"]["sha256"] == digest(proof)
                and proof.get("clusterUID") == self.identity() and proof.get("zones") == self.zones
                and proof.get("changeId") and 0 <= now - proof.get("issuedAt", 0) <= 300
                and now < proof.get("expiresAt", 0) <= proof["issuedAt"] + 300, "Invalid or stale approval")

    def consume(self, proof):
        self.guard()
        self.k(self.zones[0], "create", "configmap", "used-" + proof["token"],
               "--from-literal=sha256=" + digest(proof))

    def frozen(self, evidence):
        require(evidence, "Maintenance requires --freeze-evidence")
        obj = json.loads(evidence.read_text(encoding="utf8"))
        require(obj.get("context") == self.context and obj.get("target") == self.release["api"]
                and obj.get("writeAccessRevoked") is True and all(obj.get(k) for k in
                ("postgresBackup", "walPosition", "objectVersions", "streamBackup", "keyVersion",
                 "restoreDrill", "approval", "databaseId", "fenceReceipt")), "Incomplete freeze evidence")
        require(obj.get("definition") == self.release["definition"]
                and obj.get("sourceGeneration") in [0, GENERATION, *SOURCES], "Unapproved schema transition")
        self.receipt(obj, "freeze")
        for ns in self.zones:
            identity = self.get(ns, "configmap/database-identity")
            require(identity.get("immutable") is True and identity["data"]["id"] == obj["databaseId"]
                    and identity["data"].get("generation") == str(obj["sourceGeneration"]),
                    "Wrong database")
            for kind in ("deployments", "statefulsets", "replicasets", "daemonsets", "jobs", "cronjobs", "pods", "hpa"):
                for item in self.get(ns, kind)["items"]:
                    spec, meta = item.get("spec", {}), item["metadata"]
                    labels = spec.get("template", {}).get("metadata", {}).get("labels", meta.get("labels", {}))
                    component = labels.get("app.kubernetes.io/component", meta["name"])
                    if kind == "jobs":
                        done = any(c["type"] in ("Complete", "Failed") and c["status"] == "True"
                                   for c in item.get("status", {}).get("conditions", []))
                    elif kind == "cronjobs":
                        done = spec.get("suspend") is True and not item.get("status", {}).get("active")
                    elif kind == "hpa":
                        done = spec["scaleTargetRef"]["name"] in ("web", "edge")
                    elif component in ("web", "edge"):
                        continue
                    elif kind == "pods":
                        done = item.get("status", {}).get("phase") in ("Succeeded", "Failed")
                    else:
                        done = spec.get("replicas", 1) == 0 and not item.get("status", {}).get("replicas")
                    require(done, "Potential writer in " + ns + "/" + meta["name"])
            site = self.get(ns, "httproute/site")
            rules = site["spec"]["rules"]
            require(len(rules) == 1 and not rules[0].get("matches") and not rules[0].get("filters")
                    and len(rules[0].get("backendRefs", [])) == 1, "Maintenance route required")
            ref = rules[0]["backendRefs"][0]
            require(ref["name"] == "edge" and ref["port"] == 8082 and ref.get("namespace", ns) == ns
                    and ref.get("kind", "Service") == "Service" and not ref.get("filters"), "Maintenance route required")
            require(accepted(site), "Maintenance route not accepted")
        require(obj.get("jobSecrets") == self.secrets and self.secrets, "Unapproved migration Secret versions")
        self.recheck()
        self.receipt(obj, "freeze")
        self.consume(obj)
        self.source_generation = obj["sourceGeneration"]

    def apply(self, ns, item, dry=False):
        if not dry:
            self.guard()
        result = self.k(ns, "apply", "--server-side", "--field-manager=mcmods-release",
                        *(["--dry-run=server"] if dry else []), "-o", "json", "-f", "-", resource=item)
        if not dry:
            self.record(ns, json.loads(result), "applied")
        return json.loads(result) if result else item

    def check_route(self, ns):
        for _ in range(40):
            route = self.get(ns, "httproute/site")
            if accepted(route):
                return
            time.sleep(3)
        raise SystemExit("Gateway failed to accept the current route in " + ns)

    def secret_version(self, ns, name):
        # Project metadata only. Secret material must never enter a release receipt.
        info = self.k(ns, "get", "secret/" + name, "-o",
                      "jsonpath={.metadata.uid} {.metadata.resourceVersion} {.immutable}").split()
        require(len(info) == 3 and info[2] == "true", "Need immutable Secret " + ns + "/" + name)
        return info[:2]

    def bind(self, ns, item):
        for kind, ref in references(item["spec"]["template"]["spec"]):
            if kind == "secret":
                name = ref["name"]
                value = self.bindings.get(ns, {}).get(name, name)
                require(value == name or re.fullmatch(re.escape(name) + r"-[a-z0-9-]+", value),
                        "Secret binding cannot change role")
                ref["name"] = value

    def inspect(self, records, archived=False):
        self.records = records
        self.secrets = {}
        require({x["metadata"]["namespace"] for x in records} == set(self.zones), "Namespace mismatch")
        for ns in self.zones:
            resources = [x for x in records if x["metadata"]["namespace"] == ns]
            check_game_egress(resources)
            if not archived:
                for cm in resources:
                    if cm["kind"] == "ConfigMap" and cm["metadata"]["name"] == "backend-config":
                        cm["immutable"] = True
                        cm["metadata"]["name"] += "-" + digest(cm["data"])[:20]
            configs = {x["metadata"]["name"]: x["data"] for x in resources if x["kind"] == "ConfigMap"}
            roles = {x["metadata"]["name"]: x for x in resources if x["kind"] == "Deployment"}
            require(set(roles) == set(ROLES), "Missing role")
            for name in ("db-verify", "object-check"):
                if not archived:
                    self.jobs[ns + "/" + name] = self.job_plan(ns, name)
            jobs = [self.jobs[ns + "/" + x] for x in ("db-verify", "object-check")]
            for item in list(roles.values()) + jobs:
                if not archived and item["kind"] == "Deployment":
                    self.bind(ns, item)
                template = item["spec"]["template"]
                refs = {}
                for kind, ref in references(template["spec"]):
                    if kind == "config" and ref["name"] == "backend-config":
                        ref["name"] = next(n for n in configs if n.startswith("backend-config-"))
                    name = ref["name"]
                    if kind == "secret":
                        key = ns + "/" + name
                        version = self.secret_version(ns, name)
                        require(self.secrets.setdefault(key, version) == version, "Secret changed during plan")
                        refs[key] = version
                    else:
                        refs["config/" + name] = configs[name]
                role = item["metadata"]["name"]
                if role in ("api", "worker", "web"):
                    c = template["spec"]["containers"][0]
                    require(c["image"] == self.release["web" if role == "web" else "api"], "Image mismatch")
                    if role != "web" and not archived:
                        c["env"].append({"name": "APP_RELEASE", "value": self.release["commit"]})
                annotations = template["metadata"].setdefault("annotations", {})
                if archived:
                    require(annotations["mcmods.cn/config-sha256"] == digest(refs), "Archive dependency mismatch")
                annotations["mcmods.cn/config-sha256"] = digest(refs)
                annotations["mcmods.cn/secret-versions"] = json.dumps(
                    {k: v for k, v in refs.items() if not k.startswith("config/")}, sort_keys=True)
            for job in jobs:
                attempt = copy.deepcopy(job)
                attempt["metadata"]["name"] += "-check-" + secrets.token_hex(3)
                self.k(ns, "create", "--dry-run=server", "-f", "-", resource=attempt)
            for item in resources:
                if item["kind"] not in ("HTTPRoute", "ReferenceGrant"):
                    item["metadata"].setdefault("labels", {})["mcmods.cn/owner"] = "release"
                    self.apply(ns, item, dry=True)
        self.recheck()

    def recheck(self):
        for key, expected in self.secrets.items():
            require(self.secret_version(*key.split("/")) == expected, "Secret drift " + key)

    def check_configs(self, staged=False):
        for obj in self.records:
            if obj["kind"] == "ConfigMap" and (not staged or obj.get("immutable")):
                m = obj["metadata"]
                live = self.get(m["namespace"], "configmap/" + m["name"])
                require(live.get("data") == obj.get("data") and live.get("binaryData") == obj.get("binaryData"),
                        "ConfigMap drift " + m["name"])

    def archive(self):
        if self.traffic is None:
            self.traffic = variants(self.records, self.zones)
        return dict(format=2, traffic=self.traffic, pins=self.release, context=self.context, clusterUID=self.identity(),
                    zones=self.zones, secrets=self.secrets, records=self.records, jobs=self.jobs)

    def deploy(self, records, archive=None, destination=None):
        if archive:
            require(archive["clusterUID"] == self.identity(), "Wrong cluster")
            records = copy.deepcopy(records)
            self.jobs = copy.deepcopy(archive["jobs"])
            self.traffic = archive["traffic"]
        elif self.release.get("planSHA256"):
            self.verify_plan(records)
        else:
            self.traffic = None
        self.inspect(records, archived=bool(archive))
        bundle = self.archive()
        if archive:
            require(bundle == archive, "Rollback identity or Secret drift")
        if destination:
            with destination.open("x", encoding="utf8") as f:
                json.dump(bundle, f, indent=2, sort_keys=True)
            print("Archive SHA256", hashlib.sha256(destination.read_bytes()).hexdigest())
        with self.lock():
            self.recheck()
            managed = {identity(x): x for x in records if x["kind"] not in ("HTTPRoute", "ReferenceGrant")}
            state = self.get(self.zones[0], "configmap/mcmods-release-lock")["data"]
            old = json.loads(state.get("inventory", "{}"))
            if archive:
                require(digest(bundle) in json.loads(state.get("accepted", "[]")), "Archive never accepted")
            stale = self.retirements(old, managed)
            for item in managed.values():
                if item.get("immutable"):
                    self.apply(item["metadata"]["namespace"], item)
            for ns in self.zones:
                self.recheck()
                self.check_configs(staged=True)
                self.job(ns, "db-verify")
                self.job(ns, "object-check")
            zero = {}
            for ns in self.zones:
                for dep in self.get(ns, "deployments")["items"]:
                    role = dep["metadata"]["name"]
                    if role in ("api", "worker") and dep["spec"].get("replicas") == 0:
                        zero[ns + "/" + role] = dep["metadata"]["uid"]
            if zero:
                require(self.resume, "Supply fresh --resume-evidence after verification")
                proof = json.loads(self.resume.read_text(encoding="utf8"))
                require(proof.get("writersAuthorized") is True and proof.get("target") == self.release["api"]
                        and proof.get("deployments") == zero and proof.get("context") == self.context,
                        "Writer resumption scope mismatch")
                self.receipt(proof, "resume")
                self.consume(proof)
            for item in managed.values():
                if not item.get("immutable") and item["kind"] not in ("Deployment", "HorizontalPodAutoscaler"):
                    self.apply(item["metadata"]["namespace"], item)
            for item in stale:
                if item["kind"] == "HorizontalPodAutoscaler":
                    self.retire(item)
            for ns in self.zones:
                index = {(x["kind"], x["metadata"]["name"]): x for x in records if x["metadata"]["namespace"] == ns}
                for role in ROLES:
                    self.recheck()
                    self.check_configs()
                    desired = index["Deployment", role]
                    self.apply(ns, desired)
                    hpa = index.get(("HorizontalPodAutoscaler", role))
                    if hpa:
                        dep = self.get(ns, "deployment/" + role)
                        if dep["spec"].get("replicas") == 0:
                            require(zero.get(ns + "/" + role) == dep["metadata"]["uid"], "Unapproved zero scale")
                            self.guard()
                            self.k(ns, "scale", "deployment/" + role, "--current-replicas=0",
                                   "--resource-version=" + dep["metadata"]["resourceVersion"],
                                   "--replicas=" + str(hpa["spec"]["minReplicas"]))
                            self.record(ns, self.get(ns, "deployment/" + role), "resumed")
                        self.apply(ns, hpa)
                    self.k(ns, "rollout", "status", "deployment/" + role, "--timeout=630s")
                    for _ in range(60):
                        self.guard()
                        status = self.get(ns, "deployment/" + role)
                        if hpa and not scaling(self.get(ns, "horizontalpodautoscaler/" + role)):
                            time.sleep(3)
                            continue
                        if ready(status, hpa["spec"]["minReplicas"] if hpa else desired["spec"]["replicas"],
                                 desired["spec"]["template"]):
                            break
                        time.sleep(3)
                    else:
                        raise SystemExit("Insufficient updated replicas in " + ns + "/" + role)
            self.recheck()
            self.check_configs()
            from traffic import capacity
            for ns in self.zones:
                capacity(self, ns, bundle)
            for item in stale:
                if item["kind"] != "HorizontalPodAutoscaler":
                    self.retire(item)
            self.guard()
            lock = self.get(self.zones[0], "configmap/mcmods-release-lock")
            inventory = {key: self.get(*key.split("/", 1))["metadata"]["uid"] for key in managed}
            accepted_bundles = json.loads(state.get("accepted", "[]"))
            lock["data"].update(inventory=json.dumps(inventory), current=digest(bundle),
                                accepted=json.dumps(list(dict.fromkeys(accepted_bundles + [digest(bundle)]))[-64:]))
            self.k(self.zones[0], "replace", "-f", "-", resource=lock)
            print("All zones ready. Site routes unchanged. Traffic requires separate approval.")


    def retirements(self, old, managed):
        stale = []
        for key, uid in old.items():
            ns, target = key.split("/", 1)
            require(ns in self.zones, "Foreign inventory")
            raw = self.k(ns, "get", target, "--ignore-not-found", "-o", "json")
            if not raw and target.startswith("horizontalpodautoscaler/"):
                continue  # removed during an approved write freeze
            require(raw, "Missing release object " + key)
            item = json.loads(raw)
            meta = item["metadata"]
            require(identity(item) == key and meta["uid"] == uid and
                    meta["labels"].get("mcmods.cn/owner") == "release", "Ownership drift " + key)
            if key not in managed:
                require(item["kind"] in RETIRABLE, "Unreviewed removal " + key)
                stale.append(item)
        return stale

    def retire(self, item):
        self.guard()
        meta = item["metadata"]
        ns = meta["namespace"]
        group, plural = RETIRABLE[item["kind"]]
        path = f"{group}/namespaces/{ns}/{plural}/{meta['name']}"
        self.k(ns, "delete", "--raw", path, "-f", "-", resource=dict(
            apiVersion="v1", kind="DeleteOptions", preconditions=dict(uid=meta["uid"])))
        self.record(ns, item, "retired")
        self.k(ns, "wait", "--for=delete", plural + "/" + meta["name"], "--timeout=90s")


RETIRABLE = {"NetworkPolicy": ("/apis/networking.k8s.io/v1", "networkpolicies"),
             "ConfigMap": ("/api/v1", "configmaps"),
             "HorizontalPodAutoscaler": ("/apis/autoscaling/v2", "horizontalpodautoscalers"),
             "PodDisruptionBudget": ("/apis/policy/v1", "poddisruptionbudgets")}


def identity(item):
    return item["metadata"]["namespace"] + "/" + item["kind"].lower() + "/" + item["metadata"]["name"]


def scaling(hpa):
    return any(c["type"] == "ScalingActive" and c["status"] == "True"
               for c in hpa.get("status", {}).get("conditions", []))


def plan_digest(records, plans):
    jobs = {name: yaml.safe_load((ROOT / "jobs" / (name + ".yaml")).read_text(encoding="utf8"))
            for name in ("db-verify", "db-initialize", "object-check")}
    return digest(dict(records=records, traffic=plans, jobs=jobs))


def variants(records, zones):
    routes = [x for x in records if x["kind"] == "HTTPRoute" and x["metadata"]["name"] == "site"]
    require(len(routes) == len(zones), "Missing site")
    plans = {"restore": routes}
    if len(zones) == 2:
        fail = list(yaml.safe_load_all(call("kubectl", "kustomize", str(ROOT / "overlays/failover-a-to-b"))))
        plans["failover"] = [x for x in fail if x["kind"] == "ReferenceGrant"] + [
            x for x in fail if identity(x) == "mcmods-a/httproute/site"]
        require(len(plans["failover"]) == 2, "Missing grant or failover route")
        plans["failback"] = [x for x in routes if x["metadata"]["namespace"] == "mcmods-a"]
    return plans


def check_game_egress(resources):
    policies = [x["spec"] for x in resources if x["kind"] == "NetworkPolicy" and x["metadata"]["name"] == "backend"]
    require(len(policies) == 1, "Missing backend egress policy")
    blocks = []
    for rule in policies[0]["egress"]:
        if not any(p["port"] == 25565 for p in rule.get("ports", [])):
            continue
        require(rule["ports"] == [{"protocol": "TCP", "port": 25565}], "Unexpected probe port")
        for peer in rule["to"]:
            block = peer["ipBlock"]
            blocks.append((ipaddress.ip_network(block["cidr"]),
                           [ipaddress.ip_network(x) for x in block.get("except", [])]))
    def allows(address):
        ip = ipaddress.ip_address(address)
        return any(ip in net and not any(ip in denied for denied in exceptions) for net, exceptions in blocks)
    require(all(map(allows, ("8.8.8.8", "2606:4700:4700::1111"))) and not any(map(allows, (
        "127.0.0.1", "10.90.0.1", "172.16.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1",
        "::1", "fe80::1", "fd00::1", "2002::1", "2001:db8::1", "::ffff:127.0.0.1"))),
        "Expected public-only game probe policy")


def references(obj):
    if isinstance(obj, list):
        for value in obj:
            yield from references(value)
    elif isinstance(obj, dict):
        for key, value in obj.items():
            if key in ("secretRef", "secretKeyRef", "secret", "configMap", "configMapRef", "configMapKeyRef"):
                if key == "secret" and "secretName" in value:
                    # Secret volume names use secretName instead of name.
                    ref = {"name": value["secretName"]}
                    yield "secret", ref
                    value["secretName"] = ref["name"]
                else:
                    yield ("secret" if key.startswith("secret") else "config"), value
            else:
                yield from references(value)


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def accepted(route):
    for parent in route.get("status", {}).get("parents", []):
        ref = parent["parentRef"]
        if (ref["name"] != "public" or ref.get("sectionName") != "https"
                or ref.get("namespace", route["metadata"].get("namespace")) != route["metadata"].get("namespace")):
            continue
        ok = {c["type"] for c in parent["conditions"] if c["status"] == "True"
              and c.get("observedGeneration") == route["metadata"]["generation"]}
        if {"Accepted", "ResolvedRefs"} <= ok:
            return True
    return False


def ready(deployment, minimum, template):
    status = deployment.get("status", {})
    n = deployment["spec"].get("replicas", 1)
    actual = deployment["spec"]["template"]
    key = "mcmods.cn/config-sha256"
    return (n >= max(minimum, 1) and status.get("observedGeneration") == deployment["metadata"]["generation"]
            and all(status.get(k) == n for k in ("updatedReplicas", "readyReplicas", "availableReplicas", "replicas"))
            and actual["spec"]["containers"][0]["image"] == template["spec"]["containers"][0]["image"]
            and actual["metadata"].get("annotations", {}).get(key) == template["metadata"]["annotations"][key])


def read_archive(path, checksum, cluster):
    raw = path.read_bytes()
    require(checksum and hashlib.sha256(raw).hexdigest() == checksum, "Expected trusted --archive-sha256")
    bundle = json.loads(raw)
    require(bundle.get("format") == 2 and bundle.get("zones") == cluster.zones and
            bundle.get("context") == cluster.context and bundle["pins"] == cluster.release,
            "Archive scope mismatch")
    return bundle


def rollout(rollback=False):
    args, release = arguments("Restore a compatible archive" if rollback else "Roll out an immutable release")
    cluster = Cluster(args, release)
    archive = None
    if rollback:
        require(not args.bindings, "Rollback uses archived Secret bindings")
        archive = read_archive(args.release, args.archive_sha256, cluster)
        records = archive["records"]
    else:
        records = cluster.resources(cluster.plan())
    print("Plan", args.context, cluster.zones, release["api"], release["web"], "no DDL or traffic changes")
    for obj in records:
        if obj["kind"] == "Deployment":
            ns, role = obj["metadata"]["namespace"], obj["metadata"]["name"]
            template = obj["spec"]["template"]
            if rollback:
                old = cluster.get(ns, "deployment/" + role)["spec"]["template"]
                for t in (old, template):
                    print(ns, role, t["spec"]["containers"][0]["image"],
                          t["metadata"].get("annotations", {}).get("mcmods.cn/config-sha256"),
                          t["metadata"].get("annotations", {}).get("mcmods.cn/secret-versions"))
    if args.execute:
        require(rollback or args.archive, "Specify --archive for reproducible rollback")
        require(args.journal, "Specify --journal for UID receipts")
        require(release.get("planSHA256"), "Use the packaged release pins")
        verify_registry(release)
        cluster.deploy(records, archive, None if rollback else args.archive)
