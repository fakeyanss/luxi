package local

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

func (b *Backend) HeadObject(_ context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	return b.objectInfo(bucket, key)
}

func (b *Backend) GetObject(_ context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	info, err := b.objectInfo(bucket, key)
	if err != nil {
		return contracts.GetObjectResult{}, err
	}
	if serr := checkConditions(info, req); serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	if info.Dir {
		return contracts.GetObjectResult{Info: info, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	rel, _, err := b.mapKey(bucket, key)
	if err != nil {
		return contracts.GetObjectResult{}, err
	}
	full, _, serr := b.safePath(bucket, rel, false)
	if serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	f, err := os.Open(full)
	if err != nil {
		return contracts.GetObjectResult{}, contracts.MapError(err)
	}
	result := contracts.GetObjectResult{Info: info, Body: f}
	if req.Range == nil {
		return result, nil
	}
	start, end, serr := resolveRange(req.Range, info.Size)
	if serr != nil {
		_ = f.Close()
		return contracts.GetObjectResult{}, serr
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return contracts.GetObjectResult{}, contracts.MapError(err)
	}
	result.ContentRange = fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size)
	result.Body = &sectionReadCloser{Reader: io.LimitReader(f, end-start+1), closer: f}
	return result, nil
}

func (b *Backend) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	rel, hashed, err := b.mapKey(bucket, key)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	full, metaRoot, serr := b.safePath(bucket, rel, true)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".luxi-tmp-*")
	if err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	hash := md5.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), body)
	if err != nil {
		_ = tmp.Close()
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	if opts.IfMatch != "" || opts.IfNoneMatch != "" {
		if serr := b.checkWritePrecondition(ctx, bucket, key, opts); serr != nil {
			return contracts.ObjectInfo{}, serr
		}
	}
	if opts.IfNoneMatch == "*" {
		// link(2) is the atomic create-if-absent primitive: it fails with
		// EEXIST instead of overwriting a concurrent writer's object.
		if err := os.Link(tmpName, full); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return contracts.ObjectInfo{}, contracts.PreconditionFailed("the object already exists")
			}
			if !linkUnsupported(err) {
				return contracts.ObjectInfo{}, contracts.MapError(err)
			}
			if err := os.Rename(tmpName, full); err != nil {
				return contracts.ObjectInfo{}, contracts.MapError(err)
			}
		}
	} else if err := os.Rename(tmpName, full); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}

	meta := newMeta()
	meta.Key = key
	meta.Hashed = hashed
	meta.ETag = quotedETag(hash.Sum(nil))
	meta.ContentMD5 = opts.ContentMD5
	meta.ContentType = opts.ContentType
	if meta.ContentType == "" {
		meta.ContentType = guessContentType(key)
	}
	meta.UserMeta = cloneMeta(opts.UserMeta)
	meta.Size = size
	if err := writeMeta(metaRoot, rel, meta); err != nil {
		// Data is already committed; a missing meta entry degrades gracefully.
		_, _ = fmt.Fprintf(os.Stderr, "luxi: write meta for %s/%s: %v\n", bucket, key, err)
	}
	return metaToInfo(key, meta, size, time.Now()), nil
}

func (b *Backend) DeleteObject(_ context.Context, bucket, key string) error {
	rel, _, err := b.mapKey(bucket, key)
	if err != nil {
		return err
	}
	full, metaRoot, serr := b.safePath(bucket, rel, false)
	if serr != nil {
		return serr
	}
	info, statErr := os.Stat(full)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return contracts.NoSuchKey(key)
		}
		return contracts.MapError(statErr)
	}
	if info.IsDir() {
		entries, err := os.ReadDir(full)
		if err != nil {
			return contracts.MapError(err)
		}
		if len(entries) > 0 {
			return contracts.AccessDenied("directory marker is not empty")
		}
		if err := os.Remove(full); err != nil {
			return contracts.MapError(err)
		}
	} else if err := os.Remove(full); err != nil {
		return contracts.MapError(err)
	}
	if err := deleteMeta(metaRoot, rel); err != nil {
		return contracts.MapError(err)
	}
	// Object keys are flat: once the last object under a prefix is gone, the
	// helper directories are no longer visible to clients and must not make
	// DeleteBucket report BucketNotEmpty.
	b.pruneEmptyParents(bucket, full)
	return nil
}

// pruneEmptyParents removes empty directories left behind by a deleted key.
// It stops at the bucket root and never touches the metadata mirror.
func (b *Backend) pruneEmptyParents(bucket, deleted string) {
	root, serr := b.bucketPath(bucket, false)
	if serr != nil {
		return
	}
	for dir := filepath.Dir(deleted); dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
	}
}

// CopyObject streams the source object into the destination through PutObject.
// Keeping the copy in the backend avoids adding a metadata-only copy path that
// could diverge from the native filesystem state.
func (b *Backend) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts contracts.CopyObjectOptions) (contracts.ObjectInfo, error) {
	if srcBucket == dstBucket && srcKey == dstKey {
		return contracts.ObjectInfo{}, contracts.NewS3Error("InvalidRequest", "copy source and destination must differ", http.StatusBadRequest)
	}
	srcInfo, err := b.objectInfo(srcBucket, srcKey)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	if serr := checkCopyConditions(srcInfo, opts); serr != nil {
		return contracts.ObjectInfo{}, serr
	}

	putOpts := opts.PutObjectOptions
	if !opts.ReplaceMetadata {
		putOpts = contracts.PutObjectOptions{
			ContentType:  srcInfo.ContentType,
			ContentMD5:   srcInfo.ContentMD5,
			UserMeta:     cloneMeta(srcInfo.UserMeta),
			StorageClass: srcInfo.StorageClass,
		}
	}
	if srcInfo.Dir {
		return b.PutObject(ctx, dstBucket, dstKey, strings.NewReader(""), putOpts)
	}

	rel, _, err := b.mapKey(srcBucket, srcKey)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	full, _, serr := b.safePath(srcBucket, rel, false)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	f, err := os.Open(full)
	if err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	defer f.Close()
	return b.PutObject(ctx, dstBucket, dstKey, f, putOpts)
}

func checkCopyConditions(info contracts.ObjectInfo, opts contracts.CopyObjectOptions) *contracts.S3Error {
	matches := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if opts.IfMatch != "" && !matches(opts.IfMatch) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-match condition failed")
	}
	if opts.IfNoneMatch != "" && matches(opts.IfNoneMatch) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-none-match condition failed")
	}
	if opts.IfModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(opts.IfModifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-modified-since condition failed")
	}
	if opts.IfUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(opts.IfUnmodifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-unmodified-since condition failed")
	}
	return nil
}

func (b *Backend) objectInfo(bucket, key string) (contracts.ObjectInfo, error) {
	rel, _, err := b.mapKey(bucket, key)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	full, metaRoot, serr := b.safePath(bucket, rel, false)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	stat, err := os.Stat(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return contracts.ObjectInfo{}, contracts.NoSuchKey(key)
		}
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	meta, metaErr := loadMeta(metaRoot, rel)
	if errors.Is(metaErr, ErrNoMeta) {
		meta = newMeta()
		meta.Key = key
	} else if metaErr != nil {
		return contracts.ObjectInfo{}, contracts.MapError(metaErr)
	}

	size := stat.Size()
	if stat.IsDir() {
		size = 0
		meta.Dir = true
	}
	// Filesystem is the source of truth. A stale size invalidates the ETag and
	// triggers one recomputation, which is then written back.
	if !meta.Dir && (meta.ETag == "" || meta.Size != size) {
		sum, err := computeMD5(full)
		if err != nil {
			return contracts.ObjectInfo{}, contracts.MapError(err)
		}
		meta.ETag = quotedETag(sum)
		meta.Size = size
		if meta.ContentType == "" {
			meta.ContentType = guessContentType(key)
		}
		if writeErr := writeMeta(metaRoot, rel, meta); writeErr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "luxi: refresh meta for %s/%s: %v\n", bucket, key, writeErr)
		}
	}
	return metaToInfo(key, meta, size, stat.ModTime()), nil
}

type sectionReadCloser struct {
	io.Reader
	closer io.Closer
}

func (s *sectionReadCloser) Close() error { return s.closer.Close() }

func computeMD5(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func quotedETag(sum []byte) string { return `"` + hex.EncodeToString(sum) + `"` }

func weakETag(size int64, mod time.Time) string {
	return `"` + hex.EncodeToString([]byte(fmt.Sprintf("%d-%d", size, mod.UnixNano()))) + `"`
}

func guessContentType(key string) string {
	ext := filepath.Ext(key)
	if ext == "" {
		return "application/octet-stream"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		if idx := strings.IndexByte(ct, ';'); idx > 0 {
			ct = ct[:idx]
		}
		return ct
	}
	return "application/octet-stream"
}

func cloneMeta(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func metaToInfo(key string, meta *Meta, size int64, mod time.Time) contracts.ObjectInfo {
	return contracts.ObjectInfo{
		Key:          key,
		ETag:         meta.ETag,
		ContentType:  meta.ContentType,
		ContentMD5:   meta.ContentMD5,
		UserMeta:     cloneMeta(meta.UserMeta),
		StorageClass: "STANDARD",
		Size:         size,
		ModTime:      mod,
		Dir:          meta.Dir,
		Hashed:       meta.Hashed,
	}
}

// checkWritePrecondition evaluates If-Match / If-None-Match against the
// current object. It runs just before the atomic commit to keep the race
// window with concurrent writers as small as the filesystem allows.
func (b *Backend) checkWritePrecondition(ctx context.Context, bucket, key string, opts contracts.PutObjectOptions) *contracts.S3Error {
	info, err := b.HeadObject(ctx, bucket, key)
	exists := err == nil
	if opts.IfNoneMatch == "*" && exists {
		return contracts.PreconditionFailed("the object already exists")
	}
	if opts.IfMatch != "" {
		if !exists || normalizeETag(info.ETag) != normalizeETag(opts.IfMatch) {
			return contracts.PreconditionFailed("If-Match condition failed")
		}
	}
	return nil
}

func normalizeETag(etag string) string {
	return strings.Trim(strings.TrimSpace(etag), "\"")
}

// linkUnsupported reports whether the filesystem refused link(2) for reasons
// other than "target exists", in which case rename is used instead.
func linkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}
