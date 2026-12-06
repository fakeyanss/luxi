package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/fakeyanss/luxi/internal/routing"
	"github.com/rs/zerolog"
)

func newTestServer(t *testing.T) *httptest.Server {
	return newTestServerWith(t, nil)
}

func newTestServerWith(t *testing.T, mutate func(*config.Config)) *httptest.Server {
	t.Helper()
	cfg := config.Default()
	cfg.Server.SkipAuth = true
	if mutate != nil {
		mutate(cfg)
	}
	backend, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := routing.New(nil, &routing.Dynamic{Backend: backend, BackendName: "local"})
	deps := Dependencies{
		Config:    cfg,
		Resolver:  resolver,
		Auth:      auth.NewVerifier(cfg, "us-east-1"),
		AccessLog: observability.NewAccessLogger(zerolog.Nop()),
		Metrics:   observability.NewMetrics(),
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

func TestListObjectsV1Pagination(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	for _, key := range []string{"a.txt", "b.txt", "c.txt"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket/"+key, key, nil); status != http.StatusOK {
			t.Fatalf("PutObject %s status = %d", key, status)
		}
	}
	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/test-bucket?max-keys=2", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<IsTruncated>true</IsTruncated>") || !strings.Contains(body, "<NextMarker>") {
		t.Fatalf("ListObjectsV1 first page = %d %s", status, body)
	}
	idx := strings.Index(body, "<NextMarker>")
	rest := body[idx+len("<NextMarker>"):]
	marker := rest[:strings.Index(rest, "</NextMarker>")]
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket?marker="+url.QueryEscape(marker), "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Key>c.txt</Key>") || strings.Contains(body, "<IsTruncated>true</IsTruncated>") {
		t.Fatalf("ListObjectsV1 second page = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket?list-type=2&max-keys=1", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<NextContinuationToken>") {
		t.Fatalf("ListObjectsV2 = %d %s", status, body)
	}
}

func TestVirtualHostStyleDispatch(t *testing.T) {
	srv := newTestServerWith(t, func(cfg *config.Config) {
		cfg.Server.VirtualHostDomains = []string{"s3.example.test"}
	})
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/virtual-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}

	req, err := http.NewRequest(http.MethodPut, srv.URL+"/hello.txt", strings.NewReader("via-host"))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "virtual-bucket.s3.example.test"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("virtual host PUT status = %d", resp.StatusCode)
	}

	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/virtual-bucket/hello.txt", "", nil)
	if status != http.StatusOK || body != "via-host" {
		t.Fatalf("path-style readback = %d %q", status, body)
	}
}

func TestListObjectsRejectsMultiCharacterDelimiter(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}

	for _, delimiter := range []string{"//", "::"} {
		status, body, _ := request(t, client, http.MethodGet, srv.URL+"/test-bucket?delimiter="+url.QueryEscape(delimiter), "", nil)
		if status != http.StatusBadRequest || !strings.Contains(body, "delimiter must be a single character") {
			t.Fatalf("delimiter %q = %d %s", delimiter, status, body)
		}
	}
	// A single multi-byte character is still one character per the S3 spec.
	status, _, _ := request(t, client, http.MethodGet, srv.URL+"/test-bucket?delimiter="+url.QueryEscape("／"), "", nil)
	if status != http.StatusOK {
		t.Fatalf("single multi-byte delimiter status = %d", status)
	}
}

func TestListObjectsEncodingTypeURL(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	key := "dir/a b&c.txt"
	putURL := srv.URL + "/test-bucket/" + strings.ReplaceAll(key, " ", "%20")
	if status, _, _ := request(t, client, http.MethodPut, putURL, "body", nil); status != http.StatusOK {
		t.Fatalf("PutObject status = %d", status)
	}

	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/test-bucket?list-type=2&encoding-type=url", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<EncodingType>url</EncodingType>") || !strings.Contains(body, "<Key>dir%2Fa+b%26c.txt</Key>") {
		t.Fatalf("encoded V2 listing = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket?encoding-type=url", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<Key>dir%2Fa+b%26c.txt</Key>") {
		t.Fatalf("encoded V1 listing = %d %s", status, body)
	}
	status, body, _ = request(t, client, http.MethodGet, srv.URL+"/test-bucket?encoding-type=base64", "", nil)
	if status != http.StatusBadRequest || !strings.Contains(body, "encoding-type must be url") {
		t.Fatalf("invalid encoding-type = %d %s", status, body)
	}
}

func TestListObjectsMaxKeysZero(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	for _, key := range []string{"a.txt", "b.txt"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket/"+key, key, nil); status != http.StatusOK {
			t.Fatalf("PutObject %s status = %d", key, status)
		}
	}
	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/test-bucket?list-type=2&max-keys=0", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "<KeyCount>0</KeyCount>") || strings.Contains(body, "<Key>") {
		t.Fatalf("max-keys=0 listing = %d %s", status, body)
	}
}

func TestDeleteObjectsQuiet(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket status = %d", status)
	}
	for _, key := range []string{"a.txt", "b.txt"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/test-bucket/"+key, key, nil); status != http.StatusOK {
			t.Fatalf("PutObject %s status = %d", key, status)
		}
	}
	body := "<Delete><Quiet>true</Quiet><Object><Key>a.txt</Key></Object><Object><Key>b.txt</Key></Object></Delete>"
	status, response, _ := request(t, client, http.MethodPost, srv.URL+"/test-bucket?delete", body, nil)
	if status != http.StatusOK || strings.Contains(response, "<Deleted>") {
		t.Fatalf("quiet DeleteObjects = %d %s", status, response)
	}
	status, _, _ = request(t, client, http.MethodHead, srv.URL+"/test-bucket/a.txt", "", nil)
	if status != http.StatusNotFound {
		t.Fatalf("deleted object still readable, status = %d", status)
	}
}

func TestCopyObject(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	for _, bucket := range []string{"src-bucket", "dst-bucket"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/"+bucket, "", nil); status != http.StatusOK {
			t.Fatalf("CreateBucket %s status = %d", bucket, status)
		}
	}
	status, _, _ := request(t, client, http.MethodPut, srv.URL+"/src-bucket/source.txt", "copied body", map[string]string{
		"Content-Type":   "text/plain",
		"x-amz-meta-who": "yanss",
	})
	if status != http.StatusOK {
		t.Fatalf("PutObject source status = %d", status)
	}
	status, body, _ := request(t, client, http.MethodPut, srv.URL+"/dst-bucket/copy.txt", "", map[string]string{
		"x-amz-copy-source": "/src-bucket/source.txt",
	})
	if status != http.StatusOK || !strings.Contains(body, "<CopyObjectResult>") {
		t.Fatalf("CopyObject = %d %s", status, body)
	}
	status, body, headers := request(t, client, http.MethodGet, srv.URL+"/dst-bucket/copy.txt", "", nil)
	if status != http.StatusOK || body != "copied body" || headers.Get("Content-Type") != "text/plain" || headers.Get("X-Amz-Meta-Who") != "yanss" {
		t.Fatalf("copied object = %d %q %v", status, body, headers)
	}
	status, _, _ = request(t, client, http.MethodPut, srv.URL+"/dst-bucket/replaced.txt", "", map[string]string{
		"x-amz-copy-source":        "/src-bucket/source.txt",
		"x-amz-metadata-directive": "REPLACE",
		"Content-Type":             "application/octet-stream",
		"x-amz-meta-who":           "new",
	})
	if status != http.StatusOK {
		t.Fatalf("CopyObject with REPLACE status = %d", status)
	}
	status, body, headers = request(t, client, http.MethodGet, srv.URL+"/dst-bucket/replaced.txt", "", nil)
	if status != http.StatusOK || headers.Get("Content-Type") != "application/octet-stream" || headers.Get("X-Amz-Meta-Who") != "new" {
		t.Fatalf("replaced copy = %d %q %v", status, body, headers)
	}
}

// boto3 sends x-amz-copy-source as "bucket/key" without a leading slash.
func TestCopyObjectAcceptsRelativeCopySource(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()
	for _, bucket := range []string{"src-bucket", "dst-bucket"} {
		if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/"+bucket, "", nil); status != http.StatusOK {
			t.Fatalf("CreateBucket %s status = %d", bucket, status)
		}
	}
	if status, _, _ := request(t, client, http.MethodPut, srv.URL+"/src-bucket/a%20b.txt", "body", nil); status != http.StatusOK {
		t.Fatalf("PutObject status = %d", status)
	}
	headers := map[string]string{"x-amz-copy-source": "src-bucket/a%20b.txt"}
	status, body, _ := request(t, client, http.MethodPut, srv.URL+"/dst-bucket/copied.txt", "", headers)
	if status != http.StatusOK || !strings.Contains(body, "<CopyObjectResult>") {
		t.Fatalf("CopyObject = %d %s", status, body)
	}
	status, got, _ := request(t, client, http.MethodGet, srv.URL+"/dst-bucket/copied.txt", "", nil)
	if status != http.StatusOK || got != "body" {
		t.Fatalf("copied object = %d %q", status, got)
	}
}

func TestOperationalEndpoints(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := srv.Client()

	status, body, _ := request(t, client, http.MethodGet, srv.URL+"/metrics", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "luxi_http_requests_total") {
		t.Fatalf("metrics endpoint = %d %s", status, body)
	}
	pprofSrv := newTestServerWith(t, func(cfg *config.Config) { cfg.Server.PprofEnabled = true })
	defer pprofSrv.Close()
	if status, body, _ := request(t, pprofSrv.Client(), http.MethodGet, pprofSrv.URL+"/debug/pprof/", "", nil); status != http.StatusOK || !strings.Contains(body, "Types of profiles available") {
		t.Fatalf("pprof endpoint = %d %s", status, body)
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
