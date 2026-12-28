"""Run inside the digest-pinned maintenance image. Vault is read-only on restore."""
import datetime
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
from urllib.parse import quote

from objects import chain, backup_objects, restore_objects, delta_pages, file_sha, free, require

VAULT = Path("/vault")
STAMP = r"[0-9]{8}T[0-9]{6}Z"
# Stable row contents under UTC. Store only digests/counts, never account or message bodies.
SENTINELS = """
set local timezone='UTC';
set local search_path=pg_catalog,public;
select generation, definition_fingerprint, catalog_fingerprint, admin_bootstrapped from schema_metadata where singleton;
select count(*), min(public_id), max(public_id), sum(hashtextextended(to_jsonb(u)::text,0)::numeric) from users u;
select count(*), min(public_id), max(public_id), sum(hashtextextended(to_jsonb(c)::text,0)::numeric) from comments c;
select count(*), count(consumed_at), sum(hashtextextended(to_jsonb(o)::text,0)::numeric) from nats_outbox o;
select count(*), sum(hashtextextended(to_jsonb(p)::text,0)::numeric) from processed_events p;
"""
PSQL = ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1"]


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def dump(path):
    # Keep the exporting transaction open until pg_dump has imported and finished.
    with subprocess.Popen(PSQL, cwd=path, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as session:
        try:
            session.stdin.write(b"begin isolation level repeatable read read only;\nselect pg_export_snapshot();\n")
            session.stdin.flush()
            snapshot = session.stdout.readline().strip().decode("ascii")
            require(re.fullmatch(r"[0-9A-F]+-[0-9A-F]+-[0-9]+", snapshot), "No snapshot exported")
            run("pg_dump", "-Fc", "--no-owner", "--no-privileges", "--snapshot=" + snapshot,
                "-f", "database.dump", cwd=path)
            sql = "select now(),pg_current_wal_lsn(),current_database();\n" + SENTINELS + "commit;\n"
            result, _ = session.communicate(sql.encode(), timeout=1800)
            require(session.returncode == 0, "Could not read snapshot sentinels")
        finally:
            if session.poll() is None:
                session.kill()
    position, receipts = result.split(b"\n", 1)
    (path / "position").write_bytes(position + b"\n")
    (path / "sentinels").write_bytes(receipts)
    compare(path, receipts)
    run("pg_restore", "-l", "database.dump", cwd=path, stdout=subprocess.DEVNULL)


def compare(path, actual):
    expected = (path / "sentinels").read_bytes()
    lines = expected.splitlines()
    require(len(lines) == 5 and actual == expected, "Definition or business receipts diverged")
    generation, definition, catalog, bootstrap = lines[0].split(b"|")
    require(generation.decode() == os.environ["EXPECTED_GENERATION"] and definition and catalog
            and bootstrap in (b"t", b"f"), "Bad metadata receipt")


def restore_db(path):
    env = os.environ
    host, db = env["PGHOST"], env["PGDATABASE"]
    require(host == "postgres-restore.data.svc" and re.fullmatch("restore_check_[a-z0-9_]+", db)
            and not any(env.get(k) for k in ("PGHOSTADDR", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS")),
            "Invalid isolated restore endpoint")
    require(subprocess.check_output(PSQL + ["-c", "select count(*) from pg_tables where schemaname='public'"]).strip()
            == b"0", "Restore requires an empty database")
    run("pg_restore", "--single-transaction", "--exit-on-error", "--no-owner", "--no-privileges",
        "-d", db, str(path / "database.dump"))
    compare(path, subprocess.check_output(PSQL, input=("begin read only;" + SENTINELS + "rollback;").encode()))
    # Bind the logical-restore rebase and verification to the very same libpq target.
    user = quote(env["PGUSER"], safe="")
    password = quote(env["PGPASSWORD"], safe="")
    port = int(env.get("PGPORT", "5432"))
    target = f"postgres://{user}:{password}@{host}:{port}/{db}?sslmode=verify-full"
    if env.get("PGSSLROOTCERT"):
        target += "&sslrootcert=" + quote(env["PGSSLROOTCERT"], safe="")
    child = dict(env, DATABASE_URL=target, MCMODS_SKIP_DOTENV="true")
    for args in ([], ["-verify"]):
        run("/app/db-initialize", "-timeout", "30m", *args, env=child)


def sync(path):
    if os.name == "posix":
        fd = os.open(path, os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


def sync_tree(path):
    for root, _, files in os.walk(path, topdown=False):
        for name in files:
            sync(Path(root) / name)
        sync(root)


def publish_set(day):
    parts = {}
    for name in ("pg", "objects", "streams"):
        paths = sorted(VAULT.glob(name + "-" + day + "T??????Z/COMPLETE"))
        if not paths:
            return
        marker = paths[-1]
        manifest = json.loads(marker.read_text())
        parts[name] = dict(name=marker.parent.name, sha256=file_sha(marker), key=manifest["keyVersion"],
                           freeze=manifest["freeze"], scope=manifest["scope"])
    require(len({(p["scope"], p["freeze"]) for p in parts.values()}) == 1, "Incompatible recovery boundaries")
    raw = json.dumps(parts, sort_keys=True).encode()
    import hashlib
    key = hashlib.sha256(raw).hexdigest()
    final = VAULT / ("set-" + key)
    with final.with_suffix(".partial").open("xb") as out:
        out.write(raw)
    sync(final.with_suffix(".partial"))
    final.with_suffix(".partial").rename(final)
    sync(VAULT)
    print("recovery_set_sha256", key, "frozen", bool(parts["pg"]["freeze"]))


def prune(prefix, now):
    days = int(os.environ.get("RETENTION_DAYS", "30"))
    require(days >= 1, "Unsafe retention")
    # A separate custodian supplies exact, confirmed offsite manifest digests.
    confirmations = json.loads(os.environ.get("OFFSITE_RECEIPTS_JSON", "{}"))
    protected = set(json.loads(os.environ.get("RESTORE_PINS_JSON", "[]")))
    latest = sorted(VAULT.glob(prefix + "-????????T??????Z/COMPLETE"))
    if latest:
        protected.add(latest[-1].parent.name)
    sets = sorted(VAULT.glob("set-" + "?" * 64), key=lambda s: s.stat().st_mtime)
    if sets:
        verified = os.environ.get("VERIFIED_RECOVERY_SET_SHA256", "")
        if not verified:
            return  # no externally confirmed drill, no destructive expiry
        require(re.fullmatch("[0-9a-f]{64}", verified) and file_sha(VAULT/("set-"+verified)) == verified,
                "Missing verified recovery point")
        protected.add("set-" + verified)
    for s in sets:
        if s == sets[-1] or now - s.stat().st_mtime <= days*86400 or s.name in protected:
            protected.update(v["name"] for v in json.loads(s.read_text()).values())
        elif confirmations.get(s.name) == file_sha(s):
            s.unlink()
        else:
            protected.update(v["name"] for v in json.loads(s.read_text()).values())
    if prefix == "objects":
        for marker in latest:
            if (marker.parent.name in protected or confirmations.get(marker.parent.name) != file_sha(marker)
                    or now - marker.stat().st_mtime <= days*86400):
                protected.update(path.name for path, _ in chain(marker.parent))
    for p in VAULT.glob(prefix + "-*"):
        if p.name in protected:
            continue
        if p.is_symlink() or not re.fullmatch(prefix + "-" + STAMP, p.name):
            continue
        marker = p / "COMPLETE"
        if marker.is_file() and now - marker.stat().st_mtime > days * 86400:
            if confirmations.get(p.name) == file_sha(marker):
                shutil.rmtree(p)


def maintenance(mode, name):
    if os.name != "posix":
        return perform(mode, name)  # local test fixtures
    import fcntl
    fd = os.open(VAULT, os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_SH if mode == "restore" else fcntl.LOCK_EX)
        return perform(mode, name)
    finally:
        os.close(fd)


def perform(mode, name):
    env = os.environ
    restoring = mode == "restore"
    require(mode in ("backup", "restore") and name in ("objects", "streams", "pg", "base"), "Invalid operation")
    if name in ("pg","base") and env.get("APP_ENV")=="production":
        require(env.get("PGSSLMODE")=="verify-full" and env.get("PGHOST")
                and not any(env.get(k) for k in ("PGSERVICE","PGSERVICEFILE","PGHOSTADDR","PGOPTIONS"))
                and re.fullmatch("[a-zA-Z0-9_-]+", env.get("PGDATABASE","")), "Unsafe backup database options")
    now = datetime.datetime.now(datetime.timezone.utc)
    stamp = now.strftime("%Y%m%dT%H%M%SZ")
    if restoring:
        key = env["RESTORE_SET_SHA256"]
        require(re.fullmatch("[a-f0-9]{64}", key), "Invalid recovery set")
        receipt = VAULT / ("set-" + key)
        require(file_sha(receipt) == key, "Untrusted recovery set")
        part = json.loads(receipt.read_text())[name]
        stamp = part["name"].removeprefix(name+"-")
        require(part["key"] == env["KEY_VERSION"] and part["scope"] == env["BACKUP_SCOPE"],
                "Wrong recovery scope")
    require(re.fullmatch(STAMP, stamp), "Invalid archive stamp")
    final = VAULT / (name + "-" + stamp)
    path = final if restoring else final.with_suffix(".partial")
    if restoring:
        require(file_sha(path / "COMPLETE") == part["sha256"], "Untrusted archive")
        manifest = json.loads((path / "COMPLETE").read_text())
        require(manifest["name"] == final.name and manifest["files"], "Wrong batch")
        for filename, sha in manifest["files"].items():
            require(Path(filename).name == filename and not (path / filename).is_symlink() and file_sha(path / filename) == sha, "Archive checksum mismatch")
    else:
        require(env.get("BACKUP_SCOPE") and env.get("KEY_VERSION"), "Missing recovery identity")
        require((env.get("FROZEN") == "true") == bool(env.get("FREEZE_RECEIPT")), "Missing external fence")
        require(free(VAULT) >= int(env.get("MIN_FREE_BYTES", 2**30)), "Insufficient backup capacity")
        require(not final.exists(), "Duplicate batch")
        path.mkdir(mode=0o700)
    try:
        if name == "objects":
            import boto3
            client = boto3.client("s3")
            if restoring:
                restore_objects(client, path, env["BACKUP_BUCKET"], env.get("COMPARE_SOURCE") == "true",
                                int(env.get("SAMPLE_STRIDE", "1")))
            else:
                batch, prefix = env["INVENTORY_BATCH"], env.get("SOURCE_PREFIX", "")
                inventory = None
                if env.get("DELTA_KEY") and now.weekday() != 6:
                    inventory = delta_pages(client, env["BACKUP_BUCKET"], env["DELTA_KEY"], env["DELTA_VERSION"],
                                            env["DELTA_SHA256"], env["SOURCE_BUCKET"], prefix, batch)
                backup_objects(client, path, env["SOURCE_BUCKET"], env["BACKUP_BUCKET"], prefix, batch, inventory, delta=inventory is not None)
        elif name == "streams":
            run("/app/stream-archive", mode, str(path))
        elif name == "pg":
            (restore_db if restoring else dump)(path)
        else:
            require(not restoring, "Physical recovery requires isolated PITR")
            run("pg_basebackup", "--pgdata=" + str(path / "data"), "--wal-method=stream",
                "--checkpoint=spread", "--manifest-checksums=SHA256", "--no-password")
            run("pg_verifybackup", str(path / "data"))
        if not restoring:
            files = (["data/backup_manifest"] if name == "base" else ["index.jsonl"] if name == "objects"
                     else sorted(p.name for p in path.iterdir()))
            marker = path / "COMPLETE"
            marker.write_text(json.dumps(dict(name=final.name, scope=env["BACKUP_SCOPE"],
                                         freeze=env.get("FREEZE_RECEIPT"), keyVersion=env["KEY_VERSION"],
                                         mapSHA256=restore_objects(client,path,env["BACKUP_BUCKET"],verify_bytes=False)
                                         if name == "objects" else None, files={k: file_sha(path / k) for k in files}),
                                         sort_keys=True))
            sha = file_sha(marker)
            sync_tree(path)
            path.rename(final)
            sync(VAULT)
            if name != "base":
                publish_set(stamp[:8])
            prune(name, now.timestamp())
            print("complete", final.name, "manifest_sha256", sha, "completed_at", int(time.time()),
                  "vault_free_bytes", free(VAULT))
    finally:
        if not restoring and path.exists():
            shutil.rmtree(path)


if __name__ == "__main__":
    os.umask(0o077)
    maintenance(*sys.argv[1:])
