package native

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// memDriver is an in-memory primitives implementation used to exercise the shared S3
// semantics (multipart emulation, copy, staging-prefix hiding) without a
// network or any cloud SDK.
type memDriver struct {
	objects map[string][]byte
	meta    map[string]contracts.ObjectInfo
}

func newMem() *memDriver {
	return &memDriver{objects: map[string][]byte{}, meta: map[string]contracts.ObjectInfo{}}
}

func (m *memDriver) Name() string { return "mem" }
func (m *memDriver) Capability() contracts.Capability {
	return contracts.Capability{CreateBucket: true, DeleteBucket: true, Range: true,
		Conditional: true, ListDelimiter: true}
}
func (m *memDriver) ListBuckets(context.Context) ([]contracts.Bucket, error) {
	return []contracts.Bucket{{Name: "b"}}, nil
}
func (m *memDriver) CreateBucket(context.Context, string) error { return nil }
func (m *memDriver) HeadBucket(context.Context, string) error   { return nil }
func (m *memDriver) DeleteBucket(context.Context, string) error { return nil }
func (m *memDriver) DeleteObject(_ context.Context, bucket, key string) error {
	delete(m.objects, bucket+"/"+key)
	return nil
}
func (m *memDriver) ListObjects(_ context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	res := contracts.ListObjectsResult{}
	for k, v := range m.objects {
		parts := strings.SplitN(k, "/", 2)
		if len(parts) != 2 || parts[0] != req.Bucket {
			continue
		}
		key := parts[1]
		if !strings.HasPrefix(key, req.Prefix) {
			continue
		}
		if req.Delimiter != "" {
			rest := strings.TrimPrefix(key, req.Prefix)
			if idx := strings.Index(rest, req.Delimiter); idx >= 0 {
				p := req.Prefix + rest[:idx+len(req.Delimiter)]
				seen := false
				for _, cp := range res.CommonPrefixes {
					if cp == p {
						seen = true
					}
				}
				if !seen {
					res.CommonPrefixes = append(res.CommonPrefixes, p)
				}
				continue
			}
		}
		res.Objects = append(res.Objects, contracts.Object{Key: key, Size: int64(len(v))})
	}
	return res, nil
}
func (m *memDriver) HeadObject(_ context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	info, ok := m.meta[bucket+"/"+key]
	if !ok {
		return contracts.ObjectInfo{}, contracts.NoSuchKey(key)
	}
	return info, nil
}
func (m *memDriver) GetObject(_ context.Context, bucket, key string, _ contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	data, ok := m.objects[bucket+"/"+key]
	if !ok {
		return contracts.GetObjectResult{}, contracts.NoSuchKey(key)
	}
	info := m.meta[bucket+"/"+key]
	return contracts.GetObjectResult{Info: info, Body: io.NopCloser(bytes.NewReader(data))}, nil
}
func (m *memDriver) PutObject(_ context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	m.objects[bucket+"/"+key] = data
	info := contracts.ObjectInfo{
		Key: key, ETag: `"etag"`, ContentType: opts.ContentType,
		UserMeta: CloneMeta(opts.UserMeta), StorageClass: opts.StorageClass,
		Size: int64(len(data)), ModTime: time.Now(),
	}
	m.meta[bucket+"/"+key] = info
	return info, nil
}

func TestCapabilityEnablesSharedFeatures(t *testing.T) {
	b := Adapt(newMem())
	cap := b.Capability()
	if !cap.Copy || !cap.DeleteMulti || !cap.Multipart || cap.PresignProxy {
		t.Fatalf("unexpected capability: %+v", cap)
	}
}

func TestMultipartEmulationLifecycle(t *testing.T) {
	d := newMem()
	b := Adapt(d)
	ctx := context.Background()
	up, err := b.CreateMultipartUpload(ctx, "b", "final.bin", contracts.PutObjectOptions{
		ContentType: "application/octet-stream", UserMeta: map[string]string{"X": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(up.UploadID) != 32 {
		t.Fatalf("upload id = %q", up.UploadID)
	}
	if _, err := b.UploadPart(ctx, "b", "final.bin", up.UploadID, 1, bytes.NewReader([]byte("hello "))); err != nil {
		t.Fatal(err)
	}
	if _, err := b.UploadPart(ctx, "b", "final.bin", up.UploadID, 2, bytes.NewReader([]byte("world"))); err != nil {
		t.Fatal(err)
	}
	parts, err := b.ListParts(ctx, "b", "final.bin", up.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts.Parts) != 2 {
		t.Fatalf("ListParts = %d", len(parts.Parts))
	}
	uploads, err := b.ListMultipartUploads(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if len(uploads) != 1 || uploads[0].UploadID != up.UploadID {
		t.Fatalf("ListMultipartUploads = %+v", uploads)
	}
	if uploads[0].Key != "final.bin" {
		t.Fatalf("ListMultipartUploads key = %q, want final.bin", uploads[0].Key)
	}
	if uploads[0].Initiated.IsZero() {
		t.Fatal("ListMultipartUploads initiation time is missing")
	}

	// Staging objects must never leak into a client listing.
	listed, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Objects) != 0 || len(listed.CommonPrefixes) != 0 {
		t.Fatalf("staging objects leaked: %+v", listed)
	}

	info, err := b.CompleteMultipartUpload(ctx, "b", "final.bin", up.UploadID, []contracts.CompletePart{
		{PartNumber: 1, ETag: `"etag"`}, {PartNumber: 2, ETag: `"etag"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 11 {
		t.Fatalf("completed size = %d", info.Size)
	}
	if got := string(d.objects["b/final.bin"]); got != "hello world" {
		t.Fatalf("completed body = %q", got)
	}
	if info.ContentType != "application/octet-stream" || info.UserMeta["X"] != "1" {
		t.Fatalf("initiation metadata lost: %+v", info)
	}
	if _, leaked := info.UserMeta[uploadKeyMeta]; leaked {
		t.Fatalf("gateway bookkeeping leaked into metadata: %+v", info.UserMeta)
	}
	// Parts are cleaned up after completion.
	for k := range d.objects {
		if strings.HasPrefix(k, "b/"+stagingPrefix) {
			t.Fatalf("stale staging object: %s", k)
		}
	}
}

func TestMultipartAbortAndInvalidUploadID(t *testing.T) {
	b := Adapt(newMem())
	ctx := context.Background()
	if _, err := b.UploadPart(ctx, "b", "k", "not-a-valid-id", 1, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected invalid upload id to be rejected")
	}
	if err := b.AbortMultipartUpload(ctx, "b", "k", "bad"); err == nil {
		t.Fatal("expected invalid upload id to be rejected on abort")
	}
	up, err := b.CreateMultipartUpload(ctx, "b", "k", contracts.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.UploadPart(ctx, "b", "k", up.UploadID, 1, bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	if err := b.AbortMultipartUpload(ctx, "b", "k", up.UploadID); err != nil {
		t.Fatal(err)
	}
	parts, err := b.ListParts(ctx, "b", "k", up.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts.Parts) != 0 {
		t.Fatalf("parts survived abort: %+v", parts.Parts)
	}
}

func TestCopyObjectPreservesMetadataAndEnforcesConditions(t *testing.T) {
	d := newMem()
	b := Adapt(d)
	ctx := context.Background()
	if _, err := b.PutObject(ctx, "b", "src", bytes.NewReader([]byte("data")),
		contracts.PutObjectOptions{ContentType: "text/plain", UserMeta: map[string]string{"A": "b"}}); err != nil {
		t.Fatal(err)
	}
	info, err := b.CopyObject(ctx, "b", "src", "b", "dst", contracts.CopyObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if info.ContentType != "text/plain" || info.UserMeta["A"] != "b" {
		t.Fatalf("metadata not preserved: %+v", info)
	}
	if string(d.objects["b/dst"]) != "data" {
		t.Fatal("copy body mismatch")
	}
	_, err = b.CopyObject(ctx, "b", "src", "b", "dst2", contracts.CopyObjectOptions{
		IfMatch: `"does-not-match"`,
	})
	if err == nil {
		t.Fatal("expected copy-source precondition to fail")
	}
	if _, ok := d.objects["b/dst2"]; ok {
		t.Fatal("failed precondition produced a destination object")
	}
}

func TestMapStatusNormalizesProviderErrors(t *testing.T) {
	cases := []struct {
		status int
		code   string
		op     OpKind
		want   string
	}{
		{404, "NoSuchKey", OpObject, "NoSuchKey"},
		{404, "NoSuchBucket", OpBucket, "NoSuchBucket"},
		{409, "BucketAlreadyExists", OpCreateBucket, "BucketAlreadyExists"},
		{403, "AccessDenied", OpObject, "AccessDenied"},
		{412, "PreconditionFailed", OpObject, "PreconditionFailed"},
		{416, "InvalidRange", OpObject, "InvalidRange"},
		{500, "InternalError", OpObject, "InternalError"},
	}
	for _, c := range cases {
		serr := MapStatus(io.EOF, c.status, c.code, c.op)
		if serr.Code != c.want {
			t.Fatalf("status=%d code=%q got %q", c.status, c.code, serr.Code)
		}
		if serr.Cause == nil {
			t.Fatal("cause was not preserved")
		}
	}
}

func TestCheckConditions(t *testing.T) {
	info := contracts.ObjectInfo{ETag: `"abc"`, ModTime: time.Now().Add(-time.Hour)}
	if serr := CheckConditions(info, `"abc"`, "", nil, nil); serr != nil {
		t.Fatalf("IfMatch should pass: %v", serr)
	}
	if serr := CheckConditions(info, `"zzz"`, "", nil, nil); serr == nil || serr.Code != "PreconditionFailed" {
		t.Fatalf("IfMatch should fail: %v", serr)
	}
	if serr := CheckConditions(info, "", `"abc"`, nil, nil); serr == nil || serr.Code != "NotModified" {
		t.Fatalf("IfNoneMatch should return 304: %v", serr)
	}
	future := time.Now().Add(time.Hour)
	if serr := CheckConditions(info, "", "", &future, nil); serr == nil || serr.Code != "NotModified" {
		t.Fatalf("IfModifiedSince should return 304: %v", serr)
	}
}
