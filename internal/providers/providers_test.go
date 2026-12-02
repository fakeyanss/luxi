package providers

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

func TestNewBuildsEveryNativeProvider(t *testing.T) {
	srv := httptest.NewServer(nil)
	defer srv.Close()
	endpoint := srv.URL

	cases := []struct {
		name string
		spec config.ProviderSpec
	}{
		{"oss", config.ProviderSpec{Type: "oss", Endpoint: endpoint, Region: "cn-hangzhou",
			AccessKey: "ak", SecretKey: "sk", Insecure: true}},
		{"cos", config.ProviderSpec{Type: "cos", Endpoint: endpoint, Region: "ap-guangzhou",
			AccessKey: "ak", SecretKey: "sk"}},
		{"tos", config.ProviderSpec{Type: "tos", Endpoint: endpoint, Region: "cn-beijing",
			AccessKey: "ak", SecretKey: "sk"}},
		{"bos", config.ProviderSpec{Type: "bos", Endpoint: endpoint,
			AccessKey: "ak", SecretKey: "sk"}},
		{"gcs", config.ProviderSpec{Type: "gcs", Endpoint: endpoint, ProjectID: "test-project",
			Anonymous: true}},
		{"azure", config.ProviderSpec{Type: "azure", Endpoint: endpoint,
			AccountName: "testaccount", AccountKey: "dGVzdA=="}},
		{"minio", config.ProviderSpec{Type: "minio", Endpoint: endpoint,
			AccessKey: "ak", SecretKey: "sk"}},
		{"ceph", config.ProviderSpec{Type: "ceph", Endpoint: endpoint,
			AccessKey: "ak", SecretKey: "sk"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := New(context.Background(), c.spec)
			if err != nil {
				t.Fatalf("New(%s): %v", c.name, err)
			}
			var _ contracts.StorageBackend = b
			cap := b.Capability()
			if !cap.CreateBucket || !cap.DeleteBucket || !cap.Range || !cap.Multipart || !cap.Copy {
				t.Fatalf("%s capability = %+v", c.name, cap)
			}
		})
	}
}

func TestNewRejectsUnsupportedType(t *testing.T) {
	if _, err := New(context.Background(), config.ProviderSpec{Type: "s3-compatible"}); err == nil {
		t.Fatal("expected unsupported provider type to be rejected")
	}
}

func TestNewRejectsMissingCredentials(t *testing.T) {
	specs := []config.ProviderSpec{
		{Type: "oss", Region: "cn-hangzhou"},
		{Type: "cos", Region: "ap-guangzhou"},
		{Type: "bos", Endpoint: "http://127.0.0.1:1"},
		{Type: "azure"},
	}
	for _, spec := range specs {
		if _, err := New(context.Background(), spec); err == nil {
			t.Fatalf("expected %s to reject missing credentials", spec.Type)
		}
	}
}
