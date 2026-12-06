package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigValidates(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejectsInvalidMount(t *testing.T) {
	cfg := Default()
	cfg.Mounts = []MountConfig{{Name: "mount-one", Backend: "local", Target: "/data/one", Mode: "bad"}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid mount mode to fail validation")
	}
}

func TestValidateBackendReferences(t *testing.T) {
	t.Run("s3 mount", func(t *testing.T) {
		cfg := Default()
		cfg.Backends.S3 = &S3Backend{Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"}
		cfg.Mounts = []MountConfig{{Name: "upstream", Backend: "s3", Target: "upstream-bucket", Mode: "ro"}}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("s3 mount without backend config", func(t *testing.T) {
		cfg := Default()
		cfg.Mounts = []MountConfig{{Name: "upstream", Backend: "s3", Target: "upstream-bucket", Mode: "ro"}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "backends.s3") {
			t.Fatalf("expected missing s3 config error, got %v", err)
		}
	})

	t.Run("webdav dynamic", func(t *testing.T) {
		cfg := Default()
		cfg.Backends.WebDAV = &WebDAVBackend{Endpoint: "http://127.0.0.1:8080/dav"}
		cfg.Dynamic.Backend = "webdav"
		cfg.Dynamic.Root = "buckets"
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("webdav dynamic without root", func(t *testing.T) {
		cfg := Default()
		cfg.Backends.WebDAV = &WebDAVBackend{Endpoint: "http://127.0.0.1:8080/dav"}
		cfg.Dynamic.Backend = "webdav"
		cfg.Dynamic.Root = ""
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "dynamic.root") {
			t.Fatalf("expected missing dynamic.root error, got %v", err)
		}
	})

	t.Run("unknown backend", func(t *testing.T) {
		cfg := Default()
		cfg.Mounts = []MountConfig{{Name: "upstream", Backend: "ftp", Target: "/data", Mode: "ro"}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unknown backend") {
			t.Fatalf("expected unknown backend error, got %v", err)
		}
	})
}

func TestNFSBackendConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := Default()
		opts, err := cfg.Backends.NFS.ParseNFS()
		if err != nil {
			t.Fatal(err)
		}
		if opts.Retries != 2 || opts.RetryDelay != 100*time.Millisecond || opts.VerifyMount {
			t.Fatalf("unexpected NFS defaults: %+v", opts)
		}
	})

	t.Run("custom values", func(t *testing.T) {
		retries := 5
		cfg := Default()
		cfg.Backends.NFS = &NFSBackend{Retries: &retries, RetryDelay: "250ms", VerifyMount: true}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		opts, err := cfg.Backends.NFS.ParseNFS()
		if err != nil {
			t.Fatal(err)
		}
		if opts.Retries != 5 || opts.RetryDelay != 250*time.Millisecond || !opts.VerifyMount {
			t.Fatalf("unexpected NFS options: %+v", opts)
		}
	})

	t.Run("invalid values", func(t *testing.T) {
		negative := -1
		cfg := Default()
		cfg.Backends.NFS = &NFSBackend{Retries: &negative}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected negative retries to fail validation")
		}
		cfg = Default()
		cfg.Backends.NFS = &NFSBackend{RetryDelay: "not-a-duration"}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "retry_delay") {
			t.Fatalf("expected retry_delay error, got %v", err)
		}
	})

	t.Run("nfs mounts and dynamic roots are accepted", func(t *testing.T) {
		cfg := Default()
		cfg.Dynamic.Backend = "nfs"
		cfg.Mounts = []MountConfig{{Name: "legacy", Backend: "nfs", Target: t.TempDir() + "/legacy", Mode: "ro"}}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestLoadExpandsEnvironmentPlaceholders(t *testing.T) {
	t.Setenv("LUXI_TEST_AK", "env-ak")
	t.Setenv("LUXI_TEST_SK", "env-sk")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := `server:
  addr: ":9001"
identities:
  - access_key: "${LUXI_TEST_AK}"
    secret_key: "${LUXI_TEST_SK}"
    allowed_buckets: ["*"]
dynamic:
  enabled: false
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Identities[0].AccessKey != "env-ak" || cfg.Identities[0].SecretKey != "env-sk" {
		t.Fatalf("placeholders not expanded: %+v", cfg.Identities[0])
	}
	if cfg.Server.Addr != ":9001" {
		t.Fatalf("addr = %q", cfg.Server.Addr)
	}
	if !strings.Contains(cfg.Dynamic.Root, "luxi-buckets") {
		t.Fatalf("defaults were not preserved: %+v", cfg.Dynamic)
	}
}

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

func TestValidateVirtualHostDomains(t *testing.T) {
	t.Run("normalizes", func(t *testing.T) {
		cfg := Default()
		cfg.Server.VirtualHostDomains = []string{"S3.Example.COM."}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Server.VirtualHostDomains; len(got) != 1 || got[0] != "s3.example.com" {
			t.Fatalf("normalized domains = %v", got)
		}
	})

	for _, domain := range []string{"", "http://s3.example.com", "s3.example.com:9000", "bad_domain.example.com", "s3.example.com/path"} {
		t.Run("rejects "+domain, func(t *testing.T) {
			cfg := Default()
			cfg.Server.VirtualHostDomains = []string{domain}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected %q to fail validation", domain)
			}
		})
	}
}
