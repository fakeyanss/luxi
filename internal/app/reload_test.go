package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/config"
)

func writeReloadConfig(t *testing.T, path, root, allowed string) {
	t.Helper()
	raw := fmt.Sprintf(`server:
  addr: ":0"
  skip_auth: true
  metrics_enabled: false
identities:
  - access_key: "ak"
    secret_key: "sk"
    allowed_buckets: ["%s"]
dynamic:
  enabled: true
  backend: local
  root: %q
  allow_delete_bucket: true
mounts: []
backends:
  local:
    root: %q
`, allowed, root, root)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func statusFor(t *testing.T, client *http.Client, base, path string) int {
	t.Helper()
	resp, err := client.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestReloadConfigSwapsDependencies(t *testing.T) {
	root := t.TempDir()
	for _, bucket := range []string{"alpha-bucket", "beta-bucket"} {
		if err := os.Mkdir(filepath.Join(root, bucket), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeReloadConfig(t, path, root, "alpha-bucket")

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := buildAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler := api.NewHandler(deps)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	if got := statusFor(t, srv.Client(), srv.URL, "/alpha-bucket"); got != http.StatusOK {
		t.Fatalf("before reload: alpha-bucket status = %d", got)
	}
	if got := statusFor(t, srv.Client(), srv.URL, "/beta-bucket"); got != http.StatusForbidden {
		t.Fatalf("before reload: beta-bucket status = %d", got)
	}

	writeReloadConfig(t, path, root, "beta-bucket")
	if err := reloadConfig(path, handler); err != nil {
		t.Fatal(err)
	}
	if got := statusFor(t, srv.Client(), srv.URL, "/alpha-bucket"); got != http.StatusForbidden {
		t.Fatalf("after reload: alpha-bucket status = %d", got)
	}
	if got := statusFor(t, srv.Client(), srv.URL, "/beta-bucket"); got != http.StatusOK {
		t.Fatalf("after reload: beta-bucket status = %d", got)
	}
}
