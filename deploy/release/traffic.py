"""Explicit maintenance and A-to-B route changes. Does not move or grant DB write authority."""
import argparse
import hashlib
import http.client
import ssl
import socket
import copy
import json
from pathlib import Path
import time

from common import Cluster, ROOT, ROLES, call, ready, require, pins, digest, scaling


def validate(proof, context, direction, now):
    require(proof.get("context") == context and proof.get("direction") == direction and
            0 <= now - proof.get("issuedAt", 0) <= 300, "Missing, expired or mismatched approval")
    require(all(proof.get(key) for key in ("domain", "fenceReceipt", "capacityReport",
                                         "latencyReport", "restorePoint", "approval")),
            "Missing failover evidence")
    require(all(proof.get(key) is True for key in ("sharedDataDomain", "singleWriterVerified",
                "capacityPassed", "latencyPassed", "reconciliationPassed")), "Failover gates not met")


def capacity(cluster, target, archive):
    objects = {(x["kind"], x["metadata"]["name"]): x for x in archive["records"]
               if x["metadata"]["namespace"] == target}
    pods = {p["metadata"]["uid"]: p for p in cluster.get(target, "pods")["items"]}
    for role in ROLES:
        desired = objects["Deployment", role]["spec"]
        template = desired["template"]
        minimum = objects.get(("HorizontalPodAutoscaler", role), {}).get("spec", {}).get(
            "minReplicas", desired.get("replicas", 1))
        dep = cluster.get(target, "deployment/" + role)
        require(ready(dep, minimum, template), "Stale destination " + target + "/" + role)
        if ("HorizontalPodAutoscaler", role) in objects:
            require(scaling(cluster.get(target, "horizontalpodautoscaler/" + role)), "Inactive HPA")
        service = "worker-metrics" if role == "worker" else role
        slices = json.loads(cluster.k(target, "get", "endpointslices", "-l",
                                      "kubernetes.io/service-name=" + service, "-o", "json"))
        uids = set()
        for item in slices["items"]:
            for endpoint in item.get("endpoints", []):
                conditions = endpoint.get("conditions", {})
                if conditions.get("ready") is not True or conditions.get("terminating"):
                    continue
                uid = endpoint.get("targetRef", {}).get("uid")
                pod = pods.get(uid)
                require(pod and not pod["metadata"].get("deletionTimestamp")
                        and endpoint["targetRef"].get("kind") == "Pod"
                        and endpoint["targetRef"]["name"] == pod["metadata"]["name"]
                        and set(endpoint.get("addresses", [])) & {ip["ip"] for ip in pod["status"]["podIPs"]}
                        and any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"]["conditions"])
                        and pod["spec"]["containers"][0]["image"] == template["spec"]["containers"][0]["image"]
                        and pod["metadata"]["annotations"]["mcmods.cn/config-sha256"] ==
                        template["metadata"]["annotations"]["mcmods.cn/config-sha256"]
                        and all(pod["metadata"]["labels"].get(k) == v
                                for k, v in template["metadata"]["labels"].items()), "Wrong endpoint for " + service)
                uids.add(uid)
        require(len(uids) == dep["spec"]["replicas"], "Insufficient endpoints for " + service)


def gateway_probe(cluster, ns, domain, listener=None):
    # Dedicated per-zone validation listener forwards to the local edge even during maintenance.
    host = "probe-" + ns[-1] + "." + domain
    conn = http.client.HTTPSConnection(host, timeout=5, context=ssl.create_default_context())
    if listener:
        addresses = cluster.get(listener, "gateway/public")["status"]["addresses"]
        require(addresses, "Missing gateway address")
        conn = http.client.HTTPSConnection(domain, timeout=5, context=ssl.create_default_context())
        # Keep TLS SNI, certificate verification and Host on the real public domain.
        conn._create_connection = lambda addr, *args: socket.create_connection(
            (addresses[0]["value"], addr[1]), *args)
    try:
        conn.request("GET", "/api/v1/minecraft/versions", headers={"Cache-Control": "no-cache"})
        response = conn.getresponse()
        require(response.status == 200 and response.getheader("Content-Type", "").startswith("application/json")
                and response.getheader("X-Mcmods-Probe-Zone") == ns, "Gateway validation listener failed")
        body = response.read(1048577)
        require(len(body) <= 1048576 and isinstance(json.loads(body)["data"]["versions"], list),
                "Unexpected versions response")
    finally:
        conn.close()


def normalized(spec):
    result = copy.deepcopy(spec)
    for ref in result.get("parentRefs", []):
        ref.setdefault("group", "gateway.networking.k8s.io")
        ref.setdefault("kind", "Gateway")
    for rule in result.get("rules", []):
        for ref in rule.get("backendRefs", []):
            ref.setdefault("weight", 1)
            ref.setdefault("group", "")
            ref.setdefault("kind", "Service")
    return result


def switch(args):
    cluster = Cluster(args, {})
    overlay = ROOT / "overlays" / ("failover-a-to-b" if args.mode == "failover" else args.environment)
    objects = cluster.resources(call("kubectl", "kustomize", str(overlay))) if args.mode == "maintenance" else []
    print("Traffic plan", args.context, args.mode, cluster.zones)
    active = args.mode != "maintenance"
    if active:
        require((args.environment == "multi-zone" or args.mode == "restore") and args.evidence and args.archive,
                "Approval and release archive required")
        proof = json.loads(args.evidence.read_text(encoding="utf8"))
        validate(proof, args.context, args.mode, time.time())
        raw = args.archive.read_bytes()
        require(hashlib.sha256(raw).hexdigest() == proof["archiveSHA256"], "Unapproved deployment")
        archive = json.loads(raw)
        pins(archive["pins"])
        objects = copy.deepcopy(archive["traffic"][args.mode])
        require(proof.get("trafficSHA256") == digest([args.mode, objects]), "Unapproved traffic specification")
        require(archive["context"] == args.context and archive["zones"] == cluster.zones
                and archive["clusterUID"] == proof["clusterUID"], "Archive scope mismatch")
    if not args.execute:
        return
    require(args.journal, "Supply --journal for traffic change receipts")
    with cluster.lock():
        if active:
            state = cluster.get(cluster.zones[0], "configmap/mcmods-release-lock")["data"]
            require(state.get("current") == digest(archive), "Deployment is not current")
        changes = []
        expected = {}
        for item in objects:
            ns = item["metadata"]["namespace"]
            if item["kind"] == "ReferenceGrant" and args.mode == "failover":
                changes.insert(0, item)
            if item["kind"] != "HTTPRoute" or item["metadata"]["name"] != "site":
                continue
            if active:
                current = cluster.get(ns, "httproute/site")
                require(current["metadata"]["generation"] == proof["sourceGenerations"][ns], "Source route drift")
                item["metadata"]["resourceVersion"] = current["metadata"]["resourceVersion"]
            if args.mode == "maintenance":
                live = cluster.get(ns, "httproute/site")
                item["metadata"]["resourceVersion"] = live["metadata"]["resourceVersion"]
                item["spec"] = copy.deepcopy(live["spec"])
                item["spec"]["rules"] = [{"backendRefs": [{"name": "edge", "port": 8082}]}]
            elif args.mode in ("failover", "failback") and ns != "mcmods-a":
                continue
            if args.mode == "restore":
                current = cluster.get(ns, "httproute/site")
                rules = current["spec"]["rules"]
                require(len(rules) == 1 and not rules[0].get("matches") and not rules[0].get("filters")
                        and len(rules[0].get("backendRefs", [])) == 1
                        and all(r.get("namespace", ns) == ns and r["port"] == 8082 and r["name"] == "edge"
                                and r.get("kind", "Service") == "Service" and not r.get("filters")
                                for r in rules[0]["backendRefs"]), "Restore only from local maintenance")
            if args.mode in ("failover", "failback"):
                current = cluster.get(ns, "httproute/site")
                origin = ns if args.mode == "failover" else "mcmods-b"
                refs = [r for rule in current["spec"]["rules"] for r in rule["backendRefs"]]
                require(refs and all(r.get("namespace", ns) == origin and r["name"] == "edge"
                                     and r["port"] == 8081 for r in refs), "Unexpected source route")
            item["metadata"].setdefault("annotations", {})["mcmods.cn/traffic-state"] = args.mode
            changes.append(item)
        require(any(x["kind"] == "HTTPRoute" for x in changes), "No route selected")
        for item in changes:
            expected[id(item)] = cluster.apply(item["metadata"]["namespace"], item, dry=True)["spec"]
            if active:
                require(normalized(item["spec"]) == normalized(expected[id(item)]), "Unapproved route admission mutation")
        if active:
            cluster.receipt(proof, "traffic")
            require(proof["domain"] == "mcmods.cn", "Unexpected domain")
            if args.environment == "multi-zone":
                require(cluster.get("mcmods-a", "configmap/traffic-domain")["data"]["domain"] == proof["domain"],
                        "Unexpected domain")
            targets = cluster.zones if args.mode == "restore" else [
                "mcmods-b" if args.mode == "failover" else "mcmods-a"]
            cluster.secrets = archive["secrets"]
            cluster.records = archive["records"]
            cluster.recheck()
            cluster.check_configs()
            for target in targets:
                capacity(cluster, target, archive)
                gateway_probe(cluster, target, proof["domain"])
            cluster.receipt(proof, "traffic")
            cluster.consume(proof)
        for item in changes:
            ns = item["metadata"]["namespace"]
            if active:
                cluster.receipt(proof, "traffic")
            cluster.apply(ns, item)
            if item["kind"] == "HTTPRoute":
                cluster.check_route(ns)
            current = cluster.get(ns, item["kind"].lower() + "/" + item["metadata"]["name"])
            require(current["spec"] == expected[id(item)], "Traffic spec changed")
            if active and item["kind"] == "HTTPRoute":
                gateway_probe(cluster, "mcmods-b" if args.mode == "failover" else ns, proof["domain"], ns)
        if args.mode == "failback":
            cluster.guard()
            grant = archive["traffic"]["failover"][0]
            live = cluster.get("mcmods-b", "referencegrant/a-to-b")
            require(live["spec"] == cluster.apply("mcmods-b", grant, dry=True)["spec"], "Grant drift")
            cluster.k("mcmods-b", "delete", "--raw",
                      "/apis/gateway.networking.k8s.io/v1beta1/namespaces/mcmods-b/referencegrants/a-to-b",
                      "-f", "-", resource=dict(apiVersion="v1", kind="DeleteOptions",
                                               preconditions=dict(uid=live["metadata"]["uid"],
                                                                  resourceVersion=live["metadata"]["resourceVersion"])))


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("mode", choices=["maintenance", "failover", "failback", "restore"])
    p.add_argument("--context", required=True)
    p.add_argument("--environment", choices=["single-zone-nm", "multi-zone"], required=True)
    p.add_argument("--evidence", type=Path)
    p.add_argument("--archive", type=Path)
    p.add_argument("--journal", type=Path)
    p.add_argument("--execute", action="store_true")
    switch(p.parse_args())
