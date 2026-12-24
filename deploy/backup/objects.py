"""Version-specific S3 replication. Each page is durable before the next cursor."""
import hashlib
import json
import os
from pathlib import Path


def require(ok, message):
    if not ok:
        raise ValueError(message)


def content(client, bucket, key, version):
    require(version and version != "null", "Unversioned object")
    result = client.get_object(Bucket=bucket, Key=key, VersionId=version)
    stream = result["Body"]
    try:
        require(result["VersionId"] == version, "Version mismatch")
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
    origin = dict(Bucket=source, Key=key, VersionId=version)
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


def pages(client, bucket, prefix):
    for operation, keys in (("list_object_versions", ("Versions", "DeleteMarkers")),
                            ("list_multipart_uploads", ("Uploads",))):
        pager = client.get_paginator(operation)
        for page in pager.paginate(Bucket=bucket, Prefix=prefix, PaginationConfig={"PageSize": 500}):
            yield [item | {"deleted": key == "DeleteMarkers", "pending": key == "Uploads"}
                   for key in keys for item in page.get(key, [])]


def backup_objects(client, directory, source, backup, prefix, batch, inventory=None):
    require(source and backup and source != backup and batch, "Missing frozen inventory identity")
    for name in (source, backup):
        require(client.get_bucket_versioning(Bucket=name)["Status"] == "Enabled", "Versioning required")
    with (directory / "index.jsonl").open("x", encoding="utf8") as index:
        print(json.dumps(dict(batch=batch, source=source, backup=backup, prefix=prefix,
                              incremental=inventory is not None, parent=os.environ.get("PARENT_BATCH") if inventory is not None else None)), file=index)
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


def restore_objects(client, directory, bucket, compare_source=False, stride=1):
    require(stride >= 1, "Invalid sample interval")
    count = size = candidates = 0
    with (directory / "index.jsonl").open(encoding="utf8") as index:
        header = json.loads(next(index))
        require(header["backup"] == bucket and header["source"] != bucket, "Wrong backup bucket")
        for number, raw in enumerate(index, 1):
            entry = json.loads(raw)
            path = directory / f"{number:09}.jsonl"
            require(entry["page"] == number and file_sha(path) == entry["sha256"], "Corrupt index page")
            with path.open(encoding="utf8") as page:
                rows = 0
                for line in page:
                    rows += 1
                    row = json.loads(line)
                    if row.get("pending") or row["deleted"]:
                        continue
                    candidates += 1
                    if (candidates - 1) % stride:
                        continue
                    expected = row["storedSHA256"], row["size"]
                    require(row["backup"] == bucket and row["source"] == header["source"], "Bucket mismatch")
                    require(content(client, bucket, row["backupKey"], row["backupVersion"]) == expected,
                            "Corrupt backup version")
                    if compare_source:
                        require(content(client, row["source"], row["key"], row["version"]) == expected,
                                "Source diverged")
                    count += 1
                    size += row["size"]
                require(rows == entry["records"], "Incomplete page")
    require(count, "No version sampled")
    print("verified_versions", count, "verified_bytes", size, "candidates", candidates)
    return count, size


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
