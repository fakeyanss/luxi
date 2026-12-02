package local

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

func newTestBackend(t *testing.T) *Backend {
	t.Helper()
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.CreateBucket(context.Background(), "test-bucket"); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestObjectCRUDAndRange(t *testing.T) {
	ctx := context.Background()
	b := newTestBackend(t)
	info, err := b.PutObject(ctx, "test-bucket", "path/hello.txt", strings.NewReader("hello world"), contracts.PutObjectOptions{
		ContentType: "text/plain",
		UserMeta:    map[string]string{"author": "yanss"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 11 || info.ETag == "" || info.UserMeta["author"] != "yanss" {
		t.Fatalf("unexpected put info: %+v", info)
	}
	head, err := b.HeadObject(ctx, "test-bucket", "path/hello.txt")
	if err != nil || head.ETag != info.ETag {
		t.Fatalf("head = %+v, %v", head, err)
	}
	result, err := b.GetObject(ctx, "test-bucket", "path/hello.txt", contracts.GetObjectRequest{
		Range: &contracts.RangeSpec{Start: 0, End: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	got, err := io.ReadAll(result.Body)
	if err != nil || string(got) != "hello" || result.ContentRange != "bytes 0-4/11" {
		t.Fatalf("range read = %q, %q, %v", got, result.ContentRange, err)
	}
	if err := b.DeleteObject(ctx, "test-bucket", "path/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.HeadObject(ctx, "test-bucket", "path/hello.txt"); err == nil {
		t.Fatal("expected NoSuchKey after delete")
	}
}

func TestListObjectsWithDelimiter(t *testing.T) {
	ctx := context.Background()
	b := newTestBackend(t)
	for _, key := range []string{"a/1.txt", "a/2.txt", "b.txt"} {
		if _, err := b.PutObject(ctx, "test-bucket", key, strings.NewReader("x"), contracts.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "test-bucket", Delimiter: "/", MaxKeys: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Objects) != 1 || result.Objects[0].Key != "b.txt" {
		t.Fatalf("unexpected objects: %+v", result.Objects)
	}
	if len(result.CommonPrefixes) != 1 || result.CommonPrefixes[0] != "a/" {
		t.Fatalf("unexpected prefixes: %+v", result.CommonPrefixes)
	}
}

func TestMultipartUpload(t *testing.T) {
	ctx := context.Background()
	b := newTestBackend(t)
	upload, err := b.CreateMultipartUpload(ctx, "test-bucket", "big.bin", contracts.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := b.UploadPart(ctx, "test-bucket", "big.bin", upload.UploadID, 1, strings.NewReader("hello "))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := b.UploadPart(ctx, "test-bucket", "big.bin", upload.UploadID, 2, strings.NewReader("world"))
	if err != nil {
		t.Fatal(err)
	}
	parts, err := b.ListParts(ctx, "test-bucket", "big.bin", upload.UploadID)
	if err != nil || len(parts.Parts) != 2 {
		t.Fatalf("list parts = %+v, %v", parts, err)
	}
	info, err := b.CompleteMultipartUpload(ctx, "test-bucket", "big.bin", upload.UploadID, []contracts.CompletePart{
		{PartNumber: 1, ETag: p1.ETag},
		{PartNumber: 2, ETag: p2.ETag},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.Trim(info.ETag, `"`), "-2") || info.Size != 11 {
		t.Fatalf("unexpected completed info: %+v", info)
	}
	result, err := b.GetObject(ctx, "test-bucket", "big.bin", contracts.GetObjectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	got, _ := io.ReadAll(result.Body)
	if string(got) != "hello world" {
		t.Fatalf("completed object = %q", got)
	}
	metaPath := filepath.Join(b.Root(), "test-bucket", domain.MetaDir, "big.bin", "meta.json")
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("expected mirrored meta at %s: %v", metaPath, err)
	}
}

func TestSymlinkEscapeIsRejected(t *testing.T) {
	ctx := context.Background()
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.CreateBucket(ctx, "test-bucket"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(b.Root()), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(b.Root(), "test-bucket", "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	_, err = b.PutObject(ctx, "test-bucket", "link/escape.txt", strings.NewReader("x"), contracts.PutObjectOptions{})
	serr := domain.MapError(err)
	if serr == nil || serr.Code != "AccessDenied" {
		t.Fatalf("expected AccessDenied, got %v", err)
	}
}

func TestDeleteObjectPrunesEmptyPrefixDirs(t *testing.T) {
	ctx := context.Background()
	b := newTestBackend(t)
	if _, err := b.PutObject(ctx, "test-bucket", "a/b/c.txt", strings.NewReader("x"), contracts.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteObject(ctx, "test-bucket", "a/b/c.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.Root(), "test-bucket", "a")); !os.IsNotExist(err) {
		t.Fatalf("empty prefix directory was not pruned: %v", err)
	}
	if err := b.DeleteBucket(ctx, "test-bucket"); err != nil {
		t.Fatalf("DeleteBucket after deleting prefix object: %v", err)
	}
}
