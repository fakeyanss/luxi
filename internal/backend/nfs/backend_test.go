package nfs

import (
	"context"
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

func testOptions() config.NFSOptions {
	return config.NFSOptions{Retries: 2, RetryDelay: time.Millisecond}
}

func TestIsNFSMount(t *testing.T) {
	proc := []byte("nfs.example.com:/export /mnt/nfs nfs4 rw,relatime 0 0\n" +
		"tmpfs /tmp tmpfs rw 0 0\n")
	if !isNFSMount("/mnt/nfs/bucket", proc) {
		t.Fatal("expected NFS parent mount to be detected")
	}
	if isNFSMount("/tmp/bucket", proc) {
		t.Fatal("tmpfs must not be treated as NFS")
	}

	bsd := []byte("nfs.example.com:/export on /mnt/nfs (nfs, nodev, nosuid, mounted by fake)\n")
	if !isNFSMount("/mnt/nfs/buckets", bsd) {
		t.Fatal("expected BSD-style NFS mount to be detected")
	}
}

func TestNewVerifiesMount(t *testing.T) {
	root := t.TempDir()
	_, err := newWithMountSource(root, config.NFSOptions{VerifyMount: true}, func() ([]byte, error) {
		return []byte("tmpfs /tmp tmpfs rw 0 0\n"), nil
	})
	if err == nil || !strings.Contains(err.Error(), "not inside an NFS mount") {
		t.Fatalf("expected mount verification failure, got %v", err)
	}

	_, err = newWithMountSource(root, config.NFSOptions{VerifyMount: true}, func() ([]byte, error) {
		return []byte("server:/export /mnt nfs rw 0 0\n"), nil
	})
	if err == nil || !strings.Contains(err.Error(), "not inside an NFS mount") {
		t.Fatalf("root outside mount should still fail, got %v", err)
	}
}

func TestRetryOnlyOnTransientErrors(t *testing.T) {
	b := &Backend{retries: 2, delay: time.Millisecond, sleep: func(context.Context, time.Duration) error { return nil }}

	calls := 0
	err := b.retry(context.Background(), "HeadBucket", func() error {
		calls++
		if calls < 3 {
			return domain.MapError(syscall.ESTALE)
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("expected retry to succeed on third call, calls=%d err=%v", calls, err)
	}

	calls = 0
	err = b.retry(context.Background(), "HeadBucket", func() error {
		calls++
		return domain.MapError(syscall.EACCES)
	})
	if !errors.Is(err, syscall.EACCES) || calls != 1 {
		t.Fatalf("permanent error must not be retried, calls=%d err=%v", calls, err)
	}

	calls = 0
	err = b.retry(context.Background(), "HeadBucket", func() error {
		calls++
		return domain.MapError(syscall.EIO)
	})
	if calls != 3 || !isTransient(err) {
		t.Fatalf("expected exhausted retries, calls=%d err=%v", calls, err)
	}
}

func TestNFSBackendLifecycle(t *testing.T) {
	root := t.TempDir()
	b, err := New(root, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "nfs-bucket"); err != nil {
		t.Fatal(err)
	}
	info, err := b.PutObject(ctx, "nfs-bucket", "dir/hello.txt", strings.NewReader("hello nfs"), contracts.PutObjectOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != int64(len("hello nfs")) {
		t.Fatalf("put size = %d", info.Size)
	}

	result, err := b.GetObject(ctx, "nfs-bucket", "dir/hello.txt", contracts.GetObjectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	var buf strings.Builder
	_, _ = io.Copy(&buf, result.Body)
	if buf.String() != "hello nfs" {
		t.Fatalf("get body = %q", buf.String())
	}

	list, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "nfs-bucket", Prefix: "dir/", MaxKeys: 100})
	if err != nil || len(list.Objects) != 1 || list.Objects[0].Key != "dir/hello.txt" {
		t.Fatalf("list = %+v, err = %v", list, err)
	}

	cap := b.Capability()
	if !cap.Range || !cap.Conditional || !cap.Multipart || !cap.Copy || !cap.DeleteMulti {
		t.Fatalf("unexpected capability: %+v", cap)
	}

	if err := b.DeleteObject(ctx, "nfs-bucket", "dir/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteBucket(ctx, "nfs-bucket"); err != nil {
		t.Fatal(err)
	}
}

func TestNFSBackendMultipart(t *testing.T) {
	b, err := New(t.TempDir(), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "mp-bucket"); err != nil {
		t.Fatal(err)
	}
	upload, err := b.CreateMultipartUpload(ctx, "mp-bucket", "big.bin", contracts.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	part, err := b.UploadPart(ctx, "mp-bucket", "big.bin", upload.UploadID, 1, strings.NewReader("part-one"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CompleteMultipartUpload(ctx, "mp-bucket", "big.bin", upload.UploadID, []contracts.CompletePart{{PartNumber: 1, ETag: part.ETag}}); err != nil {
		t.Fatal(err)
	}
	result, err := b.GetObject(ctx, "mp-bucket", "big.bin", contracts.GetObjectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	var buf strings.Builder
	_, _ = io.Copy(&buf, result.Body)
	if buf.String() != "part-one" {
		t.Fatalf("multipart body = %q", buf.String())
	}
}
