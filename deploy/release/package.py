"""Combine trusted CI artifacts. Never copy Secret data into the release package."""
import argparse
import json
from pathlib import Path
import secrets
import re

from common import Cluster, pins, require, variants, digest, verify_evidence, plan_digest


def package(backend, frontend):
    require(frontend["deploymentId"] and all(re.fullmatch("[0-9a-f]{64}", frontend[k])
            for k in ("publicConfig", "staticManifest")), "Incomplete frontend provenance")
    return pins(dict(generation=backend.get("generation"), definition=backend.get("definition"),
                     maintenance=backend.get("maintenance", ""), commit=backend["commit"], api=backend["api"],
                     webCommit=frontend["commit"], web=frontend["image"],
                     frontend={k: frontend[k] for k in ("deploymentId", "publicConfig", "staticManifest")}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backend", type=Path)
    parser.add_argument("frontend", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--context", required=True)
    parser.add_argument("--environment", choices=["single-zone-nm", "multi-zone"], required=True)
    args = parser.parse_args()
    backend = json.loads(args.backend.read_text(encoding="utf8"))
    verify_evidence(backend)
    release = package(backend, json.loads(args.frontend.read_text(encoding="utf8")))
    cluster = Cluster(args, release)
    records = cluster.resources(cluster.plan())
    args.output.mkdir(mode=0o700)
    def save(name, content):
        (args.output / name).write_text(json.dumps(content, indent=2), encoding="utf8")
    plans = variants(records, cluster.zones)
    release["planSHA256"] = plan_digest(records, plans)
    save("pins.json", release)
    save("traffic.json", plans)
    save("plan.json", [x["metadata"] | {"kind": x["kind"]} for x in records])
    save("bootstrap.json", dict(apiVersion="v1", kind="List", items=[x for x in records
         if x["kind"] in ("ServiceAccount", "ConfigMap", "NetworkPolicy", "Gateway", "Service")
         or x["kind"] == "Deployment" and x["metadata"]["name"] == "edge"]))
    for action in ("freeze", "resume", "failover", "failback", "restore"):
        template = dict(context=args.context, zones=cluster.zones, changeId="", clusterUID="",
                        approval="", issuedAt=0, expiresAt=0, token=secrets.token_hex(16), fenceReceipt="")
        if action == "freeze":
            template.update(definition=release["definition"], sourceGeneration=None, target=release["api"], writeAccessRevoked=False, databaseId="", restoreDrill="", jobSecrets={},
                            postgresBackup="", walPosition="", objectVersions="", streamBackup="", keyVersion="")
        elif action == "resume":
            template.update(target=release["api"], deployments={}, writersAuthorized=False)
        else:
            if action not in plans:
                continue
            template.update(trafficSHA256=digest([action, plans[action]]), sourceGenerations={}, direction=action, domain="mcmods.cn", archiveSHA256="", capacityReport="",
                            latencyReport="", restorePoint="", sharedDataDomain=False, singleWriterVerified=False,
                            capacityPassed=False, latencyPassed=False, reconciliationPassed=False)
        save(action + ".json", template)
