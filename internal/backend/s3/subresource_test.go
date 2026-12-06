package s3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newSubresourceBackend(t *testing.T, handler http.HandlerFunc) (*Backend, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Backend{
		endpoint:   srv.URL,
		region:     "us-east-1",
		accessKey:  "ak",
		secretKey:  "sk",
		httpClient: srv.Client(),
	}, srv
}

func TestBucketSubresourcePassthrough(t *testing.T) {
	var seen []string
	b, _ := newSubresourceBackend(t, func(w http.ResponseWriter, r *http.Request) {
		query := strings.TrimSuffix(r.URL.RawQuery, "=")
		seen = append(seen, r.Method+" "+query)
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=ak/") {
			t.Errorf("upstream request is not signed with the backend identity: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && query == "policy":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"Version":"2012-10-17"}`)
		case r.Method == http.MethodPut && query == "lifecycle":
			body, _ := io.ReadAll(r.Body)
			if string(body) != "<LifecycleConfiguration/>" {
				t.Errorf("lifecycle body = %q", body)
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && query == "lifecycle":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	ctx := context.Background()
	result, err := b.GetBucketSubresource(ctx, "b1", "policy")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != `{"Version":"2012-10-17"}` || result.ContentType != "application/json" {
		t.Fatalf("policy passthrough = %q %q", result.Body, result.ContentType)
	}
	if err := b.PutBucketSubresource(ctx, "b1", "lifecycle", strings.NewReader("<LifecycleConfiguration/>"), 24, "application/xml"); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteBucketSubresource(ctx, "b1", "lifecycle"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("upstream calls = %v", seen)
	}
}

func TestBucketSubresourceNotFoundMapping(t *testing.T) {
	b, _ := newSubresourceBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := b.GetBucketSubresource(context.Background(), "b1", "policy")
	if err == nil || !strings.Contains(err.Error(), "NoSuchBucketPolicy") {
		t.Fatalf("missing policy error = %v", err)
	}
	for _, name := range []string{"versioning", "tagging", "acl"} {
		if b.SupportsBucketSubresource(name) {
			t.Fatalf("%s must not be forwarded", name)
		}
	}
}
