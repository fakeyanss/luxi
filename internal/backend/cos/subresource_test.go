package cos

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

func newTestBackend(t *testing.T, handler http.HandlerFunc) contracts.StorageBackend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	backend, err := New(config.ProviderSpec{
		Endpoint:   srv.URL,
		Region:     "ap-guangzhou",
		AccessKey:  "ak",
		SecretKey:  "sk",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestLifecyclePassthrough(t *testing.T) {
	var seen []string
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "q-sign-algorithm=") {
			t.Errorf("upstream request is not COS signed: %q", r.Header.Get("Authorization"))
		}
		seen = append(seen, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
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
		t.Fatal("cos backend does not expose bucket subresources")
	}
	ctx := context.Background()

	result, err := sub.GetBucketSubresource(ctx, "test-bucket", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != "<LifecycleConfiguration/>" {
		t.Fatalf("lifecycle body = %q", result.Body)
	}
	if err := sub.PutBucketSubresource(ctx, "test-bucket", "lifecycle", strings.NewReader("<LifecycleConfiguration/>"), 25, "application/xml"); err != nil {
		t.Fatal(err)
	}
	if err := sub.DeleteBucketSubresource(ctx, "test-bucket", "lifecycle"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || seen[0] != "GET /test-bucket?lifecycle=" {
		t.Fatalf("upstream calls = %v", seen)
	}
	if sub.SupportsBucketSubresource("policy") {
		t.Fatal("bucket policy must not be forwarded")
	}
}
