from common import Cluster, arguments, verify_registry


if __name__ == "__main__":
    args, release = arguments("Run isolated migration and verification Jobs", schema=True)
    cluster = Cluster(args, release)
    ns = cluster.zones[0]
    print("Plan", args.context, cluster.zones, "initialize then verify" if args.initialize else "verify only")
    if args.execute:
        verify_registry(release)
        with cluster.lock():
            if args.initialize:
                cluster.frozen(args.freeze_evidence)
                cluster.job(ns, "db-initialize")
            cluster.job(ns, "db-verify")
