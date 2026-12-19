"""Explicit maintenance and A-to-B route changes. Does not move or grant DB write authority."""
import argparse
import json
from pathlib import Path
import time

from common import Cluster, ROOT, call, require


def validate(proof, context, direction, now):
    require(proof.get("context") == context and proof.get("direction") == direction and
            0 <= now - proof.get("issuedAt", 0) <= 300, "Missing, expired or mismatched approval")
    require(all(proof.get(key) for key in ("domain", "fenceReceipt", "capacityReport",
                                         "latencyReport", "restorePoint", "approval")),
            "Missing failover evidence")
    require(all(proof.get(key) is True for key in ("sharedDataDomain", "singleWriterVerified",
                "capacityPassed", "latencyPassed", "reconciliationPassed")), "Failover gates not met")


def switch(args):
    cluster = Cluster(args, {})
    target = "mcmods-b" if args.mode == "failover" else "mcmods-a"
    overlay = ROOT / "overlays" / ("failover-a-to-b" if args.mode == "failover" else args.environment)
    rendered = call("kubectl", "kustomize", str(overlay))
    print("Traffic plan", args.context, args.mode, cluster.zones)
    if args.mode != "maintenance":
        require(args.environment == "multi-zone" and args.evidence, "Multi-zone approval required")
        proof = json.loads(args.evidence.read_text(encoding="utf8"))
        validate(proof, args.context, args.mode, time.time())
    if not args.execute:
        return
    with cluster.lock():
        objects = cluster.resources(rendered)
        if args.mode != "maintenance":
            require(cluster.get("mcmods-a", "configmap/traffic-domain")["data"]["domain"] == proof["domain"],
                    "Unexpected domain")
            for name in ("edge", "web", "api", "worker"):
                dep = cluster.get(target, "deployment/" + name)
                require(dep["status"].get("availableReplicas", 0) >= max(1, dep["spec"]["replicas"]),
                        "Insufficient destination capacity for " + name)
            validate(proof, args.context, args.mode, time.time())
        for item in objects:
            if item["kind"] == "ReferenceGrant" and args.mode == "failover":
                cluster.apply("mcmods-b", item)
        for item in objects:
            ns = item["metadata"]["namespace"]
            if item["kind"] != "HTTPRoute" or item["metadata"]["name"] != "site":
                continue
            if args.mode == "maintenance":
                item["spec"]["rules"] = [{"backendRefs": [{"name": "edge", "port": 8082}]}]
            elif ns != "mcmods-a":
                continue
            cluster.apply(ns, item, dry=True)
            cluster.apply(ns, item)
            cluster.check_route(ns)
        if args.mode == "failback":
            cluster.k("mcmods-b", "delete", "referencegrant/a-to-b", "--ignore-not-found")


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("mode", choices=["maintenance", "failover", "failback"])
    p.add_argument("--context", required=True)
    p.add_argument("--environment", choices=["single-zone-nm", "multi-zone"], required=True)
    p.add_argument("--evidence", type=Path)
    p.add_argument("--execute", action="store_true")
    switch(p.parse_args())
