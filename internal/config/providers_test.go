package config

import (
	"strings"
	"testing"
)

func validProviderSpec() ProviderSpec {
	return ProviderSpec{
		Type: "oss", Endpoint: "https://oss-cn-hangzhou.aliyuncs.com",
		Region: "cn-hangzhou", AccessKey: "ak", SecretKey: "sk",
	}
}

func TestValidateNamedProvider(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]ProviderSpec{"aliyun": validProviderSpec()}
	cfg.Dynamic.Backend = ""
	cfg.Dynamic.Provider = "aliyun"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid named provider rejected: %v", err)
	}
	if got := cfg.Dynamic.BackendName(); got != "provider:aliyun" {
		t.Fatalf("BackendName = %q", got)
	}
}

func TestValidateRejectsUnknownProviderType(t *testing.T) {
	cfg := Default()
	spec := validProviderSpec()
	spec.Type = "s3-compatible"
	cfg.Providers = map[string]ProviderSpec{"bad": spec}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestValidateRejectsMissingProviderCredentials(t *testing.T) {
	cfg := Default()
	spec := validProviderSpec()
	spec.AccessKey = ""
	cfg.Providers = map[string]ProviderSpec{"aliyun": spec}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "access_key") {
		t.Fatalf("expected credential error, got %v", err)
	}
}

func TestValidateRejectsConflictingBackendAndProvider(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]ProviderSpec{"aliyun": validProviderSpec()}

	t.Run("dynamic", func(t *testing.T) {
		c := *cfg
		c.Dynamic.Provider = "aliyun"
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "both") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})
	t.Run("mount", func(t *testing.T) {
		c := *cfg
		c.Mounts = []MountConfig{{Name: "media", Backend: "local", Provider: "aliyun",
			Target: "media-bucket", Mode: "rw"}}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "both") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})
}

func TestValidateRejectsUnknownProviderReference(t *testing.T) {
	cfg := Default()
	cfg.Dynamic.Backend = ""
	cfg.Dynamic.Provider = "missing"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("expected unknown provider error, got %v", err)
	}
}

func TestValidateRejectsNeitherBackendNorProvider(t *testing.T) {
	cfg := Default()
	cfg.Dynamic.Backend = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "neither") {
		t.Fatalf("expected missing backend error, got %v", err)
	}
}

func TestValidateProviderMountTargetMustBeBucketName(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]ProviderSpec{"aliyun": validProviderSpec()}
	cfg.Mounts = []MountConfig{{Name: "media", Provider: "aliyun", Target: "/nested/path", Mode: "rw"}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid provider mount target to fail")
	}
}

func TestProviderSpecPerTypeRequirements(t *testing.T) {
	cases := []struct {
		spec    ProviderSpec
		wantErr string
	}{
		{ProviderSpec{Type: "azure", AccountName: "a"}, "account_name"},
		{ProviderSpec{Type: "azure", AccountName: "a", AccountKey: "k"}, ""},
		{ProviderSpec{Type: "gcs"}, ""},
		{ProviderSpec{Type: "tos", AccessKey: "a", SecretKey: "s", Endpoint: "https://tos.example.com"}, "region"},
		{ProviderSpec{Type: "bos", AccessKey: "a", SecretKey: "s"}, "endpoint"},
		{ProviderSpec{Type: "minio", AccessKey: "a", SecretKey: "s", Endpoint: "http://localhost:9000"}, ""},
		{ProviderSpec{Type: "ceph", AccessKey: "a", SecretKey: "s", Endpoint: "http://localhost:7480"}, ""},
	}
	for _, c := range cases {
		err := validateProviderSpec("p", c.spec)
		if c.wantErr == "" {
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", c.spec.Type, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Fatalf("%s: expected %q error, got %v", c.spec.Type, c.wantErr, err)
		}
	}
}

func TestSupportedProviderTypes(t *testing.T) {
	want := []string{"oss", "cos", "tos", "bos", "gcs", "azure", "minio", "ceph"}
	got := SupportedProviderTypes()
	if len(got) != len(want) {
		t.Fatalf("supported types = %v", got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("supported types = %v", got)
		}
	}
}
