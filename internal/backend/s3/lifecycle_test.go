package s3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/backend/sigv4http"
)

func newLifecycleBackend(t *testing.T, handler http.HandlerFunc) (*Backend, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Backend{
		Forwarder: &sigv4http.Forwarder{
			Endpoint:  srv.URL,
			Region:    "us-east-1",
			AccessKey: "ak",
			SecretKey: "sk",
			HTTP:      srv.Client(),
		},
	}, srv
}

func TestLifecyclePassthrough(t *testing.T) {
	var seen []string
	b, _ := newLifecycleBackend(t, func(w http.ResponseWriter, r *http.Request) {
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
	result, err := b.GetBucketLifecycle(ctx, "b1")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Body) != "<LifecycleConfiguration/>" || result.ContentType != "application/xml" {
		t.Fatalf("lifecycle passthrough = %q %q", result.Body, result.ContentType)
	}
	if err := b.PutBucketLifecycle(ctx, "b1", strings.NewReader("<LifecycleConfiguration/>")); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteBucketLifecycle(ctx, "b1"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("upstream calls = %v", seen)
	}
}

func TestLifecycleNotFoundMapping(t *testing.T) {
	b, _ := newLifecycleBackend(t, func(w http.ResponseWriter, r *http.Request) {
		// The bucket exists but has no configuration.
		if r.Method == http.MethodHead && r.URL.RawQuery == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := b.GetBucketLifecycle(context.Background(), "b1")
	if err == nil || !strings.Contains(err.Error(), "NoSuchLifecycleConfiguration") {
		t.Fatalf("missing lifecycle error = %v", err)
	}

	missing, _ := newLifecycleBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err = missing.GetBucketLifecycle(context.Background(), "gone")
	if err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("missing bucket error = %v", err)
	}
}
