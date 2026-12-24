"""Opt-in path-style S3 driver for synthetic objects on the owned kind gateway.

No default credentials, endpoint discovery or production SDK dispatch. The
caller supplies the lab's loopback-only TLS transport (including SNI).
"""
import datetime as dt
import hashlib
import hmac
import re
import urllib.parse as url
import xml.etree.ElementTree as ET

HOST = "objects.mcmods.test"
AUTHORITY = HOST + ":8443"
BUCKET = "/mcmods-lab"
ALGORITHM = "AWS4-HMAC-SHA256"


def canonical_query(fields):
    quote = lambda v: url.quote(str(v), safe="-_.~")
    return "&".join(sorted(quote(k) + "=" + quote(v) for k, v in fields.items()))


def object_path(key):
    if not re.fullmatch(r"(?:probe|retry|synthetic)-[a-z0-9_-]{1,80}", key):
        raise ValueError("Only synthetic lab objects are permitted")
    return BUCKET + "/" + key


def part_number(value):
    if type(value) is not int or not 1 <= value <= 10000:
        raise ValueError("Invalid multipart number")
    return value


def etag(value):
    if not re.fullmatch(r'"[0-9a-fA-F]{32}(?:-\d+)?"', value or ""):
        raise ValueError("Expected a quoted provider ETag")
    return value


class StorageError(RuntimeError):
    def __init__(self, status):
        self.status = status
        super().__init__("Unexpected S3 response (%d)" % status)


class MinioAdapter:
    def __init__(self, transport, secret, *, enabled=False, clock=None):
        if enabled is not True or not secret:
            raise PermissionError("Test object driver is disabled")
        self.transport, self._secret = transport, secret
        self.clock = clock or (lambda: dt.datetime.now(dt.timezone.utc))

    def _signed(self, method, path, body, fields, extra=None, expires=None):
        stamp = self.clock().astimezone(dt.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
        scope = stamp[:8] + "/us-east-1/s3/aws4_request"
        credential = "labstore/" + scope
        headers = {"host": AUTHORITY, **(extra or {})}
        digest = "UNSIGNED-PAYLOAD"
        if expires is None:
            digest = hashlib.sha256(body).hexdigest()
            headers.update({"x-amz-content-sha256": digest, "x-amz-date": stamp})
        else:
            if type(expires) is not int or not 1 <= expires <= 900:
                raise ValueError("Unsafe expiration")
            fields = dict(fields, **{"X-Amz-Date": stamp, "X-Amz-Expires": expires,
                          "X-Amz-Algorithm": ALGORITHM, "X-Amz-Credential": credential,
                          "X-Amz-SignedHeaders": "host"})
        signed = ";".join(sorted(headers))
        canonical = "".join(f"{k}:{headers[k]}\n" for k in sorted(headers))
        query = canonical_query(fields)
        payload = "\n".join([method, path, query, canonical, signed, digest])
        text = "\n".join([ALGORITHM, stamp, scope, hashlib.sha256(payload.encode()).hexdigest()])
        key = ("AWS4" + self._secret).encode()
        for token in scope.split("/"):
            key = hmac.digest(key, token.encode(), "sha256")
        signature = hmac.digest(key, text.encode(), "sha256").hex()
        if expires is None:
            headers["Authorization"] = (f"{ALGORITHM} Credential={credential}, "
                                        f"SignedHeaders={signed}, Signature={signature}")
        else:
            query += "&X-Amz-Signature=" + signature
        del headers["host"]  # transport sets the exact authority once
        return path + ("?" + query if query else ""), headers

    def request(self, method, path, data=b"", fields=None, extra=None):
        if path != BUCKET and path != object_path(path.removeprefix(BUCKET + "/")):
            raise ValueError("Unexpected target")
        if method not in {"PUT", "POST", "DELETE", "GET", "HEAD"} or (path == BUCKET and method == "DELETE"):
            raise ValueError("Unexpected method")
        target, headers = self._signed(method, path, data, fields or {}, extra)
        return self.transport(target, HOST, method, data, headers)

    def _op(self, method, key, body=b"", *, params=None, extra=None):
        status, headers, data = self.request(method, object_path(key), body, params, extra)
        if status not in (200, 204):
            raise StorageError(status)
        return headers, data

    def start(self, key):
        _, xml = self._op("POST", key, params={"uploads": ""})
        uid = ET.fromstring(xml).findtext("{*}UploadId")
        if not uid:
            raise StorageError(200)
        return uid

    def sign_part(self, key, uid, number, expires=300):
        target, _ = self._signed("PUT", object_path(key), b"",
                                 {"partNumber": part_number(number), "uploadId": uid}, expires=expires)
        return "https://" + AUTHORITY + target

    def upload(self, key, uid, number, payload):
        path = self.sign_part(key, uid, number).removeprefix("https://" + AUTHORITY)
        status, headers, _ = self.transport(path, HOST, "PUT", payload, {})
        if status != 200:
            raise StorageError(status)
        return etag(headers.get("etag"))

    def parts(self, key, uid):
        result, marker = {}, 0
        while True:
            fields = {"uploadId": uid}
            if marker:
                fields["part-number-marker"] = marker
            _, xml = self._op("GET", key, params=fields)
            root = ET.fromstring(xml)
            if not root.tag.endswith("ListPartsResult"):
                raise StorageError(200)
            for row in root.findall("{*}Part"):
                number = part_number(int(row.findtext("{*}PartNumber")))
                if number <= marker or number in result:
                    raise ValueError("Repeated part")
                result[number] = etag(row.findtext("{*}ETag"))
            if root.findtext("{*}IsTruncated") != "true":
                return result
            next_marker = part_number(int(root.findtext("{*}NextPartNumberMarker")))
            if next_marker <= marker:
                raise ValueError("Non-advancing page")
            marker = next_marker

    def complete(self, key, uid, ordered):
        if not ordered or list(ordered) != list(range(1, len(ordered) + 1)):
            raise ValueError("Missing or unordered parts")
        root = ET.Element("CompleteMultipartUpload")
        for number, tag in ordered.items():
            part = ET.SubElement(root, "Part")
            ET.SubElement(part, "PartNumber").text = str(part_number(number))
            ET.SubElement(part, "ETag").text = etag(tag)
        _, xml = self._op("POST", key, ET.tostring(root), params={"uploadId": uid})
        result = ET.fromstring(xml)
        if not result.tag.endswith("CompleteMultipartUploadResult"):
            raise StorageError(200)  # S3 can return an embedded error with HTTP 200
        return etag(result.findtext("{*}ETag"))

    def abort(self, key, uid):
        self._op("DELETE", key, params={"uploadId": uid})

    def copy(self, source, target, expected):
        _, xml = self._op("PUT", target, extra={"x-amz-copy-source": object_path(source),
                                               "x-amz-copy-source-if-match": etag(expected)})
        result = ET.fromstring(xml)
        if not result.tag.endswith("CopyObjectResult"):
            raise StorageError(200)
        return etag(result.findtext("{*}ETag"))

    def head(self, key):
        headers, _ = self._op("HEAD", key)
        return int(headers["content-length"]), etag(headers.get("etag"))

    def read(self, key, expected):
        _, data = self._op("GET", key, extra={"if-match": etag(expected)})
        return data

    def delete(self, key, expected):
        self._op("DELETE", key, extra={"if-match": etag(expected)})

    def configure_lifecycle(self):
        import base64
        xml = (b'<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">'
               b'<Rule><ID>lab-retry</ID><Filter><Prefix>retry-</Prefix></Filter><Status>Enabled</Status>'
               b'<AbortIncompleteMultipartUpload><DaysAfterInitiation>1</DaysAfterInitiation>'
               b'</AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>')
        checksum = base64.b64encode(hashlib.md5(xml, usedforsecurity=False).digest()).decode()
        status, _, _ = self.request("PUT", BUCKET, xml, {"lifecycle": ""}, {"content-md5": checksum})
        if status not in (200, 204) or not self.check_lifecycle(1, "retry-"):
            raise StorageError(status)

    def check_lifecycle(self, max_days, upload_prefix):
        object_path(upload_prefix + "scope")
        status, _, xml = self.request("GET", BUCKET, fields={"lifecycle": ""})
        if status != 200:
            raise StorageError(status)
        for rule in ET.fromstring(xml).findall("{*}Rule"):
            if rule.findtext("{*}Status") != "Enabled":
                continue
            filt = rule.find("{*}Filter")
            if filt is not None and any(x.tag.split("}")[-1] != "Prefix" for x in filt):
                continue
            prefix = rule.findtext("{*}Filter/{*}Prefix") or rule.findtext("{*}Prefix") or ""
            days = int(rule.findtext("{*}AbortIncompleteMultipartUpload/{*}DaysAfterInitiation", "0"))
            if upload_prefix.startswith(prefix) and 0 < days <= max_days:
                return True
        return False
