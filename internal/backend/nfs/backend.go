// Package nfs implements the NFS flavour of the filesystem backend.
//
// NFS is a filesystem, not an object API: the data layout, metadata mirror
// and capability set are the same as the local backend. This wrapper adds the
// parts that matter specifically when the directory is an NFS mount:
// optional mount verification at startup and bounded retries for transient
// server-side errors (ESTALE, EIO, timeouts, dropped connections).
//
// Body-bearing and non-idempotent operations are never retried, because a
// consumed io.Reader cannot be replayed and replaying a write may duplicate
// it. The filesystem is still the single source of truth, so external
// writers are handled by the local backend's stat-based fallback.
package nfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/rs/zerolog/log"
)

// Backend wraps the local filesystem backend with NFS-specific resilience.
type Backend struct {
	*local.Backend
	retries int
	delay   time.Duration
	sleep   func(context.Context, time.Duration) error
}

// New builds an NFS backend rooted at root. When opts.VerifyMount is set,
// startup fails unless root is inside a mount of an NFS filesystem.
func New(root string, opts config.NFSOptions) (*Backend, error) {
	return newWithMountSource(root, opts, readMountTable)
}

func newWithMountSource(root string, opts config.NFSOptions, readMounts func() ([]byte, error)) (*Backend, error) {
	if root == "" {
		return nil, errors.New("nfs backend root is empty")
	}
	if opts.Retries < 0 {
		return nil, errors.New("nfs retries must be non-negative")
	}
	if opts.VerifyMount {
		if err := verifyMount(root, readMounts); err != nil {
			return nil, err
		}
	}
	fsBackend, err := local.New(root)
	if err != nil {
		return nil, err
	}
	return &Backend{
		Backend: fsBackend,
		retries: opts.Retries,
		delay:   opts.RetryDelay,
		sleep:   waitForRetry,
	}, nil
}

// Root returns the resolved filesystem root.
func (b *Backend) Root() string { return b.Backend.Root() }

func waitForRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var transient = []error{
	syscall.ESTALE,
	syscall.EIO,
	syscall.ETIMEDOUT,
	syscall.EINTR,
	syscall.EAGAIN,
	syscall.EHOSTDOWN,
	syscall.EHOSTUNREACH,
	syscall.ECONNRESET,
	syscall.ENOTCONN,
}

// isTransient classifies an error without exposing its details to clients.
// contracts.S3Error keeps the original cause behind Unwrap for this purpose.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range transient {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (b *Backend) retry(ctx context.Context, op string, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !isTransient(err) || attempt >= b.retries {
			return err
		}
		log.Warn().Str("backend", "nfs").Str("op", op).Int("attempt", attempt+1).
			Msg("transient NFS error, retrying")
		if waitErr := b.sleep(ctx, b.delay); waitErr != nil {
			return waitErr
		}
	}
}

// readMountTable prefers /proc/mounts and falls back to the mount command on
// systems without it (notably macOS).
func readMountTable() ([]byte, error) {
	if data, err := os.ReadFile("/proc/mounts"); err == nil {
		return data, nil
	}
	return exec.Command("mount").Output()
}

func verifyMount(root string, readMounts func() ([]byte, error)) error {
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve nfs root %q: %w", root, err)
	}
	data, err := readMounts()
	if err != nil {
		return fmt.Errorf("inspect mount table for nfs root %q: %w", root, err)
	}
	if !isNFSMount(abs, data) {
		return fmt.Errorf("nfs root %q is not inside an NFS mount (set backends.nfs.verify_mount to false for a local directory)", root)
	}
	return nil
}

// isNFSMount accepts both /proc/mounts ("source /mnt nfs4 opts 0 0") and
// BSD/macOS mount output ("source on /mnt (nfs, ...)").
func isNFSMount(root string, mounts []byte) bool {
	abs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		var mountPoint, fsType string
		if fields[1] == "on" && len(fields) >= 4 {
			mountPoint = fields[2]
			fsType = strings.TrimPrefix(fields[3], "(")
			fsType, _, _ = strings.Cut(fsType, ",")
		} else {
			mountPoint = fields[1]
			fsType = fields[2]
		}
		if !strings.HasPrefix(fsType, "nfs") {
			continue
		}
		clean := filepath.Clean(mountPoint)
		if clean == abs || strings.HasPrefix(abs, clean+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// --- Idempotent operations are retried on transient NFS errors. ---

func (b *Backend) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	var out []contracts.Bucket
	err := b.retry(ctx, "ListBuckets", func() error {
		var err error
		out, err = b.Backend.ListBuckets(ctx)
		return err
	})
	return out, err
}

func (b *Backend) CreateBucket(ctx context.Context, bucket string) error {
	return b.retry(ctx, "CreateBucket", func() error {
		return b.Backend.CreateBucket(ctx, bucket)
	})
}

func (b *Backend) HeadBucket(ctx context.Context, bucket string) error {
	return b.retry(ctx, "HeadBucket", func() error {
		return b.Backend.HeadBucket(ctx, bucket)
	})
}

func (b *Backend) DeleteBucket(ctx context.Context, bucket string) error {
	return b.retry(ctx, "DeleteBucket", func() error {
		return b.Backend.DeleteBucket(ctx, bucket)
	})
}

func (b *Backend) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	var out contracts.ListObjectsResult
	err := b.retry(ctx, "ListObjects", func() error {
		var err error
		out, err = b.Backend.ListObjects(ctx, req)
		return err
	})
	return out, err
}

func (b *Backend) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	var out contracts.ObjectInfo
	err := b.retry(ctx, "HeadObject", func() error {
		var err error
		out, err = b.Backend.HeadObject(ctx, bucket, key)
		return err
	})
	return out, err
}

func (b *Backend) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	var out contracts.GetObjectResult
	err := b.retry(ctx, "GetObject", func() error {
		var err error
		out, err = b.Backend.GetObject(ctx, bucket, key, req)
		return err
	})
	return out, err
}

func (b *Backend) DeleteObject(ctx context.Context, bucket, key string) error {
	return b.retry(ctx, "DeleteObject", func() error {
		return b.Backend.DeleteObject(ctx, bucket, key)
	})
}

func (b *Backend) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	return b.retry(ctx, "AbortMultipartUpload", func() error {
		return b.Backend.AbortMultipartUpload(ctx, bucket, key, uploadID)
	})
}

func (b *Backend) ListParts(ctx context.Context, bucket, key, uploadID string) (contracts.ListPartsResult, error) {
	var out contracts.ListPartsResult
	err := b.retry(ctx, "ListParts", func() error {
		var err error
		out, err = b.Backend.ListParts(ctx, bucket, key, uploadID)
		return err
	})
	return out, err
}

func (b *Backend) ListMultipartUploads(ctx context.Context, bucket string) ([]contracts.MultipartUpload, error) {
	var out []contracts.MultipartUpload
	err := b.retry(ctx, "ListMultipartUploads", func() error {
		var err error
		out, err = b.Backend.ListMultipartUploads(ctx, bucket)
		return err
	})
	return out, err
}

// --- Body-bearing and non-idempotent operations are deliberately not
// retried. The embedded local backend implements them directly. ---
// PutObject, CopyObject, CreateMultipartUpload, UploadPart and
// CompleteMultipartUpload are promoted from *local.Backend.

var _ contracts.StorageBackend = (*Backend)(nil)
