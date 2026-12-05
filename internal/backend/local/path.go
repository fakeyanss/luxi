package local

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

func (b *Backend) mapKey(bucket, key string) (string, bool, error) {
	if err := contracts.ValidateBucketName(bucket); err != nil {
		return "", false, contracts.InvalidBucketName(bucket)
	}
	rel, hashed, err := b.mapper.MapKey(key)
	if err != nil {
		return "", false, err
	}
	return rel, hashed, nil
}

func (b *Backend) bucketPath(bucket string, allowMissing bool) (string, *contracts.S3Error) {
	if err := contracts.ValidateBucketName(bucket); err != nil {
		return "", contracts.InvalidBucketName(bucket)
	}
	path := filepath.Join(b.root, bucket)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && allowMissing {
			return path, nil
		}
		return "", contracts.NoSuchBucket(bucket)
	}
	if !info.IsDir() {
		return "", contracts.NoSuchBucket(bucket)
	}
	return path, nil
}

// safePath resolves a relative data path while rejecting symlinks that point
// outside the bucket root.
func (b *Backend) safePath(bucket, rel string, create bool) (string, string, *contracts.S3Error) {
	root, serr := b.bucketPath(bucket, create)
	if serr != nil {
		return "", "", serr
	}
	if err := validateRel(rel); err != nil {
		return "", "", err
	}
	cur := root
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if create {
					continue
				}
				return "", "", contracts.NoSuchKey(rel)
			}
			return "", "", contracts.MapError(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", "", contracts.MapError(err)
		}
		if !isWithin(root, resolved) {
			return "", "", contracts.AccessDenied("symlink escaping the bucket root is not allowed")
		}
		cur = resolved
	}
	if _, err := os.Lstat(cur); err == nil {
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", "", contracts.MapError(err)
		}
		if !isWithin(root, resolved) {
			return "", "", contracts.AccessDenied("symlink escaping the bucket root is not allowed")
		}
		cur = resolved
	}
	return cur, filepath.Join(root, contracts.MetaDir), nil
}

func validateRel(rel string) *contracts.S3Error {
	if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return contracts.InvalidArgument("invalid relative path")
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return contracts.InvalidArgument("invalid relative path segment")
		}
	}
	return nil
}

func checkConditions(info contracts.ObjectInfo, req contracts.GetObjectRequest) *contracts.S3Error {
	if req.IfMatch != "" && !etagMatches(req.IfMatch, info.ETag) {
		return contracts.PreconditionFailed("If-Match condition failed")
	}
	if req.IfNoneMatch != "" && etagMatches(req.IfNoneMatch, info.ETag) {
		return contracts.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if req.IfModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(req.IfModifiedSince.Truncate(time.Second)) {
		return contracts.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if req.IfUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(req.IfUnmodifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	return nil
}

func etagMatches(expected, actual string) bool {
	if expected == "*" {
		return true
	}
	return strings.Trim(expected, `"`) == strings.Trim(actual, `"`)
}

func resolveRange(spec *contracts.RangeSpec, size int64) (int64, int64, *contracts.S3Error) {
	if size == 0 {
		return 0, 0, contracts.InvalidRange("cannot range over an empty object")
	}
	var start, end int64
	if spec.Suffix {
		start = size - spec.End
		if start < 0 {
			start = 0
		}
		end = size - 1
	} else {
		start = spec.Start
		end = spec.End
		if end < 0 || end >= size {
			end = size - 1
		}
	}
	if start < 0 || start >= size || end < start {
		return 0, 0, contracts.InvalidRange("requested range is not satisfiable")
	}
	return start, end, nil
}
