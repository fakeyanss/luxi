#!/usr/bin/env python3
"""S3 client compatibility checks for luxi.

Uses boto3 (the same SDK stack as the AWS CLI) with SigV4 enabled. The flows
mirror `aws s3 mb/ls/cp/mv/rm`, `mc` basic usage and browser presigned upload.
"""

import argparse
import hashlib
import os
import sys
import tempfile
import urllib.error
import urllib.request

import boto3
from boto3.s3.transfer import S3Transfer, TransferConfig
from botocore.config import Config
from botocore.exceptions import ClientError


def status_of(response):
    return response["ResponseMetadata"]["HTTPStatusCode"]


def metadata_of(response):
    # botocore title-cases user metadata keys (x-amz-meta-source -> Source).
    return {key.lower(): value for key, value in response.get("Metadata", {}).items()}


class Compat:
    def __init__(self, endpoint, access_key, secret_key, region, bucket):
        self.bucket = bucket
        self.client = boto3.client(
            "s3",
            endpoint_url=endpoint,
            aws_access_key_id=access_key,
            aws_secret_access_key=secret_key,
            region_name=region,
            config=Config(
                signature_version="s3v4",
                s3={"addressing_style": "path"},
                connect_timeout=5,
                read_timeout=30,
                retries={"max_attempts": 0},
            ),
        )

    def check(self, name, fn):
        try:
            fn()
        except Exception as exc:  # noqa: BLE001 - report every failure with context
            print("FAIL %s: %s: %s" % (name, type(exc).__name__, exc), file=sys.stderr)
            raise
        print("PASS " + name)

    def create_bucket(self):
        self.check("CreateBucket", lambda: self.client.create_bucket(Bucket=self.bucket))

    def list_buckets(self):
        def run():
            names = [b["Name"] for b in self.client.list_buckets()["Buckets"]]
            assert self.bucket in names, names

        self.check("ListBuckets", run)

    def head_bucket(self):
        self.check("HeadBucket", lambda: self.client.head_bucket(Bucket=self.bucket))

    def object_roundtrip(self, key, payload):
        def put():
            response = self.client.put_object(
                Bucket=self.bucket,
                Key=key,
                Body=payload,
                ContentType="text/plain",
                Metadata={"source": "compat"},
            )
            assert status_of(response) == 200, response

        self.check("PutObject " + key, put)

        def get():
            response = self.client.get_object(Bucket=self.bucket, Key=key)
            assert response["Body"].read() == payload
            assert response["ContentType"] == "text/plain", response
            assert metadata_of(response).get("source") == "compat", response

        self.check("GetObject " + key, get)

        def head():
            response = self.client.head_object(Bucket=self.bucket, Key=key)
            assert response["ContentLength"] == len(payload), response
            assert metadata_of(response).get("source") == "compat", response

        self.check("HeadObject " + key, head)

    def range(self, key, payload):
        def run():
            response = self.client.get_object(Bucket=self.bucket, Key=key, Range="bytes=0-4")
            assert response["Body"].read() == payload[:5]
            assert response["ContentRange"] == "bytes 0-4/%d" % len(payload), response

        self.check("GetObject Range", run)

    def conditional(self, key):
        etag = self.client.head_object(Bucket=self.bucket, Key=key)["ETag"]

        def matched():
            response = self.client.get_object(Bucket=self.bucket, Key=key, IfMatch=etag)
            assert status_of(response) == 200, response

        self.check("IfMatch accepted", matched)

        def mismatch():
            try:
                self.client.get_object(Bucket=self.bucket, Key=key, IfMatch='"not-the-etag"')
            except ClientError as exc:
                assert status_of(exc.response) == 412, exc.response
            else:
                raise AssertionError("IfMatch mismatch should return 412")

        self.check("IfMatch mismatch 412", mismatch)

        def not_modified():
            try:
                response = self.client.get_object(Bucket=self.bucket, Key=key, IfNoneMatch=etag)
                code = status_of(response)
            except ClientError as exc:
                code = status_of(exc.response)
            assert code == 304, code

        self.check("IfNoneMatch 304", not_modified)

    def list_objects(self, key):
        def v2():
            response = self.client.list_objects_v2(Bucket=self.bucket)
            keys = [item["Key"] for item in response.get("Contents", [])]
            assert key in keys, keys

        self.check("ListObjectsV2", v2)

        def v1():
            response = self.client.list_objects(Bucket=self.bucket)
            keys = [item["Key"] for item in response.get("Contents", [])]
            assert key in keys, keys

        self.check("ListObjectsV1", v1)

    def copy(self, source, target):
        def run():
            response = self.client.copy_object(
                Bucket=self.bucket,
                Key=target,
                CopySource={"Bucket": self.bucket, "Key": source},
            )
            assert status_of(response) == 200, response
            body = self.client.get_object(Bucket=self.bucket, Key=target)["Body"].read()
            assert body == b"hello compat", body

        self.check("CopyObject", run)

    def delete_object(self, key):
        self.check("DeleteObject " + key, lambda: self.client.delete_object(Bucket=self.bucket, Key=key))

    def delete_objects(self, keys):
        def run():
            response = self.client.delete_objects(
                Bucket=self.bucket,
                Delete={"Objects": [{"Key": key} for key in keys]},
            )
            assert status_of(response) == 200, response
            listing = self.client.list_objects_v2(Bucket=self.bucket).get("Contents", [])
            remaining = {item["Key"] for item in listing}
            assert not (remaining & set(keys)), remaining

        self.check("DeleteObjects", run)

    def presigned(self, key):
        def put():
            url = self.client.generate_presigned_url(
                "put_object", Params={"Bucket": self.bucket, "Key": key}, ExpiresIn=300
            )
            request = urllib.request.Request(url, data=b"presigned-body", method="PUT")
            with urllib.request.urlopen(request, timeout=30) as response:
                assert response.status == 200, response.status

        self.check("Presigned PUT", put)

        def get():
            url = self.client.generate_presigned_url(
                "get_object", Params={"Bucket": self.bucket, "Key": key}, ExpiresIn=300
            )
            with urllib.request.urlopen(url, timeout=30) as response:
                assert response.read() == b"presigned-body"

        self.check("Presigned GET", get)

    def multipart_transfer(self, key, tmpdir):
        payload = bytes((i % 251 for i in range(6 * 1024 * 1024 + 17)))
        source = os.path.join(tmpdir, "source.bin")
        target = os.path.join(tmpdir, "target.bin")
        with open(source, "wb") as handle:
            handle.write(payload)

        config = TransferConfig(
            multipart_threshold=5 * 1024 * 1024,
            multipart_chunksize=1 * 1024 * 1024,
            max_concurrency=1,
            use_threads=False,
        )

        def upload():
            transfer = S3Transfer(self.client, config)
            transfer.upload_file(source, self.bucket, key)
            head = self.client.head_object(Bucket=self.bucket, Key=key)
            assert head["ContentLength"] == len(payload), head

        self.check("Multipart upload (S3Transfer)", upload)

        def download():
            transfer = S3Transfer(self.client, config)
            transfer.download_file(self.bucket, key, target)
            digest = hashlib.sha256(open(target, "rb").read()).hexdigest()
            assert digest == hashlib.sha256(payload).hexdigest(), digest

        self.check("Multipart download (S3Transfer)", download)

        def parts():
            upload_id = self.client.create_multipart_upload(Bucket=self.bucket, Key=key + ".parts")["UploadId"]
            part = self.client.upload_part(
                Bucket=self.bucket, Key=key + ".parts", UploadId=upload_id, PartNumber=1, Body=b"part-one"
            )
            self.client.complete_multipart_upload(
                Bucket=self.bucket,
                Key=key + ".parts",
                UploadId=upload_id,
                MultipartUpload={"Parts": [{"PartNumber": 1, "ETag": part["ETag"]}]},
            )
            body = self.client.get_object(Bucket=self.bucket, Key=key + ".parts")["Body"].read()
            assert body == b"part-one", body

        self.check("Manual multipart lifecycle", parts)

    def cleanup(self, keys, remove_bucket=False):
        try:
            self.client.delete_objects(
                Bucket=self.bucket, Delete={"Objects": [{"Key": key} for key in keys]}
            )
        except Exception:  # noqa: BLE001 - best effort only
            pass
        if remove_bucket:
            try:
                self.client.delete_bucket(Bucket=self.bucket)
            except Exception:  # noqa: BLE001 - best effort only
                pass

    def delete_bucket(self):
        self.check("DeleteBucket", lambda: self.client.delete_bucket(Bucket=self.bucket))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--access-key", required=True)
    parser.add_argument("--secret-key", required=True)
    parser.add_argument("--region", default="us-east-1")
    parser.add_argument("--bucket", default="luxi-compat")
    args = parser.parse_args()

    compat = Compat(args.endpoint, args.access_key, args.secret_key, args.region, args.bucket)
    keys = [
        "hello.txt",
        "copied.txt",
        "presigned.txt",
        "big.bin",
        "big.bin.parts",
    ]
    tmpdir = tempfile.mkdtemp(prefix="luxi-compat-")
    try:
        compat.create_bucket()
        compat.list_buckets()
        compat.head_bucket()
        compat.object_roundtrip("hello.txt", b"hello compat")
        compat.range("hello.txt", b"hello compat")
        compat.conditional("hello.txt")
        compat.list_objects("hello.txt")
        compat.copy("hello.txt", "copied.txt")
        compat.delete_object("copied.txt")
        compat.presigned("presigned.txt")
        compat.multipart_transfer("big.bin", tmpdir)
        compat.delete_objects(["presigned.txt"])
        compat.cleanup(keys)
        compat.delete_bucket()
    finally:
        compat.cleanup(keys, remove_bucket=True)

    print("boto3 compatibility checks passed")


if __name__ == "__main__":
    main()
