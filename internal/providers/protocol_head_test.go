package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
)

// rewriteHost lets virtual-hosted-style SDKs (OSS/COS) talk to an httptest
// server without requiring wildcard DNS for bucket.localhost.
type rewriteHost struct {
	host string
	base http.RoundTripper
}

func (t rewriteHost) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	u := *r.URL
	u.Host = t.host
	r2.URL = &u
	r2.Host = ""
	return t.base.RoundTrip(r2)
}

func rewriteClient(endpoint string) (*http.Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: rewriteHost{host: u.Host, base: http.DefaultTransport}}, nil
}

// TestNativeProtocolHeadBucket covers the remaining native protocols. These
// are single-request operations, so they need only a minimal successful
// response to prove the SDK signed and addressed the request natively.
func TestNativeProtocolHeadBucket(t *testing.T) {
	cases := []struct {
		name       string
		spec       func(endpoint string, hc *http.Client) config.ProviderSpec
		wantScheme string
		wantPath   string
		response   func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "oss",
			spec: func(ep string, hc *http.Client) config.ProviderSpec {
				return config.ProviderSpec{Type: "oss", Endpoint: ep, Region: "cn-hangzhou",
					AccessKey: "ak", SecretKey: "sk", Insecure: true, HTTPClient: hc}
			},
			wantScheme: "OSS",
		},
		{
			name: "cos",
			spec: func(ep string, hc *http.Client) config.ProviderSpec {
				return config.ProviderSpec{Type: "cos", Endpoint: ep, Region: "ap-guangzhou",
					AccessKey: "ak", SecretKey: "sk", HTTPClient: hc}
			},
			wantScheme: "q-sign-algorithm",
		},
		{
			name: "azure",
			spec: func(ep string, hc *http.Client) config.ProviderSpec {
				return config.ProviderSpec{Type: "azure", Endpoint: ep,
					AccountName: "testaccount", AccountKey: "dGVzdA==", HTTPClient: hc}
			},
			wantScheme: "SharedKey",
			wantPath:   "/test-bucket",
		},
		{
			name: "gcs",
			spec: func(ep string, hc *http.Client) config.ProviderSpec {
				return config.ProviderSpec{Type: "gcs", Endpoint: ep, ProjectID: "p",
					Anonymous: true}
			},
			wantPath: "/b/test-bucket",
			response: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"kind":"storage#bucket","id":"test-bucket","name":"test-bucket","location":"US"}`))
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cap := &capture{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cap.add(r)
				if c.response != nil {
					c.response(w, r)
					return
				}
				w.Header().Set("ETag", `"mock-etag"`)
				w.Header().Set("x-ms-version", "2021-12-02")
				w.Header().Set("x-cos-request-id", "mock")
				w.Header().Set("x-oss-request-id", "mock")
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			hc, err := rewriteClient(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			b, err := New(context.Background(), c.spec(srv.URL, hc))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := b.HeadBucket(context.Background(), "test-bucket"); err != nil {
				headers, paths := cap.snapshot()
				t.Logf("paths=%v lastAuth=%q", paths, headers[len(headers)-1].Get("Authorization"))
				t.Fatalf("HeadBucket: %v", err)
			}
			headers, paths := cap.snapshot()
			if len(headers) == 0 {
				t.Fatal("no upstream request captured")
			}
			last := headers[len(headers)-1]
			auth := last.Get("Authorization")
			if auth == "" {
				auth = last.Get("authorization")
			}
			t.Logf("%s path=%q authorization=%q", c.name, paths[len(paths)-1], auth)
			if c.wantScheme != "" && !strings.Contains(auth, c.wantScheme) {
				t.Fatalf("%s authorization = %q, want %q", c.name, auth, c.wantScheme)
			}
			if c.wantPath != "" && !strings.Contains(paths[len(paths)-1], c.wantPath) {
				t.Fatalf("%s path = %q, want %q", c.name, paths[len(paths)-1], c.wantPath)
			}
			if c.name != "minio" && c.name != "gcs" {
				for k := range last {
					if strings.HasPrefix(strings.ToLower(k), "x-amz-") {
						t.Fatalf("%s sent S3 header %q", c.name, k)
					}
				}
			}
		})
	}
}
