// Package e2e holds HTTP-level end-to-end tests. This file drives a real luxi
// handler with the official AWS SDK for Go v2 as an external S3 client, using
// full SigV4 signing. It replaced the old Python/boto3 harness.
package e2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/fakeyanss/luxi/internal/routing"
	"github.com/rs/zerolog"
)

const (
	testAccessKey = "compat-ak"
	testSecretKey = "compat-sk"
	testRegion    = "us-east-1"
)

func newEnv(t *testing.T) (*s3.Client, *httptest.Server, func()) {
	t.Helper()
	cfg := config.Default()
	cfg.Server.SkipAuth = false
	cfg.Server.MetricsEnabled = false
	cfg.Identities = []config.IdentityConfig{{
		AccessKey: testAccessKey, SecretKey: testSecretKey, AllowedBuckets: []string{"*"},
	}}
	cfg.Dynamic.AllowDeleteBucket = true
	backend, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := routing.New(nil, &routing.Dynamic{
		Backend: backend, BackendName: "local", AllowDeleteBucket: true,
	})
	handler := api.NewHandler(api.Dependencies{
		Config:    cfg,
		Resolver:  resolver,
		Auth:      auth.NewVerifier(cfg, testRegion),
		AccessLog: observability.NewAccessLogger(zerolog.Nop()),
		Metrics:   observability.NewMetrics(),
		Version:   "compat",
	})
	srv := httptest.NewServer(handler)
	client := s3.NewFromConfig(aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider(testAccessKey, testSecretKey, ""),
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
	})
	return client, srv, func() { srv.Close() }
}

func TestS3ClientCompatibility(t *testing.T) {
	client, srv, closeFn := newEnv(t)
	defer closeFn()
	ctx := context.Background()
	bucket := "compat-bucket"

	// CreateBucket / HeadBucket / ListBuckets
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	listed, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	found := false
	for _, b := range listed.Buckets {
		if aws.ToString(b.Name) == bucket {
			found = true
		}
	}
	if !found {
		t.Fatal("ListBuckets did not include the created bucket")
	}

	// PutObject with user metadata
	payload := []byte("hello from the pure-Go compatibility suite")
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"),
		Body: bytes.NewReader(payload), ContentType: aws.String("text/plain"),
		Metadata: map[string]string{"Origin": "compat"},
	}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}

	// HeadObject
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt")})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if head.ContentLength != int64(len(payload)) {
		t.Fatalf("HeadObject ContentLength = %d, want %d", head.ContentLength, len(payload))
	}
	if head.Metadata["Origin"] != "compat" && head.Metadata["origin"] != "compat" {
		t.Fatalf("HeadObject metadata = %v", head.Metadata)
	}

	// GetObject (full)
	got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt")})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if !bytes.Equal(body, payload) {
		t.Fatalf("GetObject body = %q", body)
	}

	// Range GET
	ranged, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"), Range: aws.String("bytes=0-4"),
	})
	if err != nil {
		t.Fatalf("GetObject range: %v", err)
	}
	rbody, _ := io.ReadAll(ranged.Body)
	_ = ranged.Body.Close()
	if string(rbody) != "hello" {
		t.Fatalf("range body = %q", rbody)
	}

	// Conditional GET (If-None-Match -> 304)
	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"),
		IfNoneMatch: aws.String(aws.ToString(head.ETag)),
	})
	if err == nil {
		t.Fatal("expected If-None-Match precondition to fail")
	}

	// ListObjectsV2 with delimiter
	v2, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Delimiter: aws.String("/"),
	})
	if err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	if len(v2.CommonPrefixes) != 1 || aws.ToString(v2.CommonPrefixes[0].Prefix) != "dir/" {
		t.Fatalf("ListObjectsV2 common prefixes = %v", v2.CommonPrefixes)
	}

	// ListObjects V1
	v1, err := client.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("ListObjects V1: %v", err)
	}
	if len(v1.Contents) != 1 {
		t.Fatalf("ListObjects V1 contents = %d", len(v1.Contents))
	}

	// CopyObject
	if _, err := client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("copy.txt"),
		CopySource: aws.String(bucket + "/dir/hello.txt"),
	}); err != nil {
		t.Fatalf("CopyObject: %v", err)
	}
	copied, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("copy.txt")})
	if err != nil {
		t.Fatalf("GetObject copy: %v", err)
	}
	cbody, _ := io.ReadAll(copied.Body)
	_ = copied.Body.Close()
	if !bytes.Equal(cbody, payload) {
		t.Fatalf("copied body = %q", cbody)
	}

	// Multipart upload lifecycle
	mp, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(bucket), Key: aws.String("big.bin"),
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	part1, err := client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(bucket), Key: aws.String("big.bin"),
		UploadId: mp.UploadId, PartNumber: 1, Body: bytes.NewReader([]byte("part-one-")),
	})
	if err != nil {
		t.Fatalf("UploadPart: %v", err)
	}
	part2, err := client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(bucket), Key: aws.String("big.bin"),
		UploadId: mp.UploadId, PartNumber: 2, Body: bytes.NewReader([]byte("part-two")),
	})
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}
	parts, err := client.ListParts(ctx, &s3.ListPartsInput{
		Bucket: aws.String(bucket), Key: aws.String("big.bin"), UploadId: mp.UploadId,
	})
	if err != nil {
		t.Fatalf("ListParts: %v", err)
	}
	if len(parts.Parts) != 2 {
		t.Fatalf("ListParts = %d", len(parts.Parts))
	}
	if _, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(bucket), Key: aws.String("big.bin"), UploadId: mp.UploadId,
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: []s3types.CompletedPart{
			{PartNumber: 1, ETag: part1.ETag},
			{PartNumber: 2, ETag: part2.ETag},
		}},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	final, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("big.bin")})
	if err != nil {
		t.Fatalf("GetObject multipart: %v", err)
	}
	fbody, _ := io.ReadAll(final.Body)
	_ = final.Body.Close()
	if string(fbody) != "part-one-part-two" {
		t.Fatalf("multipart body = %q", fbody)
	}

	// DeleteObjects + DeleteObject
	if _, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(bucket),
		Delete: &s3types.Delete{Objects: []s3types.ObjectIdentifier{
			{Key: aws.String("copy.txt")}, {Key: aws.String("big.bin")},
		}},
	}); err != nil {
		t.Fatalf("DeleteObjects: %v", err)
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"),
	}); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}

	// Presigned GET/PUT via query SigV4
	presigner := s3.NewPresignClient(client)
	presigned, err := presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("presigned.txt"),
	}, func(o *s3.PresignOptions) { o.Expires = 5 * time.Minute })
	if err != nil {
		t.Fatalf("PresignGetObject: %v", err)
	}
	putPresigned, err := presigner.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("presigned.txt"),
	}, func(o *s3.PresignOptions) { o.Expires = 5 * time.Minute })
	if err != nil {
		t.Fatalf("PresignPutObject: %v", err)
	}
	putReq, _ := http.NewRequest(http.MethodPut, putPresigned.URL, strings.NewReader("presigned-content"))
	putResp, err := srv.Client().Do(putReq)
	if err != nil {
		t.Fatalf("presigned PUT: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("presigned PUT status = %d", putResp.StatusCode)
	}
	getResp, err := srv.Client().Get(presigned.URL)
	if err != nil {
		t.Fatalf("presigned GET: %v", err)
	}
	pbody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || string(pbody) != "presigned-content" {
		t.Fatalf("presigned GET = %d %q", getResp.StatusCode, pbody)
	}

	// Cleanup
	cleanup := []string{"presigned.txt"}
	for _, key := range cleanup {
		_, _ = client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	}
	if _, err := client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
}

// hostRewriteTransport dials the local test server while leaving the signed
// Host header intact, so AWS SDK virtual-host addressing can be exercised
// without wildcard DNS.
type hostRewriteTransport struct {
	base   http.RoundTripper
	target string
}

func (t hostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	uri := *req.URL
	uri.Scheme = "http"
	uri.Host = t.target
	clone.URL = &uri
	if req.Host != "" {
		clone.Host = req.Host
	} else {
		clone.Host = req.URL.Host
	}
	return t.base.RoundTrip(clone)
}

func TestVirtualHostStyleAddressing(t *testing.T) {
	cfg := config.Default()
	cfg.Server.SkipAuth = false
	cfg.Server.MetricsEnabled = false
	cfg.Server.VirtualHostDomains = []string{"s3.example.test"}
	cfg.Identities = []config.IdentityConfig{{
		AccessKey: testAccessKey, SecretKey: testSecretKey, AllowedBuckets: []string{"*"},
	}}
	cfg.Dynamic.AllowDeleteBucket = true
	backend, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := routing.New(nil, &routing.Dynamic{
		Backend: backend, BackendName: "local", AllowDeleteBucket: true,
	})
	handler := api.NewHandler(api.Dependencies{
		Config:    cfg,
		Resolver:  resolver,
		Auth:      auth.NewVerifier(cfg, testRegion),
		AccessLog: observability.NewAccessLogger(zerolog.Nop()),
		Metrics:   observability.NewMetrics(),
		Version:   "compat",
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	newClient := func(endpoint string, pathStyle bool) *s3.Client {
		return s3.NewFromConfig(aws.Config{
			Region:      testRegion,
			Credentials: credentials.NewStaticCredentialsProvider(testAccessKey, testSecretKey, ""),
		}, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = pathStyle
			o.HTTPClient = &http.Client{Transport: hostRewriteTransport{
				base:   http.DefaultTransport,
				target: strings.TrimPrefix(srv.URL, "http://"),
			}}
		})
	}
	client := newClient("http://s3.example.test", false)

	ctx := context.Background()
	bucket := "virtual-bucket"
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("CreateBucket via virtual host: %v", err)
	}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"), Body: strings.NewReader("virtual-body"),
	}); err != nil {
		t.Fatalf("PutObject via virtual host: %v", err)
	}
	got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt")})
	if err != nil {
		t.Fatalf("GetObject via virtual host: %v", err)
	}
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if string(body) != "virtual-body" {
		t.Fatalf("virtual host body = %q", body)
	}

	// The service domain still addresses buckets in the path, so ListBuckets
	// remains reachable without a bucket subdomain.
	listed, err := newClient("http://s3.example.test", true).ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		t.Fatalf("ListBuckets on service domain: %v", err)
	}
	found := false
	for _, b := range listed.Buckets {
		if aws.ToString(b.Name) == bucket {
			found = true
		}
	}
	if !found {
		t.Fatalf("ListBuckets on service domain did not include %q", bucket)
	}

	// An unlisted domain must not be interpreted as a bucket subdomain.
	fallback, err := newClient("http://unlisted.example.test", true).GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("dir/hello.txt"),
	})
	if err != nil {
		t.Fatalf("path-style fallback: %v", err)
	}
	fallbackBody, _ := io.ReadAll(fallback.Body)
	_ = fallback.Body.Close()
	if string(fallbackBody) != "virtual-body" {
		t.Fatalf("path-style fallback body = %q", fallbackBody)
	}
}
