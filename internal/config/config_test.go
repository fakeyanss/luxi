package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
