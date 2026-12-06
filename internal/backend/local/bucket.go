package local

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/fakeyanss/luxi/internal/contracts"
)

func (b *Backend) ListBuckets(_ context.Context) ([]contracts.Bucket, error) {
	entries, err := os.ReadDir(b.root)
	if err != nil {
		return nil, contracts.MapError(err)
	}
	out := make([]contracts.Bucket, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || contracts.ValidateBucketName(entry.Name()) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, contracts.Bucket{Name: entry.Name(), CreationDate: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *Backend) CreateBucket(_ context.Context, bucket string) error {
	path, serr := b.bucketPath(bucket, false)
	if serr == nil {
		return contracts.BucketAlreadyExists(bucket)
	}
	if serr.Code != "NoSuchBucket" {
		return serr
	}
	if err := os.Mkdir(filepath.Join(b.root, bucket), 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return contracts.BucketAlreadyExists(bucket)
		}
		return contracts.MapError(err)
	}
	_ = path
	return nil
}

func (b *Backend) HeadBucket(_ context.Context, bucket string) error {
	// Returning serr directly would hand back a non-nil error interface holding a
	// nil *S3Error, which every caller reads as a failure.
	if _, serr := b.bucketPath(bucket, false); serr != nil {
		return serr
	}
	return nil
}

func (b *Backend) DeleteBucket(_ context.Context, bucket string) error {
	path, serr := b.bucketPath(bucket, false)
	if serr != nil {
		return serr
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return contracts.MapError(err)
	}
	for _, entry := range entries {
		// .luxi_meta is only a mirror and can be discarded with the bucket.
		if entry.Name() == contracts.MetaDir {
			continue
		}
		return contracts.BucketNotEmpty(bucket)
	}
	metaRoot := filepath.Join(path, contracts.MetaDir)
	if err := os.RemoveAll(metaRoot); err != nil {
		return contracts.MapError(err)
	}
	if err := os.Remove(path); err != nil {
		return contracts.MapError(err)
	}
	return nil
}
