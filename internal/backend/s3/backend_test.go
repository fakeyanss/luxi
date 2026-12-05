package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	testAccessKey = "upstream-ak"
	testSecretKey = "upstream-sk"
	testRegion    = "us-east-1"
	fixedTime     = "2024-01-02T03:04:05.000Z"
	fixedHTTPTime = "Tue, 02 Jan 2024 03:04:05 GMT"
)

// capturedRequest keeps only the parts of a request that survive body reads.
type capturedRequest struct {
	method           string
	path             string
	query            url.Values
	header           http.Header
	contentLength    int64
	transferEncoding []string
}

type fakeObject struct {
	data         []byte
	contentType  string
	metadata     map[string]string
	storageClass string
}

// nonSeekable mimics an HTTP request body: it can report a declared length
// but cannot be rewound for payload hashing.
type nonSeekable struct {
	io.Reader
	size int64
}

func (n nonSeekable) Size() int64 { return n.size }

// fakeS3 is a deliberately small S3 endpoint used to exercise the SDK client:
// it stores payloads in memory and can inject an error response for any call.
type fakeS3 struct {
	mu         sync.Mutex
	objects    map[string]*fakeObject
	buckets    map[string]bool
	parts      map[string]map[int][]byte
	last       capturedRequest
	errStatus  int
	errCode    string
	errMessage string
	errNoBody  bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{
		objects:    make(map[string]*fakeObject),
		buckets:    make(map[string]bool),
		parts:      make(map[string]map[int][]byte),
		errMessage: "upstream-private-detail-do-not-leak",
	}
}

func (f *fakeS3) setError(status int, code string, noBody bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errStatus, f.errCode, f.errNoBody = status, code, noBody
}

func (f *fakeS3) clearError() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errStatus, f.errCode, f.errNoBody = 0, "", false
}

func (f *fakeS3) lastRequest() capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func (f *fakeS3) object(bucket, key string) *fakeObject {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[bucket+"/"+key]
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.last = capturedRequest{
		method:           r.Method,
		path:             r.URL.Path,
		query:            r.URL.Query(),
		header:           r.Header.Clone(),
		contentLength:    r.ContentLength,
		transferEncoding: append([]string(nil), r.TransferEncoding...),
	}
	status, code, message, noBody := f.errStatus, f.errCode, f.errMessage, f.errNoBody
	f.mu.Unlock()

	if status != 0 {
		writeFakeError(w, status, code, message, noBody)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		f.listBuckets(w)
		return
	}
	parts := strings.SplitN(path, "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	query := r.URL.Query()
	switch {
	case key == "" && r.Method == http.MethodPut:
		f.buckets[bucket] = true
		w.WriteHeader(http.StatusOK)
	case key == "" && r.Method == http.MethodHead:
		if !f.buckets[bucket] {
			writeFakeError(w, http.StatusNotFound, "NoSuchBucket", message, true)
			return
		}
		w.WriteHeader(http.StatusOK)
	case key == "" && r.Method == http.MethodDelete:
		delete(f.buckets, bucket)
		w.WriteHeader(http.StatusNoContent)
	case key == "" && query.Has("list-type"):
		f.listObjectsV2(w, r, bucket)
	case key == "" && query.Has("uploads") && r.Method == http.MethodGet:
		f.listMultipartUploads(w, bucket)
	case query.Has("uploads") && r.Method == http.MethodPost:
		f.createMultipartUpload(w, bucket, key)
	case query.Has("uploadId") && r.Method == http.MethodPut:
		f.uploadPart(w, r, bucket, key, query.Get("uploadId"))
	case query.Has("uploadId") && r.Method == http.MethodPost:
		f.completeMultipartUpload(w, r, bucket, key, query.Get("uploadId"))
	case query.Has("uploadId") && r.Method == http.MethodDelete:
		delete(f.parts, query.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case query.Has("uploadId") && r.Method == http.MethodGet:
		f.listParts(w, query.Get("uploadId"))
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		f.copyObject(w, r, bucket, key, r.Header.Get("x-amz-copy-source"))
	case r.Method == http.MethodPut:
		f.putObject(w, r, bucket, key)
	case r.Method == http.MethodGet:
		f.getObject(w, bucket, key)
	case r.Method == http.MethodHead:
		f.headObject(w, bucket, key)
	case r.Method == http.MethodDelete:
		delete(f.objects, bucket+"/"+key)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeFakeError(w, http.StatusNotImplemented, "NotImplemented", message, false)
	}
}

func (f *fakeS3) listBuckets(w http.ResponseWriter) {
	type bucketXML struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	type response struct {
		XMLName xml.Name    `xml:"ListAllMyBucketsResult"`
		Buckets []bucketXML `xml:"Buckets>Bucket"`
	}
	var resp response
	for name := range f.buckets {
		resp.Buckets = append(resp.Buckets, bucketXML{Name: name, CreationDate: fixedTime})
	}
	writeFakeXML(w, http.StatusOK, resp)
}

func (f *fakeS3) listObjectsV2(w http.ResponseWriter, r *http.Request, bucket string) {
	type contents struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
	}
	type commonPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	type response struct {
		XMLName               xml.Name       `xml:"ListBucketResult"`
		Name                  string         `xml:"Name"`
		Prefix                string         `xml:"Prefix"`
		MaxKeys               int32          `xml:"MaxKeys"`
		IsTruncated           bool           `xml:"IsTruncated"`
		NextContinuationToken string         `xml:"NextContinuationToken"`
		Contents              []contents     `xml:"Contents"`
		CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
	}
	resp := response{
		Name:                  bucket,
		Prefix:                r.URL.Query().Get("prefix"),
		NextContinuationToken: "next-token",
		IsTruncated:           true,
		Contents: []contents{{
			Key:          "docs/readme.md",
			LastModified: fixedTime,
			ETag:         `"listed-etag"`,
			Size:         7,
			StorageClass: "STANDARD",
		}},
		CommonPrefixes: []commonPrefix{{Prefix: "docs/sub/"}},
	}
	writeFakeXML(w, http.StatusOK, resp)
}

func (f *fakeS3) putObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, "InvalidRequest", "read body", false)
		return
	}
	meta := make(map[string]string)
	for name, values := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-meta-") {
			meta[strings.ToLower(strings.TrimPrefix(name, "X-Amz-Meta-"))] = values[0]
		}
	}
	f.objects[bucket+"/"+key] = &fakeObject{
		data:         body,
		contentType:  r.Header.Get("Content-Type"),
		metadata:     meta,
		storageClass: r.Header.Get("x-amz-storage-class"),
	}
	w.Header().Set("ETag", `"put-etag"`)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) copyObject(w http.ResponseWriter, r *http.Request, bucket, key, source string) {
	decoded, err := url.PathUnescape(strings.TrimPrefix(source, "/"))
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, "InvalidRequest", "bad copy source", false)
		return
	}
	obj, ok := f.objects[decoded]
	if !ok {
		writeFakeError(w, http.StatusNotFound, "NoSuchKey", "copy source missing", false)
		return
	}
	if r.Header.Get("x-amz-metadata-directive") == "REPLACE" {
		meta := make(map[string]string)
		for name, values := range r.Header {
			if strings.HasPrefix(strings.ToLower(name), "x-amz-meta-") {
				meta[strings.ToLower(strings.TrimPrefix(name, "X-Amz-Meta-"))] = values[0]
			}
		}
		obj = &fakeObject{data: obj.data, contentType: r.Header.Get("Content-Type"), metadata: meta}
	}
	f.objects[bucket+"/"+key] = obj
	type result struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		ETag         string   `xml:"ETag"`
		LastModified string   `xml:"LastModified"`
	}
	writeFakeXML(w, http.StatusOK, result{ETag: `"copy-etag"`, LastModified: fixedTime})
}

func (f *fakeS3) objectHeaders(w http.ResponseWriter, obj *fakeObject) {
	w.Header().Set("ETag", `"get-etag"`)
	w.Header().Set("Last-Modified", fixedHTTPTime)
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	if obj.storageClass != "" {
		w.Header().Set("x-amz-storage-class", obj.storageClass)
	}
	for k, v := range obj.metadata {
		w.Header().Set("x-amz-meta-"+k, v)
	}
}

func (f *fakeS3) getObject(w http.ResponseWriter, bucket, key string) {
	obj, ok := f.objects[bucket+"/"+key]
	if !ok {
		writeFakeError(w, http.StatusNotFound, "NoSuchKey", "missing", false)
		return
	}
	f.objectHeaders(w, obj)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func (f *fakeS3) headObject(w http.ResponseWriter, bucket, key string) {
	obj, ok := f.objects[bucket+"/"+key]
	if !ok {
		writeFakeError(w, http.StatusNotFound, "NotFound", "missing", true)
		return
	}
	f.objectHeaders(w, obj)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) createMultipartUpload(w http.ResponseWriter, bucket, key string) {
	f.parts["upload-1"] = make(map[int][]byte)
	type result struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadID string   `xml:"UploadId"`
	}
	writeFakeXML(w, http.StatusOK, result{Bucket: bucket, Key: key, UploadID: "upload-1"})
}

func (f *fakeS3) uploadPart(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, "InvalidRequest", "read part", false)
		return
	}
	n, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, "InvalidRequest", "bad part number", false)
		return
	}
	if f.parts[uploadID] == nil {
		f.parts[uploadID] = make(map[int][]byte)
	}
	f.parts[uploadID][n] = body
	w.Header().Set("ETag", fmt.Sprintf(`"part-%d-etag"`, n))
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) completeMultipartUpload(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	_, _ = io.Copy(io.Discard, r.Body)
	var data []byte
	for _, part := range f.parts[uploadID] {
		data = append(data, part...)
	}
	f.objects[bucket+"/"+key] = &fakeObject{data: data, contentType: "application/octet-stream"}
	type result struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
		Bucket  string   `xml:"Bucket"`
		Key     string   `xml:"Key"`
		ETag    string   `xml:"ETag"`
	}
	writeFakeXML(w, http.StatusOK, result{Bucket: bucket, Key: key, ETag: `"completed-etag"`})
}

func (f *fakeS3) listParts(w http.ResponseWriter, uploadID string) {
	type partXML struct {
		PartNumber   int    `xml:"PartNumber"`
		ETag         string `xml:"ETag"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	}
	type result struct {
		XMLName     xml.Name  `xml:"ListPartsResult"`
		Bucket      string    `xml:"Bucket"`
		Key         string    `xml:"Key"`
		UploadID    string    `xml:"UploadId"`
		IsTruncated bool      `xml:"IsTruncated"`
		Parts       []partXML `xml:"Part"`
	}
	resp := result{Bucket: "proxy-bucket", Key: "big.bin", UploadID: uploadID, Parts: []partXML{{
		PartNumber: 1, ETag: `"part-1-etag"`, LastModified: fixedTime, Size: 3,
	}}}
	writeFakeXML(w, http.StatusOK, resp)
}

func (f *fakeS3) listMultipartUploads(w http.ResponseWriter, bucket string) {
	type uploadXML struct {
		Key       string `xml:"Key"`
		UploadID  string `xml:"UploadId"`
		Initiated string `xml:"Initiated"`
	}
	type result struct {
		XMLName     xml.Name    `xml:"ListMultipartUploadsResult"`
		Bucket      string      `xml:"Bucket"`
		IsTruncated bool        `xml:"IsTruncated"`
		Uploads     []uploadXML `xml:"Upload"`
	}
	writeFakeXML(w, http.StatusOK, result{
		Bucket:  bucket,
		Uploads: []uploadXML{{Key: "big.bin", UploadID: "upload-1", Initiated: fixedTime}},
	})
}

func writeFakeXML(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(v)
}

func writeFakeError(w http.ResponseWriter, status int, code, message string, noBody bool) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if noBody || status == http.StatusNoContent {
		return
	}
	type errXML struct {
		XMLName   xml.Name `xml:"Error"`
		Code      string   `xml:"Code"`
		Message   string   `xml:"Message"`
		RequestID string   `xml:"RequestId"`
	}
	_ = xml.NewEncoder(w).Encode(errXML{Code: code, Message: message, RequestID: "upstream-request-id"})
}

func newTestBackend(t *testing.T) (*Backend, *fakeS3) {
	t.Helper()
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	b, err := New(config.S3Backend{
		Endpoint:       srv.URL,
		Region:         testRegion,
		AccessKey:      testAccessKey,
		SecretKey:      testSecretKey,
		ForcePathStyle: true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return b, fake
}

func TestNewValidatesConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.S3Backend
	}{
		{"missing endpoint", config.S3Backend{AccessKey: "a", SecretKey: "b"}},
		{"bad endpoint", config.S3Backend{Endpoint: "not a url", AccessKey: "a", SecretKey: "b"}},
		{"missing access key", config.S3Backend{Endpoint: "http://localhost", SecretKey: "b"}},
		{"missing secret key", config.S3Backend{Endpoint: "http://localhost", AccessKey: "a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); err == nil {
				t.Fatal("New() should reject invalid config")
			}
		})
	}

	b, err := New(config.S3Backend{
		Endpoint: "http://localhost:9000", Region: "eu-west-1",
		AccessKey: "a", SecretKey: "b", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if b == nil || b.client == nil {
		t.Fatal("New() returned an uninitialized backend")
	}
}

func TestCapability(t *testing.T) {
	b, err := New(config.S3Backend{
		Endpoint: "http://localhost", AccessKey: testAccessKey, SecretKey: testSecretKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := contracts.Capability{
		CreateBucket: true, DeleteBucket: true, Range: true, Conditional: true,
		Copy: true, DeleteMulti: true, Multipart: true, ListDelimiter: true, PresignProxy: false,
	}
	if got := b.Capability(); got != want {
		t.Fatalf("Capability() = %+v, want %+v", got, want)
	}
}

func TestPutGetRoundtripUsesUpstreamCredentialsAndPreservesMetadata(t *testing.T) {
	b, fake := newTestBackend(t)
	ctx := context.Background()
	opts := contracts.PutObjectOptions{
		ContentType:  "text/plain",
		ContentMD5:   "1B2M2Y8AsgTpgAmY7PhCfg==",
		StorageClass: "STANDARD_IA",
		UserMeta:     map[string]string{"owner": "alice"},
	}
	info, err := b.PutObject(ctx, "proxy-bucket", "dir/note.txt", bytes.NewReader([]byte("hello s3")), opts)
	if err != nil {
		t.Fatalf("PutObject() error = %v", err)
	}
	if info.ETag != `"put-etag"` {
		t.Fatalf("PutObject ETag = %q", info.ETag)
	}
	if info.Size != int64(len("hello s3")) {
		t.Fatalf("PutObject Size = %d", info.Size)
	}
	if info.ContentType != opts.ContentType || info.ContentMD5 != opts.ContentMD5 {
		t.Fatalf("PutObject metadata = %+v", info)
	}
	if got := fake.object("proxy-bucket", "dir/note.txt"); got == nil || string(got.data) != "hello s3" {
		t.Fatalf("upstream object = %+v", got)
	}

	// The upstream request must be signed with the backend's own credentials.
	auth := fake.lastRequest().header.Get("Authorization")
	if !strings.Contains(auth, "Credential="+testAccessKey+"/") {
		t.Fatalf("upstream Authorization missing backend credentials: %q", auth)
	}

	req := contracts.GetObjectRequest{
		Range:       &contracts.RangeSpec{Start: 0, End: 3},
		IfMatch:     `"put-etag"`,
		IfNoneMatch: `"other-etag"`,
	}
	result, err := b.GetObject(ctx, "proxy-bucket", "dir/note.txt", req)
	if err != nil {
		t.Fatalf("GetObject() error = %v", err)
	}
	defer result.Body.Close()
	got, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(got) != "hello s3" {
		t.Fatalf("body = %q", got)
	}
	if result.Info.ContentType != "text/plain" || result.Info.UserMeta["owner"] != "alice" {
		t.Fatalf("GetObject Info = %+v", result.Info)
	}
	if result.Info.StorageClass != "STANDARD_IA" || result.Info.Size != 8 {
		t.Fatalf("GetObject storage class/size = %q/%d", result.Info.StorageClass, result.Info.Size)
	}
	if result.Info.ETag != `"get-etag"` || result.Info.ModTime.IsZero() {
		t.Fatalf("GetObject ETag/modtime = %q/%v", result.Info.ETag, result.Info.ModTime)
	}

	last := fake.lastRequest()
	if got := last.header.Get("Range"); got != "bytes=0-3" {
		t.Fatalf("Range header = %q", got)
	}
	if got := last.header.Get("If-Match"); got != `"put-etag"` {
		t.Fatalf("If-Match header = %q", got)
	}
	if got := last.header.Get("If-None-Match"); got != `"other-etag"` {
		t.Fatalf("If-None-Match header = %q", got)
	}
}

func TestPutObjectStreamsNonSeekableBody(t *testing.T) {
	b, fake := newTestBackend(t)
	ctx := context.Background()
	payload := "streamed body"
	body := nonSeekable{Reader: strings.NewReader(payload), size: int64(len(payload))}

	info, err := b.PutObject(ctx, "proxy-bucket", "stream.txt", body, contracts.PutObjectOptions{
		ContentType:   "text/plain",
		ContentLength: int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("PutObject() error = %v", err)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("PutObject Size = %d, want %d", info.Size, len(payload))
	}
	obj := fake.object("proxy-bucket", "stream.txt")
	if obj == nil || string(obj.data) != payload {
		t.Fatalf("upstream object = %+v", obj)
	}

	last := fake.lastRequest()
	if got := last.header.Get("X-Amz-Content-Sha256"); got != "UNSIGNED-PAYLOAD" {
		t.Fatalf("x-amz-content-sha256 = %q, want UNSIGNED-PAYLOAD", got)
	}
	if got := last.header.Get("Expect"); got != "" {
		t.Fatalf("Expect header unexpectedly present: %q", got)
	}
	if last.contentLength != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", last.contentLength, len(payload))
	}
	if len(last.transferEncoding) != 0 {
		t.Fatalf("Transfer-Encoding = %v, want empty", last.transferEncoding)
	}
	if auth := last.header.Get("Authorization"); !strings.Contains(auth, "Credential="+testAccessKey+"/") {
		t.Fatalf("upstream Authorization missing backend credentials: %q", auth)
	}
}

func TestUploadPartStreamsNonSeekableBody(t *testing.T) {
	b, fake := newTestBackend(t)
	ctx := context.Background()
	upload, err := b.CreateMultipartUpload(ctx, "proxy-bucket", "big.bin", contracts.PutObjectOptions{})
	if err != nil {
		t.Fatalf("CreateMultipartUpload() error = %v", err)
	}

	payload := "part-body"
	body := nonSeekable{Reader: strings.NewReader(payload), size: int64(len(payload))}
	part, err := b.UploadPart(ctx, "proxy-bucket", "big.bin", upload.UploadID, 1, body)
	if err != nil {
		t.Fatalf("UploadPart() error = %v", err)
	}
	if part.PartNumber != 1 || part.Size != int64(len(payload)) || part.ETag == "" {
		t.Fatalf("part = %+v", part)
	}

	last := fake.lastRequest()
	if got := last.header.Get("X-Amz-Content-Sha256"); got != "UNSIGNED-PAYLOAD" {
		t.Fatalf("x-amz-content-sha256 = %q, want UNSIGNED-PAYLOAD", got)
	}
	if got := last.header.Get("Expect"); got != "" {
		t.Fatalf("Expect header unexpectedly present: %q", got)
	}
	if last.contentLength != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", last.contentLength, len(payload))
	}
	if len(last.transferEncoding) != 0 {
		t.Fatalf("Transfer-Encoding = %v, want empty", last.transferEncoding)
	}
	if got := last.query.Get("partNumber"); got != "1" {
		t.Fatalf("partNumber = %q", got)
	}
}

func TestHeadObjectAndListObjects(t *testing.T) {
	b, fake := newTestBackend(t)
	ctx := context.Background()
	if _, err := b.PutObject(ctx, "proxy-bucket", "docs/readme.md", bytes.NewReader([]byte("content")), contracts.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	info, err := b.HeadObject(ctx, "proxy-bucket", "docs/readme.md")
	if err != nil {
		t.Fatalf("HeadObject() error = %v", err)
	}
	if info.Size != 7 || info.ETag != `"get-etag"` || info.ModTime.IsZero() {
		t.Fatalf("HeadObject info = %+v", info)
	}

	result, err := b.ListObjects(ctx, contracts.ListObjectsRequest{
		Bucket: "proxy-bucket", Prefix: "docs/", Delimiter: "/", StartAfter: "a",
		ContinuationToken: "in-token", MaxKeys: 7, EncodingType: "url",
	})
	if err != nil {
		t.Fatalf("ListObjects() error = %v", err)
	}
	if len(result.Objects) != 1 || result.Objects[0].Key != "docs/readme.md" || result.Objects[0].Size != 7 {
		t.Fatalf("ListObjects objects = %+v", result.Objects)
	}
	if len(result.CommonPrefixes) != 1 || result.CommonPrefixes[0] != "docs/sub/" {
		t.Fatalf("ListObjects prefixes = %+v", result.CommonPrefixes)
	}
	if !result.IsTruncated || result.NextContinuationToken != "next-token" {
		t.Fatalf("ListObjects pagination = %+v", result)
	}

	last := fake.lastRequest()
	for name, want := range map[string]string{
		"prefix": "docs/", "delimiter": "/", "start-after": "a",
		"continuation-token": "in-token", "max-keys": "7", "encoding-type": "url",
		"list-type": "2",
	} {
		if got := last.query.Get(name); got != want {
			t.Errorf("query %q = %q, want %q", name, got, want)
		}
	}
}

func TestCopyObjectMetadataDirective(t *testing.T) {
	b, fake := newTestBackend(t)
	ctx := context.Background()
	for _, key := range []string{"folder/my file.txt", "a.txt"} {
		if _, err := b.PutObject(ctx, "src", key, bytes.NewReader([]byte("source body")), contracts.PutObjectOptions{ContentType: "text/plain"}); err != nil {
			t.Fatal(err)
		}
	}
	condition := time.Date(2024, 2, 3, 4, 5, 6, 0, time.UTC)
	_, err := b.CopyObject(ctx, "src", "folder/my file.txt", "dst", "copy.txt", contracts.CopyObjectOptions{
		PutObjectOptions: contracts.PutObjectOptions{ContentType: "text/plain", UserMeta: map[string]string{"who": "bob"}},
		ReplaceMetadata:  true,
		IfMatch:          `"src-etag"`,
		IfModifiedSince:  &condition,
	})
	if err != nil {
		t.Fatalf("CopyObject() error = %v", err)
	}
	last := fake.lastRequest()
	if got := last.header.Get("x-amz-copy-source"); got != "/src/folder/my%20file.txt" {
		t.Fatalf("copy source = %q", got)
	}
	if got := last.header.Get("x-amz-metadata-directive"); got != "REPLACE" {
		t.Fatalf("metadata directive = %q", got)
	}
	if got := last.header.Get("x-amz-copy-source-if-match"); got != `"src-etag"` {
		t.Fatalf("copy if-match = %q", got)
	}
	if got := last.header.Get("x-amz-copy-source-if-modified-since"); got == "" {
		t.Fatal("copy if-modified-since was not forwarded")
	}

	_, err = b.CopyObject(ctx, "src", "a.txt", "dst", "b.txt", contracts.CopyObjectOptions{})
	if err != nil {
		t.Fatalf("CopyObject() error = %v", err)
	}
	if got := fake.lastRequest().header.Get("x-amz-metadata-directive"); got != "COPY" {
		t.Fatalf("metadata directive = %q, want COPY", got)
	}
}

func TestMultipartLifecycle(t *testing.T) {
	b, _ := newTestBackend(t)
	ctx := context.Background()
	upload, err := b.CreateMultipartUpload(ctx, "proxy-bucket", "big.bin", contracts.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatalf("CreateMultipartUpload() error = %v", err)
	}
	if upload.UploadID != "upload-1" || upload.Key != "big.bin" {
		t.Fatalf("upload = %+v", upload)
	}
	part, err := b.UploadPart(ctx, "proxy-bucket", "big.bin", upload.UploadID, 1, bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatalf("UploadPart() error = %v", err)
	}
	if part.PartNumber != 1 || part.ETag != `"part-1-etag"` || part.Size != 3 {
		t.Fatalf("part = %+v", part)
	}
	info, err := b.CompleteMultipartUpload(ctx, "proxy-bucket", "big.bin", upload.UploadID, []contracts.CompletePart{{PartNumber: 1, ETag: part.ETag}})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload() error = %v", err)
	}
	if info.ETag != `"completed-etag"` {
		t.Fatalf("complete ETag = %q", info.ETag)
	}
	parts, err := b.ListParts(ctx, "proxy-bucket", "big.bin", upload.UploadID)
	if err != nil {
		t.Fatalf("ListParts() error = %v", err)
	}
	if len(parts.Parts) != 1 || parts.Parts[0].ETag != `"part-1-etag"` || parts.UploadID != upload.UploadID {
		t.Fatalf("ListParts = %+v", parts)
	}
	uploads, err := b.ListMultipartUploads(ctx, "proxy-bucket")
	if err != nil {
		t.Fatalf("ListMultipartUploads() error = %v", err)
	}
	if len(uploads) != 1 || uploads[0].UploadID != upload.UploadID || uploads[0].Initiated.IsZero() {
		t.Fatalf("ListMultipartUploads = %+v", uploads)
	}
	if err := b.AbortMultipartUpload(ctx, "proxy-bucket", "big.bin", upload.UploadID); err != nil {
		t.Fatalf("AbortMultipartUpload() error = %v", err)
	}
}

func TestBucketOperations(t *testing.T) {
	b, _ := newTestBackend(t)
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "proxy-bucket"); err != nil {
		t.Fatalf("CreateBucket() error = %v", err)
	}
	if err := b.HeadBucket(ctx, "proxy-bucket"); err != nil {
		t.Fatalf("HeadBucket() error = %v", err)
	}
	buckets, err := b.ListBuckets(ctx)
	if err != nil {
		t.Fatalf("ListBuckets() error = %v", err)
	}
	if len(buckets) != 1 || buckets[0].Name != "proxy-bucket" || buckets[0].CreationDate.IsZero() {
		t.Fatalf("ListBuckets = %+v", buckets)
	}
	if err := b.DeleteBucket(ctx, "proxy-bucket"); err != nil {
		t.Fatalf("DeleteBucket() error = %v", err)
	}
	if err := b.DeleteObject(ctx, "proxy-bucket", "missing"); err != nil {
		t.Fatalf("DeleteObject() error = %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		status   int
		code     string
		noBody   bool
		call     func(*Backend) *contracts.S3Error
		wantCode string
		wantStat int
	}{
		{
			name: "NoSuchKey", status: http.StatusNotFound, code: "NoSuchKey",
			call: func(b *Backend) *contracts.S3Error {
				return asS3Error(b.GetObject(ctx, "b", "k", contracts.GetObjectRequest{}))
			},
			wantCode: "NoSuchKey", wantStat: http.StatusNotFound,
		},
		{
			name: "NoSuchBucket", status: http.StatusNotFound, code: "NoSuchBucket",
			call: func(b *Backend) *contracts.S3Error {
				return asS3Error(b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "b"}))
			},
			wantCode: "NoSuchBucket", wantStat: http.StatusNotFound,
		},
		{
			name: "HEAD object status only", status: http.StatusNotFound, noBody: true,
			call:     func(b *Backend) *contracts.S3Error { return asS3Error(b.HeadObject(ctx, "b", "k")) },
			wantCode: "NoSuchKey", wantStat: http.StatusNotFound,
		},
		{
			name: "HEAD bucket status only", status: http.StatusNotFound, noBody: true,
			call:     func(b *Backend) *contracts.S3Error { return asS3Error1(b.HeadBucket(ctx, "b")) },
			wantCode: "NoSuchBucket", wantStat: http.StatusNotFound,
		},
		{
			name: "BucketAlreadyOwnedByYou", status: http.StatusConflict, code: "BucketAlreadyOwnedByYou",
			call:     func(b *Backend) *contracts.S3Error { return asS3Error1(b.CreateBucket(ctx, "b")) },
			wantCode: "BucketAlreadyExists", wantStat: http.StatusConflict,
		},
		{
			name: "BucketNotEmpty", status: http.StatusConflict, code: "BucketNotEmpty",
			call:     func(b *Backend) *contracts.S3Error { return asS3Error1(b.DeleteBucket(ctx, "b")) },
			wantCode: "BucketNotEmpty", wantStat: http.StatusConflict,
		},
		{
			name: "AccessDenied", status: http.StatusForbidden, code: "AccessDenied",
			call: func(b *Backend) *contracts.S3Error {
				return asS3Error(b.PutObject(ctx, "b", "k", bytes.NewReader(nil), contracts.PutObjectOptions{}))
			},
			wantCode: "AccessDenied", wantStat: http.StatusForbidden,
		},
		{
			name: "InvalidRange", status: http.StatusRequestedRangeNotSatisfiable, code: "InvalidRange",
			call: func(b *Backend) *contracts.S3Error {
				return asS3Error(b.GetObject(ctx, "b", "k", contracts.GetObjectRequest{Range: &contracts.RangeSpec{Start: 99, End: 100}}))
			},
			wantCode: "InvalidRange", wantStat: http.StatusRequestedRangeNotSatisfiable,
		},
		{
			name: "NotImplemented", status: http.StatusNotImplemented, code: "NotImplemented",
			call:     func(b *Backend) *contracts.S3Error { return asS3Error(b.ListBuckets(ctx)) },
			wantCode: "NotImplemented", wantStat: http.StatusNotImplemented,
		},
		{
			name: "NoSuchUpload", status: http.StatusNotFound, code: "NoSuchUpload",
			call:     func(b *Backend) *contracts.S3Error { return asS3Error1(b.AbortMultipartUpload(ctx, "b", "k", "u")) },
			wantCode: "NoSuchUpload", wantStat: http.StatusNotFound,
		},
		{
			name: "PreconditionFailed by status", status: http.StatusPreconditionFailed,
			call:     func(b *Backend) *contracts.S3Error { return asS3Error(b.HeadObject(ctx, "b", "k")) },
			wantCode: "PreconditionFailed", wantStat: http.StatusPreconditionFailed,
		},
		{
			name: "InvalidArgument by status", status: http.StatusBadRequest,
			call:     func(b *Backend) *contracts.S3Error { return asS3Error(b.HeadObject(ctx, "b", "k")) },
			wantCode: "InvalidArgument", wantStat: http.StatusBadRequest,
		},
		{
			name: "InternalError by code", status: http.StatusInternalServerError, code: "InternalError",
			call:     func(b *Backend) *contracts.S3Error { return asS3Error(b.HeadObject(ctx, "b", "k")) },
			wantCode: "InternalError", wantStat: http.StatusInternalServerError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, fake := newTestBackend(t)
			fake.setError(tc.status, tc.code, tc.noBody)
			defer fake.clearError()

			got := tc.call(b)
			if got == nil {
				t.Fatal("expected an S3Error")
			}
			if got.Code != tc.wantCode || got.Status != tc.wantStat {
				t.Fatalf("S3Error = %s/%d, want %s/%d", got.Code, got.Status, tc.wantCode, tc.wantStat)
			}
			if strings.Contains(got.Message, "upstream-private-detail") || strings.Contains(got.Message, "upstream-request-id") {
				t.Fatalf("upstream detail leaked in message: %q", got.Message)
			}
		})
	}
}

func asS3Error(_ any, err error) *contracts.S3Error { return asS3Error1(err) }

func asS3Error1(err error) *contracts.S3Error {
	serr, ok := err.(*contracts.S3Error)
	if !ok {
		return contracts.InternalError(fmt.Sprintf("unexpected error type %T", err))
	}
	return serr
}
