// Package webdav implements the WebDAV storage backend. Luxi fronts clients
// with the S3 protocol and translates each supported operation into HTTP
// requests against an upstream WebDAV server (MKCOL / PROPFIND / GET / HEAD /
// PUT / DELETE). Operations the upstream protocol cannot express faithfully
// are reported as NotImplemented instead of faking success.
package webdav

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	internalMessage = "we encountered an internal error, please try again"
	propfindBody    = `<?xml version="1.0" encoding="utf-8"?>` +
		`<D:propfind xmlns:D="DAV:"><D:prop>` +
		`<D:resourcetype/><D:getcontentlength/><D:getlastmodified/>` +
		`<D:getetag/><D:getcontenttype/><D:creationdate/>` +
		`</D:prop></D:propfind>`
)

// opKind disambiguates errors that carry only an HTTP status (WebDAV rarely
// returns a machine-readable error code, and never one an S3 client accepts).
type opKind uint8

const (
	opBucket opKind = iota
	opCreateBucket
	opDeleteBucket
	opObject
)

// Backend is a stateless WebDAV client rooted at one endpoint. The endpoint
// may carry a base path; bucket and key collections are appended below it.
type Backend struct {
	origin   string // scheme://host, without path
	basePath string // decoded base path without leading/trailing slashes
	username string
	password string
	client   *http.Client
	cap      contracts.Capability
}

// New creates a WebDAV backend. When username is non-empty, every request is
// authenticated with HTTP Basic auth using the supplied credentials.
func New(endpoint, username, password string) (*Backend, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("webdav: endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("webdav: invalid endpoint %q", endpoint)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("webdav: endpoint must not contain a query or fragment: %q", endpoint)
	}
	return &Backend{
		origin:   u.Scheme + "://" + u.Host,
		basePath: strings.Trim(u.Path, "/"),
		username: username,
		password: password,
		client:   &http.Client{},
		cap: contracts.Capability{
			CreateBucket:     true,
			DeleteBucket:     true,
			Range:            true,
			Conditional:      true,
			Copy:             true,
			DeleteMulti:      true,
			Multipart:        false,
			ListDelimiter:    false,
			PresignProxy:     false,
			ConditionalWrite: true,
		},
	}, nil
}

func (b *Backend) Capability() contracts.Capability { return b.cap }

// --- URL helpers -----------------------------------------------------------

func (b *Backend) baseCollectionPath() string {
	if b.basePath == "" {
		return "/"
	}
	return "/" + b.basePath
}

func (b *Backend) bucketCollectionPath(bucket string) string {
	return b.baseCollectionPath() + "/" + url.PathEscape(bucket)
}

func (b *Backend) resourcePath(bucket, key string) string {
	p := b.bucketCollectionPath(bucket)
	if key == "" {
		return p
	}
	for _, seg := range strings.Split(key, "/") {
		p += "/" + url.PathEscape(seg)
	}
	return p
}

func (b *Backend) resourceURL(bucket, key string) string {
	return b.origin + b.resourcePath(bucket, key)
}

// validateBucket accepts both client-facing bucket names and mount targets,
// which may be a path to an existing WebDAV collection.
func validateBucket(bucket string) *contracts.S3Error {
	if bucket == "" {
		return contracts.InvalidBucketName(bucket)
	}
	// Client-facing bucket names follow S3 rules. Mount targets may be a path
	// to an existing WebDAV collection, so validate each path segment instead.
	if !strings.Contains(bucket, "/") {
		if err := contracts.ValidateBucketName(bucket); err != nil {
			return contracts.MapError(err)
		}
		return nil
	}
	for _, seg := range strings.Split(strings.Trim(bucket, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return contracts.InvalidBucketName(bucket)
		}
	}
	return nil
}

func validateKey(key string) *contracts.S3Error {
	if key == "" {
		return contracts.InvalidArgument("object key must not be empty")
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "." || seg == ".." {
			return contracts.InvalidArgument("object key contains an invalid path segment")
		}
	}
	return nil
}

// --- HTTP helpers ----------------------------------------------------------

func (b *Backend) newRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, *contracts.S3Error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, contracts.InternalError(internalMessage)
	}
	if b.username != "" {
		req.SetBasicAuth(b.username, b.password)
	}
	return req, nil
}

// do performs a request and returns a successful response. An error response
// body is always discarded: upstream details must never reach the client.
func (b *Backend) do(req *http.Request, op opKind, resource string) (*http.Response, *contracts.S3Error) {
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, contracts.InternalError(internalMessage)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	_ = resp.Body.Close()
	return nil, mapStatus(op, resp.StatusCode, resource)
}

// mapStatus converts an upstream HTTP status into a normalized S3 error.
func mapStatus(op opKind, status int, resource string) *contracts.S3Error {
	switch status {
	case http.StatusNotFound:
		if op == opBucket || op == opCreateBucket || op == opDeleteBucket {
			return contracts.NoSuchBucket(resource)
		}
		return contracts.NoSuchKey(resource)
	case http.StatusUnauthorized, http.StatusForbidden:
		return contracts.AccessDenied("access to the requested resource is denied")
	case http.StatusConflict:
		switch op {
		case opCreateBucket:
			return contracts.BucketAlreadyExists(resource)
		case opDeleteBucket:
			return contracts.BucketNotEmpty(resource)
		default:
			return contracts.NewS3Error("InvalidRequest", "the request conflicts with the current state of the resource", http.StatusConflict)
		}
	case http.StatusMethodNotAllowed:
		// MKCOL on an existing collection is how WebDAV reports a duplicate.
		if op == opCreateBucket {
			return contracts.BucketAlreadyExists(resource)
		}
		return contracts.NotImplemented("the requested operation is not supported by the WebDAV server")
	case http.StatusNotImplemented:
		return contracts.NotImplemented("the requested operation is not supported by the WebDAV server")
	case http.StatusNotModified:
		return contracts.NewS3Error("NotModified", "the resource has not been modified", http.StatusNotModified)
	case http.StatusPreconditionFailed:
		return contracts.PreconditionFailed("the request precondition failed")
	case http.StatusRequestedRangeNotSatisfiable:
		return contracts.InvalidRange("the requested range cannot be satisfied")
	default:
		return contracts.InternalError(internalMessage)
	}
}

func (b *Backend) propfind(ctx context.Context, bucket, key, depth string, op opKind, resource string) ([]davResponse, *contracts.S3Error) {
	return b.propfindURL(ctx, b.resourceURL(bucket, key), depth, op, resource)
}

func (b *Backend) propfindURL(ctx context.Context, url, depth string, op opKind, resource string) ([]davResponse, *contracts.S3Error) {
	// net/http has no constant for WebDAV's PROPFIND method.
	req, serr := b.newRequest(ctx, "PROPFIND", url, strings.NewReader(propfindBody))
	if serr != nil {
		return nil, serr
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, serr := b.do(req, op, resource)
	if serr != nil {
		return nil, serr
	}
	defer resp.Body.Close()
	var ms multistatus
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil && !errors.Is(err, io.EOF) {
		return nil, contracts.InternalError(internalMessage)
	}
	return ms.Responses, nil
}

// --- PROPFIND XML (matched by local name, independent of namespace prefix) --

type multistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	PropStats []davPropStat `xml:"propstat"`
	Prop      davProp       `xml:"prop"`
}

type davPropStat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

type davProp struct {
	ResourceType  davResourceType `xml:"resourcetype"`
	ContentLength string          `xml:"getcontentlength"`
	LastModified  string          `xml:"getlastmodified"`
	ETag          string          `xml:"getetag"`
	ContentType   string          `xml:"getcontenttype"`
	CreationDate  string          `xml:"creationdate"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (r davResponse) props() davProp {
	var out davProp
	merge := func(p davProp) {
		if out.ResourceType.Collection == nil {
			out.ResourceType.Collection = p.ResourceType.Collection
		}
		if out.ContentLength == "" {
			out.ContentLength = p.ContentLength
		}
		if out.LastModified == "" {
			out.LastModified = p.LastModified
		}
		if out.ETag == "" {
			out.ETag = p.ETag
		}
		if out.ContentType == "" {
			out.ContentType = p.ContentType
		}
		if out.CreationDate == "" {
			out.CreationDate = p.CreationDate
		}
	}
	merge(r.Prop)
	for _, ps := range r.PropStats {
		merge(ps.Prop)
	}
	return out
}

// hrefPath returns the unescaped path carried by a DAV href, resolving
// relative references against the collection that was queried.
func hrefPath(requestedURL, href string) (string, bool) {
	ref, err := url.Parse(strings.TrimSpace(href))
	if err != nil || ref.Path == "" {
		return "", false
	}
	if ref.Host == "" && !strings.HasPrefix(ref.Path, "/") {
		base, err := url.Parse(requestedURL)
		if err != nil {
			return "", false
		}
		ref = base.ResolveReference(ref)
	}
	return ref.Path, true
}

func trimTrailingSlash(p string) string {
	if p == "/" {
		return "/"
	}
	return strings.TrimSuffix(p, "/")
}

// relativeTo returns the unescaped path below base, if p is inside it.
func relativeTo(p, base string) (string, bool) {
	p = trimTrailingSlash(p)
	base = trimTrailingSlash(base)
	if base == "/" {
		if !strings.HasPrefix(p, "/") {
			return "", false
		}
		return strings.TrimPrefix(p, "/"), true
	}
	if p == base {
		return "", true
	}
	if !strings.HasPrefix(p, base+"/") {
		return "", false
	}
	return strings.TrimPrefix(p, base+"/"), true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseHTTPTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	if t, err := http.ParseTime(value); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t
	}
	return time.Time{}
}

func infoFromHeaders(key string, h http.Header) contracts.ObjectInfo {
	info := contracts.ObjectInfo{
		Key:          key,
		ETag:         h.Get("ETag"),
		ContentType:  h.Get("Content-Type"),
		StorageClass: "STANDARD",
		ModTime:      parseHTTPTime(h.Get("Last-Modified")),
	}
	if size, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil {
		info.Size = size
	}
	return info
}

// --- Bucket operations -----------------------------------------------------

func (b *Backend) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	url := b.origin + b.baseCollectionPath()
	responses, serr := b.propfindURL(ctx, url, "1", opBucket, "")
	if serr != nil {
		return nil, serr
	}
	base := b.baseCollectionPath()
	out := make([]contracts.Bucket, 0, len(responses))
	for _, r := range responses {
		props := r.props()
		if props.ResourceType.Collection == nil {
			continue
		}
		p, ok := hrefPath(url, r.Href)
		if !ok {
			continue
		}
		rel, ok := relativeTo(p, base)
		if !ok || rel == "" || strings.Contains(rel, "/") {
			continue
		}
		if contracts.ValidateBucketName(rel) != nil {
			continue
		}
		out = append(out, contracts.Bucket{
			Name:         rel,
			CreationDate: parseHTTPTime(firstNonEmpty(props.LastModified, props.CreationDate)),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *Backend) CreateBucket(ctx context.Context, bucket string) error {
	if serr := validateBucket(bucket); serr != nil {
		return serr
	}
	req, serr := b.newRequest(ctx, "MKCOL", b.resourceURL(bucket, ""), http.NoBody)
	if serr != nil {
		return serr
	}
	resp, serr := b.do(req, opCreateBucket, bucket)
	if serr != nil {
		return serr
	}
	return resp.Body.Close()
}

func (b *Backend) HeadBucket(ctx context.Context, bucket string) error {
	if serr := validateBucket(bucket); serr != nil {
		return serr
	}
	responses, serr := b.propfind(ctx, bucket, "", "0", opBucket, bucket)
	if serr != nil {
		return serr
	}
	for _, r := range responses {
		if r.props().ResourceType.Collection != nil {
			return nil
		}
	}
	return contracts.NoSuchBucket(bucket)
}

func (b *Backend) DeleteBucket(ctx context.Context, bucket string) error {
	if serr := b.HeadBucket(ctx, bucket); serr != nil {
		return serr
	}
	url := b.resourceURL(bucket, "")
	responses, serr := b.propfind(ctx, bucket, "", "1", opDeleteBucket, bucket)
	if serr != nil {
		return serr
	}
	base := b.bucketCollectionPath(bucket)
	for _, r := range responses {
		p, ok := hrefPath(url, r.Href)
		if !ok {
			continue
		}
		if trimTrailingSlash(p) == trimTrailingSlash(base) {
			continue
		}
		if _, inside := relativeTo(p, base); inside {
			return contracts.BucketNotEmpty(bucket)
		}
	}
	req, serr := b.newRequest(ctx, "DELETE", url, http.NoBody)
	if serr != nil {
		return serr
	}
	resp, serr := b.do(req, opDeleteBucket, bucket)
	if serr != nil {
		return serr
	}
	return resp.Body.Close()
}

// --- Object operations -----------------------------------------------------

func (b *Backend) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	if serr := validateBucket(req.Bucket); serr != nil {
		return contracts.ListObjectsResult{}, serr
	}
	if req.Delimiter != "" {
		return contracts.ListObjectsResult{}, contracts.NotImplemented("the WebDAV backend does not support delimiters")
	}
	url := b.resourceURL(req.Bucket, "")
	responses, serr := b.propfind(ctx, req.Bucket, "", "1", opObject, req.Bucket)
	if serr != nil {
		return contracts.ListObjectsResult{}, serr
	}
	base := b.bucketCollectionPath(req.Bucket)
	objects := make([]contracts.Object, 0, len(responses))
	seen := make(map[string]struct{}, len(responses))
	for _, r := range responses {
		p, ok := hrefPath(url, r.Href)
		if !ok {
			continue
		}
		if trimTrailingSlash(p) == trimTrailingSlash(base) {
			continue
		}
		rel, ok := relativeTo(p, base)
		if !ok || rel == "" {
			continue
		}
		props := r.props()
		key := rel
		if props.ResourceType.Collection != nil {
			key += "/"
		}
		if !strings.HasPrefix(key, req.Prefix) {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		obj := contracts.Object{
			Key:          key,
			ETag:         props.ETag,
			Size:         0,
			StorageClass: "STANDARD",
			LastModified: parseHTTPTime(firstNonEmpty(props.LastModified, props.CreationDate)),
		}
		if props.ResourceType.Collection == nil {
			if size, err := strconv.ParseInt(strings.TrimSpace(props.ContentLength), 10, 64); err == nil {
				obj.Size = size
			}
		}
		objects = append(objects, obj)
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })

	startAfter := req.StartAfter
	if req.ContinuationToken != "" {
		decoded, err := base64.URLEncoding.DecodeString(req.ContinuationToken)
		if err != nil {
			return contracts.ListObjectsResult{}, contracts.InvalidArgument("invalid continuation token")
		}
		startAfter = string(decoded)
	}
	maxKeys := req.MaxKeys
	if maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	result := contracts.ListObjectsResult{Objects: []contracts.Object{}}
	for _, obj := range objects {
		if obj.Key <= startAfter {
			continue
		}
		if len(result.Objects) >= maxKeys {
			result.IsTruncated = true
			result.NextContinuationToken = base64.URLEncoding.EncodeToString([]byte(result.Objects[len(result.Objects)-1].Key))
			break
		}
		result.Objects = append(result.Objects, obj)
	}
	return result, nil
}

func (b *Backend) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	if serr := validateBucket(bucket); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if serr := validateKey(key); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	req, serr := b.newRequest(ctx, "HEAD", b.resourceURL(bucket, key), nil)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	resp, serr := b.do(req, opObject, key)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	defer resp.Body.Close()
	return infoFromHeaders(key, resp.Header), nil
}

func (b *Backend) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	if serr := validateBucket(bucket); serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	if serr := validateKey(key); serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	request, serr := b.newRequest(ctx, "GET", b.resourceURL(bucket, key), nil)
	if serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	// WebDAV rides on HTTP, so range and conditional requests are forwarded
	// verbatim and let the upstream server apply RFC 7233 / RFC 7232.
	if req.Range != nil {
		request.Header.Set("Range", formatRange(req.Range))
	}
	if req.IfMatch != "" {
		request.Header.Set("If-Match", req.IfMatch)
	}
	if req.IfNoneMatch != "" {
		request.Header.Set("If-None-Match", req.IfNoneMatch)
	}
	if req.IfModifiedSince != nil {
		request.Header.Set("If-Modified-Since", req.IfModifiedSince.UTC().Format(http.TimeFormat))
	}
	if req.IfUnmodifiedSince != nil {
		request.Header.Set("If-Unmodified-Since", req.IfUnmodifiedSince.UTC().Format(http.TimeFormat))
	}
	resp, serr := b.do(request, opObject, key)
	if serr != nil {
		return contracts.GetObjectResult{}, serr
	}
	return contracts.GetObjectResult{
		Info:         infoFromHeaders(key, resp.Header),
		Body:         resp.Body,
		ContentRange: resp.Header.Get("Content-Range"),
	}, nil
}

// formatRange renders a RangeSpec as a single-range HTTP header value.
func formatRange(spec *contracts.RangeSpec) string {
	if spec.Suffix {
		return "bytes=-" + strconv.FormatInt(spec.End, 10)
	}
	if spec.End < 0 {
		return "bytes=" + strconv.FormatInt(spec.Start, 10) + "-"
	}
	return "bytes=" + strconv.FormatInt(spec.Start, 10) + "-" + strconv.FormatInt(spec.End, 10)
}

// countingReader tracks the streamed body size without buffering it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (b *Backend) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	if serr := validateBucket(bucket); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if serr := validateKey(key); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if body == nil {
		body = http.NoBody
	}
	counter := &countingReader{r: body}
	request, serr := b.newRequest(ctx, "PUT", b.resourceURL(bucket, key), counter)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if opts.ContentType != "" {
		request.Header.Set("Content-Type", opts.ContentType)
	}
	if opts.ContentMD5 != "" {
		request.Header.Set("Content-MD5", opts.ContentMD5)
	}
	if opts.IfNoneMatch != "" {
		request.Header.Set("If-None-Match", opts.IfNoneMatch)
	}
	if opts.IfMatch != "" {
		request.Header.Set("If-Match", opts.IfMatch)
	}
	resp, serr := b.do(request, opObject, key)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	defer resp.Body.Close()

	info := infoFromHeaders(key, resp.Header)
	if info.Size <= 0 {
		info.Size = counter.n
	}
	if info.ContentType == "" {
		info.ContentType = opts.ContentType
	}
	if info.ModTime.IsZero() {
		info.ModTime = time.Now()
	}
	return info, nil
}

func (b *Backend) DeleteObject(ctx context.Context, bucket, key string) error {
	if serr := validateBucket(bucket); serr != nil {
		return serr
	}
	if serr := validateKey(key); serr != nil {
		return serr
	}
	req, serr := b.newRequest(ctx, "DELETE", b.resourceURL(bucket, key), http.NoBody)
	if serr != nil {
		return serr
	}
	resp, serr := b.do(req, opObject, key)
	if serr != nil {
		return serr
	}
	return resp.Body.Close()
}

// --- Unsupported operations -----------------------------------------------

// CopyObject maps onto WebDAV's COPY method, which copies server side. An
// overwrite is implied by S3 semantics; WebDAV requires Overwrite: T, which is
// its default. Metadata replacement cannot be expressed, so it is rejected
// instead of being silently ignored.
func (b *Backend) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts contracts.CopyObjectOptions) (contracts.ObjectInfo, error) {
	if serr := validateBucket(srcBucket); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if serr := validateBucket(dstBucket); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if serr := validateKey(srcKey); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if serr := validateKey(dstKey); serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if opts.ReplaceMetadata {
		return contracts.ObjectInfo{}, contracts.NotImplemented("the WebDAV backend cannot replace metadata during a copy")
	}
	req, serr := b.newRequest(ctx, "COPY", b.resourceURL(srcBucket, srcKey), http.NoBody)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	req.Header.Set("Destination", b.resourceURL(dstBucket, dstKey))
	req.Header.Set("Overwrite", "T")
	if opts.IfMatch != "" {
		req.Header.Set("If-Match", opts.IfMatch)
	}
	if opts.IfUnmodifiedSince != nil {
		req.Header.Set("If-Unmodified-Since", opts.IfUnmodifiedSince.UTC().Format(http.TimeFormat))
	}
	resp, serr := b.do(req, opObject, dstKey)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if err := resp.Body.Close(); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	// COPY returns no entity headers, so read the destination back.
	info, err := b.HeadObject(ctx, dstBucket, dstKey)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	return info, nil
}

func (b *Backend) CreateMultipartUpload(_ context.Context, _, _ string, _ contracts.PutObjectOptions) (contracts.MultipartUpload, error) {
	return contracts.MultipartUpload{}, contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}

func (b *Backend) UploadPart(_ context.Context, _, _, _ string, _ int, _ io.Reader) (contracts.Part, error) {
	return contracts.Part{}, contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}

func (b *Backend) CompleteMultipartUpload(_ context.Context, _, _, _ string, _ []contracts.CompletePart) (contracts.ObjectInfo, error) {
	return contracts.ObjectInfo{}, contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}

func (b *Backend) AbortMultipartUpload(_ context.Context, _, _, _ string) error {
	return contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}

func (b *Backend) ListParts(_ context.Context, _, _, _ string) (contracts.ListPartsResult, error) {
	return contracts.ListPartsResult{}, contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}

func (b *Backend) ListMultipartUploads(_ context.Context, _ string) ([]contracts.MultipartUpload, error) {
	return nil, contracts.NotImplemented("the WebDAV backend does not support multipart uploads")
}
