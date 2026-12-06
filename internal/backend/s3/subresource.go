package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// Bucket configuration subresources are forwarded as raw signed HTTP instead
// of typed SDK calls: the payload is opaque to the gateway, provider SDKs
// serialize it differently, and a passthrough should not reinterpret it.
const maxSubresourceSize = 5 << 20

// Only lifecycle is forwarded. It runs entirely in the background upstream and
// never takes part in request authorization, so forwarding it cannot silently
// change who may do what. ACL and bucket policy stay unsupported because they
// would form a second authorization model next to the identity whitelist;
// tagging stays unsupported because upstream bucket tags feed billing and
// lifecycle rules, so forwarding them would mix two taxonomies.
const forwardedSubresource = "lifecycle"

func (b *Backend) SupportsBucketSubresource(name string) bool {
	return name == forwardedSubresource
}

func (b *Backend) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	resp, err := b.doSubresource(ctx, http.MethodGet, bucket, name, nil, 0, "", emptyPayloadHash)
	if err != nil {
		return contracts.BucketSubresourceResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubresourceSize))
	if err != nil {
		return contracts.BucketSubresourceResult{}, contracts.InternalError("unable to read the upstream subresource")
	}
	return contracts.BucketSubresourceResult{Body: body, ContentType: resp.Header.Get("Content-Type")}, nil
}

func (b *Backend) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, contentLength int64, contentType string) error {
	data, err := io.ReadAll(io.LimitReader(body, maxSubresourceSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxSubresourceSize {
		return contracts.InvalidRequest("bucket subresource payload is too large")
	}
	sum := sha256.Sum256(data)
	resp, err := b.doSubresource(ctx, http.MethodPut, bucket, name, bytes.NewReader(data), int64(len(data)), contentType, hex.EncodeToString(sum[:]))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (b *Backend) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	resp, err := b.doSubresource(ctx, http.MethodDelete, bucket, name, nil, 0, "", emptyPayloadHash)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (b *Backend) doSubresource(ctx context.Context, method, bucket, name string, body io.Reader, length int64, contentType, payloadHash string) (*http.Response, error) {
	if !b.SupportsBucketSubresource(name) {
		return nil, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	resp, err := b.doSigned(ctx, method, bucket, name, body, length, contentType, payloadHash)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil, b.mapSubresourceStatus(ctx, resp.StatusCode, name, bucket)
}

// doSigned sends one signed request to the upstream and returns the raw
// response, including non-2xx ones, so callers can interpret the status.
func (b *Backend) doSigned(ctx context.Context, method, bucket, query string, body io.Reader, length int64, contentType, payloadHash string) (*http.Response, error) {
	target := b.endpoint + "/" + bucket
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, contracts.InternalError("unable to build the upstream request")
	}
	// The signer canonicalizes the query to "lifecycle=" on the wire; S3 accepts
	// both forms, so the empty value is kept as-is.
	req.URL.RawQuery = query
	if length > 0 {
		req.ContentLength = length
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: b.accessKey, SecretAccessKey: b.secretKey}
	if err := signer.SignHTTP(ctx, creds, req, payloadHash, "s3", b.region, time.Now()); err != nil {
		return nil, contracts.InternalError("unable to sign the upstream subresource request")
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, contracts.InternalError("upstream subresource request failed")
	}
	return resp, nil
}

// bucketExists answers one question with a signed HEAD: is the bucket there?
// It goes through doSigned rather than the SDK client so it shares the exact
// endpoint, escaping and credential handling of the request that failed.
func (b *Backend) bucketExists(ctx context.Context, bucket string) (bool, *contracts.S3Error) {
	resp, err := b.doSigned(ctx, http.MethodHead, bucket, "", nil, 0, "", emptyPayloadHash)
	if err != nil {
		if serr, ok := err.(*contracts.S3Error); ok {
			return false, serr
		}
		return false, contracts.InternalError("unable to check the upstream bucket")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return false, nil
	case http.StatusOK:
		return true, nil
	default:
		return false, contracts.NewS3Error("InternalError", "the upstream service rejected the bucket check", resp.StatusCode)
	}
}

func (b *Backend) mapSubresourceStatus(ctx context.Context, status int, name, bucket string) *contracts.S3Error {
	switch status {
	case http.StatusNotFound:
		if name == forwardedSubresource {
			// 404 is ambiguous here: either the bucket is gone or it simply has no
			// configuration. Only this rare path pays for a HEAD to tell them apart.
			exists, serr := b.bucketExists(ctx, bucket)
			if serr != nil {
				return serr
			}
			if !exists {
				return contracts.NoSuchBucket(bucket)
			}
			return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", status)
		}
		return contracts.NoSuchBucket(bucket)
	case http.StatusForbidden:
		return contracts.AccessDenied("the upstream service denied access to the bucket " + name)
	case http.StatusNotImplemented:
		return contracts.NotImplemented("the upstream service does not support the bucket " + name)
	default:
		return contracts.NewS3Error("InternalError", "the upstream service rejected the bucket subresource request", status)
	}
}

const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
