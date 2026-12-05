// Package gcs implements the native Google Cloud Storage JSON API driver using
// the official cloud.google.com/go/storage SDK. Requests use Google
// authentication and the GCS JSON API, not the S3 interoperability endpoint.
package gcs

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// driver maps the Google Cloud Storage SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client    *storage.Client
	projectID string
}

// New builds a GCS client. Credentials come from a service-account file or an
// inline JSON blob; when neither is set the SDK's Application Default
// Credentials chain is used. Anonymous mode is for local test endpoints.
func New(ctx context.Context, o config.ProviderSpec) (contracts.StorageBackend, error) {
	opts := make([]option.ClientOption, 0, 3)
	if o.Endpoint != "" {
		opts = append(opts, option.WithEndpoint(o.Endpoint))
	}
	switch {
	case o.CredentialsFile != "":
		opts = append(opts, option.WithCredentialsFile(o.CredentialsFile))
	case o.CredentialsJSON != "":
		opts = append(opts, option.WithCredentialsJSON([]byte(o.CredentialsJSON)))
	case o.Anonymous:
		opts = append(opts, option.WithoutAuthentication())
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return native.Adapt(&driver{client: client, projectID: o.ProjectID}), nil
}

func (d *driver) Name() string { return "gcs" }

func (d *driver) Capability() contracts.Capability {
	return contracts.Capability{
		CreateBucket:  true,
		DeleteBucket:  true,
		Range:         true,
		Conditional:   true,
		ListDelimiter: true,
	}
}

func (d *driver) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	it := d.client.Buckets(ctx, d.projectID)
	res := make([]contracts.Bucket, 0)
	for {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, mapErr(err, native.OpOther)
		}
		res = append(res, contracts.Bucket{Name: attrs.Name, CreationDate: attrs.Created})
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.Bucket(bucket).Create(ctx, d.projectID, nil), native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	_, err := d.client.Bucket(bucket).Attrs(ctx)
	return mapErr(err, native.OpBucket)
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.Bucket(bucket).Delete(ctx), native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	q := &storage.Query{Prefix: req.Prefix, Delimiter: req.Delimiter}
	if req.ContinuationToken == "" && req.StartAfter != "" {
		q.StartOffset = req.StartAfter
	}
	it := d.client.Bucket(req.Bucket).Objects(ctx, q)
	pager := iterator.NewPager(it, clampMaxKeys(req.MaxKeys), req.ContinuationToken)
	var page []*storage.ObjectAttrs
	token, err := pager.NextPage(&page)
	if err != nil {
		return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
	}
	res := contracts.ListObjectsResult{
		Objects:               make([]contracts.Object, 0, len(page)),
		CommonPrefixes:        make([]string, 0),
		IsTruncated:           token != "",
		NextContinuationToken: token,
	}
	for _, a := range page {
		if a.Prefix != "" {
			res.CommonPrefixes = append(res.CommonPrefixes, a.Prefix)
			continue
		}
		res.Objects = append(res.Objects, contracts.Object{
			Key:          a.Name,
			LastModified: a.Updated,
			ETag:         a.Etag,
			Size:         a.Size,
			StorageClass: native.ValueOr(a.StorageClass, "STANDARD"),
		})
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	attrs, err := d.client.Bucket(bucket).Object(key).Attrs(ctx)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return objectInfo(key, attrs), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	obj := d.client.Bucket(bucket).Object(key)
	attrs, err := obj.Attrs(ctx)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	info := objectInfo(key, attrs)

	var reader *storage.Reader
	contentRange := ""
	if spec := req.Range; spec != nil {
		var offset, length int64
		switch {
		case spec.Suffix:
			offset = attrs.Size - spec.End
			if offset < 0 {
				offset = 0
			}
			length = attrs.Size - offset
		case spec.End < 0:
			offset, length = spec.Start, -1
		default:
			offset, length = spec.Start, spec.End-spec.Start+1
		}
		reader, err = obj.NewRangeReader(ctx, offset, length)
		if err == nil {
			contentRange = fmt.Sprintf("bytes %d-%d/%d", offset, offset+reader.Remain()-1, attrs.Size)
		}
	} else {
		reader, err = obj.NewReader(ctx)
	}
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	return contracts.GetObjectResult{Info: info, Body: reader, ContentRange: contentRange}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	w := d.client.Bucket(bucket).Object(key).NewWriter(ctx)
	w.ContentType = opts.ContentType
	w.Metadata = native.CloneMeta(opts.UserMeta)
	w.StorageClass = opts.StorageClass
	if opts.ContentMD5 != "" {
		if raw, err := base64.StdEncoding.DecodeString(opts.ContentMD5); err == nil {
			w.MD5 = raw
		}
	}
	if _, err := io.Copy(w, body); err != nil {
		_ = w.Close()
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	if err := w.Close(); err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	etag := ""
	if attrs := w.Attrs(); attrs != nil {
		etag = attrs.Etag
	}
	return native.MakeObjectInfo(key, etag, opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, opts.ContentLength, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	return mapErr(d.client.Bucket(bucket).Object(key).Delete(ctx), native.OpObject)
}

func objectInfo(key string, a *storage.ObjectAttrs) contracts.ObjectInfo {
	md5 := ""
	if len(a.MD5) > 0 {
		md5 = base64.StdEncoding.EncodeToString(a.MD5)
	}
	return native.MakeObjectInfo(key, a.Etag, a.ContentType, md5, a.Metadata,
		a.StorageClass, a.Size, a.Updated)
}

func clampMaxKeys(n int) int {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return n
}

func mapErr(err error, op native.OpKind) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return native.MapStatus(err, 404, "NoSuchKey", op)
	}
	if errors.Is(err, storage.ErrBucketNotExist) {
		return native.MapStatus(err, 404, "NoSuchBucket", op)
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		code := ""
		if len(ge.Errors) > 0 {
			code = ge.Errors[0].Reason
		}
		return native.MapStatus(err, ge.Code, code, op)
	}
	return native.MapStatus(err, 0, strings.TrimSpace(err.Error()), op)
}

// native.Adapt checks the private primitives contract at the call site in New.
