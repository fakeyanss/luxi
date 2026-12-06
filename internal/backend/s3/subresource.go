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

// Only configuration that the gateway itself does not interpret is forwarded.
// ACL is excluded because access control stays with the identity whitelist;
// tagging is excluded because bucket tags are consumed by billing and
// lifecycle rules upstream, so a silent passthrough would mix taxonomies.
var bucketSubresources = map[string]bool{
	"policy":    true,
	"lifecycle": true,
}

func (b *Backend) SupportsBucketSubresource(name string) bool {
	return bucketSubresources[name]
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
	target := b.endpoint + "/" + bucket
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, contracts.InternalError("unable to build the upstream request")
	}
	// The signer canonicalizes the query to "policy=" on the wire; S3 accepts
	// both forms, so the empty value is kept as-is.
	req.URL.RawQuery = name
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
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil, mapSubresourceStatus(resp.StatusCode, name, bucket)
}

func mapSubresourceStatus(status int, name, bucket string) *contracts.S3Error {
	switch status {
	case http.StatusNotFound:
		switch name {
		case "policy":
			return contracts.NewS3Error("NoSuchBucketPolicy", "the bucket policy does not exist", status)
		case "lifecycle":
			return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", status)
		case "tagging":
			return contracts.NewS3Error("NoSuchTagSet", "the bucket has no tag set", status)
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
