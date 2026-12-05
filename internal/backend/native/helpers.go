// Package native adapts per-provider SDK wrappers to luxi's single public
// backend contract, contracts.StorageBackend.
//
// There is deliberately no second backend interface here: primitives is a
// private, in-package contract listing only the raw operations an SDK wrapper
// must expose. Adapt wraps such a wrapper and supplies the S3 semantics shared
// by every provider: capability negotiation, error normalization, and the
// stateless multipart/copy emulation built on plain object operations.
// Callers outside this package only ever see contracts.StorageBackend.
package native

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

// Options is the normalized configuration shared by all native drivers. It
// carries only primitives so provider packages never import the config layer.
type Options struct {
	Endpoint         string
	Region           string
	AccessKey        string
	SecretKey        string
	SecurityToken    string
	AccountName      string
	AccountKey       string
	ConnectionString string
	ProjectID        string
	CredentialsFile  string
	CredentialsJSON  string
	ForcePathStyle   bool
	DisableSSL       bool
	Anonymous        bool // use unsigned requests (local/httptest endpoints)
	HTTPClient       *http.Client
}

// OpKind classifies a failed operation so a provider error can be mapped onto
// the right S3 error without leaking backend details to clients.
type OpKind int

const (
	OpOther OpKind = iota
	OpBucket
	OpCreateBucket
	OpDeleteBucket
	OpObject
)

// primitives is the private narrow contract implemented by each provider's
// SDK wrapper. It is an implementation detail of Adapt, not a second backend
// interface: these eleven operations cannot be derived generically.
type primitives interface {
	Name() string
	Capability() contracts.Capability

	ListBuckets(ctx context.Context) ([]contracts.Bucket, error)
	CreateBucket(ctx context.Context, bucket string) error
	HeadBucket(ctx context.Context, bucket string) error
	DeleteBucket(ctx context.Context, bucket string) error

	ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error)
	HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error)
	GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error)
	PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error)
	DeleteObject(ctx context.Context, bucket, key string) error
}

// adapter implements contracts.StorageBackend on top of primitives.
type adapter struct {
	p   primitives
	cap contracts.Capability
}

// Adapt wraps an SDK wrapper into the full contracts.StorageBackend.
// Copy, DeleteObjects and multipart are derived here from plain object
// operations, so every native provider gets identical S3 semantics without
// reimplementing them per SDK.
func Adapt(p primitives) contracts.StorageBackend {
	if p == nil {
		panic("native: nil primitives")
	}
	cap := p.Capability()
	cap.Copy = true
	cap.DeleteMulti = true
	cap.Multipart = true
	cap.PresignProxy = false
	return &adapter{p: p, cap: cap}
}

func (b *adapter) Capability() contracts.Capability { return b.cap }

func (b *adapter) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	return b.p.ListBuckets(ctx)
}
func (b *adapter) CreateBucket(ctx context.Context, bucket string) error {
	return b.p.CreateBucket(ctx, bucket)
}
func (b *adapter) HeadBucket(ctx context.Context, bucket string) error {
	return b.p.HeadBucket(ctx, bucket)
}
func (b *adapter) DeleteBucket(ctx context.Context, bucket string) error {
	return b.p.DeleteBucket(ctx, bucket)
}

// ListObjects hides luxi's internal multipart staging area from clients.
func (b *adapter) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	out, err := b.p.ListObjects(ctx, req)
	if err != nil {
		return out, err
	}
	out.Objects = filterObjects(out.Objects)
	out.CommonPrefixes = filterPrefixes(out.CommonPrefixes)
	return out, nil
}

func (b *adapter) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	return b.p.HeadObject(ctx, bucket, key)
}
func (b *adapter) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	return b.p.GetObject(ctx, bucket, key, req)
}
func (b *adapter) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	return b.p.PutObject(ctx, bucket, key, body, opts)
}
func (b *adapter) DeleteObject(ctx context.Context, bucket, key string) error {
	return b.p.DeleteObject(ctx, bucket, key)
}

// CopyObject performs a streaming copy. Conditions are enforced by the
// provider's conditional GET, so a failed precondition never produces a
// destination object. When ReplaceMetadata is false the source metadata is
// carried over.
func (b *adapter) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts contracts.CopyObjectOptions) (contracts.ObjectInfo, error) {
	src, err := b.p.GetObject(ctx, srcBucket, srcKey, contracts.GetObjectRequest{})
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	defer src.Body.Close()
	if serr := CheckConditions(src.Info, opts.IfMatch, opts.IfNoneMatch, opts.IfModifiedSince, opts.IfUnmodifiedSince); serr != nil {
		return contracts.ObjectInfo{}, serr
	}

	putOpts := opts.PutObjectOptions
	if !opts.ReplaceMetadata {
		putOpts.ContentType = ValueOr(src.Info.ContentType, putOpts.ContentType)
		putOpts.UserMeta = CloneMeta(src.Info.UserMeta)
		putOpts.StorageClass = ValueOr(src.Info.StorageClass, putOpts.StorageClass)
		putOpts.ContentLength = src.Info.Size
	}
	return b.p.PutObject(ctx, dstBucket, dstKey, src.Body, putOpts)
}

// ---- Stateless multipart emulation ---------------------------------------
//
// Some providers have no S3-style multipart API (GCS uses resumable uploads,
// Azure uses staged blocks). Rather than leak those differences into the S3
// surface, luxi keeps multipart state in the upload ID itself: each part is a
// hidden object whose key is derived from the upload ID, and completion
// concatenates the parts back into the destination object. No local metadata
// is kept, so the gateway stays stateless and any luxi instance can resume an
// upload started on another.

const stagingPrefix = ".luxi-mpu/"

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
		return contracts.MultipartUpload{}, domain.MapError(err)
	}
	// A zero-length marker object carries the metadata the S3 client supplied
	// at initiation, so CompleteMultipartUpload can restore it.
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
		return contracts.ObjectInfo{}, domain.InvalidArgument("CompleteMultipartUpload requires at least one part")
	}

	meta := contracts.PutObjectOptions{}
	if info, err := b.p.HeadObject(ctx, bucket, stagingMetaKey(uploadID)); err == nil {
		meta.ContentType = info.ContentType
		meta.UserMeta = CloneMeta(info.UserMeta)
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
		uploads = append(uploads, contracts.MultipartUpload{UploadID: id})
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

// ---- shared helpers -------------------------------------------------------

func validateUploadID(id string) error {
	if len(id) != 32 {
		return domain.NoSuchUpload("")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return domain.NoSuchUpload("")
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

// CloneMeta copies user metadata so callers never mutate SDK-owned maps.
func CloneMeta(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// ValueOr returns fallback when value is empty.
func ValueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// FormatRange renders a normalized range as an HTTP Range header value.
func FormatRange(spec *contracts.RangeSpec) string {
	if spec == nil {
		return ""
	}
	if spec.Suffix {
		return fmt.Sprintf("bytes=-%d", spec.End)
	}
	if spec.End < 0 {
		return fmt.Sprintf("bytes=%d-", spec.Start)
	}
	return fmt.Sprintf("bytes=%d-%d", spec.Start, spec.End)
}

// ReaderSize reports a known payload length when the reader exposes one.
func ReaderSize(r io.Reader) int64 {
	if r == nil {
		return 0
	}
	switch v := r.(type) {
	case interface{ Len() int }:
		if n := int64(v.Len()); n >= 0 {
			return n
		}
	case interface{ Size() int64 }:
		if n := v.Size(); n >= 0 {
			return n
		}
	}
	return 0
}

// MakeObjectInfo builds a normalized DTO with a default storage class.
func MakeObjectInfo(key, etag, contentType, contentMD5 string, meta map[string]string,
	storageClass string, size int64, modTime time.Time) contracts.ObjectInfo {
	if modTime.IsZero() {
		modTime = time.Now()
	}
	return contracts.ObjectInfo{
		Key:          key,
		ETag:         etag,
		ContentType:  contentType,
		ContentMD5:   contentMD5,
		UserMeta:     CloneMeta(meta),
		StorageClass: ValueOr(storageClass, "STANDARD"),
		Size:         size,
		ModTime:      modTime,
	}
}

// CheckConditions enforces S3 copy-source preconditions against object
// metadata. The API layer performs the same check for GET/HEAD responses;
// CopyObject needs it here because the source is read internally.
func CheckConditions(info contracts.ObjectInfo, ifMatch, ifNoneMatch string,
	ifModifiedSince, ifUnmodifiedSince *time.Time) *domain.S3Error {
	matched := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if ifMatch != "" && !matched(ifMatch) {
		return domain.PreconditionFailed("If-Match condition failed")
	}
	if ifNoneMatch != "" && matched(ifNoneMatch) {
		return domain.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if ifModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(ifModifiedSince.Truncate(time.Second)) {
		return domain.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if ifUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(ifUnmodifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	return nil
}

// MapStatus converts a provider error into a normalized S3 error. code is the
// provider's own error code, status the HTTP status. Provider detail is never
// included in the client-facing message.
func MapStatus(err error, status int, code string, op OpKind) *domain.S3Error {
	if err == nil {
		return nil
	}
	var serr *domain.S3Error
	if errors.As(err, &serr) {
		return serr
	}

	c := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	switch c {
	case "nosuchbucket", "bucketnotfound", "containernotfound", "notfound":
		serr = domain.NoSuchBucket("")
	case "nosuchkey", "blobnotfound", "keynotfound", "nosuchupload", "objectnotfound":
		serr = domain.NoSuchKey("")
	case "bucketalreadyexists", "bucketalreadyownedbyyou", "containeralreadyexists":
		serr = domain.BucketAlreadyExists("")
	case "bucketnotempty", "containernotempty":
		serr = domain.BucketNotEmpty("")
	case "accessdenied", "forbidden", "authenticationfailed", "signaturedoesnotmatch", "invalidaccesskeyid":
		serr = domain.AccessDenied("access to the requested resource is denied")
	case "invalidrange", "requestedrangenotsatisfiable":
		serr = domain.InvalidRange("the requested range is not satisfiable")
	case "preconditionfailed", "conditionnotmet":
		serr = domain.PreconditionFailed("at least one of the preconditions you specified did not hold")
	}
	if serr == nil {
		switch {
		case status == http.StatusNotFound:
			if op == OpObject {
				serr = domain.NoSuchKey("")
			} else {
				serr = domain.NoSuchBucket("")
			}
		case status == http.StatusConflict && op == OpCreateBucket:
			serr = domain.BucketAlreadyExists("")
		case status == http.StatusConflict && op == OpDeleteBucket:
			serr = domain.BucketNotEmpty("")
		case status == http.StatusForbidden || status == http.StatusUnauthorized:
			serr = domain.AccessDenied("access to the requested resource is denied")
		case status == http.StatusPreconditionFailed:
			serr = domain.PreconditionFailed("at least one of the preconditions you specified did not hold")
		case status == http.StatusRequestedRangeNotSatisfiable:
			serr = domain.InvalidRange("the requested range is not satisfiable")
		default:
			serr = domain.InternalError("we encountered an internal error, please try again")
		}
	}
	serr.Cause = err
	return serr
}

var _ contracts.StorageBackend = (*adapter)(nil)
