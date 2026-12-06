package cos

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	lifecycleSubresource = "lifecycle"
	maxDocumentSize      = 5 << 20
)

// SupportsBucketSubresource reports whether COS can hold the named bucket
// configuration. COS speaks the S3 lifecycle XML dialect, so the document is
// forwarded byte for byte.
func (d *driver) SupportsBucketSubresource(name string) bool {
	return name == lifecycleSubresource
}

// GetBucketSubresource returns the lifecycle document verbatim.
func (d *driver) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !d.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	resp, err := d.subresourceRequest(ctx, http.MethodGet, bucket, nil, "")
	if err != nil {
		return contracts.BucketSubresourceResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentSize))
	if err != nil {
		return contracts.BucketSubresourceResult{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	return contracts.BucketSubresourceResult{Body: data, ContentType: resp.Header.Get("Content-Type")}, nil
}

// PutBucketSubresource stores the lifecycle document without parsing it.
func (d *driver) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, contentType string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	data, err := io.ReadAll(io.LimitReader(body, maxDocumentSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxDocumentSize {
		return contracts.InvalidRequest("the lifecycle document is too large")
	}
	resp, err := d.subresourceRequest(ctx, http.MethodPut, bucket, data, contentType)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// DeleteBucketSubresource removes the lifecycle document.
func (d *driver) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	resp, err := d.subresourceRequest(ctx, http.MethodDelete, bucket, nil, "")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// subresourceRequest sends a path-style request to the bucket itself. The
// driver's HTTP client carries COS's AuthorizationTransport, so the request is
// signed on the way out and this code never touches the credentials.
func (d *driver) subresourceRequest(ctx context.Context, method, bucket string, body []byte, contentType string) (*http.Response, error) {
	u := *d.serviceURL
	u.Path = "/" + bucket
	u.RawPath = ""
	u.RawQuery = lifecycleSubresource + "="

	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, contracts.InternalError("unable to build the upstream lifecycle request")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, contracts.InternalError("the upstream lifecycle request failed")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	return nil, d.mapSubresourceError(resp)
}

func (d *driver) mapSubresourceError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var payload struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(data, &payload)
	switch {
	case payload.Code == "NoSuchBucket":
		return contracts.NoSuchBucket("")
	case payload.Code == "NoSuchLifecycleConfiguration":
		return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", http.StatusNotFound)
	case resp.StatusCode == http.StatusNotFound:
		return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", http.StatusNotFound)
	case resp.StatusCode == http.StatusForbidden:
		return contracts.AccessDenied("the upstream service denied access to the bucket lifecycle configuration")
	case strings.TrimSpace(payload.Code) != "":
		return contracts.NewS3Error(payload.Code, payload.Message, resp.StatusCode)
	default:
		return contracts.NewS3Error("InternalError", "the upstream service rejected the lifecycle request", resp.StatusCode)
	}
}
