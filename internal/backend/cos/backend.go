// Package cos implements the native Tencent Cloud COS protocol driver using
// the official github.com/tencentyun/cos-go-sdk-v5 SDK. Requests use COS
// q-sign-algorithm signatures and COS-native headers, not the S3 protocol.
package cos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	sdk "github.com/tencentyun/cos-go-sdk-v5"
)

// driver maps the Tencent COS SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	serviceURL *url.URL
	httpClient *http.Client
	ak         string
	sk         string
	token      string
}

// New builds a COS client factory. The bucket is part of the COS virtual-host
// domain, so a lightweight client is constructed per bucket instead of
// mutating shared state.
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("cos: access_key and secret_key are required")
	}
	endpoint := strings.TrimSpace(o.Endpoint)
	if endpoint == "" {
		if o.Region == "" {
			return nil, errors.New("cos: region or endpoint is required")
		}
		endpoint = "https://cos." + o.Region + ".myqcloud.com"
	}
	su, err := url.Parse(endpoint)
	if err != nil || su.Host == "" || (su.Scheme != "http" && su.Scheme != "https") {
		return nil, errors.New("cos: invalid endpoint")
	}

	tr := &sdk.AuthorizationTransport{
		SecretID: o.AccessKey, SecretKey: o.SecretKey, SessionToken: o.SecurityToken,
		Transport: http.DefaultTransport,
	}
	hc := &http.Client{Transport: tr}
	if o.HTTPClient != nil {
		if o.HTTPClient.Transport != nil {
			tr.Transport = o.HTTPClient.Transport
		}
		hc.Timeout = o.HTTPClient.Timeout
		hc.CheckRedirect = o.HTTPClient.CheckRedirect
		hc.Jar = o.HTTPClient.Jar
	}
	return native.Adapt(&driver{serviceURL: su, httpClient: hc, ak: o.AccessKey, sk: o.SecretKey, token: o.SecurityToken}), nil
}

func (d *driver) client(bucket string) *sdk.Client {
	bu := *d.serviceURL
	bu.Host = bucket + "." + d.serviceURL.Host
	bu.Path = ""
	bu.RawPath = ""
	c := sdk.NewClient(&sdk.BaseURL{BucketURL: &bu, ServiceURL: d.serviceURL}, d.httpClient)
	c.DisableURLCheck()
	c.Conf.ObjectKeySimplifyCheck = false
	return c
}

func (d *driver) Name() string { return "cos" }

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
	c := sdk.NewClient(&sdk.BaseURL{ServiceURL: d.serviceURL}, d.httpClient)
	c.DisableURLCheck()
	out, _, err := c.Service.Get(ctx)
	if err != nil {
		return nil, mapErr(err, native.OpOther)
	}
	res := make([]contracts.Bucket, 0, len(out.Buckets))
	for _, b := range out.Buckets {
		t, _ := time.Parse(time.RFC3339, b.CreationDate)
		res = append(res, contracts.Bucket{Name: b.Name, CreationDate: t})
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	_, err := d.client(bucket).Bucket.Put(ctx, nil)
	return mapErr(err, native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	_, err := d.client(bucket).Bucket.Head(ctx)
	return mapErr(err, native.OpBucket)
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := d.client(bucket).Bucket.Delete(ctx)
	return mapErr(err, native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	opt := &sdk.BucketGetOptions{
		Prefix:       req.Prefix,
		Delimiter:    req.Delimiter,
		EncodingType: req.EncodingType,
		MaxKeys:      clampMaxKeys(req.MaxKeys),
	}
	// COS list uses an opaque marker; luxi's continuation token is that marker.
	if req.ContinuationToken != "" {
		opt.Marker = req.ContinuationToken
	} else if req.StartAfter != "" {
		opt.Marker = req.StartAfter
	}
	out, _, err := d.client(req.Bucket).Bucket.Get(ctx, opt)
	if err != nil {
		return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
	}
	res := contracts.ListObjectsResult{
		Objects:               make([]contracts.Object, 0, len(out.Contents)),
		CommonPrefixes:        append([]string(nil), out.CommonPrefixes...),
		IsTruncated:           out.IsTruncated,
		NextContinuationToken: out.NextMarker,
	}
	for _, o := range out.Contents {
		t, _ := time.Parse(time.RFC3339, o.LastModified)
		res.Objects = append(res.Objects, contracts.Object{
			Key:          o.Key,
			LastModified: t,
			ETag:         o.ETag,
			Size:         o.Size,
			StorageClass: native.ValueOr(o.StorageClass, "STANDARD"),
		})
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	resp, err := d.client(bucket).Object.Head(ctx, key, nil)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return objectInfo(key, resp.Header), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	opt := &sdk.ObjectGetOptions{}
	if req.Range != nil {
		opt.Range = native.FormatRange(req.Range)
	}
	resp, err := d.client(bucket).Object.Get(ctx, key, opt)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	return contracts.GetObjectResult{
		Info:         objectInfo(key, resp.Header),
		Body:         resp.Body,
		ContentRange: resp.Header.Get("Content-Range"),
	}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	hopt := &sdk.ObjectPutHeaderOptions{}
	if opts.ContentType != "" {
		hopt.ContentType = opts.ContentType
	}
	if opts.ContentMD5 != "" {
		hopt.ContentMD5 = opts.ContentMD5
	}
	if opts.ContentLength > 0 {
		hopt.ContentLength = opts.ContentLength
	}
	if opts.StorageClass != "" {
		hopt.XCosStorageClass = opts.StorageClass
	}
	if len(opts.UserMeta) > 0 {
		h := make(http.Header)
		for k, v := range opts.UserMeta {
			h.Set("x-cos-meta-"+k, v)
		}
		hopt.XCosMetaXXX = &h
	}
	resp, err := d.client(bucket).Object.Put(ctx, key, body, &sdk.ObjectPutOptions{ObjectPutHeaderOptions: hopt})
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, resp.Header.Get("ETag"), opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, opts.ContentLength, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := d.client(bucket).Object.Delete(ctx, key)
	return mapErr(err, native.OpObject)
}

func objectInfo(key string, h http.Header) contracts.ObjectInfo {
	size, _ := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	t, _ := http.ParseTime(h.Get("Last-Modified"))
	meta := make(map[string]string)
	for k, v := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-cos-meta-") && len(v) > 0 {
			meta[strings.TrimPrefix(strings.ToLower(k), "x-cos-meta-")] = v[0]
		}
	}
	return native.MakeObjectInfo(key, h.Get("ETag"), h.Get("Content-Type"), h.Get("Content-MD5"),
		meta, h.Get("x-cos-storage-class"), size, t)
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
	if e, ok := sdk.IsCOSError(err); ok {
		status := 0
		if e.Response != nil {
			status = e.Response.StatusCode
		}
		return native.MapStatus(err, status, e.Code, op)
	}
	return native.MapStatus(err, 0, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
