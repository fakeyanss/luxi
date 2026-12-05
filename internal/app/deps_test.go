package app

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/backend/nfs"
	"github.com/fakeyanss/luxi/internal/config"
)

func TestBuildResolverUsesNFSBackend(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Dynamic.Backend = "nfs"
	cfg.Dynamic.Root = filepath.Join(dir, "buckets")
	cfg.Mounts = []config.MountConfig{{
		Name:    "archived",
		Backend: "nfs",
		Target:  filepath.Join(dir, "archived"),
		Mode:    "ro",
	}}

	resolver, err := buildResolver(cfg)
	if err != nil {
		t.Fatal(err)
	}

	dynamic, serr := resolver.Resolve("new-bucket")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, ok := dynamic.Backend.(*nfs.Backend); !ok {
		t.Fatalf("dynamic backend = %T, want *nfs.Backend", dynamic.Backend)
	}

	mounted, serr := resolver.Resolve("archived")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, ok := mounted.Backend.(*nfs.Backend); !ok {
		t.Fatalf("mount backend = %T, want *nfs.Backend", mounted.Backend)
	}
	if !mounted.ReadOnly || mounted.Bucket != "archived" {
		t.Fatalf("unexpected mount target: %+v", mounted)
	}
}

func TestBuildResolverRejectsMissingNFSMount(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Dynamic.Backend = "nfs"
	cfg.Dynamic.Root = filepath.Join(dir, "buckets")
	cfg.Backends.NFS = &config.NFSBackend{VerifyMount: true}
	// Validation normalizes the config; buildResolver is called after it in
	// the real startup path.
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	_, err := buildResolver(cfg)
	if err == nil || !strings.Contains(err.Error(), "NFS mount") {
		t.Fatalf("expected mount verification failure, got %v", err)
	}
}

func TestBuildResolverUsesNamedNativeProvider(t *testing.T) {
	srv := httptest.NewServer(nil)
	defer srv.Close()
	cfg := config.Default()
	cfg.Providers = map[string]config.ProviderSpec{
		"minio-primary": {
			Type: "minio", Endpoint: srv.URL, AccessKey: "ak", SecretKey: "sk",
		},
	}
	cfg.Dynamic = config.DynamicConfig{Enabled: true, Provider: "minio-primary", AllowDeleteBucket: true}
	cfg.Mounts = []config.MountConfig{{
		Name: "media", Provider: "minio-primary", Target: "upstream-media", Mode: "rw",
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	resolver, err := buildResolver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dynamic, serr := resolver.Resolve("client-bucket")
	if serr != nil {
		t.Fatal(serr)
	}
	if cap := dynamic.Backend.Capability(); !cap.Multipart || !cap.Copy || !cap.DeleteMulti {
		t.Fatalf("dynamic provider capabilities = %+v, want native-derived S3 semantics", cap)
	}
	if dynamic.BackendName != "provider:minio-primary" {
		t.Fatalf("dynamic backend name = %q", dynamic.BackendName)
	}

	mounted, serr := resolver.Resolve("media")
	if serr != nil {
		t.Fatal(serr)
	}
	if mounted.Bucket != "upstream-media" || mounted.BackendName != "provider:minio-primary" {
		t.Fatalf("unexpected mount target: %+v", mounted)
	}
	if cap := mounted.Backend.Capability(); !cap.Multipart || !cap.Copy || !cap.DeleteMulti {
		t.Fatalf("mount provider capabilities = %+v, want native-derived S3 semantics", cap)
	}
}
