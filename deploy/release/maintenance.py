"""Render the scheduled backup or isolated restore workloads from an attested backend release."""
import argparse
import json
import secrets
import re
import time
from pathlib import Path
import yaml

from common import GENERATION, IMAGES, ROOT, call, require, verify_maintenance


def render(backend, restore=False, recovery_set=None):
    if restore:
        require(re.fullmatch("[0-9a-f]{64}", recovery_set or ""), "Supply trusted --recovery-set")
    ref = verify_maintenance(backend)
    base = ROOT / "backup"
    raw = ((base / "restore-check.yaml").read_text(encoding="utf8") if restore
           else call("kubectl", "kustomize", str(base)))
    records = list(yaml.safe_load_all(raw))
    count = 0
    for item in records:
        if item["kind"] == "NetworkPolicy":
            continue
        require(item["kind"] == ("Job" if restore else "CronJob"), "Unexpected maintenance workload")
        job = item if restore else item["spec"]["jobTemplate"]
        if restore:
            job["metadata"]["name"] += "-" + secrets.token_hex(6)
            job["metadata"]["annotations"] = {"mcmods.cn/recovery-set": recovery_set}
            job["spec"]["ttlSecondsAfterFinished"] = 86400
        pod = job["spec"]["template"]["spec"]
        for c in pod.get("initContainers", []) + pod["containers"]:
            require(c["image"] == IMAGES["api"] + "-maintenance:release-required", "Unknown tool image")
            c["image"] = ref
            c.setdefault("env", []).append(dict(name="APP_ENV",value="production"))
            if restore:
                c.setdefault("env", []).append(dict(name="RESTORE_SET_SHA256", value=recovery_set))
            c.setdefault("env", []).append(dict(name="EXPECTED_GENERATION", value=str(GENERATION)))
        count += 1
    require(count == (3 if restore else 4), "Missing maintenance workloads")
    return dict(apiVersion="v1", kind="List", items=records)


def drill(plan, context, namespace, metrics=None):
    for job in plan["items"]:
        cmd = ["kubectl", "--context", context, "-n", namespace]
        item = json.loads(call(*cmd,"create","-f","-","-o","json",stdin=json.dumps(job)))
        target, uid = "job/"+item["metadata"]["name"], item["metadata"]["uid"]
        print("started", target, uid, flush=True)
        end = time.monotonic()+job["spec"]["activeDeadlineSeconds"]+90
        while time.monotonic() < end:
            current = json.loads(call(*cmd,"get",target,"-o","json"))
            require(current["metadata"]["uid"] == uid, "Restore job replaced")
            states = {c["type"] for c in current.get("status",{}).get("conditions",[]) if c["status"]=="True"}
            require(not states.intersection({"Failed","FailureTarget"}), "Restore failed")
            if "Complete" in states:
                print("verified",target,uid,job["metadata"]["annotations"]["mcmods.cn/recovery-set"],flush=True)
                break
            time.sleep(5)
        else:
            raise SystemExit("Unknown restore outcome")
    if metrics:
        tmp = metrics.with_name(metrics.name + "." + secrets.token_hex(5))
        tmp.write_text(f"mcmods_verified_recovery_set_seconds {int(time.time())}\n", encoding="ascii")
        tmp.replace(metrics)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backend", type=Path)
    parser.add_argument("--restore", action="store_true")
    parser.add_argument("--recovery-set")
    parser.add_argument("--context")
    parser.add_argument("--namespace")
    parser.add_argument("--metrics", type=Path, help="node-exporter textfile for verified drill age")
    parser.add_argument("--execute", action="store_true")
    args = parser.parse_args()
    plan = render(json.loads(args.backend.read_text(encoding="utf8")), args.restore, args.recovery_set)
    if args.execute:
        require(args.restore and args.context and args.namespace, "Specify restore context and namespace")
        drill(plan,args.context,args.namespace,args.metrics)
    else:
        print(json.dumps(plan))
