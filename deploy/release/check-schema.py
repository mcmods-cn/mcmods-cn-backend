from common import Cluster, arguments, verify_registry, require, references


if __name__ == "__main__":
    args, release = arguments("Run isolated migration and verification Jobs", schema=True)
    cluster = Cluster(args, release)
    ns = cluster.zones[0]
    print("Plan", args.context, cluster.zones, "initialize then verify" if args.initialize else "verify only")
    if args.execute:
        verify_registry(release)
        require(args.journal, "Supply --journal to track migration UIDs")
        for name in (["db-initialize"] if args.initialize else []) + ["db-verify"]:
            job = cluster.job_plan(ns, name)
            cluster.jobs[ns + "/" + name] = job
            for kind, ref in references(job["spec"]["template"]["spec"]):
                if kind == "secret":
                    cluster.secrets[ns + "/" + ref["name"]] = cluster.secret_version(ns, ref["name"])
            cluster.k(ns, "create", "--dry-run=server", "-f", "-", resource=job)
        with cluster.lock():
            if args.initialize:
                cluster.frozen(args.freeze_evidence)
                cluster.job(ns, "db-initialize")
            cluster.job(ns, "db-verify")
