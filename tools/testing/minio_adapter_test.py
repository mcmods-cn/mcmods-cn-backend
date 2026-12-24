import datetime as dt
import unittest
from unittest.mock import Mock
from minio_adapter import MinioAdapter, StorageError, HOST

KEY = "synthetic-one"
TAG = '"' + "a" * 32 + '"'


def response(xml, status=200):
    return status, {}, xml.encode()


class AdapterTests(unittest.TestCase):
    def setUp(self):
        self.transport = Mock()
        self.driver = MinioAdapter(self.transport, "unit", enabled=True,
                                   clock=lambda: dt.datetime(2025, 1, 2, tzinfo=dt.timezone.utc))

    def test_disabled_and_scoped(self):
        with self.assertRaises(PermissionError):
            MinioAdapter(self.transport, "unit")
        for key in ("../../x", "synthetic-/a", "production", "synthetic-a?b", "synthetic-%00"):
            with self.assertRaises(ValueError):
                self.driver.start(key)
        for number, seconds in [(0, 1), (1, 901), (10001, 1), (True, 1)]:
            with self.assertRaises(ValueError):
                self.driver.sign_part(KEY, "id", number, seconds)
        with self.assertRaises(ValueError):
            self.driver.request("DELETE", "/mcmods-lab")
        with self.assertRaises(ValueError):
            self.driver.complete(KEY, "id", {2: TAG})
        with self.assertRaises(ValueError):
            self.driver.delete(KEY, "*")
        self.transport.assert_not_called()

    def test_signed_part_and_pagination(self):
        part = self.driver.sign_part(KEY, "a+/=", 1)
        self.assertIn("host&partNumber=1&uploadId=a%2B%2F%3D", part)
        self.assertTrue(part.endswith("Signature=ae86fed140923f6b9df51c597b2cc562deb1d608a326b230f28f8a22a49a0a38"))
        self.transport.side_effect = [
            response('<Result xmlns="s3"><UploadId>id</UploadId></Result>'),
            (200, {"etag": TAG}, b""),
            response(f'<ListPartsResult><Part><PartNumber>1</PartNumber><ETag>{TAG}</ETag></Part>'
                     '<IsTruncated>true</IsTruncated><NextPartNumberMarker>1</NextPartNumberMarker></ListPartsResult>'),
            response(f'<ListPartsResult><Part><PartNumber>2</PartNumber><ETag>{TAG}</ETag></Part></ListPartsResult>'),
            response(f'<CompleteMultipartUploadResult><ETag>{TAG}</ETag></CompleteMultipartUploadResult>'),
            response("", 204)]
        uid = self.driver.start(KEY)
        self.assertEqual(self.driver.upload(KEY, uid, 1, b"x"), TAG)
        parts = self.driver.parts(KEY, uid)
        self.assertEqual(parts, {1: TAG, 2: TAG})
        self.assertEqual(self.driver.complete(KEY, uid, parts), TAG)
        self.driver.abort(KEY, uid)
        for call in self.transport.call_args_list:
            self.assertEqual(call.args[1], HOST)
        self.assertIn("part-number-marker=1", self.transport.call_args_list[3].args[0])

    def test_conditional_copy_read_delete_and_embedded_error(self):
        self.transport.side_effect = [
            response(f"<CopyObjectResult><ETag>{TAG}</ETag></CopyObjectResult>"),
            (200, {"content-length": "1", "etag": TAG}, b""),
            response("x"), response("wrong version", 412), response("<Error/>")]
        self.assertEqual(self.driver.copy("retry-abc", KEY, TAG), TAG)
        self.assertEqual(self.driver.head(KEY), (1, TAG))
        self.assertEqual(self.driver.read(KEY, TAG), b"x")
        with self.assertRaises(StorageError) as err:
            self.driver.delete(KEY, TAG)
        self.assertEqual(err.exception.status, 412)
        with self.assertRaises(StorageError):
            self.driver.complete(KEY, "id", {1: TAG})
        signed = self.transport.call_args_list[0].args[4]
        self.assertEqual(signed["x-amz-copy-source-if-match"], TAG)
        self.assertIn("x-amz-copy-source-if-match", signed["Authorization"])
        self.assertIn("if-match", self.transport.call_args_list[3].args[4]["Authorization"])

    def test_fail_closed_lifecycle(self):
        for prefix, status, days, expected in [("retry-", "Enabled", 1, True),
                                                ("synthetic-", "Enabled", 1, False),
                                                ("", "Disabled", 1, False),
                                                ("else", "Enabled", 1, False),
                                                ("", "Enabled", 3, False)]:
            self.transport.return_value = response(
                f'<LifecycleConfiguration xmlns="s3"><Rule><Status>{status}</Status><Filter>'
                f'<Prefix>{prefix}</Prefix></Filter><AbortIncompleteMultipartUpload>'
                f'<DaysAfterInitiation>{days}</DaysAfterInitiation></AbortIncompleteMultipartUpload>'
                '</Rule></LifecycleConfiguration>')
            self.assertEqual(self.driver.check_lifecycle(1, "retry-"), expected)
