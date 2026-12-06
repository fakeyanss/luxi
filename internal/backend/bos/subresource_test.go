package bos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

const s3LifecycleXML = `<?xml version="1.0" encoding="UTF-8"?>
<LifecycleConfiguration>
  <Rule>
    <ID>expire-logs</ID>
    <Filter><Prefix>logs/</Prefix></Filter>
    <Status>Enabled</Status>
    <Expiration><Days>30</Days></Expiration>
    <Transition><Days>7</Days><StorageClass>STANDARD_IA</StorageClass></Transition>
    <AbortIncompleteMultipartUpload><DaysAfterInitiation>3</DaysAfterInitiation></AbortIncompleteMultipartUpload>
  </Rule>
</LifecycleConfiguration>`

const bosLifecycleJSON = `{"rule":[
 {"id":"expire-logs","status":"enabled","resource":["test-bucket/logs/*"],
  "condition":{"time":{"dateGreaterThan":"$(lastModified)+P30D"}},"action":{"name":"DeleteObject"}},
 {"id":"to-archive","status":"enabled","resource":["test-bucket/archive/*"],
  "condition":{"time":{"dateGreaterThan":"2027-01-01T00:00:00Z"}},"action":{"name":"Transition","storageClass":"ARCHIVE"}}
]}`

func newTestBackend(t *testing.T, handler http.HandlerFunc) contracts.StorageBackend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	backend, err := New(config.ProviderSpec{
		Endpoint:   srv.URL,
		AccessKey:  "ak",
		SecretKey:  "sk",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestLifecycleConversion(t *testing.T) {
	var forwarded string
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "bce-auth-v1/") {
			t.Errorf("upstream request is not BCE signed: %q", r.Header.Get("Authorization"))
		}
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, bosLifecycleJSON)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			forwarded = string(body)
		}
	})

	sub, ok := backend.(contracts.BucketSubresourceBackend)
	if !ok {
		t.Fatal("bos backend does not expose bucket subresources")
	}
	ctx := context.Background()

	result, err := sub.GetBucketSubresource(ctx, "test-bucket", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	xmlBody := string(result.Body)
	if !strings.Contains(xmlBody, "<Days>30</Days>") {
		t.Fatalf("relative days were not converted back to Days: %s", xmlBody)
	}
	if !strings.Contains(xmlBody, "<StorageClass>GLACIER</StorageClass>") {
		t.Fatalf("ARCHIVE was not mapped to GLACIER: %s", xmlBody)
	}

	if err := sub.PutBucketSubresource(ctx, "test-bucket", "lifecycle", strings.NewReader(s3LifecycleXML), int64(len(s3LifecycleXML)), "application/xml"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"dateGreaterThan":"$(lastModified)+P30D"`,
		`"action":{"name":"DeleteObject"}`,
		`"action":{"name":"Transition","storageClass":"STANDARD_IA"}`,
		`"action":{"name":"AbortMultipartUpload"}`,
		`"resource":["test-bucket/logs/*"]`,
	} {
		if !strings.Contains(forwarded, want) {
			t.Fatalf("forwarded document misses %s:\n%s", want, forwarded)
		}
	}
}

func TestLifecycleUnsupportedRuleIsRejected(t *testing.T) {
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("an unsupported rule must not reach the upstream service")
	})
	sub := backend.(contracts.BucketSubresourceBackend)
	doc := `<LifecycleConfiguration><Rule><ID>tags</ID><Status>Enabled</Status>
  <Filter><Tag><Key>team</Key><Value>data</Value></Tag></Filter>
  <Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`
	err := sub.PutBucketSubresource(context.Background(), "test-bucket", "lifecycle", strings.NewReader(doc), int64(len(doc)), "application/xml")
	var s3err *contracts.S3Error
	if !errors.As(err, &s3err) || s3err.Status != http.StatusNotImplemented {
		t.Fatalf("want 501 unsupported, got %v", err)
	}
}

func TestLifecycleRejectsForeignSubresource(t *testing.T) {
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("no upstream call expected")
	})
	sub := backend.(contracts.BucketSubresourceBackend)
	if sub.SupportsBucketSubresource("policy") {
		t.Fatal("bucket policy must not be forwarded")
	}
	if _, err := sub.GetBucketSubresource(context.Background(), "test-bucket", "policy"); err == nil {
		t.Fatal("want an error for policy")
	}
}
