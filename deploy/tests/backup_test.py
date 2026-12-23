import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).absolute().parents[1] / "backup"))
import archive
import objects


class Missing(Exception):
    response = {"ResponseMetadata": {"HTTPStatusCode": 404}}


class Bucket:
    exceptions = SimpleNamespace(ClientError=Missing)

    def __init__(self):
        self.data = {("source","k","old"): b"original", ("source","k","latest"): b"replacement"}
        self.reads = []
        self.copies = 0

    def head_object(self, Bucket, Key):
        if (Bucket,Key,"saved") not in self.data:
            raise Missing()
        return dict(VersionId="saved")

    def copy_object(self, Bucket, Key, CopySource):
        self.copies += 1
        self.data[Bucket,Key,"saved"] = self.data[CopySource["Bucket"],CopySource["Key"],CopySource["VersionId"]]
        return dict(VersionId="saved")

    def get_object(self, Bucket, Key, VersionId):
        self.reads.append(Bucket)
        data = self.data[Bucket,Key,VersionId]
        return dict(VersionId=VersionId,Body=io.BytesIO(data),ContentLength=len(data))

    def get_bucket_versioning(self, Bucket):
        return dict(Status="Enabled")


class Backup(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.source = Bucket()
        self.row = dict(Key="k",VersionId="old",LastModified="t",Size=8,IsLatest=False,deleted=False,pending=False)
        stack = contextlib.ExitStack()
        self.addCleanup(stack.close)
        stack.enter_context(patch.object(archive,"VAULT",self.root))
        stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
        stack.enter_context(patch.dict(os.environ,dict(EXPECTED_GENERATION="180",MIN_FREE_BYTES="1")))

    def test_source_offline_version_identity_tombstone_and_integrity(self):
        b = self.source
        inventory = [[self.row, self.row | dict(deleted=True,VersionId="deleted",IsLatest=True)],
                     [dict(pending=True,Key="k",UploadId="pending")]]
        objects.backup_objects(b,self.root,"source","backup","","frozen",inventory)
        objects.replica(b,"source","backup",self.row)
        self.assertEqual(b.copies,1)
        rows = [json.loads(line) for line in (self.root/"000000001.jsonl").read_text().splitlines()]
        self.assertEqual(rows[0]["storedSHA256"],hashlib.sha256(b"original").hexdigest())
        self.assertTrue(rows[1]["deleted"])
        b.data = {k:v for k,v in b.data.items() if k[0]=="backup"}
        b.reads.clear()
        self.assertEqual(objects.restore_objects(b,self.root,"backup"),(1,8))
        self.assertEqual(b.reads,["backup"])
        b.data["backup",rows[0]["backupKey"],"saved"]=b"tampered"
        with self.assertRaisesRegex(ValueError,"Corrupt backup"):
            objects.restore_objects(b,self.root,"backup")
        (self.root/"000000001.jsonl").write_text("[]")
        with self.assertRaisesRegex(ValueError,"Corrupt index"):
            objects.restore_objects(b,self.root,"backup")

    def test_paged_inventory_and_delta_integrity(self):
        b = self.source
        b.get_paginator=Mock()
        pager=b.get_paginator.return_value
        pager.paginate.side_effect=[[{"Versions":[self.row]},{"DeleteMarkers":[self.row]}],[{"Uploads":[self.row]}]]
        stream = objects.pages(b,"source","")
        self.assertEqual(len(next(stream)),1)
        self.assertEqual(b.get_paginator.call_count,1)
        self.assertTrue(next(stream)[0]["deleted"])
        self.assertTrue(next(stream)[0]["pending"])
        header = dict(source="source",prefix="",batch="new",parent="old")
        data = ("\n".join(map(json.dumps,[header]+[self.row]*501))+"\n").encode()
        b.data["backup","inventory","v"]=data
        def pages(sha):
            return [len(page) for page in objects.delta_pages(b,"backup","inventory","v",sha,"source","","new")]
        with patch.dict(os.environ,PARENT_BATCH="old"):
            self.assertEqual(pages(hashlib.sha256(data).hexdigest()),[500,1])
            with self.assertRaises(ValueError):
                pages("0"*64)

    def test_multipart_copy_is_bounded_and_aborts_on_error(self):
        b = self.source
        b.create_multipart_upload=Mock(return_value=dict(UploadId="u"))
        b.abort_multipart_upload=Mock()
        b.upload_part_copy=Mock(side_effect=[dict(CopyPartResult=dict(ETag="part")),RuntimeError()])
        with self.assertRaises(RuntimeError):
            objects.replica(b,"source","backup",self.row | dict(Size=6*1024**3))
        self.assertEqual(b.upload_part_copy.call_args.kwargs["CopySource"]["VersionId"],"old")
        b.abort_multipart_upload.assert_called_once()

    def test_business_receipts_and_isolation(self):
        expected=b"180|definition|catalog|t\n1|u|u|3\n1|c|c|2\n2|1|4\n2|5\n"
        (self.root/"sentinels").write_bytes(expected)
        archive.compare(self.root,expected)
        for delta in (b"definition",b"catalog",b"1|c",b"2|1|4",b"2|5",b"|t"):
            with self.assertRaises(ValueError):
                archive.compare(self.root,expected.replace(delta,b"other"))
        with patch.dict(os.environ,PGHOST="production",PGDATABASE="restore_check_test"),self.assertRaises(ValueError):
            archive.restore_db(self.root)

    def test_atomic_publication_retention_and_failure(self):
        def dump(path):
            (path/"database.dump").write_bytes(b"content")
            self.assertTrue(path.name.endswith(".partial"))
            self.assertFalse(any(self.root.glob("*/COMPLETE")))
        with patch.object(archive,"dump",side_effect=RuntimeError()),self.assertRaises(RuntimeError):
            archive.maintenance("backup","pg")
        self.assertFalse(list(self.root.iterdir()))
        with patch.object(archive,"dump",side_effect=dump):
            archive.maintenance("backup","pg")
        final, = self.root.iterdir()
        marker = final/"COMPLETE"
        self.assertTrue(marker.exists())
        future = time.time()+100*86400
        archive.prune("pg",future)
        self.assertTrue(marker.exists())
        with patch.dict(os.environ,OFFSITE_RECEIPTS_JSON=json.dumps({final.name:objects.file_sha(marker)})):
            archive.prune("pg",future)
        self.assertFalse(final.exists())
