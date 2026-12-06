package minio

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

func TestLifecyclePassthrough(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=ak/") {
			t.Errorf("upstream request is not signed with the backend identity: %q", r.Header.Get("Authorization"))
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
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	backend, err := New(config.ProviderSpec{
		Endpoint:   srv.URL,
		Region:     "us-east-1",
		AccessKey:  "ak",
		SecretKey:  "sk",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sub, ok := backend.(contracts.BucketSubresourceBackend)
	if !ok {
		t.Fatal("minio backend does not expose bucket subresources")
	}
	if !sub.SupportsBucketSubresource("lifecycle") {
		t.Fatal("lifecycle must be supported")
	}
	if sub.SupportsBucketSubresource("policy") || sub.SupportsBucketSubresource("acl") || sub.SupportsBucketSubresource("tagging") {
		t.Fatal("authorization and tagging documents must not be forwarded")
	}

	ctx := context.Background()
	result, err := sub.GetBucketSubresource(ctx, "b1", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != "<LifecycleConfiguration/>" {
		t.Fatalf("lifecycle body = %q", result.Body)
	}
	if err := sub.PutBucketSubresource(ctx, "b1", "lifecycle", strings.NewReader("<LifecycleConfiguration/>"), 24, "application/xml"); err != nil {
		t.Fatal(err)
	}
	if err := sub.DeleteBucketSubresource(ctx, "b1", "lifecycle"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || seen[0] != "GET /b1?lifecycle" || seen[1] != "PUT /b1?lifecycle" || seen[2] != "DELETE /b1?lifecycle" {
		t.Fatalf("upstream calls = %v", seen)
	}
}
