package providers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

type capture struct {
	mu      sync.Mutex
	headers []http.Header
	paths   []string
}

func (c *capture) add(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headers = append(c.headers, r.Header.Clone())
	c.paths = append(c.paths, r.URL.Path)
}

func (c *capture) snapshot() ([]http.Header, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header(nil), c.headers...), append([]string(nil), c.paths...)
}

func mockProviderServer(t *testing.T) (*httptest.Server, *capture) {
	t.Helper()
	cap := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.add(r)
		w.Header().Set("ETag", `"mock-etag"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><LocationConstraint xmlns="http://s3.amazonaws.com/doc/2003-01-01/">us-east-1</LocationConstraint>`))
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	return srv, cap
}

// TestNativeProtocolWireFormat proves each upstream request uses the
// provider's own protocol rather than an S3-compatible preset. MinIO is the
// documented exception: its object-facing native protocol is S3.
func TestNativeProtocolWireFormat(t *testing.T) {
	cases := []struct {
		name       string
		spec       func(endpoint string) config.ProviderSpec
		wantScheme string
	}{
		{"tos", func(ep string) config.ProviderSpec {
			return config.ProviderSpec{Type: "tos", Endpoint: ep, Region: "cn-beijing", AccessKey: "ak", SecretKey: "sk"}
		}, "TOS"},
		{"bos", func(ep string) config.ProviderSpec {
			return config.ProviderSpec{Type: "bos", Endpoint: ep, AccessKey: "ak", SecretKey: "sk"}
		}, "bce-auth"},
		{"minio", func(ep string) config.ProviderSpec {
			return config.ProviderSpec{Type: "minio", Endpoint: ep, AccessKey: "ak", SecretKey: "sk"}
		}, "AWS4-HMAC-SHA256"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, cap := mockProviderServer(t)
			defer srv.Close()
			b, err := New(context.Background(), c.spec(srv.URL))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = b.PutObject(context.Background(), "test-bucket", "a/b.txt",
				bytes.NewReader([]byte("payload")), contracts.PutObjectOptions{
					ContentType: "text/plain", ContentLength: 7,
				})
			if err != nil {
				_, paths := cap.snapshot()
				t.Logf("%s request paths: %v", c.name, paths)
				t.Fatalf("PutObject: %v", err)
			}
			headers, paths := cap.snapshot()
			if len(headers) == 0 {
				t.Fatal("no upstream request captured")
			}
			h := headers[len(headers)-1]
			auth := h.Get("Authorization")
			if auth == "" && h.Get("authorization") != "" {
				auth = h.Get("authorization")
			}
			t.Logf("%s path=%q authorization=%q", c.name, paths[len(paths)-1], auth)
			if c.wantScheme != "" && !containsFold(auth, c.wantScheme) {
				t.Fatalf("%s authorization = %q, want scheme containing %q", c.name, auth, c.wantScheme)
			}
		})
	}
}

func containsFold(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		bytes.Contains(bytes.ToLower([]byte(s)), bytes.ToLower([]byte(sub))))
}
