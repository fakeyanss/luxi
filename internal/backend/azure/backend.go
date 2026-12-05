// Package azure implements the native Azure Blob Storage REST protocol driver
// using the official azblob Go SDK. Requests are signed with Shared Key and
// use x-ms-* headers, not the S3 protocol.
package azure

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// driver maps the Azure Blob SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client *azblob.Client
}

// New builds an Azure Blob client with an account Shared Key credential.
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccountName == "" || o.AccountKey == "" {
		return nil, errors.New("azure: account_name and account_key are required")
	}
	cred, err := azblob.NewSharedKeyCredential(o.AccountName, o.AccountKey)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimSpace(o.Endpoint)
	if endpoint == "" {
		endpoint = "https://" + o.AccountName + ".blob.core.windows.net/"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("azure: invalid endpoint %q", endpoint)
	}
	opts := &azblob.ClientOptions{}
	if u.Scheme == "http" {
		opts.InsecureAllowCredentialWithHTTP = true
	}
	if o.HTTPClient != nil {
		opts.Transport = o.HTTPClient
	}
	client, err := azblob.NewClientWithSharedKeyCredential(endpoint, cred, opts)
	if err != nil {
		return nil, err
	}
	return native.Adapt(&driver{client: client}), nil
}

func (d *driver) Name() string { return "azure" }

func (d *driver) Capability() contracts.Capability {
	return contracts.Capability{
		CreateBucket:  true,
		DeleteBucket:  true,
		Range:         true,
		Conditional:   true,
		ListDelimiter: true,
	}
}

func (d *driver) container(bucket string) *container.Client {
	return d.client.ServiceClient().NewContainerClient(bucket)
}

func (d *driver) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	pager := d.client.NewListContainersPager(nil)
	res := make([]contracts.Bucket, 0)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, mapErr(err, native.OpOther)
		}
		for _, c := range page.ContainerItems {
			if c == nil || c.Name == nil {
				continue
			}
			var created time.Time
			if c.Properties != nil && c.Properties.LastModified != nil {
				created = *c.Properties.LastModified
			}
			res = append(res, contracts.Bucket{Name: *c.Name, CreationDate: created})
		}
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	_, err := d.client.CreateContainer(ctx, bucket, nil)
	return mapErr(err, native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	_, err := d.container(bucket).GetProperties(ctx, nil)
	return mapErr(err, native.OpBucket)
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := d.client.DeleteContainer(ctx, bucket, nil)
	return mapErr(err, native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	max := int32(clampMaxKeys(req.MaxKeys))
	marker := ""
	if req.ContinuationToken != "" {
		marker = req.ContinuationToken
	} else if req.StartAfter != "" {
		marker = req.StartAfter
	}

	res := contracts.ListObjectsResult{
		Objects:        make([]contracts.Object, 0),
		CommonPrefixes: make([]string, 0),
	}
	if req.Delimiter != "" {
		opt := &container.ListBlobsHierarchyOptions{MaxResults: &max}
		if req.Prefix != "" {
			opt.Prefix = &req.Prefix
		}
		if marker != "" {
			opt.Marker = &marker
		}
		pager := d.container(req.Bucket).NewListBlobsHierarchyPager(req.Delimiter, opt)
		if !pager.More() {
			return res, nil
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
		}
		if page.Segment != nil {
			for _, b := range page.Segment.BlobItems {
				res.Objects = append(res.Objects, listedObject(b))
			}
			for _, p := range page.Segment.BlobPrefixes {
				if p != nil && p.Name != nil {
					res.CommonPrefixes = append(res.CommonPrefixes, *p.Name)
				}
			}
		}
		if page.NextMarker != nil {
			res.NextContinuationToken = *page.NextMarker
			res.IsTruncated = *page.NextMarker != ""
		}
		return res, nil
	}

	opt := &container.ListBlobsFlatOptions{MaxResults: &max, Include: container.ListBlobsInclude{Metadata: true}}
	if req.Prefix != "" {
		opt.Prefix = &req.Prefix
	}
	if marker != "" {
		opt.Marker = &marker
	}
	pager := d.container(req.Bucket).NewListBlobsFlatPager(opt)
	if !pager.More() {
		return res, nil
	}
	page, err := pager.NextPage(ctx)
	if err != nil {
		return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
	}
	if page.Segment != nil {
		for _, b := range page.Segment.BlobItems {
			res.Objects = append(res.Objects, listedObject(b))
		}
	}
	if page.NextMarker != nil {
		res.NextContinuationToken = *page.NextMarker
		res.IsTruncated = *page.NextMarker != ""
	}
	return res, nil
}

func listedObject(b *container.BlobItem) contracts.Object {
	if b == nil || b.Name == nil {
		return contracts.Object{}
	}
	o := contracts.Object{Key: *b.Name}
	if b.Properties != nil {
		if b.Properties.ContentLength != nil {
			o.Size = *b.Properties.ContentLength
		}
		if b.Properties.LastModified != nil {
			o.LastModified = *b.Properties.LastModified
		}
		if b.Properties.ETag != nil {
			o.ETag = string(*b.Properties.ETag)
		}
		if b.Properties.AccessTier != nil {
			o.StorageClass = string(*b.Properties.AccessTier)
		}
	}
	o.StorageClass = native.ValueOr(o.StorageClass, "STANDARD")
	return o
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	resp, err := d.container(bucket).NewBlobClient(key).GetProperties(ctx, nil)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return infoFromProps(key, resp), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	bc := d.container(bucket).NewBlobClient(key)
	opt := &blob.DownloadStreamOptions{}
	if spec := req.Range; spec != nil {
		if spec.Suffix {
			props, err := bc.GetProperties(ctx, nil)
			if err != nil {
				return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
			}
			size := int64(0)
			if props.ContentLength != nil {
				size = *props.ContentLength
			}
			offset := size - spec.End
			if offset < 0 {
				offset = 0
			}
			opt.Range = blob.HTTPRange{Offset: offset, Count: size - offset}
		} else if spec.End < 0 {
			opt.Range = blob.HTTPRange{Offset: spec.Start}
		} else {
			opt.Range = blob.HTTPRange{Offset: spec.Start, Count: spec.End - spec.Start + 1}
		}
	}
	resp, err := bc.DownloadStream(ctx, opt)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	return contracts.GetObjectResult{
		Info:         infoFromDownload(key, &resp),
		Body:         resp.Body,
		ContentRange: strVal(resp.ContentRange),
	}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	uopt := &azblob.UploadStreamOptions{}
	headers := &blob.HTTPHeaders{}
	if opts.ContentType != "" {
		headers.BlobContentType = &opts.ContentType
	}
	if opts.ContentMD5 != "" {
		if raw, err := base64.StdEncoding.DecodeString(opts.ContentMD5); err == nil {
			headers.BlobContentMD5 = raw
		}
	}
	uopt.HTTPHeaders = headers
	if len(opts.UserMeta) > 0 {
		m := make(map[string]*string, len(opts.UserMeta))
		for k, v := range opts.UserMeta {
			value := v
			m[k] = &value
		}
		uopt.Metadata = m
	}
	if opts.StorageClass != "" {
		tier := blob.AccessTier(opts.StorageClass)
		uopt.AccessTier = &tier
	}
	resp, err := d.client.UploadStream(ctx, bucket, key, body, uopt)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	etag := ""
	if resp.ETag != nil {
		etag = string(*resp.ETag)
	}
	return native.MakeObjectInfo(key, etag, opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, opts.ContentLength, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := d.client.DeleteBlob(ctx, bucket, key, nil)
	return mapErr(err, native.OpObject)
}

func infoFromProps(key string, r blob.GetPropertiesResponse) contracts.ObjectInfo {
	size := int64(0)
	if r.ContentLength != nil {
		size = *r.ContentLength
	}
	var mod time.Time
	if r.LastModified != nil {
		mod = *r.LastModified
	}
	etag := ""
	if r.ETag != nil {
		etag = string(*r.ETag)
	}
	md5 := ""
	if len(r.ContentMD5) > 0 {
		md5 = base64.StdEncoding.EncodeToString(r.ContentMD5)
	}
	return native.MakeObjectInfo(key, etag, strVal(r.ContentType), md5,
		metaMap(r.Metadata), strVal(r.AccessTier), size, mod)
}

func infoFromDownload(key string, r *blob.DownloadStreamResponse) contracts.ObjectInfo {
	size := int64(0)
	if r.ContentLength != nil {
		size = *r.ContentLength
	}
	var mod time.Time
	if r.LastModified != nil {
		mod = *r.LastModified
	}
	etag := ""
	if r.ETag != nil {
		etag = string(*r.ETag)
	}
	md5 := ""
	if len(r.ContentMD5) > 0 {
		md5 = base64.StdEncoding.EncodeToString(r.ContentMD5)
	}
	return native.MakeObjectInfo(key, etag, strVal(r.ContentType), md5,
		metaMap(r.Metadata), "", size, mod)
}

func metaMap(m map[string]*string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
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
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return native.MapStatus(err, re.StatusCode, re.ErrorCode, op)
	}
	return native.MapStatus(err, 0, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
