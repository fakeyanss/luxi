// Package local implements the filesystem backend. Data stays in native
// directories; metadata lives in a separate .luxi_meta mirror tree and can be
// deleted without making the data unreadable.
package local

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

// Backend is a stateless local/nfs backend instance rooted at one directory.
// A mount uses the parent of its target as root and the target base name as
// the bucket; the dynamic area uses its configured root.
type Backend struct {
	root   string
	mapper Mapper
	cap    contracts.Capability
}

// New opens (and creates if needed) a backend root.
func New(root string) (*Backend, error) {
	if root == "" {
		return nil, errors.New("local backend root is empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create backend root %q: %w", abs, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return &Backend{
		root: abs,
		cap: contracts.Capability{
			CreateBucket:  true,
			DeleteBucket:  true,
			Range:         true,
			Conditional:   true,
			Copy:          true,
			DeleteMulti:   true,
			Multipart:     true,
			ListDelimiter: true,
			PresignProxy:  false,
		},
	}, nil
}

// Root returns the resolved absolute root directory.
func (b *Backend) Root() string { return b.root }

func (b *Backend) Capability() contracts.Capability { return b.cap }

func (b *Backend) ListBuckets(_ context.Context) ([]contracts.Bucket, error) {
	entries, err := os.ReadDir(b.root)
	if err != nil {
		return nil, domain.MapError(err)
	}
	out := make([]contracts.Bucket, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || domain.ValidateBucketName(entry.Name()) != nil {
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
		return domain.BucketAlreadyExists(bucket)
	}
	if serr.Code != "NoSuchBucket" {
		return serr
	}
	if err := os.Mkdir(filepath.Join(b.root, bucket), 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return domain.BucketAlreadyExists(bucket)
		}
		return domain.MapError(err)
	}
	_ = path
	return nil
}

func (b *Backend) HeadBucket(_ context.Context, bucket string) error {
	_, serr := b.bucketPath(bucket, false)
	return serr
}

func (b *Backend) DeleteBucket(_ context.Context, bucket string) error {
	path, serr := b.bucketPath(bucket, false)
	if serr != nil {
		return serr
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return domain.MapError(err)
	}
	for _, entry := range entries {
		// .luxi_meta is only a mirror and can be discarded with the bucket.
		if entry.Name() == domain.MetaDir {
			continue
		}
		return domain.BucketNotEmpty(bucket)
	}
	metaRoot := filepath.Join(path, domain.MetaDir)
	if err := os.RemoveAll(metaRoot); err != nil {
		return domain.MapError(err)
	}
	if err := os.Remove(path); err != nil {
		return domain.MapError(err)
	}
	return nil
}

type listEntry struct {
	name   string
	object *contracts.Object
	prefix string
}

func (b *Backend) ListObjects(_ context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	bucketRoot, serr := b.bucketPath(req.Bucket, false)
	if serr != nil {
		return contracts.ListObjectsResult{}, serr
	}
	metaRoot := filepath.Join(bucketRoot, domain.MetaDir)
	prefix := req.Prefix
	delimiter := req.Delimiter

	prefixSet := make(map[string]struct{})
	var entries []listEntry
	walkErr := filepath.WalkDir(bucketRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == bucketRoot {
			return nil
		}
		rel, err := filepath.Rel(bucketRoot, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		if parts[0] == domain.MetaDir {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Symlinks are never followed while listing; explicit reads go
			// through safePath and reject escapes.
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".luxi-tmp-") {
			return nil
		}
		meta, _ := loadMeta(metaRoot, rel)
		key, err := b.mapper.KeyFromRel(rel, meta)
		if err != nil || !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if meta == nil || !meta.Dir {
				return nil
			}
			entries = append(entries, listEntry{name: key, object: &contracts.Object{
				Key:          key,
				LastModified: info.ModTime(),
				ETag:         meta.ETag,
				Size:         0,
				StorageClass: "STANDARD",
			}})
			return nil
		}

		if delimiter != "" && !domain.IsDirectoryMarker(key) {
			after := strings.TrimPrefix(key, prefix)
			if idx := strings.Index(after, delimiter); idx >= 0 {
				cp := prefix + after[:idx+len(delimiter)]
				prefixSet[cp] = struct{}{}
				return nil
			}
		}
		etag := ""
		if meta != nil {
			etag = meta.ETag
		}
		if etag == "" {
			etag = weakETag(info.Size(), info.ModTime())
		}
		entries = append(entries, listEntry{name: key, object: &contracts.Object{
			Key:          key,
			LastModified: info.ModTime(),
			ETag:         etag,
			Size:         info.Size(),
			StorageClass: "STANDARD",
		}})
		return nil
	})
	if walkErr != nil {
		return contracts.ListObjectsResult{}, domain.MapError(walkErr)
	}
	for cp := range prefixSet {
		entries = append(entries, listEntry{name: cp, prefix: cp})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	startAfter := req.StartAfter
	if req.ContinuationToken != "" {
		decoded, err := base64.URLEncoding.DecodeString(req.ContinuationToken)
		if err != nil {
			return contracts.ListObjectsResult{}, domain.InvalidArgument("invalid continuation token")
		}
		startAfter = string(decoded)
	}
	maxKeys := req.MaxKeys
	if maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	result := contracts.ListObjectsResult{}
	for _, e := range entries {
		if e.name <= startAfter {
			continue
		}
		if len(result.Objects)+len(result.CommonPrefixes) >= maxKeys {
			result.IsTruncated = true
			result.NextContinuationToken = base64.URLEncoding.EncodeToString([]byte(lastEntryName(result)))
			break
		}
		if e.object != nil {
			result.Objects = append(result.Objects, *e.object)
		} else {
			result.CommonPrefixes = append(result.CommonPrefixes, e.prefix)
		}
	}
	return result, nil
}

func lastEntryName(result contracts.ListObjectsResult) string {
	if len(result.Objects) > 0 {
		return result.Objects[len(result.Objects)-1].Key
	}
	if len(result.CommonPrefixes) > 0 {
		return result.CommonPrefixes[len(result.CommonPrefixes)-1]
	}
	return ""
}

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
		return contracts.GetObjectResult{}, domain.MapError(err)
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
		return contracts.GetObjectResult{}, domain.MapError(err)
	}
	result.ContentRange = fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size)
	result.Body = &sectionReadCloser{Reader: io.LimitReader(f, end-start+1), closer: f}
	return result, nil
}

func (b *Backend) PutObject(_ context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	rel, hashed, err := b.mapKey(bucket, key)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	full, metaRoot, serr := b.safePath(bucket, rel, true)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".luxi-tmp-*")
	if err != nil {
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	hash := md5.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), body)
	if err != nil {
		_ = tmp.Close()
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		return contracts.ObjectInfo{}, domain.MapError(err)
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
			return domain.NoSuchKey(key)
		}
		return domain.MapError(statErr)
	}
	if info.IsDir() {
		entries, err := os.ReadDir(full)
		if err != nil {
			return domain.MapError(err)
		}
		if len(entries) > 0 {
			return domain.AccessDenied("directory marker is not empty")
		}
		if err := os.Remove(full); err != nil {
			return domain.MapError(err)
		}
	} else if err := os.Remove(full); err != nil {
		return domain.MapError(err)
	}
	if err := deleteMeta(metaRoot, rel); err != nil {
		return domain.MapError(err)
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
		return contracts.ObjectInfo{}, domain.NewS3Error("InvalidRequest", "copy source and destination must differ", http.StatusBadRequest)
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
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	defer f.Close()
	return b.PutObject(ctx, dstBucket, dstKey, f, putOpts)
}

func checkCopyConditions(info contracts.ObjectInfo, opts contracts.CopyObjectOptions) *domain.S3Error {
	matches := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if opts.IfMatch != "" && !matches(opts.IfMatch) {
		return domain.PreconditionFailed("x-amz-copy-source-if-match condition failed")
	}
	if opts.IfNoneMatch != "" && matches(opts.IfNoneMatch) {
		return domain.PreconditionFailed("x-amz-copy-source-if-none-match condition failed")
	}
	if opts.IfModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(opts.IfModifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("x-amz-copy-source-if-modified-since condition failed")
	}
	if opts.IfUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(opts.IfUnmodifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("x-amz-copy-source-if-unmodified-since condition failed")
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
			return contracts.ObjectInfo{}, domain.NoSuchKey(key)
		}
		return contracts.ObjectInfo{}, domain.MapError(err)
	}
	meta, metaErr := loadMeta(metaRoot, rel)
	if errors.Is(metaErr, ErrNoMeta) {
		meta = newMeta()
		meta.Key = key
	} else if metaErr != nil {
		return contracts.ObjectInfo{}, domain.MapError(metaErr)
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
			return contracts.ObjectInfo{}, domain.MapError(err)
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

func (b *Backend) mapKey(bucket, key string) (string, bool, error) {
	if err := domain.ValidateBucketName(bucket); err != nil {
		return "", false, domain.InvalidBucketName(bucket)
	}
	rel, hashed, err := b.mapper.MapKey(key)
	if err != nil {
		return "", false, err
	}
	return rel, hashed, nil
}

func (b *Backend) bucketPath(bucket string, allowMissing bool) (string, *domain.S3Error) {
	if err := domain.ValidateBucketName(bucket); err != nil {
		return "", domain.InvalidBucketName(bucket)
	}
	path := filepath.Join(b.root, bucket)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && allowMissing {
			return path, nil
		}
		return "", domain.NoSuchBucket(bucket)
	}
	if !info.IsDir() {
		return "", domain.NoSuchBucket(bucket)
	}
	return path, nil
}

// safePath resolves a relative data path while rejecting symlinks that point
// outside the bucket root.
func (b *Backend) safePath(bucket, rel string, create bool) (string, string, *domain.S3Error) {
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
				return "", "", domain.NoSuchKey(rel)
			}
			return "", "", domain.MapError(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", "", domain.MapError(err)
		}
		if !isWithin(root, resolved) {
			return "", "", domain.AccessDenied("symlink escaping the bucket root is not allowed")
		}
		cur = resolved
	}
	if _, err := os.Lstat(cur); err == nil {
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", "", domain.MapError(err)
		}
		if !isWithin(root, resolved) {
			return "", "", domain.AccessDenied("symlink escaping the bucket root is not allowed")
		}
		cur = resolved
	}
	return cur, filepath.Join(root, domain.MetaDir), nil
}

func validateRel(rel string) *domain.S3Error {
	if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return domain.InvalidArgument("invalid relative path")
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return domain.InvalidArgument("invalid relative path segment")
		}
	}
	return nil
}

func checkConditions(info contracts.ObjectInfo, req contracts.GetObjectRequest) *domain.S3Error {
	if req.IfMatch != "" && !etagMatches(req.IfMatch, info.ETag) {
		return domain.PreconditionFailed("If-Match condition failed")
	}
	if req.IfNoneMatch != "" && etagMatches(req.IfNoneMatch, info.ETag) {
		return domain.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if req.IfModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(req.IfModifiedSince.Truncate(time.Second)) {
		return domain.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if req.IfUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(req.IfUnmodifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	return nil
}

func etagMatches(expected, actual string) bool {
	if expected == "*" {
		return true
	}
	return strings.Trim(expected, `"`) == strings.Trim(actual, `"`)
}

func resolveRange(spec *contracts.RangeSpec, size int64) (int64, int64, *domain.S3Error) {
	if size == 0 {
		return 0, 0, domain.InvalidRange("cannot range over an empty object")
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
		return 0, 0, domain.InvalidRange("requested range is not satisfiable")
	}
	return start, end, nil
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
