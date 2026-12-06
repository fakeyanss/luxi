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
		case r.Method == http.MethodGet && query == "lifecycle":
			w.Header().Set("Content-Type", "application/xml")
			io.WriteString(w, "<LifecycleConfiguration/>")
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
	result, err := b.GetBucketSubresource(ctx, "b1", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != "<LifecycleConfiguration/>" || result.ContentType != "application/xml" {
		t.Fatalf("lifecycle passthrough = %q %q", result.Body, result.ContentType)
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
		// The bucket exists but has no configuration.
		if r.Method == http.MethodHead && r.URL.RawQuery == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := b.GetBucketSubresource(context.Background(), "b1", "lifecycle")
	if err == nil || !strings.Contains(err.Error(), "NoSuchLifecycleConfiguration") {
		t.Fatalf("missing lifecycle error = %v", err)
	}

	missing, _ := newSubresourceBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err = missing.GetBucketSubresource(context.Background(), "gone", "lifecycle")
	if err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("missing bucket error = %v", err)
	}
	for _, name := range []string{"policy", "policyStatus", "versioning", "tagging", "acl"} {
		if b.SupportsBucketSubresource(name) {
			t.Fatalf("%s must not be forwarded", name)
		}
	}
}
