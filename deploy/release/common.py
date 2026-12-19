"""Render a release and talk only to the operator-selected Kubernetes context."""
import argparse
import contextlib
import hashlib
import json
from pathlib import Path
import re
import secrets
import subprocess
import time

ROOT = Path(__file__).absolute().parents[1]
GENERATION = 176
ROLES = ("worker", "api", "web", "edge")
IMAGES = {"api": "ghcr.io/mcmods-cn/mcmods-cn-backend",
          "web": "ghcr.io/mcmods-cn/mcmods-cn-frontend"}


def require(condition, message):
    if not condition:
        raise SystemExit(message)


def pins(release):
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
        if schema:
            parser.add_argument("--initialize", action="store_true", help="Install or upgrade once during a write freeze")
            parser.add_argument("--freeze-evidence", type=Path)
    args = parser.parse_args()
    return args, pins(json.loads(args.release.read_text(encoding="utf8")))


def repo_name(name):
    return IMAGES[name].removeprefix("ghcr.io/")


def verify_registry(release):
    for name in IMAGES:
        ref = release[name]
        if name == "api":
            call("gh", "attestation", "verify", "oci://" + ref, "--repo", repo_name(name),
                 "--signer-workflow", repo_name(name) + "/.github/workflows/release-container.yml",
                 "--source-digest", release["commit"])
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

    def k(self, ns, *cmd, resource=None):
        return call("kubectl", "--context", self.context, "-n", ns, *cmd,
                    stdin=json.dumps(resource) if resource is not None else None)

    def get(self, ns, kind):
        return json.loads(self.k(ns, "get", kind, "-o", "json"))

    @contextlib.contextmanager
    def lock(self):
        # All zones share one lock. A crashed controller leaves a deliberate
        # interlock until an operator has reconciled the previous Job.
        ns = self.zones[0]
        key = "mcmods-release-lock"
        owner = secrets.token_hex(16)
        self.k(ns, "create", "configmap", key, "--from-literal=owner=" + owner)
        try:
            yield
        except BaseException:
            print("Release stopped. Lock retained. Reconcile jobs, writer state and snapshots before unlocking.")
            raise
        else:
            require(self.get(ns, "configmap/" + key)["data"]["owner"] == owner, "Lock owner changed")
            self.k(ns, "delete", "configmap", key)

    def job(self, ns, name):
        source = (ROOT / "jobs" / (name + ".yaml")).read_text(encoding="utf8")
        source = source.replace(IMAGES["api"] + ":release-required", self.release["api"])
        source = source.replace("mcmods.cn/lan: zone-a", "mcmods.cn/lan: zone-" + ns[-1])
        job = json.loads(call("kubectl", "--context", self.context, "-n", ns, "create", "--dry-run=client",
                              "-o", "json", "-f", "-", stdin=source))
        require(job["spec"]["template"]["spec"]["containers"][0]["image"] == self.release["api"],
                "Unpinned job")
        job["metadata"]["name"] = name + "-" + secrets.token_hex(5)
        created = json.loads(self.k(ns, "create", "-o", "json", "-f", "-", resource=job))
        target = "job/" + created["metadata"]["name"]
        end = time.monotonic() + job["spec"]["activeDeadlineSeconds"] + 90
        while time.monotonic() < end:
            item = self.get(ns, target)
            require(item["metadata"]["uid"] == created["metadata"]["uid"], "Job replaced")
            states = {c["type"] for c in item.get("status", {}).get("conditions", []) if c["status"] == "True"}
            require(not states.intersection({"Failed", "FailureTarget"}), "Failed " + ns + "/" + target)
            if "Complete" in states:
                print(ns, target, "complete")
                return
            time.sleep(3)
        raise SystemExit("Unknown Job outcome " + target)

    def plan(self):
        raw = call("kubectl", "kustomize", str(self.overlay))
        for key, repo in IMAGES.items():
            require(repo + ":release-required" in raw, "Missing image " + key)
            raw = raw.replace(repo + ":release-required", self.release[key])
        require(":release-required" not in raw, "Unresolved image")
        return raw

    def resources(self, raw):
        # kubectl emits consecutive JSON documents for a multi-resource input.
        output = call("kubectl", "--context", self.context, "create", "--dry-run=client",
                      "-o", "json", "-f", "-", stdin=raw).strip()
        records = []
        while output:
            data, end = json.JSONDecoder().raw_decode(output)
            records.extend(data["items"] if data["kind"] == "List" else [data])
            output = output[end:].lstrip()
        require(records and {x["metadata"]["namespace"] for x in records} == set(self.zones), "Unexpected namespace")
        return records

    def frozen(self, evidence):
        require(evidence, "Maintenance requires --freeze-evidence")
        obj = json.loads(evidence.read_text(encoding="utf8"))
        require(obj.get("context") == self.context and obj.get("zones") == self.zones and
                obj.get("target") == self.release["api"] and obj.get("writeAccessRevoked") is True and
                all(obj.get(k) for k in ("postgresBackup", "walPosition", "objectVersions", "streamBackup",
                                         "keyVersion", "restoreDrill", "approval")), "Incomplete freeze evidence")
        for ns in self.zones:
            for kind in ("pods", "hpa"):
                items = self.get(ns, kind)["items"]
                for item in items:
                    component = (item["metadata"].get("labels", {}).get("app.kubernetes.io/component")
                                 if kind == "pods" else item["spec"]["scaleTargetRef"]["name"])
                    require(component not in ("api", "worker", "all", "db-initialize") or
                            item.get("status", {}).get("phase") in ("Succeeded", "Failed"),
                            "Writer or HPA still present in " + ns)
            site = json.loads(self.k(ns, "get", "httproute/site", "--ignore-not-found", "-o", "json") or "null")
            if site:
                refs = [r for rule in site["spec"]["rules"] for r in rule.get("backendRefs", [])]
                require(refs and all(r["name"] == "edge" and r["port"] == 8082 for r in refs),
                        "Maintenance route required")

    def apply(self, ns, item, dry=False):
        return self.k(ns, "apply", "--server-side", "--field-manager=mcmods-release",
                      *(["--dry-run=server"] if dry else []), "-f", "-", resource=item)

    def check_route(self, ns):
        for _ in range(40):
            route = self.get(ns, "httproute/site")
            for parent in route.get("status", {}).get("parents", []):
                if parent["parentRef"]["name"] != "public":
                    continue
                ok = {c["type"] for c in parent["conditions"] if c["status"] == "True"
                      and c.get("observedGeneration") == route["metadata"]["generation"]}
                if {"Accepted", "ResolvedRefs"} <= ok:
                    return
            time.sleep(3)
        raise SystemExit("Gateway failed to accept the current route in " + ns)

    def deploy(self, records):
        for ns in self.zones:
            resources = [x for x in records if x["metadata"]["namespace"] == ns]
            version = self.k(ns, "get", "secret/backend-runtime", "-o", "jsonpath={.metadata.resourceVersion}")
            require(version, "Missing runtime secrets")
            workloads = {}
            minimum = {x["metadata"]["name"]: x["spec"]["minReplicas"] for x in resources
                       if x["kind"] == "HorizontalPodAutoscaler"}
            for item in resources:
                if item["kind"] == "Deployment":
                    role = item["metadata"]["name"]
                    template = item["spec"]["template"]
                    annotation = template["metadata"].setdefault("annotations", {})
                    configs = [x["data"] for x in resources if x["kind"] == "ConfigMap"]
                    checksum = hashlib.sha256(json.dumps([configs, version], sort_keys=True).encode()).hexdigest()
                    annotation["mcmods.cn/config-sha256"] = checksum
                    if role in ("worker", "api"):
                        template["spec"]["containers"][0]["env"].append({"name": "APP_RELEASE", "value": self.release["commit"]})
                    workloads[role] = item
                self.apply(ns, item, dry=True)
            require(set(workloads) == set(ROLES), "Missing role")
            for item in resources:
                if item["kind"] not in ("Deployment", "HTTPRoute", "HorizontalPodAutoscaler"):
                    self.apply(ns, item)
            self.job(ns, "db-verify")
            self.job(ns, "object-check")
            for role in ROLES:
                self.apply(ns, workloads[role])
                for item in resources:
                    if item["kind"] == "HorizontalPodAutoscaler" and item["metadata"]["name"] == role:
                        self.apply(ns, item)
                self.k(ns, "rollout", "status", "deployment/" + role, "--timeout=630s")
                for _ in range(60):
                    status = self.get(ns, "deployment/" + role)
                    required = max(minimum.get(role, 1), status["spec"].get("replicas", 1))
                    if status["status"].get("availableReplicas", 0) >= required:
                        break
                    time.sleep(3)
                else:
                    raise SystemExit("Insufficient available replicas in " + ns + "/" + role)
            for item in resources:
                if item["kind"] == "HTTPRoute":
                    self.apply(ns, item)
                    self.check_route(ns)
            print(ns, self.release["commit"], "rolled out")


def rollout(rollback=False):
    args, release = arguments("Restore an earlier compatible digest pair" if rollback else "Roll out an immutable release")
    cluster = Cluster(args, release)
    raw = cluster.plan()
    print("Plan", args.context, cluster.zones, release["api"], release["web"], "verify only, no DDL")
    if args.execute:
        verify_registry(release)
        with cluster.lock():
            cluster.deploy(cluster.resources(raw))
