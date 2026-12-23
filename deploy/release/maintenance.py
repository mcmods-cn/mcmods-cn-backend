"""Render the scheduled backup or isolated restore workloads from an attested backend release."""
import argparse
import json
from pathlib import Path
import yaml

from common import GENERATION, IMAGES, ROOT, call, require, verify_maintenance


def render(backend, restore=False):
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
        pod = job["spec"]["template"]["spec"]
        for c in pod.get("initContainers", []) + pod["containers"]:
            require(c["image"] == IMAGES["api"] + "-maintenance:release-required", "Unknown tool image")
            c["image"] = ref
            c.setdefault("env", []).append(dict(name="EXPECTED_GENERATION", value=str(GENERATION)))
        count += 1
    require(count == (3 if restore else 4), "Missing maintenance workloads")
    return dict(apiVersion="v1", kind="List", items=records)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backend", type=Path)
    parser.add_argument("--restore", action="store_true")
    args = parser.parse_args()
    print(json.dumps(render(json.loads(args.backend.read_text(encoding="utf8")), args.restore)))
