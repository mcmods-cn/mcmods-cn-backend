"""Bounded fault experiments for the disposable mcmods-audit kind lab only."""

import argparse
import base64
import concurrent.futures
import contextlib
import datetime as dt
import http.client
import hashlib
import json
import os
import queue
import re
import secrets
import socket
import subprocess
import threading
import time

import lab

k, sql, require, wait = lab.k, lab.sql, lab.require, lab.wait_for
SITE = "/api/v1/site/config"


def record(kind, **fields):
    item = {"at": dt.datetime.now(dt.timezone.utc).isoformat(), "kind": kind, **fields}
    line = json.dumps(item, sort_keys=True)
    with (lab.STATE / "observations.jsonl").open("a", encoding="utf-8") as out:
        out.write(line + "\n")
        out.flush()
        os.fsync(out.fileno())
    print(line, flush=True)


def desired(resource, name):
    return lab.get_json(resource, name)["spec"]["replicas"]


def endpoints(n, seconds=150, service="api"):
    wait(lambda: len(lab.ready_pods(service)) == n, seconds, f"{service} Ready={n}")
    record("endpoints", service=service, n=n, pods=lab.ready_pods(service))


def scale(resource, name, replicas):
    k("scale", resource + "/" + name, "--replicas=" + str(replicas))


def switch(pod, off):
    args = ["touch"] if off else ["rm", "-f"]
    k("exec", pod, "-c", "readiness-switch", "--", *args, "/tmp/lab-unready", capture=True)


def healthy_traffic():
    for _ in range(6):
        require(lab.request(SITE)[0] == 200, "site config unavailable")
        time.sleep(0.35)


def snapshot():
    pods = lab.get_json("pods", "-l", "app=api")["items"]
    return {
        p["metadata"]["name"]: [
            p["metadata"]["uid"],
            sum(c["restartCount"] for c in p["status"]["containerStatuses"]),
        ]
        for p in pods
        if not p["metadata"].get("deletionTimestamp")
    }


def live(pods):
    for pod in pods:
        path = f"/api/v1/namespaces/{lab.NS}/pods/{pod}:8080/proxy/live"
        # kubectl get --raw exits nonzero on non-2xx responses.
        k("get", "--raw", path, "--request-timeout=6s", capture=True)


def boundaries():
    n = desired("deployment", "api")
    require(n >= 2 and desired("deployment", "web") >= 2, "need N,M>=2")
    endpoints(n)
    healthy_traffic()
    try:
        scale("deployment", "api", 1)
        endpoints(1)
        healthy_traffic()
        k("rollout", "status", "deployment/api", "--timeout=180s")
    finally:
        scale("deployment", "api", n)
        endpoints(n)
    healthy_traffic()
    pods = lab.ready_pods("api")
    before = snapshot()
    try:
        for name in pods[1:]:
            switch(name, True)
        endpoints(1, 45)
        healthy_traffic()
        switch(pods[0], True)
        endpoints(0, 45)
        live(pods)

        def unavailable():
            code, h, _ = lab.request(SITE)
            return (
                code == 503
                and h.get("retry-after", "").isdigit()
                and "no-store" in h.get("cache-control", "")
            )

        wait(unavailable, 30, "gateway 503, Retry-After, no-store")
        require(unavailable() and unavailable(), "unstable gateway 503")
        require(lab.request("/")[0] == 200, "web fallback failed")
        endpoints(desired("deployment", "web"), 30, "web")
        require(snapshot() == before, "readiness experiment restarted or replaced a pod")
    finally:
        for name in pods:
            with contextlib.suppress(subprocess.CalledProcessError):
                switch(name, False)
        endpoints(n)
    healthy_traffic()


def fixture():
    event = "lab-" + secrets.token_hex(12)
    record("intent", event_id=event)
    result = sql(f"""insert into nats_outbox(event_id,event_type,subject,aggregate_type,aggregate_id,trace_id,payload)
         values ('{event}','lab.notice','notifications','lab_notice','{event}','{event}',
           jsonb_build_object('action','system','title','{event}','body','fixture','data','{{}}'::jsonb,'sendEmail',false))
         returning event_id;""")
    require(result.splitlines()[0] == event, "fixture declaration failed")
    record("accepted", event_id=event)
    return event


def verify_effect(event, timeout=420):
    def check():
        state = sql(f"""select (select status from nats_outbox where event_id='{event}'),
              (select count(*) from notifications where source_event_id='{event}' and title='{event}'),
              (select count(*) from processed_events where consumer='notifications.system' and event_id='{event}'),
              (select count(*) from dead_letter_events where event_id='{event}'),
              (select count(*) from notifications where title='{event}');""")
        return state == "published|1|1|0|1"

    wait(check, timeout, "one durable notification " + event)
    record("verified", event_id=event)


def outage(service):
    n = desired("deployment", "api")
    endpoints(n)
    require(desired("statefulset", service) == 1, "outage only supports a single lab instance")
    before = snapshot()
    key = None
    try:
        scale("statefulset", service, 0)
        wait(
            lambda: not lab.get_json("pods", "-l", "app=" + service)["items"], 135, "dependency stopped"
        )
        endpoints(0 if service in ("pg", "redis") else n, 50)
        live(before)
        if service in ("pg", "redis"):
            wait(lambda: lab.request(SITE)[0] == 503, 30, "gateway strong-dependency 503")
        else:
            healthy_traffic()
        if service == "typesense":
            wait(lambda: lab.search_state("degraded"), 45, "every API observed search failure")
        if service == "nats":
            key = fixture()
            time.sleep(5)
            record(
                "queued-during-outage",
                event_id=key,
                status=sql(f"select status from nats_outbox where event_id='{key}';"),
            )
        for _ in range(3):
            time.sleep(5)
            live(before)
        require(before == snapshot(), "unexpected restart while disconnected")
    finally:
        scale("statefulset", service, 1)
        k("rollout", "status", "statefulset/" + service, "--timeout=360s")
        endpoints(n, 180)
    if service == "typesense":
        wait(lambda: lab.search_state("ready"), 120, "independent search recovery")
    if key:
        verify_effect(key)
    healthy_traffic()
    require(before == snapshot(), "app restarted during dependency recovery")


def roll():
    stats = {}
    stop = threading.Event()

    def observe():
        while not stop.is_set():
            try:
                status = str(lab.request(SITE)[0])
            except (OSError, http.client.HTTPException):
                status = "transport"
            stats[status] = stats.get(status, 0) + 1
            stop.wait(0.7)

    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        observer = pool.submit(observe)
        try:
            for name in ["web", "worker", "api"]:
                k("rollout", "restart", "deployment/" + name)
                k("rollout", "status", "deployment/" + name, "--timeout=360s")
        finally:
            stop.set()
            observer.result()
            record("rollout-http", counts=stats)
    require(
        stats.get("200", 0) >= 2 and len(stats) == 1,
        "non-200 response or insufficient traffic during rollout",
    )


def kill():
    # A bounded lock forces createSystemNotification to block before commit.
    # The app name and the ungranted lock identify the exact sessions involved.
    tag = "lab-hold-" + secrets.token_hex(6)
    def consumers():
        return [p["metadata"]["name"] for p in lab.get_json("pods", "-l", "app=worker")["items"]
                if not p["metadata"].get("deletionTimestamp") and any(
                    c["type"] == "Ready" and c["status"] == "True" for c in p["status"]["conditions"])]
    pods = consumers()
    require(len(pods) == desired("deployment", "worker") > 0, "Workers must be stable")
    pending = f"""select l.pid from pg_locks l where l.relation='public.notifications'::regclass
              and l.mode='RowExclusiveLock' and not l.granted and exists
              (select 1 from pg_stat_activity a where a.application_name='{tag}'
                and a.pid=any(pg_blocking_pids(l.pid))) order by 1 limit 1;"""
    with subprocess.Popen(
        lab.kube_cmd(
            "exec",
            "-i",
            "pg-0",
            "--",
            "psql",
            "-X",
            "-U",
            "mcmods",
            "-d",
            "mcmods",
            "-v",
            "ON_ERROR_STOP=1",
        ),
        text=True,
        stdin=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
    ) as proc:
        try:
            proc.stdin.write(f"""set application_name='{tag}';
                set lock_timeout='3s';
                set idle_in_transaction_session_timeout='90s';
                begin;
                lock table public.notifications in share mode;
                """)
            proc.stdin.flush()
            wait(
                lambda: (
                    sql(f"""select count(*) from pg_locks l join pg_stat_activity a using(pid)
              where a.application_name='{tag}' and l.relation='public.notifications'::regclass
              and l.mode='ShareLock' and l.granted;""")
                    == "1"
                ),
                15,
                "held notifications lock",
            )
            event = fixture()
            wait(lambda: bool(sql(pending)), 30, "worker blocked before commit")
            blocked = int(sql(pending))
            require(
                0 < blocked
                and sql(f"select status from nats_outbox where event_id='{event}';") == "published",
                "need a confirmed publish before the kill",
            )
            record("blocked", event_id=event, db_pid=blocked, pods=pods)
            k("delete", "pod", *pods, "--force", "--grace-period=0", "--wait=false")
            # Some DB backends cannot notice a lost TCP peer during a lock wait.
            # After pod deletion the lock is released. A COMMIT is also an allowed outcome.
            time.sleep(4)
        finally:
            try:
                proc.stdin.write("rollback;\n\\q\n")
                proc.stdin.close()
                proc.wait(timeout=10)
            except (OSError, subprocess.TimeoutExpired):
                proc.terminate()
    wait(lambda: len(consumers()) == len(pods) and set(pods).isdisjoint(consumers()),
         240, "replacement workers")
    verify_effect(event)
    wait(lambda: consumer()["num_ack_pending"] == 0, 150, "consumer ACKs after recovery")
    verify_effect(event, 10)


def consumer():
    path = f"/api/v1/namespaces/{lab.NS}/pods/nats-0:8222/proxy/jsz?accounts=true&streams=true&consumers=true"
    js = json.loads(k("get", "--raw", path, capture=True))
    for account in js.get("account_details", []):
        for stream in account.get("stream_detail", []):
            if stream["name"] == "MCMODS_TASKS":
                for item in stream.get("consumer_detail", []):
                    if item["name"] == "mcmods-notification-workers":
                        return item
    raise RuntimeError("Expected the lab notification durable in /jsz")


@contextlib.contextmanager
def loopback_forward():
    cmd = lab.kube_cmd("port-forward", "--address", "127.0.0.1", "pod/nats-0", ":4222")
    with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True) as p:
        lines = queue.Queue()

        def observe():
            for line in p.stdout:
                lines.put(line)

        reader = threading.Thread(target=observe, daemon=True)
        reader.start()
        try:
            line = lines.get(timeout=25)
            match = re.search(r"127\.0\.0\.1:(\d+)\s+->\s+4222", line)
            require(match is not None, "expected a private JetStream port-forward")
            yield int(match[1])
        finally:
            p.terminate()
            try:
                p.wait(timeout=10)
            except subprocess.TimeoutExpired:
                p.kill()
            reader.join(2)


def publish_duplicate(sock, password, raw, copies):
    # No Nats-Msg-Id on purpose. The broker must accept distinct stream sequences.
    with sock.makefile("rb") as rx:
        require(rx.readline().startswith(b"INFO "), "expected lab NATS")
        connect = json.dumps(
            {"user": "lab", "pass": password, "verbose": False, "pedantic": True}
        ).encode()
        inbox = ("_INBOX." + secrets.token_hex(12)).encode()
        sock.sendall(b"CONNECT " + connect + b"\r\nSUB " + inbox + b" 1\r\n")
        seq = set()
        for _ in range(copies):
            sock.sendall(
                b"PUB mcmods_lab.notifications.events "
                + inbox
                + b" "
                + str(len(raw)).encode()
                + b"\r\n"
                + raw
                + b"\r\n"
            )
            while True:
                line = rx.readline(8192)
                if line.startswith(b"PING"):
                    sock.sendall(b"PONG\r\n")
                elif line.startswith(b"MSG " + inbox + b" "):
                    size = int(line.split()[-1])
                    require(0 < size <= 65536, "unexpected puback size")
                    reply = json.loads(rx.read(size))
                    require(
                        rx.read(2) == b"\r\n"
                        and reply.get("stream") == "MCMODS_TASKS"
                        and not reply.get("duplicate")
                        and reply.get("seq", 0) > 0,
                        "unexpected JetStream puback",
                    )
                    seq.add(reply["seq"])
                    break
                elif not line or line.startswith(b"-ERR"):
                    raise RuntimeError("JetStream fixture rejected")
        require(len(seq) == copies, "broker did not accept every duplicate")
        return sorted(seq)


def duplicate():
    event = fixture()
    verify_effect(event, 60)
    original = sql(f"""select json_build_object('event_id',event_id,'event_type',event_type,
         'schema_version',schema_version,'occurred_at',occurred_at,'aggregate_type',aggregate_type,
         'aggregate_id',aggregate_id,'trace_id',trace_id,'payload',payload)::text
         from nats_outbox where event_id='{event}';""")
    raw = json.dumps(json.loads(original), separators=(",", ":")).encode()
    secret = base64.b64decode(
        lab.get_json("secret", "lab-credentials")["data"]["NATS_PASSWORD"]
    ).decode()
    initial = consumer()["delivered"]["consumer_seq"]
    with loopback_forward() as port, socket.create_connection(("127.0.0.1", port), timeout=8) as sock:
        seq = publish_duplicate(sock, secret, raw, 5)
    record("duplicates-published", event_id=event, sequences=seq)

    def acknowledged():
        c = consumer()
        return (
            c["ack_floor"]["stream_seq"] >= max(seq)
            and c["delivered"]["consumer_seq"] >= initial + len(seq)
            and c["num_ack_pending"] == 0
        )

    wait(acknowledged, 75, "durable ACK floor covering every copy")
    verify_effect(event, 10)


def cleanup_upload(driver, path):
    """Retry independently. Never delete an object with an unproven identity."""
    item = json.loads(path.read_text())
    key, uid = item["key"], item["uid"]
    require(re.fullmatch("retry-[0-9a-f]{16}", key) and
            re.fullmatch("synthetic-[0-9a-f]{16}", item["target"]), "unexpected cleanup keys")
    failures = []
    for name in (item["target"], key):
        try:
            resource = "/mcmods-lab/" + name
            if driver.request("HEAD", resource)[0] == 404:
                continue
            size, tag = driver.head(name)
            require(size == item["size"] and (not item.get(name) or item[name] == tag)
                    and hashlib.sha256(driver.read(name, tag)).hexdigest() == item["sha256"],
                    "cleanup object changed")
            driver.delete(name, tag)
            require(driver.request("HEAD", resource)[0] == 404, "conditional delete not confirmed")
        except Exception:
            failures.append(name)
    try:
        def status():
            return driver.request("GET", "/mcmods-lab/" + key, fields={"uploadId": uid})[0]
        if status() != 404:
            driver.abort(key, uid)
            require(status() == 404, "upload still present")
    except Exception:
        failures.append("upload")
    if failures:
        raise RuntimeError("Retry multipart cleanup using " + path.name + " for " + ", ".join(failures))
    path.unlink()


def multipart():
    """Synthetic S3 resume, conditional publish, byte verification and abort."""
    driver = lab.object_driver(lab.store_secret())
    key = "retry-" + secrets.token_hex(8)
    target = "synthetic-" + secrets.token_hex(8)
    for path in lab.STATE.glob("upload-retry-*.json"):
        cleanup_upload(driver, path)
    require(driver.check_lifecycle(1, key), "retry upload lifecycle missing")
    seq = [secrets.token_bytes(5 * 1024 * 1024), secrets.token_bytes(8192)]
    body = b"".join(seq)
    path = lab.STATE / ("upload-" + key + ".json")

    def start():
        uid = driver.start(key)
        try:
            with path.open("x", encoding="utf8") as out:
                json.dump(dict(key=key, target=target, uid=uid, size=len(body),
                               sha256=hashlib.sha256(body).hexdigest()), out)
                out.flush()
                os.fsync(out.fileno())
        except BaseException:
            driver.abort(key, uid)
            raise
        return uid

    uid = start()
    try:
        first = driver.upload(key, uid, 1, seq[0])
        require(driver.parts(key, uid) == {1: first}, "part list mismatch")
        second = driver.upload(key, uid, 2, seq[1])
        source_tag = driver.complete(key, uid, {1: first, 2: second})
        copy_tag = driver.copy(key, target, source_tag)
        result = driver.read(target, copy_tag)
        require(driver.head(target) == (len(result), copy_tag) and result == b"".join(seq), "S3 bytes disagree")
        record("s3-roundtrip", size=len(result), sha256=hashlib.sha256(result).hexdigest())
    finally:
        cleanup_upload(driver, path)
    uid = start()
    try:
        driver.upload(key, uid, 1, seq[0])
    finally:
        cleanup_upload(driver, path)


def generation():
    """Restore into a random new DB. Verify the current generation, then reject incompatible metadata there only."""
    event = fixture()
    verify_effect(event, 80)
    suffix = secrets.token_hex(6)
    database = "audit_clone_" + suffix
    archive = "/tmp/" + database + ".dump"

    def pg(*args, **kw):
        return k("exec", "-i", "pg-0", "--", *args, **kw)

    def scratch(query):
        return pg(
            "psql",
            "-X",
            "-U",
            "mcmods",
            "-d",
            database,
            "-At",
            "-v",
            "ON_ERROR_STOP=1",
            data=query,
            capture=True,
        ).strip()

    def migrate_clone(negative, initialize=False):
        sha = json.loads((lab.STATE / "pins.json").read_text())["api"]
        job = lab.migration(sha)
        name = ("restore-" if initialize else "reject-" if negative else "verify-") + suffix
        job["metadata"]["name"] = name
        job["spec"]["backoffLimit"] = 0
        container = job["spec"]["template"]["spec"]["containers"][0]
        if not initialize:
            container["args"].append("-verify")
        container["env"].extend(
            [lab.val("DB_NAME", database), lab.val("DATABASE_URL", ""), lab.val("DB_HOST", "pg")]
        )
        k("create", "-f", "-", data=json.dumps(job))
        cond = "failed" if negative else "complete"
        k("wait", "--for=condition=" + cond, "job/" + name, "--timeout=540s")
        if negative:
            detail = k("logs", "job/" + name, capture=True)
            require(
                f"generation 9999 is incompatible with generation {lab.GENERATION}" in detail,
                "Job failed for an unexpected reason",
            )

    pg("createdb", "-U", "mcmods", "-T", "template0", database)
    record("scratch-database", db=database)
    try:
        pg("pg_dump", "-U", "mcmods", "--no-owner", "--no-privileges", "-Fc", "-f", archive, "mcmods")
        pg(
            "pg_restore",
            "-U",
            "mcmods",
            "--single-transaction",
            "--exit-on-error",
            "--no-owner",
            "--no-privileges",
            "-d",
            database,
            archive,
        )
    finally:
        pg("rm", "-f", archive)
    require(scratch("select current_database();") == database, "scratch DB connection mismatch")
    migrate_clone(False, initialize=True)
    migrate_clone(False)
    require(
        scratch(f"select count(*) from notifications where source_event_id='{event}';") == "1",
        "restored event absent",
    )
    # A negative test only. Never use metadata edits to construct an earlier release.
    changed = scratch(f"""update public.schema_metadata set generation=9999
        where current_database()='{database}' and current_database() like 'audit_clone_%'
        and singleton and generation={lab.GENERATION} returning generation;""")
    require(changed.splitlines()[0] == "9999", "could not establish the mismatch")
    summary = """select generation,definition_fingerprint,catalog_fingerprint,
              (select count(*) from users),(select count(*) from comments),
              (select count(*) from notifications),(select count(*) from nats_outbox)
              from schema_metadata where singleton;"""
    before = scratch(summary)
    migrate_clone(True)
    require(before == scratch(summary), "negative migration modified snapshot")
    require(sql("select generation from schema_metadata where singleton;") == str(lab.GENERATION), "source changed")
    verify_effect(event, 10)
    record("guarded", db=database, source_generation=lab.GENERATION, rejected_generation=9999)


def routes():
    """Exercise each web-to-API pair and the service. Scan public assets in the web images."""
    import ipaddress

    def members(service):
        expected = desired("deployment", service)
        items = lab.get_json("endpointslices", "-l", "kubernetes.io/service-name=" + service)["items"]
        result = {}
        for item in items:
            for ep in item.get("endpoints", []):
                cond = ep.get("conditions", {})
                if not cond.get("ready") or cond.get("terminating"):
                    continue
                ref = ep["targetRef"]
                pod = lab.get_json("pod", ref["name"])
                ip = pod["status"]["podIP"]
                require(ref["kind"] == "Pod" and ref["uid"] == pod["metadata"]["uid"]
                        and not pod["metadata"].get("deletionTimestamp") and ip in ep["addresses"]
                        and any(c["type"] == "Ready" and c["status"] == "True"
                                for c in pod["status"]["conditions"]), "stale endpoint")
                result[ref["name"]] = (ref["uid"], ipaddress.ip_address(ip))
        require(len(result) == expected > 0, "incomplete " + service + " endpoints")
        return result

    webs, apis = members("web"), members("api")
    lab.check_body_limits()
    addresses = [f"http://[{ip}]:8080" if ip.version == 6 else f"http://{ip}:8080"
                 for _, ip in apis.values()]
    program = r"""
const fs=require('node:fs'),path=require('node:path');
let scanned=0;
function visit(dir){
    for (const entry of fs.readdirSync(dir,{withFileTypes:true})){
        const file=path.join(dir,entry.name);
        if (entry.isDirectory()) visit(file);
        else if (entry.isFile()){
            scanned++;
            if (/\.svc\.cluster\.local|http:\/\/api:8080|INTERNAL_API_BASE_URL/i.test(fs.readFileSync(file,'utf8')))
                throw new Error('unexpected internal reference in '+file);
        }
    }
}
visit('/app/.next/static');
visit('/app/public');
if(!scanned) throw new Error('assets missing');
(async()=>{
    const bases=JSON.parse(process.argv[1]);
    for (const base of bases){
        const r=await fetch(base+'/api/v1/site/config',{redirect:'error',signal:AbortSignal.timeout(4000)});
        if(!r.ok || !(await r.json()).data) throw new Error('unhealthy upstream');
    }
    process.stdout.write(String(scanned));
})().catch(e=>{console.error(e.message);process.exitCode=1;});
"""
    for web in webs:
        count = k(
            "exec",
            web,
            "-c",
            "web",
            "--",
            "node",
            "-e",
            program,
            json.dumps(addresses + ["http://api:8080"]),
            capture=True,
        )
        require(int(count) > 0, "no static assets scanned")
        record("web-scan", pod=web, assets=int(count), direct_pairs=len(addresses), service=True)


    require(webs == members("web") and apis == members("api"), "endpoints changed during scan")
    record("route-coverage", pairs=len(webs) * len(apis), services=len(webs))


CASES = ("routes", "boundaries", "outage", "roll", "duplicate", "kill", "multipart", "generation")


def run_case(case, service=None, before=True):
    lab.local_docker()
    lab.check_owner()
    require(lab.get_json("namespace", lab.NS)["metadata"]["name"] == lab.NS, "lab namespace missing")
    pins = json.loads((lab.STATE / "pins.json").read_text())
    require(
        all(
            lab.get_json("deployment", a)["spec"]["template"]["spec"]["containers"][0][
                "image"
            ]== "mcmods-audit/" + image + ":" + pins[image][:12]
            for a, image in [("api", "api"), ("worker", "api"), ("web", "web")]
        ),
        "unexpected deployment images",
    )
    if before:
        lab.smoke()
    record("start", scenario=case, service=service)
    try:
        if case == "outage":
            outage(service)
        else:
            {
                "roll": roll,
                "boundaries": boundaries,
                "kill": kill,
                "duplicate": duplicate,
                "multipart": multipart,
                "generation": generation,
                "routes": routes,
            }[case]()
        lab.smoke()
    except BaseException:
        record("failed", scenario=case, service=service)
        raise
    record("passed", scenario=case, service=service)


def suite(keep):
    require(not lab.INTENT.exists() and not lab.OWNER.exists() and not lab.KCFG.exists(),
            "suite needs a fresh lab")
    try:
        lab.up(lab.WEB, lab.API, False)
        for case in CASES:
            for service in (lab.IMAGES if case == "outage" else [None]):
                run_case(case, service, before=False)
    finally:
        if not keep and lab.INTENT.exists():
            lab.down(recover=not lab.OWNER.exists())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("case", choices=[*CASES, "suite"])
    parser.add_argument("service", choices=list(lab.IMAGES), nargs="?")
    parser.add_argument("--keep", action="store_true", help="leave the owned suite cluster for inspection")
    args = parser.parse_args()
    if (args.case == "outage") != bool(args.service) or args.keep and args.case != "suite":
        parser.error("only outage requires a service and only suite accepts --keep")
    if args.case == "suite":
        suite(args.keep)
    else:
        lab.select_saved_cluster()
        run_case(args.case, args.service)


if __name__ == "__main__":
    main()
