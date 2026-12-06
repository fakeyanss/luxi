// Package s3raw forwards bucket configuration documents to an S3-compatible
// endpoint as raw signed HTTP.
//
// It exists because the typed SDK models decode a document into the fields the
// SDK version happens to know, and re-encoding it silently drops everything
// else. A passthrough must not reinterpret the payload, so the bytes go out as
// they came in and only the status code is inspected.
package s3raw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	// lifecycle is the only document forwarded today. ACL and bucket policy are
	// authorization and would form a second permission model next to luxi's
	// identity whitelist; tagging is consumed by upstream billing and lifecycle
	// rules, so forwarding it would mix two taxonomies.
	lifecycle = "lifecycle"

	maxDocumentSize = 5 << 20
)

// Forwarder talks to one S3-compatible endpoint with one fixed credential pair.
type Forwarder struct {
	Endpoint  string // scheme://host[:port], without a trailing slash
	Region    string // empty means us-east-1
	AccessKey string
	SecretKey string
	HTTP      *http.Client // nil means http.DefaultClient
}

// SupportsBucketSubresource reports whether this forwarder can serve the named
// subresource. It is the contracts.BucketSubresourceBackend method, so a driver
// that embeds Forwarder satisfies the interface directly.
func (f *Forwarder) SupportsBucketSubresource(name string) bool { return name == lifecycle }

// GetBucketSubresource returns the lifecycle document verbatim.
func (f *Forwarder) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !f.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	resp, err := f.do(ctx, http.MethodGet, bucket, nil, "")
	if err != nil {
		return contracts.BucketSubresourceResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentSize))
	if err != nil {
		return contracts.BucketSubresourceResult{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	return contracts.BucketSubresourceResult{Body: body, ContentType: resp.Header.Get("Content-Type")}, nil
}

// PutBucketSubresource stores the lifecycle document without parsing it.
func (f *Forwarder) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, contentType string) error {
	if !f.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	data, err := io.ReadAll(io.LimitReader(body, maxDocumentSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxDocumentSize {
		return contracts.InvalidRequest("the lifecycle document is too large")
	}
	resp, err := f.do(ctx, http.MethodPut, bucket, data, contentType)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// DeleteBucketSubresource removes the lifecycle document.
func (f *Forwarder) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !f.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	resp, err := f.do(ctx, http.MethodDelete, bucket, nil, "")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (f *Forwarder) do(ctx context.Context, method, bucket string, body []byte, contentType string) (*http.Response, error) {
	resp, err := f.send(ctx, method, bucket, lifecycle, body, contentType)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil, f.mapStatus(ctx, resp.StatusCode, bucket)
}

// send builds, signs and executes one request, returning the response whatever
// its status so callers can interpret it.
func (f *Forwarder) send(ctx context.Context, method, bucket, query string, body []byte, contentType string) (*http.Response, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(f.Endpoint, "/")+"/"+bucket, reader)
	if err != nil {
		return nil, contracts.InternalError("unable to build the upstream lifecycle request")
	}
	// S3 accepts both "lifecycle" and "lifecycle="; the signer normalizes the
	// query before signing, so either form produces the same signature.
	req.URL.RawQuery = query
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	sum := sha256.Sum256(body)
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	region := f.Region
	if region == "" {
		region = "us-east-1"
	}
	creds := aws.Credentials{AccessKeyID: f.AccessKey, SecretAccessKey: f.SecretKey}
	if err := signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "s3", region, time.Now()); err != nil {
		return nil, contracts.InternalError("unable to sign the upstream lifecycle request")
	}
	client := f.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, contracts.InternalError("the upstream lifecycle request failed")
	}
	return resp, nil
}

// mapStatus turns an upstream status into an S3 error. A 404 is ambiguous for a
// configuration document, so the bucket is probed once on that path only.
func (f *Forwarder) mapStatus(ctx context.Context, status int, bucket string) *contracts.S3Error {
	switch status {
	case http.StatusNotFound:
		exists, err := f.bucketExists(ctx, bucket)
		if err != nil {
			return err
		}
		if !exists {
			return contracts.NoSuchBucket(bucket)
		}
		return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", status)
	case http.StatusForbidden:
		return contracts.AccessDenied("the upstream service denied access to the bucket lifecycle configuration")
	case http.StatusNotImplemented:
		return contracts.NotImplemented("the upstream service does not support the bucket lifecycle configuration")
	default:
		return contracts.NewS3Error("InternalError", "the upstream service rejected the lifecycle request", status)
	}
}

func (f *Forwarder) bucketExists(ctx context.Context, bucket string) (bool, *contracts.S3Error) {
	resp, err := f.send(ctx, http.MethodHead, bucket, "", nil, "")
	if err != nil {
		return false, contracts.InternalError("the upstream bucket check failed")
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, contracts.NewS3Error("InternalError", "the upstream service rejected the bucket check", resp.StatusCode)
	}
}
