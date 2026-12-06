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
	lifecycleQuery  = "lifecycle"
	maxDocumentSize = 5 << 20
)

// GetBucketLifecycle returns the lifecycle document verbatim: COS speaks the S3
// lifecycle XML dialect, so nothing is rewritten on the way through.
func (d *driver) GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error) {
	resp, err := d.request(ctx, http.MethodGet, bucket, nil)
	if err != nil {
		return contracts.BucketLifecycle{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentSize))
	if err != nil {
		return contracts.BucketLifecycle{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	return contracts.BucketLifecycle{Body: data, ContentType: resp.Header.Get("Content-Type")}, nil
}

// PutBucketLifecycle stores the lifecycle document without parsing it.
func (d *driver) PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(body, maxDocumentSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxDocumentSize {
		return contracts.InvalidRequest("the lifecycle document is too large")
	}
	resp, err := d.request(ctx, http.MethodPut, bucket, data)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// DeleteBucketLifecycle removes the lifecycle document.
func (d *driver) DeleteBucketLifecycle(ctx context.Context, bucket string) error {
	resp, err := d.request(ctx, http.MethodDelete, bucket, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// request sends a path-style request to the bucket itself. The driver's HTTP
// client carries COS's AuthorizationTransport, so the request is signed on the
// way out and this code never touches the credentials.
func (d *driver) request(ctx context.Context, method, bucket string, body []byte) (*http.Response, error) {
	u := *d.serviceURL
	u.Path = "/" + bucket
	u.RawPath = ""
	u.RawQuery = lifecycleQuery + "="

	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, contracts.InternalError("unable to build the upstream lifecycle request")
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/xml")
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, contracts.InternalError("the upstream lifecycle request failed")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	return nil, d.mapLifecycleError(resp)
}

func (d *driver) mapLifecycleError(resp *http.Response) error {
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
