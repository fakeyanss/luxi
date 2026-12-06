package oss

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/contracts"
)

func newTestBackend(t *testing.T, handler http.HandlerFunc) contracts.StorageBackend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg := oss.LoadDefaultConfig().
		WithRegion("cn-hangzhou").
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("ak", "sk", "")).
		WithEndpoint(srv.URL).
		WithDisableSSL(true).
		WithUsePathStyle(true).
		WithHttpClient(srv.Client())
	return native.Adapt(&driver{client: oss.NewClient(cfg)})
}

func TestLifecyclePassthrough(t *testing.T) {
	var seen []string
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "OSS4-HMAC-SHA256") {
			t.Errorf("upstream request is not OSS v4 signed: %q", r.Header.Get("Authorization"))
		}
		query := strings.TrimSuffix(r.URL.RawQuery, "=")
		seen = append(seen, r.Method+" "+r.URL.Path+"?"+query)
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			io.WriteString(w, "<LifecycleConfiguration/>")
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			if string(body) != "<LifecycleConfiguration/>" {
				t.Errorf("forwarded body = %q", body)
			}
		}
	})

	sub, ok := backend.(contracts.BucketSubresourceBackend)
	if !ok {
		t.Fatal("oss backend does not expose bucket subresources")
	}
	if !sub.SupportsBucketSubresource("lifecycle") {
		t.Fatal("lifecycle must be supported")
	}
	if sub.SupportsBucketSubresource("policy") {
		t.Fatal("bucket policy must not be forwarded")
	}

	ctx := context.Background()
	result, err := sub.GetBucketSubresource(ctx, "test-bucket", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != "<LifecycleConfiguration/>" {
		t.Fatalf("lifecycle body = %q", result.Body)
	}
	if err := sub.PutBucketSubresource(ctx, "test-bucket", "lifecycle", strings.NewReader("<LifecycleConfiguration/>"), 24, "application/xml"); err != nil {
		t.Fatal(err)
	}
	if err := sub.DeleteBucketSubresource(ctx, "test-bucket", "lifecycle"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || !strings.HasPrefix(seen[0], "GET /test-bucket") || !strings.HasSuffix(seen[0], "?lifecycle") {
		t.Fatalf("upstream calls = %v", seen)
	}
}

func TestLifecycleMissingBucketIsNotAConfigError(t *testing.T) {
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, `<Error><Code>NoSuchBucket</Code></Error>`)
	})
	sub := backend.(contracts.BucketSubresourceBackend)
	_, err := sub.GetBucketSubresource(context.Background(), "gone", "lifecycle")
	serr, ok := err.(*contracts.S3Error)
	if !ok || serr.Code != "NoSuchBucket" {
		t.Fatalf("missing bucket error = %v", err)
	}
}
