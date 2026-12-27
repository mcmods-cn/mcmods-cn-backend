from common import Cluster, arguments, verify_registry, require, references, digest


if __name__ == "__main__":
    args, release = arguments("Run isolated migration and verification Jobs", schema=True)
    cluster = Cluster(args, release)
    ns = cluster.zones[0]
    print("Plan", args.context, cluster.zones, "initialize then verify" if args.initialize else "verify only")
    if args.execute:
        records = cluster.resources(cluster.plan())
        cluster.verify_plan(records)
        settings = next(x for x in records if x["kind"] == "ConfigMap" and
                        x["metadata"]["namespace"] == ns and x["metadata"]["name"] == "backend-config")
        settings["metadata"]["name"] += "-" + digest(settings["data"])[:20]
        settings["metadata"].setdefault("labels", {})["mcmods.cn/owner"] = "release"
        settings["immutable"] = True
        verify_registry(release)
        require(args.journal, "Supply --journal to track migration UIDs")
        for name in (["db-initialize"] if args.initialize else []) + ["db-verify"]:
            job = cluster.job_plan(ns, name)
            cluster.jobs[ns + "/" + name] = job
            for kind, ref in references(job["spec"]["template"]["spec"]):
                if kind == "config":
                    require(ref["name"] == "backend-config", "Unexpected schema dependency")
                    ref["name"] = settings["metadata"]["name"]
                if kind == "secret":
                    cluster.secrets[ns + "/" + ref["name"]] = cluster.secret_version(ns, ref["name"])
            cluster.k(ns, "create", "--dry-run=server", "-f", "-", resource=job)
        cluster.apply(ns, settings, dry=True)
        with cluster.lock():
            cluster.apply(ns, settings)
            if args.initialize:
                cluster.frozen(args.freeze_evidence)
                cluster.job(ns, "db-initialize")
            cluster.job(ns, "db-verify")
