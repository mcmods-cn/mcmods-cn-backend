"""Read-only evidence for recovery and cross-zone key retirement. Never unlock or rotate."""
import argparse
import json
from pathlib import Path
import time

from common import Cluster, ROLES, read_archive, ready, require, pins, references


def review(cluster, archive, journal, dependencies):
    require(cluster.identity() == archive["clusterUID"], "Wrong cluster")
    unresolved = []
    cluster.secrets = archive["secrets"]
    cluster.records = archive["records"]
    cluster.recheck()
    cluster.check_configs()
    lock = cluster.get(cluster.zones[0], "configmap/mcmods-release-lock")["data"]["owner"]
    if lock != "idle":
        unresolved.append("lock still held by " + lock)
    if journal:
        last = {}
        for line in journal.read_text(encoding="utf8").splitlines():
            entry = json.loads(line)
            require(entry["namespace"] in cluster.zones, "Wrong journal scope")
            last[entry["namespace"], entry["kind"], entry["name"]] = entry
        for (ns, kind, name), entry in last.items():
            obj = cluster.get(ns, kind.lower() + "/" + name)
            current = obj["metadata"]
            matched = current["uid"] == entry["uid"]
            print(ns, kind, name, "UID", current["uid"], "same-version", current["resourceVersion"] == entry["version"])
            if not matched or kind == "Job" and not any(c["type"] == "Complete" and c["status"] == "True"
                    for c in obj.get("status", {}).get("conditions", [])):
                unresolved.append("Reconcile " + ns + "/" + name)
    for ns in cluster.zones:
        targets = {(x["kind"], x["metadata"]["name"]): x for x in archive["records"]
                   if x["metadata"]["namespace"] == ns}
        running = cluster.get(ns, "pods")["items"]
        for role in ROLES:
            expected = targets["Deployment", role]["spec"]
            template = expected["template"]
            versions = json.loads(template["metadata"]["annotations"]["mcmods.cn/secret-versions"])
            live = cluster.get(ns, "deployment/" + role)
            minimum = targets.get(("HorizontalPodAutoscaler", role), {}).get("spec", {}).get(
                "minReplicas", expected.get("replicas", 1))
            print(ns, role, "expected", json.dumps(versions, sort_keys=True))
            if not ready(live, minimum, template):
                unresolved.append(ns + "/" + role + " rollout incomplete")
            members = [p for p in running if p["metadata"].get("labels", {}).get("app.kubernetes.io/component") == role
                       and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")]
            if len(members) != live["spec"]["replicas"]:
                unresolved.append(ns + "/" + role + " extra or missing pods")
            for p in members:
                m = p["metadata"]
                actual = json.loads(m.get("annotations", {}).get("mcmods.cn/secret-versions", "{}"))
                used = {ns + "/" + r["name"] for k, r in references(p["spec"]) if k == "secret"}
                print(ns, role, m["name"], "secrets", json.dumps(actual, sort_keys=True))
                if (m.get("deletionTimestamp") or actual != versions or used != set(versions)
                        or not any(c["type"] == "Ready" and c["status"] == "True"
                                   for c in p["status"].get("conditions", []))):
                    unresolved.append("Undrained or mismatched " + ns + "/" + m["name"])
        for p in running:
            if (p["metadata"].get("labels", {}).get("app.kubernetes.io/component") not in ROLES
                    and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")):
                unresolved.append("Check additional writer " + ns + "/" + p["metadata"]["name"])
    for key in ("oldSessions", "delegations", "challenges", "forms", "rateLimits", "fingerprints",
                "permanentRestrictions", "previousCiphertexts", "externalWriters"):
        value = dependencies.get(key)
        if type(value) is not int or value != 0:
            unresolved.append(key + "=" + str(value))
    if not (dependencies.get("clusterUID") == archive["clusterUID"] and dependencies.get("changeId")
            and dependencies.get("secretVersions") == archive["secrets"]
            and 0 <= time.time() - dependencies.get("observedAt", 0) <= 300):
        unresolved.append("Missing or stale operator evidence")
    return unresolved


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--archive-sha256", required=True)
    parser.add_argument("--context", required=True)
    parser.add_argument("--environment", choices=["single-zone-nm", "multi-zone"], required=True)
    parser.add_argument("--journal", type=Path)
    parser.add_argument("--dependencies", type=Path)
    args = parser.parse_args()
    cluster = Cluster(args, pins(json.loads(args.archive.read_text(encoding="utf8"))["pins"]))
    bundle = read_archive(args.archive, args.archive_sha256, cluster)
    evidence = json.loads(args.dependencies.read_text(encoding="utf8")) if args.dependencies else {}
    blockers = review(cluster, bundle, args.journal, evidence)
    print(json.dumps(dict(unresolved=blockers, manualApprovalRequired=True)))
    raise SystemExit(int(bool(blockers)))
