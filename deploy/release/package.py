"""Combine trusted CI artifacts. Never copy Secret data into the release package."""
import argparse
import json
from pathlib import Path
import secrets
import re

from common import Cluster, GENERATION, pins, require


def package(backend, frontend):
    require(frontend["deploymentId"] and all(re.fullmatch("[0-9a-f]{64}", frontend[k])
            for k in ("publicConfig", "staticManifest")), "Incomplete frontend provenance")
    return pins(dict(generation=GENERATION, commit=backend["commit"], api=backend["api"],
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
    release = package(*(json.loads(p.read_text(encoding="utf8")) for p in (args.backend, args.frontend)))
    cluster = Cluster(args, release)
    records = cluster.resources(cluster.plan())
    args.output.mkdir(mode=0o700)
    def save(name, content):
        (args.output / name).write_text(json.dumps(content, indent=2), encoding="utf8")
    save("pins.json", release)
    save("plan.json", [x["metadata"] | {"kind": x["kind"]} for x in records])
    save("bootstrap.json", dict(apiVersion="v1", kind="List", items=[x for x in records
         if x["kind"] in ("ServiceAccount", "ConfigMap", "NetworkPolicy", "Gateway", "Service")
         or x["kind"] == "Deployment" and x["metadata"]["name"] == "edge"]))
    for action in ("freeze", "failover", "failback", "restore"):
        template = dict(context=args.context, zones=cluster.zones, changeId="", clusterUID="",
                        approval="", issuedAt=0, expiresAt=0, token=secrets.token_hex(16), fenceReceipt="")
        if action == "freeze":
            template.update(target=release["api"], writeAccessRevoked=False, databaseId="", restoreDrill="", jobSecrets={},
                            postgresBackup="", walPosition="", objectVersions="", streamBackup="", keyVersion="")
        else:
            template.update(direction=action, domain="mcmods.cn", archiveSHA256="", capacityReport="",
                            latencyReport="", restorePoint="", sharedDataDomain=False, singleWriterVerified=False,
                            capacityPassed=False, latencyPassed=False, reconciliationPassed=False)
        save(action + ".json", template)
