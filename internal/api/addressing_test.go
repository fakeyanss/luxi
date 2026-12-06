package api

import (
	"net/http/httptest"
	"testing"
)

func TestRequestScopeAddressing(t *testing.T) {
	domains := []string{"s3.example.com", "example.com"}

	tests := []struct {
		name        string
		url         string
		host        string
		domains     []string
		wantBucket  string
		wantKey     string
		wantVirtual bool
		wantError   bool
	}{
		{
			name:       "path style without allowlist",
			url:        "http://gateway.test/my-bucket/a/b.txt",
			host:       "gateway.test",
			wantBucket: "my-bucket",
			wantKey:    "a/b.txt",
		},
		{
			name:        "virtual host with port",
			url:         "http://gateway.test/a/b.txt",
			host:        "my-bucket.s3.example.com:9000",
			domains:     domains,
			wantBucket:  "my-bucket",
			wantKey:     "a/b.txt",
			wantVirtual: true,
		},
		{
			name:        "virtual host bucket root",
			url:         "http://gateway.test/",
			host:        "my-bucket.s3.example.com",
			domains:     domains,
			wantBucket:  "my-bucket",
			wantVirtual: true,
		},
		{
			name:       "service domain keeps path style",
			url:        "http://s3.example.com/my-bucket/a.txt",
			host:       "s3.example.com",
			domains:    domains,
			wantBucket: "my-bucket",
			wantKey:    "a.txt",
		},
		{
			name:       "unknown host keeps path style",
			url:        "http://evil.test/my-bucket/a.txt",
			host:       "evil.test",
			domains:    domains,
			wantBucket: "my-bucket",
			wantKey:    "a.txt",
		},
		{
			name:        "longest allowlist suffix wins",
			url:         "http://gateway.test/a.txt",
			host:        "my-bucket.s3.example.com",
			domains:     domains,
			wantBucket:  "my-bucket",
			wantKey:     "a.txt",
			wantVirtual: true,
		},
		{
			name:      "invalid virtual bucket label",
			url:       "http://gateway.test/a.txt",
			host:      "Bad_Bucket.s3.example.com",
			domains:   domains,
			wantError: true,
		},
		{
			name:        "dotted virtual bucket",
			url:         "http://gateway.test/a.txt",
			host:        "my.bucket.s3.example.com",
			domains:     domains,
			wantBucket:  "my.bucket",
			wantKey:     "a.txt",
			wantVirtual: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tt.url, nil)
			if tt.host != "" {
				r.Host = tt.host
			}
			bucket, key, virtual, serr := requestScope(r, tt.domains)
			if tt.wantError {
				if serr == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if serr != nil {
				t.Fatalf("unexpected error: %v", serr)
			}
			if bucket != tt.wantBucket || key != tt.wantKey || virtual != tt.wantVirtual {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", bucket, key, virtual, tt.wantBucket, tt.wantKey, tt.wantVirtual)
			}
		})
	}
}
