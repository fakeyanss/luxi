package native

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// Stateless multipart emulation.
//
// Some providers have no S3-style multipart API (GCS uses resumable uploads,
// Azure uses staged blocks). Rather than leak those differences into the S3
// surface, luxi keeps multipart state in the upload ID itself: each part is a
// hidden object whose key is derived from the upload ID, and completion
// concatenates the parts back into the destination object. No local metadata
// is kept, so the gateway stays stateless and any luxi instance can resume an
// upload started on another.

const (
	stagingPrefix = ".luxi-mpu/"
	// uploadKeyMeta stores the destination key on the staging marker object, so
	// ListMultipartUploads can report the key without any local state.
	uploadKeyMeta = "luxi-mpu-key"
)

func stagingKey(uploadID string, part int) string {
	return fmt.Sprintf("%s%s/%08d", stagingPrefix, uploadID, part)
}
func stagingMetaKey(uploadID string) string {
	return stagingPrefix + uploadID + "/_meta"
}

// NewUploadID returns an opaque, stateless multipart upload identifier.
func NewUploadID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (b *adapter) CreateMultipartUpload(ctx context.Context, bucket, key string, opts contracts.PutObjectOptions) (contracts.MultipartUpload, error) {
	id, err := NewUploadID()
	if err != nil {
		return contracts.MultipartUpload{}, contracts.MapError(err)
	}
	// A zero-length marker object carries the metadata the S3 client supplied
	// at initiation, so CompleteMultipartUpload can restore it.
	meta := CloneMeta(opts.UserMeta)
	if meta == nil {
		meta = make(map[string]string, 1)
	}
	meta[uploadKeyMeta] = key
	opts.UserMeta = meta
	if _, err := b.p.PutObject(ctx, bucket, stagingMetaKey(id), strings.NewReader(""), opts); err != nil {
		return contracts.MultipartUpload{}, err
	}
	return contracts.MultipartUpload{UploadID: id, Key: key, Initiated: time.Now()}, nil
}

func (b *adapter) UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, body io.Reader) (contracts.Part, error) {
	if err := validateUploadID(uploadID); err != nil {
		return contracts.Part{}, err
	}
	opts := contracts.PutObjectOptions{ContentLength: ReaderSize(body)}
	info, err := b.p.PutObject(ctx, bucket, stagingKey(uploadID, partNumber), body, opts)
	if err != nil {
		return contracts.Part{}, err
	}
	return contracts.Part{
		PartNumber:   partNumber,
		Size:         opts.ContentLength,
		ETag:         info.ETag,
		LastModified: info.ModTime,
	}, nil
}

func (b *adapter) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []contracts.CompletePart) (contracts.ObjectInfo, error) {
	if err := validateUploadID(uploadID); err != nil {
		return contracts.ObjectInfo{}, err
	}
	if len(parts) == 0 {
		return contracts.ObjectInfo{}, contracts.InvalidArgument("CompleteMultipartUpload requires at least one part")
	}

	meta := contracts.PutObjectOptions{}
	if info, err := b.p.HeadObject(ctx, bucket, stagingMetaKey(uploadID)); err == nil {
		meta.ContentType = info.ContentType
		meta.UserMeta = CloneMeta(info.UserMeta)
		// The destination key is gateway bookkeeping, not client metadata.
		delete(meta.UserMeta, uploadKeyMeta)
		meta.StorageClass = info.StorageClass
	}

	readers := make([]io.Reader, 0, len(parts))
	closers := make([]io.Closer, 0, len(parts))
	for _, p := range parts {
		res, err := b.p.GetObject(ctx, bucket, stagingKey(uploadID, p.PartNumber), contracts.GetObjectRequest{})
		if err != nil {
			closeAll(closers)
			return contracts.ObjectInfo{}, err
		}
		readers = append(readers, res.Body)
		closers = append(closers, res.Body)
	}
	body := &multiReadCloser{Reader: io.MultiReader(readers...), closers: closers}
	info, err := b.p.PutObject(ctx, bucket, key, body, meta)
	_ = body.Close()
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	// Best effort: stale parts are invisible to clients and harmless, but they
	// should not linger. Failures here must not fail a successful upload.
	b.cleanupUpload(ctx, bucket, uploadID, parts)
	return info, nil
}

func (b *adapter) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	if err := validateUploadID(uploadID); err != nil {
		return err
	}
	b.cleanupUpload(ctx, bucket, uploadID, nil)
	return nil
}

func (b *adapter) ListParts(ctx context.Context, bucket, key, uploadID string) (contracts.ListPartsResult, error) {
	if err := validateUploadID(uploadID); err != nil {
		return contracts.ListPartsResult{}, err
	}
	req := contracts.ListObjectsRequest{Bucket: bucket, Prefix: stagingPrefix + uploadID + "/", MaxKeys: 1000}
	res, err := b.p.ListObjects(ctx, req)
	if err != nil {
		return contracts.ListPartsResult{}, err
	}
	result := contracts.ListPartsResult{UploadID: uploadID, Key: key, IsTruncated: res.IsTruncated}
	for _, o := range res.Objects {
		n, ok := parsePartNumber(o.Key, uploadID)
		if !ok {
			continue
		}
		result.Parts = append(result.Parts, contracts.Part{
			PartNumber:   n,
			Size:         o.Size,
			ETag:         o.ETag,
			LastModified: o.LastModified,
		})
	}
	return result, nil
}

func (b *adapter) ListMultipartUploads(ctx context.Context, bucket string) ([]contracts.MultipartUpload, error) {
	res, err := b.p.ListObjects(ctx, contracts.ListObjectsRequest{
		Bucket: bucket, Prefix: stagingPrefix, Delimiter: "/", MaxKeys: 1000,
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	uploads := make([]contracts.MultipartUpload, 0)
	for _, p := range res.CommonPrefixes {
		id := strings.Trim(strings.TrimPrefix(p, stagingPrefix), "/")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		// The destination key and creation time live on the staging marker.
		info, err := b.p.HeadObject(ctx, bucket, stagingMetaKey(id))
		if err != nil {
			continue
		}
		uploads = append(uploads, contracts.MultipartUpload{
			UploadID:  id,
			Key:       info.UserMeta[uploadKeyMeta],
			Initiated: info.ModTime,
		})
	}
	return uploads, nil
}

func (b *adapter) cleanupUpload(ctx context.Context, bucket, uploadID string, parts []contracts.CompletePart) {
	seen := make(map[int]bool, len(parts))
	for _, p := range parts {
		seen[p.PartNumber] = true
		_ = b.p.DeleteObject(ctx, bucket, stagingKey(uploadID, p.PartNumber))
	}
	res, err := b.p.ListObjects(ctx, contracts.ListObjectsRequest{
		Bucket: bucket, Prefix: stagingPrefix + uploadID + "/", MaxKeys: 1000,
	})
	if err != nil {
		return
	}
	for _, o := range res.Objects {
		if n, ok := parsePartNumber(o.Key, uploadID); ok && seen[n] {
			continue
		}
		_ = b.p.DeleteObject(ctx, bucket, o.Key)
	}
}

func validateUploadID(id string) error {
	if len(id) != 32 {
		return contracts.NoSuchUpload("")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return contracts.NoSuchUpload("")
	}
	return nil
}

func parsePartNumber(key, uploadID string) (int, bool) {
	suffix := strings.TrimPrefix(key, stagingPrefix+uploadID+"/")
	if suffix == key || suffix == "_meta" || len(suffix) != 8 {
		return 0, false
	}
	n := 0
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func filterObjects(in []contracts.Object) []contracts.Object {
	out := in[:0]
	for _, o := range in {
		if !strings.HasPrefix(o.Key, stagingPrefix) {
			out = append(out, o)
		}
	}
	return out
}

func filterPrefixes(in []string) []string {
	out := in[:0]
	for _, p := range in {
		if !strings.HasPrefix(p, stagingPrefix) {
			out = append(out, p)
		}
	}
	return out
}

type multiReadCloser struct {
	io.Reader
	closers []io.Closer
}

func (m *multiReadCloser) Close() error { return closeAll(m.closers) }

func closeAll(closers []io.Closer) error {
	var first error
	for _, c := range closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
