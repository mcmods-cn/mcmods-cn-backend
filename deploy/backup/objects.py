"""Version-specific S3 replication. Each page is durable before the next cursor."""
import hashlib
import json
import os
import re
import sqlite3
import tempfile
from pathlib import Path


def require(ok, message):
    if not ok:
        raise ValueError(message)


def content(client, bucket, key, version):
    require(version and version != "null", "Unversioned object")
    private = version.startswith("unversioned:")
    result = client.get_object(Bucket=bucket, Key=key, **(
        {"IfMatch": version.removeprefix("unversioned:")} if private else {"VersionId": version}))
    stream = result["Body"]
    try:
        require((private and result["ETag"] == version.removeprefix("unversioned:")) or result.get("VersionId") == version, "Version mismatch")
        digest, size = hashlib.sha256(), 0
        for data in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(data)
            size += len(data)
        require(size == result["ContentLength"], "Short read")
        return digest.hexdigest(), size
    finally:
        stream.close()


def replica(client, source, backup, record):
    key, version = record["Key"], record["VersionId"]
    require(version and version != "null", "Unversioned inventory")
    row = dict(source=source, key=key, version=version, deleted=record["deleted"],
               latest=record["IsLatest"], modified=str(record["LastModified"]), backup=backup)
    if row["deleted"]:
        # Preserve a tombstone in the signed index. Never delete a protected copy.
        return row
    identity = json.dumps([source, key, version], separators=(",", ":")).encode()
    target = "versions/" + hashlib.sha256(identity).hexdigest()
    spec = dict(Bucket=backup, Key=target)
    origin = dict(Bucket=source, Key=key)
    if not version.startswith("unversioned:"):
        origin["VersionId"] = version
    # Immutable target prefix is writable only by the backup service. Reuse a prior
    # verified version on full reconciliation, but always recheck its bytes.
    try:
        dest = client.head_object(**spec)
    except client.exceptions.ClientError as exc:
        if exc.response["ResponseMetadata"]["HTTPStatusCode"] != 404:
            raise
        if record["Size"] <= 5 * 1024**3:
            dest = client.copy_object(**spec, CopySource=origin)
        else:
            upload = client.create_multipart_upload(**spec)["UploadId"]
            parts = []
            step = 1024**3
            try:
                for start in range(0, record["Size"], step):
                    end = min(start + step, record["Size"]) - 1
                    part = client.upload_part_copy(**spec, UploadId=upload, PartNumber=len(parts) + 1,
                                                   CopySource=origin, CopySourceRange=f"bytes={start}-{end}")
                    parts.append(dict(ETag=part["CopyPartResult"]["ETag"], PartNumber=len(parts) + 1))
                dest = client.complete_multipart_upload(**spec, UploadId=upload, MultipartUpload={"Parts": parts})
            except BaseException:
                client.abort_multipart_upload(**spec, UploadId=upload)
                raise
    sha, size = content(client, source, key, version)
    require(size == record["Size"] and content(client, backup, target, dest["VersionId"]) == (sha, size),
            "Replica does not match its source version")
    row.update(backupKey=target, backupVersion=dest["VersionId"], storedSHA256=sha, size=size)
    return row


def private_pages(client, bucket, prefix):
    for page in client.get_paginator("list_objects_v2").paginate(
            Bucket=bucket, Prefix=prefix, PaginationConfig={"PageSize": 500}):
        yield [item | dict(VersionId="unversioned:" + item["ETag"], IsLatest=True, deleted=False, pending=False)
               for item in page.get("Contents", [])]


def pages(client, bucket, prefix):
    for operation, keys in (("list_object_versions", ("Versions", "DeleteMarkers")),
                            ("list_multipart_uploads", ("Uploads",))):
        pager = client.get_paginator(operation)
        for page in pager.paginate(Bucket=bucket, Prefix=prefix, PaginationConfig={"PageSize": 500}):
            yield [item | {"deleted": key == "DeleteMarkers", "pending": key == "Uploads"}
                   for key in keys for item in page.get(key, [])]


def backup_objects(client, directory, source, backup, prefix, batch, inventory=None, *, delta=False):
    require(source and backup and source != backup and batch, "Missing frozen inventory identity")
    parent = None
    if delta:
        require(inventory is not None, "Missing incremental events")
        parent = dict(name=os.environ["PARENT_ARCHIVE"], batch=os.environ["PARENT_BATCH"],
                      sha256=os.environ["PARENT_MANIFEST_SHA256"])
    private = os.getenv("SOURCE_UNVERSIONED") == "true"
    if private:
        require(not delta and inventory is None and os.environ.get("FREEZE_RECEIPT") and
                not client.get_bucket_versioning(Bucket=source).get("Status"), "Require frozen unversioned source")
        inventory = private_pages(client, source, prefix)
    for name in ([backup] if private else [source, backup]):
        require(client.get_bucket_versioning(Bucket=name)["Status"] == "Enabled", "Versioning required")
    with (directory / "index.jsonl").open("x", encoding="utf8") as index:
        print(json.dumps(dict(batch=batch, source=source, backup=backup, prefix=prefix,
                              incremental=delta, parent=parent, private=private)), file=index)
        for n, page in enumerate(inventory if inventory is not None else pages(client, source, prefix), 1):
            path = directory / f"{n:09}.jsonl"
            with path.open("xb") as out:
                for item in page:
                    require(item["Key"].startswith(prefix), "Outside authorized prefix")
                    row = (dict(pending=True, key=item["Key"], upload=item["UploadId"]) if item["pending"]
                           else replica(client, source, backup, item))
                    out.write(json.dumps(row).encode() + b"\n")
            print(json.dumps(dict(page=n, sha256=file_sha(path), records=len(page))), file=index, flush=True)
            print("inventory_pages", n, "vault_free_bytes", free(directory), flush=True)


def free(path):
    import shutil
    return shutil.disk_usage(path).free


def file_sha(path):
    sha = hashlib.sha256()
    with path.open("rb") as f:
        for data in iter(lambda: f.read(1024 * 1024), b""):
            sha.update(data)
    return sha.hexdigest()


def chain(directory):
    scope, expected, seen, result = None, None, set(), []
    while True:
        require(not directory.is_symlink() and len(result) < 128, "Invalid inventory depth")
        index = directory / "index.jsonl"
        with index.open(encoding="utf8") as src:
            h = json.loads(next(src))
        identity = (h["source"], h["backup"], h["prefix"], h.get("private", False))
        require((scope is None or scope == identity) and h["batch"] and h["batch"] not in seen
                and (expected is None or expected == h["batch"]), "Broken inventory continuity")
        scope = identity
        seen.add(h["batch"])
        result.append((directory, h))
        parent = h.get("parent")
        if not h["incremental"]:
            require(parent is None, "Unexpected parent of full inventory")
            return result[::-1]
        require(isinstance(parent, dict) and re.fullmatch(r"objects-[0-9]{8}T[0-9]{6}Z", parent["name"]),
                "Missing inventory parent")
        directory = directory.parent / parent["name"]
        expected = parent["batch"]
        marker = directory / "COMPLETE"
        require(marker.is_file() and file_sha(marker) == parent["sha256"], "Untrusted parent manifest")
        manifest = json.loads(marker.read_text())
        require(manifest["name"] == directory.name and
                manifest["files"]["index.jsonl"] == file_sha(directory / "index.jsonl"), "Wrong ancestor")


def inventory_rows(directory, h):
    with (directory / "index.jsonl").open(encoding="utf8") as index:
        next(index)
        for number, raw in enumerate(index, 1):
            entry = json.loads(raw)
            path = directory / f"{number:09}.jsonl"
            require(entry["page"] == number and file_sha(path) == entry["sha256"], "Corrupt index page")
            with path.open(encoding="utf8") as page:
                rows = 0
                for line in page:
                    rows += 1
                    row = json.loads(line)
                    require(row["key"].startswith(h["prefix"]), "Off-scope object")
                    if not row.get("pending"):
                        require(row["backup"] == h["backup"] and row["source"] == h["source"]
                                and row["version"] and type(row["deleted"]) is bool and type(row["latest"]) is bool,
                                "Invalid version scope")
                        yield row
                require(rows == entry["records"], "Incomplete page")


def restore_objects(client, directory, bucket, compare_source=False, stride=1, *, verify_bytes=True):
    require(stride >= 1, "Invalid sample interval")
    count = size = candidates = 0
    # Use a disk-backed map. Replay events in interval order, including tombstones.
    with tempfile.TemporaryDirectory() as tmp:
        db = sqlite3.connect(str(Path(tmp) / "restore.db"))
        try:
            db.execute("create table current(key text primary key, version text, deleted int, sha text)")
            db.execute("create table seen(key text primary key)")
            for path, h in chain(directory):
                require(h["backup"] == bucket and h["source"] != bucket, "Wrong backup bucket")
                for row in inventory_rows(path, h):
                    db.execute("insert or ignore into seen values (?)", (row["key"],))
                    if row["latest"]:
                        sql = "insert or replace" if h["incremental"] else "insert"
                        db.execute(sql + " into current values (?,?,?,?)",
                                   (row["key"],row["version"],row["deleted"],row.get("storedSHA256")))
                    if row["deleted"] or not verify_bytes:
                        continue
                    candidates += 1
                    if (candidates - 1) % stride and not row["latest"]:
                        continue
                    expected = row["storedSHA256"], row["size"]
                    require(content(client, bucket, row["backupKey"], row["backupVersion"]) == expected,
                            "Corrupt backup version")
                    if compare_source:
                        require(content(client, row["source"], row["key"], row["version"]) == expected,
                                "Source diverged")
                    count += 1
                    size += row["size"]
            require(db.execute("select key from seen except select key from current limit 1").fetchone() is None,
                    "Incomplete inventory has no latest version")
            result = hashlib.sha256()
            for record in db.execute("select * from current order by key"):
                result.update((json.dumps(record, separators=(",", ":"))+"\n").encode())
            if not verify_bytes:
                return result.hexdigest()
            if (directory / "COMPLETE").exists():
                require(json.loads((directory/"COMPLETE").read_text())["mapSHA256"] == result.hexdigest(),
                        "Restored map mismatch")
            print("map_sha256", result.hexdigest(), "verified_versions", count, "verified_bytes", size)
            return count, size
        finally:
            db.close()


def delta_pages(client, bucket, key, version, sha, source, prefix, batch):
    # Producer exports immutable version events between two inventory checkpoints.
    import tempfile
    obj = client.get_object(Bucket=bucket, Key=key, VersionId=version)
    with tempfile.TemporaryFile() as f:
        digest = hashlib.sha256()
        try:
            for part in iter(lambda: obj["Body"].read(1024 * 1024), b""):
                digest.update(part)
                f.write(part)
        finally:
            obj["Body"].close()
        require(digest.hexdigest() == sha and obj["VersionId"] == version, "Untrusted inventory")
        f.seek(0)
        header = json.loads(f.readline(65536))
        require(header == dict(source=source, prefix=prefix, batch=batch, parent=os.environ["PARENT_BATCH"]),
                "Unexpected inventory interval")
        group = []
        for line in f:
            group.append(json.loads(line))
            if len(group) == 500:
                yield group
                group = []
        if group:
            yield group
