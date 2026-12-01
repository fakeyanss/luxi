package app

import (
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
