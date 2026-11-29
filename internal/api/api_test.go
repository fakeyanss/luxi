package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/namespace"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/rs/zerolog"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := config.Default()
	cfg.Server.SkipAuth = true
	backend, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := namespace.New(nil, &namespace.Dynamic{Backend: backend, BackendName: "local"})
	deps := Dependencies{
		Config:    cfg,
		Resolver:  resolver,
		Auth:      auth.NewVerifier(cfg, "us-east-1"),
		AccessLog: observability.NewAccessLogger(zerolog.Nop()),
		Version:   "test",
	}
	return httptest.NewServer(NewHandler(deps))
}

func request(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw), resp.Header
}

func TestBucketAndObjectLifecycle(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()

	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Name>test-bucket</Name>") {
		t.Fatalf("ListBuckets = %d %s", status, body)
	}
	status, _, headers := request(t, client, http.MethodPut, srv.URL+"/test-bucket/hello.txt", "hello world", map[string]string{
		"Content-Type": "text/plain",
	})
	if status != http.StatusOK || headers.Get("ETag") == "" {
		t.Fatalf("PutObject = %d %v", status, headers)
	}
	status, body, headers = request(t, client, http.MethodGet, srv.URL+"/test-bucket/hello.txt", "", nil)
	if status != http.StatusOK || body != "hello world" || headers.Get("Content-Type") != "text/plain" {
		t.Fatalf("GetObject = %d %q %v", status, body, headers)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket/hello.txt", "", map[string]string{"Range": "bytes=0-4"})
	if status != http.StatusPartialContent || body != "hello" {
		t.Fatalf("Range GET = %d %q", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Key>hello.txt</Key>") {
		t.Fatalf("ListObjects = %d %s", status, body)
	}
	if status, _, _ := request(t, client, http.MethodDelete, srv.URL+"/test-bucket/hello.txt", "", nil); status != http.StatusNoContent {
		t.Fatalf("DeleteObject status = %d", status)
	}
}

func TestMultipartAPILifecycle(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	status, body, _ := request(t, client, http.MethodPost, srv.URL+"/test-bucket/big.bin?uploads", "", nil)
	if status != http.StatusOK {
		t.Fatalf("CreateMultipartUpload = %d %s", status, body)
	}
	idx := strings.Index(body, "<UploadId>")
	if idx < 0 {
		t.Fatalf("missing upload id in %s", body)
	}
	rest := body[idx+len("<UploadId>"):]
	uploadID := rest[:strings.Index(rest, "</UploadId>")]
	url := srv.URL + "/test-bucket/big.bin?partNumber=1&uploadId=" + uploadID
	if status, _, _ := request(t, client, http.MethodPut, url, "hello", nil); status != http.StatusOK {
		t.Fatalf("UploadPart status = %d", status)
	}
	complete := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber></Part></CompleteMultipartUpload>`
	status, body, _ = request(t, client, http.MethodPost, srv.URL+"/test-bucket/big.bin?uploadId="+uploadID, complete, nil)
	if status != http.StatusOK || !strings.Contains(body, "<Bucket>test-bucket</Bucket>") {
		t.Fatalf("CompleteMultipartUpload = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket/big.bin", "", nil)
	if status != http.StatusOK || body != "hello" {
		t.Fatalf("GetObject after complete = %d %q", status, body)
	}
}
