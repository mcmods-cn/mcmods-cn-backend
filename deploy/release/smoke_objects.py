"""Disposable S3 protocol fixture for the native maintenance image smoke."""
import io
import sys
from unittest.mock import Mock, patch
import boto3
import archive

# The private restore process cannot read a source version. It must use the
# pinned replica version and the authenticated inventory in its read-only vault.
client = Mock()
client.get_bucket_versioning.return_value = {"Status": "Enabled"}
client.get_paginator.return_value.paginate.side_effect = [
    [{"Versions": [dict(Key="k", VersionId="source-v1", Size=7, LastModified="t", IsLatest=True)]}], []]
client.head_object.return_value = {"VersionId": "replica-v1"}


def get_object(Bucket, Key, VersionId):
    if Bucket == "source":
        if sys.argv[1] != "backup" or Key != "k" or VersionId != "source-v1":
            raise ValueError("Invalid source read")
    elif Bucket != "backup" or not Key.startswith("versions/") or VersionId != "replica-v1":
        raise ValueError("Invalid replica read")
    return dict(VersionId=VersionId, ContentLength=7, Body=io.BytesIO(b"fixture"))


client.get_object.side_effect = get_object
with patch.object(boto3, "client", return_value=client):
    archive.maintenance(sys.argv[1], "objects")
if not client.get_object.called:
    raise SystemExit("Object verification did not run")
