package api

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/fakeyanss/luxi/internal/config"
)

func mustCreateBucket(t *testing.T, srvURL, bucket string) {
	t.Helper()
	if status, body, _ := request(t, http.DefaultClient, http.MethodPut, srvURL+"/"+bucket, "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket %s = %d %s", bucket, status, body)
	}
}

func TestPutObjectValidatesContentMD5(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "md5-bucket")

	good := base64.StdEncoding.EncodeToString(func() []byte { sum := md5.Sum([]byte("hello")); return sum[:] }())
	status, body, _ := request(t, client, http.MethodPut, srv.URL+"/md5-bucket/good.txt", "hello", map[string]string{"Content-MD5": good})
	if status != http.StatusOK {
		t.Fatalf("valid Content-MD5 = %d %s", status, body)
	}

	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/md5-bucket/bad.txt", "hello", map[string]string{"Content-MD5": good})
	if status != http.StatusOK {
		t.Fatalf("control upload = %d %s", status, body)
	}
	bad := base64.StdEncoding.EncodeToString(make([]byte, md5.Size))
	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/md5-bucket/bad.txt", "hello", map[string]string{"Content-MD5": bad})
	if status != http.StatusBadRequest || !strings.Contains(body, "BadDigest") {
		t.Fatalf("mismatched Content-MD5 = %d %s", status, body)
	}
	status, got, _ := request(t, client, http.MethodGet, srv.URL+"/md5-bucket/bad.txt", "", nil)
	if status != http.StatusOK || got != "hello" {
		t.Fatalf("object after rejected upload = %d %q", status, got)
	}
}

func TestPutObjectValidatesChecksumHeader(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "sum-bucket")

	// base64 of CRC32("hello") = 0x3610a686
	status, body, _ := request(t, client, http.MethodPut, srv.URL+"/sum-bucket/a.txt", "hello", map[string]string{
		"x-amz-checksum-crc32": "NhCmhg==",
	})
	if status != http.StatusOK {
		t.Fatalf("valid checksum = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/sum-bucket/b.txt", "hello", map[string]string{
		"x-amz-checksum-crc32": "AAAAAA==",
	})
	if status != http.StatusBadRequest || !strings.Contains(body, "BadDigest") {
		t.Fatalf("mismatched checksum = %d %s", status, body)
	}
}

func TestBucketSubresourcesAreRejected(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "sub-bucket")

	// A PUT of an unsupported subresource must not create a bucket.
	if status, body, _ := request(t, client, http.MethodPut, srv.URL+"/versioning-bucket?versioning", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("PUT ?versioning = %d %s", status, body)
	}
	if status, _, _ := request(t, client, http.MethodGet, srv.URL, "", nil); status != http.StatusOK {
		t.Fatalf("list buckets = %d", status)
	}
	// A DELETE of an unsupported subresource must not delete the bucket.
	if status, body, _ := request(t, client, http.MethodDelete, srv.URL+"/sub-bucket?tagging", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("DELETE ?tagging = %d %s", status, body)
	}
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/sub-bucket?acl", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("GET ?acl = %d %s", status, body)
	}
	// Bucket policy is not forwarded either: it would read as authorization.
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/sub-bucket?policy", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("GET ?policy = %d %s", status, body)
	}
	// lifecycle is only forwarded by backends that can do it; local cannot.
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/sub-bucket?lifecycle", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("GET ?lifecycle on local = %d %s", status, body)
	}
	// A missing bucket keeps its own status instead of being masked as 501.
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/no-such-bucket?lifecycle", "", nil); status != http.StatusNotFound || !strings.Contains(body, "NoSuchBucket") {
		t.Fatalf("GET ?lifecycle on missing bucket = %d %s", status, body)
	}
	// The bucket is untouched.
	if status, _, _ := request(t, client, http.MethodHead, srv.URL+"/sub-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("HeadBucket after rejected deletes = %d", status)
	}
}

func TestGetBucketLocation(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "loc-bucket")

	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/loc-bucket?location", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "LocationConstraint") {
		t.Fatalf("GetBucketLocation = %d %s", status, body)
	}
	if strings.Contains(body, "<Key>") {
		t.Fatalf("GetBucketLocation returned a listing: %s", body)
	}
}

func TestObjectSubresourcesAreRejected(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "obj-bucket")
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/obj-bucket/key", "data", nil); status != http.StatusOK {
		t.Fatalf("PutObject = %d", status)
	}
	if status, body, _ := request(t, client, http.MethodDelete, srv.URL+"/obj-bucket/key?tagging", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("DELETE ?tagging on object = %d %s", status, body)
	}
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/obj-bucket/key?tagging", "", nil); status != http.StatusNotImplemented {
		t.Fatalf("GET ?tagging on object = %d %s", status, body)
	}
	// The object still exists.
	if status, body, _ := request(t, client, http.MethodGet, srv.URL+"/obj-bucket/key", "", nil); status != http.StatusOK || body != "data" {
		t.Fatalf("object after rejected subresource = %d %q", status, body)
	}
}

func TestUploadPartCopy(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "copy-bucket")
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/copy-bucket/source.txt", "0123456789", nil); status != http.StatusOK {
		t.Fatalf("PutObject source = %d", status)
	}

	status, body, _ := request(t, client, http.MethodPost, srv.URL+"/copy-bucket/dest.txt?uploads", "", nil)
	if status != http.StatusOK {
		t.Fatalf("initiate = %d %s", status, body)
	}
	uploadID := xmlValue(t, body, "UploadId")

	status, body, _ = request(t, client, http.MethodPut,
		srv.URL+"/copy-bucket/dest.txt?partNumber=1&uploadId="+uploadID, "", map[string]string{
			"x-amz-copy-source":       "/copy-bucket/source.txt",
			"x-amz-copy-source-range": "bytes=2-6",
		})
	if status != http.StatusOK || !strings.Contains(body, "CopyPartResult") {
		t.Fatalf("UploadPartCopy = %d %s", status, body)
	}
	etag := xmlValue(t, body, "ETag")

	complete := "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + etag + "</ETag></Part></CompleteMultipartUpload>"
	status, body, _ = request(t, client, http.MethodPost, srv.URL+"/copy-bucket/dest.txt?uploadId="+uploadID, complete, nil)
	if status != http.StatusOK {
		t.Fatalf("Complete = %d %s", status, body)
	}
	status, got, _ := request(t, client, http.MethodGet, srv.URL+"/copy-bucket/dest.txt", "", nil)
	if status != http.StatusOK || got != "23456" {
		t.Fatalf("copied part content = %d %q", status, got)
	}
}

func TestListPartsPagination(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "parts-bucket")

	status, body, _ := request(t, client, http.MethodPost, srv.URL+"/parts-bucket/big.bin?uploads", "", nil)
	if status != http.StatusOK {
		t.Fatalf("initiate = %d %s", status, body)
	}
	uploadID := xmlValue(t, body, "UploadId")
	for _, part := range []string{"1", "2", "3"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/parts-bucket/big.bin?partNumber="+part+"&uploadId="+uploadID, "chunk"+part, nil); status != http.StatusOK {
			t.Fatalf("upload part %s = %d", part, status)
		}
	}

	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/parts-bucket/big.bin?uploadId="+uploadID+"&max-parts=2", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<IsTruncated>true</IsTruncated>") || !strings.Contains(body, "<NextPartNumberMarker>2</NextPartNumberMarker>") {
		t.Fatalf("first page = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/parts-bucket/big.bin?uploadId="+uploadID+"&part-number-marker=2", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<PartNumber>3</PartNumber>") || strings.Contains(body, "<PartNumber>2</PartNumber>") {
		t.Fatalf("second page = %d %s", status, body)
	}
}

func TestListMultipartUploadsFiltersAndPaging(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "uploads-bucket")

	for _, key := range []string{"logs/a.txt", "logs/b.txt", "data/c.txt"} {
		if status, body, _ := request(t, client, http.MethodPost, srv.URL+"/uploads-bucket/"+key+"?uploads", "", nil); status != http.StatusOK {
			t.Fatalf("initiate %s = %d %s", key, status, body)
		}
	}

	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/uploads-bucket?uploads&prefix=logs/", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Key>logs/a.txt</Key>") || strings.Contains(body, "data/c.txt") {
		t.Fatalf("prefix filter = %d %s", status, body)
	}

	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/uploads-bucket?uploads&max-uploads=1", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<IsTruncated>true</IsTruncated>") || !strings.Contains(body, "<NextKeyMarker>") {
		t.Fatalf("first upload page = %d %s", status, body)
	}

	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/uploads-bucket?uploads&delimiter=/", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Prefix>logs/</Prefix>") || !strings.Contains(body, "<Prefix>data/</Prefix>") {
		t.Fatalf("delimiter grouping = %d %s", status, body)
	}
}

// xmlValue extracts the text of the first matching element.
func xmlValue(t *testing.T, body, name string) string {
	t.Helper()
	open := "<" + name + ">"
	closeTag := "</" + name + ">"
	start := strings.Index(body, open)
	if start < 0 {
		t.Fatalf("element %s not found in %s", name, body)
	}
	rest := body[start+len(open):]
	end := strings.Index(rest, closeTag)
	if end < 0 {
		t.Fatalf("element %s is not closed in %s", name, body)
	}
	return rest[:end]
}

// signAPIRequest signs a request with header SigV4 against the test identity.
func signAPIRequest(t *testing.T, srvURL, method, target, body string, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, srvURL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	sum := sha256.Sum256([]byte(body))
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: "ak", SecretAccessKey: "sk"}
	if err := signer.SignHTTP(context.Background(), creds, req, hex.EncodeToString(sum[:]), "s3", "us-east-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	return req
}

func doSigned(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	resp, err := client.Do(signAPIRequest(t, url, method, "", body, headers))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

// signStreamingRequest signs a request the way modern SDKs do when they send
// flexible checksums: the body is aws-chunked framing and the payload hash is
// the streaming sentinel rather than a hex digest.
func signStreamingRequest(t *testing.T, srvURL, target string, body io.Reader, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, srvURL+target, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// Streaming SDKs announce the payload mode in a header and do not sign
	// content-length: the wire length is the chunk framing, not the decoded size.
	req.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	req.ContentLength = 0
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: "ak", SecretAccessKey: "sk"}
	if err := signer.SignHTTP(context.Background(), creds, req, "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "s3", "us-east-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestStreamingUploadWithTrailerChecksum(t *testing.T) {
	srv := newTestServerWith(t, func(c *config.Config) {
		c.Server.SkipAuth = false
		c.Identities = []config.IdentityConfig{{AccessKey: "ak", SecretKey: "sk", AllowedBuckets: []string{"*"}}}
	})
	defer srv.Close()
	client := srv.Client()

	if status, body := doSigned(t, client, http.MethodPut, srv.URL+"/stream-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket with SigV4 = %d %s", status, body)
	}

	payload := "hello trailer"
	sum := crc32.ChecksumIEEE([]byte(payload))
	encoded := base64.StdEncoding.EncodeToString([]byte{
		byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum),
	})
	framed := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:%s\r\n\r\n", len(payload), payload, encoded)
	headers := map[string]string{
		"Content-Encoding":             "aws-chunked",
		"X-Amz-Decoded-Content-Length": strconv.Itoa(len(payload)),
		"X-Amz-Trailer":                "x-amz-checksum-crc32",
	}
	resp, err := client.Do(signStreamingRequest(t, srv.URL, "/stream-bucket/obj.txt", strings.NewReader(framed), headers))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streaming upload = %d %s", resp.StatusCode, raw)
	}

	status, got := doSigned(t, client, http.MethodGet, srv.URL+"/stream-bucket/obj.txt", "", nil)
	if status != http.StatusOK || got != payload {
		t.Fatalf("stored object = %d %q, want %q (chunk framing must not reach storage)", status, got, payload)
	}

	// A trailer checksum that does not match the payload must abort the write.
	bad := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 0})
	badFramed := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:%s\r\n\r\n", len(payload), payload, bad)
	resp, err = client.Do(signStreamingRequest(t, srv.URL, "/stream-bucket/bad.txt", strings.NewReader(badFramed), headers))
	if err != nil {
		t.Fatal(err)
	}
	rawBad, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(rawBad), "BadDigest") {
		t.Fatalf("mismatched trailer checksum = %d %s", resp.StatusCode, rawBad)
	}
	status, _ = doSigned(t, client, http.MethodGet, srv.URL+"/stream-bucket/bad.txt", "", nil)
	if status != http.StatusNotFound {
		t.Fatalf("object after rejected trailer = %d, want 404", status)
	}
}

func TestPutObjectConditionalWrites(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "cond-bucket")

	status, body, headers := request(t, client, http.MethodPut, srv.URL+"/cond-bucket/a.txt", "first",
		map[string]string{"If-None-Match": "*"})
	if status != http.StatusOK {
		t.Fatalf("create-if-absent = %d %s", status, body)
	}
	etag := headers.Get("ETag")

	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/cond-bucket/a.txt", "second",
		map[string]string{"If-None-Match": "*"})
	if status != http.StatusPreconditionFailed {
		t.Fatalf("create-if-absent on existing object = %d %s", status, body)
	}
	if status, got, _ := request(t, client, http.MethodGet, srv.URL+"/cond-bucket/a.txt", "", nil); status != http.StatusOK || got != "first" {
		t.Fatalf("object after failed conditional write = %d %q", status, got)
	}

	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/cond-bucket/a.txt", "second",
		map[string]string{"If-Match": etag})
	if status != http.StatusOK {
		t.Fatalf("if-match with current etag = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/cond-bucket/a.txt", "third",
		map[string]string{"If-Match": etag})
	if status != http.StatusPreconditionFailed {
		t.Fatalf("if-match with stale etag = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodPut, srv.URL+"/cond-bucket/missing.txt", "x",
		map[string]string{"If-Match": `"deadbeef"`})
	if status != http.StatusPreconditionFailed {
		t.Fatalf("if-match on missing object = %d %s", status, body)
	}
	if status, _, _ := request(t, client, http.MethodHead, srv.URL+"/cond-bucket/missing.txt", "", nil); status != http.StatusNotFound {
		t.Fatalf("failed if-match created an object: %d", status)
	}
}

func ssecHeaders(key []byte) map[string]string {
	sum := md5.Sum(key)
	return map[string]string{
		"x-amz-server-side-encryption-customer-algorithm": "AES256",
		"x-amz-server-side-encryption-customer-key":       base64.StdEncoding.EncodeToString(key),
		"x-amz-server-side-encryption-customer-key-MD5":   base64.StdEncoding.EncodeToString(sum[:]),
	}
}

func TestSSECRoundTrip(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	mustCreateBucket(t, srv.URL, "sse-bucket")

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	headers := ssecHeaders(key)
	payload := "hello sse-c payload"

	status, body, putHeaders := request(t, client, http.MethodPut, srv.URL+"/sse-bucket/secret.txt", payload, headers)
	if status != http.StatusOK {
		t.Fatalf("SSE-C PUT = %d %s", status, body)
	}
	if putHeaders.Get("x-amz-server-side-encryption-customer-algorithm") != "AES256" {
		t.Fatalf("SSE-C PUT response headers = %v", putHeaders)
	}

	status, got, getHeaders := request(t, client, http.MethodGet, srv.URL+"/sse-bucket/secret.txt", "", headers)
	if status != http.StatusOK || got != payload {
		t.Fatalf("SSE-C GET = %d %q", status, got)
	}
	if getHeaders.Get("x-amz-server-side-encryption-customer-key-MD5") == "" {
		t.Fatal("SSE-C GET missing key MD5 echo")
	}
	for name := range getHeaders {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-meta-luxi-sse-c") {
			t.Fatalf("internal SSE-C metadata leaked: %s", name)
		}
	}

	status, headBody, headHeaders := request(t, client, http.MethodHead, srv.URL+"/sse-bucket/secret.txt", "", headers)
	if status != http.StatusOK || headHeaders.Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("SSE-C HEAD = %d %q %v", status, headBody, headHeaders)
	}

	status, got, _ = request(t, client, http.MethodGet, srv.URL+"/sse-bucket/secret.txt", "", map[string]string{"Range": "bytes=6-10"})
	if status != http.StatusBadRequest {
		t.Fatalf("range GET without key = %d %q", status, got)
	}
	rangeHeaders := ssecHeaders(key)
	rangeHeaders["Range"] = "bytes=6-10"
	status, got, _ = request(t, client, http.MethodGet, srv.URL+"/sse-bucket/secret.txt", "", rangeHeaders)
	if status != http.StatusPartialContent || got != payload[6:11] {
		t.Fatalf("SSE-C ranged GET = %d %q, want %q", status, got, payload[6:11])
	}

	otherKey := make([]byte, 32)
	status, got, _ = request(t, client, http.MethodGet, srv.URL+"/sse-bucket/secret.txt", "", ssecHeaders(otherKey))
	if status != http.StatusBadRequest {
		t.Fatalf("GET with the wrong key = %d %q", status, got)
	}
	status, got, _ = request(t, client, http.MethodGet, srv.URL+"/sse-bucket/secret.txt", "", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("GET without key = %d %q", status, got)
	}

	// Multipart cannot express per-part encryption safely yet.
	status, got, _ = request(t, client, http.MethodPost, srv.URL+"/sse-bucket/multi.txt?uploads", "", headers)
	if status != http.StatusNotImplemented {
		t.Fatalf("multipart with SSE-C = %d %q", status, got)
	}
}
